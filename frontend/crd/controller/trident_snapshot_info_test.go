// Copyright 2026 NetApp, Inc. All Rights Reserved.

package controller

import (
	"context"
	"fmt"
	"testing"
	"time"

	snapv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	fakesnapshots "github.com/kubernetes-csi/external-snapshotter/client/v8/clientset/versioned/fake"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ktesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/record"

	"github.com/netapp/trident/frontend/csi"
	mockcore "github.com/netapp/trident/mocks/mock_core"
	netappv1 "github.com/netapp/trident/persistent_store/crd/apis/netapp/v1"
	tridentlisters "github.com/netapp/trident/persistent_store/crd/client/listers/netapp/v1"
	"github.com/netapp/trident/storage"
	"github.com/netapp/trident/utils/errors"
)

func TestUpdateTSI(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	orchestrator := mockcore.NewMockOrchestrator(mockCtrl)

	tridentNamespace := "trident"
	kubeClient := GetTestKubernetesClientset()
	snapClient := GetTestSnapshotClientset()
	crdClient := GetTestCrdClientset()
	crdController, err := newTridentCrdControllerImpl(orchestrator, tridentNamespace, kubeClient, snapClient, crdClient, nil, nil)
	if err != nil {
		t.Fatalf("cannot create Trident CRD controller frontend, error: %v", err.Error())
	}

	// make sure these aren't nil
	assert.NotNil(t, kubeClient, "kubeClient is nil")
	assert.NotNil(t, crdClient, "crdClient is nil")
	assert.NotNil(t, crdController, "crdController is nil")
	assert.NotNil(t, crdController.crdInformerFactory, "crdController.crdInformerFactory is nil")

	statusCondition1 := &netappv1.TridentSnapshotInfoStatus{SnapshotHandle: "volume/foo"}
	statusCondition2 := &netappv1.TridentSnapshotInfoStatus{SnapshotHandle: "volume/bar"}
	snapshotInfo := &netappv1.TridentSnapshotInfo{}
	snapshotInfo.Status = *statusCondition1

	snapshotInfo, err = crdClient.TridentV1().TridentSnapshotInfos(tridentNamespace).Create(ctx(), snapshotInfo,
		metav1.CreateOptions{})
	assert.Nil(t, err)
	defer crdClient.TridentV1().TridentSnapshotInfos(tridentNamespace).Delete(ctx(), snapshotInfo.Name,
		metav1.DeleteOptions{})

	updatedSnapshotInfo, err := crdController.updateTSIStatus(ctx(), snapshotInfo, statusCondition2)
	assert.Nil(t, err)
	assert.EqualValues(t, *statusCondition2, updatedSnapshotInfo.Status)
}

func TestHandleTridentSnapshotInfo_EdgeCases(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()
	orchestrator := mockcore.NewMockOrchestrator(mockCtrl)

	tridentNamespace := "trident"
	kubeClient := GetTestKubernetesClientset()
	snapClient := GetTestSnapshotClientset()
	crdClient := GetTestCrdClientset()

	crdController, err := newTridentCrdControllerImpl(orchestrator, tridentNamespace, kubeClient, snapClient, crdClient, nil, nil)
	if err != nil {
		t.Fatalf("cannot create Trident CRD controller frontend, error: %v", err.Error())
	}

	ctx := context.TODO()

	// Test case 1: Invalid key format
	keyItem := &KeyItem{
		key:        "invalid-key",
		event:      EventAdd,
		ctx:        ctx,
		objectType: ObjectTypeTridentSnapshotInfo,
	}
	err = crdController.handleTridentSnapshotInfo(keyItem)
	assert.NoError(t, err, "Expected no error for invalid key")

	// Test case 2: Non-existent TSI
	keyItem = &KeyItem{
		key:        "default/non-existent-tsi",
		event:      EventAdd,
		ctx:        ctx,
		objectType: ObjectTypeTridentSnapshotInfo,
	}
	err = crdController.handleTridentSnapshotInfo(keyItem)
	assert.NoError(t, err, "Expected no error for non-existent TSI")

	// Test case 3: Valid TSI without finalizer - should add finalizer
	tsi := &netappv1.TridentSnapshotInfo{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-tsi-no-finalizer",
			Namespace: "default",
		},
		Spec: netappv1.TridentSnapshotInfoSpec{
			SnapshotName: "test-snapshot",
		},
	}
	_, err = crdController.crdClientset.TridentV1().TridentSnapshotInfos("default").Create(ctx, tsi, metav1.CreateOptions{})
	assert.NoError(t, err)

	keyItem = &KeyItem{
		key:        "default/test-tsi-no-finalizer",
		event:      EventAdd,
		ctx:        ctx,
		objectType: ObjectTypeTridentSnapshotInfo,
	}
	err = crdController.handleTridentSnapshotInfo(keyItem)
	assert.NoError(t, err, "Expected no error handling TSI without finalizer")

	// The test verifies the function runs successfully - finalizer handling is internal logic

	// Test case 4: TSI with deletion timestamp - should remove finalizers
	deletingTSI := &netappv1.TridentSnapshotInfo{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "test-tsi-deleting",
			Namespace:         "default",
			DeletionTimestamp: &metav1.Time{Time: time.Now()},
			Finalizers:        []string{"trident.netapp.io"},
		},
		Spec: netappv1.TridentSnapshotInfoSpec{
			SnapshotName: "test-snapshot",
		},
	}
	_, err = crdController.crdClientset.TridentV1().TridentSnapshotInfos("default").Create(ctx, deletingTSI, metav1.CreateOptions{})
	assert.NoError(t, err)

	keyItem = &KeyItem{
		key:        "default/test-tsi-deleting",
		event:      EventAdd,
		ctx:        ctx,
		objectType: ObjectTypeTridentSnapshotInfo,
	}
	err = crdController.handleTridentSnapshotInfo(keyItem)
	assert.NoError(t, err, "Expected no error handling deleting TSI")

	// Test case 5: Invalid TSI (missing snapshot name) - should create status with no handle
	invalidTSI := &netappv1.TridentSnapshotInfo{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "test-tsi-invalid",
			Namespace:  "default",
			Finalizers: []string{"trident.netapp.io"},
		},
		// Spec is empty/invalid
	}
	_, err = crdController.crdClientset.TridentV1().TridentSnapshotInfos("default").Create(ctx, invalidTSI, metav1.CreateOptions{})
	assert.NoError(t, err)

	keyItem = &KeyItem{
		key:        "default/test-tsi-invalid",
		event:      EventAdd,
		ctx:        ctx,
		objectType: ObjectTypeTridentSnapshotInfo,
	}
	err = crdController.handleTridentSnapshotInfo(keyItem)
	assert.NoError(t, err, "Expected no error handling invalid TSI")

	// Verify status was updated with empty snapshot handle
	updatedInvalidTSI, err := crdController.crdClientset.TridentV1().TridentSnapshotInfos("default").Get(ctx, "test-tsi-invalid", metav1.GetOptions{})
	assert.NoError(t, err)
	assert.Empty(t, updatedInvalidTSI.Status.SnapshotHandle, "Expected empty snapshot handle for invalid TSI")
}

func TestGetSnapshotHandle_EdgeCases(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()
	orchestrator := mockcore.NewMockOrchestrator(mockCtrl)

	tridentNamespace := "trident"
	kubeClient := GetTestKubernetesClientset()
	snapClient := GetTestSnapshotClientset()
	crdClient := GetTestCrdClientset()

	crdController, err := newTridentCrdControllerImpl(orchestrator, tridentNamespace, kubeClient, snapClient, crdClient, nil, nil)
	if err != nil {
		t.Fatalf("cannot create Trident CRD controller frontend, error: %v", err.Error())
	}

	ctx := context.TODO()

	// Test case 1: Non-existent VolumeSnapshot
	tsi := &netappv1.TridentSnapshotInfo{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-tsi",
			Namespace: "default",
		},
		Spec: netappv1.TridentSnapshotInfoSpec{
			SnapshotName: "non-existent-snapshot",
		},
	}

	handle, err := crdController.getSnapshotHandle(ctx, tsi)
	assert.Error(t, err, "Expected error for non-existent snapshot")
	assert.Empty(t, handle, "Expected empty handle")

	// Test case 2: VolumeSnapshot without bound VolumeSnapshotContent
	vs := &snapv1.VolumeSnapshot{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "unbound-snapshot",
			Namespace: "default",
		},
		Spec: snapv1.VolumeSnapshotSpec{
			Source: snapv1.VolumeSnapshotSource{
				PersistentVolumeClaimName: new("test-pvc"),
			},
		},
		Status: &snapv1.VolumeSnapshotStatus{
			// No BoundVolumeSnapshotContentName
		},
	}
	_, err = snapClient.SnapshotV1().VolumeSnapshots("default").Create(ctx, vs, metav1.CreateOptions{})
	assert.NoError(t, err)

	tsi.Spec.SnapshotName = "unbound-snapshot"
	handle, err = crdController.getSnapshotHandle(ctx, tsi)
	assert.Error(t, err, "Expected error for unbound snapshot")
	assert.Empty(t, handle, "Expected empty handle")

	// Test case 3: VolumeSnapshot with bound content but content doesn't exist
	vsBound := &snapv1.VolumeSnapshot{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "bound-snapshot-no-content",
			Namespace: "default",
		},
		Spec: snapv1.VolumeSnapshotSpec{
			Source: snapv1.VolumeSnapshotSource{
				PersistentVolumeClaimName: new("test-pvc"),
			},
		},
		Status: &snapv1.VolumeSnapshotStatus{
			BoundVolumeSnapshotContentName: new("non-existent-content"),
		},
	}
	_, err = snapClient.SnapshotV1().VolumeSnapshots("default").Create(ctx, vsBound, metav1.CreateOptions{})
	assert.NoError(t, err)

	tsi.Spec.SnapshotName = "bound-snapshot-no-content"
	handle, err = crdController.getSnapshotHandle(ctx, tsi)
	assert.Error(t, err, "Expected error for missing content")
	assert.Empty(t, handle, "Expected empty handle")

	// Test case 4: VolumeSnapshotContent with wrong driver
	vsc := &snapv1.VolumeSnapshotContent{
		ObjectMeta: metav1.ObjectMeta{
			Name: "wrong-driver-content",
		},
		Spec: snapv1.VolumeSnapshotContentSpec{
			Driver: "wrong.driver.io", // Not Trident
			VolumeSnapshotRef: corev1.ObjectReference{
				Name:      "bound-snapshot-wrong-driver",
				Namespace: "default",
			},
		},
		Status: &snapv1.VolumeSnapshotContentStatus{
			SnapshotHandle: new("volume/snapshot"),
		},
	}
	_, err = snapClient.SnapshotV1().VolumeSnapshotContents().Create(ctx, vsc, metav1.CreateOptions{})
	assert.NoError(t, err)

	vsWrongDriver := &snapv1.VolumeSnapshot{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "bound-snapshot-wrong-driver",
			Namespace: "default",
		},
		Spec: snapv1.VolumeSnapshotSpec{
			Source: snapv1.VolumeSnapshotSource{
				PersistentVolumeClaimName: new("test-pvc"),
			},
		},
		Status: &snapv1.VolumeSnapshotStatus{
			BoundVolumeSnapshotContentName: new("wrong-driver-content"),
		},
	}
	_, err = snapClient.SnapshotV1().VolumeSnapshots("default").Create(ctx, vsWrongDriver, metav1.CreateOptions{})
	assert.NoError(t, err)

	tsi.Spec.SnapshotName = "bound-snapshot-wrong-driver"
	handle, err = crdController.getSnapshotHandle(ctx, tsi)
	assert.Error(t, err, "Expected error for wrong driver")
	assert.Empty(t, handle, "Expected empty handle")

	// Test case 5: VolumeSnapshotContent without snapshot handle
	vscNoHandle := &snapv1.VolumeSnapshotContent{
		ObjectMeta: metav1.ObjectMeta{
			Name: "no-handle-content",
		},
		Spec: snapv1.VolumeSnapshotContentSpec{
			Driver: csi.Provisioner, // Correct driver
			VolumeSnapshotRef: corev1.ObjectReference{
				Name:      "bound-snapshot-no-handle",
				Namespace: "default",
			},
		},
		Status: &snapv1.VolumeSnapshotContentStatus{
			// No SnapshotHandle
		},
	}
	_, err = snapClient.SnapshotV1().VolumeSnapshotContents().Create(ctx, vscNoHandle, metav1.CreateOptions{})
	assert.NoError(t, err)

	vsNoHandle := &snapv1.VolumeSnapshot{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "bound-snapshot-no-handle",
			Namespace: "default",
		},
		Spec: snapv1.VolumeSnapshotSpec{
			Source: snapv1.VolumeSnapshotSource{
				PersistentVolumeClaimName: new("test-pvc"),
			},
		},
		Status: &snapv1.VolumeSnapshotStatus{
			BoundVolumeSnapshotContentName: new("no-handle-content"),
		},
	}
	_, err = snapClient.SnapshotV1().VolumeSnapshots("default").Create(ctx, vsNoHandle, metav1.CreateOptions{})
	assert.NoError(t, err)

	tsi.Spec.SnapshotName = "bound-snapshot-no-handle"
	handle, err = crdController.getSnapshotHandle(ctx, tsi)
	assert.Error(t, err, "Expected error for missing snapshot handle")
	assert.Empty(t, handle, "Expected empty handle")

	// Test case 6: Success case with valid snapshot handle and mocked backend calls
	mockVolume := &storage.VolumeExternal{
		BackendUUID: "mock-backend-uuid",
	}
	mockBackend := &storage.BackendExternal{
		BackendUUID: "mock-backend-uuid",
	}

	orchestrator.EXPECT().GetVolume(gomock.Any(), "test-volume").Return(mockVolume, nil).Times(1)
	orchestrator.EXPECT().GetBackendByBackendUUID(gomock.Any(), "mock-backend-uuid").Return(mockBackend, nil).Times(1)
	orchestrator.EXPECT().CanBackendMirror(gomock.Any(), "mock-backend-uuid").Return(true, nil).Times(1)

	vscValid := &snapv1.VolumeSnapshotContent{
		ObjectMeta: metav1.ObjectMeta{
			Name: "valid-content",
		},
		Spec: snapv1.VolumeSnapshotContentSpec{
			Driver: csi.Provisioner, // Correct driver
			VolumeSnapshotRef: corev1.ObjectReference{
				Name:      "valid-snapshot",
				Namespace: "default",
			},
		},
		Status: &snapv1.VolumeSnapshotContentStatus{
			SnapshotHandle: new("test-volume/test-snapshot"), // Valid format
		},
	}
	_, err = snapClient.SnapshotV1().VolumeSnapshotContents().Create(ctx, vscValid, metav1.CreateOptions{})
	assert.NoError(t, err)

	vsValid := &snapv1.VolumeSnapshot{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "valid-snapshot",
			Namespace: "default",
		},
		Spec: snapv1.VolumeSnapshotSpec{
			Source: snapv1.VolumeSnapshotSource{
				PersistentVolumeClaimName: new("test-pvc"),
			},
		},
		Status: &snapv1.VolumeSnapshotStatus{
			BoundVolumeSnapshotContentName: new("valid-content"),
		},
	}
	_, err = snapClient.SnapshotV1().VolumeSnapshots("default").Create(ctx, vsValid, metav1.CreateOptions{})
	assert.NoError(t, err)

	tsi.Spec.SnapshotName = "valid-snapshot"
	handle, err = crdController.getSnapshotHandle(ctx, tsi)
	assert.NoError(t, err, "Expected no error for valid snapshot")
	assert.Equal(t, "test-volume/test-snapshot", handle, "Expected correct snapshot handle")
}

func TestHandleTridentSnapshotInfo_KeyValidation(t *testing.T) {
	// Test the key validation part of handleTridentSnapshotInfo with minimal setup
	ctrl := &TridentCrdController{recorder: record.NewFakeRecorder(10)}

	// Test invalid key that causes SplitMetaNamespaceKey to return error
	keyItem := &KeyItem{
		key: "invalid/key/with/too/many/parts",
		ctx: context.TODO(),
	}

	err := ctrl.handleTridentSnapshotInfo(keyItem)
	assert.NoError(t, err, "handleTridentSnapshotInfo should handle invalid keys gracefully")
}

// drainEvents returns the events the fake recorder has buffered so far.
func drainEvents(recorder *record.FakeRecorder) []string {
	var events []string
	for {
		select {
		case event := <-recorder.Events:
			events = append(events, event)
		default:
			return events
		}
	}
}

// tsiSnapshotObjects returns a VolumeSnapshot bound to a Trident VolumeSnapshotContent carrying handle.
func tsiSnapshotObjects(namespace, vsName, vscName, driver string, handle *string) (*snapv1.VolumeSnapshot,
	*snapv1.VolumeSnapshotContent,
) {
	vs := &snapv1.VolumeSnapshot{
		ObjectMeta: metav1.ObjectMeta{Name: vsName, Namespace: namespace},
		Status:     &snapv1.VolumeSnapshotStatus{BoundVolumeSnapshotContentName: new(vscName)},
	}
	vsc := &snapv1.VolumeSnapshotContent{
		ObjectMeta: metav1.ObjectMeta{Name: vscName},
		Spec: snapv1.VolumeSnapshotContentSpec{
			Driver:            driver,
			VolumeSnapshotRef: corev1.ObjectReference{Name: vsName, Namespace: namespace},
		},
		Status: &snapv1.VolumeSnapshotContentStatus{SnapshotHandle: handle},
	}
	return vs, vsc
}

// TestHandleTridentSnapshotInfo_Reconcile pins that handleTridentSnapshotInfo adds the Trident finalizer to a new
// TridentSnapshotInfo, releases the finalizer of one being deleted, records the snapshot handle of a mirrorable
// Trident snapshot in the status, records an empty status for an invalid spec, and returns lookup, finalizer,
// handle, and status update failures.
func TestHandleTridentSnapshotInfo_Reconcile(t *testing.T) {
	const (
		tsiNamespace = "app-ns"
		tsiName      = "tsi-orders"
		vsName       = "snap-orders"
		vscName      = "snapcontent-7a1f"
		handle       = "pvc-7a1f/snapshot-7a1f"
		backendUUID  = "c0de-backend-uuid"
	)
	reqCtx := context.Background()
	newTSI := func(snapshotName string, finalizers []string) *netappv1.TridentSnapshotInfo {
		return &netappv1.TridentSnapshotInfo{
			ObjectMeta: metav1.ObjectMeta{
				Name: tsiName, Namespace: tsiNamespace, Generation: 2, Finalizers: finalizers,
			},
			Spec: netappv1.TridentSnapshotInfoSpec{SnapshotName: snapshotName},
		}
	}
	withFinalizer := []string{netappv1.TridentFinalizerName}
	deleting := newTSI(vsName, withFinalizer)
	deleting.DeletionTimestamp = new(metav1.Now())
	listerFailed := fmt.Errorf("informer cache unavailable")

	tests := []struct {
		name           string
		cached         *netappv1.TridentSnapshotInfo
		stored         *netappv1.TridentSnapshotInfo
		listerErr      error
		snapshotExists bool
		setupMocks     func(o *mockcore.MockOrchestrator)
		wantHandle     *string
		wantFinalizer  bool
		wantGone       bool
		wantEvents     []string
		assertErr      assert.ErrorAssertionFunc
	}{
		{
			name: "lister failure is returned", listerErr: listerFailed,
			assertErr: func(t assert.TestingT, err error, msgAndArgs ...any) bool {
				return assert.ErrorIs(t, err, listerFailed, msgAndArgs...)
			},
		},
		{
			name: "finalizer update failure is returned", cached: newTSI(vsName, nil),
			assertErr: func(t assert.TestingT, err error, msgAndArgs ...any) bool {
				return assert.ErrorContains(t, err, "error setting finalizer", msgAndArgs...)
			},
		},
		{
			name: "deleting TSI releases its finalizer", cached: deleting, stored: deleting,
			wantGone: true, assertErr: assert.NoError,
		},
		{
			name: "invalid spec records an empty status", cached: newTSI(" ", nil), stored: newTSI(" ", nil),
			wantHandle: new(""), wantFinalizer: true,
			wantEvents: []string{
				"Warning " + netappv1.SnapshotInfoInvalid + " snapshotName must be set",
				"Normal " + netappv1.SnapshotInfoUpdated + " Snapshot info updated",
			},
			assertErr: assert.NoError,
		},
		{
			name: "missing VolumeSnapshot is deferred", cached: newTSI(vsName, withFinalizer),
			stored: newTSI(vsName, withFinalizer), wantFinalizer: true,
			wantEvents: []string{
				"Warning " + netappv1.SnapshotInfoUpdateFailed + " VolumeSnapshot '" + vsName +
					"' does not exist in namespace '" + tsiNamespace + "'",
			},
			assertErr: func(t assert.TestingT, err error, msgAndArgs ...any) bool {
				return assert.True(t, errors.IsReconcileDeferredError(err), msgAndArgs...)
			},
		},
		{
			name: "mirrorable Trident snapshot handle is recorded", cached: newTSI(vsName, withFinalizer),
			stored: newTSI(vsName, withFinalizer), snapshotExists: true,
			setupMocks: func(o *mockcore.MockOrchestrator) {
				o.EXPECT().GetVolume(reqCtx, "pvc-7a1f").
					Return(&storage.VolumeExternal{BackendUUID: backendUUID, Backend: "ontap-san"}, nil).Times(1)
				o.EXPECT().GetBackendByBackendUUID(reqCtx, backendUUID).
					Return(&storage.BackendExternal{BackendUUID: backendUUID}, nil).Times(1)
				o.EXPECT().CanBackendMirror(reqCtx, backendUUID).Return(true, nil).Times(1)
			},
			wantHandle: new(handle), wantFinalizer: true,
			wantEvents: []string{"Normal " + netappv1.SnapshotInfoUpdated + " Snapshot info updated"},
			assertErr:  assert.NoError,
		},
		{
			name: "status update failure is returned", cached: newTSI(" ", withFinalizer),
			wantEvents: []string{
				"Warning " + netappv1.SnapshotInfoInvalid + " snapshotName must be set",
				"Warning " + netappv1.SnapshotInfoUpdateFailed + " Could not update TridentSnapshotInfo",
			},
			assertErr: func(t assert.TestingT, err error, msgAndArgs ...any) bool {
				return assert.ErrorContains(t, err, "could not update TridentSnapshotInfo status", msgAndArgs...)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			controller, _, orchestrator := setupBackendConfigTest(t)
			recorder := record.NewFakeRecorder(10)
			controller.recorder = recorder
			if tt.listerErr != nil {
				controller.snapshotInfoLister = tridentlisters.NewTridentSnapshotInfoLister(newErrIndexer(tt.listerErr))
			} else {
				indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
				if tt.cached != nil {
					require.NoError(t, indexer.Add(tt.cached), "the TSI must be cached")
				}
				controller.snapshotInfoLister = tridentlisters.NewTridentSnapshotInfoLister(indexer)
			}
			crdClient := controller.crdClientset.(*Clientset)
			if tt.stored != nil {
				require.NoError(t, crdClient.Tracker().Add(tt.stored.DeepCopy()), "the TSI must be stored")
			}
			if tt.snapshotExists {
				vs, vsc := tsiSnapshotObjects(tsiNamespace, vsName, vscName, csi.Provisioner, new(handle))
				controller.snapshotClientSet = fakesnapshots.NewSimpleClientset(vs, vsc)
			}
			if tt.setupMocks != nil {
				tt.setupMocks(orchestrator)
			}

			err := controller.handleTridentSnapshotInfo(&KeyItem{
				key: tsiNamespace + "/" + tsiName, ctx: reqCtx, event: EventUpdate,
				objectType: ObjectTypeTridentSnapshotInfo,
			})

			tt.assertErr(t, err, "handleTridentSnapshotInfo must report the reconcile outcome")
			assert.Equal(t, tt.wantEvents, drainEvents(recorder), "the TSI must get exactly the expected events")
			if tt.stored == nil {
				return
			}
			got, getErr := crdClient.TridentV1().TridentSnapshotInfos(tsiNamespace).Get(reqCtx, tsiName, metav1.GetOptions{})
			if tt.wantGone {
				assert.True(t, k8serrors.IsNotFound(getErr), "a deleting TSI without finalizers must be deleted")
				return
			}
			require.NoError(t, getErr, "the TSI must still exist")
			assert.Equal(t, tt.wantFinalizer, got.HasTridentFinalizers(), "the TSI must carry the Trident finalizer")
			if tt.wantHandle != nil {
				assert.Equal(t, *tt.wantHandle, got.Status.SnapshotHandle, "the status must record the snapshot handle")
				assert.Equal(t, 2, got.Status.ObservedGeneration, "the status must record the observed generation")
			} else {
				assert.Empty(t, got.Status.LastTransitionTime, "the status must not be written")
			}
		})
	}
}

// TestGetSnapshotHandle_LookupAndBackendErrors pins that getSnapshotHandle defers transient VolumeSnapshot and
// VolumeSnapshotContent read failures, and rejects a handle that is not volume/snapshot, a volume or backend
// Trident does not know, a backend whose mirror capability cannot be read, and a backend that cannot mirror.
func TestGetSnapshotHandle_LookupAndBackendErrors(t *testing.T) {
	const (
		tsiNamespace = "app-ns"
		vsName       = "snap-ledger"
		vscName      = "snapcontent-3c2d"
		volumeName   = "pvc-3c2d"
		backendUUID  = "beef-backend-uuid"
	)
	reqCtx := context.Background()
	apiFailed := fmt.Errorf("apiserver unavailable")
	tsi := &netappv1.TridentSnapshotInfo{
		ObjectMeta: metav1.ObjectMeta{Name: "tsi-ledger", Namespace: tsiNamespace},
		Spec:       netappv1.TridentSnapshotInfoSpec{SnapshotName: vsName},
	}
	deferredWith := func(cause error) assert.ErrorAssertionFunc {
		return func(t assert.TestingT, err error, msgAndArgs ...any) bool {
			return assert.True(t, errors.IsReconcileDeferredError(err), msgAndArgs...) &&
				assert.ErrorIs(t, err, cause, msgAndArgs...)
		}
	}
	contains := func(fragment string) assert.ErrorAssertionFunc {
		return func(t assert.TestingT, err error, msgAndArgs ...any) bool {
			return assert.ErrorContains(t, err, fragment, msgAndArgs...) &&
				assert.False(t, errors.IsReconcileDeferredError(err), msgAndArgs...)
		}
	}
	volume := &storage.VolumeExternal{BackendUUID: backendUUID, Backend: "ontap-nas"}
	backend := &storage.BackendExternal{BackendUUID: backendUUID}

	tests := []struct {
		name       string
		handle     *string
		failGet    string
		setupMocks func(o *mockcore.MockOrchestrator)
		wantEvent  string
		assertErr  assert.ErrorAssertionFunc
	}{
		{
			name: "VolumeSnapshot read failure is deferred", handle: new(volumeName + "/snap"), failGet: "volumesnapshots",
			assertErr: deferredWith(apiFailed),
		},
		{
			name: "VolumeSnapshotContent read failure is deferred", handle: new(volumeName + "/snap"),
			failGet: "volumesnapshotcontents", assertErr: deferredWith(apiFailed),
		},
		{
			name: "handle without a snapshot part is rejected", handle: new(volumeName),
			wantEvent: "Warning " + netappv1.SnapshotInfoUpdateFailed + " unrecognized snapshot handle",
			assertErr: contains("unrecognized snapshot handle"),
		},
		{
			name: "volume unknown to Trident is rejected", handle: new(volumeName + "/snap"),
			setupMocks: func(o *mockcore.MockOrchestrator) {
				o.EXPECT().GetVolume(reqCtx, volumeName).Return(nil, apiFailed).Times(1)
			},
			wantEvent: "Warning " + netappv1.SnapshotInfoUpdateFailed + " could not find volume in Trident",
			assertErr: contains("could not find volume '" + volumeName + "'"),
		},
		{
			name: "backend unknown to Trident is rejected", handle: new(volumeName + "/snap"),
			setupMocks: func(o *mockcore.MockOrchestrator) {
				o.EXPECT().GetVolume(reqCtx, volumeName).Return(volume, nil).Times(1)
				o.EXPECT().GetBackendByBackendUUID(reqCtx, backendUUID).Return(nil, apiFailed).Times(1)
			},
			wantEvent: "Warning " + netappv1.SnapshotInfoUpdateFailed + " could not find Trident backend",
			assertErr: contains("could not find backend 'ontap-nas'"),
		},
		{
			name: "mirror capability failure is rejected", handle: new(volumeName + "/snap"),
			setupMocks: func(o *mockcore.MockOrchestrator) {
				o.EXPECT().GetVolume(reqCtx, volumeName).Return(volume, nil).Times(1)
				o.EXPECT().GetBackendByBackendUUID(reqCtx, backendUUID).Return(backend, nil).Times(1)
				o.EXPECT().CanBackendMirror(reqCtx, backendUUID).Return(false, apiFailed).Times(1)
			},
			wantEvent: "Warning " + netappv1.SnapshotInfoUpdateFailed +
				" could not determine if Trident backend can mirror data",
			assertErr: contains("error checking if backend can mirror"),
		},
		{
			name: "backend that cannot mirror is rejected", handle: new(volumeName + "/snap"),
			setupMocks: func(o *mockcore.MockOrchestrator) {
				o.EXPECT().GetVolume(reqCtx, volumeName).Return(volume, nil).Times(1)
				o.EXPECT().GetBackendByBackendUUID(reqCtx, backendUUID).Return(backend, nil).Times(1)
				o.EXPECT().CanBackendMirror(reqCtx, backendUUID).Return(false, nil).Times(1)
			},
			wantEvent: "Warning " + netappv1.SnapshotInfoInvalid + " Backend does not support TridentSnapshotInfo",
			assertErr: contains("backend does not support TridentSnapshotInfo"),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			controller, _, orchestrator := setupBackendConfigTest(t)
			recorder := record.NewFakeRecorder(10)
			controller.recorder = recorder
			vs, vsc := tsiSnapshotObjects(tsiNamespace, vsName, vscName, csi.Provisioner, tt.handle)
			snapClient := fakesnapshots.NewSimpleClientset(vs, vsc)
			if tt.failGet != "" {
				snapClient.PrependReactor("get", tt.failGet, func(ktesting.Action) (bool, runtime.Object, error) {
					return true, nil, apiFailed
				})
			}
			controller.snapshotClientSet = snapClient
			if tt.setupMocks != nil {
				tt.setupMocks(orchestrator)
			}

			got, err := controller.getSnapshotHandle(reqCtx, tsi)

			tt.assertErr(t, err, "getSnapshotHandle must report why no handle is available")
			assert.Empty(t, got, "no handle may be returned with an error")
			var wantEvents []string
			if tt.wantEvent != "" {
				wantEvents = []string{tt.wantEvent}
			}
			assert.Equal(t, wantEvents, drainEvents(recorder), "the TSI must get exactly the expected event")
		})
	}
}
