// Copyright 2022 NetApp, Inc. All Rights Reserved.

package v1

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/netapp/trident/storage"
)

func TestNewSnapshot(t *testing.T) {
	// Build snapshot
	testSnapshot := getFakeSnapshot()

	// Convert to Kubernetes Object using NewTridentSnapshot
	snapshotCRD, err := NewTridentSnapshot(testSnapshot.ConstructPersistent())
	if err != nil {
		t.Fatal("Unable to construct TridentSnapshot CRD: ", err)
	}

	// Build expected Kubernetes Object
	expectedCRD := getFakeSnapshotCRD(testSnapshot)

	// Compare
	if !reflect.DeepEqual(snapshotCRD, expectedCRD) {
		t.Fatalf("TridentSnapshot does not match expected result, got %v expected %v", snapshotCRD, expectedCRD)
	}
}

func TestSnapshot_Persistent(t *testing.T) {
	// Build snapshot
	testSnapshot := getFakeSnapshot()

	// Build expected Kubernetes Object
	snapshotCRD := getFakeSnapshotCRD(testSnapshot)

	// Build persistent object by calling TridentSnapshot.Persistent
	persistent, err := snapshotCRD.Persistent()
	if err != nil {
		t.Fatal("Unable to construct TridentSnapshot persistent object: ", err)
	}

	// Build expected persistent object
	expected := testSnapshot.ConstructPersistent()

	// Compare
	if !reflect.DeepEqual(persistent, expected) {
		t.Fatalf("TridentSnapshot does not match expected result, got %v expected %v", persistent, expected)
	}
}

func getFakeSnapshot() *storage.Snapshot {
	testSnapshotConfig := &storage.SnapshotConfig{
		Version:            "1",
		Name:               "testsnap1",
		InternalName:       "internal_testsnap1",
		VolumeName:         "vol1",
		VolumeInternalName: "internal_vol1",
	}

	now := time.Now().UTC().Format(storage.SnapshotNameFormat)
	size := int64(1000000000)
	testSnapshot := storage.NewSnapshot(testSnapshotConfig, now, size, storage.SnapshotStateOnline)

	return testSnapshot
}

func getFakeSnapshotCRD(snapshot *storage.Snapshot) *TridentSnapshot {
	crd := &TridentSnapshot{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "trident.netapp.io/v1",
			Kind:       "TridentSnapshot",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:       NameFix(snapshot.ID()),
			Finalizers: GetTridentFinalizers(),
		},
		Spec: runtime.RawExtension{
			Raw: MustEncode(json.Marshal(snapshot.ConstructPersistent().Config)),
		},
		Created:   snapshot.Created,
		SizeBytes: snapshot.SizeBytes,
		State:     string(storage.SnapshotStateOnline),
	}

	return crd
}

// TestTridentSnapshot_ApplyNameMismatch pins that Apply refuses a snapshot with another ID and leaves the CR
// unchanged.
func TestTridentSnapshot_ApplyNameMismatch(t *testing.T) {
	crd := &TridentSnapshot{ObjectMeta: metav1.ObjectMeta{Name: NameFix("vol1/snap1")}, SizeBytes: 100}
	persistent := &storage.SnapshotPersistent{Snapshot: storage.Snapshot{
		Config:    &storage.SnapshotConfig{Name: "snap2", VolumeName: "vol1"},
		SizeBytes: 200,
	}}

	err := crd.Apply(persistent)

	assert.ErrorIs(t, err, ErrNamesDontMatch, "a snapshot with another ID must be refused")
	assert.Equal(t, int64(100), crd.SizeBytes, "a refused Apply must not change the CR")
}

// TestTridentSnapshot_StateDefaultsToOnline pins that a snapshot without a state is persisted and read back as
// online.
func TestTridentSnapshot_StateDefaultsToOnline(t *testing.T) {
	persistent := &storage.SnapshotPersistent{Snapshot: storage.Snapshot{
		Config: &storage.SnapshotConfig{Name: "snap1", VolumeName: "vol1"},
	}}

	crd, err := NewTridentSnapshot(persistent)

	require.NoError(t, err, "a snapshot CR must be built from a snapshot without a state")
	assert.Equal(t, string(storage.SnapshotStateOnline), crd.State, "a snapshot without a state must be stored online")
	crd.State = ""
	got, err := crd.Persistent()
	require.NoError(t, err, "a snapshot CR without a state must convert")
	assert.Equal(t, storage.SnapshotStateOnline, got.State, "a CR without a state must read back online")
}

// TestTridentSnapshot_PersistentInvalidSpec pins that a snapshot CR with a corrupt spec returns the decode error.
func TestTridentSnapshot_PersistentInvalidSpec(t *testing.T) {
	crd := &TridentSnapshot{Spec: runtime.RawExtension{Raw: []byte("{invalid")}}

	_, err := crd.Persistent()

	assertJSONSyntaxError(t, err, "a corrupt spec must return the JSON decode error")
}

// TestTridentSnapshot_Finalizers pins that a snapshot CR reads nil finalizers as empty and that removing the Trident
// finalizers keeps foreign ones.
func TestTridentSnapshot_Finalizers(t *testing.T) {
	const foreign = "example.com/keep"
	empty := &TridentSnapshot{}
	assert.Equal(t, []string{}, empty.GetFinalizers(), "nil finalizers must read as an empty slice")
	assert.False(t, empty.HasTridentFinalizers(), "a CR without finalizers has no Trident finalizers")

	crd := &TridentSnapshot{ObjectMeta: metav1.ObjectMeta{
		Finalizers: append([]string{foreign}, GetTridentFinalizers()...),
	}}
	assert.True(t, crd.HasTridentFinalizers(), "a CR with the Trident finalizers must report them")

	crd.RemoveTridentFinalizers()

	assert.Equal(t, []string{foreign}, crd.GetFinalizers(), "removing must keep the foreign finalizers")
	assert.False(t, crd.HasTridentFinalizers(), "removing must drop every Trident finalizer")
}
