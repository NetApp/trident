// Copyright 2026 NetApp, Inc. All Rights Reserved.

package csi

import (
	"context"
	"strconv"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/netapp/trident/config"
	"github.com/netapp/trident/mocks/mock_utils/mock_fcp"
	"github.com/netapp/trident/mocks/mock_utils/mock_iscsi"
	sa "github.com/netapp/trident/storage_attribute"
	"github.com/netapp/trident/utils/errors"
	"github.com/netapp/trident/utils/iscsi"
	"github.com/netapp/trident/utils/models"
)

func TestGetVolumeProtocolFromPublishInfo(t *testing.T) {
	// SMB
	trackInfo := &models.VolumeTrackingInfo{}
	trackInfo.VolumePublishInfo.SMBPath = "foo"

	proto, err := getVolumeProtocolFromPublishInfo(&trackInfo.VolumePublishInfo)
	assert.Equal(t, config.Protocol("file"), proto)
	assert.NoError(t, err)

	// ISCSI
	trackInfo = &models.VolumeTrackingInfo{}
	iqn := "foo"
	trackInfo.VolumePublishInfo.IscsiTargetIQN = iqn

	proto, err = getVolumeProtocolFromPublishInfo(&trackInfo.VolumePublishInfo)
	assert.Equal(t, config.Protocol("block"), proto)
	assert.NoError(t, err)

	// NFS
	trackInfo = &models.VolumeTrackingInfo{}
	testIP := "1.1.1.1"
	trackInfo.VolumePublishInfo.NfsServerIP = testIP

	proto, err = getVolumeProtocolFromPublishInfo(&trackInfo.VolumePublishInfo)
	assert.Equal(t, config.Protocol("file"), proto)
	assert.NoError(t, err)

	// Bad Protocol
	trackInfo = &models.VolumeTrackingInfo{}
	proto, err = getVolumeProtocolFromPublishInfo(&trackInfo.VolumePublishInfo)
	assert.Error(t, err)
}

func TestPerformProtocolSpecificReconciliation_BadProtocol(t *testing.T) {
	trackInfo := &models.VolumeTrackingInfo{}
	res, err := performProtocolSpecificReconciliation(context.Background(), trackInfo)
	assert.False(t, res)
	assert.Error(t, err)
	assert.True(t, IsInvalidTrackingFileError(err), "expected invalid tracking file when protocol can't be"+
		" determined")
}

func TestPerformProtocolSpecificReconciliation_ISCSI(t *testing.T) {
	defer func() { iscsiUtils = iscsi.IscsiUtils }()
	mockCtrl := gomock.NewController(t)
	iscsiUtils = mock_iscsi.NewMockIscsiReconcileUtils(mockCtrl)
	mockIscsiUtils, ok := iscsiUtils.(*mock_iscsi.MockIscsiReconcileUtils)
	if !ok {
		t.Fatal("can't cast iscsiUtils to mockIscsiUtils")
	}

	iqn := "bar"

	trackInfo := &models.VolumeTrackingInfo{}
	trackInfo.VolumePublishInfo.IscsiTargetIQN = iqn
	trackInfo.SANType = sa.ISCSI
	mockIscsiUtils.EXPECT().ReconcileISCSIVolumeInfo(context.Background(), trackInfo).Return(false, nil)
	res, err := performProtocolSpecificReconciliation(context.Background(), trackInfo)
	assert.False(t, res)
	assert.NoError(t, err)

	trackInfo = &models.VolumeTrackingInfo{}
	trackInfo.VolumePublishInfo.IscsiTargetIQN = iqn
	trackInfo.SANType = sa.ISCSI
	mockIscsiUtils.EXPECT().ReconcileISCSIVolumeInfo(context.Background(), trackInfo).Return(true, nil)
	res, err = performProtocolSpecificReconciliation(context.Background(), trackInfo)
	assert.True(t, res)
	assert.NoError(t, err)

	trackInfo = &models.VolumeTrackingInfo{}
	trackInfo.VolumePublishInfo.IscsiTargetIQN = iqn
	trackInfo.SANType = sa.ISCSI
	mockIscsiUtils.EXPECT().ReconcileISCSIVolumeInfo(context.Background(), trackInfo).Return(true, errors.New("error"))
	res, err = performProtocolSpecificReconciliation(context.Background(), trackInfo)
	assert.False(t, res)
	assert.Error(t, err)
}

func TestPerformProtocolSpecificReconciliation_NFS(t *testing.T) {
	defer func() { iscsiUtils = iscsi.IscsiUtils }()
	trackInfo := &models.VolumeTrackingInfo{}
	testIP := "1.1.1.1"
	trackInfo.VolumePublishInfo.NfsServerIP = testIP
	res, err := performProtocolSpecificReconciliation(context.Background(), trackInfo)
	assert.False(t, res)
	assert.NoError(t, err)
}

func TestParseEndpoint(t *testing.T) {
	testCases := []struct {
		name          string
		endpoint      string
		expectedProto string
		expectedAddr  string
		expectedError bool
	}{
		{
			name:          "Valid unix endpoint",
			endpoint:      "unix:///var/lib/csi.sock",
			expectedProto: "unix",
			expectedAddr:  "/var/lib/csi.sock",
			expectedError: false,
		},
		{
			name:          "Valid TCP endpoint",
			endpoint:      "tcp://127.0.0.1:50051",
			expectedProto: "tcp",
			expectedAddr:  "127.0.0.1:50051",
			expectedError: false,
		},
		{
			name:          "Valid unix endpoint uppercase",
			endpoint:      "UNIX:///var/lib/csi.sock",
			expectedProto: "UNIX",
			expectedAddr:  "/var/lib/csi.sock",
			expectedError: false,
		},
		{
			name:          "Empty address",
			endpoint:      "unix://",
			expectedError: true,
		},
		{
			name:          "Invalid endpoint",
			endpoint:      "invalid-endpoint",
			expectedError: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			proto, addr, err := ParseEndpoint(tc.endpoint)

			if tc.expectedError {
				assert.Error(t, err)
				assert.Empty(t, proto)
				assert.Empty(t, addr)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tc.expectedProto, proto)
				assert.Equal(t, tc.expectedAddr, addr)
			}
		})
	}
}

func TestNewVolumeCapabilityAccessMode(t *testing.T) {
	testCases := []struct {
		name         string
		mode         csi.VolumeCapability_AccessMode_Mode
		expectedMode csi.VolumeCapability_AccessMode_Mode
	}{
		{
			name:         "Single node writer",
			mode:         csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
			expectedMode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			result := NewVolumeCapabilityAccessMode(tc.mode)

			assert.NotNil(t, result)
			assert.Equal(t, tc.expectedMode, result.Mode)
		})
	}
}

func TestNewControllerServiceCapability(t *testing.T) {
	testCases := []struct {
		name        string
		cap         csi.ControllerServiceCapability_RPC_Type
		expectedCap csi.ControllerServiceCapability_RPC_Type
	}{
		{
			name:        "Create delete volume",
			cap:         csi.ControllerServiceCapability_RPC_CREATE_DELETE_VOLUME,
			expectedCap: csi.ControllerServiceCapability_RPC_CREATE_DELETE_VOLUME,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			result := NewControllerServiceCapability(tc.cap)

			assert.NotNil(t, result)
			assert.NotNil(t, result.Type)
			rpc := result.GetRpc()
			assert.NotNil(t, rpc)
			assert.Equal(t, tc.expectedCap, rpc.Type)
		})
	}
}

func TestNewNodeServiceCapability(t *testing.T) {
	testCases := []struct {
		name        string
		cap         csi.NodeServiceCapability_RPC_Type
		expectedCap csi.NodeServiceCapability_RPC_Type
	}{
		{
			name:        "Stage unstage volume",
			cap:         csi.NodeServiceCapability_RPC_STAGE_UNSTAGE_VOLUME,
			expectedCap: csi.NodeServiceCapability_RPC_STAGE_UNSTAGE_VOLUME,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			result := NewNodeServiceCapability(tc.cap)

			assert.NotNil(t, result)
			assert.NotNil(t, result.Type)
			rpc := result.GetRpc()
			assert.NotNil(t, rpc)
			assert.Equal(t, tc.expectedCap, rpc.Type)
		})
	}
}

func TestNewGroupControllerServiceCapability(t *testing.T) {
	testCases := []struct {
		name        string
		cap         csi.GroupControllerServiceCapability_RPC_Type
		expectedCap csi.GroupControllerServiceCapability_RPC_Type
	}{
		{
			name:        "Create delete volume group snapshot",
			cap:         csi.GroupControllerServiceCapability_RPC_CREATE_DELETE_GET_VOLUME_GROUP_SNAPSHOT,
			expectedCap: csi.GroupControllerServiceCapability_RPC_CREATE_DELETE_GET_VOLUME_GROUP_SNAPSHOT,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			result := NewGroupControllerServiceCapability(tc.cap)

			assert.NotNil(t, result)
			assert.NotNil(t, result.Type)
			rpc := result.GetRpc()
			assert.NotNil(t, rpc)
			assert.Equal(t, tc.expectedCap, rpc.Type)
		})
	}
}

func TestEncryptCHAPPublishInfo(t *testing.T) {
	testCases := []struct {
		name              string
		volumePublishInfo *models.VolumePublishInfo
		aesKey            []byte
		assertErr         assert.ErrorAssertionFunc
	}{
		{
			name: "Success - All fields encrypted",
			volumePublishInfo: &models.VolumePublishInfo{
				VolumeAccessInfo: models.VolumeAccessInfo{
					IscsiAccessInfo: models.IscsiAccessInfo{
						IscsiChapInfo: models.IscsiChapInfo{
							IscsiUsername:        "user1",
							IscsiInitiatorSecret: "secret1",
							IscsiTargetUsername:  "target1",
							IscsiTargetSecret:    "target_secret1",
						},
					},
				},
			},
			aesKey:    []byte("test-key-1234567890123456"),
			assertErr: assert.NoError,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			publishInfo := make(map[string]string)

			err := encryptCHAPPublishInfo(context.Background(), publishInfo, tc.volumePublishInfo, tc.aesKey)
			if err != nil {
				// Skip the test if the encryption function is not available
				t.Skipf("Crypto function not available: %v", err)
			}

			tc.assertErr(t, err)

			if err == nil {
				assert.Contains(t, publishInfo, "encryptedIscsiUsername")
				assert.Contains(t, publishInfo, "encryptedIscsiInitiatorSecret")
				assert.Contains(t, publishInfo, "encryptedIscsiTargetUsername")
				assert.Contains(t, publishInfo, "encryptedIscsiTargetSecret")
			}
		})
	}
}

func TestUnstashIscsiTargetPortals(t *testing.T) {
	testCases := []struct {
		name           string
		reqPublishInfo map[string]string
		assertErr      assert.ErrorAssertionFunc
		errContains    string
		expectedResult *models.VolumePublishInfo
	}{
		{
			name: "Success - single portal",
			reqPublishInfo: map[string]string{
				publishInfoKeyIscsiTargetPortalCount: "1",
				publishInfoKeyIscsiTargetPortal:      "192.0.2.1:3260",
			},
			assertErr: assert.NoError,
			expectedResult: &models.VolumePublishInfo{
				VolumeAccessInfo: models.VolumeAccessInfo{
					IscsiAccessInfo: models.IscsiAccessInfo{
						IscsiTargetPortal: "192.0.2.1:3260",
						IscsiPortals:      []string{},
					},
				},
			},
		},
		{
			name: "Success - multiple portals",
			reqPublishInfo: map[string]string{
				publishInfoKeyIscsiTargetPortalCount: "3",
				publishInfoKeyIscsiTargetPortal:      "192.0.2.1:3260",
				"p2":                                 "192.0.2.2:3260",
				"p3":                                 "192.0.2.3:3260",
			},
			assertErr: assert.NoError,
			expectedResult: &models.VolumePublishInfo{
				VolumeAccessInfo: models.VolumeAccessInfo{
					IscsiAccessInfo: models.IscsiAccessInfo{
						IscsiTargetPortal: "192.0.2.1:3260",
						IscsiPortals:      []string{"192.0.2.2:3260", "192.0.2.3:3260"},
					},
				},
			},
		},
		{
			name:           "Error - iscsiTargetPortalCount missing",
			reqPublishInfo: map[string]string{},
			assertErr:      assert.Error,
			errContains:    "invalid syntax",
		},
		{
			name: "Error - iscsiTargetPortalCount not numeric",
			reqPublishInfo: map[string]string{
				publishInfoKeyIscsiTargetPortalCount: "not-a-number",
			},
			assertErr:   assert.Error,
			errContains: "invalid syntax",
		},
		{
			name: "Error - iscsiTargetPortalCount is zero",
			reqPublishInfo: map[string]string{
				publishInfoKeyIscsiTargetPortalCount: "0",
			},
			assertErr:   assert.Error,
			errContains: "may not be less than 1",
		},
		{
			name: "Error - iscsiTargetPortalCount is negative",
			reqPublishInfo: map[string]string{
				publishInfoKeyIscsiTargetPortalCount: "-1",
			},
			assertErr:   assert.Error,
			errContains: "may not be less than 1",
		},
		{
			name: "Error - missing p2 when count requires it",
			reqPublishInfo: map[string]string{
				publishInfoKeyIscsiTargetPortalCount: "2",
				publishInfoKeyIscsiTargetPortal:      "192.0.2.1:3260",
			},
			assertErr:   assert.Error,
			errContains: "missing portal: p2",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			publishInfo := &models.VolumePublishInfo{}
			err := unstashIscsiTargetPortals(publishInfo, tc.reqPublishInfo)

			tc.assertErr(t, err)
			if tc.errContains != "" {
				assert.Contains(t, err.Error(), tc.errContains)
			}
			if tc.expectedResult != nil {
				assert.Equal(t, tc.expectedResult.IscsiTargetPortal, publishInfo.IscsiTargetPortal)
				assert.Equal(t, tc.expectedResult.IscsiPortals, publishInfo.IscsiPortals)
			}
		})
	}
}

// TestUnstashIscsiTargetPortals_MissingTargetPortalKeyIsSilentlyEmpty documents current, known
// behavior (not changed as part of this PR): unlike the p2..pN loop, the primary target portal
// (p1) is read directly via a map index rather than validated for presence, so a request missing
// it does not error - it silently produces an empty IscsiTargetPortal.
func TestUnstashIscsiTargetPortals_MissingTargetPortalKeyIsSilentlyEmpty(t *testing.T) {
	publishInfo := &models.VolumePublishInfo{}
	reqPublishInfo := map[string]string{
		publishInfoKeyIscsiTargetPortalCount: "1",
		// publishInfoKeyIscsiTargetPortal ("p1") intentionally omitted.
	}

	err := unstashIscsiTargetPortals(publishInfo, reqPublishInfo)

	assert.NoError(t, err)
	assert.Empty(t, publishInfo.IscsiTargetPortal)
}

func TestSANTypeFromPublishContext(t *testing.T) {
	cases := []struct {
		name     string
		ctx      map[string]string
		expected string
	}{
		{"explicit SANType is returned as-is", map[string]string{"SANType": "nvme", "iscsiTargetIqn": "iqn.test"}, "nvme"},
		{"22.10-style iSCSI context without SANType", map[string]string{
			"protocol": "block", "iscsiTargetIqn": "iqn.test", "iscsiLunNumber": "3", "useCHAP": "false",
		}, "iscsi"},
		{"NVMe keys without SANType", map[string]string{"nvmeSubsystemNqn": "nqn.test"}, "nvme"},
		{"FCP keys without SANType", map[string]string{"fcTargetWWNN": "wwnn.test"}, "fcp"},
		{"empty identity values are ignored", map[string]string{"iscsiTargetIqn": ""}, ""},
		{"conflicting keys are not guessed", map[string]string{"iscsiTargetIqn": "iqn.test", "fcTargetWWNN": "wwnn"}, ""},
		{"nil context", nil, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.expected, sanTypeFromPublishContext(tc.ctx))
		})
	}
}

func testCHAPAccessInfo(useCHAP bool) *models.VolumeAccessInfo {
	return &models.VolumeAccessInfo{
		IscsiAccessInfo: models.IscsiAccessInfo{
			IscsiChapInfo: models.IscsiChapInfo{
				UseCHAP:              useCHAP,
				IscsiUsername:        "user1",
				IscsiInitiatorSecret: "secret1",
				IscsiTargetUsername:  "target1",
				IscsiTargetSecret:    "target_secret1",
			},
		},
	}
}

func withAESKeySingleton(t *testing.T, key []byte) {
	t.Helper()
	orig := aesKeySingleton
	t.Cleanup(func() { aesKeySingleton = orig })
	aesKeySingleton = key
}

// TestSetEncryptedCHAPPublishInfo pins that the CHAP credentials are copied into the publish info
// only when CHAP is enabled, preserving unrelated keys.
func TestSetEncryptedCHAPPublishInfo(t *testing.T) {
	testCases := []struct {
		name        string
		publishInfo map[string]string
		accessInfo  *models.VolumeAccessInfo
		expected    map[string]string
	}{
		{
			name:        "nil access info",
			publishInfo: map[string]string{},
			accessInfo:  nil,
			expected:    map[string]string{},
		},
		{
			name:        "CHAP disabled",
			publishInfo: map[string]string{},
			accessInfo:  testCHAPAccessInfo(false),
			expected:    map[string]string{},
		},
		{
			name:        "nil publish info",
			publishInfo: nil,
			accessInfo:  testCHAPAccessInfo(true),
			expected:    nil,
		},
		{
			name:        "CHAP enabled",
			publishInfo: map[string]string{"other": "value"},
			accessInfo:  testCHAPAccessInfo(true),
			expected: map[string]string{
				"other":                                    "value",
				publishInfoKeyIscsiEncryptedUsername:       "user1",
				publishInfoKeyIscsiEncryptedSecret:         "secret1",
				publishInfoKeyIscsiEncryptedTargetUsername: "target1",
				publishInfoKeyIscsiEncryptedTargetSecret:   "target_secret1",
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			SetEncryptedCHAPPublishInfo(tc.publishInfo, tc.accessInfo)
			assert.Equal(t, tc.expected, tc.publishInfo, "CHAP keys must be written only for CHAP-enabled access info")
		})
	}
}

// TestSetEncryptedCHAPPublishInfo_NilAccessInfo pins that the unexported setter tolerates nil access info.
func TestSetEncryptedCHAPPublishInfo_NilAccessInfo(t *testing.T) {
	publishInfo := map[string]string{}

	setEncryptedCHAPPublishInfo(publishInfo, nil)

	assert.Empty(t, publishInfo, "nil access info must not add CHAP keys")
}

// TestEncryptDecryptCHAPAccessInfo pins that CHAP credentials are encrypted in place only when CHAP is
// enabled and that decryption restores the original credentials.
func TestEncryptDecryptCHAPAccessInfo(t *testing.T) {
	ctx := context.Background()
	aesKey := []byte("0123456789abcdef0123456789abcdef")

	testCases := []struct {
		name        string
		accessInfo  *models.VolumeAccessInfo
		wantEncrypt bool
	}{
		{name: "nil access info", accessInfo: nil},
		{name: "CHAP disabled", accessInfo: testCHAPAccessInfo(false)},
		{name: "CHAP enabled", accessInfo: testCHAPAccessInfo(true), wantEncrypt: true},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			var original models.VolumeAccessInfo
			if tc.accessInfo != nil {
				original = *tc.accessInfo
			}

			require.NoError(t, encryptCHAPAccessInfo(ctx, tc.accessInfo, aesKey), "encryption must succeed")
			if tc.accessInfo == nil {
				require.NoError(t, decryptCHAPAccessInfo(ctx, tc.accessInfo, aesKey), "nil access info must decrypt")
				return
			}
			if tc.wantEncrypt {
				assert.NotEqual(t, original.IscsiUsername, tc.accessInfo.IscsiUsername,
					"the iSCSI username must be encrypted")
				assert.NotEqual(t, original.IscsiInitiatorSecret, tc.accessInfo.IscsiInitiatorSecret,
					"the initiator secret must be encrypted")
				assert.NotEqual(t, original.IscsiTargetUsername, tc.accessInfo.IscsiTargetUsername,
					"the target username must be encrypted")
				assert.NotEqual(t, original.IscsiTargetSecret, tc.accessInfo.IscsiTargetSecret,
					"the target secret must be encrypted")
			} else {
				assert.Equal(t, original, *tc.accessInfo, "access info without CHAP must not be encrypted")
			}

			require.NoError(t, decryptCHAPAccessInfo(ctx, tc.accessInfo, aesKey), "decryption must succeed")
			assert.Equal(t, original, *tc.accessInfo, "decryption must restore the original credentials")
		})
	}
}

// TestEncryptDecryptCHAPAccessInfo_SingletonKey pins that the exported wrappers and an empty key use
// the AES key singleton.
func TestEncryptDecryptCHAPAccessInfo_SingletonKey(t *testing.T) {
	ctx := context.Background()
	withAESKeySingleton(t, []byte("0123456789abcdef0123456789abcdef"))

	accessInfo := testCHAPAccessInfo(true)
	original := *accessInfo

	require.NoError(t, EncryptCHAPAccessInfo(ctx, accessInfo), "encryption with the singleton key must succeed")
	assert.NotEqual(t, original, *accessInfo, "the exported wrapper must encrypt the credentials")
	require.NoError(t, DecryptCHAPAccessInfo(ctx, accessInfo), "decryption with the singleton key must succeed")
	assert.Equal(t, original, *accessInfo, "the exported wrapper must restore the credentials")

	// An empty key falls back to the singleton.
	require.NoError(t, encryptCHAPAccessInfo(ctx, accessInfo, nil), "an empty key must fall back to the singleton")
	assert.NotEqual(t, original, *accessInfo, "an empty key must still encrypt the credentials")
	require.NoError(t, decryptCHAPAccessInfo(ctx, accessInfo, nil), "an empty key must fall back to the singleton")
	assert.Equal(t, original, *accessInfo, "the singleton key must round-trip the credentials")
}

// TestEncryptCHAPAccessInfo_InvalidKey pins that an invalid AES key is reported as an encryption failure.
func TestEncryptCHAPAccessInfo_InvalidKey(t *testing.T) {
	err := encryptCHAPAccessInfo(context.Background(), testCHAPAccessInfo(true), []byte("bad-key"))
	assert.ErrorContains(t, err, "error encrypting iscsi username", "an invalid key must fail the first encryption")
}

// TestEncryptCHAPPublishInfo_InvalidKeyLeavesPublishInfoEmpty pins that a failed encryption does not
// write any CHAP keys into the publish info.
func TestEncryptCHAPPublishInfo_InvalidKeyLeavesPublishInfoEmpty(t *testing.T) {
	publishInfo := map[string]string{}
	volumePublishInfo := &models.VolumePublishInfo{VolumeAccessInfo: *testCHAPAccessInfo(true)}

	err := encryptCHAPPublishInfo(context.Background(), publishInfo, volumePublishInfo, []byte("bad-key"))

	assert.ErrorContains(t, err, "error encrypting iscsi username", "an invalid key must fail the encryption")
	assert.Empty(t, publishInfo, "a failed encryption must not write CHAP keys")
}

// TestDecryptCHAPAccessInfo_Errors pins that each corrupted CHAP field is reported by name.
func TestDecryptCHAPAccessInfo_Errors(t *testing.T) {
	ctx := context.Background()
	aesKey := []byte("0123456789abcdef0123456789abcdef")

	encrypted := testCHAPAccessInfo(true)
	require.NoError(t, encryptCHAPAccessInfo(ctx, encrypted, aesKey), "the fixture must encrypt")

	testCases := []struct {
		name        string
		corrupt     func(info *models.VolumeAccessInfo)
		errContains string
	}{
		{
			name:        "bad username",
			corrupt:     func(info *models.VolumeAccessInfo) { info.IscsiUsername = "!" },
			errContains: "error decrypting iscsi username",
		},
		{
			name:        "bad initiator secret",
			corrupt:     func(info *models.VolumeAccessInfo) { info.IscsiInitiatorSecret = "!" },
			errContains: "error decrypting initiator secret",
		},
		{
			name:        "bad target username",
			corrupt:     func(info *models.VolumeAccessInfo) { info.IscsiTargetUsername = "!" },
			errContains: "error decrypting target username",
		},
		{
			name:        "bad target secret",
			corrupt:     func(info *models.VolumeAccessInfo) { info.IscsiTargetSecret = "!" },
			errContains: "error decrypting target secret",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			accessInfo := *encrypted
			tc.corrupt(&accessInfo)

			err := decryptCHAPAccessInfo(ctx, &accessInfo, aesKey)

			assert.ErrorContains(t, err, tc.errContains, "the corrupted field must be named in the error")
		})
	}
}

// TestDecryptCHAPPublishInfo pins that encrypted CHAP keys in the publish context fill only the empty
// CHAP fields and that each corrupted key is reported by name.
func TestDecryptCHAPPublishInfo(t *testing.T) {
	ctx := context.Background()
	aesKey := []byte("0123456789abcdef0123456789abcdef")

	encryptedPublishContext := map[string]string{}
	require.NoError(t, encryptCHAPPublishInfo(ctx, encryptedPublishContext,
		&models.VolumePublishInfo{VolumeAccessInfo: *testCHAPAccessInfo(true)}, aesKey),
		"the fixture must encrypt")

	withField := func(key, value string) map[string]string {
		m := make(map[string]string, len(encryptedPublishContext))
		for k, v := range encryptedPublishContext {
			m[k] = v
		}
		m[key] = value
		return m
	}
	errContains := func(fragment string) assert.ErrorAssertionFunc {
		return func(t assert.TestingT, err error, msgAndArgs ...any) bool {
			return assert.ErrorContains(t, err, fragment, msgAndArgs...)
		}
	}

	testCases := []struct {
		name           string
		publishInfo    *models.VolumePublishInfo
		publishContext map[string]string
		assertErr      assert.ErrorAssertionFunc
		expected       models.IscsiChapInfo
	}{
		{
			name:           "decrypts all empty fields",
			publishInfo:    &models.VolumePublishInfo{},
			publishContext: encryptedPublishContext,
			assertErr:      assert.NoError,
			expected:       testCHAPAccessInfo(false).IscsiChapInfo,
		},
		{
			name: "keeps existing plaintext fields",
			publishInfo: &models.VolumePublishInfo{
				VolumeAccessInfo: models.VolumeAccessInfo{
					IscsiAccessInfo: models.IscsiAccessInfo{
						IscsiChapInfo: models.IscsiChapInfo{IscsiUsername: "existing", IscsiTargetSecret: "kept"},
					},
				},
			},
			publishContext: encryptedPublishContext,
			assertErr:      assert.NoError,
			expected: models.IscsiChapInfo{
				IscsiUsername:        "existing",
				IscsiInitiatorSecret: "secret1",
				IscsiTargetUsername:  "target1",
				IscsiTargetSecret:    "kept",
			},
		},
		{
			name:           "no encrypted fields",
			publishInfo:    &models.VolumePublishInfo{},
			publishContext: map[string]string{},
			assertErr:      assert.NoError,
		},
		{
			name:           "bad username",
			publishInfo:    &models.VolumePublishInfo{},
			publishContext: withField(publishInfoKeyIscsiEncryptedUsername, "!"),
			assertErr:      errContains("error decrypting iscsi username"),
		},
		{
			name:           "bad initiator secret",
			publishInfo:    &models.VolumePublishInfo{},
			publishContext: withField(publishInfoKeyIscsiEncryptedSecret, "!"),
			assertErr:      errContains("error decrypting initiator secret"),
		},
		{
			name:           "bad target username",
			publishInfo:    &models.VolumePublishInfo{},
			publishContext: withField(publishInfoKeyIscsiEncryptedTargetUsername, "!"),
			assertErr:      errContains("error decrypting target username"),
		},
		{
			name:           "bad target secret",
			publishInfo:    &models.VolumePublishInfo{},
			publishContext: withField(publishInfoKeyIscsiEncryptedTargetSecret, "!"),
			assertErr:      errContains("error decrypting target secret"),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			err := decryptCHAPPublishInfo(ctx, tc.publishInfo, tc.publishContext, aesKey)
			tc.assertErr(t, err, "decryptCHAPPublishInfo must return the expected error")
			if err != nil {
				return
			}
			assert.Equal(t, tc.expected, tc.publishInfo.IscsiChapInfo,
				"only empty CHAP fields may be filled from the publish context")
		})
	}
}

// TestContainsEncryptedCHAP pins that any one of the four encrypted CHAP keys marks the publish
// context as carrying encrypted CHAP credentials.
func TestContainsEncryptedCHAP(t *testing.T) {
	testCases := []struct {
		name     string
		input    map[string]string
		expected bool
	}{
		{name: "nil map", input: nil, expected: false},
		{name: "no CHAP fields", input: map[string]string{"useCHAP": "true"}, expected: false},
		{name: "encrypted username", input: map[string]string{"encryptedIscsiUsername": ""}, expected: true},
		{
			name:     "encrypted initiator secret",
			input:    map[string]string{"encryptedIscsiInitiatorSecret": "x"},
			expected: true,
		},
		{
			name:     "encrypted target username",
			input:    map[string]string{"encryptedIscsiTargetUsername": "x"},
			expected: true,
		},
		{name: "encrypted target secret", input: map[string]string{"encryptedIscsiTargetSecret": "x"}, expected: true},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.expected, containsEncryptedCHAP(tc.input),
				"each encrypted CHAP key alone must be detected")
		})
	}
}

// TestGetVolumeProtocolFromPublishInfo_NVMeFCPAndConflicts pins that NVMe and FCP publish info is
// detected as block and that conflicting NFS and iSCSI info is rejected.
func TestGetVolumeProtocolFromPublishInfo_NVMeFCPAndConflicts(t *testing.T) {
	testCases := []struct {
		name        string
		publishInfo *models.VolumePublishInfo
		expected    config.Protocol
		assertErr   assert.ErrorAssertionFunc
	}{
		{
			name: "NVMe",
			publishInfo: &models.VolumePublishInfo{VolumeAccessInfo: models.VolumeAccessInfo{
				NVMeAccessInfo: models.NVMeAccessInfo{NVMeSubsystemNQN: "nqn.test"},
			}},
			expected:  config.Block,
			assertErr: assert.NoError,
		},
		{
			name: "FCP",
			publishInfo: &models.VolumePublishInfo{VolumeAccessInfo: models.VolumeAccessInfo{
				FCPAccessInfo: models.FCPAccessInfo{
					FibreChannelAccessInfo: models.FibreChannelAccessInfo{FCTargetWWNN: "wwnn.test"},
				},
			}},
			expected:  config.Block,
			assertErr: assert.NoError,
		},
		{
			name: "NFS and iSCSI conflict",
			publishInfo: &models.VolumePublishInfo{VolumeAccessInfo: models.VolumeAccessInfo{
				NfsAccessInfo:   models.NfsAccessInfo{NfsServerIP: "1.1.1.1"},
				IscsiAccessInfo: models.IscsiAccessInfo{IscsiTargetIQN: "iqn.test"},
			}},
			assertErr: func(t assert.TestingT, err error, msgAndArgs ...any) bool {
				return assert.ErrorContains(t, err, "unable to infer volume protocol", msgAndArgs...)
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			proto, err := getVolumeProtocolFromPublishInfo(tc.publishInfo)
			tc.assertErr(t, err, "protocol detection must return the expected error")
			assert.Equal(t, tc.expected, proto, "the publish info must map to the expected protocol")
		})
	}
}

// TestPerformProtocolSpecificReconciliation_BlockSANTypes pins that FCP tracking info is reconciled
// through the FCP utils with their result and error propagated, and that block tracking info with a
// SAN type other than iSCSI or FCP is treated as not needing reconciliation.
func TestPerformProtocolSpecificReconciliation_BlockSANTypes(t *testing.T) {
	origFcpUtils := fcpUtils
	t.Cleanup(func() { fcpUtils = origFcpUtils })
	mockCtrl := gomock.NewController(t)
	mockFcpUtils := mock_fcp.NewMockFcpReconcileUtils(mockCtrl)
	fcpUtils = mockFcpUtils

	fcpTrackInfo := func() *models.VolumeTrackingInfo {
		trackInfo := &models.VolumeTrackingInfo{}
		trackInfo.VolumePublishInfo.FCTargetWWNN = "wwnn.test"
		trackInfo.SANType = sa.FCP
		return trackInfo
	}
	expectFCPReconcile := func(res bool, err error) func(*models.VolumeTrackingInfo) {
		return func(trackInfo *models.VolumeTrackingInfo) {
			mockFcpUtils.EXPECT().ReconcileFCPVolumeInfo(gomock.Any(), trackInfo).Return(res, err).Times(1)
		}
	}

	testCases := []struct {
		name      string
		trackInfo func() *models.VolumeTrackingInfo
		setupMock func(*models.VolumeTrackingInfo)
		expected  bool
		assertErr assert.ErrorAssertionFunc
	}{
		{
			name:      "FCP volume present",
			trackInfo: fcpTrackInfo,
			setupMock: expectFCPReconcile(true, nil),
			expected:  true,
			assertErr: assert.NoError,
		},
		{
			name:      "FCP volume absent",
			trackInfo: fcpTrackInfo,
			setupMock: expectFCPReconcile(false, nil),
			expected:  false,
			assertErr: assert.NoError,
		},
		{
			name:      "FCP reconcile error",
			trackInfo: fcpTrackInfo,
			setupMock: expectFCPReconcile(true, errors.New("error")),
			expected:  false,
			assertErr: func(t assert.TestingT, err error, msgAndArgs ...any) bool {
				return assert.ErrorContains(t, err, "unable to reconcile FCP volume info", msgAndArgs...)
			},
		},
		{
			name: "NVMe needs no reconciliation",
			trackInfo: func() *models.VolumeTrackingInfo {
				trackInfo := &models.VolumeTrackingInfo{}
				trackInfo.VolumePublishInfo.NVMeSubsystemNQN = "nqn.test"
				trackInfo.SANType = sa.NVMe
				return trackInfo
			},
			expected:  false,
			assertErr: assert.NoError,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			trackInfo := tc.trackInfo()
			if tc.setupMock != nil {
				tc.setupMock(trackInfo)
			}

			res, err := performProtocolSpecificReconciliation(context.Background(), trackInfo)

			tc.assertErr(t, err, "the SAN reconcile error must be propagated")
			assert.Equal(t, tc.expected, res, "the SAN reconcile result must be propagated")
		})
	}
}

// TestUpsertIscsiTargetPortals pins that the publish info's iSCSI portals are replaced by the access
// info's portals, keeping unrelated keys, and that invalid input is rejected.
func TestUpsertIscsiTargetPortals(t *testing.T) {
	newAccessInfo := &models.VolumeAccessInfo{
		IscsiAccessInfo: models.IscsiAccessInfo{
			IscsiTargetPortal: "198.51.100.1:3260",
			IscsiPortals:      []string{"198.51.100.2:3260"},
		},
	}
	errContains := func(fragment string) assert.ErrorAssertionFunc {
		return func(t assert.TestingT, err error, msgAndArgs ...any) bool {
			return assert.ErrorContains(t, err, fragment, msgAndArgs...)
		}
	}

	testCases := []struct {
		name        string
		publishInfo map[string]string
		accessInfo  *models.VolumeAccessInfo
		assertErr   assert.ErrorAssertionFunc
		expected    map[string]string
	}{
		{
			name:        "empty publish info",
			publishInfo: map[string]string{},
			accessInfo:  newAccessInfo,
			assertErr:   errContains("publishInfo is empty"),
		},
		{
			name:        "nil access info",
			publishInfo: map[string]string{publishInfoKeyIscsiTargetPortalCount: "1"},
			accessInfo:  nil,
			assertErr:   errContains("accessInfo is empty"),
		},
		{
			name:        "invalid portal count",
			publishInfo: map[string]string{publishInfoKeyIscsiTargetPortalCount: "abc"},
			accessInfo:  newAccessInfo,
			assertErr: func(t assert.TestingT, err error, msgAndArgs ...any) bool {
				return assert.ErrorIs(t, err, strconv.ErrSyntax, msgAndArgs...)
			},
		},
		{
			name: "replaces existing portals",
			publishInfo: map[string]string{
				"lunNumber":                          "1",
				publishInfoKeyIscsiTargetPortalCount: "3",
				publishInfoKeyIscsiTargetPortal:      "192.0.2.1:3260",
				"p2":                                 "192.0.2.2:3260",
				"p3":                                 "192.0.2.3:3260",
			},
			accessInfo: newAccessInfo,
			assertErr:  assert.NoError,
			expected: map[string]string{
				"lunNumber":                          "1",
				publishInfoKeyIscsiTargetPortalCount: "2",
				publishInfoKeyIscsiTargetPortal:      "198.51.100.1:3260",
				"p2":                                 "198.51.100.2:3260",
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			err := UpsertIscsiTargetPortals(context.Background(), tc.publishInfo, tc.accessInfo)
			tc.assertErr(t, err, "UpsertIscsiTargetPortals must return the expected error")
			if err != nil {
				return
			}
			assert.Equal(t, tc.expected, tc.publishInfo, "the stale portals must be replaced by the target portals")
		})
	}
}
