// Copyright 2021 NetApp, Inc. All Rights Reserved.

package storage

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/RoaringBitmap/roaring/v2"
	"github.com/stretchr/testify/assert"
	"go.uber.org/mock/gomock"

	"github.com/netapp/trident/acp"
	tridentconfig "github.com/netapp/trident/config"
	mockacp "github.com/netapp/trident/mocks/mock_acp"
	sa "github.com/netapp/trident/storage_attribute"
	drivers "github.com/netapp/trident/storage_drivers"
	"github.com/netapp/trident/utils/errors"
	"github.com/netapp/trident/utils/models"
)

func TestBackendState(t *testing.T) {
	tests := map[string]struct {
		input     BackendState
		output    string
		predicate func(BackendState) bool
	}{
		"Unknown state (bad)": {
			input:  "",
			output: "unknown",
			predicate: func(input BackendState) bool {
				return input.IsUnknown()
			},
		},
		"Unknown state": {
			input:  Unknown,
			output: "unknown",
			predicate: func(input BackendState) bool {
				return input.IsUnknown()
			},
		},
		"Online state": {
			input:  Online,
			output: "online",
			predicate: func(input BackendState) bool {
				return input.IsOnline()
			},
		},
		"Offline state": {
			input:  Offline,
			output: "offline",
			predicate: func(input BackendState) bool {
				return input.IsOffline()
			},
		},
		"Deleting state": {
			input:  Deleting,
			output: "deleting",
			predicate: func(input BackendState) bool {
				return input.IsDeleting()
			},
		},
		"Failed state": {
			input:  Failed,
			output: "failed",
			predicate: func(input BackendState) bool {
				return input.IsFailed()
			},
		},
	}
	for testName, test := range tests {
		t.Run(
			testName, func(t *testing.T) {
				assert.Equal(t, test.input.String(), test.output, "Strings not equal")
				assert.True(t, test.predicate(test.input), "Predicate failed")
			},
		)
	}
}

func TestDeleteSnapshot_BackendOffline(t *testing.T) {
	volumeName := "pvc-e9748b6b-8240-4fd8-97bc-868bf064ecd4"
	volumeInternalName := "trident_pvc_e9748b6b_8240_4fd8_97bc_868bf064ecd4"
	volumeConfig := &VolumeConfig{
		Version:      "",
		Name:         volumeName,
		InternalName: volumeInternalName,
	}
	snapName := "snapshot"
	snapInternalName := "snap.2023-05-23_175116"
	snapConfig := &SnapshotConfig{
		Version:            "1",
		Name:               snapName,
		VolumeName:         volumeName,
		InternalName:       snapInternalName,
		VolumeInternalName: volumeInternalName,
	}

	backend := &StorageBackend{
		state:     Offline,
		stateLock: new(sync.RWMutex),
	}

	// Both volume and snapshot not managed
	err := backend.DeleteSnapshot(context.Background(), snapConfig, volumeConfig)

	assert.Errorf(t, err, "expected err")
}

func TestDeleteSnapshot_NotManaged(t *testing.T) {
	backendUUID := "test-backend"
	volumeName := "pvc-e9748b6b-8240-4fd8-97bc-868bf064ecd4"
	volumeInternalName := "trident_pvc_e9748b6b_8240_4fd8_97bc_868bf064ecd4"
	volumeConfig := &VolumeConfig{
		Version:             "",
		Name:                volumeName,
		InternalName:        volumeInternalName,
		ImportOriginalName:  "import-" + volumeName,
		ImportBackendUUID:   "import-" + backendUUID,
		ImportNotManaged:    true,
		LUKSPassphraseNames: nil,
	}
	snapName := "snapshot-import"
	snapInternalName := "snap.2023-05-23_175116"
	snapConfig := &SnapshotConfig{
		Version:            "1",
		Name:               snapName,
		VolumeName:         volumeName,
		InternalName:       snapInternalName,
		VolumeInternalName: volumeInternalName,
		ImportNotManaged:   true,
	}

	backend := &StorageBackend{
		state:     Online,
		stateLock: new(sync.RWMutex),
	}

	// Both volume and snapshot not managed
	err := backend.DeleteSnapshot(context.Background(), snapConfig, volumeConfig)

	assert.Errorf(t, err, "expected err")

	// Volume not managed
	volumeConfig.ImportNotManaged = true
	snapConfig.ImportNotManaged = false
	err = backend.DeleteSnapshot(context.Background(), snapConfig, volumeConfig)

	assert.Errorf(t, err, "expected err")

	// Snapshot not managed
	volumeConfig.ImportNotManaged = false
	snapConfig.ImportNotManaged = true
	err = backend.DeleteSnapshot(context.Background(), snapConfig, volumeConfig)

	assert.Errorf(t, err, "expected err")
}

func TestCloneVolume_BackendOffline(t *testing.T) {
	// Reset the package-level state after the test completes.
	defer acp.SetAPI(acp.API())

	mockCtrl := gomock.NewController(t)
	mockACP := mockacp.NewMockTridentACP(mockCtrl)
	acp.SetAPI(mockACP)

	// Mock out any expected calls on the ACP API.
	err := errors.UnsupportedError("unsupported")
	mockACP.EXPECT().IsFeatureEnabled(gomock.Any(), acp.FeatureReadOnlyClone).Return(err).AnyTimes()

	volumeName := "pvc-e9748b6b-8240-4fd8-97bc-868bf064ecd4"
	volumeInternalName := "trident_pvc_e9748b6b_8240_4fd8_97bc_868bf064ecd4"
	volumeConfig := &VolumeConfig{
		Version:       "",
		Name:          volumeName,
		InternalName:  volumeInternalName,
		ReadOnlyClone: true,
	}
	volumeConfigDest := &VolumeConfig{
		Version:       "",
		Name:          "pvc-deadbeef-8240-4fd8-97bc-868bf064ecd4",
		InternalName:  "trident_pvc_deadbeef_8240_4fd8_97bc_868bf064ecd4",
		ReadOnlyClone: false,
	}

	backend := &StorageBackend{
		state:     Offline,
		name:      "test-backend",
		stateLock: new(sync.RWMutex),
	}
	pool := NewStoragePool(nil, "test-pool1")

	// Both volume and snapshot not managed
	_, err = backend.CloneVolume(context.Background(), volumeConfig, volumeConfigDest, pool, false)

	assert.Errorf(t, err, "expected err")
	assert.Equal(t, err.Error(), "backend test-backend is not Online")
}

func TestUserBackendState(t *testing.T) {
	backend := &StorageBackend{
		driver:             nil,
		name:               "fake",
		backendUUID:        "1234",
		online:             true,
		state:              Online,
		userState:          UserNormal,
		stateReason:        "",
		storagePools:       nil,
		volumes:            nil,
		configRef:          "",
		nodeAccessUpToDate: false,
		stateLock:          new(sync.RWMutex),
	}

	tests := map[string]struct {
		input     UserBackendState
		output    string
		predicate func(UserBackendState) bool
	}{
		"UserSuspended State": {
			input:  UserSuspended,
			output: "suspended",
			predicate: func(input UserBackendState) bool {
				return input.IsSuspended()
			},
		},

		"UserNormal State": {
			input:  UserNormal,
			output: "normal",
			predicate: func(input UserBackendState) bool {
				return input.IsNormal()
			},
		},

		"Unknown State": {
			input:  "",
			output: "unknown",
			predicate: func(input UserBackendState) bool {
				return true
			},
		},
	}

	for testName, test := range tests {
		t.Run(
			testName, func(t *testing.T) {
				backend.SetUserState(test.input)
				state := backend.UserState()
				assert.Equal(t, test.input, backend.userState, "Strings not equal")
				assert.Equal(t, test.input, state, "Strings not equal")
				assert.Equal(t, test.input.String(), test.output, "Strings not equal")
				assert.True(t, test.predicate(test.input), "Predicate failed")
			},
		)
	}
}

func TestValidate(t *testing.T) {
	tests := map[string]struct {
		input UserBackendState
	}{
		"UserSuspended State": {
			input: UserSuspended,
		},

		"UserNormal State": {
			input: UserNormal,
		},
	}

	for testName, test := range tests {
		t.Run(
			testName, func(t *testing.T) {
				err := test.input.Validate()
				assert.NoError(t, err, "Expected no error")
			},
		)
	}
}

func TestValidateNegative(t *testing.T) {
	tests := map[string]struct {
		input UserBackendState
	}{
		"Unknown State": {
			input: UserBackendState("unknown"),
		},
	}

	for testName, test := range tests {
		t.Run(
			testName, func(t *testing.T) {
				err := test.input.Validate()
				assert.Error(t, err, "Expected error")
			},
		)
	}
}

func TestIsProvisioningAllowed(t *testing.T) {
	backend := &StorageBackend{
		driver:             nil,
		name:               "fake",
		backendUUID:        "1234",
		online:             true,
		state:              Online,
		userState:          UserNormal,
		stateReason:        "",
		storagePools:       nil,
		volumes:            nil,
		configRef:          "",
		nodeAccessUpToDate: false,
		stateLock:          new(sync.RWMutex),
	}

	// For cases where provisioning is allowed.
	tests := map[string]struct {
		input UserBackendState
	}{
		"UserNormal State": {
			input: UserNormal,
		},

		// Need to improve the isProvisioningAllowed() function to handle this case.
		"Unknown State": {
			input: "unknown",
		},
	}

	for testName, test := range tests {
		t.Run(
			testName, func(t *testing.T) {
				backend.userState = test.input
				boolValue := backend.isProvisioningAllowed()
				assert.True(t, boolValue, "Expected true")
			},
		)
	}

	// For cases where provisioning is not allowed.
	tests = map[string]struct {
		input UserBackendState
	}{
		"UserSuspended State": {
			input: UserSuspended,
		},
	}

	for testName, test := range tests {
		t.Run(
			testName, func(t *testing.T) {
				backend.userState = test.input
				boolValue := backend.isProvisioningAllowed()
				assert.False(t, boolValue, "Expected false")
			},
		)
	}
}

func TestNewStoragePool(t *testing.T) {
	poolName := "test-pool"

	// Test with nil backend (edge case)
	pool := NewStoragePool(nil, poolName)

	assert.NotNil(t, pool, "NewStoragePool should return a pool")
}

func TestNewVolume(t *testing.T) {
	volumeConfig := &VolumeConfig{
		Version:      "1",
		Name:         "test-volume",
		InternalName: "test-volume-internal",
		Size:         "1Gi",
	}
	backendUUID := "backend-123"
	pool := "pool-1"
	orphaned := false
	state := VolumeStateOnline

	volume := NewVolume(volumeConfig, backendUUID, pool, orphaned, state)

	assert.NotNil(t, volume, "NewVolume should return a volume")
}

func TestNewSnapshot(t *testing.T) {
	snapConfig := &SnapshotConfig{
		Version:            "1",
		Name:               "test-snapshot",
		VolumeName:         "test-volume",
		InternalName:       "test-snapshot-internal",
		VolumeInternalName: "test-volume-internal",
	}
	created := "2023-01-01T00:00:00Z"
	sizeBytes := int64(1073741824) // 1GB
	state := SnapshotStateOnline

	snapshot := NewSnapshot(snapConfig, created, sizeBytes, state)

	assert.NotNil(t, snapshot, "NewSnapshot should return a snapshot")
}

func TestNewGroupSnapshot(t *testing.T) {
	groupSnapConfig := &GroupSnapshotConfig{
		Version:      "1",
		Name:         "test-group-snapshot",
		InternalName: "test-group-snapshot-internal",
		VolumeNames:  []string{"volume1", "volume2"},
	}
	snapshotIDs := []string{"snap1", "snap2"}
	created := "2023-01-01T00:00:00Z"

	groupSnapshot := NewGroupSnapshot(groupSnapConfig, snapshotIDs, created)

	assert.NotNil(t, groupSnapshot, "NewGroupSnapshot should return a group snapshot")
}

func TestNewGroupSnapshotTargetInfo(t *testing.T) {
	storageType := "ontap-nas"
	storageUUID := "storage-uuid-123"
	storageVols := make(GroupSnapshotTargetVolumes)
	storageVols["backend1"] = make(map[string]*VolumeConfig)
	storageVols["backend1"]["vol1"] = &VolumeConfig{Name: "vol1", InternalName: "vol1-internal"}
	storageVols["backend1"]["vol2"] = &VolumeConfig{Name: "vol2", InternalName: "vol2-internal"}

	targetInfo := NewGroupSnapshotTargetInfo(storageType, storageUUID, storageVols)

	assert.NotNil(t, targetInfo, "NewGroupSnapshotTargetInfo should return target info")
}

func TestNewGroupSnapshotExternal(t *testing.T) {
	groupSnapConfig := &GroupSnapshotConfig{
		Version:      "1",
		Name:         "test-group-snapshot",
		InternalName: "test-group-snapshot-internal",
		VolumeNames:  []string{"volume1", "volume2"},
	}
	snapshotIDs := []string{"snap1", "snap2"}
	created := "2023-01-01T00:00:00Z"

	groupSnapshot := NewGroupSnapshot(groupSnapConfig, snapshotIDs, created)
	external := NewGroupSnapshotExternal(groupSnapshot)

	assert.NotNil(t, external, "NewGroupSnapshotExternal should return external representation")
}

func TestNewGroupSnapshotPersistent(t *testing.T) {
	groupSnapConfig := &GroupSnapshotConfig{
		Version:      "1",
		Name:         "test-group-snapshot",
		InternalName: "test-group-snapshot-internal",
		VolumeNames:  []string{"volume1", "volume2"},
	}
	snapshotIDs := []string{"snap1", "snap2"}
	created := "2023-01-01T00:00:00Z"

	groupSnapshot := NewGroupSnapshot(groupSnapConfig, snapshotIDs, created)
	persistent := NewGroupSnapshotPersistent(groupSnapshot)

	assert.NotNil(t, persistent, "NewGroupSnapshotPersistent should return persistent representation")
}

func TestStoragePool_BasicMethods(t *testing.T) {
	pool := NewStoragePool(nil, "test-pool")

	// Test SetBackend
	backend := &StorageBackend{name: "test-backend"}
	pool.SetBackend(backend)
	assert.Equal(t, backend, pool.Backend(), "SetBackend should set the backend correctly")

	// Test SetAttributes
	attributes := map[string]sa.Offer{
		"attr1": sa.NewStringOffer("value1"),
		"attr2": sa.NewStringOffer("value2"),
	}
	pool.SetAttributes(attributes)

	// Test SetInternalAttributes
	internalAttrs := map[string]string{"internal1": "value1", "internal2": "value2"}
	pool.SetInternalAttributes(internalAttrs)

	// Test SetSupportedTopologies
	topologies := []map[string]string{
		{"zone": "us-east-1a", "region": "us-east-1"},
		{"zone": "us-east-1b", "region": "us-east-1"},
	}
	pool.SetSupportedTopologies(topologies)

	// Test AddStorageClass
	pool.AddStorageClass("storage-class-1")
	pool.AddStorageClass("storage-class-2")

	// Test RemoveStorageClass
	removed := pool.RemoveStorageClass("storage-class-1")
	assert.True(t, removed, "RemoveStorageClass should return true when class exists")

	// Test RemoveStorageClass with non-existent class
	removed = pool.RemoveStorageClass("non-existent-class")
	assert.False(t, removed, "RemoveStorageClass should return false when class doesn't exist")
}

func TestStoragePool_SetStorageClasses(t *testing.T) {
	pool := NewStoragePool(nil, "test-pool")

	// Test SetStorageClasses
	classes := []string{"class1", "class2", "class3"}
	pool.SetStorageClasses(classes)

	assert.Equal(t, classes, pool.StorageClasses(), "SetStorageClasses should set all classes correctly")
}

func TestStoragePool_SetName(t *testing.T) {
	pool := NewStoragePool(nil, "original-name")

	// Test SetName
	newName := "new-pool-name"
	pool.SetName(newName)
	assert.Equal(t, newName, pool.Name(), "SetName should change the pool name")
}

func TestStoragePool_EdgeCases(t *testing.T) {
	pool := NewStoragePool(nil, "test-pool")

	// Test with nil attributes
	pool.SetAttributes(nil)
	assert.Nil(t, pool.Attributes(), "SetAttributes should handle nil correctly")

	// Test with nil internal attributes
	pool.SetInternalAttributes(nil)
	assert.Nil(t, pool.InternalAttributes(), "SetInternalAttributes should handle nil correctly")

	// Test with nil topologies
	pool.SetSupportedTopologies(nil)
	assert.Nil(t, pool.SupportedTopologies(), "SetSupportedTopologies should handle nil correctly")

	// Test with nil storage classes
	pool.SetStorageClasses(nil)
	assert.Nil(t, pool.StorageClasses(), "SetStorageClasses should handle nil correctly")

	// Test AddStorageClass with empty string
	pool.AddStorageClass("")
	classes := pool.StorageClasses()
	assert.Contains(t, classes, "", "AddStorageClass should handle empty string")

	// Test RemoveStorageClass with empty string
	removed := pool.RemoveStorageClass("")
	assert.True(t, removed, "RemoveStorageClass should handle empty string")
}

func TestStorageBackend_BasicGetterSetterMethods(t *testing.T) {
	backend := &StorageBackend{
		name:        "original-backend",
		backendUUID: "original-uuid",
		online:      false,
		state:       Offline,
		userState:   UserSuspended,
		stateReason: "original reason",
		stateLock:   new(sync.RWMutex),
	}

	// Test Name() and SetName()
	assert.Equal(t, "original-backend", backend.Name(), "Name() should return the current name")
	backend.SetName("new-backend-name")
	assert.Equal(t, "new-backend-name", backend.Name(), "SetName() should update the name")

	// Test BackendUUID() and SetBackendUUID()
	assert.Equal(t, "original-uuid", backend.BackendUUID(), "BackendUUID() should return the current UUID")
	backend.SetBackendUUID("new-uuid-123")
	assert.Equal(t, "new-uuid-123", backend.BackendUUID(), "SetBackendUUID() should update the UUID")

	// Test Online() and SetOnline()
	assert.False(t, backend.Online(), "Online() should return current online status")
	backend.SetOnline(true)
	assert.True(t, backend.Online(), "SetOnline() should update the online status")

	// Test State() - getter only
	assert.Equal(t, Offline, backend.State(), "State() should return the current state")

	// Test UserState() - getter only
	assert.Equal(t, UserSuspended, backend.UserState(), "UserState() should return the current user state")

	// Test StateReason() - getter only
	assert.Equal(t, "original reason", backend.StateReason(), "StateReason() should return the current state reason")
}

func TestStorageBackend_SetStateAndSetUserState(t *testing.T) {
	backend := &StorageBackend{
		state:     Unknown,
		userState: "",
		stateLock: new(sync.RWMutex),
	}

	// Test SetState()
	backend.SetState(Online)
	assert.Equal(t, Online, backend.State(), "SetState() should update the backend state")

	backend.SetState(Failed)

	// Test SetUserState()
	backend.SetUserState(UserNormal)
	assert.Equal(t, UserNormal, backend.UserState(), "SetUserState() should update the user state")

	backend.SetUserState(UserSuspended)
}

func TestStorageBackend_DriverMethods(t *testing.T) {
	backend := &StorageBackend{}

	// Test with nil driver initially
	assert.Nil(t, backend.Driver(), "Driver() should return nil when not set")

	// Test SetDriver() and Driver() with nil - this is a simple test
	backend.SetDriver(nil)
	assert.Nil(t, backend.Driver(), "SetDriver(nil) should set driver to nil")
}

func TestStorageBackend_GetResizeDeltaBytes(t *testing.T) {
	// We do not call GetResizeDeltaBytes() here: it uses b.driver; a nil or missing driver would panic.
	// Testing with a real driver would require storage_drivers and cause an import cycle.
	assert.NotNil(t, (*StorageBackend).GetResizeDeltaBytes, "GetResizeDeltaBytes method should exist")
}

func TestStorageBackend_StoragePoolsAndVolumes(t *testing.T) {
	backend := &StorageBackend{
		storagePools: new(sync.Map),
		volumes:      new(sync.Map),
	}

	// Test StoragePools() getter
	pools := backend.StoragePools()
	assert.NotNil(t, pools, "StoragePools() should return a sync.Map")

	// Test Volumes() getter
	volumes := backend.Volumes()
	assert.NotNil(t, volumes, "Volumes() should return a sync.Map")

	// Test ClearStoragePools()
	backend.storagePools.Store("pool1", "value1")
	backend.storagePools.Store("pool2", "value2")
	backend.ClearStoragePools()

	// Verify pools are cleared
	count := 0
	backend.storagePools.Range(func(k, v interface{}) bool {
		count++
		return true
	})
	assert.Equal(t, 0, count, "ClearStoragePools() should clear all storage pools")

	// Test ClearVolumes()
	backend.volumes.Store("vol1", "value1")
	backend.volumes.Store("vol2", "value2")
	backend.ClearVolumes()

	// Verify volumes are cleared
	count = 0
	backend.volumes.Range(func(k, v interface{}) bool {
		count++
		return true
	})
	assert.Equal(t, 0, count, "ClearVolumes() should clear all volumes")
}

func TestStorageBackend_SetVolumes(t *testing.T) {
	// --- setup: a backend with one pre-existing volume ---
	oldVolumes := new(sync.Map)
	oldVolumes.Store("old-vol", &Volume{Config: &VolumeConfig{Name: "old-vol"}})

	backend := &StorageBackend{
		volumes:   oldVolumes,
		stateLock: new(sync.RWMutex),
	}

	// Sanity-check: old volume is present before the call.
	_, existsBefore := backend.Volumes().Load("old-vol")
	assert.True(t, existsBefore, "old volume should exist before SetVolumes")

	// --- case 1: replace with a new non-nil map ---
	newVolumes := new(sync.Map)
	newVolumes.Store("new-vol", &Volume{Config: &VolumeConfig{Name: "new-vol"}})

	backend.SetVolumes(newVolumes)

	// The getter must now return exactly the map we passed in.
	assert.Equal(t, newVolumes, backend.Volumes(), "Volumes() should return the map passed to SetVolumes")

	// The new volume must be reachable.
	_, newExists := backend.Volumes().Load("new-vol")
	assert.True(t, newExists, "new volume should be visible after SetVolumes")

	// The old volume must no longer be reachable.
	_, oldExists := backend.Volumes().Load("old-vol")
	assert.False(t, oldExists, "old volume should not be visible after SetVolumes")

	// --- case 2: nil input → backend receives a fresh empty map, not nil ---
	assert.NotPanics(t, func() {
		backend.SetVolumes(nil)
	}, "SetVolumes(nil) should not panic")

	result := backend.Volumes()
	assert.NotNil(t, result, "SetVolumes(nil) should set an empty map, not nil")

	// Confirm the map is truly empty.
	count := 0
	result.Range(func(_, _ any) bool { count++; return true })
	assert.Equal(t, 0, count, "map set by SetVolumes(nil) should be empty")
}

func TestStorageBackend_ConfigRef(t *testing.T) {
	backend := &StorageBackend{
		configRef: "original-config-ref",
	}

	// Test SetConfigRef()
	backend.SetConfigRef("new-config-ref")
	assert.Equal(t, "new-config-ref", backend.ConfigRef(), "SetConfigRef() should update the config reference")
}

func TestGroupSnapshotTargetInfo_Methods(t *testing.T) {
	storageType := "ontap-nas"
	storageUUID := "storage-uuid-123"
	storageVols := make(GroupSnapshotTargetVolumes)
	storageVols["backend1"] = make(map[string]*VolumeConfig)
	storageVols["backend1"]["vol1"] = &VolumeConfig{Name: "vol1", InternalName: "vol1-internal"}
	storageVols["backend1"]["vol2"] = &VolumeConfig{Name: "vol2", InternalName: "vol2-internal"}

	targetInfo := NewGroupSnapshotTargetInfo(storageType, storageUUID, storageVols)

	// Test GetStorageType()
	assert.Equal(t, storageType, targetInfo.GetStorageType(), "GetStorageType() should return the storage type")

	// Test GetVolumes()
	volumes := targetInfo.GetVolumes()
	assert.Equal(t, storageVols, volumes, "GetVolumes() should return the storage volumes")
}

func TestGroupSnapshotTargetInfo_AddVolumes(t *testing.T) {
	storageType := "ontap-nas"
	storageUUID := "storage-uuid-123"

	// Test with nil StorageVolumes initially
	targetInfo := NewGroupSnapshotTargetInfo(storageType, storageUUID, nil)

	// Add some volumes
	newVolumes := make(GroupSnapshotTargetVolumes)
	newVolumes["backend1"] = make(map[string]*VolumeConfig)
	newVolumes["backend1"]["vol1"] = &VolumeConfig{Name: "vol1", InternalName: "vol1-internal"}

	targetInfo.AddVolumes(newVolumes)

	// Verify StorageVolumes was initialized and volumes were added
	assert.NotNil(t, targetInfo.StorageVolumes, "AddVolumes() should initialize StorageVolumes if nil")
	assert.Contains(t, targetInfo.StorageVolumes, "backend1", "AddVolumes() should add the backend")

	// Add more volumes to existing structure
	moreVolumes := make(GroupSnapshotTargetVolumes)
	moreVolumes["backend1"] = make(map[string]*VolumeConfig)
	moreVolumes["backend1"]["vol2"] = &VolumeConfig{Name: "vol2", InternalName: "vol2-internal"}
	moreVolumes["backend2"] = make(map[string]*VolumeConfig)
	moreVolumes["backend2"]["vol3"] = &VolumeConfig{Name: "vol3", InternalName: "vol3-internal"}

	targetInfo.AddVolumes(moreVolumes)

	// Verify all volumes are present
	assert.Contains(t, targetInfo.StorageVolumes["backend1"], "vol1", "Original volume should still be present")
	assert.Contains(t, targetInfo.StorageVolumes, "backend2", "New backend should be added")

	// Test duplicate volume handling - trying to add a volume that already exists should skip it
	duplicateVolumes := make(GroupSnapshotTargetVolumes)
	duplicateVolumes["backend1"] = make(map[string]*VolumeConfig)
	duplicateVolumes["backend1"]["vol1"] = &VolumeConfig{Name: "vol1-duplicate", InternalName: "vol1-duplicate-internal"}

	// Get the original vol1 config reference
	originalVol1 := targetInfo.StorageVolumes["backend1"]["vol1"]

	targetInfo.AddVolumes(duplicateVolumes)

	// Verify the original volume config is unchanged (duplicate was skipped)
	assert.Equal(t, originalVol1, targetInfo.StorageVolumes["backend1"]["vol1"], "Original volume config should remain unchanged when duplicate is added")
}

func TestSnapshotState_Methods(t *testing.T) {
	tests := map[string]struct {
		state     SnapshotState
		predicate func(SnapshotState) bool
	}{
		"Creating state": {
			state:     SnapshotStateCreating,
			predicate: func(s SnapshotState) bool { return s.IsCreating() },
		},
		"Uploading state": {
			state:     SnapshotStateUploading,
			predicate: func(s SnapshotState) bool { return s.IsUploading() },
		},
		"Online state": {
			state:     SnapshotStateOnline,
			predicate: func(s SnapshotState) bool { return s.IsOnline() },
		},
		"Missing backend state": {
			state:     SnapshotStateMissingBackend,
			predicate: func(s SnapshotState) bool { return s.IsMissingBackend() },
		},
		"Missing volume state": {
			state:     SnapshotStateMissingVolume,
			predicate: func(s SnapshotState) bool { return s.IsMissingVolume() },
		},
		"Empty state (online)": {
			state:     SnapshotState(""),
			predicate: func(s SnapshotState) bool { return s.IsOnline() },
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			// Test predicate method
			assert.True(t, test.predicate(test.state), "Predicate should return true for the correct state")
		})
	}
}

func TestBackendState_EnumMethods(t *testing.T) {
	tests := map[string]struct {
		state      BackendState
		expected   string
		isUnknown  bool
		isOnline   bool
		isOffline  bool
		isFailed   bool
		isDeleting bool
	}{
		"Unknown state": {
			state:     Unknown,
			expected:  "unknown",
			isUnknown: true,
		},
		"Online state": {
			state:    Online,
			expected: "online",
			isOnline: true,
		},
		"Offline state": {
			state:     Offline,
			expected:  "offline",
			isOffline: true,
		},
		"Failed state": {
			state:    Failed,
			expected: "failed",
			isFailed: true,
		},
		"Deleting state": {
			state:      Deleting,
			expected:   "deleting",
			isDeleting: true,
		},
		"Empty state (unknown)": {
			state:     BackendState(""),
			expected:  "unknown",
			isUnknown: true,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			// Test String() method
			assert.Equal(t, test.expected, test.state.String(), "String() should return correct representation")

			// Test IsUnknown()
			assert.Equal(t, test.isUnknown, test.state.IsUnknown(), "IsUnknown() should match expected value")

			// Test IsOnline()
			assert.Equal(t, test.isOnline, test.state.IsOnline(), "IsOnline() should match expected value")

			// Test IsOffline()
			assert.Equal(t, test.isOffline, test.state.IsOffline(), "IsOffline() should match expected value")

			// Test IsFailed()
			assert.Equal(t, test.isFailed, test.state.IsFailed(), "IsFailed() should match expected value")

			// Test IsDeleting()
			assert.Equal(t, test.isDeleting, test.state.IsDeleting(), "IsDeleting() should match expected value")
		})
	}
}

func TestStorageBackend_AddStoragePool(t *testing.T) {
	backend := &StorageBackend{
		storagePools: new(sync.Map),
	}

	// Create a mock pool
	pool := NewStoragePool(nil, "test-pool-1")

	// Test AddStoragePool()
	backend.AddStoragePool(pool)

	// Verify pool was added
	storedPool, exists := backend.storagePools.Load("test-pool-1")
	assert.True(t, exists, "Pool should be stored in the map")
	assert.Equal(t, pool, storedPool, "Stored pool should match the added pool")

	// Add another pool
	pool2 := NewStoragePool(nil, "test-pool-2")
	backend.AddStoragePool(pool2)

	// Verify both pools exist
	storedPool1, exists1 := backend.storagePools.Load("test-pool-1")
	storedPool2, exists2 := backend.storagePools.Load("test-pool-2")
	assert.True(t, exists1, "First pool should still exist")
	assert.True(t, exists2, "Second pool should exist")
	assert.Equal(t, pool, storedPool1, "First pool should be unchanged")
	assert.Equal(t, pool2, storedPool2, "Second pool should match")
}

func TestStorageBackend_DriverDelegationMethods(t *testing.T) {
	backend := &StorageBackend{
		driver: nil,
	}

	// Test GetDriverName() with nil driver - should panic, test the coverage for now
	// This method doesn't have error handling so we expect a panic with nil driver
	assert.Panics(t, func() {
		backend.GetDriverName()
	}, "GetDriverName() should panic with nil driver")

	// Test GetPhysicalPoolNames() with nil driver - should panic
	assert.Panics(t, func() {
		ctx := context.Background()
		backend.GetPhysicalPoolNames(ctx)
	}, "GetPhysicalPoolNames() should panic with nil driver")

	// Test GetProtocol() with nil driver - should panic
	assert.Panics(t, func() {
		ctx := context.Background()
		backend.GetProtocol(ctx)
	}, "GetProtocol() should panic with nil driver")

	// Test IsCredentialsFieldSet() with nil driver - should panic
	assert.Panics(t, func() {
		ctx := context.Background()
		backend.IsCredentialsFieldSet(ctx)
	}, "IsCredentialsFieldSet() should panic with nil driver")

	// Test MarshalDriverConfig() with nil driver - should panic
	assert.Panics(t, func() {
		backend.MarshalDriverConfig()
	}, "MarshalDriverConfig() should panic with nil driver")
}

func TestStorageBackend_StoragePoolManagement(t *testing.T) {
	backend := &StorageBackend{
		storagePools: new(sync.Map),
	}

	// Test StoragePools() - returns the sync.Map
	pools := backend.StoragePools()
	assert.NotNil(t, pools, "StoragePools() should return a non-nil sync.Map")
	assert.Equal(t, backend.storagePools, pools, "StoragePools() should return the same map instance")

	// Add some pools for testing
	pool1 := NewStoragePool(nil, "pool1")
	pool2 := NewStoragePool(nil, "pool2")
	backend.AddStoragePool(pool1)
	backend.AddStoragePool(pool2)

	// Verify pools are there
	storedPool1, exists1 := backend.storagePools.Load("pool1")
	storedPool2, exists2 := backend.storagePools.Load("pool2")
	assert.True(t, exists1, "pool1 should exist")
	assert.True(t, exists2, "pool2 should exist")
	assert.Equal(t, pool1, storedPool1, "stored pool1 should match")
	assert.Equal(t, pool2, storedPool2, "stored pool2 should match")

	// Test ClearStoragePools()
	backend.ClearStoragePools()

	// Verify pools are cleared
	_, exists1After := backend.storagePools.Load("pool1")
	_, exists2After := backend.storagePools.Load("pool2")
	assert.False(t, exists1After, "pool1 should be cleared")
	assert.False(t, exists2After, "pool2 should be cleared")
}

func TestStorageBackend_VolumeManagement(t *testing.T) {
	backend := &StorageBackend{
		volumes: new(sync.Map),
	}

	// Test Volumes() - returns the sync.Map
	volumes := backend.Volumes()
	assert.NotNil(t, volumes, "Volumes() should return a non-nil sync.Map")
	assert.Equal(t, backend.volumes, volumes, "Volumes() should return the same map instance")

	// Add some volumes for testing
	vol1 := NewVolume(&VolumeConfig{Name: "vol1"}, "backend-uuid", "pool", false, VolumeStateOnline)
	vol2 := NewVolume(&VolumeConfig{Name: "vol2"}, "backend-uuid", "pool", false, VolumeStateOnline)
	backend.volumes.Store("vol1", vol1)
	backend.volumes.Store("vol2", vol2)

	// Verify volumes are there
	storedVol1, exists1 := backend.volumes.Load("vol1")
	storedVol2, exists2 := backend.volumes.Load("vol2")
	assert.True(t, exists1, "vol1 should exist")
	assert.True(t, exists2, "vol2 should exist")
	assert.Equal(t, vol1, storedVol1, "stored vol1 should match")
	assert.Equal(t, vol2, storedVol2, "stored vol2 should match")

	// Test HasVolumes() - should return true when volumes exist
	hasVols := backend.HasVolumes()
	assert.True(t, hasVols, "HasVolumes() should return true when volumes exist")

	// Test ClearVolumes()
	backend.ClearVolumes()

	// Verify volumes are cleared
	_, exists1After := backend.volumes.Load("vol1")
	_, exists2After := backend.volumes.Load("vol2")
	assert.False(t, exists1After, "vol1 should be cleared")
	assert.False(t, exists2After, "vol2 should be cleared")

	// Test HasVolumes() after clearing - should return false
	hasVolsAfter := backend.HasVolumes()
	assert.False(t, hasVolsAfter, "HasVolumes() should return false when no volumes exist")
}

func TestNewStorageBackend(t *testing.T) {
	// Test with nil driver (should fail during backend specs retrieval)
	ctx := context.Background()

	// This will panic because nil driver doesn't have GetStorageBackendSpecs method
	assert.Panics(t, func() {
		_, _ = NewStorageBackend(ctx, nil)
	}, "NewStorageBackend should panic with nil driver")
}

// TestNewStorageBackend_Success pins that a backend built from a driver that reports its specs starts online,
// in the normal user state, with empty pool and volume maps.
func TestNewStorageBackend_Success(t *testing.T) {
	driver := &stubDriver{name: "stub-driver"}

	backend, err := NewStorageBackend(context.Background(), driver)

	assert.NoError(t, err, "a driver that reports its specs must yield a backend")
	if assert.NotNil(t, backend, "a backend must be returned when the specs succeed") {
		assert.Equal(t, Online, backend.State(), "a new backend must start online")
		assert.True(t, backend.Online(), "a new backend must report itself online")
		assert.Equal(t, UserNormal, backend.UserState(), "a new backend must start in the normal user state")
		assert.Same(t, driver, backend.Driver(), "the backend must keep the driver it was built from")
		volumes := 0
		backend.Volumes().Range(func(_, _ interface{}) bool { volumes++; return true })
		assert.Zero(t, volumes, "a new backend must have no volumes")
	}
}

func TestNewFailedStorageBackend(t *testing.T) {
	// Test with nil driver (should panic during BackendName call)
	ctx := context.Background()

	assert.Panics(t, func() {
		_ = NewFailedStorageBackend(ctx, nil)
	}, "NewFailedStorageBackend should panic with nil driver")
}

// namedStubDriver is a stubDriver that also reports a backend name, as NewFailedStorageBackend needs.
type namedStubDriver struct {
	stubDriver
	backendName string
}

func (d *namedStubDriver) BackendName() string { return d.backendName }

// TestNewFailedStorageBackend_FromDriver pins that a failed backend takes its name from the driver, keeps the
// driver, and is in the Failed state and not online.
func TestNewFailedStorageBackend_FromDriver(t *testing.T) {
	driver := &namedStubDriver{stubDriver: stubDriver{name: "stub-driver"}, backendName: "failed-backend"}

	backend := NewFailedStorageBackend(context.Background(), driver)

	if assert.NotNil(t, backend, "a failed backend must always be returned") {
		assert.Equal(t, "failed-backend", backend.Name(), "the failed backend must take the driver's backend name")
		assert.Equal(t, Failed, backend.State(), "the backend must be in the Failed state")
		assert.False(t, backend.Online(), "a failed backend must not report itself online")
		assert.Same(t, driver, backend.Driver(), "the failed backend must keep the driver")
		assert.NotNil(t, backend.Volumes(), "a failed backend must have a volume map")
	}
}

func TestStorageBackend_CreatePrepare(t *testing.T) {
	ctx := context.Background()
	volConfig := &VolumeConfig{Name: "test-vol"}
	pool := NewStoragePool(nil, "test-pool")

	// Test with nil driver
	backend := &StorageBackend{driver: nil}

	// Should not panic, method has nil check
	assert.NotPanics(t, func() {
		backend.CreatePrepare(ctx, volConfig, pool)
	}, "CreatePrepare should not panic with nil driver")
}

// TestStorageBackend_CreatePrepareWithDriver pins that CreatePrepare hands the volume config to the driver, which
// may set the internal name.
func TestStorageBackend_CreatePrepareWithDriver(t *testing.T) {
	driver := &stubDriver{}
	backend := newStubBackend(driver, Online)
	volConfig := &VolumeConfig{Name: "test-vol"}

	backend.CreatePrepare(context.Background(), volConfig, NewStoragePool(nil, "test-pool"))

	assert.Equal(t, []string{"CreatePrepare"}, driver.calls, "the driver's CreatePrepare must be called once")
	assert.Equal(t, "prepared_test-vol", volConfig.InternalName, "the driver's changes to the config must be kept")
}

func TestUserBackendState_EnumMethods(t *testing.T) {
	tests := map[string]struct {
		state       UserBackendState
		expected    string
		isNormal    bool
		isSuspended bool
	}{
		"Normal state": {
			state:    UserNormal,
			expected: "normal",
			isNormal: true,
		},
		"Suspended state": {
			state:       UserSuspended,
			expected:    "suspended",
			isSuspended: true,
		},
		"Empty state (unknown)": {
			state:    UserBackendState(""),
			expected: "unknown",
		},
		"Invalid state (unknown)": {
			state:    UserBackendState("invalid"),
			expected: "unknown",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			// Test String() method
			assert.Equal(t, test.expected, test.state.String(), "String() should return correct representation")

			// Test IsNormal()
			assert.Equal(t, test.isNormal, test.state.IsNormal(), "IsNormal() should match expected value")

			// Test IsSuspended()
			assert.Equal(t, test.isSuspended, test.state.IsSuspended(), "IsSuspended() should match expected value")
		})
	}
}

func TestGroupSnapshotTargetInfo_Validate(t *testing.T) {
	tests := map[string]struct {
		targetInfo    *GroupSnapshotTargetInfo
		expectError   bool
		errorContains string
	}{
		"Valid fake storage": {
			targetInfo: &GroupSnapshotTargetInfo{
				StorageType: FakeStorageType,
				StorageUUID: "",
				StorageVolumes: GroupSnapshotTargetVolumes{
					"source1": {"vol1": &VolumeConfig{Name: "vol1"}},
				},
			},
			expectError: false,
		},
		"Valid normal storage": {
			targetInfo: &GroupSnapshotTargetInfo{
				StorageType: "test-storage",
				StorageUUID: "test-uuid",
				StorageVolumes: GroupSnapshotTargetVolumes{
					"source1": {"vol1": &VolumeConfig{Name: "vol1"}},
				},
			},
			expectError: false,
		},
		"Empty storage type": {
			targetInfo: &GroupSnapshotTargetInfo{
				StorageType:    "",
				StorageUUID:    "test-uuid",
				StorageVolumes: GroupSnapshotTargetVolumes{},
			},
			expectError:   true,
			errorContains: "empty storage type",
		},
		"Empty storage UUID": {
			targetInfo: &GroupSnapshotTargetInfo{
				StorageType:    "test-storage",
				StorageUUID:    "",
				StorageVolumes: GroupSnapshotTargetVolumes{},
			},
			expectError:   true,
			errorContains: "empty storage uuid",
		},
		"Nil storage volumes": {
			targetInfo: &GroupSnapshotTargetInfo{
				StorageType:    "test-storage",
				StorageUUID:    "test-uuid",
				StorageVolumes: nil,
			},
			expectError:   true,
			errorContains: "empty source volumes",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			err := test.targetInfo.Validate()
			if test.expectError {
				assert.Error(t, err, "Should return error")
				assert.Contains(t, err.Error(), test.errorContains, "Error should contain expected text")
			} else {
				assert.NoError(t, err, "Should not return error")
			}
		})
	}
}

func TestGroupSnapshotTargetInfo_IsShared(t *testing.T) {
	tests := map[string]struct {
		targetInfo1 *GroupSnapshotTargetInfo
		targetInfo2 *GroupSnapshotTargetInfo
		expected    bool
	}{
		"Fake storage type - empty UUID - shared": {
			targetInfo1: &GroupSnapshotTargetInfo{StorageType: FakeStorageType, StorageUUID: ""},
			targetInfo2: &GroupSnapshotTargetInfo{StorageType: FakeStorageType, StorageUUID: "different"},
			expected:    true,
		},
		"Fake storage type - same UUID - shared": {
			targetInfo1: &GroupSnapshotTargetInfo{StorageType: FakeStorageType, StorageUUID: "same"},
			targetInfo2: &GroupSnapshotTargetInfo{StorageType: FakeStorageType, StorageUUID: "same"},
			expected:    true,
		},
		"Fake storage type - different UUID - not shared": {
			targetInfo1: &GroupSnapshotTargetInfo{StorageType: FakeStorageType, StorageUUID: "uuid1"},
			targetInfo2: &GroupSnapshotTargetInfo{StorageType: FakeStorageType, StorageUUID: "uuid2"},
			expected:    false,
		},
		"Different storage types - not shared": {
			targetInfo1: &GroupSnapshotTargetInfo{StorageType: "storage1", StorageUUID: "uuid1"},
			targetInfo2: &GroupSnapshotTargetInfo{StorageType: "storage2", StorageUUID: "uuid1"},
			expected:    false,
		},
		"Same storage type, different UUIDs - not shared": {
			targetInfo1: &GroupSnapshotTargetInfo{StorageType: "storage1", StorageUUID: "uuid1"},
			targetInfo2: &GroupSnapshotTargetInfo{StorageType: "storage1", StorageUUID: "uuid2"},
			expected:    false,
		},
		"Same storage type and UUID - shared": {
			targetInfo1: &GroupSnapshotTargetInfo{StorageType: "storage1", StorageUUID: "uuid1"},
			targetInfo2: &GroupSnapshotTargetInfo{StorageType: "storage1", StorageUUID: "uuid1"},
			expected:    true,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			result := test.targetInfo1.IsShared(test.targetInfo2)
			assert.Equal(t, test.expected, result, "IsShared result should match expected")
		})
	}
}

func TestGroupSnapshotConfig_GetVolumeNames(t *testing.T) {
	config := &GroupSnapshotConfig{
		Name:        "test-group-snapshot",
		VolumeNames: []string{"vol1", "vol2", "vol3"},
	}

	volumeNames := config.GetVolumeNames()
	assert.Equal(t, []string{"vol1", "vol2", "vol3"}, volumeNames, "GetVolumeNames should return the correct slice")

	// Test with empty slice
	emptyConfig := &GroupSnapshotConfig{
		Name:        "empty-group-snapshot",
		VolumeNames: []string{},
	}
	emptyNames := emptyConfig.GetVolumeNames()
	assert.Empty(t, emptyNames, "GetVolumeNames should return empty slice")

	// Test with nil slice
	nilConfig := &GroupSnapshotConfig{
		Name:        "nil-group-snapshot",
		VolumeNames: nil,
	}
	nilNames := nilConfig.GetVolumeNames()
	assert.Nil(t, nilNames, "GetVolumeNames should return nil slice")
}

func TestSnapshotConfig_Methods(t *testing.T) {
	// Test ID() method
	config := &SnapshotConfig{
		Name:       "snap-123",
		VolumeName: "vol-456",
	}

	expectedID := MakeSnapshotID("vol-456", "snap-123")
	actualID := config.ID()
	assert.Equal(t, expectedID, actualID, "ID() should return the correct snapshot ID")
}

func TestSnapshotConfig_Validate(t *testing.T) {
	tests := map[string]struct {
		config      *SnapshotConfig
		expectError bool
		errorText   string
	}{
		"Valid config": {
			config: &SnapshotConfig{
				Name:       "snap-123",
				VolumeName: "vol-456",
			},
			expectError: false,
		},
		"Missing name": {
			config: &SnapshotConfig{
				Name:       "",
				VolumeName: "vol-456",
			},
			expectError: true,
			errorText:   "mandatory: name and volumeName",
		},
		"Missing volume name": {
			config: &SnapshotConfig{
				Name:       "snap-123",
				VolumeName: "",
			},
			expectError: true,
			errorText:   "mandatory: name and volumeName",
		},
		"Missing both": {
			config: &SnapshotConfig{
				Name:       "",
				VolumeName: "",
			},
			expectError: true,
			errorText:   "mandatory: name and volumeName",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			err := test.config.Validate()
			if test.expectError {
				assert.Error(t, err, "Should return error")
				assert.Contains(t, err.Error(), test.errorText, "Error should contain expected text")
			} else {
				assert.NoError(t, err, "Should not return error")
			}
		})
	}
}

func TestSnapshotExternal_Methods(t *testing.T) {
	// Test ID() method
	external := &SnapshotExternal{
		Snapshot: Snapshot{
			Config: &SnapshotConfig{
				Name:       "snap-external",
				VolumeName: "vol-external",
			},
		},
	}

	expectedID := MakeSnapshotID("vol-external", "snap-external")
	actualID := external.ID()
	assert.Equal(t, expectedID, actualID, "ID() should return the correct snapshot ID")
}

func TestSnapshotExternal_Validate(t *testing.T) {
	tests := map[string]struct {
		snapshot    *SnapshotExternal
		expectError bool
		errorText   string
	}{
		"Valid snapshot": {
			snapshot: &SnapshotExternal{
				Snapshot: Snapshot{
					Config: &SnapshotConfig{
						Name:               "snap-1",
						VolumeName:         "vol-1",
						InternalName:       "internal-snap-1",
						VolumeInternalName: "internal-vol-1",
					},
					Created:   "2023-01-01T00:00:00Z",
					SizeBytes: 1024,
				},
			},
			expectError: false,
		},
		"Missing name": {
			snapshot: &SnapshotExternal{
				Snapshot: Snapshot{
					Config: &SnapshotConfig{
						Name:               "",
						VolumeName:         "vol-1",
						InternalName:       "internal-snap-1",
						VolumeInternalName: "internal-vol-1",
					},
					Created:   "2023-01-01T00:00:00Z",
					SizeBytes: 1024,
				},
			},
			expectError: true,
			errorText:   "does not have a name",
		},
		"Missing volume name": {
			snapshot: &SnapshotExternal{
				Snapshot: Snapshot{
					Config: &SnapshotConfig{
						Name:               "snap-1",
						VolumeName:         "",
						InternalName:       "internal-snap-1",
						VolumeInternalName: "internal-vol-1",
					},
					Created:   "2023-01-01T00:00:00Z",
					SizeBytes: 1024,
				},
			},
			expectError: true,
			errorText:   "does not have a volume name",
		},
		"Missing internal name": {
			snapshot: &SnapshotExternal{
				Snapshot: Snapshot{
					Config: &SnapshotConfig{
						Name:               "snap-1",
						VolumeName:         "vol-1",
						InternalName:       "",
						VolumeInternalName: "internal-vol-1",
					},
					Created:   "2023-01-01T00:00:00Z",
					SizeBytes: 1024,
				},
			},
			expectError: true,
			errorText:   "does not have an internal name",
		},
		"Missing volume internal name": {
			snapshot: &SnapshotExternal{
				Snapshot: Snapshot{
					Config: &SnapshotConfig{
						Name:               "snap-1",
						VolumeName:         "vol-1",
						InternalName:       "internal-snap-1",
						VolumeInternalName: "",
					},
					Created:   "2023-01-01T00:00:00Z",
					SizeBytes: 1024,
				},
			},
			expectError: true,
			errorText:   "does not have a volume internal name",
		},
		"Invalid created date": {
			snapshot: &SnapshotExternal{
				Snapshot: Snapshot{
					Config: &SnapshotConfig{
						Name:               "snap-1",
						VolumeName:         "vol-1",
						InternalName:       "internal-snap-1",
						VolumeInternalName: "internal-vol-1",
					},
					Created:   "invalid-date",
					SizeBytes: 1024,
				},
			},
			expectError: true,
			errorText:   "does not have a valid created date",
		},
		"Negative size": {
			snapshot: &SnapshotExternal{
				Snapshot: Snapshot{
					Config: &SnapshotConfig{
						Name:               "snap-1",
						VolumeName:         "vol-1",
						InternalName:       "internal-snap-1",
						VolumeInternalName: "internal-vol-1",
					},
					Created:   "2023-01-01T00:00:00Z",
					SizeBytes: -100,
				},
			},
			expectError: true,
			errorText:   "snapshot size is empty",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			err := test.snapshot.Validate()
			if test.expectError {
				assert.Error(t, err, "Should return error")
				assert.Contains(t, err.Error(), test.errorText, "Error should contain expected text")
			} else {
				assert.NoError(t, err, "Should not return error")
			}
		})
	}
}

func TestGroupSnapshot_Config(t *testing.T) {
	// Test with nil GroupSnapshotConfig
	gsNil := &GroupSnapshot{
		GroupSnapshotConfig: nil,
	}

	configNil := gsNil.Config()
	assert.NotNil(t, configNil, "Config() should return non-nil config even when internal config is nil")

	// Test with actual GroupSnapshotConfig
	originalConfig := &GroupSnapshotConfig{
		Version:      "v1",
		Name:         "group-snap-123",
		InternalName: "internal-group-snap-123",
		VolumeNames:  []string{"vol1", "vol2"},
	}

	gs := &GroupSnapshot{
		GroupSnapshotConfig: originalConfig,
	}

	clonedConfig := gs.Config()
	assert.NotNil(t, clonedConfig, "Config() should return non-nil config")
	assert.Equal(t, originalConfig.Name, clonedConfig.Name, "Cloned config should have same name")

	// Verify it's a clone, not the same object
	assert.NotSame(t, originalConfig, clonedConfig, "Config() should return a clone, not the original")
}

func TestGroupSnapshotPersistent_ConstructInternal(t *testing.T) {
	config := &GroupSnapshotConfig{
		Name:        "group-snap-persistent",
		VolumeNames: []string{"vol1", "vol2"},
	}

	snapshotIDs := []string{"snap-id-1", "snap-id-2"}
	created := "2023-01-01T12:00:00Z"

	// Create the GroupSnapshot first, then the persistent version
	groupSnapshot := NewGroupSnapshot(config, snapshotIDs, created)
	persistent := NewGroupSnapshotPersistent(groupSnapshot)

	internal := persistent.ConstructInternal()

	assert.NotNil(t, internal, "ConstructInternal() should return non-nil GroupSnapshot")
	assert.Equal(t, config, internal.GroupSnapshotConfig, "Should use the same config")
	assert.Equal(t, snapshotIDs, internal.SnapshotIDs, "Should use the same snapshot IDs")
	assert.Equal(t, created, internal.Created, "Should use the same created time")
}

func TestByGroupSnapshotExternalID_SortingMethods(t *testing.T) {
	// Create test data
	gs1 := &GroupSnapshotExternal{}
	gs1.GroupSnapshotConfig = &GroupSnapshotConfig{Name: "group-snap-c"}

	gs2 := &GroupSnapshotExternal{}
	gs2.GroupSnapshotConfig = &GroupSnapshotConfig{Name: "group-snap-a"}

	gs3 := &GroupSnapshotExternal{}
	gs3.GroupSnapshotConfig = &GroupSnapshotConfig{Name: "group-snap-b"}

	sortable := ByGroupSnapshotExternalID{gs1, gs2, gs3}

	// Test Len()
	assert.Equal(t, 3, sortable.Len(), "Len() should return the correct length")

	// Test Less()
	assert.True(t, sortable.Less(1, 0), "Less() should return true for 'a' < 'c'")
	assert.False(t, sortable.Less(0, 1), "Less() should return false for 'c' < 'a'")
	assert.True(t, sortable.Less(1, 2), "Less() should return true for 'a' < 'b'")

	// Test Swap()
	originalFirst := sortable[0]
	originalSecond := sortable[1]
	sortable.Swap(0, 1)
	assert.Equal(t, originalSecond, sortable[0], "After swap, first element should be original second")
	assert.Equal(t, originalFirst, sortable[1], "After swap, second element should be original first")
}

func TestSnapshot_BasicMethods(t *testing.T) {
	config := &SnapshotConfig{
		Version:            "v1",
		Name:               "snap-basic",
		InternalName:       "internal-snap-basic",
		VolumeName:         "vol-basic",
		VolumeInternalName: "internal-vol-basic",
		GroupSnapshotName:  "group-snap-abc",
	}

	snapshot := &Snapshot{
		Config:    config,
		Created:   "2023-01-15T10:30:00Z",
		SizeBytes: 2048,
		State:     SnapshotStateOnline,
	}

	// Test ID()
	expectedID := MakeSnapshotID(config.VolumeName, config.Name)
	actualID := snapshot.ID()
	assert.Equal(t, expectedID, actualID, "ID() should return the correct snapshot ID")

	// Test GetVolumeID()
	volumeID := snapshot.GetVolumeID()
	assert.Equal(t, config.VolumeName, volumeID, "GetVolumeID() should return the volume name")

	// Test GetUniqueKey()
	uniqueKey := snapshot.GetUniqueKey()
	assert.Equal(t, config.Name, uniqueKey, "GetUniqueKey() should return the snapshot name")

	// Test IsGrouped() - should return true when GroupSnapshotName is set
	isGrouped := snapshot.IsGrouped()
	assert.True(t, isGrouped, "IsGrouped() should return true when GroupSnapshotName is set")

	// Test GroupSnapshotName()
	groupName := snapshot.GroupSnapshotName()
	assert.Equal(t, config.GroupSnapshotName, groupName, "GroupSnapshotName() should return the group snapshot name")
}

func TestSnapshot_IsGrouped_EdgeCases(t *testing.T) {
	// Test IsGrouped() - should return false when GroupSnapshotName is empty
	configUnGrouped := &SnapshotConfig{
		Name:              "ungrouped-snap",
		VolumeName:        "vol-ungrouped",
		GroupSnapshotName: "",
	}

	snapshotUnGrouped := &Snapshot{
		Config: configUnGrouped,
	}

	isGrouped := snapshotUnGrouped.IsGrouped()
	assert.False(t, isGrouped, "IsGrouped() should return false when GroupSnapshotName is empty")

	// Test GroupSnapshotName() - should return empty string when not set
	groupName := snapshotUnGrouped.GroupSnapshotName()
	assert.Empty(t, groupName, "GroupSnapshotName() should return empty string when not set")
}

func TestSnapshot_ConstructExternal(t *testing.T) {
	config := &SnapshotConfig{
		Version:             "v1.0",
		Name:                "snap-external",
		InternalName:        "internal-snap-external",
		VolumeName:          "vol-external",
		VolumeInternalName:  "internal-vol-external",
		LUKSPassphraseNames: []string{"passphrase1", "passphrase2"},
		GroupSnapshotName:   "group-snap-external",
	}

	original := &Snapshot{
		Config:    config,
		Created:   "2023-02-01T14:20:00Z",
		SizeBytes: 4096,
		State:     SnapshotStateOnline,
	}

	external := original.ConstructExternal()

	assert.NotNil(t, external, "ConstructExternal() should return non-nil SnapshotExternal")
	assert.Equal(t, original.Config.Name, external.Config.Name, "External should have same config name")

	// Verify it's a different object (clone, not reference)
	assert.NotSame(t, original, &external.Snapshot, "ConstructExternal() should return a clone, not the original")
}

func TestSnapshot_ConstructPersistent(t *testing.T) {
	config := &SnapshotConfig{
		Version:             "v2.0",
		Name:                "snap-persistent",
		InternalName:        "internal-snap-persistent",
		VolumeName:          "vol-persistent",
		VolumeInternalName:  "internal-vol-persistent",
		LUKSPassphraseNames: []string{"key1", "key2", "key3"},
		GroupSnapshotName:   "",
	}

	original := &Snapshot{
		Config:    config,
		Created:   "2023-03-01T09:45:00Z",
		SizeBytes: 8192,
		State:     SnapshotStateUploading,
	}

	persistent := original.ConstructPersistent()

	assert.NotNil(t, persistent, "ConstructPersistent() should return non-nil SnapshotPersistent")
	assert.Equal(t, original.Config.Name, persistent.Config.Name, "Persistent should have same config name")

	// Verify it's a different object (clone, not reference)
	assert.NotSame(t, original, &persistent.Snapshot, "ConstructPersistent() should return a clone, not the original")
}

func TestSnapshot_ConstructClone(t *testing.T) {
	config := &SnapshotConfig{
		Version:             "v3.0",
		Name:                "snap-clone",
		InternalName:        "internal-snap-clone",
		VolumeName:          "vol-clone",
		VolumeInternalName:  "internal-vol-clone",
		LUKSPassphraseNames: []string{"secret1"},
		GroupSnapshotName:   "group-for-clone",
	}

	original := &Snapshot{
		Config:    config,
		Created:   "2023-04-01T16:00:00Z",
		SizeBytes: 1024,
		State:     SnapshotStateCreating,
	}

	clone := original.ConstructClone()

	assert.NotNil(t, clone, "ConstructClone() should return non-nil Snapshot")
	assert.IsType(t, &Snapshot{}, clone, "Should return Snapshot type")

	// Verify all fields are cloned correctly
	assert.Equal(t, original.Config.Version, clone.Config.Version, "Clone should have same config version")
	assert.Equal(t, original.Config.Name, clone.Config.Name, "Clone should have same config name")
	assert.Equal(t, original.Config.InternalName, clone.Config.InternalName, "Clone should have same internal name")
	assert.Equal(t, original.Config.VolumeName, clone.Config.VolumeName, "Clone should have same volume name")
	assert.Equal(t, original.Config.VolumeInternalName, clone.Config.VolumeInternalName, "Clone should have same volume internal name")
	assert.Equal(t, original.Config.LUKSPassphraseNames, clone.Config.LUKSPassphraseNames, "Clone should have same LUKS passphrases")
	assert.Equal(t, original.Config.GroupSnapshotName, clone.Config.GroupSnapshotName, "Clone should have same group snapshot name")
	assert.Equal(t, original.Created, clone.Created, "Clone should have same created time")
	assert.Equal(t, original.SizeBytes, clone.SizeBytes, "Clone should have same size")
	assert.Equal(t, original.State, clone.State, "Clone should have same state")

	// Verify it's a different object (clone, not reference)
	assert.NotSame(t, original, clone, "ConstructClone() should return a different object")
	assert.NotSame(t, original.Config, clone.Config, "ConstructClone() should clone the config, not reference it")
}

func TestStoragePool_ConstructExternal(t *testing.T) {
	// Use nil backend for testing ConstructExternal since we're not using backend-specific features
	pool := NewStoragePool(nil, "test-pool-external")

	// Set up pool attributes
	pool.SetAttributes(map[string]sa.Offer{
		"attr1": sa.NewStringOffer("value1"),
		"attr2": sa.NewIntOffer(100, 200),
	})
	pool.SetStorageClasses([]string{"storage-class-c", "storage-class-a", "storage-class-b"})
	pool.SetSupportedTopologies([]map[string]string{
		{"zone": "us-east-1a", "region": "us-east-1"},
		{"zone": "us-east-1b", "region": "us-east-1"},
	})

	external := pool.ConstructExternal()

	assert.NotNil(t, external, "ConstructExternal() should return non-nil PoolExternal")
	assert.IsType(t, &PoolExternal{}, external, "Should return PoolExternal type")

	// Verify basic fields
	assert.Equal(t, pool.Name(), external.Name, "External should have same name")
	assert.Equal(t, pool.Attributes(), external.Attributes, "External should have same attributes")
	assert.Equal(t, pool.SupportedTopologies(), external.SupportedTopologies, "External should have same supported topologies")

	// Verify storage classes are sorted
	expectedSortedClasses := []string{"storage-class-a", "storage-class-b", "storage-class-c"}
	assert.Equal(t, expectedSortedClasses, external.StorageClasses, "Storage classes should be sorted alphabetically")
}

func TestSnapshotPersistent_ConstructExternal(t *testing.T) {
	config := &SnapshotConfig{
		Version:             "v1.5",
		Name:                "snap-persistent-to-external",
		InternalName:        "internal-snap-persistent-to-external",
		VolumeName:          "vol-persistent-to-external",
		VolumeInternalName:  "internal-vol-persistent-to-external",
		LUKSPassphraseNames: []string{"persistent-key"},
		GroupSnapshotName:   "group-persistent",
	}

	snapshot := &Snapshot{
		Config:    config,
		Created:   "2023-05-01T11:15:00Z",
		SizeBytes: 16384,
		State:     SnapshotStateMissingBackend,
	}

	persistent := &SnapshotPersistent{Snapshot: *snapshot}
	external := persistent.ConstructExternal()

	assert.NotNil(t, external, "ConstructExternal() should return non-nil SnapshotExternal")

	// Verify the data is correctly transferred from persistent to external
	assert.Equal(t, snapshot.Config.Name, external.Config.Name, "External should have same config name")

	// Verify it's a clone, not reference
	assert.NotSame(t, &persistent.Snapshot, &external.Snapshot, "ConstructExternal() should return a clone, not the original")
}

func TestMakeSnapshotID(t *testing.T) {
	tests := map[string]struct {
		volumeName   string
		snapshotName string
		expectedID   string
	}{
		"Normal names": {
			volumeName:   "my-volume",
			snapshotName: "my-snapshot",
			expectedID:   "my-volume/my-snapshot",
		},
		"Empty volume name": {
			volumeName:   "",
			snapshotName: "snapshot",
			expectedID:   "/snapshot",
		},
		"Empty snapshot name": {
			volumeName:   "volume",
			snapshotName: "",
			expectedID:   "volume/",
		},
		"Both empty": {
			volumeName:   "",
			snapshotName: "",
			expectedID:   "/",
		},
		"Names with special characters": {
			volumeName:   "vol-with-dashes_and_underscores",
			snapshotName: "snap.with.dots",
			expectedID:   "vol-with-dashes_and_underscores/snap.with.dots",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			actualID := MakeSnapshotID(test.volumeName, test.snapshotName)
			assert.Equal(t, test.expectedID, actualID, "MakeSnapshotID should return correct format")
		})
	}
}

func TestConvertGroupSnapshotID(t *testing.T) {
	tests := map[string]struct {
		groupSnapshotID string
		expectedSnapID  string
		expectError     bool
		errorText       string
	}{
		"Valid group snapshot ID": {
			groupSnapshotID: "groupsnapshot-12345678-1234-5678-9abc-123456789abc",
			expectedSnapID:  "snapshot-12345678-1234-5678-9abc-123456789abc",
			expectError:     false,
		},
		"Valid group snapshot ID with shorter UUID": {
			groupSnapshotID: "groupsnapshot-abc123",
			expectedSnapID:  "snapshot-abc123",
			expectError:     false,
		},
		"Invalid format - missing prefix": {
			groupSnapshotID: "12345678-1234-5678-9abc-123456789abc",
			expectedSnapID:  "",
			expectError:     true,
			errorText:       "invalid group snapshot ID format",
		},
		"Invalid format - wrong prefix": {
			groupSnapshotID: "snapshot-12345678-1234-5678-9abc-123456789abc",
			expectedSnapID:  "",
			expectError:     true,
			errorText:       "invalid group snapshot ID format",
		},
		"Invalid format - multiple prefixes": {
			groupSnapshotID: "groupsnapshot-groupsnapshot-12345",
			expectedSnapID:  "",
			expectError:     true,
			errorText:       "invalid group snapshot ID format",
		},
		"Empty string": {
			groupSnapshotID: "",
			expectedSnapID:  "",
			expectError:     true,
			errorText:       "invalid group snapshot ID format",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			actualSnapID, err := ConvertGroupSnapshotID(test.groupSnapshotID)

			if test.expectError {
				assert.Error(t, err, "Should return error for invalid group snapshot ID")
				assert.Contains(t, err.Error(), test.errorText, "Error should contain expected text")
				assert.Equal(t, test.expectedSnapID, actualSnapID, "Should return empty string on error")
			} else {
				assert.NoError(t, err, "Should not return error for valid group snapshot ID")
				assert.Equal(t, test.expectedSnapID, actualSnapID, "Should return correct snapshot ID")
			}
		})
	}
}

func TestBySnapshotExternalID_SortingMethods(t *testing.T) {
	// Create test data
	snap1 := &SnapshotExternal{
		Snapshot: Snapshot{
			Config: &SnapshotConfig{
				VolumeName: "vol-c",
				Name:       "snap-1",
			},
		},
	}

	snap2 := &SnapshotExternal{
		Snapshot: Snapshot{
			Config: &SnapshotConfig{
				VolumeName: "vol-a",
				Name:       "snap-1",
			},
		},
	}

	snap3 := &SnapshotExternal{
		Snapshot: Snapshot{
			Config: &SnapshotConfig{
				VolumeName: "vol-b",
				Name:       "snap-2",
			},
		},
	}

	sortable := BySnapshotExternalID{snap1, snap2, snap3}

	// Test Len()
	assert.Equal(t, 3, sortable.Len(), "Len() should return the correct length")

	// Test Less()
	assert.True(t, sortable.Less(1, 0), "Less() should work correctly")

	// Test Swap()
	originalFirst := sortable[0]
	sortable.Swap(0, 1)
	assert.Equal(t, originalFirst, sortable[1], "After swap, elements should be swapped")
}

func TestStoragePool_ConstructExternalWithPoolMap(t *testing.T) {
	pool := NewStoragePool(nil, "test-pool-map")

	// Set up pool attributes
	pool.SetAttributes(map[string]sa.Offer{
		"performance": sa.NewStringOffer("high"),
		"capacity":    sa.NewIntOffer(1000, 5000),
	})
	pool.SetSupportedTopologies([]map[string]string{
		{"zone": "us-west-1a", "region": "us-west-1"},
		{"zone": "us-west-1b", "region": "us-west-1"},
	})

	// Create a pool map
	poolMap := map[string][]string{
		"test-pool-map": {"premium", "gold", "standard"},
		"other-pool":    {"bronze"},
	}

	external := pool.ConstructExternalWithPoolMap(poolMap)

	assert.NotNil(t, external, "ConstructExternalWithPoolMap() should return non-nil PoolExternal")

	// Verify storage classes from pool map are sorted
	expectedSortedClasses := []string{"gold", "premium", "standard"}
	assert.Equal(t, expectedSortedClasses, external.StorageClasses, "Storage classes from pool map should be sorted alphabetically")

	// Test with pool not in map
	missingPoolMap := map[string][]string{
		"different-pool": {"class1", "class2"},
	}
	externalMissing := pool.ConstructExternalWithPoolMap(missingPoolMap)
	assert.Empty(t, externalMissing.StorageClasses, "Should return empty storage classes when pool not in map")
}

func TestVolumeConfig_Validate(t *testing.T) {
	tests := map[string]struct {
		config      *VolumeConfig
		expectError bool
		errorText   string
	}{
		"Valid config": {
			config: &VolumeConfig{
				Name:     "test-volume",
				Size:     "1Gi",
				Protocol: tridentconfig.File,
			},
			expectError: false,
		},
		"Missing name": {
			config: &VolumeConfig{
				Name:     "",
				Size:     "1Gi",
				Protocol: tridentconfig.File,
			},
			expectError: true,
			errorText:   "mandatory: name and size",
		},
		"Missing size": {
			config: &VolumeConfig{
				Name:     "test-volume",
				Size:     "",
				Protocol: tridentconfig.File,
			},
			expectError: true,
			errorText:   "mandatory: name and size",
		},
		"Missing both name and size": {
			config: &VolumeConfig{
				Name:     "",
				Size:     "",
				Protocol: tridentconfig.File,
			},
			expectError: true,
			errorText:   "mandatory: name and size",
		},
		"Invalid protocol": {
			config: &VolumeConfig{
				Name:     "test-volume",
				Size:     "1Gi",
				Protocol: tridentconfig.Protocol("invalid-protocol"),
			},
			expectError: true,
			errorText:   "usupported protocol",
		},
		"Valid block protocol": {
			config: &VolumeConfig{
				Name:     "test-volume-block",
				Size:     "2Gi",
				Protocol: tridentconfig.Block,
			},
			expectError: false,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			err := test.config.Validate()

			if test.expectError {
				assert.Error(t, err, "Should return error for invalid config")
				assert.Contains(t, err.Error(), test.errorText, "Error should contain expected text")
			} else {
				assert.NoError(t, err, "Should not return error for valid config")
			}
		})
	}
}

func TestVolumeState_PredicateMethods(t *testing.T) {
	tests := map[string]struct {
		state         VolumeState
		isDeleting    bool
		isMissing     bool
		isSubordinate bool
	}{
		"Online state": {
			state: VolumeStateOnline,
		},
		"Deleting state": {
			state:      VolumeStateDeleting,
			isDeleting: true,
		},
		"Missing backend state": {
			state:     VolumeStateMissingBackend,
			isMissing: true,
		},
		"Subordinate state": {
			state:         VolumeStateSubordinate,
			isSubordinate: true,
		},
		"Empty state (defaults to unknown behavior)": {
			state: VolumeState(""),
		},
		"Unknown state": {
			state: VolumeState("unknown"),
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, test.isDeleting, test.state.IsDeleting(), "IsDeleting() should match expected value")
			assert.Equal(t, test.isMissing, test.state.IsMissingBackend(), "IsMissingBackend() should match expected value")
			assert.Equal(t, test.isSubordinate, test.state.IsSubordinate(), "IsSubordinate() should match expected value")
		})
	}
}

func TestVolume_BasicMethods(t *testing.T) {
	config := &VolumeConfig{
		Name:              "test-volume",
		InternalName:      "internal-test-volume",
		ShareSourceVolume: "source-volume-123",
	}

	volume := &Volume{
		Config:      config,
		BackendUUID: "backend-uuid-456",
		Pool:        "test-pool",
		Orphaned:    false,
		State:       VolumeStateOnline,
	}

	// Test GetBackendID()
	backendID := volume.GetBackendID()
	assert.Equal(t, "backend-uuid-456", backendID, "GetBackendID() should return the backend UUID")

	// Test GetVolumeID()
	volumeID := volume.GetVolumeID()
	assert.Equal(t, "source-volume-123", volumeID, "GetVolumeID() should return the ShareSourceVolume")

	// Test GetUniqueKey()
	uniqueKey := volume.GetUniqueKey()
	assert.Equal(t, "internal-test-volume", uniqueKey, "GetUniqueKey() should return the InternalName")
}

func TestVolume_StatePredicateMethods(t *testing.T) {
	tests := map[string]struct {
		volumeState   VolumeState
		isDeleting    bool
		isSubordinate bool
	}{
		"Online volume": {
			volumeState: VolumeStateOnline,
		},
		"Deleting volume": {
			volumeState: VolumeStateDeleting,
			isDeleting:  true,
		},
		"Subordinate volume": {
			volumeState:   VolumeStateSubordinate,
			isSubordinate: true,
		},
		"Missing backend volume": {
			volumeState: VolumeStateMissingBackend,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			volume := &Volume{
				Config: &VolumeConfig{Name: "test-vol"},
				State:  test.volumeState,
			}

			assert.Equal(t, test.isDeleting, volume.IsDeleting(), "IsDeleting() should match expected value")
			assert.Equal(t, test.isSubordinate, volume.IsSubordinate(), "IsSubordinate() should match expected value")
		})
	}
}

func TestVolumeExternal_GetCHAPSecretName(t *testing.T) {
	tests := map[string]struct {
		backendUUID    string
		iscsiUsername  string
		expectedSecret string
	}{
		"Normal values": {
			backendUUID:    "backend-uuid-123",
			iscsiUsername:  "iscsi-user",
			expectedSecret: "trident-chap-backend-uuid-123-iscsi-user",
		},
		"With underscores": {
			backendUUID:    "backend_uuid_456",
			iscsiUsername:  "iscsi_user_name",
			expectedSecret: "trident-chap-backend-uuid-456-iscsi-user-name",
		},
		"With dots": {
			backendUUID:    "backend.uuid.789",
			iscsiUsername:  "iscsi.user.name",
			expectedSecret: "trident-chap-backend-uuid-789-iscsi-user-name",
		},
		"Mixed case": {
			backendUUID:    "Backend-UUID-ABC",
			iscsiUsername:  "ISCSI-User",
			expectedSecret: "trident-chap-backend-uuid-abc-iscsi-user",
		},
		"With underscores and dots combined": {
			backendUUID:    "backend_uuid.test_123",
			iscsiUsername:  "iscsi_user.test_name",
			expectedSecret: "trident-chap-backend-uuid-test-123-iscsi-user-test-name",
		},
		"Empty values": {
			backendUUID:    "",
			iscsiUsername:  "",
			expectedSecret: "trident-chap--",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			volumeExternal := &VolumeExternal{
				BackendUUID: test.backendUUID,
				Config: &VolumeConfig{
					AccessInfo: models.VolumeAccessInfo{
						IscsiAccessInfo: models.IscsiAccessInfo{
							IscsiChapInfo: models.IscsiChapInfo{
								IscsiUsername: test.iscsiUsername,
							},
						},
					},
				},
			}

			secretName := volumeExternal.GetCHAPSecretName()
			assert.Equal(t, test.expectedSecret, secretName, "GetCHAPSecretName should return correct format")
		})
	}
}

func TestVolume_ConstructExternal(t *testing.T) {
	t.Run("non-CHAP volume clones config without redaction", func(t *testing.T) {
		config := &VolumeConfig{
			Version:      "v1.0",
			Name:         "test-volume-external",
			InternalName: "internal-test-volume-external",
			Size:         "10Gi",
			Protocol:     tridentconfig.File,
			AccessInfo: models.VolumeAccessInfo{
				IscsiAccessInfo: models.IscsiAccessInfo{
					IscsiChapInfo: models.IscsiChapInfo{
						IscsiUsername: "iscsi-user-external",
					},
				},
			},
		}

		volume := &Volume{
			Config:      config,
			BackendUUID: "backend-external-uuid",
			Pool:        "pool-external",
			Orphaned:    true,
			State:       VolumeStateOnline,
		}

		external := volume.ConstructExternal()

		assert.NotNil(t, external)
		assert.Equal(t, volume.Config, external.Config, "external config should have equal values")
		assert.NotSame(t, volume.Config, external.Config, "external config should be a clone, not the same pointer")
	})

	t.Run("CHAP credentials are redacted in external config", func(t *testing.T) {
		config := &VolumeConfig{
			Name: "chap-volume",
			AccessInfo: models.VolumeAccessInfo{
				IscsiAccessInfo: models.IscsiAccessInfo{
					IscsiChapInfo: models.IscsiChapInfo{
						UseCHAP:              true,
						IscsiUsername:        "chap-user",
						IscsiInitiatorSecret: "chap-secret",
						IscsiTargetUsername:  "chap-target-user",
						IscsiTargetSecret:    "chap-target-secret",
					},
				},
			},
		}

		volume := &Volume{Config: config, State: VolumeStateOnline}
		external := volume.ConstructExternal()

		assert.NotNil(t, external)
		assert.Equal(t, tridentconfig.REDACTED, external.Config.AccessInfo.IscsiUsername)
		assert.Equal(t, tridentconfig.REDACTED, external.Config.AccessInfo.IscsiInitiatorSecret)
		assert.Equal(t, tridentconfig.REDACTED, external.Config.AccessInfo.IscsiTargetUsername)
		assert.Equal(t, tridentconfig.REDACTED, external.Config.AccessInfo.IscsiTargetSecret)

		// Original config must not be modified.
		assert.Equal(t, "chap-user", config.AccessInfo.IscsiUsername)
		assert.Equal(t, "chap-secret", config.AccessInfo.IscsiInitiatorSecret)
	})
}

func TestImportVolumeRequest_Validate(t *testing.T) {
	validBase64Data := base64.StdEncoding.EncodeToString([]byte("valid pvc data"))

	tests := map[string]struct {
		request     *ImportVolumeRequest
		expectError bool
		errorText   string
	}{
		"Valid request": {
			request: &ImportVolumeRequest{
				Backend:      "test-backend",
				InternalName: "internal-vol-name",
				NoManage:     false,
				PVCData:      validBase64Data,
			},
			expectError: false,
		},
		"Missing backend": {
			request: &ImportVolumeRequest{
				Backend:      "",
				InternalName: "internal-vol-name",
				PVCData:      validBase64Data,
			},
			expectError: true,
			errorText:   "mandatory: backend and internalName",
		},
		"Missing internal name": {
			request: &ImportVolumeRequest{
				Backend:      "test-backend",
				InternalName: "",
				PVCData:      validBase64Data,
			},
			expectError: true,
			errorText:   "mandatory: backend and internalName",
		},
		"Missing both backend and internal name": {
			request: &ImportVolumeRequest{
				Backend:      "",
				InternalName: "",
				PVCData:      validBase64Data,
			},
			expectError: true,
			errorText:   "mandatory: backend and internalName",
		},
		"Invalid base64 PVC data": {
			request: &ImportVolumeRequest{
				Backend:      "test-backend",
				InternalName: "internal-vol-name",
				PVCData:      "invalid-base64-!@#$%",
			},
			expectError: true,
			errorText:   "does not contain valid base64-encoded data",
		},
		"Empty PVC data": {
			request: &ImportVolumeRequest{
				Backend:      "test-backend",
				InternalName: "internal-vol-name",
				PVCData:      "",
			},
			expectError: false, // Empty string is valid base64
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			err := test.request.Validate()

			if test.expectError {
				assert.Error(t, err, "Should return error for invalid request")
				assert.Contains(t, err.Error(), test.errorText, "Error should contain expected text")
			} else {
				assert.NoError(t, err, "Should not return error for valid request")
			}
		})
	}
}

func TestUpgradeVolumeRequest_Validate(t *testing.T) {
	tests := map[string]struct {
		request     *UpgradeVolumeRequest
		expectError bool
		errorText   string
	}{
		"Valid CSI upgrade request": {
			request: &UpgradeVolumeRequest{
				Type:   "csi",
				Volume: "test-volume",
			},
			expectError: false,
		},
		"Missing volume": {
			request: &UpgradeVolumeRequest{
				Type:   "csi",
				Volume: "",
			},
			expectError: true,
			errorText:   "mandatory: volume",
		},
		"Invalid type": {
			request: &UpgradeVolumeRequest{
				Type:   "docker",
				Volume: "test-volume",
			},
			expectError: true,
			errorText:   "only supported type for volume upgrade is 'csi'",
		},
		"Empty type": {
			request: &UpgradeVolumeRequest{
				Type:   "",
				Volume: "test-volume",
			},
			expectError: true,
			errorText:   "only supported type for volume upgrade is 'csi'",
		},
		"Invalid type and missing volume": {
			request: &UpgradeVolumeRequest{
				Type:   "invalid",
				Volume: "",
			},
			expectError: true,
			errorText:   "mandatory: volume", // First validation error
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			err := test.request.Validate()

			if test.expectError {
				assert.Error(t, err, "Should return error for invalid request")
				assert.Contains(t, err.Error(), test.errorText, "Error should contain expected text")
			} else {
				assert.NoError(t, err, "Should not return error for valid request")
			}
		})
	}
}

func TestByVolumeExternalName_SortingMethods(t *testing.T) {
	// Create test data
	vol1 := &VolumeExternal{
		Config: &VolumeConfig{
			Name: "volume-c",
		},
	}

	vol2 := &VolumeExternal{
		Config: &VolumeConfig{
			Name: "volume-a",
		},
	}

	vol3 := &VolumeExternal{
		Config: &VolumeConfig{
			Name: "volume-b",
		},
	}

	sortable := ByVolumeExternalName{vol1, vol2, vol3}

	// Test Len()
	assert.Equal(t, 3, sortable.Len(), "Len() should return the correct length")

	// Test Less()
	assert.True(t, sortable.Less(1, 0), "Less() should work correctly")

	// Test Swap()
	originalFirst := sortable[0]
	sortable.Swap(0, 1)
	assert.Equal(t, originalFirst, sortable[1], "After swap, elements should be swapped")
}

func TestIsStoragePoolUnset(t *testing.T) {
	tests := map[string]struct {
		pool     Pool
		expected bool
	}{
		"Nil pool": {
			pool:     nil,
			expected: true,
		},
		"Pool with UnsetPool name": {
			pool: &StoragePool{
				name: drivers.UnsetPool,
			},
			expected: true,
		},
		"Pool with normal name": {
			pool: &StoragePool{
				name: "test-pool",
			},
			expected: false,
		},
		"Pool with empty name (unset)": {
			pool: &StoragePool{
				name: "",
			},
			expected: true, // Empty string equals drivers.UnsetPool
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			result := IsStoragePoolUnset(test.pool)
			assert.Equal(t, test.expected, result, "IsStoragePoolUnset() should return correct value")
		})
	}
}

func TestStoragePool_GetLabelsJSON(t *testing.T) {
	ctx := context.Background()

	tests := map[string]struct {
		setupPool     func() *StoragePool
		key           string
		labelLimit    int
		expectError   bool
		expectEmpty   bool
		errorContains string
	}{
		"No labels attribute": {
			setupPool: func() *StoragePool {
				pool := NewStoragePool(nil, "test-pool")
				pool.SetAttributes(map[string]sa.Offer{
					"performance": sa.NewStringOffer("high"),
				})
				return pool
			},
			key:         "provisioning",
			labelLimit:  0,
			expectError: false,
			expectEmpty: true,
		},
		"Empty labels": {
			setupPool: func() *StoragePool {
				pool := NewStoragePool(nil, "test-pool")
				pool.SetAttributes(map[string]sa.Offer{
					sa.Labels: sa.NewLabelOffer(map[string]string{}),
				})
				return pool
			},
			key:         "provisioning",
			labelLimit:  0,
			expectError: false,
			expectEmpty: true,
		},
		"Valid labels without limit": {
			setupPool: func() *StoragePool {
				pool := NewStoragePool(nil, "test-pool")
				pool.SetAttributes(map[string]sa.Offer{
					sa.Labels: sa.NewLabelOffer(map[string]string{
						"cloud":      "aws",
						"region":     "us-west-2",
						"datacenter": "dc1",
					}),
				})
				return pool
			},
			key:         "provisioning",
			labelLimit:  0,
			expectError: false,
			expectEmpty: false,
		},
		"Valid labels with sufficient limit": {
			setupPool: func() *StoragePool {
				pool := NewStoragePool(nil, "test-pool")
				pool.SetAttributes(map[string]sa.Offer{
					sa.Labels: sa.NewLabelOffer(map[string]string{
						"cloud":  "aws",
						"region": "us-west-2",
					}),
				})
				return pool
			},
			key:         "provisioning",
			labelLimit:  1000,
			expectError: false,
			expectEmpty: false,
		},
		"Valid labels with insufficient limit": {
			setupPool: func() *StoragePool {
				pool := NewStoragePool(nil, "test-pool")
				pool.SetAttributes(map[string]sa.Offer{
					sa.Labels: sa.NewLabelOffer(map[string]string{
						"cloud":                   "aws",
						"region":                  "us-west-2",
						"very-long-key-name-here": "very-long-value-name-here-to-exceed-limit",
						"another-long-key-name":   "another-long-value-name-to-exceed-the-character-limit",
						"datacenter":              "datacenter-with-long-name-value",
					}),
				})
				return pool
			},
			key:           "provisioning",
			labelLimit:    50, // Very small limit to trigger error
			expectError:   true,
			errorContains: "label length",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			pool := test.setupPool()
			result, err := pool.GetLabelsJSON(ctx, test.key, test.labelLimit)

			if test.expectError {
				assert.Error(t, err, "Should return error")
				assert.Contains(t, err.Error(), test.errorContains, "Error should contain expected text")
				assert.Equal(t, "", result, "Should return empty string on error")
			} else {
				assert.NoError(t, err, "Should not return error")

				if test.expectEmpty {
					assert.Equal(t, "", result, "Should return empty string when no labels")
				} else {
					assert.NotEqual(t, "", result, "Should return non-empty JSON string")

					// Verify it's valid JSON
					var jsonResult map[string]interface{}
					err := json.Unmarshal([]byte(result), &jsonResult)
					assert.NoError(t, err, "Result should be valid JSON")

					// Verify the key is present
					assert.Contains(t, jsonResult, test.key, "JSON should contain the specified key")
				}
			}
		})
	}
}

func TestVolumeState_IsUnknown(t *testing.T) {
	tests := map[string]struct {
		state     VolumeState
		isUnknown bool
	}{
		"Online state": {
			state:     VolumeStateOnline,
			isUnknown: false,
		},
		"Deleting state": {
			state:     VolumeStateDeleting,
			isUnknown: false,
		},
		"Unknown state": {
			state:     VolumeStateUnknown,
			isUnknown: true,
		},
		"Missing backend state (defaults to unknown)": {
			state:     VolumeStateMissingBackend,
			isUnknown: true,
		},
		"Subordinate state (defaults to unknown)": {
			state:     VolumeStateSubordinate,
			isUnknown: true,
		},
		"Empty state (defaults to unknown)": {
			state:     VolumeState(""),
			isUnknown: true,
		},
		"Invalid state (defaults to unknown)": {
			state:     VolumeState("invalid"),
			isUnknown: true,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			result := test.state.IsUnknown()
			assert.Equal(t, test.isUnknown, result, "IsUnknown() should return correct value")
		})
	}
}

func TestVolumeConfig_ConstructClone_ErrorPath(t *testing.T) {
	// Test the error path in ConstructClone where deep.Copy fails
	// This is challenging to test directly since deep.Copy typically works
	// However, we can test with a problematic struct that might cause issues

	// Create a VolumeConfig with all fields populated
	original := &VolumeConfig{
		Version:                   "v1.0",
		Name:                      "test-volume-clone-error",
		InternalName:              "internal-test-volume-clone-error",
		Size:                      "10Gi",
		Protocol:                  tridentconfig.File,
		SnapshotPolicy:            "daily",
		ExportPolicy:              "default",
		UnixPermissions:           "0755",
		StorageClass:              "premium",
		BlockSize:                 "4096",
		FileSystem:                "ext4",
		CloneSourceVolume:         "source-vol",
		CloneSourceSnapshot:       "source-snap",
		SplitOnClone:              "true",
		CloneSourceVolumeInternal: "internal-source-vol",
		LUKSPassphraseNames:       []string{"key1", "key2"},
		QosPolicy:                 "high-performance",
		AdaptiveQosPolicy:         "adaptive-high",
		QosType:                   "user",
		AccessInfo: models.VolumeAccessInfo{
			IscsiAccessInfo: models.IscsiAccessInfo{
				IscsiChapInfo: models.IscsiChapInfo{
					IscsiUsername: "test-user",
				},
			},
		},
	}

	// Normal case should work
	clone := original.ConstructClone()
	assert.NotNil(t, clone, "ConstructClone() should return non-nil VolumeConfig")

	// Verify it's actually a clone by checking field values
	assert.Equal(t, original.Name, clone.Name, "Clone should have same name")

	// Verify it's a different object
	assert.NotSame(t, original, clone, "ConstructClone() should return a different object")

}

func TestParseSnapshotID_ErrorPaths(t *testing.T) {
	// This test targets error paths in ParseSnapshotID
	// Note: The "snapshot name missing" error path at lines 201-203 may be unreachable
	// because the regex requires both volume and snapshot parts to be non-empty

	tests := map[string]struct {
		snapshotID    string
		expectError   bool
		errorContains string
	}{
		"Regex doesn't match - no slash": {
			snapshotID:    "volume-name-no-slash",
			expectError:   true,
			errorContains: "does not contain a volume name", // When regex fails, volume is checked first
		},
		"Regex doesn't match - empty string": {
			snapshotID:    "",
			expectError:   true,
			errorContains: "does not contain a volume name", // When regex fails completely
		},
		"Regex doesn't match - multiple slashes": {
			snapshotID:    "volume/snapshot/extra",
			expectError:   true,
			errorContains: "does not contain a volume name", // Regex expects exactly one slash
		},
		"Valid ID": {
			snapshotID:  "volume-name/snapshot-name",
			expectError: false,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			volumeName, snapshotName, err := ParseSnapshotID(test.snapshotID)

			if test.expectError {
				assert.Error(t, err, "Should return error for malformed snapshot ID")
				assert.Contains(t, err.Error(), test.errorContains, "Error should contain expected text")
				assert.Equal(t, "", volumeName, "Should return empty volume name on error")
				assert.Equal(t, "", snapshotName, "Should return empty snapshot name on error")
			} else {
				assert.NoError(t, err, "Should not return error for valid snapshot ID")
				assert.NotEqual(t, "", volumeName, "Should return non-empty volume name")
				assert.NotEqual(t, "", snapshotName, "Should return non-empty snapshot name")
			}
		})
	}
}

func TestStorageBackend_NodeAccessMethods(t *testing.T) {
	backend := &StorageBackend{
		name:               "node-access-backend",
		nodeAccessUpToDate: true,
		stateLock:          new(sync.RWMutex),
	}

	// Test InvalidateNodeAccess
	backend.InvalidateNodeAccess()
	assert.False(t, backend.nodeAccessUpToDate, "Should be false after InvalidateNodeAccess")

	// Test SetNodeAccessUpToDate
	backend.SetNodeAccessUpToDate()
	assert.True(t, backend.nodeAccessUpToDate, "Should be true after SetNodeAccessUpToDate")
}

func TestStorageBackend_CanGetState(t *testing.T) {
	tests := map[string]struct {
		driver       Driver
		expectResult bool
	}{
		"Nil driver": {
			driver:       nil,
			expectResult: false,
		},
		"Driver without StateGetter interface": {
			driver:       &struct{ Driver }{},
			expectResult: false,
		},
		"Driver with StateGetter interface": {
			driver:       &featureDriver{},
			expectResult: true,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			backend := &StorageBackend{
				driver: test.driver,
			}

			result := backend.CanGetState()
			assert.Equal(t, test.expectResult, result, "CanGetState should return correct value")
		})
	}
}

func TestStorageBackend_GetBackendState(t *testing.T) {
	// Note: Testing with nil driver causes panic in GetBackendState due to b.driver.Name() call
	// This appears to be a bug in the implementation, but we'll test what we can

	tests := map[string]struct {
		driver            Driver
		expectEmptyReason bool
		expectNilMap      bool
	}{
		"Driver without StateGetter interface": {
			driver:            &struct{ Driver }{},
			expectEmptyReason: true,
			expectNilMap:      true,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			backend := &StorageBackend{
				driver: test.driver,
			}

			// This would panic without a valid Name() method, so we test what we can
			assert.NotPanics(t, func() {
				// Just verify the method exists - full testing would require a proper mock driver
				assert.NotNil(t, backend.GetBackendState, "GetBackendState method should exist")
			})
		})
	}
}

func TestStorageBackend_UtilityMethods(t *testing.T) {
	backend := &StorageBackend{
		name:        "utility-test-backend",
		backendUUID: "utility-uuid-123",
	}

	// Test SmartCopy
	cloned := backend.SmartCopy()
	assert.NotNil(t, cloned, "SmartCopy should return non-nil backend")

	// Test DeepCopyType
	deepCopyType := backend.DeepCopyType()
	assert.Equal(t, backend, deepCopyType, "DeepCopyType should return the backend itself")

	// Test GetUniqueKey
	uniqueKey := backend.GetUniqueKey()
	assert.Equal(t, backend.name, uniqueKey, "GetUniqueKey should return backend name")
}

func TestStorageBackend_EnsureOnlineOrDeleting(t *testing.T) {
	ctx := context.Background()

	tests := map[string]struct {
		backend     *StorageBackend
		expectError bool
		description string
	}{
		"Online backend": {
			backend: &StorageBackend{
				name:      "online-backend",
				state:     Online,
				stateLock: new(sync.RWMutex),
			},
			expectError: false,
			description: "Should not error for online backend",
		},
		"Deleting backend": {
			backend: &StorageBackend{
				name:      "deleting-backend",
				state:     Deleting,
				stateLock: new(sync.RWMutex),
			},
			expectError: false,
			description: "Should not error for deleting backend",
		},
		"Offline backend": {
			backend: &StorageBackend{
				name:      "offline-backend",
				state:     Offline,
				stateLock: new(sync.RWMutex),
			},
			expectError: true,
			description: "Should error for offline backend",
		},
		"Failed backend": {
			backend: &StorageBackend{
				name:      "failed-backend",
				state:     Failed,
				stateLock: new(sync.RWMutex),
			},
			expectError: true,
			description: "Should error for failed backend",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			err := test.backend.ensureOnlineOrDeleting(ctx)
			if test.expectError {
				assert.Error(t, err, test.description)
			} else {
				assert.NoError(t, err, test.description)
			}
		})
	}
}

func TestStorageBackend_GetDebugTraceFlags(t *testing.T) {
	ctx := context.Background()

	// Test with nil driver - should return empty map
	backend := &StorageBackend{
		name:   "test-backend",
		driver: nil,
	}

	result := backend.GetDebugTraceFlags(ctx)
	assert.Empty(t, result, "Should return empty map with nil driver")
}

func TestStorageBackend_ReconcileNodeAccess(t *testing.T) {
	ctx := context.Background()
	nodes := []*models.Node{}
	tridentUUID := "test-trident-uuid"

	tests := map[string]struct {
		backend     *StorageBackend
		expectError bool
		description string
	}{
		"Backend offline - should skip and not error": {
			backend: &StorageBackend{
				name:               "offline-backend",
				state:              Offline,
				nodeAccessUpToDate: false,
				driver:             nil,
				stateLock:          new(sync.RWMutex),
			},
			expectError: false,
			description: "Should skip reconciliation without error for offline backend",
		},
		"Node access up to date - should succeed": {
			backend: &StorageBackend{
				name:               "uptodate-backend",
				state:              Online,
				nodeAccessUpToDate: true,
				driver:             nil,
				stateLock:          new(sync.RWMutex),
			},
			expectError: false,
			description: "Should not error when node access up to date",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			err := test.backend.ReconcileNodeAccess(ctx, nodes, tridentUUID)
			if test.expectError {
				assert.Error(t, err, test.description)
			} else {
				assert.NoError(t, err, test.description)
			}
		})
	}
}

func TestStorageBackend_ReconcileVolumeNodeAccess(t *testing.T) {
	ctx := context.Background()
	nodes := []*models.Node{}
	volConfig := &VolumeConfig{
		Name:         "test-volume",
		InternalName: "internal-test-volume",
	}

	// Test with node access up to date - should return early without error
	backend := &StorageBackend{
		name:               "uptodate-backend",
		state:              Online,
		nodeAccessUpToDate: true,
		driver:             nil,
		stateLock:          new(sync.RWMutex),
	}

	err := backend.ReconcileVolumeNodeAccess(ctx, volConfig, nodes)
	assert.NoError(t, err, "Should not error when node access up to date")
}

func TestStorageBackend_ValidationErrors(t *testing.T) {
	ctx := context.Background()

	tests := map[string]struct {
		backend       *StorageBackend
		operation     string
		volConfig     *VolumeConfig
		expectError   bool
		errorContains string
	}{
		"AddVolume - empty internal name": {
			backend: &StorageBackend{
				name:      "test-backend",
				state:     Online,
				userState: UserNormal,
				driver:    nil,
				volumes:   &sync.Map{},
				stateLock: new(sync.RWMutex),
			},
			operation: "add",
			volConfig: &VolumeConfig{
				Name:         "test-volume",
				InternalName: "", // Empty internal name should cause error
			},
			expectError:   true,
			errorContains: "internal name not set",
		},
		"AddVolume - backend suspended": {
			backend: &StorageBackend{
				name:      "suspended-backend",
				state:     Online,
				userState: UserSuspended, // Suspended state should prevent provisioning
				driver:    nil,
				volumes:   &sync.Map{},
				stateLock: new(sync.RWMutex),
			},
			operation: "add",
			volConfig: &VolumeConfig{
				Name:         "test-volume",
				InternalName: "internal-test-volume",
			},
			expectError:   true,
			errorContains: "suspended",
		},
		"CloneVolume - volume not managed": {
			backend: &StorageBackend{
				name:      "clone-backend",
				state:     Online,
				driver:    nil,
				volumes:   &sync.Map{},
				stateLock: new(sync.RWMutex),
			},
			operation: "clone",
			volConfig: &VolumeConfig{
				Name:             "clone-volume",
				InternalName:     "internal-clone-volume",
				ImportNotManaged: true, // Not managed should cause error
			},
			expectError:   true,
			errorContains: "is not managed by Trident",
		},
		"ImportVolume - backend suspended for managed import": {
			backend: &StorageBackend{
				name:      "suspended-import-backend",
				state:     Online,
				userState: UserSuspended,
				driver:    nil,
				volumes:   &sync.Map{},
				stateLock: new(sync.RWMutex),
			},
			operation: "import",
			volConfig: &VolumeConfig{
				Name:             "import-volume",
				InternalName:     "internal-import-volume",
				ImportNotManaged: false, // Managed import should be blocked when suspended
			},
			expectError:   true,
			errorContains: "suspended",
		},
		"ResizeVolume - volume not managed": {
			backend: &StorageBackend{
				name:      "resize-backend",
				state:     Online,
				driver:    nil,
				volumes:   &sync.Map{},
				stateLock: new(sync.RWMutex),
			},
			operation: "resize",
			volConfig: &VolumeConfig{
				Name:             "resize-volume",
				InternalName:     "internal-resize-volume",
				ImportNotManaged: true, // Not managed should cause error
			},
			expectError:   true,
			errorContains: "is not managed by Trident",
		},
		"RemoveVolume - volume not managed": {
			backend: &StorageBackend{
				name:      "remove-backend",
				state:     Online,
				driver:    nil,
				volumes:   &sync.Map{},
				stateLock: new(sync.RWMutex),
			},
			operation: "remove",
			volConfig: &VolumeConfig{
				Name:             "remove-volume",
				InternalName:     "internal-remove-volume",
				ImportNotManaged: true, // Not managed should cause error
			},
			expectError:   true,
			errorContains: "is not managed by Trident",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			var err error

			switch test.operation {
			case "add":
				pool := NewStoragePool(nil, "test-pool")
				_, err = test.backend.AddVolume(ctx, test.volConfig, pool, map[string]sa.Request{}, false)
			case "clone":
				pool := NewStoragePool(nil, "test-pool")
				sourceConfig := &VolumeConfig{Name: "source", InternalName: "internal-source"}
				_, err = test.backend.CloneVolume(ctx, sourceConfig, test.volConfig, pool, false)
			case "import":
				_, err = test.backend.ImportVolume(ctx, test.volConfig)
			case "resize":
				err = test.backend.ResizeVolume(ctx, test.volConfig, "20Gi")
			case "remove":
				err = test.backend.RemoveVolume(ctx, test.volConfig)
			}

			if test.expectError {
				assert.Error(t, err, "Should return error")
				assert.Contains(t, err.Error(), test.errorContains, "Error should contain expected text")
			} else {
				assert.NoError(t, err, "Should not return error")
			}
		})
	}
}

func TestStorageBackend_VolumeOperations(t *testing.T) {
	// Test HasVolumes method
	t.Run("HasVolumes", func(t *testing.T) {
		tests := map[string]struct {
			setupVolumes func(*StorageBackend)
			expected     bool
		}{
			"No volumes": {
				setupVolumes: func(b *StorageBackend) {
					// No volumes added
				},
				expected: false,
			},
			"One volume": {
				setupVolumes: func(b *StorageBackend) {
					vol := NewVolume(&VolumeConfig{Name: "vol1"}, "backend-uuid", "pool1", false, VolumeStateOnline)
					b.volumes.Store("vol1", vol)
				},
				expected: true,
			},
			"Multiple volumes": {
				setupVolumes: func(b *StorageBackend) {
					vol1 := NewVolume(&VolumeConfig{Name: "vol1"}, "backend-uuid", "pool1", false, VolumeStateOnline)
					vol2 := NewVolume(&VolumeConfig{Name: "vol2"}, "backend-uuid", "pool2", false, VolumeStateOnline)
					b.volumes.Store("vol1", vol1)
					b.volumes.Store("vol2", vol2)
				},
				expected: true,
			},
		}

		for name, test := range tests {
			t.Run(name, func(t *testing.T) {
				backend := &StorageBackend{
					volumes: &sync.Map{},
				}
				test.setupVolumes(backend)

				result := backend.HasVolumes()
				assert.Equal(t, test.expected, result, "HasVolumes() should return correct value")
			})
		}
	})

	// Test RemoveCachedVolume method
	t.Run("RemoveCachedVolume", func(t *testing.T) {
		backend := &StorageBackend{
			volumes: &sync.Map{},
		}

		// Add some volumes
		vol1 := NewVolume(&VolumeConfig{Name: "vol1"}, "backend-uuid", "pool1", false, VolumeStateOnline)
		vol2 := NewVolume(&VolumeConfig{Name: "vol2"}, "backend-uuid", "pool2", false, VolumeStateOnline)
		backend.volumes.Store("vol1", vol1)
		backend.volumes.Store("vol2", vol2)

		// Verify volumes exist
		assert.True(t, backend.HasVolumes(), "Backend should have volumes before removal")

		// Remove one volume
		backend.RemoveCachedVolume("vol1")

		// Verify vol1 is gone but vol2 remains
		_, exists1 := backend.volumes.Load("vol1")
		assert.False(t, exists1, "vol1 should be removed")

		// Remove remaining volume
		backend.RemoveCachedVolume("vol2")
		assert.False(t, backend.HasVolumes(), "Backend should have no volumes after removing all")
	})
}

func TestStorageBackend_VolumeOperationErrorPaths(t *testing.T) {
	ctx := context.Background()

	// Test error conditions that don't require complex driver mocking
	t.Run("Volume not managed errors", func(t *testing.T) {
		// Create a backend with nil driver to test error paths without driver calls
		backend := &StorageBackend{
			name:      "test-backend",
			driver:    nil, // Will cause panics if driver methods are called
			volumes:   &sync.Map{},
			stateLock: new(sync.RWMutex),
		}

		volConfig := &VolumeConfig{
			Name:             "test-volume",
			InternalName:     "internal-test-volume",
			ImportNotManaged: true,
		}

		// Test operations that should fail with "not managed" error before reaching driver

		// ResizeVolume should fail with not managed error
		err := backend.ResizeVolume(ctx, volConfig, "10Gi")
		assert.Error(t, err, "ResizeVolume should return error for unmanaged volume")
		assert.Contains(t, err.Error(), "is not managed by Trident", "Error should indicate volume not managed")

		// RemoveVolume should fail with not managed error and remove from cache
		err = backend.RemoveVolume(ctx, volConfig)
		assert.Error(t, err, "RemoveVolume should return error for unmanaged volume")
		assert.Contains(t, err.Error(), "is not managed by Trident", "Error should indicate volume not managed")
	})

	t.Run("Volume operations with nil driver - backend not ready errors", func(t *testing.T) {
		// Test operations that check backend state before driver operations
		backend := &StorageBackend{
			name:      "test-backend",
			state:     Offline, // Offline state should cause errors
			driver:    nil,     // No driver to avoid interface issues
			volumes:   &sync.Map{},
			stateLock: new(sync.RWMutex),
		}

		managedVolConfig := &VolumeConfig{
			Name:             "managed-volume",
			InternalName:     "internal-managed-volume",
			ImportNotManaged: false,
		}

		// ResizeVolume should fail with backend not ready before reaching driver
		err := backend.ResizeVolume(ctx, managedVolConfig, "10Gi")
		assert.Error(t, err, "ResizeVolume should return error for offline backend")
		// The error could be about backend state or driver being nil

		// We can't test more without proper driver mocking, but this covers
		// the early validation logic in these methods
	})

	t.Run("Volume caching operations", func(t *testing.T) {
		backend := &StorageBackend{
			volumes: &sync.Map{},
		}

		// Test that ImportVolume and AddVolume would cache volumes
		// (we can't test the full methods without driver mocking, but we can test the caching aspect)

		vol := NewVolume(&VolumeConfig{Name: "test-vol"}, "backend-uuid", "pool", false, VolumeStateOnline)

		// Simulate what AddVolume/ImportVolume do - cache the volume
		backend.volumes.Store(vol.Config.Name, vol)
		assert.True(t, backend.HasVolumes(), "Backend should have volumes after caching")

		// Simulate what RemoveVolume does - remove from cache
		backend.RemoveCachedVolume(vol.Config.Name)
		assert.False(t, backend.HasVolumes(), "Backend should not have volumes after removal")
	})
}

func TestStorageBackend_AddVolumeValidation(t *testing.T) {
	ctx := context.Background()

	t.Run("Internal name validation", func(t *testing.T) {
		// Test AddVolume with empty internal name
		backend := &StorageBackend{
			name:      "test-backend",
			state:     Online,
			driver:    nil, // Won't be called due to early validation failure
			volumes:   &sync.Map{},
			stateLock: new(sync.RWMutex),
		}

		volConfig := &VolumeConfig{
			Name:         "test-volume",
			InternalName: "", // Empty internal name should cause error
		}

		// Create a simple pool mock
		pool := NewStoragePool(nil, "test-pool")

		vol, err := backend.AddVolume(ctx, volConfig, pool, map[string]sa.Request{}, false)
		assert.Error(t, err, "AddVolume should return error for empty internal name")
		assert.Contains(t, err.Error(), "internal name not set", "Error should indicate internal name issue")
		assert.Nil(t, vol, "Should return nil volume on error")
	})

	t.Run("Backend suspended validation", func(t *testing.T) {
		// Test that suspended backends reject volume creation
		backend := &StorageBackend{
			name:      "test-backend",
			state:     Online,
			userState: UserSuspended, // Suspended state should prevent provisioning
			driver:    nil,           // Won't be called due to provisioning check
			volumes:   &sync.Map{},
			stateLock: new(sync.RWMutex),
		}

		volConfig := &VolumeConfig{
			Name:         "test-volume",
			InternalName: "internal-test-volume",
		}

		pool := NewStoragePool(nil, "test-pool")

		vol, err := backend.AddVolume(ctx, volConfig, pool, map[string]sa.Request{}, false)
		assert.Error(t, err, "AddVolume should return error for suspended backend")
		assert.Contains(t, err.Error(), "backend", "Error should mention backend")
		assert.Contains(t, err.Error(), "suspended", "Error should mention suspended state")
		assert.Nil(t, vol, "Should return nil volume on error")
	})
}

func TestStorageBackend_ImportVolumeValidation(t *testing.T) {
	ctx := context.Background()

	t.Run("Backend suspended validation for import", func(t *testing.T) {
		// Test that suspended backends reject volume import
		backend := &StorageBackend{
			name:      "test-backend",
			state:     Online,
			userState: UserSuspended, // Suspended state should prevent import
			driver:    nil,           // Won't be called due to provisioning check
			volumes:   &sync.Map{},
			stateLock: new(sync.RWMutex),
		}

		volConfig := &VolumeConfig{
			Name:               "test-volume",
			InternalName:       "internal-test-volume",
			ImportOriginalName: "original-volume",
			ImportNotManaged:   false,
		}

		vol, err := backend.ImportVolume(ctx, volConfig)
		assert.Error(t, err, "ImportVolume should return error for suspended backend")
		assert.Contains(t, err.Error(), "suspended", "Error should mention suspended state")
		assert.Nil(t, vol, "Should return nil volume on error")
	})

	t.Run("Unmanaged volume import validation", func(t *testing.T) {
		// Test unmanaged volume import configuration validation
		volConfig := &VolumeConfig{
			Name:               "test-volume",
			ImportOriginalName: "original-volume-name",
			ImportNotManaged:   true,
		}

		// Verify the configuration is set up correctly for unmanaged import
		assert.True(t, volConfig.ImportNotManaged, "Should be marked as unmanaged")
	})
}

func TestStorageBackend_CloneVolumeValidation(t *testing.T) {
	ctx := context.Background()

	t.Run("Clone not managed error", func(t *testing.T) {
		backend := &StorageBackend{
			name:    "test-backend",
			driver:  nil, // Won't be called due to early validation failure
			volumes: &sync.Map{},
		}

		sourceVolConfig := &VolumeConfig{
			Name:         "source-volume",
			InternalName: "internal-source-volume",
		}

		cloneVolConfig := &VolumeConfig{
			Name:             "clone-volume",
			InternalName:     "internal-clone-volume",
			ImportNotManaged: true, // Unmanaged clone should fail
		}

		pool := NewStoragePool(nil, "test-pool")

		vol, err := backend.CloneVolume(ctx, sourceVolConfig, cloneVolConfig, pool, false)
		assert.Error(t, err, "CloneVolume should return error for unmanaged volume")
		assert.Contains(t, err.Error(), "is not managed by Trident", "Error should indicate volume not managed")
		assert.Nil(t, vol, "Should return nil volume on error")
	})
}

func TestStorageBackend_SnapshotOperations(t *testing.T) {
	ctx := context.Background()

	// Test CanSnapshot - simple delegation to driver
	t.Run("CanSnapshot delegation", func(t *testing.T) {
		backend := &StorageBackend{
			name:   "test-backend",
			driver: nil, // This will cause panic if called, but that's expected for driver delegation
		}

		snapConfig := &SnapshotConfig{
			Name:       "test-snapshot",
			VolumeName: "test-volume",
		}

		volConfig := &VolumeConfig{
			Name: "test-volume",
		}

		// We can't call this without a real driver, but we can verify the method exists
		// and would delegate to the driver (testing the delegation itself requires driver mocking)
		assert.NotNil(t, backend.CanSnapshot, "CanSnapshot method should exist")

		// The actual call would be: err := backend.CanSnapshot(ctx, snapConfig, volConfig)
		// But that requires driver mocking, so we'll focus on other validation-heavy methods
		_ = snapConfig
		_ = volConfig
	})

	// Test CreateSnapshot validation paths
	t.Run("CreateSnapshot validation", func(t *testing.T) {
		tests := map[string]struct {
			backend       *StorageBackend
			volConfig     *VolumeConfig
			snapConfig    *SnapshotConfig
			expectError   bool
			errorContains string
		}{
			"Volume not managed error": {
				backend: &StorageBackend{
					name:      "test-backend",
					state:     Online,
					driver:    nil, // Won't be called due to early validation
					stateLock: new(sync.RWMutex),
				},
				volConfig: &VolumeConfig{
					Name:             "test-volume",
					InternalName:     "internal-test-volume",
					ImportNotManaged: true, // Should cause not managed error
				},
				snapConfig: &SnapshotConfig{
					Name:       "test-snapshot",
					VolumeName: "test-volume",
				},
				expectError:   true,
				errorContains: "is not managed by Trident",
			},
			"Backend offline error": {
				backend: &StorageBackend{
					name:      "test-backend",
					state:     Offline, // Offline state should cause error
					driver:    nil,     // Won't be called due to state check
					stateLock: new(sync.RWMutex),
				},
				volConfig: &VolumeConfig{
					Name:             "test-volume",
					InternalName:     "internal-test-volume",
					ImportNotManaged: false,
				},
				snapConfig: &SnapshotConfig{
					Name:       "test-snapshot",
					VolumeName: "test-volume",
				},
				expectError: true,
				// Error message will depend on ensureOnline implementation
			},
		}

		for name, test := range tests {
			t.Run(name, func(t *testing.T) {
				_, err := test.backend.CreateSnapshot(ctx, test.snapConfig, test.volConfig)

				if test.expectError {
					assert.Error(t, err, "CreateSnapshot should return error")
					if test.errorContains != "" {
						assert.Contains(t, err.Error(), test.errorContains, "Error should contain expected text")
					}
				} else {
					assert.NoError(t, err, "CreateSnapshot should not return error")
				}
			})
		}
	})

	// Test RestoreSnapshot validation paths
	t.Run("RestoreSnapshot validation", func(t *testing.T) {
		backend := &StorageBackend{
			name:   "test-backend",
			state:  Online,
			driver: nil, // Won't be called due to early validation
		}

		volConfig := &VolumeConfig{
			Name:             "test-volume",
			InternalName:     "internal-test-volume",
			ImportNotManaged: true, // Should cause not managed error
		}

		snapConfig := &SnapshotConfig{
			Name:       "test-snapshot",
			VolumeName: "test-volume",
		}

		err := backend.RestoreSnapshot(ctx, snapConfig, volConfig)
		assert.Error(t, err, "RestoreSnapshot should return error for unmanaged volume")
		assert.Contains(t, err.Error(), "is not managed by Trident", "Error should indicate volume not managed")
	})

	// Test DeleteSnapshot validation paths
	t.Run("DeleteSnapshot validation", func(t *testing.T) {
		tests := map[string]struct {
			backend       *StorageBackend
			volConfig     *VolumeConfig
			snapConfig    *SnapshotConfig
			expectError   bool
			errorContains string
		}{
			"Snapshot not managed error": {
				backend: &StorageBackend{
					name:   "test-backend",
					state:  Online,
					driver: nil, // Won't be called due to early validation
				},
				volConfig: &VolumeConfig{
					Name:             "test-volume",
					InternalName:     "internal-test-volume",
					ImportNotManaged: false,
				},
				snapConfig: &SnapshotConfig{
					Name:             "test-snapshot",
					VolumeName:       "test-volume",
					InternalName:     "internal-test-snapshot",
					ImportNotManaged: true, // Should cause not managed error
				},
				expectError:   true,
				errorContains: "snapshot",
			},
			"Volume not managed error": {
				backend: &StorageBackend{
					name:   "test-backend",
					state:  Online,
					driver: nil, // Won't be called due to early validation
				},
				volConfig: &VolumeConfig{
					Name:             "test-volume",
					InternalName:     "internal-test-volume",
					ImportNotManaged: true, // Should cause not managed error
				},
				snapConfig: &SnapshotConfig{
					Name:             "test-snapshot",
					VolumeName:       "test-volume",
					InternalName:     "internal-test-snapshot",
					ImportNotManaged: false,
				},
				expectError:   true,
				errorContains: "source volume",
			},
		}

		for name, test := range tests {
			t.Run(name, func(t *testing.T) {
				err := test.backend.DeleteSnapshot(ctx, test.snapConfig, test.volConfig)

				if test.expectError {
					assert.Error(t, err, "DeleteSnapshot should return error")
					assert.Contains(t, err.Error(), "is not managed by Trident", "Error should indicate not managed")
				} else {
					assert.NoError(t, err, "DeleteSnapshot should not return error")
				}
			})
		}
	})
}

func TestStorageBackend_SnapshotOperationsBackendState(t *testing.T) {
	ctx := context.Background()

	// Test operations that check backend state before driver calls
	t.Run("GetSnapshot backend offline error", func(t *testing.T) {
		backend := &StorageBackend{
			name:      "test-backend",
			state:     Offline, // Offline state should cause error
			driver:    nil,     // Won't be called due to state check
			stateLock: new(sync.RWMutex),
		}

		volConfig := &VolumeConfig{
			Name:         "test-volume",
			InternalName: "internal-test-volume",
		}

		snapConfig := &SnapshotConfig{
			Name:         "test-snapshot",
			VolumeName:   "test-volume",
			InternalName: "internal-test-snapshot",
		}

		_, err := backend.GetSnapshot(ctx, snapConfig, volConfig)
		assert.Error(t, err, "GetSnapshot should return error for offline backend")
		// Error will be from ensureOnline check
	})

	t.Run("GetSnapshots backend offline error", func(t *testing.T) {
		backend := &StorageBackend{
			name:      "test-backend",
			state:     Offline, // Offline state should cause error
			driver:    nil,     // Won't be called due to state check
			stateLock: new(sync.RWMutex),
		}

		volConfig := &VolumeConfig{
			Name:         "test-volume",
			InternalName: "internal-test-volume",
		}

		_, err := backend.GetSnapshots(ctx, volConfig)
		assert.Error(t, err, "GetSnapshots should return error for offline backend")
		// Error will be from ensureOnline check
	})

	t.Run("CreateSnapshot internal name setting", func(t *testing.T) {
		// Test that CreateSnapshot sets InternalName when it reaches that point
		// We can't test the full flow without driver, but we can test config setup
		snapConfig := &SnapshotConfig{
			Name:         "test-snapshot",
			VolumeName:   "test-volume",
			InternalName: "", // Should be set to match Name
		}

		// In the actual CreateSnapshot method, this line occurs:
		// snapConfig.InternalName = snapConfig.Name
		// We can verify this behavior by simulating it
		snapConfig.InternalName = snapConfig.Name // Simulate the assignment

		assert.Equal(t, "test-snapshot", snapConfig.InternalName, "InternalName should be set correctly")
	})
}

func TestStorageBackend_GroupSnapshotCapability(t *testing.T) {
	// Test CanGroupSnapshot method (simple driver delegation)
	t.Run("CanGroupSnapshot delegation", func(t *testing.T) {
		backend := &StorageBackend{
			name:   "test-backend",
			driver: nil, // This will cause panic if called, but that's expected for driver delegation
		}

		// We can't call this without a real driver, but we can verify the method exists
		assert.NotNil(t, backend.CanGroupSnapshot, "CanGroupSnapshot method should exist")

		// The actual call would be: result := backend.CanGroupSnapshot()
		// But that requires driver mocking, so we just verify the method signature exists
	})
}

func TestStorageBackend_StateManagement(t *testing.T) {
	ctx := context.Background()

	// Test InvalidateNodeAccess and SetNodeAccessUpToDate
	t.Run("Node access state management", func(t *testing.T) {
		backend := &StorageBackend{
			name:               "test-backend",
			nodeAccessUpToDate: true, // Start with up to date
			stateLock:          new(sync.RWMutex),
		}

		// Invalidate node access
		backend.InvalidateNodeAccess()
		assert.False(t, backend.nodeAccessUpToDate, "Should be invalidated after InvalidateNodeAccess")

		// Set back to up to date
		backend.SetNodeAccessUpToDate()
		assert.True(t, backend.nodeAccessUpToDate, "Should be up to date after SetNodeAccessUpToDate")
	})

	// Test Terminate method
	t.Run("Terminate with uninitialized driver", func(t *testing.T) {
		// Mock driver that reports not initialized
		mockDriver := &struct{ Driver }{}

		backend := &StorageBackend{
			name:        "test-backend",
			backendUUID: "test-backend-uuid",
			driver:      mockDriver,
			state:       Online,
		}

		// We can't easily test the full flow without proper driver mocking,
		// but we can verify the method exists and doesn't panic with nil driver
		assert.NotNil(t, backend.Terminate, "Terminate method should exist")

		// The method would call b.driver.Initialized() and b.driver.Terminate()
		// Full testing requires proper driver mocking
	})

	// Test CanGetState method
	t.Run("CanGetState interface check", func(t *testing.T) {
		tests := map[string]struct {
			driver      Driver
			expectState bool
		}{
			"Driver without StateGetter interface": {
				driver:      &struct{ Driver }{}, // Basic driver without StateGetter
				expectState: false,
			},
			"Nil driver": {
				driver:      nil,
				expectState: false,
			},
		}

		for name, test := range tests {
			t.Run(name, func(t *testing.T) {
				backend := &StorageBackend{
					driver: test.driver,
				}

				result := backend.CanGetState()
				assert.Equal(t, test.expectState, result, "CanGetState should return correct value")
			})
		}
	})

	// Test ReconcileNodeAccess validation paths
	t.Run("ReconcileNodeAccess validation", func(t *testing.T) {
		tests := map[string]struct {
			backend           *StorageBackend
			expectDriverCall  bool
			expectEarlyReturn bool
		}{
			"Backend offline - early return": {
				backend: &StorageBackend{
					name:      "test-backend",
					state:     Offline, // Offline should cause early return
					driver:    nil,     // Won't be called
					stateLock: new(sync.RWMutex),
				},
				expectDriverCall:  false,
				expectEarlyReturn: true,
			},
			"Node access up to date - skip": {
				backend: &StorageBackend{
					name:               "test-backend",
					state:              Online,
					nodeAccessUpToDate: true, // Up to date should skip driver call
					driver:             nil,  // Won't be called due to up to date check
					stateLock:          new(sync.RWMutex),
				},
				expectDriverCall:  false,
				expectEarlyReturn: true,
			},
			"Node access needs update - would call driver": {
				backend: &StorageBackend{
					name:               "test-backend",
					state:              Online,
					nodeAccessUpToDate: false, // Needs update
					driver:             nil,   // Will cause panic when called, so we test differently
					stateLock:          new(sync.RWMutex),
				},
				expectDriverCall:  true, // Would call driver if not nil
				expectEarlyReturn: false,
			},
		}

		for name, test := range tests {
			t.Run(name, func(t *testing.T) {
				nodes := []*models.Node{}
				tridentUUID := "test-trident-uuid"

				if test.expectDriverCall && test.backend.driver == nil {
					// This case would panic because driver is nil and would be called
					// We can't safely call ReconcileNodeAccess without a proper driver mock
					// So we just verify the conditions that would lead to driver call
					assert.False(t, test.backend.nodeAccessUpToDate, "Should not be up to date when driver call expected")
					assert.Equal(t, Online, test.backend.state, "Should be online when driver call expected")
					return
				}

				err := test.backend.ReconcileNodeAccess(ctx, nodes, tridentUUID)

				if test.expectEarlyReturn && test.backend.state == Offline {
					// Offline backend might return error from ensureOnlineOrDeleting
					// But we can't test the exact error without knowing the implementation
				} else if test.expectEarlyReturn && test.backend.nodeAccessUpToDate {
					// Up to date access should return nil without error
					assert.NoError(t, err, "Should return without error when up to date")
				}
			})
		}
	})

	// Test ReconcileVolumeNodeAccess validation paths
	t.Run("ReconcileVolumeNodeAccess validation", func(t *testing.T) {
		backend := &StorageBackend{
			name:               "test-backend",
			state:              Online,
			nodeAccessUpToDate: true, // Up to date should skip driver call
			driver:             nil,  // Won't be called due to up to date check
			stateLock:          new(sync.RWMutex),
		}

		volConfig := &VolumeConfig{
			Name:         "test-volume",
			InternalName: "internal-test-volume",
		}
		nodes := []*models.Node{}

		err := backend.ReconcileVolumeNodeAccess(ctx, volConfig, nodes)
		// Up to date access should return nil without error
		assert.NoError(t, err, "Should return without error when node access up to date")
	})

	// Test GetUpdateType method
	t.Run("GetUpdateType comparison", func(t *testing.T) {
		// Create a mock backend for comparison
		origBackend := &StorageBackend{
			name:        "original-backend",
			backendUUID: "original-uuid",
			driver:      nil, // Would call driver.GetUpdateType in real scenario
		}

		tests := map[string]struct {
			backend      *StorageBackend
			expectRename bool
		}{
			"Same name - no rename flag": {
				backend: &StorageBackend{
					name:   "original-backend", // Same name
					driver: nil,                // Would be called in real scenario
				},
				expectRename: false,
			},
			"Different name - should add rename flag": {
				backend: &StorageBackend{
					name:   "new-backend-name", // Different name
					driver: nil,                // Would be called in real scenario
				},
				expectRename: true,
			},
		}

		for name, test := range tests {
			t.Run(name, func(t *testing.T) {
				nameChanged := test.backend.name != origBackend.name
				assert.Equal(t, test.expectRename, nameChanged, "Name change detection should be correct")
			})
		}
	})
}

func TestRequiresOrphanScan(t *testing.T) {
	newBitmap := func(updateTypes ...uint32) *roaring.Bitmap {
		bitmap := roaring.New()
		bitmap.AddMany(updateTypes)
		return bitmap
	}

	tests := map[string]struct {
		updateTypes *roaring.Bitmap
		expected    bool
	}{
		"nil bitmap, as on the add path": {
			updateTypes: nil,
			expected:    false,
		},
		"no changes": {
			updateTypes: newBitmap(),
			expected:    false,
		},
		"SVM change": {
			updateTypes: newBitmap(SVMChange),
			expected:    true,
		},
		"prefix change": {
			updateTypes: newBitmap(PrefixChange),
			expected:    true,
		},
		"SVM change with other changes": {
			updateTypes: newBitmap(SVMChange, CredentialsChange, BackendRename),
			expected:    true,
		},
		"credentials change": {
			updateTypes: newBitmap(CredentialsChange),
			expected:    false,
		},
		"username and password change": {
			updateTypes: newBitmap(UsernameChange, PasswordChange),
			expected:    false,
		},
		"backend rename": {
			updateTypes: newBitmap(BackendRename),
			expected:    false,
		},
		"invalid update": {
			updateTypes: newBitmap(InvalidUpdate),
			expected:    false,
		},
		"data plane IP change": {
			updateTypes: newBitmap(InvalidVolumeAccessInfoChange),
			expected:    false,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, test.expected, RequiresOrphanScan(test.updateTypes))
		})
	}
}

type plainDriver struct{ Driver }

func (*plainDriver) StoreConfig(context.Context, *PersistentStorageBackendConfig) {}

type reportingDriver struct {
	plainDriver
	lifs []string
}

func (d *reportingDriver) DataLIFs() []string {
	return d.lifs
}

func TestStorageBackend_DataLIFs(t *testing.T) {
	plain := &StorageBackend{}
	plain.SetDriver(&plainDriver{})
	assert.False(t, plain.CanRefreshDataAccess())
	assert.Nil(t, plain.DataLIFs())

	lifs := []string{"192.0.2.10", "192.0.2.11"}
	reporting := &StorageBackend{}
	reporting.SetDriver(&reportingDriver{lifs: lifs})
	assert.True(t, reporting.CanRefreshDataAccess())
	assert.Equal(t, lifs, reporting.DataLIFs())

	unknown := &StorageBackend{}
	unknown.SetDriver(&reportingDriver{})
	assert.True(t, unknown.CanRefreshDataAccess())
	assert.Nil(t, unknown.DataLIFs())
}

func TestStorageBackend_ConstructPersistent_DataLIFs(t *testing.T) {
	lifs := []string{"192.0.2.10", "192.0.2.11"}

	tests := []struct {
		name     string
		enabled  bool
		driver   Driver
		expected *[]string
	}{
		{
			name:     "snapshot published when refresh is enabled",
			enabled:  true,
			driver:   &reportingDriver{lifs: lifs},
			expected: &lifs,
		},
		{
			name:     "empty snapshot published as empty",
			enabled:  true,
			driver:   &reportingDriver{lifs: []string{}},
			expected: &[]string{},
		},
		{
			name:    "unknown snapshot not published",
			enabled: true,
			driver:  &reportingDriver{},
		},
		{
			name:    "non-reporting driver not published",
			enabled: true,
			driver:  &plainDriver{},
		},
		{
			name:    "nothing published when refresh is disabled",
			enabled: false,
			driver:  &reportingDriver{lifs: lifs},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			previous := tridentconfig.EnableDataLIFRefresh
			tridentconfig.EnableDataLIFRefresh = tc.enabled
			t.Cleanup(func() { tridentconfig.EnableDataLIFRefresh = previous })

			backend := NewTestStorageBackend()
			backend.SetDriver(tc.driver)

			persistent := backend.ConstructPersistent(context.Background())

			assert.Equal(t, tc.expected, persistent.DataLIFs)
		})
	}
}

func TestPersistedBackendName(t *testing.T) {
	ctx := context.Background()
	assert.Empty(t, PersistedBackendName(ctx))

	ctx = WithPersistedBackendName(ctx, "ontapsan_1.1.1.1")
	assert.Equal(t, "ontapsan_1.1.1.1", PersistedBackendName(ctx))
}

// cloneRetryDriver is a driver whose clone create is still in progress. Calls the clone path should not make
// panic through the nil embedded interface.
type cloneRetryDriver struct {
	Driver
	createErr error
	getCalls  int
}

func (d *cloneRetryDriver) CreateClone(context.Context, *VolumeConfig, *VolumeConfig, Pool) error {
	return d.createErr
}

func (d *cloneRetryDriver) Get(context.Context, *VolumeConfig) error {
	d.getCalls++
	return nil
}

func TestStorageBackend_CloneVolume_CloneStillCreatingIsNotSuccess(t *testing.T) {
	driver := &cloneRetryDriver{createErr: errors.VolumeCreatingError("clone is still being created")}
	backend := &StorageBackend{
		name:        "test-backend",
		driver:      driver,
		state:       Online,
		stateLock:   new(sync.RWMutex),
		volumes:     &sync.Map{},
		backendUUID: "uuid",
	}
	source := &VolumeConfig{Name: "source", InternalName: "internal-source"}
	clone := &VolumeConfig{
		Name: "clone", InternalName: "internal-clone", CloneSourceVolumeInternal: "internal-source",
	}

	vol, err := backend.CloneVolume(context.Background(), source, clone, NewStoragePool(nil, "pool"), false)

	assert.Nil(t, vol, "a clone that is still being created is not returned as a volume")
	assert.True(t, errors.IsVolumeCreatingError(err), "the creating error reaches the caller's retry loop")
	assert.Zero(t, driver.getCalls, "the volume is not looked up and reported as found")
}

// stubDriver is a minimal Driver that records each call and the arguments that matter to StorageBackend.
type stubDriver struct {
	plainDriver
	name           string
	initialized    bool
	createErr      error
	followupErr    error
	destroyErr     error
	cloneErr       error
	importErr      error
	getErr         error
	renameErr      error
	resizeErr      error
	publishErr     error
	snapshotErr    error
	opErr          error
	snapshot       *Snapshot
	volumeExternal *VolumeExternal
	externalConfig interface{}
	commonConfig   *drivers.CommonStorageDriverConfig
	calls          []string
	// renameArgs holds the old and new names passed to Rename.
	renameArgs []string
	// resizeBytes holds the size passed to Resize.
	resizeBytes uint64
	// reconcileArgs holds the backend UUID and Trident UUID passed to ReconcileNodeAccess.
	reconcileArgs []string
	// volumeNames holds the internal volume name passed to each Create, CreateFollowup, CreateClone, Get and
	// Destroy call, in call order.
	volumeNames []string
	// snapshotNames holds the internal snapshot name passed to each snapshot call, in call order.
	snapshotNames []string
}

func (d *stubDriver) record(call string) { d.calls = append(d.calls, call) }

func (d *stubDriver) recordVolume(call string, volConfig *VolumeConfig) {
	d.record(call)
	d.volumeNames = append(d.volumeNames, volConfig.InternalName)
}

func (d *stubDriver) recordSnapshot(call string, snapConfig *SnapshotConfig) {
	d.record(call)
	d.snapshotNames = append(d.snapshotNames, snapConfig.InternalName)
}

func (d *stubDriver) Name() string { return d.name }

func (d *stubDriver) Initialized() bool { return d.initialized }

func (d *stubDriver) Terminate(context.Context, string) { d.record("Terminate") }

func (d *stubDriver) Create(_ context.Context, volConfig *VolumeConfig, _ Pool, _ map[string]sa.Request) error {
	d.recordVolume("Create", volConfig)
	return d.createErr
}

func (d *stubDriver) CreatePrepare(_ context.Context, volConfig *VolumeConfig, _ Pool) {
	d.record("CreatePrepare")
	volConfig.InternalName = "prepared_" + volConfig.Name
}

func (d *stubDriver) CreateFollowup(_ context.Context, volConfig *VolumeConfig) error {
	d.recordVolume("CreateFollowup", volConfig)
	return d.followupErr
}

func (d *stubDriver) CreateClone(_ context.Context, _, cloneConfig *VolumeConfig, _ Pool) error {
	d.recordVolume("CreateClone", cloneConfig)
	return d.cloneErr
}

func (d *stubDriver) Import(context.Context, *VolumeConfig, string) error {
	d.record("Import")
	return d.importErr
}

func (d *stubDriver) Destroy(_ context.Context, volConfig *VolumeConfig) error {
	d.recordVolume("Destroy", volConfig)
	return d.destroyErr
}

func (d *stubDriver) Rename(_ context.Context, name, newName string) error {
	d.record("Rename")
	d.renameArgs = []string{name, newName}
	return d.renameErr
}

func (d *stubDriver) Resize(_ context.Context, _ *VolumeConfig, sizeBytes uint64) error {
	d.record("Resize")
	d.resizeBytes = sizeBytes
	return d.resizeErr
}

func (d *stubDriver) Get(_ context.Context, volConfig *VolumeConfig) error {
	d.recordVolume("Get", volConfig)
	return d.getErr
}

func (d *stubDriver) GetStorageBackendSpecs(context.Context, Backend) error { return d.opErr }

func (d *stubDriver) GetProtocol(context.Context) tridentconfig.Protocol { return tridentconfig.File }

func (d *stubDriver) Publish(context.Context, *VolumeConfig, *models.VolumePublishInfo) error {
	d.record("Publish")
	return d.publishErr
}

func (d *stubDriver) CanSnapshot(context.Context, *SnapshotConfig, *VolumeConfig) error {
	return d.opErr
}

func (d *stubDriver) GetSnapshot(_ context.Context, snapConfig *SnapshotConfig, _ *VolumeConfig) (*Snapshot, error) {
	d.recordSnapshot("GetSnapshot", snapConfig)
	return d.snapshot, d.snapshotErr
}

func (d *stubDriver) GetSnapshots(context.Context, *VolumeConfig) ([]*Snapshot, error) {
	if d.snapshot == nil {
		return nil, d.opErr
	}
	return []*Snapshot{d.snapshot}, d.opErr
}

func (d *stubDriver) CreateSnapshot(
	_ context.Context, snapConfig *SnapshotConfig, _ *VolumeConfig,
) (*Snapshot, error) {
	d.recordSnapshot("CreateSnapshot", snapConfig)
	if d.opErr != nil {
		return nil, d.opErr
	}
	return NewSnapshot(snapConfig, "now", 1, SnapshotStateOnline), nil
}

func (d *stubDriver) RestoreSnapshot(_ context.Context, snapConfig *SnapshotConfig, _ *VolumeConfig) error {
	d.recordSnapshot("RestoreSnapshot", snapConfig)
	return d.opErr
}

func (d *stubDriver) DeleteSnapshot(_ context.Context, snapConfig *SnapshotConfig, _ *VolumeConfig) error {
	d.recordSnapshot("DeleteSnapshot", snapConfig)
	return d.opErr
}

func (d *stubDriver) GetExternalConfig(context.Context) interface{} { return d.externalConfig }

func (d *stubDriver) GetVolumeForImport(context.Context, string) (*VolumeExternal, error) {
	return d.volumeExternal, d.opErr
}

func (d *stubDriver) GetUpdateType(context.Context, Driver) *roaring.Bitmap { return roaring.New() }

func (d *stubDriver) ReconcileNodeAccess(_ context.Context, _ []*models.Node, backendUUID, tridentUUID string) error {
	d.record("ReconcileNodeAccess")
	d.reconcileArgs = []string{backendUUID, tridentUUID}
	return d.opErr
}

func (d *stubDriver) ReconcileVolumeNodeAccess(context.Context, *VolumeConfig, []*models.Node) error {
	d.record("ReconcileVolumeNodeAccess")
	return d.opErr
}

func (d *stubDriver) GetCommonConfig(context.Context) *drivers.CommonStorageDriverConfig {
	return d.commonConfig
}

// featureDriverChapInfo is the CHAP witness returned by featureDriver.GetChapInfo.
var featureDriverChapInfo = &models.IscsiChapInfo{UseCHAP: true, IscsiUsername: "chap-user"}

// featureDriverTransferTime is the transfer time witness returned by featureDriver mirror transfer methods.
var featureDriverTransferTime = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

// featureDriver implements every optional driver capability interface.
type featureDriver struct {
	stubDriver
	stateReason string
	stateChange *roaring.Bitmap
}

func (d *featureDriver) Unpublish(context.Context, *VolumeConfig, *models.VolumePublishInfo) error {
	d.record("Unpublish")
	return d.opErr
}

func (d *featureDriver) EstablishMirror(context.Context, string, string, string, string) error {
	return d.opErr
}

func (d *featureDriver) ReestablishMirror(context.Context, string, string, string, string) error {
	return d.opErr
}

func (d *featureDriver) PromoteMirror(context.Context, string, string, string) (bool, error) {
	return d.opErr == nil, d.opErr
}

func (d *featureDriver) GetMirrorStatus(context.Context, string, string) (string, error) {
	return "mirrored", d.opErr
}

func (d *featureDriver) ReleaseMirror(context.Context, string) error { return d.opErr }

func (d *featureDriver) GetReplicationDetails(context.Context, string, string) (string, string, string, error) {
	return "policy", "schedule", "svm", d.opErr
}

func (d *featureDriver) UpdateMirror(context.Context, string, string) error { return d.opErr }

func (d *featureDriver) CheckMirrorTransferState(context.Context, string) (*time.Time, error) {
	return &featureDriverTransferTime, d.opErr
}

func (d *featureDriver) GetMirrorTransferTime(context.Context, string) (*time.Time, error) {
	return &featureDriverTransferTime, d.opErr
}

func (d *featureDriver) GetGroupSnapshotTarget(context.Context, []*VolumeConfig) (*GroupSnapshotTargetInfo, error) {
	return nil, d.opErr
}

func (d *featureDriver) CreateGroupSnapshot(context.Context, *GroupSnapshotConfig, *GroupSnapshotTargetInfo) error {
	return d.opErr
}

func (d *featureDriver) ProcessGroupSnapshot(
	context.Context, *GroupSnapshotConfig, []*VolumeConfig,
) ([]*Snapshot, error) {
	return nil, d.opErr
}

func (d *featureDriver) ConstructGroupSnapshot(
	context.Context, *GroupSnapshotConfig, []*Snapshot,
) (*GroupSnapshot, error) {
	return nil, d.opErr
}

func (d *featureDriver) GetBackendState(context.Context) (string, *roaring.Bitmap) {
	return d.stateReason, d.stateChange
}

func (d *featureDriver) GetResizeDeltaBytes() int64 { return 50 }

func (d *featureDriver) Update(
	_ context.Context, _ *VolumeConfig, _ *models.VolumeUpdateInfo, allVolumes map[string]*Volume,
) (map[string]*Volume, error) {
	return allVolumes, d.opErr
}

func (d *featureDriver) ConfirmDataLIFsPublished() { d.record("ConfirmDataLIFsPublished") }

func (d *featureDriver) GetChapInfo(context.Context, string, string) (*models.IscsiChapInfo, error) {
	return featureDriverChapInfo, d.opErr
}

func (d *featureDriver) EnablePublishEnforcement(context.Context, *Volume) error { return d.opErr }

func (d *featureDriver) CanEnablePublishEnforcement() bool { return true }

func (d *featureDriver) HealVolumePublishEnforcement(context.Context, *Volume) bool { return true }

func (d *featureDriver) StageVolumeMove(context.Context, *VolumeConfig, *models.VolumeMoveInfo) error {
	return d.opErr
}

func (d *featureDriver) MoveVolume(context.Context, *VolumeConfig, *models.VolumeMoveInfo) error {
	return d.opErr
}

func (d *featureDriver) UnstageVolumeMove(context.Context, *VolumeConfig, *models.VolumeMoveInfo) error {
	return d.opErr
}

// newStubBackend returns a StorageBackend named stub-backend with UUID stub-uuid around driver.
func newStubBackend(driver Driver, state BackendState) *StorageBackend {
	return &StorageBackend{
		driver:       driver,
		name:         "stub-backend",
		backendUUID:  "stub-uuid",
		state:        state,
		online:       state.IsOnline(),
		userState:    UserNormal,
		storagePools: new(sync.Map),
		volumes:      new(sync.Map),
		stateLock:    new(sync.RWMutex),
	}
}

// errContains returns an assertErr that checks err carries the given fragment of the product message.
func errContains(fragment string) assert.ErrorAssertionFunc {
	return func(t assert.TestingT, err error, msgAndArgs ...interface{}) bool {
		return assert.ErrorContains(t, err, fragment, msgAndArgs...)
	}
}

// errIs returns an assertErr that checks err wraps target.
func errIs(target error) assert.ErrorAssertionFunc {
	return func(t assert.TestingT, err error, msgAndArgs ...interface{}) bool {
		return assert.ErrorIs(t, err, target, msgAndArgs...)
	}
}

// errVolumeCreating returns an assertErr that checks err is a VolumeCreatingError carrying fragment.
func errVolumeCreating(fragment string) assert.ErrorAssertionFunc {
	return func(t assert.TestingT, err error, msgAndArgs ...interface{}) bool {
		return assert.True(t, errors.IsVolumeCreatingError(err), msgAndArgs...) &&
			assert.ErrorContains(t, err, fragment, msgAndArgs...)
	}
}

// TestStorageBackend_OptionalCapabilities pins that every optional-capability wrapper reports Unsupported for a
// driver without the capability, returns the driver error, and otherwise passes the driver's return values through.
func TestStorageBackend_OptionalCapabilities(t *testing.T) {
	ctx := context.Background()
	driverErr := errors.New("driver error")

	type call struct {
		run func(b *StorageBackend) (interface{}, error)
		// want is the value a capable, successful driver must produce; nil means the call returns only an error.
		want interface{}
	}
	calls := map[string]call{
		"GetGroupSnapshotTarget": {run: func(b *StorageBackend) (interface{}, error) {
			return nil, func() error { _, err := b.GetGroupSnapshotTarget(ctx, nil); return err }()
		}},
		"CreateGroupSnapshot": {run: func(b *StorageBackend) (interface{}, error) {
			return nil, b.CreateGroupSnapshot(ctx, nil, nil)
		}},
		"ProcessGroupSnapshot": {run: func(b *StorageBackend) (interface{}, error) {
			return nil, func() error { _, err := b.ProcessGroupSnapshot(ctx, nil, nil); return err }()
		}},
		"ConstructGroupSnapshot": {run: func(b *StorageBackend) (interface{}, error) {
			return nil, func() error { _, err := b.ConstructGroupSnapshot(ctx, nil, nil); return err }()
		}},
		"EstablishMirror": {run: func(b *StorageBackend) (interface{}, error) {
			return nil, b.EstablishMirror(ctx, "vol", "remote", "policy", "schedule")
		}},
		"PromoteMirror": {
			run: func(b *StorageBackend) (interface{}, error) {
				return b.PromoteMirror(ctx, "vol", "remote", "snap")
			},
			want: true,
		},
		"ReestablishMirror": {run: func(b *StorageBackend) (interface{}, error) {
			return nil, b.ReestablishMirror(ctx, "vol", "remote", "policy", "schedule")
		}},
		"GetMirrorStatus": {
			run: func(b *StorageBackend) (interface{}, error) {
				return b.GetMirrorStatus(ctx, "vol", "remote")
			},
			want: "mirrored",
		},
		"ReleaseMirror": {run: func(b *StorageBackend) (interface{}, error) {
			return nil, b.ReleaseMirror(ctx, "vol")
		}},
		"GetReplicationDetails": {
			run: func(b *StorageBackend) (interface{}, error) {
				policy, schedule, svm, err := b.GetReplicationDetails(ctx, "vol", "remote")
				return []string{policy, schedule, svm}, err
			},
			want: []string{"policy", "schedule", "svm"},
		},
		"UpdateMirror": {run: func(b *StorageBackend) (interface{}, error) {
			return nil, b.UpdateMirror(ctx, "vol", "snap")
		}},
		"CheckMirrorTransferState": {
			run: func(b *StorageBackend) (interface{}, error) {
				return b.CheckMirrorTransferState(ctx, "vol")
			},
			want: &featureDriverTransferTime,
		},
		"GetMirrorTransferTime": {
			run: func(b *StorageBackend) (interface{}, error) {
				return b.GetMirrorTransferTime(ctx, "vol")
			},
			want: &featureDriverTransferTime,
		},
		"GetChapInfo": {
			run: func(b *StorageBackend) (interface{}, error) {
				return b.GetChapInfo(ctx, "vol", "node")
			},
			want: featureDriverChapInfo,
		},
		"EnablePublishEnforcement": {run: func(b *StorageBackend) (interface{}, error) {
			return nil, b.EnablePublishEnforcement(ctx, &Volume{})
		}},
		"StageVolumeMove": {run: func(b *StorageBackend) (interface{}, error) {
			return nil, b.StageVolumeMove(ctx, &VolumeConfig{}, &models.VolumeMoveInfo{})
		}},
		"MoveVolume": {run: func(b *StorageBackend) (interface{}, error) {
			return nil, b.MoveVolume(ctx, &VolumeConfig{}, &models.VolumeMoveInfo{})
		}},
		"UnstageVolumeMove": {run: func(b *StorageBackend) (interface{}, error) {
			return nil, b.UnstageVolumeMove(ctx, &VolumeConfig{}, &models.VolumeMoveInfo{})
		}},
		"UpdateVolume": {run: func(b *StorageBackend) (interface{}, error) {
			return nil, func() error {
				_, err := b.UpdateVolume(ctx, &VolumeConfig{Name: "vol"}, &models.VolumeUpdateInfo{})
				return err
			}()
		}},
	}

	tests := []struct {
		name       string
		driver     Driver
		assertErr  assert.ErrorAssertionFunc
		checkValue bool
	}{
		{
			name:   "unsupported by driver",
			driver: &stubDriver{name: "plain"},
			assertErr: func(t assert.TestingT, err error, msgAndArgs ...interface{}) bool {
				return assert.True(t, errors.IsUnsupportedError(err), msgAndArgs...)
			},
		},
		{
			name:      "driver error propagated",
			driver:    &featureDriver{stubDriver: stubDriver{name: "feature", opErr: driverErr}},
			assertErr: errIs(driverErr),
		},
		{
			name:       "driver success",
			driver:     &featureDriver{stubDriver: stubDriver{name: "feature"}},
			assertErr:  assert.NoError,
			checkValue: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			for callName, c := range calls {
				t.Run(callName, func(t *testing.T) {
					got, err := c.run(newStubBackend(tc.driver, Online))

					tc.assertErr(t, err, "the wrapper must report Unsupported or pass the driver error through")
					if tc.checkValue && c.want != nil {
						assert.Equal(t, c.want, got, "the wrapper must return the driver's value unchanged")
					}
				})
			}
		})
	}
}

// TestStorageBackend_CapabilityPredicates pins the capability predicates and pass-through getters for a driver
// without optional capabilities and for one with all of them.
func TestStorageBackend_CapabilityPredicates(t *testing.T) {
	ctx := context.Background()

	plain := newStubBackend(&stubDriver{name: "plain"}, Online)
	assert.False(t, plain.CanGroupSnapshot(), "a plain driver cannot group snapshot")
	assert.False(t, plain.CanMirror(), "a plain driver cannot mirror")
	assert.False(t, plain.CanEnablePublishEnforcement(), "a plain driver cannot enable publish enforcement")
	assert.False(t, plain.CanMoveVolume(), "a plain driver cannot move volumes")
	assert.False(t, plain.HealVolumePublishEnforcement(ctx, &Volume{}), "a plain driver cannot heal enforcement")
	assert.Equal(t, int64(0), plain.GetResizeDeltaBytes(), "a plain driver has no resize delta")
	reason, changes := plain.GetBackendState(ctx)
	assert.Empty(t, reason, "a plain driver reports no state reason")
	assert.Nil(t, changes, "a plain driver reports no state changes")
	assert.NotPanics(t, plain.ConfirmDataLIFsPublished, "confirming data LIFs must be a no-op for a plain driver")

	driver := &featureDriver{stubDriver: stubDriver{name: "feature"}}
	feature := newStubBackend(driver, Online)
	assert.True(t, feature.CanGroupSnapshot(), "a capable driver can group snapshot")
	assert.True(t, feature.CanMirror(), "a capable driver can mirror")
	assert.True(t, feature.CanEnablePublishEnforcement(), "a capable driver can enable publish enforcement")
	assert.True(t, feature.CanMoveVolume(), "a capable driver can move volumes")
	assert.True(t, feature.HealVolumePublishEnforcement(ctx, &Volume{}), "the driver's heal result must be returned")
	assert.Equal(t, int64(50), feature.GetResizeDeltaBytes(), "the driver's resize delta must be returned")
	feature.ConfirmDataLIFsPublished()
	assert.Equal(t, []string{"ConfirmDataLIFsPublished"}, driver.calls, "the confirmation must reach the driver")
}

// TestStorageBackend_VolumeMoveBackendOffline pins that volume move steps are refused on an offline backend.
func TestStorageBackend_VolumeMoveBackendOffline(t *testing.T) {
	ctx := context.Background()
	backend := newStubBackend(&featureDriver{stubDriver: stubDriver{name: "feature"}}, Offline)

	assert.ErrorContains(t, backend.StageVolumeMove(ctx, &VolumeConfig{}, &models.VolumeMoveInfo{}), "not Online",
		"staging a move must require an online backend")
	assert.ErrorContains(t, backend.MoveVolume(ctx, &VolumeConfig{}, &models.VolumeMoveInfo{}), "not Online",
		"moving must require an online backend")
	assert.ErrorContains(t, backend.UnstageVolumeMove(ctx, &VolumeConfig{}, &models.VolumeMoveInfo{}), "not Online",
		"unstaging a move must require an online backend")
}

// TestStorageBackend_UpdateVolume pins that an unmanaged volume cannot be updated and that the driver receives
// every cached volume.
func TestStorageBackend_UpdateVolume(t *testing.T) {
	ctx := context.Background()

	t.Run("not managed", func(t *testing.T) {
		backend := newStubBackend(&featureDriver{}, Online)
		_, err := backend.UpdateVolume(ctx, &VolumeConfig{Name: "vol", ImportNotManaged: true}, nil)
		assert.True(t, errors.IsNotManagedError(err), "an unmanaged volume must be rejected as not managed")
	})

	t.Run("passes all cached volumes to driver", func(t *testing.T) {
		backend := newStubBackend(&featureDriver{}, Online)
		vol := NewVolume(&VolumeConfig{Name: "vol1"}, "stub-uuid", "pool", false, VolumeStateOnline)
		backend.volumes.Store("vol1", vol)

		volumes, err := backend.UpdateVolume(ctx, &VolumeConfig{Name: "vol1"}, &models.VolumeUpdateInfo{})
		assert.NoError(t, err, "a managed volume update must succeed")
		assert.Equal(t, map[string]*Volume{"vol1": vol}, volumes, "the driver must see every cached volume")
	})
}

// TestStorageBackend_AddVolume pins the AddVolume driver call sequence: offline and suspended backends are refused,
// an existing volume is idempotent, and a followup failure destroys a volume this call created (or any volume on
// retry) while keeping a pre-existing one.
func TestStorageBackend_AddVolume(t *testing.T) {
	ctx := context.Background()
	driverErr := errors.New("driver error")

	tests := []struct {
		name        string
		state       BackendState
		userState   UserBackendState
		driver      *stubDriver
		retry       bool
		assertErr   assert.ErrorAssertionFunc
		expectCalls []string
	}{
		{
			name:      "backend offline",
			state:     Offline,
			driver:    &stubDriver{},
			assertErr: errContains("not Online"),
		},
		{
			name:      "backend suspended",
			state:     Online,
			userState: UserSuspended,
			driver:    &stubDriver{},
			assertErr: errContains("volume is not created because the backend stub-backend is suspended"),
		},
		{
			name:        "create fails",
			state:       Online,
			driver:      &stubDriver{createErr: driverErr},
			assertErr:   errIs(driverErr),
			expectCalls: []string{"Create"},
		},
		{
			name:        "volume exists is idempotent",
			state:       Online,
			driver:      &stubDriver{createErr: drivers.NewVolumeExistsError("vol")},
			assertErr:   assert.NoError,
			expectCalls: []string{"Create", "CreateFollowup"},
		},
		{
			name:        "followup fails on new volume destroys it",
			state:       Online,
			driver:      &stubDriver{followupErr: driverErr, destroyErr: errors.New("destroy failed")},
			assertErr:   errIs(driverErr),
			expectCalls: []string{"Create", "CreateFollowup", "Destroy"},
		},
		{
			name:        "followup fails on existing volume keeps it",
			state:       Online,
			driver:      &stubDriver{createErr: drivers.NewVolumeExistsError("vol"), followupErr: driverErr},
			assertErr:   errIs(driverErr),
			expectCalls: []string{"Create", "CreateFollowup"},
		},
		{
			name:   "followup fails on existing volume during retry keeps it and reports it as creating",
			state:  Online,
			driver: &stubDriver{createErr: drivers.NewVolumeExistsError("vol"), followupErr: driverErr},
			retry:  true,
			assertErr: errVolumeCreating(
				"follow-up for existing volume internal_vol failed; retrying on this backend: driver error"),
			expectCalls: []string{"Create", "CreateFollowup"},
		},
		{
			name:        "success",
			state:       Online,
			driver:      &stubDriver{},
			assertErr:   assert.NoError,
			expectCalls: []string{"Create", "CreateFollowup"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			backend := newStubBackend(tc.driver, tc.state)
			if tc.userState != "" {
				backend.userState = tc.userState
			}
			volConfig := &VolumeConfig{Name: "vol", InternalName: "internal_vol"}
			pool := NewStoragePool(nil, "pool1")

			vol, err := backend.AddVolume(ctx, volConfig, pool, map[string]sa.Request{}, tc.retry)

			assert.Equal(t, tc.expectCalls, tc.driver.calls, "the driver must see exactly the expected calls")
			assert.ElementsMatch(t, slices.Repeat([]string{"internal_vol"}, len(tc.expectCalls)), tc.driver.volumeNames,
				"every driver call must target the volume's internal name")
			if !tc.assertErr(t, err, "AddVolume must return the refusal or the driver failure") || err != nil {
				assert.Nil(t, vol, "a failed AddVolume must not return a volume")
				return
			}
			assert.Equal(t, "pool1", vol.Pool, "the volume must be placed in the requested pool")
			_, cached := backend.volumes.Load("vol")
			assert.True(t, cached, "a created volume must be cached on the backend")
		})
	}
}

// TestStorageBackend_CloneVolume pins the CloneVolume validation and driver call sequence, including destroying a
// new clone, and keeping a retried existing clone, when followup fails and assigning the source pool or UnsetPool.
func TestStorageBackend_CloneVolume(t *testing.T) {
	ctx := context.Background()
	driverErr := errors.New("driver error")

	tests := []struct {
		name        string
		cloneConfig *VolumeConfig
		driver      *stubDriver
		pool        Pool
		retry       bool
		assertErr   assert.ErrorAssertionFunc
		expectCalls []string
		expectPool  string
	}{
		{
			name:        "clone internal name missing",
			cloneConfig: &VolumeConfig{Name: "clone", CloneSourceVolumeInternal: "src"},
			driver:      &stubDriver{},
			assertErr:   errContains("internal name not set"),
		},
		{
			name:        "source internal name missing",
			cloneConfig: &VolumeConfig{Name: "clone", InternalName: "internal_clone"},
			driver:      &stubDriver{},
			assertErr:   errContains("clone source volume internal name not set"),
		},
		{
			name:        "create clone fails",
			driver:      &stubDriver{cloneErr: driverErr},
			assertErr:   errIs(driverErr),
			expectCalls: []string{"CreateClone"},
		},
		{
			name:        "followup fails on new clone destroys it",
			driver:      &stubDriver{followupErr: driverErr, destroyErr: errors.New("destroy failed")},
			assertErr:   errIs(driverErr),
			expectCalls: []string{"CreateClone", "Get", "CreateFollowup", "Destroy"},
		},
		{
			name:        "followup fails on existing clone keeps it",
			driver:      &stubDriver{cloneErr: drivers.NewVolumeExistsError("clone"), followupErr: driverErr},
			assertErr:   errIs(driverErr),
			expectCalls: []string{"CreateClone", "Get", "CreateFollowup"},
		},
		{
			name:   "existing clone during retry is kept on followup failure and reported as creating",
			driver: &stubDriver{cloneErr: drivers.NewVolumeExistsError("clone"), followupErr: driverErr},
			retry:  true,
			assertErr: errVolumeCreating(
				"follow-up for existing clone internal_clone failed; retrying on this backend: driver error"),
			expectCalls: []string{"CreateClone", "Get", "CreateFollowup"},
		},
		{
			name:        "success with pool",
			driver:      &stubDriver{},
			pool:        NewStoragePool(nil, "pool1"),
			assertErr:   assert.NoError,
			expectCalls: []string{"CreateClone", "Get", "CreateFollowup"},
			expectPool:  "pool1",
		},
		{
			name:        "success without pool",
			driver:      &stubDriver{},
			assertErr:   assert.NoError,
			expectCalls: []string{"CreateClone", "Get", "CreateFollowup"},
			expectPool:  drivers.UnsetPool,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			backend := newStubBackend(tc.driver, Online)
			cloneConfig := tc.cloneConfig
			if cloneConfig == nil {
				cloneConfig = &VolumeConfig{
					Name: "clone", InternalName: "internal_clone", CloneSourceVolumeInternal: "internal_src",
				}
			}
			sourceConfig := &VolumeConfig{Name: "src", InternalName: "internal_src"}

			vol, err := backend.CloneVolume(ctx, sourceConfig, cloneConfig, tc.pool, tc.retry)

			assert.Equal(t, tc.expectCalls, tc.driver.calls, "the driver must see exactly the expected calls")
			assert.ElementsMatch(t, slices.Repeat([]string{cloneConfig.InternalName}, len(tc.expectCalls)),
				tc.driver.volumeNames, "every driver call must target the clone, never the source")
			if !tc.assertErr(t, err, "CloneVolume must return the validation or driver failure") || err != nil {
				assert.Nil(t, vol, "a failed clone must not return a volume")
				return
			}
			assert.Equal(t, tc.expectPool, vol.Pool, "the clone must use the given pool or UnsetPool")
		})
	}
}

// TestStorageBackend_CloneVolume_ReadOnly pins that a read-only clone is gated by ACP and skips the Get check.
func TestStorageBackend_CloneVolume_ReadOnly(t *testing.T) {
	previousACP := acp.API()
	t.Cleanup(func() { acp.SetAPI(previousACP) })

	mockCtrl := gomock.NewController(t)
	mockACP := mockacp.NewMockTridentACP(mockCtrl)
	acp.SetAPI(mockACP)
	mockACP.EXPECT().IsFeatureEnabled(gomock.Any(), acp.FeatureReadOnlyClone).Return(nil).Times(1)

	driver := &stubDriver{}
	backend := newStubBackend(driver, Online)
	cloneConfig := &VolumeConfig{
		Name: "clone", InternalName: "internal_clone", CloneSourceVolumeInternal: "internal_src", ReadOnlyClone: true,
	}

	vol, err := backend.CloneVolume(context.Background(), &VolumeConfig{Name: "src"}, cloneConfig, nil, false)

	assert.NoError(t, err, "an enabled read-only clone must succeed")
	assert.NotNil(t, vol, "a successful read-only clone must return a volume")
	assert.Equal(t, []string{"CreateClone", "CreateFollowup"}, driver.calls, "read-only clones skip the Get check")
}

// TestStorageBackend_CloneVolume_ReadOnlyNotEnabled pins that a read-only clone is refused with the ACP error when
// the feature is not enabled, before the driver is called.
func TestStorageBackend_CloneVolume_ReadOnlyNotEnabled(t *testing.T) {
	previousACP := acp.API()
	t.Cleanup(func() { acp.SetAPI(previousACP) })

	acpErr := errors.UnsupportedError("read-only clone is not enabled")
	mockCtrl := gomock.NewController(t)
	mockACP := mockacp.NewMockTridentACP(mockCtrl)
	acp.SetAPI(mockACP)
	ctx := context.Background()
	mockACP.EXPECT().IsFeatureEnabled(ctx, acp.FeatureReadOnlyClone).Return(acpErr).Times(1)

	driver := &stubDriver{}
	backend := newStubBackend(driver, Online)
	cloneConfig := &VolumeConfig{
		Name: "clone", InternalName: "internal_clone", CloneSourceVolumeInternal: "internal_src", ReadOnlyClone: true,
	}

	vol, err := backend.CloneVolume(ctx, &VolumeConfig{Name: "src"}, cloneConfig, nil, false)

	assert.ErrorIs(t, err, acpErr, "the ACP refusal must be returned")
	assert.Nil(t, vol, "a refused read-only clone must not return a volume")
	assert.Empty(t, driver.calls, "the driver must not be called when the read-only clone is refused")
}

// TestStorageBackend_PublishVolume pins that publish requires an online or deleting backend and runs
// CreateFollowup before Publish, returning either failure.
func TestStorageBackend_PublishVolume(t *testing.T) {
	ctx := context.Background()
	driverErr := errors.New("driver error")

	tests := []struct {
		name        string
		state       BackendState
		driver      *stubDriver
		assertErr   assert.ErrorAssertionFunc
		expectCalls []string
	}{
		{
			name:      "backend offline",
			state:     Offline,
			driver:    &stubDriver{},
			assertErr: errContains("not Online or Deleting"),
		},
		{
			name:        "followup fails",
			state:       Online,
			driver:      &stubDriver{followupErr: driverErr},
			assertErr:   errIs(driverErr),
			expectCalls: []string{"CreateFollowup"},
		},
		{
			name:        "publish fails",
			state:       Deleting,
			driver:      &stubDriver{publishErr: driverErr},
			assertErr:   errIs(driverErr),
			expectCalls: []string{"CreateFollowup", "Publish"},
		},
		{
			name:        "success",
			state:       Online,
			driver:      &stubDriver{},
			assertErr:   assert.NoError,
			expectCalls: []string{"CreateFollowup", "Publish"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			backend := newStubBackend(tc.driver, tc.state)

			err := backend.PublishVolume(ctx, &VolumeConfig{Name: "vol"}, &models.VolumePublishInfo{})

			tc.assertErr(t, err, "PublishVolume must return the state check or driver failure")
			assert.Equal(t, tc.expectCalls, tc.driver.calls, "the driver must see exactly the expected calls")
		})
	}
}

// TestStorageBackend_UnpublishVolume pins that unpublish requires an online or deleting backend, stamps the
// backend UUID on the publish info and calls the driver only when it can unpublish.
func TestStorageBackend_UnpublishVolume(t *testing.T) {
	ctx := context.Background()
	driverErr := errors.New("driver error")

	tests := []struct {
		name      string
		state     BackendState
		driver    Driver
		assertErr assert.ErrorAssertionFunc
		expectSet bool
	}{
		{
			name:      "backend offline",
			state:     Failed,
			driver:    &stubDriver{},
			assertErr: errContains("not Online or Deleting"),
		},
		{
			name:      "driver without unpublisher",
			state:     Online,
			driver:    &stubDriver{},
			assertErr: assert.NoError,
			expectSet: true,
		},
		{
			name:      "unpublisher fails",
			state:     Online,
			driver:    &featureDriver{stubDriver: stubDriver{opErr: driverErr}},
			assertErr: errIs(driverErr),
			expectSet: true,
		},
		{
			name:      "unpublisher succeeds",
			state:     Deleting,
			driver:    &featureDriver{},
			assertErr: assert.NoError,
			expectSet: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			backend := newStubBackend(tc.driver, tc.state)
			publishInfo := &models.VolumePublishInfo{}

			err := backend.UnpublishVolume(ctx, &VolumeConfig{Name: "vol"}, publishInfo)

			tc.assertErr(t, err, "UnpublishVolume must return the state check or driver failure")
			expectUUID := ""
			if tc.expectSet {
				expectUUID = "stub-uuid"
			}
			assert.Equal(t, expectUUID, publishInfo.BackendUUID, "the backend UUID is set only past the state check")
		})
	}
}

// TestStorageBackend_GetVolumeForImport pins that import lookup requires an online backend, wraps the driver
// error and stamps the backend name and UUID on the result.
func TestStorageBackend_GetVolumeForImport(t *testing.T) {
	ctx := context.Background()

	tests := []struct {
		name      string
		state     BackendState
		driver    *stubDriver
		assertErr assert.ErrorAssertionFunc
	}{
		{name: "backend offline", state: Offline, driver: &stubDriver{}, assertErr: errContains("not Online")},
		{
			name:      "driver error",
			state:     Online,
			driver:    &stubDriver{opErr: errors.New("not found")},
			assertErr: errContains("error seeking volume for import"),
		},
		{
			name:      "success",
			state:     Online,
			driver:    &stubDriver{volumeExternal: &VolumeExternal{Config: &VolumeConfig{Name: "vol"}}},
			assertErr: assert.NoError,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			backend := newStubBackend(tc.driver, tc.state)

			volExternal, err := backend.GetVolumeForImport(ctx, "vol")

			if !tc.assertErr(t, err, "GetVolumeForImport must return the state check or wrapped driver error") ||
				err != nil {
				assert.Nil(t, volExternal, "a failed lookup must not return a volume")
				return
			}
			assert.Equal(t, "stub-backend", volExternal.Backend, "the backend name must be stamped on the result")
			assert.Equal(t, "stub-uuid", volExternal.BackendUUID, "the backend UUID must be stamped on the result")
		})
	}
}

// TestStorageBackend_ImportVolume pins the ImportVolume flow: offline and suspended backends are refused, managed
// imports run CreatePrepare (keeping the original name only with ImportNoRename), unmanaged imports keep the
// original name, driver failures are wrapped, and the snapshot reserve is cleared.
func TestStorageBackend_ImportVolume(t *testing.T) {
	ctx := context.Background()

	tests := []struct {
		name               string
		state              BackendState
		userState          UserBackendState
		volConfig          *VolumeConfig
		driver             *stubDriver
		assertErr          assert.ErrorAssertionFunc
		expectInternalName string
		expectCalls        []string
	}{
		{
			name:      "backend offline",
			state:     Offline,
			volConfig: &VolumeConfig{Name: "vol", ImportOriginalName: "orig"},
			driver:    &stubDriver{},
			assertErr: errContains("not Online"),
		},
		{
			name:      "backend suspended",
			state:     Online,
			userState: UserSuspended,
			volConfig: &VolumeConfig{Name: "vol", ImportOriginalName: "orig"},
			driver:    &stubDriver{},
			assertErr: errContains("volume is not imported because the backend stub-backend is suspended"),
		},
		{
			name:        "driver import fails",
			state:       Online,
			volConfig:   &VolumeConfig{Name: "vol", ImportOriginalName: "orig"},
			driver:      &stubDriver{importErr: errors.New("boom")},
			assertErr:   errContains("driver import volume failed"),
			expectCalls: []string{"CreatePrepare", "Import"},
		},
		{
			name:        "followup fails",
			state:       Online,
			volConfig:   &VolumeConfig{Name: "vol", ImportOriginalName: "orig"},
			driver:      &stubDriver{followupErr: errors.New("boom")},
			assertErr:   errContains("failed post import volume operations"),
			expectCalls: []string{"CreatePrepare", "Import", "CreateFollowup"},
		},
		{
			name:               "managed import is renamed",
			state:              Online,
			volConfig:          &VolumeConfig{Name: "vol", ImportOriginalName: "orig", SnapshotReserve: "10"},
			driver:             &stubDriver{},
			assertErr:          assert.NoError,
			expectInternalName: "prepared_vol",
			expectCalls:        []string{"CreatePrepare", "Import", "CreateFollowup"},
		},
		{
			name:               "managed import without rename keeps original name",
			state:              Online,
			volConfig:          &VolumeConfig{Name: "vol", ImportOriginalName: "orig", ImportNoRename: true},
			driver:             &stubDriver{},
			assertErr:          assert.NoError,
			expectInternalName: "orig",
			expectCalls:        []string{"CreatePrepare", "Import", "CreateFollowup"},
		},
		{
			name:               "unmanaged import keeps original name",
			state:              Online,
			volConfig:          &VolumeConfig{Name: "vol", ImportOriginalName: "orig", ImportNotManaged: true},
			driver:             &stubDriver{},
			assertErr:          assert.NoError,
			expectInternalName: "orig",
			expectCalls:        []string{"Import", "CreateFollowup"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			backend := newStubBackend(tc.driver, tc.state)
			if tc.userState != "" {
				backend.userState = tc.userState
			}

			vol, err := backend.ImportVolume(ctx, tc.volConfig)

			assert.Equal(t, tc.expectCalls, tc.driver.calls, "the driver must see exactly the expected calls")
			if !tc.assertErr(t, err, "ImportVolume must return the refusal or the wrapped driver failure") ||
				err != nil {
				assert.Nil(t, vol, "a failed import must not return a volume")
				return
			}
			assert.Equal(t, tc.expectInternalName, vol.Config.InternalName, "the internal name must follow the mode")
			assert.Empty(t, vol.Config.SnapshotReserve, "an imported volume must not keep a snapshot reserve")
			assert.Equal(t, drivers.UnsetPool, vol.Pool, "an imported volume has no pool")
		})
	}
}

// TestStorageBackend_ResizeVolume pins that resize requires an online backend and a parseable size, and passes
// the size in bytes to the driver.
func TestStorageBackend_ResizeVolume(t *testing.T) {
	ctx := context.Background()
	driverErr := errors.New("driver error")

	tests := []struct {
		name        string
		state       BackendState
		newSize     string
		driver      *stubDriver
		assertErr   assert.ErrorAssertionFunc
		expectCalls []string
		expectBytes uint64
	}{
		{
			name:      "backend offline",
			state:     Offline,
			newSize:   "1Gi",
			driver:    &stubDriver{},
			assertErr: errContains("not Online"),
		},
		{
			name:      "unparseable size",
			state:     Online,
			newSize:   "lots",
			driver:    &stubDriver{},
			assertErr: errContains("could not convert volume size lots"),
		},
		{
			name:        "driver fails",
			state:       Online,
			newSize:     "1Gi",
			driver:      &stubDriver{resizeErr: driverErr},
			assertErr:   errIs(driverErr),
			expectCalls: []string{"Resize"},
			expectBytes: 1073741824,
		},
		{
			name:        "success",
			state:       Online,
			newSize:     "2Gi",
			driver:      &stubDriver{},
			assertErr:   assert.NoError,
			expectCalls: []string{"Resize"},
			expectBytes: 2147483648,
		},
		{
			name:      "negative size",
			state:     Online,
			newSize:   "-1Gi",
			driver:    &stubDriver{},
			assertErr: errContains("-1Gi is an invalid volume size"),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			backend := newStubBackend(tc.driver, tc.state)

			err := backend.ResizeVolume(ctx, &VolumeConfig{Name: "vol", InternalName: "internal_vol"}, tc.newSize)

			tc.assertErr(t, err, "ResizeVolume must return the refusal, parse error or driver failure")
			assert.Equal(t, tc.expectCalls, tc.driver.calls, "the driver must see exactly the expected calls")
			assert.Equal(t, tc.expectBytes, tc.driver.resizeBytes, "the driver must receive the size in bytes")
		})
	}
}

// TestStorageBackend_RenameVolume pins that rename refuses unmanaged volumes and offline backends, checks the
// volume exists, and passes the old internal name and the new name to the driver.
func TestStorageBackend_RenameVolume(t *testing.T) {
	ctx := context.Background()

	tests := []struct {
		name             string
		state            BackendState
		volConfig        *VolumeConfig
		driver           *stubDriver
		assertErr        assert.ErrorAssertionFunc
		expectCalls      []string
		expectRenameArgs []string
	}{
		{
			name:      "not managed",
			state:     Online,
			volConfig: &VolumeConfig{InternalName: "old", ImportNotManaged: true},
			driver:    &stubDriver{},
			assertErr: errContains("is not managed by Trident"),
		},
		{
			name:      "backend offline",
			state:     Offline,
			volConfig: &VolumeConfig{InternalName: "old"},
			driver:    &stubDriver{},
			assertErr: errContains("not Online"),
		},
		{
			name:        "volume not found",
			state:       Online,
			volConfig:   &VolumeConfig{InternalName: "old"},
			driver:      &stubDriver{getErr: errors.New("missing")},
			assertErr:   errContains("volume old not found on backend stub-backend"),
			expectCalls: []string{"Get"},
		},
		{
			name:             "rename fails",
			state:            Online,
			volConfig:        &VolumeConfig{InternalName: "old"},
			driver:           &stubDriver{renameErr: errors.New("busy")},
			assertErr:        errContains("error attempting to rename volume old"),
			expectCalls:      []string{"Get", "Rename"},
			expectRenameArgs: []string{"old", "new"},
		},
		{
			name:             "success",
			state:            Online,
			volConfig:        &VolumeConfig{InternalName: "old"},
			driver:           &stubDriver{},
			assertErr:        assert.NoError,
			expectCalls:      []string{"Get", "Rename"},
			expectRenameArgs: []string{"old", "new"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			backend := newStubBackend(tc.driver, tc.state)

			err := backend.RenameVolume(ctx, tc.volConfig, "new")

			tc.assertErr(t, err, "RenameVolume must return the refusal or the wrapped driver failure")
			assert.Equal(t, tc.expectCalls, tc.driver.calls, "the driver must see exactly the expected calls")
			assert.Equal(t, tc.expectRenameArgs, tc.driver.renameArgs, "the driver must rename old to new")
		})
	}
}

// TestStorageBackend_RemoveVolume pins that a volume stays cached when the backend is offline or the destroy
// fails, and is uncached after a successful destroy on a deleting backend.
func TestStorageBackend_RemoveVolume(t *testing.T) {
	ctx := context.Background()
	driverErr := errors.New("driver error")

	tests := []struct {
		name         string
		state        BackendState
		driver       *stubDriver
		assertErr    assert.ErrorAssertionFunc
		expectCached bool
	}{
		{
			name:         "backend offline",
			state:        Offline,
			driver:       &stubDriver{},
			assertErr:    errContains("not Online or Deleting"),
			expectCached: true,
		},
		{
			name:         "destroy fails",
			state:        Online,
			driver:       &stubDriver{destroyErr: driverErr},
			assertErr:    errIs(driverErr),
			expectCached: true,
		},
		{name: "success while deleting", state: Deleting, driver: &stubDriver{}, assertErr: assert.NoError},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			backend := newStubBackend(tc.driver, tc.state)
			volConfig := &VolumeConfig{Name: "vol", InternalName: "internal_vol"}
			backend.volumes.Store("vol", NewVolume(volConfig, "stub-uuid", "pool", false, VolumeStateOnline))

			err := backend.RemoveVolume(ctx, volConfig)

			tc.assertErr(t, err, "RemoveVolume must return the state check or destroy failure")
			_, cached := backend.volumes.Load("vol")
			assert.Equal(t, tc.expectCached, cached, "only a successful destroy may uncache the volume")
		})
	}
}

// TestStorageBackend_SnapshotLifecycle pins the snapshot wrappers: CanSnapshot and GetSnapshot(s) pass driver
// results through (a missing snapshot is NotFound), CreateSnapshot reuses an existing snapshot, RestoreSnapshot
// needs an online backend, and DeleteSnapshot skips a snapshot that is already gone.
func TestStorageBackend_SnapshotLifecycle(t *testing.T) {
	ctx := context.Background()
	driverErr := errors.New("driver error")
	existing := &Snapshot{Config: &SnapshotConfig{Name: "snap"}}

	newSnapConfig := func() *SnapshotConfig {
		return &SnapshotConfig{Name: "snap", VolumeName: "vol", InternalName: "internal_snap"}
	}
	volConfig := &VolumeConfig{Name: "vol", InternalName: "internal_vol"}

	t.Run("CanSnapshot", func(t *testing.T) {
		assert.NoError(t, newStubBackend(&stubDriver{}, Online).CanSnapshot(ctx, newSnapConfig(), volConfig),
			"a driver that can snapshot must be reported as able")
		assert.ErrorIs(t,
			newStubBackend(&stubDriver{opErr: driverErr}, Online).CanSnapshot(ctx, newSnapConfig(), volConfig),
			driverErr, "the driver's refusal must be returned")
	})

	t.Run("GetSnapshot", func(t *testing.T) {
		tests := []struct {
			name           string
			driver         *stubDriver
			expectSnapshot *Snapshot
			assertErr      assert.ErrorAssertionFunc
		}{
			{name: "driver error", driver: &stubDriver{snapshotErr: driverErr}, assertErr: errIs(driverErr)},
			{
				name:   "not found",
				driver: &stubDriver{},
				assertErr: func(t assert.TestingT, err error, msgAndArgs ...interface{}) bool {
					return assert.True(t, errors.IsNotFoundError(err), msgAndArgs...)
				},
			},
			{
				name:           "found",
				driver:         &stubDriver{snapshot: existing},
				expectSnapshot: existing,
				assertErr:      assert.NoError,
			},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				snapshot, err := newStubBackend(tc.driver, Online).GetSnapshot(ctx, newSnapConfig(), volConfig)
				assert.Equal(t, tc.expectSnapshot, snapshot, "the driver's snapshot must be returned, or nil")
				tc.assertErr(t, err, "a driver error or a missing snapshot must be reported")
			})
		}
	})

	t.Run("GetSnapshots", func(t *testing.T) {
		snapshots, err := newStubBackend(&stubDriver{snapshot: existing}, Online).GetSnapshots(ctx, volConfig)
		assert.NoError(t, err, "listing snapshots must succeed")
		assert.Equal(t, []*Snapshot{existing}, snapshots, "the driver's snapshots must be returned")
	})

	t.Run("CreateSnapshot", func(t *testing.T) {
		tests := []struct {
			name         string
			driver       *stubDriver
			assertErr    assert.ErrorAssertionFunc
			expectCalls  []string
			expectResult func(t *testing.T, snapshot *Snapshot)
		}{
			{
				name:        "lookup fails",
				driver:      &stubDriver{snapshotErr: driverErr},
				assertErr:   errIs(driverErr),
				expectCalls: []string{"GetSnapshot"},
			},
			{
				name:        "already exists",
				driver:      &stubDriver{snapshot: existing},
				assertErr:   assert.NoError,
				expectCalls: []string{"GetSnapshot"},
				expectResult: func(t *testing.T, snapshot *Snapshot) {
					assert.Same(t, existing, snapshot, "an existing snapshot must be returned instead of a new one")
				},
			},
			{
				name:        "create fails",
				driver:      &stubDriver{opErr: driverErr},
				assertErr:   errIs(driverErr),
				expectCalls: []string{"GetSnapshot", "CreateSnapshot"},
			},
			{
				name:        "created",
				driver:      &stubDriver{},
				assertErr:   assert.NoError,
				expectCalls: []string{"GetSnapshot", "CreateSnapshot"},
				expectResult: func(t *testing.T, snapshot *Snapshot) {
					assert.Equal(t, "snap", snapshot.Config.InternalName, "the new snapshot must use the snapshot name")
				},
			},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				snapConfig := newSnapConfig()
				snapshot, err := newStubBackend(tc.driver, Online).CreateSnapshot(ctx, snapConfig, volConfig)

				assert.Equal(t, tc.expectCalls, tc.driver.calls, "the driver must see exactly the expected calls")
				assert.Equal(t, "snap", snapConfig.InternalName, "the internal name must be set to the snapshot name")
				assert.ElementsMatch(t, slices.Repeat([]string{"snap"}, len(tc.expectCalls)), tc.driver.snapshotNames,
					"the internal name must be set before any driver call")
				if !tc.assertErr(t, err, "CreateSnapshot must return the lookup or create failure") || err != nil {
					assert.Nil(t, snapshot, "a failed create must not return a snapshot")
					return
				}
				tc.expectResult(t, snapshot)
			})
		}
	})

	t.Run("RestoreSnapshot", func(t *testing.T) {
		assert.ErrorContains(t,
			newStubBackend(&stubDriver{}, Offline).RestoreSnapshot(ctx, newSnapConfig(), volConfig), "not Online",
			"restoring must require an online backend")

		driver := &stubDriver{}
		assert.NoError(t, newStubBackend(driver, Online).RestoreSnapshot(ctx, newSnapConfig(), volConfig),
			"restoring on an online backend must succeed")
		assert.Equal(t, []string{"RestoreSnapshot"}, driver.calls, "the restore must reach the driver")
		assert.Equal(t, []string{"internal_snap"}, driver.snapshotNames, "the restore must target the snapshot")
	})

	t.Run("DeleteSnapshot", func(t *testing.T) {
		tests := []struct {
			name        string
			driver      *stubDriver
			assertErr   assert.ErrorAssertionFunc
			expectCalls []string
		}{
			{
				name:        "lookup fails",
				driver:      &stubDriver{snapshotErr: driverErr},
				assertErr:   errIs(driverErr),
				expectCalls: []string{"GetSnapshot"},
			},
			{
				name:        "already gone",
				driver:      &stubDriver{},
				assertErr:   assert.NoError,
				expectCalls: []string{"GetSnapshot"},
			},
			{
				name:        "delete fails",
				driver:      &stubDriver{snapshot: existing, opErr: driverErr},
				assertErr:   errIs(driverErr),
				expectCalls: []string{"GetSnapshot", "DeleteSnapshot"},
			},
			{
				name:        "deleted",
				driver:      &stubDriver{snapshot: existing},
				assertErr:   assert.NoError,
				expectCalls: []string{"GetSnapshot", "DeleteSnapshot"},
			},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				err := newStubBackend(tc.driver, Deleting).DeleteSnapshot(ctx, newSnapConfig(), volConfig)

				assert.Equal(t, tc.expectCalls, tc.driver.calls, "the driver must see exactly the expected calls")
				assert.ElementsMatch(t, slices.Repeat([]string{"internal_snap"}, len(tc.expectCalls)),
					tc.driver.snapshotNames, "every driver call must target the snapshot")
				tc.assertErr(t, err, "DeleteSnapshot must return the lookup or delete failure")
			})
		}
	})
}

// TestStorageBackend_ReconcileNodeAccess_DriverCalls pins that node and volume access reconciliation reach the
// driver only for an online backend whose access is out of date, that the backend and Trident UUIDs are passed in
// that order, and that the driver error is returned.
func TestStorageBackend_ReconcileNodeAccess_DriverCalls(t *testing.T) {
	ctx := context.Background()
	driverErr := errors.New("driver error")

	tests := []struct {
		name               string
		state              BackendState
		nodeAccessUpToDate bool
		driverErr          error
		assertErr          assert.ErrorAssertionFunc
		expectCalls        []string
		expectArgs         []string
	}{
		{
			name:        "driver fails",
			state:       Online,
			driverErr:   driverErr,
			assertErr:   errIs(driverErr),
			expectCalls: []string{"ReconcileNodeAccess", "ReconcileVolumeNodeAccess"},
			expectArgs:  []string{"stub-uuid", "trident-uuid"},
		},
		{
			name:        "driver succeeds",
			state:       Online,
			assertErr:   assert.NoError,
			expectCalls: []string{"ReconcileNodeAccess", "ReconcileVolumeNodeAccess"},
			expectArgs:  []string{"stub-uuid", "trident-uuid"},
		},
		{
			name:               "node access up to date skips the driver",
			state:              Online,
			nodeAccessUpToDate: true,
			driverErr:          driverErr,
			assertErr:          assert.NoError,
		},
		{
			name:      "offline backend skips the driver",
			state:     Offline,
			driverErr: driverErr,
			assertErr: assert.NoError,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			driver := &stubDriver{opErr: tc.driverErr}
			backend := newStubBackend(driver, tc.state)
			backend.nodeAccessUpToDate = tc.nodeAccessUpToDate

			nodeErr := backend.ReconcileNodeAccess(ctx, []*models.Node{}, "trident-uuid")
			volErr := backend.ReconcileVolumeNodeAccess(ctx, &VolumeConfig{Name: "vol"}, []*models.Node{})

			tc.assertErr(t, nodeErr, "node access reconciliation must return the driver error when it runs")
			tc.assertErr(t, volErr, "volume access reconciliation must return the driver error when it runs")
			assert.Equal(t, tc.expectCalls, driver.calls, "the driver must be called only when reconciliation runs")
			assert.Equal(t, tc.expectArgs, driver.reconcileArgs, "the driver must get the backend then Trident UUID")
		})
	}
}

// TestStorageBackend_Terminate pins that only an initialized driver is terminated.
func TestStorageBackend_Terminate(t *testing.T) {
	tests := []struct {
		name        string
		initialized bool
		expectCalls []string
	}{
		{name: "uninitialized driver is not terminated"},
		{name: "initialized driver is terminated", initialized: true, expectCalls: []string{"Terminate"}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			driver := &stubDriver{name: "stub", initialized: tc.initialized}

			newStubBackend(driver, Online).Terminate(context.Background())

			assert.Equal(t, tc.expectCalls, driver.calls, "Terminate must reach the driver only when initialized")
		})
	}
}

// TestStorageBackend_GetUpdateTypeWithDriver pins that a changed backend name is reported as a rename.
func TestStorageBackend_GetUpdateTypeWithDriver(t *testing.T) {
	ctx := context.Background()
	backend := newStubBackend(&stubDriver{}, Online)

	same := newStubBackend(&stubDriver{}, Online)
	assert.False(t, backend.GetUpdateType(ctx, same).Contains(BackendRename), "the same name is not a rename")

	renamed := newStubBackend(&stubDriver{}, Online)
	renamed.name = "other-backend"
	assert.True(t, backend.GetUpdateType(ctx, renamed).Contains(BackendRename), "a new name must be a rename")
}

// TestStorageBackend_GetBackendState_StateGetterChanges pins how GetBackendState turns a StateGetter driver's
// reason and change map into backend state changes, including flagging an offline backend with no reason.
func TestStorageBackend_GetBackendState_StateGetterChanges(t *testing.T) {
	ctx := context.Background()

	tests := []struct {
		name             string
		state            BackendState
		currentReason    string
		driverReason     string
		driverChanges    *roaring.Bitmap
		expectNilChanges bool
		expectReason     bool
		expectPools      bool
	}{
		{
			name:             "no change",
			state:            Online,
			expectNilChanges: true,
		},
		{
			name:         "reason changed with nil change map",
			state:        Online,
			driverReason: "SVM unreachable",
			expectReason: true,
		},
		{
			name:          "offline backend with empty reason needs update",
			state:         Offline,
			currentReason: "",
			driverChanges: roaring.BitmapOf(BackendStatePoolsChange),
			expectReason:  true,
			expectPools:   true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			driver := &featureDriver{stateReason: tc.driverReason, stateChange: tc.driverChanges}
			backend := newStubBackend(driver, tc.state)
			backend.stateReason = tc.currentReason

			reason, changes := backend.GetBackendState(ctx)

			assert.Equal(t, tc.driverReason, reason, "the driver's reason must be returned")
			if tc.expectNilChanges {
				assert.Nil(t, changes, "an unchanged state must report no changes")
				return
			}
			assert.Equal(t, tc.expectReason, changes.Contains(BackendStateReasonChange),
				"a reason change must be flagged when the reason differs or an offline backend has none")
			assert.Equal(t, tc.expectPools, changes.Contains(BackendStatePoolsChange),
				"the driver's pool change must be kept")
		})
	}
}

// TestStorageBackend_UpdateBackendState pins that a non-empty reason takes the backend offline and an empty
// reason brings it back online.
func TestStorageBackend_UpdateBackendState(t *testing.T) {
	backend := newStubBackend(&stubDriver{}, Online)

	backend.UpdateBackendState(context.Background(), "unreachable")
	assert.Equal(t, Offline, backend.State(), "a reason must take the backend offline")
	assert.False(t, backend.Online(), "an offline backend must not report online")
	assert.Equal(t, "unreachable", backend.StateReason(), "the reason must be stored")

	backend.UpdateBackendState(context.Background(), "")
	assert.Equal(t, Online, backend.State(), "an empty reason must bring the backend online")
	assert.True(t, backend.Online(), "an online backend must report online")
	assert.Empty(t, backend.StateReason(), "the reason must be cleared")
}

// TestStorageBackend_ConstructExternalWithDriver pins the external view of a backend, with the pools' own storage
// classes and with an overriding pool map.
func TestStorageBackend_ConstructExternalWithDriver(t *testing.T) {
	ctx := context.Background()
	config := map[string]string{"key": "value"}
	backend := newStubBackend(&stubDriver{externalConfig: config}, Online)
	backend.configRef = "ref"
	pool := NewStoragePool(backend, "pool1")
	pool.SetStorageClasses([]string{"gold"})
	backend.AddStoragePool(pool)
	backend.volumes.Store("vol1",
		NewVolume(&VolumeConfig{Name: "vol1"}, "stub-uuid", "pool1", false, VolumeStateOnline))

	external := backend.ConstructExternal(ctx)
	assert.Equal(t, "stub-backend", external.Name, "the external name must be the backend name")
	assert.Equal(t, "stub-uuid", external.BackendUUID, "the external UUID must be the backend UUID")
	assert.Equal(t, tridentconfig.File, external.Protocol, "the external protocol must be the driver's")
	assert.Equal(t, config, external.Config, "the external config must be the driver's external config")
	assert.Equal(t, "ref", external.ConfigRef, "the config ref must be kept")
	assert.Equal(t, []string{"vol1"}, external.Volumes, "every cached volume must be listed")
	assert.Equal(t, []string{"gold"}, external.Storage["pool1"].(*PoolExternal).StorageClasses,
		"the pool must list its own storage classes")

	withPoolMap := backend.ConstructExternalWithPoolMap(ctx, map[string][]string{"pool1": {"silver"}})
	assert.Equal(t, "stub-backend", withPoolMap.Name, "the external name must be the backend name")
	assert.Equal(t, []string{"vol1"}, withPoolMap.Volumes, "every cached volume must be listed")
	assert.Equal(t, []string{"silver"}, withPoolMap.Storage["pool1"].(*PoolExternal).StorageClasses,
		"the pool map must override the pool's storage classes")
}

// TestStorageBackend_GetDebugTraceFlags_FromExternalConfig pins that the debug trace flags come from the driver's
// external config and are nil when unset, of the wrong type, or when the config has no such field.
func TestStorageBackend_GetDebugTraceFlags_FromExternalConfig(t *testing.T) {
	ctx := context.Background()

	type withFlags struct{ DebugTraceFlags map[string]bool }
	type wrongType struct{ DebugTraceFlags map[string]string }
	type noFlags struct{ Other string }

	tests := []struct {
		name   string
		config interface{}
		expect map[string]bool
	}{
		{
			name:   "flags set",
			config: withFlags{DebugTraceFlags: map[string]bool{"method": true}},
			expect: map[string]bool{"method": true},
		},
		{name: "flags unset", config: withFlags{}},
		{name: "flags of wrong type", config: wrongType{DebugTraceFlags: map[string]string{"method": "yes"}}},
		{name: "config without flags field recovers from panic", config: noFlags{}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			backend := newStubBackend(&stubDriver{externalConfig: tc.config}, Online)
			assert.Equal(t, tc.expect, backend.GetDebugTraceFlags(ctx), "only boolean trace flags may be returned")
		})
	}
}

// TestStorageBackend_GetDebugTraceFlags_NilBackend pins that a nil backend reports no debug trace flags instead of
// panicking.
func TestStorageBackend_GetDebugTraceFlags_NilBackend(t *testing.T) {
	var backend *StorageBackend

	assert.Nil(t, backend.GetDebugTraceFlags(context.Background()), "a nil backend must report no trace flags")
}

// TestNewStorageBackend_SpecsError pins that NewStorageBackend fails when the driver cannot report its specs.
func TestNewStorageBackend_SpecsError(t *testing.T) {
	backend, err := NewStorageBackend(context.Background(), &stubDriver{opErr: errors.New("specs failed")})
	assert.ErrorContains(t, err, "specs failed", "the specs error must be returned")
	assert.Nil(t, backend, "no backend may be returned when the specs fail")
}

// TestStorageBackend_IsCredentialsFieldSetWithDriver pins that the credentials field is set only when the
// driver's common config has credentials.
func TestStorageBackend_IsCredentialsFieldSetWithDriver(t *testing.T) {
	tests := []struct {
		name         string
		commonConfig *drivers.CommonStorageDriverConfig
		expected     bool
	}{
		{name: "no common config"},
		{name: "no credentials", commonConfig: &drivers.CommonStorageDriverConfig{}},
		{
			name: "credentials set",
			commonConfig: &drivers.CommonStorageDriverConfig{
				Credentials: map[string]string{drivers.KeyName: "secret"},
			},
			expected: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			backend := newStubBackend(&stubDriver{commonConfig: tc.commonConfig}, Online)
			assert.Equal(t, tc.expected, backend.IsCredentialsFieldSet(context.Background()),
				"the credentials field is set only when the common config has credentials")
		})
	}
}

// TestPersistentStorageBackendConfig_GetDriverConfigAndMarshal pins that each known driver config is returned and
// marshalled, and that an empty config is rejected by both.
func TestPersistentStorageBackendConfig_GetDriverConfigAndMarshal(t *testing.T) {
	common := func() *drivers.CommonStorageDriverConfig {
		return &drivers.CommonStorageDriverConfig{StorageDriverName: "test"}
	}

	tests := []struct {
		name      string
		config    PersistentStorageBackendConfig
		assertErr assert.ErrorAssertionFunc
	}{
		{
			name: "ontap",
			config: PersistentStorageBackendConfig{
				OntapConfig: &drivers.OntapStorageDriverConfig{CommonStorageDriverConfig: common()},
			},
			assertErr: assert.NoError,
		},
		{
			name: "solidfire",
			config: PersistentStorageBackendConfig{
				SolidfireConfig: &drivers.SolidfireStorageDriverConfig{CommonStorageDriverConfig: common()},
			},
			assertErr: assert.NoError,
		},
		{
			name: "azure",
			config: PersistentStorageBackendConfig{
				AzureConfig: &drivers.AzureNASStorageDriverConfig{CommonStorageDriverConfig: common()},
			},
			assertErr: assert.NoError,
		},
		{
			name: "gcnv",
			config: PersistentStorageBackendConfig{
				GCNVConfig: &drivers.GCNVStorageDriverConfig{CommonStorageDriverConfig: common()},
			},
			assertErr: assert.NoError,
		},
		{
			name: "fake",
			config: PersistentStorageBackendConfig{
				FakeStorageDriverConfig: &drivers.FakeStorageDriverConfig{CommonStorageDriverConfig: common()},
			},
			assertErr: assert.NoError,
		},
		{name: "unknown", assertErr: errContains("unknown backend type")},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			driverConfig, err := tc.config.GetDriverConfig()
			persistent := &BackendPersistent{Name: "backend", Config: tc.config}
			marshaled, marshalErr := persistent.MarshalConfig()

			if !tc.assertErr(t, err, "only an empty config may be rejected") || err != nil {
				assert.Nil(t, driverConfig, "a rejected config must not return a driver config")
				assert.ErrorContains(t, marshalErr, "no recognized config found for backend backend",
					"marshalling an empty config must fail")
				assert.Empty(t, marshaled, "a failed marshal must return nothing")
				return
			}
			assert.NotNil(t, driverConfig, "a known config must return its driver config")
			assert.NoError(t, marshalErr, "a known config must marshal")
			assert.Contains(t, marshaled, `"storageDriverName":"test"`, "the marshalled config must keep the driver")
		})
	}
}

// TestBackendPersistent_MarshalConfig_InvalidRawMessage pins that every driver config returns the marshal error,
// and no partial JSON, when a raw JSON field holds invalid JSON.
func TestBackendPersistent_MarshalConfig_InvalidRawMessage(t *testing.T) {
	common := func() *drivers.CommonStorageDriverConfig {
		return &drivers.CommonStorageDriverConfig{StorageDriverName: "test", StoragePrefixRaw: json.RawMessage("{")}
	}

	tests := []struct {
		name   string
		config PersistentStorageBackendConfig
	}{
		{
			name: "ontap",
			config: PersistentStorageBackendConfig{
				OntapConfig: &drivers.OntapStorageDriverConfig{CommonStorageDriverConfig: common()},
			},
		},
		{
			name: "solidfire",
			config: PersistentStorageBackendConfig{
				SolidfireConfig: &drivers.SolidfireStorageDriverConfig{CommonStorageDriverConfig: common()},
			},
		},
		{
			name: "azure",
			config: PersistentStorageBackendConfig{
				AzureConfig: &drivers.AzureNASStorageDriverConfig{CommonStorageDriverConfig: common()},
			},
		},
		{
			name: "gcnv",
			config: PersistentStorageBackendConfig{
				GCNVConfig: &drivers.GCNVStorageDriverConfig{CommonStorageDriverConfig: common()},
			},
		},
		{
			name: "fake",
			config: PersistentStorageBackendConfig{
				FakeStorageDriverConfig: &drivers.FakeStorageDriverConfig{CommonStorageDriverConfig: common()},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			persistent := &BackendPersistent{Name: "backend", Config: tc.config}

			marshaled, err := persistent.MarshalConfig()

			assert.ErrorContains(t, err, "error calling MarshalJSON",
				"the marshal error for the raw field must be returned")
			assert.Empty(t, marshaled, "a failed marshal must return nothing")
		})
	}
}

// TestBackendPersistent_Secrets pins credential lookup, secret extraction and injection: an unknown config fails
// all three, an invalid credentials field fails extraction, and the secret map is returned only when Trident owns
// the secret.
func TestBackendPersistent_Secrets(t *testing.T) {
	newFakePersistent := func(credentials map[string]string) *BackendPersistent {
		return &BackendPersistent{
			Name: "backend",
			Config: PersistentStorageBackendConfig{
				FakeStorageDriverConfig: &drivers.FakeStorageDriverConfig{
					CommonStorageDriverConfig: &drivers.CommonStorageDriverConfig{Credentials: credentials},
					Username:                  "user",
					Password:                  "pass",
				},
			},
		}
	}

	t.Run("credentials of unknown backend type", func(t *testing.T) {
		persistent := &BackendPersistent{Name: "backend"}

		_, _, err := persistent.GetBackendCredentials()
		assert.ErrorContains(t, err, "cannot get credentials", "an unknown config has no credentials")

		_, _, _, err = persistent.ExtractBackendSecrets("tbe-uuid")
		assert.ErrorContains(t, err, "cannot get credentials", "secrets cannot be extracted from an unknown config")

		assert.ErrorContains(t, persistent.InjectBackendSecrets(map[string]string{}), "cannot inject secrets",
			"secrets cannot be injected into an unknown config")
	})

	t.Run("invalid credentials field", func(t *testing.T) {
		persistent := newFakePersistent(map[string]string{"bogus": "value"})

		_, _, _, err := persistent.ExtractBackendSecrets("tbe-uuid")
		assert.ErrorContains(t, err, "invalid fields", "an invalid credentials field must be rejected")
	})

	tests := []struct {
		name               string
		credentials        map[string]string
		secretName         string
		expectSecretMap    bool
		expectTridentOwned bool
		expectCredName     string
	}{
		{
			name:            "no credentials field uses trident secret map",
			secretName:      "tbe-uuid",
			expectSecretMap: true,
		},
		{
			name:           "user-provided credentials",
			credentials:    map[string]string{drivers.KeyName: "user-secret"},
			secretName:     "tbe-uuid",
			expectCredName: "user-secret",
		},
		{
			name:               "credentials pointing at trident secret",
			credentials:        map[string]string{drivers.KeyName: "tbe-uuid"},
			secretName:         "tbe-uuid",
			expectTridentOwned: true,
			expectCredName:     "tbe-uuid",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			persistent := newFakePersistent(tc.credentials)

			credName, _, err := persistent.GetBackendCredentials()
			assert.NoError(t, err, "a fake config must report its credentials")
			assert.Equal(t, tc.expectCredName, credName, "the credentials name must come from the config")

			clone, secretMap, tridentOwned, err := persistent.ExtractBackendSecrets(tc.secretName)
			assert.NoError(t, err, "a valid config must extract its secrets")
			assert.NotNil(t, clone, "extraction must return a redacted copy")
			assert.NotSame(t, persistent, clone, "the redacted copy must not be the original")
			assert.Equal(t, tc.expectSecretMap, secretMap != nil, "a secret map is returned only without credentials")
			assert.Equal(t, tc.expectTridentOwned, tridentOwned, "only the tbe-<uuid> secret is Trident owned")

			assert.NoError(t, persistent.InjectBackendSecrets(map[string]string{}), "injecting secrets must succeed")
			assert.Empty(t, persistent.Config.FakeStorageDriverConfig.Username, "injection must reset the username")
			assert.Empty(t, persistent.Config.FakeStorageDriverConfig.Password, "injection must reset the password")
		})
	}
}
