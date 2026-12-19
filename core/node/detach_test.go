// Copyright 2026 NetApp, Inc. All Rights Reserved.

package node

import (
	"context"
	"encoding/hex"
	"fmt"
	"testing"
	"time"

	"github.com/cenkalti/backoff/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	mockNodeHelpers "github.com/netapp/trident/mocks/mock_frontend/mock_csi/mock_node_helpers"
	"github.com/netapp/trident/mocks/mock_utils/mock_fcp"
	"github.com/netapp/trident/mocks/mock_utils/mock_iscsi"
	"github.com/netapp/trident/pkg/locks/distlock"
	"github.com/netapp/trident/utils/errors"
	"github.com/netapp/trident/utils/models"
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
		assert.Equal(t, []string{portal2}, got.AllISCSIPortals())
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

const nvmeTestCryptID = "CRYPT-LUKS2-x"

// nvmeTrackingInfo is the tracking info of a staged NVMe volume whose device stack is recorded, so detach
// reads it from the file instead of discovering it. A LUKS volume has the crypt layer on top of the namespace.
func nvmeTrackingInfo(publishInfo *models.VolumePublishInfo) *models.VolumeTrackingInfo {
	trackingInfo := &models.VolumeTrackingInfo{
		VolumePublishInfo: *publishInfo,
		PublishedPaths:    map[string]struct{}{},
	}
	trackingInfo.BlockAttachInfo.Devices = models.BlockDeviceStack{
		{ID: publishInfo.NVMeNamespaceUUID, Type: models.BlockDeviceDisk},
	}
	if publishInfo.UseLUKS() {
		trackingInfo.BlockAttachInfo.Devices = append(trackingInfo.BlockAttachInfo.Devices,
			models.BlockDeviceInfo{ID: nvmeTestCryptID, Type: models.BlockDeviceCrypt, Base: publishInfo.NVMeNamespaceUUID})
	}
	return trackingInfo
}

func detachNVMe(core *Core, mocks *testMocks, publishInfo *models.VolumePublishInfo, force bool) error {
	return detachNVMeTracked(core, mocks, nvmeTrackingInfo(publishInfo), force)
}

func detachNVMeTracked(core *Core, mocks *testMocks, trackingInfo *models.VolumeTrackingInfo, force bool) error {
	mocks.NodeHelper.EXPECT().ReadTrackingInfo(gomock.Any(), "test-volume").Return(trackingInfo, nil)
	return core.detach(context.Background(), "test-volume", force)
}

// expectNVMeDetachCleanup expects the tracking info deletion that follows a successful driver detach.
func expectNVMeDetachCleanup(mocks *testMocks, publishInfo *models.VolumePublishInfo) {
	mocks.NodeHelper.EXPECT().DeleteTrackingInfo(gomock.Any(), "test-volume").Return(nil)
}

func TestDetachNVMeVolume_Success_Order(t *testing.T) {
	core, mocks := newTestCore(t)
	publishInfo := samplePublishInfo(NVMe)

	gomock.InOrder(
		mocks.NVMeDriver.EXPECT().Detach(gomock.Any(), "test-volume", gomock.Any(), gomock.Any()).DoAndReturn(
			func(_ context.Context, _ string, state *models.VolumeAttachState, spec *models.VolumeDetachSpec) error {
				assert.Equal(t, publishInfo.NVMeSubsystemNQN, state.NVMeSubsystemNQN)
				assert.Equal(t, publishInfo.NVMeNamespaceUUID, state.NVMeNamespaceUUID)
				assert.Equal(t, publishInfo.GlobalMount, state.GlobalMount, "for the temporary expand mount")
				assert.Equal(t, &models.VolumeDetachSpec{InternalID: publishInfo.InternalID}, spec)
				return nil
			}),
		mocks.NodeHelper.EXPECT().DeleteTrackingInfo(gomock.Any(), "test-volume").Return(nil),
	)

	err := detachNVMe(core, mocks, publishInfo, false)
	assert.NoError(t, err)
}

func TestDetachNVMeVolume_SpecCarriesForceAndUnsafeDetach(t *testing.T) {
	core, mocks := newTestCore(t, WithUnsafeDetach(true))
	publishInfo := samplePublishInfo(NVMe)

	mocks.NVMeDriver.EXPECT().Detach(
		gomock.Any(), "test-volume", gomock.Any(), &models.VolumeDetachSpec{Force: true, IgnoreFlushErrors: true},
	).Return(nil)
	expectNVMeDetachCleanup(mocks, publishInfo)

	assert.NoError(t, detachNVMe(core, mocks, publishInfo, true))
}

// A driver failure to find the namespace, other than not found, aborts the detach.
func TestDetachNVMeVolume_DriverDetachError(t *testing.T) {
	core, mocks := newTestCore(t)
	publishInfo := samplePublishInfo(NVMe)

	mocks.NVMeDriver.EXPECT().Detach(gomock.Any(), "test-volume", gomock.Any(), gomock.Any()).
		Return(errors.New("failed to get NVMe device: nvme-cli failed"))

	err := detachNVMe(core, mocks, publishInfo, false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to get NVMe device")
}

func TestDetachNVMeVolume_LeaseErrorsMapToCSIStatus(t *testing.T) {
	conflict := fmt.Errorf("%w: held by node-b", distlock.ErrLockAcquireConflict)
	deleteFailed := fmt.Errorf("%w: lease vol", distlock.ErrLockDeleteFailed)

	for name, tc := range map[string]struct {
		err   error
		check func(error) bool
	}{
		"conflict is retriable":     {conflict, errors.IsVolumeStateError},
		"delete failed is internal": {deleteFailed, errors.IsInternalError},
	} {
		t.Run(name, func(t *testing.T) {
			core, mocks := newTestCore(t)
			mocks.NVMeDriver.EXPECT().Detach(gomock.Any(), "test-volume", gomock.Any(), gomock.Any()).Return(tc.err)

			err := detachNVMe(core, mocks, samplePublishInfo(NVMe), false)

			assert.True(t, tc.check(err))
		})
	}
}

func TestDetachNVMeVolume_TrackingInfoWithoutDeviceStack(t *testing.T) {
	core, mocks := newTestCore(t)
	publishInfo := samplePublishInfo(NVMe)

	// A tracking file with no device stack reaches the driver unchanged; the driver resolves it from the host.
	mocks.NVMeDriver.EXPECT().Detach(gomock.Any(), "test-volume", gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, _ string, state *models.VolumeAttachState, _ *models.VolumeDetachSpec) error {
			assert.Empty(t, state.Devices)
			assert.Equal(t, publishInfo.NVMeNamespaceUUID, state.NVMeNamespaceUUID)
			return nil
		})
	expectNVMeDetachCleanup(mocks, publishInfo)

	trackingInfo := &models.VolumeTrackingInfo{VolumePublishInfo: *publishInfo}
	err := detachNVMeTracked(core, mocks, trackingInfo, false)
	assert.NoError(t, err)
}

func TestDetachNVMeVolume_LUKSTeardown(t *testing.T) {
	core, mocks := newTestCore(t)
	publishInfo := samplePublishInfo(NVMe)
	publishInfo.LUKSEncryption = "true"
	publishInfo.InternalID = "trident_pvc_1"

	mocks.NVMeDriver.EXPECT().Detach(gomock.Any(), "test-volume", gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, _ string, state *models.VolumeAttachState, spec *models.VolumeDetachSpec) error {
			assert.True(t, state.Encryption.IsLUKS())
			crypt, ok := state.BlockAttachInfo.Devices.Find(models.BlockDeviceCrypt)
			require.True(t, ok)
			assert.Equal(t, nvmeTestCryptID, crypt.ID)
			assert.Equal(t, &models.VolumeDetachSpec{InternalID: "trident_pvc_1"}, spec)
			return nil
		})
	mocks.NodeHelper.EXPECT().DeleteTrackingInfo(gomock.Any(), "test-volume").Return(nil)

	err := detachNVMe(core, mocks, publishInfo, false)
	assert.NoError(t, err)
}

func TestDetachNVMeVolume_DeleteTrackingInfoError(t *testing.T) {
	core, mocks := newTestCore(t)
	publishInfo := samplePublishInfo(NVMe)

	mocks.NVMeDriver.EXPECT().Detach(gomock.Any(), "test-volume", gomock.Any(), gomock.Any()).Return(nil)
	mocks.NodeHelper.EXPECT().DeleteTrackingInfo(gomock.Any(), "test-volume").Return(errors.New("delete failed"))

	err := detachNVMe(core, mocks, publishInfo, false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "delete failed")
}

func TestDetachNVMeVolume_DetachMaxWaitExceededReturnsEarly(t *testing.T) {
	core, mocks := newTestCore(t)
	publishInfo := samplePublishInfo(NVMe)

	// DeleteTrackingInfo is not expected: the early return skips it and kubelet retries.
	mocks.NVMeDriver.EXPECT().Detach(gomock.Any(), "test-volume", gomock.Any(), gomock.Any()).
		Return(errors.MaxWaitExceededError("request waited too long for the lock"))

	err := detachNVMe(core, mocks, publishInfo, false)

	require.Error(t, err)
	assert.True(t, errors.IsMaxWaitExceededError(err))
}

const (
	testFCPHost       = "host5"
	testMpathDevice   = "/dev/dm-3"
	testLUKSMapper    = "/dev/mapper/luks-pvc-7f3c"
	testLegacyLUKSDev = "/dev/mapper/luks-pvc-legacy"
)

// TestDetachProtocolVolumes_LimiterRejectionStopsBeforeHostWork pins that every protocol detach
// returns the limiter's admission error unchanged and touches neither the host nor the tracking
// file (the strict mocks have no expectations), so a rejected unstage can be retried safely.
func TestDetachProtocolVolumes_LimiterRejectionStopsBeforeHostWork(t *testing.T) {
	admissionErr := errors.New("detach limiter rejected the request")
	tests := []struct {
		name     string
		key      string
		protocol models.StorageProtocol
		detach   func(ctx context.Context, core *Core, ti *models.VolumeTrackingInfo) error
	}{
		{
			name: "NFS", key: detachNFSVolumeKey, protocol: NFS,
			detach: func(ctx context.Context, core *Core, _ *models.VolumeTrackingInfo) error {
				return core.detachNFSVolume(ctx, "test-volume")
			},
		},
		{
			name: "SMB", key: detachSMBVolumeKey, protocol: SMB,
			detach: func(ctx context.Context, core *Core, ti *models.VolumeTrackingInfo) error {
				return core.detachSMBVolume(ctx, "test-volume", ti)
			},
		},
		{
			name: "FCP", key: detachFCPVolumeKey, protocol: FCP,
			detach: func(ctx context.Context, core *Core, ti *models.VolumeTrackingInfo) error {
				return core.detachFCPVolumeRetry(ctx, "test-volume", &ti.VolumePublishInfo, false)
			},
		},
		{
			name: "iSCSI", key: detachISCSIVolumeKey, protocol: ISCSI,
			detach: func(ctx context.Context, core *Core, ti *models.VolumeTrackingInfo) error {
				return core.detachISCSIVolumeRetry(ctx, "test-volume", ti, false, distlock.NewNoopLock())
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			core, _ := newTestCore(t)
			withMockedFcpUtils(t)
			withMockedIscsiUtils(t)
			withRejectingLimiter(t, core, ctx, tt.key, admissionErr)

			err := tt.detach(ctx, core, sampleTrackingInfo(tt.protocol))

			assert.ErrorIs(t, err, admissionErr, "the limiter's admission error must be returned unchanged")
		})
	}
}

// TestDetachInternal_LockForErrorStopsBeforeProtocolDetach pins that detach fails with a
// distributed-lock error, and dispatches to no protocol, when the volume's lock cannot be built.
func TestDetachInternal_LockForErrorStopsBeforeProtocolDetach(t *testing.T) {
	ctx := context.Background()
	nodeHelper := mockNodeHelpers.NewMockNodeHelper(gomock.NewController(t))
	core, _ := newTestCore(t, WithNodeHelper(nodeHelper))
	ti := sampleTrackingInfo(ISCSI)

	nodeHelper.EXPECT().ReadTrackingInfo(ctx, "test-volume").Return(ti, nil).Times(1)
	nodeHelper.EXPECT().LockFor(ctx, "test-volume", &ti.VolumePublishInfo).
		Return(nil, errors.New("lease API unavailable")).Times(1)

	err := core.detach(ctx, "test-volume", false)

	require.Error(t, err, "a lock that cannot be built must fail the detach")
	assert.ErrorContains(t, err, "failed to create distributed lock for volume test-volume",
		"the error must name the volume whose lock failed")
	assert.ErrorContains(t, err, "lease API unavailable", "the error must carry the lock failure")
}

// TestDetachInternal_DispatchesEachBlockAndSMBProtocol pins that detach routes SMB, FCP, iSCSI and
// NVMe tracking info to that protocol's detach, which ends by deleting the tracking file.
func TestDetachInternal_DispatchesEachBlockAndSMBProtocol(t *testing.T) {
	tests := []struct {
		name       string
		protocol   models.StorageProtocol
		setupMocks func(ctx context.Context, t *testing.T, mocks *testMocks, ti *models.VolumeTrackingInfo)
	}{
		{
			name:     "SMB",
			protocol: SMB,
			setupMocks: func(ctx context.Context, _ *testing.T, mocks *testMocks, ti *models.VolumeTrackingInfo) {
				mocks.Filesystem.EXPECT().GetUnmountPath(ctx, ti).Return(ti.SMBPath, nil).Times(1)
				mocks.Mount.EXPECT().UmountSMBPath(ctx, ti.SMBPath, ti.GlobalMount).Return(nil).Times(1)
			},
		},
		{
			name:     "FCP",
			protocol: FCP,
			setupMocks: func(ctx context.Context, t *testing.T, mocks *testMocks, ti *models.VolumeTrackingInfo) {
				fcpMock := withMockedFcpUtils(t)
				fcpMock.EXPECT().GetFCPHostSessionMapForTarget(ctx, ti.FCTargetWWNN).Return([]map[string]int{}).Times(1)
				fcpMock.EXPECT().GetSysfsBlockDirsForLUN(0, []map[string]int{}).Return([]string{}).Times(1)
				fcpMock.EXPECT().GetDevicesForLUN([]string{}).Return([]string{}, nil).Times(1)
				mocks.Devices.EXPECT().RemoveMultipathDeviceMappingWithRetries(ctx, ti.DevicePath,
					uint64(removeMultipathDeviceMappingRetries), removeMultipathDeviceMappingRetryDelay).Return(nil).Times(1)
			},
		},
		{
			name:     "iSCSI",
			protocol: ISCSI,
			setupMocks: func(ctx context.Context, t *testing.T, mocks *testMocks, ti *models.VolumeTrackingInfo) {
				ti.IscsiTargetIQN = solidfireTrackingInfo().IscsiTargetIQN
				iscsiMock := withMockedIscsiUtils(t)
				iscsiMock.EXPECT().GetISCSIHostSessionMapForTarget(ctx, ti.IscsiTargetIQN).Return(map[int]int{}).Times(1)
				mocks.Devices.EXPECT().RemoveMultipathDeviceMappingWithRetries(ctx, ti.DevicePath,
					uint64(removeMultipathDeviceMappingRetries), removeMultipathDeviceMappingRetryDelay).Return(nil).Times(1)
			},
		},
		{
			name:     "NVMe",
			protocol: NVMe,
			setupMocks: func(ctx context.Context, _ *testing.T, mocks *testMocks, ti *models.VolumeTrackingInfo) {
				mocks.NVMeDriver.EXPECT().Detach(ctx, "test-volume", gomock.Any(), gomock.Any()).Return(nil).Times(1)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			core, mocks := newTestCore(t)
			ti := sampleTrackingInfo(tt.protocol)

			mocks.NodeHelper.EXPECT().ReadTrackingInfo(ctx, "test-volume").Return(ti, nil).Times(1)
			tt.setupMocks(ctx, t, mocks, ti)
			mocks.NodeHelper.EXPECT().DeleteTrackingInfo(ctx, "test-volume").Return(nil).Times(1)

			err := core.detach(ctx, "test-volume", false)

			assert.NoError(t, err, "a clean protocol detach must succeed")
		})
	}
}

// expectFCPNoDevicesFound sets the fcpUtils expectations of an FCP detach whose LUN has no block
// devices left on the host, the state a retry sees after an earlier attempt removed them.
func expectFCPNoDevicesFound(ctx context.Context, fcpMock *mock_fcp.MockFcpReconcileUtils, pi *models.VolumePublishInfo) {
	fcpMock.EXPECT().GetFCPHostSessionMapForTarget(ctx, pi.FCTargetWWNN).Return([]map[string]int{}).Times(1)
	fcpMock.EXPECT().GetSysfsBlockDirsForLUN(int(pi.FCPLunNumber), []map[string]int{}).Return([]string{}).Times(1)
	fcpMock.EXPECT().GetDevicesForLUN([]string{}).Return([]string{}, nil).Times(1)
}

// TestDetachFCPVolumeRetry_RetriesUntilAnAttemptSucceeds pins that a failed FCP detach attempt is
// retried with the same publish info and that a later clean attempt makes the unstage succeed.
func TestDetachFCPVolumeRetry_RetriesUntilAnAttemptSucceeds(t *testing.T) {
	ctx := context.Background()
	core, mocks := newTestCore(t)
	fcpMock := withMockedFcpUtils(t)
	publishInfo := samplePublishInfo(FCP)
	hostSessionMap := []map[string]int{{testFCPHost: 1}}

	gomock.InOrder(
		fcpMock.EXPECT().GetFCPHostSessionMapForTarget(ctx, publishInfo.FCTargetWWNN).Return(hostSessionMap).Times(1),
		fcpMock.EXPECT().GetSysfsBlockDirsForLUN(0, hostSessionMap).Return([]string{"/sys/block/sdc"}).Times(1),
		fcpMock.EXPECT().GetDevicesForLUN([]string{"/sys/block/sdc"}).
			Return(nil, errors.New("sysfs busy")).Times(1),
		fcpMock.EXPECT().GetFCPHostSessionMapForTarget(ctx, publishInfo.FCTargetWWNN).Return([]map[string]int{}).Times(1),
		fcpMock.EXPECT().GetSysfsBlockDirsForLUN(0, []map[string]int{}).Return([]string{}).Times(1),
		fcpMock.EXPECT().GetDevicesForLUN([]string{}).Return([]string{}, nil).Times(1),
	)
	mocks.Devices.EXPECT().RemoveMultipathDeviceMappingWithRetries(ctx, publishInfo.DevicePath,
		uint64(removeMultipathDeviceMappingRetries), removeMultipathDeviceMappingRetryDelay).Return(nil).Times(1)
	mocks.NodeHelper.EXPECT().DeleteTrackingInfo(ctx, "test-volume").Return(nil).Times(1)

	err := core.detachFCPVolumeRetry(ctx, "test-volume", publishInfo, false)

	assert.NoError(t, err, "a transient failure followed by a clean attempt must succeed")
}

// TestDetachFCPVolumeRetry_PermanentErrorIsReturnedWithoutRetry pins that an attempt failing with
// a permanent error stops the retries at once and returns that error.
func TestDetachFCPVolumeRetry_PermanentErrorIsReturnedWithoutRetry(t *testing.T) {
	ctx := context.Background()
	core, mocks := newTestCore(t)
	fcpMock := withMockedFcpUtils(t)
	publishInfo := samplePublishInfo(FCP)
	deleteErr := errors.New("tracking file is read-only")

	expectFCPNoDevicesFound(ctx, fcpMock, publishInfo)
	mocks.Devices.EXPECT().RemoveMultipathDeviceMappingWithRetries(ctx, publishInfo.DevicePath,
		uint64(removeMultipathDeviceMappingRetries), removeMultipathDeviceMappingRetryDelay).Return(nil).Times(1)
	mocks.NodeHelper.EXPECT().DeleteTrackingInfo(ctx, "test-volume").Return(backoff.Permanent(deleteErr)).Times(1)

	err := core.detachFCPVolumeRetry(ctx, "test-volume", publishInfo, false)

	assert.ErrorIs(t, err, deleteErr, "the permanent error must be returned after one attempt")
}

// TestDetachFCPVolume_NoDevicesLeftCleanupIsBestEffort pins that when the LUN has no devices left
// (an earlier attempt removed them), LUKS lookup and close failures and multipath removal failures
// do not block the tracking file removal, and that only a tracking-file removal failure is returned.
func TestDetachFCPVolume_NoDevicesLeftCleanupIsBestEffort(t *testing.T) {
	deleteErr := errors.New("tracking file is read-only")
	tests := []struct {
		name       string
		luks       bool
		setupMocks func(ctx context.Context, mocks *testMocks, pi *models.VolumePublishInfo)
		deleteErr  error
		assertErr  assert.ErrorAssertionFunc
	}{
		{
			name: "LUKS mapper not found still closes and removes the map",
			luks: true,
			setupMocks: func(ctx context.Context, mocks *testMocks, pi *models.VolumePublishInfo) {
				mocks.Devices.EXPECT().GetLUKSDeviceForMultipathDevice(pi.DevicePath).
					Return("", errors.NotFoundError("no LUKS holder")).Times(1)
				mocks.Devices.EXPECT().EnsureLUKSDeviceClosedWithMaxWaitLimit(ctx, "").Return(nil).Times(1)
				mocks.Devices.EXPECT().RemoveMultipathDeviceMappingWithRetries(ctx, pi.DevicePath,
					uint64(removeMultipathDeviceMappingRetries), removeMultipathDeviceMappingRetryDelay).
					Return(nil).Times(1)
			},
			assertErr: assert.NoError,
		},
		{
			name: "LUKS mapper lookup failure is not fatal",
			luks: true,
			setupMocks: func(ctx context.Context, mocks *testMocks, pi *models.VolumePublishInfo) {
				mocks.Devices.EXPECT().GetLUKSDeviceForMultipathDevice(pi.DevicePath).
					Return("", errors.New("dmsetup failed")).Times(1)
				mocks.Devices.EXPECT().EnsureLUKSDeviceClosedWithMaxWaitLimit(ctx, "").Return(nil).Times(1)
				mocks.Devices.EXPECT().RemoveMultipathDeviceMappingWithRetries(ctx, pi.DevicePath,
					uint64(removeMultipathDeviceMappingRetries), removeMultipathDeviceMappingRetryDelay).
					Return(nil).Times(1)
			},
			assertErr: assert.NoError,
		},
		{
			name: "LUKS close failure is not fatal",
			luks: true,
			setupMocks: func(ctx context.Context, mocks *testMocks, pi *models.VolumePublishInfo) {
				mocks.Devices.EXPECT().GetLUKSDeviceForMultipathDevice(pi.DevicePath).Return(testLUKSMapper, nil).Times(1)
				mocks.Devices.EXPECT().EnsureLUKSDeviceClosedWithMaxWaitLimit(ctx, testLUKSMapper).
					Return(errors.New("device busy")).Times(1)
				mocks.Devices.EXPECT().RemoveMultipathDeviceMappingWithRetries(ctx, pi.DevicePath,
					uint64(removeMultipathDeviceMappingRetries), removeMultipathDeviceMappingRetryDelay).
					Return(nil).Times(1)
			},
			assertErr: assert.NoError,
		},
		{
			name: "multipath removal failure is not fatal",
			setupMocks: func(ctx context.Context, mocks *testMocks, pi *models.VolumePublishInfo) {
				mocks.Devices.EXPECT().RemoveMultipathDeviceMappingWithRetries(ctx, pi.DevicePath,
					uint64(removeMultipathDeviceMappingRetries), removeMultipathDeviceMappingRetryDelay).
					Return(errors.New("map in use")).Times(1)
			},
			assertErr: assert.NoError,
		},
		{
			name: "tracking file removal failure is returned",
			setupMocks: func(ctx context.Context, mocks *testMocks, pi *models.VolumePublishInfo) {
				mocks.Devices.EXPECT().RemoveMultipathDeviceMappingWithRetries(ctx, pi.DevicePath,
					uint64(removeMultipathDeviceMappingRetries), removeMultipathDeviceMappingRetryDelay).
					Return(nil).Times(1)
			},
			deleteErr: deleteErr,
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.ErrorIs(t, err, deleteErr, "a tracking file removal failure must be returned")
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			core, mocks := newTestCore(t)
			fcpMock := withMockedFcpUtils(t)
			publishInfo := samplePublishInfo(FCP)
			publishInfo.DevicePath = testMpathDevice
			if tt.luks {
				publishInfo.LUKSEncryption = "true"
			}

			expectFCPNoDevicesFound(ctx, fcpMock, publishInfo)
			tt.setupMocks(ctx, mocks, publishInfo)
			mocks.NodeHelper.EXPECT().DeleteTrackingInfo(ctx, "test-volume").Return(tt.deleteErr).Times(1)

			err := core.detachFCPVolume(ctx, "test-volume", publishInfo, false)

			tt.assertErr(t, err, "only a tracking file removal failure may fail the cleanup-only detach")
		})
	}
}

// TestDetachFCPVolume_DeviceFoundLUKSTeardown pins the LUKS teardown of an FCP detach that still
// finds the LUN's devices: the mapper is closed before the device is removed, a lookup or close
// failure stops the detach before any device is removed (except an exceeded close wait), a legacy
// LUKS device path is replaced by the multipath device, and a final multipath removal or tracking
// file removal failure is returned.
func TestDetachFCPVolume_DeviceFoundLUKSTeardown(t *testing.T) {
	lookupErr := errors.New("dmsetup failed")
	closeErr := errors.New("cryptsetup close failed")
	flushErr := errors.New("multipath -f failed")
	deleteErr := errors.New("tracking file is read-only")
	tests := []struct {
		name           string
		luks           bool
		devicePath     string
		setupMocks     func(ctx context.Context, mocks *testMocks, pi *models.VolumePublishInfo, di *models.ScsiDeviceInfo)
		assertErr      assert.ErrorAssertionFunc
		wantDevicePath string
	}{
		{
			name: "mapper closed before removal and again after the temporary mount", luks: true,
			devicePath: testMpathDevice,
			setupMocks: func(ctx context.Context, mocks *testMocks, pi *models.VolumePublishInfo, di *models.ScsiDeviceInfo) {
				mocks.Devices.EXPECT().GetLUKSDeviceForMultipathDevice(testMpathDevice).Return(testLUKSMapper, nil).Times(1)
				mocks.Devices.EXPECT().EnsureLUKSDeviceClosedWithMaxWaitLimit(ctx, testLUKSMapper).Return(nil).Times(1)
				expectFCPDeviceRemoval(ctx, mocks, pi, di)
				mocks.Devices.EXPECT().EnsureLUKSDeviceClosed(ctx, testLUKSMapper).
					Return(errors.New("already closed")).Times(1)
				expectFCPFlushAndDelete(ctx, mocks, nil, nil)
			},
			assertErr:      assert.NoError,
			wantDevicePath: testMpathDevice,
		},
		{
			name: "close wait exceeded continues with device removal", luks: true, devicePath: testMpathDevice,
			setupMocks: func(ctx context.Context, mocks *testMocks, pi *models.VolumePublishInfo, di *models.ScsiDeviceInfo) {
				mocks.Devices.EXPECT().GetLUKSDeviceForMultipathDevice(testMpathDevice).Return(testLUKSMapper, nil).Times(1)
				mocks.Devices.EXPECT().EnsureLUKSDeviceClosedWithMaxWaitLimit(ctx, testLUKSMapper).
					Return(errors.MaxWaitExceededError("close is taking too long")).Times(1)
				expectFCPDeviceRemoval(ctx, mocks, pi, di)
				mocks.Devices.EXPECT().EnsureLUKSDeviceClosed(ctx, testLUKSMapper).Return(nil).Times(1)
				expectFCPFlushAndDelete(ctx, mocks, nil, nil)
			},
			assertErr:      assert.NoError,
			wantDevicePath: testMpathDevice,
		},
		{
			name: "mapper not found skips both LUKS closes", luks: true, devicePath: testMpathDevice,
			setupMocks: func(ctx context.Context, mocks *testMocks, pi *models.VolumePublishInfo, di *models.ScsiDeviceInfo) {
				mocks.Devices.EXPECT().GetLUKSDeviceForMultipathDevice(testMpathDevice).
					Return("", errors.NotFoundError("no LUKS holder")).Times(1)
				expectFCPDeviceRemoval(ctx, mocks, pi, di)
				expectFCPFlushAndDelete(ctx, mocks, nil, nil)
			},
			assertErr:      assert.NoError,
			wantDevicePath: testMpathDevice,
		},
		{
			name: "legacy LUKS device path is replaced by the multipath device", luks: true,
			devicePath: testLegacyLUKSDev,
			setupMocks: func(ctx context.Context, mocks *testMocks, pi *models.VolumePublishInfo, di *models.ScsiDeviceInfo) {
				mocks.Devices.EXPECT().GetLUKSDeviceForMultipathDevice(testMpathDevice).
					Return("", errors.NotFoundError("no LUKS holder")).Times(1)
				expectFCPDeviceRemoval(ctx, mocks, pi, di)
				expectFCPFlushAndDelete(ctx, mocks, nil, nil)
			},
			assertErr:      assert.NoError,
			wantDevicePath: testMpathDevice,
		},
		{
			name: "mapper lookup failure stops before device removal", luks: true, devicePath: testMpathDevice,
			setupMocks: func(_ context.Context, mocks *testMocks, _ *models.VolumePublishInfo, _ *models.ScsiDeviceInfo) {
				mocks.Devices.EXPECT().GetLUKSDeviceForMultipathDevice(testMpathDevice).Return("", lookupErr).Times(1)
			},
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.ErrorIs(t, err, lookupErr, "a mapper lookup failure must be returned")
			},
			wantDevicePath: testMpathDevice,
		},
		{
			name: "close failure stops before device removal", luks: true, devicePath: testMpathDevice,
			setupMocks: func(ctx context.Context, mocks *testMocks, _ *models.VolumePublishInfo, _ *models.ScsiDeviceInfo) {
				mocks.Devices.EXPECT().GetLUKSDeviceForMultipathDevice(testMpathDevice).Return(testLUKSMapper, nil).Times(1)
				mocks.Devices.EXPECT().EnsureLUKSDeviceClosedWithMaxWaitLimit(ctx, testLUKSMapper).
					Return(closeErr).Times(1)
			},
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.ErrorIs(t, err, closeErr, "a LUKS close failure must be returned")
			},
			wantDevicePath: testMpathDevice,
		},
		{
			name: "final multipath removal failure is returned", devicePath: testMpathDevice,
			setupMocks: func(ctx context.Context, mocks *testMocks, pi *models.VolumePublishInfo, di *models.ScsiDeviceInfo) {
				expectFCPDeviceRemoval(ctx, mocks, pi, di)
				expectFCPFlushAndDelete(ctx, mocks, flushErr, nil)
			},
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.ErrorIs(t, err, flushErr, "a final multipath removal failure must be returned")
			},
			wantDevicePath: testMpathDevice,
		},
		{
			name: "tracking file removal failure is returned", devicePath: testMpathDevice,
			setupMocks: func(ctx context.Context, mocks *testMocks, pi *models.VolumePublishInfo, di *models.ScsiDeviceInfo) {
				expectFCPDeviceRemoval(ctx, mocks, pi, di)
				expectFCPFlushAndDelete(ctx, mocks, nil, deleteErr)
			},
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.ErrorIs(t, err, deleteErr, "a tracking file removal failure must be returned")
			},
			wantDevicePath: testMpathDevice,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			core, mocks := newTestCore(t)
			fcpMock := withMockedFcpUtils(t)
			publishInfo := samplePublishInfo(FCP)
			publishInfo.DevicePath = tt.devicePath
			if tt.luks {
				publishInfo.LUKSEncryption = "true"
			}
			hostSessionMap := []map[string]int{{testFCPHost: 1}}
			deviceInfo := &models.ScsiDeviceInfo{MultipathDevice: testMpathDevice}

			fcpMock.EXPECT().GetFCPHostSessionMapForTarget(ctx, publishInfo.FCTargetWWNN).Return(hostSessionMap).Times(1)
			fcpMock.EXPECT().GetSysfsBlockDirsForLUN(0, hostSessionMap).Return([]string{"/sys/block/sdc"}).Times(1)
			fcpMock.EXPECT().GetDevicesForLUN([]string{"/sys/block/sdc"}).Return([]string{"sdc"}, nil).Times(1)
			mocks.FCP.EXPECT().GetDeviceInfoForLUN(ctx, hostSessionMap, 0, publishInfo.FCTargetWWNN, false).
				Return(deviceInfo, nil).Times(1)
			tt.setupMocks(ctx, mocks, publishInfo, deviceInfo)

			err := core.detachFCPVolume(ctx, "test-volume", publishInfo, false)

			tt.assertErr(t, err, "the FCP LUKS teardown must fail only on the documented errors")
			assert.Equal(t, tt.wantDevicePath, publishInfo.DevicePath,
				"the publish info must name the multipath device the detach removed")
		})
	}
}

// expectFCPDeviceRemoval sets the PrepareDeviceForRemoval and temporary-mount expectations of an
// FCP detach that found the LUN's devices.
func expectFCPDeviceRemoval(
	ctx context.Context, mocks *testMocks, pi *models.VolumePublishInfo, di *models.ScsiDeviceInfo,
) {
	mocks.FCP.EXPECT().PrepareDeviceForRemoval(ctx, di, pi, nil, false, false).Return(testMpathDevice, nil).Times(1)
	mocks.Mount.EXPECT().UmountAndRemoveTemporaryMountPoint(ctx, pi.GlobalMount).Return(nil).Times(1)
}

// expectFCPFlushAndDelete sets the final multipath removal and, when it succeeds, the tracking
// file removal expectations of an FCP detach.
func expectFCPFlushAndDelete(ctx context.Context, mocks *testMocks, flushErr, deleteErr error) {
	mocks.Devices.EXPECT().RemoveMultipathDeviceMappingWithRetries(ctx, testMpathDevice,
		uint64(removeMultipathDeviceMappingRetries), removeMultipathDeviceMappingRetryDelay).Return(flushErr).Times(1)
	if flushErr == nil {
		mocks.NodeHelper.EXPECT().DeleteTrackingInfo(ctx, "test-volume").Return(deleteErr).Times(1)
	}
}

// TestDetachISCSIVolumeRetry_RetryUsesDeviceFoundByFirstAttempt pins that when the first detach
// attempt resolved the LUN's multipath device by serial and then failed, the retry, which can no
// longer resolve the serial because the map is half torn down, removes the device the first
// attempt found instead of the stale device path in the tracking file.
func TestDetachISCSIVolumeRetry_RetryUsesDeviceFoundByFirstAttempt(t *testing.T) {
	const lunSerial = "yocwC+Ws3R1K"
	ctx := context.Background()
	core, mocks := newTestCore(t)
	iscsiMock := withMockedIscsiUtils(t)
	ti := sampleTrackingInfo(ISCSI)
	ti.IscsiLunSerial = lunSerial
	ti.DevicePath = "/dev/sdz"
	serialHex := hex.EncodeToString([]byte(lunSerial))
	hostSessionMap := map[int]int{6: 3}

	gomock.InOrder(
		mocks.Devices.EXPECT().GetMultipathDeviceBySerial(ctx, serialHex).Return("dm-5", nil).Times(1),
		iscsiMock.EXPECT().GetISCSIHostSessionMapForTarget(ctx, ti.IscsiTargetIQN).Return(hostSessionMap).Times(1),
		mocks.ISCSI.EXPECT().GetDeviceInfoForLUN(ctx, hostSessionMap, 0, ti.IscsiTargetIQN, false).
			Return(nil, errors.New("sysfs scan timed out")).Times(1),
		mocks.Devices.EXPECT().GetMultipathDeviceBySerial(ctx, serialHex).
			Return("", errors.NotFoundError("no multipath device for serial")).Times(1),
		iscsiMock.EXPECT().GetISCSIHostSessionMapForTarget(ctx, ti.IscsiTargetIQN).Return(map[int]int{}).Times(1),
		mocks.Devices.EXPECT().GetMultipathDeviceUUID("/dev/dm-5").Return("mpath-3600a0980"+serialHex, nil).Times(1),
		mocks.Devices.EXPECT().RemoveMultipathDeviceMappingWithRetries(ctx, "/dev/dm-5",
			uint64(removeMultipathDeviceMappingRetries), removeMultipathDeviceMappingRetryDelay).Return(nil).Times(1),
		mocks.NodeHelper.EXPECT().DeleteTrackingInfo(ctx, "test-volume").Return(nil).Times(1),
	)

	err := core.detachISCSIVolumeRetry(ctx, "test-volume", ti, false, distlock.NewNoopLock())

	require.NoError(t, err, "the retry must finish the unstage the first attempt started")
	assert.Equal(t, "/dev/dm-5", ti.DevicePath, "the retry must keep the device the first attempt resolved")
}

// TestDetachISCSIVolumeRetry_PermanentErrorIsReturnedWithoutRetry pins that an iSCSI detach attempt
// failing with a permanent error stops the retries at once and returns that error.
func TestDetachISCSIVolumeRetry_PermanentErrorIsReturnedWithoutRetry(t *testing.T) {
	ctx := context.Background()
	core, mocks := newTestCore(t)
	iscsiMock := withMockedIscsiUtils(t)
	ti := solidfireTrackingInfo()
	deleteErr := errors.New("tracking file is read-only")

	iscsiMock.EXPECT().GetISCSIHostSessionMapForTarget(ctx, ti.IscsiTargetIQN).Return(map[int]int{}).Times(1)
	mocks.Devices.EXPECT().RemoveMultipathDeviceMappingWithRetries(ctx, ti.DevicePath,
		uint64(removeMultipathDeviceMappingRetries), removeMultipathDeviceMappingRetryDelay).Return(nil).Times(1)
	mocks.NodeHelper.EXPECT().DeleteTrackingInfo(ctx, "test-volume").Return(backoff.Permanent(deleteErr)).Times(1)

	err := core.detachISCSIVolumeRetry(ctx, "test-volume", ti, false, distlock.NewNoopLock())

	assert.ErrorIs(t, err, deleteErr, "the permanent error must be returned after one attempt")
}

// TestDetachISCSIVolume_NoSessionsCleanupIsBestEffort pins that with no iSCSI sessions left (an
// earlier attempt logged out), LUKS lookup failures, a LUKS close that cannot take the lock, and a
// multipath removal failure do not block the tracking file removal.
func TestDetachISCSIVolume_NoSessionsCleanupIsBestEffort(t *testing.T) {
	tests := []struct {
		name       string
		luks       bool
		locker     distlock.Locker
		setupMocks func(ctx context.Context, mocks *testMocks, ti *models.VolumeTrackingInfo)
	}{
		{
			name: "LUKS mapper not found", luks: true, locker: distlock.NewNoopLock(),
			setupMocks: func(ctx context.Context, mocks *testMocks, ti *models.VolumeTrackingInfo) {
				mocks.Devices.EXPECT().GetLUKSDeviceForMultipathDevice(ti.DevicePath).
					Return("", errors.NotFoundError("no LUKS holder")).Times(1)
				mocks.Devices.EXPECT().EnsureLUKSDeviceClosedWithMaxWaitLimit(ctx, "").Return(nil).Times(1)
				expectISCSIMultipathRemoval(ctx, mocks, ti.DevicePath, nil)
			},
		},
		{
			name: "LUKS mapper lookup failure", luks: true, locker: distlock.NewNoopLock(),
			setupMocks: func(ctx context.Context, mocks *testMocks, ti *models.VolumeTrackingInfo) {
				mocks.Devices.EXPECT().GetLUKSDeviceForMultipathDevice(ti.DevicePath).
					Return("", errors.New("dmsetup failed")).Times(1)
				mocks.Devices.EXPECT().EnsureLUKSDeviceClosedWithMaxWaitLimit(ctx, "").Return(nil).Times(1)
				expectISCSIMultipathRemoval(ctx, mocks, ti.DevicePath, nil)
			},
		},
		{
			name: "LUKS close lock conflict", luks: true,
			locker: lockerFunc(func(context.Context, func(context.Context) error) error {
				return distlock.ErrLockAcquireConflict
			}),
			setupMocks: func(ctx context.Context, mocks *testMocks, ti *models.VolumeTrackingInfo) {
				mocks.Devices.EXPECT().GetLUKSDeviceForMultipathDevice(ti.DevicePath).Return(testLUKSMapper, nil).Times(1)
				expectISCSIMultipathRemoval(ctx, mocks, ti.DevicePath, nil)
			},
		},
		{
			name: "multipath removal failure", locker: distlock.NewNoopLock(),
			setupMocks: func(ctx context.Context, mocks *testMocks, ti *models.VolumeTrackingInfo) {
				expectISCSIMultipathRemoval(ctx, mocks, ti.DevicePath, errors.New("map in use"))
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			core, mocks := newTestCore(t)
			iscsiMock := withMockedIscsiUtils(t)
			ti := solidfireTrackingInfo()
			ti.DevicePath = testMpathDevice
			if tt.luks {
				ti.LUKSEncryption = "true"
			}

			iscsiMock.EXPECT().GetISCSIHostSessionMapForTarget(ctx, ti.IscsiTargetIQN).Return(map[int]int{}).Times(1)
			tt.setupMocks(ctx, mocks, ti)
			mocks.NodeHelper.EXPECT().DeleteTrackingInfo(ctx, "test-volume").Return(nil).Times(1)

			err := core.detachISCSIVolume(ctx, "test-volume", ti, false, tt.locker)

			assert.NoError(t, err, "best-effort cleanup failures must not fail the cleanup-only detach")
		})
	}
}

// expectISCSIMultipathRemoval sets the RemoveMultipathDeviceMappingWithRetries expectation for an
// iSCSI detach.
func expectISCSIMultipathRemoval(ctx context.Context, mocks *testMocks, devicePath string, err error) {
	mocks.Devices.EXPECT().RemoveMultipathDeviceMappingWithRetries(ctx, devicePath,
		uint64(removeMultipathDeviceMappingRetries), removeMultipathDeviceMappingRetryDelay).Return(err).Times(1)
}

// TestDetachISCSIVolume_DeviceFoundTeardown pins the iSCSI detach that still finds the LUN: an
// exceeded session lock wait (before the LUN is dropped from self-healing, or before the portals
// are) returns MaxWaitExceeded and leaves the rest for the retry; a mapper lookup failure stops
// before the device is removed; a legacy LUKS path is replaced by the multipath device; a failed
// same-LUN retry of PrepareDeviceForRemoval, given every other tracked volume, is returned; logout
// failures are only logged; and temporary mount, final multipath removal, and LUKS close failures
// behave as documented.
func TestDetachISCSIVolume_DeviceFoundTeardown(t *testing.T) {
	lookupErr := errors.New("dmsetup failed")
	prepErr := errors.ISCSISameLunNumberError("LUN 0 is shared with another target")
	umountErr := errors.New("device busy")
	flushErr := errors.New("multipath -f failed")
	otherVolume := samplePublishInfo(ISCSI)
	otherVolume.IscsiTargetIQN = "iqn.1992-08.com.netapp:sn.other:vs.other"

	tests := []struct {
		name           string
		luks           bool
		devicePath     string
		locker         distlock.Locker
		setupMocks     func(ctx context.Context, mocks *testMocks, ti *models.VolumeTrackingInfo, di *models.ScsiDeviceInfo)
		assertErr      assert.ErrorAssertionFunc
		wantDevicePath string
	}{
		{
			name: "session lock wait exceeded before the LUN leaves self-healing", devicePath: testMpathDevice,
			setupMocks: func(_ context.Context, _ *testMocks, _ *models.VolumeTrackingInfo, _ *models.ScsiDeviceInfo) {
				sharedLocksNodeLockTimeout = -time.Nanosecond
			},
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.True(t, errors.IsMaxWaitExceededError(err), "the lock wait must be a MaxWaitExceeded error")
			},
			wantDevicePath: testMpathDevice,
		},
		{
			name: "mapper lookup failure stops before device removal", luks: true, devicePath: testMpathDevice,
			setupMocks: func(ctx context.Context, mocks *testMocks, ti *models.VolumeTrackingInfo, _ *models.ScsiDeviceInfo) {
				mocks.ISCSI.EXPECT().RemoveLUNFromSessions(ctx, &ti.VolumePublishInfo, publishedISCSISessions).Times(1)
				mocks.Devices.EXPECT().GetLUKSDeviceForMultipathDevice(testMpathDevice).Return("", lookupErr).Times(1)
			},
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.ErrorIs(t, err, lookupErr, "a mapper lookup failure must be returned")
			},
			wantDevicePath: testMpathDevice,
		},
		{
			name: "legacy LUKS path is replaced by the multipath device", luks: true, devicePath: testLegacyLUKSDev,
			setupMocks: func(ctx context.Context, mocks *testMocks, ti *models.VolumeTrackingInfo, di *models.ScsiDeviceInfo) {
				mocks.ISCSI.EXPECT().RemoveLUNFromSessions(ctx, &ti.VolumePublishInfo, publishedISCSISessions).Times(1)
				mocks.Devices.EXPECT().GetLUKSDeviceForMultipathDevice(testLegacyLUKSDev).
					Return("", errors.NotFoundError("no LUKS holder")).Times(1)
				expectISCSIPrepareAndGhostCheck(ctx, mocks, ti, di)
				expectISCSILogout(ctx, mocks, ti, nil)
				mocks.Mount.EXPECT().UmountAndRemoveTemporaryMountPoint(ctx, ti.GlobalMount).Return(nil).Times(1)
				expectISCSIMultipathRemoval(ctx, mocks, testMpathDevice, nil)
				mocks.NodeHelper.EXPECT().DeleteTrackingInfo(ctx, "test-volume").Return(nil).Times(1)
			},
			assertErr:      assert.NoError,
			wantDevicePath: testMpathDevice,
		},
		{
			name: "failed same-LUN retry is returned", devicePath: testMpathDevice,
			setupMocks: func(ctx context.Context, mocks *testMocks, ti *models.VolumeTrackingInfo, di *models.ScsiDeviceInfo) {
				seedTrackingFiles(t, "pvc-other-volume.json")
				mocks.ISCSI.EXPECT().RemoveLUNFromSessions(ctx, &ti.VolumePublishInfo, publishedISCSISessions).Times(1)
				mocks.NodeHelper.EXPECT().ReadTrackingInfo(ctx, "pvc-other-volume").
					Return(&models.VolumeTrackingInfo{VolumePublishInfo: *otherVolume}, nil).Times(1)
				gomock.InOrder(
					mocks.ISCSI.EXPECT().PrepareDeviceForRemoval(ctx, di, &ti.VolumePublishInfo, nil, false, false).
						Return("", prepErr).Times(1),
					mocks.ISCSI.EXPECT().PrepareDeviceForRemoval(ctx, di, &ti.VolumePublishInfo,
						[]models.VolumePublishInfo{*otherVolume}, false, false).Return("", prepErr).Times(1),
				)
			},
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.True(t, errors.IsISCSISameLunNumberError(err), "the retry's error must be returned")
			},
			wantDevicePath: testMpathDevice,
		},
		{
			name: "session lock wait exceeded before the portals leave self-healing", devicePath: testMpathDevice,
			setupMocks: func(ctx context.Context, mocks *testMocks, ti *models.VolumeTrackingInfo, di *models.ScsiDeviceInfo) {
				mocks.ISCSI.EXPECT().RemoveLUNFromSessions(ctx, &ti.VolumePublishInfo, publishedISCSISessions).Times(1)
				mocks.ISCSI.EXPECT().PrepareDeviceForRemoval(ctx, di, &ti.VolumePublishInfo, nil, false, false).
					Return(testMpathDevice, nil).Times(1)
				mocks.Devices.EXPECT().RemoveGhostMultipathDevice(ctx, testMpathDevice, ti.IscsiLunSerial).
					DoAndReturn(func(context.Context, string, string) error {
						sharedLocksNodeLockTimeout = -time.Nanosecond
						return nil
					}).Times(1)
			},
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.True(t, errors.IsMaxWaitExceededError(err), "the lock wait must be a MaxWaitExceeded error")
			},
			wantDevicePath: testMpathDevice,
		},
		{
			name: "logout failures are only logged", devicePath: testMpathDevice,
			setupMocks: func(ctx context.Context, mocks *testMocks, ti *models.VolumeTrackingInfo, di *models.ScsiDeviceInfo) {
				mocks.ISCSI.EXPECT().RemoveLUNFromSessions(ctx, &ti.VolumePublishInfo, publishedISCSISessions).Times(1)
				expectISCSIPrepareAndGhostCheck(ctx, mocks, ti, di)
				expectISCSILogout(ctx, mocks, ti, errors.New("iscsiadm logout failed"))
				mocks.Mount.EXPECT().UmountAndRemoveTemporaryMountPoint(ctx, ti.GlobalMount).Return(nil).Times(1)
				expectISCSIMultipathRemoval(ctx, mocks, testMpathDevice, nil)
				mocks.NodeHelper.EXPECT().DeleteTrackingInfo(ctx, "test-volume").Return(nil).Times(1)
			},
			assertErr:      assert.NoError,
			wantDevicePath: testMpathDevice,
		},
		{
			name: "temporary mount removal failure is returned", devicePath: testMpathDevice,
			setupMocks: func(ctx context.Context, mocks *testMocks, ti *models.VolumeTrackingInfo, di *models.ScsiDeviceInfo) {
				mocks.ISCSI.EXPECT().RemoveLUNFromSessions(ctx, &ti.VolumePublishInfo, publishedISCSISessions).Times(1)
				expectISCSIPrepareAndGhostCheck(ctx, mocks, ti, di)
				expectISCSILogout(ctx, mocks, ti, nil)
				mocks.Mount.EXPECT().UmountAndRemoveTemporaryMountPoint(ctx, ti.GlobalMount).Return(umountErr).Times(1)
			},
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.ErrorIs(t, err, umountErr, "a temporary mount removal failure must be returned")
			},
			wantDevicePath: testMpathDevice,
		},
		{
			name: "LUKS mapper left open after logout is closed best effort", luks: true, devicePath: testMpathDevice,
			setupMocks: func(ctx context.Context, mocks *testMocks, ti *models.VolumeTrackingInfo, di *models.ScsiDeviceInfo) {
				mocks.ISCSI.EXPECT().RemoveLUNFromSessions(ctx, &ti.VolumePublishInfo, publishedISCSISessions).Times(1)
				mocks.Devices.EXPECT().GetLUKSDeviceForMultipathDevice(testMpathDevice).Return(testLUKSMapper, nil).Times(1)
				mocks.Devices.EXPECT().EnsureLUKSDeviceClosedWithMaxWaitLimit(ctx, testLUKSMapper).
					Return(errors.MaxWaitExceededError("close is taking too long")).Times(1)
				expectISCSIPrepareAndGhostCheck(ctx, mocks, ti, di)
				expectISCSILogout(ctx, mocks, ti, nil)
				mocks.Mount.EXPECT().UmountAndRemoveTemporaryMountPoint(ctx, ti.GlobalMount).Return(nil).Times(1)
				mocks.Devices.EXPECT().EnsureLUKSDeviceClosed(ctx, testLUKSMapper).
					Return(errors.New("device busy")).Times(1)
				expectISCSIMultipathRemoval(ctx, mocks, testMpathDevice, nil)
				mocks.NodeHelper.EXPECT().DeleteTrackingInfo(ctx, "test-volume").Return(nil).Times(1)
			},
			assertErr:      assert.NoError,
			wantDevicePath: testMpathDevice,
		},
		{
			name: "final multipath removal failure is returned", devicePath: testMpathDevice,
			setupMocks: func(ctx context.Context, mocks *testMocks, ti *models.VolumeTrackingInfo, di *models.ScsiDeviceInfo) {
				mocks.ISCSI.EXPECT().RemoveLUNFromSessions(ctx, &ti.VolumePublishInfo, publishedISCSISessions).Times(1)
				expectISCSIPrepareAndGhostCheck(ctx, mocks, ti, di)
				expectISCSILogout(ctx, mocks, ti, nil)
				mocks.Mount.EXPECT().UmountAndRemoveTemporaryMountPoint(ctx, ti.GlobalMount).Return(nil).Times(1)
				expectISCSIMultipathRemoval(ctx, mocks, testMpathDevice, flushErr)
			},
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.ErrorIs(t, err, flushErr, "a final multipath removal failure must be returned")
			},
			wantDevicePath: testMpathDevice,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resetISCSISessionGlobals(t)
			previousTimeout := sharedLocksNodeLockTimeout
			t.Cleanup(func() { sharedLocksNodeLockTimeout = previousTimeout })
			ctx := context.Background()
			core, mocks := newTestCore(t)
			iscsiMock := withMockedIscsiUtils(t)
			ti := solidfireTrackingInfo()
			ti.DevicePath = tt.devicePath
			if tt.luks {
				ti.LUKSEncryption = "true"
			}
			locker := tt.locker
			if locker == nil {
				locker = distlock.NewNoopLock()
			}
			hostSessionMap := map[int]int{6: 3}
			deviceInfo := &models.ScsiDeviceInfo{MultipathDevice: testMpathDevice}

			iscsiMock.EXPECT().GetISCSIHostSessionMapForTarget(ctx, ti.IscsiTargetIQN).Return(hostSessionMap).Times(1)
			mocks.ISCSI.EXPECT().GetDeviceInfoForLUN(ctx, hostSessionMap, 0, ti.IscsiTargetIQN, false).
				Return(deviceInfo, nil).Times(1)
			tt.setupMocks(ctx, mocks, ti, deviceInfo)

			err := core.detachISCSIVolume(ctx, "test-volume", ti, false, locker)

			tt.assertErr(t, err, "the iSCSI teardown must fail only on the documented errors")
			assert.Equal(t, tt.wantDevicePath, ti.DevicePath,
				"the tracking info must name the multipath device the detach acted on")
			assertSharedLockReleased(t, iSCSISelfHealingSessionLock)
		})
	}
}

// expectISCSIPrepareAndGhostCheck sets the PrepareDeviceForRemoval and ghost-device expectations of
// an iSCSI detach that found the LUN's devices.
func expectISCSIPrepareAndGhostCheck(
	ctx context.Context, mocks *testMocks, ti *models.VolumeTrackingInfo, di *models.ScsiDeviceInfo,
) {
	mocks.ISCSI.EXPECT().PrepareDeviceForRemoval(ctx, di, &ti.VolumePublishInfo, nil, false, false).
		Return(testMpathDevice, nil).Times(1)
	mocks.Devices.EXPECT().RemoveGhostMultipathDevice(ctx, testMpathDevice, ti.IscsiLunSerial).Return(nil).Times(1)
}

// expectISCSILogout sets the portal removal and the logout of the target portal and of every
// portal of a non-shared iSCSI target, each returning logoutErr.
func expectISCSILogout(ctx context.Context, mocks *testMocks, ti *models.VolumeTrackingInfo, logoutErr error) {
	mocks.ISCSI.EXPECT().RemovePortalsFromSession(ctx, &ti.VolumePublishInfo, publishedISCSISessions).Times(1)
	mocks.ISCSI.EXPECT().Logout(ctx, ti.IscsiTargetIQN, ti.IscsiTargetPortal).Return(logoutErr).
		Times(1 + len(ti.IscsiPortals))
}
