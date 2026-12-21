// Copyright 2026 NetApp, Inc. All Rights Reserved.

// Package mpath provides a service layer for Linux device-mapper multipath
// operations.  It composes the sysfs block adapter (to read /sys/block/<dev>)
// with the multipath binary adapter (to run multipath/multipathd) and exposes
// higher-level operations the driver needs during attach/detach.
package mpath

import (
	"context"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"
	"time"

	. "github.com/netapp/trident/logging"
	"github.com/netapp/trident/pkg/host/adapter/block"
	"github.com/netapp/trident/pkg/host/adapter/multipath"
	"github.com/netapp/trident/utils/errors"
)

const (
	msgFailedConstructor = "failed to construct mpath service"
	ensureMapInterval    = 1 * time.Second
	ensureMapTimeout     = 10 * time.Second
	flushMapInterval     = 1 * time.Second
	flushMapTimeout      = 15 * time.Second
	expandMapInterval    = 3 * time.Second
	expandMapTimeout     = 60 * time.Second
	expandMapSteady      = 3
)

type NoUsablePathsError struct {
	dmUUID string
	err    error
}

func (e *NoUsablePathsError) Error() string {
	return fmt.Sprintf("multipath device %s has no usable paths", e.dmUUID)
}
func (e *NoUsablePathsError) Unwrap() error { return e.err }

func IsNoUsablePathsError(err error) bool {
	var target *NoUsablePathsError
	return errors.As(err, &target)
}

// findMultipathsRe matches "find_multipaths <value>" in multipathd config
// output, allowing for indentation and optional quoting.
var findMultipathsRe = regexp.MustCompile(`(?m)^[\t ]*find_multipaths[\t ]*["']?(?P<value>[\w\-_]+)["']?[\t ]*$`)

// Service defines the multipath service API consumed by drivers.
type Service interface {
	// PreChecks verifies that multipathd is running and that the multipath
	// configuration is compatible (find_multipaths is not "yes" or "smart").
	// Call early — before any device operations — to fail fast.
	PreChecks(ctx context.Context) error

	// DeviceByUUID returns a view of a multipath device.
	// This Device is not a handle for operations on the host.
	DeviceByUUID(ctx context.Context, uuid string) (*Device, error)

	// EnsureDevice finds, verifies, and returns the multipath block device
	// for the given sd* paths.  A multipath device is always required — if
	// none is found, EnsureDevice returns an error.
	//
	// The returned *Device carries the full sysfs snapshot (path, size,
	// DM UUID/name, slaves, holders) so the caller can extract identity
	// information without a second sysfs lookup.
	EnsureDevice(ctx context.Context, sdDevices []string, serial string) (*Device, error)

	// EnsureFlush flushes and removes the multipath device identified by dmUUID.
	// Idempotent: if the device is already gone, it returns nil.
	// Without force, a device whose usable path check fails is not flushed and the check error is returned:
	// a *NoUsablePathsError when no path is usable. With force, the flush runs regardless of the check, and a
	// failed flush of a device with no usable path returns an error that also matches *NoUsablePathsError.
	EnsureFlush(ctx context.Context, dmUUID string, force bool) error

	// EnsureExpand polls the multipath device identified by dmUUID until its size reaches targetSizeBytes.
	// On each iteration it issues a multipathd resize-map if the device is still undersized.
	// Convergence requires multiple consecutive stable size reads.
	//
	// The caller must rescan the underlying SCSI paths before calling this.
	EnsureExpand(ctx context.Context, dmUUID string, targetSizeBytes uint64) error

	// FailPath tells multipathd to mark an underlying path as failed, so it fails I/O over to the other paths
	// before the path is removed. blockDevice is the bare block device name (e.g. "sda").
	FailPath(ctx context.Context, blockDevice string) error

	// RemoveGhostDevice removes an orphaned dm multipath device that has no active slave paths.
	// Safety gates: device must have no slaves, UUID must have "mpath-" prefix, and if expectedSerial
	// is non-empty, the UUID must contain hex(expectedSerial).
	// Returns NotFoundError if the device is no longer present.
	RemoveGhostDevice(ctx context.Context, dmUUID, expectedSerial string) error
}

type service struct {
	block block.Adapter
	mpath multipath.Adapter

	/* Configurable durations are configurable at initialization and read-only for the lifecycle of the Service. */
	expandInterval time.Duration // expandInterval is the delay between expand loop iterations.
	flushTimeout   time.Duration // flushTimeout is the configurable timeout for multipath flush.
}

type Option func(*service)

func WithExpandInterval(t time.Duration) Option { return func(s *service) { s.expandInterval = t } }
func WithFlushTimeout(t time.Duration) Option   { return func(s *service) { s.flushTimeout = t } }

// New requires all structural dependencies for the Service.
// If any required dependency is nil, the constructor panics.
func New(mpath multipath.Adapter, b block.Adapter, opts ...Option) Service {
	switch {
	case mpath == nil:
		panic(fmt.Sprintf("%s: nil multipath adapter", msgFailedConstructor))
	case b == nil:
		panic(fmt.Sprintf("%s: nil block adapter", msgFailedConstructor))
	}
	s := &service{
		mpath:          mpath,
		block:          b,
		expandInterval: expandMapInterval,
		flushTimeout:   flushMapTimeout,
	}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// PreChecks verifies that multipathd is running and that the multipath
// configuration is compatible.
//
// It calls "multipathd show config" which both proves the daemon is alive and
// returns the running configuration.  The find_multipaths value is then
// inspected: "yes" and "smart" are rejected because they can prevent Trident-
// managed devices from getting a multipath map.
func (s *service) PreChecks(ctx context.Context) error {
	Logc(ctx).Debug(">>>> mpath.PreChecks")
	defer Logc(ctx).Debug("<<<< mpath.PreChecks")

	config, err := s.mpath.Config(ctx)
	if err != nil {
		return fmt.Errorf("multipathd is not running: %w", err)
	}

	fm := parseFindMultipathsValue(config)
	Logc(ctx).WithField("find_multipaths", fm).Debug("Checked multipathd configuration.")
	if fm == "yes" || fm == "smart" {
		return fmt.Errorf(
			"multipathd: unsupported find_multipaths: %s value;"+
				" please set the value to no in /etc/multipath.conf file", fm,
		)
	}

	return nil
}

func (s *service) DeviceByUUID(ctx context.Context, uuid string) (*Device, error) {
	fields := LogFields{"deviceUUID": uuid}
	Logc(ctx).WithFields(fields).Debug(">>>> mpath.DeviceByUUID")
	defer Logc(ctx).WithFields(fields).Debug("<<<< mpath.DeviceByUUID")

	if uuid == "" {
		return nil, fmt.Errorf("device uuid is empty")
	}

	blockDevice, err := s.block.DeviceByDMUUID(ctx, uuid)
	if err != nil {
		if block.IsDeviceNotFoundError(err) {
			Logc(ctx).WithFields(fields).Info("Multipath dm device not found.")
			return nil, errors.NotFoundError(err.Error())
		}
		return nil, err
	}

	return newDevice(blockDevice, blockDevice.DMInfo()), nil
}

// EnsureDevice finds the multipath device for the given sd paths, verifies
// its serial, and returns the full Device snapshot. A multipath device
// is always required; if none is found, an error is returned.
func (s *service) EnsureDevice(
	ctx context.Context, devices []string, serial string,
) (*Device, error) {
	fields := LogFields{"devices": devices, "serial": serial}
	Logc(ctx).WithFields(fields).Debug(">>>> mpath.EnsureDevice")
	defer Logc(ctx).WithFields(fields).Debug("<<<< mpath.EnsureDevice")

	if len(devices) == 0 {
		return nil, fmt.Errorf("no sd devices provided")
	}
	if serial == "" {
		return nil, fmt.Errorf("no serial provided")
	}

	// Wait for the multipath device to appear.
	device, err := s.waitForDevice(ctx, devices...)
	if err != nil {
		return nil, fmt.Errorf("could not find multipath device for %v: %w", devices, err)
	}

	if err := s.verifySerial(ctx, device, serial); err != nil {
		// This can happen when a previous detach failed to fully clean up the multipath
		// device (e.g., flush failed, node rebooted mid-detach) and the LUN number was
		// subsequently remapped to a different volume on the same target.
		//
		// Continuing with the attach would operate on the wrong block device.
		// Flush the stale map so multipathd can create a fresh one on retry.
		Logc(ctx).WithError(err).Warn("Stale multipath device detected; flushing.")
		dmUUID := device.ID()
		if dmUUID == "" {
			return nil, fmt.Errorf("could not verify multipath device %s serial: %w", device.Name(), err)
		}
		if flushErr := s.waitForFlush(ctx, dmUUID); flushErr != nil {
			if multipath.IsFlushDeviceInUseError(flushErr) {
				flushErr = errors.BusyDeviceError("multipath device %s is busy", dmUUID)
			}
			return nil, fmt.Errorf("could not flush stale multipath device %s: %w", device.Name(), flushErr)
		}
		return nil, fmt.Errorf("could not verify multipath device %s serial: %w", device.Name(), err)
	}

	return device, nil
}

// EnsureFlush flushes and removes the multipath device.
// It resolves the multipath device from a supplied device UUID.
// If it can't find the mapper device, the operation returns success.
func (s *service) EnsureFlush(ctx context.Context, dmUUID string, force bool) error {
	fields := LogFields{"dmUUID": dmUUID, "force": force}
	Logc(ctx).WithFields(fields).Debug(">>>> mpath.EnsureFlush")
	defer Logc(ctx).WithFields(fields).Debug("<<<< mpath.EnsureFlush")

	if dmUUID == "" {
		return fmt.Errorf("no multipath dm device uuid specified")
	}
	return s.ensureFlush(ctx, dmUUID, force)
}

func (s *service) checkUsablePath(ctx context.Context, dmUUID string) error {
	fields := LogFields{"dmUUID": dmUUID}
	Logc(ctx).WithFields(fields).Trace(">>>> mpath.checkUsablePath")
	defer Logc(ctx).WithFields(fields).Trace("<<<< mpath.checkUsablePath")

	dev, err := s.block.DeviceByDMUUID(ctx, dmUUID)
	if err != nil {
		if block.IsDeviceNotFoundError(err) {
			return nil
		}
		return err
	}
	if len(dev.Slaves()) == 0 {
		return &NoUsablePathsError{dmUUID: dmUUID}
	}

	err = s.mpath.Check(ctx, dev.Path())
	switch {
	case err == nil:
		return nil
	case multipath.IsNoUsablePathsError(err):
		return &NoUsablePathsError{dmUUID: dmUUID, err: err}
	default:
		return fmt.Errorf("multipath device %s is not ready for flush: %w", dmUUID, err)
	}
}

func (s *service) FailPath(ctx context.Context, blockDevice string) error {
	fields := LogFields{"blockDevice": blockDevice}
	Logc(ctx).WithFields(fields).Debug(">>>> mpath.FailPath")
	defer Logc(ctx).WithFields(fields).Debug("<<<< mpath.FailPath")
	return s.mpath.FailPath(ctx, blockDevice)
}

func (s *service) EnsureExpand(ctx context.Context, dmUUID string, targetSizeBytes uint64) error {
	fields := LogFields{"dmUUID": dmUUID, "targetSizeBytes": targetSizeBytes}
	Logc(ctx).WithFields(fields).Debug(">>>> mpath.EnsureExpand")
	defer Logc(ctx).WithFields(fields).Debug("<<<< mpath.EnsureExpand")
	if err := s.waitForExpand(ctx, dmUUID, targetSizeBytes); err != nil {
		return fmt.Errorf("could not expand multipath device %s: %w", dmUUID, err)
	}
	return nil
}

// RemoveGhostDevice removes an orphaned dm multipath device that has no active slave paths.
func (s *service) RemoveGhostDevice(ctx context.Context, dmUUID, expectedSerial string) error {
	fields := LogFields{"dmUUID": dmUUID}
	Logc(ctx).WithFields(fields).Debug(">>>> mpath.RemoveGhostDevice")
	defer Logc(ctx).WithFields(fields).Debug("<<<< mpath.RemoveGhostDevice")

	device, err := s.block.DeviceByDMUUID(ctx, dmUUID)
	if err != nil {
		if block.IsDeviceNotFoundError(err) {
			return errors.NotFoundError("could not remove ghost multipath device %s: not found in sysfs", dmUUID)
		}
		return fmt.Errorf("could not remove ghost multipath device %s: %w", dmUUID, err)
	}
	if slaves := device.Slaves(); len(slaves) > 0 {
		return fmt.Errorf("could not remove ghost multipath device %s: %d slave(s) remain", device.Name(), len(slaves))
	}

	uuid := device.DMInfo().UUID()
	if !strings.HasPrefix(uuid, "mpath-") {
		return fmt.Errorf("could not remove ghost multipath device %s: UUID %q has no 'mpath-' prefix",
			device.Name(), uuid)
	}

	if expectedSerial != "" {
		expectedHex := hex.EncodeToString([]byte(expectedSerial))
		if !strings.Contains(uuid, expectedHex) {
			return fmt.Errorf("could not remove ghost multipath device %s: UUID %q does not contain serial hex %q",
				device.Name(), uuid, expectedHex)
		}
	}
	Logc(ctx).WithFields(LogFields{
		"devicePath": device.Path(),
		"deviceUUID": uuid,
	}).Info("Attempting to remove ghost multipath device.")

	// Use UUID-addressed removal so the kernel atomically rejects the ioctl
	// if the dm minor was reassigned between the sysfs lookup and this call.
	if err := s.block.RemoveByDMUUID(ctx, uuid, true); err != nil {
		return fmt.Errorf("could not remove ghost multipath device %s: %w", device.Name(), err)
	}

	Logc(ctx).WithField("device", device.Name()).Info("Successfully removed ghost multipath device.")
	return nil
}

// resolveDevice walks the holders of each underlying device and returns the first instance
// where a holder of a single device is the multipath device.
// Even a single underlying device with a multipath device as a holder is sufficient.
func (s *service) resolveDevice(ctx context.Context, devices ...string) *Device {
	fields := LogFields{"devices": devices}
	Logc(ctx).WithFields(fields).Trace(">>>> mpath.resolveDevice")
	defer Logc(ctx).WithFields(fields).Trace("<<<< mpath.resolveDevice")

	// Devices here are the block device names of the underlying devices.
	// These act as a base for a mpath device when it appears.
	for _, name := range devices {
		holders, err := s.block.Holders(ctx, name)
		if err != nil {
			Logc(ctx).WithError(err).WithField("device", name).Debug("Could not list holders.")
			continue
		}

		// Walk all holders of each base device to see if the mpath device has appeared.
		for _, holder := range holders {
			dev, err := s.block.DeviceByName(ctx, holder)
			if err != nil {
				Logc(ctx).WithError(err).WithField("devices", devices).Debug("Could not read device.")
				continue
			}
			if dev == nil {
				Logc(ctx).WithError(err).WithField("devices", devices).Debug("Read device was nil.")
				continue
			}

			if dmInfo := dev.DMInfo(); dmInfo != nil && dmInfo.IsMpath() {
				Logc(ctx).WithFields(LogFields{
					"deviceName": dev.Name(),
					"devicePath": dev.Path(),
					"mapperName": dmInfo.Name(),
					"mapperPath": block.MapperPath(dmInfo.Name()),
				}).Info("Found multipath device.")
				return newDevice(dev, dmInfo)
			}
		}
	}

	return nil
}

// waitForDevice accepts a set of device paths and queries the state of the host until the multipath device can be
// found from at least 1 underlying device path. If a context deadline is set, that is prioritized.
// Once the kernel has discovered devices on a target, it will broadcast an event to udev which will then create the
// userspace /dev device. udev will then send a message to multipathd to group paths (relying on the device's WWID)
// into a multipath device. Multipathd will then ask the kernel to create a /dev/dm-* device for the new multipath map.
//
// tl;dr - kernel discovery -> uevent -> udev -> multipathd -> dm device -> /dev/mapper/ symlinks. All async.
//
// This poll adds robustness to the attachment process by absorbing transient errors caused by async events
// between the kernel, udev, multipathd, and Trident.
func (s *service) waitForDevice(ctx context.Context, devices ...string) (*Device, error) {
	fields := LogFields{"devices": devices}
	Logc(ctx).WithFields(fields).Trace(">>>> mpath.waitForDevice")
	defer Logc(ctx).WithFields(fields).Trace("<<<< mpath.waitForDevice")

	// First check immediately for the device. If we can find it now, return early.
	dev := s.resolveDevice(ctx, devices...)
	if dev != nil {
		return dev, nil
	}
	Logc(ctx).WithFields(fields).Debug("Multipath device not found; waiting for the host to create it.")

	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, ensureMapTimeout)
		defer cancel()
	}
	ticker := time.NewTicker(ensureMapInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ticker.C:
			if dev = s.resolveDevice(ctx, devices...); dev != nil {
				Logc(ctx).WithField("device", dev.Name()).Debug("Multipath device appeared after polling.")
				return dev, nil
			}
		}
	}
}

// verifySerial checks that the discovered dm device UUID of the multipath device contains the hex-encoded LUN serial.
// Accepts the service Device directly so the caller doesn't need to reach back to the adapter layer.
func (s *service) verifySerial(ctx context.Context, device *Device, serial string) error {
	if device == nil || serial == "" {
		return nil
	}

	fields := LogFields{
		"deviceName":   device.Name(),
		"devicePath":   device.Path(),
		"mapperName":   device.MapperName(),
		"mapperPath":   device.MapperPath(),
		"deviceSerial": serial,
	}
	Logc(ctx).WithFields(fields).Trace(">>>> mpath.verifySerial")
	defer Logc(ctx).WithFields(fields).Trace("<<<< mpath.verifySerial")

	dmUUID := device.ID()
	suffix := strings.TrimPrefix(strings.ToLower(dmUUID), "mpath-")
	serialHex := hex.EncodeToString([]byte(serial))
	if !strings.Contains(suffix, serialHex) {
		Logc(ctx).WithFields(fields).WithFields(LogFields{
			"serial":    serial,
			"dmUUID":    dmUUID,
			"serialHex": serialHex,
		}).Warn("Multipath device serial mismatch.")
		return fmt.Errorf("UUID %s does not contain serial hex %s", dmUUID, serialHex)
	}

	Logc(ctx).WithFields(fields).Debug("Multipath device serial verified.")
	return nil
}

func (s *service) ensureFlush(ctx context.Context, dmUUID string, force bool) error {
	fields := LogFields{"dmUUID": dmUUID, "force": force}
	Logc(ctx).WithFields(fields).Trace(">>>> mpath.ensureFlush")
	defer Logc(ctx).WithFields(fields).Trace("<<<< mpath.ensureFlush")

	checkErr := s.checkUsablePath(ctx, dmUUID)
	if checkErr != nil {
		Logc(ctx).WithFields(fields).WithError(checkErr).Warn("Multipath device is not ready for flush.")
		if !force {
			return checkErr
		}
	}
	if err := s.waitForFlush(ctx, dmUUID); err != nil {
		Logc(ctx).WithFields(fields).WithError(err).Warn("Failed to flush multipath device.")
		if IsNoUsablePathsError(checkErr) {
			return errors.Join(checkErr, err)
		}
		return err
	}
	return nil
}

// waitForFlush waits for the multipath device to be flushed.
// This absorbs transient "in use" errors.
func (s *service) waitForFlush(ctx context.Context, dmUUID string) error {
	fields := LogFields{"dmUUID": dmUUID}
	Logc(ctx).WithFields(fields).Trace(">>>> mpath.waitForFlush")
	defer Logc(ctx).WithFields(fields).Trace("<<<< mpath.waitForFlush")

	err := s.tryFlush(ctx, dmUUID)
	if err == nil {
		return nil
	}
	if !multipath.IsFlushDeviceInUseError(err) {
		return err
	}
	Logc(ctx).WithFields(fields).Debug("Multipath device still present; waiting for host to remove it.")

	// Multipath devices may hang on flush.
	// Always set a budget to avoid consuming the entire parent context budget.
	// A shorter parent deadline still wins via nested WithTimeout.
	ctx, cancel := context.WithTimeout(ctx, s.flushTimeout)
	defer cancel()
	ticker := time.NewTicker(flushMapInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("timed out waiting for flush: %w", err)
		case <-ticker.C:
			err = s.tryFlush(ctx, dmUUID)
			if err == nil {
				Logc(ctx).WithFields(fields).Debug("Multipath device flushed after polling.")
				return nil
			}
			if !multipath.IsFlushDeviceInUseError(err) {
				return err
			}
		}
	}
}

// tryFlush looks up the map by DM UUID, then removes it by WWID (dm UUID without the "mpath-" prefix).
func (s *service) tryFlush(ctx context.Context, dmUUID string) error {
	fields := LogFields{"dmUUID": dmUUID}
	Logc(ctx).WithFields(fields).Trace(">>>> mpath.tryFlush")
	defer Logc(ctx).WithFields(fields).Trace("<<<< mpath.tryFlush")

	if _, err := s.block.DeviceByDMUUID(ctx, dmUUID); err != nil {
		if block.IsDeviceNotFoundError(err) {
			Logc(ctx).WithFields(fields).Debug("Multipath device not found; skipping flush.")
			return nil
		}
		return err
	}
	flushKey := strings.TrimPrefix(strings.ToLower(dmUUID), "mpath-")
	if flushKey == "" {
		return errors.New("cannot flush with empty multipath ID")
	}

	if _, err := s.mpath.Flush(ctx, flushKey); err != nil {
		if multipath.IsFlushDeviceAlreadyGoneError(err) {
			Logc(ctx).WithFields(fields).Debug("Multipath device already gone.")
			return nil
		}
		Logc(ctx).WithFields(fields).WithError(err).Error("Failed to flush multipath device.")
		return err
	}
	return nil
}

// waitForExpand polls the dm device until its size reaches targetSizeBytes.
// The underlying SCSI paths must already be rescanned; this only resizes the multipath map.
// Convergence requires multiple consecutive stable size reads at the target size.
func (s *service) waitForExpand(ctx context.Context, dmUUID string, targetSizeBytes uint64) error {
	fields := LogFields{"dmUUID": dmUUID, "targetSizeBytes": targetSizeBytes}
	Logc(ctx).WithFields(fields).Trace(">>>> mpath.waitForExpand")
	defer Logc(ctx).WithFields(fields).Trace("<<<< mpath.waitForExpand")

	// Validate the specified minimum size.
	if targetSizeBytes == 0 {
		return errors.New("minimum size must be greater than 0")
	}

	// If the context doesn't have a timeout, add one.
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, expandMapTimeout)
		defer cancel()
	}
	timer := time.NewTimer(0) // First attempt fires immediately.
	defer timer.Stop()

	var (
		stableReads int
		knownDevice *block.Device
	)

	// This loop will continue until the context is done or the volume size has converged.
	// The size converges when the multipath device size is at or above the target size for a few consecutive reads.
	// If the context is done or the volume size has not converged after the default timeout, an error is returned.
	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("size below %d bytes: %w", targetSizeBytes, ctx.Err())

		case <-timer.C:
			// Schedule the next retry; the select will block until it fires or the context is done.
			timer.Reset(s.expandInterval)

			// Get the multipath dm device from the host.
			// This must always happen to mitigate race conditions with freshly appearing paths and devices.
			// Nothing is evicted or rescanned until the multipath device is found.
			device, err := s.block.DeviceByDMUUID(ctx, dmUUID)
			if err != nil {
				Logc(ctx).WithError(err).Warnf("Failed to get multipath device by uuid '%s'; retrying.", dmUUID)
				stableReads = 0
				continue
			}

			mapper := device.DMInfo()
			if mapper == nil {
				return errors.New("no mapper info")
			}
			if !mapper.IsMpath() {
				// If we're here, it's a catastrophic error - Trident (somehow) thinks the dm uuid is for a
				// non-mpath device. We can't resolve this.
				Logc(ctx).WithFields(fields).Warnf("Device with uuid '%s' is not a multipath device.", dmUUID)
				return errors.New("not a multipath device")
			}

			// Track what we had for the last known device.
			// If the device info changed, we have to reset the stable read
			// count and store what we just found.
			if knownDevice == nil || !device.IsEqual(knownDevice) {
				Logc(ctx).WithFields(LogFields{
					"currentDevice":  device,
					"previousDevice": knownDevice,
				}).Debug("Device state changed during volume expansion; resetting stable reads.")
				knownDevice = device
				stableReads = 0
			}
			observedSize := device.Size()

			// If the multipath device is undersized, resize it.
			if observedSize < targetSizeBytes {
				// mpath resize wants the device mapper name, not the path
				if err := s.mpath.Resize(ctx, mapper.Name()); err != nil {
					Logc(ctx).WithFields(fields).WithError(err).Warn("Failed to resize multipath map; retrying.")
				}
				stableReads = 0
				continue
			}

			// Multipath device is at or above target size — count a stable read.
			stableReads++
			fields = LogFields{"currentDevice": device, "numberOfReads": stableReads, "requiredReads": expandMapSteady}

			// If stable reads are less than required, continue to the next iteration. Otherwise, return success.
			if stableReads < expandMapSteady {
				Logc(ctx).WithFields(fields).
					Debug("Multipath device at target size; re-reading size to confirm size convergence.")
				continue
			}

			Logc(ctx).WithFields(fields).Info("Multipath device expanded.")
			return nil
		}
	}
}

// parseFindMultipathsValue extracts the find_multipaths setting from the
// multipathd "show config" output.  Returns the normalized value ("no", "yes",
// "smart", "greedy", "strict") or "" if not found.
func parseFindMultipathsValue(config string) string {
	match := findMultipathsRe.FindStringSubmatch(config)
	if len(match) < 2 {
		return ""
	}
	v := match[1]
	switch v {
	case "off":
		return "no"
	case "on":
		return "yes"
	default:
		return v
	}
}
