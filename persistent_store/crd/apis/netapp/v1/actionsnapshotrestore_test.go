// Copyright 2026 NetApp, Inc. All Rights Reserved.

package v1

import (
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// TestTridentActionSnapshotRestore_Finalizers pins the finalizer helpers of a snapshot restore action.
func TestTridentActionSnapshotRestore_Finalizers(t *testing.T) {
	assertTridentFinalizers(t, func(finalizers []string) tridentFinalizerObject {
		return &TridentActionSnapshotRestore{ObjectMeta: metav1.ObjectMeta{Finalizers: finalizers}}
	})
}

// TestTridentActionSnapshotRestore_State pins how a snapshot restore action reports new, complete, succeeded, in
// progress and failed.
func TestTridentActionSnapshotRestore_State(t *testing.T) {
	assertTridentActionState(t, func(state string, completed, deleted *metav1.Time) tridentAction {
		action := &TridentActionSnapshotRestore{ObjectMeta: metav1.ObjectMeta{DeletionTimestamp: deleted}}
		action.Status.State = state
		action.Status.CompletionTime = completed
		return action
	})
}
