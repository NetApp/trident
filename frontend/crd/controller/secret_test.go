// Copyright 2026 NetApp, Inc. All Rights Reserved.

package controller

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	. "github.com/netapp/trident/logging"
	mockcore "github.com/netapp/trident/mocks/mock_core"
	tridentv1 "github.com/netapp/trident/persistent_store/crd/apis/netapp/v1"
)

func createTestSecret(name, namespace string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:            name,
			Namespace:       namespace,
			Generation:      1,
			ResourceVersion: "123",
		},
		Data: map[string][]byte{
			"username": []byte("admin"),
			"password": []byte("secret"),
		},
	}
}

func TestUpdateSecretHandler_Success(t *testing.T) {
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

	// Create test secrets with different generations
	oldSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "test-secret",
			Namespace:       "default",
			Generation:      1,
			ResourceVersion: "1000",
		},
		Data: map[string][]byte{
			"username": []byte("admin"),
			"password": []byte("password123"),
		},
	}

	newSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "test-secret",
			Namespace:       "default",
			Generation:      2,
			ResourceVersion: "1001",
		},
		Data: map[string][]byte{
			"username": []byte("admin"),
			"password": []byte("newpassword123"),
		},
	}

	// Test updateSecretHandler with generation change
	crdController.updateSecretHandler(oldSecret, newSecret)

	// Verify that an event was added to the workqueue
	assert.Greater(t, crdController.workqueue.Len(), 0)

	// Get the item and verify it's correct
	item, shutdown := crdController.workqueue.Get()
	assert.False(t, shutdown)

	keyItem, ok := item.(KeyItem)
	assert.True(t, ok)
	assert.Equal(t, EventUpdate, keyItem.event)
	assert.Equal(t, ObjectTypeSecret, keyItem.objectType)
	assert.Equal(t, "default/test-secret", keyItem.key)

	crdController.workqueue.Done(item)
}

func TestUpdateSecretHandler_NoGenerationChange(t *testing.T) {
	controller, mockCtrl, _ := setupBackendConfigTest(t)
	defer mockCtrl.Finish()

	oldSecret := createTestSecret("test-secret", "default")
	oldSecret.Generation = 1
	newSecret := createTestSecret("test-secret", "default")
	newSecret.Generation = 1 // Same generation
	newSecret.ResourceVersion = "124"

	initialQueueLen := controller.workqueue.Len()

	// This should not add item to work queue
	controller.updateSecretHandler(oldSecret, newSecret)

	// Check if work item was NOT added (when generation doesn't change)
	assert.Equal(t, initialQueueLen, controller.workqueue.Len())
}

func TestUpdateSecretHandler_NoResourceVersionChange(t *testing.T) {
	controller, mockCtrl, _ := setupBackendConfigTest(t)
	defer mockCtrl.Finish()

	oldSecret := createTestSecret("test-secret", "default")
	newSecret := createTestSecret("test-secret", "default")
	// Same resource version

	initialQueueLen := controller.workqueue.Len()

	// This should not add item to work queue
	controller.updateSecretHandler(oldSecret, newSecret)

	// Check if work item was NOT added
	assert.Equal(t, initialQueueLen, controller.workqueue.Len())
}

func TestHandleSecret_BackendConfigFound(t *testing.T) {
	controller, mockCtrl, _ := setupBackendConfigTest(t)
	defer mockCtrl.Finish()

	ctx := context.Background()

	keyItem := &KeyItem{
		key:        "default/test-secret",
		event:      EventUpdate,
		ctx:        ctx,
		objectType: ObjectTypeSecret,
	}

	err := controller.handleSecret(keyItem)
	assert.NoError(t, err)
}

func TestHandleSecret_BackendConfigNotFound(t *testing.T) {
	controller, mockCtrl, _ := setupBackendConfigTest(t)
	defer mockCtrl.Finish()

	ctx := context.Background()
	keyItem := &KeyItem{
		key:        "default/non-existent-secret",
		event:      EventUpdate,
		ctx:        ctx,
		objectType: ObjectTypeSecret,
	}

	err := controller.handleSecret(keyItem)
	assert.NoError(t, err) // Should not error when no backend configs found
}

func TestHandleSecret_WrongEventType(t *testing.T) {
	controller, mockCtrl, _ := setupBackendConfigTest(t)
	defer mockCtrl.Finish()

	ctx := context.Background()
	keyItem := &KeyItem{
		key:        "default/test-secret",
		event:      EventDelete, // Wrong event type
		ctx:        ctx,
		objectType: ObjectTypeSecret,
	}

	err := controller.handleSecret(keyItem)
	assert.NoError(t, err) // Should not error but should do nothing
}

func TestHandleSecret_InvalidKey(t *testing.T) {
	controller, mockCtrl, _ := setupBackendConfigTest(t)
	defer mockCtrl.Finish()

	ctx := context.Background()
	keyItem := &KeyItem{
		key:        "invalid-key-format",
		event:      EventUpdate,
		ctx:        ctx,
		objectType: ObjectTypeSecret,
	}

	err := controller.handleSecret(keyItem)
	assert.NoError(t, err) // Should handle invalid key gracefully
}

// Additional comprehensive secret handler tests
func TestUpdateSecretHandler_EdgeCases(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()
	orchestrator := mockcore.NewMockOrchestrator(mockCtrl)

	tridentNamespace := "trident"
	kubeClient := GetTestKubernetesClientset()
	snapClient := GetTestSnapshotClientset()
	crdClient := GetTestCrdClientset()

	crdController, err := newTridentCrdControllerImpl(orchestrator, tridentNamespace, kubeClient, snapClient, crdClient, nil, nil)
	assert.NoError(t, err)

	// Test case 1: Valid secret update with generation change
	oldSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "test-secret",
			Namespace:       "default",
			Generation:      1,
			ResourceVersion: "1000",
		},
	}

	newSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "test-secret",
			Namespace:       "default",
			Generation:      2,
			ResourceVersion: "1001",
		},
	}

	initialQueueLen := crdController.workqueue.Len()
	crdController.updateSecretHandler(oldSecret, newSecret)
	// Should add an item to the queue since generation changed
	assert.Greater(t, crdController.workqueue.Len(), initialQueueLen)

	// Drain the queue
	for crdController.workqueue.Len() > 0 {
		item, _ := crdController.workqueue.Get()
		crdController.workqueue.Done(item)
	}

	// Test case 2: Same generation (0) but different resource version
	oldSecret2 := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "test-secret2",
			Namespace:       "default",
			Generation:      0, // Generation 0 allows resource version check
			ResourceVersion: "1000",
		},
	}

	newSecret2 := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "test-secret2",
			Namespace:       "default",
			Generation:      0,      // Same generation (0)
			ResourceVersion: "1002", // Different resource version
		},
	}

	initialQueueLen = crdController.workqueue.Len()
	crdController.updateSecretHandler(oldSecret2, newSecret2)
	// Should add an item to the queue since resource version changed
	assert.Greater(t, crdController.workqueue.Len(), initialQueueLen)
}

func TestHandleSecret_EdgeCases(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()
	orchestrator := mockcore.NewMockOrchestrator(mockCtrl)

	tridentNamespace := "trident"
	kubeClient := GetTestKubernetesClientset()
	snapClient := GetTestSnapshotClientset()
	crdClient := GetTestCrdClientset()

	crdController, err := newTridentCrdControllerImpl(orchestrator, tridentNamespace, kubeClient, snapClient, crdClient, nil, nil)
	assert.NoError(t, err)

	ctx := GenerateRequestContext(context.TODO(), "", ContextSourceCRD, WorkflowCRReconcile, LogLayerCRDFrontend)

	// Test wrong event type
	keyItem := &KeyItem{
		key:        "default/test-secret",
		event:      EventAdd, // Wrong event type
		ctx:        ctx,
		objectType: ObjectTypeSecret,
	}

	err = crdController.handleSecret(keyItem)
	assert.NoError(t, err) // Should handle gracefully

	// Test valid secret handling
	keyItem.event = EventUpdate
	err = crdController.handleSecret(keyItem)
	assert.NoError(t, err)

	// Test invalid key format
	keyItem.key = "invalid-key"
	err = crdController.handleSecret(keyItem)
	assert.NoError(t, err) // Should handle gracefully
}

// TestUpdateSecretHandler_UnversionedSecrets pins that, for secrets without a generation, updateSecretHandler
// queues a secret update only when the resource version changed.
func TestUpdateSecretHandler_UnversionedSecrets(t *testing.T) {
	secret := func(resourceVersion string) *corev1.Secret {
		return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
			Name: "backend-creds", Namespace: "trident", ResourceVersion: resourceVersion,
		}}
	}

	tests := []struct {
		name      string
		old, new  *corev1.Secret
		wantQueue bool
	}{
		{name: "same resource version is ignored", old: secret("4711"), new: secret("4711")},
		{name: "new resource version is queued", old: secret("4711"), new: secret("4712"), wantQueue: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			controller, _, _ := setupBackendConfigTest(t)

			controller.updateSecretHandler(tt.old, tt.new)

			if !tt.wantQueue {
				assert.Equal(t, 0, controller.workqueue.Len(), "an unchanged secret must not queue work")
				return
			}
			require.Equal(t, 1, controller.workqueue.Len(), "a changed secret must queue one work item")
			obj, _ := controller.workqueue.Get()
			keyItem, ok := obj.(KeyItem)
			require.True(t, ok, "the queued item must be a KeyItem")
			assert.Equal(t, "trident/backend-creds", keyItem.key, "the key must name the secret")
			assert.Equal(t, EventUpdate, keyItem.event, "a secret change must be queued as an update")
			assert.Equal(t, ObjectTypeSecret, keyItem.objectType, "the item must be a secret item")
		})
	}
}

// TestHandleSecret_RequeuesBackendConfigsUsingSecret pins that handleSecret queues an update for every
// TridentBackendConfig in the secret's namespace whose credentials name that secret, and queues nothing when
// none does, when the backend configs cannot be listed, or when the event or key is not usable.
func TestHandleSecret_RequeuesBackendConfigsUsingSecret(t *testing.T) {
	const (
		secretNamespace = "trident"
		secretName      = "ontap-creds"
	)
	tbc := func(name, credentials string) *tridentv1.TridentBackendConfig {
		tbcCR := createTestBackendConfig(name, secretNamespace)
		tbcCR.Spec.Raw = []byte(`{"version":1,"storageDriverName":"ontap-nas"` + credentials + `}`)
		return tbcCR
	}
	usesSecret := `,"credentials":{"name":"` + secretName + `"}`

	tests := []struct {
		name     string
		event    EventType
		key      string
		configs  []*tridentv1.TridentBackendConfig
		failList bool
		wantKeys []string
	}{
		{
			name: "backend configs using the secret are queued", event: EventUpdate,
			key: secretNamespace + "/" + secretName,
			configs: []*tridentv1.TridentBackendConfig{
				tbc("tbc-gold", usesSecret),
				tbc("tbc-other", `,"credentials":{"name":"other-creds"}`),
				tbc("tbc-silver", usesSecret),
				tbc("tbc-inline", ``),
			},
			wantKeys: []string{secretNamespace + "/tbc-gold", secretNamespace + "/tbc-silver"},
		},
		{
			name: "no backend config uses the secret", event: EventUpdate, key: secretNamespace + "/" + secretName,
			configs: []*tridentv1.TridentBackendConfig{tbc("tbc-other", `,"credentials":{"name":"other-creds"}`)},
		},
		{
			name: "backend config list failure queues nothing", event: EventUpdate,
			key: secretNamespace + "/" + secretName, configs: []*tridentv1.TridentBackendConfig{tbc("tbc-gold", usesSecret)},
			failList: true,
		},
		{
			name: "non-update event queues nothing", event: EventDelete, key: secretNamespace + "/" + secretName,
			configs: []*tridentv1.TridentBackendConfig{tbc("tbc-gold", usesSecret)},
		},
		{
			name: "invalid key queues nothing", event: EventUpdate, key: "a/b/c",
			configs: []*tridentv1.TridentBackendConfig{tbc("tbc-gold", usesSecret)},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			controller, _, _ := setupBackendConfigTest(t)
			crdClient := controller.crdClientset.(*Clientset)
			for _, tbcCR := range tt.configs {
				require.NoError(t, crdClient.Tracker().Add(tbcCR), "the backend config must be stored")
			}
			if tt.failList {
				failListReactor("tridentbackendconfigs")(crdClient)
			}

			err := controller.handleSecret(&KeyItem{
				key: tt.key, event: tt.event, ctx: context.Background(), objectType: ObjectTypeSecret,
			})

			require.NoError(t, err, "handleSecret must never fail the secret work item")
			var gotKeys []string
			for controller.workqueue.Len() > 0 {
				obj, _ := controller.workqueue.Get()
				keyItem, ok := obj.(KeyItem)
				require.True(t, ok, "the queued item must be a KeyItem")
				assert.Equal(t, EventUpdate, keyItem.event, "the backend config must be queued as an update")
				assert.Equal(t, ObjectTypeTridentBackendConfig, keyItem.objectType, "the item must be a backend config")
				gotKeys = append(gotKeys, keyItem.key)
				controller.workqueue.Done(obj)
			}
			assert.ElementsMatch(t, tt.wantKeys, gotKeys, "exactly the backend configs using the secret must be queued")
		})
	}
}
