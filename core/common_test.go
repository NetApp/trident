// Copyright 2025 NetApp, Inc. All Rights Reserved.

package core

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/RoaringBitmap/roaring/v2"
	"github.com/cenkalti/backoff/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"golang.org/x/time/rate"

	"github.com/netapp/trident/config"
	"github.com/netapp/trident/storage"
	"github.com/netapp/trident/utils/errors"
	"github.com/netapp/trident/utils/models"
)

func TestGetProtocol(t *testing.T) {
	type accessVariables struct {
		volumeMode config.VolumeMode
		accessMode config.AccessMode
		protocol   config.Protocol
		expected   config.Protocol
	}

	accessModesPositiveTests := []accessVariables{
		// This is the complete set of permutations.  Negative rows are commented out.
		{config.Filesystem, config.ModeAny, config.ProtocolAny, config.ProtocolAny},
		{config.Filesystem, config.ModeAny, config.File, config.File},
		{config.Filesystem, config.ModeAny, config.Block, config.Block},
		{config.Filesystem, config.ReadWriteOnce, config.ProtocolAny, config.ProtocolAny},
		{config.Filesystem, config.ReadWriteOnce, config.File, config.File},
		{config.Filesystem, config.ReadWriteOnce, config.Block, config.Block},
		{config.Filesystem, config.ReadWriteOncePod, config.ProtocolAny, config.ProtocolAny},
		{config.Filesystem, config.ReadWriteOncePod, config.File, config.File},
		{config.Filesystem, config.ReadWriteOncePod, config.Block, config.Block},
		{config.Filesystem, config.ReadOnlyMany, config.Block, config.Block},
		{config.Filesystem, config.ReadOnlyMany, config.ProtocolAny, config.ProtocolAny},
		{config.Filesystem, config.ReadOnlyMany, config.File, config.File},
		{config.Filesystem, config.ReadWriteMany, config.ProtocolAny, config.File},
		{config.Filesystem, config.ReadWriteMany, config.File, config.File},
		// {config.Filesystem, config.ReadWriteMany, config.Block, config.ProtocolAny},
		{config.RawBlock, config.ModeAny, config.ProtocolAny, config.Block},
		// {config.RawBlock, config.ModeAny, config.File, config.ProtocolAny},
		{config.RawBlock, config.ModeAny, config.Block, config.Block},
		{config.RawBlock, config.ReadWriteOnce, config.ProtocolAny, config.Block},
		// {config.RawBlock, config.ReadWriteOnce, config.File, config.ProtocolAny},
		// {config.RawBlock, config.ReadWriteOncePod, config.File, config.ProtocolAny},
		{config.RawBlock, config.ReadWriteOnce, config.Block, config.Block},
		{config.RawBlock, config.ReadWriteOncePod, config.Block, config.Block},
		{config.RawBlock, config.ReadOnlyMany, config.ProtocolAny, config.Block},
		// {config.RawBlock, config.ReadOnlyMany, config.File, config.ProtocolAny},
		{config.RawBlock, config.ReadOnlyMany, config.Block, config.Block},
		{config.RawBlock, config.ReadWriteMany, config.ProtocolAny, config.Block},
		// {config.RawBlock, config.ReadWriteMany, config.File, config.ProtocolAny},
		{config.RawBlock, config.ReadWriteMany, config.Block, config.Block},
	}

	accessModesNegativeTests := []accessVariables{
		{config.Filesystem, config.ReadWriteMany, config.Block, config.ProtocolAny},
		{config.RawBlock, config.ModeAny, config.File, config.ProtocolAny},
		{config.RawBlock, config.ReadWriteOnce, config.File, config.ProtocolAny},
		{config.RawBlock, config.ReadWriteOncePod, config.File, config.ProtocolAny},

		{config.RawBlock, config.ReadOnlyMany, config.File, config.ProtocolAny},
		{config.RawBlock, config.ReadWriteMany, config.File, config.ProtocolAny},
	}

	for _, tc := range accessModesPositiveTests {
		protocolLocal, err := getProtocol(coreCtx, tc.volumeMode, tc.accessMode, tc.protocol)
		assert.Nil(t, err, nil)
		assert.Equal(t, tc.expected, protocolLocal, "expected both the protocols to be equal!")
	}

	for _, tc := range accessModesNegativeTests {
		protocolLocal, err := getProtocol(coreCtx, tc.volumeMode, tc.accessMode, tc.protocol)
		assert.NotNil(t, err)
		assert.Equal(t, tc.expected, protocolLocal, "expected both the protocols to be equal!")
	}
}

func TestValidateCloneProtocol(t *testing.T) {
	backend := getMockBackend(gomock.NewController(t), "testBackend", "backend-uuid")
	source := func(mode config.VolumeMode, access config.AccessMode, protocol config.Protocol) *storage.Volume {
		return &storage.Volume{
			Config: &storage.VolumeConfig{
				VolumeMode: mode,
				AccessMode: access,
				Protocol:   protocol,
			},
		}
	}
	request := func(mode config.VolumeMode, access config.AccessMode) *storage.VolumeConfig {
		return &storage.VolumeConfig{VolumeMode: mode, AccessMode: access}
	}

	err := validateCloneProtocol(context.Background(),
		request(config.Filesystem, config.ReadWriteMany),
		source(config.Filesystem, config.ReadWriteOnce, config.Block), backend)
	require.Error(t, err)
	assert.ErrorContains(t, err, "incompatible with source protocol block")

	assert.NoError(t, validateCloneProtocol(context.Background(),
		request(config.Filesystem, config.ReadWriteMany),
		source(config.Filesystem, config.ReadWriteOnce, config.File), backend))
	assert.NoError(t, validateCloneProtocol(context.Background(),
		request(config.Filesystem, config.ReadOnlyMany),
		source(config.Filesystem, config.ReadWriteOnce, config.Block), backend))
	assert.NoError(t, validateCloneProtocol(context.Background(),
		request(config.RawBlock, config.ReadWriteMany),
		source(config.RawBlock, config.ReadWriteOnce, config.Block), backend))
	assert.NoError(t, validateCloneProtocol(context.Background(),
		request(config.Filesystem, ""),
		source(config.Filesystem, "", config.Block), backend))

	err = validateCloneProtocol(context.Background(),
		request(config.Filesystem, ""),
		source(config.Filesystem, config.ReadWriteMany, config.Block), backend)
	require.Error(t, err)

	blockBackend := getMockBackendWithProtocol(gomock.NewController(t), "blockBackend", "block-uuid", config.Block)

	err = validateCloneProtocol(context.Background(),
		request(config.Filesystem, config.ReadWriteMany),
		source(config.Filesystem, config.ReadWriteOnce, config.ProtocolAny), blockBackend)
	require.Error(t, err, "an unset source protocol should fall back to the backend protocol")
	assert.ErrorContains(t, err, "incompatible with source protocol block on backend blockBackend")

	assert.NoError(t, validateCloneProtocol(context.Background(),
		request(config.Filesystem, config.ReadWriteMany),
		source(config.Filesystem, config.ReadWriteOnce, config.ProtocolAny), backend))
}

func TestGenerateVolumePublication(t *testing.T) {
	volConfig := &storage.VolumeConfig{
		Name: "test-volume",
	}
	publishInfo := &models.VolumePublishInfo{
		HostName:     "test-node",
		StorageClass: "premium",
		BackendUUID:  "backend-uuid-123",
		Pool:         "pool-xyz",
		VolumeAccessInfo: models.VolumeAccessInfo{
			ReadOnly:   true,
			AccessMode: 5,
		},
	}

	result := generateVolumePublication(volConfig.Name, publishInfo, volConfig)

	// Verify all fields are set correctly
	assert.NotNil(t, result)
	assert.Equal(t, models.GenerateVolumePublishName(volConfig.Name, publishInfo.HostName), result.Name)
	assert.Equal(t, volConfig.Name, result.VolumeName)
	assert.Equal(t, publishInfo.HostName, result.NodeName)
	assert.Equal(t, publishInfo.ReadOnly, result.ReadOnly)
	assert.Equal(t, publishInfo.AccessMode, result.AccessMode)
	assert.Equal(t, publishInfo.StorageClass, result.StorageClass)
	assert.Equal(t, publishInfo.BackendUUID, result.BackendUUID)
	assert.Equal(t, publishInfo.Pool, result.Pool)
}

func TestGenerateVolumePublication_EmptyFields(t *testing.T) {
	volConfig := &storage.VolumeConfig{
		Name: "test-volume",
	}
	publishInfo := &models.VolumePublishInfo{
		HostName:     "test-node",
		StorageClass: "",
		BackendUUID:  "",
		Pool:         "",
		VolumeAccessInfo: models.VolumeAccessInfo{
			ReadOnly:   false,
			AccessMode: 1,
		},
	}

	result := generateVolumePublication(volConfig.Name, publishInfo, volConfig)

	// Verify empty fields are preserved
	assert.NotNil(t, result)
	assert.Equal(t, "", result.StorageClass)
	assert.Equal(t, "", result.BackendUUID)
	assert.Equal(t, "", result.Pool)
}

func TestGenerateVolumePublication_AllFieldsPopulated(t *testing.T) {
	volConfig := &storage.VolumeConfig{
		Name: "my-important-volume",
	}
	publishInfo := &models.VolumePublishInfo{
		HostName:     "worker-node-01",
		StorageClass: "gold-storage",
		BackendUUID:  "ontap-nas-backend-uuid",
		Pool:         "aggr1",
		VolumeAccessInfo: models.VolumeAccessInfo{
			ReadOnly:   false,
			AccessMode: 3,
		},
	}

	result := generateVolumePublication(volConfig.Name, publishInfo, volConfig)

	// Verify the generated publication has all expected values
	assert.NotNil(t, result)
	assert.Contains(t, result.Name, volConfig.Name)
	assert.Contains(t, result.Name, publishInfo.HostName)
	assert.Equal(t, volConfig.Name, result.VolumeName)
	assert.Equal(t, "worker-node-01", result.NodeName)
	assert.Equal(t, false, result.ReadOnly)
	assert.Equal(t, int32(3), result.AccessMode)
	assert.Equal(t, "gold-storage", result.StorageClass)
	assert.Equal(t, "ontap-nas-backend-uuid", result.BackendUUID)
	assert.Equal(t, "aggr1", result.Pool)
}

// TestIsVolumeAutogrowIneligible tests the eligibility logic for autogrow monitoring
func TestIsVolumeAutogrowIneligible(t *testing.T) {
	tests := []struct {
		name     string
		config   *storage.VolumeConfig
		expected bool
	}{
		{
			name: "UnmanagedImport",
			config: &storage.VolumeConfig{
				ImportNotManaged: true,
			},
			expected: true,
		},
		{
			name: "ManagedImportThickProvisioning",
			config: &storage.VolumeConfig{
				ImportOriginalName: "original-vol",
				SpaceReserve:       "volume",
				Protocol:           "block",
				VolumeMode:         config.VolumeMode("Block"),
				AccessMode:         config.ReadWriteOnce,
			},
			expected: true,
		},
		{
			name: "ManagedImportThickProvisioningNAS",
			config: &storage.VolumeConfig{
				ImportOriginalName: "original-vol",
				SpaceReserve:       "volume",
				Protocol:           "file",
				VolumeMode:         config.VolumeMode("Filesystem"),
				AccessMode:         config.ReadWriteMany,
			},
			expected: false,
		},
		{
			name: "ManagedImportThinProvisioning",
			config: &storage.VolumeConfig{
				ImportOriginalName: "original-vol",
				SpaceReserve:       "none",
				Protocol:           "block",
			},
			expected: false,
		},
		{
			name: "ManagedImportThinProvisioningEmptyString",
			config: &storage.VolumeConfig{
				ImportOriginalName: "original-vol",
				SpaceReserve:       "",
				Protocol:           "block",
			},
			expected: false,
		},
		{
			name: "ReadOnlyClone",
			config: &storage.VolumeConfig{
				ReadOnlyClone: true,
			},
			expected: true,
		},
		{
			name:     "NormalVolume",
			config:   &storage.VolumeConfig{},
			expected: false,
		},
		{
			name: "NormalVolumeWithThinProvisioning",
			config: &storage.VolumeConfig{
				SpaceReserve: "none",
			},
			expected: false,
		},
		{
			name: "NormalVolumeWithThickProvisioning",
			config: &storage.VolumeConfig{
				SpaceReserve: "volume",
				Protocol:     "file",
				VolumeMode:   config.VolumeMode("Filesystem"),
				AccessMode:   config.ReadWriteMany,
			},
			expected: false, // NAS thick volumes are eligible
		},
		{
			name: "FreshThickProvisioningSAN",
			config: &storage.VolumeConfig{
				SpaceReserve: "volume",
				Protocol:     "block",
				VolumeMode:   config.VolumeMode("Block"),
				AccessMode:   config.ReadWriteOnce,
			},
			expected: true, // Fresh thick SAN volumes are now ineligible
		},
		{
			name: "UnmanagedImportWithThickProvisioning",
			config: &storage.VolumeConfig{
				ImportNotManaged: true,
				SpaceReserve:     "volume",
			},
			expected: true,
		},
		{
			name: "ReadOnlyCloneWithImport",
			config: &storage.VolumeConfig{
				ReadOnlyClone:      true,
				ImportOriginalName: "original",
			},
			expected: true,
		},
		{
			name: "SubordinateVolume",
			config: &storage.VolumeConfig{
				ShareSourceVolume: "source-vol",
			},
			expected: false,
		},
		{
			name: "SubordinateVolumeWithOtherFlags",
			config: &storage.VolumeConfig{
				ShareSourceVolume: "source-vol",
				SpaceReserve:      "none",
			},
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := isVolumeAutogrowIneligible(tt.config)
			assert.Equal(t, tt.expected, result, "Expected isVolumeAutogrowIneligible to return %v for %s", tt.expected, tt.name)
		})
	}
}

// TestLabelsNeedSync tests the label synchronization comparison logic
func TestLabelsNeedSync(t *testing.T) {
	tests := []struct {
		name     string
		current  map[string]string
		desired  map[string]string
		expected bool
	}{
		{
			name:     "BothNil",
			current:  nil,
			desired:  nil,
			expected: false,
		},
		{
			name:     "CurrentNilDesiredEmpty",
			current:  nil,
			desired:  map[string]string{},
			expected: false,
		},
		{
			name:     "CurrentEmptyDesiredNil",
			current:  map[string]string{},
			desired:  nil,
			expected: false,
		},
		{
			name:     "BothEmpty",
			current:  map[string]string{},
			desired:  map[string]string{},
			expected: false,
		},
		{
			name:    "DesiredLabelMissing",
			current: map[string]string{},
			desired: map[string]string{
				config.TridentNodeNameLabel: "node-1",
			},
			expected: true,
		},
		{
			name: "DesiredLabelValueMismatch",
			current: map[string]string{
				config.TridentNodeNameLabel: "node-1",
			},
			desired: map[string]string{
				config.TridentNodeNameLabel: "node-2",
			},
			expected: true,
		},
		{
			name: "LabelsMatch",
			current: map[string]string{
				config.TridentNodeNameLabel: "node-1",
			},
			desired: map[string]string{
				config.TridentNodeNameLabel: "node-1",
			},
			expected: false,
		},
		{
			name: "CurrentHasExtraLabels",
			current: map[string]string{
				config.TridentNodeNameLabel: "node-1",
				"extra-label":               "extra-value",
			},
			desired: map[string]string{
				config.TridentNodeNameLabel: "node-1",
			},
			expected: false, // Extra labels don't trigger sync
		},
		{
			name: "MultipleDesiredLabelsAllMatch",
			current: map[string]string{
				config.TridentNodeNameLabel: "node-1",
				"label-2":                   "value-2",
			},
			desired: map[string]string{
				config.TridentNodeNameLabel: "node-1",
				"label-2":                   "value-2",
			},
			expected: false,
		},
		{
			name: "MultipleDesiredLabelsOneMismatch",
			current: map[string]string{
				config.TridentNodeNameLabel: "node-1",
				"label-2":                   "value-2",
			},
			desired: map[string]string{
				config.TridentNodeNameLabel: "node-1",
				"label-2":                   "value-3", // Mismatch
			},
			expected: true,
		},
		{
			name: "MultipleDesiredLabelsOneMissing",
			current: map[string]string{
				config.TridentNodeNameLabel: "node-1",
			},
			desired: map[string]string{
				config.TridentNodeNameLabel: "node-1",
				"label-2":                   "value-2", // Missing
			},
			expected: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := labelsNeedSync(tt.current, tt.desired)
			assert.Equal(t, tt.expected, result, "Expected labelsNeedSync to return %v for %s", tt.expected, tt.name)
		})
	}
}

// TestSyncVolumePublicationFields tests the synchronization of VP fields from Volume
func TestSyncVolumePublicationFields(t *testing.T) {
	tests := []struct {
		name                   string
		vol                    *storage.Volume
		vp                     *models.VolumePublication
		expectedSyncNeeded     bool
		expectedStorageClass   string
		expectedBackendUUID    string
		expectedPool           string
		expectedAutogrowPolicy string
		expectedAutogrowInelig bool
		expectedLabels         map[string]string
	}{
		{
			name: "NoSyncNeeded_AllFieldsMatch",
			vol: &storage.Volume{
				Config: &storage.VolumeConfig{
					StorageClass:            "premium",
					RequestedAutogrowPolicy: "policy-1",
				},
				BackendUUID: "backend-123",
				Pool:        "pool-1",
			},
			vp: &models.VolumePublication{
				NodeName:           "node-1",
				StorageClass:       "premium",
				BackendUUID:        "backend-123",
				Pool:               "pool-1",
				AutogrowPolicy:     "policy-1",
				AutogrowIneligible: false,
				Labels: map[string]string{
					config.TridentNodeNameLabel: "node-1",
				},
			},
			expectedSyncNeeded:     false,
			expectedStorageClass:   "premium",
			expectedBackendUUID:    "backend-123",
			expectedPool:           "pool-1",
			expectedAutogrowPolicy: "policy-1",
			expectedAutogrowInelig: false,
			expectedLabels: map[string]string{
				config.TridentNodeNameLabel: "node-1",
			},
		},
		{
			name: "SyncNeeded_StorageClassChanged",
			vol: &storage.Volume{
				Config: &storage.VolumeConfig{
					StorageClass:            "gold",
					RequestedAutogrowPolicy: "policy-1",
				},
				BackendUUID: "backend-123",
				Pool:        "pool-1",
			},
			vp: &models.VolumePublication{
				NodeName:           "node-1",
				StorageClass:       "premium",
				BackendUUID:        "backend-123",
				Pool:               "pool-1",
				AutogrowPolicy:     "policy-1",
				AutogrowIneligible: false,
				Labels: map[string]string{
					config.TridentNodeNameLabel: "node-1",
				},
			},
			expectedSyncNeeded:     true,
			expectedStorageClass:   "gold",
			expectedBackendUUID:    "backend-123",
			expectedPool:           "pool-1",
			expectedAutogrowPolicy: "policy-1",
			expectedAutogrowInelig: false,
			expectedLabels: map[string]string{
				config.TridentNodeNameLabel: "node-1",
			},
		},
		{
			name: "SyncNeeded_BackendUUIDChanged",
			vol: &storage.Volume{
				Config: &storage.VolumeConfig{
					StorageClass:            "premium",
					RequestedAutogrowPolicy: "policy-1",
				},
				BackendUUID: "backend-456",
				Pool:        "pool-1",
			},
			vp: &models.VolumePublication{
				NodeName:           "node-1",
				StorageClass:       "premium",
				BackendUUID:        "backend-123",
				Pool:               "pool-1",
				AutogrowPolicy:     "policy-1",
				AutogrowIneligible: false,
				Labels: map[string]string{
					config.TridentNodeNameLabel: "node-1",
				},
			},
			expectedSyncNeeded:     true,
			expectedStorageClass:   "premium",
			expectedBackendUUID:    "backend-456",
			expectedPool:           "pool-1",
			expectedAutogrowPolicy: "policy-1",
			expectedAutogrowInelig: false,
			expectedLabels: map[string]string{
				config.TridentNodeNameLabel: "node-1",
			},
		},
		{
			name: "SyncNeeded_PoolChanged",
			vol: &storage.Volume{
				Config: &storage.VolumeConfig{
					StorageClass:            "premium",
					RequestedAutogrowPolicy: "policy-1",
				},
				BackendUUID: "backend-123",
				Pool:        "pool-2",
			},
			vp: &models.VolumePublication{
				NodeName:           "node-1",
				StorageClass:       "premium",
				BackendUUID:        "backend-123",
				Pool:               "pool-1",
				AutogrowPolicy:     "policy-1",
				AutogrowIneligible: false,
				Labels: map[string]string{
					config.TridentNodeNameLabel: "node-1",
				},
			},
			expectedSyncNeeded:     true,
			expectedStorageClass:   "premium",
			expectedBackendUUID:    "backend-123",
			expectedPool:           "pool-2",
			expectedAutogrowPolicy: "policy-1",
			expectedAutogrowInelig: false,
			expectedLabels: map[string]string{
				config.TridentNodeNameLabel: "node-1",
			},
		},
		{
			name: "SyncNeeded_AutogrowPolicyChanged",
			vol: &storage.Volume{
				Config: &storage.VolumeConfig{
					StorageClass:            "premium",
					RequestedAutogrowPolicy: "policy-2",
				},
				BackendUUID: "backend-123",
				Pool:        "pool-1",
			},
			vp: &models.VolumePublication{
				NodeName:           "node-1",
				StorageClass:       "premium",
				BackendUUID:        "backend-123",
				Pool:               "pool-1",
				AutogrowPolicy:     "policy-1",
				AutogrowIneligible: false,
				Labels: map[string]string{
					config.TridentNodeNameLabel: "node-1",
				},
			},
			expectedSyncNeeded:     true,
			expectedStorageClass:   "premium",
			expectedBackendUUID:    "backend-123",
			expectedPool:           "pool-1",
			expectedAutogrowPolicy: "policy-2",
			expectedAutogrowInelig: false,
			expectedLabels: map[string]string{
				config.TridentNodeNameLabel: "node-1",
			},
		},
		{
			name: "SyncNeeded_AutogrowIneligibleChanged",
			vol: &storage.Volume{
				Config: &storage.VolumeConfig{
					StorageClass:            "premium",
					RequestedAutogrowPolicy: "policy-1",
					ImportNotManaged:        true, // Makes it ineligible
				},
				BackendUUID: "backend-123",
				Pool:        "pool-1",
			},
			vp: &models.VolumePublication{
				NodeName:           "node-1",
				StorageClass:       "premium",
				BackendUUID:        "backend-123",
				Pool:               "pool-1",
				AutogrowPolicy:     "policy-1",
				AutogrowIneligible: false,
				Labels: map[string]string{
					config.TridentNodeNameLabel: "node-1",
				},
			},
			expectedSyncNeeded:     true,
			expectedStorageClass:   "premium",
			expectedBackendUUID:    "backend-123",
			expectedPool:           "pool-1",
			expectedAutogrowPolicy: "policy-1",
			expectedAutogrowInelig: true,
			expectedLabels: map[string]string{
				config.TridentNodeNameLabel: "node-1",
			},
		},
		{
			name: "SyncNeeded_LabelsMissing",
			vol: &storage.Volume{
				Config: &storage.VolumeConfig{
					StorageClass:            "premium",
					RequestedAutogrowPolicy: "policy-1",
				},
				BackendUUID: "backend-123",
				Pool:        "pool-1",
			},
			vp: &models.VolumePublication{
				NodeName:           "node-1",
				StorageClass:       "premium",
				BackendUUID:        "backend-123",
				Pool:               "pool-1",
				AutogrowPolicy:     "policy-1",
				AutogrowIneligible: false,
				Labels:             map[string]string{}, // Missing node label
			},
			expectedSyncNeeded:     true,
			expectedStorageClass:   "premium",
			expectedBackendUUID:    "backend-123",
			expectedPool:           "pool-1",
			expectedAutogrowPolicy: "policy-1",
			expectedAutogrowInelig: false,
			expectedLabels: map[string]string{
				config.TridentNodeNameLabel: "node-1",
			},
		},
		{
			name: "SyncNeeded_LabelsNil",
			vol: &storage.Volume{
				Config: &storage.VolumeConfig{
					StorageClass:            "premium",
					RequestedAutogrowPolicy: "policy-1",
				},
				BackendUUID: "backend-123",
				Pool:        "pool-1",
			},
			vp: &models.VolumePublication{
				NodeName:           "node-1",
				StorageClass:       "premium",
				BackendUUID:        "backend-123",
				Pool:               "pool-1",
				AutogrowPolicy:     "policy-1",
				AutogrowIneligible: false,
				Labels:             nil, // Nil labels
			},
			expectedSyncNeeded:     true,
			expectedStorageClass:   "premium",
			expectedBackendUUID:    "backend-123",
			expectedPool:           "pool-1",
			expectedAutogrowPolicy: "policy-1",
			expectedAutogrowInelig: false,
			expectedLabels: map[string]string{
				config.TridentNodeNameLabel: "node-1",
			},
		},
		{
			name: "SyncNeeded_LabelValueMismatch",
			vol: &storage.Volume{
				Config: &storage.VolumeConfig{
					StorageClass:            "premium",
					RequestedAutogrowPolicy: "policy-1",
				},
				BackendUUID: "backend-123",
				Pool:        "pool-1",
			},
			vp: &models.VolumePublication{
				NodeName:           "node-1",
				StorageClass:       "premium",
				BackendUUID:        "backend-123",
				Pool:               "pool-1",
				AutogrowPolicy:     "policy-1",
				AutogrowIneligible: false,
				Labels: map[string]string{
					config.TridentNodeNameLabel: "wrong-node",
				},
			},
			expectedSyncNeeded:     true,
			expectedStorageClass:   "premium",
			expectedBackendUUID:    "backend-123",
			expectedPool:           "pool-1",
			expectedAutogrowPolicy: "policy-1",
			expectedAutogrowInelig: false,
			expectedLabels: map[string]string{
				config.TridentNodeNameLabel: "node-1",
			},
		},
		{
			name: "NoSyncNeeded_ExtraLabelsPreserved",
			vol: &storage.Volume{
				Config: &storage.VolumeConfig{
					StorageClass:            "premium",
					RequestedAutogrowPolicy: "policy-1",
				},
				BackendUUID: "backend-123",
				Pool:        "pool-1",
			},
			vp: &models.VolumePublication{
				NodeName:           "node-1",
				StorageClass:       "premium",
				BackendUUID:        "backend-123",
				Pool:               "pool-1",
				AutogrowPolicy:     "policy-1",
				AutogrowIneligible: false,
				Labels: map[string]string{
					config.TridentNodeNameLabel: "node-1",
					"extra-label":               "extra-value",
				},
			},
			expectedSyncNeeded:     false,
			expectedStorageClass:   "premium",
			expectedBackendUUID:    "backend-123",
			expectedPool:           "pool-1",
			expectedAutogrowPolicy: "policy-1",
			expectedAutogrowInelig: false,
			expectedLabels: map[string]string{
				config.TridentNodeNameLabel: "node-1",
				"extra-label":               "extra-value",
			},
		},
		{
			name: "SyncNeeded_MultipleFieldsChanged",
			vol: &storage.Volume{
				Config: &storage.VolumeConfig{
					StorageClass:            "gold",
					RequestedAutogrowPolicy: "policy-3",
					ReadOnlyClone:           true, // Makes it ineligible
				},
				BackendUUID: "backend-789",
				Pool:        "pool-3",
			},
			vp: &models.VolumePublication{
				NodeName:           "node-1",
				StorageClass:       "premium",
				BackendUUID:        "backend-123",
				Pool:               "pool-1",
				AutogrowPolicy:     "policy-1",
				AutogrowIneligible: false,
				Labels: map[string]string{
					config.TridentNodeNameLabel: "wrong-node",
				},
			},
			expectedSyncNeeded:     true,
			expectedStorageClass:   "gold",
			expectedBackendUUID:    "backend-789",
			expectedPool:           "pool-3",
			expectedAutogrowPolicy: "policy-3",
			expectedAutogrowInelig: true,
			expectedLabels: map[string]string{
				config.TridentNodeNameLabel: "node-1",
			},
		},
		{
			name: "SyncNeeded_AutogrowIneligibleDoesNotBlockOtherSyncs",
			vol: &storage.Volume{
				Config: &storage.VolumeConfig{
					StorageClass:            "platinum",
					RequestedAutogrowPolicy: "policy-4",
					ImportNotManaged:        true, // Makes it ineligible
				},
				BackendUUID: "backend-999",
				Pool:        "pool-4",
			},
			vp: &models.VolumePublication{
				NodeName:           "node-2",
				StorageClass:       "gold",
				BackendUUID:        "backend-888",
				Pool:               "pool-3",
				AutogrowPolicy:     "policy-3",
				AutogrowIneligible: false,
				Labels: map[string]string{
					config.TridentNodeNameLabel: "node-2",
				},
			},
			expectedSyncNeeded:     true,
			expectedStorageClass:   "platinum",
			expectedBackendUUID:    "backend-999",
			expectedPool:           "pool-4",
			expectedAutogrowPolicy: "policy-4",
			expectedAutogrowInelig: true,
			expectedLabels: map[string]string{
				config.TridentNodeNameLabel: "node-2",
			},
		},
		{
			name: "SyncNeeded_EmptyToPopulatedFields",
			vol: &storage.Volume{
				Config: &storage.VolumeConfig{
					StorageClass:            "premium",
					RequestedAutogrowPolicy: "policy-1",
				},
				BackendUUID: "backend-123",
				Pool:        "pool-1",
			},
			vp: &models.VolumePublication{
				NodeName:           "node-1",
				StorageClass:       "",
				BackendUUID:        "",
				Pool:               "",
				AutogrowPolicy:     "",
				AutogrowIneligible: false,
				Labels:             nil,
			},
			expectedSyncNeeded:     true,
			expectedStorageClass:   "premium",
			expectedBackendUUID:    "backend-123",
			expectedPool:           "pool-1",
			expectedAutogrowPolicy: "policy-1",
			expectedAutogrowInelig: false,
			expectedLabels: map[string]string{
				config.TridentNodeNameLabel: "node-1",
			},
		},
		{
			name: "SyncNeeded_PopulatedToEmptyFields",
			vol: &storage.Volume{
				Config: &storage.VolumeConfig{
					StorageClass:            "",
					RequestedAutogrowPolicy: "",
				},
				BackendUUID: "",
				Pool:        "",
			},
			vp: &models.VolumePublication{
				NodeName:           "node-1",
				StorageClass:       "premium",
				BackendUUID:        "backend-123",
				Pool:               "pool-1",
				AutogrowPolicy:     "policy-1",
				AutogrowIneligible: false,
				Labels: map[string]string{
					config.TridentNodeNameLabel: "node-1",
				},
			},
			expectedSyncNeeded:     true,
			expectedStorageClass:   "",
			expectedBackendUUID:    "",
			expectedPool:           "",
			expectedAutogrowPolicy: "",
			expectedAutogrowInelig: false,
			expectedLabels: map[string]string{
				config.TridentNodeNameLabel: "node-1",
			},
		},
		{
			name: "SyncNeeded_BackendUpdateScenario_AllBackendFieldsChange",
			vol: &storage.Volume{
				Config: &storage.VolumeConfig{
					StorageClass:            "gold",
					RequestedAutogrowPolicy: "policy-1",
				},
				BackendUUID: "new-backend-uuid", // Changed during backend update
				Pool:        "new-pool",         // Changed with backend
			},
			vp: &models.VolumePublication{
				NodeName:           "node-1",
				StorageClass:       "gold", // Same
				BackendUUID:        "old-backend-uuid",
				Pool:               "old-pool",
				AutogrowPolicy:     "policy-1",
				AutogrowIneligible: false,
				Labels: map[string]string{
					config.TridentNodeNameLabel: "node-1",
				},
			},
			expectedSyncNeeded:     true,
			expectedStorageClass:   "gold",
			expectedBackendUUID:    "new-backend-uuid", // Updated
			expectedPool:           "new-pool",         // Updated
			expectedAutogrowPolicy: "policy-1",
			expectedAutogrowInelig: false,
			expectedLabels: map[string]string{
				config.TridentNodeNameLabel: "node-1",
			},
		},
		{
			name: "SyncNeeded_BackendUpdateWithStorageClassChange",
			vol: &storage.Volume{
				Config: &storage.VolumeConfig{
					StorageClass:            "platinum", // Also changed
					RequestedAutogrowPolicy: "policy-2",
				},
				BackendUUID: "new-backend-xyz",
				Pool:        "new-pool-xyz",
			},
			vp: &models.VolumePublication{
				NodeName:           "node-1",
				StorageClass:       "gold",
				BackendUUID:        "old-backend-xyz",
				Pool:               "old-pool-xyz",
				AutogrowPolicy:     "policy-1",
				AutogrowIneligible: false,
				Labels: map[string]string{
					config.TridentNodeNameLabel: "node-1",
				},
			},
			expectedSyncNeeded:     true,
			expectedStorageClass:   "platinum",        // Updated
			expectedBackendUUID:    "new-backend-xyz", // Updated
			expectedPool:           "new-pool-xyz",    // Updated
			expectedAutogrowPolicy: "policy-2",        // Updated
			expectedAutogrowInelig: false,
			expectedLabels: map[string]string{
				config.TridentNodeNameLabel: "node-1",
			},
		},
		{
			name: "SyncNeeded_AutogrowPolicyPropagation_RWXScenario",
			vol: &storage.Volume{
				Config: &storage.VolumeConfig{
					StorageClass:            "shared-storage",
					RequestedAutogrowPolicy: "aggressive-new", // Policy updated
					AccessMode:              config.ReadWriteMany,
				},
				BackendUUID: "backend-123",
				Pool:        "pool-1",
			},
			vp: &models.VolumePublication{
				NodeName:           "node-2", // One of multiple nodes
				StorageClass:       "shared-storage",
				BackendUUID:        "backend-123",
				Pool:               "pool-1",
				AutogrowPolicy:     "aggressive-old", // Old policy
				AutogrowIneligible: false,
				Labels: map[string]string{
					config.TridentNodeNameLabel: "node-2",
				},
			},
			expectedSyncNeeded:     true,
			expectedStorageClass:   "shared-storage",
			expectedBackendUUID:    "backend-123",
			expectedPool:           "pool-1",
			expectedAutogrowPolicy: "aggressive-new", // Updated policy
			expectedAutogrowInelig: false,
			expectedLabels: map[string]string{
				config.TridentNodeNameLabel: "node-2",
			},
		},
		{
			name: "SyncNeeded_AutogrowPolicyRemoved_RWXScenario",
			vol: &storage.Volume{
				Config: &storage.VolumeConfig{
					StorageClass:            "shared-storage",
					RequestedAutogrowPolicy: "", // Policy removed
					AccessMode:              config.ReadWriteMany,
				},
				BackendUUID: "backend-123",
				Pool:        "pool-1",
			},
			vp: &models.VolumePublication{
				NodeName:           "node-3",
				StorageClass:       "shared-storage",
				BackendUUID:        "backend-123",
				Pool:               "pool-1",
				AutogrowPolicy:     "policy-old", // Had policy
				AutogrowIneligible: false,
				Labels: map[string]string{
					config.TridentNodeNameLabel: "node-3",
				},
			},
			expectedSyncNeeded:     true,
			expectedStorageClass:   "shared-storage",
			expectedBackendUUID:    "backend-123",
			expectedPool:           "pool-1",
			expectedAutogrowPolicy: "", // Cleared
			expectedAutogrowInelig: false,
			expectedLabels: map[string]string{
				config.TridentNodeNameLabel: "node-3",
			},
		},
		{
			name: "SyncNeeded_BootstrapUpgrade_AllLegacyFieldsEmpty",
			vol: &storage.Volume{
				Config: &storage.VolumeConfig{
					StorageClass:            "gold",
					RequestedAutogrowPolicy: "conservative",
				},
				BackendUUID: "backend-abc",
				Pool:        "pool-xyz",
			},
			vp: &models.VolumePublication{
				NodeName:           "node-1",
				StorageClass:       "", // Empty in old version
				BackendUUID:        "", // Empty in old version
				Pool:               "", // Empty in old version
				AutogrowPolicy:     "", // Empty in old version
				AutogrowIneligible: false,
				Labels:             nil, // Nil in old version
			},
			expectedSyncNeeded:     true,
			expectedStorageClass:   "gold",
			expectedBackendUUID:    "backend-abc",
			expectedPool:           "pool-xyz",
			expectedAutogrowPolicy: "conservative",
			expectedAutogrowInelig: false,
			expectedLabels: map[string]string{
				config.TridentNodeNameLabel: "node-1",
			},
		},
		{
			name: "SyncNeeded_BootstrapUpgrade_PartialLegacyFields",
			vol: &storage.Volume{
				Config: &storage.VolumeConfig{
					StorageClass:            "silver",
					RequestedAutogrowPolicy: "moderate",
				},
				BackendUUID: "backend-def",
				Pool:        "pool-abc",
			},
			vp: &models.VolumePublication{
				NodeName:           "node-4",
				StorageClass:       "silver",            // Already set
				BackendUUID:        "",                  // Missing
				Pool:               "",                  // Missing
				AutogrowPolicy:     "",                  // Missing
				AutogrowIneligible: false,               // Default
				Labels:             map[string]string{}, // Empty map
			},
			expectedSyncNeeded:     true,
			expectedStorageClass:   "silver",
			expectedBackendUUID:    "backend-def",
			expectedPool:           "pool-abc",
			expectedAutogrowPolicy: "moderate",
			expectedAutogrowInelig: false,
			expectedLabels: map[string]string{
				config.TridentNodeNameLabel: "node-4",
			},
		},
		{
			name: "SyncNeeded_ImportNASWithThickProvisioning_CorrectlyEligible",
			vol: &storage.Volume{
				Config: &storage.VolumeConfig{
					StorageClass:            "nas-gold",
					RequestedAutogrowPolicy: "aggressive",
					ImportOriginalName:      "original-nas-vol",
					SpaceReserve:            "volume", // Thick provisioning
					Protocol:                config.File,
					VolumeMode:              config.Filesystem,
					AccessMode:              config.ReadWriteMany,
				},
				BackendUUID: "backend-nas-1",
				Pool:        "aggr1",
			},
			vp: &models.VolumePublication{
				NodeName:           "node-1",
				StorageClass:       "nas-gold",
				BackendUUID:        "backend-nas-1",
				Pool:               "aggr1",
				AutogrowPolicy:     "aggressive",
				AutogrowIneligible: true, // Incorrectly marked ineligible initially
				Labels: map[string]string{
					config.TridentNodeNameLabel: "node-1",
				},
			},
			expectedSyncNeeded:     true,
			expectedStorageClass:   "nas-gold",
			expectedBackendUUID:    "backend-nas-1",
			expectedPool:           "aggr1",
			expectedAutogrowPolicy: "aggressive",
			expectedAutogrowInelig: false, // Should be eligible (NAS volumes can grow even with thick provisioning)
			expectedLabels: map[string]string{
				config.TridentNodeNameLabel: "node-1",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := syncVolumePublicationFields(tt.vol, tt.vp)
			assert.Equal(t, tt.expectedSyncNeeded, result, "Expected syncVolumePublicationFields to return %v for %s", tt.expectedSyncNeeded, tt.name)

			// Verify all fields are correctly updated regardless of sync result
			assert.Equal(t, tt.expectedStorageClass, tt.vp.StorageClass, "StorageClass mismatch")
			assert.Equal(t, tt.expectedBackendUUID, tt.vp.BackendUUID, "BackendUUID mismatch")
			assert.Equal(t, tt.expectedPool, tt.vp.Pool, "Pool mismatch")
			assert.Equal(t, tt.expectedAutogrowPolicy, tt.vp.AutogrowPolicy, "AutogrowPolicy mismatch")
			assert.Equal(t, tt.expectedAutogrowInelig, tt.vp.AutogrowIneligible, "AutogrowIneligible mismatch")
			assert.Equal(t, tt.expectedLabels, tt.vp.Labels, "Labels mismatch")
		})
	}
}

// TestVPSyncRateLimiting_BulkScenario tests rate limiting behavior used in SyncVolumePublications
// simulating multiple VPs needing sync (e.g., after upgrade or policy update to RWX volume)
func TestVPSyncRateLimiting_BulkScenario(t *testing.T) {
	// Save original rate limiter and restore after test
	originalLimiter := vpSyncRateLimiter
	defer func() { vpSyncRateLimiter = originalLimiter }()

	// Use an accelerated limiter so the unit test validates rate limiting without multi-second waits.
	testLimiter := rate.NewLimiter(rate.Limit(20), 2)
	vpSyncRateLimiter = testLimiter

	// Simulate many VPs needing sync after upgrade (would hit rate limiter in production)
	vol := &storage.Volume{
		Config: &storage.VolumeConfig{
			StorageClass:            "premium",
			RequestedAutogrowPolicy: "aggressive",
		},
		BackendUUID: "backend-123",
		Pool:        "pool-1",
	}

	numVPs := 5 // Use 5 VPs to keep test fast but still demonstrate rate limiting
	vpsNeedingSync := 0
	syncTimes := make([]time.Time, 0, numVPs)

	startTime := time.Now()

	// Simulate the sync process with rate limiting
	for i := 0; i < numVPs; i++ {
		vp := &models.VolumePublication{
			NodeName:           fmt.Sprintf("node-%d", i),
			StorageClass:       "", // Empty legacy field
			BackendUUID:        "", // Empty legacy field
			Pool:               "", // Empty legacy field
			AutogrowPolicy:     "", // Empty legacy field
			AutogrowIneligible: false,
			Labels:             nil,
		}

		// This is what happens in production: wait for rate limiter token
		// with exponential backoff if rate limited
		for !vpSyncRateLimiter.Allow() {
			// In production, this uses exponential backoff (500ms -> 750ms -> 1.125s -> 2s max)
			time.Sleep(10 * time.Millisecond) // Further shortened for unit-test performance
		}

		// Record when we got the token
		syncTimes = append(syncTimes, time.Now())

		// Perform the sync
		syncNeeded := syncVolumePublicationFields(vol, vp)
		if syncNeeded {
			vpsNeedingSync++
		}

		// Verify all fields were updated
		assert.Equal(t, "premium", vp.StorageClass)
		assert.Equal(t, "backend-123", vp.BackendUUID)
		assert.Equal(t, "pool-1", vp.Pool)
		assert.Equal(t, "aggressive", vp.AutogrowPolicy)
		assert.Equal(t, fmt.Sprintf("node-%d", i), vp.Labels[config.TridentNodeNameLabel])
	}

	totalDuration := time.Since(startTime)

	// All VPs should need syncing
	assert.Equal(t, numVPs, vpsNeedingSync, "All VPs should need syncing in bulk upgrade scenario")

	// Verify rate limiting behavior with the accelerated test limiter (20 QPS, burst 2).
	// Production uses 1 QPS / burst 2; compare relative ordering instead of absolute wall times.
	if len(syncTimes) >= 3 {
		burstInterval := syncTimes[1].Sub(syncTimes[0])
		throttledInterval := syncTimes[2].Sub(syncTimes[1])
		assert.Greater(t, throttledInterval, burstInterval,
			"VP after burst exhaustion should wait longer than back-to-back burst VPs")
	}

	t.Logf("Rate limiting test completed:")
	t.Logf("  - Synced %d VPs in %v", numVPs, totalDuration)
	t.Logf("  - Burst=2 allowed first 2 VPs immediately (20 QPS test limiter)")
	t.Logf("  - Remaining VPs were throttled after burst exhaustion")
	for i, syncTime := range syncTimes {
		elapsed := syncTime.Sub(startTime)
		t.Logf("  - VP %d synced at %v", i, elapsed)
	}
}

// TestVPSyncRateLimiting_BackoffBehavior tests the exponential backoff behavior
// when rate limiter is exhausted (simulating production SyncVolumePublications behavior)
func TestVPSyncRateLimiting_BackoffBehavior(t *testing.T) {
	originalLimiter := vpSyncRateLimiter
	defer func() { vpSyncRateLimiter = originalLimiter }()

	// burst=1 with slow refill: deterministically deny Allow() after the first token.
	testLimiter := rate.NewLimiter(rate.Every(50*time.Millisecond), 1)
	vpSyncRateLimiter = testLimiter
	require.True(t, vpSyncRateLimiter.Allow())
	require.False(t, vpSyncRateLimiter.Allow(), "burst token should be exhausted")

	rateLimiterBackoff := backoff.NewExponentialBackOff()
	rateLimiterBackoff.InitialInterval = 5 * time.Millisecond // Production: 500ms
	rateLimiterBackoff.Multiplier = 1.5
	rateLimiterBackoff.MaxInterval = 20 * time.Millisecond // Production: 2s
	rateLimiterBackoff.RandomizationFactor = 0.2
	rateLimiterBackoff.MaxElapsedTime = 0
	rateLimiterBackoff.Reset()

	backoffAttempts := 0
	backoffStart := time.Now()
	deadline := time.Now().Add(500 * time.Millisecond)
	for !vpSyncRateLimiter.Allow() {
		require.False(t, time.Now().After(deadline), "timed out waiting for rate limiter token")
		backoffAttempts++
		time.Sleep(rateLimiterBackoff.NextBackOff())
	}
	require.Greater(t, backoffAttempts, 0, "denied Allow() should run backoff sleeps")
	backoffElapsed := time.Since(backoffStart)

	vol := &storage.Volume{
		Config: &storage.VolumeConfig{
			StorageClass:            "gold",
			RequestedAutogrowPolicy: "policy-1",
		},
		BackendUUID: "backend-xyz",
		Pool:        "pool-xyz",
	}
	vp := &models.VolumePublication{
		NodeName:           "worker-0",
		StorageClass:       "silver",
		BackendUUID:        "backend-xyz",
		Pool:               "pool-xyz",
		AutogrowPolicy:     "",
		AutogrowIneligible: false,
		Labels: map[string]string{
			config.TridentNodeNameLabel: "worker-0",
		},
	}
	assert.True(t, syncVolumePublicationFields(vol, vp))
	assert.Equal(t, "gold", vp.StorageClass)

	t.Logf("Backoff test completed: %d backoff attempts in %v", backoffAttempts, backoffElapsed)
}

func TestIsBackendBootstrapTimeout(t *testing.T) {
	tests := []struct {
		name     string
		bCtx     func() context.Context
		callErr  error
		expected bool
	}{
		{
			name:     "NoError",
			bCtx:     func() context.Context { return context.Background() },
			callErr:  nil,
			expected: false,
		},
		{
			name:     "ErrorButContextNotExpired",
			bCtx:     func() context.Context { return context.Background() },
			callErr:  errors.New("some other init failure"),
			expected: false,
		},
		{
			name: "ErrorAndContextDeadlineExceeded",
			bCtx: func() context.Context {
				bCtx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Hour))
				defer cancel()
				return bCtx
			},
			callErr:  errors.New("dial tcp 172.25.9.93:443: i/o timeout"),
			expected: true,
		},
		{
			name: "ContextDeadlineExceededButNoError",
			bCtx: func() context.Context {
				bCtx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Hour))
				defer cancel()
				return bCtx
			},
			// A caller that ignored the expired context and returned success anyway should not
			// be reported as a timeout; the bug is in that caller, not in bootstrap's timing.
			callErr:  nil,
			expected: false,
		},
		{
			name: "ErrorAndContextExplicitlyCancelled",
			bCtx: func() context.Context {
				bCtx, cancel := context.WithCancel(context.Background())
				cancel()
				return bCtx
			},
			// Manual cancellation (context.Canceled) is distinct from a deadline expiring
			// (context.DeadlineExceeded) and must not be misreported as a bootstrap timeout.
			callErr:  errors.New("context canceled"),
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, isBackendBootstrapTimeout(tt.bCtx(), tt.callErr))
		})
	}
}

type refreshCapableTestBackend struct {
	storage.Backend
	canRefresh bool
}

func (b *refreshCapableTestBackend) CanRefreshDataAccess() bool {
	return b.canRefresh
}

func TestRestorePersistedBackendName(t *testing.T) {
	tests := []struct {
		name          string
		refresh       bool
		canRefresh    bool
		generatedName string
		persistedName string
		expected      string
	}{
		{"RefreshEnabled_NameDrifted", true, true, "ontapsan_10.0.0.2", "ontapsan_10.0.0.1", "ontapsan_10.0.0.1"},
		{"RefreshEnabled_NameUnchanged", true, true, "ontapsan_10.0.0.1", "ontapsan_10.0.0.1", "ontapsan_10.0.0.1"},
		{"RefreshEnabled_NoPersistedName", true, true, "ontapsan_10.0.0.2", "", "ontapsan_10.0.0.2"},
		{"RefreshDisabled_NameDrifted", false, true, "ontapsan_10.0.0.2", "ontapsan_10.0.0.1", "ontapsan_10.0.0.2"},
		{"RefreshEnabled_DriverCannotRefresh", true, false, "ontapnas_10.0.0.2", "ontapnas_10.0.0.1", "ontapnas_10.0.0.2"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			orig := config.EnableDataLIFRefresh
			config.EnableDataLIFRefresh = tt.refresh
			defer func() { config.EnableDataLIFRefresh = orig }()

			backend := &refreshCapableTestBackend{Backend: storage.NewTestStorageBackend(), canRefresh: tt.canRefresh}
			backend.SetName(tt.generatedName)

			restorePersistedBackendName(context.Background(), backend, tt.persistedName)

			assert.Equal(t, tt.expected, backend.Name())
		})
	}
}

type snapshotDeleteStateTestDriver struct {
	storage.Driver
	state *sync.Map
}

func (d *snapshotDeleteStateTestDriver) SnapshotDeleteState() *sync.Map {
	return d.state
}

func (d *snapshotDeleteStateTestDriver) SetSnapshotDeleteState(state *sync.Map) {
	d.state = state
}

func TestCarrySnapshotDeleteState(t *testing.T) {
	origState := &sync.Map{}

	tests := []struct {
		name        string
		origDriver  storage.Driver
		updateTypes []uint32
		carried     bool
	}{
		{
			name:       "No update types",
			origDriver: &snapshotDeleteStateTestDriver{state: origState},
			carried:    true,
		},
		{
			name:        "Password changed",
			origDriver:  &snapshotDeleteStateTestDriver{state: origState},
			updateTypes: []uint32{storage.PasswordChange},
			carried:     true,
		},
		{
			name:        "SVM changed",
			origDriver:  &snapshotDeleteStateTestDriver{state: origState},
			updateTypes: []uint32{storage.SVMChange},
		},
		{
			name:        "cloneSplitDelay changed",
			origDriver:  &snapshotDeleteStateTestDriver{state: origState},
			updateTypes: []uint32{storage.CloneSplitDelayChange},
		},
		{
			name:       "Original driver has no state",
			origDriver: &snapshotDeleteStateTestDriver{},
		},
		{
			name:       "Original driver is not a carrier",
			origDriver: struct{ storage.Driver }{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			originalBackend := storage.NewTestStorageBackend()
			originalBackend.SetDriver(tt.origDriver)

			newState := &sync.Map{}
			newDriver := &snapshotDeleteStateTestDriver{state: newState}
			backend := storage.NewTestStorageBackend()
			backend.SetDriver(newDriver)

			carrySnapshotDeleteState(context.Background(), originalBackend, backend, roaring.BitmapOf(tt.updateTypes...))

			expected := newState
			if tt.carried {
				expected = origState
			}
			assert.Same(t, expected, newDriver.state)
		})
	}
}
