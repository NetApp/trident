// Copyright 2026 NetApp, Inc. All Rights Reserved.

package v1

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// TestAddToScheme pins that every Trident CR and its list are registered under trident.netapp.io/v1.
func TestAddToScheme(t *testing.T) {
	scheme := runtime.NewScheme()

	require.NoError(t, AddToScheme(scheme), "the Trident types must register")

	kinds := []string{
		"TridentBackend", "TridentObjectStore", "TridentBucket", "TridentBucketAccess", "TridentMirrorRelationship",
		"TridentActionMirrorUpdate", "TridentSnapshotInfo", "TridentBackendConfig", "TridentVolume",
		"TridentVolumePublication", "TridentStorageClass", "TridentTransaction", "TridentNode",
		"TridentNodeRemediation", "TridentNodeRemediationTemplate", "TridentVersion", "TridentSnapshot",
		"TridentGroupSnapshot", "TridentVolumeReference", "TridentActionSnapshotRestore", "TridentAutogrowPolicy",
		"TridentAutogrowRequestInternal", "TridentVolumeMove",
	}
	for _, kind := range kinds {
		assert.True(t, scheme.Recognizes(SchemeGroupVersion.WithKind(kind)), "%s must be registered", kind)
		assert.True(t, scheme.Recognizes(SchemeGroupVersion.WithKind(kind+"List")), "%sList must be registered", kind)
	}
	assert.False(t, scheme.Recognizes(SchemeGroupVersion.WithKind("TridentUnknown")), "unknown kinds stay unknown")
}

// TestKindAndResource pins that Kind and Resource qualify their names with the Trident group.
func TestKindAndResource(t *testing.T) {
	assert.Equal(t, schema.GroupKind{Group: "trident.netapp.io", Kind: "TridentVolume"}, Kind("TridentVolume"),
		"Kind must qualify the kind with the Trident group")
	assert.Equal(t, schema.GroupResource{Group: "trident.netapp.io", Resource: "tridentvolumes"},
		Resource("tridentvolumes"), "Resource must qualify the resource with the Trident group")
}
