// Copyright 2026 NetApp, Inc. All Rights Reserved.

// This file is NETAPP LOCAL. It is not vendored from upstream and is absent from
// cosi/upstream.manifest, so resync.sh ignores it.
//
// It holds the BucketAccess reconciler tests and the shared interceptor and error-assertion
// helpers used by the NetApp-local tests in this package.

package reconciler

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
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

var errInjected = errors.New("injected API error")

// withFuncs wraps the bootstrapped fake client so individual API calls can fail.
func withFuncs(t *testing.T, deps *cositest.Dependencies, funcs interceptor.Funcs) client.Client {
	t.Helper()
	base, ok := deps.Client.(client.WithWatch)
	require.True(t, ok, "bootstrapped client must support watches")
	return interceptor.NewClient(base, funcs)
}

// failGetOf fails Get for objects of type T and passes everything else through.
func failGetOf[T client.Object](err error) func(
	context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption,
) error {
	return func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object,
		opts ...client.GetOption,
	) error {
		if _, ok := obj.(T); ok {
			return err
		}
		return c.Get(ctx, key, obj, opts...)
	}
}

// failUpdateOf fails Update for objects of type T and passes everything else through.
func failUpdateOf[T client.Object](err error) func(
	context.Context, client.WithWatch, client.Object, ...client.UpdateOption,
) error {
	return func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
		if _, ok := obj.(T); ok {
			return err
		}
		return c.Update(ctx, obj, opts...)
	}
}

// failStatusUpdate fails every status subresource update.
func failStatusUpdate(
	_ context.Context, _ client.Client, _ string, _ client.Object, _ ...client.SubResourceUpdateOption,
) error {
	return errInjected
}

// isTerminal reports whether err tells controller-runtime not to requeue.
func isTerminal(err error) bool {
	return errors.Is(err, reconcile.TerminalError(nil))
}

// errContains asserts an error that carries a stable fragment of the product's message.
func errContains(fragment string) assert.ErrorAssertionFunc {
	return func(t assert.TestingT, err error, msgAndArgs ...interface{}) bool {
		return assert.ErrorContains(t, err, fragment, msgAndArgs...)
	}
}

// errIs asserts an error that wraps target.
func errIs(target error) assert.ErrorAssertionFunc {
	return func(t assert.TestingT, err error, msgAndArgs ...interface{}) bool {
		return assert.ErrorIs(t, err, target, msgAndArgs...)
	}
}

// errNonRetryable asserts an error that wraps a COSI NonRetryableError and carries fragment.
func errNonRetryable(fragment string) assert.ErrorAssertionFunc {
	return func(t assert.TestingT, err error, msgAndArgs ...interface{}) bool {
		return assert.ErrorIs(t, err, cosierr.NonRetryableError(nil), msgAndArgs...) &&
			assert.ErrorContains(t, err, fragment, msgAndArgs...)
	}
}

// errNotFound asserts a Kubernetes NotFound error.
func errNotFound(t assert.TestingT, err error, msgAndArgs ...interface{}) bool {
	return assert.True(t, kerrors.IsNotFound(err), msgAndArgs...)
}

const accessTestNs = "user-ns"

// accessFixture is a BucketAccess whose single BucketClaim is fully provisioned, so
// it initializes successfully unless a test breaks one of its prerequisites. A nil
// field is left out of the client.
type accessFixture struct {
	access *cosiapi.BucketAccess
	class  *cosiapi.BucketAccessClass
	claim  *cosiapi.BucketClaim
	bucket *cosiapi.Bucket
	extra  []client.Object
}

func newAccessFixture() *accessFixture {
	class := cositest.OpinionatedS3BucketAccessClass()
	class.Spec.Parameters = map[string]string{"tier": "gold"}
	claim := cositest.OpinionatedS3BucketClaim(accessTestNs, "claim-a")
	bucketName := "bc-" + string(claim.UID)
	claim.Status = cosiapi.BucketClaimStatus{
		BoundBucketName: bucketName,
		ReadyToUse:      ptr.To(true),
		Protocols:       []cosiapi.ObjectProtocol{cosiapi.ObjectProtocolS3},
	}

	return &accessFixture{
		access: &cosiapi.BucketAccess{
			ObjectMeta: cositest.ObjectMetaWithUID(accessTestNs, "access"),
			Spec: cosiapi.BucketAccessSpec{
				BucketAccessClassName: class.Name,
				Protocol:              cosiapi.ObjectProtocolS3,
				BucketClaims: []cosiapi.BucketClaimAccess{{
					BucketClaimName:  claim.Name,
					AccessMode:       cosiapi.BucketAccessModeReadWrite,
					AccessSecretName: "secret-a",
				}},
			},
		},
		class: class,
		claim: claim,
		bucket: &cosiapi.Bucket{
			ObjectMeta: meta.ObjectMeta{Name: bucketName},
			Spec: cosiapi.BucketSpec{
				BucketClaimRef: cosiapi.BucketClaimReference{
					Name: claim.Name, Namespace: claim.Namespace, UID: claim.UID,
				},
			},
			Status: cosiapi.BucketStatus{BucketID: "backend-id-a", ReadyToUse: ptr.To(true)},
		},
	}
}

func (f *accessFixture) objects() []client.Object {
	objs := []client.Object{}
	if f.access != nil {
		objs = append(objs, f.access)
	}
	if f.class != nil {
		objs = append(objs, f.class)
	}
	if f.claim != nil {
		objs = append(objs, f.claim)
	}
	if f.bucket != nil {
		objs = append(objs, f.bucket)
	}
	return append(objs, f.extra...)
}

func (f *accessFixture) markDeleting() {
	f.access.DeletionTimestamp = &meta.Time{Time: meta.Now().Time}
	f.access.Finalizers = []string{cosiapi.ProtectionFinalizer}
	f.claim.Annotations = map[string]string{cosiapi.HasBucketAccessReferencesAnnotation: ""}
}

// TestBucketAccessReconcile pins that the controller hands a fully provisioned BucketAccess to the
// sidecar, records every blocking error in the status with the right retryability, and on deletion
// unmarks only unreferenced BucketClaims before dropping its finalizer.
func TestBucketAccessReconcile(t *testing.T) {
	accessKey := types.NamespacedName{Namespace: accessTestNs, Name: "access"}
	claimKey := types.NamespacedName{Namespace: accessTestNs, Name: "claim-a"}

	getAccess := func(t *testing.T, deps *cositest.Dependencies) *cosiapi.BucketAccess {
		t.Helper()
		access := &cosiapi.BucketAccess{}
		require.NoError(t, deps.Client.Get(deps.ContextWithLogger, accessKey, access),
			"the BucketAccess must still exist after reconcile")
		return access
	}
	getClaim := func(t *testing.T, deps *cositest.Dependencies) *cosiapi.BucketClaim {
		t.Helper()
		claim := &cosiapi.BucketClaim{}
		require.NoError(t, deps.Client.Get(deps.ContextWithLogger, claimKey, claim),
			"the BucketClaim must still exist after reconcile")
		return claim
	}
	assertStatusMessage := func(t *testing.T, access *cosiapi.BucketAccess, contains string) {
		t.Helper()
		require.NotNil(t, access.Status.Error, "a reconcile error must be recorded in the status")
		require.NotNil(t, access.Status.Error.Message, "the recorded status error must carry a message")
		assert.Contains(t, *access.Status.Error.Message, "COSI Controller error",
			"the status error must say it came from the controller")
		assert.Contains(t, *access.Status.Error.Message, contains, "the status error must carry the cause")
	}
	assertNoStatusError := func(t *testing.T, deps *cositest.Dependencies) {
		t.Helper()
		assert.Nil(t, getAccess(t, deps).Status.Error, "no status error must be stored when none could be written")
	}

	tests := []struct {
		name          string
		modify        func(f *accessFixture)
		funcs         *interceptor.Funcs
		assertErr     assert.ErrorAssertionFunc
		wantTerminal  bool
		wantStatusErr string
		check         func(t *testing.T, deps *cositest.Dependencies)
	}{
		{
			name:      "initializes status for sidecar handoff",
			assertErr: assert.NoError,
			check: func(t *testing.T, deps *cositest.Dependencies) {
				access := getAccess(t, deps)
				assert.Contains(t, access.Finalizers, cosiapi.ProtectionFinalizer,
					"an initialized access must be protected by the finalizer")
				assert.Equal(t, "s3.cosi.test", access.Status.DriverName,
					"the driver name must be copied from the class")
				assert.Equal(t, cosiapi.BucketAccessAuthenticationType(cosiapi.BucketAccessAuthenticationTypeKey),
					access.Status.AuthenticationType, "the authentication type must be copied from the class")
				assert.Equal(t, map[string]string{"tier": "gold"}, access.Status.Parameters,
					"the class parameters must be copied to the status")
				assert.Equal(t, []cosiapi.AccessedBucket{{
					BucketName:      "bc-user-ns-claim-a",
					BucketID:        "backend-id-a",
					BucketClaimName: "claim-a",
				}}, access.Status.AccessedBuckets, "every referenced claim must resolve to its bucket")
				assert.False(t, ptr.Deref(access.Status.ReadyToUse, true),
					"the controller must leave readiness to the sidecar")
				assert.Nil(t, access.Status.Error, "a successful handoff must clear the status error")

				assert.Contains(t, getClaim(t, deps).Annotations, cosiapi.HasBucketAccessReferencesAnnotation,
					"the referenced claim must be marked as accessed")
			},
		},
		{
			name: "claim already marked is left alone",
			modify: func(f *accessFixture) {
				f.claim.Annotations = map[string]string{cosiapi.HasBucketAccessReferencesAnnotation: ""}
				f.access.Finalizers = []string{cosiapi.ProtectionFinalizer}
			},
			funcs:     &interceptor.Funcs{Update: failUpdateOf[*cosiapi.BucketClaim](errInjected)},
			assertErr: assert.NoError,
			check: func(t *testing.T, deps *cositest.Dependencies) {
				assert.NotEmpty(t, getAccess(t, deps).Status.AccessedBuckets,
					"an already marked claim must not be updated again before handoff")
			},
		},
		{
			name: "access managed by sidecar is ignored",
			modify: func(f *accessFixture) {
				f.access.Status.DriverName = "s3.cosi.test"
			},
			assertErr: assert.NoError,
			check: func(t *testing.T, deps *cositest.Dependencies) {
				access := getAccess(t, deps)
				assert.Empty(t, access.Finalizers, "a sidecar-managed access must not get a controller finalizer")
				assert.Nil(t, access.Status.Error, "a sidecar-managed access must not get a controller error")
			},
		},
		{
			name:      "nonexistent access is not an error",
			modify:    func(f *accessFixture) { f.access = nil },
			assertErr: assert.NoError,
		},
		{
			name:      "access get fails",
			funcs:     &interceptor.Funcs{Get: failGetOf[*cosiapi.BucketAccess](errInjected)},
			assertErr: errIs(errInjected),
			check:     assertNoStatusError,
		},
		{
			name: "partially initialized status is degraded",
			modify: func(f *accessFixture) {
				f.access.Status.AccessedBuckets = []cosiapi.AccessedBucket{{BucketName: "b", BucketID: "id"}}
			},
			assertErr:     errNonRetryable("degraded BucketAccess"),
			wantTerminal:  true,
			wantStatusErr: "degraded BucketAccess",
		},
		{
			name: "initialized access forced to the controller is rejected",
			modify: func(f *accessFixture) {
				f.access.Annotations = map[string]string{cosiapi.ControllerManagementOverrideAnnotation: ""}
				f.access.Status.AccessedBuckets = []cosiapi.AccessedBucket{{BucketName: "b", BucketID: "id"}}
				f.access.Status.DriverName = "s3.cosi.test"
				f.access.Status.AuthenticationType = cosiapi.BucketAccessAuthenticationTypeKey
				f.access.Status.ReadyToUse = ptr.To(true)
			},
			assertErr:    errNonRetryable("should be managed by COSI Sidecar"),
			wantTerminal: true,
			check: func(t *testing.T, deps *cositest.Dependencies) {
				access := getAccess(t, deps)
				assertStatusMessage(t, access, "should be managed by COSI Sidecar")
				assert.True(t, ptr.Deref(access.Status.ReadyToUse, false),
					"an existing readiness value must not be overwritten by the error")
			},
		},
		{
			name:          "adding the finalizer fails",
			funcs:         &interceptor.Funcs{Update: failUpdateOf[*cosiapi.BucketAccess](errInjected)},
			assertErr:     errContains("failed to add protection finalizer"),
			wantStatusErr: "failed to add protection finalizer",
		},
		{
			name: "duplicate claim references",
			modify: func(f *accessFixture) {
				f.access.Spec.BucketClaims = append(f.access.Spec.BucketClaims, f.access.Spec.BucketClaims[0])
			},
			assertErr:     errNonRetryable("referenced multiple times"),
			wantTerminal:  true,
			wantStatusErr: "referenced multiple times",
		},
		{
			name:          "claim get fails",
			funcs:         &interceptor.Funcs{Get: failGetOf[*cosiapi.BucketClaim](errInjected)},
			assertErr:     errContains("could not get one or more BucketClaims"),
			wantStatusErr: "could not get one or more BucketClaims",
		},
		{
			name:          "marking the claim fails",
			funcs:         &interceptor.Funcs{Update: failUpdateOf[*cosiapi.BucketClaim](errInjected)},
			assertErr:     errContains("failed to mark one or more BucketClaims"),
			wantStatusErr: "failed to mark one or more BucketClaims",
		},
		{
			name:          "access class does not exist",
			modify:        func(f *accessFixture) { f.class = nil },
			assertErr:     errNotFound,
			wantStatusErr: "opinionated-s3",
		},
		{
			name:          "access class get fails",
			funcs:         &interceptor.Funcs{Get: failGetOf[*cosiapi.BucketAccessClass](errInjected)},
			assertErr:     errIs(errInjected),
			wantStatusErr: errInjected.Error(),
		},
		{
			name: "access violates class requirements",
			modify: func(f *accessFixture) {
				f.class.Spec.AuthenticationType = cosiapi.BucketAccessAuthenticationTypeServiceAccount
			},
			assertErr:     errNonRetryable("serviceAccountName must be specified"),
			wantTerminal:  true,
			wantStatusErr: "serviceAccountName must be specified",
		},
		{
			name:          "claim does not exist yet",
			modify:        func(f *accessFixture) { f.claim = nil },
			assertErr:     errContains(`waiting for BucketClaim "claim-a" to exist`),
			wantStatusErr: `waiting for BucketClaim "claim-a" to exist`,
		},
		{
			name:          "claim not bound yet",
			modify:        func(f *accessFixture) { f.claim.Status.BoundBucketName = "" },
			assertErr:     errContains(`waiting for BucketClaim "claim-a" to be bound to a Bucket`),
			wantStatusErr: `waiting for BucketClaim "claim-a" to be bound to a Bucket`,
		},
		{
			name:          "bound bucket has gone missing",
			modify:        func(f *accessFixture) { f.bucket = nil },
			assertErr:     errNonRetryable("has gone missing"),
			wantTerminal:  true,
			wantStatusErr: "has gone missing",
		},
		{
			name:          "bucket get fails",
			funcs:         &interceptor.Funcs{Get: failGetOf[*cosiapi.Bucket](errInjected)},
			assertErr:     errContains("could not get one or more Buckets"),
			wantStatusErr: "could not get one or more Buckets",
		},
		{
			name:          "bucket has no ID yet",
			modify:        func(f *accessFixture) { f.bucket.Status.BucketID = "" },
			assertErr:     errContains("to finish provisioning"),
			wantStatusErr: "to finish provisioning",
		},
		{
			name:          "claim not ready yet",
			modify:        func(f *accessFixture) { f.claim.Status.ReadyToUse = ptr.To(false) },
			assertErr:     errContains(`waiting for BucketClaim "claim-a" to finish provisioning Bucket`),
			wantStatusErr: `waiting for BucketClaim "claim-a" to finish provisioning Bucket`,
		},
		{
			name: "claim is being deleted",
			modify: func(f *accessFixture) {
				f.claim.DeletionTimestamp = &meta.Time{Time: meta.Now().Time}
				f.claim.Finalizers = []string{cosiapi.ProtectionFinalizer}
			},
			assertErr:     errNonRetryable("data integrity for deleting BucketClaim"),
			wantTerminal:  true,
			wantStatusErr: "data integrity for deleting BucketClaim",
		},
		{
			name: "claim does not support the protocol",
			modify: func(f *accessFixture) {
				f.claim.Status.Protocols = []cosiapi.ObjectProtocol{cosiapi.ObjectProtocolAzure}
			},
			assertErr:     errNonRetryable(`does not support protocol "S3"`),
			wantTerminal:  true,
			wantStatusErr: `does not support protocol "S3"`,
		},
		{
			name: "final status update fails",
			funcs: &interceptor.Funcs{
				SubResourceUpdate: failStatusUpdate,
			},
			assertErr: errIs(errInjected),
			check:     assertNoStatusError,
		},
		{
			// A non-retryable cause must stay retryable when its status cannot be recorded, so the
			// next reconcile writes the status.
			name: "status update after a non-retryable error fails",
			modify: func(f *accessFixture) {
				f.access.Spec.BucketClaims = append(f.access.Spec.BucketClaims, f.access.Spec.BucketClaims[0])
			},
			funcs: &interceptor.Funcs{
				SubResourceUpdate: failStatusUpdate,
			},
			assertErr:    errNonRetryable("referenced multiple times"),
			wantTerminal: false,
			check:        assertNoStatusError,
		},
		{
			name:      "deletion unmarks unreferenced claims and removes the finalizer",
			modify:    func(f *accessFixture) { f.markDeleting() },
			assertErr: assert.NoError,
			check: func(t *testing.T, deps *cositest.Dependencies) {
				deps.AssertResourceDoesNotExist(t, accessKey, &cosiapi.BucketAccess{})
				assert.NotContains(t, getClaim(t, deps).Annotations, cosiapi.HasBucketAccessReferencesAnnotation,
					"a claim no other access references must be unmarked")
			},
		},
		{
			name: "deletion keeps the mark when another access references the claim",
			modify: func(f *accessFixture) {
				f.markDeleting()
				other := f.access.DeepCopy()
				other.ObjectMeta = cositest.ObjectMetaWithUID(accessTestNs, "other-access")
				f.extra = append(f.extra, other)
			},
			assertErr: assert.NoError,
			check: func(t *testing.T, deps *cositest.Dependencies) {
				deps.AssertResourceDoesNotExist(t, accessKey, &cosiapi.BucketAccess{})
				assert.Contains(t, getClaim(t, deps).Annotations, cosiapi.HasBucketAccessReferencesAnnotation,
					"a claim another access still references must stay marked")
			},
		},
		{
			name: "deletion with a missing and an unmarked claim",
			modify: func(f *accessFixture) {
				f.markDeleting()
				f.claim.Annotations = nil
				f.access.Spec.BucketClaims = append(f.access.Spec.BucketClaims, cosiapi.BucketClaimAccess{
					BucketClaimName: "never-created", AccessMode: cosiapi.BucketAccessModeReadOnly,
					AccessSecretName: "secret-b",
				})
			},
			assertErr: assert.NoError,
			check: func(t *testing.T, deps *cositest.Dependencies) {
				deps.AssertResourceDoesNotExist(t, accessKey, &cosiapi.BucketAccess{})
			},
		},
		{
			name:          "deletion claim get fails",
			modify:        func(f *accessFixture) { f.markDeleting() },
			funcs:         &interceptor.Funcs{Get: failGetOf[*cosiapi.BucketClaim](errInjected)},
			assertErr:     errContains("could not get one or more BucketClaims"),
			wantStatusErr: "could not get one or more BucketClaims",
		},
		{
			name:   "deletion list fails",
			modify: func(f *accessFixture) { f.markDeleting() },
			funcs: &interceptor.Funcs{
				List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
					return errInjected
				},
			},
			assertErr:     errIs(errInjected),
			wantStatusErr: errInjected.Error(),
		},
		{
			name:          "deletion unmark fails",
			modify:        func(f *accessFixture) { f.markDeleting() },
			funcs:         &interceptor.Funcs{Update: failUpdateOf[*cosiapi.BucketClaim](errInjected)},
			assertErr:     errContains("failed to unmark one or more BucketClaims"),
			wantStatusErr: "failed to unmark one or more BucketClaims",
		},
		{
			name:          "deletion finalizer removal fails",
			modify:        func(f *accessFixture) { f.markDeleting() },
			funcs:         &interceptor.Funcs{Update: failUpdateOf[*cosiapi.BucketAccess](errInjected)},
			assertErr:     errContains("failed to remove finalizer"),
			wantStatusErr: "failed to remove finalizer",
			check: func(t *testing.T, deps *cositest.Dependencies) {
				assert.NotContains(t, getClaim(t, deps).Annotations, cosiapi.HasBucketAccessReferencesAnnotation,
					"the claim must already be unmarked before the finalizer update fails")
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newAccessFixture()
			if tc.modify != nil {
				tc.modify(f)
			}
			deps := cositest.MustBootstrap(t, f.objects()...)

			c := deps.Client
			if tc.funcs != nil {
				c = withFuncs(t, deps, *tc.funcs)
			}
			r := BucketAccessReconciler{Client: c, Scheme: deps.Client.Scheme()}

			result, err := r.Reconcile(deps.ContextWithLogger, ctrl.Request{NamespacedName: accessKey})
			assert.Equal(t, reconcile.Result{}, result, "reconcile must never ask for a timed requeue")
			tc.assertErr(t, err, "reconcile must return the expected error")
			assert.Equal(t, tc.wantTerminal, isTerminal(err), "terminal error mismatch: %v", err)
			if tc.wantStatusErr != "" {
				access := getAccess(t, deps)
				assertStatusMessage(t, access, tc.wantStatusErr)
				assert.False(t, ptr.Deref(access.Status.ReadyToUse, true), "a failed access must not be ready")
			}
			if tc.check != nil {
				tc.check(t, deps)
			}
		})
	}
}

// TestGetBucketsForClaims pins that missing and unbound claims map to a nil Bucket, bound claims to
// their Bucket, and that a bound claim whose Bucket is gone is a non-retryable error.
func TestGetBucketsForClaims(t *testing.T) {
	ctx := context.Background()
	f := newAccessFixture()

	t.Run("missing, unbound, and bound claims", func(t *testing.T) {
		unbound := f.claim.DeepCopy()
		unbound.Status.BoundBucketName = ""
		deps := cositest.MustBootstrap(t, f.bucket.DeepCopy())

		buckets, err := getBucketsForClaims(ctx, deps.Client, map[string]*cosiapi.BucketClaim{
			"missing": nil,
			"unbound": unbound,
			"bound":   f.claim.DeepCopy(),
		})
		require.NoError(t, err, "missing and unbound claims must not be an error")
		assert.Len(t, buckets, 3, "every claim must get an entry")
		assert.Nil(t, buckets["missing"], "a missing claim must map to no bucket")
		assert.Nil(t, buckets["unbound"], "an unbound claim must map to no bucket")
		require.NotNil(t, buckets["bound"], "a bound claim must map to its bucket")
		assert.Equal(t, "backend-id-a", buckets["bound"].Status.BucketID, "the bound claim must get its own bucket")
	})

	t.Run("missing bucket is non-retryable", func(t *testing.T) {
		deps := cositest.MustBootstrap(t)

		buckets, err := getBucketsForClaims(ctx, deps.Client, map[string]*cosiapi.BucketClaim{"bound": f.claim})
		assert.ErrorIs(t, err, cosierr.NonRetryableError(nil), "a bound claim's missing bucket must not be retried")
		assert.Nil(t, buckets, "no buckets must be returned on error")
	})
}

// TestWaitingOnBucketClaims pins that a claim with no map entry or a nil Bucket is reported as
// waiting, and a claim with its Bucket is not.
func TestWaitingOnBucketClaims(t *testing.T) {
	f := newAccessFixture()

	msgs := waitingOnBucketClaims(
		map[string]*cosiapi.BucketClaim{"no-entry": f.claim, "nil-bucket": f.claim, "ready": f.claim},
		map[string]*cosiapi.Bucket{"nil-bucket": nil, "ready": f.bucket},
	)
	assert.Len(t, msgs, 2, "only the claims without a bucket must be waited on")
	assert.Contains(t, msgs, `internal error: missing Bucket "bc-user-ns-claim-a" for BucketClaim "no-entry"`,
		"a claim without a map entry must be reported as an internal error")
	assert.Contains(t, msgs, `waiting for Bucket "bc-user-ns-claim-a" for BucketClaim "nil-bucket" to exist`,
		"a claim with a nil bucket must be reported as waiting")
}

// TestCompileAccessedBuckets pins that every referenced claim needs a Bucket with an ID, and that
// the result follows the spec order.
func TestCompileAccessedBuckets(t *testing.T) {
	refs := []cosiapi.BucketClaimAccess{{BucketClaimName: "a"}, {BucketClaimName: "b"}}
	withID := &cosiapi.Bucket{
		ObjectMeta: meta.ObjectMeta{Name: "bucket-a"},
		Status:     cosiapi.BucketStatus{BucketID: "id-a"},
	}

	tests := []struct {
		name      string
		buckets   map[string]*cosiapi.Bucket
		want      []cosiapi.AccessedBucket
		assertErr assert.ErrorAssertionFunc
	}{
		{
			name:      "bucket missing from map",
			buckets:   map[string]*cosiapi.Bucket{"a": withID},
			assertErr: errContains(`missing Bucket for BucketClaim "b"`),
		},
		{
			name:      "bucket without ID",
			buckets:   map[string]*cosiapi.Bucket{"a": withID, "b": {}},
			assertErr: errContains("missing IDs: [b]"),
		},
		{
			name: "ordered like the spec",
			buckets: map[string]*cosiapi.Bucket{
				"b": {ObjectMeta: meta.ObjectMeta{Name: "bucket-b"}, Status: cosiapi.BucketStatus{BucketID: "id-b"}},
				"a": withID,
			},
			want: []cosiapi.AccessedBucket{
				{BucketName: "bucket-a", BucketID: "id-a", BucketClaimName: "a"},
				{BucketName: "bucket-b", BucketID: "id-b", BucketClaimName: "b"},
			},
			assertErr: assert.NoError,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := compileAccessedBuckets(refs, tc.buckets)
			tc.assertErr(t, err, "compileAccessedBuckets must return the expected error")
			assert.Equal(t, tc.want, got, "the accessed buckets must follow the spec order, or be nil on error")
		})
	}
}

// TestUnmarkUnaccessedBucketClaims_IgnoresUnmarked pins that missing claims and claims without the
// access annotation are skipped without an API call.
func TestUnmarkUnaccessedBucketClaims_IgnoresUnmarked(t *testing.T) {
	deps := cositest.MustBootstrap(t)
	noAnnotations := &cosiapi.BucketClaim{ObjectMeta: meta.ObjectMeta{Name: "a"}}
	otherAnnotations := &cosiapi.BucketClaim{
		ObjectMeta: meta.ObjectMeta{Name: "b", Annotations: map[string]string{"x": "y"}},
	}

	unmarked, err := unmarkUnaccessedBucketClaims(deps.ContextWithLogger, deps.Client,
		map[string]*cosiapi.BucketClaim{"a": noAnnotations, "b": otherAnnotations, "c": nil}, nil, "")
	assert.NoError(t, err, "claims that were never marked must be skipped without an update")
	assert.Empty(t, unmarked, "no claim must be reported as unmarked")
}

// TestGetAllBucketClaims_NotFoundIsNil pins that a referenced claim that does not exist maps to nil
// instead of failing the lookup.
func TestGetAllBucketClaims_NotFoundIsNil(t *testing.T) {
	deps := cositest.MustBootstrap(t)
	claims, err := getAllBucketClaims(deps.ContextWithLogger, deps.Client, accessTestNs,
		[]cosiapi.BucketClaimAccess{{BucketClaimName: "absent"}})
	require.NoError(t, err, "a missing claim must not fail the lookup")
	assert.Contains(t, claims, "absent", "a missing claim must still get an entry")
	assert.Nil(t, claims["absent"], "a missing claim must map to nil")
}
