// Copyright 2026 NetApp, Inc. All Rights Reserved.

package node

import (
	"context"
	"encoding/hex"
	"testing"
	"time"

	"github.com/spf13/afero"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/netapp/trident/mocks/mock_utils/mock_fcp"
	"github.com/netapp/trident/mocks/mock_utils/mock_iscsi"
	"github.com/netapp/trident/pkg/locks/distlock"
	"github.com/netapp/trident/utils/errors"
	"github.com/netapp/trident/utils/models"
	"github.com/netapp/trident/utils/nvme"
)

// withMockedFcpUtils swaps the package-level fcpUtils var for a mock for the duration of a test.
func withMockedFcpUtils(t *testing.T) *mock_fcp.MockFcpReconcileUtils {
	origFcpUtils := fcpUtils
	mock := mock_fcp.NewMockFcpReconcileUtils(gomock.NewController(t))
	fcpUtils = mock
	t.Cleanup(func() { fcpUtils = origFcpUtils })
	return mock
}

// withMockedIscsiUtils swaps the package-level iscsiUtils var for a mock for the duration of a test.
func withMockedIscsiUtils(t *testing.T) *mock_iscsi.MockIscsiReconcileUtils {
	origIscsiUtils := iscsiUtils
	mock := mock_iscsi.NewMockIscsiReconcileUtils(gomock.NewController(t))
	iscsiUtils = mock
	t.Cleanup(func() { iscsiUtils = origIscsiUtils })
	return mock
}

// clearNVMeFlushRetryMap ensures NVMeNamespacesFlushRetry (a package-level global) starts and
// ends each test clean, since it's shared across the whole test binary.
func clearNVMeFlushRetryMap(t *testing.T) {
	t.Cleanup(func() {
		for k := range NVMeNamespacesFlushRetry {
			delete(NVMeNamespacesFlushRetry, k)
		}
	})
}

func TestDetach_EmptyVolume(t *testing.T) {
	core, _ := newTestCore(t)

	err := core.Detach(context.Background(), "", DetachRequest{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "volume is empty")
}

func TestDetach_NotReady_ReturnsErrorImmediately(t *testing.T) {
	core, _ := newUnbootstrappedTestCore(t)

	err := core.Detach(context.Background(), "test-volume", DetachRequest{})
	require.Error(t, err)
	assert.True(t, errors.IsNotReadyError(err))
}

func TestDetach_VolumeLockSerializesSameVolume(t *testing.T) {
	core, mocks := newTestCore(t)

	started := make(chan struct{})
	release := make(chan struct{})
	first := true

	mocks.NodeHelper.EXPECT().ReadTrackingInfo(gomock.Any(), "same-volume").Times(2).DoAndReturn(
		func(context.Context, string) (*models.VolumeTrackingInfo, error) {
			if first {
				first = false
				close(started)
				<-release
			}
			return nil, errors.NotFoundError("not found")
		},
	)

	done := make(chan error, 2)
	go func() { done <- core.Detach(context.Background(), "same-volume", DetachRequest{}) }()

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("first Detach never started")
	}

	go func() { done <- core.Detach(context.Background(), "same-volume", DetachRequest{}) }()

	select {
	case <-done:
		t.Fatal("second Detach completed before the first released the volume lock")
	case <-time.After(100 * time.Millisecond):
	}

	close(release)

	for i := 0; i < 2; i++ {
		select {
		case err := <-done:
			assert.NoError(t, err)
		case <-time.After(2 * time.Second):
			t.Fatal("Detach calls did not both complete")
		}
	}
}

func TestDetachInternal_TrackingInfoNotFound_ReturnsNil(t *testing.T) {
	core, mocks := newTestCore(t)
	mocks.NodeHelper.EXPECT().ReadTrackingInfo(gomock.Any(), "test-volume").
		Return(nil, errors.NotFoundError("tracking file gone"))

	err := core.detach(context.Background(), "test-volume", false)
	assert.NoError(t, err)
}

func TestDetachInternal_InvalidJSONTrackingFile_ReturnsError(t *testing.T) {
	core, mocks := newTestCore(t)
	mocks.NodeHelper.EXPECT().ReadTrackingInfo(gomock.Any(), "test-volume").
		Return(nil, errors.InvalidJSONError("bad json"))

	err := core.detach(context.Background(), "test-volume", false)
	require.Error(t, err)
	assert.True(t, errors.IsInternalError(err))
}

func TestDetachInternal_OtherReadError_ReturnsError(t *testing.T) {
	core, mocks := newTestCore(t)
	mocks.NodeHelper.EXPECT().ReadTrackingInfo(gomock.Any(), "test-volume").
		Return(nil, errors.New("disk read error"))

	err := core.detach(context.Background(), "test-volume", false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "disk read error")
}

func TestDetachInternal_EmptyVolume(t *testing.T) {
	core, _ := newTestCore(t)
	err := core.detach(context.Background(), "", false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "volume is empty")
}

func TestDetachInternal_UnknownProtocol_ReturnsError(t *testing.T) {
	core, mocks := newTestCore(t)
	ti := sampleTrackingInfo(ISCSI)
	ti.StorageProtocol = "bogus"
	mocks.NodeHelper.EXPECT().ReadTrackingInfo(gomock.Any(), "test-volume").Return(ti, nil)

	err := core.detach(context.Background(), "test-volume", false)
	require.Error(t, err)
	assert.True(t, errors.IsPreconditionError(err))
}

func TestDetachInternal_DispatchesNFS(t *testing.T) {
	core, mocks := newTestCore(t)
	ti := sampleTrackingInfo(NFS)
	mocks.NodeHelper.EXPECT().ReadTrackingInfo(gomock.Any(), "test-volume").Return(ti, nil)
	mocks.NodeHelper.EXPECT().DeleteTrackingInfo(gomock.Any(), "test-volume").Return(nil)

	err := core.detach(context.Background(), "test-volume", false)
	assert.NoError(t, err)
}

func TestDetachNFSVolume_Success(t *testing.T) {
	core, mocks := newTestCore(t)
	mocks.NodeHelper.EXPECT().DeleteTrackingInfo(gomock.Any(), "test-volume").Return(nil)

	err := core.detachNFSVolume(context.Background(), "test-volume")
	assert.NoError(t, err)
}

func TestDetachNFSVolume_DeleteError(t *testing.T) {
	core, mocks := newTestCore(t)
	mocks.NodeHelper.EXPECT().DeleteTrackingInfo(gomock.Any(), "test-volume").
		Return(errors.New("delete failed"))

	err := core.detachNFSVolume(context.Background(), "test-volume")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "delete failed")
}

func TestDetachSMBVolume_Success(t *testing.T) {
	core, mocks := newTestCore(t)
	ti := sampleTrackingInfo(SMB)

	mocks.Filesystem.EXPECT().GetUnmountPath(gomock.Any(), ti).Return(`\\server\share`, nil)
	mocks.Mount.EXPECT().UmountSMBPath(gomock.Any(), `\\server\share`, ti.GlobalMount).Return(nil)
	mocks.NodeHelper.EXPECT().DeleteTrackingInfo(gomock.Any(), "test-volume").Return(nil)

	err := core.detachSMBVolume(context.Background(), "test-volume", ti)
	assert.NoError(t, err)
}

func TestDetachSMBVolume_GetUnmountPathError_SkipsUnmountAndDelete(t *testing.T) {
	core, mocks := newTestCore(t)
	ti := sampleTrackingInfo(SMB)

	mocks.Filesystem.EXPECT().GetUnmountPath(gomock.Any(), ti).Return("", errors.New("bad mapping"))

	err := core.detachSMBVolume(context.Background(), "test-volume", ti)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "bad mapping")
}

func TestDetachSMBVolume_UnmountErrorStillDeletesTrackingInfo(t *testing.T) {
	core, mocks := newTestCore(t)
	ti := sampleTrackingInfo(SMB)

	mocks.Filesystem.EXPECT().GetUnmountPath(gomock.Any(), gomock.Any()).Return(`\\server\share`, nil)
	mocks.Mount.EXPECT().UmountSMBPath(gomock.Any(), gomock.Any(), gomock.Any()).
		Return(errors.New("unmount failed"))
	mocks.NodeHelper.EXPECT().DeleteTrackingInfo(gomock.Any(), "test-volume").Return(nil)

	err := core.detachSMBVolume(context.Background(), "test-volume", ti)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unmount failed")
}

func TestDetachSMBVolume_DeleteTrackingInfoErrorTakesPrecedence(t *testing.T) {
	core, mocks := newTestCore(t)
	ti := sampleTrackingInfo(SMB)

	mocks.Filesystem.EXPECT().GetUnmountPath(gomock.Any(), gomock.Any()).Return(`\\server\share`, nil)
	mocks.Mount.EXPECT().UmountSMBPath(gomock.Any(), gomock.Any(), gomock.Any()).
		Return(errors.New("unmount failed"))
	mocks.NodeHelper.EXPECT().DeleteTrackingInfo(gomock.Any(), gomock.Any()).
		Return(errors.New("delete failed"))

	err := core.detachSMBVolume(context.Background(), "test-volume", ti)
	require.Error(t, err)
	// detachSMBVolume returns the DeleteTrackingInfo error, masking the unmount error.
	assert.Contains(t, err.Error(), "delete failed")
	assert.NotContains(t, err.Error(), "unmount failed")
}

func TestDetachFCPVolume_GetDevicesForLUNError(t *testing.T) {
	core, _ := newTestCore(t)
	fcpMock := withMockedFcpUtils(t)
	publishInfo := samplePublishInfo(FCP)

	fcpMock.EXPECT().GetFCPHostSessionMapForTarget(gomock.Any(), publishInfo.FCTargetWWNN).
		Return([]map[string]int{{"host": 1}})
	fcpMock.EXPECT().GetSysfsBlockDirsForLUN(int(publishInfo.FCPLunNumber), gomock.Any()).
		Return([]string{"/sys/block/sda"})
	fcpMock.EXPECT().GetDevicesForLUN(gomock.Any()).Return(nil, errors.New("sysfs read failed"))

	err := core.detachFCPVolume(context.Background(), "test-volume", publishInfo, false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "could not get devices for LUN")
}

func TestDetachFCPVolume_NoDevicesFound_CleansUpTrackingOnly(t *testing.T) {
	core, mocks := newTestCore(t)
	fcpMock := withMockedFcpUtils(t)
	publishInfo := samplePublishInfo(FCP)

	fcpMock.EXPECT().GetFCPHostSessionMapForTarget(gomock.Any(), gomock.Any()).Return([]map[string]int{})
	fcpMock.EXPECT().GetSysfsBlockDirsForLUN(gomock.Any(), gomock.Any()).Return([]string{})
	fcpMock.EXPECT().GetDevicesForLUN(gomock.Any()).Return([]string{}, nil)
	mocks.Devices.EXPECT().RemoveMultipathDeviceMappingWithRetries(
		gomock.Any(), publishInfo.DevicePath, uint64(removeMultipathDeviceMappingRetries), removeMultipathDeviceMappingRetryDelay,
	).Return(nil)
	mocks.NodeHelper.EXPECT().DeleteTrackingInfo(gomock.Any(), "test-volume").Return(nil)

	err := core.detachFCPVolume(context.Background(), "test-volume", publishInfo, false)
	assert.NoError(t, err)
}

func TestDetachFCPVolume_NoDevicesFound_LUKSTeardownNonLegacyPath(t *testing.T) {
	core, mocks := newTestCore(t)
	fcpMock := withMockedFcpUtils(t)
	publishInfo := samplePublishInfo(FCP)
	publishInfo.LUKSEncryption = "true"
	publishInfo.DevicePath = "/dev/mapper/mpatha" // no "luks" substring -> non-legacy branch

	fcpMock.EXPECT().GetFCPHostSessionMapForTarget(gomock.Any(), gomock.Any()).Return([]map[string]int{})
	fcpMock.EXPECT().GetSysfsBlockDirsForLUN(gomock.Any(), gomock.Any()).Return([]string{})
	fcpMock.EXPECT().GetDevicesForLUN(gomock.Any()).Return([]string{}, nil)
	mocks.Devices.EXPECT().GetLUKSDeviceForMultipathDevice(publishInfo.DevicePath).
		Return("/dev/mapper/luks-uuid", nil)
	mocks.Devices.EXPECT().EnsureLUKSDeviceClosedWithMaxWaitLimit(gomock.Any(), "/dev/mapper/luks-uuid").Return(nil)
	mocks.Devices.EXPECT().RemoveMultipathDeviceMappingWithRetries(
		gomock.Any(), publishInfo.DevicePath, gomock.Any(), gomock.Any(),
	).Return(nil)
	mocks.NodeHelper.EXPECT().DeleteTrackingInfo(gomock.Any(), "test-volume").Return(nil)

	err := core.detachFCPVolume(context.Background(), "test-volume", publishInfo, false)
	assert.NoError(t, err)
}

func TestDetachFCPVolume_GetDeviceInfoError(t *testing.T) {
	core, mocks := newTestCore(t)
	fcpMock := withMockedFcpUtils(t)
	publishInfo := samplePublishInfo(FCP)

	fcpMock.EXPECT().GetFCPHostSessionMapForTarget(gomock.Any(), gomock.Any()).Return([]map[string]int{{"host": 1}})
	fcpMock.EXPECT().GetSysfsBlockDirsForLUN(gomock.Any(), gomock.Any()).Return([]string{"/sys/block/sda"})
	fcpMock.EXPECT().GetDevicesForLUN(gomock.Any()).Return([]string{"sda"}, nil)
	mocks.FCP.EXPECT().GetDeviceInfoForLUN(gomock.Any(), gomock.Any(), int(publishInfo.FCPLunNumber),
		publishInfo.FCTargetWWNN, false).Return(nil, errors.New("scan failed"))

	err := core.detachFCPVolume(context.Background(), "test-volume", publishInfo, false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "could not get device info")
}

func TestDetachFCPVolume_DeviceInfoNil_ReturnsNil(t *testing.T) {
	core, mocks := newTestCore(t)
	fcpMock := withMockedFcpUtils(t)
	publishInfo := samplePublishInfo(FCP)

	fcpMock.EXPECT().GetFCPHostSessionMapForTarget(gomock.Any(), gomock.Any()).Return([]map[string]int{{"host": 1}})
	fcpMock.EXPECT().GetSysfsBlockDirsForLUN(gomock.Any(), gomock.Any()).Return([]string{"/sys/block/sda"})
	fcpMock.EXPECT().GetDevicesForLUN(gomock.Any()).Return([]string{"sda"}, nil)
	mocks.FCP.EXPECT().GetDeviceInfoForLUN(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), false).
		Return(nil, nil)

	err := core.detachFCPVolume(context.Background(), "test-volume", publishInfo, false)
	assert.NoError(t, err)
}

func TestDetachFCPVolume_Success(t *testing.T) {
	core, mocks := newTestCore(t)
	fcpMock := withMockedFcpUtils(t)
	publishInfo := samplePublishInfo(FCP)
	deviceInfo := &models.ScsiDeviceInfo{MultipathDevice: "/dev/mapper/mpatha"}

	fcpMock.EXPECT().GetFCPHostSessionMapForTarget(gomock.Any(), gomock.Any()).Return([]map[string]int{{"host": 1}})
	fcpMock.EXPECT().GetSysfsBlockDirsForLUN(gomock.Any(), gomock.Any()).Return([]string{"/sys/block/sda"})
	fcpMock.EXPECT().GetDevicesForLUN(gomock.Any()).Return([]string{"sda"}, nil)
	mocks.FCP.EXPECT().GetDeviceInfoForLUN(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), false).
		Return(deviceInfo, nil)
	mocks.FCP.EXPECT().PrepareDeviceForRemoval(gomock.Any(), deviceInfo, publishInfo, nil, false, false).
		Return("/dev/mapper/mpatha", nil)
	mocks.Mount.EXPECT().UmountAndRemoveTemporaryMountPoint(gomock.Any(), publishInfo.GlobalMount).Return(nil)
	mocks.Devices.EXPECT().RemoveMultipathDeviceMappingWithRetries(
		gomock.Any(), "/dev/mapper/mpatha", uint64(removeMultipathDeviceMappingRetries), removeMultipathDeviceMappingRetryDelay,
	).Return(nil)
	mocks.NodeHelper.EXPECT().DeleteTrackingInfo(gomock.Any(), "test-volume").Return(nil)

	err := core.detachFCPVolume(context.Background(), "test-volume", publishInfo, false)
	assert.NoError(t, err)
}

func TestDetachFCPVolume_PrepareDeviceForRemovalError_ReturnsErr(t *testing.T) {
	core, mocks := newTestCore(t)
	fcpMock := withMockedFcpUtils(t)
	publishInfo := samplePublishInfo(FCP)
	deviceInfo := &models.ScsiDeviceInfo{MultipathDevice: "/dev/mapper/mpatha"}

	fcpMock.EXPECT().GetFCPHostSessionMapForTarget(gomock.Any(), gomock.Any()).Return([]map[string]int{{"host": 1}})
	fcpMock.EXPECT().GetSysfsBlockDirsForLUN(gomock.Any(), gomock.Any()).Return([]string{"/sys/block/sda"})
	fcpMock.EXPECT().GetDevicesForLUN(gomock.Any()).Return([]string{"sda"}, nil)
	mocks.FCP.EXPECT().GetDeviceInfoForLUN(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), false).
		Return(deviceInfo, nil)
	mocks.FCP.EXPECT().PrepareDeviceForRemoval(gomock.Any(), deviceInfo, publishInfo, nil, false, false).
		Return("", errors.New("device busy"))

	err := core.detachFCPVolume(context.Background(), "test-volume", publishInfo, false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "device busy")
}

func TestDetachFCPVolume_SameLunNumberError_RetriesWithAllTrackingFiles(t *testing.T) {
	core, mocks := newTestCore(t)
	fcpMock := withMockedFcpUtils(t)
	publishInfo := samplePublishInfo(FCP)
	deviceInfo := &models.ScsiDeviceInfo{MultipathDevice: "/dev/mapper/mpatha"}

	fcpMock.EXPECT().GetFCPHostSessionMapForTarget(gomock.Any(), gomock.Any()).Return([]map[string]int{{"host": 1}})
	fcpMock.EXPECT().GetSysfsBlockDirsForLUN(gomock.Any(), gomock.Any()).Return([]string{"/sys/block/sda"})
	fcpMock.EXPECT().GetDevicesForLUN(gomock.Any()).Return([]string{"sda"}, nil)
	mocks.FCP.EXPECT().GetDeviceInfoForLUN(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), false).
		Return(deviceInfo, nil)
	gomock.InOrder(
		mocks.FCP.EXPECT().PrepareDeviceForRemoval(gomock.Any(), deviceInfo, publishInfo, nil, false, false).
			Return("", errors.FCPSameLunNumberError("same LUN number on host")),
		mocks.FCP.EXPECT().PrepareDeviceForRemoval(gomock.Any(), deviceInfo, publishInfo, gomock.Any(), false, false).
			Return("/dev/mapper/mpatha", nil),
	)
	mocks.Mount.EXPECT().UmountAndRemoveTemporaryMountPoint(gomock.Any(), gomock.Any()).Return(nil)
	mocks.Devices.EXPECT().RemoveMultipathDeviceMappingWithRetries(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
	mocks.NodeHelper.EXPECT().DeleteTrackingInfo(gomock.Any(), "test-volume").Return(nil)

	err := core.detachFCPVolume(context.Background(), "test-volume", publishInfo, false)
	assert.NoError(t, err)
}

func TestDetachFCPVolume_UnsafeDetachBypassesPrepareError(t *testing.T) {
	core, mocks := newTestCore(t, WithUnsafeDetach(true))
	fcpMock := withMockedFcpUtils(t)
	publishInfo := samplePublishInfo(FCP)
	deviceInfo := &models.ScsiDeviceInfo{MultipathDevice: "/dev/mapper/mpatha"}

	fcpMock.EXPECT().GetFCPHostSessionMapForTarget(gomock.Any(), gomock.Any()).Return([]map[string]int{{"host": 1}})
	fcpMock.EXPECT().GetSysfsBlockDirsForLUN(gomock.Any(), gomock.Any()).Return([]string{"/sys/block/sda"})
	fcpMock.EXPECT().GetDevicesForLUN(gomock.Any()).Return([]string{"sda"}, nil)
	mocks.FCP.EXPECT().GetDeviceInfoForLUN(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), false).
		Return(deviceInfo, nil)
	mocks.FCP.EXPECT().PrepareDeviceForRemoval(gomock.Any(), deviceInfo, publishInfo, nil, true, false).
		Return("", errors.New("device busy but ignored"))
	mocks.Mount.EXPECT().UmountAndRemoveTemporaryMountPoint(gomock.Any(), gomock.Any()).Return(nil)
	// unmappedMpathDevice stays "" on error, so the ghost/removal call target is "".
	mocks.Devices.EXPECT().RemoveMultipathDeviceMappingWithRetries(gomock.Any(), "", gomock.Any(), gomock.Any()).Return(nil)
	mocks.NodeHelper.EXPECT().DeleteTrackingInfo(gomock.Any(), "test-volume").Return(nil)

	err := core.detachFCPVolume(context.Background(), "test-volume", publishInfo, false)
	assert.NoError(t, err)
}

func TestDetachFCPVolume_UmountTempMountPointError(t *testing.T) {
	core, mocks := newTestCore(t)
	fcpMock := withMockedFcpUtils(t)
	publishInfo := samplePublishInfo(FCP)
	deviceInfo := &models.ScsiDeviceInfo{MultipathDevice: "/dev/mapper/mpatha"}

	fcpMock.EXPECT().GetFCPHostSessionMapForTarget(gomock.Any(), gomock.Any()).Return([]map[string]int{{"host": 1}})
	fcpMock.EXPECT().GetSysfsBlockDirsForLUN(gomock.Any(), gomock.Any()).Return([]string{"/sys/block/sda"})
	fcpMock.EXPECT().GetDevicesForLUN(gomock.Any()).Return([]string{"sda"}, nil)
	mocks.FCP.EXPECT().GetDeviceInfoForLUN(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), false).
		Return(deviceInfo, nil)
	mocks.FCP.EXPECT().PrepareDeviceForRemoval(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		Return("/dev/mapper/mpatha", nil)
	mocks.Mount.EXPECT().UmountAndRemoveTemporaryMountPoint(gomock.Any(), gomock.Any()).
		Return(errors.New("umount failed"))

	err := core.detachFCPVolume(context.Background(), "test-volume", publishInfo, false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to remove temporary directory")
}

func TestDetachFCPVolumeRetry_SucceedsWithoutRetry(t *testing.T) {
	core, mocks := newTestCore(t)
	fcpMock := withMockedFcpUtils(t)
	publishInfo := samplePublishInfo(FCP)

	fcpMock.EXPECT().GetFCPHostSessionMapForTarget(gomock.Any(), gomock.Any()).Return([]map[string]int{})
	fcpMock.EXPECT().GetSysfsBlockDirsForLUN(gomock.Any(), gomock.Any()).Return([]string{})
	fcpMock.EXPECT().GetDevicesForLUN(gomock.Any()).Return([]string{}, nil)
	mocks.Devices.EXPECT().RemoveMultipathDeviceMappingWithRetries(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
	mocks.NodeHelper.EXPECT().DeleteTrackingInfo(gomock.Any(), "test-volume").Return(nil)

	err := core.detachFCPVolumeRetry(context.Background(), "test-volume", publishInfo, false)
	assert.NoError(t, err)
}

func TestDetachISCSIVolumeRetry_SucceedsWithoutRetry(t *testing.T) {
	core, mocks := newTestCore(t)
	iscsiMock := withMockedIscsiUtils(t)
	ti := solidfireTrackingInfo()

	iscsiMock.EXPECT().GetISCSIHostSessionMapForTarget(gomock.Any(), ti.IscsiTargetIQN).Return(map[int]int{})
	mocks.Devices.EXPECT().RemoveMultipathDeviceMappingWithRetries(
		gomock.Any(), ti.DevicePath, uint64(removeMultipathDeviceMappingRetries), removeMultipathDeviceMappingRetryDelay,
	).Return(nil)
	mocks.NodeHelper.EXPECT().DeleteTrackingInfo(gomock.Any(), "test-volume").Return(nil)

	err := core.detachISCSIVolumeRetry(context.Background(), "test-volume", ti, false, distlock.NewNoopLock())
	assert.NoError(t, err)
}

func TestDetachISCSIVolume_NoHostSessionMap_CleanupOnly(t *testing.T) {
	core, mocks := newTestCore(t)
	iscsiMock := withMockedIscsiUtils(t)
	ti := solidfireTrackingInfo()

	iscsiMock.EXPECT().GetISCSIHostSessionMapForTarget(gomock.Any(), ti.IscsiTargetIQN).Return(map[int]int{})
	mocks.Devices.EXPECT().RemoveMultipathDeviceMappingWithRetries(
		gomock.Any(), ti.DevicePath, uint64(removeMultipathDeviceMappingRetries), removeMultipathDeviceMappingRetryDelay,
	).Return(nil)
	mocks.NodeHelper.EXPECT().DeleteTrackingInfo(gomock.Any(), "test-volume").Return(nil)

	err := core.detachISCSIVolume(context.Background(), "test-volume", ti, false, distlock.NewNoopLock())
	assert.NoError(t, err)
}

func TestDetachISCSIVolume_NoHostSessionMap_LUKSTeardownNonLegacyPath(t *testing.T) {
	core, mocks := newTestCore(t)
	iscsiMock := withMockedIscsiUtils(t)
	ti := solidfireTrackingInfo()
	ti.LUKSEncryption = "true"
	ti.DevicePath = "/dev/mapper/mpatha"
	ti.IscsiLunSerial = "" // skip serial-based device path resolution

	iscsiMock.EXPECT().GetISCSIHostSessionMapForTarget(gomock.Any(), gomock.Any()).Return(map[int]int{})
	mocks.Devices.EXPECT().GetLUKSDeviceForMultipathDevice(ti.DevicePath).Return("/dev/mapper/luks-uuid", nil)
	mocks.Devices.EXPECT().EnsureLUKSDeviceClosedWithMaxWaitLimit(gomock.Any(), "/dev/mapper/luks-uuid").Return(nil)
	mocks.Devices.EXPECT().RemoveMultipathDeviceMappingWithRetries(gomock.Any(), ti.DevicePath, gomock.Any(), gomock.Any()).Return(nil)
	mocks.NodeHelper.EXPECT().DeleteTrackingInfo(gomock.Any(), "test-volume").Return(nil)

	err := core.detachISCSIVolume(context.Background(), "test-volume", ti, false, distlock.NewNoopLock())
	assert.NoError(t, err)
}

func TestDetachISCSIVolume_LunSerialResolvesDevicePath(t *testing.T) {
	core, mocks := newTestCore(t)
	iscsiMock := withMockedIscsiUtils(t)
	ti := sampleTrackingInfo(ISCSI)
	ti.IscsiLunSerial = "abc123"
	ti.DevicePath = "/dev/sdz" // stale; should be replaced by the serial-resolved multipath device

	mocks.Devices.EXPECT().GetMultipathDeviceBySerial(gomock.Any(), gomock.Any()).Return("mpatha", nil)
	iscsiMock.EXPECT().GetISCSIHostSessionMapForTarget(gomock.Any(), gomock.Any()).Return(map[int]int{})
	mocks.Devices.EXPECT().RemoveMultipathDeviceMappingWithRetries(
		gomock.Any(), "/dev/mpatha", gomock.Any(), gomock.Any(),
	).Return(nil)
	mocks.NodeHelper.EXPECT().DeleteTrackingInfo(gomock.Any(), "test-volume").Return(nil)

	err := core.detachISCSIVolume(context.Background(), "test-volume", ti, false, distlock.NewNoopLock())
	assert.NoError(t, err)
	assert.Equal(t, "/dev/mpatha", ti.VolumePublishInfo.DevicePath)
}

func TestDetachISCSIVolume_GetDeviceInfoError(t *testing.T) {
	core, mocks := newTestCore(t)
	iscsiMock := withMockedIscsiUtils(t)
	ti := solidfireTrackingInfo()

	iscsiMock.EXPECT().GetISCSIHostSessionMapForTarget(gomock.Any(), gomock.Any()).Return(map[int]int{6: 3})
	mocks.ISCSI.EXPECT().GetDeviceInfoForLUN(gomock.Any(), gomock.Any(), int(ti.IscsiLunNumber), ti.IscsiTargetIQN, false).
		Return(nil, errors.New("scan failed"))

	err := core.detachISCSIVolume(context.Background(), "test-volume", ti, false, distlock.NewNoopLock())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "could not get device info")
}

func TestDetachISCSIVolume_DeviceInfoNil_ContinuesCleanup(t *testing.T) {
	core, mocks := newTestCore(t)
	iscsiMock := withMockedIscsiUtils(t)
	ti := solidfireTrackingInfo()

	iscsiMock.EXPECT().GetISCSIHostSessionMapForTarget(gomock.Any(), gomock.Any()).Return(map[int]int{6: 3})
	mocks.ISCSI.EXPECT().GetDeviceInfoForLUN(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), false).
		Return(nil, nil)
	mocks.ISCSI.EXPECT().RemoveLUNFromSessions(gomock.Any(), &ti.VolumePublishInfo, gomock.Any())
	mocks.Devices.EXPECT().RemoveGhostMultipathDevice(gomock.Any(), ti.DevicePath, ti.IscsiLunSerial).Return(nil)
	mocks.Mount.EXPECT().UmountAndRemoveTemporaryMountPoint(gomock.Any(), gomock.Any()).Return(nil)
	mocks.Devices.EXPECT().RemoveMultipathDeviceMappingWithRetries(gomock.Any(), ti.DevicePath, gomock.Any(), gomock.Any()).Return(nil)
	mocks.NodeHelper.EXPECT().DeleteTrackingInfo(gomock.Any(), "test-volume").Return(nil)
	// Not a shared target by default, so logout always proceeds.
	mocks.ISCSI.EXPECT().RemovePortalsFromSession(gomock.Any(), gomock.Any(), gomock.Any())
	mocks.ISCSI.EXPECT().Logout(gomock.Any(), ti.IscsiTargetIQN, ti.IscsiTargetPortal).Return(nil)
	for _, portal := range ti.IscsiPortals {
		mocks.ISCSI.EXPECT().Logout(gomock.Any(), ti.IscsiTargetIQN, portal).Return(nil)
	}

	err := core.detachISCSIVolume(context.Background(), "test-volume", ti, false, distlock.NewNoopLock())
	assert.NoError(t, err)
}

// solidfireTrackingInfo returns iSCSI tracking info for an Element/SolidFire target, the one supported
// backend that detaches without a LUN serial. These detach tests use it so the full device-removal path
// still runs under an empty serial (the SolidFire exemption in SkipRemovalWithoutSerial): an empty serial
// avoids the GetMultipathDeviceBySerial resolution step, while the SolidFire IQN keeps Skip false. A
// non-SolidFire empty-serial volume would instead take the no-serial skip path.
func solidfireTrackingInfo() *models.VolumeTrackingInfo {
	ti := sampleTrackingInfo(ISCSI)
	ti.IscsiTargetIQN = "iqn.2010-01.com.solidfire:target-1"
	return ti
}

// detachISCSISuccessMocks sets up all the expectations for a non-shared-target, always-logout
// success path with a real device found, shared by several tests below.
func detachISCSISuccessMocks(t *testing.T, mocks *testMocks, iscsiMock *mock_iscsi.MockIscsiReconcileUtils, ti *models.VolumeTrackingInfo, deviceInfo *models.ScsiDeviceInfo) {
	t.Helper()
	iscsiMock.EXPECT().GetISCSIHostSessionMapForTarget(gomock.Any(), gomock.Any()).Return(map[int]int{6: 3})
	mocks.ISCSI.EXPECT().GetDeviceInfoForLUN(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), false).
		Return(deviceInfo, nil)
	mocks.ISCSI.EXPECT().RemoveLUNFromSessions(gomock.Any(), gomock.Any(), gomock.Any())
	mocks.ISCSI.EXPECT().PrepareDeviceForRemoval(gomock.Any(), deviceInfo, &ti.VolumePublishInfo, nil, false, false).
		Return(deviceInfo.MultipathDevice, nil)
	mocks.Devices.EXPECT().RemoveGhostMultipathDevice(gomock.Any(), deviceInfo.MultipathDevice, gomock.Any()).Return(nil)
	mocks.Mount.EXPECT().UmountAndRemoveTemporaryMountPoint(gomock.Any(), gomock.Any()).Return(nil)
	mocks.Devices.EXPECT().RemoveMultipathDeviceMappingWithRetries(gomock.Any(), deviceInfo.MultipathDevice, gomock.Any(), gomock.Any()).Return(nil)
	mocks.NodeHelper.EXPECT().DeleteTrackingInfo(gomock.Any(), "test-volume").Return(nil)
}

func TestDetachISCSIVolume_NotSharedTarget_AlwaysLogsOut(t *testing.T) {
	core, mocks := newTestCore(t)
	iscsiMock := withMockedIscsiUtils(t)
	ti := solidfireTrackingInfo()
	ti.SharedTarget = false
	deviceInfo := &models.ScsiDeviceInfo{MultipathDevice: "/dev/mapper/mpatha"}

	detachISCSISuccessMocks(t, mocks, iscsiMock, ti, deviceInfo)
	mocks.ISCSI.EXPECT().RemovePortalsFromSession(gomock.Any(), gomock.Any(), gomock.Any())
	mocks.ISCSI.EXPECT().Logout(gomock.Any(), ti.IscsiTargetIQN, ti.IscsiTargetPortal).Return(nil)
	for _, portal := range ti.IscsiPortals {
		mocks.ISCSI.EXPECT().Logout(gomock.Any(), ti.IscsiTargetIQN, portal).Return(nil)
	}

	err := core.detachISCSIVolume(context.Background(), "test-volume", ti, false, distlock.NewNoopLock())
	assert.NoError(t, err)
}

func TestDetachISCSIVolume_SharedTarget_HasMountedDevice_NoLogout(t *testing.T) {
	core, mocks := newTestCore(t)
	iscsiMock := withMockedIscsiUtils(t)
	ti := solidfireTrackingInfo()
	ti.SharedTarget = true
	deviceInfo := &models.ScsiDeviceInfo{MultipathDevice: "/dev/mapper/mpatha"}

	detachISCSISuccessMocks(t, mocks, iscsiMock, ti, deviceInfo)
	mocks.ISCSI.EXPECT().TargetHasMountedDevice(gomock.Any(), ti.IscsiTargetIQN).Return(true, nil)
	// No RemovePortalsFromSession/Logout calls expected: shared target has other mounted devices.

	err := core.detachISCSIVolume(context.Background(), "test-volume", ti, false, distlock.NewNoopLock())
	assert.NoError(t, err)
}

func TestDetachISCSIVolume_SharedTarget_MountCheckError_NoLogout(t *testing.T) {
	core, mocks := newTestCore(t)
	iscsiMock := withMockedIscsiUtils(t)
	ti := solidfireTrackingInfo()
	ti.SharedTarget = true
	deviceInfo := &models.ScsiDeviceInfo{MultipathDevice: "/dev/mapper/mpatha"}

	detachISCSISuccessMocks(t, mocks, iscsiMock, ti, deviceInfo)
	mocks.ISCSI.EXPECT().TargetHasMountedDevice(gomock.Any(), gomock.Any()).
		Return(false, errors.New("mount check failed"))

	err := core.detachISCSIVolume(context.Background(), "test-volume", ti, false, distlock.NewNoopLock())
	assert.NoError(t, err)
}

func TestDetachISCSIVolume_SharedTarget_NotSafeToLogout_NoLogout(t *testing.T) {
	core, mocks := newTestCore(t)
	iscsiMock := withMockedIscsiUtils(t)
	ti := solidfireTrackingInfo()
	ti.SharedTarget = true
	deviceInfo := &models.ScsiDeviceInfo{MultipathDevice: "/dev/mapper/mpatha"}

	detachISCSISuccessMocks(t, mocks, iscsiMock, ti, deviceInfo)
	mocks.ISCSI.EXPECT().TargetHasMountedDevice(gomock.Any(), gomock.Any()).Return(false, nil)
	mocks.ISCSI.EXPECT().SafeToLogOut(gomock.Any(), 6, 3).Return(false)

	err := core.detachISCSIVolume(context.Background(), "test-volume", ti, false, distlock.NewNoopLock())
	assert.NoError(t, err)
}

func TestDetachISCSIVolume_SharedTarget_SafeToLogout_LogsOutAllPortals(t *testing.T) {
	core, mocks := newTestCore(t)
	iscsiMock := withMockedIscsiUtils(t)
	ti := solidfireTrackingInfo()
	ti.SharedTarget = true
	ti.IscsiPortals = []string{"192.0.2.1:3260", "192.0.2.2:3260"}
	deviceInfo := &models.ScsiDeviceInfo{MultipathDevice: "/dev/mapper/mpatha"}

	detachISCSISuccessMocks(t, mocks, iscsiMock, ti, deviceInfo)
	mocks.ISCSI.EXPECT().TargetHasMountedDevice(gomock.Any(), gomock.Any()).Return(false, nil)
	mocks.ISCSI.EXPECT().SafeToLogOut(gomock.Any(), 6, 3).Return(true)
	mocks.ISCSI.EXPECT().RemovePortalsFromSession(gomock.Any(), gomock.Any(), gomock.Any())
	mocks.ISCSI.EXPECT().Logout(gomock.Any(), ti.IscsiTargetIQN, ti.IscsiTargetPortal).Return(nil)
	for _, portal := range ti.IscsiPortals {
		mocks.ISCSI.EXPECT().Logout(gomock.Any(), ti.IscsiTargetIQN, portal).Return(nil)
	}

	err := core.detachISCSIVolume(context.Background(), "test-volume", ti, false, distlock.NewNoopLock())
	assert.NoError(t, err)
}

// TestDetachISCSIVolume_NoSerialNonSolidFire_SkipsDeviceCleanup verifies that an iSCSI volume
// with no LUN serial on a non-SolidFire target returns early without touching host devices, LUKS,
// or iSCSI sessions, while still cleaning up any temporary staging mount point, evicting only its
// own entry from publishedISCSISessions, and removing the tracking file.
func TestDetachISCSIVolume_NoSerialNonSolidFire_SkipsDeviceCleanup(t *testing.T) {
	t.Run("with GlobalMount cleans temp mount, removes own session entry, and deletes tracking file", func(t *testing.T) {
		core, mocks := newTestCore(t)
		_ = withMockedIscsiUtils(t)
		ti := sampleTrackingInfo(ISCSI) // ONTAP target IQN, empty LUN serial -> skip path
		ti.LUKSEncryption = "true"
		ti.DevicePath = "/dev/dm-7"
		ti.GlobalMount = "/var/lib/kubelet/plugins/kubernetes.io/csi/vol/globalmount"
		ti.SharedTarget = false

		// No GetISCSIHostSessionMapForTarget, GetDeviceInfoForLUN, LUKS close,
		// PrepareDeviceForRemoval, ghost check, Logout, or multipath flush expected.
		mocks.Mount.EXPECT().UmountAndRemoveTemporaryMountPoint(gomock.Any(), ti.GlobalMount).Return(nil)
		mocks.ISCSI.EXPECT().RemoveLUNFromSessions(gomock.Any(), &ti.VolumePublishInfo, publishedISCSISessions)
		mocks.NodeHelper.EXPECT().DeleteTrackingInfo(gomock.Any(), "test-volume").Return(nil)

		err := core.detachISCSIVolume(context.Background(), "test-volume", ti, false, distlock.NewNoopLock())
		assert.NoError(t, err)
	})

	t.Run("empty GlobalMount skips temp mount cleanup, removes own session entry, and deletes tracking file", func(t *testing.T) {
		core, mocks := newTestCore(t)
		_ = withMockedIscsiUtils(t)
		ti := sampleTrackingInfo(ISCSI)
		ti.GlobalMount = ""

		mocks.ISCSI.EXPECT().RemoveLUNFromSessions(gomock.Any(), &ti.VolumePublishInfo, publishedISCSISessions)
		mocks.NodeHelper.EXPECT().DeleteTrackingInfo(gomock.Any(), "test-volume").Return(nil)

		err := core.detachISCSIVolume(context.Background(), "test-volume", ti, false, distlock.NewNoopLock())
		assert.NoError(t, err)
	})

	t.Run("temp mount cleanup error preserves session tracking and tracking file", func(t *testing.T) {
		core, mocks := newTestCore(t)
		_ = withMockedIscsiUtils(t)
		ti := sampleTrackingInfo(ISCSI)
		ti.GlobalMount = "/var/lib/kubelet/plugins/kubernetes.io/csi/vol/globalmount"

		mocks.Mount.EXPECT().UmountAndRemoveTemporaryMountPoint(gomock.Any(), ti.GlobalMount).
			Return(errors.New("unmount busy"))

		err := core.detachISCSIVolume(context.Background(), "test-volume", ti, false, distlock.NewNoopLock())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to remove temporary directory")
	})

	t.Run("reused LUN owned by another volume skips RemoveLUNFromSessions", func(t *testing.T) {
		origSessions := publishedISCSISessions
		t.Cleanup(func() { publishedISCSISessions = origSessions })

		core, mocks := newTestCore(t)
		_ = withMockedIscsiUtils(t)
		ti := sampleTrackingInfo(ISCSI)
		ti.GlobalMount = ""
		ti.IscsiLunNumber = 5
		ti.IscsiTargetPortal = "192.0.2.1:3260"
		ti.IscsiPortals = nil

		publishedISCSISessions = models.NewISCSISessions()
		require.NoError(t, publishedISCSISessions.AddPortal(ti.IscsiTargetPortal, models.PortalInfo{
			ISCSITargetIQN: ti.IscsiTargetIQN,
		}))
		require.NoError(t, publishedISCSISessions.AddLUNToPortal(ti.IscsiTargetPortal, models.LUNData{
			LUN:   5,
			VolID: "other-live-volume",
		}))

		// RemoveLUNFromSessions is NOT expected: portal's LUN 5 belongs to "other-live-volume".
		mocks.NodeHelper.EXPECT().DeleteTrackingInfo(gomock.Any(), "stale-volume").Return(nil)

		err := core.detachISCSIVolume(context.Background(), "stale-volume", ti, false, distlock.NewNoopLock())
		assert.NoError(t, err)
	})
}

func TestDetachISCSIVolume_PrepareDeviceForRemovalError_SameLunRetry(t *testing.T) {
	core, mocks := newTestCore(t)
	iscsiMock := withMockedIscsiUtils(t)
	ti := solidfireTrackingInfo()
	deviceInfo := &models.ScsiDeviceInfo{MultipathDevice: "/dev/mapper/mpatha"}

	iscsiMock.EXPECT().GetISCSIHostSessionMapForTarget(gomock.Any(), gomock.Any()).Return(map[int]int{6: 3})
	mocks.ISCSI.EXPECT().GetDeviceInfoForLUN(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), false).
		Return(deviceInfo, nil)
	mocks.ISCSI.EXPECT().RemoveLUNFromSessions(gomock.Any(), gomock.Any(), gomock.Any())
	gomock.InOrder(
		mocks.ISCSI.EXPECT().PrepareDeviceForRemoval(gomock.Any(), deviceInfo, gomock.Any(), nil, false, false).
			Return("", errors.ISCSISameLunNumberError("same LUN number")),
		mocks.ISCSI.EXPECT().PrepareDeviceForRemoval(gomock.Any(), deviceInfo, gomock.Any(), gomock.Any(), false, false).
			Return(deviceInfo.MultipathDevice, nil),
	)
	mocks.Devices.EXPECT().RemoveGhostMultipathDevice(gomock.Any(), deviceInfo.MultipathDevice, gomock.Any()).Return(nil)
	mocks.Mount.EXPECT().UmountAndRemoveTemporaryMountPoint(gomock.Any(), gomock.Any()).Return(nil)
	mocks.Devices.EXPECT().RemoveMultipathDeviceMappingWithRetries(gomock.Any(), deviceInfo.MultipathDevice, gomock.Any(), gomock.Any()).Return(nil)
	mocks.NodeHelper.EXPECT().DeleteTrackingInfo(gomock.Any(), "test-volume").Return(nil)
	mocks.ISCSI.EXPECT().RemovePortalsFromSession(gomock.Any(), gomock.Any(), gomock.Any())
	mocks.ISCSI.EXPECT().Logout(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()

	err := core.detachISCSIVolume(context.Background(), "test-volume", ti, false, distlock.NewNoopLock())
	assert.NoError(t, err)
}

func TestDetachISCSIVolume_UnsafeDetachBypassesError(t *testing.T) {
	core, mocks := newTestCore(t, WithUnsafeDetach(true))
	iscsiMock := withMockedIscsiUtils(t)
	ti := solidfireTrackingInfo()
	deviceInfo := &models.ScsiDeviceInfo{MultipathDevice: "/dev/mapper/mpatha"}

	iscsiMock.EXPECT().GetISCSIHostSessionMapForTarget(gomock.Any(), gomock.Any()).Return(map[int]int{6: 3})
	mocks.ISCSI.EXPECT().GetDeviceInfoForLUN(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), false).
		Return(deviceInfo, nil)
	mocks.ISCSI.EXPECT().RemoveLUNFromSessions(gomock.Any(), gomock.Any(), gomock.Any())
	mocks.ISCSI.EXPECT().PrepareDeviceForRemoval(gomock.Any(), deviceInfo, gomock.Any(), nil, true, false).
		Return("", errors.New("device busy but ignored"))
	// mpathDevicePath falls back to publishInfo.DevicePath (ti.DevicePath) when prepErr is
	// ignored and unmappedMpathDevice is empty.
	mocks.Devices.EXPECT().RemoveGhostMultipathDevice(gomock.Any(), ti.DevicePath, gomock.Any()).Return(nil)
	mocks.Mount.EXPECT().UmountAndRemoveTemporaryMountPoint(gomock.Any(), gomock.Any()).Return(nil)
	mocks.Devices.EXPECT().RemoveMultipathDeviceMappingWithRetries(gomock.Any(), ti.DevicePath, gomock.Any(), gomock.Any()).Return(nil)
	mocks.NodeHelper.EXPECT().DeleteTrackingInfo(gomock.Any(), "test-volume").Return(nil)
	mocks.ISCSI.EXPECT().RemovePortalsFromSession(gomock.Any(), gomock.Any(), gomock.Any())
	mocks.ISCSI.EXPECT().Logout(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()

	err := core.detachISCSIVolume(context.Background(), "test-volume", ti, false, distlock.NewNoopLock())
	assert.NoError(t, err)
}

func TestDetachISCSIVolume_LUKSTeardownWithDeviceFound(t *testing.T) {
	core, mocks := newTestCore(t)
	iscsiMock := withMockedIscsiUtils(t)
	ti := solidfireTrackingInfo()
	ti.LUKSEncryption = "true"
	ti.DevicePath = "/dev/mapper/mpatha"
	deviceInfo := &models.ScsiDeviceInfo{MultipathDevice: "/dev/mapper/mpatha"}

	iscsiMock.EXPECT().GetISCSIHostSessionMapForTarget(gomock.Any(), gomock.Any()).Return(map[int]int{6: 3})
	mocks.ISCSI.EXPECT().GetDeviceInfoForLUN(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), false).
		Return(deviceInfo, nil)
	mocks.ISCSI.EXPECT().RemoveLUNFromSessions(gomock.Any(), gomock.Any(), gomock.Any())
	mocks.Devices.EXPECT().GetLUKSDeviceForMultipathDevice(ti.DevicePath).Return("/dev/mapper/luks-uuid", nil)
	mocks.Devices.EXPECT().EnsureLUKSDeviceClosedWithMaxWaitLimit(gomock.Any(), "/dev/mapper/luks-uuid").Return(nil)
	mocks.ISCSI.EXPECT().PrepareDeviceForRemoval(gomock.Any(), deviceInfo, gomock.Any(), nil, false, false).
		Return(deviceInfo.MultipathDevice, nil)
	mocks.Devices.EXPECT().RemoveGhostMultipathDevice(gomock.Any(), deviceInfo.MultipathDevice, gomock.Any()).Return(nil)
	mocks.Mount.EXPECT().UmountAndRemoveTemporaryMountPoint(gomock.Any(), gomock.Any()).Return(nil)
	mocks.Devices.EXPECT().EnsureLUKSDeviceClosed(gomock.Any(), "/dev/mapper/luks-uuid").Return(nil)
	mocks.Devices.EXPECT().RemoveMultipathDeviceMappingWithRetries(gomock.Any(), deviceInfo.MultipathDevice, gomock.Any(), gomock.Any()).Return(nil)
	mocks.NodeHelper.EXPECT().DeleteTrackingInfo(gomock.Any(), "test-volume").Return(nil)
	mocks.ISCSI.EXPECT().RemovePortalsFromSession(gomock.Any(), gomock.Any(), gomock.Any())
	mocks.ISCSI.EXPECT().Logout(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()

	err := core.detachISCSIVolume(context.Background(), "test-volume", ti, false, distlock.NewNoopLock())
	assert.NoError(t, err)
}

const staleDMLunSerial = "yocwC+Ws3R1K"

var (
	staleDMOwnedUUID       = "mpath-3600a0980" + hex.EncodeToString([]byte(staleDMLunSerial))
	staleDMOtherVolumeUUID = "mpath-3600a0980" + hex.EncodeToString([]byte("81OcA?XLUkD6"))
)

// staleDMTrackingInfo models a retry where the LUN serial no longer resolves, so the detach falls back to the
// tracking file's /dev/dm-9, whose minor may since have been reused by another device.
func staleDMTrackingInfo(mocks *testMocks, luksEncrypted bool) *models.VolumeTrackingInfo {
	ti := sampleTrackingInfo(ISCSI)
	ti.IscsiLunSerial = staleDMLunSerial
	ti.DevicePath = "/dev/dm-9"
	if luksEncrypted {
		ti.LUKSEncryption = "true"
	}
	mocks.Devices.EXPECT().GetMultipathDeviceBySerial(gomock.Any(), hex.EncodeToString([]byte(staleDMLunSerial))).
		Return("", errors.NotFoundError("not found"))
	return ti
}

// expectISCSIDetachWithDevicesGone sets up a detach with a live session but no SCSI devices left for the LUN.
func expectISCSIDetachWithDevicesGone(mocks *testMocks, iscsiMock *mock_iscsi.MockIscsiReconcileUtils) {
	iscsiMock.EXPECT().GetISCSIHostSessionMapForTarget(gomock.Any(), gomock.Any()).Return(map[int]int{6: 3})
	mocks.ISCSI.EXPECT().GetDeviceInfoForLUN(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), false).
		Return(nil, nil)
	mocks.ISCSI.EXPECT().RemoveLUNFromSessions(gomock.Any(), gomock.Any(), gomock.Any())
	mocks.Devices.EXPECT().RemoveGhostMultipathDevice(gomock.Any(), "/dev/dm-9", staleDMLunSerial).
		Return(errors.New("device still has 1 slave(s)"))
	mocks.ISCSI.EXPECT().RemovePortalsFromSession(gomock.Any(), gomock.Any(), gomock.Any())
	mocks.ISCSI.EXPECT().Logout(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	mocks.Mount.EXPECT().UmountAndRemoveTemporaryMountPoint(gomock.Any(), gomock.Any()).Return(nil)
	mocks.NodeHelper.EXPECT().DeleteTrackingInfo(gomock.Any(), "test-volume").Return(nil)
}

func TestDetachISCSIVolume_StaleDM_FlushOnlyIfOwnedByLUN(t *testing.T) {
	tests := map[string]struct {
		sessions    bool
		uuid        string
		uuidErr     error
		expectFlush bool
	}{
		"dm minor reused by another device is not flushed": {
			sessions: true, uuid: "part1-" + staleDMOwnedUUID,
		},
		"dm already removed is not flushed": {
			sessions: true, uuidErr: errors.NotFoundError("multipath device 'dm-9' UUID not found"),
		},
		"dm still owned by LUN is flushed": {
			sessions: true, uuid: staleDMOwnedUUID, expectFlush: true,
		},
		"no sessions, dm minor reused is not flushed": {
			uuid: "LVM-abc123",
		},
		"no sessions, dm still owned by LUN is flushed": {
			uuid: staleDMOwnedUUID, expectFlush: true,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			core, mocks := newTestCore(t)
			iscsiMock := withMockedIscsiUtils(t)
			ti := staleDMTrackingInfo(mocks, false)

			if tc.sessions {
				expectISCSIDetachWithDevicesGone(mocks, iscsiMock)
			} else {
				iscsiMock.EXPECT().GetISCSIHostSessionMapForTarget(gomock.Any(), gomock.Any()).Return(map[int]int{})
				mocks.NodeHelper.EXPECT().DeleteTrackingInfo(gomock.Any(), "test-volume").Return(nil)
			}
			mocks.Devices.EXPECT().GetMultipathDeviceUUID("/dev/dm-9").Return(tc.uuid, tc.uuidErr)
			if tc.expectFlush {
				mocks.Devices.EXPECT().RemoveMultipathDeviceMappingWithRetries(gomock.Any(), "/dev/dm-9",
					gomock.Any(), gomock.Any()).Return(nil)
			}

			err := core.detachISCSIVolume(context.Background(), "test-volume", ti, false, distlock.NewNoopLock())
			assert.NoError(t, err)
		})
	}
}

func TestDetachISCSIVolume_StaleDM_LUKSClosedOnlyIfOwnedByLUN(t *testing.T) {
	tests := map[string]struct {
		sessions bool
		uuid     string
		owned    bool
	}{
		"LUKS device on dm minor reused by another volume is not closed": {
			sessions: true, uuid: staleDMOtherVolumeUUID,
		},
		"LUKS device on dm still owned by LUN is closed": {
			sessions: true, uuid: staleDMOwnedUUID, owned: true,
		},
		"no sessions, LUKS device on reused dm minor is not closed": {
			uuid: staleDMOtherVolumeUUID,
		},
		"no sessions, LUKS device on dm still owned by LUN is closed": {
			uuid: staleDMOwnedUUID, owned: true,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			core, mocks := newTestCore(t)
			iscsiMock := withMockedIscsiUtils(t)
			ti := staleDMTrackingInfo(mocks, true)

			// Read once before the LUKS lookup and once before the final flush.
			mocks.Devices.EXPECT().GetMultipathDeviceUUID("/dev/dm-9").Return(tc.uuid, nil).Times(2)
			luksPath := ""
			if tc.owned {
				luksPath = "/dev/mapper/luks-test"
				mocks.Devices.EXPECT().GetLUKSDeviceForMultipathDevice("/dev/dm-9").Return(luksPath, nil)
				mocks.Devices.EXPECT().RemoveMultipathDeviceMappingWithRetries(gomock.Any(), "/dev/dm-9",
					gomock.Any(), gomock.Any()).Return(nil)
			}
			if tc.sessions {
				expectISCSIDetachWithDevicesGone(mocks, iscsiMock)
				if tc.owned {
					mocks.Devices.EXPECT().EnsureLUKSDeviceClosedWithMaxWaitLimit(gomock.Any(), luksPath).Return(nil)
					mocks.Devices.EXPECT().EnsureLUKSDeviceClosed(gomock.Any(), luksPath).Return(nil)
				}
			} else {
				iscsiMock.EXPECT().GetISCSIHostSessionMapForTarget(gomock.Any(), gomock.Any()).Return(map[int]int{})
				mocks.Devices.EXPECT().EnsureLUKSDeviceClosedWithMaxWaitLimit(gomock.Any(), luksPath).Return(nil)
				mocks.NodeHelper.EXPECT().DeleteTrackingInfo(gomock.Any(), "test-volume").Return(nil)
			}

			err := core.detachISCSIVolume(context.Background(), "test-volume", ti, false, distlock.NewNoopLock())
			assert.NoError(t, err)
		})
	}
}

// TestDetachISCSIVolume_FinalFlushFollowsPrepareDeviceForRemoval covers PrepareDeviceForRemoval running against
// the LUN's dm-9: it returns the device when the flush still needs to happen, otherwise it already flushed it.
func TestDetachISCSIVolume_FinalFlushFollowsPrepareDeviceForRemoval(t *testing.T) {
	tests := map[string]struct {
		unmappedDevice string
	}{
		"successful first flush is not repeated":     {unmappedDevice: ""},
		"deferred flush runs on the unmapped device": {unmappedDevice: "/dev/dm-9"},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			core, mocks := newTestCore(t)
			iscsiMock := withMockedIscsiUtils(t)
			ti := sampleTrackingInfo(ISCSI)
			ti.IscsiLunSerial = staleDMLunSerial
			deviceInfo := &models.ScsiDeviceInfo{MultipathDevice: "dm-9"}

			mocks.Devices.EXPECT().GetMultipathDeviceBySerial(gomock.Any(), gomock.Any()).Return("dm-9", nil)
			iscsiMock.EXPECT().GetISCSIHostSessionMapForTarget(gomock.Any(), gomock.Any()).Return(map[int]int{6: 3})
			mocks.ISCSI.EXPECT().GetDeviceInfoForLUN(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), false).
				Return(deviceInfo, nil)
			mocks.ISCSI.EXPECT().RemoveLUNFromSessions(gomock.Any(), gomock.Any(), gomock.Any())
			mocks.ISCSI.EXPECT().PrepareDeviceForRemoval(gomock.Any(), deviceInfo, gomock.Any(), nil, false, false).
				Return(tc.unmappedDevice, nil)
			mocks.Devices.EXPECT().RemoveGhostMultipathDevice(gomock.Any(), "/dev/dm-9", staleDMLunSerial).
				Return(errors.New("device still has 1 slave(s)"))
			mocks.ISCSI.EXPECT().RemovePortalsFromSession(gomock.Any(), gomock.Any(), gomock.Any())
			mocks.ISCSI.EXPECT().Logout(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
			mocks.Mount.EXPECT().UmountAndRemoveTemporaryMountPoint(gomock.Any(), gomock.Any()).Return(nil)
			if tc.unmappedDevice != "" {
				mocks.Devices.EXPECT().GetMultipathDeviceUUID(tc.unmappedDevice).Return(staleDMOwnedUUID, nil)
				mocks.Devices.EXPECT().RemoveMultipathDeviceMappingWithRetries(gomock.Any(), tc.unmappedDevice,
					gomock.Any(), gomock.Any()).Return(nil)
			}
			mocks.NodeHelper.EXPECT().DeleteTrackingInfo(gomock.Any(), "test-volume").Return(nil)

			err := core.detachISCSIVolume(context.Background(), "test-volume", ti, false, distlock.NewNoopLock())
			assert.NoError(t, err)
		})
	}
}

// TestDetachISCSIVolume_ForeignRecordedDeviceSkipsFlush covers a stale tracking file whose recorded dm was reused by
// another LUN. PrepareDeviceForRemoval drops that device without flushing it, so neither the ghost check nor the final
// flush may act on it, and the tracking file must still be removed.
func TestDetachISCSIVolume_ForeignRecordedDeviceSkipsFlush(t *testing.T) {
	core, mocks := newTestCore(t)
	iscsiMock := withMockedIscsiUtils(t)
	ti := sampleTrackingInfo(ISCSI)
	ti.IscsiLunSerial = staleDMLunSerial
	deviceInfo := &models.ScsiDeviceInfo{MultipathDevice: "dm-9"}

	mocks.Devices.EXPECT().GetMultipathDeviceBySerial(gomock.Any(), gomock.Any()).Return("dm-9", nil)
	iscsiMock.EXPECT().GetISCSIHostSessionMapForTarget(gomock.Any(), gomock.Any()).Return(map[int]int{6: 3})
	mocks.ISCSI.EXPECT().GetDeviceInfoForLUN(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), false).
		Return(deviceInfo, nil)
	mocks.ISCSI.EXPECT().RemoveLUNFromSessions(gomock.Any(), gomock.Any(), gomock.Any())
	mocks.ISCSI.EXPECT().PrepareDeviceForRemoval(gomock.Any(), deviceInfo, gomock.Any(), nil, false, false).
		DoAndReturn(func(_ context.Context, di *models.ScsiDeviceInfo, _ *models.VolumePublishInfo,
			_ []models.VolumePublishInfo, _, _ bool,
		) (string, error) {
			di.MultipathDevice = ""
			di.Devices = []string{}
			return "", nil
		})
	mocks.Devices.EXPECT().GetMultipathDeviceUUID("/dev/dm-9").Return(staleDMOtherVolumeUUID, nil)
	mocks.ISCSI.EXPECT().RemovePortalsFromSession(gomock.Any(), gomock.Any(), gomock.Any())
	mocks.ISCSI.EXPECT().Logout(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	mocks.Mount.EXPECT().UmountAndRemoveTemporaryMountPoint(gomock.Any(), gomock.Any()).Return(nil)
	mocks.NodeHelper.EXPECT().DeleteTrackingInfo(gomock.Any(), "test-volume").Return(nil)

	err := core.detachISCSIVolume(context.Background(), "test-volume", ti, false, distlock.NewNoopLock())
	assert.NoError(t, err)
}

// TestDetachISCSIVolume_DiscoveredDeviceUsedForGhostCheckWhenRecordedIsStale covers the case where
// GetMultipathDeviceBySerial fails transiently so publishInfo.DevicePath remains on a stale foreign dm,
// while PrepareDeviceForRemoval verifies and flushes the discovered dm. Ghost removal must target the
// discovered dm rather than the stale recorded dm.
func TestDetachISCSIVolume_DiscoveredDeviceUsedForGhostCheckWhenRecordedIsStale(t *testing.T) {
	core, mocks := newTestCore(t)
	iscsiMock := withMockedIscsiUtils(t)
	ti := staleDMTrackingInfo(mocks, false) // DevicePath = "/dev/dm-9" (stale recorded)
	deviceInfo := &models.ScsiDeviceInfo{MultipathDevice: "dm-27"}

	iscsiMock.EXPECT().GetISCSIHostSessionMapForTarget(gomock.Any(), gomock.Any()).Return(map[int]int{6: 3})
	mocks.ISCSI.EXPECT().GetDeviceInfoForLUN(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), false).
		Return(deviceInfo, nil)
	mocks.ISCSI.EXPECT().RemoveLUNFromSessions(gomock.Any(), gomock.Any(), gomock.Any())
	mocks.ISCSI.EXPECT().PrepareDeviceForRemoval(gomock.Any(), deviceInfo, gomock.Any(), nil, false, false).
		Return("", nil)
	mocks.Devices.EXPECT().RemoveGhostMultipathDevice(gomock.Any(), "/dev/dm-27", staleDMLunSerial).Return(nil)
	mocks.ISCSI.EXPECT().RemovePortalsFromSession(gomock.Any(), gomock.Any(), gomock.Any())
	mocks.ISCSI.EXPECT().Logout(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	mocks.Mount.EXPECT().UmountAndRemoveTemporaryMountPoint(gomock.Any(), gomock.Any()).Return(nil)
	mocks.NodeHelper.EXPECT().DeleteTrackingInfo(gomock.Any(), "test-volume").Return(nil)

	err := core.detachISCSIVolume(context.Background(), "test-volume", ti, false, distlock.NewNoopLock())
	assert.NoError(t, err)
}

// TestDetachISCSIVolume_ReusedLUN_DoesNotRemoveOtherVolumeFromSessions verifies that a stale detach
// whose LUN number has been reused by another live volume on the same portal does not evict the live
// volume from publishedISCSISessions.
func TestDetachISCSIVolume_ReusedLUN_DoesNotRemoveOtherVolumeFromSessions(t *testing.T) {
	origSessions := publishedISCSISessions
	t.Cleanup(func() { publishedISCSISessions = origSessions })

	core, mocks := newTestCore(t)
	iscsiMock := withMockedIscsiUtils(t)
	ti := sampleTrackingInfo(ISCSI)
	ti.DevicePath = "/dev/dm-9"
	ti.IscsiLunSerial = staleDMLunSerial
	ti.IscsiLunNumber = 5
	ti.IscsiTargetPortal = "192.0.2.1:3260"
	ti.IscsiPortals = nil
	deviceInfo := &models.ScsiDeviceInfo{MultipathDevice: "dm-9"}

	publishedISCSISessions = models.NewISCSISessions()
	require.NoError(t, publishedISCSISessions.AddPortal(ti.IscsiTargetPortal, models.PortalInfo{
		ISCSITargetIQN: ti.IscsiTargetIQN,
	}))
	require.NoError(t, publishedISCSISessions.AddLUNToPortal(ti.IscsiTargetPortal, models.LUNData{
		LUN:   5,
		VolID: "other-live-volume",
	}))

	mocks.Devices.EXPECT().GetMultipathDeviceBySerial(gomock.Any(), gomock.Any()).Return("", errors.NotFoundError("gone"))
	iscsiMock.EXPECT().GetISCSIHostSessionMapForTarget(gomock.Any(), gomock.Any()).Return(map[int]int{6: 3})
	mocks.ISCSI.EXPECT().GetDeviceInfoForLUN(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), false).
		Return(deviceInfo, nil)
	// RemoveLUNFromSessions is NOT expected: portal's LUN 5 belongs to "other-live-volume".
	mocks.ISCSI.EXPECT().PrepareDeviceForRemoval(gomock.Any(), deviceInfo, gomock.Any(), nil, false, false).
		DoAndReturn(func(_ context.Context, di *models.ScsiDeviceInfo, _ *models.VolumePublishInfo,
			_ []models.VolumePublishInfo, _, _ bool,
		) (string, error) {
			di.MultipathDevice = ""
			di.Devices = []string{}
			return "", nil
		})
	mocks.Devices.EXPECT().GetMultipathDeviceUUID(ti.DevicePath).Return(staleDMOtherVolumeUUID, nil)
	mocks.ISCSI.EXPECT().RemovePortalsFromSession(gomock.Any(), gomock.Any(), gomock.Any())
	mocks.ISCSI.EXPECT().Logout(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	mocks.Mount.EXPECT().UmountAndRemoveTemporaryMountPoint(gomock.Any(), gomock.Any()).Return(nil)
	mocks.NodeHelper.EXPECT().DeleteTrackingInfo(gomock.Any(), "stale-volume").Return(nil)

	err := core.detachISCSIVolume(context.Background(), "stale-volume", ti, false, distlock.NewNoopLock())
	assert.NoError(t, err)
}

func TestPublishInfoForSessionLUNRemoval(t *testing.T) {
	const (
		portal1 = "192.0.2.1:3260"
		portal2 = "192.0.2.2:3260"
		iqn     = "iqn.1992-08.com.netapp:sn.test:vs.2"
	)

	newPublishInfo := func(targetPortal string, extraPortals ...string) *models.VolumePublishInfo {
		return &models.VolumePublishInfo{
			VolumeAccessInfo: models.VolumeAccessInfo{
				IscsiAccessInfo: models.IscsiAccessInfo{
					IscsiTargetIQN:    iqn,
					IscsiTargetPortal: targetPortal,
					IscsiPortals:      extraPortals,
					IscsiLunNumber:    5,
				},
			},
		}
	}

	t.Run("empty sessions returns original publishInfo", func(t *testing.T) {
		pi := newPublishInfo(portal1, portal2)
		got := publishInfoForSessionLUNRemoval(context.Background(), "vol-a", pi, models.NewISCSISessions())
		assert.Same(t, pi, got)
	})

	t.Run("same owner keeps original publishInfo", func(t *testing.T) {
		sessions := models.NewISCSISessions()
		require.NoError(t, sessions.AddPortal(portal1, models.PortalInfo{ISCSITargetIQN: iqn}))
		require.NoError(t, sessions.AddLUNToPortal(portal1, models.LUNData{LUN: 5, VolID: "vol-a"}))

		pi := newPublishInfo(portal1)
		got := publishInfoForSessionLUNRemoval(context.Background(), "vol-a", pi, sessions)
		assert.Same(t, pi, got)
	})

	t.Run("all portals owned by another volume returns nil", func(t *testing.T) {
		sessions := models.NewISCSISessions()
		for _, p := range []string{portal1, portal2} {
			require.NoError(t, sessions.AddPortal(p, models.PortalInfo{ISCSITargetIQN: iqn}))
			require.NoError(t, sessions.AddLUNToPortal(p, models.LUNData{LUN: 5, VolID: "vol-b"}))
		}

		pi := newPublishInfo(portal1, portal2)
		got := publishInfoForSessionLUNRemoval(context.Background(), "vol-a", pi, sessions)
		assert.Nil(t, got)
	})

	t.Run("mixed portal ownership filters out only the other volume's portal", func(t *testing.T) {
		sessions := models.NewISCSISessions()
		require.NoError(t, sessions.AddPortal(portal1, models.PortalInfo{ISCSITargetIQN: iqn}))
		require.NoError(t, sessions.AddLUNToPortal(portal1, models.LUNData{LUN: 5, VolID: "vol-b"}))
		require.NoError(t, sessions.AddPortal(portal2, models.PortalInfo{ISCSITargetIQN: iqn}))
		require.NoError(t, sessions.AddLUNToPortal(portal2, models.LUNData{LUN: 5, VolID: "vol-a"}))

		pi := newPublishInfo(portal1, portal2)
		got := publishInfoForSessionLUNRemoval(context.Background(), "vol-a", pi, sessions)
		require.NotNil(t, got)
		assert.Equal(t, []string{portal2}, allISCSIPortals(got))
		assert.Equal(t, portal1, pi.IscsiTargetPortal, "original publishInfo must not be mutated")
	})
}

func TestMultipathDeviceBelongsToLUN(t *testing.T) {
	tests := map[string]struct {
		devicePath string
		lunSerial  string
		uuid       string
		uuidErr    error
		readsUUID  bool
		expected   bool
	}{
		"no serial cannot be verified":         {devicePath: "/dev/dm-9", expected: true},
		"mapper path cannot be verified":       {devicePath: "/dev/mapper/3600a0980", lunSerial: staleDMLunSerial, expected: true},
		"empty path cannot be verified":        {devicePath: "", lunSerial: staleDMLunSerial, expected: true},
		"device owned by LUN":                  {devicePath: "/dev/dm-9", lunSerial: staleDMLunSerial, uuid: staleDMOwnedUUID, readsUUID: true, expected: true},
		"bare dm name owned by LUN":            {devicePath: "dm-9", lunSerial: staleDMLunSerial, uuid: staleDMOwnedUUID, readsUUID: true, expected: true},
		"device no longer exists":              {devicePath: "/dev/dm-9", lunSerial: staleDMLunSerial, uuidErr: errors.NotFoundError("gone"), readsUUID: true, expected: false},
		"minor reused by LVM":                  {devicePath: "/dev/dm-9", lunSerial: staleDMLunSerial, uuid: "LVM-abc123", readsUUID: true, expected: false},
		"minor reused by kpartx partition map": {devicePath: "/dev/dm-9", lunSerial: staleDMLunSerial, uuid: "part1-" + staleDMOwnedUUID, readsUUID: true, expected: false},
		"minor reused by another LUN's map":    {devicePath: "/dev/dm-9", lunSerial: staleDMLunSerial, uuid: staleDMOtherVolumeUUID, readsUUID: true, expected: false},
		"UUID read error is assumed to match":  {devicePath: "/dev/dm-9", lunSerial: staleDMLunSerial, uuidErr: errors.New("permission denied"), readsUUID: true, expected: true},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			core, mocks := newTestCore(t)
			if tc.readsUUID {
				mocks.Devices.EXPECT().GetMultipathDeviceUUID(tc.devicePath).Return(tc.uuid, tc.uuidErr)
			}

			assert.Equal(t, tc.expected, core.multipathDeviceBelongsToLUN(context.Background(), tc.devicePath, tc.lunSerial))
		})
	}
}

// TestDetachISCSIVolume_NoHostSessionMap_LUKS_LockDeleteFailed covers the early-exit path at
// line 480 of detach.go: the device is already gone (no host session map), the LUKS device is
// closed successfully, but the locker cannot delete the lease (ErrLockDeleteFailed). The function
// must propagate the error so the CO can retry.
func TestDetachISCSIVolume_NoHostSessionMap_LUKS_LockDeleteFailed(t *testing.T) {
	core, mocks := newTestCore(t)
	iscsiMock := withMockedIscsiUtils(t)
	ti := solidfireTrackingInfo()
	ti.LUKSEncryption = "true"
	ti.DevicePath = "/dev/mapper/mpatha"
	ti.IscsiLunSerial = ""

	iscsiMock.EXPECT().GetISCSIHostSessionMapForTarget(gomock.Any(), gomock.Any()).Return(map[int]int{})
	mocks.Devices.EXPECT().GetLUKSDeviceForMultipathDevice(ti.DevicePath).Return("/dev/mapper/luks-uuid", nil)
	mocks.Devices.EXPECT().EnsureLUKSDeviceClosedWithMaxWaitLimit(gomock.Any(), "/dev/mapper/luks-uuid").Return(nil)
	// RemoveMultipathDeviceMappingWithRetries and DeleteTrackingInfo are NOT expected: the error
	// must short-circuit before we reach them.

	locker := lockerFunc(func(ctx context.Context, fn func(context.Context) error) error {
		if err := fn(ctx); err != nil {
			return err
		}
		return distlock.ErrLockDeleteFailed
	})
	err := core.detachISCSIVolume(context.Background(), "test-volume", ti, false, locker)
	require.Error(t, err)
	assert.True(t, errors.IsInternalError(err), "expected InternalError, got: %v", err)
}

// TestDetachISCSIVolume_LUKS_LockDeleteFailed covers path at line 538 of detach.go: the main
// detach path finds a device, closes the LUKS device successfully, but the locker cannot delete
// the lease. The function must return InternalError (translated from ErrLockDeleteFailed) for CO retry.
func TestDetachISCSIVolume_LUKS_LockDeleteFailed(t *testing.T) {
	core, mocks := newTestCore(t)
	iscsiMock := withMockedIscsiUtils(t)
	ti := solidfireTrackingInfo()
	ti.LUKSEncryption = "true"
	ti.DevicePath = "/dev/mapper/mpatha"
	deviceInfo := &models.ScsiDeviceInfo{MultipathDevice: "/dev/mapper/mpatha"}

	iscsiMock.EXPECT().GetISCSIHostSessionMapForTarget(gomock.Any(), gomock.Any()).Return(map[int]int{6: 3})
	mocks.ISCSI.EXPECT().GetDeviceInfoForLUN(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), false).
		Return(deviceInfo, nil)
	mocks.ISCSI.EXPECT().RemoveLUNFromSessions(gomock.Any(), gomock.Any(), gomock.Any())
	mocks.Devices.EXPECT().GetLUKSDeviceForMultipathDevice(ti.DevicePath).Return("/dev/mapper/luks-uuid", nil)
	mocks.Devices.EXPECT().EnsureLUKSDeviceClosedWithMaxWaitLimit(gomock.Any(), "/dev/mapper/luks-uuid").Return(nil)

	locker := lockerFunc(func(ctx context.Context, fn func(context.Context) error) error {
		if err := fn(ctx); err != nil {
			return err
		}
		return distlock.ErrLockDeleteFailed
	})
	err := core.detachISCSIVolume(context.Background(), "test-volume", ti, false, locker)
	require.Error(t, err)
	assert.True(t, errors.IsInternalError(err), "expected InternalError, got: %v", err)
}

// TestDetachISCSIVolume_LUKS_LockAcquireConflict verifies that ErrLockAcquireConflict at the
// second close site (line ~538) is translated to VolumeStateError so the CO can retry.
func TestDetachISCSIVolume_LUKS_LockAcquireConflict(t *testing.T) {
	core, mocks := newTestCore(t)
	iscsiMock := withMockedIscsiUtils(t)
	ti := solidfireTrackingInfo()
	ti.LUKSEncryption = "true"
	ti.DevicePath = "/dev/mapper/mpatha"
	deviceInfo := &models.ScsiDeviceInfo{MultipathDevice: "/dev/mapper/mpatha"}

	iscsiMock.EXPECT().GetISCSIHostSessionMapForTarget(gomock.Any(), gomock.Any()).Return(map[int]int{6: 3})
	mocks.ISCSI.EXPECT().GetDeviceInfoForLUN(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), false).
		Return(deviceInfo, nil)
	mocks.ISCSI.EXPECT().RemoveLUNFromSessions(gomock.Any(), gomock.Any(), gomock.Any())
	mocks.Devices.EXPECT().GetLUKSDeviceForMultipathDevice(ti.DevicePath).Return("/dev/mapper/luks-uuid", nil)
	// The lock is acquired by another host; EnsureLUKSDeviceClosedWithMaxWaitLimit is never called.

	locker := lockerFunc(func(_ context.Context, _ func(context.Context) error) error {
		return distlock.ErrLockAcquireConflict
	})
	err := core.detachISCSIVolume(context.Background(), "test-volume", ti, false, locker)
	require.Error(t, err)
	assert.True(t, errors.IsVolumeStateError(err), "expected VolumeStateError, got: %v", err)
}

// TestDetachISCSIVolume_LUKS_MaxWaitExceeded_ContinuesCleanup covers the default case at line 544
// of detach.go: when EnsureLUKSDeviceClosedWithMaxWaitLimit returns a MaxWaitExceededError, the
// detach must continue rather than returning an error, leaving cleanup to subsequent calls.
func TestDetachISCSIVolume_LUKS_MaxWaitExceeded_ContinuesCleanup(t *testing.T) {
	core, mocks := newTestCore(t)
	iscsiMock := withMockedIscsiUtils(t)
	ti := solidfireTrackingInfo()
	ti.LUKSEncryption = "true"
	ti.DevicePath = "/dev/mapper/mpatha"
	deviceInfo := &models.ScsiDeviceInfo{MultipathDevice: "/dev/mapper/mpatha"}

	iscsiMock.EXPECT().GetISCSIHostSessionMapForTarget(gomock.Any(), gomock.Any()).Return(map[int]int{6: 3})
	mocks.ISCSI.EXPECT().GetDeviceInfoForLUN(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), false).
		Return(deviceInfo, nil)
	mocks.ISCSI.EXPECT().RemoveLUNFromSessions(gomock.Any(), gomock.Any(), gomock.Any())
	mocks.Devices.EXPECT().GetLUKSDeviceForMultipathDevice(ti.DevicePath).Return("/dev/mapper/luks-uuid", nil)
	mocks.Devices.EXPECT().EnsureLUKSDeviceClosedWithMaxWaitLimit(gomock.Any(), "/dev/mapper/luks-uuid").
		Return(errors.MaxWaitExceededError("timed out waiting for LUKS close"))
	mocks.ISCSI.EXPECT().PrepareDeviceForRemoval(gomock.Any(), deviceInfo, gomock.Any(), nil, false, false).
		Return(deviceInfo.MultipathDevice, nil)
	mocks.Devices.EXPECT().RemoveGhostMultipathDevice(gomock.Any(), deviceInfo.MultipathDevice, gomock.Any()).Return(nil)
	mocks.Mount.EXPECT().UmountAndRemoveTemporaryMountPoint(gomock.Any(), gomock.Any()).Return(nil)
	mocks.Devices.EXPECT().EnsureLUKSDeviceClosed(gomock.Any(), "/dev/mapper/luks-uuid").Return(nil)
	mocks.Devices.EXPECT().RemoveMultipathDeviceMappingWithRetries(gomock.Any(), deviceInfo.MultipathDevice, gomock.Any(), gomock.Any()).Return(nil)
	mocks.NodeHelper.EXPECT().DeleteTrackingInfo(gomock.Any(), "test-volume").Return(nil)
	mocks.ISCSI.EXPECT().RemovePortalsFromSession(gomock.Any(), gomock.Any(), gomock.Any())
	mocks.ISCSI.EXPECT().Logout(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()

	err := core.detachISCSIVolume(context.Background(), "test-volume", ti, false, distlock.NewNoopLock())
	assert.NoError(t, err)
}

// TestDetachISCSIVolume_LUKS_PostBlockDeviceRemoval_LockDeleteFailed covers path at line 653 of
// detach.go: the LUKS device lingered past block device removal, EnsureLUKSDeviceClosed succeeds,
// but the locker cannot delete the lease. The function must return ErrLockDeleteFailed.
//
// SharedTarget=true with TargetHasMountedDevice returning true suppresses the logout path so the
// test only needs to set up expectations for the LUKS-specific calls and cleanup.
func TestDetachISCSIVolume_LUKS_PostBlockDeviceRemoval_LockDeleteFailed(t *testing.T) {
	core, mocks := newTestCore(t)
	iscsiMock := withMockedIscsiUtils(t)
	ti := solidfireTrackingInfo()
	ti.LUKSEncryption = "true"
	ti.DevicePath = "/dev/mapper/mpatha"
	ti.SharedTarget = true // suppresses logout to keep mock setup tractable
	deviceInfo := &models.ScsiDeviceInfo{MultipathDevice: "/dev/mapper/mpatha"}

	iscsiMock.EXPECT().GetISCSIHostSessionMapForTarget(gomock.Any(), gomock.Any()).Return(map[int]int{6: 3})
	mocks.ISCSI.EXPECT().GetDeviceInfoForLUN(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), false).
		Return(deviceInfo, nil)
	mocks.ISCSI.EXPECT().RemoveLUNFromSessions(gomock.Any(), gomock.Any(), gomock.Any())
	mocks.Devices.EXPECT().GetLUKSDeviceForMultipathDevice(ti.DevicePath).Return("/dev/mapper/luks-uuid", nil)
	mocks.Devices.EXPECT().EnsureLUKSDeviceClosedWithMaxWaitLimit(gomock.Any(), "/dev/mapper/luks-uuid").Return(nil)
	mocks.ISCSI.EXPECT().PrepareDeviceForRemoval(gomock.Any(), deviceInfo, gomock.Any(), nil, false, false).
		Return(deviceInfo.MultipathDevice, nil)
	mocks.Devices.EXPECT().RemoveGhostMultipathDevice(gomock.Any(), deviceInfo.MultipathDevice, gomock.Any()).Return(nil)
	// SharedTarget + TargetHasMountedDevice=true → logout=false, skip all RemovePortals/Logout calls.
	mocks.ISCSI.EXPECT().TargetHasMountedDevice(gomock.Any(), ti.IscsiTargetIQN).Return(true, nil)
	mocks.Mount.EXPECT().UmountAndRemoveTemporaryMountPoint(gomock.Any(), gomock.Any()).Return(nil)
	mocks.Devices.EXPECT().EnsureLUKSDeviceClosed(gomock.Any(), "/dev/mapper/luks-uuid").Return(nil)
	// RemoveMultipathDeviceMappingWithRetries and DeleteTrackingInfo are NOT expected: the error propagates.

	// A locker that succeeds on the first WithLock call and returns ErrLockDeleteFailed on the second.
	callCount := 0
	locker := lockerFunc(func(ctx context.Context, fn func(context.Context) error) error {
		callCount++
		if err := fn(ctx); err != nil {
			return err
		}
		if callCount >= 2 {
			return distlock.ErrLockDeleteFailed
		}
		return nil
	})

	err := core.detachISCSIVolume(context.Background(), "test-volume", ti, false, locker)
	require.Error(t, err)
	assert.True(t, errors.IsInternalError(err), "expected InternalError, got: %v", err)
}

// fakeDetachNVMeSubsystem hand-implements the slice of nvme.NVMeSubsystemInterface that
// detachNVMeVolume actually calls (rather than using the real *nvme.NVMeSubsystem), so these
// tests are not at the mercy of nvme_linux.go/nvme_darwin.go's platform-gated (GOOS-specific)
// real device-discovery and flush logic - e.g. on non-Linux dev machines,
// nvme.NVMeSubsystem.GetNVMeDeviceAt/NVMeDevice.FlushNVMeDevice unconditionally return
// errors.UnsupportedError, which would make every "device found" scenario untestable there. This
// also sidesteps nvme.NVMeDevice's unexported `command` field, which only real GOOS-specific
// scanning code can populate, so a *nvme.NVMeDevice built via struct literal from this package
// would panic if FlushDevice ever reached the real command execution path. Any interface method
// not overridden here is intentionally left nil-embedded (panics if called), matching the
// pattern already used by utils_test.go's fakeNVMeSubsystem.
type fakeDetachNVMeSubsystem struct {
	nvme.NVMeSubsystemInterface
	getDeviceErr       error
	disconnectErr      error
	disconnectCalls    int
	otherNamespaces    bool
	otherNamespacesErr error
	// queriedNsUUID records the namespace identity excluded from the host enumeration.
	queriedNsUUID string
}

func (f *fakeDetachNVMeSubsystem) Disconnect(context.Context) error {
	f.disconnectCalls++
	return f.disconnectErr
}

// HasNamespacesOtherThan feeds disconnectNVMeSubsystemIfNeeded's host-level identity check; the
// zero value therefore leaves the disconnect decision to the published session count.
func (f *fakeDetachNVMeSubsystem) HasNamespacesOtherThan(_ context.Context, nsUUID string) (bool, error) {
	f.queriedNsUUID = nsUUID
	return f.otherNamespaces, f.otherNamespacesErr
}

// GetNVMeDevice/GetNVMeDeviceAt always report "no device found" (nil, getDeviceErr): every
// detachNVMeVolume test below therefore exercises the nvmeDev==nil branches, which is sufficient
// to cover subsystem lookup, LUKS teardown, and disconnect-decision logic without needing a real,
// working *nvme.NVMeDevice (see the flush-retry-map note in this file's summary for why the flush
// branch itself is out of reach here).
func (f *fakeDetachNVMeSubsystem) GetNVMeDevice(context.Context, string) (*nvme.NVMeDevice, error) {
	return nil, f.getDeviceErr
}

func (f *fakeDetachNVMeSubsystem) GetNVMeDeviceAt(context.Context, string) (*nvme.NVMeDevice, error) {
	return nil, f.getDeviceErr
}

var _ nvme.NVMeSubsystemInterface = (*fakeDetachNVMeSubsystem)(nil)

func TestDetachNVMeVolume_NoDeviceFound_Success(t *testing.T) {
	clearNVMeFlushRetryMap(t)
	core, mocks := newTestCore(t)
	publishInfo := samplePublishInfo(NVMe)
	subsystem := &fakeDetachNVMeSubsystem{}

	mocks.NVMe.EXPECT().RemovePublishedNVMeSession(gomock.Any(), publishInfo.NVMeSubsystemNQN, publishInfo.NVMeNamespaceUUID).
		Return(false)
	mocks.NVMe.EXPECT().NewNVMeSubsystem(gomock.Any(), publishInfo.NVMeSubsystemNQN).Return(subsystem)
	mocks.Mount.EXPECT().UmountAndRemoveTemporaryMountPoint(gomock.Any(), publishInfo.GlobalMount).Return(nil)
	mocks.NodeHelper.EXPECT().DeleteTrackingInfo(gomock.Any(), "test-volume").Return(nil)

	err := core.detachNVMeVolume(context.Background(), "test-volume", publishInfo, false)
	assert.NoError(t, err)
	assert.Equal(t, 1, subsystem.disconnectCalls, "numNs==0 by default, so Disconnect must be invoked")
	assert.Equal(t, publishInfo.NVMeNamespaceUUID, subsystem.queriedNsUUID,
		"the namespace being detached must be the one excluded from the host enumeration")
}

func TestDetachNVMeVolume_GetNVMeDeviceNonNotFoundError(t *testing.T) {
	clearNVMeFlushRetryMap(t)
	core, mocks := newTestCore(t)
	publishInfo := samplePublishInfo(NVMe)
	subsystem := &fakeDetachNVMeSubsystem{getDeviceErr: errors.New("nvme-cli failed")}

	// No RemovePublishedNVMeSession expectation: the session is now removed only after the device is
	// torn down, so bailing out here leaves the published session in place for a later retry.
	mocks.NVMe.EXPECT().NewNVMeSubsystem(gomock.Any(), gomock.Any()).Return(subsystem)

	err := core.detachNVMeVolume(context.Background(), "test-volume", publishInfo, false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to get NVMe device")
}

func TestDetachNVMeVolume_GetNVMeDeviceNotFoundError_ContinuesCleanup(t *testing.T) {
	clearNVMeFlushRetryMap(t)
	core, mocks := newTestCore(t)
	publishInfo := samplePublishInfo(NVMe)
	subsystem := &fakeDetachNVMeSubsystem{getDeviceErr: errors.NotFoundError("no device")}

	mocks.NVMe.EXPECT().RemovePublishedNVMeSession(gomock.Any(), gomock.Any(), gomock.Any()).Return(false)
	mocks.NVMe.EXPECT().NewNVMeSubsystem(gomock.Any(), gomock.Any()).Return(subsystem)
	mocks.Mount.EXPECT().UmountAndRemoveTemporaryMountPoint(gomock.Any(), gomock.Any()).Return(nil)
	mocks.NodeHelper.EXPECT().DeleteTrackingInfo(gomock.Any(), "test-volume").Return(nil)

	err := core.detachNVMeVolume(context.Background(), "test-volume", publishInfo, false)
	assert.NoError(t, err)
}

func TestDetachNVMeVolume_LUKSTeardown_NoDeviceFound(t *testing.T) {
	clearNVMeFlushRetryMap(t)
	core, mocks := newTestCore(t)
	publishInfo := samplePublishInfo(NVMe)
	publishInfo.LUKSEncryption = "true"
	subsystem := &fakeDetachNVMeSubsystem{}

	mocks.NVMe.EXPECT().RemovePublishedNVMeSession(gomock.Any(), gomock.Any(), gomock.Any()).Return(false)
	mocks.NVMe.EXPECT().NewNVMeSubsystem(gomock.Any(), gomock.Any()).Return(subsystem)
	mocks.Devices.EXPECT().GetLUKSDevicePathForDevicePath(gomock.Any(), publishInfo.DevicePath).
		Return("/dev/mapper/luks-uuid", nil)
	mocks.Devices.EXPECT().EnsureLUKSDeviceClosedWithMaxWaitLimit(gomock.Any(), "/dev/mapper/luks-uuid").Return(nil)
	mocks.Mount.EXPECT().UmountAndRemoveTemporaryMountPoint(gomock.Any(), gomock.Any()).Return(nil)
	mocks.Devices.EXPECT().EnsureLUKSDeviceClosed(gomock.Any(), "/dev/mapper/luks-uuid").Return(nil)
	mocks.NodeHelper.EXPECT().DeleteTrackingInfo(gomock.Any(), "test-volume").Return(nil)

	err := core.detachNVMeVolume(context.Background(), "test-volume", publishInfo, false)
	assert.NoError(t, err)
}

func TestDetachNVMeVolume_LUKSDevicePathLookupError(t *testing.T) {
	clearNVMeFlushRetryMap(t)
	core, mocks := newTestCore(t)
	publishInfo := samplePublishInfo(NVMe)
	publishInfo.LUKSEncryption = "true"
	subsystem := &fakeDetachNVMeSubsystem{}

	// No RemovePublishedNVMeSession expectation: this failure precedes the session removal, which now
	// happens only after LUKS teardown completes.
	mocks.NVMe.EXPECT().NewNVMeSubsystem(gomock.Any(), gomock.Any()).Return(subsystem)
	mocks.Devices.EXPECT().GetLUKSDevicePathForDevicePath(gomock.Any(), publishInfo.DevicePath).
		Return("", errors.New("lookup failed"))

	err := core.detachNVMeVolume(context.Background(), "test-volume", publishInfo, false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "lookup failed")
}

func TestDetachNVMeVolume_UmountTempMountPointError(t *testing.T) {
	clearNVMeFlushRetryMap(t)
	core, mocks := newTestCore(t)
	publishInfo := samplePublishInfo(NVMe)
	subsystem := &fakeDetachNVMeSubsystem{}

	mocks.NVMe.EXPECT().RemovePublishedNVMeSession(gomock.Any(), gomock.Any(), gomock.Any()).Return(false)
	mocks.NVMe.EXPECT().NewNVMeSubsystem(gomock.Any(), gomock.Any()).Return(subsystem)
	mocks.Mount.EXPECT().UmountAndRemoveTemporaryMountPoint(gomock.Any(), gomock.Any()).
		Return(errors.New("umount failed"))

	err := core.detachNVMeVolume(context.Background(), "test-volume", publishInfo, false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to remove temporary directory")
}

func TestDetachNVMeVolume_DeleteTrackingInfoError(t *testing.T) {
	clearNVMeFlushRetryMap(t)
	core, mocks := newTestCore(t)
	publishInfo := samplePublishInfo(NVMe)
	subsystem := &fakeDetachNVMeSubsystem{}

	mocks.NVMe.EXPECT().RemovePublishedNVMeSession(gomock.Any(), gomock.Any(), gomock.Any()).Return(false)
	mocks.NVMe.EXPECT().NewNVMeSubsystem(gomock.Any(), gomock.Any()).Return(subsystem)
	mocks.Mount.EXPECT().UmountAndRemoveTemporaryMountPoint(gomock.Any(), gomock.Any()).Return(nil)
	mocks.NodeHelper.EXPECT().DeleteTrackingInfo(gomock.Any(), "test-volume").Return(errors.New("delete failed"))

	err := core.detachNVMeVolume(context.Background(), "test-volume", publishInfo, false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "delete failed")
}

func TestDetachNVMeVolume_DisconnectSkippedWhenNamespacesRemain(t *testing.T) {
	clearNVMeFlushRetryMap(t)
	core, mocks := newTestCore(t)
	publishInfo := samplePublishInfo(NVMe)

	// Pre-populate the package-level published session map with a namespace still attached to
	// this subsystem, so disconnectNVMeSubsystemIfNeeded's numNs>0 check skips Disconnect().
	publishedNVMeSessions.AddNVMeSession(*nvme.NewNVMeSubsystem(publishInfo.NVMeSubsystemNQN, mocks.Command, afero.NewMemMapFs()), nil)
	publishedNVMeSessions.AddNamespaceToSession(publishInfo.NVMeSubsystemNQN, "some-other-namespace-uuid", nil)
	t.Cleanup(func() { publishedNVMeSessions.RemoveNVMeSession(publishInfo.NVMeSubsystemNQN) })

	subsystem := &fakeDetachNVMeSubsystem{}

	mocks.NVMe.EXPECT().RemovePublishedNVMeSession(gomock.Any(), gomock.Any(), gomock.Any()).Return(false)
	mocks.NVMe.EXPECT().NewNVMeSubsystem(gomock.Any(), gomock.Any()).Return(subsystem)
	mocks.Mount.EXPECT().UmountAndRemoveTemporaryMountPoint(gomock.Any(), gomock.Any()).Return(nil)
	mocks.NodeHelper.EXPECT().DeleteTrackingInfo(gomock.Any(), "test-volume").Return(nil)

	err := core.detachNVMeVolume(context.Background(), "test-volume", publishInfo, false)
	assert.NoError(t, err)
	assert.Equal(t, 0, subsystem.disconnectCalls, "a remaining namespace must prevent disconnect")
}

func TestDetachNVMeVolume_DisconnectErrorIsNonFatal(t *testing.T) {
	clearNVMeFlushRetryMap(t)
	core, mocks := newTestCore(t)
	publishInfo := samplePublishInfo(NVMe)
	subsystem := &fakeDetachNVMeSubsystem{disconnectErr: errors.New("disconnect failed")}

	mocks.NVMe.EXPECT().RemovePublishedNVMeSession(gomock.Any(), gomock.Any(), gomock.Any()).Return(false)
	mocks.NVMe.EXPECT().NewNVMeSubsystem(gomock.Any(), gomock.Any()).Return(subsystem)
	mocks.Mount.EXPECT().UmountAndRemoveTemporaryMountPoint(gomock.Any(), gomock.Any()).Return(nil)
	mocks.NodeHelper.EXPECT().DeleteTrackingInfo(gomock.Any(), "test-volume").Return(nil)

	// disconnectNVMeSubsystemIfNeeded's error is logged and swallowed; detach must still proceed
	// with the rest of cleanup and return success.
	err := core.detachNVMeVolume(context.Background(), "test-volume", publishInfo, false)
	assert.NoError(t, err)
}

func TestDetachNVMeVolume_DisconnectLockTimeoutPropagates(t *testing.T) {
	clearNVMeFlushRetryMap(t)
	core, mocks := newTestCore(t)
	publishInfo := samplePublishInfo(NVMe)
	subsystem := &fakeDetachNVMeSubsystem{}

	previousTimeout := sharedLocksNodeLockTimeout
	t.Cleanup(func() { sharedLocksNodeLockTimeout = previousTimeout })

	mocks.NVMe.EXPECT().RemovePublishedNVMeSession(
		gomock.Any(), publishInfo.NVMeSubsystemNQN, publishInfo.NVMeNamespaceUUID,
	).DoAndReturn(func(*nvme.NVMeSessions, string, string) bool {
		// The initial session-lock operation has completed. Make the following disconnect
		// lock attempt report a timeout without relying on wall-clock scheduling.
		sharedLocksNodeLockTimeout = -time.Nanosecond
		return false
	})
	mocks.NVMe.EXPECT().NewNVMeSubsystem(gomock.Any(), publishInfo.NVMeSubsystemNQN).Return(subsystem)

	err := core.detachNVMeVolume(context.Background(), "test-volume", publishInfo, false)

	require.Error(t, err)
	assert.True(t, errors.IsMaxWaitExceededError(err))
	assert.Zero(t, subsystem.disconnectCalls)
}
