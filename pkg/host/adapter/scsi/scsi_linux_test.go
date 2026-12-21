// Copyright 2026 NetApp, Inc. All Rights Reserved.

package scsi

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/afero"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newTestAdapter(t *testing.T) (Adapter, afero.Fs) {
	t.Helper()
	fs := afero.NewMemMapFs()
	a := New(fs)
	return a, fs
}

func writeFile(t *testing.T, fs afero.Fs, path, content string) {
	t.Helper()
	require.NoError(t, fs.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, afero.WriteFile(fs, path, []byte(content), 0o644))
}

func writeBytes(t *testing.T, fs afero.Fs, path string, data []byte) {
	t.Helper()
	require.NoError(t, fs.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, afero.WriteFile(fs, path, data, 0o644))
}

// mkSCSIHost creates the /sys/class/scsi_host/hostN directory.
func mkSCSIHost(t *testing.T, fs afero.Fs, host int) {
	t.Helper()
	require.NoError(t, fs.MkdirAll(
		filepath.Join("/sys/class/scsi_host", fmt.Sprintf("host%d", host)),
		0o755,
	))
}

// mkSCSIAddress creates an address directory under /sys/bus/scsi/devices/H:C:T:L/
// which is the flat listing used by the SCSI adapter to enumerate devices.
func mkSCSIAddress(t *testing.T, fs afero.Fs, addr Address) {
	t.Helper()
	mkSCSIHost(t, fs, addr.Host())
	path := filepath.Join("/sys/bus/scsi/devices", addr.String())
	require.NoError(t, fs.MkdirAll(path, 0o755))
}

// mkSCSIBlockDevice creates a block device entry under a SCSI address.
// Path: /sys/class/scsi_device/H:C:T:L/device/block/sdX/
func mkSCSIBlockDevice(t *testing.T, fs afero.Fs, addr Address, devName string) {
	t.Helper()
	path := filepath.Join(
		"/sys/class/scsi_device",
		addr.String(),
		"device",
		"block",
		devName,
	)
	require.NoError(t, fs.MkdirAll(path, 0o755))
}

// mkSCSIDeviceAttrs creates the /sys/class/scsi_device/H:C:T:L/device/ tree
// with the given attributes.
func mkSCSIDeviceAttrs(t *testing.T, fs afero.Fs, addr Address, attrs map[string]string) {
	t.Helper()
	base := filepath.Join("/sys/class/scsi_device", addr.String(), "device")
	require.NoError(t, fs.MkdirAll(base, 0o755))
	for name, content := range attrs {
		writeFile(t, fs, filepath.Join(base, name), content)
	}
}

// mkVPDPg80 creates a vpd_pg80 binary file with a 4-byte header followed by the serial.
//
// VPD page 80 format:
//
//	byte 0:   peripheral qualifier + device type (0x00 for disk)
//	byte 1:   page code (0x80)
//	bytes 2-3: serial number length (big-endian uint16)
//	bytes 4+:  ASCII serial number
func mkVPDPg80(t *testing.T, fs afero.Fs, addr Address, serial string) {
	t.Helper()
	base := filepath.Join("/sys/class/scsi_device", addr.String(), "device")
	data := append([]byte{0x00, 0x80, 0x00, byte(len(serial))}, []byte(serial)...)
	writeBytes(t, fs, filepath.Join(base, "vpd_pg80"), data)
}

// mkScanFile creates the scan file under /sys/class/scsi_host/hostH/scan.
func mkScanFile(t *testing.T, fs afero.Fs, host int) {
	t.Helper()
	writeFile(t, fs, filepath.Join("/sys/class/scsi_host", fmt.Sprintf("host%d", host), "scan"), "")
}

// mkRescanFile creates the rescan file under /sys/class/scsi_device/H:C:T:L/device/rescan.
func mkRescanFile(t *testing.T, fs afero.Fs, addr Address) {
	t.Helper()
	writeFile(t, fs, filepath.Join("/sys/class/scsi_device", addr.String(), "device", "rescan"), "")
}

// mkDeleteFile creates the delete file under /sys/class/scsi_device/H:C:T:L/device/delete.
func mkDeleteFile(t *testing.T, fs afero.Fs, addr Address) {
	t.Helper()
	writeFile(t, fs, filepath.Join("/sys/class/scsi_device", addr.String(), "device", "delete"), "")
}

func TestHosts_MultipleHosts(t *testing.T) {
	a, fs := newTestAdapter(t)
	mkSCSIHost(t, fs, 0)
	mkSCSIHost(t, fs, 2)
	mkSCSIHost(t, fs, 5)

	hosts, err := a.Hosts(context.Background())
	require.NoError(t, err)
	assert.ElementsMatch(t, []int{0, 2, 5}, hosts)
}

func TestHosts_NoHosts(t *testing.T) {
	a, fs := newTestAdapter(t)
	require.NoError(t, fs.MkdirAll("/sys/class/scsi_host", 0o755))

	hosts, err := a.Hosts(context.Background())
	require.Error(t, err)
	assert.Nil(t, hosts)
	assert.True(t, IsResourceNotFoundError(err))
}

func TestHosts_DirNotExist(t *testing.T) {
	a, _ := newTestAdapter(t)

	hosts, err := a.Hosts(context.Background())
	require.Error(t, err)
	assert.Nil(t, hosts)
}

func TestHosts_SkipsNonHostEntries(t *testing.T) {
	a, fs := newTestAdapter(t)
	mkSCSIHost(t, fs, 1)
	// Create some non-host entries
	require.NoError(t, fs.MkdirAll("/sys/class/scsi_host/iscsi_host1", 0o755))
	require.NoError(t, fs.MkdirAll("/sys/class/scsi_host/something_else", 0o755))

	hosts, err := a.Hosts(context.Background())
	require.NoError(t, err)
	assert.Equal(t, []int{1}, hosts)
}

func TestHosts_SkipsMalformedHostNumber(t *testing.T) {
	a, fs := newTestAdapter(t)
	mkSCSIHost(t, fs, 3)
	require.NoError(t, fs.MkdirAll("/sys/class/scsi_host/hostabc", 0o755))

	hosts, err := a.Hosts(context.Background())
	require.NoError(t, err)
	assert.Equal(t, []int{3}, hosts)
}

func TestAddressesForHost_SingleTarget(t *testing.T) {
	a, fs := newTestAdapter(t)
	addr := Address{host: 2, channel: 0, target: 0, lun: 0}
	mkSCSIAddress(t, fs, addr)

	addrs, err := a.AddressesForHost(context.Background(), 2)
	require.NoError(t, err)
	require.Len(t, addrs, 1)
	assert.Equal(t, addr, addrs[0])
}

func TestAddressesForHost_MultipleLUNs(t *testing.T) {
	a, fs := newTestAdapter(t)
	mkSCSIAddress(t, fs, Address{host: 5, channel: 0, target: 0, lun: 0})
	mkSCSIAddress(t, fs, Address{host: 5, channel: 0, target: 0, lun: 1})
	mkSCSIAddress(t, fs, Address{host: 5, channel: 0, target: 0, lun: 2})

	addrs, err := a.AddressesForHost(context.Background(), 5)
	require.NoError(t, err)
	assert.Len(t, addrs, 3)
}

func TestAddressesForHost_MultipleTargets(t *testing.T) {
	a, fs := newTestAdapter(t)
	mkSCSIAddress(t, fs, Address{host: 1, channel: 0, target: 0, lun: 0})
	mkSCSIAddress(t, fs, Address{host: 1, channel: 0, target: 1, lun: 0})

	addrs, err := a.AddressesForHost(context.Background(), 1)
	require.NoError(t, err)
	assert.Len(t, addrs, 2)
}

func TestAddressesForHost_DirNotExist(t *testing.T) {
	a, _ := newTestAdapter(t)

	addrs, err := a.AddressesForHost(context.Background(), 99)
	require.Error(t, err)
	assert.Nil(t, addrs)
}

func TestAddressesForHost_NoDevicesForHost(t *testing.T) {
	a, fs := newTestAdapter(t)
	// /sys/bus/scsi/devices/ exists but has no entries for host 0.
	mkSCSIAddress(t, fs, Address{host: 5, channel: 0, target: 0, lun: 0})

	addrs, err := a.AddressesForHost(context.Background(), 0)
	require.NoError(t, err)
	assert.Empty(t, addrs)
}

func TestDeviceForAddress_FullDevice(t *testing.T) {
	a, fs := newTestAdapter(t)
	addr := Address{host: 2, channel: 0, target: 3, lun: 0}
	mkSCSIDeviceAttrs(t, fs, addr, map[string]string{
		"vendor": "NETAPP  ",
		"model":  "LUN C55  ",
		"state":  "running",
		"wwid":   "naa.600a098038303753735f4a586e4e7049",
	})
	mkVPDPg80(t, fs, addr, "SERIAL123")

	dev, err := a.DeviceByAddress(context.Background(), addr.Host(), addr.Channel(), addr.Target(), addr.LUN())
	require.NoError(t, err)
	assert.Equal(t, addr, dev.Address())
	assert.Equal(t, "NETAPP", dev.Vendor())
	assert.Equal(t, "LUN C55", dev.Model())
	assert.Equal(t, State("running"), dev.State())
	assert.True(t, dev.State().IsRunning())
	assert.Equal(t, "naa.600a098038303753735f4a586e4e7049", dev.WWID())
	assert.Equal(t, "SERIAL123", dev.Serial())
}

func TestDeviceForAddress_MissingOptionalAttributes(t *testing.T) {
	a, fs := newTestAdapter(t)
	addr := Address{host: 1, channel: 0, target: 0, lun: 0}
	// Create device directory but no attribute files.
	require.NoError(t, fs.MkdirAll(
		filepath.Join("/sys/class/scsi_device", addr.String(), "device"), 0o755,
	))

	dev, err := a.DeviceByAddress(context.Background(), addr.Host(), addr.Channel(), addr.Target(), addr.LUN())
	require.NoError(t, err)
	assert.Equal(t, addr, dev.Address())
	assert.Empty(t, dev.Vendor())
	assert.Empty(t, dev.Model())
	assert.Empty(t, dev.WWID())
	assert.Empty(t, dev.Serial())
	assert.Equal(t, State(""), dev.State())
	assert.False(t, dev.State().IsRunning())
}

func TestDeviceForAddress_DeviceNotFound(t *testing.T) {
	a, _ := newTestAdapter(t)
	addr := Address{host: 99, channel: 0, target: 0, lun: 0}

	dev, err := a.DeviceByAddress(context.Background(), addr.Host(), addr.Channel(), addr.Target(), addr.LUN())
	require.Error(t, err)
	assert.Nil(t, dev)
	assert.Contains(t, err.Error(), "not found")
}

func TestDeviceForAddress_OfflineState(t *testing.T) {
	a, fs := newTestAdapter(t)
	addr := Address{host: 1, channel: 0, target: 0, lun: 0}
	mkSCSIDeviceAttrs(t, fs, addr, map[string]string{
		"state": "offline",
	})

	dev, err := a.DeviceByAddress(context.Background(), addr.Host(), addr.Channel(), addr.Target(), addr.LUN())
	require.NoError(t, err)
	assert.Equal(t, StateOffline, dev.State())
	assert.False(t, dev.State().IsRunning())
}

func TestDeviceForAddress_TransportOfflineState(t *testing.T) {
	a, fs := newTestAdapter(t)
	addr := Address{host: 1, channel: 0, target: 0, lun: 0}
	mkSCSIDeviceAttrs(t, fs, addr, map[string]string{
		"state": "transport-offline",
	})

	dev, err := a.DeviceByAddress(context.Background(), addr.Host(), addr.Channel(), addr.Target(), addr.LUN())
	require.NoError(t, err)
	assert.Equal(t, StateTransportOffline, dev.State())
	assert.False(t, dev.State().IsRunning())
}

func TestUnitSerialForAddress_ValidSerial(t *testing.T) {
	a, fs := newTestAdapter(t)
	addr := Address{host: 2, channel: 0, target: 0, lun: 0}
	mkVPDPg80(t, fs, addr, "ABC12345")

	serial, err := a.UnitSerialForAddress(context.Background(), addr.Host(), addr.Channel(), addr.Target(), addr.LUN())
	require.NoError(t, err)
	assert.Equal(t, "ABC12345", serial)
}

func TestUnitSerialForAddress_FileNotExist(t *testing.T) {
	a, _ := newTestAdapter(t)

	serial, err := a.UnitSerialForAddress(context.Background(), 99, 0, 0, 0)
	require.Error(t, err)
	assert.Empty(t, serial)
}

func TestUnitSerialForAddress_TooShort(t *testing.T) {
	a, fs := newTestAdapter(t)
	addr := Address{host: 1, channel: 0, target: 0, lun: 0}
	base := filepath.Join("/sys/class/scsi_device", addr.String(), "device")
	writeBytes(t, fs, filepath.Join(base, "vpd_pg80"), []byte{0x00, 0x80, 0x00})

	serial, err := a.UnitSerialForAddress(context.Background(), addr.Host(), addr.Channel(), addr.Target(), addr.LUN())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "too short")
	assert.Empty(t, serial)
}

func TestUnitSerialForAddress_BadPageCode(t *testing.T) {
	a, fs := newTestAdapter(t)
	addr := Address{host: 1, channel: 0, target: 0, lun: 0}
	base := filepath.Join("/sys/class/scsi_device", addr.String(), "device")
	// Page code 0x83 instead of 0x80
	writeBytes(t, fs, filepath.Join(base, "vpd_pg80"), []byte{0x00, 0x83, 0x00, 0x02, 'A', 'B'})

	serial, err := a.UnitSerialForAddress(context.Background(), addr.Host(), addr.Channel(), addr.Target(), addr.LUN())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "bad page code")
	assert.Empty(t, serial)
}

func TestUnitSerialForAddress_LengthMismatch(t *testing.T) {
	a, fs := newTestAdapter(t)
	addr := Address{host: 1, channel: 0, target: 0, lun: 0}
	base := filepath.Join("/sys/class/scsi_device", addr.String(), "device")
	// Header says 5 bytes of serial, but only 2 bytes follow
	writeBytes(t, fs, filepath.Join(base, "vpd_pg80"), []byte{0x00, 0x80, 0x00, 0x05, 'A', 'B'})

	serial, err := a.UnitSerialForAddress(context.Background(), addr.Host(), addr.Channel(), addr.Target(), addr.LUN())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "length mismatch")
	assert.Empty(t, serial)
}

func TestUnitSerialForAddress_TrimsPaddingAndToleratesTrailingBytes(t *testing.T) {
	a, fs := newTestAdapter(t)
	addr := Address{host: 1, channel: 0, target: 0, lun: 0}
	base := filepath.Join("/sys/class/scsi_device", addr.String(), "device")

	t.Run("space and NUL padding", func(t *testing.T) {
		// Declared length 6: "AB" + spaces + NULs.
		writeBytes(t, fs, filepath.Join(base, "vpd_pg80"), []byte{0x00, 0x80, 0x00, 0x06, 'A', 'B', ' ', ' ', 0x00, 0x00})

		serial, err := a.UnitSerialForAddress(context.Background(), addr.Host(), addr.Channel(), addr.Target(), addr.LUN())
		require.NoError(t, err)
		assert.Equal(t, "AB", serial)
	})

	t.Run("extra trailing bytes past declared length", func(t *testing.T) {
		// Declared length 2, with junk after the serial payload.
		writeBytes(t, fs, filepath.Join(base, "vpd_pg80"), []byte{0x00, 0x80, 0x00, 0x02, 'A', 'B', 'X', 'Y'})

		serial, err := a.UnitSerialForAddress(context.Background(), addr.Host(), addr.Channel(), addr.Target(), addr.LUN())
		require.NoError(t, err)
		assert.Equal(t, "AB", serial)
	})
}

func TestScan_SpecificLUN(t *testing.T) {
	a, fs := newTestAdapter(t)
	mkScanFile(t, fs, 3)

	err := a.ScanByAddress(context.Background(), 3, 0, 0, 2)
	require.NoError(t, err)

	// The adapter passes the given channel/target through verbatim; only negative
	// values are wildcarded. This matches legacy iscsiDeviceAddressesForLUN, which
	// scans channel 0, target 0 for a specific LUN.
	b, readErr := afero.ReadFile(fs, "/sys/class/scsi_host/host3/scan")
	require.NoError(t, readErr)
	assert.Equal(t, "0 0 2", string(b))
}

func TestScan_WildcardLUN(t *testing.T) {
	a, fs := newTestAdapter(t)
	mkScanFile(t, fs, 1)

	err := a.ScanAll(context.Background(), 1)
	require.NoError(t, err)

	b, readErr := afero.ReadFile(fs, "/sys/class/scsi_host/host1/scan")
	require.NoError(t, readErr)
	assert.Equal(t, "- - -", string(b))
}

func TestScan_FileNotExist(t *testing.T) {
	a, _ := newTestAdapter(t)
	addr := Address{host: 99, channel: 0, target: 0, lun: 0}

	err := a.ScanAll(context.Background(), addr.Host())
	require.Error(t, err)
}

func TestScan_SpecificLUN_WritesCorrectCommand(t *testing.T) {
	a, fs := newTestAdapter(t)
	mkScanFile(t, fs, 5)

	err := a.ScanByAddress(context.Background(), 5, 0, 0, 3)
	require.NoError(t, err)

	b, readErr := afero.ReadFile(fs, "/sys/class/scsi_host/host5/scan")
	require.NoError(t, readErr)
	assert.Equal(t, "0 0 3", string(b))
}

func TestScan_WildcardHost_WritesAllWildcards(t *testing.T) {
	a, fs := newTestAdapter(t)
	mkScanFile(t, fs, 7)

	addr := Address{host: 7, channel: -1, target: -1, lun: -1}
	err := a.ScanAll(context.Background(), addr.Host())
	require.NoError(t, err)

	b, readErr := afero.ReadFile(fs, "/sys/class/scsi_host/host7/scan")
	require.NoError(t, readErr)
	assert.Equal(t, "- - -", string(b))
}

func TestScanLUN_NegativeLUN_ReturnsError(t *testing.T) {
	a, fs := newTestAdapter(t)
	mkScanFile(t, fs, 4)

	// ScanLUN requires a non-negative LUN; use ScanAll for a full wildcard sweep.
	err := a.ScanByAddress(context.Background(), 4, 0, 0, -1)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid values")
}

func TestDeviceRescan_WritesOne(t *testing.T) {
	a, fs := newTestAdapter(t)
	addr := Address{host: 2, channel: 0, target: 0, lun: 0}
	mkRescanFile(t, fs, addr)

	err := a.DeviceRescan(context.Background(), addr.Host(), addr.Channel(), addr.Target(), addr.LUN())
	require.NoError(t, err)

	b, readErr := afero.ReadFile(fs, filepath.Join(
		"/sys/class/scsi_device", addr.String(), "device", "rescan",
	))
	require.NoError(t, readErr)
	assert.Equal(t, "1", string(b))
}

func TestDeviceRescan_FileNotExist(t *testing.T) {
	a, _ := newTestAdapter(t)
	addr := Address{host: 99, channel: 0, target: 0, lun: 0}

	err := a.DeviceRescan(context.Background(), addr.Host(), addr.Channel(), addr.Target(), addr.LUN())
	require.Error(t, err)
	assert.True(t, IsResourceNotFoundError(err))
}

func TestDeviceRemove_WritesOne(t *testing.T) {
	a, fs := newTestAdapter(t)
	addr := Address{host: 2, channel: 0, target: 0, lun: 0}
	mkDeleteFile(t, fs, addr)

	err := a.DeviceRemove(context.Background(), addr.Host(), addr.Channel(), addr.Target(), addr.LUN())
	require.NoError(t, err)

	b, readErr := afero.ReadFile(fs, filepath.Join(
		"/sys/class/scsi_device", addr.String(), "device", "delete",
	))
	require.NoError(t, readErr)
	assert.Equal(t, "1", string(b))
}

func TestDeviceRemove_FileNotExist(t *testing.T) {
	a, _ := newTestAdapter(t)
	addr := Address{host: 99, channel: 0, target: 0, lun: 0}

	err := a.DeviceRemove(context.Background(), addr.Host(), addr.Channel(), addr.Target(), addr.LUN())
	require.Error(t, err)
	assert.True(t, IsResourceNotFoundError(err))
}

func TestHosts_WithChrootPrefix(t *testing.T) {
	fs := afero.NewMemMapFs()
	a := New(fs, WithChrootPrefix("/host"))

	require.NoError(t, fs.MkdirAll("/host/sys/class/scsi_host/host0", 0o755))
	require.NoError(t, fs.MkdirAll("/host/sys/class/scsi_host/host1", 0o755))

	hosts, err := a.Hosts(context.Background())
	require.NoError(t, err)
	assert.ElementsMatch(t, []int{0, 1}, hosts)
}

func TestAddress_String(t *testing.T) {
	addr := Address{host: 2, channel: 0, target: 3, lun: 1}
	assert.Equal(t, "2:0:3:1", addr.String())
}

func TestState_IsHealthy(t *testing.T) {
	tests := []struct {
		state   State
		healthy bool
	}{
		{StateRunning, true},
		{StateOffline, false},
		{StateTransportOffline, false},
		{StateBlocked, false},
		{StateDeleted, false},
		{State(""), false},
		{State("unknown"), false},
	}
	for _, tt := range tests {
		t.Run(string(tt.state), func(t *testing.T) {
			assert.Equal(t, tt.healthy, tt.state.IsRunning())
		})
	}
}

type failFile struct {
	afero.File
	writeErr  error
	zeroWrite bool
}

func (f *failFile) WriteString(s string) (int, error) {
	if f.writeErr != nil {
		return 0, f.writeErr
	}
	if f.zeroWrite {
		return 0, nil
	}
	return f.File.WriteString(s)
}

type failFs struct {
	afero.Fs
	openErr     map[string]error
	openFileErr map[string]error
	statErr     map[string]error
	writeErr    error
	zeroWrite   bool
}

func (f *failFs) Open(name string) (afero.File, error) {
	if err, ok := f.openErr[name]; ok {
		return nil, err
	}
	return f.Fs.Open(name)
}

func (f *failFs) Stat(name string) (os.FileInfo, error) {
	if err, ok := f.statErr[name]; ok {
		return nil, err
	}
	return f.Fs.Stat(name)
}

func (f *failFs) OpenFile(name string, flag int, perm os.FileMode) (afero.File, error) {
	if err, ok := f.openFileErr[name]; ok {
		return nil, err
	}
	file, err := f.Fs.OpenFile(name, flag, perm)
	if err != nil {
		return nil, err
	}
	return &failFile{File: file, writeErr: f.writeErr, zeroWrite: f.zeroWrite}, nil
}

func newFailAdapter(fs afero.Fs) *adapter {
	return New(fs).(*adapter)
}

const testWWID = "naa.600a098038303753735f4a586e4e7049"

func TestDevicesByWWID_EmptyWWID(t *testing.T) {
	a, _ := newTestAdapter(t)

	devs, err := a.DevicesByWWID(context.Background(), "")
	require.Error(t, err)
	assert.Nil(t, devs)
	assert.Contains(t, err.Error(), "wwid is required")
}

func TestDevicesByWWID_ClassMissing(t *testing.T) {
	a, _ := newTestAdapter(t)

	devs, err := a.DevicesByWWID(context.Background(), testWWID)
	require.Error(t, err)
	assert.Nil(t, devs)
	assert.True(t, IsResourceNotFoundError(err))
}

func TestDevicesByWWID_Matches(t *testing.T) {
	a, fs := newTestAdapter(t)
	addr1 := Address{host: 2, channel: 0, target: 0, lun: 1}
	addr2 := Address{host: 3, channel: 0, target: 1, lun: 1}
	other := Address{host: 4, channel: 0, target: 0, lun: 2}
	mkSCSIDeviceAttrs(t, fs, addr1, map[string]string{"wwid": testWWID + "\n", "state": "running", "vendor": "NETAPP"})
	mkSCSIDeviceAttrs(t, fs, addr2, map[string]string{"wwid": testWWID, "state": "offline"})
	mkSCSIDeviceAttrs(t, fs, other, map[string]string{"wwid": "naa.other"})
	mkSCSIBlockDevice(t, fs, addr1, "sdb")

	devs, err := a.DevicesByWWID(context.Background(), testWWID)
	require.NoError(t, err)
	require.Len(t, devs, 2)

	byAddr := map[Address]*Device{}
	for _, d := range devs {
		byAddr[d.Address()] = d
	}
	require.Contains(t, byAddr, addr1)
	require.Contains(t, byAddr, addr2)
	assert.Equal(t, testWWID, byAddr[addr1].WWID())
	assert.Equal(t, "sdb", byAddr[addr1].Block())
	assert.Equal(t, "NETAPP", byAddr[addr1].Vendor())
	assert.Equal(t, StateRunning, byAddr[addr1].State())
	assert.Equal(t, StateOffline, byAddr[addr2].State())
	assert.Empty(t, byAddr[addr2].Block())
}

func TestDevicesByWWID_NoMatch(t *testing.T) {
	a, fs := newTestAdapter(t)
	mkSCSIDeviceAttrs(t, fs, Address{host: 2}, map[string]string{"wwid": "naa.other"})

	devs, err := a.DevicesByWWID(context.Background(), testWWID)
	require.Error(t, err)
	assert.Nil(t, devs)
	assert.True(t, IsResourceNotFoundError(err))
	assert.Contains(t, err.Error(), testWWID)
}

func TestDevicesByWWID_MissingWWIDFileSkipped(t *testing.T) {
	a, fs := newTestAdapter(t)
	mkSCSIDeviceAttrs(t, fs, Address{host: 2}, map[string]string{"vendor": "NETAPP"})

	devs, err := a.DevicesByWWID(context.Background(), testWWID)
	require.Error(t, err)
	assert.Nil(t, devs)
	assert.True(t, IsResourceNotFoundError(err))
}

func TestDevicesByWWID_UnparsableAddressSkipped(t *testing.T) {
	a, fs := newTestAdapter(t)
	writeFile(t, fs, "/sys/class/scsi_device/bogus/device/wwid", testWWID)
	good := Address{host: 1, channel: 0, target: 0, lun: 0}
	mkSCSIDeviceAttrs(t, fs, good, map[string]string{"wwid": testWWID})

	devs, err := a.DevicesByWWID(context.Background(), testWWID)
	require.NoError(t, err)
	require.Len(t, devs, 1)
	assert.Equal(t, good, devs[0].Address())
}

func TestDevicesByWWID_DeviceReadErrorSkipped(t *testing.T) {
	mem := afero.NewMemMapFs()
	bad := Address{host: 1, channel: 0, target: 0, lun: 0}
	good := Address{host: 2, channel: 0, target: 0, lun: 0}
	for _, addr := range []Address{bad, good} {
		base := filepath.Join("/sys/class/scsi_device", addr.String(), "device")
		require.NoError(t, mem.MkdirAll(base, 0o755))
		require.NoError(t, afero.WriteFile(mem, filepath.Join(base, "wwid"), []byte(testWWID), 0o644))
	}
	fs := &failFs{Fs: mem, statErr: map[string]error{
		filepath.Join("/sys/class/scsi_device", bad.String(), "device"): errors.New("stat failed"),
	}}

	devs, err := newFailAdapter(fs).DevicesByWWID(context.Background(), testWWID)
	require.NoError(t, err)
	require.Len(t, devs, 1)
	assert.Equal(t, good, devs[0].Address())
}

func TestDevicesByWWID_WithChrootPrefix(t *testing.T) {
	fs := afero.NewMemMapFs()
	a := New(fs, WithChrootPrefix("/host"))
	addr := Address{host: 1, channel: 0, target: 0, lun: 3}
	base := filepath.Join("/host/sys/class/scsi_device", addr.String(), "device")
	writeFile(t, fs, filepath.Join(base, "wwid"), testWWID)

	devs, err := a.DevicesByWWID(context.Background(), testWWID)
	require.NoError(t, err)
	require.Len(t, devs, 1)
	assert.Equal(t, addr, devs[0].Address())
}

func TestDeviceByAddress_WithBlockAndSerial(t *testing.T) {
	a, fs := newTestAdapter(t)
	addr := Address{host: 2, channel: 0, target: 3, lun: 5}
	mkSCSIDeviceAttrs(t, fs, addr, map[string]string{"wwid": testWWID, "state": "blocked"})
	mkVPDPg80(t, fs, addr, "ABC")
	mkSCSIBlockDevice(t, fs, addr, "sdz")

	dev, err := a.DeviceByAddress(context.Background(), 2, 0, 3, 5)
	require.NoError(t, err)
	assert.Equal(t, "sdz", dev.Block())
	assert.Equal(t, "ABC", dev.Serial())
	assert.Equal(t, StateBlocked, dev.State())
	assert.True(t, dev.HasValidIdentity())
}

func TestDeviceByAddress_NotFoundIsResourceNotFound(t *testing.T) {
	a, _ := newTestAdapter(t)

	dev, err := a.DeviceByAddress(context.Background(), 9, 0, 0, 0)
	require.Error(t, err)
	assert.Nil(t, dev)
	assert.True(t, IsResourceNotFoundError(err))
}

func TestDeviceByAddress_StatError(t *testing.T) {
	mem := afero.NewMemMapFs()
	addr := Address{host: 1}
	statErr := errors.New("io failure")
	fs := &failFs{Fs: mem, statErr: map[string]error{
		filepath.Join("/sys/class/scsi_device", addr.String(), "device"): statErr,
	}}

	dev, err := newFailAdapter(fs).DeviceByAddress(context.Background(), 1, 0, 0, 0)
	require.Error(t, err)
	assert.Nil(t, dev)
	assert.ErrorIs(t, err, statErr)
	assert.Contains(t, err.Error(), "failed to stat SCSI device")
	assert.False(t, IsResourceNotFoundError(err))
}

func TestScanAll(t *testing.T) {
	tests := []struct {
		name      string
		host      int
		mkFile    bool
		wantErr   bool
		wantWrite string
	}{
		{"success", 3, true, false, "- - -"},
		{"negative host", -1, false, true, ""},
		{"scan file missing", 3, false, true, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a, fs := newTestAdapter(t)
			if tt.mkFile {
				mkScanFile(t, fs, tt.host)
			}

			err := a.ScanAll(context.Background(), tt.host)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			b, err := afero.ReadFile(fs, "/sys/class/scsi_host/host3/scan")
			require.NoError(t, err)
			assert.Equal(t, tt.wantWrite, string(b))
		})
	}
}

func TestScanAll_MissingFileIsResourceNotFound(t *testing.T) {
	a, _ := newTestAdapter(t)

	err := a.ScanAll(context.Background(), 4)
	require.Error(t, err)
	assert.True(t, IsResourceNotFoundError(err))
}

func TestScanByAddress_NegativeHost(t *testing.T) {
	a, _ := newTestAdapter(t)

	err := a.ScanByAddress(context.Background(), -1, 0, 0, 0)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid values")
}

func TestScanByAddress_WildcardChannelAndTarget(t *testing.T) {
	a, fs := newTestAdapter(t)
	mkScanFile(t, fs, 1)

	require.NoError(t, a.ScanByAddress(context.Background(), 1, scanWildcard, scanWildcard, 7))
	b, err := afero.ReadFile(fs, "/sys/class/scsi_host/host1/scan")
	require.NoError(t, err)
	assert.Equal(t, "- - 7", string(b))
}

func TestScan_FileErrors(t *testing.T) {
	scanPath := "/sys/class/scsi_host/host1/scan"
	tests := []struct {
		name    string
		fs      func(afero.Fs) *failFs
		wantMsg string
		wantNF  bool
	}{
		{
			"open error is passed through",
			func(m afero.Fs) *failFs {
				return &failFs{Fs: m, openFileErr: map[string]error{scanPath: os.ErrPermission}}
			},
			"permission denied", false,
		},
		{
			"open not exist is resource not found",
			func(m afero.Fs) *failFs {
				return &failFs{Fs: m, openFileErr: map[string]error{scanPath: os.ErrNotExist}}
			},
			"not found", true,
		},
		{
			"write error",
			func(m afero.Fs) *failFs { return &failFs{Fs: m, writeErr: errors.New("write failed")} },
			"write failed", false,
		},
		{
			"zero bytes written",
			func(m afero.Fs) *failFs { return &failFs{Fs: m, zeroWrite: true} },
			"no data written", false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mem := afero.NewMemMapFs()
			writeFile(t, mem, scanPath, "")

			err := newFailAdapter(tt.fs(mem)).ScanAll(context.Background(), 1)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantMsg)
			assert.Equal(t, tt.wantNF, IsResourceNotFoundError(err))
		})
	}
}

func TestDeviceRescan_FileErrors(t *testing.T) {
	addr := Address{host: 1, channel: 0, target: 0, lun: 0}
	path := filepath.Join("/sys/class/scsi_device", addr.String(), "device", "rescan")
	tests := []struct {
		name    string
		fs      func(afero.Fs) *failFs
		wantMsg string
		wantNF  bool
	}{
		{
			"open error",
			func(m afero.Fs) *failFs { return &failFs{Fs: m, openFileErr: map[string]error{path: os.ErrPermission}} },
			"permission denied", false,
		},
		{
			"open not exist is resource not found",
			func(m afero.Fs) *failFs { return &failFs{Fs: m, openFileErr: map[string]error{path: os.ErrNotExist}} },
			"not found", true,
		},
		{
			"write not exist is resource not found",
			func(m afero.Fs) *failFs { return &failFs{Fs: m, writeErr: os.ErrNotExist} },
			"not found", true,
		},
		{
			"write error",
			func(m afero.Fs) *failFs { return &failFs{Fs: m, writeErr: errors.New("write failed")} },
			"write failed", false,
		},
		{
			"zero bytes written",
			func(m afero.Fs) *failFs { return &failFs{Fs: m, zeroWrite: true} },
			"no data written", false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mem := afero.NewMemMapFs()
			writeFile(t, mem, path, "")

			err := newFailAdapter(tt.fs(mem)).DeviceRescan(context.Background(), 1, 0, 0, 0)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantMsg)
			assert.Equal(t, tt.wantNF, IsResourceNotFoundError(err))
		})
	}
}

func TestDeviceRemove_Errors(t *testing.T) {
	addr := Address{host: 1, channel: 0, target: 0, lun: 0}
	path := filepath.Join("/sys/class/scsi_device", addr.String(), "device", "delete")
	tests := []struct {
		name       string
		fs         func(afero.Fs) *failFs
		wantMsg    string
		wantDelete bool
		wantNF     bool
	}{
		{
			"open error",
			func(m afero.Fs) *failFs { return &failFs{Fs: m, openFileErr: map[string]error{path: os.ErrPermission}} },
			"permission denied", false, false,
		},
		{
			"open not exist",
			func(m afero.Fs) *failFs { return &failFs{Fs: m, openFileErr: map[string]error{path: os.ErrNotExist}} },
			"not found", false, true,
		},
		{
			"write error",
			func(m afero.Fs) *failFs { return &failFs{Fs: m, writeErr: errors.New("write failed")} },
			"write failed", true, false,
		},
		{
			"zero bytes written",
			func(m afero.Fs) *failFs { return &failFs{Fs: m, zeroWrite: true} },
			"no data written", true, false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mem := afero.NewMemMapFs()
			writeFile(t, mem, path, "")

			err := newFailAdapter(tt.fs(mem)).DeviceRemove(context.Background(), 1, 0, 0, 0)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantMsg)
			assert.Equal(t, tt.wantDelete, IsDeviceDeleteError(err))
			assert.Equal(t, tt.wantNF, IsResourceNotFoundError(err))
		})
	}
}

func TestHosts_ReadError(t *testing.T) {
	fs := &failFs{Fs: afero.NewMemMapFs(), openErr: map[string]error{
		"/sys/class/scsi_host": os.ErrPermission,
	}}

	hosts, err := newFailAdapter(fs).Hosts(context.Background())
	require.Error(t, err)
	assert.Nil(t, hosts)
	assert.False(t, IsResourceNotFoundError(err))
	assert.ErrorIs(t, err, os.ErrPermission)
}

func TestUnitSerialForAddress_InvalidAddress(t *testing.T) {
	a, _ := newTestAdapter(t)

	serial, err := a.UnitSerialForAddress(context.Background(), -1, 0, 0, 0)
	require.Error(t, err)
	assert.Empty(t, serial)
	assert.Contains(t, err.Error(), "invalid address")
}

func TestBlockName(t *testing.T) {
	addr := Address{host: 1, channel: 0, target: 0, lun: 0}
	tests := []struct {
		name  string
		setup func(*testing.T, afero.Fs)
		want  string
	}{
		{"missing dir", func(*testing.T, afero.Fs) {}, ""},
		{
			"empty dir",
			func(t *testing.T, fs afero.Fs) {
				require.NoError(t, fs.MkdirAll("/sys/class/scsi_device/1:0:0:0/device/block", 0o755))
			},
			"",
		},
		{
			"single entry",
			func(t *testing.T, fs afero.Fs) { mkSCSIBlockDevice(t, fs, addr, "sdq") },
			"sdq",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fs := afero.NewMemMapFs()
			tt.setup(t, fs)

			assert.Equal(t, tt.want, newFailAdapter(fs).blockName(addr))
		})
	}
}

func TestDeviceState(t *testing.T) {
	addr := Address{host: 1, channel: 0, target: 0, lun: 0}
	tests := []struct {
		name    string
		attrs   map[string]string
		want    State
		wantErr bool
	}{
		{"running", map[string]string{"state": "running\n"}, StateRunning, false},
		{"offline padded", map[string]string{"state": "  offline  "}, StateOffline, false},
		{"unknown value", map[string]string{"state": "weird"}, State("weird"), false},
		{"missing file", map[string]string{"vendor": "x"}, "", true},
		{"empty file", map[string]string{"state": "\n"}, "", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fs := afero.NewMemMapFs()
			mkSCSIDeviceAttrs(t, fs, addr, tt.attrs)

			got, err := newFailAdapter(fs).deviceState(context.Background(), addr)
			if tt.wantErr {
				require.Error(t, err)
				assert.Contains(t, err.Error(), "could not read state")
				assert.Empty(t, got)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestDeviceState_DeviceMissing(t *testing.T) {
	_, err := newFailAdapter(afero.NewMemMapFs()).deviceState(context.Background(), Address{host: 7})
	require.Error(t, err)
}

func TestReadSysfsFile(t *testing.T) {
	mem := afero.NewMemMapFs()
	writeFile(t, mem, "/a/trim", "  value \n")
	writeFile(t, mem, "/a/empty", "")
	fs := &failFs{Fs: mem, openErr: map[string]error{"/a/denied": os.ErrPermission}}

	tests := []struct {
		name    string
		path    string
		want    string
		wantErr error
	}{
		{"trimmed", "/a/trim", "value", nil},
		{"empty file", "/a/empty", "", nil},
		{"missing file is not an error", "/a/missing", "", nil},
		{"other error is returned", "/a/denied", "", os.ErrPermission},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := readSysfsFile(fs, tt.path)
			assert.Equal(t, tt.want, got)
			if tt.wantErr != nil {
				assert.ErrorIs(t, err, tt.wantErr)
				return
			}
			assert.NoError(t, err)
		})
	}
}

func TestReadSysfsAttr(t *testing.T) {
	mem := afero.NewMemMapFs()
	writeFile(t, mem, "/a/trim", "\tvalue\n")
	fs := &failFs{Fs: mem, openErr: map[string]error{"/a/denied": os.ErrPermission}}

	tests := []struct {
		name string
		path string
		want string
	}{
		{"trimmed", "/a/trim", "value"},
		{"missing", "/a/missing", ""},
		{"read error", "/a/denied", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, readSysfsAttr(fs, tt.path))
		})
	}
}

func TestConstructPaths(t *testing.T) {
	a := New(afero.NewMemMapFs(), WithChrootPrefix("/host")).(*adapter)
	addr := Address{host: 1, channel: 2, target: 3, lun: 4}

	assert.Equal(t, "/host/sys/class/scsi_device", a.constructClassPath())
	assert.Equal(t, "/host/sys/class/scsi_device/1:2:3:4/device", a.constructDevicePath(addr))
	assert.Equal(t, "/host/sys/class/scsi_device/1:2:3:4/device/block", a.constructDeviceBlockPath(addr))
	assert.Equal(t, "/host/sys/class/scsi_device/1:2:3:4/device/rescan", a.constructDeviceRescanPath(addr))
	assert.Equal(t, "/host/sys/class/scsi_device/1:2:3:4/device/delete", a.constructDeviceDeletePath(addr))
	assert.Equal(t, "/host/sys/class/scsi_device/1:2:3:4/device/vpd_pg80", a.constructDeviceUnitSerialPath(addr))
	assert.Equal(t, "/host/sys/class/scsi_host/host1", a.constructHostPath(1))
	assert.Equal(t, "/host/sys/class/scsi_host/host1/scan", a.constructHostScanPath(1))
}
