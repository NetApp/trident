// Copyright 2026 NetApp, Inc. All Rights Reserved.

package v1

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/netapp/trident/config"
)

// TestNewTridentVersion pins that a version CR is named for the persistent state, carries the Trident finalizers
// and the running orchestrator version, and converts back to the same persistent state.
func TestNewTridentVersion(t *testing.T) {
	persistent := &config.PersistentStateVersion{
		PersistentStoreVersion: "crdv1",
		OrchestratorAPIVersion: "1",
		PublicationsSynced:     true,
	}

	version, err := NewTridentVersion(persistent)

	require.NoError(t, err, "a version CR must be built from any persistent state")
	assert.Equal(t, "trident", version.Name, "the CR must be named for the persistent state")
	assert.Equal(t, GetTridentFinalizers(), version.Finalizers, "the CR must carry the Trident finalizers")
	assert.Equal(t, "TridentVersion", version.Kind, "the CR must declare its kind")
	assert.Equal(t, config.OrchestratorVersion.String(), version.TridentVersion,
		"the CR must record the running orchestrator version")
	got, err := version.Persistent()
	require.NoError(t, err, "a version CR must always convert back")
	assert.Equal(t, persistent, got, "the persistent state must survive the round trip")
}

// TestTridentVersion_Apply pins that Apply refuses a CR with another name and leaves it unchanged.
func TestTridentVersion_Apply(t *testing.T) {
	version := &TridentVersion{ObjectMeta: metav1.ObjectMeta{Name: "other"}, PersistentStoreVersion: "old"}

	err := version.Apply(&config.PersistentStateVersion{PersistentStoreVersion: "crdv1"})

	assert.ErrorIs(t, err, ErrNamesDontMatch, "a CR with another name must be refused")
	assert.Equal(t, "old", version.PersistentStoreVersion, "a refused Apply must not change the CR")
}
