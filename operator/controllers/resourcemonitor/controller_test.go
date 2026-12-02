// Copyright 2026 NetApp, Inc. All Rights Reserved.

package resourcemonitor

import (
	stderrors "errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/util/workqueue"

	"github.com/netapp/trident/operator/clients"
	"github.com/netapp/trident/operator/crd/client/clientset/versioned"
	"github.com/netapp/trident/utils/errors"
)

// fakeResourceHandler is a ResourceHandler whose Start and Reconcile results are set by the test. Reconcile
// records each work item it is given and signals reconciled.
type fakeResourceHandler struct {
	startErr     error
	reconcileErr error
	started      int
	reconciled   chan *WorkItem
}

func (h *fakeResourceHandler) Start(chan struct{}) error {
	h.started++
	return h.startErr
}

func (h *fakeResourceHandler) Reconcile(workItem *WorkItem) error {
	if h.reconciled != nil {
		h.reconciled <- workItem
	}
	return h.reconcileErr
}

func (h *fakeResourceHandler) GetResourceType() ResourceType {
	return ResourceTypeStorageClass
}

// newTestController returns a controller with one fake StorageClass handler and a fresh work queue.
func newTestController(t *testing.T, handler ResourceHandler) *Controller {
	t.Helper()
	c := &Controller{
		stopChan:         make(chan struct{}),
		resourceHandlers: map[ResourceType]ResourceHandler{ResourceTypeStorageClass: handler},
		workqueue:        workqueue.NewRateLimitingQueue(workqueue.DefaultControllerRateLimiter()),
	}
	t.Cleanup(c.workqueue.ShutDown)
	return c
}

// TestNewController pins that NewController registers the StorageClass handler against the given clients and
// wires an event recorder and a work queue.
func TestNewController(t *testing.T) {
	srv := newFakeAPIServer(t)
	kubeClient, err := kubernetes.NewForConfig(srv.restConfig())
	require.NoError(t, err, "a kube clientset must build from the fake server config")
	crdClient, err := versioned.NewForConfig(srv.restConfig())
	require.NoError(t, err, "a CRD clientset must build from the fake server config")
	clientFactory := &clients.Clients{KubeClient: kubeClient, CRDClient: crdClient}

	c, err := NewController(clientFactory)
	require.NoError(t, err, "NewController must succeed with real clientsets")
	t.Cleanup(c.workqueue.ShutDown)
	if broadcaster, ok := c.eventRecorder.(interface{ Shutdown() }); ok {
		t.Cleanup(broadcaster.Shutdown)
	}

	assert.Same(t, clientFactory, c.Clients, "the controller must keep the given clients")
	assert.NotNil(t, c.eventRecorder, "NewController must wire an event recorder")
	assert.NotNil(t, c.workqueue, "NewController must create a work queue")
	require.Len(t, c.resourceHandlers, 1, "exactly one resource handler must be registered")
	scHandler, ok := c.resourceHandlers[ResourceTypeStorageClass].(*StorageClassHandler)
	require.True(t, ok, "the StorageClass handler must be registered under its resource type")
	assert.Same(t, c, scHandler.controller, "the handler must report back to this controller")
}

// TestController_Activate pins that Activate starts every handler and then a worker that reconciles queued
// items, that a handler start failure is returned, and that Deactivate shuts the queue down.
func TestController_Activate(t *testing.T) {
	t.Run("handler start fails", func(t *testing.T) {
		handler := &fakeResourceHandler{startErr: stderrors.New("cache sync failed")}
		c := newTestController(t, handler)

		err := c.Activate()
		assert.ErrorContains(t, err, "failed to start handler for StorageClass", "a start failure must be returned")
		assert.ErrorContains(t, err, "cache sync failed", "the handler's own error must be kept")
		assert.Equal(t, 1, handler.started, "the handler must be started once")
		close(c.stopChan)
	})

	t.Run("worker reconciles queued items until deactivated", func(t *testing.T) {
		handler := &fakeResourceHandler{reconciled: make(chan *WorkItem, 1)}
		c := newTestController(t, handler)

		require.NoError(t, c.Activate(), "Activate must succeed when every handler starts")
		assert.Equal(t, 1, handler.started, "the handler must be started once")
		item := &WorkItem{ResourceType: ResourceTypeStorageClass, Key: "fsx-sc", Operation: OperationAdd}
		c.EnqueueWork(item)
		select {
		case got := <-handler.reconciled:
			assert.Same(t, item, got, "the worker must hand the queued item to its handler")
		case <-time.After(30 * time.Second):
			require.FailNow(t, "the worker must reconcile a queued item")
		}

		require.NoError(t, c.Deactivate(), "Deactivate must succeed")
		assert.True(t, c.workqueue.ShuttingDown(), "Deactivate must shut the work queue down")
		select {
		case <-c.stopChan:
		default:
			assert.Fail(t, "Deactivate must close the stop channel")
		}
	})
}

// TestController_ProcessNextWorkItem pins how each reconcile outcome is handled: success and unsupported
// configurations are forgotten, an incomplete reconcile is requeued at once, any other error is requeued with
// rate limiting, and items that cannot be handled are dropped.
func TestController_ProcessNextWorkItem(t *testing.T) {
	item := &WorkItem{ResourceType: ResourceTypeStorageClass, Key: "fsx-sc", Operation: OperationUpdate}

	tests := []struct {
		name         string
		queued       any
		reconcileErr error
		wantLen      int
		wantRequeues int
		wantCalls    int
		// delayedAdd is set when the item goes back on the queue after a rate-limit delay, so the queue length
		// right after processing is not checked.
		delayedAdd bool
	}{
		{name: "successful reconcile", queued: item, wantCalls: 1},
		{
			name: "unsupported configuration is not requeued", queued: item, wantCalls: 1,
			reconcileErr: errors.UnsupportedConfigError("required parameter fsxFilesystemID is missing"),
		},
		{
			name: "incomplete reconcile is requeued at once", queued: item, wantCalls: 1, wantLen: 1, wantRequeues: 1,
			reconcileErr: errors.ReconcileIncompleteError("configurator not ready"),
		},
		{
			name: "failed reconcile is requeued with rate limiting", queued: item, wantCalls: 1, wantRequeues: 2,
			reconcileErr: stderrors.New("API unavailable"), delayedAdd: true,
		},
		{name: "item that is not a WorkItem is dropped", queued: "fsx-sc"},
		{
			name:   "item without a handler is dropped",
			queued: &WorkItem{ResourceType: ResourceType("PersistentVolume"), Key: "pv1"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			handler := &fakeResourceHandler{reconcileErr: tc.reconcileErr, reconciled: make(chan *WorkItem, 1)}
			c := newTestController(t, handler)
			// The item starts with one recorded requeue, so forgetting it is observable.
			limiter := workqueue.DefaultControllerRateLimiter()
			limiter.When(tc.queued)
			c.workqueue = workqueue.NewRateLimitingQueue(limiter)
			t.Cleanup(c.workqueue.ShutDown)
			c.workqueue.Add(tc.queued)

			assert.True(t, c.processNextWorkItem(), "a processed item must keep the worker running")
			assert.Len(t, handler.reconciled, tc.wantCalls, "only a handled WorkItem may reach the handler")
			if !tc.delayedAdd {
				assert.Equal(t, tc.wantLen, c.workqueue.Len(), "only an incomplete reconcile may requeue at once")
			}
			assert.Equal(t, tc.wantRequeues, c.workqueue.NumRequeues(tc.queued),
				"only a retried item may keep its requeue count, and only a failure may add to it")
		})
	}

	t.Run("shut down queue stops the worker", func(t *testing.T) {
		c := newTestController(t, &fakeResourceHandler{})
		c.workqueue.ShutDown()

		assert.False(t, c.processNextWorkItem(), "a shut down queue must stop the worker")
	})
}
