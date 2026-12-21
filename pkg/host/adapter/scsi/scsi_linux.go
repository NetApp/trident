// Copyright 2026 NetApp, Inc. All Rights Reserved.

package scsi

import (
	"context"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/spf13/afero"

	. "github.com/netapp/trident/logging"
)

// ScanWildcard is a special value that signals for a wildcard
// scan with the different SCSI scan components (C:T:L).
const scanWildcard = -1

// ScanByAddress initiates a SCSI bus for a LUN, in a target, on a channel, through a host.
// If a negative value is supplied for the host or LUN, it fails.
func (a *adapter) ScanByAddress(ctx context.Context, host, channel, target, lun int) error {
	fields := LogFields{
		"host":    host,
		"channel": channel,
		"target":  target,
		"lun":     lun,
	}
	Logc(ctx).WithFields(fields).Trace(">>>> scsi_linux.ScanByAddress")
	defer Logc(ctx).WithFields(fields).Trace("<<<< scsi_linux.ScanByAddress")

	// We can't initiate scans for a non-existent host for a non-existent LUN.
	// If the intent is to wildcard scan a host, use ScanAll instead.
	if host < 0 || lun < 0 {
		return fmt.Errorf("invalid values: host '%d', lun '%d'", host, lun)
	}

	return a.scan(ctx, host, channel, target, lun)
}

// ScanAll initiates a SCSI bus wildcard scan for all LUNs.
func (a *adapter) ScanAll(ctx context.Context, host int) error {
	fields := LogFields{"host": host}
	Logc(ctx).WithFields(fields).Trace(">>>> scsi_linux.ScanAll")
	defer Logc(ctx).WithFields(fields).Trace("<<<< scsi_linux.ScanAll")

	if host < 0 {
		return fmt.Errorf("invalid host value '%d'", host)
	}

	return a.scan(ctx, host, scanWildcard, scanWildcard, scanWildcard)
}

func (a *adapter) Hosts(ctx context.Context) ([]int, error) {
	Logc(ctx).Trace(">>>> scsi_linux.Hosts")
	defer Logc(ctx).Trace("<<<< scsi_linux.Hosts")

	base := filepath.Join(a.chrt, "/sys/class/scsi_host")
	entries, err := afero.ReadDir(a.fs, base)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, &ResourceNotFoundError{rsc: base, err: err}
		}
		// Failure to read even a single SCSI host is catastrophic - no SCSI devices
		// can be present on the host in a meaningful manner if the hosts are down.
		// Fail.
		return nil, err
	}

	var hosts []int
	for _, entry := range entries {
		// Parse host number from entry name and append to hosts slice
		name := entry.Name()
		if !strings.HasPrefix(name, "host") {
			continue
		}

		// Grab the host #. E.g., for "host2", extract "2"
		n, err := strconv.Atoi(strings.TrimPrefix(name, "host"))
		if err != nil {
			continue
		}
		hosts = append(hosts, n)
	}

	if len(hosts) == 0 {
		return nil, &ResourceNotFoundError{rsc: base, err: fmt.Errorf("no SCSI hosts found")}
	}

	return hosts, nil
}

func (a *adapter) AddressesForHost(ctx context.Context, host int) ([]Address, error) {
	fields := LogFields{"host": host}
	Logc(ctx).WithFields(fields).Trace(">>>> scsi_linux.AddressesForHost")
	defer Logc(ctx).WithFields(fields).Trace("<<<< scsi_linux.AddressesForHost")

	// Use /sys/bus/scsi/devices/ which lists all SCSI devices as flat H:C:T:L entries,
	// regardless of transport (iSCSI, FC, etc.). The previous approach walked
	// /sys/class/scsi_host/hostN/device/target*, which doesn't work for iSCSI because
	// target directories live under session subdirectories, not directly under device/.
	base := filepath.Join(a.chrt, "/sys/bus/scsi/devices")
	entries, err := afero.ReadDir(a.fs, base)
	if err != nil {
		return nil, err
	}

	addrs := make([]Address, 0)
	for _, entry := range entries {
		addr, err := parseAddress(entry.Name())
		if err != nil || addr.Host() != host {
			continue
		}
		addrs = append(addrs, addr)
	}

	return addrs, nil
}

func (a *adapter) DevicesByWWID(ctx context.Context, wwid string) ([]*Device, error) {
	fields := LogFields{"wwid": wwid}
	Logc(ctx).WithFields(fields).Trace(">>>> scsi_linux.DevicesByWWID")
	defer Logc(ctx).WithFields(fields).Trace("<<<< scsi_linux.DevicesByWWID")

	if wwid == "" {
		return nil, fmt.Errorf("wwid is required")
	}

	// Glob /sys/class/scsi_device/*/device/wwid and match against the target WWID.
	base := a.constructClassPath()
	pattern := filepath.Join(base, "*", "device", "wwid")
	matches, err := afero.Glob(a.fs, pattern)
	if err != nil {
		if os.IsNotExist(err) {
			Logc(ctx).WithFields(fields).Debug("SCSI device class path not present.")
			return nil, &ResourceNotFoundError{rsc: base, err: err}
		}
		return nil, fmt.Errorf("globbing %s: %w", pattern, err)
	}

	var devices []*Device
	for _, wwidPath := range matches {
		contents, err := readSysfsFile(a.fs, wwidPath)
		if err != nil || contents != wwid {
			continue
		}

		// Extract the H:C:T:L address from the path.
		// wwidPath looks like: /sys/class/scsi_device/6:0:0:0/device/wwid
		// We want "6:0:0:0" which is 3 directories up from wwid.
		addrDir := filepath.Base(filepath.Dir(filepath.Dir(wwidPath)))
		addr, err := parseAddress(addrDir)
		if err != nil {
			Logc(ctx).WithField("path", wwidPath).WithError(err).Debug("Could not parse SCSI address; skipping.")
			continue
		}

		dev, err := a.deviceForAddress(ctx, addr)
		if err != nil {
			Logc(ctx).WithField("address", addr).WithError(err).Debug("Could not read SCSI device; skipping.")
			continue
		}

		devices = append(devices, dev)
	}

	if len(devices) == 0 {
		return nil, &ResourceNotFoundError{rsc: base, err: fmt.Errorf("no SCSI devices found by WWID: %s", wwid)}
	}

	Logc(ctx).WithFields(fields).WithField("count", len(devices)).Debug("Found SCSI devices by WWID.")
	return devices, nil
}

// DeviceByAddress reads SCSI device attributes from sysfs for the given H:C:T:L address.
// All reads are from /sys/class/scsi_device/<H:C:T:L>/device/ - staying within the SCSI subsystem.
func (a *adapter) DeviceByAddress(ctx context.Context, host int, channel int, target int, lun int) (*Device, error) {
	fields := LogFields{
		"host":    host,
		"channel": channel,
		"target":  target,
		"lun":     lun,
	}
	Logc(ctx).WithFields(fields).Trace(">>>> scsi_linux.DeviceByAddress")
	defer Logc(ctx).WithFields(fields).Trace("<<<< scsi_linux.DeviceByAddress")
	addr := Address{
		host:    host,
		channel: channel,
		target:  target,
		lun:     lun,
	}

	return a.deviceForAddress(ctx, addr)
}

func (a *adapter) DeviceRescan(ctx context.Context, host int, channel int, target int, lun int) error {
	addr := Address{
		host:    host,
		channel: channel,
		target:  target,
		lun:     lun,
	}
	fields := LogFields{"address": addr.String()}
	Logc(ctx).WithFields(fields).Trace(">>>> scsi_linux.DeviceRescan")
	defer Logc(ctx).WithFields(fields).Trace("<<<< scsi_linux.DeviceRescan")

	path := a.constructDeviceRescanPath(addr)
	f, err := a.fs.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o200)
	if err != nil {
		if os.IsNotExist(err) {
			return &ResourceNotFoundError{rsc: path, err: err}
		}
		return err
	}
	defer func() { _ = f.Close() }()

	bytesWritten, err := f.WriteString("1")
	if err != nil {
		if os.IsNotExist(err) {
			return &ResourceNotFoundError{rsc: path, err: err}
		}
		return err
	}
	if bytesWritten == 0 {
		return fmt.Errorf("no data written to %s", path)
	}

	return nil
}

// DeviceRemove initiates a SCSI device removal for a given SCSI host, channel, target and LUN ID.
func (a *adapter) DeviceRemove(ctx context.Context, host int, channel int, target int, lun int) error {
	addr := Address{
		host:    host,
		channel: channel,
		target:  target,
		lun:     lun,
	}
	fields := LogFields{
		"address": addr.String(),
	}
	Logc(ctx).WithFields(fields).Trace(">>>> scsi_linux.DeviceRemove")
	defer Logc(ctx).WithFields(fields).Trace("<<<< scsi_linux.DeviceRemove")

	path := a.constructDeviceDeletePath(addr)
	f, err := a.fs.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o200)
	if err != nil {
		if os.IsNotExist(err) {
			return &ResourceNotFoundError{rsc: path, err: err}
		}
		return err
	}
	defer func() { _ = f.Close() }()

	bytesWritten, err := f.WriteString("1")
	if err != nil {
		return &DeviceDeleteError{err: err, addr: addr.String()}
	}
	if bytesWritten == 0 {
		return &DeviceDeleteError{err: fmt.Errorf("no data written to %s", path), addr: addr.String()}
	}

	return nil
}

func (a *adapter) UnitSerialForAddress(ctx context.Context, host int, channel int, target int, lun int) (string, error) {
	addr := Address{
		host:    host,
		channel: channel,
		target:  target,
		lun:     lun,
	}
	fields := LogFields{"address": addr.String()}
	Logc(ctx).WithFields(fields).Trace(">>>> scsi_linux.UnitSerialForAddress")
	defer Logc(ctx).WithFields(fields).Trace("<<<< scsi_linux.UnitSerialForAddress")
	if !addr.IsValid() {
		return "", fmt.Errorf("invalid address %s to find serial number", addr.String())
	}

	return a.serialForAddress(ctx, addr)
}

// scan accepts an Address and performs a scan on the host.
// If the Channel, Target or LUN in the Address is negative, a wildcard scan is performed.
func (a *adapter) scan(ctx context.Context, host int, channel int, target int, lun int) error {
	fields := LogFields{"host": host, "channel": channel, "target": target, "lun": lun}
	Logc(ctx).WithFields(fields).Trace(">>>> scsi_linux.scan")
	defer Logc(ctx).WithFields(fields).Trace("<<<< scsi_linux.scan")

	if host < 0 {
		return fmt.Errorf("invalid host '%d' specified for scanning", host)
	}

	// Construct the scan command string.
	mk := func(v int) string {
		// If v is -1, use "-" to indicate all LUNs.
		if v <= scanWildcard {
			return "-"
		}
		return strconv.Itoa(v)
	}
	scanCmd := fmt.Sprintf("%s %s %s", mk(channel), mk(target), mk(lun))
	fields["scanCmd"] = scanCmd

	path := a.constructHostScanPath(host)
	f, err := a.fs.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o200)
	if err != nil {
		if os.IsNotExist(err) {
			return &ResourceNotFoundError{rsc: path, err: err}
		}
		return err
	}
	defer func() { _ = f.Close() }()

	bytesWritten, err := f.WriteString(scanCmd)
	if err != nil {
		return err
	}
	if bytesWritten == 0 {
		return fmt.Errorf("no data written to %s", path)
	}

	return nil
}

// DeviceForAddress reads SCSI device attributes from sysfs for the given H:C:T:L address.
// All reads are from /sys/class/scsi_device/<H:C:T:L>/device/ - staying within the SCSI subsystem.
func (a *adapter) deviceForAddress(ctx context.Context, addr Address) (*Device, error) {
	fields := LogFields{"address": addr.String()}
	Logc(ctx).WithFields(fields).Trace(">>>> scsi_linux.deviceForAddress")
	defer Logc(ctx).WithFields(fields).Trace("<<<< scsi_linux.deviceForAddress")

	// Verify the SCSI device exists at this address.
	base := a.constructDevicePath(addr)
	if _, err := a.fs.Stat(base); err != nil {
		if os.IsNotExist(err) {
			Logc(ctx).WithFields(fields).Debug("SCSI device not found.")
			return nil, &ResourceNotFoundError{rsc: base, err: err}
		}
		return nil, fmt.Errorf("failed to stat SCSI device at %s: %w", addr, err)
	}

	// Read SCSI identity and metadata attributes.
	serial, serialErr := a.serialForAddress(ctx, addr)
	if serialErr != nil {
		Logc(ctx).WithFields(fields).
			WithError(serialErr).Debug("Could not read unit serial (vpd_pg80); continuing...")
	}
	wwid := readSysfsAttr(a.fs, filepath.Join(base, "wwid"))
	vendor := readSysfsAttr(a.fs, filepath.Join(base, "vendor"))
	model := readSysfsAttr(a.fs, filepath.Join(base, "model"))
	state := readSysfsAttr(a.fs, filepath.Join(base, "state"))
	block := a.blockName(addr)

	dev := &Device{
		address: addr,
		serial:  serial,
		wwid:    wwid,
		block:   block,
		vendor:  vendor,
		model:   model,
		state:   State(state),
	}

	Logc(ctx).WithField("deviceInfo", dev).Debug("SCSI device information gathered.")
	return dev, nil
}

// serialForAddress reads the SCSI VPD page 80 LUN serial number from sysfs.
//
// The vpd_pg80 file is a binary blob with a 4-byte header:
//
//	byte 0:   peripheral qualifier + device type
//	byte 1:   page code (must be 0x80)
//	bytes 2-3: serial number length (big-endian uint16)
//	bytes 4+:  ASCII serial number
func (a *adapter) serialForAddress(ctx context.Context, addr Address) (string, error) {
	Logc(ctx).Trace(">>>> scsi_linux.serialForAddress")
	defer Logc(ctx).Trace("<<<< scsi_linux.serialForAddress")

	b, err := afero.ReadFile(a.fs, a.constructDeviceUnitSerialPath(addr))
	if err != nil {
		return "", err
	}

	// Validate the VPD page 80 header.
	if len(b) < 4 {
		return "", fmt.Errorf("VPD page 80 too short (%d bytes)", len(b))
	}
	if b[1] != 0x80 {
		return "", fmt.Errorf("VPD page 80 bad page code: 0x%02x", b[1])
	}
	length := int(binary.BigEndian.Uint16(b[2:4]))
	if len(b) < length+4 {
		return "", fmt.Errorf("VPD page 80 length mismatch: header says %d, got %d bytes", length+4, len(b))
	}
	// Accept a buffer at least as long as the header claims. Use only the declared
	// serial bytes, and trim trailing spaces/NULs from that slice. Extra bytes past
	// length+4 are ignored.
	serial := string(b[4 : 4+length])
	return strings.TrimRight(serial, " \x00"), nil
}

// blockName reads the kernel-assigned block device name (e.g. "sda") for a SCSI address.
// The kernel creates exactly one entry under device/block/ per SCSI logical unit.
// Returns "" if the directory doesn't exist or is empty (device may be mid-scan).
func (a *adapter) blockName(addr Address) string {
	f, err := a.fs.Open(a.constructDeviceBlockPath(addr))
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()

	names, err := f.Readdirnames(1)
	if err != nil || len(names) == 0 {
		return ""
	}
	return names[0]
}

// deviceState reads only the runtime state file for a SCSI device.
func (a *adapter) deviceState(ctx context.Context, addr Address) (State, error) {
	Logc(ctx).Trace(">>>> scsi_linux.deviceState")
	defer Logc(ctx).Trace("<<<< scsi_linux.deviceState")

	state := readSysfsAttr(a.fs, filepath.Join(a.constructDevicePath(addr), "state"))
	if state == "" {
		return "", fmt.Errorf("could not read state for SCSI device at %s", addr)
	}
	return State(state), nil
}

// constructClassPath assembles the sysfs base path for the SCSI device class.
// This is unique to SCSI, and useful in situations SCSI device lookup is reuqired.
//
// Example: /sys/class/scsi_device/
func (a *adapter) constructClassPath() string {
	return filepath.Join(
		a.chrt,
		"/sys/class/scsi_device",
	)
}

// constructDevicePath assembles the sysfs base path for SCSI device attributes (importantly,
// not /sys/block or /addr/ paths).
//
// Example: /sys/class/scsi_device/X:Y:Z:L/device/
// where X=Host, Y=Channel, Z=Target, L=LUN_ID
//
// Attributes available under this path include:
//
//	vendor, model, state, wwid, vpd_pg80, vpd_pg83, etc.
func (a *adapter) constructDevicePath(addr Address) string {
	return filepath.Join(
		a.constructClassPath(),
		fmt.Sprintf("%d:%d:%d:%d", addr.Host(), addr.Channel(), addr.Target(), addr.LUN()),
		"device",
	)
}

// constructDeviceBlockPath assembles the sysfs path to the block devices
// for a given SCSI address.
// Example: /sys/class/scsi_device/H:C:T:L/device/block/
func (a *adapter) constructDeviceBlockPath(addr Address) string {
	return filepath.Join(
		a.constructDevicePath(addr),
		"block",
	)
}

// constructDeviceRescanPath assembles the sysfs path to the rescan file.
//
// Example: /sys/class/scsi_device/X:Y:Z:L/device/rescan
func (a *adapter) constructDeviceRescanPath(addr Address) string {
	return filepath.Join(
		a.constructDevicePath(addr),
		"rescan",
	)
}

// constructDeviceDeletePath assembles the sysfs path to the delete file.
//
// Example: /sys/class/scsi_device/X:Y:Z:L/device/delete
// X=Host, Y=Channel, Z=Target, L=LUN_ID
func (a *adapter) constructDeviceDeletePath(addr Address) string {
	return filepath.Join(
		a.constructDevicePath(addr),
		"delete",
	)
}

// constructDeviceUnitSerialPath assembles the sysfs path to the vpd_pg80 file.
//
// Example: /sys/class/scsi_device/X:Y:Z:L/device/vpd_pg80
// X=Host, Y=Channel, Z=Target, L=LUN_ID
func (a *adapter) constructDeviceUnitSerialPath(addr Address) string {
	return filepath.Join(
		a.constructDevicePath(addr),
		"vpd_pg80",
	)
}

// constructHostPath assembles the sysfs path for a scsi host.
//
// Example: /sys/class/scsi_host/hostX
// X=HostID
func (a *adapter) constructHostPath(host int) string {
	return filepath.Join(
		a.chrt,
		"/sys/class/scsi_host",
		fmt.Sprintf("host%d", host),
	)
}

// constructHostScanPath assembles the sysfs path to the scan file.
//
// Example: /sys/class/scsi_host/hostX/scan
// where X=Host
func (a *adapter) constructHostScanPath(host int) string {
	return filepath.Join(
		a.constructHostPath(host),
		"scan",
	)
}

// readSysfsFile reads a sysfs text attribute and returns its trimmed content.
// A missing file returns ("", nil). In sysfs a missing attribute, means the
// kernel doesn't expose it for this object.
func readSysfsFile(fs afero.Fs, path string) (string, error) {
	b, err := afero.ReadFile(fs, path)
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil
		}
		return "", err
	}
	return strings.TrimSpace(string(b)), nil
}

// readSysfsAttr reads a sysfs text attribute and returns its trimmed content.
// On any error, including the file not existing, it returns "".
func readSysfsAttr(fs afero.Fs, path string) string {
	b, err := afero.ReadFile(fs, path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}
