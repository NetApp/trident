// Copyright 2026 NetApp, Inc. All Rights Reserved.

package crd

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ktesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"

	"github.com/netapp/trident/config"
	"github.com/netapp/trident/core/node"
	tridentv1 "github.com/netapp/trident/persistent_store/crd/apis/netapp/v1"
	faketridentclient "github.com/netapp/trident/persistent_store/crd/client/clientset/versioned/fake"
	listerv1 "github.com/netapp/trident/persistent_store/crd/client/listers/netapp/v1"
	"github.com/netapp/trident/utils/errors"
	"github.com/netapp/trident/utils/models"
)

func fakeTVM(namespace, name string, attachments []*tridentv1.TridentVolumeMoveAttachmentStatus) *tridentv1.TridentVolumeMove {
	return &tridentv1.TridentVolumeMove{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Status: tridentv1.TridentVolumeMoveStatus{
			State:       models.VolumeMoveStateNodeStaging,
			Attachments: attachments,
		},
	}
}

// TestUpdateTridentVolumeMoveAttachmentStatus_DoesNotClobberSiblings verifies
// that when one node updates its own attachment entry, sibling nodes' entries
// are preserved because the function re-reads the resource from the API before
// writing.
func TestUpdateTridentVolumeMoveAttachmentStatus_DoesNotClobberSiblings(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// API state: node-1 already Bridged, node-2 still Pending.
	tvm := fakeTVM(testNamespace, "test-tvm", []*tridentv1.TridentVolumeMoveAttachmentStatus{
		{NodeName: "node-1", State: models.VolumeMoveAttachmentStateBridged, Message: "bridged by node-1"},
		{NodeName: "node-2", State: models.VolumeMoveAttachmentStatePending},
	})

	crdClient := faketridentclient.NewSimpleClientset(tvm)
	controller := &TridentNodeCrdController{
		crdClientset: crdClient,
		nodeName:     "node-2",
	}

	// Simulate the handler having set node-2 to Bridged in the local (cache) copy.
	localTVM := tvm.DeepCopy()
	localAttach := localTVM.Status.AttachmentStatus("node-2")
	require.NotNil(t, localAttach)
	localAttach.State = models.VolumeMoveAttachmentStateBridged
	localAttach.Message = "bridged by node-2"

	err := controller.updateTridentVolumeMoveAttachmentStatus(ctx, localTVM)
	require.NoError(t, err)

	got, err := crdClient.TridentV1().TridentVolumeMoves(testNamespace).Get(ctx, "test-tvm", metav1.GetOptions{})
	require.NoError(t, err)

	node1 := got.Status.AttachmentStatus("node-1")
	require.NotNil(t, node1, "node-1 attachment must exist")
	assert.Equal(t, models.VolumeMoveAttachmentStateBridged, node1.State,
		"node-1 must not be clobbered by node-2's update")
	assert.Equal(t, "bridged by node-1", node1.Message)

	node2 := got.Status.AttachmentStatus("node-2")
	require.NotNil(t, node2, "node-2 attachment must exist")
	assert.Equal(t, models.VolumeMoveAttachmentStateBridged, node2.State)
	assert.Equal(t, "bridged by node-2", node2.Message)
}

// TestUpdateTridentVolumeMoveAttachmentStatus_RetriesOnConflict verifies that
// a 409 Conflict from the API server is retried transparently rather than
// propagated as an error.
func TestUpdateTridentVolumeMoveAttachmentStatus_RetriesOnConflict(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	tvm := fakeTVM(testNamespace, "test-tvm", []*tridentv1.TridentVolumeMoveAttachmentStatus{
		{NodeName: "node-1", State: models.VolumeMoveAttachmentStatePending},
	})

	crdClient := faketridentclient.NewSimpleClientset(tvm)

	var updateStatusCalls int32
	crdClient.PrependReactor("update", "tridentvolumemoves", func(action ktesting.Action) (bool, runtime.Object, error) {
		if action.GetSubresource() != "status" {
			return false, nil, nil
		}
		call := atomic.AddInt32(&updateStatusCalls, 1)
		if call == 1 {
			return true, nil, apierrors.NewConflict(
				schema.GroupResource{Group: "trident.netapp.io", Resource: "tridentvolumemoves"},
				"test-tvm",
				fmt.Errorf("the object has been modified"),
			)
		}
		return false, nil, nil // fall through to default handler
	})

	controller := &TridentNodeCrdController{
		crdClientset: crdClient,
		nodeName:     "node-1",
	}

	localTVM := tvm.DeepCopy()
	localAttach := localTVM.Status.AttachmentStatus("node-1")
	require.NotNil(t, localAttach)
	localAttach.State = models.VolumeMoveAttachmentStateBridged
	localAttach.Message = "bridged"

	err := controller.updateTridentVolumeMoveAttachmentStatus(ctx, localTVM)
	require.NoError(t, err, "should succeed after retrying the 409 conflict")

	assert.Equal(t, int32(2), atomic.LoadInt32(&updateStatusCalls),
		"UpdateStatus should be called twice: 1 conflict + 1 success")

	got, err := crdClient.TridentV1().TridentVolumeMoves(testNamespace).Get(ctx, "test-tvm", metav1.GetOptions{})
	require.NoError(t, err)

	node1 := got.Status.AttachmentStatus("node-1")
	require.NotNil(t, node1)
	assert.Equal(t, models.VolumeMoveAttachmentStateBridged, node1.State)
}

// TestUpdateTridentVolumeMoveAttachmentStatus_NotFound verifies that a
// NotFound error from the API (TVM deleted) is surfaced correctly and not
// retried.
func TestUpdateTridentVolumeMoveAttachmentStatus_NotFound(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	tvm := fakeTVM(testNamespace, "test-tvm", []*tridentv1.TridentVolumeMoveAttachmentStatus{
		{NodeName: "node-1", State: models.VolumeMoveAttachmentStatePending},
	})

	// Don't seed the fake — the TVM does not exist in the API.
	crdClient := faketridentclient.NewSimpleClientset()
	controller := &TridentNodeCrdController{
		crdClientset: crdClient,
		nodeName:     "node-1",
	}

	localTVM := tvm.DeepCopy()
	localAttach := localTVM.Status.AttachmentStatus("node-1")
	require.NotNil(t, localAttach)
	localAttach.State = models.VolumeMoveAttachmentStateBridged

	err := controller.updateTridentVolumeMoveAttachmentStatus(ctx, localTVM)
	require.Error(t, err)
	assert.True(t, errors.IsNotFoundError(err),
		"error should be a NotFoundError, got: %v", err)
}

// TestUpdateTridentVolumeMoveAttachmentStatus_Errors pins that a node missing from the local TVM copy
// fails with a NotFoundError before any API call, and that an attachment missing from the fresh API
// copy or a TVM read failure is requeued instead of written.
func TestUpdateTridentVolumeMoveAttachmentStatus_Errors(t *testing.T) {
	isDeferred := func(t assert.TestingT, err error, msgAndArgs ...any) bool {
		return assert.True(t, errors.IsReconcileDeferredError(err), "expected ReconcileDeferredError, got: %v", err)
	}

	tests := []struct {
		name      string
		apiTVM    *tridentv1.TridentVolumeMove
		localTVM  *tridentv1.TridentVolumeMove
		getErr    error
		assertErr assert.ErrorAssertionFunc
		wantNoAPI bool
	}{
		{
			name: "local attachment missing",
			localTVM: fakeTVM(testNamespace, "test-tvm", []*tridentv1.TridentVolumeMoveAttachmentStatus{
				{NodeName: "node-2", State: models.VolumeMoveAttachmentStatePending},
			}),
			assertErr: func(t assert.TestingT, err error, msgAndArgs ...any) bool {
				return assert.True(t, errors.IsNotFoundError(err), "expected NotFoundError, got: %v", err)
			},
			wantNoAPI: true,
		},
		{
			// The API copy no longer lists this node, while the local copy still does.
			name: "fresh attachment missing",
			apiTVM: fakeTVM(testNamespace, "test-tvm", []*tridentv1.TridentVolumeMoveAttachmentStatus{
				{NodeName: "node-2", State: models.VolumeMoveAttachmentStatePending},
			}),
			localTVM: fakeTVM(testNamespace, "test-tvm", []*tridentv1.TridentVolumeMoveAttachmentStatus{
				{NodeName: "node-1", State: models.VolumeMoveAttachmentStateBridged},
			}),
			assertErr: isDeferred,
		},
		{
			name: "TVM get error",
			apiTVM: fakeTVM(testNamespace, "test-tvm", []*tridentv1.TridentVolumeMoveAttachmentStatus{
				{NodeName: "node-1", State: models.VolumeMoveAttachmentStatePending},
			}),
			localTVM: fakeTVM(testNamespace, "test-tvm", []*tridentv1.TridentVolumeMoveAttachmentStatus{
				{NodeName: "node-1", State: models.VolumeMoveAttachmentStatePending},
			}),
			getErr: fmt.Errorf("api unavailable"),
			assertErr: func(t assert.TestingT, err error, msgAndArgs ...any) bool {
				return isDeferred(t, err, msgAndArgs...) &&
					assert.ErrorContains(t, err, "api unavailable", "the API error must be preserved")
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var objects []runtime.Object
			if tc.apiTVM != nil {
				objects = append(objects, tc.apiTVM)
			}
			crdClient := faketridentclient.NewSimpleClientset(objects...)
			if tc.getErr != nil {
				crdClient.PrependReactor("get", "tridentvolumemoves",
					func(ktesting.Action) (bool, runtime.Object, error) {
						return true, nil, tc.getErr
					})
			}
			controller := &TridentNodeCrdController{
				crdClientset: crdClient,
				nodeName:     "node-1",
			}

			err := controller.updateTridentVolumeMoveAttachmentStatus(context.Background(), tc.localTVM)
			tc.assertErr(t, err, "the attachment status update must fail with the expected error")
			if tc.wantNoAPI {
				assert.Empty(t, crdClient.Actions(), "a missing local attachment must not reach the API")
			}
			for _, action := range crdClient.Actions() {
				assert.NotEqual(t, "update", action.GetVerb(),
					"a failed attachment status update must not write the TVM")
			}
		})
	}
}

// TestHandleTridentVolumeMove pins that the node handler grafts or prunes the node's attachment with
// the TVM's access info according to the TVM and attachment state, and records the outcome only on
// this node's attachment.
func TestHandleTridentVolumeMove(t *testing.T) {
	const tvmName = "pvc-123"
	targetInfo := &models.VolumeAccessInfo{MountOptions: "target"}
	initialInfo := &models.VolumeAccessInfo{MountOptions: "initial"}
	targetGraft := []node.GraftRequest{{VolumeAccessInfo: *targetInfo, Protocol: config.Block}}
	targetPrune := []node.PruneRequest{{VolumeAccessInfo: *targetInfo, Protocol: config.Block}}
	detachPrunes := []node.PruneRequest{
		{VolumeAccessInfo: *targetInfo, Protocol: config.Block},
		{VolumeAccessInfo: *initialInfo, Protocol: config.Block},
	}
	isDeferred := func(t assert.TestingT, err error, msgAndArgs ...any) bool {
		return assert.True(t, errors.IsReconcileDeferredError(err), "expected ReconcileDeferredError, got: %v", err)
	}

	newTVM := func(
		state models.VolumeMoveState, attachState models.VolumeMoveAttachmentState,
	) *tridentv1.TridentVolumeMove {
		tvm := fakeTVM(testNamespace, tvmName, []*tridentv1.TridentVolumeMoveAttachmentStatus{
			{NodeName: "other-node", State: models.VolumeMoveAttachmentStatePending},
			{NodeName: testNodeName, State: attachState},
		})
		tvm.Status.State = state
		tvm.Status.TargetAccessInfo = targetInfo
		return tvm
	}

	tests := []struct {
		name string
		key  string
		tvm  *tridentv1.TridentVolumeMove
		// skipAPI keeps the TVM out of the clientset so the status update fails.
		skipAPI         bool
		graftErr        error
		pruneErr        error
		assertErr       assert.ErrorAssertionFunc
		expectedGrafts  []node.GraftRequest
		expectedPrunes  []node.PruneRequest
		expectedState   models.VolumeMoveAttachmentState
		expectedMessage string
	}{
		{
			name:      "InvalidKey",
			key:       "a/b/c",
			assertErr: assert.NoError,
		},
		{
			name:      "NotFound",
			key:       testNamespace + "/missing",
			assertErr: assert.NoError,
		},
		{
			name: "NoAttachments",
			tvm: func() *tridentv1.TridentVolumeMove {
				tvm := newTVM(models.VolumeMoveStateNodeStaging, "")
				tvm.Status.Attachments = nil
				return tvm
			}(),
			assertErr: isDeferred,
		},
		{
			name: "NoTargetAccessInfo",
			tvm: func() *tridentv1.TridentVolumeMove {
				tvm := newTVM(models.VolumeMoveStateNodeStaging, models.VolumeMoveAttachmentStatePending)
				tvm.Status.TargetAccessInfo = nil
				return tvm
			}(),
			assertErr: isDeferred,
		},
		{
			name: "NodeNotInAttachments",
			tvm: func() *tridentv1.TridentVolumeMove {
				tvm := newTVM(models.VolumeMoveStateNodeStaging, models.VolumeMoveAttachmentStatePending)
				tvm.Status.Attachments = tvm.Status.Attachments[:1]
				return tvm
			}(),
			assertErr: assert.NoError,
		},
		{
			name:          "PendingWhileNotNodeStaging",
			tvm:           newTVM(models.VolumeMoveStateControllerStaging, models.VolumeMoveAttachmentStatePending),
			assertErr:     isDeferred,
			expectedState: models.VolumeMoveAttachmentStatePending,
		},
		{
			name:            "PendingGraftSucceeds",
			tvm:             newTVM(models.VolumeMoveStateNodeStaging, models.VolumeMoveAttachmentStatePending),
			assertErr:       assert.NoError,
			expectedGrafts:  targetGraft,
			expectedState:   models.VolumeMoveAttachmentStateBridged,
			expectedMessage: "Successfully bridged attachment",
		},
		{
			name:            "PendingGraftRetryableError",
			tvm:             newTVM(models.VolumeMoveStateNodeStaging, models.VolumeMoveAttachmentStatePending),
			graftErr:        fmt.Errorf("transient graft failure"),
			assertErr:       isDeferred,
			expectedGrafts:  targetGraft,
			expectedState:   models.VolumeMoveAttachmentStatePending,
			expectedMessage: "transient graft failure",
		},
		{
			name:            "PendingGraftTerminalError",
			tvm:             newTVM(models.VolumeMoveStateNodeStaging, models.VolumeMoveAttachmentStatePending),
			graftErr:        errors.AuthError("login failed"),
			assertErr:       assert.NoError,
			expectedGrafts:  targetGraft,
			expectedState:   models.VolumeMoveAttachmentStateFailed,
			expectedMessage: "login failed",
		},
		{
			name:          "BridgedWhileNotNodeUnstaging",
			tvm:           newTVM(models.VolumeMoveStateMoving, models.VolumeMoveAttachmentStateBridged),
			assertErr:     isDeferred,
			expectedState: models.VolumeMoveAttachmentStateBridged,
		},
		{
			name:            "BridgedPruneSucceeds",
			tvm:             newTVM(models.VolumeMoveStateNodeUnstaging, models.VolumeMoveAttachmentStateBridged),
			assertErr:       assert.NoError,
			expectedPrunes:  targetPrune,
			expectedState:   models.VolumeMoveAttachmentStateMigrated,
			expectedMessage: "Successfully migrated attachment",
		},
		{
			name:            "BridgedPruneRetryableError",
			tvm:             newTVM(models.VolumeMoveStateNodeUnstaging, models.VolumeMoveAttachmentStateBridged),
			pruneErr:        fmt.Errorf("transient prune failure"),
			assertErr:       isDeferred,
			expectedPrunes:  targetPrune,
			expectedState:   models.VolumeMoveAttachmentStateBridged,
			expectedMessage: "transient prune failure",
		},
		{
			name:            "BridgedPruneTerminalError",
			tvm:             newTVM(models.VolumeMoveStateNodeUnstaging, models.VolumeMoveAttachmentStateBridged),
			pruneErr:        errors.TerminalReconciliationError("prune halted"),
			assertErr:       assert.NoError,
			expectedPrunes:  targetPrune,
			expectedState:   models.VolumeMoveAttachmentStateFailed,
			expectedMessage: "prune halted",
		},
		{
			name: "DetachedCleanupSucceeds",
			tvm: func() *tridentv1.TridentVolumeMove {
				tvm := newTVM(models.VolumeMoveStateNodeStaging, models.VolumeMoveAttachmentStateDetached)
				tvm.Status.InitialAccessInfo = initialInfo
				return tvm
			}(),
			assertErr:       assert.NoError,
			expectedPrunes:  detachPrunes,
			expectedState:   models.VolumeMoveAttachmentStateCleaned,
			expectedMessage: "Attachment detached during an active move; stale attachment removed.",
		},
		{
			name: "DetachedCleanupFails",
			tvm: func() *tridentv1.TridentVolumeMove {
				tvm := newTVM(models.VolumeMoveStateNodeStaging, models.VolumeMoveAttachmentStateDetached)
				tvm.Status.InitialAccessInfo = initialInfo
				return tvm
			}(),
			pruneErr:        fmt.Errorf("prune failed"),
			assertErr:       assert.NoError,
			expectedPrunes:  detachPrunes,
			expectedState:   models.VolumeMoveAttachmentStateFailed,
			expectedMessage: `Could not cleanup stale attachment for volume "pvc-123"`,
		},
		{
			name:          "MigratedIsNoOp",
			tvm:           newTVM(models.VolumeMoveStateNodeUnstaging, models.VolumeMoveAttachmentStateMigrated),
			assertErr:     assert.NoError,
			expectedState: models.VolumeMoveAttachmentStateMigrated,
		},
		{
			name:          "CleanedIsNoOp",
			tvm:           newTVM(models.VolumeMoveStateNodeUnstaging, models.VolumeMoveAttachmentStateCleaned),
			assertErr:     assert.NoError,
			expectedState: models.VolumeMoveAttachmentStateCleaned,
		},
		{
			name: "FailedIsTerminal",
			tvm:  newTVM(models.VolumeMoveStateNodeStaging, models.VolumeMoveAttachmentStateFailed),
			assertErr: func(t assert.TestingT, err error, msgAndArgs ...any) bool {
				return assert.True(t, errors.IsTerminalReconciliationError(err),
					"expected TerminalReconciliationError, got: %v", err)
			},
			expectedState: models.VolumeMoveAttachmentStateFailed,
		},
		{
			name:    "StatusUpdateFails",
			tvm:     newTVM(models.VolumeMoveStateNodeStaging, models.VolumeMoveAttachmentStatePending),
			skipAPI: true,
			assertErr: func(t assert.TestingT, err error, msgAndArgs ...any) bool {
				return assert.True(t, errors.IsNotFoundError(err), "expected NotFoundError, got: %v", err)
			},
			expectedGrafts: targetGraft,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			orchestrator := &fakeNodeOrchestrator{
				graftErrs: map[string]error{tvmName: tc.graftErr},
				pruneErrs: map[string]error{tvmName: tc.pruneErr},
			}
			controller, err := newTestTridentNodeCrdController(t, testNodeName)
			require.NoError(t, err, "the node controller must build")
			controller.orchestrator = orchestrator
			if tc.tvm != nil {
				require.NoError(t, controller.tridentVolumeMoveInformer.GetIndexer().Add(tc.tvm),
					"the TVM must be added to the informer cache")
				if !tc.skipAPI {
					_, err := controller.crdClientset.TridentV1().TridentVolumeMoves(testNamespace).Create(
						context.Background(), tc.tvm, metav1.CreateOptions{})
					require.NoError(t, err, "the TVM must be created in the fake API")
				}
			}

			key := tc.key
			if key == "" {
				key = testNamespace + "/" + tvmName
			}
			err = controller.handleTridentVolumeMove(&KeyItem{
				key:        key,
				objectType: ObjectTypeTridentVolumeMove,
				event:      EventUpdate,
				ctx:        context.Background(),
			})
			tc.assertErr(t, err, "handleTridentVolumeMove must return the expected outcome")

			assert.Equal(t, tc.expectedGrafts, orchestrator.graftCalls,
				"the node must graft exactly the TVM's target access info as a block attachment")
			assert.Equal(t, tc.expectedPrunes, orchestrator.pruneCalls,
				"the node must prune exactly the expected access info as block attachments")
			for _, volumeID := range append(orchestrator.graftVolumes, orchestrator.pruneVolumes...) {
				assert.Equal(t, tvmName, volumeID, "graft and prune must target the TVM's volume")
			}

			if tc.expectedState == "" {
				return
			}
			got, err := controller.crdClientset.TridentV1().TridentVolumeMoves(testNamespace).Get(
				context.Background(), tvmName, metav1.GetOptions{})
			require.NoError(t, err, "the TVM must still be in the API")
			attach := got.Status.AttachmentStatus(testNodeName)
			require.NotNil(t, attach, "this node's attachment must remain in the TVM")
			assert.Equal(t, tc.expectedState, attach.State,
				"this node's attachment must land in the expected state")
			assert.Contains(t, attach.Message, tc.expectedMessage, "the attachment message must explain the outcome")

			other := got.Status.AttachmentStatus("other-node")
			require.NotNil(t, other, "the sibling attachment must remain in the TVM")
			assert.Equal(t, models.VolumeMoveAttachmentStatePending, other.State,
				"sibling attachment must be untouched")
		})
	}
}

// TestHandleTridentVolumeMoveNodeStagingAndUnstaging_NilTargetAccessInfo pins that node staging and
// unstaging reject a TVM without target access info before calling the orchestrator.
func TestHandleTridentVolumeMoveNodeStagingAndUnstaging_NilTargetAccessInfo(t *testing.T) {
	orchestrator := &fakeNodeOrchestrator{}
	controller := &TridentNodeCrdController{orchestrator: orchestrator, nodeName: testNodeName}
	tvm := fakeTVM(testNamespace, "pvc-123", nil)

	err := controller.handleTridentVolumeMoveNodeStaging(context.Background(), tvm)
	assert.True(t, errors.IsInvalidInputError(err), "expected InvalidInputError, got: %v", err)

	err = controller.handleTridentVolumeMoveNodeUnstaging(context.Background(), tvm)
	assert.True(t, errors.IsInvalidInputError(err), "expected InvalidInputError, got: %v", err)

	assert.Empty(t, orchestrator.graftCalls, "staging without target access info must not graft")
	assert.Empty(t, orchestrator.pruneCalls, "unstaging without target access info must not prune")
}

// TestHandleTridentVolumeMoveNodeDetachment pins that detachment cleanup prunes the target and then
// the initial access info when present, and joins their errors.
func TestHandleTridentVolumeMoveNodeDetachment(t *testing.T) {
	targetInfo := &models.VolumeAccessInfo{MountOptions: "target"}
	initialInfo := &models.VolumeAccessInfo{MountOptions: "initial"}

	tests := []struct {
		name           string
		targetInfo     *models.VolumeAccessInfo
		initialInfo    *models.VolumeAccessInfo
		pruneErr       error
		expectedPrunes []node.PruneRequest
		assertErr      assert.ErrorAssertionFunc
	}{
		{
			name:      "NoAccessInfo",
			assertErr: assert.NoError,
		},
		{
			name:           "OnlyTarget",
			targetInfo:     targetInfo,
			expectedPrunes: []node.PruneRequest{{VolumeAccessInfo: *targetInfo, Protocol: config.Block}},
			assertErr:      assert.NoError,
		},
		{
			name:           "OnlyInitial",
			initialInfo:    initialInfo,
			expectedPrunes: []node.PruneRequest{{VolumeAccessInfo: *initialInfo, Protocol: config.Block}},
			assertErr:      assert.NoError,
		},
		{
			name:        "BothFail",
			targetInfo:  targetInfo,
			initialInfo: initialInfo,
			pruneErr:    fmt.Errorf("prune failed"),
			expectedPrunes: []node.PruneRequest{
				{VolumeAccessInfo: *targetInfo, Protocol: config.Block},
				{VolumeAccessInfo: *initialInfo, Protocol: config.Block},
			},
			assertErr: func(t assert.TestingT, err error, msgAndArgs ...any) bool {
				return assert.ErrorContains(t, err, "prune failed", msgAndArgs...)
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			orchestrator := &fakeNodeOrchestrator{pruneErrs: map[string]error{"pvc-123": tc.pruneErr}}
			controller := &TridentNodeCrdController{orchestrator: orchestrator, nodeName: testNodeName}
			tvm := fakeTVM(testNamespace, "pvc-123", nil)
			tvm.Status.TargetAccessInfo = tc.targetInfo
			tvm.Status.InitialAccessInfo = tc.initialInfo

			err := controller.handleTridentVolumeMoveNodeDetachment(context.Background(), tvm)
			tc.assertErr(t, err, "detachment cleanup must return the joined prune errors")

			assert.Equal(t, tc.expectedPrunes, orchestrator.pruneCalls,
				"detachment cleanup must prune the target then the initial access info as block attachments")
			for _, volumeID := range orchestrator.pruneVolumes {
				assert.Equal(t, "pvc-123", volumeID, "prune must target the TVM's volume")
			}
		})
	}
}

// TestIsTerminalError pins which node-side errors stop the volume move instead of being retried.
func TestIsTerminalError(t *testing.T) {
	tests := []struct {
		name     string
		err      error
		expected bool
	}{
		{name: "AuthError", err: errors.AuthError("auth"), expected: true},
		{name: "TerminalReconciliationError", err: errors.TerminalReconciliationError("halt"), expected: true},
		{name: "InvalidInputError", err: errors.InvalidInputError("bad input"), expected: true},
		{name: "GenericError", err: fmt.Errorf("generic"), expected: false},
		{name: "ReconcileDeferredError", err: errors.ReconcileDeferredError("later"), expected: false},
	}

	controller := &TridentNodeCrdController{}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.expected, controller.isTerminalError(tc.err),
				"the terminal classification must match the error type")
		})
	}
}

// errGetIndexer is a cache.Indexer whose keyed lookups fail with err, so a lister built on it returns that
// error, which is not a NotFound error, from Get.
type errGetIndexer struct {
	cache.Indexer
	err error
}

func (e *errGetIndexer) GetByKey(string) (interface{}, bool, error) { return nil, false, e.err }

// TestHandleTridentVolumeMove_ListerErrorIsDeferred pins that a volume move lookup failure other than not found is
// returned as a deferred error that wraps the cause, so the node retries the move instead of dropping it.
func TestHandleTridentVolumeMove_ListerErrorIsDeferred(t *testing.T) {
	controller, err := newTestTridentNodeCrdController(t, testNodeName)
	require.NoError(t, err, "the test controller must be created")
	lookupFailed := fmt.Errorf("informer cache unavailable")
	controller.tridentVolumeMoveLister = listerv1.NewTridentVolumeMoveLister(&errGetIndexer{
		Indexer: cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{}), err: lookupFailed,
	})

	err = controller.handleTridentVolumeMove(&KeyItem{
		key: testNamespace + "/pvc-456", objectType: ObjectTypeTridentVolumeMove, event: EventUpdate,
		ctx: context.Background(),
	})

	assert.True(t, errors.IsReconcileDeferredError(err), "a transient lookup failure must be retried")
	assert.ErrorIs(t, err, lookupFailed, "the deferred error must carry the lookup failure")
}
