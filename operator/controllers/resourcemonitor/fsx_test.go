// Copyright 2026 NetApp, Inc. All Rights Reserved.

package resourcemonitor

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/netapp/trident/config"
	"github.com/netapp/trident/utils/errors"
)

// isUnsupportedConfigError is an assertErr that requires an UnsupportedConfigError.
func isUnsupportedConfigError(t assert.TestingT, err error, msgAndArgs ...any) bool {
	return assert.True(t, errors.IsUnsupportedConfigError(err), msgAndArgs...)
}

// TestFsxStorageDriverHandler_BuildAdditionalStoragePoolsValue pins that the annotation lists one
// "<backend>:.*" pool per filesystem (primary first, then the JSON or comma-separated additional IDs, skipping
// empty ones) with the driver's protocol, and that a missing driver name is an unsupported config.
func TestFsxStorageDriverHandler_BuildAdditionalStoragePoolsValue(t *testing.T) {
	nasParams := map[string]string{
		FSxFilesystemIDParam: "fs-1", StorageDriverNameParam: config.OntapNASStorageDriverName,
	}
	tests := []struct {
		name       string
		params     map[string]string
		additional string
		want       string
		assertErr  assert.ErrorAssertionFunc
	}{
		{
			name:      "missing driver name",
			params:    map[string]string{FSxFilesystemIDParam: "fs-1"},
			assertErr: isUnsupportedConfigError,
		},
		{
			name: "primary only",
			params: map[string]string{
				FSxFilesystemIDParam: "fs-1", StorageDriverNameParam: config.OntapSANStorageDriverName,
			},
			want:      "trident-sc-fs-1-iscsi:.*",
			assertErr: assert.NoError,
		},
		{
			name:       "JSON list of additional filesystems skips empty entries",
			params:     nasParams,
			additional: `["fs-2", ""]`,
			want:       "trident-sc-fs-1-nfs:.*;trident-sc-fs-2-nfs:.*",
			assertErr:  assert.NoError,
		},
		{
			name:       "comma separated additional filesystems",
			params:     nasParams,
			additional: "fs-2, fs-3,",
			want:       "trident-sc-fs-1-nfs:.*;trident-sc-fs-2-nfs:.*;trident-sc-fs-3-nfs:.*",
			assertErr:  assert.NoError,
		},
		{
			name:      "no filesystems at all",
			params:    map[string]string{StorageDriverNameParam: "unknown-driver"},
			want:      "",
			assertErr: assert.NoError,
		},
	}

	h := NewFsxStorageDriverHandler()
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			sc := &storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: "sc"}, Parameters: tc.params}
			if tc.additional != "" {
				sc.Annotations = map[string]string{AdditionalFsxNFileSystemIDAnnotation: tc.additional}
			}

			got, err := h.BuildAdditionalStoragePoolsValue(sc)
			tc.assertErr(t, err, "only a missing driver name may fail the build")
			assert.Equal(t, tc.want, got, "the annotation must list one pool per filesystem in order")
		})
	}
}

// TestFsxStorageDriverHandler_BuildTridentConfiguratorSpec pins that the spec carries the driver name and
// credentials, one awsarn SVM per filesystem with the driver's protocol and the SVM name, the non-empty backend
// parameters only, and that an unsupported driver is rejected.
func TestFsxStorageDriverHandler_BuildTridentConfiguratorSpec(t *testing.T) {
	const credentials = "arn:aws:secretsmanager:us-west-2:123:secret:test"
	tests := []struct {
		name         string
		driver       string
		additional   string
		svmName      string
		wantProtocol string
		wantFsxnIDs  []string
		assertErr    assert.ErrorAssertionFunc
	}{
		{
			name:         "SAN driver with comma separated additional filesystems",
			driver:       config.OntapSANEconomyStorageDriverName,
			additional:   "fs-2, fs-3",
			svmName:      "svm1",
			wantProtocol: "iscsi",
			wantFsxnIDs:  []string{"fs-1", "fs-2", "fs-3"},
			assertErr:    assert.NoError,
		},
		{
			name:         "NAS flexgroup driver with JSON additional filesystems",
			driver:       config.OntapNASFlexGroupStorageDriverName,
			additional:   `["fs-2", ""]`,
			wantProtocol: "nfs",
			wantFsxnIDs:  []string{"fs-1", "fs-2"},
			assertErr:    assert.NoError,
		},
		{
			name:      "unsupported driver",
			driver:    config.SolidfireSANStorageDriverName,
			assertErr: errContainsFragment("unsupported storage driver"),
		},
	}

	h := NewFsxStorageDriverHandler()
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			sc := &storagev1.StorageClass{
				ObjectMeta: metav1.ObjectMeta{Name: "sc"},
				Parameters: map[string]string{
					FSxFilesystemIDParam:   "fs-1",
					StorageDriverNameParam: tc.driver,
					CredentialsNameParam:   credentials,
					"lunsPerFlexvol":       "50",
					"debug":                "",
				},
			}
			if tc.svmName != "" {
				sc.Parameters["svmName"] = tc.svmName
			}
			if tc.additional != "" {
				sc.Annotations = map[string]string{AdditionalFsxNFileSystemIDAnnotation: tc.additional}
			}

			spec, err := h.BuildTridentConfiguratorSpec(sc)
			if !tc.assertErr(t, err, "only an unsupported driver may fail the build") || err != nil {
				assert.Nil(t, spec, "a failed build must not return a spec")
				return
			}
			require.NotNil(t, spec, "a successful build must return a spec")

			var raw map[string]any
			require.NoError(t, json.Unmarshal(spec.Raw, &raw), "the spec must be a JSON object")
			assert.NotContains(t, raw, "debug", "empty parameters must not be passed through")
			assert.Equal(t, tc.driver, raw["storageDriverName"], "the spec must carry the driver name")
			assert.Equal(t, credentials, raw["credentialsName"], "the spec must carry the credentials ARN")
			assert.Equal(t, "50", raw["lunsPerFlexvol"], "non-empty backend parameters must be passed through")

			var decoded struct {
				SVMs []struct {
					FsxnID    string   `json:"fsxnID"`
					SvmName   string   `json:"svmName"`
					AuthType  string   `json:"authType"`
					Protocols []string `json:"protocols"`
				} `json:"svms"`
			}
			require.NoError(t, json.Unmarshal(spec.Raw, &decoded), "the spec SVMs must decode")
			fsxnIDs := make([]string, 0, len(decoded.SVMs))
			for _, svm := range decoded.SVMs {
				fsxnIDs = append(fsxnIDs, svm.FsxnID)
				assert.Equal(t, []string{tc.wantProtocol}, svm.Protocols, "every SVM must use the driver's protocol")
				assert.Equal(t, "awsarn", svm.AuthType, "every SVM must authenticate through the AWS ARN")
				assert.Equal(t, tc.svmName, svm.SvmName, "every SVM must carry the StorageClass SVM name")
			}
			assert.Equal(t, tc.wantFsxnIDs, fsxnIDs, "there must be one SVM per non-empty filesystem, primary first")
		})
	}
}

// errContainsFragment returns an assertErr that requires an error carrying the product's own message fragment.
func errContainsFragment(fragment string) assert.ErrorAssertionFunc {
	return func(t assert.TestingT, err error, msgAndArgs ...any) bool {
		return assert.ErrorContains(t, err, fragment, msgAndArgs...)
	}
}
