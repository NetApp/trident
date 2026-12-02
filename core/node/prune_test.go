// Copyright 2026 NetApp, Inc. All Rights Reserved.

package node

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	tridentconfig "github.com/netapp/trident/config"
	"github.com/netapp/trident/utils/errors"
	"github.com/netapp/trident/utils/models"
)

// This file's tests must not use t.Parallel(); see core_test.go for why.

// samplePruneRequest returns a minimal, valid PruneRequest for the Block protocol.
func samplePruneRequest(_ string) PruneRequest {
	return PruneRequest{
		Protocol: tridentconfig.Block,
		VolumeAccessInfo: models.VolumeAccessInfo{
			IscsiAccessInfo: models.IscsiAccessInfo{
				IscsiTargetIQN:    "iqn.1992-08.com.netapp:sn.test:vs.test",
				IscsiTargetPortal: "192.0.2.1:3260",
				IscsiPortals:      []string{"192.0.2.1:3260"},
				IscsiLunNumber:    0,
			},
		},
	}
}

func TestCore_Prune_EmptyVolumeID(t *testing.T) {
	core, _ := newTestCore(t)

	resp, err := core.Prune(context.Background(), "", PruneRequest{})
	assert.Nil(t, resp)
	require.Error(t, err)
	assert.True(t, errors.IsInvalidInputError(err))
}

func TestCore_Prune_NotReady_ReturnsErrorImmediately(t *testing.T) {
	core, _ := newUnbootstrappedTestCore(t)

	resp, err := core.Prune(context.Background(), "vol1", samplePruneRequest("vol1"))
	assert.Nil(t, resp)
	require.Error(t, err)
	assert.True(t, errors.IsNotReadyError(err))
}

func TestCore_Prune_VolumeLock(t *testing.T) {
	core, mocks := newTestCore(t)
	mocks.NodeHelper.EXPECT().ReadTrackingInfo(gomock.Any(), "vol1").
		Return(nil, errors.NotFoundError("not found")).AnyTimes()

	core.volumeLocks.Lock("vol1")

	done := make(chan struct{})
	go func() {
		_, _ = core.Prune(context.Background(), "vol1", PruneRequest{Protocol: tridentconfig.File})
		close(done)
	}()

	select {
	case <-done:
		t.Fatal("Prune proceeded before the volume lock was released")
	case <-time.After(50 * time.Millisecond):
	}

	core.volumeLocks.Unlock("vol1")

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Prune did not proceed after the volume lock was released")
	}
}

func TestCore_Prune_ReadTrackingInfoNotFound_ToleratedNotAnError(t *testing.T) {
	core, mocks := newTestCore(t)
	t.Cleanup(func() {
		publishedISCSISessions = models.NewISCSISessions()
	})
	req := samplePruneRequest("vol1")

	mocks.NodeHelper.EXPECT().ReadTrackingInfo(gomock.Any(), "vol1").
		Return(nil, errors.NotFoundError("not found"))
	attachInfo := &models.AttachmentInfo{
		VolumePublishInfo: &models.VolumePublishInfo{VolumeAccessInfo: req.VolumeAccessInfo},
	}
	mocks.ISCSI.EXPECT().PruneAttachmentRetry(gomock.Any(), gomock.Any(), gomock.Any()).Return(attachInfo, nil)
	mocks.ISCSI.EXPECT().RemovePortalsFromSession(gomock.Any(), gomock.Any(), gomock.Any())

	resp, err := core.Prune(context.Background(), "vol1", req)
	require.NoError(t, err)
	require.NotNil(t, resp)
}

func TestCore_Prune_ProtocolDispatch_File(t *testing.T) {
	core, mocks := newTestCore(t)
	req := samplePruneRequest("vol1")
	req.Protocol = tridentconfig.File

	mocks.NodeHelper.EXPECT().ReadTrackingInfo(gomock.Any(), "vol1").
		Return(nil, errors.NotFoundError("not found"))

	resp, err := core.Prune(context.Background(), "vol1", req)
	assert.Nil(t, resp)
	require.Error(t, err)
	assert.True(t, errors.IsTerminalReconciliationError(err))
	assert.Contains(t, err.Error(), "operation not supported")
}

func TestCore_Prune_ProtocolDispatch_Default(t *testing.T) {
	core, mocks := newTestCore(t)
	req := samplePruneRequest("vol1")
	req.Protocol = "unknown-protocol"

	mocks.NodeHelper.EXPECT().ReadTrackingInfo(gomock.Any(), "vol1").
		Return(nil, errors.NotFoundError("not found"))

	resp, err := core.Prune(context.Background(), "vol1", req)
	assert.Nil(t, resp)
	require.Error(t, err)
	assert.True(t, errors.IsTerminalReconciliationError(err))
	assert.Contains(t, err.Error(), "operation not supported")
}

func TestCore_Prune_Block_Success(t *testing.T) {
	core, mocks := newTestCore(t)
	t.Cleanup(func() {
		publishedISCSISessions = models.NewISCSISessions()
	})
	req := samplePruneRequest("vol1")

	mocks.NodeHelper.EXPECT().ReadTrackingInfo(gomock.Any(), "vol1").
		Return(sampleTrackingInfo(ISCSI), nil)
	attachInfo := &models.AttachmentInfo{
		VolumePublishInfo: &models.VolumePublishInfo{VolumeAccessInfo: req.VolumeAccessInfo},
	}
	mocks.ISCSI.EXPECT().PruneAttachmentRetry(gomock.Any(), gomock.Any(), gomock.Any()).Return(attachInfo, nil)
	mocks.ISCSI.EXPECT().RemovePortalsFromSession(gomock.Any(), gomock.Any(), gomock.Any())

	resp, err := core.Prune(context.Background(), "vol1", req)
	require.NoError(t, err)
	require.NotNil(t, resp)
	assert.Equal(t, "vol1", resp.VolumeName)
	assert.Equal(t, tridentconfig.Block, resp.Protocol)
	assert.Equal(t, req.VolumeAccessInfo, resp.VolumeAccessInfo)
}

func TestCore_Prune_NVMeSuccess(t *testing.T) {
	core, mocks := newTestCore(t)
	trackingInfo := sampleTrackingInfo(NVMe)
	trackingInfo.NVMeTargetIPs = []string{"192.0.2.10", "192.0.2.11"}
	req := PruneRequest{
		Protocol:         tridentconfig.Block,
		VolumeAccessInfo: trackingInfo.VolumePublishInfo.VolumeAccessInfo,
	}
	req.NVMeTargetIPs = []string{"192.0.2.11"}

	mocks.NodeHelper.EXPECT().ReadTrackingInfo(gomock.Any(), "vol1").Return(trackingInfo, nil)
	mocks.NVMeDriver.EXPECT().Prune(gomock.Any(), gomock.Any(), nvmeTargets(req.NVMeTargetIPs)).Return(nil)
	mocks.NodeHelper.EXPECT().UpdatePublishInfo(gomock.Any(), "vol1", gomock.Any()).Return(nil)

	resp, err := core.Prune(context.Background(), "vol1", req)

	require.NoError(t, err)
	require.NotNil(t, resp)
	assert.Equal(t, req.NVMeTargetIPs, resp.NVMeTargetIPs)
}

func TestCore_Prune_NVMeTargetIPsOnlyAppliesDesiredIPs(t *testing.T) {
	core, mocks := newTestCore(t)
	trackingInfo := sampleTrackingInfo(NVMe)
	trackingInfo.NVMeTargetIPs = []string{"192.0.2.10", "192.0.2.11"}
	trackingInfo.MountOptions = "discard"
	trackedNQN := trackingInfo.NVMeSubsystemNQN
	req := PruneRequest{Protocol: tridentconfig.Block}
	req.NVMeTargetIPs = []string{"192.0.2.11"}

	mocks.NodeHelper.EXPECT().ReadTrackingInfo(gomock.Any(), "vol1").Return(trackingInfo, nil)
	mocks.NVMeDriver.EXPECT().Prune(gomock.Any(), gomock.Any(), nvmeTargets(req.NVMeTargetIPs)).DoAndReturn(
		func(_ context.Context, state *models.VolumeAttachState, _ *models.PruneAttachmentRequest) error {
			assert.Equal(t, trackedNQN, state.NVMeSubsystemNQN)
			return nil
		})
	mocks.NodeHelper.EXPECT().UpdatePublishInfo(gomock.Any(), "vol1", gomock.Any()).DoAndReturn(
		func(_ context.Context, _ string, publishInfo *models.VolumePublishInfo) error {
			assert.Equal(t, trackedNQN, publishInfo.NVMeSubsystemNQN)
			assert.Equal(t, "discard", publishInfo.MountOptions)
			assert.Equal(t, []string{"192.0.2.11"}, publishInfo.NVMeTargetIPs)
			return nil
		})

	resp, err := core.Prune(context.Background(), "vol1", req)

	require.NoError(t, err)
	require.NotNil(t, resp)
}

func TestCore_Prune_NVMeTargetIPsOnlyIgnoresNonNVMeVolumes(t *testing.T) {
	tests := map[string]struct {
		trackingInfo *models.VolumeTrackingInfo
		trackingErr  error
	}{
		"iSCSI volume": {trackingInfo: sampleTrackingInfo(ISCSI)},
		"untracked":    {trackingErr: errors.NotFoundError("not found")},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			core, mocks := newTestCore(t)
			req := PruneRequest{Protocol: tridentconfig.Block}
			req.NVMeTargetIPs = []string{}

			mocks.NodeHelper.EXPECT().ReadTrackingInfo(gomock.Any(), "vol1").Return(tt.trackingInfo, tt.trackingErr)

			resp, err := core.Prune(context.Background(), "vol1", req)

			require.NoError(t, err)
			require.NotNil(t, resp)
			assert.Equal(t, "vol1", resp.VolumeName)
		})
	}
}

// The driver validates the request's NVMe identity, so the core hands it the request as sent.
func TestCore_Prune_NVMeIdentityMismatch(t *testing.T) {
	core, mocks := newTestCore(t)
	trackingInfo := sampleTrackingInfo(NVMe)
	req := PruneRequest{
		Protocol:         tridentconfig.Block,
		VolumeAccessInfo: trackingInfo.VolumePublishInfo.VolumeAccessInfo,
	}
	req.NVMeSubsystemNQN = "nqn.other"

	mocks.NodeHelper.EXPECT().ReadTrackingInfo(gomock.Any(), "vol1").Return(trackingInfo, nil)
	mocks.NVMeDriver.EXPECT().Prune(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, _ *models.VolumeAttachState, driverReq *models.PruneAttachmentRequest) error {
			assert.Equal(t, "nqn.other", driverReq.NVMeSubsystemNQN)
			return errors.TerminalReconciliationError("NVMe subsystem NQN mismatch")
		})

	resp, err := core.Prune(context.Background(), "vol1", req)

	assert.Nil(t, resp)
	assert.True(t, errors.IsTerminalReconciliationError(err))
}

func TestCore_Prune_NVMeDriverErrorSkipsRecording(t *testing.T) {
	core, mocks := newTestCore(t)
	trackingInfo := sampleTrackingInfo(NVMe)
	trackingInfo.NVMeTargetIPs = []string{"192.0.2.10"}
	req := PruneRequest{Protocol: tridentconfig.Block}
	req.NVMeTargetIPs = []string{"192.0.2.11"}

	mocks.NodeHelper.EXPECT().ReadTrackingInfo(gomock.Any(), "vol1").Return(trackingInfo, nil)
	mocks.NVMeDriver.EXPECT().Prune(gomock.Any(), gomock.Any(), nvmeTargets(req.NVMeTargetIPs)).
		Return(errors.New("nvme-cli failed"))

	resp, err := core.Prune(context.Background(), "vol1", req)

	require.Error(t, err)
	assert.Nil(t, resp)
}

func TestCore_Prune_NVMeEmptyTargetSnapshot(t *testing.T) {
	core, mocks := newTestCore(t)
	trackingInfo := sampleTrackingInfo(NVMe)
	trackingInfo.NVMeTargetIPs = []string{"192.0.2.10", "192.0.2.11"}
	req := PruneRequest{
		Protocol:         tridentconfig.Block,
		VolumeAccessInfo: trackingInfo.VolumePublishInfo.VolumeAccessInfo,
	}
	req.NVMeTargetIPs = []string{}

	mocks.NodeHelper.EXPECT().ReadTrackingInfo(gomock.Any(), "vol1").Return(trackingInfo, nil)
	mocks.NVMeDriver.EXPECT().Prune(gomock.Any(), gomock.Any(), nvmeTargets(req.NVMeTargetIPs)).Return(nil)
	mocks.NodeHelper.EXPECT().UpdatePublishInfo(gomock.Any(), "vol1", gomock.Any()).Return(nil)

	resp, err := core.Prune(context.Background(), "vol1", req)

	require.NoError(t, err)
	require.NotNil(t, resp)
	assert.Empty(t, resp.NVMeTargetIPs)
}

func TestPruneNVMeAttachment_NilPublishInfo(t *testing.T) {
	core, mocks := newTestCore(t)
	req := PruneRequest{Protocol: tridentconfig.Block}
	req.NVMeSubsystemNQN = "nqn.test"
	mocks.NodeHelper.EXPECT().ReadTrackingInfo(gomock.Any(), "vol1").Return(nil, errors.NotFoundError("not found"))

	resp, err := core.Prune(context.Background(), "vol1", req)
	assert.Nil(t, resp)
	require.Error(t, err)
	assert.True(t, errors.IsTerminalReconciliationError(err))
	assert.Contains(t, err.Error(), "NVMe tracking info not found")
}

func TestPruneISCSIAttachment_NilPublishInfo(t *testing.T) {
	core, _ := newTestCore(t)
	req := samplePruneRequest("vol1")

	resp, err := core.pruneISCSIAttachment(context.Background(), "vol1", req, nil)
	assert.Nil(t, resp)
	require.Error(t, err)
	assert.True(t, errors.IsTerminalReconciliationError(err))
	assert.Contains(t, err.Error(), "publish info is nil")
}

func TestPruneISCSIAttachment_TrackingInfoMismatch(t *testing.T) {
	tests := map[string]struct {
		mutateReq   func(req *PruneRequest)
		errContains string
	}{
		"lun number mismatch": {
			mutateReq:   func(req *PruneRequest) { req.IscsiLunNumber = 99 },
			errContains: "lun number mismatch",
		},
		"target IQN mismatch": {
			mutateReq:   func(req *PruneRequest) { req.IscsiTargetIQN = "iqn.other" },
			errContains: "target IQN mismatch",
		},
		"no portals specified": {
			mutateReq:   func(req *PruneRequest) { req.IscsiPortals = nil },
			errContains: "no portals specified",
		},
		"no target portal specified": {
			mutateReq:   func(req *PruneRequest) { req.IscsiTargetPortal = "" },
			errContains: "no target portal specified",
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			core, _ := newTestCore(t)
			req := samplePruneRequest("vol1")
			publishInfo := samplePublishInfo(ISCSI)
			tt.mutateReq(&req)

			resp, err := core.pruneISCSIAttachment(context.Background(), "vol1", req, publishInfo)
			assert.Nil(t, resp)
			require.Error(t, err)
			assert.True(t, errors.IsTerminalReconciliationError(err))
			assert.Contains(t, err.Error(), tt.errContains)
		})
	}
}

func TestPruneISCSIAttachment_PruneAttachmentRetryErrorPropagates(t *testing.T) {
	core, mocks := newTestCore(t)
	req := samplePruneRequest("vol1")
	publishInfo := samplePublishInfo(ISCSI)

	mocks.ISCSI.EXPECT().PruneAttachmentRetry(gomock.Any(), publishInfo, gomock.Any()).
		Return(nil, errors.New("prune retry failed"))

	resp, err := core.pruneISCSIAttachment(context.Background(), "vol1", req, publishInfo)
	assert.Nil(t, resp)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "prune retry failed")
}

func TestPruneISCSIAttachment_Success(t *testing.T) {
	core, mocks := newTestCore(t)
	t.Cleanup(func() {
		publishedISCSISessions = models.NewISCSISessions()
	})

	req := samplePruneRequest("vol1")
	publishInfo := samplePublishInfo(ISCSI)

	attachInfo := &models.AttachmentInfo{
		VolumePublishInfo: &models.VolumePublishInfo{VolumeAccessInfo: publishInfo.VolumeAccessInfo},
	}
	mocks.ISCSI.EXPECT().PruneAttachmentRetry(gomock.Any(), publishInfo, gomock.Any()).Return(attachInfo, nil)
	mocks.ISCSI.EXPECT().RemovePortalsFromSession(gomock.Any(), attachInfo.VolumePublishInfo, gomock.Any())

	resp, err := core.pruneISCSIAttachment(context.Background(), "vol1", req, publishInfo)
	require.NoError(t, err)
	require.NotNil(t, resp)
	assert.Equal(t, "vol1", resp.VolumeName)
	assert.Equal(t, tridentconfig.Block, resp.Protocol)
	assert.Equal(t, req.VolumeAccessInfo, resp.VolumeAccessInfo)
}

// TestCore_Prune_UnreadableTrackingInfoContinuesWithRequest pins that a prune whose tracking file
// cannot be read still prunes the iSCSI attachment described by the request, so obsolete paths are
// removed even though stale self-healing sessions may remain.
func TestCore_Prune_UnreadableTrackingInfoContinuesWithRequest(t *testing.T) {
	ctx := context.Background()
	core, mocks := newTestCore(t)
	resetISCSISessionGlobals(t)
	req := samplePruneRequest("vol1")
	attachInfo := &models.AttachmentInfo{VolumePublishInfo: &models.VolumePublishInfo{
		VolumeAccessInfo: models.VolumeAccessInfo{IscsiAccessInfo: models.IscsiAccessInfo{
			IscsiTargetIQN: req.IscsiTargetIQN, IscsiPortals: []string{"192.0.2.9:3260"},
		}},
	}}

	mocks.NodeHelper.EXPECT().ReadTrackingInfo(ctx, "vol1").Return(nil, errors.New("tracking file is corrupt")).Times(1)
	mocks.ISCSI.EXPECT().PruneAttachmentRetry(ctx, &models.VolumePublishInfo{VolumeAccessInfo: req.VolumeAccessInfo},
		PruneAttachmentTimeoutShort).Return(attachInfo, nil).Times(1)
	mocks.ISCSI.EXPECT().RemovePortalsFromSession(ctx, attachInfo.VolumePublishInfo, publishedISCSISessions).Times(1)

	resp, err := core.Prune(ctx, "vol1", req)

	require.NoError(t, err, "an unreadable tracking file must not fail the prune")
	require.NotNil(t, resp, "a successful prune must return a response")
	assert.Equal(t, req.VolumeAccessInfo, resp.VolumeAccessInfo, "the response must echo the retained access info")
}

// TestCore_Prune_NVMeErrorPaths pins that an NVMe prune rejects a request that names an NVMe identity
// but has no tracked NVMe attachment as terminal, and that a failed driver prune or a failed
// tracking update is returned unchanged without returning a response.
func TestCore_Prune_NVMeErrorPaths(t *testing.T) {
	pruneErr := errors.New("nvme disconnect failed")
	updateErr := errors.New("tracking file is read-only")
	tests := []struct {
		name         string
		trackingInfo func() *models.VolumeTrackingInfo
		trackingErr  error
		setupMocks   func(mocks *testMocks)
		assertErr    assert.ErrorAssertionFunc
	}{
		{
			name:         "no tracked attachment for an identified request",
			trackingInfo: func() *models.VolumeTrackingInfo { return nil },
			trackingErr:  errors.NotFoundError("not found"),
			setupMocks:   func(*testMocks) {},
			assertErr:    assertTerminalReconciliationError("NVMe tracking info not found"),
		},
		{
			name:         "tracked attachment is not NVMe",
			trackingInfo: func() *models.VolumeTrackingInfo { return sampleTrackingInfo(ISCSI) },
			setupMocks:   func(*testMocks) {},
			assertErr:    assertTerminalReconciliationError("NVMe tracking info not found"),
		},
		{
			name:         "driver prune fails",
			trackingInfo: func() *models.VolumeTrackingInfo { return sampleTrackingInfo(NVMe) },
			setupMocks: func(mocks *testMocks) {
				mocks.NVMeDriver.EXPECT().Prune(gomock.Any(), gomock.Any(), gomock.Any()).Return(pruneErr).Times(1)
			},
			assertErr: errorIs(pruneErr),
		},
		{
			name:         "tracking update fails",
			trackingInfo: func() *models.VolumeTrackingInfo { return sampleTrackingInfo(NVMe) },
			setupMocks: func(mocks *testMocks) {
				mocks.NVMeDriver.EXPECT().Prune(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).Times(1)
				mocks.NodeHelper.EXPECT().UpdatePublishInfo(gomock.Any(), "vol1", gomock.Any()).Return(updateErr).Times(1)
			},
			assertErr: errorIs(updateErr),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			core, mocks := newTestCore(t)
			req := PruneRequest{Protocol: tridentconfig.Block, VolumeAccessInfo: samplePublishInfo(NVMe).VolumeAccessInfo}
			req.NVMeTargetIPs = []string{"192.0.2.11"}
			mocks.NodeHelper.EXPECT().ReadTrackingInfo(gomock.Any(), "vol1").Return(tt.trackingInfo(), tt.trackingErr).Times(1)
			tt.setupMocks(mocks)

			resp, err := core.Prune(context.Background(), "vol1", req)

			tt.assertErr(t, err, "the NVMe prune must fail with the documented error")
			assert.Nil(t, resp, "a failed prune must not return a response")
		})
	}
}

// TestPruneISCSIAttachment_StopsOnLimiterOrSessionLockWait pins that an iSCSI prune returns the
// limiter's rejection, or MaxWaitExceeded when the session lock wait is exceeded, before pruning
// any path.
func TestPruneISCSIAttachment_StopsOnLimiterOrSessionLockWait(t *testing.T) {
	admissionErr := errors.New("prune limiter rejected the request")
	tests := []struct {
		name      string
		setup     func(ctx context.Context, t *testing.T, core *Core)
		assertErr assert.ErrorAssertionFunc
	}{
		{
			name: "limiter rejects the prune",
			setup: func(ctx context.Context, t *testing.T, core *Core) {
				withRejectingLimiter(t, core, ctx, pruneISCSIAttachmentKey, admissionErr)
			},
			assertErr: errorIs(admissionErr),
		},
		{
			name:  "session lock wait exceeded",
			setup: func(_ context.Context, t *testing.T, _ *Core) { withExpiredSharedLockTimeout(t) },
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.True(t, errors.IsMaxWaitExceededError(err), "the lock wait must be a MaxWaitExceeded error")
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			core, _ := newTestCore(t)
			tt.setup(ctx, t, core)

			resp, err := core.pruneISCSIAttachment(ctx, "vol1", samplePruneRequest("vol1"), samplePublishInfo(ISCSI))

			tt.assertErr(t, err, "the iSCSI prune must fail with the documented error")
			assert.Nil(t, resp, "a failed prune must not return a response")
			assertSharedLockReleased(t, iSCSISelfHealingSessionLock)
		})
	}
}
