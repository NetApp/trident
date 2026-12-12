// Copyright 2026 NetApp, Inc. All Rights Reserved.

package node

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/netapp/trident/mocks/mock_utils/mock_iscsi"
	"github.com/netapp/trident/pkg/host/storage"
	"github.com/netapp/trident/utils/errors"
	"github.com/netapp/trident/utils/iscsi"
	"github.com/netapp/trident/utils/models"
)

// This file's tests must not use t.Parallel(); see core_test.go for why.

// resetISCSISessionGlobals resets the package-level published/current iSCSI session maps to
// fresh, empty instances, both immediately and via t.Cleanup, so tests that seed session state
// don't leak into sibling tests (in this file or others in the package).
func resetISCSISessionGlobals(t *testing.T) {
	t.Helper()
	publishedISCSISessions = models.NewISCSISessions()
	currentISCSISessions = models.NewISCSISessions()
	t.Cleanup(func() {
		publishedISCSISessions = models.NewISCSISessions()
		currentISCSISessions = models.NewISCSISessions()
	})
}

// seedPublishedISCSISessionForPortal resets publishedISCSISessions to a fresh map containing a
// single portal/LUN/volume mapping, for tests that exercise selfHealingRectifySession.
func seedPublishedISCSISessionForPortal(t *testing.T, portal, iqn string, lun int32, volID string) {
	t.Helper()
	resetISCSISessionGlobals(t)
	require.NoError(t, publishedISCSISessions.AddPortal(portal, models.PortalInfo{ISCSITargetIQN: iqn}))
	require.NoError(t, publishedISCSISessions.AddLUNToPortal(portal, models.LUNData{LUN: lun, VolID: volID}))
}

func TestPopulatePublishedSessions_NoTrackingFiles(t *testing.T) {
	core, _ := newTestCore(t)
	resetISCSISessionGlobals(t)

	// The tracking directory is empty, so no NodeHelper/iSCSI/NVMe calls are expected.
	assert.NotPanics(t, func() { core.populatePublishedSessions(context.Background()) })
}

// TestPopulatePublishedSessions_WithTrackingFiles pins that populatePublishedSessions adds an iSCSI
// session or registers the NVMe volume for each readable tracking file and skips unreadable or empty ones.
func TestPopulatePublishedSessions_WithTrackingFiles(t *testing.T) {
	const iscsiVol, nvmeVol, errVol, emptyVol = "pvc-iscsi", "pvc-nvme", "pvc-read-error", "pvc-empty"

	core, mocks := newTestCore(t)
	resetISCSISessionGlobals(t)
	seedTrackingFiles(t, iscsiVol+".json", nvmeVol+".json", errVol+".json", emptyVol+".json")

	iscsiInfo := &models.VolumeTrackingInfo{VolumePublishInfo: *samplePublishInfo(ISCSI)}
	nvmeInfo := &models.VolumeTrackingInfo{VolumePublishInfo: *samplePublishInfo(NVMe)}
	mocks.NodeHelper.EXPECT().ReadTrackingInfo(gomock.Any(), iscsiVol).Return(iscsiInfo, nil).Times(1)
	mocks.NodeHelper.EXPECT().ReadTrackingInfo(gomock.Any(), nvmeVol).Return(nvmeInfo, nil).Times(1)
	mocks.NodeHelper.EXPECT().ReadTrackingInfo(gomock.Any(), errVol).
		Return(nil, errors.New("read failed")).Times(1)
	mocks.NodeHelper.EXPECT().ReadTrackingInfo(gomock.Any(), emptyVol).Return(nil, nil).Times(1)

	var addedISCSIVolumes []string
	var iscsiSessionSource any
	var registeredNVMeVolumes []string
	mocks.ISCSI.EXPECT().AddSession(gomock.Any(), publishedISCSISessions, &iscsiInfo.VolumePublishInfo,
		iscsiVol, "", models.NotInvalid).
		Do(func(ctx context.Context, _ *models.ISCSISessions, _ *models.VolumePublishInfo, volID, _ string,
			_ models.PortalInvalid,
		) {
			addedISCSIVolumes = append(addedISCSIVolumes, volID)
			iscsiSessionSource = ctx.Value(iscsi.SessionInfoSource)
		}).Times(1)
	mocks.NVMeDriver.EXPECT().Store(gomock.Any(), nvmeVol, nvmeInfo).
		Do(func(_ context.Context, volID string, _ *models.VolumeTrackingInfo) {
			registeredNVMeVolumes = append(registeredNVMeVolumes, volID)
		}).Times(1)

	core.populatePublishedSessions(context.Background())

	assert.Equal(t, []string{iscsiVol}, addedISCSIVolumes,
		"only the iSCSI tracking file must be added as an iSCSI session; unreadable and empty files are skipped")
	assert.Equal(t, iscsi.SessionSourceTrackingInfo, iscsiSessionSource,
		"iSCSI sessions rebuilt at startup must be tagged as sourced from tracking info")
	assert.Equal(t, []string{nvmeVol}, registeredNVMeVolumes,
		"only the NVMe tracking file's volume must be registered with the NVMe driver")
}

func TestStartStopISCSISelfHealingThread_Disabled(t *testing.T) {
	core, _ := newTestCore(t, WithISCSISelfHealingInterval(0))

	core.startISCSISelfHealingThread(context.Background())
	assert.Nil(t, core.iSCSISelfHealingTicker)
	assert.Nil(t, core.iSCSISelfHealingChannel)

	assert.NotPanics(t, func() { core.stopISCSISelfHealingThread(context.Background()) })
}

func TestStartStopISCSISelfHealingThread_Enabled(t *testing.T) {
	core, _ := newTestCore(t, WithISCSISelfHealingInterval(1*time.Second))
	resetISCSISessionGlobals(t)

	core.startISCSISelfHealingThread(context.Background())
	require.NotNil(t, core.iSCSISelfHealingTicker)
	require.NotNil(t, core.iSCSISelfHealingChannel)

	// Stop immediately, well before the 1s tick fires, so no self-healing sweep (and thus no
	// mock calls) is triggered by the background goroutine.
	assert.NotPanics(t, func() { core.stopISCSISelfHealingThread(context.Background()) })
}

func TestStartSelfHealing_StartsNVMeDriver(t *testing.T) {
	core, mocks := newTestCore(t, WithNVMeSelfHealingInterval(10*time.Second))

	mocks.NVMeDriver.EXPECT().Start(
		gomock.Any(), &storage.HealConfig{Interval: 10 * time.Second, Delay: 5 * time.Second},
	).Return(nil)

	core.startSelfHealing(context.Background())
}

func TestStartSelfHealing_NVMeDriverStartErrorIsNonFatal(t *testing.T) {
	core, mocks := newTestCore(t)

	mocks.NVMeDriver.EXPECT().Start(gomock.Any(), gomock.Any()).Return(errors.New("start boom"))

	assert.NotPanics(t, func() { core.startSelfHealing(context.Background()) })
}

func TestStopSelfHealing_StopsNVMeDriver(t *testing.T) {
	core, mocks := newTestCore(t)

	mocks.NVMeDriver.EXPECT().Stop()

	assert.NotPanics(t, func() { core.stopSelfHealing(context.Background()) })
}

func TestPerformISCSISelfHealing_EmptyPublishedSessions(t *testing.T) {
	core, _ := newTestCore(t)
	resetISCSISessionGlobals(t)

	// No mocks are set up: publishedISCSISessions.IsEmpty() must short-circuit before any
	// iscsi.PreChecks/PopulateCurrentSessions call, otherwise gomock's strict controller fails
	// the test for an unexpected call.
	core.performISCSISelfHealing(context.Background())
}

func TestPerformISCSISelfHealing_NonEmpty_CallsExpectedSequence(t *testing.T) {
	core, mocks := newTestCore(t)
	resetISCSISessionGlobals(t)
	require.NoError(t, publishedISCSISessions.AddPortal("192.0.2.20:3260", models.PortalInfo{ISCSITargetIQN: "iqn.test"}))

	mocks.ISCSI.EXPECT().PreChecks(gomock.Any()).Return(nil)
	mocks.ISCSI.EXPECT().PopulateCurrentSessions(gomock.Any(), gomock.Any()).Return(nil)
	mocks.ISCSI.EXPECT().InspectAllISCSISessions(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		Return([]string{}, []string{})

	core.performISCSISelfHealing(context.Background())
}

func TestPerformISCSISelfHealing_PopulateCurrentSessionsError_ReturnsEarly(t *testing.T) {
	core, mocks := newTestCore(t)
	resetISCSISessionGlobals(t)
	require.NoError(t, publishedISCSISessions.AddPortal("192.0.2.21:3260", models.PortalInfo{ISCSITargetIQN: "iqn.test"}))

	mocks.ISCSI.EXPECT().PreChecks(gomock.Any()).Return(nil)
	mocks.ISCSI.EXPECT().PopulateCurrentSessions(gomock.Any(), gomock.Any()).Return(errors.New("populate boom"))
	// No InspectAllISCSISessions expectation: the strict mock fails the test if it is called.

	core.performISCSISelfHealing(context.Background())
}

func TestFixISCSISessions_NoPortals(t *testing.T) {
	core, _ := newTestCore(t)
	assert.NotPanics(t, func() {
		core.fixISCSISessions(context.Background(), nil, "stale", time.Now().Add(time.Second))
	})
}

func TestSelfHealingRectifySession_PortalNotFound(t *testing.T) {
	core, _ := newTestCore(t)
	resetISCSISessionGlobals(t)

	err := core.selfHealingRectifySession(context.Background(), "10.0.0.1:3260", models.Scan)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to get publish info for session on portal")
}

func TestSelfHealingRectifySession_LogoutLoginScan_NotAccessible(t *testing.T) {
	core, mocks := newTestCore(t)
	portal := "192.0.2.10:3260"
	seedPublishedISCSISessionForPortal(t, portal, "iqn.test", 0, "vol1")

	mocks.ISCSI.EXPECT().IsPortalAccessible(gomock.Any(), portal).Return(false, errors.New("unreachable"))
	// No Logout expectation: it must not be called when the portal is inaccessible.

	err := core.selfHealingRectifySession(context.Background(), portal, models.LogoutLoginScan)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cannot safely log out")
}

func TestSelfHealingRectifySession_LogoutLoginScan_LogoutFails(t *testing.T) {
	core, mocks := newTestCore(t)
	portal := "192.0.2.14:3260"
	seedPublishedISCSISessionForPortal(t, portal, "iqn.test", 0, "vol1")

	mocks.ISCSI.EXPECT().IsPortalAccessible(gomock.Any(), portal).Return(true, nil)
	mocks.ISCSI.EXPECT().Logout(gomock.Any(), "iqn.test", portal).Return(errors.New("logout boom"))

	err := core.selfHealingRectifySession(context.Background(), portal, models.LogoutLoginScan)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "error while logging out of target")
}

func TestSelfHealingRectifySession_LogoutLoginScan_AccessibleThenLoginFails(t *testing.T) {
	core, mocks := newTestCore(t)
	portal := "192.0.2.15:3260"
	seedPublishedISCSISessionForPortal(t, portal, "iqn.test", 0, "vol1")

	mocks.ISCSI.EXPECT().IsPortalAccessible(gomock.Any(), portal).Return(true, nil)
	mocks.ISCSI.EXPECT().Logout(gomock.Any(), "iqn.test", portal).Return(nil)
	mocks.ISCSI.EXPECT().AttachVolumeRetry(gomock.Any(), gomock.Any(), gomock.Any()).
		Return(int64(0), errors.New("login boom"))

	err := core.selfHealingRectifySession(context.Background(), portal, models.LogoutLoginScan)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to login to the target")
}

func TestSelfHealingRectifySession_LoginScan_AttachFails(t *testing.T) {
	core, mocks := newTestCore(t)
	portal := "192.0.2.16:3260"
	seedPublishedISCSISessionForPortal(t, portal, "iqn.test", 0, "vol1")

	// No IsPortalAccessible/Logout expectations: the LoginScan action must not log out.
	mocks.ISCSI.EXPECT().AttachVolumeRetry(gomock.Any(), gomock.Any(), gomock.Any()).
		Return(int64(0), errors.New("login boom"))

	err := core.selfHealingRectifySession(context.Background(), portal, models.LoginScan)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to login to the target")
}

func TestSelfHealingRectifySession_LoginScan_LoginSucceeds_ReachesScan(t *testing.T) {
	core, mocks := newTestCore(t)
	portal := "192.0.2.17:3260"
	seedPublishedISCSISessionForPortal(t, portal, "iqn.test", 0, "vol1")

	mocks.ISCSI.EXPECT().AttachVolumeRetry(gomock.Any(), gomock.Any(), gomock.Any()).Return(int64(0), nil)
	mocks.NodeHelper.EXPECT().ListVolumeTrackingInfo(gomock.Any()).
		Return(map[string]*models.VolumeTrackingInfo{}, nil)

	// LoginScan falls through into the Scan case, which calls the package-level
	// iscsi.InitiateScanForLuns function directly (not through an interface Core can mock).
	// In this sandbox there is no real /sys/class/scsi_host, so the scan itself fails; we can
	// only assert that login succeeded and the Scan branch was reached (a returned error,
	// rather than a panic), not that scanning itself succeeds. See final summary.
	err := core.selfHealingRectifySession(context.Background(), portal, models.LoginScan)
	assert.Error(t, err)
}

func TestSelfHealingRectifySession_NoLUNForPortal(t *testing.T) {
	core, _ := newTestCore(t)
	portal := "192.0.2.18:3260"
	resetISCSISessionGlobals(t)
	require.NoError(t, publishedISCSISessions.AddPortal(portal, models.PortalInfo{ISCSITargetIQN: "iqn.test"}))

	err := core.selfHealingRectifySession(context.Background(), portal, models.LoginScan)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to get volume ID for lun ID")
}

func TestSelfHealingRectifySession_DefaultAction(t *testing.T) {
	core, _ := newTestCore(t)
	portal := "192.0.2.19:3260"
	seedPublishedISCSISessionForPortal(t, portal, "iqn.test", 0, "vol1")

	err := core.selfHealingRectifySession(context.Background(), portal, models.NoAction)
	assert.NoError(t, err)
}

func TestDeprecatedIgroupInUse_NoTrackingInfo(t *testing.T) {
	core, mocks := newTestCore(t)
	mocks.NodeHelper.EXPECT().ListVolumeTrackingInfo(gomock.Any()).
		Return(map[string]*models.VolumeTrackingInfo{}, nil)

	assert.False(t, core.deprecatedIgroupInUse(context.Background()))
}

func TestDeprecatedIgroupInUse_DeprecatedIgroupDetected(t *testing.T) {
	core, mocks := newTestCore(t)
	ti := sampleTrackingInfo(ISCSI)
	ti.IscsiIgroup = "not-a-per-node-igroup"
	mocks.NodeHelper.EXPECT().ListVolumeTrackingInfo(gomock.Any()).
		Return(map[string]*models.VolumeTrackingInfo{"vol1": ti}, nil)

	assert.True(t, core.deprecatedIgroupInUse(context.Background()))
}

func TestUpdateCHAPInfoForSessions_NilPublishedSessions(t *testing.T) {
	core, _ := newTestCore(t)
	assert.NoError(t, core.updateCHAPInfoForSessions(context.Background(), nil, models.NewISCSISessions()))
}

func TestUpdateCHAPInfoForSessions_NilCurrentSessions(t *testing.T) {
	core, _ := newTestCore(t)
	assert.NoError(t, core.updateCHAPInfoForSessions(context.Background(), models.NewISCSISessions(), nil))
}

func TestUpdateCHAPInfoForSessions_NonCHAPSessionSkipped(t *testing.T) {
	core, _ := newTestCore(t)
	published := models.NewISCSISessions()
	require.NoError(t, published.AddPortal("192.0.2.40:3260", models.PortalInfo{ISCSITargetIQN: "iqn.test"}))
	current := models.NewISCSISessions()

	// No controller.GetChap expectation: a non-CHAP portal must be skipped entirely.
	err := core.updateCHAPInfoForSessions(context.Background(), published, current)
	assert.NoError(t, err)
}

func TestUpdateCHAPInfoForSessions_CHAPSession_Success(t *testing.T) {
	core, mocks := newTestCore(t)
	published := models.NewISCSISessions()
	portal := "192.0.2.41:3260"
	require.NoError(t, published.AddPortal(portal, models.PortalInfo{
		ISCSITargetIQN: "iqn.test",
		Credentials:    models.IscsiChapInfo{UseCHAP: true},
	}))
	require.NoError(t, published.AddLUNToPortal(portal, models.LUNData{LUN: 0, VolID: "vol1"}))
	current := models.NewISCSISessions()

	mocks.Controller.MockChapClient.EXPECT().GetChap(gomock.Any(), "vol1", "test-node").
		Return(&models.IscsiChapInfo{UseCHAP: true, IscsiUsername: "updated"}, nil)

	err := core.updateCHAPInfoForSessions(context.Background(), published, current)
	assert.NoError(t, err)

	portalInfo, ierr := published.PortalInfo(portal)
	require.NoError(t, ierr)
	assert.Equal(t, "updated", portalInfo.Credentials.IscsiUsername)
}

func TestUpdateCHAPInfoForSessions_GetChapFailure_AccumulatesButContinues(t *testing.T) {
	core, mocks := newTestCore(t)
	published := models.NewISCSISessions()

	portalBad := "192.0.2.42:3260"
	require.NoError(t, published.AddPortal(portalBad, models.PortalInfo{
		ISCSITargetIQN: "iqn.bad",
		Credentials:    models.IscsiChapInfo{UseCHAP: true},
	}))
	require.NoError(t, published.AddLUNToPortal(portalBad, models.LUNData{LUN: 0, VolID: "vol-bad"}))

	portalGood := "192.0.2.43:3260"
	require.NoError(t, published.AddPortal(portalGood, models.PortalInfo{
		ISCSITargetIQN: "iqn.good",
		Credentials:    models.IscsiChapInfo{UseCHAP: true},
	}))
	require.NoError(t, published.AddLUNToPortal(portalGood, models.LUNData{LUN: 0, VolID: "vol-good"}))

	current := models.NewISCSISessions()

	mocks.Controller.MockChapClient.EXPECT().GetChap(gomock.Any(), "vol-bad", "test-node").
		Return(nil, errors.New("chap lookup failed"))
	mocks.Controller.MockChapClient.EXPECT().GetChap(gomock.Any(), "vol-good", "test-node").
		Return(&models.IscsiChapInfo{UseCHAP: true, IscsiUsername: "updated"}, nil)

	err := core.updateCHAPInfoForSessions(context.Background(), published, current)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "chap lookup failed")

	// The good portal must still have been processed despite the bad portal's failure.
	portalInfo, ierr := published.PortalInfo(portalGood)
	require.NoError(t, ierr)
	assert.Equal(t, "updated", portalInfo.Credentials.IscsiUsername)
}

func TestPublicationReconciliation_Disabled_NoOp(t *testing.T) {
	core, _ := newTestCore(t)

	core.startPublicationReconciliation(context.Background())
	assert.Nil(t, core.nodePublicationTimer)
	assert.Nil(t, core.stopNodePublicationLoop)

	assert.NotPanics(t, func() { core.stopPublicationReconciliation(context.Background()) })
}

func TestPublicationReconciliation_Enabled_StartStop(t *testing.T) {
	core, _ := newTestCore(t, WithEnableForceDetach(true))

	core.startPublicationReconciliation(context.Background())
	require.NotNil(t, core.nodePublicationTimer)
	require.NotNil(t, core.stopNodePublicationLoop)

	// defaultNodeReconciliationPeriod is 1 minute, so stopping immediately avoids racing a real
	// tick (and thus avoids needing to mock reconcileNodePublicationState's dependencies here).
	assert.NotPanics(t, func() { core.stopPublicationReconciliation(context.Background()) })
}

func TestReconcileNodePublicationState_GetNodeErrorPropagates(t *testing.T) {
	core, mocks := newTestCore(t)
	core.nodePublicationTimer = time.NewTimer(time.Hour)
	t.Cleanup(func() { core.nodePublicationTimer.Stop() })

	mocks.Controller.MockClient.EXPECT().GetNodeCleanupStatus(gomock.Any(), "test-node").
		Return(models.NodePublicationState(""), errors.New("get node boom"))

	err := core.reconcileNodePublicationState(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "get node boom")
}

func TestReconcileNodePublicationState_NodeClean_NoCleanupCalled(t *testing.T) {
	core, mocks := newTestCore(t)
	core.nodePublicationTimer = time.NewTimer(time.Hour)
	t.Cleanup(func() { core.nodePublicationTimer.Stop() })

	mocks.Controller.MockClient.EXPECT().GetNodeCleanupStatus(gomock.Any(), "test-node").
		Return(models.NodeClean, nil)
	// No GetDesiredPublications/ListVolumeTrackingInfo expectations: performNodeCleanup
	// must not run when the node is already clean.

	err := core.reconcileNodePublicationState(context.Background())
	assert.NoError(t, err)
}

func TestReconcileNodePublicationState_Cleanable_CallsCleanupAndUpdate(t *testing.T) {
	core, mocks := newTestCore(t)
	core.nodePublicationTimer = time.NewTimer(time.Hour)
	t.Cleanup(func() { core.nodePublicationTimer.Stop() })

	mocks.Controller.MockClient.EXPECT().GetNodeCleanupStatus(gomock.Any(), "test-node").
		Return(models.NodeCleanable, nil)
	mocks.Controller.MockClient.EXPECT().GetDesiredPublications(gomock.Any(), "test-node").
		Return(nil, nil)
	mocks.NodeHelper.EXPECT().ListVolumeTrackingInfo(gomock.Any()).
		Return(map[string]*models.VolumeTrackingInfo{}, nil)
	mocks.Controller.MockClient.EXPECT().MarkNodeCleanupComplete(gomock.Any(), "test-node").Return(nil)

	err := core.reconcileNodePublicationState(context.Background())
	assert.NoError(t, err)
}

// discoverStalePublications

func TestDiscoverDesiredPublicationState_ControllerError(t *testing.T) {
	core, mocks := newTestCore(t)
	mocks.Controller.MockClient.EXPECT().GetDesiredPublications(gomock.Any(), "test-node").
		Return(nil, errors.New("controller boom"))

	_, err := core.discoverDesiredPublicationState(context.Background())
	assert.ErrorContains(t, err, "controller boom")
}

func TestDiscoverDesiredPublicationState_Success(t *testing.T) {
	core, mocks := newTestCore(t)
	mocks.Controller.MockClient.EXPECT().GetDesiredPublications(gomock.Any(), "test-node").
		Return(map[string]*models.VolumePublicationExternal{
			"vol1": {VolumeName: "vol1"},
			"vol2": {VolumeName: "vol2"},
		}, nil)

	state, err := core.discoverDesiredPublicationState(context.Background())
	require.NoError(t, err)
	assert.Len(t, state, 2)
	assert.Contains(t, state, "vol1")
	assert.Contains(t, state, "vol2")
}

func TestDiscoverActualPublicationState_NonNotFoundErrorPropagates(t *testing.T) {
	core, mocks := newTestCore(t)
	mocks.NodeHelper.EXPECT().ListVolumeTrackingInfo(gomock.Any()).Return(nil, errors.New("disk boom"))

	_, err := core.discoverActualPublicationState(context.Background())
	assert.ErrorContains(t, err, "disk boom")
}

func TestDiscoverActualPublicationState_NotFoundTolerated(t *testing.T) {
	core, mocks := newTestCore(t)
	mocks.NodeHelper.EXPECT().ListVolumeTrackingInfo(gomock.Any()).
		Return(nil, errors.NotFoundError("no tracking files"))

	state, err := core.discoverActualPublicationState(context.Background())
	require.NoError(t, err)
	assert.Nil(t, state)
}

func TestDiscoverStalePublications_DeltaComputation(t *testing.T) {
	core, _ := newTestCore(t)

	actual := map[string]*models.VolumeTrackingInfo{
		"vol-published": sampleTrackingInfo(NFS),
		"vol-stale":     sampleTrackingInfo(NFS),
	}
	desired := map[string]*models.VolumePublicationExternal{
		"vol-published": {VolumeName: "vol-published"},
	}

	stale := core.discoverStalePublications(context.Background(), actual, desired)
	assert.Len(t, stale, 1)
	assert.Contains(t, stale, "vol-stale")
	assert.NotContains(t, stale, "vol-published")
}

func TestPerformNodeCleanup_DesiredStateErrorWrapped(t *testing.T) {
	core, mocks := newTestCore(t)
	mocks.NodeHelper.EXPECT().ListVolumeTrackingInfo(gomock.Any()).
		Return(map[string]*models.VolumeTrackingInfo{}, nil)
	mocks.Controller.MockClient.EXPECT().GetDesiredPublications(gomock.Any(), "test-node").
		Return(nil, errors.New("controller boom"))

	err := core.performNodeCleanup(context.Background())
	require.Error(t, err)
	assert.True(t, errors.IsReconcileFailedError(err))
}

func TestPerformNodeCleanup_ActualStateErrorWrapped(t *testing.T) {
	core, mocks := newTestCore(t)
	// The desired state is not read when the actual state cannot be.
	mocks.NodeHelper.EXPECT().ListVolumeTrackingInfo(gomock.Any()).Return(nil, errors.New("disk boom"))

	err := core.performNodeCleanup(context.Background())
	require.Error(t, err)
	assert.True(t, errors.IsReconcileFailedError(err))
}

func TestPerformNodeCleanup_ReadsActualStateBeforeDesiredState(t *testing.T) {
	core, mocks := newTestCore(t)

	gomock.InOrder(
		mocks.NodeHelper.EXPECT().ListVolumeTrackingInfo(gomock.Any()).
			Return(map[string]*models.VolumeTrackingInfo{"vol1": sampleTrackingInfo(NFS)}, nil),
		mocks.Controller.MockClient.EXPECT().GetDesiredPublications(gomock.Any(), "test-node").
			Return(map[string]*models.VolumePublicationExternal{"vol1": {VolumeName: "vol1"}}, nil),
	)

	err := core.performNodeCleanup(context.Background())
	assert.NoError(t, err)
}

func TestPerformNodeCleanup_NoStalePublications_NoCleanupCalled(t *testing.T) {
	core, mocks := newTestCore(t)
	mocks.Controller.MockClient.EXPECT().GetDesiredPublications(gomock.Any(), "test-node").
		Return(nil, nil)
	mocks.NodeHelper.EXPECT().ListVolumeTrackingInfo(gomock.Any()).
		Return(map[string]*models.VolumeTrackingInfo{}, nil)

	err := core.performNodeCleanup(context.Background())
	assert.NoError(t, err)
}

func TestPerformNodeCleanup_StalePublicationCleaned(t *testing.T) {
	core, mocks := newTestCore(t)

	trackingInfo := sampleTrackingInfo(NFS)
	// The desired state is read once to find stale candidates and again to confirm them before cleanup.
	mocks.Controller.MockClient.EXPECT().GetDesiredPublications(gomock.Any(), "test-node").
		Return(nil, nil).Times(2)
	mocks.NodeHelper.EXPECT().ListVolumeTrackingInfo(gomock.Any()).
		Return(map[string]*models.VolumeTrackingInfo{"vol1": trackingInfo}, nil)
	mocks.NodeHelper.EXPECT().ReadTrackingInfo(gomock.Any(), "vol1").Return(sampleTrackingInfo(NFS), nil)
	mocks.NodeHelper.EXPECT().DeleteTrackingInfo(gomock.Any(), "vol1").Return(nil)

	err := core.performNodeCleanup(context.Background())
	assert.NoError(t, err)
}

func TestPerformNodeCleanup_PublicationAppearsOnReread_NotDetached(t *testing.T) {
	core, mocks := newTestCore(t)

	gomock.InOrder(
		mocks.Controller.MockClient.EXPECT().GetDesiredPublications(gomock.Any(), "test-node").
			Return(nil, nil),
		mocks.Controller.MockClient.EXPECT().GetDesiredPublications(gomock.Any(), "test-node").
			Return(map[string]*models.VolumePublicationExternal{"vol1": {VolumeName: "vol1"}}, nil),
	)
	mocks.NodeHelper.EXPECT().ListVolumeTrackingInfo(gomock.Any()).
		Return(map[string]*models.VolumeTrackingInfo{"vol1": sampleTrackingInfo(NFS)}, nil)
	// No tracking-file reads, unmounts, or detach: the volume is not stale once its publication is visible.

	err := core.performNodeCleanup(context.Background())
	assert.NoError(t, err)
}

func TestPerformNodeCleanup_OnlyConfirmedStaleVolumesCleaned(t *testing.T) {
	core, mocks := newTestCore(t)

	// One read finds the candidates; each candidate is then re-read under its volume lock.
	gomock.InOrder(
		mocks.Controller.MockClient.EXPECT().GetDesiredPublications(gomock.Any(), "test-node").
			Return(nil, nil),
		mocks.Controller.MockClient.EXPECT().GetDesiredPublications(gomock.Any(), "test-node").
			Return(map[string]*models.VolumePublicationExternal{"vol-live": {VolumeName: "vol-live"}}, nil).
			Times(2),
	)
	mocks.NodeHelper.EXPECT().ListVolumeTrackingInfo(gomock.Any()).Return(map[string]*models.VolumeTrackingInfo{
		"vol-live":  sampleTrackingInfo(NFS),
		"vol-stale": sampleTrackingInfo(NFS),
	}, nil)
	mocks.NodeHelper.EXPECT().ReadTrackingInfo(gomock.Any(), "vol-stale").Return(sampleTrackingInfo(NFS), nil)
	mocks.NodeHelper.EXPECT().DeleteTrackingInfo(gomock.Any(), "vol-stale").Return(nil)

	err := core.performNodeCleanup(context.Background())
	assert.NoError(t, err)
}

func TestPerformNodeCleanup_RereadErrorLeavesVolumesAttached(t *testing.T) {
	core, mocks := newTestCore(t)

	gomock.InOrder(
		mocks.Controller.MockClient.EXPECT().GetDesiredPublications(gomock.Any(), "test-node").
			Return(nil, nil),
		mocks.Controller.MockClient.EXPECT().GetDesiredPublications(gomock.Any(), "test-node").
			Return(nil, errors.New("controller boom")),
	)
	mocks.NodeHelper.EXPECT().ListVolumeTrackingInfo(gomock.Any()).
		Return(map[string]*models.VolumeTrackingInfo{"vol1": sampleTrackingInfo(NFS)}, nil)
	// No tracking-file reads or detach: an unreadable desired state must never trigger cleanup.

	err := core.performNodeCleanup(context.Background())
	require.Error(t, err)
	assert.True(t, errors.IsReconcileFailedError(err))
}

//
// TestCleanStalePublications_ErrorFromOneVolumeIsNotSwallowed below reproduces (and, after the
// fix in heal.go, verifies the correction of) a real bug: cleanStalePublications's forceDetach
// closure set the OUTER "err" variable on failure but then unconditionally "return nil" itself.
// Because "err = multierr.Combine(err, forceDetach())" evaluates its first argument ("err")
// BEFORE calling forceDetach() (Go evaluates call arguments left-to-right), the freshly-set
// error was always immediately clobbered by that same assignment, so cleanStalePublications
// always returned nil even when a stale volume failed to force-detach.

func TestCleanStalePublications_HappyPath_NoPublishedPaths(t *testing.T) {
	core, mocks := newTestCore(t)

	stale := map[string]*models.VolumeTrackingInfo{"vol1": sampleTrackingInfo(NFS)}

	mocks.Controller.MockClient.EXPECT().GetDesiredPublications(gomock.Any(), "test-node").Return(nil, nil)
	mocks.NodeHelper.EXPECT().ReadTrackingInfo(gomock.Any(), "vol1").Return(sampleTrackingInfo(NFS), nil)
	mocks.NodeHelper.EXPECT().DeleteTrackingInfo(gomock.Any(), "vol1").Return(nil)

	err := core.cleanStalePublications(context.Background(), stale)
	assert.NoError(t, err)
}

func TestCleanStalePublications_MultipleStaleVolumes_AllSucceed(t *testing.T) {
	core, mocks := newTestCore(t)

	stale := map[string]*models.VolumeTrackingInfo{
		"vol-a": sampleTrackingInfo(NFS),
		"vol-b": sampleTrackingInfo(NFS),
	}

	mocks.Controller.MockClient.EXPECT().GetDesiredPublications(gomock.Any(), "test-node").Return(nil, nil).Times(2)
	mocks.NodeHelper.EXPECT().ReadTrackingInfo(gomock.Any(), "vol-a").Return(sampleTrackingInfo(NFS), nil)
	mocks.NodeHelper.EXPECT().DeleteTrackingInfo(gomock.Any(), "vol-a").Return(nil)
	mocks.NodeHelper.EXPECT().ReadTrackingInfo(gomock.Any(), "vol-b").Return(sampleTrackingInfo(NFS), nil)
	mocks.NodeHelper.EXPECT().DeleteTrackingInfo(gomock.Any(), "vol-b").Return(nil)

	err := core.cleanStalePublications(context.Background(), stale)
	assert.NoError(t, err)
}

func TestCleanStalePublications_ErrorFromOneVolumeIsNotSwallowed(t *testing.T) {
	core, mocks := newTestCore(t)

	stale := map[string]*models.VolumeTrackingInfo{
		"vol-good": sampleTrackingInfo(NFS),
		"vol-bad":  sampleTrackingInfo(NFS),
	}

	mocks.Controller.MockClient.EXPECT().GetDesiredPublications(gomock.Any(), "test-node").Return(nil, nil).Times(2)
	mocks.NodeHelper.EXPECT().ReadTrackingInfo(gomock.Any(), "vol-good").Return(sampleTrackingInfo(NFS), nil)
	mocks.NodeHelper.EXPECT().DeleteTrackingInfo(gomock.Any(), "vol-good").Return(nil)
	mocks.NodeHelper.EXPECT().ReadTrackingInfo(gomock.Any(), "vol-bad").Return(sampleTrackingInfo(NFS), nil)
	mocks.NodeHelper.EXPECT().DeleteTrackingInfo(gomock.Any(), "vol-bad").
		Return(errors.New("delete failed for vol-bad"))

	err := core.cleanStalePublications(context.Background(), stale)
	require.Error(t, err, "cleanStalePublications must surface a force-detach failure for at least one stale volume")
	assert.Contains(t, err.Error(), "delete failed for vol-bad")
}

func TestCleanStalePublications_PublishedPathsAreUnpublishedFirst(t *testing.T) {
	core, mocks := newTestCore(t)

	const targetPath = "/var/lib/kubelet/pods/pod1/volumes/vol1"
	ti := sampleTrackingInfo(NFS)
	ti.PublishedPaths = map[string]struct{}{targetPath: {}}
	stale := map[string]*models.VolumeTrackingInfo{"vol1": ti}

	mocks.Controller.MockClient.EXPECT().GetDesiredPublications(gomock.Any(), "test-node").Return(nil, nil)
	mocks.OsUtils.EXPECT().IsLikelyDir(targetPath).Return(true, nil)
	mocks.Mount.EXPECT().IsLikelyNotMountPoint(gomock.Any(), targetPath).Return(true, nil)
	mocks.OsUtils.EXPECT().DeleteResourceAtPath(gomock.Any(), targetPath).Return(nil)
	mocks.NodeHelper.EXPECT().RemovePublishedPath(gomock.Any(), "vol1", targetPath).Return(nil)

	mocks.NodeHelper.EXPECT().ReadTrackingInfo(gomock.Any(), "vol1").Return(sampleTrackingInfo(NFS), nil)
	mocks.NodeHelper.EXPECT().DeleteTrackingInfo(gomock.Any(), "vol1").Return(nil)

	err := core.cleanStalePublications(context.Background(), stale)
	assert.NoError(t, err)
}

func TestCleanStalePublications_PublicationAppearsUnderLock_NotDetached(t *testing.T) {
	core, mocks := newTestCore(t)

	stale := map[string]*models.VolumeTrackingInfo{"vol1": sampleTrackingInfo(NFS)}
	mocks.Controller.MockClient.EXPECT().GetDesiredPublications(gomock.Any(), "test-node").
		Return(map[string]*models.VolumePublicationExternal{"vol1": {VolumeName: "vol1"}}, nil)
	// No unmounts, tracking-file reads, or detach: the publication is visible once the lock is held.

	err := core.cleanStalePublications(context.Background(), stale)
	assert.NoError(t, err)
}

func TestCleanStalePublications_RecheckErrorLeavesVolumeAttached(t *testing.T) {
	core, mocks := newTestCore(t)

	stale := map[string]*models.VolumeTrackingInfo{"vol1": sampleTrackingInfo(NFS)}
	mocks.Controller.MockClient.EXPECT().GetDesiredPublications(gomock.Any(), "test-node").
		Return(nil, errors.New("controller boom"))

	err := core.cleanStalePublications(context.Background(), stale)
	require.Error(t, err)
}

// Kubelet still considers a force-detached volume staged, so once the volume is published to the node again it
// repeats only NodePublishVolume. That Mount must stage the volume and mount what the new stage attached.
func TestCleanStalePublications_RepublishedVolumeIsRestagedByMount(t *testing.T) {
	ctx := context.Background()
	core, mocks := newTestCore(t)
	store := useTrackingStore(mocks)

	const stagingPath = "/var/lib/kubelet/plugins/kubernetes.io/csi/volumeDevices/staging/pv1"
	staged := sampleTrackingInfo(NVMe)
	staged.GlobalMount = stagingPath
	staged.Devices = models.BlockDeviceStack{{ID: staged.NVMeNamespaceUUID, Type: models.BlockDeviceDisk, Name: "nvme0n1"}}
	store["vol1"] = staged

	gomock.InOrder(
		mocks.Controller.MockClient.EXPECT().GetDesiredPublications(gomock.Any(), "test-node").Return(nil, nil),
		mocks.Controller.MockClient.EXPECT().GetDesiredPublications(gomock.Any(), "test-node").
			Return(map[string]*models.VolumePublicationExternal{"vol1": {VolumeName: "vol1"}}, nil),
	)
	mocks.NVMeDriver.EXPECT().Detach(gomock.Any(), "vol1", gomock.Any(), gomock.Any()).Return(nil)

	require.NoError(t, core.cleanStalePublications(ctx, map[string]*models.VolumeTrackingInfo{"vol1": staged}))
	require.NotContains(t, store, "vol1", "force detach must remove the tracking info")

	restaged := models.BlockDeviceStack{{ID: staged.NVMeNamespaceUUID, Type: models.BlockDeviceDisk, Name: "nvme1n1"}}
	mocks.NVMeDriver.EXPECT().Attach(gomock.Any(), "vol1", gomock.Any()).Return(&models.VolumeAttachState{
		BlockAttachInfo: models.BlockAttachInfo{Devices: restaged},
		DevicePath:      "/dev/nvme1n1",
	}, nil)
	mocks.NVMeDriver.EXPECT().Mount(gomock.Any(), "vol1", gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, _ string, state *models.VolumeAttachState, _ *models.VolumeMountSpec) error {
			assert.Equal(t, restaged, state.Devices, "publish must mount the device stack the restage attached")
			return nil
		})
	mocks.NodeHelper.EXPECT().AddPublishedPath(gomock.Any(), "vol1", "/target").Return(nil)

	publishInfo := samplePublishInfo(NVMe)
	publishInfo.GlobalMount = stagingPath
	err := core.Mount(ctx, "vol1", MountRequest{TargetPath: "/target", Restage: &AttachRequest{PublishInfo: publishInfo}})
	require.NoError(t, err)
	require.Contains(t, store, "vol1", "the restage must write tracking info")
	assert.Equal(t, stagingPath, store["vol1"].GlobalMount)
}

func TestUpdateNodePublicationState_NotCleanable_NoOp(t *testing.T) {
	core, _ := newTestCore(t)

	assert.NoError(t, core.updateNodePublicationState(context.Background(), models.NodeDirty))
}

func TestUpdateNodePublicationState_Cleanable_CallsUpdateNode(t *testing.T) {
	core, mocks := newTestCore(t)

	mocks.Controller.MockClient.EXPECT().MarkNodeCleanupComplete(gomock.Any(), "test-node").Return(nil)

	assert.NoError(t, core.updateNodePublicationState(context.Background(), models.NodeCleanable))
}

func TestUpdateNodePublicationState_Cleanable_ErrorPropagates(t *testing.T) {
	core, mocks := newTestCore(t)

	mocks.Controller.MockClient.EXPECT().MarkNodeCleanupComplete(gomock.Any(), "test-node").
		Return(errors.New("update boom"))

	err := core.updateNodePublicationState(context.Background(), models.NodeCleanable)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "update boom")
}

// withMockedLegacyIscsiUtils swaps the utils/iscsi package's IscsiUtils, which iscsi.InitiateScanForLuns
// uses to discover the SCSI addresses to scan, for a mock for the duration of a test.
func withMockedLegacyIscsiUtils(t *testing.T) *mock_iscsi.MockIscsiReconcileUtils {
	t.Helper()
	previous := iscsi.IscsiUtils
	t.Cleanup(func() { iscsi.IscsiUtils = previous })
	m := mock_iscsi.NewMockIscsiReconcileUtils(gomock.NewController(t))
	iscsi.IscsiUtils = m
	return m
}

// withNodeOperationsWaiting makes the iSCSI self-healing sweep sees waiting node operations, the
// condition under which it preempts itself once its runtime is exceeded.
func withNodeOperationsWaiting(t *testing.T) {
	t.Helper()
	iSCSINodeOperationWaitingCount.Add(1)
	t.Cleanup(func() {
		iSCSINodeOperationWaitingCount.Add(-1)
	})
}

// waitForSignal fails the test when signal is not closed within a bounded wait.
func waitForSignal(t *testing.T, signal <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-signal:
	case <-time.After(5 * time.Second):
		require.Failf(t, "timed out", "%s did not happen", what)
	}
}

// TestStartISCSISelfHealingThread_RunsHealCycleOnTick pins that the iSCSI self-healing thread runs
// a heal cycle on its ticker, with the published sessions it was given.
func TestStartISCSISelfHealingThread_RunsHealCycleOnTick(t *testing.T) {
	core, mocks := newTestCore(t, WithISCSISelfHealingInterval(time.Millisecond))
	seedPublishedISCSISessionForPortal(t, "192.0.2.60:3260", "iqn.test", 0, "vol1")
	ran := make(chan struct{})

	// The thread's context is created by its goroutine, hence gomock.Any().
	mocks.ISCSI.EXPECT().PreChecks(gomock.Any()).DoAndReturn(func(context.Context) error {
		// Stop further ticks so the cycle runs exactly once.
		core.iSCSISelfHealingTicker.Stop()
		close(ran)
		return errors.New("iscsid is not running")
	}).Times(1)

	core.startISCSISelfHealingThread(context.Background())
	t.Cleanup(func() { core.stopISCSISelfHealingThread(context.Background()) })

	waitForSignal(t, ran, "an iSCSI heal cycle on the first tick")
	assert.Equal(t, time.Duration(1.5*float64(time.Millisecond)), core.iSCSISelfHealingWaitTime,
		"a wait time below the interval must be raised to 1.5 intervals")
}

// TestPerformISCSISelfHealing_CycleGuards pins that an iSCSI heal cycle stops without remediation
// when the session lock wait is exceeded, when the pre-checks fail, or when it panics (and always
// releases both self-healing locks), and that a failed remediation reset or CHAP refresh is only
// logged and the cycle goes on to inspect the sessions.
func TestPerformISCSISelfHealing_CycleGuards(t *testing.T) {
	const portal = "192.0.2.61"
	tests := []struct {
		name       string
		setup      func(t *testing.T)
		setupMocks func(mocks *testMocks)
	}{
		{
			name:       "session lock wait exceeded",
			setup:      withExpiredSharedLockTimeout,
			setupMocks: func(*testMocks) {},
		},
		{
			name: "pre-checks fail",
			setupMocks: func(mocks *testMocks) {
				mocks.ISCSI.EXPECT().PreChecks(context.Background()).Return(errors.New("iscsid is not running")).Times(1)
			},
		},
		{
			name: "panic is recovered",
			setupMocks: func(mocks *testMocks) {
				mocks.ISCSI.EXPECT().PreChecks(context.Background()).DoAndReturn(func(context.Context) error {
					panic("iscsiadm output could not be parsed")
				}).Times(1)
			},
		},
		{
			name: "remediation reset failure is only logged",
			setup: func(t *testing.T) {
				// A blank portal key cannot be looked up, so resetting its remediation fails.
				publishedISCSISessions.Info[" "] = &models.ISCSISessionData{}
			},
			setupMocks: func(mocks *testMocks) {
				mocks.ISCSI.EXPECT().PreChecks(context.Background()).Return(nil).Times(1)
				mocks.ISCSI.EXPECT().PopulateCurrentSessions(context.Background(), gomock.Any()).Return(nil).Times(1)
				mocks.ISCSI.EXPECT().InspectAllISCSISessions(context.Background(), publishedISCSISessions, gomock.Any(),
					time.Duration(0)).Return(nil, nil).Times(1)
			},
		},
		{
			name: "CHAP refresh failure is only logged",
			setup: func(t *testing.T) {
				publishedISCSISessions.Info[portal].PortalInfo.Credentials = models.IscsiChapInfo{UseCHAP: true}
			},
			setupMocks: func(mocks *testMocks) {
				mocks.ISCSI.EXPECT().PreChecks(context.Background()).Return(nil).Times(1)
				mocks.ISCSI.EXPECT().PopulateCurrentSessions(context.Background(), gomock.Any()).Return(nil).Times(1)
				mocks.Controller.MockChapClient.EXPECT().GetChap(gomock.Any(), "vol1", "test-node").
					Return(nil, errors.New("controller unavailable")).Times(1)
				mocks.ISCSI.EXPECT().InspectAllISCSISessions(context.Background(), publishedISCSISessions, gomock.Any(),
					time.Duration(0)).Return(nil, nil).Times(1)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			core, mocks := newTestCore(t)
			seedPublishedISCSISessionForPortal(t, portal+":3260", "iqn.test", 0, "vol1")
			if tt.setup != nil {
				tt.setup(t)
			}
			tt.setupMocks(mocks)

			assert.NotPanics(t, func() { core.performISCSISelfHealing(context.Background()) },
				"a heal cycle must never panic out of the self-healing thread")

			assertSharedLockReleased(t, iSCSISelfHealingSessionLock)
			assert.True(t, iSCSISelfHealingLock.TryLock(), "the iSCSI self-healing lock must be released")
			iSCSISelfHealingLock.Unlock()
		})
	}
}

// TestFixISCSISessions_RemediatesEachPortal pins that every portal handed to the sweep is
// remediated with its recorded action and stamped with an access time, that only a successful
// remediation clears the portal's stale mark (a failed one keeps it so the next sweep retries),
// and that the sweep stops before any portal once it is over time while node operations wait.
func TestFixISCSISessions_RemediatesEachPortal(t *testing.T) {
	const healthy, failing = "192.0.2.62", "192.0.2.63"
	staleSince := time.Now().Add(-time.Hour)
	tests := []struct {
		name          string
		waiting       bool
		stopAt        time.Time
		setupMocks    func(mocks *testMocks, legacyUtils *mock_iscsi.MockIscsiReconcileUtils)
		wantProcessed bool
	}{
		{
			name:   "portals remediated in time",
			stopAt: time.Now().Add(time.Hour),
			setupMocks: func(mocks *testMocks, legacyUtils *mock_iscsi.MockIscsiReconcileUtils) {
				mocks.NodeHelper.EXPECT().ListVolumeTrackingInfo(gomock.Any()).
					Return(map[string]*models.VolumeTrackingInfo{}, nil).Times(1)
				legacyUtils.EXPECT().DiscoverSCSIAddressMapForTarget(gomock.Any(), "iqn.failing").
					Return(nil, errors.New("sysfs unreadable")).Times(1)
			},
			wantProcessed: true,
		},
		{
			name:    "node operations waiting but within the runtime",
			waiting: true,
			stopAt:  time.Now().Add(time.Hour),
			setupMocks: func(mocks *testMocks, legacyUtils *mock_iscsi.MockIscsiReconcileUtils) {
				mocks.NodeHelper.EXPECT().ListVolumeTrackingInfo(gomock.Any()).
					Return(map[string]*models.VolumeTrackingInfo{}, nil).Times(1)
				legacyUtils.EXPECT().DiscoverSCSIAddressMapForTarget(gomock.Any(), "iqn.failing").
					Return(nil, errors.New("sysfs unreadable")).Times(1)
			},
			wantProcessed: true,
		},
		{
			name:          "over time while node operations wait",
			waiting:       true,
			stopAt:        time.Now().Add(-time.Second),
			setupMocks:    func(*testMocks, *mock_iscsi.MockIscsiReconcileUtils) {},
			wantProcessed: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			core, mocks := newTestCore(t)
			resetISCSISessionGlobals(t)
			legacyUtils := withMockedLegacyIscsiUtils(t)
			if tt.waiting {
				withNodeOperationsWaiting(t)
			}
			require.NoError(t, publishedISCSISessions.AddPortal(healthy, models.PortalInfo{
				ISCSITargetIQN: "iqn.healthy", FirstIdentifiedStaleAt: staleSince,
			}), "seeding the healthy portal must succeed")
			require.NoError(t, publishedISCSISessions.AddPortal(failing, models.PortalInfo{
				ISCSITargetIQN: "iqn.failing", FirstIdentifiedStaleAt: staleSince,
			}), "seeding the failing portal must succeed")
			require.NoError(t, publishedISCSISessions.AddLUNToPortal(failing, models.LUNData{LUN: 1, VolID: "vol2"}),
				"seeding the failing portal's LUN must succeed")
			publishedISCSISessions.Info[healthy].Remediation = models.NoAction
			publishedISCSISessions.Info[failing].Remediation = models.Scan
			tt.setupMocks(mocks, legacyUtils)

			core.fixISCSISessions(context.Background(), []string{healthy, failing}, "stale", tt.stopAt)

			healthyInfo := publishedISCSISessions.Info[healthy].PortalInfo
			failingInfo := publishedISCSISessions.Info[failing].PortalInfo
			assert.Equal(t, tt.wantProcessed, !healthyInfo.LastAccessTime.IsZero(),
				"a processed portal must be stamped with an access time")
			assert.Equal(t, tt.wantProcessed, !failingInfo.LastAccessTime.IsZero(),
				"a processed portal must be stamped with an access time")
			assert.Equal(t, !tt.wantProcessed, healthyInfo.IsFirstIdentifiedStaleAtSet(),
				"a successful remediation must clear the stale mark")
			assert.Equal(t, staleSince, failingInfo.FirstIdentifiedStaleAt,
				"a failed remediation must keep the stale mark for the next sweep")
		})
	}
}

// TestSelfHealingRectifySession_LoginWithRefreshedCHAPUpdatesPublishedSession pins that when a
// self-healing login only succeeds after fetching new CHAP credentials from the controller, the
// published session keeps those credentials, so later sweeps do not retry with the stale ones,
// even when the following LUN scan fails.
func TestSelfHealingRectifySession_LoginWithRefreshedCHAPUpdatesPublishedSession(t *testing.T) {
	const portal = "192.0.2.64"
	core, mocks := newTestCore(t)
	seedPublishedISCSISessionForPortal(t, portal, "iqn.test", 0, "vol1")
	publishedISCSISessions.Info[portal].PortalInfo.Credentials = models.IscsiChapInfo{
		UseCHAP: true, IscsiUsername: "stale-user",
	}
	legacyUtils := withMockedLegacyIscsiUtils(t)
	refreshed := models.IscsiChapInfo{UseCHAP: true, IscsiUsername: "rotated-user", IscsiInitiatorSecret: "rotated"}
	ctx := context.Background()

	gomock.InOrder(
		mocks.ISCSI.EXPECT().AttachVolumeRetry(ctx, gomock.Any(), iSCSILoginTimeout).
			Return(int64(0), errors.AuthError("CHAP authentication failed")).Times(1),
		mocks.Controller.MockChapClient.EXPECT().GetChap(ctx, "vol1", "test-node").Return(&refreshed, nil).Times(1),
		mocks.ISCSI.EXPECT().AttachVolumeRetry(ctx, gomock.Any(), iSCSILoginTimeout).Return(int64(0), nil).Times(1),
	)
	mocks.NodeHelper.EXPECT().ListVolumeTrackingInfo(ctx).Return(map[string]*models.VolumeTrackingInfo{}, nil).Times(1)
	legacyUtils.EXPECT().DiscoverSCSIAddressMapForTarget(ctx, "iqn.test").
		Return(nil, errors.New("sysfs unreadable")).Times(1)

	err := core.selfHealingRectifySession(ctx, portal, models.LoginScan)

	assert.ErrorContains(t, err, "failed to initiate scan for LUNs in portal", "the failed scan must be reported")
	assert.Equal(t, refreshed, publishedISCSISessions.Info[portal].PortalInfo.Credentials,
		"the published session must keep the CHAP credentials the login succeeded with")
}

// TestUpdateCHAPInfoForSessions_SkipsHealthySessionsAndReportsUnresolvableVolumes pins that a
// portal whose current session is not stale is left alone (no controller call), and that a CHAP
// portal without a volume behind it is reported in the error without stopping the others.
func TestUpdateCHAPInfoForSessions_SkipsHealthySessionsAndReportsUnresolvableVolumes(t *testing.T) {
	const healthy, orphaned, refreshed = "192.0.2.65", "192.0.2.66", "192.0.2.67"
	core, mocks := newTestCore(t)
	published := models.NewISCSISessions()
	current := models.NewISCSISessions()
	require.NoError(t, published.AddPortal(healthy, models.PortalInfo{
		ISCSITargetIQN: "iqn.chap", Credentials: models.IscsiChapInfo{UseCHAP: true},
	}), "seeding a published portal must succeed")
	require.NoError(t, published.AddLUNToPortal(healthy, models.LUNData{LUN: 1, VolID: "vol-healthy"}),
		"seeding a published LUN must succeed")
	require.NoError(t, published.AddPortal(orphaned, models.PortalInfo{
		ISCSITargetIQN: "iqn.orphan", Credentials: models.IscsiChapInfo{UseCHAP: true},
	}), "seeding a published portal must succeed")
	other := models.PortalInfo{ISCSITargetIQN: "iqn.other", Credentials: models.IscsiChapInfo{UseCHAP: true}}
	require.NoError(t, published.AddPortal(refreshed, other), "seeding a published portal must succeed")
	require.NoError(t, published.AddLUNToPortal(refreshed, models.LUNData{LUN: 2, VolID: "vol3"}),
		"seeding a published LUN must succeed")
	require.NoError(t, current.AddPortal(healthy, models.PortalInfo{ISCSITargetIQN: "iqn.chap", SessionNumber: "7"}),
		"seeding a current portal must succeed")

	mocks.ISCSI.EXPECT().IsSessionStale(gomock.Any(), "7").Return(false).Times(1)
	mocks.Controller.MockChapClient.EXPECT().GetChap(gomock.Any(), "vol3", "test-node").
		Return(&models.IscsiChapInfo{UseCHAP: true, IscsiUsername: "rotated-user"}, nil).Times(1)

	err := core.updateCHAPInfoForSessions(context.Background(), published, current)

	assert.ErrorContains(t, err, "failed to get volume ID for portal: '"+orphaned+"'",
		"a CHAP portal without a volume must be reported")
	assert.Empty(t, published.Info[healthy].PortalInfo.Credentials.IscsiUsername,
		"a healthy session must keep its credentials")
	assert.Equal(t, "rotated-user", published.Info[refreshed].PortalInfo.Credentials.IscsiUsername,
		"the other portals must still be refreshed")
}

// TestStartPublicationReconciliation_ReconcilesOnTimer pins that the publication reconciliation
// loop reconciles when its timer fires, whether that reconcile succeeds or fails.
func TestStartPublicationReconciliation_ReconcilesOnTimer(t *testing.T) {
	tests := []struct {
		name      string
		nodeState models.NodePublicationState
		stateErr  error
	}{
		{name: "reconcile succeeds", nodeState: models.NodeClean},
		{name: "reconcile fails", stateErr: errors.New("controller unavailable")},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			core, mocks := newTestCore(t, WithEnableForceDetach(true))
			reconciled := make(chan struct{})
			// The loop's context is created by its goroutine, hence gomock.Any().
			mocks.Controller.MockClient.EXPECT().GetNodeCleanupStatus(gomock.Any(), "test-node").
				DoAndReturn(func(context.Context, string) (models.NodePublicationState, error) {
					close(reconciled)
					return tt.nodeState, tt.stateErr
				}).Times(1)

			core.startPublicationReconciliation(context.Background())
			// Stop the loop directly: the reconcile re-arms the timer for about a minute, so no
			// second reconcile can start before the loop exits.
			t.Cleanup(func() {
				core.nodePublicationTimer.Stop()
				close(core.stopNodePublicationLoop)
			})
			core.nodePublicationTimer.Reset(time.Millisecond)

			waitForSignal(t, reconciled, "a reconcile on the timer")
		})
	}
}

// SUSPECTED BUG: stopPublicationReconciliation blocks on <-timer.C when the loop already took the value.
// Expected: it returns promptly and closes the stop channel (a receive after a failed Stop blocks).
// Today: Deactivate hangs until the reconcile re-arms the timer and it fires again, about a minute later.
// Uncomment this test when the fix merges; it fails on the current code and must pass with the fix.
//
// func TestStopPublicationReconciliation_SuspectedBug_ReturnsWhenTimerAlreadyFired(t *testing.T) {
// 	core, _ := newTestCore(t, WithEnableForceDetach(true))
// 	core.nodePublicationTimer = time.NewTimer(time.Nanosecond)
// 	core.stopNodePublicationLoop = make(chan bool)
// 	// The reconciliation loop received the timer's value and is reconciling.
// 	<-core.nodePublicationTimer.C
//
// 	stopped := make(chan struct{})
// 	go func() {
// 		core.stopPublicationReconciliation(context.Background())
// 		close(stopped)
// 	}()
//
// 	waitForSignal(t, stopped, "stopping reconciliation after the timer fired")
// 	_, open := <-core.stopNodePublicationLoop
// 	assert.False(t, open, "stopping must close the loop's stop channel")
// }

// TestReconcileNodePublicationState_CleanupFailureDoesNotMarkNodeClean pins that a failed node
// cleanup is returned and the node is not marked clean with the controller.
func TestReconcileNodePublicationState_CleanupFailureDoesNotMarkNodeClean(t *testing.T) {
	core, mocks := newTestCore(t)
	core.nodePublicationTimer = time.NewTimer(time.Hour)
	t.Cleanup(func() { core.nodePublicationTimer.Stop() })
	ctx := context.Background()

	mocks.Controller.MockClient.EXPECT().GetNodeCleanupStatus(ctx, "test-node").Return(models.NodeCleanable, nil).Times(1)
	mocks.NodeHelper.EXPECT().ListVolumeTrackingInfo(ctx).Return(map[string]*models.VolumeTrackingInfo{}, nil).Times(1)
	mocks.Controller.MockClient.EXPECT().GetDesiredPublications(ctx, "test-node").
		Return(nil, errors.New("controller unavailable")).Times(1)

	err := core.reconcileNodePublicationState(ctx)

	assert.True(t, errors.IsReconcileFailedError(err), "a failed cleanup must be returned as a reconcile failure")
}

// TestPerformNodeCleanup_StaleCleanupFailureIsReconcileFailed pins that a stale publication that
// cannot be force detached makes the node cleanup fail with a reconcile-failed error. The desired
// state is read once for discovery and once more under the volume lock.
func TestPerformNodeCleanup_StaleCleanupFailureIsReconcileFailed(t *testing.T) {
	core, mocks := newTestCore(t)
	ctx := context.Background()

	mocks.NodeHelper.EXPECT().ListVolumeTrackingInfo(ctx).
		Return(map[string]*models.VolumeTrackingInfo{"vol1": sampleTrackingInfo(NFS)}, nil).Times(1)
	mocks.Controller.MockClient.EXPECT().GetDesiredPublications(ctx, "test-node").
		Return(map[string]*models.VolumePublicationExternal{}, nil).Times(2)
	mocks.NodeHelper.EXPECT().ReadTrackingInfo(ctx, "vol1").Return(nil, errors.New("tracking file unreadable")).Times(1)

	err := core.performNodeCleanup(ctx)

	assert.True(t, errors.IsReconcileFailedError(err), "a failed force detach must be a reconcile failure")
	assert.ErrorContains(t, err, "tracking file unreadable", "the force detach failure must be carried")
}

// TestCleanStalePublications_UnpublishFailureStillForceUnstages pins that a published path that
// cannot be unpublished is reported, and the stale volume is still force unstaged.
func TestCleanStalePublications_UnpublishFailureStillForceUnstages(t *testing.T) {
	const targetPath = "/var/lib/kubelet/pods/pod1/volumes/vol1"
	core, mocks := newTestCore(t)
	ctx := context.Background()
	ti := sampleTrackingInfo(NFS)
	ti.PublishedPaths = map[string]struct{}{targetPath: {}}

	mocks.Controller.MockClient.EXPECT().GetDesiredPublications(ctx, "test-node").
		Return(map[string]*models.VolumePublicationExternal{}, nil).Times(1)
	mocks.OsUtils.EXPECT().IsLikelyDir(targetPath).Return(false, errors.New("stat timed out")).Times(1)
	mocks.NodeHelper.EXPECT().ReadTrackingInfo(ctx, "vol1").Return(sampleTrackingInfo(NFS), nil).Times(1)
	mocks.NodeHelper.EXPECT().DeleteTrackingInfo(ctx, "vol1").Return(nil).Times(1)

	err := core.cleanStalePublications(ctx, map[string]*models.VolumeTrackingInfo{"vol1": ti})

	assert.ErrorContains(t, err, "failed to unpublish volume", "the unpublish failure must be reported")
}
