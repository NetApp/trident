// Copyright 2026 NetApp, Inc. All Rights Reserved.

// Package scsi provides a transport-agnostic SCSI service layer.
// It composes the sysfs SCSI and block adapters to offer higher-level
// device lifecycle operations - scanning, target enumeration, device
// discovery by serial, and removal.
//
// Both iSCSI and FC drivers consume this service identically; the only
// transport-specific input is the SCSI host number, which the caller
// obtains from its own transport adapter/service.
package scsi

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	. "github.com/netapp/trident/logging"
	"github.com/netapp/trident/pkg/host/adapter/block"
	"github.com/netapp/trident/pkg/host/adapter/scsi"
	tridenterrors "github.com/netapp/trident/utils/errors"
)

const (
	msgFailedConstructor = "failed to construct SCSI service"
	ensureLUNInterval    = 500 * time.Millisecond
	ensureLUNTimeout     = 30 * time.Second
	removeLUNInterval    = 500 * time.Millisecond
	removeLUNTimeout     = 30 * time.Second
	resizeLUNInterval    = 1 * time.Second
	resizeLUNTimeout     = 60 * time.Second
)

type Path interface {
	Host() int
	Target() int
}

func ConvertPaths[T Path](anyPaths []T) []Path {
	scsiPaths := make([]Path, 0, len(anyPaths))
	for _, p := range anyPaths {
		scsiPaths = append(scsiPaths, p)
	}
	return scsiPaths
}

// Service defines the transport-agnostic SCSI device lifecycle API.
// Drivers call these methods after their transport layer (iSCSI, FC, etc.)
// has established connectivity and produced a SCSI host number.
type Service interface {
	// EnsureDevices ensures that SCSI devices for the given LUN are present,
	// healthy, and carry the expected serial. Algorithm:
	//
	//   1. Targeted scan for the hinted LUN, then validate serials.
	//   2. On serial mismatch (devices exist but belong to another volume),
	//      wildcard-scan once and correct the LUN ID (GCNV path).
	//   3. Poll with targeted scans until healthy devices appear or context expires.
	//
	// paths is the set of I_T nexuses to scan — one per active transport session.
	// Each path carries a SCSI host number and target ID; the scan is scoped to
	// (host, *, target, lun) so that hosts with multiple targets do not collide.
	//
	// Returns snapshots of all SCSI devices at the (possibly corrected) LUN —
	// one per multipath path. Each device carries its block name (Block),
	// WWID, serial, and resolved LUN via LUN(). The resolved LUN may differ
	// from the input when the backend auto-assigns LUN IDs (e.g. GCNV).
	EnsureDevices(ctx context.Context, paths []Path, lunID int, serial string) ([]*Device, error)

	// EnsureDelete finds all SCSI devices by WWID, flushes the buffers, then deletes them
	// and waits until they are gone. If the force flag is supplied, EnsureDelete ignores
	// errors from flushing buffers and issuing the removal, but still waits for the devices to disappear.
	EnsureDelete(ctx context.Context, wwid string, force bool) error

	// EnsureResize rescans the devices with the given WWID that are smaller than targetSizeBytes.
	// If any device is not running, it rescans nothing and fails with an ErrUnhealthyPaths, so the
	// caller decides whether to remove the unhealthy devices (see RemoveDevice).
	//
	// Callers may want to remove unhealthy paths before calling.
	// This does not remove unhealthy paths and fails if even a single path is broken.
	EnsureResize(ctx context.Context, wwid string, targetSizeBytes uint64) error

	// RemoveDevice removes a single SCSI device from the host, ignoring flush errors.
	// The device's transport session is left alone; self-healing recovers the path.
	RemoveDevice(ctx context.Context, device *Device) error

	// DevicesByWWID returns all SCSI devices accessible through a set of SCSI hosts on the node.
	// It does not discriminate by higher transport protocol (iSCSI and FCP).
	// If no devices are found by WWID through the supplied hosts, it fails with NotFoundError.
	DevicesByWWID(ctx context.Context, wwid string) ([]*Device, error)

	// DevicesBySerial accepts a set of SCSI paths and a LUN serial and finds every device on the
	// host that matches the LUN ID and has that serial.
	//
	// Callers MUST supply paths, a lun ID and a lun serial.
	DevicesBySerial(ctx context.Context, paths []Path, lunID int, serial string) ([]*Device, error)
}

type service struct {
	block block.Adapter
	scsi  scsi.Adapter

	// Poll intervals; overridden in tests to run loops quickly.
	resizeInterval time.Duration
}

type Option func(*service)

func WithResizeInterval(i time.Duration) Option { return func(s *service) { s.resizeInterval = i } }

// New requires all structural dependencies for the Service.
// If any required dependency is nil, the constructor panics.
func New(scsi scsi.Adapter, b block.Adapter, opts ...Option) Service {
	switch {
	case scsi == nil:
		panic(fmt.Sprintf("%s: nil SCSI adapter", msgFailedConstructor))
	case b == nil:
		panic(fmt.Sprintf("%s: nil block adapter", msgFailedConstructor))
	}
	s := &service{
		scsi:           scsi,
		block:          b,
		resizeInterval: resizeLUNInterval,
	}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// EnsureDevices ensures SCSI devices for the given LUN are present, healthy,
// and carry the expected serial. It drives the host toward the desired state:
//
//  1. Targeted scan for the hinted LUN, then validate serials.
//  2. On serial mismatch, wildcard-scan once and correct the LUN ID (GCNV path).
//  3. Poll with targeted scans until healthy devices appear or the context expires.
func (s *service) EnsureDevices(ctx context.Context, paths []Path, lunID int, serial string) ([]*Device, error) {
	fields := LogFields{"paths": paths, "lunID": lunID, "serial": serial}
	Logc(ctx).WithFields(fields).Debug(">>>> scsi.EnsureDevices")
	defer Logc(ctx).WithFields(fields).Debug("<<<< scsi.EnsureDevices")

	if lunID < 0 {
		return nil, fmt.Errorf("invalid lun ID %d", lunID)
	}
	if serial == "" {
		return nil, fmt.Errorf("empty serial")
	}
	if len(paths) == 0 {
		return nil, fmt.Errorf("no paths provided")
	}

	// Fix paths at the hinted LUN that carry a stale serial before scanning:
	// rescan them, then purge the ones that still mismatch so the scan below recreates them.
	if err := s.repairStaleDevices(ctx, paths, lunID, serial); err != nil {
		return nil, err
	}

	// Always try 1x to initialize the process.
	// The context loop below avoids returning transient errors to callers.
	var (
		devs = make([]*Device, 0)
		err  error
	)
	devs, lunID, err = s.tryDiscover(ctx, paths, lunID, serial)
	if err == nil {
		return devs, nil
	}

	// The following context loop drives the host towards having healthy,
	// serial-validated SCSI devices for the requested LUN by:
	//
	//  1. Initiating targeted scans for the hinted LUN, then check what appeared by LUN serial.
	//  2. Looking for SerialMismatchError's, then wildcard-scanning to correct the LUN ID.
	//  3. Polling with targeted scans until devices appear or the context expires.
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, ensureLUNTimeout)
		defer cancel()
	}

	ticker := time.NewTicker(ensureLUNInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf(
				"timed out waiting for SCSI devices for LUN %d with serial %s: %w",
				lunID, serial, ctx.Err(),
			)
		case <-ticker.C:
			devs, err = s.scanAndDiscover(ctx, paths, lunID, serial)
			if err == nil {
				return devs, nil
			}
			Logc(ctx).WithFields(fields).WithError(err).Debug("SCSI devices not yet present; retrying.")
		}
	}
}

// EnsureDelete ensures all SCSI disks with the supplied wwid are removed.
// If force is true, errors from buffer flushes and device removal are ignored,
// but the method still waits for the devices to disappear.
func (s *service) EnsureDelete(ctx context.Context, wwid string, force bool) error {
	fields := LogFields{"wwid": wwid, "force": force}
	Logc(ctx).WithFields(fields).Debug(">>>> scsi.EnsureDelete")
	defer Logc(ctx).WithFields(fields).Debug("<<<< scsi.EnsureDelete")

	if wwid == "" {
		return fmt.Errorf("wwid required for removal")
	}

	// Always try 1x to initialize the process.
	// The context loop below avoids returning transient errors to callers.
	deleteErr := s.ensureDelete(ctx, wwid, force)
	if deleteErr == nil {
		Logc(ctx).Debugf("Flushed and removed devices with WWID: %s.", wwid)
		return nil
	}
	Logc(ctx).Debugf("Devices still present with WWID: %s; retrying removal.", wwid)

	// The following context loop drives the host to remove all
	// SCSI devices with a supplied WWID.
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, removeLUNTimeout)
		defer cancel()
	}
	ticker := time.NewTicker(removeLUNInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			err := fmt.Errorf("timed out waiting for devices with WWID: %s to be removed: %w", wwid, ctx.Err())
			if deleteErr != nil {
				err = fmt.Errorf("%w: %w", err, deleteErr)
			}
			return err
		case <-ticker.C:
			if deleteErr = s.ensureDelete(ctx, wwid, force); deleteErr == nil {
				Logc(ctx).Infof("Removed devices with WWID: %s.", wwid)
				return nil
			}
			Logc(ctx).Debugf("Devices still present with WWID: %s; retrying removal.", wwid)
		}
	}
}

// EnsureResize rescans all SCSI devices with the given WWID that are below targetSizeBytes,
// then polls until every path reports the target size. Fails immediately on any unhealthy path.
func (s *service) EnsureResize(ctx context.Context, wwid string, targetSizeBytes uint64) error {
	fields := LogFields{"wwid": wwid, "targetSizeBytes": targetSizeBytes}
	Logc(ctx).WithFields(fields).Debug(">>>> scsi.EnsureResize")
	defer Logc(ctx).WithFields(fields).Debug("<<<< scsi.EnsureResize")

	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, resizeLUNTimeout)
		defer cancel()
	}

	// Try once immediately to avoid sleeping when devices are already at target size.
	if err := s.ensureResize(ctx, wwid, targetSizeBytes); err == nil {
		return nil
	} else if _, ok := errors.AsType[*ErrUnhealthyPaths](err); ok {
		return err
	}

	var err error
	ticker := time.NewTicker(s.resizeInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf(
				"timed out waiting for SCSI devices with WWID %s to reach %d bytes: %w",
				wwid, targetSizeBytes, ctx.Err(),
			)
		case <-ticker.C:
			if err = s.ensureResize(ctx, wwid, targetSizeBytes); err == nil {
				return nil
			}
			if _, ok := errors.AsType[*ErrUnhealthyPaths](err); ok {
				return err
			}
			Logc(ctx).WithFields(fields).WithError(err).Debug("SCSI devices not yet at target size; retrying.")
		}
	}
}

// ensureResize does one classify → rescan → converge pass.
// Returns nil only when every healthy path reports at least targetSizeBytes.
func (s *service) ensureResize(ctx context.Context, wwid string, targetSizeBytes uint64) error {
	devices, err := s.devicesByWWID(ctx, wwid)
	if err != nil {
		return err
	}

	var names, unhealthyNames []string
	var undersize []*Device
	for _, device := range devices {
		names = append(names, device.Name())
		if !device.state().IsRunning() {
			unhealthyNames = append(unhealthyNames, device.Name())
			continue
		}
		if device.size() < targetSizeBytes {
			undersize = append(undersize, device)
		}
	}
	if len(unhealthyNames) > 0 {
		Logc(ctx).WithFields(LogFields{
			"undersizeDisks": undersize,
			"unhealthyPaths": unhealthyNames,
			"WWID":           wwid,
		}).Warn("Some SCSI devices are unhealthy; rescanning could lead to inconsistent sizes.")
		return &ErrUnhealthyPaths{WWID: wwid, Devices: names, Unhealthy: unhealthyNames}
	}

	// If all disks are at the size, return success.
	if len(undersize) == 0 {
		return nil
	}

	// Issue rescans for all undersized paths in parallel.
	type result struct {
		name string
		err  error
	}
	ch := make(chan result, len(undersize))
	var wg sync.WaitGroup
	for _, device := range undersize {
		wg.Go(func() {
			addr := device.address()
			ch <- result{
				name: device.Name(),
				err:  s.scsi.DeviceRescan(ctx, addr.Host(), addr.Channel(), addr.Target(), addr.LUN()),
			}
		})
	}
	wg.Wait()
	close(ch)

	var rescanErrs error
	for r := range ch {
		if r.err == nil {
			continue
		}
		rescanErrs = errors.Join(rescanErrs, fmt.Errorf("failed to rescan %s: %w", r.name, r.err))
	}
	if rescanErrs != nil {
		return rescanErrs
	}

	return fmt.Errorf("rescanned %d device(s); sizes not yet confirmed at target", len(undersize))
}

// RemoveDevice removes a single SCSI device from the host.
// Removal is forced (flush errors are ignored) because the device is typically unhealthy.
// The transport session is left alone; self-healing recovers the path.
func (s *service) RemoveDevice(ctx context.Context, device *Device) error {
	if device == nil {
		return nil
	}
	Logc(ctx).WithField("device", device).Debug(">>>> scsi.RemoveDevice")
	defer Logc(ctx).WithField("device", device).Debug("<<<< scsi.RemoveDevice")
	return s.removeDevice(ctx, device.scsi, true)
}

// DevicesByWWID returns all SCSI accessible through the supplied hosts with a matching wwid.
func (s *service) DevicesByWWID(ctx context.Context, wwid string) ([]*Device, error) {
	fields := LogFields{"wwid": wwid}
	Logc(ctx).WithFields(fields).Debug(">>>> scsi.DevicesByWWID")
	defer Logc(ctx).WithFields(fields).Debug("<<<< scsi.DevicesByWWID")
	return s.devicesByWWID(ctx, wwid)
}

func (s *service) DevicesBySerial(ctx context.Context, paths []Path, lunID int, serial string) ([]*Device, error) {
	fields := LogFields{"serial": serial}
	Logc(ctx).WithFields(fields).Debug(">>>> scsi.DevicesBySerial")
	defer Logc(ctx).WithFields(fields).Debug("<<<< scsi.DevicesBySerial")
	if len(paths) == 0 {
		return []*Device{}, fmt.Errorf("at least one path must be specified")
	}
	if serial == "" {
		return nil, fmt.Errorf("empty serial")
	}
	return s.discoverDevices(ctx, paths, lunID, serial)
}

// devicesByWWID builds a list of scsi Device models by querying the host scsi and block adapters.
// If no scsi devices are found, a NotFoundError is returned
func (s *service) devicesByWWID(ctx context.Context, wwid string) ([]*Device, error) {
	fields := LogFields{"wwid": wwid}
	Logc(ctx).WithFields(fields).Debug(">>>> scsi.resolveDevice")
	defer Logc(ctx).WithFields(fields).Debug("<<<< scsi.resolveDevice")

	scsiDevs, err := s.scsi.DevicesByWWID(ctx, wwid)
	if err != nil {
		if scsi.IsResourceNotFoundError(err) {
			Logc(ctx).WithFields(fields).Warn("SCSI devices not found by WWID.")
			return nil, tridenterrors.NotFoundError("no SCSI devices found for WWID %s: %v", wwid, err)
		}
		return nil, fmt.Errorf("failed to list any SCSI devices for WWID %s: %w", wwid, err)
	}

	devices := make([]*Device, 0, len(scsiDevs))
	for _, scsiDev := range scsiDevs {
		// The block name is populated asynchronously by the host SCSI disk driver.
		if scsiDev.Block() == "" {
			continue
		}
		blockDev, err := s.block.DeviceByName(ctx, scsiDev.Block())
		if err != nil || blockDev == nil {
			continue
		}
		devices = append(devices, newDevice(blockDev, scsiDev))
	}

	switch len(devices) {
	case 0:
		return nil, tridenterrors.NotFoundError("no SCSI devices found for WWID %s", wwid)
	case len(scsiDevs):
		return devices, nil
	default:
		Logc(ctx).WithFields(LogFields{
			"scsiDevices": scsiDevs,
			"devices":     devices,
		}).Warn("Incongruent number of SCSI and block devices; paths may being added concurrently; ignoring.")
		return devices, nil
	}
}

// scanLUN issues SCSI scan commands for a specific LUN on every path.
// Each scan is scoped to (host, *, target, lun) using the path's target ID,
// so that an HBA connected to multiple arrays does not scan the wrong target.
// When path.Target() is ScanWildCard (-1), the scan wildcards the target too.
func (s *service) scanLUN(ctx context.Context, paths []Path, lun int) error {
	fields := LogFields{"paths": paths, "lun": lun}
	Logc(ctx).WithFields(fields).Trace(">>>> scsi.scanLUN")
	defer Logc(ctx).WithFields(fields).Trace("<<<< scsi.scanLUN")

	var errs error
	for _, p := range paths {
		if err := s.scsi.ScanByAddress(ctx, p.Host(), scsi.ScanWildCard, p.Target(), lun); err != nil {
			errs = errors.Join(errs, err)
		}
	}
	if errs != nil {
		Logc(ctx).WithFields(fields).WithError(errs).Error("Failed to initiate SCSI scans for LUN across paths.")
		return errs
	}

	return nil
}

// scanHosts issues wildcard SCSI scans ("- - -") on every supplied host.
func (s *service) scanHosts(ctx context.Context, hosts []int) error {
	fields := LogFields{"hosts": hosts}
	Logc(ctx).WithFields(fields).Trace(">>>> scsi.scanHosts")
	defer Logc(ctx).WithFields(fields).Trace("<<<< scsi.scanHosts")

	var errs error
	for _, host := range hosts {
		err := s.scsi.ScanAll(ctx, host)
		if err != nil {
			errs = errors.Join(errs, err)
		}
	}
	if errs != nil {
		Logc(ctx).WithFields(fields).WithError(errs).Error("Failed to initiate SCSI scans across hosts.")
		return errs
	}

	return nil
}

// discoverLUN performs a wildcard scan then searches all SCSI addresses for a
// device whose vpd_pg80 serial matches. It is called only when discoverDevices
// returns a ErrSerialMismatch, meaning devices exist at the hinted LUN but
// belong to a different volume (e.g. GCNV auto-assigned LUN IDs).
func (s *service) discoverLUN(ctx context.Context, paths []Path, serial string) (int, bool) {
	fields := LogFields{"paths": paths, "serial": serial}
	Logc(ctx).WithFields(fields).Debug(">>>> scsi.discoverLUN")
	defer Logc(ctx).WithFields(fields).Debug("<<<< scsi.discoverLUN")

	// Wildcard scan only needs host numbers.
	hosts := uniqueHosts(paths)
	if err := s.scanHosts(ctx, hosts); err != nil {
		Logc(ctx).WithFields(fields).WithError(err).Warn("Wildcard scan failed for some hosts.")
	}

	for _, host := range hosts {
		addrs, err := s.scsi.AddressesForHost(ctx, host)
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			sn, err := s.scsi.UnitSerialForAddress(ctx, addr.Host(), addr.Channel(), addr.Target(), addr.LUN())
			if err != nil || sn != serial {
				continue
			}
			Logc(ctx).WithFields(LogFields{
				"serial":       serial,
				"correctedLUN": addr.LUN(),
			}).Info("Discovered correct LUN after wildcard scan.")
			return addr.LUN(), true
		}
	}

	return -1, false
}

// uniqueHosts extracts deduplicated host numbers from a slice of paths.
func uniqueHosts(paths []Path) []int {
	seen := make(map[int]struct{}, len(paths))
	hosts := make([]int, 0, len(paths))
	for _, p := range paths {
		if _, ok := seen[p.Host()]; !ok {
			seen[p.Host()] = struct{}{}
			hosts = append(hosts, p.Host())
		}
	}
	return hosts
}

// addressesForLUN returns all SCSI addresses matching the given LUN across paths.
// When a path carries a specific target (>= 0), only addresses on that target
// are returned, scoping the result to the intended array. When the path target
// is ScanWildCard (-1), all targets on that host are included.
func (s *service) addressesForLUN(ctx context.Context, paths []Path, lun int) ([]address, error) {
	fields := LogFields{"paths": paths, "lun": lun}
	Logc(ctx).WithFields(fields).Trace(">>>> scsi.addressesForLUN")
	defer Logc(ctx).WithFields(fields).Trace("<<<< scsi.addressesForLUN")

	var all []address
	for _, p := range paths {
		addrs, err := s.scsi.AddressesForHost(ctx, p.Host())
		if err != nil {
			Logc(ctx).WithError(err).WithField("host", p.Host()).Debug("Could not list addresses for host.")
			continue
		}

		for _, addr := range addrs {
			if addr.LUN() != lun {
				continue
			}
			// When target is specified (not wildcard), scope to that target only.
			if p.Target() != scsi.ScanWildCard && addr.Target() != p.Target() {
				continue
			}
			all = append(all, addr)
		}
	}

	return all, nil
}

// discoverDevices is the single convergence check for EnsureDevices.
// It walks addresses at the given LUN, validates every device's serial, and
// returns the healthy devices with valid identities. If any serial doesn't
// match, it returns a ErrSerialMismatch. If no devices exist yet, it
// returns a NotFoundError.
func (s *service) discoverDevices(
	ctx context.Context, paths []Path, lun int, expectedSerial string,
) ([]*Device, error) {
	addrs, _ := s.addressesForLUN(ctx, paths, lun)
	if len(addrs) == 0 {
		return nil, tridenterrors.NotFoundError("no SCSI addresses found for LUN %d serial %s", lun, expectedSerial)
	}

	fields := LogFields{
		"lunID":     lun,
		"lunSerial": expectedSerial,
		"paths":     paths,
		"scsiAddrs": addrs,
	}
	Logc(ctx).WithFields(fields).Trace(">>>> scsi.discoverDevices")
	defer Logc(ctx).WithFields(fields).Trace("<<<< scsi.discoverDevices")

	var devices []*Device
	for _, addr := range addrs {
		scsiDev, err := s.scsi.DeviceByAddress(ctx, addr.Host(), addr.Channel(), addr.Target(), addr.LUN())
		if err != nil || scsiDev == nil {
			continue
		}

		// Any path with the wrong serial fails the check: attaching would risk data corruption.
		if expectedSerial != "" {
			serial := scsiDev.Serial()
			switch {
			case serial == "":
				continue
			case serial != expectedSerial:
				return nil, &ErrSerialMismatch{Path: addr, Expected: expectedSerial, Actual: serial}
			}
		}

		if !scsiDev.HasValidIdentity() || !scsiDev.State().IsRunning() {
			continue
		}
		// The block name is populated asynchronously by the SCSI disk driver and may not be available yet.
		if scsiDev.Block() == "" {
			continue
		}

		blockDev, err := s.block.DeviceByName(ctx, scsiDev.Block())
		if err != nil || blockDev == nil {
			continue
		}

		devices = append(devices, newDevice(blockDev, scsiDev))
	}
	if len(devices) == 0 {
		return nil, tridenterrors.NotFoundError("no SCSI devices found for LUN %d serial %s", lun, expectedSerial)
	}
	return devices, nil
}

// staleAddresses returns the addresses at the given LUN whose serial is readable but differs from expectedSerial.
// A missing serial is assumed correct.
func (s *service) staleAddresses(ctx context.Context, paths []Path, lun int, expectedSerial string) []address {
	if expectedSerial == "" {
		return nil
	}

	addrs, _ := s.addressesForLUN(ctx, paths, lun)
	var stale []address
	for _, addr := range addrs {
		scsiDev, err := s.scsi.DeviceByAddress(ctx, addr.Host(), addr.Channel(), addr.Target(), addr.LUN())
		if err != nil || scsiDev == nil {
			continue
		}
		if serial := scsiDev.Serial(); serial != "" && serial != expectedSerial {
			stale = append(stale, addr)
		}
	}
	return stale
}

// repairStaleDevices handles paths at the hinted LUN that carry a different serial: rescan each one to refresh
// the kernel's cached inquiry data, then delete the ones that still mismatch so the later scan recreates them.
func (s *service) repairStaleDevices(ctx context.Context, paths []Path, lun int, expectedSerial string) error {
	stale := s.staleAddresses(ctx, paths, lun, expectedSerial)
	if len(stale) == 0 {
		return nil
	}
	fields := LogFields{"lunID": lun, "lunSerial": expectedSerial, "staleAddrs": stale}
	Logc(ctx).WithFields(fields).Warn("SCSI devices carry a stale LUN serial; rescanning.")

	for _, addr := range stale {
		if err := s.scsi.DeviceRescan(ctx, addr.Host(), addr.Channel(), addr.Target(), addr.LUN()); err != nil {
			Logc(ctx).WithFields(fields).WithField("staleAddr", addr).WithError(err).Warn(
				"Failed to rescan stale SCSI device; continuing with purge.")
		}
	}

	stale = s.staleAddresses(ctx, paths, lun, expectedSerial)
	if len(stale) == 0 {
		return nil
	}
	Logc(ctx).WithFields(fields).WithField("staleAddrs", stale).Warn("SCSI devices still carry a stale LUN serial; purging.")

	var errs error
	for _, addr := range stale {
		if !s.safeToPurge(ctx, addr) {
			Logc(ctx).WithFields(fields).WithField("staleAddr", addr).Warn(
				"SCSI device with a different serial is in use or cannot be verified; not purging.")
			continue
		}
		if err := s.scsi.DeviceRemove(ctx, addr.Host(), addr.Channel(), addr.Target(), addr.LUN()); err != nil {
			errs = errors.Join(errs, fmt.Errorf("failed to purge %s: %w", addr, err))
		}
	}
	return errs
}

// safeToPurge reports whether the SCSI device at addr can be deleted without affecting another volume:
// it exists, and no other block device (multipath, device-mapper) holds it. A device whose block name is not
// populated yet has no holders. Any lookup failure is treated as unsafe.
func (s *service) safeToPurge(ctx context.Context, addr address) bool {
	scsiDev, err := s.scsi.DeviceByAddress(ctx, addr.Host(), addr.Channel(), addr.Target(), addr.LUN())
	if err != nil || scsiDev == nil {
		return false
	}
	if scsiDev.Block() == "" {
		return true
	}

	blockDev, err := s.block.DeviceByName(ctx, scsiDev.Block())
	if err != nil || blockDev == nil {
		return false
	}
	return len(blockDev.Holders()) == 0
}

// scanAndDiscover issues a targeted SCSI scan for the given LUN on every path,
// then checks for healthy, serial-validated devices. It never wildcard-scans.
func (s *service) scanAndDiscover(ctx context.Context, paths []Path, lunID int, serial string) ([]*Device, error) {
	if err := s.scanLUN(ctx, paths, lunID); err != nil {
		Logc(ctx).WithFields(LogFields{
			"paths": paths, "lunID": lunID,
		}).WithError(err).Warn("SCSI scan failed for some paths.")
	}
	return s.discoverDevices(ctx, paths, lunID, serial)
}

// tryDiscover does a single targeted scan + discover, and if that reveals a
// serial mismatch, attempts LUN correction once. Returns the (possibly corrected)
// LUN ID so the caller can poll with the right value.
func (s *service) tryDiscover(ctx context.Context, paths []Path, lunID int, serial string) ([]*Device, int, error) {
	devs, err := s.scanAndDiscover(ctx, paths, lunID, serial)
	if err == nil {
		return devs, lunID, nil
	}

	if esm, ok := errors.AsType[*ErrSerialMismatch](err); ok {
		Logc(ctx).WithFields(LogFields{
			"hintedLUN": lunID,
			"address":   esm.Path,
			"expected":  esm.Expected,
			"actual":    esm.Actual,
		}).Warn("Serial mismatch at hinted LUN; attempting LUN correction.")

		if actualID, ok := s.discoverLUN(ctx, paths, serial); ok {
			lunID = actualID
		}
		devs, err = s.scanAndDiscover(ctx, paths, lunID, serial)
		if err == nil {
			return devs, lunID, nil
		}
	}
	return nil, lunID, err
}

// tryFlush flushes buffers for the gendisk backing a scsi.Device when present and running.
// Missing block name, non-running state, or NotFound on lookup skip flush (nil). Other lookup errors surface.
func (s *service) tryFlush(ctx context.Context, dev *scsi.Device) error {
	if dev == nil {
		return nil
	}
	addr, blockName, devState := dev.Address(), dev.Block(), dev.State()
	fields := LogFields{
		"HCTL":   addr,
		"serial": dev.Serial(),
		"state":  devState,
		"name":   blockName,
	}
	if blockName == "" {
		Logc(ctx).WithFields(fields).Debug("No block device name; skipping flush.")
		return nil
	}
	if !devState.IsRunning() {
		Logc(ctx).WithFields(fields).Debugf("SCSI device state is %s; skipping flush.", devState.String())
		return nil
	}
	Logc(ctx).WithFields(fields).Trace(">>>> scsi.tryFlush")
	defer Logc(ctx).WithFields(fields).Trace("<<<< scsi.tryFlush")

	blockDev, err := s.block.DeviceByName(ctx, blockName)
	switch {
	case err != nil:
		if block.IsDeviceNotFoundError(err) {
			Logc(ctx).WithFields(fields).Debug("Block device already gone; skipping flush.")
			return nil
		}
		return fmt.Errorf("failed to lookup block device %s: %w", blockName, err)
	case blockDev == nil:
		Logc(ctx).WithFields(fields).Debug("Block device already gone; skipping flush.")
		return nil
	}

	Logc(ctx).WithFields(fields).Debugf("Attempting flush with SCSI disk is in the %s state.", devState.String())
	if err := s.block.Flush(ctx, blockDev.Path()); err != nil {
		return fmt.Errorf("failed to flush device buffer: %w", err)
	}
	return nil
}

// removeDevice best-effort flushes when an sdX exists and is running, then always issues
// sysfs delete by H:C:T:L. A missing generic disk must not skip SCSI removal; a scsi_device
// may exist without /sys/block/sdX (probe race or mid-teardown).
//
// Callers may want to verify the address is gone after this succeeds.
func (s *service) removeDevice(ctx context.Context, dev *scsi.Device, force bool) error {
	if dev == nil {
		return nil
	}
	addr, blockName, devState := dev.Address(), dev.Block(), dev.State()
	fields := LogFields{
		"HCTL":   addr,
		"serial": dev.Serial(),
		"state":  devState,
		"name":   blockName,
		"force":  force,
	}
	Logc(ctx).WithFields(fields).Trace(">>>> scsi.removeDevice")
	defer Logc(ctx).WithFields(fields).Trace("<<<< scsi.removeDevice")

	if err := s.tryFlush(ctx, dev); err != nil {
		if !force {
			Logc(ctx).WithFields(fields).WithError(err).Error("Failed to flush SCSI device buffers.")
			return err
		}
		Logc(ctx).WithFields(fields).WithError(err).Error("Failed to flush SCSI device buffers; ignoring.")
	}

	// Sysfs delete is asynchronous; callers must verify the address is gone after success.
	if err := s.scsi.DeviceRemove(ctx, addr.Host(), addr.Channel(), addr.Target(), addr.LUN()); err != nil {
		if !force {
			Logc(ctx).WithFields(fields).WithError(err).Error("Failed to remove SCSI device.")
			return err
		}
		Logc(ctx).WithFields(fields).WithError(err).Warn("Failed to remove device; ignoring.")
	}
	return nil
}

// removeDevices flushes buffers and issues sysfs delete for each scsi.Device in parallel.
func (s *service) removeDevices(ctx context.Context, devices []*scsi.Device, force bool) error {
	if len(devices) == 0 {
		return nil
	}
	fields := LogFields{"devices": devices, "force": force}
	Logc(ctx).WithFields(fields).Trace(">>>> scsi.removeDevices")
	defer Logc(ctx).WithFields(fields).Trace("<<<< scsi.removeDevices")

	type result struct {
		err error
	}
	results := make(chan result, len(devices))

	var wg sync.WaitGroup
	for _, disk := range devices {
		wg.Go(func() {
			if disk == nil {
				return
			}
			results <- result{err: s.removeDevice(ctx, disk, force)}
		})
	}

	go func() {
		wg.Wait()
		close(results)
	}()

	var errs error
	for r := range results {
		errs = errors.Join(errs, r.err)
	}
	return errs
}

// ensureDelete discovers SCSI devices by WWID via the adapter (not devicesByWWID) and removes them
// by H:C:T:L. Adapter discovery is required so nodes without an sd name yet are not treated as gone.
func (s *service) ensureDelete(ctx context.Context, wwid string, force bool) error {
	if wwid == "" {
		return fmt.Errorf("wwid required for removal")
	}
	fields := LogFields{"wwid": wwid, "force": force}
	Logc(ctx).WithFields(fields).Trace(">>>> scsi.ensureDelete")
	defer Logc(ctx).WithFields(fields).Trace("<<<< scsi.ensureDelete")

	devices, err := s.scsi.DevicesByWWID(ctx, wwid)
	if err != nil {
		if scsi.IsResourceNotFoundError(err) {
			Logc(ctx).WithField("wwid", wwid).WithError(err).Debug("No SCSI devices found for WWID.")
			return nil
		}
		Logc(ctx).WithField("wwid", wwid).WithError(err).Warn("Failed to discover SCSI devices for WWID.")
		return fmt.Errorf("failed to list SCSI devices for WWID %s: %w", wwid, err)
	}

	if err := s.removeDevices(ctx, devices, force); err != nil {
		Logc(ctx).WithError(err).Error("Failed to remove some devices.")
		return err
	}
	return s.verifyRemoved(ctx, devices)
}

// verifyRemoved returns an error if any supplied SCSI device address is still present on the host.
func (s *service) verifyRemoved(ctx context.Context, devices []*scsi.Device) error {
	fields := LogFields{"devices": devices}
	Logc(ctx).WithFields(fields).Trace(">>>> scsi.verifyRemoved")
	defer Logc(ctx).WithFields(fields).Trace("<<<< scsi.verifyRemoved")

	var lingering []string
	for _, sd := range devices {
		if sd == nil {
			continue
		}
		addr := sd.Address()
		_, err := s.scsi.DeviceByAddress(ctx, addr.Host(), addr.Channel(), addr.Target(), addr.LUN())
		switch {
		case err == nil:
			lingering = append(lingering, addr.String())
		case scsi.IsResourceNotFoundError(err):
			// gone
		default:
			return fmt.Errorf("failed to verify removal of SCSI device %s: %w", addr, err)
		}
	}

	if len(lingering) != 0 {
		return fmt.Errorf("SCSI devices (%v) still present after issuing removal", lingering)
	}
	return nil
}
