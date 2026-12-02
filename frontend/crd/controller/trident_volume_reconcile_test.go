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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/cache"

	"github.com/netapp/trident/core"
	mockcore "github.com/netapp/trident/mocks/mock_core"
	tridentv1 "github.com/netapp/trident/persistent_store/crd/apis/netapp/v1"
	tridentlisters "github.com/netapp/trident/persistent_store/crd/client/listers/netapp/v1"
	"github.com/netapp/trident/utils/errors"
)

const testVolumeReconcileNamespace = "trident"

func newTestVolumeReconcileController(t *testing.T, orchestrator core.Orchestrator) *TridentCrdController {
	t.Helper()
	kubeClient := GetTestKubernetesClientset()
	snapClient := GetTestSnapshotClientset()
	crdClient := GetTestCrdClientset()

	controller, err := newTridentCrdControllerImpl(
		orchestrator, testVolumeReconcileNamespace, kubeClient, snapClient, crdClient, nil, nil,
	)
	require.NoError(t, err)
	return controller
}

func createTestTridentVolumeWithConfig(t *testing.T, name, namespace string, config map[string]any) *tridentv1.TridentVolume {
	t.Helper()
	raw, err := json.Marshal(config)
	require.NoError(t, err)
	return &tridentv1.TridentVolume{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Config: runtime.RawExtension{Raw: raw},
	}
}

func TestHandleTridentVolume_PushesNodeConfig(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()
	orchestrator := mockcore.NewMockOrchestrator(mockCtrl)
	controller := newTestVolumeReconcileController(t, orchestrator)

	volumeCR := createTestTridentVolumeWithConfig(t, "vol1", testVolumeReconcileNamespace, map[string]any{
		"name":                "vol1",
		"luksPassphraseNames": []string{"a", "b"},
	})
	controller.crdInformerFactory.Trident().V1().TridentVolumes().Informer().GetIndexer().Add(volumeCR)

	orchestrator.EXPECT().RefreshVolumeNodeConfig(gomock.Any(), "vol1", []string{"a", "b"}).Return(nil)

	keyItem := &KeyItem{
		key: testVolumeReconcileNamespace + "/vol1", event: EventUpdate, ctx: context.Background(),
		objectType: ObjectTypeTridentVolume,
	}
	err := controller.handleTridentVolume(keyItem)
	assert.NoError(t, err)
}

func TestHandleTridentVolume_NotFoundIsNoOp(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()
	orchestrator := mockcore.NewMockOrchestrator(mockCtrl)
	controller := newTestVolumeReconcileController(t, orchestrator)

	// No CR seeded into the indexer, and no orchestrator call expected.
	keyItem := &KeyItem{
		key: testVolumeReconcileNamespace + "/nonexistent", event: EventUpdate, ctx: context.Background(),
		objectType: ObjectTypeTridentVolume,
	}
	err := controller.handleTridentVolume(keyItem)
	assert.NoError(t, err)
}

func TestHandleTridentVolume_MalformedConfigErrors(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()
	orchestrator := mockcore.NewMockOrchestrator(mockCtrl)
	controller := newTestVolumeReconcileController(t, orchestrator)

	volumeCR := &tridentv1.TridentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "vol1", Namespace: testVolumeReconcileNamespace},
		Config:     runtime.RawExtension{Raw: []byte(`not json`)},
	}
	controller.crdInformerFactory.Trident().V1().TridentVolumes().Informer().GetIndexer().Add(volumeCR)

	keyItem := &KeyItem{
		key: testVolumeReconcileNamespace + "/vol1", event: EventUpdate, ctx: context.Background(),
		objectType: ObjectTypeTridentVolume,
	}
	err := controller.handleTridentVolume(keyItem)
	assert.Error(t, err)
}

func TestHandleTridentVolume_OrchestratorNotFoundIsSwallowed(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()
	orchestrator := mockcore.NewMockOrchestrator(mockCtrl)
	controller := newTestVolumeReconcileController(t, orchestrator)

	volumeCR := createTestTridentVolumeWithConfig(t, "vol1", testVolumeReconcileNamespace, map[string]any{
		"name": "vol1", "luksPassphraseNames": []string{"a"},
	})
	controller.crdInformerFactory.Trident().V1().TridentVolumes().Informer().GetIndexer().Add(volumeCR)

	// The controller hasn't heard of this volume (e.g. it hasn't finished bootstrapping yet).
	orchestrator.EXPECT().RefreshVolumeNodeConfig(gomock.Any(), "vol1", []string{"a"}).
		Return(errors.NotFoundError("volume vol1 not found"))

	keyItem := &KeyItem{
		key: testVolumeReconcileNamespace + "/vol1", event: EventUpdate, ctx: context.Background(),
		objectType: ObjectTypeTridentVolume,
	}
	err := controller.handleTridentVolume(keyItem)
	assert.NoError(t, err)
}

func TestUpdateTridentVolumeHandler_NamesUnchangedIsNoOp(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()
	orchestrator := mockcore.NewMockOrchestrator(mockCtrl)
	controller := newTestVolumeReconcileController(t, orchestrator)

	oldVol := createTestTridentVolumeWithConfig(t, "vol1", testVolumeReconcileNamespace, map[string]any{
		"luksPassphraseNames": []string{"a"},
	})
	newVol := createTestTridentVolumeWithConfig(t, "vol1", testVolumeReconcileNamespace, map[string]any{
		"luksPassphraseNames": []string{"a"}, "size": "5Gi",
	})

	initialLen := controller.workqueue.Len()
	controller.updateTridentVolumeHandler(oldVol, newVol)
	assert.Equal(t, initialLen, controller.workqueue.Len())
}

func TestUpdateTridentVolumeHandler_NamesChangedEnqueues(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()
	orchestrator := mockcore.NewMockOrchestrator(mockCtrl)
	controller := newTestVolumeReconcileController(t, orchestrator)

	oldVol := createTestTridentVolumeWithConfig(t, "vol1", testVolumeReconcileNamespace, map[string]any{
		"luksPassphraseNames": []string{"a"},
	})
	newVol := createTestTridentVolumeWithConfig(t, "vol1", testVolumeReconcileNamespace, map[string]any{
		"luksPassphraseNames": []string{"a", "b"},
	})

	controller.updateTridentVolumeHandler(oldVol, newVol)

	require.Equal(t, 1, controller.workqueue.Len())
	item, _ := controller.workqueue.Get()
	keyItem := item.(KeyItem)
	assert.Equal(t, EventUpdate, keyItem.event)
	assert.Equal(t, ObjectTypeTridentVolume, keyItem.objectType)
	assert.Equal(t, testVolumeReconcileNamespace+"/vol1", keyItem.key)
}

// TestUpdateTridentVolumeHandler_MetadataGenerationBumpAlone_NotEnqueued pins the "don't use the
// metadata.generation filter" decision: TridentVolume's metadata.generation bumps on ANY change
// (resize, state, ...) since the CRD has no status subresource, but this handler's filter only
// cares about the node-owned luksPassphraseNames key, so a size-only change - which still
// bumps metadata.generation - must not enqueue work.
func TestUpdateTridentVolumeHandler_MetadataGenerationBumpAlone_NotEnqueued(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()
	orchestrator := mockcore.NewMockOrchestrator(mockCtrl)
	controller := newTestVolumeReconcileController(t, orchestrator)

	oldVol := createTestTridentVolumeWithConfig(t, "vol1", testVolumeReconcileNamespace, map[string]any{
		"luksPassphraseNames": []string{"a"}, "size": "1Gi",
	})
	oldVol.ObjectMeta.Generation = 5
	newVol := createTestTridentVolumeWithConfig(t, "vol1", testVolumeReconcileNamespace, map[string]any{
		"luksPassphraseNames": []string{"a"}, "size": "5Gi",
	})
	newVol.ObjectMeta.Generation = 6

	initialLen := controller.workqueue.Len()
	controller.updateTridentVolumeHandler(oldVol, newVol)
	assert.Equal(t, initialLen, controller.workqueue.Len())
}

func TestUpdateTridentVolumeHandler_ReorderedNamesIsNoOp(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()
	orchestrator := mockcore.NewMockOrchestrator(mockCtrl)
	controller := newTestVolumeReconcileController(t, orchestrator)

	oldVol := createTestTridentVolumeWithConfig(t, "vol1", testVolumeReconcileNamespace, map[string]any{
		"luksPassphraseNames": []string{"a", "b"},
	})
	newVol := createTestTridentVolumeWithConfig(t, "vol1", testVolumeReconcileNamespace, map[string]any{
		"luksPassphraseNames": []string{"b", "a"},
	})

	initialLen := controller.workqueue.Len()
	controller.updateTridentVolumeHandler(oldVol, newVol)
	assert.Equal(t, initialLen, controller.workqueue.Len(),
		"the names are an unordered set, so a reorder must not enqueue work")
}

func TestUpdateTridentVolumeHandler_WrongTypeDoesNotPanic(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()
	orchestrator := mockcore.NewMockOrchestrator(mockCtrl)
	controller := newTestVolumeReconcileController(t, orchestrator)

	initialLen := controller.workqueue.Len()
	assert.NotPanics(t, func() {
		controller.updateTridentVolumeHandler("not-a-volume", "also-not-a-volume")
	})
	assert.Equal(t, initialLen, controller.workqueue.Len())
}

// TestHandleTridentVolume_ContextKeyAndErrors pins that handleTridentVolume falls back to a background context,
// returns an invalid key, a lister failure, and a core refresh failure other than not found, and pushes nothing
// to the core when the CR cannot be read.
func TestHandleTridentVolume_ContextKeyAndErrors(t *testing.T) {
	const volumeName = "pvc-9e21"
	listerFailed := fmt.Errorf("informer cache unavailable")
	refreshFailed := fmt.Errorf("store unavailable")
	volumeCR := createTestTridentVolumeWithConfig(t, volumeName, testVolumeReconcileNamespace, map[string]any{
		"name": volumeName, "luksPassphraseNames": []string{"luks-2026-a"},
	})

	tests := []struct {
		name       string
		key        string
		ctx        context.Context
		listerErr  error
		setupMocks func(o *mockcore.MockOrchestrator)
		assertErr  assert.ErrorAssertionFunc
	}{
		{
			name: "nil context falls back to a background context", key: testVolumeReconcileNamespace + "/" + volumeName,
			setupMocks: func(o *mockcore.MockOrchestrator) {
				o.EXPECT().RefreshVolumeNodeConfig(context.Background(), volumeName, []string{"luks-2026-a"}).
					Return(nil).Times(1)
			},
			assertErr: assert.NoError,
		},
		{
			name: "invalid key is returned", key: "a/b/c", ctx: context.Background(),
			setupMocks: func(o *mockcore.MockOrchestrator) {
				o.EXPECT().RefreshVolumeNodeConfig(gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
			},
			assertErr: assert.Error,
		},
		{
			name: "lister failure is returned", key: testVolumeReconcileNamespace + "/" + volumeName,
			ctx: context.Background(), listerErr: listerFailed,
			setupMocks: func(o *mockcore.MockOrchestrator) {
				o.EXPECT().RefreshVolumeNodeConfig(gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
			},
			assertErr: func(t assert.TestingT, err error, msgAndArgs ...any) bool {
				return assert.ErrorIs(t, err, listerFailed, msgAndArgs...)
			},
		},
		{
			name: "core refresh failure is returned", key: testVolumeReconcileNamespace + "/" + volumeName,
			ctx: context.Background(),
			setupMocks: func(o *mockcore.MockOrchestrator) {
				o.EXPECT().RefreshVolumeNodeConfig(context.Background(), volumeName, []string{"luks-2026-a"}).
					Return(refreshFailed).Times(1)
			},
			assertErr: func(t assert.TestingT, err error, msgAndArgs ...any) bool {
				return assert.ErrorIs(t, err, refreshFailed, msgAndArgs...)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockCtrl := gomock.NewController(t)
			orchestrator := mockcore.NewMockOrchestrator(mockCtrl)
			controller := newTestVolumeReconcileController(t, orchestrator)
			if tt.listerErr != nil {
				controller.volumesLister = tridentlisters.NewTridentVolumeLister(newErrIndexer(tt.listerErr))
			} else {
				indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
				require.NoError(t, indexer.Add(volumeCR), "the volume must be cached")
				controller.volumesLister = tridentlisters.NewTridentVolumeLister(indexer)
			}
			tt.setupMocks(orchestrator)

			err := controller.handleTridentVolume(&KeyItem{
				key: tt.key, event: EventUpdate, ctx: tt.ctx, objectType: ObjectTypeTridentVolume,
			})

			tt.assertErr(t, err, "handleTridentVolume must report the refresh outcome")
		})
	}
}

// TestUpdateTridentVolumeHandler_UnreadableObjects pins that updateTridentVolumeHandler queues nothing when the new
// object is not a TridentVolume or when either config cannot be parsed for LUKS passphrase names.
func TestUpdateTridentVolumeHandler_UnreadableObjects(t *testing.T) {
	good := createTestTridentVolumeWithConfig(t, "vol1", testVolumeReconcileNamespace, map[string]any{
		"name": "vol1", "luksPassphraseNames": []string{"a"},
	})
	malformed := &tridentv1.TridentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "vol1", Namespace: testVolumeReconcileNamespace},
		Config:     runtime.RawExtension{Raw: []byte(`{"luksPassphraseNames": "not-a-list"}`)},
	}

	tests := []struct {
		name     string
		old, new interface{}
	}{
		{name: "new object is not a TridentVolume", old: good, new: "not-a-volume"},
		{name: "old config cannot be parsed", old: malformed, new: good},
		{name: "new config cannot be parsed", old: good, new: malformed},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockCtrl := gomock.NewController(t)
			controller := newTestVolumeReconcileController(t, mockcore.NewMockOrchestrator(mockCtrl))

			controller.updateTridentVolumeHandler(tt.old, tt.new)

			assert.Equal(t, 0, controller.workqueue.Len(), "an unreadable update must not queue work")
		})
	}
}

// TestConfigLUKSPassphraseNames pins that configLUKSPassphraseNames reads only the LUKS passphrase names from a raw
// volume config, returns no names for an empty config or one without the key, and rejects malformed JSON and a
// value that is not a list of names.
func TestConfigLUKSPassphraseNames(t *testing.T) {
	tests := []struct {
		name      string
		raw       string
		want      []string
		assertErr assert.ErrorAssertionFunc
	}{
		{name: "empty config", raw: "", assertErr: assert.NoError},
		{name: "config without the key", raw: `{"name":"vol1"}`, assertErr: assert.NoError},
		{
			name: "names are read", raw: `{"name":"vol1","luksPassphraseNames":["luks-a","luks-b"]}`,
			want: []string{"luks-a", "luks-b"}, assertErr: assert.NoError,
		},
		{name: "malformed JSON", raw: `{"name":`, assertErr: assert.Error},
		{name: "names are not a list", raw: `{"luksPassphraseNames":"luks-a"}`, assertErr: assert.Error},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := configLUKSPassphraseNames([]byte(tt.raw))

			tt.assertErr(t, err, "configLUKSPassphraseNames must report whether the names could be read")
			assert.Equal(t, tt.want, got, "only the LUKS passphrase names may be returned")
		})
	}
}
