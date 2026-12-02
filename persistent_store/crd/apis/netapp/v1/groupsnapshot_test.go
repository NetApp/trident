// Copyright 2026 NetApp, Inc. All Rights Reserved.

package v1

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/netapp/trident/storage"
)

func getFakeGroupSnapshotPersistentNamed(name string) *storage.GroupSnapshotPersistent {
	return storage.NewGroupSnapshotPersistent(&storage.GroupSnapshot{
		GroupSnapshotConfig: &storage.GroupSnapshotConfig{
			Version:      "1",
			Name:         name,
			InternalName: name + "-internal",
			VolumeNames:  []string{"pvc-1", "pvc-2"},
		},
		SnapshotIDs: []string{"pvc-1/snapshot-1", "pvc-2/snapshot-1"},
		Created:     "2026-01-01T00:00:00Z",
	})
}

func getFakeGroupSnapshotPersistent() *storage.GroupSnapshotPersistent {
	return getFakeGroupSnapshotPersistentNamed("groupsnapshot-13695cff-d8ab-486e-98df-971a6b235a67")
}

// assertJSONSyntaxError checks that err is a JSON syntax error from decoding the CR spec.
func assertJSONSyntaxError(t assert.TestingT, err error, msgAndArgs ...interface{}) bool {
	var syntaxErr *json.SyntaxError
	return assert.ErrorAs(t, err, &syntaxErr, msgAndArgs...)
}

// TestNewTridentGroupSnapshot pins that a new CR carries the type metadata, the fixed name, the Trident finalizers,
// the snapshot IDs, the creation time and the group snapshot config as its spec.
func TestNewTridentGroupSnapshot(t *testing.T) {
	persistent := getFakeGroupSnapshotPersistent()

	tgs, err := NewTridentGroupSnapshot(persistent)
	require.NoError(t, err, "building a CR from a valid group snapshot must succeed")

	assert.Equal(t, "trident.netapp.io/v1", tgs.APIVersion, "the CR must use the Trident API version")
	assert.Equal(t, "TridentGroupSnapshot", tgs.Kind, "the CR must use the TridentGroupSnapshot kind")
	assert.Equal(t, NameFix(persistent.ID()), tgs.Name, "the CR name must be the fixed group snapshot ID")
	assert.Equal(t, GetTridentFinalizers(), tgs.Finalizers, "a new CR must carry the Trident finalizers")
	assert.Equal(t, persistent.GetSnapshotIDs(), tgs.Snapshots, "the CR must list the member snapshot IDs")
	assert.Equal(t, persistent.GetCreated(), tgs.Created, "the CR must keep the creation time")
	assert.JSONEq(t,
		`{"version":"1","name":"groupsnapshot-13695cff-d8ab-486e-98df-971a6b235a67",
		"internalName":"groupsnapshot-13695cff-d8ab-486e-98df-971a6b235a67-internal","volumeNames":["pvc-1","pvc-2"]}`,
		string(tgs.Spec.Raw), "the CR spec must be the group snapshot config")
}

// TestTridentGroupSnapshot_Apply_NameMismatch pins that Apply refuses a group snapshot whose ID differs from the
// CR name and leaves the spec untouched.
func TestTridentGroupSnapshot_Apply_NameMismatch(t *testing.T) {
	tgs := &TridentGroupSnapshot{ObjectMeta: metav1.ObjectMeta{Name: "other"}}

	err := tgs.Apply(getFakeGroupSnapshotPersistent())
	assert.ErrorIs(t, err, ErrNamesDontMatch, "Apply must reject a group snapshot with a different name")
	assert.Nil(t, tgs.Spec.Raw, "a rejected Apply must not write the spec")
}

// TestTridentGroupSnapshot_Persistent pins that Persistent round-trips a CR built by NewTridentGroupSnapshot and
// returns the decode error for a malformed spec.
func TestTridentGroupSnapshot_Persistent(t *testing.T) {
	t.Run("RoundTrip", func(t *testing.T) {
		expected := getFakeGroupSnapshotPersistent()
		tgs, err := NewTridentGroupSnapshot(expected)
		require.NoError(t, err, "building a CR from a valid group snapshot must succeed")

		persistent, err := tgs.Persistent()
		require.NoError(t, err, "a CR built from a group snapshot must convert back")
		assert.Equal(t, expected, persistent, "the round trip must return the original group snapshot")
	})

	t.Run("InvalidSpec", func(t *testing.T) {
		tgs := &TridentGroupSnapshot{Spec: runtime.RawExtension{Raw: []byte("{invalid")}}

		persistent, err := tgs.Persistent()
		assertJSONSyntaxError(t, err, "a malformed spec must return the JSON decode error")
		assert.Nil(t, persistent, "a malformed spec must not return a group snapshot")
	})
}

// TestTridentGroupSnapshot_Metadata pins the kind, object metadata and finalizer helpers of a group snapshot CR.
func TestTridentGroupSnapshot_Metadata(t *testing.T) {
	tgs := &TridentGroupSnapshot{ObjectMeta: metav1.ObjectMeta{Name: "gs"}}

	assert.Equal(t, "TridentGroupSnapshot", tgs.GetKind(), "GetKind must return the CR kind")
	assert.Equal(t, tgs.ObjectMeta, tgs.GetObjectMeta(), "GetObjectMeta must return the CR metadata")
	assert.Equal(t, []string{}, tgs.GetFinalizers(), "nil finalizers must be returned as an empty slice")
	assert.False(t, tgs.HasTridentFinalizers(), "a CR without finalizers has no Trident finalizers")

	tgs.Finalizers = GetTridentFinalizers()
	assert.Equal(t, GetTridentFinalizers(), tgs.GetFinalizers(), "GetFinalizers must return the set finalizers")
	assert.True(t, tgs.HasTridentFinalizers(), "a CR with the Trident finalizers must report them")

	tgs.RemoveTridentFinalizers()
	assert.False(t, tgs.HasTridentFinalizers(), "RemoveTridentFinalizers must drop the Trident finalizers")
	assert.Empty(t, tgs.GetFinalizers(), "no finalizers may remain after removing the Trident ones")
}

// TestTridentGroupSnapshotList_Persistent pins that a CR list converts every item in order and fails as a whole
// when any item has a malformed spec.
func TestTridentGroupSnapshotList_Persistent(t *testing.T) {
	first := getFakeGroupSnapshotPersistentNamed("groupsnapshot-first")
	second := getFakeGroupSnapshotPersistentNamed("groupsnapshot-second")
	firstCR, err := NewTridentGroupSnapshot(first)
	require.NoError(t, err, "building the first CR must succeed")
	secondCR, err := NewTridentGroupSnapshot(second)
	require.NoError(t, err, "building the second CR must succeed")
	invalid := &TridentGroupSnapshot{Spec: runtime.RawExtension{Raw: []byte("{invalid")}}

	tests := []struct {
		name      string
		items     []*TridentGroupSnapshot
		expected  []*storage.GroupSnapshotPersistent
		assertErr assert.ErrorAssertionFunc
	}{
		{name: "Empty", items: nil, expected: []*storage.GroupSnapshotPersistent{}, assertErr: assert.NoError},
		{
			name:      "Valid",
			items:     []*TridentGroupSnapshot{firstCR, secondCR},
			expected:  []*storage.GroupSnapshotPersistent{first, second},
			assertErr: assert.NoError,
		},
		{name: "InvalidItem", items: []*TridentGroupSnapshot{firstCR, invalid}, assertErr: assertJSONSyntaxError},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			list := &TridentGroupSnapshotList{Items: tc.items}

			result, err := list.Persistent()
			tc.assertErr(t, err, "the list conversion must fail only when an item spec is malformed")
			if tc.expected == nil {
				assert.Nil(t, result, "a failed list conversion must not return partial results")
				return
			}
			assert.Equal(t, tc.expected, result, "every item must be converted, in order")
		})
	}
}
