// Copyright 2026 NetApp, Inc. All Rights Reserved.

package node

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/netapp/trident/utils/limiter"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/netapp/trident/config"
	mockNodeHelpers "github.com/netapp/trident/mocks/mock_frontend/mock_csi/mock_node_helpers"
	"github.com/netapp/trident/mocks/mock_utils/mock_limiter"
	hostblock "github.com/netapp/trident/pkg/host/storage/block"
	"github.com/netapp/trident/pkg/locks"
	"github.com/netapp/trident/pkg/locks/distlock"
	"github.com/netapp/trident/utils/errors"
	"github.com/netapp/trident/utils/models"
)

func TestAttach_EmptyVolume(t *testing.T) {
	core, _ := newTestCore(t)

	err := core.Attach(context.Background(), "", AttachRequest{PublishInfo: samplePublishInfo(ISCSI)})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "volumeID is empty")
}

func TestAttach_NilPublishInfo(t *testing.T) {
	core, _ := newTestCore(t)

	err := core.Attach(context.Background(), "test-volume", AttachRequest{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "nil publishInfo")
}

func TestAttach_UnknownProtocol(t *testing.T) {
	core, mocks := newTestCore(t)
	mocks.NodeHelper.EXPECT().WriteTrackingInfo(gomock.Any(), gomock.Any(), gomock.Any()).Times(2).Return(nil)

	publishInfo := samplePublishInfo(ISCSI)
	publishInfo.StorageProtocol = "bogus-protocol"

	err := core.Attach(context.Background(), "test-volume", AttachRequest{PublishInfo: publishInfo})
	require.Error(t, err)
	assert.True(t, errors.IsUnsupportedError(err))
}

func TestAttach_NotReady_ReturnsErrorImmediately(t *testing.T) {
	core, _ := newUnbootstrappedTestCore(t)

	err := core.Attach(context.Background(), "test-volume", AttachRequest{PublishInfo: samplePublishInfo(NFS)})
	require.Error(t, err)
	assert.True(t, errors.IsNotReadyError(err))
}

func TestAttach_TrackingInfoWriteFailure_ShortCircuits(t *testing.T) {
	core, mocks := newTestCore(t)

	// Only the initial write is expected; a failure there must short-circuit before protocol
	// dispatch and before the deferred write.
	mocks.NodeHelper.EXPECT().WriteTrackingInfo(gomock.Any(), gomock.Any(), gomock.Any()).
		Return(errors.New("disk full"))

	err := core.Attach(context.Background(), "test-volume", AttachRequest{PublishInfo: samplePublishInfo(NFS)})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "disk full")
}

func TestAttach_WritesTrackingInfoBeforeAndAfter(t *testing.T) {
	core, mocks := newTestCore(t)

	var writes []models.VolumePublishInfo
	mocks.NodeHelper.EXPECT().WriteTrackingInfo(gomock.Any(), "test-volume", gomock.Any()).
		Times(2).
		DoAndReturn(func(_ context.Context, _ string, ti *models.VolumeTrackingInfo) error {
			writes = append(writes, ti.VolumePublishInfo)
			return nil
		})
	mocks.Mount.EXPECT().IsCompatible(gomock.Any(), gomock.Any()).Return(nil)

	err := core.Attach(context.Background(), "test-volume", AttachRequest{PublishInfo: samplePublishInfo(NFS)})
	require.NoError(t, err)
	assert.Len(t, writes, 2, "expected one write before dispatch and one deferred write after")
}

// TestAttach_SharedTargetPreservedInBothTrackingWrites asserts that publishInfo.SharedTarget
// survives both tracking-file writes unchanged. Prior to removing the duplicate AttachRequest.SharedTarget
// field, a caller passing req.SharedTarget=false (zero value) could overwrite publishInfo.SharedTarget.
func TestAttach_SharedTargetPreservedInBothTrackingWrites(t *testing.T) {
	for _, protocol := range []models.StorageProtocol{NFS, ISCSI, FCP} {
		t.Run(string(protocol), func(t *testing.T) {
			core, mocks := newTestCore(t)
			publishInfo := samplePublishInfo(protocol)
			publishInfo.SharedTarget = true

			var writes []models.VolumePublishInfo
			mocks.NodeHelper.EXPECT().WriteTrackingInfo(gomock.Any(), "test-volume", gomock.Any()).
				Times(2).
				DoAndReturn(func(_ context.Context, _ string, ti *models.VolumeTrackingInfo) error {
					writes = append(writes, ti.VolumePublishInfo)
					return nil
				})

			switch protocol {
			case NFS:
				mocks.Mount.EXPECT().IsCompatible(gomock.Any(), gomock.Any()).Return(nil)
			case ISCSI:
				mocks.ISCSI.EXPECT().AttachVolumeRetry(gomock.Any(), gomock.Any(), gomock.Any()).Return(int64(0), nil)
				mocks.ISCSI.EXPECT().EnsureVolumeFormattedAndMounted(
					gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(),
				).Return(nil)
				mocks.ISCSI.EXPECT().AddSession(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any())
			case FCP:
				mocks.FCPDriver.EXPECT().Attach(gomock.Any(), "test-volume", gomock.Any()).
					Return(&models.VolumeAttachState{}, nil)
			}

			err := core.Attach(context.Background(), "test-volume", AttachRequest{PublishInfo: publishInfo})
			require.NoError(t, err)
			require.Len(t, writes, 2, "expected two tracking-file writes")
			assert.True(t, writes[0].SharedTarget, "initial tracking write must preserve SharedTarget=true")
			assert.True(t, writes[1].SharedTarget, "deferred tracking write must preserve SharedTarget=true")
		})
	}
}

func TestAttach_DeferredWriteFailure_SurfacesError(t *testing.T) {
	core, mocks := newTestCore(t)

	gomock.InOrder(
		mocks.NodeHelper.EXPECT().WriteTrackingInfo(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil),
		mocks.NodeHelper.EXPECT().WriteTrackingInfo(gomock.Any(), gomock.Any(), gomock.Any()).
			Return(errors.New("second write failed")),
	)
	mocks.Mount.EXPECT().IsCompatible(gomock.Any(), gomock.Any()).Return(nil)

	err := core.Attach(context.Background(), "test-volume", AttachRequest{PublishInfo: samplePublishInfo(NFS)})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "could not write tracking file")
}

func TestAttach_DeferredWriteFailure_CombinesWithAttachmentError(t *testing.T) {
	core, mocks := newTestCore(t)

	gomock.InOrder(
		mocks.NodeHelper.EXPECT().WriteTrackingInfo(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil),
		mocks.NodeHelper.EXPECT().WriteTrackingInfo(gomock.Any(), gomock.Any(), gomock.Any()).
			Return(errors.New("second write failed")),
	)
	mocks.Mount.EXPECT().IsCompatible(gomock.Any(), gomock.Any()).Return(errors.New("bad fstype"))

	err := core.Attach(context.Background(), "test-volume", AttachRequest{PublishInfo: samplePublishInfo(NFS)})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "attachment failed")
	assert.Contains(t, err.Error(), "bad fstype")
	assert.Contains(t, err.Error(), "second write failed")
}

func TestAttach_VolumeLockSerializesSameVolume(t *testing.T) {
	core, mocks := newTestCore(t)

	started := make(chan struct{})
	release := make(chan struct{})
	var callCount int
	var mu sync.Mutex

	mocks.NodeHelper.EXPECT().WriteTrackingInfo(gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes().Return(nil)
	mocks.Mount.EXPECT().IsCompatible(gomock.Any(), gomock.Any()).Times(2).DoAndReturn(
		func(_ context.Context, _ string) error {
			mu.Lock()
			callCount++
			first := callCount == 1
			mu.Unlock()
			if first {
				close(started)
				<-release
			}
			return nil
		},
	)

	done := make(chan error, 2)
	go func() {
		done <- core.Attach(context.Background(), "same-volume", AttachRequest{PublishInfo: samplePublishInfo(NFS)})
	}()

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("first Attach never started")
	}

	go func() {
		done <- core.Attach(context.Background(), "same-volume", AttachRequest{PublishInfo: samplePublishInfo(NFS)})
	}()

	// The second call must be blocked on the volume lock while the first is in flight.
	select {
	case <-done:
		t.Fatal("second Attach completed before the first released the volume lock")
	case <-time.After(100 * time.Millisecond):
	}

	close(release)

	for i := 0; i < 2; i++ {
		select {
		case err := <-done:
			assert.NoError(t, err)
		case <-time.After(2 * time.Second):
			t.Fatal("Attach calls did not both complete")
		}
	}
}

func TestAttachNFSVolume_Success(t *testing.T) {
	core, mocks := newTestCore(t)
	mocks.Mount.EXPECT().IsCompatible(gomock.Any(), "ext4").Return(nil)

	err := core.attachNFSVolume(context.Background(), samplePublishInfo(NFS))
	assert.NoError(t, err)
}

func TestAttachNFSVolume_IsCompatibleError(t *testing.T) {
	core, mocks := newTestCore(t)
	mocks.Mount.EXPECT().IsCompatible(gomock.Any(), gomock.Any()).Return(errors.New("incompatible fs"))

	err := core.attachNFSVolume(context.Background(), samplePublishInfo(NFS))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "incompatible fs")
}

func TestAttachSMBVolume_Success(t *testing.T) {
	core, mocks := newTestCore(t)
	publishInfo := samplePublishInfo(SMB)
	publishInfo.SMBADUser = "domain\\user"
	publishInfo.SMBADPass = "secret"

	mocks.Mount.EXPECT().IsCompatible(gomock.Any(), publishInfo.FilesystemType).Return(nil)
	mocks.Mount.EXPECT().AttachSMBVolume(
		gomock.Any(), "test-volume", publishInfo.GlobalMount, publishInfo.SMBADUser, publishInfo.SMBADPass, publishInfo,
	).Return(nil)

	err := core.attachSMBVolume(context.Background(), "test-volume", publishInfo)
	assert.NoError(t, err)
}

func TestAttachSMBVolume_IsCompatibleError(t *testing.T) {
	core, mocks := newTestCore(t)
	publishInfo := samplePublishInfo(SMB)
	mocks.Mount.EXPECT().IsCompatible(gomock.Any(), gomock.Any()).Return(errors.New("incompatible fs"))

	err := core.attachSMBVolume(context.Background(), "test-volume", publishInfo)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "incompatible fs")
}

func TestAttachSMBVolume_AttachError(t *testing.T) {
	core, mocks := newTestCore(t)
	publishInfo := samplePublishInfo(SMB)
	mocks.Mount.EXPECT().IsCompatible(gomock.Any(), gomock.Any()).Return(nil)
	mocks.Mount.EXPECT().AttachSMBVolume(
		gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(),
	).Return(errors.New("smb mount failed"))

	err := core.attachSMBVolume(context.Background(), "test-volume", publishInfo)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "smb mount failed")
}

func TestEnsureAttachISCSIVolume_Success(t *testing.T) {
	core, mocks := newTestCore(t)
	publishInfo := samplePublishInfo(ISCSI)

	mocks.ISCSI.EXPECT().AttachVolumeRetry(gomock.Any(), publishInfo, AttachISCSIVolumeTimeoutShort).
		Return(int64(0), nil)

	mpathSize, err := core.ensureAttachISCSIVolume(context.Background(), "test-volume", publishInfo, AttachISCSIVolumeTimeoutShort)
	require.NoError(t, err)
	assert.Equal(t, int64(0), mpathSize)
}

func TestEnsureAttachISCSIVolume_NonAuthErrorPropagates(t *testing.T) {
	core, mocks := newTestCore(t)
	publishInfo := samplePublishInfo(ISCSI)

	mocks.ISCSI.EXPECT().AttachVolumeRetry(gomock.Any(), publishInfo, gomock.Any()).
		Return(int64(0), errors.New("login timed out"))

	_, err := core.ensureAttachISCSIVolume(context.Background(), "test-volume", publishInfo, AttachISCSIVolumeTimeoutShort)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "login timed out")
}

func TestEnsureAttachISCSIVolume_AuthErrorTriggersChapRetrySuccess(t *testing.T) {
	core, mocks := newTestCore(t)
	publishInfo := samplePublishInfo(ISCSI)

	chapInfo := &models.IscsiChapInfo{
		UseCHAP:              true,
		IscsiUsername:        "chapuser",
		IscsiInitiatorSecret: "chapsecret",
	}

	gomock.InOrder(
		mocks.ISCSI.EXPECT().AttachVolumeRetry(gomock.Any(), publishInfo, gomock.Any()).
			Return(int64(0), errors.AuthError("auth failed")),
		mocks.ISCSI.EXPECT().AttachVolumeRetry(gomock.Any(), publishInfo, gomock.Any()).
			Return(int64(1073741824), nil),
	)
	mocks.Controller.MockChapClient.EXPECT().GetChap(gomock.Any(), "test-volume", "test-node").
		Return(chapInfo, nil)

	mpathSize, err := core.ensureAttachISCSIVolume(context.Background(), "test-volume", publishInfo, AttachISCSIVolumeTimeoutShort)
	require.NoError(t, err)
	assert.Equal(t, int64(1073741824), mpathSize)
	assert.Equal(t, *chapInfo, publishInfo.IscsiChapInfo)
}

func TestEnsureAttachISCSIVolume_AuthErrorChapLookupFails(t *testing.T) {
	core, mocks := newTestCore(t)
	publishInfo := samplePublishInfo(ISCSI)

	mocks.ISCSI.EXPECT().AttachVolumeRetry(gomock.Any(), publishInfo, gomock.Any()).
		Return(int64(0), errors.AuthError("auth failed"))
	mocks.Controller.MockChapClient.EXPECT().GetChap(gomock.Any(), gomock.Any(), gomock.Any()).
		Return(nil, errors.New("controller unreachable"))

	_, err := core.ensureAttachISCSIVolume(context.Background(), "test-volume", publishInfo, AttachISCSIVolumeTimeoutShort)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "could not retrieve CHAP credentials")
}

func TestEnsureAttachISCSIVolume_AuthErrorRetryStillFails(t *testing.T) {
	core, mocks := newTestCore(t)
	publishInfo := samplePublishInfo(ISCSI)

	gomock.InOrder(
		mocks.ISCSI.EXPECT().AttachVolumeRetry(gomock.Any(), publishInfo, gomock.Any()).
			Return(int64(0), errors.AuthError("auth failed")),
		mocks.ISCSI.EXPECT().AttachVolumeRetry(gomock.Any(), publishInfo, gomock.Any()).
			Return(int64(0), errors.New("still failing after CHAP retry")),
	)
	mocks.Controller.MockChapClient.EXPECT().GetChap(gomock.Any(), gomock.Any(), gomock.Any()).
		Return(&models.IscsiChapInfo{UseCHAP: true}, nil)

	_, err := core.ensureAttachISCSIVolume(context.Background(), "test-volume", publishInfo, AttachISCSIVolumeTimeoutShort)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "still failing after CHAP retry")
}

func TestAttachISCSIVolume_Success(t *testing.T) {
	core, mocks := newTestCore(t)
	publishInfo := samplePublishInfo(ISCSI)

	mocks.ISCSI.EXPECT().AttachVolumeRetry(gomock.Any(), publishInfo, AttachISCSIVolumeTimeoutShort).
		Return(int64(0), nil)
	mocks.ISCSI.EXPECT().EnsureVolumeFormattedAndMounted(
		gomock.Any(), publishInfo.InternalID, "", publishInfo, false, false,
	).Return(nil)
	mocks.ISCSI.EXPECT().AddSession(
		gomock.Any(), gomock.Any(), publishInfo, "test-volume", "", models.NotInvalid,
	)

	err := core.attachISCSIVolume(context.Background(), "test-volume", publishInfo, nil, distlock.NewNoopLock())
	assert.NoError(t, err)
}

func TestAttachISCSIVolume_AttachError(t *testing.T) {
	core, mocks := newTestCore(t)
	publishInfo := samplePublishInfo(ISCSI)

	mocks.ISCSI.EXPECT().AttachVolumeRetry(gomock.Any(), gomock.Any(), gomock.Any()).
		Return(int64(0), errors.New("attach failed"))

	err := core.attachISCSIVolume(context.Background(), "test-volume", publishInfo, nil, distlock.NewNoopLock())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "attach failed")
}

func TestAttachISCSIVolume_FormatMountError(t *testing.T) {
	core, mocks := newTestCore(t)
	publishInfo := samplePublishInfo(ISCSI)

	mocks.ISCSI.EXPECT().AttachVolumeRetry(gomock.Any(), gomock.Any(), gomock.Any()).
		Return(int64(0), nil)
	mocks.ISCSI.EXPECT().EnsureVolumeFormattedAndMounted(
		gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(),
	).Return(errors.New("mkfs failed"))

	err := core.attachISCSIVolume(context.Background(), "test-volume", publishInfo, nil, distlock.NewNoopLock())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "mkfs failed")
}

func TestAttachISCSIVolume_GratuitousResizeOnMpathSize(t *testing.T) {
	core, mocks := newTestCore(t)
	publishInfo := samplePublishInfo(ISCSI)
	publishInfo.FilesystemType = "raw" // skip GetFilesystemSize in capturePreExpandSizeBaseline
	publishInfo.DevicePath = ""        // skip GetDiskSize in capturePreExpandSizeBaseline

	mocks.ISCSI.EXPECT().AttachVolumeRetry(gomock.Any(), publishInfo, gomock.Any()).
		Return(int64(2147483648), nil)
	mocks.ISCSI.EXPECT().EnsureVolumeFormattedAndMounted(
		gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(),
	).Return(nil)
	mocks.ISCSI.EXPECT().AddSession(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any())
	// The gratuitous resize's own failure must not fail Attach overall (best-effort, logged as a warning).
	mocks.ISCSI.EXPECT().ExpandVolume(gomock.Any(), publishInfo, int64(2147483648), gomock.Any()).
		Return(errors.New("resize failed"))

	err := core.attachISCSIVolume(context.Background(), "test-volume", publishInfo, nil, distlock.NewNoopLock())
	assert.NoError(t, err)
}

func TestAttachISCSIVolume_LUKSPassphraseRotation(t *testing.T) {
	core, mocks := newTestCore(t)
	publishInfo := samplePublishInfo(ISCSI)
	publishInfo.LUKSEncryption = "false" // avoid exercising real cryptsetup boundary via c.cmd/c.dev

	mocks.ISCSI.EXPECT().AttachVolumeRetry(gomock.Any(), gomock.Any(), gomock.Any()).Return(int64(0), nil)
	mocks.ISCSI.EXPECT().EnsureVolumeFormattedAndMounted(
		gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), false, false,
	).Return(nil)
	mocks.ISCSI.EXPECT().AddSession(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any())

	// LUKSEncryption "false" means convert.ToBool is false, so ensureLUKSVolumePassphrase must
	// not be invoked and no controller/luks calls should occur.
	err := core.attachISCSIVolume(context.Background(), "test-volume", publishInfo, map[string]string{}, distlock.NewNoopLock())
	assert.NoError(t, err)
}

// TestAttachISCSIVolume_LUKSLockDeleteFailed verifies that ErrLockDeleteFailed from the first
// WithLock call (format/map) is translated to an orchestrator InternalError so the distlock
// package does not leak into the CSI transport layer.
func TestAttachISCSIVolume_LUKSLockDeleteFailed(t *testing.T) {
	core, mocks := newTestCore(t)
	publishInfo := samplePublishInfo(ISCSI)
	publishInfo.LUKSEncryption = "true"

	mocks.ISCSI.EXPECT().AttachVolumeRetry(gomock.Any(), gomock.Any(), gomock.Any()).Return(int64(0), nil)

	locker := lockerFunc(func(_ context.Context, _ func(context.Context) error) error {
		return distlock.ErrLockDeleteFailed
	})
	err := core.attachISCSIVolume(context.Background(), "test-volume", publishInfo, nil, locker)
	require.Error(t, err)
	assert.True(t, errors.IsInternalError(err), "expected InternalError, got: %v", err)
}

// TestAttachISCSIVolume_LUKSLockAcquireConflict verifies that ErrLockAcquireConflict from the
// first WithLock call is translated to a VolumeStateError (→ codes.Aborted) so the CO retries.
func TestAttachISCSIVolume_LUKSLockAcquireConflict(t *testing.T) {
	core, mocks := newTestCore(t)
	publishInfo := samplePublishInfo(ISCSI)
	publishInfo.LUKSEncryption = "true"

	mocks.ISCSI.EXPECT().AttachVolumeRetry(gomock.Any(), gomock.Any(), gomock.Any()).Return(int64(0), nil)

	locker := lockerFunc(func(_ context.Context, _ func(context.Context) error) error {
		return distlock.ErrLockAcquireConflict
	})
	err := core.attachISCSIVolume(context.Background(), "test-volume", publishInfo, nil, locker)
	require.Error(t, err)
	assert.True(t, errors.IsVolumeStateError(err), "expected VolumeStateError, got: %v", err)
}

// attachFCP runs Core.Attach for an FCP volume and returns the tracking info of its final write.
func attachFCP(
	core *Core, mocks *testMocks, publishInfo *models.VolumePublishInfo, secrets map[string]string,
) (*models.VolumeTrackingInfo, error) {
	var tracked *models.VolumeTrackingInfo
	mocks.NodeHelper.EXPECT().WriteTrackingInfo(gomock.Any(), "test-volume", gomock.Any()).DoAndReturn(
		func(_ context.Context, _ string, trackingInfo *models.VolumeTrackingInfo) error {
			tracked = trackingInfo
			return nil
		}).Times(2)
	err := core.Attach(context.Background(), "test-volume", AttachRequest{PublishInfo: publishInfo, Secrets: secrets})
	return tracked, err
}

func TestAttachFCPVolume_Success(t *testing.T) {
	core, mocks := newTestCore(t)
	publishInfo := samplePublishInfo(FCP)
	publishInfo.DevicePath = ""
	publishInfo.FilesystemType = ""
	devices := models.BlockDeviceStack{
		{ID: "sdc", Type: models.BlockDeviceDisk, Name: "sdc"},
		{ID: "3600a0980", Type: models.BlockDeviceMpath, Name: "dm-3", Base: "sdc"},
	}

	mocks.FCPDriver.EXPECT().Attach(gomock.Any(), "test-volume", &models.VolumeAttachSpec{
		VolumeAccessInfo: publishInfo.VolumeAccessInfo,
		InternalID:       publishInfo.InternalID,
		VolumeMode:       publishInfo.VolumeMode,
	}).Return(
		&models.VolumeAttachState{
			BlockAttachInfo: models.BlockAttachInfo{Devices: devices},
			DevicePath:      "/dev/dm-3",
			Filesystem:      "ext4",
		}, nil)

	tracked, err := attachFCP(core, mocks, publishInfo, nil)
	assert.NoError(t, err)
	assert.Equal(t, "/dev/dm-3", tracked.DevicePath, "the tracking write records the path the driver reports")
	assert.Equal(t, "ext4", tracked.FilesystemType, "the tracking write records the resolved filesystem")
	assert.Equal(t, devices, tracked.Devices, "the tracking write records the device stack")
}

// The spec carries the LUKS secrets and access mode the driver needs to lease RWX volumes.
func TestAttachFCPVolume_SpecCarriesSecretsAndAccessMode(t *testing.T) {
	core, mocks := newTestCore(t)
	publishInfo := samplePublishInfo(FCP)
	publishInfo.LUKSEncryption = "true"
	publishInfo.ProvisionerAccessMode = config.ReadWriteMany
	publishInfo.GlobalMount = "/var/lib/trident/staging/test-volume"
	secrets := map[string]string{"luks-passphrase-name": "A", "luks-passphrase": "secretA"}

	mocks.FCPDriver.EXPECT().Attach(gomock.Any(), "test-volume", gomock.Any()).DoAndReturn(
		func(_ context.Context, _ string, spec *models.VolumeAttachSpec) (*models.VolumeAttachState, error) {
			assert.Empty(t, spec.MountPoint, "stage never mounts")
			assert.True(t, spec.Encryption.IsLUKS())
			assert.Equal(t, config.ReadWriteMany, spec.ProvisionerAccessMode)
			assert.Equal(t, secrets, spec.Secrets)
			return &models.VolumeAttachState{}, nil
		})

	_, err := attachFCP(core, mocks, publishInfo, secrets)
	assert.NoError(t, err)
}

// The tracking info is written even when the attach fails, so unstage can clean up.
func TestAttachFCPVolume_AttachErrorRecordsAttachState(t *testing.T) {
	core, mocks := newTestCore(t)
	publishInfo := samplePublishInfo(FCP)
	devices := models.BlockDeviceStack{{ID: "3600a0980", Type: models.BlockDeviceMpath, Name: "dm-3"}}

	mocks.FCPDriver.EXPECT().Attach(gomock.Any(), "test-volume", gomock.Any()).Return(
		&models.VolumeAttachState{BlockAttachInfo: models.BlockAttachInfo{Devices: devices}},
		errors.New("fcp attach failed"))

	tracked, err := attachFCP(core, mocks, publishInfo, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "fcp attach failed")
	assert.Equal(t, devices, tracked.Devices)
}

// attachNVMe runs Core.Attach for an NVMe volume and returns the tracking info of its final write.
func attachNVMe(
	core *Core, mocks *testMocks, publishInfo *models.VolumePublishInfo, secrets map[string]string,
) (*models.VolumeTrackingInfo, error) {
	var tracked *models.VolumeTrackingInfo
	mocks.NodeHelper.EXPECT().WriteTrackingInfo(gomock.Any(), "test-volume", gomock.Any()).DoAndReturn(
		func(_ context.Context, _ string, trackingInfo *models.VolumeTrackingInfo) error {
			tracked = trackingInfo
			return nil
		}).Times(2)
	err := core.Attach(context.Background(), "test-volume", AttachRequest{PublishInfo: publishInfo, Secrets: secrets})
	return tracked, err
}

func TestAttachNVMeVolume_Success(t *testing.T) {
	core, mocks := newTestCore(t)
	publishInfo := samplePublishInfo(NVMe)
	publishInfo.DevicePath = ""
	publishInfo.FilesystemType = ""
	devices := models.BlockDeviceStack{{ID: publishInfo.NVMeNamespaceUUID, Type: models.BlockDeviceDisk, Name: "nvme0n1"}}

	mocks.NVMeDriver.EXPECT().Attach(gomock.Any(), "test-volume", &models.VolumeAttachSpec{
		VolumeAccessInfo: publishInfo.VolumeAccessInfo,
		InternalID:       publishInfo.InternalID,
		VolumeMode:       publishInfo.VolumeMode,
	}).Return(
		&models.VolumeAttachState{
			BlockAttachInfo: models.BlockAttachInfo{Devices: devices},
			DevicePath:      "/dev/nvme0n1",
			Filesystem:      "ext4",
		}, nil)

	tracked, err := attachNVMe(core, mocks, publishInfo, nil)
	assert.NoError(t, err)
	assert.Equal(t, "/dev/nvme0n1", tracked.DevicePath, "the tracking write records the device path")
	assert.Equal(t, "ext4", tracked.FilesystemType, "the tracking write records the resolved filesystem")
	assert.Equal(t, devices, tracked.Devices, "the tracking write records the device stack")
}

// Stage never mounts: the attach spec carries no mount point.
func TestAttachNVMeVolume_SpecHasNoMountPoint(t *testing.T) {
	core, mocks := newTestCore(t)
	publishInfo := samplePublishInfo(NVMe)
	publishInfo.GlobalMount = "/var/lib/trident/staging/test-volume"

	mocks.NVMeDriver.EXPECT().Attach(gomock.Any(), "test-volume", gomock.Any()).DoAndReturn(
		func(_ context.Context, _ string, spec *models.VolumeAttachSpec) (*models.VolumeAttachState, error) {
			assert.Empty(t, spec.MountPoint)
			return &models.VolumeAttachState{}, nil
		})

	_, err := attachNVMe(core, mocks, publishInfo, nil)
	assert.NoError(t, err)
}

func TestAttachNVMeVolume_AttachError(t *testing.T) {
	core, mocks := newTestCore(t)
	publishInfo := samplePublishInfo(NVMe)

	mocks.NVMeDriver.EXPECT().Attach(gomock.Any(), "test-volume", gomock.Any()).Return(
		&models.VolumeAttachState{}, errors.New("nvme connect failed"))

	_, err := attachNVMe(core, mocks, publishInfo, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "nvme connect failed")
}

func TestAttachNVMeVolume_LeaseErrorsMapToCSIStatus(t *testing.T) {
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
			mocks.NVMeDriver.EXPECT().Attach(gomock.Any(), "test-volume", gomock.Any()).Return(
				&models.VolumeAttachState{}, tc.err)

			_, err := attachNVMe(core, mocks, samplePublishInfo(NVMe), nil)

			assert.True(t, tc.check(err))
		})
	}
}

func TestAttachFCPVolume_LeaseErrorsMapToCSIStatus(t *testing.T) {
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
			mocks.NodeHelper.EXPECT().WriteTrackingInfo(gomock.Any(), "test-volume", gomock.Any()).Return(nil).Times(2)
			mocks.FCPDriver.EXPECT().Attach(gomock.Any(), "test-volume", gomock.Any()).Return(
				&models.VolumeAttachState{}, tc.err)

			err := core.Attach(context.Background(), "test-volume", AttachRequest{PublishInfo: samplePublishInfo(FCP)})

			assert.True(t, tc.check(err))
		})
	}
}

// Passphrase-wrapped lease conflicts must stay ErrorIs(conflict) after orchestratorError so CSI can retry.
func TestAttach_FCPPassphraseLeaseConflictIsRetriable(t *testing.T) {
	core, mocks := newTestCore(t)
	conflict := fmt.Errorf("%w: held by node-b", distlock.ErrLockAcquireConflict)
	passErr := hostblock.NewLUKSPassphraseError(
		fmt.Errorf("could not set LUKS volume passphrase; %w", conflict))

	mocks.NodeHelper.EXPECT().WriteTrackingInfo(gomock.Any(), "test-volume", gomock.Any()).Return(nil).Times(2)
	mocks.FCPDriver.EXPECT().Attach(gomock.Any(), "test-volume", gomock.Any()).Return(
		&models.VolumeAttachState{}, passErr)

	err := core.Attach(context.Background(), "test-volume", AttachRequest{PublishInfo: samplePublishInfo(FCP)})

	assert.True(t, errors.IsVolumeStateError(err))
	assert.ErrorIs(t, err, distlock.ErrLockAcquireConflict)
	assert.True(t, hostblock.IsLUKSPassphraseError(err))
}

// A failed tracking write after a failed NVMe attach must not hide the lease error's type from the CSI frontend.
func TestAttach_NVMeLeaseConflictSurvivesTrackingWriteFailure(t *testing.T) {
	core, mocks := newTestCore(t)
	conflict := fmt.Errorf("%w: held by node-b", distlock.ErrLockAcquireConflict)

	mocks.NodeHelper.EXPECT().WriteTrackingInfo(gomock.Any(), "test-volume", gomock.Any()).Return(nil)
	mocks.NodeHelper.EXPECT().WriteTrackingInfo(gomock.Any(), "test-volume", gomock.Any()).Return(errors.New("disk full"))
	mocks.NVMeDriver.EXPECT().Attach(gomock.Any(), "test-volume", gomock.Any()).Return(&models.VolumeAttachState{}, conflict)

	err := core.Attach(context.Background(), "test-volume", AttachRequest{PublishInfo: samplePublishInfo(NVMe)})

	assert.True(t, errors.IsVolumeStateError(err))
	assert.ErrorContains(t, err, "could not write tracking file")
}

func TestAttach_FCPLeaseConflictSurvivesTrackingWriteFailure(t *testing.T) {
	core, mocks := newTestCore(t)
	conflict := fmt.Errorf("%w: held by node-b", distlock.ErrLockAcquireConflict)

	mocks.NodeHelper.EXPECT().WriteTrackingInfo(gomock.Any(), "test-volume", gomock.Any()).Return(nil)
	mocks.NodeHelper.EXPECT().WriteTrackingInfo(gomock.Any(), "test-volume", gomock.Any()).Return(errors.New("disk full"))
	mocks.FCPDriver.EXPECT().Attach(gomock.Any(), "test-volume", gomock.Any()).Return(&models.VolumeAttachState{}, conflict)

	err := core.Attach(context.Background(), "test-volume", AttachRequest{PublishInfo: samplePublishInfo(FCP)})

	assert.True(t, errors.IsVolumeStateError(err))
	assert.ErrorContains(t, err, "could not write tracking file")
}

func TestAttachNVMeVolume_PassphraseErrorReturnsAttachState(t *testing.T) {
	core, mocks := newTestCore(t)
	publishInfo := samplePublishInfo(NVMe)
	devices := models.BlockDeviceStack{{ID: publishInfo.NVMeNamespaceUUID, Type: models.BlockDeviceDisk, Name: "nvme0n1"}}

	mocks.NVMeDriver.EXPECT().Attach(gomock.Any(), "test-volume", gomock.Any()).Return(
		&models.VolumeAttachState{
			BlockAttachInfo: models.BlockAttachInfo{Devices: devices},
			DevicePath:      "/dev/nvme0n1",
			Filesystem:      "ext4",
		},
		fmt.Errorf("attach: %w", hostblock.NewLUKSPassphraseError(errors.New("could not set LUKS volume passphrase; boom"))))

	tracked, err := attachNVMe(core, mocks, publishInfo, nil)

	require.Error(t, err)
	assert.True(t, hostblock.IsLUKSPassphraseError(err))
	assert.Contains(t, err.Error(), "could not set LUKS volume passphrase")
	assert.Equal(t, devices, tracked.Devices, "state is recorded on error so unstage can clean up")
	assert.Equal(t, "/dev/nvme0n1", tracked.DevicePath)
}

// The tracking info is written on every attach, including one that fails after the device is attached.
func TestAttach_NVMeWritesAttachStateToTrackingInfoOnError(t *testing.T) {
	core, mocks := newTestCore(t)
	publishInfo := samplePublishInfo(NVMe)
	devices := models.BlockDeviceStack{{ID: publishInfo.NVMeNamespaceUUID, Type: models.BlockDeviceDisk, Name: "nvme3n1"}}

	var writes []*models.VolumeTrackingInfo
	mocks.NodeHelper.EXPECT().WriteTrackingInfo(gomock.Any(), "test-volume", gomock.Any()).
		Times(2).
		DoAndReturn(func(_ context.Context, _ string, ti *models.VolumeTrackingInfo) error {
			writes = append(writes, ti)
			return nil
		})
	mocks.NVMeDriver.EXPECT().Attach(gomock.Any(), "test-volume", gomock.Any()).Return(
		&models.VolumeAttachState{
			BlockAttachInfo: models.BlockAttachInfo{Devices: devices},
			DevicePath:      "/dev/nvme3n1",
			Filesystem:      "xfs",
		},
		hostblock.NewLUKSPassphraseError(errors.New("could not set LUKS volume passphrase; boom")))

	err := core.Attach(context.Background(), "test-volume", AttachRequest{PublishInfo: publishInfo})

	require.Error(t, err)
	require.Len(t, writes, 2)
	assert.Empty(t, writes[0].Devices)
	assert.Equal(t, devices, writes[1].Devices)
	assert.Equal(t, "/dev/nvme3n1", writes[1].DevicePath, "the device path the driver reports is tracked as is")
	assert.Equal(t, "xfs", writes[1].FilesystemType)
}

func TestAttachNVMeVolume_LUKSBranchSkippedWhenDisabled(t *testing.T) {
	core, mocks := newTestCore(t)
	publishInfo := samplePublishInfo(NVMe)
	publishInfo.LUKSEncryption = "false"

	mocks.NVMeDriver.EXPECT().Attach(gomock.Any(), "test-volume", gomock.Any()).DoAndReturn(
		func(_ context.Context, _ string, spec *models.VolumeAttachSpec) (*models.VolumeAttachState, error) {
			assert.False(t, spec.Encryption.IsLUKS())
			return &models.VolumeAttachState{}, nil
		})

	// No controller or luks calls are expected since LUKSEncryption is false.
	_, err := attachNVMe(core, mocks, publishInfo, nil)
	assert.NoError(t, err)
}

// withRejectingLimiter installs, for key only, a limiter whose Wait returns admissionErr, so tests
// can pin that an operation stops before any host work when admission control rejects it. Release
// is never expected: a rejected caller holds no slot to give back.
func withRejectingLimiter(t *testing.T, core *Core, ctx context.Context, key string, admissionErr error) {
	t.Helper()
	l := mock_limiter.NewMockLimiter(gomock.NewController(t))
	l.EXPECT().Wait(ctx).Return(admissionErr).Times(1)
	core.protocolLimiters = map[string]limiter.Limiter{key: l}
}

// withExpiredSharedLockTimeout makes every attemptLock on the shared node locks report that the
// caller waited too long, without any wall-clock wait, and restores the previous timeout.
func withExpiredSharedLockTimeout(t *testing.T) {
	t.Helper()
	previous := sharedLocksNodeLockTimeout
	t.Cleanup(func() { sharedLocksNodeLockTimeout = previous })
	sharedLocksNodeLockTimeout = -time.Nanosecond
}

// assertSharedLockReleased fails the test when lockID is still held, by taking and releasing it
// within a bounded wait instead of blocking the test binary forever.
func assertSharedLockReleased(t *testing.T, lockID string) {
	t.Helper()
	acquired := make(chan struct{})
	go func() {
		locks.Lock(context.Background(), "assertSharedLockReleased", lockID)
		locks.Unlock(context.Background(), "assertSharedLockReleased", lockID)
		close(acquired)
	}()
	select {
	case <-acquired:
	case <-time.After(5 * time.Second):
		assert.Failf(t, "lock still held", "the %s lock must be released when the call returns", lockID)
	}
}

// TestAttachProtocolVolumes_LimiterRejectionStopsBeforeHostWork pins that every protocol attach
// returns the limiter's admission error unchanged and makes no host call (the strict mocks have no
// expectations), so a node under load never starts an attach it was not admitted to.
func TestAttachProtocolVolumes_LimiterRejectionStopsBeforeHostWork(t *testing.T) {
	admissionErr := errors.New("attach limiter rejected the request")
	tests := []struct {
		name     string
		key      string
		protocol models.StorageProtocol
		attach   func(ctx context.Context, core *Core, publishInfo *models.VolumePublishInfo) error
	}{
		{
			name: "NFS", key: attachNFSVolumeKey, protocol: NFS,
			attach: func(ctx context.Context, core *Core, publishInfo *models.VolumePublishInfo) error {
				return core.attachNFSVolume(ctx, publishInfo)
			},
		},
		{
			name: "SMB", key: attachSMBVolumeKey, protocol: SMB,
			attach: func(ctx context.Context, core *Core, publishInfo *models.VolumePublishInfo) error {
				return core.attachSMBVolume(ctx, "test-volume", publishInfo)
			},
		},
		{
			name: "iSCSI", key: attachISCSIVolumeKey, protocol: ISCSI,
			attach: func(ctx context.Context, core *Core, publishInfo *models.VolumePublishInfo) error {
				return core.attachISCSIVolume(ctx, "test-volume", publishInfo, nil, distlock.NewNoopLock())
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resetISCSISessionGlobals(t)
			ctx := context.Background()
			core, _ := newTestCore(t)
			withRejectingLimiter(t, core, ctx, tt.key, admissionErr)

			err := tt.attach(ctx, core, samplePublishInfo(tt.protocol))

			assert.ErrorIs(t, err, admissionErr, "the limiter's admission error must be returned unchanged")
			assert.True(t, publishedISCSISessions.IsEmpty(), "a rejected attach must not publish an iSCSI session")
		})
	}
}

// TestAttach_ISCSILockForErrorStopsBeforeISCSIAttach pins that an iSCSI Attach fails with a
// distributed-lock error, and never reaches the iSCSI attach, when the lock cannot be built.
func TestAttach_ISCSILockForErrorStopsBeforeISCSIAttach(t *testing.T) {
	ctx := context.Background()
	nodeHelper := mockNodeHelpers.NewMockNodeHelper(gomock.NewController(t))
	core, _ := newTestCore(t, WithNodeHelper(nodeHelper))
	publishInfo := samplePublishInfo(ISCSI)

	nodeHelper.EXPECT().WriteTrackingInfo(ctx, "test-volume", gomock.Any()).Return(nil).Times(2)
	nodeHelper.EXPECT().LockFor(ctx, "test-volume", publishInfo).
		Return(nil, errors.New("lease API unavailable")).Times(1)

	err := core.Attach(ctx, "test-volume", AttachRequest{PublishInfo: publishInfo})

	require.Error(t, err, "a lock that cannot be built must fail the attach")
	assert.ErrorContains(t, err, "failed to create distributed lock for volume test-volume",
		"the error must name the volume whose lock failed")
	assert.ErrorContains(t, err, "lease API unavailable", "the error must carry the lock failure")
}

// TestAttach_DispatchesSMBAndNVMeAndRecordsHealedPublishInfo pins that Attach dispatches SMB and
// NVMe volumes to their protocol attach and that the final tracking write records the publish info
// as the attach left it (the NVMe driver reports the device path), not the info the request carried.
func TestAttach_DispatchesSMBAndNVMeAndRecordsHealedPublishInfo(t *testing.T) {
	const healedNVMeDevice = "/dev/nvme3n7"
	tests := []struct {
		name           string
		protocol       models.StorageProtocol
		setupMocks     func(ctx context.Context, mocks *testMocks, publishInfo *models.VolumePublishInfo)
		wantDevicePath func(original string) string
	}{
		{
			name:     "SMB",
			protocol: SMB,
			setupMocks: func(ctx context.Context, mocks *testMocks, publishInfo *models.VolumePublishInfo) {
				mocks.Mount.EXPECT().IsCompatible(ctx, publishInfo.FilesystemType).Return(nil).Times(1)
				mocks.Mount.EXPECT().AttachSMBVolume(ctx, "test-volume", publishInfo.GlobalMount,
					publishInfo.SMBADUser, publishInfo.SMBADPass, publishInfo).Return(nil).Times(1)
			},
			wantDevicePath: func(original string) string { return original },
		},
		{
			name:     "NVMe",
			protocol: NVMe,
			setupMocks: func(ctx context.Context, mocks *testMocks, publishInfo *models.VolumePublishInfo) {
				devices := models.BlockDeviceStack{{ID: publishInfo.NVMeNamespaceUUID, Type: models.BlockDeviceDisk, Name: "nvme3n7"}}
				mocks.NVMeDriver.EXPECT().Attach(ctx, "test-volume", gomock.Any()).Return(
					&models.VolumeAttachState{
						BlockAttachInfo: models.BlockAttachInfo{Devices: devices},
						DevicePath:      healedNVMeDevice,
					}, nil).Times(1)
			},
			wantDevicePath: func(string) string { return healedNVMeDevice },
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			core, mocks := newTestCore(t)
			publishInfo := samplePublishInfo(tt.protocol)
			originalDevicePath := publishInfo.DevicePath

			var written []string
			mocks.NodeHelper.EXPECT().WriteTrackingInfo(ctx, "test-volume", gomock.Any()).
				DoAndReturn(func(_ context.Context, _ string, ti *models.VolumeTrackingInfo) error {
					written = append(written, ti.DevicePath)
					return nil
				}).Times(2)
			tt.setupMocks(ctx, mocks, publishInfo)

			err := core.Attach(ctx, "test-volume", AttachRequest{PublishInfo: publishInfo})

			require.NoError(t, err, "a successful protocol attach must succeed")
			require.Len(t, written, 2, "Attach must write the tracking file before and after the protocol attach")
			assert.Equal(t, originalDevicePath, written[0], "the first write must record the requested publish info")
			assert.Equal(t, tt.wantDevicePath(originalDevicePath), written[1],
				"the final write must record the publish info as the protocol attach left it")
		})
	}
}

// TestAttachISCSIVolume_SessionLockTimeoutSkipsSelfHealingRegistration pins that a staged iSCSI
// volume is not added to the self-healing sessions when the session lock wait is exceeded, that the
// error is a MaxWaitExceeded error (so kubelet retries), and that the session lock is released.
func TestAttachISCSIVolume_SessionLockTimeoutSkipsSelfHealingRegistration(t *testing.T) {
	resetISCSISessionGlobals(t)
	ctx := context.Background()
	core, mocks := newTestCore(t)
	publishInfo := samplePublishInfo(ISCSI)

	mocks.ISCSI.EXPECT().AttachVolumeRetry(ctx, publishInfo, AttachISCSIVolumeTimeoutShort).
		Return(int64(0), nil).Times(1)
	mocks.ISCSI.EXPECT().EnsureVolumeFormattedAndMounted(
		ctx, publishInfo.InternalID, "", publishInfo, false, false,
	).DoAndReturn(func(context.Context, string, string, *models.VolumePublishInfo, bool, bool) error {
		// Staging has finished; only the self-healing registration lock wait is exceeded.
		sharedLocksNodeLockTimeout = -time.Nanosecond
		return nil
	}).Times(1)
	previous := sharedLocksNodeLockTimeout
	t.Cleanup(func() { sharedLocksNodeLockTimeout = previous })

	err := core.attachISCSIVolume(ctx, "test-volume", publishInfo, nil, distlock.NewNoopLock())

	assert.True(t, errors.IsMaxWaitExceededError(err), "an exceeded session lock wait must be a MaxWaitExceeded error")
	assert.True(t, publishedISCSISessions.IsEmpty(), "no session may be added without the session lock")
	assertSharedLockReleased(t, iSCSISelfHealingSessionLock)
}
