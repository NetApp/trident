// Copyright 2026 NetApp, Inc. All Rights Reserved.

package v1

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/netapp/trident/storage"
	"github.com/netapp/trident/utils/models"
)

func getFakeVolumeMove() *TridentVolumeMove {
	return &TridentVolumeMove{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pvc-123",
			Namespace: "trident",
		},
		Spec: TridentVolumeMoveSpec{
			SourceNode: "node1",
			SourcePool: "aggr1",
			TargetNode: "node2",
			TargetPool: "aggr2",
		},
	}
}

// errorContains returns an assertErr that checks err carries the given fragment of the product message.
func errorContains(fragment string) assert.ErrorAssertionFunc {
	return func(t assert.TestingT, err error, msgAndArgs ...interface{}) bool {
		return assert.ErrorContains(t, err, fragment, msgAndArgs...)
	}
}

// TestTridentVolumeMove_Validate pins that Validate accepts a complete spec (including a zero DeleteAfterSuccess)
// and rejects a negative DeleteAfterSuccess and each empty source/target field with its own message.
func TestTridentVolumeMove_Validate(t *testing.T) {
	tests := []struct {
		name      string
		mutate    func(*TridentVolumeMove)
		assertErr assert.ErrorAssertionFunc
	}{
		{
			name:      "Valid",
			mutate:    func(*TridentVolumeMove) {},
			assertErr: assert.NoError,
		},
		{
			name: "ValidWithZeroDeleteAfterSuccess",
			mutate: func(tvm *TridentVolumeMove) {
				tvm.Spec.DeleteAfterSuccess = &metav1.Duration{}
			},
			assertErr: assert.NoError,
		},
		{
			name: "NegativeDeleteAfterSuccess",
			mutate: func(tvm *TridentVolumeMove) {
				tvm.Spec.DeleteAfterSuccess = &metav1.Duration{Duration: -time.Second}
			},
			assertErr: errorContains("delete after success is negative"),
		},
		{
			name:      "EmptyTargetPool",
			mutate:    func(tvm *TridentVolumeMove) { tvm.Spec.TargetPool = "" },
			assertErr: errorContains("target pool is empty"),
		},
		{
			name:      "EmptyTargetNode",
			mutate:    func(tvm *TridentVolumeMove) { tvm.Spec.TargetNode = "" },
			assertErr: errorContains("target node is empty"),
		},
		{
			name:      "EmptySourcePool",
			mutate:    func(tvm *TridentVolumeMove) { tvm.Spec.SourcePool = "" },
			assertErr: errorContains("source pool is empty"),
		},
		{
			name:      "EmptySourceNode",
			mutate:    func(tvm *TridentVolumeMove) { tvm.Spec.SourceNode = "" },
			assertErr: errorContains("source node is empty"),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tvm := getFakeVolumeMove()
			tc.mutate(tvm)

			tc.assertErr(t, tvm.Validate(), "Validate must reject exactly the invalid volume move specs")
		})
	}
}

// TestTridentVolumeMove_Persistent pins that Persistent tolerates a nil CR, rejects an invalid spec and copies every
// spec and status field into the external volume move.
func TestTridentVolumeMove_Persistent(t *testing.T) {
	t.Run("NilReceiver", func(t *testing.T) {
		var tvm *TridentVolumeMove
		persistent, err := tvm.Persistent()
		assert.NoError(t, err, "a nil CR must convert without error")
		assert.Nil(t, persistent, "a nil CR must convert to a nil volume move")
	})

	t.Run("InvalidSpec", func(t *testing.T) {
		tvm := getFakeVolumeMove()
		tvm.Spec.TargetPool = ""
		persistent, err := tvm.Persistent()
		assert.ErrorContains(t, err, "target pool is empty", "Persistent must return the validation error")
		assert.Nil(t, persistent, "an invalid CR must not convert")
	})

	t.Run("WithoutDeleteAfterSuccess", func(t *testing.T) {
		tvm := getFakeVolumeMove()
		persistent, err := tvm.Persistent()
		require.NoError(t, err, "a valid CR must convert")
		assert.Nil(t, persistent.DeleteAfterSuccess, "an unset DeleteAfterSuccess must stay nil")
		assert.Equal(t, "pvc-123", persistent.VolumeName, "the volume name must be the CR name")
	})

	t.Run("AllFields", func(t *testing.T) {
		initial := &models.VolumeAccessInfo{MountOptions: "initial"}
		target := &models.VolumeAccessInfo{MountOptions: "target"}
		tvm := getFakeVolumeMove()
		tvm.Spec.DeleteAfterSuccess = &metav1.Duration{Duration: 10 * time.Minute}
		tvm.Status = TridentVolumeMoveStatus{
			State:             models.VolumeMoveStateSucceeded,
			InitialAccessInfo: initial,
			TargetAccessInfo:  target,
			BackendContext:    runtime.RawExtension{Raw: []byte(`{"key":"value"}`)},
		}

		persistent, err := tvm.Persistent()
		require.NoError(t, err, "a valid CR must convert")

		deleteAfter := 10 * time.Minute
		expected := &storage.VolumeMoveExternal{
			State:              models.VolumeMoveStateSucceeded,
			VolumeName:         "pvc-123",
			SourcePool:         "aggr1",
			SourceNode:         "node1",
			TargetPool:         "aggr2",
			TargetNode:         "node2",
			BackendContext:     []byte(`{"key":"value"}`),
			InitialAccessInfo:  initial,
			TargetAccessInfo:   target,
			DeleteAfterSuccess: &deleteAfter,
		}
		assert.Equal(t, expected, persistent, "every spec and status field must be copied")
	})
}

// TestTridentVolumeMove_Metadata pins the kind, object metadata and idempotent finalizer helpers of a volume move CR.
func TestTridentVolumeMove_Metadata(t *testing.T) {
	tvm := getFakeVolumeMove()

	assert.Equal(t, "TridentVolumeMove", tvm.GetKind(), "GetKind must return the CR kind")
	assert.Equal(t, tvm.ObjectMeta, tvm.GetObjectMeta(), "GetObjectMeta must return the CR metadata")
	assert.Equal(t, []string{}, tvm.GetFinalizers(), "nil finalizers must be returned as an empty slice")
	assert.False(t, tvm.HasTridentFinalizers(), "a CR without finalizers has no Trident finalizers")

	tvm.AddTridentFinalizers()
	assert.Equal(t, GetTridentFinalizers(), tvm.GetFinalizers(), "AddTridentFinalizers must add the finalizers")
	assert.True(t, tvm.HasTridentFinalizers(), "a CR with the Trident finalizers must report them")

	tvm.AddTridentFinalizers()
	assert.Equal(t, GetTridentFinalizers(), tvm.GetFinalizers(), "adding again must not duplicate the finalizer")

	tvm.RemoveTridentFinalizers()
	assert.False(t, tvm.HasTridentFinalizers(), "RemoveTridentFinalizers must drop the Trident finalizers")
	assert.Empty(t, tvm.GetFinalizers(), "no finalizers may remain after removing the Trident ones")
}

// TestTridentVolumeMove_StateHelpers pins the state predicates; a CR being deleted before the move started counts
// as in progress because InProgress is defined as neither new nor complete.
func TestTridentVolumeMove_StateHelpers(t *testing.T) {
	now := metav1.Now()

	tests := []struct {
		name       string
		tvm        *TridentVolumeMove
		isNew      bool
		isComplete bool
		inProgress bool
		succeeded  bool
		failed     bool
	}{
		{
			name:  "New",
			tvm:   &TridentVolumeMove{},
			isNew: true,
		},
		{
			name: "DeletingBeforeStart",
			tvm: &TridentVolumeMove{
				ObjectMeta: metav1.ObjectMeta{DeletionTimestamp: &now},
			},
			inProgress: true,
		},
		{
			name: "InProgress",
			tvm: &TridentVolumeMove{
				Status: TridentVolumeMoveStatus{State: models.VolumeMoveStateMoving},
			},
			inProgress: true,
		},
		{
			name: "ZeroCompletionTime",
			tvm: &TridentVolumeMove{
				Status: TridentVolumeMoveStatus{
					State:          models.VolumeMoveStateMoving,
					CompletionTime: &metav1.Time{},
				},
			},
			inProgress: true,
		},
		{
			name: "Succeeded",
			tvm: &TridentVolumeMove{
				Status: TridentVolumeMoveStatus{
					State:          models.VolumeMoveStateSucceeded,
					CompletionTime: &now,
				},
			},
			isComplete: true,
			succeeded:  true,
		},
		{
			name: "Failed",
			tvm: &TridentVolumeMove{
				Status: TridentVolumeMoveStatus{
					State:          models.VolumeMoveStateFailed,
					CompletionTime: &now,
				},
			},
			isComplete: true,
			failed:     true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.isNew, tc.tvm.IsNew(), "IsNew must match the move state")
			assert.Equal(t, tc.isComplete, tc.tvm.IsComplete(), "IsComplete must need a non-zero completion time")
			assert.Equal(t, tc.inProgress, tc.tvm.InProgress(), "InProgress must be neither new nor complete")
			assert.Equal(t, tc.succeeded, tc.tvm.Succeeded(), "Succeeded must match the Succeeded state")
			assert.Equal(t, tc.failed, tc.tvm.Failed(), "Failed must match the Failed state")
		})
	}
}

// TestTridentVolumeMoveSpec_GetDeleteAfterSuccess pins that a nil spec or unset field returns nil and a set field
// returns its duration.
func TestTridentVolumeMoveSpec_GetDeleteAfterSuccess(t *testing.T) {
	var nilSpec *TridentVolumeMoveSpec
	assert.Nil(t, nilSpec.GetDeleteAfterSuccess(), "a nil spec must return nil")

	assert.Nil(t, (&TridentVolumeMoveSpec{}).GetDeleteAfterSuccess(), "an unset field must return nil")

	spec := &TridentVolumeMoveSpec{DeleteAfterSuccess: &metav1.Duration{Duration: time.Minute}}
	result := spec.GetDeleteAfterSuccess()
	require.NotNil(t, result, "a set field must return a duration")
	assert.Equal(t, time.Minute, *result, "the returned duration must be the configured one")
}

// TestTridentVolumeMoveStatus_AttachmentStatus pins that the attachment lookup skips nil entries and matches the
// node name case-insensitively.
func TestTridentVolumeMoveStatus_AttachmentStatus(t *testing.T) {
	node1 := &TridentVolumeMoveAttachmentStatus{NodeName: "node1", Message: "msg1"}
	node2 := &TridentVolumeMoveAttachmentStatus{NodeName: "Node2", Message: "msg2"}
	status := &TridentVolumeMoveStatus{
		Attachments: []*TridentVolumeMoveAttachmentStatus{nil, node1, node2},
	}

	tests := []struct {
		name     string
		nodeName string
		expected *TridentVolumeMoveAttachmentStatus
	}{
		{name: "ExactMatch", nodeName: "node1", expected: node1},
		{name: "CaseInsensitiveMatch", nodeName: "node2", expected: node2},
		{name: "NotFound", nodeName: "node3", expected: nil},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Same(t, tc.expected, status.AttachmentStatus(tc.nodeName),
				"the lookup must return the attachment for the node, or nil")
		})
	}
}

// TestTridentVolumeMoveStatus_AttachmentMessages pins that attachment messages are joined in order and nil
// attachments are skipped.
func TestTridentVolumeMoveStatus_AttachmentMessages(t *testing.T) {
	tests := []struct {
		name        string
		attachments []*TridentVolumeMoveAttachmentStatus
		expected    string
	}{
		{
			name:     "NoAttachments",
			expected: "",
		},
		{
			name:        "OnlyNilAttachments",
			attachments: []*TridentVolumeMoveAttachmentStatus{nil, nil},
			expected:    "",
		},
		{
			name: "MultipleAttachments",
			attachments: []*TridentVolumeMoveAttachmentStatus{
				{NodeName: "node1", Message: "msg1"},
				nil,
				{NodeName: "node2", Message: "msg2"},
			},
			expected: "msg1, msg2",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			status := &TridentVolumeMoveStatus{Attachments: tc.attachments}
			assert.Equal(t, tc.expected, status.AttachmentMessages(), "messages must be joined in order, skipping nils")
		})
	}
}
