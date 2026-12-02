// Copyright 2026 NetApp, Inc. All Rights Reserved.

// This file is NETAPP LOCAL. It is not vendored from upstream and is absent from
// cosi/upstream.manifest, so resync.sh ignores it.
//
// It holds the BucketClaim reconciler tests. The shared helpers live in
// bucketaccess_netapp_test.go.

package reconciler

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	cosiapi "sigs.k8s.io/container-object-storage-interface/client/apis/objectstorage/v1alpha2"

	cosierr "github.com/netapp/trident/cosi/third_party/errors"
	cositest "github.com/netapp/trident/cosi/third_party/test"
)

// claimFixture is a dynamically provisioned BucketClaim with its BucketClass. A
// nil field is left out of the client.
type claimFixture struct {
	claim  *cosiapi.BucketClaim
	class  *cosiapi.BucketClass
	bucket *cosiapi.Bucket
}

func newClaimFixture() *claimFixture {
	return &claimFixture{
		claim: cositest.OpinionatedS3BucketClaim("user-ns", "claim-a"),
		class: cositest.OpinionatedS3BucketClass(),
	}
}

// withBucket adds the claim's Bucket, bound to the claim, in the given state.
func (f *claimFixture) withBucket(id string, ready bool, protocols ...cosiapi.ObjectProtocol) {
	f.bucket = &cosiapi.Bucket{
		ObjectMeta: meta.ObjectMeta{Name: cositest.BucketNsName(f.claim).Name},
		Spec: cosiapi.BucketSpec{
			DeletionPolicy: cosiapi.BucketDeletionPolicyDelete,
			BucketClaimRef: cosiapi.BucketClaimReference{
				Name: f.claim.Name, Namespace: f.claim.Namespace, UID: f.claim.UID,
			},
		},
		Status: cosiapi.BucketStatus{BucketID: id, ReadyToUse: ptr.To(ready), Protocols: protocols},
	}
}

// makeStatic turns the claim into a static claim for an admin-created Bucket.
func (f *claimFixture) makeStatic() {
	f.claim.Spec.BucketClassName = ""
	f.claim.Spec.ExistingBucketName = "admin-bucket"
	if f.bucket != nil {
		f.bucket.Name = "admin-bucket"
	}
}

func (f *claimFixture) markDeleting() {
	f.claim.DeletionTimestamp = &meta.Time{Time: meta.Now().Time}
	f.claim.Finalizers = []string{cosiapi.ProtectionFinalizer}
}

func (f *claimFixture) objects() []client.Object {
	objs := []client.Object{}
	if f.claim != nil {
		objs = append(objs, f.claim)
	}
	if f.class != nil {
		objs = append(objs, f.class)
	}
	if f.bucket != nil {
		objs = append(objs, f.bucket)
	}
	return objs
}

// TestBucketClaimReconcile pins that the controller binds a BucketClaim to a dynamic or static Bucket,
// reports readiness from the Bucket, records every blocking error with the right retryability, and on
// deletion honours the Bucket's deletion policy before dropping its finalizer.
func TestBucketClaimReconcile(t *testing.T) {
	claimKey := types.NamespacedName{Namespace: "user-ns", Name: "claim-a"}
	dynamicBucketKey := types.NamespacedName{Name: "bc-user-ns-claim-a"}
	staticBucketKey := types.NamespacedName{Name: "admin-bucket"}

	getClaim := func(t *testing.T, deps *cositest.Dependencies) *cosiapi.BucketClaim {
		t.Helper()
		claim := &cosiapi.BucketClaim{}
		require.NoError(t, deps.Client.Get(deps.ContextWithLogger, claimKey, claim),
			"the BucketClaim must still exist after reconcile")
		return claim
	}
	getBucket := func(t *testing.T, deps *cositest.Dependencies, key types.NamespacedName) *cosiapi.Bucket {
		t.Helper()
		bucket := &cosiapi.Bucket{}
		require.NoError(t, deps.Client.Get(deps.ContextWithLogger, key, bucket),
			"the Bucket must exist after reconcile")
		return bucket
	}
	failBucketDelete := func(context.Context, client.WithWatch, client.Object, ...client.DeleteOption) error {
		return errInjected
	}
	assertNoStatusError := func(t *testing.T, deps *cositest.Dependencies) {
		t.Helper()
		assert.Nil(t, getClaim(t, deps).Status.Error, "no status error must be stored when none could be written")
	}

	tests := []struct {
		name          string
		modify        func(f *claimFixture)
		funcs         *interceptor.Funcs
		assertErr     assert.ErrorAssertionFunc
		wantTerminal  bool
		wantStatusErr string
		check         func(t *testing.T, deps *cositest.Dependencies)
	}{
		{
			name:      "nonexistent claim is not an error",
			assertErr: assert.NoError,
			modify:    func(f *claimFixture) { f.claim = nil },
		},
		{
			name:      "claim get fails",
			funcs:     &interceptor.Funcs{Get: failGetOf[*cosiapi.BucketClaim](errInjected)},
			assertErr: errIs(errInjected),
			check:     assertNoStatusError,
		},
		{
			name:          "degraded bound bucket name",
			modify:        func(f *claimFixture) { f.claim.Status.BoundBucketName = "something-else" },
			assertErr:     errNonRetryable("unrecoverable degradation"),
			wantTerminal:  true,
			wantStatusErr: "unrecoverable degradation",
			check: func(t *testing.T, deps *cositest.Dependencies) {
				assert.Empty(t, getClaim(t, deps).Finalizers, "a degraded claim must stay deletable")
			},
		},
		{
			// A failed status write would make the error retryable, so a terminal result proves the
			// unchanged error was not written again.
			name: "repeated error with the same message does not rewrite the status",
			modify: func(f *claimFixture) {
				f.claim.Status.BoundBucketName = dynamicBucketKey.Name
				f.claim.Status.ReadyToUse = ptr.To(false)
				f.claim.Status.Error = cosiapi.NewTimestampedError(meta.Now().Time,
					"provisioned Bucket supports no protocols")
				f.withBucket("backend-id", true)
			},
			funcs:         &interceptor.Funcs{SubResourceUpdate: failStatusUpdate},
			assertErr:     errNonRetryable("supports no protocols"),
			wantTerminal:  true,
			wantStatusErr: "provisioned Bucket supports no protocols",
		},
		{
			name:          "dynamic claim creates and binds an intermediate bucket",
			assertErr:     errContains("waiting for Bucket to be provisioned"),
			wantStatusErr: "waiting for Bucket to be provisioned",
			check: func(t *testing.T, deps *cositest.Dependencies) {
				claim := getClaim(t, deps)
				assert.Contains(t, claim.Finalizers, cosiapi.ProtectionFinalizer,
					"a provisioning claim must be protected by the finalizer")
				assert.Equal(t, dynamicBucketKey.Name, claim.Status.BoundBucketName,
					"the claim must be bound to its intermediate bucket")
				bucket := getBucket(t, deps, dynamicBucketKey)
				assert.Equal(t, claim.UID, bucket.Spec.BucketClaimRef.UID, "the bucket must reference the claim UID")
				assert.Equal(t, "s3.cosi.test", bucket.Spec.DriverName, "the bucket must use the class driver")
			},
		},
		{
			name:      "provisioned bucket makes the claim ready",
			assertErr: assert.NoError,
			modify: func(f *claimFixture) {
				f.claim.Status.BoundBucketName = dynamicBucketKey.Name
				f.claim.Status.Error = cosiapi.NewTimestampedError(meta.Now().Time, "old error")
				f.withBucket("backend-id", true, cosiapi.ObjectProtocolS3)
			},
			check: func(t *testing.T, deps *cositest.Dependencies) {
				claim := getClaim(t, deps)
				assert.True(t, ptr.Deref(claim.Status.ReadyToUse, false),
					"a provisioned bucket must make the claim ready")
				assert.Equal(t, []cosiapi.ObjectProtocol{cosiapi.ObjectProtocolS3}, claim.Status.Protocols,
					"the claim must report the bucket protocols")
				assert.Nil(t, claim.Status.Error, "readiness must clear the old status error")
			},
		},
		{
			name:          "ready bucket without protocols",
			modify:        func(f *claimFixture) { f.withBucket("backend-id", true) },
			assertErr:     errNonRetryable("supports no protocols"),
			wantTerminal:  true,
			wantStatusErr: "supports no protocols",
		},
		{
			name:          "adding the finalizer fails",
			funcs:         &interceptor.Funcs{Update: failUpdateOf[*cosiapi.BucketClaim](errInjected)},
			assertErr:     errContains("failed to add protection finalizer"),
			wantStatusErr: "failed to add protection finalizer",
		},
		{
			name:          "bucket get fails",
			funcs:         &interceptor.Funcs{Get: failGetOf[*cosiapi.Bucket](errInjected)},
			assertErr:     errIs(errInjected),
			wantStatusErr: errInjected.Error(),
		},
		{
			name:          "bound bucket no longer exists",
			modify:        func(f *claimFixture) { f.claim.Status.BoundBucketName = dynamicBucketKey.Name },
			assertErr:     errNonRetryable("no longer exists"),
			wantTerminal:  true,
			wantStatusErr: "no longer exists",
		},
		{
			name:          "bucket class does not exist",
			modify:        func(f *claimFixture) { f.class = nil },
			assertErr:     errNotFound,
			wantStatusErr: "opinionated-s3",
		},
		{
			name: "dynamic bucket that is not bound is malformed",
			modify: func(f *claimFixture) {
				f.withBucket("", false)
				f.bucket.Spec.BucketClaimRef.UID = ""
			},
			assertErr:     errNonRetryable("dynamic Bucket is malformed"),
			wantTerminal:  true,
			wantStatusErr: "dynamic Bucket is malformed",
		},
		{
			name: "bucket bound to a different claim",
			modify: func(f *claimFixture) {
				f.withBucket("", false)
				f.bucket.Spec.BucketClaimRef.UID = "someone-else"
			},
			assertErr:     errNonRetryable("bound Bucket does not match BucketClaim"),
			wantTerminal:  true,
			wantStatusErr: "bound Bucket does not match BucketClaim",
		},
		{
			name: "unbound bucket for a different claim",
			modify: func(f *claimFixture) {
				f.withBucket("", false)
				f.bucket.Spec.BucketClaimRef = cosiapi.BucketClaimReference{Name: "other", Namespace: "other-ns"}
			},
			assertErr:     errNonRetryable("unbound Bucket does not match BucketClaim"),
			wantTerminal:  true,
			wantStatusErr: "unbound Bucket does not match BucketClaim",
		},
		{
			name:      "static claim waits for its bucket",
			assertErr: assert.NoError,
			modify:    func(f *claimFixture) { f.makeStatic() },
			check: func(t *testing.T, deps *cositest.Dependencies) {
				claim := getClaim(t, deps)
				assert.Contains(t, claim.Finalizers, cosiapi.ProtectionFinalizer,
					"a waiting static claim must be protected by the finalizer")
				assert.Empty(t, claim.Status.BoundBucketName,
					"a static claim must not bind a bucket that does not exist")
			},
		},
		{
			name: "static claim binds an unbound bucket",
			modify: func(f *claimFixture) {
				f.withBucket("", false)
				f.bucket.Spec.BucketClaimRef.UID = ""
				f.makeStatic()
			},
			assertErr:     errContains("waiting for Bucket to be provisioned"),
			wantStatusErr: "waiting for Bucket to be provisioned",
			check: func(t *testing.T, deps *cositest.Dependencies) {
				assert.Equal(t, "admin-bucket", getClaim(t, deps).Status.BoundBucketName,
					"the static claim must bind the existing bucket")
				bucket := getBucket(t, deps, staticBucketKey)
				assert.Equal(t, types.UID("user-ns-claim-a"), bucket.Spec.BucketClaimRef.UID,
					"the static bucket must reference the claim UID")
			},
		},
		{
			name: "static bucket binding fails",
			modify: func(f *claimFixture) {
				f.withBucket("", false)
				f.bucket.Spec.BucketClaimRef.UID = ""
				f.makeStatic()
			},
			funcs: &interceptor.Funcs{Update: func(ctx context.Context, c client.WithWatch, obj client.Object,
				opts ...client.UpdateOption,
			) error {
				if _, ok := obj.(*cosiapi.Bucket); ok {
					return errInjected
				}
				return c.Update(ctx, obj, opts...)
			}},
			assertErr:     errContains("failed to set bucketClaimRef.UID on Bucket"),
			wantStatusErr: "failed to set bucketClaimRef.UID on Bucket",
		},
		{
			name:      "binding status update fails",
			funcs:     &interceptor.Funcs{SubResourceUpdate: failStatusUpdate},
			assertErr: errContains("failed to bind BucketClaim to Bucket"),
			check:     assertNoStatusError,
		},
		{
			name: "final status update fails",
			modify: func(f *claimFixture) {
				f.claim.Status.BoundBucketName = dynamicBucketKey.Name
				f.withBucket("backend-id", false, cosiapi.ObjectProtocolS3)
			},
			funcs:     &interceptor.Funcs{SubResourceUpdate: failStatusUpdate},
			assertErr: errIs(errInjected),
			check:     assertNoStatusError,
		},
		{
			name:      "deleted claim with no bucket drops its finalizer",
			assertErr: assert.NoError,
			modify:    func(f *claimFixture) { f.markDeleting() },
			check: func(t *testing.T, deps *cositest.Dependencies) {
				deps.AssertResourceDoesNotExist(t, claimKey, &cosiapi.BucketClaim{})
			},
		},
		{
			name:      "deletion status update fails",
			modify:    func(f *claimFixture) { f.markDeleting() },
			funcs:     &interceptor.Funcs{SubResourceUpdate: failStatusUpdate},
			assertErr: errContains("failed to update BucketClaim status before deletion"),
			check:     assertNoStatusError,
		},
		{
			name:          "deletion bucket get fails",
			modify:        func(f *claimFixture) { f.markDeleting() },
			funcs:         &interceptor.Funcs{Get: failGetOf[*cosiapi.Bucket](errInjected)},
			assertErr:     errIs(errInjected),
			wantStatusErr: errInjected.Error(),
		},
		{
			name:      "deletion of a static claim whose bucket belongs to another claim",
			assertErr: assert.NoError,
			modify: func(f *claimFixture) {
				f.withBucket("backend-id", true)
				f.bucket.Spec.BucketClaimRef.UID = "someone-else"
				f.makeStatic()
				f.markDeleting()
			},
			check: func(t *testing.T, deps *cositest.Dependencies) {
				deps.AssertResourceDoesNotExist(t, claimKey, &cosiapi.BucketClaim{})
				assert.NotContains(t, getBucket(t, deps, staticBucketKey).Annotations,
					cosiapi.BucketClaimBeingDeletedAnnotation, "a bucket owned by another claim must not be annotated")
			},
		},
		{
			name: "deletion of a dynamic claim whose bucket belongs to another claim",
			modify: func(f *claimFixture) {
				f.withBucket("backend-id", true)
				f.bucket.Spec.BucketClaimRef.UID = "someone-else"
				f.markDeleting()
			},
			assertErr:     errNonRetryable("administrator must resolve"),
			wantTerminal:  true,
			wantStatusErr: "administrator must resolve",
		},
		{
			name:      "deletion of a static claim whose bucket was never bound",
			assertErr: assert.NoError,
			modify: func(f *claimFixture) {
				f.withBucket("backend-id", true)
				f.bucket.Spec.BucketClaimRef.UID = ""
				f.makeStatic()
				f.markDeleting()
			},
			check: func(t *testing.T, deps *cositest.Dependencies) {
				deps.AssertResourceDoesNotExist(t, claimKey, &cosiapi.BucketClaim{})
			},
		},
		{
			name:      "deletion with retain policy keeps the bucket",
			assertErr: assert.NoError,
			modify: func(f *claimFixture) {
				f.withBucket("backend-id", true)
				f.bucket.Spec.DeletionPolicy = cosiapi.BucketDeletionPolicyRetain
				f.markDeleting()
			},
			check: func(t *testing.T, deps *cositest.Dependencies) {
				deps.AssertResourceDoesNotExist(t, claimKey, &cosiapi.BucketClaim{})
				assert.Contains(t, getBucket(t, deps, dynamicBucketKey).Annotations,
					cosiapi.BucketClaimBeingDeletedAnnotation, "a retained bucket must be annotated as orphaned")
			},
		},
		{
			name: "deletion with delete policy deletes the bucket first",
			modify: func(f *claimFixture) {
				f.withBucket("backend-id", true)
				f.markDeleting()
			},
			assertErr:     errContains("waiting for Bucket to be deleted"),
			wantStatusErr: "waiting for Bucket to be deleted",
			check: func(t *testing.T, deps *cositest.Dependencies) {
				deps.AssertResourceDoesNotExist(t, dynamicBucketKey, &cosiapi.Bucket{})
				assert.Contains(t, getClaim(t, deps).Finalizers, cosiapi.ProtectionFinalizer,
					"the claim must keep its finalizer until the bucket is gone")
			},
		},
		{
			name: "deletion waits for a bucket already being deleted",
			modify: func(f *claimFixture) {
				f.withBucket("backend-id", true)
				f.bucket.DeletionTimestamp = &meta.Time{Time: meta.Now().Time}
				f.bucket.Finalizers = []string{cosiapi.ProtectionFinalizer}
				f.markDeleting()
			},
			assertErr:     errContains("still waiting for Bucket to be deleted"),
			wantStatusErr: "still waiting for Bucket to be deleted",
		},
		{
			name: "deletion with an unknown policy",
			modify: func(f *claimFixture) {
				f.withBucket("backend-id", true)
				f.bucket.Spec.DeletionPolicy = "Archive"
				f.markDeleting()
			},
			assertErr:     errNonRetryable(`unknown Bucket deletion policy "Archive"`),
			wantTerminal:  true,
			wantStatusErr: `unknown Bucket deletion policy "Archive"`,
		},
		{
			name: "deletion bucket annotation fails",
			modify: func(f *claimFixture) {
				f.withBucket("backend-id", true)
				f.markDeleting()
			},
			funcs:         &interceptor.Funcs{Update: failUpdateOf[*cosiapi.Bucket](errInjected)},
			assertErr:     errContains("failed to annotate Bucket"),
			wantStatusErr: "failed to annotate Bucket",
		},
		{
			name: "deletion retain annotation fails",
			modify: func(f *claimFixture) {
				f.withBucket("backend-id", true)
				f.bucket.Spec.DeletionPolicy = cosiapi.BucketDeletionPolicyRetain
				f.markDeleting()
			},
			funcs:         &interceptor.Funcs{Update: failUpdateOf[*cosiapi.Bucket](errInjected)},
			assertErr:     errContains("failed to annotate Bucket"),
			wantStatusErr: "failed to annotate Bucket",
		},
		{
			name: "deletion bucket delete fails",
			modify: func(f *claimFixture) {
				f.withBucket("backend-id", true)
				f.markDeleting()
			},
			funcs:         &interceptor.Funcs{Delete: failBucketDelete},
			assertErr:     errContains("failed to delete Bucket"),
			wantStatusErr: "failed to delete Bucket",
		},
		{
			name:          "deletion finalizer removal fails",
			modify:        func(f *claimFixture) { f.markDeleting() },
			funcs:         &interceptor.Funcs{Update: failUpdateOf[*cosiapi.BucketClaim](errInjected)},
			assertErr:     errContains("failed to remove finalizer"),
			wantStatusErr: "failed to remove finalizer",
		},
		{
			// Without a recorded status the error must stay retryable, even if its cause is terminal.
			name:         "status update after a non-retryable error fails",
			modify:       func(f *claimFixture) { f.claim.Status.BoundBucketName = "something-else" },
			funcs:        &interceptor.Funcs{SubResourceUpdate: failStatusUpdate},
			assertErr:    errNonRetryable("unrecoverable degradation"),
			wantTerminal: false,
			check:        assertNoStatusError,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newClaimFixture()
			if tc.modify != nil {
				tc.modify(f)
			}
			deps := cositest.MustBootstrap(t, f.objects()...)

			c := deps.Client
			if tc.funcs != nil {
				c = withFuncs(t, deps, *tc.funcs)
			}
			r := BucketClaimReconciler{Client: c, Scheme: deps.Client.Scheme()}

			result, err := r.Reconcile(deps.ContextWithLogger, ctrl.Request{NamespacedName: claimKey})
			assert.Equal(t, reconcile.Result{}, result, "reconcile must never ask for a timed requeue")
			tc.assertErr(t, err, "reconcile must return the expected error")
			assert.Equal(t, tc.wantTerminal, isTerminal(err), "terminal error mismatch: %v", err)
			if tc.wantStatusErr != "" {
				claim := getClaim(t, deps)
				require.NotNil(t, claim.Status.Error, "the reconcile error must be recorded in the status")
				require.NotNil(t, claim.Status.Error.Message, "the recorded status error must carry a message")
				assert.Contains(t, *claim.Status.Error.Message, tc.wantStatusErr,
					"the status error must carry the cause")
				assert.False(t, ptr.Deref(claim.Status.ReadyToUse, true), "a failed claim must not be ready")
			}
			if tc.check != nil {
				tc.check(t, deps)
			}
		})
	}
}

// TestEnsureStaticBucketBound pins that a bucket already bound to the claim is accepted without an
// update, and one bound to another claim is a non-retryable error.
func TestEnsureStaticBucketBound(t *testing.T) {
	deps := cositest.MustBootstrap(t)

	t.Run("already bound to this claim", func(t *testing.T) {
		bucket := &cosiapi.Bucket{Spec: cosiapi.BucketSpec{BucketClaimRef: cosiapi.BucketClaimReference{UID: "uid"}}}
		assert.NoError(t, ensureStaticBucketBound(deps.ContextWithLogger, deps.Logger, deps.Client, bucket, "uid"),
			"a bucket already bound to the claim must be accepted without an update")
	})

	t.Run("bound to another claim", func(t *testing.T) {
		bucket := &cosiapi.Bucket{Spec: cosiapi.BucketSpec{BucketClaimRef: cosiapi.BucketClaimReference{UID: "other"}}}
		err := ensureStaticBucketBound(deps.ContextWithLogger, deps.Logger, deps.Client, bucket, "uid")
		assert.ErrorIs(t, err, cosierr.NonRetryableError(nil), "a bucket bound to another claim must not be retried")
	})
}
