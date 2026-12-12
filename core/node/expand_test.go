// Copyright 2026 NetApp, Inc. All Rights Reserved.

package node

import (
	"context"
	"fmt"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	mockNodeHelpers "github.com/netapp/trident/mocks/mock_frontend/mock_csi/mock_node_helpers"
	"github.com/netapp/trident/pkg/locks/distlock"
	"github.com/netapp/trident/utils/errors"
	"github.com/netapp/trident/utils/filesystem"
	"github.com/netapp/trident/utils/models"
)

func TestExpand_EmptyVolume(t *testing.T) {
	core, _ := newTestCore(t)

	err := core.Expand(context.Background(), "", ExpandRequest{MountPath: "/mnt/path", RequiredBytes: 1024})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "volume is empty")
}

func TestExpand_EmptyMountPath(t *testing.T) {
	core, _ := newTestCore(t)

	err := core.Expand(context.Background(), "test-vol", ExpandRequest{MountPath: "", RequiredBytes: 1024, Secrets: nil})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "volume path is empty")
}

func TestExpand_NotReady_ReturnsErrorImmediately(t *testing.T) {
	core, _ := newUnbootstrappedTestCore(t)

	err := core.Expand(context.Background(), "test-vol", ExpandRequest{MountPath: "/mnt/path", RequiredBytes: 1024, Secrets: nil})
	require.Error(t, err)
	assert.True(t, errors.IsNotReadyError(err))
}

func TestExpand_ReadTrackingInfoNotFound(t *testing.T) {
	core, mocks := newTestCore(t)
	mocks.NodeHelper.EXPECT().ReadTrackingInfo(gomock.Any(), "test-vol").Return(nil, errors.NotFoundError("nope"))

	err := core.Expand(context.Background(), "test-vol", ExpandRequest{MountPath: "/mnt/path", RequiredBytes: 1024, Secrets: nil})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unable to find tracking file for volume: test-vol")
	assert.True(t, errors.IsNotFoundError(err))
}

func TestExpand_ReadTrackingInfoOtherErrorPropagates(t *testing.T) {
	core, mocks := newTestCore(t)
	mocks.NodeHelper.EXPECT().ReadTrackingInfo(gomock.Any(), "test-vol").Return(nil, errors.New("disk error"))

	err := core.Expand(context.Background(), "test-vol", ExpandRequest{MountPath: "/mnt/path", RequiredBytes: 1024, Secrets: nil})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "disk error")
}

func TestExpand_MountPathMismatchStillProceeds(t *testing.T) {
	core, mocks := newTestCore(t)
	trackingInfo := sampleTrackingInfo(NFS)
	mocks.NodeHelper.EXPECT().ReadTrackingInfo(gomock.Any(), "test-vol").Return(trackingInfo, nil)

	// The tracking info's staged path is "/var/lib/trident/staging/test-volume" (per samplePublishInfo),
	// so passing a different mountPath must merely log a warning, not fail the call.
	err := core.Expand(context.Background(), "test-vol", ExpandRequest{MountPath: "/some/other/path", RequiredBytes: 1024, Secrets: nil})
	assert.NoError(t, err)
}

func TestExpand_ProtocolNFS_NoOp(t *testing.T) {
	core, mocks := newTestCore(t)
	trackingInfo := sampleTrackingInfo(NFS)
	mocks.NodeHelper.EXPECT().ReadTrackingInfo(gomock.Any(), "test-vol").Return(trackingInfo, nil)

	err := core.Expand(context.Background(), "test-vol", ExpandRequest{MountPath: trackingInfo.GlobalMount, RequiredBytes: 1024, Secrets: nil})
	assert.NoError(t, err)
}

func TestExpand_ProtocolSMB_NoOp(t *testing.T) {
	core, mocks := newTestCore(t)
	trackingInfo := sampleTrackingInfo(SMB)
	mocks.NodeHelper.EXPECT().ReadTrackingInfo(gomock.Any(), "test-vol").Return(trackingInfo, nil)

	err := core.Expand(context.Background(), "test-vol", ExpandRequest{MountPath: trackingInfo.GlobalMount, RequiredBytes: 1024, Secrets: nil})
	assert.NoError(t, err)
}

func TestExpand_ProtocolISCSI_Delegates(t *testing.T) {
	core, mocks := newTestCore(t)
	trackingInfo := sampleTrackingInfo(ISCSI)
	trackingInfo.VolumePublishInfo.FilesystemType = filesystem.Raw
	trackingInfo.VolumePublishInfo.DevicePath = ""
	mocks.NodeHelper.EXPECT().ReadTrackingInfo(gomock.Any(), "test-vol").Return(trackingInfo, nil)
	mocks.ISCSI.EXPECT().ExpandVolume(gomock.Any(), gomock.Any(), int64(2048), gomock.Any()).Return(nil)

	err := core.Expand(context.Background(), "test-vol", ExpandRequest{MountPath: trackingInfo.GlobalMount, RequiredBytes: 2048, Secrets: nil})
	assert.NoError(t, err)
}

func TestExpand_ProtocolISCSI_UsesRequestMountPathForFilesystemBaseline(t *testing.T) {
	core, mocks := newTestCore(t)
	trackingInfo := sampleTrackingInfo(ISCSI)
	publishInfo := &trackingInfo.VolumePublishInfo
	publishInfo.FilesystemType = filesystem.Ext4
	publishInfo.DevicePath = "/dev/sdz"
	mountPath := "/var/lib/kubelet/pods/test-volume/mount"
	requiredBytes := int64(2048)

	mocks.NodeHelper.EXPECT().ReadTrackingInfo(gomock.Any(), "test-vol").Return(trackingInfo, nil)
	mocks.Mount.EXPECT().IsMounted(gomock.Any(), "", mountPath, "").Return(true, nil)
	mocks.Filesystem.EXPECT().GetFilesystemSize(gomock.Any(), mountPath).Return(int64(100), nil)
	gomock.InOrder(
		mocks.Devices.EXPECT().GetDiskSize(gomock.Any(), publishInfo.DevicePath).Return(int64(1000), nil),
		mocks.Devices.EXPECT().GetDiskSize(gomock.Any(), publishInfo.DevicePath).Return(int64(2000), nil),
	)
	mocks.ISCSI.EXPECT().ExpandVolume(gomock.Any(), publishInfo, requiredBytes, gomock.Any()).Return(nil)
	mocks.Filesystem.EXPECT().
		ExpandFilesystemOnNode(
			gomock.Any(), publishInfo, publishInfo.DevicePath, publishInfo.GlobalMount,
			filesystem.Ext4, publishInfo.MountOptions, requiredBytes,
		).
		Return(int64(200), nil)

	err := core.Expand(
		context.Background(), "test-vol", ExpandRequest{MountPath: mountPath, RequiredBytes: requiredBytes},
	)
	assert.NoError(t, err)
}

func TestExpand_ProtocolFCP_Delegates(t *testing.T) {
	core, mocks := newTestCore(t)
	trackingInfo := sampleTrackingInfo(FCP)
	trackingInfo.VolumePublishInfo.FilesystemType = filesystem.Raw
	trackingInfo.VolumePublishInfo.DevicePath = ""
	mocks.NodeHelper.EXPECT().ReadTrackingInfo(gomock.Any(), "test-vol").Return(trackingInfo, nil)
	mocks.FCP.EXPECT().IsAlreadyAttached(gomock.Any(), 0, trackingInfo.VolumePublishInfo.FCTargetWWNN).Return(true)
	mocks.FCP.EXPECT().RescanDevices(gomock.Any(), trackingInfo.VolumePublishInfo.FCTargetWWNN, int32(0), int64(2048)).Return(nil)

	err := core.Expand(context.Background(), "test-vol", ExpandRequest{MountPath: trackingInfo.GlobalMount, RequiredBytes: 2048, Secrets: nil})
	assert.NoError(t, err)
}

func TestExpand_ProtocolNVMe_Delegates(t *testing.T) {
	core, mocks := newTestCore(t)
	trackingInfo := sampleNVMeTrackingInfo()
	trackingInfo.VolumePublishInfo.FilesystemType = filesystem.Raw
	mocks.NodeHelper.EXPECT().ReadTrackingInfo(gomock.Any(), "test-vol").Return(trackingInfo, nil)
	mocks.NVMeDriver.EXPECT().Expand(gomock.Any(), "test-vol", gomock.Any(), gomock.Any()).Return(nil)

	err := core.Expand(context.Background(), "test-vol", ExpandRequest{MountPath: trackingInfo.GlobalMount, RequiredBytes: 2048, Secrets: nil})
	assert.NoError(t, err)
}

func TestExpand_UnknownProtocol_Error(t *testing.T) {
	core, mocks := newTestCore(t)
	trackingInfo := sampleTrackingInfo(NFS)
	trackingInfo.VolumePublishInfo.StorageProtocol = models.StorageProtocol("bogus")
	mocks.NodeHelper.EXPECT().ReadTrackingInfo(gomock.Any(), "test-vol").Return(trackingInfo, nil)

	err := core.Expand(context.Background(), "test-vol", ExpandRequest{MountPath: trackingInfo.GlobalMount, RequiredBytes: 1024, Secrets: nil})
	require.Error(t, err)
	assert.True(t, errors.IsPreconditionError(err))
}

func TestExpand_VolumeLockReleasedAfterCall(t *testing.T) {
	core, mocks := newTestCore(t)
	trackingInfo := sampleTrackingInfo(NFS)
	mocks.NodeHelper.EXPECT().ReadTrackingInfo(gomock.Any(), "test-vol").Return(trackingInfo, nil).Times(2)

	// If Expand failed to release the per-volume lock, the second call would deadlock.
	done := make(chan error, 1)
	require.NoError(t, core.Expand(context.Background(), "test-vol", ExpandRequest{MountPath: trackingInfo.GlobalMount, RequiredBytes: 1024, Secrets: nil}))
	go func() {
		done <- core.Expand(context.Background(), "test-vol", ExpandRequest{MountPath: trackingInfo.GlobalMount, RequiredBytes: 1024, Secrets: nil})
	}()

	select {
	case err := <-done:
		assert.NoError(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("second Expand call deadlocked; volume lock was not released")
	}
}

func TestExpandISCSIVolume_CapturePreExpandBaselineErrorPropagates(t *testing.T) {
	core, _ := newTestCore(t)
	pi := samplePublishInfo(ISCSI)
	pi.FilesystemType = "unsupported-fs"

	err := core.expandISCSIVolume(context.Background(), "test-vol", pi, 1024, "", nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unsupported fileSystemType option")
}

func TestExpandISCSIVolume_ExpandVolumeErrorPropagates(t *testing.T) {
	core, mocks := newTestCore(t)
	pi := samplePublishInfo(ISCSI)
	pi.FilesystemType = filesystem.Raw
	pi.DevicePath = ""
	mocks.ISCSI.EXPECT().ExpandVolume(gomock.Any(), pi, int64(1024), gomock.Any()).Return(errors.New("expand failed"))

	err := core.expandISCSIVolume(context.Background(), "test-vol", pi, 1024, "", nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "expand failed")
}

func TestExpandISCSIVolume_Success(t *testing.T) {
	core, mocks := newTestCore(t)
	pi := samplePublishInfo(ISCSI)
	pi.FilesystemType = filesystem.Raw
	pi.DevicePath = ""
	mocks.ISCSI.EXPECT().ExpandVolume(gomock.Any(), pi, int64(1024), gomock.Any()).Return(nil)

	err := core.expandISCSIVolume(context.Background(), "test-vol", pi, 1024, "", nil)
	assert.NoError(t, err)
}

func TestExpandISCSIVolume_SelfHealingGate(t *testing.T) {
	pi := samplePublishInfo(ISCSI)
	pi.FilesystemType = filesystem.Raw
	pi.DevicePath = ""

	tests := map[string]struct {
		coreOpts    []Option
		mockReturn  error
		expectArg   bool
		assertError assert.ErrorAssertionFunc
	}{
		"self-healing disabled passes removeBrokenPaths=false": {
			coreOpts:    nil,
			mockReturn:  nil,
			expectArg:   false,
			assertError: assert.NoError,
		},
		"self-healing enabled passes removeBrokenPaths=true": {
			coreOpts:    []Option{WithISCSISelfHealingInterval(30 * time.Second)},
			mockReturn:  nil,
			expectArg:   true,
			assertError: assert.NoError,
		},
		"self-healing enabled expand error propagates": {
			coreOpts:    []Option{WithISCSISelfHealingInterval(30 * time.Second)},
			mockReturn:  errors.New("eviction failed"),
			expectArg:   true,
			assertError: assert.Error,
		},
		"PreconditionError from devices layer propagates as PreconditionError": {
			coreOpts:   []Option{WithISCSISelfHealingInterval(30 * time.Second)},
			mockReturn: errors.PreconditionError("no healthy paths"),
			expectArg:  true,
			assertError: func(t assert.TestingT, err error, msgAndArgs ...interface{}) bool {
				return assert.True(t, errors.IsPreconditionError(err), msgAndArgs...)
			},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			core, mocks := newTestCore(t, tc.coreOpts...)
			mocks.ISCSI.EXPECT().ExpandVolume(gomock.Any(), pi, int64(1024), tc.expectArg).Return(tc.mockReturn)

			err := core.expandISCSIVolume(context.Background(), "test-vol", pi, 1024, "", nil)
			tc.assertError(t, err)
		})
	}
}

func TestExpandFCPVolume_NotAttached(t *testing.T) {
	core, mocks := newTestCore(t)
	pi := samplePublishInfo(FCP)
	mocks.FCP.EXPECT().IsAlreadyAttached(gomock.Any(), int(pi.FCPLunNumber), pi.FCTargetWWNN).Return(false)

	err := core.expandFCPVolume(context.Background(), "test-vol", pi, 1024, "", nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not attached")
}

func TestExpandFCPVolume_RescanErrorPropagates(t *testing.T) {
	core, mocks := newTestCore(t)
	pi := samplePublishInfo(FCP)
	pi.FilesystemType = filesystem.Raw
	pi.DevicePath = ""
	mocks.FCP.EXPECT().IsAlreadyAttached(gomock.Any(), int(pi.FCPLunNumber), pi.FCTargetWWNN).Return(true)
	mocks.FCP.EXPECT().RescanDevices(gomock.Any(), pi.FCTargetWWNN, pi.FCPLunNumber, int64(1024)).Return(errors.New("rescan failed"))

	err := core.expandFCPVolume(context.Background(), "test-vol", pi, 1024, "", nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "rescan failed")
}

func TestExpandFCPVolume_Success(t *testing.T) {
	core, mocks := newTestCore(t)
	pi := samplePublishInfo(FCP)
	pi.FilesystemType = filesystem.Raw
	pi.DevicePath = ""
	mocks.FCP.EXPECT().IsAlreadyAttached(gomock.Any(), int(pi.FCPLunNumber), pi.FCTargetWWNN).Return(true)
	mocks.FCP.EXPECT().RescanDevices(gomock.Any(), pi.FCTargetWWNN, pi.FCPLunNumber, int64(1024)).Return(nil)

	err := core.expandFCPVolume(context.Background(), "test-vol", pi, 1024, "", nil)
	assert.NoError(t, err)
}

// sampleNVMeTrackingInfo returns a tracking file whose device stack is recorded, so the attach state resolves
// without discovery.
func sampleNVMeTrackingInfo() *models.VolumeTrackingInfo {
	trackingInfo := sampleTrackingInfo(NVMe)
	trackingInfo.BlockAttachInfo.Devices = models.BlockDeviceStack{
		{ID: trackingInfo.NVMeNamespaceUUID, Type: models.BlockDeviceDisk},
	}
	return trackingInfo
}

func sampleLUKSNVMeTrackingInfo() *models.VolumeTrackingInfo {
	trackingInfo := sampleNVMeTrackingInfo()
	trackingInfo.LUKSEncryption = "true"
	trackingInfo.BlockAttachInfo.Devices = append(trackingInfo.BlockAttachInfo.Devices,
		models.BlockDeviceInfo{ID: "CRYPT-LUKS2-x", Type: models.BlockDeviceCrypt, Base: trackingInfo.NVMeNamespaceUUID})
	return trackingInfo
}

func expandNVMe(
	core *Core, mocks *testMocks, trackingInfo *models.VolumeTrackingInfo, requiredBytes int64,
	secrets map[string]string,
) error {
	mocks.NodeHelper.EXPECT().ReadTrackingInfo(gomock.Any(), "test-vol").Return(trackingInfo, nil)
	return core.Expand(context.Background(), "test-vol", ExpandRequest{
		MountPath: trackingInfo.GlobalMount, RequiredBytes: requiredBytes, Secrets: secrets,
	})
}

func TestExpandNVMeVolume_UnsupportedFilesystemFailsBeforeDriver(t *testing.T) {
	core, mocks := newTestCore(t)
	trackingInfo := sampleNVMeTrackingInfo()
	trackingInfo.FilesystemType = "unsupported-fs"

	err := expandNVMe(core, mocks, trackingInfo, 1024, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unsupported fileSystemType option")
}

func TestExpandNVMeVolume_PassesRequestToDriver(t *testing.T) {
	core, mocks := newTestCore(t)
	trackingInfo := sampleNVMeTrackingInfo()
	trackingInfo.FilesystemType = "XFS"
	trackingInfo.MountOptions = "-o discard"
	secrets := map[string]string{"k": "v"}

	mocks.NVMeDriver.EXPECT().Expand(gomock.Any(), "test-vol", gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, _ string, state *models.VolumeAttachState, spec *models.VolumeExpandSpec) error {
			assert.Equal(t, filesystem.Xfs, state.Filesystem, "the verified filesystem type is used")
			assert.Equal(t, trackingInfo.GlobalMount, state.GlobalMount)
			assert.Equal(t, trackingInfo.NVMeNamespaceUUID, state.NVMeNamespaceUUID)
			assert.Equal(t, models.BlockDeviceStack{{ID: trackingInfo.NVMeNamespaceUUID, Type: models.BlockDeviceDisk}},
				state.Devices)
			assert.Equal(t, &models.VolumeExpandSpec{
				SizeBytes: 2048,
				Secrets:   secrets,
			}, spec)
			assert.Equal(t, "-o discard", state.MountOptions, "the temporary resize mount uses the publish mount options")
			return nil
		})

	err := expandNVMe(core, mocks, trackingInfo, 2048, secrets)
	assert.NoError(t, err)
}

func TestExpandNVMeVolume_DriverErrorReturnedUnwrapped(t *testing.T) {
	core, mocks := newTestCore(t)
	trackingInfo := sampleNVMeTrackingInfo()
	driverErr := errors.InternalError("failed to expand filesystem for volume test-vol: boom")
	mocks.NVMeDriver.EXPECT().Expand(gomock.Any(), "test-vol", gomock.Any(), gomock.Any()).Return(driverErr)

	err := expandNVMe(core, mocks, trackingInfo, 1024, nil)
	assert.Same(t, driverErr, err)
}

func TestExpandNVMeVolume_LeaseErrorsMapToCSIStatus(t *testing.T) {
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
			mocks.NVMeDriver.EXPECT().Expand(gomock.Any(), "test-vol", gomock.Any(), gomock.Any()).Return(tc.err)

			err := expandNVMe(core, mocks, sampleNVMeTrackingInfo(), 1024, nil)

			assert.True(t, tc.check(err))
		})
	}
}

// NVMe does not support RWX LUKS volumes, so a LUKS expand takes no distributed lease.
func TestExpandNVMeVolume_LUKSTakesNoLease(t *testing.T) {
	nodeHelper := mockNodeHelpers.NewMockNodeHelper(gomock.NewController(t))
	core, mocks := newTestCore(t, WithNodeHelper(nodeHelper))
	trackingInfo := sampleLUKSNVMeTrackingInfo()
	nodeHelper.EXPECT().ReadTrackingInfo(gomock.Any(), "test-vol").Return(trackingInfo, nil)
	mocks.NVMeDriver.EXPECT().Expand(gomock.Any(), "test-vol", gomock.Any(), gomock.Any()).Return(nil)

	err := core.Expand(context.Background(), "test-vol", ExpandRequest{
		MountPath: trackingInfo.GlobalMount, RequiredBytes: 1024, Secrets: map[string]string{"luks-passphrase": "secret"},
	})
	assert.NoError(t, err)
}

func TestCapturePreExpandSizeBaseline_UnsupportedFilesystem(t *testing.T) {
	core, _ := newTestCore(t)
	pi := samplePublishInfo(ISCSI)
	pi.FilesystemType = "zfs"

	_, _, err := core.capturePreExpandSizeBaseline(context.Background(), pi, pi.GlobalMount)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unsupported fileSystemType option: zfs")
}

func TestCapturePreExpandSizeBaseline_RawSkipsFilesystemSizeLookup(t *testing.T) {
	core, mocks := newTestCore(t)
	pi := samplePublishInfo(ISCSI)
	pi.FilesystemType = filesystem.Raw
	pi.DevicePath = "/dev/sdz"
	mocks.Devices.EXPECT().GetDiskSize(gomock.Any(), "/dev/sdz").Return(int64(4096), nil)
	// No Filesystem.GetFilesystemSize expectation: a call would fail the test.

	devSize, fsSize, err := core.capturePreExpandSizeBaseline(context.Background(), pi, pi.GlobalMount)
	require.NoError(t, err)
	assert.Equal(t, int64(4096), devSize)
	assert.Equal(t, int64(0), fsSize)
}

func TestCapturePreExpandSizeBaseline_NonRawUsesMountedFilesystemPath(t *testing.T) {
	core, mocks := newTestCore(t)
	pi := samplePublishInfo(ISCSI)
	pi.FilesystemType = filesystem.Ext4
	pi.DevicePath = ""
	mountedFilesystemPath := "/var/lib/kubelet/pods/test-volume/mount"
	mocks.Mount.EXPECT().IsMounted(gomock.Any(), "", mountedFilesystemPath, "").Return(true, nil)
	mocks.Filesystem.EXPECT().GetFilesystemSize(gomock.Any(), mountedFilesystemPath).Return(int64(1024), nil)

	devSize, fsSize, err := core.capturePreExpandSizeBaseline(context.Background(), pi, mountedFilesystemPath)
	require.NoError(t, err)
	assert.Equal(t, int64(0), devSize)
	assert.Equal(t, int64(1024), fsSize)
}

func TestCapturePreExpandSizeBaseline_NonRawUnmountedPathSkipsFilesystemSize(t *testing.T) {
	core, mocks := newTestCore(t)
	pi := samplePublishInfo(ISCSI)
	pi.FilesystemType = filesystem.Ext4
	pi.DevicePath = ""
	unmountedFilesystemPath := "/var/lib/kubelet/plugins/test-volume/globalmount"
	mocks.Mount.EXPECT().IsMounted(gomock.Any(), "", unmountedFilesystemPath, "").Return(false, nil)
	// No Filesystem.GetFilesystemSize expectation: statfs would measure the host filesystem.

	devSize, fsSize, err := core.capturePreExpandSizeBaseline(context.Background(), pi, unmountedFilesystemPath)
	require.NoError(t, err)
	assert.Equal(t, int64(0), devSize)
	assert.Equal(t, int64(0), fsSize)
}

func TestCapturePreExpandSizeBaseline_FilesystemSizeErrorPropagates(t *testing.T) {
	core, mocks := newTestCore(t)
	pi := samplePublishInfo(ISCSI)
	pi.FilesystemType = filesystem.Ext4
	pi.DevicePath = ""
	mocks.Mount.EXPECT().IsMounted(gomock.Any(), "", pi.GlobalMount, "").Return(true, nil)
	mocks.Filesystem.EXPECT().GetFilesystemSize(gomock.Any(), pi.GlobalMount).Return(int64(0), errors.New("stat failed"))

	_, _, err := core.capturePreExpandSizeBaseline(context.Background(), pi, pi.GlobalMount)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "stat failed")
}

func TestCapturePreExpandSizeBaseline_EmptyDevicePathSkipsDiskSize(t *testing.T) {
	core, mocks := newTestCore(t)
	pi := samplePublishInfo(ISCSI)
	pi.FilesystemType = filesystem.Ext4
	pi.DevicePath = ""
	mocks.Mount.EXPECT().IsMounted(gomock.Any(), "", pi.GlobalMount, "").Return(true, nil)
	mocks.Filesystem.EXPECT().GetFilesystemSize(gomock.Any(), pi.GlobalMount).Return(int64(1024), nil)
	// No Devices.GetDiskSize expectation: a call would fail the test.

	devSize, _, err := core.capturePreExpandSizeBaseline(context.Background(), pi, pi.GlobalMount)
	require.NoError(t, err)
	assert.Equal(t, int64(0), devSize)
}

func TestCapturePreExpandSizeBaseline_DiskSizeErrorSwallowed(t *testing.T) {
	core, mocks := newTestCore(t)
	pi := samplePublishInfo(ISCSI)
	pi.FilesystemType = filesystem.Raw
	pi.DevicePath = "/dev/sdz"
	mocks.Devices.EXPECT().GetDiskSize(gomock.Any(), "/dev/sdz").Return(int64(0), errors.New("io error"))

	devSize, _, err := core.capturePreExpandSizeBaseline(context.Background(), pi, "")
	require.NoError(t, err, "GetDiskSize errors must be swallowed (logged), not returned")
	assert.Equal(t, int64(0), devSize)
}

func TestExpandFilesystemAndLUKS_UnsupportedFilesystem(t *testing.T) {
	core, _ := newTestCore(t)
	pi := samplePublishInfo(ISCSI)
	pi.FilesystemType = "zfs"

	err := core.expandFilesystemAndLUKS(context.Background(), "test-vol", pi, 1024, nil, 0, 0)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unsupported fileSystemType option: zfs")
}

func TestExpandFilesystemAndLUKS_LUKSMissingPassphrase(t *testing.T) {
	core, _ := newTestCore(t)
	pi := samplePublishInfo(ISCSI)
	pi.FilesystemType = filesystem.Ext4
	pi.LUKSEncryption = "true"
	pi.DevicePath = "/dev/mapper/luks-abc"

	err := core.expandFilesystemAndLUKS(context.Background(), "test-vol", pi, 1024, nil, 0, 0)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no passphrase provided")
}

func TestExpandFilesystemAndLUKS_LUKSEmptyPassphrase(t *testing.T) {
	core, _ := newTestCore(t)
	pi := samplePublishInfo(ISCSI)
	pi.FilesystemType = filesystem.Ext4
	pi.LUKSEncryption = "true"
	pi.DevicePath = "/dev/mapper/luks-abc"
	secrets := map[string]string{"luks-passphrase": ""}

	err := core.expandFilesystemAndLUKS(context.Background(), "test-vol", pi, 1024, secrets, 0, 0)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "empty passphrase provided")
}

func TestExpandFilesystemAndLUKS_LUKSLegacyDevicePathSkipsMultipathResolution(t *testing.T) {
	core, mocks := newTestCore(t)
	pi := samplePublishInfo(ISCSI)
	pi.FilesystemType = filesystem.Ext4
	pi.LUKSEncryption = "true"
	pi.DevicePath = "/dev/mapper/luks-abc"
	secrets := map[string]string{"luks-passphrase": "secret"}
	// No Devices.GetLUKSDeviceForMultipathDevice expectation: a call would fail the test, since
	// IsLegacyDevicePath("/dev/mapper/luks-abc") is true.

	// Resize's cryptsetup invocation is: ctx, "cryptsetup", timeout, logOutput (4 fixed params),
	// then passphrase, "resize", devicePath (3 variadic args) - 7 matchers total. Only exercised
	// on linux; harmless if never called (darwin/windows).
	mocks.Command.EXPECT().
		ExecuteWithTimeoutAndInput(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		Return([]byte{}, errors.New("cryptsetup resize failed")).
		AnyTimes()

	err := core.expandFilesystemAndLUKS(context.Background(), "test-vol", pi, 1024, secrets, 0, 0)
	require.Error(t, err)
}

func TestExpandFilesystemAndLUKS_LUKSMultipathResolutionErrorPropagates(t *testing.T) {
	core, mocks := newTestCore(t)
	pi := samplePublishInfo(ISCSI)
	pi.FilesystemType = filesystem.Ext4
	pi.LUKSEncryption = "true"
	pi.DevicePath = "/dev/mapper/mpatha"
	secrets := map[string]string{"luks-passphrase": "secret"}
	mocks.Devices.EXPECT().GetLUKSDeviceForMultipathDevice("/dev/mapper/mpatha").Return("", errors.New("no mapping found"))

	err := core.expandFilesystemAndLUKS(context.Background(), "test-vol", pi, 1024, secrets, 0, 0)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no mapping found")
}

func TestExpandFilesystemAndLUKS_LUKSMultipathResolutionSuccess_ResizeFailurePropagates(t *testing.T) {
	core, mocks := newTestCore(t)
	pi := samplePublishInfo(ISCSI)
	pi.FilesystemType = filesystem.Ext4
	pi.LUKSEncryption = "true"
	pi.DevicePath = "/dev/mapper/mpatha"
	secrets := map[string]string{"luks-passphrase": "secret"}
	mocks.Devices.EXPECT().GetLUKSDeviceForMultipathDevice("/dev/mapper/mpatha").Return("/dev/mapper/luks-abc", nil)

	// Multipath resolution succeeds, but the subsequent luks.Device.Resize call fails, and that
	// failure should propagate. Only exercised on linux; harmless if never called (darwin/windows).
	mocks.Command.EXPECT().
		ExecuteWithTimeoutAndInput(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		Return([]byte{}, errors.New("cryptsetup resize failed")).
		AnyTimes()

	err := core.expandFilesystemAndLUKS(context.Background(), "test-vol", pi, 1024, secrets, 0, 0)
	require.Error(t, err)
}

func TestExpandFilesystemAndLUKS_LUKSLockForErrorPropagates(t *testing.T) {
	nodeHelper := mockNodeHelpers.NewMockNodeHelper(gomock.NewController(t))
	core, _ := newTestCore(t, WithNodeHelper(nodeHelper))
	pi := samplePublishInfo(ISCSI)
	pi.FilesystemType = filesystem.Ext4
	pi.LUKSEncryption = "true"
	pi.DevicePath = "/dev/mapper/luks-abc"
	secrets := map[string]string{"luks-passphrase": "secret"}
	nodeHelper.EXPECT().LockFor(gomock.Any(), "test-vol", pi).Return(nil, errors.New("no k8s client"))
	// No Command.ExecuteWithTimeoutAndInput expectation: cryptsetup must not run without the lock.

	err := core.expandFilesystemAndLUKS(context.Background(), "test-vol", pi, 1024, secrets, 0, 0)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to create distributed lock for volume test-vol")
}

func TestExpandFilesystemAndLUKS_LUKSLockConflictSkipsResize(t *testing.T) {
	nodeHelper := mockNodeHelpers.NewMockNodeHelper(gomock.NewController(t))
	core, _ := newTestCore(t, WithNodeHelper(nodeHelper))
	pi := samplePublishInfo(ISCSI)
	pi.FilesystemType = filesystem.Ext4
	pi.LUKSEncryption = "true"
	pi.DevicePath = "/dev/mapper/luks-abc"
	secrets := map[string]string{"luks-passphrase": "secret"}
	locker := lockerFunc(func(ctx context.Context, fn func(context.Context) error) error {
		return distlock.ErrLockAcquireConflict
	})
	nodeHelper.EXPECT().LockFor(gomock.Any(), "test-vol", pi).Return(locker, nil)
	// No Command.ExecuteWithTimeoutAndInput expectation: cryptsetup must not run without the lock.

	err := core.expandFilesystemAndLUKS(context.Background(), "test-vol", pi, 1024, secrets, 0, 0)
	require.Error(t, err)
	assert.True(t, errors.IsVolumeStateError(err), "lock conflict should surface as a VolumeStateError")
	assert.ErrorIs(t, err, distlock.ErrLockAcquireConflict)
}

func TestExpandFilesystemAndLUKS_LUKSResizeRunsInsideLock(t *testing.T) {
	nodeHelper := mockNodeHelpers.NewMockNodeHelper(gomock.NewController(t))
	core, mocks := newTestCore(t, WithNodeHelper(nodeHelper))
	pi := samplePublishInfo(ISCSI)
	pi.FilesystemType = filesystem.Ext4
	pi.LUKSEncryption = "true"
	pi.DevicePath = "/dev/mapper/luks-abc"
	secrets := map[string]string{"luks-passphrase": "secret"}

	lockHeld := false
	locker := lockerFunc(func(ctx context.Context, fn func(context.Context) error) error {
		lockHeld = true
		defer func() { lockHeld = false }()
		return fn(ctx)
	})
	nodeHelper.EXPECT().LockFor(gomock.Any(), "test-vol", pi).Return(locker, nil)

	// Only exercised on linux; harmless if never called (darwin/windows).
	resizeCalled := false
	mocks.Command.EXPECT().
		ExecuteWithTimeoutAndInput(gomock.Any(), "cryptsetup", gomock.Any(), gomock.Any(), "secret", "resize", gomock.Any()).
		DoAndReturn(func(context.Context, string, time.Duration, bool, string, ...string) ([]byte, error) {
			resizeCalled = true
			assert.True(t, lockHeld, "cryptsetup resize must run while holding the distributed lock")
			return []byte{}, errors.New("cryptsetup resize failed")
		}).
		AnyTimes()

	err := core.expandFilesystemAndLUKS(context.Background(), "test-vol", pi, 1024, secrets, 0, 0)
	require.Error(t, err)
	assert.True(t, errors.IsInternalError(err), "resize failures should still surface as an InternalError")
	assert.Contains(t, err.Error(), "could not resize LUKS mapping for volume test-vol")
	if runtime.GOOS == "linux" {
		assert.True(t, resizeCalled, "cryptsetup resize should have been invoked")
		assert.Contains(t, err.Error(), "cryptsetup resize failed", "underlying cryptsetup error must be preserved")
	}
}

func TestExpandFilesystemAndLUKS_RawFilesystemSkipsExpandFilesystemOnNode(t *testing.T) {
	core, mocks := newTestCore(t)
	pi := samplePublishInfo(ISCSI)
	pi.FilesystemType = filesystem.Raw
	pi.DevicePath = "/dev/sdz"
	mocks.Devices.EXPECT().GetDiskSize(gomock.Any(), "/dev/sdz").Return(int64(2048), nil)
	// No Filesystem.ExpandFilesystemOnNode expectation: a call would fail the test.

	err := core.expandFilesystemAndLUKS(context.Background(), "test-vol", pi, 1024, nil, 1024, 0)
	assert.NoError(t, err)
}

func TestExpandFilesystemAndLUKS_EmptyDevicePathSkipsPostExpandSizeCheck(t *testing.T) {
	core, mocks := newTestCore(t)
	pi := samplePublishInfo(ISCSI)
	pi.FilesystemType = filesystem.Ext4
	pi.DevicePath = ""
	// No Devices.GetDiskSize expectation: a call would fail the test.
	mocks.Filesystem.EXPECT().
		ExpandFilesystemOnNode(gomock.Any(), pi, "", pi.GlobalMount, filesystem.Ext4, pi.MountOptions, int64(2048)).
		Return(int64(4096), nil)

	err := core.expandFilesystemAndLUKS(context.Background(), "test-vol", pi, 2048, nil, 0, 1024)
	assert.NoError(t, err)
}

func TestExpandFilesystemAndLUKS_ExpandFilesystemOnNodeErrorPropagates(t *testing.T) {
	core, mocks := newTestCore(t)
	pi := samplePublishInfo(ISCSI)
	pi.FilesystemType = filesystem.Ext4
	pi.DevicePath = ""
	mocks.Filesystem.EXPECT().
		ExpandFilesystemOnNode(gomock.Any(), pi, "", pi.GlobalMount, filesystem.Ext4, pi.MountOptions, int64(2048)).
		Return(int64(0), errors.New("resize2fs failed"))

	err := core.expandFilesystemAndLUKS(context.Background(), "test-vol", pi, 2048, nil, 0, 1024)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "resize2fs failed")
}

func TestExpandFilesystemAndLUKS_FilesystemDidNotGrowError(t *testing.T) {
	core, mocks := newTestCore(t)
	pi := samplePublishInfo(ISCSI)
	pi.FilesystemType = filesystem.Ext4
	pi.DevicePath = "/dev/sdz"
	preExpandDeviceSizeBytes := int64(100)
	preExpandFilesystemSize := int64(500)
	mocks.Devices.EXPECT().GetDiskSize(gomock.Any(), "/dev/sdz").Return(int64(200), nil) // device grew (200 > 100)
	mocks.Filesystem.EXPECT().
		ExpandFilesystemOnNode(gomock.Any(), pi, pi.DevicePath, pi.GlobalMount, filesystem.Ext4, pi.MountOptions, int64(2048)).
		Return(int64(500), nil) // filesystem did NOT grow (500 <= 500)

	err := core.expandFilesystemAndLUKS(
		context.Background(), "test-vol", pi, 2048, nil, preExpandDeviceSizeBytes, preExpandFilesystemSize)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "filesystem size did not grow")
}

func TestExpandFilesystemAndLUKS_Success(t *testing.T) {
	core, mocks := newTestCore(t)
	pi := samplePublishInfo(ISCSI)
	pi.FilesystemType = filesystem.Ext4
	pi.DevicePath = "/dev/sdz"
	preExpandDeviceSizeBytes := int64(100)
	preExpandFilesystemSize := int64(500)
	mocks.Devices.EXPECT().GetDiskSize(gomock.Any(), "/dev/sdz").Return(int64(200), nil)
	mocks.Filesystem.EXPECT().
		ExpandFilesystemOnNode(gomock.Any(), pi, pi.DevicePath, pi.GlobalMount, filesystem.Ext4, pi.MountOptions, int64(2048)).
		Return(int64(900), nil) // filesystem grew (900 > 500)

	err := core.expandFilesystemAndLUKS(
		context.Background(), "test-vol", pi, 2048, nil, preExpandDeviceSizeBytes, preExpandFilesystemSize)
	assert.NoError(t, err)
}

func TestExpandFilesystemAndLUKS_PostExpandDiskSizeErrorSwallowed(t *testing.T) {
	core, mocks := newTestCore(t)
	pi := samplePublishInfo(ISCSI)
	pi.FilesystemType = filesystem.Ext4
	pi.DevicePath = "/dev/sdz"
	mocks.Devices.EXPECT().GetDiskSize(gomock.Any(), "/dev/sdz").Return(int64(0), errors.New("io error"))
	mocks.Filesystem.EXPECT().
		ExpandFilesystemOnNode(gomock.Any(), pi, pi.DevicePath, pi.GlobalMount, filesystem.Ext4, pi.MountOptions, int64(2048)).
		Return(int64(900), nil)

	// devicesGrew is computed from postExpandDeviceSizeBytes, which stays 0 when GetDiskSize
	// errors; devicesGrew ends up false, so the growth-verification error path never triggers.
	err := core.expandFilesystemAndLUKS(context.Background(), "test-vol", pi, 2048, nil, 100, 500)
	assert.NoError(t, err)
}

// TestExpandProtocolVolumes_LimiterRejectionStopsBeforeHostWork pins that every block expand
// returns the limiter's admission error unchanged and neither rescans nor resizes anything.
func TestExpandProtocolVolumes_LimiterRejectionStopsBeforeHostWork(t *testing.T) {
	admissionErr := errors.New("expand limiter rejected the request")
	tests := []struct {
		name     string
		protocol models.StorageProtocol
		expand   func(ctx context.Context, core *Core, publishInfo *models.VolumePublishInfo) error
	}{
		{
			name: "iSCSI", protocol: ISCSI,
			expand: func(ctx context.Context, core *Core, publishInfo *models.VolumePublishInfo) error {
				return core.expandISCSIVolume(ctx, "test-vol", publishInfo, 1024, "", nil)
			},
		},
		{
			name: "FCP", protocol: FCP,
			expand: func(ctx context.Context, core *Core, publishInfo *models.VolumePublishInfo) error {
				return core.expandFCPVolume(ctx, "test-vol", publishInfo, 1024, "", nil)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			core, _ := newTestCore(t)
			withRejectingLimiter(t, core, ctx, expandVolumeKey, admissionErr)

			err := tt.expand(ctx, core, samplePublishInfo(tt.protocol))

			assert.ErrorIs(t, err, admissionErr, "the limiter's admission error must be returned unchanged")
		})
	}
}

// TestExpandFCPVolume_BaselineErrorStopsBeforeRescan pins that an FCP expand whose pre-expand size
// baseline cannot be captured fails before rescanning the LUN.
func TestExpandFCPVolume_BaselineErrorStopsBeforeRescan(t *testing.T) {
	ctx := context.Background()
	core, mocks := newTestCore(t)
	pi := samplePublishInfo(FCP)
	pi.FilesystemType = "unsupported-fs"
	mocks.FCP.EXPECT().IsAlreadyAttached(ctx, int(pi.FCPLunNumber), pi.FCTargetWWNN).Return(true).Times(1)

	err := core.expandFCPVolume(ctx, "test-vol", pi, 1024, "", nil)

	assert.ErrorContains(t, err, "unsupported fileSystemType option", "the baseline error must be returned")
}

// TestCapturePreExpandSizeBaseline_MountCheckErrorPropagates pins that a failed mount check of the
// filesystem path fails the baseline capture instead of measuring a path that may not be mounted.
func TestCapturePreExpandSizeBaseline_MountCheckErrorPropagates(t *testing.T) {
	ctx := context.Background()
	core, mocks := newTestCore(t)
	pi := samplePublishInfo(ISCSI)
	pi.FilesystemType = filesystem.Ext4
	const mountedFilesystemPath = "/var/lib/kubelet/pods/test-volume/mount"
	mountErr := errors.New("findmnt failed")
	mocks.Mount.EXPECT().IsMounted(ctx, "", mountedFilesystemPath, "").Return(false, mountErr).Times(1)

	devSize, fsSize, err := core.capturePreExpandSizeBaseline(ctx, pi, mountedFilesystemPath)

	assert.ErrorIs(t, err, mountErr, "the mount check error must be returned")
	assert.Zero(t, devSize, "no device size may be reported on error")
	assert.Zero(t, fsSize, "no filesystem size may be reported on error")
}
