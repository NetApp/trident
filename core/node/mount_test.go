// Copyright 2026 NetApp, Inc. All Rights Reserved.

package node

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	logtest "github.com/sirupsen/logrus/hooks/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	mockNodeHelpers "github.com/netapp/trident/mocks/mock_frontend/mock_csi/mock_node_helpers"
	"github.com/netapp/trident/pkg/locks/distlock"
	"github.com/netapp/trident/utils/errors"
	"github.com/netapp/trident/utils/filesystem"
	"github.com/netapp/trident/utils/models"
)

func testMountReq(targetPath string, readOnly bool, secrets map[string]string) MountRequest {
	return MountRequest{
		TargetPath: targetPath,
		ReadOnly:   readOnly,
		Secrets:    secrets,
	}
}

func TestMount_EmptyVolume_ReturnsError(t *testing.T) {
	core, _ := newTestCore(t)

	err := core.Mount(context.Background(), "", testMountReq("/target", false, nil))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "volume is empty")
}

func TestMount_EmptyTargetPath_ReturnsError(t *testing.T) {
	core, _ := newTestCore(t)

	err := core.Mount(context.Background(), "vol1", testMountReq("", false, nil))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "target path is empty")
}

func TestMount_NotReady_ReturnsErrorImmediately(t *testing.T) {
	core, _ := newUnbootstrappedTestCore(t)

	err := core.Mount(context.Background(), "vol1", testMountReq("/target", false, nil))
	require.Error(t, err)
	assert.True(t, errors.IsNotReadyError(err))
}

func TestMount_AcquiresVolumeLock_SerializesConcurrentCalls(t *testing.T) {
	core, mocks := newTestCore(t)
	volume := "vol1"

	core.volumeLocks.Lock(volume)

	mocks.NodeHelper.EXPECT().ReadTrackingInfo(gomock.Any(), volume).Return(nil, errors.New("read failed"))

	done := make(chan error, 1)
	go func() { done <- core.Mount(context.Background(), volume, testMountReq("/target", false, nil)) }()

	select {
	case <-done:
		t.Fatal("Mount returned before volume lock was released")
	case <-time.After(50 * time.Millisecond):
	}

	core.volumeLocks.Unlock(volume)

	select {
	case err := <-done:
		require.Error(t, err)
		assert.Contains(t, err.Error(), "read failed")
	case <-time.After(2 * time.Second):
		t.Fatal("Mount did not proceed after volume lock was released")
	}
}

func TestMount_ReadTrackingInfoError_Propagates(t *testing.T) {
	core, mocks := newTestCore(t)
	mocks.NodeHelper.EXPECT().ReadTrackingInfo(gomock.Any(), "vol1").Return(nil, errors.New("tracking file missing"))

	err := core.Mount(context.Background(), "vol1", testMountReq("/target", false, nil))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "tracking file missing")
}

func TestMount_TrackingNotFound_ReturnsPreconditionError(t *testing.T) {
	core, mocks := newTestCore(t)
	mocks.NodeHelper.EXPECT().ReadTrackingInfo(gomock.Any(), "vol1").
		Return(nil, errors.NotFoundError("missing tracking file"))

	err := core.Mount(context.Background(), "vol1", testMountReq("/target", false, nil))
	require.Error(t, err)
	assert.True(t, errors.IsPreconditionError(err))
}

func testRestageReq() MountRequest {
	return MountRequest{TargetPath: "/target", Restage: &AttachRequest{PublishInfo: samplePublishInfo(NVMe)}}
}

func TestMount_Restage_VolumeNotPublishedToNode_ReturnsPreconditionErrorWithoutStaging(t *testing.T) {
	core, mocks := newTestCore(t)
	store := useTrackingStore(mocks)
	mocks.Controller.MockClient.EXPECT().GetDesiredPublications(gomock.Any(), "test-node").
		Return(map[string]*models.VolumePublicationExternal{"other": {VolumeName: "other"}}, nil)

	err := core.Mount(context.Background(), "vol1", testRestageReq())
	require.Error(t, err)
	assert.True(t, errors.IsPreconditionError(err))
	assert.Empty(t, store, "a volume the controller does not publish here must not be staged")
}

func TestMount_Restage_PublicationLookupError_Propagates(t *testing.T) {
	core, mocks := newTestCore(t)
	store := useTrackingStore(mocks)
	mocks.Controller.MockClient.EXPECT().GetDesiredPublications(gomock.Any(), "test-node").
		Return(nil, errors.New("controller unreachable"))

	err := core.Mount(context.Background(), "vol1", testRestageReq())
	require.Error(t, err)
	assert.False(t, errors.IsPreconditionError(err), "a failed lookup must not read as a missing publication")
	assert.Contains(t, err.Error(), "controller unreachable")
	assert.Contains(t, err.Error(), "vol1")
	assert.Empty(t, store)
}

// Attach writes tracking info even when it fails. The failed restage must be rolled back, or the next
// NodePublishVolume would find tracking info and mount an unstaged volume instead of staging it again.
func TestMount_Restage_AttachFailure_RollsBackSoRetryRestages(t *testing.T) {
	core, mocks := newTestCore(t)
	store := useTrackingStore(mocks)
	mocks.Controller.MockClient.EXPECT().GetDesiredPublications(gomock.Any(), "test-node").
		Return(map[string]*models.VolumePublicationExternal{"vol1": {VolumeName: "vol1"}}, nil).Times(2)
	gomock.InOrder(
		mocks.NVMeDriver.EXPECT().Attach(gomock.Any(), "vol1", gomock.Any()).
			Return(nil, errors.New("no device found for the given namespace")),
		mocks.NVMeDriver.EXPECT().Detach(gomock.Any(), "vol1", gomock.Any(), gomock.Any()).Return(nil),
		mocks.NVMeDriver.EXPECT().Attach(gomock.Any(), "vol1", gomock.Any()).Return(&models.VolumeAttachState{}, nil),
		mocks.NVMeDriver.EXPECT().Mount(gomock.Any(), "vol1", gomock.Any(), gomock.Any()).Return(nil),
	)
	mocks.NodeHelper.EXPECT().AddPublishedPath(gomock.Any(), "vol1", "/target").Return(nil)

	err := core.Mount(context.Background(), "vol1", testRestageReq())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no device found for the given namespace")
	assert.Empty(t, store, "a failed restage must leave no tracking info behind")

	require.NoError(t, core.Mount(context.Background(), "vol1", testRestageReq()))
	assert.Contains(t, store, "vol1")
}

// A stage that fails because the request's deadline passed must still be rolled back.
func TestMount_Restage_RollbackOutlivesRequestContext(t *testing.T) {
	core, mocks := newTestCore(t)
	store := useTrackingStore(mocks)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	mocks.Controller.MockClient.EXPECT().GetDesiredPublications(gomock.Any(), "test-node").
		Return(map[string]*models.VolumePublicationExternal{"vol1": {VolumeName: "vol1"}}, nil)
	mocks.NVMeDriver.EXPECT().Attach(gomock.Any(), "vol1", gomock.Any()).DoAndReturn(
		func(context.Context, string, *models.VolumeAttachSpec) (*models.VolumeAttachState, error) {
			cancel()
			return nil, context.Canceled
		})
	mocks.NVMeDriver.EXPECT().Detach(gomock.Any(), "vol1", gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, _ string, _ *models.VolumeAttachState, _ *models.VolumeDetachSpec) error {
			return ctx.Err()
		})

	require.Error(t, core.Mount(ctx, "vol1", testRestageReq()))
	assert.Empty(t, store, "the rollback must not run on the cancelled request context")
}

func TestMount_Restage_RollbackFailure_ReturnsAttachError(t *testing.T) {
	core, mocks := newTestCore(t)
	useTrackingStore(mocks)
	mocks.Controller.MockClient.EXPECT().GetDesiredPublications(gomock.Any(), "test-node").
		Return(map[string]*models.VolumePublicationExternal{"vol1": {VolumeName: "vol1"}}, nil)
	mocks.NVMeDriver.EXPECT().Attach(gomock.Any(), "vol1", gomock.Any()).
		Return(nil, errors.New("no device found for the given namespace"))
	mocks.NVMeDriver.EXPECT().Detach(gomock.Any(), "vol1", gomock.Any(), gomock.Any()).
		Return(errors.New("flush failed"))

	err := core.Mount(context.Background(), "vol1", testRestageReq())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no device found for the given namespace")
}

func TestMount_Restage_UnreadableTrackingInfo_NotRestaged(t *testing.T) {
	core, mocks := newTestCore(t)
	mocks.NodeHelper.EXPECT().ReadTrackingInfo(gomock.Any(), "vol1").
		Return(nil, errors.InvalidJSONError("unexpected end of JSON input"))
	// No publication lookup or attach: only a missing tracking file means the volume is not staged.

	err := core.Mount(context.Background(), "vol1", testRestageReq())
	assert.True(t, errors.IsInvalidJSONError(err))
}

func TestMount_Restage_IgnoredForStagedVolume(t *testing.T) {
	core, mocks := newTestCore(t)
	store := useTrackingStore(mocks)
	store["vol1"] = sampleTrackingInfo(NVMe)
	// No publication lookup or attach: the volume is staged.
	mocks.NVMeDriver.EXPECT().Mount(gomock.Any(), "vol1", gomock.Any(), gomock.Any()).Return(nil)
	mocks.NodeHelper.EXPECT().AddPublishedPath(gomock.Any(), "vol1", "/target").Return(nil)

	assert.NoError(t, core.Mount(context.Background(), "vol1", testRestageReq()))
}

func TestMount_SingleNodeSingleWriterAlreadyPublishedElsewhere_ReturnsPreconditionError(t *testing.T) {
	core, mocks := newTestCore(t)
	trackingInfo := sampleTrackingInfo(ISCSI)
	trackingInfo.PublishedPaths = map[string]struct{}{"/other-target": {}}
	mocks.NodeHelper.EXPECT().ReadTrackingInfo(gomock.Any(), "vol1").Return(trackingInfo, nil)

	err := core.Mount(context.Background(), "vol1", MountRequest{
		TargetPath:             "/target",
		SingleNodeSingleWriter: true,
	})
	require.Error(t, err)
	assert.True(t, errors.IsPreconditionError(err))
	assert.Contains(t, err.Error(), snswAlreadyPublishedElsewhereMsg)
}

func TestIsVolumePublishedElsewhere(t *testing.T) {
	trackingInfo := &models.VolumeTrackingInfo{
		PublishedPaths: map[string]struct{}{"/path/a": {}},
	}
	assert.False(t, isVolumePublishedElsewhere(trackingInfo, "/path/a"))
	assert.True(t, isVolumePublishedElsewhere(trackingInfo, "/path/b"))
	assert.False(t, isVolumePublishedElsewhere(&models.VolumeTrackingInfo{}, "/path/b"))
}

func TestMount_ReadOnly_AppendsRoToMountOptions(t *testing.T) {
	core, mocks := newTestCore(t)

	trackingInfo := sampleTrackingInfo(NFS)
	trackingInfo.VolumePublishInfo.MountOptions = "rw"

	mocks.NodeHelper.EXPECT().ReadTrackingInfo(gomock.Any(), "vol1").Return(trackingInfo, nil)
	mocks.Mount.EXPECT().IsLikelyNotMountPoint(gomock.Any(), "/target").Return(true, nil)

	var captured *models.VolumePublishInfo
	mocks.Mount.EXPECT().AttachNFSVolume(gomock.Any(), gomock.Any(), "/target", gomock.Any()).
		DoAndReturn(func(_ context.Context, _, _ string, pi *models.VolumePublishInfo) error {
			captured = pi
			return nil
		})
	mocks.NodeHelper.EXPECT().AddPublishedPath(gomock.Any(), "vol1", "/target").Return(nil)

	err := core.Mount(context.Background(), "vol1", testMountReq("/target", true, nil))
	require.NoError(t, err)
	require.NotNil(t, captured)
	assert.Contains(t, captured.MountOptions, "ro")
	assert.Contains(t, captured.MountOptions, "rw")
}

func TestMount_DispatchesToProtocol(t *testing.T) {
	tests := []struct {
		name     string
		protocol models.StorageProtocol
		setup    func(mocks *testMocks)
	}{
		{
			name:     "NFS",
			protocol: NFS,
			setup: func(mocks *testMocks) {
				mocks.Mount.EXPECT().IsLikelyNotMountPoint(gomock.Any(), gomock.Any()).Return(true, nil)
				mocks.Mount.EXPECT().AttachNFSVolume(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
				mocks.NodeHelper.EXPECT().AddPublishedPath(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			},
		},
		{
			name:     "SMB",
			protocol: SMB,
			setup: func(mocks *testMocks) {
				mocks.Mount.EXPECT().IsLikelyNotMountPoint(gomock.Any(), gomock.Any()).Return(true, nil)
				mocks.Mount.EXPECT().WindowsBindMount(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
				mocks.NodeHelper.EXPECT().AddPublishedPath(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			},
		},
		{
			name:     "FCP",
			protocol: FCP,
			setup: func(mocks *testMocks) {
				mocks.Mount.EXPECT().MountDevice(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Eq(false)).Return(nil)
				mocks.NodeHelper.EXPECT().AddPublishedPath(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			},
		},
		{
			name:     "ISCSI",
			protocol: ISCSI,
			setup: func(mocks *testMocks) {
				mocks.Mount.EXPECT().MountDevice(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Eq(false)).Return(nil)
				mocks.NodeHelper.EXPECT().AddPublishedPath(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			},
		},
		{
			name:     "NVMe",
			protocol: NVMe,
			setup: func(mocks *testMocks) {
				mocks.NVMeDriver.EXPECT().Mount(gomock.Any(), "vol1", gomock.Any(), gomock.Any()).Return(nil)
				mocks.NodeHelper.EXPECT().AddPublishedPath(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			core, mocks := newTestCore(t)
			trackingInfo := sampleTrackingInfo(tc.protocol)
			mocks.NodeHelper.EXPECT().ReadTrackingInfo(gomock.Any(), "vol1").Return(trackingInfo, nil)
			tc.setup(mocks)

			err := core.Mount(context.Background(), "vol1", testMountReq("/target", false, nil))
			assert.NoError(t, err)
		})
	}
}

func TestMount_UnknownProtocol_ReturnsError(t *testing.T) {
	core, mocks := newTestCore(t)
	trackingInfo := sampleTrackingInfo(NFS)
	trackingInfo.VolumePublishInfo.StorageProtocol = models.StorageProtocol("bogus")
	mocks.NodeHelper.EXPECT().ReadTrackingInfo(gomock.Any(), "vol1").Return(trackingInfo, nil)

	err := core.Mount(context.Background(), "vol1", testMountReq("/target", false, nil))
	require.Error(t, err)
	assert.True(t, errors.IsPreconditionError(err))
}

func TestMountNFSVolume_AlreadyMounted_NoOp(t *testing.T) {
	core, mocks := newTestCore(t)
	publishInfo := samplePublishInfo(NFS)

	mocks.Mount.EXPECT().IsLikelyNotMountPoint(gomock.Any(), "/target").Return(false, nil)
	// No AttachNFSVolume or AddPublishedPath expected.

	err := core.mountNFSVolume(context.Background(), "vol1", "/target", publishInfo)
	assert.NoError(t, err)
}

func TestMountNFSVolume_NotMountPoint_AttachesAndTracksPublishedPath(t *testing.T) {
	core, mocks := newTestCore(t)
	publishInfo := samplePublishInfo(NFS)

	mocks.Mount.EXPECT().IsLikelyNotMountPoint(gomock.Any(), "/target").Return(true, nil)
	mocks.Mount.EXPECT().AttachNFSVolume(gomock.Any(), publishInfo.InternalID, "/target", publishInfo).Return(nil)
	mocks.NodeHelper.EXPECT().AddPublishedPath(gomock.Any(), "vol1", "/target").Return(nil)

	err := core.mountNFSVolume(context.Background(), "vol1", "/target", publishInfo)
	assert.NoError(t, err)
}

func TestMountNFSVolume_TargetPathDoesNotExist_CreatesAndAttaches(t *testing.T) {
	core, mocks := newTestCore(t)
	publishInfo := samplePublishInfo(NFS)
	targetPath := filepath.Join(t.TempDir(), "target")

	mocks.Mount.EXPECT().IsLikelyNotMountPoint(gomock.Any(), targetPath).Return(false, os.ErrNotExist)
	mocks.Mount.EXPECT().AttachNFSVolume(gomock.Any(), publishInfo.InternalID, targetPath, publishInfo).Return(nil)
	mocks.NodeHelper.EXPECT().AddPublishedPath(gomock.Any(), "vol1", targetPath).Return(nil)

	err := core.mountNFSVolume(context.Background(), "vol1", targetPath, publishInfo)
	require.NoError(t, err)

	info, statErr := os.Stat(targetPath)
	require.NoError(t, statErr)
	assert.True(t, info.IsDir())
}

func TestMountNFSVolume_IsLikelyNotMountPointError_Propagates(t *testing.T) {
	core, mocks := newTestCore(t)
	publishInfo := samplePublishInfo(NFS)

	mocks.Mount.EXPECT().IsLikelyNotMountPoint(gomock.Any(), "/target").Return(false, errors.New("stat failed"))

	err := core.mountNFSVolume(context.Background(), "vol1", "/target", publishInfo)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "stat failed")
}

func TestMountNFSVolume_AttachError_Propagates(t *testing.T) {
	core, mocks := newTestCore(t)
	publishInfo := samplePublishInfo(NFS)

	mocks.Mount.EXPECT().IsLikelyNotMountPoint(gomock.Any(), "/target").Return(true, nil)
	mocks.Mount.EXPECT().AttachNFSVolume(gomock.Any(), gomock.Any(), "/target", gomock.Any()).Return(errors.New("attach failed"))

	err := core.mountNFSVolume(context.Background(), "vol1", "/target", publishInfo)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "attach failed")
}

func TestMountNFSVolume_AddPublishedPathError_Propagates(t *testing.T) {
	core, mocks := newTestCore(t)
	publishInfo := samplePublishInfo(NFS)

	mocks.Mount.EXPECT().IsLikelyNotMountPoint(gomock.Any(), "/target").Return(true, nil)
	mocks.Mount.EXPECT().AttachNFSVolume(gomock.Any(), gomock.Any(), "/target", gomock.Any()).Return(nil)
	mocks.NodeHelper.EXPECT().AddPublishedPath(gomock.Any(), "vol1", "/target").Return(errors.New("write failed"))

	err := core.mountNFSVolume(context.Background(), "vol1", "/target", publishInfo)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "write failed")
}

func TestMountSMBVolume_EmptyGlobalMount_ReturnsError(t *testing.T) {
	core, _ := newTestCore(t)
	publishInfo := samplePublishInfo(SMB)
	publishInfo.GlobalMount = ""

	err := core.mountSMBVolume(context.Background(), "vol1", "/target", publishInfo)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "staging target not available")
}

func TestMountSMBVolume_AlreadyMounted_NoOp(t *testing.T) {
	core, mocks := newTestCore(t)
	publishInfo := samplePublishInfo(SMB)

	mocks.Mount.EXPECT().IsLikelyNotMountPoint(gomock.Any(), "/target").Return(false, nil)

	err := core.mountSMBVolume(context.Background(), "vol1", "/target", publishInfo)
	assert.NoError(t, err)
}

func TestMountSMBVolume_NotMounted_BindMount(t *testing.T) {
	core, mocks := newTestCore(t)
	publishInfo := samplePublishInfo(SMB)

	mocks.Mount.EXPECT().IsLikelyNotMountPoint(gomock.Any(), "/target").Return(true, nil)
	mocks.Mount.EXPECT().WindowsBindMount(gomock.Any(), publishInfo.GlobalMount, "/target", []string{"bind"}).Return(nil)
	mocks.NodeHelper.EXPECT().AddPublishedPath(gomock.Any(), "vol1", "/target").Return(nil)

	err := core.mountSMBVolume(context.Background(), "vol1", "/target", publishInfo)
	assert.NoError(t, err)
}

func TestMountSMBVolume_ReadOnly_AppendsRoOption(t *testing.T) {
	core, mocks := newTestCore(t)
	publishInfo := samplePublishInfo(SMB)
	publishInfo.MountOptions = "ro"

	mocks.Mount.EXPECT().IsLikelyNotMountPoint(gomock.Any(), "/target").Return(true, nil)
	mocks.Mount.EXPECT().WindowsBindMount(gomock.Any(), publishInfo.GlobalMount, "/target", []string{"bind", "ro"}).Return(nil)
	mocks.NodeHelper.EXPECT().AddPublishedPath(gomock.Any(), "vol1", "/target").Return(nil)

	err := core.mountSMBVolume(context.Background(), "vol1", "/target", publishInfo)
	assert.NoError(t, err)
}

func TestMountSMBVolume_TargetPathDoesNotExist_CreatesAndMounts(t *testing.T) {
	core, mocks := newTestCore(t)
	publishInfo := samplePublishInfo(SMB)
	targetPath := filepath.Join(t.TempDir(), "target")

	mocks.Mount.EXPECT().IsLikelyNotMountPoint(gomock.Any(), targetPath).Return(false, os.ErrNotExist)
	mocks.Mount.EXPECT().WindowsBindMount(gomock.Any(), publishInfo.GlobalMount, targetPath, []string{"bind"}).Return(nil)
	mocks.NodeHelper.EXPECT().AddPublishedPath(gomock.Any(), "vol1", targetPath).Return(nil)

	err := core.mountSMBVolume(context.Background(), "vol1", targetPath, publishInfo)
	require.NoError(t, err)

	info, statErr := os.Stat(targetPath)
	require.NoError(t, statErr)
	assert.True(t, info.IsDir())
}

func TestMountSMBVolume_IsLikelyNotMountPointError_Propagates(t *testing.T) {
	core, mocks := newTestCore(t)
	publishInfo := samplePublishInfo(SMB)

	mocks.Mount.EXPECT().IsLikelyNotMountPoint(gomock.Any(), "/target").Return(false, errors.New("stat failed"))

	err := core.mountSMBVolume(context.Background(), "vol1", "/target", publishInfo)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "stat failed")
}

func TestMountSMBVolume_WindowsBindMountError_Propagates(t *testing.T) {
	core, mocks := newTestCore(t)
	publishInfo := samplePublishInfo(SMB)

	mocks.Mount.EXPECT().IsLikelyNotMountPoint(gomock.Any(), "/target").Return(true, nil)
	mocks.Mount.EXPECT().WindowsBindMount(gomock.Any(), gomock.Any(), "/target", gomock.Any()).Return(errors.New("bind mount failed"))

	err := core.mountSMBVolume(context.Background(), "vol1", "/target", publishInfo)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "bind mount failed")
}

// TestMountSMBVolume_AddPublishedPathError_Propagates is a regression test: mountSMBVolume must
// record targetPath via AddPublishedPath like every other protocol, since NodeGetVolumeStats,
// reconciliation, and unpublish bookkeeping all rely on PublishedPaths being accurate.
func TestMountSMBVolume_AddPublishedPathError_Propagates(t *testing.T) {
	core, mocks := newTestCore(t)
	publishInfo := samplePublishInfo(SMB)

	mocks.Mount.EXPECT().IsLikelyNotMountPoint(gomock.Any(), "/target").Return(true, nil)
	mocks.Mount.EXPECT().WindowsBindMount(gomock.Any(), gomock.Any(), "/target", gomock.Any()).Return(nil)
	mocks.NodeHelper.EXPECT().AddPublishedPath(gomock.Any(), "vol1", "/target").Return(errors.New("write failed"))

	err := core.mountSMBVolume(context.Background(), "vol1", "/target", publishInfo)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "write failed")
}

// TestMountFCPVolume_LUKS_LegacyDevicePath_ErrorsResolvingUnderlyingDevice covers the legacy
// LUKS device-path branch (luks.NewDeviceFromMappingPath): resolving the underlying device
// backing a legacy "/dev/mapper/luks-*" path is expected to fail in this unit-test environment
// (unsupported on darwin/windows; on linux the mocked Command returns an error), and that
// failure must propagate out of mountFCPVolume without ever reaching mountDeviceAtTargetPath.
func TestMountFCPVolume_LUKS_LegacyDevicePath_ErrorsResolvingUnderlyingDevice(t *testing.T) {
	core, mocks := newTestCore(t)
	publishInfo := samplePublishInfo(FCP)
	publishInfo.LUKSEncryption = "true"
	publishInfo.DevicePath = "/dev/mapper/luks-test-volume"

	// Only exercised on linux; harmless if never called (darwin/windows).
	mocks.Command.EXPECT().
		ExecuteWithTimeoutAndInput(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		Return([]byte{}, errors.New("cryptsetup status failed")).
		AnyTimes()

	err := core.mountFCPVolume(context.Background(), "vol1", "/target", publishInfo, nil)
	require.Error(t, err)
}

func TestMountFCPVolume_LUKS_NonLegacyDevicePath_MountsMappedDevice(t *testing.T) {
	core, mocks := newTestCore(t)
	publishInfo := samplePublishInfo(FCP)
	publishInfo.LUKSEncryption = "true"
	publishInfo.InternalID = "pvc-test"
	// Non-legacy (multipath) device path, and no secrets so ensureLUKSVolumePassphrase
	// short-circuits before ever touching CheckPassphrase/RotatePassphrase.
	publishInfo.DevicePath = "/dev/mapper/mpatha"

	expectedMappedPath := "/dev/mapper/luks-pvc-test"
	mocks.Mount.EXPECT().MountDevice(gomock.Any(), expectedMappedPath, "/target", gomock.Any(), gomock.Eq(false)).Return(nil)
	mocks.NodeHelper.EXPECT().AddPublishedPath(gomock.Any(), "vol1", "/target").Return(nil)

	err := core.mountFCPVolume(context.Background(), "vol1", "/target", publishInfo, nil)
	assert.NoError(t, err)
}

func TestMountFCPVolume_NonLUKS_MountsRawDevicePath(t *testing.T) {
	core, mocks := newTestCore(t)
	publishInfo := samplePublishInfo(FCP)
	publishInfo.LUKSEncryption = "false"
	publishInfo.DevicePath = "/dev/sdz"

	mocks.Mount.EXPECT().MountDevice(gomock.Any(), "/dev/sdz", "/target", gomock.Any(), gomock.Eq(false)).Return(nil)
	mocks.NodeHelper.EXPECT().AddPublishedPath(gomock.Any(), "vol1", "/target").Return(nil)

	err := core.mountFCPVolume(context.Background(), "vol1", "/target", publishInfo, nil)
	assert.NoError(t, err)
}

func nvmeMountTrackingInfo() *models.VolumeTrackingInfo {
	trackingInfo := sampleTrackingInfo(NVMe)
	trackingInfo.InternalID = "pvc-nvme"
	trackingInfo.MountOptions = "rw"
	return trackingInfo
}

func mountNVMe(core *Core, mocks *testMocks, trackingInfo *models.VolumeTrackingInfo, secrets map[string]string) error {
	mocks.NodeHelper.EXPECT().ReadTrackingInfo(gomock.Any(), "vol1").Return(trackingInfo, nil)
	return core.Mount(context.Background(), "vol1", testMountReq("/target", false, secrets))
}

func TestMountNVMeVolume_MountsThroughDriverAndTracksPublishedPath(t *testing.T) {
	core, mocks := newTestCore(t)
	trackingInfo := nvmeMountTrackingInfo()
	trackingInfo.LUKSEncryption = "true"
	secrets := map[string]string{"luks-passphrase": "secret"}

	mocks.NVMeDriver.EXPECT().Mount(
		gomock.Any(), "vol1", trackingInfo.AttachState(),
		&models.VolumeMountSpec{MountPoint: "/target", MountOptions: "rw", InternalID: "pvc-nvme", Secrets: secrets},
	).Return(nil)
	mocks.NodeHelper.EXPECT().AddPublishedPath(gomock.Any(), "vol1", "/target").Return(nil)

	err := mountNVMe(core, mocks, trackingInfo, secrets)
	assert.NoError(t, err)
}

func TestMountNVMeVolume_StateCarriesNamespaceIdentityAndFilesystem(t *testing.T) {
	core, mocks := newTestCore(t)
	trackingInfo := nvmeMountTrackingInfo()
	trackingInfo.FilesystemType = filesystem.Raw

	mocks.NVMeDriver.EXPECT().Mount(gomock.Any(), "vol1", gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, _ string, state *models.VolumeAttachState, _ *models.VolumeMountSpec) error {
			assert.Equal(t, trackingInfo.NVMeSubsystemNQN, state.NVMeSubsystemNQN)
			assert.Equal(t, trackingInfo.NVMeNamespaceUUID, state.NVMeNamespaceUUID)
			assert.Equal(t, filesystem.Raw, state.Filesystem)
			assert.False(t, state.Encryption.IsLUKS())
			return nil
		})
	mocks.NodeHelper.EXPECT().AddPublishedPath(gomock.Any(), "vol1", "/target").Return(nil)

	err := mountNVMe(core, mocks, trackingInfo, nil)
	assert.NoError(t, err)
}

func TestMountNVMeVolume_DriverError_ReturnedWithoutTrackingPublishedPath(t *testing.T) {
	core, mocks := newTestCore(t)
	mountErr := errors.InternalError("unable to mount device; boom")

	mocks.NVMeDriver.EXPECT().Mount(gomock.Any(), "vol1", gomock.Any(), gomock.Any()).Return(mountErr)
	// AddPublishedPath must not be reached.

	err := mountNVMe(core, mocks, nvmeMountTrackingInfo(), nil)
	assert.Equal(t, mountErr, err)
}

func TestMountNVMeVolume_AddPublishedPathError_Propagates(t *testing.T) {
	core, mocks := newTestCore(t)

	mocks.NVMeDriver.EXPECT().Mount(gomock.Any(), "vol1", gomock.Any(), gomock.Any()).Return(nil)
	mocks.NodeHelper.EXPECT().AddPublishedPath(gomock.Any(), "vol1", "/target").Return(errors.New("write failed"))

	err := mountNVMe(core, mocks, nvmeMountTrackingInfo(), nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "write failed")
}

func TestMount_NVMe_ReadOnly_AppendsRoToDriverMountOptions(t *testing.T) {
	core, mocks := newTestCore(t)
	trackingInfo := nvmeMountTrackingInfo()

	mocks.NodeHelper.EXPECT().ReadTrackingInfo(gomock.Any(), "vol1").Return(trackingInfo, nil)
	mocks.NVMeDriver.EXPECT().Mount(gomock.Any(), "vol1", gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, _ string, _ *models.VolumeAttachState, spec *models.VolumeMountSpec) error {
			assert.Equal(t, "rw,ro", spec.MountOptions)
			return nil
		})
	mocks.NodeHelper.EXPECT().AddPublishedPath(gomock.Any(), "vol1", "/target").Return(nil)

	err := core.Mount(context.Background(), "vol1", testMountReq("/target", true, nil))
	require.NoError(t, err)
}

func TestMount_NVMe_SingleNodeSingleWriterPublishedElsewhere_DoesNotReachDriver(t *testing.T) {
	core, mocks := newTestCore(t)
	trackingInfo := nvmeMountTrackingInfo()
	trackingInfo.PublishedPaths = map[string]struct{}{"/other-target": {}}
	mocks.NodeHelper.EXPECT().ReadTrackingInfo(gomock.Any(), "vol1").Return(trackingInfo, nil)

	err := core.Mount(context.Background(), "vol1", MountRequest{TargetPath: "/target", SingleNodeSingleWriter: true})
	require.Error(t, err)
	assert.True(t, errors.IsPreconditionError(err))
}

func TestMountDeviceAtTargetPath_RawBlock_BindMountsWithIsRawBlockTrue(t *testing.T) {
	core, mocks := newTestCore(t)
	publishInfo := samplePublishInfo(FCP)
	publishInfo.FilesystemType = filesystem.Raw
	publishInfo.MountOptions = "rw"

	mocks.Mount.EXPECT().MountDevice(gomock.Any(), "/dev/sdz", "/target", "rw,bind", gomock.Eq(true)).Return(nil)
	mocks.NodeHelper.EXPECT().AddPublishedPath(gomock.Any(), "vol1", "/target").Return(nil)

	err := core.mountDeviceAtTargetPath(context.Background(), "vol1", "/target", "/dev/sdz", publishInfo)
	require.NoError(t, err)
	assert.Equal(t, "rw,bind", publishInfo.MountOptions)
}

func TestMountDeviceAtTargetPath_RawBlock_NoExistingOptions_SetsBind(t *testing.T) {
	core, mocks := newTestCore(t)
	publishInfo := samplePublishInfo(FCP)
	publishInfo.FilesystemType = filesystem.Raw
	publishInfo.MountOptions = ""

	mocks.Mount.EXPECT().MountDevice(gomock.Any(), "/dev/sdz", "/target", "bind", gomock.Eq(true)).Return(nil)
	mocks.NodeHelper.EXPECT().AddPublishedPath(gomock.Any(), "vol1", "/target").Return(nil)

	err := core.mountDeviceAtTargetPath(context.Background(), "vol1", "/target", "/dev/sdz", publishInfo)
	require.NoError(t, err)
	assert.Equal(t, "bind", publishInfo.MountOptions)
}

func TestMountDeviceAtTargetPath_RawBlock_MountDeviceError_WrappedAndPropagated(t *testing.T) {
	core, mocks := newTestCore(t)
	publishInfo := samplePublishInfo(FCP)
	publishInfo.FilesystemType = filesystem.Raw

	mocks.Mount.EXPECT().MountDevice(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Eq(true)).
		Return(errors.New("bind failed"))

	err := core.mountDeviceAtTargetPath(context.Background(), "vol1", "/target", "/dev/sdz", publishInfo)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unable to bind mount raw device")
	assert.Contains(t, err.Error(), "bind failed")
}

func TestMountDeviceAtTargetPath_RegularFilesystem_MountsWithIsRawBlockFalse(t *testing.T) {
	core, mocks := newTestCore(t)
	publishInfo := samplePublishInfo(FCP)
	publishInfo.FilesystemType = "ext4"
	publishInfo.MountOptions = "rw"

	mocks.Mount.EXPECT().MountDevice(gomock.Any(), "/dev/sdz", "/target", "rw", gomock.Eq(false)).Return(nil)
	mocks.NodeHelper.EXPECT().AddPublishedPath(gomock.Any(), "vol1", "/target").Return(nil)

	err := core.mountDeviceAtTargetPath(context.Background(), "vol1", "/target", "/dev/sdz", publishInfo)
	assert.NoError(t, err)
}

func TestMountDeviceAtTargetPath_RegularFilesystem_MountDeviceError_WrappedAndPropagated(t *testing.T) {
	core, mocks := newTestCore(t)
	publishInfo := samplePublishInfo(FCP)
	publishInfo.FilesystemType = "ext4"

	mocks.Mount.EXPECT().MountDevice(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Eq(false)).
		Return(errors.New("mount failed"))

	err := core.mountDeviceAtTargetPath(context.Background(), "vol1", "/target", "/dev/sdz", publishInfo)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unable to mount device")
	assert.Contains(t, err.Error(), "mount failed")
}

func TestMountDeviceAtTargetPath_AddPublishedPathError_Propagates(t *testing.T) {
	core, mocks := newTestCore(t)
	publishInfo := samplePublishInfo(FCP)
	publishInfo.FilesystemType = "ext4"

	mocks.Mount.EXPECT().MountDevice(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Eq(false)).Return(nil)
	mocks.NodeHelper.EXPECT().AddPublishedPath(gomock.Any(), "vol1", "/target").Return(errors.New("tracking write failed"))

	err := core.mountDeviceAtTargetPath(context.Background(), "vol1", "/target", "/dev/sdz", publishInfo)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "tracking write failed")
}

func TestMountISCSIVolume_LUKS_LegacyDevicePath_ErrorsResolvingUnderlyingDevice(t *testing.T) {
	core, mocks := newTestCore(t)
	publishInfo := samplePublishInfo(ISCSI)
	publishInfo.LUKSEncryption = "true"
	publishInfo.DevicePath = "/dev/mapper/luks-test-volume"

	mocks.Command.EXPECT().
		ExecuteWithTimeoutAndInput(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		Return([]byte{}, errors.New("cryptsetup status failed")).
		AnyTimes()

	err := core.mountISCSIVolume(context.Background(), "vol1", "/target", publishInfo, nil, distlock.NewNoopLock())
	require.Error(t, err)
}

func TestMountISCSIVolume_LUKS_NonLegacyDevicePath_MountsMappedDevice(t *testing.T) {
	core, mocks := newTestCore(t)
	publishInfo := samplePublishInfo(ISCSI)
	publishInfo.LUKSEncryption = "true"
	publishInfo.InternalID = "pvc-iscsi"
	publishInfo.DevicePath = "/dev/dm-3"

	expectedMappedPath := "/dev/mapper/luks-pvc-iscsi"
	mocks.Mount.EXPECT().MountDevice(gomock.Any(), expectedMappedPath, "/target", gomock.Any(), gomock.Eq(false)).Return(nil)
	mocks.NodeHelper.EXPECT().AddPublishedPath(gomock.Any(), "vol1", "/target").Return(nil)

	err := core.mountISCSIVolume(context.Background(), "vol1", "/target", publishInfo, nil, distlock.NewNoopLock())
	assert.NoError(t, err)
}

func TestMountISCSIVolume_NonLUKS_MountsMultipathDevicePath(t *testing.T) {
	core, mocks := newTestCore(t)
	publishInfo := samplePublishInfo(ISCSI)
	publishInfo.LUKSEncryption = "false"
	publishInfo.DevicePath = "/dev/dm-3"

	mocks.Mount.EXPECT().MountDevice(gomock.Any(), "/dev/dm-3", "/target", gomock.Any(), gomock.Eq(false)).Return(nil)
	mocks.NodeHelper.EXPECT().AddPublishedPath(gomock.Any(), "vol1", "/target").Return(nil)

	err := core.mountISCSIVolume(context.Background(), "vol1", "/target", publishInfo, nil, distlock.NewNoopLock())
	assert.NoError(t, err)
}

// TestMountISCSIVolume_LUKS_UsesSecretsParameterNotPublishInfoSecrets is a regression test for a
// bug where mountISCSIVolume read publishInfo.Secrets instead of the secrets parameter Mount()
// received from the caller. publishInfo.Secrets is tagged json:"-" and never survives a round
// trip through the tracking file, so reading it always produces an empty passphrase; if that
// regression reappears, ensureLUKSVolumePassphrase fails with "LUKS passphrase cannot be empty"
// without ever attempting to verify a passphrase, which this test disallows.
func TestMountISCSIVolume_LUKS_UsesSecretsParameterNotPublishInfoSecrets(t *testing.T) {
	hook := logtest.NewGlobal()
	defer hook.Reset()

	core, mocks := newTestCore(t)
	publishInfo := samplePublishInfo(ISCSI)
	publishInfo.LUKSEncryption = "true"
	publishInfo.DevicePath = "/dev/dm-3"
	publishInfo.Secrets = nil // never populated on a real, deserialized tracking file

	secrets := map[string]string{"luks-passphrase": "current-secret", "luks-passphrase-name": "A"}

	// CheckPassphrase's cryptsetup invocation is: ctx, "cryptsetup", timeout, logOutput, stdin
	// (5 fixed params), then "open", device, luksDeviceName, "--type", "luks2", "--test-passphrase"
	// (6 variadic args) - 11 matchers total.
	mocks.Command.EXPECT().
		ExecuteWithTimeoutAndInput(
			gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(),
			gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(),
		).
		Return([]byte{}, errors.New("cryptsetup unavailable in test")).
		AnyTimes()

	err := core.mountISCSIVolume(context.Background(), "vol1", "/target", publishInfo, secrets, distlock.NewNoopLock())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "could not verify passphrase A")
	assert.NotContains(t, err.Error(), "LUKS passphrase cannot be empty")

	for _, entry := range hook.AllEntries() {
		assert.NotContains(t, entry.Message, "LUKS passphrase cannot be empty")
	}
}

// TestMountISCSIVolume_LUKS_LockDeleteErrorPreventsMount verifies that ErrLockDeleteFailed aborts
// the mount. The Lease has no duration, so a successful publish would leave the holder in place.
func TestMountISCSIVolume_LUKS_LockDeleteErrorPreventsMount(t *testing.T) {
	core, _ := newTestCore(t)
	publishInfo := samplePublishInfo(ISCSI)
	publishInfo.LUKSEncryption = "true"
	publishInfo.DevicePath = "/dev/dm-3"

	secrets := map[string]string{"luks-passphrase": "secret", "luks-passphrase-name": "A"}

	locker := lockerFunc(func(_ context.Context, _ func(context.Context) error) error {
		return distlock.ErrLockDeleteFailed
	})

	err := core.mountISCSIVolume(context.Background(), "vol1", "/target", publishInfo, secrets, locker)
	require.Error(t, err)
	assert.ErrorIs(t, err, distlock.ErrLockDeleteFailed)
}

// TestMountProtocolVolumes_LimiterRejectionStopsBeforeHostWork pins that every protocol mount
// returns the limiter's admission error unchanged and neither mounts nor records a published path
// (the strict mocks have no expectations).
func TestMountProtocolVolumes_LimiterRejectionStopsBeforeHostWork(t *testing.T) {
	admissionErr := errors.New("mount limiter rejected the request")
	tests := []struct {
		name     string
		key      string
		protocol models.StorageProtocol
		mount    func(ctx context.Context, core *Core, publishInfo *models.VolumePublishInfo) error
	}{
		{
			name: "NFS", key: mountNFSVolumeKey, protocol: NFS,
			mount: func(ctx context.Context, core *Core, publishInfo *models.VolumePublishInfo) error {
				return core.mountNFSVolume(ctx, "vol1", "/target", publishInfo)
			},
		},
		{
			name: "SMB", key: mountSMBVolumeKey, protocol: SMB,
			mount: func(ctx context.Context, core *Core, publishInfo *models.VolumePublishInfo) error {
				return core.mountSMBVolume(ctx, "vol1", "/target", publishInfo)
			},
		},
		{
			name: "FCP", key: mountFCPVolumeKey, protocol: FCP,
			mount: func(ctx context.Context, core *Core, publishInfo *models.VolumePublishInfo) error {
				return core.mountFCPVolume(ctx, "vol1", "/target", publishInfo, nil)
			},
		},
		{
			name: "iSCSI", key: mountISCSIVolumeKey, protocol: ISCSI,
			mount: func(ctx context.Context, core *Core, publishInfo *models.VolumePublishInfo) error {
				return core.mountISCSIVolume(ctx, "vol1", "/target", publishInfo, nil, distlock.NewNoopLock())
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			core, _ := newTestCore(t)
			withRejectingLimiter(t, core, ctx, tt.key, admissionErr)

			err := tt.mount(ctx, core, samplePublishInfo(tt.protocol))

			assert.ErrorIs(t, err, admissionErr, "the limiter's admission error must be returned unchanged")
		})
	}
}

// TestMount_LockForErrorStopsBeforeProtocolMount pins that Mount fails with a distributed-lock
// error, and mounts nothing, when the volume's lock cannot be built.
func TestMount_LockForErrorStopsBeforeProtocolMount(t *testing.T) {
	ctx := context.Background()
	nodeHelper := mockNodeHelpers.NewMockNodeHelper(gomock.NewController(t))
	core, _ := newTestCore(t, WithNodeHelper(nodeHelper))
	ti := sampleTrackingInfo(ISCSI)

	nodeHelper.EXPECT().ReadTrackingInfo(ctx, "vol1").Return(ti, nil).Times(1)
	nodeHelper.EXPECT().LockFor(ctx, "vol1", "test-node", &ti.VolumePublishInfo).
		Return(nil, errors.New("lease API unavailable")).Times(1)

	err := core.Mount(ctx, "vol1", testMountReq("/target", false, nil))

	require.Error(t, err, "a lock that cannot be built must fail the mount")
	assert.ErrorContains(t, err, "failed to create distributed lock for volume vol1",
		"the error must name the volume whose lock failed")
}

// TestMountNFSVolume_AttachErrorIsClassified pins that an NFS attach failure caused by a permission
// problem is reported as PermissionDenied and one caused by an invalid argument as InvalidInput,
// and that no published path is recorded for either.
func TestMountNFSVolume_AttachErrorIsClassified(t *testing.T) {
	tests := []struct {
		name      string
		attachErr error
		assertErr assert.ErrorAssertionFunc
	}{
		{
			name:      "permission denied",
			attachErr: os.ErrPermission,
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.True(t, errors.IsPermissionDeniedError(err), "a permission failure must be PermissionDenied")
			},
		},
		{
			name:      "invalid argument",
			attachErr: errors.New("mount.nfs: an incorrect mount option was specified: invalid argument"),
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.True(t, errors.IsInvalidInputError(err), "an invalid argument must be InvalidInput")
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			core, mocks := newTestCore(t)
			publishInfo := samplePublishInfo(NFS)
			mocks.Mount.EXPECT().IsLikelyNotMountPoint(ctx, "/target").Return(true, nil).Times(1)
			mocks.Mount.EXPECT().AttachNFSVolume(ctx, publishInfo.InternalID, "/target", publishInfo).
				Return(tt.attachErr).Times(1)

			err := core.mountNFSVolume(ctx, "vol1", "/target", publishInfo)

			tt.assertErr(t, err, "the NFS attach failure must be classified")
		})
	}
}

// TestMountNFSAndSMBVolume_TargetPathCannotBeCreated pins that NFS and SMB mounts return the error
// from creating a missing target path and do not mount.
func TestMountNFSAndSMBVolume_TargetPathCannotBeCreated(t *testing.T) {
	tests := []struct {
		name     string
		protocol models.StorageProtocol
		mount    func(ctx context.Context, core *Core, targetPath string, publishInfo *models.VolumePublishInfo) error
	}{
		{
			name: "NFS", protocol: NFS,
			mount: func(ctx context.Context, core *Core, targetPath string, publishInfo *models.VolumePublishInfo) error {
				return core.mountNFSVolume(ctx, "vol1", targetPath, publishInfo)
			},
		},
		{
			name: "SMB", protocol: SMB,
			mount: func(ctx context.Context, core *Core, targetPath string, publishInfo *models.VolumePublishInfo) error {
				return core.mountSMBVolume(ctx, "vol1", targetPath, publishInfo)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			core, mocks := newTestCore(t)
			// A regular file where a parent directory should be makes MkdirAll fail.
			blocker := filepath.Join(t.TempDir(), "not-a-directory")
			require.NoError(t, os.WriteFile(blocker, nil, 0o600), "creating the blocking file must succeed")
			targetPath := filepath.Join(blocker, "target")
			mocks.Mount.EXPECT().IsLikelyNotMountPoint(ctx, targetPath).Return(false, os.ErrNotExist).Times(1)

			err := tt.mount(ctx, core, targetPath, samplePublishInfo(tt.protocol))

			require.Error(t, err, "a target path that cannot be created must fail the mount")
			assert.NoDirExists(t, targetPath, "the target path must not exist")
		})
	}
}
