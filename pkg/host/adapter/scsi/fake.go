// Copyright 2026 NetApp, Inc. All Rights Reserved.

//go:build linux

// NOTE on the build tag: like the block fake, this reuses the real adapter's
// sysfs path constructors (constructClassPath, constructDevicePath, ...) and
// its read parser (deviceForAddress, serialForAddress, ...), which live in
// scsi_linux.go. That pins the fake to linux until the design-doc §7 extraction
// moves those pure afero→struct helpers into platform-neutral files. The
// Stage* seeders below are otherwise platform-neutral.

package scsi

import (
	"context"
	"math"
	"path/filepath"

	"github.com/spf13/afero"

	"github.com/netapp/trident/pkg/host/test"
)

// FakeAdapter is an in-memory scsi.Adapter for service- and driver-level tests.
// It embeds the REAL adapter wired to a shared *test.FakeHost, so:
//
//   - Reads (Hosts, AddressesForHost, DevicesByWWID, DeviceByAddress,
//     UnitSerialForAddress) run the production sysfs parser over the host's
//     afero substrate.
//   - The sysfs-write verbs (ScanByAddress, ScanAll, DeviceRescan) are real
//     writes to the seeded magic files; they succeed but synthesize nothing —
//     stage the device you expect discovery to find.
//   - DeviceRemove is overridden to model the one kernel side effect afero
//     cannot produce: writing to .../delete tears the device tree out of sysfs.
//
// Unlike block, scsi has no exec seam — every operation is an afero read/write —
// so there are no command handlers to register.
var _ Adapter = (*FakeAdapter)(nil)

type FakeAdapter struct {
	Adapter
	fh *test.FakeHost
}

// NewFake builds a scsi FakeAdapter over the shared host.
func NewFake(fh *test.FakeHost) *FakeAdapter {
	return &FakeAdapter{
		Adapter: New(fh),
		fh:      fh,
	}
}

// FakeHost exposes the shared host so callers can compose multiple adapters
// over one substrate.
func (fa *FakeAdapter) FakeHost() *test.FakeHost { return fa.fh }

// fakeLayout reuses the real adapter's path constructors (chroot = "") so the
// fake writer and the real parser share one definition of the sysfs layout.
var fakeLayout = &adapter{}

// busDevicesPath is the flat H:C:T:L listing AddressesForHost enumerates. The
// real adapter builds it inline (no constructor), so it is duplicated here.
const busDevicesPath = "/sys/bus/scsi/devices"

// DeviceSpec describes a staged SCSI device's identity and metadata.
type DeviceSpec struct {
	WWID   string // device/wwid (VPD pg83 id, e.g. "naa.600a098...")
	Serial string // VPD pg80 unit serial; empty => no vpd_pg80 file
	Vendor string // device/vendor
	Model  string // device/model
	State  State  // device/state; empty => running
	Block  string // kernel block name under device/block/ (e.g. "sda"); empty => none
}

// ---- Stage* seeders (write the shared substrate) -------------------------

// StageHost seeds a SCSI host (with its scan magic file) that carries no
// devices, so Hosts() reports it.
func (fa *FakeAdapter) StageHost(host int) {
	fa.fh.Stage(func(fs afero.Fs) {
		_ = fakeWriteFile(fs, fakeLayout.constructHostScanPath(host), nil)
	})
}

// StageDevice seeds a present SCSI device at H:C:T:L: its host + scan file, the
// flat /sys/bus/scsi/devices listing, the device identity/metadata attributes,
// the rescan/delete magic files, an optional vpd_pg80 serial, and an optional
// block-device name.
func (fa *FakeAdapter) StageDevice(host, channel, target, lun int, spec DeviceSpec) {
	addr := Address{host: host, channel: channel, target: target, lun: lun}
	if spec.State == "" {
		spec.State = StateRunning
	}
	fa.fh.Stage(func(fs afero.Fs) {
		// Host + scan magic file.
		_ = fakeWriteFile(fs, fakeLayout.constructHostScanPath(host), nil)

		// Flat address listing used by AddressesForHost.
		_ = fs.MkdirAll(filepath.Join(busDevicesPath, addr.String()), 0o755)

		// Identity + metadata under .../device.
		base := fakeLayout.constructDevicePath(addr)
		_ = fakeWriteFile(fs, filepath.Join(base, "wwid"), []byte(spec.WWID+"\n"))
		_ = fakeWriteFile(fs, filepath.Join(base, "vendor"), []byte(spec.Vendor+"\n"))
		_ = fakeWriteFile(fs, filepath.Join(base, "model"), []byte(spec.Model+"\n"))
		_ = fakeWriteFile(fs, filepath.Join(base, "state"), []byte(string(spec.State)+"\n"))

		// Magic write files (must exist for the real verbs to open them).
		_ = fakeWriteFile(fs, fakeLayout.constructDeviceRescanPath(addr), nil)
		_ = fakeWriteFile(fs, fakeLayout.constructDeviceDeletePath(addr), nil)

		// VPD page 80 serial: 4-byte header (qualifier, 0x80, big-endian len)
		// then the ASCII serial — the layout serialForAddress parses.
		if spec.Serial != "" {
			n := len(spec.Serial)
			if n > math.MaxUint8 {
				panic("fake scsi: serial exceeds VPD page 80 max length of 255")
			}
			data := append([]byte{0x00, 0x80, 0x00, byte(n)}, []byte(spec.Serial)...)
			_ = fakeWriteFile(fs, fakeLayout.constructDeviceUnitSerialPath(addr), data)
		}

		// Kernel-assigned block device name.
		if spec.Block != "" {
			_ = fs.MkdirAll(filepath.Join(fakeLayout.constructDeviceBlockPath(addr), spec.Block), 0o755)
		}
	})
}

// ---- overridden verb (kernel side effect) --------------------------------

// DeviceRemove delegates to the real adapter (which writes "1" to .../delete,
// exercising the real path construction and failing with ResourceNotFound when
// the device is absent) and then models the kernel side effect: the device
// disappears from both /sys/class/scsi_device and /sys/bus/scsi/devices.
func (fa *FakeAdapter) DeviceRemove(ctx context.Context, host, channel, target, lun int) error {
	if err := fa.Adapter.DeviceRemove(ctx, host, channel, target, lun); err != nil {
		return err
	}
	addr := Address{host: host, channel: channel, target: target, lun: lun}
	fa.fh.Stage(func(fs afero.Fs) {
		// constructDevicePath => /sys/class/scsi_device/<addr>/device; its parent
		// is the whole device node.
		_ = fs.RemoveAll(filepath.Dir(fakeLayout.constructDevicePath(addr)))
		_ = fs.RemoveAll(filepath.Join(busDevicesPath, addr.String()))
	})
	return nil
}

// ---- helpers -------------------------------------------------------------

func fakeWriteFile(fs afero.Fs, path string, content []byte) error {
	if err := fs.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return afero.WriteFile(fs, path, content, 0o644)
}
