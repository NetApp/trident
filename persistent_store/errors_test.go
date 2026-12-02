// Copyright 2026 NetApp, Inc. All Rights Reserved.

package persistentstore

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// TestIsStatusNotFoundError pins that only a Kubernetes status error with code 404 is a status not-found error.
func TestIsStatusNotFoundError(t *testing.T) {
	resource := schema.GroupResource{Group: "trident.netapp.io", Resource: "tridentnodes"}

	tests := []struct {
		name     string
		err      error
		expected bool
	}{
		{name: "nil error"},
		{name: "plain error", err: fmt.Errorf("not found")},
		{name: "status not found", err: k8serrors.NewNotFound(resource, "node1"), expected: true},
		{name: "status conflict", err: k8serrors.NewConflict(resource, "node1", fmt.Errorf("conflict"))},
		{name: "wrapped status not found", err: fmt.Errorf("wrapped: %w", k8serrors.NewNotFound(resource, "node1"))},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.expected, IsStatusNotFoundError(tc.err), "only an unwrapped 404 status is not found")
		})
	}
}

// TestAlreadyExistsError pins the AlreadyExists message and that only an AlreadyExistsError is recognised.
func TestAlreadyExistsError(t *testing.T) {
	err := NewAlreadyExistsError("TridentVolumePublication", "pvc-1.node-1")

	assert.EqualError(t, err, "TridentVolumePublication pvc-1.node-1 already exists",
		"the error must name the resource type and name")

	tests := []struct {
		name     string
		err      error
		expected bool
	}{
		{name: "nil error"},
		{name: "plain error", err: fmt.Errorf("pvc-1.node-1 already exists")},
		{name: "already exists error", err: err, expected: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.expected, IsAlreadyExistsError(tc.err), "only an AlreadyExistsError is recognised")
		})
	}
}
