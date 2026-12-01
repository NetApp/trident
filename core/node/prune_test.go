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
	"github.com/netapp/trident/utils/nvme"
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
	mocks.NVMe.EXPECT().GetNVMeSubsystem(gomock.Any(), trackingInfo.NVMeSubsystemNQN).
		Return(&nvme.NVMeSubsystem{}, nil)
	mocks.NodeHelper.EXPECT().UpdatePublishInfo(gomock.Any(), "vol1", gomock.Any()).Return(nil)
	mocks.NVMe.EXPECT().AddPublishedNVMeSession(&publishedNVMeSessions, gomock.Any())

	resp, err := core.Prune(context.Background(), "vol1", req)

	require.NoError(t, err)
	require.NotNil(t, resp)
	assert.Equal(t, req.NVMeTargetIPs, resp.NVMeTargetIPs)
}

// Prune publishes a session for the subsystem, so it must hold the subsystem's operation lock; see
// publishedNVMeSessions.
func TestCore_Prune_NVMeHoldsSubsystemLock(t *testing.T) {
	core, mocks := newTestCore(t)
	trackingInfo := sampleTrackingInfo(NVMe)
	trackingInfo.NVMeTargetIPs = []string{"192.0.2.10", "192.0.2.11"}
	nqn := trackingInfo.NVMeSubsystemNQN
	req := PruneRequest{
		Protocol:         tridentconfig.Block,
		VolumeAccessInfo: trackingInfo.VolumePublishInfo.VolumeAccessInfo,
	}
	req.NVMeTargetIPs = []string{"192.0.2.11"}

	mocks.NodeHelper.EXPECT().ReadTrackingInfo(gomock.Any(), "vol1").Return(trackingInfo, nil)
	mocks.NVMe.EXPECT().GetNVMeSubsystem(gomock.Any(), nqn).
		DoAndReturn(func(context.Context, string) (*nvme.NVMeSubsystem, error) {
			assertNVMeSubsystemLockHeld(t, nqn)
			return &nvme.NVMeSubsystem{}, nil
		})
	mocks.NodeHelper.EXPECT().UpdatePublishInfo(gomock.Any(), "vol1", gomock.Any()).Return(nil)
	mocks.NVMe.EXPECT().AddPublishedNVMeSession(&publishedNVMeSessions, gomock.Any()).
		Do(func(*nvme.NVMeSessions, *models.VolumePublishInfo) {
			assertNVMeSubsystemLockHeld(t, nqn)
		})

	_, err := core.Prune(context.Background(), "vol1", req)

	require.NoError(t, err)
}

// The session lock is global, so prune holds it only for the session edit. The host work, a sysfs scan and an
// `nvme disconnect` per pruned path, runs under the subsystem lock alone.
func TestCore_Prune_NVMeHoldsSessionLockOnlyForTheSessionEdit(t *testing.T) {
	withCleanPublishedNVMeSessions(t)
	core, mocks := newTestCore(t)
	trackingInfo := sampleTrackingInfo(NVMe)
	trackingInfo.NVMeTargetIPs = []string{"192.0.2.10", "192.0.2.11"}
	nqn := trackingInfo.NVMeSubsystemNQN
	req := PruneRequest{
		Protocol:         tridentconfig.Block,
		VolumeAccessInfo: trackingInfo.VolumePublishInfo.VolumeAccessInfo,
	}
	req.NVMeTargetIPs = []string{"192.0.2.11"}

	mocks.NodeHelper.EXPECT().ReadTrackingInfo(gomock.Any(), "vol1").Return(trackingInfo, nil)
	mocks.NVMe.EXPECT().GetNVMeSubsystem(gomock.Any(), nqn).
		DoAndReturn(func(context.Context, string) (*nvme.NVMeSubsystem, error) {
			assertNVMeSubsystemLockHeld(t, nqn)
			assertNVMeSessionLockFree(t)
			return &nvme.NVMeSubsystem{}, nil
		})
	mocks.NodeHelper.EXPECT().UpdatePublishInfo(gomock.Any(), "vol1", gomock.Any()).
		DoAndReturn(func(context.Context, string, *models.VolumePublishInfo) error {
			assertNVMeSubsystemLockHeld(t, nqn)
			assertNVMeSessionLockFree(t)
			return nil
		})
	mocks.NVMe.EXPECT().AddPublishedNVMeSession(&publishedNVMeSessions, gomock.Any()).
		Do(func(*nvme.NVMeSessions, *models.VolumePublishInfo) {
			assertNVMeSubsystemLockHeld(t, nqn)
			assertNVMeSessionLockHeld(t)
		})

	_, err := core.Prune(context.Background(), "vol1", req)

	require.NoError(t, err)
}

// If the session lock cannot be taken once the paths are pruned, the session is left as it was. The prune is
// repeated by its caller, and pruning again changes nothing.
func TestCore_Prune_NVMeSessionLockTimeoutAfterPruningLeavesSessionUnchanged(t *testing.T) {
	withCleanPublishedNVMeSessions(t)
	core, mocks := newTestCore(t)
	trackingInfo := sampleTrackingInfo(NVMe)
	trackingInfo.NVMeTargetIPs = []string{"192.0.2.10", "192.0.2.11"}
	req := PruneRequest{
		Protocol:         tridentconfig.Block,
		VolumeAccessInfo: trackingInfo.VolumePublishInfo.VolumeAccessInfo,
	}
	req.NVMeTargetIPs = []string{"192.0.2.11"}

	useShortNodeLockTimeout(t)
	// Only the session lock is contended, so the subsystem lock and the host work succeed.
	holdLock(t, nvmeSelfHealingSessionLock, nodeLockHoldTime)

	mocks.NodeHelper.EXPECT().ReadTrackingInfo(gomock.Any(), "vol1").Return(trackingInfo, nil)
	mocks.NVMe.EXPECT().GetNVMeSubsystem(gomock.Any(), trackingInfo.NVMeSubsystemNQN).Return(&nvme.NVMeSubsystem{}, nil)
	mocks.NodeHelper.EXPECT().UpdatePublishInfo(gomock.Any(), "vol1", gomock.Any()).Return(nil)
	// AddPublishedNVMeSession is not expected: the session is not edited without its lock.

	resp, err := core.Prune(context.Background(), "vol1", req)

	assert.Nil(t, resp)
	require.Error(t, err)
	assert.True(t, errors.IsMaxWaitExceededError(err))
	assert.True(t, publishedNVMeSessions.IsEmpty())
	assert.True(t, lockAcquiredWithin(nvmeSubsystemOperationLockID(trackingInfo.NVMeSubsystemNQN), 2*time.Second),
		"the subsystem lock leaked")
}

func TestCore_Prune_NVMeSubsystemLockTimeoutLeavesSessionsUnchanged(t *testing.T) {
	withCleanPublishedNVMeSessions(t)
	core, mocks := newTestCore(t)
	trackingInfo := sampleTrackingInfo(NVMe)
	trackingInfo.NVMeTargetIPs = []string{"192.0.2.10", "192.0.2.11"}
	req := PruneRequest{
		Protocol:         tridentconfig.Block,
		VolumeAccessInfo: trackingInfo.VolumePublishInfo.VolumeAccessInfo,
	}
	req.NVMeTargetIPs = []string{"192.0.2.11"}

	useShortNodeLockTimeout(t)
	// Only the subsystem lock is contended, so the failure proves that prune takes it.
	holdLock(t, nvmeSubsystemOperationLockID(trackingInfo.NVMeSubsystemNQN), nodeLockHoldTime)

	// Only the tracking info is read: no path is pruned, nothing is recorded and no session is published.
	mocks.NodeHelper.EXPECT().ReadTrackingInfo(gomock.Any(), "vol1").Return(trackingInfo, nil)

	resp, err := core.Prune(context.Background(), "vol1", req)

	assert.Nil(t, resp)
	require.Error(t, err)
	assert.True(t, errors.IsMaxWaitExceededError(err))
	assert.True(t, publishedNVMeSessions.IsEmpty())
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
	mocks.NVMe.EXPECT().GetNVMeSubsystem(gomock.Any(), trackedNQN).Return(&nvme.NVMeSubsystem{}, nil)
	mocks.NodeHelper.EXPECT().UpdatePublishInfo(gomock.Any(), "vol1", gomock.Any()).DoAndReturn(
		func(_ context.Context, _ string, publishInfo *models.VolumePublishInfo) error {
			assert.Equal(t, trackedNQN, publishInfo.NVMeSubsystemNQN)
			assert.Equal(t, "discard", publishInfo.MountOptions)
			assert.Equal(t, []string{"192.0.2.11"}, publishInfo.NVMeTargetIPs)
			return nil
		})
	mocks.NVMe.EXPECT().AddPublishedNVMeSession(&publishedNVMeSessions, gomock.Any())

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

func TestCore_Prune_NVMeIdentityMismatch(t *testing.T) {
	tests := map[string]struct {
		mutateReq   func(req *PruneRequest)
		errContains string
	}{
		"subsystem NQN mismatch": {
			mutateReq:   func(req *PruneRequest) { req.NVMeSubsystemNQN = "nqn.other" },
			errContains: "NVMe subsystem NQN mismatch",
		},
		"namespace UUID mismatch": {
			mutateReq:   func(req *PruneRequest) { req.NVMeNamespaceUUID = "ffffffff-ffff-ffff-ffff-ffffffffffff" },
			errContains: "NVMe namespace UUID mismatch",
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			core, mocks := newTestCore(t)
			trackingInfo := sampleTrackingInfo(NVMe)
			req := PruneRequest{
				Protocol:         tridentconfig.Block,
				VolumeAccessInfo: trackingInfo.VolumePublishInfo.VolumeAccessInfo,
			}
			tt.mutateReq(&req)

			mocks.NodeHelper.EXPECT().ReadTrackingInfo(gomock.Any(), "vol1").Return(trackingInfo, nil)

			resp, err := core.Prune(context.Background(), "vol1", req)
			assert.Nil(t, resp)
			require.Error(t, err)
			assert.True(t, errors.IsTerminalReconciliationError(err))
			assert.Contains(t, err.Error(), tt.errContains)
		})
	}
}

func TestCore_Prune_NVMeSubsystemNotFoundRecordsDesiredTargets(t *testing.T) {
	core, mocks := newTestCore(t)
	trackingInfo := sampleTrackingInfo(NVMe)
	trackingInfo.NVMeTargetIPs = []string{"192.0.2.10"}
	req := PruneRequest{Protocol: tridentconfig.Block}
	req.NVMeTargetIPs = []string{"192.0.2.11"}

	mocks.NodeHelper.EXPECT().ReadTrackingInfo(gomock.Any(), "vol1").Return(trackingInfo, nil)
	mocks.NVMe.EXPECT().GetNVMeSubsystem(gomock.Any(), trackingInfo.NVMeSubsystemNQN).
		Return(nil, errors.NotFoundError("no subsystem paths found"))
	mocks.NodeHelper.EXPECT().UpdatePublishInfo(gomock.Any(), "vol1", gomock.Any()).DoAndReturn(
		func(_ context.Context, _ string, publishInfo *models.VolumePublishInfo) error {
			assert.Equal(t, trackingInfo.NVMeSubsystemNQN, publishInfo.NVMeSubsystemNQN)
			assert.Equal(t, []string{"192.0.2.11"}, publishInfo.NVMeTargetIPs)
			return nil
		})
	mocks.NVMe.EXPECT().AddPublishedNVMeSession(&publishedNVMeSessions, gomock.Any())

	resp, err := core.Prune(context.Background(), "vol1", req)

	require.NoError(t, err)
	require.NotNil(t, resp)
	assert.Equal(t, req.NVMeTargetIPs, resp.NVMeTargetIPs)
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
	mocks.NVMe.EXPECT().GetNVMeSubsystem(gomock.Any(), trackingInfo.NVMeSubsystemNQN).
		Return(&nvme.NVMeSubsystem{}, nil)
	mocks.NodeHelper.EXPECT().UpdatePublishInfo(gomock.Any(), "vol1", gomock.Any()).Return(nil)
	mocks.NVMe.EXPECT().AddPublishedNVMeSession(&publishedNVMeSessions, gomock.Any())

	resp, err := core.Prune(context.Background(), "vol1", req)

	require.NoError(t, err)
	require.NotNil(t, resp)
	assert.Empty(t, resp.NVMeTargetIPs)
}

func TestPruneNVMeAttachment_NilPublishInfo(t *testing.T) {
	core, _ := newTestCore(t)
	req := PruneRequest{Protocol: tridentconfig.Block}
	req.NVMeSubsystemNQN = "nqn.test"

	resp, err := core.pruneNVMeAttachment(context.Background(), "vol1", req, nil)
	assert.Nil(t, resp)
	require.Error(t, err)
	assert.True(t, errors.IsTerminalReconciliationError(err))
	assert.Contains(t, err.Error(), "NVMe tracking info not found")
}

func TestPruneNVMeAttachment_TrackingInfoMismatch(t *testing.T) {
	tests := map[string]struct {
		mutateReq   func(req *PruneRequest)
		errContains string
	}{
		"subsystem NQN mismatch": {
			mutateReq:   func(req *PruneRequest) { req.NVMeSubsystemNQN = "nqn.other" },
			errContains: "NVMe subsystem NQN mismatch",
		},
		"namespace UUID mismatch": {
			mutateReq:   func(req *PruneRequest) { req.NVMeNamespaceUUID = "ffffffff-ffff-ffff-ffff-ffffffffffff" },
			errContains: "NVMe namespace UUID mismatch",
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			core, _ := newTestCore(t)
			publishInfo := samplePublishInfo(NVMe)
			trackedNQN := publishInfo.NVMeSubsystemNQN
			trackedUUID := publishInfo.NVMeNamespaceUUID
			req := PruneRequest{
				Protocol:         tridentconfig.Block,
				VolumeAccessInfo: publishInfo.VolumeAccessInfo,
			}
			tt.mutateReq(&req)

			resp, err := core.pruneNVMeAttachment(context.Background(), "vol1", req, publishInfo)
			assert.Nil(t, resp)
			require.Error(t, err)
			assert.True(t, errors.IsTerminalReconciliationError(err))
			assert.Contains(t, err.Error(), tt.errContains)
			assert.Equal(t, trackedNQN, publishInfo.NVMeSubsystemNQN)
			assert.Equal(t, trackedUUID, publishInfo.NVMeNamespaceUUID)
		})
	}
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
