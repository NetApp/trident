// Copyright 2026 NetApp, Inc. All Rights Reserved.

package v1

import (
	"testing"

	"github.com/stretchr/testify/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// TestTridentSnapshotInfo_Finalizers pins the finalizer helpers of a snapshot info CR.
func TestTridentSnapshotInfo_Finalizers(t *testing.T) {
	assertTridentFinalizers(t, func(finalizers []string) tridentFinalizerObject {
		return &TridentSnapshotInfo{ObjectMeta: metav1.ObjectMeta{Finalizers: finalizers}}
	})
}

// TestTridentSnapshotInfo_IsValid pins that a snapshot info CR is valid only when it names a snapshot.
func TestTridentSnapshotInfo_IsValid(t *testing.T) {
	tests := []struct {
		name         string
		snapshotName string
		valid        bool
		reason       string
	}{
		{name: "snapshot name set", snapshotName: "snap-1", valid: true},
		{name: "snapshot name empty", reason: "snapshotName must be set"},
		{name: "snapshot name blank", snapshotName: " \t ", reason: "snapshotName must be set"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			info := &TridentSnapshotInfo{}
			info.Spec.SnapshotName = tc.snapshotName

			valid, reason := info.IsValid()

			assert.Equal(t, tc.valid, valid, "only a CR with a non-blank snapshot name is valid")
			assert.Equal(t, tc.reason, reason, "an invalid CR must say why")
		})
	}
}
