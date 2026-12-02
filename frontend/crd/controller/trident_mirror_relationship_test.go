// Copyright 2023 NetApp, Inc. All Rights Reserved.

package controller

import (
	"context"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/record"

	mockcore "github.com/netapp/trident/mocks/mock_core"
	netappv1 "github.com/netapp/trident/persistent_store/crd/apis/netapp/v1"
	"github.com/netapp/trident/pkg/convert"
	"github.com/netapp/trident/storage"
	"github.com/netapp/trident/storage_drivers/ontap/api"
	"github.com/netapp/trident/utils/errors"
)

func TestUpdateMirrorRelationshipNoUpdateNeeded(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	orchestrator := mockcore.NewMockOrchestrator(mockCtrl)

	tridentNamespace := "trident"
	kubeClient := GetTestKubernetesClientset()
	crdClient := GetTestCrdClientset()
	snapClient := GetTestSnapshotClientset()

	// Test no changes to TMR
	controller, _ := newTridentCrdControllerImpl(orchestrator, tridentNamespace, kubeClient, snapClient, crdClient,
		nil, nil)
	oldRelationship := &netappv1.TridentMirrorRelationship{
		Status: netappv1.TridentMirrorRelationshipStatus{
			Conditions: []*netappv1.TridentMirrorRelationshipCondition{
				{MirrorState: ""},
			},
		},
	}
	newRelationship := oldRelationship.DeepCopy()

	controller.updateTMRHandler(oldRelationship, newRelationship)

	if controller.workqueue.Len() != 0 {
		t.Fatalf("Did not expect update")
	}

	// Test changes but desired state and actual state are equal
	controller, _ = newTridentCrdControllerImpl(orchestrator, tridentNamespace, kubeClient, snapClient, crdClient,
		nil, nil)
	oldRelationship = &netappv1.TridentMirrorRelationship{
		Spec: netappv1.TridentMirrorRelationshipSpec{
			MirrorState:    netappv1.MirrorStateEstablished,
			VolumeMappings: []*netappv1.TridentMirrorRelationshipVolumeMapping{{LocalPVCName: "blah"}},
		},
		Status: netappv1.TridentMirrorRelationshipStatus{
			Conditions: []*netappv1.TridentMirrorRelationshipCondition{
				{MirrorState: netappv1.MirrorStateEstablished},
			},
		},
	}
	newRelationship = oldRelationship.DeepCopy()
	newRelationship.Spec.VolumeMappings[0].RemoteVolumeHandle = "blah"

	controller.updateTMRHandler(oldRelationship, newRelationship)

	if controller.workqueue.Len() != 0 {
		t.Fatalf("Did not expect update")
	}
}

func TestUpdateMirrorRelationshipNeedsUpdate(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	orchestrator := mockcore.NewMockOrchestrator(mockCtrl)

	tridentNamespace := "trident"
	kubeClient := GetTestKubernetesClientset()
	crdClient := GetTestCrdClientset()
	snapClient := GetTestSnapshotClientset()

	// Test the old relationship has no status conditions
	controller, _ := newTridentCrdControllerImpl(orchestrator, tridentNamespace, kubeClient, snapClient, crdClient,
		nil, nil)
	newRelationship := &netappv1.TridentMirrorRelationship{}

	controller.updateTMRHandler(newRelationship, newRelationship)

	if controller.workqueue.Len() != 1 {
		t.Fatalf("Expected an update to be required")
	}

	// Test updated relationship has Deletion timestamp
	controller, _ = newTridentCrdControllerImpl(orchestrator, tridentNamespace, kubeClient, snapClient, crdClient,
		nil, nil)
	oldRelationship := &netappv1.TridentMirrorRelationship{
		Status: netappv1.TridentMirrorRelationshipStatus{
			Conditions: []*netappv1.TridentMirrorRelationshipCondition{
				{MirrorState: ""},
			},
		},
	}
	newRelationship = oldRelationship.DeepCopy()
	newRelationship.ObjectMeta.DeletionTimestamp = &metav1.Time{Time: time.Now()}

	controller.updateTMRHandler(oldRelationship, newRelationship)

	if controller.workqueue.Len() != 1 {
		t.Fatalf("Expected an update to be required")
	}

	// Test change in desired state from actual state
	controller, _ = newTridentCrdControllerImpl(orchestrator, tridentNamespace, kubeClient, snapClient, crdClient,
		nil, nil)
	oldRelationship = &netappv1.TridentMirrorRelationship{
		Spec: netappv1.TridentMirrorRelationshipSpec{
			MirrorState: netappv1.MirrorStateEstablished,
		},
		Status: netappv1.TridentMirrorRelationshipStatus{
			Conditions: []*netappv1.TridentMirrorRelationshipCondition{
				{MirrorState: netappv1.MirrorStateEstablished},
			},
		},
	}
	newRelationship = oldRelationship.DeepCopy()
	newRelationship.Spec.MirrorState = netappv1.MirrorStatePromoted
	newRelationship.Generation = oldRelationship.Generation + 1

	controller.updateTMRHandler(oldRelationship, newRelationship)

	if controller.workqueue.Len() != 1 {
		t.Fatalf("Expected an update to be required")
	}
}

func TestUpdateTMRConditionLocalFields(t *testing.T) {
	localPVCName := "test_pvc"
	remoteVolumeHandle := "ontap_svm2:ontap_flexvol"
	expectedStatusCondition := &netappv1.TridentMirrorRelationshipCondition{
		LocalPVCName:       localPVCName,
		RemoteVolumeHandle: remoteVolumeHandle,
	}
	statusCondition := &netappv1.TridentMirrorRelationshipCondition{}
	newStatusCondition, err := updateTMRConditionLocalFields(
		statusCondition, localPVCName, remoteVolumeHandle)
	if err != nil {
		t.Errorf("Got error updating TMR condition")
	}
	if !reflect.DeepEqual(newStatusCondition, expectedStatusCondition) {
		t.Fatalf("Actual does not equal expected, actual: %v, expected: %v",
			newStatusCondition, expectedStatusCondition)
	}

	// Test no flexvol or svm name
	localPVCName = "test_pvc"
	expectedStatusCondition = &netappv1.TridentMirrorRelationshipCondition{
		LocalPVCName:       localPVCName,
		RemoteVolumeHandle: remoteVolumeHandle,
	}
	statusCondition = &netappv1.TridentMirrorRelationshipCondition{}
	newStatusCondition, err = updateTMRConditionLocalFields(
		statusCondition, localPVCName, remoteVolumeHandle)
	if err != nil {
		t.Errorf("Got error updating TMR condition")
	}
	if !reflect.DeepEqual(newStatusCondition, expectedStatusCondition) {
		t.Fatalf("Actual does not equal expected, actual: %v, expected: %v",
			newStatusCondition, expectedStatusCondition)
	}
}

func TestValidateTMRUpdate_InvalidPolicyUpdate(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	orchestrator := mockcore.NewMockOrchestrator(mockCtrl)
	ctx := context.Background()

	tridentNamespace := "trident"
	kubeClient := GetTestKubernetesClientset()
	crdClient := GetTestCrdClientset()
	snapClient := GetTestSnapshotClientset()

	controller, _ := newTridentCrdControllerImpl(orchestrator, tridentNamespace, kubeClient, snapClient, crdClient,
		nil, nil)
	conditions := &netappv1.TridentMirrorRelationshipCondition{}
	oldRelationship := &netappv1.TridentMirrorRelationship{}
	newRelationship := &netappv1.TridentMirrorRelationship{}
	errMessage := "replication policy may not be changed"

	oldRelationship.Spec.ReplicationPolicy = "Sync"

	newRelationship.Spec.MirrorState = netappv1.MirrorStateEstablished
	newRelationship.Spec.ReplicationPolicy = "MirrorAllSnapshots"

	conditions.MirrorState = netappv1.MirrorStateEstablishing
	conditions.ReplicationPolicy = "Sync"
	newRelationship.Status.Conditions = append(newRelationship.Status.Conditions, conditions)
	oldRelationship.Status.Conditions = append(oldRelationship.Status.Conditions, conditions)

	conditionCopy, err := controller.validateTMRUpdate(ctx, oldRelationship, newRelationship)

	assert.Error(t, err, "Should be invalid update error")
	assert.Equal(t, netappv1.MirrorStateFailed, conditionCopy.MirrorState,
		"Mirror state should be failed")
	assert.Contains(t, conditionCopy.Message, errMessage, "Wrong error message")
}

func TestValidateTMRUpdate_InvalidScheduleUpdate(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	orchestrator := mockcore.NewMockOrchestrator(mockCtrl)
	ctx := context.Background()

	tridentNamespace := "trident"
	kubeClient := GetTestKubernetesClientset()
	crdClient := GetTestCrdClientset()
	snapClient := GetTestSnapshotClientset()

	controller, _ := newTridentCrdControllerImpl(orchestrator, tridentNamespace, kubeClient, snapClient, crdClient,
		nil, nil)
	conditions := &netappv1.TridentMirrorRelationshipCondition{}
	oldRelationship := &netappv1.TridentMirrorRelationship{}
	newRelationship := &netappv1.TridentMirrorRelationship{}
	errMessage := "replication schedule may not be changed"

	oldRelationship.Spec.ReplicationPolicy = "MirrorAllSnapshots"
	oldRelationship.Spec.ReplicationSchedule = "1min"

	newRelationship.Spec.MirrorState = netappv1.MirrorStateReestablished
	newRelationship.Spec.ReplicationPolicy = "MirrorAllSnapshots"
	newRelationship.Spec.ReplicationSchedule = "2min"

	conditions.MirrorState = netappv1.MirrorStateEstablishing
	conditions.ReplicationPolicy = "MirrorAllSnapshots"
	conditions.ReplicationSchedule = "1min"
	newRelationship.Status.Conditions = append(newRelationship.Status.Conditions, conditions)
	oldRelationship.Status.Conditions = append(oldRelationship.Status.Conditions, conditions)

	conditionCopy, err := controller.validateTMRUpdate(ctx, oldRelationship, newRelationship)

	assert.Error(t, err, "Should be invalid update error")
	assert.Equal(t, netappv1.MirrorStateFailed, conditionCopy.MirrorState,
		"Mirror state should be failed")
	assert.Contains(t, conditionCopy.Message, errMessage, "Wrong error message")
}

func TestUpdateTMRConditionReplicationSettings(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	orchestrator := mockcore.NewMockOrchestrator(mockCtrl)
	ctx := context.Background()

	tridentNamespace := "trident"
	kubeClient := GetTestKubernetesClientset()
	crdClient := GetTestCrdClientset()
	snapClient := GetTestSnapshotClientset()

	controller, _ := newTridentCrdControllerImpl(orchestrator, tridentNamespace, kubeClient, snapClient, crdClient,
		nil, nil)

	cases := []struct {
		initialPolicy    string
		initialSchedule  string
		returnedPolicy   string
		returnedSchedule string
		returnedSVMName  string
		expectedPolicy   string
		expectedSchedule string
	}{
		{
			"",
			"",
			"",
			"",
			"",
			"",
			"",
		},
		{
			"",
			"",
			"TestReplicationPolicy",
			"TestReplicationSchedule",
			"SVM1",
			"TestReplicationPolicy",
			"TestReplicationSchedule",
		},
		{
			"TestReplicationPolicy_Old",
			"TestReplicationSchedule_Old",
			"TestReplicationPolicy",
			"TestReplicationSchedule",
			"SVM1",
			"TestReplicationPolicy",
			"TestReplicationSchedule",
		},
	}

	for _, c := range cases {
		condition := &netappv1.TridentMirrorRelationshipCondition{ReplicationPolicy: c.initialPolicy, ReplicationSchedule: c.initialSchedule}
		volume := &storage.VolumeExternal{}
		localVolumeInternalName := "pvc_1"

		orchestrator.EXPECT().GetReplicationDetails(ctx, volume.BackendUUID, localVolumeInternalName, "").Return(c.returnedPolicy,
			c.returnedSchedule, c.returnedSVMName, nil).Times(1)

		actualCondition := controller.updateTMRConditionReplicationSettings(ctx, condition, volume, localVolumeInternalName, "")
		expectedVolumeHandle := c.returnedSVMName + ":" + localVolumeInternalName

		assert.Equal(t, c.expectedPolicy, actualCondition.ReplicationPolicy, "Replication Policy does not match")
		assert.Equal(t, c.expectedSchedule, actualCondition.ReplicationSchedule, "Replication Schedule does not match")
		assert.Equal(t, expectedVolumeHandle, actualCondition.LocalVolumeHandle, "LocalVolumeHandle does not match")
	}
}

func TestUpdateTMRConditionReplicationSettings_ErrorGettingDetails(t *testing.T) {
	// Test updateTMRConditionReplicationSettings when the orchestrator fails to return relationship details
	mockCtrl := gomock.NewController(t)
	orchestrator := mockcore.NewMockOrchestrator(mockCtrl)
	ctx := context.Background()

	tridentNamespace := "trident"
	kubeClient := GetTestKubernetesClientset()
	crdClient := GetTestCrdClientset()
	snapClient := GetTestSnapshotClientset()
	localVolumeInternalName := "pvc_1"

	controller, _ := newTridentCrdControllerImpl(orchestrator, tridentNamespace, kubeClient, snapClient, crdClient,
		nil, nil)

	cases := []struct {
		initialPolicy    string
		initialSchedule  string
		returnedPolicy   string
		returnedSchedule string
		returnedSVMName  string
		expectedPolicy   string
		expectedSchedule string
	}{
		{
			"",
			"",
			"",
			"",
			"",
			"",
			"",
		},
		{
			"",
			"",
			"TestReplicationPolicy",
			"TestReplicationSchedule",
			"SVM1",
			"",
			"",
		},
		{
			"TestReplicationPolicy_Old",
			"TestReplicationSchedule_Old",
			"TestReplicationPolicy",
			"TestReplicationSchedule",
			"SVM1",
			"TestReplicationPolicy_Old",
			"TestReplicationSchedule_Old",
		},
	}

	for _, c := range cases {
		condition := &netappv1.TridentMirrorRelationshipCondition{ReplicationPolicy: c.initialPolicy, ReplicationSchedule: c.initialSchedule}
		volume := &storage.VolumeExternal{}

		orchestrator.EXPECT().GetReplicationDetails(ctx, volume.BackendUUID, localVolumeInternalName, "").Return(c.returnedPolicy,
			c.returnedSchedule, c.returnedSVMName, fmt.Errorf("Fake error")).Times(1)

		actualCondition := controller.updateTMRConditionReplicationSettings(ctx, condition, volume, localVolumeInternalName, "")
		expectedVolumeHandle := c.returnedSVMName + ":" + localVolumeInternalName

		assert.Equal(t, c.expectedPolicy, actualCondition.ReplicationPolicy, "Replication Policy does not match")
		assert.Equal(t, c.expectedSchedule, actualCondition.ReplicationSchedule, "Replication Schedule does not match")
		assert.Equal(t, expectedVolumeHandle, actualCondition.LocalVolumeHandle, "LocalVolumeHandle does not match")
	}
}

// ========================
// Comprehensive Tests for Phase 1 - TridentMirrorRelationship
// ===============================
func setupMirrorRelationshipTest(t *testing.T) (*TridentCrdController, *gomock.Controller, *mockcore.MockOrchestrator) {
	mockCtrl := gomock.NewController(t)
	orchestrator := mockcore.NewMockOrchestrator(mockCtrl)
	tridentNamespace := "trident"
	kubeClient := GetTestKubernetesClientset()
	snapClient := GetTestSnapshotClientset()
	crdClient := GetTestCrdClientset()
	crdController, err := newTridentCrdControllerImpl(orchestrator, tridentNamespace, kubeClient, snapClient,
		crdClient, nil, nil)
	if err != nil {
		t.Fatalf("cannot create Trident CRD controller frontend, error: %v", err.Error())
	}
	return crdController, mockCtrl, orchestrator
}
func createTestTMR(name, namespace string) *netappv1.TridentMirrorRelationship {
	return &netappv1.TridentMirrorRelationship{
		ObjectMeta: metav1.ObjectMeta{
			Name:       name,
			Namespace:  namespace,
			Finalizers: []string{netappv1.TridentFinalizerName},
		},
		Spec: netappv1.TridentMirrorRelationshipSpec{
			MirrorState: netappv1.MirrorStateEstablished,
			VolumeMappings: []*netappv1.TridentMirrorRelationshipVolumeMapping{
				{
					LocalPVCName:       "test-pvc",
					RemoteVolumeHandle: "svm1:test-volume",
				},
			},
			ReplicationPolicy:   "MirrorAllSnapshots",
			ReplicationSchedule: "5min",
		},
		Status: netappv1.TridentMirrorRelationshipStatus{
			Conditions: []*netappv1.TridentMirrorRelationshipCondition{
				{
					LocalPVCName:        "test-pvc",
					RemoteVolumeHandle:  "svm1:test-volume",
					MirrorState:         netappv1.MirrorStateEstablished,
					ReplicationPolicy:   "MirrorAllSnapshots",
					ReplicationSchedule: "5min",
				},
			},
		},
	}
}
func TestHandleTridentMirrorRelationship_EdgeCases(t *testing.T) {
	t.Run("InvalidKey", func(t *testing.T) {
		controller, mockCtrl, _ := setupMirrorRelationshipTest(t)
		defer mockCtrl.Finish()
		ctx := context.Background()
		keyItem := &KeyItem{
			key:        "invalid-key-format",
			event:      EventAdd,
			ctx:        ctx,
			objectType: ObjectTypeTridentMirrorRelationship,
		}
		err := controller.handleTridentMirrorRelationship(keyItem)
		assert.NoError(t, err) // Invalid key should return nil
	})
	t.Run("TMRNotFound", func(t *testing.T) {
		controller, mockCtrl, _ := setupMirrorRelationshipTest(t)
		defer mockCtrl.Finish()
		ctx := context.Background()
		keyItem := &KeyItem{
			key:        "default/non-existent-tmr",
			event:      EventAdd,
			ctx:        ctx,
			objectType: ObjectTypeTridentMirrorRelationship,
		}
		err := controller.handleTridentMirrorRelationship(keyItem)
		assert.NoError(t, err) // Not found should return nil
	})
	t.Run("TMRWithoutFinalizers", func(t *testing.T) {
		controller, mockCtrl, _ := setupMirrorRelationshipTest(t)
		defer mockCtrl.Finish()
		ctx := context.Background()
		tmr := createTestTMR("test-tmr", "default")
		tmr.Finalizers = nil // Remove finalizers
		// Create the TMR
		_, err := controller.crdClientset.TridentV1().TridentMirrorRelationships("default").Create(ctx, tmr, metav1.CreateOptions{})
		assert.NoError(t, err)
		keyItem := &KeyItem{
			key:        "default/test-tmr",
			event:      EventAdd,
			ctx:        ctx,
			objectType: ObjectTypeTridentMirrorRelationship,
		}
		// This will not find the TMR in lister (cache not populated in test)
		err = controller.handleTridentMirrorRelationship(keyItem)
		assert.NoError(t, err)
	})
	t.Run("TMRDeletingWithFinalizers", func(t *testing.T) {
		controller, mockCtrl, _ := setupMirrorRelationshipTest(t)
		defer mockCtrl.Finish()
		ctx := context.Background()
		tmr := createTestTMR("test-tmr", "default")
		now := metav1.Now()
		tmr.DeletionTimestamp = &now // Mark for deletion
		// Create the TMR
		_, err := controller.crdClientset.TridentV1().TridentMirrorRelationships("default").Create(ctx, tmr, metav1.CreateOptions{})
		assert.NoError(t, err)
		keyItem := &KeyItem{
			key:        "default/test-tmr",
			event:      EventAdd,
			ctx:        ctx,
			objectType: ObjectTypeTridentMirrorRelationship,
		}
		// This will not find the TMR in lister (cache not populated in test)
		err = controller.handleTridentMirrorRelationship(keyItem)
		assert.NoError(t, err)
	})
	t.Run("InvalidTMR", func(t *testing.T) {
		controller, mockCtrl, _ := setupMirrorRelationshipTest(t)
		defer mockCtrl.Finish()
		ctx := context.Background()
		tmr := createTestTMR("test-tmr", "default")
		tmr.Spec.VolumeMappings = nil // Make it invalid
		// Create the TMR
		_, err := controller.crdClientset.TridentV1().TridentMirrorRelationships("default").Create(ctx, tmr, metav1.CreateOptions{})
		assert.NoError(t, err)
		keyItem := &KeyItem{
			key:        "default/test-tmr",
			event:      EventAdd,
			ctx:        ctx,
			objectType: ObjectTypeTridentMirrorRelationship,
		}
		err = controller.handleTridentMirrorRelationship(keyItem)
		assert.NoError(t, err)
	})

	// A cached TMR has its status written only when the mirror state changes, emits the desired-state
	// event, and releases its finalizer on deletion only once the mirror is ready.
	t.Run("CachedCR", func(t *testing.T) {
		const key = "default/test-tmr"
		isDeferred := func(t assert.TestingT, err error, msgAndArgs ...any) bool {
			return assert.True(t, errors.IsReconcileDeferredError(err), "expected ReconcileDeferredError, got: %v", err)
		}
		isIncomplete := func(t assert.TestingT, err error, msgAndArgs ...any) bool {
			return assert.True(t, errors.IsReconcileIncompleteError(err),
				"expected ReconcileIncompleteError, got: %v", err)
		}
		errContains := func(fragment string) assert.ErrorAssertionFunc {
			return func(t assert.TestingT, err error, msgAndArgs ...any) bool {
				return assert.ErrorContains(t, err, fragment, msgAndArgs...)
			}
		}

		tests := []struct {
			name       string
			mutate     func(*netappv1.TridentMirrorRelationship)
			notInAPI   bool
			withVolume bool
			setupMocks func(*mockcore.MockOrchestrator)
			setupKube  func(*k8sfake.Clientset)
			assertErr  assert.ErrorAssertionFunc
			// wantStatusWrites is the exact number of status updates the reconcile must issue.
			wantStatusWrites int
			wantState        string
			wantMessage      string
			wantEvent        string
			wantNoFinalizers bool
		}{
			{
				name:      "finalizer update failure",
				mutate:    func(tmr *netappv1.TridentMirrorRelationship) { tmr.Finalizers = nil },
				notInAPI:  true,
				assertErr: errContains("error setting finalizer"),
			},
			{
				name:      "adds finalizer and defers until PVC exists",
				mutate:    func(tmr *netappv1.TridentMirrorRelationship) { tmr.Finalizers = nil },
				assertErr: isDeferred,
				wantState: netappv1.MirrorStateEstablished,
			},
			{
				name: "invalid spec is reported in status",
				mutate: func(tmr *netappv1.TridentMirrorRelationship) {
					tmr.Spec.MirrorState = "bogus"
				},
				assertErr:        assert.NoError,
				wantStatusWrites: 1,
				wantState:        netappv1.MirrorStateInvalid,
				wantMessage:      ".spec.state must be one of",
			},
			{
				name: "invalid spec without conditions",
				mutate: func(tmr *netappv1.TridentMirrorRelationship) {
					tmr.Spec.MirrorState = "bogus"
					tmr.Status.Conditions = nil
				},
				assertErr:        assert.NoError,
				wantStatusWrites: 1,
				wantState:        netappv1.MirrorStateInvalid,
				wantMessage:      ".spec.state must be one of",
			},
			{
				name:       "steady state does not update status",
				withVolume: true,
				setupMocks: func(o *mockcore.MockOrchestrator) {
					expectTMRVolume(o, true, netappv1.MirrorStateEstablished)
					expectTMRReplicationDetails(o)
				},
				assertErr: assert.NoError,
				wantState: netappv1.MirrorStateEstablished,
			},
			{
				name: "desired state reached updates status",
				mutate: func(tmr *netappv1.TridentMirrorRelationship) {
					tmr.Status.Conditions[0].MirrorState = ""
				},
				withVolume: true,
				setupMocks: func(o *mockcore.MockOrchestrator) {
					expectTMRVolume(o, true, netappv1.MirrorStateEstablished)
					expectTMRReplicationDetails(o)
				},
				assertErr:        assert.NoError,
				wantStatusWrites: 1,
				wantState:        netappv1.MirrorStateEstablished,
				wantEvent: corev1.EventTypeNormal + " " + netappv1.MirrorStateEstablished +
					" Desired state reached",
			},
			{
				name: "transitioning state is incomplete",
				mutate: func(tmr *netappv1.TridentMirrorRelationship) {
					tmr.Status.Conditions = nil
				},
				withVolume: true,
				setupMocks: func(o *mockcore.MockOrchestrator) {
					expectTMRVolume(o, true, "", netappv1.MirrorStateEstablishing)
					expectTMREstablish(o).Return(nil)
					expectTMRReplicationDetails(o)
				},
				assertErr:        isIncomplete,
				wantStatusWrites: 1,
				wantState:        netappv1.MirrorStateEstablishing,
			},
			{
				name: "status update failure",
				mutate: func(tmr *netappv1.TridentMirrorRelationship) {
					tmr.Status.Conditions[0].MirrorState = ""
				},
				notInAPI:   true,
				withVolume: true,
				setupMocks: func(o *mockcore.MockOrchestrator) {
					expectTMRVolume(o, true, netappv1.MirrorStateEstablished)
					expectTMRReplicationDetails(o)
				},
				assertErr:        errContains("could not update TridentMirrorRelationship status"),
				wantStatusWrites: 1,
			},
			{
				name: "promote not ready requeues",
				mutate: func(tmr *netappv1.TridentMirrorRelationship) {
					tmr.Spec.MirrorState = netappv1.MirrorStatePromoted
				},
				withVolume: true,
				setupMocks: func(o *mockcore.MockOrchestrator) {
					expectTMRVolume(o, false, netappv1.MirrorStateEstablished)
					expectTMRPromote(o, "").Return(false, api.NotReadyError("transferring"))
				},
				assertErr: isDeferred,
				wantState: netappv1.MirrorStateEstablished,
			},
			{
				name: "deleting without local volume removes finalizers",
				mutate: func(tmr *netappv1.TridentMirrorRelationship) {
					tmr.DeletionTimestamp = convert.ToPtr(metav1.Now())
				},
				assertErr:        assert.NoError,
				wantNoFinalizers: true,
			},
			{
				name: "deleting while promotion in progress",
				mutate: func(tmr *netappv1.TridentMirrorRelationship) {
					tmr.DeletionTimestamp = convert.ToPtr(metav1.Now())
				},
				withVolume: true,
				setupMocks: func(o *mockcore.MockOrchestrator) {
					expectTMRVolume(o, false, netappv1.MirrorStateEstablished)
					expectTMRPromote(o, "").Return(false, nil)
					expectTMRReplicationDetails(o)
				},
				assertErr: isIncomplete,
			},
			{
				name: "deleting with promotion not ready requeues",
				mutate: func(tmr *netappv1.TridentMirrorRelationship) {
					tmr.DeletionTimestamp = convert.ToPtr(metav1.Now())
				},
				withVolume: true,
				setupMocks: func(o *mockcore.MockOrchestrator) {
					expectTMRVolume(o, false, netappv1.MirrorStateEstablished)
					expectTMRPromote(o, "").Return(false, api.NotReadyError("transferring"))
				},
				assertErr: isDeferred,
			},
			{
				name: "deleting with PVC lookup failure",
				mutate: func(tmr *netappv1.TridentMirrorRelationship) {
					tmr.DeletionTimestamp = convert.ToPtr(metav1.Now())
				},
				setupKube: func(kube *k8sfake.Clientset) {
					kube.PrependReactor("get", "persistentvolumeclaims",
						func(ktesting.Action) (bool, runtime.Object, error) {
							return true, nil, fmt.Errorf("api down")
						})
				},
				assertErr: errContains("api down"),
			},
		}

		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				controller, mockCtrl, orchestrator := setupMirrorRelationshipTest(t)
				defer mockCtrl.Finish()
				recorder := record.NewFakeRecorder(100)
				controller.recorder = recorder
				if tc.withVolume {
					createTMRVolume(t, controller)
				}
				if tc.setupKube != nil {
					tc.setupKube(controller.kubeClientset.(*k8sfake.Clientset))
				}
				if tc.setupMocks != nil {
					tc.setupMocks(orchestrator)
				}

				tmr := createTestTMR("test-tmr", "default")
				if tc.mutate != nil {
					tc.mutate(tmr)
				}
				if !tc.notInAPI {
					_, err := controller.crdClientset.TridentV1().TridentMirrorRelationships("default").Create(
						context.Background(), tmr, metav1.CreateOptions{})
					require.NoError(t, err, "the TMR must be created in the fake API")
				}
				require.NoError(t, controller.crdInformerFactory.Trident().V1().TridentMirrorRelationships().Informer().
					GetIndexer().Add(tmr), "the TMR must be added to the informer cache")

				err := controller.handleTridentMirrorRelationship(&KeyItem{
					key:        key,
					event:      EventUpdate,
					ctx:        context.Background(),
					objectType: ObjectTypeTridentMirrorRelationship,
				})
				tc.assertErr(t, err, "handleTridentMirrorRelationship must return the expected outcome")
				assert.Equal(t, tc.wantStatusWrites, countTMRStatusWrites(controller.crdClientset.(*Clientset)),
					"the TMR status must be written only when the mirror state changes")

				if tc.wantEvent != "" {
					var events []string
					for len(recorder.Events) > 0 {
						events = append(events, <-recorder.Events)
					}
					assert.Contains(t, events, tc.wantEvent, "the reconcile must record the expected event")
				}

				if tc.notInAPI {
					return
				}
				got, getErr := controller.crdClientset.TridentV1().TridentMirrorRelationships("default").Get(
					context.Background(), "test-tmr", metav1.GetOptions{})
				if tc.wantNoFinalizers {
					// Releasing the last finalizer of a deleted TMR removes it from the API.
					assert.True(t, apierrors.IsNotFound(getErr),
						"a deleted TMR must release its finalizer and leave the API, got: %v", getErr)
					return
				}
				require.NoError(t, getErr, "the TMR must still be in the API")
				assert.True(t, got.HasTridentFinalizers(), "a live TMR must keep the Trident finalizer")
				if tc.wantState != "" {
					require.NotEmpty(t, got.Status.Conditions, "the TMR must have a status condition")
					assert.Equal(t, tc.wantState, got.Status.Conditions[0].MirrorState,
						"the TMR condition must carry the expected mirror state")
					if tc.wantMessage != "" {
						assert.Contains(t, got.Status.Conditions[0].Message, tc.wantMessage,
							"the TMR condition message must explain the state")
					}
					if tc.wantStatusWrites == 0 {
						assert.Empty(t, got.Status.Conditions[0].LastTransitionTime,
							"an unchanged mirror state must not stamp a new transition time")
					}
				}
			})
		}
	})
}
func TestHandleIndividualVolumeMapping_EdgeCases(t *testing.T) {
	t.Run("PVCNotFound", func(t *testing.T) {
		controller, mockCtrl, _ := setupMirrorRelationshipTest(t)
		defer mockCtrl.Finish()
		ctx := context.Background()
		tmr := createTestTMR("test-tmr", "default")
		volumeMapping := tmr.Spec.VolumeMappings[0]
		condition := &netappv1.TridentMirrorRelationshipCondition{
			LocalPVCName: "test-pvc",
		}
		result, err := controller.handleIndividualVolumeMapping(ctx, tmr, volumeMapping, condition)
		assert.Nil(t, result)
		assert.Error(t, err)
		assert.True(t, errors.IsReconcileDeferredError(err))
		assert.Contains(t, err.Error(), "Local PVC for TridentMirrorRelationship does not yet exist")
	})
	t.Run("PVCExistsButPVNotFound", func(t *testing.T) {
		controller, mockCtrl, _ := setupMirrorRelationshipTest(t)
		defer mockCtrl.Finish()
		ctx := context.Background()
		// Create PVC without PV
		pvc := &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-pvc",
				Namespace: "default",
			},
			Spec: corev1.PersistentVolumeClaimSpec{
				VolumeName: "test-pv",
			},
		}
		_, err := controller.kubeClientset.CoreV1().PersistentVolumeClaims("default").Create(ctx, pvc, metav1.CreateOptions{})
		assert.NoError(t, err)
		tmr := createTestTMR("test-tmr", "default")
		volumeMapping := tmr.Spec.VolumeMappings[0]
		condition := &netappv1.TridentMirrorRelationshipCondition{
			LocalPVCName: "test-pvc",
		}
		result, err := controller.handleIndividualVolumeMapping(ctx, tmr, volumeMapping, condition)
		assert.Nil(t, result)
		assert.Error(t, err)
		assert.True(t, errors.IsReconcileDeferredError(err))
		assert.Contains(t, err.Error(), "PV for local PVC for TridentMirrorRelationship does not yet exist")
	})
	t.Run("PVExistsWithoutCSI", func(t *testing.T) {
		controller, mockCtrl, _ := setupMirrorRelationshipTest(t)
		defer mockCtrl.Finish()
		ctx := context.Background()
		// Create PV without CSI
		pv := &corev1.PersistentVolume{
			ObjectMeta: metav1.ObjectMeta{
				Name: "test-pv",
			},
			Spec: corev1.PersistentVolumeSpec{
				// No CSI spec
			},
		}
		_, err := controller.kubeClientset.CoreV1().PersistentVolumes().Create(ctx, pv, metav1.CreateOptions{})
		assert.NoError(t, err)
		// Create PVC
		pvc := &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-pvc",
				Namespace: "default",
			},
			Spec: corev1.PersistentVolumeClaimSpec{
				VolumeName: "test-pv",
			},
		}
		_, err = controller.kubeClientset.CoreV1().PersistentVolumeClaims("default").Create(ctx, pvc, metav1.CreateOptions{})
		assert.NoError(t, err)
		tmr := createTestTMR("test-tmr", "default")
		volumeMapping := tmr.Spec.VolumeMappings[0]
		condition := &netappv1.TridentMirrorRelationshipCondition{
			LocalPVCName: "test-pvc",
		}
		result, err := controller.handleIndividualVolumeMapping(ctx, tmr, volumeMapping, condition)
		assert.Nil(t, result)
		assert.Error(t, err)
		assert.True(t, errors.IsReconcileDeferredError(err))
		assert.Contains(t, err.Error(), "PV for local PVC for TridentMirrorRelationship does not yet exist")
	})
	t.Run("PVExistsWithoutInternalName", func(t *testing.T) {
		controller, mockCtrl, _ := setupMirrorRelationshipTest(t)
		defer mockCtrl.Finish()
		ctx := context.Background()
		// Create PV with CSI but without internal name
		pv := &corev1.PersistentVolume{
			ObjectMeta: metav1.ObjectMeta{
				Name: "test-pv",
			},
			Spec: corev1.PersistentVolumeSpec{
				PersistentVolumeSource: corev1.PersistentVolumeSource{
					CSI: &corev1.CSIPersistentVolumeSource{
						VolumeHandle: "test-volume-handle",
						VolumeAttributes: map[string]string{
							// Missing internalName
							"protocol": "file",
						},
					},
				},
			},
		}
		_, err := controller.kubeClientset.CoreV1().PersistentVolumes().Create(ctx, pv, metav1.CreateOptions{})
		assert.NoError(t, err)
		// Create PVC
		pvc := &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-pvc",
				Namespace: "default",
			},
			Spec: corev1.PersistentVolumeClaimSpec{
				VolumeName: "test-pv",
			},
		}
		_, err = controller.kubeClientset.CoreV1().PersistentVolumeClaims("default").Create(ctx, pvc, metav1.CreateOptions{})
		assert.NoError(t, err)
		tmr := createTestTMR("test-tmr", "default")
		volumeMapping := tmr.Spec.VolumeMappings[0]
		condition := &netappv1.TridentMirrorRelationshipCondition{
			LocalPVCName: "test-pvc",
		}
		result, err := controller.handleIndividualVolumeMapping(ctx, tmr, volumeMapping, condition)
		assert.Nil(t, result)
		assert.Error(t, err)
		assert.True(t, errors.IsReconcileDeferredError(err))
		assert.Contains(t, err.Error(), "does not yet have an internal volume name set")
	})
	t.Run("VolumeNotFoundInOrchestrator", func(t *testing.T) {
		controller, mockCtrl, orchestrator := setupMirrorRelationshipTest(t)
		defer mockCtrl.Finish()
		ctx := context.Background()
		// Create complete PV with CSI and internal name
		pv := &corev1.PersistentVolume{
			ObjectMeta: metav1.ObjectMeta{
				Name: "test-pv",
			},
			Spec: corev1.PersistentVolumeSpec{
				PersistentVolumeSource: corev1.PersistentVolumeSource{
					CSI: &corev1.CSIPersistentVolumeSource{
						VolumeHandle: "test-volume-handle",
						VolumeAttributes: map[string]string{
							"internalName": "test-internal-volume",
							"protocol":     "file",
						},
					},
				},
			},
		}
		_, err := controller.kubeClientset.CoreV1().PersistentVolumes().Create(ctx, pv, metav1.CreateOptions{})
		assert.NoError(t, err)
		// Create PVC
		pvc := &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-pvc",
				Namespace: "default",
			},
			Spec: corev1.PersistentVolumeClaimSpec{
				VolumeName: "test-pv",
			},
		}
		_, err = controller.kubeClientset.CoreV1().PersistentVolumeClaims("default").Create(ctx, pvc, metav1.CreateOptions{})
		assert.NoError(t, err)
		// Mock orchestrator to return volume not found
		orchestrator.EXPECT().GetVolume(ctx, "test-volume-handle").Return(nil, errors.NotFoundError("volume not found"))
		tmr := createTestTMR("test-tmr", "default")
		volumeMapping := tmr.Spec.VolumeMappings[0]
		condition := &netappv1.TridentMirrorRelationshipCondition{
			LocalPVCName: "test-pvc",
		}
		result, err := controller.handleIndividualVolumeMapping(ctx, tmr, volumeMapping, condition)
		assert.NotNil(t, result)
		assert.NoError(t, err)
		assert.Equal(t, netappv1.MirrorStateFailed, result.MirrorState)
	})
	t.Run("BackendCannotMirror", func(t *testing.T) {
		controller, mockCtrl, orchestrator := setupMirrorRelationshipTest(t)
		defer mockCtrl.Finish()
		ctx := context.Background()
		// Create complete PV with CSI and internal name
		pv := &corev1.PersistentVolume{
			ObjectMeta: metav1.ObjectMeta{
				Name: "test-pv",
			},
			Spec: corev1.PersistentVolumeSpec{
				PersistentVolumeSource: corev1.PersistentVolumeSource{
					CSI: &corev1.CSIPersistentVolumeSource{
						VolumeHandle: "test-volume-handle",
						VolumeAttributes: map[string]string{
							"internalName": "test-internal-volume",
							"protocol":     "file",
						},
					},
				},
			},
		}
		_, err := controller.kubeClientset.CoreV1().PersistentVolumes().Create(ctx, pv, metav1.CreateOptions{})
		assert.NoError(t, err)
		// Create PVC
		pvc := &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-pvc",
				Namespace: "default",
			},
			Spec: corev1.PersistentVolumeClaimSpec{
				VolumeName: "test-pv",
			},
		}
		_, err = controller.kubeClientset.CoreV1().PersistentVolumeClaims("default").Create(ctx, pvc, metav1.CreateOptions{})
		assert.NoError(t, err)
		// Mock orchestrator to return volume but backend cannot mirror
		mockVolume := &storage.VolumeExternal{
			BackendUUID: "test-backend-uuid",
			Config: &storage.VolumeConfig{
				InternalName: "test-internal-volume",
			},
		}
		orchestrator.EXPECT().GetVolume(ctx, "test-volume-handle").Return(mockVolume, nil)
		orchestrator.EXPECT().CanBackendMirror(ctx, "test-backend-uuid").Return(false, nil)
		tmr := createTestTMR("test-tmr", "default")
		volumeMapping := tmr.Spec.VolumeMappings[0]
		condition := &netappv1.TridentMirrorRelationshipCondition{
			LocalPVCName: "test-pvc",
		}
		result, err := controller.handleIndividualVolumeMapping(ctx, tmr, volumeMapping, condition)
		assert.NotNil(t, result)
		assert.NoError(t, err)
		assert.Equal(t, netappv1.MirrorStateInvalid, result.MirrorState)
		assert.Contains(t, result.Message, "backend does not support mirroring")
	})
	t.Run("PromotedMirrorSkipsBackendCheck", func(t *testing.T) {
		controller, mockCtrl, orchestrator := setupMirrorRelationshipTest(t)
		defer mockCtrl.Finish()
		ctx := context.Background()
		// Create complete PV with CSI and internal name
		pv := &corev1.PersistentVolume{
			ObjectMeta: metav1.ObjectMeta{
				Name: "test-pv",
			},
			Spec: corev1.PersistentVolumeSpec{
				PersistentVolumeSource: corev1.PersistentVolumeSource{
					CSI: &corev1.CSIPersistentVolumeSource{
						VolumeHandle: "test-volume-handle",
						VolumeAttributes: map[string]string{
							"internalName": "test-internal-volume",
							"protocol":     "file",
						},
					},
				},
			},
		}
		_, err := controller.kubeClientset.CoreV1().PersistentVolumes().Create(ctx, pv, metav1.CreateOptions{})
		assert.NoError(t, err)
		// Create PVC
		pvc := &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-pvc",
				Namespace: "default",
			},
			Spec: corev1.PersistentVolumeClaimSpec{
				VolumeName: "test-pv",
			},
		}
		_, err = controller.kubeClientset.CoreV1().PersistentVolumeClaims("default").Create(ctx, pvc, metav1.CreateOptions{})
		assert.NoError(t, err)
		// Mock orchestrator to return volume
		mockVolume := &storage.VolumeExternal{
			BackendUUID: "test-backend-uuid",
			Config: &storage.VolumeConfig{
				InternalName: "test-internal-volume",
			},
		}
		orchestrator.EXPECT().GetVolume(ctx, "test-volume-handle").Return(mockVolume, nil)
		orchestrator.EXPECT().GetMirrorStatus(ctx, "test-backend-uuid", "test-internal-volume", "svm1:test-volume").Return("promoted", nil)
		// For promoted mirrors, also expect GetReplicationDetails call
		orchestrator.EXPECT().GetReplicationDetails(ctx, "test-backend-uuid", "test-internal-volume", "svm1:test-volume").Return("MirrorAllSnapshots", "5min", "svm1", nil)
		tmr := createTestTMR("test-tmr", "default")
		tmr.Spec.MirrorState = netappv1.MirrorStatePromoted // Set to promoted
		volumeMapping := tmr.Spec.VolumeMappings[0]
		condition := &netappv1.TridentMirrorRelationshipCondition{
			LocalPVCName: "test-pvc",
		}
		result, err := controller.handleIndividualVolumeMapping(ctx, tmr, volumeMapping, condition)
		assert.NotNil(t, result)
		assert.NoError(t, err)
		// Should not call CanBackendMirror for promoted mirrors
	})

	// Each desired state and orchestrator outcome yields the expected mirror state, message and local
	// fields on the returned condition.
	t.Run("Transitions", func(t *testing.T) {
		isDeferred := func(t assert.TestingT, err error, msgAndArgs ...any) bool {
			return assert.True(t, errors.IsReconcileDeferredError(err), "expected ReconcileDeferredError, got: %v", err)
		}
		isNotReady := func(t assert.TestingT, err error, msgAndArgs ...any) bool {
			return assert.True(t, api.IsNotReadyError(err), "expected NotReadyError, got: %v", err)
		}

		tests := []struct {
			name             string
			specState        string
			promotedSnapshot string
			setupMocks       func(*mockcore.MockOrchestrator)
			// assertErr defaults to assert.NoError; a non-nil error ends the row.
			assertErr   assert.ErrorAssertionFunc
			wantState   string
			wantMessage string
		}{
			{
				name:      "volume lookup failure",
				specState: netappv1.MirrorStateEstablished,
				setupMocks: func(o *mockcore.MockOrchestrator) {
					o.EXPECT().GetVolume(gomock.Any(), "test-volume-handle").
						Return(nil, fmt.Errorf("store down")).Times(1)
				},
				wantState:   netappv1.MirrorStateFailed,
				wantMessage: "Could not find volume at volume handle: test-volume-handle",
			},
			{
				name:      "mirror capability check failure",
				specState: netappv1.MirrorStateEstablished,
				setupMocks: func(o *mockcore.MockOrchestrator) {
					o.EXPECT().GetVolume(gomock.Any(), "test-volume-handle").Return(tmrVolume(), nil).Times(1)
					o.EXPECT().CanBackendMirror(gomock.Any(), tmrBackendUUID).
						Return(false, fmt.Errorf("backend offline")).Times(1)
				},
				wantState:   netappv1.MirrorStateFailed,
				wantMessage: "Error checking if localPVC's backend can support mirroring",
			},
			{
				name:      "release ignores release errors",
				specState: netappv1.MirrorStateReleased,
				setupMocks: func(o *mockcore.MockOrchestrator) {
					expectTMRVolume(o, true, netappv1.MirrorStateEstablished)
					o.EXPECT().ReleaseMirror(gomock.Any(), tmrBackendUUID, "test-volume", tmrInternalName).
						Return(fmt.Errorf("release failed")).Times(1)
				},
				wantMessage: "Releasing snapmirror metadata",
			},
			{
				name:      "establish succeeds",
				specState: netappv1.MirrorStateEstablished,
				setupMocks: func(o *mockcore.MockOrchestrator) {
					expectTMRVolume(o, true, "", netappv1.MirrorStateEstablished)
					expectTMREstablish(o).Return(nil)
					expectTMRReplicationDetails(o)
				},
				wantState: netappv1.MirrorStateEstablished,
			},
			{
				name:      "establish failure",
				specState: netappv1.MirrorStateEstablished,
				setupMocks: func(o *mockcore.MockOrchestrator) {
					expectTMRVolume(o, true, netappv1.MirrorStateEstablishing)
					expectTMREstablish(o).Return(fmt.Errorf("peer missing"))
					expectTMRReplicationDetails(o)
				},
				wantState:   netappv1.MirrorStateFailed,
				wantMessage: "Could not establish mirror",
			},
			{
				name:      "establish not ready requeues",
				specState: netappv1.MirrorStateEstablished,
				setupMocks: func(o *mockcore.MockOrchestrator) {
					expectTMRVolume(o, true, "")
					expectTMREstablish(o).Return(api.NotReadyError("initializing"))
				},
				assertErr: isDeferred,
			},
			{
				name:      "establish unsupported marks invalid",
				specState: netappv1.MirrorStateEstablished,
				setupMocks: func(o *mockcore.MockOrchestrator) {
					expectTMRVolume(o, true, "")
					expectTMREstablish(o).Return(errors.UnsupportedError("no snapmirror license"))
					expectTMRReplicationDetails(o)
				},
				wantState:   netappv1.MirrorStateInvalid,
				wantMessage: "no snapmirror license",
			},
			{
				name:      "reestablish succeeds",
				specState: netappv1.MirrorStateReestablished,
				setupMocks: func(o *mockcore.MockOrchestrator) {
					expectTMRVolume(o, true, netappv1.MirrorStatePromoted, netappv1.MirrorStateEstablished)
					o.EXPECT().ReestablishMirror(gomock.Any(), tmrBackendUUID, "test-volume", tmrInternalName,
						tmrRemoteHandle, "MirrorAllSnapshots", "5min").Return(nil).Times(1)
					expectTMRReplicationDetails(o)
				},
				wantState: netappv1.MirrorStateReestablished,
			},
			{
				name:      "reestablish failure",
				specState: netappv1.MirrorStateReestablished,
				setupMocks: func(o *mockcore.MockOrchestrator) {
					expectTMRVolume(o, true, netappv1.MirrorStatePromoted)
					o.EXPECT().ReestablishMirror(gomock.Any(), tmrBackendUUID, "test-volume", tmrInternalName,
						tmrRemoteHandle, "MirrorAllSnapshots", "5min").Return(fmt.Errorf("resync failed")).Times(1)
					expectTMRReplicationDetails(o)
				},
				wantState:   netappv1.MirrorStateFailed,
				wantMessage: "Could not reestablish mirror",
			},
			{
				name:             "promote waits for snapshot",
				specState:        netappv1.MirrorStatePromoted,
				promotedSnapshot: "snap-1",
				setupMocks: func(o *mockcore.MockOrchestrator) {
					expectTMRVolume(o, false, netappv1.MirrorStateEstablished)
					expectTMRPromote(o, "snap-1").Return(true, nil)
					expectTMRReplicationDetails(o)
				},
				wantState:   netappv1.MirrorStatePromoting,
				wantMessage: "Waiting for snapshot snap-1",
			},
			{
				name:      "promote failure",
				specState: netappv1.MirrorStatePromoted,
				setupMocks: func(o *mockcore.MockOrchestrator) {
					expectTMRVolume(o, false, netappv1.MirrorStateEstablished)
					expectTMRPromote(o, "").Return(false, fmt.Errorf("break failed"))
					expectTMRReplicationDetails(o)
				},
				wantState:   netappv1.MirrorStateFailed,
				wantMessage: "Could not promote mirror",
			},
			{
				name:      "promote not ready",
				specState: netappv1.MirrorStatePromoted,
				setupMocks: func(o *mockcore.MockOrchestrator) {
					expectTMRVolume(o, false, netappv1.MirrorStateEstablished)
					expectTMRPromote(o, "").Return(false, api.NotReadyError("transferring"))
				},
				assertErr: isNotReady,
			},
		}

		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				controller, mockCtrl, orchestrator := setupMirrorRelationshipTest(t)
				defer mockCtrl.Finish()
				createTMRVolume(t, controller)
				tc.setupMocks(orchestrator)

				tmr := createTestTMR("test-tmr", "default")
				tmr.Spec.MirrorState = tc.specState
				volumeMapping := tmr.Spec.VolumeMappings[0]
				volumeMapping.PromotedSnapshotHandle = tc.promotedSnapshot
				condition := &netappv1.TridentMirrorRelationshipCondition{LocalPVCName: "stale-pvc", Message: "stale"}

				result, err := controller.handleIndividualVolumeMapping(
					context.Background(), tmr, volumeMapping, condition)
				assertErr := tc.assertErr
				if assertErr == nil {
					assertErr = assert.NoError
				}
				assertErr(t, err, "handleIndividualVolumeMapping must return the expected error")
				if err != nil {
					return
				}
				require.NotNil(t, result, "a handled mapping must return a condition")
				assert.Equal(t, tc.wantState, result.MirrorState, "the condition must carry the derived mirror state")
				assert.Equal(t, tc.wantMessage, result.Message, "the stale message must be replaced by the outcome")
				assert.Equal(t, "test-pvc", result.LocalPVCName, "the condition must name the mapping's local PVC")
				assert.Equal(t, tmrRemoteHandle, result.RemoteVolumeHandle, "the condition must name the remote volume")
			})
		}
	})
}
func TestGetCurrentMirrorState_EdgeCases(t *testing.T) {
	t.Run("UnsupportedError", func(t *testing.T) {
		controller, mockCtrl, orchestrator := setupMirrorRelationshipTest(t)
		defer mockCtrl.Finish()
		ctx := context.Background()
		// Mock orchestrator to return unsupported error
		orchestrator.EXPECT().GetMirrorStatus(ctx, "backend-uuid", "local-volume", "remote-handle").
			Return("", errors.UnsupportedError("mirroring not supported"))
		state, err := controller.getCurrentMirrorState(ctx, netappv1.MirrorStateEstablished, "backend-uuid", "local-volume", "remote-handle")
		assert.NoError(t, err)
		assert.Equal(t, "promoted", state) // Should return "promoted" for unsupported error
	})
	t.Run("OtherError", func(t *testing.T) {
		controller, mockCtrl, orchestrator := setupMirrorRelationshipTest(t)
		defer mockCtrl.Finish()
		ctx := context.Background()
		// Mock orchestrator to return other error
		orchestrator.EXPECT().GetMirrorStatus(ctx, "backend-uuid", "local-volume", "remote-handle").
			Return("", fmt.Errorf("some other error"))
		state, err := controller.getCurrentMirrorState(ctx, netappv1.MirrorStateEstablished, "backend-uuid", "local-volume", "remote-handle")
		assert.Error(t, err)
		assert.Equal(t, "", state)
	})
	t.Run("SuccessfulStatus", func(t *testing.T) {
		controller, mockCtrl, orchestrator := setupMirrorRelationshipTest(t)
		defer mockCtrl.Finish()
		ctx := context.Background()
		// Mock orchestrator to return successful status
		orchestrator.EXPECT().GetMirrorStatus(ctx, "backend-uuid", "local-volume", "remote-handle").
			Return("established", nil)
		state, err := controller.getCurrentMirrorState(ctx, netappv1.MirrorStateEstablished, "backend-uuid", "local-volume", "remote-handle")
		assert.NoError(t, err)
		assert.Equal(t, "established", state)
	})
}
func TestEnsureMirrorReadyForDeletion_EdgeCases(t *testing.T) {
	t.Run("VolumeNotFoundIsReadyForDeletion", func(t *testing.T) {
		controller, mockCtrl, _ := setupMirrorRelationshipTest(t)
		defer mockCtrl.Finish()
		ctx := context.Background()
		tmr := createTestTMR("test-tmr", "default")
		volumeMapping := tmr.Spec.VolumeMappings[0]
		condition := &netappv1.TridentMirrorRelationshipCondition{
			LocalPVCName:      "test-pvc",
			LocalVolumeHandle: "svm1:test-volume",
		}
		// This test will try to handleIndividualVolumeMapping but since we don't have PVC, it will defer
		ready, err := controller.ensureMirrorReadyForDeletion(ctx, tmr, volumeMapping, condition)
		assert.NoError(t, err)
		assert.True(t, ready) // Should be ready when volume doesn't exist (reconcile deferred)
	})
	t.Run("MirrorInPromotedState", func(t *testing.T) {
		controller, mockCtrl, _ := setupMirrorRelationshipTest(t)
		defer mockCtrl.Finish()
		ctx := context.Background()
		tmr := createTestTMR("test-tmr", "default")
		volumeMapping := tmr.Spec.VolumeMappings[0]
		condition := &netappv1.TridentMirrorRelationshipCondition{
			LocalPVCName:      "test-pvc",
			LocalVolumeHandle: "svm1:test-volume",
			MirrorState:       netappv1.MirrorStatePromoted,
		}
		// This test will try to handleIndividualVolumeMapping but since we don't have PVC, it will defer
		ready, err := controller.ensureMirrorReadyForDeletion(ctx, tmr, volumeMapping, condition)
		assert.NoError(t, err)
		assert.True(t, ready) // Should be ready when already promoted
	})
	t.Run("MirrorNotPromotedNeedsPVCCreation", func(t *testing.T) {
		controller, mockCtrl, orchestrator := setupMirrorRelationshipTest(t)
		defer mockCtrl.Finish()
		ctx := context.Background()
		// Create complete PV with CSI and internal name
		pv := &corev1.PersistentVolume{
			ObjectMeta: metav1.ObjectMeta{
				Name: "test-pv",
			},
			Spec: corev1.PersistentVolumeSpec{
				PersistentVolumeSource: corev1.PersistentVolumeSource{
					CSI: &corev1.CSIPersistentVolumeSource{
						VolumeHandle: "test-volume-handle",
						VolumeAttributes: map[string]string{
							"internalName": "test-internal-volume",
							"protocol":     "file",
						},
					},
				},
			},
		}
		_, err := controller.kubeClientset.CoreV1().PersistentVolumes().Create(ctx, pv, metav1.CreateOptions{})
		assert.NoError(t, err)
		// Create PVC
		pvc := &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-pvc",
				Namespace: "default",
			},
			Spec: corev1.PersistentVolumeClaimSpec{
				VolumeName: "test-pv",
			},
		}
		_, err = controller.kubeClientset.CoreV1().PersistentVolumeClaims("default").Create(ctx, pvc, metav1.CreateOptions{})
		assert.NoError(t, err)
		// Mock orchestrator calls for promotion workflow
		mockVolume := &storage.VolumeExternal{
			BackendUUID: "test-backend-uuid",
			Config: &storage.VolumeConfig{
				InternalName: "test-internal-volume",
			},
		}
		orchestrator.EXPECT().GetVolume(ctx, "test-volume-handle").Return(mockVolume, nil)
		orchestrator.EXPECT().GetMirrorStatus(ctx, "test-backend-uuid", "test-internal-volume", "svm1:test-volume").Return("promoted", nil)
		orchestrator.EXPECT().GetReplicationDetails(ctx, "test-backend-uuid", "test-internal-volume", "svm1:test-volume").Return("MirrorAllSnapshots", "5min", "svm1", nil)
		tmr := createTestTMR("test-tmr", "default")
		volumeMapping := tmr.Spec.VolumeMappings[0]
		condition := &netappv1.TridentMirrorRelationshipCondition{
			LocalPVCName:      "test-pvc",
			LocalVolumeHandle: "svm1:test-volume",
			MirrorState:       netappv1.MirrorStateEstablished,
		}
		ready, err := controller.ensureMirrorReadyForDeletion(ctx, tmr, volumeMapping, condition)
		assert.NoError(t, err)
		assert.True(t, ready) // Should be ready when status is promoted
	})
	t.Run("MirrorNotReadyForDeletion", func(t *testing.T) {
		controller, mockCtrl, orchestrator := setupMirrorRelationshipTest(t)
		defer mockCtrl.Finish()
		ctx := context.Background()
		// Create complete PV with CSI and internal name
		pv := &corev1.PersistentVolume{
			ObjectMeta: metav1.ObjectMeta{
				Name: "test-pv",
			},
			Spec: corev1.PersistentVolumeSpec{
				PersistentVolumeSource: corev1.PersistentVolumeSource{
					CSI: &corev1.CSIPersistentVolumeSource{
						VolumeHandle: "test-volume-handle",
						VolumeAttributes: map[string]string{
							"internalName": "test-internal-volume",
							"protocol":     "file",
						},
					},
				},
			},
		}
		_, err := controller.kubeClientset.CoreV1().PersistentVolumes().Create(ctx, pv, metav1.CreateOptions{})
		assert.NoError(t, err)
		// Create PVC
		pvc := &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-pvc",
				Namespace: "default",
			},
			Spec: corev1.PersistentVolumeClaimSpec{
				VolumeName: "test-pv",
			},
		}
		_, err = controller.kubeClientset.CoreV1().PersistentVolumeClaims("default").Create(ctx, pvc, metav1.CreateOptions{})
		assert.NoError(t, err)
		// Mock orchestrator calls for promotion that results in "promoting" state (not ready for deletion)
		mockVolume := &storage.VolumeExternal{
			BackendUUID: "test-backend-uuid",
			Config: &storage.VolumeConfig{
				InternalName: "test-internal-volume",
				Name:         "test-volume",
			},
		}
		orchestrator.EXPECT().GetVolume(ctx, "test-volume-handle").Return(mockVolume, nil)
		orchestrator.EXPECT().GetMirrorStatus(ctx, "test-backend-uuid", "test-internal-volume", "svm1:test-volume").Return("established", nil)
		orchestrator.EXPECT().GetReplicationDetails(ctx, "test-backend-uuid", "test-internal-volume", "svm1:test-volume").Return("MirrorAllSnapshots", "5min", "svm1", nil)
		// For promotion attempt that succeeds but results in "promoting" state
		orchestrator.EXPECT().PromoteMirror(ctx, "test-backend-uuid", "test-volume", "test-internal-volume", "svm1:test-volume", "").Return(false, nil)
		tmr := createTestTMR("test-tmr", "default")
		volumeMapping := tmr.Spec.VolumeMappings[0]
		condition := &netappv1.TridentMirrorRelationshipCondition{
			LocalPVCName:      "test-pvc",
			LocalVolumeHandle: "svm1:test-volume",
			MirrorState:       netappv1.MirrorStateEstablished,
		}
		ready, err := controller.ensureMirrorReadyForDeletion(ctx, tmr, volumeMapping, condition)
		assert.NoError(t, err)
		assert.False(t, ready) // Should not be ready when promotion is in progress (MirrorStatePromoting)
	})
	t.Run("MirrorPromotionSucceeds", func(t *testing.T) {
		controller, mockCtrl, orchestrator := setupMirrorRelationshipTest(t)
		defer mockCtrl.Finish()
		ctx := context.Background()
		// Create complete PV with CSI and internal name
		pv := &corev1.PersistentVolume{
			ObjectMeta: metav1.ObjectMeta{
				Name: "test-pv",
			},
			Spec: corev1.PersistentVolumeSpec{
				PersistentVolumeSource: corev1.PersistentVolumeSource{
					CSI: &corev1.CSIPersistentVolumeSource{
						VolumeHandle: "test-volume-handle",
						VolumeAttributes: map[string]string{
							"internalName": "test-internal-volume",
							"protocol":     "file",
						},
					},
				},
			},
		}
		_, err := controller.kubeClientset.CoreV1().PersistentVolumes().Create(ctx, pv, metav1.CreateOptions{})
		assert.NoError(t, err)
		// Create PVC
		pvc := &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-pvc",
				Namespace: "default",
			},
			Spec: corev1.PersistentVolumeClaimSpec{
				VolumeName: "test-pv",
			},
		}
		_, err = controller.kubeClientset.CoreV1().PersistentVolumeClaims("default").Create(ctx, pvc, metav1.CreateOptions{})
		assert.NoError(t, err)
		// Mock orchestrator calls - when we have a promoted mirror already
		mockVolume := &storage.VolumeExternal{
			BackendUUID: "test-backend-uuid",
			Config: &storage.VolumeConfig{
				InternalName: "test-internal-volume",
			},
		}
		orchestrator.EXPECT().GetVolume(ctx, "test-volume-handle").Return(mockVolume, nil)
		orchestrator.EXPECT().GetMirrorStatus(ctx, "test-backend-uuid", "test-internal-volume", "svm1:test-volume").Return("promoted", nil)
		orchestrator.EXPECT().GetReplicationDetails(ctx, "test-backend-uuid", "test-internal-volume", "svm1:test-volume").Return("MirrorAllSnapshots", "5min", "svm1", nil)
		tmr := createTestTMR("test-tmr", "default")
		volumeMapping := tmr.Spec.VolumeMappings[0]
		condition := &netappv1.TridentMirrorRelationshipCondition{
			LocalPVCName:      "test-pvc",
			LocalVolumeHandle: "svm1:test-volume",
			MirrorState:       netappv1.MirrorStateEstablished,
		}
		ready, err := controller.ensureMirrorReadyForDeletion(ctx, tmr, volumeMapping, condition)
		assert.NoError(t, err)
		assert.True(t, ready) // Should be ready when mirror is already promoted
	})
}

const (
	tmrBackendUUID  = "test-backend-uuid"
	tmrInternalName = "test-internal-volume"
	tmrRemoteHandle = "svm1:test-volume"
)

// createTMRVolume seeds the kube clientset with the bound PVC/PV pair that createTestTMR references.
func createTMRVolume(t *testing.T, controller *TridentCrdController) {
	t.Helper()

	pv := &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pv"},
		Spec: corev1.PersistentVolumeSpec{
			PersistentVolumeSource: corev1.PersistentVolumeSource{
				CSI: &corev1.CSIPersistentVolumeSource{
					VolumeHandle:     "test-volume-handle",
					VolumeAttributes: map[string]string{"internalName": tmrInternalName},
				},
			},
		},
	}
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pvc", Namespace: "default"},
		Spec:       corev1.PersistentVolumeClaimSpec{VolumeName: "test-pv"},
	}
	_, err := controller.kubeClientset.CoreV1().PersistentVolumes().Create(
		context.Background(), pv, metav1.CreateOptions{})
	require.NoError(t, err, "the local PV must be created in the fake API")
	_, err = controller.kubeClientset.CoreV1().PersistentVolumeClaims("default").Create(
		context.Background(), pvc, metav1.CreateOptions{})
	require.NoError(t, err, "the local PVC must be created in the fake API")
}

func tmrVolume() *storage.VolumeExternal {
	return &storage.VolumeExternal{
		BackendUUID: tmrBackendUUID,
		Config:      &storage.VolumeConfig{Name: "test-volume", InternalName: tmrInternalName},
	}
}

// expectTMRVolume sets up the orchestrator calls shared by every mapping that reaches the backend.
// checksMirror is true when the desired state is not Promoted, so the backend's mirror capability is
// checked exactly once; otherwise CanBackendMirror must not be called.
func expectTMRVolume(o *mockcore.MockOrchestrator, checksMirror bool, mirrorStates ...string) {
	o.EXPECT().GetVolume(gomock.Any(), "test-volume-handle").Return(tmrVolume(), nil).Times(1)
	if checksMirror {
		o.EXPECT().CanBackendMirror(gomock.Any(), tmrBackendUUID).Return(true, nil).Times(1)
	}
	for _, state := range mirrorStates {
		o.EXPECT().GetMirrorStatus(gomock.Any(), tmrBackendUUID, tmrInternalName, tmrRemoteHandle).
			Return(state, nil).Times(1)
	}
}

func expectTMRReplicationDetails(o *mockcore.MockOrchestrator) {
	o.EXPECT().GetReplicationDetails(gomock.Any(), tmrBackendUUID, tmrInternalName, tmrRemoteHandle).
		Return("MirrorAllSnapshots", "5min", "svm1", nil).Times(1)
}

func expectTMREstablish(o *mockcore.MockOrchestrator) *gomock.Call {
	return o.EXPECT().EstablishMirror(gomock.Any(), tmrBackendUUID, "test-volume", tmrInternalName,
		tmrRemoteHandle, "MirrorAllSnapshots", "5min").Times(1)
}

func expectTMRPromote(o *mockcore.MockOrchestrator, snapshotHandle string) *gomock.Call {
	return o.EXPECT().PromoteMirror(gomock.Any(), tmrBackendUUID, "test-volume", tmrInternalName,
		tmrRemoteHandle, snapshotHandle).Times(1)
}

// countTMRStatusWrites returns how many status updates reached the tridentmirrorrelationships resource.
func countTMRStatusWrites(crdClient *Clientset) int {
	writes := 0
	for _, action := range crdClient.Actions() {
		if action.GetVerb() == "update" && action.GetResource().Resource == "tridentmirrorrelationships" &&
			action.GetSubresource() == "status" {
			writes++
		}
	}
	return writes
}

// TestUpdateTMRHandler pins that updateTMRHandler ignores non-TMR objects, queues a TMR that is
// transitioning between mirror states, and rejects changes to immutable TMR fields with a Failed
// condition (when the CR is in the API) without queueing them.
func TestUpdateTMRHandler(t *testing.T) {
	changed := func(mutate func(*netappv1.TridentMirrorRelationship)) func() (any, any) {
		return func() (any, any) {
			oldTMR := createTestTMR("test-tmr", "default")
			newTMR := oldTMR.DeepCopy()
			newTMR.Generation++
			mutate(newTMR)
			return oldTMR, newTMR
		}
	}
	changeLocalPVC := changed(func(newTMR *netappv1.TridentMirrorRelationship) {
		newTMR.Spec.VolumeMappings[0].LocalPVCName = "other-pvc"
	})
	changeRemoteHandle := changed(func(newTMR *netappv1.TridentMirrorRelationship) {
		newTMR.Spec.VolumeMappings[0].RemoteVolumeHandle = "svm2:other"
	})
	changePolicy := changed(func(newTMR *netappv1.TridentMirrorRelationship) {
		newTMR.Spec.ReplicationPolicy = "MirrorLatest"
	})

	tests := []struct {
		name    string
		objects func() (oldObj, newObj any)
		inAPI   bool
		// wantQueued is the work queue length after the update.
		wantQueued int
		// wantStatusWrites is the exact number of status writes the update must attempt.
		wantStatusWrites int
		// wantMessage is the Failed condition message persisted when the CR is in the API.
		wantMessage string
	}{
		{
			name:    "invalid object",
			objects: func() (any, any) { return 42, 42 },
		},
		{
			name: "transitioning state is queued",
			objects: func() (any, any) {
				oldTMR := createTestTMR("test-tmr", "default")
				oldTMR.Status.Conditions[0].MirrorState = netappv1.MirrorStateEstablishing
				return oldTMR, oldTMR.DeepCopy()
			},
			wantQueued: 1,
		},
		{
			name:             "local PVC name change in API",
			objects:          changeLocalPVC,
			inAPI:            true,
			wantStatusWrites: 1,
			wantMessage:      "localPVCName may not be changed from test-pvc",
		},
		{
			name:             "local PVC name change not in API",
			objects:          changeLocalPVC,
			wantStatusWrites: 1,
		},
		{
			name:             "remote volume handle change in API",
			objects:          changeRemoteHandle,
			inAPI:            true,
			wantStatusWrites: 1,
			wantMessage:      "remoteVolumeHandle may not be changed from svm1:test-volume",
		},
		{
			name:             "remote volume handle change not in API",
			objects:          changeRemoteHandle,
			wantStatusWrites: 1,
		},
		{
			name:             "replication policy change in API",
			objects:          changePolicy,
			inAPI:            true,
			wantStatusWrites: 1,
			wantMessage:      "replication policy may not be changed from MirrorAllSnapshots",
		},
		{
			name:             "replication policy change not in API",
			objects:          changePolicy,
			wantStatusWrites: 1,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			controller, mockCtrl, _ := setupMirrorRelationshipTest(t)
			defer mockCtrl.Finish()
			oldObj, newObj := tc.objects()
			if tc.inAPI {
				oldTMR, ok := oldObj.(*netappv1.TridentMirrorRelationship)
				require.True(t, ok, "only a TMR can be created in the fake API")
				_, err := controller.crdClientset.TridentV1().TridentMirrorRelationships("default").Create(
					context.Background(), oldTMR, metav1.CreateOptions{})
				require.NoError(t, err, "the TMR must be created in the fake API")
			}

			controller.updateTMRHandler(oldObj, newObj)
			assert.Equal(t, tc.wantQueued, controller.workqueue.Len(),
				"only a transitioning TMR must be queued; rejected changes and non-TMR objects must not be")
			assert.Equal(t, tc.wantStatusWrites, countTMRStatusWrites(controller.crdClientset.(*Clientset)),
				"only a rejected change must attempt a Failed status write, exactly once")

			if tc.wantMessage == "" {
				return
			}
			got, err := controller.crdClientset.TridentV1().TridentMirrorRelationships("default").Get(
				context.Background(), "test-tmr", metav1.GetOptions{})
			require.NoError(t, err, "the TMR must still be in the API")
			require.NotEmpty(t, got.Status.Conditions, "the rejection must be written as a condition")
			assert.Equal(t, netappv1.MirrorStateFailed, got.Status.Conditions[0].MirrorState,
				"a rejected change must mark the TMR Failed")
			assert.Equal(t, tc.wantMessage, got.Status.Conditions[0].Message,
				"the condition must name the field that may not change")
		})
	}
}

// TestUpdateTMRCR_Error pins that updateTMRCR surfaces NotFound for a TMR missing from the API.
func TestUpdateTMRCR_Error(t *testing.T) {
	controller, mockCtrl, _ := setupMirrorRelationshipTest(t)
	defer mockCtrl.Finish()

	_, err := controller.updateTMRCR(context.Background(), createTestTMR("missing", "default"))
	assert.True(t, apierrors.IsNotFound(err), "a TMR missing from the API must surface NotFound, got: %v", err)
}
