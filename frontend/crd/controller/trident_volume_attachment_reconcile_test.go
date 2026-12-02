// Copyright 2026 NetApp, Inc. All Rights Reserved.

package controller

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"

	"github.com/netapp/trident/frontend/csi"
	mockindexers "github.com/netapp/trident/mocks/mock_frontend/crd/controller/indexers"
	mockindexer "github.com/netapp/trident/mocks/mock_frontend/crd/controller/indexers/indexer"
	tridentv1 "github.com/netapp/trident/persistent_store/crd/apis/netapp/v1"
	tridentlisters "github.com/netapp/trident/persistent_store/crd/client/listers/netapp/v1"
	storageattribute "github.com/netapp/trident/storage_attribute"
	"github.com/netapp/trident/utils/errors"
)

func TestIsAttachedTridentVolumeAttachment(t *testing.T) {
	volumeID := "vol-1"
	nodeID := "node-1"

	tests := map[string]struct {
		attachment *storagev1.VolumeAttachment
		want       bool
	}{
		"attached trident volume": {
			attachment: testVolumeAttachment(volumeID, nodeID, storageattribute.NVMe, "192.0.2.10"),
			want:       true,
		},
		"nil attachment": {},
		"wrong attacher": {
			attachment: func() *storagev1.VolumeAttachment {
				va := testVolumeAttachment(volumeID, nodeID, storageattribute.NVMe, "192.0.2.10")
				va.Spec.Attacher = "csi.other.io"
				return va
			}(),
		},
		"not attached": {
			attachment: func() *storagev1.VolumeAttachment {
				va := testVolumeAttachment(volumeID, nodeID, storageattribute.NVMe, "192.0.2.10")
				va.Status.Attached = false
				return va
			}(),
		},
		"empty metadata": {
			attachment: func() *storagev1.VolumeAttachment {
				va := testVolumeAttachment(volumeID, nodeID, storageattribute.NVMe, "192.0.2.10")
				va.Status.AttachmentMetadata = nil
				return va
			}(),
		},
		"wrong node": {
			attachment: testVolumeAttachment(volumeID, "other-node", storageattribute.NVMe, "192.0.2.10"),
		},
		"wrong volume": {
			attachment: testVolumeAttachment("other-vol", nodeID, storageattribute.NVMe, "192.0.2.10"),
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, test.want, isAttachedTridentVolumeAttachment(test.attachment, volumeID, nodeID))
		})
	}
}

func TestTargetIPHandlerForAttachment(t *testing.T) {
	volumeID := "vol-1"
	nodeID := "node-1"

	tests := map[string]struct {
		attachment  *storagev1.VolumeAttachment
		wantOK      bool
		wantSANType string
		wantKey     string
		wantCurrent string
		wantEncoded string
	}{
		"nvme is registered": {
			attachment:  testVolumeAttachment(volumeID, nodeID, storageattribute.NVMe, "192.0.2.10"),
			wantOK:      true,
			wantSANType: storageattribute.NVMe,
			wantKey:     nvmeTargetIPsMetadataKey,
			wantCurrent: "192.0.2.10",
			wantEncoded: "192.0.2.10,192.0.2.11",
		},
		"iscsi is not registered yet": {
			attachment: testVolumeAttachment(volumeID, nodeID, storageattribute.ISCSI, "192.0.2.10"),
		},
		"fcp is not registered yet": {
			attachment: testVolumeAttachment(volumeID, nodeID, storageattribute.FCP, "192.0.2.10"),
		},
		"nil attachment": {},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			handler, ok := targetIPHandlerForAttachment(test.attachment)
			assert.Equal(t, test.wantOK, ok)
			if !test.wantOK {
				return
			}
			assert.Equal(t, test.wantSANType, handler.sanType)
			assert.Equal(t, test.wantKey, handler.metadataKey)
			assert.Equal(t, test.wantCurrent, handler.current(test.attachment))
			assert.Equal(t, test.wantEncoded, handler.encode([]string{"192.0.2.10", "192.0.2.11"}))
		})
	}
}

func TestUpdateTridentVolumeAttachmentTargetIPs_NVMe(t *testing.T) {
	volumeID := "vol-1"
	nodeID := "node-1"
	attachment := testVolumeAttachment(volumeID, nodeID, storageattribute.NVMe, "192.0.2.10")
	controller := &TridentCrdController{
		kubeClientset: k8sfake.NewSimpleClientset(attachment),
	}

	err := controller.updateTridentVolumeAttachmentTargetIPs(
		context.Background(), attachment.Name, volumeID, nodeID, []string{"192.0.2.11", "192.0.2.12"},
	)

	require.NoError(t, err)
	updated, err := controller.kubeClientset.StorageV1().VolumeAttachments().Get(
		context.Background(), attachment.Name, metav1.GetOptions{},
	)
	require.NoError(t, err)
	assert.Equal(t, "192.0.2.11,192.0.2.12", updated.Status.AttachmentMetadata[nvmeTargetIPsMetadataKey])
}

func TestUpdateTridentVolumeAttachmentTargetIPs_UnregisteredProtocolSkipped(t *testing.T) {
	volumeID := "vol-1"
	nodeID := "node-1"
	attachment := testVolumeAttachment(volumeID, nodeID, storageattribute.ISCSI, "192.0.2.10")
	attachment.Status.AttachmentMetadata["iscsiTargetPortal"] = "192.0.2.10"
	controller := &TridentCrdController{
		kubeClientset: k8sfake.NewSimpleClientset(attachment),
	}

	err := controller.updateTridentVolumeAttachmentTargetIPs(
		context.Background(), attachment.Name, volumeID, nodeID, []string{"192.0.2.11"},
	)

	require.NoError(t, err)
	updated, err := controller.kubeClientset.StorageV1().VolumeAttachments().Get(
		context.Background(), attachment.Name, metav1.GetOptions{},
	)
	require.NoError(t, err)
	assert.Equal(t, "192.0.2.10", updated.Status.AttachmentMetadata["iscsiTargetPortal"])
	assert.Empty(t, updated.Status.AttachmentMetadata[nvmeTargetIPsMetadataKey])
}

func testVolumeAttachment(volumeID, nodeID, sanType, targetIPs string) *storagev1.VolumeAttachment {
	metadata := map[string]string{"SANType": sanType}
	if sanType == storageattribute.NVMe {
		metadata[nvmeTargetIPsMetadataKey] = targetIPs
	}

	return &storagev1.VolumeAttachment{
		ObjectMeta: metav1.ObjectMeta{Name: "va-" + volumeID + "-" + nodeID + "-" + sanType},
		Spec: storagev1.VolumeAttachmentSpec{
			Attacher: csi.Provisioner,
			NodeName: nodeID,
			Source:   storagev1.VolumeAttachmentSource{PersistentVolumeName: &volumeID},
		},
		Status: storagev1.VolumeAttachmentStatus{
			Attached:           true,
			AttachmentMetadata: metadata,
		},
	}
}

// errVolumePublicationLister is a TridentVolumePublication lister whose List fails with err.
type errVolumePublicationLister struct {
	tridentlisters.TridentVolumePublicationLister
	err error
}

func (l *errVolumePublicationLister) List(labels.Selector) ([]*tridentv1.TridentVolumePublication, error) {
	return nil, l.err
}

// countVolumeAttachmentStatusUpdates returns how many VolumeAttachment status updates the fake clientset recorded.
func countVolumeAttachmentStatusUpdates(kubeClient *k8sfake.Clientset) int {
	count := 0
	for _, action := range kubeClient.Actions() {
		if action.GetVerb() == "update" && action.GetResource().Resource == "volumeattachments" &&
			action.GetSubresource() == "status" {
			count++
		}
	}
	return count
}

// TestHandleBackendDataLIFsChange pins that handleBackendDataLIFsChange writes a backend's latest published data
// LIFs into each attached NVMe VolumeAttachment of that backend's publications, skips attachments that are
// detached, on another node, of an unregistered protocol, or already current, does nothing when no LIFs are
// published, and defers every transient failure so the backend is retried.
func TestHandleBackendDataLIFsChange(t *testing.T) {
	const (
		backendUUID = "5e7a-backend-uuid"
		otherUUID   = "0b44-other-backend"
		volumeID    = "pvc-11aa"
		nodeID      = "worker-a"
	)
	reqCtx := context.Background()
	publication := func(name, backend, volume, node string) *tridentv1.TridentVolumePublication {
		return &tridentv1.TridentVolumePublication{
			ObjectMeta:  metav1.ObjectMeta{Name: name, Namespace: "trident"},
			BackendUUID: backend, VolumeID: volume, NodeID: node,
		}
	}
	nvmeVA := func(targetIPs string) *storagev1.VolumeAttachment {
		return testVolumeAttachment(volumeID, nodeID, storageattribute.NVMe, targetIPs)
	}
	detachedVA := nvmeVA("192.0.2.10")
	detachedVA.Name = "va-detached"
	detachedVA.Status.Attached = false
	otherNodeVA := testVolumeAttachment(volumeID, "worker-b", storageattribute.NVMe, "192.0.2.10")
	iscsiVA := testVolumeAttachment(volumeID, nodeID, storageattribute.ISCSI, "")
	deferred := func(fragment string) assert.ErrorAssertionFunc {
		return func(t assert.TestingT, err error, msgAndArgs ...any) bool {
			return assert.True(t, errors.IsReconcileDeferredError(err), msgAndArgs...) &&
				assert.ErrorContains(t, err, fragment, msgAndArgs...)
		}
	}

	tests := []struct {
		name          string
		backendUUID   string
		backends      []*tridentv1.TridentBackend
		backendErr    error
		publications  []*tridentv1.TridentVolumePublication
		pubListErr    error
		cacheSynced   *bool
		vaLookups     int
		cachedVAs     []*storagev1.VolumeAttachment
		vaLookupErr   error
		updateErr     error
		wantUpdates   int
		wantTargetIPs map[string]string
		assertErr     assert.ErrorAssertionFunc
	}{
		{
			name: "empty backend UUID is rejected", backendUUID: "",
			assertErr: func(t assert.TestingT, err error, msgAndArgs ...any) bool {
				return assert.ErrorContains(t, err, "backend UUID is empty", msgAndArgs...) &&
					assert.False(t, errors.IsReconcileDeferredError(err), msgAndArgs...)
			},
		},
		{
			name: "backend lister failure is deferred", backendUUID: backendUUID,
			backendErr: fmt.Errorf("cache unavailable"), assertErr: deferred("could not read TridentBackend data LIFs"),
		},
		{
			name: "unknown backend needs no reconcile", backendUUID: backendUUID,
			backends:  []*tridentv1.TridentBackend{tridentBackendWithDataLIFs(otherUUID, "192.0.2.20")},
			assertErr: assert.NoError,
		},
		{
			name: "backend without published data LIFs needs no reconcile", backendUUID: backendUUID,
			backends:  []*tridentv1.TridentBackend{tridentBackendWithDataLIFs(backendUUID)},
			assertErr: assert.NoError,
		},
		{
			name: "unsynced volume attachment cache is deferred", backendUUID: backendUUID,
			backends:    []*tridentv1.TridentBackend{tridentBackendWithDataLIFs(backendUUID, "192.0.2.20")},
			cacheSynced: new(false), assertErr: deferred("volume attachment cache is not synced"),
		},
		{
			name: "publication lister failure is deferred", backendUUID: backendUUID,
			backends:    []*tridentv1.TridentBackend{tridentBackendWithDataLIFs(backendUUID, "192.0.2.20")},
			cacheSynced: new(true), pubListErr: fmt.Errorf("cache unavailable"),
			assertErr: deferred("could not list volume publications"),
		},
		{
			name: "publications of other backends or without volume or node are skipped", backendUUID: backendUUID,
			backends:    []*tridentv1.TridentBackend{tridentBackendWithDataLIFs(backendUUID, "192.0.2.20")},
			cacheSynced: new(true),
			publications: []*tridentv1.TridentVolumePublication{
				publication("other-backend", otherUUID, volumeID, nodeID),
				publication("no-volume", backendUUID, "", nodeID),
				publication("no-node", backendUUID, volumeID, ""),
			},
			assertErr: assert.NoError,
		},
		{
			name: "stale NVMe target IPs are replaced once per volume and node", backendUUID: backendUUID,
			backends:    []*tridentv1.TridentBackend{tridentBackendWithDataLIFs(backendUUID, "192.0.2.20", "192.0.2.21")},
			cacheSynced: new(true),
			publications: []*tridentv1.TridentVolumePublication{
				publication("pub-1", backendUUID, volumeID, nodeID),
				publication("pub-1-duplicate", backendUUID, volumeID, nodeID),
			},
			vaLookups: 1, cachedVAs: []*storagev1.VolumeAttachment{nvmeVA("192.0.2.10")}, wantUpdates: 1,
			wantTargetIPs: map[string]string{nvmeVA("").Name: "192.0.2.20,192.0.2.21"},
			assertErr:     assert.NoError,
		},
		{
			name: "authoritative empty data LIFs clear the target IPs", backendUUID: backendUUID,
			backends:     []*tridentv1.TridentBackend{tridentBackendWithEmptyDataLIFs(backendUUID)},
			cacheSynced:  new(true),
			publications: []*tridentv1.TridentVolumePublication{publication("pub-1", backendUUID, volumeID, nodeID)},
			vaLookups:    1, cachedVAs: []*storagev1.VolumeAttachment{nvmeVA("192.0.2.10")}, wantUpdates: 1,
			wantTargetIPs: map[string]string{nvmeVA("").Name: ""},
			assertErr:     assert.NoError,
		},
		{
			name: "current, detached, other-node, and unregistered attachments are left alone", backendUUID: backendUUID,
			backends:     []*tridentv1.TridentBackend{tridentBackendWithDataLIFs(backendUUID, "192.0.2.10")},
			cacheSynced:  new(true),
			publications: []*tridentv1.TridentVolumePublication{publication("pub-1", backendUUID, volumeID, nodeID)},
			vaLookups:    1,
			cachedVAs:    []*storagev1.VolumeAttachment{nil, nvmeVA("192.0.2.10"), detachedVA, otherNodeVA, iscsiVA},
			assertErr:    assert.NoError,
		},
		{
			name: "volume attachment lookup failure is deferred", backendUUID: backendUUID,
			backends:     []*tridentv1.TridentBackend{tridentBackendWithDataLIFs(backendUUID, "192.0.2.20")},
			cacheSynced:  new(true),
			publications: []*tridentv1.TridentVolumePublication{publication("pub-1", backendUUID, volumeID, nodeID)},
			vaLookups:    1, vaLookupErr: fmt.Errorf("index missing"),
			assertErr: deferred("could not list volume attachments for volume " + volumeID),
		},
		{
			name: "volume attachment update failure is deferred", backendUUID: backendUUID,
			backends:     []*tridentv1.TridentBackend{tridentBackendWithDataLIFs(backendUUID, "192.0.2.20")},
			cacheSynced:  new(true),
			publications: []*tridentv1.TridentVolumePublication{publication("pub-1", backendUUID, volumeID, nodeID)},
			vaLookups:    1, cachedVAs: []*storagev1.VolumeAttachment{nvmeVA("192.0.2.10")},
			updateErr: fmt.Errorf("apiserver unavailable"), wantUpdates: 1,
			wantTargetIPs: map[string]string{nvmeVA("").Name: "192.0.2.10"},
			assertErr:     deferred("could not update volume attachment " + nvmeVA("").Name),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			controller, mockCtrl, _ := setupBackendConfigTest(t)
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
			if tt.pubListErr != nil {
				controller.volumePublicationsLister = &errVolumePublicationLister{err: tt.pubListErr}
			} else {
				indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
				for _, pub := range tt.publications {
					require.NoError(t, indexer.Add(pub), "the publication must be cached")
				}
				controller.volumePublicationsLister = tridentlisters.NewTridentVolumePublicationLister(indexer)
			}
			var seeded []runtime.Object
			for _, va := range tt.cachedVAs {
				if va != nil {
					seeded = append(seeded, va.DeepCopy())
				}
			}
			kubeClient := k8sfake.NewSimpleClientset(seeded...)
			if tt.updateErr != nil {
				kubeClient.PrependReactor("update", "volumeattachments", func(ktesting.Action) (bool, runtime.Object, error) {
					return true, nil, tt.updateErr
				})
			}
			controller.kubeClientset = kubeClient
			mockIdxs := mockindexers.NewMockIndexers(mockCtrl)
			mockVaIdx := mockindexer.NewMockVolumeAttachmentIndexer(mockCtrl)
			controller.indexers = mockIdxs
			if tt.cacheSynced != nil {
				mockIdxs.EXPECT().VolumeAttachmentIndexer().Return(mockVaIdx).Times(1)
				mockVaIdx.EXPECT().WaitForCacheSync(reqCtx).Return(*tt.cacheSynced).Times(1)
			} else {
				mockIdxs.EXPECT().VolumeAttachmentIndexer().Times(0)
			}
			mockVaIdx.EXPECT().GetCachedVolumeAttachmentsByVolume(reqCtx, volumeID).
				Return(tt.cachedVAs, tt.vaLookupErr).Times(tt.vaLookups)

			err := controller.handleBackendDataLIFsChange(reqCtx, tt.backendUUID)

			tt.assertErr(t, err, "handleBackendDataLIFsChange must report the reconcile outcome")
			assert.Equal(t, tt.wantUpdates, countVolumeAttachmentStatusUpdates(kubeClient),
				"only stale attached NVMe VolumeAttachments may be written")
			for name, wantIPs := range tt.wantTargetIPs {
				got, err := kubeClient.StorageV1().VolumeAttachments().Get(reqCtx, name, metav1.GetOptions{})
				require.NoError(t, err, "the VolumeAttachment must still exist")
				assert.Equal(t, wantIPs, got.Status.AttachmentMetadata[nvmeTargetIPsMetadataKey],
					"the VolumeAttachment must carry the backend's latest data LIFs")
			}
		})
	}
}

// TestUpdateTridentVolumeAttachmentTargetIPs_SkipsAndErrors pins that updateTridentVolumeAttachmentTargetIPs
// treats a VolumeAttachment that is gone, no longer attached to the volume and node, or already current as
// nothing to do, and returns Get and UpdateStatus failures.
func TestUpdateTridentVolumeAttachmentTargetIPs_SkipsAndErrors(t *testing.T) {
	const (
		volumeID = "pvc-22bb"
		nodeID   = "worker-c"
	)
	reqCtx := context.Background()
	apiFailed := fmt.Errorf("apiserver unavailable")
	va := testVolumeAttachment(volumeID, nodeID, storageattribute.NVMe, "192.0.2.10")

	tests := []struct {
		name        string
		seeded      *storagev1.VolumeAttachment
		nodeID      string
		failVerb    string
		dataLIFs    []string
		wantUpdates int
		wantIPs     string
		assertErr   assert.ErrorAssertionFunc
	}{
		{name: "attachment that is gone needs no update", nodeID: nodeID, dataLIFs: []string{"192.0.2.30"},
			assertErr: assert.NoError},
		{
			name: "attachment moved to another node is left alone", seeded: va, nodeID: "worker-d",
			dataLIFs: []string{"192.0.2.30"}, wantIPs: "192.0.2.10", assertErr: assert.NoError,
		},
		{
			name: "attachment that is already current is left alone", seeded: va, nodeID: nodeID,
			dataLIFs: []string{"192.0.2.10"}, wantIPs: "192.0.2.10", assertErr: assert.NoError,
		},
		{
			name: "get failure is returned", seeded: va, nodeID: nodeID, failVerb: "get",
			dataLIFs: []string{"192.0.2.30"}, wantIPs: "192.0.2.10",
			assertErr: func(t assert.TestingT, err error, msgAndArgs ...any) bool {
				return assert.ErrorIs(t, err, apiFailed, msgAndArgs...)
			},
		},
		{
			name: "status update failure is returned", seeded: va, nodeID: nodeID, failVerb: "update",
			dataLIFs: []string{"192.0.2.30"}, wantUpdates: 1, wantIPs: "192.0.2.10",
			assertErr: func(t assert.TestingT, err error, msgAndArgs ...any) bool {
				return assert.ErrorIs(t, err, apiFailed, msgAndArgs...)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var kubeClient *k8sfake.Clientset
			if tt.seeded != nil {
				kubeClient = k8sfake.NewSimpleClientset(tt.seeded.DeepCopy())
			} else {
				kubeClient = k8sfake.NewSimpleClientset()
			}
			if tt.failVerb != "" {
				kubeClient.PrependReactor(tt.failVerb, "volumeattachments", func(ktesting.Action) (bool, runtime.Object, error) {
					return true, nil, apiFailed
				})
			}
			controller := &TridentCrdController{kubeClientset: kubeClient}

			err := controller.updateTridentVolumeAttachmentTargetIPs(reqCtx, va.Name, volumeID, tt.nodeID, tt.dataLIFs)

			tt.assertErr(t, err, "the update outcome must be reported")
			assert.Equal(t, tt.wantUpdates, countVolumeAttachmentStatusUpdates(kubeClient),
				"the status may be written only for a stale attachment of this volume and node")
			if tt.seeded != nil {
				got, err := kubeClient.Tracker().Get(storagev1.SchemeGroupVersion.WithResource("volumeattachments"), "", va.Name)
				require.NoError(t, err, "the VolumeAttachment must still exist")
				assert.Equal(t, tt.wantIPs, got.(*storagev1.VolumeAttachment).Status.AttachmentMetadata[nvmeTargetIPsMetadataKey],
					"the stored target IPs must change only on a successful update")
			}
		})
	}
}

// TestVolumeAttachmentTargetIPHandler_NilMetadata pins that the target IP handler reads no IPs from an
// attachment without metadata and creates the metadata map when it writes IPs.
func TestVolumeAttachmentTargetIPHandler_NilMetadata(t *testing.T) {
	handler := volumeAttachmentTargetIPHandlers[storageattribute.NVMe]

	assert.Empty(t, handler.current(nil), "a nil attachment must have no target IPs")
	attachment := &storagev1.VolumeAttachment{}
	assert.Empty(t, handler.current(attachment), "an attachment without metadata must have no target IPs")

	handler.apply(attachment, []string{"192.0.2.40", "192.0.2.41"})

	assert.Equal(t, map[string]string{nvmeTargetIPsMetadataKey: "192.0.2.40,192.0.2.41"},
		attachment.Status.AttachmentMetadata, "apply must create the metadata and store the joined IPs")
}
