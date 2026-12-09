// Copyright 2021 NetApp, Inc. All Rights Reserved.

package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	netapp "github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/netapp/armnetapp/v10"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/cloud-provider-azure/pkg/azclient"

	"github.com/netapp/trident/storage"
	"github.com/netapp/trident/utils/errors"
)

func TestAzureError_WithoutDetails(t *testing.T) {
	err := &AzureError{
		AzError: struct {
			Code    string `json:"code"`
			Message string `json:"message"`
			Details []struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"details"`
		}{
			Code:    "BadRequest",
			Message: "Failed to create volume as capacity pool is too small",
		},
	}

	result := err.Error()

	assert.Equal(t, "BadRequest: Failed to create volume as capacity pool is too small", result)
}

func TestAzureError_WithDetails(t *testing.T) {
	err := &AzureError{
		AzError: struct {
			Code    string `json:"code"`
			Message string `json:"message"`
			Details []struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"details"`
		}{
			Code:    "BadRequest",
			Message: "Failed to create volume as capacity pool is too small",
			Details: []struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			}([]struct {
				Code    string
				Message string
			}{
				{"PoolSizeTooSmall", "Failed to create volume as capacity pool is too small"},
				{"FakeMockError", "Fake mock error"},
			}),
		},
	}

	result := err.Error()

	assert.Equal(t, "PoolSizeTooSmall: Failed to create volume as capacity pool is too small; FakeMockError: Fake mock error", result)
}

func TestVolumePollerCache_Put_NilKey(t *testing.T) {
	pollCache := AzurePollerResponseCache{}

	err := pollCache.Put(nil, &PollerVolumeCreateResponse{})

	assert.NotNil(t, err, "expected error, got nil")
}

func TestVolumePollerCache_Put(t *testing.T) {
	key := PollerKey{
		ID:        "mock-id",
		Operation: Create,
	}

	pollCache := AzurePollerResponseCache{}

	err := pollCache.Put(&key, &PollerVolumeCreateResponse{})

	assert.Nil(t, err, "expected nil, got error")
}

func TestVolumePollerCache_Get_KeyExists(t *testing.T) {
	key := PollerKey{
		ID:        "mock-id",
		Operation: Create,
	}

	pollCache := AzurePollerResponseCache{}
	pollCache.Put(&key, &PollerVolumeCreateResponse{})

	resp, ok := pollCache.Get(key)

	assert.True(t, ok, "expected true, got false")
	assert.NotNil(t, resp, "expected a value, got nil")
}

func TestVolumePollerCache_Get_KeyNotExists(t *testing.T) {
	keyToFind := PollerKey{
		ID:        "mock-id",
		Operation: Create,
	}

	// Case: Empty cache
	pollCache := AzurePollerResponseCache{}

	resp, ok := pollCache.Get(keyToFind)

	assert.False(t, ok, "expected false, got true")
	assert.Nil(t, resp, "expected nil, got a value")

	// Case: Key not present
	pollCache.Put(&PollerKey{
		ID:        "random-key",
		Operation: Create,
	}, &PollerVolumeCreateResponse{})

	resp, ok = pollCache.Get(keyToFind)

	assert.False(t, ok, "expected false, got true")
	assert.Nil(t, resp, "expected nil, got a value")
}

func TestVolumePollerCache_Delete(t *testing.T) {
	key := PollerKey{
		ID:        "mock-id",
		Operation: Create,
	}

	var value PollerResponse
	value = &PollerVolumeCreateResponse{}

	pollCache := AzurePollerResponseCache{}
	pollCache.Put(&key, value)

	pollCache.Delete(key)
}

func TestCreateVirtualNetworkID(t *testing.T) {
	actual := CreateVirtualNetworkID("mySubscription", "myResourceGroup", "myVnet")

	expected := "/subscriptions/mySubscription/resourceGroups/myResourceGroup/providers/Microsoft.Network/virtualNetworks/myVnet"

	assert.Equal(t, expected, actual, "virtual network IDs not equal")
}

func TestCreateVirtualNetworkFullName(t *testing.T) {
	actual := CreateVirtualNetworkFullName("myResourceGroup", "myVirtualNetwork")

	expected := "myResourceGroup/myVirtualNetwork"

	assert.Equal(t, expected, actual, "virtual network full names not equal")
}

func TestCreateSubnetID(t *testing.T) {
	actual := CreateSubnetID("mySubscription", "mySubscription", "myVnet", "mySubnet")

	expected := "/subscriptions/mySubscription/resourceGroups/mySubscription/providers/Microsoft.Network/virtualNetworks/myVnet/subnets/mySubnet"

	assert.Equal(t, expected, actual, "subnet IDs not equal")
}

func TestCreateSubnetFullName(t *testing.T) {
	actual := CreateSubnetFullName("myResourceGroup", "myVirtualNetwork", "mySubnet")

	expected := "myResourceGroup/myVirtualNetwork/mySubnet"

	assert.Equal(t, expected, actual, "subnet full names not equal")
}

func TestParseSubnetID(t *testing.T) {
	subscriptionID, resourceGroup, provider, virtualNetwork, subnet, err := ParseSubnetID(
		"/subscriptions/mySubscription/resourceGroups/myResourceGroup/providers/Microsoft.Network/virtualNetworks/myVirtualNetwork/subnets/mySubnet")

	assert.Equal(t, "mySubscription", subscriptionID, "subscriptionID not correct")
	assert.Equal(t, "myResourceGroup", resourceGroup, "resourceGroup not correct")
	assert.Equal(t, "Microsoft.Network", provider, "provider not correct")
	assert.Equal(t, "myVirtualNetwork", virtualNetwork, "virtualNetwork not correct")
	assert.Equal(t, "mySubnet", subnet, "subnet not correct")
	assert.NoError(t, err, "error is not nil")
}

func TestParseSubnetIDNegative(t *testing.T) {
	tests := []struct {
		description string
		input       string
	}{
		{
			"no subscriptions key",
			"/subscription/mySubscription/resourceGroups/myResourceGroup/providers/Microsoft.Network/virtualNetworks/myVirtualNetwork/subnets/mySubnet",
		},
		{
			"no subscriptions value",
			"/subscriptions/resourceGroups/myResourceGroup/providers/Microsoft.Network/virtualNetworks/myVirtualNetwork/subnets/mySubnet",
		},
		{
			"no resource groups key",
			"/subscriptions/mySubscription/resourceGroup/myResourceGroup/providers/Microsoft.Network/virtualNetworks/myVirtualNetwork/subnets/mySubnet",
		},
		{
			"no resource groups value",
			"/subscriptions/mySubscription/resourceGroups/providers/Microsoft.Network/virtualNetworks/myVirtualNetwork/subnets/mySubnet",
		},
		{
			"no providers key",
			"/subscriptions/mySubscription/resourceGroups/myResourceGroup/provider/Microsoft.Network/virtualNetworks/myVirtualNetwork/subnets/mySubnet",
		},
		{
			"no providers value",
			"/subscriptions/mySubscription/resourceGroups/myResourceGroup/providers/virtualNetworks/myVirtualNetwork/subnets/mySubnet",
		},
		{
			"no virtual networks key",
			"/subscriptions/mySubscription/resourceGroups/myResourceGroup/providers/Microsoft.Network/myVirtualNetwork/subnets/mySubnet",
		},
		{
			"no virtual networks value",
			"/subscriptions/mySubscription/resourceGroups/myResourceGroup/providers/Microsoft.Network/virtualNetworks/subnets/mySubnet",
		},
		{
			"no subnets key",
			"/subscriptions/mySubscription/resourceGroups/myResourceGroup/providers/Microsoft.Network/virtualNetworks/myVirtualNetwork/mySubnet",
		},
		{
			"no subnets value",
			"/subscriptions/mySubscription/resourceGroups/myResourceGroup/providers/Microsoft.Network/virtualNetworks/myVirtualNetwork/subnets",
		},
	}

	for _, test := range tests {

		_, _, _, _, _, err := ParseSubnetID(test.input)
		assert.Error(t, err, test.description)
	}
}

func TestCreateNetappAccountID(t *testing.T) {
	actual := CreateNetappAccountID("mySubscription", "myResourceGroup", "myNetappAccount")

	expected := "/subscriptions/mySubscription/resourceGroups/myResourceGroup/providers/Microsoft.NetApp/netAppAccounts/myNetappAccount"

	assert.Equal(t, expected, actual, "netapp account IDs not equal")
}

func TestCreateNetappAccountFullName(t *testing.T) {
	actual := CreateNetappAccountFullName("myResourceGroup", "myNetappAccount")

	expected := "myResourceGroup/myNetappAccount"

	assert.Equal(t, expected, actual, "netapp account full names not equal")
}

func TestParseCapacityPoolID(t *testing.T) {
	subscriptionID, resourceGroup, provider, netappAccount, capacityPool, err := ParseCapacityPoolID(
		"/subscriptions/mySubscription/resourceGroups/myResourceGroup/providers/Microsoft.NetApp/netAppAccounts/myNetappAccount/capacityPools/myCapacityPool")

	assert.Equal(t, "mySubscription", subscriptionID, "subscriptionID not correct")
	assert.Equal(t, "myResourceGroup", resourceGroup, "resourceGroup not correct")
	assert.Equal(t, "Microsoft.NetApp", provider, "provider not correct")
	assert.Equal(t, "myNetappAccount", netappAccount, "netappAccount not correct")
	assert.Equal(t, "myCapacityPool", capacityPool, "capacityPool not correct")
	assert.NoError(t, err, "error is not nil")
}

func TestParseCapacityPoolIDNegative(t *testing.T) {
	tests := []struct {
		description string
		input       string
	}{
		{
			"no subscriptions key",
			"/subscription/mySubscription/resourceGroups/myResourceGroup/providers/Microsoft.NetApp/netAppAccounts/myNetappAccount/capacityPools/myCapacityPool",
		},
		{
			"no subscriptions value",
			"/subscriptions/resourceGroups/myResourceGroup/providers/Microsoft.NetApp/netAppAccounts/myNetappAccount/capacityPools/myCapacityPool",
		},
		{
			"no resource groups key",
			"/subscriptions/mySubscription/resourceGroup/myResourceGroup/providers/Microsoft.NetApp/netAppAccounts/myNetappAccount/capacityPools/myCapacityPool",
		},
		{
			"no resource groups value",
			"/subscriptions/mySubscription/resourceGroups/providers/Microsoft.NetApp/netAppAccounts/myNetappAccount/capacityPools/myCapacityPool",
		},
		{
			"no providers key",
			"/subscriptions/mySubscription/resourceGroups/myResourceGroup/provider/Microsoft.NetApp/netAppAccounts/myNetappAccount/capacityPools/myCapacityPool",
		},
		{
			"no providers value",
			"/subscriptions/mySubscription/resourceGroups/myResourceGroup/providers/netAppAccounts/myNetappAccount/capacityPools/myCapacityPool",
		},
		{
			"no netapp accounts key",
			"/subscriptions/mySubscription/resourceGroups/myResourceGroup/providers/Microsoft.NetApp/myNetappAccount/capacityPools/myCapacityPool",
		},
		{
			"no netapp accounts value",
			"/subscriptions/mySubscription/resourceGroups/myResourceGroup/providers/Microsoft.NetApp/netAppAccounts/capacityPools/myCapacityPool",
		},
		{
			"no capacity pools key",
			"/subscriptions/mySubscription/resourceGroups/myResourceGroup/providers/Microsoft.NetApp/netAppAccounts/myNetappAccount/myCapacityPool",
		},
		{
			"no capacity pools value",
			"/subscriptions/mySubscription/resourceGroups/myResourceGroup/providers/Microsoft.NetApp/netAppAccounts/myNetappAccount/capacityPools",
		},
	}

	for _, test := range tests {

		_, _, _, _, _, err := ParseCapacityPoolID(test.input)
		assert.Error(t, err, test.description)
	}
}

func TestCreateCapacityPoolFullName(t *testing.T) {
	actual := CreateCapacityPoolFullName("myResourceGroup", "myNetappAccount", "myCapacityPool")

	expected := "myResourceGroup/myNetappAccount/myCapacityPool"

	assert.Equal(t, expected, actual, "capacity pool full names not equal")
}

func TestCreateVolumeID(t *testing.T) {
	actual := CreateVolumeID("mySubscription", "myResourceGroup", "myNetappAccount", "myCapacityPool", "myVolume")

	expected := "/subscriptions/mySubscription/resourceGroups/myResourceGroup/providers/Microsoft.NetApp/netAppAccounts/myNetappAccount/capacityPools/myCapacityPool/volumes/myVolume"

	assert.Equal(t, expected, actual, "volume IDs not equal")
}

func TestCreateVolumeFullName(t *testing.T) {
	actual := CreateVolumeFullName("myResourceGroup", "myNetappAccount", "myCapacityPool", "myVolume")

	expected := "myResourceGroup/myNetappAccount/myCapacityPool/myVolume"

	assert.Equal(t, expected, actual, "volume full names not equal")
}

func TestParseVolumeID(t *testing.T) {
	subscriptionID, resourceGroup, provider, netappAccount, capacityPool, volume, err := ParseVolumeID(
		"/subscriptions/mySubscription/resourceGroups/myResourceGroup/providers/Microsoft.NetApp/netAppAccounts/myNetappAccount/capacityPools/myCapacityPool/volumes/myVolume")

	assert.Equal(t, "mySubscription", subscriptionID, "subscriptionID not correct")
	assert.Equal(t, "myResourceGroup", resourceGroup, "resourceGroup not correct")
	assert.Equal(t, "Microsoft.NetApp", provider, "provider not correct")
	assert.Equal(t, "myNetappAccount", netappAccount, "netappAccount not correct")
	assert.Equal(t, "myCapacityPool", capacityPool, "capacityPool not correct")
	assert.Equal(t, "myVolume", volume, "volume not correct")
	assert.NoError(t, err, "error is not nil")
}

func TestParseVolumeIDNegative(t *testing.T) {
	tests := []struct {
		description string
		input       string
	}{
		{
			"no subscriptions key",
			"/subscription/mySubscription/resourceGroups/myResourceGroup/providers/Microsoft.NetApp/netAppAccounts/myNetappAccount/capacityPools/myCapacityPool/volumes/myVolume",
		},
		{
			"no subscriptions value",
			"/subscriptions/resourceGroups/myResourceGroup/providers/Microsoft.NetApp/netAppAccounts/myNetappAccount/capacityPools/myCapacityPool/volumes/myVolume",
		},
		{
			"no resource groups key",
			"/subscriptions/mySubscription/resourceGroup/myResourceGroup/providers/Microsoft.NetApp/netAppAccounts/myNetappAccount/capacityPools/myCapacityPool/volumes/myVolume",
		},
		{
			"no resource groups value",
			"/subscriptions/mySubscription/resourceGroups/providers/Microsoft.NetApp/netAppAccounts/myNetappAccount/capacityPools/myCapacityPool/volumes/myVolume",
		},
		{
			"no providers key",
			"/subscriptions/mySubscription/resourceGroups/myResourceGroup/provider/Microsoft.NetApp/netAppAccounts/myNetappAccount/capacityPools/myCapacityPool/volumes/myVolume",
		},
		{
			"no providers value",
			"/subscriptions/mySubscription/resourceGroups/myResourceGroup/providers/netAppAccounts/myNetappAccount/capacityPools/myCapacityPool/volumes/myVolume",
		},
		{
			"no accounts key",
			"/subscriptions/mySubscription/resourceGroups/myResourceGroup/providers/Microsoft.NetApp/myNetappAccount/capacityPools/myCapacityPool/volumes/myVolume",
		},
		{
			"no accounts value",
			"/subscriptions/mySubscription/resourceGroups/myResourceGroup/providers/Microsoft.NetApp/netAppAccounts/capacityPools/myCapacityPool/volumes/myVolume",
		},
		{
			"no capacity pools key",
			"/subscriptions/mySubscription/resourceGroups/myResourceGroup/providers/Microsoft.NetApp/netAppAccounts/myNetappAccount/myCapacityPool/volumes/myVolume",
		},
		{
			"no capacity pools value",
			"/subscriptions/mySubscription/resourceGroups/myResourceGroup/providers/Microsoft.NetApp/netAppAccounts/myNetappAccount/capacityPools/volumes/myVolume",
		},
		{
			"no volumes key",
			"/subscriptions/mySubscription/resourceGroups/myResourceGroup/providers/Microsoft.NetApp/netAppAccounts/myNetappAccount/capacityPools/myCapacityPool/volume/myVolume",
		},
		{
			"no volumes value",
			"/subscriptions/mySubscription/resourceGroups/myResourceGroup/providers/Microsoft.NetApp/netAppAccounts/myNetappAccount/capacityPools/myCapacityPool/volumes",
		},
	}

	for _, test := range tests {

		_, _, _, _, _, _, err := ParseVolumeID(test.input)
		assert.Error(t, err, test.description)
	}
}

func TestParseVolumeName(t *testing.T) {
	resourceGroup, netappAccount, capacityPool, volume, err := ParseVolumeName("myResourceGroup/myNetappAccount/myCapacityPool/myVolume")

	assert.Nil(t, err)
	assert.Equal(t, "myResourceGroup", resourceGroup)
	assert.Equal(t, "myNetappAccount", netappAccount)
	assert.Equal(t, "myCapacityPool", capacityPool)
	assert.Equal(t, "myVolume", volume)
}

func TestParseVolumeNameNegative(t *testing.T) {
	_, _, _, _, err := ParseVolumeName("myVolume")

	assert.NotNil(t, err)
}

func TestCreateSnapshotID(t *testing.T) {
	actual := CreateSnapshotID("mySubscription", "myResourceGroup", "myNetappAccount", "myCapacityPool", "myVolume", "mySnapshot")

	expected := "/subscriptions/mySubscription/resourceGroups/myResourceGroup/providers/Microsoft.NetApp/netAppAccounts/myNetappAccount/capacityPools/myCapacityPool/volumes/myVolume/snapshots/mySnapshot"

	assert.Equal(t, expected, actual, "snapshot IDs not equal")
}

func TestCreateSnapshotFullName(t *testing.T) {
	actual := CreateSnapshotFullName("myResourceGroup", "myNetappAccount", "myCapacityPool", "myVolume", "mySnapshot")

	expected := "myResourceGroup/myNetappAccount/myCapacityPool/myVolume/mySnapshot"

	assert.Equal(t, expected, actual, "snapshot full names not equal")
}

func TestParseSnapshotID(t *testing.T) {
	subscriptionID, resourceGroup, provider, netappAccount, capacityPool, volume, snapshot, err := ParseSnapshotID(
		"/subscriptions/mySubscription/resourceGroups/myResourceGroup/providers/Microsoft.NetApp/netAppAccounts/myNetappAccount/capacityPools/myCapacityPool/volumes/myVolume/snapshots/mySnapshot")

	assert.Equal(t, "mySubscription", subscriptionID, "subscriptionID not correct")
	assert.Equal(t, "myResourceGroup", resourceGroup, "resourceGroup not correct")
	assert.Equal(t, "Microsoft.NetApp", provider, "provider not correct")
	assert.Equal(t, "myNetappAccount", netappAccount, "netappAccount not correct")
	assert.Equal(t, "myCapacityPool", capacityPool, "capacityPool not correct")
	assert.Equal(t, "myVolume", volume, "volume not correct")
	assert.Equal(t, "mySnapshot", snapshot, "snapshot not correct")
	assert.NoError(t, err, "error is not nil")
}

func TestParseSnapshotIDNegative(t *testing.T) {
	tests := []struct {
		description string
		input       string
	}{
		{
			"no subscriptions key",
			"/subscription/mySubscription/resourceGroups/myResourceGroup/providers/Microsoft.NetApp/netAppAccounts/myNetappAccount/capacityPools/myCapacityPool/volumes/myVolume/snapshots/mySnapshot",
		},
		{
			"no subscriptions value",
			"/subscriptions/resourceGroups/myResourceGroup/providers/Microsoft.NetApp/netAppAccounts/myNetappAccount/capacityPools/myCapacityPool/volumes/myVolume/snapshots/mySnapshot",
		},
		{
			"no resource groups key",
			"/subscriptions/mySubscription/resourceGroup/myResourceGroup/providers/Microsoft.NetApp/netAppAccounts/myNetappAccount/capacityPools/myCapacityPool/volumes/myVolume/snapshots/mySnapshot",
		},
		{
			"no resource groups value",
			"/subscriptions/mySubscription/resourceGroups/providers/Microsoft.NetApp/netAppAccounts/myNetappAccount/capacityPools/myCapacityPool/volumes/myVolume/snapshots/mySnapshot",
		},
		{
			"no providers key",
			"/subscriptions/mySubscription/resourceGroups/myResourceGroup/provider/Microsoft.NetApp/netAppAccounts/myNetappAccount/capacityPools/myCapacityPool/volumes/myVolume/snapshots/mySnapshot",
		},
		{
			"no providers value",
			"/subscriptions/mySubscription/resourceGroups/myResourceGroup/providers/netAppAccounts/myNetappAccount/capacityPools/myCapacityPool/volumes/myVolume/snapshots/mySnapshot",
		},
		{
			"no accounts key",
			"/subscriptions/mySubscription/resourceGroups/myResourceGroup/providers/Microsoft.NetApp/myNetappAccount/capacityPools/myCapacityPool/volumes/myVolume/snapshots/mySnapshot",
		},
		{
			"no accounts value",
			"/subscriptions/mySubscription/resourceGroups/myResourceGroup/providers/Microsoft.NetApp/netAppAccounts/capacityPools/myCapacityPool/volumes/myVolume/snapshots/mySnapshot",
		},
		{
			"no capacity pools key",
			"/subscriptions/mySubscription/resourceGroups/myResourceGroup/providers/Microsoft.NetApp/netAppAccounts/myNetappAccount/myCapacityPool/volumes/myVolume/snapshots/mySnapshot",
		},
		{
			"no capacity pools value",
			"/subscriptions/mySubscription/resourceGroups/myResourceGroup/providers/Microsoft.NetApp/netAppAccounts/myNetappAccount/capacityPools/volumes/myVolume/snapshots/mySnapshot",
		},
		{
			"no volumes key",
			"/subscriptions/mySubscription/resourceGroups/myResourceGroup/providers/Microsoft.NetApp/netAppAccounts/myNetappAccount/capacityPools/myCapacityPool/myVolume/snapshot/mySnapshot",
		},
		{
			"no volumes value",
			"/subscriptions/mySubscription/resourceGroups/myResourceGroup/providers/Microsoft.NetApp/netAppAccounts/myNetappAccount/capacityPools/myCapacityPool/volumes/snapshots/mySnapshot",
		},
		{
			"no snapshots key",
			"/subscriptions/mySubscription/resourceGroups/myResourceGroup/providers/Microsoft.NetApp/netAppAccounts/myNetappAccount/capacityPools/myCapacityPool/myVolume/snapshot/mySnapshot",
		},
		{
			"no snapshots value",
			"/subscriptions/mySubscription/resourceGroups/myResourceGroup/providers/Microsoft.NetApp/netAppAccounts/myNetappAccount/capacityPools/myCapacityPool/volumes/snapshots",
		},
	}

	for _, test := range tests {

		_, _, _, _, _, _, _, err := ParseSnapshotID(test.input)
		assert.Error(t, err, test.description)
	}
}

func TestExportPolicyExportImport(t *testing.T) {
	rules := []ExportRule{
		{
			AllowedClients: "10.10.10.0/24",
			Cifs:           false,
			Nfsv3:          true,
			Nfsv41:         false,
			RuleIndex:      1,
			UnixReadOnly:   false,
			UnixReadWrite:  true,
		},
		{
			AllowedClients: "10.10.20.0/24",
			Cifs:           true,
			Nfsv3:          false,
			Nfsv41:         false,
			RuleIndex:      2,
			UnixReadOnly:   true,
			UnixReadWrite:  false,
		},
	}

	policy := &ExportPolicy{
		Rules: rules,
	}

	exportResult := exportPolicyExport(policy)

	assert.Equal(t, 2, len(exportResult.Rules))
	assert.Equal(t, int32(1), *((*exportResult).Rules)[0].RuleIndex)
	assert.Equal(t, "10.10.10.0/24", *((*exportResult).Rules)[0].AllowedClients)
	assert.Equal(t, int32(2), *((*exportResult).Rules)[1].RuleIndex)
	assert.Equal(t, "10.10.20.0/24", *((*exportResult).Rules)[1].AllowedClients)

	importResult := exportPolicyImport(exportResult)

	assert.Equal(t, policy, importResult)
}

func TestIsANFNotFoundError_Nil(t *testing.T) {
	result := IsANFNotFoundError(nil)

	assert.False(t, result, "result should be false")
}

func TestIsANFNotFoundError_NotFound(t *testing.T) {
	err := &azcore.ResponseError{
		RawResponse: &http.Response{
			StatusCode: http.StatusNotFound,
		},
	}

	result := IsANFNotFoundError(err)

	assert.True(t, result, "result should be true")
}

func TestIsANFNotFoundError_OtherAutorestError(t *testing.T) {
	err := &azcore.ResponseError{
		RawResponse: &http.Response{
			StatusCode: http.StatusBadRequest,
		},
	}

	result := IsANFNotFoundError(err)

	assert.False(t, result, "result should be false")
}

func TestIsANFNotFoundError_OtherError(t *testing.T) {
	err := errors.New("failed")

	result := IsANFNotFoundError(err)

	assert.False(t, result, "result should be false")
}

func TestIsANFPoolSizeTooSmallError_Nil(t *testing.T) {
	result, err := IsANFPoolSizeTooSmallError(context.Background(), nil)

	assert.False(t, result, "result should be false")
	assert.Nil(t, err, "err should be nil")
}

func TestIsANFPoolSizeTooSmallError_PoolSizeTooSmall(t *testing.T) {
	body := `
		{
			"error": {
				"code": "BadRequest",
				"message": "Mock PoolSizeTooSmall message",
				"details": [
					{
						"code": "PoolSizeTooSmall",
						"message": "Mock PoolSizeTooSmall message"
					}
				]
			}
		}
	`
	err := &azcore.ResponseError{
		RawResponse: &http.Response{
			StatusCode: http.StatusBadRequest,
			Body:       io.NopCloser(strings.NewReader(body)),
		},
	}

	result, azErr := IsANFPoolSizeTooSmallError(context.Background(), err)

	var azureerr *AzureError
	ok := errors.As(azErr, &azureerr)
	assert.True(t, result, "result should be true")
	assert.True(t, ok, "expected azure error, got something else")
}

func TestIsANFPoolSizeTooSmallError_SomeOtherError(t *testing.T) {
	body := `
		{
			"error": {
				"code": "BadRequest",
				"message": "Fake message",
				"details": [
					{
						"code": "FakeANFError",
						"message": "Fake message"
					}
				]
			}
		}
	`
	err := &azcore.ResponseError{
		RawResponse: &http.Response{
			StatusCode: http.StatusBadRequest,
			Body:       io.NopCloser(strings.NewReader(body)),
		},
	}

	result, azErr := IsANFPoolSizeTooSmallError(context.Background(), err)

	assert.False(t, result, "result should be false")
	assert.Nil(t, azErr, "azure error should be nil")
}

func TestIsANFPoolSizeTooSmallError_InvalidJsonBody(t *testing.T) {
	body := `
		{
			"error": {
				"code": "BadRequest",
				"message": "Mock PoolSizeTooSmall message",
				"details": [
					{
						"code": "PoolSizeTooSmall",
						"message": "Mock PoolSizeTooSmall message"
					},
				]
			}
		}
	`
	err := &azcore.ResponseError{
		RawResponse: &http.Response{
			StatusCode: http.StatusBadRequest,
			Body:       io.NopCloser(strings.NewReader(body)),
		},
	}

	result, _ := IsANFPoolSizeTooSmallError(context.Background(), err)

	assert.False(t, result, "result should be false")
}

func TestGetCorrelationIDFromError_Nil(t *testing.T) {
	result := GetCorrelationIDFromError(nil)

	assert.Equal(t, "", result)
}

func TestGetCorrelationIDFromError_NoHeaders(t *testing.T) {
	err := &azcore.ResponseError{
		RawResponse: &http.Response{
			StatusCode: http.StatusNotFound,
		},
	}

	result := GetCorrelationIDFromError(err)

	assert.Equal(t, "", result)
}

func TestGetCorrelationIDFromError_NoCorrelationIDHeader(t *testing.T) {
	err := &azcore.ResponseError{
		RawResponse: &http.Response{
			StatusCode: http.StatusNotFound,
			Header:     make(map[string][]string),
		},
	}

	result := GetCorrelationIDFromError(err)

	assert.Equal(t, "", result)
}

func TestGetCorrelationIDFromError_CorrelationIDHeaderEmpty(t *testing.T) {
	err := &azcore.ResponseError{
		RawResponse: &http.Response{
			StatusCode: http.StatusNotFound,
			Header:     make(map[string][]string),
		},
	}
	err.RawResponse.Header[CorrelationIDHeader] = []string{}

	result := GetCorrelationIDFromError(err)

	assert.Equal(t, "", result)
}

func TestGetCorrelationIDFromError_CorrelationIDHeaderPresent(t *testing.T) {
	err := &azcore.ResponseError{
		RawResponse: &http.Response{
			StatusCode: http.StatusNotFound,
			Header:     make(map[string][]string),
		},
	}
	err.RawResponse.Header[CorrelationIDHeader] = []string{"correlationID"}

	result := GetCorrelationIDFromError(err)

	assert.Equal(t, "correlationID", result)
}

func TestGetCorrelationIDFromError_OtherError(t *testing.T) {
	err := errors.New("failed")

	result := GetCorrelationIDFromError(err)

	assert.Equal(t, "", result)
}

func TestGetMessageFromError_Nil(t *testing.T) {
	result := GetMessageFromError(context.Background(), nil)

	assert.Nil(t, result, "result should be nil")
}

func TestGetMessageFromError_AzureErrorWithDetails(t *testing.T) {
	body := `
		{
			"error": {
				"code": "BadRequest",
				"message": "Fake message",
				"details": [
					{
						"code": "FakeANFError1",
						"message": "Fake message1"
					},
					{
						"code": "FakeANFError2",
						"message": "Fake message2"
					}
				]
			}
		}
	`
	err := &azcore.ResponseError{
		RawResponse: &http.Response{
			StatusCode: http.StatusBadRequest,
			Body:       io.NopCloser(strings.NewReader(body)),
		},
	}

	result := GetMessageFromError(context.Background(), err)

	assert.Equal(t, "FakeANFError1: Fake message1; FakeANFError2: Fake message2", result.Error(), "error message not as expected")
}

func TestGetMessageFromError_NonAzureError(t *testing.T) {
	err := errors.New("failed")

	result := GetMessageFromError(context.Background(), err)

	assert.Equal(t, "failed", result.Error(), "error message not as expected")
}

func TestGetMessageFromError_InvalidJsonBody(t *testing.T) {
	body := `
		{
			"error": {
				"code": "BadRequest",
				"message": "Fake message",
				"details": [
					{
						"code": "FakeANFError",
						"message": "Fake message",
					}
				]
			}
		}
	`
	err := &azcore.ResponseError{
		RawResponse: &http.Response{
			StatusCode: http.StatusBadRequest,
			Body:       io.NopCloser(strings.NewReader(body)),
		},
	}

	result := GetMessageFromError(context.Background(), err)

	assert.NotEqual(t, "BadRequest: Fake message; FakeANFError: Fake message", result.Error(), "error message not as expected")
}

func TestGetAzureErrorFromError_Nil(t *testing.T) {
	err := parseAzureErrorFromInputError(context.Background(), nil)

	assert.NotNil(t, err, "error is nil")
}

func TestGetAzureErrorFromError_InvalidJsonBody(t *testing.T) {
	body := `
		{
			"error": {
				"code": "BadRequest",
				"message": "Fake message",
				"details": [
					{
						"code": "FakeANFError",
						"message": "Fake message",
					}
				]
			}
		}
	`
	inputErr := &azcore.ResponseError{
		RawResponse: &http.Response{
			StatusCode: http.StatusBadRequest,
			Body:       io.NopCloser(strings.NewReader(body)),
		},
	}

	err := parseAzureErrorFromInputError(context.Background(), inputErr)

	assert.NotNil(t, err, "error is nil")
}

func TestGetAzureErrorFromError_UnmarshallingError(t *testing.T) {
	body := `
		{
			"error": {
				"code": 1234,
				"message": "Fake message",
				"details": [
					{
						"code": "FakeANFError",
						"message": "Fake message"
					}
				]
			}
		}
	`
	inputErr := &azcore.ResponseError{
		RawResponse: &http.Response{
			StatusCode: http.StatusBadRequest,
			Body:       io.NopCloser(strings.NewReader(body)),
		},
	}

	err := parseAzureErrorFromInputError(context.Background(), inputErr)

	assert.NotNil(t, err, "error is nil")
}

func TestGetAzureErrorFromError_Success(t *testing.T) {
	body := `
		{
			"error": {
				"code": "BadRequest",
				"message": "Failed to create volume as capacity pool is too small",
				"details": [
					{
						"code": "PoolSizeTooSmall",
						"message": "Failed to create volume as capacity pool is too small"
					}
				]
			}
		}
	`
	inputErr := &azcore.ResponseError{
		RawResponse: &http.Response{
			StatusCode: http.StatusBadRequest,
			Body:       io.NopCloser(strings.NewReader(body)),
		},
	}

	expected := &AzureError{
		AzError: struct {
			Code    string `json:"code"`
			Message string `json:"message"`
			Details []struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"details"`
		}{
			Code:    "BadRequest",
			Message: "Failed to create volume as capacity pool is too small",
			Details: []struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			}([]struct {
				Code    string
				Message string
			}{{"PoolSizeTooSmall", "Failed to create volume as capacity pool is too small"}}),
		},
	}

	err := parseAzureErrorFromInputError(context.Background(), inputErr)

	var azError *AzureError
	ok := errors.As(err, &azError)

	assert.True(t, ok, "error is not of type AzureError")
	assert.Equal(t, expected.AzError.Code, azError.AzError.Code, "error code not equal")
	assert.Equal(t, expected.AzError.Message, azError.AzError.Message, "error message not equal")
	assert.Equal(t, expected.AzError.Details[0].Code, azError.AzError.Details[0].Code, "error details code not equal")
	assert.Equal(t, expected.AzError.Details[0].Message, azError.AzError.Details[0].Message, "error details message not equal")
}

func TestDerefString(t *testing.T) {
	testCases := []struct {
		Ptr            *string
		ExpectedResult string
	}{
		{nil, ""},
		{new("test"), "test"},
	}

	for _, testCase := range testCases {
		result := DerefString(testCase.Ptr)
		assert.Equal(t, testCase.ExpectedResult, result)
	}
}

func TestDerefStringArray(t *testing.T) {
	sa := []string{"test1", "test2"}

	testCases := []struct {
		Ptr            *[]string
		ExpectedResult []string
	}{
		{nil, nil},
		{&sa, []string{"test1", "test2"}},
	}

	for _, testCase := range testCases {
		result := DerefStringArray(testCase.Ptr)
		assert.ElementsMatch(t, testCase.ExpectedResult, result)
	}
}

func TestDerefBool(t *testing.T) {
	testCases := []struct {
		Ptr            *bool
		ExpectedResult bool
	}{
		{nil, false},
		{new(true), true},
		{new(false), false},
	}

	for _, testCase := range testCases {
		result := DerefBool(testCase.Ptr)
		assert.Equal(t, testCase.ExpectedResult, result)
	}
}

func TestDerefInt32(t *testing.T) {
	testCases := []struct {
		Ptr            *int32
		ExpectedResult int32
	}{
		{nil, 0},
		{new(int32(0)), 0},
		{new(int32(42)), 42},
	}

	for _, testCase := range testCases {
		result := DerefInt32(testCase.Ptr)
		assert.Equal(t, testCase.ExpectedResult, result)
	}
}

func TestDerefInt64(t *testing.T) {
	testCases := []struct {
		Ptr            *int64
		ExpectedResult int64
	}{
		{nil, 0},
		{new(int64(0)), 0},
		{new(int64(42)), 42},
	}

	for _, testCase := range testCases {
		result := DerefInt64(testCase.Ptr)
		assert.Equal(t, testCase.ExpectedResult, result)
	}
}

func TestDerefFloat32(t *testing.T) {
	testCases := []struct {
		Ptr            *float32
		ExpectedResult float32
	}{
		{nil, 0.0},
		{new(float32(0.0)), 0.0},
		{new(float32(42.0)), 42.0},
	}

	for _, testCase := range testCases {
		result := DerefFloat32(testCase.Ptr)
		assert.Equal(t, testCase.ExpectedResult, result)
	}
}

func TestIsTerminalStateError(t *testing.T) {
	err := TerminalState(errors.New("terminal"))

	assert.True(t, IsTerminalStateError(err), "not terminal state error")
	assert.Equal(t, "terminal", err.Error())

	assert.False(t, IsTerminalStateError(nil))
	assert.False(t, IsTerminalStateError(errors.New("not terminal")))
}

func TestCreateKeyVaultEndpoint(t *testing.T) {
	subnet := "sub123"
	resourceGroup := "resourceGrp123"
	keyVaultEndpoint := "keyVaultEP123"

	expected := "/subscriptions/sub123/resourceGroups/resourceGrp123/providers/Microsoft.Network/privateEndpoints/keyVaultEP123"

	result := CreateKeyVaultEndpoint(subnet, resourceGroup, keyVaultEndpoint)

	assert.Equal(t, expected, result, "endpoint mismatch")
}

// TestValidateCloudConfiguration_Nil tests that nil config returns AzurePublic
func TestValidateCloudConfiguration_Nil(t *testing.T) {
	config, err := ValidateCloudConfiguration(nil)
	assert.NoError(t, err)
	assert.NotNil(t, config)
	assert.Equal(t, "https://login.microsoftonline.com/", config.ActiveDirectoryAuthorityHost)
}

// TestValidateCloudConfiguration_Empty tests that empty config returns AzurePublic
func TestValidateCloudConfiguration_Empty(t *testing.T) {
	config, err := ValidateCloudConfiguration(&CloudConfiguration{})
	assert.NoError(t, err)
	assert.NotNil(t, config)
	assert.Equal(t, "https://login.microsoftonline.com/", config.ActiveDirectoryAuthorityHost)
}

// TestValidateCloudConfiguration_NamedClouds tests various named cloud configurations
func TestValidateCloudConfiguration_NamedClouds(t *testing.T) {
	tests := []struct {
		name                string
		cloudName           string
		expectError         bool
		expectedAuthority   string
		expectedErrorString string
	}{
		{
			name:              "AzurePublic",
			cloudName:         "AzurePublic",
			expectError:       false,
			expectedAuthority: "https://login.microsoftonline.com/",
		},
		{
			name:              "AzureChina",
			cloudName:         "AzureChina",
			expectError:       false,
			expectedAuthority: "https://login.chinacloudapi.cn/",
		},
		{
			name:              "AzureGovernment",
			cloudName:         "AzureGovernment",
			expectError:       false,
			expectedAuthority: "https://login.microsoftonline.us/",
		},
		{
			name:                "InvalidCloudName",
			cloudName:           "InvalidCloud",
			expectError:         true,
			expectedErrorString: "unknown cloudName",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config, err := ValidateCloudConfiguration(&CloudConfiguration{CloudName: tt.cloudName})
			if tt.expectError {
				assert.Error(t, err)
				assert.Nil(t, config)
				assert.Contains(t, err.Error(), tt.expectedErrorString)
			} else {
				assert.NoError(t, err)
				assert.NotNil(t, config)
				assert.Equal(t, tt.expectedAuthority, config.ActiveDirectoryAuthorityHost)
			}
		})
	}
}

// TestValidateCloudConfiguration_CustomValid tests valid custom configuration
func TestValidateCloudConfiguration_CustomValid(t *testing.T) {
	config, err := ValidateCloudConfiguration(&CloudConfiguration{
		ADAuthorityHost: "https://login.example.com/",
		Audience:        "https://management.example.com",
		Endpoint:        "https://api.example.com",
	})
	assert.NoError(t, err)
	assert.NotNil(t, config)
	assert.Equal(t, "https://login.example.com/", config.ActiveDirectoryAuthorityHost)
	assert.Equal(t, "https://management.example.com", config.Services["resourceManager"].Audience)
	assert.Equal(t, "https://api.example.com", config.Services["resourceManager"].Endpoint)
}

// TestValidateCloudConfiguration_IncompleteCustomConfig tests incomplete custom configurations
func TestValidateCloudConfiguration_IncompleteCustomConfig(t *testing.T) {
	tests := []struct {
		name   string
		config *CloudConfiguration
	}{
		{
			name: "OnlyADAuthorityHost",
			config: &CloudConfiguration{
				ADAuthorityHost: "https://login.example.com/",
			},
		},
		{
			name: "OnlyAudience",
			config: &CloudConfiguration{
				Audience: "https://management.example.com",
			},
		},
		{
			name: "OnlyEndpoint",
			config: &CloudConfiguration{
				Endpoint: "https://api.example.com",
			},
		},
		{
			name: "ADAuthorityHostAndAudience",
			config: &CloudConfiguration{
				ADAuthorityHost: "https://login.example.com/",
				Audience:        "https://management.example.com",
			},
		},
		{
			name: "ADAuthorityHostAndEndpoint",
			config: &CloudConfiguration{
				ADAuthorityHost: "https://login.example.com/",
				Endpoint:        "https://api.example.com",
			},
		},
		{
			name: "AudienceAndEndpoint",
			config: &CloudConfiguration{
				Audience: "https://management.example.com",
				Endpoint: "https://api.example.com",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config, err := ValidateCloudConfiguration(tt.config)
			assert.Error(t, err)
			assert.Nil(t, config)
			assert.Contains(t, err.Error(), "all required")
		})
	}
}

// TestValidateCloudConfiguration_MutuallyExclusive tests that cloudName and custom fields are mutually exclusive
func TestValidateCloudConfiguration_MutuallyExclusive(t *testing.T) {
	tests := []struct {
		name   string
		config *CloudConfiguration
	}{
		{
			name: "CloudNameWithAllCustomFields",
			config: &CloudConfiguration{
				CloudName:       "AzurePublic",
				ADAuthorityHost: "https://login.example.com/",
				Audience:        "https://management.example.com",
				Endpoint:        "https://api.example.com",
			},
		},
		{
			name: "CloudNameWithADAuthorityHost",
			config: &CloudConfiguration{
				CloudName:       "AzureChina",
				ADAuthorityHost: "https://login.example.com/",
			},
		},
		{
			name: "CloudNameWithAudience",
			config: &CloudConfiguration{
				CloudName: "AzureGovernment",
				Audience:  "https://management.example.com",
			},
		},
		{
			name: "CloudNameWithEndpoint",
			config: &CloudConfiguration{
				CloudName: "AzurePublic",
				Endpoint:  "https://api.example.com",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config, err := ValidateCloudConfiguration(tt.config)
			assert.Error(t, err)
			assert.Nil(t, config)
			assert.Contains(t, err.Error(), "mutually exclusive")
		})
	}
}

// TestValidateCloudConfiguration_InvalidURL tests invalid URL validation
func TestValidateCloudConfiguration_InvalidURL(t *testing.T) {
	tests := []struct {
		name                string
		config              *CloudConfiguration
		expectedErrorString string
	}{
		{
			name: "InvalidADAuthorityHost",
			config: &CloudConfiguration{
				ADAuthorityHost: "not a valid url://",
				Audience:        "https://management.example.com",
				Endpoint:        "https://api.example.com",
			},
			expectedErrorString: "invalid adAuthorityHost URL",
		},
		{
			name: "InvalidAudience",
			config: &CloudConfiguration{
				ADAuthorityHost: "https://login.example.com/",
				Audience:        "not a valid url://",
				Endpoint:        "https://api.example.com",
			},
			expectedErrorString: "invalid audience URL",
		},
		{
			name: "InvalidEndpoint",
			config: &CloudConfiguration{
				ADAuthorityHost: "https://login.example.com/",
				Audience:        "https://management.example.com",
				Endpoint:        "not a valid url://",
			},
			expectedErrorString: "invalid endpoint URL",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config, err := ValidateCloudConfiguration(tt.config)
			assert.Error(t, err)
			assert.Nil(t, config)
			assert.Contains(t, err.Error(), tt.expectedErrorString)
		})
	}
}

// ////////////////////////////////////////////////////////////////////////////
// Tests for GetAzureCredential
// ////////////////////////////////////////////////////////////////////////////

// Helper function to create a test ClientConfig
func createTestClientConfig(cloudConfig *CloudConfiguration) ClientConfig {
	return ClientConfig{
		TenantID:        "test-tenant-id",
		CloudConfig:     cloudConfig,
		AzureAuthConfig: azclient.AzureAuthConfig{},
	}
}

func TestGetAzureCredential_NoCloudConfig(t *testing.T) {
	// Test with nil cloud config - should default to AzurePublic
	config := createTestClientConfig(nil)

	// Validate cloud configuration
	cloudConfig, err := ValidateCloudConfiguration(config.CloudConfig)
	assert.NoError(t, err, "ValidateCloudConfiguration should not error with nil config")

	_, err = GetAzureCredential(config, cloudConfig)
	// Since we don't have actual Azure credentials, we expect this to succeed in creating
	// the auth provider structure, even though it won't return a valid credential
	// The important thing is it doesn't error on cloud configuration validation
	assert.NoError(t, err, "GetAzureCredential should not error with nil cloud config")
}

func TestGetAzureCredential_EmptyCloudConfig(t *testing.T) {
	// Test with empty cloud config - should default to AzurePublic
	config := createTestClientConfig(&CloudConfiguration{})

	// Validate cloud configuration
	cloudConfig, err := ValidateCloudConfiguration(config.CloudConfig)
	assert.NoError(t, err, "ValidateCloudConfiguration should not error with empty config")

	_, err = GetAzureCredential(config, cloudConfig)
	assert.NoError(t, err, "GetAzureCredential should not error with empty cloud config")
}

func TestGetAzureCredential_NamedClouds(t *testing.T) {
	tests := []struct {
		name      string
		cloudName string
	}{
		{
			name:      "AzurePublic",
			cloudName: "AzurePublic",
		},
		{
			name:      "AzureChina",
			cloudName: "AzureChina",
		},
		{
			name:      "AzureGovernment",
			cloudName: "AzureGovernment",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config := createTestClientConfig(&CloudConfiguration{
				CloudName: tt.cloudName,
			})

			// Validate cloud configuration
			cloudConfig, err := ValidateCloudConfiguration(config.CloudConfig)
			assert.NoError(t, err, "ValidateCloudConfiguration should not error with valid cloud name: %s", tt.cloudName)

			_, err = GetAzureCredential(config, cloudConfig)
			assert.NoError(t, err, "GetAzureCredential should not error with valid named cloud: %s", tt.cloudName)
		})
	}
}

func TestGetAzureCredential_CustomCloud(t *testing.T) {
	config := createTestClientConfig(&CloudConfiguration{
		ADAuthorityHost: "https://login.custom.cloud/",
		Audience:        "https://management.custom.cloud",
		Endpoint:        "https://management.custom.cloud",
	})

	// Validate cloud configuration
	cloudConfig, err := ValidateCloudConfiguration(config.CloudConfig)
	assert.NoError(t, err, "ValidateCloudConfiguration should not error with valid custom config")

	// Note: This test will fail with a network error because the custom cloud URL is fake.
	// This is expected behavior - validation of custom cloud URLs happens when the auth
	// provider attempts to connect to the endpoint.
	_, err = GetAzureCredential(config, cloudConfig)
	// We expect an error due to network failure, not a validation error
	assert.Error(t, err, "GetAzureCredential should error when custom cloud endpoint is unreachable")
	assert.Contains(t, err.Error(), "error creating azure auth provider")
}

func TestGetAzureCredential_InvalidCloudName(t *testing.T) {
	config := createTestClientConfig(&CloudConfiguration{
		CloudName: "InvalidCloudName",
	})

	// Validate cloud configuration - should fail for invalid cloud name
	_, err := ValidateCloudConfiguration(config.CloudConfig)
	assert.Error(t, err, "ValidateCloudConfiguration should error with invalid cloud name")
	assert.Contains(t, err.Error(), "unknown cloudName")
}

func TestGetAzureCredential_IncompleteCustomConfig(t *testing.T) {
	config := createTestClientConfig(&CloudConfiguration{
		ADAuthorityHost: "https://login.custom.cloud/",
		Audience:        "https://management.custom.cloud",
		// Missing Endpoint - should cause validation error
	})

	// Validate cloud configuration - should fail for incomplete custom config
	_, err := ValidateCloudConfiguration(config.CloudConfig)
	assert.Error(t, err, "ValidateCloudConfiguration should error with incomplete custom config")
	assert.Contains(t, err.Error(), "adAuthorityHost, audience, and endpoint are all required")
}

func TestGetAzureCredential_MutuallyExclusiveConfig(t *testing.T) {
	config := createTestClientConfig(&CloudConfiguration{
		CloudName:       "AzurePublic",
		ADAuthorityHost: "https://login.custom.cloud/",
		Audience:        "https://management.custom.cloud",
		Endpoint:        "https://management.custom.cloud",
	})

	// Validate cloud configuration - should fail for mutually exclusive config
	_, err := ValidateCloudConfiguration(config.CloudConfig)
	assert.Error(t, err, "ValidateCloudConfiguration should error with mutually exclusive config")
	assert.Contains(t, err.Error(), "mutually exclusive")
}

func TestGetAzureCredential_InvalidURLInCustomConfig(t *testing.T) {
	config := createTestClientConfig(&CloudConfiguration{
		ADAuthorityHost: "https://login.custom.cloud/",
		Audience:        "https://management.custom.cloud",
		Endpoint:        "https://management.custom.cloud",
	})

	// Validate cloud configuration - should succeed (url.Parse is permissive)
	cloudConfig, err := ValidateCloudConfiguration(config.CloudConfig)
	assert.NoError(t, err, "ValidateCloudConfiguration accepts syntactically valid URLs")

	// The actual network error will occur when trying to use the credential
	_, err = GetAzureCredential(config, cloudConfig)
	assert.Error(t, err, "GetAzureCredential should error when custom cloud endpoint is unreachable")
	assert.Contains(t, err.Error(), "error creating azure auth provider")
}

// TestValidateClientConfig pins that a config needs a location and a valid cloud configuration.
func TestValidateClientConfig(t *testing.T) {
	tests := []struct {
		name      string
		config    ClientConfig
		assertErr assert.ErrorAssertionFunc
		errText   string
	}{
		{
			name:      "LocationAndDefaultCloud",
			config:    ClientConfig{Location: fakeARMLocation},
			assertErr: assert.NoError,
		},
		{
			name:      "MissingLocation",
			config:    ClientConfig{},
			assertErr: assert.Error,
			errText:   "location must be specified",
		},
		{
			name:      "UnknownCloudName",
			config:    ClientConfig{Location: fakeARMLocation, CloudConfig: &CloudConfiguration{CloudName: "Mars"}},
			assertErr: assert.Error,
			errText:   "invalid cloud configuration",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateClientConfig(tt.config)

			tt.assertErr(t, err, "ValidateClientConfig must accept only a located, valid config")
			if tt.errText != "" {
				assert.ErrorContains(t, err, tt.errText, "the error must say which setting is wrong")
			}
		})
	}
}

// TestNewDriver pins that NewDriver rejects an invalid config and otherwise builds every SDK client.
func TestNewDriver(t *testing.T) {
	t.Run("InvalidConfig", func(t *testing.T) {
		driver, err := NewDriver(ClientConfig{SubscriptionID: fakeARMSubscription})

		assert.ErrorContains(t, err, "location must be specified", "a config without a location must be rejected")
		assert.Nil(t, driver, "no driver may be returned for an invalid config")
	})

	t.Run("InvalidCloud", func(t *testing.T) {
		config := createTestClientConfig(&CloudConfiguration{CloudName: "AzureMoon"})
		config.Location = fakeARMLocation

		driver, err := NewDriver(config)

		assert.ErrorContains(t, err, "invalid cloud configuration", "an unknown cloud name must be rejected")
		assert.Nil(t, driver, "no driver may be returned for an unknown cloud")
	})

	t.Run("BuildsClients", func(t *testing.T) {
		config := createTestClientConfig(&CloudConfiguration{CloudName: "AzureGovernment"})
		config.SubscriptionID = fakeARMSubscription
		config.Location = fakeARMLocation
		config.SDKTimeout = 7 * time.Second

		driver, err := NewDriver(config)

		require.NoError(t, err, "a valid config must build a driver")
		client, ok := driver.(Client)
		require.True(t, ok, "NewDriver must return a Client")
		assert.Equal(t, config, *client.config, "the driver must keep the config it was given")
		assert.NotNil(t, client.sdkClient.FeaturesClient, "the features client must be built")
		assert.NotNil(t, client.sdkClient.GraphClient, "the resource graph client must be built")
		assert.NotNil(t, client.sdkClient.VolumesClient, "the volumes client must be built")
		assert.NotNil(t, client.sdkClient.SnapshotsClient, "the snapshots client must be built")
		assert.NotNil(t, client.sdkClient.ResourceClient, "the resource client must be built")
		assert.NotNil(t, client.sdkClient.resources, "the resource cache must be allocated")
	})
}

// TestClient_Init pins that Init registers the storage pools by name and skips discovery while the cache is fresh.
func TestClient_Init(t *testing.T) {
	server := newFakeARM(t)
	client := newFakeARMClient(t, server)
	client.config.MaxCacheAge = time.Hour

	pool := storage.NewStoragePool(nil, "anf-pool")

	err := client.Init(ctx, map[string]storage.Pool{"key-differs-from-name": pool})

	require.NoError(t, err, "Init must succeed when the resource cache is fresh")
	registered, ok := client.sdkClient.resources.GetStoragePools().GetOk("anf-pool")
	assert.True(t, ok, "storage pools must be registered by pool name, not by map key")
	assert.Same(t, pool, registered, "the registered pool must be the one passed in")
	assert.Zero(t, server.requestCount(), "a fresh cache must not trigger Azure discovery")
}

// TestPollerVolumeCreateResponse_Result pins how the cached create poller reports the outcome of a volume create.
func TestPollerVolumeCreateResponse_Result(t *testing.T) {
	t.Run("NilReceiver", func(t *testing.T) {
		var p *PollerVolumeCreateResponse

		assert.NoError(t, p.Result(ctx), "a nil poller response has nothing to report")
	})

	t.Run("NilPoller", func(t *testing.T) {
		p := &PollerVolumeCreateResponse{}

		assert.NoError(t, p.Result(ctx), "a poller response without a poller has nothing to report")
	})

	tests := []struct {
		name          string
		pollResponses []fakeARMResponse
		finalGet      bool
		assertErr     assert.ErrorAssertionFunc
		wantExhausted bool
		errText       string
	}{
		{
			name:          "Succeeded",
			pollResponses: []fakeARMResponse{armJSON(http.StatusOK, `{"status":"Succeeded"}`)},
			finalGet:      true,
			assertErr:     assert.NoError,
		},
		{
			name: "PoolSizeTooSmall",
			pollResponses: []fakeARMResponse{armJSON(http.StatusOK,
				`{"status":"Failed","error":{"code":"BadRequest","message":"create failed",`+
					`"details":[{"code":"PoolSizeTooSmall","message":"pool CP1 is full"}]}}`)},
			assertErr:     assert.Error,
			wantExhausted: true,
			errText:       "pool CP1 is full",
		},
		{
			// Only the detail is matched: the friendly "code: message" form is lost today because the
			// pool-size check reads the error body before GetMessageFromError parses it.
			name: "OtherFailure",
			pollResponses: []fakeARMResponse{armJSON(http.StatusOK,
				`{"status":"Failed","error":{"code":"InvalidSubnet","message":"subnet SN1 is not delegated"}}`)},
			assertErr: assert.Error,
			errText:   "subnet SN1 is not delegated",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			isolateVolumePollerCache(t)
			server := newFakeARM(t)
			client := newFakeARMClient(t, server)
			server.on(http.MethodPut, fakeVolumePath("CP1", "vol1"), armAccepted())
			server.on(http.MethodGet, fakeARMAsyncOperation, tt.pollResponses...)
			if tt.finalGet {
				server.on(http.MethodGet, fakeVolumePath("CP1", "vol1"),
					armModel(t, fakeANFVolume("CP1", "vol1", "token-1")))
			}

			_, err := client.CreateVolume(ctx, &FilesystemCreateRequest{
				ResourceGroup: "RG1", NetAppAccount: "NA1", CapacityPool: "CP1", Name: "vol1", CreationToken: "token-1",
			})
			require.NoError(t, err, "the create request must be accepted")
			poller, ok := VolumePollerCache.Get(PollerKey{ID: "token-1", Operation: Create})
			require.True(t, ok, "CreateVolume must cache its poller under the creation token")

			err = poller.Result(ctx)

			tt.assertErr(t, err, "Result must report the outcome of the create operation")
			if tt.errText != "" {
				assert.ErrorContains(t, err, tt.errText, "the error must carry the Azure error detail")
			}
			exhausted, _ := errors.HasResourceExhaustedError(err)
			assert.Equal(t, tt.wantExhausted, exhausted,
				"only a PoolSizeTooSmall failure may be reported as resource exhausted")
		})
	}
}

// TestNewFileSystemFromVolume pins the SDK volume to FileSystem conversion and each reason it is rejected.
func TestNewFileSystemFromVolume(t *testing.T) {
	client := newFakeARMClient(t, newFakeARM(t))

	t.Run("FullVolume", func(t *testing.T) {
		fs, err := client.newFileSystemFromVolume(ctx, fakeANFVolume("CP2", "vol1", "token-1"))

		require.NoError(t, err, "a complete volume must convert")
		assert.Equal(t, &FileSystem{
			ID:            fakeVolumePath("CP2", "vol1"),
			ResourceGroup: "RG1",
			NetAppAccount: "NA1",
			CapacityPool:  "CP2",
			Name:          "vol1",
			FullName:      "RG1/NA1/CP2/vol1",
			Location:      fakeARMLocation,
			Type:          "Microsoft.NetApp/netAppAccounts/capacityPools/volumes",
			ExportPolicy: ExportPolicy{Rules: []ExportRule{{
				RuleIndex: 1, AllowedClients: "10.0.0.0/24", Nfsv41: true, UnixReadWrite: true,
			}}},
			Labels:            map[string]string{"custom": "keep-me"},
			FileSystemID:      "fs-uuid-vol1",
			ProvisioningState: StateAvailable,
			CreationToken:     "token-1",
			ProtocolTypes:     []string{"NFSv4.1"},
			QuotaInBytes:      107374182400,
			ServiceLevel:      ServiceLevelStandard,
			SnapshotDirectory: true,
			SubnetID:          fakeSubnetID,
			UnixPermissions:   "0755",
			MountTargets: []MountTarget{{
				MountTargetID: "mt-1", FileSystemID: "fs-uuid-vol1", IPAddress: "10.0.0.4",
				ServerFqdn: "smb.example.test",
			}},
			NetworkFeatures:    NetworkFeaturesStandard,
			KerberosEnabled:    false,
			KeyVaultEndpointID: "kv-endpoint-1",
			Zones:              []string{"2"},
			MaxThroughput:      64,
		}, fs, "every SDK field must map to the FileSystem, with the service level taken from the capacity pool")
	})

	t.Run("NoMountTargetsOrTags", func(t *testing.T) {
		vol := fakeANFVolume("CP1", "vol1", "token-1")
		vol.Tags = nil
		vol.Properties.MountTargets = nil

		fs, err := client.newFileSystemFromVolume(ctx, vol)

		require.NoError(t, err, "a volume without mount targets or tags must convert")
		assert.Equal(t, []MountTarget{}, fs.MountTargets, "missing mount targets must become an empty list")
		assert.Equal(t, map[string]string{}, fs.Labels, "missing tags must become an empty label map")
	})

	tests := []struct {
		name    string
		mutate  func(*netapp.Volume)
		errText string
	}{
		{name: "NilID", mutate: func(v *netapp.Volume) { v.ID = nil }, errText: "volume ID may not be nil"},
		{name: "BadID", mutate: func(v *netapp.Volume) { v.ID = new("/not/a/volume") }, errText: "/not/a/volume"},
		{
			name:    "UnknownPool",
			mutate:  func(v *netapp.Volume) { v.ID = new(fakePoolPath("RG1", "NA1", "CP9") + "/volumes/vol1") },
			errText: "could not find capacity pool RG1/NA1/CP9",
		},
		{name: "NilLocation", mutate: func(v *netapp.Volume) { v.Location = nil }, errText: "has no location"},
		{name: "NilProperties", mutate: func(v *netapp.Volume) { v.Properties = nil }, errText: "has no properties"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			vol := fakeANFVolume("CP1", "vol1", "token-1")
			tt.mutate(vol)

			fs, err := client.newFileSystemFromVolume(ctx, vol)

			assert.ErrorContains(t, err, tt.errText, "an incomplete volume must be rejected with the reason")
			assert.Nil(t, fs, "no FileSystem may be returned for an incomplete volume")
		})
	}
}

// TestClient_Volumes pins that Volumes lists every page of every discovered capacity pool and fails on any error.
func TestClient_Volumes(t *testing.T) {
	t.Run("AllPoolsAllPages", func(t *testing.T) {
		server := newFakeARM(t)
		client := newFakeARMClient(t, server)
		server.on(http.MethodGet, fakePoolPath("RG1", "NA1", "CP1")+"/volumes",
			armModel(t, netapp.VolumeList{
				Value:    []*netapp.Volume{fakeANFVolume("CP1", "vol1", "token-1")},
				NextLink: new(fakeARMEndpoint + fakePoolPath("RG1", "NA1", "CP1") + "/volumes?page=2"),
			}),
			armModel(t, netapp.VolumeList{Value: []*netapp.Volume{fakeANFVolume("CP1", "vol2", "token-2")}}),
		)
		server.on(http.MethodGet, fakePoolPath("RG1", "NA1", "CP2")+"/volumes",
			armModel(t, netapp.VolumeList{Value: []*netapp.Volume{fakeANFVolume("CP2", "vol3", "token-3")}}),
		)

		filesystems, err := client.Volumes(ctx)

		require.NoError(t, err, "listing volumes must succeed")
		require.NotNil(t, filesystems, "the volume list must be returned")
		names := make([]string, 0)
		for _, fs := range *filesystems {
			names = append(names, fs.FullName)
		}
		assert.ElementsMatch(t, []string{"RG1/NA1/CP1/vol1", "RG1/NA1/CP1/vol2", "RG1/NA1/CP2/vol3"}, names,
			"volumes from every page of every capacity pool must be returned")
	})

	t.Run("ListError", func(t *testing.T) {
		server := newFakeARM(t)
		client := newFakeARMClient(t, server)
		keepOnlyCapacityPool(client, "RG1/NA1/CP1")
		server.on(http.MethodGet, fakePoolPath("RG1", "NA1", "CP1")+"/volumes",
			armError(http.StatusForbidden, "AuthorizationFailed", "no access to CP1"))

		filesystems, err := client.Volumes(ctx)

		assert.ErrorContains(t, err, "error iterating volumes", "a list failure must be returned")
		assert.ErrorContains(t, err, "AuthorizationFailed", "the Azure error code must be kept")
		assert.Nil(t, filesystems, "no partial volume list may be returned")
	})

	t.Run("ConversionError", func(t *testing.T) {
		server := newFakeARM(t)
		client := newFakeARMClient(t, server)
		keepOnlyCapacityPool(client, "RG1/NA1/CP1")
		noLocation := fakeANFVolume("CP1", "vol1", "token-1")
		noLocation.Location = nil
		server.on(http.MethodGet, fakePoolPath("RG1", "NA1", "CP1")+"/volumes",
			armModel(t, netapp.VolumeList{Value: []*netapp.Volume{noLocation}}))

		filesystems, err := client.Volumes(ctx)

		assert.ErrorContains(t, err, "has no location", "a volume that cannot be converted must fail the list")
		assert.Nil(t, filesystems, "no partial volume list may be returned")
	})
}

// TestClient_VolumeByCreationToken pins that exactly one volume must carry the creation token, for both the
// lookup and the existence check.
func TestClient_VolumeByCreationToken(t *testing.T) {
	tests := []struct {
		name         string
		list         func(t *testing.T) fakeARMResponse
		assertErr    assert.ErrorAssertionFunc
		wantNotFound bool
		wantFullName string
		wantExistErr bool
	}{
		{
			name: "OneMatch",
			list: func(t *testing.T) fakeARMResponse {
				return armModel(t, netapp.VolumeList{Value: []*netapp.Volume{
					fakeANFVolume("CP1", "vol1", "token-other"), fakeANFVolume("CP1", "vol2", "token-wanted"),
				}})
			},
			assertErr:    assert.NoError,
			wantFullName: "RG1/NA1/CP1/vol2",
		},
		{
			name: "NoMatch",
			list: func(t *testing.T) fakeARMResponse {
				return armModel(t, netapp.VolumeList{Value: []*netapp.Volume{
					fakeANFVolume("CP1", "vol1", "token-other"),
				}})
			},
			assertErr:    assert.Error,
			wantNotFound: true,
		},
		{
			name: "ListError",
			list: func(*testing.T) fakeARMResponse {
				return armError(http.StatusBadRequest, "BadRequest", "list failed")
			},
			assertErr:    assert.Error,
			wantExistErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := newFakeARM(t)
			client := newFakeARMClient(t, server)
			keepOnlyCapacityPool(client, "RG1/NA1/CP1")
			// One list reply for the lookup and one for the existence check.
			server.on(http.MethodGet, fakePoolPath("RG1", "NA1", "CP1")+"/volumes", tt.list(t), tt.list(t))

			fs, err := client.VolumeByCreationToken(ctx, "token-wanted")

			tt.assertErr(t, err, "VolumeByCreationToken must find exactly one matching volume")
			assert.Equal(t, tt.wantNotFound, errors.IsNotFoundError(err),
				"zero or several matches, and only those, must be reported as not found")
			if tt.wantFullName != "" {
				require.NotNil(t, fs, "the matching volume must be returned")
				assert.Equal(t, tt.wantFullName, fs.FullName, "the volume with the token must be returned")
			} else {
				assert.Nil(t, fs, "no volume may be returned without exactly one match")
			}

			exists, fs, err := client.VolumeExistsByCreationToken(ctx, "token-wanted")

			wantExists := tt.wantFullName != ""
			assert.Equal(t, wantExists, exists, "VolumeExistsByCreationToken must report whether one volume matches")
			assert.Equal(t, wantExists, fs != nil, "the volume must be returned only when it exists")
			assert.Equal(t, tt.wantExistErr, err != nil, "only a lookup failure, not absence, may be an error")
		})
	}

	t.Run("TwoMatchesReturnNoVolume", func(t *testing.T) {
		server := newFakeARM(t)
		client := newFakeARMClient(t, server)
		keepOnlyCapacityPool(client, "RG1/NA1/CP1")
		server.on(http.MethodGet, fakePoolPath("RG1", "NA1", "CP1")+"/volumes",
			armModel(t, netapp.VolumeList{Value: []*netapp.Volume{
				fakeANFVolume("CP1", "vol1", "token-wanted"), fakeANFVolume("CP1", "vol2", "token-wanted"),
			}}))

		fs, err := client.VolumeByCreationToken(ctx, "token-wanted")

		assert.ErrorContains(t, err, "multiple volumes with creation token 'token-wanted'",
			"an ambiguous creation token must be reported, not resolved to one of the volumes")
		assert.Nil(t, fs, "no volume may be picked when the creation token is ambiguous")
	})
}

// TestClient_VolumeByID pins the lookup of a volume by its Azure ID and the not-found translation, for both the
// lookup and the existence check.
func TestClient_VolumeByID(t *testing.T) {
	found := armModel(t, fakeANFVolume("CP1", "vol1", "token-1"))

	tests := []struct {
		name         string
		id           string
		response     *fakeARMResponse
		assertErr    assert.ErrorAssertionFunc
		wantNotFound bool
		errText      string
		wantExists   bool
		wantExistErr bool
	}{
		{
			name:       "Found",
			id:         fakeVolumePath("CP1", "vol1"),
			response:   &found,
			assertErr:  assert.NoError,
			wantExists: true,
		},
		{
			name:         "NotFound",
			id:           fakeVolumePath("CP1", "vol1"),
			response:     new(armError(http.StatusNotFound, "ResourceNotFound", "volume vol1 not found")),
			assertErr:    assert.Error,
			wantNotFound: true,
			errText:      "volume with ID",
		},
		{
			name:         "OtherError",
			id:           fakeVolumePath("CP1", "vol1"),
			response:     new(armError(http.StatusForbidden, "AuthorizationFailed", "no access")),
			assertErr:    assert.Error,
			errText:      "AuthorizationFailed",
			wantExistErr: true,
		},
		{
			name:         "BadIDSendsNoRequest",
			id:           "/subscriptions/mySubscription/volumes/vol1",
			assertErr:    assert.Error,
			errText:      "/subscriptions/mySubscription/volumes/vol1",
			wantExistErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := newFakeARM(t)
			client := newFakeARMClient(t, server)
			if tt.response != nil {
				server.on(http.MethodGet, fakeVolumePath("CP1", "vol1"), *tt.response, *tt.response)
			}

			fs, err := client.VolumeByID(ctx, tt.id)

			tt.assertErr(t, err, "VolumeByID must return the volume or the lookup error")
			assert.Equal(t, tt.wantNotFound, errors.IsNotFoundError(err), "only a 404 may be reported as not found")
			if tt.errText != "" {
				assert.ErrorContains(t, err, tt.errText, "the error must say why the lookup failed")
			}
			if tt.wantExists {
				require.NotNil(t, fs, "the found volume must be returned")
				assert.Equal(t, "token-1", fs.CreationToken, "the returned volume must be the one Azure reported")
			} else {
				assert.Nil(t, fs, "no volume may be returned when the lookup fails")
			}

			exists, fs, err := client.VolumeExistsByID(ctx, tt.id)

			assert.Equal(t, tt.wantExists, exists, "VolumeExistsByID must report whether the volume exists")
			assert.Equal(t, tt.wantExists, fs != nil, "the volume must be returned only when it exists")
			assert.Equal(t, tt.wantExistErr, err != nil, "only a lookup failure, not a 404, may be an error")
		})
	}
}

// TestClient_VolumeAndVolumeExists pins that the internal ID is preferred and the creation token is the fallback.
func TestClient_VolumeAndVolumeExists(t *testing.T) {
	t.Run("ByInternalID", func(t *testing.T) {
		server := newFakeARM(t)
		client := newFakeARMClient(t, server)
		server.on(http.MethodGet, fakeVolumePath("CP1", "vol1"),
			armModel(t, fakeANFVolume("CP1", "vol1", "token-1")),
			armModel(t, fakeANFVolume("CP1", "vol1", "token-1")))
		volConfig := &storage.VolumeConfig{InternalID: fakeVolumePath("CP1", "vol1"), InternalName: "token-unused"}

		fs, err := client.Volume(ctx, volConfig)

		require.NoError(t, err, "Volume must fetch by internal ID")
		require.NotNil(t, fs, "the volume must be returned")
		assert.Equal(t, "RG1/NA1/CP1/vol1", fs.FullName, "the volume with the internal ID must be returned")

		exists, fs, err := client.VolumeExists(ctx, volConfig)

		require.NoError(t, err, "VolumeExists must fetch by internal ID")
		assert.True(t, exists, "the volume with the internal ID must exist")
		require.NotNil(t, fs, "the volume must be returned")
		assert.Equal(t, "RG1/NA1/CP1/vol1", fs.FullName, "the volume with the internal ID must be returned")
		assert.Len(t, server.sent(http.MethodGet, fakeVolumePath("CP1", "vol1")), 2,
			"the internal ID must be looked up directly, without listing volumes")
	})

	t.Run("ByCreationToken", func(t *testing.T) {
		server := newFakeARM(t)
		client := newFakeARMClient(t, server)
		keepOnlyCapacityPool(client, "RG1/NA1/CP1")
		list := armModel(t, netapp.VolumeList{Value: []*netapp.Volume{fakeANFVolume("CP1", "vol7", "token-7")}})
		server.on(http.MethodGet, fakePoolPath("RG1", "NA1", "CP1")+"/volumes", list, list)
		volConfig := &storage.VolumeConfig{InternalName: "token-7"}

		fs, err := client.Volume(ctx, volConfig)

		require.NoError(t, err, "Volume must fall back to the creation token")
		require.NotNil(t, fs, "the volume must be returned")
		assert.Equal(t, "RG1/NA1/CP1/vol7", fs.FullName, "the volume with the creation token must be returned")

		exists, fs, err := client.VolumeExists(ctx, volConfig)

		require.NoError(t, err, "VolumeExists must fall back to the creation token")
		assert.True(t, exists, "the volume with the creation token must exist")
		require.NotNil(t, fs, "the volume must be returned")
		assert.Equal(t, "RG1/NA1/CP1/vol7", fs.FullName, "the volume with the creation token must be returned")
	})
}

// TestClient_WaitForVolumeState pins each way the volume state wait ends and how it uses the create poller cache.
func TestClient_WaitForVolumeState(t *testing.T) {
	tests := []struct {
		name            string
		desiredState    string
		abortStates     []string
		state           string
		response        *fakeARMResponse
		cachedPoller    *fakePollerResponse
		assertErr       assert.ErrorAssertionFunc
		wantState       string
		wantTerminal    bool
		wantDeleting    bool
		errText         string
		wantCacheKept   bool
		wantPollerCalls int
	}{
		{
			name:         "ReachesDesiredState",
			desiredState: StateAvailable,
			state:        StateAvailable,
			cachedPoller: &fakePollerResponse{},
			assertErr:    assert.NoError,
			wantState:    StateAvailable,
		},
		{
			name:         "DeletedWhenNotFound",
			desiredState: StateDeleted,
			response:     new(armError(http.StatusNotFound, "ResourceNotFound", "gone")),
			cachedPoller: &fakePollerResponse{},
			assertErr:    assert.NoError,
			wantState:    StateDeleted,
		},
		{
			name:            "AbortStateUsesPollerError",
			desiredState:    StateAvailable,
			abortStates:     []string{StateError},
			state:           StateError,
			cachedPoller:    &fakePollerResponse{err: fmt.Errorf("pool CP1 is full")},
			assertErr:       assert.Error,
			wantState:       StateError,
			errText:         "pool CP1 is full",
			wantPollerCalls: 1,
		},
		{
			name:            "AbortStateWithoutPollerError",
			desiredState:    StateAvailable,
			abortStates:     []string{StateError},
			state:           StateError,
			cachedPoller:    &fakePollerResponse{},
			assertErr:       assert.Error,
			wantState:       StateError,
			wantTerminal:    true,
			errText:         "volume state is Failed, not Succeeded",
			wantPollerCalls: 1,
		},
		{
			name:          "StillDeletingTimesOut",
			desiredState:  StateDeleted,
			abortStates:   []string{StateError},
			state:         StateDeleting,
			cachedPoller:  &fakePollerResponse{},
			assertErr:     assert.Error,
			wantState:     StateDeleting,
			wantDeleting:  true,
			errText:       "volume state is Deleting, not " + StateDeleted,
			wantCacheKept: true,
		},
		{
			name:          "WrongStateTimesOut",
			desiredState:  StateAvailable,
			abortStates:   []string{StateError},
			state:         StateCreating,
			cachedPoller:  &fakePollerResponse{},
			assertErr:     assert.Error,
			wantState:     StateCreating,
			errText:       "volume state is Creating, not Succeeded",
			wantCacheKept: true,
		},
		{
			name:          "LookupErrorTimesOut",
			desiredState:  StateAvailable,
			response:      new(armError(http.StatusForbidden, "AuthorizationFailed", "no access")),
			cachedPoller:  &fakePollerResponse{},
			assertErr:     assert.Error,
			wantState:     "",
			errText:       "could not get volume status",
			wantCacheKept: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			isolateVolumePollerCache(t)
			server := newFakeARM(t)
			client := newFakeARMClient(t, server)
			pollerKey := PollerKey{ID: "token-1", Operation: Create}
			require.NoError(t, VolumePollerCache.Put(&pollerKey, tt.cachedPoller), "the poller must be cached")
			response := tt.response
			if response == nil {
				vol := fakeANFVolume("CP1", "vol1", "token-1")
				vol.Properties.ProvisioningState = new(tt.state)
				response = new(armModel(t, vol))
			}
			server.on(http.MethodGet, fakeVolumePath("CP1", "vol1"), *response)

			state, err := client.WaitForVolumeState(ctx, fakeFileSystem("vol1", "token-1"), tt.desiredState,
				tt.abortStates, fakeStateWaitTime, Create)

			tt.assertErr(t, err, "WaitForVolumeState must end with the desired state or the reason it was not reached")
			assert.Equal(t, tt.wantState, state, "the last observed volume state must be returned")
			assert.Equal(t, tt.wantTerminal, IsTerminalStateError(err), "only an abort state may be terminal")
			assert.Equal(t, tt.wantDeleting, errors.IsVolumeDeletingError(err),
				"only a volume still deleting may be reported as deleting")
			if tt.errText != "" {
				assert.ErrorContains(t, err, tt.errText, "the error must say why the state was not reached")
			}
			_, cached := VolumePollerCache.Get(pollerKey)
			assert.Equal(t, tt.wantCacheKept, cached,
				"the cached poller must be cleared once the wait reaches the desired or a terminal state")
			assert.Equal(t, tt.wantPollerCalls, tt.cachedPoller.calls,
				"the cached poller must be asked for the failure detail only on a terminal state")
		})
	}

	t.Run("ContextCanceled", func(t *testing.T) {
		isolateVolumePollerCache(t)
		server := newFakeARM(t)
		client := newFakeARMClient(t, server)
		canceledCtx, cancel := context.WithCancel(ctx)
		cancel()

		state, err := client.WaitForVolumeState(canceledCtx, fakeFileSystem("vol1", "token-1"), StateAvailable,
			nil, time.Hour, Create)

		assert.ErrorIs(t, err, context.Canceled, "a canceled context must stop the wait at once")
		assert.Empty(t, state, "no state was observed")
	})
}

// TestClient_CreateVolume pins the volume create request body, the poller cache entry, and the returned FileSystem.
func TestClient_CreateVolume(t *testing.T) {
	t.Run("AllOptions", func(t *testing.T) {
		isolateVolumePollerCache(t)
		server := newFakeARM(t)
		client := newFakeARMClient(t, server)
		server.on(http.MethodPut, fakeVolumePath("CP2", "vol1"), armAccepted())
		request := &FilesystemCreateRequest{
			ResourceGroup: "RG1", NetAppAccount: "NA1", CapacityPool: "CP2", Name: "vol1",
			SubnetID:      "subnet-id-1",
			CreationToken: "token-1",
			ExportPolicy: ExportPolicy{Rules: []ExportRule{{
				RuleIndex: 1, AllowedClients: "0.0.0.0/0", Nfsv3: true, UnixReadWrite: true,
			}}},
			Labels:             map[string]string{"trident": "managed"},
			ProtocolTypes:      []string{"NFSv3"},
			QuotaInBytes:       53687091200,
			SnapshotDirectory:  true,
			SnapshotID:         "snapshot-id-1",
			UnixPermissions:    "0770",
			NetworkFeatures:    NetworkFeaturesStandard,
			KerberosEnabled:    true,
			KeyVaultEndpointID: "kv-endpoint-1",
			Zone:               "3",
			MaxThroughput:      new(float32(128)),
		}

		fs, err := client.CreateVolume(ctx, request)

		require.NoError(t, err, "an accepted create must succeed")
		sent := server.sent(http.MethodPut, fakeVolumePath("CP2", "vol1"))
		require.Len(t, sent, 1, "exactly one create request must be sent")
		var body netapp.Volume
		require.NoError(t, json.Unmarshal([]byte(sent[0].body), &body), "the create body must be a volume")
		assert.Equal(t, fakeARMLocation, DerefString(body.Location), "the location must come from the capacity pool")
		assert.Equal(t, "managed", DerefString(body.Tags["trident"]), "labels must be sent as tags")
		assert.Equal(t, []string{"3"}, DerefStringPtrArray(body.Zones), "the zone must be sent when set")
		props := body.Properties
		require.NotNil(t, props, "the create body must carry properties")
		assert.Equal(t, netapp.ServiceLevelStandard, *props.ServiceLevel,
			"the service level must come from the capacity pool")
		assert.Equal(t, "token-1", DerefString(props.CreationToken), "the creation token must be sent")
		assert.Equal(t, int64(53687091200), DerefInt64(props.UsageThreshold), "the quota must be sent")
		assert.Equal(t, "subnet-id-1", DerefString(props.SubnetID), "the subnet must be sent")
		assert.Equal(t, []string{"NFSv3"}, DerefStringPtrArray(props.ProtocolTypes), "the protocols must be sent")
		assert.True(t, DerefBool(props.SnapshotDirectoryVisible), "snapshot directory visibility must be sent")
		assert.True(t, DerefBool(props.KerberosEnabled), "kerberos must be sent")
		assert.Equal(t, netapp.NetworkFeaturesStandard, *props.NetworkFeatures, "network features must be sent")
		assert.Equal(t, "snapshot-id-1", DerefString(props.SnapshotID), "a clone must send its source snapshot")
		assert.Equal(t, "0770", DerefString(props.UnixPermissions), "unix permissions must be sent when set")
		require.NotNil(t, props.EncryptionKeySource, "a key vault volume must send its encryption key source")
		assert.Equal(t, netapp.EncryptionKeySource(EncryptionKeyVault), *props.EncryptionKeySource,
			"a key vault endpoint must select key vault encryption")
		assert.Equal(t, "kv-endpoint-1", DerefString(props.KeyVaultPrivateEndpointResourceID),
			"the key vault endpoint must be sent")
		assert.Equal(t, float32(128), DerefFloat32(props.ThroughputMibps), "the max throughput must be sent when set")
		require.NotNil(t, props.ExportPolicy, "the export policy must be sent")
		assert.Equal(t, []*netapp.ExportPolicyRule{{
			RuleIndex: new(int32(1)), AllowedClients: new("0.0.0.0/0"), Nfsv3: new(true), UnixReadWrite: new(true),
			UnixReadOnly: new(false), Cifs: new(false), Nfsv41: new(false),
			Kerberos5ReadOnly: new(false), Kerberos5ReadWrite: new(false), Kerberos5IReadOnly: new(false),
			Kerberos5IReadWrite: new(false), Kerberos5PReadOnly: new(false), Kerberos5PReadWrite: new(false),
		}}, props.ExportPolicy.Rules, "every field of the requested export rule must be sent")

		_, cached := VolumePollerCache.Get(PollerKey{ID: "token-1", Operation: Create})
		assert.True(t, cached, "the create poller must be cached under the creation token")

		require.NotNil(t, fs, "the new volume must be returned")
		assert.Equal(t, fakeVolumePath("CP2", "vol1"), fs.ID, "the returned ID must be forged from the request")
		assert.Equal(t, "RG1/NA1/CP2/vol1", fs.FullName, "the returned full name must match the request")
		assert.Equal(t, ServiceLevelStandard, fs.ServiceLevel, "the returned service level must be the pool's")
		assert.Equal(t, map[string]string{"trident": "managed"}, fs.Labels, "the returned labels must be the request's")
	})

	t.Run("MinimalRequestOmitsOptionalFields", func(t *testing.T) {
		isolateVolumePollerCache(t)
		server := newFakeARM(t)
		client := newFakeARMClient(t, server)
		server.on(http.MethodPut, fakeVolumePath("CP1", "vol2"), armAccepted())

		_, err := client.CreateVolume(ctx, &FilesystemCreateRequest{
			ResourceGroup: "RG1", NetAppAccount: "NA1", CapacityPool: "CP1", Name: "vol2", CreationToken: "token-2",
		})

		require.NoError(t, err, "a minimal create must succeed")
		sent := server.sent(http.MethodPut, fakeVolumePath("CP1", "vol2"))
		require.Len(t, sent, 1, "exactly one create request must be sent")
		var body netapp.Volume
		require.NoError(t, json.Unmarshal([]byte(sent[0].body), &body), "the create body must be a volume")
		require.NotNil(t, body.Properties, "the create body must carry properties")
		assert.Empty(t, body.Zones, "no zone may be sent when none is requested")
		assert.Nil(t, body.Properties.SnapshotID, "no snapshot may be sent for a new volume")
		assert.Nil(t, body.Properties.UnixPermissions, "no unix permissions may be sent when none are requested")
		assert.Nil(t, body.Properties.EncryptionKeySource, "no encryption key source may be sent without a key vault")
		assert.Nil(t, body.Properties.KeyVaultPrivateEndpointResourceID, "no key vault endpoint may be sent")
		assert.Nil(t, body.Properties.ThroughputMibps, "no throughput may be sent when none is requested")
		assert.Equal(t, netapp.ServiceLevelPremium, *body.Properties.ServiceLevel,
			"the service level must come from the capacity pool")
	})

	t.Run("UnknownCapacityPool", func(t *testing.T) {
		isolateVolumePollerCache(t)
		server := newFakeARM(t)
		client := newFakeARMClient(t, server)

		fs, err := client.CreateVolume(ctx, &FilesystemCreateRequest{
			ResourceGroup: "RG1", NetAppAccount: "NA1", CapacityPool: "CP9", Name: "vol1", CreationToken: "token-1",
		})

		assert.ErrorContains(t, err, "unknown capacity pool RG1/NA1/CP9", "an undiscovered pool must be rejected")
		assert.Nil(t, fs, "no volume may be returned")
		assert.Zero(t, server.requestCount(), "no create may be sent for an undiscovered pool")
	})

	t.Run("CreateRejected", func(t *testing.T) {
		isolateVolumePollerCache(t)
		server := newFakeARM(t)
		client := newFakeARMClient(t, server)
		server.on(http.MethodPut, fakeVolumePath("CP1", "vol1"),
			armError(http.StatusBadRequest, "InvalidSubnet", "subnet is not delegated"))

		fs, err := client.CreateVolume(ctx, &FilesystemCreateRequest{
			ResourceGroup: "RG1", NetAppAccount: "NA1", CapacityPool: "CP1", Name: "vol1", CreationToken: "token-1",
		})

		assert.ErrorContains(t, err, "InvalidSubnet", "a rejected create must return the Azure error")
		assert.Nil(t, fs, "no volume may be returned")
		_, cached := VolumePollerCache.Get(PollerKey{ID: "token-1", Operation: Create})
		assert.False(t, cached, "no poller may be cached for a rejected create")
	})
}

// TestClient_ModifyVolume pins which fields a modify changes and which read-only fields it clears.
func TestClient_ModifyVolume(t *testing.T) {
	kerberosRule := &ExportRule{
		Nfsv41: true, Kerberos5ReadWrite: true, Kerberos5ReadOnly: false, Kerberos5IReadWrite: true,
		Kerberos5IReadOnly: false, Kerberos5PReadWrite: true, Kerberos5PReadOnly: false,
	}
	// The volume's own rule, as fakeANFVolume returns it.
	currentANFRule := &netapp.ExportPolicyRule{
		RuleIndex: new(int32(1)), AllowedClients: new("10.0.0.0/24"), Nfsv41: new(true), UnixReadWrite: new(true),
	}
	// The volume's own rule with the kerberos fields of kerberosRule applied.
	kerberosANFRule := &netapp.ExportPolicyRule{
		RuleIndex: new(int32(1)), AllowedClients: new("10.0.0.0/24"), Nfsv41: new(true), UnixReadWrite: new(true),
		Kerberos5ReadWrite: new(true), Kerberos5ReadOnly: new(false), Kerberos5IReadWrite: new(true),
		Kerberos5IReadOnly: new(false), Kerberos5PReadWrite: new(true), Kerberos5PReadOnly: new(false),
	}

	tests := []struct {
		name            string
		kerberos        bool
		labels          map[string]string
		unixPermissions *string
		snapshotDir     *bool
		exportRule      *ExportRule
		wantTags        map[string]string
		wantUnixPerms   string
		wantSnapshotDir bool
		wantRule        *netapp.ExportPolicyRule
	}{
		{
			name:            "NothingRequested",
			wantTags:        map[string]string{"custom": "keep-me"},
			wantUnixPerms:   "0755",
			wantSnapshotDir: true,
		},
		{
			name:            "MergeLabelsKeepsCustomTags",
			labels:          map[string]string{"trident": "managed"},
			wantTags:        map[string]string{"custom": "keep-me", "trident": "managed"},
			wantUnixPerms:   "0755",
			wantSnapshotDir: true,
		},
		{
			name:            "LabelReplacesSameTag",
			labels:          map[string]string{"custom": "replaced"},
			wantTags:        map[string]string{"custom": "replaced"},
			wantUnixPerms:   "0755",
			wantSnapshotDir: true,
		},
		{
			name:            "UnixPermissionsAndSnapshotDir",
			unixPermissions: new("0700"),
			snapshotDir:     new(false),
			wantTags:        map[string]string{"custom": "keep-me"},
			wantUnixPerms:   "0700",
			wantSnapshotDir: false,
		},
		{
			name:            "KerberosVolumeGetsExportRule",
			kerberos:        true,
			exportRule:      kerberosRule,
			wantTags:        map[string]string{"custom": "keep-me"},
			wantUnixPerms:   "0755",
			wantSnapshotDir: true,
			wantRule:        kerberosANFRule,
		},
		{
			name:            "NonKerberosVolumeIgnoresExportRule",
			exportRule:      kerberosRule,
			wantTags:        map[string]string{"custom": "keep-me"},
			wantUnixPerms:   "0755",
			wantSnapshotDir: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := newFakeARM(t)
			client := newFakeARMClient(t, server)
			current := fakeANFVolume("CP1", "vol1", "token-1")
			current.Properties.KerberosEnabled = new(tt.kerberos)
			server.on(http.MethodGet, fakeVolumePath("CP1", "vol1"), armModel(t, current))
			server.on(http.MethodPut, fakeVolumePath("CP1", "vol1"), armAccepted())

			err := client.ModifyVolume(ctx, fakeFileSystem("vol1", "token-1"), tt.labels, tt.unixPermissions,
				tt.snapshotDir, tt.exportRule)

			require.NoError(t, err, "an accepted modify must succeed")
			sent := server.sent(http.MethodPut, fakeVolumePath("CP1", "vol1"))
			require.Len(t, sent, 1, "exactly one update must be sent")
			var body netapp.Volume
			require.NoError(t, json.Unmarshal([]byte(sent[0].body), &body), "the update body must be a volume")
			require.NotNil(t, body.Properties, "the update body must carry properties")
			tags := make(map[string]string)
			for k, v := range body.Tags {
				tags[k] = DerefString(v)
			}
			assert.Equal(t, tt.wantTags, tags, "labels must be merged over the volume's existing tags")
			assert.Equal(t, tt.wantUnixPerms, DerefString(body.Properties.UnixPermissions),
				"unix permissions must change only when requested")
			assert.Equal(t, tt.wantSnapshotDir, DerefBool(body.Properties.SnapshotDirectoryVisible),
				"snapshot directory visibility must change only when requested")
			wantRule := tt.wantRule
			if wantRule == nil {
				wantRule = currentANFRule
			}
			require.NotNil(t, body.Properties.ExportPolicy, "the export policy must be kept")
			assert.Equal(t, []*netapp.ExportPolicyRule{wantRule}, body.Properties.ExportPolicy.Rules,
				"the export rule must change, and fully, only on a kerberos volume given a rule")
			require.NotNil(t, body.Properties.ServiceLevel, "the service level must be sent cleared")
			assert.Empty(t, *body.Properties.ServiceLevel, "the service level must be cleared so it is not changed")
			assert.Nil(t, body.Properties.ProvisioningState, "the provisioning state must not be sent")
			assert.Nil(t, body.Properties.MountTargets, "the mount targets must not be sent")
			assert.Nil(t, body.Properties.ThroughputMibps, "the throughput must not be sent")
			assert.Nil(t, body.Properties.BaremetalTenantID, "the baremetal tenant must not be sent")
		})
	}

	t.Run("GetFails", func(t *testing.T) {
		server := newFakeARM(t)
		client := newFakeARMClient(t, server)
		server.on(http.MethodGet, fakeVolumePath("CP1", "vol1"),
			armError(http.StatusNotFound, "ResourceNotFound", "volume vol1 not found"))

		err := client.ModifyVolume(ctx, fakeFileSystem("vol1", "token-1"), map[string]string{"a": "b"}, nil, nil, nil)

		assert.ErrorContains(t, err, "couldn't get volume to modify", "a failed read must stop the modify")
		assert.Empty(t, server.sent(http.MethodPut, fakeVolumePath("CP1", "vol1")), "no update may be sent")
	})

	t.Run("UpdateRejected", func(t *testing.T) {
		server := newFakeARM(t)
		client := newFakeARMClient(t, server)
		server.on(http.MethodGet, fakeVolumePath("CP1", "vol1"), armModel(t, fakeANFVolume("CP1", "vol1", "token-1")))
		server.on(http.MethodPut, fakeVolumePath("CP1", "vol1"),
			armError(http.StatusConflict, "Conflict", "volume is busy"))

		err := client.ModifyVolume(ctx, fakeFileSystem("vol1", "token-1"), map[string]string{"a": "b"}, nil, nil, nil)

		assert.ErrorContains(t, err, "volume is busy", "a rejected update must return the Azure error")
	})
}

// TestClient_ResizeVolume pins that a resize sends the new quota and waits for the update to finish.
func TestClient_ResizeVolume(t *testing.T) {
	tests := []struct {
		name      string
		patch     fakeARMResponse
		poll      []fakeARMResponse
		finalGet  bool
		assertErr assert.ErrorAssertionFunc
		errText   string
	}{
		{
			name:      "Completes",
			patch:     armJSON(http.StatusOK, `{"properties":{"provisioningState":"Succeeded"}}`),
			assertErr: assert.NoError,
		},
		{
			name:      "CompletesAfterPolling",
			patch:     armAccepted(),
			poll:      []fakeARMResponse{armJSON(http.StatusOK, `{"status":"Succeeded"}`)},
			finalGet:  true,
			assertErr: assert.NoError,
		},
		{
			name:      "Rejected",
			patch:     armError(http.StatusBadRequest, "PoolSizeTooSmall", "pool CP1 is full"),
			assertErr: assert.Error,
			errText:   "PoolSizeTooSmall",
		},
		{
			name:  "FailsWhilePolling",
			patch: armAccepted(),
			poll: []fakeARMResponse{armJSON(http.StatusOK,
				`{"status":"Failed","error":{"code":"InternalError","message":"resize failed"}}`)},
			assertErr: assert.Error,
			errText:   "InternalError",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := newFakeARM(t)
			client := newFakeARMClient(t, server)
			server.on(http.MethodPatch, fakeVolumePath("CP1", "vol1"), tt.patch)
			if tt.poll != nil {
				server.on(http.MethodGet, fakeARMAsyncOperation, tt.poll...)
			}
			if tt.finalGet {
				server.on(http.MethodGet, fakeVolumePath("CP1", "vol1"),
					armModel(t, fakeANFVolume("CP1", "vol1", "token-1")))
			}

			err := client.ResizeVolume(ctx, fakeFileSystem("vol1", "token-1"), 214748364800)

			tt.assertErr(t, err, "ResizeVolume must wait for the resize outcome")
			if tt.errText != "" {
				assert.ErrorContains(t, err, tt.errText, "the error must carry the Azure error")
			}
			sent := server.sent(http.MethodPatch, fakeVolumePath("CP1", "vol1"))
			require.Len(t, sent, 1, "exactly one patch must be sent")
			var patch netapp.VolumePatch
			require.NoError(t, json.Unmarshal([]byte(sent[0].body), &patch), "the patch body must be a volume patch")
			assert.Equal(t, int64(214748364800), DerefInt64(patch.Properties.UsageThreshold),
				"the patch must carry the new size")
		})
	}
}

// TestClient_DeleteVolume pins that a delete is started once and an already deleted volume is not an error.
func TestClient_DeleteVolume(t *testing.T) {
	tests := []struct {
		name      string
		response  fakeARMResponse
		assertErr assert.ErrorAssertionFunc
		errText   string
	}{
		{name: "Accepted", response: armAccepted(), assertErr: assert.NoError},
		{
			name:      "AlreadyDeleted",
			response:  armError(http.StatusNotFound, "ResourceNotFound", "volume vol1 not found"),
			assertErr: assert.NoError,
		},
		{
			name:      "Rejected",
			response:  armError(http.StatusConflict, "VolumeHasChildren", "volume has replication"),
			assertErr: assert.Error,
			errText:   "VolumeHasChildren",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := newFakeARM(t)
			client := newFakeARMClient(t, server)
			server.on(http.MethodDelete, fakeVolumePath("CP1", "vol1"), tt.response)

			err := client.DeleteVolume(ctx, fakeFileSystem("vol1", "token-1"))

			tt.assertErr(t, err, "DeleteVolume must succeed unless Azure rejects the delete")
			if tt.errText != "" {
				assert.ErrorContains(t, err, tt.errText, "a rejection must return the Azure error")
			}
			assert.Len(t, server.sent(http.MethodDelete, fakeVolumePath("CP1", "vol1")), 1,
				"exactly one delete must be sent")
		})
	}
}

// TestNewSnapshotFromANFSnapshot pins the SDK snapshot to Snapshot conversion and each reason it is rejected.
func TestNewSnapshotFromANFSnapshot(t *testing.T) {
	client := newFakeARMClient(t, newFakeARM(t))
	created := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)

	t.Run("FullSnapshot", func(t *testing.T) {
		snapshot, err := client.newSnapshotFromANFSnapshot(ctx, fakeANFSnapshot("vol1", "snap1", created))

		require.NoError(t, err, "a complete snapshot must convert")
		assert.Equal(t, &Snapshot{
			ID:                fakeSnapshotPath("vol1", "snap1"),
			ResourceGroup:     "RG1",
			NetAppAccount:     "NA1",
			CapacityPool:      "CP1",
			Volume:            "vol1",
			Name:              "snap1",
			FullName:          "RG1/NA1/CP1/vol1/snap1",
			Location:          fakeARMLocation,
			Type:              "Microsoft.NetApp/netAppAccounts/capacityPools/volumes/snapshots",
			Created:           created,
			SnapshotID:        "snap-uuid-snap1",
			ProvisioningState: StateAvailable,
		}, snapshot, "every SDK field must map to the Snapshot")
	})

	t.Run("NoCreatedTime", func(t *testing.T) {
		anfSnapshot := fakeANFSnapshot("vol1", "snap1", created)
		anfSnapshot.Properties.Created = nil

		snapshot, err := client.newSnapshotFromANFSnapshot(ctx, anfSnapshot)

		require.NoError(t, err, "a snapshot without a created time must convert")
		assert.True(t, snapshot.Created.IsZero(), "a missing created time must stay zero")
	})

	tests := []struct {
		name    string
		mutate  func(*netapp.Snapshot)
		errText string
	}{
		{name: "NilID", mutate: func(s *netapp.Snapshot) { s.ID = nil }, errText: "snapshot ID may not be nil"},
		{name: "BadID", mutate: func(s *netapp.Snapshot) { s.ID = new("/bad/snapshot") }, errText: "/bad/snapshot"},
		{name: "NilLocation", mutate: func(s *netapp.Snapshot) { s.Location = nil }, errText: "has no location"},
		{name: "NilProperties", mutate: func(s *netapp.Snapshot) { s.Properties = nil }, errText: "has no properties"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			anfSnapshot := fakeANFSnapshot("vol1", "snap1", created)
			tt.mutate(anfSnapshot)

			snapshot, err := client.newSnapshotFromANFSnapshot(ctx, anfSnapshot)

			assert.ErrorContains(t, err, tt.errText, "an incomplete snapshot must be rejected with the reason")
			assert.Nil(t, snapshot, "no Snapshot may be returned for an incomplete snapshot")
		})
	}
}

// TestClient_SnapshotsForVolume pins that every snapshot of a volume is listed and any error fails the list.
func TestClient_SnapshotsForVolume(t *testing.T) {
	created := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	broken := fakeANFSnapshot("vol1", "snap2", created)
	broken.Properties = nil

	tests := []struct {
		name      string
		response  fakeARMResponse
		assertErr assert.ErrorAssertionFunc
		wantNames []string
		errText   string
	}{
		{
			name: "Lists",
			response: armModel(t, netapp.SnapshotsList{Value: []*netapp.Snapshot{
				fakeANFSnapshot("vol1", "snap1", created), fakeANFSnapshot("vol1", "snap2", created),
			}}),
			assertErr: assert.NoError,
			wantNames: []string{"snap1", "snap2"},
		},
		{
			name:      "ListError",
			response:  armError(http.StatusForbidden, "AuthorizationFailed", "no access"),
			assertErr: assert.Error,
			errText:   "error iterating snapshots",
		},
		{
			name: "ConversionError",
			response: armModel(t, netapp.SnapshotsList{Value: []*netapp.Snapshot{
				fakeANFSnapshot("vol1", "snap1", created), broken,
			}}),
			assertErr: assert.Error,
			errText:   "has no properties",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := newFakeARM(t)
			client := newFakeARMClient(t, server)
			server.on(http.MethodGet, fakeVolumePath("CP1", "vol1")+"/snapshots", tt.response)

			snapshots, err := client.SnapshotsForVolume(ctx, fakeFileSystem("vol1", "token-1"))

			tt.assertErr(t, err, "SnapshotsForVolume must list snapshots or return the error")
			if tt.errText != "" {
				assert.ErrorContains(t, err, tt.errText, "the error must say why the list failed")
				assert.Nil(t, snapshots, "no partial snapshot list may be returned")
				return
			}
			require.NotNil(t, snapshots, "the snapshot list must be returned")
			names := make([]string, 0)
			for _, s := range *snapshots {
				names = append(names, s.Name)
			}
			assert.Equal(t, tt.wantNames, names, "every snapshot of the volume must be returned in order")
		})
	}
}

// TestClient_SnapshotForVolume pins the lookup of one snapshot and the not-found translation.
func TestClient_SnapshotForVolume(t *testing.T) {
	tests := []struct {
		name         string
		response     fakeARMResponse
		assertErr    assert.ErrorAssertionFunc
		wantNotFound bool
		errText      string
	}{
		{
			name:      "Found",
			response:  armModel(t, fakeANFSnapshot("vol1", "snap1", time.Time{})),
			assertErr: assert.NoError,
		},
		{
			name:         "NotFound",
			response:     armError(http.StatusNotFound, "ResourceNotFound", "snapshot snap1 not found"),
			assertErr:    assert.Error,
			wantNotFound: true,
			errText:      "snapshot snap1 not found",
		},
		{
			name:      "OtherError",
			response:  armError(http.StatusForbidden, "AuthorizationFailed", "no access"),
			assertErr: assert.Error,
			errText:   "AuthorizationFailed",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := newFakeARM(t)
			client := newFakeARMClient(t, server)
			server.on(http.MethodGet, fakeSnapshotPath("vol1", "snap1"), tt.response)

			snapshot, err := client.SnapshotForVolume(ctx, fakeFileSystem("vol1", "token-1"), "snap1")

			tt.assertErr(t, err, "SnapshotForVolume must return the snapshot or the lookup error")
			assert.Equal(t, tt.wantNotFound, errors.IsNotFoundError(err), "only a 404 may be reported as not found")
			if tt.errText != "" {
				assert.ErrorContains(t, err, tt.errText, "the error must say why the lookup failed")
				assert.Nil(t, snapshot, "no snapshot may be returned on error")
				return
			}
			require.NotNil(t, snapshot, "the snapshot must be returned")
			assert.Equal(t, "RG1/NA1/CP1/vol1/snap1", snapshot.FullName, "the requested snapshot must be returned")
		})
	}
}

// TestClient_WaitForSnapshotState pins each way the snapshot state wait ends.
func TestClient_WaitForSnapshotState(t *testing.T) {
	tests := []struct {
		name         string
		desiredState string
		abortStates  []string
		state        string
		response     *fakeARMResponse
		assertErr    assert.ErrorAssertionFunc
		wantTerminal bool
		errText      string
	}{
		{name: "ReachesDesiredState", desiredState: StateAvailable, state: StateAvailable, assertErr: assert.NoError},
		{
			name:         "DeletedWhenNotFound",
			desiredState: StateDeleted,
			response:     new(armError(http.StatusNotFound, "ResourceNotFound", "gone")),
			assertErr:    assert.NoError,
		},
		{
			name:         "AbortState",
			desiredState: StateAvailable,
			abortStates:  []string{StateError},
			state:        StateError,
			assertErr:    assert.Error,
			wantTerminal: true,
			errText:      "snapshot state is Failed, not Succeeded",
		},
		{
			name:         "WrongStateTimesOut",
			desiredState: StateAvailable,
			abortStates:  []string{StateError},
			state:        StateCreating,
			assertErr:    assert.Error,
			errText:      "snapshot state is Creating, not Succeeded",
		},
		{
			name:         "LookupErrorTimesOut",
			desiredState: StateAvailable,
			response:     new(armError(http.StatusForbidden, "AuthorizationFailed", "no access")),
			assertErr:    assert.Error,
			errText:      "could not get snapshot status",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := newFakeARM(t)
			client := newFakeARMClient(t, server)
			response := tt.response
			if response == nil {
				anfSnapshot := fakeANFSnapshot("vol1", "snap1", time.Time{})
				anfSnapshot.Properties.ProvisioningState = new(tt.state)
				response = new(armModel(t, anfSnapshot))
			}
			server.on(http.MethodGet, fakeSnapshotPath("vol1", "snap1"), *response)

			err := client.WaitForSnapshotState(ctx, &Snapshot{Name: "snap1"}, fakeFileSystem("vol1", "token-1"),
				tt.desiredState, tt.abortStates, fakeStateWaitTime)

			tt.assertErr(t, err, "WaitForSnapshotState must end with the desired state or the reason it was not")
			assert.Equal(t, tt.wantTerminal, IsTerminalStateError(err), "only an abort state may be terminal")
			if tt.errText != "" {
				assert.ErrorContains(t, err, tt.errText, "the error must say why the state was not reached")
			}
		})
	}

	t.Run("ContextCanceled", func(t *testing.T) {
		client := newFakeARMClient(t, newFakeARM(t))
		canceledCtx, cancel := context.WithCancel(ctx)
		cancel()

		err := client.WaitForSnapshotState(canceledCtx, &Snapshot{Name: "snap1"}, fakeFileSystem("vol1", "token-1"),
			StateAvailable, nil, time.Hour)

		assert.ErrorIs(t, err, context.Canceled, "a canceled context must stop the wait at once")
	})
}

// TestClient_CreateSnapshot pins the snapshot create request and the Snapshot forged from it.
func TestClient_CreateSnapshot(t *testing.T) {
	t.Run("Accepted", func(t *testing.T) {
		server := newFakeARM(t)
		client := newFakeARMClient(t, server)
		server.on(http.MethodPut, fakeSnapshotPath("vol1", "snap1"), armAccepted())

		snapshot, err := client.CreateSnapshot(ctx, fakeFileSystem("vol1", "token-1"), "snap1")

		require.NoError(t, err, "an accepted snapshot create must succeed")
		sent := server.sent(http.MethodPut, fakeSnapshotPath("vol1", "snap1"))
		require.Len(t, sent, 1, "exactly one snapshot create must be sent")
		var body netapp.Snapshot
		require.NoError(t, json.Unmarshal([]byte(sent[0].body), &body), "the create body must be a snapshot")
		assert.Equal(t, fakeARMLocation, DerefString(body.Location),
			"the snapshot must be created in the volume's location")
		assert.Equal(t, &Snapshot{
			ID:            fakeSnapshotPath("vol1", "snap1"),
			ResourceGroup: "RG1",
			NetAppAccount: "NA1",
			CapacityPool:  "CP1",
			Volume:        "vol1",
			Name:          "snap1",
			FullName:      "RG1/NA1/CP1/vol1/snap1",
			Location:      fakeARMLocation,
		}, snapshot, "the returned snapshot must be forged from the request")
	})

	t.Run("Rejected", func(t *testing.T) {
		server := newFakeARM(t)
		client := newFakeARMClient(t, server)
		server.on(http.MethodPut, fakeSnapshotPath("vol1", "snap1"),
			armError(http.StatusConflict, "SnapshotLimitReached", "too many snapshots"))

		snapshot, err := client.CreateSnapshot(ctx, fakeFileSystem("vol1", "token-1"), "snap1")

		assert.ErrorContains(t, err, "SnapshotLimitReached", "a rejected create must return the Azure error")
		assert.Nil(t, snapshot, "no snapshot may be returned")
	})
}

// TestClient_RestoreSnapshot pins that a restore reverts the volume to the snapshot's ID.
func TestClient_RestoreSnapshot(t *testing.T) {
	snapshot := &Snapshot{Name: "snap1", ID: fakeSnapshotPath("vol1", "snap1")}

	tests := []struct {
		name      string
		response  fakeARMResponse
		assertErr assert.ErrorAssertionFunc
		errText   string
	}{
		{name: "Accepted", response: armAccepted(), assertErr: assert.NoError},
		{
			name:      "Rejected",
			response:  armError(http.StatusBadRequest, "RevertNotAllowed", "newer snapshots exist"),
			assertErr: assert.Error,
			errText:   "RevertNotAllowed",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := newFakeARM(t)
			client := newFakeARMClient(t, server)
			server.on(http.MethodPost, fakeVolumePath("CP1", "vol1")+"/revert", tt.response)

			err := client.RestoreSnapshot(ctx, fakeFileSystem("vol1", "token-1"), snapshot)

			tt.assertErr(t, err, "RestoreSnapshot must succeed unless Azure rejects the revert")
			if tt.errText != "" {
				assert.ErrorContains(t, err, tt.errText, "a rejection must return the Azure error")
			}
			sent := server.sent(http.MethodPost, fakeVolumePath("CP1", "vol1")+"/revert")
			require.Len(t, sent, 1, "exactly one revert must be sent")
			var body netapp.VolumeRevert
			require.NoError(t, json.Unmarshal([]byte(sent[0].body), &body), "the revert body must be a volume revert")
			assert.Equal(t, snapshot.ID, DerefString(body.SnapshotID), "the revert must name the snapshot by its ID")
		})
	}
}

// TestClient_DeleteSnapshot pins that a snapshot delete is started once and a missing snapshot is not an error.
func TestClient_DeleteSnapshot(t *testing.T) {
	tests := []struct {
		name      string
		response  fakeARMResponse
		assertErr assert.ErrorAssertionFunc
		errText   string
	}{
		{name: "Accepted", response: armAccepted(), assertErr: assert.NoError},
		{
			name:      "AlreadyDeleted",
			response:  armError(http.StatusNotFound, "ResourceNotFound", "snapshot snap1 not found"),
			assertErr: assert.NoError,
		},
		{
			name:      "Rejected",
			response:  armError(http.StatusConflict, "SnapshotInUse", "snapshot has clones"),
			assertErr: assert.Error,
			errText:   "SnapshotInUse",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := newFakeARM(t)
			client := newFakeARMClient(t, server)
			server.on(http.MethodDelete, fakeSnapshotPath("vol1", "snap1"), tt.response)

			err := client.DeleteSnapshot(ctx, fakeFileSystem("vol1", "token-1"), &Snapshot{Name: "snap1"})

			tt.assertErr(t, err, "DeleteSnapshot must succeed unless Azure rejects the delete")
			if tt.errText != "" {
				assert.ErrorContains(t, err, tt.errText, "a rejection must return the Azure error")
			}
			assert.Len(t, server.sent(http.MethodDelete, fakeSnapshotPath("vol1", "snap1")), 1,
				"exactly one delete must be sent")
		})
	}
}

// TestIsANFTooManyRequestsError pins that only an SDK response error with status 429 counts as throttling.
func TestIsANFTooManyRequestsError(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "Nil", err: nil, want: false},
		{name: "TooManyRequests", err: &azcore.ResponseError{RawResponse: &http.Response{StatusCode: 429}}, want: true},
		{name: "OtherStatus", err: &azcore.ResponseError{RawResponse: &http.Response{StatusCode: 503}}, want: false},
		{name: "NoRawResponse", err: &azcore.ResponseError{}, want: false},
		{name: "NotAnSDKError", err: fmt.Errorf("429 too many requests"), want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, IsANFTooManyRequestsError(tt.err),
				"only an SDK response error with status 429 is throttling")
		})
	}
}

// TestStringPtrArrays pins the conversions between string slices and slices of string pointers.
func TestStringPtrArrays(t *testing.T) {
	assert.Equal(t, []*string{}, CreateStringPtrArray(nil), "a nil slice must become an empty pointer slice")
	pointers := CreateStringPtrArray([]string{"a", "b"})
	require.Len(t, pointers, 2, "each string must get a pointer")
	assert.NotSame(t, pointers[0], pointers[1], "each string must get its own pointer")
	assert.Equal(t, []string{"a", "b"}, DerefStringPtrArray(pointers), "pointers must dereference to the strings")
	assert.Equal(t, []string{"a", ""}, DerefStringPtrArray([]*string{new("a"), nil}),
		"a nil pointer must dereference to an empty string")
	assert.Equal(t, []string{}, DerefStringPtrArray(nil), "a nil pointer slice must become an empty slice")
}

// TestDerefNetworkFeatures pins that a nil network features pointer dereferences to an empty string.
func TestDerefNetworkFeatures(t *testing.T) {
	assert.Empty(t, DerefNetworkFeatures(nil), "nil network features must dereference to an empty string")
	assert.Equal(t, NetworkFeaturesBasic, DerefNetworkFeatures(new(netapp.NetworkFeaturesBasic)),
		"network features must dereference to their value")
}
