// Copyright 2023 NetApp, Inc. All Rights Reserved.

package api

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand"
	"net/http"
	"strings"
	"testing"
	"time"

	resourcegraph "github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resourcegraph/armresourcegraph"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netapp/trident/storage"
)

var ctx = context.TODO()

func commitTestDiscovery(
	r *AzureResources,
	rgMap map[string]*ResourceGroup,
	naMap map[string]*NetAppAccount,
	cpMap map[string]*CapacityPool,
	vnMap map[string]*VirtualNetwork,
	snMap map[string]*Subnet,
) {
	r.m.Lock()
	defer r.m.Unlock()
	r.newDiscoveryUpdater()(time.Now(), nil, rgMap, naMap, cpMap, vnMap, snMap)
}

func getFakeSDK() *Client {
	// Enable tests with randomness
	rand.Seed(time.Now().UnixNano())

	sdk := &Client{
		config: &ClientConfig{
			SubscriptionID:  "mySubscription",
			Location:        "myLocation",
			DebugTraceFlags: map[string]bool{"method": true, "api": true, "discovery": true},
		},
		sdkClient: &AzureClient{
			resources: newAzureResources(),
		},
	}

	// RG1:
	//   NA1:
	//     CP1 (ultra)
	//     CP2 (premium)
	//   NA2:
	//     CP1 (ultra)
	//     CP2 (premium)
	//   VN1:
	//     SN1
	//   VN2:
	//     SN2
	//     SN3
	// RG2:
	//   NA1:
	//     CP1 (ultra)
	//     CP2 (premium)
	//   NA2:
	//     CP3 (standard)
	//   VN1:
	//     SN1
	//   VN2:
	//     SN2
	//   VN3:
	//     SN3

	// Resource groups
	rgMap := make(map[string]*ResourceGroup)

	RG1 := &ResourceGroup{
		Name: "RG1",
	}
	rgMap[RG1.Name] = RG1

	RG2 := &ResourceGroup{
		Name: "RG2",
	}
	rgMap[RG2.Name] = RG2

	// NetApp accounts
	naMap := make(map[string]*NetAppAccount)

	RG1_NA1 := &NetAppAccount{
		ResourceGroup: "RG1",
		Name:          "NA1",
		FullName:      "RG1/NA1",
		Location:      "myLocation",
	}
	naMap[RG1_NA1.FullName] = RG1_NA1

	RG1_NA2 := &NetAppAccount{
		ResourceGroup: "RG1",
		Name:          "NA2",
		FullName:      "RG1/NA2",
		Location:      "myLocation",
	}
	naMap[RG1_NA2.FullName] = RG1_NA2

	RG2_NA1 := &NetAppAccount{
		ResourceGroup: "RG2",
		Name:          "NA1",
		FullName:      "RG2/NA1",
		Location:      "myLocation",
	}
	naMap[RG2_NA1.FullName] = RG2_NA1

	RG2_NA2 := &NetAppAccount{
		ResourceGroup: "RG2",
		Name:          "NA2",
		FullName:      "RG2/NA2",
		Location:      "myLocation",
	}
	naMap[RG2_NA2.FullName] = RG2_NA2

	// Capacity pools
	cpMap := make(map[string]*CapacityPool)

	RG1_NA1_CP1 := &CapacityPool{
		ResourceGroup:     "RG1",
		NetAppAccount:     "NA1",
		Name:              "CP1",
		FullName:          "RG1/NA1/CP1",
		Location:          "myLocation",
		ServiceLevel:      ServiceLevelUltra,
		QosType:           QOSAuto,
		ProvisioningState: "Auto",
	}
	cpMap[RG1_NA1_CP1.FullName] = RG1_NA1_CP1

	RG1_NA1_CP2 := &CapacityPool{
		ResourceGroup:     "RG1",
		NetAppAccount:     "NA1",
		Name:              "CP2",
		FullName:          "RG1/NA1/CP2",
		Location:          "myLocation",
		ServiceLevel:      ServiceLevelPremium,
		QosType:           QOSAuto,
		ProvisioningState: "Auto",
	}
	cpMap[RG1_NA1_CP2.FullName] = RG1_NA1_CP2

	RG1_NA2_CP1 := &CapacityPool{
		ResourceGroup:     "RG1",
		NetAppAccount:     "NA2",
		Name:              "CP1",
		FullName:          "RG1/NA2/CP1",
		Location:          "myLocation",
		ServiceLevel:      ServiceLevelUltra,
		QosType:           QOSAuto,
		ProvisioningState: StateAvailable,
	}
	cpMap[RG1_NA2_CP1.FullName] = RG1_NA2_CP1

	RG1_NA2_CP2 := &CapacityPool{
		ResourceGroup:     "RG1",
		NetAppAccount:     "NA2",
		Name:              "CP2",
		FullName:          "RG1/NA2/CP2",
		Location:          "myLocation",
		ServiceLevel:      ServiceLevelPremium,
		QosType:           QOSAuto,
		ProvisioningState: StateAvailable,
	}
	cpMap[RG1_NA2_CP2.FullName] = RG1_NA2_CP2

	RG2_NA1_CP1 := &CapacityPool{
		ResourceGroup:     "RG2",
		NetAppAccount:     "NA1",
		Name:              "CP1",
		FullName:          "RG2/NA1/CP1",
		Location:          "myLocation",
		ServiceLevel:      ServiceLevelUltra,
		QosType:           QOSManual,
		ProvisioningState: StateAvailable,
	}
	cpMap[RG2_NA1_CP1.FullName] = RG2_NA1_CP1

	RG2_NA1_CP2 := &CapacityPool{
		ResourceGroup:     "RG2",
		NetAppAccount:     "NA1",
		Name:              "CP2",
		FullName:          "RG2/NA1/CP2",
		Location:          "myLocation",
		ServiceLevel:      ServiceLevelPremium,
		QosType:           QOSManual,
		ProvisioningState: StateAvailable,
	}
	cpMap[RG2_NA1_CP2.FullName] = RG2_NA1_CP2

	RG2_NA2_CP3 := &CapacityPool{
		ResourceGroup:     "RG2",
		NetAppAccount:     "NA2",
		Name:              "CP3",
		FullName:          "RG2/NA2/CP3",
		Location:          "myLocation",
		ServiceLevel:      ServiceLevelStandard,
		QosType:           QOSManual,
		ProvisioningState: StateAvailable,
	}
	cpMap[RG2_NA2_CP3.FullName] = RG2_NA2_CP3

	// Virtual networks
	vnMap := make(map[string]*VirtualNetwork)

	RG1_VN1 := &VirtualNetwork{
		ResourceGroup: "RG1",
		Name:          "VN1",
		FullName:      "RG1/VN1",
		Location:      "myLocation",
	}
	vnMap[RG1_VN1.FullName] = RG1_VN1

	RG1_VN2 := &VirtualNetwork{
		ResourceGroup: "RG1",
		Name:          "VN2",
		FullName:      "RG1/VN2",
		Location:      "myLocation",
	}
	vnMap[RG1_VN2.FullName] = RG1_VN2

	RG2_VN1 := &VirtualNetwork{
		ResourceGroup: "RG2",
		Name:          "VN1",
		FullName:      "RG2/VN1",
		Location:      "myLocation",
	}
	vnMap[RG2_VN1.FullName] = RG2_VN1

	RG2_VN2 := &VirtualNetwork{
		ResourceGroup: "RG2",
		Name:          "VN2",
		FullName:      "RG2/VN2",
		Location:      "myLocation",
	}
	vnMap[RG2_VN2.FullName] = RG2_VN2

	RG2_VN3 := &VirtualNetwork{
		ResourceGroup: "RG2",
		Name:          "VN3",
		FullName:      "RG2/VN3",
		Location:      "myLocation",
	}
	vnMap[RG2_VN3.FullName] = RG2_VN3

	// Subnets
	snMap := make(map[string]*Subnet)

	RG1_VN1_SN1 := &Subnet{
		ResourceGroup:  "RG1",
		VirtualNetwork: "VN1",
		Name:           "SN1",
		FullName:       "RG1/VN1/SN1",
		Location:       "myLocation",
	}
	snMap[RG1_VN1_SN1.FullName] = RG1_VN1_SN1

	RG1_VN2_SN2 := &Subnet{
		ResourceGroup:  "RG1",
		VirtualNetwork: "VN2",
		Name:           "SN2",
		FullName:       "RG1/VN2/SN2",
		Location:       "myLocation",
	}
	snMap[RG1_VN2_SN2.FullName] = RG1_VN2_SN2

	RG1_VN2_SN3 := &Subnet{
		ResourceGroup:  "RG1",
		VirtualNetwork: "VN2",
		Name:           "SN3",
		FullName:       "RG1/VN2/SN3",
		Location:       "myLocation",
	}
	snMap[RG1_VN2_SN3.FullName] = RG1_VN2_SN3

	RG2_VN1_SN1 := &Subnet{
		ResourceGroup:  "RG2",
		VirtualNetwork: "VN1",
		Name:           "SN1",
		FullName:       "RG2/VN1/SN1",
		Location:       "myLocation",
	}
	snMap[RG2_VN1_SN1.FullName] = RG2_VN1_SN1

	RG2_VN2_SN2 := &Subnet{
		ResourceGroup:  "RG2",
		VirtualNetwork: "VN2",
		Name:           "SN2",
		FullName:       "RG2/VN2/SN2",
		Location:       "myLocation",
	}
	snMap[RG2_VN2_SN2.FullName] = RG2_VN2_SN2

	RG2_VN3_SN3 := &Subnet{
		ResourceGroup:  "RG2",
		VirtualNetwork: "VN3",
		Name:           "SN3",
		FullName:       "RG2/VN3/SN3",
		Location:       "myLocation",
	}
	snMap[RG2_VN3_SN3.FullName] = RG2_VN3_SN3

	commitTestDiscovery(sdk.sdkClient.resources, rgMap, naMap, cpMap, vnMap, snMap)

	return sdk
}

func TestCheckForUnsatisfiedPools_NoPools(t *testing.T) {
	sPool1 := storage.NewStoragePool(nil, "pool1")
	sPool2 := storage.NewStoragePool(nil, "pool2")

	sdk := getFakeSDK()
	sdk.sdkClient.resources.SetStoragePools(map[string]storage.Pool{"pool1": sPool1, "pool2": sPool2})

	result := sdk.checkForUnsatisfiedPools(ctx)

	assert.Zero(t, len(result), "expected no errors")
}

func TestCheckForUnsatisfiedPools_EmptyPools(t *testing.T) {
	sPool1 := storage.NewStoragePool(nil, "pool1")
	sPool1.InternalAttributes()[capacityPools] = ""
	sPool2 := storage.NewStoragePool(nil, "pool2")
	sPool2.InternalAttributes()[capacityPools] = ""

	sdk := getFakeSDK()
	sdk.sdkClient.resources.SetStoragePools(map[string]storage.Pool{"pool1": sPool1, "pool2": sPool2})

	result := sdk.checkForUnsatisfiedPools(ctx)

	assert.Zero(t, len(result), "expected no errors")
}

func TestCheckForUnsatisfiedPools_ValidPools(t *testing.T) {
	sPool1 := storage.NewStoragePool(nil, "pool1")
	sPool1.InternalAttributes()[capacityPools] = "RG1/NA1/CP1,RG1/NA1/CP2,CP3"
	sPool2 := storage.NewStoragePool(nil, "pool2")
	sPool2.InternalAttributes()[capacityPools] = "CP1,CP2"

	sdk := getFakeSDK()
	sdk.sdkClient.resources.SetStoragePools(map[string]storage.Pool{"pool1": sPool1, "pool2": sPool2})

	result := sdk.checkForUnsatisfiedPools(ctx)

	assert.Zero(t, len(result), "expected no errors")
}

func TestCheckForUnsatisfiedPools_OneInvalidPool(t *testing.T) {
	sPool1 := storage.NewStoragePool(nil, "pool1")
	sPool1.InternalAttributes()[capacityPools] = "RG1/NA1/CP1,RG1/NA1/CP2,CP4"
	sPool2 := storage.NewStoragePool(nil, "pool2")
	sPool2.InternalAttributes()[capacityPools] = "CP4"

	sdk := getFakeSDK()
	sdk.sdkClient.resources.SetStoragePools(map[string]storage.Pool{"pool1": sPool1, "pool2": sPool2})

	result := sdk.checkForUnsatisfiedPools(ctx)

	assert.Equal(t, 1, len(result), "expected no errors")
}

func TestCheckForUnsatisfiedPools_TwoInvalidPools(t *testing.T) {
	sPool1 := storage.NewStoragePool(nil, "pool1")
	sPool1.InternalAttributes()[serviceLevel] = ServiceLevelUltra
	sPool1.InternalAttributes()[capacityPools] = "CP2"
	sPool2 := storage.NewStoragePool(nil, "pool2")
	sPool2.InternalAttributes()[resourceGroups] = "RG1"
	sPool2.InternalAttributes()[netappAccounts] = "NA1"
	sPool2.InternalAttributes()[capacityPools] = "CP4"

	sdk := getFakeSDK()
	sdk.sdkClient.resources.SetStoragePools(map[string]storage.Pool{"pool1": sPool1, "pool2": sPool2})

	result := sdk.checkForUnsatisfiedPools(ctx)

	assert.Equal(t, 2, len(result), "expected no errors")
}

func TestCheckForNonexistentResourceGroups_NoPools(t *testing.T) {
	sdk := getFakeSDK()
	sdk.sdkClient.resources.SetStoragePools(make(map[string]storage.Pool))

	result := sdk.checkForNonexistentResourceGroups(ctx)

	assert.False(t, result, "expected no error")
}

func TestCheckForNonexistentResourceGroups_Empty(t *testing.T) {
	sPool := storage.NewStoragePool(nil, "pool")
	sPool.InternalAttributes()[resourceGroups] = ""

	sdk := getFakeSDK()
	sdk.sdkClient.resources.SetStoragePools(map[string]storage.Pool{"pool": sPool})

	result := sdk.checkForNonexistentResourceGroups(ctx)

	assert.False(t, result, "expected no error")
}

func TestCheckForNonexistentResourceGroups_OK(t *testing.T) {
	sPool := storage.NewStoragePool(nil, "pool")
	sPool.InternalAttributes()[resourceGroups] = "RG1,RG2"

	sdk := getFakeSDK()
	sdk.sdkClient.resources.SetStoragePools(map[string]storage.Pool{"pool": sPool})

	result := sdk.checkForNonexistentResourceGroups(ctx)

	assert.False(t, result, "expected no error")
}

func TestCheckForNonexistentResourceGroups_Missing(t *testing.T) {
	sPool := storage.NewStoragePool(nil, "pool")
	sPool.InternalAttributes()[resourceGroups] = "RG1,RG2,RG3"

	sdk := getFakeSDK()
	sdk.sdkClient.resources.SetStoragePools(map[string]storage.Pool{"pool": sPool})

	result := sdk.checkForNonexistentResourceGroups(ctx)

	assert.True(t, result, "expected error")
}

func TestCheckForNonexistentNetAppAccounts_NoPools(t *testing.T) {
	sdk := getFakeSDK()
	sdk.sdkClient.resources.SetStoragePools(make(map[string]storage.Pool))

	result := sdk.checkForNonexistentNetAppAccounts(ctx)

	assert.False(t, result, "expected no error")
}

func TestCheckForNonexistentNetAppAccounts_Empty(t *testing.T) {
	sPool := storage.NewStoragePool(nil, "pool")
	sPool.InternalAttributes()[netappAccounts] = ""

	sdk := getFakeSDK()
	sdk.sdkClient.resources.SetStoragePools(map[string]storage.Pool{"pool": sPool})

	result := sdk.checkForNonexistentNetAppAccounts(ctx)

	assert.False(t, result, "expected no error")
}

func TestCheckForNonexistentNetAppAccounts_OK(t *testing.T) {
	sPool := storage.NewStoragePool(nil, "pool")
	sPool.InternalAttributes()[netappAccounts] = "RG1/NA1,RG2/NA1,NA2"

	sdk := getFakeSDK()
	sdk.sdkClient.resources.SetStoragePools(map[string]storage.Pool{"pool": sPool})

	result := sdk.checkForNonexistentNetAppAccounts(ctx)

	assert.False(t, result, "expected no error")
}

func TestCheckForNonexistentNetAppAccounts_Missing(t *testing.T) {
	sPool := storage.NewStoragePool(nil, "pool")
	sPool.InternalAttributes()[netappAccounts] = "RG1/NA1,RG2/NA1,NA3"

	sdk := getFakeSDK()
	sdk.sdkClient.resources.SetStoragePools(map[string]storage.Pool{"pool": sPool})

	result := sdk.checkForNonexistentNetAppAccounts(ctx)

	assert.True(t, result, "expected error")
}

func TestCheckForNonexistentCapacityPools_NoPools(t *testing.T) {
	sdk := getFakeSDK()
	sdk.sdkClient.resources.SetStoragePools(make(map[string]storage.Pool))

	result := sdk.checkForNonexistentCapacityPools(ctx)

	assert.False(t, result, "expected no error")
}

func TestCheckForNonexistentCapacityPools_Empty(t *testing.T) {
	sPool := storage.NewStoragePool(nil, "pool")
	sPool.InternalAttributes()[capacityPools] = ""

	sdk := getFakeSDK()
	sdk.sdkClient.resources.SetStoragePools(map[string]storage.Pool{"pool": sPool})

	result := sdk.checkForNonexistentCapacityPools(ctx)

	assert.False(t, result, "expected no error")
}

func TestCheckForNonexistentCapacityPools_OK(t *testing.T) {
	sPool := storage.NewStoragePool(nil, "pool")
	sPool.InternalAttributes()[capacityPools] = "RG1/NA1/CP1,RG1/NA1/CP2,CP3"

	sdk := getFakeSDK()
	sdk.sdkClient.resources.SetStoragePools(map[string]storage.Pool{"pool": sPool})

	result := sdk.checkForNonexistentCapacityPools(ctx)

	assert.False(t, result, "expected no error")
}

func TestCheckForNonexistentCapacityPools_Missing(t *testing.T) {
	sPool := storage.NewStoragePool(nil, "pool")
	sPool.InternalAttributes()[capacityPools] = "RG1/NA1/CP1,RG1/NA1/CP2,CP4"

	sdk := getFakeSDK()
	sdk.sdkClient.resources.SetStoragePools(map[string]storage.Pool{"pool": sPool})

	result := sdk.checkForNonexistentCapacityPools(ctx)

	assert.True(t, result, "expected error")
}

func TestCheckForNonexistentVirtualNetworks_NoPools(t *testing.T) {
	sdk := getFakeSDK()
	sdk.sdkClient.resources.SetStoragePools(make(map[string]storage.Pool))

	result := sdk.checkForNonexistentVirtualNetworks(ctx)

	assert.False(t, result, "expected no error")
}

func TestCheckForNonexistentVirtualNetworks_Empty(t *testing.T) {
	sPool := storage.NewStoragePool(nil, "pool")
	sPool.InternalAttributes()[virtualNetwork] = ""

	sdk := getFakeSDK()
	sdk.sdkClient.resources.SetStoragePools(map[string]storage.Pool{"pool": sPool})

	result := sdk.checkForNonexistentVirtualNetworks(ctx)

	assert.False(t, result, "expected no error")
}

func TestCheckForNonexistentVirtualNetworks_OK(t *testing.T) {
	sPool := storage.NewStoragePool(nil, "pool")
	sPool.InternalAttributes()[virtualNetwork] = "RG1/VN1"

	sdk := getFakeSDK()
	sdk.sdkClient.resources.SetStoragePools(map[string]storage.Pool{"pool": sPool})

	result := sdk.checkForNonexistentVirtualNetworks(ctx)

	assert.False(t, result, "expected no error")
}

func TestCheckForNonexistentVirtualNetworks_Missing(t *testing.T) {
	sPool := storage.NewStoragePool(nil, "pool")
	sPool.InternalAttributes()[virtualNetwork] = "VN4"

	sdk := getFakeSDK()
	sdk.sdkClient.resources.SetStoragePools(map[string]storage.Pool{"pool": sPool})

	result := sdk.checkForNonexistentVirtualNetworks(ctx)

	assert.True(t, result, "expected error")
}

func TestCheckForNonexistentSubnets_NoPools(t *testing.T) {
	sdk := getFakeSDK()
	sdk.sdkClient.resources.SetStoragePools(make(map[string]storage.Pool))

	result := sdk.checkForNonexistentSubnets(ctx)

	assert.False(t, result, "expected no error")
}

func TestCheckForNonexistentSubnets_Empty(t *testing.T) {
	sPool := storage.NewStoragePool(nil, "pool")
	sPool.InternalAttributes()[subnet] = ""

	sdk := getFakeSDK()
	sdk.sdkClient.resources.SetStoragePools(map[string]storage.Pool{"pool": sPool})

	result := sdk.checkForNonexistentSubnets(ctx)

	assert.False(t, result, "expected no error")
}

func TestCheckForNonexistentSubnets_OK(t *testing.T) {
	sPool := storage.NewStoragePool(nil, "pool")
	sPool.InternalAttributes()[subnet] = "RG1/VN2/SN3"

	sdk := getFakeSDK()
	sdk.sdkClient.resources.SetStoragePools(map[string]storage.Pool{"pool": sPool})

	result := sdk.checkForNonexistentSubnets(ctx)

	assert.False(t, result, "expected no error")
}

func TestCheckForNonexistentSubnets_Missing(t *testing.T) {
	sPool := storage.NewStoragePool(nil, "pool")
	sPool.InternalAttributes()[subnet] = "RG1/VN2/SN4"

	sdk := getFakeSDK()
	sdk.sdkClient.resources.SetStoragePools(map[string]storage.Pool{"pool": sPool})

	result := sdk.checkForNonexistentSubnets(ctx)

	assert.True(t, result, "expected error")
}

func TestFeatures(t *testing.T) {
	sdk := getFakeSDK()

	tests := []struct {
		features map[string]bool
		feature  string
		expected bool
	}{
		{
			features: map[string]bool{"feature1": true, "feature2": false},
			feature:  "feature1",
			expected: true,
		},
		{
			features: map[string]bool{"feature1": true, "feature2": false},
			feature:  "feature2",
			expected: false,
		},
		{
			features: map[string]bool{"feature1": true, "feature2": false},
			feature:  "feature3",
			expected: false,
		},
		{
			features: map[string]bool{},
			feature:  "feature1",
			expected: false,
		},
	}

	for _, test := range tests {

		sdk.sdkClient.resources.SetFeatures(test.features)

		featuresResult := sdk.Features()
		hasFeatureResult := sdk.HasFeature(test.feature)

		// Change original to ensure we made a copy
		sdk.sdkClient.resources.SetFeatures(make(map[string]bool))

		assert.Equal(t, test.features, featuresResult, "features mismatch")
		assert.Equal(t, test.expected, hasFeatureResult, "feature mismatch")
	}
}

func TestCapacityPools(t *testing.T) {
	sdk := getFakeSDK()
	sdk.sdkClient.resources.SetStoragePools(make(map[string]storage.Pool))

	expected := &[]*CapacityPool{
		sdk.capacityPool("RG1/NA1/CP1"),
		sdk.capacityPool("RG1/NA1/CP2"),
		sdk.capacityPool("RG1/NA2/CP1"),
		sdk.capacityPool("RG1/NA2/CP2"),
		sdk.capacityPool("RG2/NA1/CP1"),
		sdk.capacityPool("RG2/NA1/CP2"),
		sdk.capacityPool("RG2/NA2/CP3"),
	}

	actual := sdk.CapacityPools()

	assert.ElementsMatch(t, *expected, *actual)
}

func TestCapacityPoolsForStoragePools(t *testing.T) {
	sdk := getFakeSDK()
	sdk.sdkClient.resources.SetStoragePools(make(map[string]storage.Pool))

	RG1_NA1_CP1 := sdk.capacityPool("RG1/NA1/CP1")
	RG1_NA1_CP2 := sdk.capacityPool("RG1/NA1/CP2")
	RG2_NA2_CP3 := sdk.capacityPool("RG2/NA2/CP3")

	RG1_NA1_CP1.ServiceLevel = ServiceLevelUltra
	RG1_NA1_CP1.QosType = QOSAuto

	RG1_NA1_CP2.ServiceLevel = ServiceLevelPremium
	RG1_NA1_CP2.QosType = QOSAuto

	RG2_NA2_CP3.ServiceLevel = ServiceLevelStandard
	RG2_NA2_CP3.QosType = QOSManual

	sPool1 := storage.NewStoragePool(nil, "testPool1")
	sPool1.InternalAttributes()[capacityPools] = "CP3"
	sPool2 := storage.NewStoragePool(nil, "testPool2")
	sPool2.InternalAttributes()[capacityPools] = "RG1/NA1/CP1,RG1/NA1/CP2"
	sdk.sdkClient.resources.SetStoragePools(map[string]storage.Pool{sPool1.Name(): sPool1, sPool2.Name(): sPool2})

	expected := []*CapacityPool{RG1_NA1_CP1, RG1_NA1_CP2, RG2_NA2_CP3}

	actual := sdk.CapacityPoolsForStoragePools(context.TODO())

	assert.ElementsMatch(t, expected, actual)
}

func TestCapacityPoolsForStoragePool(t *testing.T) {
	sdk := getFakeSDK()
	RG1_NA1_CP1 := sdk.capacityPool("RG1/NA1/CP1")
	RG1_NA1_CP2 := sdk.capacityPool("RG1/NA1/CP2")
	RG1_NA2_CP1 := sdk.capacityPool("RG1/NA2/CP1")
	RG1_NA2_CP2 := sdk.capacityPool("RG1/NA2/CP2")
	RG2_NA1_CP1 := sdk.capacityPool("RG2/NA1/CP1")
	RG2_NA1_CP2 := sdk.capacityPool("RG2/NA1/CP2")
	RG2_NA2_CP3 := sdk.capacityPool("RG2/NA2/CP3")

	sPool := storage.NewStoragePool(nil, "testPool")

	tests := []struct {
		resourceGroups string
		netappAccounts string
		capacityPools  string
		serviceLevel   string
		qosType        string
		expected       []*CapacityPool
	}{
		{
			resourceGroups: "",
			netappAccounts: "",
			capacityPools:  "",
			serviceLevel:   "Ultra",
			qosType:        "",
			expected:       []*CapacityPool{RG1_NA1_CP1, RG1_NA2_CP1, RG2_NA1_CP1},
		},
		{
			resourceGroups: "",
			netappAccounts: "",
			capacityPools:  "",
			serviceLevel:   "Ultra",
			qosType:        QOSAuto,
			expected:       []*CapacityPool{RG1_NA1_CP1, RG1_NA2_CP1},
		},
		{
			resourceGroups: "",
			netappAccounts: "",
			capacityPools:  "",
			serviceLevel:   "Ultra",
			qosType:        QOSManual,
			expected:       []*CapacityPool{RG2_NA1_CP1},
		},
		{
			resourceGroups: "",
			netappAccounts: "NA2",
			capacityPools:  "",
			serviceLevel:   "Premium",
			qosType:        "",
			expected:       []*CapacityPool{RG1_NA2_CP2},
		},
		{
			resourceGroups: "",
			netappAccounts: "",
			capacityPools:  "",
			serviceLevel:   "Standard",
			qosType:        "",
			expected:       []*CapacityPool{RG2_NA2_CP3},
		},
		{
			resourceGroups: "RG1",
			netappAccounts: "",
			capacityPools:  "",
			serviceLevel:   "Ultra",
			qosType:        "",
			expected:       []*CapacityPool{RG1_NA1_CP1, RG1_NA2_CP1},
		},
		{
			resourceGroups: "RG3",
			netappAccounts: "",
			capacityPools:  "",
			serviceLevel:   "Ultra",
			qosType:        "",
			expected:       []*CapacityPool{},
		},
		{
			resourceGroups: "",
			netappAccounts: "NA1",
			capacityPools:  "",
			serviceLevel:   "Ultra",
			qosType:        "",
			expected:       []*CapacityPool{RG1_NA1_CP1, RG2_NA1_CP1},
		},
		{
			resourceGroups: "",
			netappAccounts: "RG1/NA1",
			capacityPools:  "",
			serviceLevel:   "Premium",
			qosType:        "",
			expected:       []*CapacityPool{RG1_NA1_CP2},
		},
		{
			resourceGroups: "",
			netappAccounts: "RG1/NA1,RG2/NA1",
			capacityPools:  "",
			serviceLevel:   "Premium",
			qosType:        "",
			expected:       []*CapacityPool{RG1_NA1_CP2, RG2_NA1_CP2},
		},
		{
			resourceGroups: "RG1,RG2",
			netappAccounts: "RG1/NA1,RG2/NA1",
			capacityPools:  "",
			serviceLevel:   "Premium",
			qosType:        "",
			expected:       []*CapacityPool{RG1_NA1_CP2, RG2_NA1_CP2},
		},
		{
			resourceGroups: "",
			netappAccounts: "NA3",
			capacityPools:  "",
			serviceLevel:   "Premium",
			qosType:        "",
			expected:       []*CapacityPool{},
		},
		{
			resourceGroups: "",
			netappAccounts: "",
			capacityPools:  "CP1",
			serviceLevel:   "Ultra",
			qosType:        "",
			expected:       []*CapacityPool{RG1_NA1_CP1, RG1_NA2_CP1, RG2_NA1_CP1},
		},
		{
			resourceGroups: "",
			netappAccounts: "",
			capacityPools:  "CP1,RG1/NA1/CP2",
			serviceLevel:   "",
			qosType:        "",
			expected:       []*CapacityPool{RG1_NA1_CP1, RG1_NA2_CP1, RG2_NA1_CP1, RG1_NA1_CP2},
		},
		{
			resourceGroups: "",
			netappAccounts: "",
			capacityPools:  "CP4",
			serviceLevel:   "",
			qosType:        "",
			expected:       []*CapacityPool{},
		},
		{
			resourceGroups: "RG1",
			netappAccounts: "NA1",
			capacityPools:  "CP2",
			serviceLevel:   "Premium",
			qosType:        QOSAuto,
			expected:       []*CapacityPool{RG1_NA1_CP2},
		},
		{
			resourceGroups: "RG1",
			netappAccounts: "NA1",
			capacityPools:  "CP2",
			serviceLevel:   "Premium",
			qosType:        QOSManual,
			expected:       []*CapacityPool{},
		},
		{
			resourceGroups: "RG1",
			netappAccounts: "NA1",
			capacityPools:  "CP2",
			serviceLevel:   "Standard",
			qosType:        "",
			expected:       []*CapacityPool{},
		},
		{
			resourceGroups: "RG1,RG2,RG3",
			netappAccounts: "NA1,NA2,NA3",
			capacityPools:  "RG1/NA1/CP1",
			serviceLevel:   "Ultra",
			qosType:        "",
			expected:       []*CapacityPool{RG1_NA1_CP1},
		},
		{
			resourceGroups: "RG2",
			netappAccounts: "",
			capacityPools:  "RG1/NA1/CP1",
			serviceLevel:   "",
			qosType:        "",
			expected:       []*CapacityPool{},
		},
	}

	for _, test := range tests {

		sPool.InternalAttributes()[resourceGroups] = test.resourceGroups
		sPool.InternalAttributes()[netappAccounts] = test.netappAccounts
		sPool.InternalAttributes()[capacityPools] = test.capacityPools

		cPools := sdk.CapacityPoolsForStoragePool(context.TODO(), sPool, test.serviceLevel, test.qosType)

		assert.ElementsMatch(t, test.expected, cPools)
	}
}

func TestEnsureVolumeInValidCapacityPool(t *testing.T) {
	sdk := getFakeSDK()
	sdk.sdkClient.resources.SetStoragePools(make(map[string]storage.Pool))

	volume := &FileSystem{
		ResourceGroup: "RG1",
		NetAppAccount: "NA1",
		CapacityPool:  "CP1",
		CreationToken: "V1",
	}

	assert.Nil(t, sdk.EnsureVolumeInValidCapacityPool(context.TODO(), volume), "result not nil")

	sPool1 := storage.NewStoragePool(nil, "testPool1")
	sPool1.InternalAttributes()[capacityPools] = "CP3"
	sdk.sdkClient.resources.SetStoragePools(map[string]storage.Pool{sPool1.Name(): sPool1})

	assert.NotNil(t, sdk.EnsureVolumeInValidCapacityPool(context.TODO(), volume), "result nil")

	sPool2 := storage.NewStoragePool(nil, "testPool2")
	sPool2.InternalAttributes()[capacityPools] = "RG1/NA1/CP1,RG1/NA1/CP2"
	sdk.sdkClient.resources.SetStoragePools(map[string]storage.Pool{sPool1.Name(): sPool1, sPool2.Name(): sPool2})

	assert.Nil(t, sdk.EnsureVolumeInValidCapacityPool(context.TODO(), volume), "result not nil")
}

func TestSubnetsForStoragePoolAndFilteredSubnetMap(t *testing.T) {
	sdk := getFakeSDK()
	RG1_VN1_SN1 := sdk.subnet("RG1/VN1/SN1")
	RG1_VN2_SN2 := sdk.subnet("RG1/VN2/SN2")
	RG1_VN2_SN3 := sdk.subnet("RG1/VN2/SN3")
	RG2_VN1_SN1 := sdk.subnet("RG2/VN1/SN1")
	RG2_VN2_SN2 := sdk.subnet("RG2/VN2/SN2")
	RG2_VN3_SN3 := sdk.subnet("RG2/VN3/SN3")

	sPool := storage.NewStoragePool(nil, "testPool")

	tests := []struct {
		resourceGroups string
		virtualNetwork string
		subnet         string
		expected       []*Subnet
	}{
		{
			resourceGroups: "",
			virtualNetwork: "",
			subnet:         "",
			expected:       []*Subnet{RG1_VN1_SN1, RG1_VN2_SN2, RG1_VN2_SN3, RG2_VN1_SN1, RG2_VN2_SN2, RG2_VN3_SN3},
		},
		{
			resourceGroups: "RG1",
			virtualNetwork: "",
			subnet:         "",
			expected:       []*Subnet{RG1_VN1_SN1, RG1_VN2_SN2, RG1_VN2_SN3},
		},
		{
			resourceGroups: "RG1,RG2",
			virtualNetwork: "",
			subnet:         "",
			expected:       []*Subnet{RG1_VN1_SN1, RG1_VN2_SN2, RG1_VN2_SN3, RG2_VN1_SN1, RG2_VN2_SN2, RG2_VN3_SN3},
		},
		{
			resourceGroups: "",
			virtualNetwork: "VN1",
			subnet:         "",
			expected:       []*Subnet{RG1_VN1_SN1, RG2_VN1_SN1},
		},
		{
			resourceGroups: "",
			virtualNetwork: "RG1/VN2",
			subnet:         "",
			expected:       []*Subnet{RG1_VN2_SN2, RG1_VN2_SN3},
		},
		{
			resourceGroups: "",
			virtualNetwork: "",
			subnet:         "SN1",
			expected:       []*Subnet{RG1_VN1_SN1, RG2_VN1_SN1},
		},
		{
			resourceGroups: "",
			virtualNetwork: "",
			subnet:         "RG1/VN1/SN1",
			expected:       []*Subnet{RG1_VN1_SN1},
		},
		{
			resourceGroups: "RG1,RG2",
			virtualNetwork: "RG1/VN2",
			subnet:         "SN3",
			expected:       []*Subnet{RG1_VN2_SN3},
		},
		{
			resourceGroups: "RG3",
			virtualNetwork: "",
			subnet:         "",
			expected:       []*Subnet{},
		},
		{
			resourceGroups: "",
			virtualNetwork: "VN4",
			subnet:         "",
			expected:       []*Subnet{},
		},
		{
			resourceGroups: "",
			virtualNetwork: "",
			subnet:         "SN4",
			expected:       []*Subnet{},
		},
		{
			resourceGroups: "RG1",
			virtualNetwork: "VN2",
			subnet:         "SN3",
			expected:       []*Subnet{RG1_VN2_SN3},
		},
		{
			resourceGroups: "RG1",
			virtualNetwork: "VN1",
			subnet:         "SN3",
			expected:       []*Subnet{},
		},
		{
			resourceGroups: "RG1,RG2,RG3",
			virtualNetwork: "RG1/VN1",
			subnet:         "",
			expected:       []*Subnet{RG1_VN1_SN1},
		},
		{
			resourceGroups: "RG1",
			virtualNetwork: "",
			subnet:         "RG2/VN2/SN2",
			expected:       []*Subnet{},
		},
	}

	for _, test := range tests {

		sPool.InternalAttributes()[resourceGroups] = test.resourceGroups
		sPool.InternalAttributes()[virtualNetwork] = test.virtualNetwork
		sPool.InternalAttributes()[subnet] = test.subnet

		subnets := sdk.SubnetsForStoragePool(context.TODO(), sPool)
		subnet := sdk.RandomSubnetForStoragePool(context.TODO(), sPool)

		assert.ElementsMatch(t, test.expected, subnets)

		if len(test.expected) > 0 {
			assert.Contains(t, test.expected, subnet)
		} else {
			assert.Nil(t, subnet)
		}
	}

	for _, test := range tests {
		var rgFilter []string
		if test.resourceGroups != "" {
			rgFilter = strings.Split(test.resourceGroups, ",")
		}

		subnetMap := sdk.FilteredSubnetMap(context.TODO(), rgFilter, test.virtualNetwork, test.subnet)
		var subnetList []*Subnet
		for _, subnet := range subnetMap {
			subnetList = append(subnetList, subnet)
		}

		if len(test.expected) > 0 {
			assert.ElementsMatch(t, test.expected, subnetList)
		} else {
			assert.Nil(t, subnetList)
		}
	}
}

func TestFilteredCapacityPoolMap(t *testing.T) {
	sdk := getFakeSDK()
	RG1_NA1_CP1 := sdk.capacityPool("RG1/NA1/CP1")
	RG1_NA1_CP2 := sdk.capacityPool("RG1/NA1/CP2")
	RG1_NA2_CP1 := sdk.capacityPool("RG1/NA2/CP1")
	RG1_NA2_CP2 := sdk.capacityPool("RG1/NA2/CP2")
	RG2_NA1_CP1 := sdk.capacityPool("RG2/NA1/CP1")
	RG2_NA1_CP2 := sdk.capacityPool("RG2/NA1/CP2")
	RG2_NA2_CP3 := sdk.capacityPool("RG2/NA2/CP3")

	tests := []struct {
		resourceGroups []string
		netappAccounts []string
		capacityPools  []string
		expected       []*CapacityPool
	}{
		{
			resourceGroups: []string{"RG1"},
			netappAccounts: []string{},
			capacityPools:  []string{},
			expected:       []*CapacityPool{RG1_NA1_CP1, RG1_NA1_CP2, RG1_NA2_CP1, RG1_NA2_CP2},
		},
		{
			resourceGroups: []string{"RG2"},
			netappAccounts: []string{},
			capacityPools:  []string{},
			expected:       []*CapacityPool{RG2_NA1_CP1, RG2_NA1_CP2, RG2_NA2_CP3},
		},
		{
			resourceGroups: []string{},
			netappAccounts: []string{},
			capacityPools:  []string{},
			expected:       []*CapacityPool{RG1_NA1_CP1, RG1_NA1_CP2, RG1_NA2_CP1, RG1_NA2_CP2, RG2_NA1_CP1, RG2_NA1_CP2, RG2_NA2_CP3},
		},
		{
			resourceGroups: []string{},
			netappAccounts: []string{"NA1"},
			capacityPools:  []string{},
			expected:       []*CapacityPool{RG1_NA1_CP1, RG1_NA1_CP2, RG2_NA1_CP1, RG2_NA1_CP2},
		},
		{
			resourceGroups: []string{},
			netappAccounts: []string{"NA2"},
			capacityPools:  []string{},
			expected:       []*CapacityPool{RG1_NA2_CP1, RG1_NA2_CP2, RG2_NA2_CP3},
		},
		{
			resourceGroups: []string{"RG2"},
			netappAccounts: []string{"NA2"},
			capacityPools:  []string{"CP3"},
			expected:       []*CapacityPool{RG2_NA2_CP3},
		},
		{
			resourceGroups: []string{},
			netappAccounts: []string{},
			capacityPools:  []string{"RG1/NA1/CP2"},
			expected:       []*CapacityPool{RG1_NA1_CP2},
		},
		{
			resourceGroups: []string{},
			netappAccounts: []string{},
			capacityPools:  []string{"CP2"},
			expected:       []*CapacityPool{RG1_NA1_CP2, RG1_NA2_CP2, RG2_NA1_CP2},
		},
		{
			resourceGroups: []string{"RG3"},
			netappAccounts: []string{},
			capacityPools:  []string{},
			expected:       []*CapacityPool{},
		},
		{
			resourceGroups: []string{},
			netappAccounts: []string{"NA3"},
			capacityPools:  []string{},
			expected:       []*CapacityPool{},
		},
		{
			resourceGroups: []string{},
			netappAccounts: []string{},
			capacityPools:  []string{"CP4"},
			expected:       []*CapacityPool{},
		},
		{
			resourceGroups: []string{},
			netappAccounts: []string{},
			capacityPools:  []string{"RG3/NA3/CP4"},
			expected:       []*CapacityPool{},
		},
	}

	for _, test := range tests {
		cpMap := sdk.FilteredCapacityPoolMap(context.TODO(), test.resourceGroups, test.netappAccounts, test.capacityPools)

		var cpList []*CapacityPool
		for _, cp := range cpMap {
			cpList = append(cpList, cp)
		}

		if len(test.expected) > 0 {
			assert.ElementsMatch(t, test.expected, cpList)
		} else {
			assert.Nil(t, cpList)
		}
	}
}

const fakeGraphPath = "/providers/Microsoft.ResourceGraph/resources"

// armGraph returns a resource graph query reply holding rows.
func armGraph(t *testing.T, rows ...any) fakeARMResponse {
	t.Helper()
	if rows == nil {
		rows = []any{}
	}
	body, err := json.Marshal(map[string]any{
		"count": len(rows), "totalRecords": len(rows), "resultTruncated": "false", "data": rows,
	})
	require.NoError(t, err, "the graph reply must marshal to JSON")
	return armJSON(http.StatusOK, string(body))
}

// graphPoolRow returns a resource graph row for a capacity pool.
func graphPoolRow(resourceGroup, netappAccount, cPool, serviceLevel string) map[string]any {
	return map[string]any{
		"id": fakePoolPath(resourceGroup, netappAccount, cPool),
		"properties": map[string]any{
			"qosType":           QOSManual,
			"poolId":            "pool-uuid-" + cPool,
			"serviceLevel":      serviceLevel,
			"provisioningState": StateAvailable,
		},
	}
}

// graphSubnetRow returns a resource graph row for an ANF-delegated subnet.
func graphSubnetRow(resourceGroup, virtualNetwork, subnet string) map[string]any {
	return map[string]any{"subnetID": CreateSubnetID(fakeARMSubscription, resourceGroup, virtualNetwork, subnet)}
}

// fakeFeaturePath returns the ARM path of a Microsoft.NetApp preview feature.
func fakeFeaturePath(feature string) string {
	return "/subscriptions/" + fakeARMSubscription +
		"/providers/Microsoft.Features/providers/Microsoft.NetApp/features/" + feature
}

// armFeature returns a preview feature reply in the given registration state.
func armFeature(state string) fakeARMResponse {
	return armJSON(http.StatusOK, fmt.Sprintf(`{"name":"Microsoft.NetApp/f","properties":{"state":%q}}`, state))
}

// TestClient_DiscoverCapacityPoolsWithRetry pins the capacity pool graph query, the mapping of each row, the
// skipping of malformed rows, and that a failure other than throttling is not retried.
func TestClient_DiscoverCapacityPoolsWithRetry(t *testing.T) {
	t.Run("MapsValidRowsSkipsMalformed", func(t *testing.T) {
		server := newFakeARM(t)
		client := newFakeARMClient(t, server)
		withProperty := func(key string, value any) map[string]any {
			row := graphPoolRow("RG1", "NA1", "CPX", ServiceLevelUltra)
			row["properties"].(map[string]any)[key] = value
			return row
		}
		server.on(http.MethodPost, fakeGraphPath, armGraph(t,
			graphPoolRow("RG1", "NA1", "CP1", ServiceLevelPremium),
			"not-a-map",
			map[string]any{"id": 42},
			map[string]any{"id": "/subscriptions/" + fakeARMSubscription + "/not/a/pool"},
			map[string]any{"id": fakePoolPath("RG1", "NA1", "CPX"), "properties": "not-a-map"},
			withProperty("qosType", 1),
			withProperty("poolId", 1),
			withProperty("serviceLevel", 1),
			withProperty("provisioningState", 1),
			graphPoolRow("RG2", "NA2", "CP2", ServiceLevelStandard),
		))

		pools, err := client.discoverCapacityPoolsWithRetry(ctx)

		require.NoError(t, err, "a query with valid rows must succeed")
		require.NotNil(t, pools, "the discovered pools must be returned")
		assert.Equal(t, []*CapacityPool{
			{
				ID:                fakePoolPath("RG1", "NA1", "CP1"),
				ResourceGroup:     "RG1",
				NetAppAccount:     "NA1",
				Name:              "CP1",
				FullName:          "RG1/NA1/CP1",
				Location:          fakeARMLocation,
				Type:              "microsoft.netapp/netappaccounts/capacitypools",
				PoolID:            "pool-uuid-CP1",
				ServiceLevel:      ServiceLevelPremium,
				ProvisioningState: StateAvailable,
				QosType:           QOSManual,
			},
			{
				ID:                fakePoolPath("RG2", "NA2", "CP2"),
				ResourceGroup:     "RG2",
				NetAppAccount:     "NA2",
				Name:              "CP2",
				FullName:          "RG2/NA2/CP2",
				Location:          fakeARMLocation,
				Type:              "microsoft.netapp/netappaccounts/capacitypools",
				PoolID:            "pool-uuid-CP2",
				ServiceLevel:      ServiceLevelStandard,
				ProvisioningState: StateAvailable,
				QosType:           QOSManual,
			},
		}, *pools, "only well-formed rows may become capacity pools, each fully mapped")

		sent := server.sent(http.MethodPost, fakeGraphPath)
		require.Len(t, sent, 1, "exactly one graph query must be sent")
		var query resourcegraph.QueryRequest
		require.NoError(t, json.Unmarshal([]byte(sent[0].body), &query), "the query body must be a graph query")
		assert.Equal(t, []string{fakeARMSubscription}, DerefStringPtrArray(query.Subscriptions),
			"the query must be scoped to the configured subscription")
		assert.Contains(t, DerefString(query.Query), "Microsoft.NetApp/netAppAccounts/capacityPools",
			"the query must select capacity pools")
		assert.Contains(t, DerefString(query.Query), "location =~ '"+fakeARMLocation+"'",
			"the query must be scoped to the configured location")
	})

	tests := []struct {
		name     string
		response fakeARMResponse
		errText  string
	}{
		{
			name:     "QueryFailsWithoutRetry",
			response: armError(http.StatusForbidden, "AuthorizationFailed", "no graph access"),
			errText:  "AuthorizationFailed",
		},
		{
			name:     "NoData",
			response: armGraph(t),
			errText:  "capacity pool query returned no data",
		},
		{
			name:     "DataNotAList",
			response: armJSON(http.StatusOK, `{"count":1,"totalRecords":1,"resultTruncated":"false","data":{"a":1}}`),
			errText:  "capacity pool query returned invalid data",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := newFakeARM(t)
			client := newFakeARMClient(t, server)
			server.on(http.MethodPost, fakeGraphPath, tt.response)

			pools, err := client.discoverCapacityPoolsWithRetry(ctx)

			assert.ErrorContains(t, err, tt.errText, "an unusable graph reply must fail discovery")
			assert.Nil(t, pools, "no pools may be returned when discovery fails")
			assert.Equal(t, 1, server.requestCount(), "a failure other than throttling must not be retried")
		})
	}
}

// TestClient_DiscoverSubnetsWithRetry pins the subnet graph query, the mapping of each row, the skipping of
// malformed rows, and that a failure other than throttling is not retried.
func TestClient_DiscoverSubnetsWithRetry(t *testing.T) {
	t.Run("MapsValidRowsSkipsMalformed", func(t *testing.T) {
		server := newFakeARM(t)
		client := newFakeARMClient(t, server)
		server.on(http.MethodPost, fakeGraphPath, armGraph(t,
			graphSubnetRow("RG1", "VN1", "SN1"),
			"not-a-map",
			map[string]any{"subnetID": 42},
			map[string]any{"subnetID": "/subscriptions/" + fakeARMSubscription + "/not/a/subnet"},
			graphSubnetRow("RG2", "VN2", "SN2"),
		))

		subnets, err := client.discoverSubnetsWithRetry(ctx)

		require.NoError(t, err, "a query with valid rows must succeed")
		require.NotNil(t, subnets, "the discovered subnets must be returned")
		assert.Equal(t, []*Subnet{
			{
				ID:             CreateSubnetID(fakeARMSubscription, "RG1", "VN1", "SN1"),
				ResourceGroup:  "RG1",
				VirtualNetwork: "VN1",
				Name:           "SN1",
				FullName:       "RG1/VN1/SN1",
				Location:       fakeARMLocation,
				Type:           "Microsoft.Network/virtualNetworks/subnets",
			},
			{
				ID:             CreateSubnetID(fakeARMSubscription, "RG2", "VN2", "SN2"),
				ResourceGroup:  "RG2",
				VirtualNetwork: "VN2",
				Name:           "SN2",
				FullName:       "RG2/VN2/SN2",
				Location:       fakeARMLocation,
				Type:           "Microsoft.Network/virtualNetworks/subnets",
			},
		}, *subnets, "only well-formed rows may become subnets, each fully mapped")

		sent := server.sent(http.MethodPost, fakeGraphPath)
		require.Len(t, sent, 1, "exactly one graph query must be sent")
		var query resourcegraph.QueryRequest
		require.NoError(t, json.Unmarshal([]byte(sent[0].body), &query), "the query body must be a graph query")
		assert.Equal(t, []string{fakeARMSubscription}, DerefStringPtrArray(query.Subscriptions),
			"the query must be scoped to the configured subscription")
		assert.Contains(t, DerefString(query.Query), "serviceName =~ 'Microsoft.NetApp/volumes'",
			"the query must select only ANF-delegated subnets")
		assert.Contains(t, DerefString(query.Query), "location =~ '"+fakeARMLocation+"'",
			"the query must be scoped to the configured location")
	})

	tests := []struct {
		name     string
		response fakeARMResponse
		errText  string
	}{
		{
			name:     "QueryFailsWithoutRetry",
			response: armError(http.StatusForbidden, "AuthorizationFailed", "no graph access"),
			errText:  "AuthorizationFailed",
		},
		{
			name:     "NoData",
			response: armGraph(t),
			errText:  "subnet query returned no data",
		},
		{
			name:     "DataNotAList",
			response: armJSON(http.StatusOK, `{"count":1,"totalRecords":1,"resultTruncated":"false","data":{"a":1}}`),
			// The product message reads "subnet pool query ..."; only the stable tail is matched.
			errText: "query returned invalid data",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := newFakeARM(t)
			client := newFakeARMClient(t, server)
			server.on(http.MethodPost, fakeGraphPath, tt.response)

			subnets, err := client.discoverSubnetsWithRetry(ctx)

			assert.ErrorContains(t, err, tt.errText, "an unusable graph reply must fail discovery")
			assert.Nil(t, subnets, "no subnets may be returned when discovery fails")
			assert.Equal(t, 1, server.requestCount(), "a failure other than throttling must not be retried")
		})
	}
}

// TestClient_DiscoverAzureResources pins how discovered pools and subnets are assembled into the resource cache,
// and that a failed discovery keeps the previous cache.
func TestClient_DiscoverAzureResources(t *testing.T) {
	t.Run("BuildsHierarchy", func(t *testing.T) {
		server := newFakeARM(t)
		client := newFakeARMClient(t, server)
		server.on(http.MethodPost, fakeGraphPath,
			armGraph(t,
				graphPoolRow("RG1", "NA1", "CP1", ServiceLevelPremium),
				graphPoolRow("RG1", "NA1", "CP2", ServiceLevelUltra),
				graphPoolRow("RG2", "NA3", "CP4", ServiceLevelStandard),
			),
			armGraph(t,
				graphSubnetRow("RG1", "VN1", "SN1"),
				graphSubnetRow("RG1", "VN1", "SN2"),
				graphSubnetRow("RG3", "VN5", "SN9"),
			),
		)

		err := client.DiscoverAzureResources(ctx)

		require.NoError(t, err, "discovery with pools and subnets must succeed")
		resources := client.sdkClient.resources
		rgs := resources.GetResourceGroups()
		require.Len(t, rgs, 3, "a resource group must exist for every pool and subnet resource group")
		assert.Equal(t, "RG1", rgs[0].Name, "resource groups must be in discovery order")
		assert.Equal(t, "RG2", rgs[1].Name, "resource groups must be in discovery order")
		assert.Equal(t, "RG3", rgs[2].Name, "a resource group holding only subnets must be created too")

		require.Len(t, rgs[0].NetAppAccounts, 1, "pools in one account must share the account")
		na1 := rgs[0].NetAppAccounts[0]
		assert.Equal(t, CreateNetappAccountID(fakeARMSubscription, "RG1", "NA1"), na1.ID,
			"the account ID must be built")
		assert.Equal(t, "RG1/NA1", na1.FullName, "the account full name must be built")
		assert.Equal(t, fakeARMLocation, na1.Location, "the account location must come from its pools")
		require.Len(t, na1.CapacityPools, 2, "both pools of the account must be nested under it")
		assert.Equal(t, "CP1", na1.CapacityPools[0].Name, "pools must be nested in discovery order")
		assert.Equal(t, "CP2", na1.CapacityPools[1].Name, "pools must be nested in discovery order")
		assert.Empty(t, rgs[1].VirtualNetworks, "a resource group without subnets must have no networks")

		require.Len(t, rgs[0].VirtualNetworks, 1, "subnets in one network must share the network")
		vn1 := rgs[0].VirtualNetworks[0]
		assert.Equal(t, CreateVirtualNetworkID(fakeARMSubscription, "RG1", "VN1"), vn1.ID,
			"the network ID must be built")
		assert.Equal(t, "RG1/VN1", vn1.FullName, "the network full name must be built")
		require.Len(t, vn1.Subnets, 2, "both subnets of the network must be nested under it")
		assert.Empty(t, rgs[2].NetAppAccounts, "a resource group without pools must have no accounts")

		assert.Equal(t, 3, resources.GetCapacityPools().Length(), "every discovered pool must be cached")
		assert.Equal(t, 3, resources.GetSubnetMap().Length(), "every discovered subnet must be cached")
		assert.Equal(t, 2, resources.GetVirtualNetworkMap().Length(), "every discovered network must be cached")
		assert.Equal(t, 2, resources.GetNetAppAccountMap().Length(), "every discovered account must be cached")
		assert.NotNil(t, client.capacityPool("RG2/NA3/CP4"), "the newly discovered pools must replace the cache")
	})

	tests := []struct {
		name      string
		responses func(t *testing.T) []fakeARMResponse
		errText   string
		// discardedPool is a pool the failed discovery found, which must not reach the cache.
		discardedPool string
	}{
		{
			name: "PoolQueryFails",
			responses: func(*testing.T) []fakeARMResponse {
				return []fakeARMResponse{armError(http.StatusForbidden, "AuthorizationFailed", "no access")}
			},
			errText: "AuthorizationFailed",
		},
		{
			name: "SubnetQueryFails",
			responses: func(t *testing.T) []fakeARMResponse {
				return []fakeARMResponse{
					armGraph(t, graphPoolRow("RG1", "NA1", "CP7", ServiceLevelPremium)),
					armError(http.StatusForbidden, "AuthorizationFailed", "no network access"),
				}
			},
			errText:       "no network access",
			discardedPool: "RG1/NA1/CP7",
		},
		{
			name: "NoValidRows",
			responses: func(t *testing.T) []fakeARMResponse {
				return []fakeARMResponse{armGraph(t, "bad-pool"), armGraph(t, "bad-subnet")}
			},
			errText: "no resource groups discovered",
		},
		{
			name: "NoValidPools",
			responses: func(t *testing.T) []fakeARMResponse {
				return []fakeARMResponse{armGraph(t, "bad-pool"), armGraph(t, graphSubnetRow("RG1", "VN1", "SN1"))}
			},
			errText: "no capacity pools discovered",
		},
		{
			name: "NoValidSubnets",
			responses: func(t *testing.T) []fakeARMResponse {
				return []fakeARMResponse{
					armGraph(t, graphPoolRow("RG1", "NA1", "CP7", ServiceLevelPremium)), armGraph(t, "bad-subnet"),
				}
			},
			errText:       "no ANF subnets discovered",
			discardedPool: "RG1/NA1/CP7",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := newFakeARM(t)
			client := newFakeARMClient(t, server)
			before := client.sdkClient.resources.GetCapacityPools()
			server.on(http.MethodPost, fakeGraphPath, tt.responses(t)...)

			err := client.DiscoverAzureResources(ctx)

			assert.ErrorContains(t, err, tt.errText, "discovery must fail when Azure returns no usable resources")
			assert.Same(t, before, client.sdkClient.resources.GetCapacityPools(),
				"a failed discovery must keep the previous resource cache")
			if tt.discardedPool != "" {
				assert.Nil(t, client.capacityPool(tt.discardedPool), "no pool from a failed discovery may be cached")
			}
		})
	}
}

// TestClient_RefreshAzureResources pins when the cache is refreshed and how discovery, pool, and feature errors
// are combined.
func TestClient_RefreshAzureResources(t *testing.T) {
	t.Run("FreshCacheSkipsDiscovery", func(t *testing.T) {
		server := newFakeARM(t)
		client := newFakeARMClient(t, server)
		client.config.MaxCacheAge = time.Hour

		err := client.RefreshAzureResources(ctx)

		require.NoError(t, err, "a fresh cache must not be refreshed")
		assert.Zero(t, server.requestCount(), "a fresh cache must not call Azure")
	})

	tests := []struct {
		name         string
		graph        func(t *testing.T) []fakeARMResponse
		storagePool  string
		feature      fakeARMResponse
		assertErr    assert.ErrorAssertionFunc
		errTexts     []string
		wantNewPool  bool
		wantFeature  bool
		wantOldCache bool
	}{
		{
			name: "RefreshesCacheAndFeatures",
			graph: func(t *testing.T) []fakeARMResponse {
				return []fakeARMResponse{
					armGraph(t, graphPoolRow("RG1", "NA1", "CP7", ServiceLevelPremium)),
					armGraph(t, graphSubnetRow("RG1", "VN1", "SN1")),
				}
			},
			storagePool: "CP7",
			feature:     armFeature("Registered"),
			assertErr:   assert.NoError,
			wantNewPool: true,
			wantFeature: true,
		},
		{
			name: "UnsatisfiedStoragePool",
			graph: func(t *testing.T) []fakeARMResponse {
				return []fakeARMResponse{
					armGraph(t, graphPoolRow("RG1", "NA1", "CP7", ServiceLevelPremium)),
					armGraph(t, graphSubnetRow("RG1", "VN1", "SN1")),
				}
			},
			storagePool: "CP-missing",
			feature:     armFeature("Registered"),
			assertErr:   assert.Error,
			errTexts:    []string{"no capacity pools found for storage pool anf-pool"},
			wantNewPool: true,
			wantFeature: true,
		},
		{
			name: "DiscoveryAndFeatureErrorsCombined",
			graph: func(*testing.T) []fakeARMResponse {
				return []fakeARMResponse{armError(http.StatusForbidden, "AuthorizationFailed", "no graph access")}
			},
			storagePool:  "CP1",
			feature:      armError(http.StatusForbidden, "AuthorizationFailed", "no feature access"),
			assertErr:    assert.Error,
			errTexts:     []string{"no graph access", "no feature access"},
			wantOldCache: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := newFakeARM(t)
			client := newFakeARMClient(t, server)
			sPool := storage.NewStoragePool(nil, "anf-pool")
			sPool.InternalAttributes()[capacityPools] = tt.storagePool
			client.registerStoragePools(map[string]storage.Pool{"anf-pool": sPool})
			server.on(http.MethodPost, fakeGraphPath, tt.graph(t)...)
			server.on(http.MethodGet, fakeFeaturePath(FeatureUnixPermissions), tt.feature)

			err := client.RefreshAzureResources(ctx)

			tt.assertErr(t, err, "RefreshAzureResources must report every discovery problem")
			for _, text := range tt.errTexts {
				assert.ErrorContains(t, err, text, "each discovery problem must be in the combined error")
			}
			assert.Equal(t, tt.wantNewPool, client.capacityPool("RG1/NA1/CP7") != nil,
				"the cache must hold the newly discovered pools only after a successful discovery")
			assert.Equal(t, tt.wantOldCache, client.capacityPool("RG1/NA1/CP1") != nil,
				"a failed discovery must keep the previous pools")
			assert.Equal(t, tt.wantFeature, client.HasFeature(FeatureUnixPermissions),
				"the feature must be available only when Azure reports it registered")
		})
	}
}

// TestClient_EnableAzureFeatures pins how each preview feature state maps to availability, when a feature is
// registered, and that a failed check keeps the previous feature cache.
func TestClient_EnableAzureFeatures(t *testing.T) {
	tests := []struct {
		name         string
		get          fakeARMResponse
		register     *fakeARMResponse
		assertErr    assert.ErrorAssertionFunc
		errText      string
		wantFeatures map[string]bool
	}{
		{
			name:         "Registered",
			get:          armFeature("Registered"),
			assertErr:    assert.NoError,
			wantFeatures: map[string]bool{"F1": true},
		},
		{
			name:         "NotFoundMeansGA",
			get:          armError(http.StatusNotFound, "FeatureNotFound", "no such feature"),
			assertErr:    assert.NoError,
			wantFeatures: map[string]bool{"F1": true},
		},
		{
			name:         "PendingNotAvailable",
			get:          armFeature("Pending"),
			assertErr:    assert.NoError,
			wantFeatures: map[string]bool{"F1": false},
		},
		{
			name:         "NotRegisteredTriggersRegistration",
			get:          armFeature("NotRegistered"),
			register:     new(armFeature("Registering")),
			assertErr:    assert.NoError,
			wantFeatures: map[string]bool{"F1": false},
		},
		{
			name:         "UnregisteredTriggersRegistration",
			get:          armFeature("Unregistered"),
			register:     new(armFeature("Registering")),
			assertErr:    assert.NoError,
			wantFeatures: map[string]bool{"F1": false},
		},
		{
			name:         "RegisterFailureIsNotAnError",
			get:          armFeature("NotRegistered"),
			register:     new(armError(http.StatusForbidden, "AuthorizationFailed", "cannot register")),
			assertErr:    assert.NoError,
			wantFeatures: map[string]bool{"F1": false},
		},
		{
			name:         "CheckFailsKeepsCache",
			get:          armError(http.StatusForbidden, "AuthorizationFailed", "no feature access"),
			assertErr:    assert.Error,
			errText:      "no feature access",
			wantFeatures: map[string]bool{"previous": true},
		},
		{
			name:         "NoPropertiesKeepsCache",
			get:          armJSON(http.StatusOK, `{"name":"Microsoft.NetApp/F1"}`),
			assertErr:    assert.Error,
			errText:      "invalid response while checking for F1 feature",
			wantFeatures: map[string]bool{"previous": true},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := newFakeARM(t)
			client := newFakeARMClient(t, server)
			client.sdkClient.resources.SetFeatures(map[string]bool{"previous": true})
			server.on(http.MethodGet, fakeFeaturePath("F1"), tt.get)
			if tt.register != nil {
				server.on(http.MethodPost, fakeFeaturePath("F1")+"/register", *tt.register)
			}

			err := client.EnableAzureFeatures(ctx, "F1")

			tt.assertErr(t, err, "EnableAzureFeatures must fail only when the feature state cannot be read")
			if tt.errText != "" {
				assert.ErrorContains(t, err, tt.errText, "the error must say why the feature check failed")
			}
			assert.Equal(t, tt.wantFeatures, client.Features(),
				"a successful check must replace the feature cache; a failed one must keep it")
		})
	}

	t.Run("EveryFeatureChecked", func(t *testing.T) {
		server := newFakeARM(t)
		client := newFakeARMClient(t, server)
		server.on(http.MethodGet, fakeFeaturePath("F1"), armFeature("Registered"))
		server.on(http.MethodGet, fakeFeaturePath("F2"), armFeature("Pending"))

		err := client.EnableAzureFeatures(ctx, "F1", "F2")

		require.NoError(t, err, "checking several readable features must succeed")
		assert.Equal(t, map[string]bool{"F1": true, "F2": false}, client.Features(),
			"every requested feature must be checked")
	})

	t.Run("OneFeatureFailsKeepsCache", func(t *testing.T) {
		server := newFakeARM(t)
		client := newFakeARMClient(t, server)
		client.sdkClient.resources.SetFeatures(map[string]bool{"previous": true})
		server.on(http.MethodGet, fakeFeaturePath("F1"), armFeature("Registered"))
		server.on(http.MethodGet, fakeFeaturePath("F2"),
			armError(http.StatusForbidden, "AuthorizationFailed", "no access to F2"))

		err := client.EnableAzureFeatures(ctx, "F1", "F2")

		assert.ErrorContains(t, err, "no access to F2", "the failing feature's error must be returned")
		assert.Equal(t, map[string]bool{"previous": true}, client.Features(),
			"one failed feature check must keep the whole previous feature cache")
	})
}

// TestClient_AvailabilityZones pins that only zones Azure reports as available are returned.
func TestClient_AvailabilityZones(t *testing.T) {
	regionInfoPath := "/subscriptions/" + fakeARMSubscription + "/providers/Microsoft.NetApp/locations/" +
		fakeARMLocation + "/regionInfo"

	t.Run("OnlyAvailableZones", func(t *testing.T) {
		server := newFakeARM(t)
		client := newFakeARMClient(t, server)
		server.on(http.MethodGet, regionInfoPath, armJSON(http.StatusOK, `{"availabilityZoneMappings":[
			{"availabilityZone":"1","isAvailable":true},
			{"availabilityZone":"2","isAvailable":false},
			{"isAvailable":true},
			{"availabilityZone":"3"},
			{"availabilityZone":"4","isAvailable":true}]}`))

		zones, err := client.AvailabilityZones(ctx)

		require.NoError(t, err, "reading the region info must succeed")
		assert.Equal(t, []string{"1", "4"}, zones, "only named zones marked available may be returned")
	})

	t.Run("QueryFails", func(t *testing.T) {
		server := newFakeARM(t)
		client := newFakeARMClient(t, server)
		server.on(http.MethodGet, regionInfoPath, armError(http.StatusForbidden, "AuthorizationFailed", "no access"))

		zones, err := client.AvailabilityZones(ctx)

		assert.ErrorContains(t, err, "AuthorizationFailed", "a failed region query must be returned")
		assert.Empty(t, zones, "no zones may be returned when the region query fails")
	})
}

// TestClient_FeaturesWithZeroValueCache pins that a resource cache whose features were never set reports no
// preview features.
func TestClient_FeaturesWithZeroValueCache(t *testing.T) {
	client := Client{config: &ClientConfig{}, sdkClient: &AzureClient{resources: &AzureResources{}}}

	assert.Equal(t, map[string]bool{}, client.Features(), "no features may be reported before discovery")
	assert.False(t, client.HasFeature(FeatureUnixPermissions), "no feature may be available before discovery")
}
