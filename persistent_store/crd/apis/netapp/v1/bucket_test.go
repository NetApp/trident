// Copyright 2026 NetApp, Inc. All Rights Reserved.

package v1

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/netapp/trident/object"
)

// TestTridentBucket_S3InfoRoundTrip pins that a bucket's S3 info is persisted and read back, and that a bucket
// without S3 info persists none.
func TestTridentBucket_S3InfoRoundTrip(t *testing.T) {
	tests := []struct {
		name     string
		info     object.BucketInfo
		wantInfo *TridentBucketInfo
	}{
		{name: "no S3 info"},
		{
			name: "S3 info",
			info: object.BucketInfo{S3: &object.S3BucketInfo{
				Endpoint: "https://s3.example.com", Region: "us-east-1", AddressingStyle: "path",
			}},
			wantInfo: &TridentBucketInfo{S3: &TridentS3BucketInfo{
				Endpoint: "https://s3.example.com", Region: "us-east-1", AddressingStyle: "path",
			}},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			bucket := &object.Bucket{Name: "bucket-a", InternalID: "internal-a", StoreUUID: "uuid-a", Info: tc.info}

			tb, err := NewTridentBucket(bucket)

			require.NoError(t, err, "a bucket CR must be built from any bucket")
			assert.Equal(t, tc.wantInfo, tb.Info, "the CR must persist the S3 info only when there is some")
			assert.Equal(t, "internal-a", tb.InternalID, "the CR must persist the storage ID")
			assert.Equal(t, bucket, tb.Persistent(), "the bucket must survive the round trip")
		})
	}
}

// TestTridentBucket_PersistentWithoutS3 pins that a CR whose info has no S3 section reads back with no info.
func TestTridentBucket_PersistentWithoutS3(t *testing.T) {
	tb := &TridentBucket{ObjectMeta: metav1.ObjectMeta{Name: "bucket-a"}, Info: &TridentBucketInfo{}}

	assert.Equal(t, object.BucketInfo{}, tb.Persistent().Info, "an info without S3 must read back empty")
}

// TestTridentBucket_ApplyNameMismatch pins that Apply refuses a bucket with another name and leaves the CR unchanged.
func TestTridentBucket_ApplyNameMismatch(t *testing.T) {
	tb := &TridentBucket{ObjectMeta: metav1.ObjectMeta{Name: "bucket-a"}, StoreUUID: "uuid-a"}

	err := tb.Apply(&object.Bucket{Name: "bucket-b", StoreUUID: "uuid-b"})

	assert.ErrorIs(t, err, ErrNamesDontMatch, "a bucket with another name must be refused")
	assert.Equal(t, "uuid-a", tb.StoreUUID, "a refused Apply must not change the CR")
}

// TestTridentBucketAccess_ApplyNameMismatch pins that Apply refuses an access with another name and leaves the CR
// unchanged.
func TestTridentBucketAccess_ApplyNameMismatch(t *testing.T) {
	tba := &TridentBucketAccess{ObjectMeta: metav1.ObjectMeta{Name: "access-a"}, StoreUUID: "uuid-a"}

	err := tba.Apply(&object.BucketAccess{Name: "access-b", StoreUUID: "uuid-b"})

	assert.ErrorIs(t, err, ErrNamesDontMatch, "an access with another name must be refused")
	assert.Equal(t, "uuid-a", tba.StoreUUID, "a refused Apply must not change the CR")
}
