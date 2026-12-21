// Copyright 2026 NetApp, Inc. All Rights Reserved.

package ontap

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"math/rand"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"go.uber.org/mock/gomock"

	tridentconfig "github.com/netapp/trident/config"
	mock_ontap "github.com/netapp/trident/mocks/mock_storage_drivers/mock_ontap"
	mockapi "github.com/netapp/trident/mocks/mock_storage_drivers/mock_ontap"
	"github.com/netapp/trident/mocks/mock_utils/mock_iscsi"
	"github.com/netapp/trident/pkg/capacity"
	"github.com/netapp/trident/storage"
	sa "github.com/netapp/trident/storage_attribute"
	drivers "github.com/netapp/trident/storage_drivers"
	fakeDriver "github.com/netapp/trident/storage_drivers/fake"
	"github.com/netapp/trident/storage_drivers/ontap/api"
	"github.com/netapp/trident/storage_drivers/ontap/api/azgo"
	"github.com/netapp/trident/storage_drivers/ontap/api/rest/client/networking"
	ontap_storage "github.com/netapp/trident/storage_drivers/ontap/api/rest/client/storage"
	"github.com/netapp/trident/storage_drivers/ontap/api/rest/client/svm"
	"github.com/netapp/trident/storage_drivers/ontap/api/rest/models"
	"github.com/netapp/trident/utils/errors"
	"github.com/netapp/trident/utils/filesystem"
	tridentmodels "github.com/netapp/trident/utils/models"
)

func NewAPIResponse(
	_, _, status, reason, errno string,
) *api.APIResponse {
	return api.NewAPIResponse(status, reason, errno)
}

var (
	APIResponsePassed = NewAPIResponse("client", "version", "passed", "reason", "errno")
	APIResponseFailed = NewAPIResponse("client", "version", "failed", "reason", "errno")
)

func getManagedPool(backend storage.Backend) storage.Pool {
	managedPool := storage.NewStoragePool(nil, managedStoragePoolName)
	managedPool.Attributes()[sa.BackendType] = sa.NewStringOffer("dummyBackend")
	managedPool.Attributes()[sa.Snapshots] = sa.NewBoolOffer(true)
	managedPool.Attributes()[sa.Clones] = sa.NewBoolOffer(true)
	managedPool.Attributes()[sa.Encryption] = sa.NewBoolOffer(false)
	managedPool.Attributes()[sa.Replication] = sa.NewBoolOffer(false)
	managedPool.InternalAttributes()[Aggregates] = ""
	managedPool.InternalAttributes()[SpaceReserve] = "none"
	managedPool.InternalAttributes()[SnapshotPolicy] = "none"
	managedPool.InternalAttributes()[SnapshotReserve] = "10"
	managedPool.InternalAttributes()[Size] = "10000000000"
	managedPool.InternalAttributes()[SplitOnClone] = "false"
	managedPool.InternalAttributes()[SpaceAllocation] = "true"
	managedPool.InternalAttributes()[FileSystemType] = "ext4"
	managedPool.InternalAttributes()[Encryption] = "true"
	managedPool.InternalAttributes()[SnapshotDir] = "true"
	managedPool.InternalAttributes()[UnixPermissions] = "0777"
	managedPool.InternalAttributes()[SecurityStyle] = "unix"
	managedPool.InternalAttributes()[ExportPolicy] = "default"
	managedPool.InternalAttributes()[TieringPolicy] = ""
	managedPool.InternalAttributes()[SkipRecoveryQueue] = "false"
	managedPool.InternalAttributes()[LUKSEncryption] = "false"
	managedPool.InternalAttributes()[BalancedPlacement] = "false"
	managedPool.SetBackend(backend)
	return managedPool
}

func getASAManagedPool(backend storage.Backend) storage.Pool {
	managedPool := getManagedPool(backend)
	delete(managedPool.InternalAttributes(), SnapshotReserve)
	delete(managedPool.InternalAttributes(), SnapshotDir)
	delete(managedPool.InternalAttributes(), UnixPermissions)
	delete(managedPool.InternalAttributes(), SecurityStyle)
	delete(managedPool.InternalAttributes(), ExportPolicy)
	return managedPool
}

func TestApiGetError(t *testing.T) {
	ctx := context.Background()

	var snapListResponseErr error
	assert.Nil(t, snapListResponseErr)

	apiErr := api.GetError(ctx, nil, snapListResponseErr)
	assert.NotNil(t, apiErr)
	assert.Equal(t, "API error: nil response", apiErr.Error())

	apiErr = api.GetError(ctx, APIResponsePassed, nil)
	assert.Nil(t, apiErr)

	apiErr = api.GetError(ctx, APIResponsePassed, nil)
	assert.Nil(t, apiErr)

	apiErr = api.GetError(ctx, APIResponseFailed, nil)
	assert.NotNil(t, apiErr)
	assert.Equal(t, "API error: &{ failed reason errno}", apiErr.Error())
}

func newOntapStorageDriverConfig() *drivers.OntapStorageDriverConfig {
	ontapConfig := &drivers.OntapStorageDriverConfig{
		CommonStorageDriverConfig: &drivers.CommonStorageDriverConfig{
			DebugTraceFlags: map[string]bool{
				"method": true,
				"trace":  true,
				"api":    true,
			},
		},
	}
	return ontapConfig
}

func TestPopulateAndValidateOntapAutosizeConfig(t *testing.T) {
	threshold := func(value int) *int { return &value }

	tests := []struct {
		name                   string
		driverName             string
		autosizeConfig         *drivers.OntapAutosizeConfig
		expectedAutosizeConfig *drivers.OntapAutosizeConfig
		wantErrorMessage       string
	}{
		{
			name:           "Defaults",
			driverName:     tridentconfig.OntapSANStorageDriverName,
			autosizeConfig: &drivers.OntapAutosizeConfig{},
			expectedAutosizeConfig: &drivers.OntapAutosizeConfig{
				Mode:                 DefaultOntapAutosizeMode,
				GrowThresholdPercent: threshold(DefaultOntapAutosizeGrowThresholdPercent),
				MaximumSize:          DefaultOntapAutosizeMaximumSize,
			},
		},
		{
			name:       "Grow",
			driverName: tridentconfig.OntapSANEconomyStorageDriverName,
			autosizeConfig: &drivers.OntapAutosizeConfig{
				Mode:                 "GROW",
				GrowThresholdPercent: threshold(99),
				MaximumSize:          "120%",
			},
			expectedAutosizeConfig: &drivers.OntapAutosizeConfig{
				Mode:                 api.VolumeAutosizeModeGrow,
				GrowThresholdPercent: threshold(99),
				MaximumSize:          "120%",
			},
		},
		{
			name:             "NAS economy unsupported",
			driverName:       tridentconfig.OntapNASQtreeStorageDriverName,
			autosizeConfig:   &drivers.OntapAutosizeConfig{Mode: api.VolumeAutosizeModeGrow},
			wantErrorMessage: "ontapAutosize is not supported by storage driver ontap-nas-economy",
		},
		{
			name:       "Off rejects invalid threshold",
			driverName: tridentconfig.OntapSANStorageDriverName,
			autosizeConfig: &drivers.OntapAutosizeConfig{
				Mode:                 api.VolumeAutosizeModeOff,
				GrowThresholdPercent: threshold(0),
				MaximumSize:          "20%",
			},
			wantErrorMessage: "growThresholdPercent 0",
		},
		{
			name:       "Off rejects invalid maximum",
			driverName: tridentconfig.OntapSANStorageDriverName,
			autosizeConfig: &drivers.OntapAutosizeConfig{
				Mode:                 api.VolumeAutosizeModeOff,
				GrowThresholdPercent: threshold(DefaultOntapAutosizeGrowThresholdPercent),
				MaximumSize:          "invalid",
			},
			wantErrorMessage: "maximumSize",
		},
		{
			name:       "SAN economy off rejects non-percentage maximum",
			driverName: tridentconfig.OntapSANEconomyStorageDriverName,
			autosizeConfig: &drivers.OntapAutosizeConfig{
				Mode:        api.VolumeAutosizeModeOff,
				MaximumSize: "1Gi",
			},
			wantErrorMessage: "storage driver ontap-san-economy requires a percentage value",
		},
		{
			name:             "Invalid mode",
			driverName:       tridentconfig.OntapSANStorageDriverName,
			autosizeConfig:   &drivers.OntapAutosizeConfig{Mode: "grow_shrink"},
			wantErrorMessage: "invalid ontapAutosize mode",
		},
		{
			name:       "Threshold below minimum",
			driverName: tridentconfig.OntapSANStorageDriverName,
			autosizeConfig: &drivers.OntapAutosizeConfig{
				Mode:                 api.VolumeAutosizeModeGrow,
				GrowThresholdPercent: threshold(0),
			},
			wantErrorMessage: "growThresholdPercent 0",
		},
		{
			name:       "Threshold above maximum",
			driverName: tridentconfig.OntapSANStorageDriverName,
			autosizeConfig: &drivers.OntapAutosizeConfig{
				Mode:                 api.VolumeAutosizeModeGrow,
				GrowThresholdPercent: threshold(100),
			},
			wantErrorMessage: "growThresholdPercent 100",
		},
		{
			name:       "Invalid maximum percentage",
			driverName: tridentconfig.OntapSANStorageDriverName,
			autosizeConfig: &drivers.OntapAutosizeConfig{
				Mode:        api.VolumeAutosizeModeGrow,
				MaximumSize: "0%",
			},
			wantErrorMessage: "maximumSize",
		},
		{
			name:       "Maximum percentage overflows uint64",
			driverName: tridentconfig.OntapSANStorageDriverName,
			autosizeConfig: &drivers.OntapAutosizeConfig{
				Mode:        api.VolumeAutosizeModeGrow,
				MaximumSize: "99999999999999999999999%",
			},
			wantErrorMessage: `invalid ontapAutosize maximumSize "99999999999999999999999%": strconv.ParseUint`,
		},
		{
			// Quantity.Value() wraps MaxInt64+1 to a negative int64, which the uint64 conversion rejects.
			name:       "Maximum quantity overflows int64",
			driverName: tridentconfig.OntapSANStorageDriverName,
			autosizeConfig: &drivers.OntapAutosizeConfig{
				Mode:        api.VolumeAutosizeModeGrow,
				MaximumSize: "9223372036854775808",
			},
			wantErrorMessage: "size is out of range",
		},
		{
			name:       "Maximum as Kubernetes quantity",
			driverName: tridentconfig.OntapSANStorageDriverName,
			autosizeConfig: &drivers.OntapAutosizeConfig{
				Mode:        api.VolumeAutosizeModeGrow,
				MaximumSize: "1Gi",
			},
			expectedAutosizeConfig: &drivers.OntapAutosizeConfig{
				Mode:                 api.VolumeAutosizeModeGrow,
				GrowThresholdPercent: threshold(DefaultOntapAutosizeGrowThresholdPercent),
				MaximumSize:          "1Gi",
			},
		},
		{
			name:       "Maximum as fractional Kubernetes quantity",
			driverName: tridentconfig.OntapSANStorageDriverName,
			autosizeConfig: &drivers.OntapAutosizeConfig{
				Mode:        api.VolumeAutosizeModeGrow,
				MaximumSize: "1.5Gi",
			},
			expectedAutosizeConfig: &drivers.OntapAutosizeConfig{
				Mode:                 api.VolumeAutosizeModeGrow,
				GrowThresholdPercent: threshold(DefaultOntapAutosizeGrowThresholdPercent),
				MaximumSize:          "1.5Gi",
			},
		},
		{
			name:       "Maximum as byte integer",
			driverName: tridentconfig.OntapSANStorageDriverName,
			autosizeConfig: &drivers.OntapAutosizeConfig{
				Mode:        api.VolumeAutosizeModeGrow,
				MaximumSize: "1073741824",
			},
			expectedAutosizeConfig: &drivers.OntapAutosizeConfig{
				Mode:                 api.VolumeAutosizeModeGrow,
				GrowThresholdPercent: threshold(DefaultOntapAutosizeGrowThresholdPercent),
				MaximumSize:          "1073741824",
			},
		},
		{
			name:       "SAN economy rejects maximum as Kubernetes quantity",
			driverName: tridentconfig.OntapSANEconomyStorageDriverName,
			autosizeConfig: &drivers.OntapAutosizeConfig{
				Mode:        api.VolumeAutosizeModeGrow,
				MaximumSize: "1Gi",
			},
			wantErrorMessage: "storage driver ontap-san-economy requires a percentage value",
		},
		{
			name:       "SAN economy rejects maximum as byte integer",
			driverName: tridentconfig.OntapSANEconomyStorageDriverName,
			autosizeConfig: &drivers.OntapAutosizeConfig{
				Mode:        api.VolumeAutosizeModeGrow,
				MaximumSize: "1073741824",
			},
			wantErrorMessage: "storage driver ontap-san-economy requires a percentage value",
		},
		{
			name:       "NAS economy rejects maximum as Kubernetes quantity",
			driverName: tridentconfig.OntapNASQtreeStorageDriverName,
			autosizeConfig: &drivers.OntapAutosizeConfig{
				Mode:        api.VolumeAutosizeModeGrow,
				MaximumSize: "1Gi",
			},
			wantErrorMessage: "ontapAutosize is not supported by storage driver ontap-nas-economy",
		},
		{
			name:       "NAS economy rejects maximum as byte integer",
			driverName: tridentconfig.OntapNASQtreeStorageDriverName,
			autosizeConfig: &drivers.OntapAutosizeConfig{
				Mode:        api.VolumeAutosizeModeGrow,
				MaximumSize: "1073741824",
			},
			wantErrorMessage: "ontapAutosize is not supported by storage driver ontap-nas-economy",
		},
		{
			name:       "Invalid maximum quantity",
			driverName: tridentconfig.OntapSANStorageDriverName,
			autosizeConfig: &drivers.OntapAutosizeConfig{
				Mode:        api.VolumeAutosizeModeGrow,
				MaximumSize: "not-a-size",
			},
			wantErrorMessage: "maximumSize",
		},
		{
			name:       "Zero byte maximum",
			driverName: tridentconfig.OntapSANStorageDriverName,
			autosizeConfig: &drivers.OntapAutosizeConfig{
				Mode:        api.VolumeAutosizeModeGrow,
				MaximumSize: "0",
			},
			wantErrorMessage: "maximumSize",
		},
		{
			name:             "NAS unsupported",
			driverName:       tridentconfig.OntapNASStorageDriverName,
			autosizeConfig:   &drivers.OntapAutosizeConfig{},
			wantErrorMessage: "ontapAutosize is not supported by storage driver ontap-nas",
		},
		{
			name:             "NAS FlexGroup unsupported",
			driverName:       tridentconfig.OntapNASFlexGroupStorageDriverName,
			autosizeConfig:   &drivers.OntapAutosizeConfig{Mode: api.VolumeAutosizeModeGrow},
			wantErrorMessage: "ontapAutosize is not supported by storage driver ontap-nas-flexgroup",
		},
		{
			name:             "Unknown driver unsupported",
			driverName:       "unsupported-driver",
			autosizeConfig:   &drivers.OntapAutosizeConfig{Mode: api.VolumeAutosizeModeGrow},
			wantErrorMessage: "ontapAutosize is not supported by storage driver unsupported-driver",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			config := &drivers.OntapStorageDriverConfig{
				CommonStorageDriverConfig: &drivers.CommonStorageDriverConfig{
					StorageDriverName: test.driverName,
				},
				OntapAutosizePolicy: test.autosizeConfig,
			}

			err := populateAndValidateOntapAutosizeConfig(config)

			if test.wantErrorMessage != "" {
				assert.ErrorContains(t, err, test.wantErrorMessage)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, test.expectedAutosizeConfig, config.OntapAutosizePolicy)
			}
		})
	}
}

func TestPopulateAndValidateOntapAutosizeConfig_GCNVUnsupported(t *testing.T) {
	for _, driverName := range []string{
		tridentconfig.OntapSANStorageDriverName,
		tridentconfig.OntapNASStorageDriverName,
	} {
		t.Run(driverName, func(t *testing.T) {
			config := &drivers.OntapStorageDriverConfig{
				CommonStorageDriverConfig: &drivers.CommonStorageDriverConfig{
					StorageDriverName: driverName,
				},
				GCNVConfig:          &drivers.GCNVConfig{},
				OntapAutosizePolicy: &drivers.OntapAutosizeConfig{},
			}

			err := populateAndValidateOntapAutosizeConfig(config)

			assert.ErrorContains(t, err, "ontapAutosize is not supported by GCNV ONTAP mode backends")
		})
	}
}

func TestCalculateOntapAutosizeMaximum(t *testing.T) {
	tests := []struct {
		name             string
		base             uint64
		floor            uint64
		maximum          string
		expected         uint64
		shouldErr        bool
		wantErrorMessage string
	}{
		{name: "percentage", base: 1000, maximum: "20%", expected: 1200},
		{
			name: "zero percentage fails", base: 1000, maximum: "0%", shouldErr: true,
			wantErrorMessage: `invalid ontapAutosize maximumSize "0%"`,
		},
		{
			name: "invalid quantity fails", base: 1000, maximum: "abc", shouldErr: true,
			wantErrorMessage: `convert ontapAutosize maximumSize "abc" to bytes`,
		},
		{name: "percentage floored at live size", base: 1000, floor: 1500, maximum: "20%", expected: 1500},
		{name: "percentage multiplication overflow fails", base: 1000, maximum: "18446744073709551615%", shouldErr: true},
		{name: "percentage addition overflow fails", base: math.MaxUint64 - 1, maximum: "1%", shouldErr: true},
		{name: "quantity", base: 1000, maximum: "2Ki", expected: 2048},
		{name: "fractional quantity", base: 1000, maximum: "1.5Ki", expected: 1536},
		{name: "quantity floored at live size", base: 1000, floor: 3000, maximum: "2Ki", expected: 3000},
		{name: "raw bytes", base: 1000, maximum: "1500", expected: 1500},
		{name: "maximum below base fails before floor", base: 1000, floor: 1500, maximum: "999", shouldErr: true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			actual, err := calculateOntapAutosizeMaximum(test.base, test.floor, test.maximum)

			if test.shouldErr {
				assert.Error(t, err)
				if test.wantErrorMessage != "" {
					assert.ErrorContains(t, err, test.wantErrorMessage)
				}
				return
			}
			assert.NoError(t, err)
			assert.Equal(t, test.expected, actual)
		})
	}
}

func TestResolveOntapAutosizePolicy(t *testing.T) {
	threshold := 80

	tests := []struct {
		name      string
		config    *drivers.OntapAutosizeConfig
		expected  *api.VolumeAutosizePolicy
		shouldErr bool
	}{
		{name: "omitted"},
		{
			name:   "off sends mode only",
			config: &drivers.OntapAutosizeConfig{Mode: api.VolumeAutosizeModeOff},
			expected: &api.VolumeAutosizePolicy{
				Mode: api.VolumeAutosizeModeOff,
			},
		},
		{
			name: "grow",
			config: &drivers.OntapAutosizeConfig{
				Mode:                 api.VolumeAutosizeModeGrow,
				GrowThresholdPercent: &threshold,
				MaximumSize:          "20%",
			},
			expected: &api.VolumeAutosizePolicy{
				Mode:                 api.VolumeAutosizeModeGrow,
				GrowThresholdPercent: threshold,
				MaximumSizeBytes:     1200,
			},
		},
		{
			name: "maximum below base",
			config: &drivers.OntapAutosizeConfig{
				Mode:                 api.VolumeAutosizeModeGrow,
				GrowThresholdPercent: &threshold,
				MaximumSize:          "999",
			},
			shouldErr: true,
		},
		{
			name: "missing grow threshold",
			config: &drivers.OntapAutosizeConfig{
				Mode:        api.VolumeAutosizeModeGrow,
				MaximumSize: "20%",
			},
			shouldErr: true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			actual, err := resolveOntapAutosizePolicy(test.config, 1000, 1000)

			if test.shouldErr {
				assert.Error(t, err)
				return
			}
			assert.NoError(t, err)
			assert.Equal(t, test.expected, actual)
		})
	}
}

func TestResolveOntapAutosizeFloorsMaximumAtLiveSize(t *testing.T) {
	threshold := 80
	config := &drivers.OntapAutosizeConfig{
		Mode:                 api.VolumeAutosizeModeGrow,
		GrowThresholdPercent: &threshold,
		MaximumSize:          "20%",
	}

	actual, err := resolveOntapAutosizePolicy(config, 1000, 1500)

	assert.NoError(t, err)
	assert.Equal(t, uint64(1500), actual.MaximumSizeBytes)
}

func TestLimitOntapAutosizeMaximum(t *testing.T) {
	tests := []struct {
		name       string
		autosize   *api.VolumeAutosizePolicy
		limitBytes uint64
		floorBytes uint64
		expected   *api.VolumeAutosizePolicy
	}{
		{
			name:       "nil policy",
			limitBytes: 1000,
			floorBytes: 500,
		},
		{
			name:       "mode off is untouched",
			autosize:   &api.VolumeAutosizePolicy{Mode: api.VolumeAutosizeModeOff},
			limitBytes: 1000,
			floorBytes: 500,
			expected:   &api.VolumeAutosizePolicy{Mode: api.VolumeAutosizeModeOff},
		},
		{
			name:       "maximum within limit",
			autosize:   &api.VolumeAutosizePolicy{Mode: api.VolumeAutosizeModeGrow, MaximumSizeBytes: 900},
			limitBytes: 1000,
			floorBytes: 500,
			expected:   &api.VolumeAutosizePolicy{Mode: api.VolumeAutosizeModeGrow, MaximumSizeBytes: 900},
		},
		{
			name:       "maximum limited to limit",
			autosize:   &api.VolumeAutosizePolicy{Mode: api.VolumeAutosizeModeGrow, MaximumSizeBytes: 1200},
			limitBytes: 1000,
			floorBytes: 500,
			expected:   &api.VolumeAutosizePolicy{Mode: api.VolumeAutosizeModeGrow, MaximumSizeBytes: 1000},
		},
		{
			name:       "limited maximum never below live size",
			autosize:   &api.VolumeAutosizePolicy{Mode: api.VolumeAutosizeModeGrow, MaximumSizeBytes: 1500},
			limitBytes: 1000,
			floorBytes: 1200,
			expected:   &api.VolumeAutosizePolicy{Mode: api.VolumeAutosizeModeGrow, MaximumSizeBytes: 1200},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			limitOntapAutosizeMaximum(context.Background(), test.autosize, test.limitBytes, test.floorBytes)

			assert.Equal(t, test.expected, test.autosize)
		})
	}
}

func TestOntapAutosizeVolumeConfigRoundTrip(t *testing.T) {
	threshold := 80
	config := &drivers.OntapAutosizeConfig{
		Mode:                 api.VolumeAutosizeModeGrow,
		GrowThresholdPercent: &threshold,
		MaximumSize:          "20%",
	}
	volConfig := &storage.VolumeConfig{}

	saveOntapAutosizeOnVolConfig(volConfig, config)
	actual, err := ontapAutosizeFromVolConfig(volConfig)

	assert.NoError(t, err)
	assert.Equal(t, config, actual)
	assert.Equal(t, "grow", volConfig.OntapAutosizeMode)
	assert.Equal(t, "80", volConfig.OntapAutosizeGrowThresholdPercent)
	assert.Equal(t, "20%", volConfig.OntapAutosizeMaximumSize)
}

func TestOntapAutosizeFromVolConfig_ModeOffWithoutThreshold(t *testing.T) {
	volConfig := &storage.VolumeConfig{
		OntapAutosizeMode:        api.VolumeAutosizeModeOff,
		OntapAutosizeMaximumSize: "20%",
	}

	actual, err := ontapAutosizeFromVolConfig(volConfig)

	assert.NoError(t, err)
	assert.Equal(t, &drivers.OntapAutosizeConfig{
		Mode:        api.VolumeAutosizeModeOff,
		MaximumSize: "20%",
	}, actual)
	assert.Nil(t, actual.GrowThresholdPercent)
}

func TestOntapAutosizeFromVolConfig_InvalidSavedThreshold(t *testing.T) {
	for _, threshold := range []string{"abc", "-5"} {
		t.Run(threshold, func(t *testing.T) {
			volConfig := &storage.VolumeConfig{
				OntapAutosizeMode:                 api.VolumeAutosizeModeGrow,
				OntapAutosizeGrowThresholdPercent: threshold,
				OntapAutosizeMaximumSize:          "20%",
			}

			actual, err := ontapAutosizeFromVolConfig(volConfig)

			assert.Nil(t, actual)
			assert.ErrorContains(t, err,
				fmt.Sprintf("parse saved ontapAutosize growThresholdPercent %q", threshold))
		})
	}
}

func TestApplyOntapAutosizePolicyToClone_Errors(t *testing.T) {
	threshold := 80
	autosizeConfig := &drivers.OntapAutosizeConfig{
		Mode:                 api.VolumeAutosizeModeGrow,
		GrowThresholdPercent: &threshold,
		MaximumSize:          "20%",
	}
	const cloneName = "clone1"

	tests := []struct {
		name             string
		mocks            func(mockAPI *mockapi.MockOntapAPI)
		wantErrorMessage string
	}{
		{
			name: "VolumeInfo fails",
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeInfo(ctx, cloneName).Return(nil, errors.New("volume info failed"))
			},
			wantErrorMessage: "get clone volume clone1: volume info failed",
		},
		{
			name: "clone not found",
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeInfo(ctx, cloneName).Return(nil, nil)
			},
			wantErrorMessage: "clone volume clone1 not found after reaching the desired state",
		},
		{
			name: "unparsable clone size",
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeInfo(ctx, cloneName).Return(&api.Volume{Size: "abc", UUID: "clone-uuid"}, nil)
			},
			wantErrorMessage: "parse clone volume clone1 size",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			mockAPI := mockapi.NewMockOntapAPI(gomock.NewController(t))
			test.mocks(mockAPI)
			mockAPI.EXPECT().VolumeSetAutosizePolicy(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
			cloneVolConfig := &storage.VolumeConfig{InternalName: cloneName}

			err := applyOntapAutosizePolicyToClone(ctx, mockAPI, cloneVolConfig, autosizeConfig)

			assert.ErrorContains(t, err, test.wantErrorMessage)
			assert.Empty(t, cloneVolConfig.BackendVolumeID)
		})
	}
}

func TestPopulateConfigurationDefaults_OntapAutosize(t *testing.T) {
	tests := []struct {
		name             string
		disaggregated    bool
		autosizeConfig   *drivers.OntapAutosizeConfig
		wantErrorMessage string
	}{
		{
			name:             "disaggregated backend rejects ontapAutosize",
			disaggregated:    true,
			autosizeConfig:   &drivers.OntapAutosizeConfig{Mode: api.VolumeAutosizeModeGrow},
			wantErrorMessage: "ontapAutosize is not supported by disaggregated ONTAP backends",
		},
		{
			name:             "invalid mode",
			autosizeConfig:   &drivers.OntapAutosizeConfig{Mode: "shrink"},
			wantErrorMessage: `invalid ontapAutosize mode "shrink"`,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			mockOntapAPI := newMockOntapAPIWithFlags(t, true, test.disaggregated, false)
			config := &drivers.OntapStorageDriverConfig{
				CommonStorageDriverConfig: &drivers.CommonStorageDriverConfig{
					StorageDriverName: tridentconfig.OntapSANStorageDriverName,
					DebugTraceFlags:   map[string]bool{},
				},
				OntapAutosizePolicy: test.autosizeConfig,
			}

			err := PopulateConfigurationDefaults(ctx, config, mockOntapAPI)

			assert.ErrorContains(t, err, test.wantErrorMessage)
		})
	}
}

func TestInitializeOntapConfig_OntapAutosizeUnsupportedDriver(t *testing.T) {
	commonConfig := &drivers.CommonStorageDriverConfig{
		StorageDriverName: tridentconfig.OntapNASStorageDriverName,
		DebugTraceFlags:   map[string]bool{},
	}
	configJSON := `{"ontapAutosize": {"mode": "grow"}}`

	config, err := InitializeOntapConfig(ctx, tridentconfig.ContextCSI, configJSON, commonConfig, nil)

	assert.Nil(t, config)
	assert.EqualError(t, err, "ontapAutosize is not supported by storage driver ontap-nas")
}

func TestPopulateASAConfigurationDefaults_OntapAutosizeUnsupported(t *testing.T) {
	autosizeConfig := &drivers.OntapAutosizeConfig{
		Mode:                 "invalid",
		GrowThresholdPercent: new(0),
		MaximumSize:          "invalid",
	}
	config := &drivers.OntapStorageDriverConfig{
		CommonStorageDriverConfig: &drivers.CommonStorageDriverConfig{
			StorageDriverName: tridentconfig.OntapSANStorageDriverName,
			DebugTraceFlags:   map[string]bool{},
		},
		OntapAutosizePolicy: autosizeConfig,
	}

	err := PopulateASAConfigurationDefaults(ctx, config)

	assert.ErrorContains(t, err, "ontapAutosize is not supported by SAN-optimized/ASA r2 storage backends")
}

// TestEnsureSVMWithRest validates we can derive the SVM if it is not specified
func TestEnsureSVMWithRest(t *testing.T) {
	ctx := context.Background()

	// create a config that is missing an SVM
	ontapConfig := newOntapStorageDriverConfig()
	ontapConfig.SVM = ""

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// negative case:  no SVM set && we CANNOT derive an SVM because of a nil result
	mockRestClient := newMockRestClient(t)
	mockRestClient.EXPECT().SvmGetByName(ctx, gomock.Any()).AnyTimes()
	mockRestClient.EXPECT().SvmList(ctx, gomock.Any()).AnyTimes()
	err := api.EnsureSVMWithRest(ctx, ontapConfig, mockRestClient)
	assert.Equal(t, "cannot derive SVM to use; please specify SVM in config file; result was nil", err.Error())

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// negative case:  no SVM set && we CANNOT derive an SVM because there are no matching records
	mockRestClient = newMockRestClient(t)
	mockRestClient.EXPECT().SvmGetByName(ctx, gomock.Any()).AnyTimes()
	mockRestClient.EXPECT().SvmList(ctx, gomock.Any()).DoAndReturn(
		func(ctx context.Context, pattern string) (*svm.SvmCollectionGetOK, error) {
			result := &svm.SvmCollectionGetOK{
				Payload: &models.SvmResponse{},
			}
			return result, nil
		},
	).AnyTimes()
	err = api.EnsureSVMWithRest(ctx, ontapConfig, mockRestClient)
	assert.Equal(t, "cannot derive SVM to use; please specify SVM in config file", err.Error())

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// positive case:  no SVM set && we CAN derive an SVM
	svmName := "mySVM"
	svmUUID := svmName + "U-U-I-D"
	mockRestClient = newMockRestClient(t)
	mockRestClient.EXPECT().SvmList(ctx, gomock.Any()).DoAndReturn(
		func(ctx context.Context, pattern string) (*svm.SvmCollectionGetOK, error) {
			var records []*models.Svm
			records = append(records, &models.Svm{Name: new(svmName), UUID: new(svmUUID)})
			result := &svm.SvmCollectionGetOK{
				Payload: &models.SvmResponse{
					NumRecords:               new(int64((len(records)))),
					SvmResponseInlineRecords: records,
				},
			}
			return result, nil
		},
	).AnyTimes()
	mockRestClient.EXPECT().SetSVMUUID(gomock.Any()).DoAndReturn(
		func(newUUID string) {
			assert.Equal(t, svmUUID, newUUID) // extra validation that it is set to the new value
		},
	).AnyTimes()
	mockRestClient.EXPECT().SetSVMName(gomock.Any()).DoAndReturn(
		func(newSvmName string) {
			assert.Equal(t, svmName, newSvmName) // extra validation that it is set to the new value
		},
	).AnyTimes()
	err = api.EnsureSVMWithRest(ctx, ontapConfig, mockRestClient)
	assert.Nil(t, err)

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// negative case:  SVM set && lookup returns no SVM and no error
	ontapConfig.SVM = "mySVM"
	mockRestClient = newMockRestClient(t)
	mockRestClient.EXPECT().SvmGetByName(ctx, "mySVM").Return(nil, nil)
	err = api.EnsureSVMWithRest(ctx, ontapConfig, mockRestClient)
	assert.ErrorContains(t, err, "unable to get details for SVM mySVM; no SVM returned")
}

func TestSanitizeDataLIF(t *testing.T) {
	cases := []struct {
		Input  string
		Output string
	}{
		{
			Input:  "127.0.0.1",
			Output: "127.0.0.1",
		},
		{
			Input:  "[2001:db8::1]",
			Output: "2001:db8::1",
		},
		{
			Input:  "[2a00:1450:400a:804::2004]",
			Output: "2a00:1450:400a:804::2004",
		},
	}

	for i, c := range cases {
		t.Run(fmt.Sprintf("test%v", i), func(t *testing.T) {
			result := sanitizeDataLIF(c.Input)
			assert.Equal(t, c.Output, result)
		})
	}
}

func TestGetExternalConfig_RedactsGCNVCredentials(t *testing.T) {
	ctx := context.Background()

	config := drivers.OntapStorageDriverConfig{
		CommonStorageDriverConfig: &drivers.CommonStorageDriverConfig{},
		Username:                  "username",
		Password:                  "password",
		ClientPrivateKey:          "private-key",
		OntapAutosizePolicy: &drivers.OntapAutosizeConfig{
			Mode:                 api.VolumeAutosizeModeGrow,
			GrowThresholdPercent: new(85),
			MaximumSize:          "120%",
		},
		GCNVConfig: &drivers.GCNVConfig{
			ProxyURL:      "https://netapp.googleapis.com",
			ProjectNumber: "123456789012",
			Location:      "us-central1",
			PoolID:        "pool-1",
			APIKey: &drivers.GCPPrivateKey{
				PrivateKey:   "super-secret-key",
				PrivateKeyID: "super-secret-key-id",
			},
			WIPCredential: &drivers.GCPWIPCredential{
				Type:     "external_account",
				Audience: "//iam.googleapis.com/projects/123/locations/global/workloadIdentityPools/pool/providers/provider",
			},
		},
	}

	externalConfig := getExternalConfig(ctx, config).(drivers.OntapStorageDriverConfig)

	assert.Equal(t, tridentconfig.REDACTED, externalConfig.Username)
	assert.Equal(t, tridentconfig.REDACTED, externalConfig.Password)
	assert.Equal(t, tridentconfig.REDACTED, externalConfig.ClientPrivateKey)
	assert.Equal(t, config.OntapAutosizePolicy, externalConfig.OntapAutosizePolicy)
	assert.NotSame(t, config.OntapAutosizePolicy, externalConfig.OntapAutosizePolicy)
	assert.NotNil(t, externalConfig.GCNVConfig)
	if assert.NotNil(t, externalConfig.GCNVConfig.APIKey) {
		assert.Equal(t, tridentconfig.REDACTED, externalConfig.GCNVConfig.APIKey.PrivateKey)
		assert.Equal(t, tridentconfig.REDACTED, externalConfig.GCNVConfig.APIKey.PrivateKeyID)
	}
	if assert.NotNil(t, externalConfig.GCNVConfig.WIPCredential) {
		assert.Equal(t, tridentconfig.REDACTED, externalConfig.GCNVConfig.WIPCredential.Type)
		assert.Equal(t, tridentconfig.REDACTED, externalConfig.GCNVConfig.WIPCredential.Audience)
		if assert.NotNil(t, externalConfig.GCNVConfig.WIPCredential.CredentialSource) {
			assert.Equal(t, tridentconfig.REDACTED, externalConfig.GCNVConfig.WIPCredential.CredentialSource.File)
		}
	}

	// Runtime auth uses the live driver config, not getExternalConfig's redacted clone.
	assert.Equal(t, "super-secret-key", config.GCNVConfig.APIKey.PrivateKey)
	assert.Equal(t, "super-secret-key-id", config.GCNVConfig.APIKey.PrivateKeyID)
	assert.Equal(t, "external_account", config.GCNVConfig.WIPCredential.Type)
	assert.Contains(t, config.GCNVConfig.WIPCredential.Audience, "workloadIdentityPools")
}

func TestResolveSkipRecoveryQueue(t *testing.T) {
	t.Parallel()

	pool := storage.NewStoragePool(nil, "pool1")
	pool.InternalAttributes()[SkipRecoveryQueue] = "false"

	got, err := resolveSkipRecoveryQueue("false", pool, map[string]string{
		"skipRecoveryQueue": "true",
	})
	assert.NoError(t, err)
	assert.Equal(t, "true", got)

	_, err = resolveSkipRecoveryQueue("not-a-bool", nil, nil)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "invalid boolean value for skipRecoveryQueue")
}

func newMockZapiClient(t *testing.T) *mock_ontap.MockZapiClientInterface {
	mockCtrl := gomock.NewController(t)
	mockZapiClient := mock_ontap.NewMockZapiClientInterface(mockCtrl)
	return mockZapiClient
}

func TestZapiGetSVMAggregateSpace(t *testing.T) {
	ctx := context.Background()

	aggr := "aggr1"

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// negative case:  nil result, ensure we do not panic
	mockZapiClient := newMockZapiClient(t)
	d, err := api.NewOntapAPIZAPIFromZapiClientInterface(mockZapiClient)
	assert.Nil(t, err)
	assert.NotNil(t, d)

	mockZapiClient.EXPECT().AggrSpaceGetIterRequest(gomock.Any()).DoAndReturn(
		func(aggregateName string) (*azgo.AggrSpaceGetIterResponse, error) {
			return nil, nil
		},
	).AnyTimes()

	result, err := d.GetSVMAggregateSpace(ctx, aggr)
	assert.Equal(t, "could not determine aggregate space, cannot check aggregate provisioning limits for aggr1",
		err.Error())
	assert.Equal(t, 0, len(result))

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// negative case:  empty result
	mockZapiClient = newMockZapiClient(t)
	d, _ = api.NewOntapAPIZAPIFromZapiClientInterface(mockZapiClient)

	mockZapiClient.EXPECT().AggrSpaceGetIterRequest(gomock.Any()).DoAndReturn(
		func(aggregateName string) (*azgo.AggrSpaceGetIterResponse, error) {
			result := &azgo.AggrSpaceGetIterResponse{}
			return result, nil
		},
	).AnyTimes()

	result, err = d.GetSVMAggregateSpace(ctx, aggr)
	assert.Nil(t, err)
	assert.Equal(t, 0, len(result))

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// negative case:  empty result
	mockZapiClient = newMockZapiClient(t)
	d, _ = api.NewOntapAPIZAPIFromZapiClientInterface(mockZapiClient)

	mockZapiClient.EXPECT().AggrSpaceGetIterRequest(gomock.Any()).DoAndReturn(
		func(aggregateName string) (*azgo.AggrSpaceGetIterResponse, error) {
			result := &azgo.AggrSpaceGetIterResponse{
				Result: azgo.AggrSpaceGetIterResponseResult{},
			}
			return result, nil
		},
	).AnyTimes()

	result, err = d.GetSVMAggregateSpace(ctx, aggr)
	assert.Nil(t, err)
	assert.Equal(t, 0, len(result))

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// negative case:  empty result
	mockZapiClient = newMockZapiClient(t)
	d, _ = api.NewOntapAPIZAPIFromZapiClientInterface(mockZapiClient)

	mockZapiClient.EXPECT().AggrSpaceGetIterRequest(gomock.Any()).DoAndReturn(
		func(aggregateName string) (*azgo.AggrSpaceGetIterResponse, error) {
			result := &azgo.AggrSpaceGetIterResponse{
				Result: azgo.AggrSpaceGetIterResponseResult{
					AttributesListPtr: &azgo.AggrSpaceGetIterResponseResultAttributesList{},
				},
			}
			return result, nil
		},
	).AnyTimes()

	result, err = d.GetSVMAggregateSpace(ctx, aggr)
	assert.Nil(t, err)
	assert.Equal(t, 0, len(result))

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// negative case:  empty result
	mockZapiClient = newMockZapiClient(t)
	d, _ = api.NewOntapAPIZAPIFromZapiClientInterface(mockZapiClient)

	mockZapiClient.EXPECT().AggrSpaceGetIterRequest(gomock.Any()).DoAndReturn(
		func(aggregateName string) (*azgo.AggrSpaceGetIterResponse, error) {
			result := &azgo.AggrSpaceGetIterResponse{
				Result: azgo.AggrSpaceGetIterResponseResult{
					AttributesListPtr: &azgo.AggrSpaceGetIterResponseResultAttributesList{
						SpaceInformationPtr: []azgo.SpaceInformationType{},
					},
				},
			}
			return result, nil
		},
	).AnyTimes()

	result, err = d.GetSVMAggregateSpace(ctx, aggr)
	assert.Nil(t, err)
	assert.Equal(t, 0, len(result))

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// negative case:  empty result
	mockZapiClient = newMockZapiClient(t)
	d, _ = api.NewOntapAPIZAPIFromZapiClientInterface(mockZapiClient)

	mockZapiClient.EXPECT().AggrSpaceGetIterRequest(gomock.Any()).DoAndReturn(
		func(aggregateName string) (*azgo.AggrSpaceGetIterResponse, error) {
			result := &azgo.AggrSpaceGetIterResponse{
				Result: azgo.AggrSpaceGetIterResponseResult{
					AttributesListPtr: &azgo.AggrSpaceGetIterResponseResultAttributesList{
						SpaceInformationPtr: []azgo.SpaceInformationType{
							{},
						},
					},
				},
			}
			return result, nil
		},
	).AnyTimes()

	result, err = d.GetSVMAggregateSpace(ctx, aggr)
	assert.Nil(t, err)
	assert.Equal(t, 0, len(result))

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// positive case:  should be able to return the space information
	mockZapiClient = newMockZapiClient(t)
	d, _ = api.NewOntapAPIZAPIFromZapiClientInterface(mockZapiClient)

	info1 := azgo.SpaceInformationType{}
	info1.SetAggregate("aggr1")
	info1.SetAggregateSize(11689104961536)
	info1.SetVolumeFootprints(8496407527424)
	info1.SetVolumeFootprintsPercent(73)
	info1.SetUsedIncludingSnapshotReserve(9090249289728)
	info1.SetUsedIncludingSnapshotReservePercent(78)

	info2 := azgo.SpaceInformationType{}
	info2.SetAggregate("aggr1")
	info2.SetTierName("Object Store: S3Bucket")

	mockZapiClient.EXPECT().AggrSpaceGetIterRequest(gomock.Any()).DoAndReturn(
		func(aggregateName string) (*azgo.AggrSpaceGetIterResponse, error) {
			result := &azgo.AggrSpaceGetIterResponse{
				Result: azgo.AggrSpaceGetIterResponseResult{
					AttributesListPtr: &azgo.AggrSpaceGetIterResponseResultAttributesList{
						SpaceInformationPtr: []azgo.SpaceInformationType{
							info1,
							info2,
						},
					},
				},
			}
			return result, nil
		},
	).AnyTimes()

	result, err = d.GetSVMAggregateSpace(ctx, aggr)
	assert.Nil(t, err)
	assert.Equal(t, 1, len(result))

	aggrSpace := result[0]
	assert.Equal(t, int64(info1.AggregateSize()), aggrSpace.Size())
	assert.Equal(t, int64(info1.UsedIncludingSnapshotReserve()), aggrSpace.Used())
	assert.Equal(t, int64(info1.VolumeFootprints()), aggrSpace.Footprint())
}

func newMockRestClient(t *testing.T) *mock_ontap.MockRestClientInterface {
	mockCtrl := gomock.NewController(t)
	mockRestClient := mock_ontap.NewMockRestClientInterface(mockCtrl)
	return mockRestClient
}

func TestRestGetSVMAggregateSpace(t *testing.T) {
	ctx := context.Background()

	aggr := "aggr1"

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// negative case:  nil result, ensure we do not panic
	mockRestClient := newMockRestClient(t)

	d, err := api.NewOntapAPIRESTFromRestClientInterface(mockRestClient)
	assert.Nil(t, err)
	assert.NotNil(t, d)

	mockRestClient.EXPECT().AggregateList(gomock.Any(), aggr, gomock.Any()).DoAndReturn(
		func(ctx context.Context, pattern string, fields []string) (*ontap_storage.AggregateCollectionGetOK, error) {
			return nil, nil
		},
	).AnyTimes()

	result, err := d.GetSVMAggregateSpace(ctx, aggr)
	assert.Equal(t, "error looking up aggregate: aggr1", err.Error())
	assert.Equal(t, 0, len(result))

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// negative case:  nil Payload
	mockRestClient = newMockRestClient(t)

	d, err = api.NewOntapAPIRESTFromRestClientInterface(mockRestClient)
	assert.Nil(t, err)
	assert.NotNil(t, d)

	mockRestClient.EXPECT().AggregateList(gomock.Any(), aggr, gomock.Any()).DoAndReturn(
		func(ctx context.Context, pattern string, fields []string) (*ontap_storage.AggregateCollectionGetOK, error) {
			result := &ontap_storage.AggregateCollectionGetOK{
				Payload: nil,
			}

			return result, nil
		},
	).AnyTimes()

	result, err = d.GetSVMAggregateSpace(ctx, aggr)
	assert.Equal(t, "error looking up aggregate: aggr1", err.Error())
	assert.Equal(t, 0, len(result))

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// negative case:  nil Payload Records
	mockRestClient = newMockRestClient(t)

	d, err = api.NewOntapAPIRESTFromRestClientInterface(mockRestClient)
	assert.Nil(t, err)
	assert.NotNil(t, d)

	mockRestClient.EXPECT().AggregateList(gomock.Any(), aggr, gomock.Any()).DoAndReturn(
		func(ctx context.Context, pattern string, fields []string) (*ontap_storage.AggregateCollectionGetOK, error) {
			result := &ontap_storage.AggregateCollectionGetOK{
				Payload: &models.AggregateResponse{
					AggregateResponseInlineRecords: nil,
				},
			}

			return result, nil
		},
	).AnyTimes()

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// negative case:  aggr not in list
	mockRestClient = newMockRestClient(t)

	d, err = api.NewOntapAPIRESTFromRestClientInterface(mockRestClient)
	assert.Nil(t, err)
	assert.NotNil(t, d)

	mockRestClient.EXPECT().AggregateList(gomock.Any(), aggr, gomock.Any()).DoAndReturn(
		func(ctx context.Context, pattern string, fields []string) (*ontap_storage.AggregateCollectionGetOK, error) {
			result := &ontap_storage.AggregateCollectionGetOK{
				Payload: &models.AggregateResponse{
					AggregateResponseInlineRecords: []*models.Aggregate{},
				},
			}

			return result, nil
		},
	).AnyTimes()

	result, err = d.GetSVMAggregateSpace(ctx, aggr)
	assert.Nil(t, err)
	assert.Equal(t, 0, len(result))

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// negative case:  aggr not in list
	mockRestClient = newMockRestClient(t)

	d, err = api.NewOntapAPIRESTFromRestClientInterface(mockRestClient)
	assert.Nil(t, err)
	assert.NotNil(t, d)

	mockRestClient.EXPECT().AggregateList(gomock.Any(), aggr, gomock.Any()).DoAndReturn(
		func(ctx context.Context, pattern string, fields []string) (*ontap_storage.AggregateCollectionGetOK, error) {
			result := &ontap_storage.AggregateCollectionGetOK{
				Payload: &models.AggregateResponse{
					AggregateResponseInlineRecords: []*models.Aggregate{
						{Name: new("aggr2")},
					},
				},
			}

			return result, nil
		},
	).AnyTimes()

	result, err = d.GetSVMAggregateSpace(ctx, aggr)
	assert.Nil(t, err)
	assert.Equal(t, 0, len(result))

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// negative case:  aggr missing space information
	mockRestClient = newMockRestClient(t)

	d, err = api.NewOntapAPIRESTFromRestClientInterface(mockRestClient)
	assert.Nil(t, err)
	assert.NotNil(t, d)

	mockRestClient.EXPECT().AggregateList(gomock.Any(), aggr, gomock.Any()).DoAndReturn(
		func(ctx context.Context, pattern string, fields []string) (*ontap_storage.AggregateCollectionGetOK, error) {
			result := &ontap_storage.AggregateCollectionGetOK{
				Payload: &models.AggregateResponse{
					AggregateResponseInlineRecords: []*models.Aggregate{
						{
							Name:  new(aggr),
							Space: nil,
						},
					},
				},
			}

			return result, nil
		},
	).AnyTimes()

	result, err = d.GetSVMAggregateSpace(ctx, aggr)
	assert.Nil(t, err)
	assert.Equal(t, 0, len(result))

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// negative case:  aggr missing space information
	mockRestClient = newMockRestClient(t)

	d, err = api.NewOntapAPIRESTFromRestClientInterface(mockRestClient)
	assert.Nil(t, err)
	assert.NotNil(t, d)

	mockRestClient.EXPECT().AggregateList(gomock.Any(), aggr, gomock.Any()).DoAndReturn(
		func(ctx context.Context, pattern string, fields []string) (*ontap_storage.AggregateCollectionGetOK, error) {
			result := &ontap_storage.AggregateCollectionGetOK{
				Payload: &models.AggregateResponse{
					AggregateResponseInlineRecords: []*models.Aggregate{
						{
							Name: new(aggr),
							Space: &models.AggregateInlineSpace{
								BlockStorage: nil,
							},
						},
					},
				},
			}

			return result, nil
		},
	).AnyTimes()

	result, err = d.GetSVMAggregateSpace(ctx, aggr)
	assert.Nil(t, err)
	assert.Equal(t, 0, len(result))

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// positive case:  aggr contains space information
	mockRestClient = newMockRestClient(t)

	d, err = api.NewOntapAPIRESTFromRestClientInterface(mockRestClient)
	assert.Nil(t, err)
	assert.NotNil(t, d)

	mockRestClient.EXPECT().AggregateList(gomock.Any(), aggr, gomock.Any()).DoAndReturn(
		func(ctx context.Context, pattern string, fields []string) (*ontap_storage.AggregateCollectionGetOK, error) {
			result := &ontap_storage.AggregateCollectionGetOK{
				Payload: &models.AggregateResponse{
					AggregateResponseInlineRecords: []*models.Aggregate{
						{
							Name: new(aggr),
							Space: &models.AggregateInlineSpace{
								Footprint: new(int64(8496407527424)),
								BlockStorage: &models.AggregateInlineSpaceInlineBlockStorage{
									Size:                                new(int64(11689104961536)),
									Used:                                new(int64(9090249289728)),
									UsedIncludingSnapshotReserve:        new(int64(9090249289728)),
									UsedIncludingSnapshotReservePercent: new(int64(78)),
									VolumeFootprintsPercent:             new(int64(73)),
								},
							},
						},
					},
				},
			}

			return result, nil
		},
	).AnyTimes()

	result, err = d.GetSVMAggregateSpace(ctx, aggr)
	assert.Nil(t, err)
	assert.Equal(t, 1, len(result))

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// positive case:  aggr contains space information and cloud tier entry
	mockRestClient = newMockRestClient(t)

	d, err = api.NewOntapAPIRESTFromRestClientInterface(mockRestClient)
	assert.Nil(t, err)
	assert.NotNil(t, d)

	mockRestClient.EXPECT().AggregateList(gomock.Any(), aggr, gomock.Any()).DoAndReturn(
		func(ctx context.Context, pattern string, fields []string) (*ontap_storage.AggregateCollectionGetOK, error) {
			result := &ontap_storage.AggregateCollectionGetOK{
				Payload: &models.AggregateResponse{
					AggregateResponseInlineRecords: []*models.Aggregate{
						{
							Name: new(aggr),
							Space: &models.AggregateInlineSpace{
								Footprint: new(int64(8496407527424)),
								BlockStorage: &models.AggregateInlineSpaceInlineBlockStorage{
									Size:                                new(int64(11689104961536)),
									Used:                                new(int64(9090249289728)),
									UsedIncludingSnapshotReserve:        new(int64(9090249289728)),
									UsedIncludingSnapshotReservePercent: new(int64(78)),
									VolumeFootprintsPercent:             new(int64(73)),
								},
							},
						},
						{
							// extra entry for cloud tier
							Name: new(aggr),
						},
					},
				},
			}

			return result, nil
		},
	).AnyTimes()

	result, err = d.GetSVMAggregateSpace(ctx, aggr)
	assert.Nil(t, err)
	assert.Equal(t, 1, len(result))
}

func newMockOntapAPI(t *testing.T) *mock_ontap.MockOntapAPI {
	mockCtrl := gomock.NewController(t)
	mockOntapAPI := mock_ontap.NewMockOntapAPI(mockCtrl)
	return mockOntapAPI
}

// stopTelemetryOnCleanup must be called after every Initialize() so the heartbeat goroutine is
// stopped when t finishes. Mock-driver constructors register it so later Initialize() calls in the
// same test are covered. Register after gomock.NewController(t).
func stopTelemetryOnCleanup(t *testing.T, driver StorageDriver) {
	t.Helper()

	t.Cleanup(func() {
		// Driver fixtures assign Telemetry literals that have no done channel for Stop() to close.
		if telemetry := driver.GetTelemetry(); telemetry != nil && telemetry.done != nil {
			telemetry.Stop()
		}
	})
}

type telemetryInitializingDriver interface {
	StorageDriver
	Initialize(
		ctx context.Context, driverContext tridentconfig.DriverContext, configJSON string,
		commonConfig *drivers.CommonStorageDriverConfig, backendSecret map[string]string, backendUUID string,
	) error
}

func initializeWithTelemetryCleanup(
	t *testing.T, driver telemetryInitializingDriver, ctx context.Context, driverContext tridentconfig.DriverContext,
	configJSON string, commonConfig *drivers.CommonStorageDriverConfig, backendSecret map[string]string,
	backendUUID string,
) error {
	t.Helper()
	err := driver.Initialize(ctx, driverContext, configJSON, commonConfig, backendSecret, backendUUID)
	telemetry := driver.GetTelemetry()
	t.Cleanup(func() {
		if telemetry != nil && telemetry.done != nil {
			telemetry.Stop()
		}
	})
	return err
}

// restoreOnCleanup restores a package-level setting such as tridentconfig.CurrentDriverContext to its current value
// when t finishes, so a test that changes it can't leak the change into whichever test runs next. Call it before the
// test's first write to the global.
func restoreOnCleanup[T any](t *testing.T, global *T) {
	t.Helper()

	previous := *global
	t.Cleanup(func() { *global = previous })
}

func newMockOntapAPIWithFlags(t *testing.T, rest, disaggregated, sanOptimized bool) *mock_ontap.MockOntapAPI {
	mockCtrl := gomock.NewController(t)
	mockOntapAPI := mock_ontap.NewMockOntapAPI(mockCtrl)
	mockOntapAPI.EXPECT().IsREST().Return(rest).AnyTimes()
	mockOntapAPI.EXPECT().IsDisaggregated().Return(disaggregated).AnyTimes()
	mockOntapAPI.EXPECT().IsSANOptimized().Return(sanOptimized).AnyTimes()
	return mockOntapAPI
}

func TestCheckAggregateLimits(t *testing.T) {
	ctx := context.Background()

	aggr := "aggr1"
	ontapConfig := *newTestOntapDriverConfig(ONTAPTEST_LOCALHOST, "443", aggr)
	ontapConfig.SVM = "svm"
	ontapConfig.LimitAggregateUsage = "95%"
	ontapConfig.Aggregate = aggr

	spaceReserve := "none"
	requestedSizeInt := 1

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// negative case:  nil result
	mockOntapAPI := newMockOntapAPI(t)
	mockOntapAPI.EXPECT().GetSVMAggregateSpace(gomock.Any(), aggr).DoAndReturn(
		func(ctx context.Context, aggregate string) ([]api.SVMAggregateSpace, error) {
			return nil, nil
		},
	).AnyTimes()

	err := checkAggregateLimits(ctx, aggr, spaceReserve, uint64(requestedSizeInt), ontapConfig, mockOntapAPI)
	assert.Equal(t, "could not find aggregate, cannot check aggregate provisioning limits for aggr1", err.Error())

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// negative case:  nil result for managed pool
	mockOntapAPI = newMockOntapAPI(t)

	err = checkAggregateLimits(ctx, managedStoragePoolName, spaceReserve, uint64(requestedSizeInt), ontapConfig, mockOntapAPI)
	assert.Nil(t, err)

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// negative case:  empty result
	mockOntapAPI = newMockOntapAPI(t)
	mockOntapAPI.EXPECT().GetSVMAggregateSpace(gomock.Any(), aggr).DoAndReturn(
		func(ctx context.Context, aggregate string) ([]api.SVMAggregateSpace, error) {
			result := []api.SVMAggregateSpace{}
			return result, nil
		},
	).AnyTimes()

	err = checkAggregateLimits(ctx, aggr, spaceReserve, uint64(requestedSizeInt), ontapConfig, mockOntapAPI)
	assert.Equal(t, "could not find aggregate, cannot check aggregate provisioning limits for aggr1", err.Error())

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// positive case:  values in the result
	mockOntapAPI = newMockOntapAPI(t)
	mockOntapAPI.EXPECT().GetSVMAggregateSpace(gomock.Any(), aggr).DoAndReturn(
		func(ctx context.Context, aggregate string) ([]api.SVMAggregateSpace, error) {
			size := int64(11689104961536)
			used := int64(9090249289728)
			footprint := used

			result := []api.SVMAggregateSpace{
				api.NewSVMAggregateSpace(size, used, footprint),
			}
			return result, nil
		},
	).AnyTimes()

	err = checkAggregateLimits(ctx, aggr, spaceReserve, uint64(requestedSizeInt), ontapConfig, mockOntapAPI)
	assert.Nil(t, err)

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// negative case:  aggregate name is empty

	aggr = ""

	err = checkAggregateLimits(ctx, aggr, spaceReserve, uint64(requestedSizeInt), ontapConfig, mockOntapAPI)

	assert.Error(t, err)

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// negative case:  GetSVMAggregateSpace returns error

	aggr = "aggr1"
	mockOntapAPI = newMockOntapAPI(t)
	mockOntapAPI.EXPECT().GetSVMAggregateSpace(gomock.Any(), aggr).Return([]api.SVMAggregateSpace{},
		errors.New("GetSVMAggregateSpace returned error"))

	err = checkAggregateLimits(ctx, aggr, spaceReserve, uint64(requestedSizeInt), ontapConfig, mockOntapAPI)

	assert.Error(t, err)

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// negative case:  spaceReserve is thick (requested size is reserved)

	spaceReserve = "volume"
	ontapConfig.LimitAggregateUsage = "25%"
	mockOntapAPI = newMockOntapAPI(t)
	mockOntapAPI.EXPECT().GetSVMAggregateSpace(gomock.Any(), aggr).DoAndReturn(
		func(ctx context.Context, aggregate string) ([]api.SVMAggregateSpace, error) {
			size := int64(11689104961536)
			used := int64(9090249289728)
			footprint := used

			result := []api.SVMAggregateSpace{
				api.NewSVMAggregateSpace(size, used, footprint),
			}
			return result, nil
		},
	).AnyTimes()

	err = checkAggregateLimits(ctx, aggr, spaceReserve, uint64(requestedSizeInt), ontapConfig, mockOntapAPI)

	assert.Error(t, err)

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// negative case:  aggregate usage exceeds the limit

	spaceReserve = "none"
	ontapConfig.LimitAggregateUsage = "25%"
	mockOntapAPI = newMockOntapAPI(t)
	mockOntapAPI.EXPECT().GetSVMAggregateSpace(gomock.Any(), aggr).DoAndReturn(
		func(ctx context.Context, aggregate string) ([]api.SVMAggregateSpace, error) {
			size := int64(11689104961536)
			used := int64(9090249289728)
			footprint := used

			result := []api.SVMAggregateSpace{
				api.NewSVMAggregateSpace(size, used, footprint),
			}
			return result, nil
		},
	).AnyTimes()

	err = checkAggregateLimits(ctx, aggr, spaceReserve, uint64(requestedSizeInt), ontapConfig, mockOntapAPI)

	assert.Error(t, err)
}

func newTestOntapDriverConfig(
	vserverAdminHost, vserverAdminPort, vserverAggrName string,
) *drivers.OntapStorageDriverConfig {
	config := &drivers.OntapStorageDriverConfig{}
	sp := func(s string) *string { return &s }

	config.CommonStorageDriverConfig = &drivers.CommonStorageDriverConfig{}
	config.CommonStorageDriverConfig.DebugTraceFlags = make(map[string]bool)
	config.CommonStorageDriverConfig.DebugTraceFlags["method"] = true
	config.CommonStorageDriverConfig.DebugTraceFlags["api"] = true
	// config.Labels = map[string]string{"app": "wordpress"}
	config.ManagementLIF = vserverAdminHost + ":" + vserverAdminPort
	config.SVM = "SVM1"
	config.Aggregate = vserverAggrName
	config.Username = "ontap-san-user"
	config.Password = "password1!"
	config.StorageDriverName = "ontap-san"
	config.StoragePrefix = sp("test_")

	return config
}

func TestGetEncryptionValue(t *testing.T) {
	// sending empty volume attrs
	encryption := ""
	val, configVal, err := GetEncryptionValue(encryption)
	assert.NoError(t, err)
	assert.Nil(t, val)
	assert.Zero(t, configVal)

	// sending invalid encryption value
	encryption = "dummy"
	_, configVal, err = GetEncryptionValue(encryption)
	assert.Error(t, err)
	assert.Nil(t, val)
	assert.Zero(t, configVal)

	// sending encryption value as true
	encryption = "true"
	val, configVal, err = GetEncryptionValue(encryption)
	assert.NoError(t, err)
	assert.Equal(t, true, *val)
	assert.Equal(t, "true", configVal)

	// sending encryption value as false
	encryption = "false"
	val, configVal, err = GetEncryptionValue(encryption)
	assert.NoError(t, err)
	assert.Equal(t, false, *val)
	assert.Equal(t, "false", configVal)
}

func getValidOntapNASPool() *storage.StoragePool {
	pool := &storage.StoragePool{}
	pool.SetAttributes(make(map[string]sa.Offer))
	pool.Attributes()["labels"] = sa.NewLabelOffer(map[string]string{
		"cloud":       "anf",
		"clusterName": "dev-test-cluster-1",
	})
	pool.SetInternalAttributes(
		map[string]string{
			SpaceReserve:      "none",
			SnapshotPolicy:    "none",
			SnapshotReserve:   "0",
			UnixPermissions:   "777",
			SnapshotDir:       "false",
			ExportPolicy:      "default",
			SecurityStyle:     "unix",
			Encryption:        "false",
			SplitOnClone:      "false",
			TieringPolicy:     "",
			SkipRecoveryQueue: "false",
			Size:              "1Gi",
			NameTemplate:      "pool_{{.labels.clusterName}}_{{.volume.Namespace}}_{{.volume.RequestName}}",
			BalancedPlacement: "false",
		},
	)
	return pool
}

func getValidOntapSANPool() *storage.StoragePool {
	pool := &storage.StoragePool{}
	pool.SetAttributes(make(map[string]sa.Offer))
	pool.Attributes()["labels"] = sa.NewLabelOffer(map[string]string{
		"cloud":       "anf",
		"clusterName": "dev-test-cluster-1",
	})
	pool.SetInternalAttributes(
		map[string]string{
			SpaceReserve:      "none",
			SnapshotPolicy:    "none",
			SnapshotReserve:   "0",
			UnixPermissions:   "777",
			SnapshotDir:       "false",
			ExportPolicy:      "default",
			SecurityStyle:     "unix",
			Encryption:        "false",
			SplitOnClone:      "false",
			TieringPolicy:     "",
			SkipRecoveryQueue: "false",
			Size:              "1Gi",
			SpaceAllocation:   "true",
			FileSystemType:    "ext4",
			BalancedPlacement: "false",
		},
	)
	return pool
}

func getValidOntapASAPool() *storage.StoragePool {
	pool := &storage.StoragePool{}
	pool.SetAttributes(make(map[string]sa.Offer))
	pool.Attributes()["labels"] = sa.NewLabelOffer(map[string]string{
		"cloud":       "on-prem",
		"clusterName": "dev-test-cluster-1",
	})
	pool.SetInternalAttributes(
		map[string]string{
			SpaceReserve:    "none",
			SnapshotPolicy:  "none",
			SnapshotReserve: "",
			UnixPermissions: "",
			SnapshotDir:     "",
			ExportPolicy:    "",
			SecurityStyle:   "",
			Encryption:      "true",
			SplitOnClone:    "false",
			TieringPolicy:   "",
			Size:            "1Gi",
			SpaceAllocation: "true",
			FileSystemType:  "ext4",
		},
	)
	return pool
}

func TestValidateStoragePools_Valid_OntapNAS(t *testing.T) {
	vserverAdminHost := ONTAPTEST_LOCALHOST
	vserverAggrName := ONTAPTEST_VSERVER_AGGR_NAME

	nasDriverFactory := func(rest, disaggregated, sanOptimized, balancedPlacement bool) *NASStorageDriver {
		storageDriver := newTestOntapNASDriver(vserverAdminHost, "443", vserverAggrName,
			tridentconfig.DriverContext("CSI"), rest, nil)
		storageDriver.managedPool.InternalAttributes()[BalancedPlacement] = strconv.FormatBool(balancedPlacement)
		mockCtrl := gomock.NewController(t)
		mockAPI := mockapi.NewMockOntapAPI(mockCtrl)
		storageDriver.API = mockAPI
		mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(disaggregated)
		mockAPI.EXPECT().IsSANOptimized().AnyTimes().Return(sanOptimized)
		mockAPI.EXPECT().SupportsFeature(gomock.Any(), api.BalancedPlacement).Return(balancedPlacement).AnyTimes()
		return storageDriver
	}

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// Positive case: Test no pools, ontap NAS
	storageDriver := nasDriverFactory(false, false, false, false)
	physicalPools := map[string]storage.Pool{}
	virtualPools := map[string]storage.Pool{}
	storageDriver.virtualPools = virtualPools
	storageDriver.physicalPools = physicalPools

	err := ValidateStoragePools(context.Background(), storageDriver.managedPool,
		physicalPools, virtualPools, storageDriver, 1)

	assert.NoError(t, err)

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// Positive case: Test one valid virtual pool with NASType = NFS
	storageDriver = nasDriverFactory(false, false, false, false)
	physicalPools = map[string]storage.Pool{}
	virtualPools = map[string]storage.Pool{"test": getValidOntapNASPool()}
	storageDriver.virtualPools = virtualPools
	storageDriver.physicalPools = physicalPools
	storageDriver.Config.NASType = sa.NFS
	storageDriver.virtualPools["test"].InternalAttributes()[SecurityStyle] = "mixed"

	err = ValidateStoragePools(context.Background(), storageDriver.managedPool,
		physicalPools, virtualPools, storageDriver, 0)

	assert.NoError(t, err)

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// Positive case: Test one valid virtual pool with NASType = SMB
	storageDriver = nasDriverFactory(false, false, false, false)
	physicalPools = map[string]storage.Pool{}
	virtualPools = map[string]storage.Pool{"test": getValidOntapNASPool()}
	storageDriver.virtualPools = virtualPools
	storageDriver.physicalPools = physicalPools
	storageDriver.Config.NASType = sa.SMB
	storageDriver.virtualPools["test"].InternalAttributes()[SecurityStyle] = "mixed"

	smbManagedPool := getManagedPool(nil)
	smbManagedPool.InternalAttributes()[SecurityStyle] = "mixed"
	smbManagedPool.InternalAttributes()[BalancedPlacement] = "false"

	err = ValidateStoragePools(context.Background(), smbManagedPool, physicalPools, virtualPools, storageDriver, 0)

	assert.NoError(t, err)

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// Negative case: Test one valid virtual pool with invalid securityStyle
	storageDriver = nasDriverFactory(false, false, false, false)
	physicalPools = map[string]storage.Pool{}
	virtualPools = map[string]storage.Pool{"test": getValidOntapNASPool()}
	storageDriver.virtualPools = virtualPools
	storageDriver.physicalPools = physicalPools
	storageDriver.Config.NASType = sa.SMB
	storageDriver.virtualPools["test"].InternalAttributes()[SecurityStyle] = "invalidValue"

	err = ValidateStoragePools(context.Background(), storageDriver.managedPool,
		physicalPools, virtualPools, storageDriver, 0)

	assert.Error(t, err)

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// Positive case: Test two valid virtual pools
	storageDriver = nasDriverFactory(false, false, false, false)
	physicalPools = map[string]storage.Pool{}
	virtualPools = map[string]storage.Pool{"test": getValidOntapNASPool(), "test2": getValidOntapNASPool()}
	storageDriver.virtualPools = virtualPools
	storageDriver.physicalPools = physicalPools

	err = ValidateStoragePools(context.Background(), storageDriver.managedPool,
		physicalPools, virtualPools, storageDriver, 0)

	assert.NoError(t, err)

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// Negative case: Test with snapshotpolicy empty

	storageDriver = nasDriverFactory(false, false, false, false)
	physicalPools = map[string]storage.Pool{}
	virtualPools = map[string]storage.Pool{"test": getValidOntapNASPool()}
	storageDriver.virtualPools = virtualPools
	storageDriver.physicalPools = physicalPools
	storageDriver.virtualPools["test"].InternalAttributes()[SnapshotPolicy] = ""

	err = ValidateStoragePools(context.Background(), storageDriver.managedPool,
		physicalPools, virtualPools, storageDriver, 0)

	assert.Error(t, err)

	// Negative case: Test with Invalid value of Encryption
	storageDriver = nasDriverFactory(false, false, false, false)
	physicalPools = map[string]storage.Pool{}
	virtualPools = map[string]storage.Pool{"test": getValidOntapNASPool()}
	storageDriver.virtualPools = virtualPools
	storageDriver.physicalPools = physicalPools
	storageDriver.virtualPools["test"].InternalAttributes()[Encryption] = "fakeValue"

	err = ValidateStoragePools(context.Background(), storageDriver.managedPool,
		physicalPools, virtualPools, storageDriver, 0)

	assert.Error(t, err)

	// Negative case: Test with empty snapshot dir
	storageDriver = nasDriverFactory(false, false, false, false)
	virtualPools = map[string]storage.Pool{"test": getValidOntapNASPool()}
	storageDriver.virtualPools = virtualPools
	storageDriver.physicalPools = physicalPools
	storageDriver.virtualPools["test"].InternalAttributes()[SnapshotDir] = ""

	err = ValidateStoragePools(context.Background(), storageDriver.managedPool,
		physicalPools, virtualPools, storageDriver, 0)

	assert.Error(t, err)

	// Negative case: Test Invalid value of snapshot dir
	storageDriver = nasDriverFactory(false, false, false, false)
	virtualPools = map[string]storage.Pool{"test": getValidOntapNASPool()}
	storageDriver.virtualPools = virtualPools
	storageDriver.physicalPools = physicalPools
	storageDriver.virtualPools["test"].InternalAttributes()[SnapshotDir] = "fakeValue"

	err = ValidateStoragePools(context.Background(), storageDriver.managedPool,
		physicalPools, virtualPools, storageDriver, 0)

	assert.Error(t, err)

	// Negative case: Test one valid virtual with invalid value for label in pool
	storageDriver = nasDriverFactory(false, false, false, false)
	physicalPools = map[string]storage.Pool{}
	virtualPools = map[string]storage.Pool{"test": getValidOntapNASPool()}
	storageDriver.virtualPools = virtualPools
	storageDriver.physicalPools = physicalPools

	err = ValidateStoragePools(context.Background(), storageDriver.managedPool,
		physicalPools, virtualPools, storageDriver, -1)

	assert.Error(t, err)

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// Negative case: Test one valid virtual with Invalid value of SecurityStyle attribute
	storageDriver = nasDriverFactory(false, false, false, false)
	physicalPools = map[string]storage.Pool{}
	virtualPools = map[string]storage.Pool{"test": getValidOntapNASPool()}
	storageDriver.virtualPools = virtualPools
	storageDriver.physicalPools = physicalPools
	storageDriver.virtualPools["test"].InternalAttributes()[SecurityStyle] = "fakeValue"

	err = ValidateStoragePools(context.Background(), storageDriver.managedPool,
		physicalPools, virtualPools, storageDriver, 0)

	assert.Error(t, err)

	// Negative case: Test one valid virtual with empty Export Policy
	storageDriver = nasDriverFactory(false, false, false, false)
	physicalPools = map[string]storage.Pool{}
	virtualPools = map[string]storage.Pool{"test": getValidOntapNASPool()}
	storageDriver.virtualPools = virtualPools
	storageDriver.physicalPools = physicalPools
	storageDriver.virtualPools["test"].InternalAttributes()[ExportPolicy] = ""

	err = ValidateStoragePools(context.Background(), storageDriver.managedPool,
		physicalPools, virtualPools, storageDriver, 0)

	assert.Error(t, err)

	// Negative case: Test one valid virtual with Unix Permission empty
	storageDriver = nasDriverFactory(false, false, false, false)
	storageDriver.Config.NASType = sa.NFS
	physicalPools = map[string]storage.Pool{}
	virtualPools = map[string]storage.Pool{"test": getValidOntapNASPool()}
	storageDriver.virtualPools = virtualPools
	storageDriver.physicalPools = physicalPools
	storageDriver.virtualPools["test"].InternalAttributes()[UnixPermissions] = ""

	err = ValidateStoragePools(context.Background(), storageDriver.managedPool,
		physicalPools, virtualPools, storageDriver, 0)

	assert.Error(t, err)

	// Negative case: Test one valid virtual with Invalid value of Tiering policy
	storageDriver = nasDriverFactory(false, false, false, false)
	physicalPools = map[string]storage.Pool{}
	virtualPools = map[string]storage.Pool{"test": getValidOntapNASPool()}
	storageDriver.virtualPools = virtualPools
	storageDriver.physicalPools = physicalPools
	storageDriver.virtualPools["test"].InternalAttributes()[TieringPolicy] = "fakePolicy"

	err = ValidateStoragePools(context.Background(), storageDriver.managedPool,
		physicalPools, virtualPools, storageDriver, 0)

	assert.Error(t, err)

	// Negative case: Test one valid virtual with Invalid value ofskipRecoveryQueue
	storageDriver = nasDriverFactory(false, false, false, false)
	physicalPools = map[string]storage.Pool{}
	virtualPools = map[string]storage.Pool{"test": getValidOntapNASPool()}
	storageDriver.virtualPools = virtualPools
	storageDriver.physicalPools = physicalPools
	storageDriver.virtualPools["test"].InternalAttributes()[SkipRecoveryQueue] = "asdf"

	err = ValidateStoragePools(context.Background(), storageDriver.managedPool,
		physicalPools, virtualPools, storageDriver, 0)

	assert.Error(t, err)

	// Negative case: Test one valid virtual with empty value of skipRecoveryQueue
	storageDriver = nasDriverFactory(false, false, false, false)
	physicalPools = map[string]storage.Pool{}
	virtualPools = map[string]storage.Pool{"test": getValidOntapNASPool()}
	storageDriver.virtualPools = virtualPools
	storageDriver.physicalPools = physicalPools
	storageDriver.virtualPools["test"].InternalAttributes()[SkipRecoveryQueue] = ""

	err = ValidateStoragePools(context.Background(), storageDriver.managedPool,
		physicalPools, virtualPools, storageDriver, 0)

	assert.Error(t, err)

	// Negative case: Test one valid virtual with AdaptiveQosPolicy policy
	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)
	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)
	mockAPI.EXPECT().SupportsFeature(ctx, api.QosPolicies).AnyTimes().Return(false)
	storageDriver = nasDriverFactory(false, false, false, false)
	storageDriver.API = mockAPI
	physicalPools = map[string]storage.Pool{}
	virtualPools = map[string]storage.Pool{"test": getValidOntapNASPool()}
	storageDriver.virtualPools = virtualPools
	storageDriver.physicalPools = physicalPools
	storageDriver.virtualPools["test"].InternalAttributes()[AdaptiveQosPolicy] = "fake"

	err = ValidateStoragePools(context.Background(), storageDriver.managedPool,
		physicalPools, virtualPools, storageDriver, 0)

	assert.Error(t, err)

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// Negative case: Test one valid virtual with both QOS and AdaptiveQosPolicy policy set

	mockCtrl = gomock.NewController(t)
	mockAPI = mockapi.NewMockOntapAPI(mockCtrl)
	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)
	mockAPI.EXPECT().SupportsFeature(ctx, api.QosPolicies).AnyTimes().Return(true)
	storageDriver = nasDriverFactory(false, false, false, false)
	storageDriver.API = mockAPI
	physicalPools = map[string]storage.Pool{}
	virtualPools = map[string]storage.Pool{"test": getValidOntapNASPool()}
	storageDriver.virtualPools = virtualPools
	storageDriver.physicalPools = physicalPools
	storageDriver.virtualPools["test"].InternalAttributes()[QosPolicy] = "fake"
	storageDriver.virtualPools["test"].InternalAttributes()[AdaptiveQosPolicy] = "fake"

	err = ValidateStoragePools(context.Background(), storageDriver.managedPool,
		physicalPools, virtualPools, storageDriver, 0)

	assert.Error(t, err)

	// Negative case: Test to check that qtrees do not support adaptive QoS policies
	mockCtrl = gomock.NewController(t)
	mockAPI = mockapi.NewMockOntapAPI(mockCtrl)
	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)
	mockAPI.EXPECT().SupportsFeature(ctx, api.QosPolicies).AnyTimes().Return(true)
	storageDriverQtree := newNASQtreeStorageDriver(mockAPI)
	storageDriver.API = mockAPI
	physicalPools = map[string]storage.Pool{}
	virtualPools = map[string]storage.Pool{"test": getValidOntapNASPool()}
	storageDriverQtree.virtualPools = virtualPools
	storageDriverQtree.physicalPools = physicalPools
	storageDriverQtree.virtualPools["test"].InternalAttributes()[AdaptiveQosPolicy] = "fake"

	err = ValidateStoragePools(context.Background(), storageDriver.managedPool,
		physicalPools, virtualPools, storageDriverQtree, 0)

	assert.Error(t, err)

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// Positive case: Test with media type set

	storageDriver = nasDriverFactory(false, false, false, false)
	physicalPools = map[string]storage.Pool{}
	virtualPools = map[string]storage.Pool{"test": getValidOntapNASPool()}
	storageDriver.virtualPools = virtualPools
	storageDriver.physicalPools = physicalPools
	storageDriver.virtualPools["test"].InternalAttributes()[Media] = "hdd"

	err = ValidateStoragePools(context.Background(), storageDriver.managedPool,
		physicalPools, virtualPools, storageDriver, 0)

	assert.NoError(t, err)

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// Positive case: Test with Invalid media type

	storageDriver = nasDriverFactory(false, false, false, false)
	physicalPools = map[string]storage.Pool{}
	virtualPools = map[string]storage.Pool{"test": getValidOntapNASPool()}
	storageDriver.virtualPools = virtualPools
	storageDriver.physicalPools = physicalPools
	storageDriver.virtualPools["test"].InternalAttributes()[Media] = "fake"

	err = ValidateStoragePools(context.Background(), storageDriver.managedPool,
		physicalPools, virtualPools, storageDriver, 0)

	assert.NoError(t, err)

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// Negative case: Test with less size of the pool

	storageDriver = nasDriverFactory(false, false, false, false)
	physicalPools = map[string]storage.Pool{}
	virtualPools = map[string]storage.Pool{"test": getValidOntapNASPool()}
	storageDriver.virtualPools = virtualPools
	storageDriver.physicalPools = physicalPools
	storageDriver.virtualPools["test"].InternalAttributes()[Size] = "1000"

	err = ValidateStoragePools(context.Background(), storageDriver.managedPool,
		physicalPools, virtualPools, storageDriver, 0)

	assert.Error(t, err)

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// Negative case: Test with invalid value for size in pool

	storageDriver = nasDriverFactory(false, false, false, false)
	physicalPools = map[string]storage.Pool{}
	virtualPools = map[string]storage.Pool{"test": getValidOntapNASPool()}
	storageDriver.virtualPools = virtualPools
	storageDriver.physicalPools = physicalPools
	storageDriver.virtualPools["test"].InternalAttributes()[Media] = "hdd"
	storageDriver.virtualPools["test"].InternalAttributes()[Size] = "xyz"

	err = ValidateStoragePools(context.Background(), storageDriver.managedPool,
		physicalPools, virtualPools, storageDriver, 0)

	assert.Error(t, err)

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// Negative case: Test with invalid value for splitOnClone

	storageDriver = nasDriverFactory(false, false, false, false)
	physicalPools = map[string]storage.Pool{}
	virtualPools = map[string]storage.Pool{"test": getValidOntapNASPool()}
	storageDriver.virtualPools = virtualPools
	storageDriver.physicalPools = physicalPools
	storageDriver.virtualPools["test"].InternalAttributes()[SplitOnClone] = "fake"

	err = ValidateStoragePools(context.Background(), storageDriver.managedPool,
		physicalPools, virtualPools, storageDriver, 0)

	assert.Error(t, err)

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// Negative case: Test with empty value for splitOnClone

	storageDriver = nasDriverFactory(false, false, false, false)
	physicalPools = map[string]storage.Pool{}
	virtualPools = map[string]storage.Pool{"test": getValidOntapNASPool()}
	storageDriver.virtualPools = virtualPools
	storageDriver.physicalPools = physicalPools
	storageDriver.virtualPools["test"].InternalAttributes()[SplitOnClone] = ""

	err = ValidateStoragePools(context.Background(), storageDriver.managedPool,
		physicalPools, virtualPools, storageDriver, 0)

	assert.Error(t, err)

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// Negative case: Test with empty value for SpaceAllocation

	mockCtrl = gomock.NewController(t)
	mockAPI = mockapi.NewMockOntapAPI(mockCtrl)
	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)
	storageDriverSAN := newTestOntapSANDriver(vserverAdminHost, "443", vserverAggrName, true, nil, mockAPI)
	physicalPools = map[string]storage.Pool{}
	virtualPools = map[string]storage.Pool{"test": getValidOntapSANPool()}
	storageDriver.virtualPools = virtualPools
	storageDriver.physicalPools = physicalPools
	storageDriver.virtualPools["test"].InternalAttributes()[SpaceAllocation] = ""

	err = ValidateStoragePools(context.Background(), storageDriver.managedPool,
		physicalPools, virtualPools, storageDriverSAN, 0)

	assert.Error(t, err)

	// // ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// // Negative case: Test with Invalid value for SpaceAllocation

	mockCtrl = gomock.NewController(t)
	mockAPI = mockapi.NewMockOntapAPI(mockCtrl)
	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)
	mockAPI.EXPECT().IsSANOptimized().AnyTimes().Return(false)
	storageDriverSAN = newTestOntapSANDriver(vserverAdminHost, "443", vserverAggrName, true, nil, mockAPI)
	physicalPools = map[string]storage.Pool{}
	virtualPools = map[string]storage.Pool{"test": getValidOntapSANPool()}
	storageDriver.virtualPools = virtualPools
	storageDriver.physicalPools = physicalPools
	storageDriver.virtualPools["test"].InternalAttributes()[SpaceAllocation] = "fake"

	err = ValidateStoragePools(context.Background(), storageDriver.managedPool,
		physicalPools, virtualPools, storageDriverSAN, 0)

	assert.Error(t, err)

	// // ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// // Negative case: Test with empty value for FileSystemType

	mockCtrl = gomock.NewController(t)
	mockAPI = mockapi.NewMockOntapAPI(mockCtrl)
	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)
	storageDriverSAN = newTestOntapSANDriver(vserverAdminHost, "443", vserverAggrName, true, nil, mockAPI)
	physicalPools = map[string]storage.Pool{}
	virtualPools = map[string]storage.Pool{"test": getValidOntapSANPool()}
	storageDriver.virtualPools = virtualPools
	storageDriver.physicalPools = physicalPools
	storageDriver.virtualPools["test"].InternalAttributes()[FileSystemType] = ""

	err = ValidateStoragePools(context.Background(), storageDriver.managedPool,
		physicalPools, virtualPools, storageDriverSAN, 0)

	assert.Error(t, err)
	// // ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// // Negative case: Test with Invalid value for FileSystemType

	mockCtrl = gomock.NewController(t)
	mockAPI = mockapi.NewMockOntapAPI(mockCtrl)
	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)
	storageDriverSAN = newTestOntapSANDriver(vserverAdminHost, "443", vserverAggrName, true, nil, mockAPI)
	physicalPools = map[string]storage.Pool{}
	virtualPools = map[string]storage.Pool{"test": getValidOntapSANPool()}
	storageDriver.virtualPools = virtualPools
	storageDriver.physicalPools = physicalPools
	storageDriver.virtualPools["test"].InternalAttributes()[FileSystemType] = "fake"

	err = ValidateStoragePools(context.Background(), storageDriver.managedPool,
		physicalPools, virtualPools, storageDriverSAN, 0)

	assert.Error(t, err)

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// Negative case: Volume name template invalid, ontap NAS
	storageDriver = nasDriverFactory(false, false, false, false)
	physicalPools = map[string]storage.Pool{}
	pool1 := getValidOntapNASPool()
	poolAttribute := pool1.InternalAttributes()
	poolAttribute[NameTemplate] = "pool_{{.labels.Cluster}}_{{.volume.Namespac}_.volume." +
		"RequestName}}" // invalid template
	pool1.SetInternalAttributes(poolAttribute)
	pool1.SetName("test")

	virtualPools = map[string]storage.Pool{"test": pool1}
	storageDriver.virtualPools = virtualPools
	storageDriver.physicalPools = physicalPools

	err = ValidateStoragePools(context.Background(), storageDriver.managedPool,
		physicalPools, virtualPools, storageDriver, 0)

	assert.Error(t, err, "template is invalid, expected an error")

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// Negative case: label template invalid
	storageDriver = nasDriverFactory(false, false, false, false)
	physicalPools = map[string]storage.Pool{}
	storagePool := getValidOntapNASPool()

	poolAttribute = storagePool.InternalAttributes()
	poolAttribute[NameTemplate] = "pool_{{.labels.Cluster}}_{{.volume.Namespace}}_.volume.RequestName}}"
	storagePool.SetInternalAttributes(poolAttribute)
	storagePool.SetName("test")

	virtualPools = map[string]storage.Pool{"test": storagePool}
	virtualPools["test"].Attributes()["labels"] = sa.NewLabelOffer(map[string]string{
		"template": "pool_{{.labels.Cluster}}_{{.volume.Namespace}}_{{.volume.RequestName",
	})
	storageDriver.virtualPools = virtualPools
	storageDriver.physicalPools = physicalPools

	err = ValidateStoragePools(context.Background(), storageDriver.managedPool,
		physicalPools, virtualPools, storageDriver, 0)

	assert.Error(t, err, "template is invalid, expected an error")

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// Postive case: Name and label template valid
	storageDriver = nasDriverFactory(false, false, false, false)
	physicalPools = map[string]storage.Pool{}
	storagePool = getValidOntapNASPool()

	poolAttribute = storagePool.InternalAttributes()
	poolAttribute[NameTemplate] = "pool_{{.labels.Cluster}}_{{.volume.Namespace}}_.volume.RequestName}}"
	storagePool.SetInternalAttributes(poolAttribute)
	storagePool.SetName("test")

	virtualPools = map[string]storage.Pool{"test": storagePool}
	virtualPools["test"].Attributes()["labels"] = sa.NewLabelOffer(map[string]string{
		"template": "pool_{{.labels.Cluster}}_{{.volume.Namespace}}_{{.volume.RequestName}}",
	})
	storageDriver.virtualPools = virtualPools
	storageDriver.physicalPools = physicalPools

	err = ValidateStoragePools(context.Background(), storageDriver.managedPool,
		physicalPools, virtualPools, storageDriver, 0)

	assert.NoError(t, err, "template is valid, expected no error")

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// Negative case: Test with nil managed pool
	storageDriver = nasDriverFactory(false, false, false, false)
	storageDriver.managedPool = nil
	virtualPools = map[string]storage.Pool{"test": pool1}
	storageDriver.virtualPools = virtualPools
	storageDriver.physicalPools = physicalPools

	err = ValidateStoragePools(context.Background(), storageDriver.managedPool,
		physicalPools, virtualPools, storageDriver, 0)

	assert.Error(t, err, "managed pool is nil, expected an error")
}

func TestValidateStoragePools_LUKS(t *testing.T) {
	vserverAdminHost := ONTAPTEST_LOCALHOST
	vserverAggrName := ONTAPTEST_VSERVER_AGGR_NAME

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// Positive case: Test one virtual pool, LUKS and ONTAP-SAN allowed
	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)
	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)
	mockAPI.EXPECT().IsSANOptimized().AnyTimes().Return(false)
	mockAPI.EXPECT().SupportsFeature(gomock.Any(), api.BalancedPlacement).Return(false).AnyTimes()

	sanStorageDriver := newTestOntapSANDriver(vserverAdminHost, "443", vserverAggrName, false, nil, mockAPI)
	pool := getValidOntapSANPool()
	pool.InternalAttributes()[LUKSEncryption] = "true"
	physicalPools := map[string]storage.Pool{}
	virtualPools := map[string]storage.Pool{"test": pool}
	sanStorageDriver.virtualPools = virtualPools
	sanStorageDriver.physicalPools = physicalPools
	err := ValidateStoragePools(context.Background(), getManagedPool(nil), physicalPools, virtualPools, sanStorageDriver, 0)
	assert.NoError(t, err)

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// Positive case: Test one virtual pool, LUKS and ONTAP-SAN-Economy allowed
	mockCtrl = gomock.NewController(t)
	mockAPI = mockapi.NewMockOntapAPI(mockCtrl)
	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)
	mockAPI.EXPECT().IsSANOptimized().AnyTimes().Return(false)
	mockAPI.EXPECT().SupportsFeature(gomock.Any(), api.BalancedPlacement).Return(false).AnyTimes()

	sanEcoStorageDriver := newTestOntapSanEcoDriver(t, vserverAdminHost, "443", vserverAggrName, false, nil, mockAPI)
	pool = getValidOntapSANPool()
	pool.InternalAttributes()[LUKSEncryption] = "true"
	physicalPools = map[string]storage.Pool{}
	virtualPools = map[string]storage.Pool{"test": pool}
	sanEcoStorageDriver.virtualPools = virtualPools
	sanEcoStorageDriver.physicalPools = physicalPools
	err = ValidateStoragePools(context.Background(), getManagedPool(nil), physicalPools, virtualPools, sanEcoStorageDriver, 0)
	assert.NoError(t, err)

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// Negative case: Test one virtual pool, LUKS and NAS not allowed
	mockCtrl = gomock.NewController(t)
	mockAPI = mockapi.NewMockOntapAPI(mockCtrl)
	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)
	mockAPI.EXPECT().IsSANOptimized().AnyTimes().Return(false)
	mockAPI.EXPECT().SupportsFeature(gomock.Any(), api.BalancedPlacement).Return(false).AnyTimes()

	storageDriver := newTestOntapNASDriver(vserverAdminHost, "443", vserverAggrName, tridentconfig.DriverContext("CSI"),
		false, nil)
	storageDriver.API = mockAPI
	pool = getValidOntapNASPool()
	pool.InternalAttributes()[LUKSEncryption] = "true"
	physicalPools = map[string]storage.Pool{}
	virtualPools = map[string]storage.Pool{"test": pool}
	storageDriver.virtualPools = virtualPools
	storageDriver.physicalPools = physicalPools
	err = ValidateStoragePools(context.Background(), getManagedPool(nil), physicalPools, virtualPools, storageDriver, 0)
	assert.Error(t, err)

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// Negative case: Test one virtual pool, LUKS and ONTAP-SAN allowed but invalid value
	mockCtrl = gomock.NewController(t)
	mockAPI = mockapi.NewMockOntapAPI(mockCtrl)
	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)
	mockAPI.EXPECT().IsSANOptimized().AnyTimes().Return(false)
	mockAPI.EXPECT().SupportsFeature(gomock.Any(), api.BalancedPlacement).Return(false).AnyTimes()

	sanStorageDriver = newTestOntapSANDriver(vserverAdminHost, "443", vserverAggrName, false, nil, mockAPI)
	pool = getValidOntapSANPool()
	pool.InternalAttributes()[LUKSEncryption] = "invalid-not-a-bool"
	physicalPools = map[string]storage.Pool{}
	virtualPools = map[string]storage.Pool{"test": pool}
	sanStorageDriver.virtualPools = virtualPools
	sanStorageDriver.physicalPools = physicalPools
	err = ValidateStoragePools(context.Background(), getManagedPool(nil), physicalPools, virtualPools, sanStorageDriver, 0)
	assert.Error(t, err)
}

func TestValidateStoragePools_BalancedPlacement(t *testing.T) {
	vserverAdminHost := ONTAPTEST_LOCALHOST
	vserverAggrName := ONTAPTEST_VSERVER_AGGR_NAME

	nasDriverFactory := func(
		rest, disaggregated, sanOptimized, useBalancedPlacement, supportsBalancedPlacement bool,
	) *NASStorageDriver {
		storageDriver := newTestOntapNASDriver(vserverAdminHost, "443", vserverAggrName,
			tridentconfig.DriverContext("CSI"), rest, nil)
		storageDriver.managedPool.InternalAttributes()[BalancedPlacement] = strconv.FormatBool(useBalancedPlacement)
		mockCtrl := gomock.NewController(t)
		mockAPI := mockapi.NewMockOntapAPI(mockCtrl)
		storageDriver.API = mockAPI
		mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
		mockAPI.EXPECT().IsREST().AnyTimes().Return(rest)
		mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(disaggregated)
		mockAPI.EXPECT().IsSANOptimized().AnyTimes().Return(sanOptimized)
		mockAPI.EXPECT().SupportsFeature(gomock.Any(), api.BalancedPlacement).Return(supportsBalancedPlacement).AnyTimes()
		return storageDriver
	}

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// Positive case: useBalancedPlacement = true, not AFX

	storageDriver := nasDriverFactory(true, false, false, true, true)
	storageDriver.virtualPools = map[string]storage.Pool{}
	storageDriver.physicalPools = map[string]storage.Pool{}

	err := ValidateStoragePools(context.Background(), storageDriver.managedPool,
		storageDriver.physicalPools, storageDriver.virtualPools, storageDriver, 1)

	assert.NoError(t, err)

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// Negative case: useBalancedPlacement = true, not supported

	storageDriver = nasDriverFactory(true, true, false, true, false)
	storageDriver.virtualPools = map[string]storage.Pool{}
	storageDriver.physicalPools = map[string]storage.Pool{}

	err = ValidateStoragePools(context.Background(), storageDriver.managedPool,
		storageDriver.physicalPools, storageDriver.virtualPools, storageDriver, 1)

	assert.Error(t, err)

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// Negative case: useBalancedPlacement = true, not REST

	storageDriver = nasDriverFactory(false, true, false, true, true)
	storageDriver.virtualPools = map[string]storage.Pool{}
	storageDriver.physicalPools = map[string]storage.Pool{}

	err = ValidateStoragePools(context.Background(), storageDriver.managedPool,
		storageDriver.physicalPools, storageDriver.virtualPools, storageDriver, 1)

	assert.Error(t, err)

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// Negative case: useBalancedPlacement = true, AFX, aggregates specified

	storageDriver = nasDriverFactory(true, true, false, true, true)
	storageDriver.managedPool.InternalAttributes()[Aggregates] = "aggr1"
	storageDriver.virtualPools = map[string]storage.Pool{}
	storageDriver.physicalPools = map[string]storage.Pool{}

	err = ValidateStoragePools(context.Background(), storageDriver.managedPool,
		storageDriver.physicalPools, storageDriver.virtualPools, storageDriver, 1)

	assert.Error(t, err)

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// Negative case: useBalancedPlacement = true, AFX, flexgroup aggregates specified

	storageDriver = nasDriverFactory(true, true, false, true, true)
	storageDriver.Config.FlexGroupAggregateList = []string{"aggr1"}
	storageDriver.virtualPools = map[string]storage.Pool{}
	storageDriver.physicalPools = map[string]storage.Pool{}

	err = ValidateStoragePools(context.Background(), storageDriver.managedPool,
		storageDriver.physicalPools, storageDriver.virtualPools, storageDriver, 1)

	assert.Error(t, err)

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// Positive case: useBalancedPlacement = true, AFX

	storageDriver = nasDriverFactory(true, true, false, true, true)
	storageDriver.virtualPools = map[string]storage.Pool{}
	storageDriver.physicalPools = map[string]storage.Pool{}

	err = ValidateStoragePools(context.Background(), storageDriver.managedPool,
		storageDriver.physicalPools, storageDriver.virtualPools, storageDriver, 1)

	assert.NoError(t, err)

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// Positive case: useBalancedPlacement = false, not AFX

	storageDriver = nasDriverFactory(true, false, false, false, true)
	storageDriver.virtualPools = map[string]storage.Pool{}
	storageDriver.physicalPools = map[string]storage.Pool{}

	err = ValidateStoragePools(context.Background(), storageDriver.managedPool,
		storageDriver.physicalPools, storageDriver.virtualPools, storageDriver, 1)

	assert.NoError(t, err)

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// Negative case: useBalancedPlacement = false, AFX

	storageDriver = nasDriverFactory(true, true, false, false, true)
	storageDriver.virtualPools = map[string]storage.Pool{}
	storageDriver.physicalPools = map[string]storage.Pool{}

	err = ValidateStoragePools(context.Background(), storageDriver.managedPool,
		storageDriver.physicalPools, storageDriver.virtualPools, storageDriver, 1)

	assert.Error(t, err)

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// Negative case: useBalancedPlacement = true, not AFX, aggregates specified

	storageDriver = nasDriverFactory(true, false, false, true, true)
	storageDriver.managedPool.InternalAttributes()[Aggregates] = "aggr1"
	storageDriver.virtualPools = map[string]storage.Pool{}
	storageDriver.physicalPools = map[string]storage.Pool{}

	err = ValidateStoragePools(context.Background(), storageDriver.managedPool,
		storageDriver.physicalPools, storageDriver.virtualPools, storageDriver, 1)

	assert.Error(t, err)

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// Negative case: useBalancedPlacement = true, not AFX, flexgroup aggregates specified

	storageDriver = nasDriverFactory(true, false, false, true, true)
	storageDriver.Config.FlexGroupAggregateList = []string{"aggr1"}
	storageDriver.virtualPools = map[string]storage.Pool{}
	storageDriver.physicalPools = map[string]storage.Pool{}

	err = ValidateStoragePools(context.Background(), storageDriver.managedPool,
		storageDriver.physicalPools, storageDriver.virtualPools, storageDriver, 1)

	assert.Error(t, err)
	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// Negative case: useBalancedPlacement = true, not AFX, invalid BP value

	storageDriver = nasDriverFactory(true, false, false, true, true)
	storageDriver.managedPool.InternalAttributes()[BalancedPlacement] = "invalid"
	storageDriver.virtualPools = map[string]storage.Pool{}
	storageDriver.physicalPools = map[string]storage.Pool{}

	err = ValidateStoragePools(context.Background(), storageDriver.managedPool,
		storageDriver.physicalPools, storageDriver.virtualPools, storageDriver, 1)

	assert.Error(t, err)
}

func TestZapiGetSLMLifs(t *testing.T) {
	ctx := context.Background()

	ips := []string{"1.1.1.1", "2.2.2.2", "3.3.3.3", "4.4.4.4", "5.5.5.5", "6.6.6.6", "7.7.7.7", "8.8.8.8"}
	nodes := []string{"node1", "node2", "node3", "node4", "node5"}
	reportingNodes := []string{"node1", "node2"}
	ipToNodeMapping := map[string]string{
		ips[0]: nodes[0],
		ips[1]: nodes[0],
		ips[2]: nodes[1],
		ips[3]: nodes[1],
		ips[4]: nodes[2],
		ips[5]: nodes[2],
		ips[6]: nodes[3],
		ips[7]: nodes[3],
	}

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// negative case:  nil result, ensure we do not panic
	mockZapiClient := newMockZapiClient(t)
	d, err := api.NewOntapAPIZAPIFromZapiClientInterface(mockZapiClient)
	assert.Nil(t, err)
	assert.NotNil(t, d)

	returnErr := errors.New("some error")
	mockZapiClient.EXPECT().NetInterfaceGet().DoAndReturn(
		func() (*azgo.NetInterfaceGetIterResponse, error) {
			return nil, returnErr
		},
	).AnyTimes()

	result, err := d.GetSLMDataLifs(ctx, ips, reportingNodes)
	assert.Contains(t, err.Error(), returnErr.Error())
	assert.Equal(t, 0, len(result))

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// negative case:  empty result
	mockZapiClient = newMockZapiClient(t)
	d, _ = api.NewOntapAPIZAPIFromZapiClientInterface(mockZapiClient)

	mockZapiClient.EXPECT().NetInterfaceGet().DoAndReturn(
		func() (*azgo.NetInterfaceGetIterResponse, error) {
			return nil, nil
		},
	).AnyTimes()

	result, err = d.GetSLMDataLifs(ctx, ips, reportingNodes)
	assert.Nil(t, err)
	assert.Equal(t, 0, len(result))

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// negative case:  empty result
	mockZapiClient = newMockZapiClient(t)
	d, _ = api.NewOntapAPIZAPIFromZapiClientInterface(mockZapiClient)

	mockZapiClient.EXPECT().NetInterfaceGet().DoAndReturn(
		func() (*azgo.NetInterfaceGetIterResponse, error) {
			result := &azgo.NetInterfaceGetIterResponse{}
			return result, nil
		},
	).AnyTimes()

	result, err = d.GetSLMDataLifs(ctx, ips, reportingNodes)
	assert.Nil(t, err)
	assert.Equal(t, 0, len(result))

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// negative case:  empty result
	mockZapiClient = newMockZapiClient(t)
	d, _ = api.NewOntapAPIZAPIFromZapiClientInterface(mockZapiClient)

	mockZapiClient.EXPECT().NetInterfaceGet().DoAndReturn(
		func() (*azgo.NetInterfaceGetIterResponse, error) {
			result := &azgo.NetInterfaceGetIterResponse{
				Result: azgo.NetInterfaceGetIterResponseResult{},
			}
			return result, nil
		},
	).AnyTimes()

	result, err = d.GetSLMDataLifs(ctx, ips, reportingNodes)
	assert.Nil(t, err)
	assert.Equal(t, 0, len(result))

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// negative case:  empty result
	mockZapiClient = newMockZapiClient(t)
	d, _ = api.NewOntapAPIZAPIFromZapiClientInterface(mockZapiClient)

	mockZapiClient.EXPECT().NetInterfaceGet().DoAndReturn(
		func() (*azgo.NetInterfaceGetIterResponse, error) {
			result := &azgo.NetInterfaceGetIterResponse{
				Result: azgo.NetInterfaceGetIterResponseResult{
					AttributesListPtr: &azgo.NetInterfaceGetIterResponseResultAttributesList{},
				},
			}
			return result, nil
		},
	).AnyTimes()

	result, err = d.GetSLMDataLifs(ctx, ips, reportingNodes)
	assert.Nil(t, err)
	assert.Equal(t, 0, len(result))

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// negative case:  empty result
	mockZapiClient = newMockZapiClient(t)
	d, _ = api.NewOntapAPIZAPIFromZapiClientInterface(mockZapiClient)

	mockZapiClient.EXPECT().NetInterfaceGet().DoAndReturn(
		func() (*azgo.NetInterfaceGetIterResponse, error) {
			result := &azgo.NetInterfaceGetIterResponse{
				Result: azgo.NetInterfaceGetIterResponseResult{
					AttributesListPtr: &azgo.NetInterfaceGetIterResponseResultAttributesList{
						NetInterfaceInfoPtr: []azgo.NetInterfaceInfoType{},
					},
				},
			}
			return result, nil
		},
	).AnyTimes()

	result, err = d.GetSLMDataLifs(ctx, ips, reportingNodes)
	assert.Nil(t, err)
	assert.Equal(t, 0, len(result))

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// negative case:  empty result
	mockZapiClient = newMockZapiClient(t)
	d, _ = api.NewOntapAPIZAPIFromZapiClientInterface(mockZapiClient)

	mockZapiClient.EXPECT().NetInterfaceGet().DoAndReturn(
		func() (*azgo.NetInterfaceGetIterResponse, error) {
			result := &azgo.NetInterfaceGetIterResponse{
				Result: azgo.NetInterfaceGetIterResponseResult{
					AttributesListPtr: &azgo.NetInterfaceGetIterResponseResultAttributesList{
						NetInterfaceInfoPtr: []azgo.NetInterfaceInfoType{
							{},
						},
					},
				},
			}
			return result, nil
		},
	).AnyTimes()

	result, err = d.GetSLMDataLifs(ctx, ips, reportingNodes)
	assert.Nil(t, err)
	assert.Equal(t, 0, len(result))

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// negative case:  empty result when there are no reporting nodes
	mockZapiClient = newMockZapiClient(t)
	d, _ = api.NewOntapAPIZAPIFromZapiClientInterface(mockZapiClient)

	infos := []azgo.NetInterfaceInfoType{}

	for ip, node := range ipToNodeMapping {
		info := azgo.NetInterfaceInfoType{}
		info.SetCurrentNode(node)
		info.SetAddress(ip)

		infos = append(infos, info)
	}

	mockZapiClient.EXPECT().NetInterfaceGet().DoAndReturn(
		func() (*azgo.NetInterfaceGetIterResponse, error) {
			result := &azgo.NetInterfaceGetIterResponse{
				Result: azgo.NetInterfaceGetIterResponseResult{
					AttributesListPtr: &azgo.NetInterfaceGetIterResponseResultAttributesList{
						NetInterfaceInfoPtr: infos,
					},
				},
			}
			return result, nil
		},
	).AnyTimes()

	result, err = d.GetSLMDataLifs(ctx, ips, []string{})
	assert.Nil(t, err)
	assert.Equal(t, 0, len(result))

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// negative case:  empty result when the reporting nodes is nil
	mockZapiClient = newMockZapiClient(t)
	d, _ = api.NewOntapAPIZAPIFromZapiClientInterface(mockZapiClient)

	infos = []azgo.NetInterfaceInfoType{}

	for ip, node := range ipToNodeMapping {
		info := azgo.NetInterfaceInfoType{}
		info.SetCurrentNode(node)
		info.SetAddress(ip)

		infos = append(infos, info)
	}

	mockZapiClient.EXPECT().NetInterfaceGet().DoAndReturn(
		func() (*azgo.NetInterfaceGetIterResponse, error) {
			result := &azgo.NetInterfaceGetIterResponse{
				Result: azgo.NetInterfaceGetIterResponseResult{
					AttributesListPtr: &azgo.NetInterfaceGetIterResponseResultAttributesList{
						NetInterfaceInfoPtr: infos,
					},
				},
			}
			return result, nil
		},
	).AnyTimes()

	result, err = d.GetSLMDataLifs(ctx, ips, nil)
	assert.Nil(t, err)
	assert.Equal(t, 0, len(result))

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// negative case:  empty result when the ips is nil
	mockZapiClient = newMockZapiClient(t)
	d, _ = api.NewOntapAPIZAPIFromZapiClientInterface(mockZapiClient)

	infos = []azgo.NetInterfaceInfoType{}

	for ip, node := range ipToNodeMapping {
		info := azgo.NetInterfaceInfoType{}
		info.SetCurrentNode(node)
		info.SetAddress(ip)

		infos = append(infos, info)
	}

	mockZapiClient.EXPECT().NetInterfaceGet().DoAndReturn(
		func() (*azgo.NetInterfaceGetIterResponse, error) {
			result := &azgo.NetInterfaceGetIterResponse{
				Result: azgo.NetInterfaceGetIterResponseResult{
					AttributesListPtr: &azgo.NetInterfaceGetIterResponseResultAttributesList{
						NetInterfaceInfoPtr: infos,
					},
				},
			}
			return result, nil
		},
	).AnyTimes()

	result, err = d.GetSLMDataLifs(ctx, nil, reportingNodes)
	assert.Nil(t, err)
	assert.Equal(t, 0, len(result))

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// negative case:  empty result when the ips and reporting nodes are nil
	mockZapiClient = newMockZapiClient(t)
	d, _ = api.NewOntapAPIZAPIFromZapiClientInterface(mockZapiClient)

	infos = []azgo.NetInterfaceInfoType{}

	for ip, node := range ipToNodeMapping {
		info := azgo.NetInterfaceInfoType{}
		info.SetCurrentNode(node)
		info.SetAddress(ip)

		infos = append(infos, info)
	}

	mockZapiClient.EXPECT().NetInterfaceGet().DoAndReturn(
		func() (*azgo.NetInterfaceGetIterResponse, error) {
			result := &azgo.NetInterfaceGetIterResponse{
				Result: azgo.NetInterfaceGetIterResponseResult{
					AttributesListPtr: &azgo.NetInterfaceGetIterResponseResultAttributesList{
						NetInterfaceInfoPtr: infos,
					},
				},
			}
			return result, nil
		},
	).AnyTimes()

	result, err = d.GetSLMDataLifs(ctx, nil, nil)
	assert.Nil(t, err)
	assert.Equal(t, 0, len(result))

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// positive case:  should be able to return the reporting LIFs
	mockZapiClient = newMockZapiClient(t)
	d, _ = api.NewOntapAPIZAPIFromZapiClientInterface(mockZapiClient)

	infos = []azgo.NetInterfaceInfoType{}

	for ip, node := range ipToNodeMapping {
		info := azgo.NetInterfaceInfoType{}
		info.SetCurrentNode(node)
		info.SetAddress(ip)

		infos = append(infos, info)
	}

	mockZapiClient.EXPECT().NetInterfaceGet().DoAndReturn(
		func() (*azgo.NetInterfaceGetIterResponse, error) {
			result := &azgo.NetInterfaceGetIterResponse{
				Result: azgo.NetInterfaceGetIterResponseResult{
					AttributesListPtr: &azgo.NetInterfaceGetIterResponseResultAttributesList{
						NetInterfaceInfoPtr: infos,
					},
				},
			}
			return result, nil
		},
	).AnyTimes()

	result, err = d.GetSLMDataLifs(ctx, ips, reportingNodes)
	assert.Nil(t, err)
	assert.Equal(t, 4, len(result))

	assert.ElementsMatch(t, result, []string{"1.1.1.1", "2.2.2.2", "3.3.3.3", "4.4.4.4"})

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// positive case:  should be able to return the reporting LIFs when one of the reporting nodes has no LIF
	mockZapiClient = newMockZapiClient(t)
	d, _ = api.NewOntapAPIZAPIFromZapiClientInterface(mockZapiClient)

	infos = []azgo.NetInterfaceInfoType{}

	for ip, node := range ipToNodeMapping {
		info := azgo.NetInterfaceInfoType{}
		info.SetCurrentNode(node)
		info.SetAddress(ip)

		infos = append(infos, info)
	}

	mockZapiClient.EXPECT().NetInterfaceGet().DoAndReturn(
		func() (*azgo.NetInterfaceGetIterResponse, error) {
			result := &azgo.NetInterfaceGetIterResponse{
				Result: azgo.NetInterfaceGetIterResponseResult{
					AttributesListPtr: &azgo.NetInterfaceGetIterResponseResultAttributesList{
						NetInterfaceInfoPtr: infos,
					},
				},
			}
			return result, nil
		},
	).AnyTimes()

	result, err = d.GetSLMDataLifs(ctx, ips, append(reportingNodes, "node5"))
	assert.Nil(t, err)
	assert.Equal(t, 4, len(result))

	assert.ElementsMatch(t, result, []string{"1.1.1.1", "2.2.2.2", "3.3.3.3", "4.4.4.4"})

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// positive case:  should be able to return the reporting LIFs when one of the reporting nodes has no LIF
	mockZapiClient = newMockZapiClient(t)
	d, _ = api.NewOntapAPIZAPIFromZapiClientInterface(mockZapiClient)

	infos = []azgo.NetInterfaceInfoType{}

	for ip, node := range ipToNodeMapping {
		info := azgo.NetInterfaceInfoType{}
		info.SetCurrentNode(node)
		info.SetAddress(ip)

		infos = append(infos, info)
	}

	mockZapiClient.EXPECT().NetInterfaceGet().DoAndReturn(
		func() (*azgo.NetInterfaceGetIterResponse, error) {
			result := &azgo.NetInterfaceGetIterResponse{
				Result: azgo.NetInterfaceGetIterResponseResult{
					AttributesListPtr: &azgo.NetInterfaceGetIterResponseResultAttributesList{
						NetInterfaceInfoPtr: infos,
					},
				},
			}
			return result, nil
		},
	).AnyTimes()

	result, err = d.GetSLMDataLifs(ctx, append(ips, "9.9.9.9"), reportingNodes)
	assert.Nil(t, err)
	assert.Equal(t, 4, len(result))

	assert.ElementsMatch(t, result, []string{"1.1.1.1", "2.2.2.2", "3.3.3.3", "4.4.4.4"})

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// positive case:  should be able to return the reporting LIFs when net interface is missing IP
	mockZapiClient = newMockZapiClient(t)
	d, _ = api.NewOntapAPIZAPIFromZapiClientInterface(mockZapiClient)

	infos = []azgo.NetInterfaceInfoType{}

	for ip, node := range ipToNodeMapping {
		info := azgo.NetInterfaceInfoType{}
		info.SetCurrentNode(node)
		info.SetAddress(ip)

		infos = append(infos, info)
	}

	// Extra entry but without IP address
	info := azgo.NetInterfaceInfoType{}
	info.SetCurrentNode("node1")
	infos = append(infos, info)

	mockZapiClient.EXPECT().NetInterfaceGet().DoAndReturn(
		func() (*azgo.NetInterfaceGetIterResponse, error) {
			result := &azgo.NetInterfaceGetIterResponse{
				Result: azgo.NetInterfaceGetIterResponseResult{
					AttributesListPtr: &azgo.NetInterfaceGetIterResponseResultAttributesList{
						NetInterfaceInfoPtr: infos,
					},
				},
			}
			return result, nil
		},
	).AnyTimes()

	result, err = d.GetSLMDataLifs(ctx, ips, reportingNodes)
	assert.Nil(t, err)
	assert.Equal(t, 4, len(result))

	assert.ElementsMatch(t, result, []string{"1.1.1.1", "2.2.2.2", "3.3.3.3", "4.4.4.4"})

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// positive case:  should be able to return the reporting LIFs when one reporting nodes is missing
	mockZapiClient = newMockZapiClient(t)
	d, _ = api.NewOntapAPIZAPIFromZapiClientInterface(mockZapiClient)

	infos = []azgo.NetInterfaceInfoType{}

	for ip, node := range ipToNodeMapping {
		info := azgo.NetInterfaceInfoType{}
		info.SetCurrentNode(node)
		info.SetAddress(ip)

		infos = append(infos, info)
	}

	// Extra entry but without IP address
	info = azgo.NetInterfaceInfoType{}
	info.SetAddress("1.2.3.4")
	infos = append(infos, info)

	mockZapiClient.EXPECT().NetInterfaceGet().DoAndReturn(
		func() (*azgo.NetInterfaceGetIterResponse, error) {
			result := &azgo.NetInterfaceGetIterResponse{
				Result: azgo.NetInterfaceGetIterResponseResult{
					AttributesListPtr: &azgo.NetInterfaceGetIterResponseResultAttributesList{
						NetInterfaceInfoPtr: infos,
					},
				},
			}
			return result, nil
		},
	).AnyTimes()

	result, err = d.GetSLMDataLifs(ctx, append(ips, "1.2.34"), reportingNodes)
	assert.Nil(t, err)
	assert.Equal(t, 4, len(result))

	assert.ElementsMatch(t, result, []string{"1.1.1.1", "2.2.2.2", "3.3.3.3", "4.4.4.4"})
}

func TestRestGetSLMLifs(t *testing.T) {
	ctx := context.Background()

	ips := []string{"1.1.1.1", "2.2.2.2", "3.3.3.3", "4.4.4.4", "5.5.5.5", "6.6.6.6", "7.7.7.7", "8.8.8.8"}
	nodes := []string{"node1", "node2", "node3", "node4", "node5"}
	reportingNodes := []string{"node1", "node2"}
	ipToNodeMapping := map[string]string{
		ips[0]: nodes[0],
		ips[1]: nodes[0],
		ips[2]: nodes[1],
		ips[3]: nodes[1],
		ips[4]: nodes[2],
		ips[5]: nodes[2],
		ips[6]: nodes[3],
		ips[7]: nodes[3],
	}

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// negative case:  nil result, ensure we do not panic
	mockRestClient := newMockRestClient(t)
	d, err := api.NewOntapAPIRESTFromRestClientInterface(mockRestClient)
	assert.Nil(t, err)
	assert.NotNil(t, d)

	returnErr := errors.New("some error")
	mockRestClient.EXPECT().NetworkIPInterfacesList(gomock.Any()).DoAndReturn(
		func(ctx context.Context) (*networking.NetworkIPInterfacesGetOK, error) {
			return nil, returnErr
		},
	).AnyTimes()

	result, err := d.GetSLMDataLifs(ctx, ips, reportingNodes)
	assert.Contains(t, err.Error(), returnErr.Error())
	assert.Equal(t, 0, len(result))

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// negative case:  empty result
	mockRestClient = newMockRestClient(t)
	d, _ = api.NewOntapAPIRESTFromRestClientInterface(mockRestClient)

	mockRestClient.EXPECT().NetworkIPInterfacesList(gomock.Any()).DoAndReturn(
		func(ctx context.Context) (*networking.NetworkIPInterfacesGetOK, error) {
			return nil, nil
		},
	).AnyTimes()

	result, err = d.GetSLMDataLifs(ctx, ips, reportingNodes)
	assert.Nil(t, err)
	assert.Equal(t, 0, len(result))

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// negative case:  empty result
	mockRestClient = newMockRestClient(t)
	d, _ = api.NewOntapAPIRESTFromRestClientInterface(mockRestClient)

	mockRestClient.EXPECT().NetworkIPInterfacesList(gomock.Any()).DoAndReturn(
		func(ctx context.Context) (*networking.NetworkIPInterfacesGetOK, error) {
			result := &networking.NetworkIPInterfacesGetOK{}
			return result, nil
		},
	).AnyTimes()

	result, err = d.GetSLMDataLifs(ctx, ips, reportingNodes)
	assert.Nil(t, err)
	assert.Equal(t, 0, len(result))

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// negative case:  empty result
	mockRestClient = newMockRestClient(t)
	d, _ = api.NewOntapAPIRESTFromRestClientInterface(mockRestClient)

	mockRestClient.EXPECT().NetworkIPInterfacesList(gomock.Any()).DoAndReturn(
		func(ctx context.Context) (*networking.NetworkIPInterfacesGetOK, error) {
			result := &networking.NetworkIPInterfacesGetOK{
				Payload: &models.IPInterfaceResponse{},
			}
			return result, nil
		},
	).AnyTimes()

	result, err = d.GetSLMDataLifs(ctx, ips, reportingNodes)
	assert.Nil(t, err)
	assert.Equal(t, 0, len(result))

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// negative case:  empty result
	mockRestClient = newMockRestClient(t)
	d, _ = api.NewOntapAPIRESTFromRestClientInterface(mockRestClient)

	mockRestClient.EXPECT().NetworkIPInterfacesList(gomock.Any()).DoAndReturn(
		func(ctx context.Context) (*networking.NetworkIPInterfacesGetOK, error) {
			result := &networking.NetworkIPInterfacesGetOK{
				Payload: &models.IPInterfaceResponse{
					IPInterfaceResponseInlineRecords: []*models.IPInterface{},
				},
			}
			return result, nil
		},
	).AnyTimes()

	result, err = d.GetSLMDataLifs(ctx, ips, reportingNodes)
	assert.Nil(t, err)
	assert.Equal(t, 0, len(result))

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// negative case:  empty result
	mockRestClient = newMockRestClient(t)
	d, _ = api.NewOntapAPIRESTFromRestClientInterface(mockRestClient)

	mockRestClient.EXPECT().NetworkIPInterfacesList(gomock.Any()).DoAndReturn(
		func(ctx context.Context) (*networking.NetworkIPInterfacesGetOK, error) {
			result := &networking.NetworkIPInterfacesGetOK{
				Payload: &models.IPInterfaceResponse{
					IPInterfaceResponseInlineRecords: []*models.IPInterface{},
				},
			}
			return result, nil
		},
	).AnyTimes()

	result, err = d.GetSLMDataLifs(ctx, ips, reportingNodes)
	assert.Nil(t, err)
	assert.Equal(t, 0, len(result))

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// negative case:  empty result when there are no reporting nodes
	mockRestClient = newMockRestClient(t)
	d, _ = api.NewOntapAPIRESTFromRestClientInterface(mockRestClient)

	infos := []*models.IPInterface{}

	for ip, node := range ipToNodeMapping {
		info := &models.IPInterface{
			Location: &models.IPInterfaceInlineLocation{
				Node: &models.IPInterfaceInlineLocationInlineNode{
					Name: new(node),
				},
			},
			IP: &models.IPInfo{
				Address: new(models.IPAddress(ip)),
			},
		}

		infos = append(infos, info)
	}

	mockRestClient.EXPECT().NetworkIPInterfacesList(gomock.Any()).DoAndReturn(
		func(ctx context.Context) (*networking.NetworkIPInterfacesGetOK, error) {
			result := &networking.NetworkIPInterfacesGetOK{
				Payload: &models.IPInterfaceResponse{
					IPInterfaceResponseInlineRecords: infos,
				},
			}
			return result, nil
		},
	).AnyTimes()

	result, err = d.GetSLMDataLifs(ctx, ips, []string{})
	assert.Nil(t, err)
	assert.Equal(t, 0, len(result))

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// negative case:  empty result when the reporting nodes is nil
	mockRestClient = newMockRestClient(t)
	d, _ = api.NewOntapAPIRESTFromRestClientInterface(mockRestClient)

	infos = []*models.IPInterface{}

	for ip, node := range ipToNodeMapping {
		info := &models.IPInterface{
			Location: &models.IPInterfaceInlineLocation{
				Node: &models.IPInterfaceInlineLocationInlineNode{
					Name: new(node),
				},
			},
			IP: &models.IPInfo{
				Address: new(models.IPAddress(ip)),
			},
		}

		infos = append(infos, info)
	}

	mockRestClient.EXPECT().NetworkIPInterfacesList(gomock.Any()).DoAndReturn(
		func(ctx context.Context) (*networking.NetworkIPInterfacesGetOK, error) {
			result := &networking.NetworkIPInterfacesGetOK{
				Payload: &models.IPInterfaceResponse{
					IPInterfaceResponseInlineRecords: infos,
				},
			}
			return result, nil
		},
	).AnyTimes()

	result, err = d.GetSLMDataLifs(ctx, ips, nil)
	assert.Nil(t, err)
	assert.Equal(t, 0, len(result))

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// negative case:  empty result when the ips is nil
	mockRestClient = newMockRestClient(t)
	d, _ = api.NewOntapAPIRESTFromRestClientInterface(mockRestClient)

	infos = []*models.IPInterface{}

	for ip, node := range ipToNodeMapping {
		info := &models.IPInterface{
			Location: &models.IPInterfaceInlineLocation{
				Node: &models.IPInterfaceInlineLocationInlineNode{
					Name: new(node),
				},
			},
			IP: &models.IPInfo{
				Address: new(models.IPAddress(ip)),
			},
		}

		infos = append(infos, info)
	}

	mockRestClient.EXPECT().NetworkIPInterfacesList(gomock.Any()).DoAndReturn(
		func(ctx context.Context) (*networking.NetworkIPInterfacesGetOK, error) {
			result := &networking.NetworkIPInterfacesGetOK{
				Payload: &models.IPInterfaceResponse{
					IPInterfaceResponseInlineRecords: infos,
				},
			}
			return result, nil
		},
	).AnyTimes()

	result, err = d.GetSLMDataLifs(ctx, nil, reportingNodes)
	assert.Nil(t, err)
	assert.Equal(t, 0, len(result))

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// negative case:  empty result when the ips and reporting nodes are nil
	mockRestClient = newMockRestClient(t)
	d, _ = api.NewOntapAPIRESTFromRestClientInterface(mockRestClient)

	infos = []*models.IPInterface{}

	for ip, node := range ipToNodeMapping {
		info := &models.IPInterface{
			Location: &models.IPInterfaceInlineLocation{
				Node: &models.IPInterfaceInlineLocationInlineNode{
					Name: new(node),
				},
			},
			IP: &models.IPInfo{
				Address: new(models.IPAddress(ip)),
			},
		}

		infos = append(infos, info)
	}

	mockRestClient.EXPECT().NetworkIPInterfacesList(gomock.Any()).DoAndReturn(
		func(ctx context.Context) (*networking.NetworkIPInterfacesGetOK, error) {
			result := &networking.NetworkIPInterfacesGetOK{
				Payload: &models.IPInterfaceResponse{
					IPInterfaceResponseInlineRecords: infos,
				},
			}
			return result, nil
		},
	).AnyTimes()

	result, err = d.GetSLMDataLifs(ctx, nil, nil)
	assert.Nil(t, err)
	assert.Equal(t, 0, len(result))

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// positive case:  should be able to return the reporting LIFs
	mockRestClient = newMockRestClient(t)
	d, _ = api.NewOntapAPIRESTFromRestClientInterface(mockRestClient)

	infos = []*models.IPInterface{}

	for ip, node := range ipToNodeMapping {
		info := &models.IPInterface{
			Location: &models.IPInterfaceInlineLocation{
				Node: &models.IPInterfaceInlineLocationInlineNode{
					Name: new(node),
				},
			},
			IP: &models.IPInfo{
				Address: new(models.IPAddress(ip)),
			},
		}

		infos = append(infos, info)
	}

	mockRestClient.EXPECT().NetworkIPInterfacesList(gomock.Any()).DoAndReturn(
		func(ctx context.Context) (*networking.NetworkIPInterfacesGetOK, error) {
			result := &networking.NetworkIPInterfacesGetOK{
				Payload: &models.IPInterfaceResponse{
					IPInterfaceResponseInlineRecords: infos,
				},
			}
			return result, nil
		},
	).AnyTimes()

	result, err = d.GetSLMDataLifs(ctx, ips, reportingNodes)
	assert.Nil(t, err)
	assert.Equal(t, 4, len(result))

	assert.ElementsMatch(t, result, []string{"1.1.1.1", "2.2.2.2", "3.3.3.3", "4.4.4.4"})

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// positive case:  should be able to return the reporting LIFs when one of the reporting nodes has no LIF
	mockRestClient = newMockRestClient(t)
	d, _ = api.NewOntapAPIRESTFromRestClientInterface(mockRestClient)

	infos = []*models.IPInterface{}

	for ip, node := range ipToNodeMapping {
		info := &models.IPInterface{
			Location: &models.IPInterfaceInlineLocation{
				Node: &models.IPInterfaceInlineLocationInlineNode{
					Name: new(node),
				},
			},
			IP: &models.IPInfo{
				Address: new(models.IPAddress(ip)),
			},
		}

		infos = append(infos, info)
	}

	mockRestClient.EXPECT().NetworkIPInterfacesList(gomock.Any()).DoAndReturn(
		func(ctx context.Context) (*networking.NetworkIPInterfacesGetOK, error) {
			result := &networking.NetworkIPInterfacesGetOK{
				Payload: &models.IPInterfaceResponse{
					IPInterfaceResponseInlineRecords: infos,
				},
			}
			return result, nil
		},
	).AnyTimes()

	result, err = d.GetSLMDataLifs(ctx, ips, append(reportingNodes, "node5"))
	assert.Nil(t, err)
	assert.Equal(t, 4, len(result))

	assert.ElementsMatch(t, result, []string{"1.1.1.1", "2.2.2.2", "3.3.3.3", "4.4.4.4"})

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// positive case:  should be able to return the reporting LIFs when one of the reporting nodes has no LIF
	mockRestClient = newMockRestClient(t)
	d, _ = api.NewOntapAPIRESTFromRestClientInterface(mockRestClient)

	infos = []*models.IPInterface{}

	for ip, node := range ipToNodeMapping {
		info := &models.IPInterface{
			Location: &models.IPInterfaceInlineLocation{
				Node: &models.IPInterfaceInlineLocationInlineNode{
					Name: new(node),
				},
			},
			IP: &models.IPInfo{
				Address: new(models.IPAddress(ip)),
			},
		}

		infos = append(infos, info)
	}

	mockRestClient.EXPECT().NetworkIPInterfacesList(gomock.Any()).DoAndReturn(
		func(ctx context.Context) (*networking.NetworkIPInterfacesGetOK, error) {
			result := &networking.NetworkIPInterfacesGetOK{
				Payload: &models.IPInterfaceResponse{
					IPInterfaceResponseInlineRecords: infos,
				},
			}
			return result, nil
		},
	).AnyTimes()

	result, err = d.GetSLMDataLifs(ctx, append(ips, "9.9.9.9"), reportingNodes)
	assert.Nil(t, err)
	assert.Equal(t, 4, len(result))

	assert.ElementsMatch(t, result, []string{"1.1.1.1", "2.2.2.2", "3.3.3.3", "4.4.4.4"})

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// positive case:  should be able to return the reporting LIFs when net interface is missing IP
	mockRestClient = newMockRestClient(t)
	d, _ = api.NewOntapAPIRESTFromRestClientInterface(mockRestClient)

	infos = []*models.IPInterface{}

	for ip, node := range ipToNodeMapping {
		info := &models.IPInterface{
			Location: &models.IPInterfaceInlineLocation{
				Node: &models.IPInterfaceInlineLocationInlineNode{
					Name: new(node),
				},
			},
			IP: &models.IPInfo{
				Address: new(models.IPAddress(ip)),
			},
		}

		infos = append(infos, info)
	}

	// Extra entry but without IP address
	info := &models.IPInterface{
		Location: &models.IPInterfaceInlineLocation{
			Node: &models.IPInterfaceInlineLocationInlineNode{
				Name: new("node1"),
			},
		},
	}
	infos = append(infos, info)

	mockRestClient.EXPECT().NetworkIPInterfacesList(gomock.Any()).DoAndReturn(
		func(ctx context.Context) (*networking.NetworkIPInterfacesGetOK, error) {
			result := &networking.NetworkIPInterfacesGetOK{
				Payload: &models.IPInterfaceResponse{
					IPInterfaceResponseInlineRecords: infos,
				},
			}
			return result, nil
		},
	).AnyTimes()

	result, err = d.GetSLMDataLifs(ctx, ips, reportingNodes)
	assert.Nil(t, err)
	assert.Equal(t, 4, len(result))

	assert.ElementsMatch(t, result, []string{"1.1.1.1", "2.2.2.2", "3.3.3.3", "4.4.4.4"})

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// positive case:  should be able to return the reporting LIFs when one reporting nodes is missing
	mockRestClient = newMockRestClient(t)
	d, _ = api.NewOntapAPIRESTFromRestClientInterface(mockRestClient)

	infos = []*models.IPInterface{}

	for ip, node := range ipToNodeMapping {
		info := &models.IPInterface{
			Location: &models.IPInterfaceInlineLocation{
				Node: &models.IPInterfaceInlineLocationInlineNode{
					Name: new(node),
				},
			},
			IP: &models.IPInfo{
				Address: new(models.IPAddress(ip)),
			},
		}

		infos = append(infos, info)
	}

	// Extra entry but without IP address
	info = &models.IPInterface{
		IP: &models.IPInfo{
			Address: new(models.IPAddress("1.2.3.4")),
		},
	}
	infos = append(infos, info)

	mockRestClient.EXPECT().NetworkIPInterfacesList(gomock.Any()).DoAndReturn(
		func(ctx context.Context) (*networking.NetworkIPInterfacesGetOK, error) {
			result := &networking.NetworkIPInterfacesGetOK{
				Payload: &models.IPInterfaceResponse{
					IPInterfaceResponseInlineRecords: infos,
				},
			}
			return result, nil
		},
	).AnyTimes()

	result, err = d.GetSLMDataLifs(ctx, append(ips, "1.2.3.4"), reportingNodes)
	assert.Nil(t, err)
	assert.Equal(t, 4, len(result))

	assert.ElementsMatch(t, result, []string{"1.1.1.1", "2.2.2.2", "3.3.3.3", "4.4.4.4"})
}

func TestConstructOntapNASVolumeAccessPath_SecureSMBDisabled(t *testing.T) {
	ctx := context.Background()

	volConfig := &storage.VolumeConfig{
		InternalName:     "vol",
		SecureSMBEnabled: false,
	}

	tests := []struct {
		smbShare     string
		volName      string
		protocol     string
		expectedPath string
	}{
		{"test_share", "/vol", "smb", "\\test_share\\vol"},
		{"", "/vol", "smb", "\\vol"},
		{"", "/vol", "nfs", "/vol"},
		{"", "/vol1", "nfs", "/vol1"},
	}

	for _, test := range tests {
		t.Run(test.smbShare, func(t *testing.T) {
			result := ConstructOntapNASVolumeAccessPath(ctx, test.smbShare, test.volName, volConfig, test.protocol)
			assert.Equal(t, test.expectedPath, result, "the constructed Ontap-NAS volume access path is incorrect")
		})
	}
}

func TestConstructOntapNASVolumeAccessPath_SecureSMBEnabled(t *testing.T) {
	ctx := context.Background()

	volConfig := &storage.VolumeConfig{
		InternalName:     "vol",
		SecureSMBEnabled: true,
	}

	tests := []struct {
		smbShare     string
		volName      string
		protocol     string
		expectedPath string
	}{
		{"test_share", "/vol", "smb", "\\vol"},
		{"", "/vol", "smb", "\\vol"},
	}

	for _, test := range tests {
		t.Run(test.smbShare, func(t *testing.T) {
			result := ConstructOntapNASVolumeAccessPath(ctx, test.smbShare, test.volName, volConfig, test.protocol)
			assert.Equal(t, test.expectedPath, result, "the constructed Ontap-NAS volume access path is incorrect")
		})
	}
}

func TestConstructOntapNASVolumeAccessPath_ROClone(t *testing.T) {
	ctx := context.Background()

	volConfig := &storage.VolumeConfig{
		InternalName:              "vol",
		ReadOnlyClone:             true,
		CloneSourceVolumeInternal: "sourceVol",
		CloneSourceSnapshot:       "snapshot-abcd-1234-wxyz",
	}

	tests := []struct {
		smbShare     string
		protocol     string
		expectedPath string
	}{
		{"test_share", "smb", "\\test_share\\sourceVol\\~snapshot\\snapshot-abcd-1234-wxyz"},
		{"", "smb", "\\sourceVol\\~snapshot\\snapshot-abcd-1234-wxyz"},
		{"", "nfs", "/sourceVol/.snapshot/snapshot-abcd-1234-wxyz"},
	}

	for _, test := range tests {
		t.Run(test.smbShare, func(t *testing.T) {
			result := ConstructOntapNASVolumeAccessPath(ctx, test.smbShare, "/vol", volConfig, test.protocol)
			assert.Equal(t, test.expectedPath, result, "the constructed Ontap-NAS volume access path is incorrect")
		})
	}
}

func TestConstructOntapNASVolumeAccessPath_ROCloneSecureSMBEnabled(t *testing.T) {
	ctx := context.Background()

	volConfig := &storage.VolumeConfig{
		InternalName:              "vol",
		ReadOnlyClone:             true,
		CloneSourceVolumeInternal: "sourceVol",
		CloneSourceSnapshot:       "snapshot-abcd-1234-wxyz",
		SecureSMBEnabled:          true,
	}

	tests := []struct {
		smbShare     string
		protocol     string
		expectedPath string
	}{
		{"test_share", "smb", "\\vol\\~snapshot\\snapshot-abcd-1234-wxyz"},
		{"", "smb", "\\vol\\~snapshot\\snapshot-abcd-1234-wxyz"},
	}

	for _, test := range tests {
		t.Run(test.smbShare, func(t *testing.T) {
			result := ConstructOntapNASVolumeAccessPath(ctx, test.smbShare, "/vol", volConfig, test.protocol)
			assert.Equal(t, test.expectedPath, result, "the constructed Ontap-NAS volume access path is incorrect")
		})
	}
}

func TestConstructOntapNASVolumeAccessPath_ImportSecureSMBEnabled(t *testing.T) {
	ctx := context.Background()

	volConfig := &storage.VolumeConfig{
		InternalName:       "vol",
		ImportOriginalName: "testVolImport",
		SecureSMBEnabled:   true,
	}

	tests := []struct {
		smbShare     string
		volName      string
		protocol     string
		expectedPath string
	}{
		{"test_share", "/vol", "smb", "\\vol"},
		{"", "/vol", "smb", "\\vol"},
	}

	for _, test := range tests {
		t.Run(test.smbShare, func(t *testing.T) {
			result := ConstructOntapNASVolumeAccessPath(ctx, test.smbShare, test.volName, volConfig, test.protocol)
			assert.Equal(t, test.expectedPath, result, "the constructed Ontap-NAS volume access path is incorrect")
		})
	}
}

func TestConstructOntapNASFlexGroupSMBVolumePath(t *testing.T) {
	ctx := context.Background()

	tests := []struct {
		smbShare     string
		expectedPath string
	}{
		{"test_share", "\\test_sharevol"},
		{"", "vol"},
	}

	for _, test := range tests {
		t.Run(test.smbShare, func(t *testing.T) {
			result := ConstructOntapNASFlexGroupSMBVolumePath(ctx, test.smbShare, "vol")
			assert.Equal(t, test.expectedPath, result, "the constructed  Ontap-NAS-QTree SMB volume access path is incorrect")
		})
	}
}

func TestConstructOntapNASQTreeVolumePath(t *testing.T) {
	ctx := context.Background()

	tests := []struct {
		smbShare     string
		flexvol      string
		volConfig    *storage.VolumeConfig
		protocol     string
		expectedPath string
	}{
		{
			"test_share",
			"flex-vol",
			&storage.VolumeConfig{
				Name:                      "pvc-vol",
				InternalName:              "trident_pvc_vol",
				CloneSourceVolumeInternal: "cloneSourceInternal",
				CloneSourceSnapshot:       "sourceSnapShot",
				ReadOnlyClone:             false,
			},
			sa.SMB,
			"\\test_share\\flex-vol\\trident_pvc_vol",
		},
		{
			"",
			"flex-vol",
			&storage.VolumeConfig{
				Name:                      "volumeConfig",
				InternalName:              "trident_pvc_vol",
				CloneSourceVolumeInternal: "cloneSourceInternal",
				CloneSourceSnapshot:       "sourceSnapShot",
				ReadOnlyClone:             false,
			},
			sa.SMB,
			"\\flex-vol\\trident_pvc_vol",
		},
		{
			"test_share",
			"flex-vol",
			&storage.VolumeConfig{
				Name:                      "volumeConfig",
				InternalName:              "trident_pvc_vol",
				CloneSourceVolumeInternal: "cloneSourceInternal",
				CloneSourceSnapshot:       "sourceSnapShot",
				ReadOnlyClone:             true,
			},
			sa.SMB,
			"\\test_share\\flex-vol\\cloneSourceInternal\\~snapshot\\sourceSnapShot",
		},
		{
			"",
			"flex-vol",
			&storage.VolumeConfig{
				Name:                      "volumeConfig",
				InternalName:              "trident_pvc_vol",
				CloneSourceVolumeInternal: "cloneSourceInternal",
				CloneSourceSnapshot:       "sourceSnapShot",
				ReadOnlyClone:             true,
			},
			sa.SMB,
			"\\flex-vol\\cloneSourceInternal\\~snapshot\\sourceSnapShot",
		},
		{
			"test_share",
			"flex-vol",
			&storage.VolumeConfig{
				Name:                      "pvc-vol",
				InternalName:              "trident_pvc_vol",
				CloneSourceVolumeInternal: "cloneSourceInternal",
				CloneSourceSnapshot:       "sourceSnapShot",
				ReadOnlyClone:             false,
			},
			sa.NFS,
			"/flex-vol/trident_pvc_vol",
		},
		{
			"test_share",
			"flex-vol",
			&storage.VolumeConfig{
				Name:                      "pvc-vol",
				InternalName:              "trident_pvc_vol",
				CloneSourceVolumeInternal: "cloneSourceInternal",
				CloneSourceSnapshot:       "sourceSnapShot",
				ReadOnlyClone:             true,
			},
			sa.NFS,
			"/flex-vol/cloneSourceInternal/.snapshot/sourceSnapShot",
		},
	}

	for _, test := range tests {
		t.Run(test.smbShare, func(t *testing.T) {
			result := ConstructOntapNASQTreeVolumePath(ctx, test.smbShare, "flex-vol", test.volConfig, test.protocol)
			assert.Equal(t, test.expectedPath, result, "the constructed Ontap-NAS-QTree SMB volume path is incorrect")
		})
	}
}

func TestConstructOntapNASQTreeVolumePath_SecureSMBEnabled(t *testing.T) {
	ctx := context.Background()

	tests := []struct {
		smbShare     string
		flexvol      string
		volConfig    *storage.VolumeConfig
		protocol     string
		expectedPath string
	}{
		{
			"test_share",
			"flex-vol",
			&storage.VolumeConfig{
				Name:                      "pvc-vol",
				InternalName:              "trident_pvc_vol",
				CloneSourceVolumeInternal: "cloneSourceInternal",
				CloneSourceSnapshot:       "sourceSnapShot",
				ReadOnlyClone:             false,
				SecureSMBEnabled:          true,
			},
			sa.SMB,
			"\\trident_pvc_vol",
		},
		{
			"",
			"flex-vol",
			&storage.VolumeConfig{
				Name:                      "volumeConfig",
				InternalName:              "trident_pvc_vol",
				CloneSourceVolumeInternal: "cloneSourceInternal",
				CloneSourceSnapshot:       "sourceSnapShot",
				ReadOnlyClone:             false,
				SecureSMBEnabled:          true,
			},
			sa.SMB,
			"\\trident_pvc_vol",
		},
		{
			"test_share",
			"flex-vol",
			&storage.VolumeConfig{
				Name:                      "volumeConfig",
				InternalName:              "trident_pvc_vol",
				CloneSourceVolumeInternal: "cloneSourceInternal",
				CloneSourceSnapshot:       "sourceSnapShot",
				ReadOnlyClone:             true,
				SecureSMBEnabled:          true,
			},
			sa.SMB,
			"\\trident_pvc_vol\\~snapshot\\sourceSnapShot",
		},
		{
			"",
			"flex-vol",
			&storage.VolumeConfig{
				Name:                      "volumeConfig",
				InternalName:              "trident_pvc_vol",
				CloneSourceVolumeInternal: "cloneSourceInternal",
				CloneSourceSnapshot:       "sourceSnapShot",
				ReadOnlyClone:             true,
				SecureSMBEnabled:          true,
			},
			sa.SMB,
			"\\trident_pvc_vol\\~snapshot\\sourceSnapShot",
		},
	}

	for _, test := range tests {
		t.Run(test.smbShare, func(t *testing.T) {
			result := ConstructOntapNASQTreeVolumePath(ctx, test.smbShare, "flex-vol", test.volConfig, test.protocol)
			assert.Equal(t, test.expectedPath, result, "unable to construct Ontap-NAS-QTree SMB volume path")
		})
	}
}

func TestEnsureNodeAccess(t *testing.T) {
	// Test 1 - Positive flow

	ctx := context.Background()
	ontapConfig := newOntapStorageDriverConfig()
	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)
	mockAPI.EXPECT().ExportPolicyExists(ctx, "trident-fakeUUID").AnyTimes().Return(true, nil)
	volInfo := &tridentmodels.VolumePublishInfo{
		BackendUUID: "fakeUUID",
	}

	err := ensureNodeAccess(ctx, volInfo, mockAPI, ontapConfig)

	assert.NoError(t, err)

	// Test 2 - Test When policy doesn't exist

	mockAPI = mockapi.NewMockOntapAPI(mockCtrl)
	mockRestClient := newMockRestClient(t)
	mockRestClient.EXPECT().SvmGetByName(ctx, gomock.Any()).AnyTimes()
	mockRestClient.EXPECT().SvmList(ctx, gomock.Any()).AnyTimes()
	mockAPI.EXPECT().ExportPolicyExists(ctx, "trident-fakeUUID").AnyTimes().Return(false, nil)

	volInfo = &tridentmodels.VolumePublishInfo{
		BackendUUID: "fakeUUID",
	}

	err = ensureNodeAccess(ctx, volInfo, mockAPI, ontapConfig)

	assert.NoError(t, err)

	// Test-3, Negative Test when ExportPolicyExists returns error

	mockRestClient = newMockRestClient(t)
	mockAPI = mockapi.NewMockOntapAPI(mockCtrl)
	mockRestClient.EXPECT().SvmGetByName(ctx, gomock.Any()).AnyTimes()
	mockRestClient.EXPECT().SvmList(ctx, gomock.Any()).AnyTimes()
	mockAPI.EXPECT().ExportPolicyExists(ctx, "trident-fakeUUID").AnyTimes().Return(false,
		errors.New("Error returned while checking policy"))

	volInfo = &tridentmodels.VolumePublishInfo{
		BackendUUID: "fakeUUID",
	}

	err = ensureNodeAccess(ctx, volInfo, mockAPI, ontapConfig)

	assert.Error(t, err)
}

func TestRemoveExportPolicyRules_Success(t *testing.T) {
	ctx := context.TODO()
	mockAPI := newMockOntapAPI(t)
	exportPolicy := "testPolicy"
	// When publishInfo.Nodes is nil, ALL rules are removed (empty volume cleanup)
	publishInfo := &tridentmodels.VolumePublishInfo{
		HostIP: []string{"1.1.1.1", "1.1.1.2"},
		Nodes:  nil, // This triggers "remove all rules" logic
	}

	mockAPI.EXPECT().ExportRuleList(ctx, exportPolicy).Return(map[int]string{1: "1.1.1.1", 2: "1.1.1.2"}, nil)
	mockAPI.EXPECT().ExportRuleDestroy(ctx, exportPolicy, 1).Return(nil)
	mockAPI.EXPECT().ExportRuleDestroy(ctx, exportPolicy, 2).Return(nil)

	err := removeExportPolicyRules(ctx, exportPolicy, publishInfo, mockAPI)
	assert.NoError(t, err)
}

func TestRemoveExportPolicyRules_ErrorInList(t *testing.T) {
	ctx := context.TODO()
	mockAPI := newMockOntapAPI(t)
	exportPolicy := "testPolicy"
	publishInfo := &tridentmodels.VolumePublishInfo{HostIP: []string{"1.1.1.1"}}
	fakeErr := errors.New("fake error")

	mockAPI.EXPECT().ExportRuleList(ctx, exportPolicy).Return(nil, fakeErr)
	mockAPI.EXPECT().ExportRuleDestroy(ctx, exportPolicy, gomock.Any()).Times(0)

	err := removeExportPolicyRules(ctx, exportPolicy, publishInfo, mockAPI)
	assert.Error(t, err)
	assert.Equal(t, fakeErr, err)
}

func TestRemoveExportPolicyRules_ErrorInFirstDestroy(t *testing.T) {
	ctx := context.TODO()
	mockAPI := newMockOntapAPI(t)
	exportPolicy := "testPolicy"
	publishInfo := &tridentmodels.VolumePublishInfo{HostIP: []string{"1.1.1.1", "2.2.2.2"}}
	fakeErr := errors.New("fake destroy error")

	mockAPI.EXPECT().ExportRuleList(ctx, exportPolicy).Return(map[int]string{1: "1.1.1.1", 2: "2.2.2.2"}, nil)
	mockAPI.EXPECT().ExportRuleDestroy(ctx, exportPolicy, 1).Return(fakeErr)
	mockAPI.EXPECT().ExportRuleDestroy(ctx, exportPolicy, 2).Return(nil)

	err := removeExportPolicyRules(ctx, exportPolicy, publishInfo, mockAPI)
	assert.NoError(t, err)
}

func TestRemoveExportPolicyRules_NoMatchingRules(t *testing.T) {
	ctx := context.TODO()
	mockAPI := newMockOntapAPI(t)
	exportPolicy := "testPolicy"
	publishInfo := &tridentmodels.VolumePublishInfo{
		HostIP: []string{"1.1.1.1"},
		Nodes: []*tridentmodels.Node{
			createTestNode("active-node", []string{"2.2.2.2"}), // Active node has different IP
		},
	}

	existingRules := map[int]string{1: "2.2.2.2"}
	mockAPI.EXPECT().ExportRuleList(ctx, exportPolicy).Return(existingRules, nil)
	mockAPI.EXPECT().ExportRuleDestroy(ctx, exportPolicy, gomock.Any()).Times(0)
	mockAPI.EXPECT().ExportRuleList(ctx, exportPolicy).Return(existingRules, nil)

	err := removeExportPolicyRules(ctx, exportPolicy, publishInfo, mockAPI)
	assert.NoError(t, err)
}

func TestRemoveExportPolicyRules_AllIPsMatchInZapiRule(t *testing.T) {
	ctx := context.TODO()
	mockAPI := newMockOntapAPI(t)
	exportPolicy := "testPolicy"
	publishInfo := &tridentmodels.VolumePublishInfo{
		HostIP: []string{"1.1.1.2", "1.1.1.1"},
		Nodes: []*tridentmodels.Node{
			createTestNode("active-node-1", []string{"1.1.1.1"}),
			createTestNode("active-node-2", []string{"1.1.1.2"}),
		},
	}

	existingRules := map[int]string{1: "1.1.1.1, 1.1.1.2"}
	mockAPI.EXPECT().ExportRuleList(ctx, exportPolicy).Return(existingRules, nil)
	mockAPI.EXPECT().ExportRuleDestroy(ctx, exportPolicy, gomock.Any()).Times(0)
	mockAPI.EXPECT().ExportRuleList(ctx, exportPolicy).Return(existingRules, nil)

	err := removeExportPolicyRules(ctx, exportPolicy, publishInfo, mockAPI)
	assert.NoError(t, err)
}

func TestRemoveExportPolicyRules_DuplicateIPsMatchInZapiRule(t *testing.T) {
	ctx := context.TODO()
	mockAPI := newMockOntapAPI(t)
	exportPolicy := "testPolicy"
	publishInfo := &tridentmodels.VolumePublishInfo{
		HostIP: []string{"1.1.1.1", "1.1.1.2"},
		Nodes: []*tridentmodels.Node{
			createTestNode("active-node-1", []string{"1.1.1.1"}),
			createTestNode("active-node-2", []string{"1.1.1.2"}),
		},
	}

	existingRules := map[int]string{
		1: "1.1.1.1, 1.1.1.2", // Contains both active node IPs → PRESERVE
		2: "1.1.1.2, 1.1.1.1", // Same IPs, different order → PRESERVE
		3: "3.3.3.3",          // Inactive IP → REMOVE
	}
	finalRules := map[int]string{
		1: "1.1.1.1, 1.1.1.2", // Preserved
		2: "1.1.1.2, 1.1.1.1", // Preserved (duplicate content is OK)
		// Rule 3 removed
	}

	mockAPI.EXPECT().ExportRuleList(ctx, exportPolicy).Return(existingRules, nil)
	mockAPI.EXPECT().ExportRuleDestroy(ctx, exportPolicy, 3).Return(nil)
	mockAPI.EXPECT().ExportRuleList(ctx, exportPolicy).Return(finalRules, nil)

	err := removeExportPolicyRules(ctx, exportPolicy, publishInfo, mockAPI)
	assert.NoError(t, err)
}

func TestRemoveExportPolicyRules_OneIPMatchInZapiRule(t *testing.T) {
	ctx := context.TODO()
	mockAPI := newMockOntapAPI(t)
	exportPolicy := "testPolicy"
	publishInfo := &tridentmodels.VolumePublishInfo{
		HostIP: []string{"1.1.1.2"}, // Departing node
		Nodes: []*tridentmodels.Node{
			createTestNode("active-node-1", []string{"1.1.1.1"}),
			createTestNode("active-node-2", []string{"1.1.1.2"}),
		},
	}

	// Rule contains both active node IPs, so it should be PRESERVED
	existingRules := map[int]string{1: "1.1.1.1, 1.1.1.2"}
	finalRules := map[int]string{1: "1.1.1.1, 1.1.1.2"} // Same rules (preserved)

	mockAPI.EXPECT().ExportRuleList(ctx, exportPolicy).Return(existingRules, nil)
	mockAPI.EXPECT().ExportRuleDestroy(ctx, exportPolicy, gomock.Any()).Times(0)
	mockAPI.EXPECT().ExportRuleList(ctx, exportPolicy).Return(finalRules, nil)

	err := removeExportPolicyRules(ctx, exportPolicy, publishInfo, mockAPI)
	assert.NoError(t, err)
}

func TestRemoveExportPolicyRules_NoIPMatchInZapiRule(t *testing.T) {
	ctx := context.TODO()
	mockAPI := newMockOntapAPI(t)
	exportPolicy := "testPolicy"
	publishInfo := &tridentmodels.VolumePublishInfo{HostIP: []string{"2.2.2.2", "2.2.2.3"}}

	mockAPI.EXPECT().ExportRuleList(ctx, exportPolicy).Return(map[int]string{1: "1.1.1.1, 1.1.1.2"}, nil)
	mockAPI.EXPECT().ExportRuleDestroy(ctx, exportPolicy, gomock.Any()).Times(1)

	err := removeExportPolicyRules(ctx, exportPolicy, publishInfo, mockAPI)
	assert.NoError(t, err)
}

func TestRemoveExportPolicyRules_EmptyHostIPList(t *testing.T) {
	ctx := context.TODO()
	mockAPI := newMockOntapAPI(t)
	exportPolicy := "testPolicy"
	publishInfo := &tridentmodels.VolumePublishInfo{
		HostIP: []string{}, // Empty
		Nodes: []*tridentmodels.Node{
			createTestNode("node-a", []string{"1.1.1.1"}),
		},
	}

	existingRules := map[int]string{1: "1.1.1.1"}

	mockAPI.EXPECT().ExportRuleList(ctx, exportPolicy).Return(existingRules, nil)
	mockAPI.EXPECT().ExportRuleDestroy(ctx, exportPolicy, gomock.Any()).Times(0)
	mockAPI.EXPECT().ExportRuleList(ctx, exportPolicy).Return(existingRules, nil)

	err := removeExportPolicyRules(ctx, exportPolicy, publishInfo, mockAPI)
	assert.NoError(t, err)
}

func TestRemoveExportPolicyRules_EmptyExportRuleList(t *testing.T) {
	ctx := context.TODO()
	mockAPI := newMockOntapAPI(t)
	exportPolicy := "testPolicy"
	publishInfo := &tridentmodels.VolumePublishInfo{HostIP: []string{"1.1.1.1"}}

	mockAPI.EXPECT().ExportRuleList(ctx, exportPolicy).Return(map[int]string{}, nil)
	mockAPI.EXPECT().ExportRuleDestroy(ctx, exportPolicy, gomock.Any()).Times(0)

	err := removeExportPolicyRules(ctx, exportPolicy, publishInfo, mockAPI)
	assert.NoError(t, err)
}

func TestRemoveExportPolicyRules_InvalidIPFormat(t *testing.T) {
	ctx := context.TODO()
	mockAPI := newMockOntapAPI(t)
	exportPolicy := "testPolicy"
	publishInfo := &tridentmodels.VolumePublishInfo{
		HostIP: []string{"invalidIP"},
		Nodes: []*tridentmodels.Node{
			createTestNode("active-node-1", []string{"1.1.1.1"}),
		},
	}

	// Rule contains active node IP, so it should be PRESERVED
	existingRules := map[int]string{1: "1.1.1.1"}
	finalRules := map[int]string{1: "1.1.1.1"} // Same rules (preserved)

	mockAPI.EXPECT().ExportRuleList(ctx, exportPolicy).Return(existingRules, nil)
	mockAPI.EXPECT().ExportRuleDestroy(ctx, exportPolicy, gomock.Any()).Times(0)
	mockAPI.EXPECT().ExportRuleList(ctx, exportPolicy).Return(finalRules, nil)

	err := removeExportPolicyRules(ctx, exportPolicy, publishInfo, mockAPI)
	assert.NoError(t, err)
}

func TestRemoveExportPolicyRules_MixedValidAndInvalidIPs(t *testing.T) {
	ctx := context.TODO()
	mockAPI := newMockOntapAPI(t)
	exportPolicy := "testPolicy"
	publishInfo := &tridentmodels.VolumePublishInfo{
		HostIP: []string{"1.1.1.1", "invalidIP"},
		Nodes: []*tridentmodels.Node{
			createTestNode("active-node-1", []string{"1.1.1.1"}), // Active node with valid IP
		},
	}

	// Multiple rules, some should be preserved, others removed
	existingRules := map[int]string{
		1: "1.1.1.1", // Keep - belongs to active node
		2: "2.2.2.2", // Remove - doesn't belong to any active node
	}
	finalRules := map[int]string{
		1: "1.1.1.1", // Rule 1 preserved, rule 2 removed
	}

	mockAPI.EXPECT().ExportRuleList(ctx, exportPolicy).Return(existingRules, nil)
	mockAPI.EXPECT().ExportRuleDestroy(ctx, exportPolicy, 2).Return(nil) // Only remove rule 2
	mockAPI.EXPECT().ExportRuleList(ctx, exportPolicy).Return(finalRules, nil)

	err := removeExportPolicyRules(ctx, exportPolicy, publishInfo, mockAPI)
	assert.NoError(t, err)
}

func TestRemoveExportPolicyRules_IPsWithSpaces(t *testing.T) {
	ctx := context.TODO()
	mockAPI := newMockOntapAPI(t)
	exportPolicy := "testPolicy"
	publishInfo := &tridentmodels.VolumePublishInfo{
		HostIP: []string{" 1.1.1.1 ", " 1.1.1.2 "},
		Nodes: []*tridentmodels.Node{
			createTestNode("active-node-1", []string{" 1.1.1.1 ", "1.1.1.2"}),
		},
	}

	existingRules := map[int]string{
		1: "1.1.1.1", // Matches trimmed " 1.1.1.1 " -> "1.1.1.1"
		2: "1.1.1.2", // Matches "1.1.1.2"
		3: "3.3.3.3", // No active node has this IP -> should be removed
	}
	finalRules := map[int]string{
		1: "1.1.1.1", // Preserved
		2: "1.1.1.2", // Preserved
		// Rule 3 removed
	}

	mockAPI.EXPECT().ExportRuleList(ctx, exportPolicy).Return(existingRules, nil)
	mockAPI.EXPECT().ExportRuleDestroy(ctx, exportPolicy, 3).Return(nil) // Only remove rule 3
	mockAPI.EXPECT().ExportRuleList(ctx, exportPolicy).Return(finalRules, nil)

	err := removeExportPolicyRules(ctx, exportPolicy, publishInfo, mockAPI)
	assert.NoError(t, err)
}

func TestRemoveExportPolicyRules_IPsWithMixedFormats(t *testing.T) {
	ctx := context.TODO()
	mockAPI := newMockOntapAPI(t)
	exportPolicy := "testPolicy"
	publishInfo := &tridentmodels.VolumePublishInfo{
		HostIP: []string{"1.1.1.1", "2001:db8::1"},
		Nodes: []*tridentmodels.Node{
			createTestNode("active-node-1", []string{"1.1.1.1", "2001:db8::1"}),
		},
	}

	existingRules := map[int]string{
		1: "1.1.1.1",
		2: "2001:db8::1",
	}
	finalRules := map[int]string{
		1: "1.1.1.1",
		2: "2001:db8::1",
	}
	mockAPI.EXPECT().ExportRuleList(ctx, exportPolicy).Return(existingRules, nil)
	mockAPI.EXPECT().ExportRuleList(ctx, exportPolicy).Return(finalRules, nil)

	err := removeExportPolicyRules(ctx, exportPolicy, publishInfo, mockAPI)
	assert.NoError(t, err)
}

func TestRemoveExportPolicyRules_IPsMatchInMixedFormats(t *testing.T) {
	ctx := context.TODO()
	mockAPI := newMockOntapAPI(t)
	exportPolicy := "testPolicy"
	publishInfo := &tridentmodels.VolumePublishInfo{
		HostIP: []string{"1.1.1.1"},
		Nodes: []*tridentmodels.Node{
			createTestNode("active-node-1", []string{"1.1.1.1"}),
		},
	}

	// Rule has IPv4-mapped IPv6 format which does NOT match standard IPv4 in string comparison
	existingRules := map[int]string{1: "::ffff:1.1.1.1"}
	finalRules := map[int]string{}

	mockAPI.EXPECT().ExportRuleList(ctx, exportPolicy).Return(existingRules, nil)
	mockAPI.EXPECT().ExportRuleDestroy(ctx, exportPolicy, 1).Return(nil)
	mockAPI.EXPECT().ExportRuleList(ctx, exportPolicy).Return(finalRules, nil)

	err := removeExportPolicyRules(ctx, exportPolicy, publishInfo, mockAPI)
	assert.NoError(t, err)
}

func createTestNode(name string, ips []string) *tridentmodels.Node {
	return &tridentmodels.Node{
		Name: name,
		IPs:  ips,
	}
}

func createTestPublishInfoWithNodes(nodes []*tridentmodels.Node) *tridentmodels.VolumePublishInfo {
	return &tridentmodels.VolumePublishInfo{
		Nodes: nodes,
	}
}

func TestRemoveExportPolicyRules_CNVA_NilNodes(t *testing.T) {
	ctx := context.TODO()
	mockAPI := newMockOntapAPI(t)
	exportPolicy := "testPolicy"
	publishInfo := &tridentmodels.VolumePublishInfo{
		Nodes: nil,
	}

	// Should remove ALL existing rules when no active nodes remain
	mockAPI.EXPECT().ExportRuleList(ctx, exportPolicy).Return(map[int]string{
		1: "1.1.1.1",
		2: "2.2.2.2",
		3: "3.3.3.3",
	}, nil)
	mockAPI.EXPECT().ExportRuleDestroy(ctx, exportPolicy, 1).Return(nil)
	mockAPI.EXPECT().ExportRuleDestroy(ctx, exportPolicy, 2).Return(nil)
	mockAPI.EXPECT().ExportRuleDestroy(ctx, exportPolicy, 3).Return(nil)

	err := removeExportPolicyRules(ctx, exportPolicy, publishInfo, mockAPI)
	assert.NoError(t, err)
}

func TestRemoveExportPolicyRules_CNVA_EmptyNodes(t *testing.T) {
	ctx := context.TODO()
	mockAPI := newMockOntapAPI(t)
	exportPolicy := "testPolicy"
	publishInfo := &tridentmodels.VolumePublishInfo{
		Nodes: []*tridentmodels.Node{},
	}

	mockAPI.EXPECT().ExportRuleList(ctx, exportPolicy).Return(map[int]string{
		1: "1.1.1.1",
		2: "2.2.2.2",
	}, nil)
	mockAPI.EXPECT().ExportRuleDestroy(ctx, exportPolicy, 1).Return(nil)
	mockAPI.EXPECT().ExportRuleDestroy(ctx, exportPolicy, 2).Return(nil)

	err := removeExportPolicyRules(ctx, exportPolicy, publishInfo, mockAPI)
	assert.NoError(t, err)
}

func TestRemoveExportPolicyRules_CNVA_PreserveActiveNodes(t *testing.T) {
	ctx := context.TODO()
	mockAPI := newMockOntapAPI(t)
	exportPolicy := "testPolicy"

	// Scenario: Node A and B remain active, Node C is being removed
	activeNodes := []*tridentmodels.Node{
		createTestNode("node-a", []string{"1.1.1.1"}),
		createTestNode("node-b", []string{"2.2.2.2"}),
	}
	publishInfo := createTestPublishInfoWithNodes(activeNodes)

	existingRules := map[int]string{
		1: "1.1.1.1", // Node A - should be preserved
		2: "2.2.2.2", // Node B - should be preserved
		3: "3.3.3.3", // Node C - should be removed
	}
	finalRules := map[int]string{
		1: "1.1.1.1", // Node A - preserved
		2: "2.2.2.2", // Node B - preserved
		// Node C rule removed
	}

	mockAPI.EXPECT().ExportRuleList(ctx, exportPolicy).Return(existingRules, nil)
	mockAPI.EXPECT().ExportRuleDestroy(ctx, exportPolicy, 3).Return(nil)
	mockAPI.EXPECT().ExportRuleList(ctx, exportPolicy).Return(finalRules, nil)

	err := removeExportPolicyRules(ctx, exportPolicy, publishInfo, mockAPI)
	assert.NoError(t, err)
}

func TestRemoveExportPolicyRules_CNVA_MultiIPNodes(t *testing.T) {
	ctx := context.TODO()
	mockAPI := newMockOntapAPI(t)
	exportPolicy := "testPolicy"

	// Node with multiple IPs (multi-homed)
	activeNodes := []*tridentmodels.Node{
		createTestNode("multi-homed-node", []string{"1.1.1.1", "10.0.0.1"}),
		createTestNode("single-ip-node", []string{"2.2.2.2"}),
	}
	publishInfo := createTestPublishInfoWithNodes(activeNodes)

	existingRules := map[int]string{
		1: "1.1.1.1",  // Keep - belongs to active multi-homed node
		2: "2.2.2.2",  // Keep - belongs to active single-ip node
		3: "10.0.0.1", // Keep - second IP of active multi-homed node
		4: "3.3.3.3",  // Remove - not in any active node
	}
	finalRules := map[int]string{
		1: "1.1.1.1",
		2: "2.2.2.2",
		3: "10.0.0.1",
	}

	mockAPI.EXPECT().ExportRuleList(ctx, exportPolicy).Return(existingRules, nil)
	mockAPI.EXPECT().ExportRuleDestroy(ctx, exportPolicy, 4).Return(nil)
	mockAPI.EXPECT().ExportRuleList(ctx, exportPolicy).Return(finalRules, nil)

	err := removeExportPolicyRules(ctx, exportPolicy, publishInfo, mockAPI)
	assert.NoError(t, err)
}

func TestRemoveExportPolicyRules_CNVA_CommaSeparatedRules(t *testing.T) {
	ctx := context.TODO()
	mockAPI := newMockOntapAPI(t)
	exportPolicy := "testPolicy"

	activeNodes := []*tridentmodels.Node{
		createTestNode("node-a", []string{"1.1.1.1"}),
		createTestNode("node-b", []string{"2.2.2.2"}),
	}
	publishInfo := createTestPublishInfoWithNodes(activeNodes)

	existingRules := map[int]string{
		1: "1.1.1.1, 2.2.2.2", // Keep - contains ONLY active IPs
		2: "1.1.1.1, 3.3.3.3", // Keep - contains active IP (1.1.1.1) + inactive IP (3.3.3.3)
		3: "3.3.3.3, 4.4.4.4", // Remove - contains NO active IPs
		4: "2.2.2.2",          // Keep - single active IP
	}
	finalRules := map[int]string{
		1: "1.1.1.1, 2.2.2.2", // Preserved
		2: "1.1.1.1, 3.3.3.3", // Preserved (has active IP 1.1.1.1)
		4: "2.2.2.2",          // Preserved
		// Only rule 3 removed
	}

	mockAPI.EXPECT().ExportRuleList(ctx, exportPolicy).Return(existingRules, nil)
	mockAPI.EXPECT().ExportRuleDestroy(ctx, exportPolicy, 3).Return(nil) // Only remove rule 3
	mockAPI.EXPECT().ExportRuleList(ctx, exportPolicy).Return(finalRules, nil)

	err := removeExportPolicyRules(ctx, exportPolicy, publishInfo, mockAPI)
	assert.NoError(t, err)
}

func TestRemoveExportPolicyRules_CNVA_AllRulesActive(t *testing.T) {
	ctx := context.TODO()
	mockAPI := newMockOntapAPI(t)
	exportPolicy := "testPolicy"

	activeNodes := []*tridentmodels.Node{
		createTestNode("node-a", []string{"1.1.1.1"}),
		createTestNode("node-b", []string{"2.2.2.2"}),
		createTestNode("node-c", []string{"3.3.3.3"}),
	}
	publishInfo := createTestPublishInfoWithNodes(activeNodes)

	// All existing rules belong to active nodes - none should be removed
	existingRules := map[int]string{
		1: "1.1.1.1",
		2: "2.2.2.2",
		3: "3.3.3.3",
	}

	mockAPI.EXPECT().ExportRuleList(ctx, exportPolicy).Return(existingRules, nil)
	// No ExportRuleDestroy calls expected - all rules preserved
	mockAPI.EXPECT().ExportRuleList(ctx, exportPolicy).Return(existingRules, nil)

	err := removeExportPolicyRules(ctx, exportPolicy, publishInfo, mockAPI)
	assert.NoError(t, err)
}

func TestRemoveExportPolicyRules_CNVA_ErrorDuringNilCleanup(t *testing.T) {
	ctx := context.TODO()
	mockAPI := newMockOntapAPI(t)
	exportPolicy := "testPolicy"
	publishInfo := &tridentmodels.VolumePublishInfo{
		Nodes: nil,
	}
	fakeErr := errors.New("fake destroy error during cleanup")

	mockAPI.EXPECT().ExportRuleList(ctx, exportPolicy).Return(map[int]string{
		1: "1.1.1.1",
		2: "2.2.2.2",
	}, nil)
	mockAPI.EXPECT().ExportRuleDestroy(ctx, exportPolicy, 1).Return(fakeErr)
	mockAPI.EXPECT().ExportRuleDestroy(ctx, exportPolicy, 2).Return(nil)

	err := removeExportPolicyRules(ctx, exportPolicy, publishInfo, mockAPI)
	assert.NoError(t, err)
}

func TestRemoveExportPolicyRules_CNVA_IPsWithSpaces(t *testing.T) {
	ctx := context.TODO()
	mockAPI := newMockOntapAPI(t)
	exportPolicy := "testPolicy"

	activeNodes := []*tridentmodels.Node{
		createTestNode("node-a", []string{" 1.1.1.1 ", "2.2.2.2"}),
	}
	publishInfo := createTestPublishInfoWithNodes(activeNodes)

	existingRules := map[int]string{
		1: "1.1.1.1",
		2: "2.2.2.2",
		3: "3.3.3.3",
	}

	finalRules := map[int]string{
		1: "1.1.1.1",
		2: "2.2.2.2",
	}

	mockAPI.EXPECT().ExportRuleList(ctx, exportPolicy).Return(existingRules, nil)
	mockAPI.EXPECT().ExportRuleDestroy(ctx, exportPolicy, 3).Return(nil)
	mockAPI.EXPECT().ExportRuleList(ctx, exportPolicy).Return(finalRules, nil)

	err := removeExportPolicyRules(ctx, exportPolicy, publishInfo, mockAPI)
	assert.NoError(t, err)
}

func TestRemoveExportPolicyRules_CNVA_ErrorInListDuringNilCleanup(t *testing.T) {
	ctx := context.TODO()
	mockAPI := newMockOntapAPI(t)
	exportPolicy := "testPolicy"
	publishInfo := &tridentmodels.VolumePublishInfo{
		Nodes: nil,
	}
	fakeErr := errors.New("fake list error")

	mockAPI.EXPECT().ExportRuleList(ctx, exportPolicy).Return(nil, fakeErr)

	err := removeExportPolicyRules(ctx, exportPolicy, publishInfo, mockAPI)
	assert.Error(t, err)
	assert.Equal(t, fakeErr, err)
}

func TestRemoveExportPolicyRules_CNVA_ContinueOnPartialErrors(t *testing.T) {
	ctx := context.TODO()
	mockAPI := newMockOntapAPI(t)
	exportPolicy := "testPolicy"

	activeNodes := []*tridentmodels.Node{
		createTestNode("node-a", []string{"1.1.1.1"}),
	}
	publishInfo := createTestPublishInfoWithNodes(activeNodes)

	existingRules := map[int]string{
		1: "1.1.1.1",
		2: "2.2.2.2",
		3: "3.3.3.3",
	}

	finalRules := map[int]string{
		1: "1.1.1.1",
		2: "2.2.2.2",
	}

	mockAPI.EXPECT().ExportRuleList(ctx, exportPolicy).Return(existingRules, nil)
	mockAPI.EXPECT().ExportRuleDestroy(ctx, exportPolicy, 2).Return(errors.New("destroy failed"))
	mockAPI.EXPECT().ExportRuleDestroy(ctx, exportPolicy, 3).Return(nil)
	mockAPI.EXPECT().ExportRuleList(ctx, exportPolicy).Return(finalRules, nil)

	err := removeExportPolicyRules(ctx, exportPolicy, publishInfo, mockAPI)
	assert.NoError(t, err)
}

// TestRemoveExportPolicyRules_SameIPOnDepartingAndActiveNode reproduces the customer bug
// where a volume migrates from an old node to a new node that received the same IP address (DHCP/IP reuse).
// The publish for the new node arrives first (no-op since IP already in policy), then the unpublish for the old
// node arrives and must NOT remove the IP because the new node still needs it.
func TestRemoveExportPolicyRules_SameIPOnDepartingAndActiveNode(t *testing.T) {
	ctx := context.TODO()
	mockAPI := newMockOntapAPI(t)
	exportPolicy := "trident_pvc_test"

	// Scenario: NodeA (old) is being unpublished. NodeB (new) remains active.
	// Both nodes share the same IP 10.10.1.1 due to DHCP/IP reuse after migration.
	sharedIP := "10.10.1.1"

	// publishInfo as constructed by the orchestrator during unpublish:
	// - HostIP: departing node's IPs (NodeA)
	// - Nodes:  remaining active nodes (NodeB), which has the same IP
	publishInfo := &tridentmodels.VolumePublishInfo{
		HostName: "node-a",
		HostIP:   []string{sharedIP, "10.10.1.2"},
		Nodes: []*tridentmodels.Node{
			createTestNode("node-b", []string{sharedIP}),
		},
	}

	// Export policy currently has rules for both of NodeA's IPs
	existingRules := map[int]string{
		1: sharedIP,    // Shared IP - must be PRESERVED (NodeB still needs it)
		2: "10.10.1.2", // NodeA-only IP - should be removed
	}
	finalRules := map[int]string{
		1: sharedIP, // Preserved because NodeB is still active with this IP
	}

	mockAPI.EXPECT().ExportRuleList(ctx, exportPolicy).Return(existingRules, nil)
	mockAPI.EXPECT().ExportRuleDestroy(ctx, exportPolicy, 2).Return(nil) // Only remove NodeA-only IP
	// ExportRuleDestroy for rule 1 (shared IP) must NOT be called
	mockAPI.EXPECT().ExportRuleList(ctx, exportPolicy).Return(finalRules, nil)

	err := removeExportPolicyRules(ctx, exportPolicy, publishInfo, mockAPI)
	assert.NoError(t, err)
}

// TestRemoveExportPolicyRules_SameIPOnDepartingAndActiveNode_OnlyIPIsShared tests the edge case
// where the departing node's only IP is the same as the active node's IP.
// No export policy rules should be removed since the active node still needs the rule.
func TestRemoveExportPolicyRules_SameIPOnDepartingAndActiveNode_OnlyIPIsShared(t *testing.T) {
	ctx := context.TODO()
	mockAPI := newMockOntapAPI(t)
	exportPolicy := "trident_pvc_test"

	sharedIP := "10.10.1.1"

	publishInfo := &tridentmodels.VolumePublishInfo{
		HostName: "node-a",
		HostIP:   []string{sharedIP},
		Nodes: []*tridentmodels.Node{
			createTestNode("node-b", []string{sharedIP}),
		},
	}

	existingRules := map[int]string{
		1: sharedIP,
	}

	mockAPI.EXPECT().ExportRuleList(ctx, exportPolicy).Return(existingRules, nil)
	// No ExportRuleDestroy calls expected - the shared IP must be preserved
	mockAPI.EXPECT().ExportRuleList(ctx, exportPolicy).Return(existingRules, nil)

	err := removeExportPolicyRules(ctx, exportPolicy, publishInfo, mockAPI)
	assert.NoError(t, err)
}

// TestRemoveExportPolicyRules_SameIPOnDepartingAndMultipleActiveNodes tests IP reuse across
// multiple active nodes where the departing node shares IPs with more than one remaining node.
func TestRemoveExportPolicyRules_SameIPOnDepartingAndMultipleActiveNodes(t *testing.T) {
	ctx := context.TODO()
	mockAPI := newMockOntapAPI(t)
	exportPolicy := "trident_pvc_test"

	sharedIP := "10.10.1.1"

	publishInfo := &tridentmodels.VolumePublishInfo{
		HostName: "node-a",
		HostIP:   []string{sharedIP, "10.10.1.2"},
		Nodes: []*tridentmodels.Node{
			createTestNode("node-b", []string{sharedIP}),
			createTestNode("node-c", []string{"10.10.1.3"}),
		},
	}

	existingRules := map[int]string{
		1: sharedIP,    // Keep - NodeB still needs it
		2: "10.10.1.2", // Remove - only NodeA had this
		3: "10.10.1.3", // Keep - NodeC still needs it
		4: "10.10.1.4", // Remove - not in any active node
	}
	finalRules := map[int]string{
		1: sharedIP,
		3: "10.10.1.3",
	}

	mockAPI.EXPECT().ExportRuleList(ctx, exportPolicy).Return(existingRules, nil)
	mockAPI.EXPECT().ExportRuleDestroy(ctx, exportPolicy, 2).Return(nil)
	mockAPI.EXPECT().ExportRuleDestroy(ctx, exportPolicy, 4).Return(nil)
	mockAPI.EXPECT().ExportRuleList(ctx, exportPolicy).Return(finalRules, nil)

	err := removeExportPolicyRules(ctx, exportPolicy, publishInfo, mockAPI)
	assert.NoError(t, err)
}

func TestDeleteExportPolicy(t *testing.T) {
	// Test-1: Positive flow

	ctx := context.Background()
	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)
	mockAPI.EXPECT().ExportPolicyDestroy(ctx, gomock.Any()).Return(nil)

	err := deleteExportPolicy(ctx, "fakePolicy", mockAPI)

	assert.NoError(t, err)

	// Test-2: Error flow

	mockAPI = mockapi.NewMockOntapAPI(mockCtrl)
	mockAPI.EXPECT().ExportPolicyDestroy(ctx, gomock.Any()).Return(errors.New("Error while destroying policy"))

	err = deleteExportPolicy(ctx, "fakePolicy", mockAPI)

	assert.Error(t, err)
}

func TestEnsureExportPolicyExists(t *testing.T) {
	ctx := context.Background()
	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)
	mockAPI.EXPECT().ExportPolicyCreate(ctx, gomock.Any()).Return(nil)

	err := ensureExportPolicyExists(ctx, "fakePolicy", mockAPI)

	assert.NoError(t, err)
}

// Tests for destroyExportPolicy - idempotent export policy deletion

func TestDestroyExportPolicy_PolicyExists_Success(t *testing.T) {
	ctx := context.Background()
	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)
	policyName := "testPolicy"

	// Policy exists and delete succeeds
	mockAPI.EXPECT().ExportPolicyExists(ctx, policyName).Return(true, nil)
	mockAPI.EXPECT().ExportPolicyDestroy(ctx, policyName).Return(nil)

	err := destroyExportPolicy(ctx, policyName, mockAPI)

	assert.NoError(t, err)
}

func TestDestroyExportPolicy_PolicyDoesNotExist_Idempotent(t *testing.T) {
	ctx := context.Background()
	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)
	policyName := "testPolicy"

	// Policy doesn't exist - should return success (idempotent)
	mockAPI.EXPECT().ExportPolicyExists(ctx, policyName).Return(false, nil)
	// ExportPolicyDestroy should NOT be called

	err := destroyExportPolicy(ctx, policyName, mockAPI)

	assert.NoError(t, err)
}

func TestDestroyExportPolicy_ExistenceCheckError(t *testing.T) {
	ctx := context.Background()
	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)
	policyName := "testPolicy"

	// Error checking existence - should return error
	expectedErr := errors.New("API error checking policy existence")
	mockAPI.EXPECT().ExportPolicyExists(ctx, policyName).Return(false, expectedErr)
	// ExportPolicyDestroy should NOT be called

	err := destroyExportPolicy(ctx, policyName, mockAPI)

	assert.Error(t, err)
	assert.Equal(t, expectedErr, err)
}

func TestDestroyExportPolicy_DestroyError(t *testing.T) {
	ctx := context.Background()
	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)
	policyName := "testPolicy"

	// Policy exists but delete fails
	expectedErr := errors.New("error destroying export policy")
	mockAPI.EXPECT().ExportPolicyExists(ctx, policyName).Return(true, nil)
	mockAPI.EXPECT().ExportPolicyDestroy(ctx, policyName).Return(expectedErr)

	err := destroyExportPolicy(ctx, policyName, mockAPI)

	assert.Error(t, err)
	assert.Equal(t, expectedErr, err)
}

func TestReconcileExportPolicyRules_AllRulesExist(t *testing.T) {
	ctx := context.TODO()
	policyName := "testPolicy"
	desiredPolicyRules := []string{"192.168.1.1", "192.168.1.2"}
	existingRules := map[int]string{1: "192.168.1.1", 2: "192.168.1.2"}
	config := &drivers.OntapStorageDriverConfig{
		CommonStorageDriverConfig: &drivers.CommonStorageDriverConfig{
			DebugTraceFlags: map[string]bool{"method": true},
		},
	}
	config.NASType = sa.SMB

	clientAPI := mockapi.NewMockOntapAPI(gomock.NewController(t))
	clientAPI.EXPECT().ExportRuleList(ctx, policyName).Return(existingRules, nil)
	clientAPI.EXPECT().ExportRuleCreate(ctx, policyName, gomock.Any(), config.NASType).Times(0)
	clientAPI.EXPECT().ExportRuleDestroy(ctx, policyName, gomock.Any()).Times(0)

	err := reconcileExportPolicyRules(ctx, policyName, desiredPolicyRules, clientAPI, config)
	assert.NoError(t, err)
}

func TestReconcileExportPolicyRules_CreateMissingRules(t *testing.T) {
	ctx := context.TODO()
	policyName := "testPolicy"
	desiredPolicyRules := []string{"192.168.1.1", "192.168.1.2"}
	existingRules := map[int]string{1: "192.168.1.1"}
	config := &drivers.OntapStorageDriverConfig{
		CommonStorageDriverConfig: &drivers.CommonStorageDriverConfig{
			DebugTraceFlags: map[string]bool{"method": true},
		},
	}

	clientAPI := mockapi.NewMockOntapAPI(gomock.NewController(t))
	clientAPI.EXPECT().ExportRuleList(ctx, policyName).Return(existingRules, nil)
	clientAPI.EXPECT().ExportRuleCreate(ctx, policyName, "192.168.1.2", config.NASType).Return(nil).Times(1)
	clientAPI.EXPECT().ExportRuleDestroy(ctx, policyName, gomock.Any()).Times(0)

	err := reconcileExportPolicyRules(ctx, policyName, desiredPolicyRules, clientAPI, config)
	assert.NoError(t, err)
}

func TestReconcileExportPolicyRules_DeleteUndesiredRules(t *testing.T) {
	ctx := context.TODO()
	policyName := "testPolicy"
	desiredPolicyRules := []string{"192.168.1.1"}
	existingRules := map[int]string{1: "192.168.1.1", 2: "192.168.1.2"}
	config := &drivers.OntapStorageDriverConfig{
		CommonStorageDriverConfig: &drivers.CommonStorageDriverConfig{
			DebugTraceFlags: map[string]bool{"method": true},
		},
	}

	clientAPI := mockapi.NewMockOntapAPI(gomock.NewController(t))
	clientAPI.EXPECT().ExportRuleList(ctx, policyName).Return(existingRules, nil)
	clientAPI.EXPECT().ExportRuleCreate(ctx, policyName, gomock.Any(), config.NASType).Times(0)
	clientAPI.EXPECT().ExportRuleDestroy(ctx, policyName, 2).Return(nil).Times(1)

	err := reconcileExportPolicyRules(ctx, policyName, desiredPolicyRules, clientAPI, config)
	assert.NoError(t, err)
}

func TestReconcileExportPolicyRules_CreateAndDeleteRules(t *testing.T) {
	ctx := context.TODO()
	policyName := "testPolicy"
	desiredPolicyRules := []string{"192.168.1.1"}
	existingRules := map[int]string{2: "192.168.1.2"}
	config := &drivers.OntapStorageDriverConfig{
		CommonStorageDriverConfig: &drivers.CommonStorageDriverConfig{
			DebugTraceFlags: map[string]bool{"method": true},
		},
	}

	clientAPI := mockapi.NewMockOntapAPI(gomock.NewController(t))
	clientAPI.EXPECT().ExportRuleList(ctx, policyName).Return(existingRules, nil)
	clientAPI.EXPECT().ExportRuleCreate(ctx, policyName, "192.168.1.1", config.NASType).Return(nil).Times(1)
	clientAPI.EXPECT().ExportRuleDestroy(ctx, policyName, 2).Return(nil).Times(1)

	err := reconcileExportPolicyRules(ctx, policyName, desiredPolicyRules, clientAPI, config)
	assert.NoError(t, err)
}

func TestReconcileExportPolicyRules_IPAddressesWithSpace(t *testing.T) {
	ctx := context.TODO()
	policyName := "testPolicy"
	desiredPolicyRules := []string{" 192.168.1.1", "192.168.1.2 "}
	existingRules := map[int]string{1: "192.168.1.1 ", 2: " 192.168.1.2"}
	config := &drivers.OntapStorageDriverConfig{
		CommonStorageDriverConfig: &drivers.CommonStorageDriverConfig{
			DebugTraceFlags: map[string]bool{"method": true},
		},
	}
	config.NASType = sa.SMB

	clientAPI := mockapi.NewMockOntapAPI(gomock.NewController(t))
	clientAPI.EXPECT().ExportRuleList(ctx, policyName).Return(existingRules, nil)
	clientAPI.EXPECT().ExportRuleCreate(ctx, policyName, gomock.Any(), config.NASType).Times(0)
	clientAPI.EXPECT().ExportRuleDestroy(ctx, policyName, gomock.Any()).Times(0)

	err := reconcileExportPolicyRules(ctx, policyName, desiredPolicyRules, clientAPI, config)
	assert.NoError(t, err)
}

func TestReconcileExportPolicyRules_OverlappingIPAddressesAllIPsExists(t *testing.T) {
	ctx := context.TODO()
	policyName := "testPolicy"
	desiredPolicyRules := []string{"192.168.1.1", "192.168.1.11", "192.168.1.111"}
	existingRules := map[int]string{1: "192.168.1.1", 2: "192.168.1.11", 3: "192.168.1.111"}
	config := &drivers.OntapStorageDriverConfig{
		CommonStorageDriverConfig: &drivers.CommonStorageDriverConfig{
			DebugTraceFlags: map[string]bool{"method": true},
		},
	}

	clientAPI := mockapi.NewMockOntapAPI(gomock.NewController(t))
	clientAPI.EXPECT().ExportRuleList(ctx, policyName).Return(existingRules, nil)
	clientAPI.EXPECT().ExportRuleCreate(ctx, policyName, gomock.Any(), config.NASType).Times(0)
	clientAPI.EXPECT().ExportRuleDestroy(ctx, policyName, gomock.Any()).Times(0)

	err := reconcileExportPolicyRules(ctx, policyName, desiredPolicyRules, clientAPI, config)
	assert.NoError(t, err)
}

func TestReconcileExportPolicyRules_OverlappingIPAddressesWithCreate(t *testing.T) {
	ctx := context.TODO()
	policyName := "testPolicy"
	desiredPolicyRules := []string{"192.168.1.1", "192.168.1.11", "192.168.1.111"}
	existingRules := map[int]string{1: "192.168.1.1", 3: "192.168.1.111"}
	config := &drivers.OntapStorageDriverConfig{
		CommonStorageDriverConfig: &drivers.CommonStorageDriverConfig{
			DebugTraceFlags: map[string]bool{"method": true},
		},
	}

	clientAPI := mockapi.NewMockOntapAPI(gomock.NewController(t))
	clientAPI.EXPECT().ExportRuleList(ctx, policyName).Return(existingRules, nil)
	clientAPI.EXPECT().ExportRuleCreate(ctx, policyName, "192.168.1.11", config.NASType).Return(nil).Times(1)
	clientAPI.EXPECT().ExportRuleDestroy(ctx, policyName, gomock.Any()).Times(0)

	err := reconcileExportPolicyRules(ctx, policyName, desiredPolicyRules, clientAPI, config)
	assert.NoError(t, err)
}

func TestReconcileExportPolicyRules_OverlappingIPAddressesWithDelete(t *testing.T) {
	ctx := context.TODO()
	policyName := "testPolicy"
	desiredPolicyRules := []string{"192.168.1.1", "192.168.1.11", "192.168.1.111"}
	existingRules := map[int]string{1: "192.168.1.1", 2: "192.168.1.11", 3: "192.168.1.111", 4: "192.168.1.112"}
	config := &drivers.OntapStorageDriverConfig{
		CommonStorageDriverConfig: &drivers.CommonStorageDriverConfig{
			DebugTraceFlags: map[string]bool{"method": true},
		},
	}

	clientAPI := mockapi.NewMockOntapAPI(gomock.NewController(t))
	clientAPI.EXPECT().ExportRuleList(ctx, policyName).Return(existingRules, nil)
	clientAPI.EXPECT().ExportRuleCreate(ctx, policyName, gomock.Any(), config.NASType).Times(0)
	clientAPI.EXPECT().ExportRuleDestroy(ctx, policyName, 4).Return(nil).Times(1)

	err := reconcileExportPolicyRules(ctx, policyName, desiredPolicyRules, clientAPI, config)
	assert.NoError(t, err)
}

func TestReconcileExportPolicyRules_OverlappingIPAddressesWithCreateAndDelete(t *testing.T) {
	ctx := context.TODO()
	policyName := "testPolicy"
	desiredPolicyRules := []string{"192.168.1.1", "192.168.1.11", "192.168.1.111"}
	existingRules := map[int]string{1: "192.168.1.1", 3: "192.168.1.111", 4: "192.168.1.112"}
	config := &drivers.OntapStorageDriverConfig{
		CommonStorageDriverConfig: &drivers.CommonStorageDriverConfig{
			DebugTraceFlags: map[string]bool{"method": true},
		},
	}

	clientAPI := mockapi.NewMockOntapAPI(gomock.NewController(t))
	clientAPI.EXPECT().ExportRuleList(ctx, policyName).Return(existingRules, nil)
	clientAPI.EXPECT().ExportRuleCreate(ctx, policyName, "192.168.1.11", config.NASType).Return(nil).Times(1)
	clientAPI.EXPECT().ExportRuleDestroy(ctx, policyName, 4).Return(nil)

	err := reconcileExportPolicyRules(ctx, policyName, desiredPolicyRules, clientAPI, config)
	assert.NoError(t, err)
}

func TestReconcileExportPolicyRules_NetworkTimeoutListingRules(t *testing.T) {
	ctx := context.TODO()
	policyName := "testPolicy"
	desiredPolicyRules := []string{"192.168.1.1"}
	config := &drivers.OntapStorageDriverConfig{
		CommonStorageDriverConfig: &drivers.CommonStorageDriverConfig{
			DebugTraceFlags: map[string]bool{"method": true},
		},
	}

	clientAPI := mockapi.NewMockOntapAPI(gomock.NewController(t))
	clientAPI.EXPECT().ExportRuleList(ctx, policyName).Return(nil, context.DeadlineExceeded)
	clientAPI.EXPECT().ExportRuleCreate(ctx, policyName, "192.168.1.1", config.NASType).Times(1)
	clientAPI.EXPECT().ExportRuleDestroy(ctx, policyName, gomock.Any()).Times(0)

	err := reconcileExportPolicyRules(ctx, policyName, desiredPolicyRules, clientAPI, config)
	assert.NoError(t, err)
}

func TestReconcileExportPolicyRules_ErrorListingRulesAndCreateRule(t *testing.T) {
	ctx := context.TODO()
	policyName := "testPolicy"
	desiredPolicyRules := []string{"192.168.1.1"}
	config := &drivers.OntapStorageDriverConfig{
		CommonStorageDriverConfig: &drivers.CommonStorageDriverConfig{
			DebugTraceFlags: map[string]bool{"method": true},
		},
	}

	clientAPI := mockapi.NewMockOntapAPI(gomock.NewController(t))
	clientAPI.EXPECT().ExportRuleList(ctx, policyName).Return(nil, errors.New("ontap error"))
	clientAPI.EXPECT().ExportRuleCreate(ctx, policyName, "192.168.1.1", config.NASType).Times(1)
	clientAPI.EXPECT().ExportRuleDestroy(ctx, policyName, gomock.Any()).Times(0)

	err := reconcileExportPolicyRules(ctx, policyName, desiredPolicyRules, clientAPI, config)
	assert.NoError(t, err)
}

func TestReconcileExportPolicyRules_ErrorListingRulesAndAlreadyExistsCreateRuleError(t *testing.T) {
	ctx := context.TODO()
	policyName := "testPolicy"
	desiredPolicyRules := []string{"192.168.1.1", "192.168.1.2"}
	config := &drivers.OntapStorageDriverConfig{
		CommonStorageDriverConfig: &drivers.CommonStorageDriverConfig{
			DebugTraceFlags: map[string]bool{"method": true},
		},
	}

	clientAPI := mockapi.NewMockOntapAPI(gomock.NewController(t))
	clientAPI.EXPECT().ExportRuleList(ctx, policyName).Return(nil, errors.New("ontap error"))
	clientAPI.EXPECT().ExportRuleCreate(ctx, policyName, "192.168.1.1", config.NASType).Times(1).
		Return(errors.AlreadyExistsError("rule already exists"))
	clientAPI.EXPECT().ExportRuleCreate(ctx, policyName, "192.168.1.2", config.NASType).Times(1)
	clientAPI.EXPECT().ExportRuleDestroy(ctx, policyName, gomock.Any()).Times(0)

	err := reconcileExportPolicyRules(ctx, policyName, desiredPolicyRules, clientAPI, config)
	assert.NoError(t, err)
}

func TestReconcileExportPolicyRules_ErrorListingRulesAndCreateRuleError(t *testing.T) {
	ctx := context.TODO()
	policyName := "testPolicy"
	desiredPolicyRules := []string{"192.168.1.1", "192.168.1.2"}
	config := &drivers.OntapStorageDriverConfig{
		CommonStorageDriverConfig: &drivers.CommonStorageDriverConfig{
			DebugTraceFlags: map[string]bool{"method": true},
		},
	}

	clientAPI := mockapi.NewMockOntapAPI(gomock.NewController(t))
	clientAPI.EXPECT().ExportRuleList(ctx, policyName).Return(nil, errors.New("ontap list error"))
	clientAPI.EXPECT().ExportRuleCreate(ctx, policyName, "192.168.1.1", config.NASType).Times(1).
		Return(errors.New("ontap create error"))
	clientAPI.EXPECT().ExportRuleCreate(ctx, policyName, "192.168.1.2", config.NASType).Times(0)
	clientAPI.EXPECT().ExportRuleDestroy(ctx, policyName, gomock.Any()).Times(0)

	err := reconcileExportPolicyRules(ctx, policyName, desiredPolicyRules, clientAPI, config)
	assert.Error(t, err)
	assert.Equal(t, "ontap create error", err.Error())
}

func TestReconcileExportPolicyRules_ErrorDeletingRule(t *testing.T) {
	ctx := context.TODO()
	policyName := "testPolicy"
	desiredPolicyRules := []string{"192.168.1.1"}
	existingRules := map[int]string{1: "192.168.1.1", 2: "192.168.1.2"}
	config := &drivers.OntapStorageDriverConfig{
		CommonStorageDriverConfig: &drivers.CommonStorageDriverConfig{
			DebugTraceFlags: map[string]bool{"method": true},
		},
	}

	clientAPI := mockapi.NewMockOntapAPI(gomock.NewController(t))
	clientAPI.EXPECT().ExportRuleList(ctx, policyName).Return(existingRules, nil).Times(1)
	clientAPI.EXPECT().ExportRuleDestroy(ctx, policyName, 2).Return(errors.New("ontap error")).Times(1)

	err := reconcileExportPolicyRules(ctx, policyName, desiredPolicyRules, clientAPI, config)
	assert.Error(t, err)
	assert.Equal(t, "ontap error", err.Error())
}

func TestReconcileExportPolicyRules_EmptyDesiredRules(t *testing.T) {
	ctx := context.TODO()
	policyName := "testPolicy"
	desiredPolicyRules := []string{}
	existingRules := map[int]string{1: "192.168.1.1", 2: "192.168.1.2"}
	config := &drivers.OntapStorageDriverConfig{
		CommonStorageDriverConfig: &drivers.CommonStorageDriverConfig{
			DebugTraceFlags: map[string]bool{"method": true},
		},
	}

	clientAPI := mockapi.NewMockOntapAPI(gomock.NewController(t))
	clientAPI.EXPECT().ExportRuleList(ctx, policyName).Return(existingRules, nil)
	clientAPI.EXPECT().ExportRuleCreate(ctx, policyName, gomock.Any(), config.NASType).Times(0)
	clientAPI.EXPECT().ExportRuleDestroy(ctx, policyName, 1).Times(1).Return(nil)
	clientAPI.EXPECT().ExportRuleDestroy(ctx, policyName, 2).Times(1).Return(nil)

	err := reconcileExportPolicyRules(ctx, policyName, desiredPolicyRules, clientAPI, config)
	assert.NoError(t, err)
}

func TestReconcileExportPolicyRules_NilDesiredRules(t *testing.T) {
	ctx := context.TODO()
	policyName := "testPolicy"
	var desiredPolicyRules []string
	existingRules := map[int]string{1: "192.168.1.1", 2: "192.168.1.2"}
	config := &drivers.OntapStorageDriverConfig{
		CommonStorageDriverConfig: &drivers.CommonStorageDriverConfig{
			DebugTraceFlags: map[string]bool{"method": true},
		},
	}

	clientAPI := mockapi.NewMockOntapAPI(gomock.NewController(t))
	clientAPI.EXPECT().ExportRuleList(ctx, policyName).Return(existingRules, nil)
	clientAPI.EXPECT().ExportRuleCreate(ctx, policyName, gomock.Any(), config.NASType).Times(0)
	clientAPI.EXPECT().ExportRuleDestroy(ctx, policyName, 1).Times(1).Return(nil)
	clientAPI.EXPECT().ExportRuleDestroy(ctx, policyName, 2).Times(1).Return(nil)

	err := reconcileExportPolicyRules(ctx, policyName, desiredPolicyRules, clientAPI, config)
	assert.NoError(t, err)
}

func TestReconcileExportPolicyRules_EmptyExistingRules(t *testing.T) {
	ctx := context.TODO()
	policyName := "testPolicy"
	desiredPolicyRules := []string{"192.168.1.1", "192.168.1.2"}
	existingRules := map[int]string{}
	config := &drivers.OntapStorageDriverConfig{
		CommonStorageDriverConfig: &drivers.CommonStorageDriverConfig{
			DebugTraceFlags: map[string]bool{"method": true},
		},
	}

	clientAPI := mockapi.NewMockOntapAPI(gomock.NewController(t))
	clientAPI.EXPECT().ExportRuleList(ctx, policyName).Return(existingRules, nil)
	clientAPI.EXPECT().ExportRuleCreate(ctx, policyName, "192.168.1.1", config.NASType).Return(nil).Times(1)
	clientAPI.EXPECT().ExportRuleCreate(ctx, policyName, "192.168.1.2", config.NASType).Return(nil).Times(1)
	clientAPI.EXPECT().ExportRuleDestroy(ctx, policyName, gomock.Any()).Times(0)

	err := reconcileExportPolicyRules(ctx, policyName, desiredPolicyRules, clientAPI, config)
	assert.NoError(t, err)
}

func TestReconcileExportPolicyRules_NilExistingRules(t *testing.T) {
	ctx := context.TODO()
	policyName := "testPolicy"
	desiredPolicyRules := []string{"192.168.1.1", "192.168.1.2"}
	var existingRules map[int]string
	config := &drivers.OntapStorageDriverConfig{
		CommonStorageDriverConfig: &drivers.CommonStorageDriverConfig{
			DebugTraceFlags: map[string]bool{"method": true},
		},
	}

	clientAPI := mockapi.NewMockOntapAPI(gomock.NewController(t))
	clientAPI.EXPECT().ExportRuleList(ctx, policyName).Return(existingRules, nil)
	clientAPI.EXPECT().ExportRuleCreate(ctx, policyName, "192.168.1.1", config.NASType).Return(nil).Times(1)
	clientAPI.EXPECT().ExportRuleCreate(ctx, policyName, "192.168.1.2", config.NASType).Return(nil).Times(1)
	clientAPI.EXPECT().ExportRuleDestroy(ctx, policyName, gomock.Any()).Times(0)

	err := reconcileExportPolicyRules(ctx, policyName, desiredPolicyRules, clientAPI, config)
	assert.NoError(t, err)
}

func TestReconcileExportPolicyRules_DuplicateDesiredRules(t *testing.T) {
	ctx := context.TODO()
	policyName := "testPolicy"
	desiredPolicyRules := []string{"192.168.1.1", "192.168.1.1"}
	existingRules := map[int]string{1: "192.168.1.1"}
	config := &drivers.OntapStorageDriverConfig{
		CommonStorageDriverConfig: &drivers.CommonStorageDriverConfig{
			DebugTraceFlags: map[string]bool{"method": true},
		},
	}

	clientAPI := mockapi.NewMockOntapAPI(gomock.NewController(t))
	clientAPI.EXPECT().ExportRuleList(ctx, policyName).Return(existingRules, nil)
	clientAPI.EXPECT().ExportRuleCreate(ctx, policyName, gomock.Any(), config.NASType).Times(0)
	clientAPI.EXPECT().ExportRuleDestroy(ctx, policyName, gomock.Any()).Times(0)

	err := reconcileExportPolicyRules(ctx, policyName, desiredPolicyRules, clientAPI, config)
	assert.NoError(t, err)
}

func TestReconcileExportPolicyRules_MatchingIpV4IpV6NoCreate(t *testing.T) {
	ctx := context.TODO()
	policyName := "testPolicy"
	desiredPolicyRules := []string{"192.168.1.1"}
	existingRules := map[int]string{1: "::ffff:192.168.1.1"}
	config := &drivers.OntapStorageDriverConfig{
		CommonStorageDriverConfig: &drivers.CommonStorageDriverConfig{
			DebugTraceFlags: map[string]bool{"method": true},
		},
	}

	clientAPI := mockapi.NewMockOntapAPI(gomock.NewController(t))
	clientAPI.EXPECT().ExportRuleList(ctx, policyName).Return(existingRules, nil)
	clientAPI.EXPECT().ExportRuleCreate(ctx, policyName, gomock.Any(), config.NASType).Times(0)
	clientAPI.EXPECT().ExportRuleDestroy(ctx, policyName, gomock.Any()).Times(0)

	err := reconcileExportPolicyRules(ctx, policyName, desiredPolicyRules, clientAPI, config)
	assert.NoError(t, err)
}

func TestReconcileExportPolicyRules_ExistingZapiRulesCreate(t *testing.T) {
	ctx := context.TODO()
	policyName := "testPolicy"
	desiredPolicyRules := []string{"192.168.1.1", "192.168.1.3", "192.168.1.4"}
	existingRules := map[int]string{1: "192.168.1.1, 192.168.1.2"}
	config := &drivers.OntapStorageDriverConfig{
		CommonStorageDriverConfig: &drivers.CommonStorageDriverConfig{
			DebugTraceFlags: map[string]bool{"method": true},
		},
	}

	clientAPI := mockapi.NewMockOntapAPI(gomock.NewController(t))
	clientAPI.EXPECT().ExportRuleList(ctx, policyName).Return(existingRules, nil)
	clientAPI.EXPECT().ExportRuleCreate(ctx, policyName, gomock.AnyOf("192.168.1.3", "192.168.1.4"), config.NASType).
		Return(nil).Times(2)
	clientAPI.EXPECT().ExportRuleDestroy(ctx, policyName, gomock.Any()).Times(0)

	err := reconcileExportPolicyRules(ctx, policyName, desiredPolicyRules, clientAPI, config)
	assert.NoError(t, err)
}

func TestReconcileExportPolicyRules_ExistingZapiRulesDelete(t *testing.T) {
	ctx := context.TODO()
	policyName := "testPolicy"
	desiredPolicyRules := []string{"192.168.1.3"}
	existingRules := map[int]string{1: "192.168.1.1, 192.168.1.2", 2: "192.168.1.3"}
	config := &drivers.OntapStorageDriverConfig{
		CommonStorageDriverConfig: &drivers.CommonStorageDriverConfig{
			DebugTraceFlags: map[string]bool{"method": true},
		},
	}

	clientAPI := mockapi.NewMockOntapAPI(gomock.NewController(t))
	clientAPI.EXPECT().ExportRuleList(ctx, policyName).Return(existingRules, nil)
	clientAPI.EXPECT().ExportRuleCreate(ctx, policyName, gomock.Any(), config.NASType).Times(0)
	clientAPI.EXPECT().ExportRuleDestroy(ctx, policyName, 1).Return(nil).Times(1)

	err := reconcileExportPolicyRules(ctx, policyName, desiredPolicyRules, clientAPI, config)
	assert.NoError(t, err)
}

func TestReconcileExportPolicyRules_DuplicateExistingZapiRulesDelete(t *testing.T) {
	ctx := context.TODO()
	policyName := "testPolicy"
	desiredPolicyRules := []string{"192.168.1.3", "192.168.1.1"}
	existingRules := map[int]string{1: "192.168.1.1, 192.168.1.2", 3: "192.168.1.1, 192.168.1.5", 2: "192.168.1.3"}
	config := &drivers.OntapStorageDriverConfig{
		CommonStorageDriverConfig: &drivers.CommonStorageDriverConfig{
			DebugTraceFlags: map[string]bool{"method": true},
		},
	}

	clientAPI := mockapi.NewMockOntapAPI(gomock.NewController(t))
	clientAPI.EXPECT().ExportRuleList(ctx, policyName).Return(existingRules, nil)
	clientAPI.EXPECT().ExportRuleCreate(ctx, policyName, gomock.Any(), config.NASType).Times(0)
	clientAPI.EXPECT().ExportRuleDestroy(ctx, policyName, gomock.AnyOf(1, 3)).Return(nil).Times(1)

	err := reconcileExportPolicyRules(ctx, policyName, desiredPolicyRules, clientAPI, config)
	assert.NoError(t, err)
}

func TestReconcileExportPolicyRules_DuplicateExistingMixZapiRestRulesDelete(t *testing.T) {
	ctx := context.TODO()
	policyName := "testPolicy"
	desiredPolicyRules := []string{"192.168.1.1"}
	existingRules := map[int]string{1: "192.168.1.1, 192.168.1.2", 2: "192.168.1.1"}
	config := &drivers.OntapStorageDriverConfig{
		CommonStorageDriverConfig: &drivers.CommonStorageDriverConfig{
			DebugTraceFlags: map[string]bool{"method": true},
		},
	}

	clientAPI := mockapi.NewMockOntapAPI(gomock.NewController(t))
	clientAPI.EXPECT().ExportRuleList(ctx, policyName).Return(existingRules, nil)
	clientAPI.EXPECT().ExportRuleCreate(ctx, policyName, gomock.Any(), config.NASType).Times(0)
	clientAPI.EXPECT().ExportRuleDestroy(ctx, policyName, gomock.AnyOf(1, 2)).Return(nil).Times(1)

	err := reconcileExportPolicyRules(ctx, policyName, desiredPolicyRules, clientAPI, config)
	assert.NoError(t, err)
}

func TestReconcileExportPolicyRules_MaxDeleteCount_ExactLimit(t *testing.T) {
	ctx := context.Background()
	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)

	policyName := "testPolicy"
	desiredPolicyRules := []string{"192.168.1.0"}
	existingRules := make(map[int]string)
	for i := 0; i <= 10; i++ {
		existingRules[i] = fmt.Sprintf("192.168.1.%d", i)
	}

	mockAPI.EXPECT().ExportRuleList(ctx, policyName).Return(existingRules, nil)
	mockAPI.EXPECT().ExportRuleCreate(ctx, policyName, gomock.Any(), gomock.Any()).Times(0)
	mockAPI.EXPECT().ExportRuleDestroy(ctx, policyName, gomock.Any()).Return(nil).Times(10)

	err := reconcileExportPolicyRules(ctx, policyName, desiredPolicyRules, mockAPI, &drivers.OntapStorageDriverConfig{})
	assert.NoError(t, err)
}

func TestReconcileExportPolicyRules_MaxDeleteCount_BelowLimit(t *testing.T) {
	ctx := context.Background()
	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)

	policyName := "testPolicy"
	desiredPolicyRules := []string{"192.168.1.0"}
	existingRules := make(map[int]string)
	for i := 0; i <= 5; i++ {
		existingRules[i] = fmt.Sprintf("192.168.1.%d", i)
	}

	mockAPI.EXPECT().ExportRuleList(ctx, policyName).Return(existingRules, nil)
	mockAPI.EXPECT().ExportRuleCreate(ctx, policyName, gomock.Any(), gomock.Any()).Times(0)
	mockAPI.EXPECT().ExportRuleDestroy(ctx, policyName, gomock.Any()).Return(nil).Times(5)

	err := reconcileExportPolicyRules(ctx, policyName, desiredPolicyRules, mockAPI, &drivers.OntapStorageDriverConfig{})
	assert.NoError(t, err)
}

func TestReconcileExportPolicyRules_MaxDeleteCount_ZeroDelete(t *testing.T) {
	ctx := context.Background()
	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)

	policyName := "testPolicy"
	desiredPolicyRules := []string{}
	existingRules := make(map[int]string)

	mockAPI.EXPECT().ExportRuleList(ctx, policyName).Return(existingRules, nil)
	mockAPI.EXPECT().ExportRuleCreate(ctx, policyName, gomock.Any(), gomock.Any()).Times(0)
	mockAPI.EXPECT().ExportRuleDestroy(ctx, policyName, gomock.Any()).Return(nil).Times(0)

	err := reconcileExportPolicyRules(ctx, policyName, desiredPolicyRules, mockAPI, &drivers.OntapStorageDriverConfig{})
	assert.NoError(t, err)
}

func TestReconcileExportPolicyRules_MaxDeleteCount_AboveLimit(t *testing.T) {
	ctx := context.Background()
	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)

	policyName := "testPolicy"
	desiredPolicyRules := []string{"192.168.1.0"}
	existingRules := make(map[int]string)
	for i := 0; i <= 20; i++ {
		existingRules[i] = fmt.Sprintf("192.168.1.%d", i)
	}

	mockAPI.EXPECT().ExportRuleList(ctx, policyName).Return(existingRules, nil)
	mockAPI.EXPECT().ExportRuleCreate(ctx, policyName, gomock.Any(), gomock.Any()).Times(0)
	mockAPI.EXPECT().ExportRuleDestroy(ctx, policyName, gomock.Any()).Return(nil).Times(10)

	err := reconcileExportPolicyRules(ctx, policyName, desiredPolicyRules, mockAPI, &drivers.OntapStorageDriverConfig{})
	assert.NoError(t, err)
}

func TestEnsureNodeAccessForPolicy_PolicyExist(t *testing.T) {
	ctx := context.Background()
	ontapConfig := newOntapStorageDriverConfig()
	policyName := "trident-fakeUUID"
	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)

	nodeIP := "1.1.1.1"
	nodes := make([]*tridentmodels.Node, 0)
	nodes = append(nodes, &tridentmodels.Node{Name: "node1", IPs: []string{nodeIP}})

	mockAPI.EXPECT().ExportPolicyExists(ctx, policyName).Times(1).Return(true, nil)
	// Return an empty set of rules when asked for them
	ruleListCall := mockAPI.EXPECT().ExportRuleList(gomock.Any(), policyName).Return(make(map[int]string), nil)
	// Ensure that the rules are created after getting an empty list of rules
	mockAPI.EXPECT().ExportRuleCreate(gomock.Any(), gomock.Any(), nodeIP,
		gomock.Any()).After(ruleListCall).Return(nil)

	ontapConfig.AutoExportPolicy = true
	ontapConfig.AutoExportCIDRs = []string{"0.0.0.0/0"}

	err := ensureNodeAccessForPolicy(ctx, nodes[0], mockAPI, ontapConfig, policyName)
	assert.NoError(t, err)
}

func TestEnsureNodeAccessForPolicy_PolicyDoesNotExist(t *testing.T) {
	ctx := context.Background()
	ontapConfig := newOntapStorageDriverConfig()
	policyName := "trident-fakeUUID"
	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)

	nodeIP := "1.1.1.1"
	nodes := make([]*tridentmodels.Node, 0)
	nodes = append(nodes, &tridentmodels.Node{Name: "node1", IPs: []string{nodeIP}})

	mockAPI.EXPECT().ExportPolicyExists(ctx, policyName).Times(1).Return(false, nil)
	mockAPI.EXPECT().ExportPolicyCreate(ctx, policyName).Times(1).Return(nil)
	// Return an empty set of rules when asked for them
	ruleListCall := mockAPI.EXPECT().ExportRuleList(gomock.Any(), policyName).Return(make(map[int]string), nil)
	// Ensure that the rules are created after getting an empty list of rules
	mockAPI.EXPECT().ExportRuleCreate(gomock.Any(), gomock.Any(), nodeIP,
		gomock.Any()).After(ruleListCall).Return(nil)

	ontapConfig.AutoExportPolicy = true
	ontapConfig.AutoExportCIDRs = []string{"0.0.0.0/0"}

	err := ensureNodeAccessForPolicy(ctx, nodes[0], mockAPI, ontapConfig, policyName)
	assert.NoError(t, err)
}

func TestEnsureNodeAccessForPolicy_NoCidrRuleMatch(t *testing.T) {
	ctx := context.Background()
	ontapConfig := newOntapStorageDriverConfig()
	policyName := "trident-fakeUUID"
	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)

	nodeIP := "1.1.1.1"
	nodes := make([]*tridentmodels.Node, 0)
	nodes = append(nodes, &tridentmodels.Node{Name: "node1", IPs: []string{nodeIP}})

	mockAPI.EXPECT().ExportPolicyExists(ctx, policyName).Times(1).Return(true, nil)
	// Return an empty set of rules when asked for them
	mockAPI.EXPECT().ExportRuleList(gomock.Any(), policyName).Return(make(map[int]string), nil)
	mockAPI.EXPECT().ExportRuleCreate(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Times(0)

	ontapConfig.AutoExportPolicy = true
	ontapConfig.AutoExportCIDRs = []string{"2.2.2.2/24"}

	err := ensureNodeAccessForPolicy(ctx, nodes[0], mockAPI, ontapConfig, policyName)
	assert.NoError(t, err)
}

func TestEnsureNodeAccessForPolicy_RuleAlreadyExist(t *testing.T) {
	ctx := context.Background()
	ontapConfig := newOntapStorageDriverConfig()
	policyName := "trident-fakeUUID"
	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)

	nodeIP := "1.1.1.1"
	nodes := make([]*tridentmodels.Node, 0)
	nodes = append(nodes, &tridentmodels.Node{Name: "node1", IPs: []string{nodeIP}})

	mockAPI.EXPECT().ExportPolicyExists(ctx, policyName).Times(1).Return(true, nil)
	// Return an empty set of rules when asked for them
	mockAPI.EXPECT().ExportRuleList(gomock.Any(), policyName).Return(map[int]string{1: "1.1.1.1"}, nil)
	mockAPI.EXPECT().ExportRuleCreate(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Times(0)

	ontapConfig.AutoExportPolicy = true
	ontapConfig.AutoExportCIDRs = []string{"0.0.0.0/0"}

	err := ensureNodeAccessForPolicy(ctx, nodes[0], mockAPI, ontapConfig, policyName)
	assert.NoError(t, err)
}

func TestEnsureNodeAccessForPolicy_AddRuleToPolicy(t *testing.T) {
	ctx := context.Background()
	ontapConfig := newOntapStorageDriverConfig()
	policyName := "trident-fakeUUID"
	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)

	nodeIP := "1.1.1.1"
	nodes := make([]*tridentmodels.Node, 0)
	nodes = append(nodes, &tridentmodels.Node{Name: "node1", IPs: []string{nodeIP}})

	mockAPI.EXPECT().ExportPolicyExists(ctx, policyName).Times(1).Return(true, nil)
	// Return an empty set of rules when asked for them
	ruleListCall := mockAPI.EXPECT().ExportRuleList(gomock.Any(), policyName).Times(1).Return(make(map[int]string), nil)
	// Ensure that the rules are created after getting an empty list of rules
	mockAPI.EXPECT().ExportRuleCreate(gomock.Any(), gomock.Any(), nodeIP,
		gomock.Any()).After(ruleListCall).Return(nil)

	ontapConfig.AutoExportPolicy = true
	ontapConfig.AutoExportCIDRs = []string{"0.0.0.0/0"}

	err := ensureNodeAccessForPolicy(ctx, nodes[0], mockAPI, ontapConfig, policyName)
	assert.NoError(t, err)
}

func TestEnsureNodeAccessForPolicy_NodeWithInvalidIPs(t *testing.T) {
	ctx := context.TODO()
	clientAPI := newMockOntapAPI(t)
	targetNode := &tridentmodels.Node{IPs: []string{"invalidIP"}}
	config := &drivers.OntapStorageDriverConfig{AutoExportCIDRs: []string{"192.168.1.0/24"}}
	policyName := "testPolicy"

	clientAPI.EXPECT().ExportPolicyExists(ctx, policyName).Return(true, nil)
	clientAPI.EXPECT().ExportRuleList(ctx, policyName).Return(map[int]string{1: "1.1.1.1"}, nil)
	clientAPI.EXPECT().ExportRuleCreate(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Times(0)

	err := ensureNodeAccessForPolicy(ctx, targetNode, clientAPI, config, policyName)
	assert.NoError(t, err)
}

func TestEnsureNodeAccessForPolicy_NodeWithNoIPs(t *testing.T) {
	ctx := context.TODO()
	clientAPI := newMockOntapAPI(t)
	targetNode := &tridentmodels.Node{IPs: []string{}}
	config := &drivers.OntapStorageDriverConfig{AutoExportCIDRs: []string{"192.168.1.0/24"}}
	policyName := "testPolicy"

	clientAPI.EXPECT().ExportPolicyExists(ctx, policyName).Return(true, nil)
	clientAPI.EXPECT().ExportRuleList(ctx, policyName).Return(map[int]string{1: "1.1.1.1"}, nil)
	clientAPI.EXPECT().ExportRuleCreate(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Times(0)

	err := ensureNodeAccessForPolicy(ctx, targetNode, clientAPI, config, policyName)
	assert.NoError(t, err)
}

func TestEnsureNodeAccessForPolicy_NodeWithMultipleIPs(t *testing.T) {
	ctx := context.TODO()
	clientAPI := newMockOntapAPI(t)
	targetNode := &tridentmodels.Node{IPs: []string{"192.168.1.1", "192.168.1.2"}}
	config := &drivers.OntapStorageDriverConfig{AutoExportCIDRs: []string{"192.168.1.0/24"}}
	policyName := "testPolicy"

	clientAPI.EXPECT().ExportPolicyExists(ctx, policyName).Return(true, nil)
	clientAPI.EXPECT().ExportRuleList(ctx, policyName).Return(map[int]string{1: "192.168.1.1"}, nil)
	clientAPI.EXPECT().ExportRuleCreate(ctx, policyName, "192.168.1.2", config.NASType).Return(nil)

	err := ensureNodeAccessForPolicy(ctx, targetNode, clientAPI, config, policyName)
	assert.NoError(t, err)
}

func TestEnsureNodeAccessForPolicy_NodeWithIPv6(t *testing.T) {
	ctx := context.TODO()
	clientAPI := newMockOntapAPI(t)
	targetNode := &tridentmodels.Node{IPs: []string{"2001:db8::1"}}
	config := &drivers.OntapStorageDriverConfig{AutoExportCIDRs: []string{"2001:db8::/32"}}
	policyName := "testPolicy"

	clientAPI.EXPECT().ExportPolicyExists(ctx, policyName).Return(true, nil)
	clientAPI.EXPECT().ExportRuleList(ctx, policyName).Return(map[int]string{}, nil)
	clientAPI.EXPECT().ExportRuleCreate(ctx, policyName, "2001:db8::1", config.NASType).Return(nil)

	err := ensureNodeAccessForPolicy(ctx, targetNode, clientAPI, config, policyName)
	assert.NoError(t, err)
}

func TestEnsureNodeAccessForPolicy_NodeWithMixedIPv4AndIPv6(t *testing.T) {
	ctx := context.TODO()
	clientAPI := newMockOntapAPI(t)
	targetNode := &tridentmodels.Node{IPs: []string{"192.168.1.1", "2001:db8::1"}}
	config := &drivers.OntapStorageDriverConfig{AutoExportCIDRs: []string{"192.168.1.0/24", "2001:db8::/32"}}
	policyName := "testPolicy"

	clientAPI.EXPECT().ExportPolicyExists(ctx, policyName).Return(true, nil)
	clientAPI.EXPECT().ExportRuleList(ctx, policyName).Return(map[int]string{1: "192.168.1.1"}, nil)
	clientAPI.EXPECT().ExportRuleCreate(ctx, policyName, "2001:db8::1", config.NASType).Return(nil)

	err := ensureNodeAccessForPolicy(ctx, targetNode, clientAPI, config, policyName)
	assert.NoError(t, err)
}

func TestEnsureNodeAccessForPolicy_NodeWithDuplicateIPs(t *testing.T) {
	ctx := context.TODO()
	clientAPI := newMockOntapAPI(t)
	targetNode := &tridentmodels.Node{IPs: []string{"192.168.1.1", "192.168.1.1"}}
	config := &drivers.OntapStorageDriverConfig{AutoExportCIDRs: []string{"192.168.1.0/24"}}
	policyName := "testPolicy"

	clientAPI.EXPECT().ExportPolicyExists(ctx, policyName).Return(true, nil)
	clientAPI.EXPECT().ExportRuleList(ctx, policyName).Return(map[int]string{1: "192.168.1.1"}, nil)
	clientAPI.EXPECT().ExportRuleCreate(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Times(0)

	err := ensureNodeAccessForPolicy(ctx, targetNode, clientAPI, config, policyName)
	assert.NoError(t, err)
}

func TestEnsureNodeAccessForPolicy_MatchingIPv4IPv6NoCreate(t *testing.T) {
	ctx := context.TODO()
	clientAPI := newMockOntapAPI(t)
	targetNode := &tridentmodels.Node{IPs: []string{"192.168.1.1"}}
	config := &drivers.OntapStorageDriverConfig{AutoExportCIDRs: []string{"192.168.1.0/24"}}
	policyName := "testPolicy"

	clientAPI.EXPECT().ExportPolicyExists(ctx, policyName).Return(true, nil)
	clientAPI.EXPECT().ExportRuleList(ctx, policyName).Return(map[int]string{1: "::ffff:192.168.1.1"}, nil)
	clientAPI.EXPECT().ExportRuleCreate(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Times(0)

	err := ensureNodeAccessForPolicy(ctx, targetNode, clientAPI, config, policyName)
	assert.NoError(t, err)
}

func TestEnsureNodeAccessForPolicy_WithErrorInApiOperation(t *testing.T) {
	ctx := context.Background()
	policyName := "trident-fakeUUID"

	nodeIP := "1.1.1.1"
	nodes := make([]*tridentmodels.Node, 0)
	nodes = append(nodes, &tridentmodels.Node{Name: "node1", IPs: []string{nodeIP}})

	// CASE 1: Error in checking if export policy exists
	mockAPI, driver := newMockOntapNasQtreeDriver(t)
	driver.Config.AutoExportPolicy = true
	driver.Config.AutoExportCIDRs = []string{"0.0.0.0/0"}
	mockAPI.EXPECT().ExportPolicyExists(ctx, gomock.Any()).Return(false, mockError)
	mockAPI.EXPECT().ExportPolicyCreate(ctx, gomock.Any()).Times(0)
	mockAPI.EXPECT().ExportRuleList(gomock.Any(), gomock.Any()).Times(0)
	mockAPI.EXPECT().ExportRuleCreate(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
	err := ensureNodeAccessForPolicy(ctx, nodes[0], mockAPI, &driver.Config, policyName)
	assert.Error(t, err, "expected error when checking for export policy")

	// CASE 2: Error in creating export policy
	mockAPI, driver = newMockOntapNasQtreeDriver(t)
	driver.Config.AutoExportPolicy = true
	driver.Config.AutoExportCIDRs = []string{"0.0.0.0/0"}
	mockAPI.EXPECT().ExportPolicyExists(ctx, gomock.Any()).Times(1).Return(false, nil)
	mockAPI.EXPECT().ExportPolicyCreate(ctx, policyName).Times(1).Return(mockError)
	mockAPI.EXPECT().ExportRuleList(gomock.Any(), gomock.Any()).Times(0)
	mockAPI.EXPECT().ExportRuleCreate(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
	err = ensureNodeAccessForPolicy(ctx, nodes[0], mockAPI, &driver.Config, policyName)
	assert.Error(t, err, "expected error when creating export policy")

	// CASE 3: Error in listing export policy rules, the rule should still be added
	mockAPI, driver = newMockOntapNasQtreeDriver(t)
	driver.Config.AutoExportPolicy = true
	driver.Config.AutoExportCIDRs = []string{"0.0.0.0/0"}
	mockAPI.EXPECT().ExportPolicyExists(ctx, gomock.Any()).Times(1).Return(true, nil)
	mockAPI.EXPECT().ExportRuleList(ctx, policyName).Times(1).Return(nil, mockError)
	mockAPI.EXPECT().ExportRuleCreate(ctx, policyName, nodeIP, gomock.Any()).Times(1).Return(nil)
	err = ensureNodeAccessForPolicy(ctx, nodes[0], mockAPI, &driver.Config, policyName)
	assert.NoError(t, err, "expected no error when listing export rules")

	// CASE 4: Error in creating export policy rule
	mockAPI, driver = newMockOntapNasQtreeDriver(t)
	driver.Config.AutoExportPolicy = true
	driver.Config.AutoExportCIDRs = []string{"0.0.0.0/0"}
	mockAPI.EXPECT().ExportPolicyExists(ctx, gomock.Any()).Times(1).Return(true, nil)
	mockAPI.EXPECT().ExportRuleList(ctx, policyName).Times(1).Return(make(map[int]string), nil)
	mockAPI.EXPECT().ExportRuleCreate(ctx, policyName, nodeIP, gomock.Any()).Times(1).Return(mockError)

	err = ensureNodeAccessForPolicy(ctx, nodes[0], mockAPI, &driver.Config, policyName)
	assert.Error(t, err, "expected error when creating export rule")
}

func TestEnsureNodeAccessForPolicy_ExportRuleCombinationForZapiAndRest(t *testing.T) {
	ctx := context.Background()
	policyName := "trident-fakeUUID"

	mockAPI, driver := newMockOntapNasQtreeDriver(t)
	driver.Config.AutoExportPolicy = true
	driver.Config.AutoExportCIDRs = []string{"0.0.0.0/0"}

	// CASE 1: desired rule matches the existing zapi format export rule

	nodeIP := "10.1.1.26"
	nodes := make([]*tridentmodels.Node, 0)
	nodes = append(nodes, &tridentmodels.Node{Name: "node1", IPs: []string{nodeIP}})

	zapiExportRule := map[int]string{1: "10.1.1.26, 10.1.1.0"}

	mockAPI.EXPECT().ExportPolicyExists(ctx, policyName).Times(1).Return(true, nil)
	mockAPI.EXPECT().ExportRuleList(gomock.Any(), policyName).Times(1).Return(zapiExportRule, nil)
	mockAPI.EXPECT().ExportRuleCreate(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Times(0)

	err := ensureNodeAccessForPolicy(ctx, nodes[0], mockAPI, &driver.Config, policyName)
	assert.NoError(t, err, "expected no error")

	// CASE 2: desired rule matches the existing REST format export rules

	nodeIP = "10.1.1.26"
	nodes = make([]*tridentmodels.Node, 0)
	nodes = append(nodes, &tridentmodels.Node{Name: "node1", IPs: []string{nodeIP}})

	restExportRule := map[int]string{1: "10.1.1.26", 2: "10.1.1.0"}

	mockAPI.EXPECT().ExportPolicyExists(ctx, policyName).Times(1).Return(true, nil)
	mockAPI.EXPECT().ExportRuleList(gomock.Any(), policyName).Times(1).Return(restExportRule, nil)
	mockAPI.EXPECT().ExportRuleCreate(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Times(0)

	err = ensureNodeAccessForPolicy(ctx, nodes[0], mockAPI, &driver.Config, policyName)
	assert.NoError(t, err, "expected no error")

	// CASE 3: create new rule with mixed existing zapi and rest rules

	nodeIP = "10.1.1.1"
	nodes = make([]*tridentmodels.Node, 0)
	nodes = append(nodes, &tridentmodels.Node{Name: "node1", IPs: []string{nodeIP}})

	restExportRule = map[int]string{1: "10.1.1.2, 10.1.1.3", 2: "10.1.1.4"}

	mockAPI.EXPECT().ExportPolicyExists(ctx, policyName).Times(1).Return(true, nil)
	mockAPI.EXPECT().ExportRuleList(gomock.Any(), policyName).Times(1).Return(restExportRule, nil)
	mockAPI.EXPECT().ExportRuleCreate(ctx, policyName, nodeIP, gomock.Any()).Return(nil).Times(1)

	err = ensureNodeAccessForPolicy(ctx, nodes[0], mockAPI, &driver.Config, policyName)
	assert.NoError(t, err, "expected no error")

	// CASE 4: duplicate ips in existing zapi and rest rules, no create

	nodeIP = "10.1.1.1"
	nodes = make([]*tridentmodels.Node, 0)
	nodes = append(nodes, &tridentmodels.Node{Name: "node1", IPs: []string{nodeIP}})

	restExportRule = map[int]string{1: "10.1.1.1, 10.1.1.3", 2: "10.1.1.1"}

	mockAPI.EXPECT().ExportPolicyExists(ctx, policyName).Times(1).Return(true, nil)
	mockAPI.EXPECT().ExportRuleList(gomock.Any(), policyName).Times(1).Return(restExportRule, nil)
	mockAPI.EXPECT().ExportRuleCreate(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Times(0)

	err = ensureNodeAccessForPolicy(ctx, nodes[0], mockAPI, &driver.Config, policyName)
	assert.NoError(t, err, "expected no error")
}

func TestEnsureNodeAccessForPolicy_OverlappingStringInIPs(t *testing.T) {
	ctx := context.Background()
	policyName := "trident-fakeUUID"

	// intentionally added extra space in the IP address to cover the case where the IP address may have extra space
	node1IP := "10.10.1.118 "
	node2IP := " 10.10.1.11"
	node := &tridentmodels.Node{
		Name: "node1", IPs: []string{node1IP, node2IP},
	}

	mockAPI, driver := newMockOntapNasQtreeDriver(t)
	driver.Config.AutoExportPolicy = true
	driver.Config.AutoExportCIDRs = []string{"0.0.0.0/0"}

	// CASE 1: desired rules for the node matches the existing zapi format export rule

	zapiExportRule := map[int]string{1: "10.10.1.118, 10.10.1.11"}

	mockAPI.EXPECT().ExportPolicyExists(ctx, policyName).Times(1).Return(true, nil)
	mockAPI.EXPECT().ExportRuleList(gomock.Any(), policyName).Times(1).Return(zapiExportRule, nil)

	err := ensureNodeAccessForPolicy(ctx, node, mockAPI, &driver.Config, policyName)
	assert.NoError(t, err, "expected no error")

	// CASE 2: both desired rules for the node does not matches the existing zapi format export rule

	zapiExportRule = map[int]string{1: "10.10.1.222, 10.10.1.223"}

	mockAPI.EXPECT().ExportPolicyExists(ctx, policyName).Times(1).Return(true, nil)
	mockAPI.EXPECT().ExportRuleList(gomock.Any(), policyName).Times(1).Return(zapiExportRule, nil)
	mockAPI.EXPECT().ExportRuleCreate(ctx, policyName, strings.TrimSpace(node2IP), gomock.Any()).Times(1).Return(nil)
	mockAPI.EXPECT().ExportRuleCreate(ctx, policyName, strings.TrimSpace(node1IP), gomock.Any()).Times(1).Return(nil)

	err = ensureNodeAccessForPolicy(ctx, node, mockAPI, &driver.Config, policyName)
	assert.NoError(t, err, "expected no error")

	// CASE 3: one desired rule for the node does not match the existing zapi format export rule

	zapiExportRule = map[int]string{1: "10.10.1.11, 10.10.1.223"}

	mockAPI.EXPECT().ExportPolicyExists(ctx, policyName).Times(1).Return(true, nil)
	mockAPI.EXPECT().ExportRuleList(gomock.Any(), policyName).Times(1).Return(zapiExportRule, nil)
	mockAPI.EXPECT().ExportRuleCreate(ctx, policyName, strings.TrimSpace(node1IP), gomock.Any()).Times(1).Return(nil)

	err = ensureNodeAccessForPolicy(ctx, node, mockAPI, &driver.Config, policyName)
	assert.NoError(t, err, "expected no error")

	// CASE 4: desired rules for the node matches the existing REST format export rule

	restExportRule := map[int]string{1: "10.10.1.118", 2: "10.10.1.11"}

	mockAPI.EXPECT().ExportPolicyExists(ctx, policyName).Times(1).Return(true, nil)
	mockAPI.EXPECT().ExportRuleList(gomock.Any(), policyName).Times(1).Return(restExportRule, nil)

	err = ensureNodeAccessForPolicy(ctx, node, mockAPI, &driver.Config, policyName)
	assert.NoError(t, err, "expected no error")

	// CASE 5: both desired rules for the node does not match the existing REST format export rule

	restExportRule = map[int]string{1: "10.10.1.222", 2: "10.10.1.223"}

	mockAPI.EXPECT().ExportPolicyExists(ctx, policyName).Times(1).Return(true, nil)
	mockAPI.EXPECT().ExportRuleList(gomock.Any(), policyName).Times(1).Return(restExportRule, nil)
	mockAPI.EXPECT().ExportRuleCreate(ctx, policyName, strings.TrimSpace(node2IP), gomock.Any()).Times(1).Return(nil)
	mockAPI.EXPECT().ExportRuleCreate(ctx, policyName, strings.TrimSpace(node1IP), gomock.Any()).Times(1).Return(nil)

	err = ensureNodeAccessForPolicy(ctx, node, mockAPI, &driver.Config, policyName)
	assert.NoError(t, err, "expected no error")

	// CASE 6: one desired rule f for the node does not match the existing REST format export rule

	restExportRule = map[int]string{1: "10.10.1.11", 2: "10.10.1.223"}

	mockAPI.EXPECT().ExportPolicyExists(ctx, policyName).Times(1).Return(true, nil)
	mockAPI.EXPECT().ExportRuleList(gomock.Any(), policyName).Times(1).Return(restExportRule, nil)
	mockAPI.EXPECT().ExportRuleCreate(ctx, policyName, strings.TrimSpace(node1IP), gomock.Any()).Times(1).Return(nil)

	err = ensureNodeAccessForPolicy(ctx, node, mockAPI, &driver.Config, policyName)
	assert.NoError(t, err, "expected no error")
}

func TestEnsureNodeAccessForPolicyAndApply_Success(t *testing.T) {
	ctx := context.Background()
	ontapConfig := newOntapStorageDriverConfig()
	policyName := "trident-fakeUUID"
	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)

	nodeIP := "1.1.1.1"
	nodes := make([]*tridentmodels.Node, 0)
	nodes = append(nodes, &tridentmodels.Node{Name: "node1", IPs: []string{nodeIP}})

	mockAPI.EXPECT().ExportPolicyExists(ctx, policyName).Times(1).Return(true, nil)
	ruleListCall := mockAPI.EXPECT().ExportRuleList(gomock.Any(), policyName).Return(make(map[int]string), nil)
	mockAPI.EXPECT().ExportRuleCreate(gomock.Any(), gomock.Any(), nodeIP, gomock.Any()).After(ruleListCall).Return(nil)

	ontapConfig.AutoExportPolicy = true
	ontapConfig.AutoExportCIDRs = []string{"0.0.0.0/0"}

	// applyPolicy callback should be called and return success
	applyPolicyCalled := false
	applyPolicy := func() error {
		applyPolicyCalled = true
		return nil
	}

	err := ensureNodeAccessForPolicyAndApply(ctx, nodes[0], mockAPI, ontapConfig, policyName, applyPolicy)
	assert.NoError(t, err)
	assert.True(t, applyPolicyCalled, "applyPolicy callback should have been called")
}

func TestEnsureNodeAccessForPolicyAndApply_ApplyPolicyError(t *testing.T) {
	ctx := context.Background()
	ontapConfig := newOntapStorageDriverConfig()
	policyName := "trident-fakeUUID"
	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)

	nodeIP := "1.1.1.1"
	nodes := make([]*tridentmodels.Node, 0)
	nodes = append(nodes, &tridentmodels.Node{Name: "node1", IPs: []string{nodeIP}})

	mockAPI.EXPECT().ExportPolicyExists(ctx, policyName).Times(1).Return(true, nil)
	ruleListCall := mockAPI.EXPECT().ExportRuleList(gomock.Any(), policyName).Return(make(map[int]string), nil)
	mockAPI.EXPECT().ExportRuleCreate(gomock.Any(), gomock.Any(), nodeIP, gomock.Any()).After(ruleListCall).Return(nil)

	ontapConfig.AutoExportPolicy = true
	ontapConfig.AutoExportCIDRs = []string{"0.0.0.0/0"}

	// applyPolicy callback returns an error
	applyPolicyErr := errors.New("error setting export policy on volume")
	applyPolicy := func() error {
		return applyPolicyErr
	}

	err := ensureNodeAccessForPolicyAndApply(ctx, nodes[0], mockAPI, ontapConfig, policyName, applyPolicy)
	assert.Error(t, err)
	assert.Equal(t, applyPolicyErr, err, "error from applyPolicy should be propagated")
}

func TestEnsureNodeAccessForPolicyAndApply_NilCallback(t *testing.T) {
	ctx := context.Background()
	ontapConfig := newOntapStorageDriverConfig()
	policyName := "trident-fakeUUID"
	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)

	nodeIP := "1.1.1.1"
	nodes := make([]*tridentmodels.Node, 0)
	nodes = append(nodes, &tridentmodels.Node{Name: "node1", IPs: []string{nodeIP}})

	mockAPI.EXPECT().ExportPolicyExists(ctx, policyName).Times(1).Return(true, nil)
	ruleListCall := mockAPI.EXPECT().ExportRuleList(gomock.Any(), policyName).Return(make(map[int]string), nil)
	mockAPI.EXPECT().ExportRuleCreate(gomock.Any(), gomock.Any(), nodeIP, gomock.Any()).After(ruleListCall).Return(nil)

	ontapConfig.AutoExportPolicy = true
	ontapConfig.AutoExportCIDRs = []string{"0.0.0.0/0"}

	// nil applyPolicy callback should work without error
	err := ensureNodeAccessForPolicyAndApply(ctx, nodes[0], mockAPI, ontapConfig, policyName, nil)
	assert.NoError(t, err)
}

func TestEnsureNodeAccessForPolicyAndApply_EarlyError_ApplyPolicyNotCalled(t *testing.T) {
	ctx := context.Background()
	ontapConfig := newOntapStorageDriverConfig()
	policyName := "trident-fakeUUID"
	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)

	nodeIP := "1.1.1.1"
	nodes := make([]*tridentmodels.Node, 0)
	nodes = append(nodes, &tridentmodels.Node{Name: "node1", IPs: []string{nodeIP}})

	// ExportPolicyExists returns an error
	expectedErr := errors.New("API error checking policy")
	mockAPI.EXPECT().ExportPolicyExists(ctx, policyName).Times(1).Return(false, expectedErr)

	ontapConfig.AutoExportPolicy = true
	ontapConfig.AutoExportCIDRs = []string{"0.0.0.0/0"}

	// applyPolicy callback should NOT be called when an earlier step fails
	applyPolicyCalled := false
	applyPolicy := func() error {
		applyPolicyCalled = true
		return nil
	}

	err := ensureNodeAccessForPolicyAndApply(ctx, nodes[0], mockAPI, ontapConfig, policyName, applyPolicy)
	assert.Error(t, err)
	assert.False(t, applyPolicyCalled, "applyPolicy callback should NOT have been called on early error")
}

func TestEnsureNodeAccessForPolicyAndApply_PolicyCreatedAndApplied(t *testing.T) {
	ctx := context.Background()
	ontapConfig := newOntapStorageDriverConfig()
	policyName := "trident-fakeUUID"
	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)

	nodeIP := "1.1.1.1"
	nodes := make([]*tridentmodels.Node, 0)
	nodes = append(nodes, &tridentmodels.Node{Name: "node1", IPs: []string{nodeIP}})

	// Policy doesn't exist, should be created
	mockAPI.EXPECT().ExportPolicyExists(ctx, policyName).Times(1).Return(false, nil)
	mockAPI.EXPECT().ExportPolicyCreate(ctx, policyName).Times(1).Return(nil)
	ruleListCall := mockAPI.EXPECT().ExportRuleList(gomock.Any(), policyName).Return(make(map[int]string), nil)
	mockAPI.EXPECT().ExportRuleCreate(gomock.Any(), gomock.Any(), nodeIP, gomock.Any()).After(ruleListCall).Return(nil)

	ontapConfig.AutoExportPolicy = true
	ontapConfig.AutoExportCIDRs = []string{"0.0.0.0/0"}

	applyPolicyCalled := false
	applyPolicy := func() error {
		applyPolicyCalled = true
		return nil
	}

	err := ensureNodeAccessForPolicyAndApply(ctx, nodes[0], mockAPI, ontapConfig, policyName, applyPolicy)
	assert.NoError(t, err)
	assert.True(t, applyPolicyCalled, "applyPolicy callback should have been called after policy creation")
}

func TestIsDefaultAuthTypeOfType(t *testing.T) {
	response := api.IscsiInitiatorAuth{
		AuthType: "fakeAuthType",
	}

	actual := isDefaultAuthTypeOfType(response, "fakeAuthType")

	assert.True(t, actual)
}

func TestIsDefaultAuthTypeNone(t *testing.T) {
	// Test1: AuthType is "none"
	response := api.IscsiInitiatorAuth{
		AuthType: "none",
	}

	actual := IsDefaultAuthTypeNone(response)

	assert.True(t, actual)

	// Test2: AuthType is not "none"
	response = api.IscsiInitiatorAuth{
		AuthType: "chap",
	}

	actual = IsDefaultAuthTypeNone(response)

	assert.False(t, actual)

	// Test3: AuthType field empty
	response = api.IscsiInitiatorAuth{}

	actual = IsDefaultAuthTypeNone(response)

	assert.False(t, actual)
}

func TestIsDefaultAuthTypeCHAP(t *testing.T) {
	// Test1: AuthType is "chap"
	response := api.IscsiInitiatorAuth{
		AuthType: "CHAP",
	}

	actual := IsDefaultAuthTypeCHAP(response)

	assert.True(t, actual)

	// Test2: AuthType is not "chap"
	response = api.IscsiInitiatorAuth{
		AuthType: "none",
	}

	actual = IsDefaultAuthTypeCHAP(response)

	assert.False(t, actual)

	// Test3: AuthType field empty
	response = api.IscsiInitiatorAuth{}

	actual = IsDefaultAuthTypeCHAP(response)

	assert.False(t, actual)
}

func TestIsDefaultAuthTypeDeny(t *testing.T) {
	// Test1: AuthType is "chap"
	response := api.IscsiInitiatorAuth{
		AuthType: "deny",
	}

	actual := IsDefaultAuthTypeDeny(response)

	assert.True(t, actual)

	// Test2: AuthType is not "deny"
	response = api.IscsiInitiatorAuth{
		AuthType: "chap",
	}

	actual = IsDefaultAuthTypeDeny(response)

	assert.False(t, actual)

	// Test3: AuthType field empty
	response = api.IscsiInitiatorAuth{}

	actual = IsDefaultAuthTypeDeny(response)

	assert.False(t, actual)
}

func mockValidate(_ context.Context) error {
	return nil
}

func mockValidate_Error(_ context.Context) error {
	return errors.New("Error while validating")
}

func TestInitializeSANDriver(t *testing.T) {
	// Test-1: Positive flow
	ctx := context.Background()
	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)
	commonConfig := &drivers.CommonStorageDriverConfig{
		DebugTraceFlags: map[string]bool{"method": true},
	}
	config := &drivers.OntapStorageDriverConfig{
		CommonStorageDriverConfig: commonConfig,
		UseCHAP:                   true,
		IgroupName:                "",
		SVM:                       "testSVM",
		Username:                  "testUsername",
		Password:                  "testPassword",
		ChapUsername:              "chapUsername",
		ChapTargetUsername:        "chapTargetUsername",
		ChapInitiatorSecret:       "chapInitiatorSecret",
		ChapTargetInitiatorSecret: "chapTargetInitiatorSecret",
	}

	config.SANType = sa.ISCSI

	response := api.IscsiInitiatorAuth{
		AuthType: "none",
	}
	lun := []api.Lun{}
	backendUUID := "testBackendUUID"
	driverContext := tridentconfig.ContextCSI
	expectedIgroupName := getDefaultIgroupName(driverContext, backendUUID)
	mockAPI.EXPECT().IgroupCreate(ctx, expectedIgroupName, "iscsi", "linux").Return(nil)
	mockAPI.EXPECT().IscsiInitiatorGetDefaultAuth(ctx).Return(response, nil)
	mockAPI.EXPECT().LunList(ctx, "*").Return(lun, nil)
	mockAPI.EXPECT().IscsiInitiatorSetDefaultAuth(ctx, "CHAP", config.ChapUsername, config.ChapInitiatorSecret,
		config.ChapTargetUsername, config.ChapTargetInitiatorSecret).Return(nil)

	err := InitializeSANDriver(ctx, driverContext, mockAPI, config, mockValidate, backendUUID)

	assert.NoError(t, err)

	// Test-2: UseChap is false
	config.UseCHAP = false
	response.AuthType = "deny"
	mockCtrl = gomock.NewController(t)
	mockAPI = mockapi.NewMockOntapAPI(mockCtrl)
	mockAPI.EXPECT().IgroupCreate(ctx, expectedIgroupName, "iscsi", "linux").Return(nil)
	mockAPI.EXPECT().IscsiInitiatorGetDefaultAuth(ctx).Return(response, nil)

	err = InitializeSANDriver(ctx, driverContext, mockAPI, config, mockValidate, backendUUID)

	assert.Error(t, err)

	// Test-3: Testing error flow : IscsiInitiatorSetDefaultAuth returns error
	config.UseCHAP = true
	response.AuthType = "none"
	mockCtrl = gomock.NewController(t)
	mockAPI = mockapi.NewMockOntapAPI(mockCtrl)
	mockAPI.EXPECT().IgroupCreate(ctx, expectedIgroupName, "iscsi", "linux").Return(nil)
	mockAPI.EXPECT().IscsiInitiatorGetDefaultAuth(ctx).Return(response, nil)
	mockAPI.EXPECT().LunList(ctx, "*").Return(lun, nil)
	mockAPI.EXPECT().IscsiInitiatorSetDefaultAuth(ctx, "CHAP", config.ChapUsername, config.ChapInitiatorSecret,
		config.ChapTargetUsername, config.ChapTargetInitiatorSecret).Return(errors.New("Error setting default auth"))

	err = InitializeSANDriver(ctx, driverContext, mockAPI, config, mockValidate, backendUUID)

	assert.Error(t, err)

	// Test-4: Testing error flow : error with CHAP credentials
	config.UseCHAP = true
	response.AuthType = "deny"
	mockCtrl = gomock.NewController(t)
	mockAPI = mockapi.NewMockOntapAPI(mockCtrl)
	mockAPI.EXPECT().IgroupCreate(ctx, expectedIgroupName, "iscsi", "linux").Return(nil)
	mockAPI.EXPECT().IscsiInitiatorGetDefaultAuth(ctx).Return(response, nil)

	err = InitializeSANDriver(ctx, driverContext, mockAPI, config, mockValidate, backendUUID)

	assert.Error(t, err)

	// Test-5: Testing error flow : LunList returns error
	config.UseCHAP = true
	response.AuthType = "none"
	mockCtrl = gomock.NewController(t)
	mockAPI = mockapi.NewMockOntapAPI(mockCtrl)
	mockAPI.EXPECT().IgroupCreate(ctx, expectedIgroupName, "iscsi", "linux").Return(nil)
	mockAPI.EXPECT().IscsiInitiatorGetDefaultAuth(ctx).Return(response, nil)
	mockAPI.EXPECT().LunList(ctx, "*").Return(lun, errors.New("error enumerating LUNs"))

	err = InitializeSANDriver(ctx, driverContext, mockAPI, config, mockValidate, backendUUID)

	assert.Error(t, err)

	// Test-6: Testing error flow : Error enabling chap for exiting luns
	dummyLun := api.Lun{
		Comment:      "dummyLun",
		SerialNumber: "testSerialNumber",
	}
	config.UseCHAP = true
	response.AuthType = "none"
	mockCtrl = gomock.NewController(t)
	mockAPI = mockapi.NewMockOntapAPI(mockCtrl)
	mockAPI.EXPECT().IgroupCreate(ctx, expectedIgroupName, "iscsi", "linux").Return(nil)
	mockAPI.EXPECT().IscsiInitiatorGetDefaultAuth(ctx).Return(response, nil)
	mockAPI.EXPECT().LunList(ctx, "*").Return([]api.Lun{dummyLun}, nil)

	err = InitializeSANDriver(ctx, driverContext, mockAPI, config, mockValidate, backendUUID)

	assert.Error(t, err)

	// Test-7: Testing error flow : validate retuns error
	config.UseCHAP = true
	response.AuthType = "none"
	mockCtrl = gomock.NewController(t)
	mockAPI = mockapi.NewMockOntapAPI(mockCtrl)

	err = InitializeSANDriver(ctx, driverContext, mockAPI, config, mockValidate_Error, backendUUID)

	assert.Error(t, err)

	// Test-8: Testing error flow : LunList returns error
	config.UseCHAP = true
	response.AuthType = "none"
	mockCtrl = gomock.NewController(t)
	mockAPI = mockapi.NewMockOntapAPI(mockCtrl)
	mockAPI.EXPECT().IgroupCreate(ctx, expectedIgroupName, "iscsi",
		"linux").Return(errors.New("ensureIGroupExists returned error"))

	err = InitializeSANDriver(ctx, driverContext, mockAPI, config, mockValidate, backendUUID)

	assert.Error(t, err)

	// Test-9: Testing error flow : IscsiInitiatorGetDefaultAuth returns error
	config.UseCHAP = true
	response.AuthType = "none"
	mockCtrl = gomock.NewController(t)
	mockAPI = mockapi.NewMockOntapAPI(mockCtrl)
	mockAPI.EXPECT().IgroupCreate(ctx, expectedIgroupName, "iscsi", "linux").Return(nil)
	mockAPI.EXPECT().IscsiInitiatorGetDefaultAuth(ctx).Return(response, errors.New("error getting default auth"))

	err = InitializeSANDriver(ctx, driverContext, mockAPI, config, mockValidate, backendUUID)

	assert.Error(t, err)

	// Test-10: Do not enable CHAP if any LUNs already exisit
	config.UseCHAP = true
	response.AuthType = "none"
	mockCtrl = gomock.NewController(t)
	mockAPI = mockapi.NewMockOntapAPI(mockCtrl)
	mockAPI.EXPECT().IgroupCreate(ctx, expectedIgroupName, "iscsi", "linux").Return(nil)
	mockAPI.EXPECT().IscsiInitiatorGetDefaultAuth(ctx).Return(response, nil)
	mockAPI.EXPECT().LunList(ctx, "*").Return([]api.Lun{dummyLun}, nil)

	err = InitializeSANDriver(ctx, driverContext, mockAPI, config, mockValidate, backendUUID)

	assert.Error(t, err)
	assert.Equal(t, "will not enable CHAP for SVM testSVM; 1 existing LUNs would lose access", err.Error())
}

func TestEMSHeartbeat(t *testing.T) {
	ctx := context.Background()
	mockAPI, driver := newMockOntapNASDriverWithSVM(t, "SVM1")
	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)
	driver.telemetry = &Telemetry{
		Plugin: driver.Name(),
		SVM:    "SVM1",
		Driver: driver,
		done:   make(chan struct{}),
	}
	driver.telemetry.TridentVersion = tridentconfig.OrchestratorVersion.String()
	driver.telemetry.TridentBackendUUID = BackendUUID
	hostname, _ := os.Hostname()
	message, _ := json.Marshal(driver.GetTelemetry())
	mockAPI.EXPECT().EmsAutosupportLog(ctx, "ontap-nas", "1", false, "heartbeat", hostname, string(message), 1,
		"trident", 5).AnyTimes()

	EMSHeartbeat(ctx, driver)
}

// TestNewTelemetryRunContext verifies the context-derivation helper used by Start: the returned
// context is decoupled from the caller's cancellation/deadline (e.g. a bounded bootstrap
// context, or a REST/CRD request context that is cancelled as soon as the caller's handler
// function returns), and the returned CancelFunc can still interrupt it. This is a pure,
// synchronous check of the helper itself, so it doesn't need a goroutine, a mock driver, or a
// real ~10s HousekeepingStartupDelay wait.
func TestNewTelemetryRunContext(t *testing.T) {
	callerCtx, callerCancel := context.WithCancel(context.Background())
	callerCancel() // simulate a bounded/request-scoped caller context that dies before Start is even called
	assert.Error(t, callerCtx.Err())

	ctx, cancel := newTelemetryRunContext(callerCtx)
	defer cancel()

	assert.NoError(t, ctx.Err(), "derived context should not inherit the caller's cancellation")

	cancel()
	assert.ErrorIs(t, ctx.Err(), context.Canceled,
		"cancel should still be able to interrupt the derived context")
}

func TestNewCleanupContext(t *testing.T) {
	type contextKey struct{}
	parent := context.WithValue(context.Background(), contextKey{}, "request-value")
	callerCtx, callerCancel := context.WithCancel(parent)
	callerCancel()

	cleanupCtx, cleanupCancel := newCleanupContext(callerCtx)
	defer cleanupCancel()

	assert.NoError(t, cleanupCtx.Err(), "cleanup should not inherit caller cancellation")
	assert.Equal(t, "request-value", cleanupCtx.Value(contextKey{}))
	deadline, hasDeadline := cleanupCtx.Deadline()
	assert.True(t, hasDeadline)
	assert.WithinDuration(t, time.Now().Add(ontapCleanupTimeout), deadline, time.Second)

	cleanupCancel()
	assert.ErrorIs(t, cleanupCtx.Err(), context.Canceled)
}

// TestTelemetryStart_SetsCancel verifies that Start wires up t.cancel (recorded synchronously,
// before the goroutine is spawned) so Stop has something to call. This package's test suite has
// dozens of pre-existing driver.Initialize() calls that start a Telemetry goroutine and never
// Stop() it (a separate, pre-existing test-hygiene gap); any test that keeps the process alive
// past the real ~10s HousekeepingStartupDelay risks one of those leaked goroutines firing into
// an unrelated, already-finished mock controller. Checking t.cancel synchronously avoids that.
func TestTelemetryStart_SetsCancel(t *testing.T) {
	_, driver := newMockOntapNASDriverWithSVM(t, "SVM1")

	telemetry := &Telemetry{
		Plugin: driver.Name(),
		SVM:    "SVM1",
		Driver: driver,
		done:   make(chan struct{}),
		ticker: time.NewTicker(time.Hour), // avoid a real heartbeat firing during the test
	}
	defer telemetry.ticker.Stop()
	defer telemetry.Stop()

	telemetry.Start(context.Background())

	assert.NotNil(t, telemetry.cancel, "Start should record a cancel func so Stop can interrupt in-flight work")
}

// TestTelemetryStop_CallsCancel verifies that Stop invokes t.cancel (not just closing t.done for
// future ticks), so a heartbeat call blocked on the goroutine's context is interrupted rather
// than left to run until it finishes or errors on its own. cancel is injected directly so this
// doesn't depend on Start's goroutine or timing.
func TestTelemetryStop_CallsCancel(t *testing.T) {
	canceled := false
	telemetry := &Telemetry{
		done:   make(chan struct{}),
		ticker: time.NewTicker(time.Hour), // avoid a real heartbeat firing during the test
		cancel: func() { canceled = true },
	}
	defer telemetry.ticker.Stop()

	telemetry.Stop()

	assert.True(t, canceled, "Stop should call cancel to interrupt in-flight work")
}

// TestTelemetryStop_NilCancel verifies that Stop tolerates a nil cancel func, e.g. for a
// Telemetry that was constructed for tests without calling Start.
func TestTelemetryStop_NilCancel(t *testing.T) {
	telemetry := &Telemetry{
		done:   make(chan struct{}),
		ticker: time.NewTicker(time.Hour),
	}
	defer telemetry.ticker.Stop()

	assert.NotPanics(t, telemetry.Stop)
}

// TestTickerChannel verifies the nil-ticker guard used by Telemetry.Start. NewOntapTelemetry
// leaves Telemetry.ticker nil when usageHeartbeat is configured to <= 0 hours (heartbeat
// disabled); reading ticker.C directly in that case would panic with a nil-pointer dereference
// as soon as Start's goroutine reached its select loop. tickerChannel must return a nil channel
// instead, which is safe to read from a select (it is simply never selected).
func TestTickerChannel(t *testing.T) {
	t.Run("nil ticker returns nil channel", func(t *testing.T) {
		assert.Nil(t, tickerChannel(nil))
	})

	t.Run("non-nil ticker returns its channel", func(t *testing.T) {
		ticker := time.NewTicker(time.Hour)
		defer ticker.Stop()
		assert.Equal(t, (<-chan time.Time)(ticker.C), tickerChannel(ticker))
	})
}

func TestRefreshDynamicTelemetry(t *testing.T) {
	ctx := context.Background()
	mockAPI, driver := newMockOntapNASDriverWithSVM(t, "SVM1")
	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")

	// Test 1: With nil telemetry (should not panic and should return early)
	// Temporarily set telemetry to nil
	originalTelemetry := driver.telemetry
	driver.telemetry = nil
	refreshDynamicTelemetry(ctx, driver)
	// Restore telemetry for next test
	driver.telemetry = originalTelemetry

	// Test 2: With valid telemetry (should call UpdateDynamicTelemetry)
	driver.telemetry = &Telemetry{
		Plugin: driver.Name(),
		SVM:    "SVM1",
		Driver: driver,
		done:   make(chan struct{}),
	}
	driver.telemetry.TridentVersion = tridentconfig.OrchestratorVersion.String()
	driver.telemetry.TridentBackendUUID = BackendUUID

	// Store initial values
	initialClusterUID := driver.telemetry.PlatformUID
	initialNodeCount := driver.telemetry.PlatformNodeCount
	initialPlatformVersion := driver.telemetry.PlatformVersion
	initialTridentProtectVersion := driver.telemetry.TridentProtectVersion

	// Call refreshDynamicTelemetry
	refreshDynamicTelemetry(ctx, driver)

	// Verify the function completed without error and telemetry object is intact
	assert.NotNil(t, driver.telemetry)
	assert.Equal(t, driver.Name(), driver.telemetry.Plugin)
	assert.Equal(t, "SVM1", driver.telemetry.SVM)
	assert.Equal(t, tridentconfig.OrchestratorVersion.String(), driver.telemetry.TridentVersion)
	assert.Equal(t, BackendUUID, driver.telemetry.TridentBackendUUID)

	// Note: The actual dynamic fields won't change in this unit test since tridentconfig.UpdateDynamicTelemetry
	// is a global function that would need integration with the CSI helper. The test ensures the function
	// doesn't panic and processes the telemetry object correctly.
	_ = initialClusterUID
	_ = initialNodeCount
	_ = initialPlatformVersion
	_ = initialTridentProtectVersion
}

func TestLunUnmapAllIgroups(t *testing.T) {
	// Test-1 : Positive flow
	ctx := context.Background()
	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)
	lunpath := "fakelunPath"
	igroups := []string{"iGroup1", "iGroup2"}
	mockAPI.EXPECT().LunListIgroupsMapped(ctx, lunpath).Return([]string{"iGroup1"}, nil)
	mockAPI.EXPECT().LunUnmap(ctx, igroups[0], lunpath).Return(nil)

	err := LunUnmapAllIgroups(ctx, mockAPI, lunpath)

	assert.NoError(t, err)

	// Test-2 : Testing Error flow: LunListIgroupsMapped returns error
	mockAPI = mockapi.NewMockOntapAPI(mockCtrl)
	lunpath = "fakelunPath"
	mockAPI.EXPECT().LunListIgroupsMapped(ctx, lunpath).Return([]string{"iGroup1"},
		errors.New("Error in LunListIgroupsMapped"))

	err = LunUnmapAllIgroups(ctx, mockAPI, lunpath)

	assert.Error(t, err)

	// Test-3: Testing error flow: LunUnmap returns error
	mockAPI = mockapi.NewMockOntapAPI(mockCtrl)
	lunpath = "fakelunPath"
	igroups = []string{"iGroup1", "iGroup2"}
	mockAPI.EXPECT().LunListIgroupsMapped(ctx, lunpath).Return([]string{"iGroup1"}, nil)
	mockAPI.EXPECT().LunUnmap(ctx, igroups[0], lunpath).Return(errors.New("Error in LunUnmap"))

	err = LunUnmapAllIgroups(ctx, mockAPI, lunpath)

	assert.Error(t, err)
}

func TestGetVolumeSnapshot(t *testing.T) {
	// Test-1: Positive flow
	ctx := context.Background()
	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)

	snapConfig := &storage.SnapshotConfig{
		VolumeInternalName: "fakeVolInternalName",
		InternalName:       "fakeInternalName",
	}

	expectedSnapConfig := &storage.SnapshotConfig{
		VolumeInternalName: "fakeVolInternalName",
		InternalName:       "fakeInternalName",
	}

	commonConfig := &drivers.CommonStorageDriverConfig{
		DebugTraceFlags: map[string]bool{"method": true},
	}

	config := &drivers.OntapStorageDriverConfig{
		CommonStorageDriverConfig: commonConfig,
	}

	dummySnapshot := api.Snapshot{
		Name:       "fakeInternalName",
		CreateTime: "dummyTime",
	}
	mockAPI.EXPECT().LunSize(ctx, "fakeVolInternalName").Return(100, nil)
	mockAPI.EXPECT().VolumeSnapshotInfo(ctx, snapConfig.InternalName,
		snapConfig.VolumeInternalName).Return(dummySnapshot, nil)
	expectedSnap := &storage.Snapshot{
		Config:    expectedSnapConfig,
		Created:   "dummyTime",
		SizeBytes: 100,
		State:     "online",
	}

	snap, err := getVolumeSnapshot(ctx, snapConfig, config, mockAPI, mockAPI.LunSize)

	assert.NoError(t, err, "Found error when expected none")
	assert.NotNil(t, snap, "Found no snap when expected one")
	assert.Equal(t, expectedSnap.Config.InternalName, snap.Config.InternalName, "Snaps do not match")

	// Test-2: Testing error flow: Snap not found
	mockAPI = mockapi.NewMockOntapAPI(mockCtrl)
	dummySnapshot = api.Snapshot{
		Name:       "wrongSnapshotName",
		CreateTime: "dummyTime",
	}
	mockAPI.EXPECT().LunSize(ctx, "fakeVolInternalName").Return(100, nil)
	mockAPI.EXPECT().VolumeSnapshotInfo(ctx, snapConfig.InternalName, snapConfig.VolumeInternalName).Return(
		dummySnapshot,
		errors.NotFoundError("snapshot %v not found for volume %v", snapConfig.InternalName,
			snapConfig.VolumeInternalName))

	snap, err = getVolumeSnapshot(ctx, snapConfig, config, mockAPI, mockAPI.LunSize)

	assert.Nil(t, snap, "Found snap when expected none")
	assert.NoError(t, err, "Found error when expected none")

	// Test-3: Testing Error flow: LunSize returned error
	mockAPI = mockapi.NewMockOntapAPI(mockCtrl)
	mockAPI.EXPECT().LunSize(ctx, "fakeVolInternalName").Return(100, errors.New("LunSize returned error"))

	_, err = getVolumeSnapshot(ctx, snapConfig, config, mockAPI, mockAPI.LunSize)

	assert.Error(t, err, "Found error when expected none")

	// Test-4: Testing Error flow: VolumeSnapshotList returned error
	mockAPI = mockapi.NewMockOntapAPI(mockCtrl)
	mockAPI.EXPECT().LunSize(ctx, "fakeVolInternalName").Return(100, nil)
	mockAPI.EXPECT().VolumeSnapshotInfo(ctx, snapConfig.InternalName,
		snapConfig.VolumeInternalName).Return(dummySnapshot,
		errors.New("Error returned"))

	_, err = getVolumeSnapshot(ctx, snapConfig, config, mockAPI, mockAPI.LunSize)

	assert.Error(t, err, "Found error when expected none")

	// Test-5: Testing Error flow: LunSize returned Not found error
	mockAPI = mockapi.NewMockOntapAPI(mockCtrl)
	mockAPI.EXPECT().LunSize(ctx, "fakeVolInternalName").Return(0,
		errors.NotFoundError("LunSize returned error"))

	_, err = getVolumeSnapshot(ctx, snapConfig, config, mockAPI, mockAPI.LunSize)

	assert.Error(t, err, "Expected LUN not found error, got none")
}

func TestGetVolumeSnapshotList(t *testing.T) {
	// Test-1: Positive flow
	ctx := context.Background()
	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)

	volConfig := &storage.VolumeConfig{
		Name:         "fakeVolName",
		InternalName: "fakeInternalName",
	}

	commonConfig := &drivers.CommonStorageDriverConfig{
		DebugTraceFlags: map[string]bool{"method": true},
	}

	config := &drivers.OntapStorageDriverConfig{
		CommonStorageDriverConfig: commonConfig,
	}

	dummySnapshot := api.Snapshot{
		Name:       "dummySnap",
		CreateTime: "dummyTime",
	}
	snapshotsList := []api.Snapshot{dummySnapshot}
	mockAPI.EXPECT().LunSize(ctx, "fakeInternalName").Return(100, nil)
	mockAPI.EXPECT().VolumeSnapshotList(ctx, volConfig.InternalName).Return(snapshotsList, nil)
	expected := 1
	snap, err := getVolumeSnapshotList(ctx, volConfig, config, mockAPI, mockAPI.LunSize)

	assert.NoError(t, err, "Found error when expected none")

	assert.Equal(t, expected, len(snap))

	// Test-2: Testing error flow : VolumeSnapshotList returned error
	mockAPI = mockapi.NewMockOntapAPI(mockCtrl)
	mockAPI.EXPECT().LunSize(ctx, "fakeInternalName").Return(100, nil)
	mockAPI.EXPECT().VolumeSnapshotList(ctx, volConfig.InternalName).Return(snapshotsList,
		errors.New("Error returned from VolumeSnapshotList"))

	_, err = getVolumeSnapshotList(ctx, volConfig, config, mockAPI, mockAPI.LunSize)

	assert.Error(t, err, "Found error when expected none")

	// Test-3: Testing Error flow: LunSize returned error
	mockAPI = mockapi.NewMockOntapAPI(mockCtrl)
	mockAPI.EXPECT().LunSize(ctx, "fakeInternalName").Return(100, errors.New("LunSize returned error"))

	_, err = getVolumeSnapshotList(ctx, volConfig, config, mockAPI, mockAPI.LunSize)

	assert.Error(t, err, "Found error when expected none")
}

func TestGetDesiredExportPolicyRules_AllNodesHaveMatchingIPs(t *testing.T) {
	ctx := context.TODO()
	nodes := []*tridentmodels.Node{
		{IPs: []string{"192.168.1.1", "192.168.1.2"}},
		{IPs: []string{"192.168.2.1"}},
	}
	config := &drivers.OntapStorageDriverConfig{
		AutoExportCIDRs: []string{"192.168.1.0/24", "192.168.2.0/24"},
	}

	rules, err := getDesiredExportPolicyRules(ctx, nodes, config)
	assert.NoError(t, err)
	assert.ElementsMatch(t, []string{"192.168.1.1", "192.168.1.2", "192.168.2.1"}, rules)
}

func TestGetDesiredExportPolicyRules_NodeWithNoIPs(t *testing.T) {
	ctx := context.TODO()
	nodes := []*tridentmodels.Node{
		{IPs: []string{}},
	}
	config := &drivers.OntapStorageDriverConfig{
		AutoExportCIDRs: []string{"192.168.1.0/24"},
	}

	rules, err := getDesiredExportPolicyRules(ctx, nodes, config)
	assert.NoError(t, err)
	assert.Empty(t, rules)
}

func TestGetDesiredExportPolicyRules_EmptyNodeList(t *testing.T) {
	ctx := context.TODO()
	nodes := []*tridentmodels.Node{}
	config := &drivers.OntapStorageDriverConfig{
		AutoExportCIDRs: []string{"192.168.1.0/24"},
	}

	rules, err := getDesiredExportPolicyRules(ctx, nodes, config)
	assert.NoError(t, err)
	assert.Empty(t, rules)
}

func TestGetDesiredExportPolicyRules_SomeNodesHaveNoMatchingIPs(t *testing.T) {
	ctx := context.TODO()
	nodes := []*tridentmodels.Node{
		{IPs: []string{"192.168.1.1", "10.0.0.1"}},
		{IPs: []string{"10.0.0.2"}},
	}
	config := &drivers.OntapStorageDriverConfig{
		AutoExportCIDRs: []string{"192.168.1.0/24"},
	}

	rules, err := getDesiredExportPolicyRules(ctx, nodes, config)
	assert.NoError(t, err)
	assert.ElementsMatch(t, []string{"192.168.1.1"}, rules)
}

func TestGetDesiredExportPolicyRules_NoNodesHaveMatchingIPs(t *testing.T) {
	ctx := context.TODO()
	nodes := []*tridentmodels.Node{
		{IPs: []string{"10.0.0.1"}},
		{IPs: []string{"10.0.0.2"}},
	}
	config := &drivers.OntapStorageDriverConfig{
		AutoExportCIDRs: []string{"192.168.1.0/24"},
	}

	rules, err := getDesiredExportPolicyRules(ctx, nodes, config)
	assert.NoError(t, err)
	assert.Empty(t, rules)
}

func TestGetDesiredExportPolicyRules_NodesWithDuplicateIPs(t *testing.T) {
	ctx := context.TODO()
	nodes := []*tridentmodels.Node{
		{IPs: []string{"192.168.1.1", "192.168.1.10"}},
		{IPs: []string{"192.168.1.1", "192.168.1.20"}},
	}
	config := &drivers.OntapStorageDriverConfig{
		AutoExportCIDRs: []string{"192.168.1.0/24"},
	}

	rules, err := getDesiredExportPolicyRules(ctx, nodes, config)
	assert.NoError(t, err)
	assert.ElementsMatch(t, []string{"192.168.1.1", "192.168.1.10", "192.168.1.20"}, rules)
}

func TestGetDesiredExportPolicyRules_NodeWithMixedValidAndInvalidIPs(t *testing.T) {
	ctx := context.TODO()
	nodes := []*tridentmodels.Node{
		{IPs: []string{"192.168.1.1", "invalidIP"}},
	}
	config := &drivers.OntapStorageDriverConfig{
		AutoExportCIDRs: []string{"192.168.1.0/24"},
	}

	rules, err := getDesiredExportPolicyRules(ctx, nodes, config)
	assert.NoError(t, err)
	assert.ElementsMatch(t, []string{"192.168.1.1"}, rules)
}

func TestGetDesiredExportPolicyRules_InvalidCIDRFormat(t *testing.T) {
	ctx := context.TODO()
	nodes := []*tridentmodels.Node{
		{IPs: []string{"192.168.1.1"}},
	}
	config := &drivers.OntapStorageDriverConfig{
		AutoExportCIDRs: []string{"192.168.1.0"},
	}

	rules, err := getDesiredExportPolicyRules(ctx, nodes, config)
	assert.Error(t, err)
	assert.Empty(t, rules)
}

func TestGetDesiredExportPolicyRules_IPsWithSpaces(t *testing.T) {
	ctx := context.TODO()
	nodes := []*tridentmodels.Node{
		{IPs: []string{" 192.168.1.1", "192.168.1.2 "}},
	}
	config := &drivers.OntapStorageDriverConfig{
		AutoExportCIDRs: []string{"192.168.1.0/24"},
	}

	rules, err := getDesiredExportPolicyRules(ctx, nodes, config)
	assert.NoError(t, err)
	assert.ElementsMatch(t, []string{"192.168.1.1", "192.168.1.2"}, rules)
}

func TestGetDesiredExportPolicyRules_AllMatchingIPv6Addresses(t *testing.T) {
	ctx := context.TODO()
	nodes := []*tridentmodels.Node{
		{IPs: []string{"2001:db8::1", "2001:db8::2"}},
		{IPs: []string{"2001:db8:1::1"}},
	}
	config := &drivers.OntapStorageDriverConfig{
		AutoExportCIDRs: []string{"2001:db8::/32"},
	}

	rules, err := getDesiredExportPolicyRules(ctx, nodes, config)
	assert.NoError(t, err)
	assert.ElementsMatch(t, []string{"2001:db8::1", "2001:db8::2", "2001:db8:1::1"}, rules)
}

func TestGetDesiredExportPolicyRules_SomeNonMatchingIPv6Addresses(t *testing.T) {
	ctx := context.TODO()
	nodes := []*tridentmodels.Node{
		{IPs: []string{"2001:db8::1", "2001:db8::2"}},
		{IPs: []string{"2001:db9:1::1"}},
	}
	config := &drivers.OntapStorageDriverConfig{
		AutoExportCIDRs: []string{"2001:db8::/32"},
	}

	rules, err := getDesiredExportPolicyRules(ctx, nodes, config)
	assert.NoError(t, err)
	assert.ElementsMatch(t, []string{"2001:db8::1", "2001:db8::2"}, rules)
}

func TestGetDesiredExportPolicyRules_AllNonMatchingIPv6Addresses(t *testing.T) {
	ctx := context.TODO()
	nodes := []*tridentmodels.Node{
		{IPs: []string{"2001:db9::1", "2001:db9::2"}},
		{IPs: []string{"2001:db9:1::1"}},
	}
	config := &drivers.OntapStorageDriverConfig{
		AutoExportCIDRs: []string{"2001:db8::/32"},
	}

	rules, err := getDesiredExportPolicyRules(ctx, nodes, config)
	assert.NoError(t, err)
	assert.ElementsMatch(t, []string{}, rules)
}

func TestGetDesiredExportPolicyRules_NodeWithMixedValidAndInvalidIPV6Addresses(t *testing.T) {
	ctx := context.TODO()
	nodes := []*tridentmodels.Node{
		{IPs: []string{"2001:db8::1", "invalidIP"}},
	}
	config := &drivers.OntapStorageDriverConfig{
		AutoExportCIDRs: []string{"2001:db8::/32"},
	}

	rules, err := getDesiredExportPolicyRules(ctx, nodes, config)
	assert.NoError(t, err)
	assert.ElementsMatch(t, []string{"2001:db8::1"}, rules)
}

func TestReconcileNASNodeAccess(t *testing.T) {
	ctx := context.Background()
	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)

	inputIPs := []string{
		"1.1.1.1",
	}

	commonConfig := &drivers.CommonStorageDriverConfig{
		DebugTraceFlags: map[string]bool{"method": true},
	}

	config := &drivers.OntapStorageDriverConfig{
		CommonStorageDriverConfig: commonConfig,
		AutoExportPolicy:          true,
	}

	node := tridentmodels.Node{
		IPs: inputIPs,
	}
	nodeList := []*tridentmodels.Node{&node}

	policyName := "fakePolicy"

	ruleMap := make(map[int]string)
	ruleMap[1] = "1.1.1.1"
	error := errors.New("Error returned")

	// Test1: Poitive flow
	mockAPI.EXPECT().ExportPolicyCreate(ctx, policyName).Return(nil)
	mockAPI.EXPECT().ExportRuleList(ctx, policyName).Return(ruleMap, nil)
	mockAPI.EXPECT().ExportRuleDestroy(ctx, policyName, 1).Return(nil)

	err := reconcileNASNodeAccess(ctx, nodeList, config, mockAPI, policyName)

	assert.NoError(t, err)

	// Test2: Error flow: Policy not found
	mockAPI = mockapi.NewMockOntapAPI(mockCtrl)
	mockAPI.EXPECT().ExportPolicyCreate(ctx, policyName).AnyTimes().Return(error)

	err = reconcileNASNodeAccess(ctx, nodeList, config, mockAPI, policyName)

	assert.Error(t, err)

	// Test3: Error flow: unable to determine desired export policy rules
	mockAPI = mockapi.NewMockOntapAPI(mockCtrl)
	config.AutoExportCIDRs = []string{"192.168.1.0/35"}
	mockAPI.EXPECT().ExportPolicyCreate(ctx, policyName).Return(nil)

	err = reconcileNASNodeAccess(ctx, nodeList, config, mockAPI, policyName)

	assert.Error(t, err)

	// Test4: Error flow: unable to reconcile export policy rules
	mockAPI = mockapi.NewMockOntapAPI(mockCtrl)
	config.AutoExportCIDRs = []string{}
	mockAPI.EXPECT().ExportPolicyCreate(ctx, policyName).Return(nil)
	mockAPI.EXPECT().ExportRuleList(ctx, policyName).Return(ruleMap, nil)
	mockAPI.EXPECT().ExportRuleDestroy(ctx, policyName, 1).AnyTimes().Return(error)

	err = reconcileNASNodeAccess(ctx, nodeList, config, mockAPI, policyName)

	assert.Error(t, err)
}

func TestReconcileNASNodeAccess_AutoExportPolicyDisabled(t *testing.T) {
	ctx := context.TODO()
	nodes := []*tridentmodels.Node{}
	config := &drivers.OntapStorageDriverConfig{
		AutoExportPolicy: false,
	}
	clientAPI := mockapi.NewMockOntapAPI(gomock.NewController(t))
	policyName := "testPolicy"
	clientAPI.EXPECT().ExportPolicyCreate(ctx, policyName).Times(0)
	clientAPI.EXPECT().ExportRuleList(ctx, policyName).Times(0)
	clientAPI.EXPECT().ExportRuleCreate(ctx, policyName, gomock.Any(), config.NASType).Times(0)
	clientAPI.EXPECT().ExportRuleDestroy(ctx, policyName, gomock.Any()).Times(0)

	err := reconcileNASNodeAccess(ctx, nodes, config, clientAPI, policyName)
	assert.NoError(t, err)
}

func TestReconcileNASNodeAccess_EnsureExportPolicyExistsError(t *testing.T) {
	ctx := context.TODO()
	nodes := []*tridentmodels.Node{}
	config := &drivers.OntapStorageDriverConfig{
		AutoExportPolicy: true,
	}
	clientAPI := mockapi.NewMockOntapAPI(gomock.NewController(t))
	policyName := "testPolicy"

	clientAPI.EXPECT().ExportPolicyCreate(ctx, policyName).Return(errors.New("ontap error")).Times(1)
	clientAPI.EXPECT().ExportRuleList(ctx, policyName).Times(0)
	clientAPI.EXPECT().ExportRuleCreate(ctx, policyName, gomock.Any(), config.NASType).Times(0)
	clientAPI.EXPECT().ExportRuleDestroy(ctx, policyName, gomock.Any()).Times(0)

	err := reconcileNASNodeAccess(ctx, nodes, config, clientAPI, policyName)
	assert.Error(t, err)
	assert.Equal(t, "ontap error", err.Error())
}

func TestReconcileNASNodeAccess_GetDesiredExportPolicyRulesError(t *testing.T) {
	ctx := context.TODO()
	config := &drivers.OntapStorageDriverConfig{
		AutoExportPolicy: true,
		AutoExportCIDRs:  []string{"0.0.0.0"},
	}
	clientAPI := mockapi.NewMockOntapAPI(gomock.NewController(t))
	policyName := "testPolicy"
	node := tridentmodels.Node{
		IPs: []string{"1.1.1.1"},
	}
	nodes := []*tridentmodels.Node{&node}

	clientAPI.EXPECT().ExportPolicyCreate(ctx, policyName).Return(nil).Times(1)
	clientAPI.EXPECT().ExportRuleList(ctx, policyName).Times(0)
	clientAPI.EXPECT().ExportRuleCreate(ctx, policyName, gomock.Any(), config.NASType).Times(0)
	clientAPI.EXPECT().ExportRuleDestroy(ctx, policyName, gomock.Any()).Times(0)

	err := reconcileNASNodeAccess(ctx, nodes, config, clientAPI, policyName)
	assert.Error(t, err)
	assert.ErrorContainsf(t, err, "error parsing CIDR;", "unable to determine desired export policy rules")
}

func TestReconcileNASNodeAccess_ReconcileExportPolicyRulesError(t *testing.T) {
	ctx := context.TODO()
	config := &drivers.OntapStorageDriverConfig{
		AutoExportPolicy: true,
		AutoExportCIDRs:  []string{"0.0.0.0/0"},
	}
	clientAPI := mockapi.NewMockOntapAPI(gomock.NewController(t))
	policyName := "testPolicy"
	node := tridentmodels.Node{
		IPs: []string{"1.1.1.1"},
	}
	nodes := []*tridentmodels.Node{&node}

	clientAPI.EXPECT().ExportPolicyCreate(ctx, policyName).Return(nil).Times(1)
	clientAPI.EXPECT().ExportRuleList(ctx, policyName).Return(nil, errors.New("ontap error")).Times(1)
	clientAPI.EXPECT().ExportRuleCreate(ctx, policyName, gomock.Any(), config.NASType).
		Return(errors.New("ontap error")).Times(1)
	clientAPI.EXPECT().ExportRuleDestroy(ctx, policyName, gomock.Any()).Times(0)

	err := reconcileNASNodeAccess(ctx, nodes, config, clientAPI, policyName)
	assert.Error(t, err)
	assert.ErrorContainsf(t, err, "ontap error", "unable to reconcile export policy rules;")
}

func TestReconcileNASNodeAccess_Success(t *testing.T) {
	ctx := context.TODO()
	config := &drivers.OntapStorageDriverConfig{
		AutoExportPolicy: true,
		AutoExportCIDRs:  []string{"0.0.0.0/0"},
	}
	clientAPI := mockapi.NewMockOntapAPI(gomock.NewController(t))
	policyName := "testPolicy"
	node := tridentmodels.Node{
		IPs: []string{"1.1.1.1"},
	}
	nodes := []*tridentmodels.Node{&node}

	clientAPI.EXPECT().ExportPolicyCreate(ctx, policyName).Return(nil).Times(1)
	clientAPI.EXPECT().ExportRuleList(ctx, policyName).Return(map[int]string{}, nil).Times(1)
	clientAPI.EXPECT().ExportRuleCreate(ctx, policyName, "1.1.1.1", config.NASType).
		Return(nil).Times(1)
	clientAPI.EXPECT().ExportRuleDestroy(ctx, policyName, gomock.Any()).Times(0)

	err := reconcileNASNodeAccess(ctx, nodes, config, clientAPI, policyName)
	assert.NoError(t, err)
}

func TestReconcileSANNodeAccess(t *testing.T) {
	ctx := context.Background()
	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)

	backendUUID := "1234"
	tridentUUID := "4321"

	// Test reconcile destroys unused igroups
	existingIgroups := []string{"netappdvp", "node1-" + tridentUUID, "node2-" + tridentUUID, "trident-" + backendUUID}
	nodesInUse := []string{"node2"}
	mockAPI.EXPECT().IgroupList(ctx).Return(existingIgroups, nil)
	mockAPI.EXPECT().IgroupListLUNsMapped(ctx, existingIgroups[1])
	mockAPI.EXPECT().IgroupDestroy(ctx, existingIgroups[1])
	mockAPI.EXPECT().IgroupListLUNsMapped(ctx, existingIgroups[3])
	mockAPI.EXPECT().IgroupDestroy(ctx, existingIgroups[3])

	err := reconcileSANNodeAccess(ctx, mockAPI, nodesInUse, backendUUID, tridentUUID)
	assert.NoError(t, err)
}

func TestFilterUnusedTridentIgroups(t *testing.T) {
	const backendUUID = "1234"
	const tridentUUID = "4321"

	tests := []struct {
		name     string
		igroups  []string
		nodes    []string
		expected []string
	}{
		{
			name:     "all nodes used with per-backend",
			igroups:  []string{"node1-" + tridentUUID, "node2-" + tridentUUID, "trident-" + backendUUID},
			nodes:    []string{"node1", "node2"},
			expected: []string{"trident-" + backendUUID},
		},
		{
			name:     "all nodes used without per-backend",
			igroups:  []string{"node1-" + tridentUUID, "node2-" + tridentUUID},
			nodes:    []string{"node1", "node2"},
			expected: []string{},
		},
		{
			name:     "no nodes used with per-backend",
			igroups:  []string{"node1-" + tridentUUID, "node2-" + tridentUUID, "trident-" + backendUUID},
			expected: []string{"node1-" + tridentUUID, "node2-" + tridentUUID, "trident-" + backendUUID},
		},
		{
			name:     "some nodes used with per-backend and non-Trident igroups",
			igroups:  []string{"netappdvp", "node1-" + tridentUUID, "node2-" + tridentUUID, "trident-" + backendUUID},
			nodes:    []string{"node2"},
			expected: []string{"node1-" + tridentUUID, "trident-" + backendUUID},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			actual := filterUnusedTridentIgroups(test.igroups, test.nodes, backendUUID, tridentUUID)
			assert.Equal(t, test.expected, actual)
		})
	}
}

func TestGetPoolsForCreate_ManagedPool(t *testing.T) {
	ctx := context.Background()

	volConfig := &storage.VolumeConfig{
		Name:         "fakeVolName",
		InternalName: "fakeInternalName",
	}
	backend := storage.NewTestStorageBackend()
	backend.SetName("dummybackend")
	backend.SetOnline(true)

	managedPool := getManagedPool(backend)

	pool1 := storage.NewStoragePool(nil, "dummyPool1")
	pool1.Attributes()[sa.BackendType] = sa.NewStringOffer("dummyBackend")
	pool1.Attributes()[sa.Snapshots] = sa.NewBoolOffer(true)
	pool1.Attributes()[sa.Clones] = sa.NewBoolOffer(true)
	pool1.Attributes()[sa.Encryption] = sa.NewBoolOffer(false)
	pool1.Attributes()[sa.Replication] = sa.NewBoolOffer(false)
	pool1.InternalAttributes()[Aggregates] = "dummyPool1,dummyPool2"
	pool1.SetBackend(backend)

	physicalPools := map[string]storage.Pool{"dummyPool1": pool1}
	virtualPools := map[string]storage.Pool{}
	volAttributes := map[string]sa.Request{}

	// Pass managedPool as the storagePool to trigger the managed pool early return
	pools, err := getPoolsForCreate(ctx, volConfig, managedPool, volAttributes, managedPool, physicalPools, virtualPools)

	assert.NoError(t, err)
	assert.Equal(t, 1, len(pools))
	assert.Equal(t, managedPool.Name(), pools[0].Name(), "Expected managed pool to be returned")
}

func TestGetPoolsForCreate_PhysicalPools(t *testing.T) {
	ctx := context.Background()

	volConfig := &storage.VolumeConfig{
		Name:         "fakeVolName",
		InternalName: "fakeInternalName",
	}
	backend := storage.NewTestStorageBackend()
	backend.SetName("dummybackend")
	backend.SetOnline(true)

	managedPool := getManagedPool(backend)

	pool1 := storage.NewStoragePool(nil, "dummyPool1")
	pool1.Attributes()[sa.BackendType] = sa.NewStringOffer("dummyBackend")
	pool1.Attributes()[sa.Snapshots] = sa.NewBoolOffer(true)
	pool1.Attributes()[sa.Clones] = sa.NewBoolOffer(true)
	pool1.Attributes()[sa.Encryption] = sa.NewBoolOffer(false)
	pool1.Attributes()[sa.Replication] = sa.NewBoolOffer(false)
	pool1.InternalAttributes()[Aggregates] = "dummyPool1,dummyPool2"
	pool1.SetBackend(backend)

	pool2 := storage.NewStoragePool(nil, "dummyPool2")
	pool2.Attributes()[sa.BackendType] = sa.NewStringOffer("dummyBackend")
	pool2.Attributes()[sa.Snapshots] = sa.NewBoolOffer(true)
	pool2.Attributes()[sa.Clones] = sa.NewBoolOffer(true)
	pool2.Attributes()[sa.Encryption] = sa.NewBoolOffer(false)
	pool2.Attributes()[sa.Replication] = sa.NewBoolOffer(false)
	pool2.InternalAttributes()[Aggregates] = "dummyPool1,dummyPool2"
	pool2.SetBackend(backend)

	physicalPools := map[string]storage.Pool{"dummyPool1": pool1, "dummyPool2": pool2}
	virtualPools := map[string]storage.Pool{}
	volAttributes := map[string]sa.Request{}

	// Pass a physical pool as the storagePool to trigger the physical pool early return
	pools, err := getPoolsForCreate(ctx, volConfig, pool1, volAttributes, managedPool, physicalPools, virtualPools)

	assert.NoError(t, err)
	assert.Equal(t, 1, len(pools))
	assert.Equal(t, "dummyPool1", pools[0].Name(), "Expected physical pool to be returned")
}

func TestFinishAggregateCreate_PhysicalPoolDoesNotMarkBackendIneligible(t *testing.T) {
	pool := storage.NewStoragePool(nil, "aggr1")
	physicalPools := map[string]storage.Pool{
		"aggr1": pool,
		"aggr2": storage.NewStoragePool(nil, "aggr2"),
	}
	createErr := errors.New("Maximum number of volumes reached on node")

	err := finishAggregateCreate(pool, physicalPools, "vol1", []error{createErr}, []string{"aggr1"})

	assert.Error(t, err)
	assert.False(t, drivers.IsBackendIneligibleError(err))
	var backendIneligible *drivers.BackendIneligibleError
	assert.False(t, errors.As(err, &backendIneligible))
	assert.ErrorContains(t, err, "backend cannot satisfy create request for volume vol1")
	assert.ErrorContains(t, err, "Maximum number of volumes reached on node")
}

func TestFinishAggregateCreate_VirtualPoolMarksBackendIneligible(t *testing.T) {
	virtualPool := storage.NewStoragePool(nil, "vpool")
	physicalPools := map[string]storage.Pool{
		"aggr1": storage.NewStoragePool(nil, "aggr1"),
		"aggr2": storage.NewStoragePool(nil, "aggr2"),
	}

	err := finishAggregateCreate(virtualPool, physicalPools, "vol1",
		[]error{errors.New("aggregate is out of space")}, []string{"aggr1", "aggr2"})

	assert.True(t, drivers.IsBackendIneligibleError(err))
	var backendIneligible *drivers.BackendIneligibleError
	assert.True(t, errors.As(err, &backendIneligible))
}

func TestGetPoolsForCreate_VirtualPools(t *testing.T) {
	ctx := context.Background()

	volConfig := &storage.VolumeConfig{
		Name:         "fakeVolName",
		InternalName: "fakeInternalName",
	}
	backend := storage.NewTestStorageBackend()
	backend.SetName("dummybackend")
	backend.SetOnline(true)

	managedPool := getManagedPool(backend)

	pool := storage.NewStoragePool(nil, "dummyPool")
	pool.Attributes()[sa.BackendType] = sa.NewStringOffer("dummyBackend")
	pool.Attributes()[sa.Snapshots] = sa.NewBoolOffer(true)
	pool.Attributes()[sa.Clones] = sa.NewBoolOffer(true)
	pool.Attributes()[sa.Encryption] = sa.NewBoolOffer(false)
	pool.Attributes()[sa.Replication] = sa.NewBoolOffer(false)
	pool.InternalAttributes()[Aggregates] = "dummyPool1"
	pool.SetBackend(backend)

	pool1 := storage.NewStoragePool(nil, "dummyPool1")
	pool1.Attributes()[sa.BackendType] = sa.NewStringOffer("dummyBackend")
	pool1.Attributes()[sa.Snapshots] = sa.NewBoolOffer(true)
	pool1.Attributes()[sa.Clones] = sa.NewBoolOffer(true)
	pool1.Attributes()[sa.Encryption] = sa.NewBoolOffer(false)
	pool1.Attributes()[sa.Replication] = sa.NewBoolOffer(false)
	pool1.InternalAttributes()[Aggregates] = "dummyPool1,dummyPool2"
	pool1.SetBackend(backend)

	pool2 := storage.NewStoragePool(nil, "dummyPool2")
	pool2.Attributes()[sa.BackendType] = sa.NewStringOffer("dummyBackend")
	pool2.Attributes()[sa.Snapshots] = sa.NewBoolOffer(true)
	pool2.Attributes()[sa.Clones] = sa.NewBoolOffer(true)
	pool2.Attributes()[sa.Encryption] = sa.NewBoolOffer(false)
	pool2.Attributes()[sa.Replication] = sa.NewBoolOffer(false)
	pool2.InternalAttributes()[Aggregates] = "dummyPool1,dummyPool2"
	pool2.SetBackend(backend)

	backend.ClearStoragePools()
	for name, pool := range map[string]storage.Pool{"pool": pool, "pool1": pool1, "pool2": pool2} {
		backend.StoragePools().Store(name, pool)
	}
	physicalPools := map[string]storage.Pool{"dummyPool1": pool1, "dummyPool2": pool2}
	virtualPools := map[string]storage.Pool{"dummyPool": pool}
	storagePool := pool
	volAttributes := map[string]sa.Request{}

	pools, err := getPoolsForCreate(ctx, volConfig, storagePool, volAttributes, managedPool, physicalPools, virtualPools)

	assert.NoError(t, err)
	assert.Equal(t, 1, len(pools))
	assert.Equal(t, "dummyPool1", pools[0].Name(), "Pool names do not match")
}

func TestGetPoolsForCreate_VirtualPoolMissing(t *testing.T) {
	ctx := context.Background()

	volConfig := &storage.VolumeConfig{
		Name:         "fakeVolName",
		InternalName: "fakeInternalName",
	}
	backend := storage.NewTestStorageBackend()
	backend.SetName("dummybackend")
	backend.SetOnline(true)

	managedPool := getManagedPool(backend)

	// Create a storage pool that is neither in physicalPools nor virtualPools
	unknownPool := storage.NewStoragePool(nil, "unknownPool")
	unknownPool.Attributes()[sa.BackendType] = sa.NewStringOffer("dummyBackend")
	unknownPool.Attributes()[sa.Snapshots] = sa.NewBoolOffer(true)
	unknownPool.Attributes()[sa.Clones] = sa.NewBoolOffer(true)
	unknownPool.Attributes()[sa.Encryption] = sa.NewBoolOffer(false)
	unknownPool.Attributes()[sa.Replication] = sa.NewBoolOffer(false)
	unknownPool.SetBackend(backend)

	physicalPools := map[string]storage.Pool{}
	virtualPools := map[string]storage.Pool{}
	volAttributes := map[string]sa.Request{}

	pools, err := getPoolsForCreate(ctx, volConfig, unknownPool, volAttributes, managedPool, physicalPools, virtualPools)

	assert.Error(t, err)
	assert.Nil(t, pools)
	assert.Contains(t, err.Error(), "could not find pool")
}

func TestGetPoolsForCreate_BalancedPlacement(t *testing.T) {
	ctx := context.Background()

	volConfig := &storage.VolumeConfig{
		Name:         "fakeVolName",
		InternalName: "fakeInternalName",
	}
	backend := storage.NewTestStorageBackend()
	backend.SetName("dummybackend")
	backend.SetOnline(true)

	managedPool := getManagedPool(backend)

	// Create a virtual pool with balanced placement enabled
	vpool := storage.NewStoragePool(nil, "dummyVPool")
	vpool.Attributes()[sa.BackendType] = sa.NewStringOffer("dummyBackend")
	vpool.Attributes()[sa.Snapshots] = sa.NewBoolOffer(true)
	vpool.Attributes()[sa.Clones] = sa.NewBoolOffer(true)
	vpool.Attributes()[sa.Encryption] = sa.NewBoolOffer(false)
	vpool.Attributes()[sa.Replication] = sa.NewBoolOffer(false)
	vpool.InternalAttributes()[Aggregates] = "dummyPool1"
	vpool.InternalAttributes()[BalancedPlacement] = "true"
	vpool.SetBackend(backend)

	pool1 := storage.NewStoragePool(nil, "dummyPool1")
	pool1.Attributes()[sa.BackendType] = sa.NewStringOffer("dummyBackend")
	pool1.Attributes()[sa.Snapshots] = sa.NewBoolOffer(true)
	pool1.Attributes()[sa.Clones] = sa.NewBoolOffer(true)
	pool1.Attributes()[sa.Encryption] = sa.NewBoolOffer(false)
	pool1.Attributes()[sa.Replication] = sa.NewBoolOffer(false)
	pool1.InternalAttributes()[Aggregates] = "dummyPool1"
	pool1.SetBackend(backend)

	physicalPools := map[string]storage.Pool{"dummyPool1": pool1}
	virtualPools := map[string]storage.Pool{"dummyVPool": vpool}
	volAttributes := map[string]sa.Request{}

	pools, err := getPoolsForCreate(ctx, volConfig, vpool, volAttributes, managedPool, physicalPools, virtualPools)

	assert.NoError(t, err)
	assert.Equal(t, 1, len(pools))
	assert.Equal(t, managedPool.Name(), pools[0].Name(), "Expected managed pool for balanced placement")
}

func TestGetPoolsForCreate_VirtualPools_NoPhysicalPools(t *testing.T) {
	ctx := context.Background()

	volConfig := &storage.VolumeConfig{
		Name:         "fakeVolName",
		InternalName: "fakeInternalName",
	}
	backend := storage.NewTestStorageBackend()
	backend.SetName("dummybackend")
	backend.SetOnline(true)

	managedPool := getManagedPool(backend)

	vpool := storage.NewStoragePool(nil, "dummyVPool")
	vpool.Attributes()[sa.BackendType] = sa.NewStringOffer("dummyBackend")
	vpool.Attributes()[sa.Snapshots] = sa.NewBoolOffer(true)
	vpool.Attributes()[sa.Clones] = sa.NewBoolOffer(true)
	vpool.Attributes()[sa.Encryption] = sa.NewBoolOffer(false)
	vpool.Attributes()[sa.Replication] = sa.NewBoolOffer(false)
	vpool.InternalAttributes()[Aggregates] = ""
	vpool.InternalAttributes()[BalancedPlacement] = "false"
	vpool.SetBackend(backend)

	physicalPools := map[string]storage.Pool{}
	virtualPools := map[string]storage.Pool{"dummyVPool": vpool}
	volAttributes := map[string]sa.Request{}

	pools, err := getPoolsForCreate(ctx, volConfig, vpool, volAttributes, managedPool, physicalPools, virtualPools)

	assert.NoError(t, err)
	assert.Equal(t, 1, len(pools))
	assert.Equal(t, managedPool.Name(), pools[0].Name(), "Expected managed pool when no physical pools exist")
}

func TestGetPoolsForCreate_NoMatchingPoolsByAttributes(t *testing.T) {
	ctx := context.Background()

	volConfig := &storage.VolumeConfig{
		Name:         "fakeVolName",
		InternalName: "fakeInternalName",
	}
	backend := storage.NewTestStorageBackend()
	backend.SetName("dummybackend")
	backend.SetOnline(true)

	managedPool := getManagedPool(backend)

	pool := storage.NewStoragePool(nil, "dummyPool")
	pool.Attributes()[sa.BackendType] = sa.NewStringOffer("dummyBackend")
	pool.Attributes()[sa.Snapshots] = sa.NewBoolOffer(true)
	pool.Attributes()[sa.Clones] = sa.NewBoolOffer(true)
	pool.Attributes()[sa.Encryption] = sa.NewBoolOffer(false)
	pool.Attributes()[sa.Replication] = sa.NewBoolOffer(false)
	pool.SetBackend(backend)

	pool1 := storage.NewStoragePool(nil, "dummyPool1")
	pool1.Attributes()[sa.BackendType] = sa.NewStringOffer("dummyBackend")
	pool1.Attributes()[sa.Snapshots] = sa.NewBoolOffer(true)
	pool1.Attributes()[sa.Clones] = sa.NewBoolOffer(true)
	pool1.Attributes()[sa.Encryption] = sa.NewBoolOffer(false)
	pool1.Attributes()[sa.Replication] = sa.NewBoolOffer(false)
	pool1.InternalAttributes()[Aggregates] = "dummyPool1,dummyPool2"
	pool1.SetBackend(backend)

	backend.ClearStoragePools()
	backend.StoragePools().Store("pool", pool)
	physicalPools := map[string]storage.Pool{"dummyPool1": pool1}
	virtualPools := map[string]storage.Pool{"dummyPool": pool}
	storagePool := pool

	req1 := sa.NewStringRequest("dummy")
	req2 := sa.NewStringRequest("fake")
	volAttributes := map[string]sa.Request{"req1": req1, "req2": req2}

	_, err := getPoolsForCreate(ctx, volConfig, storagePool, volAttributes, managedPool, physicalPools, virtualPools)

	assert.Error(t, err)
}

func TestGetPoolsForCreate_NoMatchingPoolsByAggregate(t *testing.T) {
	ctx := context.Background()

	volConfig := &storage.VolumeConfig{
		Name:         "fakeVolName",
		InternalName: "fakeInternalName",
	}
	backend := storage.NewTestStorageBackend()
	backend.SetName("dummybackend")
	backend.SetOnline(true)

	managedPool := getManagedPool(backend)

	pool := storage.NewStoragePool(nil, "dummyPool")
	pool.Attributes()[sa.BackendType] = sa.NewStringOffer("dummyBackend")
	pool.Attributes()[sa.Snapshots] = sa.NewBoolOffer(true)
	pool.Attributes()[sa.Clones] = sa.NewBoolOffer(true)
	pool.Attributes()[sa.Encryption] = sa.NewBoolOffer(false)
	pool.Attributes()[sa.Replication] = sa.NewBoolOffer(false)
	pool.InternalAttributes()[Aggregates] = "dummyPool3"
	pool.SetBackend(backend)

	pool1 := storage.NewStoragePool(nil, "dummyPool1")
	pool1.Attributes()[sa.BackendType] = sa.NewStringOffer("dummyBackend")
	pool1.Attributes()[sa.Snapshots] = sa.NewBoolOffer(true)
	pool1.Attributes()[sa.Clones] = sa.NewBoolOffer(true)
	pool1.Attributes()[sa.Encryption] = sa.NewBoolOffer(false)
	pool1.Attributes()[sa.Replication] = sa.NewBoolOffer(false)
	pool1.InternalAttributes()[Aggregates] = "dummyPool1,dummyPool2"
	pool1.SetBackend(backend)

	pool2 := storage.NewStoragePool(nil, "dummyPool2")
	pool2.Attributes()[sa.BackendType] = sa.NewStringOffer("dummyBackend")
	pool2.Attributes()[sa.Snapshots] = sa.NewBoolOffer(true)
	pool2.Attributes()[sa.Clones] = sa.NewBoolOffer(true)
	pool2.Attributes()[sa.Encryption] = sa.NewBoolOffer(false)
	pool2.Attributes()[sa.Replication] = sa.NewBoolOffer(false)
	pool2.InternalAttributes()[Aggregates] = "dummyPool1,dummyPool2"
	pool2.SetBackend(backend)

	backend.ClearStoragePools()
	for name, pool := range map[string]storage.Pool{"pool": pool, "pool1": pool1, "pool2": pool2} {
		backend.StoragePools().Store(name, pool)
	}
	physicalPools := map[string]storage.Pool{"dummyPool1": pool1, "dummyPool2": pool2}
	virtualPools := map[string]storage.Pool{"dummyPool": pool}
	storagePool := pool
	volAttributes := map[string]sa.Request{}

	pools, err := getPoolsForCreate(ctx, volConfig, storagePool, volAttributes, managedPool, physicalPools, virtualPools)

	assert.Error(t, err)
	assert.Nil(t, pools)
}

func TestGetVolumeOptsCommon_Thin(t *testing.T) {
	ctx := context.Background()
	volConfig := &storage.VolumeConfig{
		Name:              "fakeVolName",
		InternalName:      "fakeInternalName",
		SnapshotPolicy:    "fakeSnapPoliy",
		SnapshotReserve:   "fakeSnapReserve",
		UnixPermissions:   "fakePermissions",
		SnapshotDir:       "fakeSnapDir",
		ExportPolicy:      "fakeExportPolicy",
		SpaceReserve:      "fakeSpaceReserve",
		SecurityStyle:     "fakeSecurityStyle",
		SplitOnClone:      "fakeSplitOnClone",
		FileSystem:        "fakeFilesystem",
		Encryption:        "fakeEncryption",
		QosPolicy:         "fakeQoSPolicy",
		AdaptiveQosPolicy: "fakeAdaptiveQosPolicy",
	}

	// Provisioning type "thin"
	requests := map[string]sa.Request{
		sa.IOPS:             sa.NewIntRequest(40),
		sa.Snapshots:        sa.NewBoolRequest(true),
		sa.ProvisioningType: sa.NewStringRequest("thin"),
		sa.Encryption:       sa.NewBoolRequest(true),
	}

	opts := getVolumeOptsCommon(ctx, volConfig, requests)

	assert.NotEqual(t, 0, len(opts), "No Volume Options returned")
}

func TestGetVolumeOptsCommon_Thick(t *testing.T) {
	ctx := context.Background()
	volConfig := &storage.VolumeConfig{
		Name:              "fakeVolName",
		InternalName:      "fakeInternalName",
		SnapshotPolicy:    "fakeSnapPoliy",
		SnapshotReserve:   "fakeSnapReserve",
		UnixPermissions:   "fakePermissions",
		SnapshotDir:       "fakeSnapDir",
		ExportPolicy:      "fakeExportPolicy",
		SpaceReserve:      "fakeSpaceReserve",
		SecurityStyle:     "fakeSecurityStyle",
		SplitOnClone:      "fakeSplitOnClone",
		FileSystem:        "fakeFilesystem",
		Encryption:        "fakeEncryption",
		QosPolicy:         "fakeQoSPolicy",
		AdaptiveQosPolicy: "fakeAdaptiveQosPolicy",
	}

	// Provisioning type "thick"
	requests := map[string]sa.Request{
		sa.IOPS:             sa.NewIntRequest(40),
		sa.Snapshots:        sa.NewBoolRequest(true),
		sa.ProvisioningType: sa.NewStringRequest("thick"),
		sa.Encryption:       sa.NewBoolRequest(true),
	}

	opts := getVolumeOptsCommon(ctx, volConfig, requests)

	assert.NotEqual(t, 0, len(opts), "No Volume Options returned")
}

func TestGetVolumeOptsCommon_InvalidProvisioning(t *testing.T) {
	ctx := context.Background()
	volConfig := &storage.VolumeConfig{
		Name:              "fakeVolName",
		InternalName:      "fakeInternalName",
		SnapshotPolicy:    "fakeSnapPoliy",
		SnapshotReserve:   "fakeSnapReserve",
		UnixPermissions:   "fakePermissions",
		SnapshotDir:       "fakeSnapDir",
		ExportPolicy:      "fakeExportPolicy",
		SpaceReserve:      "fakeSpaceReserve",
		SecurityStyle:     "fakeSecurityStyle",
		SplitOnClone:      "fakeSplitOnClone",
		FileSystem:        "fakeFilesystem",
		Encryption:        "fakeEncryption",
		QosPolicy:         "fakeQoSPolicy",
		AdaptiveQosPolicy: "fakeAdaptiveQosPolicy",
	}

	// Provisioning type "InvalidProvisioningString"
	requests := map[string]sa.Request{
		sa.IOPS:             sa.NewIntRequest(40),
		sa.Snapshots:        sa.NewBoolRequest(true),
		sa.ProvisioningType: sa.NewStringRequest("InvalidProvisioning"),
		sa.Encryption:       sa.NewBoolRequest(true),
	}

	opts := getVolumeOptsCommon(ctx, volConfig, requests)

	assert.NotEqual(t, 0, len(opts), "No Volume Options returned")
}

func TestGetVolumeOptsCommon_InvalidProvisioningType(t *testing.T) {
	ctx := context.Background()
	volConfig := &storage.VolumeConfig{
		Name:              "fakeVolName",
		InternalName:      "fakeInternalName",
		SnapshotPolicy:    "fakeSnapPoliy",
		SnapshotReserve:   "fakeSnapReserve",
		UnixPermissions:   "fakePermissions",
		SnapshotDir:       "fakeSnapDir",
		ExportPolicy:      "fakeExportPolicy",
		SpaceReserve:      "fakeSpaceReserve",
		SecurityStyle:     "fakeSecurityStyle",
		SplitOnClone:      "fakeSplitOnClone",
		FileSystem:        "fakeFilesystem",
		Encryption:        "fakeEncryption",
		QosPolicy:         "fakeQoSPolicy",
		AdaptiveQosPolicy: "fakeAdaptiveQosPolicy",
	}

	// Provisioning type "InvalidProvisioningType"
	requests := map[string]sa.Request{
		sa.IOPS:             sa.NewIntRequest(40),
		sa.Snapshots:        sa.NewBoolRequest(true),
		sa.Encryption:       sa.NewBoolRequest(true),
		sa.ProvisioningType: sa.NewIntRequest(5555),
	}

	opts := getVolumeOptsCommon(ctx, volConfig, requests)

	assert.NotEqual(t, 0, len(opts), "No Volume Options returned")
}

func TestGetVolumeOptsCommon_Encryption_False(t *testing.T) {
	ctx := context.Background()
	volConfig := &storage.VolumeConfig{
		Name:              "fakeVolName",
		InternalName:      "fakeInternalName",
		SnapshotPolicy:    "fakeSnapPoliy",
		SnapshotReserve:   "fakeSnapReserve",
		UnixPermissions:   "fakePermissions",
		SnapshotDir:       "fakeSnapDir",
		ExportPolicy:      "fakeExportPolicy",
		SpaceReserve:      "fakeSpaceReserve",
		SecurityStyle:     "fakeSecurityStyle",
		SplitOnClone:      "fakeSplitOnClone",
		FileSystem:        "fakeFilesystem",
		Encryption:        "fakeEncryption",
		QosPolicy:         "fakeQoSPolicy",
		AdaptiveQosPolicy: "fakeAdaptiveQosPolicy",
	}

	// "Encryption: "false"
	requests := map[string]sa.Request{
		sa.IOPS:             sa.NewIntRequest(40),
		sa.Snapshots:        sa.NewBoolRequest(true),
		sa.Encryption:       sa.NewBoolRequest(false),
		sa.ProvisioningType: sa.NewStringRequest("thin"),
	}

	opts := getVolumeOptsCommon(ctx, volConfig, requests)

	assert.NotEqual(t, 0, len(opts), "No Volume Options returned")
}

func TestGetVolumeOptsCommon_InvalidEncryptionType(t *testing.T) {
	ctx := context.Background()
	volConfig := &storage.VolumeConfig{
		Name:              "fakeVolName",
		InternalName:      "fakeInternalName",
		SnapshotPolicy:    "fakeSnapPoliy",
		SnapshotReserve:   "fakeSnapReserve",
		UnixPermissions:   "fakePermissions",
		SnapshotDir:       "fakeSnapDir",
		ExportPolicy:      "fakeExportPolicy",
		SpaceReserve:      "fakeSpaceReserve",
		SecurityStyle:     "fakeSecurityStyle",
		SplitOnClone:      "fakeSplitOnClone",
		FileSystem:        "fakeFilesystem",
		Encryption:        "fakeEncryption",
		QosPolicy:         "fakeQoSPolicy",
		AdaptiveQosPolicy: "fakeAdaptiveQosPolicy",
	}

	// Encryption: "InvalidEncryptionType"
	requests := map[string]sa.Request{
		sa.IOPS:             sa.NewIntRequest(40),
		sa.Snapshots:        sa.NewBoolRequest(true),
		sa.Encryption:       sa.NewIntRequest(5555),
		sa.ProvisioningType: sa.NewStringRequest("thin"),
	}

	opts := getVolumeOptsCommon(ctx, volConfig, requests)

	assert.NotEqual(t, 0, len(opts))
}

func TestGetVolumeOptsCommon_InvalidSkipRecoveryQueue(t *testing.T) {
	ctx := context.Background()
	volConfig := &storage.VolumeConfig{
		Name:              "fakeVolName",
		InternalName:      "fakeInternalName",
		SnapshotPolicy:    "fakeSnapPoliy",
		SnapshotReserve:   "fakeSnapReserve",
		UnixPermissions:   "fakePermissions",
		SnapshotDir:       "fakeSnapDir",
		ExportPolicy:      "fakeExportPolicy",
		SpaceReserve:      "fakeSpaceReserve",
		SecurityStyle:     "fakeSecurityStyle",
		SplitOnClone:      "fakeSplitOnClone",
		FileSystem:        "fakeFilesystem",
		Encryption:        "fakeEncryption",
		SkipRecoveryQueue: "fakeSkipRecoveryQueue",
		QosPolicy:         "fakeQoSPolicy",
		AdaptiveQosPolicy: "fakeAdaptiveQosPolicy",
	}

	requests := map[string]sa.Request{}

	opts := getVolumeOptsCommon(ctx, volConfig, requests)

	assert.Equal(t, "fakeSkipRecoveryQueue", opts["skipRecoveryQueue"])
}

func TestGetVolumeOptsCommon_SkipRecoveryQueue(t *testing.T) {
	ctx := context.Background()
	volConfig := &storage.VolumeConfig{
		Name:              "fakeVolName",
		InternalName:      "fakeInternalName",
		SnapshotPolicy:    "fakeSnapPoliy",
		SnapshotReserve:   "fakeSnapReserve",
		UnixPermissions:   "fakePermissions",
		SnapshotDir:       "fakeSnapDir",
		ExportPolicy:      "fakeExportPolicy",
		SpaceReserve:      "fakeSpaceReserve",
		SecurityStyle:     "fakeSecurityStyle",
		SplitOnClone:      "fakeSplitOnClone",
		FileSystem:        "fakeFilesystem",
		Encryption:        "fakeEncryption",
		SkipRecoveryQueue: "true",
		QosPolicy:         "fakeQoSPolicy",
		AdaptiveQosPolicy: "fakeAdaptiveQosPolicy",
	}

	requests := map[string]sa.Request{}

	opts := getVolumeOptsCommon(ctx, volConfig, requests)

	assert.Equal(t, "true", opts["skipRecoveryQueue"])
}

func TestGetVolumeOptsCommon_DifferentSnapshotDir(t *testing.T) {
	ctx := context.Background()

	tests := []struct {
		name                string
		inputSnapshotDir    string
		expectedSnapshotDir string
	}{
		{"Default snapshotDir", "", ""},
		{"Valid uppercase snapshotDir", "TRUE", "true"},
		{"Valid lowercase snapshotDir", "false", "false"},
		{"Invalid snapshotDir", "fakeSnapDir", "fakeSnapDir"},
	}

	volConfig := &storage.VolumeConfig{
		Name:              "fakeVolName",
		InternalName:      "fakeInternalName",
		SnapshotPolicy:    "fakeSnapPoliy",
		SnapshotReserve:   "fakeSnapReserve",
		UnixPermissions:   "fakePermissions",
		ExportPolicy:      "fakeExportPolicy",
		SpaceReserve:      "fakeSpaceReserve",
		SecurityStyle:     "fakeSecurityStyle",
		SplitOnClone:      "fakeSplitOnClone",
		FileSystem:        "fakeFilesystem",
		Encryption:        "fakeEncryption",
		QosPolicy:         "fakeQoSPolicy",
		AdaptiveQosPolicy: "fakeAdaptiveQosPolicy",
	}

	// "Encryption: "false"
	requests := map[string]sa.Request{
		sa.IOPS:             sa.NewIntRequest(40),
		sa.Snapshots:        sa.NewBoolRequest(true),
		sa.Encryption:       sa.NewBoolRequest(false),
		sa.ProvisioningType: sa.NewStringRequest("thin"),
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			volConfig.SnapshotDir = test.inputSnapshotDir
			opts := getVolumeOptsCommon(ctx, volConfig, requests)
			assert.NotEqual(t, 0, len(opts))
			assert.Equal(t, test.expectedSnapshotDir, opts["snapshotDir"])
		})
	}
}

func TestGetVolumeOptsCommon_NoVolumeOptsReturned(t *testing.T) {
	ctx := context.Background()
	volConfig := &storage.VolumeConfig{
		Name:         "fakeVolName",
		InternalName: "fakeInternalName",
	}

	// Invalid value of Encryption and ProvisioningType
	requests := map[string]sa.Request{
		sa.IOPS:             sa.NewIntRequest(40),
		sa.Snapshots:        sa.NewBoolRequest(true),
		sa.Encryption:       sa.NewIntRequest(5555),
		sa.ProvisioningType: sa.NewStringRequest("invalid"),
	}

	opts := getVolumeOptsCommon(ctx, volConfig, requests)

	assert.Equal(t, 0, len(opts))
}

func TestTelemetryString(t *testing.T) {
	mockAPI, driver := newMockOntapNASDriverWithSVM(t, "SVM1")
	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)
	driver.telemetry = &Telemetry{
		Plugin: driver.Name(),
		SVM:    "SVM1",
		Driver: driver,
		done:   make(chan struct{}),
	}
	// Check the output
	expected := fmt.Sprintf("%s", driver.telemetry)

	// Call the String() method
	result := driver.telemetry.String()

	assert.Equal(t, expected, result)
}

func TestGoString(t *testing.T) {
	mockAPI, driver := newMockOntapNASDriverWithSVM(t, "SVM1")
	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)
	driver.telemetry = &Telemetry{
		Plugin: driver.Name(),
		SVM:    "SVM1",
		Driver: driver,
		done:   make(chan struct{}),
	}
	// Check the output
	expected := fmt.Sprintf("%s", driver.telemetry)

	// Call the String() method
	result := driver.telemetry.GoString()

	assert.Equal(t, expected, result)
}

func mockVolumeExists(_ context.Context, _ string) (bool, error) {
	return true, nil
}

func mockVolumeSize(_ context.Context, _ string) (uint64, error) {
	return 1024, nil
}

func mockVolumeExistsError(_ context.Context, _ string) (bool, error) {
	return true, errors.New("VolumeExistsError")
}

func mockVolumeSizeError(_ context.Context, _ string) (uint64, error) {
	return 1024, errors.New("VolumeSizeError")
}

func mockVolumeSizeLarger(_ context.Context, _ string) (uint64, error) {
	return 10000, nil
}

func mockVolumeInfo(_ context.Context, name string) (*api.Volume, error) {
	return &api.Volume{
		Name:            name,
		SnapshotPolicy:  "fakePolicy",
		SnapshotReserve: 0,
	}, nil
}

func mockVolumeInfoWithSnapshotReserve(ctx context.Context, name string) (*api.Volume, error) {
	return &api.Volume{
		Name:            name,
		SnapshotPolicy:  "fakePolicy",
		SnapshotReserve: 90,
	}, nil
}

func TestResizeValidation(t *testing.T) {
	// Test1: Positive flow
	ctx := context.Background()
	name := "test"
	sizeBytes := 1024

	volConfig := &storage.VolumeConfig{
		Name:         name,
		InternalName: name + "internal",
		Size:         "1024",
	}

	// Test1: No change, volume size and new size are the same value
	val, err := resizeValidation(ctx, volConfig, uint64(sizeBytes), mockVolumeExists, mockVolumeSize, mockVolumeInfo)
	assert.NoError(t, err)
	assert.Equal(t, uint64(0), val)

	// Test2: Error flow: volume does not exist
	_, err = resizeValidation(ctx, volConfig, uint64(sizeBytes), mockVolumeExistsError, mockVolumeSize, mockVolumeInfo)
	assert.Error(t, err)

	// Test3: Error flow: Volume size error
	_, err = resizeValidation(ctx, volConfig, uint64(sizeBytes), mockVolumeExists, mockVolumeSizeError, mockVolumeInfo)
	assert.Error(t, err)

	// Test4: Error flow: Requested Volume size is less than the previous size
	_, err = resizeValidation(ctx, volConfig, uint64(sizeBytes-100), mockVolumeExists, mockVolumeSizeLarger,
		mockVolumeInfo)
	assert.Error(t, err)
	ok, _ := errors.HasUnsupportedCapacityRangeError(err)
	assert.Equal(t, true, ok)

	// Test5: Positive flow: Volume should resize
	newSize, err := resizeValidation(ctx, volConfig, uint64(sizeBytes*10), mockVolumeExists, mockVolumeSizeLarger,
		mockVolumeInfoWithSnapshotReserve)
	assert.NoError(t, err)
	assert.Equal(t, uint64(sizeBytes*100), newSize)
}

func TestResizeValidation_FlexvolAlreadyLargeEnough(t *testing.T) {
	ctx := context.Background()

	// The existing FlexVol is 4x the stored size (75% snapshot reserve) rounded up to 4 KiB,
	// so a 1-byte expand still fits without growing it.
	const (
		storedSize   = "45449389376"
		requested    = uint64(45449389377)
		existingSize = uint64(181797560320)
	)
	volumeInfo := func(_ context.Context, name string) (*api.Volume, error) {
		return &api.Volume{
			Name:            name,
			SnapshotPolicy:  "default",
			SnapshotReserve: 75,
		}, nil
	}
	flexvolSize := func(_ context.Context, _ string) (uint64, error) {
		return existingSize, nil
	}

	volConfig := &storage.VolumeConfig{
		Name:         "test",
		InternalName: "testinternal",
		Size:         storedSize,
	}

	newSize, err := resizeValidation(ctx, volConfig, requested, mockVolumeExists, flexvolSize, volumeInfo)
	assert.NoError(t, err)
	assert.Equal(t, uint64(0), newSize)
	assert.Equal(t, strconv.FormatUint(requested, 10), volConfig.Size)
}

func TestResizeValidation_FlexvolAlreadyLargeEnoughWithoutSnapshotReserve(t *testing.T) {
	ctx := context.Background()

	// No snapshot reserve, so the required size equals the request (2048), and the FlexVol (10000)
	// was already grown past it on ONTAP.
	volConfig := &storage.VolumeConfig{
		Name:         "test",
		InternalName: "testinternal",
		Size:         "1024",
	}

	newSize, err := resizeValidation(ctx, volConfig, 2048, mockVolumeExists, mockVolumeSizeLarger, mockVolumeInfo)
	assert.NoError(t, err)
	assert.Equal(t, uint64(0), newSize)
	assert.Equal(t, "2048", volConfig.Size)
}

func TestResizeValidation_PVCSmallerThanFlexvolStillGrowsWhenReserveRequiresIt(t *testing.T) {
	ctx := context.Background()

	// Requested PVC is below the current FlexVol, but snapshot reserve makes the required
	// FlexVol larger. That is a real expand and must not be treated as a no-op.
	volumeInfo := func(_ context.Context, name string) (*api.Volume, error) {
		return &api.Volume{
			Name:            name,
			SnapshotPolicy:  "default",
			SnapshotReserve: 50,
		}, nil
	}
	flexvolSize := func(_ context.Context, _ string) (uint64, error) {
		return 10000, nil
	}
	volConfig := &storage.VolumeConfig{
		Name:         "test",
		InternalName: "testinternal",
		Size:         "1024",
	}

	newSize, err := resizeValidation(ctx, volConfig, 8000, mockVolumeExists, flexvolSize, volumeInfo)
	assert.NoError(t, err)
	assert.Equal(t, uint64(16000), newSize)
	assert.Equal(t, "1024", volConfig.Size)
}

func TestResizeValidation_FailsWhenSnapshotReserveUnknown(t *testing.T) {
	ctx := context.Background()

	// With the reserve unknown, 8000 appears to fit in the 10000 volume, but a 50% reserve would need
	// 16000. The resize must fail so it is retried, not recorded as done.
	volumeInfoError := func(_ context.Context, _ string) (*api.Volume, error) {
		return nil, errors.New("VolumeInfoError")
	}
	flexvolSize := func(_ context.Context, _ string) (uint64, error) {
		return 10000, nil
	}
	volConfig := &storage.VolumeConfig{
		Name:         "test",
		InternalName: "testinternal",
		Size:         "1024",
	}

	newSize, err := resizeValidation(ctx, volConfig, 8000, mockVolumeExists, flexvolSize, volumeInfoError)
	assert.ErrorContains(t, err, "snapshot reserve")
	ok, _ := errors.HasUnsupportedCapacityRangeError(err)
	assert.False(t, ok)
	assert.Equal(t, uint64(0), newSize)
	assert.Equal(t, "1024", volConfig.Size)
}

func TestGetISCSITargetInfo(t *testing.T) {
	// Test1: Positive flow
	ctx := context.Background()
	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)

	commonConfig := &drivers.CommonStorageDriverConfig{
		DebugTraceFlags: map[string]bool{"method": true},
	}

	config := &drivers.OntapStorageDriverConfig{
		CommonStorageDriverConfig: commonConfig,
		SVM:                       "testSVM",
	}

	mockAPI.EXPECT().IscsiNodeGetNameRequest(ctx).Return("TestiSCSINodeName", nil)
	mockAPI.EXPECT().IscsiInterfaceGet(ctx, config.SVM).Return([]string{"TestiSCSIInterface1"}, nil)

	nodeName, _, err := GetISCSITargetInfo(ctx, mockAPI, config)

	assert.Equal(t, "TestiSCSINodeName", nodeName)
	assert.NoError(t, err)

	// Test2: Error flow : could not get SVM iSCSI node name
	mockAPI = mockapi.NewMockOntapAPI(mockCtrl)
	mockAPI.EXPECT().IscsiNodeGetNameRequest(ctx).Return("TestiSCSINodeName",
		errors.New("IscsiNodeGetNameRequest returned error"))

	_, _, err = GetISCSITargetInfo(ctx, mockAPI, config)

	assert.Error(t, err)

	// Test3: Error flow : could not get SVM iSCSI interface
	mockAPI = mockapi.NewMockOntapAPI(mockCtrl)
	mockAPI.EXPECT().IscsiNodeGetNameRequest(ctx).Return("TestiSCSINodeName", nil)
	mockAPI.EXPECT().IscsiInterfaceGet(ctx, config.SVM).Return([]string{"TestiSCSIInterface1"},
		errors.New("IscsiNodeGetNameRequest returned error"))

	_, _, err = GetISCSITargetInfo(ctx, mockAPI, config)

	assert.Error(t, err)

	// Test4: Error flow : Nil interface
	mockAPI.EXPECT().IscsiNodeGetNameRequest(ctx).Return("TestiSCSINodeName", nil)
	mockAPI.EXPECT().IscsiInterfaceGet(ctx, config.SVM).Return(nil, nil)

	_, _, err = GetISCSITargetInfo(ctx, mockAPI, config)

	assert.Error(t, err)
}

func TestValidateBidirectionalChapCredentials(t *testing.T) {
	defaultAuth := api.IscsiInitiatorAuth{
		SVMName:          "testSVM",
		AuthType:         "none",
		ChapOutboundUser: "",
		ChapUser:         "",
	}

	commonConfig := &drivers.CommonStorageDriverConfig{
		DebugTraceFlags: map[string]bool{"method": true},
	}

	config := &drivers.OntapStorageDriverConfig{
		CommonStorageDriverConfig: commonConfig,
		SVM:                       "testSVM",
		ChapInitiatorSecret:       "fakeChapInitiatorSecret",
		ChapUsername:              "fakeChapUsername",
		ChapTargetUsername:        "fakeChapTargetUsername",
		ChapTargetInitiatorSecret: "fakeChapTargetInitiatorSecret",
	}

	credentials, err := ValidateBidirectionalChapCredentials(defaultAuth, config)

	assert.Equal(t, config.ChapInitiatorSecret, credentials.ChapInitiatorSecret)
	assert.Equal(t, config.ChapUsername, credentials.ChapUsername)
	assert.Equal(t, config.ChapTargetUsername, credentials.ChapTargetUsername)
	assert.Equal(t, config.ChapTargetInitiatorSecret, credentials.ChapTargetInitiatorSecret)
	assert.NoError(t, err)
}

func TestValidateBidirectionalChapCredentials_MissingValues(t *testing.T) {
	defaultAuth := api.IscsiInitiatorAuth{
		SVMName:          "testSVM",
		AuthType:         "none",
		ChapOutboundUser: "",
		ChapUser:         "",
	}

	commonConfig := &drivers.CommonStorageDriverConfig{
		DebugTraceFlags: map[string]bool{"method": true},
	}

	config := &drivers.OntapStorageDriverConfig{
		CommonStorageDriverConfig: commonConfig,
		SVM:                       "testSVM",
		ChapInitiatorSecret:       "",
		ChapUsername:              "",
		ChapTargetUsername:        "",
		ChapTargetInitiatorSecret: "",
	}

	_, err := ValidateBidirectionalChapCredentials(defaultAuth, config)

	assert.Error(t, err)
}

func TestValidateBidirectionalChapCredentials_AuthCHAP(t *testing.T) {
	defaultAuth := api.IscsiInitiatorAuth{
		SVMName:          "testSVM",
		AuthType:         "CHAP",
		ChapOutboundUser: "",
		ChapUser:         "",
	}

	commonConfig := &drivers.CommonStorageDriverConfig{
		DebugTraceFlags: map[string]bool{"method": true},
	}

	config := &drivers.OntapStorageDriverConfig{
		CommonStorageDriverConfig: commonConfig,
		SVM:                       "testSVM",
		ChapInitiatorSecret:       "fakeChapInitiatorSecret",
		ChapUsername:              "fakeChapUsername",
		ChapTargetUsername:        "fakeChapTargetUsername",
		ChapTargetInitiatorSecret: "fakeChapTargetInitiatorSecret",
	}

	_, err := ValidateBidirectionalChapCredentials(defaultAuth, config)

	assert.Error(t, err)
}

func TestValidateBidirectionalChapCredentials_AuthDeny(t *testing.T) {
	defaultAuth := api.IscsiInitiatorAuth{
		SVMName:          "testSVM",
		AuthType:         "deny",
		ChapOutboundUser: "",
		ChapUser:         "",
	}

	commonConfig := &drivers.CommonStorageDriverConfig{
		DebugTraceFlags: map[string]bool{"method": true},
	}

	config := &drivers.OntapStorageDriverConfig{
		CommonStorageDriverConfig: commonConfig,
		SVM:                       "testSVM",
		ChapInitiatorSecret:       "fakeChapInitiatorSecret",
		ChapUsername:              "fakeChapUsername",
		ChapTargetUsername:        "fakeChapTargetUsername",
		ChapTargetInitiatorSecret: "fakeChapTargetInitiatorSecret",
	}

	_, err := ValidateBidirectionalChapCredentials(defaultAuth, config)

	assert.Error(t, err)
}

func TestValidateBidirectionalChapCredentials_Error(t *testing.T) {
	defaultAuth := api.IscsiInitiatorAuth{
		SVMName:          "testSVM",
		AuthType:         "fake",
		ChapOutboundUser: "",
		ChapUser:         "",
	}

	commonConfig := &drivers.CommonStorageDriverConfig{
		DebugTraceFlags: map[string]bool{"method": true},
	}

	config := &drivers.OntapStorageDriverConfig{
		CommonStorageDriverConfig: commonConfig,
		SVM:                       "testSVM",
		ChapInitiatorSecret:       "fakeChapInitiatorSecret",
		ChapUsername:              "fakeChapUsername",
		ChapTargetUsername:        "fakeChapTargetUsername",
		ChapTargetInitiatorSecret: "fakeChapTargetInitiatorSecret",
	}

	_, err := ValidateBidirectionalChapCredentials(defaultAuth, config)

	assert.Error(t, err)
}

func TestValidateBidirectionalChapCredentials_DifferntCHAPUsers(t *testing.T) {
	defaultAuth := api.IscsiInitiatorAuth{
		SVMName:          "testSVM",
		AuthType:         "CHAP",
		ChapOutboundUser: "fakeOutbound",
		ChapUser:         "fake",
	}

	commonConfig := &drivers.CommonStorageDriverConfig{
		DebugTraceFlags: map[string]bool{"method": true},
	}

	config := &drivers.OntapStorageDriverConfig{
		CommonStorageDriverConfig: commonConfig,
		SVM:                       "testSVM",
		ChapInitiatorSecret:       "fakeChapInitiatorSecret",
		ChapUsername:              "fakeChapUsername",
		ChapTargetUsername:        "fakeChapTargetUsername",
		ChapTargetInitiatorSecret: "fakeChapTargetInitiatorSecret",
	}

	_, err := ValidateBidirectionalChapCredentials(defaultAuth, config)

	assert.Error(t, err)
}

func TestGetInternalVolumeNameCommon(t *testing.T) {
	ctx := context.Background()
	restoreOnCleanup(t, &tridentconfig.UsingPassthroughStore)
	// Test-1 UsingPassthroughStore == true
	tridentconfig.UsingPassthroughStore = true
	name := "pvc_123456789"
	commonConfig := &drivers.CommonStorageDriverConfig{
		DebugTraceFlags: map[string]bool{"method": true},
		StoragePrefix:   new("trident"),
	}
	config := &drivers.OntapStorageDriverConfig{
		CommonStorageDriverConfig: commonConfig,
	}
	expected := "tridentpvc_123456789"
	volConfig := &storage.VolumeConfig{Name: name}
	pool := storage.NewStoragePool(nil, "dummyPool")

	out := getInternalVolumeNameCommon(ctx, config, volConfig, pool)

	assert.Equal(t, expected, out)

	// Test-2 UsingPassthroughStore == false
	tridentconfig.UsingPassthroughStore = false
	expected = "trident_pvc_123456789"

	out = getInternalVolumeNameCommon(ctx, config, volConfig, pool)

	assert.Equal(t, expected, out)

	// Test-3 UsingPassthroughStore == false and valid name template
	tridentconfig.UsingPassthroughStore = false
	expected = "pool_dev_test_cluster_1"
	pool = getValidOntapNASPool()
	out = getInternalVolumeNameCommon(ctx, config, volConfig, pool)
	assert.Equal(t, expected, out)

	// Test-4 UsingPassthroughStore == false and invalid name template
	tridentconfig.UsingPassthroughStore = false
	// getInternalVolumeNameCommon returns an internal volume name if nameTemplate generation fails.
	expected = "trident_pvc_123456789"
	pool = getValidOntapNASPool()
	pool.SetInternalAttributes(
		map[string]string{
			// "Namespac" is an invalid field
			NameTemplate: "pool_{{.labels.Cluster}}_{{.volume.Namespac}}_{{.volume.RequestName}}",
		},
	)
	out = getInternalVolumeNameCommon(ctx, config, volConfig, pool)
	assert.Equal(t, expected, out)

	// Test-5 UsingPassthroughStore == false and valid name template with multiple underscore
	tridentconfig.UsingPassthroughStore = false
	expected = "pool"
	pool = getValidOntapNASPool()
	pool.SetInternalAttributes(
		map[string]string{
			NameTemplate: "pool_________{{.labels.Cluster}}_______{{.volume.Namespace}}______{{.volume." +
				"RequestName}}_____",
		},
	)
	out = getInternalVolumeNameCommon(ctx, config, volConfig, pool)
	assert.Equal(t, expected, out)

	// Test-6 UsingPassthroughStore == false and valid name template with special character
	tridentconfig.UsingPassthroughStore = false
	expected = "pool"
	pool = getValidOntapNASPool()
	pool.SetInternalAttributes(
		map[string]string{
			NameTemplate: "pool$%^&*{{.labels.Cluster}}_______{{.volume.Namespace}}______{{.volume." +
				"RequestName}}_____",
		},
	)
	out = getInternalVolumeNameCommon(ctx, config, volConfig, pool)
	assert.Equal(t, expected, out)

	// Test-7 UsingPassthroughStore == false and valid name template with label exist in pool
	tridentconfig.UsingPassthroughStore = false
	// "dev_test_cluster_1" is the pool label set in function getValidOntapNASPool
	expected = "pool_dev_test_cluster_1"
	pool = getValidOntapNASPool()
	pool.SetInternalAttributes(
		map[string]string{
			NameTemplate: "pool_{{.labels.clusterName}}_{{.volume.Namespace}}_{{.volume.RequestName}}",
		},
	)
	out = getInternalVolumeNameCommon(ctx, config, volConfig, pool)
	assert.Equal(t, expected, out)

	// Test-8 UsingPassthroughStore == false and valid name template with volume namespace
	tridentconfig.UsingPassthroughStore = false
	volConfig.Namespace = "trident"
	expected = "pool_dev_test_cluster_1_trident"
	pool = getValidOntapNASPool()
	out = getInternalVolumeNameCommon(ctx, config, volConfig, pool)
	assert.Equal(t, expected, out)

	// Test-9 UsingPassthroughStore == false and valid name template with volume requestName
	tridentconfig.UsingPassthroughStore = false
	volConfig.Namespace = "trident"
	volConfig.RequestName = "volumeRequestName"
	expected = "pool_dev_test_cluster_1_trident_volumeRequestName"
	pool = getValidOntapNASPool()
	out = getInternalVolumeNameCommon(ctx, config, volConfig, pool)
	assert.Equal(t, expected, out)

	// Test-10 invalid name template
	expected = "trident_pvc_123456789"
	pool = getValidOntapNASPool()
	pool.SetInternalAttributes(
		map[string]string{
			NameTemplate: "pool_{{.labels.clusterName}}_{{.volume.Namespace}}_{{.volume.RequestName",
		},
	)
	out = getInternalVolumeNameCommon(ctx, config, volConfig, pool)
	assert.Equal(t, expected, out)
}

func TestEnsureUniquenessInNameTemplate(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{
			name:     "name template contains .volume.Name",
			input:    "test_{{.volume.Name}}",
			expected: "test_{{.volume.Name}}",
		},
		{
			name:     "name template empty",
			input:    "",
			expected: "",
		},
		{
			name:     "name template does not contain .volume.Name",
			input:    "test",
			expected: "test_{{slice .volume.Name 4 9}}",
		},
		{
			name:     "name template has slice function",
			input:    "test_{{slice .volume.Name 4 9}}",
			expected: "test_{{slice .volume.Name 4 9}}",
		},
		{
			name:     "name template contains .volume.Name outside a curly brackets ",
			input:    "test.volume.Name",
			expected: "test.volume.Name_{{slice .volume.Name 4 9}}",
		},
		{
			name:     "name template contains .volume.Name outside a curly brackets",
			input:    "test_{{test}}.volume.Name{{test}}",
			expected: "test_{{test}}.volume.Name{{test}}_{{slice .volume.Name 4 9}}",
		},
		{
			name:  "name template contains .volume.Namespace, does not contain .volume.Name",
			input: "pool_{{.labels.Cluster}}_{{.volume.Namespace}}_{{.volume.RequestName}}",
			expected: "pool_{{.labels.Cluster}}_{{.volume.Namespace}}_{{.volume.RequestName}}_" +
				"{{slice .volume.Name 4 9}}",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			output := ensureUniquenessInNameTemplate(test.input)
			if output != test.expected {
				t.Errorf("expected %s, got %s", test.expected, output)
			}
		})
	}
}

func MockModifyVolumeExportPolicy(ctx context.Context, volName, policyName string) error {
	return nil
}

func TestAddUniqueIscsiIGroupName(t *testing.T) {
	tests := []struct {
		message         string
		IscsiIgroup     string
		IscsiAccessInfo string
		ExpectedOutput  string
	}{
		{
			"Unique IscsiIgroupName", "fakeigroupName3", "fakeigroupName1,fakeigroupName2",
			"fakeigroupName1,fakeigroupName2,fakeigroupName3",
		},
		{
			"Duplicate IscsiIgroupName", "fakeigroupName2", "fakeigroupName1,fakeigroupName2,fakeigroupName3",
			"fakeigroupName1,fakeigroupName2,fakeigroupName3",
		},
		{"Empty VolumePublishInfo", "fakeigroupName2", "", "fakeigroupName2"},
	}

	for _, test := range tests {
		t.Run(test.message, func(t *testing.T) {
			volumeAccessInfo := tridentmodels.VolumeAccessInfo{
				IscsiAccessInfo: tridentmodels.IscsiAccessInfo{
					IscsiIgroup: test.IscsiAccessInfo,
				},
			}

			publishInfo := &tridentmodels.VolumePublishInfo{
				VolumeAccessInfo: volumeAccessInfo,
			}
			addUniqueIscsiIGroupName(publishInfo, test.IscsiIgroup)
			assert.Equal(t, publishInfo.IscsiIgroup, test.ExpectedOutput)
		})
	}
}

func TestPublishLun(t *testing.T) {
	ctx := context.Background()
	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)

	lunPath := "fakeLunPath"
	igroupName := "fakeigroupName"
	iSCSINodeName := "fakeiSCSINodeName"
	ips := []string{"1.1.1.1", "2.2.2.2", "3.3.3.3", "4.4.4.4", "5.5.5.5", "6.6.6.6", "7.7.7.7", "8.8.8.8"}

	node := tridentmodels.Node{
		IPs: ips,
	}
	nodeList := []*tridentmodels.Node{&node}

	dummyLun := &api.Lun{
		Comment:      "dummyLun",
		SerialNumber: "testSerialNumber",
	}

	dummyLunNoSerial := &api.Lun{
		Comment:      "dummyLun",
		SerialNumber: "",
	}

	commonConfig := &drivers.CommonStorageDriverConfig{
		DebugTraceFlags: map[string]bool{"method": true},
		DriverContext:   "csi",
	}
	config := &drivers.OntapStorageDriverConfig{
		CommonStorageDriverConfig: commonConfig,
		SVM:                       "testSVM",
		AutoExportPolicy:          true,
		UseCHAP:                   true,
	}

	config.SANType = sa.ISCSI

	publishVolCfg := func(fileSystem, formatOptions string) *storage.VolumeConfig {
		return &storage.VolumeConfig{FileSystem: fileSystem, FormatOptions: formatOptions}
	}
	volNoFsOrFmt := publishVolCfg("", "")

	publishInfo := &tridentmodels.VolumePublishInfo{
		BackendUUID: "fakeBackendUUID",
		Localhost:   false,
		Unmanaged:   true,
		Nodes:       nodeList,
		HostIQN:     []string{"host_iqn"},
	}
	// Test1 - Positive flow
	mockAPI.EXPECT().LunGetFSType(ctx, lunPath).Return("fstype", nil)
	mockAPI.EXPECT().LunGetAttribute(ctx, lunPath, "formatOptions").Return("formatOptions", nil)
	mockAPI.EXPECT().LunGetByName(ctx, lunPath).Return(dummyLun, nil)
	mockAPI.EXPECT().EnsureIgroupAdded(ctx, igroupName, publishInfo.HostIQN[0])
	mockAPI.EXPECT().EnsureLunMapped(ctx, igroupName, lunPath).Return(1111, nil)
	mockAPI.EXPECT().LunMapGetReportingNodes(ctx, igroupName, lunPath).Return([]string{"Node1"}, nil)
	mockAPI.EXPECT().GetSLMDataLifs(ctx, ips, []string{"Node1"}).Return([]string{}, nil)

	err := PublishLUN(ctx, mockAPI, config, ips, publishInfo, lunPath, igroupName, iSCSINodeName, publishVolCfg("xfs", ""))

	assert.NoError(t, err)

	// Test2 - Error Path: No hostIQN passed
	mockAPI = mockapi.NewMockOntapAPI(mockCtrl)
	publishInfo.Localhost = false
	publishInfo.HostIQN = []string{}

	err = PublishLUN(ctx, mockAPI, config, ips, publishInfo, lunPath, igroupName, iSCSINodeName, volNoFsOrFmt)

	assert.Error(t, err)

	// Test 3 - LunGetFSType returns error, fstype will fall back to fstype in vol config
	mockAPI = mockapi.NewMockOntapAPI(mockCtrl)
	publishInfo.HostIQN = []string{"host_iqn"}
	mockAPI.EXPECT().LunGetFSType(ctx, lunPath).Return("", errors.New("LunGetFSType returned error"))
	mockAPI.EXPECT().LunGetAttribute(ctx, lunPath, "formatOptions").Return("formatOptions", nil)
	mockAPI.EXPECT().LunGetByName(ctx, lunPath).Return(dummyLun, nil)
	mockAPI.EXPECT().EnsureIgroupAdded(ctx, igroupName, publishInfo.HostIQN[0])
	mockAPI.EXPECT().EnsureLunMapped(ctx, igroupName, lunPath).Return(1111, nil)
	mockAPI.EXPECT().LunMapGetReportingNodes(ctx, igroupName, lunPath).Return([]string{"Node1"}, nil)
	mockAPI.EXPECT().GetSLMDataLifs(ctx, ips, []string{"Node1"}).Return([]string{}, nil)

	err = PublishLUN(ctx, mockAPI, config, ips, publishInfo, lunPath, igroupName, iSCSINodeName, volNoFsOrFmt)

	assert.NoError(t, err)
	assert.Equal(t, "", publishInfo.FilesystemType)

	// Test 4 - LunGetAttribute returns error (fstype still from LUN)
	mockAPI = mockapi.NewMockOntapAPI(mockCtrl)
	publishInfo.HostIQN = []string{"host_iqn"}
	mockAPI.EXPECT().LunGetFSType(ctx, lunPath).Return("fsType", nil)
	mockAPI.EXPECT().LunGetAttribute(ctx, lunPath, "formatOptions").Return("", errors.New("LunGetAttribute returned error"))
	mockAPI.EXPECT().LunGetByName(ctx, lunPath).Return(dummyLun, nil)
	mockAPI.EXPECT().EnsureIgroupAdded(ctx, igroupName, publishInfo.HostIQN[0])
	mockAPI.EXPECT().EnsureLunMapped(ctx, igroupName, lunPath).Return(1111, nil)
	mockAPI.EXPECT().LunMapGetReportingNodes(ctx, igroupName, lunPath).Return([]string{"Node1"}, nil)
	mockAPI.EXPECT().GetSLMDataLifs(ctx, ips, []string{"Node1"}).Return([]string{}, nil)

	err = PublishLUN(ctx, mockAPI, config, ips, publishInfo, lunPath, igroupName, iSCSINodeName, volNoFsOrFmt)

	assert.NoError(t, err)
	assert.Equal(t, "fsType", publishInfo.FilesystemType)

	// Test 5 - No target node found
	mockAPI = mockapi.NewMockOntapAPI(mockCtrl)
	publishInfo.HostIQN = []string{"host_iqn"}
	publishInfo.HostName = "fakeHostName"
	mockAPI.EXPECT().LunGetFSType(ctx, lunPath).Return("", errors.New("LunGetFSType returned error"))
	mockAPI.EXPECT().LunGetAttribute(ctx, lunPath, "formatOptions").Return("formatOptions", nil)
	mockAPI.EXPECT().LunGetByName(ctx, lunPath).Return(dummyLun, nil)

	err = PublishLUN(ctx, mockAPI, config, ips, publishInfo, lunPath, igroupName, iSCSINodeName, volNoFsOrFmt)

	assert.Error(t, err)

	// Test 6 - EnsureIgroupAdded returns error
	publishInfo = &tridentmodels.VolumePublishInfo{
		BackendUUID: "fakeBackendUUID",
		Localhost:   false,
		Unmanaged:   false,
		Nodes:       nodeList,
		HostIQN:     []string{"host_iqn"},
	}
	mockAPI.EXPECT().LunGetFSType(ctx, lunPath).Return("fstype", nil)
	mockAPI.EXPECT().LunGetAttribute(ctx, lunPath, "formatOptions").Return("formatOptions", nil)
	mockAPI.EXPECT().LunGetByName(ctx, lunPath).Return(dummyLun, nil)
	mockAPI.EXPECT().EnsureIgroupAdded(ctx, igroupName,
		gomock.Any()).Return(errors.New("EnsureIgroupAdded returned error"))

	err = PublishLUN(ctx, mockAPI, config, ips, publishInfo, lunPath, igroupName, iSCSINodeName, volNoFsOrFmt)

	assert.Error(t, err)

	// Test 7 - EnsureLunMapped returns error
	mockAPI.EXPECT().LunGetFSType(ctx, lunPath).Return("fstype", nil)
	mockAPI.EXPECT().LunGetAttribute(ctx, lunPath, "formatOptions").Return("formatOptions", nil)
	mockAPI.EXPECT().LunGetByName(ctx, lunPath).Return(dummyLun, nil)
	mockAPI.EXPECT().EnsureLunMapped(ctx, igroupName, lunPath).Return(1111,
		errors.New("EnsureLunMapped returned error"))
	mockAPI.EXPECT().EnsureIgroupAdded(ctx, igroupName, gomock.Any()).Return(nil)

	err = PublishLUN(ctx, mockAPI, config, ips, publishInfo, lunPath, igroupName, iSCSINodeName, volNoFsOrFmt)

	assert.Error(t, err)

	// Test 8 - LunGetByName returns error
	mockAPI.EXPECT().LunGetFSType(ctx, lunPath).Return("fstype", nil)
	mockAPI.EXPECT().LunGetAttribute(ctx, lunPath, "formatOptions").Return("formatOptions", nil)
	mockAPI.EXPECT().LunGetByName(ctx, lunPath).Return(dummyLun, errors.New("LunGetByName returned error"))

	err = PublishLUN(ctx, mockAPI, config, ips, publishInfo, lunPath, igroupName, iSCSINodeName, volNoFsOrFmt)

	assert.Error(t, err)

	// Test 9 - LunGetByName returns nil but Serial Number is empty
	mockAPI.EXPECT().LunGetFSType(ctx, lunPath).Return("fstype", nil)
	mockAPI.EXPECT().LunGetAttribute(ctx, lunPath, "formatOptions").Return("formatOptions", nil)
	mockAPI.EXPECT().LunGetByName(ctx, lunPath).Return(dummyLunNoSerial, nil)

	err = PublishLUN(ctx, mockAPI, config, ips, publishInfo, lunPath, igroupName, iSCSINodeName, volNoFsOrFmt)

	assert.Error(t, err)

	// Test 10 - Checking whether the correct value of formatOptions is updated or not
	publishInfo = &tridentmodels.VolumePublishInfo{
		BackendUUID: "fakeBackendUUID",
		Localhost:   false,
		Unmanaged:   true,
		Nodes:       nodeList,
		HostIQN:     []string{"host_iqn"},
	}
	tempFormatOptions := "-b 4096 -T stride=256"
	mockAPI.EXPECT().LunGetFSType(ctx, lunPath).Return("fstype", nil)
	mockAPI.EXPECT().LunGetAttribute(ctx, lunPath, "formatOptions").Return(tempFormatOptions, nil)
	mockAPI.EXPECT().LunGetByName(ctx, lunPath).Return(dummyLun, nil)
	mockAPI.EXPECT().EnsureIgroupAdded(ctx, igroupName, publishInfo.HostIQN[0])
	mockAPI.EXPECT().EnsureLunMapped(ctx, igroupName, lunPath).Return(1111, nil)
	mockAPI.EXPECT().LunMapGetReportingNodes(ctx, igroupName, lunPath).Return([]string{"Node1"}, nil)
	mockAPI.EXPECT().GetSLMDataLifs(ctx, ips, []string{"Node1"}).Return([]string{}, nil)

	err = PublishLUN(ctx, mockAPI, config, ips, publishInfo, lunPath, igroupName, iSCSINodeName, volNoFsOrFmt)
	assert.NoError(t, err)
	assert.Equal(t, tempFormatOptions, publishInfo.FormatOptions)

	// Test 11 - volConfig is "xfs" and LUN attribute also returns "xfs" (normal Trident-created volume).
	// LunGetFSType is now always called; the LUN attribute matches volConfig so the result is unchanged.
	mockAPI = mockapi.NewMockOntapAPI(mockCtrl)
	publishInfo = &tridentmodels.VolumePublishInfo{
		BackendUUID: "fakeBackendUUID",
		Localhost:   false,
		Unmanaged:   true,
		Nodes:       nodeList,
		HostIQN:     []string{"host_iqn"},
	}
	config.FileSystemType = ""
	mockAPI.EXPECT().LunGetFSType(ctx, lunPath).Return("xfs", nil)
	mockAPI.EXPECT().LunGetAttribute(ctx, lunPath, "formatOptions").Return("formatOptions", nil)
	mockAPI.EXPECT().LunGetByName(ctx, lunPath).Return(dummyLun, nil)
	mockAPI.EXPECT().EnsureIgroupAdded(ctx, igroupName, publishInfo.HostIQN[0])
	mockAPI.EXPECT().EnsureLunMapped(ctx, igroupName, lunPath).Return(1111, nil)
	mockAPI.EXPECT().LunMapGetReportingNodes(ctx, igroupName, lunPath).Return([]string{"Node1"}, nil)
	mockAPI.EXPECT().GetSLMDataLifs(ctx, ips, []string{"Node1"}).Return([]string{}, nil)

	err = PublishLUN(ctx, mockAPI, config, ips, publishInfo, lunPath, igroupName, iSCSINodeName,
		publishVolCfg("xfs", ""))

	assert.NoError(t, err)
	assert.Equal(t, "xfs", publishInfo.FilesystemType)
	assert.Contains(t, publishInfo.MountOptions, "nouuid")

	// Test 11b - volConfig has both FileSystem and FormatOptions (as set after Create); LunGetFSType is
	// called (always) and returns matching "xfs". LunGetAttribute is skipped because FormatOptions is set.
	mockAPI = mockapi.NewMockOntapAPI(mockCtrl)
	publishInfo = &tridentmodels.VolumePublishInfo{
		BackendUUID: "fakeBackendUUID",
		Localhost:   false,
		Unmanaged:   true,
		Nodes:       nodeList,
		HostIQN:     []string{"host_iqn"},
	}
	volFmtOpts := "-b 4096 -T stride=256"
	mockAPI.EXPECT().LunGetFSType(ctx, lunPath).Return("xfs", nil)
	mockAPI.EXPECT().LunGetByName(ctx, lunPath).Return(dummyLun, nil)
	mockAPI.EXPECT().EnsureIgroupAdded(ctx, igroupName, publishInfo.HostIQN[0])
	mockAPI.EXPECT().EnsureLunMapped(ctx, igroupName, lunPath).Return(1111, nil)
	mockAPI.EXPECT().LunMapGetReportingNodes(ctx, igroupName, lunPath).Return([]string{"Node1"}, nil)
	mockAPI.EXPECT().GetSLMDataLifs(ctx, ips, []string{"Node1"}).Return([]string{}, nil)

	err = PublishLUN(ctx, mockAPI, config, ips, publishInfo, lunPath, igroupName, iSCSINodeName,
		publishVolCfg("xfs", volFmtOpts))
	assert.NoError(t, err)
	assert.Equal(t, "xfs", publishInfo.FilesystemType)
	assert.Equal(t, volFmtOpts, publishInfo.FormatOptions)
	assert.Contains(t, publishInfo.MountOptions, "nouuid")

	// Test 11c - CSI raw block: FileSystem is "raw" but LunGetFSType must run (e.g. import with existing ext4 on LUN)
	mockAPI = mockapi.NewMockOntapAPI(mockCtrl)
	publishInfo = &tridentmodels.VolumePublishInfo{
		BackendUUID: "fakeBackendUUID",
		Localhost:   false,
		Unmanaged:   true,
		Nodes:       nodeList,
		HostIQN:     []string{"host_iqn"},
	}
	config.FileSystemType = ""
	mockAPI.EXPECT().LunGetFSType(ctx, lunPath).Return("ext4", nil)
	mockAPI.EXPECT().LunGetAttribute(ctx, lunPath, "formatOptions").Return("formatOptions", nil)
	mockAPI.EXPECT().LunGetByName(ctx, lunPath).Return(dummyLun, nil)
	mockAPI.EXPECT().EnsureIgroupAdded(ctx, igroupName, publishInfo.HostIQN[0])
	mockAPI.EXPECT().EnsureLunMapped(ctx, igroupName, lunPath).Return(1111, nil)
	mockAPI.EXPECT().LunMapGetReportingNodes(ctx, igroupName, lunPath).Return([]string{"Node1"}, nil)
	mockAPI.EXPECT().GetSLMDataLifs(ctx, ips, []string{"Node1"}).Return([]string{}, nil)

	err = PublishLUN(ctx, mockAPI, config, ips, publishInfo, lunPath, igroupName, iSCSINodeName,
		publishVolCfg(filesystem.Raw, ""))
	assert.NoError(t, err)
	assert.Equal(t, "ext4", publishInfo.FilesystemType)

	// Test 11d - FileSystem "raw" and LUN has no fstype attribute: keep raw (unformatted block LUN)
	mockAPI = mockapi.NewMockOntapAPI(mockCtrl)
	publishInfo = &tridentmodels.VolumePublishInfo{
		BackendUUID: "fakeBackendUUID",
		Localhost:   false,
		Unmanaged:   true,
		Nodes:       nodeList,
		HostIQN:     []string{"host_iqn"},
	}
	config.FileSystemType = ""
	mockAPI.EXPECT().LunGetFSType(ctx, lunPath).Return("", nil)
	mockAPI.EXPECT().LunGetAttribute(ctx, lunPath, "formatOptions").Return("formatOptions", nil)
	mockAPI.EXPECT().LunGetByName(ctx, lunPath).Return(dummyLun, nil)
	mockAPI.EXPECT().EnsureIgroupAdded(ctx, igroupName, publishInfo.HostIQN[0])
	mockAPI.EXPECT().EnsureLunMapped(ctx, igroupName, lunPath).Return(1111, nil)
	mockAPI.EXPECT().LunMapGetReportingNodes(ctx, igroupName, lunPath).Return([]string{"Node1"}, nil)
	mockAPI.EXPECT().GetSLMDataLifs(ctx, ips, []string{"Node1"}).Return([]string{}, nil)

	err = PublishLUN(ctx, mockAPI, config, ips, publishInfo, lunPath, igroupName, iSCSINodeName,
		publishVolCfg(filesystem.Raw, ""))
	assert.NoError(t, err)
	assert.Equal(t, filesystem.Raw, publishInfo.FilesystemType)

	// Test 12 - volume fstype empty, LunGetFSType returns empty string with no error, expect empty
	mockAPI = mockapi.NewMockOntapAPI(mockCtrl)
	publishInfo = &tridentmodels.VolumePublishInfo{
		BackendUUID: "fakeBackendUUID",
		Localhost:   false,
		Unmanaged:   true,
		Nodes:       nodeList,
		HostIQN:     []string{"host_iqn"},
	}
	config.FileSystemType = ""
	mockAPI.EXPECT().LunGetFSType(ctx, lunPath).Return("", nil)
	mockAPI.EXPECT().LunGetAttribute(ctx, lunPath, "formatOptions").Return("formatOptions", nil)
	mockAPI.EXPECT().LunGetByName(ctx, lunPath).Return(dummyLun, nil)
	mockAPI.EXPECT().EnsureIgroupAdded(ctx, igroupName, publishInfo.HostIQN[0])
	mockAPI.EXPECT().EnsureLunMapped(ctx, igroupName, lunPath).Return(1111, nil)
	mockAPI.EXPECT().LunMapGetReportingNodes(ctx, igroupName, lunPath).Return([]string{"Node1"}, nil)
	mockAPI.EXPECT().GetSLMDataLifs(ctx, ips, []string{"Node1"}).Return([]string{}, nil)

	err = PublishLUN(ctx, mockAPI, config, ips, publishInfo, lunPath, igroupName, iSCSINodeName, volNoFsOrFmt)

	assert.NoError(t, err)
	assert.Equal(t, "", publishInfo.FilesystemType)

	// Test 13 - volume fstype empty, LunGetFSType returns error, will be empty
	mockAPI = mockapi.NewMockOntapAPI(mockCtrl)
	publishInfo = &tridentmodels.VolumePublishInfo{
		BackendUUID: "fakeBackendUUID",
		Localhost:   false,
		Unmanaged:   true,
		Nodes:       nodeList,
		HostIQN:     []string{"host_iqn"},
	}
	config.FileSystemType = ""
	mockAPI.EXPECT().LunGetFSType(ctx, lunPath).Return("", errors.New("LunGetFSType returned error"))
	mockAPI.EXPECT().LunGetAttribute(ctx, lunPath, "formatOptions").Return("formatOptions", nil)
	mockAPI.EXPECT().LunGetByName(ctx, lunPath).Return(dummyLun, nil)
	mockAPI.EXPECT().EnsureIgroupAdded(ctx, igroupName, publishInfo.HostIQN[0])
	mockAPI.EXPECT().EnsureLunMapped(ctx, igroupName, lunPath).Return(1111, nil)
	mockAPI.EXPECT().LunMapGetReportingNodes(ctx, igroupName, lunPath).Return([]string{"Node1"}, nil)
	mockAPI.EXPECT().GetSLMDataLifs(ctx, ips, []string{"Node1"}).Return([]string{}, nil)

	err = PublishLUN(ctx, mockAPI, config, ips, publishInfo, lunPath, igroupName, iSCSINodeName, volNoFsOrFmt)

	assert.NoError(t, err)
	assert.Equal(t, "", publishInfo.FilesystemType)

	// Test 14 - volConfig "raw", LUN attribute returns "ext4": LUN attribute wins.
	// Surfaces the real on-disk fstype so the node-side mismatch guard can fire.
	mockAPI = mockapi.NewMockOntapAPI(mockCtrl)
	publishInfo = &tridentmodels.VolumePublishInfo{
		BackendUUID: "fakeBackendUUID",
		Localhost:   false,
		Unmanaged:   true,
		Nodes:       nodeList,
		HostIQN:     []string{"host_iqn"},
	}
	mockAPI.EXPECT().LunGetFSType(ctx, lunPath).Return("ext4", nil)
	mockAPI.EXPECT().LunGetAttribute(ctx, lunPath, "formatOptions").Return("", nil)
	mockAPI.EXPECT().LunGetByName(ctx, lunPath).Return(dummyLun, nil)
	mockAPI.EXPECT().EnsureIgroupAdded(ctx, igroupName, publishInfo.HostIQN[0])
	mockAPI.EXPECT().EnsureLunMapped(ctx, igroupName, lunPath).Return(1111, nil)
	mockAPI.EXPECT().LunMapGetReportingNodes(ctx, igroupName, lunPath).Return([]string{"Node1"}, nil)
	mockAPI.EXPECT().GetSLMDataLifs(ctx, ips, []string{"Node1"}).Return([]string{}, nil)

	err = PublishLUN(ctx, mockAPI, config, ips, publishInfo, lunPath, igroupName, iSCSINodeName,
		publishVolCfg(filesystem.Raw, ""))

	assert.NoError(t, err)
	assert.Equal(t, "ext4", publishInfo.FilesystemType)

	// Test 15 - volConfig "xfs", LUN attribute returns "ext4": LUN attribute wins (fstype mismatch on import).
	mockAPI = mockapi.NewMockOntapAPI(mockCtrl)
	publishInfo = &tridentmodels.VolumePublishInfo{
		BackendUUID: "fakeBackendUUID",
		Localhost:   false,
		Unmanaged:   true,
		Nodes:       nodeList,
		HostIQN:     []string{"host_iqn"},
	}
	mockAPI.EXPECT().LunGetFSType(ctx, lunPath).Return("ext4", nil)
	mockAPI.EXPECT().LunGetAttribute(ctx, lunPath, "formatOptions").Return("", nil)
	mockAPI.EXPECT().LunGetByName(ctx, lunPath).Return(dummyLun, nil)
	mockAPI.EXPECT().EnsureIgroupAdded(ctx, igroupName, publishInfo.HostIQN[0])
	mockAPI.EXPECT().EnsureLunMapped(ctx, igroupName, lunPath).Return(1111, nil)
	mockAPI.EXPECT().LunMapGetReportingNodes(ctx, igroupName, lunPath).Return([]string{"Node1"}, nil)
	mockAPI.EXPECT().GetSLMDataLifs(ctx, ips, []string{"Node1"}).Return([]string{}, nil)

	err = PublishLUN(ctx, mockAPI, config, ips, publishInfo, lunPath, igroupName, iSCSINodeName,
		publishVolCfg("xfs", ""))

	assert.NoError(t, err)
	assert.Equal(t, "ext4", publishInfo.FilesystemType)

	// Test 16 - volConfig "raw", LUN has no attribute (externally-created LUN).
	// LunGetFSType returns empty: fall back to volConfig "raw", preserving raw block intent.
	mockAPI = mockapi.NewMockOntapAPI(mockCtrl)
	publishInfo = &tridentmodels.VolumePublishInfo{
		BackendUUID: "fakeBackendUUID",
		Localhost:   false,
		Unmanaged:   true,
		Nodes:       nodeList,
		HostIQN:     []string{"host_iqn"},
	}
	mockAPI.EXPECT().LunGetFSType(ctx, lunPath).Return("", nil)
	mockAPI.EXPECT().LunGetAttribute(ctx, lunPath, "formatOptions").Return("", nil)
	mockAPI.EXPECT().LunGetByName(ctx, lunPath).Return(dummyLun, nil)
	mockAPI.EXPECT().EnsureIgroupAdded(ctx, igroupName, publishInfo.HostIQN[0])
	mockAPI.EXPECT().EnsureLunMapped(ctx, igroupName, lunPath).Return(1111, nil)
	mockAPI.EXPECT().LunMapGetReportingNodes(ctx, igroupName, lunPath).Return([]string{"Node1"}, nil)
	mockAPI.EXPECT().GetSLMDataLifs(ctx, ips, []string{"Node1"}).Return([]string{}, nil)

	err = PublishLUN(ctx, mockAPI, config, ips, publishInfo, lunPath, igroupName, iSCSINodeName,
		publishVolCfg(filesystem.Raw, ""))

	assert.NoError(t, err)
	assert.Equal(t, filesystem.Raw, publishInfo.FilesystemType)

	// Test 17 - volConfig "raw", LunGetFSType returns error (externally-created LUN, API failure).
	// Fall back to volConfig "raw", preserving raw block intent.
	mockAPI = mockapi.NewMockOntapAPI(mockCtrl)
	publishInfo = &tridentmodels.VolumePublishInfo{
		BackendUUID: "fakeBackendUUID",
		Localhost:   false,
		Unmanaged:   true,
		Nodes:       nodeList,
		HostIQN:     []string{"host_iqn"},
	}
	mockAPI.EXPECT().LunGetFSType(ctx, lunPath).Return("", errors.New("LunGetFSType returned error"))
	mockAPI.EXPECT().LunGetAttribute(ctx, lunPath, "formatOptions").Return("", nil)
	mockAPI.EXPECT().LunGetByName(ctx, lunPath).Return(dummyLun, nil)
	mockAPI.EXPECT().EnsureIgroupAdded(ctx, igroupName, publishInfo.HostIQN[0])
	mockAPI.EXPECT().EnsureLunMapped(ctx, igroupName, lunPath).Return(1111, nil)
	mockAPI.EXPECT().LunMapGetReportingNodes(ctx, igroupName, lunPath).Return([]string{"Node1"}, nil)
	mockAPI.EXPECT().GetSLMDataLifs(ctx, ips, []string{"Node1"}).Return([]string{}, nil)

	err = PublishLUN(ctx, mockAPI, config, ips, publishInfo, lunPath, igroupName, iSCSINodeName,
		publishVolCfg(filesystem.Raw, ""))

	assert.NoError(t, err)
	assert.Equal(t, filesystem.Raw, publishInfo.FilesystemType)

	// Test 18 - volConfig "ext4", LUN has no attribute (externally-created LUN).
	// LunGetFSType returns empty: fall back to volConfig "ext4".
	mockAPI = mockapi.NewMockOntapAPI(mockCtrl)
	publishInfo = &tridentmodels.VolumePublishInfo{
		BackendUUID: "fakeBackendUUID",
		Localhost:   false,
		Unmanaged:   true,
		Nodes:       nodeList,
		HostIQN:     []string{"host_iqn"},
	}
	mockAPI.EXPECT().LunGetFSType(ctx, lunPath).Return("", nil)
	mockAPI.EXPECT().LunGetAttribute(ctx, lunPath, "formatOptions").Return("", nil)
	mockAPI.EXPECT().LunGetByName(ctx, lunPath).Return(dummyLun, nil)
	mockAPI.EXPECT().EnsureIgroupAdded(ctx, igroupName, publishInfo.HostIQN[0])
	mockAPI.EXPECT().EnsureLunMapped(ctx, igroupName, lunPath).Return(1111, nil)
	mockAPI.EXPECT().LunMapGetReportingNodes(ctx, igroupName, lunPath).Return([]string{"Node1"}, nil)
	mockAPI.EXPECT().GetSLMDataLifs(ctx, ips, []string{"Node1"}).Return([]string{}, nil)

	err = PublishLUN(ctx, mockAPI, config, ips, publishInfo, lunPath, igroupName, iSCSINodeName,
		publishVolCfg("ext4", ""))

	assert.NoError(t, err)
	assert.Equal(t, "ext4", publishInfo.FilesystemType)
}

// TestPublishLun_VolumeMove exercises the branch at ontap_common.go:1224-1262
// where PublishLUN observes an in-flight TVM (volConfig.MoveInfo set)
// and must add the target ONTAP node to this igroup's reporting set so the
// subsequent getISCSIDataLIFsForReportingNodes call returns target LIFs in
// addition to source LIFs.
//
// Background: by the time a publish reaches this branch, the CSI controller
// gate has already filtered out unsafe TVM states (Pending, *Staging,
// *Unstaging), so the move is necessarily in Moving / Succeeded / Failed.
// StageVolumeMove already swept the igroups that existed when the move
// started; this branch backfills igroups created by *this* publish for hosts
// that joined mid-move.
func TestPublishLun_VolumeMove(t *testing.T) {
	const (
		lunPath       = "fakeLunPath"
		igroupName    = "fakeigroupName"
		iSCSINodeName = "fakeiSCSINodeName"
		sourceNode    = "ontap-node-source"
		targetNode    = "ontap-node-target"
	)
	ips := []string{"1.1.1.1", "2.2.2.2"}
	nodeList := []*tridentmodels.Node{{IPs: ips}}
	dummyLun := &api.Lun{SerialNumber: "testSerialNumber"}

	newConfig := func(sanType string) *drivers.OntapStorageDriverConfig {
		cfg := &drivers.OntapStorageDriverConfig{
			CommonStorageDriverConfig: &drivers.CommonStorageDriverConfig{
				DebugTraceFlags: map[string]bool{"method": true},
				DriverContext:   "csi",
			},
			SVM: "testSVM",
		}
		cfg.SANType = sanType // promoted field via OntapStorageDriverPool
		return cfg
	}

	newPublishInfo := func() *tridentmodels.VolumePublishInfo {
		return &tridentmodels.VolumePublishInfo{
			BackendUUID: "fakeBackendUUID",
			Localhost:   false,
			Unmanaged:   true,
			Nodes:       nodeList,
			HostIQN:     []string{"host_iqn"},
		}
	}

	// expectCommonISCSIPublishCalls sets up the per-call mocks shared by
	// every iSCSI happy-path row (everything up to and including the
	// reporting-node + SLM lookup that follows the move-block).
	expectCommonISCSIPublishCalls := func(m *mockapi.MockOntapAPI) {
		m.EXPECT().LunGetFSType(ctx, lunPath).Return("fstype", nil)
		m.EXPECT().LunGetAttribute(ctx, lunPath, "formatOptions").Return("formatOptions", nil)
		m.EXPECT().LunGetByName(ctx, lunPath).Return(dummyLun, nil)
		m.EXPECT().EnsureIgroupAdded(ctx, igroupName, gomock.Any()).Return(nil)
		m.EXPECT().EnsureLunMapped(ctx, igroupName, lunPath).Return(1111, nil)
		m.EXPECT().LunMapGetReportingNodes(ctx, igroupName, lunPath).Return([]string{"Node1"}, nil)
		m.EXPECT().GetSLMDataLifs(ctx, ips, []string{"Node1"}).Return([]string{}, nil)
	}

	tests := []struct {
		name      string
		sanType   string
		moveInfo  *tridentmodels.VolumeMoveInfo
		setupMock func(m *mockapi.MockOntapAPI)
		assertErr assert.ErrorAssertionFunc
	}{
		{
			name:     "no move info skips LunMapAddReportingNode",
			sanType:  sa.ISCSI,
			moveInfo: nil,
			setupMock: func(m *mockapi.MockOntapAPI) {
				expectCommonISCSIPublishCalls(m)
			},
			assertErr: assert.NoError,
		},
		{
			name:    "iSCSI move in Moving state grafts target and prunes source reporting node",
			sanType: sa.ISCSI,
			moveInfo: &tridentmodels.VolumeMoveInfo{
				VolumeName: "pvc-1",
				State:      tridentmodels.VolumeMoveStateMoving,
				SourceNode: sourceNode,
				TargetNode: targetNode,
			},
			setupMock: func(m *mockapi.MockOntapAPI) {
				expectCommonISCSIPublishCalls(m)
				m.EXPECT().
					LunMapAddReportingNode(ctx, igroupName, lunPath, targetNode).
					Return(nil)
				m.EXPECT().
					LunMapRemoveReportingNode(ctx, igroupName, lunPath, sourceNode).
					Return(nil)
			},
			assertErr: assert.NoError,
		},
		{
			name:    "iSCSI move in Succeeded state grafts target and prunes source reporting node",
			sanType: sa.ISCSI,
			moveInfo: &tridentmodels.VolumeMoveInfo{
				VolumeName: "pvc-1",
				State:      tridentmodels.VolumeMoveStateSucceeded,
				SourceNode: sourceNode,
				TargetNode: targetNode,
			},
			setupMock: func(m *mockapi.MockOntapAPI) {
				expectCommonISCSIPublishCalls(m)
				m.EXPECT().
					LunMapAddReportingNode(ctx, igroupName, lunPath, targetNode).
					Return(nil)
				m.EXPECT().
					LunMapRemoveReportingNode(ctx, igroupName, lunPath, sourceNode).
					Return(nil)
			},
			assertErr: assert.NoError,
		},
		{
			name:    "LunMapRemoveReportingNode not-found is tolerated gracefully",
			sanType: sa.ISCSI,
			moveInfo: &tridentmodels.VolumeMoveInfo{
				VolumeName: "pvc-1",
				State:      tridentmodels.VolumeMoveStateMoving,
				SourceNode: sourceNode,
				TargetNode: targetNode,
			},
			setupMock: func(m *mockapi.MockOntapAPI) {
				expectCommonISCSIPublishCalls(m)
				m.EXPECT().
					LunMapAddReportingNode(ctx, igroupName, lunPath, targetNode).
					Return(nil)
				m.EXPECT().
					LunMapRemoveReportingNode(ctx, igroupName, lunPath, sourceNode).
					Return(errors.NotFoundError("igroup not found"))
			},
			assertErr: assert.NoError,
		},
		{
			name:    "LunMapRemoveReportingNode real error fails publish",
			sanType: sa.ISCSI,
			moveInfo: &tridentmodels.VolumeMoveInfo{
				VolumeName: "pvc-1",
				State:      tridentmodels.VolumeMoveStateMoving,
				SourceNode: sourceNode,
				TargetNode: targetNode,
			},
			setupMock: func(m *mockapi.MockOntapAPI) {
				m.EXPECT().LunGetFSType(ctx, lunPath).Return("fstype", nil)
				m.EXPECT().LunGetAttribute(ctx, lunPath, "formatOptions").Return("formatOptions", nil)
				m.EXPECT().LunGetByName(ctx, lunPath).Return(dummyLun, nil)
				m.EXPECT().EnsureIgroupAdded(ctx, igroupName, gomock.Any()).Return(nil)
				m.EXPECT().EnsureLunMapped(ctx, igroupName, lunPath).Return(1111, nil)
				m.EXPECT().
					LunMapAddReportingNode(ctx, igroupName, lunPath, targetNode).
					Return(nil)
				m.EXPECT().
					LunMapRemoveReportingNode(ctx, igroupName, lunPath, sourceNode).
					Return(fmt.Errorf("ONTAP connection refused"))
			},
			assertErr: assert.Error,
		},
		{
			name:    "empty target node returns error before ONTAP call",
			sanType: sa.ISCSI,
			moveInfo: &tridentmodels.VolumeMoveInfo{
				VolumeName: "pvc-1",
				State:      tridentmodels.VolumeMoveStateMoving,
				SourceNode: sourceNode,
				TargetNode: "",
			},
			setupMock: func(m *mockapi.MockOntapAPI) {
				m.EXPECT().LunGetFSType(ctx, lunPath).Return("fstype", nil)
				m.EXPECT().LunGetAttribute(ctx, lunPath, "formatOptions").Return("formatOptions", nil)
				m.EXPECT().LunGetByName(ctx, lunPath).Return(dummyLun, nil)
				m.EXPECT().EnsureIgroupAdded(ctx, igroupName, gomock.Any()).Return(nil)
				m.EXPECT().EnsureLunMapped(ctx, igroupName, lunPath).Return(1111, nil)
			},
			assertErr: assert.Error,
		},
		{
			name:    "empty source node returns error before ONTAP call",
			sanType: sa.ISCSI,
			moveInfo: &tridentmodels.VolumeMoveInfo{
				VolumeName: "pvc-1",
				State:      tridentmodels.VolumeMoveStateMoving,
				SourceNode: "",
				TargetNode: targetNode,
			},
			setupMock: func(m *mockapi.MockOntapAPI) {
				m.EXPECT().LunGetFSType(ctx, lunPath).Return("fstype", nil)
				m.EXPECT().LunGetAttribute(ctx, lunPath, "formatOptions").Return("formatOptions", nil)
				m.EXPECT().LunGetByName(ctx, lunPath).Return(dummyLun, nil)
				m.EXPECT().EnsureIgroupAdded(ctx, igroupName, gomock.Any()).Return(nil)
				m.EXPECT().EnsureLunMapped(ctx, igroupName, lunPath).Return(1111, nil)
			},
			assertErr: assert.Error,
		},
		{
			name:    "LunMapAddReportingNode failure surfaces as publish error",
			sanType: sa.ISCSI,
			moveInfo: &tridentmodels.VolumeMoveInfo{
				VolumeName: "pvc-1",
				State:      tridentmodels.VolumeMoveStateMoving,
				SourceNode: sourceNode,
				TargetNode: targetNode,
			},
			setupMock: func(m *mockapi.MockOntapAPI) {
				m.EXPECT().LunGetFSType(ctx, lunPath).Return("fstype", nil)
				m.EXPECT().LunGetAttribute(ctx, lunPath, "formatOptions").Return("formatOptions", nil)
				m.EXPECT().LunGetByName(ctx, lunPath).Return(dummyLun, nil)
				m.EXPECT().EnsureIgroupAdded(ctx, igroupName, gomock.Any()).Return(nil)
				m.EXPECT().EnsureLunMapped(ctx, igroupName, lunPath).Return(1111, nil)
				m.EXPECT().
					LunMapAddReportingNode(ctx, igroupName, lunPath, targetNode).
					Return(errors.New("ONTAP rejected the reporting-node add"))
			},
			assertErr: assert.Error,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockCtrl := gomock.NewController(t)
			defer mockCtrl.Finish()
			mockAPI := mockapi.NewMockOntapAPI(mockCtrl)

			tt.setupMock(mockAPI)

			cfg := newConfig(tt.sanType)
			pubInfo := newPublishInfo()
			volCfg := &storage.VolumeConfig{MoveInfo: tt.moveInfo}

			err := PublishLUN(ctx, mockAPI, cfg, ips, pubInfo, lunPath, igroupName, iSCSINodeName, volCfg)
			tt.assertErr(t, err)
		})
	}
}

func TestValidateSANDriver(t *testing.T) {
	ctx := context.Background()

	ips := []string{"1.1.1.1", "2.2.2.2", "3.3.3.3", "4.4.4.4", "5.5.5.5", "6.6.6.6", "7.7.7.7", "8.8.8.8"}
	commonConfig := &drivers.CommonStorageDriverConfig{
		DebugTraceFlags: map[string]bool{"method": true},
		DriverContext:   "csi",
	}
	config := &drivers.OntapStorageDriverConfig{
		CommonStorageDriverConfig: commonConfig,
		AutoExportPolicy:          true,
		UseCHAP:                   true,
		DataLIF:                   "1.1.1.1",
	}
	mockCtrl := gomock.NewController(t)

	iscsiClient := mock_iscsi.NewMockISCSI(mockCtrl)

	err := ValidateSANDriver(ctx, config, ips, iscsiClient)
	assert.NoError(t, err)

	// Test 2:  IP not found
	ips = []string{"2.2.2.2", "3.3.3.3", "4.4.4.4", "5.5.5.5", "6.6.6.6", "7.7.7.7", "8.8.8.8"}

	err = ValidateSANDriver(ctx, config, ips, iscsiClient)

	assert.NoError(t, err)
}

func TestValidateSANDriver_IPNotFound(t *testing.T) {
	ctx := context.Background()

	ips := []string{"1.1.1.1", "2.2.2.2", "3.3.3.3", "4.4.4.4", "5.5.5.5", "6.6.6.6", "::1", "127.0.0.1"}
	commonConfig := &drivers.CommonStorageDriverConfig{
		DebugTraceFlags: map[string]bool{"method": true},
		DriverContext:   "csi",
	}
	config := &drivers.OntapStorageDriverConfig{
		CommonStorageDriverConfig: commonConfig,
		AutoExportPolicy:          true,
		UseCHAP:                   true,
		DataLIF:                   "1.1.1.1",
	}
	mockCtrl := gomock.NewController(t)

	iscsiClient := mock_iscsi.NewMockISCSI(mockCtrl)

	err := ValidateSANDriver(ctx, config, ips, iscsiClient)

	assert.NoError(t, err)
}

func TestValidateSANDriver_BackendIgroupDeprecation(t *testing.T) {
	ctx := context.Background()

	ips := []string{"1.1.1.1", "2.2.2.2", "3.3.3.3", "4.4.4.4", "5.5.5.5", "6.6.6.6", "::1", "127.0.0.1"}
	commonConfig := &drivers.CommonStorageDriverConfig{
		DebugTraceFlags: map[string]bool{"method": true},
		DriverContext:   "csi",
	}
	config := &drivers.OntapStorageDriverConfig{
		CommonStorageDriverConfig: commonConfig,
		AutoExportPolicy:          true,
		UseCHAP:                   true,
		DataLIF:                   "1.1.1.1",
	}

	mockCtrl := gomock.NewController(t)

	iscsiClient := mock_iscsi.NewMockISCSI(mockCtrl)

	err := ValidateSANDriver(ctx, config, ips, iscsiClient)

	assert.NoError(t, err)
}

func TestValidateNASDriver(t *testing.T) {
	ctx := context.Background()
	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)
	commonConfig := &drivers.CommonStorageDriverConfig{
		DebugTraceFlags: map[string]bool{"method": true},
		DriverContext:   "csi",
	}
	config := &drivers.OntapStorageDriverConfig{
		CommonStorageDriverConfig: commonConfig,
	}
	// Test 1 - true value of LUKS
	config.OntapStorageDriverConfigDefaults.LUKSEncryption = "true"

	err := ValidateNASDriver(ctx, mockAPI, config)

	assert.Error(t, err)

	// Test 2 - Invalid value of LUKS
	config.OntapStorageDriverConfigDefaults.LUKSEncryption = "fake"

	err = ValidateNASDriver(ctx, mockAPI, config)

	assert.Error(t, err)

	// Test 3 - false value of LUKS
	config.OntapStorageDriverConfigDefaults.LUKSEncryption = "false"
	mockAPI = mockapi.NewMockOntapAPI(mockCtrl)
	mockAPI.EXPECT().NetInterfaceGetDataLIFs(ctx, "nfs").AnyTimes().Return(nil, errors.New("error returned"))

	err = ValidateNASDriver(ctx, mockAPI, config)

	assert.Error(t, err)

	// Test 4: NASType = SMB
	config.OntapStorageDriverConfigDefaults.LUKSEncryption = "false"
	config.NASType = sa.SMB
	mockAPI = mockapi.NewMockOntapAPI(mockCtrl)
	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)
	mockAPI.EXPECT().NetInterfaceGetDataLIFs(ctx, "cifs").AnyTimes().Return(nil, nil)

	err = ValidateNASDriver(ctx, mockAPI, config)

	assert.Error(t, err)

	// Test 5 - no data LIF returned
	config.NASType = sa.NFS
	config.OntapStorageDriverConfigDefaults.LUKSEncryption = "false"
	mockAPI = mockapi.NewMockOntapAPI(mockCtrl)
	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)
	mockAPI.EXPECT().NetInterfaceGetDataLIFs(ctx, "nfs").AnyTimes().Return(upDataLIFs(), nil)

	err = ValidateNASDriver(ctx, mockAPI, config)

	assert.Error(t, err)

	// Test 6 - Positive flow
	config.OntapStorageDriverConfigDefaults.LUKSEncryption = "false"
	dataLIF := make([]string, 0)
	dataLIF = append(dataLIF, "5.5.5.5")
	mockAPI = mockapi.NewMockOntapAPI(mockCtrl)
	mockAPI.EXPECT().NetInterfaceGetDataLIFs(ctx, "nfs").AnyTimes().Return(upDataLIFs(dataLIF...), nil)

	err = ValidateNASDriver(ctx, mockAPI, config)

	assert.NoError(t, err)

	// Test 7 - Config.DataLIF empty
	config.OntapStorageDriverConfigDefaults.LUKSEncryption = "false"
	config.DataLIF = ""
	dataLIF = make([]string, 0)
	dataLIF = append(dataLIF, "5.5.5.5")
	mockAPI = mockapi.NewMockOntapAPI(mockCtrl)
	mockAPI.EXPECT().NetInterfaceGetDataLIFs(ctx, "nfs").AnyTimes().Return(upDataLIFs(dataLIF...), nil)

	err = ValidateNASDriver(ctx, mockAPI, config)

	assert.NoError(t, err)

	// Test 8 - CIDR validation
	config.OntapStorageDriverConfigDefaults.LUKSEncryption = "false"
	config.DataLIF = ""
	dataLIF = make([]string, 0)
	dataLIF = append(dataLIF, "5.5.5.5")
	config.AutoExportCIDRs = []string{"192.168.0.0***24"}
	mockAPI = mockapi.NewMockOntapAPI(mockCtrl)
	mockAPI.EXPECT().NetInterfaceGetDataLIFs(ctx, "nfs").AnyTimes().Return(upDataLIFs(dataLIF...), nil)

	err = ValidateNASDriver(ctx, mockAPI, config)

	assert.Error(t, err)

	// Test 9 - IPV6 check
	config.OntapStorageDriverConfigDefaults.LUKSEncryption = "false"
	config.DataLIF = ""
	dataLIF = make([]string, 0)
	dataLIF = append(dataLIF, "4444:5555:6666:7777")
	config.AutoExportCIDRs = []string{"192.168.0.0/24"}
	mockAPI = mockapi.NewMockOntapAPI(mockCtrl)
	mockAPI.EXPECT().NetInterfaceGetDataLIFs(ctx, "nfs").AnyTimes().Return(upDataLIFs(dataLIF...), nil)

	err = ValidateNASDriver(ctx, mockAPI, config)

	assert.NoError(t, err)
}

func TestCheckVolumePoolSizeLimits(t *testing.T) {
	ctx := context.Background()
	requestedSize := uint64(1073741824) // 1Gi

	// Returns because LimitVolumePoolSize not specified.
	config := &drivers.OntapStorageDriverConfig{
		LimitVolumePoolSize: "",
	}
	shouldLimit, sizeLimit, err := CheckVolumePoolSizeLimits(ctx, requestedSize, config)
	assert.False(t, shouldLimit, "expected should limit to be false")
	assert.Zero(t, sizeLimit, "expected zero size limit")
	assert.Nil(t, err, "expected nil error")

	// Errors when LimitVolumePoolSize is not empty but invalid and cannot be parsed.
	config = &drivers.OntapStorageDriverConfig{
		LimitVolumePoolSize: "Gi",
	}
	shouldLimit, sizeLimit, err = CheckVolumePoolSizeLimits(ctx, requestedSize, config)
	assert.False(t, shouldLimit, "expected should limit to be false")
	assert.Zero(t, sizeLimit, "expected zero size limit")
	assert.NotNil(t, err, "expected non-nil error")

	// Errors when the requested volume is larger than LimitVolumePoolSize.
	requestedSize = uint64(2000000000)
	config = &drivers.OntapStorageDriverConfig{
		LimitVolumePoolSize: "1Gi",
	}
	shouldLimit, sizeLimit, err = CheckVolumePoolSizeLimits(ctx, requestedSize, config)
	assert.True(t, shouldLimit, "expected should limit to be true")
	assert.Equal(t, sizeLimit, uint64(1073741824), "expected size limit of 1Gi")
	assert.NotNil(t, err, "expected non-nil error")

	requestedSize = uint64(1000000000)
	config = &drivers.OntapStorageDriverConfig{
		LimitVolumePoolSize: "1Gi",
	}
	shouldLimit, sizeLimit, err = CheckVolumePoolSizeLimits(ctx, requestedSize, config)
	assert.True(t, shouldLimit, "expected should limit to be true")
	assert.Equal(t, sizeLimit, uint64(1073741824), "expected size limit of 1Gi")
	assert.Nil(t, err, "expected nil error")
}

func TestGetSnapshotReserve(t *testing.T) {
	// snapshot reserve is not passed
	snapshotPolicy := "fakePolicy"
	snapshotReserve := ""

	_, err := GetSnapshotReserve(snapshotPolicy, snapshotReserve)

	assert.NoError(t, err)
}

func TestGetSnapshotReserve_ExplicitlyPassed(t *testing.T) {
	// snapshot reserve is passed
	snapshotPolicy := "fakePolicy"
	snapshotReserve := "10"
	expected := 10

	got, err := GetSnapshotReserve(snapshotPolicy, snapshotReserve)

	assert.Equal(t, expected, got)
	assert.NoError(t, err)
}

func TestGetSnapshotReserve_PolicyNotSet(t *testing.T) {
	// snapshotPolicy is not set
	snapshotPolicy := ""
	snapshotReserve := ""
	expected := 0

	got, err := GetSnapshotReserve(snapshotPolicy, snapshotReserve)

	assert.Equal(t, expected, got)
	assert.NoError(t, err)
}

func TestValidateASAStoragePools(t *testing.T) {
	vserverAdminHost := ONTAPTEST_LOCALHOST
	vserverAggrName := ONTAPTEST_VSERVER_AGGR_NAME

	ctx := context.Background()
	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// Positive case: Test no pools
	storageDriver := newTestOntapASADriver(vserverAdminHost, "443", vserverAggrName, mockAPI)
	_ = PopulateASAConfigurationDefaults(ctx, &storageDriver.Config)
	virtualPools := map[string]storage.Pool{}
	storageDriver.virtualPools = virtualPools

	err := ValidateASAStoragePools(ctx, storageDriver.managedPool, virtualPools, storageDriver, 1)

	assert.NoError(t, err)

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// Negative case: Test NASType
	storageDriver = newTestOntapASADriver(vserverAdminHost, "443", vserverAggrName, mockAPI)
	_ = PopulateASAConfigurationDefaults(ctx, &storageDriver.Config)
	storageDriver.Config.NASType = "SMB"
	virtualPools = map[string]storage.Pool{}
	storageDriver.virtualPools = virtualPools

	err = ValidateASAStoragePools(ctx, storageDriver.managedPool, virtualPools, storageDriver, 1)

	assert.Error(t, err)

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// Negative case: Test AutoExportCIDRs
	storageDriver = newTestOntapASADriver(vserverAdminHost, "443", vserverAggrName, mockAPI)
	_ = PopulateASAConfigurationDefaults(ctx, &storageDriver.Config)
	storageDriver.Config.AutoExportCIDRs = []string{"10.10.10.10"}
	virtualPools = map[string]storage.Pool{}
	storageDriver.virtualPools = virtualPools

	err = ValidateASAStoragePools(ctx, storageDriver.managedPool, virtualPools, storageDriver, 1)

	assert.Error(t, err)

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// Negative case: Test no SANType
	storageDriver = newTestOntapASADriver(vserverAdminHost, "443", vserverAggrName, mockAPI)
	_ = PopulateASAConfigurationDefaults(ctx, &storageDriver.Config)
	storageDriver.Config.SANType = ""
	virtualPools = map[string]storage.Pool{}
	storageDriver.virtualPools = virtualPools

	err = ValidateASAStoragePools(ctx, storageDriver.managedPool, virtualPools, storageDriver, 1)

	assert.Error(t, err)

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// Positive case: Test one valid virtual pool
	storageDriver = newTestOntapASADriver(vserverAdminHost, "443", vserverAggrName, mockAPI)
	_ = PopulateASAConfigurationDefaults(ctx, &storageDriver.Config)
	virtualPools = map[string]storage.Pool{"test": getValidOntapASAPool()}
	storageDriver.virtualPools = virtualPools

	err = ValidateASAStoragePools(ctx, storageDriver.managedPool, virtualPools, storageDriver, 0)

	assert.NoError(t, err)

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// Positive case: Test one valid physical pool
	storageDriver = newTestOntapASADriver(vserverAdminHost, "443", vserverAggrName, mockAPI)
	_ = PopulateASAConfigurationDefaults(ctx, &storageDriver.Config)
	virtualPools = map[string]storage.Pool{}
	storageDriver.virtualPools = virtualPools

	err = ValidateASAStoragePools(ctx, storageDriver.managedPool, virtualPools, storageDriver, 0)

	assert.NoError(t, err)

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// Negative case: Test one valid virtual pool with invalid spaceReserve
	storageDriver = newTestOntapASADriver(vserverAdminHost, "443", vserverAggrName, mockAPI)
	_ = PopulateASAConfigurationDefaults(ctx, &storageDriver.Config)
	virtualPools = map[string]storage.Pool{"test": getValidOntapASAPool()}
	storageDriver.virtualPools = virtualPools
	storageDriver.virtualPools["test"].InternalAttributes()[SpaceReserve] = "invalidValue"

	err = ValidateASAStoragePools(ctx, storageDriver.managedPool, virtualPools, storageDriver, 0)

	assert.Error(t, err)

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// Negative case: Test one valid virtual pool with invalid snapshotReserve
	storageDriver = newTestOntapASADriver(vserverAdminHost, "443", vserverAggrName, mockAPI)
	_ = PopulateASAConfigurationDefaults(ctx, &storageDriver.Config)
	virtualPools = map[string]storage.Pool{"test": getValidOntapASAPool()}
	storageDriver.virtualPools = virtualPools
	storageDriver.virtualPools["test"].InternalAttributes()[SnapshotReserve] = "5"

	err = ValidateASAStoragePools(ctx, storageDriver.managedPool, virtualPools, storageDriver, 0)

	assert.Error(t, err)

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// Negative case: Test one valid virtual pool with invalid snapshotPolicy
	storageDriver = newTestOntapASADriver(vserverAdminHost, "443", vserverAggrName, mockAPI)
	_ = PopulateASAConfigurationDefaults(ctx, &storageDriver.Config)
	virtualPools = map[string]storage.Pool{"test": getValidOntapASAPool()}
	storageDriver.virtualPools = virtualPools
	storageDriver.virtualPools["test"].InternalAttributes()[SnapshotPolicy] = "daily"

	err = ValidateASAStoragePools(ctx, storageDriver.managedPool, virtualPools, storageDriver, 0)

	assert.Error(t, err)

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// Negative case: Test one valid virtual pool with invalid encryption
	storageDriver = newTestOntapASADriver(vserverAdminHost, "443", vserverAggrName, mockAPI)
	_ = PopulateASAConfigurationDefaults(ctx, &storageDriver.Config)
	virtualPools = map[string]storage.Pool{"test": getValidOntapASAPool()}
	storageDriver.virtualPools = virtualPools
	storageDriver.virtualPools["test"].InternalAttributes()[Encryption] = "asdf"

	err = ValidateASAStoragePools(ctx, storageDriver.managedPool, virtualPools, storageDriver, 0)

	assert.Error(t, err)

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// Negative case: Test one valid virtual pool with unsupported encryption
	storageDriver = newTestOntapASADriver(vserverAdminHost, "443", vserverAggrName, mockAPI)
	_ = PopulateASAConfigurationDefaults(ctx, &storageDriver.Config)
	virtualPools = map[string]storage.Pool{"test": getValidOntapASAPool()}
	storageDriver.virtualPools = virtualPools
	storageDriver.virtualPools["test"].InternalAttributes()[Encryption] = "false"

	err = ValidateASAStoragePools(ctx, storageDriver.managedPool, virtualPools, storageDriver, 0)

	assert.Error(t, err)

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// Negative case: Test one valid virtual pool with invalid snapshotDir
	storageDriver = newTestOntapASADriver(vserverAdminHost, "443", vserverAggrName, mockAPI)
	_ = PopulateASAConfigurationDefaults(ctx, &storageDriver.Config)
	virtualPools = map[string]storage.Pool{"test": getValidOntapASAPool()}
	storageDriver.virtualPools = virtualPools
	storageDriver.virtualPools["test"].InternalAttributes()[SnapshotDir] = "invalidValue"

	err = ValidateASAStoragePools(ctx, storageDriver.managedPool, virtualPools, storageDriver, 0)

	assert.Error(t, err)

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// Negative case: Test one valid virtual pool with invalid securityStyle
	storageDriver = newTestOntapASADriver(vserverAdminHost, "443", vserverAggrName, mockAPI)
	_ = PopulateASAConfigurationDefaults(ctx, &storageDriver.Config)
	virtualPools = map[string]storage.Pool{"test": getValidOntapASAPool()}
	storageDriver.virtualPools = virtualPools
	storageDriver.virtualPools["test"].InternalAttributes()[SecurityStyle] = "invalidValue"

	err = ValidateASAStoragePools(ctx, storageDriver.managedPool, virtualPools, storageDriver, 0)

	assert.Error(t, err)

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// Negative case: Test one valid virtual pool with invalid exportPolicy
	storageDriver = newTestOntapASADriver(vserverAdminHost, "443", vserverAggrName, mockAPI)
	_ = PopulateASAConfigurationDefaults(ctx, &storageDriver.Config)
	virtualPools = map[string]storage.Pool{"test": getValidOntapASAPool()}
	storageDriver.virtualPools = virtualPools
	storageDriver.virtualPools["test"].InternalAttributes()[ExportPolicy] = "invalidValue"

	err = ValidateASAStoragePools(ctx, storageDriver.managedPool, virtualPools, storageDriver, 0)

	assert.Error(t, err)

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// Negative case: Test one valid virtual pool with invalid unixPermissions
	storageDriver = newTestOntapASADriver(vserverAdminHost, "443", vserverAggrName, mockAPI)
	_ = PopulateASAConfigurationDefaults(ctx, &storageDriver.Config)
	virtualPools = map[string]storage.Pool{"test": getValidOntapASAPool()}
	storageDriver.virtualPools = virtualPools
	storageDriver.virtualPools["test"].InternalAttributes()[UnixPermissions] = "invalidValue"

	err = ValidateASAStoragePools(ctx, storageDriver.managedPool, virtualPools, storageDriver, 0)

	assert.Error(t, err)

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// Negative case: Test one valid virtual pool with invalid tieringPolicy
	storageDriver = newTestOntapASADriver(vserverAdminHost, "443", vserverAggrName, mockAPI)
	_ = PopulateASAConfigurationDefaults(ctx, &storageDriver.Config)
	virtualPools = map[string]storage.Pool{"test": getValidOntapASAPool()}
	storageDriver.virtualPools = virtualPools
	storageDriver.virtualPools["test"].InternalAttributes()[TieringPolicy] = "invalidValue"

	err = ValidateASAStoragePools(ctx, storageDriver.managedPool, virtualPools, storageDriver, 0)

	assert.Error(t, err)

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// Negative case: Test one valid virtual pool with 2 QoS policies
	storageDriver = newTestOntapASADriver(vserverAdminHost, "443", vserverAggrName, mockAPI)
	_ = PopulateASAConfigurationDefaults(ctx, &storageDriver.Config)
	virtualPools = map[string]storage.Pool{"test": getValidOntapASAPool()}
	storageDriver.virtualPools = virtualPools
	storageDriver.virtualPools["test"].InternalAttributes()[QosPolicy] = "policy1"
	storageDriver.virtualPools["test"].InternalAttributes()[AdaptiveQosPolicy] = "policy2"

	err = ValidateASAStoragePools(ctx, storageDriver.managedPool, virtualPools, storageDriver, 0)

	assert.Error(t, err)

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// Positive case: Test two valid virtual pools
	storageDriver = newTestOntapASADriver(vserverAdminHost, "443", vserverAggrName, mockAPI)
	_ = PopulateASAConfigurationDefaults(ctx, &storageDriver.Config)
	virtualPools = map[string]storage.Pool{"test": getValidOntapASAPool(), "test2": getValidOntapASAPool()}
	storageDriver.virtualPools = virtualPools

	err = ValidateASAStoragePools(ctx, storageDriver.managedPool, virtualPools, storageDriver, 0)

	assert.NoError(t, err)

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// Positive case: Test with valid media type set
	storageDriver = newTestOntapASADriver(vserverAdminHost, "443", vserverAggrName, mockAPI)
	_ = PopulateASAConfigurationDefaults(ctx, &storageDriver.Config)
	virtualPools = map[string]storage.Pool{"test": getValidOntapASAPool()}
	storageDriver.virtualPools = virtualPools
	storageDriver.virtualPools["test"].InternalAttributes()[Media] = sa.SSD

	err = ValidateASAStoragePools(ctx, storageDriver.managedPool, virtualPools, storageDriver, 0)

	assert.NoError(t, err)

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// Negative case: Test with invalid media type set
	storageDriver = newTestOntapASADriver(vserverAdminHost, "443", vserverAggrName, mockAPI)
	_ = PopulateASAConfigurationDefaults(ctx, &storageDriver.Config)
	virtualPools = map[string]storage.Pool{"test": getValidOntapASAPool()}
	storageDriver.virtualPools = virtualPools
	storageDriver.virtualPools["test"].InternalAttributes()[Media] = sa.HDD

	err = ValidateASAStoragePools(ctx, storageDriver.managedPool, virtualPools, storageDriver, 0)

	assert.NoError(t, err)

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// Negative case: Test with too-small size of the pool
	storageDriver = newTestOntapASADriver(vserverAdminHost, "443", vserverAggrName, mockAPI)
	_ = PopulateASAConfigurationDefaults(ctx, &storageDriver.Config)
	virtualPools = map[string]storage.Pool{"test": getValidOntapASAPool()}
	storageDriver.virtualPools = virtualPools
	storageDriver.virtualPools["test"].InternalAttributes()[Size] = "1000"

	err = ValidateASAStoragePools(ctx, storageDriver.managedPool, virtualPools, storageDriver, 0)

	assert.Error(t, err)

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// Negative case: Test with invalid size of the pool
	storageDriver = newTestOntapASADriver(vserverAdminHost, "443", vserverAggrName, mockAPI)
	_ = PopulateASAConfigurationDefaults(ctx, &storageDriver.Config)
	virtualPools = map[string]storage.Pool{"test": getValidOntapASAPool()}
	storageDriver.virtualPools = virtualPools
	storageDriver.virtualPools["test"].InternalAttributes()[Size] = "xyz"

	err = ValidateASAStoragePools(ctx, storageDriver.managedPool, virtualPools, storageDriver, 0)

	assert.Error(t, err)

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// Positive case: Volume name template valid
	storageDriver = newTestOntapASADriver(vserverAdminHost, "443", vserverAggrName, mockAPI)
	_ = PopulateASAConfigurationDefaults(ctx, &storageDriver.Config)
	virtualPools = map[string]storage.Pool{"test": getValidOntapASAPool()}
	storageDriver.virtualPools = virtualPools
	storageDriver.virtualPools["test"].InternalAttributes()[NameTemplate] = "pool_{{.labels.Cluster}}_{{.volume.Namespace}}_.volume.RequestName}}"

	err = ValidateASAStoragePools(ctx, storageDriver.managedPool, virtualPools, storageDriver, 0)

	assert.NoError(t, err, "template is invalid, expected no error")

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// Negative case: Volume name template invalid
	storageDriver = newTestOntapASADriver(vserverAdminHost, "443", vserverAggrName, mockAPI)
	_ = PopulateASAConfigurationDefaults(ctx, &storageDriver.Config)
	virtualPools = map[string]storage.Pool{"test": getValidOntapASAPool()}
	storageDriver.virtualPools = virtualPools
	storageDriver.virtualPools["test"].InternalAttributes()[NameTemplate] = "pool_{{.labels.Cluster}}_{{.volume.Namespace}_.volume.RequestName}}"

	err = ValidateASAStoragePools(ctx, storageDriver.managedPool, virtualPools, storageDriver, 0)

	assert.Error(t, err, "template is valid, expected an error")

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// Negative case: Test one valid virtual pool with invalid label
	storageDriver = newTestOntapASADriver(vserverAdminHost, "443", vserverAggrName, mockAPI)
	_ = PopulateASAConfigurationDefaults(ctx, &storageDriver.Config)
	virtualPools = map[string]storage.Pool{"test": getValidOntapASAPool()}
	storageDriver.virtualPools = virtualPools
	storageDriver.virtualPools["test"].Attributes()[sa.Labels] = sa.NewStringOffer("asdf")

	err = ValidateASAStoragePools(ctx, storageDriver.managedPool, virtualPools, storageDriver, 1)

	assert.Error(t, err)

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// Negative case: Test one valid virtual pool with invalid label template
	storageDriver = newTestOntapASADriver(vserverAdminHost, "443", vserverAggrName, mockAPI)
	_ = PopulateASAConfigurationDefaults(ctx, &storageDriver.Config)
	virtualPools = map[string]storage.Pool{"test": getValidOntapASAPool()}
	storageDriver.virtualPools = virtualPools
	storageDriver.virtualPools["test"].Attributes()[sa.Labels] = sa.NewLabelOffer(
		map[string]string{"asdf": "pool_{{.labels.Cluster}}_{{.volume.Namespace}_.volume.RequestName}}"})

	err = ValidateASAStoragePools(ctx, storageDriver.managedPool, virtualPools, storageDriver, 1)

	assert.Error(t, err)

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// Positive case: Test one valid virtual pool with valid label template
	storageDriver = newTestOntapASADriver(vserverAdminHost, "443", vserverAggrName, mockAPI)
	_ = PopulateASAConfigurationDefaults(ctx, &storageDriver.Config)
	virtualPools = map[string]storage.Pool{"test": getValidOntapASAPool()}
	storageDriver.virtualPools = virtualPools
	storageDriver.virtualPools["test"].Attributes()[sa.Labels] = sa.NewLabelOffer(
		map[string]string{"asdf": "pool_{{.labels.Cluster}}_{{.volume.Namespace}}_.volume.RequestName}}"})

	err = ValidateASAStoragePools(ctx, storageDriver.managedPool, virtualPools, storageDriver, 0)

	assert.NoError(t, err)

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// Negative case: Test one valid virtual pool with invalid label
	storageDriver = newTestOntapASADriver(vserverAdminHost, "443", vserverAggrName, mockAPI)
	_ = PopulateASAConfigurationDefaults(ctx, &storageDriver.Config)
	virtualPools = map[string]storage.Pool{"test": getValidOntapASAPool()}
	storageDriver.virtualPools = virtualPools
	storageDriver.virtualPools["test"].Attributes()[sa.Labels] = sa.NewLabelOffer(map[string]string{"key": "value"})

	err = ValidateASAStoragePools(ctx, storageDriver.managedPool, virtualPools, storageDriver, 1)

	assert.Error(t, err)

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// Negative case: Test one valid virtual pool with empty splitOnClone
	storageDriver = newTestOntapASADriver(vserverAdminHost, "443", vserverAggrName, mockAPI)
	_ = PopulateASAConfigurationDefaults(ctx, &storageDriver.Config)
	virtualPools = map[string]storage.Pool{"test": getValidOntapASAPool()}
	storageDriver.virtualPools = virtualPools
	storageDriver.virtualPools["test"].InternalAttributes()[SplitOnClone] = ""

	err = ValidateASAStoragePools(ctx, storageDriver.managedPool, virtualPools, storageDriver, 0)

	assert.Error(t, err)

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// Negative case: Test one valid virtual pool with invalid splitOnClone
	storageDriver = newTestOntapASADriver(vserverAdminHost, "443", vserverAggrName, mockAPI)
	_ = PopulateASAConfigurationDefaults(ctx, &storageDriver.Config)
	virtualPools = map[string]storage.Pool{"test": getValidOntapASAPool()}
	storageDriver.virtualPools = virtualPools
	storageDriver.virtualPools["test"].InternalAttributes()[SplitOnClone] = "asdf"

	err = ValidateASAStoragePools(ctx, storageDriver.managedPool, virtualPools, storageDriver, 0)

	assert.Error(t, err)

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// Negative case: Test one valid virtual pool with invalid luksEncryption
	storageDriver = newTestOntapASADriver(vserverAdminHost, "443", vserverAggrName, mockAPI)
	_ = PopulateASAConfigurationDefaults(ctx, &storageDriver.Config)
	virtualPools = map[string]storage.Pool{"test": getValidOntapASAPool()}
	storageDriver.virtualPools = virtualPools
	storageDriver.virtualPools["test"].InternalAttributes()[LUKSEncryption] = "asdf"

	err = ValidateASAStoragePools(ctx, storageDriver.managedPool, virtualPools, storageDriver, 0)

	assert.Error(t, err)

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// Negative case: Test one valid virtual pool with unsupported luksEncryption
	storageDriver = newTestOntapASADriver(vserverAdminHost, "443", vserverAggrName, mockAPI)
	_ = PopulateASAConfigurationDefaults(ctx, &storageDriver.Config)
	virtualPools = map[string]storage.Pool{"test": getValidOntapASAPool()}
	storageDriver.virtualPools = virtualPools
	storageDriver.virtualPools["test"].InternalAttributes()[LUKSEncryption] = "true"

	err = ValidateASAStoragePools(ctx, storageDriver.managedPool, virtualPools, storageDriver, 0)

	assert.Error(t, err)

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// Negative case: Test one valid virtual pool with empty spaceAllocation
	storageDriver = newTestOntapASADriver(vserverAdminHost, "443", vserverAggrName, mockAPI)
	_ = PopulateASAConfigurationDefaults(ctx, &storageDriver.Config)
	virtualPools = map[string]storage.Pool{"test": getValidOntapASAPool()}
	storageDriver.virtualPools = virtualPools
	storageDriver.virtualPools["test"].InternalAttributes()[SpaceAllocation] = ""

	err = ValidateASAStoragePools(ctx, storageDriver.managedPool, virtualPools, storageDriver, 0)

	assert.Error(t, err)

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// Negative case: Test one valid virtual pool with invalid spaceAllocation
	storageDriver = newTestOntapASADriver(vserverAdminHost, "443", vserverAggrName, mockAPI)
	_ = PopulateASAConfigurationDefaults(ctx, &storageDriver.Config)
	virtualPools = map[string]storage.Pool{"test": getValidOntapASAPool()}
	storageDriver.virtualPools = virtualPools
	storageDriver.virtualPools["test"].InternalAttributes()[SpaceAllocation] = "asdf"

	err = ValidateASAStoragePools(ctx, storageDriver.managedPool, virtualPools, storageDriver, 0)

	assert.Error(t, err)

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// Negative case: Test one valid virtual pool with unsupported spaceAllocation
	storageDriver = newTestOntapASADriver(vserverAdminHost, "443", vserverAggrName, mockAPI)
	_ = PopulateASAConfigurationDefaults(ctx, &storageDriver.Config)
	virtualPools = map[string]storage.Pool{"test": getValidOntapASAPool()}
	storageDriver.virtualPools = virtualPools
	storageDriver.virtualPools["test"].InternalAttributes()[SpaceAllocation] = "false"

	err = ValidateASAStoragePools(ctx, storageDriver.managedPool, virtualPools, storageDriver, 0)

	assert.Error(t, err)

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// Negative case: Test with empty value for FileSystemType
	storageDriver = newTestOntapASADriver(vserverAdminHost, "443", vserverAggrName, mockAPI)
	_ = PopulateASAConfigurationDefaults(ctx, &storageDriver.Config)
	virtualPools = map[string]storage.Pool{"test": getValidOntapASAPool()}
	storageDriver.virtualPools = virtualPools
	storageDriver.virtualPools["test"].InternalAttributes()[FileSystemType] = ""

	err = ValidateASAStoragePools(ctx, storageDriver.managedPool, virtualPools, storageDriver, 0)

	assert.Error(t, err)

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// Negative case: Test with invalid value for FileSystemType
	storageDriver = newTestOntapASADriver(vserverAdminHost, "443", vserverAggrName, mockAPI)
	_ = PopulateASAConfigurationDefaults(ctx, &storageDriver.Config)
	virtualPools = map[string]storage.Pool{"test": getValidOntapASAPool()}
	storageDriver.virtualPools = virtualPools
	storageDriver.virtualPools["test"].InternalAttributes()[FileSystemType] = "fake"

	err = ValidateASAStoragePools(ctx, storageDriver.managedPool, virtualPools, storageDriver, 0)

	assert.Error(t, err)

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// Negative case: Test with invalid value for formatOptions
	storageDriver = newTestOntapASADriver(vserverAdminHost, "443", vserverAggrName, mockAPI)
	_ = PopulateASAConfigurationDefaults(ctx, &storageDriver.Config)
	virtualPools = map[string]storage.Pool{"test": getValidOntapASAPool()}
	storageDriver.virtualPools = virtualPools
	storageDriver.virtualPools["test"].InternalAttributes()[FormatOptions] = "  "

	err = ValidateASAStoragePools(ctx, storageDriver.managedPool, virtualPools, storageDriver, 0)

	assert.Error(t, err)

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// Negative case: Test with invalid value for skipRecoveryQueue
	storageDriver = newTestOntapASADriver(vserverAdminHost, "443", vserverAggrName, mockAPI)
	_ = PopulateASAConfigurationDefaults(ctx, &storageDriver.Config)
	virtualPools = map[string]storage.Pool{"test": getValidOntapASAPool()}
	storageDriver.virtualPools = virtualPools
	storageDriver.virtualPools["test"].InternalAttributes()[SkipRecoveryQueue] = "invalid"

	err = ValidateASAStoragePools(ctx, storageDriver.managedPool, virtualPools, storageDriver, 0)

	assert.Error(t, err)

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// Negative case: Test with nil managed pool
	storageDriver = newTestOntapASADriver(vserverAdminHost, "443", vserverAggrName, mockAPI)
	_ = PopulateASAConfigurationDefaults(ctx, &storageDriver.Config)
	storageDriver.managedPool = nil
	virtualPools = map[string]storage.Pool{"test": getValidOntapASAPool()}
	storageDriver.virtualPools = virtualPools
	storageDriver.virtualPools["test"].InternalAttributes()[SkipRecoveryQueue] = "invalid"

	err = ValidateASAStoragePools(ctx, storageDriver.managedPool, virtualPools, storageDriver, 0)

	assert.Error(t, err)
}

func TestGetStorageBackendSpecsCommon_AllAggregates(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)
	mockAPI.EXPECT().IsDisaggregated().Return(false).AnyTimes()

	// Test1: Physical pools provided
	backend := storage.NewTestStorageBackend()
	backend.SetName("dummybackend")
	backend.SetOnline(true)
	backend.ClearStoragePools()

	managedPool := getManagedPool(backend)

	pool1 := storage.NewStoragePool(nil, "dummyPool1")
	pool1.Attributes()[sa.BackendType] = sa.NewStringOffer("dummyBackend")
	pool1.Attributes()[sa.Snapshots] = sa.NewBoolOffer(true)
	pool1.Attributes()[sa.Clones] = sa.NewBoolOffer(true)
	pool1.Attributes()[sa.Encryption] = sa.NewBoolOffer(false)
	pool1.Attributes()[sa.Replication] = sa.NewBoolOffer(false)
	pool1.InternalAttributes()[Aggregates] = AllAggregates

	pool2 := storage.NewStoragePool(nil, "dummyPool2")
	pool2.Attributes()[sa.BackendType] = sa.NewStringOffer("dummyBackend")
	pool2.Attributes()[sa.Snapshots] = sa.NewBoolOffer(true)
	pool2.Attributes()[sa.Clones] = sa.NewBoolOffer(true)
	pool2.Attributes()[sa.Encryption] = sa.NewBoolOffer(false)
	pool2.Attributes()[sa.Replication] = sa.NewBoolOffer(false)
	pool2.InternalAttributes()[Aggregates] = AllAggregates

	physicalPools := map[string]storage.Pool{"dummyPool1": pool1, "dummyPool2": pool2}
	virtualPools := map[string]storage.Pool{}

	err := getStorageBackendSpecsCommon(backend, mockAPI, managedPool, physicalPools, virtualPools, "dummybackend")

	assert.NoError(t, err)
	assert.NotNil(t, pool1.Backend())
	assert.NotNil(t, pool2.Backend())
	_, ok := backend.StoragePools().Load("dummyPool1")
	assert.True(t, ok)
	_, ok = backend.StoragePools().Load("dummyPool2")
	assert.True(t, ok)
}

func TestGetStorageBackendSpecsCommon(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)
	mockAPI.EXPECT().IsDisaggregated().Return(false).AnyTimes()

	// Test1: Physical pools provided
	backend := storage.NewTestStorageBackend()
	backend.SetName("dummybackend")
	backend.SetOnline(true)
	backend.ClearStoragePools()

	managedPool := getManagedPool(backend)

	pool1 := storage.NewStoragePool(nil, "dummyPool1")
	pool1.Attributes()[sa.BackendType] = sa.NewStringOffer("dummyBackend")
	pool1.Attributes()[sa.Snapshots] = sa.NewBoolOffer(true)
	pool1.Attributes()[sa.Clones] = sa.NewBoolOffer(true)
	pool1.Attributes()[sa.Encryption] = sa.NewBoolOffer(false)
	pool1.Attributes()[sa.Replication] = sa.NewBoolOffer(false)
	pool1.InternalAttributes()[Aggregates] = "dummyPool1"

	pool2 := storage.NewStoragePool(nil, "dummyPool2")
	pool2.Attributes()[sa.BackendType] = sa.NewStringOffer("dummyBackend")
	pool2.Attributes()[sa.Snapshots] = sa.NewBoolOffer(true)
	pool2.Attributes()[sa.Clones] = sa.NewBoolOffer(true)
	pool2.Attributes()[sa.Encryption] = sa.NewBoolOffer(false)
	pool2.Attributes()[sa.Replication] = sa.NewBoolOffer(false)
	pool2.InternalAttributes()[Aggregates] = "dummyPool1"

	physicalPools := map[string]storage.Pool{"dummyPool1": pool1, "dummyPool2": pool2}
	virtualPools := map[string]storage.Pool{}

	err := getStorageBackendSpecsCommon(backend, mockAPI, managedPool, physicalPools, virtualPools, "dummybackend")

	assert.NoError(t, err)
	assert.NotNil(t, pool1.Backend())
	assert.NotNil(t, pool2.Backend())
	_, ok := backend.StoragePools().Load("dummyPool1")
	assert.True(t, ok)
	_, ok = backend.StoragePools().Load("dummyPool2")
	assert.False(t, ok)

	// Test2: Virtual pools provided
	pool1.SetBackend(nil)
	pool2.SetBackend(nil)
	backend.ClearStoragePools()

	physicalPools = map[string]storage.Pool{"dummyPool1": pool1, "dummyPool2": pool2}
	vPool1 := storage.NewStoragePool(nil, "vPool1")
	vPool2 := storage.NewStoragePool(nil, "vPool2")
	virtualPools = map[string]storage.Pool{"vPool1": vPool1, "vPool2": vPool2}

	err = getStorageBackendSpecsCommon(backend, mockAPI, managedPool, physicalPools, virtualPools, "dummybackend")

	assert.NoError(t, err)
	assert.NotNil(t, pool1.Backend())
	assert.NotNil(t, pool2.Backend())
	assert.NotNil(t, vPool1.Backend())
	assert.NotNil(t, vPool1.Backend())

	_, ok = backend.StoragePools().Load("dummyPool1")
	assert.False(t, ok)
	_, ok = backend.StoragePools().Load("dummyPool2")
	assert.False(t, ok)
	_, ok = backend.StoragePools().Load("vPool1")
	assert.True(t, ok)
	_, ok = backend.StoragePools().Load("vPool1")
	assert.True(t, ok)
}

func TestGetStorageBackendSpecsCommon_BalancedPlacement(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)

	backend := storage.NewTestStorageBackend()
	backend.SetName("dummybackend")
	backend.SetOnline(true)
	backend.ClearStoragePools()

	managedPool := getManagedPool(backend)
	managedPool.InternalAttributes()[BalancedPlacement] = "true"

	pool1 := storage.NewStoragePool(nil, "dummyPool1")
	pool1.Attributes()[sa.BackendType] = sa.NewStringOffer("dummyBackend")
	pool1.InternalAttributes()[Aggregates] = AllAggregates

	physicalPools := map[string]storage.Pool{"dummyPool1": pool1}
	virtualPools := map[string]storage.Pool{}

	err := getStorageBackendSpecsCommon(backend, mockAPI, managedPool, physicalPools, virtualPools, "dummybackend")

	assert.NoError(t, err)
	// Only managed pool should be added
	_, ok := backend.StoragePools().Load(managedStoragePoolName)
	assert.True(t, ok)
	_, ok = backend.StoragePools().Load("dummyPool1")
	assert.False(t, ok)
}

func TestGetStorageBackendSpecsCommon_Disaggregated(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)
	mockAPI.EXPECT().IsDisaggregated().Return(true).AnyTimes()

	backend := storage.NewTestStorageBackend()
	backend.SetName("dummybackend")
	backend.SetOnline(true)
	backend.ClearStoragePools()

	managedPool := getManagedPool(backend)

	pool1 := storage.NewStoragePool(nil, "dummyPool1")
	pool1.Attributes()[sa.BackendType] = sa.NewStringOffer("dummyBackend")
	pool1.InternalAttributes()[Aggregates] = AllAggregates

	physicalPools := map[string]storage.Pool{"dummyPool1": pool1}
	virtualPools := map[string]storage.Pool{}

	err := getStorageBackendSpecsCommon(backend, mockAPI, managedPool, physicalPools, virtualPools, "dummybackend")

	assert.NoError(t, err)
	// Only managed pool should be added for disaggregated
	_, ok := backend.StoragePools().Load(managedStoragePoolName)
	assert.True(t, ok)
	_, ok = backend.StoragePools().Load("dummyPool1")
	assert.False(t, ok)
}

func TestGetStorageBackendSpecsCommon_NoMatchingPools(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)
	mockAPI.EXPECT().IsDisaggregated().Return(false).AnyTimes()

	backend := storage.NewTestStorageBackend()
	backend.SetName("dummybackend")
	backend.SetOnline(true)
	backend.ClearStoragePools()

	managedPool := getManagedPool(backend)

	pool1 := storage.NewStoragePool(nil, "dummyPool1")
	pool1.Attributes()[sa.BackendType] = sa.NewStringOffer("dummyBackend")
	pool1.InternalAttributes()[Aggregates] = "nonexistentAggr"

	physicalPools := map[string]storage.Pool{"dummyPool1": pool1}
	virtualPools := map[string]storage.Pool{}

	err := getStorageBackendSpecsCommon(backend, mockAPI, managedPool, physicalPools, virtualPools, "dummybackend")

	assert.Error(t, err)
	assert.Contains(t, err.Error(), "no available pools")
}

func TestCloneFlexvol(t *testing.T) {
	type parameters struct {
		configureOntapAPI         func(ontapAPI *mockapi.MockOntapAPI)
		cloneVolumeConfig         storage.VolumeConfig
		storageDriverConfig       drivers.OntapStorageDriverConfig
		split                     bool
		expectError               bool
		validateCloneVolumeConfig func(t *testing.T, cloneVolumeConfig storage.VolumeConfig)
	}

	const internalName = "dummy"
	const cloneSourceVolumeInternal = "fakeSource"
	const cloneSourceSnapshotInternal = "fakeSnap"
	const label = "fakeLabel"

	qosPolicyGroup := api.QosPolicyGroup{
		Name: "fakePolicyGroup",
		Kind: api.QosPolicyGroupKind,
	}
	storageDriverConfig := drivers.OntapStorageDriverConfig{
		CommonStorageDriverConfig: &drivers.CommonStorageDriverConfig{
			DebugTraceFlags:   map[string]bool{"method": true},
			StorageDriverName: tridentconfig.OntapNASStorageDriverName,
		},
	}
	storageDriverConfigNVMe := drivers.OntapStorageDriverConfig{
		CommonStorageDriverConfig: &drivers.CommonStorageDriverConfig{
			DebugTraceFlags:   map[string]bool{"method": true},
			StorageDriverName: tridentconfig.OntapNASStorageDriverName,
		},
		SANType: sa.NVMe,
	}

	cloneVolumeConfig := storage.VolumeConfig{
		InternalName:                internalName,
		CloneSourceVolumeInternal:   cloneSourceVolumeInternal,
		CloneSourceSnapshotInternal: cloneSourceSnapshotInternal,
	}
	cloneVolumeConfigNoSnapshot := storage.VolumeConfig{
		InternalName:                internalName,
		CloneSourceVolumeInternal:   cloneSourceVolumeInternal,
		CloneSourceSnapshotInternal: "",
	}
	ctx := context.Background()

	threshold := 80
	sanAutosizeConfig := func(maximumSizePercent string) drivers.OntapStorageDriverConfig {
		return drivers.OntapStorageDriverConfig{
			CommonStorageDriverConfig: &drivers.CommonStorageDriverConfig{
				DebugTraceFlags:   map[string]bool{"method": true},
				StorageDriverName: tridentconfig.OntapSANStorageDriverName,
			},
			OntapAutosizePolicy: &drivers.OntapAutosizeConfig{
				Mode:                 api.VolumeAutosizeModeGrow,
				GrowThresholdPercent: &threshold,
				MaximumSize:          maximumSizePercent,
			},
		}
	}
	cloneAutosize := api.VolumeAutosizePolicy{
		Mode:                 api.VolumeAutosizeModeGrow,
		GrowThresholdPercent: threshold,
		MaximumSizeBytes:     1200,
	}
	expectCloneFromNewSnapshotUpToAutosize := func(mockAPI *mockapi.MockOntapAPI) {
		mockAPI.EXPECT().VolumeExists(ctx, internalName).Return(false, nil)
		mockAPI.EXPECT().VolumeSnapshotCreate(ctx, gomock.Any(), cloneSourceVolumeInternal).Return(nil)
		mockAPI.EXPECT().VolumeCloneCreate(
			ctx, internalName, cloneSourceVolumeInternal, gomock.Any(), false,
		).Return(nil)
		mockAPI.EXPECT().VolumeWaitForStates(ctx, internalName, gomock.Any(), gomock.Any(),
			maxFlexvolCloneWait).Return("online", nil)
		mockAPI.EXPECT().VolumeSetComment(ctx, internalName, internalName, "", label).Return(nil)
		mockAPI.EXPECT().VolumeSetQosPolicyGroupName(ctx, internalName, qosPolicyGroup).Return(nil)
		mockAPI.EXPECT().VolumeInfo(gomock.Any(), internalName).Return(
			&api.Volume{Name: internalName, Size: "1000", UUID: "clone-uuid"}, nil)
	}
	expectCloneAndSnapshotCleanup := func(mockAPI *mockapi.MockOntapAPI) {
		mockAPI.EXPECT().VolumeDestroy(gomock.Any(), internalName, true, true).Return(nil)
		mockAPI.EXPECT().VolumeSnapshotDelete(gomock.Any(), gomock.Any(), cloneSourceVolumeInternal).Return(nil)
	}

	tests := map[string]parameters{
		"Autosize is applied before the split and recorded on the clone": {
			configureOntapAPI: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeExists(ctx, internalName).Return(false, nil)
				mockAPI.EXPECT().VolumeCloneCreate(
					ctx, internalName, cloneSourceVolumeInternal, cloneSourceSnapshotInternal, false,
				).Return(nil)
				mockAPI.EXPECT().VolumeWaitForStates(ctx, internalName, gomock.Any(), gomock.Any(),
					maxFlexvolCloneWait).Return("online", nil)
				mockAPI.EXPECT().VolumeSetComment(ctx, internalName, internalName, "", label).Return(nil)
				mockAPI.EXPECT().VolumeSetQosPolicyGroupName(ctx, internalName, qosPolicyGroup).Return(nil)
				mockAPI.EXPECT().VolumeInfo(gomock.Any(), internalName).Return(
					&api.Volume{Name: internalName, Size: "1000", UUID: "clone-uuid"}, nil)
				gomock.InOrder(
					mockAPI.EXPECT().VolumeSetAutosizePolicy(ctx, internalName, "clone-uuid", cloneAutosize).Return(nil),
					mockAPI.EXPECT().VolumeCloneSplitStart(ctx, internalName).Return(nil),
				)
			},
			cloneVolumeConfig:   cloneVolumeConfig,
			storageDriverConfig: sanAutosizeConfig("20%"),
			split:               true,
			validateCloneVolumeConfig: func(t *testing.T, cloneVolumeConfig storage.VolumeConfig) {
				assert.Equal(t, api.VolumeAutosizeModeGrow, cloneVolumeConfig.OntapAutosizeMode)
				assert.Equal(t, strconv.Itoa(threshold), cloneVolumeConfig.OntapAutosizeGrowThresholdPercent)
				assert.Equal(t, "20%", cloneVolumeConfig.OntapAutosizeMaximumSize)
				assert.Equal(t, "clone-uuid", cloneVolumeConfig.BackendVolumeID)
			},
		},
		"Autosize resolve failure cleans up clone and created snapshot without splitting": {
			configureOntapAPI: func(mockAPI *mockapi.MockOntapAPI) {
				expectCloneFromNewSnapshotUpToAutosize(mockAPI)
				expectCloneAndSnapshotCleanup(mockAPI)
			},
			cloneVolumeConfig:   cloneVolumeConfigNoSnapshot,
			storageDriverConfig: sanAutosizeConfig("500"),
			split:               true,
			expectError:         true,
		},
		"Autosize apply failure cleans up clone and created snapshot without splitting": {
			configureOntapAPI: func(mockAPI *mockapi.MockOntapAPI) {
				expectCloneFromNewSnapshotUpToAutosize(mockAPI)
				mockAPI.EXPECT().VolumeSetAutosizePolicy(ctx, internalName, "clone-uuid", cloneAutosize).
					Return(errors.New("autosize modify failed"))
				expectCloneAndSnapshotCleanup(mockAPI)
			},
			cloneVolumeConfig:   cloneVolumeConfigNoSnapshot,
			storageDriverConfig: sanAutosizeConfig("20%"),
			split:               true,
			expectError:         true,
		},
		"Existing clone records the backend autosize policy": {
			configureOntapAPI: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeExists(ctx, internalName).Return(true, nil)
			},
			cloneVolumeConfig: storage.VolumeConfig{
				InternalName:                      internalName,
				CloneSourceVolumeInternal:         cloneSourceVolumeInternal,
				CloneSourceSnapshotInternal:       cloneSourceSnapshotInternal,
				OntapAutosizeMode:                 api.VolumeAutosizeModeOff,
				OntapAutosizeGrowThresholdPercent: "50",
				OntapAutosizeMaximumSize:          "500Gi",
			},
			storageDriverConfig: sanAutosizeConfig("20%"),
			split:               false,
			expectError:         true,
			validateCloneVolumeConfig: func(t *testing.T, cloneVolumeConfig storage.VolumeConfig) {
				assert.Equal(t, api.VolumeAutosizeModeGrow, cloneVolumeConfig.OntapAutosizeMode)
				assert.Equal(t, strconv.Itoa(threshold), cloneVolumeConfig.OntapAutosizeGrowThresholdPercent)
				assert.Equal(t, "20%", cloneVolumeConfig.OntapAutosizeMaximumSize)
			},
		},
		"Autosize record inherited from the source is cleared": {
			configureOntapAPI: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeExists(ctx, internalName).Return(true, nil)
			},
			cloneVolumeConfig: storage.VolumeConfig{
				InternalName:                      internalName,
				CloneSourceVolumeInternal:         cloneSourceVolumeInternal,
				CloneSourceSnapshotInternal:       cloneSourceSnapshotInternal,
				OntapAutosizeMode:                 api.VolumeAutosizeModeGrow,
				OntapAutosizeGrowThresholdPercent: "80",
				OntapAutosizeMaximumSize:          "500Gi",
			},
			storageDriverConfig: storageDriverConfig,
			split:               false,
			expectError:         true,
			validateCloneVolumeConfig: func(t *testing.T, cloneVolumeConfig storage.VolumeConfig) {
				assert.Empty(t, cloneVolumeConfig.OntapAutosizeMode)
				assert.Empty(t, cloneVolumeConfig.OntapAutosizeGrowThresholdPercent)
				assert.Empty(t, cloneVolumeConfig.OntapAutosizeMaximumSize)
			},
		},
		"Error case: volumeExists returns error": {
			configureOntapAPI: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeExists(ctx, internalName).Return(false, errors.New("volumeExists returned error"))
			},
			cloneVolumeConfig:   cloneVolumeConfig,
			storageDriverConfig: storageDriverConfig,
			split:               false,
			expectError:         true,
		},
		"Error case: volume already exists": {
			configureOntapAPI: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeExists(ctx, internalName).Return(true, nil)
			},
			cloneVolumeConfig:   cloneVolumeConfig,
			storageDriverConfig: storageDriverConfig,
			split:               false,
			expectError:         true,
		},
		"Backend volume ID inherited from the source is cleared": {
			configureOntapAPI: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeExists(ctx, internalName).Return(true, nil)
			},
			cloneVolumeConfig: storage.VolumeConfig{
				InternalName:                internalName,
				CloneSourceVolumeInternal:   cloneSourceVolumeInternal,
				CloneSourceSnapshotInternal: cloneSourceSnapshotInternal,
				BackendVolumeID:             "d0f1f979-2f7b-4a5b-9a7a-1c2b3c4d5e6f",
			},
			storageDriverConfig: storageDriverConfig,
			split:               false,
			expectError:         true,
			validateCloneVolumeConfig: func(t *testing.T, cloneVolumeConfig storage.VolumeConfig) {
				assert.Empty(t, cloneVolumeConfig.BackendVolumeID)
			},
		},
		"Snapshot cleanup on vol create error": {
			configureOntapAPI: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeExists(ctx, internalName).Return(false, nil)
				mockAPI.EXPECT().VolumeSnapshotCreate(ctx, gomock.Cond(func(x any) bool {
					s, ok := x.(string)
					return ok && regexp.MustCompile(`^\d{8}T\d{6}Z[a-z0-9]{6}$`).MatchString(s)
				}), "fakeSource").Return(nil)
				mockAPI.EXPECT().VolumeCloneCreate(
					ctx, internalName, cloneSourceVolumeInternal, gomock.Any(), false,
				).Return(fmt.Errorf("error creating clone"))
				mockAPI.EXPECT().VolumeSnapshotDelete(gomock.Any(), gomock.Any(), "fakeSource").Return(nil)
			},
			cloneVolumeConfig: storage.VolumeConfig{
				InternalName:              internalName,
				CloneSourceVolumeInternal: cloneSourceVolumeInternal,
			},
			storageDriverConfig: storageDriverConfig,
			split:               false,
			expectError:         true,
		},
		"No specific snapshot was requested": {
			configureOntapAPI: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeExists(ctx, internalName).Return(false, nil)
				mockAPI.EXPECT().VolumeSnapshotCreate(ctx, gomock.Cond(func(x any) bool {
					s, ok := x.(string)
					return ok && regexp.MustCompile(`^\d{8}T\d{6}Z[a-z0-9]{6}$`).MatchString(s)
				}), "fakeSource").Return(errors.New("VolumeSnapshotCreate returned error"))
			},
			cloneVolumeConfig:   cloneVolumeConfigNoSnapshot,
			storageDriverConfig: storageDriverConfig,
			split:               false,
			expectError:         true,
			validateCloneVolumeConfig: func(t *testing.T, cloneVolumeConfig storage.VolumeConfig) {
				assert.Empty(t, cloneVolumeConfig.CloneSourceSnapshotInternal)
				assert.Empty(t, cloneVolumeConfig.CloneSourceSnapshot)
			},
		},
		"Creating clone returns error": {
			configureOntapAPI: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeExists(ctx, internalName).Return(false, nil)
				mockAPI.EXPECT().VolumeCloneCreate(
					ctx, internalName, cloneSourceVolumeInternal, cloneSourceSnapshotInternal, false,
				).Return(errors.New("error creating clone"))
			},
			cloneVolumeConfig:   cloneVolumeConfig,
			storageDriverConfig: storageDriverConfig,
			split:               false,
			expectError:         true,
		},
		"NVMe clone creation returns error": {
			configureOntapAPI: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeExists(ctx, internalName).Return(false, nil)
				mockAPI.EXPECT().VolumeCloneCreate(
					ctx, internalName, cloneSourceVolumeInternal, cloneSourceSnapshotInternal, false,
				).Return(nil)
				mockAPI.EXPECT().VolumeWaitForStates(ctx, internalName, gomock.Any(), gomock.Any(),
					maxFlexvolCloneWait).Return("", errors.New("error waiting for NVMe clone"))
				mockAPI.EXPECT().VolumeDestroy(gomock.Any(), "dummy", true, true).Return(nil)
			},
			cloneVolumeConfig:   cloneVolumeConfig,
			storageDriverConfig: storageDriverConfigNVMe,
			split:               false,
			expectError:         true,
		},
		"VolumeSetComment returns error": {
			configureOntapAPI: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeExists(ctx, internalName).Return(false, nil)
				mockAPI.EXPECT().VolumeCloneCreate(
					ctx, internalName, cloneSourceVolumeInternal, cloneSourceSnapshotInternal, false,
				).Return(nil)
				mockAPI.EXPECT().VolumeSetComment(ctx, internalName, internalName, "", label).Return(errors.New("error creating clone"))
				mockAPI.EXPECT().VolumeWaitForStates(ctx, internalName, gomock.Any(), gomock.Any(),
					maxFlexvolCloneWait).Return("online", nil)
				mockAPI.EXPECT().VolumeDestroy(gomock.Any(), "dummy", true, true).Return(nil)
			},
			cloneVolumeConfig:   cloneVolumeConfig,
			storageDriverConfig: storageDriverConfig,
			split:               false,
			expectError:         true,
		},
		"VolumeMount returns error": {
			configureOntapAPI: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeExists(ctx, internalName).Return(false, nil)
				mockAPI.EXPECT().VolumeCloneCreate(
					ctx, internalName, cloneSourceVolumeInternal, cloneSourceSnapshotInternal, false,
				).Return(nil)
				mockAPI.EXPECT().VolumeWaitForStates(ctx, internalName, gomock.Any(), gomock.Any(),
					maxFlexvolCloneWait).Return("online", nil)
				mockAPI.EXPECT().VolumeSetComment(ctx, internalName, internalName, "", label).Return(nil)
				mockAPI.EXPECT().VolumeMount(ctx, internalName, "/"+internalName).Return(errors.New("error mounting volume"))
				mockAPI.EXPECT().VolumeDestroy(gomock.Any(), "dummy", true, true).Return(nil)
			},
			cloneVolumeConfig:   cloneVolumeConfig,
			storageDriverConfig: storageDriverConfig,
			split:               false,
			expectError:         true,
		},
		"Error setting QoS Policy": {
			configureOntapAPI: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeExists(ctx, internalName).Return(false, nil)
				mockAPI.EXPECT().VolumeCloneCreate(
					ctx, internalName, cloneSourceVolumeInternal, cloneSourceSnapshotInternal, false,
				).Return(nil)
				mockAPI.EXPECT().VolumeWaitForStates(ctx, internalName, gomock.Any(), gomock.Any(),
					maxFlexvolCloneWait).Return("online", nil)
				mockAPI.EXPECT().VolumeSetComment(ctx, internalName, internalName, "", label).Return(nil)
				mockAPI.EXPECT().VolumeMount(ctx, internalName, "/"+internalName).Return(nil)
				mockAPI.EXPECT().VolumeSetQosPolicyGroupName(
					ctx, internalName, qosPolicyGroup,
				).Return(errors.New("error setting qos policy"))
				mockAPI.EXPECT().VolumeDestroy(gomock.Any(), "dummy", true, true).Return(nil)
			},
			cloneVolumeConfig:   cloneVolumeConfig,
			storageDriverConfig: storageDriverConfig,
			split:               false,
			expectError:         true,
		},
		"Error splitting clone": {
			configureOntapAPI: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeExists(ctx, internalName).Return(false, nil)
				mockAPI.EXPECT().VolumeCloneCreate(
					ctx, internalName, cloneSourceVolumeInternal, cloneSourceSnapshotInternal, false,
				).Return(nil)
				mockAPI.EXPECT().VolumeWaitForStates(ctx, internalName, gomock.Any(), gomock.Any(),
					maxFlexvolCloneWait).Return("online", nil)
				mockAPI.EXPECT().VolumeSetComment(ctx, internalName, internalName, "", label).Return(nil)
				mockAPI.EXPECT().VolumeMount(ctx, internalName, "/"+internalName).Return(nil)
				mockAPI.EXPECT().VolumeSetQosPolicyGroupName(ctx, internalName, qosPolicyGroup).Return(nil)
				mockAPI.EXPECT().VolumeCloneSplitStart(ctx, internalName).Return(errors.New("error splitting clone"))
				mockAPI.EXPECT().VolumeDestroy(gomock.Any(), "dummy", true, true).Return(nil)
			},
			cloneVolumeConfig:   cloneVolumeConfig,
			storageDriverConfig: storageDriverConfig,
			split:               true,
			expectError:         true,
		},
	}

	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			mockCtrl := gomock.NewController(t)
			mockAPI := mockapi.NewMockOntapAPI(mockCtrl)

			if params.configureOntapAPI != nil {
				params.configureOntapAPI(mockAPI)
			}

			err := cloneFlexvol(
				ctx, &params.cloneVolumeConfig, label, params.split, &params.storageDriverConfig, mockAPI, qosPolicyGroup,
				nil,
			)
			if params.expectError {
				assert.Error(t, err)
			} else {
				assert.Nil(t, err)
			}

			if params.validateCloneVolumeConfig != nil {
				params.validateCloneVolumeConfig(t, params.cloneVolumeConfig)
			}
		})
	}
}

func TestCloneFlexvol_MountFailureCleansUpAfterCallerCancel(t *testing.T) {
	callerCtx, cancel := context.WithCancel(context.Background())
	cancel()

	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)

	const internalName = "dummy"
	const source = "fakeSource"
	const snapshot = "fakeSnap"
	cloneVolumeConfig := storage.VolumeConfig{
		InternalName:                internalName,
		CloneSourceVolumeInternal:   source,
		CloneSourceSnapshotInternal: snapshot,
	}
	storageDriverConfig := drivers.OntapStorageDriverConfig{
		CommonStorageDriverConfig: &drivers.CommonStorageDriverConfig{
			DebugTraceFlags:   map[string]bool{"method": true},
			StorageDriverName: tridentconfig.OntapNASStorageDriverName,
		},
	}

	mockAPI.EXPECT().VolumeExists(callerCtx, internalName).Return(false, nil)
	mockAPI.EXPECT().VolumeCloneCreate(callerCtx, internalName, source, snapshot, false).Return(nil)
	mockAPI.EXPECT().VolumeWaitForStates(callerCtx, internalName, gomock.Any(), gomock.Any(),
		maxFlexvolCloneWait).Return("online", nil)
	mockAPI.EXPECT().VolumeSetComment(callerCtx, internalName, internalName, "", "fakeLabel").Return(nil)
	mockAPI.EXPECT().VolumeMount(callerCtx, internalName, "/"+internalName).Return(context.Canceled)
	mockAPI.EXPECT().VolumeDestroy(gomock.Any(), internalName, true, true).
		DoAndReturn(func(cleanupCtx context.Context, _ string, _, _ bool) error {
			assert.NoError(t, cleanupCtx.Err())
			return nil
		})

	err := cloneFlexvol(
		callerCtx, &cloneVolumeConfig, "fakeLabel", false, &storageDriverConfig, mockAPI, api.QosPolicyGroup{},
		nil,
	)
	assert.Error(t, err)
}

// A transient autosize failure on a clone that already exists is retried, as the other setup steps are, while the
// same failure on a clone this attempt just created fails the create.
func TestFinishFlexvolClone_AutosizeFailureIsRetryableOnExistingClone(t *testing.T) {
	const internalName = "dummy"
	for _, existing := range []bool{true, false} {
		t.Run(fmt.Sprintf("existing=%v", existing), func(t *testing.T) {
			ctx := context.Background()
			mockAPI := mockapi.NewMockOntapAPI(gomock.NewController(t))
			config := &drivers.OntapStorageDriverConfig{
				CommonStorageDriverConfig: &drivers.CommonStorageDriverConfig{
					DebugTraceFlags:   map[string]bool{"method": true},
					StorageDriverName: tridentconfig.OntapSANStorageDriverName,
				},
				OntapAutosizePolicy: &drivers.OntapAutosizeConfig{},
			}
			volConfig := &storage.VolumeConfig{InternalName: internalName}

			mockAPI.EXPECT().VolumeWaitForStates(ctx, internalName, gomock.Any(), gomock.Any(),
				maxFlexvolCloneWait).Return("online", nil)
			mockAPI.EXPECT().VolumeSetComment(ctx, internalName, internalName, "", "labels").Return(nil)
			mockAPI.EXPECT().VolumeInfo(ctx, internalName).Return(nil, errors.New("lookup failed"))

			err := finishFlexvolClone(ctx, volConfig, internalName, "labels", false, config, mockAPI, nil,
				api.QosPolicyGroup{Kind: api.InvalidQosPolicyGroupKind}, existing)

			assert.Error(t, err)
			assert.Equal(t, existing, errors.IsVolumeCreatingError(err), "got %v", err)
		})
	}
}

// A failed clone whose volume is not found by name once the visibility wait has passed is taken as gone.
func TestRemoveLeftover_NotFoundAfterWaitClearsPending(t *testing.T) {
	ctx := context.Background()
	const name = "dummy"
	mockAPI := mockapi.NewMockOntapAPI(gomock.NewController(t))
	cloneJobs := &sync.Map{}
	rec := pendingClone{cleanupPending: true, failureCode: "1", failedAt: time.Now().Add(-2 * cloneLeftoverVisibilityWait)}
	storePendingClone(cloneJobs, name, rec)

	mockAPI.EXPECT().VolumeInfo(ctx, name).Return(nil, errors.NotFoundError("not found"))

	assert.NoError(t, removeLeftover(ctx, mockAPI, name, &rec, cloneJobs))
	assert.False(t, rec.cleanupPending)
	stored, _ := loadPendingClone(cloneJobs, name)
	assert.False(t, stored.cleanupPending)
}

// Inside the visibility wait the same lookup keeps the cleanup pending.
func TestRemoveLeftover_NotFoundInsideWaitStaysPending(t *testing.T) {
	ctx := context.Background()
	const name = "dummy"
	mockAPI := mockapi.NewMockOntapAPI(gomock.NewController(t))
	cloneJobs := &sync.Map{}
	rec := pendingClone{cleanupPending: true, failureCode: "1", failedAt: time.Now()}
	storePendingClone(cloneJobs, name, rec)

	mockAPI.EXPECT().VolumeInfo(ctx, name).Return(nil, errors.NotFoundError("not found"))

	err := removeLeftover(ctx, mockAPI, name, &rec, cloneJobs)
	assert.True(t, errors.IsVolumeCreatingError(err), "got %v", err)
	assert.True(t, rec.cleanupPending)
}

func TestCreateFlexvolSnapshot(t *testing.T) {
	ctx := context.Background()
	name := "fakeVolumeInternalName"

	commonConfig := &drivers.CommonStorageDriverConfig{
		DebugTraceFlags:   map[string]bool{"method": true},
		StorageDriverName: tridentconfig.OntapNASStorageDriverName,
	}
	config := &drivers.OntapStorageDriverConfig{
		CommonStorageDriverConfig: commonConfig,
	}

	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)

	snapConfig := &storage.SnapshotConfig{
		InternalName:       "fakeInternalName",
		VolumeInternalName: "fakeVolumeInternalName",
	}

	// Test-1: Error flow: error while finding volume
	mockAPI.EXPECT().VolumeExists(ctx, name).Return(false, errors.New("Volume doesn't exist"))

	snapshot, err := createFlexvolSnapshot(ctx, snapConfig, config, mockAPI, mockAPI.LunSize)

	assert.Nil(t, snapshot, "Expected no snapshot")
	assert.Error(t, err)

	// Test2: Error case: Volume doesn't exist
	mockAPI = mockapi.NewMockOntapAPI(mockCtrl)
	mockAPI.EXPECT().VolumeExists(ctx, name).Return(false, nil)

	snapshot, err = createFlexvolSnapshot(ctx, snapConfig, config, mockAPI, mockAPI.LunSize)

	assert.Nil(t, snapshot, "Expected no snapshot")
	assert.Error(t, err)

	// Test3: Error case: error reading volume size
	mockAPI = mockapi.NewMockOntapAPI(mockCtrl)
	mockAPI.EXPECT().VolumeExists(ctx, name).Return(true, nil)
	mockAPI.EXPECT().LunSize(ctx, "fakeVolumeInternalName").Return(0, errors.New("Error reading volume size"))

	snapshot, err = createFlexvolSnapshot(ctx, snapConfig, config, mockAPI, mockAPI.LunSize)

	assert.Nil(t, snapshot, "Expected no snapshot")
	assert.Error(t, err)

	// Test4: Error case: error creating snapshot
	mockAPI = mockapi.NewMockOntapAPI(mockCtrl)
	mockAPI.EXPECT().VolumeExists(ctx, name).Return(true, nil)
	mockAPI.EXPECT().LunSize(ctx, "fakeVolumeInternalName").Return(100, nil)
	mockAPI.EXPECT().VolumeSnapshotCreate(ctx, snapConfig.InternalName,
		snapConfig.VolumeInternalName).Return(errors.New("Error creating snapshot"))

	snapshot, err = createFlexvolSnapshot(ctx, snapConfig, config, mockAPI, mockAPI.LunSize)

	assert.Nil(t, snapshot, "Expected no snapshot")
	assert.Error(t, err)

	// Test5: Error case: error getting snapshot list
	mockAPI = mockapi.NewMockOntapAPI(mockCtrl)
	mockAPI.EXPECT().VolumeExists(ctx, name).Return(true, nil)
	mockAPI.EXPECT().LunSize(ctx, "fakeVolumeInternalName").Return(100, nil)
	mockAPI.EXPECT().VolumeSnapshotCreate(ctx, snapConfig.InternalName,
		snapConfig.VolumeInternalName).Return(nil)
	mockAPI.EXPECT().VolumeSnapshotInfo(ctx,
		snapConfig.InternalName, snapConfig.VolumeInternalName).Return(api.Snapshot{},
		errors.New("Error getting snapshot list"))

	snapshot, err = createFlexvolSnapshot(ctx, snapConfig, config, mockAPI, mockAPI.LunSize)

	assert.Nil(t, snapshot, "Expected no snapshot")
	assert.Error(t, err)

	// Test6: Error case: Snapshot not found
	dummySnap := api.Snapshot{
		Name: "dummy",
	}
	mockAPI = mockapi.NewMockOntapAPI(mockCtrl)
	mockAPI.EXPECT().VolumeExists(ctx, name).Return(true, nil)
	mockAPI.EXPECT().LunSize(ctx, "fakeVolumeInternalName").Return(100, nil)
	mockAPI.EXPECT().VolumeSnapshotCreate(ctx, snapConfig.InternalName,
		snapConfig.VolumeInternalName).Return(nil)
	mockAPI.EXPECT().VolumeSnapshotInfo(ctx,
		snapConfig.InternalName, snapConfig.VolumeInternalName).Return(
		dummySnap,
		errors.NotFoundError("snapshot %v not found for volume %v", snapConfig.InternalName,
			snapConfig.VolumeInternalName))

	snapshot, err = createFlexvolSnapshot(ctx, snapConfig, config, mockAPI, mockAPI.LunSize)

	assert.Nil(t, snapshot, "Expected no snapshot")
	assert.Error(t, err)

	// Test7: Positive case
	dummySnap = api.Snapshot{
		Name: "fakeInternalName",
	}
	mockAPI = mockapi.NewMockOntapAPI(mockCtrl)
	mockAPI.EXPECT().VolumeExists(ctx, name).Return(true, nil)
	mockAPI.EXPECT().LunSize(ctx, "fakeVolumeInternalName").Return(100, nil)
	mockAPI.EXPECT().VolumeSnapshotCreate(ctx, snapConfig.InternalName,
		snapConfig.VolumeInternalName).Return(nil)
	mockAPI.EXPECT().VolumeSnapshotInfo(ctx,
		snapConfig.InternalName, snapConfig.VolumeInternalName).Return(dummySnap, nil)

	snapshot, err = createFlexvolSnapshot(ctx, snapConfig, config, mockAPI, mockAPI.LunSize)

	assert.NotNil(t, snapshot, "Expected snapshot")
	assert.NoError(t, err)
}

func TestIsFlexvolRW(t *testing.T) {
	ctx := context.Background()
	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)
	name := "fakeVolume"
	flexvol := &api.Volume{
		AccessType: VolTypeRW,
	}

	// Test1- Positive case
	mockAPI.EXPECT().VolumeInfo(ctx, name).Return(flexvol, nil)
	expected := true

	VolRW, err := isFlexvolRW(ctx, mockAPI, name)

	assert.Equal(t, expected, VolRW)
	assert.NoError(t, err)

	// Test2- Error case
	mockAPI.EXPECT().VolumeInfo(ctx, name).Return(flexvol, errors.New("Error returned"))
	expected = false

	VolRW, err = isFlexvolRW(ctx, mockAPI, name)

	assert.Equal(t, expected, VolRW)
	assert.Error(t, err)

	// Test3- Access type other than VolTypeRW
	flexvol.AccessType = VolTypeLS
	mockAPI = mockapi.NewMockOntapAPI(mockCtrl)
	mockAPI.EXPECT().VolumeInfo(ctx, name).Return(flexvol, nil)
	expected = false

	VolRW, err = isFlexvolRW(ctx, mockAPI, name)

	assert.Equal(t, expected, VolRW)
	assert.NoError(t, err)
}

func TestGetVolumeSize(t *testing.T) {
	sizeBytes := uint64(0)
	poolDefaultSizeBytes := "20971520"
	expected := uint64(MinimumVolumeSizeBytes)

	// Test1- Getting default size
	size := GetVolumeSize(uint64(sizeBytes), poolDefaultSizeBytes)

	assert.Equal(t, expected, size)

	// Test2- size less than MinimumVolumeSizeBytes
	sizeBytes = 209715

	size = GetVolumeSize(uint64(sizeBytes), poolDefaultSizeBytes)

	assert.Equal(t, expected, size)

	// Test2- Positive case
	sizeBytes = MinimumVolumeSizeBytes

	size = GetVolumeSize(uint64(sizeBytes), poolDefaultSizeBytes)

	assert.Equal(t, sizeBytes, size)
}

func TestGetDefaultIgroupName(t *testing.T) {
	backendUUID := "fakeBackendUUID"

	// Test1 - "csi" context
	driverContext := tridentconfig.DriverContext("csi")
	expected := "trident-fakeBackendUUID"

	result := getDefaultIgroupName(driverContext, backendUUID)

	assert.Equal(t, expected, result)

	// Test2 - "docker" context
	driverContext = tridentconfig.DriverContext("docker")
	expected = "netappdvp"

	result = getDefaultIgroupName(driverContext, backendUUID)

	assert.Equal(t, expected, result)
}

func TestDiscoverBackendAggrNamesCommon(t *testing.T) {
	vserverAdminHost := ONTAPTEST_LOCALHOST
	vserverAggrName := ONTAPTEST_VSERVER_AGGR_NAME

	ctx := context.Background()
	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)
	mockAPI.EXPECT().GetSVMAggregateNames(ctx).Return([]string{}, nil)
	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)
	storageDriver := newTestOntapSANDriver(vserverAdminHost, "443", vserverAggrName,
		false, nil, mockAPI)

	aggr, err := discoverBackendAggrNamesCommon(ctx, storageDriver)

	assert.Nil(t, aggr, "Expected no aggregate")
	assert.Error(t, err)

	// Test2 - aggregates is available to SVM
	mockAPI = mockapi.NewMockOntapAPI(mockCtrl)
	mockAPI.EXPECT().GetSVMAggregateNames(ctx).Return([]string{}, nil).Return([]string{ONTAPTEST_VSERVER_AGGR_NAME},
		nil)
	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)
	storageDriver = newTestOntapSANDriver(vserverAdminHost, "443", vserverAggrName,
		false, nil, mockAPI)
	expected := ONTAPTEST_VSERVER_AGGR_NAME

	aggr, err = discoverBackendAggrNamesCommon(ctx, storageDriver)

	assert.Equal(t, expected, aggr[0])
	assert.NoError(t, err)

	// Test2 - aggregates is not available to SVM
	mockAPI = mockapi.NewMockOntapAPI(mockCtrl)
	mockAPI.EXPECT().GetSVMAggregateNames(ctx).Return([]string{}, nil).Return([]string{"aggr1"}, nil)
	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)
	storageDriver = newTestOntapSANDriver(vserverAdminHost, "443", vserverAggrName,
		false, nil, mockAPI)

	aggr, err = discoverBackendAggrNamesCommon(ctx, storageDriver)

	assert.Nil(t, aggr, "Expected no aggregate")
	assert.Error(t, err)
}

func mockCloneSplitStart(_ context.Context, _ string) error {
	return nil
}

func mockCloneSplitStart_error(_ context.Context, _ string) error {
	return errors.New("CloneSplitStart returned error")
}

func TestSplitVolumeFromBusySnapshot(t *testing.T) {
	ctx := context.Background()
	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)
	commonConfig := &drivers.CommonStorageDriverConfig{
		DebugTraceFlags: map[string]bool{"method": true},
	}
	config := &drivers.OntapStorageDriverConfig{
		CommonStorageDriverConfig: commonConfig,
	}
	snapConfig := &storage.SnapshotConfig{
		VolumeInternalName: "fakeVolInternalName",
		InternalName:       "fakeInternalName",
	}

	// Test1: Error flow: Error returned by VolumeListBySnapshotParent
	mockAPI.EXPECT().VolumeListBySnapshotParent(ctx, snapConfig.InternalName,
		snapConfig.VolumeInternalName).Return(api.VolumeNameList{},
		errors.New("Error returned by VolumeListBySnapshotParent"))

	err := SplitVolumeFromBusySnapshot(ctx, snapConfig, config, mockAPI, mockCloneSplitStart)

	assert.Error(t, err)

	// Test2: Error flow : No volumes returned
	mockAPI.EXPECT().VolumeListBySnapshotParent(ctx, snapConfig.InternalName,
		snapConfig.VolumeInternalName).Return(api.VolumeNameList{}, nil)

	err = SplitVolumeFromBusySnapshot(ctx, snapConfig, config, mockAPI, mockCloneSplitStart)

	assert.True(t, errors.IsNotFoundError(err))

	// Test5: Start a split only for the first child that holds the snapshot busy.
	mockAPI.EXPECT().VolumeListBySnapshotParent(ctx, snapConfig.InternalName,
		snapConfig.VolumeInternalName).Return(api.VolumeNameList{"vol1", "vol2", "vol3"}, nil)
	splitChildren := make([]string, 0, 1)
	err = SplitVolumeFromBusySnapshot(
		ctx, snapConfig, config, mockAPI,
		func(_ context.Context, cloneName string) error {
			splitChildren = append(splitChildren, cloneName)
			return nil
		},
	)

	assert.NoError(t, err)
	assert.Equal(t, []string{"vol1"}, splitChildren)

	// Test6: A missing first child does not block splitting the next one in this attempt.
	mockAPI.EXPECT().VolumeListBySnapshotParent(ctx, snapConfig.InternalName,
		snapConfig.VolumeInternalName).Return(api.VolumeNameList{"vol1", "vol2"}, nil)
	splitChildren = nil
	err = SplitVolumeFromBusySnapshot(
		ctx, snapConfig, config, mockAPI,
		func(_ context.Context, cloneName string) error {
			splitChildren = append(splitChildren, cloneName)
			if cloneName == "vol1" {
				return errors.NotFoundError("could not find volume with name %s", cloneName)
			}
			return nil
		},
	)

	assert.NoError(t, err)
	assert.Equal(t, []string{"vol1", "vol2"}, splitChildren)

	// Test3 : Error flow: splitting clone returns error
	mockAPI.EXPECT().VolumeListBySnapshotParent(ctx, snapConfig.InternalName,
		snapConfig.VolumeInternalName).Return(api.VolumeNameList{"vol1"}, nil)

	err = SplitVolumeFromBusySnapshot(ctx, snapConfig, config, mockAPI, mockCloneSplitStart_error)

	assert.Error(t, err)

	// Test4 : Positive flow
	mockAPI.EXPECT().VolumeListBySnapshotParent(ctx, snapConfig.InternalName,
		snapConfig.VolumeInternalName).Return(api.VolumeNameList{"vol1"}, nil)

	err = SplitVolumeFromBusySnapshot(ctx, snapConfig, config, mockAPI, mockCloneSplitStart)

	assert.NoError(t, err)
}

func TestNextSnapshotDeleteInterval(t *testing.T) {
	assert.Equal(t, snapshotDeleteRetryInitial, nextSnapshotDeleteInterval(0))
	assert.Equal(t, 10*time.Minute, nextSnapshotDeleteInterval(snapshotDeleteRetryInitial))
	assert.Equal(t, 20*time.Minute, nextSnapshotDeleteInterval(10*time.Minute))
	assert.Equal(t, 40*time.Minute, nextSnapshotDeleteInterval(20*time.Minute))
	assert.Equal(t, snapshotDeleteRetryMax, nextSnapshotDeleteInterval(40*time.Minute))
	assert.Equal(t, snapshotDeleteRetryMax, nextSnapshotDeleteInterval(snapshotDeleteRetryMax))
}

func TestNextSplitWait(t *testing.T) {
	short := 10 * time.Second
	long := time.Duration(DefaultCloneSplitDelay) * time.Second

	assert.Equal(t, time.Hour, nextSplitWait(short, true))
	assert.Equal(t, time.Hour, nextSplitWait(long, true))
	assert.Equal(t, short, nextSplitWait(short, false))
	assert.Equal(t, long, nextSplitWait(long, false))
}

func TestGetVolumeExternalCommon(t *testing.T) {
	volume := api.Volume{
		Name:            "fakeVolume",
		Size:            "100",
		SnapshotPolicy:  "dummyPolicy",
		ExportPolicy:    "dummyPolicy",
		UnixPermissions: "777",
		Aggregates:      []string{"aggr1"},
	}
	svmName := "SVM1"

	// Test-1 : prefix present
	storagePrefix := "fake"

	volExternal := getVolumeExternalCommon(volume, storagePrefix, svmName)

	assert.NotNil(t, volExternal, "Expected external volume; found none")

	// Test-2 : No prefix present
	storagePrefix = ""

	volExternal = getVolumeExternalCommon(volume, storagePrefix, svmName)

	assert.NotNil(t, volExternal, "Expected external volume; found none")

	// Test-3 : More than one aggregate present
	storagePrefix = "fake"
	volume.Aggregates = []string{"aggr1", "aggr2"}

	volExternal = getVolumeExternalCommon(volume, storagePrefix, svmName)

	assert.NotNil(t, volExternal, "Expected external volume; found none")
}

func TestGetVserverAggrAttributes(t *testing.T) {
	vserverAdminHost := ONTAPTEST_LOCALHOST
	vserverAggrName := ONTAPTEST_VSERVER_AGGR_NAME
	ctx := context.Background()
	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)
	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)
	storageDriver := newTestOntapSANDriver(vserverAdminHost, "443", vserverAggrName,
		false, nil, mockAPI)

	pool1 := storage.NewStoragePool(nil, "dummyPool1")
	pool1.Attributes()[sa.BackendType] = sa.NewStringOffer("dummyBackend")
	pool1.Attributes()[sa.Snapshots] = sa.NewBoolOffer(true)
	pool1.Attributes()[sa.Clones] = sa.NewBoolOffer(true)
	pool1.Attributes()[sa.Encryption] = sa.NewBoolOffer(false)
	pool1.Attributes()[sa.Replication] = sa.NewBoolOffer(false)

	pool2 := storage.NewStoragePool(nil, "dummyPool2")
	pool2.Attributes()[sa.BackendType] = sa.NewStringOffer("dummyBackend")
	pool2.Attributes()[sa.Snapshots] = sa.NewBoolOffer(true)
	pool2.Attributes()[sa.Clones] = sa.NewBoolOffer(true)
	pool2.Attributes()[sa.Encryption] = sa.NewBoolOffer(false)
	pool2.Attributes()[sa.Replication] = sa.NewBoolOffer(false)

	poolsAttributeMap := make(map[string]map[string]sa.Offer)
	poolsAttributeMap["pool1"] = pool1.Attributes()
	poolsAttributeMap["pool2"] = pool2.Attributes()

	// Test-1 : Error while getting SVM aggregates
	mockAPI.EXPECT().GetSVMAggregateAttributes(ctx).Return(map[string]string{}, errors.New("Error returned"))

	err := getVserverAggrAttributes(ctx, storageDriver, &poolsAttributeMap)

	assert.Error(t, err)

	// Test-2 : matching pool not found
	mockAPI.EXPECT().GetSVMAggregateAttributes(ctx).Return(map[string]string{"dummyPool1": "hdd"}, nil)

	err = getVserverAggrAttributes(ctx, storageDriver, &poolsAttributeMap)

	assert.NoError(t, err)

	// Test-3 : Get the storage attributes corresponding to the aggregate type
	mockAPI.EXPECT().GetSVMAggregateAttributes(ctx).Return(map[string]string{"pool1": "hdd"}, nil)

	err = getVserverAggrAttributes(ctx, storageDriver, &poolsAttributeMap)

	assert.NoError(t, err)

	// Test-4 : Get the storage attributes corresponding to the aggregate of unknown type
	mockAPI.EXPECT().GetSVMAggregateAttributes(ctx).Return(map[string]string{"pool1": "fake"}, nil)

	err = getVserverAggrAttributes(ctx, storageDriver, &poolsAttributeMap)

	assert.NoError(t, err)
}

func TestInitializeAggregatedStoragePoolsCommon(t *testing.T) {
	vserverAdminHost := ONTAPTEST_LOCALHOST
	vserverAggrName := ONTAPTEST_VSERVER_AGGR_NAME

	ctx := context.Background()
	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)
	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)

	storageDriver := newTestOntapSANDriver(vserverAdminHost, "443", vserverAggrName,
		false, nil, mockAPI)
	storageDriver.Config.Aggregate = ""
	pool1 := storage.NewStoragePool(nil, "dummyPool1")
	pool1.Attributes()[sa.Media] = sa.NewStringOffer("hdd")
	pool2 := storage.NewStoragePool(nil, "dummyPool2")
	pool2.Attributes()[sa.Media] = sa.NewStringOffer("ssd")

	backendName := "dummyBackend"
	storageDriver.Config.Region = "dummyRegion"
	storageDriver.Config.Zone = "dummyZone"
	storageDriver.Config.SkipRecoveryQueue = "false"
	//storageDriver.Config.Aggregates = []string{"dummyPool1"}
	CommonConfigDefault := &drivers.CommonStorageDriverConfigDefaults{
		Size:         "10000",
		NameTemplate: "pool_{{.labels.Cluster}}_{{.volume.Namespace}}_{{.volume.RequestName}}",
	}
	defaults := &drivers.OntapStorageDriverConfigDefaults{
		SpaceAllocation:                   "fake",
		SpaceReserve:                      "fakeSpaceReserve",
		SnapshotPolicy:                    "fakeSnapshotPolicy",
		SnapshotReserve:                   "fakeSnapshotReserve",
		SplitOnClone:                      "false",
		UnixPermissions:                   "777",
		SnapshotDir:                       "TRUE",
		ExportPolicy:                      "fakeExportPolicy",
		SecurityStyle:                     "fakeSecurityStyle",
		FileSystemType:                    "fakeFileSystem",
		Encryption:                        "true",
		LUKSEncryption:                    "false",
		TieringPolicy:                     "fakeTieringPolicy",
		SkipRecoveryQueue:                 "true",
		QosPolicy:                         "fakeQosPolicy",
		AdaptiveQosPolicy:                 "fakeAdaptiveQosPolicy",
		CommonStorageDriverConfigDefaults: *CommonConfigDefault,
	}
	storageDriver.Config.SANType = sa.ISCSI
	storageDriver.Config.Storage = []drivers.OntapStorageDriverPool{
		{
			Region: "fakeRegion",
			Zone:   "fakeZone",
			SupportedTopologies: []map[string]string{
				{
					"topology.kubernetes.io/region": "us_east_1",
					"topology.kubernetes.io/zone":   "us_east_1a",
				},
			},
			OntapStorageDriverConfigDefaults: *defaults,
			//Aggregates:                       []string{"dummyPool2"},
		},
	}

	// Test1 - Positive flow
	mockAPI.EXPECT().GetSVMAggregateNames(ctx).Return([]string{"dummyPool1"}, nil)
	mockAPI.EXPECT().GetSVMAggregateAttributes(ctx).Return(map[string]string{"dummyPool1": "hdd"}, nil)

	managedPool, physicalPool, virtualPool, err := InitializeStoragePoolsCommon(ctx, storageDriver, pool1.Attributes(), backendName)

	assert.NotNil(t, managedPool, "Managed Pool not found when expected")
	assert.NotNil(t, physicalPool, "Physical Pool not found when expected")
	assert.NotNil(t, virtualPool, "Virtual Pool not found when expected")
	assert.Equal(t, "dummyRegion", managedPool.InternalAttributes()[Region])
	// Ensure snapshotDir is a lower case value
	assert.Equal(t, "true", virtualPool["dummyBackend_pool_0"].InternalAttributes()[SnapshotDir])
	assert.Equal(t, "false", physicalPool["dummyPool1"].InternalAttributes()[SkipRecoveryQueue])
	assert.Equal(t, "true", virtualPool["dummyBackend_pool_0"].InternalAttributes()[SkipRecoveryQueue])
	//assert.Equal(t, "dummyPool1", physicalPool["dummyPool1"].InternalAttributes()[Aggregates])
	//assert.Equal(t, "dummyPool2", virtualPool["dummyBackend_pool_0"].InternalAttributes()[Aggregates])
	assert.NoError(t, err)

	// Test2 - Invalid value of encryption
	defaults = &drivers.OntapStorageDriverConfigDefaults{
		SpaceAllocation:                   "fake",
		SpaceReserve:                      "fakeSpaceReserve",
		SnapshotPolicy:                    "fakeSnapshotPolicy",
		SnapshotReserve:                   "fakeSnapshotReserve",
		SplitOnClone:                      "false",
		UnixPermissions:                   "777",
		SnapshotDir:                       "fakeSnapshotDir",
		ExportPolicy:                      "fakeExportPolicy",
		SecurityStyle:                     "fakeSecurityStyle",
		FileSystemType:                    "fakeFileSystem",
		Encryption:                        "fakeValue",
		LUKSEncryption:                    "false",
		TieringPolicy:                     "fakeTieringPolicy",
		QosPolicy:                         "fakeQosPolicy",
		AdaptiveQosPolicy:                 "fakeAdaptiveQosPolicy",
		CommonStorageDriverConfigDefaults: *CommonConfigDefault,
	}
	storageDriver.Config.Storage = []drivers.OntapStorageDriverPool{
		{
			Region: "fakeRegion",
			Zone:   "fakeZone",
			SupportedTopologies: []map[string]string{
				{
					"topology.kubernetes.io/region": "us_east_1",
					"topology.kubernetes.io/zone":   "us_east_1a",
				},
			},
			OntapStorageDriverConfigDefaults: *defaults,
		},
	}
	mockAPI.EXPECT().GetSVMAggregateNames(ctx).Return([]string{"dummyPool1"}, nil)
	mockAPI.EXPECT().GetSVMAggregateAttributes(ctx).Return(map[string]string{"dummyPool1": "hdd"}, nil)

	managedPool, physicalPool, virtualPool, err = InitializeStoragePoolsCommon(ctx, storageDriver, pool1.Attributes(), backendName)

	assert.Nil(t, managedPool, "Managed Pool should be nil on error")
	assert.Nil(t, physicalPool, "Physical Pool should be nil on error")
	assert.Nil(t, physicalPool, "Physical Pool should be nil on error")
	assert.Nil(t, virtualPool, "Virtual pool should be nil on error")
	assert.Error(t, err)

	// Test3 - Invalid value of snapshotDir
	defaults = &drivers.OntapStorageDriverConfigDefaults{
		SpaceAllocation:                   "fake",
		SpaceReserve:                      "fakeSpaceReserve",
		SnapshotPolicy:                    "fakeSnapshotPolicy",
		SnapshotReserve:                   "fakeSnapshotReserve",
		SplitOnClone:                      "false",
		UnixPermissions:                   "777",
		SnapshotDir:                       "FaLsE",
		ExportPolicy:                      "fakeExportPolicy",
		SecurityStyle:                     "fakeSecurityStyle",
		FileSystemType:                    "fakeFileSystem",
		Encryption:                        "true",
		LUKSEncryption:                    "false",
		TieringPolicy:                     "fakeTieringPolicy",
		QosPolicy:                         "fakeQosPolicy",
		AdaptiveQosPolicy:                 "fakeAdaptiveQosPolicy",
		CommonStorageDriverConfigDefaults: *CommonConfigDefault,
	}
	storageDriver.Config.Storage = []drivers.OntapStorageDriverPool{
		{
			Region: "fakeRegion",
			Zone:   "fakeZone",
			SupportedTopologies: []map[string]string{
				{
					"topology.kubernetes.io/region": "us_east_1",
					"topology.kubernetes.io/zone":   "us_east_1a",
				},
			},
			OntapStorageDriverConfigDefaults: *defaults,
		},
	}
	mockAPI.EXPECT().GetSVMAggregateNames(ctx).Return([]string{"dummyPool1"}, nil)
	mockAPI.EXPECT().GetSVMAggregateAttributes(ctx).Return(map[string]string{"dummyPool1": "hdd"}, nil)

	managedPool, physicalPool, virtualPool, err = InitializeStoragePoolsCommon(ctx, storageDriver, pool1.Attributes(), backendName)

	assert.Nil(t, managedPool, "Managed Pool should be nil on error")
	assert.Nil(t, physicalPool, "Physical Pool should be nil on error")
	assert.Nil(t, virtualPool, "Virtual pool should be nil on error")
	assert.Error(t, err)

	// Test 4 - Checking whether the formatOptions are correctly updated.
	expectedVirtualPoolFormatOptions := "-b 4096 -E stride=256,stripe_width=16"
	expectedPhysicalPoolFormatOptions := "-F -K"
	storageDriver.Config.OntapStorageDriverPool.FormatOptions = expectedPhysicalPoolFormatOptions
	//storageDriver.Config.Aggregates = []string{"dummyPool1", "dummyPool2"}
	defaults = &drivers.OntapStorageDriverConfigDefaults{
		SpaceAllocation:                   "fake",
		SpaceReserve:                      "fakeSpaceReserve",
		SnapshotPolicy:                    "fakeSnapshotPolicy",
		SnapshotReserve:                   "fakeSnapshotReserve",
		SplitOnClone:                      "false",
		UnixPermissions:                   "777",
		SnapshotDir:                       "TRUE",
		ExportPolicy:                      "fakeExportPolicy",
		SecurityStyle:                     "fakeSecurityStyle",
		FileSystemType:                    "fakeFileSystem",
		Encryption:                        "true",
		LUKSEncryption:                    "false",
		TieringPolicy:                     "fakeTieringPolicy",
		QosPolicy:                         "fakeQosPolicy",
		AdaptiveQosPolicy:                 "fakeAdaptiveQosPolicy",
		FormatOptions:                     expectedVirtualPoolFormatOptions,
		CommonStorageDriverConfigDefaults: *CommonConfigDefault,
	}
	storageDriver.Config.NASType = sa.NFS
	storageDriver.Config.Storage = []drivers.OntapStorageDriverPool{
		{
			Region: "fakeRegion",
			Zone:   "fakeZone",
			SupportedTopologies: []map[string]string{
				{
					"topology.kubernetes.io/region": "us_east_1",
					"topology.kubernetes.io/zone":   "us_east_1a",
				},
			},
			OntapStorageDriverConfigDefaults: *defaults,
			//Aggregates:                       []string{"dummyPool1", "dummyPool3"},
		},
	}
	mockAPI.EXPECT().GetSVMAggregateNames(ctx).Return([]string{"dummyPool1", "dummyPool2"}, nil)
	mockAPI.EXPECT().GetSVMAggregateAttributes(ctx).Return(map[string]string{"dummyPool1": "hdd", "dummyPool2": "ssd"}, nil)

	managedPool, physicalPool, virtualPool, err = InitializeStoragePoolsCommon(ctx, storageDriver, pool1.Attributes(), backendName)

	assert.NotNil(t, managedPool, "Managed Pool not found when expected")
	assert.NotNil(t, physicalPool, "Physical Pool not found when expected")
	assert.NotNil(t, virtualPool, "Virtual Pool not found when expected")
	assert.NoError(t, err)
	for _, phyPool := range physicalPool {
		assert.Equal(t, expectedPhysicalPoolFormatOptions, phyPool.InternalAttributes()[FormatOptions])
		//assert.Equal(t, "dummyPool1,dummyPool2", phyPool.InternalAttributes()[Aggregates])
	}
	for _, vPool := range virtualPool {
		assert.Equal(t, expectedVirtualPoolFormatOptions, vPool.InternalAttributes()[FormatOptions])
		//assert.Equal(t, "dummyPool1,dummyPool3", vPool.InternalAttributes()[Aggregates])
	}

	// Test 5 - Check for aggregates
	//storageDriver.Config.Aggregates = nil
	storageDriver.Config.Storage = []drivers.OntapStorageDriverPool{
		{
			Region: "fakeRegion",
			Zone:   "fakeZone",
			SupportedTopologies: []map[string]string{
				{
					"topology.kubernetes.io/region": "us_east_1",
					"topology.kubernetes.io/zone":   "us_east_1a",
				},
			},
		},
	}

	mockAPI.EXPECT().GetSVMAggregateNames(ctx).Return([]string{"dummyPool1"}, nil)
	mockAPI.EXPECT().GetSVMAggregateAttributes(ctx).Return(map[string]string{"dummyPool1": "hdd"}, nil)

	_, physicalPool, virtualPool, err = InitializeStoragePoolsCommon(ctx, storageDriver, pool1.Attributes(), backendName)

	assert.NoError(t, err)
	assert.Equal(t, AllAggregates, physicalPool["dummyPool1"].InternalAttributes()[Aggregates])
	assert.Equal(t, AllAggregates, virtualPool["dummyBackend_pool_0"].InternalAttributes()[Aggregates])
}

func TestInitializeDisaggregatedStoragePoolsCommon(t *testing.T) {
	vserverAdminHost := ONTAPTEST_LOCALHOST
	vserverAggrName := ONTAPTEST_VSERVER_AGGR_NAME

	ctx := context.Background()
	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)
	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(true)

	storageDriver := newTestOntapASADriver(vserverAdminHost, "443", vserverAggrName, mockAPI)
	_ = PopulateASAConfigurationDefaults(ctx, &storageDriver.Config)

	backendName := "dummyBackend"
	storageDriver.Config.Region = "us_east_1"
	storageDriver.Config.Zone = "us_east_1a"
	storageDriver.Config.SANType = "iscsi"

	vpoolDefaults := drivers.OntapStorageDriverConfigDefaults{
		CommonStorageDriverConfigDefaults: drivers.CommonStorageDriverConfigDefaults{
			Size:         "10000",
			NameTemplate: "pool_{{.labels.Cluster}}_{{.volume.Namespace}}_{{.volume.RequestName}}",
		},
		QosPolicy:     "fakeQosPolicy",
		FormatOptions: "-b 4096",
	}
	storageDriver.Config.Storage = []drivers.OntapStorageDriverPool{
		{
			Region: "us_east_1",
			Zone:   "us_east_1b",
			SupportedTopologies: []map[string]string{
				{
					"topology.kubernetes.io/region": "us_east_1",
					"topology.kubernetes.io/zone":   "us_east_1b",
				},
			},
			OntapStorageDriverConfigDefaults: vpoolDefaults,
		},
	}

	// Test1 - Positive flow

	managedPool, _, virtualPools, err := initializeManagedStoragePoolsCommon(ctx, storageDriver,
		storageDriver.getStoragePoolAttributes(ctx), backendName)
	assert.NoError(t, err)
	assert.NotNil(t, managedPool, "Managed Pool not found when expected")
	assert.NotNil(t, virtualPools, "Virtual Pool not found when expected")

	// Physical pool attributes

	assert.Equal(t, "ssd", managedPool.Attributes()[Media].ToString())
	assert.Equal(t, "us_east_1", managedPool.Attributes()[Region].ToString())
	assert.Equal(t, "us_east_1a", managedPool.Attributes()[Zone].ToString())
	assert.Equal(t, "iscsi", managedPool.Attributes()[sa.SANType].ToString())
	assert.Equal(t, "true", managedPool.Attributes()[Encryption].ToString())
	assert.Equal(t, "false", managedPool.Attributes()[Replication].ToString())
	assert.Equal(t, "ontap-san", managedPool.Attributes()[BackendType].ToString())
	assert.Equal(t, "true", managedPool.Attributes()[Clones].ToString())
	assert.Equal(t, "thin", managedPool.Attributes()[ProvisioningType].ToString())
	assert.Equal(t, "true", managedPool.Attributes()[Snapshots].ToString())

	assert.Equal(t, "1G", managedPool.InternalAttributes()[Size])
	assert.Equal(t, "", managedPool.InternalAttributes()[NameTemplate])
	assert.Equal(t, "us_east_1", managedPool.InternalAttributes()[Region])
	assert.Equal(t, "us_east_1a", managedPool.InternalAttributes()[Zone])
	assert.Equal(t, "", managedPool.InternalAttributes()[SnapshotReserve])
	assert.Equal(t, "", managedPool.InternalAttributes()[SnapshotDir])
	assert.Equal(t, "", managedPool.InternalAttributes()[ExportPolicy])
	assert.Equal(t, "", managedPool.InternalAttributes()[QosPolicy])
	assert.Equal(t, "", managedPool.InternalAttributes()[AdaptiveQosPolicy])
	assert.Equal(t, "ext4", managedPool.InternalAttributes()[FileSystemType])
	assert.Equal(t, "true", managedPool.InternalAttributes()[SpaceAllocation])
	assert.Equal(t, "none", managedPool.InternalAttributes()[SpaceReserve])
	assert.Equal(t, "false", managedPool.InternalAttributes()[SplitOnClone])
	assert.Equal(t, "", managedPool.InternalAttributes()[UnixPermissions])
	assert.Equal(t, "", managedPool.InternalAttributes()[SecurityStyle])
	assert.Equal(t, "none", managedPool.InternalAttributes()[SnapshotPolicy])
	assert.Equal(t, "true", managedPool.InternalAttributes()[Encryption])
	assert.Equal(t, "false", managedPool.InternalAttributes()[LUKSEncryption])
	assert.Equal(t, "", managedPool.InternalAttributes()[TieringPolicy])
	assert.Equal(t, "", managedPool.InternalAttributes()[FormatOptions])

	assert.Nil(t, managedPool.SupportedTopologies())

	// Virtual pool attributes

	assert.Equal(t, "ssd", virtualPools["dummyBackend_pool_0"].Attributes()[Media].ToString())
	assert.Equal(t, "us_east_1", virtualPools["dummyBackend_pool_0"].Attributes()[Region].ToString())
	assert.Equal(t, "us_east_1b", virtualPools["dummyBackend_pool_0"].Attributes()[Zone].ToString())
	assert.Equal(t, "iscsi", virtualPools["dummyBackend_pool_0"].Attributes()[sa.SANType].ToString())
	assert.Equal(t, "true", virtualPools["dummyBackend_pool_0"].Attributes()[Encryption].ToString())
	assert.Equal(t, "false", virtualPools["dummyBackend_pool_0"].Attributes()[Replication].ToString())
	assert.Equal(t, "ontap-san", virtualPools["dummyBackend_pool_0"].Attributes()[BackendType].ToString())
	assert.Equal(t, "true", virtualPools["dummyBackend_pool_0"].Attributes()[Clones].ToString())
	assert.Equal(t, "thin", virtualPools["dummyBackend_pool_0"].Attributes()[ProvisioningType].ToString())
	assert.Equal(t, "true", virtualPools["dummyBackend_pool_0"].Attributes()[Snapshots].ToString())

	assert.Equal(t, "10000", virtualPools["dummyBackend_pool_0"].InternalAttributes()[Size])
	assert.Equal(t, "pool_{{.labels.Cluster}}_{{.volume.Namespace}}_{{.volume.RequestName}}_{{slice .volume.Name 4 9}}",
		virtualPools["dummyBackend_pool_0"].InternalAttributes()[NameTemplate])
	assert.Equal(t, "us_east_1", virtualPools["dummyBackend_pool_0"].InternalAttributes()[Region])
	assert.Equal(t, "us_east_1b", virtualPools["dummyBackend_pool_0"].InternalAttributes()[Zone])
	assert.Equal(t, "", virtualPools["dummyBackend_pool_0"].InternalAttributes()[SnapshotReserve])
	assert.Equal(t, "", virtualPools["dummyBackend_pool_0"].InternalAttributes()[SnapshotDir])
	assert.Equal(t, "", virtualPools["dummyBackend_pool_0"].InternalAttributes()[ExportPolicy])
	assert.Equal(t, "fakeQosPolicy", virtualPools["dummyBackend_pool_0"].InternalAttributes()[QosPolicy])
	assert.Equal(t, "", virtualPools["dummyBackend_pool_0"].InternalAttributes()[AdaptiveQosPolicy])
	assert.Equal(t, "ext4", virtualPools["dummyBackend_pool_0"].InternalAttributes()[FileSystemType])
	assert.Equal(t, "true", virtualPools["dummyBackend_pool_0"].InternalAttributes()[SpaceAllocation])
	assert.Equal(t, "none", virtualPools["dummyBackend_pool_0"].InternalAttributes()[SpaceReserve])
	assert.Equal(t, "false", virtualPools["dummyBackend_pool_0"].InternalAttributes()[SplitOnClone])
	assert.Equal(t, "", virtualPools["dummyBackend_pool_0"].InternalAttributes()[UnixPermissions])
	assert.Equal(t, "", virtualPools["dummyBackend_pool_0"].InternalAttributes()[SecurityStyle])
	assert.Equal(t, "none", virtualPools["dummyBackend_pool_0"].InternalAttributes()[SnapshotPolicy])
	assert.Equal(t, "true", virtualPools["dummyBackend_pool_0"].InternalAttributes()[Encryption])
	assert.Equal(t, "false", virtualPools["dummyBackend_pool_0"].InternalAttributes()[LUKSEncryption])
	assert.Equal(t, "", virtualPools["dummyBackend_pool_0"].InternalAttributes()[TieringPolicy])
	assert.Equal(t, "-b 4096", virtualPools["dummyBackend_pool_0"].InternalAttributes()[FormatOptions])

	assert.ElementsMatch(t, storageDriver.Config.Storage[0].SupportedTopologies,
		virtualPools["dummyBackend_pool_0"].SupportedTopologies())

	// Test2 - Invalid value of snapshotDir

	storageDriver2 := cloneTestOntapASADriver(storageDriver)
	storageDriver2.Config.SnapshotDir = "asdf"

	_, _, _, err = initializeManagedStoragePoolsCommon(ctx, storageDriver2,
		storageDriver2.getStoragePoolAttributes(ctx), backendName)

	assert.Error(t, err)
}

func TestValidateDataLIF(t *testing.T) {
	ctx := context.Background()
	dataLIFs := []string{"1.1.1.1", "2.2.2.2", "3.3.3.3", "4.4.4.4", "5.5.5.5", "::1", "127.0.0.1"}

	// Test1 : Invalid dataLIF passed
	dataLIF := "invalidHostName"

	addresses, err := ValidateDataLIF(ctx, dataLIF, dataLIFs)

	assert.Nil(t, addresses, "Unexpected response received")
	assert.Error(t, err)

	// Test2 : Valid dataLIF passed
	dataLIF = "localhost"

	addresses, err = ValidateDataLIF(ctx, dataLIF, dataLIFs)

	assert.NotNil(t, addresses, "Unexpected response received")
	assert.NoError(t, err)
}

func TestReconcileDataLIFs_AddsNewLIFsImmediately(t *testing.T) {
	current := []string{"1.1.1.1"}
	observed := []string{"1.1.1.1", "2.2.2.2"}

	next, added, removed := reconcileDataLIFs(current, observed)

	assert.Equal(t, []string{"1.1.1.1", "2.2.2.2"}, next, "new LIF should be adopted on the first pass")
	assert.Equal(t, []string{"2.2.2.2"}, added)
	assert.Empty(t, removed)
}

func TestReconcileDataLIFs_RemovesAbsentLIFImmediately(t *testing.T) {
	// A LIF that ONTAP no longer reports as up is out of service, and the cache follows the
	// observation directly.
	current := []string{"1.1.1.1", "2.2.2.2"}
	observed := []string{"1.1.1.1"}

	next, added, removed := reconcileDataLIFs(current, observed)

	assert.Equal(t, []string{"1.1.1.1"}, next, "an absent LIF should be dropped on the first pass")
	assert.Empty(t, added)
	assert.Equal(t, []string{"2.2.2.2"}, removed)
}

func TestReconcileDataLIFs_ReaddsReappearingLIF(t *testing.T) {
	// A LIF that vanishes and comes back is dropped and then re-adopted, each on the first pass.
	// A LIF that goes down for a takeover or an upgrade follows this same path, since only
	// operationally-up LIFs are observed.
	current := []string{"1.1.1.1", "2.2.2.2"}
	absent := []string{"1.1.1.1"}
	both := []string{"1.1.1.1", "2.2.2.2"}

	current, _, removed := reconcileDataLIFs(current, absent)
	assert.Equal(t, []string{"1.1.1.1"}, current)
	assert.Equal(t, []string{"2.2.2.2"}, removed)

	current, added, _ := reconcileDataLIFs(current, both)
	assert.Equal(t, []string{"1.1.1.1", "2.2.2.2"}, current)
	assert.Equal(t, []string{"2.2.2.2"}, added)
}

func TestReconcileDataLIFs_EmptyObservationIsNeverAdopted(t *testing.T) {
	// An empty result means the query failed or every LIF is down. It is not evidence that the
	// SVM lost every data LIF, and adopting it would strip portals from every subsequent publish.
	// This is the only guard left against a degraded response, so it carries more weight now that
	// a genuinely absent LIF is dropped on the first pass. Blank addresses are the same case:
	// they are skipped later, so treating [""] as a real observation would empty the cache.
	current := []string{"1.1.1.1", "2.2.2.2"}

	for _, observed := range [][]string{nil, {}, {""}, {"", ""}} {
		for i := 0; i < 5; i++ {
			next, added, removed := reconcileDataLIFs(current, observed)
			assert.Equal(t, current, next, "observed=%q pass %d", observed, i)
			assert.Empty(t, added)
			assert.Empty(t, removed)
		}
	}
}

func TestReconcileDataLIFs_PreservesOrderOfRetainedLIFs(t *testing.T) {
	// The first entry becomes the primary target portal, so retained LIFs must not be reordered
	// by a refresh or every republish would move it.
	current := []string{"3.3.3.3", "1.1.1.1", "2.2.2.2"}
	observed := []string{"1.1.1.1", "2.2.2.2", "3.3.3.3", "4.4.4.4"}

	next, added, _ := reconcileDataLIFs(current, observed)

	assert.Equal(t, []string{"3.3.3.3", "1.1.1.1", "2.2.2.2", "4.4.4.4"}, next)
	assert.Equal(t, []string{"4.4.4.4"}, added)
}

func TestReconcileDataLIFs_DeduplicatesInput(t *testing.T) {
	current := []string{"1.1.1.1", "1.1.1.1"}
	observed := []string{"1.1.1.1", "2.2.2.2", "2.2.2.2"}

	next, added, _ := reconcileDataLIFs(current, observed)

	assert.Equal(t, []string{"1.1.1.1", "2.2.2.2"}, next)
	assert.Equal(t, []string{"2.2.2.2"}, added)
}

func TestReconcileDataLIFs_IgnoresEmptyAddresses(t *testing.T) {
	observed := []string{"1.1.1.1", ""}

	next, _, _ := reconcileDataLIFs(nil, observed)

	assert.Equal(t, []string{"1.1.1.1"}, next)
}

func TestRefreshDataLIFCache_ReportsChange(t *testing.T) {
	ctx := context.Background()
	cache := []string{"1.1.1.1"}

	changed := refreshDataLIFCache(ctx, "backend", &cache, []string{"1.1.1.1", "2.2.2.2"})
	assert.True(t, changed, "adding a LIF is a change")
	assert.Equal(t, []string{"1.1.1.1", "2.2.2.2"}, cache)

	changed = refreshDataLIFCache(ctx, "backend", &cache, []string{"1.1.1.1", "2.2.2.2"})
	assert.False(t, changed, "a steady state is not a change")
	assert.Equal(t, []string{"1.1.1.1", "2.2.2.2"}, cache)

	changed = refreshDataLIFCache(ctx, "backend", &cache, []string{"1.1.1.1"})
	assert.True(t, changed, "removing a LIF is a change")
	assert.Equal(t, []string{"1.1.1.1"}, cache)
}

func TestReadDataLIFCache_ReturnsCopy(t *testing.T) {
	cache := []string{"1.1.1.1"}

	got := readDataLIFCache(&cache)
	got[0] = "9.9.9.9"

	assert.Equal(t, []string{"1.1.1.1"}, cache, "callers must not be able to mutate the cache")
}

// TestDataLIFCache_ConcurrentAccess exercises the path that made synchronization necessary in the
// first place: the reconcile loop writing the cache while publish operations read it.
func TestDataLIFCache_ConcurrentAccess(t *testing.T) {
	ctx := context.Background()
	cache := []string{"1.1.1.1"}

	var readers, writer sync.WaitGroup
	stop := make(chan struct{})

	writer.Add(1)
	go func() {
		defer writer.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			observed := []string{"1.1.1.1", fmt.Sprintf("10.0.0.%d", i%8)}
			refreshDataLIFCache(ctx, "backend", &cache, observed)
		}
	}()

	for i := 0; i < 8; i++ {
		readers.Add(1)
		go func() {
			defer readers.Done()
			for j := 0; j < 500; j++ {
				assert.NotEmpty(t, readDataLIFCache(&cache), "the cache must never be observed empty")
			}
		}()
	}

	readers.Wait()
	close(stop)
	writer.Wait()
}

func TestValidateStoragePrefixEconomy(t *testing.T) {
	// Test1: Valid storage prefix
	storagePrefix := "this-is-a-valid-prefix"

	err := ValidateStoragePrefixEconomy(storagePrefix)

	assert.NoError(t, err)

	// Test2: Invalid storage prefix
	storagePrefix = "this is an invalid prefix"

	err = ValidateStoragePrefixEconomy(storagePrefix)

	assert.Error(t, err)
}

func TestCheckAggregateLimitsForFlexvol(t *testing.T) {
	ctx := context.Background()
	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)
	flexVol := "fakeFlexVol"
	requestedSizeInt := 10000
	commonConfig := &drivers.CommonStorageDriverConfig{
		DebugTraceFlags: map[string]bool{"method": true},
	}
	config := &drivers.OntapStorageDriverConfig{
		CommonStorageDriverConfig: commonConfig,
	}
	volInfo := &api.Volume{
		Aggregates:   []string{},
		SpaceReserve: "10",
	}
	// Test1: Aggregate not found
	mockAPI.EXPECT().VolumeInfo(ctx, flexVol).Return(volInfo, nil)

	err := checkAggregateLimitsForFlexvol(ctx, flexVol, uint64(requestedSizeInt), *config, mockAPI)

	assert.Error(t, err)

	// Test2: VolInfo not found
	mockAPI.EXPECT().VolumeInfo(ctx, flexVol).Return(volInfo, errors.New("Error returned while getting volume info"))

	err = checkAggregateLimitsForFlexvol(ctx, flexVol, uint64(requestedSizeInt), *config, mockAPI)

	assert.Error(t, err)

	// Test3: Positive flow
	volInfo.Aggregates = []string{"fakeAggregate1"}
	mockAPI.EXPECT().VolumeInfo(ctx, flexVol).Return(volInfo, nil)

	err = checkAggregateLimitsForFlexvol(ctx, flexVol, uint64(requestedSizeInt), *config, mockAPI)

	assert.NoError(t, err)
}

func TestPopulateConfigurationDefaults(t *testing.T) {
	ctx := context.Background()

	mockOntapAPI := newMockOntapAPIWithFlags(t, true, false, false)

	commonConfig := &drivers.CommonStorageDriverConfig{
		DebugTraceFlags: map[string]bool{"method": true},
		StoragePrefix:   new("storagePrefix_"),
	}

	config := &drivers.OntapStorageDriverConfig{
		CommonStorageDriverConfig: commonConfig,
	}

	// Test : Check for SANType case
	config.SANType = "ISCSI"
	err := PopulateConfigurationDefaults(ctx, config, mockOntapAPI)
	assert.NoError(t, err)

	// Test - verify adAdminUser set
	config.ADAdminUser = "fakeUser"
	err = PopulateConfigurationDefaults(ctx, config, mockOntapAPI)
	assert.NoError(t, err)

	// Test - verify adAdminUser not set
	config.ADAdminUser = ""
	err = PopulateConfigurationDefaults(ctx, config, mockOntapAPI)
	assert.NoError(t, err)
	assert.Equal(t, DefaultADAdminUser, config.ADAdminUser)

	// Test1 - Positive flow with NASType SMB
	config.NASType = sa.SMB
	config.Size = "10000"

	err = PopulateConfigurationDefaults(ctx, config, mockOntapAPI)

	assert.NoError(t, err)

	// Test2 - Positive flow with NASType NFS
	config.NASType = sa.NFS
	config.Size = "10000"

	err = PopulateConfigurationDefaults(ctx, config, mockOntapAPI)

	assert.NoError(t, err)

	// Test3 - Invalid value of Size
	config.Size = "XYZ"

	err = PopulateConfigurationDefaults(ctx, config, mockOntapAPI)

	assert.Error(t, err)

	// Test4 - Snapshot policy other than "none"
	config.Size = "10000"
	config.SnapshotPolicy = "dummy"

	err = PopulateConfigurationDefaults(ctx, config, mockOntapAPI)

	assert.Equal(t, DefaultSnapshotReserve, config.SnapshotReserve)
	assert.NoError(t, err)

	// Test5 - AutoExportPolicy is set
	config.SnapshotPolicy = "none"
	config.AutoExportPolicy = true
	config.DriverContext = "csi"
	expected := "<automatic>"

	err = PopulateConfigurationDefaults(ctx, config, mockOntapAPI)

	assert.Equal(t, expected, config.ExportPolicy)
	assert.NoError(t, err)

	// Test6 - Driver context other than "csi"
	config.SnapshotPolicy = "none"
	config.AutoExportPolicy = false
	config.DriverContext = "docker"
	expected = "-o nfsvers=3"

	err = PopulateConfigurationDefaults(ctx, config, mockOntapAPI)

	assert.Equal(t, expected, config.NfsMountOptions)
	assert.NoError(t, err)

	// Test7 - Invalid value of Split on Clone
	config.DriverContext = "csi"
	config.SplitOnClone = "xyz"

	err = PopulateConfigurationDefaults(ctx, config, mockOntapAPI)

	assert.Error(t, err)

	// Test 8 - Invalid value for cloneSplitDelay
	config.SplitOnClone = "true"
	config.CloneSplitDelay = "-123"
	err = PopulateConfigurationDefaults(ctx, config, mockOntapAPI)
	assert.Error(t, err)

	config.SplitOnClone = ""
	config.CloneSplitDelay = ""

	// Test 9a - ext3 / verifying that the correct formatOptions are applied or not
	config.FileSystemType = "ext3"
	err = PopulateConfigurationDefaults(ctx, config, mockOntapAPI)
	assert.NoError(t, err)
	assert.Equal(t, DefaultExt3FormatOptions, config.FormatOptions)

	// Test 9b - ext4 / verifying that the correct formatOptions are applied or not

	config.FileSystemType = "ext4"
	err = PopulateConfigurationDefaults(ctx, config, mockOntapAPI)
	assert.NoError(t, err)
	assert.Equal(t, DefaultExt4FormatOptions, config.FormatOptions)

	// Test 9c - xfs / verifying that the correct formatOptions are applied or not
	config.FileSystemType = "xfs"
	err = PopulateConfigurationDefaults(ctx, config, mockOntapAPI)
	assert.NoError(t, err)
	assert.Equal(t, DefaultXfsFormatOptions, config.FormatOptions)

	// test 10 - Invalid value for denyNewVolumePools
	config.SplitOnClone = "false"
	config.CloneSplitDelay = "123"
	config.DenyNewVolumePools = "asdf"
	err = PopulateConfigurationDefaults(ctx, config, mockOntapAPI)
	assert.Error(t, err)

	// Test 11 - unified balanced placement
	config.DenyNewVolumePools = "false"
	config.UseBalancedPlacement = ""
	err = PopulateConfigurationDefaults(ctx, config, mockOntapAPI)
	assert.NoError(t, err)
	assert.Equal(t, DefaultUseBalancedPlacementUnified, config.UseBalancedPlacement)

	// Test 12 - disaggregated balanced placement
	mockOntapAPI = newMockOntapAPIWithFlags(t, true, true, false)
	mockOntapAPI.EXPECT().SupportsFeature(gomock.Any(), api.BalancedPlacement).Return(true).AnyTimes()
	config.UseBalancedPlacement = ""
	config.UseREST = new(true)
	err = PopulateConfigurationDefaults(ctx, config, mockOntapAPI)
	assert.NoError(t, err)
	assert.Equal(t, DefaultUseBalancedPlacementDisaggregated, config.UseBalancedPlacement)
}

func TestPopulateASAConfigurationDefaults(t *testing.T) {
	ctx := context.Background()

	commonConfig := &drivers.CommonStorageDriverConfig{
		DebugTraceFlags: map[string]bool{"method": true},
		DriverContext:   tridentconfig.ContextCSI,
	}

	// Check for correct defaults
	config := &drivers.OntapStorageDriverConfig{
		CommonStorageDriverConfig: commonConfig,
	}

	err := PopulateASAConfigurationDefaults(ctx, config)

	assert.NoError(t, err)
	assert.Equal(t, drivers.DefaultVolumeSize, config.Size)
	assert.Equal(t, drivers.DefaultTridentStoragePrefix, *config.StoragePrefix)
	assert.Equal(t, DefaultSpaceAllocation, config.SpaceAllocation)
	assert.Equal(t, DefaultSpaceReserve, config.SpaceReserve)
	assert.Equal(t, DefaultSnapshotPolicy, config.SnapshotPolicy)
	assert.Equal(t, DefaultASAEncryption, config.Encryption)
	assert.Equal(t, DefaultSplitOnClone, config.SplitOnClone)
	assert.Equal(t, strconv.FormatInt(DefaultCloneSplitDelay, 10), config.CloneSplitDelay)
	assert.Equal(t, drivers.DefaultFileSystemType, config.FileSystemType)
	assert.Equal(t, DefaultExt4FormatOptions, config.FormatOptions)
	assert.Equal(t, DefaultLuksEncryption, config.LUKSEncryption)
	assert.Equal(t, DefaultMirroring, config.Mirroring)
	assert.Equal(t, DefaultTieringPolicy, config.TieringPolicy)
	assert.Equal(t, sa.ISCSI, config.SANType)
	assert.Equal(t, "", config.NameTemplate)
	assert.Equal(t, "", config.NASType)
	assert.Equal(t, "", config.SnapshotReserve)
	assert.Equal(t, "", config.SnapshotDir)
	assert.Equal(t, "", config.UnixPermissions)
	assert.Equal(t, "", config.ExportPolicy)
	assert.Equal(t, "", config.SecurityStyle)

	// Check for alternate values
	config = &drivers.OntapStorageDriverConfig{
		CommonStorageDriverConfig: commonConfig,
	}
	config.Size = "2G"
	config.StoragePrefix = new("myPrefix")
	config.SpaceAllocation = "false"
	config.SpaceReserve = "volume"
	config.SnapshotPolicy = "hourly"
	config.Encryption = "false"
	config.SplitOnClone = "true"
	config.CloneSplitDelay = "20"
	config.FileSystemType = "xfs"
	config.FormatOptions = "-f"
	config.LUKSEncryption = "true"
	config.Mirroring = "true"
	config.TieringPolicy = "none"
	config.SANType = sa.FCP
	config.NameTemplate = "asdf"

	err = PopulateASAConfigurationDefaults(ctx, config)

	assert.NoError(t, err)
	assert.Equal(t, "2G", config.Size)
	assert.Equal(t, "myPrefix", *config.StoragePrefix)
	assert.Equal(t, "false", config.SpaceAllocation)
	assert.Equal(t, "volume", config.SpaceReserve)
	assert.Equal(t, "hourly", config.SnapshotPolicy)
	assert.Equal(t, "false", config.Encryption)
	assert.Equal(t, "true", config.SplitOnClone)
	assert.Equal(t, "20", config.CloneSplitDelay)
	assert.Equal(t, "xfs", config.FileSystemType)
	assert.Equal(t, "-f", config.FormatOptions)
	assert.Equal(t, "true", config.LUKSEncryption)
	assert.Equal(t, "true", config.Mirroring)
	assert.Equal(t, "none", config.TieringPolicy)
	assert.Equal(t, sa.FCP, config.SANType)
	assert.Equal(t, "asdf_{{slice .volume.Name 4 9}}", config.NameTemplate)

	// Check for invalid size
	config = &drivers.OntapStorageDriverConfig{
		CommonStorageDriverConfig: commonConfig,
	}
	config.Size = "XYZ"

	err = PopulateASAConfigurationDefaults(ctx, config)

	assert.Error(t, err)

	// Check for invalid split on clone
	config = &drivers.OntapStorageDriverConfig{
		CommonStorageDriverConfig: commonConfig,
	}
	config.SplitOnClone = "XYZ"

	err = PopulateASAConfigurationDefaults(ctx, config)

	assert.Error(t, err)

	// Check for invalid clone split delay
	config = &drivers.OntapStorageDriverConfig{
		CommonStorageDriverConfig: commonConfig,
	}
	config.CloneSplitDelay = "XYZ"

	err = PopulateASAConfigurationDefaults(ctx, config)

	assert.Error(t, err)
}

func TestNewOntapTelemetry(t *testing.T) {
	ctx := context.Background()
	vserverAdminHost := ONTAPTEST_LOCALHOST
	vserverAggrName := ONTAPTEST_VSERVER_AGGR_NAME

	storageDriver := newTestOntapNASDriver(vserverAdminHost, "443", vserverAggrName, tridentconfig.DriverContext("CSI"),
		false, nil)

	// Test-1 : Valid value of UsageHeartBeat
	storageDriver.Config.UsageHeartbeat = "3.0"

	telemetry := NewOntapTelemetry(ctx, storageDriver)

	assert.Equal(t, storageDriver.Name(), telemetry.Plugin)

	// Test-2 : Invalid value of UsageHeartBeat
	storageDriver.Config.UsageHeartbeat = "XYZ"

	telemetry = NewOntapTelemetry(ctx, storageDriver)

	assert.Equal(t, storageDriver.Name(), telemetry.Plugin)
}

func MockGetVolumeInfo(_ context.Context, volName string) (volume *api.Volume, err error) {
	volume = &api.Volume{
		Name:            volName,
		SnapshotPolicy:  "fakePolicy",
		SnapshotReserve: 10,
	}
	return volume, nil
}

func TestGetSnapshotReserveFromOntap(t *testing.T) {
	ctx := context.Background()
	volName := "fakeVolName"
	expected := 10
	// Test1: Positive flow
	snapshotReserveInt, err := getSnapshotReserveFromOntap(ctx, volName, MockGetVolumeInfo)

	assert.Equal(t, expected, snapshotReserveInt)
	assert.NoError(t, err)
}

func TestGetISCSIDataLIFsForReportingNodes(t *testing.T) {
	ctx := context.Background()
	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)
	ips := []string{"1.1.1.1", "2.2.2.2", "3.3.3.3", "4.4.4.4", "5.5.5.5", "6.6.6.6", "::1", "127.0.0.1"}
	lunPath := "dummyLunPath"
	iGroupName := "dummyIgroup"
	unmanagedimport := false

	// Test 1: No ips passed in
	ips = []string{}

	reportedNodes, err := getISCSIDataLIFsForReportingNodes(ctx, mockAPI, ips, lunPath, iGroupName, unmanagedimport)

	assert.Nil(t, reportedNodes)
	assert.Error(t, err)

	// Test2: unmanagedImport = false and reportedNodes = {}
	mockAPI.EXPECT().LunMapGetReportingNodes(ctx, iGroupName, lunPath).Return([]string{}, nil)
	ips = []string{"1.1.1.1", "2.2.2.2", "3.3.3.3", "4.4.4.4", "5.5.5.5", "6.6.6.6", "::1", "127.0.0.1"}

	reportedNodes, err = getISCSIDataLIFsForReportingNodes(ctx, mockAPI, ips, lunPath, iGroupName, unmanagedimport)

	assert.Nil(t, reportedNodes)
	assert.Error(t, err)

	// Test3: No dataLIFs reported by GetSLMDataLifs
	reportedNodes = []string{"fakeNode1"}
	mockAPI.EXPECT().LunMapGetReportingNodes(ctx, iGroupName, lunPath).Return(reportedNodes, nil)
	mockAPI.EXPECT().GetSLMDataLifs(ctx, ips, reportedNodes).Return([]string{"fakeNode1"},
		errors.New("Error getting DataLIFs"))
	ips = []string{"1.1.1.1", "2.2.2.2", "3.3.3.3", "4.4.4.4", "5.5.5.5", "6.6.6.6", "::1", "127.0.0.1"}

	reportedNodes, err = getISCSIDataLIFsForReportingNodes(ctx, mockAPI, ips, lunPath, iGroupName, unmanagedimport)

	assert.Nil(t, reportedNodes)
	assert.Error(t, err)
}

func TestInitializeOntapConfig(t *testing.T) {
	ctx := context.Background()
	commonConfig := &drivers.CommonStorageDriverConfig{
		DebugTraceFlags: map[string]bool{"method": true},
	}
	config := &drivers.OntapStorageDriverConfig{
		CommonStorageDriverConfig: commonConfig,
	}
	config.UseCHAP = true

	driverContext := "csi"
	configJSON := []byte{}

	backendSecret := map[string]string{"dummy": "fake"}

	// Test1: Invalid JSON
	configReturned, err := InitializeOntapConfig(ctx, tridentconfig.DriverContext(driverContext), string(configJSON),
		commonConfig, backendSecret)

	assert.Nil(t, configReturned)
	assert.Error(t, err)

	// Test2: Invalid secret
	configJSON, _ = json.Marshal(config)
	configReturned, err = InitializeOntapConfig(ctx, tridentconfig.DriverContext(driverContext), string(configJSON),
		commonConfig, backendSecret)

	assert.Nil(t, configReturned)
	assert.Error(t, err)

	// Test3: Two auth methods
	config.Username = "username"
	config.ClientPrivateKey = "clientPrivateKey"
	configJSON, _ = json.Marshal(config)

	configReturned, err = InitializeOntapConfig(ctx, tridentconfig.DriverContext(driverContext), string(configJSON),
		commonConfig, nil)

	assert.Error(t, err)
}

func TestResolveFlexvolSetSize(t *testing.T) {
	ctx := context.Background()
	flexvol := "economy_bucket"
	desiredBytes := uint64(50_000_000_000)
	currentBytes := uint64(100_000_000_000)

	t.Run("grow honorGrowMode clamps desired below current to current size", func(t *testing.T) {
		vol := &api.Volume{Size: strconv.FormatUint(currentBytes, 10), AutosizeMode: api.VolumeAutosizeModeGrow}
		effective, err := resolveFlexvolSetSize(ctx, flexvol, desiredBytes, vol, true)
		assert.NoError(t, err)
		assert.Equal(t, currentBytes, effective)
	})

	t.Run("honorGrowMode false uses desired size", func(t *testing.T) {
		vol := &api.Volume{Size: strconv.FormatUint(currentBytes, 10), AutosizeMode: api.VolumeAutosizeModeGrowShrink}
		effective, err := resolveFlexvolSetSize(ctx, flexvol, desiredBytes, vol, false)
		assert.NoError(t, err)
		assert.Equal(t, desiredBytes, effective)
	})

	t.Run("grow mode with honorGrowMode false uses desired below current", func(t *testing.T) {
		vol := &api.Volume{Size: strconv.FormatUint(currentBytes, 10), AutosizeMode: api.VolumeAutosizeModeGrow}
		effective, err := resolveFlexvolSetSize(ctx, flexvol, desiredBytes, vol, false)
		assert.NoError(t, err)
		assert.Equal(t, desiredBytes, effective)
	})

	t.Run("grow honorGrowMode uses desired when desired exceeds current", func(t *testing.T) {
		largerDesired := currentBytes + 1
		vol := &api.Volume{Size: strconv.FormatUint(currentBytes, 10), AutosizeMode: api.VolumeAutosizeModeGrow}
		effective, err := resolveFlexvolSetSize(ctx, flexvol, largerDesired, vol, true)
		assert.NoError(t, err)
		assert.Equal(t, largerDesired, effective)
	})
}

func TestSetFlexvolSize(t *testing.T) {
	ctx := context.Background()
	flexvol := "economy_bucket"
	sizeBytes := uint64(100_000_000_000)

	t.Run("skips VolumeSetSize when size matches vol", func(t *testing.T) {
		mockCtrl := gomock.NewController(t)
		mockAPI := mockapi.NewMockOntapAPI(mockCtrl)
		vol := &api.Volume{Size: strconv.FormatUint(sizeBytes, 10)}

		err := setFlexvolSize(ctx, mockAPI, flexvol, sizeBytes, vol)
		assert.NoError(t, err)
	})

	t.Run("calls VolumeSetSize when size differs from vol", func(t *testing.T) {
		mockCtrl := gomock.NewController(t)
		mockAPI := mockapi.NewMockOntapAPI(mockCtrl)
		mockAPI.EXPECT().VolumeSetSize(ctx, flexvol, strconv.FormatUint(sizeBytes, 10)).Return(nil)
		vol := &api.Volume{Size: strconv.FormatUint(sizeBytes+1, 10)}

		err := setFlexvolSize(ctx, mockAPI, flexvol, sizeBytes, vol)
		assert.NoError(t, err)
	})

	t.Run("calls VolumeSetSize when vol is nil", func(t *testing.T) {
		mockCtrl := gomock.NewController(t)
		mockAPI := mockapi.NewMockOntapAPI(mockCtrl)
		mockAPI.EXPECT().VolumeSetSize(ctx, flexvol, strconv.FormatUint(sizeBytes, 10)).Return(nil)

		err := setFlexvolSize(ctx, mockAPI, flexvol, sizeBytes, nil)
		assert.NoError(t, err)
	})
}

func TestApplyFlexvolSizeAfterLUNDelete(t *testing.T) {
	ctx := context.Background()
	flexvol := "economy_bucket"
	flexvolBytesBeforeDelete := uint64(10_000_000_000)
	deletedLunBytes := uint64(2_000_000_000)
	flexvolBytesAfterDelete := flexvolBytesBeforeDelete - deletedLunBytes

	t.Run("sets size to current minus deleted LUN", func(t *testing.T) {
		mockCtrl := gomock.NewController(t)
		mockAPI := mockapi.NewMockOntapAPI(mockCtrl)
		mockAPI.EXPECT().VolumeSetSize(
			ctx, flexvol, strconv.FormatUint(flexvolBytesAfterDelete, 10),
		).Return(nil)

		err := applyFlexvolSizeAfterLUNDelete(
			ctx, mockAPI, flexvol, flexvolBytesBeforeDelete, deletedLunBytes,
		)
		assert.NoError(t, err)
	})

	t.Run("rejects deleted LUN larger than Flexvol", func(t *testing.T) {
		mockCtrl := gomock.NewController(t)
		mockAPI := mockapi.NewMockOntapAPI(mockCtrl)

		err := applyFlexvolSizeAfterLUNDelete(
			ctx, mockAPI, flexvol, deletedLunBytes, flexvolBytesBeforeDelete,
		)
		assert.Error(t, err)
	})

	t.Run("uses pre-delete size when ONTAP already shrank flexvol", func(t *testing.T) {
		mockCtrl := gomock.NewController(t)
		mockAPI := mockapi.NewMockOntapAPI(mockCtrl)
		const ontapPostDeleteFlexvolBytes = uint64(7_000_000_000)

		// Target is 10GB − 2GB = 8GB. Post-delete 7GB − 2GB would over-shrink to 5GB; pre-delete baseline avoids that.
		assert.Greater(t, flexvolBytesAfterDelete, ontapPostDeleteFlexvolBytes)

		mockAPI.EXPECT().VolumeSetSize(
			ctx, flexvol, strconv.FormatUint(flexvolBytesAfterDelete, 10),
		).Return(nil)

		err := applyFlexvolSizeAfterLUNDelete(
			ctx, mockAPI, flexvol, flexvolBytesBeforeDelete, deletedLunBytes,
		)
		assert.NoError(t, err)
	})
}

func TestIsAutosizeOnlyGrow(t *testing.T) {
	assert.False(t, isAutosizeOnlyGrow(nil))
	assert.False(t, isAutosizeOnlyGrow(&api.Volume{}))
	assert.False(t, isAutosizeOnlyGrow(&api.Volume{AutosizeMode: api.VolumeAutosizeModeOff}))
	assert.False(t, isAutosizeOnlyGrow(&api.Volume{AutosizeMode: api.VolumeAutosizeModeGrowShrink}))
	assert.True(t, isAutosizeOnlyGrow(&api.Volume{AutosizeMode: api.VolumeAutosizeModeGrow}))
	assert.True(t, isAutosizeOnlyGrow(&api.Volume{AutosizeMode: "GROW"}))
}

func TestFlexvolSizeBytesFromVolume(t *testing.T) {
	size, err := flexvolSizeBytesFromVolume(&api.Volume{Size: "1073741824"})
	assert.NoError(t, err)
	assert.Equal(t, uint64(1073741824), size)

	_, err = flexvolSizeBytesFromVolume(&api.Volume{})
	assert.Error(t, err)

	_, err = flexvolSizeBytesFromVolume(nil)
	assert.Error(t, err)
}

func TestCalculateFlexvolEconomySizeBytes(t *testing.T) {
	ctx := context.Background()
	flexvol := "fakeName"
	volAttr := &api.Volume{
		SnapshotReserve:   1,
		SnapshotSpaceUsed: 2000,
	}
	newLunOrQtreeSizeBytes := 10000
	totalDiskLimitBytes := 50000

	// Test 1- usableSpaceSnapReserve is less than usableSpaceWithSnapshots
	expected := uint64(totalDiskLimitBytes + newLunOrQtreeSizeBytes + volAttr.SnapshotSpaceUsed)
	flexvolBytes := calculateFlexvolEconomySizeBytes(ctx, flexvol, volAttr, uint64(newLunOrQtreeSizeBytes),
		uint64(totalDiskLimitBytes))

	assert.Equal(t, expected, flexvolBytes)

	// Test 2- usableSpaceSnapReserve is more than usableSpaceWithSnapshots
	volAttr.SnapshotReserve = 70
	expected = uint64((float64)(newLunOrQtreeSizeBytes+totalDiskLimitBytes) / (1.0 - (float64(volAttr.SnapshotReserve) / 100.0)))

	flexvolBytes = calculateFlexvolEconomySizeBytes(ctx, flexvol, volAttr, uint64(newLunOrQtreeSizeBytes),
		uint64(totalDiskLimitBytes))

	assert.Equal(t, expected, flexvolBytes)
}

func TestLunUnmapIgroup_FailsToListLunMapInfo(t *testing.T) {
	ctx := context.Background()
	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)

	lunPath := "fakeLunPath"
	igroupName := "fakeigroupName"
	mockAPI.EXPECT().LunMapInfo(ctx, igroupName, lunPath).Return(0, errors.New("ontap api error"))

	err := LunUnmapIgroup(ctx, mockAPI, igroupName, lunPath)
	assert.Error(t, err)
}

func TestLunUnmapIgroup_ListsLunMapInfoForUnknownLunID(t *testing.T) {
	ctx := context.Background()
	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)

	lunPath := "fakeLunPath"
	igroupName := "fakeigroupName"

	// If LUN ID (first return param here) is negative, it means that it hasn't been published anywhere.
	mockAPI.EXPECT().LunMapInfo(ctx, igroupName, lunPath).Return(-1, nil)

	err := LunUnmapIgroup(ctx, mockAPI, igroupName, lunPath)
	assert.NoError(t, err)
}

func TestLunUnmapIgroup_FailsToUnmapLunFromIgroup(t *testing.T) {
	ctx := context.Background()
	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)

	lunPath := "fakeLunPath"
	igroupName := "fakeigroupName"

	// If LUN ID (first return param here) is negative, it means that it hasn't been published anywhere.
	mockAPI.EXPECT().LunMapInfo(ctx, igroupName, lunPath).Return(2, nil)
	mockAPI.EXPECT().LunUnmap(ctx, igroupName, lunPath).Return(errors.New("ontap api error"))

	err := LunUnmapIgroup(ctx, mockAPI, igroupName, lunPath)
	assert.Error(t, err)
}

func TestLunUnmapIgroup_Succeeds(t *testing.T) {
	ctx := context.Background()
	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)

	lunPath := "fakeLunPath"
	igroupName := "fakeigroupName"

	// If LUN ID (first return param here) is negative, it means that it hasn't been published anywhere.
	mockAPI.EXPECT().LunMapInfo(ctx, igroupName, lunPath).Return(2, nil)
	mockAPI.EXPECT().LunUnmap(ctx, igroupName, lunPath).Return(nil)

	err := LunUnmapIgroup(ctx, mockAPI, igroupName, lunPath)
	assert.NoError(t, err)
}

func TestDestroyUnmappedIgroup_FailsToListLUNsMappedToIgroup(t *testing.T) {
	ctx := context.Background()
	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)

	igroupName := "fakeigroupName"

	// If LUN ID (first return param here) is negative, it means that it hasn't been published anywhere.
	mockAPI.EXPECT().IgroupListLUNsMapped(ctx, igroupName).Return(nil, errors.New("ontap api error"))

	err := DestroyUnmappedIgroup(ctx, mockAPI, igroupName)
	assert.Error(t, err)
}

func TestDestroyUnmappedIgroup_FailsToDestroyEmptyIgroup(t *testing.T) {
	ctx := context.Background()
	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)

	igroupName := "fakeigroupName"

	// If LUN ID (first return param here) is negative, it means that it hasn't been published anywhere.
	mockAPI.EXPECT().IgroupListLUNsMapped(ctx, igroupName).Return(nil, nil)
	mockAPI.EXPECT().IgroupDestroy(ctx, igroupName).Return(errors.New("ontap api error"))

	err := DestroyUnmappedIgroup(ctx, mockAPI, igroupName)
	assert.Error(t, err)
}

func TestDestroyUnmappedIgroup_Succeeds(t *testing.T) {
	ctx := context.Background()
	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)

	igroupName := "fakeigroupName"

	// If LUN ID (first return param here) is negative, it means that it hasn't been published anywhere.
	mockAPI.EXPECT().IgroupListLUNsMapped(ctx, igroupName).Return(nil, nil)
	mockAPI.EXPECT().IgroupDestroy(ctx, igroupName).Return(nil)

	err := DestroyUnmappedIgroup(ctx, mockAPI, igroupName)
	assert.NoError(t, err)
}

func TestEnableSANPublishEnforcement_DoesNotEnableForUnmangedImport_ISCSI(t *testing.T) {
	ctx := context.Background()
	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)

	volName := "websterj_pvc_63a8ea3d_4213_4753_8b38_2da69c178ed0"
	internalVolName := "pvc_63a8ea3d_4213_4753_8b38_2da69c178ed0"
	lunPath := fmt.Sprintf("/vol/myBucket/storagePrefix_vol1_%s", internalVolName)
	volume := &storage.Volume{
		Config: &storage.VolumeConfig{
			Name:         volName,
			InternalName: internalVolName,
			AccessInfo: tridentmodels.VolumeAccessInfo{
				PublishEnforcement: false,
				IscsiAccessInfo: tridentmodels.IscsiAccessInfo{
					IscsiLunNumber: 1,
				},
			},
			ImportNotManaged: true,
		},
	}

	err := EnableSANPublishEnforcement(ctx, mockAPI, volume.Config, lunPath)
	assert.NoError(t, err)
	assert.False(t, volume.Config.AccessInfo.PublishEnforcement)
	assert.NotEqual(t, -1, volume.Config.AccessInfo.IscsiAccessInfo.IscsiLunNumber)
}

func TestEnableSANPublishEnforcement_FailsToUnmapLunFromAllIgroups_ISCSI(t *testing.T) {
	ctx := context.Background()
	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)

	volName := "websterj_pvc_63a8ea3d_4213_4753_8b38_2da69c178ed0"
	internalVolName := "pvc_63a8ea3d_4213_4753_8b38_2da69c178ed0"
	lunPath := fmt.Sprintf("/vol/myBucket/storagePrefix_vol1_%s", internalVolName)
	volume := &storage.Volume{
		Config: &storage.VolumeConfig{
			Name:         volName,
			InternalName: internalVolName,
			AccessInfo: tridentmodels.VolumeAccessInfo{
				PublishEnforcement: false,
				IscsiAccessInfo: tridentmodels.IscsiAccessInfo{
					IscsiLunNumber: 1,
				},
			},
			ImportNotManaged: false,
		},
	}
	mockAPI.EXPECT().LunListIgroupsMapped(ctx, gomock.Any()).Return(nil, errors.New("ontap api error"))

	err := EnableSANPublishEnforcement(ctx, mockAPI, volume.Config, lunPath)
	assert.Error(t, err)
	assert.False(t, volume.Config.AccessInfo.PublishEnforcement)
	assert.NotEqual(t, -1, volume.Config.AccessInfo.IscsiAccessInfo.IscsiLunNumber)
}

func TestEnableSANPublishEnforcement_Succeeds_ISCSI(t *testing.T) {
	ctx := context.Background()
	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)

	volName := "websterj_pvc_63a8ea3d_4213_4753_8b38_2da69c178ed0"
	internalVolName := "pvc_63a8ea3d_4213_4753_8b38_2da69c178ed0"
	lunPath := fmt.Sprintf("/vol/myBucket/storagePrefix_vol1_%s", internalVolName)
	volume := &storage.Volume{
		Config: &storage.VolumeConfig{
			Name:         volName,
			InternalName: internalVolName,
			AccessInfo: tridentmodels.VolumeAccessInfo{
				PublishEnforcement: false,
				IscsiAccessInfo: tridentmodels.IscsiAccessInfo{
					IscsiLunNumber: 1,
				},
			},
			ImportNotManaged: false,
		},
	}
	mockAPI.EXPECT().LunListIgroupsMapped(ctx, gomock.Any()).Return(nil, nil)

	err := EnableSANPublishEnforcement(ctx, mockAPI, volume.Config, lunPath)
	assert.NoError(t, err)
	assert.True(t, volume.Config.AccessInfo.PublishEnforcement)
	assert.Equal(t, int32(-1), volume.Config.AccessInfo.IscsiAccessInfo.IscsiLunNumber)
}

func TestEnableSANPublishEnforcement_DoesNotEnableForUnmangedImport_FCP(t *testing.T) {
	ctx := context.Background()
	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)

	volName := "trident_pvc_63a8ea3d_4213_4753_8b38_2da69c178ed0"
	internalVolName := "pvc_63a8ea3d_4213_4753_8b38_2da69c178ed0"
	lunPath := fmt.Sprintf("/vol/myBucket/storagePrefix_vol1_%s", internalVolName)
	volume := &storage.Volume{
		Config: &storage.VolumeConfig{
			Name:         volName,
			InternalName: internalVolName,
			AccessInfo: tridentmodels.VolumeAccessInfo{
				PublishEnforcement: false,
				FCPAccessInfo: tridentmodels.FCPAccessInfo{
					FCPLunNumber: 1,
				},
			},
			ImportNotManaged: true,
		},
	}

	err := EnableSANPublishEnforcement(ctx, mockAPI, volume.Config, lunPath)
	assert.NoError(t, err)
	assert.False(t, volume.Config.AccessInfo.PublishEnforcement)
	assert.NotEqual(t, -1, volume.Config.AccessInfo.FCPAccessInfo.FCPLunNumber)
}

func TestEnableSANPublishEnforcement_FailsToUnmapLunFromAllIgroups_FCP(t *testing.T) {
	ctx := context.Background()
	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)

	volName := "trident_pvc_63a8ea3d_4213_4753_8b38_2da69c178ed0"
	internalVolName := "pvc_63a8ea3d_4213_4753_8b38_2da69c178ed0"
	lunPath := fmt.Sprintf("/vol/myBucket/storagePrefix_vol1_%s", internalVolName)
	volume := &storage.Volume{
		Config: &storage.VolumeConfig{
			Name:         volName,
			InternalName: internalVolName,
			AccessInfo: tridentmodels.VolumeAccessInfo{
				PublishEnforcement: false,
				FCPAccessInfo: tridentmodels.FCPAccessInfo{
					FCPLunNumber: 1,
				},
			},
			ImportNotManaged: false,
		},
	}
	mockAPI.EXPECT().LunListIgroupsMapped(ctx, gomock.Any()).Return(nil, errors.New("ontap api error"))

	err := EnableSANPublishEnforcement(ctx, mockAPI, volume.Config, lunPath)
	assert.Error(t, err)
	assert.False(t, volume.Config.AccessInfo.PublishEnforcement)
	assert.NotEqual(t, -1, volume.Config.AccessInfo.FCPAccessInfo.FCPLunNumber)
}

func TestEnableSANPublishEnforcement_Succeeds_FCP(t *testing.T) {
	ctx := context.Background()
	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)

	volName := "trident_pvc_63a8ea3d_4213_4753_8b38_2da69c178ed0"
	internalVolName := "pvc_63a8ea3d_4213_4753_8b38_2da69c178ed0"
	lunPath := fmt.Sprintf("/vol/myBucket/storagePrefix_vol1_%s", internalVolName)
	volume := &storage.Volume{
		Config: &storage.VolumeConfig{
			Name:         volName,
			InternalName: internalVolName,
			AccessInfo: tridentmodels.VolumeAccessInfo{
				PublishEnforcement: false,
				FCPAccessInfo: tridentmodels.FCPAccessInfo{
					FCPLunNumber: 1,
				},
			},
			ImportNotManaged: false,
		},
	}
	mockAPI.EXPECT().LunListIgroupsMapped(ctx, gomock.Any()).Return(nil, nil)

	err := EnableSANPublishEnforcement(ctx, mockAPI, volume.Config, lunPath)
	assert.NoError(t, err)
	assert.True(t, volume.Config.AccessInfo.PublishEnforcement)
	assert.Equal(t, int32(-1), volume.Config.AccessInfo.FCPAccessInfo.FCPLunNumber)
}

func TestGetNodeSpecificIgroup(t *testing.T) {
	tests := map[string]struct {
		node, uuid string
		truncate   bool
	}{
		"get igroup name does not truncate with short node names": {
			node:     "node12345678910.my.fqdn",
			uuid:     "b11ad8a0-f182-420f-b00e-d82ce9d80962",
			truncate: false,
			// node12345678910.my.fqdn-b11ad8a0-f182-420f-b00e-d82ce9d80962
		},
		"get igroup name does not truncate when generated igroup name < max igroup length": {
			node:     "node12345678910.my.fqdn-12345678910-12345678910-1234567891",
			uuid:     "b11ad8a0-f182-420f-b00e-d82ce9d80962",
			truncate: false,
			// node12345678910.my.fqdn-12345678910-12345678910-1234567891-b11ad8a0-f182-420f-b00e-d82ce9d80962
		},
		"get igroup name does not truncate when generated igroup name = max igroup length": {
			node:     "node12345678910.my.fqdn-12345678910-12345678910-12345678910",
			uuid:     "b11ad8a0-f182-420f-b00e-d82ce9d80962",
			truncate: false,
			// node12345678910.my.fqdn-12345678910-12345678910-12345678910-b11ad8a0-f182-420f-b00e-d82ce9d80962
		},
		"get igroup name does truncate when node is < max igroup length and generated igroup name > max igroup length": {
			node:     "node12345678910.my.fqdn-12345678910-12345678910-12345678910-12345678910-12345678910-12345678910",
			uuid:     "b11ad8a0-f182-420f-b00e-d82ce9d80962",
			truncate: true,
			// node12345678910.my.fqdn-12345678910-12345678910-12345678910-b11ad8a0-f182-420f-b00e-d82ce9d80962
		},
		"get igroup name does truncate when node is > max igroup length and generated igroup name > max igroup length": {
			node:     "node12345678910.my.fqdn-12345678910-12345678910-12345678910-12345678910-12345678910-123456789101",
			uuid:     "b11ad8a0-f182-420f-b00e-d82ce9d80962",
			truncate: true,
			// node12345678910.my.fqdn-12345678910-12345678910-12345678910-b11ad8a0-f182-420f-b00e-d82ce9d80962
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			igroup := getNodeSpecificIgroupName(test.node, test.uuid)
			assert.LessOrEqual(t, len(igroup), MaximumIgroupNameLength)
			assert.Contains(t, igroup, test.uuid)
			if test.truncate {
				assert.NotContains(t, igroup, test.node)
			} else {
				assert.Contains(t, igroup, test.node)
			}
		})
	}
}

func TestRemoveIgroupFromList(t *testing.T) {
	tests := []struct {
		message             string
		Igroup              string
		IscsiIgroupNameList string
		ExpectedOutput      string
	}{
		{
			"remove Igroup", "fakeigroupName2", "fakeigroupName1,fakeigroupName2",
			"fakeigroupName1",
		},
		{
			"IscsiIgroupNameList size 1", "fakeigroupName1", "fakeigroupName1",
			"",
		},
		{
			"Empty IscsiIgroupName", "", "fakeigroupName1,fakeigroupName2",
			"fakeigroupName1,fakeigroupName2",
		},
		{
			"remove Igroup from middle of string", "fakeigroupName2", "fakeigroupName1,fakeigroupName2,fakeigroupName3",
			"fakeigroupName1,fakeigroupName3",
		},
		{"Empty IscsiIgroupNameList", "fakeigroupName2", "", ""},
	}

	for _, test := range tests {
		t.Run(test.message, func(t *testing.T) {
			IgroupList := removeIgroupFromIscsiIgroupList(test.IscsiIgroupNameList, test.Igroup)
			assert.Equal(t, test.ExpectedOutput, IgroupList)
		})
	}
}

func TestGetSVMState(t *testing.T) {
	ctx := context.Background()
	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)
	mockAPI.EXPECT().IsSANOptimized().Return(false).AnyTimes()
	mockAPI.EXPECT().IsDisaggregated().Return(false).AnyTimes()

	var derivedPoolsNil []string
	var aggrsNil []string
	dataLIFs := []string{"1.2.3.4"}
	derivedPools := []string{"aggr1"}
	existingPools := []string{"aggr1"}

	// Format for every test:
	// Calls needed.
	// NewLine
	// Test itself.

	// Test 1
	// a: API.GetSVMState returns error
	mockAPI.EXPECT().GetSVMState(gomock.Any()).Return("TestStateInvalid", errors.New("GetSVMState returned error"))

	state, code := getSVMState(ctx, mockAPI, sa.ISCSI, derivedPoolsNil, aggrsNil...)
	assert.Equal(t, StateReasonSVMUnreachable, state, "state returned should be TestStateUnknown")
	assert.False(t, code.Contains(storage.BackendStatePoolsChange), "Should not be pool change")
	assert.False(t, code.Contains(storage.BackendStateAPIVersionChange), "Should not be API version change")

	// Test 2
	// a: SVM is stopped
	mockAPI.EXPECT().GetSVMState(gomock.Any()).Return(models.SvmStateStopped, nil).Times(1)

	state, code = getSVMState(ctx, mockAPI, sa.ISCSI, derivedPoolsNil, aggrsNil...)
	assert.Equal(t, StateReasonSVMStopped, state, "state should be SVM stopped")
	assert.False(t, code.Contains(storage.BackendStatePoolsChange), "Should not be pool change")
	assert.False(t, code.Contains(storage.BackendStateAPIVersionChange), "Should not be API version change")

	mockAPI.EXPECT().GetSVMState(gomock.Any()).Return(models.SvmStateRunning, nil).AnyTimes()

	// Test 3
	// a: client.GetSVMAggregateNames returns error
	mockAPI.EXPECT().GetSVMAggregateNames(ctx).Return(derivedPoolsNil, errors.New("API call returned error")).Times(1)
	mockAPI.EXPECT().NetInterfaceGetDataLIFs(ctx, gomock.Any()).Return(upDataLIFs(dataLIFs...), nil).Times(1)
	mockAPI.EXPECT().APIVersion(ctx, true).Return("9.14.1", nil).Times(1)
	mockAPI.EXPECT().APIVersion(ctx, false).Return("9.14.1", nil).Times(1)

	state, code = getSVMState(ctx, mockAPI, sa.ISCSI, derivedPoolsNil, aggrsNil...)
	assert.False(t, code.Contains(storage.BackendStateReasonChange), "Should not be reason change")
	assert.False(t, code.Contains(storage.BackendStatePoolsChange), "Should not be pool change")
	assert.False(t, code.Contains(storage.BackendStateAPIVersionChange), "Should not be API version change")

	// b: client.GetSVMAggregateNames returns empty list
	mockAPI.EXPECT().GetSVMAggregateNames(ctx).Return(nil, nil).Times(1)

	state, code = getSVMState(ctx, mockAPI, sa.ISCSI, []string{"aggr1"}, aggrsNil...)
	assert.False(t, code.Contains(storage.BackendStateReasonChange), "Should not be reason change")
	assert.False(t, code.Contains(storage.BackendStateAPIVersionChange), "Should not be API version change")
	assert.True(t, code.Contains(storage.BackendStatePoolsChange), "Should be a pool change")
	assert.Equal(t, StateReasonNoAggregates, state, "Reason should be StateReasonNoAggregates")

	// c: client.GetSVMAggregateNames returns non-empty list, config.Aggregate is missing
	mockAPI.EXPECT().GetSVMAggregateNames(ctx).Return([]string{"aggr1", "aggr2"}, nil).Times(1)

	state, code = getSVMState(ctx, mockAPI, sa.ISCSI, []string{"aggr1"}, []string{"aggr3"}...)
	assert.False(t, code.Contains(storage.BackendStateReasonChange), "Should not be reason change")
	assert.False(t, code.Contains(storage.BackendStateAPIVersionChange), "Should not be API version change")
	assert.True(t, code.Contains(storage.BackendStatePoolsChange), "Should be a pool change")
	assert.Equal(t, StateReasonMissingAggregate, state, "Reason should be equal to StateReasonMissingAggregate")

	// d: client.GetSVMAggregateNames returns non-empty list, config.Aggregate is present, also no change in pool
	mockAPI.EXPECT().GetSVMAggregateNames(ctx).Return([]string{"aggr1"}, nil).Times(1)
	mockAPI.EXPECT().NetInterfaceGetDataLIFs(ctx, gomock.Any()).Return(upDataLIFs(dataLIFs...), nil).Times(1)
	mockAPI.EXPECT().APIVersion(ctx, true).Return("9.14.1", nil).Times(1)
	mockAPI.EXPECT().APIVersion(ctx, false).Return("9.14.1", nil).Times(1)

	state, code = getSVMState(ctx, mockAPI, sa.ISCSI, []string{"aggr1"}, []string{"aggr1"}...)
	assert.False(t, code.Contains(storage.BackendStateReasonChange), "Should not be reason change")
	assert.False(t, code.Contains(storage.BackendStateAPIVersionChange), "Should not be API version change")
	assert.False(t, code.Contains(storage.BackendStatePoolsChange), "Should be no pool change")
	assert.Equal(t, "", state, "Reason should be empty")

	// e: client.GetSVMAggregateNames returns non-empty list, config.Aggregate is "", also no change in pool
	mockAPI.EXPECT().GetSVMAggregateNames(ctx).Return([]string{"aggr1"}, nil).Times(1)
	mockAPI.EXPECT().NetInterfaceGetDataLIFs(ctx, gomock.Any()).Return(upDataLIFs(dataLIFs...), nil).Times(1)
	mockAPI.EXPECT().APIVersion(ctx, true).Return("9.14.1", nil).Times(1)
	mockAPI.EXPECT().APIVersion(ctx, false).Return("9.14.1", nil).Times(1)

	state, code = getSVMState(ctx, mockAPI, sa.ISCSI, []string{"aggr1"}, "")
	assert.False(t, code.Contains(storage.BackendStateReasonChange), "Should not be reason change")
	assert.False(t, code.Contains(storage.BackendStateAPIVersionChange), "Should not be API version change")
	assert.False(t, code.Contains(storage.BackendStatePoolsChange), "Should be no pool change")
	assert.Equal(t, "", state, "Reason should be empty")

	mockAPI.EXPECT().GetSVMAggregateNames(ctx).Return(derivedPools, nil).AnyTimes()

	// Test 4
	// a: error getting data LIFs
	mockAPI.EXPECT().NetInterfaceGetDataLIFs(ctx, gomock.Any()).Return(upDataLIFs(dataLIFs...), errors.New("API call returned error")).Times(1)

	state, code = getSVMState(ctx, mockAPI, sa.ISCSI, existingPools)
	assert.False(t, code.Contains(storage.BackendStateReasonChange), "Should not be reason change")
	assert.False(t, code.Contains(storage.BackendStateAPIVersionChange), "Should not be API version change")
	assert.False(t, code.Contains(storage.BackendStatePoolsChange), "Should be no pool change")
	assert.Equal(t, StateReasonDataLIFsDown, state, "Reason should be equal to StateReasonDataLIFsDown")

	// b: no data LIFs in up state
	mockAPI.EXPECT().NetInterfaceGetDataLIFs(ctx, gomock.Any()).Return(nil, nil).Times(1)

	state, code = getSVMState(ctx, mockAPI, sa.ISCSI, existingPools)
	assert.False(t, code.Contains(storage.BackendStateReasonChange), "Should not be reason change")
	assert.False(t, code.Contains(storage.BackendStateAPIVersionChange), "Should not be API version change")
	assert.False(t, code.Contains(storage.BackendStatePoolsChange), "Should be no pool change")
	assert.Equal(t, StateReasonDataLIFsDown, state, "Reason should be equal to StateReasonDataLIFsDown")

	// c: all well
	mockAPI.EXPECT().NetInterfaceGetDataLIFs(ctx, gomock.Any()).Return(upDataLIFs(dataLIFs...), nil).Times(1)
	mockAPI.EXPECT().APIVersion(ctx, true).Return("9.14.1", nil).Times(1)
	mockAPI.EXPECT().APIVersion(ctx, false).Return("9.14.1", nil).Times(1)

	state, code = getSVMState(ctx, mockAPI, sa.ISCSI, existingPools)
	assert.False(t, code.Contains(storage.BackendStateReasonChange), "Should not be reason change")
	assert.False(t, code.Contains(storage.BackendStateAPIVersionChange), "Should not be API version change")
	assert.False(t, code.Contains(storage.BackendStatePoolsChange), "Should be no pool change")
	assert.Equal(t, "", state, "Reason should be empty")

	mockAPI.EXPECT().NetInterfaceGetDataLIFs(ctx, gomock.Any()).Return(upDataLIFs(dataLIFs...), nil).AnyTimes()

	// d: error getting FC data LIFs
	mockAPI.EXPECT().NetFcpInterfaceGetDataLIFs(ctx, gomock.Any()).Return(dataLIFs,
		errors.New("API call returned error")).Times(1)

	state, code = getSVMState(ctx, mockAPI, sa.FCP, existingPools)
	assert.False(t, code.Contains(storage.BackendStateReasonChange), "Should not be reason change")
	assert.False(t, code.Contains(storage.BackendStateAPIVersionChange), "Should not be API version change")
	assert.False(t, code.Contains(storage.BackendStatePoolsChange), "Should be no pool change")
	assert.Equal(t, StateReasonDataLIFsDown, state, "Reason should be equal to StateReasonDataLIFsDown")

	// e: no FC data LIFs in up state
	mockAPI.EXPECT().NetFcpInterfaceGetDataLIFs(ctx, gomock.Any()).Return(nil, nil).Times(1)

	state, code = getSVMState(ctx, mockAPI, sa.FCP, existingPools)
	assert.False(t, code.Contains(storage.BackendStateReasonChange), "Should not be reason change")
	assert.False(t, code.Contains(storage.BackendStateAPIVersionChange), "Should not be API version change")
	assert.False(t, code.Contains(storage.BackendStatePoolsChange), "Should be no pool change")
	assert.Equal(t, StateReasonDataLIFsDown, state, "Reason should be equal to StateReasonDataLIFsDown")

	// f: all well with FC.
	mockAPI.EXPECT().NetFcpInterfaceGetDataLIFs(ctx, gomock.Any()).Return(dataLIFs, nil).Times(1)
	mockAPI.EXPECT().APIVersion(ctx, true).Return("9.14.1", nil).Times(1)
	mockAPI.EXPECT().APIVersion(ctx, false).Return("9.14.1", nil).Times(1)

	state, code = getSVMState(ctx, mockAPI, sa.FCP, existingPools)
	assert.False(t, code.Contains(storage.BackendStateReasonChange), "Should not be reason change")
	assert.False(t, code.Contains(storage.BackendStateAPIVersionChange), "Should not be API version change")
	assert.False(t, code.Contains(storage.BackendStatePoolsChange), "Should be no pool change")
	assert.Equal(t, "", state, "Reason should be empty")

	mockAPI.EXPECT().NetInterfaceGetDataLIFs(ctx, gomock.Any()).Return(upDataLIFs(dataLIFs...), nil).AnyTimes()

	// Test 5
	// a: current ONTAP version > cached ONTAP version
	mockAPI.EXPECT().APIVersion(ctx, false).Return("9.15.1", nil).Times(1)
	mockAPI.EXPECT().APIVersion(ctx, true).Return("9.14.1", nil).Times(1)

	state, code = getSVMState(ctx, mockAPI, sa.ISCSI, existingPools)
	assert.False(t, code.Contains(storage.BackendStateReasonChange), "Should not be reason change")
	assert.False(t, code.Contains(storage.BackendStatePoolsChange), "Should be no pool change")
	assert.True(t, code.Contains(storage.BackendStateAPIVersionChange), "Should reflect change in ONTAP version")

	// b: current ONTAP version = cached ONTAP version
	mockAPI.EXPECT().APIVersion(ctx, false).Return("9.14.1", nil).Times(1)
	mockAPI.EXPECT().APIVersion(ctx, true).Return("9.14.1", nil).Times(1)

	state, code = getSVMState(ctx, mockAPI, sa.ISCSI, existingPools)
	assert.False(t, code.Contains(storage.BackendStateAPIVersionChange), "Should reflect NO change in ONTAP version")

	// c: current ONTAP version < cached ONTAP version
	mockAPI.EXPECT().APIVersion(ctx, false).Return("9.13.1", nil).Times(1)
	mockAPI.EXPECT().APIVersion(ctx, true).Return("9.14.1", nil).Times(1)

	state, code = getSVMState(ctx, mockAPI, sa.ISCSI, existingPools)
	assert.True(t, code.Contains(storage.BackendStateAPIVersionChange), "Should reflect change in ONTAP version")

	// d: error in fetching the api version
	mockAPI.EXPECT().APIVersion(ctx, true).Return("", errors.New("API call returned error")).Times(1)

	state, code = getSVMState(ctx, mockAPI, sa.ISCSI, existingPools)
	assert.False(t, code.Contains(storage.BackendStateAPIVersionChange), "Should not be API version change")

	// Creating a ZAPI mock client, to test the same scenario as above, just specific to ZAPI.
	// e: current ONTAP version > cached ONTAP version
	mockZapiClient := mockapi.NewMockZapiClientInterface(mockCtrl)
	mockONTAPZAPI, _ := api.NewOntapAPIZAPIFromZapiClientInterface(mockZapiClient)
	mockZapiClient.EXPECT().GetSVMState(gomock.Any()).Return(models.SvmStateRunning, nil)
	mockZapiClient.EXPECT().SVMGetAggregateNames().Return(derivedPools, nil)
	mockZapiClient.EXPECT().NetInterfaceGetDataLIFs(ctx, gomock.Any()).Return(upDataLIFs(dataLIFs...), nil)
	mockZapiClient.EXPECT().SystemGetOntapiVersion(ctx, true).Return("1.241", nil)
	mockZapiClient.EXPECT().SystemGetOntapiVersion(ctx, false).Return("1.251", nil)

	state, code = getSVMState(ctx, mockONTAPZAPI, sa.ISCSI, existingPools)
	assert.True(t, code.Contains(storage.BackendStateAPIVersionChange), "Should reflect change in ONTAP version")

	// f: current ONTAP version < cached ONTAP version
	mockZapiClient.EXPECT().GetSVMState(gomock.Any()).Return(models.SvmStateRunning, nil)
	mockZapiClient.EXPECT().SVMGetAggregateNames().Return(derivedPools, nil)
	mockZapiClient.EXPECT().NetInterfaceGetDataLIFs(ctx, gomock.Any()).Return(upDataLIFs(dataLIFs...), nil)
	mockZapiClient.EXPECT().SystemGetOntapiVersion(ctx, false).Return("1.241", nil)
	mockZapiClient.EXPECT().SystemGetOntapiVersion(ctx, true).Return("1.251", nil)

	state, code = getSVMState(ctx, mockONTAPZAPI, sa.ISCSI, existingPools)
	assert.True(t, code.Contains(storage.BackendStateAPIVersionChange), "Should reflect change in ONTAP version")

	// g: current ONTAP version = cached ONTAP version
	mockZapiClient.EXPECT().GetSVMState(gomock.Any()).Return(models.SvmStateRunning, nil)
	mockZapiClient.EXPECT().SVMGetAggregateNames().Return(derivedPools, nil)
	mockZapiClient.EXPECT().NetInterfaceGetDataLIFs(ctx, gomock.Any()).Return(upDataLIFs(dataLIFs...), nil)
	mockZapiClient.EXPECT().SystemGetOntapiVersion(ctx, false).Return("1.251", nil)
	mockZapiClient.EXPECT().SystemGetOntapiVersion(ctx, true).Return("1.251", nil)

	state, code = getSVMState(ctx, mockONTAPZAPI, sa.ISCSI, existingPools)
	assert.False(t, code.Contains(storage.BackendStateAPIVersionChange), "Should reflect NO change in ONTAP version")
}

func TestGetSVMState_DisaggregatedSkipsAggregateCheck(t *testing.T) {
	tests := []struct {
		name          string
		sanOptimized  bool
		disaggregated bool
		poolsChanged  bool
	}{
		{name: "ASA r2", sanOptimized: true, disaggregated: true, poolsChanged: false},
		{name: "AFX", sanOptimized: false, disaggregated: true, poolsChanged: false},
		{name: "Unified", sanOptimized: false, disaggregated: false, poolsChanged: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			mockAPI := mockapi.NewMockOntapAPI(gomock.NewController(t))
			mockAPI.EXPECT().IsSANOptimized().Return(tt.sanOptimized).AnyTimes()
			mockAPI.EXPECT().IsDisaggregated().Return(tt.disaggregated).AnyTimes()
			mockAPI.EXPECT().GetSVMState(gomock.Any()).Return(models.SvmStateRunning, nil)
			if !tt.disaggregated {
				mockAPI.EXPECT().GetSVMAggregateNames(ctx).Return([]string{"aggr1"}, nil)
			}
			mockAPI.EXPECT().NetInterfaceGetDataLIFs(ctx, sa.ISCSI).Return(upDataLIFs("1.2.3.4"), nil)
			mockAPI.EXPECT().APIVersion(ctx, true).Return("9.17.1", nil)
			mockAPI.EXPECT().APIVersion(ctx, false).Return("9.17.1", nil)

			state, code := getSVMState(ctx, mockAPI, sa.ISCSI, []string{managedStoragePoolName})

			assert.Equal(t, "", state)
			assert.Equal(t, tt.poolsChanged, code.Contains(storage.BackendStatePoolsChange))
		})
	}
}

func TestConstructLabelsFromConfigs(t *testing.T) {
	ctx := context.Background()

	pool := storage.NewStoragePool(nil, "dummyPool")
	volConfig := &storage.VolumeConfig{Name: "testVol"}
	commonConfig := &drivers.CommonStorageDriverConfig{
		DebugTraceFlags: map[string]bool{"method": true},
		StoragePrefix:   new("trident"),
	}

	_, err := ConstructLabelsFromConfigs(ctx, pool, volConfig, commonConfig, api.MaxNASLabelLength)

	assert.Nil(t, err)
}

func TestConstructLabelsFromConfigs_LabelTemplate(t *testing.T) {
	ctx := context.Background()

	pool1 := storage.NewStoragePool(nil, "dummyPool")
	pool1.Attributes()["labels"] = sa.NewLabelOffer(map[string]string{
		"template": `{{.volume.Name}}`,
	})
	volConfig := &storage.VolumeConfig{
		Name: "testVol",
	}
	storagePrefix := "trident"
	commonConfig := &drivers.CommonStorageDriverConfig{
		DebugTraceFlags: map[string]bool{"method": true},
		StoragePrefix:   &storagePrefix,
	}

	// Test 1: Positive test
	expectedLabel := "{\"provisioning\":{\"template\":\"testVol\"}}"
	label, err := ConstructLabelsFromConfigs(ctx, pool1, volConfig, commonConfig, api.MaxSANLabelLength)

	// Test 2: Template has invalid volume field. The template execution failed.
	assert.Nil(t, err)
	assert.Equal(t, expectedLabel, label)

	pool2 := storage.NewStoragePool(nil, "dummyPool")
	pool2.Attributes()["labels"] = sa.NewLabelOffer(map[string]string{
		"template": `pool_{{.volume.Name}}_{{.volume.InvalidFeild}}`,
	})

	expectedLabel = "{\"provisioning\":{\"template\":\"pool_{{.volume.Name}}_{{.volume.InvalidFeild}}\"}}"
	label, err = ConstructLabelsFromConfigs(ctx, pool2, volConfig, commonConfig, api.MaxNASLabelLength)

	assert.Nil(t, err)
	assert.Equal(t, expectedLabel, label)

	// Test 3: The template is missing curly bracket. Template execution fail and label contain string in
	pool3 := storage.NewStoragePool(nil, "dummyPool")
	pool3.Attributes()["labels"] = sa.NewLabelOffer(map[string]string{
		"template": `{{.volume.Name}}_{{.volume.InvalidFeild`,
	})

	expectedLabel = "{\"provisioning\":{\"template\":\"{{.volume.Name}}_{{.volume.InvalidFeild\"}}"
	label, err = ConstructLabelsFromConfigs(ctx, pool3, volConfig, commonConfig, api.MaxNASLabelLength)

	assert.Nil(t, err)
	assert.Equal(t, expectedLabel, label)

	pool4 := storage.NewStoragePool(nil, "dummyPool")
	pool4.Attributes()["labels"] = sa.NewLabelOffer(map[string]string{
		"template": `pool_{{.volume.Name}}_{{.volume.Namespace}}_tridentSanVolumethisIsATestLabelWhoseLengthShouldExceed1023Characters_AddingSomeRandomCharacters_" +
			"V88bESTQlRIWRSS40sx9ND8P9yPf0LV8jPofiqtTp2iIXgotGh83zZ1HEeFlMGxZlIcOiPdoi07cJ" +
			"bQBuHvTRNX6pHRKUXaIrjEpygM4SpaqHYdZ8O1k2meeugg7eXu4dPhqetI3Sip3W4v9QuFkh1YBaI"`,
	})
	volConfig = &storage.VolumeConfig{
		Name:      "testVol",
		Namespace: "Trident",
	}
	storagePrefix = "trident"
	commonConfig = &drivers.CommonStorageDriverConfig{
		DebugTraceFlags: map[string]bool{"method": true},
		StoragePrefix:   &storagePrefix,
	}

	expectedLabel = "{\"provisioning\":{\"template\":\"testVol\"}}"
	label, err = ConstructLabelsFromConfigs(ctx, pool4, volConfig, commonConfig, api.MaxSANLabelLength)

	assert.Error(t, err)
}

func TestValidateStoragePools_Templatizedlabels_virtualPool(t *testing.T) {
	vserverAdminHost := ONTAPTEST_LOCALHOST
	vserverAggrName := ONTAPTEST_VSERVER_AGGR_NAME

	storageDriver := newTestOntapNASDriver(vserverAdminHost, "443", vserverAggrName,
		tridentconfig.DriverContext("CSI"), false, nil)
	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)
	storageDriver.API = mockAPI
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)
	mockAPI.EXPECT().IsSANOptimized().AnyTimes().Return(false)
	mockAPI.EXPECT().SupportsFeature(gomock.Any(), api.BalancedPlacement).Return(false).AnyTimes()

	physicalPools := map[string]storage.Pool{}
	virtualPools := map[string]storage.Pool{"test": getValidOntapNASPool()}

	cases := []struct {
		Name          string
		labelValue    string
		expectedError bool
	}{
		{"stringLabel", "1_cluster_pool", false},
		{"IntLabel", "1234", false},
		{"specialCharachterLabel", "1_cluster_pool&$#", false},
		{"lableValueEmpty", "", false},
		{"ValidTemplate", "pool_{{.labels.Cluster}}_{{.volume.Namespace}}_{{.volume.RequestName}}", false},
		{"InvalidTemplateLabel", "pool_{{.labels.Cluster}}_{{.volume.Namespace}}_{{.volume.RequestName", true},
	}

	for _, c := range cases {
		t.Run(c.Name, func(t *testing.T) {
			virtualPools["test"].Attributes()["labels"] = sa.NewLabelOffer(map[string]string{
				"template": c.labelValue,
			})

			storageDriver.virtualPools = virtualPools
			storageDriver.physicalPools = physicalPools

			err := ValidateStoragePools(context.Background(), storageDriver.managedPool,
				physicalPools, virtualPools, storageDriver, 0)
			if !c.expectedError {
				assert.NoError(t, err)
			} else {
				assert.Error(t, err)
			}
		})
	}
}

func TestValidateStoragePools_Tempatizedlabels_physicalPool(t *testing.T) {
	vserverAdminHost := ONTAPTEST_LOCALHOST
	vserverAggrName := ONTAPTEST_VSERVER_AGGR_NAME

	storageDriver := newTestOntapNASDriver(vserverAdminHost, "443", vserverAggrName,
		tridentconfig.DriverContext("CSI"), false, nil)
	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)
	storageDriver.API = mockAPI
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)
	mockAPI.EXPECT().IsSANOptimized().AnyTimes().Return(false)
	mockAPI.EXPECT().SupportsFeature(gomock.Any(), api.BalancedPlacement).Return(false).AnyTimes()

	virtualPools := map[string]storage.Pool{}
	physicalPools := map[string]storage.Pool{"test": getValidOntapNASPool()}

	cases := []struct {
		Name          string
		labelValue    string
		expectedError bool
	}{
		{"stringLabel", "1_cluster_pool", false},
		{"IntLabel", "1234", false},
		{"specialCharachterLabel", "1_cluster_pool&$#", false},
		{"ValidTemplate", "pool_{{.labels.Cluster}}_{{.volume.Namespace}}_{{.volume.RequestName}}", false},
		{"InvalidTemplateLabel", "pool_{{.labels.Cluster}}_{{.volume.Namespace}}_{{.volume.RequestName", true},
	}

	for i, c := range cases {
		t.Run(fmt.Sprintf("test%v", i), func(t *testing.T) {
			physicalPools["test"].Attributes()["labels"] = sa.NewLabelOffer(map[string]string{
				"template": c.labelValue,
			})

			storageDriver.virtualPools = virtualPools
			storageDriver.physicalPools = physicalPools

			err := ValidateStoragePools(context.Background(), getManagedPool(nil), physicalPools, virtualPools, storageDriver, 0)
			if !c.expectedError {
				assert.NoError(t, err)
			} else {
				assert.Error(t, err)
			}
		})
	}
}

func TestGetVolumeNameFromTemplate(t *testing.T) {
	ctx := context.Background()
	restoreOnCleanup(t, &tridentconfig.UsingPassthroughStore)
	tridentconfig.UsingPassthroughStore = false

	name := "pvc_123456789"
	commonConfig := &drivers.CommonStorageDriverConfig{
		DebugTraceFlags: map[string]bool{"method": true},
		StoragePrefix:   new("trident"),
	}
	config := &drivers.OntapStorageDriverConfig{
		CommonStorageDriverConfig: commonConfig,
	}

	volConfig := &storage.VolumeConfig{Name: name}

	expected := "pool_dev_test_cluster_1"
	pool := getValidOntapNASPool()
	out, err := GetVolumeNameFromTemplate(ctx, config, volConfig, pool)

	assert.NoError(t, err, "Error is not nil, expected no error")
	assert.Equal(t, expected, out)
}

func TestGetVolumeNameFromTemplate_invalidNameTemplate(t *testing.T) {
	ctx := context.Background()
	restoreOnCleanup(t, &tridentconfig.UsingPassthroughStore)
	tridentconfig.UsingPassthroughStore = false

	name := "pvc-123456"
	commonConfig := &drivers.CommonStorageDriverConfig{
		DebugTraceFlags: map[string]bool{"method": true},
		StoragePrefix:   new("trident"),
	}
	config := &drivers.OntapStorageDriverConfig{
		CommonStorageDriverConfig: commonConfig,
	}

	volConfig := &storage.VolumeConfig{Name: name}

	expected := ""
	pool := getValidOntapNASPool()
	pool.SetInternalAttributes(
		map[string]string{
			NameTemplate: "pool_{{.volume.Invalid}}",
		},
	)
	out, err := GetVolumeNameFromTemplate(ctx, config, volConfig, pool)

	assert.Error(t, err, "Error is nil, expected an error")
	assert.Equal(t, expected, out)

	pool.SetInternalAttributes(
		map[string]string{
			NameTemplate: "pool_{{.volume.Name",
		},
	)
	out, err = GetVolumeNameFromTemplate(ctx, config, volConfig, pool)

	assert.Error(t, err, "Error is nil, expected an error")
	assert.Equal(t, expected, out)
}

func TestGetVolumeNameFromTemplateWithLabel(t *testing.T) {
	ctx := context.Background()
	restoreOnCleanup(t, &tridentconfig.UsingPassthroughStore)
	tridentconfig.UsingPassthroughStore = false

	name := "pvc_123456789"
	commonConfig := &drivers.CommonStorageDriverConfig{
		DebugTraceFlags: map[string]bool{"method": true},
		StoragePrefix:   new("trident"),
	}
	config := &drivers.OntapStorageDriverConfig{
		CommonStorageDriverConfig: commonConfig,
	}
	expected := "tridentFake"
	volConfig := &storage.VolumeConfig{Name: name, Namespace: "trident", RequestName: "pvc"}

	expected = "pool_pvc_123456789_trident_trident_pvc"
	pool := getValidOntapNASPool()
	pool.Attributes()["labels"] = sa.NewLabelOffer(map[string]string{
		"cloud":       "anf",
		"clusterName": "dev-test-cluster-1",
		"template":    `{{.volume.Name}}_{{.volume.Namespace}}`,
	})
	pool.SetInternalAttributes(
		map[string]string{
			NameTemplate: "pool_{{.labels.template}}_{{.volume.Namespace}}_{{.volume.RequestName}}",
		},
	)
	out, err := GetVolumeNameFromTemplate(ctx, config, volConfig, pool)

	assert.NoError(t, err, "Error is not nil, expected no error")
	assert.Equal(t, expected, out)
}

func TestGetVolumeNameFromTemplate_NameStartWithDigit(t *testing.T) {
	ctx := context.Background()
	restoreOnCleanup(t, &tridentconfig.UsingPassthroughStore)
	tridentconfig.UsingPassthroughStore = false

	name := "pvc_123456789"
	commonConfig := &drivers.CommonStorageDriverConfig{
		DebugTraceFlags: map[string]bool{"method": true},
		StoragePrefix:   new("trident"),
	}
	config := &drivers.OntapStorageDriverConfig{
		CommonStorageDriverConfig: commonConfig,
	}

	volConfig := &storage.VolumeConfig{Name: name, Namespace: "trident", RequestName: "pvc-nas"}

	// Test 1: Name template starts with a digit.
	pool := getValidOntapNASPool()

	pool.SetInternalAttributes(
		map[string]string{
			NameTemplate: "1234_{{.volume.RequestName}}",
		},
	)
	out, err := GetVolumeNameFromTemplate(ctx, config, volConfig, pool)

	assert.Error(t, err, "Error is nil, volume name should not start with number")

	// Test 2: Generated name start with digit.
	pool = getValidOntapNASPool()
	pool.Attributes()["labels"] = sa.NewLabelOffer(map[string]string{
		"cluster": "1_cluster",
	})
	pool.SetInternalAttributes(
		map[string]string{
			NameTemplate: "{{.labels.cluster}}",
		},
	)
	out, err = GetVolumeNameFromTemplate(ctx, config, volConfig, pool)

	assert.Error(t, err, "Error is nil, volume name should not start with number")

	// Test 3: user defined template is empty. The pvc UUID start with digit
	pool = getValidOntapNASPool()
	pool.Attributes()["labels"] = sa.NewLabelOffer(map[string]string{
		"cluster": "1_cluster",
	})
	pool.SetInternalAttributes(
		map[string]string{
			NameTemplate: "{{.labels.NotExist}}_{{slice .volume.Name 4 9}}",
		},
	)
	out, err = GetVolumeNameFromTemplate(ctx, config, volConfig, pool)

	expected := "tridentFake"
	assert.Error(t, err, "Error is nil, volume name should not start with number")

	// Test 4: user defined template is empty. The pvc UUID start with a letter
	volConfig = &storage.VolumeConfig{Name: "pvc-a1b2c3", RequestName: "pvc-nas"}
	pool = getValidOntapNASPool()
	pool.Attributes()["labels"] = sa.NewLabelOffer(map[string]string{
		"cluster": "1_cluster",
	})
	pool.SetInternalAttributes(
		map[string]string{
			NameTemplate: "{{.labels.NotExist}}_{{slice .volume.Name 4 9}}",
		},
	)
	out, err = GetVolumeNameFromTemplate(ctx, config, volConfig, pool)

	expected = "a1b2c"
	assert.NoError(t, err, "Error is not nil, expected no error")
	assert.Equal(t, expected, out)
}

func TestConstructPoolForLabels(t *testing.T) {
	nameTemplate := "testTemplate"
	labels := map[string]string{
		"label1": "value1",
		"label2": "value2",
	}

	pool := ConstructPoolForLabels(nameTemplate, labels)

	assert.Equal(t, nameTemplate, pool.InternalAttributes()[NameTemplate])
	assert.Equal(t, sa.NewLabelOffer(labels), pool.Attributes()["labels"])

	pool = ConstructPoolForLabels("", labels)
	assert.Equal(t, sa.NewLabelOffer(labels), pool.Attributes()["labels"])

	pool = ConstructPoolForLabels("", nil)
	assert.Equal(t, sa.NewLabelOffer(nil), pool.Attributes()["labels"])
}

func TestSubtractUintFromSizeString(t *testing.T) {
	units := []string{"", "MB", "MiB", "GB", "GiB"}
	count := make([]int, 1, 100)
	maxValue := int64(1000000000)

	// Test for invalid size string
	_, err := subtractUintFromSizeString("not a size", 0)
	assert.ErrorContains(t, err, "invalid size")

	// Fuzz tests
	for range count {
		sizeValue := rand.Int63n(maxValue + 1)
		size := strconv.FormatInt(sizeValue, 10) + units[rand.Intn(len(units))]
		val := uint64(rand.Int63n(maxValue))

		sizeBytesString, err := capacity.ToBytes(size)
		assert.NoError(t, err)
		sizeBytes, _ := strconv.ParseUint(sizeBytesString, 10, 64)

		newSizeBytesString, err := subtractUintFromSizeString(size, val)

		if val > sizeBytes {
			assert.ErrorContains(t, err, "too large")
		} else {
			assert.NoError(t, err)

			expected := strconv.FormatUint(sizeBytes-val, 10)
			assert.Equal(t, expected, newSizeBytesString)
		}
	}
}

func TestIncrementWithLUKSMetadataIfLUKSEnabled(t *testing.T) {
	size := uint64(1000000000)

	actual := incrementWithLUKSMetadataIfLUKSEnabled(context.Background(), size, "true")
	assert.Greater(t, actual, size)

	actual = incrementWithLUKSMetadataIfLUKSEnabled(context.Background(), size, "false")
	assert.Equal(t, actual, size)

	actual = incrementWithLUKSMetadataIfLUKSEnabled(context.Background(), size, "blue")
	assert.Equal(t, actual, size)
}

func TestDecrementWithLUKSMetadataIfLUKSEnabled(t *testing.T) {
	size := uint64(1000000000)

	actual := decrementWithLUKSMetadataIfLUKSEnabled(context.Background(), size, "true")
	assert.Less(t, actual, size)

	actual = decrementWithLUKSMetadataIfLUKSEnabled(context.Background(), size, "false")
	assert.Equal(t, actual, size)

	actual = decrementWithLUKSMetadataIfLUKSEnabled(context.Background(), size, "blue")
	assert.Equal(t, actual, size)
}

func TestDeleteAutomaticSnapshot(t *testing.T) {
	type parameters struct {
		volConfig                             storage.VolumeConfig
		volDeleteError                        error
		expectAPISnapshotDeleteFunctionCalled bool
		snapshotDeleteError                   error
	}

	volConfig := getVolumeConfig()

	volConfigWithInternalSnapshot := getVolumeConfig()
	volConfigWithInternalSnapshot.CloneSourceSnapshotInternal = "snapshot-internal"

	tests := map[string]parameters{
		"volume config without internal snapshot": {
			volConfig:                             volConfig,
			expectAPISnapshotDeleteFunctionCalled: false,
		},
		"volume config with internal snapshot": {
			volConfig:                             volConfigWithInternalSnapshot,
			expectAPISnapshotDeleteFunctionCalled: true,
		},
		"volume config with internal snapshot: volume delete error": {
			volConfig:                             volConfigWithInternalSnapshot,
			expectAPISnapshotDeleteFunctionCalled: false,
			volDeleteError:                        errors.New("volume delete error"),
		},
		"volume config with internal snapshot: snapshot delete error": {
			volConfig:                             volConfigWithInternalSnapshot,
			expectAPISnapshotDeleteFunctionCalled: true,
			snapshotDeleteError:                   errors.New("snapshot delete error"),
		},
		"volume config with internal snapshot: snapshot not found": {
			volConfig:                             volConfigWithInternalSnapshot,
			expectAPISnapshotDeleteFunctionCalled: true,
			snapshotDeleteError:                   api.NotFoundError("snapshot not found"),
		},
	}

	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			snapshotDeleteAPIFunctionCalled := false
			mockAPISnapshotDeleteFunction := func(ctx context.Context, s, s2 string) error {
				snapshotDeleteAPIFunctionCalled = true
				return params.snapshotDeleteError
			}
			_, storageDriver := newMockOntapNASDriverWithSVM(t, "SVM1")

			deleteAutomaticSnapshot(context.Background(), storageDriver, params.volDeleteError,
				&params.volConfig, mockAPISnapshotDeleteFunction)

			assert.Equal(t, params.expectAPISnapshotDeleteFunctionCalled, snapshotDeleteAPIFunctionCalled)
		})
	}
}

func TestSplitASAVolumeFromBusySnapshot(t *testing.T) {
	type testCase struct {
		name          string
		setupMock     func()
		expectedError bool
	}

	mockAPI, driver := newMockOntapASADriver(t)
	volumeName := "testVolInternalName"
	snapConfig := storage.SnapshotConfig{
		Version:            "1",
		Name:               "testSnap",
		InternalName:       "testSnap",
		VolumeName:         "testVol",
		VolumeInternalName: volumeName,
	}
	funcCloneSplitStart := mockAPI.StorageUnitCloneSplitStart

	testCases := []testCase{
		{
			name: "Positive - Test1 - Runs without any error",
			setupMock: func() {
				mockAPI.EXPECT().StorageUnitListBySnapshotParent(ctx, snapConfig.InternalName, snapConfig.VolumeInternalName).Return(api.VolumeNameList{volumeName}, nil).Times(1)
				mockAPI.EXPECT().StorageUnitCloneSplitStart(ctx, volumeName).Return(nil).Times(1)
			},
			expectedError: false,
		},
		{
			name: "Negative - Test2 - There are no child volumes to be returned",
			setupMock: func() {
				mockAPI.EXPECT().StorageUnitListBySnapshotParent(ctx, snapConfig.InternalName, snapConfig.VolumeInternalName).Return(api.VolumeNameList{}, nil).Times(1)
			},
			expectedError: true,
		},
		{
			name: "Negative - Test1 - Error while fetching childVolumes of a snapshot",
			setupMock: func() {
				mockAPI.EXPECT().StorageUnitListBySnapshotParent(ctx, snapConfig.InternalName, snapConfig.VolumeInternalName).Return(api.VolumeNameList{}, errors.New("error")).Times(1)
			},
			expectedError: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			tc.setupMock()
			err := SplitASAVolumeFromBusySnapshot(ctx, &snapConfig, &driver.Config, mockAPI, funcCloneSplitStart)
			if tc.expectedError {
				assert.Error(t, err, "Expected an error")
			} else {
				assert.NoError(t, err, "Shouldn't be any error")
			}
		})
	}
}

func TestCloneASAvol(t *testing.T) {
	type testCase struct {
		name           string
		cloneVolConfig storage.VolumeConfig
		split          bool
		setupMock      func(mockAPI *mockapi.MockOntapAPI)
		expectedError  error
	}

	mockAPI, driver := newMockOntapASADriver(t)

	snapshotInternal := "testSnapshotInternal"
	volumeName := "testVolume"
	sourceVolume := "sourceVolume"

	testCases := []testCase{
		{
			name: "Successfully clone volume",
			cloneVolConfig: storage.VolumeConfig{
				InternalName:                volumeName,
				CloneSourceVolumeInternal:   sourceVolume,
				CloneSourceSnapshotInternal: snapshotInternal,
			},
			split: false,
			setupMock: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().StorageUnitExists(ctx, volumeName).Return(false, nil).Times(1)
				mockAPI.EXPECT().StorageUnitCloneCreate(ctx, volumeName, sourceVolume, snapshotInternal).Return(nil).Times(1)
			},
			expectedError: nil,
		},
		{
			name: "Volume already exists",
			cloneVolConfig: storage.VolumeConfig{
				InternalName:                volumeName,
				CloneSourceVolumeInternal:   sourceVolume,
				CloneSourceSnapshotInternal: snapshotInternal,
			},
			split: false,
			setupMock: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().StorageUnitExists(ctx, volumeName).Return(true, nil).Times(1)
			},
			expectedError: fmt.Errorf("volume %s already exists", volumeName),
		},
		{
			name: "Error checking for existing volume",
			cloneVolConfig: storage.VolumeConfig{
				InternalName:                volumeName,
				CloneSourceVolumeInternal:   sourceVolume,
				CloneSourceSnapshotInternal: snapshotInternal,
			},
			split: false,
			setupMock: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().StorageUnitExists(ctx, volumeName).Return(false, errors.New("error checking for existing volume")).Times(1)
			},
			expectedError: fmt.Errorf("error checking for existing volume: %v", "error checking for existing volume"),
		},
		{
			name: "Create snapshot if none specified",
			cloneVolConfig: storage.VolumeConfig{
				InternalName:                volumeName,
				CloneSourceVolumeInternal:   sourceVolume,
				CloneSourceSnapshotInternal: "",
			},
			split: false,
			setupMock: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().StorageUnitExists(ctx, volumeName).Return(false, nil).Times(1)
				mockAPI.EXPECT().StorageUnitSnapshotCreate(ctx, gomock.Any(), sourceVolume).Return(nil).Times(1)
				mockAPI.EXPECT().StorageUnitCloneCreate(ctx, volumeName, sourceVolume, gomock.Any()).Return(nil).Times(1)
			},
			expectedError: nil,
		},
		{
			name: "Error creating snapshot",
			cloneVolConfig: storage.VolumeConfig{
				InternalName:                volumeName,
				CloneSourceVolumeInternal:   sourceVolume,
				CloneSourceSnapshotInternal: "",
			},
			split: false,
			setupMock: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().StorageUnitExists(ctx, volumeName).Return(false, nil).Times(1)
				mockAPI.EXPECT().StorageUnitSnapshotCreate(ctx, gomock.Any(), sourceVolume).Return(errors.New("error creating snapshot")).Times(1)
			},
			expectedError: errors.New("error creating snapshot"),
		},
		{
			name: "Error creating clone",
			cloneVolConfig: storage.VolumeConfig{
				InternalName:                volumeName,
				CloneSourceVolumeInternal:   sourceVolume,
				CloneSourceSnapshotInternal: snapshotInternal,
			},
			split: false,
			setupMock: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().StorageUnitExists(ctx, volumeName).Return(false, nil).Times(1)
				mockAPI.EXPECT().StorageUnitCloneCreate(ctx, volumeName, sourceVolume, snapshotInternal).Return(errors.New("error creating clone")).Times(1)
			},
			expectedError: errors.New("error creating clone"),
		},
		{
			name: "Successfully clone and split volume",
			cloneVolConfig: storage.VolumeConfig{
				InternalName:                volumeName,
				CloneSourceVolumeInternal:   sourceVolume,
				CloneSourceSnapshotInternal: snapshotInternal,
			},
			split: true,
			setupMock: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().StorageUnitExists(ctx, volumeName).Return(false, nil)
				mockAPI.EXPECT().StorageUnitCloneCreate(ctx, volumeName, sourceVolume, snapshotInternal).Return(nil)
				mockAPI.EXPECT().StorageUnitCloneSplitStart(ctx, volumeName).Return(nil)
			},
			expectedError: nil,
		},
		{
			name: "Error splitting clone",
			cloneVolConfig: storage.VolumeConfig{
				InternalName:                volumeName,
				CloneSourceVolumeInternal:   sourceVolume,
				CloneSourceSnapshotInternal: snapshotInternal,
			},
			split: true,
			setupMock: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().StorageUnitExists(ctx, volumeName).Return(false, nil).Times(1)
				mockAPI.EXPECT().StorageUnitCloneCreate(ctx, volumeName, sourceVolume, snapshotInternal).Return(nil).Times(1)
				mockAPI.EXPECT().StorageUnitCloneSplitStart(ctx, volumeName).Return(errors.New("error splitting clone")).Times(1)
			},
			expectedError: fmt.Errorf("error splitting clone: %v", "error splitting clone"),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()
			tc.setupMock(mockAPI)

			err := cloneASAvol(ctx, &tc.cloneVolConfig, tc.split, &driver.Config, mockAPI)

			if tc.expectedError != nil {
				assert.Error(t, err)
				assert.Equal(t, tc.expectedError.Error(), err.Error())
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestGetSMBShareNamePath(t *testing.T) {
	// Define test cases
	tests := []struct {
		name             string
		flexvol          string
		inputName        string
		secureSMBEnabled bool
		expectedName     string
		expectedPath     string
	}{
		{
			name:             "secureSMB disabled, valid flexvol",
			flexvol:          "vol1",
			inputName:        "share1",
			secureSMBEnabled: false,
			expectedName:     "vol1",
			expectedPath:     "/vol1",
		},
		{
			name:             "secureSMB enabled, valid flexvol and name",
			flexvol:          "vol1",
			inputName:        "share1",
			secureSMBEnabled: true,
			expectedName:     "share1",
			expectedPath:     "/vol1/share1",
		},
	}

	// Run test cases
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			shareName, sharePath := getSMBShareNamePath(tt.flexvol, tt.inputName, tt.secureSMBEnabled)
			assert.Equal(t, tt.expectedName, shareName, "shareName mismatch for flexvol=%q, name=%q, secureSMBEnabled=%v", tt.flexvol, tt.inputName, tt.secureSMBEnabled)
			assert.Equal(t, tt.expectedPath, sharePath, "sharePath mismatch for flexvol=%q, name=%q, secureSMBEnabled=%v", tt.flexvol, tt.inputName, tt.secureSMBEnabled)
		})
	}
}

func TestGetUniqueNodeSpecificSubsystemName(t *testing.T) {
	tridentUUID := "550e8400-e29b-41d4-a716-446655440000"
	u, _ := uuid.Parse(tridentUUID)
	base64TridentUUID := base64.StdEncoding.EncodeToString(u[:])

	tests := []struct {
		description        string
		nodeName           string
		tridentUUID        string
		prefix             string
		maxSubsystemLength int
		expectedBestCase   string
		expectedFinal      string
		expectError        bool
	}{
		{
			description:        "Valid input, no truncation needed",
			nodeName:           "node1",
			tridentUUID:        tridentUUID,
			prefix:             "prefix",
			maxSubsystemLength: 64,
			expectedBestCase:   fmt.Sprintf("prefix_node1_%s", tridentUUID),
			expectedFinal:      fmt.Sprintf("prefix_node1_%s", tridentUUID),
			expectError:        false,
		},
		{
			description:        "Best name not possible, Base64 encoding needed",
			nodeName:           "node1",
			tridentUUID:        tridentUUID,
			prefix:             "prefix",
			maxSubsystemLength: 40,
			expectedBestCase:   fmt.Sprintf("prefix_node1_%s", tridentUUID),
			expectedFinal:      fmt.Sprintf("prefix_node1_%s", base64TridentUUID),
			expectError:        false,
		},
		{
			description:        "Second best name not possible, full hash needed",
			nodeName:           "averylongnodenameexceedingthelimit",
			tridentUUID:        tridentUUID,
			prefix:             "prefix",
			maxSubsystemLength: 64,
			expectedBestCase:   fmt.Sprintf("prefix_averylongnodenameexceedingthelimit_%s", tridentUUID),
			expectedFinal:      fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprintf("prefix_averylongnodenameexceedingthelimit_%s", tridentUUID)))),
			expectError:        false,
		},
		{
			description:        "Even hash is more than limit, truncation needed",
			nodeName:           "averylongnodenameexceedingthelimit",
			tridentUUID:        tridentUUID,
			prefix:             "prefix",
			maxSubsystemLength: 32,
			expectedBestCase:   fmt.Sprintf("prefix_averylongnodenameexceedingthelimit_%s", tridentUUID),
			expectedFinal:      fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprintf("prefix_averylongnodenameexceedingthelimit_%s", tridentUUID))))[:32],
			expectError:        false,
		},
		{
			description:        "Empty node name",
			nodeName:           "",
			tridentUUID:        "550e8400-e29b-41d4-a716-446655440000",
			prefix:             "prefix",
			maxSubsystemLength: 64,
			expectedBestCase:   "",
			expectedFinal:      "",
			expectError:        true,
		},
		{
			description:        "Empty Trident UUID",
			nodeName:           "node1",
			tridentUUID:        "",
			prefix:             "prefix",
			maxSubsystemLength: 64,
			expectedBestCase:   "",
			expectedFinal:      "",
			expectError:        true,
		},
		{
			description:        "Valid input, with no prefix passed",
			nodeName:           "node1",
			tridentUUID:        tridentUUID,
			prefix:             "",
			maxSubsystemLength: 64,
			expectedBestCase:   fmt.Sprintf("node1_%s", tridentUUID),
			expectedFinal:      fmt.Sprintf("node1_%s", tridentUUID),
			expectError:        false,
		},
		{
			description:        "Even hash is more than limit, truncation needed with no prefix",
			nodeName:           "averylongnodenameexceedingthelimit",
			tridentUUID:        tridentUUID,
			prefix:             "",
			maxSubsystemLength: 32,
			expectedBestCase:   fmt.Sprintf("averylongnodenameexceedingthelimit_%s", tridentUUID),
			expectedFinal:      fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprintf("averylongnodenameexceedingthelimit_%s", tridentUUID))))[:32],
			expectError:        false,
		},
	}

	for _, test := range tests {
		t.Run(test.description, func(t *testing.T) {
			bestCase, final, err := getUniqueNodeSpecificSubsystemName(test.nodeName, test.tridentUUID, test.prefix, test.maxSubsystemLength)

			if test.expectError {
				assert.Error(t, err, "Expected error, got none")
			} else {
				assert.NoError(t, err)
				assert.Equal(t, test.expectedBestCase, bestCase, "Best case name mismatch")
				assert.Equal(t, test.expectedFinal, final, "Final name mismatch")
			}
		})
	}
}

func TestGetGroupSnapshotTarget(t *testing.T) {
	ctx := context.Background()

	baseDvr := &drivers.OntapStorageDriverConfig{
		CommonStorageDriverConfig: &drivers.CommonStorageDriverConfig{
			StorageDriverName: "testDriver",
			DebugTraceFlags:   debugTraceFlags,
		},
		SVM: "svm1",
	}

	volConfigs := []*storage.VolumeConfig{
		{Name: "pvcA", InternalName: "volA"},
		{Name: "pvcB", InternalName: "volB"},
	}

	type testCase struct {
		name                string
		volConfigs          []*storage.VolumeConfig
		driverCfg           *drivers.OntapStorageDriverConfig
		mockAPI             func(controller *gomock.Controller) api.OntapAPI
		assertErr           assert.ErrorAssertionFunc
		expectedStorageUUID string
		expectedVolumes     []string
	}

	tests := []testCase{
		{
			name:       "when all volumes exist",
			volConfigs: volConfigs,
			driverCfg:  baseDvr,
			mockAPI: func(controller *gomock.Controller) api.OntapAPI {
				mockAPI := mock_ontap.NewMockOntapAPI(controller)
				mockAPI.EXPECT().GetSVMUUID().Return("svm-uuid").AnyTimes()
				mockAPI.EXPECT().VolumeExists(ctx, "volA").Return(true, nil)
				mockAPI.EXPECT().VolumeExists(ctx, "volB").Return(true, nil)
				return mockAPI
			},
			assertErr:           assert.NoError,
			expectedStorageUUID: "svm-uuid",
			expectedVolumes:     []string{"volA", "volB"},
		},
		{
			name:       "when volume does not exist",
			volConfigs: volConfigs,
			driverCfg:  baseDvr,
			mockAPI: func(controller *gomock.Controller) api.OntapAPI {
				mockAPI := mock_ontap.NewMockOntapAPI(controller)
				mockAPI.EXPECT().GetSVMUUID().Return("svm-uuid").AnyTimes()
				mockAPI.EXPECT().VolumeExists(ctx, "volA").Return(true, nil)
				mockAPI.EXPECT().VolumeExists(ctx, "volB").Return(false, nil)
				return mockAPI
			},
			assertErr: assert.Error,
		},
		{
			name:       "when the ONTAP API returns an error",
			volConfigs: volConfigs,
			driverCfg:  baseDvr,
			mockAPI: func(controller *gomock.Controller) api.OntapAPI {
				mockAPI := mock_ontap.NewMockOntapAPI(controller)
				mockAPI.EXPECT().GetSVMUUID().Return("svm-uuid").AnyTimes()
				mockAPI.EXPECT().VolumeExists(ctx, "volA").Return(false, fmt.Errorf("mockAPI error"))
				return mockAPI
			},
			assertErr: assert.Error,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			mockCtrl := gomock.NewController(t)
			defer mockCtrl.Finish()
			mockAPI := test.mockAPI(mockCtrl)

			result, err := GetGroupSnapshotTarget(ctx, test.volConfigs, test.driverCfg, mockAPI)
			test.assertErr(t, err)

			if err == nil {
				assert.NotNil(t, result)
				assert.Equal(t, test.expectedStorageUUID, result.GetStorageUUID())
				for _, v := range test.expectedVolumes {
					_, ok := result.GetVolumes()[v]
					assert.True(t, ok, "expected volume %s in result", v)
				}
			}
		})
	}
}

func TestCreateGroupSnapshot(t *testing.T) {
	ctx := context.Background()

	testCfg := &storage.GroupSnapshotConfig{
		Name:         "groupsnapshot-de8fb3dd-fc94-460c-ae56-79eaaabfec85",
		InternalName: "groupsnapshot-de8fb3dd-fc94-460c-ae56-79eaaabfec85",
		VolumeNames:  nil,
	}

	testTgt := &storage.GroupSnapshotTargetInfo{
		StorageType: "unified",
		StorageUUID: "de8fb3dd-fc94-460c-ae56-79eaaabfec8",
		StorageVolumes: map[string]map[string]*storage.VolumeConfig{
			"flexvol-A": {
				"pvc-A": nil,
			},
			"flexvol-B": {
				"pvc-B": nil,
				"pvc-C": nil,
			},
		},
	}

	testDvr := &drivers.OntapStorageDriverConfig{
		CommonStorageDriverConfig: &drivers.CommonStorageDriverConfig{
			StorageDriverName: "testDriver",
			DebugTraceFlags:   debugTraceFlags,
		},
		SVM: "de8fb3dd-fc94-460c-ae56-79eaaabfec8",
	}

	type testCase struct {
		name      string
		cfg       *storage.GroupSnapshotConfig
		tgt       *storage.GroupSnapshotTargetInfo
		dvr       *drivers.OntapStorageDriverConfig
		api       func(controller *gomock.Controller) api.OntapAPI
		assertErr assert.ErrorAssertionFunc
	}

	tests := []testCase{
		{
			name: "flex volume group snapshot fails",
			cfg:  testCfg,
			tgt: &storage.GroupSnapshotTargetInfo{
				StorageType: testTgt.GetStorageType(),
				StorageUUID: testTgt.GetStorageUUID(),
				StorageVolumes: map[string]map[string]*storage.VolumeConfig{
					"flexvol-A": {
						"pvc-A": nil,
						"pvc-B": nil,
					},
				},
			},
			dvr: testDvr,
			api: func(controller *gomock.Controller) api.OntapAPI {
				mockAPI := mock_ontap.NewMockOntapAPI(controller)
				mockAPI.EXPECT().VolumeSnapshotCreate(
					ctx, gomock.Any(), gomock.Any(),
				).Return(errors.New("mockAPI error")).Times(1)
				return mockAPI
			},
			assertErr: assert.Error,
		},
		{
			name: "cg volume group snapshot fails",
			cfg:  testCfg,
			tgt: &storage.GroupSnapshotTargetInfo{
				StorageType: testTgt.GetStorageType(),
				StorageUUID: testTgt.GetStorageUUID(),
				StorageVolumes: map[string]map[string]*storage.VolumeConfig{
					"flexvol-A": {
						"pvc-A": nil,
						"pvc-B": nil,
					},
					"flexvol-B": {
						"pvc-C": nil,
					},
				},
			},
			dvr: testDvr,
			api: func(controller *gomock.Controller) api.OntapAPI {
				mockAPI := mock_ontap.NewMockOntapAPI(controller)
				mockAPI.EXPECT().ConsistencyGroupSnapshot(
					ctx, gomock.Any(), gomock.Any(),
				).Return(errors.New("mockAPI error")).Times(1)
				return mockAPI
			},
			assertErr: assert.Error,
		},
		{
			name: "flex volume group snapshot succeeds with 1 internal volume",
			cfg:  testCfg,
			tgt: &storage.GroupSnapshotTargetInfo{
				StorageType: testTgt.GetStorageType(),
				StorageUUID: testTgt.GetStorageUUID(),
				StorageVolumes: map[string]map[string]*storage.VolumeConfig{
					"flexvol-A": {
						"pvc-A": nil,
						"pvc-B": nil,
					},
				},
			},
			dvr: testDvr,
			api: func(controller *gomock.Controller) api.OntapAPI {
				mockAPI := mock_ontap.NewMockOntapAPI(controller)
				mockAPI.EXPECT().VolumeSnapshotCreate(
					ctx, gomock.Any(), gomock.Any(),
				).Return(nil).Times(1)
				return mockAPI
			},
			assertErr: assert.NoError,
		},
		{
			name: "cg volume group snapshot suceeds with 2 internal volConfigs",
			cfg:  testCfg,
			tgt: &storage.GroupSnapshotTargetInfo{
				StorageType: testTgt.GetStorageType(),
				StorageUUID: testTgt.GetStorageUUID(),
				StorageVolumes: map[string]map[string]*storage.VolumeConfig{
					"flexvol-A": {
						"pvc-A": nil,
						"pvc-B": nil,
					},
					"flexvol-B": {
						"pvc-C": nil,
					},
				},
			},
			dvr: testDvr,
			api: func(controller *gomock.Controller) api.OntapAPI {
				mockAPI := mock_ontap.NewMockOntapAPI(controller)
				mockAPI.EXPECT().ConsistencyGroupSnapshot(
					ctx, gomock.Any(), gomock.Any(),
				).Return(nil).Times(1)
				return mockAPI
			},
			assertErr: assert.NoError,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			mockCtrl := gomock.NewController(t)
			defer mockCtrl.Finish()

			var mockAPI api.OntapAPI
			if test.api != nil {
				mockAPI = test.api(mockCtrl)
			}

			test.assertErr(t, CreateGroupSnapshot(ctx, test.cfg, test.tgt, test.dvr, mockAPI))
		})
	}
}

func TestProcessGroupSnapshot(t *testing.T) {
	ctx := context.Background()

	groupCfg := &storage.GroupSnapshotConfig{
		Name:         "groupsnap-123",
		InternalName: "groupsnap-123",
		VolumeNames:  []string{"pvcA", "pvcB"},
	}
	volConfigs := []*storage.VolumeConfig{
		{Name: "pvcA", InternalName: "volA"},
		{Name: "pvcB", InternalName: "volB"},
	}
	driverCfg := &drivers.OntapStorageDriverConfig{
		CommonStorageDriverConfig: &drivers.CommonStorageDriverConfig{
			StorageDriverName: "testDriver",
			DebugTraceFlags:   map[string]bool{},
		},
		SVM: "svm1",
	}

	// Use a valid group snapshot ID format
	groupID := "groupsnapshot-12345678-1234-1234-1234-123456789abc"
	groupCfg.Name = groupID
	groupCfg.InternalName = groupID

	snapName, err := storage.ConvertGroupSnapshotID(groupCfg.Name)
	assert.NoError(t, err)

	tests := []struct {
		name        string
		api         func(mockAPI *mockapi.MockOntapAPI)
		sizeGetter  func(context.Context, string) (int, error)
		assertErr   assert.ErrorAssertionFunc
		expectSnaps int
	}{
		{
			name: "all succeed",
			api: func(mockAPI *mockapi.MockOntapAPI) {
				for _, vol := range volConfigs {
					mockAPI.EXPECT().VolumeSnapshotInfo(
						ctx, snapName, vol.InternalName,
					).Return(api.Snapshot{CreateTime: "2021-01-01T00:00:00Z", Name: snapName}, nil)
				}
			},
			sizeGetter:  func(ctx context.Context, vol string) (int, error) { return 100, nil },
			assertErr:   assert.NoError,
			expectSnaps: 2,
		},
		{
			name: "one fails, one succeeds",
			api: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeSnapshotInfo(
					ctx, snapName, "volA",
				).Return(api.Snapshot{}, fmt.Errorf("mockAPI error"))
				mockAPI.EXPECT().VolumeSnapshotInfo(
					ctx, snapName, "volB",
				).Return(api.Snapshot{CreateTime: "2021-01-01T00:00:00Z", Name: snapName}, nil)
			},
			sizeGetter:  func(ctx context.Context, vol string) (int, error) { return 100, nil },
			assertErr:   assert.Error,
			expectSnaps: 1,
		},
		{
			name: "all fail",
			api: func(mockAPI *mockapi.MockOntapAPI) {
				for _, vol := range volConfigs {
					mockAPI.EXPECT().VolumeSnapshotInfo(
						ctx, snapName, vol.InternalName,
					).Return(api.Snapshot{}, fmt.Errorf("mockAPI error"))
				}
			},
			sizeGetter:  func(ctx context.Context, vol string) (int, error) { return 100, nil },
			assertErr:   assert.Error,
			expectSnaps: 0,
		},
		{
			name: "size getter fails for one",
			api: func(mockAPI *mockapi.MockOntapAPI) {
				for _, vol := range volConfigs {
					mockAPI.EXPECT().VolumeSnapshotInfo(
						ctx, snapName, vol.InternalName,
					).Return(api.Snapshot{CreateTime: "2021-01-01T00:00:00Z", Name: snapName}, nil)
				}
			},
			sizeGetter: func(ctx context.Context, vol string) (int, error) {
				if vol == "volA" {
					return 0, fmt.Errorf("size error")
				}
				return 100, nil
			},
			assertErr:   assert.Error,
			expectSnaps: 1,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if test.assertErr == nil {
				t.FailNow()
			}

			mockCtrl := gomock.NewController(t)
			defer mockCtrl.Finish()
			mockAPI := mockapi.NewMockOntapAPI(mockCtrl)

			// Set up all expected calls for all volConfigs
			test.api(mockAPI)

			snaps, err := ProcessGroupSnapshot(ctx, groupCfg, volConfigs, driverCfg, mockAPI, test.sizeGetter)
			test.assertErr(t, err)
			assert.Equal(t, test.expectSnaps, len(snaps))
		})
	}
}

func TestConstructGroupSnapshot(t *testing.T) {
	ctx := context.Background()

	testCfg := &storage.GroupSnapshotConfig{
		Name:         "groupsnap-123",
		InternalName: "groupsnap-123",
		VolumeNames:  []string{"pvcA", "pvcB"},
	}

	testDvr := &drivers.OntapStorageDriverConfig{
		CommonStorageDriverConfig: &drivers.CommonStorageDriverConfig{
			StorageDriverName: "testDriver",
			DebugTraceFlags:   map[string]bool{},
		},
		SVM: "svm1",
	}

	snapA := &storage.Snapshot{
		Config:    &storage.SnapshotConfig{Name: "snapA", VolumeName: "pvcA"},
		Created:   "2021-01-01T00:00:00Z",
		SizeBytes: 100,
		State:     storage.SnapshotStateOnline,
	}
	snapB := &storage.Snapshot{
		Config:    &storage.SnapshotConfig{Name: "snapB", VolumeName: "pvcB"},
		Created:   "2021-01-01T00:00:00Z",
		SizeBytes: 100,
		State:     storage.SnapshotStateOnline,
	}
	snapC := &storage.Snapshot{
		Config:    &storage.SnapshotConfig{Name: "snapC", VolumeName: "pvcC"},
		Created:   "2021-01-02T00:00:00Z", // different time
		SizeBytes: 100,
		State:     storage.SnapshotStateOnline,
	}

	type testCase struct {
		name       string
		cfg        *storage.GroupSnapshotConfig
		snapshots  []*storage.Snapshot
		driverCfg  *drivers.OntapStorageDriverConfig
		assertErr  assert.ErrorAssertionFunc
		expectIDs  []string
		expectTime string
	}

	tests := []testCase{
		{
			name:      "with nil config",
			cfg:       nil,
			snapshots: []*storage.Snapshot{snapA, snapB},
			driverCfg: testDvr,
			assertErr: assert.Error,
		},
		{
			name:      "with empty snapshots",
			cfg:       testCfg,
			snapshots: []*storage.Snapshot{},
			driverCfg: testDvr,
			assertErr: assert.Error,
		},
		{
			name:       "when all snapshots are created at the same time",
			cfg:        testCfg,
			snapshots:  []*storage.Snapshot{snapA, snapB},
			driverCfg:  testDvr,
			assertErr:  assert.NoError,
			expectIDs:  []string{snapA.ID(), snapB.ID()},
			expectTime: "2021-01-01T00:00:00Z",
		},
		{
			name:       "when some snapshots have different times",
			cfg:        testCfg,
			snapshots:  []*storage.Snapshot{snapA, snapC},
			driverCfg:  testDvr,
			assertErr:  assert.NoError,
			expectIDs:  []string{snapA.ID(), snapC.ID()},
			expectTime: "2021-01-01T00:00:00Z", // first snapshot's time
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			result, err := ConstructGroupSnapshot(ctx, test.cfg, test.snapshots, test.driverCfg)
			test.assertErr(t, err)

			if err == nil {
				assert.NotNil(t, result)
				assert.Equal(t, test.expectIDs, result.SnapshotIDs)
				assert.Equal(t, test.expectTime, result.Created)
			}
		})
	}
}

func TestCleanupFailedCloneFlexVol(t *testing.T) {
	tests := map[string]struct {
		err           error
		expectErr     bool
		clonedVolName string
		sourceVol     string
		snapshot      string
		setupMock     func(mockAPI *mockapi.MockOntapAPI)
	}{
		"Clean up vol and snap": {
			err:           errors.New("error"),
			expectErr:     false,
			clonedVolName: "testClone",
			sourceVol:     "testSourceVol",
			snapshot:      "testSnap",
			setupMock: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeDestroy(ctx, "testClone", true, true)
				mockAPI.EXPECT().VolumeSnapshotDelete(ctx, "testSnap", "testSourceVol")
			},
		},
		"Clean up snapshot only": {
			err:           errors.New("error"),
			expectErr:     false,
			clonedVolName: "",
			sourceVol:     "testSourceVol",
			snapshot:      "testSnap",
			setupMock: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeSnapshotDelete(ctx, "testSnap", "testSourceVol")
			},
		},
		"Clean up cloned vol only": {
			err:           errors.New("error"),
			expectErr:     false,
			clonedVolName: "testClone",
			sourceVol:     "testSourceVol",
			snapshot:      "",
			setupMock: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeDestroy(ctx, "testClone", true, true)
			},
		},
		"Skip cleanup no error": {
			err:           nil,
			expectErr:     false,
			clonedVolName: "clonedVol",
			sourceVol:     "testVol",
			snapshot:      "testSnap",
			setupMock: func(mockAPI *mockapi.MockOntapAPI) {
			},
		},
		"Snapshot and vol destroy error": {
			err:           errors.New("error"),
			expectErr:     false,
			clonedVolName: "clonedVol",
			sourceVol:     "testVol",
			snapshot:      "testSnap",
			setupMock: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeDestroy(ctx, "clonedVol", true, true).Return(fmt.Errorf("mock error"))
				mockAPI.EXPECT().VolumeSnapshotDelete(ctx, "testSnap", "testVol").Return(fmt.Errorf("mock error"))
			},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			mockCtrl := gomock.NewController(t)
			defer mockCtrl.Finish()
			mockAPI := mockapi.NewMockOntapAPI(mockCtrl)
			test.setupMock(mockAPI)

			cleanupFailedCloneFlexVol(ctx, mockAPI, test.err, test.clonedVolName, test.sourceVol, test.snapshot)
		})
	}
}

func TestHealNASPublishEnforcement(t *testing.T) {
	tt := map[string]struct {
		makeDriver func() storage.Driver
		volume     *storage.Volume
		assertBool assert.BoolAssertionFunc
	}{
		"enables publish enforcement when policy is the same as internal name": {
			makeDriver: func() storage.Driver {
				config := drivers.FakeStorageDriverConfig{
					CommonStorageDriverConfig: &drivers.CommonStorageDriverConfig{
						StorageDriverName: "fakeDriver",
						StoragePrefix:     new("fake_"),
					},
				}
				return fakeDriver.NewFakeStorageDriver(ctx, config)
			},
			volume: &storage.Volume{
				Config: &storage.VolumeConfig{
					InternalName: "pvc-test-name",
					ExportPolicy: "pvc-test-name",
					AccessInfo: tridentmodels.VolumeAccessInfo{
						PublishEnforcement: false,
					},
				},
			},
			assertBool: assert.True,
		},
		"enables publish enforcement when policy is the empty export policy": {
			makeDriver: func() storage.Driver {
				config := drivers.FakeStorageDriverConfig{
					CommonStorageDriverConfig: &drivers.CommonStorageDriverConfig{
						StorageDriverName: "fakeDriver",
						StoragePrefix:     new("fake_"),
					},
				}
				return fakeDriver.NewFakeStorageDriver(ctx, config)
			},
			volume: &storage.Volume{
				Config: &storage.VolumeConfig{
					InternalName: "pvc-test-name",
					ExportPolicy: getEmptyExportPolicyName("fake_"),
					AccessInfo: tridentmodels.VolumeAccessInfo{
						PublishEnforcement: false,
					},
				},
			},
			assertBool: assert.True,
		},
		"does not enable publish enforcement when policy is not empty and policy is not the same as the volume": {
			makeDriver: func() storage.Driver {
				config := drivers.FakeStorageDriverConfig{
					CommonStorageDriverConfig: &drivers.CommonStorageDriverConfig{
						StorageDriverName: "fakeDriver",
						StoragePrefix:     new("fake_"),
					},
				}
				return fakeDriver.NewFakeStorageDriver(ctx, config)
			},
			volume: &storage.Volume{
				Config: &storage.VolumeConfig{
					InternalName: "pvc-test-name",
					ExportPolicy: "trident-export-policy",
					AccessInfo: tridentmodels.VolumeAccessInfo{
						PublishEnforcement: false,
					},
				},
			},
			assertBool: assert.False,
		},
		"does not update if publish enforcement is alread set": {
			makeDriver: func() storage.Driver {
				config := drivers.FakeStorageDriverConfig{
					CommonStorageDriverConfig: &drivers.CommonStorageDriverConfig{
						StorageDriverName: "fakeDriver",
						StoragePrefix:     new("fake_"),
					},
				}
				return fakeDriver.NewFakeStorageDriver(ctx, config)
			},
			volume: &storage.Volume{
				Config: &storage.VolumeConfig{
					InternalName: "pvc-test-name",
					ExportPolicy: "trident-export-policy",
					AccessInfo: tridentmodels.VolumeAccessInfo{
						PublishEnforcement: true,
					},
				},
			},
			assertBool: assert.False,
		},
	}

	for name, fixture := range tt {
		t.Run(name, func(t *testing.T) {
			fixture.assertBool(t, HealNASPublishEnforcement(ctx, fixture.makeDriver(), fixture.volume))
		})
	}
}

func TestGetSuperSubsystemName(t *testing.T) {
	ctx := context.Background()
	nsUUID := "ns-uuid-1234"
	tridentUUID := "4321"

	tests := []struct {
		name           string
		mockSetup      func(*mockapi.MockOntapAPI)
		maxNamespaces  int64
		expectedResult string
		expectError    bool
		errorContains  string
	}{
		{
			name: "Error getting subsystems for namespace",
			mockSetup: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().NVMeGetSubsystemsForNamespace(ctx, nsUUID).
					Return(nil, fmt.Errorf("API error"))
			},
			expectedResult: "",
			expectError:    true,
			errorContains:  "failed to get subsystems for namespace",
		},
		{
			name: "Namespace already mapped to SuperSubsystem - early exit",
			mockSetup: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().NVMeGetSubsystemsForNamespace(ctx, nsUUID).
					Return([]api.NVMeSubsystem{
						{UUID: "ss-uuid-1", Name: "trident_subsystem_4321_1"},
					}, nil)
				// No other calls - should return immediately
			},
			maxNamespaces:  50,
			expectedResult: "trident_subsystem_4321_1",
			expectError:    false,
		},
		{
			name: "Namespace mapped to non-SuperSubsystem - continues to find SuperSubsystem",
			mockSetup: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().NVMeGetSubsystemsForNamespace(ctx, nsUUID).
					Return([]api.NVMeSubsystem{
						{UUID: "other-uuid", Name: "some_other_subsystem"},
					}, nil)
				mockAPI.EXPECT().NVMeSubsystemList(ctx, "trident_subsystem_4321*").
					Return([]api.NVMeSubsystem{
						{UUID: "ss-uuid-1", Name: "trident_subsystem_4321_1"},
					}, nil)
				mockAPI.EXPECT().NVMeSubsystemGetNamespaceCount(ctx, "ss-uuid-1").Return(int64(100), nil)
			},
			expectedResult: "trident_subsystem_4321_1",
			expectError:    false,
		},
		{
			name: "No subsystems exist - returns trident_subsystem_4321_1",
			mockSetup: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().NVMeGetSubsystemsForNamespace(ctx, nsUUID).
					Return([]api.NVMeSubsystem{}, nil)
				mockAPI.EXPECT().NVMeSubsystemList(ctx, "trident_subsystem_4321*").
					Return([]api.NVMeSubsystem{}, nil)
			},
			expectedResult: "trident_subsystem_4321_1",
			expectError:    false,
		},
		{
			name: "Error listing subsystems",
			mockSetup: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().NVMeGetSubsystemsForNamespace(ctx, nsUUID).
					Return([]api.NVMeSubsystem{}, nil)
				mockAPI.EXPECT().NVMeSubsystemList(ctx, "trident_subsystem_4321*").
					Return(nil, fmt.Errorf("API error"))
			},
			expectedResult: "",
			expectError:    true,
			errorContains:  "failed to list subsystems",
		},
		{
			name: "First subsystem has capacity",
			mockSetup: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().NVMeGetSubsystemsForNamespace(ctx, nsUUID).
					Return([]api.NVMeSubsystem{}, nil)
				mockAPI.EXPECT().NVMeSubsystemList(ctx, "trident_subsystem_4321*").
					Return([]api.NVMeSubsystem{
						{UUID: "ss-uuid-1", Name: "trident_subsystem_4321_1"},
					}, nil)
				mockAPI.EXPECT().NVMeSubsystemGetNamespaceCount(ctx, "ss-uuid-1").Return(int64(500), nil)
			},
			expectedResult: "trident_subsystem_4321_1",
			expectError:    false,
		},
		{
			name: "Error getting namespace count",
			mockSetup: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().NVMeGetSubsystemsForNamespace(ctx, nsUUID).
					Return([]api.NVMeSubsystem{}, nil)
				mockAPI.EXPECT().NVMeSubsystemList(ctx, "trident_subsystem_4321*").
					Return([]api.NVMeSubsystem{
						{UUID: "ss-uuid-1", Name: "trident_subsystem_4321_1"},
					}, nil)
				mockAPI.EXPECT().NVMeSubsystemGetNamespaceCount(ctx, "ss-uuid-1").
					Return(int64(0), fmt.Errorf("count error"))
			},
			expectedResult: "",
			expectError:    true,
			errorContains:  "error getting namespace count",
		},
		{
			name: "First subsystem full, second has capacity",
			mockSetup: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().NVMeGetSubsystemsForNamespace(ctx, nsUUID).
					Return([]api.NVMeSubsystem{}, nil)
				mockAPI.EXPECT().NVMeSubsystemList(ctx, "trident_subsystem_4321*").
					Return([]api.NVMeSubsystem{
						{UUID: "ss-uuid-1", Name: "trident_subsystem_4321_1"},
						{UUID: "ss-uuid-2", Name: "trident_subsystem_4321_2"},
					}, nil)
				mockAPI.EXPECT().NVMeSubsystemGetNamespaceCount(ctx, "ss-uuid-1").Return(int64(1024), nil)
				mockAPI.EXPECT().NVMeSubsystemGetNamespaceCount(ctx, "ss-uuid-2").Return(int64(100), nil)
			},
			expectedResult: "trident_subsystem_4321_2",
			expectError:    false,
		},
		{
			name: "Gap filling - subsystems 1 and 3 exist, both full, return 2",
			mockSetup: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().NVMeGetSubsystemsForNamespace(ctx, nsUUID).
					Return([]api.NVMeSubsystem{}, nil)
				mockAPI.EXPECT().NVMeSubsystemList(ctx, "trident_subsystem_4321*").
					Return([]api.NVMeSubsystem{
						{UUID: "ss-uuid-1", Name: "trident_subsystem_4321_1"},
						{UUID: "ss-uuid-3", Name: "trident_subsystem_4321_3"},
					}, nil)
				mockAPI.EXPECT().NVMeSubsystemGetNamespaceCount(ctx, "ss-uuid-1").Return(int64(1024), nil)
				mockAPI.EXPECT().NVMeSubsystemGetNamespaceCount(ctx, "ss-uuid-3").Return(int64(1024), nil)
			},
			expectedResult: "trident_subsystem_4321_2",
			expectError:    false,
		},
		{
			name: "Gap filling - subsystems 1,2,3 exist, all full, return 4",
			mockSetup: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().NVMeGetSubsystemsForNamespace(ctx, nsUUID).
					Return([]api.NVMeSubsystem{}, nil)
				mockAPI.EXPECT().NVMeSubsystemList(ctx, "trident_subsystem_4321*").
					Return([]api.NVMeSubsystem{
						{UUID: "ss-uuid-1", Name: "trident_subsystem_4321_1"},
						{UUID: "ss-uuid-2", Name: "trident_subsystem_4321_2"},
						{UUID: "ss-uuid-3", Name: "trident_subsystem_4321_3"},
					}, nil)
				mockAPI.EXPECT().NVMeSubsystemGetNamespaceCount(ctx, "ss-uuid-1").Return(int64(1024), nil)
				mockAPI.EXPECT().NVMeSubsystemGetNamespaceCount(ctx, "ss-uuid-2").Return(int64(1024), nil)
				mockAPI.EXPECT().NVMeSubsystemGetNamespaceCount(ctx, "ss-uuid-3").Return(int64(1024), nil)
			},
			expectedResult: "trident_subsystem_4321_4",
			expectError:    false,
		},
		{
			name: "Gap filling - subsystems 2,3,4 exist, all full, return 1",
			mockSetup: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().NVMeGetSubsystemsForNamespace(ctx, nsUUID).
					Return([]api.NVMeSubsystem{}, nil)
				mockAPI.EXPECT().NVMeSubsystemList(ctx, "trident_subsystem_4321*").
					Return([]api.NVMeSubsystem{
						{UUID: "ss-uuid-2", Name: "trident_subsystem_4321_2"},
						{UUID: "ss-uuid-3", Name: "trident_subsystem_4321_3"},
						{UUID: "ss-uuid-4", Name: "trident_subsystem_4321_4"},
					}, nil)
				mockAPI.EXPECT().NVMeSubsystemGetNamespaceCount(ctx, "ss-uuid-2").Return(int64(1024), nil)
				mockAPI.EXPECT().NVMeSubsystemGetNamespaceCount(ctx, "ss-uuid-3").Return(int64(1024), nil)
				mockAPI.EXPECT().NVMeSubsystemGetNamespaceCount(ctx, "ss-uuid-4").Return(int64(1024), nil)
			},
			expectedResult: "trident_subsystem_4321_1",
			expectError:    false,
		},
		{
			name: "Multiple gaps - subsystems 1,3,5 exist, all full, return 2",
			mockSetup: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().NVMeGetSubsystemsForNamespace(ctx, nsUUID).
					Return([]api.NVMeSubsystem{}, nil)
				mockAPI.EXPECT().NVMeSubsystemList(ctx, "trident_subsystem_4321*").
					Return([]api.NVMeSubsystem{
						{UUID: "ss-uuid-1", Name: "trident_subsystem_4321_1"},
						{UUID: "ss-uuid-3", Name: "trident_subsystem_4321_3"},
						{UUID: "ss-uuid-5", Name: "trident_subsystem_4321_5"},
					}, nil)
				mockAPI.EXPECT().NVMeSubsystemGetNamespaceCount(ctx, "ss-uuid-1").Return(int64(1024), nil)
				mockAPI.EXPECT().NVMeSubsystemGetNamespaceCount(ctx, "ss-uuid-3").Return(int64(1024), nil)
				mockAPI.EXPECT().NVMeSubsystemGetNamespaceCount(ctx, "ss-uuid-5").Return(int64(1024), nil)
			},
			expectedResult: "trident_subsystem_4321_2",
			expectError:    false,
		},
		{
			name: "Subsystem at boundary (1023 namespaces) has capacity",
			mockSetup: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().NVMeGetSubsystemsForNamespace(ctx, nsUUID).
					Return([]api.NVMeSubsystem{}, nil)
				mockAPI.EXPECT().NVMeSubsystemList(ctx, "trident_subsystem_4321*").
					Return([]api.NVMeSubsystem{
						{UUID: "ss-uuid-1", Name: "trident_subsystem_4321_1"},
					}, nil)
				mockAPI.EXPECT().NVMeSubsystemGetNamespaceCount(ctx, "ss-uuid-1").Return(int64(1023), nil)
			},
			expectedResult: "trident_subsystem_4321_1",
			expectError:    false,
		},
		{
			name: "Subsystem exactly at limit (1024 namespaces) is full",
			mockSetup: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().NVMeGetSubsystemsForNamespace(ctx, nsUUID).
					Return([]api.NVMeSubsystem{}, nil)
				mockAPI.EXPECT().NVMeSubsystemList(ctx, "trident_subsystem_4321*").
					Return([]api.NVMeSubsystem{
						{UUID: "ss-uuid-1", Name: "trident_subsystem_4321_1"},
					}, nil)
				mockAPI.EXPECT().NVMeSubsystemGetNamespaceCount(ctx, "ss-uuid-1").Return(int64(1024), nil)
			},
			expectedResult: "trident_subsystem_4321_2",
			expectError:    false,
		},
		{
			name: "Configured limit has capacity",
			mockSetup: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().NVMeGetSubsystemsForNamespace(ctx, nsUUID).
					Return([]api.NVMeSubsystem{}, nil)
				mockAPI.EXPECT().NVMeSubsystemList(ctx, "trident_subsystem_4321*").
					Return([]api.NVMeSubsystem{
						{UUID: "ss-uuid-1", Name: "trident_subsystem_4321_1"},
					}, nil)
				mockAPI.EXPECT().NVMeSubsystemGetNamespaceCount(ctx, "ss-uuid-1").Return(int64(49), nil)
			},
			maxNamespaces:  50,
			expectedResult: "trident_subsystem_4321_1",
			expectError:    false,
		},
		{
			name: "Configured limit is full",
			mockSetup: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().NVMeGetSubsystemsForNamespace(ctx, nsUUID).
					Return([]api.NVMeSubsystem{}, nil)
				mockAPI.EXPECT().NVMeSubsystemList(ctx, "trident_subsystem_4321*").
					Return([]api.NVMeSubsystem{
						{UUID: "ss-uuid-1", Name: "trident_subsystem_4321_1"},
					}, nil)
				mockAPI.EXPECT().NVMeSubsystemGetNamespaceCount(ctx, "ss-uuid-1").Return(int64(50), nil)
			},
			maxNamespaces:  50,
			expectedResult: "trident_subsystem_4321_2",
			expectError:    false,
		},
		{
			name: "Existing SuperSubsystem above lowered limit starts a new one",
			mockSetup: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().NVMeGetSubsystemsForNamespace(ctx, nsUUID).
					Return([]api.NVMeSubsystem{}, nil)
				mockAPI.EXPECT().NVMeSubsystemList(ctx, "trident_subsystem_4321*").
					Return([]api.NVMeSubsystem{
						{UUID: "ss-uuid-1", Name: "trident_subsystem_4321_1"},
					}, nil)
				mockAPI.EXPECT().NVMeSubsystemGetNamespaceCount(ctx, "ss-uuid-1").Return(int64(800), nil)
			},
			maxNamespaces:  50,
			expectedResult: "trident_subsystem_4321_2",
			expectError:    false,
		},
		{
			name: "Complex gap scenario - 1,2,4,5 exist, 1 has capacity",
			mockSetup: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().NVMeGetSubsystemsForNamespace(ctx, nsUUID).
					Return([]api.NVMeSubsystem{}, nil)
				mockAPI.EXPECT().NVMeSubsystemList(ctx, "trident_subsystem_4321*").
					Return([]api.NVMeSubsystem{
						{UUID: "ss-uuid-1", Name: "trident_subsystem_4321_1"},
						{UUID: "ss-uuid-2", Name: "trident_subsystem_4321_2"},
						{UUID: "ss-uuid-4", Name: "trident_subsystem_4321_4"},
						{UUID: "ss-uuid-5", Name: "trident_subsystem_4321_5"},
					}, nil)
				mockAPI.EXPECT().NVMeSubsystemGetNamespaceCount(ctx, "ss-uuid-1").Return(int64(100), nil)
				// Early exit - won't check ss-uuid-2, ss-uuid-4, ss-uuid-5
			},
			expectedResult: "trident_subsystem_4321_1",
			expectError:    false,
		},
		{
			name: "Complex gap scenario - 1,2,4,5 exist, all full, return 3",
			mockSetup: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().NVMeGetSubsystemsForNamespace(ctx, nsUUID).
					Return([]api.NVMeSubsystem{}, nil)
				mockAPI.EXPECT().NVMeSubsystemList(ctx, "trident_subsystem_4321*").
					Return([]api.NVMeSubsystem{
						{UUID: "ss-uuid-1", Name: "trident_subsystem_4321_1"},
						{UUID: "ss-uuid-2", Name: "trident_subsystem_4321_2"},
						{UUID: "ss-uuid-4", Name: "trident_subsystem_4321_4"},
						{UUID: "ss-uuid-5", Name: "trident_subsystem_4321_5"},
					}, nil)
				mockAPI.EXPECT().NVMeSubsystemGetNamespaceCount(ctx, "ss-uuid-1").Return(int64(1024), nil)
				mockAPI.EXPECT().NVMeSubsystemGetNamespaceCount(ctx, "ss-uuid-2").Return(int64(1024), nil)
				mockAPI.EXPECT().NVMeSubsystemGetNamespaceCount(ctx, "ss-uuid-4").Return(int64(1024), nil)
				mockAPI.EXPECT().NVMeSubsystemGetNamespaceCount(ctx, "ss-uuid-5").Return(int64(1024), nil)
			},
			expectedResult: "trident_subsystem_4321_3",
			expectError:    false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()

			mockAPI := mockapi.NewMockOntapAPI(ctrl)
			tt.mockSetup(mockAPI)
			maxNamespaces := tt.maxNamespaces
			if maxNamespaces == 0 {
				maxNamespaces = defaultNamespacesPerSuperSubsystem
			}
			result, err := getSuperSubsystemName(ctx, mockAPI, nsUUID, tridentUUID, maxNamespaces)

			if tt.expectError {
				assert.Error(t, err)
				if tt.errorContains != "" {
					assert.Contains(t, err.Error(), tt.errorContains)
				}
			} else {
				assert.NoError(t, err)
			}
			assert.Equal(t, tt.expectedResult, result)
		})
	}
}

func TestParseMaxNamespacesPerSuperSubsystem(t *testing.T) {
	tests := []struct {
		name          string
		value         string
		expectedLimit int64
		errorContains string
	}{
		{
			name:          "Omitted value uses default",
			value:         "",
			expectedLimit: defaultNamespacesPerSuperSubsystem,
		},
		{
			name:          "Minimum value",
			value:         "50",
			expectedLimit: minNamespacesPerSuperSubsystem,
		},
		{
			name:          "Maximum value",
			value:         "1024",
			expectedLimit: maxNamespacesPerSuperSubsystem,
		},
		{
			name:          "Valid value between boundaries",
			value:         "100",
			expectedLimit: 100,
		},
		{
			name:          "Non-numeric value",
			value:         "invalid",
			errorContains: `invalid config value "invalid" for maxNamespacesPerSuperSubsystem`,
		},
		{
			name:          "Below minimum",
			value:         "49",
			errorContains: `invalid config value "49" for maxNamespacesPerSuperSubsystem (minimum is 50)`,
		},
		{
			name:          "Value of 1 is rejected",
			value:         "1",
			errorContains: `invalid config value "1" for maxNamespacesPerSuperSubsystem (minimum is 50)`,
		},
		{
			name:          "Above maximum",
			value:         "1025",
			errorContains: `invalid config value "1025" for maxNamespacesPerSuperSubsystem (maximum is 1024)`,
		},
		{
			name:          "Leading space is rejected",
			value:         " 50",
			errorContains: `invalid config value " 50" for maxNamespacesPerSuperSubsystem`,
		},
		{
			name:          "Negative value",
			value:         "-1",
			errorContains: `invalid config value "-1" for maxNamespacesPerSuperSubsystem (minimum is 50)`,
		},
		{
			name:          "Explicit plus sign is accepted",
			value:         "+50",
			expectedLimit: minNamespacesPerSuperSubsystem,
		},
		{
			name:          "Leading zero is accepted as decimal",
			value:         "050",
			expectedLimit: minNamespacesPerSuperSubsystem,
		},
		{
			name:          "Value beyond int64",
			value:         "9223372036854775808",
			errorContains: `invalid config value "9223372036854775808" for maxNamespacesPerSuperSubsystem`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			limit, err := parseMaxNamespacesPerSuperSubsystem(ctx, tt.value)

			if tt.errorContains != "" {
				assert.ErrorContains(t, err, tt.errorContains)
				return
			}

			assert.NoError(t, err)
			assert.Equal(t, tt.expectedLimit, limit)
		})
	}
}

func TestParseAlternateNVMeSubsystemMapping(t *testing.T) {
	tests := []struct {
		name          string
		value         string
		driverContext tridentconfig.DriverContext
		expected      bool
		expectErr     bool
	}{
		{"Empty value defaults to false", "", tridentconfig.ContextCSI, false, false},
		{"True", "true", tridentconfig.ContextCSI, true, false},
		{"False", "false", tridentconfig.ContextCSI, false, false},
		{"Invalid value", "maybe", tridentconfig.ContextCSI, false, true},
		{"True in Docker is rejected", "true", tridentconfig.ContextDocker, false, true},
		{"False in Docker", "false", tridentconfig.ContextDocker, false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			enabled, err := parseAlternateNVMeSubsystemMapping(tt.value, tt.driverContext)
			if tt.expectErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
			assert.Equal(t, tt.expected, enabled)
		})
	}
}

func TestSelectPerNamespaceSubsystem(t *testing.T) {
	const (
		tridentUUID = "0b7c4a3e-8f0e-4b4e-9a3e-6a5d3c2b1a00"
		hostName    = "node-a"
		nsUUID      = "fakeNsUUID"
	)
	ownName := getNamespaceSpecificSubsystemName("trident_pvc_5c1e2d3f_1111_2222_3333_444455556666",
		"pvc-5c1e2d3f-1111-2222-3333-444455556666")
	full, short, err := getUniqueNodeSpecificSubsystemName(hostName, tridentUUID, nvmeSubsystemPrefix,
		maximumSubsystemNameLength)
	assert.NoError(t, err)
	_, otherNodeSS, _ := getUniqueNodeSpecificSubsystemName("node-b", tridentUUID, nvmeSubsystemPrefix,
		maximumSubsystemNameLength)
	longHost := strings.Repeat("h", 50)
	longFull, longShort, _ := getUniqueNodeSpecificSubsystemName(longHost, tridentUUID, nvmeSubsystemPrefix,
		maximumSubsystemNameLength)
	assert.NotEqual(t, longFull, longShort)
	// A 30-character host name gets the base64 form; the 50-character one above gets the hashed form.
	midFull, midShort, _ := getUniqueNodeSpecificSubsystemName(strings.Repeat("m", 30), tridentUUID,
		nvmeSubsystemPrefix, maximumSubsystemNameLength)
	assert.NotEqual(t, midFull, midShort)
	superSS := fmt.Sprintf("%s%s_1", superSubsystemNamePrefix, tridentUUID)

	tests := []struct {
		name                    string
		host                    string
		mapped                  []api.NVMeSubsystem
		apiErr                  error
		expected                string
		expectErr               bool
		expectStateError        bool
		expectPreconditionError bool
	}{
		{name: "Not mapped", host: hostName, mapped: []api.NVMeSubsystem{}, expected: ownName},
		{name: "Mapped to own subsystem", host: hostName, mapped: []api.NVMeSubsystem{{Name: ownName}}, expected: ownName},
		{name: "Mapped to super subsystem", host: hostName, mapped: []api.NVMeSubsystem{{Name: superSS}}, expected: superSS},
		{name: "Mapped to this node full name", host: hostName, mapped: []api.NVMeSubsystem{{Name: full}}, expected: full},
		{name: "Mapped to this node short name", host: hostName, mapped: []api.NVMeSubsystem{{Name: short}}, expected: short},
		{
			name: "Mapped to this node shortened name", host: longHost,
			mapped: []api.NVMeSubsystem{{Name: longShort}}, expected: longShort,
		},
		{
			name: "Mapped to another node", host: hostName, mapped: []api.NVMeSubsystem{{Name: otherNodeSS}},
			expectErr: true, expectStateError: true,
		},
		{
			name: "Mapped to another node base64 name", host: hostName, mapped: []api.NVMeSubsystem{{Name: midShort}},
			expectErr: true, expectStateError: true,
		},
		{
			name: "Mapped to another node hashed name", host: hostName, mapped: []api.NVMeSubsystem{{Name: longShort}},
			expectErr: true, expectStateError: true,
		},
		{
			name: "Mapped to another Trident's super subsystem", host: hostName,
			mapped:    []api.NVMeSubsystem{{Name: superSubsystemNamePrefix + "other-uuid_1"}},
			expectErr: true, expectPreconditionError: true,
		},
		{
			name: "Mapped to another Trident's per-node subsystem", host: hostName,
			mapped:    []api.NVMeSubsystem{{Name: "node-b_11111111-2222-3333-4444-555555555555"}},
			expectErr: true, expectPreconditionError: true,
		},
		{
			name: "Mapped to an admin-created subsystem", host: hostName,
			mapped:    []api.NVMeSubsystem{{Name: "admin_subsystem"}},
			expectErr: true, expectPreconditionError: true,
		},
		{name: "API error", host: hostName, apiErr: errors.New("api error"), expectErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockAPI := mockapi.NewMockOntapAPI(gomock.NewController(t))
			mockAPI.EXPECT().NVMeGetSubsystemsForNamespace(ctx, nsUUID).Return(tt.mapped, tt.apiErr)

			got, err := selectPerNamespaceSubsystem(ctx, mockAPI, nsUUID, ownName, tt.host, tridentUUID,
				nvmeSubsystemPrefix)
			if tt.expectErr {
				assert.Error(t, err)
				assert.Equal(t, tt.expectStateError, errors.IsVolumeStateError(err))
				assert.Equal(t, tt.expectPreconditionError, errors.IsPreconditionError(err))
				return
			}
			assert.NoError(t, err)
			assert.Equal(t, tt.expected, got)
		})
	}

	t.Run("Empty namespace UUID", func(t *testing.T) {
		mockAPI := mockapi.NewMockOntapAPI(gomock.NewController(t))
		_, err := selectPerNamespaceSubsystem(ctx, mockAPI, "", ownName, hostName, tridentUUID, nvmeSubsystemPrefix)
		assert.Error(t, err)
	})
}

func TestCleanupPerNamespaceSubsystem(t *testing.T) {
	const (
		ssName = "s_fakeVol"
		nsUUID = "fakeNsUUID"
	)
	subsystem := &api.NVMeSubsystem{Name: ssName, UUID: "fakeSsUUID"}

	tests := []struct {
		name       string
		setupMocks func(mockAPI *mockapi.MockOntapAPI)
		expectErr  bool
	}{
		{
			name: "Subsystem not found",
			setupMocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().NVMeSubsystemGetByName(ctx, ssName).Return(nil, nil)
			},
		},
		{
			name: "Lookup error",
			setupMocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().NVMeSubsystemGetByName(ctx, ssName).Return(nil, errors.New("api error"))
			},
			expectErr: true,
		},
		{
			name: "Mapping check error",
			setupMocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().NVMeSubsystemGetByName(ctx, ssName).Return(subsystem, nil)
				mockAPI.EXPECT().NVMeIsNamespaceMapped(ctx, subsystem.UUID, nsUUID).Return(
					false, errors.New("api error"))
			},
			expectErr: true,
		},
		{
			name: "Namespace count error",
			setupMocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().NVMeSubsystemGetByName(ctx, ssName).Return(subsystem, nil)
				mockAPI.EXPECT().NVMeIsNamespaceMapped(ctx, subsystem.UUID, nsUUID).Return(false, nil)
				mockAPI.EXPECT().NVMeSubsystemGetNamespaceCount(ctx, subsystem.UUID).Return(
					int64(0), errors.New("api error"))
			},
			expectErr: true,
		},
		{
			name: "Found and mapped",
			setupMocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().NVMeSubsystemGetByName(ctx, ssName).Return(subsystem, nil)
				mockAPI.EXPECT().NVMeIsNamespaceMapped(ctx, subsystem.UUID, nsUUID).Return(true, nil)
				mockAPI.EXPECT().NVMeSubsystemRemoveNamespace(ctx, subsystem.UUID, nsUUID).Return(nil)
				mockAPI.EXPECT().NVMeSubsystemGetNamespaceCount(ctx, subsystem.UUID).Return(int64(0), nil)
				mockAPI.EXPECT().NVMeSubsystemDelete(ctx, subsystem.UUID).Return(nil)
			},
		},
		{
			name: "Found and not mapped",
			setupMocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().NVMeSubsystemGetByName(ctx, ssName).Return(subsystem, nil)
				mockAPI.EXPECT().NVMeIsNamespaceMapped(ctx, subsystem.UUID, nsUUID).Return(false, nil)
				mockAPI.EXPECT().NVMeSubsystemGetNamespaceCount(ctx, subsystem.UUID).Return(int64(0), nil)
				mockAPI.EXPECT().NVMeSubsystemDelete(ctx, subsystem.UUID).Return(nil)
			},
		},
		{
			name: "Subsystem still has other namespaces",
			setupMocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().NVMeSubsystemGetByName(ctx, ssName).Return(subsystem, nil)
				mockAPI.EXPECT().NVMeIsNamespaceMapped(ctx, subsystem.UUID, nsUUID).Return(false, nil)
				mockAPI.EXPECT().NVMeSubsystemGetNamespaceCount(ctx, subsystem.UUID).Return(int64(1), nil)
			},
		},
		{
			name: "Unmap error",
			setupMocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().NVMeSubsystemGetByName(ctx, ssName).Return(subsystem, nil)
				mockAPI.EXPECT().NVMeIsNamespaceMapped(ctx, subsystem.UUID, nsUUID).Return(true, nil)
				mockAPI.EXPECT().NVMeSubsystemRemoveNamespace(ctx, subsystem.UUID, nsUUID).Return(
					errors.New("api error"))
			},
			expectErr: true,
		},
		{
			name: "Delete error",
			setupMocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().NVMeSubsystemGetByName(ctx, ssName).Return(subsystem, nil)
				mockAPI.EXPECT().NVMeIsNamespaceMapped(ctx, subsystem.UUID, nsUUID).Return(true, nil)
				mockAPI.EXPECT().NVMeSubsystemRemoveNamespace(ctx, subsystem.UUID, nsUUID).Return(nil)
				mockAPI.EXPECT().NVMeSubsystemGetNamespaceCount(ctx, subsystem.UUID).Return(int64(0), nil)
				mockAPI.EXPECT().NVMeSubsystemDelete(ctx, subsystem.UUID).Return(errors.New("api error"))
			},
			expectErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockAPI := mockapi.NewMockOntapAPI(gomock.NewController(t))
			tt.setupMocks(mockAPI)
			err := cleanupPerNamespaceSubsystem(ctx, mockAPI, ssName, nsUUID)
			if tt.expectErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestNVMeRemoveHostFromSubsystem(t *testing.T) {
	subsystemUUID := "fake-subsystem-uuid"
	hostNQN := "nqn.2024-01.com.netapp:host1"
	namespaceUUID := "fake-namespace-uuid"
	namespaceUUID2 := "fake-namespace-uuid-2"

	tests := []struct {
		name                      string
		subsystemUUID             string
		hostNQN                   string
		namespacesPublishedToNode []string
		mockSetup                 func(*mockapi.MockOntapAPI)
		expectedHostRemoved       bool
		expectedError             bool
	}{
		{
			name:                      "Error checking if host exists",
			subsystemUUID:             subsystemUUID,
			hostNQN:                   hostNQN,
			namespacesPublishedToNode: []string{namespaceUUID},
			mockSetup: func(mock *mockapi.MockOntapAPI) {
				mock.EXPECT().NVMeGetHostsOfSubsystem(ctx, subsystemUUID).
					Return(nil, errors.New("API error"))
			},
			expectedHostRemoved: false,
			expectedError:       true,
		},
		{
			name:                      "Host not present in subsystem",
			subsystemUUID:             subsystemUUID,
			hostNQN:                   hostNQN,
			namespacesPublishedToNode: []string{namespaceUUID},
			mockSetup: func(mock *mockapi.MockOntapAPI) {
				mock.EXPECT().NVMeGetHostsOfSubsystem(ctx, subsystemUUID).
					Return([]*api.NvmeSubsystemHost{}, nil)
			},
			expectedHostRemoved: false,
			expectedError:       false,
		},
		{
			name:                      "Error checking if host has mounted other namespaces from subsystem",
			subsystemUUID:             subsystemUUID,
			hostNQN:                   hostNQN,
			namespacesPublishedToNode: []string{namespaceUUID},
			mockSetup: func(mock *mockapi.MockOntapAPI) {
				mock.EXPECT().NVMeGetHostsOfSubsystem(ctx, subsystemUUID).
					Return([]*api.NvmeSubsystemHost{{NQN: hostNQN}}, nil)
				mock.EXPECT().NVMeGetNamespaceUUIDsForSubsystem(ctx, subsystemUUID).
					Return(nil, errors.New("API error"))
			},
			expectedHostRemoved: false,
			expectedError:       true,
		},
		{
			name:                      "Host has other namespaces from subsystem - cannot remove",
			subsystemUUID:             subsystemUUID,
			hostNQN:                   hostNQN,
			namespacesPublishedToNode: []string{namespaceUUID, namespaceUUID2},
			mockSetup: func(mock *mockapi.MockOntapAPI) {
				mock.EXPECT().NVMeGetHostsOfSubsystem(ctx, subsystemUUID).
					Return([]*api.NvmeSubsystemHost{{NQN: hostNQN}}, nil)
				mock.EXPECT().NVMeGetNamespaceUUIDsForSubsystem(ctx, subsystemUUID).
					Return([]string{namespaceUUID, namespaceUUID2}, nil)
			},
			expectedHostRemoved: false,
			expectedError:       false,
		},
		{
			name:                      "Error removing host",
			subsystemUUID:             subsystemUUID,
			hostNQN:                   hostNQN,
			namespacesPublishedToNode: []string{},
			mockSetup: func(mock *mockapi.MockOntapAPI) {
				mock.EXPECT().NVMeGetHostsOfSubsystem(ctx, subsystemUUID).
					Return([]*api.NvmeSubsystemHost{{NQN: hostNQN}}, nil)
				mock.EXPECT().NVMeGetNamespaceUUIDsForSubsystem(ctx, subsystemUUID).
					Return([]string{namespaceUUID}, nil)
				mock.EXPECT().NVMeRemoveHostFromSubsystem(ctx, hostNQN, subsystemUUID).
					Return(errors.New("API error"))
			},
			expectedHostRemoved: false,
			expectedError:       true,
		},
		{
			name:                      "Success - host removed",
			subsystemUUID:             subsystemUUID,
			hostNQN:                   hostNQN,
			namespacesPublishedToNode: []string{},
			mockSetup: func(mock *mockapi.MockOntapAPI) {
				mock.EXPECT().NVMeGetHostsOfSubsystem(ctx, subsystemUUID).
					Return([]*api.NvmeSubsystemHost{{NQN: hostNQN}}, nil)
				mock.EXPECT().NVMeGetNamespaceUUIDsForSubsystem(ctx, subsystemUUID).
					Return([]string{namespaceUUID}, nil)
				mock.EXPECT().NVMeRemoveHostFromSubsystem(ctx, hostNQN, subsystemUUID).
					Return(nil)
			},
			expectedHostRemoved: true,
			expectedError:       false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()

			mockAPI := mockapi.NewMockOntapAPI(ctrl)
			tt.mockSetup(mockAPI)

			hostRemoved, err := RemoveHostFromSubsystem(
				ctx,
				mockAPI,
				tt.hostNQN,
				tt.subsystemUUID,
				tt.namespacesPublishedToNode,
			)

			assert.Equal(t, tt.expectedHostRemoved, hostRemoved)
			if tt.expectedError {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestIsHostPresentInSubsystem(t *testing.T) {
	subsystemUUID := "fake-subsystem-uuid"
	hostNQN := "nqn.2024-01.com.netapp:host1"

	tests := []struct {
		name          string
		subsystemUUID string
		hostNQN       string
		mockSetup     func(*mockapi.MockOntapAPI)
		expectedFound bool
		expectedError bool
	}{
		{
			name:          "Error getting hosts",
			subsystemUUID: subsystemUUID,
			hostNQN:       hostNQN,
			mockSetup: func(mock *mockapi.MockOntapAPI) {
				mock.EXPECT().NVMeGetHostsOfSubsystem(ctx, subsystemUUID).
					Return(nil, errors.New("API error"))
			},
			expectedFound: false,
			expectedError: true,
		},
		{
			name:          "Host found",
			subsystemUUID: subsystemUUID,
			hostNQN:       hostNQN,
			mockSetup: func(mock *mockapi.MockOntapAPI) {
				mock.EXPECT().NVMeGetHostsOfSubsystem(ctx, subsystemUUID).
					Return([]*api.NvmeSubsystemHost{{NQN: hostNQN}}, nil)
			},
			expectedFound: true,
			expectedError: false,
		},
		{
			name:          "Host not found",
			subsystemUUID: subsystemUUID,
			hostNQN:       hostNQN,
			mockSetup: func(mock *mockapi.MockOntapAPI) {
				mock.EXPECT().NVMeGetHostsOfSubsystem(ctx, subsystemUUID).
					Return([]*api.NvmeSubsystemHost{{NQN: "different-nqn"}}, nil)
			},
			expectedFound: false,
			expectedError: false,
		},
		{
			name:          "Nil host in list",
			subsystemUUID: subsystemUUID,
			hostNQN:       hostNQN,
			mockSetup: func(mock *mockapi.MockOntapAPI) {
				mock.EXPECT().NVMeGetHostsOfSubsystem(ctx, subsystemUUID).
					Return([]*api.NvmeSubsystemHost{nil, {NQN: hostNQN}}, nil)
			},
			expectedFound: true,
			expectedError: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()

			mockAPI := mockapi.NewMockOntapAPI(ctrl)
			tt.mockSetup(mockAPI)

			found, err := isHostPresentInSubsystem(ctx, mockAPI, tt.subsystemUUID, tt.hostNQN)

			assert.Equal(t, tt.expectedFound, found)
			if tt.expectedError {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestNamespacesFromSubsystemExistsOnHost(t *testing.T) {
	subsystemUUID := "fake-subsystem-uuid"
	namespaceUUID := "fake-namespace-uuid"
	namespaceUUID2 := "fake-namespace-uuid-2"

	tests := []struct {
		name                      string
		subsystemUUID             string
		namespacesPublishedToNode []string
		mockSetup                 func(*mockapi.MockOntapAPI)
		expectedExists            bool
		expectedError             bool
	}{
		{
			name:                      "Error getting namespaces for subsystem",
			subsystemUUID:             subsystemUUID,
			namespacesPublishedToNode: []string{namespaceUUID},
			mockSetup: func(mock *mockapi.MockOntapAPI) {
				mock.EXPECT().NVMeGetNamespaceUUIDsForSubsystem(ctx, subsystemUUID).
					Return(nil, errors.New("API error"))
			},
			expectedExists: false,
			expectedError:  true,
		},
		{
			name:                      "Namespace exists on host",
			subsystemUUID:             subsystemUUID,
			namespacesPublishedToNode: []string{namespaceUUID, namespaceUUID2},
			mockSetup: func(mock *mockapi.MockOntapAPI) {
				mock.EXPECT().NVMeGetNamespaceUUIDsForSubsystem(ctx, subsystemUUID).
					Return([]string{namespaceUUID}, nil)
			},
			expectedExists: true,
			expectedError:  false,
		},
		{
			name:                      "No matching namespaces",
			subsystemUUID:             subsystemUUID,
			namespacesPublishedToNode: []string{namespaceUUID2},
			mockSetup: func(mock *mockapi.MockOntapAPI) {
				mock.EXPECT().NVMeGetNamespaceUUIDsForSubsystem(ctx, subsystemUUID).
					Return([]string{namespaceUUID}, nil)
			},
			expectedExists: false,
			expectedError:  false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()

			mockAPI := mockapi.NewMockOntapAPI(ctrl)
			tt.mockSetup(mockAPI)

			exists, err := namespacesFromSubsystemExistsOnHost(
				ctx,
				mockAPI,
				tt.subsystemUUID,
				tt.namespacesPublishedToNode,
			)

			assert.Equal(t, tt.expectedExists, exists)
			if tt.expectedError {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestNVMeEnsureNamespaceUnmapped(t *testing.T) {
	subsystemUUID := "fake-subsystem-uuid"
	namespaceUUID := "fake-namespace-uuid"
	host2NQN := "nqn.2024-01.com.netapp:host2"

	tests := []struct {
		name                   string
		subsystemUUID          string
		namespaceUUID          string
		publishedNodes         []*tridentmodels.Node
		mockSetup              func(*mockapi.MockOntapAPI)
		expectedNamespaceUnmap bool
		expectedError          bool
	}{
		{
			name:           "Error checking namespace mapping",
			subsystemUUID:  subsystemUUID,
			namespaceUUID:  namespaceUUID,
			publishedNodes: nil,
			mockSetup: func(mock *mockapi.MockOntapAPI) {
				mock.EXPECT().NVMeIsNamespaceMapped(ctx, subsystemUUID, namespaceUUID).
					Return(false, errors.New("API error"))
			},
			expectedNamespaceUnmap: false,
			expectedError:          true,
		},
		{
			name:           "Namespace not mapped - already unmapped",
			subsystemUUID:  subsystemUUID,
			namespaceUUID:  namespaceUUID,
			publishedNodes: nil,
			mockSetup: func(mock *mockapi.MockOntapAPI) {
				mock.EXPECT().NVMeIsNamespaceMapped(ctx, subsystemUUID, namespaceUUID).
					Return(false, nil)
			},
			expectedNamespaceUnmap: true,
			expectedError:          false,
		},
		{
			name:           "Error checking if other hosts need namespace",
			subsystemUUID:  subsystemUUID,
			namespaceUUID:  namespaceUUID,
			publishedNodes: []*tridentmodels.Node{{NQN: host2NQN}},
			mockSetup: func(mock *mockapi.MockOntapAPI) {
				mock.EXPECT().NVMeIsNamespaceMapped(ctx, subsystemUUID, namespaceUUID).
					Return(true, nil)
				mock.EXPECT().NVMeGetHostsOfSubsystem(ctx, subsystemUUID).
					Return(nil, errors.New("API error"))
			},
			expectedNamespaceUnmap: false,
			expectedError:          true,
		},
		{
			name:           "Other hosts need namespace - cannot unmap",
			subsystemUUID:  subsystemUUID,
			namespaceUUID:  namespaceUUID,
			publishedNodes: []*tridentmodels.Node{{NQN: host2NQN}},
			mockSetup: func(mock *mockapi.MockOntapAPI) {
				mock.EXPECT().NVMeIsNamespaceMapped(ctx, subsystemUUID, namespaceUUID).
					Return(true, nil)
				mock.EXPECT().NVMeGetHostsOfSubsystem(ctx, subsystemUUID).
					Return([]*api.NvmeSubsystemHost{{NQN: host2NQN}}, nil)
			},
			expectedNamespaceUnmap: false,
			expectedError:          false,
		},
		{
			name:           "Error unmapping namespace",
			subsystemUUID:  subsystemUUID,
			namespaceUUID:  namespaceUUID,
			publishedNodes: nil,
			mockSetup: func(mock *mockapi.MockOntapAPI) {
				mock.EXPECT().NVMeIsNamespaceMapped(ctx, subsystemUUID, namespaceUUID).
					Return(true, nil)
				mock.EXPECT().NVMeGetHostsOfSubsystem(ctx, subsystemUUID).
					Return([]*api.NvmeSubsystemHost{}, nil)
				mock.EXPECT().NVMeSubsystemRemoveNamespace(ctx, subsystemUUID, namespaceUUID).
					Return(errors.New("API error"))
			},
			expectedNamespaceUnmap: false,
			expectedError:          true,
		},
		{
			name:           "Success - namespace unmapped",
			subsystemUUID:  subsystemUUID,
			namespaceUUID:  namespaceUUID,
			publishedNodes: nil,
			mockSetup: func(mock *mockapi.MockOntapAPI) {
				mock.EXPECT().NVMeIsNamespaceMapped(ctx, subsystemUUID, namespaceUUID).
					Return(true, nil)
				mock.EXPECT().NVMeGetHostsOfSubsystem(ctx, subsystemUUID).
					Return([]*api.NvmeSubsystemHost{}, nil)
				mock.EXPECT().NVMeSubsystemRemoveNamespace(ctx, subsystemUUID, namespaceUUID).
					Return(nil)
			},
			expectedNamespaceUnmap: true,
			expectedError:          false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()

			mockAPI := mockapi.NewMockOntapAPI(ctrl)
			tt.mockSetup(mockAPI)

			namespaceUnmapped, err := UnmapNamespaceFromSubsystem(
				ctx,
				mockAPI,
				tt.subsystemUUID,
				tt.namespaceUUID,
				tt.publishedNodes,
			)

			assert.Equal(t, tt.expectedNamespaceUnmap, namespaceUnmapped)
			if tt.expectedError {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestIsNamespaceMappedToSubsystem(t *testing.T) {
	subsystemUUID := "fake-subsystem-uuid"
	namespaceUUID := "fake-namespace-uuid"

	tests := []struct {
		name           string
		subsystemUUID  string
		namespaceUUID  string
		mockSetup      func(*mockapi.MockOntapAPI)
		expectedMapped bool
		expectedError  bool
	}{
		{
			name:          "Error checking mapping",
			subsystemUUID: subsystemUUID,
			namespaceUUID: namespaceUUID,
			mockSetup: func(mock *mockapi.MockOntapAPI) {
				mock.EXPECT().NVMeIsNamespaceMapped(ctx, subsystemUUID, namespaceUUID).
					Return(false, errors.New("API error"))
			},
			expectedMapped: false,
			expectedError:  true,
		},
		{
			name:          "Namespace mapped",
			subsystemUUID: subsystemUUID,
			namespaceUUID: namespaceUUID,
			mockSetup: func(mock *mockapi.MockOntapAPI) {
				mock.EXPECT().NVMeIsNamespaceMapped(ctx, subsystemUUID, namespaceUUID).
					Return(true, nil)
			},
			expectedMapped: true,
			expectedError:  false,
		},
		{
			name:          "Namespace not mapped",
			subsystemUUID: subsystemUUID,
			namespaceUUID: namespaceUUID,
			mockSetup: func(mock *mockapi.MockOntapAPI) {
				mock.EXPECT().NVMeIsNamespaceMapped(ctx, subsystemUUID, namespaceUUID).
					Return(false, nil)
			},
			expectedMapped: false,
			expectedError:  false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()

			mockAPI := mockapi.NewMockOntapAPI(ctrl)
			tt.mockSetup(mockAPI)

			isMapped, err := isNamespaceMappedToSubsystem(ctx, mockAPI, tt.subsystemUUID, tt.namespaceUUID)

			assert.Equal(t, tt.expectedMapped, isMapped)
			if tt.expectedError {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestOtherHostsNeedNamespace(t *testing.T) {
	subsystemUUID := "fake-subsystem-uuid"
	hostNQN := "nqn.2024-01.com.netapp:host1"
	host2NQN := "nqn.2024-01.com.netapp:host2"

	tests := []struct {
		name              string
		subsystemUUID     string
		publishedNodes    []*tridentmodels.Node
		mockSetup         func(*mockapi.MockOntapAPI)
		expectedOtherNeed bool
		expectedError     bool
	}{
		{
			name:           "Error getting hosts",
			subsystemUUID:  subsystemUUID,
			publishedNodes: []*tridentmodels.Node{{NQN: hostNQN}},
			mockSetup: func(mock *mockapi.MockOntapAPI) {
				mock.EXPECT().NVMeGetHostsOfSubsystem(ctx, subsystemUUID).
					Return(nil, errors.New("API error"))
			},
			expectedOtherNeed: false,
			expectedError:     true,
		},
		{
			name:           "Other host needs namespace",
			subsystemUUID:  subsystemUUID,
			publishedNodes: []*tridentmodels.Node{{NQN: host2NQN}},
			mockSetup: func(mock *mockapi.MockOntapAPI) {
				mock.EXPECT().NVMeGetHostsOfSubsystem(ctx, subsystemUUID).
					Return([]*api.NvmeSubsystemHost{{NQN: hostNQN}, {NQN: host2NQN}}, nil)
			},
			expectedOtherNeed: true,
			expectedError:     false,
		},
		{
			name:           "No other hosts need namespace",
			subsystemUUID:  subsystemUUID,
			publishedNodes: []*tridentmodels.Node{{NQN: "different-nqn"}},
			mockSetup: func(mock *mockapi.MockOntapAPI) {
				mock.EXPECT().NVMeGetHostsOfSubsystem(ctx, subsystemUUID).
					Return([]*api.NvmeSubsystemHost{{NQN: hostNQN}}, nil)
			},
			expectedOtherNeed: false,
			expectedError:     false,
		},
		{
			name:           "Nil node in published nodes",
			subsystemUUID:  subsystemUUID,
			publishedNodes: []*tridentmodels.Node{nil, {NQN: host2NQN}},
			mockSetup: func(mock *mockapi.MockOntapAPI) {
				mock.EXPECT().NVMeGetHostsOfSubsystem(ctx, subsystemUUID).
					Return([]*api.NvmeSubsystemHost{{NQN: host2NQN}}, nil)
			},
			expectedOtherNeed: true,
			expectedError:     false,
		},
		{
			name:           "Empty NQN in published node",
			subsystemUUID:  subsystemUUID,
			publishedNodes: []*tridentmodels.Node{{NQN: ""}},
			mockSetup: func(mock *mockapi.MockOntapAPI) {
				mock.EXPECT().NVMeGetHostsOfSubsystem(ctx, subsystemUUID).
					Return([]*api.NvmeSubsystemHost{{NQN: hostNQN}}, nil)
			},
			expectedOtherNeed: false,
			expectedError:     false,
		},
		{
			name:           "Nil host in subsystem",
			subsystemUUID:  subsystemUUID,
			publishedNodes: []*tridentmodels.Node{{NQN: hostNQN}},
			mockSetup: func(mock *mockapi.MockOntapAPI) {
				mock.EXPECT().NVMeGetHostsOfSubsystem(ctx, subsystemUUID).
					Return([]*api.NvmeSubsystemHost{nil, {NQN: hostNQN}}, nil)
			},
			expectedOtherNeed: true,
			expectedError:     false,
		},
		{
			name:           "Empty NQN in subsystem host",
			subsystemUUID:  subsystemUUID,
			publishedNodes: []*tridentmodels.Node{{NQN: hostNQN}},
			mockSetup: func(mock *mockapi.MockOntapAPI) {
				mock.EXPECT().NVMeGetHostsOfSubsystem(ctx, subsystemUUID).
					Return([]*api.NvmeSubsystemHost{{NQN: ""}}, nil)
			},
			expectedOtherNeed: false,
			expectedError:     false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()

			mockAPI := mockapi.NewMockOntapAPI(ctrl)
			tt.mockSetup(mockAPI)

			otherNeed, err := otherHostsNeedNamespace(ctx, mockAPI, tt.subsystemUUID, tt.publishedNodes)

			assert.Equal(t, tt.expectedOtherNeed, otherNeed)
			if tt.expectedError {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestDeleteSubsystemIfEmpty(t *testing.T) {
	subsystemUUID := "fake-subsystem-uuid"

	tests := []struct {
		name          string
		subsystemUUID string
		mockSetup     func(*mockapi.MockOntapAPI)
		expectedError bool
	}{
		{
			name:          "Error getting namespace count - returns nil",
			subsystemUUID: subsystemUUID,
			mockSetup: func(mock *mockapi.MockOntapAPI) {
				mock.EXPECT().NVMeSubsystemGetNamespaceCount(ctx, subsystemUUID).
					Return(int64(0), errors.New("API error"))
			},
			expectedError: false,
		},
		{
			name:          "Subsystem has namespaces - not deleted",
			subsystemUUID: subsystemUUID,
			mockSetup: func(mock *mockapi.MockOntapAPI) {
				mock.EXPECT().NVMeSubsystemGetNamespaceCount(ctx, subsystemUUID).
					Return(int64(2), nil)
			},
			expectedError: false,
		},
		{
			name:          "Error deleting subsystem",
			subsystemUUID: subsystemUUID,
			mockSetup: func(mock *mockapi.MockOntapAPI) {
				mock.EXPECT().NVMeSubsystemGetNamespaceCount(ctx, subsystemUUID).
					Return(int64(0), nil)
				mock.EXPECT().NVMeSubsystemDelete(ctx, subsystemUUID).
					Return(errors.New("API error"))
			},
			expectedError: true,
		},
		{
			name:          "Success - subsystem deleted",
			subsystemUUID: subsystemUUID,
			mockSetup: func(mock *mockapi.MockOntapAPI) {
				mock.EXPECT().NVMeSubsystemGetNamespaceCount(ctx, subsystemUUID).
					Return(int64(0), nil)
				mock.EXPECT().NVMeSubsystemDelete(ctx, subsystemUUID).
					Return(nil)
			},
			expectedError: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()

			mockAPI := mockapi.NewMockOntapAPI(ctrl)
			tt.mockSetup(mockAPI)

			err := deleteSubsystemIfEmpty(ctx, mockAPI, tt.subsystemUUID)

			if tt.expectedError {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}
func TestCreateFlexvol_BalancedPlacement_Success(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()
	ctx := context.Background()
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)
	volume := api.Volume{
		Name:       "testVol",
		Aggregates: []string{managedStoragePoolName},
	}
	mockAPI.EXPECT().IsDisaggregated().Return(false).AnyTimes()
	mockAPI.EXPECT().IsSANOptimized().Return(false).AnyTimes()
	mockAPI.EXPECT().VolumeCreateBalanced(ctx, volume).Return("", nil)
	_, err := createFlexvol(ctx, mockAPI, volume)
	assert.NoError(t, err)
}

func TestCreateFlexvol_BalancedPlacement_Error(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()
	ctx := context.Background()
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)
	volume := api.Volume{
		Name:       "testVol",
		Aggregates: []string{managedStoragePoolName},
	}
	mockAPI.EXPECT().IsDisaggregated().Return(false).AnyTimes()
	mockAPI.EXPECT().IsSANOptimized().Return(false).AnyTimes()
	mockAPI.EXPECT().VolumeCreateBalanced(ctx, volume).Return("", fmt.Errorf("balanced create failed"))
	_, err := createFlexvol(ctx, mockAPI, volume)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "balanced create failed")
}

func TestCreateFlexvol_LegacyCreate_Success(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()
	ctx := context.Background()
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)
	volume := api.Volume{
		Name:       "testVol",
		Aggregates: []string{"aggr1"},
	}
	mockAPI.EXPECT().IsDisaggregated().Return(false).AnyTimes()
	mockAPI.EXPECT().IsSANOptimized().Return(false).AnyTimes()
	mockAPI.EXPECT().VolumeCreate(ctx, volume).Return("", nil)
	_, err := createFlexvol(ctx, mockAPI, volume)
	assert.NoError(t, err)
}

func TestCreateFlexvol_LegacyCreate_Error(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()
	ctx := context.Background()
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)
	volume := api.Volume{
		Name:       "testVol",
		Aggregates: []string{"aggr1"},
	}
	mockAPI.EXPECT().IsDisaggregated().Return(false).AnyTimes()
	mockAPI.EXPECT().IsSANOptimized().Return(false).AnyTimes()
	mockAPI.EXPECT().VolumeCreate(ctx, volume).Return("", fmt.Errorf("create failed"))
	_, err := createFlexvol(ctx, mockAPI, volume)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "create failed")
}

func TestCreateFlexvol_AutosizePolicy(t *testing.T) {
	autosizePolicy := &api.VolumeAutosizePolicy{
		Mode:                 api.VolumeAutosizeModeGrow,
		GrowThresholdPercent: 85,
		MaximumSizeBytes:     2048,
	}
	volume := api.Volume{
		Name:           "testVol",
		Aggregates:     []string{"aggr1"},
		AutosizePolicy: autosizePolicy,
	}
	balancedVolume := api.Volume{
		Name:           "testVol",
		Aggregates:     []string{managedStoragePoolName},
		AutosizePolicy: autosizePolicy,
	}

	tests := []struct {
		name       string
		isREST     bool
		volume     api.Volume
		setupMocks func(mockAPI *mockapi.MockOntapAPI)
		wantErr    string
	}{
		{
			name:   "REST sets autosize on create",
			isREST: true,
			volume: volume,
			setupMocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeCreate(ctx, volume).Return("uuid1", nil)
			},
		},
		{
			name:   "REST balanced applies autosize by UUID after create",
			isREST: true,
			volume: balancedVolume,
			setupMocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeCreateBalanced(ctx, balancedVolume).Return("uuid1", nil)
				mockAPI.EXPECT().VolumeSetAutosizePolicy(ctx, balancedVolume.Name, "uuid1", *autosizePolicy).Return(nil)
			},
		},
		{
			name:   "REST balanced autosize failure destroys volume by UUID",
			isREST: true,
			volume: balancedVolume,
			setupMocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeCreateBalanced(ctx, balancedVolume).Return("uuid1", nil)
				mockAPI.EXPECT().VolumeSetAutosizePolicy(ctx, balancedVolume.Name, "uuid1", *autosizePolicy).
					Return(fmt.Errorf("autosize rejected"))
				mockAPI.EXPECT().VolumeDestroyByUUID(ctx, "uuid1", balancedVolume.Name, true, true).Return(nil)
			},
			wantErr: "autosize rejected",
		},
		{
			name:   "REST balanced autosize failure and destroy failure",
			isREST: true,
			volume: balancedVolume,
			setupMocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeCreateBalanced(ctx, balancedVolume).Return("uuid1", nil)
				mockAPI.EXPECT().VolumeSetAutosizePolicy(ctx, balancedVolume.Name, "uuid1", *autosizePolicy).
					Return(fmt.Errorf("autosize rejected"))
				mockAPI.EXPECT().VolumeDestroyByUUID(ctx, "uuid1", balancedVolume.Name, true, true).
					Return(fmt.Errorf("destroy failed"))
			},
			wantErr: "destroy failed",
		},
		{
			name:   "ZAPI applies autosize after create",
			volume: volume,
			setupMocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeCreate(ctx, volume).Return("", nil)
				mockAPI.EXPECT().VolumeSetAutosizePolicy(ctx, volume.Name, "", *autosizePolicy).Return(nil)
			},
		},
		{
			name:   "ZAPI autosize failure destroys volume",
			volume: volume,
			setupMocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeCreate(ctx, volume).Return("", nil)
				mockAPI.EXPECT().VolumeSetAutosizePolicy(ctx, volume.Name, "", *autosizePolicy).
					Return(fmt.Errorf("autosize rejected"))
				mockAPI.EXPECT().VolumeDestroy(ctx, volume.Name, true, true).Return(nil)
			},
			wantErr: "autosize rejected",
		},
		{
			name:   "ZAPI autosize failure and destroy failure",
			volume: volume,
			setupMocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeCreate(ctx, volume).Return("", nil)
				mockAPI.EXPECT().VolumeSetAutosizePolicy(ctx, volume.Name, "", *autosizePolicy).
					Return(fmt.Errorf("autosize rejected"))
				mockAPI.EXPECT().VolumeDestroy(ctx, volume.Name, true, true).Return(fmt.Errorf("destroy failed"))
			},
			wantErr: "destroy failed",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mockCtrl := gomock.NewController(t)
			mockAPI := mockapi.NewMockOntapAPI(mockCtrl)
			mockAPI.EXPECT().IsDisaggregated().Return(false).AnyTimes()
			mockAPI.EXPECT().IsSANOptimized().Return(false).AnyTimes()
			mockAPI.EXPECT().IsREST().Return(tc.isREST).AnyTimes()
			tc.setupMocks(mockAPI)

			_, err := createFlexvol(ctx, mockAPI, tc.volume)

			if tc.wantErr != "" {
				assert.ErrorContains(t, err, tc.wantErr)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestCreateFlexvol_AFX_NoBalancedPlacementSupport(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()
	ctx := context.Background()
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)
	volume := api.Volume{
		Name:       "testVol",
		Aggregates: []string{managedStoragePoolName},
	}
	mockAPI.EXPECT().IsDisaggregated().Return(true).AnyTimes()
	mockAPI.EXPECT().IsSANOptimized().Return(false).AnyTimes()
	mockAPI.EXPECT().SupportsFeature(ctx, api.BalancedPlacement).Return(false)
	mockAPI.EXPECT().VolumeCreate(ctx, gomock.Any()).Return("", nil)
	_, err := createFlexvol(ctx, mockAPI, volume)
	assert.NoError(t, err)
}

func TestCreateFlexvol_AFX_NoBalancedPlacementSupport_Error(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()
	ctx := context.Background()
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)
	volume := api.Volume{
		Name:       "testVol",
		Aggregates: []string{managedStoragePoolName},
	}
	mockAPI.EXPECT().IsDisaggregated().Return(true).AnyTimes()
	mockAPI.EXPECT().IsSANOptimized().Return(false).AnyTimes()
	mockAPI.EXPECT().SupportsFeature(ctx, api.BalancedPlacement).Return(false)
	mockAPI.EXPECT().VolumeCreate(ctx, gomock.Any()).Return("", fmt.Errorf("legacy create failed"))
	_, err := createFlexvol(ctx, mockAPI, volume)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "legacy create failed")
}

func TestCreateFlexvol_AFX_WithBalancedPlacementSupport(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()
	ctx := context.Background()
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)
	volume := api.Volume{
		Name:       "testVol",
		Aggregates: []string{managedStoragePoolName},
	}
	mockAPI.EXPECT().IsDisaggregated().Return(true).AnyTimes()
	mockAPI.EXPECT().IsSANOptimized().Return(false).AnyTimes()
	mockAPI.EXPECT().SupportsFeature(ctx, api.BalancedPlacement).Return(true)
	mockAPI.EXPECT().VolumeCreateBalanced(ctx, volume).Return("", nil)
	_, err := createFlexvol(ctx, mockAPI, volume)
	assert.NoError(t, err)
}

func TestCreateFlexvol_NonManagedPool_Disaggregated(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()
	ctx := context.Background()
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)
	volume := api.Volume{
		Name:       "testVol",
		Aggregates: []string{"aggr1"},
	}
	mockAPI.EXPECT().IsDisaggregated().Return(true).AnyTimes()
	mockAPI.EXPECT().IsSANOptimized().Return(false).AnyTimes()
	mockAPI.EXPECT().SupportsFeature(ctx, api.BalancedPlacement).Return(false)
	mockAPI.EXPECT().VolumeCreate(ctx, gomock.Any()).Return("", nil)
	_, err := createFlexvol(ctx, mockAPI, volume)
	assert.NoError(t, err)
}

func TestDestroyFlexvol_ByUUID_Success(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()
	ctx := context.Background()
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)
	volConfig := &storage.VolumeConfig{InternalName: "vol1", BackendVolumeID: "uuid-1"}

	mockAPI.EXPECT().VolumeDestroyByUUID(ctx, "uuid-1", "vol1", true, false).Return(nil)
	err := destroyFlexvol(ctx, mockAPI, volConfig, true, false)
	assert.NoError(t, err)
}

func TestDestroyFlexvol_ByUUID_NotFoundIsSuccess(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()
	ctx := context.Background()
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)
	volConfig := &storage.VolumeConfig{InternalName: "vol1", BackendVolumeID: "uuid-1"}

	// A volume already gone is not an error; delete-by-UUID is idempotent.
	mockAPI.EXPECT().VolumeDestroyByUUID(ctx, "uuid-1", "vol1", true, false).
		Return(errors.NotFoundError("gone"))
	err := destroyFlexvol(ctx, mockAPI, volConfig, true, false)
	assert.NoError(t, err)
}

func TestDestroyFlexvol_ByUUID_UnsupportedFallsBackToName(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()
	ctx := context.Background()
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)
	volConfig := &storage.VolumeConfig{InternalName: "vol1", BackendVolumeID: "uuid-stale"}

	// UnsupportedError (e.g. ZAPI) means delete-by-UUID is unavailable; fall back to name.
	mockAPI.EXPECT().VolumeDestroyByUUID(ctx, "uuid-stale", "vol1", true, false).
		Return(errors.UnsupportedError("ZAPI does not support delete by volume UUID"))
	mockAPI.EXPECT().VolumeDestroy(ctx, "vol1", true, false).Return(nil)
	err := destroyFlexvol(ctx, mockAPI, volConfig, true, false)
	assert.NoError(t, err)
}

func TestDestroyFlexvol_ByUUID_Error(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()
	ctx := context.Background()
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)
	volConfig := &storage.VolumeConfig{InternalName: "vol1", BackendVolumeID: "uuid-1"}

	// A non-NotFound, non-Unsupported error is propagated without falling back to name.
	mockAPI.EXPECT().VolumeDestroyByUUID(ctx, "uuid-1", "vol1", true, false).
		Return(fmt.Errorf("volume busy"))
	err := destroyFlexvol(ctx, mockAPI, volConfig, true, false)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "volume busy")
}

func TestDestroyFlexvol_NoUUID_DeletesByName(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()
	ctx := context.Background()
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)
	volConfig := &storage.VolumeConfig{InternalName: "vol1"}

	// With no recorded UUID the delete goes straight to the name-based path.
	mockAPI.EXPECT().VolumeDestroy(ctx, "vol1", true, false).Return(nil)
	err := destroyFlexvol(ctx, mockAPI, volConfig, true, false)
	assert.NoError(t, err)
}

func TestDestroyFlexvol_NoUUID_NameNotFoundIsSuccess(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()
	ctx := context.Background()
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)
	volConfig := &storage.VolumeConfig{InternalName: "vol1"}

	mockAPI.EXPECT().VolumeDestroy(ctx, "vol1", true, false).Return(errors.NotFoundError("gone"))
	err := destroyFlexvol(ctx, mockAPI, volConfig, true, false)
	assert.NoError(t, err)
}

func TestSVMChanged(t *testing.T) {
	newAPIWithUUID := func(t *testing.T, svmUUID string) api.OntapAPI {
		mockAPI := mockapi.NewMockOntapAPI(gomock.NewController(t))
		mockAPI.EXPECT().GetSVMUUID().AnyTimes().Return(svmUUID)
		return mockAPI
	}

	tests := map[string]struct {
		svmNew, svmOrig   string
		uuidNew, uuidOrig string
		nilNewAPI         bool
		nilOrigAPI        bool
		expected          bool
	}{
		"SVM renamed": {
			svmNew:     "svm2",
			svmOrig:    "svm1",
			nilNewAPI:  true,
			nilOrigAPI: true,
			expected:   true,
		},
		"SVM renamed, same UUID": {
			svmNew:   "svm2",
			svmOrig:  "svm1",
			uuidNew:  "svm-uuid-1",
			uuidOrig: "svm-uuid-1",
			expected: true,
		},
		"nothing changed": {
			svmNew:   "svm1",
			svmOrig:  "svm1",
			uuidNew:  "svm-uuid-1",
			uuidOrig: "svm-uuid-1",
			expected: false,
		},
		"SVM-DR failover, same name different UUID": {
			svmNew:   "svm1",
			svmOrig:  "svm1",
			uuidNew:  "svm-uuid-2",
			uuidOrig: "svm-uuid-1",
			expected: true,
		},
		"same name, new UUID unknown": {
			svmNew:   "svm1",
			svmOrig:  "svm1",
			uuidNew:  "",
			uuidOrig: "svm-uuid-1",
			expected: false,
		},
		"same name, original UUID unknown": {
			svmNew:   "svm1",
			svmOrig:  "svm1",
			uuidNew:  "svm-uuid-1",
			uuidOrig: "",
			expected: false,
		},
		"same name, both UUIDs unknown": {
			svmNew:   "svm1",
			svmOrig:  "svm1",
			uuidNew:  "",
			uuidOrig: "",
			expected: false,
		},
		"same name, no new API client": {
			svmNew:    "svm1",
			svmOrig:   "svm1",
			uuidOrig:  "svm-uuid-1",
			nilNewAPI: true,
			expected:  false,
		},
		"same name, no original API client": {
			svmNew:     "svm1",
			svmOrig:    "svm1",
			uuidNew:    "svm-uuid-1",
			nilOrigAPI: true,
			expected:   false,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			var apiNew, apiOrig api.OntapAPI
			if !test.nilNewAPI {
				apiNew = newAPIWithUUID(t, test.uuidNew)
			}
			if !test.nilOrigAPI {
				apiOrig = newAPIWithUUID(t, test.uuidOrig)
			}

			assert.Equal(t, test.expected, svmChanged(test.svmNew, test.svmOrig, apiNew, apiOrig))
		})
	}
}

func upDataLIFs(addresses ...string) api.DataLIFs {
	dataLIFs := make(api.DataLIFs, 0, len(addresses))
	for _, address := range addresses {
		dataLIFs = append(dataLIFs, api.DataLIF{Address: address, State: api.DataLIFStateUp})
	}
	return dataLIFs
}

// cloneSplitDelayUpdateTests drive each driver's GetUpdateType_CloneSplitDelayChange test.
var cloneSplitDelayUpdateTests = []struct {
	name      string
	origDelay string
	newDelay  string
	expected  []uint32
}{
	{name: "Changed", origDelay: "86400", newDelay: "60", expected: []uint32{storage.CloneSplitDelayChange}},
	{name: "Unchanged", origDelay: "60", newDelay: "60"},
	{name: "Empty is the default", origDelay: "", newDelay: "86400"},
}

func TestReconcileExistingFlexvol(t *testing.T) {
	desired := func() api.Volume {
		return api.Volume{
			Name:            "vol1",
			Comment:         "label",
			Encrypt:         new(false),
			ExportPolicy:    "default",
			SecurityStyle:   "unix",
			Size:            "1000000000",
			SnapshotPolicy:  "none",
			SpaceReserve:    "none",
			TieringPolicy:   "none",
			UnixPermissions: "0777",
		}
	}

	tests := []struct {
		name          string
		existing      func() *api.Volume
		desired       func() api.Volume
		mocks         func(mockAPI *mockapi.MockOntapAPI)
		wantErr       assert.ErrorAssertionFunc
		assertMessage string
	}{
		{
			name: "MatchingFlexvol",
			existing: func() *api.Volume {
				existing := desired()
				return &existing
			},
			desired:       desired,
			mocks:         func(*mockapi.MockOntapAPI) {},
			wantErr:       assert.NoError,
			assertMessage: "A Flexvol that already matches the request needs no repair",
		},
		{
			name: "EncryptionMismatch",
			existing: func() *api.Volume {
				existing := desired()
				existing.Encrypt = new(true)
				return &existing
			},
			desired:       desired,
			mocks:         func(*mockapi.MockOntapAPI) {},
			wantErr:       assert.Error,
			assertMessage: "Encryption is fixed at create time, so the Flexvol cannot be reused",
		},
		{
			name: "EncryptionNotRequested",
			existing: func() *api.Volume {
				existing := desired()
				existing.Encrypt = new(true)
				return &existing
			},
			desired: func() api.Volume {
				want := desired()
				want.Encrypt = nil
				return want
			},
			mocks:         func(*mockapi.MockOntapAPI) {},
			wantErr:       assert.NoError,
			assertMessage: "A request that does not ask for encryption takes whatever ONTAP chose",
		},
		{
			name: "SecurityStyleMismatch",
			existing: func() *api.Volume {
				existing := desired()
				existing.SecurityStyle = "ntfs"
				return &existing
			},
			desired:       desired,
			mocks:         func(*mockapi.MockOntapAPI) {},
			wantErr:       assert.Error,
			assertMessage: "Security style is fixed at create time, so the Flexvol cannot be reused",
		},
		{
			name: "SecurityStyleNotReported",
			existing: func() *api.Volume {
				existing := desired()
				existing.SecurityStyle = ""
				return &existing
			},
			desired:       desired,
			mocks:         func(*mockapi.MockOntapAPI) {},
			wantErr:       assert.NoError,
			assertMessage: "A security style ONTAP does not report cannot be compared, so the Flexvol is kept",
		},
		{
			name: "DPVolumeLeftoverForANormalCreate",
			existing: func() *api.Volume {
				existing := desired()
				existing.DPVolume = true
				return &existing
			},
			desired:       desired,
			mocks:         func(*mockapi.MockOntapAPI) {},
			wantErr:       assert.Error,
			assertMessage: "A DP volume cannot hold a LUN or serve a normal create, so the Flexvol cannot be reused",
		},
		{
			name: "TieringPolicyMismatch",
			existing: func() *api.Volume {
				existing := desired()
				existing.TieringPolicy = "auto"
				return &existing
			},
			desired:       desired,
			mocks:         func(*mockapi.MockOntapAPI) {},
			wantErr:       assert.Error,
			assertMessage: "Tiering policy cannot be repaired, so the Flexvol cannot be reused",
		},
		{
			name: "TieringPolicySeparatorDiffers",
			existing: func() *api.Volume {
				existing := desired()
				existing.TieringPolicy = "snapshot_only"
				return &existing
			},
			desired: func() api.Volume {
				want := desired()
				want.TieringPolicy = "snapshot-only"
				return want
			},
			mocks:         func(*mockapi.MockOntapAPI) {},
			wantErr:       assert.NoError,
			assertMessage: "REST and ZAPI spell the same tiering policy differently, which is not a mismatch",
		},
		{
			name: "QosPolicyGroupIsApplied",
			existing: func() *api.Volume {
				existing := desired()
				return &existing
			},
			desired: func() api.Volume {
				want := desired()
				want.Qos = api.QosPolicyGroup{Name: "fast", Kind: api.QosPolicyGroupKind}
				return want
			},
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeSetQosPolicyGroupName(ctx, "vol1",
					api.QosPolicyGroup{Name: "fast", Kind: api.QosPolicyGroupKind}).Return(nil)
			},
			wantErr:       assert.NoError,
			assertMessage: "A QoS policy group the request asks for should be applied to the existing Flexvol",
		},
		{
			name: "AutosizePolicyIsApplied",
			existing: func() *api.Volume {
				existing := desired()
				existing.UUID = "vol1-uuid"
				return &existing
			},
			desired: func() api.Volume {
				want := desired()
				want.AutosizePolicy = &api.VolumeAutosizePolicy{
					Mode: api.VolumeAutosizeModeGrow, GrowThresholdPercent: 80, MaximumSizeBytes: 2000000000,
				}
				return want
			},
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeSetAutosizePolicy(ctx, "vol1", "vol1-uuid", api.VolumeAutosizePolicy{
					Mode: api.VolumeAutosizeModeGrow, GrowThresholdPercent: 80, MaximumSizeBytes: 2000000000,
				}).Return(nil)
			},
			wantErr:       assert.NoError,
			assertMessage: "A create ONTAP reported as busy never set the autosize policy, so the resume has to",
		},
		{
			name: "AutosizePolicyIsAppliedAfterGrowing",
			existing: func() *api.Volume {
				existing := desired()
				existing.UUID = "vol1-uuid"
				existing.Size = "500000000"
				return &existing
			},
			desired: func() api.Volume {
				want := desired()
				want.AutosizePolicy = &api.VolumeAutosizePolicy{Mode: api.VolumeAutosizeModeGrow, GrowThresholdPercent: 80}
				return want
			},
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				// The autosize maximum is derived from the requested size, so the policy follows the resize.
				gomock.InOrder(
					mockAPI.EXPECT().VolumeSetSize(ctx, "vol1", "1000000000").Return(nil),
					mockAPI.EXPECT().VolumeSetAutosizePolicy(ctx, "vol1", "vol1-uuid", gomock.Any()).Return(nil),
				)
			},
			wantErr:       assert.NoError,
			assertMessage: "The autosize policy should be written after the Flexvol has been grown",
		},
		{
			name: "AutosizePolicyFailure",
			existing: func() *api.Volume {
				existing := desired()
				existing.UUID = "vol1-uuid"
				return &existing
			},
			desired: func() api.Volume {
				want := desired()
				want.AutosizePolicy = &api.VolumeAutosizePolicy{Mode: api.VolumeAutosizeModeGrow, GrowThresholdPercent: 80}
				return want
			},
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeSetAutosizePolicy(ctx, "vol1", "vol1-uuid", gomock.Any()).
					Return(errors.New("autosize rejected"))
			},
			wantErr:       assert.Error,
			assertMessage: "A Flexvol whose autosize policy cannot be set is unusable like any other failed repair",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			mockAPI := mockapi.NewMockOntapAPI(gomock.NewController(t))
			test.mocks(mockAPI)

			err := reconcileExistingFlexvol(ctx, mockAPI, test.existing(), test.desired(), nil)

			test.wantErr(t, err, test.assertMessage)
		})
	}
}

func TestRoundUpToMultiple(t *testing.T) {
	tests := []struct {
		size, unit, want uint64
	}{
		{size: 0, unit: 512, want: 0},
		{size: 1000000000, unit: 512, want: 1000000000},
		{size: 1073741825, unit: 512, want: 1073742336},
		{size: 5368709121, unit: 512, want: 5368709632},
		{size: 2147484648, unit: 512, want: 2147484672},
		{size: 1000000000, unit: 4096, want: 1000001536},
		{size: 1073741825, unit: 4096, want: 1073745920},
		{size: 1073741824, unit: 4096, want: 1073741824},
		{size: 1000000001, unit: 0, want: 1000000001},
	}

	for _, test := range tests {
		assert.Equal(t, test.want, roundUpToMultiple(test.size, test.unit), "size %d unit %d", test.size, test.unit)
	}
}

func TestCheckCreateOnlyAttributes_Aggregates(t *testing.T) {
	existing := func() *api.Volume {
		return &api.Volume{Name: "vol1", Aggregates: []string{"aggr1"}}
	}
	desired := api.Volume{Name: "vol1"}

	tests := []struct {
		name              string
		allowedAggregates []string
		wantErr           bool
	}{
		{name: "NoRestriction", allowedAggregates: nil, wantErr: false},
		{name: "AggregateAllowed", allowedAggregates: []string{"aggr1", "aggr2"}, wantErr: false},
		{name: "AggregateNotAllowed", allowedAggregates: []string{"aggr2"}, wantErr: true},
		// Balanced placement stands in for the aggregates with a placeholder name that no volume reports.
		{name: "BalancedPlacement", allowedAggregates: []string{managedStoragePoolName}, wantErr: false},
		{name: "BalancedPlacementAmongOthers", allowedAggregates: []string{"aggr2", managedStoragePoolName}, wantErr: false},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := checkCreateOnlyAttributes(existing(), desired, test.allowedAggregates)

			if test.wantErr {
				assert.ErrorContains(t, err, "aggr1")
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestReconcileExistingLun(t *testing.T) {
	desired := func() api.Lun {
		return api.Lun{
			Name:           "/vol/vol1/lun0",
			Size:           "1000000000",
			OsType:         "linux",
			SpaceAllocated: new(false),
		}
	}

	tests := []struct {
		name          string
		existing      func() *api.Lun
		desired       func() api.Lun
		mocks         func(mockAPI *mockapi.MockOntapAPI)
		wantErr       assert.ErrorAssertionFunc
		assertMessage string
	}{
		{
			name: "MatchingLun",
			existing: func() *api.Lun {
				existing := desired()
				return &existing
			},
			desired:       desired,
			mocks:         func(*mockapi.MockOntapAPI) {},
			wantErr:       assert.NoError,
			assertMessage: "A LUN that already matches the request needs no repair",
		},
		{
			name: "OsTypeMismatch",
			existing: func() *api.Lun {
				existing := desired()
				existing.OsType = "windows"
				return &existing
			},
			desired:       desired,
			mocks:         func(*mockapi.MockOntapAPI) {},
			wantErr:       assert.Error,
			assertMessage: "OS type is fixed at create time, so the LUN cannot be reused",
		},
		{
			name: "SpaceReservationMismatch",
			existing: func() *api.Lun {
				existing := desired()
				existing.SpaceReserved = new(true)
				return &existing
			},
			desired: func() api.Lun {
				want := desired()
				want.SpaceReserved = new(false)
				return want
			},
			mocks:         func(*mockapi.MockOntapAPI) {},
			wantErr:       assert.Error,
			assertMessage: "Space reservation is fixed at create time, so the LUN cannot be reused",
		},
		{
			name: "SpaceReservationNotReported",
			existing: func() *api.Lun {
				existing := desired()
				existing.SpaceReserved = nil
				return &existing
			},
			desired: func() api.Lun {
				want := desired()
				want.SpaceReserved = new(false)
				return want
			},
			mocks:         func(*mockapi.MockOntapAPI) {},
			wantErr:       assert.NoError,
			assertMessage: "A space reservation REST does not report cannot be compared, so the LUN is kept",
		},
		{
			name: "SpaceAllocationMismatch",
			existing: func() *api.Lun {
				existing := desired()
				existing.SpaceAllocated = new(true)
				return &existing
			},
			desired:       desired,
			mocks:         func(*mockapi.MockOntapAPI) {},
			wantErr:       assert.Error,
			assertMessage: "Space allocation is fixed at create time, so the LUN cannot be reused",
		},
		{
			name: "QosPolicyGroupIsApplied",
			existing: func() *api.Lun {
				existing := desired()
				return &existing
			},
			desired: func() api.Lun {
				want := desired()
				want.Qos = api.QosPolicyGroup{Name: "fast", Kind: api.QosPolicyGroupKind}
				return want
			},
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().LunSetQosPolicyGroup(ctx, "/vol/vol1/lun0",
					api.QosPolicyGroup{Name: "fast", Kind: api.QosPolicyGroupKind}).Return(nil)
			},
			wantErr:       assert.NoError,
			assertMessage: "A QoS policy group the request asks for should be applied to the existing LUN",
		},
		{
			name: "UnparseableSize",
			existing: func() *api.Lun {
				existing := desired()
				existing.Size = "not-a-number"
				return &existing
			},
			desired:       desired,
			mocks:         func(*mockapi.MockOntapAPI) {},
			wantErr:       assert.Error,
			assertMessage: "A size ONTAP reports that cannot be parsed is an error, not a reason to destroy",
		},
		{
			// Observed on ONTAP 9.16.1 over both REST and ZAPI: a LUN created at 1073741825 bytes reports 1073742336.
			name: "RoundedUpToWholeSector",
			existing: func() *api.Lun {
				existing := desired()
				existing.Size = "1073742336"
				return &existing
			},
			desired: func() api.Lun {
				want := desired()
				want.Size = "1073741825"
				return want
			},
			mocks:         func(*mockapi.MockOntapAPI) {},
			wantErr:       assert.NoError,
			assertMessage: "A LUN ONTAP rounded up to a whole sector is the LUN this request created, so it is kept",
		},
		{
			name: "LargerThanRoundedRequest",
			existing: func() *api.Lun {
				existing := desired()
				existing.Size = "1073742848"
				return &existing
			},
			desired: func() api.Lun {
				want := desired()
				want.Size = "1073741825"
				return want
			},
			mocks:         func(*mockapi.MockOntapAPI) {},
			wantErr:       assert.Error,
			assertMessage: "A LUN a whole sector larger than the rounded request belongs to another request",
		},
		{
			name: "SmallerThanRequestIsGrown",
			existing: func() *api.Lun {
				existing := desired()
				existing.Size = "1073741824"
				return &existing
			},
			desired: func() api.Lun {
				want := desired()
				want.Size = "1073741825"
				return want
			},
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().LunSetSize(ctx, "/vol/vol1/lun0", "1073741825").Return(uint64(1073742336), nil)
			},
			wantErr:       assert.NoError,
			assertMessage: "A LUN smaller than the request is grown to it",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			mockAPI := mockapi.NewMockOntapAPI(gomock.NewController(t))
			test.mocks(mockAPI)

			err := reconcileExistingLun(ctx, mockAPI, test.existing(), test.desired())

			test.wantErr(t, err, test.assertMessage)
		})
	}
}

func TestReconcileExistingNamespace(t *testing.T) {
	desired := api.NVMeNamespace{
		Name:      "/vol/vol1/namespace0",
		Size:      "1000000000",
		OsType:    "linux",
		BlockSize: 4096,
	}

	tests := []struct {
		name          string
		existing      api.NVMeNamespace
		mocks         func(mockAPI *mockapi.MockOntapAPI)
		wantErr       assert.ErrorAssertionFunc
		assertMessage string
	}{
		{
			name:          "MatchingNamespace",
			existing:      desired,
			mocks:         func(*mockapi.MockOntapAPI) {},
			wantErr:       assert.NoError,
			assertMessage: "A namespace that already matches the request needs no repair",
		},
		{
			name:          "OsTypeMismatch",
			existing:      api.NVMeNamespace{UUID: "uuid1", Size: "1000000000", OsType: "windows", BlockSize: 4096},
			mocks:         func(*mockapi.MockOntapAPI) {},
			wantErr:       assert.Error,
			assertMessage: "OS type is fixed at create time, so the namespace cannot be reused",
		},
		{
			name:          "BlockSizeMismatch",
			existing:      api.NVMeNamespace{UUID: "uuid1", Size: "1000000000", OsType: "linux", BlockSize: 512},
			mocks:         func(*mockapi.MockOntapAPI) {},
			wantErr:       assert.Error,
			assertMessage: "Block size is fixed at create time, so the namespace cannot be reused",
		},
		{
			name:          "Oversized",
			existing:      api.NVMeNamespace{UUID: "uuid1", Size: "2000000000", OsType: "linux", BlockSize: 4096},
			mocks:         func(*mockapi.MockOntapAPI) {},
			wantErr:       assert.Error,
			assertMessage: "A namespace ONTAP cannot shrink has to be destroyed",
		},
		{
			// Observed on ONTAP 9.16.1 over REST: a namespace created at 1000000000 bytes reports 1000001536.
			name:          "RoundedUpToWholeBlock",
			existing:      api.NVMeNamespace{UUID: "uuid1", Size: "1000001536", OsType: "linux", BlockSize: 4096},
			mocks:         func(*mockapi.MockOntapAPI) {},
			wantErr:       assert.NoError,
			assertMessage: "A namespace ONTAP rounded up to a whole block is the one this request created, so it is kept",
		},
		{
			name:          "LargerThanRoundedRequest",
			existing:      api.NVMeNamespace{UUID: "uuid1", Size: "1000005632", OsType: "linux", BlockSize: 4096},
			mocks:         func(*mockapi.MockOntapAPI) {},
			wantErr:       assert.Error,
			assertMessage: "A namespace a whole block larger than the rounded request belongs to another request",
		},
		{
			name:     "Undersized",
			existing: api.NVMeNamespace{UUID: "uuid1", Size: "500000000", OsType: "linux", BlockSize: 4096},
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().NVMeNamespaceSetSize(ctx, "uuid1", int64(1000000000)).Return(nil)
			},
			wantErr:       assert.NoError,
			assertMessage: "An undersized namespace should be grown, not destroyed",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			mockAPI := mockapi.NewMockOntapAPI(gomock.NewController(t))
			test.mocks(mockAPI)

			existing := test.existing
			err := reconcileExistingNamespace(ctx, mockAPI, &existing, desired)

			test.wantErr(t, err, test.assertMessage)
		})
	}
}

func TestDestroyUnusableVolume_DestroysTheVolume(t *testing.T) {
	mockAPI := mockapi.NewMockOntapAPI(gomock.NewController(t))

	// A successful destroy means the volume is gone; no existence check follows it.
	mockAPI.EXPECT().VolumeDestroy(gomock.Any(), "vol1", true, false).Return(nil)

	err := destroyUnusableVolume(ctx, mockAPI, "vol1", "", "snapshot policy differs")

	assert.NoError(t, err, "a destroyed volume should report completed cleanup")
}

func TestDestroyUnusableVolume_DestroyFails(t *testing.T) {
	mockAPI := mockapi.NewMockOntapAPI(gomock.NewController(t))

	// A destroy ONTAP refused is not a wait, so no existence check may follow it.
	mockAPI.EXPECT().VolumeDestroy(gomock.Any(), "vol1", true, false).Return(errors.New("destroy failed"))

	err := destroyUnusableVolume(ctx, mockAPI, "vol1", "", "snapshot policy differs")

	assert.ErrorContains(t, err, "could not destroy unusable volume vol1")
	assert.False(t, errors.IsVolumeCreatingError(err), "a failed destroy is not a create in progress")
	assert.True(t, errors.IsVolumeDeletingError(err),
		"a failed destroy does not prove the volume is gone, so the cleanup must stay retryable, got %v", err)
}

func TestDestroyUnusableFlexgroup_DestroyFailsStaysRetryable(t *testing.T) {
	mockAPI := mockapi.NewMockOntapAPI(gomock.NewController(t))
	mockAPI.EXPECT().FlexgroupDestroy(gomock.Any(), "fg1", true, false).Return(errors.New("destroy failed"))

	err := destroyUnusableFlexgroupForRetry(ctx, mockAPI, "fg1", "snapshot policy differs")

	assert.ErrorContains(t, err, "could not destroy unusable FlexGroup fg1")
	assert.True(t, errors.IsVolumeDeletingError(err),
		"a failed destroy does not prove the FlexGroup is gone, so the cleanup must stay retryable, got %v", err)
}

func TestReconcileExistingVolumeForCreate_FailedLeftoverDestroyKeepsTheCreateOnThisPool(t *testing.T) {
	mockAPI := mockapi.NewMockOntapAPI(gomock.NewController(t))
	desired := api.Volume{Name: "vol1", Size: "1000", SnapshotReserve: -1, SnapshotPolicy: "fast"}
	existing := api.Volume{Name: "vol1", Size: "1000", SnapshotReserve: 0, SnapshotPolicy: "none", UUID: "uuid-1"}

	mockAPI.EXPECT().VolumeWaitForStates(ctx, "vol1", []string{"online"}, []string{"error"}, gomock.Any()).
		Return("online", nil)
	mockAPI.EXPECT().VolumeInfo(ctx, "vol1").Return(&existing, nil)
	mockAPI.EXPECT().VolumeDestroyByUUID(gomock.Any(), "uuid-1", "vol1", true, false).
		Return(errors.New("permission denied"))

	// The leftover does not match the request and cannot be destroyed, so it may still be there: the error
	// must keep the create's transaction rather than let a retry move to another pool and orphan it.
	volConfig := &storage.VolumeConfig{InternalName: "vol1"}
	err := reconcileExistingVolumeForCreate(ctx, mockAPI, volConfig, desired, nil)

	assert.True(t, errors.IsVolumeDeletingError(err), "expected VolumeDeletingError, got %v", err)
	assert.ErrorContains(t, err, "permission denied")
}

func TestDestroyUnusableVolume_DestroyRemainsBusy(t *testing.T) {
	mockAPI := mockapi.NewMockOntapAPI(gomock.NewController(t))
	mockAPI.EXPECT().VolumeDestroy(gomock.Any(), "vol1", true, false).
		Return(errors.New("API State: failure, Message: Volume busy., Code: 524486"))

	err := destroyUnusableVolume(ctx, mockAPI, "vol1", "", "snapshot policy differs")

	assert.True(t, errors.IsVolumeDeletingError(err), "a busy destroy must remain retryable, got %v", err)
}

func TestDestroyUnusableFlexgroup_DestroysTheFlexgroup(t *testing.T) {
	mockAPI := mockapi.NewMockOntapAPI(gomock.NewController(t))
	mockAPI.EXPECT().FlexgroupDestroy(gomock.Any(), "fg1", true, false).Return(nil)

	err := destroyUnusableFlexgroupForRetry(ctx, mockAPI, "fg1", "snapshot policy differs")

	assert.True(t, errors.IsVolumeCreatingError(err),
		"a destroyed FlexGroup should ask for a clean retry of the create, got %v", err)
}

func TestDestroyUnusableFlexgroup_DestroyRemainsBusy(t *testing.T) {
	mockAPI := mockapi.NewMockOntapAPI(gomock.NewController(t))
	mockAPI.EXPECT().FlexgroupDestroy(gomock.Any(), "fg1", true, false).
		Return(errors.New("API State: failure, Message: Volume busy., Code: 524486"))

	err := destroyUnusableFlexgroupForRetry(ctx, mockAPI, "fg1", "snapshot policy differs")

	assert.True(t, errors.IsVolumeDeletingError(err), "a busy destroy must remain retryable, got %v", err)
}

func TestDestroyUnusable_RunsUnderTheDeleteBudget(t *testing.T) {
	assert.Equal(t, 500*time.Millisecond, api.VolumeDeleteTimeout(),
		"the budget must be the delete timeout configured by TestMain")

	assertBudget := func(t *testing.T, destroyCtx context.Context) {
		deadline, hasDeadline := destroyCtx.Deadline()
		if assert.True(t, hasDeadline, "the destroy must be bounded") {
			assert.LessOrEqual(t, time.Until(deadline), api.VolumeDeleteTimeout())
		}
	}

	t.Run("Flexvol", func(t *testing.T) {
		mockAPI := mockapi.NewMockOntapAPI(gomock.NewController(t))
		mockAPI.EXPECT().VolumeDestroy(gomock.Any(), "vol1", true, false).
			DoAndReturn(func(callCtx context.Context, _ string, _, _ bool) error {
				assertBudget(t, callCtx)
				return nil
			})
		assert.NoError(t, destroyUnusableVolume(ctx, mockAPI, "vol1", "", "snapshot policy differs"))
	})

	t.Run("FlexGroup", func(t *testing.T) {
		mockAPI := mockapi.NewMockOntapAPI(gomock.NewController(t))
		mockAPI.EXPECT().FlexgroupDestroy(gomock.Any(), "fg1", true, false).
			DoAndReturn(func(callCtx context.Context, _ string, _, _ bool) error {
				assertBudget(t, callCtx)
				return nil
			})
		assert.True(t, errors.IsVolumeCreatingError(
			destroyUnusableFlexgroupForRetry(ctx, mockAPI, "fg1", "snapshot policy differs")))
	})
}

func TestReconcileExistingFlexgroupForCreate_RepairsMutableAttributes(t *testing.T) {
	mockAPI := mockapi.NewMockOntapAPI(gomock.NewController(t))
	desired := api.Volume{
		Name:            "fg1",
		Aggregates:      []string{"aggr1"},
		Size:            "2000000000",
		SpaceReserve:    "none",
		SnapshotPolicy:  "none",
		SnapshotReserve: 0,
		ExportPolicy:    "desired-policy",
		UnixPermissions: "0770",
		Comment:         "desired-comment",
		Qos:             api.QosPolicyGroup{Name: "desired-qos"},
	}
	existing := desired
	existing.State = "online"
	existing.Size = "1000000000"
	existing.ExportPolicy = "other-policy"
	existing.UnixPermissions = "0755"
	existing.Comment = "other-comment"
	existing.Qos = api.QosPolicyGroup{Name: "other-qos"}

	// The FlexGroup is read once, by the state wait, because the FlexVol state wait cannot see a FlexGroup.
	gomock.InOrder(
		mockAPI.EXPECT().FlexgroupInfo(ctx, "fg1").Return(&existing, nil),
		mockAPI.EXPECT().FlexgroupSetSize(ctx, "fg1", desired.Size).Return(nil),
		mockAPI.EXPECT().FlexgroupModifyExportPolicy(ctx, "fg1", desired.ExportPolicy).Return(nil),
		mockAPI.EXPECT().FlexgroupModifyUnixPermissions(ctx, "fg1", "fg1", desired.UnixPermissions).Return(nil),
		mockAPI.EXPECT().FlexgroupSetComment(ctx, "fg1", "fg1", desired.Comment).Return(nil),
		mockAPI.EXPECT().FlexgroupSetQosPolicyGroupName(ctx, "fg1", desired.Qos).Return(nil),
	)

	assert.NoError(t, reconcileExistingFlexgroupForCreate(ctx, mockAPI, desired))
}

func TestReconcileExistingVolumeForCreate_VolumeInfoFails(t *testing.T) {
	desired := api.Volume{
		Name:            "vol1",
		Size:            "1000000000",
		SnapshotPolicy:  "none",
		SnapshotReserve: 0,
		SpaceReserve:    "none",
	}

	tests := []struct {
		name             string
		mocks            func(mockAPI *mockapi.MockOntapAPI)
		wantCreatingErr  bool
		wantErrSubstring string
		assertMessage    string
	}{
		{
			name: "VolumeDeletedUnderneathTheRequest",
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeExists(ctx, "vol1").Return(false, nil)
			},
			wantCreatingErr: true,
			assertMessage:   "a volume that has gone away is a create waiting to be retried",
		},
		{
			name: "VolumeStillPresent",
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeExists(ctx, "vol1").Return(true, nil)
			},
			wantCreatingErr:  true,
			wantErrSubstring: "could not read existing volume vol1",
			assertMessage:    "an unreadable volume that is still there stays pinned for the retry",
		},
		{
			name: "ExistenceCheckAlsoFails",
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeExists(ctx, "vol1").Return(false, errors.New("API connection error"))
			},
			wantCreatingErr:  true,
			wantErrSubstring: "could not read existing volume vol1",
			assertMessage:    "an existence check that failed proves nothing, so the volume stays pinned for the retry",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			mockAPI := mockapi.NewMockOntapAPI(gomock.NewController(t))
			mockAPI.EXPECT().VolumeWaitForStates(ctx, "vol1", []string{"online"}, []string{"error"},
				gomock.Any()).Return("online", nil)
			mockAPI.EXPECT().VolumeInfo(ctx, "vol1").Return(nil, api.VolumeReadError("could not find volume"))
			test.mocks(mockAPI)

			err := reconcileExistingVolumeForCreate(ctx, mockAPI, &storage.VolumeConfig{}, desired, []string{"aggr1"})

			assert.Error(t, err, test.assertMessage)
			assert.Equal(t, test.wantCreatingErr, errors.IsVolumeCreatingError(err), test.assertMessage)
			if test.wantErrSubstring != "" {
				assert.ErrorContains(t, err, test.wantErrSubstring, test.assertMessage)
			}
		})
	}
}

func TestReconcileExistingVolumeForCreate_RecordsUUIDAndRejectsSecurityStyleMismatch(t *testing.T) {
	ctx := context.Background()
	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)

	desired := api.Volume{Name: "vol1", Size: "1000", SnapshotReserve: -1, SecurityStyle: "unix"}
	existing := api.Volume{Name: "vol1", Size: "1000", SnapshotReserve: 0, SecurityStyle: "unix", UUID: "uuid-1"}
	newVolConfig := func() *storage.VolumeConfig { return &storage.VolumeConfig{InternalName: "vol1"} }

	mockAPI.EXPECT().VolumeWaitForStates(ctx, "vol1", []string{"online"}, []string{"error"}, gomock.Any()).
		Return("online", nil).Times(2)
	mockAPI.EXPECT().VolumeInfo(ctx, "vol1").Return(&existing, nil).Times(2)
	mockAPI.EXPECT().VolumeSetComment(gomock.Any(), "vol1", "vol1", gomock.Any(), gomock.Any()).Return(nil).AnyTimes()

	volConfig := newVolConfig()
	assert.NoError(t, reconcileExistingVolumeForCreate(ctx, mockAPI, volConfig, desired, nil))
	assert.Equal(t, "uuid-1", volConfig.BackendVolumeID)

	desired.SecurityStyle = "ntfs"
	// The leftover is destroyed by the UUID ONTAP just reported for it.
	mockAPI.EXPECT().VolumeDestroyByUUID(gomock.Any(), "uuid-1", "vol1", true, false).Return(nil)
	volConfig = newVolConfig()
	err := reconcileExistingVolumeForCreate(ctx, mockAPI, volConfig, desired, nil)
	assert.True(t, errors.IsVolumeCreatingError(err), "a security style mismatch should destroy the leftover, got %v", err)
	assert.Empty(t, volConfig.BackendVolumeID)
}

func TestReconcileExistingVolumeForCreate_ErrorStateLeftoverIsDestroyedByItsLiveUUID(t *testing.T) {
	desired := api.Volume{Name: "vol1", Size: "1000", SnapshotReserve: -1}
	terminal := api.TerminalState(errors.New("volume is in abort state"))

	tests := []struct {
		name         string
		info         func(mockAPI *mockapi.MockOntapAPI)
		wantDestroy  string
		recordedUUID string
	}{
		{
			name: "LiveUUIDReplacesAStaleRecordedOne",
			info: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeInfo(ctx, "vol1").Return(&api.Volume{Name: "vol1", UUID: "current-uuid"}, nil)
			},
			wantDestroy:  "current-uuid",
			recordedUUID: "stale-uuid",
		},
		{
			name: "RecordedUUIDIsUsedWhenTheVolumeCannotBeRead",
			info: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeInfo(ctx, "vol1").Return(nil, api.VolumeReadError("could not read"))
			},
			wantDestroy:  "recorded-uuid",
			recordedUUID: "recorded-uuid",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			mockAPI := mockapi.NewMockOntapAPI(gomock.NewController(t))
			mockAPI.EXPECT().VolumeWaitForStates(ctx, "vol1", []string{"online"}, []string{"error"}, gomock.Any()).
				Return("error", terminal)
			test.info(mockAPI)
			// A destroy by the stale UUID would report NotFound as success and leave this volume behind.
			mockAPI.EXPECT().VolumeDestroyByUUID(gomock.Any(), test.wantDestroy, "vol1", true, false).Return(nil)

			volConfig := &storage.VolumeConfig{InternalName: "vol1", BackendVolumeID: test.recordedUUID}
			err := reconcileExistingVolumeForCreate(ctx, mockAPI, volConfig, desired, nil)

			assert.True(t, errors.IsVolumeCreatingError(err), "expected a clean retry, got %v", err)
			assert.Empty(t, volConfig.BackendVolumeID)
		})
	}
}

func TestReconcileExistingVolumeForCreate_RefreshesStaleRecordedUUID(t *testing.T) {
	mockAPI := mockapi.NewMockOntapAPI(gomock.NewController(t))
	desired := api.Volume{Name: "vol1", Size: "1000", SnapshotReserve: -1}
	existing := api.Volume{Name: "vol1", Size: "1000", SnapshotReserve: 0, UUID: "current-uuid"}

	mockAPI.EXPECT().VolumeWaitForStates(ctx, "vol1", []string{"online"}, []string{"error"}, gomock.Any()).
		Return("online", nil)
	mockAPI.EXPECT().VolumeInfo(ctx, "vol1").Return(&existing, nil)
	mockAPI.EXPECT().VolumeSetComment(gomock.Any(), "vol1", "vol1", gomock.Any(), gomock.Any()).Return(nil).AnyTimes()

	// The persisted retry carries the UUID of a volume that was since recreated under the same name. The live
	// UUID replaces it, so a later destroy does not target the old object and report success on NotFound.
	volConfig := &storage.VolumeConfig{InternalName: "vol1", BackendVolumeID: "stale-uuid"}
	assert.NoError(t, reconcileExistingVolumeForCreate(ctx, mockAPI, volConfig, desired, nil))

	assert.Equal(t, "current-uuid", volConfig.BackendVolumeID)
}

func TestDestroyUnusableVolume_DestroysByUUIDWhenKnown(t *testing.T) {
	mockAPI := mockapi.NewMockOntapAPI(gomock.NewController(t))

	// Destroying by UUID addresses the exact volume, so a lagging REST name index cannot misdirect it.
	gomock.InOrder(
		mockAPI.EXPECT().VolumeDestroyByUUID(gomock.Any(), "uuid-1", "vol1", true, false).Return(nil),
	)

	err := destroyUnusableVolume(ctx, mockAPI, "vol1", "uuid-1", "snapshot policy differs")

	assert.NoError(t, err)
}

func TestDestroyUnusableVolume_FallsBackToNameWhenUUIDUnsupported(t *testing.T) {
	mockAPI := mockapi.NewMockOntapAPI(gomock.NewController(t))

	gomock.InOrder(
		mockAPI.EXPECT().VolumeDestroyByUUID(gomock.Any(), "uuid-1", "vol1", true, false).
			Return(errors.UnsupportedError("not supported")),
		mockAPI.EXPECT().VolumeDestroy(gomock.Any(), "vol1", true, false).Return(nil),
	)

	err := destroyUnusableVolume(ctx, mockAPI, "vol1", "uuid-1", "snapshot policy differs")

	assert.NoError(t, err)
}

func TestDestroyUnusableVolume_UUIDNotFoundCountsAsGone(t *testing.T) {
	mockAPI := mockapi.NewMockOntapAPI(gomock.NewController(t))

	// A UUID that no longer exists is already gone; it must not fall back to a name that could resolve to a
	// different volume.
	gomock.InOrder(
		mockAPI.EXPECT().VolumeDestroyByUUID(gomock.Any(), "uuid-1", "vol1", true, false).
			Return(errors.NotFoundError("gone")),
	)

	err := destroyUnusableVolume(ctx, mockAPI, "vol1", "uuid-1", "snapshot policy differs")

	assert.NoError(t, err)
}

func TestDestroyUnusableVolumeForRetry_DropsDestroyedVolumeID(t *testing.T) {
	mockAPI := mockapi.NewMockOntapAPI(gomock.NewController(t))
	volConfig := &storage.VolumeConfig{InternalName: "vol1", BackendVolumeID: "uuid-1"}

	mockAPI.EXPECT().VolumeDestroyByUUID(gomock.Any(), "uuid-1", "vol1", true, false).Return(nil)

	err := destroyUnusableVolumeForRetry(ctx, mockAPI, volConfig, "uuid-1", "snapshot policy differs")

	assert.True(t, errors.IsVolumeCreatingError(err), "got %v", err)
	assert.Empty(t, volConfig.BackendVolumeID, "the UUID of a destroyed volume must not stay on the config")
}

func TestReconcileExistingVolumeForCreate_RepairFailureDestroysLeftover(t *testing.T) {
	mockAPI := mockapi.NewMockOntapAPI(gomock.NewController(t))
	desired := api.Volume{Name: "vol1", Size: "2000", SnapshotReserve: -1}
	existing := api.Volume{Name: "vol1", Size: "1000", SnapshotReserve: 0, UUID: "uuid-1"}

	mockAPI.EXPECT().VolumeWaitForStates(ctx, "vol1", []string{"online"}, []string{"error"}, gomock.Any()).
		Return("online", nil)
	mockAPI.EXPECT().VolumeInfo(ctx, "vol1").Return(&existing, nil)
	mockAPI.EXPECT().VolumeSetSize(ctx, "vol1", "2000").Return(errors.New("no space to grow"))
	// A leftover that cannot be repaired (here, no room to grow it) is destroyed by its live UUID so the retry
	// starts from a clean create that can fail over to another pool, rather than staying pinned to this one.
	mockAPI.EXPECT().VolumeDestroyByUUID(gomock.Any(), "uuid-1", "vol1", true, false).Return(nil)

	volConfig := &storage.VolumeConfig{InternalName: "vol1"}
	err := reconcileExistingVolumeForCreate(ctx, mockAPI, volConfig, desired, nil)

	assert.True(t, errors.IsVolumeCreatingError(err), "expected VolumeCreatingError, got %v", err)
	assert.Empty(t, volConfig.BackendVolumeID)
}

func TestReconcileExistingFlexgroupForCreate_ReadsStateThroughFlexgroupInfo(t *testing.T) {
	desired := api.Volume{Name: "fg1", Size: "1000", SnapshotReserve: -1}

	t.Run("NotOnlineYetStaysCreating", func(t *testing.T) {
		shortenFlexvolResumeWait(t)
		mockAPI := mockapi.NewMockOntapAPI(gomock.NewController(t))
		// The FlexGroup is neither modified nor destroyed while it is still being built.
		mockAPI.EXPECT().FlexgroupInfo(ctx, "fg1").Return(&api.Volume{Name: "fg1", State: "creating"}, nil).
			MinTimes(1)

		err := reconcileExistingFlexgroupForCreate(ctx, mockAPI, desired)

		assert.True(t, errors.IsVolumeCreatingError(err), "expected VolumeCreatingError, got %v", err)
	})

	t.Run("ErrorStateIsDestroyedForRetry", func(t *testing.T) {
		mockAPI := mockapi.NewMockOntapAPI(gomock.NewController(t))
		gomock.InOrder(
			mockAPI.EXPECT().FlexgroupInfo(ctx, "fg1").Return(&api.Volume{Name: "fg1", State: "error"}, nil),
			mockAPI.EXPECT().FlexgroupDestroy(gomock.Any(), "fg1", true, false).Return(nil),
		)

		err := reconcileExistingFlexgroupForCreate(ctx, mockAPI, desired)

		assert.True(t, errors.IsVolumeCreatingError(err), "expected VolumeCreatingError, got %v", err)
	})

	t.Run("RepairFailureDestroysLeftover", func(t *testing.T) {
		mockAPI := mockapi.NewMockOntapAPI(gomock.NewController(t))
		grow := desired
		grow.Size = "2000"
		online := &api.Volume{Name: "fg1", State: "online", Size: "1000", SnapshotReserve: 0}
		gomock.InOrder(
			mockAPI.EXPECT().FlexgroupInfo(ctx, "fg1").Return(online, nil),
			mockAPI.EXPECT().FlexgroupSetSize(ctx, "fg1", "2000").Return(errors.New("no space to grow")),
			mockAPI.EXPECT().FlexgroupDestroy(gomock.Any(), "fg1", true, false).Return(nil),
		)

		err := reconcileExistingFlexgroupForCreate(ctx, mockAPI, grow)

		assert.True(t, errors.IsVolumeCreatingError(err), "expected VolumeCreatingError, got %v", err)
	})
}

func TestReconcileExistingFlexgroup_RejectsAnyDisallowedAggregate(t *testing.T) {
	mockAPI := mockapi.NewMockOntapAPI(gomock.NewController(t))
	desired := api.Volume{Name: "fg1", Aggregates: []string{"aggr1"}, Size: "1000", SnapshotReserve: -1}
	// A FlexGroup spanning two aggregates is unusable once only one of them is allowed.
	existing := &api.Volume{Name: "fg1", Aggregates: []string{"aggr1", "aggr2"}, Size: "1000"}

	err := reconcileExistingFlexgroup(ctx, mockAPI, existing, desired)

	assert.Error(t, err, "a FlexGroup on a disallowed aggregate cannot be reused")
	assert.ErrorContains(t, err, "aggr2")
}

// shortenFlexvolResumeWait keeps tests that exercise a resumed create whose volume never comes online from
// waiting out the production bound.
func shortenFlexvolResumeWait(t *testing.T) {
	t.Helper()
	original := maxFlexvolResumeWait
	maxFlexvolResumeWait = 100 * time.Millisecond
	t.Cleanup(func() { maxFlexvolResumeWait = original })
}

// shortenCreateLookupWait keeps tests that exercise a resumed create whose LUN or namespace never appears from
// waiting out the production bound.
func shortenCreateLookupWait(t *testing.T) {
	t.Helper()
	original := maxCreateLookupWait
	maxCreateLookupWait = 20 * time.Millisecond
	t.Cleanup(func() { maxCreateLookupWait = original })
}
