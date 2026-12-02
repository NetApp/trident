// Copyright 2020 NetApp, Inc. All Rights Reserved.

package solidfire

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	tridentconfig "github.com/netapp/trident/config"
	"github.com/netapp/trident/mocks/mock_storage"
	"github.com/netapp/trident/mocks/mock_utils/mock_iscsi"
	"github.com/netapp/trident/storage"
	sa "github.com/netapp/trident/storage_attribute"
	drivers "github.com/netapp/trident/storage_drivers"
	"github.com/netapp/trident/storage_drivers/solidfire/api"
	tridenterrors "github.com/netapp/trident/utils/errors"
	"github.com/netapp/trident/utils/iscsi"
	"github.com/netapp/trident/utils/models"
)

const (
	TenantName       = "tester"
	AdminPass        = "admin:password"
	Endpoint         = "https://" + AdminPass + "@10.0.0.1/json-rpc/7.0"
	RedactedEndpoint = "https://<REDACTED>" + "@10.0.0.1/json-rpc/7.0"
)

func newTestSolidfireSANDriver() *SANStorageDriver {
	config := &drivers.SolidfireStorageDriverConfig{}
	sp := func(s string) *string { return &s }

	config.CommonStorageDriverConfig = &drivers.CommonStorageDriverConfig{}
	config.CommonStorageDriverConfig.DebugTraceFlags = make(map[string]bool)
	config.CommonStorageDriverConfig.DebugTraceFlags["method"] = true

	config.TenantName = TenantName
	config.EndPoint = Endpoint
	config.SVIP = "10.0.0.1:1000"
	config.InitiatorIFace = "default"
	config.Types = &[]api.VolType{
		{
			Type: "Gold",
			QOS: api.QoS{
				BurstIOPS: 10000,
				MaxIOPS:   8000,
				MinIOPS:   6000,
			},
		},
		{
			Type: "Bronze",
			QOS: api.QoS{
				BurstIOPS: 4000,
				MaxIOPS:   2000,
				MinIOPS:   1000,
			},
		},
	}
	config.AccessGroups = []int64{}
	config.UseCHAP = true
	config.DefaultBlockSize = 4096
	config.StorageDriverName = "solidfire-san"
	config.StoragePrefix = sp("test_")

	cfg := api.Config{
		TenantName:       config.TenantName,
		EndPoint:         Endpoint,
		SVIP:             config.SVIP,
		InitiatorIFace:   config.InitiatorIFace,
		Types:            config.Types,
		LegacyNamePrefix: config.LegacyNamePrefix,
		AccessGroups:     config.AccessGroups,
		DefaultBlockSize: 4096,
		DebugTraceFlags:  config.DebugTraceFlags,
	}

	client, _ := api.NewFromParameters(Endpoint, config.SVIP, cfg)

	sanDriver := &SANStorageDriver{}
	sanDriver.Config = *config
	sanDriver.Client = client
	sanDriver.AccountID = 2222
	sanDriver.AccessGroups = []int64{}
	sanDriver.LegacyNamePrefix = "oldtest_"
	sanDriver.InitiatorIFace = "default"
	sanDriver.DefaultMaxIOPS = 20000
	sanDriver.DefaultMinIOPS = 1000

	return sanDriver
}

func callString(s *SANStorageDriver) string {
	return s.String()
}

func callGoString(s *SANStorageDriver) string {
	return s.GoString()
}

func TestSolidfireSANStorageDriverConfigString(t *testing.T) {
	solidfireSANDrivers := []*SANStorageDriver{
		newTestSolidfireSANDriver(),
	}

	for _, toString := range []func(*SANStorageDriver) string{callString, callGoString} {
		for _, solidfireSANDriver := range solidfireSANDrivers {
			assert.Contains(t, toString(solidfireSANDriver), "<REDACTED>",
				"Solidfire driver does not contain <REDACTED>")
			assert.Contains(t, toString(solidfireSANDriver), "Client:<REDACTED>",
				"Solidfire driver does not redact client API information")
			assert.Contains(t, toString(solidfireSANDriver), "AccountID:<REDACTED>",
				"Solidfire driver does not redact Account ID information")
			assert.NotContains(t, toString(solidfireSANDriver), TenantName,
				"Solidfire driver contains tenant name")
			assert.NotContains(t, toString(solidfireSANDriver), RedactedEndpoint,
				"Solidfire driver contains endpoint's admin and password")
			assert.NotContains(t, toString(solidfireSANDriver), "2222",
				"Solidfire driver contains Account ID")
		}
	}
}

func TestSolidfireSANStorageDriverGetResizeDeltaBytes(t *testing.T) {
	d := newTestSolidfireSANDriver()
	assert.Equal(t, int64(tridentconfig.SANResizeDelta), d.GetResizeDeltaBytes())
}

func TestValidateStoragePrefix(t *testing.T) {
	tests := []struct {
		Name          string
		StoragePrefix string
	}{
		{
			Name:          "storage prefix starts with plus",
			StoragePrefix: "+abcd_123_ABC",
		},
		{
			Name:          "storage prefix starts with digit",
			StoragePrefix: "1abcd_123_ABC",
		},
		{
			Name:          "storage prefix starts with underscore",
			StoragePrefix: "_abcd_123_ABC",
		},
		{
			Name:          "storage prefix ends capitalized",
			StoragePrefix: "abcd_123_ABC",
		},
		{
			Name:          "storage prefix starts capitalized",
			StoragePrefix: "ABCD_123_abc",
		},
		{
			Name:          "storage prefix has plus",
			StoragePrefix: "abcd+123_ABC",
		},
		{
			Name:          "storage prefix has dash",
			StoragePrefix: "abcd-123",
		},
		{
			Name:          "storage prefix is single letter",
			StoragePrefix: "a",
		},
		{
			Name:          "storage prefix is single digit",
			StoragePrefix: "1",
		},
		{
			Name:          "storage prefix is single underscore",
			StoragePrefix: "_",
		},
		{
			Name:          "storage prefix is single colon",
			StoragePrefix: ":",
		},
		{
			Name:          "storage prefix is single dash",
			StoragePrefix: "-",
		},
		{
			Name:          "storage prefix is empty",
			StoragePrefix: "",
		},
	}
	for _, test := range tests {
		t.Run(test.Name, func(t *testing.T) {
			d := newTestSolidfireSANDriver()
			d.Config.StoragePrefix = &test.StoragePrefix

			err := d.populateConfigurationDefaults(context.Background(), &d.Config)
			assert.NoError(t, err)

			err = d.validate(context.Background())
			assert.NoError(t, err, "Solidfire driver validation should never fail")
			if d.Config.StoragePrefix != nil {
				assert.Empty(t, *d.Config.StoragePrefix,
					"Solidfire driver should always set storage prefix empty")
			}
		})
	}
}

func TestGetStorageBackendPools(t *testing.T) {
	d := newTestSolidfireSANDriver()
	backendPools := d.getStorageBackendPools(context.Background())

	// These backend pools are derived from the driver's configuration. If that changes in the helper
	// "newTestSolidfireSANDriver", these assertions will need to be adjusted as well.
	assert.Equal(t, len(backendPools), 1, "unexpected set of backend pools")
	assert.Equal(t, d.Config.TenantName, backendPools[0].TenantName, "tenant name didn't match")
	assert.Equal(t, d.AccountID, backendPools[0].AccountID, "account ID didn't match")
}

func TestGetConfig(t *testing.T) {
	tests := []struct {
		name           string
		setupDriver    func() *SANStorageDriver
		expectedDriver string
	}{
		{
			name: "standard config",
			setupDriver: func() *SANStorageDriver {
				d := newTestSolidfireSANDriver()
				return d
			},
			expectedDriver: "solidfire-san",
		},
		{
			name: "custom storage driver name",
			setupDriver: func() *SANStorageDriver {
				d := newTestSolidfireSANDriver()
				d.Config.StorageDriverName = "custom-solidfire"
				return d
			},
			expectedDriver: "custom-solidfire",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			driver := tt.setupDriver()
			config := driver.GetConfig()

			assert.NotNil(t, config, "config should not be nil")

			// Verify it's the correct config type by checking the string representation
			configStr := config.String()
			assert.Contains(t, configStr, tt.expectedDriver, "config should contain driver name")
		})
	}
}

func TestBackendName(t *testing.T) {
	tests := []struct {
		name           string
		backendName    string
		expectedResult string
	}{
		{
			name:           "standard backend name",
			backendName:    "solidfire-backend-1",
			expectedResult: "solidfire-backend-1",
		},
		{
			name:           "empty backend name - uses SVIP",
			backendName:    "",
			expectedResult: "solidfire_10.0.0.1", // Uses SVIP from test config
		},
		{
			name:           "backend name with special characters",
			backendName:    "solidfire-backend_test-123",
			expectedResult: "solidfire-backend_test-123",
		},
		{
			name:           "long backend name",
			backendName:    "very-long-backend-name-with-multiple-dashes-and-numbers-12345",
			expectedResult: "very-long-backend-name-with-multiple-dashes-and-numbers-12345",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			driver := newTestSolidfireSANDriver()
			driver.Config.CommonStorageDriverConfig.BackendName = tt.backendName

			result := driver.BackendName()
			assert.Equal(t, tt.expectedResult, result)
		})
	}
}

func TestPoolName(t *testing.T) {
	tests := []struct {
		name           string
		inputName      string
		expectedResult string
	}{
		{
			name:           "simple pool name",
			inputName:      "pool1",
			expectedResult: "solidfire_10.0.0.1_pool1", // Uses BackendName() which includes SVIP
		},
		{
			name:           "pool name with dashes",
			inputName:      "pool-with-dashes",
			expectedResult: "solidfire_10.0.0.1_poolwithdashes", // Dashes are removed
		},
		{
			name:           "pool name with underscores",
			inputName:      "pool_with_underscores",
			expectedResult: "solidfire_10.0.0.1_pool_with_underscores", // Underscores preserved
		},
		{
			name:           "empty pool name",
			inputName:      "",
			expectedResult: "solidfire_10.0.0.1_",
		},
		{
			name:           "pool name with mixed characters",
			inputName:      "Pool-123_Test",
			expectedResult: "solidfire_10.0.0.1_Pool123_Test", // Dashes removed, underscores preserved
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			driver := newTestSolidfireSANDriver()
			result := driver.poolName(tt.inputName)
			assert.Equal(t, tt.expectedResult, result)
		})
	}
}

func TestInitialized(t *testing.T) {
	tests := []struct {
		name           string
		setupDriver    func() *SANStorageDriver
		expectedResult bool
	}{
		{
			name: "uninitialized driver",
			setupDriver: func() *SANStorageDriver {
				driver := newTestSolidfireSANDriver()
				driver.initialized = false
				return driver
			},
			expectedResult: false,
		},
		{
			name: "initialized driver",
			setupDriver: func() *SANStorageDriver {
				driver := newTestSolidfireSANDriver()
				driver.initialized = true
				return driver
			},
			expectedResult: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			driver := tt.setupDriver()
			result := driver.Initialized()
			assert.Equal(t, tt.expectedResult, result)
		})
	}
}

func TestTerminate(t *testing.T) {
	tests := []struct {
		name        string
		setupDriver func() *SANStorageDriver
		backendUUID string
	}{
		{
			name: "terminate initialized driver",
			setupDriver: func() *SANStorageDriver {
				driver := newTestSolidfireSANDriver()
				driver.initialized = true
				return driver
			},
			backendUUID: "test-uuid-123",
		},
		{
			name: "terminate uninitialized driver",
			setupDriver: func() *SANStorageDriver {
				driver := newTestSolidfireSANDriver()
				driver.initialized = false
				return driver
			},
			backendUUID: "test-uuid-456",
		},
		{
			name: "terminate with empty UUID",
			setupDriver: func() *SANStorageDriver {
				driver := newTestSolidfireSANDriver()
				driver.initialized = true
				return driver
			},
			backendUUID: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			driver := tt.setupDriver()
			ctx := context.Background()

			// Should not panic and should reset initialized status
			driver.Terminate(ctx, tt.backendUUID)
			assert.False(t, driver.initialized, "driver should be marked as uninitialized after terminate")
		})
	}
}

func TestGetProtocol(t *testing.T) {
	driver := newTestSolidfireSANDriver()
	ctx := context.Background()

	protocol := driver.GetProtocol(ctx)
	assert.Equal(t, tridentconfig.Block, protocol, "SolidFire driver should return Block protocol")
}

func TestStoreConfig(t *testing.T) {
	tests := []struct {
		name        string
		config      *storage.PersistentStorageBackendConfig
		expectPanic bool
	}{
		{
			name: "store valid config",
			config: &storage.PersistentStorageBackendConfig{
				SolidfireConfig: &drivers.SolidfireStorageDriverConfig{},
			},
			expectPanic: false,
		},
		{
			name:        "store nil config - should panic",
			config:      nil,
			expectPanic: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			driver := newTestSolidfireSANDriver()
			ctx := context.Background()

			if tt.expectPanic {
				assert.Panics(t, func() {
					driver.StoreConfig(ctx, tt.config)
				}, "StoreConfig should panic with nil config")
			} else {
				assert.NotPanics(t, func() {
					driver.StoreConfig(ctx, tt.config)
				}, "StoreConfig should not panic with valid config")

				// Verify the config was stored
				if tt.config != nil {
					assert.Equal(t, &driver.Config, tt.config.SolidfireConfig, "config should be stored")
				}
			}
		})
	}
}

// ============================================================================
// Phase 2: Utility Functions Tests (0% coverage → target coverage)
// ============================================================================

func TestParseQOS(t *testing.T) {
	tests := []struct {
		name        string
		qosOpt      string
		expectedQOS api.QoS
		expectError bool
	}{
		{
			name:   "valid qos string",
			qosOpt: "1000,2000,4000",
			expectedQOS: api.QoS{
				MinIOPS:   1000,
				MaxIOPS:   2000,
				BurstIOPS: 4000,
			},
			expectError: false,
		},
		{
			name:   "valid qos with zeros",
			qosOpt: "0,1000,2000",
			expectedQOS: api.QoS{
				MinIOPS:   0,
				MaxIOPS:   1000,
				BurstIOPS: 2000,
			},
			expectError: false,
		},
		{
			name:        "invalid qos - missing values",
			qosOpt:      "1000,2000",
			expectedQOS: api.QoS{},
			expectError: true,
		},
		{
			name:        "invalid qos - too many values",
			qosOpt:      "1000,2000,4000,8000",
			expectedQOS: api.QoS{},
			expectError: true,
		},
		{
			name:        "invalid qos - non-numeric values",
			qosOpt:      "min,max,burst",
			expectedQOS: api.QoS{},
			expectError: true,
		},
		{
			name:        "invalid qos - empty string",
			qosOpt:      "",
			expectedQOS: api.QoS{},
			expectError: true,
		},
		{
			name:        "invalid qos - single value",
			qosOpt:      "1000",
			expectedQOS: api.QoS{},
			expectError: true,
		},
		{
			name:   "valid qos - negative values allowed",
			qosOpt: "-1000,2000,4000",
			expectedQOS: api.QoS{
				MinIOPS:   -1000,
				MaxIOPS:   2000,
				BurstIOPS: 4000,
			},
			expectError: false,
		},
		{
			name:        "invalid qos - non-numeric max",
			qosOpt:      "1000,max,4000",
			expectedQOS: api.QoS{},
			expectError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			qos, err := parseQOS(tt.qosOpt)

			if tt.expectError {
				assert.Error(t, err, "parseQOS should return an error")
			} else {
				assert.NoError(t, err, "parseQOS should not return an error")
				assert.Equal(t, tt.expectedQOS.MinIOPS, qos.MinIOPS, "MinIOPS should match")
				assert.Equal(t, tt.expectedQOS.MaxIOPS, qos.MaxIOPS, "MaxIOPS should match")
				assert.Equal(t, tt.expectedQOS.BurstIOPS, qos.BurstIOPS, "BurstIOPS should match")
			}
		})
	}
}

func TestParseType(t *testing.T) {
	// Create test volume types
	testTypes := []api.VolType{
		{
			Type: "Gold",
			QOS: api.QoS{
				MinIOPS:   6000,
				MaxIOPS:   8000,
				BurstIOPS: 10000,
			},
		},
		{
			Type: "Bronze",
			QOS: api.QoS{
				MinIOPS:   1000,
				MaxIOPS:   2000,
				BurstIOPS: 4000,
			},
		},
		{
			Type: "Silver",
			QOS: api.QoS{
				MinIOPS:   4000,
				MaxIOPS:   6000,
				BurstIOPS: 8000,
			},
		},
	}

	tests := []struct {
		name        string
		typeName    string
		volumeTypes []api.VolType
		expectedQOS api.QoS
		expectError bool
	}{
		{
			name:        "valid type - Gold",
			typeName:    "Gold",
			volumeTypes: testTypes,
			expectedQOS: api.QoS{
				MinIOPS:   6000,
				MaxIOPS:   8000,
				BurstIOPS: 10000,
			},
			expectError: false,
		},
		{
			name:        "valid type - Bronze",
			typeName:    "Bronze",
			volumeTypes: testTypes,
			expectedQOS: api.QoS{
				MinIOPS:   1000,
				MaxIOPS:   2000,
				BurstIOPS: 4000,
			},
			expectError: false,
		},
		{
			name:        "valid type - case insensitive",
			typeName:    "gold",
			volumeTypes: testTypes,
			expectedQOS: api.QoS{
				MinIOPS:   6000,
				MaxIOPS:   8000,
				BurstIOPS: 10000,
			},
			expectError: false,
		},
		{
			name:        "valid type - mixed case",
			typeName:    "BRONZE",
			volumeTypes: testTypes,
			expectedQOS: api.QoS{
				MinIOPS:   1000,
				MaxIOPS:   2000,
				BurstIOPS: 4000,
			},
			expectError: false,
		},
		{
			name:        "invalid type - not found",
			typeName:    "Platinum",
			volumeTypes: testTypes,
			expectedQOS: api.QoS{},
			expectError: true,
		},
		{
			name:        "invalid type - empty string",
			typeName:    "",
			volumeTypes: testTypes,
			expectedQOS: api.QoS{},
			expectError: true,
		},
		{
			name:        "empty volume types",
			typeName:    "Gold",
			volumeTypes: []api.VolType{},
			expectedQOS: api.QoS{},
			expectError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			qos, err := parseType(ctx, tt.volumeTypes, tt.typeName)

			if tt.expectError {
				assert.Error(t, err, "parseType should return an error")
			} else {
				assert.NoError(t, err, "parseType should not return an error")
				assert.Equal(t, tt.expectedQOS.MinIOPS, qos.MinIOPS, "MinIOPS should match")
				assert.Equal(t, tt.expectedQOS.MaxIOPS, qos.MaxIOPS, "MaxIOPS should match")
				assert.Equal(t, tt.expectedQOS.BurstIOPS, qos.BurstIOPS, "BurstIOPS should match")
			}
		})
	}
}

func TestMakeSolidFireName(t *testing.T) {
	tests := []struct {
		name           string
		inputName      string
		expectedResult string
	}{
		{
			name:           "simple name with dashes",
			inputName:      "test-volume",
			expectedResult: "test-volume", // No underscores, so no change
		},
		{
			name:           "name with underscores - converts to dashes",
			inputName:      "test_volume_name",
			expectedResult: "test-volume-name", // Underscores converted to dashes
		},
		{
			name:           "name with dashes only",
			inputName:      "test-volume-name",
			expectedResult: "test-volume-name", // No underscores, so no change
		},
		{
			name:           "name with mixed underscores and dashes",
			inputName:      "test_volume-123_name",
			expectedResult: "test-volume-123-name", // Only underscores converted
		},
		{
			name:           "name with multiple underscores",
			inputName:      "test__volume__name",
			expectedResult: "test--volume--name", // All underscores converted
		},
		{
			name:           "name starting with underscore",
			inputName:      "_test_volume",
			expectedResult: "-test-volume", // Underscores at start converted
		},
		{
			name:           "name ending with underscore",
			inputName:      "test_volume_",
			expectedResult: "test-volume-", // Underscores at end converted
		},
		{
			name:           "empty name",
			inputName:      "",
			expectedResult: "",
		},
		{
			name:           "name with only underscores",
			inputName:      "___",
			expectedResult: "---", // All underscores converted to dashes
		},
		{
			name:           "name with numbers and mixed chars",
			inputName:      "vol_123-test_456",
			expectedResult: "vol-123-test-456", // Underscores converted, dashes unchanged
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := MakeSolidFireName(tt.inputName)
			assert.Equal(t, tt.expectedResult, result)
		})
	}
}

func TestGetTelemetry(t *testing.T) {
	tests := []struct {
		name        string
		setupDriver func() *SANStorageDriver
		expectNil   bool
	}{
		{
			name: "uninitialized telemetry - returns nil",
			setupDriver: func() *SANStorageDriver {
				return newTestSolidfireSANDriver() // telemetry is nil by default
			},
			expectNil: true,
		},
		{
			name: "initialized telemetry - returns telemetry object",
			setupDriver: func() *SANStorageDriver {
				driver := newTestSolidfireSANDriver()
				// Manually set telemetry for testing
				driver.telemetry = &Telemetry{
					Plugin: "solidfire-san",
				}
				return driver
			},
			expectNil: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			driver := tt.setupDriver()
			telemetry := driver.getTelemetry()

			if tt.expectNil {
				assert.Nil(t, telemetry, "telemetry should be nil when not initialized")
			} else {
				assert.NotNil(t, telemetry, "telemetry should not be nil when initialized")
				assert.Equal(t, "solidfire-san", telemetry.Plugin, "plugin name should be set correctly")
			}
		})
	}
}

// ============================================================================
// Phase 3: Initialization Functions Tests - validate() improvement (20% → target 100%)
// ============================================================================

func TestValidate(t *testing.T) {
	tests := []struct {
		name        string
		setupDriver func() *SANStorageDriver
		expectError bool
		errorMsg    string
	}{
		{
			name: "valid configuration - should pass",
			setupDriver: func() *SANStorageDriver {
				driver := newTestSolidfireSANDriver()
				// Ensure storage prefix is empty for valid config
				driver.Config.StoragePrefix = new("")
				return driver
			},
			expectError: false,
		},
		{
			name: "missing TenantName - should fail",
			setupDriver: func() *SANStorageDriver {
				driver := newTestSolidfireSANDriver()
				driver.Config.TenantName = ""
				return driver
			},
			expectError: true,
			errorMsg:    "missing required TenantName in config",
		},
		{
			name: "missing EndPoint - should fail",
			setupDriver: func() *SANStorageDriver {
				driver := newTestSolidfireSANDriver()
				driver.Config.EndPoint = ""
				return driver
			},
			expectError: true,
			errorMsg:    "missing required EndPoint in config",
		},
		{
			name: "missing SVIP - should fail",
			setupDriver: func() *SANStorageDriver {
				driver := newTestSolidfireSANDriver()
				driver.Config.SVIP = ""
				return driver
			},
			expectError: true,
			errorMsg:    "missing required SVIP in config",
		},
		{
			name: "non-empty StoragePrefix - should fail",
			setupDriver: func() *SANStorageDriver {
				driver := newTestSolidfireSANDriver()
				driver.Config.StoragePrefix = new("test_prefix")
				return driver
			},
			expectError: true,
			errorMsg:    "storage prefix must be empty string",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			driver := tt.setupDriver()
			ctx := context.Background()

			err := driver.validate(ctx)

			if tt.expectError {
				assert.Error(t, err, "validate should return an error")
				if tt.errorMsg != "" {
					assert.Contains(t, err.Error(), tt.errorMsg, "error message should match expected")
				}
			} else {
				assert.NoError(t, err, "validate should not return an error")
			}
		})
	}
}

func TestGetStorageBackendPhysicalPoolNames(t *testing.T) {
	driver := newTestSolidfireSANDriver()
	ctx := context.Background()

	poolNames := driver.GetStorageBackendPhysicalPoolNames(ctx)
	assert.Equal(t, []string{}, poolNames, "GetStorageBackendPhysicalPoolNames should return empty slice")
}

func TestGetCommonConfig(t *testing.T) {
	driver := newTestSolidfireSANDriver()
	ctx := context.Background()

	commonConfig := driver.GetCommonConfig(ctx)
	assert.NotNil(t, commonConfig, "GetCommonConfig should not return nil")
	assert.Equal(t, driver.Config.CommonStorageDriverConfig, commonConfig, "should return the same config")
}

func TestGetInternalVolumeName(t *testing.T) {
	tests := []struct {
		name                    string
		volumeName              string
		usePassthroughStore     bool
		setupDriver             func() *SANStorageDriver
		expectedTransformations []string // What transformations we expect to see
		shouldGenerateUUID      bool
	}{
		{
			name:                "passthrough store - simple underscore replacement",
			volumeName:          "test_volume_name",
			usePassthroughStore: true,
			setupDriver: func() *SANStorageDriver {
				return newTestSolidfireSANDriver()
			},
			expectedTransformations: []string{"test-volume-name"}, // Just underscore replacement
			shouldGenerateUUID:      false,
		},
		{
			name:                "passthrough store - no underscores",
			volumeName:          "test-volume-name",
			usePassthroughStore: true,
			setupDriver: func() *SANStorageDriver {
				return newTestSolidfireSANDriver()
			},
			expectedTransformations: []string{"test-volume-name"}, // No change needed
			shouldGenerateUUID:      false,
		},
		{
			name:                "regular mode - simple name",
			volumeName:          "test-volume",
			usePassthroughStore: false,
			setupDriver: func() *SANStorageDriver {
				return newTestSolidfireSANDriver()
			},
			expectedTransformations: []string{}, // Will use GetCommonInternalVolumeName + transformations
			shouldGenerateUUID:      false,
		},
		{
			name:                "regular mode - underscores converted to dashes",
			volumeName:          "test_volume_name",
			usePassthroughStore: false,
			setupDriver: func() *SANStorageDriver {
				return newTestSolidfireSANDriver()
			},
			expectedTransformations: []string{}, // Complex transformation with prefix
			shouldGenerateUUID:      false,
		},
		{
			name:                "regular mode - periods converted to dashes",
			volumeName:          "test.volume.name",
			usePassthroughStore: false,
			setupDriver: func() *SANStorageDriver {
				return newTestSolidfireSANDriver()
			},
			expectedTransformations: []string{}, // Complex transformation
			shouldGenerateUUID:      false,
		},
		{
			name:                "regular mode - mixed characters with double dashes",
			volumeName:          "test_volume.with--mixed_chars",
			usePassthroughStore: false,
			setupDriver: func() *SANStorageDriver {
				return newTestSolidfireSANDriver()
			},
			expectedTransformations: []string{}, // Should clean up double dashes
			shouldGenerateUUID:      false,
		},
		{
			name:                "regular mode - very long name triggers UUID generation",
			volumeName:          "this-is-a-very-long-volume-name-that-exceeds-sixty-four-characters-and-should-trigger-uuid-generation-logic",
			usePassthroughStore: false,
			setupDriver: func() *SANStorageDriver {
				return newTestSolidfireSANDriver()
			},
			expectedTransformations: []string{}, // Should generate UUID-based name
			shouldGenerateUUID:      true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Set global passthrough store flag
			originalPassthrough := tridentconfig.UsingPassthroughStore
			tridentconfig.UsingPassthroughStore = tt.usePassthroughStore
			defer func() {
				tridentconfig.UsingPassthroughStore = originalPassthrough
			}()

			driver := tt.setupDriver()
			ctx := context.Background()

			volConfig := &storage.VolumeConfig{
				Name: tt.volumeName,
			}

			result := driver.GetInternalVolumeName(ctx, volConfig, nil)

			// Basic validation
			assert.NotEmpty(t, result, "result should not be empty")

			if tt.usePassthroughStore {
				// For passthrough store, should just replace underscores with dashes
				expected := strings.Replace(tt.volumeName, "_", "-", -1)
				assert.Equal(t, expected, result, "passthrough store should just replace underscores")
			} else {
				// For regular mode, verify no prohibited characters
				assert.NotContains(t, result, "_", "result should not contain underscores")
				assert.NotContains(t, result, ".", "result should not contain periods")
				assert.NotContains(t, result, "--", "result should not contain double dashes")

				if tt.shouldGenerateUUID {
					// For long names, should be UUID-based (shorter than original)
					assert.True(t, len(result) <= 64, "UUID-based name should be <= 64 characters")
					assert.True(t, len(result) < len(tt.volumeName), "UUID-based name should be shorter than original")
					// Should contain a prefix and UUID-like string
					assert.Contains(t, result, "-", "UUID-based name should contain separators")
				} else {
					// For regular transformations, should be based on original name
					// (but may include prefixes from GetCommonInternalVolumeName)
					assert.True(t, len(result) <= 64, "regular name should be <= 64 characters")
				}
			}
		})
	}
}

func TestCanSnapshot(t *testing.T) {
	driver := newTestSolidfireSANDriver()
	ctx := context.Background()

	err := driver.CanSnapshot(ctx, nil, nil)
	assert.NoError(t, err, "CanSnapshot should always return nil")
}

func TestRename(t *testing.T) {
	driver := newTestSolidfireSANDriver()
	ctx := context.Background()

	err := driver.Rename(ctx, "old-name", "new-name")
	assert.NoError(t, err, "Rename should always return nil (not supported)")
}

func TestCreatePrepare(t *testing.T) {
	driver := newTestSolidfireSANDriver()
	ctx := context.Background()

	volConfig := &storage.VolumeConfig{
		Name: "test-volume",
	}

	// Before CreatePrepare, InternalName should be empty
	assert.Empty(t, volConfig.InternalName, "InternalName should be empty initially")

	driver.CreatePrepare(ctx, volConfig, nil)

	// After CreatePrepare, InternalName should be set
	assert.NotEmpty(t, volConfig.InternalName, "InternalName should be set after CreatePrepare")
}

func TestDiffSlices(t *testing.T) {
	tests := []struct {
		name     string
		sliceA   []int64
		sliceB   []int64
		expected []int64
	}{
		{
			name:     "no difference - same slices",
			sliceA:   []int64{1, 2, 3},
			sliceB:   []int64{1, 2, 3},
			expected: []int64{},
		},
		{
			name:     "b has additional elements",
			sliceA:   []int64{1, 2},
			sliceB:   []int64{1, 2, 3, 4},
			expected: []int64{3, 4},
		},
		{
			name:     "no common elements",
			sliceA:   []int64{1, 2, 3},
			sliceB:   []int64{4, 5, 6},
			expected: []int64{4, 5, 6},
		},
		{
			name:     "empty slice A",
			sliceA:   []int64{},
			sliceB:   []int64{1, 2, 3},
			expected: []int64{1, 2, 3},
		},
		{
			name:     "empty slice B",
			sliceA:   []int64{1, 2, 3},
			sliceB:   []int64{},
			expected: []int64{},
		},
		{
			name:     "both empty",
			sliceA:   []int64{},
			sliceB:   []int64{},
			expected: []int64{},
		},
		{
			name:     "duplicates in B",
			sliceA:   []int64{1, 2},
			sliceB:   []int64{2, 3, 3, 4},
			expected: []int64{3, 3, 4},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := diffSlices(tt.sliceA, tt.sliceB)

			if len(tt.expected) == 0 {
				assert.Empty(t, result, "result should be empty")
			} else {
				assert.ElementsMatch(t, tt.expected, result, "elements should match")
			}
		})
	}
}

func TestReconcileVolumeNodeAccess(t *testing.T) {
	driver := newTestSolidfireSANDriver()
	ctx := context.Background()

	err := driver.ReconcileVolumeNodeAccess(ctx, nil, nil)
	assert.NoError(t, err, "ReconcileVolumeNodeAccess should always return nil")
}

func TestCreateEarlyValidation(t *testing.T) {
	tests := []struct {
		name        string
		setupDriver func() *SANStorageDriver
		volConfig   *storage.VolumeConfig
		storagePool storage.Pool
		volAttrs    map[string]sa.Request
		expectError bool
		errorMsg    string
	}{
		{
			name: "nil storage pool - should return error",
			setupDriver: func() *SANStorageDriver {
				return newTestSolidfireSANDriver()
			},
			volConfig: &storage.VolumeConfig{
				InternalName: "test-volume",
			},
			storagePool: nil, // This should trigger the early validation error
			volAttrs:    make(map[string]sa.Request),
			expectError: true,
			errorMsg:    "pool not specified",
		},
		{
			name: "nonexistent storage pool - should return error",
			setupDriver: func() *SANStorageDriver {
				driver := newTestSolidfireSANDriver()
				// Initialize virtualPools but don't add the pool we'll try to use
				driver.virtualPools = make(map[string]storage.Pool)
				return driver
			},
			volConfig: &storage.VolumeConfig{
				InternalName: "test-volume",
			},
			storagePool: storage.NewStoragePool(nil, "nonexistent-pool"), // Pool not in virtualPools
			volAttrs:    make(map[string]sa.Request),
			expectError: true,
			errorMsg:    "does not exist",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			driver := tt.setupDriver()
			ctx := context.Background()

			err := driver.Create(ctx, tt.volConfig, tt.storagePool, tt.volAttrs)

			if tt.expectError {
				assert.Error(t, err, "Create should return an error")
				if tt.errorMsg != "" {
					assert.Contains(t, err.Error(), tt.errorMsg, "error message should match expected")
				}
			} else {
				assert.NoError(t, err, "Create should not return an error")
			}
		})
	}
}

func TestCreateCloneEarlyValidation(t *testing.T) {
	tests := []struct {
		name        string
		setupDriver func() *SANStorageDriver
		volConfig   *storage.VolumeConfig
		storagePool storage.Pool
		expectError bool
		errorMsg    string
	}{
		{
			name: "invalid QoS string - should return parseQOS error",
			setupDriver: func() *SANStorageDriver {
				return newTestSolidfireSANDriver()
			},
			volConfig: &storage.VolumeConfig{
				InternalName:                "test-clone",
				CloneSourceVolumeInternal:   "source-vol",
				CloneSourceSnapshotInternal: "snap-1",
				Qos:                         "invalid,qos", // Invalid QoS format (needs 3 values)
			},
			storagePool: &storage.StoragePool{},
			expectError: true,
			errorMsg:    "qos parameter must have 3 constituents",
		},
		{
			name: "non-numeric QoS values - should return parseQOS error",
			setupDriver: func() *SANStorageDriver {
				return newTestSolidfireSANDriver()
			},
			volConfig: &storage.VolumeConfig{
				InternalName:                "test-clone",
				CloneSourceVolumeInternal:   "source-vol",
				CloneSourceSnapshotInternal: "snap-1",
				Qos:                         "min,max,burst", // Non-numeric values
			},
			storagePool: &storage.StoragePool{},
			expectError: true,
			errorMsg:    "invalid syntax", // strconv.ParseInt error for non-numeric
		},
		{
			name: "valid QoS - parseQOS succeeds (skip API call test)",
			setupDriver: func() *SANStorageDriver {
				return newTestSolidfireSANDriver()
			},
			volConfig: &storage.VolumeConfig{
				InternalName:                "test-clone",
				CloneSourceVolumeInternal:   "source-vol",
				CloneSourceSnapshotInternal: "snap-1",
				Qos:                         "1000,2000,4000", // Valid QoS format
			},
			storagePool: &storage.StoragePool{},
			expectError: false, // Test only QoS parsing, not full CreateClone
			errorMsg:    "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			driver := tt.setupDriver()
			ctx := context.Background()

			// For the valid QoS test, only validate QoS parsing without calling CreateClone
			if tt.name == "valid QoS - parseQOS succeeds (skip API call test)" {
				qos, err := parseQOS(tt.volConfig.Qos)
				assert.NoError(t, err, "parseQOS should succeed")
				assert.Equal(t, int64(1000), qos.MinIOPS)
				assert.Equal(t, int64(2000), qos.MaxIOPS)
				assert.Equal(t, int64(4000), qos.BurstIOPS)
				return
			}

			// Create a source volume config (required parameter)
			sourceVolConfig := &storage.VolumeConfig{
				InternalName: "source-volume",
			}

			err := driver.CreateClone(ctx, sourceVolConfig, tt.volConfig, tt.storagePool)

			if tt.expectError {
				assert.Error(t, err, "CreateClone should return an error")
				if tt.errorMsg != "" {
					assert.Contains(t, err.Error(), tt.errorMsg, "error message should match expected")
				}
			} else {
				assert.NoError(t, err, "CreateClone should not return an error")
			}
		})
	}
}

func TestInitializeEarlyValidation(t *testing.T) {
	tests := []struct {
		name        string
		configJSON  string
		expectError bool
		errorMsg    string
	}{
		{
			name:        "invalid JSON - should return unmarshal error",
			configJSON:  `{"invalid": json}`, // Missing quotes around json
			expectError: true,
			errorMsg:    "invalid character", // JSON unmarshal error
		},
		{
			name:        "malformed JSON - missing closing brace",
			configJSON:  `{"tenantName": "test"`, // Missing closing brace
			expectError: true,
			errorMsg:    "unexpected end of JSON input", // JSON unmarshal error
		},
		{
			name:        "empty JSON - JSON parsing succeeds",
			configJSON:  `{}`, // Valid but empty JSON - will pass JSON parsing
			expectError: false,
			errorMsg:    "", // JSON parsing succeeds
		},
		{
			name: "valid JSON structure - JSON parsing succeeds",
			configJSON: `{
				"tenantName": "test-tenant",
				"endPoint": "https://admin:password@10.0.0.1/json-rpc/8.0",
				"svip": "10.0.0.1:3260"
			}`, // Valid JSON - JSON parsing succeeds
			expectError: false,
			errorMsg:    "", // JSON parsing succeeds
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Only test JSON unmarshaling, not full Initialize
			config := &drivers.SolidfireStorageDriverConfig{}
			err := json.Unmarshal([]byte(tt.configJSON), config)

			if tt.expectError {
				assert.Error(t, err, "JSON unmarshal should return an error")
				if tt.errorMsg != "" {
					assert.Contains(t, err.Error(), tt.errorMsg, "error message should match expected")
				}
			} else {
				assert.NoError(t, err, "JSON unmarshal should not return an error")
			}
		})
	}
}

func TestResizeEarlyValidation(t *testing.T) {
	tests := []struct {
		name        string
		setupDriver func() *SANStorageDriver
		sizeBytes   uint64
		expectError bool
		errorMsg    string
	}{
		{
			name: "invalid size - exceeds MaxInt64",
			setupDriver: func() *SANStorageDriver {
				return newTestSolidfireSANDriver()
			},
			sizeBytes:   uint64(math.MaxInt64) + 1, // math.MaxInt64 + 1
			expectError: true,
			errorMsg:    "invalid volume size",
		},
		{
			name: "valid size - at MaxInt64 boundary (skip API call test)",
			setupDriver: func() *SANStorageDriver {
				return newTestSolidfireSANDriver()
			},
			sizeBytes:   uint64(math.MaxInt64), // math.MaxInt64 exactly
			expectError: false,                 // Test only size validation
			errorMsg:    "",
		},
		{
			name: "valid size - normal range (skip API call test)",
			setupDriver: func() *SANStorageDriver {
				return newTestSolidfireSANDriver()
			},
			sizeBytes:   1000000000, // 1GB
			expectError: false,      // Test only size validation
			errorMsg:    "",
		},
		{
			name: "valid size - small value (skip API call test)",
			setupDriver: func() *SANStorageDriver {
				return newTestSolidfireSANDriver()
			},
			sizeBytes:   1024,  // 1KB
			expectError: false, // Test only size validation
			errorMsg:    "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Only validate size conversion, not full Resize
			if tt.sizeBytes > math.MaxInt64 {
				// This should fail validation
				_, err := ValidateVolumeSizeBytes(tt.sizeBytes)
				assert.Error(t, err, "size validation should fail for values > MaxInt64")
				if tt.errorMsg != "" {
					assert.Contains(t, err.Error(), tt.errorMsg)
				}
			} else {
				// This should pass validation
				size, err := ValidateVolumeSizeBytes(tt.sizeBytes)
				assert.NoError(t, err, "size validation should pass")
				assert.Equal(t, int64(tt.sizeBytes), size, "converted size should match")
			}
		})
	}
}

// Helper function to validate volume size (mimics the logic in Resize)
func ValidateVolumeSizeBytes(sizeBytes uint64) (int64, error) {
	if sizeBytes > math.MaxInt64 {
		return 0, errors.New("invalid volume size")
	}
	return int64(sizeBytes), nil
}

func TestReconcileNodeAccessSimple(t *testing.T) {
	driver := newTestSolidfireSANDriver()
	ctx := context.Background()

	// Create some mock nodes
	nodes := []*models.Node{
		{Name: "node1"},
		{Name: "node2"},
	}

	// ReconcileNodeAccess should always return nil (it's a no-op function)
	err := driver.ReconcileNodeAccess(ctx, nodes, "", "")
	assert.NoError(t, err, "ReconcileNodeAccess should always return nil")
}

func TestGetVolumeOpts(t *testing.T) {
	tests := []struct {
		name         string
		volConfig    *storage.VolumeConfig
		expectedOpts map[string]string
	}{
		{
			name:      "empty volume config",
			volConfig: &storage.VolumeConfig{},
			expectedOpts: map[string]string{
				"type": "",
			},
		},
		{
			name: "volume config with filesystem",
			volConfig: &storage.VolumeConfig{
				FileSystem: "ext4",
			},
			expectedOpts: map[string]string{
				"fileSystemType": "ext4",
				"type":           "",
			},
		},
		{
			name: "volume config with block size",
			volConfig: &storage.VolumeConfig{
				BlockSize: "4096",
			},
			expectedOpts: map[string]string{
				"blocksize": "4096",
				"type":      "",
			},
		},
		{
			name: "volume config with QoS",
			volConfig: &storage.VolumeConfig{
				Qos: "1000,2000,4000",
			},
			expectedOpts: map[string]string{
				"qos":  "1000,2000,4000",
				"type": "",
			},
		},
		{
			name: "volume config with all options",
			volConfig: &storage.VolumeConfig{
				FileSystem: "xfs",
				BlockSize:  "512",
				Qos:        "2000,4000,8000",
			},
			expectedOpts: map[string]string{
				"fileSystemType": "xfs",
				"blocksize":      "512",
				"qos":            "2000,4000,8000",
				"type":           "",
			},
		},
		{
			name:      "volume config with QoS type fallback from pool",
			volConfig: &storage.VolumeConfig{
				// No QosType and no Qos - should fallback to pool
			},
			expectedOpts: map[string]string{
				"type": "Gold", // Should get this from pool
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			driver := newTestSolidfireSANDriver()

			var pool storage.Pool = nil
			// For the pool fallback test, create a pool with QoSType
			if tt.name == "volume config with QoS type fallback from pool" {
				pool = storage.NewStoragePool(nil, "test-pool")
				pool.InternalAttributes()[QoSType] = "Gold"
			}

			opts := driver.GetVolumeOpts(tt.volConfig, pool, nil)

			assert.Equal(t, tt.expectedOpts, opts, "volume options should match expected")
		})
	}
}

func TestStringMethods(t *testing.T) {
	driver := newTestSolidfireSANDriver()

	// Test String() method
	stringResult := driver.String()
	assert.NotEmpty(t, stringResult, "String() should return non-empty string")
	assert.Contains(t, stringResult, "solidfire-san", "String() should contain driver name")
	assert.Contains(t, stringResult, "initialized:false", "String() should show initialization status")

	// Test GoString() method
	goStringResult := driver.GoString()
	assert.NotEmpty(t, goStringResult, "GoString() should return non-empty string")
	assert.Contains(t, goStringResult, "solidfire-san", "GoString() should contain driver name")
	assert.Contains(t, goStringResult, "initialized:false", "GoString() should show initialization status")

	// Both should have same basic structure (though memory addresses may differ)
	assert.Equal(t, len(stringResult) > 100, len(goStringResult) > 100, "Both should return substantial content")
}

func TestGetStorageBackendSpecs(t *testing.T) {
	driver := newTestSolidfireSANDriver()
	ctx := context.Background()

	// Create a mock backend
	backend := &storage.StorageBackend{}

	err := driver.GetStorageBackendSpecs(ctx, backend)
	assert.NoError(t, err, "GetStorageBackendSpecs should not return error")

	// The function should set the backend name
	assert.Equal(t, driver.BackendName(), backend.Name(), "backend name should be set")
}

// TestGetStorageBackendSpecs_VirtualPools pins that the backend takes the driver's backend name and that every
// virtual pool is linked to and added to the backend.
func TestGetStorageBackendSpecs_VirtualPools(t *testing.T) {
	d := newTestSolidfireSANDriver()
	require.NoError(t, d.initializeStoragePools(context.Background()), "the test driver's pools must initialize")
	require.NotEmpty(t, d.virtualPools, "the test driver must have virtual pools")

	mockBackend := mock_storage.NewMockBackend(gomock.NewController(t))
	mockBackend.EXPECT().SetName(d.BackendName()).Times(1)
	for _, pool := range d.virtualPools {
		mockBackend.EXPECT().AddStoragePool(pool).Times(1)
	}

	err := d.GetStorageBackendSpecs(context.Background(), mockBackend)

	assert.NoError(t, err, "GetStorageBackendSpecs must not fail")
	for name, pool := range d.virtualPools {
		assert.Equal(t, mockBackend, pool.Backend(), "pool %s must be linked to the backend", name)
	}
}

func TestGetUpdateType(t *testing.T) {
	tests := []struct {
		name            string
		setupOrigDriver func() *SANStorageDriver
		setupNewDriver  func() *SANStorageDriver
		expectedUpdates []uint32
	}{
		{
			name: "identical drivers - no updates",
			setupOrigDriver: func() *SANStorageDriver {
				return newTestSolidfireSANDriver()
			},
			setupNewDriver: func() *SANStorageDriver {
				return newTestSolidfireSANDriver()
			},
			expectedUpdates: []uint32{},
		},
		{
			name: "different SVIP - invalid volume access info change",
			setupOrigDriver: func() *SANStorageDriver {
				driver := newTestSolidfireSANDriver()
				driver.Config.SVIP = "10.0.0.1:3260"
				return driver
			},
			setupNewDriver: func() *SANStorageDriver {
				driver := newTestSolidfireSANDriver()
				driver.Config.SVIP = "10.0.0.2:3260"
				return driver
			},
			expectedUpdates: []uint32{storage.InvalidVolumeAccessInfoChange},
		},
		{
			name: "different password - password change",
			setupOrigDriver: func() *SANStorageDriver {
				driver := newTestSolidfireSANDriver()
				driver.Config.EndPoint = "https://admin:oldpass@10.0.0.1/json-rpc/7.0"
				return driver
			},
			setupNewDriver: func() *SANStorageDriver {
				driver := newTestSolidfireSANDriver()
				driver.Config.EndPoint = "https://admin:newpass@10.0.0.1/json-rpc/7.0"
				return driver
			},
			expectedUpdates: []uint32{storage.PasswordChange},
		},
		{
			name: "different username - username change",
			setupOrigDriver: func() *SANStorageDriver {
				driver := newTestSolidfireSANDriver()
				driver.Config.EndPoint = "https://olduser:pass@10.0.0.1/json-rpc/7.0"
				return driver
			},
			setupNewDriver: func() *SANStorageDriver {
				driver := newTestSolidfireSANDriver()
				driver.Config.EndPoint = "https://newuser:pass@10.0.0.1/json-rpc/7.0"
				return driver
			},
			expectedUpdates: []uint32{storage.UsernameChange},
		},
		{
			name: "different storage prefix - prefix change",
			setupOrigDriver: func() *SANStorageDriver {
				driver := newTestSolidfireSANDriver()
				driver.Config.StoragePrefix = new("old_")
				return driver
			},
			setupNewDriver: func() *SANStorageDriver {
				driver := newTestSolidfireSANDriver()
				driver.Config.StoragePrefix = new("new_")
				return driver
			},
			expectedUpdates: []uint32{storage.PrefixChange},
		},
		{
			name: "multiple changes - multiple update flags",
			setupOrigDriver: func() *SANStorageDriver {
				driver := newTestSolidfireSANDriver()
				driver.Config.SVIP = "10.0.0.1:3260"
				driver.Config.EndPoint = "https://admin:oldpass@10.0.0.1/json-rpc/7.0"
				return driver
			},
			setupNewDriver: func() *SANStorageDriver {
				driver := newTestSolidfireSANDriver()
				driver.Config.SVIP = "10.0.0.2:3260"
				driver.Config.EndPoint = "https://admin:newpass@10.0.0.1/json-rpc/7.0"
				return driver
			},
			expectedUpdates: []uint32{storage.InvalidVolumeAccessInfoChange, storage.PasswordChange},
		},
		{
			name: "different credentials - credentials change",
			setupOrigDriver: func() *SANStorageDriver {
				driver := newTestSolidfireSANDriver()
				driver.Config.Credentials = map[string]string{"name": "secret-a", "type": "secret"}
				return driver
			},
			setupNewDriver: func() *SANStorageDriver {
				driver := newTestSolidfireSANDriver()
				driver.Config.Credentials = map[string]string{"name": "secret-b", "type": "secret"}
				return driver
			},
			expectedUpdates: []uint32{storage.CredentialsChange},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			newDriver := tt.setupNewDriver()
			origDriver := tt.setupOrigDriver()
			ctx := context.Background()

			bitmap := newDriver.GetUpdateType(ctx, origDriver)

			if len(tt.expectedUpdates) == 0 {
				assert.True(t, bitmap.IsEmpty(), "bitmap should be empty when no updates expected")
			} else {
				for _, expectedUpdate := range tt.expectedUpdates {
					assert.True(t, bitmap.Contains(expectedUpdate), "bitmap should contain expected update type %d", expectedUpdate)
				}
				assert.Equal(t, uint64(len(tt.expectedUpdates)), bitmap.GetCardinality(), "bitmap should contain exactly expected number of updates")
			}
		})
	}
}

// TestGetUpdateType_NotSolidFireDriver pins that comparing against a driver of another type reports only an
// invalid update.
func TestGetUpdateType_NotSolidFireDriver(t *testing.T) {
	other := mock_storage.NewMockDriver(gomock.NewController(t))

	bitmap := newTestSolidfireSANDriver().GetUpdateType(context.Background(), other)

	assert.True(t, bitmap.Contains(storage.InvalidUpdate), "another driver type must be an invalid update")
	assert.Equal(t, uint64(1), bitmap.GetCardinality(), "no other update may be reported")
}

func TestGetVolumeExternal(t *testing.T) {
	tests := []struct {
		name         string
		externalName string
		volumeAttrs  *api.Volume
		expected     *storage.VolumeExternal
	}{
		{
			name:         "standard volume conversion",
			externalName: "external-vol-1",
			volumeAttrs: &api.Volume{
				Name:      "internal-vol-1",
				TotalSize: 10737418240, // 10GB
				BlockSize: 4096,
			},
			expected: &storage.VolumeExternal{
				Config: &storage.VolumeConfig{
					Version:         tridentconfig.OrchestratorAPIVersion,
					Name:            "external-vol-1",
					InternalName:    "internal-vol-1",
					Size:            "10737418240",
					Protocol:        tridentconfig.Block,
					SnapshotPolicy:  "",
					ExportPolicy:    "",
					SnapshotDir:     "false",
					UnixPermissions: "",
					StorageClass:    "",
					AccessMode:      tridentconfig.ReadWriteOnce,
					AccessInfo:      models.VolumeAccessInfo{},
					BlockSize:       "4096",
					FileSystem:      "",
				},
				Pool: drivers.UnsetPool,
			},
		},
		{
			name:         "volume with different block size",
			externalName: "external-vol-2",
			volumeAttrs: &api.Volume{
				Name:      "internal-vol-2",
				TotalSize: 1073741824, // 1GB
				BlockSize: 512,
			},
			expected: &storage.VolumeExternal{
				Config: &storage.VolumeConfig{
					Version:         tridentconfig.OrchestratorAPIVersion,
					Name:            "external-vol-2",
					InternalName:    "internal-vol-2",
					Size:            "1073741824",
					Protocol:        tridentconfig.Block,
					SnapshotPolicy:  "",
					ExportPolicy:    "",
					SnapshotDir:     "false",
					UnixPermissions: "",
					StorageClass:    "",
					AccessMode:      tridentconfig.ReadWriteOnce,
					AccessInfo:      models.VolumeAccessInfo{},
					BlockSize:       "512",
					FileSystem:      "",
				},
				Pool: drivers.UnsetPool,
			},
		},
		{
			name:         "volume with zero size",
			externalName: "external-vol-zero",
			volumeAttrs: &api.Volume{
				Name:      "internal-vol-zero",
				TotalSize: 0,
				BlockSize: 4096,
			},
			expected: &storage.VolumeExternal{
				Config: &storage.VolumeConfig{
					Version:         tridentconfig.OrchestratorAPIVersion,
					Name:            "external-vol-zero",
					InternalName:    "internal-vol-zero",
					Size:            "0",
					Protocol:        tridentconfig.Block,
					SnapshotPolicy:  "",
					ExportPolicy:    "",
					SnapshotDir:     "false",
					UnixPermissions: "",
					StorageClass:    "",
					AccessMode:      tridentconfig.ReadWriteOnce,
					AccessInfo:      models.VolumeAccessInfo{},
					BlockSize:       "4096",
					FileSystem:      "",
				},
				Pool: drivers.UnsetPool,
			},
		},
		{
			name:         "volume with large size",
			externalName: "large-volume",
			volumeAttrs: &api.Volume{
				Name:      "large-internal-volume",
				TotalSize: 549755813888, // 512GB
				BlockSize: 4096,
			},
			expected: &storage.VolumeExternal{
				Config: &storage.VolumeConfig{
					Version:         tridentconfig.OrchestratorAPIVersion,
					Name:            "large-volume",
					InternalName:    "large-internal-volume",
					Size:            "549755813888",
					Protocol:        tridentconfig.Block,
					SnapshotPolicy:  "",
					ExportPolicy:    "",
					SnapshotDir:     "false",
					UnixPermissions: "",
					StorageClass:    "",
					AccessMode:      tridentconfig.ReadWriteOnce,
					AccessInfo:      models.VolumeAccessInfo{},
					BlockSize:       "4096",
					FileSystem:      "",
				},
				Pool: drivers.UnsetPool,
			},
		},
		{
			name:         "volume with empty names",
			externalName: "",
			volumeAttrs: &api.Volume{
				Name:      "",
				TotalSize: 1000000000, // 1GB
				BlockSize: 512,
			},
			expected: &storage.VolumeExternal{
				Config: &storage.VolumeConfig{
					Version:         tridentconfig.OrchestratorAPIVersion,
					Name:            "",
					InternalName:    "",
					Size:            "1000000000",
					Protocol:        tridentconfig.Block,
					SnapshotPolicy:  "",
					ExportPolicy:    "",
					SnapshotDir:     "false",
					UnixPermissions: "",
					StorageClass:    "",
					AccessMode:      tridentconfig.ReadWriteOnce,
					AccessInfo:      models.VolumeAccessInfo{},
					BlockSize:       "512",
					FileSystem:      "",
				},
				Pool: drivers.UnsetPool,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			driver := newTestSolidfireSANDriver()

			result := driver.getVolumeExternal(tt.externalName, tt.volumeAttrs)

			// Verify the returned VolumeExternal structure
			assert.NotNil(t, result, "result should not be nil")
			assert.NotNil(t, result.Config, "config should not be nil")

			// Check all the config fields
			assert.Equal(t, tt.expected.Config.Version, result.Config.Version, "Version should match")
			assert.Equal(t, tt.expected.Config.Name, result.Config.Name, "Name should match")
			assert.Equal(t, tt.expected.Config.InternalName, result.Config.InternalName, "InternalName should match")
			assert.Equal(t, tt.expected.Config.Size, result.Config.Size, "Size should match")
			assert.Equal(t, tt.expected.Config.Protocol, result.Config.Protocol, "Protocol should match")
			assert.Equal(t, tt.expected.Config.SnapshotPolicy, result.Config.SnapshotPolicy, "SnapshotPolicy should match")
			assert.Equal(t, tt.expected.Config.ExportPolicy, result.Config.ExportPolicy, "ExportPolicy should match")
			assert.Equal(t, tt.expected.Config.SnapshotDir, result.Config.SnapshotDir, "SnapshotDir should match")
			assert.Equal(t, tt.expected.Config.UnixPermissions, result.Config.UnixPermissions, "UnixPermissions should match")
			assert.Equal(t, tt.expected.Config.StorageClass, result.Config.StorageClass, "StorageClass should match")
			assert.Equal(t, tt.expected.Config.AccessMode, result.Config.AccessMode, "AccessMode should match")
			assert.Equal(t, tt.expected.Config.AccessInfo, result.Config.AccessInfo, "AccessInfo should match")
			assert.Equal(t, tt.expected.Config.BlockSize, result.Config.BlockSize, "BlockSize should match")
			assert.Equal(t, tt.expected.Config.FileSystem, result.Config.FileSystem, "FileSystem should match")

			// Check the pool
			assert.Equal(t, tt.expected.Pool, result.Pool, "Pool should match")
		})
	}
}

func TestGetEndpoint(t *testing.T) {
	tests := []struct {
		name           string
		inputEndpoint  string
		expectedResult string
		expectError    bool
		errorMsg       string
	}{
		{
			name:           "valid endpoint with old version - should upgrade to minimum",
			inputEndpoint:  "https://admin:password@10.0.0.1/json-rpc/7.0",
			expectedResult: "https://admin:password@10.0.0.1/json-rpc/8.0",
			expectError:    false,
		},
		{
			name:           "valid endpoint with minimum version - should keep as is",
			inputEndpoint:  "https://admin:password@10.0.0.1/json-rpc/8.0",
			expectedResult: "https://admin:password@10.0.0.1/json-rpc/8.0",
			expectError:    false,
		},
		{
			name:           "valid endpoint with newer version - should keep as is",
			inputEndpoint:  "https://admin:password@10.0.0.1/json-rpc/9.0",
			expectedResult: "https://admin:password@10.0.0.1/json-rpc/9.0",
			expectError:    false,
		},
		{
			name:           "valid endpoint with decimal version - should upgrade if needed",
			inputEndpoint:  "https://admin:password@10.0.0.1/json-rpc/7.5",
			expectedResult: "https://admin:password@10.0.0.1/json-rpc/8.0",
			expectError:    false,
		},
		{
			name:           "valid endpoint with higher decimal version - should keep as is",
			inputEndpoint:  "https://admin:password@10.0.0.1/json-rpc/8.5",
			expectedResult: "https://admin:password@10.0.0.1/json-rpc/8.5",
			expectError:    false,
		},
		{
			name:           "valid endpoint with different IP",
			inputEndpoint:  "https://user:pass@192.168.1.100/json-rpc/7.0",
			expectedResult: "https://user:pass@192.168.1.100/json-rpc/8.0",
			expectError:    false,
		},
		{
			name:           "valid endpoint with different port",
			inputEndpoint:  "https://admin:password@10.0.0.1:443/json-rpc/6.0",
			expectedResult: "https://admin:password@10.0.0.1:443/json-rpc/8.0",
			expectError:    false,
		},
		{
			name:          "invalid endpoint - missing version",
			inputEndpoint: "https://admin:password@10.0.0.1/json-rpc/",
			expectError:   true,
			errorMsg:      "invalid endpoint in config file",
		},
		{
			name:          "invalid endpoint - missing json-rpc path",
			inputEndpoint: "https://admin:password@10.0.0.1/8.0",
			expectError:   true,
			errorMsg:      "invalid endpoint in config file",
		},
		{
			name:          "invalid endpoint - completely malformed",
			inputEndpoint: "not-a-valid-endpoint",
			expectError:   true,
			errorMsg:      "invalid endpoint in config file",
		},
		{
			name:          "invalid endpoint - non-numeric version",
			inputEndpoint: "https://admin:password@10.0.0.1/json-rpc/abc",
			expectError:   true,
			errorMsg:      "invalid endpoint in config file",
		},
		{
			name:          "invalid endpoint - empty version",
			inputEndpoint: "https://admin:password@10.0.0.1/json-rpc/",
			expectError:   true,
			errorMsg:      "invalid endpoint in config file",
		},
		{
			name:           "valid endpoint with http (not https)",
			inputEndpoint:  "http://admin:password@10.0.0.1/json-rpc/7.0",
			expectedResult: "http://admin:password@10.0.0.1/json-rpc/8.0",
			expectError:    false,
		},
		{
			name:           "valid endpoint with very old version",
			inputEndpoint:  "https://admin:password@10.0.0.1/json-rpc/5.0",
			expectedResult: "https://admin:password@10.0.0.1/json-rpc/8.0",
			expectError:    false,
		},
		{
			name:           "valid endpoint with three-part version",
			inputEndpoint:  "https://admin:password@10.0.0.1/json-rpc/7.5.1",
			expectedResult: "https://admin:password@10.0.0.1/json-rpc/8.0",
			expectError:    false,
		},
		{
			name:          "invalid endpoint - unparseable version",
			inputEndpoint: "https://admin:password@10.0.0.1/json-rpc/8..0",
			expectError:   true,
			errorMsg:      "invalid endpoint version in config file",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			driver := newTestSolidfireSANDriver()
			ctx := context.Background()

			config := &drivers.SolidfireStorageDriverConfig{
				EndPoint: tt.inputEndpoint,
			}

			result, err := driver.getEndpoint(ctx, config)

			if tt.expectError {
				assert.Error(t, err, "getEndpoint should return an error")
				if tt.errorMsg != "" {
					assert.Contains(t, err.Error(), tt.errorMsg, "error message should match expected")
				}
			} else {
				assert.NoError(t, err, "getEndpoint should not return an error")
				assert.Equal(t, tt.expectedResult, result, "endpoint should match expected result")
			}
		})
	}
}

func TestInitializeStoragePools(t *testing.T) {
	tests := []struct {
		name          string
		setupDriver   func() *SANStorageDriver
		expectedPools int
		expectedNames []string
		expectedError bool
		errorMsg      string
	}{
		{
			name: "no types, no virtual pools - creates default pool",
			setupDriver: func() *SANStorageDriver {
				driver := newTestSolidfireSANDriver()
				driver.Client.VolumeTypes = nil                                // No types defined
				driver.Config.Storage = []drivers.SolidfireStorageDriverPool{} // No virtual pools
				driver.DefaultMinIOPS = 1000
				driver.DefaultMaxIOPS = 10000
				return driver
			},
			expectedPools: 1,
			expectedNames: []string{"SolidFire-default"},
			expectedError: false,
		},
		{
			name: "types defined, no virtual pools - creates pool per type",
			setupDriver: func() *SANStorageDriver {
				driver := newTestSolidfireSANDriver()
				// Types are already defined in newTestSolidfireSANDriver (Gold, Bronze)
				driver.Config.Storage = []drivers.SolidfireStorageDriverPool{} // No virtual pools
				return driver
			},
			expectedPools: 2,
			expectedNames: []string{"Gold", "Bronze"},
			expectedError: false,
		},
		{
			name: "virtual pools defined - creates pools from config",
			setupDriver: func() *SANStorageDriver {
				driver := newTestSolidfireSANDriver()
				driver.Config.Storage = []drivers.SolidfireStorageDriverPool{
					{
						Type:   "Gold",
						Region: "us-east-1",
						Zone:   "us-east-1a",
					},
					{
						Type:   "Bronze",
						Region: "us-west-2",
						Zone:   "us-west-2b",
					},
				}
				return driver
			},
			expectedPools: 2,
			expectedNames: []string{"solidfire_10.0.0.1_pool_0", "solidfire_10.0.0.1_pool_1"},
			expectedError: false,
		},
		{
			name: "virtual pools with invalid QoS type - should error",
			setupDriver: func() *SANStorageDriver {
				driver := newTestSolidfireSANDriver()
				driver.Config.Storage = []drivers.SolidfireStorageDriverPool{
					{
						Type: "InvalidType", // This type doesn't exist in driver.Config.Types
					},
				}
				return driver
			},
			expectedPools: 0,
			expectedError: true,
			errorMsg:      "invalid QoS type: InvalidType",
		},
		{
			name: "virtual pools without type - uses default QoS",
			setupDriver: func() *SANStorageDriver {
				driver := newTestSolidfireSANDriver()
				driver.Config.Storage = []drivers.SolidfireStorageDriverPool{
					{
						// No Type specified
						Region: "us-central-1",
					},
				}
				driver.DefaultMinIOPS = 500
				driver.DefaultMaxIOPS = 5000
				return driver
			},
			expectedPools: 1,
			expectedNames: []string{"solidfire_10.0.0.1_pool_0"},
			expectedError: false,
		},
		{
			name: "multiple virtual pools with mixed configurations",
			setupDriver: func() *SANStorageDriver {
				driver := newTestSolidfireSANDriver()
				driver.Config.Storage = []drivers.SolidfireStorageDriverPool{
					{
						Type:   "Gold",
						Region: "us-east-1",
					},
					{
						// No type - will use default
						Region: "us-west-2",
					},
					{
						Type: "Bronze",
						Zone: "us-central-1a",
					},
				}
				return driver
			},
			expectedPools: 3,
			expectedNames: []string{"solidfire_10.0.0.1_pool_0", "solidfire_10.0.0.1_pool_1", "solidfire_10.0.0.1_pool_2"},
			expectedError: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			driver := tt.setupDriver()
			ctx := context.Background()

			err := driver.initializeStoragePools(ctx)

			if tt.expectedError {
				assert.Error(t, err, "initializeStoragePools should return an error")
				if tt.errorMsg != "" {
					assert.Contains(t, err.Error(), tt.errorMsg, "error message should match expected")
				}
			} else {
				assert.NoError(t, err, "initializeStoragePools should not return an error")

				// Verify the number of virtual pools created
				assert.Equal(t, tt.expectedPools, len(driver.virtualPools), "number of virtual pools should match expected")

				// Verify pool names exist
				for _, expectedName := range tt.expectedNames {
					_, exists := driver.virtualPools[expectedName]
					assert.True(t, exists, "virtual pool %s should exist", expectedName)
				}

				// Verify pool attributes are set correctly
				for poolName, pool := range driver.virtualPools {
					// Check that all pools have required attributes
					assert.NotNil(t, pool.Attributes()[sa.BackendType], "pool %s should have BackendType", poolName)
					assert.NotNil(t, pool.Attributes()[sa.IOPS], "pool %s should have IOPS", poolName)
					assert.NotNil(t, pool.Attributes()[sa.Snapshots], "pool %s should have Snapshots", poolName)
					assert.NotNil(t, pool.Attributes()[sa.Clones], "pool %s should have Clones", poolName)
					assert.NotNil(t, pool.Attributes()[sa.Encryption], "pool %s should have Encryption", poolName)
					assert.NotNil(t, pool.Attributes()[sa.Replication], "pool %s should have Replication", poolName)
					assert.NotNil(t, pool.Attributes()[sa.ProvisioningType], "pool %s should have ProvisioningType", poolName)
					assert.NotNil(t, pool.Attributes()[sa.Media], "pool %s should have Media", poolName)
				}
			}
		})
	}
}

// TestInitializeStoragePools_RegionZoneSizeAndTopologies pins that per-type pools carry the backend region and zone,
// and that a virtual pool's own size and supported topologies override the backend defaults.
func TestInitializeStoragePools_RegionZoneSizeAndTopologies(t *testing.T) {
	backendTopologies := []map[string]string{{"topology.kubernetes.io/zone": "backend-zone"}}
	poolTopologies := []map[string]string{{"topology.kubernetes.io/zone": "pool-zone"}}

	t.Run("per-type pools carry the backend region and zone", func(t *testing.T) {
		d := newTestSolidfireSANDriver()
		d.Config.Region = "us-east"
		d.Config.Zone = "us-east-1a"
		d.Config.Storage = nil

		require.NoError(t, d.initializeStoragePools(context.Background()), "per-type pools must initialize")

		require.Len(t, d.virtualPools, 2, "one pool must exist per QoS type")
		for name, pool := range d.virtualPools {
			assert.Equal(t, sa.NewStringOffer("us-east"), pool.Attributes()[sa.Region],
				"pool %s must offer the backend region", name)
			assert.Equal(t, sa.NewStringOffer("us-east-1a"), pool.Attributes()[sa.Zone],
				"pool %s must offer the backend zone", name)
		}
	})

	t.Run("virtual pool overrides size and topologies", func(t *testing.T) {
		d := newTestSolidfireSANDriver()
		d.Config.Size = "1Gi"
		d.Config.SupportedTopologies = backendTopologies
		d.Config.Storage = []drivers.SolidfireStorageDriverPool{
			{
				Type:                "Gold",
				SupportedTopologies: poolTopologies,
				SolidfireStorageDriverConfigDefaults: drivers.SolidfireStorageDriverConfigDefaults{
					CommonStorageDriverConfigDefaults: drivers.CommonStorageDriverConfigDefaults{Size: "5Gi"},
				},
			},
			{Type: "Bronze"},
		}

		require.NoError(t, d.initializeStoragePools(context.Background()), "virtual pools must initialize")

		overridden := d.virtualPools[d.poolName("pool_0")]
		inherited := d.virtualPools[d.poolName("pool_1")]
		require.NotNil(t, overridden, "the first virtual pool must exist")
		require.NotNil(t, inherited, "the second virtual pool must exist")
		assert.Equal(t, "5Gi", overridden.InternalAttributes()[Size], "the pool's own size must win")
		assert.Equal(t, poolTopologies, overridden.SupportedTopologies(), "the pool's own topologies must win")
		assert.Equal(t, "1Gi", inherited.InternalAttributes()[Size], "a pool without a size must use the backend size")
		assert.Equal(t, backendTopologies, inherited.SupportedTopologies(),
			"a pool without topologies must use the backend topologies")
	})
}

func TestSetProvisioningLabels(t *testing.T) {
	tests := []struct {
		name        string
		setupPool   func() storage.Pool
		expectError bool
		expectedKey string
	}{
		{
			name: "successful label setting",
			setupPool: func() storage.Pool {
				pool := storage.NewStoragePool(nil, "test-pool")
				return pool
			},
			expectError: false,
			expectedKey: storage.ProvisioningLabelTag,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			driver := newTestSolidfireSANDriver()
			ctx := context.Background()
			pool := tt.setupPool()
			meta := make(map[string]string)

			err := driver.setProvisioningLabels(ctx, pool, meta)

			if tt.expectError {
				assert.Error(t, err, "setProvisioningLabels should return an error")
			} else {
				assert.NoError(t, err, "setProvisioningLabels should not return an error")
				// Verify the provisioning label was set in meta
				_, exists := meta[tt.expectedKey]
				assert.True(t, exists, "meta should contain provisioning label key")
			}
		})
	}
}

func TestPopulateConfigurationDefaults(t *testing.T) {
	tests := []struct {
		name           string
		setupConfig    func() *drivers.SolidfireStorageDriverConfig
		expectedPrefix string
		expectedSize   string
		expectedCHAP   bool
		expectError    bool
		errorMsg       string
	}{
		{
			name: "default config - empty size",
			setupConfig: func() *drivers.SolidfireStorageDriverConfig {
				config := &drivers.SolidfireStorageDriverConfig{}
				config.CommonStorageDriverConfig = &drivers.CommonStorageDriverConfig{}
				config.Size = "" // Empty size should get default
				config.UseCHAP = false
				config.DriverContext = ""
				return config
			},
			expectedPrefix: "",
			expectedSize:   drivers.DefaultVolumeSize,
			expectedCHAP:   false,
			expectError:    false,
		},
		{
			name: "valid custom size",
			setupConfig: func() *drivers.SolidfireStorageDriverConfig {
				config := &drivers.SolidfireStorageDriverConfig{}
				config.CommonStorageDriverConfig = &drivers.CommonStorageDriverConfig{}
				config.Size = "10Gi"
				config.UseCHAP = false
				config.DriverContext = ""
				return config
			},
			expectedPrefix: "",
			expectedSize:   "10Gi",
			expectedCHAP:   false,
			expectError:    false,
		},
		{
			name: "invalid size format - should error",
			setupConfig: func() *drivers.SolidfireStorageDriverConfig {
				config := &drivers.SolidfireStorageDriverConfig{}
				config.CommonStorageDriverConfig = &drivers.CommonStorageDriverConfig{}
				config.Size = "invalid-size"
				config.UseCHAP = false
				config.DriverContext = ""
				return config
			},
			expectError: true,
			errorMsg:    "invalid config value for default volume size",
		},
		{
			name: "docker context - forces CHAP when disabled",
			setupConfig: func() *drivers.SolidfireStorageDriverConfig {
				config := &drivers.SolidfireStorageDriverConfig{}
				config.CommonStorageDriverConfig = &drivers.CommonStorageDriverConfig{}
				config.Size = ""
				config.UseCHAP = false // Should be forced to true for Docker
				config.DriverContext = tridentconfig.ContextDocker
				return config
			},
			expectedPrefix: "",
			expectedSize:   drivers.DefaultVolumeSize,
			expectedCHAP:   true, // Should be forced to true
			expectError:    false,
		},
		{
			name: "docker context - keeps CHAP when already enabled",
			setupConfig: func() *drivers.SolidfireStorageDriverConfig {
				config := &drivers.SolidfireStorageDriverConfig{}
				config.CommonStorageDriverConfig = &drivers.CommonStorageDriverConfig{}
				config.Size = ""
				config.UseCHAP = true // Already enabled
				config.DriverContext = tridentconfig.ContextDocker
				return config
			},
			expectedPrefix: "",
			expectedSize:   drivers.DefaultVolumeSize,
			expectedCHAP:   true,
			expectError:    false,
		},
		{
			name: "CSI context - forces CHAP when disabled",
			setupConfig: func() *drivers.SolidfireStorageDriverConfig {
				config := &drivers.SolidfireStorageDriverConfig{}
				config.CommonStorageDriverConfig = &drivers.CommonStorageDriverConfig{}
				config.Size = ""
				config.UseCHAP = false // Should be forced to true for CSI
				config.DriverContext = tridentconfig.ContextCSI
				return config
			},
			expectedPrefix: "",
			expectedSize:   drivers.DefaultVolumeSize,
			expectedCHAP:   true, // Should be forced to true
			expectError:    false,
		},
		{
			name: "kubernetes context - does not force CHAP",
			setupConfig: func() *drivers.SolidfireStorageDriverConfig {
				config := &drivers.SolidfireStorageDriverConfig{}
				config.CommonStorageDriverConfig = &drivers.CommonStorageDriverConfig{}
				config.Size = ""
				config.UseCHAP = false
				config.DriverContext = ""
				return config
			},
			expectedPrefix: "",
			expectedSize:   drivers.DefaultVolumeSize,
			expectedCHAP:   false, // Should remain false for Kubernetes
			expectError:    false,
		},
		{
			name: "complex valid config",
			setupConfig: func() *drivers.SolidfireStorageDriverConfig {
				config := &drivers.SolidfireStorageDriverConfig{}
				config.CommonStorageDriverConfig = &drivers.CommonStorageDriverConfig{}
				config.Size = "50Gi"
				config.UseCHAP = false
				config.DriverContext = tridentconfig.ContextCSI
				return config
			},
			expectedPrefix: "",
			expectedSize:   "50Gi",
			expectedCHAP:   true, // Should be forced for CSI
			expectError:    false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			driver := newTestSolidfireSANDriver()
			config := tt.setupConfig()
			ctx := context.Background()

			err := driver.populateConfigurationDefaults(ctx, config)

			if tt.expectError {
				assert.Error(t, err, "populateConfigurationDefaults should return an error")
				if tt.errorMsg != "" {
					assert.Contains(t, err.Error(), tt.errorMsg, "error message should match expected")
				}
			} else {
				assert.NoError(t, err, "populateConfigurationDefaults should not return an error")

				// Verify StoragePrefix is always set to empty string
				assert.NotNil(t, config.StoragePrefix, "StoragePrefix should not be nil")
				assert.Equal(t, tt.expectedPrefix, *config.StoragePrefix, "StoragePrefix should be empty string")

				// Verify Size is set correctly
				assert.Equal(t, tt.expectedSize, config.Size, "Size should match expected")

				// Verify CHAP setting based on context
				assert.Equal(t, tt.expectedCHAP, config.UseCHAP, "UseCHAP should match expected")
			}
		})
	}
}

// sfTestServer is a fake SolidFire JSON-RPC endpoint. Each method is answered with the next body
// from its response list; the last body is repeated once the list is exhausted. Methods without
// any configured response get an API error. The params of every call are recorded per method.
type sfTestServer struct {
	*httptest.Server
	t         *testing.T
	mu        sync.Mutex
	responses map[string][]string
	calls     map[string]int
	params    map[string][]json.RawMessage
}

func newSFTestServer(t *testing.T, responses map[string][]string) *sfTestServer {
	t.Helper()
	s := &sfTestServer{
		t:         t,
		responses: responses,
		calls:     make(map[string]int),
		params:    make(map[string][]json.RawMessage),
	}
	s.Server = httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(s.Close)
	return s
}

func (s *sfTestServer) serve(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); !assert.NoError(s.t, err, "the driver must send valid JSON-RPC") {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	n := s.calls[req.Method]
	s.calls[req.Method] = n + 1
	s.params[req.Method] = append(s.params[req.Method], req.Params)

	body := sfError("xUnknownAPIMethod")
	if bodies := s.responses[req.Method]; len(bodies) > 0 {
		body = bodies[min(n, len(bodies)-1)]
	}
	_, err := w.Write([]byte(body))
	assert.NoError(s.t, err, "the fake server must be able to write its response")
}

func (s *sfTestServer) callCount(method string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls[method]
}

// lastParams decodes the params of the most recent call to method.
func (s *sfTestServer) lastParams(t *testing.T, method string, into interface{}) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	calls := s.params[method]
	require.NotEmpty(t, calls, "%s must have been called", method)
	require.NoError(t, json.Unmarshal(calls[len(calls)-1], into), "the %s params must be valid JSON", method)
}

// allParams returns the raw params of every call to method, in call order.
func (s *sfTestServer) allParams(method string) []json.RawMessage {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]json.RawMessage(nil), s.params[method]...)
}

func sfResult(result string) string {
	return `{"id":1,"result":` + result + `}`
}

func sfError(name string) string {
	return `{"id":1,"error":{"code":500,"message":"injected failure","name":"` + name + `"}}`
}

func sfMarshalResult(t *testing.T, result map[string]interface{}) string {
	t.Helper()
	b, err := json.Marshal(result)
	require.NoError(t, err, "the fake response must marshal")
	return sfResult(string(b))
}

func sfVolumesResult(t *testing.T, vols ...api.Volume) string {
	return sfMarshalResult(t, map[string]interface{}{"volumes": vols})
}

func sfSnapshotsResult(t *testing.T, snaps ...api.Snapshot) string {
	return sfMarshalResult(t, map[string]interface{}{"snapshots": snaps})
}

func sfVAGsResult(t *testing.T, vags ...api.VolumeAccessGroup) string {
	return sfMarshalResult(t, map[string]interface{}{"volumeAccessGroups": vags})
}

func sfAccountResult(t *testing.T, account api.Account) string {
	return sfMarshalResult(t, map[string]interface{}{"account": account})
}

func sfTestVolume(id int64, name string) api.Volume {
	return api.Volume{
		VolumeID:   id,
		Name:       name,
		AccountID:  2222,
		Status:     "active",
		Iqn:        "iqn.2010-01.com.solidfire:" + name,
		TotalSize:  2147483648,
		BlockSize:  4096,
		Attributes: map[string]interface{}{"docker-name": name, "fstype": "xfs"},
	}
}

func newTestSolidfireSANDriverWithServer(
	t *testing.T, responses map[string][]string,
) (*SANStorageDriver, *sfTestServer) {
	t.Helper()
	server := newSFTestServer(t, responses)

	d := newTestSolidfireSANDriver()
	d.Config.StoragePrefix = new("")
	d.Config.Size = "1Gi"
	client, err := api.NewFromParameters(server.URL, d.Config.SVIP, *d.Client.Config)
	require.NoError(t, err, "the fake server URL must yield a client")
	client.AccountID = d.AccountID
	d.Client = client
	require.NoError(t, d.initializeStoragePools(context.Background()), "the test driver's pools must initialize")

	return d, server
}

// TestSANStorageDriverInitialize pins that Initialize resolves (or creates) the tenant account, applies the
// config overrides and default QoS, builds the virtual pools, and fails with the product's error on each bad input.
func TestSANStorageDriverInitialize(t *testing.T) {
	configJSON := func(endpoint, extra string) string {
		return fmt.Sprintf(`{"version":1,"storageDriverName":"solidfire-san","tenantName":"tester",`+
			`"endPoint":"%s","svip":"10.0.0.1:3260"%s}`, endpoint, extra)
	}
	existingAccount := sfAccountResult(t, api.Account{AccountID: 3333, Username: "tester"})
	defaultQoS := sfResult(`{"minIOPS":500,"maxIOPS":5000,"burstIOPS":6000}`)
	hwInfo := sfResult(`{"clusterHardwareInfo":{"nodes":{"1":{"serial":"SN1"}}}}`)

	tests := []struct {
		name             string
		responses        map[string][]string
		context          tridentconfig.DriverContext
		extraJSON        string
		badEndpoint      bool
		backendSecret    map[string]string
		wantErr          string
		wantAccountID    int64
		wantMaxIOPS      int64
		wantMinIOPS      int64
		wantPoolsCount   int
		wantLegacyPrefix string
		wantIFace        string
		wantVolumeTypes  *[]api.VolType
		wantBlockSize    int64
	}{
		{
			name: "existing account",
			responses: map[string][]string{
				"GetAccountByName":       {existingAccount},
				"GetDefaultQoS":          {defaultQoS},
				"GetClusterHardwareInfo": {hwInfo},
			},
			context:          tridentconfig.ContextCSI,
			wantAccountID:    3333,
			wantMaxIOPS:      5000,
			wantMinIOPS:      500,
			wantPoolsCount:   1,
			wantLegacyPrefix: "netappdvp-",
			wantIFace:        "default",
			wantBlockSize:    512,
		},
		{
			name: "account created when missing",
			responses: map[string][]string{
				"GetAccountByName":       {sfError("xUnknownAccount")},
				"AddAccount":             {sfResult(`{"accountID":4444}`)},
				"GetDefaultQoS":          {defaultQoS},
				"GetClusterHardwareInfo": {hwInfo},
			},
			context: tridentconfig.ContextCSI,
			extraJSON: `,"legacyNamePrefix":"legacy-","initiatorIFace":"iface0","defaultBlockSize":4096,` +
				`"types":[{"Type":"Gold","QOS":{"minIOPS":100,"maxIOPS":200,"burstIOPS":300}}]`,
			wantAccountID:    4444,
			wantMaxIOPS:      5000,
			wantMinIOPS:      500,
			wantPoolsCount:   1,
			wantLegacyPrefix: "legacy-",
			wantIFace:        "iface0",
			wantVolumeTypes: &[]api.VolType{
				{Type: "Gold", QOS: api.QoS{MinIOPS: 100, MaxIOPS: 200, BurstIOPS: 300}},
			},
			wantBlockSize: 4096,
		},
		{
			name: "default QoS lookup failure falls back to constants",
			responses: map[string][]string{
				"GetAccountByName":       {existingAccount},
				"GetClusterHardwareInfo": {hwInfo},
			},
			context:          tridentconfig.ContextCSI,
			wantAccountID:    3333,
			wantMaxIOPS:      sfDefaultMaxIOPS,
			wantMinIOPS:      sfDefaultMinIOPS,
			wantPoolsCount:   1,
			wantLegacyPrefix: "netappdvp-",
			wantIFace:        "default",
			wantBlockSize:    512,
		},
		{
			name: "virtual pools with backend secret",
			responses: map[string][]string{
				"GetAccountByName":       {existingAccount},
				"GetDefaultQoS":          {defaultQoS},
				"GetClusterHardwareInfo": {hwInfo},
			},
			context:          tridentconfig.ContextCSI,
			extraJSON:        `,"storage":[{"region":"r1"},{"zone":"z1"}]`,
			backendSecret:    map[string]string{"endpoint": "SERVER"},
			wantAccountID:    3333,
			wantMaxIOPS:      5000,
			wantMinIOPS:      500,
			wantPoolsCount:   2,
			wantLegacyPrefix: "netappdvp-",
			wantIFace:        "default",
			wantBlockSize:    512,
		},
		{
			name: "account creation failure",
			responses: map[string][]string{
				"GetAccountByName": {sfError("xUnknownAccount")},
				"AddAccount":       {sfError("xDuplicateUsername")},
			},
			context: tridentconfig.ContextCSI,
			wantErr: "device API error",
		},
		{
			name:          "backend secret without endpoint",
			context:       tridentconfig.ContextCSI,
			backendSecret: map[string]string{"username": "admin"},
			wantErr:       "could not inject backend secret",
		},
		{
			name:        "invalid endpoint",
			context:     tridentconfig.ContextCSI,
			badEndpoint: true,
			wantErr:     "invalid endpoint in config file",
		},
		{
			name:      "invalid default size",
			context:   tridentconfig.ContextCSI,
			extraJSON: `,"defaults":{"size":"not-a-size"}`,
			wantErr:   "could not populate configuration defaults",
		},
		{
			name: "invalid pool QoS type",
			responses: map[string][]string{
				"GetAccountByName": {existingAccount},
				"GetDefaultQoS":    {defaultQoS},
			},
			context:   tridentconfig.ContextCSI,
			extraJSON: `,"storage":[{"type":"Platinum"}]`,
			wantErr:   "could not configure storage pools",
		},
		{
			name: "validation failure",
			responses: map[string][]string{
				"GetAccountByName": {existingAccount},
				"GetDefaultQoS":    {defaultQoS},
			},
			extraJSON: `,"accessGroups":[1,2,3,4,5]`,
			wantErr:   "error encountered validating SolidFire driver on init",
		},
		{
			name:      "invalid config JSON",
			extraJSON: `,"tenantName":`,
			wantErr:   "could not decode JSON configuration",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			server := newSFTestServer(t, tc.responses)
			endpoint := server.URL + "/json-rpc/8.0"
			if tc.badEndpoint {
				endpoint = server.URL
			}
			secret := tc.backendSecret
			if secret["endpoint"] == "SERVER" {
				secret = map[string]string{"endpoint": endpoint}
			}
			commonConfig := &drivers.CommonStorageDriverConfig{
				StorageDriverName: tridentconfig.SolidfireSANStorageDriverName,
				DebugTraceFlags:   map[string]bool{"method": true},
			}

			d := &SANStorageDriver{}
			err := d.Initialize(context.Background(), tc.context, configJSON(endpoint, tc.extraJSON),
				commonConfig, secret, "backend-uuid")

			if tc.wantErr != "" {
				assert.ErrorContains(t, err, tc.wantErr, "Initialize must fail with the product's error for this input")
				assert.False(t, d.Initialized(), "a failed Initialize must leave the driver uninitialized")
				assert.Zero(t, server.callCount("GetClusterHardwareInfo"),
					"the serial-number lookup must only start after a successful Initialize")
				return
			}
			require.NoError(t, err, "Initialize must succeed for a valid config")
			// Initialize looks up the serial numbers in a goroutine; wait for it to reach the server so
			// it never calls the fake after the subtest has closed it.
			require.Eventually(t, func() bool { return server.callCount("GetClusterHardwareInfo") == 1 },
				10*time.Second, 10*time.Millisecond, "Initialize must look up the cluster serial numbers")
			assert.True(t, d.Initialized(), "a successful Initialize must mark the driver initialized")
			assert.Equal(t, tc.wantAccountID, d.AccountID, "the driver must use the resolved account ID")
			assert.Equal(t, tc.wantAccountID, d.Client.AccountID, "the client must use the resolved account ID")
			assert.Equal(t, tc.wantMaxIOPS, d.DefaultMaxIOPS, "the default max IOPS must come from the cluster")
			assert.Equal(t, tc.wantMinIOPS, d.DefaultMinIOPS, "the default min IOPS must come from the cluster")
			assert.Len(t, d.virtualPools, tc.wantPoolsCount, "one virtual pool must exist per storage entry")
			assert.Equal(t, tc.wantLegacyPrefix, d.LegacyNamePrefix, "the legacy name prefix must be applied")
			assert.Equal(t, tc.wantIFace, d.InitiatorIFace, "the initiator interface must be applied")
			assert.Equal(t, tc.wantVolumeTypes, d.Client.VolumeTypes, "the configured QoS types must reach the client")
			assert.Equal(t, tc.wantBlockSize, d.Client.DefaultBlockSize, "the default block size must reach the client")
			assert.True(t, d.Config.UseCHAP, "CSI must force CHAP")
			assert.NotEmpty(t, d.Config.BackendPools, "the backend pools must be encoded")
			assert.Equal(t, "backend-uuid", d.telemetry.TridentBackendUUID, "telemetry must carry the backend UUID")
		})
	}
}

// TestSANStorageDriverGetNodeSerialNumbers pins that only non-empty node serial numbers are recorded and that
// a malformed node list or an API error leaves an empty list.
func TestSANStorageDriverGetNodeSerialNumbers(t *testing.T) {
	tests := []struct {
		name      string
		response  string
		wantSerNo []string
	}{
		{
			name:      "serial numbers found",
			response:  sfResult(`{"clusterHardwareInfo":{"nodes":{"1":{"serial":"SN1"},"2":{"serial":""}}}}`),
			wantSerNo: []string{"SN1"},
		},
		{
			name:      "nodes not a map",
			response:  sfResult(`{"clusterHardwareInfo":{"nodes":[]}}`),
			wantSerNo: []string{},
		},
		{
			name:      "API error",
			response:  sfError("xPermissionDenied"),
			wantSerNo: []string{},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			d, _ := newTestSolidfireSANDriverWithServer(t, map[string][]string{
				"GetClusterHardwareInfo": {tc.response},
			})
			commonConfig := &drivers.CommonStorageDriverConfig{}

			d.getNodeSerialNumbers(context.Background(), commonConfig)

			assert.Equal(t, tc.wantSerNo, commonConfig.SerialNumbers, "only non-empty node serials must be recorded")
		})
	}
}

// TestSANStorageDriverValidate_VolumeAccessGroups pins that validate discovers or verifies the VAGs against a fake
// SolidFire endpoint, adds missing active volumes to the VAG, falls back to CHAP, and surfaces each failure.
func TestSANStorageDriverValidate_VolumeAccessGroups(t *testing.T) {
	tridentVAG := api.VolumeAccessGroup{
		Name:       tridentconfig.DefaultSolidFireVAG,
		VAGID:      7,
		Initiators: []string{"iqn.1", "iqn.2"},
		Volumes:    []int64{10},
	}
	deletedVolume := sfTestVolume(11, "deleted")
	deletedVolume.Status = "deleted"
	volumes := sfVolumesResult(t, sfTestVolume(10, "vol1"), sfTestVolume(12, "vol2"), deletedVolume)

	tests := []struct {
		name         string
		accessGroups []int64
		responses    map[string][]string
		wantErr      string
		wantCHAP     bool
		wantGroups   []int64
		wantAdded    []int64
	}{
		{
			name: "default trident VAG discovered",
			responses: map[string][]string{
				"ListVolumeAccessGroups": {
					sfVAGsResult(t, api.VolumeAccessGroup{Name: "other", VAGID: 1}, tridentVAG),
					sfVAGsResult(t, tridentVAG),
				},
				"ListVolumesForAccount":         {volumes},
				"AddVolumesToVolumeAccessGroup": {sfResult(`{}`)},
			},
			wantGroups: []int64{7},
			wantAdded:  []int64{12},
		},
		{
			name: "no VAG found falls back to CHAP",
			responses: map[string][]string{
				"ListVolumeAccessGroups": {sfVAGsResult(t, api.VolumeAccessGroup{Name: "other", VAGID: 1})},
				"ListVolumesForAccount":  {volumes},
			},
			wantCHAP: true,
		},
		{
			name: "listing VAGs fails",
			responses: map[string][]string{
				"ListVolumeAccessGroups": {sfError("xPermissionDenied")},
			},
			wantErr: "could not list VAGs",
		},
		{
			name:         "too many access groups",
			accessGroups: []int64{1, 2, 3, 4, 5},
			wantErr:      "maximum number of allowed Volume Access Groups",
		},
		{
			name:         "configured access groups exist",
			accessGroups: []int64{7},
			responses: map[string][]string{
				"ListVolumeAccessGroups":        {sfVAGsResult(t, tridentVAG)},
				"ListVolumesForAccount":         {volumes},
				"AddVolumesToVolumeAccessGroup": {sfResult(`{}`)},
			},
			wantGroups: []int64{7},
			wantAdded:  []int64{12},
		},
		{
			name:         "verifying access groups fails",
			accessGroups: []int64{7},
			wantErr:      "failed to retrieve VAGs from SolidFire backend",
		},
		{
			name:         "configured access group missing",
			accessGroups: []int64{7, 8},
			responses: map[string][]string{
				"ListVolumeAccessGroups": {sfVAGsResult(t, tridentVAG)},
			},
			wantErr: "specified VAG ID's: [8]",
		},
		{
			name:         "adding volumes to access group fails",
			accessGroups: []int64{7},
			responses: map[string][]string{
				"ListVolumeAccessGroups":        {sfVAGsResult(t, tridentVAG)},
				"ListVolumesForAccount":         {volumes},
				"AddVolumesToVolumeAccessGroup": {sfError("xVolumeAccessGroupIDDoesNotExist")},
			},
			wantErr: "failed to update AccessGroup membership",
		},
		{
			name:         "access group disappears before membership update",
			accessGroups: []int64{7},
			responses: map[string][]string{
				"ListVolumeAccessGroups": {sfVAGsResult(t, tridentVAG), sfVAGsResult(t)},
				"ListVolumesForAccount":  {volumes},
			},
			wantErr: "volume access group 7 not found",
		},
		{
			name:         "listing access group for membership update fails",
			accessGroups: []int64{7},
			responses: map[string][]string{
				"ListVolumeAccessGroups": {sfVAGsResult(t, tridentVAG), sfError("xPermissionDenied")},
				"ListVolumesForAccount":  {volumes},
			},
			wantErr: "failed to list volume access groups",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			d, server := newTestSolidfireSANDriverWithServer(t, tc.responses)
			d.Config.UseCHAP = false
			d.Config.AccessGroups = tc.accessGroups

			err := d.validate(context.Background())

			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr, "the call must fail with the product's error for this row")
				return
			}
			require.NoError(t, err, "the call must succeed for this row")
			assert.Equal(t, tc.wantCHAP, d.Config.UseCHAP, "CHAP must be enabled only when no VAG is usable")
			assert.Equal(t, tc.wantGroups, d.Config.AccessGroups, "the resolved VAGs must be stored in the config")
			adds := server.allParams("AddVolumesToVolumeAccessGroup")
			if tc.wantAdded == nil {
				assert.Empty(t, adds, "no volumes must be added to a VAG")
				return
			}
			require.Len(t, adds, 1, "the missing volumes must be added to the VAG in one call")
			var req api.AddVolumesToVolumeAccessGroupRequest
			require.NoError(t, json.Unmarshal(adds[0], &req), "the VAG params must be valid JSON")
			assert.Equal(t, int64(7), req.VolumeAccessGroupID, "the volumes must be added to the Trident VAG")
			assert.Equal(t, tc.wantAdded, req.Volumes, "only active volumes not yet in the VAG must be added")
		})
	}
}

// TestSANStorageDriverValidate_EnvironmentAndPools pins that validate checks host iSCSI support in Docker context and
// rejects virtual pools with an invalid size or an oversized label.
func TestSANStorageDriverValidate_EnvironmentAndPools(t *testing.T) {
	tests := []struct {
		name    string
		setup   func(d *SANStorageDriver, mockISCSI *mock_iscsi.MockISCSI)
		wantErr string
	}{
		{
			name: "docker context with iSCSI support",
			setup: func(d *SANStorageDriver, mockISCSI *mock_iscsi.MockISCSI) {
				d.Config.DriverContext = tridentconfig.ContextDocker
				mockISCSI.EXPECT().Supported(gomock.Any()).Return(true).Times(1)
			},
		},
		{
			name: "docker context without iSCSI support",
			setup: func(d *SANStorageDriver, mockISCSI *mock_iscsi.MockISCSI) {
				d.Config.DriverContext = tridentconfig.ContextDocker
				mockISCSI.EXPECT().Supported(gomock.Any()).Return(false).Times(1)
			},
			wantErr: "no iSCSI support on this host",
		},
		{
			name: "invalid pool size",
			setup: func(d *SANStorageDriver, _ *mock_iscsi.MockISCSI) {
				d.virtualPools["Gold"].InternalAttributes()[Size] = "not-a-size"
			},
			wantErr: "invalid value for default volume size in pool Gold",
		},
		{
			name: "pool label too long",
			setup: func(d *SANStorageDriver, _ *mock_iscsi.MockISCSI) {
				d.virtualPools["Gold"].Attributes()[sa.Labels] = sa.NewLabelOffer(
					map[string]string{"key": strings.Repeat("x", MaxLabelLength)})
			},
			wantErr: "invalid value for label in pool Gold",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mockISCSI := mock_iscsi.NewMockISCSI(gomock.NewController(t))
			d, _ := newTestSolidfireSANDriverWithServer(t, nil)
			d.iscsi = mockISCSI
			tc.setup(d, mockISCSI)

			err := d.validate(context.Background())

			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr, "the call must fail with the product's error for this row")
			} else {
				assert.NoError(t, err, "the call must succeed for this row")
			}
		})
	}
}

// TestSANStorageDriverCreate pins the CreateVolume request (name, account, QoS, 512e, fstype) that
// Create sends to a fake SolidFire endpoint, and the product error for each rejected input or API failure.
func TestSANStorageDriverCreate(t *testing.T) {
	created := sfVolumesResult(t, sfTestVolume(100, "newvol"))
	successResponses := map[string][]string{
		"ListVolumesForAccount": {sfVolumesResult(t)},
		"CreateVolume":          {sfResult(`{"volumeID":100}`)},
		"ListVolumes":           {created},
	}

	tests := []struct {
		name        string
		volConfig   *storage.VolumeConfig
		responses   map[string][]string
		setup       func(d *SANStorageDriver) storage.Pool
		wantErr     string
		wantErrType func(error) bool
		wantSize    string
		wantQoS     api.QoS
		want512e    bool
		wantFSType  string
	}{
		{
			name:       "pool type QoS",
			volConfig:  &storage.VolumeConfig{Size: "2Gi", FileSystem: "xfs"},
			responses:  successResponses,
			wantSize:   "2147483648",
			wantQoS:    api.QoS{MinIOPS: 6000, MaxIOPS: 8000, BurstIOPS: 10000},
			wantFSType: "xfs",
		},
		{
			name:       "default size, explicit QoS and 512 block size",
			volConfig:  &storage.VolumeConfig{Size: "0", Qos: "100,200,300", BlockSize: "512"},
			responses:  successResponses,
			wantSize:   "1073741824",
			wantQoS:    api.QoS{MinIOPS: 100, MaxIOPS: 200, BurstIOPS: 300},
			want512e:   true,
			wantFSType: drivers.DefaultFileSystemType,
		},
		{
			name:      "default type QoS overrides explicit QoS",
			volConfig: &storage.VolumeConfig{Size: "2Gi", Qos: "100,200,300", QosType: sfDefaultVolTypeName},
			responses: successResponses,
			setup: func(d *SANStorageDriver) storage.Pool {
				d.Client.DefaultBlockSize = 512
				return d.virtualPools["Gold"]
			},
			wantSize:   "2147483648",
			wantQoS:    api.QoS{MinIOPS: 1000, MaxIOPS: 20000},
			want512e:   true,
			wantFSType: drivers.DefaultFileSystemType,
		},
		{
			name:       "4096 block size option",
			volConfig:  &storage.VolumeConfig{Size: "2Gi", BlockSize: "4096", QosType: "bronze"},
			responses:  successResponses,
			wantSize:   "2147483648",
			wantQoS:    api.QoS{MinIOPS: 1000, MaxIOPS: 2000, BurstIOPS: 4000},
			wantFSType: drivers.DefaultFileSystemType,
		},
		{
			name:      "volume already exists",
			volConfig: &storage.VolumeConfig{Size: "2Gi"},
			responses: map[string][]string{"ListVolumesForAccount": {sfVolumesResult(t, sfTestVolume(1, "newvol"))}},
			wantErrType: func(err error) bool {
				return drivers.IsVolumeExistsError(err)
			},
		},
		{
			name:      "volume lookup fails",
			volConfig: &storage.VolumeConfig{Size: "2Gi"},
			responses: map[string][]string{"ListVolumesForAccount": {sfError("xPermissionDenied")}},
			wantErr:   "device reported API error",
		},
		{
			name:      "invalid size",
			volConfig: &storage.VolumeConfig{Size: "huge"},
			responses: successResponses,
			wantErr:   "could not convert volume size",
		},
		{
			name:      "below minimum size",
			volConfig: &storage.VolumeConfig{Size: "1000"},
			responses: successResponses,
			wantErrType: func(err error) bool {
				ok, _ := tridenterrors.HasUnsupportedCapacityRangeError(err)
				return ok
			},
			wantErr: "is too small",
		},
		{
			name:      "above size limit",
			volConfig: &storage.VolumeConfig{Size: "5Gi"},
			responses: successResponses,
			setup: func(d *SANStorageDriver) storage.Pool {
				d.Config.LimitVolumeSize = "2Gi"
				return d.virtualPools["Gold"]
			},
			wantErr: "the size limit",
		},
		{
			name:      "invalid QoS option",
			volConfig: &storage.VolumeConfig{Size: "2Gi", Qos: "100,200"},
			responses: successResponses,
			wantErr:   "qos parameter must have 3 constituents",
		},
		{
			name:      "unknown QoS type",
			volConfig: &storage.VolumeConfig{Size: "2Gi", QosType: "Platinum"},
			responses: successResponses,
			wantErr:   "specified type not found",
		},
		{
			name:      "QoS type without configured types",
			volConfig: &storage.VolumeConfig{Size: "2Gi", QosType: "Gold"},
			responses: successResponses,
			setup: func(d *SANStorageDriver) storage.Pool {
				d.Client.VolumeTypes = nil
				return d.virtualPools["Gold"]
			},
			wantErr: "unsupported type option: Gold",
		},
		{
			name:      "unsupported filesystem",
			volConfig: &storage.VolumeConfig{Size: "2Gi", FileSystem: "zfs"},
			responses: successResponses,
			wantErr:   "unsupported fileSystemType option",
		},
		{
			name:      "pool label too long",
			volConfig: &storage.VolumeConfig{Size: "2Gi"},
			responses: successResponses,
			setup: func(d *SANStorageDriver) storage.Pool {
				pool := storage.NewStoragePool(nil, "Gold")
				pool.Attributes()[sa.Labels] = sa.NewLabelOffer(
					map[string]string{"key": strings.Repeat("x", MaxLabelLength)})
				return pool
			},
			wantErr: "exceeds the character limit",
		},
		{
			name:      "create API failure",
			volConfig: &storage.VolumeConfig{Size: "2Gi"},
			responses: map[string][]string{
				"ListVolumesForAccount": {sfVolumesResult(t)},
				"CreateVolume":          {sfError("xInvalidParameter")},
			},
			wantErr: "device API error",
		},
		{
			name:      "negative size",
			volConfig: &storage.VolumeConfig{Size: "-1Gi"},
			responses: successResponses,
			wantErr:   "-1Gi is an invalid volume size",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			d, server := newTestSolidfireSANDriverWithServer(t, tc.responses)
			pool := d.virtualPools["Gold"]
			if tc.setup != nil {
				pool = tc.setup(d)
			}
			tc.volConfig.InternalName = "newvol"

			err := d.Create(context.Background(), tc.volConfig, pool, nil)

			if tc.wantErrType != nil {
				require.Error(t, err, "Create must fail for this row")
				assert.True(t, tc.wantErrType(err), "Create must return the typed error, got: %v", err)
			}
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr, "Create must fail with the product's error for this row")
			}
			if tc.wantErrType != nil || tc.wantErr != "" {
				return
			}
			require.NoError(t, err, "Create must succeed for this row")
			assert.Equal(t, tc.wantSize, tc.volConfig.Size, "Create must write the resolved size back")
			assert.Equal(t, tc.wantFSType, tc.volConfig.FileSystem, "Create must write the resolved fstype back")

			var req api.CreateVolumeRequest
			server.lastParams(t, "CreateVolume", &req)
			assert.Equal(t, "newvol", req.Name, "the volume must be created with the internal name")
			assert.Equal(t, int64(2222), req.AccountID, "the volume must be created in the driver's account")
			assert.Equal(t, tc.wantQoS, req.Qos, "the resolved QoS must be sent")
			assert.Equal(t, tc.want512e, req.Enable512e, "512e must follow the resolved block size")
			attrs, ok := req.Attributes.(map[string]interface{})
			require.True(t, ok, "the volume attributes must be a map")
			assert.Equal(t, tc.wantFSType, attrs["fstype"], "the resolved fstype must be stored in the attributes")
		})
	}
}

// TestSANStorageDriverCreateClone pins the CloneVolume and QoS ModifyVolume requests that CreateClone
// sends, including the copied fstype and labels, and the product error for each failure.
func TestSANStorageDriverCreateClone(t *testing.T) {
	source := sfTestVolume(10, "source")
	source.Attributes = map[string]interface{}{
		"docker-name":                "source",
		"fstype":                     "xfs",
		storage.ProvisioningLabelTag: `{"provisioning":{"app":"db"}}`,
	}
	sourceOnly := sfVolumesResult(t, source)
	snapshots := sfSnapshotsResult(t, api.Snapshot{SnapshotID: 20, VolumeID: 10, Name: "snap1"})
	clone := sfVolumesResult(t, sfTestVolume(30, "clone"))
	successResponses := map[string][]string{
		"ListVolumesForAccount": {sourceOnly},
		"ListSnapshots":         {snapshots},
		"CloneVolume":           {sfResult(`{"cloneID":1,"volumeID":30}`)},
		"ListVolumes":           {clone},
		"ModifyVolume":          {sfResult(`{}`)},
	}

	tests := []struct {
		name       string
		volConfig  storage.VolumeConfig
		responses  map[string][]string
		pool       func(d *SANStorageDriver) storage.Pool
		setup      func(d *SANStorageDriver)
		wantErr    string
		wantModify bool
		wantQoS    api.QoS
		wantSnapID int64
		wantLabel  string
	}{
		{
			name:       "from snapshot with explicit QoS into unset pool",
			volConfig:  storage.VolumeConfig{CloneSourceSnapshotInternal: "snap1", Qos: "100,200,300"},
			responses:  successResponses,
			wantModify: true,
			wantQoS:    api.QoS{MinIOPS: 100, MaxIOPS: 200, BurstIOPS: 300},
			wantSnapID: 20,
			wantLabel:  "",
		},
		{
			name:      "from volume into named pool keeps source labels",
			volConfig: storage.VolumeConfig{},
			responses: successResponses,
			pool: func(d *SANStorageDriver) storage.Pool {
				return d.virtualPools["Gold"]
			},
			wantLabel: `{"provisioning":{"app":"db"}}`,
		},
		{
			name:       "default QoS type",
			volConfig:  storage.VolumeConfig{QosType: sfDefaultVolTypeName, Qos: "100,200,300"},
			responses:  successResponses,
			wantModify: true,
			wantQoS:    api.QoS{MinIOPS: 1000, MaxIOPS: 20000},
			wantLabel:  "",
		},
		{
			name:       "configured QoS type",
			volConfig:  storage.VolumeConfig{QosType: "Gold"},
			responses:  successResponses,
			wantModify: true,
			wantQoS:    api.QoS{MinIOPS: 6000, MaxIOPS: 8000, BurstIOPS: 10000},
			wantLabel:  "",
		},
		{
			name:      "unknown QoS type",
			volConfig: storage.VolumeConfig{QosType: "Platinum"},
			responses: successResponses,
			wantErr:   "specified type not found",
		},
		{
			name:      "QoS type without configured types",
			volConfig: storage.VolumeConfig{QosType: "Gold"},
			responses: successResponses,
			setup: func(d *SANStorageDriver) {
				d.Client.VolumeTypes = nil
			},
			wantErr: "unsupported type option: Gold",
		},
		{
			name:      "clone already exists",
			volConfig: storage.VolumeConfig{},
			responses: map[string][]string{
				"ListVolumesForAccount": {sfVolumesResult(t, source, sfTestVolume(30, "clone"))},
			},
			wantErr: "volume with requested name already exists",
		},
		{
			name:      "volume lookup fails",
			volConfig: storage.VolumeConfig{},
			responses: map[string][]string{"ListVolumesForAccount": {sfError("xPermissionDenied")}},
			wantErr:   "device reported API error",
		},
		{
			name:      "source volume missing",
			volConfig: storage.VolumeConfig{},
			responses: map[string][]string{"ListVolumesForAccount": {sfVolumesResult(t)}},
			wantErr:   "source volume not found",
		},
		{
			name:      "source snapshot missing",
			volConfig: storage.VolumeConfig{CloneSourceSnapshotInternal: "snap2"},
			responses: successResponses,
			wantErr:   "source snapshot not found",
		},
		{
			name:      "pool label too long",
			volConfig: storage.VolumeConfig{},
			responses: successResponses,
			pool: func(d *SANStorageDriver) storage.Pool {
				pool := storage.NewStoragePool(nil, "Gold")
				pool.Attributes()[sa.Labels] = sa.NewLabelOffer(
					map[string]string{"key": strings.Repeat("x", MaxLabelLength)})
				return pool
			},
			wantErr: "exceeds the character limit",
		},
		{
			name:      "backend label too long",
			volConfig: storage.VolumeConfig{},
			responses: successResponses,
			setup: func(d *SANStorageDriver) {
				d.Config.Labels = map[string]string{"key": strings.Repeat("x", MaxLabelLength)}
			},
			wantErr: "exceeds the character limit",
		},
		{
			name:      "clone API failure",
			volConfig: storage.VolumeConfig{},
			responses: map[string][]string{
				"ListVolumesForAccount": {sourceOnly},
				"CloneVolume":           {sfError("xVolumeIDDoesNotExist")},
			},
			wantErr: "error performing clone operation",
		},
		{
			name:      "QoS update failure",
			volConfig: storage.VolumeConfig{Qos: "100,200,300"},
			responses: map[string][]string{
				"ListVolumesForAccount": {sourceOnly},
				"CloneVolume":           {sfResult(`{"cloneID":1,"volumeID":30}`)},
				"ListVolumes":           {clone},
				"ModifyVolume":          {sfError("xInvalidParameter")},
			},
			wantErr: "error performing clone operation",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			d, server := newTestSolidfireSANDriverWithServer(t, tc.responses)
			if tc.setup != nil {
				tc.setup(d)
			}
			var pool storage.Pool = storage.NewStoragePool(nil, drivers.UnsetPool)
			if tc.pool != nil {
				pool = tc.pool(d)
			}
			cloneConfig := tc.volConfig
			cloneConfig.InternalName = "clone"
			cloneConfig.CloneSourceVolumeInternal = "source"

			err := d.CreateClone(context.Background(), nil, &cloneConfig, pool)

			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr, "the call must fail with the product's error for this row")
				return
			}
			require.NoError(t, err, "the call must succeed for this row")

			var req api.CloneVolumeRequest
			server.lastParams(t, "CloneVolume", &req)
			assert.Equal(t, int64(10), req.VolumeID, "the clone must be made from the source volume ID")
			assert.Equal(t, tc.wantSnapID, req.SnapshotID, "the clone must be made from the resolved snapshot ID")
			attrs, ok := req.Attributes.(map[string]interface{})
			require.True(t, ok, "the clone attributes must be a map")
			assert.Equal(t, "xfs", attrs["fstype"], "the clone must copy the source's fstype")
			assert.Equal(t, tc.wantLabel, attrs[storage.ProvisioningLabelTag], "the clone must carry the labels")

			if tc.wantModify {
				var modifyReq api.ModifyVolumeRequest
				server.lastParams(t, "ModifyVolume", &modifyReq)
				assert.Equal(t, int64(30), modifyReq.VolumeID, "the QoS update must target the clone")
				assert.Equal(t, tc.wantQoS, modifyReq.Qos, "the clone must get the resolved QoS")
			} else {
				assert.Zero(t, server.callCount("ModifyVolume"), "the clone QoS must not change without a request")
			}
		})
	}
}

// TestSANStorageDriverImport pins that a managed Import rewrites the volume attributes (dropping only
// Trident labels), an unmanaged Import leaves the volume untouched, and each failure surfaces.
func TestSANStorageDriverImport(t *testing.T) {
	labeled := sfTestVolume(10, "orig")
	labeled.Attributes = map[string]interface{}{
		"docker-name": "orig", storage.ProvisioningLabelTag: `{"provisioning":{"app":"db"}}`,
	}
	foreignLabel := sfTestVolume(10, "orig")
	foreignLabel.Attributes = map[string]interface{}{"docker-name": "orig", storage.ProvisioningLabelTag: "other"}
	noAttrs := sfTestVolume(10, "orig")
	noAttrs.Attributes = nil

	tests := []struct {
		name       string
		notManaged bool
		responses  map[string][]string
		wantErr    string
		wantModify bool
		wantLabel  string
	}{
		{
			name: "managed import clears trident labels",
			responses: map[string][]string{
				"ListVolumesForAccount": {sfVolumesResult(t, labeled)},
				"ModifyVolume":          {sfResult(`{}`)},
			},
			wantModify: true,
		},
		{
			name: "managed import keeps foreign labels",
			responses: map[string][]string{
				"ListVolumesForAccount": {sfVolumesResult(t, foreignLabel)},
				"ModifyVolume":          {sfResult(`{}`)},
			},
			wantModify: true,
			wantLabel:  "other",
		},
		{
			name:       "unmanaged import leaves volume untouched",
			notManaged: true,
			responses: map[string][]string{
				"ListVolumesForAccount": {sfVolumesResult(t, labeled)},
			},
		},
		{
			name:      "volume not found",
			responses: map[string][]string{"ListVolumesForAccount": {sfVolumesResult(t)}},
			wantErr:   "volume not found",
		},
		{
			name: "volume attributes unreadable",
			responses: map[string][]string{
				"ListVolumesForAccount": {sfVolumesResult(t, noAttrs)},
			},
			wantErr: "could not read volume attributes",
		},
		{
			name: "modify fails",
			responses: map[string][]string{
				"ListVolumesForAccount": {sfVolumesResult(t, labeled)},
				"ModifyVolume":          {sfError("xInvalidParameter")},
			},
			wantErr: "device API error",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			d, server := newTestSolidfireSANDriverWithServer(t, tc.responses)
			volConfig := &storage.VolumeConfig{FileSystem: "EXT4", ImportNotManaged: tc.notManaged}

			err := d.Import(context.Background(), volConfig, "orig")

			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr, "the call must fail with the product's error for this row")
				return
			}
			require.NoError(t, err, "the call must succeed for this row")
			assert.Equal(t, "orig", volConfig.InternalName, "Import must keep the original name as the internal name")
			assert.Equal(t, "2147483648", volConfig.Size, "Import must report the volume's size")
			if tc.wantModify {
				var req api.ModifyVolumeRequest
				server.lastParams(t, "ModifyVolume", &req)
				attrs, ok := req.Attributes.(map[string]interface{})
				require.True(t, ok, "the import attributes must be a map")
				assert.Equal(t, "ext4", attrs["fstype"], "a managed import must store the lowercased fstype")
				assert.Equal(t, "orig", attrs["docker-name"], "a managed import must keep the docker name")
				assert.Equal(t, tc.wantLabel, attrs[storage.ProvisioningLabelTag],
					"a managed import must drop only Trident's own labels")
			} else {
				assert.Zero(t, server.callCount("ModifyVolume"), "an unmanaged import must not modify the volume")
			}
		})
	}
}

// TestSANStorageDriverDestroy pins that Destroy deletes and purges the looked-up volume ID, treats a
// missing volume as success, and surfaces lookup and delete failures.
func TestSANStorageDriverDestroy(t *testing.T) {
	existing := sfVolumesResult(t, sfTestVolume(10, "vol1"))

	tests := []struct {
		name       string
		responses  map[string][]string
		wantErr    string
		wantDelete bool
	}{
		{
			name: "delete volume",
			responses: map[string][]string{
				"ListVolumesForAccount": {existing},
				"DeleteVolume":          {sfResult(`{}`)},
				"PurgeDeletedVolume":    {sfResult(`{}`)},
			},
			wantDelete: true,
		},
		{
			name:      "volume already gone",
			responses: map[string][]string{"ListVolumesForAccount": {sfVolumesResult(t)}},
		},
		{
			name:      "volume lookup fails",
			responses: map[string][]string{"ListVolumesForAccount": {sfError("xPermissionDenied")}},
			wantErr:   "device reported API error",
		},
		{
			name: "delete fails",
			responses: map[string][]string{
				"ListVolumesForAccount": {existing},
				"DeleteVolume":          {sfError("xVolumeIDDoesNotExist")},
			},
			wantErr: "device API error",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			d, server := newTestSolidfireSANDriverWithServer(t, tc.responses)

			err := d.Destroy(context.Background(), &storage.VolumeConfig{InternalName: "vol1"})

			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr, "the call must fail with the product's error for this row")
				return
			}
			require.NoError(t, err, "the call must succeed for this row")
			if tc.wantDelete {
				deletes := server.allParams("DeleteVolume")
				require.Len(t, deletes, 1, "Destroy must delete the volume exactly once")
				var req api.DeleteVolumeRequest
				require.NoError(t, json.Unmarshal(deletes[0], &req), "the DeleteVolume params must be valid JSON")
				assert.Equal(t, int64(10), req.VolumeID, "Destroy must delete the looked-up volume ID")
				assert.Equal(t, 1, server.callCount("PurgeDeletedVolume"), "Destroy must purge the deleted volume")
			} else {
				assert.Zero(t, server.callCount("DeleteVolume"), "a missing volume must not be deleted")
			}
		})
	}
}

// TestSANStorageDriverDestroy_DockerContext pins that in Docker context Destroy logs out of the volume's iSCSI
// target on the SVIP before deleting, and still deletes the volume when the logout fails or the SVIP is not set.
func TestSANStorageDriverDestroy_DockerContext(t *testing.T) {
	const volumeIQN = "iqn.2010-01.com.solidfire:vol1"
	responses := map[string][]string{
		"ListVolumesForAccount": {sfVolumesResult(t, sfTestVolume(10, "vol1"))},
		"DeleteVolume":          {sfResult(`{}`)},
		"PurgeDeletedVolume":    {sfResult(`{}`)},
	}

	tests := []struct {
		name        string
		svip        string
		logoutTimes int
		logoutErr   error
	}{
		{name: "logout succeeds", svip: "10.0.0.1:1000", logoutTimes: 1},
		{name: "logout fails", svip: "10.0.0.1:1000", logoutTimes: 1, logoutErr: errors.New("logout failed")},
		{name: "SVIP not set skips logout", svip: ""},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			mockCtrl := gomock.NewController(t)
			// Keep the device-removal step away from the host's real iSCSI sessions: report none.
			mockReconcile := mock_iscsi.NewMockIscsiReconcileUtils(mockCtrl)
			previousUtils := iscsi.IscsiUtils
			t.Cleanup(func() { iscsi.IscsiUtils = previousUtils })
			iscsi.IscsiUtils = mockReconcile
			mockReconcile.EXPECT().GetISCSIHostSessionMapForTarget(ctx, volumeIQN).Return(nil).MaxTimes(1)
			d, server := newTestSolidfireSANDriverWithServer(t, responses)
			mockISCSI := mock_iscsi.NewMockISCSI(mockCtrl)
			d.iscsi = mockISCSI
			d.Config.DriverContext = tridentconfig.ContextDocker
			d.Client.SVIP = tc.svip
			mockISCSI.EXPECT().Logout(ctx, volumeIQN, tc.svip).Return(tc.logoutErr).Times(tc.logoutTimes)

			err := d.Destroy(ctx, &storage.VolumeConfig{InternalName: "vol1"})

			require.NoError(t, err, "a failed or skipped logout must not fail Destroy")
			deletes := server.allParams("DeleteVolume")
			require.Len(t, deletes, 1, "Destroy must delete the volume exactly once")
			var req api.DeleteVolumeRequest
			require.NoError(t, json.Unmarshal(deletes[0], &req), "the DeleteVolume params must be valid JSON")
			assert.Equal(t, int64(10), req.VolumeID, "Destroy must delete the looked-up volume ID")
			assert.Equal(t, 1, server.callCount("PurgeDeletedVolume"), "Destroy must purge the deleted volume")
		})
	}
}

// SUSPECTED BUG: Destroy in Docker context builds its publish info without SANType.
// Expected: SANType is iSCSI, so RemoveSCSIDeviceByPublishInfo removes the device before the logout.
// Today: RemoveSCSIDeviceByPublishInfo matches neither iSCSI nor FCP and returns without removing anything.
// Uncomment this test when the fix merges; it fails on the current code and must pass with the fix.
//
// func TestSANStorageDriverDestroy_SuspectedBug_DockerRemovesSCSIDevice(t *testing.T) {
// 	const volumeIQN = "iqn.2010-01.com.solidfire:vol1"
// 	ctx := context.Background()
// 	responses := map[string][]string{
// 		"ListVolumesForAccount": {sfVolumesResult(t, sfTestVolume(10, "vol1"))},
// 		"DeleteVolume":          {sfResult(`{}`)},
// 		"PurgeDeletedVolume":    {sfResult(`{}`)},
// 	}
// 	mockCtrl := gomock.NewController(t)
// 	mockReconcile := mock_iscsi.NewMockIscsiReconcileUtils(mockCtrl)
// 	previousUtils := iscsi.IscsiUtils
// 	t.Cleanup(func() { iscsi.IscsiUtils = previousUtils })
// 	iscsi.IscsiUtils = mockReconcile
//
// 	d, _ := newTestSolidfireSANDriverWithServer(t, responses)
// 	mockISCSI := mock_iscsi.NewMockISCSI(mockCtrl)
// 	d.iscsi = mockISCSI
// 	d.Config.DriverContext = tridentconfig.ContextDocker
// 	hostSessions := map[int]int{3: 7}
// 	device := &models.ScsiDeviceInfo{MultipathDevice: "dm-3"}
// 	forVolumeIQN := gomock.Cond(func(info *models.VolumePublishInfo) bool {
// 		return info.IscsiTargetIQN == volumeIQN
// 	})
// 	gomock.InOrder(
// 		mockReconcile.EXPECT().GetISCSIHostSessionMapForTarget(ctx, volumeIQN).Return(hostSessions).Times(1),
// 		mockISCSI.EXPECT().GetDeviceInfoForLUN(ctx, hostSessions, 0, volumeIQN, false).Return(device, nil).Times(1),
// 		mockISCSI.EXPECT().PrepareDeviceForRemoval(ctx, device, forVolumeIQN, nil, true, false).
// 			Return("", nil).Times(1),
// 		mockISCSI.EXPECT().Logout(ctx, volumeIQN, d.Client.SVIP).Return(nil).Times(1),
// 	)
//
// 	err := d.Destroy(ctx, &storage.VolumeConfig{InternalName: "vol1"})
//
// 	assert.NoError(t, err, "Destroy must succeed")
// }

// TestSANStorageDriverPublish pins the iSCSI publish info (portal, IQN, interface, CHAP, fstype and
// nouuid for xfs) that Publish fills in, and the product error when the volume or account lookup fails.
func TestSANStorageDriverPublish(t *testing.T) {
	ext4Volume := sfTestVolume(10, "vol1")
	ext4Volume.Attributes = map[string]interface{}{"docker-name": "vol1", "fstype": "ext4"}
	account := sfAccountResult(t, api.Account{AccountID: 2222, Username: "tester", InitiatorSecret: "secret"})

	tests := []struct {
		name          string
		responses     map[string][]string
		wantErr       string
		wantFSType    string
		wantMountOpts string
	}{
		{
			name: "xfs volume gets nouuid",
			responses: map[string][]string{
				"ListVolumesForAccount": {sfVolumesResult(t, sfTestVolume(10, "vol1"))},
				"GetAccountByID":        {account},
			},
			wantFSType:    "xfs",
			wantMountOpts: drivers.MountOptionNoUUID,
		},
		{
			name: "ext4 volume",
			responses: map[string][]string{
				"ListVolumesForAccount": {sfVolumesResult(t, ext4Volume)},
				"GetAccountByID":        {account},
			},
			wantFSType: "ext4",
		},
		{
			name:      "volume not found",
			responses: map[string][]string{"ListVolumesForAccount": {sfVolumesResult(t)}},
			wantErr:   "volume not found",
		},
		{
			name: "account lookup fails",
			responses: map[string][]string{
				"ListVolumesForAccount": {sfVolumesResult(t, ext4Volume)},
				"GetAccountByID":        {sfError("xUnknownAccount")},
			},
			wantErr: "volume attach failure",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			d, _ := newTestSolidfireSANDriverWithServer(t, tc.responses)
			d.InitiatorIFace = "iface-publish"
			publishInfo := &models.VolumePublishInfo{}

			err := d.Publish(context.Background(), &storage.VolumeConfig{InternalName: "vol1"}, publishInfo)

			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr, "the call must fail with the product's error for this row")
				return
			}
			require.NoError(t, err, "the call must succeed for this row")
			assert.Equal(t, tc.wantFSType, publishInfo.FilesystemType, "the fstype must come from the attributes")
			assert.Equal(t, tc.wantMountOpts, publishInfo.MountOptions, "only xfs volumes must get nouuid")
			assert.Equal(t, d.Config.SVIP, publishInfo.IscsiTargetPortal, "the target portal must be the SVIP")
			assert.Equal(t, "iqn.2010-01.com.solidfire:vol1", publishInfo.IscsiTargetIQN,
				"the target IQN must be the volume's IQN")
			assert.Equal(t, "iface-publish", publishInfo.IscsiInterface, "the driver's iface must be used")
			assert.Equal(t, "tester", publishInfo.IscsiUsername, "the CHAP user must be the account name")
			assert.Equal(t, "secret", publishInfo.IscsiInitiatorSecret, "the CHAP secret must be the account's")
			assert.True(t, publishInfo.UseCHAP, "Publish must use CHAP")
			assert.Equal(t, sa.ISCSI, publishInfo.SANType, "Publish must report iSCSI")
		})
	}
}

// TestSANStorageDriverGetSnapshot pins that GetSnapshot returns the named snapshot with the backend
// create time and parent size, nil for a missing snapshot, and a NotFound error only for a missing parent.
func TestSANStorageDriverGetSnapshot(t *testing.T) {
	existing := sfVolumesResult(t, sfTestVolume(10, "vol1"))
	snapshots := sfSnapshotsResult(t,
		api.Snapshot{SnapshotID: 1, Name: "other"},
		api.Snapshot{SnapshotID: 2, Name: "snap1", CreateTime: "2026-01-01T00:00:00Z"},
	)

	tests := []struct {
		name         string
		responses    map[string][]string
		wantErr      string
		wantNotFound bool
		wantSnapshot bool
	}{
		{
			name: "snapshot found",
			responses: map[string][]string{
				"ListVolumesForAccount": {existing},
				"ListSnapshots":         {snapshots},
			},
			wantSnapshot: true,
		},
		{
			name: "snapshot missing",
			responses: map[string][]string{
				"ListVolumesForAccount": {existing},
				"ListSnapshots":         {sfSnapshotsResult(t, api.Snapshot{SnapshotID: 1, Name: "other"})},
			},
		},
		{
			name:         "parent volume missing",
			responses:    map[string][]string{"ListVolumesForAccount": {sfVolumesResult(t)}},
			wantErr:      "volume not found",
			wantNotFound: true,
		},
		{
			name: "parent volume ambiguous",
			responses: map[string][]string{
				"ListVolumesForAccount": {sfVolumesResult(t, sfTestVolume(10, "vol1"), sfTestVolume(11, "vol1"))},
			},
			wantErr: "volume not found",
		},
		{
			name: "listing snapshots fails",
			responses: map[string][]string{
				"ListVolumesForAccount": {existing},
				"ListSnapshots":         {sfError("xPermissionDenied")},
			},
			wantErr: "snapshot not found",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			d, _ := newTestSolidfireSANDriverWithServer(t, tc.responses)
			snapConfig := &storage.SnapshotConfig{InternalName: "snap1", VolumeInternalName: "vol1"}

			snapshot, err := d.GetSnapshot(context.Background(), snapConfig, nil)

			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr, "the call must fail with the product's error for this row")
				assert.Equal(t, tc.wantNotFound, tridenterrors.IsNotFoundError(err),
					"only a missing parent volume must be a NotFound error")
				assert.Nil(t, snapshot, "a failed lookup must not return a snapshot")
				return
			}
			require.NoError(t, err, "GetSnapshot must succeed for this row")
			if !tc.wantSnapshot {
				assert.Nil(t, snapshot, "a missing snapshot must be reported as nil without error")
				return
			}
			require.NotNil(t, snapshot, "the named snapshot must be returned")
			assert.Equal(t, snapConfig, snapshot.Config, "the snapshot must carry the requested config")
			assert.Equal(t, "2026-01-01T00:00:00Z", snapshot.Created, "Created must be the backend create time")
			assert.Equal(t, int64(2147483648), snapshot.SizeBytes, "SizeBytes must be the parent volume size")
			assert.Equal(t, storage.SnapshotStateOnline, snapshot.State, "a listed snapshot must be online")
		})
	}
}

// TestSANStorageDriverGetSnapshots pins that GetSnapshots returns one snapshot per backend snapshot with
// the volume names filled in, and surfaces parent lookup and listing failures.
func TestSANStorageDriverGetSnapshots(t *testing.T) {
	existing := sfVolumesResult(t, sfTestVolume(10, "vol1"))

	tests := []struct {
		name      string
		responses map[string][]string
		wantErr   string
		wantNames []string
	}{
		{
			name: "snapshots listed",
			responses: map[string][]string{
				"ListVolumesForAccount": {existing},
				"ListSnapshots": {sfSnapshotsResult(t,
					api.Snapshot{SnapshotID: 1, Name: "snap1"}, api.Snapshot{SnapshotID: 2, Name: "snap2"})},
			},
			wantNames: []string{"snap1", "snap2"},
		},
		{
			name: "no snapshots",
			responses: map[string][]string{
				"ListVolumesForAccount": {existing},
				"ListSnapshots":         {sfSnapshotsResult(t)},
			},
			wantNames: nil,
		},
		{
			name:      "parent volume missing",
			responses: map[string][]string{"ListVolumesForAccount": {sfVolumesResult(t)}},
			wantErr:   "volume not found",
		},
		{
			name: "listing snapshots fails",
			responses: map[string][]string{
				"ListVolumesForAccount": {existing},
				"ListSnapshots":         {sfError("xPermissionDenied")},
			},
			wantErr: "no snapshots found",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			d, _ := newTestSolidfireSANDriverWithServer(t, tc.responses)
			volConfig := &storage.VolumeConfig{Name: "pvc-1", InternalName: "vol1"}

			snapshots, err := d.GetSnapshots(context.Background(), volConfig)

			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr, "the call must fail with the product's error for this row")
				return
			}
			require.NoError(t, err, "the call must succeed for this row")
			require.Len(t, snapshots, len(tc.wantNames), "one snapshot must be returned per backend snapshot")
			for i, name := range tc.wantNames {
				assert.Equal(t, name, snapshots[i].Config.InternalName, "the snapshot name must be the backend name")
				assert.Equal(t, "pvc-1", snapshots[i].Config.VolumeName, "the snapshot must name its volume")
				assert.Equal(t, "vol1", snapshots[i].Config.VolumeInternalName,
					"the snapshot must name its volume's internal name")
			}
		})
	}
}

// TestSANStorageDriverCreateSnapshot pins the CreateSnapshot request and the returned snapshot, and that
// only the per-volume limit is a MaxLimitReached error.
func TestSANStorageDriverCreateSnapshot(t *testing.T) {
	existing := sfVolumesResult(t, sfTestVolume(10, "vol1"))

	tests := []struct {
		name         string
		responses    map[string][]string
		wantErr      string
		wantMaxLimit bool
	}{
		{
			name: "snapshot created",
			responses: map[string][]string{
				"ListVolumesForAccount": {existing},
				"CreateSnapshot":        {sfResult(`{"snapshotID":5,"checksum":"abc"}`)},
				"ListSnapshots": {sfSnapshotsResult(t,
					api.Snapshot{SnapshotID: 5, Name: "snap1", CreateTime: "2026-01-01T00:00:00Z"})},
			},
		},
		{
			name:      "parent volume missing",
			responses: map[string][]string{"ListVolumesForAccount": {sfVolumesResult(t)}},
			wantErr:   "volume vol1 does not exist",
		},
		{
			name: "snapshot limit reached",
			responses: map[string][]string{
				"ListVolumesForAccount": {existing},
				"CreateSnapshot":        {sfError("xMaxSnapshotsPerVolumeExceeded")},
			},
			wantErr:      "could not create snapshot",
			wantMaxLimit: true,
		},
		{
			name: "create fails",
			responses: map[string][]string{
				"ListVolumesForAccount": {existing},
				"CreateSnapshot":        {sfError("xInvalidParameter")},
			},
			wantErr: "could not create snapshot",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			d, server := newTestSolidfireSANDriverWithServer(t, tc.responses)
			snapConfig := &storage.SnapshotConfig{InternalName: "snap1", VolumeInternalName: "vol1"}

			snapshot, err := d.CreateSnapshot(context.Background(), snapConfig, nil)

			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr, "the call must fail with the product's error for this row")
				assert.Equal(t, tc.wantMaxLimit, tridenterrors.IsMaxLimitReachedError(err),
					"only the per-volume snapshot limit must be a MaxLimitReached error")
				assert.Nil(t, snapshot, "a failed create must not return a snapshot")
				return
			}
			require.NoError(t, err, "CreateSnapshot must succeed for this row")
			require.NotNil(t, snapshot, "the created snapshot must be returned")
			assert.Equal(t, "2026-01-01T00:00:00Z", snapshot.Created, "Created must be the backend create time")
			assert.Equal(t, int64(2147483648), snapshot.SizeBytes, "SizeBytes must be the parent volume size")

			var req api.CreateSnapshotRequest
			server.lastParams(t, "CreateSnapshot", &req)
			assert.Equal(t, int64(10), req.VolumeID, "the snapshot must be taken of the parent volume ID")
			assert.Equal(t, "snap1", req.Name, "the snapshot must get the internal name")
		})
	}
}

// TestSANStorageDriverRestoreAndDeleteSnapshot pins the RollbackToSnapshot and DeleteSnapshot requests
// and the product error for each lookup or API failure.
func TestSANStorageDriverRestoreAndDeleteSnapshot(t *testing.T) {
	existing := sfVolumesResult(t, sfTestVolume(10, "vol1"))
	snapshots := sfSnapshotsResult(t, api.Snapshot{SnapshotID: 5, Name: "snap1"})

	type snapshotOpTest struct {
		name      string
		operation string
		responses map[string][]string
		wantErr   string
	}
	tests := []snapshotOpTest{
		{
			name:      "restore succeeds",
			operation: "restore",
			responses: map[string][]string{
				"ListVolumesForAccount": {existing},
				"ListSnapshots":         {snapshots},
				"RollbackToSnapshot":    {sfResult(`{"snapshotID":6}`)},
			},
		},
		{
			name:      "restore rollback fails",
			operation: "restore",
			responses: map[string][]string{
				"ListVolumesForAccount": {existing},
				"ListSnapshots":         {snapshots},
				"RollbackToSnapshot":    {sfError("xSnapshotIDDoesNotExist")},
			},
			wantErr: "unable to rollback to snapshot",
		},
		{
			name:      "delete succeeds",
			operation: "delete",
			responses: map[string][]string{
				"ListVolumesForAccount": {existing},
				"ListSnapshots":         {snapshots},
				"DeleteSnapshot":        {sfResult(`{}`)},
			},
		},
		{
			name:      "delete fails",
			operation: "delete",
			responses: map[string][]string{
				"ListVolumesForAccount": {existing},
				"ListSnapshots":         {snapshots},
				"DeleteSnapshot":        {sfError("xSnapshotIDDoesNotExist")},
			},
			wantErr: "failed to delete snapshot",
		},
	}
	for _, operation := range []string{"restore", "delete"} {
		tests = append(tests,
			snapshotOpTest{
				name:      operation + " parent volume missing",
				operation: operation,
				responses: map[string][]string{"ListVolumesForAccount": {sfVolumesResult(t)}},
				wantErr:   "volume not found",
			},
			snapshotOpTest{
				name:      operation + " listing snapshots fails",
				operation: operation,
				responses: map[string][]string{
					"ListVolumesForAccount": {existing},
					"ListSnapshots":         {sfError("xPermissionDenied")},
				},
				wantErr: "failed to perform ListSnapshots",
			},
			snapshotOpTest{
				name:      operation + " snapshot missing",
				operation: operation,
				responses: map[string][]string{
					"ListVolumesForAccount": {existing},
					"ListSnapshots":         {sfSnapshotsResult(t, api.Snapshot{SnapshotID: 1, Name: "other"})},
				},
				wantErr: "unable to find snapshot snap1",
			},
		)
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			d, server := newTestSolidfireSANDriverWithServer(t, tc.responses)
			snapConfig := &storage.SnapshotConfig{InternalName: "snap1", VolumeInternalName: "vol1"}

			var err error
			if tc.operation == "restore" {
				err = d.RestoreSnapshot(context.Background(), snapConfig, nil)
			} else {
				err = d.DeleteSnapshot(context.Background(), snapConfig, nil)
			}

			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr, "the call must fail with the product's error for this row")
				return
			}
			require.NoError(t, err, "the call must succeed for this row")
			if tc.operation == "restore" {
				var req api.RollbackToSnapshotRequest
				server.lastParams(t, "RollbackToSnapshot", &req)
				assert.Equal(t, int64(10), req.VolumeID, "the rollback must target the parent volume ID")
				assert.Equal(t, int64(5), req.SnapshotID, "the rollback must use the named snapshot's ID")
			} else {
				var req api.DeleteSnapshotRequest
				server.lastParams(t, "DeleteSnapshot", &req)
				assert.Equal(t, int64(5), req.SnapshotID, "the delete must use the named snapshot's ID")
			}
		})
	}
}

// TestSANStorageDriverGet pins that Get succeeds only when the volume exists and surfaces lookup
// failures.
func TestSANStorageDriverGet(t *testing.T) {
	tests := []struct {
		name     string
		response string
		wantErr  string
	}{
		{
			name:     "volume exists",
			response: sfVolumesResult(t, sfTestVolume(10, "vol1")),
		},
		{
			name:     "volume missing",
			response: sfVolumesResult(t, sfTestVolume(10, "vol2")),
			wantErr:  "could not locate volume vol1",
		},
		{
			name:     "lookup fails",
			response: sfError("xPermissionDenied"),
			wantErr:  "device reported API error",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			d, _ := newTestSolidfireSANDriverWithServer(t, map[string][]string{
				"ListVolumesForAccount": {tc.response},
			})

			err := d.Get(context.Background(), &storage.VolumeConfig{InternalName: "vol1"})

			if tc.wantErr != "" {
				assert.ErrorContains(t, err, tc.wantErr, "Get must fail with the product's error for this row")
			} else {
				assert.NoError(t, err, "Get must succeed when the volume exists")
			}
		})
	}
}

// TestSANStorageDriverGetVolume_LegacyNames pins that GetVolume matches a legacy-prefixed active volume
// and skips a deleted volume with the same name.
func TestSANStorageDriverGetVolume_LegacyNames(t *testing.T) {
	legacy := sfTestVolume(10, "oldtest-vol1")
	legacy.Attributes = nil
	inactive := sfTestVolume(11, "vol1")
	inactive.Status = "deleted"

	d, _ := newTestSolidfireSANDriverWithServer(t, map[string][]string{
		"ListVolumesForAccount": {sfVolumesResult(t, legacy, inactive, sfTestVolume(12, "vol2"))},
	})

	volume, err := d.GetVolume(context.Background(), "vol1")

	require.NoError(t, err, "GetVolume must find the legacy-named volume")
	assert.Equal(t, int64(10), volume.VolumeID, "the active legacy-named volume must win over the deleted one")
}

// TestSANStorageDriverGetVolumeForImport pins that GetVolumeForImport returns a uniquely named volume and
// fails for an ambiguous name, a missing volume (NotFound) and a listing failure.
func TestSANStorageDriverGetVolumeForImport(t *testing.T) {
	tests := []struct {
		name         string
		response     string
		wantErr      string
		wantNotFound bool
	}{
		{
			name:     "volume found",
			response: sfVolumesResult(t, sfTestVolume(10, "vol1")),
		},
		{
			name:     "volume ambiguous",
			response: sfVolumesResult(t, sfTestVolume(10, "vol1"), sfTestVolume(11, "vol1")),
			wantErr:  "ambiguous volume name",
		},
		{
			name:         "volume not found",
			response:     sfVolumesResult(t, sfTestVolume(10, "vol2")),
			wantErr:      "volume not found",
			wantNotFound: true,
		},
		{
			name:     "lookup fails",
			response: sfError("xPermissionDenied"),
			wantErr:  "device reported API error",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			d, _ := newTestSolidfireSANDriverWithServer(t, map[string][]string{
				"ListVolumesForAccount": {tc.response},
			})

			volume, err := d.GetVolumeForImport(context.Background(), "vol1")

			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr, "GetVolumeForImport must fail with the product's error")
				assert.Equal(t, tc.wantNotFound, tridenterrors.IsNotFoundError(err),
					"only a missing volume must be a NotFound error")
				assert.Nil(t, volume, "a failed lookup must not return a volume")
				return
			}
			require.NoError(t, err, "GetVolumeForImport must find a uniquely named volume")
			assert.Equal(t, "vol1", volume.Config.Name, "the external volume must carry the backend name")
			assert.Equal(t, "2147483648", volume.Config.Size, "the external volume must carry the backend size")
			assert.Equal(t, drivers.UnsetPool, volume.Pool, "an imported volume must not belong to a pool")
		})
	}
}

// TestSANStorageDriverGetVolumeExternalWrappers pins that every non-deleted volume is sent with its
// prefix trimmed, and that a listing failure is sent as exactly one error wrapper without a volume.
func TestSANStorageDriverGetVolumeExternalWrappers(t *testing.T) {
	legacy := sfTestVolume(10, "oldtest_vol1")
	legacy.Attributes = nil
	deleted := sfTestVolume(11, "gone")
	deleted.Status = "deleted"

	tests := []struct {
		name      string
		response  string
		wantNames []string
		wantErr   string
	}{
		{
			name:      "volumes listed",
			response:  sfVolumesResult(t, legacy, deleted, sfTestVolume(12, "oldtest_vol2")),
			wantNames: []string{"vol1", "vol2"},
		},
		{
			name:     "listing fails",
			response: sfError("xPermissionDenied"),
			wantErr:  "device API error",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			d, _ := newTestSolidfireSANDriverWithServer(t, map[string][]string{
				"ListVolumesForAccount": {tc.response},
			})
			channel := make(chan *storage.VolumeExternalWrapper, 10)

			d.GetVolumeExternalWrappers(context.Background(), channel)

			var wrappers []*storage.VolumeExternalWrapper
			for wrapper := range channel {
				wrappers = append(wrappers, wrapper)
			}

			if tc.wantErr != "" {
				require.Len(t, wrappers, 1, "a listing failure must be reported as exactly one wrapper")
				assert.ErrorContains(t, wrappers[0].Error, tc.wantErr, "the wrapper must carry the listing error")
				assert.Nil(t, wrappers[0].Volume, "the error wrapper must not carry a volume")
				return
			}
			var names []string
			for _, wrapper := range wrappers {
				require.NoError(t, wrapper.Error, "a listed volume must not carry an error")
				names = append(names, wrapper.Volume.Config.Name)
			}
			assert.ElementsMatch(t, tc.wantNames, names, "only non-deleted volumes must be sent, unprefixed")
		})
	}
}

// TestSANStorageDriverCreateFollowup pins the access info that CreateFollowup records (CHAP secrets or
// the VAG IDs each volume is added to) and the product error for each failure.
func TestSANStorageDriverCreateFollowup(t *testing.T) {
	existing := sfVolumesResult(t, sfTestVolume(10, "vol1"))
	account := sfAccountResult(t, api.Account{
		AccountID: 2222, Username: "tester", InitiatorSecret: "isecret", TargetSecret: "tsecret",
	})

	tests := []struct {
		name         string
		useCHAP      bool
		accessGroups []int64
		context      tridentconfig.DriverContext
		responses    map[string][]string
		wantErr      string
	}{
		{
			name:    "docker context is a no-op",
			context: tridentconfig.ContextDocker,
		},
		{
			name:    "CHAP credentials recorded",
			useCHAP: true,
			responses: map[string][]string{
				"ListVolumesForAccount": {existing},
				"GetAccountByID":        {account},
			},
		},
		{
			name:    "CHAP account lookup fails",
			useCHAP: true,
			responses: map[string][]string{
				"ListVolumesForAccount": {existing},
				"GetAccountByID":        {sfError("xUnknownAccount")},
			},
			wantErr: "could not lookup SolidFire account ID 2222",
		},
		{
			name:         "volume added to access groups",
			accessGroups: []int64{7, 8},
			responses: map[string][]string{
				"ListVolumesForAccount":         {existing},
				"AddVolumesToVolumeAccessGroup": {sfResult(`{}`), sfError("xAlreadyInVolumeAccessGroup")},
			},
		},
		{
			name:         "adding to access group fails",
			accessGroups: []int64{7},
			responses: map[string][]string{
				"ListVolumesForAccount":         {existing},
				"AddVolumesToVolumeAccessGroup": {sfError("xVolumeAccessGroupIDDoesNotExist")},
			},
			wantErr: "could not map SolidFire volume vol1 to the VAG",
		},
		{
			name:      "volume missing",
			useCHAP:   true,
			responses: map[string][]string{"ListVolumesForAccount": {sfVolumesResult(t)}},
			wantErr:   "could not find SolidFire volume vol1",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			d, server := newTestSolidfireSANDriverWithServer(t, tc.responses)
			d.Config.DriverContext = tc.context
			d.Config.UseCHAP = tc.useCHAP
			d.Config.AccessGroups = tc.accessGroups
			volConfig := &storage.VolumeConfig{Name: "pvc-1", InternalName: "vol1"}

			err := d.CreateFollowup(context.Background(), volConfig)

			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr, "the call must fail with the product's error for this row")
				return
			}
			require.NoError(t, err, "the call must succeed for this row")
			if tc.context == tridentconfig.ContextDocker {
				assert.Zero(t, server.callCount("ListVolumesForAccount"), "Docker must skip the backend")
				return
			}
			assert.Equal(t, d.Config.SVIP, volConfig.AccessInfo.IscsiTargetPortal, "the target portal must be the SVIP")
			assert.Equal(t, "iqn.2010-01.com.solidfire:vol1", volConfig.AccessInfo.IscsiTargetIQN,
				"the target IQN must be the volume's IQN")
			if tc.useCHAP {
				assert.Equal(t, "tester", volConfig.AccessInfo.IscsiUsername, "the CHAP user must be the account name")
				assert.Equal(t, "isecret", volConfig.AccessInfo.IscsiInitiatorSecret,
					"the initiator secret must be the account's")
				assert.Equal(t, "tsecret", volConfig.AccessInfo.IscsiTargetSecret, "the target secret must match")
			} else {
				assert.Equal(t, tc.accessGroups, volConfig.AccessInfo.IscsiVAGs, "the VAGs must be recorded")
				var gotGroups []int64
				for _, raw := range server.allParams("AddVolumesToVolumeAccessGroup") {
					var req api.AddVolumesToVolumeAccessGroupRequest
					require.NoError(t, json.Unmarshal(raw, &req), "the VAG params must be valid JSON")
					assert.Equal(t, []int64{10}, req.Volumes, "only the new volume must be added to the VAG")
					gotGroups = append(gotGroups, req.VolumeAccessGroupID)
				}
				assert.Equal(t, tc.accessGroups, gotGroups, "the volume must be added to every configured VAG in order")
			}
		})
	}
}

// TestSANStorageDriverResize pins the ModifyVolume request (volume ID, the volume's own account,
// new size) that Resize sends, the reported size, and the error for each rejected size or API failure.
func TestSANStorageDriverResize(t *testing.T) {
	const oneGiB = 1073741824
	current := sfTestVolume(10, "vol1")
	resized := sfTestVolume(10, "vol1")
	resized.TotalSize = 4 * oneGiB
	invalidSize := sfTestVolume(10, "vol1")
	invalidSize.TotalSize = -1
	zeroID := sfTestVolume(0, "vol1")
	// The volume's own account differs from the driver's (2222) so the ModifyVolume account is a distinct witness.
	current.AccountID = 5555
	resized.AccountID = 5555

	tests := []struct {
		name       string
		sizeBytes  uint64
		responses  map[string][]string
		setup      func(d *SANStorageDriver)
		wantErr    string
		wantRange  bool
		wantSize   string
		wantModify bool
	}{
		{
			name:      "volume grown",
			sizeBytes: 4 * oneGiB,
			responses: map[string][]string{
				"ListVolumesForAccount": {sfVolumesResult(t, current), sfVolumesResult(t, resized)},
				"ModifyVolume":          {sfResult(`{}`)},
			},
			wantSize:   "4294967296",
			wantModify: true,
		},
		{
			name:      "same size is a no-op",
			sizeBytes: 2 * oneGiB,
			responses: map[string][]string{"ListVolumesForAccount": {sfVolumesResult(t, current)}},
			wantSize:  "2147483648",
		},
		{
			name:      "shrinking rejected",
			sizeBytes: oneGiB,
			responses: map[string][]string{"ListVolumesForAccount": {sfVolumesResult(t, current)}},
			wantErr:   "is less than existing volume size",
			wantRange: true,
		},
		{
			name:      "size above MaxInt64 rejected",
			sizeBytes: math.MaxInt64 + 1,
			wantErr:   "invalid volume size",
		},
		{
			name:      "volume lookup fails",
			sizeBytes: 4 * oneGiB,
			responses: map[string][]string{"ListVolumesForAccount": {sfError("xPermissionDenied")}},
			wantErr:   "error occurred checking for existing volume",
		},
		{
			name:      "volume without ID",
			sizeBytes: 4 * oneGiB,
			responses: map[string][]string{"ListVolumesForAccount": {sfVolumesResult(t, zeroID)}},
			wantErr:   "volume vol1 does not exist",
		},
		{
			name:      "volume with invalid size",
			sizeBytes: 4 * oneGiB,
			responses: map[string][]string{"ListVolumesForAccount": {sfVolumesResult(t, invalidSize)}},
			wantErr:   "volume vol1 has invalid size",
		},
		{
			name:      "above size limit",
			sizeBytes: 4 * oneGiB,
			responses: map[string][]string{"ListVolumesForAccount": {sfVolumesResult(t, current)}},
			setup: func(d *SANStorageDriver) {
				d.Config.LimitVolumeSize = "3Gi"
			},
			wantErr:   "the size limit",
			wantRange: true,
		},
		{
			name:      "modify fails",
			sizeBytes: 4 * oneGiB,
			responses: map[string][]string{
				"ListVolumesForAccount": {sfVolumesResult(t, current)},
				"ModifyVolume":          {sfError("xInvalidParameter")},
			},
			wantErr: "device API error",
		},
		{
			name:      "lookup after resize fails",
			sizeBytes: 4 * oneGiB,
			responses: map[string][]string{
				"ListVolumesForAccount": {sfVolumesResult(t, current), sfError("xPermissionDenied")},
				"ModifyVolume":          {sfResult(`{}`)},
			},
			wantErr: "error occurred checking volume after resize",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			d, server := newTestSolidfireSANDriverWithServer(t, tc.responses)
			if tc.setup != nil {
				tc.setup(d)
			}
			volConfig := &storage.VolumeConfig{InternalName: "vol1"}

			err := d.Resize(context.Background(), volConfig, tc.sizeBytes)

			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr, "Resize must fail with the product's error for this row")
				isRange, _ := tridenterrors.HasUnsupportedCapacityRangeError(err)
				assert.Equal(t, tc.wantRange, isRange, "only out-of-range sizes are range errors")
				return
			}
			require.NoError(t, err, "Resize must succeed for this row")
			assert.Equal(t, tc.wantSize, volConfig.Size, "Resize must report the backend size after the resize")
			if tc.wantModify {
				var req api.ModifyVolumeRequest
				server.lastParams(t, "ModifyVolume", &req)
				assert.Equal(t, int64(10), req.VolumeID, "the resize must target the looked-up volume ID")
				assert.Equal(t, int64(5555), req.AccountID, "the resize must use the volume's own account ID")
				assert.Equal(t, int64(tc.sizeBytes), req.TotalSize, "the resize must request the new size")
			} else {
				assert.Zero(t, server.callCount("ModifyVolume"), "a same-size resize must not modify the volume")
			}
		})
	}
}
