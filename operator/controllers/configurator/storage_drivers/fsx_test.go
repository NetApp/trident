// Copyright 2025 NetApp, Inc. All Rights Reserved.

package storage_drivers

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	k8sclient "github.com/netapp/trident/cli/k8s_client"
	mockConfClients "github.com/netapp/trident/mocks/mock_operator/mock_controllers/mock_configurator/mock_clients"
	confClients "github.com/netapp/trident/operator/controllers/configurator/clients"
	operatorV1 "github.com/netapp/trident/operator/crd/apis/netapp/v1"
	tridentV1 "github.com/netapp/trident/persistent_store/crd/apis/netapp/v1"
	sa "github.com/netapp/trident/storage_attribute"
)

var ctxBg = context.Background()

const (
	// Test identifiers
	testFsxnID        = "fs-1234567890abcdef0"
	testSvmName       = "test-svm"
	testSecretARN     = "arn:aws:secretsmanager:us-east-1:123456789012:secret:test-secret-AbCdEf"
	testManagementLIF = "10.0.0.100"
	testAWSRegion     = "us-east-1"

	// Test names and prefixes
	testFSxConfiguratorName = "test-fsx-configurator"
	testTridentNamespace    = "trident"
	testBackendPrefix       = "trident-"
	testStorageDriverName   = "ontap-nas"
	testSecretName          = "test-secret"
	testUsername            = "testuser"
	testPassword            = "testpass"

	// Error messages
	errEmptyTorcCR            = "empty torc CR"
	errEmptyAWSFSxNConfig     = "empty AWS FSxN configurator CR"
	errInvalidClient          = "invalid client"
	errAWSRegionNotSet        = "AWS_REGION is not set"
	errInvalidCharacter       = "invalid character"
	errFailedToCreateBackend  = "failed to create backend"
	errFailedToCreateSC       = "failed to create storage class"
	errFailedToCreateSnapshot = "failed to create snapshot class"
	errFailedToDeleteBackend  = "failed to delete backend"
	errFailedToDeleteSC       = "failed to delete storage class"
	errCreateOrPatchObject    = "error creating or patching object"
	errDeleteBackend          = "error occurred while deleting backend"
	errDeleteStorageClass     = "error occurred while deleting storage class"
	errListTBCObjects         = "error occurred while listing TBC objects"

	// Test data values
	testPasswordLength      = 10
	testSecretDataSize      = 2
	testBackendCount        = 2
	testStorageClassCount   = 2
	testProtocolsCount      = 2
	testSingleProtocolCount = 1
	testEmptyListSize       = 0
	testSingleItemSize      = 1

	// JSON test data
	invalidJSONData = "invalid json"
	validJSONPrefix = `{"storageDriverName":"ontap-nas","svms":[`
	validJSONSuffix = `]}`
)

func getTestTorcCR() *operatorV1.TridentOrchestrator {
	return &operatorV1.TridentOrchestrator{
		Spec: operatorV1.TridentOrchestratorSpec{
			Namespace: testTridentNamespace,
		},
	}
}

func getTestTconfCR(svms []SVM) *operatorV1.TridentConfigurator {
	awsConfig := AwsConfig{
		StorageDriverName: testStorageDriverName,
		SVMs:              svms,
	}
	configBytes, _ := json.Marshal(awsConfig)

	return &operatorV1.TridentConfigurator{
		ObjectMeta: metav1.ObjectMeta{
			Name: testFSxConfiguratorName,
		},
		Spec: operatorV1.TridentConfiguratorSpec{
			RawExtension: runtime.RawExtension{
				Raw: configBytes,
			},
		},
	}
}

// Test NewFSxNInstance
func TestNewFSxNInstance_Success(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	mockClient := mockConfClients.NewMockConfiguratorClientInterface(mockCtrl)

	torcCR := getTestTorcCR()
	svms := []SVM{{FsxnID: testFsxnID, Protocols: []string{sa.NFS}}}
	tconfCR := getTestTconfCR(svms)

	aws, err := NewFSxNInstance(torcCR, tconfCR, mockClient, false)

	assert.NoError(t, err)
	assert.NotNil(t, aws)
	assert.Equal(t, testFSxConfiguratorName, aws.TBCNamePrefix)
	assert.Equal(t, testTridentNamespace, aws.TridentNamespace)
	assert.Equal(t, testStorageDriverName, aws.StorageDriverName)
	assert.Len(t, aws.SVMs, 1)
	assert.Equal(t, testFsxnID, aws.SVMs[0].FsxnID)
}

func TestNewFSxNInstance_ErrorCases(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	mockClient := mockConfClients.NewMockConfiguratorClientInterface(mockCtrl)

	tests := []struct {
		name        string
		torcCR      *operatorV1.TridentOrchestrator
		tconfCR     *operatorV1.TridentConfigurator
		client      interface{}
		expectedErr string
	}{
		{
			name:        "nil TridentOrchestrator",
			torcCR:      nil,
			tconfCR:     getTestTconfCR([]SVM{}),
			client:      mockClient,
			expectedErr: errEmptyTorcCR,
		},
		{
			name:        "nil TridentConfigurator",
			torcCR:      getTestTorcCR(),
			tconfCR:     nil,
			client:      mockClient,
			expectedErr: errEmptyAWSFSxNConfig,
		},
		{
			name:        "nil client",
			torcCR:      getTestTorcCR(),
			tconfCR:     getTestTconfCR([]SVM{}),
			client:      nil,
			expectedErr: errInvalidClient,
		},
		{
			name:   "invalid JSON in configurator CR",
			torcCR: getTestTorcCR(),
			tconfCR: &operatorV1.TridentConfigurator{
				ObjectMeta: metav1.ObjectMeta{
					Name: testFSxConfiguratorName,
				},
				Spec: operatorV1.TridentConfiguratorSpec{
					RawExtension: runtime.RawExtension{
						Raw: []byte(invalidJSONData),
					},
				},
			},
			client:      mockClient,
			expectedErr: errInvalidCharacter,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var client confClients.ConfiguratorClientInterface
			if tt.client != nil {
				client = tt.client.(*mockConfClients.MockConfiguratorClientInterface)
			}
			aws, err := NewFSxNInstance(tt.torcCR, tt.tconfCR, client, false)

			assert.Error(t, err)
			if err != nil {
				assert.Contains(t, err.Error(), tt.expectedErr)
			}
			assert.Nil(t, aws)
		})
	}
}

// Test Validate method - only error cases that don't require AWS client
func TestAWS_Validate_MissingAWSRegion(t *testing.T) {
	os.Unsetenv(AWSRegion) // Ensure it's not set

	mockCtrl := gomock.NewController(t)
	mockClient := mockConfClients.NewMockConfiguratorClientInterface(mockCtrl)

	aws := &AWS{
		AwsConfig: AwsConfig{
			StorageDriverName: testStorageDriverName,
			SVMs: []SVM{
				{FsxnID: testFsxnID, Protocols: []string{sa.NFS}},
			},
		},
		ConfClient:       mockClient,
		TBCNamePrefix:    testFSxConfiguratorName,
		TridentNamespace: testTridentNamespace,
	}

	err := aws.Validate()

	assert.Error(t, err)
	assert.Contains(t, err.Error(), errAWSRegionNotSet)
}

// Test Create method
func TestAWS_Create_Success(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	mockClient := mockConfClients.NewMockConfiguratorClientInterface(mockCtrl)

	aws := &AWS{
		AwsConfig: AwsConfig{
			StorageDriverName: testStorageDriverName,
			SVMs: []SVM{
				{
					FsxnID:        testFsxnID,
					Protocols:     []string{sa.NFS, sa.ISCSI},
					ManagementLIF: testManagementLIF,
					SecretARNName: testSecretARN,
				},
			},
		},
		ConfClient:       mockClient,
		TBCNamePrefix:    testFSxConfiguratorName,
		TridentNamespace: testTridentNamespace,
	}

	// Mock backend creation for both protocols
	mockClient.EXPECT().CreateOrPatchObject(gomock.Any(), testBackendPrefix+testFsxnID+"-nfs", testTridentNamespace, gomock.Any()).Return(nil)
	mockClient.EXPECT().CreateOrPatchObject(gomock.Any(), testBackendPrefix+testFsxnID+"-iscsi", testTridentNamespace, gomock.Any()).Return(nil)

	backends, err := aws.Create()

	assert.NoError(t, err)
	assert.Len(t, backends, testBackendCount)
	assert.Contains(t, backends, testBackendPrefix+testFsxnID+"-nfs")
	assert.Contains(t, backends, testBackendPrefix+testFsxnID+"-iscsi")
}

func TestAWS_Create_BackendCreateError(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	mockClient := mockConfClients.NewMockConfiguratorClientInterface(mockCtrl)

	aws := &AWS{
		AwsConfig: AwsConfig{
			StorageDriverName: testStorageDriverName,
			SVMs: []SVM{
				{
					FsxnID:        testFsxnID,
					Protocols:     []string{sa.NFS},
					ManagementLIF: testManagementLIF,
					SecretARNName: testSecretARN,
				},
			},
		},
		ConfClient:       mockClient,
		TBCNamePrefix:    testFSxConfiguratorName,
		TridentNamespace: testTridentNamespace,
	}

	// Mock first backend creation failure
	mockClient.EXPECT().CreateOrPatchObject(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		Return(fmt.Errorf(errFailedToCreateBackend))

	backends, err := aws.Create()

	assert.Error(t, err)
	assert.Contains(t, err.Error(), errCreateOrPatchObject)
	assert.Nil(t, backends)
}

// Test CreateStorageClass method
func TestAWS_CreateStorageClass_Success(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	mockClient := mockConfClients.NewMockConfiguratorClientInterface(mockCtrl)

	aws := &AWS{
		AwsConfig: AwsConfig{
			StorageDriverName: testStorageDriverName,
			SVMs: []SVM{
				{
					FsxnID:    testFsxnID,
					Protocols: []string{sa.NFS, sa.ISCSI},
				},
			},
		},
		ConfClient:       mockClient,
		TBCNamePrefix:    testFSxConfiguratorName,
		TridentNamespace: testTridentNamespace,
	}

	// Mock storage class creation for both protocols
	mockClient.EXPECT().CreateOrPatchObject(gomock.Any(), testBackendPrefix+testFsxnID+"-nfs", testTridentNamespace, gomock.Any()).Return(nil)
	mockClient.EXPECT().CreateOrPatchObject(gomock.Any(), testBackendPrefix+testFsxnID+"-iscsi", testTridentNamespace, gomock.Any()).Return(nil)

	err := aws.CreateStorageClass()

	assert.NoError(t, err)
}

func TestAWS_CreateStorageClass_Error(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	mockClient := mockConfClients.NewMockConfiguratorClientInterface(mockCtrl)

	aws := &AWS{
		AwsConfig: AwsConfig{
			StorageDriverName: testStorageDriverName,
			SVMs: []SVM{
				{
					FsxnID:    testFsxnID,
					Protocols: []string{sa.NFS},
				},
			},
		},
		ConfClient:       mockClient,
		TBCNamePrefix:    testFSxConfiguratorName,
		TridentNamespace: testTridentNamespace,
	}

	// Mock storage class creation failure
	mockClient.EXPECT().CreateOrPatchObject(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		Return(fmt.Errorf(errFailedToCreateSC))

	err := aws.CreateStorageClass()

	assert.Error(t, err)
	assert.Contains(t, err.Error(), errCreateOrPatchObject)
}

// Test CreateSnapshotClass method
func TestAWS_CreateSnapshotClass_Success(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	mockClient := mockConfClients.NewMockConfiguratorClientInterface(mockCtrl)

	aws := &AWS{
		ConfClient: mockClient,
	}

	mockClient.EXPECT().CreateOrPatchObject(gomock.Any(), NetAppSnapshotClassName, "", gomock.Any()).Return(nil)

	err := aws.CreateSnapshotClass()

	assert.NoError(t, err)
}

func TestAWS_CreateSnapshotClass_Error(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	mockClient := mockConfClients.NewMockConfiguratorClientInterface(mockCtrl)

	aws := &AWS{
		ConfClient: mockClient,
	}

	mockClient.EXPECT().CreateOrPatchObject(gomock.Any(), NetAppSnapshotClassName, "", gomock.Any()).
		Return(fmt.Errorf(errFailedToCreateSnapshot))

	err := aws.CreateSnapshotClass()

	assert.Error(t, err)
	assert.Contains(t, err.Error(), errFailedToCreateSnapshot)
}

// Test GetCloudProvider method
func TestAWS_GetCloudProvider(t *testing.T) {
	aws := &AWS{}

	cloudProvider := aws.GetCloudProvider()

	assert.Equal(t, k8sclient.CloudProviderAWS, cloudProvider)
}

// Test DeleteBackend method
func TestAWS_DeleteBackend_Success(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	mockClient := mockConfClients.NewMockConfiguratorClientInterface(mockCtrl)

	aws := &AWS{
		ConfClient:       mockClient,
		TridentNamespace: testTridentNamespace,
	}

	request := map[string]interface{}{
		"FSxNID":    testFsxnID,
		"protocols": []string{sa.NFS, sa.ISCSI},
	}

	mockClient.EXPECT().DeleteObject(gomock.Any(), testBackendPrefix+testFsxnID+"-nfs", testTridentNamespace).Return(nil)
	mockClient.EXPECT().DeleteObject(gomock.Any(), testBackendPrefix+testFsxnID+"-iscsi", testTridentNamespace).Return(nil)

	err := aws.DeleteBackend(request)

	assert.NoError(t, err)
}

func TestAWS_DeleteBackend_Error(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	mockClient := mockConfClients.NewMockConfiguratorClientInterface(mockCtrl)

	aws := &AWS{
		ConfClient:       mockClient,
		TridentNamespace: testTridentNamespace,
	}

	request := map[string]interface{}{
		"FSxNID":    testFsxnID,
		"protocols": []string{sa.NFS},
	}

	mockClient.EXPECT().DeleteObject(gomock.Any(), gomock.Any(), gomock.Any()).
		Return(fmt.Errorf(errFailedToDeleteBackend))

	err := aws.DeleteBackend(request)

	assert.Error(t, err)
	assert.Contains(t, err.Error(), errDeleteBackend)
}

// Test DeleteStorageClass method
func TestAWS_DeleteStorageClass_Success(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	mockClient := mockConfClients.NewMockConfiguratorClientInterface(mockCtrl)

	aws := &AWS{
		ConfClient:       mockClient,
		TridentNamespace: testTridentNamespace,
	}

	request := map[string]interface{}{
		"FSxNID":    testFsxnID,
		"protocols": []string{sa.NFS, sa.ISCSI},
	}

	mockClient.EXPECT().DeleteObject(gomock.Any(), testBackendPrefix+testFsxnID+"-nfs", testTridentNamespace).Return(nil)
	mockClient.EXPECT().DeleteObject(gomock.Any(), testBackendPrefix+testFsxnID+"-iscsi", testTridentNamespace).Return(nil)

	err := aws.DeleteStorageClass(request)

	assert.NoError(t, err)
}

func TestAWS_DeleteStorageClass_Error(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	mockClient := mockConfClients.NewMockConfiguratorClientInterface(mockCtrl)

	aws := &AWS{
		ConfClient:       mockClient,
		TridentNamespace: testTridentNamespace,
	}

	request := map[string]interface{}{
		"FSxNID":    testFsxnID,
		"protocols": []string{sa.NFS},
	}

	mockClient.EXPECT().DeleteObject(gomock.Any(), gomock.Any(), gomock.Any()).
		Return(fmt.Errorf(errFailedToDeleteSC))

	err := aws.DeleteStorageClass(request)

	assert.Error(t, err)
	assert.Contains(t, err.Error(), errDeleteStorageClass)
}

// Test DeleteSnapshotClass method
func TestAWS_DeleteSnapshotClass_Success(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	mockClient := mockConfClients.NewMockConfiguratorClientInterface(mockCtrl)

	aws := &AWS{
		ConfClient: mockClient,
	}

	// Mock empty backend list (should delete snapshot class)
	mockClient.EXPECT().ListObjects(gomock.Any(), "").Return(&tridentV1.TridentBackendList{}, nil)
	mockClient.EXPECT().DeleteObject(gomock.Any(), NetAppSnapshotClassName, "").Return(nil)

	err := aws.DeleteSnapshotClass()

	assert.NoError(t, err)
}

func TestAWS_DeleteSnapshotClass_BackendsExist(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	mockClient := mockConfClients.NewMockConfiguratorClientInterface(mockCtrl)

	aws := &AWS{
		ConfClient: mockClient,
	}

	// Mock non-empty backend list (should not delete snapshot class)
	backendList := &tridentV1.TridentBackendList{
		Items: []*tridentV1.TridentBackend{{}}, // Non-empty list
	}
	mockClient.EXPECT().ListObjects(gomock.Any(), "").Return(backendList, nil)

	err := aws.DeleteSnapshotClass()

	assert.NoError(t, err)
}

func TestAWS_DeleteSnapshotClass_ListError(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	mockClient := mockConfClients.NewMockConfiguratorClientInterface(mockCtrl)

	aws := &AWS{
		ConfClient: mockClient,
	}

	mockClient.EXPECT().ListObjects(gomock.Any(), "").Return(nil, fmt.Errorf("failed to list backends"))

	err := aws.DeleteSnapshotClass()

	assert.Error(t, err)
	assert.Contains(t, err.Error(), errListTBCObjects)
}

// Test utility functions
func TestGetFSxNBackendName(t *testing.T) {
	tests := []struct {
		name           string
		fsxnId         string
		protocolType   string
		scManagedTConf bool
		tbcNamePrefix  string
		expected       string
	}{
		{
			name:           "NFS non-managed",
			fsxnId:         testFsxnID,
			protocolType:   sa.NFS,
			scManagedTConf: false,
			tbcNamePrefix:  "",
			expected:       testBackendPrefix + testFsxnID + "-nfs",
		},
		{
			name:           "ISCSI non-managed",
			fsxnId:         testFsxnID,
			protocolType:   sa.ISCSI,
			scManagedTConf: false,
			tbcNamePrefix:  "",
			expected:       testBackendPrefix + testFsxnID + "-iscsi",
		},
		{
			name:           "custom protocol non-managed",
			fsxnId:         "fs-test",
			protocolType:   "custom",
			scManagedTConf: false,
			tbcNamePrefix:  "",
			expected:       testBackendPrefix + "fs-test-custom",
		},
		{
			name:           "NFS SC-managed",
			fsxnId:         testFsxnID,
			protocolType:   sa.NFS,
			scManagedTConf: true,
			tbcNamePrefix:  "tconf-sc-name",
			expected:       testBackendPrefix + "sc-name-" + testFsxnID + "-nfs",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			aws := &AWS{
				SCManagedTConf: tt.scManagedTConf,
				TBCNamePrefix:  tt.tbcNamePrefix,
			}
			result := getFSxNBackendName(aws, tt.fsxnId, tt.protocolType)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestGetFSxNStorageClassName(t *testing.T) {
	tests := []struct {
		fsxnId       string
		protocolType string
		expected     string
	}{
		{testFsxnID, sa.NFS, testBackendPrefix + testFsxnID + "-nfs"},
		{testFsxnID, sa.ISCSI, testBackendPrefix + testFsxnID + "-iscsi"},
		{"fs-test", "custom", testBackendPrefix + "fs-test-custom"},
	}

	for _, tt := range tests {
		t.Run(fmt.Sprintf("%s_%s", tt.fsxnId, tt.protocolType), func(t *testing.T) {
			result := getFSxNStorageClassName(tt.fsxnId, tt.protocolType)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestGetAWSSecretName(t *testing.T) {
	tests := []struct {
		svmName  string
		expected string
	}{
		{testBackendPrefix + testFsxnID, testBackendPrefix + testFsxnID},
		{testBackendPrefix + testSvmName, testBackendPrefix + testSvmName},
		{"custom-svm", testBackendPrefix + "custom-svm"},
	}

	for _, tt := range tests {
		t.Run(tt.svmName, func(t *testing.T) {
			result := getAWSSecretName(tt.svmName)
			assert.Equal(t, tt.expected, result)
		})
	}
}

// Test cleanUpFSxNRelatedObjects - this method is complex and requires AWS client mocking
// For now, we test it indirectly through its component methods

// Test that the main struct embeds the AWS config correctly
func TestAWS_ConfigEmbedding(t *testing.T) {
	aws := &AWS{
		AwsConfig: AwsConfig{
			StorageDriverName: testStorageDriverName,
			SVMs: []SVM{
				{
					FsxnID:    testFsxnID,
					Protocols: []string{sa.NFS},
					SvmName:   testSvmName,
				},
			},
		},
		TBCNamePrefix:    testFSxConfiguratorName,
		TridentNamespace: testTridentNamespace,
	}

	// Test that embedded fields are accessible
	assert.Equal(t, testStorageDriverName, aws.StorageDriverName)
	assert.Len(t, aws.SVMs, testSingleItemSize)
	assert.Equal(t, testFsxnID, aws.SVMs[0].FsxnID)
	assert.Equal(t, testSvmName, aws.SVMs[0].SvmName)
	assert.Equal(t, testFSxConfiguratorName, aws.TBCNamePrefix)
	assert.Equal(t, testTridentNamespace, aws.TridentNamespace)
}

// Test Validate method - empty SVMs list
func TestAWS_Validate_EmptySVMsList(t *testing.T) {
	os.Setenv(AWSRegion, testAWSRegion)
	defer os.Unsetenv(AWSRegion)

	mockCtrl := gomock.NewController(t)
	mockClient := mockConfClients.NewMockConfiguratorClientInterface(mockCtrl)

	aws := &AWS{
		AwsConfig: AwsConfig{
			StorageDriverName: testStorageDriverName,
			SVMs:              []SVM{}, // Empty SVMs list
		},
		ConfClient:       mockClient,
		TBCNamePrefix:    testFSxConfiguratorName,
		TridentNamespace: testTridentNamespace,
	}

	err := aws.Validate()

	// Should not error with empty SVMs list, but let's verify behavior
	assert.NoError(t, err)
}

// Test DeleteBackend method - invalid request type for FSxNID
func TestAWS_DeleteBackend_InvalidFSxNIDType(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	mockClient := mockConfClients.NewMockConfiguratorClientInterface(mockCtrl)

	aws := &AWS{
		ConfClient:       mockClient,
		TridentNamespace: testTridentNamespace,
	}

	request := map[string]interface{}{
		"FSxNID":    123, // Invalid type (should be string)
		"protocols": []string{sa.NFS},
	}

	// This should panic due to type assertion failure
	assert.Panics(t, func() {
		aws.DeleteBackend(request)
	})
}

// Test DeleteBackend method - invalid request type for protocols
func TestAWS_DeleteBackend_InvalidProtocolsType(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	mockClient := mockConfClients.NewMockConfiguratorClientInterface(mockCtrl)

	aws := &AWS{
		ConfClient:       mockClient,
		TridentNamespace: testTridentNamespace,
	}

	request := map[string]interface{}{
		"FSxNID":    testFsxnID,
		"protocols": "invalid-type", // Invalid type (should be []string)
	}

	// This should panic due to type assertion failure
	assert.Panics(t, func() {
		aws.DeleteBackend(request)
	})
}

// Test DeleteStorageClass method - invalid request type for FSxNID
func TestAWS_DeleteStorageClass_InvalidFSxNIDType(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	mockClient := mockConfClients.NewMockConfiguratorClientInterface(mockCtrl)

	aws := &AWS{
		ConfClient:       mockClient,
		TridentNamespace: testTridentNamespace,
	}

	request := map[string]interface{}{
		"FSxNID":    123, // Invalid type (should be string)
		"protocols": []string{sa.NFS},
	}

	// This should panic due to type assertion failure
	assert.Panics(t, func() {
		aws.DeleteStorageClass(request)
	})
}

// Test DeleteStorageClass method - invalid request type for protocols
func TestAWS_DeleteStorageClass_InvalidProtocolsType(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	mockClient := mockConfClients.NewMockConfiguratorClientInterface(mockCtrl)

	aws := &AWS{
		ConfClient:       mockClient,
		TridentNamespace: testTridentNamespace,
	}

	request := map[string]interface{}{
		"FSxNID":    testFsxnID,
		"protocols": "invalid-type", // Invalid type (should be []string)
	}

	// This should panic due to type assertion failure
	assert.Panics(t, func() {
		aws.DeleteStorageClass(request)
	})
}

// Test DeleteSnapshotClass method - delete error
func TestAWS_DeleteSnapshotClass_DeleteError(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	mockClient := mockConfClients.NewMockConfiguratorClientInterface(mockCtrl)

	aws := &AWS{
		ConfClient: mockClient,
	}

	// Mock empty backend list (should delete snapshot class)
	mockClient.EXPECT().ListObjects(gomock.Any(), "").Return(&tridentV1.TridentBackendList{}, nil)
	mockClient.EXPECT().DeleteObject(gomock.Any(), NetAppSnapshotClassName, "").Return(fmt.Errorf("delete error"))

	err := aws.DeleteSnapshotClass()

	assert.Error(t, err)
	assert.Contains(t, err.Error(), "error occurred while deleting snapshot class")
}

// Test Create method - empty SVMs list
func TestAWS_Create_EmptySVMsList(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	mockClient := mockConfClients.NewMockConfiguratorClientInterface(mockCtrl)

	aws := &AWS{
		AwsConfig: AwsConfig{
			StorageDriverName: testStorageDriverName,
			SVMs:              []SVM{}, // Empty SVMs list
		},
		ConfClient:       mockClient,
		TBCNamePrefix:    testFSxConfiguratorName,
		TridentNamespace: testTridentNamespace,
	}

	backends, err := aws.Create()

	assert.NoError(t, err)
	assert.Len(t, backends, testEmptyListSize)
}

// Test CreateStorageClass method - empty SVMs list
func TestAWS_CreateStorageClass_EmptySVMsList(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	mockClient := mockConfClients.NewMockConfiguratorClientInterface(mockCtrl)

	aws := &AWS{
		AwsConfig: AwsConfig{
			StorageDriverName: testStorageDriverName,
			SVMs:              []SVM{}, // Empty SVMs list
		},
		ConfClient:       mockClient,
		TBCNamePrefix:    testFSxConfiguratorName,
		TridentNamespace: testTridentNamespace,
	}

	err := aws.CreateStorageClass()

	assert.NoError(t, err)
}

// Test Create method - SVM with empty protocols
func TestAWS_Create_SVMEmptyProtocols(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	mockClient := mockConfClients.NewMockConfiguratorClientInterface(mockCtrl)

	aws := &AWS{
		AwsConfig: AwsConfig{
			StorageDriverName: testStorageDriverName,
			SVMs: []SVM{
				{
					FsxnID:        testFsxnID,
					Protocols:     []string{}, // Empty protocols
					ManagementLIF: testManagementLIF,
					SecretARNName: testSecretARN,
				},
			},
		},
		ConfClient:       mockClient,
		TBCNamePrefix:    testFSxConfiguratorName,
		TridentNamespace: testTridentNamespace,
	}

	backends, err := aws.Create()

	assert.NoError(t, err)
	assert.Len(t, backends, testEmptyListSize)
}

// Test CreateStorageClass method - SVM with empty protocols
func TestAWS_CreateStorageClass_SVMEmptyProtocols(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	mockClient := mockConfClients.NewMockConfiguratorClientInterface(mockCtrl)

	aws := &AWS{
		AwsConfig: AwsConfig{
			StorageDriverName: testStorageDriverName,
			SVMs: []SVM{
				{
					FsxnID:    testFsxnID,
					Protocols: []string{}, // Empty protocols
				},
			},
		},
		ConfClient:       mockClient,
		TBCNamePrefix:    testFSxConfiguratorName,
		TridentNamespace: testTridentNamespace,
	}

	err := aws.CreateStorageClass()

	assert.NoError(t, err)
}

// Test getAWSSecretName with edge cases
func TestGetAWSSecretName_EdgeCases(t *testing.T) {
	tests := []struct {
		name     string
		svmName  string
		expected string
	}{
		{
			name:     "empty string",
			svmName:  "",
			expected: testBackendPrefix,
		},
		{
			name:     "already has trident prefix",
			svmName:  testBackendPrefix + "already-prefixed",
			expected: testBackendPrefix + "already-prefixed",
		},
		{
			name:     "no trident prefix",
			svmName:  "no-prefix",
			expected: testBackendPrefix + "no-prefix",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := getAWSSecretName(tt.svmName)
			assert.Equal(t, tt.expected, result)
		})
	}
}

// Test CreateStorageClass when SCManagedTConf is true (should return early without creating)
func TestAWS_CreateStorageClass_SCManagedTConf(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	mockClient := mockConfClients.NewMockConfiguratorClientInterface(mockCtrl)

	aws := &AWS{
		AwsConfig: AwsConfig{
			StorageDriverName: testStorageDriverName,
			SVMs: []SVM{
				{
					FsxnID:    testFsxnID,
					Protocols: []string{sa.NFS},
				},
			},
		},
		ConfClient:       mockClient,
		TBCNamePrefix:    testFSxConfiguratorName,
		TridentNamespace: testTridentNamespace,
		SCManagedTConf:   true, // This should cause early return
	}

	// No mock expectations - CreateOrPatchObject should NOT be called

	err := aws.CreateStorageClass()

	assert.NoError(t, err)
}

// Test NewFSxNInstance with scManagedTconf=true and credentialsName
func TestNewFSxNInstance_SCManagedTConf(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	mockClient := mockConfClients.NewMockConfiguratorClientInterface(mockCtrl)

	torcCR := getTestTorcCR()

	// Create config with credentialsName
	awsConfig := map[string]interface{}{
		"storageDriverName": testStorageDriverName,
		"credentialsName":   testSecretARN,
		"svms": []map[string]interface{}{
			{
				"fsxnID":    testFsxnID,
				"protocols": []string{sa.NFS},
			},
		},
	}
	configBytes, _ := json.Marshal(awsConfig)

	tconfCR := &operatorV1.TridentConfigurator{
		ObjectMeta: metav1.ObjectMeta{
			Name: testFSxConfiguratorName,
		},
		Spec: operatorV1.TridentConfiguratorSpec{
			RawExtension: runtime.RawExtension{
				Raw: configBytes,
			},
		},
	}

	aws, err := NewFSxNInstance(torcCR, tconfCR, mockClient, true)

	assert.NoError(t, err)
	assert.NotNil(t, aws)
	assert.True(t, aws.SCManagedTConf)
	assert.Equal(t, testSecretARN, aws.SecretARNName)
}

// Test NewFSxNInstance with scManagedTconf=true but no credentialsName
func TestNewFSxNInstance_SCManagedTConf_NoCredentials(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	mockClient := mockConfClients.NewMockConfiguratorClientInterface(mockCtrl)

	torcCR := getTestTorcCR()

	// Create config without credentialsName
	awsConfig := map[string]interface{}{
		"storageDriverName": testStorageDriverName,
		"svms": []map[string]interface{}{
			{
				"fsxnID":    testFsxnID,
				"protocols": []string{sa.NFS},
			},
		},
	}
	configBytes, _ := json.Marshal(awsConfig)

	tconfCR := &operatorV1.TridentConfigurator{
		ObjectMeta: metav1.ObjectMeta{
			Name: testFSxConfiguratorName,
		},
		Spec: operatorV1.TridentConfiguratorSpec{
			RawExtension: runtime.RawExtension{
				Raw: configBytes,
			},
		},
	}

	aws, err := NewFSxNInstance(torcCR, tconfCR, mockClient, true)

	assert.NoError(t, err)
	assert.NotNil(t, aws)
	assert.True(t, aws.SCManagedTConf)
	assert.Empty(t, aws.SecretARNName) // Should be empty since no credentialsName
}

// Test Create with SCManagedTConf=true
func TestAWS_Create_SCManagedTConf(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	mockClient := mockConfClients.NewMockConfiguratorClientInterface(mockCtrl)

	tconfSpec := map[string]interface{}{
		"storageDriverName": testStorageDriverName,
		"useREST":           true,
		"storagePrefix":     "test-prefix",
	}

	aws := &AWS{
		AwsConfig: AwsConfig{
			StorageDriverName: testStorageDriverName,
			SVMs: []SVM{
				{
					FsxnID:        testFsxnID,
					Protocols:     []string{sa.NFS},
					ManagementLIF: testManagementLIF,
					SecretARNName: testSecretARN,
					SvmName:       testSvmName,
				},
			},
		},
		ConfClient:       mockClient,
		TBCNamePrefix:    testFSxConfiguratorName,
		TridentNamespace: testTridentNamespace,
		SCManagedTConf:   true,
		TConfSpec:        tconfSpec,
	}

	// Mock backend creation - SC-managed uses different naming pattern
	expectedBackendName := testBackendPrefix + testFSxConfiguratorName + "-" + testFsxnID + "-nfs"
	mockClient.EXPECT().CreateOrPatchObject(gomock.Any(), expectedBackendName, testTridentNamespace, gomock.Any()).Return(nil)

	backends, err := aws.Create()

	assert.NoError(t, err)
	assert.Len(t, backends, 1)
	assert.Contains(t, backends, expectedBackendName)
}

const (
	fakeAWSFSxTarget     = "AWSSimbaAPIService_v20180301."
	fakeAWSSecretsTarget = "secretsmanager."
	testAutoSvmName      = "trident-" + testFsxnID
)

// fakeAWSHandler answers one AWS JSON 1.1 operation. It receives the decoded
// request body and the 1-based call count of that operation.
type fakeAWSHandler func(body map[string]any, call int) (status int, response any)

// fakeAWS is an httptest stand-in for the FSx and Secrets Manager endpoints,
// keyed on the operation named in the X-Amz-Target header.
type fakeAWS struct {
	t        *testing.T
	mu       sync.Mutex
	handlers map[string]fakeAWSHandler
	calls    map[string]int
}

// newFakeAWS starts the fake and points the AWS SDK at it for the rest of the
// test. Static credentials and empty shared config files keep the SDK from
// consulting the host.
func newFakeAWS(t *testing.T) *fakeAWS {
	t.Helper()
	f := &fakeAWS{t: t, handlers: map[string]fakeAWSHandler{}, calls: map[string]int{}}
	server := httptest.NewServer(http.HandlerFunc(f.route))
	t.Cleanup(server.Close)

	emptyFile := t.TempDir() + "/empty"
	require.NoError(t, os.WriteFile(emptyFile, nil, 0o600), "the empty AWS config file must be written")
	t.Setenv(AWSRegion, testAWSRegion)
	t.Setenv("AWS_ENDPOINT_URL", server.URL)
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIDEXAMPLE")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "secret")
	t.Setenv("AWS_CONFIG_FILE", emptyFile)
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", emptyFile)
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	t.Setenv("AWS_MAX_ATTEMPTS", "1")
	return f
}

func (f *fakeAWS) handle(op string, h fakeAWSHandler) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.handlers[op] = h
}

func (f *fakeAWS) callCount(op string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[op]
}

func (f *fakeAWS) route(w http.ResponseWriter, r *http.Request) {
	op := r.Header.Get("X-Amz-Target")
	op = strings.TrimPrefix(strings.TrimPrefix(op, fakeAWSFSxTarget), fakeAWSSecretsTarget)

	f.mu.Lock()
	handler, ok := f.handlers[op]
	f.calls[op]++
	call := f.calls[op]
	f.mu.Unlock()

	body := map[string]any{}
	raw, err := io.ReadAll(r.Body)
	if !assert.NoError(f.t, err, "the fake AWS endpoint must be able to read the request body") {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err = json.Unmarshal(raw, &body); !assert.NoError(f.t, err, "an AWS JSON request body must decode") {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	status, response := http.StatusBadRequest, any(map[string]string{
		"__type": "UnhandledOperation", "message": "unexpected operation " + op,
	})
	if ok {
		status, response = handler(body, call)
	} else {
		f.t.Errorf("unexpected AWS operation %q", op)
	}
	w.Header().Set("Content-Type", "application/x-amz-json-1.1")
	w.WriteHeader(status)
	assert.NoError(f.t, json.NewEncoder(w).Encode(response), "the fake AWS endpoint must encode its response")
}

func awsOK(response any) fakeAWSHandler {
	return func(map[string]any, int) (int, any) { return http.StatusOK, response }
}

func awsFail(errType string) fakeAWSHandler {
	return func(map[string]any, int) (int, any) {
		return http.StatusBadRequest, map[string]string{"__type": errType, "message": errType}
	}
}

func fsxFilesystem() map[string]any {
	return map[string]any{"FileSystems": []map[string]any{{"FileSystemId": testFsxnID, "FileSystemType": "ONTAP"}}}
}

func fsxSVMs(names ...string) map[string]any {
	svms := []map[string]any{}
	for _, name := range names {
		svms = append(svms, map[string]any{
			"Name":         name,
			"FileSystemId": testFsxnID,
			"Lifecycle":    SvmStateCreated,
			"Endpoints": map[string]any{
				"Management": map[string]any{"IpAddresses": []string{testManagementLIF}},
			},
		})
	}
	return map[string]any{"StorageVirtualMachines": svms}
}

func secretValue(name string) map[string]any {
	return map[string]any{
		"ARN":          testSecretARN,
		"Name":         name,
		"SecretString": `{"username":"vsadmin","password":"pw"}`,
	}
}

// expectFSxNCleanup expects the cleanup of the NFS storage class, backend and (when no backends remain)
// snapshot class that Validate runs when the filesystem is gone. deleteErr is returned by every delete and
// listErr by the backend listing; a listing error skips the snapshot class delete.
func expectFSxNCleanup(conf *mockConfClients.MockConfiguratorClientInterface, deleteErr, listErr error) {
	conf.EXPECT().DeleteObject(confClients.OStorageClass, getFSxNStorageClassName(testFsxnID, sa.NFS),
		testTridentNamespace).Return(deleteErr).Times(1)
	conf.EXPECT().DeleteObject(confClients.OBackend, getFSxNBackendName(&AWS{}, testFsxnID, sa.NFS),
		testTridentNamespace).Return(deleteErr).Times(1)
	if listErr != nil {
		conf.EXPECT().ListObjects(confClients.OBackend, "").Return(nil, listErr).Times(1)
		return
	}
	conf.EXPECT().ListObjects(confClients.OBackend, "").Return(&tridentV1.TridentBackendList{}, nil).Times(1)
	conf.EXPECT().DeleteObject(confClients.OSnapshotClass, NetAppSnapshotClassName, "").Return(deleteErr).Times(1)
}

// expectDeleteSecret answers DeleteSecret for the auto-backend secret, asserting the secret it is asked to delete.
func expectDeleteSecret(t *testing.T, f *fakeAWS, status int, response any) {
	f.handle("DeleteSecret", func(body map[string]any, _ int) (int, any) {
		assert.Equal(t, getAWSSecretName(testAutoSvmName), body["SecretId"],
			"the cleanup must delete the auto-backend SVM's secret")
		return status, response
	})
}

// TestAWS_Validate_AutoBackendSetup pins how Validate resolves the FSxN filesystem, secret and SVM against AWS:
// existing objects are reused, missing ones are created, a missing filesystem cleans up the related objects,
// and every AWS failure is reported.
func TestAWS_Validate_AutoBackendSetup(t *testing.T) {
	errContains := func(fragment string) assert.ErrorAssertionFunc {
		return func(t assert.TestingT, err error, msgAndArgs ...any) bool {
			return assert.ErrorContains(t, err, fragment, msgAndArgs...)
		}
	}

	tests := []struct {
		name              string
		scManaged         bool
		svmName           string
		setup             func(t *testing.T, f *fakeAWS, conf *mockConfClients.MockConfiguratorClientInterface)
		assertErr         assert.ErrorAssertionFunc
		wantSvmName       string
		wantSecretARN     string
		wantCreatedSVM    bool
		wantDeleteSecrets int
	}{
		{
			name: "existing secret and SVM are reused",
			setup: func(t *testing.T, f *fakeAWS, _ *mockConfClients.MockConfiguratorClientInterface) {
				f.handle("DescribeFileSystems", awsOK(fsxFilesystem()))
				f.handle("GetSecretValue", func(body map[string]any, _ int) (int, any) {
					assert.Equal(t, testAutoSvmName, body["SecretId"], "the secret must be looked up by SVM name")
					return http.StatusOK, secretValue(testAutoSvmName)
				})
				f.handle("DescribeStorageVirtualMachines", awsOK(fsxSVMs("other-svm", testAutoSvmName)))
			},
			assertErr:     assert.NoError,
			wantSvmName:   testAutoSvmName,
			wantSecretARN: testSecretARN,
		},
		{
			name: "secret and SVM are created when missing",
			setup: func(t *testing.T, f *fakeAWS, _ *mockConfClients.MockConfiguratorClientInterface) {
				f.handle("DescribeFileSystems", awsOK(fsxFilesystem()))
				// The lookup by name misses; the later lookup by ARN during SVM creation hits.
				f.handle("GetSecretValue", func(body map[string]any, _ int) (int, any) {
					if body["SecretId"] == testSecretARN {
						return http.StatusOK, secretValue(testAutoSvmName)
					}
					return http.StatusBadRequest, map[string]string{"__type": "ResourceNotFoundException"}
				})
				f.handle("CreateSecret", func(body map[string]any, _ int) (int, any) {
					assert.Equal(t, testAutoSvmName, body["Name"], "the secret must be named after the SVM")
					return http.StatusOK, map[string]any{"ARN": testSecretARN, "Name": testAutoSvmName}
				})
				f.handle("DescribeStorageVirtualMachines", func(_ map[string]any, call int) (int, any) {
					if call == 1 {
						return http.StatusOK, fsxSVMs()
					}
					return http.StatusOK, fsxSVMs(testAutoSvmName)
				})
				f.handle("CreateStorageVirtualMachine", func(body map[string]any, _ int) (int, any) {
					assert.Equal(t, testAutoSvmName, body["Name"], "the SVM must get the auto-backend name")
					assert.Equal(t, "pw", body["SvmAdminPassword"], "the SVM password must come from the secret")
					return http.StatusOK, map[string]any{"StorageVirtualMachine": map[string]any{
						"Name": testAutoSvmName, "FileSystemId": testFsxnID, "Lifecycle": "CREATING",
					}}
				})
			},
			assertErr:      assert.NoError,
			wantSvmName:    testAutoSvmName,
			wantSecretARN:  testSecretARN,
			wantCreatedSVM: true,
		},
		{
			name: "missing filesystem cleans up related objects",
			setup: func(t *testing.T, f *fakeAWS, conf *mockConfClients.MockConfiguratorClientInterface) {
				f.handle("DescribeFileSystems", awsOK(map[string]any{"FileSystems": []any{}}))
				expectDeleteSecret(t, f, http.StatusOK, map[string]any{})
				expectFSxNCleanup(conf, nil, nil)
			},
			assertErr:         errContains("error occurred while getting fsxn id"),
			wantDeleteSecrets: 1,
		},
		{
			name: "filesystem lookup rejected by AWS cleans up related objects",
			setup: func(t *testing.T, f *fakeAWS, conf *mockConfClients.MockConfiguratorClientInterface) {
				f.handle("DescribeFileSystems", awsFail("BadRequest"))
				expectDeleteSecret(t, f, http.StatusBadRequest,
					map[string]string{"__type": "ResourceNotFoundException", "message": "gone"})
				expectFSxNCleanup(conf, fmt.Errorf("gone"), fmt.Errorf("list failed"))
			},
			assertErr:         errContains("error occurred while getting fsxn id"),
			wantDeleteSecrets: 1,
		},
		{
			name: "secret creation fails",
			setup: func(_ *testing.T, f *fakeAWS, _ *mockConfClients.MockConfiguratorClientInterface) {
				f.handle("DescribeFileSystems", awsOK(fsxFilesystem()))
				f.handle("GetSecretValue", awsFail("ResourceNotFoundException"))
				f.handle("CreateSecret", awsFail("AccessDeniedException"))
			},
			assertErr: errContains("error occurred while creating secret"),
		},
		{
			name: "SVM listing fails",
			setup: func(_ *testing.T, f *fakeAWS, _ *mockConfClients.MockConfiguratorClientInterface) {
				f.handle("DescribeFileSystems", awsOK(fsxFilesystem()))
				f.handle("GetSecretValue", awsOK(secretValue(testAutoSvmName)))
				f.handle("DescribeStorageVirtualMachines", awsFail("BadRequest"))
			},
			assertErr: errContains("error occurred while getting SVMs"),
		},
		{
			name: "SVM creation fails",
			setup: func(_ *testing.T, f *fakeAWS, _ *mockConfClients.MockConfiguratorClientInterface) {
				f.handle("DescribeFileSystems", awsOK(fsxFilesystem()))
				f.handle("GetSecretValue", awsOK(secretValue(testAutoSvmName)))
				f.handle("DescribeStorageVirtualMachines", awsOK(fsxSVMs()))
				f.handle("CreateStorageVirtualMachine", awsFail("BadRequest"))
			},
			assertErr: errContains("error occurred while creating SVM"),
		},
		{
			name:      "SC-managed config picks the first SVM",
			scManaged: true,
			setup: func(_ *testing.T, f *fakeAWS, _ *mockConfClients.MockConfiguratorClientInterface) {
				f.handle("DescribeFileSystems", awsOK(fsxFilesystem()))
				f.handle("DescribeStorageVirtualMachines", awsOK(fsxSVMs("first-svm", "second-svm")))
			},
			assertErr:     assert.NoError,
			wantSvmName:   "first-svm",
			wantSecretARN: testSecretName,
		},
		{
			name:      "SC-managed config matches the named SVM",
			scManaged: true,
			svmName:   "second-svm",
			setup: func(_ *testing.T, f *fakeAWS, _ *mockConfClients.MockConfiguratorClientInterface) {
				f.handle("DescribeFileSystems", awsOK(fsxFilesystem()))
				f.handle("DescribeStorageVirtualMachines", awsOK(fsxSVMs("first-svm", "second-svm")))
			},
			assertErr:     assert.NoError,
			wantSvmName:   "second-svm",
			wantSecretARN: testSecretName,
		},
		{
			name:      "SC-managed config with an unknown SVM",
			scManaged: true,
			svmName:   testSvmName,
			setup: func(_ *testing.T, f *fakeAWS, _ *mockConfClients.MockConfiguratorClientInterface) {
				f.handle("DescribeFileSystems", awsOK(fsxFilesystem()))
				f.handle("DescribeStorageVirtualMachines", awsOK(fsxSVMs("first-svm")))
			},
			assertErr: errContains(`specified SVM "test-svm" not found`),
		},
		{
			name:      "SC-managed config on a filesystem without SVMs",
			scManaged: true,
			setup: func(_ *testing.T, f *fakeAWS, _ *mockConfClients.MockConfiguratorClientInterface) {
				f.handle("DescribeFileSystems", awsOK(fsxFilesystem()))
				f.handle("DescribeStorageVirtualMachines", awsOK(fsxSVMs()))
			},
			assertErr: errContains("no SVMs available on filesystem"),
		},
		{
			name:      "SC-managed SVM listing fails",
			scManaged: true,
			setup: func(_ *testing.T, f *fakeAWS, _ *mockConfClients.MockConfiguratorClientInterface) {
				f.handle("DescribeFileSystems", awsOK(fsxFilesystem()))
				f.handle("DescribeStorageVirtualMachines", awsFail("BadRequest"))
			},
			assertErr: errContains("error occurred while getting SVMs"),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mockCtrl := gomock.NewController(t)
			mockClient := mockConfClients.NewMockConfiguratorClientInterface(mockCtrl)
			fake := newFakeAWS(t)
			tc.setup(t, fake, mockClient)

			aws := &AWS{
				AwsConfig: AwsConfig{
					StorageDriverName: testStorageDriverName,
					SVMs:              []SVM{{FsxnID: testFsxnID, Protocols: []string{sa.NFS}, SvmName: tc.svmName}},
				},
				ConfClient:       mockClient,
				TBCNamePrefix:    testFSxConfiguratorName,
				TridentNamespace: testTridentNamespace,
				SCManagedTConf:   tc.scManaged,
				SecretARNName:    testSecretName,
			}

			err := aws.Validate()
			assert.Equal(t, tc.wantDeleteSecrets, fake.callCount("DeleteSecret"),
				"only a filesystem cleanup may delete the auto-backend secret")
			if !tc.assertErr(t, err, "the AWS responses must decide the Validate outcome") || err != nil {
				return
			}
			assert.Equal(t, tc.wantSvmName, aws.SVMs[0].SvmName, "Validate must record the resolved SVM name")
			assert.Equal(t, testManagementLIF, aws.SVMs[0].ManagementLIF, "Validate must record the SVM's LIF")
			assert.Equal(t, tc.wantSecretARN, aws.SVMs[0].SecretARNName, "Validate must record the secret ARN")
			assert.Equal(t, tc.wantCreatedSVM, fake.callCount("CreateStorageVirtualMachine") == 1,
				"an SVM must be created only when none matches")
			if tc.scManaged {
				assert.Zero(t, fake.callCount("GetSecretValue"), "an SC-managed config must not touch secrets")
			}
		})
	}
}
