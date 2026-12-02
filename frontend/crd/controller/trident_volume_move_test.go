// Copyright 2026 NetApp, Inc. All Rights Reserved.

package controller

import (
	"context"
	"fmt"
	"strconv"
	"testing"
	"time"

	"go.uber.org/mock/gomock"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	mockcore "github.com/netapp/trident/mocks/mock_core"
	mockindexers "github.com/netapp/trident/mocks/mock_frontend/crd/controller/indexers"
	mockindexer "github.com/netapp/trident/mocks/mock_frontend/crd/controller/indexers/indexer"
	netappv1 "github.com/netapp/trident/persistent_store/crd/apis/netapp/v1"
	crdclientfake "github.com/netapp/trident/persistent_store/crd/client/clientset/versioned/fake"
	"github.com/netapp/trident/pkg/convert"
	"github.com/netapp/trident/utils/errors"
	"github.com/netapp/trident/utils/models"
)

func TestIsTerminalVolumeMoveError(t *testing.T) {
	tests := []struct {
		name     string
		err      error
		terminal bool
	}{
		{
			name:     "nil error is not terminal",
			err:      nil,
			terminal: false,
		},
		{
			name:     "plain fmt.Errorf is not terminal",
			err:      fmt.Errorf("transient: connection refused"),
			terminal: false,
		},
		{
			name:     "ReconcileDeferredError is not terminal",
			err:      errors.ReconcileDeferredError("processErr me"),
			terminal: false,
		},
		{
			name:     "InvalidInputError is terminal",
			err:      errors.InvalidInputError("ONTAP rejected volume move request"),
			terminal: true,
		},
		{
			name:     "NotFoundError is terminal",
			err:      errors.NotFoundError("volume not found"),
			terminal: true,
		},
		{
			name:     "VolumeStateError is terminal",
			err:      errors.VolumeStateError("volume offline"),
			terminal: true,
		},
		{
			name:     "AuthError is terminal",
			err:      errors.AuthError("authentication failed"),
			terminal: true,
		},
		{
			name:     "TerminalReconciliationError is terminal",
			err:      errors.TerminalReconciliationError("ONTAP volume move job failed: some reason"),
			terminal: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := isTerminalVolumeMoveError(tt.err)
			assert.Equal(t, tt.terminal, got, "unexpected result for error: %v", tt.err)
		})
	}
}

// TestIsTerminalVolumeMoveError_OntapErrorPropagation verifies that the error
// types produced by RestClient.VolumeMove (InvalidInputError for 4xx, NotFoundError
// for missing volume) are correctly classified as terminal by the controller.
func TestIsTerminalVolumeMoveError_OntapErrorPropagation(t *testing.T) {
	// Simulate what ontap_rest.go wraps 4xx ONTAP rejections into.
	err4xx := errors.InvalidInputError("ONTAP rejected volume move request: [PATCH /storage/volumes/{uuid}][400] ...")
	assert.True(t, isTerminalVolumeMoveError(err4xx), "4xx ONTAP error must be terminal")

	// Simulate what ontap_rest.go returns when the volume is missing during the lookup.
	errNotFound := errors.NotFoundError("could not find volume with name vol-abc")
	assert.True(t, isTerminalVolumeMoveError(errNotFound), "volume not found must be terminal")

	// Simulate a raw network error from the REST client (not a typed error).
	// This must be treated as transient so the reconciler requeues.
	errNetwork := fmt.Errorf("dial tcp: connection refused")
	assert.False(t, isTerminalVolumeMoveError(errNetwork), "network error must not be terminal")
}

func TestShouldDeleteTVM(t *testing.T) {
	t.Parallel()

	now := metav1.Now()
	sixMin := &metav1.Duration{Duration: 6 * time.Minute}
	completionRecent := metav1.NewTime(now.Add(-1 * time.Minute))
	completionElapsed := metav1.NewTime(now.Add(-10 * time.Minute))

	tests := []struct {
		name             string
		tvm              *netappv1.TridentVolumeMove
		wantDelete       bool
		wantDeferred     bool
		wantRequeueAfter time.Duration
	}{
		{
			name:       "nil TVM",
			tvm:        nil,
			wantDelete: false,
		},
		{
			name:       "non-succeeded state",
			tvm:        tvmForShouldDelete(models.VolumeMoveStateFailed, &completionRecent, sixMin),
			wantDelete: false,
		},
		{
			name:       "unset deleteAfterSuccess",
			tvm:        tvmForShouldDelete(models.VolumeMoveStateSucceeded, &completionRecent, nil),
			wantDelete: false,
		},
		{
			name:       "unset completion time",
			tvm:        tvmForShouldDelete(models.VolumeMoveStateSucceeded, nil, sixMin),
			wantDelete: false,
		},
		{
			name:       "zero duration deletes immediately",
			tvm:        tvmForShouldDelete(models.VolumeMoveStateSucceeded, &completionRecent, &metav1.Duration{}),
			wantDelete: true,
		},
		{
			name: "negative duration deletes immediately",
			tvm: tvmForShouldDelete(models.VolumeMoveStateSucceeded, &completionRecent,
				&metav1.Duration{Duration: -1 * time.Second}),
			wantDelete: true,
		},
		{
			name:       "retention elapsed",
			tvm:        tvmForShouldDelete(models.VolumeMoveStateSucceeded, &completionElapsed, sixMin),
			wantDelete: true,
		},
		{
			name:             "retention not elapsed requeues with remaining duration",
			tvm:              tvmForShouldDelete(models.VolumeMoveStateSucceeded, &completionRecent, sixMin),
			wantDelete:       false,
			wantDeferred:     true,
			wantRequeueAfter: 5 * time.Minute,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			gotDelete, err := shouldDeleteTVM(tt.tvm)
			assert.Equal(t, tt.wantDelete, gotDelete)

			if tt.wantDeferred {
				require.Error(t, err)
				assert.True(t, errors.IsReconcileDeferredWithDuration(err))
				gotDuration, ok := errors.ReconcileDeferredWithDurationValue(err)
				require.True(t, ok)
				// Allow sub-second drift from time.Since in shouldDeleteTVM.
				assert.InDelta(t, tt.wantRequeueAfter.Seconds(), gotDuration.Seconds(), 1.0)
				return
			}
			assert.NoError(t, err)
		})
	}
}

func tvmForShouldDelete(
	state models.VolumeMoveState, completionTime *metav1.Time, deleteAfterSuccess *metav1.Duration,
) *netappv1.TridentVolumeMove {
	return &netappv1.TridentVolumeMove{
		Spec: netappv1.TridentVolumeMoveSpec{
			DeleteAfterSuccess: deleteAfterSuccess,
		},
		Status: netappv1.TridentVolumeMoveStatus{
			State:          state,
			CompletionTime: completionTime,
		},
	}
}

func TestValidateDeleteAfterSuccess(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		d          func() *time.Duration
		assertFunc assert.ErrorAssertionFunc
	}{
		{
			name:       "nil is valid",
			d:          func() *time.Duration { return nil },
			assertFunc: assert.NoError,
		},
		{
			name:       "zero is valid",
			d:          func() *time.Duration { return new(time.Duration) },
			assertFunc: assert.NoError,
		},
		{
			name:       "positive is valid",
			d:          func() *time.Duration { return new(time.Duration(10) * time.Second) },
			assertFunc: assert.NoError,
		},
		{
			name:       "negative is invalid",
			d:          func() *time.Duration { return new(time.Duration(-1) * time.Second) },
			assertFunc: assert.Error,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			// Require test table preconditions
			require.NotNil(t, tt.assertFunc)
			require.NotNil(t, tt.d)

			// Assert the invariants and post conditions
			tt.assertFunc(t, validateDeleteAfterSuccess(tt.d()))
		})
	}
}

// TestValidateVolumeMoveCR covers what validateVolumeMoveCR is responsible for
// today: fetching the TVM from the API and returning either the object or a
// NotFound. Spec-level validation (e.g. of DeleteAfterSuccess) lives in
// handleVolumeMove's per-state handlers, not here, and is covered by
// TestValidateDeleteAfterSuccess.
func TestValidateVolumeMoveCR(t *testing.T) {
	t.Parallel()

	const (
		testNamespace = "trident"
		testName      = "test-tvm"
	)

	ctx := context.Background()

	t.Run("existing TVM is returned", func(t *testing.T) {
		t.Parallel()
		tvm := fakeTridentVolumeMove(testNamespace, testName, nil)
		controller := &TridentCrdController{crdClientset: NewFakeClientset(tvm)}

		got, err := controller.validateVolumeMoveCR(ctx, testNamespace, testName)
		require.NoError(t, err)
		require.NotNil(t, got)
		assert.Equal(t, testName, got.Name)
		assert.Equal(t, testNamespace, got.Namespace)
	})

	t.Run("missing TVM surfaces NotFound", func(t *testing.T) {
		t.Parallel()
		controller := &TridentCrdController{crdClientset: NewFakeClientset()}

		got, err := controller.validateVolumeMoveCR(ctx, testNamespace, testName)
		require.Error(t, err)
		assert.True(t, errors.IsNotFoundError(err))
		assert.Nil(t, got)
	})

	t.Run("negative deleteAfterSuccess no longer rejected at fetch", func(t *testing.T) {
		// Regression guard: the function used to fail on invalid
		// DeleteAfterSuccess, but that validation moved into
		// handleVolumeMove's Pending handler. Make sure we don't
		// re-introduce the layering accidentally.
		t.Parallel()
		tvm := fakeTridentVolumeMove(testNamespace, testName, func(tvm *netappv1.TridentVolumeMove) {
			tvm.Spec.DeleteAfterSuccess = &metav1.Duration{Duration: -1 * time.Second}
		})
		controller := &TridentCrdController{crdClientset: NewFakeClientset(tvm)}

		got, err := controller.validateVolumeMoveCR(ctx, testNamespace, testName)
		require.NoError(t, err)
		require.NotNil(t, got)
	})
}

func fakeTridentVolumeMove(
	namespace, name string, mutate func(*netappv1.TridentVolumeMove),
) *netappv1.TridentVolumeMove {
	tvm := &netappv1.TridentVolumeMove{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Spec: netappv1.TridentVolumeMoveSpec{
			SourceNode: "source-node",
			SourcePool: "source-pool",
			TargetNode: "target-node",
			TargetPool: "target-pool",
		},
		Status: netappv1.TridentVolumeMoveStatus{
			State: models.VolumeMoveStateSucceeded,
		},
	}
	if mutate != nil {
		mutate(tvm)
	}
	return tvm
}

func setupVolumeMoveController(
	t *testing.T, tvms ...*netappv1.TridentVolumeMove,
) (*TridentCrdController, *mockcore.MockOrchestrator) {
	t.Helper()

	mockCtrl := gomock.NewController(t)
	t.Cleanup(mockCtrl.Finish)

	orchestrator := mockcore.NewMockOrchestrator(mockCtrl)
	mockIndexers, mockVaIndexer := setupMockIndexers(mockCtrl)

	// handleVolumeMove unconditionally calls reconcileAttachments,
	// which goes through GetCachedVolumeAttachmentsByVolume. Return an
	// empty list so callers that don't care about attachments don't have
	// to set this up themselves.
	mockVaIndexer.EXPECT().GetCachedVolumeAttachmentsByVolume(gomock.Any(), gomock.Any()).
		Return(nil, nil).AnyTimes()

	objects := make([]runtime.Object, len(tvms))
	for i, tvm := range tvms {
		objects[i] = tvm
	}

	crdClient := NewFakeClientset(objects...)
	controller, err := newTridentCrdControllerImpl(orchestrator, "trident", GetTestKubernetesClientset(), GetTestSnapshotClientset(), crdClient, mockIndexers, nil)
	require.NoError(t, err)
	return controller, orchestrator
}

func TestHandleVolumeMoveSucceededDelete(t *testing.T) {
	const (
		testNamespace = "trident"
		testName      = "test-tvm"
	)

	t.Run("phase 1 sets completion time without deleting", func(t *testing.T) {
		tvm := fakeTridentVolumeMove(testNamespace, testName, func(tvm *netappv1.TridentVolumeMove) {
			tvm.Spec.DeleteAfterSuccess = &metav1.Duration{}
		})
		controller, orchestrator := setupVolumeMoveController(t, tvm)
		orchestrator.EXPECT().ReconcileVolumeMove(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).Times(1)

		err := controller.handleVolumeMove(&KeyItem{
			key: fmt.Sprintf("%s/%s", testNamespace, testName),
			ctx: ctx(),
		})
		require.NoError(t, err)

		got, getErr := controller.crdClientset.TridentV1().TridentVolumeMoves(testNamespace).Get(
			ctx(), testName, metav1.GetOptions{})
		require.NoError(t, getErr)
		require.NotNil(t, got.Status.CompletionTime, "first succeeded reconcile must persist completion time")
		assert.Equal(t, models.VolumeMoveStateSucceeded, got.Status.State)
	})

	t.Run("phase 2 zero deleteAfterSuccess deletes CR", func(t *testing.T) {
		completion := metav1.Now()
		tvm := fakeTridentVolumeMove(testNamespace, testName, func(tvm *netappv1.TridentVolumeMove) {
			tvm.Spec.DeleteAfterSuccess = &metav1.Duration{}
			tvm.Status.CompletionTime = &completion
		})
		controller, _ := setupVolumeMoveController(t, tvm)

		err := controller.handleVolumeMove(&KeyItem{
			key: fmt.Sprintf("%s/%s", testNamespace, testName),
			ctx: ctx(),
		})
		require.NoError(t, err)

		_, getErr := controller.crdClientset.TridentV1().TridentVolumeMoves(testNamespace).Get(
			ctx(), testName, metav1.GetOptions{})
		assert.True(t, apierrors.IsNotFound(getErr))
	})

	t.Run("retain CR when deleteAfterSuccess omitted after completion", func(t *testing.T) {
		completion := metav1.Now()
		tvm := fakeTridentVolumeMove(testNamespace, testName, func(tvm *netappv1.TridentVolumeMove) {
			tvm.Status.CompletionTime = &completion
		})
		controller, _ := setupVolumeMoveController(t, tvm)

		err := controller.handleVolumeMove(&KeyItem{
			key: fmt.Sprintf("%s/%s", testNamespace, testName),
			ctx: ctx(),
		})
		require.NoError(t, err)

		_, getErr := controller.crdClientset.TridentV1().TridentVolumeMoves(testNamespace).Get(
			ctx(), testName, metav1.GetOptions{})
		require.NoError(t, getErr)
	})

	t.Run("retention not elapsed requeues with duration", func(t *testing.T) {
		completion := metav1.NewTime(metav1.Now().Add(-1 * time.Minute))
		tvm := fakeTridentVolumeMove(testNamespace, testName, func(tvm *netappv1.TridentVolumeMove) {
			tvm.Spec.DeleteAfterSuccess = &metav1.Duration{Duration: 6 * time.Minute}
			tvm.Status.CompletionTime = &completion
		})
		controller, _ := setupVolumeMoveController(t, tvm)

		err := controller.handleVolumeMove(&KeyItem{
			key: fmt.Sprintf("%s/%s", testNamespace, testName),
			ctx: ctx(),
		})
		require.Error(t, err)
		assert.True(t, errors.IsReconcileDeferredWithDuration(err))
		gotDuration, ok := errors.ReconcileDeferredWithDurationValue(err)
		require.True(t, ok)
		assert.InDelta(t, (5 * time.Minute).Seconds(), gotDuration.Seconds(), 1.0)
	})
}

// TestUpdateTridentVolumeMove_PreservesFreshAttachments verifies that the
// controller does not clobber node-written attachment states when it writes a
// status update sourced from a stale reconciler snapshot.
//
// Scenario: During NodeStaging, node-1 has already written its attachment state
// to Bridged via the node controller.  The deployment controller's reconciler
// still holds a stale snapshot where node-1 is Pending.  After
// updateTridentVolumeMove, the API object must retain node-1=Bridged.
func TestUpdateTridentVolumeMove_PreservesFreshAttachments(t *testing.T) {
	t.Parallel()

	const (
		ns   = "trident"
		name = "test-tvm"
	)

	// Seed the fake API with the "truth": node-1 already Bridged by the node controller.
	tvm := fakeTridentVolumeMove(ns, name, func(tvm *netappv1.TridentVolumeMove) {
		tvm.Status.State = models.VolumeMoveStateNodeStaging
		tvm.Status.Attachments = []*netappv1.TridentVolumeMoveAttachmentStatus{
			{NodeName: "node-1", State: models.VolumeMoveAttachmentStateBridged, Message: "bridged by node"},
			{NodeName: "node-2", State: models.VolumeMoveAttachmentStatePending},
		}
	})

	controller := &TridentCrdController{crdClientset: NewFakeClientset(tvm)}

	// The reconciler's stale snapshot has both attachments as Pending.
	staleStatus := &netappv1.TridentVolumeMoveStatus{
		State: models.VolumeMoveStateNodeStaging,
		Attachments: []*netappv1.TridentVolumeMoveAttachmentStatus{
			{NodeName: "node-1", State: models.VolumeMoveAttachmentStatePending},
			{NodeName: "node-2", State: models.VolumeMoveAttachmentStatePending},
		},
	}

	err := controller.updateTridentVolumeMove(ctx(), ns, name, staleStatus)
	require.NoError(t, err)

	got, err := controller.crdClientset.TridentV1().TridentVolumeMoves(ns).Get(ctx(), name, metav1.GetOptions{})
	require.NoError(t, err)

	node1 := got.Status.AttachmentStatus("node-1")
	require.NotNil(t, node1, "node-1 attachment must exist")
	assert.Equal(t, models.VolumeMoveAttachmentStateBridged, node1.State,
		"node-1 must retain the fresh Bridged state, not be reverted to Pending by the controller")
	assert.Equal(t, "bridged by node", node1.Message)

	node2 := got.Status.AttachmentStatus("node-2")
	require.NotNil(t, node2, "node-2 attachment must exist")
	assert.Equal(t, models.VolumeMoveAttachmentStatePending, node2.State)

	assert.Equal(t, models.VolumeMoveStateNodeStaging, got.Status.State,
		"global TVM state must still be updated from the statusUpdate")
}

// TestUpdateTridentVolumeMove_DetachedOverrideApplied verifies that a
// controller-set Detached state (from reconcileAttachments) is not silently
// dropped when fresh attachments are restored.
func TestUpdateTridentVolumeMove_DetachedOverrideApplied(t *testing.T) {
	t.Parallel()

	const (
		ns   = "trident"
		name = "test-tvm"
	)

	// API state: both nodes are Bridged (the fresh read).
	tvm := fakeTridentVolumeMove(ns, name, func(tvm *netappv1.TridentVolumeMove) {
		tvm.Status.State = models.VolumeMoveStateNodeStaging
		tvm.Status.Attachments = []*netappv1.TridentVolumeMoveAttachmentStatus{
			{NodeName: "node-1", State: models.VolumeMoveAttachmentStateBridged, Message: "bridged"},
			{NodeName: "node-2", State: models.VolumeMoveAttachmentStateBridged, Message: "bridged"},
		}
	})

	controller := &TridentCrdController{crdClientset: NewFakeClientset(tvm)}

	// The controller's reconcileAttachments detected that node-1's K8s
	// VolumeAttachment disappeared and marked it Detached in statusUpdate.
	staleStatus := &netappv1.TridentVolumeMoveStatus{
		State: models.VolumeMoveStateNodeStaging,
		Attachments: []*netappv1.TridentVolumeMoveAttachmentStatus{
			{NodeName: "node-1", State: models.VolumeMoveAttachmentStateDetached, Message: "VolumeAttachment removed"},
			{NodeName: "node-2", State: models.VolumeMoveAttachmentStateBridged, Message: "bridged"},
		},
	}

	err := controller.updateTridentVolumeMove(ctx(), ns, name, staleStatus)
	require.NoError(t, err)

	got, err := controller.crdClientset.TridentV1().TridentVolumeMoves(ns).Get(ctx(), name, metav1.GetOptions{})
	require.NoError(t, err)

	node1 := got.Status.AttachmentStatus("node-1")
	require.NotNil(t, node1)
	assert.Equal(t, models.VolumeMoveAttachmentStateDetached, node1.State,
		"controller-set Detached must not be dropped by the fresh-attachment restore")
	assert.Equal(t, "VolumeAttachment removed", node1.Message)

	node2 := got.Status.AttachmentStatus("node-2")
	require.NotNil(t, node2)
	assert.Equal(t, models.VolumeMoveAttachmentStateBridged, node2.State,
		"node-2 must retain its fresh state")
}

// TestUpdateTridentVolumeMove_DoesNotRevertCleanedToDetached verifies that a
// stale Detached in the controller's statusUpdate does not overwrite a Cleaned
// state that the node wrote between the two API reads.
func TestUpdateTridentVolumeMove_DoesNotRevertCleanedToDetached(t *testing.T) {
	t.Parallel()

	const (
		ns   = "trident"
		name = "test-tvm"
	)

	// The fresh API read shows node-1 already Cleaned by the node controller.
	tvm := fakeTridentVolumeMove(ns, name, func(tvm *netappv1.TridentVolumeMove) {
		tvm.Status.State = models.VolumeMoveStateNodeStaging
		tvm.Status.Attachments = []*netappv1.TridentVolumeMoveAttachmentStatus{
			{NodeName: "node-1", State: models.VolumeMoveAttachmentStateCleaned, Message: "cleaned by node"},
		}
	})

	controller := &TridentCrdController{crdClientset: NewFakeClientset(tvm)}

	// The controller's first Get (in handleVolumeMove) had node-1 as Detached.
	staleStatus := &netappv1.TridentVolumeMoveStatus{
		State: models.VolumeMoveStateNodeStaging,
		Attachments: []*netappv1.TridentVolumeMoveAttachmentStatus{
			{NodeName: "node-1", State: models.VolumeMoveAttachmentStateDetached, Message: "VolumeAttachment removed"},
		},
	}

	err := controller.updateTridentVolumeMove(ctx(), ns, name, staleStatus)
	require.NoError(t, err)

	got, err := controller.crdClientset.TridentV1().TridentVolumeMoves(ns).Get(ctx(), name, metav1.GetOptions{})
	require.NoError(t, err)

	node1 := got.Status.AttachmentStatus("node-1")
	require.NotNil(t, node1)
	assert.Equal(t, models.VolumeMoveAttachmentStateCleaned, node1.State,
		"stale Detached must not revert a node-set Cleaned state")
	assert.Equal(t, "cleaned by node", node1.Message)
}

func TestDeleteTridentVolumeMove(t *testing.T) {
	t.Parallel()

	const (
		testNamespace = "trident"
		testName      = "test-tvm"
	)

	ctx := context.Background()

	t.Run("not found is success", func(t *testing.T) {
		t.Parallel()
		controller := &TridentCrdController{crdClientset: crdclientfake.NewSimpleClientset()}
		err := controller.deleteTridentVolumeMove(ctx, testNamespace, testName)
		require.NoError(t, err)
	})

	t.Run("delete succeeds", func(t *testing.T) {
		t.Parallel()
		tvm := &netappv1.TridentVolumeMove{
			ObjectMeta: metav1.ObjectMeta{
				Name:      testName,
				Namespace: testNamespace,
			},
		}
		controller := &TridentCrdController{crdClientset: crdclientfake.NewSimpleClientset(tvm)}
		err := controller.deleteTridentVolumeMove(ctx, testNamespace, testName)
		require.NoError(t, err)
		_, getErr := controller.crdClientset.TridentV1().TridentVolumeMoves(testNamespace).Get(
			ctx, testName, metav1.GetOptions{})
		assert.True(t, apierrors.IsNotFound(getErr))
	})

	t.Run("delete failure returns reconcile deferred", func(t *testing.T) {
		t.Parallel()
		deleteErr := apierrors.NewInternalError(fmt.Errorf("API server error"))
		crdClient := crdclientfake.NewSimpleClientset()
		crdClient.PrependReactor("delete", "tridentvolumemoves", func(action ktesting.Action) (bool, runtime.Object, error) {
			return true, nil, deleteErr
		})
		controller := &TridentCrdController{crdClientset: crdClient}

		err := controller.deleteTridentVolumeMove(ctx, testNamespace, testName)
		require.Error(t, err)
		assert.True(t, errors.IsReconcileDeferredError(err))
		assert.ErrorContains(t, err, "failed to delete TVM")
		assert.True(t, apierrors.IsInternalError(errors.Unwrap(err)))
	})
}

// TestHandleVolumeMoveControllerStagingAttachmentSeeding verifies that the
// immutable TVM attachment set is seeded during ControllerStaging (not Pending)
// purely from the live Kubernetes VolumeAttachments that exist for the volume.
//
// Seeding is deferred to ControllerStaging because commitState is the sole
// projector of volume.Config.MoveInfo and runs AFTER the state handler: the
// first MoveInfo projection therefore lands on the Pending commit, and the
// snapshot must only be taken once MoveInfo is guaranteed present in the cache.
//
// Seeding is anchored on VolumeAttachment.Spec and is Attached-agnostic: we do
// NOT gate on va.Status.Attached (patched asynchronously by the external-attacher
// after the publish RPC returns) nor on the existence of a Trident
// VolumePublication. A VA whose attach is mid-flight (Attached=false) must STILL
// be seeded, otherwise the TVM would drop a node whose CSI flow is in progress
// and leave it with stale Source AccessInfo after the move.
func TestHandleVolumeMoveControllerStagingAttachmentSeeding(t *testing.T) {
	t.Parallel()

	const (
		testNamespace = "trident"
		testName      = "test-tvm"
	)

	fakeVA := func(nodeName string, attached bool) *storagev1.VolumeAttachment {
		return &storagev1.VolumeAttachment{
			ObjectMeta: metav1.ObjectMeta{Name: "va-" + nodeName},
			Spec: storagev1.VolumeAttachmentSpec{
				NodeName: nodeName,
				Source: storagev1.VolumeAttachmentSource{
					PersistentVolumeName: strPtr(testName),
				},
			},
			Status: storagev1.VolumeAttachmentStatus{
				Attached: attached,
			},
		}
	}

	tests := []struct {
		name              string
		k8sVAs            []*storagev1.VolumeAttachment
		wantAttachments   []string
		wantAttachmentLen int
	}{
		{
			name:              "all published nodes have fully-attached VAs",
			k8sVAs:            []*storagev1.VolumeAttachment{fakeVA("node-1", true), fakeVA("node-2", true)},
			wantAttachments:   []string{"node-1", "node-2"},
			wantAttachmentLen: 2,
		},
		{
			// A VA whose external-attacher patch of Status.Attached has not landed
			// yet (Attached=false) must STILL be seeded, otherwise the TVM would
			// drop a node whose CSI flow is mid-completion and leave it with stale
			// Source AccessInfo after the move.
			name:              "mid-attach VA (Attached=false) is still seeded",
			k8sVAs:            []*storagev1.VolumeAttachment{fakeVA("node-mid", false)},
			wantAttachments:   []string{"node-mid"},
			wantAttachmentLen: 1,
		},
		{
			name:              "mixed attached and mid-attach VAs are all seeded",
			k8sVAs:            []*storagev1.VolumeAttachment{fakeVA("node-1", true), fakeVA("node-2", false)},
			wantAttachments:   []string{"node-1", "node-2"},
			wantAttachmentLen: 2,
		},
		{
			name:              "no VAs means no attachments seeded",
			k8sVAs:            nil,
			wantAttachments:   nil,
			wantAttachmentLen: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			mockCtrl := gomock.NewController(t)
			t.Cleanup(mockCtrl.Finish)

			orchestrator := mockcore.NewMockOrchestrator(mockCtrl)
			mockIdxs := mockindexers.NewMockIndexers(mockCtrl)
			mockVaIdx := mockindexer.NewMockVolumeAttachmentIndexer(mockCtrl)

			mockVaIdx.EXPECT().WaitForCacheSync(gomock.Any()).Return(true).AnyTimes()
			mockIdxs.EXPECT().VolumeAttachmentIndexer().Return(mockVaIdx).AnyTimes()

			// reconcileAttachments uses the indexer; populateAttachments uses
			// the live kubeClientset list. Both paths are exercised in this test.
			mockVaIdx.EXPECT().GetCachedVolumeAttachmentsByVolume(gomock.Any(), testName).
				Return(tt.k8sVAs, nil).AnyTimes()

			// MoveVolume dry-run (Pending) only validates the move; it no longer
			// seeds nodes or projects MoveInfo.
			orchestrator.EXPECT().MoveVolume(gomock.Any(), gomock.Any()).Return(nil).Times(1)

			// ControllerStaging grafts the target reporting node onto the igroups.
			orchestrator.EXPECT().StageVolumeMove(gomock.Any(), gomock.Any()).Return(nil).Times(1)

			// commitState projects MoveInfo on every commit: once for the Pending
			// reconcile and once for the ControllerStaging reconcile.
			orchestrator.EXPECT().ReconcileVolumeMove(gomock.Any(), testName, gomock.Any()).Return(nil).Times(2)

			tvm := fakeTridentVolumeMove(testNamespace, testName, func(tvm *netappv1.TridentVolumeMove) {
				tvm.Status.State = models.VolumeMoveStatePending
			})
			crdClient := NewFakeClientset(tvm)

			// Seed the fake kubeClientset with the test's VAs so the live
			// populateAttachments list call returns them.
			kubeObjects := make([]runtime.Object, 0, len(tt.k8sVAs))
			for _, va := range tt.k8sVAs {
				kubeObjects = append(kubeObjects, va)
			}
			kubeClient := GetTestKubernetesClientset(kubeObjects...)

			controller, err := newTridentCrdControllerImpl(
				orchestrator, "trident",
				kubeClient, GetTestSnapshotClientset(),
				crdClient, mockIdxs, nil,
			)
			require.NoError(t, err)

			key := fmt.Sprintf("%s/%s", testNamespace, testName)

			// Reconcile 1: Pending -> ControllerStaging. No attachments are
			// seeded yet; this commit projects MoveInfo into the cache.
			require.NoError(t, controller.handleVolumeMove(&KeyItem{key: key, ctx: ctx()}))

			afterPending, getErr := crdClient.TridentV1().TridentVolumeMoves(testNamespace).Get(
				ctx(), testName, metav1.GetOptions{},
			)
			require.NoError(t, getErr)
			assert.Equal(t, models.VolumeMoveStateControllerStaging, afterPending.Status.State,
				"TVM must transition from Pending to ControllerStaging")
			assert.Empty(t, afterPending.Status.Attachments,
				"attachments must NOT be seeded during Pending; MoveInfo is not yet projected")

			// Reconcile 2: ControllerStaging seeds the immutable attachment
			// snapshot now that MoveInfo is guaranteed present in the cache.
			require.NoError(t, controller.handleVolumeMove(&KeyItem{key: key, ctx: ctx()}))

			got, getErr := crdClient.TridentV1().TridentVolumeMoves(testNamespace).Get(
				ctx(), testName, metav1.GetOptions{},
			)
			require.NoError(t, getErr)

			assert.NotContains(t,
				[]models.VolumeMoveState{models.VolumeMoveStatePending, models.VolumeMoveStateControllerStaging},
				got.Status.State,
				"TVM must advance past ControllerStaging once attachments are seeded")
			assert.Len(t, got.Status.Attachments, tt.wantAttachmentLen,
				"seeded attachment count must match the live K8s VolumeAttachments")

			gotNodes := make([]string, 0, len(got.Status.Attachments))
			for _, a := range got.Status.Attachments {
				gotNodes = append(gotNodes, a.NodeName)
				assert.Equal(t, models.VolumeMoveAttachmentStatePending, a.State,
					"all seeded attachments must start as Pending")
			}
			assert.ElementsMatch(t, tt.wantAttachments, gotNodes)
		})
	}
}

func strPtr(s string) *string { return &s }

// setupVolumeMoveControllerWithVAs is like setupVolumeMoveController but backs both the VA
// indexer and the kube clientset with vas. The indexer must be consulted for volumeName exactly
// vaLookups times after the single cache sync.
func setupVolumeMoveControllerWithVAs(
	t *testing.T, volumeName string, vaLookups int, vas []*storagev1.VolumeAttachment,
	tvms ...*netappv1.TridentVolumeMove,
) (*TridentCrdController, *mockcore.MockOrchestrator, *Clientset, *k8sfake.Clientset) {
	t.Helper()

	mockCtrl := gomock.NewController(t)
	orchestrator := mockcore.NewMockOrchestrator(mockCtrl)
	mockIdxs := mockindexers.NewMockIndexers(mockCtrl)
	mockVaIdx := mockindexer.NewMockVolumeAttachmentIndexer(mockCtrl)
	mockIdxs.EXPECT().VolumeAttachmentIndexer().Return(mockVaIdx).Times(1 + vaLookups)
	mockVaIdx.EXPECT().WaitForCacheSync(gomock.Any()).Return(true).Times(1)
	mockVaIdx.EXPECT().GetCachedVolumeAttachmentsByVolume(gomock.Any(), volumeName).Return(vas, nil).Times(vaLookups)

	crdObjects := make([]runtime.Object, 0, len(tvms))
	for _, tvm := range tvms {
		crdObjects = append(crdObjects, tvm)
	}
	kubeObjects := make([]runtime.Object, 0, len(vas))
	for _, va := range vas {
		kubeObjects = append(kubeObjects, va.DeepCopy())
	}
	crdClient := NewFakeClientset(crdObjects...)
	kubeClient := GetTestKubernetesClientset(kubeObjects...)

	controller, err := newTridentCrdControllerImpl(
		orchestrator, "trident", kubeClient, GetTestSnapshotClientset(), crdClient, mockIdxs, nil)
	require.NoError(t, err, "the controller must build from fake clientsets")
	return controller, orchestrator, crdClient, kubeClient
}

func fakeVolumeMoveVA(
	volumeName, nodeName string, attached bool, metadata map[string]string,
) *storagev1.VolumeAttachment {
	return &storagev1.VolumeAttachment{
		ObjectMeta: metav1.ObjectMeta{Name: "va-" + nodeName},
		Spec: storagev1.VolumeAttachmentSpec{
			NodeName: nodeName,
			Source:   storagev1.VolumeAttachmentSource{PersistentVolumeName: strPtr(volumeName)},
		},
		Status: storagev1.VolumeAttachmentStatus{
			Attached:           attached,
			AttachmentMetadata: metadata,
		},
	}
}

func tvmAttachments(states map[string]models.VolumeMoveAttachmentState) []*netappv1.TridentVolumeMoveAttachmentStatus {
	attachments := make([]*netappv1.TridentVolumeMoveAttachmentStatus, 0, len(states))
	for _, nodeName := range []string{"node-1", "node-2"} {
		if state, ok := states[nodeName]; ok {
			attachments = append(attachments, &netappv1.TridentVolumeMoveAttachmentStatus{
				NodeName: nodeName,
				State:    state,
				Message:  string(state) + " on " + nodeName,
			})
		}
	}
	return attachments
}

// moveInfoFor matches the VolumeMoveInfo the controller hands to the orchestrator for volumeName
// while the TVM is in state, with the given dry-run flag.
func moveInfoFor(volumeName string, state models.VolumeMoveState, dryRun bool) gomock.Matcher {
	return gomock.Cond(func(mi *models.VolumeMoveInfo) bool {
		return mi != nil && mi.VolumeName == volumeName && mi.State == state && mi.DryRun == dryRun
	})
}

// countVolumeAttachmentUpdates returns how many update calls reached the volumeattachments resource.
func countVolumeAttachmentUpdates(kubeClient *k8sfake.Clientset) int {
	updates := 0
	for _, action := range kubeClient.Actions() {
		if action.GetVerb() == "update" && action.GetResource().Resource == "volumeattachments" {
			updates++
		}
	}
	return updates
}

// TestHandleVolumeMove pins that each TVM state handler moves the CR to the expected next state,
// message and finalizer set and projects that state to the orchestrator, and that cache, key, lookup,
// attachment and commit errors requeue or fail the reconcile instead of advancing the TVM.
func TestHandleVolumeMove(t *testing.T) {
	const (
		testNamespace = "trident"
		testName      = "pvc-move"
	)
	defaultKey := testNamespace + "/" + testName
	errIndexBroken := fmt.Errorf("index broken")

	isDeferred := func(t assert.TestingT, err error, msgAndArgs ...any) bool {
		return assert.True(t, errors.IsReconcileDeferredError(err), "expected ReconcileDeferredError, got: %v", err)
	}
	// reconcileActive expects the in-flight move to be projected to the volume in the given state.
	reconcileActive := func(state models.VolumeMoveState) func(*mockcore.MockOrchestrator) {
		return func(o *mockcore.MockOrchestrator) {
			o.EXPECT().ReconcileVolumeMove(gomock.Any(), testName, moveInfoFor(testName, state, false)).
				Return(nil).Times(1)
		}
	}
	reconcileTerminal := func(o *mockcore.MockOrchestrator) {
		o.EXPECT().ReconcileVolumeMove(gomock.Any(), testName, gomock.Nil()).Return(nil).Times(1)
	}
	dryRun := func(o *mockcore.MockOrchestrator) *gomock.Call {
		return o.EXPECT().MoveVolume(gomock.Any(), moveInfoFor(testName, models.VolumeMoveStatePending, true)).Times(1)
	}
	stage := func(o *mockcore.MockOrchestrator) *gomock.Call {
		return o.EXPECT().StageVolumeMove(gomock.Any(),
			moveInfoFor(testName, models.VolumeMoveStateControllerStaging, false)).Times(1)
	}
	move := func(o *mockcore.MockOrchestrator) *gomock.Call {
		return o.EXPECT().MoveVolume(gomock.Any(), moveInfoFor(testName, models.VolumeMoveStateMoving, false)).Times(1)
	}
	unstage := func(o *mockcore.MockOrchestrator) *gomock.Call {
		return o.EXPECT().UnstageVolumeMove(gomock.Any(),
			moveInfoFor(testName, models.VolumeMoveStateControllerUnstaging, false)).Times(1)
	}
	chapInfo := &models.VolumeAccessInfo{
		IscsiAccessInfo: models.IscsiAccessInfo{IscsiChapInfo: models.IscsiChapInfo{UseCHAP: true}},
	}

	tests := []struct {
		name           string
		state          models.VolumeMoveState
		mutate         func(*netappv1.TridentVolumeMove)
		vaNodes        []string
		vaLookups      int
		setupMocks     func(*mockcore.MockOrchestrator)
		setupClients   func(*Clientset, *k8sfake.Clientset)
		assertErr      assert.ErrorAssertionFunc
		wantState      models.VolumeMoveState
		wantMessage    string
		wantFinalizers *bool
		verify         func(*testing.T, *netappv1.TridentVolumeMove)
		// key overrides the work item key; noTVM leaves the TVM out of the API.
		key   string
		noTVM bool
		// buildController replaces the default controller for rows that need failing indexers.
		buildController func(*testing.T, *netappv1.TridentVolumeMove) *TridentCrdController
	}{
		{
			name:  "Pending with negative deleteAfterSuccess fails",
			state: models.VolumeMoveStatePending,
			mutate: func(tvm *netappv1.TridentVolumeMove) {
				tvm.Spec.DeleteAfterSuccess = &metav1.Duration{Duration: -time.Second}
			},
			setupMocks:  reconcileTerminal,
			assertErr:   assert.NoError,
			wantState:   models.VolumeMoveStateFailed,
			wantMessage: "deleteAfterSuccess must be zero or a positive duration",
		},
		{
			name:  "Pending dry run terminal error fails",
			state: models.VolumeMoveStatePending,
			setupMocks: func(o *mockcore.MockOrchestrator) {
				dryRun(o).Return(errors.InvalidInputError("bad pool"))
				reconcileTerminal(o)
			},
			assertErr:   assert.NoError,
			wantState:   models.VolumeMoveStateFailed,
			wantMessage: "volume move dry run failed with error: bad pool",
		},
		{
			name:  "Pending dry run transient error requeues",
			state: models.VolumeMoveStatePending,
			setupMocks: func(o *mockcore.MockOrchestrator) {
				dryRun(o).Return(fmt.Errorf("connection refused"))
				// The pending move is still a dry run when it is projected to the volume.
				o.EXPECT().ReconcileVolumeMove(gomock.Any(), testName,
					moveInfoFor(testName, models.VolumeMoveStatePending, true)).Return(nil).Times(1)
			},
			assertErr: isDeferred,
			wantState: models.VolumeMoveStatePending,
		},
		{
			name:       "ControllerStaging list VolumeAttachments error requeues",
			state:      models.VolumeMoveStateControllerStaging,
			setupMocks: reconcileActive(models.VolumeMoveStateControllerStaging),
			setupClients: func(_ *Clientset, kube *k8sfake.Clientset) {
				kube.PrependReactor("list", "volumeattachments", func(ktesting.Action) (bool, runtime.Object, error) {
					return true, nil, fmt.Errorf("list failed")
				})
			},
			assertErr: isDeferred,
			wantState: models.VolumeMoveStateControllerStaging,
		},
		{
			name:  "ControllerStaging terminal staging error fails",
			state: models.VolumeMoveStateControllerStaging,
			setupMocks: func(o *mockcore.MockOrchestrator) {
				stage(o).Return(errors.NotFoundError("no pool"))
				reconcileTerminal(o)
			},
			assertErr:   assert.NoError,
			wantState:   models.VolumeMoveStateFailed,
			wantMessage: "Volume move staging failed: no pool",
		},
		{
			name:  "ControllerStaging transient staging error requeues",
			state: models.VolumeMoveStateControllerStaging,
			setupMocks: func(o *mockcore.MockOrchestrator) {
				stage(o).Return(fmt.Errorf("timeout"))
				reconcileActive(models.VolumeMoveStateControllerStaging)(o)
			},
			assertErr: isDeferred,
			wantState: models.VolumeMoveStateControllerStaging,
		},
		{
			name:  "ControllerStaging initial access info sanitize error fails",
			state: models.VolumeMoveStateControllerStaging,
			setupMocks: func(o *mockcore.MockOrchestrator) {
				stage(o).DoAndReturn(func(_ context.Context, mi *models.VolumeMoveInfo) error {
					mi.InitialAccessInfo = chapInfo.DeepCopy()
					return nil
				})
				reconcileTerminal(o)
			},
			assertErr:   assert.NoError,
			wantState:   models.VolumeMoveStateFailed,
			wantMessage: "Could not sanitize initial access info of secrets",
		},
		{
			name:  "ControllerStaging target access info sanitize error fails",
			state: models.VolumeMoveStateControllerStaging,
			setupMocks: func(o *mockcore.MockOrchestrator) {
				stage(o).DoAndReturn(func(_ context.Context, mi *models.VolumeMoveInfo) error {
					mi.TargetAccessInfo = chapInfo.DeepCopy()
					return nil
				})
				reconcileTerminal(o)
			},
			assertErr:   assert.NoError,
			wantState:   models.VolumeMoveStateFailed,
			wantMessage: "Could not sanitize target access info of secrets",
		},
		{
			name:  "ControllerStaging without attachments skips to Moving",
			state: models.VolumeMoveStateControllerStaging,
			setupMocks: func(o *mockcore.MockOrchestrator) {
				stage(o).DoAndReturn(func(_ context.Context, mi *models.VolumeMoveInfo) error {
					mi.InitialAccessInfo = &models.VolumeAccessInfo{MountOptions: "initial"}
					mi.TargetAccessInfo = &models.VolumeAccessInfo{MountOptions: "target"}
					return nil
				})
				reconcileActive(models.VolumeMoveStateMoving)(o)
			},
			assertErr:      assert.NoError,
			wantState:      models.VolumeMoveStateMoving,
			wantMessage:    `No volume attachments to modify for volume "pvc-move"`,
			wantFinalizers: convert.ToPtr(true),
			verify: func(t *testing.T, got *netappv1.TridentVolumeMove) {
				require.NotNil(t, got.Status.InitialAccessInfo, "staging must persist the initial access info")
				require.NotNil(t, got.Status.TargetAccessInfo, "staging must persist the target access info")
				assert.Equal(t, "initial", got.Status.InitialAccessInfo.MountOptions,
					"the persisted initial access info must be the one staging returned")
				assert.Equal(t, "target", got.Status.TargetAccessInfo.MountOptions,
					"the persisted target access info must be the one staging returned")
			},
		},
		{
			name:  "ControllerStaging with attachments moves to NodeStaging",
			state: models.VolumeMoveStateControllerStaging,
			mutate: func(tvm *netappv1.TridentVolumeMove) {
				tvm.Status.Attachments = tvmAttachments(map[string]models.VolumeMoveAttachmentState{
					"node-1": models.VolumeMoveAttachmentStatePending,
				})
			},
			vaNodes:   []string{"node-1"},
			vaLookups: 1,
			setupMocks: func(o *mockcore.MockOrchestrator) {
				stage(o).Return(nil)
				reconcileActive(models.VolumeMoveStateNodeStaging)(o)
			},
			assertErr: assert.NoError,
			wantState: models.VolumeMoveStateNodeStaging,
		},
		{
			name:  "NodeStaging with all attachments ready moves to Moving",
			state: models.VolumeMoveStateNodeStaging,
			mutate: func(tvm *netappv1.TridentVolumeMove) {
				tvm.Status.Attachments = tvmAttachments(map[string]models.VolumeMoveAttachmentState{
					"node-1": models.VolumeMoveAttachmentStateBridged,
					"node-2": models.VolumeMoveAttachmentStateCleaned,
				})
			},
			vaNodes:     []string{"node-1"},
			vaLookups:   1,
			setupMocks:  reconcileActive(models.VolumeMoveStateMoving),
			assertErr:   assert.NoError,
			wantState:   models.VolumeMoveStateMoving,
			wantMessage: `All attachments are ready; moving to "Moving" state`,
		},
		{
			name:  "NodeStaging waits for pending attachments",
			state: models.VolumeMoveStateNodeStaging,
			mutate: func(tvm *netappv1.TridentVolumeMove) {
				tvm.Status.Attachments = tvmAttachments(map[string]models.VolumeMoveAttachmentState{
					"node-1": models.VolumeMoveAttachmentStateBridged,
					"node-2": models.VolumeMoveAttachmentStatePending,
				})
			},
			vaNodes:    []string{"node-1", "node-2"},
			vaLookups:  1,
			setupMocks: reconcileActive(models.VolumeMoveStateNodeStaging),
			assertErr:  isDeferred,
			wantState:  models.VolumeMoveStateNodeStaging,
		},
		{
			name:  "NodeStaging with failed attachment fails move",
			state: models.VolumeMoveStateNodeStaging,
			mutate: func(tvm *netappv1.TridentVolumeMove) {
				tvm.Status.Attachments = tvmAttachments(map[string]models.VolumeMoveAttachmentState{
					"node-1": models.VolumeMoveAttachmentStateFailed,
				})
			},
			vaNodes:     []string{"node-1"},
			vaLookups:   1,
			setupMocks:  reconcileTerminal,
			assertErr:   assert.NoError,
			wantState:   models.VolumeMoveStateFailed,
			wantMessage: `volume move node staging failed with error(s): attachment update on node "node-1" failed`,
		},
		{
			name:  "NodeStaging marks attachment without VolumeAttachment as Detached",
			state: models.VolumeMoveStateNodeStaging,
			mutate: func(tvm *netappv1.TridentVolumeMove) {
				tvm.Status.Attachments = tvmAttachments(map[string]models.VolumeMoveAttachmentState{
					"node-1": models.VolumeMoveAttachmentStatePending,
				})
			},
			vaLookups:  1,
			setupMocks: reconcileActive(models.VolumeMoveStateMoving),
			assertErr:  assert.NoError,
			wantState:  models.VolumeMoveStateMoving,
			verify: func(t *testing.T, got *netappv1.TridentVolumeMove) {
				attach := got.Status.AttachmentStatus("node-1")
				require.NotNil(t, attach, "the node-1 attachment must remain in the TVM")
				assert.Equal(t, models.VolumeMoveAttachmentStateDetached, attach.State,
					"an attachment without a Kubernetes VolumeAttachment must be marked Detached")
			},
		},
		{
			name:           "Moving without finalizer only adds finalizer",
			state:          models.VolumeMoveStateMoving,
			setupMocks:     reconcileActive(models.VolumeMoveStateMoving),
			assertErr:      assert.NoError,
			wantState:      models.VolumeMoveStateMoving,
			wantFinalizers: convert.ToPtr(true),
		},
		{
			name:   "Moving succeeds and persists backend context",
			state:  models.VolumeMoveStateMoving,
			mutate: func(tvm *netappv1.TridentVolumeMove) { tvm.AddTridentFinalizers() },
			setupMocks: func(o *mockcore.MockOrchestrator) {
				move(o).DoAndReturn(func(_ context.Context, mi *models.VolumeMoveInfo) error {
					mi.BackendContext = []byte(`{"jobID":"1"}`)
					return nil
				})
				reconcileActive(models.VolumeMoveStateControllerUnstaging)(o)
			},
			assertErr:   assert.NoError,
			wantState:   models.VolumeMoveStateControllerUnstaging,
			wantMessage: "Volume move complete; unstaging controller",
			verify: func(t *testing.T, got *netappv1.TridentVolumeMove) {
				assert.JSONEq(t, `{"jobID":"1"}`, string(got.Status.BackendContext.Raw),
					"the backend context returned by the move must be persisted in the TVM status")
			},
		},
		{
			name:   "Moving terminal error fails and removes finalizer",
			state:  models.VolumeMoveStateMoving,
			mutate: func(tvm *netappv1.TridentVolumeMove) { tvm.AddTridentFinalizers() },
			setupMocks: func(o *mockcore.MockOrchestrator) {
				move(o).Return(errors.VolumeStateError("offline"))
				reconcileTerminal(o)
			},
			assertErr:      assert.NoError,
			wantState:      models.VolumeMoveStateFailed,
			wantMessage:    "Volume move failed: offline",
			wantFinalizers: convert.ToPtr(false),
		},
		{
			name:   "Moving transient error requeues",
			state:  models.VolumeMoveStateMoving,
			mutate: func(tvm *netappv1.TridentVolumeMove) { tvm.AddTridentFinalizers() },
			setupMocks: func(o *mockcore.MockOrchestrator) {
				move(o).Return(fmt.Errorf("job running"))
				reconcileActive(models.VolumeMoveStateMoving)(o)
			},
			assertErr:   isDeferred,
			wantState:   models.VolumeMoveStateMoving,
			wantMessage: "Volume move in progress",
		},
		{
			name:  "ControllerUnstaging continues past unstage error",
			state: models.VolumeMoveStateControllerUnstaging,
			setupMocks: func(o *mockcore.MockOrchestrator) {
				unstage(o).Return(fmt.Errorf("igroup busy"))
				reconcileActive(models.VolumeMoveStateNodeUnstaging)(o)
			},
			assertErr:   assert.NoError,
			wantState:   models.VolumeMoveStateNodeUnstaging,
			wantMessage: "volume move unstaging failed; continuing with volume move: igroup busy",
		},
		{
			name:  "ControllerUnstaging refresh error requeues",
			state: models.VolumeMoveStateControllerUnstaging,
			mutate: func(tvm *netappv1.TridentVolumeMove) {
				tvm.Status.Attachments = tvmAttachments(map[string]models.VolumeMoveAttachmentState{
					"node-1": models.VolumeMoveAttachmentStateBridged,
				})
			},
			vaNodes:   []string{"node-1"},
			vaLookups: 1,
			setupMocks: func(o *mockcore.MockOrchestrator) {
				unstage(o).Return(nil)
				reconcileActive(models.VolumeMoveStateControllerUnstaging)(o)
			},
			assertErr:   isDeferred,
			wantState:   models.VolumeMoveStateControllerUnstaging,
			wantMessage: "Could not update VolumeAttachments during volume move",
		},
		{
			name:  "NodeUnstaging with all attachments migrated succeeds",
			state: models.VolumeMoveStateNodeUnstaging,
			mutate: func(tvm *netappv1.TridentVolumeMove) {
				tvm.AddTridentFinalizers()
				tvm.Status.Message = "stale"
				tvm.Status.Attachments = tvmAttachments(map[string]models.VolumeMoveAttachmentState{
					"node-1": models.VolumeMoveAttachmentStateMigrated,
				})
			},
			vaNodes:        []string{"node-1"},
			vaLookups:      1,
			setupMocks:     reconcileTerminal,
			assertErr:      assert.NoError,
			wantState:      models.VolumeMoveStateSucceeded,
			wantFinalizers: convert.ToPtr(false),
			verify: func(t *testing.T, got *netappv1.TridentVolumeMove) {
				assert.Empty(t, got.Status.Message, "a clean success must clear the stale status message")
			},
		},
		{
			name:  "NodeUnstaging with failed attachment still succeeds",
			state: models.VolumeMoveStateNodeUnstaging,
			mutate: func(tvm *netappv1.TridentVolumeMove) {
				tvm.Status.Attachments = tvmAttachments(map[string]models.VolumeMoveAttachmentState{
					"node-1": models.VolumeMoveAttachmentStateFailed,
				})
			},
			vaNodes:     []string{"node-1"},
			vaLookups:   1,
			setupMocks:  reconcileTerminal,
			assertErr:   assert.NoError,
			wantState:   models.VolumeMoveStateSucceeded,
			wantMessage: "attachments may be stale; continuing with volume move: Failed on node-1",
		},
		{
			name:  "NodeUnstaging waits for bridged attachments",
			state: models.VolumeMoveStateNodeUnstaging,
			mutate: func(tvm *netappv1.TridentVolumeMove) {
				tvm.Status.Attachments = tvmAttachments(map[string]models.VolumeMoveAttachmentState{
					"node-1": models.VolumeMoveAttachmentStateBridged,
				})
			},
			vaNodes:    []string{"node-1"},
			vaLookups:  1,
			setupMocks: reconcileActive(models.VolumeMoveStateNodeUnstaging),
			assertErr:  isDeferred,
			wantState:  models.VolumeMoveStateNodeUnstaging,
		},
		{
			name:       "Failed sets completion time",
			state:      models.VolumeMoveStateFailed,
			setupMocks: reconcileTerminal,
			assertErr:  assert.NoError,
			wantState:  models.VolumeMoveStateFailed,
			verify: func(t *testing.T, got *netappv1.TridentVolumeMove) {
				assert.NotNil(t, got.Status.CompletionTime, "the first Failed reconcile must stamp the completion time")
			},
		},
		{
			name:  "Failed with completion time skips commit",
			state: models.VolumeMoveStateFailed,
			mutate: func(tvm *netappv1.TridentVolumeMove) {
				tvm.Status.CompletionTime = convert.ToPtr(metav1.Now())
			},
			assertErr: assert.NoError,
			wantState: models.VolumeMoveStateFailed,
		},
		{
			name:       "Unknown state resets to Pending",
			state:      models.VolumeMoveState("Bogus"),
			setupMocks: reconcileActive(models.VolumeMoveStatePending),
			assertErr:  assert.NoError,
			wantState:  models.VolumeMoveStatePending,
		},
		{
			name:  "Succeeded with delete failure requeues",
			state: models.VolumeMoveStateSucceeded,
			mutate: func(tvm *netappv1.TridentVolumeMove) {
				tvm.Spec.DeleteAfterSuccess = &metav1.Duration{}
				tvm.Status.CompletionTime = convert.ToPtr(metav1.Now())
			},
			setupMocks: reconcileTerminal,
			setupClients: func(crd *Clientset, _ *k8sfake.Clientset) {
				crd.PrependReactor("delete", "tridentvolumemoves", func(ktesting.Action) (bool, runtime.Object, error) {
					return true, nil, apierrors.NewInternalError(fmt.Errorf("etcd down"))
				})
			},
			assertErr:   isDeferred,
			wantState:   models.VolumeMoveStateSucceeded,
			wantMessage: `Failed to automatically delete TVM "pvc-move"`,
		},
		{
			name:  "cache sync failure requeues",
			state: models.VolumeMoveStatePending,
			buildController: func(t *testing.T, _ *netappv1.TridentVolumeMove) *TridentCrdController {
				mockCtrl := gomock.NewController(t)
				mockIdxs := mockindexers.NewMockIndexers(mockCtrl)
				mockVaIdx := mockindexer.NewMockVolumeAttachmentIndexer(mockCtrl)
				mockIdxs.EXPECT().VolumeAttachmentIndexer().Return(mockVaIdx).Times(1)
				mockVaIdx.EXPECT().WaitForCacheSync(gomock.Any()).Return(false).Times(1)
				return &TridentCrdController{indexers: mockIdxs}
			},
			assertErr: isDeferred,
		},
		{
			name:  "invalid key",
			state: models.VolumeMoveStatePending,
			key:   "a/b/c",
			assertErr: func(t assert.TestingT, err error, msgAndArgs ...any) bool {
				return assert.Error(t, err, "a malformed key must be rejected") &&
					assert.False(t, errors.IsReconcileDeferredError(err), "a malformed key must not be requeued")
			},
		},
		{
			name:       "missing TVM clears move info",
			state:      models.VolumeMoveStatePending,
			noTVM:      true,
			setupMocks: reconcileTerminal,
			assertErr:  assert.NoError,
		},
		{
			name:  "missing TVM clear failure requeues",
			state: models.VolumeMoveStatePending,
			noTVM: true,
			setupMocks: func(o *mockcore.MockOrchestrator) {
				o.EXPECT().ReconcileVolumeMove(gomock.Any(), testName, gomock.Nil()).
					Return(fmt.Errorf("store down")).Times(1)
			},
			assertErr: isDeferred,
		},
		{
			name:  "TVM get failure requeues",
			state: models.VolumeMoveStatePending,
			setupClients: func(crd *Clientset, _ *k8sfake.Clientset) {
				crd.PrependReactor("get", "tridentvolumemoves", func(ktesting.Action) (bool, runtime.Object, error) {
					return true, nil, apierrors.NewInternalError(fmt.Errorf("etcd down"))
				})
			},
			assertErr: isDeferred,
		},
		{
			name:  "reconcile attachments failure",
			state: models.VolumeMoveStateNodeStaging,
			mutate: func(tvm *netappv1.TridentVolumeMove) {
				tvm.Status.Attachments = tvmAttachments(map[string]models.VolumeMoveAttachmentState{
					"node-1": models.VolumeMoveAttachmentStatePending,
				})
			},
			buildController: func(t *testing.T, tvm *netappv1.TridentVolumeMove) *TridentCrdController {
				mockCtrl := gomock.NewController(t)
				mockIdxs, mockVaIdx := setupMockIndexers(mockCtrl)
				mockVaIdx.EXPECT().GetCachedVolumeAttachmentsByVolume(gomock.Any(), testName).
					Return(nil, errIndexBroken).Times(1)
				controller, err := newTridentCrdControllerImpl(mockcore.NewMockOrchestrator(mockCtrl), "trident",
					GetTestKubernetesClientset(), GetTestSnapshotClientset(), NewFakeClientset(tvm), mockIdxs, nil)
				require.NoError(t, err, "the controller must build from fake clientsets")
				return controller
			},
			assertErr: func(t assert.TestingT, err error, msgAndArgs ...any) bool {
				return assert.ErrorIs(t, err, errIndexBroken, "the indexer failure must be returned to the caller") &&
					assert.ErrorContains(t, err, "could not reconcile attachments",
						"the error must name the failed step")
			},
		},
		{
			name:  "commit failure requeues",
			state: models.VolumeMoveStateFailed,
			setupMocks: func(o *mockcore.MockOrchestrator) {
				o.EXPECT().ReconcileVolumeMove(gomock.Any(), testName, gomock.Nil()).
					Return(fmt.Errorf("store down")).Times(1)
			},
			assertErr: func(t assert.TestingT, err error, msgAndArgs ...any) bool {
				return assert.ErrorContains(t, err, "could not commit state",
					"the error must name the failed commit") &&
					isDeferred(t, err)
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tvm := fakeTridentVolumeMove(testNamespace, testName, func(tvm *netappv1.TridentVolumeMove) {
				tvm.Status.State = tc.state
				if tc.mutate != nil {
					tc.mutate(tvm)
				}
			})
			key := tc.key
			if key == "" {
				key = defaultKey
			}

			var controller *TridentCrdController
			var crdClient *Clientset
			if tc.buildController != nil {
				controller = tc.buildController(t, tvm)
			} else {
				vas := make([]*storagev1.VolumeAttachment, 0, len(tc.vaNodes))
				for _, nodeName := range tc.vaNodes {
					vas = append(vas, fakeVolumeMoveVA(testName, nodeName, true, nil))
				}
				var tvms []*netappv1.TridentVolumeMove
				if !tc.noTVM {
					tvms = append(tvms, tvm)
				}
				var orchestrator *mockcore.MockOrchestrator
				var kubeClient *k8sfake.Clientset
				controller, orchestrator, crdClient, kubeClient = setupVolumeMoveControllerWithVAs(
					t, testName, tc.vaLookups, vas, tvms...)
				if tc.setupMocks != nil {
					tc.setupMocks(orchestrator)
				}
				if tc.setupClients != nil {
					tc.setupClients(crdClient, kubeClient)
				}
			}

			err := controller.handleVolumeMove(&KeyItem{key: key, ctx: ctx()})
			tc.assertErr(t, err, "handleVolumeMove must return the expected outcome for this state")
			if tc.wantState == "" {
				return
			}

			got, getErr := crdClient.TridentV1().TridentVolumeMoves(testNamespace).
				Get(ctx(), testName, metav1.GetOptions{})
			require.NoError(t, getErr, "the TVM must still exist after the reconcile")
			assert.Equal(t, tc.wantState, got.Status.State, "the TVM must land in the expected state")
			assert.Contains(t, got.Status.Message, tc.wantMessage, "the TVM status message must explain the transition")
			if tc.wantFinalizers != nil {
				assert.Equal(t, *tc.wantFinalizers, got.HasTridentFinalizers(),
					"the Trident finalizer must be present only while the move is in flight")
			}
			if tc.verify != nil {
				tc.verify(t, got)
			}
		})
	}
}

// TestUpdateTridentVolumeMove_APIErrors pins that updateTridentVolumeMove returns NotFound unchanged
// and wraps every other API failure on get, status update and update as a ReconcileDeferredError.
func TestUpdateTridentVolumeMove_APIErrors(t *testing.T) {
	const (
		ns   = "trident"
		name = "test-tvm"
	)
	notFound := apierrors.NewNotFound(netappv1.Resource("tridentvolumemoves"), name)
	internal := apierrors.NewInternalError(fmt.Errorf("etcd down"))
	isNotFound := func(t assert.TestingT, err error, msgAndArgs ...any) bool {
		return assert.True(t, apierrors.IsNotFound(err), "expected a raw NotFound error, got: %v", err)
	}
	isDeferred := func(t assert.TestingT, err error, msgAndArgs ...any) bool {
		return assert.True(t, errors.IsReconcileDeferredError(err), "expected ReconcileDeferredError, got: %v", err)
	}

	tests := []struct {
		name        string
		verb        string
		subresource string
		apiErr      error
		assertErr   assert.ErrorAssertionFunc
	}{
		{name: "get not found", verb: "get", apiErr: notFound, assertErr: isNotFound},
		{name: "get failure", verb: "get", apiErr: internal, assertErr: isDeferred},
		{
			name: "update status not found", verb: "update", subresource: "status",
			apiErr: notFound, assertErr: isNotFound,
		},
		{name: "update status failure", verb: "update", subresource: "status", apiErr: internal, assertErr: isDeferred},
		{name: "update not found", verb: "update", apiErr: notFound, assertErr: isNotFound},
		{name: "update failure", verb: "update", apiErr: internal, assertErr: isDeferred},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tvm := fakeTridentVolumeMove(ns, name, func(tvm *netappv1.TridentVolumeMove) {
				tvm.Status.State = models.VolumeMoveStateMoving
			})
			crdClient := NewFakeClientset(tvm)
			crdClient.PrependReactor(tc.verb, "tridentvolumemoves",
				func(action ktesting.Action) (bool, runtime.Object, error) {
					if action.GetSubresource() != tc.subresource {
						return false, nil, nil
					}
					return true, nil, tc.apiErr
				})
			controller := &TridentCrdController{crdClientset: crdClient}

			err := controller.updateTridentVolumeMove(ctx(), ns, name, &netappv1.TridentVolumeMoveStatus{
				State: models.VolumeMoveStateMoving,
			})
			tc.assertErr(t, err, "the API error must be surfaced with the expected classification")
		})
	}
}

// TestReconcileAttachments pins that reconcileAttachments validates its input and marks only live
// TVM attachments that lost their Kubernetes VolumeAttachment as Detached.
func TestReconcileAttachments(t *testing.T) {
	const pvName = "pvc-move"

	t.Run("empty PV name", func(t *testing.T) {
		controller := &TridentCrdController{}
		assert.ErrorContains(t, controller.reconcileAttachments(ctx(), "", &netappv1.TridentVolumeMoveStatus{}),
			"empty PV name", "an empty PV name must be rejected")
	})

	t.Run("nil status", func(t *testing.T) {
		controller := &TridentCrdController{}
		assert.ErrorContains(t, controller.reconcileAttachments(ctx(), pvName, nil),
			"TVM status is nil", "a nil status must be rejected")
	})

	t.Run("no attachments", func(t *testing.T) {
		controller := &TridentCrdController{}
		assert.NoError(t, controller.reconcileAttachments(ctx(), pvName, &netappv1.TridentVolumeMoveStatus{}),
			"a TVM without attachments needs no reconcile")
	})

	t.Run("detaches attachments missing from Kubernetes", func(t *testing.T) {
		mockCtrl := gomock.NewController(t)
		mockIdxs := mockindexers.NewMockIndexers(mockCtrl)
		mockVaIdx := mockindexer.NewMockVolumeAttachmentIndexer(mockCtrl)
		mockIdxs.EXPECT().VolumeAttachmentIndexer().Return(mockVaIdx).Times(1)
		mockVaIdx.EXPECT().GetCachedVolumeAttachmentsByVolume(gomock.Any(), pvName).Return(
			[]*storagev1.VolumeAttachment{
				nil,
				fakeVolumeMoveVA(pvName, "", true, nil),
				fakeVolumeMoveVA(pvName, "node-live", true, nil),
			}, nil).Times(1)
		controller := &TridentCrdController{indexers: mockIdxs}

		status := &netappv1.TridentVolumeMoveStatus{
			Attachments: []*netappv1.TridentVolumeMoveAttachmentStatus{
				nil,
				{NodeName: "node-live", State: models.VolumeMoveAttachmentStateBridged},
				{NodeName: "node-gone", State: models.VolumeMoveAttachmentStatePending},
				{NodeName: "node-failed", State: models.VolumeMoveAttachmentStateFailed},
				{NodeName: "node-cleaned", State: models.VolumeMoveAttachmentStateCleaned},
			},
		}

		require.NoError(t, controller.reconcileAttachments(ctx(), pvName, status), "reconcile must succeed")
		assert.Equal(t, models.VolumeMoveAttachmentStateBridged, status.AttachmentStatus("node-live").State,
			"an attachment with a live VolumeAttachment must keep its state")
		assert.Equal(t, models.VolumeMoveAttachmentStateDetached, status.AttachmentStatus("node-gone").State,
			"an attachment whose VolumeAttachment is gone must be marked Detached")
		assert.Equal(t, models.VolumeMoveAttachmentStateFailed, status.AttachmentStatus("node-failed").State,
			"a Failed attachment must never be overwritten")
		assert.Equal(t, models.VolumeMoveAttachmentStateCleaned, status.AttachmentStatus("node-cleaned").State,
			"a Cleaned attachment must never be overwritten")
	})
}

// TestRefreshAttachments pins that refreshAttachments rewrites the iSCSI portals of eligible,
// attached VolumeAttachments to the move target and leaves every other VolumeAttachment untouched.
func TestRefreshAttachments(t *testing.T) {
	const tvmName = "pvc-move"

	iscsiMetadata := func() map[string]string {
		return map[string]string{
			"protocol":               "block",
			"SANType":                "iscsi",
			"iscsiTargetPortalCount": "2",
			"p1":                     "10.0.0.1",
			"p2":                     "10.0.0.2",
			"iscsiTargetIqn":         "iqn.test",
		}
	}
	targetAccessInfo := &models.VolumeAccessInfo{
		IscsiAccessInfo: models.IscsiAccessInfo{
			IscsiTargetPortal: "10.1.0.1",
			IscsiPortals:      []string{"10.1.0.2", "10.1.0.3"},
		},
	}
	bridged := []*netappv1.TridentVolumeMoveAttachmentStatus{
		nil,
		{NodeName: ""},
		{NodeName: "node-1", State: models.VolumeMoveAttachmentStateBridged},
	}
	withMetadata := func(update func(map[string]string)) map[string]string {
		md := iscsiMetadata()
		update(md)
		return md
	}
	errContains := func(fragment string) assert.ErrorAssertionFunc {
		return func(t assert.TestingT, err error, msgAndArgs ...any) bool {
			return assert.ErrorContains(t, err, fragment, msgAndArgs...)
		}
	}

	tests := []struct {
		name   string
		nilTVM bool
		tvm    *netappv1.TridentVolumeMove
		vas    []*storagev1.VolumeAttachment
		// noLookup is set when refreshAttachments must return before consulting the VA indexer.
		noLookup   bool
		indexerErr error
		// unseeded leaves the VolumeAttachments out of the kube clientset so the update hits NotFound.
		unseeded     bool
		updateErr    error
		assertErr    assert.ErrorAssertionFunc
		wantUpdates  int
		wantMetadata map[string]string
	}{
		{name: "nil TVM", nilTVM: true, noLookup: true, assertErr: errContains("nil TVM")},
		{
			name:      "empty TVM name",
			tvm:       &netappv1.TridentVolumeMove{},
			noLookup:  true,
			assertErr: errContains("TVM name is empty"),
		},
		{
			name:      "no attachments",
			tvm:       &netappv1.TridentVolumeMove{ObjectMeta: metav1.ObjectMeta{Name: tvmName}},
			noLookup:  true,
			assertErr: assert.NoError,
		},
		{
			name: "nil target access info",
			tvm: &netappv1.TridentVolumeMove{
				ObjectMeta: metav1.ObjectMeta{Name: tvmName},
				Status:     netappv1.TridentVolumeMoveStatus{Attachments: bridged},
			},
			noLookup:  true,
			assertErr: errContains("TargetAccessInfo is nil"),
		},
		{
			name:       "indexer error",
			indexerErr: fmt.Errorf("index broken"),
			assertErr:  errContains("index broken"),
		},
		{
			name:      "no Kubernetes attachments",
			assertErr: assert.NoError,
		},
		{
			name: "skips VolumeAttachment on a node without a TVM attachment",
			vas: []*storagev1.VolumeAttachment{
				fakeVolumeMoveVA(tvmName, "node-unknown", true, iscsiMetadata()),
			},
			assertErr: assert.NoError,
		},
		{
			name:      "skips unattached VolumeAttachment",
			vas:       []*storagev1.VolumeAttachment{fakeVolumeMoveVA(tvmName, "node-1", false, iscsiMetadata())},
			assertErr: assert.NoError,
		},
		{
			name:      "skips VolumeAttachment without metadata",
			vas:       []*storagev1.VolumeAttachment{fakeVolumeMoveVA(tvmName, "node-1", true, nil)},
			assertErr: assert.NoError,
		},
		{
			name: "skips VolumeAttachment without protocol",
			vas: []*storagev1.VolumeAttachment{fakeVolumeMoveVA(tvmName, "node-1", true,
				withMetadata(func(md map[string]string) { delete(md, "protocol") }))},
			assertErr: assert.NoError,
		},
		{
			name: "skips file protocol",
			vas: []*storagev1.VolumeAttachment{fakeVolumeMoveVA(tvmName, "node-1", true,
				withMetadata(func(md map[string]string) { md["protocol"] = "file" }))},
			assertErr: assert.NoError,
		},
		{
			name: "skips unknown protocol",
			vas: []*storagev1.VolumeAttachment{fakeVolumeMoveVA(tvmName, "node-1", true,
				withMetadata(func(md map[string]string) { md["protocol"] = "object" }))},
			assertErr: assert.NoError,
		},
		{
			name: "skips block without SAN type",
			vas: []*storagev1.VolumeAttachment{fakeVolumeMoveVA(tvmName, "node-1", true,
				withMetadata(func(md map[string]string) { delete(md, "SANType") }))},
			assertErr: assert.NoError,
		},
		{
			name: "skips NVMe",
			vas: []*storagev1.VolumeAttachment{fakeVolumeMoveVA(tvmName, "node-1", true,
				withMetadata(func(md map[string]string) { md["SANType"] = "nvme" }))},
			assertErr: assert.NoError,
		},
		{
			name: "skips FCP",
			vas: []*storagev1.VolumeAttachment{fakeVolumeMoveVA(tvmName, "node-1", true,
				withMetadata(func(md map[string]string) { md["SANType"] = "fcp" }))},
			assertErr: assert.NoError,
		},
		{
			name: "skips unknown SAN type",
			vas: []*storagev1.VolumeAttachment{fakeVolumeMoveVA(tvmName, "node-1", true,
				withMetadata(func(md map[string]string) { md["SANType"] = "sas" }))},
			assertErr: assert.NoError,
		},
		{
			name: "invalid iSCSI portal count",
			vas: []*storagev1.VolumeAttachment{fakeVolumeMoveVA(tvmName, "node-1", true,
				withMetadata(func(md map[string]string) { md["iscsiTargetPortalCount"] = "x" }))},
			assertErr: func(t assert.TestingT, err error, msgAndArgs ...any) bool {
				return assert.ErrorIs(t, err, strconv.ErrSyntax, msgAndArgs...)
			},
		},
		{
			name:        "VolumeAttachment deleted before update",
			vas:         []*storagev1.VolumeAttachment{fakeVolumeMoveVA(tvmName, "node-1", true, iscsiMetadata())},
			unseeded:    true,
			assertErr:   assert.NoError,
			wantUpdates: 1,
		},
		{
			name:        "VolumeAttachment update failure",
			vas:         []*storagev1.VolumeAttachment{fakeVolumeMoveVA(tvmName, "node-1", true, iscsiMetadata())},
			updateErr:   fmt.Errorf("api down"),
			assertErr:   errContains("api down"),
			wantUpdates: 1,
		},
		{
			name:        "updates iSCSI portals",
			vas:         []*storagev1.VolumeAttachment{fakeVolumeMoveVA(tvmName, "node-1", true, iscsiMetadata())},
			assertErr:   assert.NoError,
			wantUpdates: 1,
			wantMetadata: map[string]string{
				"protocol":               "block",
				"SANType":                "iscsi",
				"iscsiTargetPortalCount": "3",
				"p1":                     "10.1.0.1",
				"p2":                     "10.1.0.2",
				"p3":                     "10.1.0.3",
				"iscsiTargetIqn":         "iqn.test",
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tvm := tc.tvm
			if tvm == nil && !tc.nilTVM {
				tvm = &netappv1.TridentVolumeMove{
					ObjectMeta: metav1.ObjectMeta{Name: tvmName},
					Status: netappv1.TridentVolumeMoveStatus{
						Attachments: append(bridged, &netappv1.TridentVolumeMoveAttachmentStatus{
							NodeName: "node-failed", State: models.VolumeMoveAttachmentStateFailed,
						}),
						TargetAccessInfo: targetAccessInfo,
					},
				}
			}

			vas := tc.vas
			if len(vas) > 0 {
				// Attachments whose TVM state is Failed must never be refreshed.
				vas = append(vas, fakeVolumeMoveVA(tvmName, "node-failed", true, iscsiMetadata()))
			}
			lookups := 1
			if tc.noLookup {
				lookups = 0
			}
			indexed := make([]*storagev1.VolumeAttachment, 0, len(vas))
			var kubeObjects []runtime.Object
			for _, va := range vas {
				indexed = append(indexed, va.DeepCopy())
				if !tc.unseeded {
					kubeObjects = append(kubeObjects, va.DeepCopy())
				}
			}

			mockCtrl := gomock.NewController(t)
			mockIdxs := mockindexers.NewMockIndexers(mockCtrl)
			mockVaIdx := mockindexer.NewMockVolumeAttachmentIndexer(mockCtrl)
			mockIdxs.EXPECT().VolumeAttachmentIndexer().Return(mockVaIdx).Times(lookups)
			mockVaIdx.EXPECT().GetCachedVolumeAttachmentsByVolume(gomock.Any(), tvmName).
				Return(indexed, tc.indexerErr).Times(lookups)

			kubeClient := GetTestKubernetesClientset(kubeObjects...)
			if tc.updateErr != nil {
				kubeClient.PrependReactor("update", "volumeattachments",
					func(ktesting.Action) (bool, runtime.Object, error) {
						return true, nil, tc.updateErr
					})
			}
			controller := &TridentCrdController{indexers: mockIdxs, kubeClientset: kubeClient}

			err := controller.refreshAttachments(ctx(), tvm)
			tc.assertErr(t, err, "refreshAttachments must return the expected outcome")

			assert.Equal(t, tc.wantUpdates, countVolumeAttachmentUpdates(kubeClient),
				"only eligible iSCSI attachments may be written back to Kubernetes")
			if tc.unseeded {
				return
			}
			for _, va := range vas {
				want := va.Status.AttachmentMetadata
				if va.Spec.NodeName == "node-1" && tc.wantMetadata != nil {
					want = tc.wantMetadata
				}
				got, getErr := kubeClient.StorageV1().VolumeAttachments().Get(ctx(), va.Name, metav1.GetOptions{})
				require.NoError(t, getErr, "the seeded VolumeAttachment %q must still exist", va.Name)
				assert.Equal(t, want, got.Status.AttachmentMetadata,
					"VolumeAttachment %q must carry the expected attachment metadata", va.Name)
			}
		})
	}
}

// TestAttachmentsReady pins that attachmentsReady reports ready only when every attachment is in the
// desired, Detached or Cleaned state, and errors on an empty desired state, nil or Failed attachments.
func TestAttachmentsReady(t *testing.T) {
	attachment := func(state models.VolumeMoveAttachmentState) *netappv1.TridentVolumeMoveAttachmentStatus {
		return &netappv1.TridentVolumeMoveAttachmentStatus{NodeName: "node-1", State: state, Message: "msg"}
	}
	errContains := func(fragment string) assert.ErrorAssertionFunc {
		return func(t assert.TestingT, err error, msgAndArgs ...any) bool {
			return assert.ErrorContains(t, err, fragment, msgAndArgs...)
		}
	}

	tests := []struct {
		name        string
		desired     models.VolumeMoveAttachmentState
		attachments []*netappv1.TridentVolumeMoveAttachmentStatus
		wantReady   bool
		assertErr   assert.ErrorAssertionFunc
	}{
		{
			name:      "no attachments",
			desired:   models.VolumeMoveAttachmentStateBridged,
			wantReady: true,
			assertErr: assert.NoError,
		},
		{
			name: "empty desired state",
			attachments: []*netappv1.TridentVolumeMoveAttachmentStatus{
				attachment(models.VolumeMoveAttachmentStatePending),
			},
			assertErr: errContains("desired attachment status is empty"),
		},
		{
			name:    "all in desired or terminal-clean states",
			desired: models.VolumeMoveAttachmentStateBridged,
			attachments: []*netappv1.TridentVolumeMoveAttachmentStatus{
				attachment(models.VolumeMoveAttachmentStateBridged),
				attachment(models.VolumeMoveAttachmentStateDetached),
				attachment(models.VolumeMoveAttachmentStateCleaned),
			},
			wantReady: true,
			assertErr: assert.NoError,
		},
		{
			name:    "pending attachment not ready",
			desired: models.VolumeMoveAttachmentStateBridged,
			attachments: []*netappv1.TridentVolumeMoveAttachmentStatus{
				attachment(models.VolumeMoveAttachmentStateBridged),
				attachment(models.VolumeMoveAttachmentStatePending),
			},
			assertErr: assert.NoError,
		},
		{
			name:        "nil attachment",
			desired:     models.VolumeMoveAttachmentStateBridged,
			attachments: []*netappv1.TridentVolumeMoveAttachmentStatus{nil},
			assertErr:   errContains("attachment status is nil"),
		},
		{
			name:    "failed attachment",
			desired: models.VolumeMoveAttachmentStateMigrated,
			attachments: []*netappv1.TridentVolumeMoveAttachmentStatus{
				attachment(models.VolumeMoveAttachmentStateFailed),
			},
			assertErr: errContains(`attachment update on node "node-1" failed`),
		},
	}

	controller := &TridentCrdController{}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ready, err := controller.attachmentsReady(ctx(), tc.desired,
				&netappv1.TridentVolumeMoveStatus{Attachments: tc.attachments})
			assert.Equal(t, tc.wantReady, ready, "readiness must reflect every attachment's state")
			tc.assertErr(t, err, "attachmentsReady must return the expected error")
		})
	}
}
