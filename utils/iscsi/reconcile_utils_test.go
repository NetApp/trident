// Copyright 2025 NetApp, Inc. All Rights Reserved.

package iscsi

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/spf13/afero"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netapp/trident/utils/models"
	"github.com/netapp/trident/utils/osutils"
)

const (
	sysFsRoot           = "sys"
	sysFsClass          = "class"
	sysFsScsiHost       = "scsi_host"
	sysFsScsiHostDevice = "device"
)

// populateSysFsScsiHost creates the directory at:
// '/sys/class/iscsi_host'.
func populateSysFsScsiHost(t *testing.T, root string, osFs afero.Afero) string {
	t.Helper()

	// Create top-level sysfs scsi host path.
	sysFsScsiHostPath := filepath.Join(root, sysFsRoot, sysFsClass, sysFsScsiHost)
	if err := osFs.MkdirAll(sysFsScsiHostPath, 0x0000); err != nil {
		t.Fatalf("could not fabricate sysfs scsi host")
	}
	info, err := osFs.Stat(sysFsScsiHostPath)
	if err != nil {
		t.Fatalf("could not stat '%s'", sysFsScsiHostPath)
	}
	assert.True(t, info.IsDir())
	return sysFsScsiHostPath
}

// populateSysFsScsiHostNumber creates the directory at:
// '/sys/class/iscsi_host/host#'.
func populateSysFsScsiHostNumber(t *testing.T, path string, osFs afero.Afero) string {
	t.Helper()

	// Create 1 host# dir.
	hostPathDir := "host0"
	scsiHostPath := filepath.Join(path, hostPathDir)
	if err := osFs.Mkdir(scsiHostPath, 0x0000); err != nil {
		t.Fatalf("could not fabricate sysfs scsi host host# directory")
	}
	info, err := osFs.Stat(scsiHostPath)
	if err != nil {
		t.Fatalf("could not stat '%s'", scsiHostPath)
	}
	assert.True(t, info.IsDir())
	return scsiHostPath
}

// populateSysFsScsiHostDevice creates the directory at:
// '/sys/class/iscsi_host/host#/device'.
func populateSysFsScsiHostDevice(t *testing.T, path string, osFs afero.Afero) string {
	t.Helper()

	// Create a file
	hostPathFile := "not-a-dir"
	hostPathFilePath := filepath.Join(path, hostPathFile)
	if _, err := osFs.Create(hostPathFilePath); err != nil {
		t.Fatalf("could not fabricate sysfs scsi host file")
	}
	info, err := osFs.Stat(hostPathFilePath)
	if err != nil {
		t.Fatalf("could not stat '%s'", hostPathFilePath)
	}
	assert.False(t, info.IsDir())

	// Create 1 host#/device dir.
	scsiHostDevicePath := filepath.Join(path, sysFsScsiHostDevice)
	if err := osFs.Mkdir(scsiHostDevicePath, 0x0000); err != nil {
		t.Fatalf("could not fabricate sysfs scsi host host# directory")
	}
	info, err = osFs.Stat(scsiHostDevicePath)
	if err != nil {
		t.Fatalf("could not stat '%s'", scsiHostDevicePath)
	}
	assert.True(t, info.IsDir())
	return scsiHostDevicePath
}

// populateSysFsScsiHostSession creates the directory at:
// '/sys/class/iscsi_host/host#/device/session#/iscsi_session/session#'.
func populateSysFsScsiHostSession(t *testing.T, path string, osFs afero.Afero) string {
	t.Helper()

	// Create 1 host#/device/session# dir.
	hostSessionDir := "session0"
	hostSessionPath := filepath.Join(path, hostSessionDir, "iscsi_session", hostSessionDir)
	// hostSessionPath := filepath.Join(scsiHostDevicePath, hostSessionDir, "iscsi_session", hostSessionDir)
	if err := osFs.MkdirAll(hostSessionPath, 0x0000); err != nil {
		t.Fatalf("could not fabricate sysfs scsi host host# device session# directory")
	}
	info, err := osFs.Stat(hostSessionPath)
	if err != nil {
		t.Fatalf("could not stat '%s'", hostSessionPath)
	}
	assert.True(t, info.IsDir())
	return hostSessionPath
}

// populateSysFsScsiHostSessionTargetName creates the file and targetname entry at:
// '/sys/class/iscsi_host/host#/device/session#/iscsi_session/session#/targetname'.
func populateSysFsScsiHostSessionTargetName(t *testing.T, path string, osFs afero.Afero, target string) string {
	t.Helper()

	// Create a targetname file: '/sys/class/iscsi_host/host#/device/session#/iscsi_session/session#/targetname'
	// target := "iqn.1992-08.com.netapp:sn.any:vs.01"
	targetNameFile := "targetname"
	targetNameFilePath := filepath.Join(path, targetNameFile)
	if _, err := osFs.Create(targetNameFilePath); err != nil {
		t.Fatalf("could not fabricate sysfs scsi host file")
	}
	info, err := osFs.Stat(targetNameFilePath)
	if err != nil {
		t.Fatalf("could not stat '%s'", targetNameFilePath)
	}
	assert.False(t, info.IsDir())

	// Write targetIQN to this.
	if err := osFs.WriteFile(targetNameFilePath, []byte(target), 0x0000); err != nil {
		t.Fatal(err.Error())
	}
	contents, err := osFs.ReadFile(targetNameFilePath)
	if err != nil {
		t.Fatal(err.Error())
	}
	assert.Equal(t, target, string(contents))
	return targetNameFilePath
}

// populateSysFsScsiHostSessionDevice creates the parent dir and entries under:
// '/sys/class/iscsi_host/host#/device/session#/iscsi_session/session#/device'.
func populateSysFsScsiHostSessionDevice(t *testing.T, path string, osFs afero.Afero, targetAddress string) string {
	t.Helper()

	deviceDirName := "device"
	deviceDirPath := filepath.Join(path, deviceDirName)
	if err := osFs.Mkdir(deviceDirPath, 0x0000); err != nil {
		t.Fatalf("could not fabricate sysfs scsi host file")
	}
	info, err := osFs.Stat(deviceDirPath)
	if err != nil {
		t.Fatalf("could not stat '%s'", deviceDirPath)
	}
	assert.True(t, info.IsDir())

	// Create a target<h:c:t> dir.
	targetDeviceDir := filepath.Join(deviceDirPath, targetAddress)
	if err := osFs.Mkdir(targetDeviceDir, 0x0000); err != nil {
		t.Fatalf("could not fabricate sysfs scsi host file")
	}
	info, err = osFs.Stat(targetDeviceDir)
	if err != nil {
		t.Fatalf("could not stat '%s'", targetDeviceDir)
	}
	assert.True(t, info.IsDir())

	// Create a file for nop case.
	deviceFileName := "not-a-dir"
	deviceFilePath := filepath.Join(deviceDirPath, deviceFileName)
	if _, err := osFs.Create(deviceFilePath); err != nil {
		t.Fatalf("could not fabricate sysfs scsi host file")
	}
	info, err = osFs.Stat(deviceFilePath)
	if err != nil {
		t.Fatalf("could not stat '%s'", deviceFilePath)
	}
	assert.False(t, info.IsDir())

	return deviceDirPath
}

func TestIscsiReconcileHelper_DiscoverSCSIAddressMapForTarget(t *testing.T) {
	memoryFs := afero.NewMemMapFs()
	osFs := afero.Afero{Fs: memoryFs}
	chrootPathPrefix := "chroot"
	target := "iqn.1992-08.com.netapp:sn.any:vs.01"
	targetAddress := "target8:0:0"

	scsiHostPath := populateSysFsScsiHost(t, chrootPathPrefix, osFs)
	scsiHostNumberPath := populateSysFsScsiHostNumber(t, scsiHostPath, osFs)
	scsiHostDevicePath := populateSysFsScsiHostDevice(t, scsiHostNumberPath, osFs)
	scsiHostSessionPath := populateSysFsScsiHostSession(t, scsiHostDevicePath, osFs)
	_ = populateSysFsScsiHostSessionTargetName(t, scsiHostSessionPath, osFs, target)
	_ = populateSysFsScsiHostSessionDevice(t, scsiHostSessionPath, osFs, targetAddress)

	helper := NewReconcileUtilsDetailed(chrootPathPrefix, nil, osFs)
	addressMap, err := helper.DiscoverSCSIAddressMapForTarget(context.Background(), target)
	assert.NoError(t, err)
	assert.NotNil(t, addressMap)
	assert.Len(t, addressMap, 1)
	var discoveredAddress models.ScsiDeviceAddress
	for _, addr := range addressMap {
		discoveredAddress = addr
	}
	assert.Contains(t, targetAddress, discoveredAddress.Host)
	assert.Contains(t, targetAddress, discoveredAddress.Channel)
	assert.Contains(t, targetAddress, discoveredAddress.Target)
}

// writeSysfsFile creates path, and its parent directories, with contents in fs.
func writeSysfsFile(t *testing.T, fs afero.Fs, path, contents string) {
	t.Helper()
	require.NoError(t, fs.MkdirAll(filepath.Dir(path), 0o755), "creating a sysfs directory must succeed")
	require.NoError(t, afero.WriteFile(fs, path, []byte(contents), 0o644), "writing a sysfs file must succeed")
}

// TestIscsiReconcileHelper_DiscoverSCSIAddressMapForTarget_SkipsUnusableEntries pins that SCSI
// address discovery returns only the H:C:T of sessions logged in to the target, skipping entries
// that are not hosts or sessions, hosts without a device directory, sessions without sysfs session
// data, a target name or session device directory that cannot be read, other targets, and target
// directories that are not named target<H:C:T>; and that an unreadable scsi_host directory fails.
func TestIscsiReconcileHelper_DiscoverSCSIAddressMapForTarget_SkipsUnusableEntries(t *testing.T) {
	const target = "iqn.1992-08.com.netapp:sn.any:vs.01"
	hostRoot := "/sys/class/scsi_host"
	sessionPath := func(host, session string) string {
		return filepath.Join(hostRoot, host, "device", session, "iscsi_session", session)
	}
	fs := afero.NewMemMapFs()
	// The one usable session.
	writeSysfsFile(t, fs, filepath.Join(sessionPath("host8", "session3"), "targetname"), target+"\n")
	require.NoError(t, fs.MkdirAll(filepath.Join(sessionPath("host8", "session3"), "device", "target8:0:0"), 0o755),
		"creating the target directory must succeed")
	require.NoError(t, fs.MkdirAll(filepath.Join(sessionPath("host8", "session3"), "device", "target8:0"), 0o755),
		"creating a malformed target directory must succeed")
	require.NoError(t, fs.MkdirAll(filepath.Join(sessionPath("host8", "session3"), "device", "connection3:0"), 0o755),
		"creating a connection directory must succeed")
	require.NoError(t, fs.MkdirAll(filepath.Join(hostRoot, "host8", "device", "power"), 0o755),
		"creating a non-session entry must succeed")
	// Entries that must be skipped.
	require.NoError(t, fs.MkdirAll(filepath.Join(hostRoot, "not-a-host"), 0o755), "creating a non-host entry must succeed")
	require.NoError(t, fs.MkdirAll(filepath.Join(hostRoot, "host1"), 0o755), "creating a host without devices must succeed")
	require.NoError(t, fs.MkdirAll(filepath.Join(hostRoot, "host2", "device", "session4"), 0o755),
		"creating a session without session data must succeed")
	require.NoError(t, fs.MkdirAll(sessionPath("host3", "session5"), 0o755),
		"creating a session without a target name must succeed")
	writeSysfsFile(t, fs, filepath.Join(sessionPath("host4", "session6"), "targetname"), target)
	writeSysfsFile(t, fs, filepath.Join(sessionPath("host5", "session7"), "targetname"), "iqn.other")
	require.NoError(t, fs.MkdirAll(filepath.Join(sessionPath("host5", "session7"), "device", "target5:0:0"), 0o755),
		"creating another target's directory must succeed")

	helper := NewReconcileUtilsDetailed("", nil, afero.Afero{Fs: fs})
	addressMap, err := helper.DiscoverSCSIAddressMapForTarget(context.Background(), target)

	require.NoError(t, err, "unusable entries must be skipped, not fail the discovery")
	assert.Equal(t, map[string]models.ScsiDeviceAddress{
		"8:0:0": {Host: "8", Channel: "0", Target: "0"},
	}, addressMap, "only the target's well-formed H:C:T may be returned")

	_, err = NewReconcileUtilsDetailed("", nil, afero.Afero{Fs: afero.NewMemMapFs()}).
		DiscoverSCSIAddressMapForTarget(context.Background(), target)
	assert.ErrorContains(t, err, "failed to list hosts", "an unreadable scsi_host directory must fail")
}

// iscsiHostSessionTargetPath is the targetname path of an iSCSI session under /sys/class/iscsi_host.
func iscsiHostSessionTargetPath(host, session string) string {
	return filepath.Join("/sys/class/iscsi_host", host, "device", session, "iscsi_session", session, "targetname")
}

// TestIscsiReconcileHelper_GetISCSIHostSessionMapForTarget_SkipsUnusableEntries pins that the
// host-session map holds only sessions logged in to the target, skipping entries whose host or
// session number cannot be parsed, non-session entries, and sessions whose target name cannot be
// read; and that an unreadable iscsi_host directory yields an empty map.
func TestIscsiReconcileHelper_GetISCSIHostSessionMapForTarget_SkipsUnusableEntries(t *testing.T) {
	const target = "iqn.1992-08.com.netapp:sn.any:vs.01"
	fs := afero.NewMemMapFs()
	writeSysfsFile(t, fs, iscsiHostSessionTargetPath("host7", "session2"), target+"\n")
	writeSysfsFile(t, fs, iscsiHostSessionTargetPath("host7", "session3"), "iqn.other")
	require.NoError(t, fs.MkdirAll(filepath.Join("/sys/class/iscsi_host", "host7", "device", "power"), 0o755),
		"creating a non-session entry must succeed")
	require.NoError(t, fs.MkdirAll(filepath.Join("/sys/class/iscsi_host", "host7", "device", "sessionX"), 0o755),
		"creating an unparsable session must succeed")
	require.NoError(t, fs.MkdirAll(filepath.Join("/sys/class/iscsi_host", "host7", "device", "session9"), 0o755),
		"creating a session without a target name must succeed")
	require.NoError(t, fs.MkdirAll(filepath.Join("/sys/class/iscsi_host", "hostX", "device"), 0o755),
		"creating an unparsable host must succeed")
	require.NoError(t, fs.MkdirAll(filepath.Join("/sys/class/iscsi_host", "scsi"), 0o755),
		"creating a non-host entry must succeed")

	got := NewReconcileUtilsDetailed("", nil, afero.Afero{Fs: fs}).
		GetISCSIHostSessionMapForTarget(context.Background(), target)

	assert.Equal(t, map[int]int{7: 2}, got, "only the target's parsable sessions may be returned")
	assert.Empty(t, NewReconcileUtilsDetailed("", nil, afero.Afero{Fs: afero.NewMemMapFs()}).
		GetISCSIHostSessionMapForTarget(context.Background(), target),
		"an unreadable iscsi_host directory must yield no sessions")
}

// SUSPECTED BUG: GetISCSIHostSessionMapForTarget returns early when one host's device dir is unreadable.
// Expected: skip that host and keep scanning, as the scsi_host twins do with continue.
// Today: the hosts after it are dropped, so detach sees no sessions and skips logout.
// Uncomment this test when the fix merges; it fails on the current code and must pass with the fix.
//
// func TestGetISCSIHostSessionMapForTarget_SuspectedBug_UnreadableHostDoesNotHideOthers(t *testing.T) {
// 	const target = "iqn.1992-08.com.netapp:sn.any:vs.01"
// 	fs := afero.NewMemMapFs()
// 	// host2 is being torn down: its directory exists but its device directory is gone.
// 	require.NoError(t, fs.MkdirAll(filepath.Join("/sys/class/iscsi_host", "host2"), 0o755),
// 		"creating the departing host must succeed")
// 	writeSysfsFile(t, fs, iscsiHostSessionTargetPath("host3", "session4"), target)
//
// 	got := NewReconcileUtilsDetailed("", nil, afero.Afero{Fs: fs}).
// 		GetISCSIHostSessionMapForTarget(context.Background(), target)
//
// 	assert.Equal(t, map[int]int{3: 4}, got, "a host listed after an unreadable one must still be returned")
// }

// TestIscsiReconcileHelper_GetDevicesForLUN_UnlistableBlockEntryFails pins that a block entry that
// cannot be listed fails the lookup instead of reporting the LUN as having no devices.
func TestIscsiReconcileHelper_GetDevicesForLUN_UnlistableBlockEntryFails(t *testing.T) {
	const lunPath = "/sys/lun-unreadable"
	fs := afero.NewMemMapFs()
	writeSysfsFile(t, fs, lunPath+"/block", "")
	osFs := afero.Afero{Fs: fs}
	helper := NewReconcileUtilsDetailed("", osutils.NewDetailed(nil, osFs), osFs)

	got, err := helper.GetDevicesForLUN([]string{lunPath})

	assert.Error(t, err, "a block entry that cannot be listed must fail the lookup")
	assert.Nil(t, got, "no devices may be reported on error")
}

// SUSPECTED BUG: GetDevicesForLUN fails with io.EOF when a LUN's block directory is empty.
// Expected: skip the LUN path (the len(list) == 0 check intends this); Readdir(1) returns io.EOF when empty.
// Today: the lookup fails, so waitUntilMultipathDevicePresent stops waiting with an EOF error.
// Uncomment this test when the fix merges; it fails on the current code and must pass with the fix.
//
// func TestIscsiReconcileHelper_GetDevicesForLUN_SuspectedBug_EmptyBlockDirHasNoDevices(t *testing.T) {
// 	const emptyLUN, foundLUN = "/sys/lun-empty", "/sys/lun-found"
// 	fs := afero.NewMemMapFs()
// 	require.NoError(t, fs.MkdirAll(emptyLUN+"/block", 0o755), "creating the empty block dir must succeed")
// 	require.NoError(t, fs.MkdirAll(foundLUN+"/block/sdc", 0o755), "creating the found block dir must succeed")
// 	osFs := afero.Afero{Fs: fs}
// 	helper := NewReconcileUtilsDetailed("", osutils.NewDetailed(nil, osFs), osFs)
//
// 	got, err := helper.GetDevicesForLUN([]string{emptyLUN, foundLUN})
//
// 	assert.NoError(t, err, "an empty block directory must not fail the lookup")
// 	assert.Equal(t, []string{"sdc"}, got, "only the LUN paths with a disk may contribute devices")
// }
