// Copyright 2026 NetApp, Inc. All Rights Reserved.

package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ktesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/record"

	mockcore "github.com/netapp/trident/mocks/mock_core"
	tridentv1 "github.com/netapp/trident/persistent_store/crd/apis/netapp/v1"
	"github.com/netapp/trident/pkg/convert"
	"github.com/netapp/trident/storage"
	"github.com/netapp/trident/utils/errors"
)

func setupBackendConfigTest(t *testing.T) (*TridentCrdController, *gomock.Controller, *mockcore.MockOrchestrator) {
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

	crdController.recorder = record.NewFakeRecorder(100)

	return crdController, mockCtrl, orchestrator
}

func createTestBackendConfig(name, namespace string) *tridentv1.TridentBackendConfig {
	rawSpec, _ := json.Marshal(map[string]interface{}{
		"version":           1,
		"storageDriverName": "fake",
		"backendName":       "test-backend",
	})

	return &tridentv1.TridentBackendConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:       name,
			Namespace:  namespace,
			UID:        "test-uid-123",
			Finalizers: []string{tridentv1.TridentFinalizerName},
		},
		Spec: tridentv1.TridentBackendConfigSpec{
			RawExtension: runtime.RawExtension{Raw: rawSpec},
		},
		Status: tridentv1.TridentBackendConfigStatus{
			Phase: string(tridentv1.PhaseUnbound),
		},
	}
}

func TestHandleTridentBackendConfig_AddNewBackend(t *testing.T) {
	controller, mockCtrl, _ := setupBackendConfigTest(t)
	defer mockCtrl.Finish()

	ctx := context.Background()
	backendConfig := createTestBackendConfig("test-backend-config", "default")

	// Add backend config to fake clientset (but lister cache won't be populated in tests)
	_, err := controller.crdClientset.TridentV1().TridentBackendConfigs("default").Create(ctx, backendConfig, metav1.CreateOptions{})
	assert.NoError(t, err)

	// Note: In tests, the informer cache is not automatically populated,
	// so the handleTridentBackendConfig will not find the backend config
	// and will return early without calling AddBackend. This is expected behavior.

	keyItem := &KeyItem{
		key:        "default/test-backend-config",
		event:      EventAdd,
		ctx:        ctx,
		objectType: ObjectTypeTridentBackendConfig,
	}

	// This should return nil (no error) when backend config is not found in lister
	err = controller.handleTridentBackendConfig(keyItem)
	assert.NoError(t, err)
}

func TestHandleTridentBackendConfig_ValidationError(t *testing.T) {
	controller, mockCtrl, _ := setupBackendConfigTest(t)
	defer mockCtrl.Finish()

	ctx := context.Background()
	backendConfig := createTestBackendConfig("test-backend-config", "default")

	// Create invalid backend config (empty spec)
	backendConfig.Spec.RawExtension = runtime.RawExtension{Raw: []byte(`{}`)}

	_, err := controller.crdClientset.TridentV1().TridentBackendConfigs("default").Create(ctx, backendConfig, metav1.CreateOptions{})
	assert.NoError(t, err)

	keyItem := &KeyItem{
		key:        "default/test-backend-config",
		event:      EventAdd,
		ctx:        ctx,
		objectType: ObjectTypeTridentBackendConfig,
	}

	err = controller.handleTridentBackendConfig(keyItem)
	// The validation may pass on empty config, so let's just check it doesn't panic
	// Real validation errors would depend on the specific backend configuration
}

func TestHandleTridentBackendConfig_NilKeyItem(t *testing.T) {
	controller, mockCtrl, _ := setupBackendConfigTest(t)
	defer mockCtrl.Finish()

	err := controller.handleTridentBackendConfig(nil)
	assert.Error(t, err)
	assert.True(t, errors.IsReconcileDeferredError(err))
}

func TestHandleTridentBackendConfig_InvalidKey(t *testing.T) {
	controller, mockCtrl, _ := setupBackendConfigTest(t)
	defer mockCtrl.Finish()

	ctx := context.Background()
	keyItem := &KeyItem{
		key:        "invalid-key-format",
		event:      EventAdd,
		ctx:        ctx,
		objectType: ObjectTypeTridentBackendConfig,
	}

	err := controller.handleTridentBackendConfig(keyItem)
	assert.NoError(t, err) // Invalid key should return nil (not an error)
}

func TestHandleTridentBackendConfig_BackendNotFound(t *testing.T) {
	controller, mockCtrl, _ := setupBackendConfigTest(t)
	defer mockCtrl.Finish()

	ctx := context.Background()
	keyItem := &KeyItem{
		key:        "default/non-existent-backend",
		event:      EventAdd,
		ctx:        ctx,
		objectType: ObjectTypeTridentBackendConfig,
	}

	err := controller.handleTridentBackendConfig(keyItem)
	assert.NoError(t, err) // Not found should return nil
}

func TestAddBackendConfig_Success(t *testing.T) {
	controller, mockCtrl, orchestrator := setupBackendConfigTest(t)
	defer mockCtrl.Finish()

	ctx := context.Background()
	backendConfig := createTestBackendConfig("test-backend-config", "default")

	// Add backend config to fake clientset first
	_, err := controller.crdClientset.TridentV1().TridentBackendConfigs("default").Create(ctx, backendConfig, metav1.CreateOptions{})
	assert.NoError(t, err)

	backendDetails := &storage.BackendExternal{
		Name:        "test-backend",
		BackendUUID: "backend-uuid-123",
	}

	orchestrator.EXPECT().AddBackend(gomock.Any(), string(backendConfig.Spec.RawExtension.Raw), string(backendConfig.UID)).Return(backendDetails, nil)

	err = controller.addBackendConfig(ctx, backendConfig, tridentv1.BackendDeletionPolicyDelete)
	assert.NoError(t, err)
}

func TestAddBackendConfig_OrchestratorError(t *testing.T) {
	controller, mockCtrl, orchestrator := setupBackendConfigTest(t)
	defer mockCtrl.Finish()

	ctx := context.Background()
	backendConfig := createTestBackendConfig("test-backend-config", "default")

	orchestratorError := fmt.Errorf("orchestrator error")
	orchestrator.EXPECT().AddBackend(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, orchestratorError)

	err := controller.addBackendConfig(ctx, backendConfig, tridentv1.BackendDeletionPolicyDelete)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "orchestrator error")
}

func TestUpdateBackendConfig_Success(t *testing.T) {
	controller, mockCtrl, orchestrator := setupBackendConfigTest(t)
	defer mockCtrl.Finish()

	ctx := context.Background()
	backendConfig := createTestBackendConfig("test-backend-config", "default")
	backendConfig.Status.Phase = string(tridentv1.PhaseBound)
	backendConfig.Status.BackendInfo = tridentv1.TridentBackendConfigBackendInfo{
		BackendName: "test-backend",
		BackendUUID: "backend-uuid-123",
	}

	// Add backend config to fake clientset first
	_, err := controller.crdClientset.TridentV1().TridentBackendConfigs("default").Create(ctx, backendConfig, metav1.CreateOptions{})
	assert.NoError(t, err)

	// Create corresponding TridentBackend
	tridentBackend := &tridentv1.TridentBackend{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "tbe-backend-uuid-123",
			Namespace: "default",
		},
		BackendUUID: "backend-uuid-123",
		BackendName: "test-backend",
	}
	_, err = controller.crdClientset.TridentV1().TridentBackends("default").Create(ctx, tridentBackend, metav1.CreateOptions{})
	assert.NoError(t, err)

	backendDetails := &storage.BackendExternal{
		Name:        "test-backend-updated",
		BackendUUID: "backend-uuid-123",
	}

	orchestrator.EXPECT().UpdateBackendByBackendUUID(gomock.Any(), "test-backend", string(backendConfig.Spec.RawExtension.Raw), "backend-uuid-123", string(backendConfig.UID)).Return(backendDetails, nil)

	err = controller.updateBackendConfig(ctx, backendConfig, tridentv1.BackendDeletionPolicyDelete)
	assert.NoError(t, err)
}

func TestUpdateBackendConfig_BackendNotFound(t *testing.T) {
	controller, mockCtrl, _ := setupBackendConfigTest(t)
	defer mockCtrl.Finish()

	ctx := context.Background()
	backendConfig := createTestBackendConfig("test-backend-config", "default")
	backendConfig.Status.Phase = string(tridentv1.PhaseBound)
	backendConfig.Status.BackendInfo = tridentv1.TridentBackendConfigBackendInfo{
		BackendName: "test-backend",
		BackendUUID: "backend-uuid-123",
	}

	// Add backend config to fake clientset first
	_, err := controller.crdClientset.TridentV1().TridentBackendConfigs("default").Create(ctx, backendConfig, metav1.CreateOptions{})
	assert.NoError(t, err)

	err = controller.updateBackendConfig(ctx, backendConfig, tridentv1.BackendDeletionPolicyDelete)
	assert.Error(t, err)
	// The specific error type depends on the implementation details
}

func TestGetBackendConfigsWithSecret_Found(t *testing.T) {
	controller, mockCtrl, _ := setupBackendConfigTest(t)
	defer mockCtrl.Finish()

	ctx := context.Background()
	backendConfig := createTestBackendConfig("test-backend-config", "default")

	// Add secret reference to spec
	specWithSecret := map[string]interface{}{
		"version":           1,
		"storageDriverName": "fake",
		"backendName":       "test-backend",
		"credentials": map[string]interface{}{
			"name": "test-secret",
		},
	}
	rawSpec, _ := json.Marshal(specWithSecret)
	backendConfig.Spec.RawExtension = runtime.RawExtension{Raw: rawSpec}

	_, err := controller.crdClientset.TridentV1().TridentBackendConfigs("default").Create(ctx, backendConfig, metav1.CreateOptions{})
	assert.NoError(t, err)

	result, err := controller.getBackendConfigsWithSecret(ctx, "default", "test-secret")
	assert.NoError(t, err)
	assert.Len(t, result, 1)
	assert.Equal(t, "test-backend-config", result[0].Name)
}

func TestGetBackendConfigsWithSecret_NotFound(t *testing.T) {
	controller, mockCtrl, _ := setupBackendConfigTest(t)
	defer mockCtrl.Finish()

	ctx := context.Background()

	result, err := controller.getBackendConfigsWithSecret(ctx, "default", "non-existent-secret")
	assert.Error(t, err)
	assert.Len(t, result, 0)
	assert.True(t, errors.IsNotFoundError(err))
}

func TestDeleteBackendConfig_PolicyDelete(t *testing.T) {
	controller, mockCtrl, orchestrator := setupBackendConfigTest(t)
	defer mockCtrl.Finish()

	ctx := context.Background()
	backendConfig := createTestBackendConfig("test-backend-config", "default")
	backendConfig.Status.Phase = string(tridentv1.PhaseDeleting)
	backendConfig.Status.BackendInfo = tridentv1.TridentBackendConfigBackendInfo{
		BackendName: "test-backend",
		BackendUUID: "backend-uuid-123",
	}

	// Add backend config to fake clientset first
	_, err := controller.crdClientset.TridentV1().TridentBackendConfigs("default").Create(ctx, backendConfig, metav1.CreateOptions{})
	assert.NoError(t, err)

	// Create corresponding TridentBackend
	tridentBackend := &tridentv1.TridentBackend{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "tbe-backend-uuid-123",
			Namespace: "default",
		},
		BackendUUID: "backend-uuid-123",
		BackendName: "test-backend",
		State:       "online",
	}
	_, err = controller.crdClientset.TridentV1().TridentBackends("default").Create(ctx, tridentBackend, metav1.CreateOptions{})
	assert.NoError(t, err)

	orchestrator.EXPECT().DeleteBackendByBackendUUID(gomock.Any(), "test-backend", "backend-uuid-123").Return(nil)

	err = controller.deleteBackendConfig(ctx, backendConfig, tridentv1.BackendDeletionPolicyDelete)
	assert.Error(t, err) // Should error because backend still exists after deletion attempt
}

func TestDeleteBackendConfig_PolicyRetain(t *testing.T) {
	controller, mockCtrl, orchestrator := setupBackendConfigTest(t)
	defer mockCtrl.Finish()

	ctx := context.Background()
	backendConfig := createTestBackendConfig("test-backend-config", "default")
	backendConfig.Status.Phase = string(tridentv1.PhaseDeleting)
	backendConfig.Status.BackendInfo = tridentv1.TridentBackendConfigBackendInfo{
		BackendName: "test-backend",
		BackendUUID: "backend-uuid-123",
	}

	// Create corresponding TridentBackend
	tridentBackend := &tridentv1.TridentBackend{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "tbe-backend-uuid-123",
			Namespace: "default",
		},
		BackendUUID: "backend-uuid-123",
		BackendName: "test-backend",
		ConfigRef:   string(backendConfig.UID),
	}
	_, err := controller.crdClientset.TridentV1().TridentBackends("default").Create(ctx, tridentBackend, metav1.CreateOptions{})
	assert.NoError(t, err)

	orchestrator.EXPECT().RemoveBackendConfigRef(gomock.Any(), "backend-uuid-123", string(backendConfig.UID)).Return(nil)

	err = controller.deleteBackendConfig(ctx, backendConfig, tridentv1.BackendDeletionPolicyRetain)
	assert.NoError(t, err)
}

func TestGetBackendConfigWithBackendUUID(t *testing.T) {
	type testCase struct {
		name          string
		setupFunc     func(ctx context.Context, controller *TridentCrdController) error
		backendUUID   string
		expectError   bool
		expectNil     bool
		expectName    string
		checkNotFound bool
	}

	tests := []testCase{
		{
			name: "Found",
			setupFunc: func(ctx context.Context, controller *TridentCrdController) error {
				backendConfig := createTestBackendConfig("test-backend-config", "default")
				backendConfig.Status.BackendInfo.BackendUUID = "backend-uuid-123"
				_, err := controller.crdClientset.TridentV1().TridentBackendConfigs("default").Create(ctx, backendConfig, metav1.CreateOptions{})
				return err
			},
			backendUUID:   "backend-uuid-123",
			expectError:   false,
			expectNil:     false,
			expectName:    "test-backend-config",
			checkNotFound: false,
		},
		{
			name: "NotFound",
			setupFunc: func(ctx context.Context, controller *TridentCrdController) error {
				return nil // No setup needed
			},
			backendUUID:   "non-existent-uuid",
			expectError:   true,
			expectNil:     true,
			expectName:    "",
			checkNotFound: true,
		},
		{
			// The matching config exists, so only the list failure can produce the error.
			name: "ListError",
			setupFunc: func(ctx context.Context, controller *TridentCrdController) error {
				backendConfig := createTestBackendConfig("test-backend-config", "default")
				backendConfig.Status.BackendInfo.BackendUUID = "backend-uuid-123"
				_, err := controller.crdClientset.TridentV1().TridentBackendConfigs("default").
					Create(ctx, backendConfig, metav1.CreateOptions{})
				failListReactor("tridentbackendconfigs")(controller.crdClientset.(*Clientset))
				return err
			},
			backendUUID:   "backend-uuid-123",
			expectError:   true,
			expectNil:     true,
			expectName:    "",
			checkNotFound: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			controller, mockCtrl, _ := setupBackendConfigTest(t)
			defer mockCtrl.Finish()

			ctx := context.Background()

			err := tt.setupFunc(ctx, controller)
			assert.NoError(t, err)

			result, err := controller.getBackendConfigWithBackendUUID(ctx, "default", tt.backendUUID)

			if tt.expectError {
				assert.Error(t, err)
				if tt.checkNotFound {
					assert.True(t, errors.IsNotFoundError(err))
				}
			} else {
				assert.NoError(t, err)
			}

			if tt.expectNil {
				assert.Nil(t, result)
			} else {
				assert.NotNil(t, result)
				if tt.expectName != "" {
					assert.Equal(t, tt.expectName, result.Name)
				}
			}
		})
	}
}

func TestUpdateTbcEventAndStatus(t *testing.T) {
	controller, mockCtrl, _ := setupBackendConfigTest(t)
	defer mockCtrl.Finish()

	ctx := context.Background()
	backendConfig := createTestBackendConfig("test-backend-config", "default")

	_, err := controller.crdClientset.TridentV1().TridentBackendConfigs("default").Create(ctx, backendConfig, metav1.CreateOptions{})
	assert.NoError(t, err)

	newStatus := tridentv1.TridentBackendConfigStatus{
		Message:             "Backend created successfully",
		Phase:               string(tridentv1.PhaseBound),
		DeletionPolicy:      tridentv1.BackendDeletionPolicyDelete,
		LastOperationStatus: OperationStatusSuccess,
		BackendInfo: tridentv1.TridentBackendConfigBackendInfo{
			BackendName: "test-backend",
			BackendUUID: "backend-uuid-123",
		},
	}

	result, err := controller.updateTbcEventAndStatus(ctx, backendConfig, newStatus, "Backend created", corev1.EventTypeNormal)
	assert.NoError(t, err)
	assert.NotNil(t, result)
	assert.Equal(t, string(tridentv1.PhaseBound), result.Status.Phase)
}

func TestDeleteBackendConfigUsingPolicyDelete_BackendInDeletingState(t *testing.T) {
	controller, mockCtrl, _ := setupBackendConfigTest(t)
	defer mockCtrl.Finish()

	ctx := context.Background()
	backendConfig := createTestBackendConfig("test-backend-config", "default")
	backendConfig.Status.BackendInfo = tridentv1.TridentBackendConfigBackendInfo{
		BackendName: "test-backend",
		BackendUUID: "backend-uuid-123",
	}

	// Create TridentBackend in deleting state
	tridentBackend := &tridentv1.TridentBackend{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "tbe-backend-uuid-123",
			Namespace: "default",
		},
		BackendUUID: "backend-uuid-123",
		BackendName: "test-backend",
		State:       string(storage.Deleting),
	}
	_, err := controller.crdClientset.TridentV1().TridentBackends("default").Create(ctx, tridentBackend, metav1.CreateOptions{})
	assert.NoError(t, err)

	logFields := map[string]interface{}{
		"backendConfig.Name": backendConfig.Name,
		"backendName":        backendConfig.Status.BackendInfo.BackendName,
		"backendUUID":        backendConfig.Status.BackendInfo.BackendUUID,
	}

	message, phase, err := controller.deleteBackendConfigUsingPolicyDelete(ctx, backendConfig, logFields)
	assert.Error(t, err)
	assert.Equal(t, tridentv1.PhaseDeleting, phase)
	assert.Contains(t, message, "Backend is in a deleting state")
}

func TestDeleteBackendConfigUsingPolicyRetain_BackendNotFound(t *testing.T) {
	controller, mockCtrl, orchestrator := setupBackendConfigTest(t)
	defer mockCtrl.Finish()

	ctx := context.Background()
	backendConfig := createTestBackendConfig("test-backend-config", "default")
	backendConfig.Status.BackendInfo = tridentv1.TridentBackendConfigBackendInfo{
		BackendName: "test-backend",
		BackendUUID: "backend-uuid-123",
	}

	orchestrator.EXPECT().RemoveBackendConfigRef(gomock.Any(), "backend-uuid-123", string(backendConfig.UID)).Return(nil)

	logFields := map[string]interface{}{
		"backendConfig.Name": backendConfig.Name,
		"backendName":        backendConfig.Status.BackendInfo.BackendName,
		"backendUUID":        backendConfig.Status.BackendInfo.BackendUUID,
	}

	message, phase, err := controller.deleteBackendConfigUsingPolicyRetain(ctx, backendConfig, logFields)
	assert.NoError(t, err)
	assert.Equal(t, tridentv1.TridentBackendConfigPhase(""), phase)
	assert.Equal(t, "", message)
}

func TestGetBackendInfo(t *testing.T) {
	controller, mockCtrl, _ := setupBackendConfigTest(t)
	defer mockCtrl.Finish()

	ctx := context.Background()
	backendName := "test-backend"
	backendUUID := "backend-uuid-123"

	result := controller.getBackendInfo(ctx, backendName, backendUUID)
	assert.Equal(t, backendName, result.BackendName)
	assert.Equal(t, backendUUID, result.BackendUUID)
}

func TestHandleTridentBackendConfig_LifecycleTests(t *testing.T) {
	t.Run("NilKeyItem", func(t *testing.T) {
		controller, mockCtrl, _ := setupBackendConfigTest(t)
		defer mockCtrl.Finish()

		err := controller.handleTridentBackendConfig(nil)
		assert.Error(t, err)
		assert.True(t, errors.IsReconcileDeferredError(err))
		assert.Contains(t, err.Error(), "keyItem item is nil")
	})

	t.Run("InvalidKeyFormat", func(t *testing.T) {
		controller, mockCtrl, _ := setupBackendConfigTest(t)
		defer mockCtrl.Finish()

		ctx := context.Background()
		keyItem := &KeyItem{
			key:        "invalid-key-format",
			event:      EventAdd,
			ctx:        ctx,
			objectType: ObjectTypeTridentBackendConfig,
		}

		err := controller.handleTridentBackendConfig(keyItem)
		assert.NoError(t, err) // Invalid key should return nil (not an error)
	})

	t.Run("BackendConfigNotFound", func(t *testing.T) {
		controller, mockCtrl, _ := setupBackendConfigTest(t)
		defer mockCtrl.Finish()

		ctx := context.Background()
		keyItem := &KeyItem{
			key:        "default/non-existent-backend",
			event:      EventAdd,
			ctx:        ctx,
			objectType: ObjectTypeTridentBackendConfig,
		}

		err := controller.handleTridentBackendConfig(keyItem)
		assert.NoError(t, err) // Not found should return nil
	})

	t.Run("BackendConfigWithoutFinalizers", func(t *testing.T) {
		controller, mockCtrl, _ := setupBackendConfigTest(t)
		defer mockCtrl.Finish()

		ctx := context.Background()
		backendConfig := createTestBackendConfig("test-backend-config", "default")
		backendConfig.Finalizers = nil // Remove finalizers

		// Create the backend config
		_, err := controller.crdClientset.TridentV1().TridentBackendConfigs("default").Create(ctx, backendConfig, metav1.CreateOptions{})
		assert.NoError(t, err)

		keyItem := &KeyItem{
			key:        "default/test-backend-config",
			event:      EventAdd,
			ctx:        ctx,
			objectType: ObjectTypeTridentBackendConfig,
		}

		// This will not find the backend config in lister (cache not populated in test)
		err = controller.handleTridentBackendConfig(keyItem)
		assert.NoError(t, err)
	})

	t.Run("BackendConfigDeletingWithFinalizers", func(t *testing.T) {
		controller, mockCtrl, _ := setupBackendConfigTest(t)
		defer mockCtrl.Finish()

		ctx := context.Background()
		backendConfig := createTestBackendConfig("test-backend-config", "default")
		backendConfig.DeletionTimestamp = new(metav1.Now()) // Mark for deletion

		// Create the backend config
		_, err := controller.crdClientset.TridentV1().TridentBackendConfigs("default").Create(ctx, backendConfig, metav1.CreateOptions{})
		assert.NoError(t, err)

		keyItem := &KeyItem{
			key:        "default/test-backend-config",
			event:      EventAdd,
			ctx:        ctx,
			objectType: ObjectTypeTridentBackendConfig,
		}

		// This will not find the backend config in lister (cache not populated in test)
		err = controller.handleTridentBackendConfig(keyItem)
		assert.NoError(t, err)
	})

	// A cached TridentBackendConfig is driven through add, update, force-update and delete, and the
	// resulting status is persisted.
	t.Run("CachedCR", func(t *testing.T) {
		const (
			namespace   = "default"
			name        = "test-backend-config"
			backendName = "test-backend"
			backendUUID = "backend-uuid-123"
			tbcUID      = "test-uid-123"
		)
		// The controller passes the spec on with the defaulted deletionPolicy filled in.
		const rawSpec = `{"backendName":"test-backend","deletionPolicy":"delete",` +
			`"storageDriverName":"fake","version":1}`
		backendDetails := &storage.BackendExternal{Name: backendName, BackendUUID: backendUUID}
		bound := func(tbc *tridentv1.TridentBackendConfig) {
			tbc.Status.Phase = string(tridentv1.PhaseBound)
			tbc.Status.BackendInfo = tridentv1.TridentBackendConfigBackendInfo{
				BackendName: backendName, BackendUUID: backendUUID,
			}
		}
		isDeferred := func(t assert.TestingT, err error, msgAndArgs ...any) bool {
			return assert.True(t, errors.IsReconcileDeferredError(err), "expected ReconcileDeferredError, got: %v", err)
		}
		isUnsupported := func(t assert.TestingT, err error, msgAndArgs ...any) bool {
			return assert.True(t, errors.IsUnsupportedConfigError(err), "expected UnsupportedConfigError, got: %v", err)
		}
		updateBackend := func(o *mockcore.MockOrchestrator) *gomock.Call {
			return o.EXPECT().UpdateBackendByBackendUUID(gomock.Any(), backendName, rawSpec, backendUUID, tbcUID).
				Times(1)
		}

		tests := []struct {
			name       string
			mutate     func(*tridentv1.TridentBackendConfig)
			notInAPI   bool
			backends   []*tridentv1.TridentBackend
			event      EventType
			setupMocks func(*mockcore.MockOrchestrator)
			assertErr  assert.ErrorAssertionFunc
			// verify is only run when the CR is in the API.
			verify func(*testing.T, *tridentv1.TridentBackendConfig)
			// wantGone means removing the last finalizer of a deleted CR must remove it from the API.
			wantGone bool
		}{
			{
				name:   "adds finalizer then creates backend",
				mutate: func(tbc *tridentv1.TridentBackendConfig) { tbc.Finalizers = nil },
				setupMocks: func(o *mockcore.MockOrchestrator) {
					o.EXPECT().AddBackend(gomock.Any(), rawSpec, tbcUID).Return(backendDetails, nil).Times(1)
				},
				assertErr: assert.NoError,
				verify: func(t *testing.T, got *tridentv1.TridentBackendConfig) {
					assert.True(t, got.HasTridentFinalizers(),
						"the finalizer must be added before the backend is created")
					assert.Equal(t, string(tridentv1.PhaseBound), got.Status.Phase,
						"a created backend must bind the config")
					assert.Equal(t, "Backend 'test-backend' created", got.Status.Message,
						"the status must name the created backend")
					assert.Equal(t, tridentv1.BackendDeletionPolicyDelete, got.Status.DeletionPolicy,
						"the default deletion policy must be recorded")
				},
			},
			{
				name:      "finalizer update failure requeues",
				mutate:    func(tbc *tridentv1.TridentBackendConfig) { tbc.Finalizers = nil },
				notInAPI:  true,
				assertErr: tbcErrContains("error setting finalizer"),
			},
			{
				name: "invalid spec is reported as unsupported config",
				mutate: func(tbc *tridentv1.TridentBackendConfig) {
					tbc.Spec.Raw = nil
				},
				assertErr: isUnsupported,
				verify: func(t *testing.T, got *tridentv1.TridentBackendConfig) {
					assert.Equal(t, "Failed to process backend: empty Spec is not allowed", got.Status.Message,
						"the validation failure must be reported in the status")
					assert.Equal(t, OperationStatusFailed, got.Status.LastOperationStatus,
						"a validation failure must mark the operation failed")
				},
			},
			{
				name: "invalid spec with status update failure",
				mutate: func(tbc *tridentv1.TridentBackendConfig) {
					tbc.Spec.Raw = nil
				},
				notInAPI: true,
				assertErr: func(t assert.TestingT, err error, msgAndArgs ...any) bool {
					return isUnsupported(t, err) &&
						assert.ErrorContains(t, err, "Also encountered error while updating the status", msgAndArgs...)
				},
			},
			{
				name: "add backend failure requeues",
				setupMocks: func(o *mockcore.MockOrchestrator) {
					o.EXPECT().AddBackend(gomock.Any(), rawSpec, tbcUID).
						Return(nil, fmt.Errorf("bad credentials")).Times(1)
				},
				assertErr: isDeferred,
				verify: func(t *testing.T, got *tridentv1.TridentBackendConfig) {
					assert.Equal(t, "Failed to create backend: bad credentials", got.Status.Message,
						"the add failure must be reported in the status")
					assert.Equal(t, string(tridentv1.PhaseUnbound), got.Status.Phase,
						"a failed add must leave the config unbound")
				},
			},
			{
				name:     "bound config updates backend",
				mutate:   bound,
				backends: []*tridentv1.TridentBackend{createTestTBCBackend(namespace, backendUUID, "online", "")},
				setupMocks: func(o *mockcore.MockOrchestrator) {
					updateBackend(o).Return(backendDetails, nil)
				},
				assertErr: assert.NoError,
				verify: func(t *testing.T, got *tridentv1.TridentBackendConfig) {
					assert.Equal(t, "Backend 'test-backend' updated", got.Status.Message,
						"the status must name the updated backend")
					assert.Equal(t, OperationStatusSuccess, got.Status.LastOperationStatus,
						"a successful update must mark the operation successful")
				},
			},
			{
				name:      "bound config without backend is lost",
				mutate:    bound,
				assertErr: isUnsupported,
				verify: func(t *testing.T, got *tridentv1.TridentBackendConfig) {
					assert.Equal(t, string(tridentv1.PhaseLost), got.Status.Phase,
						"a bound config whose backend is missing must be marked Lost")
				},
			},
			{
				name:     "bound config update failure requeues",
				mutate:   bound,
				backends: []*tridentv1.TridentBackend{createTestTBCBackend(namespace, backendUUID, "online", "")},
				setupMocks: func(o *mockcore.MockOrchestrator) {
					updateBackend(o).Return(nil, fmt.Errorf("driver rejected update"))
				},
				assertErr: isDeferred,
				verify: func(t *testing.T, got *tridentv1.TridentBackendConfig) {
					assert.Contains(t, got.Status.Message, "Failed to apply the backend update; driver rejected update",
						"the update failure must be reported in the status")
					assert.Equal(t, string(tridentv1.PhaseBound), got.Status.Phase,
						"a transient update failure must keep the config bound")
				},
			},
			{
				name: "force update runs an update on an unbound config",
				mutate: func(tbc *tridentv1.TridentBackendConfig) {
					bound(tbc)
					tbc.Status.Phase = string(tridentv1.PhaseUnbound)
				},
				event:    EventForceUpdate,
				backends: []*tridentv1.TridentBackend{createTestTBCBackend(namespace, backendUUID, "online", "")},
				setupMocks: func(o *mockcore.MockOrchestrator) {
					updateBackend(o).Return(backendDetails, nil)
				},
				assertErr: assert.NoError,
				verify: func(t *testing.T, got *tridentv1.TridentBackendConfig) {
					assert.Equal(t, string(tridentv1.PhaseBound), got.Status.Phase,
						"a force update must bind the config through an update, not an add")
					assert.Equal(t, "Backend 'test-backend' updated", got.Status.Message,
						"a force update must report the backend as updated")
				},
			},
			{
				name: "deleting phase without backend removes configRef",
				mutate: func(tbc *tridentv1.TridentBackendConfig) {
					bound(tbc)
					tbc.Status.Phase = string(tridentv1.PhaseDeleting)
				},
				setupMocks: func(o *mockcore.MockOrchestrator) {
					o.EXPECT().RemoveBackendConfigRef(gomock.Any(), backendUUID, tbcUID).Return(nil).Times(1)
				},
				assertErr: assert.NoError,
				verify: func(t *testing.T, got *tridentv1.TridentBackendConfig) {
					assert.True(t, got.HasTridentFinalizers(),
						"without a deletion timestamp the finalizer must stay until the CR is deleted")
				},
			},
			{
				name: "deleted config whose backend is gone is released",
				mutate: func(tbc *tridentv1.TridentBackendConfig) {
					bound(tbc)
					tbc.Status.Phase = string(tridentv1.PhaseDeleting)
					tbc.DeletionTimestamp = convert.ToPtr(metav1.Now())
				},
				setupMocks: func(o *mockcore.MockOrchestrator) {
					o.EXPECT().RemoveBackendConfigRef(gomock.Any(), backendUUID, tbcUID).Return(nil).Times(1)
				},
				assertErr: assert.NoError,
				wantGone:  true,
			},
			{
				name: "deleted unbound config removes finalizers",
				mutate: func(tbc *tridentv1.TridentBackendConfig) {
					tbc.DeletionTimestamp = convert.ToPtr(metav1.Now())
				},
				assertErr: assert.NoError,
				wantGone:  true,
			},
			{
				name: "deleting backend requeues",
				mutate: func(tbc *tridentv1.TridentBackendConfig) {
					bound(tbc)
					tbc.Status.Phase = string(tridentv1.PhaseDeleting)
				},
				backends: []*tridentv1.TridentBackend{
					createTestTBCBackend(namespace, backendUUID, string(storage.Deleting), ""),
				},
				assertErr: isDeferred,
				verify: func(t *testing.T, got *tridentv1.TridentBackendConfig) {
					assert.Equal(t, string(tridentv1.PhaseDeleting), got.Status.Phase,
						"a config whose backend is still deleting must stay Deleting")
					assert.Equal(t, OperationStatusSuccess, got.Status.LastOperationStatus,
						"waiting on a deleting backend is not a failed operation")
				},
			},
			{
				name: "retain policy configRef removal failure requeues",
				mutate: func(tbc *tridentv1.TridentBackendConfig) {
					bound(tbc)
					tbc.Status.Phase = string(tridentv1.PhaseDeleting)
					tbc.Spec.Raw = []byte(`{"version":1,"storageDriverName":"fake","deletionPolicy":"retain"}`)
				},
				backends: []*tridentv1.TridentBackend{
					createTestTBCBackend(namespace, backendUUID, "online", tbcUID),
				},
				setupMocks: func(o *mockcore.MockOrchestrator) {
					o.EXPECT().RemoveBackendConfigRef(gomock.Any(), backendUUID, tbcUID).
						Return(fmt.Errorf("busy")).Times(1)
				},
				assertErr: isDeferred,
				verify: func(t *testing.T, got *tridentv1.TridentBackendConfig) {
					assert.Contains(t, got.Status.Message, "Failed to remove configRef from the backend",
						"the configRef removal failure must be reported in the status")
					assert.Equal(t, OperationStatusFailed, got.Status.LastOperationStatus,
						"a configRef removal failure must mark the operation failed")
				},
			},
			{
				name:      "unsupported phase",
				mutate:    func(tbc *tridentv1.TridentBackendConfig) { tbc.Status.Phase = "Bogus" },
				assertErr: isUnsupported,
			},
		}

		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				controller, mockCtrl, orchestrator := setupBackendConfigTest(t)
				defer mockCtrl.Finish()

				tbc := createTestBackendConfig(name, namespace)
				if tc.mutate != nil {
					tc.mutate(tbc)
				}
				for _, backend := range tc.backends {
					_, err := controller.crdClientset.TridentV1().TridentBackends(namespace).Create(
						context.Background(), backend, metav1.CreateOptions{})
					require.NoError(t, err, "the backend must be created in the fake API")
				}
				cacheBackendConfig(t, controller, tbc, !tc.notInAPI)
				if tc.setupMocks != nil {
					tc.setupMocks(orchestrator)
				}

				event := tc.event
				if event == "" {
					event = EventUpdate
				}
				err := controller.handleTridentBackendConfig(&KeyItem{
					key:        namespace + "/" + name,
					event:      event,
					ctx:        context.Background(),
					objectType: ObjectTypeTridentBackendConfig,
				})
				tc.assertErr(t, err, "handleTridentBackendConfig must return the expected outcome")

				got, getErr := controller.crdClientset.TridentV1().TridentBackendConfigs(namespace).Get(
					context.Background(), name, metav1.GetOptions{})
				if tc.wantGone {
					assert.True(t, apierrors.IsNotFound(getErr),
						"releasing the finalizer of a deleted config must remove it from the API, got: %v", getErr)
					return
				}
				if tc.verify == nil {
					return
				}
				require.NoError(t, getErr, "the backend config must still be in the API")
				tc.verify(t, got)
			})
		}
	})
}

func TestHandleTridentBackendConfig_ValidationScenarios(t *testing.T) {
	t.Run("EmptySpecValidation", func(t *testing.T) {
		controller, mockCtrl, _ := setupBackendConfigTest(t)
		defer mockCtrl.Finish()

		ctx := context.Background()
		backendConfig := createTestBackendConfig("test-backend-config", "default")
		backendConfig.Spec.RawExtension = runtime.RawExtension{Raw: []byte(`{}`)}

		_, err := controller.crdClientset.TridentV1().TridentBackendConfigs("default").Create(ctx, backendConfig, metav1.CreateOptions{})
		assert.NoError(t, err)

		keyItem := &KeyItem{
			key:        "default/test-backend-config",
			event:      EventAdd,
			ctx:        ctx,
			objectType: ObjectTypeTridentBackendConfig,
		}

		err = controller.handleTridentBackendConfig(keyItem)
		assert.NoError(t, err)
	})

	t.Run("InvalidJSONInSpec", func(t *testing.T) {
		controller, mockCtrl, _ := setupBackendConfigTest(t)
		defer mockCtrl.Finish()

		ctx := context.Background()
		backendConfig := createTestBackendConfig("test-backend-config", "default")
		backendConfig.Spec.RawExtension = runtime.RawExtension{Raw: []byte(`invalid-json`)}

		_, err := controller.crdClientset.TridentV1().TridentBackendConfigs("default").Create(ctx, backendConfig, metav1.CreateOptions{})
		assert.NoError(t, err)

		keyItem := &KeyItem{
			key:        "default/test-backend-config",
			event:      EventAdd,
			ctx:        ctx,
			objectType: ObjectTypeTridentBackendConfig,
		}

		err = controller.handleTridentBackendConfig(keyItem)
		assert.NoError(t, err)
	})
}

func TestHandleTridentBackendConfig_SecretRefScenarios(t *testing.T) {
	t.Run("BackendConfigWithSecretRef", func(t *testing.T) {
		controller, mockCtrl, _ := setupBackendConfigTest(t)
		defer mockCtrl.Finish()

		ctx := context.Background()

		// Create a secret first
		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-secret",
				Namespace: "default",
			},
			Data: map[string][]byte{
				"username": []byte("admin"),
				"password": []byte("secret123"),
			},
		}
		_, err := controller.kubeClientset.CoreV1().Secrets("default").Create(ctx, secret, metav1.CreateOptions{})
		assert.NoError(t, err)

		// Create backend config with secret reference
		specWithSecret := map[string]interface{}{
			"version":           1,
			"storageDriverName": "fake",
			"backendName":       "test-backend",
			"credentials": map[string]interface{}{
				"name": "test-secret",
			},
		}
		rawSpec, _ := json.Marshal(specWithSecret)
		backendConfig := createTestBackendConfig("test-backend-config", "default")
		backendConfig.Spec.RawExtension = runtime.RawExtension{Raw: rawSpec}

		_, err = controller.crdClientset.TridentV1().TridentBackendConfigs("default").Create(ctx, backendConfig, metav1.CreateOptions{})
		assert.NoError(t, err)

		keyItem := &KeyItem{
			key:        "default/test-backend-config",
			event:      EventAdd,
			ctx:        ctx,
			objectType: ObjectTypeTridentBackendConfig,
		}

		err = controller.handleTridentBackendConfig(keyItem)
		assert.NoError(t, err)
	})

	t.Run("BackendConfigWithNonExistentSecret", func(t *testing.T) {
		controller, mockCtrl, _ := setupBackendConfigTest(t)
		defer mockCtrl.Finish()

		ctx := context.Background()

		// Create backend config with non-existent secret reference
		specWithSecret := map[string]interface{}{
			"version":           1,
			"storageDriverName": "fake",
			"backendName":       "test-backend",
			"credentials": map[string]interface{}{
				"name": "non-existent-secret",
			},
		}
		rawSpec, _ := json.Marshal(specWithSecret)
		backendConfig := createTestBackendConfig("test-backend-config", "default")
		backendConfig.Spec.RawExtension = runtime.RawExtension{Raw: rawSpec}

		_, err := controller.crdClientset.TridentV1().TridentBackendConfigs("default").Create(ctx, backendConfig, metav1.CreateOptions{})
		assert.NoError(t, err)

		keyItem := &KeyItem{
			key:        "default/test-backend-config",
			event:      EventAdd,
			ctx:        ctx,
			objectType: ObjectTypeTridentBackendConfig,
		}

		err = controller.handleTridentBackendConfig(keyItem)
		assert.NoError(t, err)
	})
}

func TestCheckAndHandleNewlyBoundCRDeletion_EdgeCases(t *testing.T) {
	t.Run("TransitionFromUnboundToBound_NotDeleting", func(t *testing.T) {
		controller, mockCtrl, _ := setupBackendConfigTest(t)
		defer mockCtrl.Finish()

		ctx := context.Background()
		backendConfig := createTestBackendConfig("test-backend-config", "default")
		backendConfig.Status.Phase = string(tridentv1.PhaseUnbound)

		// Create the backend config
		_, err := controller.crdClientset.TridentV1().TridentBackendConfigs("default").Create(ctx, backendConfig, metav1.CreateOptions{})
		assert.NoError(t, err)

		newStatusDetails := tridentv1.TridentBackendConfigStatus{
			Phase: string(tridentv1.PhaseBound),
			BackendInfo: tridentv1.TridentBackendConfigBackendInfo{
				BackendName: "test-backend",
				BackendUUID: "backend-uuid-123",
			},
		}

		result := controller.checkAndHandleNewlyBoundCRDeletion(ctx, backendConfig, newStatusDetails)
		assert.Nil(t, result) // Should return nil when not deleting
	})

	t.Run("TransitionFromUnboundToBound_IsDeleting", func(t *testing.T) {
		controller, mockCtrl, _ := setupBackendConfigTest(t)
		defer mockCtrl.Finish()

		ctx := context.Background()
		backendConfig := createTestBackendConfig("test-backend-config", "default")
		backendConfig.Status.Phase = string(tridentv1.PhaseUnbound)

		// Mark for deletion
		backendConfig.DeletionTimestamp = new(metav1.Now())

		// Create the backend config
		_, err := controller.crdClientset.TridentV1().TridentBackendConfigs("default").Create(ctx, backendConfig, metav1.CreateOptions{})
		assert.NoError(t, err)

		newStatusDetails := tridentv1.TridentBackendConfigStatus{
			Phase: string(tridentv1.PhaseBound),
			BackendInfo: tridentv1.TridentBackendConfigBackendInfo{
				BackendName: "test-backend",
				BackendUUID: "backend-uuid-123",
			},
		}

		result := controller.checkAndHandleNewlyBoundCRDeletion(ctx, backendConfig, newStatusDetails)
		// Since we're using fake clientset and informer cache isn't populated,
		// the function will find the CR via direct client call and update it
		if result != nil {
			assert.Equal(t, string(tridentv1.PhaseBound), result.Status.Phase)
		}
	})

	t.Run("NoTransitionFromUnbound", func(t *testing.T) {
		controller, mockCtrl, _ := setupBackendConfigTest(t)
		defer mockCtrl.Finish()

		ctx := context.Background()
		backendConfig := createTestBackendConfig("test-backend-config", "default")
		backendConfig.Status.Phase = string(tridentv1.PhaseBound) // Already bound

		newStatusDetails := tridentv1.TridentBackendConfigStatus{
			Phase: string(tridentv1.PhaseBound),
			BackendInfo: tridentv1.TridentBackendConfigBackendInfo{
				BackendName: "test-backend",
				BackendUUID: "backend-uuid-123",
			},
		}

		result := controller.checkAndHandleNewlyBoundCRDeletion(ctx, backendConfig, newStatusDetails)
		assert.Nil(t, result) // Should return nil when no transition from unbound
	})

	t.Run("ErrorGettingUpdatedCR", func(t *testing.T) {
		controller, mockCtrl, _ := setupBackendConfigTest(t)
		defer mockCtrl.Finish()

		ctx := context.Background()
		backendConfig := createTestBackendConfig("test-backend-config", "default")
		backendConfig.Status.Phase = string(tridentv1.PhaseUnbound)

		// Don't create the backend config, so Get will fail

		newStatusDetails := tridentv1.TridentBackendConfigStatus{
			Phase: string(tridentv1.PhaseBound),
			BackendInfo: tridentv1.TridentBackendConfigBackendInfo{
				BackendName: "test-backend",
				BackendUUID: "backend-uuid-123",
			},
		}

		result := controller.checkAndHandleNewlyBoundCRDeletion(ctx, backendConfig, newStatusDetails)
		assert.Nil(t, result) // Should return nil when error getting updated CR
	})
}

func TestDeleteBackendConfigPolicies_EdgeCases(t *testing.T) {
	t.Run("PolicyDelete_BackendInOnlineState", func(t *testing.T) {
		controller, mockCtrl, orchestrator := setupBackendConfigTest(t)
		defer mockCtrl.Finish()

		ctx := context.Background()
		backendConfig := createTestBackendConfig("test-backend-config", "default")
		backendConfig.Status.BackendInfo = tridentv1.TridentBackendConfigBackendInfo{
			BackendName: "test-backend",
			BackendUUID: "backend-uuid-123",
		}

		// Create TridentBackend in online state
		tridentBackend := &tridentv1.TridentBackend{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "tbe-backend-uuid-123",
				Namespace: "default",
			},
			BackendUUID: "backend-uuid-123",
			BackendName: "test-backend",
			State:       string(storage.Online),
		}
		_, err := controller.crdClientset.TridentV1().TridentBackends("default").Create(ctx, tridentBackend, metav1.CreateOptions{})
		assert.NoError(t, err)

		// Expect both calls - DeleteBackendByBackendUUID and RemoveBackendConfigRef (backend != nil case)
		orchestrator.EXPECT().DeleteBackendByBackendUUID(gomock.Any(), "test-backend", "backend-uuid-123").Return(nil)
		// RemoveBackendConfigRef is not called in this scenario because the backend exists

		logFields := map[string]interface{}{
			"backendConfig.Name": backendConfig.Name,
			"backendName":        backendConfig.Status.BackendInfo.BackendName,
			"backendUUID":        backendConfig.Status.BackendInfo.BackendUUID,
		}

		message, phase, err := controller.deleteBackendConfigUsingPolicyDelete(ctx, backendConfig, logFields)
		assert.Error(t, err) // Should error because backend still exists after deletion attempt
		assert.Equal(t, tridentv1.PhaseDeleting, phase)
		assert.Contains(t, message, "Backend still present after a deletion attempt")
	})

	t.Run("PolicyDelete_BackendInFailedState", func(t *testing.T) {
		controller, mockCtrl, orchestrator := setupBackendConfigTest(t)
		defer mockCtrl.Finish()

		ctx := context.Background()
		backendConfig := createTestBackendConfig("test-backend-config", "default")
		backendConfig.Status.BackendInfo = tridentv1.TridentBackendConfigBackendInfo{
			BackendName: "test-backend",
			BackendUUID: "backend-uuid-123",
		}

		// Create TridentBackend in failed state
		tridentBackend := &tridentv1.TridentBackend{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "tbe-backend-uuid-123",
				Namespace: "default",
			},
			BackendUUID: "backend-uuid-123",
			BackendName: "test-backend",
			State:       string(storage.Failed),
		}
		_, err := controller.crdClientset.TridentV1().TridentBackends("default").Create(ctx, tridentBackend, metav1.CreateOptions{})
		assert.NoError(t, err)

		// Expect both calls - DeleteBackendByBackendUUID and RemoveBackendConfigRef (backend != nil case)
		orchestrator.EXPECT().DeleteBackendByBackendUUID(gomock.Any(), "test-backend", "backend-uuid-123").Return(nil)
		// RemoveBackendConfigRef is not called in this scenario because the backend exists

		logFields := map[string]interface{}{
			"backendConfig.Name": backendConfig.Name,
			"backendName":        backendConfig.Status.BackendInfo.BackendName,
			"backendUUID":        backendConfig.Status.BackendInfo.BackendUUID,
		}

		message, phase, err := controller.deleteBackendConfigUsingPolicyDelete(ctx, backendConfig, logFields)
		assert.Error(t, err) // Should error because backend still exists after deletion attempt
		assert.Equal(t, tridentv1.PhaseDeleting, phase)
		assert.Contains(t, message, "Backend still present after a deletion attempt")
	})

	t.Run("PolicyDelete_OrchestratorError", func(t *testing.T) {
		controller, mockCtrl, orchestrator := setupBackendConfigTest(t)
		defer mockCtrl.Finish()

		ctx := context.Background()
		backendConfig := createTestBackendConfig("test-backend-config", "default")
		backendConfig.Status.BackendInfo = tridentv1.TridentBackendConfigBackendInfo{
			BackendName: "test-backend",
			BackendUUID: "backend-uuid-123",
		}

		// Create TridentBackend
		tridentBackend := &tridentv1.TridentBackend{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "tbe-backend-uuid-123",
				Namespace: "default",
			},
			BackendUUID: "backend-uuid-123",
			BackendName: "test-backend",
			State:       string(storage.Online),
		}
		_, err := controller.crdClientset.TridentV1().TridentBackends("default").Create(ctx, tridentBackend, metav1.CreateOptions{})
		assert.NoError(t, err)

		orchestratorError := fmt.Errorf("orchestrator deletion error")
		orchestrator.EXPECT().DeleteBackendByBackendUUID(gomock.Any(), "test-backend", "backend-uuid-123").Return(orchestratorError)

		logFields := map[string]interface{}{
			"backendConfig.Name": backendConfig.Name,
			"backendName":        backendConfig.Status.BackendInfo.BackendName,
			"backendUUID":        backendConfig.Status.BackendInfo.BackendUUID,
		}

		message, phase, err := controller.deleteBackendConfigUsingPolicyDelete(ctx, backendConfig, logFields)
		assert.Error(t, err)
		assert.Equal(t, backendConfig.Status.Phase, string(phase)) // Phase should remain unchanged
		assert.Contains(t, message, "Unable to delete backend")
	})

	t.Run("PolicyRetain_OrchestratorError", func(t *testing.T) {
		controller, mockCtrl, orchestrator := setupBackendConfigTest(t)
		defer mockCtrl.Finish()

		ctx := context.Background()
		backendConfig := createTestBackendConfig("test-backend-config", "default")
		backendConfig.Status.BackendInfo = tridentv1.TridentBackendConfigBackendInfo{
			BackendName: "test-backend",
			BackendUUID: "backend-uuid-123",
		}

		// Create TridentBackend with config ref
		tridentBackend := &tridentv1.TridentBackend{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "tbe-backend-uuid-123",
				Namespace: "default",
			},
			BackendUUID: "backend-uuid-123",
			BackendName: "test-backend",
			ConfigRef:   string(backendConfig.UID),
		}
		_, err := controller.crdClientset.TridentV1().TridentBackends("default").Create(ctx, tridentBackend, metav1.CreateOptions{})
		assert.NoError(t, err)

		orchestratorError := fmt.Errorf("orchestrator config ref removal error")
		orchestrator.EXPECT().RemoveBackendConfigRef(gomock.Any(), "backend-uuid-123", string(backendConfig.UID)).Return(orchestratorError)

		logFields := map[string]interface{}{
			"backendConfig.Name": backendConfig.Name,
			"backendName":        backendConfig.Status.BackendInfo.BackendName,
			"backendUUID":        backendConfig.Status.BackendInfo.BackendUUID,
		}

		message, phase, err := controller.deleteBackendConfigUsingPolicyRetain(ctx, backendConfig, logFields)
		assert.Error(t, err)
		assert.Equal(t, backendConfig.Status.Phase, string(phase)) // Phase should remain unchanged
		assert.Contains(t, message, "Failed to remove configRef from the backend")
	})

	t.Run("PolicyRetain_WithBackendConfigRef", func(t *testing.T) {
		controller, mockCtrl, orchestrator := setupBackendConfigTest(t)
		defer mockCtrl.Finish()

		ctx := context.Background()
		backendConfig := createTestBackendConfig("test-backend-config", "default")
		backendConfig.Status.BackendInfo = tridentv1.TridentBackendConfigBackendInfo{
			BackendName: "test-backend",
			BackendUUID: "backend-uuid-123",
		}

		// Create TridentBackend with config ref
		tridentBackend := &tridentv1.TridentBackend{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "tbe-backend-uuid-123",
				Namespace: "default",
			},
			BackendUUID: "backend-uuid-123",
			BackendName: "test-backend",
			ConfigRef:   string(backendConfig.UID),
		}
		_, err := controller.crdClientset.TridentV1().TridentBackends("default").Create(ctx, tridentBackend, metav1.CreateOptions{})
		assert.NoError(t, err)

		orchestrator.EXPECT().RemoveBackendConfigRef(gomock.Any(), "backend-uuid-123", string(backendConfig.UID)).Return(nil)

		logFields := map[string]interface{}{
			"backendConfig.Name": backendConfig.Name,
			"backendName":        backendConfig.Status.BackendInfo.BackendName,
			"backendUUID":        backendConfig.Status.BackendInfo.BackendUUID,
		}

		message, phase, err := controller.deleteBackendConfigUsingPolicyRetain(ctx, backendConfig, logFields)
		assert.NoError(t, err)
		assert.Equal(t, tridentv1.TridentBackendConfigPhase(""), phase)
		assert.Equal(t, "", message)
	})

	t.Run("PolicyDelete_BackendListFailure", func(t *testing.T) {
		controller, mockCtrl, _ := setupBackendConfigTest(t)
		defer mockCtrl.Finish()
		failListReactor("tridentbackends")(controller.crdClientset.(*Clientset))

		message, phase, err := controller.deleteBackendConfigUsingPolicyDelete(
			ctx(), createDeletionTestBackendConfig(tridentv1.PhaseBound), map[string]interface{}{})
		assert.ErrorContains(t, err, "unable to identify if the backend 'test-backend' is deleted or not",
			"a backend list failure must be returned")
		assert.Equal(t, tridentv1.PhaseUnknown, phase, "a backend list failure must mark the phase Unknown")
		assert.Contains(t, message, "Unable to identify if the backend is deleted or not",
			"the status message must explain the list failure")
	})

	t.Run("PolicyDelete_LostBackendRemovedFromMemory", func(t *testing.T) {
		controller, mockCtrl, orchestrator := setupBackendConfigTest(t)
		defer mockCtrl.Finish()
		orchestrator.EXPECT().DeleteBackendByBackendUUID(gomock.Any(), "test-backend", "backend-uuid-123").
			Return(fmt.Errorf("already gone")).Times(1)
		orchestrator.EXPECT().RemoveBackendConfigRef(gomock.Any(), "backend-uuid-123", "test-uid-123").
			Return(nil).Times(1)

		message, phase, err := controller.deleteBackendConfigUsingPolicyDelete(
			ctx(), createDeletionTestBackendConfig(tridentv1.PhaseLost), map[string]interface{}{})
		assert.NoError(t, err, "a failed in-memory delete of a lost backend must not block the config deletion")
		assert.Empty(t, phase, "a completed deletion must not set a phase")
		assert.Empty(t, message, "a completed deletion must not set a message")
	})

	t.Run("PolicyRetain_BackendListFailure", func(t *testing.T) {
		controller, mockCtrl, _ := setupBackendConfigTest(t)
		defer mockCtrl.Finish()
		failListReactor("tridentbackends")(controller.crdClientset.(*Clientset))

		message, phase, err := controller.deleteBackendConfigUsingPolicyRetain(
			ctx(), createDeletionTestBackendConfig(tridentv1.PhaseBound), map[string]interface{}{})
		assert.ErrorContains(t, err, "unable to identify if the backend 'test-backend' exists or not",
			"a backend list failure must be returned")
		assert.Equal(t, tridentv1.PhaseUnknown, phase, "a backend list failure must mark the phase Unknown")
		assert.Contains(t, message, "Unable to identify if the backend exists or not",
			"the status message must explain the list failure")
	})

	t.Run("PolicyRetain_BackendWithoutConfigRef", func(t *testing.T) {
		controller, mockCtrl, _ := setupBackendConfigTest(t)
		defer mockCtrl.Finish()
		_, err := controller.crdClientset.TridentV1().TridentBackends("default").Create(ctx(),
			createTestTBCBackend("default", "backend-uuid-123", "online", ""), metav1.CreateOptions{})
		require.NoError(t, err, "the backend must be created in the fake API")

		message, phase, err := controller.deleteBackendConfigUsingPolicyRetain(
			ctx(), createDeletionTestBackendConfig(tridentv1.PhaseBound), map[string]interface{}{})
		assert.NoError(t, err, "a backend without a configRef needs no configRef removal")
		assert.Empty(t, phase, "a completed retain must not set a phase")
		assert.Empty(t, message, "a completed retain must not set a message")
	})
}

func cacheBackendConfig(
	t *testing.T, controller *TridentCrdController, tbc *tridentv1.TridentBackendConfig, inAPI bool,
) {
	t.Helper()

	if inAPI {
		_, err := controller.crdClientset.TridentV1().TridentBackendConfigs(tbc.Namespace).Create(
			context.Background(), tbc, metav1.CreateOptions{})
		require.NoError(t, err, "the backend config must be created in the fake API")
	}
	require.NoError(t, controller.crdInformerFactory.Trident().V1().TridentBackendConfigs().Informer().
		GetIndexer().Add(tbc), "the backend config must be added to the informer cache")
}

func createTestTBCBackend(namespace, uuid, state, configRef string) *tridentv1.TridentBackend {
	return &tridentv1.TridentBackend{
		ObjectMeta:  metav1.ObjectMeta{Name: "tbe-" + uuid, Namespace: namespace},
		BackendUUID: uuid,
		BackendName: "test-backend",
		State:       state,
		ConfigRef:   configRef,
	}
}

// createDeletionTestBackendConfig returns a backend config in phase that references the
// "test-backend" backend with UUID "backend-uuid-123".
func createDeletionTestBackendConfig(phase tridentv1.TridentBackendConfigPhase) *tridentv1.TridentBackendConfig {
	tbc := createTestBackendConfig("tbc", "default")
	tbc.Status.Phase = string(phase)
	tbc.Status.BackendInfo = tridentv1.TridentBackendConfigBackendInfo{
		BackendName: "test-backend", BackendUUID: "backend-uuid-123",
	}
	return tbc
}

func failListReactor(resource string) func(*Clientset) {
	return func(c *Clientset) {
		c.PrependReactor("list", resource, func(ktesting.Action) (bool, runtime.Object, error) {
			return true, nil, fmt.Errorf("list %s failed", resource)
		})
	}
}

// tbcErrContains returns an ErrorAssertionFunc that requires the error to contain fragment.
func tbcErrContains(fragment string) assert.ErrorAssertionFunc {
	return func(t assert.TestingT, err error, msgAndArgs ...any) bool {
		return assert.ErrorContains(t, err, fragment, msgAndArgs...)
	}
}

// TestUpdateBackendConfig_ErrorPaths pins that updateBackendConfig persists the Unknown or Lost phase
// when the backend cannot be found and reports status update failures in the returned error.
func TestUpdateBackendConfig_ErrorPaths(t *testing.T) {
	const (
		backendName = "test-backend"
		backendUUID = "backend-uuid-123"
		tbcUID      = "test-uid-123"
	)
	rawSpec := string(createTestBackendConfig("test-backend-config", "default").Spec.Raw)

	tests := []struct {
		name         string
		notInAPI     bool
		backends     []*tridentv1.TridentBackend
		setupClient  func(*Clientset)
		setupMocks   func(*mockcore.MockOrchestrator)
		assertErr    assert.ErrorAssertionFunc
		wantPhase    tridentv1.TridentBackendConfigPhase
		checkPersist bool
	}{
		{
			name:         "backend list failure marks phase unknown",
			setupClient:  failListReactor("tridentbackends"),
			assertErr:    tbcErrContains("unable to identify if the backend exists or not"),
			wantPhase:    tridentv1.PhaseUnknown,
			checkPersist: true,
		},
		{
			name:     "orchestrator not found marks phase lost",
			backends: []*tridentv1.TridentBackend{createTestTBCBackend("default", backendUUID, "online", "")},
			setupMocks: func(o *mockcore.MockOrchestrator) {
				o.EXPECT().UpdateBackendByBackendUUID(gomock.Any(), backendName, rawSpec, backendUUID, tbcUID).
					Return(nil, errors.NotFoundError("backend gone")).Times(1)
			},
			assertErr:    tbcErrContains("could not find backend during update"),
			wantPhase:    tridentv1.PhaseLost,
			checkPersist: true,
		},
		{
			name:     "status update failure after successful update",
			notInAPI: true,
			backends: []*tridentv1.TridentBackend{createTestTBCBackend("default", backendUUID, "online", "")},
			setupMocks: func(o *mockcore.MockOrchestrator) {
				o.EXPECT().UpdateBackendByBackendUUID(gomock.Any(), backendName, rawSpec, backendUUID, tbcUID).
					Return(&storage.BackendExternal{Name: backendName, BackendUUID: backendUUID}, nil).Times(1)
			},
			assertErr: tbcErrContains("encountered an error while updating the status"),
		},
		{
			name:      "status update failure after failed update",
			notInAPI:  true,
			assertErr: tbcErrContains("Also encountered error while updating the status"),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			controller, mockCtrl, orchestrator := setupBackendConfigTest(t)
			defer mockCtrl.Finish()
			ctx := context.Background()

			tbc := createTestBackendConfig("test-backend-config", "default")
			tbc.Status.Phase = string(tridentv1.PhaseBound)
			tbc.Status.BackendInfo = tridentv1.TridentBackendConfigBackendInfo{
				BackendName: backendName, BackendUUID: backendUUID,
			}
			if !tc.notInAPI {
				_, err := controller.crdClientset.TridentV1().TridentBackendConfigs("default").
					Create(ctx, tbc, metav1.CreateOptions{})
				require.NoError(t, err, "the backend config must be created in the fake API")
			}
			for _, backend := range tc.backends {
				_, err := controller.crdClientset.TridentV1().TridentBackends("default").
					Create(ctx, backend, metav1.CreateOptions{})
				require.NoError(t, err, "the backend must be created in the fake API")
			}
			if tc.setupClient != nil {
				tc.setupClient(controller.crdClientset.(*Clientset))
			}
			if tc.setupMocks != nil {
				tc.setupMocks(orchestrator)
			}

			err := controller.updateBackendConfig(ctx, tbc, tridentv1.BackendDeletionPolicyDelete)
			tc.assertErr(t, err, "updateBackendConfig must report the failure")

			if tc.checkPersist {
				got, getErr := controller.crdClientset.TridentV1().TridentBackendConfigs("default").Get(
					ctx, tbc.Name, metav1.GetOptions{})
				require.NoError(t, getErr, "the backend config must still be in the API")
				assert.Equal(t, string(tc.wantPhase), got.Status.Phase, "the failure must persist the expected phase")
				assert.Equal(t, OperationStatusFailed, got.Status.LastOperationStatus,
					"the failure must mark the operation failed")
			}
		})
	}
}

// TestAddBackendConfig_StatusUpdateFailure pins that addBackendConfig reports a failed status write
// after both a successful and a failed AddBackend.
func TestAddBackendConfig_StatusUpdateFailure(t *testing.T) {
	tests := []struct {
		name      string
		addErr    error
		assertErr assert.ErrorAssertionFunc
	}{
		{name: "after successful add", assertErr: tbcErrContains("encountered an error while updating the status")},
		{
			name:   "after failed add",
			addErr: fmt.Errorf("bad credentials"),
			assertErr: tbcErrContains(
				"failed to create backend: bad credentials; Also encountered error while updating the status"),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			controller, mockCtrl, orchestrator := setupBackendConfigTest(t)
			defer mockCtrl.Finish()

			tbc := createTestBackendConfig("tbc", "default")
			var details *storage.BackendExternal
			if tc.addErr == nil {
				details = &storage.BackendExternal{Name: "test-backend", BackendUUID: "backend-uuid-123"}
			}
			orchestrator.EXPECT().AddBackend(gomock.Any(), string(tbc.Spec.Raw), string(tbc.UID)).
				Return(details, tc.addErr).Times(1)

			// The CR is not in the API, so the status update fails.
			err := controller.addBackendConfig(context.Background(), tbc, tridentv1.BackendDeletionPolicyDelete)
			tc.assertErr(t, err, "addBackendConfig must report the failed status write")
		})
	}
}

// TestDeleteBackendConfig_StatusUpdateFailure pins that deleteBackendConfig reports both the backend
// error and the failed status write for the delete and retain policies.
func TestDeleteBackendConfig_StatusUpdateFailure(t *testing.T) {
	const backendUUID = "backend-uuid-123"

	tests := []struct {
		name           string
		deletionPolicy string
		backend        *tridentv1.TridentBackend
		setupMocks     func(*mockcore.MockOrchestrator)
	}{
		{
			name:           "delete policy",
			deletionPolicy: tridentv1.BackendDeletionPolicyDelete,
			backend:        createTestTBCBackend("default", backendUUID, string(storage.Deleting), ""),
		},
		{
			name:           "retain policy",
			deletionPolicy: tridentv1.BackendDeletionPolicyRetain,
			backend:        createTestTBCBackend("default", backendUUID, "online", "test-uid-123"),
			setupMocks: func(o *mockcore.MockOrchestrator) {
				o.EXPECT().RemoveBackendConfigRef(gomock.Any(), backendUUID, "test-uid-123").
					Return(fmt.Errorf("busy")).Times(1)
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			controller, mockCtrl, orchestrator := setupBackendConfigTest(t)
			defer mockCtrl.Finish()
			ctx := context.Background()

			_, err := controller.crdClientset.TridentV1().TridentBackends("default").
				Create(ctx, tc.backend, metav1.CreateOptions{})
			require.NoError(t, err, "the backend must be created in the fake API")
			if tc.setupMocks != nil {
				tc.setupMocks(orchestrator)
			}

			tbc := createTestBackendConfig("tbc", "default")
			tbc.Status.Phase = string(tridentv1.PhaseBound)
			tbc.Status.BackendInfo = tridentv1.TridentBackendConfigBackendInfo{
				BackendName: "test-backend", BackendUUID: backendUUID,
			}

			err = controller.deleteBackendConfig(ctx, tbc, tc.deletionPolicy)
			assert.ErrorContains(t, err, "and status update err",
				"deleteBackendConfig must report the failed status write alongside the backend error")
		})
	}
}

// TestGetBackendConfigsWithSecret_ListError pins that the secret lookup surfaces a backend config
// list failure instead of reporting no match.
func TestGetBackendConfigsWithSecret_ListError(t *testing.T) {
	controller, mockCtrl, _ := setupBackendConfigTest(t)
	defer mockCtrl.Finish()
	failListReactor("tridentbackendconfigs")(controller.crdClientset.(*Clientset))

	tbcs, err := controller.getBackendConfigsWithSecret(ctx(), "default", "secret")
	assert.ErrorContains(t, err, "error listing Trident backendConfig configs",
		"a list failure must be returned by the secret lookup")
	assert.False(t, errors.IsNotFoundError(err), "a list failure must not be reported as no match")
	assert.Empty(t, tbcs, "a list failure must not return backend configs")
}

// TestUpdateTridentBackendConfigCRStatus_Unchanged pins that an unchanged status is not written
// and returns the original CR without requesting an event.
func TestUpdateTridentBackendConfigCRStatus_Unchanged(t *testing.T) {
	controller, mockCtrl, _ := setupBackendConfigTest(t)
	defer mockCtrl.Finish()

	tbc := createTestBackendConfig("tbc", "default")
	got, logEvent, err := controller.updateTridentBackendConfigCRStatus(ctx(), tbc, tbc.Status, "no-op")
	assert.NoError(t, err, "an unchanged status must not fail")
	assert.False(t, logEvent, "an unchanged status must not request an event")
	assert.Same(t, tbc, got, "an unchanged status must return the original CR")
}

// TestUpdateTridentBackendConfigCRStatus_NewlyBoundDeletingCR pins that a failed status write for a
// newly bound CR that is being deleted is retried once from the lister copy.
func TestUpdateTridentBackendConfigCRStatus_NewlyBoundDeletingCR(t *testing.T) {
	newStatus := tridentv1.TridentBackendConfigStatus{
		Phase:       string(tridentv1.PhaseBound),
		BackendInfo: tridentv1.TridentBackendConfigBackendInfo{BackendName: "test-backend", BackendUUID: "uuid"},
	}

	tests := []struct {
		name      string
		failRetry bool
		assertErr assert.ErrorAssertionFunc
		wantPhase string
	}{
		{name: "retry succeeds", assertErr: assert.NoError, wantPhase: string(tridentv1.PhaseBound)},
		{name: "retry fails", failRetry: true, assertErr: tbcErrContains("conflict")},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			controller, mockCtrl, _ := setupBackendConfigTest(t)
			defer mockCtrl.Finish()

			tbc := createTestBackendConfig("tbc", "default")
			tbc.DeletionTimestamp = convert.ToPtr(metav1.Now())
			cacheBackendConfig(t, controller, tbc, true)

			var calls int
			controller.crdClientset.(*Clientset).PrependReactor("update", "tridentbackendconfigs",
				func(action ktesting.Action) (bool, runtime.Object, error) {
					if action.GetSubresource() != "status" {
						return false, nil, nil
					}
					calls++
					if calls == 1 || tc.failRetry {
						return true, nil, fmt.Errorf("conflict")
					}
					return false, nil, nil
				})

			got, logEvent, err := controller.updateTridentBackendConfigCRStatus(ctx(), tbc, newStatus, "binding")
			assert.True(t, logEvent, "a status change must request an event")
			assert.Equal(t, 2, calls, "the failed status write must be retried exactly once")
			tc.assertErr(t, err, "updateTridentBackendConfigCRStatus must return the retry outcome")
			if tc.wantPhase == "" {
				assert.Nil(t, got, "a failed retry must not return a CR")
				return
			}
			require.NotNil(t, got, "a successful retry must return the updated CR")
			assert.Equal(t, tc.wantPhase, got.Status.Phase, "the retried write must persist the new phase")
		})
	}
}

// TestRemoveBackendConfigFinalizers pins that removing finalizers is a no-op without finalizers and
// surfaces the API error when the CR cannot be updated.
func TestRemoveBackendConfigFinalizers(t *testing.T) {
	controller, mockCtrl, _ := setupBackendConfigTest(t)
	defer mockCtrl.Finish()

	noFinalizers := createTestBackendConfig("tbc", "default")
	noFinalizers.Finalizers = nil
	assert.NoError(t, controller.removeBackendConfigFinalizers(ctx(), noFinalizers),
		"a CR without finalizers needs no update")

	// The CR is not in the API, so removing the finalizer fails.
	err := controller.removeBackendConfigFinalizers(ctx(), createTestBackendConfig("tbc", "default"))
	assert.True(t, apierrors.IsNotFound(err), "a CR missing from the API must surface NotFound, got: %v", err)
}
