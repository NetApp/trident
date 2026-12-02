// Copyright 2026 NetApp, Inc. All Rights Reserved.

package v1

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// tridentFinalizerObject is the finalizer API that the Trident CRs implement.
type tridentFinalizerObject interface {
	GetFinalizers() []string
	HasTridentFinalizers() bool
	AddTridentFinalizers()
	RemoveTridentFinalizers()
}

// assertTridentFinalizers checks the finalizer helpers of the CR that newCR builds: nil finalizers read as an empty
// slice, adding is idempotent and keeps foreign finalizers, and removing drops only the Trident finalizers.
func assertTridentFinalizers(t *testing.T, newCR func(finalizers []string) tridentFinalizerObject) {
	t.Helper()
	const foreign = "example.com/keep"

	empty := newCR(nil)
	assert.Equal(t, []string{}, empty.GetFinalizers(), "nil finalizers must read as an empty slice")
	assert.False(t, empty.HasTridentFinalizers(), "a CR without finalizers has no Trident finalizers")

	cr := newCR([]string{foreign})
	assert.False(t, cr.HasTridentFinalizers(), "a foreign finalizer is not a Trident finalizer")

	cr.AddTridentFinalizers()
	withTrident := append([]string{foreign}, GetTridentFinalizers()...)
	assert.Equal(t, withTrident, cr.GetFinalizers(), "adding must append the Trident finalizers after foreign ones")
	assert.True(t, cr.HasTridentFinalizers(), "a CR with the Trident finalizers must report them")

	cr.AddTridentFinalizers()
	assert.Equal(t, withTrident, cr.GetFinalizers(), "adding again must not duplicate the Trident finalizers")

	cr.RemoveTridentFinalizers()
	assert.Equal(t, []string{foreign}, cr.GetFinalizers(), "removing must keep the foreign finalizers")
	assert.False(t, cr.HasTridentFinalizers(), "removing must drop every Trident finalizer")
}

// tridentAction is the state API that the Trident action CRs implement.
type tridentAction interface {
	IsNew() bool
	IsComplete() bool
	Succeeded() bool
	InProgress() bool
	Failed() bool
}

// assertTridentActionState checks the state predicates of the action CR that newCR builds from a state, a
// completion time and a deletion time.
func assertTridentActionState(t *testing.T, newCR func(state string, completed, deleted *metav1.Time) tridentAction) {
	t.Helper()
	now := metav1.NewTime(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
	zero := metav1.Time{}

	tests := []struct {
		name       string
		state      string
		completed  *metav1.Time
		deleted    *metav1.Time
		isNew      bool
		complete   bool
		succeeded  bool
		inProgress bool
		failed     bool
	}{
		{name: "new", isNew: true},
		{name: "new but being deleted", deleted: &now},
		{name: "in progress", state: TridentActionStateInProgress, inProgress: true},
		{name: "succeeded", state: TridentActionStateSucceeded, completed: &now, complete: true, succeeded: true},
		{name: "failed", state: TridentActionStateFailed, completed: &now, complete: true, failed: true},
		{name: "zero completion time is not complete", state: TridentActionStateFailed, completed: &zero, failed: true},
		{name: "completion time without a state", completed: &now, complete: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cr := newCR(tc.state, tc.completed, tc.deleted)

			assert.Equal(t, tc.isNew, cr.IsNew(), "only an unstarted, undeleted action is new")
			assert.Equal(t, tc.complete, cr.IsComplete(), "only a non-zero completion time marks completion")
			assert.Equal(t, tc.succeeded, cr.Succeeded(), "only the Succeeded state succeeds")
			assert.Equal(t, tc.inProgress, cr.InProgress(), "only the In progress state is in progress")
			assert.Equal(t, tc.failed, cr.Failed(), "only the Failed state fails")
		})
	}
}

// TestTridentActionMirrorUpdate_Finalizers pins the finalizer helpers of a mirror update action.
func TestTridentActionMirrorUpdate_Finalizers(t *testing.T) {
	assertTridentFinalizers(t, func(finalizers []string) tridentFinalizerObject {
		return &TridentActionMirrorUpdate{ObjectMeta: metav1.ObjectMeta{Finalizers: finalizers}}
	})
}

// TestTridentActionMirrorUpdate_State pins how a mirror update action reports new, complete, succeeded, in
// progress and failed.
func TestTridentActionMirrorUpdate_State(t *testing.T) {
	assertTridentActionState(t, func(state string, completed, deleted *metav1.Time) tridentAction {
		action := &TridentActionMirrorUpdate{ObjectMeta: metav1.ObjectMeta{DeletionTimestamp: deleted}}
		action.Status.State = state
		action.Status.CompletionTime = completed
		return action
	})
}
