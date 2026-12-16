// Copyright 2025 NetApp, Inc. All Rights Reserved.

package api

import (
	"context"
	"testing"
	"time"

	"github.com/netapp/trident/storage"
	drivers "github.com/netapp/trident/storage_drivers"

	"cloud.google.com/go/netapp/apiv1/netapppb"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func setCapacityPools(sdk *Client, capacityPools map[string]*CapacityPool) {
	_, updater, unlocker := sdk.sdkClient.resources.LockAndCheckStale(0)
	updater(time.Now(), capacityPools)
	unlocker()
}

func addCapacityPool(sdk *Client, cPool *CapacityPool) {
	m := make(map[string]*CapacityPool)
	sdk.sdkClient.resources.GetCapacityPools().Range(func(k string, v *CapacityPool) bool {
		m[k] = v
		return true
	})
	m[cPool.FullName] = cPool
	setCapacityPools(sdk, m)
}

func clearCapacityPools(sdk *Client) {
	setCapacityPools(sdk, make(map[string]*CapacityPool))
}

func TestCheckForUnsatisfiedPools_NoPools(t *testing.T) {
	sPool1 := storage.NewStoragePool(nil, "pool1")
	sPool2 := storage.NewStoragePool(nil, "pool2")

	sdk := getFakeSDK(true)
	sdk.sdkClient.resources.SetStoragePools(map[string]storage.Pool{"pool1": sPool1, "pool2": sPool2})

	result := sdk.checkForUnsatisfiedPools(ctx)

	assert.Zero(t, len(result), "expected zero unsatisfied pools")
}

func TestCheckForUnsatisfiedPools_EmptyPools(t *testing.T) {
	sPool1 := storage.NewStoragePool(nil, "pool1")
	sPool1.InternalAttributes()[capacityPools] = ""
	sPool2 := storage.NewStoragePool(nil, "pool2")
	sPool2.InternalAttributes()[capacityPools] = ""

	sdk := getFakeSDK(true)
	sdk.sdkClient.resources.SetStoragePools(map[string]storage.Pool{"pool1": sPool1, "pool2": sPool2})

	result := sdk.checkForUnsatisfiedPools(ctx)

	assert.Zero(t, len(result), "expected zero unsatisfied pools for empty pools")
}

func TestCheckForUnsatisfiedPools_ValidPools(t *testing.T) {
	sPool1 := storage.NewStoragePool(nil, "pool1")
	sPool1.InternalAttributes()[capacityPools] = "CP1,CP3"
	sPool2 := storage.NewStoragePool(nil, "pool2")
	sPool2.InternalAttributes()[capacityPools] = "CP2,CP4"

	sdk := getFakeSDK(true)
	sdk.sdkClient.resources.SetStoragePools(map[string]storage.Pool{"pool1": sPool1, "pool2": sPool2})

	result := sdk.checkForUnsatisfiedPools(ctx)

	assert.Zero(t, len(result), "expected zero unsatisfied pools for valid pools")
}

func TestCheckForUnsatisfiedPools_OneInvalidPool(t *testing.T) {
	sPool1 := storage.NewStoragePool(nil, "pool1")
	sPool1.InternalAttributes()[capacityPools] = "CP3,CP4"
	sPool2 := storage.NewStoragePool(nil, "pool2")
	sPool2.InternalAttributes()[capacityPools] = "CP5"

	sdk := getFakeSDK(true)
	sdk.sdkClient.resources.SetStoragePools(map[string]storage.Pool{"pool1": sPool1, "pool2": sPool2})

	result := sdk.checkForUnsatisfiedPools(ctx)

	assert.Equal(t, 1, len(result), "expected 1 invalid pool error")
}

func TestCheckForUnsatisfiedPools_TwoInvalidPools(t *testing.T) {
	sPool1 := storage.NewStoragePool(nil, "pool1")
	sPool1.InternalAttributes()[serviceLevel] = ServiceLevelStandard
	sPool1.InternalAttributes()[capacityPools] = "CP3"
	sPool2 := storage.NewStoragePool(nil, "pool2")
	sPool2.InternalAttributes()[capacityPools] = "CP5"

	sdk := getFakeSDK(true)
	sdk.sdkClient.resources.SetStoragePools(map[string]storage.Pool{"pool1": sPool1, "pool2": sPool2})

	result := sdk.checkForUnsatisfiedPools(ctx)

	assert.Equal(t, 2, len(result), "expected 2 invalid pools error")
}

func TestCheckForNonexistentCapacityPools_NoPools(t *testing.T) {
	sdk := getFakeSDK(true)
	sdk.sdkClient.resources.SetStoragePools(make(map[string]storage.Pool))

	result := sdk.checkForNonexistentCapacityPools(ctx)

	assert.False(t, result, "expected no nonexistent capacity pools error")
}

func TestCheckForNonexistentCapacityPools_Empty(t *testing.T) {
	sPool := storage.NewStoragePool(nil, "pool")
	sPool.InternalAttributes()[capacityPools] = ""

	sdk := getFakeSDK(true)
	sdk.sdkClient.resources.SetStoragePools(map[string]storage.Pool{"pool": sPool})

	result := sdk.checkForNonexistentCapacityPools(ctx)

	assert.False(t, result, "expected no nonexistent capacity pools for empty pools")
}

func TestCheckForNonexistentCapacityPools_OK(t *testing.T) {
	sPool := storage.NewStoragePool(nil, "pool")
	sPool.InternalAttributes()[capacityPools] = "CP1,CP3"

	sdk := getFakeSDK(true)
	sdk.sdkClient.resources.SetStoragePools(map[string]storage.Pool{"pool": sPool})

	result := sdk.checkForNonexistentCapacityPools(ctx)

	assert.False(t, result, "expected no nonexistent capacity pools")
}

func TestCheckForNonexistentCapacityPools_Missing(t *testing.T) {
	sPool := storage.NewStoragePool(nil, "pool")
	sPool.InternalAttributes()[capacityPools] = "CP1,CP3,CP5"

	sdk := getFakeSDK(true)
	sdk.sdkClient.resources.SetStoragePools(map[string]storage.Pool{"pool": sPool})

	result := sdk.checkForNonexistentCapacityPools(ctx)

	assert.True(t, result, "expected capacity pools missing error")
}

func TestCheckForNonexistentNetworks_Empty(t *testing.T) {
	sPool := storage.NewStoragePool(nil, "pool")
	sPool.InternalAttributes()[network] = ""

	sdk := getFakeSDK(true)
	sdk.sdkClient.resources.SetStoragePools(map[string]storage.Pool{"pool": sPool})

	result := sdk.checkForNonexistentNetworks(ctx)

	assert.False(t, result, "expected no nonexistent network error")
}

func TestCheckForNonexistentNetworks_OK(t *testing.T) {
	sPool := storage.NewStoragePool(nil, "pool")
	sPool.InternalAttributes()[network] = NetworkFullName

	sdk := getFakeSDK(true)
	sdk.sdkClient.resources.SetStoragePools(map[string]storage.Pool{"pool": sPool})

	result := sdk.checkForNonexistentNetworks(ctx)

	assert.False(t, result, "expected no non existent network error")
}

func TestCheckForNonexistentNetworks_Missing(t *testing.T) {
	sPool := storage.NewStoragePool(nil, "pool")
	sPool.InternalAttributes()[network] = "projects/123456789/locations/myLocation/networks/missing"

	sdk := getFakeSDK(true)
	sdk.sdkClient.resources.SetStoragePools(map[string]storage.Pool{"pool": sPool})

	result := sdk.checkForNonexistentNetworks(ctx)

	assert.True(t, result, "expected network missing error")
}

func TestCapacityPools(t *testing.T) {
	sdk := getFakeSDK(true)
	sdk.sdkClient.resources.SetStoragePools(make(map[string]storage.Pool))

	expected := &[]*CapacityPool{
		sdk.capacityPool("CP1"),
		sdk.capacityPool("CP2"),
		sdk.capacityPool("CP3"),
		sdk.capacityPool("CP4"),
		sdk.capacityPool("CP6"),
	}
	if sdk.capacityPool("CP5") != nil {
		*expected = append(*expected, sdk.capacityPool("CP5"))
	}

	actual := sdk.CapacityPools()
	assert.ElementsMatch(t, *expected, *actual, "Did not get expected capacity pools")
}

func TestCapacityPool_FullNameAndEmpty(t *testing.T) {
	sdk := getFakeSDK(true)

	// Full name should resolve (O(1) map lookup) to same pool as short name (fallback scan)
	fullName := "projects/" + ProjectNumber + "/locations/" + Location + "/storagePools/CP1"
	assert.Equal(t, sdk.capacityPool("CP1"), sdk.capacityPool(fullName))

	// Empty input should return nil
	assert.Nil(t, sdk.capacityPool(""))
}

// TestCapacityPool_UnknownFullNameReturnsNil ensures that a full resource name not present
// in the cache returns nil (map GetOk path), and does not match by short name.
func TestCapacityPool_UnknownFullNameReturnsNil(t *testing.T) {
	sdk := getFakeSDK(true)

	unknownFullName := "projects/" + ProjectNumber + "/locations/" + Location + "/storagePools/nonexistent"
	assert.Nil(t, sdk.capacityPool(unknownFullName))
}

// TestCapacityPool_ShortNameFallback ensures that when the cache is keyed by full name,
// lookup by short name (Name) still returns the pool via fallback scan.
func TestCapacityPool_ShortNameFallback(t *testing.T) {
	sdk := getFakeSDK(true)

	byShort := sdk.capacityPool("CP2")
	byFull := sdk.capacityPool("projects/" + ProjectNumber + "/locations/" + Location + "/storagePools/CP2")
	assert.NotNil(t, byShort)
	assert.Equal(t, byShort, byFull)
	assert.Equal(t, "CP2", byShort.Name)
}

func TestCapacityPoolsForStoragePools(t *testing.T) {
	sdk := getFakeSDK(true)
	sdk.sdkClient.resources.SetStoragePools(make(map[string]storage.Pool))

	CP1 := sdk.capacityPool("CP1")
	CP2 := sdk.capacityPool("CP2")
	CP3 := sdk.capacityPool("CP3")

	sPool1 := storage.NewStoragePool(nil, "testPool1")
	sPool1.InternalAttributes()[capacityPools] = "CP3"

	sPool2 := storage.NewStoragePool(nil, "testPool2")
	sPool2.InternalAttributes()[capacityPools] = "CP1,CP2"

	sdk.sdkClient.resources.SetStoragePools(map[string]storage.Pool{sPool1.Name(): sPool1, sPool2.Name(): sPool2})

	expected := []*CapacityPool{CP1, CP2, CP3}

	actual := sdk.CapacityPoolsForStoragePools(context.TODO())

	assert.ElementsMatch(t, expected, actual, "Did not get expected capacity pools for storage pools")
}

func TestRefreshGCNVResources_CacheNotExpired(t *testing.T) {
	sdk := getFakeSDK()
	sdk.config.MaxCacheAge = 1 * time.Hour

	initialUpdateTime := time.Now()

	// Copy existing capacity pools into a plain map so we can set cache state.
	initialPoolMap := make(map[string]*CapacityPool)
	sdk.sdkClient.resources.GetCapacityPools().Range(func(k string, v *CapacityPool) bool {
		initialPoolMap[k] = v
		return true
	})

	// Mark the cache as fresh (so RefreshGCNVResources should return early without re-discovery).
	_, updater, unlocker := sdk.sdkClient.resources.LockAndCheckStale(0)
	updater(initialUpdateTime, initialPoolMap)
	unlocker()

	// Store references to verify they aren't replaced during refresh
	initialPoolCount := sdk.sdkClient.resources.GetCapacityPools().Length()
	initialPoolMapRef := sdk.sdkClient.resources.GetCapacityPools()
	// Store a specific pool reference to verify it's not replaced
	cp1FullName := "projects/" + ProjectNumber + "/locations/" + Location + "/storagePools/CP1"
	initialCP1 := sdk.sdkClient.resources.GetCapacityPools().Get(cp1FullName)

	err := sdk.RefreshGCNVResources(ctx)
	assert.NoError(t, err, "Should not error when cache is fresh")

	// Verify cache was not refreshed: lastUpdateTime should be unchanged
	assert.Equal(t, initialUpdateTime, sdk.sdkClient.resources.lastUpdateTime,
		"lastUpdateTime should not change when cache is fresh")

	// Verify capacity pool map was not modified (same map reference and count)
	assert.Equal(t, initialPoolCount, sdk.sdkClient.resources.GetCapacityPools().Length(),
		"Capacity pool map should not be refreshed when cache is fresh")
	assert.Equal(t, initialPoolMapRef, sdk.sdkClient.resources.GetCapacityPools(),
		"Capacity pool map reference should not change when cache is fresh")

	// Verify specific pool object is unchanged (not replaced)
	if initialCP1 != nil {
		cp1After := sdk.sdkClient.resources.GetCapacityPools().Get(cp1FullName)
		assert.Equal(t, initialCP1, cp1After,
			"Capacity pool object should not be replaced when cache is fresh")
	}
}

func TestCapacityPoolsForStoragePool_ExcludesOntapMode(t *testing.T) {
	sdk := getFakeSDK(true)
	sPool := storage.NewStoragePool(nil, "testPool")
	sPool.InternalAttributes()[network] = NetworkName

	ontapPool := &CapacityPool{
		Name:            "CP_ONTAP",
		FullName:        "projects/" + ProjectNumber + "/locations/" + Location + "/storagePools/CP_ONTAP",
		Location:        Location,
		ServiceLevel:    ServiceLevelPremium,
		State:           StateReady,
		NetworkName:     NetworkName,
		NetworkFullName: NetworkFullName,
		Mode:            StoragePoolModeOntap,
	}
	addCapacityPool(sdk, ontapPool)

	cPools := sdk.CapacityPoolsForStoragePool(context.TODO(), sPool, "Premium", "")
	assert.ElementsMatch(t, []*CapacityPool{sdk.capacityPool("CP1")}, cPools,
		"ONTAP-mode pool must not be selected for native GCNV provisioning")
}

func TestCapacityPoolsForStoragePool(t *testing.T) {
	sdk := getFakeSDK(true)
	CP1 := sdk.capacityPool("CP1")
	CP2 := sdk.capacityPool("CP2")
	CP3 := sdk.capacityPool("CP3")
	CP4 := sdk.capacityPool("CP4")
	CP6 := sdk.capacityPool("CP6")

	sPool := storage.NewStoragePool(nil, "testPool")

	tests := []struct {
		network       string
		capacityPools string
		serviceLevel  string
		expected      []*CapacityPool
	}{
		{
			network:       NetworkName,
			capacityPools: "",
			serviceLevel:  "Premium",
			expected:      []*CapacityPool{CP1},
		},
		{
			network:       "",
			capacityPools: "",
			serviceLevel:  "Standard",
			expected:      []*CapacityPool{CP2, CP6},
		},
		{
			network:       "",
			capacityPools: "",
			serviceLevel:  "Extreme",
			expected:      []*CapacityPool{CP3},
		},
		{
			network:       "",
			capacityPools: "",
			serviceLevel:  "Flex",
			expected:      []*CapacityPool{CP4},
		},
		{
			network:       "new-network",
			capacityPools: "",
			serviceLevel:  "Extreme",
			expected:      []*CapacityPool{},
		},
		{
			network:       NetworkName,
			capacityPools: "",
			serviceLevel:  "Standard",
			expected:      []*CapacityPool{CP2, CP6},
		},
		{
			network:       "fk-network",
			capacityPools: "",
			serviceLevel:  "Flex",
			expected:      []*CapacityPool{},
		},
		{
			network:       NetworkName,
			capacityPools: "CP1",
			serviceLevel:  "Premium",
			expected:      []*CapacityPool{CP1},
		},
		{
			network:       NetworkName,
			capacityPools: "CP5",
			serviceLevel:  "",
			expected:      []*CapacityPool{},
		},
		{
			network:       NetworkName,
			capacityPools: "CP1",
			serviceLevel:  "Premium",
			expected:      []*CapacityPool{CP1},
		},
		{
			network:       NetworkName,
			capacityPools: "CP1",
			serviceLevel:  "Standard",
			expected:      []*CapacityPool{},
		},
	}

	for _, test := range tests {

		sPool.InternalAttributes()[network] = test.network
		sPool.InternalAttributes()[capacityPools] = test.capacityPools

		cPools := sdk.CapacityPoolsForStoragePool(context.TODO(), sPool, test.serviceLevel, "")

		assert.ElementsMatch(t, test.expected, cPools, "Did not get expected capacity pools for storage pools")
	}
}

func TestFilterCapacityPoolsOnTopology_RegionalUnifiedPool(t *testing.T) {
	sdk := getFakeSDK(true)
	regionalUnifiedPool := &CapacityPool{
		Name:     "regional-unified",
		FullName: "projects/123/locations/us-central1/storagePools/regional-unified",
		Location: "us-central1",
		PoolType: StoragePoolTypeUnified,
		Zone:     "us-central1-a",
	}
	zonalPool := &CapacityPool{
		Name:     "zonal",
		FullName: "projects/123/locations/us-central1-a/storagePools/zonal",
		Location: "us-central1-a",
		PoolType: StoragePoolTypeUnified,
		Zone:     "us-central1-a",
	}
	requisiteTopologies := []map[string]string{
		{"topology.kubernetes.io/region": "us-central1", "topology.kubernetes.io/zone": "us-central1-b"},
		{"topology.kubernetes.io/region": "us-central1", "topology.kubernetes.io/zone": "us-central1-c"},
		{"topology.kubernetes.io/region": "us-central1", "topology.kubernetes.io/zone": "us-central1-f"},
	}

	actual := sdk.FilterCapacityPoolsOnTopology(ctx, []*CapacityPool{regionalUnifiedPool, zonalPool}, requisiteTopologies, nil)

	assert.Contains(t, actual, regionalUnifiedPool)
	assert.NotContains(t, actual, zonalPool)
}

func TestEnsureVolumeInValidCapacityPool(t *testing.T) {
	sdk := getFakeSDK(true)
	sdk.sdkClient.resources.SetStoragePools(make(map[string]storage.Pool))

	volume := &Volume{
		Name:         "V1",
		CapacityPool: "CP1",
		Location:     "fake-location",
	}
	assert.Nil(t, sdk.EnsureVolumeInValidCapacityPool(context.TODO(), volume),
		"ensureVolumeInvalidCapacityPool result not nil")

	sPool1 := storage.NewStoragePool(nil, "testPool1")
	sPool1.InternalAttributes()[capacityPools] = "CP3"
	sdk.sdkClient.resources.SetStoragePools(map[string]storage.Pool{sPool1.Name(): sPool1})

	assert.NotNil(t, sdk.EnsureVolumeInValidCapacityPool(context.TODO(), volume),
		"ensureVolumeInvalidCapacityPool result nil")

	sPool2 := storage.NewStoragePool(nil, "testPool2")
	sPool2.InternalAttributes()[capacityPools] = "CP1"
	sdk.sdkClient.resources.SetStoragePools(map[string]storage.Pool{sPool1.Name(): sPool1, sPool2.Name(): sPool2})

	assert.Nil(t, sdk.EnsureVolumeInValidCapacityPool(context.TODO(), volume),
		"ensureVolumeInvalidCapacityPool result not nil")
}

func TestDumpGCNVResources(t *testing.T) {
	sPool := storage.NewStoragePool(nil, "pool")
	sPool.InternalAttributes()[network] = NetworkFullName

	sdk := getFakeSDK(true)
	sdk.sdkClient.resources.SetStoragePools(map[string]storage.Pool{"pool": sPool})

	discoveryTraceEnabled := sdk.config.DebugTraceFlags["api"]

	driverName := sdk.config.StorageDriverName
	sdk.dumpGCNVResources(ctx, driverName, discoveryTraceEnabled)
}

// Auto-Tiering Discovery Tests

func TestCapacityPoolDiscovery_AutoTieringEnabled(t *testing.T) {
	sdk := getFakeSDK()

	// Create a capacity pool with auto-tiering enabled
	cpWithAutoTiering := &CapacityPool{
		Name:            "CP_AutoTier",
		FullName:        "projects/" + ProjectNumber + "/locations/" + Location + "/storagePools/CP_AutoTier",
		Location:        Location,
		ServiceLevel:    ServiceLevelPremium,
		State:           StateReady,
		NetworkName:     NetworkName,
		NetworkFullName: NetworkFullName,
		AutoTiering:     true,
	}
	addCapacityPool(sdk, cpWithAutoTiering)

	// Verify the capacity pool has auto-tiering enabled
	discoveredPool := sdk.capacityPool("CP_AutoTier")
	assert.NotNil(t, discoveredPool, "capacity pool should be discovered")
	assert.True(t, discoveredPool.AutoTiering, "auto-tiering should be enabled")
}

func TestCapacityPoolDiscovery_AutoTieringDisabled(t *testing.T) {
	sdk := getFakeSDK()

	// Create a capacity pool with auto-tiering disabled
	cpWithoutAutoTiering := &CapacityPool{
		Name:            "CP_NoAutoTier",
		FullName:        "projects/" + ProjectNumber + "/locations/" + Location + "/storagePools/CP_NoAutoTier",
		Location:        Location,
		ServiceLevel:    ServiceLevelStandard,
		State:           StateReady,
		NetworkName:     NetworkName,
		NetworkFullName: NetworkFullName,
		AutoTiering:     false,
	}
	addCapacityPool(sdk, cpWithoutAutoTiering)

	// Verify the capacity pool has auto-tiering disabled
	discoveredPool := sdk.capacityPool("CP_NoAutoTier")
	assert.NotNil(t, discoveredPool, "capacity pool should be discovered")
	assert.False(t, discoveredPool.AutoTiering, "auto-tiering should be disabled")
}

func TestCapacityPoolDiscovery_MixedAutoTiering(t *testing.T) {
	sdk := getFakeSDK()

	// Create capacity pools with mixed auto-tiering capabilities
	cpWithAutoTiering := &CapacityPool{
		Name:            "CP_WithAutoTier",
		FullName:        "projects/" + ProjectNumber + "/locations/" + Location + "/storagePools/CP_WithAutoTier",
		Location:        Location,
		ServiceLevel:    ServiceLevelPremium,
		State:           StateReady,
		NetworkName:     NetworkName,
		NetworkFullName: NetworkFullName,
		AutoTiering:     true,
	}
	cpWithoutAutoTiering := &CapacityPool{
		Name:            "CP_WithoutAutoTier",
		FullName:        "projects/" + ProjectNumber + "/locations/" + Location + "/storagePools/CP_WithoutAutoTier",
		Location:        Location,
		ServiceLevel:    ServiceLevelStandard,
		State:           StateReady,
		NetworkName:     NetworkName,
		NetworkFullName: NetworkFullName,
		AutoTiering:     false,
	}

	addCapacityPool(sdk, cpWithAutoTiering)
	addCapacityPool(sdk, cpWithoutAutoTiering)

	// Verify both pools are discovered with correct auto-tiering settings
	poolWithAutoTier := sdk.capacityPool("CP_WithAutoTier")
	assert.NotNil(t, poolWithAutoTier, "capacity pool with auto-tiering should be discovered")
	assert.True(t, poolWithAutoTier.AutoTiering, "auto-tiering should be enabled")

	poolWithoutAutoTier := sdk.capacityPool("CP_WithoutAutoTier")
	assert.NotNil(t, poolWithoutAutoTier, "capacity pool without auto-tiering should be discovered")
	assert.False(t, poolWithoutAutoTier.AutoTiering, "auto-tiering should be disabled")
}

func TestCapacityPoolDiscovery_DefaultAutoTieringFalse(t *testing.T) {
	sdk := getFakeSDK(true)

	// Verify existing capacity pools have auto-tiering set to false by default
	// (since they were created without the AutoTiering field in getFakeSDK)
	cp1 := sdk.capacityPool("CP1")
	assert.NotNil(t, cp1, "CP1 should exist")
	assert.False(t, cp1.AutoTiering, "auto-tiering should default to false")

	cp2 := sdk.capacityPool("CP2")
	assert.NotNil(t, cp2, "CP2 should exist")
	assert.False(t, cp2.AutoTiering, "auto-tiering should default to false")
}

// Capacity Pool Filtering with Auto-Tiering Tests

func TestCapacityPoolsForStoragePool_WithAutoTiering(t *testing.T) {
	sdk := getFakeSDK()

	// Add capacity pools with auto-tiering enabled
	cpAutoTier1 := &CapacityPool{
		Name:            "CP_AutoTier1",
		FullName:        "projects/" + ProjectNumber + "/locations/" + Location + "/storagePools/CP_AutoTier1",
		Location:        Location,
		ServiceLevel:    ServiceLevelPremium,
		State:           StateReady,
		NetworkName:     NetworkName,
		NetworkFullName: NetworkFullName,
		AutoTiering:     true,
	}
	cpAutoTier2 := &CapacityPool{
		Name:            "CP_AutoTier2",
		FullName:        "projects/" + ProjectNumber + "/locations/" + Location + "/storagePools/CP_AutoTier2",
		Location:        Location,
		ServiceLevel:    ServiceLevelStandard,
		State:           StateReady,
		NetworkName:     NetworkName,
		NetworkFullName: NetworkFullName,
		AutoTiering:     true,
	}

	addCapacityPool(sdk, cpAutoTier1)
	addCapacityPool(sdk, cpAutoTier2)

	// Create storage pool that references auto-tiering capacity pools
	sPool := storage.NewStoragePool(nil, "testPool")
	sPool.InternalAttributes()[capacityPools] = "CP_AutoTier1,CP_AutoTier2"

	// Get capacity pools for storage pool
	cPools := sdk.CapacityPoolsForStoragePool(ctx, sPool, "", "")

	// Verify both pools are returned
	assert.Equal(t, 2, len(cPools), "expected 2 capacity pools")

	// Verify both have auto-tiering enabled
	for _, cPool := range cPools {
		assert.True(t, cPool.AutoTiering, "capacity pool should have auto-tiering enabled")
	}
}

func TestCapacityPoolsForStoragePool_FilterByServiceLevelWithAutoTiering(t *testing.T) {
	sdk := getFakeSDK()

	// Clear existing capacity pools from getFakeSDK to have a clean slate
	clearCapacityPools(sdk)

	// Add capacity pools with different service levels and auto-tiering
	cpPremium := &CapacityPool{
		Name:            "CP_Premium_AutoTier",
		FullName:        "projects/" + ProjectNumber + "/locations/" + Location + "/storagePools/CP_Premium_AutoTier",
		Location:        Location,
		ServiceLevel:    ServiceLevelPremium,
		State:           StateReady,
		NetworkName:     NetworkName,
		NetworkFullName: NetworkFullName,
		AutoTiering:     true,
	}
	cpStandard := &CapacityPool{
		Name:            "CP_Standard_AutoTier",
		FullName:        "projects/" + ProjectNumber + "/locations/" + Location + "/storagePools/CP_Standard_AutoTier",
		Location:        Location,
		ServiceLevel:    ServiceLevelStandard,
		State:           StateReady,
		NetworkName:     NetworkName,
		NetworkFullName: NetworkFullName,
		AutoTiering:     true,
	}

	addCapacityPool(sdk, cpPremium)
	addCapacityPool(sdk, cpStandard)

	// Create storage pool without specific capacity pool filter
	sPool := storage.NewStoragePool(nil, "testPool")
	sPool.InternalAttributes()[network] = NetworkName

	// Filter by Premium service level
	cPools := sdk.CapacityPoolsForStoragePool(ctx, sPool, ServiceLevelPremium, "")

	// Should only get Premium pool with auto-tiering
	assert.Equal(t, 1, len(cPools), "expected 1 Premium capacity pool")
	assert.Equal(t, "CP_Premium_AutoTier", cPools[0].Name, "expected Premium pool")
	assert.True(t, cPools[0].AutoTiering, "Premium pool should have auto-tiering enabled")
}

func TestCapacityPools_ReturnsAllWithAutoTiering(t *testing.T) {
	sdk := getFakeSDK()

	// Add a capacity pool with auto-tiering
	cpAutoTier := &CapacityPool{
		Name:            "CP_AutoTier",
		FullName:        "projects/" + ProjectNumber + "/locations/" + Location + "/storagePools/CP_AutoTier",
		Location:        Location,
		ServiceLevel:    ServiceLevelPremium,
		State:           StateReady,
		NetworkName:     NetworkName,
		NetworkFullName: NetworkFullName,
		AutoTiering:     true,
	}
	addCapacityPool(sdk, cpAutoTier)

	// Get all capacity pools
	allPools := sdk.CapacityPools()

	// Should include the new pool with auto-tiering
	found := false
	for _, pool := range *allPools {
		if pool.Name == "CP_AutoTier" {
			found = true
			assert.True(t, pool.AutoTiering, "pool should have auto-tiering enabled")
			break
		}
	}
	assert.True(t, found, "auto-tiering pool should be in the list")
}

// TestListComputeZones pins that ListComputeZones lists the zones of the configured project and region and follows
// every page.
func TestListComputeZones(t *testing.T) {
	tests := []struct {
		name         string
		pages        map[string]string
		want         []string
		wantRequests []string
	}{
		{
			name:         "one page",
			pages:        map[string]string{"": `{"items":[{"name":"fake-location-a"},{"name":"fake-location-b"}]}`},
			want:         []string{flexZoneA, flexZoneB},
			wantRequests: []string{testZonesPath + "?pageToken="},
		},
		{
			name: "two pages",
			pages: map[string]string{
				"":       `{"items":[{"name":"fake-location-a"}],"nextPageToken":"page-2"}`,
				"page-2": `{"items":[{"name":"fake-location-b"}]}`,
			},
			want:         []string{flexZoneA, flexZoneB},
			wantRequests: []string{testZonesPath + "?pageToken=", testZonesPath + "?pageToken=page-2"},
		},
		{
			name:         "no zones",
			pages:        map[string]string{"": `{}`},
			wantRequests: []string{testZonesPath + "?pageToken="},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			zones := &fakeZones{pages: test.pages}
			sdk := getFakeSDK()
			sdk.sdkClient.compute = newFakeComputeClient(t, zones.ServeHTTP)

			got := sdk.ListComputeZones(ctx)

			assert.Equal(t, test.want, got, "ListComputeZones must return every zone in order")
			assert.Equal(t, test.wantRequests, zones.requests(t), "every page of the configured region must be listed")
		})
	}
}

// TestDiscoverCapacityPools pins that discoverCapacityPools lists storage pools in the configured region, and in
// every compute zone when a Flex storage pool is configured, follows every page, and converts each storage pool.
func TestDiscoverCapacityPools(t *testing.T) {
	fullPool := testGCNVStoragePool(Location, "CP1", netapppb.ServiceLevel_EXTREME)
	fullPool.State = netapppb.StoragePool_CREATING
	fullPool.Zone = flexZoneA
	fullPool.AllowAutoTiering = true
	fullPool.Type = new(netapppb.StoragePoolType_UNIFIED)
	fullPool.Mode = new(netapppb.Mode_DEFAULT)

	fullWant := testDiscoveredPool(Location, "CP1", ServiceLevelExtreme)
	fullWant.State = StoragePoolStateCreating
	fullWant.Zone = flexZoneA
	fullWant.AutoTiering = true
	fullWant.PoolType = StoragePoolTypeUnified
	fullWant.Mode = netapppb.Mode_DEFAULT.String()

	cp1 := testGCNVStoragePool(Location, "CP1", netapppb.ServiceLevel_PREMIUM)
	cp2 := testGCNVStoragePool(Location, "CP2", netapppb.ServiceLevel_STANDARD)
	flexB := testGCNVStoragePool(flexZoneB, "flex-b", netapppb.ServiceLevel_FLEX)
	const twoZones = `{"items":[{"name":"fake-location-a"},{"name":"fake-location-b"}]}`

	tests := []struct {
		name             string
		flex             bool
		listStoragePools func(*netapppb.ListStoragePoolsRequest) (*netapppb.ListStoragePoolsResponse, error)
		want             []*CapacityPool
		wantRequests     []*netapppb.ListStoragePoolsRequest
		wantZoneRequests int
		assertErr        assert.ErrorAssertionFunc
	}{
		{
			name:             "every field is converted",
			listStoragePools: storagePoolsIn(Location, fullPool),
			want:             []*CapacityPool{fullWant},
			wantRequests:     []*netapppb.ListStoragePoolsRequest{listStoragePoolsRequest(Location, "")},
			assertErr:        assert.NoError,
		},
		{
			name: "every page is read",
			listStoragePools: listStoragePoolsFrom(map[storagePoolPage]*netapppb.ListStoragePoolsResponse{
				{parent: testBaseID(Location)}: {
					StoragePools:  []*netapppb.StoragePool{cp1},
					NextPageToken: "page-2",
				},
				{parent: testBaseID(Location), token: "page-2"}: {StoragePools: []*netapppb.StoragePool{cp2}},
			}),
			want: []*CapacityPool{
				testDiscoveredPool(Location, "CP1", ServiceLevelPremium),
				testDiscoveredPool(Location, "CP2", ServiceLevelStandard),
			},
			wantRequests: []*netapppb.ListStoragePoolsRequest{
				listStoragePoolsRequest(Location, ""), listStoragePoolsRequest(Location, "page-2"),
			},
			assertErr: assert.NoError,
		},
		{
			name: "Flex storage pool adds every compute zone",
			flex: true,
			listStoragePools: listStoragePoolsFrom(map[storagePoolPage]*netapppb.ListStoragePoolsResponse{
				{parent: testBaseID(Location)}:  {StoragePools: []*netapppb.StoragePool{cp1}},
				{parent: testBaseID(flexZoneB)}: {StoragePools: []*netapppb.StoragePool{flexB}},
			}),
			want: []*CapacityPool{
				testDiscoveredPool(Location, "CP1", ServiceLevelPremium),
				testDiscoveredPool(flexZoneB, "flex-b", ServiceLevelFlex),
			},
			wantRequests: []*netapppb.ListStoragePoolsRequest{
				listStoragePoolsRequest(Location, ""),
				listStoragePoolsRequest(flexZoneA, ""),
				listStoragePoolsRequest(flexZoneB, ""),
			},
			wantZoneRequests: 1,
			assertErr:        assert.NoError,
		},
		{
			name:             "no storage pools",
			listStoragePools: storagePoolsIn(Location),
			wantRequests:     []*netapppb.ListStoragePoolsRequest{listStoragePoolsRequest(Location, "")},
			assertErr:        isNotFound,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fake := &fakeNetAppServer{listStoragePools: test.listStoragePools}
			sdk := newFakeGCNVClient(t, fake)
			zones := &fakeZones{pages: map[string]string{"": twoZones}}
			sdk.sdkClient.compute = newFakeComputeClient(t, zones.ServeHTTP)
			if test.flex {
				sPool := storage.NewStoragePool(nil, "flex-pool")
				sPool.InternalAttributes()[serviceLevel] = ServiceLevelFlex
				sdk.sdkClient.resources.SetStoragePools(map[string]storage.Pool{sPool.Name(): sPool})
			}

			got, err := sdk.discoverCapacityPools(ctx)

			test.assertErr(t, err, "discoverCapacityPools must fail only when no storage pool is found")
			if test.want == nil {
				assert.Nil(t, got, "no pools must be returned when none are found")
			} else {
				require.NotNil(t, got, "the discovered pools must be returned")
				assert.Equal(t, test.want, *got, "every storage pool must be converted in listing order")
			}
			reqs := requestsOf[*netapppb.ListStoragePoolsRequest](t, fake, "ListStoragePools")
			require.Len(t, reqs, len(test.wantRequests), "one list request must be sent per location and page")
			for i, want := range test.wantRequests {
				assertProtoEqual(t, want, reqs[i], "list requests must name each location and page, in order")
			}
			assert.Len(t, zones.requests(t), test.wantZoneRequests, "compute zones must be listed only for Flex")
		})
	}
}

// TestDiscoverCapacityPoolsWithRetry pins that discoverCapacityPoolsWithRetry returns the discovered pools, and that
// finding no pools is not retried.
func TestDiscoverCapacityPoolsWithRetry(t *testing.T) {
	tests := []struct {
		name      string
		pools     []*netapppb.StoragePool
		want      []*CapacityPool
		assertErr assert.ErrorAssertionFunc
	}{
		{
			name:      "pools found",
			pools:     []*netapppb.StoragePool{testGCNVStoragePool(Location, "CP1", netapppb.ServiceLevel_PREMIUM)},
			want:      []*CapacityPool{testDiscoveredPool(Location, "CP1", ServiceLevelPremium)},
			assertErr: assert.NoError,
		},
		{
			name:      "no pools is not retried",
			assertErr: isNotFound,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fake := &fakeNetAppServer{listStoragePools: storagePoolsIn(Location, test.pools...)}
			sdk := newFakeGCNVClient(t, fake)

			got, err := sdk.discoverCapacityPoolsWithRetry(ctx)

			test.assertErr(t, err, "discoverCapacityPoolsWithRetry must return the discovery error")
			if test.want == nil {
				assert.Nil(t, got, "no pools must be returned when none are found")
			} else {
				require.NotNil(t, got, "the discovered pools must be returned")
				assert.Equal(t, test.want, *got, "the discovered pools must be returned unchanged")
			}
			assert.Equal(t, []string{"ListStoragePools"}, fake.methods(), "discovery must run exactly once")
		})
	}
}

// TestDiscoverGCNVResources pins that DiscoverGCNVResources swaps the discovered pools into the cache, keyed by full
// name, only when discovery succeeds.
func TestDiscoverGCNVResources(t *testing.T) {
	cp1 := testDiscoveredPool(Location, "CP1", ServiceLevelPremium)

	tests := []struct {
		name        string
		pools       []*netapppb.StoragePool
		wantUpdates []map[string]*CapacityPool
		assertErr   assert.ErrorAssertionFunc
	}{
		{
			name:        "discovered pools are cached",
			pools:       []*netapppb.StoragePool{testGCNVStoragePool(Location, "CP1", netapppb.ServiceLevel_PREMIUM)},
			wantUpdates: []map[string]*CapacityPool{{cp1.FullName: cp1}},
			assertErr:   assert.NoError,
		},
		{
			name:      "failed discovery leaves the cache alone",
			assertErr: isNotFound,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fake := &fakeNetAppServer{listStoragePools: storagePoolsIn(Location, test.pools...)}
			sdk := newFakeGCNVClient(t, fake)
			var updates []map[string]*CapacityPool
			updater := func(_ time.Time, cPools map[string]*CapacityPool) { updates = append(updates, cPools) }

			err := sdk.DiscoverGCNVResources(ctx, updater)

			test.assertErr(t, err, "DiscoverGCNVResources must return the discovery error")
			assert.Equal(t, test.wantUpdates, updates, "the cache must be updated once, and only on success")
		})
	}
}

// TestRefreshGCNVResources_StaleCache pins that a stale cache is rediscovered, that a failed discovery keeps the
// cached pools and their age, and that a storage pool no capacity pool satisfies is reported.
func TestRefreshGCNVResources_StaleCache(t *testing.T) {
	oldPool := &CapacityPool{
		Name:         "CP-old",
		FullName:     testBaseID(Location) + "/storagePools/CP-old",
		Location:     Location,
		ServiceLevel: ServiceLevelPremium,
		State:        StoragePoolStateReady,
	}
	staleAt := time.Now().Add(-time.Hour)
	standardCP1 := testGCNVStoragePool(Location, "CP1", netapppb.ServiceLevel_STANDARD)

	tests := []struct {
		name          string
		pools         []*netapppb.StoragePool
		wantCached    []string
		wantRefreshed bool
		assertErr     assert.ErrorAssertionFunc
	}{
		{
			name:          "discovered pools replace the cache",
			pools:         []*netapppb.StoragePool{testGCNVStoragePool(Location, "CP1", netapppb.ServiceLevel_PREMIUM)},
			wantCached:    []string{testCapacityPoolFullName},
			wantRefreshed: true,
			assertErr:     assert.NoError,
		},
		{
			name:          "storage pool not satisfied by the discovered pools",
			pools:         []*netapppb.StoragePool{standardCP1},
			wantCached:    []string{testCapacityPoolFullName},
			wantRefreshed: true,
			assertErr: func(t assert.TestingT, err error, msgAndArgs ...any) bool {
				return assert.ErrorContains(t, err, "Trident pool pool1", msgAndArgs...)
			},
		},
		{
			name:       "failed discovery keeps the cache",
			wantCached: []string{oldPool.FullName},
			assertErr:  isNotFound,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fake := &fakeNetAppServer{listStoragePools: storagePoolsIn(Location, test.pools...)}
			sdk := newFakeGCNVClient(t, fake)
			_, updater, unlock := sdk.sdkClient.resources.LockAndCheckStale(0)
			updater(staleAt, map[string]*CapacityPool{oldPool.FullName: oldPool})
			unlock()
			sPool := storage.NewStoragePool(nil, "pool1")
			sPool.InternalAttributes()[serviceLevel] = ServiceLevelPremium
			sdk.sdkClient.resources.SetStoragePools(map[string]storage.Pool{sPool.Name(): sPool})

			err := sdk.RefreshGCNVResources(ctx)

			test.assertErr(t, err, "RefreshGCNVResources must return discovery and storage pool errors")
			assert.Equal(t, []string{"ListStoragePools"}, fake.methods(), "a stale cache must be rediscovered")
			assert.Equal(t, test.wantCached, cachedPoolNames(sdk), "the cache must hold the expected pools")
			if test.wantRefreshed {
				assert.True(t, sdk.sdkClient.resources.lastUpdateTime.After(staleAt), "the cache age must be reset")
			} else {
				assert.Equal(t, staleAt, sdk.sdkClient.resources.lastUpdateTime, "the cache age must be kept")
			}
		})
	}
}

// TestCapacityPoolsForStoragePool_TieringPolicy pins that the auto tiering policy keeps only the remaining capacity
// pools that allow auto-tiering, skipping empty cache entries, and that any other policy keeps them all.
func TestCapacityPoolsForStoragePool_TieringPolicy(t *testing.T) {
	premiumTiering := &CapacityPool{
		Name: "premium-tiering", FullName: testBaseID(Location) + "/storagePools/premium-tiering",
		ServiceLevel: ServiceLevelPremium, AutoTiering: true,
	}
	premiumPlain := &CapacityPool{
		Name: "premium-plain", FullName: testBaseID(Location) + "/storagePools/premium-plain",
		ServiceLevel: ServiceLevelPremium,
	}
	standardTiering := &CapacityPool{
		Name: "standard-tiering", FullName: testBaseID(Location) + "/storagePools/standard-tiering",
		ServiceLevel: ServiceLevelStandard, AutoTiering: true,
	}
	cached := map[string]*CapacityPool{
		premiumTiering.FullName:  premiumTiering,
		premiumPlain.FullName:    premiumPlain,
		standardTiering.FullName: standardTiering,
	}

	tests := []struct {
		name          string
		withNilEntry  bool
		serviceLevel  string
		tieringPolicy string
		want          []*CapacityPool
	}{
		{
			name:          "auto keeps the auto-tiering pools",
			tieringPolicy: drivers.TieringPolicyAuto,
			want:          []*CapacityPool{premiumTiering, standardTiering},
		},
		{
			name:          "auto applies after the service level filter",
			serviceLevel:  ServiceLevelPremium,
			tieringPolicy: drivers.TieringPolicyAuto,
			want:          []*CapacityPool{premiumTiering},
		},
		{
			name:          "auto skips an empty cache entry",
			withNilEntry:  true,
			tieringPolicy: drivers.TieringPolicyAuto,
			want:          []*CapacityPool{premiumTiering, standardTiering},
		},
		{
			name:          "none keeps every pool",
			tieringPolicy: drivers.TieringPolicyNone,
			want:          []*CapacityPool{premiumTiering, premiumPlain, standardTiering},
		},
		{
			name: "no policy keeps every pool",
			want: []*CapacityPool{premiumTiering, premiumPlain, standardTiering},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			sdk := getFakeSDK()
			cPools := make(map[string]*CapacityPool, len(cached)+1)
			for fullName, cPool := range cached {
				cPools[fullName] = cPool
			}
			if test.withNilEntry {
				cPools[testBaseID(Location)+"/storagePools/missing"] = nil
			}
			setCapacityPools(sdk, cPools)

			got := sdk.CapacityPoolsForStoragePool(ctx, storage.NewStoragePool(nil, "pool1"),
				test.serviceLevel, test.tieringPolicy)

			assert.ElementsMatch(t, test.want, got, "only pools matching the tiering policy must remain")
		})
	}
}

// TestFilterCapacityPoolsOnTopology_ZonalPools pins that a zonal capacity pool matches a topology naming its zone,
// even when the topology also names the region, that a regional pool always matches, and that a preferred topology
// puts its zone first.
func TestFilterCapacityPoolsOnTopology_ZonalPools(t *testing.T) {
	zonalA := &CapacityPool{Name: "zonal-a", Location: flexZoneA, Zone: flexZoneA}
	zonalB := &CapacityPool{Name: "zonal-b", Location: flexZoneB, Zone: flexZoneB}
	regional := &CapacityPool{Name: "regional", Location: Location, Zone: flexZoneA}
	topologyIn := func(zone string) map[string]string {
		return map[string]string{"topology.kubernetes.io/region": Location, "topology.kubernetes.io/zone": zone}
	}

	tests := []struct {
		name      string
		requisite []map[string]string
		preferred []map[string]string
		want      []*CapacityPool
		wantFirst *CapacityPool
	}{
		{
			name:      "topology without a region or zone matches every pool",
			requisite: []map[string]string{{"example.com/rack": "rack-1"}},
			want:      []*CapacityPool{zonalA, zonalB, regional},
		},
		{
			name:      "zonal pool in a zone-only topology matches",
			requisite: []map[string]string{{"topology.kubernetes.io/zone": flexZoneA}},
			want:      []*CapacityPool{zonalA, regional},
		},
		{
			name:      "zonal pool in the topology zone matches",
			requisite: []map[string]string{topologyIn(flexZoneA)},
			want:      []*CapacityPool{zonalA, regional},
		},
		{
			name:      "zonal pools in either topology zone match",
			requisite: []map[string]string{topologyIn(flexZoneA), topologyIn(flexZoneB)},
			want:      []*CapacityPool{zonalA, zonalB, regional},
		},
		{
			name:      "preferred zone comes first",
			requisite: []map[string]string{topologyIn(flexZoneA), topologyIn(flexZoneB)},
			preferred: []map[string]string{{"topology.kubernetes.io/zone": flexZoneB}},
			want:      []*CapacityPool{zonalA, zonalB, regional},
			wantFirst: zonalB,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			sdk := getFakeSDK()

			got := sdk.FilterCapacityPoolsOnTopology(ctx, []*CapacityPool{zonalA, zonalB, regional},
				test.requisite, test.preferred)

			assert.ElementsMatch(t, test.want, got,
				"each matching pool must be returned once when the requisite topologies do not overlap")
			if test.wantFirst != nil {
				require.NotEmpty(t, got, "the preferred pool must be returned")
				assert.Same(t, test.wantFirst, got[0], "the pool in the preferred zone must come first")
			}
		})
	}
}
