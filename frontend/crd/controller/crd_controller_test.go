// Copyright 2026 NetApp, Inc. All Rights Reserved.
package controller

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	snapv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	fakesnapshots "github.com/kubernetes-csi/external-snapshotter/client/v8/clientset/versioned/fake"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/workqueue"

	"github.com/netapp/trident/config"
	controllerhelpers "github.com/netapp/trident/frontend/csi/controller_helpers"
	. "github.com/netapp/trident/logging"
	mockcore "github.com/netapp/trident/mocks/mock_core"
	mockindexers "github.com/netapp/trident/mocks/mock_frontend/crd/controller/indexers"
	mockindexer "github.com/netapp/trident/mocks/mock_frontend/crd/controller/indexers/indexer"
	mockk8s "github.com/netapp/trident/mocks/mock_frontend/mock_csi/mock_controller_helpers/mock_kubernetes_helper"
	persistentstore "github.com/netapp/trident/persistent_store"
	tridentv1 "github.com/netapp/trident/persistent_store/crd/apis/netapp/v1"
	tridentlisters "github.com/netapp/trident/persistent_store/crd/client/listers/netapp/v1"
	"github.com/netapp/trident/pkg/collection"
	"github.com/netapp/trident/storage"
	fakeStorage "github.com/netapp/trident/storage/fake"
	drivers "github.com/netapp/trident/storage_drivers"
	"github.com/netapp/trident/storage_drivers/fake"
	testutils2 "github.com/netapp/trident/storage_drivers/fake/test_utils"
	"github.com/netapp/trident/utils/errors"
	"github.com/netapp/trident/utils/models"
)

var (
	propagationPolicy = metav1.DeletePropagationBackground
	deleteOptions     = metav1.DeleteOptions{
		PropagationPolicy: &propagationPolicy,
	}
)

// ///////////////////////////////////////////////////////////////////////////////////////////////////////////////////////////
// Utility functions

func GetTestKubernetesClientset(objects ...runtime.Object) *k8sfake.Clientset {
	return k8sfake.NewSimpleClientset(objects...)
}

func GetTestSnapshotClientset() *fakesnapshots.Clientset {
	return fakesnapshots.NewSimpleClientset()
}

func GetTestCrdClientset() *Clientset {
	return NewFakeClientset()
}

// crdAsyncPollInterval is the tick for assert.Eventually in waitUntilCRD (overridden in TestMain).
// Keep this coarse enough that tight polling does not starve controller workers.
var crdAsyncPollInterval = 50 * time.Millisecond

// crdAsyncWaitTimeout is the assert.Eventually timeout for async CRD controller work.
const crdAsyncWaitTimeout = 15 * time.Second

func waitUntilCRD(t *testing.T, condition func() bool, msg string) {
	t.Helper()
	waitUntilCRDWithTiming(t, condition, crdAsyncWaitTimeout, crdAsyncPollInterval, msg)
}

func waitUntilCRDWithTiming(
	t *testing.T, condition func() bool, timeout time.Duration, pollInterval time.Duration, msg string,
) {
	t.Helper()
	assert.Eventually(t, condition, timeout, pollInterval, msg)
}

func waitForControllerSync(t *testing.T, c *TridentCrdController) {
	t.Helper()
	waitUntilCRDWithTiming(
		t,
		func() bool {
			return c.backendsSynced() &&
				c.backendConfigsSynced() &&
				c.nodesSynced() &&
				c.storageClassesSynced() &&
				c.transactionsSynced() &&
				c.versionsSynced() &&
				c.volumesSynced() &&
				c.volumePublicationsSynced() &&
				c.mirrorSynced() &&
				c.snapshotsSynced() &&
				c.snapshotInfoSynced() &&
				c.secretsSynced() &&
				c.autogrowPoliciesSynced() &&
				c.autogrowRequestInternalSynced() &&
				c.actionSnapshotRestoreSynced()
		},
		30*time.Second,
		crdAsyncPollInterval,
		"controller informers did not sync",
	)
}

func waitForTridentSnapshotDeleted(t *testing.T, crdClient *Clientset, namespace, name string) {
	t.Helper()
	waitUntilCRD(t, func() bool {
		_, getErr := crdClient.TridentV1().TridentSnapshots(namespace).Get(ctx(), name, getOpts)
		return k8serrors.IsNotFound(getErr)
	}, "expected snapshot to be deleted")
}

func waitForTridentVolumeDeleted(t *testing.T, crdClient *Clientset, namespace, name string) {
	t.Helper()
	waitUntilCRD(t, func() bool {
		_, getErr := crdClient.TridentV1().TridentVolumes(namespace).Get(ctx(), name, getOpts)
		return k8serrors.IsNotFound(getErr)
	}, "expected volume to be deleted")
}

func waitForTAMUComplete(t *testing.T, crdClient *Clientset, namespace, name string) *tridentv1.TridentActionMirrorUpdate {
	t.Helper()

	var tamu *tridentv1.TridentActionMirrorUpdate
	waitUntilCRD(t, func() bool {
		var getErr error
		tamu, getErr = crdClient.TridentV1().TridentActionMirrorUpdates(namespace).Get(ctx(), name, getOpts)
		if getErr != nil {
			return false
		}
		return tamu.IsComplete()
	}, "TAMU operation should complete")
	return tamu
}

func waitForTAMUDeleted(t *testing.T, crdClient *Clientset, namespace, name string) {
	t.Helper()
	waitUntilCRD(t, func() bool {
		_, getErr := crdClient.TridentV1().TridentActionMirrorUpdates(namespace).Get(ctx(), name, getOpts)
		return k8serrors.IsNotFound(getErr)
	}, "TAMU should be deleted")
}

func waitForTASRComplete(t *testing.T, crdClient *Clientset, namespace, name string) *tridentv1.TridentActionSnapshotRestore {
	t.Helper()
	return waitForTASRCompleteWithTiming(t, crdClient, namespace, name, crdAsyncWaitTimeout, crdAsyncPollInterval)
}

func waitForTASRCompleteWithTiming(
	t *testing.T, crdClient *Clientset, namespace, name string, timeout time.Duration, pollInterval time.Duration,
) *tridentv1.TridentActionSnapshotRestore {
	t.Helper()
	var tasr *tridentv1.TridentActionSnapshotRestore
	waitUntilCRDWithTiming(t, func() bool {
		var getErr error
		tasr, getErr = crdClient.TridentV1().TridentActionSnapshotRestores(namespace).Get(ctx(), name, getOpts)
		if getErr != nil {
			return false
		}
		return tasr.IsComplete()
	}, timeout, pollInterval, "TASR operation should complete")
	return tasr
}

func waitForTASRDeleted(t *testing.T, crdClient *Clientset, namespace, name string) {
	t.Helper()
	waitUntilCRD(t, func() bool {
		_, getErr := crdClient.TridentV1().TridentActionSnapshotRestores(namespace).Get(ctx(), name, getOpts)
		return k8serrors.IsNotFound(getErr)
	}, "TASR should be deleted")
}

func waitForTridentTransactionDeleted(t *testing.T, crdClient *Clientset, namespace, name string) {
	t.Helper()
	waitUntilCRD(t, func() bool {
		_, getErr := crdClient.TridentV1().TridentTransactions(namespace).Get(ctx(), name, getOpts)
		return k8serrors.IsNotFound(getErr)
	}, "expected transaction to be deleted")
}

func newFakeStorageDriverConfigJSON(name string) (string, error) {
	volumes := make([]fakeStorage.Volume, 0)
	return fake.NewFakeStorageDriverConfigJSON(name, config.File, testutils2.GenerateFakePools(2), volumes)
}

func TestCRHandlersTableDriven(t *testing.T) {
	// Since the CR handler tests follow identical patterns but with different concrete types,
	// and the interface doesn't expose Generation directly, we'll test each scenario separately
	// for all CRD types to maintain the same coverage

	type crdTestCase struct {
		name               string
		objectType         ObjectType
		addFunc            func(controller *TridentCrdController) KeyItem
		updateNoChangeFunc func(controller *TridentCrdController)
		updateNewGenFunc   func(controller *TridentCrdController) KeyItem
		updateDeletedFunc  func(controller *TridentCrdController)
		deleteFunc         func(controller *TridentCrdController) KeyItem
	}

	// Define test cases for each CRD type
	testCases := []crdTestCase{
		{
			name:       "TridentSnapshotInfo",
			objectType: ObjectTypeTridentSnapshotInfo,
			addFunc: func(controller *TridentCrdController) KeyItem {
				tsi := &tridentv1.TridentSnapshotInfo{}
				controller.addCRHandler(tsi)
				workItem, _ := controller.workqueue.Get()
				return workItem.(KeyItem)
			},
			updateNoChangeFunc: func(controller *TridentCrdController) {
				tsi := &tridentv1.TridentSnapshotInfo{}
				tsi.Generation = 1
				tsiNew := &tridentv1.TridentSnapshotInfo{}
				tsiNew.Generation = 1
				controller.updateCRHandler(tsi, tsiNew)
			},
			updateNewGenFunc: func(controller *TridentCrdController) KeyItem {
				tsi := &tridentv1.TridentSnapshotInfo{}
				tsi.Generation = 1
				tsiNew := &tridentv1.TridentSnapshotInfo{}
				tsiNew.Generation = 2
				controller.updateCRHandler(tsi, tsiNew)
				workItem, _ := controller.workqueue.Get()
				return workItem.(KeyItem)
			},
			updateDeletedFunc: func(controller *TridentCrdController) {
				now := time.Now()
				v1Now := metav1.NewTime(now)
				// Test no generation change with deletion
				tsi := &tridentv1.TridentSnapshotInfo{}
				tsi.Generation = 1
				tsiNew := &tridentv1.TridentSnapshotInfo{}
				tsiNew.Generation = 1
				tsiNew.DeletionTimestamp = &v1Now
				controller.updateCRHandler(tsi, tsiNew)
				controller.workqueue.Get() // Clear queue
				// Test generation change with deletion
				tsi.Generation = 0
				tsiNew = &tridentv1.TridentSnapshotInfo{}
				tsiNew.Generation = 1
				tsiNew.DeletionTimestamp = &v1Now
				controller.updateCRHandler(tsi, tsiNew)
				controller.workqueue.Get() // Clear queue
			},
			deleteFunc: func(controller *TridentCrdController) KeyItem {
				tsi := &tridentv1.TridentSnapshotInfo{}
				controller.deleteCRHandler(tsi)
				workItem, _ := controller.workqueue.Get()
				return workItem.(KeyItem)
			},
		},
		{
			name:       "TridentMirrorRelationship",
			objectType: ObjectTypeTridentMirrorRelationship,
			addFunc: func(controller *TridentCrdController) KeyItem {
				tmr := &tridentv1.TridentMirrorRelationship{}
				controller.addCRHandler(tmr)
				workItem, _ := controller.workqueue.Get()
				return workItem.(KeyItem)
			},
			updateNoChangeFunc: func(controller *TridentCrdController) {
				tmr := &tridentv1.TridentMirrorRelationship{}
				tmr.Generation = 1
				tmrNew := &tridentv1.TridentMirrorRelationship{}
				tmrNew.Generation = 1
				controller.updateCRHandler(tmr, tmrNew)
			},
			updateNewGenFunc: func(controller *TridentCrdController) KeyItem {
				tmr := &tridentv1.TridentMirrorRelationship{}
				tmr.Generation = 1
				tmrNew := &tridentv1.TridentMirrorRelationship{}
				tmrNew.Generation = 2
				controller.updateCRHandler(tmr, tmrNew)
				workItem, _ := controller.workqueue.Get()
				return workItem.(KeyItem)
			},
			updateDeletedFunc: func(controller *TridentCrdController) {
				now := time.Now()
				tmr := &tridentv1.TridentMirrorRelationship{}
				tmr.Generation = 1
				tmrNew := &tridentv1.TridentMirrorRelationship{}
				tmrNew.Generation = 1
				tmrNew.DeletionTimestamp = new(metav1.NewTime(now))
				controller.updateCRHandler(tmr, tmrNew)
				controller.workqueue.Get()
			},
			deleteFunc: func(controller *TridentCrdController) KeyItem {
				tmr := &tridentv1.TridentMirrorRelationship{}
				controller.deleteCRHandler(tmr)
				workItem, _ := controller.workqueue.Get()
				return workItem.(KeyItem)
			},
		},
		{
			name:       "TridentNodeRemediation",
			objectType: ObjectTypeTridentNodeRemediation,
			addFunc: func(controller *TridentCrdController) KeyItem {
				tnr := &tridentv1.TridentNodeRemediation{}
				controller.addCRHandler(tnr)
				workItem, _ := controller.workqueue.Get()
				return workItem.(KeyItem)
			},
			updateNoChangeFunc: func(controller *TridentCrdController) {
				tnr := &tridentv1.TridentNodeRemediation{}
				tnr.Generation = 1
				tnrNew := &tridentv1.TridentNodeRemediation{}
				tnrNew.Generation = 1
				controller.updateCRHandler(tnr, tnrNew)
			},
			updateNewGenFunc: func(controller *TridentCrdController) KeyItem {
				tnr := &tridentv1.TridentNodeRemediation{}
				tnr.Generation = 1
				tnrNew := &tridentv1.TridentNodeRemediation{}
				tnrNew.Generation = 2
				controller.updateCRHandler(tnr, tnrNew)
				workItem, _ := controller.workqueue.Get()
				return workItem.(KeyItem)
			},
			updateDeletedFunc: func(controller *TridentCrdController) {
				now := time.Now()
				tnr := &tridentv1.TridentNodeRemediation{}
				tnr.Generation = 1
				tnrNew := &tridentv1.TridentNodeRemediation{}
				tnrNew.Generation = 1
				tnrNew.DeletionTimestamp = new(metav1.NewTime(now))
				controller.updateCRHandler(tnr, tnrNew)
				controller.workqueue.Get()
			},
			deleteFunc: func(controller *TridentCrdController) KeyItem {
				tnr := &tridentv1.TridentNodeRemediation{}
				controller.deleteCRHandler(tnr)
				workItem, _ := controller.workqueue.Get()
				return workItem.(KeyItem)
			},
		},
		{
			name:       "TridentAutogrowPolicy",
			objectType: ObjectTypeTridentAutogrowPolicy,
			addFunc: func(controller *TridentCrdController) KeyItem {
				agp := &tridentv1.TridentAutogrowPolicy{
					ObjectMeta: metav1.ObjectMeta{
						Name: "test-policy",
					},
				}
				controller.addCRHandler(agp)
				workItem, _ := controller.workqueue.Get()
				return workItem.(KeyItem)
			},
			updateNoChangeFunc: func(controller *TridentCrdController) {
				agp := &tridentv1.TridentAutogrowPolicy{
					ObjectMeta: metav1.ObjectMeta{
						Name:       "test-policy",
						Generation: 1,
					},
				}
				agpNew := &tridentv1.TridentAutogrowPolicy{
					ObjectMeta: metav1.ObjectMeta{
						Name:       "test-policy",
						Generation: 1,
					},
				}
				controller.updateCRHandler(agp, agpNew)
			},
			updateNewGenFunc: func(controller *TridentCrdController) KeyItem {
				agp := &tridentv1.TridentAutogrowPolicy{
					ObjectMeta: metav1.ObjectMeta{
						Name:       "test-policy",
						Generation: 1,
					},
				}
				agpNew := &tridentv1.TridentAutogrowPolicy{
					ObjectMeta: metav1.ObjectMeta{
						Name:       "test-policy",
						Generation: 2,
					},
				}
				controller.updateCRHandler(agp, agpNew)
				workItem, _ := controller.workqueue.Get()
				return workItem.(KeyItem)
			},
			updateDeletedFunc: func(controller *TridentCrdController) {
				now := time.Now()
				agp := &tridentv1.TridentAutogrowPolicy{
					ObjectMeta: metav1.ObjectMeta{
						Name:       "test-policy",
						Generation: 1,
					},
				}
				agpNew := &tridentv1.TridentAutogrowPolicy{
					ObjectMeta: metav1.ObjectMeta{
						Name:              "test-policy",
						Generation:        1,
						DeletionTimestamp: new(metav1.NewTime(now)),
					},
				}
				controller.updateCRHandler(agp, agpNew)
				controller.workqueue.Get()
			},
			deleteFunc: func(controller *TridentCrdController) KeyItem {
				agp := &tridentv1.TridentAutogrowPolicy{
					ObjectMeta: metav1.ObjectMeta{
						Name: "test-policy",
					},
				}
				controller.deleteCRHandler(agp)
				workItem, _ := controller.workqueue.Get()
				return workItem.(KeyItem)
			},
		},
		// Add more types as needed for comprehensive coverage...
	}

	// Test all handler scenarios for each CRD type
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			// Setup controller once per CRD type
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

			t.Run("AddCRHandler", func(t *testing.T) {
				keyItem := tc.addFunc(crdController)
				assert.Equal(t, EventAdd, keyItem.event)
				assert.Equal(t, tc.objectType, keyItem.objectType)
			})

			t.Run("UpdateCRHandler_NoChange", func(t *testing.T) {
				tc.updateNoChangeFunc(crdController)
				assert.Equal(t, 0, crdController.workqueue.Len())
			})

			t.Run("UpdateCRHandler_NewGeneration", func(t *testing.T) {
				keyItem := tc.updateNewGenFunc(crdController)
				assert.Equal(t, EventUpdate, keyItem.event)
				assert.Equal(t, tc.objectType, keyItem.objectType)
			})

			t.Run("UpdateCRHandler_CRDeleted", func(t *testing.T) {
				tc.updateDeletedFunc(crdController)
				// Validate that items were added and processed
			})

			t.Run("DeleteCRHandler", func(t *testing.T) {
				keyItem := tc.deleteFunc(crdController)
				assert.Equal(t, EventDelete, keyItem.event)
				assert.Equal(t, tc.objectType, keyItem.objectType)
			})
		})
	}
}

func TestUpdateCRHandler_NewGeneration(t *testing.T) {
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

	// NOTE(ameade): By testing every CRD, we ensure they all meet the TridentCRD interface
	// Test TridentSnapshotInfo
	tsi := &tridentv1.TridentSnapshotInfo{}
	tsi.Generation = 1
	tsiNew := &tridentv1.TridentSnapshotInfo{}
	tsiNew.Generation = 2
	crdController.updateCRHandler(tsi, tsiNew)
	assert.Equal(t, 1, crdController.workqueue.Len())
	workItem, _ := crdController.workqueue.Get()
	keyItem := workItem.(KeyItem)
	assert.Equal(t, EventUpdate, keyItem.event)
	assert.Equal(t, ObjectTypeTridentSnapshotInfo, keyItem.objectType)

	// Test TridentMirrorRelationship
	tmr := &tridentv1.TridentMirrorRelationship{}
	tmr.Generation = 1
	tmrNew := &tridentv1.TridentMirrorRelationship{}
	tmrNew.Generation = 2
	crdController.updateCRHandler(tmr, tmrNew)
	assert.Equal(t, 1, crdController.workqueue.Len())
	workItem, _ = crdController.workqueue.Get()
	keyItem = workItem.(KeyItem)
	assert.Equal(t, EventUpdate, keyItem.event)
	assert.Equal(t, ObjectTypeTridentMirrorRelationship, keyItem.objectType)

	// Test TridentVolumeReference
	tvr := &tridentv1.TridentVolumeReference{}
	tvr.Generation = 1
	tvrNew := &tridentv1.TridentVolumeReference{}
	tvrNew.Generation = 2
	crdController.updateCRHandler(tvr, tvrNew)
	assert.Equal(t, 1, crdController.workqueue.Len())
	workItem, _ = crdController.workqueue.Get()
	keyItem = workItem.(KeyItem)
	assert.Equal(t, EventUpdate, keyItem.event)
	assert.Equal(t, ObjectType("TridentVolumeReference"), keyItem.objectType)

	// Test TridentVolumeReference
	tvp := &tridentv1.TridentVolumePublication{}
	tvp.Generation = 1
	tvpNew := &tridentv1.TridentVolumePublication{}
	tvpNew.Generation = 2
	crdController.updateCRHandler(tvp, tvpNew)
	assert.Equal(t, 1, crdController.workqueue.Len())
	workItem, _ = crdController.workqueue.Get()
	keyItem = workItem.(KeyItem)
	assert.Equal(t, EventUpdate, keyItem.event)
	assert.Equal(t, ObjectType("TridentVolumePublication"), keyItem.objectType)

	// Test TridentVolume
	tv := &tridentv1.TridentVolume{}
	tv.Generation = 1
	tvNew := &tridentv1.TridentVolume{}
	tvNew.Generation = 2
	crdController.updateCRHandler(tv, tvNew)
	assert.Equal(t, 1, crdController.workqueue.Len())
	workItem, _ = crdController.workqueue.Get()
	keyItem = workItem.(KeyItem)
	assert.Equal(t, EventUpdate, keyItem.event)
	assert.Equal(t, ObjectType("TridentVolume"), keyItem.objectType)

	// Test TridentVersion
	tvers := &tridentv1.TridentVersion{}
	tvers.Generation = 1
	tversNew := &tridentv1.TridentVersion{}
	tversNew.Generation = 2
	crdController.updateCRHandler(tvers, tversNew)
	assert.Equal(t, 1, crdController.workqueue.Len())
	workItem, _ = crdController.workqueue.Get()
	keyItem = workItem.(KeyItem)
	assert.Equal(t, EventUpdate, keyItem.event)
	assert.Equal(t, ObjectType("TridentVersion"), keyItem.objectType)

	// Test TridentTransaction
	tt := &tridentv1.TridentTransaction{}
	tt.Generation = 1
	ttNew := &tridentv1.TridentTransaction{}
	ttNew.Generation = 2
	crdController.updateCRHandler(tt, ttNew)
	assert.Equal(t, 1, crdController.workqueue.Len())
	workItem, _ = crdController.workqueue.Get()
	keyItem = workItem.(KeyItem)
	assert.Equal(t, EventUpdate, keyItem.event)
	assert.Equal(t, ObjectType("TridentTransaction"), keyItem.objectType)

	// Test TridentStorageClass
	tsc := &tridentv1.TridentStorageClass{}
	tsc.Generation = 1
	tscNew := &tridentv1.TridentStorageClass{}
	tscNew.Generation = 2
	crdController.updateCRHandler(tsc, tscNew)
	assert.Equal(t, 1, crdController.workqueue.Len())
	workItem, _ = crdController.workqueue.Get()
	keyItem = workItem.(KeyItem)
	assert.Equal(t, EventUpdate, keyItem.event)
	assert.Equal(t, ObjectType("TridentStorageClass"), keyItem.objectType)

	// Test TridentSnapshot
	ts := &tridentv1.TridentSnapshot{}
	ts.Generation = 1
	tsNew := &tridentv1.TridentSnapshot{}
	tsNew.Generation = 2
	crdController.updateCRHandler(ts, tsNew)
	assert.Equal(t, 1, crdController.workqueue.Len())
	workItem, _ = crdController.workqueue.Get()
	keyItem = workItem.(KeyItem)
	assert.Equal(t, EventUpdate, keyItem.event)
	assert.Equal(t, ObjectType("TridentSnapshot"), keyItem.objectType)

	// Test TridentBackendConfig
	tbc := &tridentv1.TridentBackendConfig{}
	tbc.Generation = 1
	tbcNew := &tridentv1.TridentBackendConfig{}
	tbcNew.Generation = 2
	crdController.updateCRHandler(tbc, tbcNew)
	assert.Equal(t, 1, crdController.workqueue.Len())
	workItem, _ = crdController.workqueue.Get()
	keyItem = workItem.(KeyItem)
	assert.Equal(t, EventUpdate, keyItem.event)
	assert.Equal(t, ObjectType("TridentBackendConfig"), keyItem.objectType)

	// Test TridentBackend
	tb := &tridentv1.TridentBackend{}
	tb.Generation = 1
	tbNew := &tridentv1.TridentBackend{}
	tbNew.Generation = 2
	crdController.updateCRHandler(tb, tbNew)
	assert.Equal(t, 1, crdController.workqueue.Len())
	workItem, _ = crdController.workqueue.Get()
	keyItem = workItem.(KeyItem)
	assert.Equal(t, EventUpdate, keyItem.event)
	assert.Equal(t, ObjectType("TridentBackend"), keyItem.objectType)

	// Test TridentNode
	tn := &tridentv1.TridentNode{}
	tn.Generation = 1
	tnNew := &tridentv1.TridentNode{}
	tnNew.Generation = 2
	crdController.updateCRHandler(tn, tnNew)
	assert.Equal(t, 1, crdController.workqueue.Len())
	workItem, _ = crdController.workqueue.Get()
	keyItem = workItem.(KeyItem)
	assert.Equal(t, EventUpdate, keyItem.event)
	assert.Equal(t, ObjectType("TridentNode"), keyItem.objectType)

	// Test TridentNodeRemediation
	tnr := &tridentv1.TridentNodeRemediation{}
	tnr.Generation = 1
	tnrNew := &tridentv1.TridentNodeRemediation{}
	tnrNew.Generation = 2
	crdController.updateCRHandler(tnr, tnrNew)
	assert.Equal(t, 1, crdController.workqueue.Len())
	workItem, _ = crdController.workqueue.Get()
	keyItem = workItem.(KeyItem)
	assert.Equal(t, EventUpdate, keyItem.event)
	assert.Equal(t, ObjectType("TridentNodeRemediation"), keyItem.objectType)

	// Test TridentAutogrowPolicy
	agp := &tridentv1.TridentAutogrowPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "test-policy",
			Generation: 1,
		},
	}
	agpNew := &tridentv1.TridentAutogrowPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "test-policy",
			Generation: 2,
		},
	}
	crdController.updateCRHandler(agp, agpNew)
	assert.Equal(t, 1, crdController.workqueue.Len())
	workItem, _ = crdController.workqueue.Get()
	keyItem = workItem.(KeyItem)
	assert.Equal(t, EventUpdate, keyItem.event)
	assert.Equal(t, ObjectTypeTridentAutogrowPolicy, keyItem.objectType)
}

func TestDeleteCRHandler(t *testing.T) {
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

	// Test TridentSnapshotInfo
	tsi := &tridentv1.TridentSnapshotInfo{}
	crdController.deleteCRHandler(tsi)
	workItem, _ := crdController.workqueue.Get()
	keyItem := workItem.(KeyItem)
	assert.Equal(t, EventDelete, keyItem.event)
	assert.Equal(t, ObjectTypeTridentSnapshotInfo, keyItem.objectType)

	// Test TridentMirrorRelationship
	tmr := &tridentv1.TridentMirrorRelationship{}
	crdController.deleteCRHandler(tmr)
	workItem, _ = crdController.workqueue.Get()
	keyItem = workItem.(KeyItem)
	assert.Equal(t, EventDelete, keyItem.event)
	assert.Equal(t, ObjectTypeTridentMirrorRelationship, keyItem.objectType)

	// Test TridentActionMirrorUpdate
	tamu := &tridentv1.TridentActionMirrorUpdate{}
	crdController.deleteCRHandler(tamu)
	workItem, _ = crdController.workqueue.Get()
	keyItem = workItem.(KeyItem)
	assert.Equal(t, EventDelete, keyItem.event)
	assert.Equal(t, ObjectTypeTridentActionMirrorUpdate, keyItem.objectType)

	// Test TridentNodeRemediation
	tnr := &tridentv1.TridentNodeRemediation{}
	crdController.deleteCRHandler(tnr)
	workItem, _ = crdController.workqueue.Get()
	keyItem = workItem.(KeyItem)
	assert.Equal(t, EventDelete, keyItem.event)
	assert.Equal(t, ObjectTypeTridentNodeRemediation, keyItem.objectType)

	// Test TridentVolumeReference
	tvr := &tridentv1.TridentVolumeReference{}
	crdController.deleteCRHandler(tvr)
	workItem, _ = crdController.workqueue.Get()
	keyItem = workItem.(KeyItem)
	assert.Equal(t, EventDelete, keyItem.event)
	assert.Equal(t, ObjectType("TridentVolumeReference"), keyItem.objectType)

	// Test TridentVolumeReference
	tvp := &tridentv1.TridentVolumePublication{}
	crdController.deleteCRHandler(tvp)
	workItem, _ = crdController.workqueue.Get()
	keyItem = workItem.(KeyItem)
	assert.Equal(t, EventDelete, keyItem.event)
	assert.Equal(t, ObjectType("TridentVolumePublication"), keyItem.objectType)

	// Test TridentVolume
	tv := &tridentv1.TridentVolume{}
	crdController.deleteCRHandler(tv)
	workItem, _ = crdController.workqueue.Get()
	keyItem = workItem.(KeyItem)
	assert.Equal(t, EventDelete, keyItem.event)
	assert.Equal(t, ObjectType("TridentVolume"), keyItem.objectType)

	// Test TridentVersion
	tvers := &tridentv1.TridentVersion{}
	crdController.deleteCRHandler(tvers)
	workItem, _ = crdController.workqueue.Get()
	keyItem = workItem.(KeyItem)
	assert.Equal(t, EventDelete, keyItem.event)
	assert.Equal(t, ObjectType("TridentVersion"), keyItem.objectType)

	// Test TridentTransaction
	tt := &tridentv1.TridentTransaction{}
	crdController.deleteCRHandler(tt)
	workItem, _ = crdController.workqueue.Get()
	keyItem = workItem.(KeyItem)
	assert.Equal(t, EventDelete, keyItem.event)
	assert.Equal(t, ObjectType("TridentTransaction"), keyItem.objectType)

	// Test TridentStorageClass
	tsc := &tridentv1.TridentStorageClass{}
	crdController.deleteCRHandler(tsc)
	workItem, _ = crdController.workqueue.Get()
	keyItem = workItem.(KeyItem)
	assert.Equal(t, EventDelete, keyItem.event)
	assert.Equal(t, ObjectType("TridentStorageClass"), keyItem.objectType)

	// Test TridentSnapshot
	ts := &tridentv1.TridentSnapshot{}
	crdController.deleteCRHandler(ts)
	workItem, _ = crdController.workqueue.Get()
	keyItem = workItem.(KeyItem)
	assert.Equal(t, EventDelete, keyItem.event)
	assert.Equal(t, ObjectType("TridentSnapshot"), keyItem.objectType)

	// Test TridentBackendConfig
	tbc := &tridentv1.TridentBackendConfig{}
	crdController.deleteCRHandler(tbc)
	workItem, _ = crdController.workqueue.Get()
	keyItem = workItem.(KeyItem)
	assert.Equal(t, EventDelete, keyItem.event)
	assert.Equal(t, ObjectType("TridentBackendConfig"), keyItem.objectType)

	// Test TridentBackend
	tb := &tridentv1.TridentBackend{}
	crdController.deleteCRHandler(tb)
	workItem, _ = crdController.workqueue.Get()
	keyItem = workItem.(KeyItem)
	assert.Equal(t, EventDelete, keyItem.event)
	assert.Equal(t, ObjectType("TridentBackend"), keyItem.objectType)

	// Test TridentAutogrowPolicy
	agp := &tridentv1.TridentAutogrowPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-policy",
		},
	}
	crdController.deleteCRHandler(agp)
	workItem, _ = crdController.workqueue.Get()
	keyItem = workItem.(KeyItem)
	assert.Equal(t, EventDelete, keyItem.event)
	assert.Equal(t, ObjectTypeTridentAutogrowPolicy, keyItem.objectType)
}

// TestGetPVCGetter exercises getPVCGetter: GetFrontend(KubernetesHelper) success, error, and wrong type.
func TestGetPVCGetter(t *testing.T) {
	ctx := context.Background()

	t.Run("returns_K8s_helper_when_GetFrontend_returns_it", func(t *testing.T) {
		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()
		orchestrator := mockcore.NewMockOrchestrator(mockCtrl)
		mockK8s := mockk8s.NewMockK8SControllerHelperPlugin(mockCtrl)
		orchestrator.EXPECT().GetFrontend(gomock.Any(), controllerhelpers.KubernetesHelper).Return(mockK8s, nil)
		got := getPVCGetter(ctx, orchestrator)
		assert.Same(t, mockK8s, got)
	})

	t.Run("returns_nil_when_GetFrontend_returns_error", func(t *testing.T) {
		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()
		orchestrator := mockcore.NewMockOrchestrator(mockCtrl)
		orchestrator.EXPECT().GetFrontend(gomock.Any(), controllerhelpers.KubernetesHelper).Return(nil, fmt.Errorf("not found"))
		got := getPVCGetter(ctx, orchestrator)
		assert.Nil(t, got)
	})

	t.Run("returns_nil_when_GetFrontend_returns_nil_frontend", func(t *testing.T) {
		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()
		orchestrator := mockcore.NewMockOrchestrator(mockCtrl)
		// Frontend is nil (e.g. not yet registered); type assertion in getPVCGetter yields nil.
		orchestrator.EXPECT().GetFrontend(gomock.Any(), controllerhelpers.KubernetesHelper).Return(nil, nil)
		got := getPVCGetter(ctx, orchestrator)
		assert.Nil(t, got)
	})
}

func TestCrdControllerBackendOperations(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	orchestrator := mockcore.NewMockOrchestrator(mockCtrl)

	tridentNamespace := "trident"
	kubeClient := GetTestKubernetesClientset()
	snapClient := GetTestSnapshotClientset()
	crdClient := GetTestCrdClientset()
	indexers := mockindexers.NewMockIndexers(mockCtrl)
	indexers.EXPECT().Deactivate()
	crdController, err := newTridentCrdControllerImpl(orchestrator, tridentNamespace, kubeClient, snapClient, crdClient, indexers, nil)
	if err != nil {
		t.Fatalf("cannot create Trident CRD controller frontend, error: %v", err.Error())
	}

	// make sure these aren't nil
	assert.NotNil(t, kubeClient, "kubeClient is nil")
	assert.NotNil(t, crdClient, "crdClient is nil")
	assert.NotNil(t, crdController, "crdController is nil")
	assert.NotNil(t, crdController.crdInformerFactory, "crdController.crdInformerFactory is nil")

	expectedVersion := config.DefaultOrchestratorVersion
	if crdController.Version() != expectedVersion {
		t.Fatalf("%v differs:  '%v' != '%v'", "Version()", expectedVersion, crdController.Version())
	}

	// Activate the CRD controller and start monitoring
	if err = crdController.Activate(); err != nil {
		t.Fatalf("error while activating: %v", err.Error())
	}
	waitForControllerSync(t, crdController)

	// ///////////////////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// Setup work required for the crdController's logic to work
	// * create a fake backend
	// ** add it to the mock orchestrator
	// ** initialize it
	// * create a CRD version from the fake backend
	fakeConfig := fake.StorageDriver{
		Config: drivers.FakeStorageDriverConfig{
			CommonStorageDriverConfig: &drivers.CommonStorageDriverConfig{
				Version:           1,
				StorageDriverName: "fake",
			},
			Protocol: config.File,
		},
	}
	driver := fake.StorageDriver{
		Config: fakeConfig.Config,
	}
	fakeBackend := storage.NewTestStorageBackend()
	fakeBackend.SetDriver(&driver)
	fakeBackend.SetName("fake1")
	fakeBackend.SetBackendUUID(uuid.New().String())

	configJSON, jsonErr := newFakeStorageDriverConfigJSON(fakeBackend.Name())
	if jsonErr != nil {
		t.Fatalf("cannot generate JSON %v", jsonErr.Error())
	}
	commonConfig := fakeConfig.Config.CommonStorageDriverConfig

	if initializeErr := fakeBackend.Driver().Initialize(
		ctx(), "testing", configJSON, commonConfig, nil, uuid.New().String(),
	); initializeErr != nil {
		t.Fatalf("problem initializing storage driver '%s': %v", commonConfig.StorageDriverName, initializeErr)
	}
	fakeBackend.SetOnline(true)
	fakeBackend.SetState(storage.Online)

	// create a k8s CRD Object for use by the client-go bindings and crd persistence layer
	backendCRD, err := tridentv1.NewTridentBackend(ctx(), fakeBackend.ConstructPersistent(ctx()))
	if err != nil {
		t.Fatal("Unable to construct TridentBackend CRD: ", err)
	}
	if backendCRD.BackendName != fakeBackend.Name() {
		t.Fatalf("error creating backend backendCRD.BackendName '%v' != fakeBackend.Name '%v'",
			backendCRD.BackendName, fakeBackend.Name())
	}

	// create a new CRD object through the client-go api
	_, err = crdClient.TridentV1().TridentBackends(tridentNamespace).Create(ctx(), backendCRD, createOpts)
	if err != nil {
		t.Fatalf("error creating backend: %v", err.Error())
	}

	backendList, listErr := crdClient.TridentV1().TridentBackends(tridentNamespace).List(ctx(), listOpts)
	if listErr != nil {
		t.Fatalf("error listing CRD backends: %v", listErr)
	}
	var crdName string
	for _, backend := range backendList.Items {
		Log().WithFields(LogFields{
			"backend.Name":        backend.Name,
			"backend.BackendName": backend.BackendName,
			"backend.BackendUUID": backend.BackendUUID,
		}).Debug("Checking.")
		if backend.BackendName == fakeBackend.Name() {
			Log().WithFields(LogFields{
				"backend.Name":        backend.Name,
				"backend.BackendName": backend.BackendName,
				"backend.BackendUUID": backend.BackendUUID,
			}).Debug("Found.")
			crdName = backend.Name
		}
	}
	if crdName == "" {
		t.Fatalf("error finding CRD with backend.BackendName == '%v' via list", fakeBackend.Name())
	}

	crdByName, getErr := crdClient.TridentV1().TridentBackends(tridentNamespace).Get(ctx(), crdName, getOpts)
	if getErr != nil {
		t.Fatalf("error getting CRD backend '%v' error: %v", crdName, err)
	}
	if crdByName == nil {
		t.Fatalf("error getting CRD backend '%v'", crdName)
	}

	// validate we can detect and remove finalizers
	if !crdByName.HasTridentFinalizers() {
		t.Fatalf("expected CRD to have finalizers")
	}
	err = crdController.removeBackendFinalizers(ctx(), crdByName)
	if err != nil {
		t.Fatalf("error removing backend finalizers: %v", err)
	}
	// to validate the finalizer removal, we must retrieve it again, after the update
	crdByName, getErr = crdClient.TridentV1().TridentBackends(tridentNamespace).Get(ctx(), crdName, getOpts)
	if getErr != nil {
		t.Fatalf("error getting CRD backend '%v' error: %v", crdName, err)
	}
	if crdByName.HasTridentFinalizers() {
		t.Fatalf("did NOT expect CRD to have finalizers, should've been force removed")
	}

	// delete backend, make sure it gets removed
	deleteErr := crdClient.TridentV1().TridentBackends(tridentNamespace).Delete(ctx(), crdName, deleteOptions)
	if deleteErr != nil {
		t.Fatalf("error deleting CRD backend '%v': %v", crdName, deleteErr)
	}

	// validate it's gone
	crdByName, getErr = crdClient.TridentV1().TridentBackends(tridentNamespace).Get(ctx(), crdName, getOpts)
	Log().WithFields(LogFields{
		"crdByName": crdByName,
		"getErr":    getErr,
	}).Debug("Checking if backend CRD was deleted.")
	if getErr == nil {
		t.Fatalf("expected the CRD backend '%v' to be deleted", crdName)
	} else if !persistentstore.IsStatusNotFoundError(getErr) {
		t.Fatalf("unexpected error getting CRD backend '%v' error: %v", crdName, getErr)
	}

	// Clean up
	if err = crdController.Deactivate(); err != nil {
		t.Fatalf("error while deactivating: %v", err.Error())
	}
}

func TestCrdControllerFinalizerRemoval(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	orchestrator := mockcore.NewMockOrchestrator(mockCtrl)

	tridentNamespace := "trident"
	kubeClient := GetTestKubernetesClientset()
	snapClient := GetTestSnapshotClientset()
	crdClient := GetTestCrdClientset()
	indexers := mockindexers.NewMockIndexers(mockCtrl)
	indexers.EXPECT().Deactivate()
	crdController, err := newTridentCrdControllerImpl(orchestrator, tridentNamespace, kubeClient, snapClient, crdClient, indexers, nil)
	if err != nil {
		t.Fatalf("cannot create Trident CRD controller frontend, error: %v", err.Error())
	}

	// make sure these aren't nil
	assert.NotNil(t, kubeClient, "kubeClient is nil")
	assert.NotNil(t, crdClient, "crdClient is nil")
	assert.NotNil(t, crdController, "crdController is nil")
	assert.NotNil(t, crdController.crdInformerFactory, "crdController.crdInformerFactory is nil")

	expectedVersion := config.DefaultOrchestratorVersion
	if crdController.Version() != expectedVersion {
		t.Fatalf("%v differs:  '%v' != '%v'", "Version()", expectedVersion, crdController.Version())
	}

	// Activate the CRD controller and start monitoring
	if err = crdController.Activate(); err != nil {
		t.Fatalf("error while activating: %v", err.Error())
	}
	waitForControllerSync(t, crdController)

	// ///////////////////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// Setup work required for the crdController's logic to work
	// * create a fake backend
	// ** add it to the mock orchestrator
	// ** initialize it
	// * create a CRD version from the fake backend
	fakeConfig := fake.StorageDriver{
		Config: drivers.FakeStorageDriverConfig{
			CommonStorageDriverConfig: &drivers.CommonStorageDriverConfig{
				Version:           1,
				StorageDriverName: "fake",
			},
			Protocol: config.File,
		},
	}
	storageDriver := fake.StorageDriver{
		Config: fakeConfig.Config,
	}
	fakeBackend := storage.NewTestStorageBackend()
	fakeBackend.SetDriver(&storageDriver)
	fakeBackend.SetName("fake1")
	fakeBackend.SetBackendUUID(uuid.New().String())

	configJSON, jsonErr := newFakeStorageDriverConfigJSON(fakeBackend.Name())
	if jsonErr != nil {
		t.Fatalf("cannot generate JSON %v", jsonErr.Error())
	}
	commonConfig := fakeConfig.Config.CommonStorageDriverConfig
	if initializeErr := fakeBackend.Driver().Initialize(
		ctx(), "testing", configJSON, commonConfig, nil, uuid.New().String(),
	); initializeErr != nil {
		t.Fatalf("problem initializing storage driver '%s': %v", commonConfig.StorageDriverName, initializeErr)
	}
	fakeBackend.SetOnline(true)
	fakeBackend.SetState(storage.Online)

	// create a k8s CRD Object for use by the client-go bindings and crd persistence layer
	backendCRD, err := tridentv1.NewTridentBackend(ctx(), fakeBackend.ConstructPersistent(ctx()))
	if err != nil {
		t.Fatal("Unable to construct TridentBackend CRD: ", err)
	}
	if backendCRD.BackendName != fakeBackend.Name() {
		t.Fatalf("error creating backend backendCRD.BackendName '%v' != fakeBackend.Name '%v'",
			backendCRD.BackendName, fakeBackend.Name())
	}

	Logc(ctx()).Debug("Creating backend.")

	// create a new Backend CRD object through the client-go api
	backend, err := crdClient.TridentV1().TridentBackends(tridentNamespace).Create(ctx(), backendCRD, createOpts)
	if err != nil {
		t.Fatalf("error creating backend: %v", err.Error())
	}

	Logc(ctx()).Debug("Created backend.")

	// Build a storage.volume
	volConfig := storage.VolumeConfig{
		Version:      config.OrchestratorAPIVersion,
		Name:         "vol1",
		InternalName: "internal_vol1",
		Size:         "1GB",
		Protocol:     config.File,
		StorageClass: "gold",
	}
	vol := &storage.Volume{
		Config:      &volConfig,
		BackendUUID: backendCRD.BackendUUID,
		Pool:        "aggr1",
		State:       storage.VolumeStateOnline,
	}

	// Convert to Kubernetes Object using NewTridentVolume
	volumeCRD, err := tridentv1.NewTridentVolume(ctx(), vol.ConstructExternal())
	if err != nil {
		t.Fatal("Unable to construct TridentVolume CRD: ", err)
	}

	Logc(ctx()).Debug("Creating volume.")

	// create a new Volume CRD object through the client-go api
	_, err = crdClient.TridentV1().TridentVolumes(tridentNamespace).Create(ctx(), volumeCRD, createOpts)
	if err != nil {
		t.Fatalf("error creating volume: %v", err.Error())
	}

	Logc(ctx()).Debug("Created volume.")

	// Build a storage.Snapshot
	testSnapshotConfig := &storage.SnapshotConfig{
		Version:            config.OrchestratorAPIVersion,
		Name:               "snap1",
		InternalName:       "internal_snap1",
		VolumeName:         volConfig.Name,
		VolumeInternalName: volConfig.InternalName,
	}
	now := time.Now().UTC().Format(storage.SnapshotNameFormat)
	size := int64(1000000000)
	snapshot := storage.NewSnapshot(testSnapshotConfig, now, size, storage.SnapshotStateOnline)
	snapshotCRD, err := tridentv1.NewTridentSnapshot(snapshot.ConstructPersistent())
	if err != nil {
		t.Fatal("Unable to construct TridentSnapshot CRD: ", err)
	}

	Logc(ctx()).Debug("Creating snapshot.")

	// create a new Snapshot CRD object through the client-go api
	_, err = crdClient.TridentV1().TridentSnapshots(tridentNamespace).Create(ctx(), snapshotCRD, createOpts)
	if err != nil {
		t.Fatalf("error creating volume: %v", err.Error())
	}

	Logc(ctx()).Debug("Created snapshot.")

	// validate our Volume is present
	volumeList, listErr := crdClient.TridentV1().TridentVolumes(tridentNamespace).List(ctx(), listOpts)
	if listErr != nil {
		t.Fatalf("error listing CRD volumes: %v", listErr.Error())
	}
	if len(volumeList.Items) != 1 {
		t.Fatalf("error while listing volumes, unexpected volume list length: %v", len(volumeList.Items))
	}

	// validate our Snapshot is present
	snapshotList, listErr := crdClient.TridentV1().TridentSnapshots(tridentNamespace).List(ctx(), listOpts)
	if listErr != nil {
		t.Fatalf("error listing CRD snapshots: %v", listErr.Error())
	}
	if len(snapshotList.Items) != 1 {
		t.Fatalf("error while listing snapshots, unexpected snapshot list length: %v", len(snapshotList.Items))
	}

	Logc(ctx()).Debug("Deleting snapshot.")

	// Delete the snapshot
	deleteErr := crdClient.TridentV1().TridentSnapshots(tridentNamespace).Delete(ctx(), "vol1-snap1", deleteOptions)
	if deleteErr != nil {
		t.Fatalf("unable to delete snapshot CRD: %v", deleteErr)
	}

	Logc(ctx()).Debug("Deleted snapshot.")

	waitForTridentSnapshotDeleted(t, crdClient, tridentNamespace, "vol1-snap1")

	Logc(ctx()).Debug("Deleting volume.")

	deleteErr = crdClient.TridentV1().TridentVolumes(tridentNamespace).Delete(ctx(), "vol1", deleteOptions)
	if deleteErr != nil {
		t.Fatalf("unable to delete volume CRD: %v", deleteErr)
	}

	Logc(ctx()).Debug("Deleted volume.")

	waitForTridentVolumeDeleted(t, crdClient, tridentNamespace, "vol1")

	Logc(ctx()).Debug("Deleting backend.")

	deleteErr = crdClient.TridentV1().TridentBackends(tridentNamespace).Delete(ctx(), backend.Name, deleteOptions)
	if deleteErr != nil {
		t.Fatalf("unable to delete backnd CRD: %v", deleteErr)
	}

	Logc(ctx()).Debug("Deleted backend.")

	// Clean up
	if err = crdController.Deactivate(); err != nil {
		t.Fatalf("error while deactivating: %v", err.Error())
	}
}

func TestCrdControllerTransactionFinalizerRemoval(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	orchestrator := mockcore.NewMockOrchestrator(mockCtrl)

	tridentNamespace := "trident"
	kubeClient := GetTestKubernetesClientset()
	snapClient := GetTestSnapshotClientset()
	crdClient := GetTestCrdClientset()
	indexers := mockindexers.NewMockIndexers(mockCtrl)
	indexers.EXPECT().Deactivate()
	crdController, err := newTridentCrdControllerImpl(orchestrator, tridentNamespace, kubeClient, snapClient, crdClient, indexers, nil)
	if err != nil {
		t.Fatalf("cannot create Trident CRD controller frontend, error: %v", err.Error())
	}

	// make sure these aren't nil
	assert.NotNil(t, kubeClient, "kubeClient is nil")
	assert.NotNil(t, crdClient, "crdClient is nil")
	assert.NotNil(t, crdController, "crdController is nil")
	assert.NotNil(t, crdController.txnInformerFactory, "crdController.txnInformerFactory is nil")

	expectedVersion := config.DefaultOrchestratorVersion
	if crdController.Version() != expectedVersion {
		t.Fatalf("%v differs:  '%v' != '%v'", "Version()", expectedVersion, crdController.Version())
	}

	// Activate the CRD controller and start monitoring
	if err = crdController.Activate(); err != nil {
		t.Fatalf("error while activating: %v", err.Error())
	}
	waitForControllerSync(t, crdController)

	// ///////////////////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// Setup work required for the crdController's logic to work
	// * create a fake transaction
	// * create a CRD version from the fake transaction
	// * ensure CRD has Trident finalizer
	// * delete the transaction CRD
	// * ensure the CRD disappears, which can only happen if the controller removes the Trident finalizer

	// Build a volume transaction
	volConfig := storage.VolumeConfig{
		Version:      config.OrchestratorAPIVersion,
		Name:         "vol1",
		InternalName: "internal_vol1",
		Size:         "1GB",
		Protocol:     config.File,
		StorageClass: "gold",
	}
	volume := &storage.Volume{
		Config:      &volConfig,
		BackendUUID: uuid.New().String(),
		Pool:        "aggr1",
		State:       storage.VolumeStateOnline,
	}
	txn := &storage.VolumeTransaction{
		Config: volume.Config,
		Op:     storage.DeleteVolume,
	}

	// Create a k8s CRD Object for use by the client-go bindings and CRD persistence layer
	txnCRD, err := tridentv1.NewTridentTransaction(txn)
	if err != nil {
		t.Fatal("Unable to construct TridentTransaction CRD: ", err)
	}

	Logc(ctx()).Debug("Creating transaction.")

	// Create the CRD
	_, err = crdClient.TridentV1().TridentTransactions(tridentNamespace).Create(ctx(), txnCRD, createOpts)
	if err != nil {
		t.Fatal("Unable to create TridentTransaction CRD: ", err)
	}

	Logc(ctx()).Debug("Created transaction.")
	waitUntilCRD(t, func() bool {
		_, getErr := crdClient.TridentV1().TridentTransactions(tridentNamespace).Get(ctx(), "vol1", getOpts)
		return getErr == nil
	}, "expected transaction to be visible after create")

	// Get the CRD
	savedTxn, getErr := crdClient.TridentV1().TridentTransactions(tridentNamespace).Get(ctx(), "vol1", getOpts)
	if getErr != nil {
		t.Fatalf("unable to get transaction CRD: %v", getErr)
	}

	Log().WithFields(LogFields{
		"txn": savedTxn,
	}).Debug("Got transaction.")

	// Ensure the CRD was saved with no Trident finalizer
	if savedTxn.HasTridentFinalizers() {
		t.Fatalf("expected transaction CRD to not have Trident finalizer")
	}

	Logc(ctx()).Debug("Deleting transaction.")

	// Delete the CRD
	deleteErr := crdClient.TridentV1().TridentTransactions(tridentNamespace).Delete(ctx(), "vol1", deleteOptions)
	if deleteErr != nil {
		t.Fatalf("unable to delete transaction CRD: %v", getErr)
	}

	Logc(ctx()).Debug("Deleted transaction.")

	waitForTridentTransactionDeleted(t, crdClient, tridentNamespace, "vol1")

	// Clean up
	if err = crdController.Deactivate(); err != nil {
		t.Fatalf("error while deactivating: %v", err.Error())
	}
}

// Test NewTridentCrdController public constructor
func TestNewTridentCrdController_ErrorCases(t *testing.T) {
	// Test with nil orchestrator - this should succeed as the function doesn't validate
	controller, err := NewTridentCrdController(nil, "trident", "")
	// The function should succeed, but may fail due to K8S client creation issues in test
	if err != nil {
		// Accept various possible K8S client creation errors that can occur in test environments
		errorMsg := err.Error()
		expectedErrorPhrases := []string{
			"unable to load",
			"found the Kubernetes CLI, but it exited with error",
			"could not find the Kubernetes CLI",
			"connection refused",
			"i/o timeout",
			"dial tcp",
		}
		containsExpectedError := false
		for _, phrase := range expectedErrorPhrases {
			if strings.Contains(errorMsg, phrase) {
				containsExpectedError = true
				break
			}
		}
		assert.True(t, containsExpectedError, "Expected K8S client creation error, got: %s", errorMsg)
	} else {
		assert.NotNil(t, controller, "Expected valid controller even with nil orchestrator")
		assert.Nil(t, controller.orchestrator, "Expected nil orchestrator to be stored")
	}
}

// Test GetName method
func TestGetName_Core(t *testing.T) {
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

	name := crdController.GetName()
	assert.Equal(t, "crd", name, "Expected GetName to return 'crd'")
}

// Test updateTridentBackendConfigCR function
func TestUpdateTridentBackendConfigCR(t *testing.T) {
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

	ctx := GenerateRequestContext(context.TODO(), "", ContextSourceCRD, WorkflowCRReconcile, LogLayerCRDFrontend)

	// Create a backend config
	backendConfig := &tridentv1.TridentBackendConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-backend-config",
			Namespace: "default",
		},
		Spec: tridentv1.TridentBackendConfigSpec{
			RawExtension: runtime.RawExtension{Raw: []byte(`{"version": 1, "storageDriverName": "ontap-nas"}`)},
		},
	}
	_, err = crdController.crdClientset.TridentV1().TridentBackendConfigs("default").Create(ctx, backendConfig, metav1.CreateOptions{})
	assert.NoError(t, err)

	// Test updating the backend config
	backendConfig.Spec.Raw = []byte(`{"version": 1, "storageDriverName": "ontap-san"}`)
	updated, err := crdController.updateTridentBackendConfigCR(ctx, backendConfig)
	assert.NoError(t, err, "Expected no error updating backend config CR")
	assert.NotNil(t, updated, "Expected updated backend config to be returned")

	// Verify the update
	retrieved, err := crdController.crdClientset.TridentV1().TridentBackendConfigs("default").Get(ctx, "test-backend-config", metav1.GetOptions{})
	assert.NoError(t, err)
	assert.Equal(t, backendConfig.Spec.Raw, retrieved.Spec.Raw)
}

// Test various finalizer removal functions using table-driven tests
func TestRemoveFinalizersTableDriven(t *testing.T) {
	type testCase struct {
		name                      string
		createObject              func(*TridentCrdController, context.Context) (metav1.Object, error)
		removeFinalizersFunc      func(*TridentCrdController, context.Context, metav1.Object) error
		getUpdatedObject          func(*TridentCrdController, context.Context, string) (metav1.Object, error)
		expectedFinalizersRemoved bool
	}

	tests := []testCase{
		{
			name: "BackendConfig",
			createObject: func(controller *TridentCrdController, ctx context.Context) (metav1.Object, error) {
				backendConfig := &tridentv1.TridentBackendConfig{
					ObjectMeta: metav1.ObjectMeta{
						Name:       "test-backend-config",
						Namespace:  "default",
						Finalizers: []string{"trident.netapp.io"},
					},
					Spec: tridentv1.TridentBackendConfigSpec{
						RawExtension: runtime.RawExtension{Raw: []byte(`{"version": 1, "storageDriverName": "ontap-nas"}`)},
					},
				}
				created, err := controller.crdClientset.TridentV1().TridentBackendConfigs("default").Create(ctx, backendConfig, metav1.CreateOptions{})
				return created, err
			},
			removeFinalizersFunc: func(controller *TridentCrdController, ctx context.Context, obj metav1.Object) error {
				return controller.removeBackendConfigFinalizers(ctx, obj.(*tridentv1.TridentBackendConfig))
			},
			getUpdatedObject: func(controller *TridentCrdController, ctx context.Context, name string) (metav1.Object, error) {
				return controller.crdClientset.TridentV1().TridentBackendConfigs("default").Get(ctx, name, metav1.GetOptions{})
			},
			expectedFinalizersRemoved: true,
		},
		{
			name: "Node",
			createObject: func(controller *TridentCrdController, ctx context.Context) (metav1.Object, error) {
				node := &tridentv1.TridentNode{
					ObjectMeta: metav1.ObjectMeta{
						Name:       "test-node",
						Namespace:  "default",
						Finalizers: []string{"trident.netapp.io"},
					},
				}
				created, err := controller.crdClientset.TridentV1().TridentNodes("default").Create(ctx, node, metav1.CreateOptions{})
				return created, err
			},
			removeFinalizersFunc: func(controller *TridentCrdController, ctx context.Context, obj metav1.Object) error {
				return controller.removeNodeFinalizers(ctx, obj.(*tridentv1.TridentNode))
			},
			getUpdatedObject: func(controller *TridentCrdController, ctx context.Context, name string) (metav1.Object, error) {
				return controller.crdClientset.TridentV1().TridentNodes("default").Get(ctx, name, metav1.GetOptions{})
			},
			expectedFinalizersRemoved: true,
		},
		{
			name: "StorageClass",
			createObject: func(controller *TridentCrdController, ctx context.Context) (metav1.Object, error) {
				storageClass := &tridentv1.TridentStorageClass{
					ObjectMeta: metav1.ObjectMeta{
						Name:       "test-storage-class",
						Namespace:  "default",
						Finalizers: []string{"trident.netapp.io"},
					},
				}
				created, err := controller.crdClientset.TridentV1().TridentStorageClasses("default").Create(ctx, storageClass, metav1.CreateOptions{})
				return created, err
			},
			removeFinalizersFunc: func(controller *TridentCrdController, ctx context.Context, obj metav1.Object) error {
				return controller.removeStorageClassFinalizers(ctx, obj.(*tridentv1.TridentStorageClass))
			},
			getUpdatedObject: func(controller *TridentCrdController, ctx context.Context, name string) (metav1.Object, error) {
				return controller.crdClientset.TridentV1().TridentStorageClasses("default").Get(ctx, name, metav1.GetOptions{})
			},
			expectedFinalizersRemoved: true,
		},
		{
			name: "Version",
			createObject: func(controller *TridentCrdController, ctx context.Context) (metav1.Object, error) {
				version := &tridentv1.TridentVersion{
					ObjectMeta: metav1.ObjectMeta{
						Name:       "test-version",
						Namespace:  "default",
						Finalizers: []string{"trident.netapp.io"},
					},
				}
				created, err := controller.crdClientset.TridentV1().TridentVersions("default").Create(ctx, version, metav1.CreateOptions{})
				return created, err
			},
			removeFinalizersFunc: func(controller *TridentCrdController, ctx context.Context, obj metav1.Object) error {
				return controller.removeVersionFinalizers(ctx, obj.(*tridentv1.TridentVersion))
			},
			getUpdatedObject: func(controller *TridentCrdController, ctx context.Context, name string) (metav1.Object, error) {
				return controller.crdClientset.TridentV1().TridentVersions("default").Get(ctx, name, metav1.GetOptions{})
			},
			expectedFinalizersRemoved: true,
		},
		{
			name: "VolumePublication",
			createObject: func(controller *TridentCrdController, ctx context.Context) (metav1.Object, error) {
				volPub := &tridentv1.TridentVolumePublication{
					ObjectMeta: metav1.ObjectMeta{
						Name:       "test-volume-publication",
						Namespace:  "default",
						Finalizers: []string{"trident.netapp.io"},
					},
				}
				created, err := controller.crdClientset.TridentV1().TridentVolumePublications("default").Create(ctx, volPub, metav1.CreateOptions{})
				return created, err
			},
			removeFinalizersFunc: func(controller *TridentCrdController, ctx context.Context, obj metav1.Object) error {
				return controller.removeVolumePublicationFinalizers(ctx, obj.(*tridentv1.TridentVolumePublication))
			},
			getUpdatedObject: func(controller *TridentCrdController, ctx context.Context, name string) (metav1.Object, error) {
				return controller.crdClientset.TridentV1().TridentVolumePublications("default").Get(ctx, name, metav1.GetOptions{})
			},
			expectedFinalizersRemoved: true,
		},
		{
			name: "TMR",
			createObject: func(controller *TridentCrdController, ctx context.Context) (metav1.Object, error) {
				tmr := &tridentv1.TridentMirrorRelationship{
					ObjectMeta: metav1.ObjectMeta{
						Name:       "test-tmr",
						Namespace:  "default",
						Finalizers: []string{"trident.netapp.io"},
					},
				}
				created, err := controller.crdClientset.TridentV1().TridentMirrorRelationships("default").Create(ctx, tmr, metav1.CreateOptions{})
				return created, err
			},
			removeFinalizersFunc: func(controller *TridentCrdController, ctx context.Context, obj metav1.Object) error {
				return controller.removeTMRFinalizers(ctx, obj.(*tridentv1.TridentMirrorRelationship))
			},
			getUpdatedObject: func(controller *TridentCrdController, ctx context.Context, name string) (metav1.Object, error) {
				return controller.crdClientset.TridentV1().TridentMirrorRelationships("default").Get(ctx, name, metav1.GetOptions{})
			},
			expectedFinalizersRemoved: true,
		},
		{
			name: "TSI",
			createObject: func(controller *TridentCrdController, ctx context.Context) (metav1.Object, error) {
				tsi := &tridentv1.TridentSnapshotInfo{
					ObjectMeta: metav1.ObjectMeta{
						Name:       "test-tsi",
						Namespace:  "default",
						Finalizers: []string{"trident.netapp.io"},
					},
				}
				created, err := controller.crdClientset.TridentV1().TridentSnapshotInfos("default").Create(ctx, tsi, metav1.CreateOptions{})
				return created, err
			},
			removeFinalizersFunc: func(controller *TridentCrdController, ctx context.Context, obj metav1.Object) error {
				return controller.removeTSIFinalizers(ctx, obj.(*tridentv1.TridentSnapshotInfo))
			},
			getUpdatedObject: func(controller *TridentCrdController, ctx context.Context, name string) (metav1.Object, error) {
				return controller.crdClientset.TridentV1().TridentSnapshotInfos("default").Get(ctx, name, metav1.GetOptions{})
			},
			expectedFinalizersRemoved: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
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

			ctx := GenerateRequestContext(context.TODO(), "", ContextSourceCRD, WorkflowCRReconcile, LogLayerCRDFrontend)

			// Create the object with finalizers
			createdObj, err := tt.createObject(crdController, ctx)
			assert.NoError(t, err)

			// Test removing finalizers
			err = tt.removeFinalizersFunc(crdController, ctx, createdObj)
			assert.NoError(t, err, "Expected no error removing %s finalizers", tt.name)

			// Verify finalizers are removed
			updated, err := tt.getUpdatedObject(crdController, ctx, createdObj.GetName())
			assert.NoError(t, err)
			if tt.expectedFinalizersRemoved {
				assert.Empty(t, updated.GetFinalizers(), "Expected %s finalizers to be removed", tt.name)
			}
		})
	}
}

// Test updateTSICR function
func TestUpdateTSICR(t *testing.T) {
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

	ctx := GenerateRequestContext(context.TODO(), "", ContextSourceCRD, WorkflowCRReconcile, LogLayerCRDFrontend)

	// Create a TSI
	tsi := &tridentv1.TridentSnapshotInfo{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-tsi",
			Namespace: "default",
		},
	}
	_, err = crdController.crdClientset.TridentV1().TridentSnapshotInfos("default").Create(ctx, tsi, metav1.CreateOptions{})
	assert.NoError(t, err)

	// Test updating the TSI CR
	updated, err := crdController.updateTSICR(ctx, tsi)
	assert.NoError(t, err, "Expected no error updating TSI CR")
	assert.NotNil(t, updated, "Expected updated TSI to be returned")
}

// Test handleTridentSnapshotInfo function
func TestHandleTridentSnapshotInfo(t *testing.T) {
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

	ctx := GenerateRequestContext(context.TODO(), "", ContextSourceCRD, WorkflowCRReconcile, LogLayerCRDFrontend)

	// Create a TSI
	tsi := &tridentv1.TridentSnapshotInfo{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-tsi",
			Namespace: "default",
		},
	}
	_, err = crdController.crdClientset.TridentV1().TridentSnapshotInfos("default").Create(ctx, tsi, metav1.CreateOptions{})
	assert.NoError(t, err)

	keyItem := &KeyItem{
		key:        "default/test-tsi",
		event:      EventAdd,
		ctx:        ctx,
		objectType: ObjectTypeTridentSnapshotInfo,
	}

	// Test handling the TSI
	err = crdController.handleTridentSnapshotInfo(keyItem)
	assert.NoError(t, err, "Expected no error handling TSI")
}

// Test getSnapshotHandle function
func TestGetSnapshotHandle(t *testing.T) {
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

	ctx := GenerateRequestContext(context.TODO(), "", ContextSourceCRD, WorkflowCRReconcile, LogLayerCRDFrontend)

	// Create a TSI with snapshot name
	tsi := &tridentv1.TridentSnapshotInfo{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-tsi",
			Namespace: "default",
		},
		Spec: tridentv1.TridentSnapshotInfoSpec{
			SnapshotName: "test-snapshot",
		},
	}

	// Test getting snapshot handle - should return empty string and error for non-existent snapshot
	handle, err := crdController.getSnapshotHandle(ctx, tsi)
	assert.Error(t, err, "Expected error for non-existent snapshot")
	assert.Empty(t, handle, "Expected empty handle for non-existent snapshot")
}

// Test getSnapshotHandle with successful snapshot creation
func TestGetSnapshotHandle_WithSnapshot(t *testing.T) {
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

	ctx := GenerateRequestContext(context.TODO(), "", ContextSourceCRD, WorkflowCRReconcile, LogLayerCRDFrontend)

	// Create a VolumeSnapshot
	volumeSnapshot := &snapv1.VolumeSnapshot{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-snapshot",
			Namespace: "default",
		},
		Spec: snapv1.VolumeSnapshotSpec{
			Source: snapv1.VolumeSnapshotSource{
				PersistentVolumeClaimName: new("test-pvc"),
			},
		},
	}
	_, err = crdController.snapshotClientSet.SnapshotV1().VolumeSnapshots("default").Create(ctx, volumeSnapshot, metav1.CreateOptions{})
	assert.NoError(t, err)

	// Create a TSI that references the snapshot
	tsi := &tridentv1.TridentSnapshotInfo{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-tsi",
			Namespace: "default",
		},
		Spec: tridentv1.TridentSnapshotInfoSpec{
			SnapshotName: "test-snapshot",
		},
	}

	// This should still return an error because snapshot doesn't have bound content
	handle, err := crdController.getSnapshotHandle(ctx, tsi)
	assert.Error(t, err, "Expected error for snapshot without bound content")
	assert.Empty(t, handle, "Expected empty handle for unbound snapshot")
}

// Helper function for string pointer
func stringPtr(s string) *string {
	return &s
}

// Test handleTridentBackendConfig with various edge cases
func TestHandleTridentBackendConfig_EdgeCases(t *testing.T) {
	controller, mockCtrl, _ := setupBackendConfigTest(t)
	defer mockCtrl.Finish()

	ctx := context.Background()

	// Test with nil keyItem (should return error)
	err := controller.handleTridentBackendConfig(nil)
	assert.Error(t, err, "Expected error with nil keyItem")

	// Test with invalid key format
	keyItem := &KeyItem{
		key:        "invalid-key-format",
		event:      EventAdd,
		ctx:        ctx,
		objectType: ObjectTypeTridentBackendConfig,
	}
	err = controller.handleTridentBackendConfig(keyItem)
	assert.NoError(t, err, "Expected no error with invalid key (should log and continue)")

	// Test with non-existent backend config (backend not found in lister)
	keyItem = &KeyItem{
		key:        "default/non-existent-backend",
		event:      EventAdd,
		ctx:        ctx,
		objectType: ObjectTypeTridentBackendConfig,
	}
	err = controller.handleTridentBackendConfig(keyItem)
	assert.NoError(t, err, "Expected no error when backend not found")
}

func TestProcessNextWorkItem_EdgeCases(t *testing.T) {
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

	// Add a malformed item to the workqueue that should cause an error

	// Add an invalid key to test error handling
	crdController.workqueue.Add("invalid-key-format")

	// This should process the invalid key and return true (continue processing)
	result := crdController.processNextWorkItem()
	assert.True(t, result, "Expected true even with invalid key (should log error and continue)")
}

// Test removeFinalizers function with different CRD types
func TestRemoveFinalizers_VariousTypes(t *testing.T) {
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

	ctx := GenerateRequestContext(context.TODO(), "", ContextSourceCRD, WorkflowCRReconcile, LogLayerCRDFrontend)

	// Test with TridentBackend
	backend := &tridentv1.TridentBackend{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "test-backend",
			Namespace:  "default",
			Finalizers: []string{"trident.netapp.io"},
		},
	}
	_, err = crdController.crdClientset.TridentV1().TridentBackends("default").Create(ctx, backend, metav1.CreateOptions{})
	assert.NoError(t, err)

	err = crdController.removeFinalizers(ctx, backend, false)
	assert.NoError(t, err, "Expected no error removing backend finalizers")

	// Test with TridentVolume
	volume := &tridentv1.TridentVolume{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "test-volume",
			Namespace:  "default",
			Finalizers: []string{"trident.netapp.io"},
		},
	}
	_, err = crdController.crdClientset.TridentV1().TridentVolumes("default").Create(ctx, volume, metav1.CreateOptions{})
	assert.NoError(t, err)

	err = crdController.removeFinalizers(ctx, volume, false)
	assert.NoError(t, err, "Expected no error removing volume finalizers")
}

// Test updateTMRStatus function with proper parameters
func TestUpdateTMRStatus(t *testing.T) {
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

	ctx := GenerateRequestContext(context.TODO(), "", ContextSourceCRD, WorkflowCRReconcile, LogLayerCRDFrontend)

	// Create a TMR
	tmr := &tridentv1.TridentMirrorRelationship{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "test-tmr",
			Namespace:  "default",
			Generation: 1,
		},
	}
	_, err = crdController.crdClientset.TridentV1().TridentMirrorRelationships("default").Create(ctx, tmr, metav1.CreateOptions{})
	assert.NoError(t, err)

	// Create a status condition
	statusCondition := &tridentv1.TridentMirrorRelationshipCondition{
		MirrorState:        "mirrored",
		Message:            "Test message",
		LocalPVCName:       "test-pvc",
		RemoteVolumeHandle: "remote-handle",
	}

	// Test updating TMR status
	updated, err := crdController.updateTMRStatus(ctx, tmr, statusCondition)
	assert.NoError(t, err, "Expected no error updating TMR status")
	assert.NotNil(t, updated, "Expected updated TMR to be returned")
	assert.Equal(t, 1, statusCondition.ObservedGeneration, "Expected generation to be set")
}

// Test getCurrentMirrorState function with proper parameters
// Test getCurrentMirrorState function with table-driven approach
func TestGetCurrentMirrorStateTableDriven(t *testing.T) {
	type testCase struct {
		name             string
		mockError        error
		mockReturnState  string
		expectedError    bool
		expectedState    string
		expectedErrorMsg string
	}

	tests := []testCase{
		{
			name:             "UnsupportedError",
			mockError:        errors.UnsupportedError("not supported"),
			mockReturnState:  "",
			expectedError:    false,
			expectedState:    "promoted",
			expectedErrorMsg: "",
		},
		{
			name:             "SuccessfulMirrorStatus",
			mockError:        nil,
			mockReturnState:  "mirrored",
			expectedError:    false,
			expectedState:    "mirrored",
			expectedErrorMsg: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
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

			ctx := GenerateRequestContext(context.TODO(), "", ContextSourceCRD, WorkflowCRReconcile, LogLayerCRDFrontend)

			// Set up mock expectation
			orchestrator.EXPECT().GetMirrorStatus(ctx, "backend-uuid", "local-volume", "remote-handle").
				Return(tt.mockReturnState, tt.mockError)

			// Execute the function under test
			state, err := crdController.getCurrentMirrorState(ctx, "mirrored", "backend-uuid", "local-volume", "remote-handle")

			// Verify results
			if tt.expectedError {
				assert.Error(t, err, "Expected error for %s", tt.name)
				if tt.expectedErrorMsg != "" {
					assert.Contains(t, err.Error(), tt.expectedErrorMsg, "Expected specific error message")
				}
			} else {
				assert.NoError(t, err, "Expected no error for %s", tt.name)
			}
			assert.Equal(t, tt.expectedState, state, "Expected correct state for %s", tt.name)
		})
	}
}

// Test ensureMirrorReadyForDeletion function with proper parameters
func TestEnsureMirrorReadyForDeletion(t *testing.T) {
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

	ctx := GenerateRequestContext(context.TODO(), "", ContextSourceCRD, WorkflowCRReconcile, LogLayerCRDFrontend)

	// Create a TMR
	tmr := &tridentv1.TridentMirrorRelationship{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-tmr",
			Namespace: "default",
		},
		Spec: tridentv1.TridentMirrorRelationshipSpec{
			MirrorState: "mirrored",
		},
	}
	_, err = crdController.crdClientset.TridentV1().TridentMirrorRelationships("default").Create(ctx, tmr, metav1.CreateOptions{})
	assert.NoError(t, err)

	// Create volume mapping
	volumeMapping := &tridentv1.TridentMirrorRelationshipVolumeMapping{
		LocalPVCName:           "local-pvc",
		PromotedSnapshotHandle: "snapshot-handle",
	}

	// Create current condition
	currentCondition := &tridentv1.TridentMirrorRelationshipCondition{
		MirrorState:        "mirrored",
		LocalPVCName:       "local-pvc",
		RemoteVolumeHandle: "remote-handle",
	}

	// Mock the orchestrator call for promoting mirror
	orchestrator.EXPECT().PromoteMirror(ctx, gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		Return(true, nil).AnyTimes()

	// Test ensuring mirror is ready for deletion
	ready, err := crdController.ensureMirrorReadyForDeletion(ctx, tmr, volumeMapping, currentCondition)
	assert.NoError(t, err, "Expected no error ensuring mirror ready for deletion")
	assert.True(t, ready, "Expected mirror to be ready for deletion")
}

func TestHandleTridentBackendConfig_NilKeyItem_Enhanced(t *testing.T) {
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

	// Test nil keyItem
	err = crdController.handleTridentBackendConfig(nil)
	assert.Error(t, err, "Expected error for nil keyItem")
	assert.Contains(t, err.Error(), "keyItem item is nil", "Expected specific error message")
}

// Test removeFinalizers with nil object
func TestRemoveFinalizers_NilObject(t *testing.T) {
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

	ctx := GenerateRequestContext(context.TODO(), "", ContextSourceCRD, WorkflowCRReconcile, LogLayerCRDFrontend)

	// Test with nil object (should return error due to unexpected type)
	err = crdController.removeFinalizers(ctx, nil, false)
	assert.Error(t, err, "Expected error for nil object")
	assert.Contains(t, err.Error(), "unexpected type", "Expected specific error message for nil object")
}

// Test processNextWorkItem with additional edge case
func TestProcessNextWorkItem_AdditionalEdgeCases(t *testing.T) {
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

	// Add a malformed key that should be processed but cause logging
	crdController.workqueue.Add("namespace/name/extra")

	// This should process the malformed key gracefully
	result := crdController.processNextWorkItem()
	assert.True(t, result, "Expected true for malformed key processing")
}

// Test getSnapshotHandle with more edge cases
func TestGetSnapshotHandle_AdditionalEdgeCases(t *testing.T) {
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

	ctx := GenerateRequestContext(context.TODO(), "", ContextSourceCRD, WorkflowCRReconcile, LogLayerCRDFrontend)

	// Test with snapshot info that has empty name
	snapshotInfo := &tridentv1.TridentSnapshotInfo{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "",
			Namespace: "test-namespace",
		},
	}
	handle, err := crdController.getSnapshotHandle(ctx, snapshotInfo)
	assert.Error(t, err, "Expected error for empty snapshot name")
	assert.Empty(t, handle, "Expected empty handle for invalid snapshot")

	// Test with snapshot info that has empty namespace
	snapshotInfo2 := &tridentv1.TridentSnapshotInfo{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-snapshot",
			Namespace: "",
		},
	}
	handle, err = crdController.getSnapshotHandle(ctx, snapshotInfo2)
	assert.Error(t, err, "Expected error for empty namespace")
	assert.Empty(t, handle, "Expected empty handle for invalid namespace")
}

// Test addCRHandler, updateCRHandler, deleteCRHandler with nil object
func TestCRHandlers_NilObject(t *testing.T) {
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

	// Test addCRHandler with nil object
	crdController.addCRHandler(nil)

	// Test updateCRHandler with nil objects
	crdController.updateCRHandler(nil, nil)

	// Test deleteCRHandler with nil object
	crdController.deleteCRHandler(nil)
}

// ///////////////////////////////////////////////////////////////////////////////////////////////////////////////////////////
// Phase 1: Controller Lifecycle Tests

func TestControllerLifecycle_Activate(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()
	orchestrator := mockcore.NewMockOrchestrator(mockCtrl)

	tridentNamespace := "trident"
	kubeClient := GetTestKubernetesClientset()
	snapClient := GetTestSnapshotClientset()
	crdClient := GetTestCrdClientset()
	indexers := mockindexers.NewMockIndexers(mockCtrl)
	indexers.EXPECT().Deactivate()
	crdController, err := newTridentCrdControllerImpl(orchestrator, tridentNamespace, kubeClient, snapClient, crdClient, indexers, nil)
	if err != nil {
		t.Fatalf("cannot create Trident CRD controller frontend, error: %v", err.Error())
	}

	// Test Activate method
	err = crdController.Activate()
	assert.NoError(t, err, "Activate should not return an error")

	// Verify that stop channel is set
	assert.NotNil(t, crdController.crdControllerStopChan, "Stop channel should be initialized")

	// Clean up
	err = crdController.Deactivate()
	assert.NoError(t, err, "Deactivate should not return an error")
}

func TestControllerLifecycle_Deactivate(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()
	orchestrator := mockcore.NewMockOrchestrator(mockCtrl)

	tridentNamespace := "trident"
	kubeClient := GetTestKubernetesClientset()
	snapClient := GetTestSnapshotClientset()
	crdClient := GetTestCrdClientset()
	indexers := mockindexers.NewMockIndexers(mockCtrl)
	indexers.EXPECT().Deactivate()
	crdController, err := newTridentCrdControllerImpl(orchestrator, tridentNamespace, kubeClient, snapClient, crdClient, indexers, nil)
	if err != nil {
		t.Fatalf("cannot create Trident CRD controller frontend, error: %v", err.Error())
	}

	// First activate to set up stop channel
	err = crdController.Activate()
	assert.NoError(t, err, "Activate should not return an error")

	// Test Deactivate method
	err = crdController.Deactivate()
	assert.NoError(t, err, "Deactivate should not return an error")

	// Test deactivate when already deactivated (channel should be nil after first deactivate)
	// Create a new controller to test deactivate with nil channel
	indexers = mockindexers.NewMockIndexers(mockCtrl)
	indexers.EXPECT().Deactivate()
	crdController2, err := newTridentCrdControllerImpl(orchestrator, tridentNamespace, kubeClient, snapClient, crdClient, indexers, nil)
	if err != nil {
		t.Fatalf("cannot create second Trident CRD controller frontend, error: %v", err.Error())
	}

	// Set stop channel to nil to test nil handling in Deactivate
	crdController2.crdControllerStopChan = nil
	err = crdController2.Deactivate()
	assert.NoError(t, err, "Deactivate should handle nil stop channel gracefully")
}

func TestControllerLifecycle_GetName(t *testing.T) {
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

	// Test GetName method
	name := crdController.GetName()
	assert.Equal(t, "crd", name, "GetName should return 'crd'")
}

func TestControllerLifecycle_Version(t *testing.T) {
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

	// Test Version method
	version := crdController.Version()
	assert.NotEmpty(t, version, "Version should return a non-empty string")
	assert.Equal(t, config.DefaultOrchestratorVersion, version, "Version should return DefaultOrchestratorVersion")
}

func TestControllerLifecycle_Run(t *testing.T) {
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

	ctx := GenerateRequestContext(context.TODO(), "", ContextSourceCRD, WorkflowCRReconcile, LogLayerCRDFrontend)
	stopCh := make(chan struct{})

	// Test Run method with immediate stop
	close(stopCh)

	// This should complete without hanging
	crdController.Run(ctx, 1, stopCh)
	// If we reach here, Run completed successfully
}

func TestControllerLifecycle_RunWorker(t *testing.T) {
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

	// Shutdown the workqueue to make runWorker exit immediately
	crdController.workqueue.ShutDown()

	// Test runWorker method - should exit gracefully when queue is shut down
	crdController.runWorker()
	// If we reach here, runWorker completed successfully
}

func TestControllerLifecycle_AddEventToWorkqueue(t *testing.T) {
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

	ctx := GenerateRequestContext(context.TODO(), "", ContextSourceCRD, WorkflowCRReconcile, LogLayerCRDFrontend)

	// Test addEventToWorkqueue method
	testKey := "test-namespace/test-object"
	testEvent := EventAdd
	testObjectType := ObjectTypeTridentBackend

	// Add event to workqueue
	crdController.addEventToWorkqueue(testKey, testEvent, ctx, testObjectType)

	// Verify the event was added
	assert.Equal(t, 1, crdController.workqueue.Len(), "Workqueue should contain one item")

	// Get the item and verify its contents
	item, shutdown := crdController.workqueue.Get()
	assert.False(t, shutdown, "Workqueue should not be shut down")

	keyItem, ok := item.(KeyItem)
	assert.True(t, ok, "Item should be of type KeyItem")
	assert.Equal(t, testKey, keyItem.key, "Key should match")
	assert.Equal(t, testEvent, keyItem.event, "Event should match")
	assert.Equal(t, testObjectType, keyItem.objectType, "Object type should match")
	assert.Equal(t, ctx, keyItem.ctx, "Context should match")
	assert.False(t, keyItem.isRetry, "isRetry should be false by default")

	// Clean up
	crdController.workqueue.Done(item)
}

func TestControllerLifecycle_LogxFunction(t *testing.T) {
	ctx := GenerateRequestContext(context.TODO(), "", ContextSourceCRD, WorkflowCRReconcile, LogLayerCRDFrontend)

	// Test Logx function
	logger := Logx(ctx)
	assert.NotNil(t, logger, "Logx should return a non-nil logger")

	// Verify the logger has the correct source field
	logger.Debug("Test log message")
}

func TestControllerLifecycle_ProcessNextWorkItem_EmptyQueue(t *testing.T) {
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

	// Shutdown the workqueue
	crdController.workqueue.ShutDown()

	// Test processNextWorkItem with empty/shutdown queue
	result := crdController.processNextWorkItem()
	assert.False(t, result, "processNextWorkItem should return false when queue is shutdown")
}

func TestControllerLifecycle_RunWithDifferentThreadiness(t *testing.T) {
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

	ctx := GenerateRequestContext(context.TODO(), "", ContextSourceCRD, WorkflowCRReconcile, LogLayerCRDFrontend)

	// Test Run with different threadiness values
	testCases := []int{1, 2, 5}

	for _, threadiness := range testCases {
		stopCh := make(chan struct{})
		close(stopCh)

		// This should complete without hanging regardless of threadiness
		crdController.Run(ctx, threadiness, stopCh)
	}
}

func TestControllerLifecycle_ActivateDeactivateNilStopChannel(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()
	orchestrator := mockcore.NewMockOrchestrator(mockCtrl)

	tridentNamespace := "trident"
	kubeClient := GetTestKubernetesClientset()
	snapClient := GetTestSnapshotClientset()
	crdClient := GetTestCrdClientset()
	indexers := mockindexers.NewMockIndexers(mockCtrl)
	indexers.EXPECT().Deactivate()
	crdController, err := newTridentCrdControllerImpl(orchestrator, tridentNamespace, kubeClient, snapClient, crdClient, indexers, nil)
	if err != nil {
		t.Fatalf("cannot create Trident CRD controller frontend, error: %v", err.Error())
	}

	// Set stop channel to nil to test nil handling
	crdController.crdControllerStopChan = nil

	// Test Activate with nil stop channel
	err = crdController.Activate()
	assert.NoError(t, err, "Activate should handle nil stop channel")

	// Test Deactivate with nil stop channel
	err = crdController.Deactivate()
	assert.NoError(t, err, "Deactivate should handle nil stop channel")
}

func TestControllerLifecycle_WorkqueueOperations(t *testing.T) {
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

	ctx := GenerateRequestContext(context.TODO(), "", ContextSourceCRD, WorkflowCRReconcile, LogLayerCRDFrontend)

	// Test multiple event types
	eventTypes := []EventType{EventAdd, EventUpdate, EventForceUpdate, EventDelete}
	objectTypes := []ObjectType{
		ObjectTypeTridentBackend,
		ObjectTypeTridentBackendConfig,
		ObjectTypeTridentMirrorRelationship,
		ObjectTypeTridentSnapshotInfo,
		ObjectTypeTridentActionSnapshotRestore,
		ObjectTypeSecret,
	}

	// Add multiple events to test workqueue handling
	for i, eventType := range eventTypes {
		for j, objectType := range objectTypes {
			key := fmt.Sprintf("namespace-%d/object-%d-%d", i, i, j)
			crdController.addEventToWorkqueue(key, eventType, ctx, objectType)
		}
	}

	// Verify all events were added
	expectedCount := len(eventTypes) * len(objectTypes)
	assert.Equal(t, expectedCount, crdController.workqueue.Len(), "All events should be in workqueue")

	// Test draining the workqueue
	for crdController.workqueue.Len() > 0 {
		item, shutdown := crdController.workqueue.Get()
		if shutdown {
			break
		}
		crdController.workqueue.Done(item)
	}

	assert.Equal(t, 0, crdController.workqueue.Len(), "Workqueue should be empty after draining")
}

// Additional core lifecycle tests
func TestNewTridentCrdController_Success(t *testing.T) {
	// Test the internal implementation function directly
	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()
	orchestrator := mockcore.NewMockOrchestrator(mockCtrl)

	tridentNamespace := "trident"
	kubeClient := GetTestKubernetesClientset()
	snapClient := GetTestSnapshotClientset()
	crdClient := GetTestCrdClientset()

	controller, err := newTridentCrdControllerImpl(orchestrator, tridentNamespace, kubeClient, snapClient, crdClient, nil, nil)

	assert.NoError(t, err)
	assert.NotNil(t, controller)
	assert.Equal(t, "crd", controller.GetName())
	assert.Equal(t, config.DefaultOrchestratorVersion, controller.Version())
	assert.NotNil(t, controller.workqueue)
	assert.NotNil(t, controller.orchestrator)
}

func TestActivateDeactivate_FullCycle(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()
	orchestrator := mockcore.NewMockOrchestrator(mockCtrl)

	tridentNamespace := "trident"
	kubeClient := GetTestKubernetesClientset()
	snapClient := GetTestSnapshotClientset()
	crdClient := GetTestCrdClientset()
	indexers := mockindexers.NewMockIndexers(mockCtrl)
	indexers.EXPECT().Deactivate()
	controller, err := newTridentCrdControllerImpl(orchestrator, tridentNamespace, kubeClient, snapClient, crdClient, indexers, nil)
	assert.NoError(t, err)

	// Test GetName and Version first
	assert.Equal(t, "crd", controller.GetName())
	assert.Equal(t, config.DefaultOrchestratorVersion, controller.Version())

	// Test Activate
	err = controller.Activate()
	assert.NoError(t, err)

	// Verify the controller is active
	assert.NotNil(t, controller.crdControllerStopChan)

	// Test Deactivate
	err = controller.Deactivate()
	assert.NoError(t, err)
}

func TestRun_CacheSyncAndWorkerManagement(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()
	orchestrator := mockcore.NewMockOrchestrator(mockCtrl)

	tridentNamespace := "trident"
	kubeClient := GetTestKubernetesClientset()
	snapClient := GetTestSnapshotClientset()
	crdClient := GetTestCrdClientset()
	controller, err := newTridentCrdControllerImpl(orchestrator, tridentNamespace, kubeClient, snapClient, crdClient, nil, nil)
	assert.NoError(t, err)

	ctx := GenerateRequestContext(context.TODO(), "", ContextSourceCRD, WorkflowCRReconcile, LogLayerCRDFrontend)
	stopCh := make(chan struct{})

	// Start Run in a goroutine
	done := make(chan bool)
	go func() {
		controller.Run(ctx, 2, stopCh)
		done <- true
	}()

	// Stop the controller
	close(stopCh)

	// Wait for Run to complete
	select {
	case <-done:
		// Success
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not complete within timeout")
	}
}

func TestRunWorker_ProcessingLoop(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()
	orchestrator := mockcore.NewMockOrchestrator(mockCtrl)

	tridentNamespace := "trident"
	kubeClient := GetTestKubernetesClientset()
	snapClient := GetTestSnapshotClientset()
	crdClient := GetTestCrdClientset()
	controller, err := newTridentCrdControllerImpl(orchestrator, tridentNamespace, kubeClient, snapClient, crdClient, nil, nil)
	assert.NoError(t, err)

	// Add a test item to the workqueue
	ctx := GenerateRequestContext(context.TODO(), "", ContextSourceCRD, WorkflowCRReconcile, LogLayerCRDFrontend)
	keyItem := KeyItem{
		key:        "test-namespace/test-key",
		event:      EventAdd,
		ctx:        ctx,
		objectType: "UnknownType", // This will cause the worker to handle gracefully
	}
	controller.workqueue.Add(keyItem)

	controller.workqueue.ShutDown()

	// This should process one item and then exit due to shutdown
	controller.runWorker()
}

func TestAddEventToWorkqueue_VariousEvents(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()
	orchestrator := mockcore.NewMockOrchestrator(mockCtrl)

	tridentNamespace := "trident"
	kubeClient := GetTestKubernetesClientset()
	snapClient := GetTestSnapshotClientset()
	crdClient := GetTestCrdClientset()
	controller, err := newTridentCrdControllerImpl(orchestrator, tridentNamespace, kubeClient, snapClient, crdClient, nil, nil)
	assert.NoError(t, err)

	ctx := GenerateRequestContext(context.TODO(), "", ContextSourceCRD, WorkflowCRReconcile, LogLayerCRDFrontend)

	// Test the Logx function first
	logEntry := Logx(ctx)
	assert.NotNil(t, logEntry)

	// Test various event types and object types
	testCases := []struct {
		key        string
		event      EventType
		objectType ObjectType
	}{
		{"ns1/backend1", EventAdd, ObjectTypeTridentBackend},
		{"ns2/config1", EventUpdate, ObjectTypeTridentBackendConfig},
		{"ns3/secret1", EventUpdate, ObjectTypeSecret},
		{"ns4/mirror1", EventDelete, ObjectTypeTridentMirrorRelationship},
		{"ns5/snapshot1", EventAdd, ObjectTypeTridentSnapshotInfo},
	}

	for _, tc := range testCases {
		controller.addEventToWorkqueue(tc.key, tc.event, ctx, tc.objectType)
	}

	// Verify all events were added
	assert.Equal(t, len(testCases), controller.workqueue.Len())

	// Verify the events can be retrieved correctly
	for i := 0; i < len(testCases); i++ {
		item, shutdown := controller.workqueue.Get()
		assert.False(t, shutdown)

		keyItem, ok := item.(KeyItem)
		assert.True(t, ok)
		assert.NotEmpty(t, keyItem.key)
		assert.NotEmpty(t, keyItem.objectType)

		controller.workqueue.Done(item)
	}
}

func TestLogx_Function(t *testing.T) {
	ctx := GenerateRequestContext(context.TODO(), "", ContextSourceCRD, WorkflowCRReconcile, LogLayerCRDFrontend)

	// Test that Logx function returns a valid log entry
	logEntry := Logx(ctx)
	assert.NotNil(t, logEntry)
}

func TestRemoveFinalizers_AllTypes(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()
	orchestrator := mockcore.NewMockOrchestrator(mockCtrl)

	tridentNamespace := "trident"
	kubeClient := GetTestKubernetesClientset()
	snapClient := GetTestSnapshotClientset()
	crdClient := GetTestCrdClientset()
	controller, err := newTridentCrdControllerImpl(orchestrator, tridentNamespace, kubeClient, snapClient, crdClient, nil, nil)
	assert.NoError(t, err)

	ctx := GenerateRequestContext(context.TODO(), "", ContextSourceCRD, WorkflowCRReconcile, LogLayerCRDFrontend)

	// Test with unsupported type
	unsupportedObj := &corev1.Pod{}
	err = controller.removeFinalizers(ctx, unsupportedObj, false)
	assert.Error(t, err, "Expected error when calling removeFinalizers with unsupported Pod type")

	// Test with TridentBackend - should do nothing
	backend := &tridentv1.TridentBackend{}
	err = controller.removeFinalizers(ctx, backend, false)
	assert.NoError(t, err)

	// Test force removal with TridentBackendConfig
	backendConfig := &tridentv1.TridentBackendConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-config",
			Namespace: tridentNamespace,
		},
	}
	err = controller.removeFinalizers(ctx, backendConfig, true)
	assert.NoError(t, err)
}

func TestProcessNextWorkItem_ErrorHandling(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()
	orchestrator := mockcore.NewMockOrchestrator(mockCtrl)

	tridentNamespace := "trident"
	kubeClient := GetTestKubernetesClientset()
	snapClient := GetTestSnapshotClientset()
	crdClient := GetTestCrdClientset()
	controller, err := newTridentCrdControllerImpl(orchestrator, tridentNamespace, kubeClient, snapClient, crdClient, nil, nil)
	assert.NoError(t, err)

	ctx := GenerateRequestContext(context.TODO(), "", ContextSourceCRD, WorkflowCRReconcile, LogLayerCRDFrontend)

	// Test with invalid object type
	controller.workqueue.Add("invalid-object")
	result := controller.processNextWorkItem()
	assert.True(t, result) // Should return true to continue processing

	// Test with empty KeyItem
	controller.workqueue.Add(KeyItem{})
	result = controller.processNextWorkItem()
	assert.True(t, result) // Should return true to continue processing

	// Test with unknown object type
	keyItem := KeyItem{
		key:        "test-namespace/test-key",
		event:      EventAdd,
		ctx:        ctx,
		objectType: "UnknownType",
	}
	controller.workqueue.Add(keyItem)
	result = controller.processNextWorkItem()
	assert.True(t, result) // Should return true to continue processing
}

func TestGetTridentBackend_EdgeCases(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()
	orchestrator := mockcore.NewMockOrchestrator(mockCtrl)

	tridentNamespace := "trident"
	kubeClient := GetTestKubernetesClientset()
	snapClient := GetTestSnapshotClientset()
	crdClient := GetTestCrdClientset()
	controller, err := newTridentCrdControllerImpl(orchestrator, tridentNamespace, kubeClient, snapClient, crdClient, nil, nil)
	assert.NoError(t, err)

	ctx := GenerateRequestContext(context.TODO(), "", ContextSourceCRD, WorkflowCRReconcile, LogLayerCRDFrontend)

	// Test getting non-existent backend
	backend, err := controller.getTridentBackend(ctx, tridentNamespace, "non-existent-uuid")
	assert.NoError(t, err)
	assert.Nil(t, backend)

	// Create a test backend first
	testBackend := &tridentv1.TridentBackend{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-backend",
			Namespace: tridentNamespace,
		},
		BackendUUID: "test-uuid-123",
	}

	_, err = crdClient.TridentV1().TridentBackends(tridentNamespace).Create(ctx, testBackend, createOpts)
	assert.NoError(t, err)

	// Test getting existing backend
	backend, err = controller.getTridentBackend(ctx, tridentNamespace, "test-uuid-123")
	assert.NoError(t, err)
	assert.NotNil(t, backend)
	assert.Equal(t, "test-uuid-123", backend.BackendUUID)
}

// ///////////////////////////////////////////////////////////////////////////////////////////////////////////////////////////
// TAGRI workqueue and rate limiter unit tests (processNextTagriWorkItem requeue behavior)
// ///////////////////////////////////////////////////////////////////////////////////////////////////////////////////////////

// fakeTagriQueue wraps a real RateLimitingInterface and records AddAfter, AddRateLimited, Add, Forget calls.
type fakeTagriQueue struct {
	inner         workqueue.RateLimitingInterface
	mu            sync.Mutex
	AddAfterCalls []struct {
		Item interface{}
		D    time.Duration
	}
	AddRateLimitedCalls []interface{}
	AddCalls            []interface{}
	ForgetCalls         []interface{}
}

func (s *fakeTagriQueue) Add(item interface{}) {
	s.mu.Lock()
	s.AddCalls = append(s.AddCalls, item)
	s.mu.Unlock()
	s.inner.Add(item)
}

func (s *fakeTagriQueue) AddAfter(item interface{}, d time.Duration) {
	s.mu.Lock()
	s.AddAfterCalls = append(s.AddAfterCalls, struct {
		Item interface{}
		D    time.Duration
	}{item, d})
	s.mu.Unlock()
	s.inner.AddAfter(item, d)
}

func (s *fakeTagriQueue) AddRateLimited(item interface{}) {
	s.mu.Lock()
	s.AddRateLimitedCalls = append(s.AddRateLimitedCalls, item)
	s.mu.Unlock()
	s.inner.AddRateLimited(item)
}

func (s *fakeTagriQueue) Get() (interface{}, bool) {
	return s.inner.Get()
}

func (s *fakeTagriQueue) Done(item interface{}) {
	s.inner.Done(item)
}

func (s *fakeTagriQueue) Forget(item interface{}) {
	s.mu.Lock()
	s.ForgetCalls = append(s.ForgetCalls, item)
	s.mu.Unlock()
	s.inner.Forget(item)
}

func (s *fakeTagriQueue) Len() int {
	return s.inner.Len()
}

func (s *fakeTagriQueue) ShutDown() {
	s.inner.ShutDown()
}

func (s *fakeTagriQueue) ShutDownWithDrain() {
	s.inner.ShutDownWithDrain()
}

func (s *fakeTagriQueue) ShuttingDown() bool {
	return s.inner.ShuttingDown()
}

func (s *fakeTagriQueue) NumRequeues(item interface{}) int {
	return s.inner.NumRequeues(item)
}

// fixedWhenRateLimiter is a workqueue.RateLimiter that returns a fixed When() delay (for testing nextDelay > maxDuration).
type fixedWhenRateLimiter struct {
	WhenDelay time.Duration
}

func (f *fixedWhenRateLimiter) When(item interface{}) time.Duration { return f.WhenDelay }
func (f *fixedWhenRateLimiter) Forget(item interface{})             {}
func (f *fixedWhenRateLimiter) NumRequeues(item interface{}) int    { return 0 }

// TestWorkqueueRateLimiter_WhenThenAddRateLimited_DoubleCounts confirms that client-go's
// AddRateLimited calls the rate limiter's When() internally, and When() increments the requeue count.
// So calling When() then AddRateLimited() double-counts one failure (NumRequeues becomes 2).
// Our controller avoids this by calling When() once and then AddAfter(item, nextDelay).
func TestWorkqueueRateLimiter_WhenThenAddRateLimited_DoubleCounts(t *testing.T) {
	limiter := workqueue.NewItemExponentialFailureRateLimiter(5*time.Millisecond, 1000*time.Second)
	queue := workqueue.NewRateLimitingQueue(limiter)
	item := "test-item"

	// Simulate: get delay (When increments count to 1), then AddRateLimited (calls When again, count 2).
	_ = limiter.When(item)
	queue.AddRateLimited(item)
	assert.Equal(t, 2, queue.NumRequeues(item), "When() then AddRateLimited() calls When() twice; NumRequeues should be 2")
}

// TestWorkqueueRateLimiter_WhenThenAddAfter_SingleCount confirms that calling When() once then
// AddAfter(item, delay) does not call When() again, so the failure is counted once (NumRequeues == 1).
func TestWorkqueueRateLimiter_WhenThenAddAfter_SingleCount(t *testing.T) {
	limiter := workqueue.NewItemExponentialFailureRateLimiter(5*time.Millisecond, 1000*time.Second)
	queue := workqueue.NewRateLimitingQueue(limiter)
	item := "test-item"

	delay := limiter.When(item)
	queue.AddAfter(item, delay)
	assert.Equal(t, 1, queue.NumRequeues(item), "When() then AddAfter() only calls When() once; NumRequeues should be 1")
}

// tagriTestKey returns the workqueue key for a TAGRI (namespace/name).
func tagriTestKey(name string) string { return config.OrchestratorName + "/" + name }

// setupTagriControllerWithInformerSync creates a controller and populates the informer with the given TAGRI
// by using a List reactor (avoids fake tracker panic on CreationTimestamp). Starts the informer and waits
// for cache sync. Caller must defer close(stopCh).
func setupTagriControllerWithInformerSyncInternal(
	t *testing.T, tagri *tridentv1.TridentAutogrowRequestInternal, beforeStart func(*TridentCrdController),
) (
	*TridentCrdController, chan struct{},
) {
	t.Helper()
	mockCtrl := gomock.NewController(t)
	orchestrator := mockcore.NewMockOrchestrator(mockCtrl)
	orchestrator.EXPECT().GetResizeDeltaForBackend(gomock.Any(), gomock.Any()).Return(int64(0), nil).AnyTimes()
	orchestrator.EXPECT().GetFrontend(gomock.Any(), controllerhelpers.KubernetesHelper).Return(nil, fmt.Errorf("not found")).AnyTimes()
	orchestrator.EXPECT().UpdateVolumeAutogrowStatus(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()

	crdClient := GetTestCrdClientset()
	// Inject TAGRI via List reactor so the informer sees it (fake tracker panics on CreationTimestamp if we Add it).
	listReactor := func(action ktesting.Action) (handled bool, ret runtime.Object, err error) {
		if action.GetResource().Resource != "tridentautogrowrequestinternals" || action.GetVerb() != "list" {
			return false, nil, nil
		}
		list := &tridentv1.TridentAutogrowRequestInternalList{Items: []tridentv1.TridentAutogrowRequestInternal{*tagri}}
		return true, list, nil
	}
	crdClient.PrependReactor("list", "tridentautogrowrequestinternals", listReactor)

	kubeClient := GetTestKubernetesClientset()
	snapClient := GetTestSnapshotClientset()
	controller, err := newTridentCrdControllerImpl(orchestrator, config.OrchestratorName, kubeClient, snapClient, crdClient, nil, nil)
	require.NoError(t, err)
	controller.recorder = record.NewFakeRecorder(10)
	if beforeStart != nil {
		beforeStart(controller)
	}

	stopCh := make(chan struct{})
	controller.crdInformerFactory.Start(stopCh)
	ok := cache.WaitForCacheSync(stopCh, controller.autogrowRequestInternalSynced)
	require.True(t, ok, "autogrow request internal cache should sync")
	return controller, stopCh
}

func setupTagriControllerWithInformerSync(t *testing.T, tagri *tridentv1.TridentAutogrowRequestInternal) (
	*TridentCrdController, chan struct{},
) {
	return setupTagriControllerWithInformerSyncInternal(t, tagri, nil)
}

func TestProcessNextTagriWorkItem_ReconcileDeferredWithDuration_UsesAddAfter(t *testing.T) {
	// Rejected phase with timeUntilTimeout > 0 causes handler to return ReconcileDeferredWithDuration.
	tagri := &tridentv1.TridentAutogrowRequestInternal{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "rejected-tagri",
			Namespace:         config.OrchestratorName,
			CreationTimestamp: metav1.NewTime(time.Now().Add(-1 * time.Minute)),
		},
		Spec: tridentv1.TridentAutogrowRequestInternalSpec{
			Volume:                "pv1",
			ObservedCapacityBytes: "50Gi",
			AutogrowPolicyRef:     tridentv1.TridentAutogrowRequestInternalPolicyRef{Name: "p1", Generation: 1},
		},
		Status: tridentv1.TridentAutogrowRequestInternalStatus{Phase: "Rejected"},
	}
	var fake *fakeTagriQueue
	controller, stopCh := setupTagriControllerWithInformerSyncInternal(t, tagri, func(c *TridentCrdController) {
		fake = &fakeTagriQueue{inner: c.tagriWorkqueue}
		c.tagriWorkqueue = fake
	})
	defer close(stopCh)

	ctx := GenerateRequestContext(context.Background(), "", ContextSourceCRD, WorkflowCRReconcile, LogLayerCRDFrontend)
	keyItem := KeyItem{key: tagriTestKey(tagri.Name), event: EventAdd, ctx: ctx, objectType: ObjectTypeTridentAutogrowRequestInternal}
	fake.Add(keyItem)

	got := controller.processNextTagriWorkItem()
	assert.True(t, got)
	assert.Len(t, fake.AddAfterCalls, 1, "should call AddAfter once for ReconcileDeferredWithDuration")
	assert.Len(t, fake.AddRateLimitedCalls, 0)
	assert.Greater(t, fake.AddAfterCalls[0].D, time.Duration(0))
	assert.LessOrEqual(t, fake.AddAfterCalls[0].D, config.GetTagriTimeout())
}

func TestProcessNextTagriWorkItem_ReconcileDeferredWithMaxDuration_NextDelayExceedsMax_UsesAddAfterAndForget(t *testing.T) {
	// Failed with timeUntilTimeout > 0 returns ReconcileDeferredWithMaxDuration. Use a fake limiter that returns
	// a delay larger than timeUntilTimeout so we take the AddAfter(maxDuration)+Forget path.
	tagri := &tridentv1.TridentAutogrowRequestInternal{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "failed-tagri",
			Namespace:         config.OrchestratorName,
			CreationTimestamp: metav1.NewTime(time.Now().Add(-1 * time.Minute)),
		},
		Spec: tridentv1.TridentAutogrowRequestInternalSpec{
			Volume:                "pv1",
			ObservedCapacityBytes: "50Gi",
			AutogrowPolicyRef:     tridentv1.TridentAutogrowRequestInternalPolicyRef{Name: "p1", Generation: 1},
		},
		Status: tridentv1.TridentAutogrowRequestInternalStatus{Phase: "Failed"},
	}
	var fake *fakeTagriQueue
	controller, stopCh := setupTagriControllerWithInformerSyncInternal(t, tagri, func(c *TridentCrdController) {
		fake = &fakeTagriQueue{inner: c.tagriWorkqueue}
		c.tagriWorkqueue = fake
	})
	defer close(stopCh)
	// Next backoff (10min) > timeUntilTimeout (~4min) => use AddAfter(timeUntilTimeout) and Forget.
	controller.tagriRateLimiter = &fixedWhenRateLimiter{WhenDelay: 10 * time.Minute}

	ctx := GenerateRequestContext(context.Background(), "", ContextSourceCRD, WorkflowCRReconcile, LogLayerCRDFrontend)
	keyItem := KeyItem{key: tagriTestKey(tagri.Name), event: EventAdd, ctx: ctx, objectType: ObjectTypeTridentAutogrowRequestInternal}
	fake.Add(keyItem)

	got := controller.processNextTagriWorkItem()
	assert.True(t, got)
	assert.Len(t, fake.AddAfterCalls, 1, "nextDelay > maxDuration should use AddAfter(maxDuration)")
	assert.Len(t, fake.ForgetCalls, 1, "should Forget when capping by maxDuration")
	assert.Len(t, fake.AddRateLimitedCalls, 0)
	assert.Greater(t, fake.AddAfterCalls[0].D, time.Duration(0))
	assert.LessOrEqual(t, fake.AddAfterCalls[0].D, config.GetTagriTimeout())
}

func TestProcessNextTagriWorkItem_ReconcileDeferredWithMaxDuration_NextDelayWithinMax_SchedulesWithAddAfter(t *testing.T) {
	// Failed phase with timeUntilTimeout > 0 returns ReconcileDeferredWithMaxDuration.
	// When nextDelay <= maxDuration, item is requeued with AddAfter(nextDelay) (default limiter first When is 5ms).
	tagri := &tridentv1.TridentAutogrowRequestInternal{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "failed-tagri",
			Namespace:         config.OrchestratorName,
			CreationTimestamp: metav1.NewTime(time.Now().Add(-1 * time.Minute)),
		},
		Spec: tridentv1.TridentAutogrowRequestInternalSpec{
			Volume:                "pv1",
			ObservedCapacityBytes: "50Gi",
			AutogrowPolicyRef:     tridentv1.TridentAutogrowRequestInternalPolicyRef{Name: "p1", Generation: 1},
		},
		Status: tridentv1.TridentAutogrowRequestInternalStatus{Phase: "Failed"},
	}
	var fake *fakeTagriQueue
	controller, stopCh := setupTagriControllerWithInformerSyncInternal(t, tagri, func(c *TridentCrdController) {
		fake = &fakeTagriQueue{inner: c.tagriWorkqueue}
		c.tagriWorkqueue = fake
	})
	defer close(stopCh)

	ctx := GenerateRequestContext(context.Background(), "", ContextSourceCRD, WorkflowCRReconcile, LogLayerCRDFrontend)
	keyItem := KeyItem{key: tagriTestKey(tagri.Name), event: EventAdd, ctx: ctx, objectType: ObjectTypeTridentAutogrowRequestInternal}
	fake.Add(keyItem)

	got := controller.processNextTagriWorkItem()
	assert.True(t, got)
	assert.Len(t, fake.AddAfterCalls, 1)
	assert.Equal(t, 5*time.Millisecond, fake.AddAfterCalls[0].D)
	assert.Len(t, fake.AddRateLimitedCalls, 0)
	assert.Len(t, fake.ForgetCalls, 0)
}

func TestProcessNextTagriWorkItem_Success_ForgetCalled(t *testing.T) {
	// TAGRI in Completed phase => handleTimeoutAndTerminalPhase deletes and returns (true, nil) => handler returns nil => Forget.
	tagri := &tridentv1.TridentAutogrowRequestInternal{
		ObjectMeta: metav1.ObjectMeta{Name: "completed-tagri", Namespace: config.OrchestratorName},
		Spec: tridentv1.TridentAutogrowRequestInternalSpec{
			Volume:                "pv1",
			ObservedCapacityBytes: "50Gi",
			AutogrowPolicyRef:     tridentv1.TridentAutogrowRequestInternalPolicyRef{Name: "p1", Generation: 1},
		},
		Status: tridentv1.TridentAutogrowRequestInternalStatus{Phase: "Completed"},
	}
	var fake *fakeTagriQueue
	controller, stopCh := setupTagriControllerWithInformerSyncInternal(t, tagri, func(c *TridentCrdController) {
		fake = &fakeTagriQueue{inner: c.tagriWorkqueue}
		c.tagriWorkqueue = fake
	})
	defer close(stopCh)

	ctx := GenerateRequestContext(context.Background(), "", ContextSourceCRD, WorkflowCRReconcile, LogLayerCRDFrontend)
	keyItem := KeyItem{key: tagriTestKey(tagri.Name), event: EventAdd, ctx: ctx, objectType: ObjectTypeTridentAutogrowRequestInternal}
	fake.Add(keyItem)

	got := controller.processNextTagriWorkItem()
	assert.True(t, got)
	assert.Len(t, fake.ForgetCalls, 1, "successful sync should call Forget")
	assert.Len(t, fake.AddAfterCalls, 0)
	assert.Len(t, fake.AddRateLimitedCalls, 0)
}

func TestAddEventToWorkqueue_TAGRI_GoesToTagriWorkqueue(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()
	orchestrator := mockcore.NewMockOrchestrator(mockCtrl)

	tridentNamespace := "trident"
	kubeClient := GetTestKubernetesClientset()
	snapClient := GetTestSnapshotClientset()
	crdClient := GetTestCrdClientset()
	controller, err := newTridentCrdControllerImpl(orchestrator, tridentNamespace, kubeClient, snapClient, crdClient, nil, nil)
	require.NoError(t, err)

	ctx := GenerateRequestContext(context.Background(), "", ContextSourceCRD, WorkflowCRReconcile, LogLayerCRDFrontend)
	controller.addEventToWorkqueue("trident/tagri-1", EventAdd, ctx, ObjectTypeTridentAutogrowRequestInternal)

	assert.Equal(t, 1, controller.tagriWorkqueue.Len(), "TAGRI event should be in tagriWorkqueue")
	assert.Equal(t, 0, controller.workqueue.Len(), "TAGRI event should not be in main workqueue")
}

// newRecordingWorkqueue swaps queue for a recording wrapper around it and returns the wrapper.
func newRecordingWorkqueue(queue *workqueue.RateLimitingInterface) *fakeTagriQueue {
	recorder := &fakeTagriQueue{inner: *queue}
	*queue = recorder
	return recorder
}

// TestProcessNextWorkItem_RequeuePolicyByHandlerError pins how processNextWorkItem treats each kind of handler
// result: success and permanent errors are forgotten, deferred and incomplete errors are requeued as a retry
// (rate limited, after a duration, or immediately), and any other error leaves the item out of the queue.
func TestProcessNextWorkItem_RequeuePolicyByHandlerError(t *testing.T) {
	nodeCR := &tridentv1.TridentNode{ObjectMeta: metav1.ObjectMeta{Name: "worker-2", Namespace: "trident"}}
	reqCtx := GenerateRequestContext(context.Background(), "", ContextSourceCRD, WorkflowCRReconcile, LogLayerCRDFrontend)
	item := KeyItem{key: "trident/worker-2", event: EventUpdate, ctx: reqCtx, objectType: ObjectTypeTridentNode}
	retry := item
	retry.isRetry = true

	tests := []struct {
		name            string
		handlerErr      error
		wantForget      []interface{}
		wantAdd         []interface{}
		wantRateLimited []interface{}
		wantAddAfter    time.Duration
		wantQueueLen    int
	}{
		{name: "success is forgotten", handlerErr: nil, wantForget: []interface{}{item}},
		{
			name:       "unsupported configuration is forgotten without a retry",
			handlerErr: errors.UnsupportedConfigError("bad node config"),
			wantForget: []interface{}{item},
		},
		{
			name:       "unlicensed workflow is forgotten without a retry",
			handlerErr: errors.UnlicensedError("requires a license"),
			wantForget: []interface{}{item},
		},
		{
			name:         "deferred with a duration is requeued after that duration",
			handlerErr:   errors.ReconcileDeferredWithDuration(45*time.Second, "wait for node"),
			wantAddAfter: 45 * time.Second,
		},
		{
			name:         "deferred with a zero duration is requeued immediately",
			handlerErr:   errors.ReconcileDeferredWithDuration(0, "wait for node"),
			wantAdd:      []interface{}{retry},
			wantQueueLen: 1,
		},
		{
			name:            "deferred is requeued rate limited",
			handlerErr:      errors.ReconcileDeferredError("node not ready"),
			wantRateLimited: []interface{}{retry},
		},
		{
			name:         "incomplete is requeued immediately",
			handlerErr:   errors.ReconcileIncompleteError("more work to do"),
			wantAdd:      []interface{}{retry},
			wantQueueLen: 1,
		},
		{name: "other errors are neither forgotten nor requeued", handlerErr: fmt.Errorf("unexpected failure")},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			controller, _, orchestrator := setupBackendConfigTest(t)
			controller.nodesLister = newTridentNodeLister(t, nodeCR)
			reconciler := &fakeNodeReconcilerFrontend{reconcileErr: tt.handlerErr}
			orchestrator.EXPECT().GetFrontend(reqCtx, controllerhelpers.KubernetesHelper).Return(reconciler, nil).Times(1)
			queue := newRecordingWorkqueue(&controller.workqueue)
			queue.inner.Add(item)

			assert.True(t, controller.processNextWorkItem(), "the worker must keep running after any handler result")

			assert.Len(t, reconciler.reconciled, 1, "the work item must reach its handler exactly once")
			assert.Equal(t, tt.wantForget, queue.ForgetCalls, "only success and permanent errors may be forgotten")
			assert.Equal(t, tt.wantAdd, queue.AddCalls, "only immediate retries may be added back")
			assert.Equal(t, tt.wantRateLimited, queue.AddRateLimitedCalls, "only deferred errors may be rate limited")
			if tt.wantAddAfter > 0 {
				require.Len(t, queue.AddAfterCalls, 1, "a deferred duration must schedule one delayed retry")
				assert.Equal(t, retry, queue.AddAfterCalls[0].Item, "the delayed retry must be marked as a retry")
				assert.Equal(t, tt.wantAddAfter, queue.AddAfterCalls[0].D, "the retry must wait the deferred duration")
			} else {
				assert.Empty(t, queue.AddAfterCalls, "no delayed retry may be scheduled")
			}
			assert.Equal(t, tt.wantQueueLen, controller.workqueue.Len(), "the queue must hold only immediate retries")
		})
	}
}

// TestProcessNextWorkItem_DispatchesEveryObjectType pins that every CR kind the controller watches is routed to
// its handler instead of being rejected as an unknown object type: a missing CR is forgotten by most handlers,
// action CRs that are gone are dropped with an error, and a volume move waits for the attachment cache.
func TestProcessNextWorkItem_DispatchesEveryObjectType(t *testing.T) {
	reqCtx := GenerateRequestContext(context.Background(), "", ContextSourceCRD, WorkflowCRReconcile, LogLayerCRDFrontend)

	type outcome int
	const (
		forgotten outcome = iota
		dropped
		rateLimited
	)

	waitForVACache := func(synced bool) func(*TridentCrdController, *gomock.Controller) {
		return func(c *TridentCrdController, mockCtrl *gomock.Controller) {
			mockIdxs := mockindexers.NewMockIndexers(mockCtrl)
			mockVaIdx := mockindexer.NewMockVolumeAttachmentIndexer(mockCtrl)
			mockIdxs.EXPECT().VolumeAttachmentIndexer().Return(mockVaIdx).Times(1)
			mockVaIdx.EXPECT().WaitForCacheSync(reqCtx).Return(synced).Times(1)
			c.indexers = mockIdxs
		}
	}

	tests := []struct {
		objectType ObjectType
		setup      func(*TridentCrdController, *gomock.Controller)
		want       outcome
	}{
		{objectType: ObjectTypeTridentBackend, want: forgotten},
		{objectType: ObjectTypeSecret, want: forgotten},
		{objectType: ObjectTypeTridentBackendConfig, want: forgotten},
		{objectType: ObjectTypeTridentObjectStore, want: forgotten},
		{objectType: ObjectTypeTridentMirrorRelationship, want: forgotten},
		{objectType: ObjectTypeTridentActionMirrorUpdate, want: dropped},
		{objectType: ObjectTypeTridentSnapshotInfo, want: forgotten},
		{objectType: ObjectTypeTridentActionSnapshotRestore, want: dropped},
		{objectType: ObjectTypeTridentNode, want: forgotten},
		{objectType: ObjectTypeTridentNodeRemediation, setup: waitForVACache(true), want: dropped},
		{objectType: ObjectTypeTridentAutogrowPolicy, want: forgotten},
		{objectType: ObjectTypeTridentVolumeMove, setup: waitForVACache(false), want: rateLimited},
		{objectType: ObjectTypeTridentVolume, want: forgotten},
	}

	for _, tt := range tests {
		t.Run(string(tt.objectType), func(t *testing.T) {
			controller, mockCtrl, _ := setupBackendConfigTest(t)
			if tt.setup != nil {
				tt.setup(controller, mockCtrl)
			}
			queue := newRecordingWorkqueue(&controller.workqueue)
			item := KeyItem{key: "trident/missing-cr", event: EventAdd, ctx: reqCtx, objectType: tt.objectType}
			queue.inner.Add(item)

			assert.True(t, controller.processNextWorkItem(), "the worker must keep running")

			switch tt.want {
			case forgotten:
				assert.Equal(t, []interface{}{item}, queue.ForgetCalls, "a known type whose CR is gone must be forgotten")
				assert.Empty(t, queue.AddRateLimitedCalls, "a forgotten item must not be retried")
			case dropped:
				assert.Empty(t, queue.ForgetCalls, "a handler error must not be treated as success")
				assert.Empty(t, queue.AddRateLimitedCalls, "a gone action CR must not be retried")
			case rateLimited:
				retry := item
				retry.isRetry = true
				assert.Empty(t, queue.ForgetCalls, "a deferred item must not be forgotten")
				assert.Equal(t, []interface{}{retry}, queue.AddRateLimitedCalls, "a deferred item must be retried")
			}
			assert.Empty(t, queue.AddCalls, "no immediate retry may be queued")
		})
	}
}

// TestUpdateCRHandler_TypeChecksAndVolumeMoveStatus pins that updateCRHandler ignores objects that are not
// Trident CRs, queues a TridentVolumeMove whose status changed without a generation bump, and ignores a
// TridentVolumeMove whose status did not change.
func TestUpdateCRHandler_TypeChecksAndVolumeMoveStatus(t *testing.T) {
	tvm := func(state models.VolumeMoveState) *tridentv1.TridentVolumeMove {
		return &tridentv1.TridentVolumeMove{
			ObjectMeta: metav1.ObjectMeta{Name: "move-vol1", Namespace: "trident", Generation: 3},
			Status:     tridentv1.TridentVolumeMoveStatus{State: state},
		}
	}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pod-1", Namespace: "trident"}}

	tests := []struct {
		name      string
		old, new  interface{}
		wantQueue bool
	}{
		{name: "old object is not a Trident CR", old: pod, new: tvm(models.VolumeMoveStateNodeStaging)},
		{name: "new object is not a Trident CR", old: tvm(models.VolumeMoveStatePending), new: pod},
		{
			name:      "volume move status changed at the same generation",
			old:       tvm(models.VolumeMoveStateControllerStaging),
			new:       tvm(models.VolumeMoveStateNodeStaging),
			wantQueue: true,
		},
		{
			name: "volume move status unchanged at the same generation",
			old:  tvm(models.VolumeMoveStateNodeStaging),
			new:  tvm(models.VolumeMoveStateNodeStaging),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			controller, _, _ := setupBackendConfigTest(t)

			controller.updateCRHandler(tt.old, tt.new)

			if !tt.wantQueue {
				assert.Equal(t, 0, controller.workqueue.Len(), "the update must not queue any work")
				return
			}
			require.Equal(t, 1, controller.workqueue.Len(), "the status change must queue one work item")
			obj, shutdown := controller.workqueue.Get()
			require.False(t, shutdown, "the queue must not be shut down")
			keyItem, ok := obj.(KeyItem)
			require.True(t, ok, "the queued item must be a KeyItem")
			assert.Equal(t, "trident/move-vol1", keyItem.key, "the key must name the volume move")
			assert.Equal(t, EventUpdate, keyItem.event, "a status change must be queued as an update")
			assert.Equal(t, ObjectTypeTridentVolumeMove, keyItem.objectType, "the key must carry the CR kind")
		})
	}
}

// finalizerCRKind describes one Trident CR kind whose finalizers removeFinalizers manages.
type finalizerCRKind struct {
	resource string
	newCR    func(meta metav1.ObjectMeta) runtime.Object
}

func finalizerCRKinds() []finalizerCRKind {
	return []finalizerCRKind{
		{"tridentnodes", func(m metav1.ObjectMeta) runtime.Object { return &tridentv1.TridentNode{ObjectMeta: m} }},
		{"tridentstorageclasses", func(m metav1.ObjectMeta) runtime.Object {
			return &tridentv1.TridentStorageClass{ObjectMeta: m}
		}},
		{"tridenttransactions", func(m metav1.ObjectMeta) runtime.Object {
			return &tridentv1.TridentTransaction{ObjectMeta: m}
		}},
		{"tridentversions", func(m metav1.ObjectMeta) runtime.Object { return &tridentv1.TridentVersion{ObjectMeta: m} }},
		{"tridentvolumes", func(m metav1.ObjectMeta) runtime.Object { return &tridentv1.TridentVolume{ObjectMeta: m} }},
		{"tridentvolumepublications", func(m metav1.ObjectMeta) runtime.Object {
			return &tridentv1.TridentVolumePublication{ObjectMeta: m}
		}},
		{"tridentsnapshots", func(m metav1.ObjectMeta) runtime.Object {
			return &tridentv1.TridentSnapshot{ObjectMeta: m}
		}},
		{"tridentmirrorrelationships", func(m metav1.ObjectMeta) runtime.Object {
			return &tridentv1.TridentMirrorRelationship{ObjectMeta: m}
		}},
		{"tridentsnapshotinfos", func(m metav1.ObjectMeta) runtime.Object {
			return &tridentv1.TridentSnapshotInfo{ObjectMeta: m}
		}},
		{"tridentnoderemediations", func(m metav1.ObjectMeta) runtime.Object {
			return &tridentv1.TridentNodeRemediation{ObjectMeta: m}
		}},
	}
}

// countActions returns how many actions with verb on resource the fake clientset recorded.
func countActions(client *Clientset, verb, resource string) int {
	count := 0
	for _, action := range client.Actions() {
		if action.GetVerb() == verb && action.GetResource().Resource == resource {
			count++
		}
	}
	return count
}

// TestRemoveFinalizers_PerKind pins, for every Trident CR kind, that removeFinalizers drops the Trident finalizer
// from a CR being deleted (so the API server can delete it) or when forced, leaves a live CR and a CR without
// the finalizer untouched, and returns the error when the update fails.
func TestRemoveFinalizers_PerKind(t *testing.T) {
	const (
		crNamespace = "trident"
		crName      = "cr-with-finalizer"
	)
	updateFailed := fmt.Errorf("etcd unavailable")

	type scenario struct {
		name          string
		deleting      bool
		force         bool
		finalizers    []string
		failUpdate    bool
		wantUpdates   int
		wantGone      bool
		wantFinalizer bool
		assertErr     assert.ErrorAssertionFunc
	}
	scenarios := []scenario{
		{
			name: "deleting CR loses its finalizer and is deleted", deleting: true,
			finalizers: []string{tridentv1.TridentFinalizerName}, wantUpdates: 1, wantGone: true, assertErr: assert.NoError,
		},
		{
			name: "forced removal on a live CR drops the finalizer", force: true,
			finalizers: []string{tridentv1.TridentFinalizerName}, wantUpdates: 1, assertErr: assert.NoError,
		},
		{
			name:       "live CR keeps its finalizer",
			finalizers: []string{tridentv1.TridentFinalizerName}, wantFinalizer: true, assertErr: assert.NoError,
		},
		{
			name: "forced removal without a Trident finalizer makes no update", force: true,
			finalizers: []string{"example.com/other"}, assertErr: assert.NoError,
		},
		{
			name: "update failure is returned", deleting: true, failUpdate: true,
			finalizers: []string{tridentv1.TridentFinalizerName}, wantUpdates: 1, wantFinalizer: true,
			assertErr: func(t assert.TestingT, err error, msgAndArgs ...any) bool {
				return assert.ErrorContains(t, err, updateFailed.Error(), msgAndArgs...)
			},
		},
	}

	for _, kind := range finalizerCRKinds() {
		for _, sc := range scenarios {
			t.Run(kind.resource+"/"+sc.name, func(t *testing.T) {
				controller, _, _ := setupBackendConfigTest(t)
				crdClient := controller.crdClientset.(*Clientset)
				gvr := tridentv1.SchemeGroupVersion.WithResource(kind.resource)
				require.NoError(t, crdClient.Tracker().Add(kind.newCR(metav1.ObjectMeta{
					Name: crName, Namespace: crNamespace, Finalizers: sc.finalizers,
				})), "the CR must be seeded")
				if sc.deleting {
					require.NoError(t, crdClient.Tracker().Delete(gvr, crNamespace, crName), "the CR must be marked deleted")
				}
				obj, err := crdClient.Tracker().Get(gvr, crNamespace, crName)
				require.NoError(t, err, "the seeded CR must be readable")
				if sc.failUpdate {
					crdClient.PrependReactor("update", kind.resource, func(ktesting.Action) (bool, runtime.Object, error) {
						return true, nil, updateFailed
					})
				}

				err = controller.removeFinalizers(ctx(), obj, sc.force)

				sc.assertErr(t, err, "removeFinalizers must report the update outcome")
				assert.Equal(t, sc.wantUpdates, countActions(crdClient, "update", kind.resource),
					"the CR must be updated only when it has a Trident finalizer to drop")
				got, err := crdClient.Tracker().Get(gvr, crNamespace, crName)
				if sc.wantGone {
					assert.True(t, k8serrors.IsNotFound(err), "a deleting CR without finalizers must be deleted")
					return
				}
				require.NoError(t, err, "the CR must still exist")
				gotMeta, err := meta.Accessor(got)
				require.NoError(t, err, "the CR must have object metadata")
				assert.Equal(t, sc.wantFinalizer, collection.ContainsString(gotMeta.GetFinalizers(),
					tridentv1.TridentFinalizerName), "the Trident finalizer must be present only when not removed")
			})
		}
	}
}

// TestGetPVCGetter_NilOrchestratorAndNonHelperFrontend pins that getPVCGetter returns nil, without asking for a
// frontend, when there is no orchestrator, and returns nil when the Kubernetes helper name resolves to a plugin
// that is not the Kubernetes controller helper.
func TestGetPVCGetter_NilOrchestratorAndNonHelperFrontend(t *testing.T) {
	reqCtx := context.Background()

	t.Run("nil orchestrator", func(t *testing.T) {
		assert.Nil(t, getPVCGetter(reqCtx, nil), "no orchestrator must yield no PVC getter")
	})

	t.Run("frontend is not the Kubernetes helper", func(t *testing.T) {
		mockCtrl := gomock.NewController(t)
		orchestrator := mockcore.NewMockOrchestrator(mockCtrl)
		orchestrator.EXPECT().GetFrontend(reqCtx, controllerhelpers.KubernetesHelper).
			Return(&fakeNodeReconcilerFrontend{}, nil).Times(1)

		assert.Nil(t, getPVCGetter(reqCtx, orchestrator), "a plugin of another type must not be used as PVC getter")
	})
}

// TestProcessNextTagriWorkItem_QueueEdgeCases pins that processNextTagriWorkItem stops on shutdown, forgets items
// that are not KeyItems or are empty, and rate-limits a TAGRI whose lister lookup failed transiently.
func TestProcessNextTagriWorkItem_QueueEdgeCases(t *testing.T) {
	reqCtx := GenerateRequestContext(context.Background(), "", ContextSourceCRD, WorkflowCRReconcile, LogLayerCRDFrontend)
	tagriItem := KeyItem{
		key: tagriTestKey("tagri-1"), event: EventAdd, ctx: reqCtx, objectType: ObjectTypeTridentAutogrowRequestInternal,
	}
	tagriRetry := tagriItem
	tagriRetry.isRetry = true

	tests := []struct {
		name            string
		item            interface{}
		shutdown        bool
		listerErr       error
		wantResult      bool
		wantForget      []interface{}
		wantRateLimited []interface{}
	}{
		{name: "shut down queue stops the worker", shutdown: true, wantResult: false},
		{name: "item that is not a KeyItem is forgotten", item: "trident/tagri-1", wantResult: true,
			wantForget: []interface{}{"trident/tagri-1"}},
		{name: "empty KeyItem is forgotten", item: KeyItem{}, wantResult: true, wantForget: []interface{}{KeyItem{}}},
		{
			name: "transient lister error is rate limited", item: tagriItem, listerErr: fmt.Errorf("cache not ready"),
			wantResult: true, wantRateLimited: []interface{}{tagriRetry},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			controller, _, _ := setupBackendConfigTest(t)
			if tt.listerErr != nil {
				controller.autogrowRequestInternalLister = tridentlisters.NewTridentAutogrowRequestInternalLister(
					newErrIndexer(tt.listerErr))
			}
			queue := newRecordingWorkqueue(&controller.tagriWorkqueue)
			if tt.shutdown {
				queue.ShutDown()
			} else {
				queue.inner.Add(tt.item)
			}

			assert.Equal(t, tt.wantResult, controller.processNextTagriWorkItem(),
				"the worker must stop only when the queue is shut down")

			assert.Equal(t, tt.wantForget, queue.ForgetCalls, "only invalid items may be forgotten")
			assert.Equal(t, tt.wantRateLimited, queue.AddRateLimitedCalls, "a transient error must be rate limited")
			assert.Empty(t, queue.AddCalls, "no immediate retry may be queued")
			assert.Empty(t, queue.AddAfterCalls, "no delayed retry may be scheduled")
		})
	}
}

// errBackendLister is a TridentBackend lister whose namespaced List fails with err.
type errBackendLister struct {
	tridentlisters.TridentBackendLister
	err error
}

func (l *errBackendLister) TridentBackends(string) tridentlisters.TridentBackendNamespaceLister {
	return &errBackendNamespaceLister{err: l.err}
}

type errBackendNamespaceLister struct {
	tridentlisters.TridentBackendNamespaceLister
	err error
}

func (l *errBackendNamespaceLister) List(labels.Selector) ([]*tridentv1.TridentBackend, error) {
	return nil, l.err
}

// TestProcessNextDataLIFWorkItem pins that processNextDataLIFWorkItem stops on shutdown, forgets items that are
// not backend UUIDs, forgets a backend whose data LIFs reconciled, and rate-limits a backend whose reconcile was
// deferred.
func TestProcessNextDataLIFWorkItem(t *testing.T) {
	const backendUUID = "9c1e-backend-uuid"

	tests := []struct {
		name            string
		item            interface{}
		shutdown        bool
		backends        []*tridentv1.TridentBackend
		backendErr      error
		wantResult      bool
		wantForget      []interface{}
		wantRateLimited []interface{}
	}{
		{name: "shut down queue stops the worker", shutdown: true, wantResult: false},
		{name: "non-string item is forgotten", item: 42, wantResult: true, wantForget: []interface{}{42}},
		{name: "empty backend UUID is forgotten", item: "", wantResult: true, wantForget: []interface{}{""}},
		{
			name: "backend without published data LIFs is forgotten", item: backendUUID,
			backends:   []*tridentv1.TridentBackend{createTestTridentBackend("tbe-1", "trident", backendUUID)},
			wantResult: true, wantForget: []interface{}{backendUUID},
		},
		{
			name: "deferred reconcile is rate limited", item: backendUUID, backendErr: fmt.Errorf("indexer unavailable"),
			wantResult: true, wantRateLimited: []interface{}{backendUUID},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			controller, _, _ := setupBackendConfigTest(t)
			if tt.backendErr != nil {
				controller.backendsLister = &errBackendLister{err: tt.backendErr}
			} else {
				indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc,
					cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
				for _, backend := range tt.backends {
					require.NoError(t, indexer.Add(backend), "the backend must be cached")
				}
				controller.backendsLister = tridentlisters.NewTridentBackendLister(indexer)
			}
			queue := newRecordingWorkqueue(&controller.dataLIFWorkqueue)
			if tt.shutdown {
				queue.ShutDown()
			} else {
				queue.inner.Add(tt.item)
			}

			assert.Equal(t, tt.wantResult, controller.processNextDataLIFWorkItem(),
				"the worker must stop only when the queue is shut down")

			assert.Equal(t, tt.wantForget, queue.ForgetCalls, "only finished or invalid items may be forgotten")
			assert.Equal(t, tt.wantRateLimited, queue.AddRateLimitedCalls, "a deferred backend must be rate limited")
			assert.Empty(t, queue.AddCalls, "no immediate retry may be queued")
		})
	}
}
