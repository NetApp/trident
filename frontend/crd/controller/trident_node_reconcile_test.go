// Copyright 2026 NetApp, Inc. All Rights Reserved.

package controller

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/cache"

	"github.com/netapp/trident/frontend"
	controllerhelpers "github.com/netapp/trident/frontend/csi/controller_helpers"
	. "github.com/netapp/trident/logging"
	mockcore "github.com/netapp/trident/mocks/mock_core"
	mockfrontend "github.com/netapp/trident/mocks/mock_frontend"
	tridentv1 "github.com/netapp/trident/persistent_store/crd/apis/netapp/v1"
	tridentlisters "github.com/netapp/trident/persistent_store/crd/client/listers/netapp/v1"
)

// fakeNodeReconcilerFrontend is a frontend.Plugin that also implements controllerhelpers.TridentNodeReconciler.
// It records the TridentNode CRs it is asked to reconcile and returns reconcileErr.
type fakeNodeReconcilerFrontend struct {
	reconciled   []*tridentv1.TridentNode
	reconcileErr error
}

func (f *fakeNodeReconcilerFrontend) Activate() error   { return nil }
func (f *fakeNodeReconcilerFrontend) Deactivate() error { return nil }
func (f *fakeNodeReconcilerFrontend) GetName() string   { return controllerhelpers.KubernetesHelper }
func (f *fakeNodeReconcilerFrontend) Version() string   { return "test" }

func (f *fakeNodeReconcilerFrontend) ReconcileTridentNode(_ context.Context, nodeCR *tridentv1.TridentNode) error {
	f.reconciled = append(f.reconciled, nodeCR)
	return f.reconcileErr
}

var (
	_ frontend.Plugin                         = (*fakeNodeReconcilerFrontend)(nil)
	_ controllerhelpers.TridentNodeReconciler = (*fakeNodeReconcilerFrontend)(nil)
)

// errIndexer is a cache.Indexer whose keyed and namespaced lookups fail with err, so a lister built on it
// returns a non-NotFound error from Get and from a namespaced List.
type errIndexer struct {
	cache.Indexer
	err error
}

func (e *errIndexer) GetByKey(string) (interface{}, bool, error) { return nil, false, e.err }

func (e *errIndexer) Index(string, interface{}) ([]interface{}, error) { return nil, e.err }

func newErrIndexer(err error) *errIndexer {
	return &errIndexer{Indexer: cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{}), err: err}
}

// newTridentNodeLister returns a TridentNode lister that holds nodes.
func newTridentNodeLister(t *testing.T, nodes ...*tridentv1.TridentNode) tridentlisters.TridentNodeLister {
	t.Helper()
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	for _, node := range nodes {
		require.NoError(t, indexer.Add(node), "the TridentNode must be added to the indexer")
	}
	return tridentlisters.NewTridentNodeLister(indexer)
}

// TestHandleTridentNode pins that handleTridentNode reconciles an existing TridentNode CR through the Kubernetes
// helper frontend (falling back to the plain CSI helper), ignores a CR that is gone, and returns every lookup,
// frontend, and reconcile error so the work item is retried.
func TestHandleTridentNode(t *testing.T) {
	const (
		nodeNamespace = "trident"
		workerNode    = "worker-1"
	)
	nodeCR := &tridentv1.TridentNode{
		ObjectMeta: metav1.ObjectMeta{Name: workerNode, Namespace: nodeNamespace, UID: "4d2f-node-uid"},
		NodeName:   workerNode,
		IQN:        "iqn.1993-08.org.debian:01:worker1",
	}
	reqCtx := GenerateRequestContext(context.Background(), "", ContextSourceCRD, WorkflowCRReconcile, LogLayerCRDFrontend)
	reconcileFailed := fmt.Errorf("node registration rejected")
	listerFailed := fmt.Errorf("indexer unavailable")

	tests := []struct {
		name           string
		key            string
		ctx            context.Context
		lister         func(t *testing.T) tridentlisters.TridentNodeLister
		setupMocks     func(o *mockcore.MockOrchestrator, mockCtrl *gomock.Controller, f *fakeNodeReconcilerFrontend)
		reconcileErr   error
		wantReconciled int
		assertErr      assert.ErrorAssertionFunc
	}{
		{
			name:   "invalid key is returned without a frontend lookup",
			key:    "trident/worker-1/extra",
			ctx:    reqCtx,
			lister: func(t *testing.T) tridentlisters.TridentNodeLister { return newTridentNodeLister(t, nodeCR) },
			setupMocks: func(o *mockcore.MockOrchestrator, _ *gomock.Controller, _ *fakeNodeReconcilerFrontend) {
				o.EXPECT().GetFrontend(gomock.Any(), gomock.Any()).Times(0)
			},
			assertErr: assert.Error,
		},
		{
			name:   "CR no longer exists is not an error",
			key:    nodeNamespace + "/" + workerNode,
			ctx:    reqCtx,
			lister: func(t *testing.T) tridentlisters.TridentNodeLister { return newTridentNodeLister(t) },
			setupMocks: func(o *mockcore.MockOrchestrator, _ *gomock.Controller, _ *fakeNodeReconcilerFrontend) {
				o.EXPECT().GetFrontend(gomock.Any(), gomock.Any()).Times(0)
			},
			assertErr: assert.NoError,
		},
		{
			name: "lister error other than not found is returned",
			key:  nodeNamespace + "/" + workerNode,
			ctx:  reqCtx,
			lister: func(*testing.T) tridentlisters.TridentNodeLister {
				return tridentlisters.NewTridentNodeLister(newErrIndexer(listerFailed))
			},
			setupMocks: func(o *mockcore.MockOrchestrator, _ *gomock.Controller, _ *fakeNodeReconcilerFrontend) {
				o.EXPECT().GetFrontend(gomock.Any(), gomock.Any()).Times(0)
			},
			assertErr: func(t assert.TestingT, err error, msgAndArgs ...any) bool {
				return assert.ErrorIs(t, err, listerFailed, msgAndArgs...)
			},
		},
		{
			name:   "Kubernetes helper reconciles the node",
			key:    nodeNamespace + "/" + workerNode,
			ctx:    reqCtx,
			lister: func(t *testing.T) tridentlisters.TridentNodeLister { return newTridentNodeLister(t, nodeCR) },
			setupMocks: func(o *mockcore.MockOrchestrator, _ *gomock.Controller, f *fakeNodeReconcilerFrontend) {
				o.EXPECT().GetFrontend(reqCtx, controllerhelpers.KubernetesHelper).Return(f, nil).Times(1)
				o.EXPECT().GetFrontend(reqCtx, controllerhelpers.PlainCSIHelper).Times(0)
			},
			wantReconciled: 1,
			assertErr:      assert.NoError,
		},
		{
			name:   "nil context falls back to a background context",
			key:    nodeNamespace + "/" + workerNode,
			ctx:    nil,
			lister: func(t *testing.T) tridentlisters.TridentNodeLister { return newTridentNodeLister(t, nodeCR) },
			setupMocks: func(o *mockcore.MockOrchestrator, _ *gomock.Controller, f *fakeNodeReconcilerFrontend) {
				o.EXPECT().GetFrontend(context.Background(), controllerhelpers.KubernetesHelper).Return(f, nil).Times(1)
			},
			wantReconciled: 1,
			assertErr:      assert.NoError,
		},
		{
			name:   "plain CSI helper is used when the Kubernetes helper is missing",
			key:    nodeNamespace + "/" + workerNode,
			ctx:    reqCtx,
			lister: func(t *testing.T) tridentlisters.TridentNodeLister { return newTridentNodeLister(t, nodeCR) },
			setupMocks: func(o *mockcore.MockOrchestrator, _ *gomock.Controller, f *fakeNodeReconcilerFrontend) {
				gomock.InOrder(
					o.EXPECT().GetFrontend(reqCtx, controllerhelpers.KubernetesHelper).
						Return(nil, fmt.Errorf("frontend k8s_csi_helper not found")).Times(1),
					o.EXPECT().GetFrontend(reqCtx, controllerhelpers.PlainCSIHelper).Return(f, nil).Times(1),
				)
			},
			wantReconciled: 1,
			assertErr:      assert.NoError,
		},
		{
			name:   "no helper frontend is returned as an error",
			key:    nodeNamespace + "/" + workerNode,
			ctx:    reqCtx,
			lister: func(t *testing.T) tridentlisters.TridentNodeLister { return newTridentNodeLister(t, nodeCR) },
			setupMocks: func(o *mockcore.MockOrchestrator, _ *gomock.Controller, _ *fakeNodeReconcilerFrontend) {
				o.EXPECT().GetFrontend(reqCtx, controllerhelpers.KubernetesHelper).
					Return(nil, fmt.Errorf("frontend k8s_csi_helper not found")).Times(1)
				o.EXPECT().GetFrontend(reqCtx, controllerhelpers.PlainCSIHelper).
					Return(nil, fmt.Errorf("frontend plain_csi_helper not found")).Times(1)
			},
			assertErr: func(t assert.TestingT, err error, msgAndArgs ...any) bool {
				return assert.ErrorContains(t, err, "plain_csi_helper not found", msgAndArgs...)
			},
		},
		{
			name:   "frontend that cannot reconcile nodes is an error",
			key:    nodeNamespace + "/" + workerNode,
			ctx:    reqCtx,
			lister: func(t *testing.T) tridentlisters.TridentNodeLister { return newTridentNodeLister(t, nodeCR) },
			setupMocks: func(o *mockcore.MockOrchestrator, mockCtrl *gomock.Controller, _ *fakeNodeReconcilerFrontend) {
				o.EXPECT().GetFrontend(reqCtx, controllerhelpers.KubernetesHelper).
					Return(mockfrontend.NewMockPlugin(mockCtrl), nil).Times(1)
			},
			assertErr: func(t assert.TestingT, err error, msgAndArgs ...any) bool {
				return assert.ErrorContains(t, err, "does not implement TridentNodeReconciler", msgAndArgs...)
			},
		},
		{
			name:   "reconcile error is returned",
			key:    nodeNamespace + "/" + workerNode,
			ctx:    reqCtx,
			lister: func(t *testing.T) tridentlisters.TridentNodeLister { return newTridentNodeLister(t, nodeCR) },
			setupMocks: func(o *mockcore.MockOrchestrator, _ *gomock.Controller, f *fakeNodeReconcilerFrontend) {
				o.EXPECT().GetFrontend(reqCtx, controllerhelpers.KubernetesHelper).Return(f, nil).Times(1)
			},
			reconcileErr:   reconcileFailed,
			wantReconciled: 1,
			assertErr: func(t assert.TestingT, err error, msgAndArgs ...any) bool {
				return assert.ErrorIs(t, err, reconcileFailed, msgAndArgs...)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			controller, mockCtrl, orchestrator := setupBackendConfigTest(t)
			controller.nodesLister = tt.lister(t)
			reconciler := &fakeNodeReconcilerFrontend{reconcileErr: tt.reconcileErr}
			tt.setupMocks(orchestrator, mockCtrl, reconciler)

			err := controller.handleTridentNode(&KeyItem{
				key: tt.key, ctx: tt.ctx, event: EventUpdate, objectType: ObjectTypeTridentNode,
			})

			tt.assertErr(t, err, "handleTridentNode must report the outcome of the node reconcile")
			require.Len(t, reconciler.reconciled, tt.wantReconciled, "the node must be reconciled the expected number of times")
			for _, got := range reconciler.reconciled {
				assert.Equal(t, nodeCR, got, "the reconciler must receive the TridentNode CR from the lister")
			}
		})
	}
}
