// Copyright 2022 NetApp, Inc. All Rights Reserved.

package orchestrator

import (
	"context"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/version"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/workqueue"

	cosicrd "github.com/netapp/trident/cosi/crd"
	. "github.com/netapp/trident/logging"
	mockK8sClient "github.com/netapp/trident/mocks/mock_cli/mock_k8s_client"
	"github.com/netapp/trident/operator/clients"
	"github.com/netapp/trident/operator/controllers/orchestrator/installer"
	netappv1 "github.com/netapp/trident/operator/crd/apis/netapp/v1"
	operatorV1 "github.com/netapp/trident/operator/crd/apis/netapp/v1"
	"github.com/netapp/trident/operator/crd/client/clientset/versioned"
	crdFake "github.com/netapp/trident/operator/crd/client/clientset/versioned/fake"
	"github.com/netapp/trident/utils/errors"
)

const (
	// Test constants for commonly used values
	TestOrchestratorName = "test-orchestrator"
	TestNamespace        = "trident"
	TestTridentCSIName   = "trident-csi"
	TestAPIErrorMessage  = "API error"
)

func TestMain(m *testing.M) {
	// Disable any standard log output
	InitLogOutput(io.Discard)
	os.Exit(m.Run())
}

func TestController_GetName(t *testing.T) {
	controller := &Controller{}
	result := controller.GetName()
	assert.Equal(t, ControllerName, result, "GetName should return correct controller name")
	assert.Equal(t, "Trident Orchestrator", result, "GetName should return expected string")
}

func TestController_Version(t *testing.T) {
	controller := &Controller{}
	result := controller.Version()
	assert.Equal(t, ControllerVersion, result, "Version should return correct controller version")
	assert.Equal(t, "0.1", result, "Version should return expected version string")
}

func TestNewController_NilClients(t *testing.T) {
	t.Run("PanicsWithNilClients", func(t *testing.T) {
		assert.Panics(t, func() {
			NewController(nil)
		}, "NewController should panic with nil clients")
	})

	t.Run("EmptyClientsStruct", func(t *testing.T) {
		assert.Panics(t, func() {
			NewController(&clients.Clients{})
		}, "NewController should panic with empty clients struct due to nil KubeClient")
	})

	t.Run("ClientsWithNilKubeClient", func(t *testing.T) {
		assert.Panics(t, func() {
			NewController(&clients.Clients{KubeClient: nil, Namespace: "test"})
		}, "NewController should panic when KubeClient is nil")
	})
}

func TestController_LifecycleMethods(t *testing.T) {
	t.Run("DeactivateOnUninitializedController", func(t *testing.T) {
		controller := &Controller{}
		assert.Panics(t, func() {
			controller.Deactivate()
		}, "Deactivate should panic on uninitialized controller")
	})
}

func TestController_Activate_Comprehensive(t *testing.T) {
	t.Run("ActivationWithNilStopChan", func(t *testing.T) {
		controller := &Controller{}
		assert.Panics(t, func() {
			controller.Activate()
		}, "Activate should panic with nil stopChan")
	})

	t.Run("ActivationWithNilInformers", func(t *testing.T) {
		controller := &Controller{stopChan: make(chan struct{})}
		assert.Panics(t, func() {
			controller.Activate()
		}, "Activate should panic with nil informers")
	})
}

func TestController_EdgeCases(t *testing.T) {
	t.Run("DoubleDeactivate", func(t *testing.T) {
		controller := &Controller{
			stopChan:  make(chan struct{}),
			workqueue: workqueue.NewNamedRateLimitingQueue(workqueue.DefaultControllerRateLimiter(), "test"),
		}

		err := controller.Deactivate()
		assert.NoError(t, err, "Should not error on first deactivation")

		assert.Panics(t, func() {
			controller.Deactivate()
		}, "Second deactivation should panic")
	})
}

// createTestController creates a minimal controller for testing basic functionality
func createTestController() *Controller {
	// Initialize basic controller fields that don't require Kubernetes connection
	controller := &Controller{}
	controller.workqueue = workqueue.NewRateLimitingQueue(workqueue.DefaultControllerRateLimiter())

	// Initialize Clients field to avoid nil pointer errors
	controller.Clients = &clients.Clients{}

	// Initialize K8SVersion to avoid nil pointer errors in version functions
	controller.K8SVersion = &version.Info{
		Major:      "1",
		Minor:      "20",
		GitVersion: "v1.20.0",
	}

	return controller
}

func TestController_ProcessNextWorkItem(t *testing.T) {
	t.Run("ProcessEmptyWorkqueue", func(t *testing.T) {
		controller := createTestController()
		// Should return false when workqueue is shutdown
		controller.workqueue.ShutDown()
		result := controller.processNextWorkItem()
		assert.False(t, result, "Should return false when workqueue is shutdown")
	})

	t.Run("ProcessInvalidWorkItem", func(t *testing.T) {
		controller := createTestController()

		// Add invalid item (not KeyItem)
		controller.workqueue.Add("invalid-string")

		result := controller.processNextWorkItem()
		assert.True(t, result, "Should return true and handle invalid item gracefully")

		// Verify the invalid item was forgotten
		assert.Equal(t, 0, controller.workqueue.Len(), "Workqueue should be empty after processing invalid item")
	})

	t.Run("WorkqueueBasicOperations", func(t *testing.T) {
		controller := createTestController()

		// Test workqueue operations that don't require reconciliation
		keyItem := KeyItem{
			keyDetails:   "test-key",
			resourceType: ResourceTridentOrchestratorCR,
		}

		// Add item
		controller.workqueue.Add(keyItem)
		assert.Equal(t, 1, controller.workqueue.Len(), "Workqueue should have 1 item")

		// ShutDown workqueue
		controller.workqueue.ShutDown()
		assert.True(t, controller.workqueue.ShuttingDown(), "Workqueue should be shutting down")
	})

	t.Run("successful reconcile forgets the key", func(t *testing.T) {
		c, _, mockK8SClient, _ := newServerBackedController(t)
		mockK8SClient.EXPECT().GetDeploymentsByLabel(installer.TridentCSILabel, true).
			Return([]appsv1.Deployment{}, nil).Times(1)
		key := KeyItem{keyDetails: "torc", resourceType: ResourceTridentOrchestratorCR}
		c.workqueue.AddRateLimited(key)
		require.Equal(t, 1, c.workqueue.NumRequeues(key), "the key must start out rate-limited")

		assert.True(t, c.processNextWorkItem(), "a processed item must keep the worker running")
		assert.Zero(t, c.workqueue.NumRequeues(key), "a successful reconcile must forget the key's requeues")
	})

	t.Run("failed reconcile requeues with rate limiting", func(t *testing.T) {
		c, srv, _, _ := newServerBackedController(t)
		srv.fail(http.MethodGet, torcCollection, http.StatusInternalServerError)
		key := KeyItem{keyDetails: "torc", resourceType: ResourceTridentOrchestratorCR}
		c.workqueue.Add(key)

		assert.True(t, c.processNextWorkItem(), "a processed item must keep the worker running")
		assert.Equal(t, 1, c.workqueue.NumRequeues(key), "a failed reconcile must requeue the key rate-limited")
	})
}

func TestController_RunWorker(t *testing.T) {
	t.Run("RunWorkerWithEmptyQueue", func(t *testing.T) {
		controller := createTestController()

		// Shutdown the workqueue immediately
		controller.workqueue.ShutDown()

		// This should exit immediately without processing anything
		controller.runWorker()

		// If we get here, runWorker handled the empty/shutdown queue correctly
		assert.True(t, true, "runWorker completed without panicking on empty queue")
	})

	t.Run("RunWorkerBasicLoop", func(t *testing.T) {
		controller := createTestController()

		// Add an invalid item that will be forgotten quickly
		controller.workqueue.Add("invalid-item")

		// Shutdown after a moment
		go func() {
			time.Sleep(10 * time.Millisecond)
			controller.workqueue.ShutDown()
		}()

		// This should process the invalid item and then stop
		controller.runWorker()

		assert.True(t, true, "runWorker completed successfully")
	})
}

func TestController_AddOrchestrator(t *testing.T) {
	mockCR := &netappv1.TridentOrchestrator{}
	mockCR.Name = TestOrchestratorName
	mockCR.Namespace = TestNamespace

	controller := createTestController()
	controller.addOrchestrator(mockCR)
	assert.Equal(t, 1, controller.workqueue.Len())

	obj, shutdown := controller.workqueue.Get()
	assert.False(t, shutdown)
	if keyItem, ok := obj.(KeyItem); ok {
		assert.Equal(t, ResourceTridentOrchestratorCR, keyItem.resourceType)
		assert.Contains(t, keyItem.keyDetails, TestOrchestratorName)
	}

	// Test invalid object type
	controller.addOrchestrator("invalid-object")
	assert.Equal(t, 0, controller.workqueue.Len())
}

func TestController_UpdateOrchestrator(t *testing.T) {
	oldCR := &netappv1.TridentOrchestrator{}
	oldCR.Name = TestOrchestratorName
	oldCR.Namespace = TestNamespace

	newCR := &netappv1.TridentOrchestrator{}
	newCR.Name = TestOrchestratorName
	newCR.Namespace = TestNamespace

	controller := createTestController()
	controller.updateOrchestrator(oldCR, newCR)
	assert.Equal(t, 1, controller.workqueue.Len())

	// Test with deletion timestamp
	deletingCR := &netappv1.TridentOrchestrator{}
	deletingCR.Name = TestOrchestratorName
	deletingCR.Namespace = TestNamespace
	deletingCR.ObjectMeta.DeletionTimestamp = &metav1.Time{Time: time.Now()}

	controller.updateOrchestrator(oldCR, deletingCR)
	assert.Equal(t, 1, controller.workqueue.Len()) // No additional item

	// Test with invalid old object
	controller.updateOrchestrator("invalid-old-object", newCR)
	assert.Equal(t, 1, controller.workqueue.Len())

	// Test with invalid new object
	controller.updateOrchestrator(oldCR, "invalid-new-object")
	assert.Equal(t, 1, controller.workqueue.Len())
}

func TestController_DeleteOrchestrator(t *testing.T) {
	mockCR := &netappv1.TridentOrchestrator{}
	mockCR.Name = TestOrchestratorName
	mockCR.Namespace = TestNamespace

	controller := createTestController()
	controller.deleteOrchestrator(mockCR)
	assert.Equal(t, 1, controller.workqueue.Len())

	obj, shutdown := controller.workqueue.Get()
	assert.False(t, shutdown)
	if keyItem, ok := obj.(KeyItem); ok {
		assert.Equal(t, ResourceTridentOrchestratorCR, keyItem.resourceType)
		assert.Contains(t, keyItem.keyDetails, TestOrchestratorName)
	}

	// Test invalid object type
	controller.deleteOrchestrator("invalid-object")
	assert.Equal(t, 0, controller.workqueue.Len())
}

// Phase 4: Test deployment event handlers
func TestController_DeploymentAddedOrDeleted(t *testing.T) {
	// Create a mock deployment
	deployment := &appsv1.Deployment{}
	deployment.Name = TestTridentCSIName
	deployment.Namespace = TestNamespace

	t.Run("DeploymentAddedOrDeletedValidDeployment", func(t *testing.T) {
		controller := createTestController()
		initialQueueLength := controller.workqueue.Len()

		// Call deploymentAddedOrDeleted
		controller.deploymentAddedOrDeleted(deployment)

		// Verify item was added to workqueue
		assert.Equal(t, initialQueueLength+1, controller.workqueue.Len(), "Workqueue should have one more item")

		// Get the item and verify
		obj, shutdown := controller.workqueue.Get()
		assert.False(t, shutdown, "Workqueue should not be shutdown")

		if keyItem, ok := obj.(KeyItem); ok {
			assert.Equal(t, ResourceDeployment, keyItem.resourceType, "Resource type should be Deployment")
			assert.Contains(t, keyItem.keyDetails, TestTridentCSIName, "Key should contain deployment name")
		} else {
			t.Errorf("Expected KeyItem, got %T", obj)
		}
	})

	t.Run("DeploymentAddedOrDeletedInvalidObject", func(t *testing.T) {
		controller := createTestController()
		initialQueueLength := controller.workqueue.Len()

		// Try with an invalid object
		controller.deploymentAddedOrDeleted("invalid-deployment")

		// Workqueue length should remain the same
		assert.Equal(t, initialQueueLength, controller.workqueue.Len(), "Workqueue should not change for invalid object")
	})
}

func TestController_DeploymentUpdated(t *testing.T) {
	// Create mock deployments with different resource versions AND meaningful differences
	oldDeployment := &appsv1.Deployment{}
	oldDeployment.Name = TestTridentCSIName
	oldDeployment.Namespace = TestNamespace
	oldDeployment.ResourceVersion = "1"
	oldDeployment.Spec.Replicas = &[]int32{1}[0] // 1 replica initially

	newDeployment := &appsv1.Deployment{}
	newDeployment.Name = TestTridentCSIName
	newDeployment.Namespace = TestNamespace
	newDeployment.ResourceVersion = "2"          // Different resource version to trigger update
	newDeployment.Spec.Replicas = &[]int32{2}[0] // 2 replicas - meaningful difference

	t.Run("DeploymentUpdatedValidDeployments", func(t *testing.T) {
		controller := createTestController()
		initialQueueLength := controller.workqueue.Len()

		// Call deploymentUpdated
		controller.deploymentUpdated(oldDeployment, newDeployment)

		// Verify item was added to workqueue
		assert.Equal(t, initialQueueLength+1, controller.workqueue.Len(), "Workqueue should have one more item")

		// Get the item and verify
		obj, shutdown := controller.workqueue.Get()
		assert.False(t, shutdown, "Workqueue should not be shutdown")

		if keyItem, ok := obj.(KeyItem); ok {
			assert.Equal(t, ResourceDeployment, keyItem.resourceType, "Resource type should be Deployment")
			assert.Contains(t, keyItem.keyDetails, TestTridentCSIName, "Key should contain deployment name")
		} else {
			t.Errorf("Expected KeyItem, got %T", obj)
		}
	})

	t.Run("DeploymentUpdatedSameResourceVersion", func(t *testing.T) {
		controller := createTestController()
		initialQueueLength := controller.workqueue.Len()

		// Create deployments with same resource version
		sameDeplOld := &appsv1.Deployment{}
		sameDeplOld.Name = TestTridentCSIName
		sameDeplOld.Namespace = TestNamespace
		sameDeplOld.ResourceVersion = "1"

		sameDeplNew := &appsv1.Deployment{}
		sameDeplNew.Name = TestTridentCSIName
		sameDeplNew.Namespace = TestNamespace
		sameDeplNew.ResourceVersion = "1" // Same resource version should be ignored

		// Call deploymentUpdated
		controller.deploymentUpdated(sameDeplOld, sameDeplNew)

		// Workqueue should remain unchanged due to same resource version check
		assert.Equal(t, initialQueueLength, controller.workqueue.Len(), "Workqueue should not change for same resource version")
	})

	t.Run("DeploymentUpdatedNoMeaningfulChange", func(t *testing.T) {
		controller := createTestController()
		initialQueueLength := controller.workqueue.Len()

		// Create deployments that differ only in resource version (no meaningful change)
		noDiffOld := &appsv1.Deployment{}
		noDiffOld.Name = TestTridentCSIName
		noDiffOld.Namespace = TestNamespace
		noDiffOld.ResourceVersion = "1"

		noDiffNew := &appsv1.Deployment{}
		noDiffNew.Name = TestTridentCSIName
		noDiffNew.Namespace = TestNamespace
		noDiffNew.ResourceVersion = "2" // Different RV but otherwise identical

		// Call deploymentUpdated
		controller.deploymentUpdated(noDiffOld, noDiffNew)

		// Should be ignored due to no meaningful changes after normalization
		assert.Equal(t, initialQueueLength, controller.workqueue.Len(), "Workqueue should not change for no meaningful differences")
	})

	t.Run("DeploymentUpdatedMatchExpressionReorderOnly", func(t *testing.T) {
		controller := createTestController()
		initialQueueLength := controller.workqueue.Len()

		oldDeployment := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
			Name: TestTridentCSIName, Namespace: TestNamespace, ResourceVersion: "1",
		}}
		oldDeployment.Spec.Template.Spec.Affinity = testNodeAffinity(
			nodeSelectorRequirement("tier", "storage"),
			nodeSelectorRequirement("nodetype", "worker"),
		)
		newDeployment := oldDeployment.DeepCopy()
		newDeployment.ResourceVersion = "2"
		newDeployment.Spec.Template.Spec.Affinity = testNodeAffinity(
			nodeSelectorRequirement("nodetype", "worker"),
			nodeSelectorRequirement("tier", "storage"),
		)

		controller.deploymentUpdated(oldDeployment, newDeployment)

		assert.Equal(t, initialQueueLength, controller.workqueue.Len(), "Workqueue should not change for order-only node affinity update")
	})
}

// Phase 5: Test daemonset event handlers
func TestController_DaemonsetAddedOrDeleted(t *testing.T) {
	// Create a daemonset with valid Trident-related name
	daemonset := &appsv1.DaemonSet{}
	daemonset.Name = TestTridentCSIName
	daemonset.Namespace = TestNamespace

	t.Run("DaemonsetAddedOrDeletedValidDaemonset", func(t *testing.T) {
		controller := createTestController()
		initialQueueLength := controller.workqueue.Len()

		// Call daemonsetAddedOrDeleted
		controller.daemonsetAddedOrDeleted(daemonset)

		// Verify item was added to workqueue
		assert.Equal(t, initialQueueLength+1, controller.workqueue.Len(), "Workqueue should have one more item")

		// Get the item and verify
		obj, shutdown := controller.workqueue.Get()
		assert.False(t, shutdown, "Workqueue should not be shutdown")

		if keyItem, ok := obj.(KeyItem); ok {
			assert.Equal(t, ResourceDaemonSet, keyItem.resourceType, "Resource type should be DaemonSet")
			assert.Contains(t, keyItem.keyDetails, TestTridentCSIName, "Key should contain daemonset name")
		} else {
			t.Errorf("Expected KeyItem, got %T", obj)
		}
	})

	t.Run("DaemonsetAddedOrDeletedInvalidObject", func(t *testing.T) {
		controller := createTestController()
		initialQueueLength := controller.workqueue.Len()

		// Try with an invalid object
		controller.daemonsetAddedOrDeleted("invalid-daemonset")

		// Workqueue length should remain the same since invalid object causes error
		assert.Equal(t, initialQueueLength, controller.workqueue.Len(), "Workqueue should not change for invalid object")
	})
}

func TestController_DaemonsetUpdated(t *testing.T) {
	// Create daemonsets with different resource versions AND a meaningful difference
	oldDaemonset := &appsv1.DaemonSet{}
	oldDaemonset.Name = TestTridentCSIName
	oldDaemonset.Namespace = TestNamespace
	oldDaemonset.ResourceVersion = "1"
	oldDaemonset.Spec.Template.Labels = map[string]string{"app": "old"}

	newDaemonset := &appsv1.DaemonSet{}
	newDaemonset.Name = TestTridentCSIName
	newDaemonset.Namespace = TestNamespace
	newDaemonset.ResourceVersion = "2"
	newDaemonset.Spec.Template.Labels = map[string]string{"app": "new"}

	t.Run("DaemonsetUpdatedValidDaemonsets", func(t *testing.T) {
		controller := createTestController()
		initialQueueLength := controller.workqueue.Len()

		// Call daemonsetUpdated
		controller.daemonsetUpdated(oldDaemonset, newDaemonset)

		// Verify item was added to workqueue
		assert.Equal(t, initialQueueLength+1, controller.workqueue.Len(), "Workqueue should have one more item")

		// Get the item and verify
		obj, shutdown := controller.workqueue.Get()
		assert.False(t, shutdown, "Workqueue should not be shutdown")

		if keyItem, ok := obj.(KeyItem); ok {
			assert.Equal(t, ResourceDaemonSet, keyItem.resourceType, "Resource type should be DaemonSet")
			assert.Contains(t, keyItem.keyDetails, TestTridentCSIName, "Key should contain daemonset name")
		} else {
			t.Errorf("Expected KeyItem, got %T", obj)
		}
	})

	t.Run("DaemonsetUpdatedSameResourceVersion", func(t *testing.T) {
		controller := createTestController()
		initialQueueLength := controller.workqueue.Len()

		sameDSOld := &appsv1.DaemonSet{}
		sameDSOld.Name = TestTridentCSIName
		sameDSOld.Namespace = TestNamespace
		sameDSOld.ResourceVersion = "1"

		sameDSNew := &appsv1.DaemonSet{}
		sameDSNew.Name = TestTridentCSIName
		sameDSNew.Namespace = TestNamespace
		sameDSNew.ResourceVersion = "1" // Same resource version should be ignored

		controller.daemonsetUpdated(sameDSOld, sameDSNew)

		assert.Equal(t, initialQueueLength, controller.workqueue.Len(), "Workqueue should not change for same resource version")
	})

	t.Run("DaemonsetUpdatedNoMeaningfulChange", func(t *testing.T) {
		controller := createTestController()
		initialQueueLength := controller.workqueue.Len()

		noDiffOld := &appsv1.DaemonSet{}
		noDiffOld.Name = TestTridentCSIName
		noDiffOld.Namespace = TestNamespace
		noDiffOld.ResourceVersion = "1"

		noDiffNew := &appsv1.DaemonSet{}
		noDiffNew.Name = TestTridentCSIName
		noDiffNew.Namespace = TestNamespace
		noDiffNew.ResourceVersion = "2" // Different RV but otherwise identical

		controller.daemonsetUpdated(noDiffOld, noDiffNew)

		assert.Equal(t, initialQueueLength, controller.workqueue.Len(), "Workqueue should not change for no meaningful differences")
	})

	t.Run("DaemonsetUpdatedMatchExpressionReorderOnly", func(t *testing.T) {
		controller := createTestController()
		initialQueueLength := controller.workqueue.Len()

		oldDaemonSet := &appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{
			Name: TestTridentCSIName, Namespace: TestNamespace, ResourceVersion: "1", Generation: 1,
		}}
		oldDaemonSet.Spec.Template.Spec.Affinity = testNodeAffinity(
			nodeSelectorRequirement("tier", "storage"),
			nodeSelectorRequirement("nodetype", "worker"),
		)
		newDaemonSet := oldDaemonSet.DeepCopy()
		newDaemonSet.ResourceVersion = "2"
		newDaemonSet.Generation = 2
		newDaemonSet.Spec.Template.Spec.Affinity = testNodeAffinity(
			nodeSelectorRequirement("nodetype", "worker"),
			nodeSelectorRequirement("tier", "storage"),
		)

		controller.daemonsetUpdated(oldDaemonSet, newDaemonSet)

		assert.Equal(t, initialQueueLength, controller.workqueue.Len(), "Workqueue should not change for order-only node affinity update")
	})

	t.Run("DaemonsetUpdatedInvalidNewDaemonset", func(t *testing.T) {
		controller := createTestController()
		initialQueueLength := controller.workqueue.Len()

		// Try with invalid new daemonset
		controller.daemonsetUpdated(oldDaemonset, "invalid-daemonset")

		// Workqueue should remain unchanged since invalid object causes error
		assert.Equal(t, initialQueueLength, controller.workqueue.Len(), "Workqueue should not change for invalid new object")
	})
}

// testNodeAffinity builds a node affinity with a single node selector term made of the given
// requirements, for exercising order-insensitive comparison in the informer update handlers.
func testNodeAffinity(requirements ...corev1.NodeSelectorRequirement) *corev1.Affinity {
	return &corev1.Affinity{
		NodeAffinity: &corev1.NodeAffinity{
			RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
				NodeSelectorTerms: []corev1.NodeSelectorTerm{{MatchExpressions: requirements}},
			},
		},
	}
}

func nodeSelectorRequirement(key string, values ...string) corev1.NodeSelectorRequirement {
	return corev1.NodeSelectorRequirement{Key: key, Operator: corev1.NodeSelectorOpIn, Values: values}
}

// createMockController creates a fully mocked controller for testing complex functions
func createMockController(t *testing.T, ctrl *gomock.Controller) (*Controller, *mockK8sClient.MockKubernetesClient, *crdFake.Clientset, *fake.Clientset) {
	mockK8SClient := mockK8sClient.NewMockKubernetesClient(ctrl)
	fakeCRDClient := crdFake.NewSimpleClientset()
	fakeKubeClient := fake.NewSimpleClientset()

	// Create controller with mocked clients
	clientsStruct := &clients.Clients{
		K8SClient: mockK8SClient,
		K8SVersion: &version.Info{
			Major:      "1",
			Minor:      "20",
			GitVersion: "v1.20.0",
		},
		Namespace: TestNamespace,
	}

	controller := &Controller{
		Clients:   clientsStruct,
		stopChan:  make(chan struct{}),
		workqueue: workqueue.NewRateLimitingQueue(workqueue.DefaultControllerRateLimiter()),
		mutex:     &sync.Mutex{},
	}

	return controller, mockK8SClient, fakeCRDClient, fakeKubeClient
}

func TestController_DoesCRDExist_WithMocking(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	controller, mockK8SClient, _, _ := createMockController(t, ctrl)

	t.Run("CRDExistsTrue", func(t *testing.T) {
		mockK8SClient.EXPECT().
			CheckCRDExists("tridentorchestrators.trident.netapp.io").
			Return(true, nil)

		exists, err := controller.doesCRDExist("tridentorchestrators.trident.netapp.io")
		assert.NoError(t, err, "Should not error when checking existing CRD")
		assert.True(t, exists, "CRD should exist when mock returns true")
	})

	t.Run("CRDExistsFalse", func(t *testing.T) {
		mockK8SClient.EXPECT().
			CheckCRDExists("nonexistent.crd.io").
			Return(false, nil)

		exists, err := controller.doesCRDExist("nonexistent.crd.io")
		assert.NoError(t, err, "Should not error when checking non-existent CRD")
		assert.False(t, exists, "CRD should not exist when mock returns false")
	})

	t.Run("CRDCheckError", func(t *testing.T) {
		mockK8SClient.EXPECT().
			CheckCRDExists("error.crd.io").
			Return(false, stderrors.New("API server error"))

		exists, err := controller.doesCRDExist("error.crd.io")
		assert.Error(t, err, "Should return error when CRD check fails")
		assert.False(t, exists)
		assert.Contains(t, err.Error(), "API server error")
	})
}

func TestController_RemoveNonTorcBasedCSIInstallation(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	controller, mockK8SClient, _, _ := createMockController(t, ctrl)

	// Create a test TridentOrchestrator CR
	tridentCR := &netappv1.TridentOrchestrator{
		ObjectMeta: metav1.ObjectMeta{
			Name:      TestOrchestratorName,
			Namespace: TestNamespace,
		},
	}

	t.Run("NoCSIInstallationFound", func(t *testing.T) {
		// Mock isCSITridentInstalled to return false (no installation found)
		mockK8SClient.EXPECT().
			CheckDeploymentExistsByLabel("app=controller.csi.trident.netapp.io", true).
			Return(false, "", nil)

		// Call the function - should not need to uninstall anything
		err := controller.removeNonTorcBasedCSIInstallation(tridentCR)
		// Should succeed because no uninstallation is required
		assert.NoError(t, err, "Should not error when no CSI installation found")
	})

	t.Run("CSIInstallationCheckError", func(t *testing.T) {
		// Mock isCSITridentInstalled to return an error
		mockK8SClient.EXPECT().
			CheckDeploymentExistsByLabel("app=controller.csi.trident.netapp.io", true).
			Return(false, "", stderrors.New(TestAPIErrorMessage))

		// Call the function - should return wrapped error
		err := controller.removeNonTorcBasedCSIInstallation(tridentCR)
		assert.Error(t, err, "Should return error when CSI installation check fails")
		assert.Contains(t, err.Error(), "reconcile failed")
	})
}

func TestController_IsCSITridentInstalled(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	controller, mockK8SClient, _, _ := createMockController(t, ctrl)

	t.Run("TridentInstalledTrue", func(t *testing.T) {
		mockK8SClient.EXPECT().
			CheckDeploymentExistsByLabel("app=controller.csi.trident.netapp.io", true).
			Return(true, TestTridentCSIName, nil)

		installed, namespace, err := controller.isCSITridentInstalled()
		assert.NoError(t, err, "Should not error when checking Trident installation")
		assert.True(t, installed, "Trident should be installed when mock returns true")
		assert.Equal(t, TestTridentCSIName, namespace, "Should return correct namespace when Trident is installed")
	})

	t.Run("TridentInstalledFalse", func(t *testing.T) {
		mockK8SClient.EXPECT().
			CheckDeploymentExistsByLabel("app=controller.csi.trident.netapp.io", true).
			Return(false, "", nil)

		installed, namespace, err := controller.isCSITridentInstalled()
		assert.NoError(t, err, "Should not error when Trident is not installed")
		assert.False(t, installed, "Trident should not be installed when mock returns false")
		assert.Empty(t, namespace, "Namespace should be empty when Trident is not installed")
	})

	t.Run("TridentInstallationCheckError", func(t *testing.T) {
		mockK8SClient.EXPECT().
			CheckDeploymentExistsByLabel("app=controller.csi.trident.netapp.io", true).
			Return(false, "", stderrors.New(TestAPIErrorMessage))

		installed, namespace, err := controller.isCSITridentInstalled()
		assert.Error(t, err, "Should return error when deployment check fails")
		assert.False(t, installed)
		assert.Empty(t, namespace)
	})
}

func TestController_ResourceTypeToK8sKind_WithMocking(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	controller, _, _, _ := createMockController(t, ctrl)

	testCases := []struct {
		resourceType ResourceType
		expectedKind string
	}{
		{ResourceTridentOrchestratorCR, "Trident Orchestrator CR"},
		{ResourceDeployment, "deployment"},
		{ResourceDaemonSet, "daemonset"},
		{ResourceType("invalid"), "invalid object"},
	}

	for _, tc := range testCases {
		t.Run(string(tc.resourceType), func(t *testing.T) {
			kind := controller.resourceTypeToK8sKind(tc.resourceType)
			assert.Equal(t, tc.expectedKind, kind)
		})
	}
}

func TestController_TridentUpgradeNeeded(t *testing.T) {
	controller := createTestController()

	// Test with empty version string (should return false immediately)
	result := controller.tridentUpgradeNeeded("")
	assert.False(t, result, "Should return false for empty version")

	// Test with same version (should return false)
	result = controller.tridentUpgradeNeeded("v1.20.0")
	assert.False(t, result, "Should return false for same version")

	// Test with different version (should return true)
	result = controller.tridentUpgradeNeeded("v1.19.0")
	assert.True(t, result, "Should return true for different version")
}

func TestController_Wipeout(t *testing.T) {
	controller := createTestController()

	// Test with empty wipeout list - should return immediately
	mockCR := netappv1.TridentOrchestrator{}
	mockCR.Name = TestOrchestratorName
	mockCR.Namespace = TestNamespace
	// Spec.Wipeout is empty by default

	deletedCRDs, err := controller.wipeout(mockCR)
	assert.NoError(t, err, "Should not return error for empty wipeout list")
	assert.False(t, deletedCRDs, "Should return false when no CRDs deleted")

	// Test with wipeout list containing invalid entry
	mockCR.Spec.Wipeout = []string{"invalid-entry"}
	deletedCRDs, err = controller.wipeout(mockCR)
	assert.NoError(t, err, "Should not return error for invalid wipeout entry")
	assert.False(t, deletedCRDs, "Should return false when no CRDs deleted")
}

func TestController_MatchDeploymentControllingCR(t *testing.T) {
	controller := createTestController()

	// Create a test deployment
	deployment := appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      TestTridentCSIName,
			Namespace: TestNamespace,
			UID:       "deployment-uid-123",
		},
	}

	t.Run("NoControllingCR", func(t *testing.T) {
		// Create CRs that don't control the deployment
		cr1 := &netappv1.TridentOrchestrator{
			ObjectMeta: metav1.ObjectMeta{
				Name: "trident-1",
				UID:  "cr-uid-1",
			},
		}
		cr2 := &netappv1.TridentOrchestrator{
			ObjectMeta: metav1.ObjectMeta{
				Name: "trident-2",
				UID:  "cr-uid-2",
			},
		}

		tridentCRs := []*netappv1.TridentOrchestrator{cr1, cr2}

		result, err := controller.matchDeploymentControllingCR(tridentCRs, deployment)
		assert.NoError(t, err, "Should not error when no controlling CR found")
		assert.Nil(t, result, "Should return nil when no controlling CR found")
	})

	t.Run("WithControllingCR", func(t *testing.T) {
		// Create a CR that controls the deployment
		controllingCR := &netappv1.TridentOrchestrator{
			ObjectMeta: metav1.ObjectMeta{
				Name: "controlling-trident",
				UID:  "controlling-cr-uid",
			},
		}

		// Set up the deployment to be controlled by this CR
		deployment.ObjectMeta.OwnerReferences = []metav1.OwnerReference{
			{
				APIVersion: "trident.netapp.io/v1",
				Kind:       "TridentOrchestrator",
				Name:       controllingCR.Name,
				UID:        controllingCR.UID,
				Controller: new(true),
			},
		}

		// Create other non-controlling CRs
		nonControllingCR := &netappv1.TridentOrchestrator{
			ObjectMeta: metav1.ObjectMeta{
				Name: "non-controlling-trident",
				UID:  "non-controlling-cr-uid",
			},
		}

		tridentCRs := []*netappv1.TridentOrchestrator{nonControllingCR, controllingCR}

		result, err := controller.matchDeploymentControllingCR(tridentCRs, deployment)
		assert.NoError(t, err, "Should not error when controlling CR found")
		assert.NotNil(t, result, "Should return controlling CR")
		assert.Equal(t, "controlling-trident", result.Name, "Should return the correct controlling CR")
		assert.Equal(t, controllingCR.UID, result.UID, "Should return CR with correct UID")
	})

	t.Run("EmptyCRList", func(t *testing.T) {
		var emptyCRs []*netappv1.TridentOrchestrator

		result, err := controller.matchDeploymentControllingCR(emptyCRs, deployment)
		assert.NoError(t, err, "Should not error with empty CR list")
		assert.Nil(t, result, "Should return nil with empty CR list")
	})

	t.Run("MultipleNonControllingCRs", func(t *testing.T) {
		// Create multiple CRs, none of which control the deployment
		crs := make([]*netappv1.TridentOrchestrator, 5)
		for i := 0; i < 5; i++ {
			crs[i] = &netappv1.TridentOrchestrator{
				ObjectMeta: metav1.ObjectMeta{
					Name: fmt.Sprintf("trident-%d", i),
					UID:  types.UID(fmt.Sprintf("cr-uid-%d", i)),
				},
			}
		}

		// Clear owner references to ensure no control relationship
		deployment.ObjectMeta.OwnerReferences = nil

		result, err := controller.matchDeploymentControllingCR(crs, deployment)
		assert.NoError(t, err, "Should not error with multiple non-controlling CRs")
		assert.Nil(t, result, "Should return nil when no CR controls deployment")
	})
}

func TestController_GetCRDBasedCSIDeployments(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	controller, mockK8SClient, _, _ := createMockController(t, ctrl)

	t.Run("GetCRDBasedCSIDeploymentsNoDeployments", func(t *testing.T) {
		// Mock GetDeploymentsByLabel to return no deployments
		mockK8SClient.EXPECT().
			GetDeploymentsByLabel("app=controller.csi.trident.netapp.io", true).
			Return([]appsv1.Deployment{}, nil)

		deployments, namespace, err := controller.getCRDBasedCSIDeployments("TridentOrchestrator")
		assert.NoError(t, err, "Should not error when no deployments found")
		assert.Empty(t, deployments, "Should return empty deployment list")
		assert.Empty(t, namespace, "Should return empty namespace")
	})

	t.Run("GetCRDBasedCSIDeploymentsWithError", func(t *testing.T) {
		// Mock GetDeploymentsByLabel to return an error
		mockK8SClient.EXPECT().
			GetDeploymentsByLabel("app=controller.csi.trident.netapp.io", true).
			Return([]appsv1.Deployment{}, stderrors.New(TestAPIErrorMessage))

		deployments, namespace, err := controller.getCRDBasedCSIDeployments("TridentOrchestrator")
		assert.Error(t, err, "Should return error when API call fails")
		assert.Empty(t, deployments, "Should return empty deployment list on error")
		assert.Empty(t, namespace, "Should return empty namespace on error")
		assert.Contains(t, err.Error(), "unable to get list of deployments", "Error should contain expected message")
	})

	t.Run("GetCRDBasedCSIDeploymentsWithValidDeployment", func(t *testing.T) {
		// Create a deployment with proper owner reference
		deployment := appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Name:      TestTridentCSIName,
				Namespace: TestNamespace,
				OwnerReferences: []metav1.OwnerReference{
					{
						Kind: "TridentOrchestrator",
						Name: TestOrchestratorName,
					},
				},
			},
		}

		mockK8SClient.EXPECT().
			GetDeploymentsByLabel("app=controller.csi.trident.netapp.io", true).
			Return([]appsv1.Deployment{deployment}, nil)

		deployments, namespace, err := controller.getCRDBasedCSIDeployments("TridentOrchestrator")
		assert.NoError(t, err, "Should not error with valid deployment")
		assert.Len(t, deployments, 1, "Should return one deployment")
		assert.Equal(t, TestNamespace, namespace, "Should return correct namespace")
		assert.Equal(t, TestTridentCSIName, deployments[0].Name, "Should return correct deployment name")
	})

	t.Run("GetCRDBasedCSIDeploymentsWithMultipleDeployments", func(t *testing.T) {
		// Create multiple deployments with proper owner references
		// Note: The function has a break statement, so it only processes the first matching deployment
		deployment1 := appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "trident-csi-1",
				Namespace: TestNamespace,
				OwnerReferences: []metav1.OwnerReference{
					{
						Kind: "TridentOrchestrator",
						Name: "test-orchestrator-1",
					},
				},
			},
		}
		deployment2 := appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "trident-csi-2",
				Namespace: "trident2",
				OwnerReferences: []metav1.OwnerReference{
					{
						Kind: "TridentOrchestrator",
						Name: "test-orchestrator-2",
					},
				},
			},
		}

		mockK8SClient.EXPECT().
			GetDeploymentsByLabel("app=controller.csi.trident.netapp.io", true).
			Return([]appsv1.Deployment{deployment1, deployment2}, nil)

		deployments, namespace, err := controller.getCRDBasedCSIDeployments("TridentOrchestrator")
		assert.NoError(t, err, "Should not error with multiple deployments")
		// The function breaks after finding the first match, so we get only 1 deployment
		assert.Len(t, deployments, 1, "Should return one deployment due to break statement")
		assert.Equal(t, TestNamespace, namespace, "Should return first deployment's namespace")
	})

	t.Run("GetCRDBasedCSIDeploymentsWithNonMatchingOwner", func(t *testing.T) {
		// Create a deployment with non-matching owner reference
		deployment := appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Name:      TestTridentCSIName,
				Namespace: TestNamespace,
				OwnerReferences: []metav1.OwnerReference{
					{
						Kind: "SomeOtherKind",
						Name: TestOrchestratorName,
					},
				},
			},
		}

		mockK8SClient.EXPECT().
			GetDeploymentsByLabel("app=controller.csi.trident.netapp.io", true).
			Return([]appsv1.Deployment{deployment}, nil)

		deployments, namespace, err := controller.getCRDBasedCSIDeployments("TridentOrchestrator")
		assert.NoError(t, err, "Should not error with non-matching owner")
		assert.Empty(t, deployments, "Should return empty deployment list for non-matching owner")
		assert.Empty(t, namespace, "Should return empty namespace for non-matching owner")
	})
}

// SUSPECTED BUG: getCRDBasedCSIDeployments stops at the first operator-owned deployment, so a second one and the '<multiple>' namespace are never reported.
// Expected: every operator-owned deployment is returned and deployments in several namespaces give '<multiple>', as the function's own tridentCSIExist branch and identifyControllingCRForTridentDeployments' multiple-deployment case expect.
// Today: a break after the first match returns one deployment and its namespace; the '<multiple>' branch is dead.
// Uncomment this test when the fix merges; it fails on the current code and must pass with the fix.
//
// func TestController_GetCRDBasedCSIDeployments_SuspectedBug_ReportsEveryOperatorDeployment(t *testing.T) {
// 	owned := func(name, namespace string) appsv1.Deployment {
// 		return appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
// 			Name: name, Namespace: namespace,
// 			OwnerReferences: []metav1.OwnerReference{{Kind: CRDName, Name: "torc-" + namespace}},
// 		}}
// 	}
// 	tests := []struct {
// 		name          string
// 		deployments   []appsv1.Deployment
// 		wantNames     []string
// 		wantNamespace string
// 	}{
// 		{
// 			name:          "two operator deployments in different namespaces",
// 			deployments:   []appsv1.Deployment{owned("trident-controller", "trident"), owned("trident-csi", "trident2")},
// 			wantNames:     []string{"trident-controller", "trident-csi"},
// 			wantNamespace: "<multiple>",
// 		},
// 	}
//
// 	for _, tc := range tests {
// 		t.Run(tc.name, func(t *testing.T) {
// 			c, _, mockK8SClient, _ := newServerBackedController(t)
// 			mockK8SClient.EXPECT().GetDeploymentsByLabel(installer.TridentCSILabel, true).
// 				Return(tc.deployments, nil).Times(1)
//
// 			deployments, namespace, err := c.getCRDBasedCSIDeployments(CRDName)
// 			require.NoError(t, err, "listing deployments must succeed")
// 			var names []string
// 			for _, d := range deployments {
// 				names = append(names, d.Name)
// 			}
// 			assert.Equal(t, tc.wantNames, names, "every operator-owned deployment must be returned")
// 			assert.Equal(t, tc.wantNamespace, namespace, "deployments in several namespaces must be flagged")
// 		})
// 	}
// }

func TestController_GetTridentOrchestratorCSIDeployments(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	controller, mockK8SClient, _, _ := createMockController(t, ctrl)

	t.Run("GetTridentOrchestratorCSIDeploymentsCallsCRDBasedFunction", func(t *testing.T) {
		// This function should just delegate to getCRDBasedCSIDeployments
		mockK8SClient.EXPECT().
			GetDeploymentsByLabel("app=controller.csi.trident.netapp.io", true).
			Return([]appsv1.Deployment{}, nil)

		deployments, namespace, err := controller.getTridentOrchestratorCSIDeployments()
		assert.NoError(t, err, "Should not error")
		assert.Empty(t, deployments, "Should return empty deployment list")
		assert.Empty(t, namespace, "Should return empty namespace")
	})
}

func TestController_Deactivate(t *testing.T) {
	t.Run("DeactivateWithProperSetup", func(t *testing.T) {
		controller := createTestController()
		controller.stopChan = make(chan struct{})
		controller.workqueue = workqueue.NewRateLimitingQueue(workqueue.DefaultControllerRateLimiter())

		controller.Deactivate()

		// Verify stopChan was closed
		select {
		case <-controller.stopChan:
			// Good - channel was closed
		default:
			t.Error("stopChan should have been closed")
		}

		assert.True(t, controller.workqueue.ShuttingDown(), "Workqueue should be shutting down")
	})

	t.Run("DeactivateAlreadyClosed", func(t *testing.T) {
		controller := createTestController()
		controller.stopChan = make(chan struct{})
		controller.workqueue = workqueue.NewRateLimitingQueue(workqueue.DefaultControllerRateLimiter())

		// First deactivation
		controller.Deactivate()

		// Second deactivation should panic (close of closed channel)
		assert.Panics(t, func() {
			controller.Deactivate()
		}, "Second deactivation should panic")
	})
}

func TestController_IdentifyControllingCRForTridentDeployments(t *testing.T) {
	t.Run("IdentifyControllingCRForMultipleDeployments", func(t *testing.T) {
		controller := createTestController()

		deployment1 := appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "trident-csi-1"}}
		deployment2 := appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "trident-csi-2"}}

		result, err := controller.identifyControllingCRForTridentDeployments([]appsv1.Deployment{deployment1, deployment2})
		assert.NoError(t, err, "Should not error when identifying controlling CR for multiple deployments")
		assert.Nil(t, result, "Should return nil for multiple deployments")
	})

	owner := testTorc("owner", operatorV1.AppStatusInstalled)
	other := testTorc("other", operatorV1.AppStatusError)
	serverTests := []struct {
		name      string
		crs       []*netappv1.TridentOrchestrator
		listFails bool
		wantName  string
		assertErr assert.ErrorAssertionFunc
	}{
		{name: "no CRs", assertErr: assert.NoError},
		{
			name:      "no CR controls the deployment",
			crs:       []*netappv1.TridentOrchestrator{other},
			assertErr: assert.NoError,
		},
		{
			name:      "controlling CR found",
			crs:       []*netappv1.TridentOrchestrator{other, owner},
			wantName:  "owner",
			assertErr: assert.NoError,
		},
		{name: "list fails", listFails: true, assertErr: errReconcileFailed("reconcile failed")},
	}

	for _, tc := range serverTests {
		t.Run(tc.name, func(t *testing.T) {
			c, srv, _, _ := newServerBackedController(t)
			for _, cr := range tc.crs {
				srv.put(torcCollection+"/"+cr.Name, cr)
			}
			if tc.listFails {
				srv.fail(http.MethodGet, torcCollection, http.StatusInternalServerError)
			}

			cr, err := c.identifyControllingCRForTridentDeployments([]appsv1.Deployment{deploymentControlledBy(owner)})
			tc.assertErr(t, err, "the CR list result must decide the error")
			if tc.wantName == "" {
				assert.Nil(t, cr, "no CR may be returned unless one owns the deployment")
			} else if assert.NotNil(t, cr, "the owning CR must be returned") {
				assert.Equal(t, tc.wantName, cr.Name, "the returned CR must be the deployment's owner")
			}
		})
	}
}

const (
	torcCollection = "/apis/trident.netapp.io/v1/tridentorchestrators"
	versionPath    = "/version"
)

// fakeAPIServer is a minimal in-memory Kubernetes API server. The controller
// holds concrete clientsets, so tests point real clientsets at this server
// instead of using the generated fakes. Objects are stored as JSON keyed by
// their item path; a status subresource write replaces the whole object.
type fakeAPIServer struct {
	t           *testing.T
	mu          sync.Mutex
	objects     map[string][]byte
	collections map[string]string // path -> list kind
	failures    map[string]int    // "METHOD path" -> HTTP status
	calls       map[string]int
	server      *httptest.Server
}

func newFakeAPIServer(t *testing.T) *fakeAPIServer {
	t.Helper()
	s := &fakeAPIServer{
		t:       t,
		objects: map[string][]byte{},
		collections: map[string]string{
			torcCollection:              "TridentOrchestratorList",
			"/apis/apps/v1/deployments": "DeploymentList",
			"/apis/apps/v1/daemonsets":  "DaemonSetList",
		},
		failures: map[string]int{},
		calls:    map[string]int{},
	}
	s.server = httptest.NewServer(http.HandlerFunc(s.route))
	t.Cleanup(s.server.Close)
	return s
}

func (s *fakeAPIServer) restConfig() *rest.Config {
	return &rest.Config{
		Host:          s.server.URL,
		ContentConfig: rest.ContentConfig{ContentType: "application/json"},
		QPS:           -1,
	}
}

func (s *fakeAPIServer) put(path string, obj any) {
	s.t.Helper()
	raw, err := json.Marshal(obj)
	if err != nil {
		s.t.Fatalf("marshal %s: %v", path, err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.objects[path] = raw
}

func (s *fakeAPIServer) getTorc(name string) *netappv1.TridentOrchestrator {
	s.t.Helper()
	s.mu.Lock()
	raw, ok := s.objects[torcCollection+"/"+name]
	s.mu.Unlock()
	if !ok {
		return nil
	}
	torc := &netappv1.TridentOrchestrator{}
	if err := json.Unmarshal(raw, torc); err != nil {
		s.t.Fatalf("unmarshal %s: %v", name, err)
	}
	return torc
}

func (s *fakeAPIServer) fail(method, path string, code int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failures[method+" "+path] = code
}

func (s *fakeAPIServer) callCount(method, path string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls[method+" "+path]
}

func (s *fakeAPIServer) writeJSON(w http.ResponseWriter, code int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	if raw, ok := body.([]byte); ok {
		_, err := w.Write(raw)
		assert.NoError(s.t, err, "the fake API server must be able to write its response")
		return
	}
	assert.NoError(s.t, json.NewEncoder(w).Encode(body), "the fake API server must be able to encode its response")
}

func (s *fakeAPIServer) writeStatus(w http.ResponseWriter, code int, reason metav1.StatusReason) {
	s.writeJSON(w, code, metav1.Status{
		TypeMeta: metav1.TypeMeta{Kind: "Status", APIVersion: "v1"},
		Status:   metav1.StatusFailure, Reason: reason, Code: int32(code), Message: string(reason),
	})
}

func (s *fakeAPIServer) route(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimSuffix(r.URL.Path, "/status")
	key := r.Method + " " + r.URL.Path

	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls[key]++

	if code, ok := s.failures[key]; ok {
		s.writeStatus(w, code, metav1.StatusReasonInternalError)
		return
	}
	if r.URL.Query().Get("watch") == "true" {
		s.writeJSON(w, http.StatusOK, []byte{})
		return
	}

	switch r.Method {
	case http.MethodGet:
		if raw, ok := s.objects[path]; ok {
			s.writeJSON(w, http.StatusOK, raw)
			return
		}
		if kind, ok := s.collections[path]; ok {
			items := []json.RawMessage{}
			for p, raw := range s.objects {
				if strings.HasPrefix(p, path+"/") {
					items = append(items, raw)
				}
			}
			s.writeJSON(w, http.StatusOK, map[string]any{"kind": kind, "metadata": map[string]any{}, "items": items})
			return
		}
		s.writeStatus(w, http.StatusNotFound, metav1.StatusReasonNotFound)
	case http.MethodPost:
		raw, err := io.ReadAll(r.Body)
		if !assert.NoError(s.t, err, "the fake API server must be able to read a create body") {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var obj metav1.PartialObjectMetadata
		if err = json.Unmarshal(raw, &obj); !assert.NoError(s.t, err, "a create body must be a Kubernetes object") {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		s.objects[path+"/"+obj.Name] = raw
		s.writeJSON(w, http.StatusCreated, raw)
	case http.MethodPut:
		if _, ok := s.objects[path]; !ok {
			s.writeStatus(w, http.StatusNotFound, metav1.StatusReasonNotFound)
			return
		}
		raw, err := io.ReadAll(r.Body)
		if !assert.NoError(s.t, err, "the fake API server must be able to read an update body") {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		s.objects[path] = raw
		s.writeJSON(w, http.StatusOK, raw)
	default:
		s.writeStatus(w, http.StatusMethodNotAllowed, metav1.StatusReasonMethodNotAllowed)
	}
}

// newServerBackedController wires a controller to a fake API server. The server
// answers /version with an error unless a test stores one, which makes every
// installer construction fail fast instead of reaching a real cluster.
func newServerBackedController(
	t *testing.T,
) (*Controller, *fakeAPIServer, *mockK8sClient.MockKubernetesClient, *record.FakeRecorder) {
	t.Helper()
	srv := newFakeAPIServer(t)
	srv.fail(http.MethodGet, versionPath, http.StatusInternalServerError)

	kubeClient, err := kubernetes.NewForConfig(srv.restConfig())
	require.NoError(t, err, "a kube clientset must build from the fake server config")
	crdClient, err := versioned.NewForConfig(srv.restConfig())
	require.NoError(t, err, "a CRD clientset must build from the fake server config")
	mockK8SClient := mockK8sClient.NewMockKubernetesClient(gomock.NewController(t))
	recorder := record.NewFakeRecorder(100)

	c := &Controller{
		Clients: &clients.Clients{
			KubeConfig: srv.restConfig(),
			KubeClient: kubeClient,
			CRDClient:  crdClient,
			K8SClient:  mockK8SClient,
			K8SVersion: &version.Info{Major: "1", Minor: "30", GitVersion: "v1.30.0"},
			Namespace:  TestNamespace,
		},
		mutex:         &sync.Mutex{},
		stopChan:      make(chan struct{}),
		workqueue:     workqueue.NewRateLimitingQueue(workqueue.DefaultControllerRateLimiter()),
		eventRecorder: recorder,
	}
	t.Cleanup(c.workqueue.ShutDown)
	return c, srv, mockK8SClient, recorder
}

func testTorc(name string, status operatorV1.AppStatus) *netappv1.TridentOrchestrator {
	return &netappv1.TridentOrchestrator{
		TypeMeta:   metav1.TypeMeta{Kind: "TridentOrchestrator", APIVersion: "trident.netapp.io/v1"},
		ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID("uid-" + name)},
		Spec:       netappv1.TridentOrchestratorSpec{Namespace: TestNamespace},
		Status:     netappv1.TridentOrchestratorStatus{Status: string(status), Namespace: TestNamespace},
	}
}

func deploymentControlledBy(cr *netappv1.TridentOrchestrator) appsv1.Deployment {
	controller := true
	return appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      TestTridentCSIName,
			Namespace: TestNamespace,
			OwnerReferences: []metav1.OwnerReference{{
				Kind: CRDName, Name: cr.Name, UID: cr.UID, Controller: &controller,
			}},
		},
	}
}

func drainEvents(recorder *record.FakeRecorder) []string {
	var events []string
	for {
		select {
		case e := <-recorder.Events:
			events = append(events, e)
		default:
			return events
		}
	}
}

// errContains returns an assertErr that requires an error carrying the product's own message fragment.
func errContains(fragment string) assert.ErrorAssertionFunc {
	return func(t assert.TestingT, err error, msgAndArgs ...any) bool {
		return assert.ErrorContains(t, err, fragment, msgAndArgs...)
	}
}

// errReconcileFailed returns an assertErr that requires a reconcile-failed error carrying the given fragment.
func errReconcileFailed(fragment string) assert.ErrorAssertionFunc {
	return func(t assert.TestingT, err error, msgAndArgs ...any) bool {
		return assert.True(t, errors.IsReconcileFailedError(err), msgAndArgs...) &&
			assert.ErrorContains(t, err, fragment, msgAndArgs...)
	}
}

// errInternal is an assertErr that requires the API server's internal error to be returned as-is.
func errInternal(t assert.TestingT, err error, msgAndArgs ...any) bool {
	return assert.True(t, k8serrors.IsInternalError(err), msgAndArgs...)
}

// TestController_GetAndCreateTridentOrchestratorCRs pins that CRs are created and listed through the CRD client
// and that list and create failures from the API server are returned.
func TestController_GetAndCreateTridentOrchestratorCRs(t *testing.T) {
	c, srv, _, _ := newServerBackedController(t)

	crs, err := c.getTridentOrchestratorCRsAll()
	assert.NoError(t, err, "listing CRs on an empty server must succeed")
	assert.Empty(t, crs, "an empty server must list no CRs")

	assert.NoError(t, c.createTridentOrchestratorCR(testTorc("first", operatorV1.AppStatusNotInstalled)),
		"creating a CR must succeed")
	crs, err = c.getTridentOrchestratorCRsAll()
	assert.NoError(t, err, "listing CRs after a create must succeed")
	if assert.Len(t, crs, 1, "the created CR must be listed") {
		assert.Equal(t, "first", crs[0].Name, "the listed CR must be the created one")
	}

	srv.fail(http.MethodPost, torcCollection, http.StatusInternalServerError)
	errInternal(t, c.createTridentOrchestratorCR(testTorc("second", operatorV1.AppStatusNotInstalled)),
		"a create failure must be returned to the caller")

	srv.fail(http.MethodGet, torcCollection, http.StatusInternalServerError)
	_, err = c.getTridentOrchestratorCRsAll()
	errInternal(t, err, "a list failure must be returned to the caller")
}

// TestController_IdentifyControllingCRBasedOnStatus pins that the first CR whose status is neither NotInstalled
// nor Error controls the installation, and that a list failure is returned.
func TestController_IdentifyControllingCRBasedOnStatus(t *testing.T) {
	tests := []struct {
		name       string
		crs        []*netappv1.TridentOrchestrator
		listFails  bool
		wantExists bool
		wantName   string
		assertErr  assert.ErrorAssertionFunc
	}{
		{name: "no CRs", assertErr: assert.NoError},
		{
			name: "only not-installed and errored CRs",
			crs: []*netappv1.TridentOrchestrator{
				testTorc("a", operatorV1.AppStatusNotInstalled), testTorc("b", operatorV1.AppStatusError),
			},
			assertErr: assert.NoError,
		},
		{
			name: "installed CR controls",
			crs: []*netappv1.TridentOrchestrator{
				testTorc("a", operatorV1.AppStatusError), testTorc("b", operatorV1.AppStatusInstalled),
			},
			wantExists: true,
			wantName:   "b",
			assertErr:  assert.NoError,
		},
		{name: "list fails", listFails: true, assertErr: errInternal},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c, srv, _, _ := newServerBackedController(t)
			for _, cr := range tc.crs {
				srv.put(torcCollection+"/"+cr.Name, cr)
			}
			if tc.listFails {
				srv.fail(http.MethodGet, torcCollection, http.StatusInternalServerError)
			}

			exists, cr, err := c.identifyControllingCRBasedOnStatus()
			tc.assertErr(t, err, "the list result must decide the error")
			assert.Equal(t, tc.wantExists, exists, "only an installed-like CR may be reported as controlling")
			if tc.wantName != "" {
				require.NotNil(t, cr, "a controlling CR must be returned")
				assert.Equal(t, tc.wantName, cr.Name, "the controlling CR must be the installed-like one")
			} else {
				assert.Nil(t, cr, "no CR may be returned without a controlling one")
			}
		})
	}
}

// TestController_UpdateTorcEventAndStatus pins that the CR status is written and a normal event recorded only
// when the status changes, that a warning is always recorded, and that a failed status write records nothing.
func TestController_UpdateTorcEventAndStatus(t *testing.T) {
	t.Run("unchanged status is not written and a normal event is suppressed", func(t *testing.T) {
		c, srv, _, recorder := newServerBackedController(t)
		cr := testTorc("torc", operatorV1.AppStatusInstalled)
		cr.Status = netappv1.TridentOrchestratorStatus{
			Message: "Trident installed", Status: string(operatorV1.AppStatusInstalled), Namespace: TestNamespace,
		}

		got, err := c.updateTorcEventAndStatus(cr, "debug", "Trident installed",
			string(operatorV1.AppStatusInstalled), "", "", TestNamespace, corev1.EventTypeNormal, nil)
		assert.NoError(t, err, "an unchanged status must not fail")
		assert.Same(t, cr, got, "an unchanged status must return the caller's CR")
		assert.Zero(t, srv.callCount(http.MethodPut, torcCollection+"/torc/status"),
			"an unchanged status must not be written")
		assert.Empty(t, drainEvents(recorder), "an unchanged status must not record a normal event")

		// A warning is always reported, even without a status change.
		_, err = c.updateTorcEventAndStatus(cr, "debug", "Trident installed",
			string(operatorV1.AppStatusInstalled), "", "", TestNamespace, corev1.EventTypeWarning, nil)
		assert.NoError(t, err, "an unchanged status with a warning must not fail")
		assert.Len(t, drainEvents(recorder), 1, "a warning must be recorded even without a status change")
	})

	t.Run("changed status is written and reported", func(t *testing.T) {
		c, srv, _, recorder := newServerBackedController(t)
		cr := testTorc("torc", operatorV1.AppStatusInstalling)
		srv.put(torcCollection+"/torc", cr)
		specValues := &netappv1.TridentOrchestratorSpecValues{LogFormat: "json"}

		got, err := c.updateTorcEventAndStatus(cr, "debug", "Trident installed",
			string(operatorV1.AppStatusInstalled), "24.10.0", "", TestNamespace, corev1.EventTypeNormal, specValues)
		assert.NoError(t, err, "a changed status must be written without error")
		assert.Equal(t, "TridentOrchestrator", got.Kind, "the returned CR must keep its kind")
		assert.Equal(t, string(operatorV1.AppStatusInstalled), got.Status.Status,
			"the returned CR must carry the new status")
		stored := srv.getTorc("torc")
		require.NotNil(t, stored, "the CR must still exist on the server")
		assert.Equal(t, "json", stored.Status.CurrentInstallationParams.LogFormat,
			"the install parameters must be written to the status")
		assert.Equal(t, "24.10.0", stored.Status.Version, "the version must be written to the status")
		assert.Len(t, drainEvents(recorder), 1, "a changed status must record one event")
	})

	t.Run("status write fails", func(t *testing.T) {
		c, _, _, recorder := newServerBackedController(t)

		_, err := c.updateTorcEventAndStatus(testTorc("missing", operatorV1.AppStatusInstalling), "debug",
			"Trident installed", string(operatorV1.AppStatusInstalled), "", "", TestNamespace,
			corev1.EventTypeNormal, nil)
		assert.True(t, k8serrors.IsNotFound(err), "a status write to a missing CR must return NotFound")
		assert.Empty(t, drainEvents(recorder), "a failed status write must not record an event")
	})
}

// TestController_UpdateOtherCRs pins that every non-controlling CR is marked Error with a message naming the
// controlling CR, that the controlling CR is left alone, and that a list failure is reported.
func TestController_UpdateOtherCRs(t *testing.T) {
	c, srv, _, _ := newServerBackedController(t)
	srv.put(torcCollection+"/controlling", testTorc("controlling", operatorV1.AppStatusInstalled))
	srv.put(torcCollection+"/other", testTorc("other", operatorV1.AppStatusNotInstalled))

	assert.NoError(t, c.updateOtherCRs("controlling"), "updating the other CRs must succeed")
	other := srv.getTorc("other")
	require.NotNil(t, other, "the other CR must still exist")
	assert.Equal(t, string(operatorV1.AppStatusError), other.Status.Status, "a non-controlling CR must be marked Error")
	assert.Contains(t, other.Status.Message, "bound to another CR 'controlling'",
		"the message must name the controlling CR")
	assert.Equal(t, string(operatorV1.AppStatusInstalled), srv.getTorc("controlling").Status.Status,
		"the controlling CR must keep its status")

	srv.fail(http.MethodGet, torcCollection, http.StatusInternalServerError)
	assert.ErrorContains(t, c.updateOtherCRs("controlling"), "unable to get list of TridentOrchestrator CRs",
		"a list failure must be reported")
}

// TestController_ValidateCurrentK8sVersion pins that a new parseable server version is adopted and that an
// unavailable or unparseable version keeps the cached one.
func TestController_ValidateCurrentK8sVersion(t *testing.T) {
	tests := []struct {
		name        string
		serverVer   *version.Info
		wantValid   bool
		wantVersion string
	}{
		{name: "version unavailable", wantVersion: "v1.30.0"},
		{name: "unparseable version", serverVer: &version.Info{GitVersion: "not-a-version"}, wantVersion: "v1.30.0"},
		{
			name:        "new version is adopted",
			serverVer:   &version.Info{Major: "1", Minor: "31", GitVersion: "v1.31.2"},
			wantValid:   true,
			wantVersion: "v1.31.2",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c, srv, _, _ := newServerBackedController(t)
			if tc.serverVer != nil {
				delete(srv.failures, http.MethodGet+" "+versionPath)
				srv.put(versionPath, tc.serverVer)
			}

			assert.Equal(t, tc.wantValid, c.validateCurrentK8sVersion(), "only a parseable version is valid")
			assert.Equal(t, tc.wantVersion, c.K8SVersion.GitVersion, "only a valid version may replace the cache")
		})
	}
}

// installerVersionErr is the failure every installer reports while the fake API server fails /version.
const installerVersionErr = "couldn't retrieve API server's version"

// TestController_GetCurrentTridentAndK8sVersion_InstallerFailure pins that the version lookup returns the
// installer failure. With /version failing, the installer the controller builds fails to initialize.
func TestController_GetCurrentTridentAndK8sVersion_InstallerFailure(t *testing.T) {
	c, _, _, _ := newServerBackedController(t)

	_, _, _, err := c.getCurrentTridentAndK8sVersion(testTorc("torc", operatorV1.AppStatusInstalled))
	assert.ErrorContains(t, err, installerVersionErr, "the version lookup must report the installer failure")
}

// TestController_UninstallTridentAll_InstallerFailure pins that uninstallTridentAll returns the installer
// failure instead of reporting a completed uninstall.
func TestController_UninstallTridentAll_InstallerFailure(t *testing.T) {
	c, _, _, _ := newServerBackedController(t)

	assert.ErrorContains(t, c.uninstallTridentAll(TestNamespace), installerVersionErr,
		"the uninstall must report the installer failure")
}

// TestController_Wipeout_CRDRemovalFailure pins that a CRD wipeout whose installer fails to initialize
// fails the reconcile and does not report the CRDs as deleted.
func TestController_Wipeout_CRDRemovalFailure(t *testing.T) {
	c, _, _, _ := newServerBackedController(t)
	cr := testTorc("torc", operatorV1.AppStatusInstalled)
	cr.Spec.Wipeout = []string{"bogus", "CRDs"}

	deleted, err := c.wipeout(*cr)
	errReconcileFailed("error removing CRDs")(t, err, "a CRD wipeout failure must fail the reconcile")
	assert.False(t, deleted, "a failed wipeout must not report deleted CRDs")
}

// TestController_EnsureTridentOrchestratorCRDExist_InstallerFailure pins that the CRD check returns the
// installer failure.
func TestController_EnsureTridentOrchestratorCRDExist_InstallerFailure(t *testing.T) {
	c, _, _, _ := newServerBackedController(t)

	assert.ErrorContains(t, c.ensureTridentOrchestratorCRDExist(), installerVersionErr,
		"the CRD check must report the installer failure")
}

// TestController_InstallTridentAndUpdateStatus_InstallerFailure pins that an install whose installer fails
// to initialize fails the reconcile.
func TestController_InstallTridentAndUpdateStatus_InstallerFailure(t *testing.T) {
	c, _, _, _ := newServerBackedController(t)

	err := c.installTridentAndUpdateStatus(*testTorc("torc", operatorV1.AppStatusInstalling), "", false)
	errReconcileFailed("reconcile failed")(t, err, "an install failure must fail the reconcile")
}

// TestController_UninstallTridentAndUpdateStatus pins that an uninstall whose installer fails marks the CR
// Failed and fails the reconcile, and that a failed Uninstalling status write stops the uninstall without
// recording events.
func TestController_UninstallTridentAndUpdateStatus(t *testing.T) {
	tests := []struct {
		name       string
		crName     string
		inAPI      bool
		version    string
		assertErr  assert.ErrorAssertionFunc
		wantStatus operatorV1.AppStatus
		wantEvents int
	}{
		{
			name:       "installer failure marks the CR failed",
			crName:     "torc",
			inAPI:      true,
			version:    "24.10.0",
			assertErr:  errReconcileFailed(installerVersionErr),
			wantStatus: operatorV1.AppStatusFailed,
			wantEvents: 2,
		},
		{
			name:      "uninstalling status cannot be recorded",
			crName:    "missing",
			assertErr: errContains("unable to update status of CR 'missing' to uninstalling"),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c, srv, _, recorder := newServerBackedController(t)
			cr := testTorc(tc.crName, operatorV1.AppStatusInstalled)
			if tc.inAPI {
				srv.put(torcCollection+"/"+tc.crName, cr)
			}

			_, err := c.uninstallTridentAndUpdateStatus(*cr, tc.version)
			tc.assertErr(t, err, "the uninstall must report why it stopped")
			assert.Len(t, drainEvents(recorder), tc.wantEvents,
				"uninstalling and failed events must be recorded only when the status can be written")
			if !tc.inAPI {
				return
			}
			stored := srv.getTorc(tc.crName)
			require.NotNil(t, stored, "the CR must still exist on the server")
			assert.Equal(t, string(tc.wantStatus), stored.Status.Status, "a failed uninstall must mark the CR Failed")
		})
	}
}

// TestController_Reconcile pins the reconcile decisions for each combination of CRs, Trident deployments and
// API failures: which error is returned and which status the CRs end up with.
func TestController_Reconcile(t *testing.T) {
	const versionErr = "couldn't retrieve API server's version"
	crKey := func(name string) KeyItem {
		return KeyItem{keyDetails: name, resourceType: ResourceTridentOrchestratorCR}
	}
	deploymentKey := KeyItem{keyDetails: TestNamespace + "/" + TestTridentCSIName, resourceType: ResourceDeployment}
	deploymentsOwnedBy := func(owner string) func(m *mockK8sClient.MockKubernetesClient) {
		return func(m *mockK8sClient.MockKubernetesClient) {
			m.EXPECT().GetDeploymentsByLabel(installer.TridentCSILabel, true).Return(
				[]appsv1.Deployment{deploymentControlledBy(testTorc(owner, operatorV1.AppStatusInstalled))}, nil).
				Times(1)
		}
	}
	noTorcDeployments := func(m *mockK8sClient.MockKubernetesClient) {
		m.EXPECT().GetDeploymentsByLabel(installer.TridentCSILabel, true).Return([]appsv1.Deployment{}, nil).Times(1)
	}
	uninstallRequested := func(name string, status operatorV1.AppStatus) *netappv1.TridentOrchestrator {
		cr := testTorc(name, status)
		cr.Spec.Uninstall = true
		return cr
	}

	tests := []struct {
		name      string
		key       KeyItem
		crs       []*netappv1.TridentOrchestrator
		mocks     func(m *mockK8sClient.MockKubernetesClient)
		setup     func(srv *fakeAPIServer)
		assertErr assert.ErrorAssertionFunc
		check     func(t *testing.T, srv *fakeAPIServer)
	}{
		{
			name: "listing CRs fails",
			key:  crKey("torc"),
			setup: func(srv *fakeAPIServer) {
				srv.fail(http.MethodGet, torcCollection, http.StatusInternalServerError)
			},
			assertErr: errContains("unable to identify if controlling CR exists"),
		},
		{
			name: "listing deployments fails",
			key:  crKey("torc"),
			mocks: func(m *mockK8sClient.MockKubernetesClient) {
				m.EXPECT().GetDeploymentsByLabel(installer.TridentCSILabel, true).
					Return(nil, stderrors.New(TestAPIErrorMessage)).Times(1)
			},
			assertErr: errContains("unable to identify if Operator based CSI Trident installation(s) exist"),
		},
		{
			name:      "nothing installed and no CRs",
			key:       crKey("torc"),
			mocks:     noTorcDeployments,
			assertErr: assert.NoError,
		},
		{
			// An Uninstalled CR counts as the controlling CR (identifyControllingCRBasedOnStatus skips only
			// NotInstalled and Error), so reconcile confirms the uninstall and marks the other CRs as errored.
			name: "an uninstalled controlling CR marks the other CRs as errored",
			key:  crKey("torc"),
			crs: []*netappv1.TridentOrchestrator{
				testTorc("old", operatorV1.AppStatusNotInstalled), testTorc("gone", operatorV1.AppStatusUninstalled),
			},
			mocks:     noTorcDeployments,
			assertErr: assert.NoError,
			check: func(t *testing.T, srv *fakeAPIServer) {
				assert.Equal(t, string(operatorV1.AppStatusError), srv.getTorc("old").Status.Status,
					"a CR other than the uninstalled controlling CR must be marked as errored, not installed")
				assert.Equal(t, string(operatorV1.AppStatusUninstalled), srv.getTorc("gone").Status.Status,
					"the controlling CR must stay Uninstalled")
			},
		},
		{
			name:      "only CRs requesting uninstall",
			key:       crKey("torc"),
			crs:       []*netappv1.TridentOrchestrator{uninstallRequested("torc", operatorV1.AppStatusNotInstalled)},
			mocks:     noTorcDeployments,
			assertErr: assert.NoError,
			check: func(t *testing.T, srv *fakeAPIServer) {
				assert.Equal(t, string(operatorV1.AppStatusNotInstalled), srv.getTorc("torc").Status.Status,
					"a CR requesting uninstall must not start installing")
			},
		},
		{
			name: "new installation cannot record installing",
			key:  crKey("torc"),
			crs:  []*netappv1.TridentOrchestrator{testTorc("torc", operatorV1.AppStatusNotInstalled)},
			setup: func(srv *fakeAPIServer) {
				srv.fail(http.MethodPut, torcCollection+"/torc/status", http.StatusInternalServerError)
			},
			mocks:     noTorcDeployments,
			assertErr: errContains("unable to update status of the CR 'torc' to installing"),
		},
		{
			name: "new installation stops when the legacy check fails",
			key:  crKey("torc"),
			crs:  []*netappv1.TridentOrchestrator{testTorc("torc", operatorV1.AppStatusNotInstalled)},
			mocks: func(m *mockK8sClient.MockKubernetesClient) {
				noTorcDeployments(m)
				m.EXPECT().CheckDeploymentExistsByLabel(installer.TridentCSILabel, true).
					Return(false, "", stderrors.New(TestAPIErrorMessage)).Times(1)
			},
			assertErr: errReconcileFailed("reconcile failed"),
			check: func(t *testing.T, srv *fakeAPIServer) {
				assert.Equal(t, string(operatorV1.AppStatusInstalling), srv.getTorc("torc").Status.Status,
					"the CR must be left Installing")
			},
		},
		{
			name: "new installation fails and prefers the CR in the operator namespace",
			key:  crKey("torc"),
			crs: func() []*netappv1.TridentOrchestrator {
				elsewhere := testTorc("elsewhere", operatorV1.AppStatusNotInstalled)
				elsewhere.Spec.Namespace = "other"
				local := testTorc("torc", operatorV1.AppStatusNotInstalled)
				return []*netappv1.TridentOrchestrator{elsewhere, local}
			}(),
			mocks: func(m *mockK8sClient.MockKubernetesClient) {
				noTorcDeployments(m)
				m.EXPECT().CheckDeploymentExistsByLabel(installer.TridentCSILabel, true).Return(false, "", nil).Times(1)
			},
			assertErr: errContains("error installing Trident using CR 'torc'"),
			check: func(t *testing.T, srv *fakeAPIServer) {
				assert.Equal(t, string(operatorV1.AppStatusInstalling), srv.getTorc("torc").Status.Status,
					"the CR in the operator namespace must be chosen")
				assert.Equal(t, string(operatorV1.AppStatusNotInstalled), srv.getTorc("elsewhere").Status.Status,
					"the CR in another namespace must not be chosen")
			},
		},
		{
			name:      "present installation with an invalid key",
			key:       crKey("a/b/c"),
			crs:       []*netappv1.TridentOrchestrator{testTorc("torc", operatorV1.AppStatusInstalled)},
			mocks:     noTorcDeployments,
			assertErr: errContains("invalid resource key"),
		},
		{
			name: "controlling CR by status disagrees with the deployment owner",
			key:  crKey("torc"),
			crs: []*netappv1.TridentOrchestrator{
				testTorc("torc", operatorV1.AppStatusInstalled), testTorc("owner", operatorV1.AppStatusError),
			},
			mocks:     deploymentsOwnedBy("owner"),
			assertErr: errContains("are different"),
		},
		{
			name:      "orphaned deployment attempts a full uninstall",
			key:       deploymentKey,
			mocks:     deploymentsOwnedBy("deleted"),
			assertErr: errReconcileFailed(versionErr),
		},
		{
			name: "event from a non-controlling CR only updates the others",
			key:  crKey("other"),
			crs: []*netappv1.TridentOrchestrator{
				testTorc("torc", operatorV1.AppStatusInstalled), testTorc("other", operatorV1.AppStatusNotInstalled),
			},
			mocks:     noTorcDeployments,
			assertErr: assert.NoError,
			check: func(t *testing.T, srv *fakeAPIServer) {
				assert.Equal(t, string(operatorV1.AppStatusError), srv.getTorc("other").Status.Status,
					"the non-controlling CR must be marked Error")
			},
		},
		{
			name:      "deployment owned by the controlling CR fails version detection",
			key:       deploymentKey,
			crs:       []*netappv1.TridentOrchestrator{testTorc("torc", operatorV1.AppStatusInstalled)},
			mocks:     deploymentsOwnedBy("torc"),
			assertErr: errReconcileFailed(versionErr),
			check: func(t *testing.T, srv *fakeAPIServer) {
				torc := srv.getTorc("torc")
				assert.Equal(t, string(operatorV1.AppStatusFailed), torc.Status.Status, "the CR must be marked Failed")
				assert.Contains(t, torc.Status.Message, "Failed to detect installed Trident resources",
					"the status message must name the detection failure")
			},
		},
		{
			name: "controlling CR requesting uninstall fails to uninstall",
			key:  crKey("torc"),
			crs: func() []*netappv1.TridentOrchestrator {
				cr := uninstallRequested("torc", operatorV1.AppStatusInstalled)
				cr.Spec.Namespace = ""
				return []*netappv1.TridentOrchestrator{cr}
			}(),
			mocks:     noTorcDeployments,
			assertErr: errReconcileFailed("error uninstalling Trident"),
			check: func(t *testing.T, srv *fakeAPIServer) {
				assert.Equal(t, string(operatorV1.AppStatusFailed), srv.getTorc("torc").Status.Status,
					"a failed uninstall must mark the CR Failed")
			},
		},
		{
			name:      "uninstalled controlling CR re-runs the uninstall",
			key:       crKey("torc"),
			crs:       []*netappv1.TridentOrchestrator{testTorc("torc", operatorV1.AppStatusUninstalled)},
			mocks:     noTorcDeployments,
			assertErr: errReconcileFailed(versionErr),
		},
		{
			name:      "uninstalled controlling CR with a leftover deployment is uninstalled again",
			key:       crKey("torc"),
			crs:       []*netappv1.TridentOrchestrator{testTorc("torc", operatorV1.AppStatusUninstalled)},
			mocks:     deploymentsOwnedBy("torc"),
			setup:     func(srv *fakeAPIServer) { serveEmptyCluster(srv, TestNamespace) },
			assertErr: assert.NoError,
			check: func(t *testing.T, srv *fakeAPIServer) {
				torc := srv.getTorc("torc")
				assert.Equal(t, string(operatorV1.AppStatusUninstalled), torc.Status.Status,
					"the CR must stay Uninstalled after the leftover deployment is removed")
				assert.Equal(t, "Uninstalled Trident"+UninstallationNote, torc.Status.Message,
					"without a wipeout the message must not claim that CRDs were removed")
				assert.Equal(t, 1, srv.callCount(http.MethodDelete, csiDriverPath),
					"the uninstall must remove the CSI driver")
			},
		},
		{
			name: "uninstalled controlling CR with a CRD wipeout reports the removed CRDs",
			key:  crKey("torc"),
			crs: func() []*netappv1.TridentOrchestrator {
				cr := testTorc("torc", operatorV1.AppStatusUninstalled)
				cr.Spec.Wipeout = []string{"crds"}
				return []*netappv1.TridentOrchestrator{cr}
			}(),
			mocks:     noTorcDeployments,
			setup:     func(srv *fakeAPIServer) { serveEmptyCluster(srv, TestNamespace) },
			assertErr: assert.NoError,
			check: func(t *testing.T, srv *fakeAPIServer) {
				assert.Equal(t, "Uninstalled Trident and removed CRDs"+UninstallationNote,
					srv.getTorc("torc").Status.Message, "a CRD wipeout must be noted in the status message")
			},
		},
		{
			name: "uninstalled controlling CR whose CRD wipeout fails keeps its status",
			key:  crKey("torc"),
			crs: func() []*netappv1.TridentOrchestrator {
				cr := testTorc("torc", operatorV1.AppStatusUninstalled)
				cr.Spec.Wipeout = []string{"crds"}
				return []*netappv1.TridentOrchestrator{cr}
			}(),
			mocks: noTorcDeployments,
			setup: func(srv *fakeAPIServer) {
				serveEmptyCluster(srv, TestNamespace)
				srv.fail(http.MethodGet, cosiBucketCRDPath, http.StatusInternalServerError)
			},
			assertErr: errReconcileFailed("error removing CRDs"),
			check: func(t *testing.T, srv *fakeAPIServer) {
				assert.Empty(t, srv.getTorc("torc").Status.Message,
					"a failed wipeout must not record an uninstalled message")
			},
		},
		{
			name:      "orphaned deployment is uninstalled and the reconcile is re-run",
			key:       deploymentKey,
			mocks:     deploymentsOwnedBy("gone"),
			setup:     func(srv *fakeAPIServer) { serveEmptyCluster(srv, TestNamespace) },
			assertErr: errReconcileIncomplete,
			check: func(t *testing.T, srv *fakeAPIServer) {
				assert.Equal(t, 1, srv.callCount(http.MethodDelete, csiDriverPath),
					"the orphaned installation must be uninstalled before the reconcile is re-run")
			},
		},
		{
			name:      "deployment owner is the controlling CR when no CR has a status",
			key:       deploymentKey,
			crs:       []*netappv1.TridentOrchestrator{testTorc("torc", operatorV1.AppStatusNotInstalled)},
			mocks:     deploymentsOwnedBy("torc"),
			assertErr: errReconcileFailed(versionErr),
			check: func(t *testing.T, srv *fakeAPIServer) {
				assert.Equal(t, string(operatorV1.AppStatusFailed), srv.getTorc("torc").Status.Status,
					"the deployment's owner must be reconciled and marked Failed")
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c, srv, mockK8SClient, _ := newServerBackedController(t)
			for _, cr := range tc.crs {
				srv.put(torcCollection+"/"+cr.Name, cr)
			}
			if tc.setup != nil {
				tc.setup(srv)
			}
			if tc.mocks != nil {
				tc.mocks(mockK8SClient)
			}

			tc.assertErr(t, c.reconcile(tc.key), "the reconcile outcome must match the cluster state")
			if tc.check != nil {
				tc.check(t, srv)
			}
		})
	}
}

// stopAwareInformer closes done when Run returns, so a test can await the informer goroutine.
type stopAwareInformer struct {
	cache.SharedIndexInformer
	done chan struct{}
}

func (i *stopAwareInformer) Run(stopCh <-chan struct{}) {
	defer close(i.done)
	i.SharedIndexInformer.Run(stopCh)
}

// shutdownAwareQueue closes drained once Get reports shutdown, which is when the worker loop returns.
type shutdownAwareQueue struct {
	workqueue.RateLimitingInterface
	once    sync.Once
	drained chan struct{}
}

func (q *shutdownAwareQueue) Get() (any, bool) {
	item, shutdown := q.RateLimitingInterface.Get()
	if shutdown {
		q.once.Do(func() { close(q.drained) })
	}
	return item, shutdown
}

// requireClosed waits for ch to close; the timeout only turns a hang into a failure.
func requireClosed(t *testing.T, ch <-chan struct{}, msg string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(30 * time.Second):
		require.FailNow(t, msg)
	}
}

// TestNewController_ActivateAndDeactivate pins that NewController wires an event recorder and requests a CRD
// update, that Activate starts informers that list CRs, deployments and daemonsets, and that Deactivate stops
// every informer and the worker. The event broadcaster is shut down before the fake server closes.
func TestNewController_ActivateAndDeactivate(t *testing.T) {
	srv := newFakeAPIServer(t)
	srv.fail(http.MethodGet, versionPath, http.StatusInternalServerError)
	kubeClient, err := kubernetes.NewForConfig(srv.restConfig())
	require.NoError(t, err, "a kube clientset must build from the fake server config")
	crdClient, err := versioned.NewForConfig(srv.restConfig())
	require.NoError(t, err, "a CRD clientset must build from the fake server config")

	c, err := NewController(&clients.Clients{
		KubeConfig: srv.restConfig(), KubeClient: kubeClient, CRDClient: crdClient, Namespace: TestNamespace,
	})
	require.NoError(t, err, "NewController must succeed with real clientsets")
	require.NotNil(t, c.eventRecorder, "NewController must wire an event recorder")
	broadcaster, ok := c.eventRecorder.(interface{ Shutdown() })
	require.True(t, ok, "the event recorder must expose its broadcaster's Shutdown")
	t.Cleanup(broadcaster.Shutdown)
	assert.True(t, c.crdUpdateNeeded, "a new controller must request a CRD update")

	informers := []*stopAwareInformer{
		{SharedIndexInformer: c.informerCR, done: make(chan struct{})},
		{SharedIndexInformer: c.deploymentInformer, done: make(chan struct{})},
		{SharedIndexInformer: c.daemonsetInformer, done: make(chan struct{})},
	}
	c.informerCR, c.deploymentInformer, c.daemonsetInformer = informers[0], informers[1], informers[2]
	queue := &shutdownAwareQueue{RateLimitingInterface: c.workqueue, drained: make(chan struct{})}
	c.workqueue = queue

	require.NoError(t, c.Activate(), "Activate must succeed even when the CRD cannot be ensured")
	// Deactivate closes the stop channel, so it may run only once; the cleanup covers an early exit.
	deactivated := false
	t.Cleanup(func() {
		if !deactivated {
			assert.NoError(t, c.Deactivate(), "Deactivate in cleanup must stop the informers and the worker")
		}
	})
	syncCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	synced := cache.WaitForCacheSync(syncCtx.Done(),
		informers[0].HasSynced, informers[1].HasSynced, informers[2].HasSynced)
	deactivateErr := c.Deactivate()
	deactivated = true

	for i, inf := range informers {
		requireClosed(t, inf.done, fmt.Sprintf("informer %d must stop after Deactivate", i))
	}
	requireClosed(t, queue.drained, "the worker must see the queue shut down after Deactivate")

	require.True(t, synced, "the informers must sync from the fake server")
	assert.NoError(t, deactivateErr, "Deactivate must succeed")
	assert.Positive(t, srv.callCount(http.MethodGet, torcCollection), "the CR informer must list CRs")
	assert.Positive(t, srv.callCount(http.MethodGet, "/apis/apps/v1/deployments"),
		"the deployment informer must list deployments")
	assert.Positive(t, srv.callCount(http.MethodGet, "/apis/apps/v1/daemonsets"),
		"the daemonset informer must list daemonsets")
}

const (
	// csiDriverPath is the CSI driver object every uninstall deletes; a DELETE here proves an uninstall ran.
	csiDriverPath = "/apis/storage.k8s.io/v1/csidrivers/csi.trident.netapp.io"
	// cosiBucketCRDPath is the first COSI CRD a CRD wipeout looks up; failing it fails the wipeout.
	cosiBucketCRDPath = "/apis/apiextensions.k8s.io/v1/customresourcedefinitions/" + cosicrd.BucketCRDName
	// cosiBucketClaimsPath is where abandoned BucketClaims are listed.
	cosiBucketClaimsPath = "/apis/" + cosicrd.Group + "/" + cosicrd.Version + "/bucketclaims"
)

// serveVersion makes the fake API server answer /version, so the installer the controller builds initializes.
func serveVersion(srv *fakeAPIServer) {
	srv.mu.Lock()
	delete(srv.failures, http.MethodGet+" "+versionPath)
	srv.mu.Unlock()
	srv.put(versionPath, &version.Info{Major: "1", Minor: "30", GitVersion: "v1.30.0"})
}

// serveEmptyCluster makes the fake API server look like a cluster with no Trident objects in namespace: it
// answers /version, the API discovery an uninstall needs, and every list an uninstall makes with an empty list.
func serveEmptyCluster(srv *fakeAPIServer, namespace string) {
	serveVersion(srv)
	for _, groupVersion := range []string{"trident.netapp.io/v1", "rbac.authorization.k8s.io/v1"} {
		srv.put("/apis/"+groupVersion, &metav1.APIResourceList{
			TypeMeta:     metav1.TypeMeta{Kind: "APIResourceList", APIVersion: "v1"},
			GroupVersion: groupVersion,
		})
	}
	const rbac = "/apis/rbac.authorization.k8s.io/v1"
	core := "/api/v1/namespaces/" + namespace
	lists := map[string]string{
		core + "/resourcequotas":                            "ResourceQuotaList",
		core + "/secrets":                                   "SecretList",
		core + "/serviceaccounts":                           "ServiceAccountList",
		"/api/v1/services":                                  "ServiceList",
		rbac + "/clusterrolebindings":                       "ClusterRoleBindingList",
		rbac + "/clusterroles":                              "ClusterRoleList",
		rbac + "/namespaces/" + namespace + "/rolebindings": "RoleBindingList",
		rbac + "/namespaces/" + namespace + "/roles":        "RoleList",
		"/apis/storage.k8s.io/v1/csidrivers":                "CSIDriverList",
	}
	srv.mu.Lock()
	defer srv.mu.Unlock()
	for path, kind := range lists {
		srv.collections[path] = kind
	}
}

// errReconcileIncomplete is an assertErr that requires a reconcile-incomplete error, which re-runs the reconcile.
func errReconcileIncomplete(t assert.TestingT, err error, msgAndArgs ...any) bool {
	return assert.True(t, errors.IsReconcileIncompleteError(err), msgAndArgs...)
}

// TestController_ProcessNextWorkItem_IncompleteReconcileRequeuesAtOnce pins that a reconcile that reports
// itself incomplete (an orphaned installation was just removed) puts the key straight back on the queue
// without rate limiting, so the follow-up reconcile is not delayed.
func TestController_ProcessNextWorkItem_IncompleteReconcileRequeuesAtOnce(t *testing.T) {
	c, srv, mockK8SClient, _ := newServerBackedController(t)
	serveEmptyCluster(srv, TestNamespace)
	mockK8SClient.EXPECT().GetDeploymentsByLabel(installer.TridentCSILabel, true).Return(
		[]appsv1.Deployment{deploymentControlledBy(testTorc("gone", operatorV1.AppStatusInstalled))}, nil).Times(1)
	key := KeyItem{keyDetails: TestNamespace + "/" + TestTridentCSIName, resourceType: ResourceDeployment}
	c.workqueue.Add(key)

	assert.True(t, c.processNextWorkItem(), "a processed item must keep the worker running")
	assert.Equal(t, 1, c.workqueue.Len(), "an incomplete reconcile must put the key back on the queue at once")
	assert.Zero(t, c.workqueue.NumRequeues(key), "an incomplete reconcile must not rate-limit the key")
}

// TestController_EventHandlers_UnsplittableKey pins that every event handler drops an object whose
// namespace/name key cannot be split (a name containing a slash) instead of queueing a bad key, and that
// deploymentUpdated drops an object that is not a Kubernetes object.
func TestController_EventHandlers_UnsplittableKey(t *testing.T) {
	badMeta := metav1.ObjectMeta{Name: "trident/csi", Namespace: TestNamespace, ResourceVersion: "2"}
	oldMeta := metav1.ObjectMeta{Name: "trident/csi", Namespace: TestNamespace, ResourceVersion: "1"}

	tests := []struct {
		name  string
		event func(c *Controller)
	}{
		{
			name:  "orchestrator added",
			event: func(c *Controller) { c.addOrchestrator(&netappv1.TridentOrchestrator{ObjectMeta: badMeta}) },
		},
		{
			name:  "orchestrator deleted",
			event: func(c *Controller) { c.deleteOrchestrator(&netappv1.TridentOrchestrator{ObjectMeta: badMeta}) },
		},
		{
			name:  "deployment added or deleted",
			event: func(c *Controller) { c.deploymentAddedOrDeleted(&appsv1.Deployment{ObjectMeta: badMeta}) },
		},
		{
			name: "deployment updated",
			event: func(c *Controller) {
				c.deploymentUpdated(&appsv1.Deployment{ObjectMeta: oldMeta}, &appsv1.Deployment{ObjectMeta: badMeta})
			},
		},
		{
			name: "deployment updated with a non-object",
			event: func(c *Controller) {
				c.deploymentUpdated(&appsv1.Deployment{ObjectMeta: oldMeta}, "not-a-deployment")
			},
		},
		{
			name:  "daemonset added or deleted",
			event: func(c *Controller) { c.daemonsetAddedOrDeleted(&appsv1.DaemonSet{ObjectMeta: badMeta}) },
		},
		{
			name: "daemonset updated",
			event: func(c *Controller) {
				c.daemonsetUpdated(&appsv1.DaemonSet{ObjectMeta: oldMeta}, &appsv1.DaemonSet{ObjectMeta: badMeta})
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := createTestController()
			t.Cleanup(c.workqueue.ShutDown)

			tc.event(c)
			assert.Zero(t, c.workqueue.Len(), "an object with an unusable key must not be queued")
		})
	}
}

// TestController_WorkloadUpdated_UserAnnotations pins which user edits to the Trident controller Deployment
// and node DaemonSet start a reconcile. An annotation on the Deployment itself is ignored, so the operator
// does not reconcile a user's Deployment annotation away; an annotation or label on either pod template is
// a real change and is reconciled.
func TestController_WorkloadUpdated_UserAnnotations(t *testing.T) {
	deployment := func(rv string, annotations, podAnnotations, podLabels map[string]string) *appsv1.Deployment {
		d := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
			Name: TestTridentCSIName, Namespace: TestNamespace, ResourceVersion: rv, Annotations: annotations,
		}}
		d.Spec.Template.Annotations = podAnnotations
		d.Spec.Template.Labels = podLabels
		return d
	}
	daemonset := func(rv string, podAnnotations, podLabels map[string]string) *appsv1.DaemonSet {
		ds := &appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{
			Name: "trident-node-linux", Namespace: TestNamespace, ResourceVersion: rv,
		}}
		ds.Spec.Template.Annotations = podAnnotations
		ds.Spec.Template.Labels = podLabels
		return ds
	}
	userAnnotation := map[string]string{"example.com/owner": "storage-team"}
	otherAnnotation := map[string]string{"example.com/owner": "platform-team"}

	tests := []struct {
		name      string
		event     func(c *Controller)
		wantQueue int
		wantType  ResourceType
	}{
		{
			name: "user annotation on the deployment is not reconciled",
			event: func(c *Controller) {
				c.deploymentUpdated(deployment("1", nil, nil, nil), deployment("2", userAnnotation, nil, nil))
			},
		},
		{
			name: "changed user annotation on the deployment is not reconciled",
			event: func(c *Controller) {
				c.deploymentUpdated(deployment("1", userAnnotation, nil, nil),
					deployment("2", otherAnnotation, nil, nil))
			},
		},
		{
			name: "user annotation on the deployment pod template is reconciled",
			event: func(c *Controller) {
				c.deploymentUpdated(deployment("1", nil, nil, nil), deployment("2", nil, userAnnotation, nil))
			},
			wantQueue: 1,
			wantType:  ResourceDeployment,
		},
		{
			name: "user label on the deployment pod template is reconciled",
			event: func(c *Controller) {
				c.deploymentUpdated(deployment("1", nil, nil, nil), deployment("2", nil, nil, userAnnotation))
			},
			wantQueue: 1,
			wantType:  ResourceDeployment,
		},
		{
			name: "user annotation on the daemonset pod template is reconciled",
			event: func(c *Controller) {
				c.daemonsetUpdated(daemonset("1", nil, nil), daemonset("2", userAnnotation, nil))
			},
			wantQueue: 1,
			wantType:  ResourceDaemonSet,
		},
		{
			name: "removed annotation on the daemonset pod template is reconciled",
			event: func(c *Controller) {
				c.daemonsetUpdated(daemonset("1", userAnnotation, nil), daemonset("2", nil, nil))
			},
			wantQueue: 1,
			wantType:  ResourceDaemonSet,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := createTestController()
			t.Cleanup(c.workqueue.ShutDown)

			tc.event(c)
			require.Equal(t, tc.wantQueue, c.workqueue.Len(), "only a real workload change may queue a reconcile")
			if tc.wantQueue == 0 {
				return
			}
			obj, _ := c.workqueue.Get()
			keyItem, ok := obj.(KeyItem)
			require.True(t, ok, "the queued item must be a KeyItem")
			assert.Equal(t, tc.wantType, keyItem.resourceType, "the key must name the workload kind that changed")
		})
	}
}

// TestController_ReconcileTridentNotPresent pins the decisions made when no operator-based installation
// exists: a CR list failure is returned, a CR with Uninstalled status blocks any new installation without
// touching the cluster, and a CR without a namespace is installed into the default namespace.
func TestController_ReconcileTridentNotPresent(t *testing.T) {
	tests := []struct {
		name      string
		crs       []*netappv1.TridentOrchestrator
		setup     func(srv *fakeAPIServer, m *mockK8sClient.MockKubernetesClient)
		assertErr assert.ErrorAssertionFunc
		check     func(t *testing.T, srv *fakeAPIServer)
	}{
		{
			name: "listing CRs fails",
			setup: func(srv *fakeAPIServer, _ *mockK8sClient.MockKubernetesClient) {
				srv.fail(http.MethodGet, torcCollection, http.StatusInternalServerError)
			},
			assertErr: errInternal,
		},
		{
			name: "a CR with uninstalled status blocks a new installation",
			crs: []*netappv1.TridentOrchestrator{
				testTorc("fresh", operatorV1.AppStatusNotInstalled),
				testTorc("old", operatorV1.AppStatusUninstalled),
			},
			assertErr: assert.NoError,
			check: func(t *testing.T, srv *fakeAPIServer) {
				assert.Equal(t, string(operatorV1.AppStatusNotInstalled), srv.getTorc("fresh").Status.Status,
					"no installation may start while an Uninstalled CR exists")
				assert.Zero(t, srv.callCount(http.MethodPut, torcCollection+"/fresh/status"),
					"no CR status may be written while an Uninstalled CR exists")
			},
		},
		{
			name: "a CR without a namespace is installed into the default namespace",
			crs: func() []*netappv1.TridentOrchestrator {
				cr := testTorc("torc", operatorV1.AppStatusNotInstalled)
				cr.Spec.Namespace = ""
				cr.Status.Namespace = ""
				return []*netappv1.TridentOrchestrator{cr}
			}(),
			setup: func(_ *fakeAPIServer, m *mockK8sClient.MockKubernetesClient) {
				m.EXPECT().CheckDeploymentExistsByLabel(installer.TridentCSILabel, true).Return(false, "", nil).Times(1)
			},
			assertErr: errReconcileFailed("in namespace '" + metav1.NamespaceDefault + "'"),
			check: func(t *testing.T, srv *fakeAPIServer) {
				assert.Equal(t, metav1.NamespaceDefault, srv.getTorc("torc").Status.Namespace,
					"the installation must be recorded in the default namespace")
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c, srv, mockK8SClient, _ := newServerBackedController(t)
			for _, cr := range tc.crs {
				srv.put(torcCollection+"/"+cr.Name, cr)
			}
			if tc.setup != nil {
				tc.setup(srv, mockK8SClient)
			}

			tc.assertErr(t, c.reconcileTridentNotPresent(), "the outcome must match the CRs found")
			if tc.check != nil {
				tc.check(t, srv)
			}
		})
	}
}

// TestController_ReconcileTridentPresent_DirectCases pins the cases reconcile cannot reach on its own: a
// failure to list CRs while matching the deployment owner is returned, and an orphaned deployment without
// a namespace is uninstalled from the default namespace.
func TestController_ReconcileTridentPresent_DirectCases(t *testing.T) {
	deploymentKey := KeyItem{keyDetails: TestNamespace + "/" + TestTridentCSIName, resourceType: ResourceDeployment}

	t.Run("listing CRs fails while matching the deployment owner", func(t *testing.T) {
		c, srv, _, _ := newServerBackedController(t)
		srv.fail(http.MethodGet, torcCollection, http.StatusInternalServerError)
		deployments := []appsv1.Deployment{deploymentControlledBy(testTorc("torc", operatorV1.AppStatusInstalled))}

		err := c.reconcileTridentPresent(deploymentKey, deployments, TestNamespace, nil)
		errReconcileFailed("reconcile failed")(t, err, "a CR list failure must fail the reconcile")
		assert.Zero(t, srv.callCount(http.MethodGet, "/api/v1/namespaces/"+TestNamespace+"/resourcequotas"),
			"no uninstall may start when the owner cannot be identified")
	})

	t.Run("orphaned deployment without a namespace is uninstalled from the default namespace", func(t *testing.T) {
		c, srv, _, _ := newServerBackedController(t)
		serveEmptyCluster(srv, metav1.NamespaceDefault)
		deployments := []appsv1.Deployment{deploymentControlledBy(testTorc("gone", operatorV1.AppStatusInstalled))}

		err := c.reconcileTridentPresent(deploymentKey, deployments, "", nil)
		errReconcileIncomplete(t, err, "a completed orphan uninstall must re-run the reconcile")
		assert.Equal(t, 1,
			srv.callCount(http.MethodGet, "/api/v1/namespaces/"+metav1.NamespaceDefault+"/resourcequotas"),
			"the uninstall must run in the default namespace")
	})
}

// TestController_ControllingCRBasedReconcile_StatusWriteFails pins that a status write that fails after the
// uninstall or after a version detection failure is logged and does not change the reconcile result.
func TestController_ControllingCRBasedReconcile_StatusWriteFails(t *testing.T) {
	tests := []struct {
		name      string
		status    operatorV1.AppStatus
		setup     func(srv *fakeAPIServer)
		assertErr assert.ErrorAssertionFunc
	}{
		{
			name:      "uninstalled CR that is gone from the API still completes",
			status:    operatorV1.AppStatusUninstalled,
			setup:     func(srv *fakeAPIServer) { serveEmptyCluster(srv, TestNamespace) },
			assertErr: assert.NoError,
		},
		{
			name:      "version detection failure on a CR that is gone from the API fails the reconcile",
			status:    operatorV1.AppStatusInstalled,
			assertErr: errReconcileFailed(installerVersionErr),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c, srv, _, recorder := newServerBackedController(t)
			if tc.setup != nil {
				tc.setup(srv)
			}

			err := c.controllingCRBasedReconcile(testTorc("gone", tc.status), true)
			tc.assertErr(t, err, "the reconcile result must not depend on the failed status write")
			assert.Empty(t, drainEvents(recorder), "no event may be recorded for a status that was not written")
		})
	}
}

// TestController_InstallTridentAndUpdateStatus_InstallFails pins that an install the installer rejects marks
// the CR Failed with the installer's reason, records a warning, fails the reconcile, and leaves the CRD
// update request in place for the next attempt.
func TestController_InstallTridentAndUpdateStatus_InstallFails(t *testing.T) {
	tests := []struct {
		name       string
		inAPI      bool
		wantEvents int
	}{
		{name: "the CR is marked failed", inAPI: true, wantEvents: 1},
		{name: "the failed status cannot be recorded", inAPI: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c, srv, _, recorder := newServerBackedController(t)
			serveVersion(srv)
			c.crdUpdateNeeded = true
			cr := testTorc("torc", operatorV1.AppStatusInstalling)
			cr.Spec.HTTPRequestTimeout = "ninety-seconds"
			if tc.inAPI {
				srv.put(torcCollection+"/torc", cr)
			}

			err := c.installTridentAndUpdateStatus(*cr, "", false)
			errReconcileFailed("could not parse the http request timeout")(t, err,
				"the installer's reason must fail the reconcile")
			assert.True(t, c.crdUpdateNeeded, "a failed install must keep the CRD update request")
			events := drainEvents(recorder)
			require.Len(t, events, tc.wantEvents, "a warning must be recorded only when the status is written")
			if !tc.inAPI {
				return
			}
			assert.Contains(t, events[0], corev1.EventTypeWarning, "the failed install must record a warning")
			stored := srv.getTorc("torc")
			assert.Equal(t, string(operatorV1.AppStatusFailed), stored.Status.Status, "the CR must be marked Failed")
			assert.Contains(t, stored.Status.Message, "Failed to install Trident",
				"the status message must say the install failed")
		})
	}
}

// SUSPECTED BUG: installTridentAndUpdateStatus clears status.version and status.currentInstallationParams when a reinstall over a running Trident fails.
// Expected: the Failed status keeps the installed version and parameters, as the namespace-check, version-detection and uninstall failure paths do by passing the current values.
// Today: the Failed status is written with version '' and nil spec values, so the CR forgets what is still running.
// Uncomment this test when the fix merges; it fails on the current code and must pass with the fix.
//
// func TestController_InstallTridentAndUpdateStatus_SuspectedBug_FailedUpgradeKeepsInstalledVersion(t *testing.T) {
// 	const installedVersion = "25.06.0"
// 	tests := []struct {
// 		name         string
// 		shouldUpdate bool
// 	}{
// 		{name: "upgrade after a Kubernetes version change", shouldUpdate: true},
// 		{name: "reinstall without a version change", shouldUpdate: false},
// 	}
//
// 	for _, tc := range tests {
// 		t.Run(tc.name, func(t *testing.T) {
// 			c, srv, _, _ := newServerBackedController(t)
// 			serveVersion(srv)
// 			cr := testTorc("torc", operatorV1.AppStatusInstalled)
// 			cr.Status.Version = installedVersion
// 			cr.Status.CurrentInstallationParams = netappv1.TridentOrchestratorSpecValues{
// 				LogFormat: "json", K8sTimeout: "30", HTTPRequestTimeout: "90s",
// 			}
// 			cr.Spec.HTTPRequestTimeout = "ninety-seconds"
// 			srv.put(torcCollection+"/torc", cr)
//
// 			err := c.installTridentAndUpdateStatus(*cr, installedVersion, tc.shouldUpdate)
// 			require.Error(t, err, "the invalid timeout must fail the install")
// 			stored := srv.getTorc("torc")
// 			require.Equal(t, string(operatorV1.AppStatusFailed), stored.Status.Status, "the CR must be marked Failed")
// 			assert.Equal(t, installedVersion, stored.Status.Version,
// 				"the running Trident's version must stay in the status after a failed reinstall")
// 			assert.Equal(t, cr.Status.CurrentInstallationParams, stored.Status.CurrentInstallationParams,
// 				"the running Trident's installation parameters must stay in the status after a failed reinstall")
// 		})
// 	}
// }

// TestController_WarnIfCOSIObjectsAbandoned pins that a warning event is recorded only when COSI is disabled
// and a Trident-installed COSI CRD still holds objects, and that every lookup failure is swallowed without
// an event.
func TestController_WarnIfCOSIObjectsAbandoned(t *testing.T) {
	tridentCRD := func(plural string) *apiextensionv1.CustomResourceDefinition {
		return &apiextensionv1.CustomResourceDefinition{
			ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{cosicrd.ManagedByLabel: cosicrd.ManagedByValue}},
			Spec: apiextensionv1.CustomResourceDefinitionSpec{
				Group: cosicrd.Group, Names: apiextensionv1.CustomResourceDefinitionNames{Plural: plural},
			},
		}
	}
	// onlyBucketClaims installs only the BucketClaim CRD; a lookup that stops at it checks no CRD after it.
	onlyBucketClaims := func(
		m *mockK8sClient.MockKubernetesClient, crd *apiextensionv1.CustomResourceDefinition, stopsAtIt bool,
	) {
		for _, name := range cosicrd.Names() {
			m.EXPECT().CheckCRDExists(name).Return(name == cosicrd.BucketClaimCRDName, nil).Times(1)
			if stopsAtIt && name == cosicrd.BucketClaimCRDName {
				break
			}
		}
		m.EXPECT().GetCRD(cosicrd.BucketClaimCRDName).Return(crd, nil).Times(1)
	}
	bucketClaim := map[string]any{
		"apiVersion": cosicrd.Group + "/" + cosicrd.Version, "kind": "BucketClaim",
		"metadata": map[string]any{"name": "photos", "namespace": "apps"},
	}

	tests := []struct {
		name       string
		enableCOSI bool
		badConfig  bool
		setup      func(srv *fakeAPIServer, m *mockK8sClient.MockKubernetesClient)
		wantLists  int
		wantWarn   bool
	}{
		{name: "COSI enabled skips the check", enableCOSI: true},
		{name: "dynamic client cannot be built", badConfig: true},
		{
			name: "CRD check fails",
			setup: func(_ *fakeAPIServer, m *mockK8sClient.MockKubernetesClient) {
				m.EXPECT().CheckCRDExists(cosicrd.BucketCRDName).Return(false, stderrors.New("discovery down")).Times(1)
			},
		},
		{
			name: "no COSI CRDs installed",
			setup: func(_ *fakeAPIServer, m *mockK8sClient.MockKubernetesClient) {
				for _, name := range cosicrd.Names() {
					m.EXPECT().CheckCRDExists(name).Return(false, nil).Times(1)
				}
			},
		},
		{
			name: "COSI CRD installed by another driver is not listed",
			setup: func(_ *fakeAPIServer, m *mockK8sClient.MockKubernetesClient) {
				foreign := tridentCRD("bucketclaims")
				foreign.Labels = map[string]string{cosicrd.ManagedByLabel: "another-driver"}
				onlyBucketClaims(m, foreign, false)
			},
		},
		{
			name: "Trident COSI CRD without objects",
			setup: func(srv *fakeAPIServer, m *mockK8sClient.MockKubernetesClient) {
				srv.collections[cosiBucketClaimsPath] = "BucketClaimList"
				onlyBucketClaims(m, tridentCRD("bucketclaims"), false)
			},
			wantLists: 1,
		},
		{
			name: "listing COSI objects fails",
			setup: func(srv *fakeAPIServer, m *mockK8sClient.MockKubernetesClient) {
				srv.fail(http.MethodGet, cosiBucketClaimsPath, http.StatusInternalServerError)
				onlyBucketClaims(m, tridentCRD("bucketclaims"), true)
			},
			wantLists: 1,
		},
		{
			name: "abandoned BucketClaim is reported",
			setup: func(srv *fakeAPIServer, m *mockK8sClient.MockKubernetesClient) {
				srv.collections[cosiBucketClaimsPath] = "BucketClaimList"
				srv.put(cosiBucketClaimsPath+"/photos", bucketClaim)
				onlyBucketClaims(m, tridentCRD("bucketclaims"), true)
			},
			wantLists: 1,
			wantWarn:  true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c, srv, mockK8SClient, recorder := newServerBackedController(t)
			if tc.badConfig {
				c.KubeConfig = &rest.Config{
					Host:         srv.server.URL,
					ExecProvider: &clientcmdapi.ExecConfig{Command: "credential-helper"},
					AuthProvider: &clientcmdapi.AuthProviderConfig{Name: "oidc"},
				}
			}
			if tc.setup != nil {
				tc.setup(srv, mockK8SClient)
			}
			cr := testTorc("torc", operatorV1.AppStatusInstalled)
			cr.Spec.EnableCOSI = tc.enableCOSI

			c.warnIfCOSIObjectsAbandoned(cr)
			assert.Equal(t, tc.wantLists, srv.callCount(http.MethodGet, cosiBucketClaimsPath),
				"COSI objects may be listed only under a Trident-installed CRD")
			events := drainEvents(recorder)
			if !tc.wantWarn {
				assert.Empty(t, events, "no warning may be recorded unless COSI objects are abandoned")
				return
			}
			require.Len(t, events, 1, "abandoned COSI objects must be reported once")
			assert.Contains(t, events[0], corev1.EventTypeWarning, "the report must be a warning")
			assert.Contains(t, events[0], "COSI is disabled", "the warning must name the disabled COSI flag")
		})
	}
}

// TestController_UninstallTridentAndUpdateStatus_InstallerRuns pins the uninstall outcomes once the installer
// initializes: a clean uninstall marks the CR Uninstalled (noting removed CRDs after a CRD wipeout), a failed
// wipeout returns its error without the Uninstalled status, and a failure inside the uninstall marks the CR
// Failed.
func TestController_UninstallTridentAndUpdateStatus_InstallerRuns(t *testing.T) {
	tests := []struct {
		name        string
		wipeout     []string
		setup       func(srv *fakeAPIServer)
		assertErr   assert.ErrorAssertionFunc
		wantStatus  operatorV1.AppStatus
		wantMessage string
	}{
		{
			name:        "uninstall completes",
			assertErr:   assert.NoError,
			wantStatus:  operatorV1.AppStatusUninstalled,
			wantMessage: "Uninstalled Trident" + UninstallationNote,
		},
		{
			name:        "uninstall with a CRD wipeout notes the removed CRDs",
			wipeout:     []string{"CRDs"},
			assertErr:   assert.NoError,
			wantStatus:  operatorV1.AppStatusUninstalled,
			wantMessage: "Uninstalled Trident and removed CRDs" + UninstallationNote,
		},
		{
			name:    "CRD wipeout fails after the uninstall",
			wipeout: []string{"crds"},
			setup: func(srv *fakeAPIServer) {
				srv.fail(http.MethodGet, cosiBucketCRDPath, http.StatusInternalServerError)
			},
			assertErr:   errReconcileFailed("error removing CRDs"),
			wantStatus:  operatorV1.AppStatusUninstalling,
			wantMessage: "Uninstalling Trident",
		},
		{
			name: "uninstall fails part way",
			setup: func(srv *fakeAPIServer) {
				srv.fail(http.MethodGet, "/api/v1/namespaces/"+TestNamespace+"/resourcequotas",
					http.StatusInternalServerError)
			},
			assertErr:   errReconcileFailed("could not delete Trident resource quota"),
			wantStatus:  operatorV1.AppStatusFailed,
			wantMessage: "Failed to uninstall Trident",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c, srv, _, _ := newServerBackedController(t)
			serveEmptyCluster(srv, TestNamespace)
			if tc.setup != nil {
				tc.setup(srv)
			}
			cr := testTorc("torc", operatorV1.AppStatusInstalled)
			cr.Spec.Wipeout = tc.wipeout
			srv.put(torcCollection+"/torc", cr)

			_, err := c.uninstallTridentAndUpdateStatus(*cr, "25.06.0")
			tc.assertErr(t, err, "the uninstall must report why it stopped")
			stored := srv.getTorc("torc")
			require.NotNil(t, stored, "the CR must still exist on the server")
			assert.Equal(t, string(tc.wantStatus), stored.Status.Status, "the CR status must match the outcome")
			assert.Contains(t, stored.Status.Message, tc.wantMessage, "the status message must match the outcome")
		})
	}
}

// TestController_UninstallTridentAll_InstallerRuns pins that an uninstall over an empty cluster succeeds and
// removes the CSI driver, and that a failure inside the uninstall is returned before anything is deleted.
func TestController_UninstallTridentAll_InstallerRuns(t *testing.T) {
	tests := []struct {
		name        string
		setup       func(srv *fakeAPIServer)
		assertErr   assert.ErrorAssertionFunc
		wantDeletes int
	}{
		{name: "empty cluster uninstalls cleanly", assertErr: assert.NoError, wantDeletes: 1},
		{
			name: "listing resource quotas fails",
			setup: func(srv *fakeAPIServer) {
				srv.fail(http.MethodGet, "/api/v1/namespaces/"+TestNamespace+"/resourcequotas",
					http.StatusInternalServerError)
			},
			assertErr: errContains("could not delete Trident resource quota"),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c, srv, _, _ := newServerBackedController(t)
			serveEmptyCluster(srv, TestNamespace)
			if tc.setup != nil {
				tc.setup(srv)
			}

			tc.assertErr(t, c.uninstallTridentAll(TestNamespace), "the uninstall must report its outcome")
			assert.Equal(t, tc.wantDeletes, srv.callCount(http.MethodDelete, csiDriverPath),
				"the CSI driver must be deleted only by an uninstall that gets that far")
		})
	}
}

// TestController_ObliviateCRDs pins that a CRD wipeout succeeds on a cluster without Trident CRDs and
// returns the error when a COSI CRD cannot be looked up or the installer cannot start.
func TestController_ObliviateCRDs(t *testing.T) {
	tests := []struct {
		name      string
		setup     func(srv *fakeAPIServer)
		assertErr assert.ErrorAssertionFunc
	}{
		{name: "no Trident CRDs to remove", setup: serveVersion, assertErr: assert.NoError},
		{
			name: "COSI CRD lookup fails",
			setup: func(srv *fakeAPIServer) {
				serveVersion(srv)
				srv.fail(http.MethodGet, cosiBucketCRDPath, http.StatusInternalServerError)
			},
			assertErr: errContains("could not retrieve COSI CRD " + cosicrd.BucketCRDName),
		},
		{name: "installer cannot start", assertErr: errContains(installerVersionErr)},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c, srv, _, _ := newServerBackedController(t)
			if tc.setup != nil {
				tc.setup(srv)
			}

			tc.assertErr(t, c.obliviateCRDs(*testTorc("torc", operatorV1.AppStatusUninstalled)),
				"the CRD wipeout must report its outcome")
		})
	}
}

// TestController_RemoveNonTorcBasedCSIInstallation_Uninstall pins that a CSI installation not made by a
// TridentOrchestrator is uninstalled from its own namespace with an event before and after, and that a
// failed uninstall marks the CR Failed and fails the reconcile.
func TestController_RemoveNonTorcBasedCSIInstallation_Uninstall(t *testing.T) {
	const legacyNamespace = "trident-legacy"

	tests := []struct {
		name       string
		inAPI      bool
		emptyNS    bool
		assertErr  assert.ErrorAssertionFunc
		wantEvents []string
		wantStatus operatorV1.AppStatus
	}{
		{
			name:       "legacy installation is removed",
			inAPI:      true,
			emptyNS:    true,
			assertErr:  assert.NoError,
			wantEvents: []string{"found in the namespace '" + legacyNamespace + "'", "installation removed"},
			wantStatus: operatorV1.AppStatusInstalling,
		},
		{
			name:       "legacy uninstall fails and marks the CR failed",
			inAPI:      true,
			assertErr:  errReconcileFailed(installerVersionErr),
			wantEvents: []string{"found in the namespace '" + legacyNamespace + "'", "failed to remove existing"},
			wantStatus: operatorV1.AppStatusFailed,
		},
		{
			name:       "legacy uninstall fails and the failed status cannot be written",
			assertErr:  errReconcileFailed(installerVersionErr),
			wantEvents: []string{"found in the namespace '" + legacyNamespace + "'"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c, srv, mockK8SClient, recorder := newServerBackedController(t)
			if tc.emptyNS {
				serveEmptyCluster(srv, legacyNamespace)
			}
			mockK8SClient.EXPECT().CheckDeploymentExistsByLabel(installer.TridentCSILabel, true).
				Return(true, legacyNamespace, nil).Times(1)
			cr := testTorc("torc", operatorV1.AppStatusInstalling)
			if tc.inAPI {
				srv.put(torcCollection+"/torc", cr)
			}

			tc.assertErr(t, c.removeNonTorcBasedCSIInstallation(cr), "the removal must report its outcome")
			events := drainEvents(recorder)
			require.Len(t, events, len(tc.wantEvents), "each step of the removal must record one event")
			for i, want := range tc.wantEvents {
				assert.Contains(t, events[i], want, "the events must describe the removal in order")
			}
			if tc.inAPI {
				assert.Equal(t, string(tc.wantStatus), srv.getTorc("torc").Status.Status,
					"only a failed removal may change the CR status")
			}
		})
	}
}
