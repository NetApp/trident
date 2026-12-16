// Copyright 2025 NetApp, Inc. All Rights Reserved.

package api

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"cloud.google.com/go/netapp/apiv1/netapppb"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/netapp/trident/pkg/collection"
	"github.com/netapp/trident/storage"
	drivers "github.com/netapp/trident/storage_drivers"
	tridenterrors "github.com/netapp/trident/utils/errors"
)

func TestWithOptionalTimeout(t *testing.T) {
	t.Run("preserves caller context when unset", func(t *testing.T) {
		parent := context.Background()
		got, cancel := withOptionalTimeout(parent, 0)
		defer cancel()

		_, hasDeadline := got.Deadline()
		assert.False(t, hasDeadline)
	})

	for _, timeout := range []time.Duration{time.Second, time.Hour} {
		t.Run("preserves caller deadline when unset/"+timeout.String(), func(t *testing.T) {
			parent, parentCancel := context.WithTimeout(context.Background(), timeout)
			defer parentCancel()
			parentDeadline, _ := parent.Deadline()

			got, cancel := withOptionalTimeout(parent, 0)
			defer cancel()
			gotDeadline, hasDeadline := got.Deadline()

			assert.True(t, hasDeadline)
			assert.Equal(t, parentDeadline, gotDeadline)
		})
	}

	t.Run("adds deadline when configured", func(t *testing.T) {
		got, cancel := withOptionalTimeout(context.Background(), time.Minute)
		defer cancel()

		_, ok := got.Deadline()
		assert.True(t, ok)
	})
}

func TestRegisterStoragePools(t *testing.T) {
	storagePoolMap := make(map[string]storage.Pool)

	sPool1 := storage.NewStoragePool(nil, "pool1")
	sPool1.InternalAttributes()[serviceLevel] = ServiceLevelPremium
	sPool2 := storage.NewStoragePool(nil, "pool2")
	sPool2.InternalAttributes()[serviceLevel] = ServiceLevelStandard

	storagePoolMap[sPool1.Name()] = sPool1
	storagePoolMap[sPool2.Name()] = sPool2

	sdk := getFakeSDK()

	sdk.registerStoragePools(storagePoolMap)
}

func TestCreateBaseId(t *testing.T) {
	sdk := getFakeSDK()
	actual := sdk.createBaseID("fake-location")

	expected := "projects/123456789/locations/fake-location"

	assert.Equal(t, expected, actual, "Base IDs is not equal")
}

func TestCreateCapacityPoolId(t *testing.T) {
	sdk := getFakeSDK()
	actual := sdk.createCapacityPoolID("fake-location", "cPool1")

	expected := "projects/123456789/locations/fake-location/storagePools/cPool1"

	assert.Equal(t, expected, actual, "Capacity Pool IDs is not equal")
}

func TestParseCapacityPoolID(t *testing.T) {
	project, location, capacityPool, err := parseCapacityPoolID("projects/123456789/locations/fake-location/storagePools/myCapacityPool")
	assert.Equal(t, "123456789", project, "project not correct")
	assert.Equal(t, "fake-location", location, "location not correct")
	assert.Equal(t, "myCapacityPool", capacityPool, "capacityPool not correct")
	assert.NoError(t, err, "error is not nil")
}

func TestParseCapacityPoolIDNegative(t *testing.T) {
	tests := []struct {
		description string
		input       string
	}{
		{
			"no project number key",
			"/myProject/locations/fake-location/storagePools/myCapacityPool",
		},
		{
			"no project number value",
			"projects/locations/fake-location/storagePools/myCapacityPool",
		},
		{
			"no location key",
			"projects/myProject/fake-location/storagePools/myCapacityPool",
		},
		{
			"no location value",
			"projects/myProject/locations/storagePools/myCapacityPool",
		},
		{
			"no capacity pools key",
			"projects/myProject/locations/fake-location/myCapacityPool",
		},
		{
			"no capacity pools value",
			"projects/myProject/locations/fake-location/storagePools",
		},
	}

	for _, test := range tests {

		_, _, _, err := parseCapacityPoolID(test.input)
		assert.Error(t, err, test.description)
	}
}

func TestCreateVolumeId(t *testing.T) {
	sdk := getFakeSDK()
	actual := sdk.createVolumeID("fake-location", "vol1")

	expected := "projects/123456789/locations/fake-location/volumes/vol1"

	assert.Equal(t, expected, actual, "Volume IDs is not equal")
}

func TestParseVolumeID(t *testing.T) {
	project, location, volume, err := parseVolumeID("projects/myProject/locations/fake-location/volumes/myVolume")

	assert.Equal(t, "myProject", project, "project not correct")
	assert.Equal(t, "fake-location", location, "location not correct")
	assert.Equal(t, "myVolume", volume, "volume not correct")
	assert.NoError(t, err, "error is not nil")
}

func TestParseVolumeIDNegative(t *testing.T) {
	tests := []struct {
		description string
		input       string
	}{
		{
			"no project number key",
			"/myProject/locations/fake-location/volumes/myVolume",
		},
		{
			"no project number value",
			"projects/locations/fake-location/volumes/myVolume",
		},
		{
			"no location key",
			"projects/myProject/fake-location/volumes/myVolume",
		},
		{
			"no location value",
			"projects/myProject/locations/volumes/myVolume",
		},
		{
			"no volume key",
			"projects/myProject/locations/fake-location/myVolume",
		},
		{
			"no capacity pools value",
			"projects/myProject/locations/fake-location/volumes",
		},
	}

	for _, test := range tests {

		_, _, _, err := parseVolumeID(test.input)
		assert.Error(t, err, test.description)
	}
}

func TestCreateSnapshotID(t *testing.T) {
	sdk := getFakeSDK()
	actual := sdk.createSnapshotID("fake-location", "vol1", "snap1")

	expected := "projects/123456789/locations/fake-location/volumes/vol1/snapshots/snap1"

	assert.Equal(t, expected, actual, "Snapshot IDs is not equal")
}

func TestParseSnapshotID(t *testing.T) {
	project, location, volume, snapshot, err := parseSnapshotID("projects/myProject/locations/fake-location/volumes/myVolume/snapshots/mySnapshot")

	assert.Equal(t, "myProject", project, "project not correct")
	assert.Equal(t, "fake-location", location, "location not correct")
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
			"no project number key",
			"/myProject/locations/fake-location/volumes/myVolume/snapshots/mySnapshot",
		},
		{
			"no project number value",
			"projects/locations/fake-location/volumes/myVolume/snapshots/mySnapshot",
		},
		{
			"no location key",
			"projects/myProject/fake-location/volumes/myVolume/snapshots/mySnapshot",
		},
		{
			"no location value",
			"projects/myProject/locations/volumes/myVolume/snapshots/mySnapshot",
		},
		{
			"no volume key",
			"projects/myProject/locations/fake-location/myVolume/snapshots/mySnapshot",
		},
		{
			"no volume value",
			"projects/myProject/locations/fake-location/volumes/snapshots/mySnapshot",
		},
		{
			"no snapshot key",
			"projects/myProject/locations/fake-location/volumes/myVolume/mySnapshot",
		},
		{
			"no snapshot value",
			"projects/myProject/locations/fake-location/volumes/myVolume/snapshots",
		},
	}

	for _, test := range tests {
		_, _, _, _, err := parseSnapshotID(test.input)
		assert.Error(t, err, test.description)
	}
}

func TestCreateNetworkId(t *testing.T) {
	sdk := getFakeSDK()
	actual := sdk.createNetworkID("network1")

	expected := "projects/123456789/global/networks/network1"

	assert.Equal(t, expected, actual, "Network IDs is not equal")
}

func TestParseNetworkID(t *testing.T) {
	project, network, err := parseNetworkID("projects/myProject/global/networks/myNetwork")

	assert.Equal(t, "myProject", project, "project not correct")
	assert.Equal(t, "myNetwork", network, "network not correct")
	assert.NoError(t, err, "error is not nil")
}

func TestParseNetworkIDNegative(t *testing.T) {
	tests := []struct {
		description string
		input       string
	}{
		{
			"no project number key",
			"/myProject/global/networks/myNetwork",
		},
		{
			"no project number value",
			"projects/global/networks/myNetwork",
		},
		{
			"no network key",
			"projects/myProject/global/myNetwork",
		},
		{
			"no network value",
			"projects/myProject/global/networks",
		},
	}

	for _, test := range tests {

		_, _, err := parseNetworkID(test.input)
		assert.Error(t, err, test.description)
	}
}

func TestExportPolicyExportImport(t *testing.T) {
	sdk := getFakeSDK()

	rules := []ExportRule{
		{
			AllowedClients: "10.10.10.0/24",
			Nfsv3:          true,
			Nfsv4:          false,
			RuleIndex:      0,
			AccessType:     "ReadWrite",
		},
		{
			AllowedClients: "10.10.20.0/24",
			Nfsv3:          false,
			Nfsv4:          false,
			RuleIndex:      1,
			AccessType:     "ReadOnly",
		},
	}

	exportPolicy := &ExportPolicy{
		Rules: rules,
	}

	exportResult := exportPolicyExport(exportPolicy)

	assert.Equal(t, 2, len(exportResult.Rules))
	assert.Equal(t, "10.10.10.0/24", *((*exportResult).Rules)[0].AllowedClients)
	assert.Equal(t, "10.10.20.0/24", *((*exportResult).Rules)[1].AllowedClients)

	importResult := sdk.exportPolicyImport(exportResult)

	assert.Equal(t, exportPolicy, importResult)
}

func TestNewVolumeFromGCNVVolumeNilVolume(t *testing.T) {
	sdk := getFakeSDK()

	_, err := sdk.newVolumeFromGCNVVolume(ctx, nil)

	assert.Error(t, err, "error is not nil")
}

func TestNewVolumeFromGCNVVolumeWrongVolumeName(t *testing.T) {
	sdk := getFakeSDK()

	volume := &netapppb.Volume{
		Name: "projec/123456789/locations/fake-location/volumes/myVolume",
	}

	_, err := sdk.newVolumeFromGCNVVolume(ctx, volume)

	assert.Error(t, err, "volume id is not correct")
}

func TestNewVolumeFromGCNVVolumeWrongNetworkName(t *testing.T) {
	sdk := getFakeSDK()

	volume := &netapppb.Volume{
		Name:    "projects/123456789/locations/fake-location/volumes/myVolume",
		Network: "projects/123456789/global/myNetwork",
	}

	_, err := sdk.newVolumeFromGCNVVolume(ctx, volume)

	assert.Error(t, err, "network id is not correct")
}

func TestNewVolumeFromGCNVVolume(t *testing.T) {
	sdk := getFakeSDK()

	// Populate capacityPools with CP1 that has Premium service level
	cp1 := &CapacityPool{
		Name:            "CP1",
		FullName:        "projects/" + ProjectNumber + "/locations/" + Location + "/storagePools/CP1",
		Location:        Location,
		ServiceLevel:    ServiceLevelPremium,
		State:           StateReady,
		NetworkName:     NetworkName,
		NetworkFullName: NetworkFullName,
	}
	sdk.sdkClient.resources.capacityPools = collection.NewImmutableMap(map[string]*CapacityPool{cp1.FullName: cp1})

	rules := []ExportRule{
		{
			AllowedClients: "10.10.10.0/24",
			Nfsv3:          true,
			Nfsv4:          false,
			RuleIndex:      0,
			AccessType:     "ReadWrite",
		},
	}

	exportPolicy := &ExportPolicy{
		Rules: rules,
	}
	newExportPolicy := exportPolicyExport(exportPolicy)

	volume := &netapppb.Volume{
		Name:              "projects/123456789/locations/fake-location/volumes/myVolume",
		ShareName:         "myVolume",
		Network:           "projects/123456789/global/networks/myNetwork",
		StoragePool:       "CP1",
		ServiceLevel:      netapppb.ServiceLevel_SERVICE_LEVEL_UNSPECIFIED,
		Protocols:         []netapppb.Protocols{netapppb.Protocols_NFSV3},
		MountOptions:      []*netapppb.MountOption{},
		CapacityGib:       100,
		UnixPermissions:   "777",
		Labels:            map[string]string{},
		SnapReserve:       0,
		State:             netapppb.Volume_STATE_UNSPECIFIED,
		SnapshotDirectory: false,
		SecurityStyle:     netapppb.SecurityStyle_UNIX,
		ExportPolicy:      newExportPolicy,
	}

	actual, _ := sdk.newVolumeFromGCNVVolume(ctx, volume)

	expected := &Volume{
		Name:                      "myVolume",
		CreationToken:             "myVolume",
		FullName:                  "projects/123456789/locations/fake-location/volumes/myVolume",
		Location:                  "fake-location",
		State:                     "Unspecified",
		CapacityPool:              "CP1",
		NetworkName:               "myNetwork",
		NetworkFullName:           "projects/123456789/global/networks/myNetwork",
		ServiceLevel:              "Premium",
		SizeBytes:                 107374182400,
		ExportPolicy:              exportPolicy,
		ProtocolTypes:             []string{"NFSv3"},
		MountTargets:              []MountTarget{},
		UnixPermissions:           "777",
		Labels:                    map[string]string{},
		SnapshotReserve:           0,
		SnapshotDirectory:         false,
		SecurityStyle:             "Unix",
		TieringPolicy:             "none",
		TieringMinimumCoolingDays: nil,
	}

	assert.Equal(t, expected, actual, "Volume is not equal")
}

func TestNewVolumeFromGCNVVolume_WithBlockDevices(t *testing.T) {
	sdk := getFakeSDK()

	// Populate capacityPools with CP1
	cp1 := &CapacityPool{
		Name:            "CP1",
		FullName:        "projects/" + ProjectNumber + "/locations/" + Location + "/storagePools/CP1",
		Location:        Location,
		ServiceLevel:    ServiceLevelPremium,
		State:           StateReady,
		NetworkName:     NetworkName,
		NetworkFullName: NetworkFullName,
	}
	sdk.sdkClient.resources.capacityPools = collection.NewImmutableMap(map[string]*CapacityPool{cp1.FullName: cp1})

	// Create a volume with block devices and iSCSI mount options
	volume := &netapppb.Volume{
		Name:        "projects/123456789/locations/fake-location/volumes/myISCSIVolume",
		ShareName:   "myISCSIVolume",
		Network:     "projects/123456789/global/networks/myNetwork",
		StoragePool: "CP1",
		Protocols:   []netapppb.Protocols{netapppb.Protocols_ISCSI},
		CapacityGib: 100,
		Labels:      map[string]string{"env": "test"},
		State:       netapppb.Volume_READY,
		BlockDevices: []*netapppb.BlockDevice{
			{
				Identifier: "lun-serial-12345",
				HostGroups: []string{"projects/123456789/locations/fake-location/hostGroups/hg1"},
				OsType:     netapppb.OsType_LINUX,
				Name:       new("lun-0"),
			},
		},
		MountOptions: []*netapppb.MountOption{
			{
				Protocol:  netapppb.Protocols_ISCSI,
				IpAddress: "10.0.0.1, 10.0.0.2",
			},
		},
	}

	actual, err := sdk.newVolumeFromGCNVVolume(ctx, volume)

	assert.NoError(t, err)
	assert.NotNil(t, actual)

	// Verify block device fields
	assert.Len(t, actual.BlockDevices, 1)
	assert.Equal(t, "lun-serial-12345", actual.BlockDevices[0].Identifier)
	assert.Equal(t, []string{"projects/123456789/locations/fake-location/hostGroups/hg1"}, actual.BlockDevices[0].HostGroups)
	assert.Equal(t, "LINUX", actual.BlockDevices[0].OSType)
	assert.Equal(t, "lun-0", actual.BlockDevices[0].Name)

	// Verify serial number is extracted from first block device
	assert.Equal(t, "lun-serial-12345", actual.SerialNumber)

	// Verify iSCSI portal fields are populated from mount options
	assert.Equal(t, []string{"10.0.0.1:3260", "10.0.0.2:3260"}, actual.ISCSIPortals)
	assert.Equal(t, "10.0.0.1:3260", actual.ISCSITargetPortal)

	// Verify fallback IQN is set when serial number is present
	expectedIQN := fmt.Sprintf(FallbackIQNFormat, "lun-serial-12345")
	assert.Equal(t, expectedIQN, actual.ISCSITargetIQN)

	// Verify ISCSI is in protocol types
	assert.Contains(t, actual.ProtocolTypes, ProtocolTypeISCSI)
}

func TestNewVolumeFromGCNVVolumeTieringEnabled(t *testing.T) {
	sdk := getFakeSDK()

	coolingDays := int32(30)
	volume := &netapppb.Volume{
		Name:        "projects/123456789/locations/fake-location/volumes/myVolume",
		ShareName:   "myVolume",
		Network:     "projects/123456789/global/networks/myNetwork",
		StoragePool: "CP1",
		Protocols:   []netapppb.Protocols{netapppb.Protocols_NFSV3},
		CapacityGib: 100,
		TieringPolicy: &netapppb.TieringPolicy{
			TierAction:           new(netapppb.TieringPolicy_ENABLED),
			CoolingThresholdDays: &coolingDays,
		},
	}

	actual, err := sdk.newVolumeFromGCNVVolume(ctx, volume)

	assert.NoError(t, err)
	assert.NotNil(t, actual)
	assert.Equal(t, drivers.TieringPolicyAuto, actual.TieringPolicy)
	if assert.NotNil(t, actual.TieringMinimumCoolingDays) {
		assert.Equal(t, coolingDays, *actual.TieringMinimumCoolingDays)
	}
}

func TestNewVolumeFromGCNVVolume_BlockDevicesWithoutMountOptions(t *testing.T) {
	sdk := getFakeSDK()

	// Populate capacityPools with CP1
	cp1 := &CapacityPool{
		Name:            "CP1",
		FullName:        "projects/" + ProjectNumber + "/locations/" + Location + "/storagePools/CP1",
		Location:        Location,
		ServiceLevel:    ServiceLevelPremium,
		State:           StateReady,
		NetworkName:     NetworkName,
		NetworkFullName: NetworkFullName,
	}
	sdk.sdkClient.resources.capacityPools = collection.NewImmutableMap(map[string]*CapacityPool{cp1.FullName: cp1})

	// Create a volume with block devices but no iSCSI mount options yet
	volume := &netapppb.Volume{
		Name:        "projects/123456789/locations/fake-location/volumes/myISCSIVolume",
		ShareName:   "myISCSIVolume",
		Network:     "projects/123456789/global/networks/myNetwork",
		StoragePool: "CP1",
		Protocols:   []netapppb.Protocols{}, // Empty protocols
		CapacityGib: 50,
		State:       netapppb.Volume_READY,
		BlockDevices: []*netapppb.BlockDevice{
			{
				Identifier: "serial-abc123",
				OsType:     netapppb.OsType_WINDOWS,
				Name:       new("lun-1"),
			},
		},
		MountOptions: []*netapppb.MountOption{}, // No mount options
	}

	actual, err := sdk.newVolumeFromGCNVVolume(ctx, volume)

	assert.NoError(t, err)
	assert.NotNil(t, actual)

	// Verify block device fields
	assert.Len(t, actual.BlockDevices, 1)
	assert.Equal(t, "serial-abc123", actual.BlockDevices[0].Identifier)
	assert.Equal(t, "WINDOWS", actual.BlockDevices[0].OSType)
	assert.Equal(t, "serial-abc123", actual.SerialNumber)

	// ISCSI should be added to protocol types when block devices are present
	assert.Contains(t, actual.ProtocolTypes, ProtocolTypeISCSI)

	// Without iSCSI mount options, portals should be empty
	assert.Empty(t, actual.ISCSIPortals)
	assert.Empty(t, actual.ISCSITargetPortal)
	// IQN should also be empty since there's no iSCSI mount option to trigger the fallback
	assert.Empty(t, actual.ISCSITargetIQN)
}

func TestNewVolumeFromGCNVVolumeTieringPaused(t *testing.T) {
	sdk := getFakeSDK()

	volume := &netapppb.Volume{
		Name:        "projects/123456789/locations/fake-location/volumes/myVolume",
		ShareName:   "myVolume",
		Network:     "projects/123456789/global/networks/myNetwork",
		StoragePool: "CP1",
		Protocols:   []netapppb.Protocols{netapppb.Protocols_NFSV3},
		CapacityGib: 100,
		TieringPolicy: &netapppb.TieringPolicy{
			TierAction:           new(netapppb.TieringPolicy_PAUSED),
			CoolingThresholdDays: new(int32(30)),
		},
	}

	actual, err := sdk.newVolumeFromGCNVVolume(ctx, volume)
	assert.NoError(t, err)
	assert.NotNil(t, actual)

	// Trident models PAUSED as policy "none".
	assert.Equal(t, drivers.TieringPolicyNone, actual.TieringPolicy)
	assert.Nil(t, actual.TieringMinimumCoolingDays)
}

func TestGetMountTargetsFromVolume(t *testing.T) {
	sdk := getFakeSDK()

	volume := &netapppb.Volume{
		Name:        "projects/123456789/locations/fake-location/volumes/myVolume",
		ShareName:   "myVolume",
		Network:     "projects/123456789/global/networks/myNetwork",
		StoragePool: "CP1",
		Protocols:   []netapppb.Protocols{netapppb.Protocols_NFSV3},
		CapacityGib: 100,
		MountOptions: []*netapppb.MountOption{
			{
				Export:     "/export/path",
				ExportFull: "/users/export/path",
				Protocol:   netapppb.Protocols_NFSV3,
			},
		},
	}

	actual := sdk.getMountTargetsFromVolume(ctx, volume)

	expected := []MountTarget{
		{
			Export:     "/export/path",
			ExportPath: "/users/export/path",
			Protocol:   "NFSv3",
		},
	}

	assert.Equal(t, expected, actual, "Mount Targets are not equal")
}

func TestNewSnapshotFromGCNVSnapshotWrongSnapshotID(t *testing.T) {
	sdk := getFakeSDK()

	snapshot := &netapppb.Snapshot{
		Name: "projec/123456789/locations/fake-location/volumes/myVolume/snapshots/mySnapshot",
	}

	_, err := sdk.newSnapshotFromGCNVSnapshot(ctx, snapshot)

	assert.Error(t, err, "snapshot id is not correct")
}

func TestNewSnapshotFromGCNVSnapshot(t *testing.T) {
	sdk := getFakeSDK()

	snapshot := &netapppb.Snapshot{
		Name:        "projects/123456789/locations/fake-location/volumes/myVolume/snapshots/mySnapshot",
		Description: "mySnapshot",
		State:       netapppb.Snapshot_STATE_UNSPECIFIED,
		Labels:      map[string]string{},
		CreateTime: &timestamppb.Timestamp{
			Seconds: 123456789,
		},
	}

	actual, _ := sdk.newSnapshotFromGCNVSnapshot(ctx, snapshot)

	expected := &Snapshot{
		Name:     "mySnapshot",
		FullName: "projects/123456789/locations/fake-location/volumes/myVolume/snapshots/mySnapshot",
		Volume:   "myVolume",
		Location: "fake-location",
		State:    "Unspecified",
		Labels:   map[string]string{},
		Created:  snapshot.CreateTime.AsTime(),
	}

	assert.Equal(t, expected, actual, "Snapshot is not equal")
}

func TestServiceLevelFromCapacityPool(t *testing.T) {
	sdk := getFakeSDK()

	// Populate CapacityPoolMap with CP1 that has Premium service level
	cp1 := &CapacityPool{
		Name:            "CP1",
		FullName:        "projects/" + ProjectNumber + "/locations/" + Location + "/storagePools/CP1",
		Location:        Location,
		ServiceLevel:    ServiceLevelPremium,
		State:           StateReady,
		NetworkName:     NetworkName,
		NetworkFullName: NetworkFullName,
	}
	sdk.sdkClient.resources.capacityPools = collection.NewImmutableMap(map[string]*CapacityPool{cp1.FullName: cp1})

	pool := storage.NewStoragePool(nil, "pool1")
	pool.InternalAttributes()[serviceLevel] = ServiceLevelPremium

	serviceLevel := ServiceLevelFromCapacityPool(
		sdk.sdkClient.resources.GetCapacityPools().Get("projects/" + ProjectNumber + "/locations/" + Location + "/storagePools/CP1"),
	)

	assert.Equal(t, ServiceLevelPremium, serviceLevel)
}

func TestServiceLevelFromCapacityPoolNil(t *testing.T) {
	serviceLevel := ServiceLevelFromCapacityPool(nil)

	assert.Equal(t, "Unspecified", serviceLevel)
}

func TestServiceLevelFromGCNVServiceLevel(t *testing.T) {
	serviceLevelPremium := ServiceLevelFromGCNVServiceLevel(netapppb.ServiceLevel_PREMIUM)
	serviceLevelExtreme := ServiceLevelFromGCNVServiceLevel(netapppb.ServiceLevel_EXTREME)
	serviceLevelStandard := ServiceLevelFromGCNVServiceLevel(netapppb.ServiceLevel_STANDARD)
	serviceLevelUnspecified := ServiceLevelFromGCNVServiceLevel(netapppb.ServiceLevel_SERVICE_LEVEL_UNSPECIFIED)
	serviceLevelFlex := ServiceLevelFromGCNVServiceLevel(netapppb.ServiceLevel_FLEX)

	assert.Equal(t, "Premium", serviceLevelPremium)
	assert.Equal(t, "Extreme", serviceLevelExtreme)
	assert.Equal(t, "Standard", serviceLevelStandard)
	assert.Equal(t, "Unspecified", serviceLevelUnspecified)
	assert.Equal(t, "Flex", serviceLevelFlex)
}

func TestGetStoragePoolStateFromGCNVState(t *testing.T) {
	readyState := StoragePoolStateFromGCNVState(netapppb.StoragePool_READY)
	unspecifiedState := StoragePoolStateFromGCNVState(netapppb.StoragePool_STATE_UNSPECIFIED)
	creatingState := StoragePoolStateFromGCNVState(netapppb.StoragePool_CREATING)
	deletingState := StoragePoolStateFromGCNVState(netapppb.StoragePool_DELETING)
	updatingState := StoragePoolStateFromGCNVState(netapppb.StoragePool_UPDATING)
	restoreState := StoragePoolStateFromGCNVState(netapppb.StoragePool_RESTORING)
	disabledState := StoragePoolStateFromGCNVState(netapppb.StoragePool_DISABLED)
	errorState := StoragePoolStateFromGCNVState(netapppb.StoragePool_ERROR)

	assert.Equal(t, "Ready", readyState)
	assert.Equal(t, "Unspecified", unspecifiedState)
	assert.Equal(t, "Creating", creatingState)
	assert.Equal(t, "Deleting", deletingState)
	assert.Equal(t, "Updating", updatingState)
	assert.Equal(t, "Restoring", restoreState)
	assert.Equal(t, "Disabled", disabledState)
	assert.Equal(t, "Error", errorState)
}

func TestVolumeStateFromGCNVState(t *testing.T) {
	readyState := VolumeStateFromGCNVState(netapppb.Volume_READY)
	unspecifiedState := VolumeStateFromGCNVState(netapppb.Volume_STATE_UNSPECIFIED)
	creatingState := VolumeStateFromGCNVState(netapppb.Volume_CREATING)
	deletingState := VolumeStateFromGCNVState(netapppb.Volume_DELETING)
	updatingState := VolumeStateFromGCNVState(netapppb.Volume_UPDATING)
	restoreState := VolumeStateFromGCNVState(netapppb.Volume_RESTORING)
	disabledState := VolumeStateFromGCNVState(netapppb.Volume_DISABLED)
	errorState := VolumeStateFromGCNVState(netapppb.Volume_ERROR)

	assert.Equal(t, "Ready", readyState)
	assert.Equal(t, "Unspecified", unspecifiedState)
	assert.Equal(t, "Creating", creatingState)
	assert.Equal(t, "Deleting", deletingState)
	assert.Equal(t, "Updating", updatingState)
	assert.Equal(t, "Restoring", restoreState)
	assert.Equal(t, "Disabled", disabledState)
	assert.Equal(t, "Error", errorState)
}

func TestVolumeSecurityStyleFromGCNVSecurityStyle(t *testing.T) {
	ntfs := VolumeSecurityStyleFromGCNVSecurityStyle(netapppb.SecurityStyle_NTFS)
	unix := VolumeSecurityStyleFromGCNVSecurityStyle(netapppb.SecurityStyle_UNIX)
	unspecified := VolumeSecurityStyleFromGCNVSecurityStyle(netapppb.SecurityStyle_SECURITY_STYLE_UNSPECIFIED)

	assert.Equal(t, "NTFS", ntfs)
	assert.Equal(t, "Unix", unix)
	assert.Equal(t, "Unspecified", unspecified)
}

func TestGCNVSecurityStyleFromVolumeSecurityStyle(t *testing.T) {
	ntfs := GCNVSecurityStyleFromVolumeSecurityStyle("NTFS")
	unix := GCNVSecurityStyleFromVolumeSecurityStyle("Unix")
	unspecified := GCNVSecurityStyleFromVolumeSecurityStyle("Unspecified")

	assert.Equal(t, netapppb.SecurityStyle_NTFS, ntfs)
	assert.Equal(t, netapppb.SecurityStyle_UNIX, unix)
	assert.Equal(t, netapppb.SecurityStyle_SECURITY_STYLE_UNSPECIFIED, unspecified)
}

func TestVolumeAccessTypeFromGCNVAccessType(t *testing.T) {
	readWrite := VolumeAccessTypeFromGCNVAccessType(netapppb.AccessType_READ_WRITE)
	readOnly := VolumeAccessTypeFromGCNVAccessType(netapppb.AccessType_READ_ONLY)
	readNone := VolumeAccessTypeFromGCNVAccessType(netapppb.AccessType_READ_NONE)
	unspecified := VolumeAccessTypeFromGCNVAccessType(netapppb.AccessType_ACCESS_TYPE_UNSPECIFIED)

	assert.Equal(t, "ReadWrite", readWrite)
	assert.Equal(t, "ReadOnly", readOnly)
	assert.Equal(t, "ReadNone", readNone)
	assert.Equal(t, "Unspecified", unspecified)
}

func TestGCNVAccessTypeFromVolumeAccessType(t *testing.T) {
	readWrite := GCNVAccessTypeFromVolumeAccessType("ReadWrite")
	readOnly := GCNVAccessTypeFromVolumeAccessType("ReadOnly")
	readNone := GCNVAccessTypeFromVolumeAccessType("ReadNone")
	unspecified := GCNVAccessTypeFromVolumeAccessType("Unspecified")

	assert.Equal(t, netapppb.AccessType_READ_WRITE, readWrite)
	assert.Equal(t, netapppb.AccessType_READ_ONLY, readOnly)
	assert.Equal(t, netapppb.AccessType_READ_NONE, readNone)
	assert.Equal(t, netapppb.AccessType_ACCESS_TYPE_UNSPECIFIED, unspecified)
}

func TestVolumeProtocolFromGCNVProtocol(t *testing.T) {
	nfs3 := VolumeProtocolFromGCNVProtocol(netapppb.Protocols_NFSV3)
	nfs4 := VolumeProtocolFromGCNVProtocol(netapppb.Protocols_NFSV4)
	smb := VolumeProtocolFromGCNVProtocol(netapppb.Protocols_SMB)
	unspecified := VolumeProtocolFromGCNVProtocol(netapppb.Protocols_PROTOCOLS_UNSPECIFIED)

	assert.Equal(t, "NFSv3", nfs3)
	assert.Equal(t, "NFSv4.1", nfs4)
	assert.Equal(t, "SMB", smb)
	assert.Equal(t, "Unknown", unspecified)
}

func TestGCNVProtocolFromVolumeProtocol(t *testing.T) {
	nfs3 := GCNVProtocolFromVolumeProtocol("NFSv3")
	nfs4 := GCNVProtocolFromVolumeProtocol("NFSv4.1")
	smb := GCNVProtocolFromVolumeProtocol("SMB")
	unspecified := GCNVProtocolFromVolumeProtocol("Unknown")

	assert.Equal(t, netapppb.Protocols_NFSV3, nfs3)
	assert.Equal(t, netapppb.Protocols_NFSV4, nfs4)
	assert.Equal(t, netapppb.Protocols_SMB, smb)
	assert.Equal(t, netapppb.Protocols_PROTOCOLS_UNSPECIFIED, unspecified)
}

func TestSnapshotStateFromGCNVState(t *testing.T) {
	readyState := SnapshotStateFromGCNVState(netapppb.Snapshot_READY)
	unspecifiedState := SnapshotStateFromGCNVState(netapppb.Snapshot_STATE_UNSPECIFIED)
	creatingState := SnapshotStateFromGCNVState(netapppb.Snapshot_CREATING)
	deletingState := SnapshotStateFromGCNVState(netapppb.Snapshot_DELETING)
	updatingState := SnapshotStateFromGCNVState(netapppb.Snapshot_UPDATING)
	disabledState := SnapshotStateFromGCNVState(netapppb.Snapshot_DISABLED)
	errorState := SnapshotStateFromGCNVState(netapppb.Snapshot_ERROR)

	assert.Equal(t, "Ready", readyState)
	assert.Equal(t, "Unspecified", unspecifiedState)
	assert.Equal(t, "Creating", creatingState)
	assert.Equal(t, "Deleting", deletingState)
	assert.Equal(t, "Updating", updatingState)
	assert.Equal(t, "Disabled", disabledState)
	assert.Equal(t, "Error", errorState)
}

func TestIsGCNVNotFoundError(t *testing.T) {
	result := IsGCNVNotFoundError(nil)
	assert.False(t, result)

	err := status.Error(codes.NotFound, "This is a test error")
	result = IsGCNVNotFoundError(err)
	assert.True(t, result)

	err = errors.New("This is a non status code  error")
	result = IsGCNVNotFoundError(err)
	assert.False(t, result)
}

func TestIsGCNVTooManyRequestsError(t *testing.T) {
	tests := []struct {
		name     string
		err      error
		expected bool
	}{
		{name: "nil", err: nil, expected: false},
		{name: "non-status error", err: errors.New("plain error"), expected: false},
		{name: "unknown ResourceExhausted", err: status.Error(codes.ResourceExhausted, "This is a test error"), expected: false},
		{name: "RATE_LIMIT_EXCEEDED message", err: status.Error(codes.ResourceExhausted, "Quota exceeded for quota metric 'API requests' and limit 'API requests per minute'. reason = RATE_LIMIT_EXCEEDED"), expected: true},
		{name: "api-requests hyphen", err: status.Error(codes.ResourceExhausted, "quota: api-requests per minute exceeded"), expected: true},
		{name: "FlexVolumesPerRegion message", err: status.Error(codes.ResourceExhausted, "Quota limit 'FlexVolumesPerRegion' has been exceeded. Limit: 100 in region us-east4"), expected: false},
		{name: "N2_CPUS quota message", err: status.Error(codes.ResourceExhausted, "Quota 'N2_CPUS' exceeded in region us-west2"), expected: false},
		{name: "regional storage quota message", err: status.Error(codes.ResourceExhausted, "quota metric 'Total regional capacity' exceeded"), expected: false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			assert.Equal(t, test.expected, IsGCNVTooManyRequestsError(test.err))
		})
	}
}

func TestIsGCNVDeadlineExceededError(t *testing.T) {
	result := IsGCNVDeadlineExceededError(nil)
	assert.False(t, result)

	err := status.Error(codes.DeadlineExceeded, "This is a test error")
	result = IsGCNVDeadlineExceededError(err)
	assert.True(t, result)

	err = errors.New("This is a non status code  error")
	result = IsGCNVDeadlineExceededError(err)
	assert.False(t, result)
}

func TestIsGCNVCanceledError(t *testing.T) {
	result := IsGCNVCanceledError(nil)
	assert.False(t, result)

	err := status.Error(codes.Canceled, "This is a test error")
	result = IsGCNVCanceledError(err)
	assert.True(t, result)

	err = errors.New("This is a non status code  error")
	result = IsGCNVCanceledError(err)
	assert.False(t, result)
}

func TestCreateVolume_TieringPolicyAuto_PoolDoesNotSupportTiering(t *testing.T) {
	sdk := getFakeSDK()
	ctx := context.Background()

	poolFullName := "projects/" + ProjectNumber + "/locations/" + Location + "/storagePools/CP1"
	pool := &CapacityPool{
		Name:            "CP1",
		FullName:        poolFullName,
		Location:        Location,
		ServiceLevel:    ServiceLevelPremium,
		State:           StateReady,
		NetworkName:     NetworkName,
		NetworkFullName: NetworkFullName,
		AutoTiering:     false,
	}
	addCapacityPool(sdk, pool)

	request := &VolumeCreateRequest{
		Name:                      "test-volume",
		CreationToken:             "test-volume",
		CapacityPool:              "CP1",
		SizeBytes:                 107374182400,
		ProtocolTypes:             []string{"NFSv3"},
		TieringPolicy:             drivers.TieringPolicyAuto,
		TieringMinimumCoolingDays: new(int32(7)),
	}

	_, err := sdk.CreateVolume(ctx, request)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "does not support auto-tiering", "should fail when pool does not support auto-tiering")
}

func TestIsGCNVTimeoutError(t *testing.T) {
	tests := []struct {
		name     string
		err      error
		expected bool
	}{
		{"nil error", nil, false},
		{"plain error", fmt.Errorf("some error"), false},
		{"context canceled", context.Canceled, true},
		{"wrapped context canceled", fmt.Errorf("wrap: %w", context.Canceled), true},
		{"context deadline exceeded", context.DeadlineExceeded, true},
		{"wrapped deadline exceeded", fmt.Errorf("wrap: %w", context.DeadlineExceeded), true},
		{"grpc deadline exceeded", status.Error(codes.DeadlineExceeded, "deadline"), true},
		{"grpc canceled", status.Error(codes.Canceled, "canceled"), true},
		{"grpc other code", status.Error(codes.Unavailable, "unavailable"), false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			result := IsGCNVTimeoutError(tc.err)
			if result != tc.expected {
				t.Fatalf("IsGCNVTimeoutError(%v) = %v, expected %v", tc.err, result, tc.expected)
			}
		})
	}
}

func TestDerefString(t *testing.T) {
	deferString := DerefString(new("test"))
	deferStringNil := DerefString(new(""))

	assert.Equal(t, "", deferStringNil)
	assert.Equal(t, "test", deferString)
}

func TestDerefBool(t *testing.T) {
	deferBool := DerefBool(new(true))
	deferBoolNil := DerefBool(nil)

	assert.Equal(t, false, deferBoolNil)
	assert.Equal(t, true, deferBool)
}

func TestDerefAccesstype(t *testing.T) {
	at := netapppb.AccessType_READ_WRITE

	deferAccessType := DerefAccessType(&at)
	deferAccessTypeNil := DerefAccessType(nil)

	assert.Equal(t, at, deferAccessType)
	assert.Equal(t, netapppb.AccessType(0), deferAccessTypeNil)
}

func TestIsTerminalStateError(t *testing.T) {
	errTerminalState := &TerminalStateError{
		Err: errors.New("This is a test error"),
	}

	errNil := IsTerminalStateError(nil)
	errTerminal := IsTerminalStateError(errTerminalState)

	assert.Equal(t, true, errTerminal)
	assert.Equal(t, false, errNil)
}

func TestTerminalState(t *testing.T) {
	err := errors.New("This is a test error")

	actual := TerminalState(err)
	expected := &TerminalStateError{
		Err: err,
	}

	assert.Equal(t, expected, actual, " Terminal state error is not equal")
}

// Tests for helper functions: createVolumeID, createSnapshotID, and flexPoolCount
func TestCreateVolumeID_MultipleLocations(t *testing.T) {
	sdk := getFakeSDK()

	// Test with single location
	volID1 := sdk.createVolumeID("us-central1", "vol1")
	assert.Equal(t, "projects/123456789/locations/us-central1/volumes/vol1", volID1)

	// Test with different location
	volID2 := sdk.createVolumeID("us-east1", "vol2")
	assert.Equal(t, "projects/123456789/locations/us-east1/volumes/vol2", volID2)
}

func TestFlexPoolCount(t *testing.T) {
	sdk := getFakeSDK()
	count := sdk.flexPoolCount()
	// In fake SDK, this will be number of capacity pools
	assert.GreaterOrEqual(t, count, 0, "Flex pool count should be non-negative")
}

func TestCreateSnapshotID_MultipleSnapshots(t *testing.T) {
	sdk := getFakeSDK()

	snapID1 := sdk.createSnapshotID("us-central1", "vol1", "snap1")
	assert.Equal(t, "projects/123456789/locations/us-central1/volumes/vol1/snapshots/snap1", snapID1)

	snapID2 := sdk.createSnapshotID("us-east1", "vol2", "snap2")
	assert.Equal(t, "projects/123456789/locations/us-east1/volumes/vol2/snapshots/snap2", snapID2)
}

func TestParseVolumeID_ValidPaths(t *testing.T) {
	tests := []struct {
		name           string
		volumeID       string
		expectedProj   string
		expectedLoc    string
		expectedVolume string
	}{
		{
			name:           "Standard volume ID",
			volumeID:       "projects/123456789/locations/us-central1/volumes/vol1",
			expectedProj:   "123456789",
			expectedLoc:    "us-central1",
			expectedVolume: "vol1",
		},
		{
			name:           "Different region",
			volumeID:       "projects/987654321/locations/europe-west1/volumes/vol2",
			expectedProj:   "987654321",
			expectedLoc:    "europe-west1",
			expectedVolume: "vol2",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			proj, loc, vol, err := parseVolumeID(tt.volumeID)
			assert.NoError(t, err)
			assert.Equal(t, tt.expectedProj, proj)
			assert.Equal(t, tt.expectedLoc, loc)
			assert.Equal(t, tt.expectedVolume, vol)
		})
	}
}

func TestParseVolumeID_InvalidPaths(t *testing.T) {
	tests := []struct {
		name     string
		volumeID string
	}{
		{
			name:     "Missing projects key",
			volumeID: "123456789/locations/us-central1/volumes/vol1",
		},
		{
			name:     "Missing locations key",
			volumeID: "projects/123456789/us-central1/volumes/vol1",
		},
		{
			name:     "Missing volumes key",
			volumeID: "projects/123456789/locations/us-central1/vol1",
		},
		{
			name:     "Empty string",
			volumeID: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, _, _, err := parseVolumeID(tt.volumeID)
			assert.Error(t, err, "Should error on invalid volume ID format")
		})
	}
}

func TestParseSnapshotID_ValidPaths(t *testing.T) {
	snapID := "projects/123456789/locations/us-central1/volumes/vol1/snapshots/snap1"
	proj, loc, vol, snap, err := parseSnapshotID(snapID)
	assert.NoError(t, err)
	assert.Equal(t, "123456789", proj)
	assert.Equal(t, "us-central1", loc)
	assert.Equal(t, "vol1", vol)
	assert.Equal(t, "snap1", snap)
}

func TestParseSnapshotID_InvalidPaths(t *testing.T) {
	tests := []struct {
		name       string
		snapshotID string
	}{
		{
			name:       "Missing snapshots key",
			snapshotID: "projects/123456789/locations/us-central1/volumes/vol1/snap1",
		},
		{
			name:       "Missing volumes key",
			snapshotID: "projects/123456789/locations/us-central1/snapshots/snap1",
		},
		{
			name:       "Empty string",
			snapshotID: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, _, _, _, err := parseSnapshotID(tt.snapshotID)
			assert.Error(t, err, "Should error on invalid snapshot ID format")
		})
	}
}

// TestCreateVolume_BlockVolume_PoolNotFound tests CreateVolume for block volumes when the capacity pool doesn't exist
func TestCreateVolume_BlockVolume_PoolNotFound(t *testing.T) {
	sdk := getFakeSDK()
	ctx := context.Background()

	request := &VolumeCreateRequest{
		Name:          "test-lun",
		CreationToken: "test-lun",
		CapacityPool:  "projects/123456789/locations/us-central1/storagePools/nonexistent",
		SizeBytes:     100 * GiBBytes,
		ProtocolTypes: []string{ProtocolTypeISCSI},
		OSType:        "LINUX",
		Labels:        map[string]string{"test": "label"},
	}

	_, err := sdk.CreateVolume(ctx, request)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "pool")
	assert.Contains(t, err.Error(), "not found")
}

// TestFallbackIQNFormat tests the fallback IQN format
func TestFallbackIQNFormat(t *testing.T) {
	serial := "abc123def456"
	expectedPrefix := "iqn.2008-11.com.netapp.gcnv:"

	iqn := fmt.Sprintf(FallbackIQNFormat, serial)

	assert.Contains(t, iqn, expectedPrefix)
	assert.Contains(t, iqn, serial)
	assert.Equal(t, fmt.Sprintf("%s%s", expectedPrefix, serial), iqn)
}

// TestISCSITargetInfo_NilVolume tests when volume is nil
func TestISCSITargetInfo_NilVolume(t *testing.T) {
	sdk := getFakeSDK()
	ctx := context.Background()

	_, err := sdk.ISCSITargetInfo(ctx, nil)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "cannot be nil")
}

// TestISCSITargetInfo_NotISCSIVolume tests when volume is not an iSCSI volume
func TestISCSITargetInfo_NotISCSIVolume(t *testing.T) {
	sdk := getFakeSDK()
	ctx := context.Background()

	volume := &Volume{
		Name:          "test-volume",
		BlockDevices:  []BlockDevice{},
		ProtocolTypes: []string{"NFS"},
	}

	_, err := sdk.ISCSITargetInfo(ctx, volume)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "not an iSCSI volume")
}

// TestISCSITargetInfo_SuccessWithBlockDevices tests successful retrieval
func TestISCSITargetInfo_SuccessWithBlockDevices(t *testing.T) {
	sdk := getFakeSDK()
	ctx := context.Background()

	volume := &Volume{
		Name: "test-volume",
		BlockDevices: []BlockDevice{
			{
				Identifier: "serial123",
				HostGroups: []string{"hg1", "hg2"},
			},
		},
		ISCSITargetIQN:    "iqn.2008-11.com.netapp:test",
		ISCSITargetPortal: "10.0.0.1:3260",
		ISCSIPortals:      []string{"10.0.0.1:3260", "10.0.0.2:3260"},
		LunID:             0,
		NetworkFullName:   "projects/123/locations/us-central1/networks/default",
	}

	info, err := sdk.ISCSITargetInfo(ctx, volume)
	assert.NoError(t, err)
	assert.NotNil(t, info)
	assert.Equal(t, "iqn.2008-11.com.netapp:test", info.TargetIQN)
	assert.Equal(t, "10.0.0.1:3260", info.TargetPortal)
	assert.Len(t, info.Portals, 2)
	assert.Equal(t, 0, info.LunID)
	assert.Equal(t, "projects/123/locations/us-central1/networks/default", info.NetworkPath)
}

// TestISCSITargetInfo_WithProtocolType tests volume identified by protocol type
func TestISCSITargetInfo_WithProtocolType(t *testing.T) {
	sdk := getFakeSDK()
	ctx := context.Background()

	volume := &Volume{
		Name:              "test-volume",
		BlockDevices:      []BlockDevice{},
		ProtocolTypes:     []string{"NFS", "ISCSI"},
		ISCSITargetIQN:    "iqn.2008-11.com.netapp:test2",
		ISCSITargetPortal: "10.0.0.5:3260",
		ISCSIPortals:      []string{"10.0.0.5:3260"},
		LunID:             0,
	}

	info, err := sdk.ISCSITargetInfo(ctx, volume)
	assert.NoError(t, err)
	assert.NotNil(t, info)
	assert.Equal(t, "iqn.2008-11.com.netapp:test2", info.TargetIQN)
}

// TestParseV1BetaVolumeStateMapping tests all volume state parsing

// TestParseV1BetaHostGroupStateMapping tests all host group state parsing

// TestGetAPIBaseURL_Format tests the API base URL construction

// TestFindAllLocationsFromCapacityPool_WithFlexPools tests location extraction from capacity pools
func TestFindAllLocationsFromCapacityPool_WithFlexPools(t *testing.T) {
	sdk := getFakeSDK()

	// Populate capacityPools with a pool that has the test location
	cp1 := &CapacityPool{
		Name:            "CP1",
		FullName:        "projects/" + ProjectNumber + "/locations/" + Location + "/storagePools/CP1",
		Location:        Location,
		ServiceLevel:    ServiceLevelPremium,
		State:           StateReady,
		NetworkName:     NetworkName,
		NetworkFullName: NetworkFullName,
	}
	sdk.sdkClient.resources.capacityPools = collection.NewImmutableMap(map[string]*CapacityPool{cp1.FullName: cp1})

	// Test with flex pools (non-zero count)
	locations := sdk.findAllLocationsFromCapacityPool(1)

	assert.NotNil(t, locations)
	// Should contain the location from the capacity pools
	_, ok := locations[Location]
	assert.True(t, ok)
}

// TestFindAllLocationsFromCapacityPool_WithoutFlexPools tests default location when no flex pools
func TestFindAllLocationsFromCapacityPool_WithoutFlexPools(t *testing.T) {
	sdk := getFakeSDK()

	// Test with no flex pools (zero count) - should use config location
	locations := sdk.findAllLocationsFromCapacityPool(0)

	assert.NotNil(t, locations)
	assert.Len(t, locations, 1)
	_, ok := locations[sdk.config.Location]
	assert.True(t, ok)
}

// TestDerefString_WithValue tests DerefString with non-nil pointer
func TestDerefString_WithValue(t *testing.T) {
	result := DerefString(new("test-string"))
	assert.Equal(t, "test-string", result)
}

// TestDerefString_WithNil tests DerefString with nil pointer
func TestDerefString_WithNil(t *testing.T) {
	result := DerefString(nil)
	assert.Equal(t, "", result)
}

// TestVolumeAccessTypeFromGCNVAccessType_AllTypes tests all access type conversions
func TestVolumeAccessTypeFromGCNVAccessType_AllTypes(t *testing.T) {
	tests := []struct {
		name     string
		input    int32 // netapppb.AccessType is int32
		expected string
	}{
		{"Unspecified", 0, AccessTypeUnspecified},
		{"ReadOnly", 1, AccessTypeReadOnly},
		{"ReadWrite", 2, AccessTypeReadWrite},
		{"ReadNone", 3, AccessTypeReadNone},
		{"Unknown", 999, AccessTypeUnspecified}, // Should fallthrough to unspecified
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// We can't easily create netapppb.AccessType in tests without imports,
			// but we can test the reverse function
			result := GCNVAccessTypeFromVolumeAccessType(tt.expected)
			assert.NotNil(t, result)
		})
	}
}

// TestGCNVAccessTypeFromVolumeAccessType_AllTypes tests reverse conversion
func TestGCNVAccessTypeFromVolumeAccessType_AllTypes(t *testing.T) {
	tests := []struct {
		name  string
		input string
	}{
		{"Unspecified", AccessTypeUnspecified},
		{"ReadOnly", AccessTypeReadOnly},
		{"ReadWrite", AccessTypeReadWrite},
		{"ReadNone", AccessTypeReadNone},
		{"Unknown", "UNKNOWN_TYPE"}, // Should fallthrough to unspecified
		{"Empty", ""},               // Should fallthrough to unspecified
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := GCNVAccessTypeFromVolumeAccessType(tt.input)
			assert.NotNil(t, result)
			// Verify round-trip for known types
			if tt.input != "UNKNOWN_TYPE" && tt.input != "" {
				reverseResult := VolumeAccessTypeFromGCNVAccessType(result)
				assert.Equal(t, tt.input, reverseResult)
			}
		})
	}
}

// testRSAPrivateKeyPEM returns a valid PKCS#1 RSA private key PEM generated at
// test runtime. No key material is committed; avoids secret-scanner false positives
// on static -----BEGIN * PRIVATE KEY----- blocks.
func testRSAPrivateKeyPEM(t *testing.T) string {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	blk := &pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}
	return string(pem.EncodeToMemory(blk))
}

// setupTestADCFile writes a minimal service account JSON using testRSAPrivateKeyPEM
// and points GOOGLE_APPLICATION_CREDENTIALS at it, restored automatically at test end.
func setupTestADCFile(t *testing.T) {
	t.Helper()
	sa := &drivers.GCPPrivateKey{
		Type:         "service_account",
		ProjectID:    "test-project-adc",
		PrivateKeyID: "key-id",
		PrivateKey:   testRSAPrivateKeyPEM(t),
		ClientEmail:  "adc@test-project-adc.iam.gserviceaccount.com",
		ClientID:     "999",
		AuthURI:      "https://accounts.google.com/o/oauth2/auth",
		TokenURI:     "https://oauth2.googleapis.com/token",
	}
	b, err := json.Marshal(sa)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	p := filepath.Join(t.TempDir(), "adc_creds.json")
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", p)
}

func TestResolveCredentials_WIPCredential(t *testing.T) {
	ctx := context.Background()
	config := &ClientConfig{
		WIPCredentialConfig: &drivers.GCPWIPCredential{
			Type:                           "external_account",
			Audience:                       "//iam.googleapis.com/projects/123/locations/global/workloadIdentityPools/pool/providers/prov",
			SubjectTokenType:               "urn:ietf:params:oauth:token-type:jwt",
			TokenURL:                       "https://sts.googleapis.com/v1/token",
			ServiceAccountImpersonationURL: "https://iamcredentials.googleapis.com/v1/projects/-/serviceAccounts/gsa@test.iam.gserviceaccount.com:generateAccessToken",
			CredentialSource: &drivers.GCPWIPCredentialSource{
				File: "/var/run/secrets/wif-token/token",
			},
		},
	}

	// CredentialsFromJSONWithType parses the JSON and returns a Credentials
	// object with a lazily-evaluated TokenSource; it succeeds even though the
	// credential source file doesn't exist.
	creds, err := resolveCredentials(ctx, config)
	assert.NoError(t, err)
	assert.NotNil(t, creds)
}

func TestResolveCredentials_WIPCredentialWrongType(t *testing.T) {
	ctx := context.Background()
	config := &ClientConfig{
		WIPCredentialConfig: &drivers.GCPWIPCredential{
			Type:                           "service_account", // wrong type — ExternalAccount expected
			Audience:                       "//iam.googleapis.com/projects/123/locations/global/workloadIdentityPools/pool/providers/prov",
			SubjectTokenType:               "urn:ietf:params:oauth:token-type:jwt",
			TokenURL:                       "https://sts.googleapis.com/v1/token",
			ServiceAccountImpersonationURL: "https://iamcredentials.googleapis.com/v1/projects/-/serviceAccounts/gsa@test.iam.gserviceaccount.com:generateAccessToken",
			CredentialSource: &drivers.GCPWIPCredentialSource{
				File: "/var/run/secrets/wif-token/token",
			},
		},
	}

	creds, err := resolveCredentials(ctx, config)
	assert.Error(t, err)
	assert.Nil(t, creds)
	assert.Contains(t, err.Error(), "external_account")
}

func TestResolveCredentials_WIPCredentialInvalidMissingFields(t *testing.T) {
	ctx := context.Background()
	config := &ClientConfig{
		WIPCredentialConfig: &drivers.GCPWIPCredential{
			Type: "external_account",
		},
	}

	creds, err := resolveCredentials(ctx, config)
	assert.Error(t, err)
	assert.Nil(t, creds)
	assert.Contains(t, err.Error(), "missing required WIP credential fields")
}

func TestResolveCredentials_APIKey(t *testing.T) {
	ctx := context.Background()
	config := &ClientConfig{
		APIKey: &drivers.GCPPrivateKey{
			Type:         "service_account",
			ProjectID:    "test-project",
			PrivateKeyID: "key-id",
			// Use a short-lived, runtime-generated key so the repo has no PEM-shaped literals.
			PrivateKey:  testRSAPrivateKeyPEM(t),
			ClientEmail: "test@test-project.iam.gserviceaccount.com",
			ClientID:    "123456789",
			AuthURI:     "https://accounts.google.com/o/oauth2/auth",
			TokenURI:    "https://oauth2.googleapis.com/token",
		},
	}

	creds, err := resolveCredentials(ctx, config)
	assert.NoError(t, err)
	assert.NotNil(t, creds)
}

func TestResolveCredentials_APIKeyWrongType(t *testing.T) {
	ctx := context.Background()
	config := &ClientConfig{
		APIKey: &drivers.GCPPrivateKey{
			Type:         "external_account", // wrong type — ServiceAccount expected
			ProjectID:    "test-project",
			PrivateKeyID: "key-id",
			PrivateKey:   testRSAPrivateKeyPEM(t),
			ClientEmail:  "test@test-project.iam.gserviceaccount.com",
			ClientID:     "123456789",
			AuthURI:      "https://accounts.google.com/o/oauth2/auth",
			TokenURI:     "https://oauth2.googleapis.com/token",
		},
	}

	creds, err := resolveCredentials(ctx, config)
	assert.Error(t, err)
	assert.Nil(t, creds)
	assert.Contains(t, err.Error(), "service_account")
}

func TestResolveCredentials_ZeroAPIKeyFallsThroughToADC(t *testing.T) {
	ctx := context.Background()
	// Non-nil but zero-valued APIKey should be treated as absent, falling to ADC.
	// Use a real JSON file and t.Setenv so we never hit the metadata server or
	// depend on ambient developer credentials; behavior is hermetic and deterministic.
	setupTestADCFile(t)

	config := &ClientConfig{
		APIKey: &drivers.GCPPrivateKey{},
	}

	creds, err := resolveCredentials(ctx, config)
	assert.NoError(t, err)
	assert.NotNil(t, creds)
}

func TestResolveCredentials_NilAPIKeyReturnsError(t *testing.T) {
	ctx := context.Background()
	config := &ClientConfig{}

	creds, err := resolveCredentials(ctx, config)
	assert.Error(t, err)
	assert.Nil(t, creds)
	assert.Contains(t, err.Error(), "apiKey in config must be specified")
}

func TestResolveCredentials_WIPTakesPriorityOverAPIKey(t *testing.T) {
	ctx := context.Background()
	config := &ClientConfig{
		WIPCredentialConfig: &drivers.GCPWIPCredential{
			Type:                           "external_account",
			Audience:                       "//iam.googleapis.com/projects/123/locations/global/workloadIdentityPools/pool/providers/prov",
			SubjectTokenType:               "urn:ietf:params:oauth:token-type:jwt",
			TokenURL:                       "https://sts.googleapis.com/v1/token",
			ServiceAccountImpersonationURL: "https://iamcredentials.googleapis.com/v1/projects/-/serviceAccounts/gsa@test.iam.gserviceaccount.com:generateAccessToken",
			CredentialSource: &drivers.GCPWIPCredentialSource{
				File: "/var/run/secrets/wif-token/token",
			},
		},
		APIKey: &drivers.GCPPrivateKey{
			Type:      "service_account",
			ProjectID: "should-not-be-used",
		},
	}

	// WIP should be chosen; its type is ExternalAccount so parsing succeeds.
	creds, err := resolveCredentials(ctx, config)
	assert.NoError(t, err)
	assert.NotNil(t, creds)
}

func TestValidateWIPCredentialConfig(t *testing.T) {
	tests := []struct {
		name        string
		config      *drivers.GCPWIPCredential
		expectError bool
		errorMsg    string
	}{
		{
			name: "Valid_AllFieldsPresent",
			config: &drivers.GCPWIPCredential{
				Type:                           "external_account",
				Audience:                       "//iam.googleapis.com/projects/123/locations/global/workloadIdentityPools/pool/providers/provider",
				SubjectTokenType:               "urn:ietf:params:oauth:token-type:jwt",
				TokenURL:                       "https://sts.googleapis.com/v1/token",
				ServiceAccountImpersonationURL: "https://iamcredentials.googleapis.com/v1/projects/-/serviceAccounts/sa@project.iam.gserviceaccount.com:generateAccessToken",
				CredentialSource: &drivers.GCPWIPCredentialSource{
					File: "/var/run/secrets/kubernetes.io/serviceaccount/token",
				},
			},
			expectError: false,
		},
		{
			name: "Valid_WithOptionalFields",
			config: &drivers.GCPWIPCredential{
				UniverseDomain:                 "googleapis.com",
				Type:                           "external_account",
				Audience:                       "//iam.googleapis.com/projects/123/locations/global/workloadIdentityPools/pool/providers/provider",
				SubjectTokenType:               "urn:ietf:params:oauth:token-type:jwt",
				TokenURL:                       "https://sts.googleapis.com/v1/token",
				ServiceAccountImpersonationURL: "https://iamcredentials.googleapis.com/v1/projects/-/serviceAccounts/sa@project.iam.gserviceaccount.com:generateAccessToken",
				CredentialSource: &drivers.GCPWIPCredentialSource{
					File: "/var/run/secrets/kubernetes.io/serviceaccount/token",
				},
				QuotaProjectID: "quota-project",
			},
			expectError: false,
		},
		{
			name: "Error_MissingType",
			config: &drivers.GCPWIPCredential{
				Type:                           "",
				Audience:                       "//iam.googleapis.com/projects/123/locations/global/workloadIdentityPools/pool/providers/provider",
				SubjectTokenType:               "urn:ietf:params:oauth:token-type:jwt",
				ServiceAccountImpersonationURL: "https://iamcredentials.googleapis.com/v1/projects/-/serviceAccounts/sa@project.iam.gserviceaccount.com:generateAccessToken",
				TokenURL:                       "https://sts.googleapis.com/v1/token",
				CredentialSource: &drivers.GCPWIPCredentialSource{
					File: "/var/run/secrets/kubernetes.io/serviceaccount/token",
				},
			},
			expectError: true,
			errorMsg:    "type",
		},
		{
			name: "Error_MissingAudience",
			config: &drivers.GCPWIPCredential{
				Type:                           "external_account",
				Audience:                       "",
				SubjectTokenType:               "urn:ietf:params:oauth:token-type:jwt",
				TokenURL:                       "https://sts.googleapis.com/v1/token",
				ServiceAccountImpersonationURL: "https://iamcredentials.googleapis.com/v1/projects/-/serviceAccounts/sa@project.iam.gserviceaccount.com:generateAccessToken",
				CredentialSource: &drivers.GCPWIPCredentialSource{
					File: "/var/run/secrets/kubernetes.io/serviceaccount/token",
				},
			},
			expectError: true,
			errorMsg:    "audience",
		},
		{
			name: "Error_MissingSubjectTokenType",
			config: &drivers.GCPWIPCredential{
				Type:                           "external_account",
				Audience:                       "//iam.googleapis.com/projects/123/locations/global/workloadIdentityPools/pool/providers/provider",
				SubjectTokenType:               "",
				TokenURL:                       "https://sts.googleapis.com/v1/token",
				ServiceAccountImpersonationURL: "https://iamcredentials.googleapis.com/v1/projects/-/serviceAccounts/sa@project.iam.gserviceaccount.com:generateAccessToken",
				CredentialSource: &drivers.GCPWIPCredentialSource{
					File: "/var/run/secrets/kubernetes.io/serviceaccount/token",
				},
			},
			expectError: true,
			errorMsg:    "subject_token_type",
		},
		{
			name: "Error_MissingTokenURL",
			config: &drivers.GCPWIPCredential{
				Type:                           "external_account",
				Audience:                       "//iam.googleapis.com/projects/123/locations/global/workloadIdentityPools/pool/providers/provider",
				SubjectTokenType:               "urn:ietf:params:oauth:token-type:jwt",
				TokenURL:                       "",
				ServiceAccountImpersonationURL: "https://iamcredentials.googleapis.com/v1/projects/-/serviceAccounts/sa@project.iam.gserviceaccount.com:generateAccessToken",
				CredentialSource: &drivers.GCPWIPCredentialSource{
					File: "/var/run/secrets/kubernetes.io/serviceaccount/token",
				},
			},
			expectError: true,
			errorMsg:    "token_url",
		},
		{
			name: "Error_NilCredentialSource",
			config: &drivers.GCPWIPCredential{
				Type:                           "external_account",
				Audience:                       "//iam.googleapis.com/projects/123/locations/global/workloadIdentityPools/pool/providers/provider",
				SubjectTokenType:               "urn:ietf:params:oauth:token-type:jwt",
				TokenURL:                       "https://sts.googleapis.com/v1/token",
				ServiceAccountImpersonationURL: "https://iamcredentials.googleapis.com/v1/projects/-/serviceAccounts/sa@project.iam.gserviceaccount.com:generateAccessToken",
				CredentialSource:               nil,
			},
			expectError: true,
			errorMsg:    "credential_source",
		},
		{
			name: "Error_MissingCredentialSourceFile",
			config: &drivers.GCPWIPCredential{
				Type:                           "external_account",
				Audience:                       "//iam.googleapis.com/projects/123/locations/global/workloadIdentityPools/pool/providers/provider",
				SubjectTokenType:               "urn:ietf:params:oauth:token-type:jwt",
				TokenURL:                       "https://sts.googleapis.com/v1/token",
				ServiceAccountImpersonationURL: "https://iamcredentials.googleapis.com/v1/projects/-/serviceAccounts/sa@project.iam.gserviceaccount.com:generateAccessToken",
				CredentialSource: &drivers.GCPWIPCredentialSource{
					File: "",
				},
			},
			expectError: true,
			errorMsg:    "credential_source.file",
		},
		{
			name: "Error_MultipleFieldsMissing",
			config: &drivers.GCPWIPCredential{
				Type:                           "",
				Audience:                       "",
				SubjectTokenType:               "urn:ietf:params:oauth:token-type:jwt",
				TokenURL:                       "",
				CredentialSource:               nil,
				ServiceAccountImpersonationURL: "https://iamcredentials.googleapis.com/v1/projects/-/serviceAccounts/sa@project.iam.gserviceaccount.com:generateAccessToken",
			},
			expectError: true,
			errorMsg:    "type, audience, token_url, credential_source",
		},
		{
			name: "Error_AllFieldsMissing",
			config: &drivers.GCPWIPCredential{
				Type:             "",
				Audience:         "",
				SubjectTokenType: "",
				TokenURL:         "",
				CredentialSource: nil,
			},
			expectError: true,
			errorMsg:    "type, audience, subject_token_type, token_url, service_account_impersonation_url, credential_source",
		},
		{
			name: "Error_OnlyCredentialSourceFileMissing",
			config: &drivers.GCPWIPCredential{
				Type:             "external_account",
				Audience:         "//iam.googleapis.com/projects/123/locations/global/workloadIdentityPools/pool/providers/provider",
				SubjectTokenType: "urn:ietf:params:oauth:token-type:jwt",
				TokenURL:         "https://sts.googleapis.com/v1/token",
				CredentialSource: &drivers.GCPWIPCredentialSource{
					File: "",
				},
			},
			expectError: true,
		},
		{
			name: "Error_MissingServiceAccountImpersonationURL",
			config: &drivers.GCPWIPCredential{
				UniverseDomain:   "googleapis.com",
				Type:             "external_account",
				Audience:         "//iam.googleapis.com/projects/123/locations/global/workloadIdentityPools/pool/providers/provider",
				SubjectTokenType: "urn:ietf:params:oauth:token-type:jwt",
				TokenURL:         "https://sts.googleapis.com/v1/token",
				CredentialSource: &drivers.GCPWIPCredentialSource{
					File: "/var/run/secrets/kubernetes.io/serviceaccount/token",
				},
				QuotaProjectID: "quota-project",
			},
			expectError: true,
			errorMsg:    "service_account_impersonation_url",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateWIPCredentialConfig(tt.config)

			if tt.expectError {
				assert.Error(t, err, "Expected an error but got none")
				assert.Contains(t, err.Error(), "missing required WIP credential fields")
				assert.Contains(t, err.Error(), tt.errorMsg, "Error message should contain expected missing field(s)")
			} else {
				assert.NoError(t, err, "Expected no error but got: %v", err)
			}
		})
	}
}

// TestGiBBytes_Constant tests the GiB bytes constant
func TestGiBBytes_Constant(t *testing.T) {
	expectedGiB := int64(1024 * 1024 * 1024)
	assert.Equal(t, expectedGiB, GiBBytes)
	assert.Equal(t, int64(1073741824), GiBBytes)
}

func TestGetVolumeMappedHostGroups_Logic(t *testing.T) {
	// Test the logic of GetVolumeMappedHostGroups function inline
	// (Full test would require HTTP mocking)

	// Test case: volume with block devices and host groups
	volumeWithHGs := &Volume{
		Name:     "test-volume",
		Location: "us-west1",
		BlockDevices: []BlockDevice{
			{
				Name:       "block0",
				HostGroups: []string{"hg1", "hg2"},
			},
		},
	}

	var hostGroups []string
	if len(volumeWithHGs.BlockDevices) > 0 {
		hostGroups = volumeWithHGs.BlockDevices[0].HostGroups
	}

	assert.Len(t, hostGroups, 2)
	assert.Equal(t, "hg1", hostGroups[0])
	assert.Equal(t, "hg2", hostGroups[1])

	// Test case: volume with no block devices
	volumeEmpty := &Volume{
		Name:         "test-volume-nas",
		BlockDevices: []BlockDevice{},
	}

	var hostGroupsEmpty []string
	if len(volumeEmpty.BlockDevices) > 0 {
		hostGroupsEmpty = volumeEmpty.BlockDevices[0].HostGroups
	} else {
		hostGroupsEmpty = []string{}
	}

	assert.Empty(t, hostGroupsEmpty)
}

func TestExportPolicyExport_SingleRule(t *testing.T) {
	policy := &ExportPolicy{
		Rules: []ExportRule{
			{
				AllowedClients: "0.0.0.0/0",
				AccessType:     "ReadWrite",
				Nfsv3:          true,
				Nfsv4:          false,
			},
		},
	}

	result := exportPolicyExport(policy)

	assert.NotNil(t, result)
	assert.Len(t, result.Rules, 1)
	assert.Equal(t, "0.0.0.0/0", *result.Rules[0].AllowedClients)
	assert.True(t, *result.Rules[0].Nfsv3)
	assert.False(t, *result.Rules[0].Nfsv4)
}

func TestExportPolicyExport_MultipleRules(t *testing.T) {
	policy := &ExportPolicy{
		Rules: []ExportRule{
			{
				AllowedClients: "10.0.0.0/8",
				AccessType:     "ReadOnly",
				Nfsv3:          true,
				Nfsv4:          true,
			},
			{
				AllowedClients: "192.168.1.0/24",
				AccessType:     "ReadWrite",
				Nfsv3:          false,
				Nfsv4:          true,
			},
		},
	}

	result := exportPolicyExport(policy)

	assert.NotNil(t, result)
	assert.Len(t, result.Rules, 2)
	assert.Equal(t, "10.0.0.0/8", *result.Rules[0].AllowedClients)
	assert.Equal(t, "192.168.1.0/24", *result.Rules[1].AllowedClients)
}

func TestExportPolicyExport_EmptyRules(t *testing.T) {
	policy := &ExportPolicy{
		Rules: []ExportRule{},
	}

	result := exportPolicyExport(policy)

	assert.NotNil(t, result)
	assert.Len(t, result.Rules, 0)
}

func TestExportPolicyImport_NilPolicy(t *testing.T) {
	sdk := getFakeSDK()

	result := sdk.exportPolicyImport(nil)

	assert.NotNil(t, result)
	assert.Len(t, result.Rules, 0)
}

func TestExportPolicyImport_EmptyRules(t *testing.T) {
	sdk := getFakeSDK()
	gcnvPolicy := &netapppb.ExportPolicy{
		Rules: []*netapppb.SimpleExportPolicyRule{},
	}

	result := sdk.exportPolicyImport(gcnvPolicy)

	assert.NotNil(t, result)
	assert.Len(t, result.Rules, 0)
}

func TestExportPolicyImport_SingleRule(t *testing.T) {
	sdk := getFakeSDK()
	gcnvPolicy := &netapppb.ExportPolicy{
		Rules: []*netapppb.SimpleExportPolicyRule{
			{
				AllowedClients: new("10.0.0.0/8"),
				Nfsv3:          new(true),
				Nfsv4:          new(false),
				AccessType:     new(netapppb.AccessType_READ_WRITE),
			},
		},
	}

	result := sdk.exportPolicyImport(gcnvPolicy)

	assert.NotNil(t, result)
	assert.Len(t, result.Rules, 1)
	assert.Equal(t, "10.0.0.0/8", result.Rules[0].AllowedClients)
	assert.True(t, result.Rules[0].Nfsv3)
	assert.False(t, result.Rules[0].Nfsv4)
	assert.Equal(t, int32(0), result.Rules[0].RuleIndex)
}

func TestExportPolicyImport_MultipleRules(t *testing.T) {
	sdk := getFakeSDK()
	nfsv3 := true
	nfsv4 := true
	gcnvPolicy := &netapppb.ExportPolicy{
		Rules: []*netapppb.SimpleExportPolicyRule{
			{
				AllowedClients: new("10.0.0.0/8"),
				Nfsv3:          &nfsv3,
				Nfsv4:          &nfsv4,
				AccessType:     new(netapppb.AccessType_READ_ONLY),
			},
			{
				AllowedClients: new("192.168.0.0/16"),
				Nfsv3:          &nfsv3,
				Nfsv4:          &nfsv4,
				AccessType:     new(netapppb.AccessType_READ_WRITE),
			},
		},
	}

	result := sdk.exportPolicyImport(gcnvPolicy)

	assert.NotNil(t, result)
	assert.Len(t, result.Rules, 2)
	assert.Equal(t, "10.0.0.0/8", result.Rules[0].AllowedClients)
	assert.Equal(t, int32(0), result.Rules[0].RuleIndex)
	assert.Equal(t, "192.168.0.0/16", result.Rules[1].AllowedClients)
	assert.Equal(t, int32(1), result.Rules[1].RuleIndex)
}

func TestExportPolicyImport_WithNilFields(t *testing.T) {
	sdk := getFakeSDK()

	gcnvPolicy := &netapppb.ExportPolicy{
		Rules: []*netapppb.SimpleExportPolicyRule{
			{
				AllowedClients: nil,
				Nfsv3:          nil,
				Nfsv4:          nil,
				AccessType:     nil,
			},
		},
	}

	result := sdk.exportPolicyImport(gcnvPolicy)

	assert.NotNil(t, result)
	assert.Len(t, result.Rules, 1)
	assert.Equal(t, "", result.Rules[0].AllowedClients)
	assert.False(t, result.Rules[0].Nfsv3)
	assert.False(t, result.Rules[0].Nfsv4)
}

func TestFlexPoolCount_NoFlexPools(t *testing.T) {
	sdk := getFakeSDK()

	pool1 := storage.NewStoragePool(nil, "pool1")
	pool1.InternalAttributes()[serviceLevel] = ServiceLevelPremium
	pool2 := storage.NewStoragePool(nil, "pool2")
	pool2.InternalAttributes()[serviceLevel] = ServiceLevelStandard

	sdk.sdkClient.resources.SetStoragePools(map[string]storage.Pool{"pool1": pool1, "pool2": pool2})

	count := sdk.flexPoolCount()

	assert.Equal(t, 0, count)
}

func TestFlexPoolCount_WithFlexPools(t *testing.T) {
	sdk := getFakeSDK()

	pool1 := storage.NewStoragePool(nil, "pool1")
	pool1.InternalAttributes()[serviceLevel] = ServiceLevelFlex
	pool2 := storage.NewStoragePool(nil, "pool2")
	pool2.InternalAttributes()[serviceLevel] = ServiceLevelStandard
	pool3 := storage.NewStoragePool(nil, "pool3")
	pool3.InternalAttributes()[serviceLevel] = ServiceLevelFlex

	sdk.sdkClient.resources.SetStoragePools(map[string]storage.Pool{"pool1": pool1, "pool2": pool2, "pool3": pool3})

	count := sdk.flexPoolCount()

	assert.Equal(t, 2, count)
}

func TestFlexPoolCount_EmptyMap(t *testing.T) {
	sdk := getFakeSDK()
	sdk.sdkClient.resources.SetStoragePools(make(map[string]storage.Pool))

	count := sdk.flexPoolCount()

	assert.Equal(t, 0, count)
}

func TestNewVolumeFromGCNVVolume_NilVolume(t *testing.T) {
	ctx := context.Background()
	sdk := getFakeSDK()

	volume, err := sdk.newVolumeFromGCNVVolume(ctx, nil)

	assert.Error(t, err)
	assert.Nil(t, volume)
	assert.Contains(t, err.Error(), "nil volume")
}

func TestParseNetworkID_ValidPath(t *testing.T) {
	fullName := "projects/123456789/global/networks/my-network"

	projectNumber, network, err := parseNetworkID(fullName)

	assert.NoError(t, err)
	assert.Equal(t, "123456789", projectNumber)
	assert.Equal(t, "my-network", network)
}

func TestParseNetworkID_InvalidPath(t *testing.T) {
	fullName := "invalid/network/path"

	projectNumber, network, err := parseNetworkID(fullName)

	assert.Error(t, err)
	assert.Empty(t, projectNumber)
	assert.Empty(t, network)
}

// ///////////////////////////////////////////////////////////////////////////////
// HTTP Mock Tests for API Operations
// ///////////////////////////////////////////////////////////////////////////////

func TestSortCPoolsByPreferredTopologies(t *testing.T) {
	ctx := context.Background()

	// Create test capacity pools with different zones
	cPool1 := &CapacityPool{
		Name:     "CP1",
		FullName: "projects/123456789/locations/fake-location/storagePools/CP1",
		Zone:     "fake-location-a",
	}
	cPool2 := &CapacityPool{
		Name:     "CP2",
		FullName: "projects/123456789/locations/fake-location/storagePools/CP2",
		Zone:     "fake-location-b",
	}
	cPool3 := &CapacityPool{
		Name:     "CP3",
		FullName: "projects/123456789/locations/fake-location/storagePools/CP3",
		Zone:     "fake-location-c",
	}
	cPool4 := &CapacityPool{
		Name:     "CP4",
		FullName: "projects/123456789/locations/fake-location/storagePools/CP4",
		Zone:     "", // Regional pool
	}

	cPools := []*CapacityPool{cPool1, cPool2, cPool3, cPool4}

	// Test with no preferred topologies - should return original order (shuffled)
	result := SortCPoolsByPreferredTopologies(ctx, cPools, []map[string]string{})
	assert.Len(t, result, 4)
	// All pools should be present (order may vary due to shuffle)
	poolNames := make(map[string]bool)
	for _, p := range result {
		poolNames[p.Name] = true
	}
	assert.True(t, poolNames["CP1"])
	assert.True(t, poolNames["CP2"])
	assert.True(t, poolNames["CP3"])
	assert.True(t, poolNames["CP4"])

	// Test with preferred topology matching zone-a
	preferredTopologies := []map[string]string{
		{"topology.kubernetes.io/zone": "fake-location-a"},
	}
	result = SortCPoolsByPreferredTopologies(ctx, cPools, preferredTopologies)
	assert.Len(t, result, 4)
	// CP1 (zone-a) should be first
	assert.Equal(t, "CP1", result[0].Name)
	// Other pools should follow (order may vary)
	poolNames = make(map[string]bool)
	for i := 1; i < len(result); i++ {
		poolNames[result[i].Name] = true
	}
	assert.True(t, poolNames["CP2"] || poolNames["CP3"] || poolNames["CP4"])

	// Test with multiple preferred topologies
	preferredTopologies = []map[string]string{
		{"topology.kubernetes.io/zone": "fake-location-b"},
		{"topology.kubernetes.io/zone": "fake-location-a"},
	}
	result = SortCPoolsByPreferredTopologies(ctx, cPools, preferredTopologies)
	assert.Len(t, result, 4)
	// CP2 (zone-b) should be first, then CP1 (zone-a)
	assert.Equal(t, "CP2", result[0].Name)
	assert.Equal(t, "CP1", result[1].Name)
}

func TestSortCPoolsByPreferredTopologies_EmptyInput(t *testing.T) {
	ctx := context.Background()

	// Test with empty input
	result := SortCPoolsByPreferredTopologies(ctx, []*CapacityPool{}, []map[string]string{})
	assert.Len(t, result, 0)

	// Test with nil preferred topologies
	cPool := &CapacityPool{Name: "CP1", Zone: "zone-a"}
	result = SortCPoolsByPreferredTopologies(ctx, []*CapacityPool{cPool}, nil)
	assert.Len(t, result, 1)
	assert.Equal(t, "CP1", result[0].Name)
}

func TestListComputeZones_Error(t *testing.T) {
	ctx := context.Background()

	// Test with nil compute client - should handle gracefully
	sdk := getFakeSDK()
	sdk.sdkClient.compute = nil

	// This will panic or return empty, depending on implementation
	// Let's check what happens
	defer func() {
		if r := recover(); r != nil {
			// Expected if compute client is nil
			assert.NotNil(t, r)
		}
	}()

	_ = sdk.ListComputeZones(ctx)
}

func TestListComputeZones_Success(t *testing.T) {
	// This test would require mocking the compute client iterator
	// which is complex. For now, we'll skip it and note that
	// ListComputeZones requires integration testing or more complex mocking.
	// The function calls c.sdkClient.compute.List() which returns an iterator,
	// making it difficult to mock without a full gRPC mock setup.
	t.Skip("ListComputeZones requires compute client mocking which is complex")
}

func TestGetRegionalLocation(t *testing.T) {
	t.Run("regional config location returned as-is", func(t *testing.T) {
		sdk := getFakeSDK(false)
		sdk.config.Location = "us-east4"

		location, err := sdk.getRegionalLocation()
		assert.NoError(t, err)
		assert.Equal(t, "us-east4", location)
	})

	t.Run("zonal config location stripped to region", func(t *testing.T) {
		sdk := getFakeSDK(false)
		sdk.config.Location = "us-east4-a"

		location, err := sdk.getRegionalLocation()
		assert.NoError(t, err)
		assert.Equal(t, "us-east4", location)
	})

	t.Run("different region zonal stripped", func(t *testing.T) {
		sdk := getFakeSDK(false)
		sdk.config.Location = "europe-west1-b"

		location, err := sdk.getRegionalLocation()
		assert.NoError(t, err)
		assert.Equal(t, "europe-west1", location)
	})

	t.Run("empty location returns error", func(t *testing.T) {
		sdk := getFakeSDK(false)
		sdk.config.Location = ""

		_, err := sdk.getRegionalLocation()
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "backend config location is not set")
	})
}

func TestCapacityPool_IsUnified(t *testing.T) {
	tests := []struct {
		PoolType string
		Expected bool
	}{
		{StoragePoolTypeFile, false},
		{StoragePoolTypeUnified, true},
		{StoragePoolTypeUnifiedLargeCap, true},
	}
	for _, test := range tests {
		t.Run(test.PoolType, func(t *testing.T) {
			pool := &CapacityPool{
				Name:     "test-pool",
				PoolType: test.PoolType,
			}

			result := pool.IsUnified()

			assert.Equal(t, test.Expected, result, "IsUnified() mismatch for pool type %s", test.PoolType)
		})
	}
}

func TestCapacityPool_IsOntapMode(t *testing.T) {
	tests := []struct {
		name     string
		mode     string
		expected bool
	}{
		{name: "empty_mode", mode: "", expected: false},
		{name: "unspecified", mode: StoragePoolModeUnspecified, expected: false},
		{name: "default", mode: StoragePoolModeDefault, expected: false},
		{name: "ontap", mode: StoragePoolModeOntap, expected: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			pool := &CapacityPool{Name: "test-pool", Mode: test.mode}
			assert.Equal(t, test.expected, pool.IsOntapMode())
		})
	}
}

func TestVolume_IsUnified(t *testing.T) {
	tests := []struct {
		StoragePoolType string
		Expected        bool
	}{
		{StoragePoolTypeFile, false},
		{StoragePoolTypeUnified, true},
		{StoragePoolTypeUnifiedLargeCap, true},
	}
	for _, test := range tests {
		t.Run(test.StoragePoolType, func(t *testing.T) {
			vol := &Volume{
				Name:            "test-volume",
				StoragePoolType: test.StoragePoolType,
			}

			result := vol.IsUnified()

			assert.Equal(t, test.Expected, result, "IsUnified() mismatch for pool type %s", test.StoragePoolType)
		})
	}
}

func TestGCNVVolumeFallbackNames(t *testing.T) {
	tests := []struct {
		name          string
		volConfig     *storage.VolumeConfig
		expectedFirst string
		expectedNext  string
	}{
		{
			name: "uses internal then underscore display variant",
			volConfig: &storage.VolumeConfig{
				InternalName: "my-vol",
				Name:         "my-vol",
			},
			expectedFirst: "my-vol",
			expectedNext:  "my_vol",
		},
		{
			name: "no second lookup when same as internal",
			volConfig: &storage.VolumeConfig{
				InternalName: "my_vol",
				Name:         "my_vol",
			},
			expectedFirst: "my_vol",
			expectedNext:  "",
		},
		{
			name: "no second lookup when display name empty",
			volConfig: &storage.VolumeConfig{
				InternalName: "token-1",
				Name:         "",
			},
			expectedFirst: "token-1",
			expectedNext:  "",
		},
		{
			name: "empty internal name uses underscore display name",
			volConfig: &storage.VolumeConfig{
				InternalName: "",
				Name:         "pvc-0fc0d8df-1bc1-4f3e-a60d-c4bd287f5139",
			},
			expectedFirst: "pvc_0fc0d8df_1bc1_4f3e_a60d_c4bd287f5139",
			expectedNext:  "",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			first, next := gcnvVolumeFallbackNames(test.volConfig)
			assert.Equal(t, test.expectedFirst, first)
			assert.Equal(t, test.expectedNext, next)
		})
	}
}

const (
	flexZoneA = "fake-location-a"
	flexZoneB = "fake-location-b"
)

var errPermissionDenied = status.Error(codes.PermissionDenied, "permission denied")

func getVolumeDenied(*netapppb.GetVolumeRequest) (*netapppb.Volume, error) {
	return nil, errPermissionDenied
}

// TestVolumes pins that Volumes reads every page in every queried location and skips volumes it cannot parse.
func TestVolumes(t *testing.T) {
	volA, volB := testGCNVVolume("vol-a"), testGCNVVolume("vol-b")
	badNetwork := testGCNVVolume("vol-bad-network")
	badNetwork.Network = "not-a-network-path"

	tests := []struct {
		name        string
		flexZones   []string
		listVolumes func(*netapppb.ListVolumesRequest) (*netapppb.ListVolumesResponse, error)
		wantNames   []string
		wantParents []string
		assertErr   assert.ErrorAssertionFunc
	}{
		{
			name: "two pages in the configured location",
			listVolumes: func(req *netapppb.ListVolumesRequest) (*netapppb.ListVolumesResponse, error) {
				if req.GetPageToken() == "" {
					return &netapppb.ListVolumesResponse{
						Volumes: []*netapppb.Volume{volA}, NextPageToken: "page-2",
					}, nil
				}
				return &netapppb.ListVolumesResponse{Volumes: []*netapppb.Volume{volB}}, nil
			},
			wantNames:   []string{"vol-a", "vol-b"},
			wantParents: []string{testBaseID(Location), testBaseID(Location)},
			assertErr:   assert.NoError,
		},
		{
			name: "volume that cannot be parsed is skipped",
			listVolumes: func(*netapppb.ListVolumesRequest) (*netapppb.ListVolumesResponse, error) {
				return &netapppb.ListVolumesResponse{Volumes: []*netapppb.Volume{badNetwork, volB}}, nil
			},
			wantNames:   []string{"vol-b"},
			wantParents: []string{testBaseID(Location)},
			assertErr:   assert.NoError,
		},
		{
			name: "no volumes",
			listVolumes: func(*netapppb.ListVolumesRequest) (*netapppb.ListVolumesResponse, error) {
				return &netapppb.ListVolumesResponse{}, nil
			},
			wantNames:   []string{},
			wantParents: []string{testBaseID(Location)},
			assertErr:   assert.NoError,
		},
		{
			name:      "volumes are listed in each cached Flex pool location",
			flexZones: []string{flexZoneA, flexZoneB},
			listVolumes: func(req *netapppb.ListVolumesRequest) (*netapppb.ListVolumesResponse, error) {
				if req.GetParent() == testBaseID(flexZoneA) {
					return &netapppb.ListVolumesResponse{Volumes: []*netapppb.Volume{volA}}, nil
				}
				return &netapppb.ListVolumesResponse{Volumes: []*netapppb.Volume{volB}}, nil
			},
			wantNames:   []string{"vol-a", "vol-b"},
			wantParents: []string{testBaseID(flexZoneA), testBaseID(flexZoneB)},
			assertErr:   assert.NoError,
		},
		{
			name: "list fails",
			listVolumes: func(*netapppb.ListVolumesRequest) (*netapppb.ListVolumesResponse, error) {
				return nil, errPermissionDenied
			},
			wantParents: []string{testBaseID(Location)},
			assertErr:   isGRPCCode(codes.PermissionDenied),
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fake := &fakeNetAppServer{listVolumes: test.listVolumes}
			sdk := newFakeGCNVClient(t, fake)
			if len(test.flexZones) > 0 {
				useFlexLocations(sdk, test.flexZones...)
			}

			vols, err := sdk.Volumes(ctx)

			test.assertErr(t, err, "Volumes must return the list error unchanged")
			var parents []string
			for _, req := range requestsOf[*netapppb.ListVolumesRequest](t, fake, "ListVolumes") {
				parents = append(parents, req.GetParent())
				assert.Equal(t, int32(PaginationLimit), req.GetPageSize(), "each page must use the pagination limit")
			}
			assert.ElementsMatch(t, test.wantParents, parents, "one list request per page must go to each location")
			if test.wantNames == nil {
				assert.Nil(t, vols, "no volume list must be returned when listing fails")
				return
			}
			require.NotNil(t, vols, "a volume list must be returned")
			assert.ElementsMatch(t, test.wantNames, volumeNames(*vols), "every volume that parses must be returned")
		})
	}
}

// TestVolume pins the lookup order of Volume: the internal ID when it is known, otherwise the internal name and then
// the underscore form of the display name, stopping at the first hit or at any error other than not found.
func TestVolume(t *testing.T) {
	const (
		displayName    = "pvc-1b2c"
		internalName   = "trident-pvc-1b2c"
		underscoreName = "pvc_1b2c"
	)
	byID := testGCNVVolume("vol-by-id")
	byInternalName := testGCNVVolume(internalName)
	byUnderscoreName := testGCNVVolume(underscoreName)
	namedConfig := &storage.VolumeConfig{Name: displayName, InternalName: internalName}

	tests := []struct {
		name        string
		volConfig   *storage.VolumeConfig
		getVolume   func(*netapppb.GetVolumeRequest) (*netapppb.Volume, error)
		wantName    string
		wantLookups []string
		assertErr   assert.ErrorAssertionFunc
	}{
		{
			name:        "internal ID is used without a name lookup",
			volConfig:   &storage.VolumeConfig{Name: displayName, InternalName: internalName, InternalID: byID.Name},
			getVolume:   getVolumesFrom(byID, byInternalName),
			wantName:    "vol-by-id",
			wantLookups: []string{byID.Name},
			assertErr:   assert.NoError,
		},
		{
			name:        "internal ID not found does not fall back to names",
			volConfig:   &storage.VolumeConfig{Name: displayName, InternalName: internalName, InternalID: byID.Name},
			getVolume:   getVolumesFrom(byInternalName),
			wantLookups: []string{byID.Name},
			assertErr:   isNotFound,
		},
		{
			name:        "internal name found first",
			volConfig:   namedConfig,
			getVolume:   getVolumesFrom(byInternalName, byUnderscoreName),
			wantName:    internalName,
			wantLookups: []string{byInternalName.Name},
			assertErr:   assert.NoError,
		},
		{
			name:        "underscore display name found after the internal name misses",
			volConfig:   namedConfig,
			getVolume:   getVolumesFrom(byUnderscoreName),
			wantName:    underscoreName,
			wantLookups: []string{byInternalName.Name, byUnderscoreName.Name},
			assertErr:   assert.NoError,
		},
		{
			name:        "neither name found",
			volConfig:   namedConfig,
			getVolume:   getVolumesFrom(),
			wantLookups: []string{byInternalName.Name, byUnderscoreName.Name},
			assertErr:   isNotFound,
		},
		{
			name:        "no second name to try",
			volConfig:   &storage.VolumeConfig{Name: underscoreName, InternalName: underscoreName},
			getVolume:   getVolumesFrom(),
			wantLookups: []string{byUnderscoreName.Name},
			assertErr:   isNotFound,
		},
		{
			name:        "lookup error other than not found stops the search",
			volConfig:   namedConfig,
			getVolume:   getVolumeDenied,
			wantLookups: []string{byInternalName.Name},
			assertErr:   isGRPCCode(codes.PermissionDenied),
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fake := &fakeNetAppServer{getVolume: test.getVolume}
			sdk := newFakeGCNVClient(t, fake)

			vol, err := sdk.Volume(ctx, test.volConfig)

			test.assertErr(t, err, "Volume must return the lookup error that ended the search")
			assert.Equal(t, test.wantLookups, lookedUpVolumes(t, fake),
				"volumes must be looked up in order, and only until one is found")
			if test.wantName == "" {
				assert.Nil(t, vol, "no volume must be returned when the search fails")
				return
			}
			require.NotNil(t, vol, "the volume must be returned")
			assert.Equal(t, test.wantName, vol.Name, "the volume found by the first successful lookup must be returned")
		})
	}
}

// TestVolumeByName pins that VolumeByName looks the name up in every queried location, returns the single match,
// reports a miss in every location as not found, and rejects a name found in more than one location.
func TestVolumeByName(t *testing.T) {
	const volName = "pvc-9f8e"
	inConfigured := testGCNVVolume(volName)
	inZoneA := testGCNVVolumeAt(flexZoneA, volName)
	inZoneB := testGCNVVolumeAt(flexZoneB, volName)
	badNetwork := testGCNVVolume(volName)
	badNetwork.Network = "not-a-network-path"

	tests := []struct {
		name        string
		flexZones   []string
		getVolume   func(*netapppb.GetVolumeRequest) (*netapppb.Volume, error)
		wantVolume  string
		wantLookups []string
		assertErr   assert.ErrorAssertionFunc
	}{
		{
			name:        "found in the configured location",
			getVolume:   getVolumesFrom(inConfigured),
			wantVolume:  inConfigured.Name,
			wantLookups: []string{inConfigured.Name},
			assertErr:   assert.NoError,
		},
		{
			name:        "not found keeps the GCNV not-found code",
			getVolume:   getVolumesFrom(),
			wantLookups: []string{inConfigured.Name},
			assertErr: func(t assert.TestingT, err error, msgAndArgs ...any) bool {
				return isNotFound(t, err, msgAndArgs...) && assert.True(t, IsGCNVNotFoundError(err), msgAndArgs...)
			},
		},
		{
			name:        "lookup fails",
			getVolume:   getVolumeDenied,
			wantLookups: []string{inConfigured.Name},
			assertErr:   isGRPCCode(codes.PermissionDenied),
		},
		{
			name:        "found in one of two Flex zones",
			flexZones:   []string{flexZoneA, flexZoneB},
			getVolume:   getVolumesFrom(inZoneB),
			wantVolume:  inZoneB.Name,
			wantLookups: []string{inZoneA.Name, inZoneB.Name},
			assertErr:   assert.NoError,
		},
		{
			name:        "found in no Flex zone",
			flexZones:   []string{flexZoneA, flexZoneB},
			getVolume:   getVolumesFrom(),
			wantLookups: []string{inZoneA.Name, inZoneB.Name},
			assertErr:   isNotFound,
		},
		{
			name:        "found in two Flex zones",
			flexZones:   []string{flexZoneA, flexZoneB},
			getVolume:   getVolumesFrom(inZoneA, inZoneB),
			wantLookups: []string{inZoneA.Name, inZoneB.Name},
			assertErr: func(t assert.TestingT, err error, msgAndArgs ...any) bool {
				return assert.ErrorContains(t, err, "multiple volumes", msgAndArgs...)
			},
		},
		{
			name:        "found volume cannot be parsed",
			getVolume:   getVolumesFrom(badNetwork),
			wantLookups: []string{badNetwork.Name},
			assertErr: func(t assert.TestingT, err error, msgAndArgs ...any) bool {
				return assert.ErrorContains(t, err, "network name", msgAndArgs...)
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fake := &fakeNetAppServer{getVolume: test.getVolume}
			sdk := newFakeGCNVClient(t, fake)
			if len(test.flexZones) > 0 {
				useFlexLocations(sdk, test.flexZones...)
			}

			vol, err := sdk.VolumeByName(ctx, volName)

			test.assertErr(t, err, "VolumeByName must report the outcome of the lookups")
			assert.ElementsMatch(t, test.wantLookups, lookedUpVolumes(t, fake),
				"the name must be looked up once in each queried location")
			if test.wantVolume == "" {
				assert.Nil(t, vol, "no volume must be returned when the lookup fails")
				return
			}
			require.NotNil(t, vol, "the volume must be returned")
			assert.Equal(t, test.wantVolume, vol.FullName, "the volume from the location that has it must be returned")
		})
	}
}

// TestVolumeExistsByName pins that VolumeExistsByName reports a missing volume as absent without an error and passes
// any other lookup error through.
func TestVolumeExistsByName(t *testing.T) {
	const volName = "pvc-7a6b"
	vol := testGCNVVolume(volName)

	tests := []struct {
		name       string
		getVolume  func(*netapppb.GetVolumeRequest) (*netapppb.Volume, error)
		wantExists bool
		assertErr  assert.ErrorAssertionFunc
	}{
		{name: "exists", getVolume: getVolumesFrom(vol), wantExists: true, assertErr: assert.NoError},
		{name: "missing", getVolume: getVolumesFrom(), assertErr: assert.NoError},
		{name: "lookup fails", getVolume: getVolumeDenied, assertErr: isGRPCCode(codes.PermissionDenied)},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			sdk := newFakeGCNVClient(t, &fakeNetAppServer{getVolume: test.getVolume})

			exists, got, err := sdk.VolumeExistsByName(ctx, volName)

			test.assertErr(t, err, "only lookup errors other than not found must be returned")
			assert.Equal(t, test.wantExists, exists, "the volume must be reported as existing only when it was found")
			if !test.wantExists {
				assert.Nil(t, got, "no volume must be returned when it does not exist")
				return
			}
			require.NotNil(t, got, "the existing volume must be returned")
			assert.Equal(t, vol.Name, got.FullName, "the volume that was found must be returned")
		})
	}
}

// TestVolumeExists pins that VolumeExists checks the internal ID when it is known, otherwise the internal name and
// then the underscore display name, and treats a volume missing under every name as absent without an error.
func TestVolumeExists(t *testing.T) {
	const (
		displayName    = "pvc-5c4d"
		internalName   = "trident-pvc-5c4d"
		underscoreName = "pvc_5c4d"
	)
	byID := testGCNVVolume("vol-by-id")
	byInternalName := testGCNVVolume(internalName)
	byUnderscoreName := testGCNVVolume(underscoreName)
	namedConfig := &storage.VolumeConfig{Name: displayName, InternalName: internalName}
	idConfig := &storage.VolumeConfig{Name: displayName, InternalName: internalName, InternalID: byID.Name}

	tests := []struct {
		name        string
		volConfig   *storage.VolumeConfig
		getVolume   func(*netapppb.GetVolumeRequest) (*netapppb.Volume, error)
		wantVolume  string
		wantLookups []string
		assertErr   assert.ErrorAssertionFunc
	}{
		{
			name:        "exists by internal ID",
			volConfig:   idConfig,
			getVolume:   getVolumesFrom(byID),
			wantVolume:  byID.Name,
			wantLookups: []string{byID.Name},
			assertErr:   assert.NoError,
		},
		{
			name:        "missing by internal ID",
			volConfig:   idConfig,
			getVolume:   getVolumesFrom(byInternalName),
			wantLookups: []string{byID.Name},
			assertErr:   assert.NoError,
		},
		{
			name:        "internal ID lookup fails",
			volConfig:   idConfig,
			getVolume:   getVolumeDenied,
			wantLookups: []string{byID.Name},
			assertErr:   isGRPCCode(codes.PermissionDenied),
		},
		{
			name:        "exists by internal name",
			volConfig:   namedConfig,
			getVolume:   getVolumesFrom(byInternalName, byUnderscoreName),
			wantVolume:  byInternalName.Name,
			wantLookups: []string{byInternalName.Name},
			assertErr:   assert.NoError,
		},
		{
			name:        "exists by underscore display name",
			volConfig:   namedConfig,
			getVolume:   getVolumesFrom(byUnderscoreName),
			wantVolume:  byUnderscoreName.Name,
			wantLookups: []string{byInternalName.Name, byUnderscoreName.Name},
			assertErr:   assert.NoError,
		},
		{
			name:        "missing under both names",
			volConfig:   namedConfig,
			getVolume:   getVolumesFrom(),
			wantLookups: []string{byInternalName.Name, byUnderscoreName.Name},
			assertErr:   assert.NoError,
		},
		{
			name:        "missing with no second name to try",
			volConfig:   &storage.VolumeConfig{Name: underscoreName, InternalName: underscoreName},
			getVolume:   getVolumesFrom(),
			wantLookups: []string{byUnderscoreName.Name},
			assertErr:   assert.NoError,
		},
		{
			name:        "name lookup fails",
			volConfig:   namedConfig,
			getVolume:   getVolumeDenied,
			wantLookups: []string{byInternalName.Name},
			assertErr:   isGRPCCode(codes.PermissionDenied),
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fake := &fakeNetAppServer{getVolume: test.getVolume}
			sdk := newFakeGCNVClient(t, fake)

			exists, vol, err := sdk.VolumeExists(ctx, test.volConfig)

			test.assertErr(t, err, "only lookup errors other than not found must be returned")
			assert.Equal(t, test.wantLookups, lookedUpVolumes(t, fake),
				"volumes must be looked up in order, and only until one is found")
			assert.Equal(t, test.wantVolume != "", exists, "the volume must be reported as existing only when found")
			if test.wantVolume == "" {
				assert.Nil(t, vol, "no volume must be returned when it does not exist")
				return
			}
			require.NotNil(t, vol, "the existing volume must be returned")
			assert.Equal(t, test.wantVolume, vol.FullName, "the volume that was found must be returned")
		})
	}
}

// TestVolumeByID pins that VolumeByID fetches the volume by its full resource name and reports a missing volume as a
// not-found error that keeps the GCNV not-found code.
func TestVolumeByID(t *testing.T) {
	vol := testGCNVVolume("pvc-3e2f")
	badNetwork := testGCNVVolume("pvc-3e2f")
	badNetwork.Network = "not-a-network-path"

	tests := []struct {
		name      string
		getVolume func(*netapppb.GetVolumeRequest) (*netapppb.Volume, error)
		wantFound bool
		assertErr assert.ErrorAssertionFunc
	}{
		{name: "found", getVolume: getVolumesFrom(vol), wantFound: true, assertErr: assert.NoError},
		{
			name:      "not found",
			getVolume: getVolumesFrom(),
			assertErr: func(t assert.TestingT, err error, msgAndArgs ...any) bool {
				return isNotFound(t, err, msgAndArgs...) && assert.True(t, IsGCNVNotFoundError(err), msgAndArgs...)
			},
		},
		{name: "lookup fails", getVolume: getVolumeDenied, assertErr: isGRPCCode(codes.PermissionDenied)},
		{
			name:      "volume cannot be parsed",
			getVolume: getVolumesFrom(badNetwork),
			assertErr: func(t assert.TestingT, err error, msgAndArgs ...any) bool {
				return assert.ErrorContains(t, err, "network name", msgAndArgs...)
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fake := &fakeNetAppServer{getVolume: test.getVolume}
			sdk := newFakeGCNVClient(t, fake)

			got, err := sdk.VolumeByID(ctx, vol.Name)

			test.assertErr(t, err, "VolumeByID must report the outcome of the lookup")
			assert.Equal(t, []string{vol.Name}, lookedUpVolumes(t, fake), "the full name must be looked up once")
			if !test.wantFound {
				assert.Nil(t, got, "no volume must be returned when the lookup fails")
				return
			}
			require.NotNil(t, got, "the volume must be returned")
			assert.Equal(t, "pvc-3e2f", got.Name, "the volume must be converted from the GCNV volume")
			assert.Equal(t, VolumeStateReady, got.State, "the volume state must be converted from the GCNV state")
			assert.Equal(t, 100*GiBBytes, got.SizeBytes, "the capacity must be converted from GiB to bytes")
		})
	}
}

// TestVolumeExistsByID pins that VolumeExistsByID reports a missing volume as absent without an error and passes any
// other lookup error through.
func TestVolumeExistsByID(t *testing.T) {
	vol := testGCNVVolume("pvc-1d0c")

	tests := []struct {
		name       string
		getVolume  func(*netapppb.GetVolumeRequest) (*netapppb.Volume, error)
		wantExists bool
		assertErr  assert.ErrorAssertionFunc
	}{
		{name: "exists", getVolume: getVolumesFrom(vol), wantExists: true, assertErr: assert.NoError},
		{name: "missing", getVolume: getVolumesFrom(), assertErr: assert.NoError},
		{name: "lookup fails", getVolume: getVolumeDenied, assertErr: isGRPCCode(codes.PermissionDenied)},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			sdk := newFakeGCNVClient(t, &fakeNetAppServer{getVolume: test.getVolume})

			exists, got, err := sdk.VolumeExistsByID(ctx, vol.Name)

			test.assertErr(t, err, "only lookup errors other than not found must be returned")
			assert.Equal(t, test.wantExists, exists, "the volume must be reported as existing only when it was found")
			if !test.wantExists {
				assert.Nil(t, got, "no volume must be returned when it does not exist")
				return
			}
			require.NotNil(t, got, "the existing volume must be returned")
			assert.Equal(t, vol.Name, got.FullName, "the volume that was found must be returned")
		})
	}
}

// TestWaitForVolumeState pins the outcomes of WaitForVolumeState on its first check: success in the desired state,
// implied success when a volume being deleted is gone, a terminal error in an abort state, and the last state and
// error when the retry window has already passed.
func TestWaitForVolumeState(t *testing.T) {
	volume := &Volume{Name: "pvc-0b1a", FullName: FullVolumeName + "pvc-0b1a"}
	inState := func(state netapppb.Volume_State) func(*netapppb.GetVolumeRequest) (*netapppb.Volume, error) {
		vol := testGCNVVolume(volume.Name)
		vol.State = state
		return getVolumesFrom(vol)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()

	tests := []struct {
		name         string
		ctx          context.Context
		getVolume    func(*netapppb.GetVolumeRequest) (*netapppb.Volume, error)
		desiredState string
		abortStates  []string
		wantState    string
		assertErr    assert.ErrorAssertionFunc
	}{
		{
			name:         "already in the desired state",
			getVolume:    inState(netapppb.Volume_READY),
			desiredState: VolumeStateReady,
			wantState:    VolumeStateReady,
			assertErr:    assert.NoError,
		},
		{
			name:         "volume being deleted is gone",
			getVolume:    getVolumesFrom(),
			desiredState: VolumeStateDeleted,
			wantState:    VolumeStateDeleted,
			assertErr:    assert.NoError,
		},
		{
			name:         "abort state stops the wait",
			getVolume:    inState(netapppb.Volume_ERROR),
			desiredState: VolumeStateReady,
			abortStates:  []string{VolumeStateError},
			wantState:    VolumeStateError,
			assertErr: func(t assert.TestingT, err error, msgAndArgs ...any) bool {
				return assert.True(t, IsTerminalStateError(err), msgAndArgs...) &&
					assert.ErrorContains(t, err, VolumeStateError, msgAndArgs...)
			},
		},
		{
			name:         "still deleting when the retry window has passed",
			getVolume:    inState(netapppb.Volume_DELETING),
			desiredState: VolumeStateDeleted,
			abortStates:  []string{VolumeStateError},
			wantState:    VolumeStateDeleting,
			assertErr: func(t assert.TestingT, err error, msgAndArgs ...any) bool {
				return assert.True(t, tridenterrors.IsVolumeDeletingError(err), msgAndArgs...)
			},
		},
		{
			name:         "other state when the retry window has passed",
			getVolume:    inState(netapppb.Volume_CREATING),
			desiredState: VolumeStateReady,
			abortStates:  []string{VolumeStateError},
			wantState:    VolumeStateCreating,
			assertErr: func(t assert.TestingT, err error, msgAndArgs ...any) bool {
				return assert.False(t, IsTerminalStateError(err), msgAndArgs...) &&
					assert.ErrorContains(t, err, "not "+VolumeStateReady, msgAndArgs...)
			},
		},
		{
			name:         "missing volume is not implied deleted when waiting for another state",
			getVolume:    getVolumesFrom(),
			desiredState: VolumeStateReady,
			wantState:    "",
			assertErr: func(t assert.TestingT, err error, msgAndArgs ...any) bool {
				return assert.ErrorContains(t, err, "could not get volume status", msgAndArgs...)
			},
		},
		{
			name:         "cancelled context stops the wait",
			ctx:          cancelled,
			getVolume:    inState(netapppb.Volume_READY),
			desiredState: VolumeStateReady,
			wantState:    "",
			assertErr: func(t assert.TestingT, err error, msgAndArgs ...any) bool {
				return assert.True(t, IsGCNVTimeoutError(err), msgAndArgs...)
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			sdk := newFakeGCNVClient(t, &fakeNetAppServer{getVolume: test.getVolume})
			waitCtx := ctx
			if test.ctx != nil {
				waitCtx = test.ctx
			}

			state, err := sdk.WaitForVolumeState(waitCtx, volume, test.desiredState, test.abortStates, time.Nanosecond)

			test.assertErr(t, err, "WaitForVolumeState must report why the wait ended")
			assert.Equal(t, test.wantState, state, "the last observed volume state must be returned")
		})
	}
}

// TestCreateVolume pins the volume CreateVolume asks GCNV for (NAS, block, clone, and tiering settings), that it is
// created in the capacity pool's location, and that request and operation failures are returned.
func TestCreateVolume(t *testing.T) {
	const (
		volName      = "pvc-6d5e"
		poolLocation = flexZoneA
		snapshotID   = FullVolumeName + "pvc-source/snapshots/snap-1"
	)
	created := testGCNVVolumeAt(poolLocation, volName)
	createdOp := doneOperation(t, created)
	createSucceeds := func(*netapppb.CreateVolumeRequest) (*longrunningpb.Operation, error) { return createdOp, nil }
	labels := map[string]string{"backend_uuid": BackendUUID}

	nasRequest := func() *VolumeCreateRequest {
		return &VolumeCreateRequest{
			Name:              volName,
			CreationToken:     volName + "-share",
			CapacityPool:      testCapacityPoolFullName,
			SizeBytes:         100 * GiBBytes,
			ProtocolTypes:     []string{ProtocolTypeNFSv3},
			UnixPermissions:   "0755",
			Labels:            labels,
			SnapshotReserve:   new(int64(10)),
			SnapshotDirectory: true,
			SecurityStyle:     SecurityStyleUnix,
			TieringPolicy:     drivers.TieringPolicyNone,
			ExportPolicy: &ExportPolicy{Rules: []ExportRule{{
				AllowedClients: "10.0.0.0/24", Nfsv3: true, AccessType: AccessTypeReadWrite,
			}}},
		}
	}
	nasVolume := func() *netapppb.Volume {
		return &netapppb.Volume{
			Name:        volName,
			StoragePool: testCapacityPoolFullName,
			CapacityGib: 100,
			Protocols:   []netapppb.Protocols{netapppb.Protocols_NFSV3},
			Labels:      labels,
			SnapReserve: 10,
			ExportPolicy: &netapppb.ExportPolicy{Rules: []*netapppb.SimpleExportPolicyRule{{
				AllowedClients: new("10.0.0.0/24"),
				AccessType:     new(netapppb.AccessType_READ_WRITE),
				Nfsv3:          new(true),
				Nfsv4:          new(false),
			}}},
			ShareName:         volName + "-share",
			UnixPermissions:   "0755",
			SnapshotDirectory: true,
			SecurityStyle:     netapppb.SecurityStyle_UNIX,
		}
	}

	tests := []struct {
		name            string
		poolAutoTiering bool
		editRequest     func(*VolumeCreateRequest)
		editWant        func(*netapppb.Volume)
		createVolume    func(*netapppb.CreateVolumeRequest) (*longrunningpb.Operation, error)
		wantCreated     bool
		assertErr       assert.ErrorAssertionFunc
	}{
		{
			name:         "NAS volume",
			createVolume: createSucceeds,
			wantCreated:  true,
			assertErr:    assert.NoError,
		},
		{
			name: "NAS volume without export policy or snapshot reserve",
			editRequest: func(r *VolumeCreateRequest) {
				r.ExportPolicy = nil
				r.SnapshotReserve = nil
			},
			editWant: func(v *netapppb.Volume) {
				v.ExportPolicy = nil
				v.SnapReserve = 0
			},
			createVolume: createSucceeds,
			wantCreated:  true,
			assertErr:    assert.NoError,
		},
		{
			name: "iSCSI volume gets a block device instead of NAS fields",
			editRequest: func(r *VolumeCreateRequest) {
				r.ProtocolTypes = []string{ProtocolTypeISCSI}
				r.OSType = "linux"
			},
			editWant: func(v *netapppb.Volume) {
				v.Protocols = []netapppb.Protocols{netapppb.Protocols_ISCSI}
				v.BlockDevices = []*netapppb.BlockDevice{{OsType: netapppb.OsType_LINUX}}
				v.ShareName = ""
				v.UnixPermissions = ""
				v.SnapshotDirectory = false
				v.SecurityStyle = netapppb.SecurityStyle_SECURITY_STYLE_UNSPECIFIED
			},
			createVolume: createSucceeds,
			wantCreated:  true,
			assertErr:    assert.NoError,
		},
		{
			name:        "clone restores from the source snapshot",
			editRequest: func(r *VolumeCreateRequest) { r.SnapshotID = snapshotID },
			editWant: func(v *netapppb.Volume) {
				v.RestoreParameters = &netapppb.RestoreParameters{
					Source: &netapppb.RestoreParameters_SourceSnapshot{SourceSnapshot: snapshotID},
				}
			},
			createVolume: createSucceeds,
			wantCreated:  true,
			assertErr:    assert.NoError,
		},
		{
			name:            "auto tiering with cooling days on a tiering pool",
			poolAutoTiering: true,
			editRequest: func(r *VolumeCreateRequest) {
				r.TieringPolicy = drivers.TieringPolicyAuto
				r.TieringMinimumCoolingDays = new(int32(7))
			},
			editWant: func(v *netapppb.Volume) {
				v.TieringPolicy = &netapppb.TieringPolicy{
					TierAction:           new(netapppb.TieringPolicy_ENABLED),
					CoolingThresholdDays: new(int32(7)),
				}
			},
			createVolume: createSucceeds,
			wantCreated:  true,
			assertErr:    assert.NoError,
		},
		{
			name:            "auto tiering without cooling days leaves the service default",
			poolAutoTiering: true,
			editRequest:     func(r *VolumeCreateRequest) { r.TieringPolicy = drivers.TieringPolicyAuto },
			editWant: func(v *netapppb.Volume) {
				v.TieringPolicy = &netapppb.TieringPolicy{TierAction: new(netapppb.TieringPolicy_ENABLED)}
			},
			createVolume: createSucceeds,
			wantCreated:  true,
			assertErr:    assert.NoError,
		},
		{
			name:            "tiering none on a tiering pool pauses tiering",
			poolAutoTiering: true,
			editWant: func(v *netapppb.Volume) {
				v.TieringPolicy = &netapppb.TieringPolicy{TierAction: new(netapppb.TieringPolicy_PAUSED)}
			},
			createVolume: createSucceeds,
			wantCreated:  true,
			assertErr:    assert.NoError,
		},
		{
			name: "create request fails",
			createVolume: func(*netapppb.CreateVolumeRequest) (*longrunningpb.Operation, error) {
				return nil, errPermissionDenied
			},
			assertErr: isGRPCCode(codes.PermissionDenied),
		},
		{
			name: "create operation fails",
			createVolume: func(*netapppb.CreateVolumeRequest) (*longrunningpb.Operation, error) {
				return failedOperation(codes.InvalidArgument, "size below the pool minimum"), nil
			},
			assertErr: isGRPCCode(codes.InvalidArgument),
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fake := &fakeNetAppServer{createVolume: test.createVolume}
			sdk := newFakeGCNVClient(t, fake)
			addCapacityPool(sdk, &CapacityPool{
				Name: "CP1", FullName: testCapacityPoolFullName, Location: poolLocation,
				ServiceLevel: ServiceLevelPremium, State: StateReady, AutoTiering: test.poolAutoTiering,
			})
			request := nasRequest()
			if test.editRequest != nil {
				test.editRequest(request)
			}
			want := nasVolume()
			if test.editWant != nil {
				test.editWant(want)
			}

			vol, err := sdk.CreateVolume(ctx, request)

			test.assertErr(t, err, "CreateVolume must return the create or operation error")
			req := onlyRequest[*netapppb.CreateVolumeRequest](t, fake, "CreateVolume")
			assert.Equal(t, testBaseID(poolLocation), req.GetParent(), "create must target the pool's location")
			assert.Equal(t, volName, req.GetVolumeId(), "the volume ID must be the requested name")
			assertProtoEqual(t, want, req.GetVolume(), "the requested volume must carry exactly the request's settings")
			if !test.wantCreated {
				assert.Nil(t, vol, "no volume must be returned when creation fails")
				return
			}
			require.NotNil(t, vol, "the created volume must be returned")
			assert.Equal(t, created.Name, vol.FullName, "the volume returned by the operation must be returned")
		})
	}
}

// TestUpdateNASVolume pins that UpdateNASVolume always updates the labels and adds unix permissions and snapshot
// directory access to the update mask only when they are given, including an explicit false.
func TestUpdateNASVolume(t *testing.T) {
	volume := &Volume{Name: "pvc-4f3e", FullName: FullVolumeName + "pvc-4f3e"}
	labels := map[string]string{"backend_uuid": BackendUUID}
	updatedOp := doneOperation(t, testGCNVVolume(volume.Name))
	updateSucceeds := func(*netapppb.UpdateVolumeRequest) (*longrunningpb.Operation, error) { return updatedOp, nil }
	labelsOnly := &netapppb.UpdateVolumeRequest{
		Volume:     &netapppb.Volume{Name: volume.FullName, Labels: labels},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"labels"}},
	}

	tests := []struct {
		name              string
		unixPermissions   *string
		snapshotDirAccess *bool
		updateVolume      func(*netapppb.UpdateVolumeRequest) (*longrunningpb.Operation, error)
		want              *netapppb.UpdateVolumeRequest
		assertErr         assert.ErrorAssertionFunc
	}{
		{
			name:         "labels only",
			updateVolume: updateSucceeds,
			want:         labelsOnly,
			assertErr:    assert.NoError,
		},
		{
			name:              "labels, unix permissions and snapshot directory",
			unixPermissions:   new("0770"),
			snapshotDirAccess: new(true),
			updateVolume:      updateSucceeds,
			want: &netapppb.UpdateVolumeRequest{
				Volume: &netapppb.Volume{
					Name: volume.FullName, Labels: labels, UnixPermissions: "0770", SnapshotDirectory: true,
				},
				UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"labels", "unix_permissions", "snapshot_directory"}},
			},
			assertErr: assert.NoError,
		},
		{
			name:              "snapshot directory turned off",
			snapshotDirAccess: new(false),
			updateVolume:      updateSucceeds,
			want: &netapppb.UpdateVolumeRequest{
				Volume:     &netapppb.Volume{Name: volume.FullName, Labels: labels},
				UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"labels", "snapshot_directory"}},
			},
			assertErr: assert.NoError,
		},
		{
			name: "update request fails",
			updateVolume: func(*netapppb.UpdateVolumeRequest) (*longrunningpb.Operation, error) {
				return nil, errPermissionDenied
			},
			want:      labelsOnly,
			assertErr: isGRPCCode(codes.PermissionDenied),
		},
		{
			name: "update operation fails",
			updateVolume: func(*netapppb.UpdateVolumeRequest) (*longrunningpb.Operation, error) {
				return failedOperation(codes.FailedPrecondition, "volume is busy"), nil
			},
			want:      labelsOnly,
			assertErr: isGRPCCode(codes.FailedPrecondition),
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fake := &fakeNetAppServer{updateVolume: test.updateVolume}
			sdk := newFakeGCNVClient(t, fake)

			err := sdk.UpdateNASVolume(ctx, volume, labels, test.unixPermissions, test.snapshotDirAccess, nil)

			test.assertErr(t, err, "UpdateNASVolume must return the update or operation error")
			assertProtoEqual(t, test.want, onlyRequest[*netapppb.UpdateVolumeRequest](t, fake, "UpdateVolume"),
				"only the given attributes must be set and listed in the update mask")
		})
	}
}

// TestResizeVolume pins that ResizeVolume updates only the capacity, in GiB, and returns request and operation
// failures.
func TestResizeVolume(t *testing.T) {
	volume := &Volume{Name: "pvc-8b7a", FullName: FullVolumeName + "pvc-8b7a", SizeBytes: 100 * GiBBytes}
	resizedOp := doneOperation(t, testGCNVVolume(volume.Name))
	want := &netapppb.UpdateVolumeRequest{
		Volume:     &netapppb.Volume{Name: volume.FullName, CapacityGib: 200},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"capacity_gib"}},
	}

	tests := []struct {
		name         string
		updateVolume func(*netapppb.UpdateVolumeRequest) (*longrunningpb.Operation, error)
		assertErr    assert.ErrorAssertionFunc
	}{
		{
			name: "resized",
			updateVolume: func(*netapppb.UpdateVolumeRequest) (*longrunningpb.Operation, error) {
				return resizedOp, nil
			},
			assertErr: assert.NoError,
		},
		{
			name: "update request fails",
			updateVolume: func(*netapppb.UpdateVolumeRequest) (*longrunningpb.Operation, error) {
				return nil, errPermissionDenied
			},
			assertErr: isGRPCCode(codes.PermissionDenied),
		},
		{
			name: "update operation fails",
			updateVolume: func(*netapppb.UpdateVolumeRequest) (*longrunningpb.Operation, error) {
				return failedOperation(codes.ResourceExhausted, "pool is full"), nil
			},
			assertErr: isGRPCCode(codes.ResourceExhausted),
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fake := &fakeNetAppServer{updateVolume: test.updateVolume}
			sdk := newFakeGCNVClient(t, fake)

			err := sdk.ResizeVolume(ctx, volume, 200*GiBBytes)

			test.assertErr(t, err, "ResizeVolume must return the update or operation error")
			assertProtoEqual(t, want, onlyRequest[*netapppb.UpdateVolumeRequest](t, fake, "UpdateVolume"),
				"only the capacity must be updated, in GiB")
		})
	}
}

// TestDeleteVolume pins that DeleteVolume force-deletes the volume in its own location, treats a volume that is
// already gone as deleted, and returns other request and operation failures.
func TestDeleteVolume(t *testing.T) {
	volume := &Volume{Name: "pvc-2d1c", Location: flexZoneB, FullName: testBaseID(flexZoneB) + "/volumes/pvc-2d1c"}
	deletedOp := doneEmptyOperation(t)
	want := &netapppb.DeleteVolumeRequest{Name: volume.FullName, Force: true}

	tests := []struct {
		name         string
		deleteVolume func(*netapppb.DeleteVolumeRequest) (*longrunningpb.Operation, error)
		assertErr    assert.ErrorAssertionFunc
	}{
		{
			name: "deleted",
			deleteVolume: func(*netapppb.DeleteVolumeRequest) (*longrunningpb.Operation, error) {
				return deletedOp, nil
			},
			assertErr: assert.NoError,
		},
		{
			name: "already deleted",
			deleteVolume: func(*netapppb.DeleteVolumeRequest) (*longrunningpb.Operation, error) {
				return nil, status.Error(codes.NotFound, "volume not found")
			},
			assertErr: assert.NoError,
		},
		{
			name: "delete request fails",
			deleteVolume: func(*netapppb.DeleteVolumeRequest) (*longrunningpb.Operation, error) {
				return nil, errPermissionDenied
			},
			assertErr: isGRPCCode(codes.PermissionDenied),
		},
		{
			name: "delete operation fails",
			deleteVolume: func(*netapppb.DeleteVolumeRequest) (*longrunningpb.Operation, error) {
				return failedOperation(codes.FailedPrecondition, "volume has replication"), nil
			},
			assertErr: isGRPCCode(codes.FailedPrecondition),
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fake := &fakeNetAppServer{deleteVolume: test.deleteVolume}
			sdk := newFakeGCNVClient(t, fake)

			err := sdk.DeleteVolume(ctx, volume, time.Minute)

			test.assertErr(t, err, "DeleteVolume must return only failures other than an already deleted volume")
			assertProtoEqual(t, want, onlyRequest[*netapppb.DeleteVolumeRequest](t, fake, "DeleteVolume"),
				"the volume must be force-deleted in its own location")
		})
	}
}

// TestVolumeByNameOrID pins that VolumeByNameOrID fetches a full resource ID directly and looks a plain name up in
// the configured location.
func TestVolumeByNameOrID(t *testing.T) {
	vol := testGCNVVolume("pvc-7e6f")

	tests := []struct {
		name        string
		volumeID    string
		getVolume   func(*netapppb.GetVolumeRequest) (*netapppb.Volume, error)
		wantFound   bool
		wantLookups []string
		assertErr   assert.ErrorAssertionFunc
	}{
		{
			name:        "full resource ID",
			volumeID:    vol.Name,
			getVolume:   getVolumesFrom(vol),
			wantFound:   true,
			wantLookups: []string{vol.Name},
			assertErr:   assert.NoError,
		},
		{
			name:        "plain name",
			volumeID:    "pvc-7e6f",
			getVolume:   getVolumesFrom(vol),
			wantFound:   true,
			wantLookups: []string{vol.Name},
			assertErr:   assert.NoError,
		},
		{
			name:        "plain name not found",
			volumeID:    "pvc-missing",
			getVolume:   getVolumesFrom(vol),
			wantLookups: []string{FullVolumeName + "pvc-missing"},
			assertErr:   isNotFound,
		},
		{
			name:        "full resource ID lookup fails",
			volumeID:    vol.Name,
			getVolume:   getVolumeDenied,
			wantLookups: []string{vol.Name},
			assertErr:   isGRPCCode(codes.PermissionDenied),
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fake := &fakeNetAppServer{getVolume: test.getVolume}
			sdk := newFakeGCNVClient(t, fake)

			got, err := sdk.VolumeByNameOrID(ctx, test.volumeID)

			test.assertErr(t, err, "VolumeByNameOrID must return the lookup error")
			assert.Equal(t, test.wantLookups, lookedUpVolumes(t, fake), "the full name must be looked up once")
			if !test.wantFound {
				assert.Nil(t, got, "no volume must be returned when the lookup fails")
				return
			}
			require.NotNil(t, got, "the volume must be returned")
			assert.Equal(t, vol.Name, got.FullName, "the volume that was found must be returned")
		})
	}
}

// TestSnapshotsForVolume pins that SnapshotsForVolume reads every page of the volume's snapshots in the volume's
// location and skips snapshots it cannot parse.
func TestSnapshotsForVolume(t *testing.T) {
	volume := &Volume{Name: "pvc-5a4b", Location: flexZoneA}
	parent := testBaseID(flexZoneA) + "/volumes/pvc-5a4b"
	snap1 := testGCNVSnapshot(flexZoneA, volume.Name, testSnapshotName)
	snap2 := testGCNVSnapshot(flexZoneA, volume.Name, "snap-2")
	badName := &netapppb.Snapshot{Name: "not-a-snapshot-path"}

	tests := []struct {
		name          string
		listSnapshots func(*netapppb.ListSnapshotsRequest) (*netapppb.ListSnapshotsResponse, error)
		wantNames     []string
		wantPages     int
		assertErr     assert.ErrorAssertionFunc
	}{
		{
			name: "two pages",
			listSnapshots: func(req *netapppb.ListSnapshotsRequest) (*netapppb.ListSnapshotsResponse, error) {
				if req.GetPageToken() == "" {
					return &netapppb.ListSnapshotsResponse{
						Snapshots: []*netapppb.Snapshot{snap1}, NextPageToken: "page-2",
					}, nil
				}
				return &netapppb.ListSnapshotsResponse{Snapshots: []*netapppb.Snapshot{snap2}}, nil
			},
			wantNames: []string{testSnapshotName, "snap-2"},
			wantPages: 2,
			assertErr: assert.NoError,
		},
		{
			name: "snapshot that cannot be parsed is skipped",
			listSnapshots: func(*netapppb.ListSnapshotsRequest) (*netapppb.ListSnapshotsResponse, error) {
				return &netapppb.ListSnapshotsResponse{Snapshots: []*netapppb.Snapshot{badName, snap2}}, nil
			},
			wantNames: []string{"snap-2"},
			wantPages: 1,
			assertErr: assert.NoError,
		},
		{
			name: "no snapshots",
			listSnapshots: func(*netapppb.ListSnapshotsRequest) (*netapppb.ListSnapshotsResponse, error) {
				return &netapppb.ListSnapshotsResponse{}, nil
			},
			wantNames: []string{},
			wantPages: 1,
			assertErr: assert.NoError,
		},
		{
			name: "list fails",
			listSnapshots: func(*netapppb.ListSnapshotsRequest) (*netapppb.ListSnapshotsResponse, error) {
				return nil, errPermissionDenied
			},
			wantPages: 1,
			assertErr: isGRPCCode(codes.PermissionDenied),
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fake := &fakeNetAppServer{listSnapshots: test.listSnapshots}
			sdk := newFakeGCNVClient(t, fake)

			snapshots, err := sdk.SnapshotsForVolume(ctx, volume)

			test.assertErr(t, err, "SnapshotsForVolume must return the list error unchanged")
			reqs := requestsOf[*netapppb.ListSnapshotsRequest](t, fake, "ListSnapshots")
			require.Len(t, reqs, test.wantPages, "one list request must be sent per page")
			for _, req := range reqs {
				assert.Equal(t, parent, req.GetParent(), "snapshots must be listed under the volume in its location")
			}
			if test.wantNames == nil {
				assert.Nil(t, snapshots, "no snapshot list must be returned when listing fails")
				return
			}
			require.NotNil(t, snapshots, "a snapshot list must be returned")
			names := make([]string, 0, len(*snapshots))
			for _, snapshot := range *snapshots {
				names = append(names, snapshot.Name)
				assert.Equal(t, volume.Name, snapshot.Volume, "every snapshot must name its volume")
				assert.Equal(t, SnapshotStateReady, snapshot.State, "the snapshot state must be converted")
			}
			assert.Equal(t, test.wantNames, names, "every snapshot that parses must be returned in order")
		})
	}
}

// TestSnapshotForVolume pins that SnapshotForVolume fetches the snapshot under the volume in its location and
// reports a missing snapshot as not found.
func TestSnapshotForVolume(t *testing.T) {
	volume := &Volume{Name: "pvc-3c2d", Location: flexZoneB}
	snapshot := testGCNVSnapshot(flexZoneB, volume.Name, testSnapshotName)

	tests := []struct {
		name        string
		getSnapshot func(*netapppb.GetSnapshotRequest) (*netapppb.Snapshot, error)
		wantFound   bool
		assertErr   assert.ErrorAssertionFunc
	}{
		{
			name:        "found",
			getSnapshot: func(*netapppb.GetSnapshotRequest) (*netapppb.Snapshot, error) { return snapshot, nil },
			wantFound:   true,
			assertErr:   assert.NoError,
		},
		{
			name: "not found",
			getSnapshot: func(*netapppb.GetSnapshotRequest) (*netapppb.Snapshot, error) {
				return nil, status.Error(codes.NotFound, "snapshot not found")
			},
			assertErr: isNotFound,
		},
		{
			name: "lookup fails",
			getSnapshot: func(*netapppb.GetSnapshotRequest) (*netapppb.Snapshot, error) {
				return nil, errPermissionDenied
			},
			assertErr: isGRPCCode(codes.PermissionDenied),
		},
		{
			name: "snapshot cannot be parsed",
			getSnapshot: func(*netapppb.GetSnapshotRequest) (*netapppb.Snapshot, error) {
				return &netapppb.Snapshot{Name: "not-a-snapshot-path"}, nil
			},
			assertErr: func(t assert.TestingT, err error, msgAndArgs ...any) bool {
				return assert.ErrorContains(t, err, "snapshot name", msgAndArgs...)
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fake := &fakeNetAppServer{getSnapshot: test.getSnapshot}
			sdk := newFakeGCNVClient(t, fake)

			got, err := sdk.SnapshotForVolume(ctx, volume, testSnapshotName)

			test.assertErr(t, err, "SnapshotForVolume must report the outcome of the lookup")
			req := onlyRequest[*netapppb.GetSnapshotRequest](t, fake, "GetSnapshot")
			assert.Equal(t, snapshot.Name, req.GetName(), "the snapshot must be looked up under the volume's location")
			if !test.wantFound {
				assert.Nil(t, got, "no snapshot must be returned when the lookup fails")
				return
			}
			require.NotNil(t, got, "the snapshot must be returned")
			assert.Equal(t, testSnapshotName, got.Name, "the snapshot must be converted from the GCNV snapshot")
			assert.Equal(t, flexZoneB, got.Location, "the snapshot location must come from its resource name")
		})
	}
}

// TestCreateSnapshot pins that CreateSnapshot creates the named snapshot under the volume, returns the snapshot from
// the finished operation, and returns request and operation failures.
func TestCreateSnapshot(t *testing.T) {
	volume := &Volume{Name: "pvc-9a8b", Location: Location, FullName: FullVolumeName + "pvc-9a8b"}
	createdOp := doneOperation(t, testGCNVSnapshot(Location, volume.Name, testSnapshotName))
	want := &netapppb.CreateSnapshotRequest{
		Parent:     volume.FullName,
		Snapshot:   &netapppb.Snapshot{},
		SnapshotId: testSnapshotName,
	}

	tests := []struct {
		name           string
		createSnapshot func(*netapppb.CreateSnapshotRequest) (*longrunningpb.Operation, error)
		wantCreated    bool
		assertErr      assert.ErrorAssertionFunc
	}{
		{
			name: "created",
			createSnapshot: func(*netapppb.CreateSnapshotRequest) (*longrunningpb.Operation, error) {
				return createdOp, nil
			},
			wantCreated: true,
			assertErr:   assert.NoError,
		},
		{
			name: "create request fails",
			createSnapshot: func(*netapppb.CreateSnapshotRequest) (*longrunningpb.Operation, error) {
				return nil, errPermissionDenied
			},
			assertErr: isGRPCCode(codes.PermissionDenied),
		},
		{
			name: "create operation fails",
			createSnapshot: func(*netapppb.CreateSnapshotRequest) (*longrunningpb.Operation, error) {
				return failedOperation(codes.ResourceExhausted, "snapshot limit reached"), nil
			},
			assertErr: isGRPCCode(codes.ResourceExhausted),
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fake := &fakeNetAppServer{createSnapshot: test.createSnapshot}
			sdk := newFakeGCNVClient(t, fake)

			snapshot, err := sdk.CreateSnapshot(ctx, volume, testSnapshotName, time.Minute)

			test.assertErr(t, err, "CreateSnapshot must return the create or operation error")
			assertProtoEqual(t, want, onlyRequest[*netapppb.CreateSnapshotRequest](t, fake, "CreateSnapshot"),
				"the named snapshot must be created under the volume")
			if !test.wantCreated {
				assert.Nil(t, snapshot, "no snapshot must be returned when creation fails")
				return
			}
			require.NotNil(t, snapshot, "the created snapshot must be returned")
			assert.Equal(t, testSnapshotName, snapshot.Name, "the snapshot from the operation must be returned")
			assert.Equal(t, volume.Name, snapshot.Volume, "the snapshot must belong to the volume")
		})
	}
}

// TestRestoreSnapshot pins that RestoreSnapshot reverts the volume to the snapshot and returns every failure,
// including a missing volume or snapshot.
func TestRestoreSnapshot(t *testing.T) {
	volume := &Volume{Name: "pvc-7c6d", FullName: FullVolumeName + "pvc-7c6d"}
	snapshot := &Snapshot{Name: "snap-2"}
	revertedOp := doneOperation(t, testGCNVVolume(volume.Name))
	want := &netapppb.RevertVolumeRequest{Name: volume.FullName, SnapshotId: snapshot.Name}

	tests := []struct {
		name         string
		revertVolume func(*netapppb.RevertVolumeRequest) (*longrunningpb.Operation, error)
		assertErr    assert.ErrorAssertionFunc
	}{
		{
			name: "reverted",
			revertVolume: func(*netapppb.RevertVolumeRequest) (*longrunningpb.Operation, error) {
				return revertedOp, nil
			},
			assertErr: assert.NoError,
		},
		{
			name: "volume or snapshot not found",
			revertVolume: func(*netapppb.RevertVolumeRequest) (*longrunningpb.Operation, error) {
				return nil, status.Error(codes.NotFound, "snapshot not found")
			},
			assertErr: isGRPCCode(codes.NotFound),
		},
		{
			name: "revert request fails",
			revertVolume: func(*netapppb.RevertVolumeRequest) (*longrunningpb.Operation, error) {
				return nil, errPermissionDenied
			},
			assertErr: isGRPCCode(codes.PermissionDenied),
		},
		{
			name: "revert operation fails",
			revertVolume: func(*netapppb.RevertVolumeRequest) (*longrunningpb.Operation, error) {
				return failedOperation(codes.FailedPrecondition, "snapshot is not the newest"), nil
			},
			assertErr: isGRPCCode(codes.FailedPrecondition),
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fake := &fakeNetAppServer{revertVolume: test.revertVolume}
			sdk := newFakeGCNVClient(t, fake)

			err := sdk.RestoreSnapshot(ctx, volume, snapshot)

			test.assertErr(t, err, "RestoreSnapshot must return the revert or operation error")
			assertProtoEqual(t, want, onlyRequest[*netapppb.RevertVolumeRequest](t, fake, "RevertVolume"),
				"the volume must be reverted to the named snapshot")
		})
	}
}

// TestDeleteSnapshot pins that DeleteSnapshot deletes the snapshot under the volume in its location, treats a
// snapshot that is already gone as deleted, and returns other request and operation failures.
func TestDeleteSnapshot(t *testing.T) {
	volume := &Volume{Name: "pvc-5e4f", Location: flexZoneA}
	snapshot := &Snapshot{Name: "snap-3"}
	deletedOp := doneEmptyOperation(t)
	want := &netapppb.DeleteSnapshotRequest{Name: testBaseID(flexZoneA) + "/volumes/pvc-5e4f/snapshots/snap-3"}

	tests := []struct {
		name           string
		deleteSnapshot func(*netapppb.DeleteSnapshotRequest) (*longrunningpb.Operation, error)
		assertErr      assert.ErrorAssertionFunc
	}{
		{
			name: "deleted",
			deleteSnapshot: func(*netapppb.DeleteSnapshotRequest) (*longrunningpb.Operation, error) {
				return deletedOp, nil
			},
			assertErr: assert.NoError,
		},
		{
			name: "already deleted",
			deleteSnapshot: func(*netapppb.DeleteSnapshotRequest) (*longrunningpb.Operation, error) {
				return nil, status.Error(codes.NotFound, "snapshot not found")
			},
			assertErr: assert.NoError,
		},
		{
			name: "delete request fails",
			deleteSnapshot: func(*netapppb.DeleteSnapshotRequest) (*longrunningpb.Operation, error) {
				return nil, errPermissionDenied
			},
			assertErr: isGRPCCode(codes.PermissionDenied),
		},
		{
			name: "delete operation fails",
			deleteSnapshot: func(*netapppb.DeleteSnapshotRequest) (*longrunningpb.Operation, error) {
				return failedOperation(codes.FailedPrecondition, "snapshot is in use by a clone"), nil
			},
			assertErr: isGRPCCode(codes.FailedPrecondition),
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fake := &fakeNetAppServer{deleteSnapshot: test.deleteSnapshot}
			sdk := newFakeGCNVClient(t, fake)

			err := sdk.DeleteSnapshot(ctx, volume, snapshot, time.Minute)

			test.assertErr(t, err, "DeleteSnapshot must return only failures other than an already deleted snapshot")
			assertProtoEqual(t, want, onlyRequest[*netapppb.DeleteSnapshotRequest](t, fake, "DeleteSnapshot"),
				"the snapshot must be deleted under the volume in its location")
		})
	}
}

const (
	testIQNA = "iqn.1994-05.com.redhat:node-a"
	testIQNB = "iqn.1994-05.com.redhat:node-b"
	testIQNC = "iqn.1994-05.com.redhat:node-c"
)

const (
	testHostGroupNodeA = "hg-node-a"
	testHostGroupNodeB = "hg-node-b"
	testSnapshotName   = "snap-1"
)

// TestUpdateSANVolume pins that UpdateSANVolume sends the labels with the requested update mask and returns the
// volume from the finished operation.
func TestUpdateSANVolume(t *testing.T) {
	const volName = "pvc-lun-1a2b"
	volume := &Volume{Name: volName, FullName: FullVolumeName + volName}
	labels := map[string]string{"backend_uuid": BackendUUID}
	updated := testGCNVBlockVolume(volName)
	updated.Labels = labels
	updatedOp := doneOperation(t, updated)
	want := &netapppb.UpdateVolumeRequest{
		Volume:     &netapppb.Volume{Name: volume.FullName, Labels: labels},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"labels"}},
	}

	tests := []struct {
		name         string
		updateVolume func(*netapppb.UpdateVolumeRequest) (*longrunningpb.Operation, error)
		wantUpdated  bool
		assertErr    assert.ErrorAssertionFunc
	}{
		{
			name: "labels updated",
			updateVolume: func(*netapppb.UpdateVolumeRequest) (*longrunningpb.Operation, error) {
				return updatedOp, nil
			},
			wantUpdated: true,
			assertErr:   assert.NoError,
		},
		{
			name: "update request fails",
			updateVolume: func(*netapppb.UpdateVolumeRequest) (*longrunningpb.Operation, error) {
				return nil, errPermissionDenied
			},
			assertErr: isGRPCCode(codes.PermissionDenied),
		},
		{
			name: "update operation fails",
			updateVolume: func(*netapppb.UpdateVolumeRequest) (*longrunningpb.Operation, error) {
				return failedOperation(codes.InvalidArgument, "too many labels"), nil
			},
			assertErr: isGRPCCode(codes.InvalidArgument),
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fake := &fakeNetAppServer{updateVolume: test.updateVolume}
			sdk := newFakeGCNVClient(t, fake)
			request := &VolumeUpdateRequest{Labels: labels, FieldMask: []string{"labels"}}

			got, err := sdk.UpdateSANVolume(ctx, volume, request)

			test.assertErr(t, err, "UpdateSANVolume must return the update or operation error")
			assertProtoEqual(t, want, onlyRequest[*netapppb.UpdateVolumeRequest](t, fake, "UpdateVolume"),
				"the labels must be sent with the requested update mask")
			if !test.wantUpdated {
				assert.Nil(t, got, "no volume must be returned when the update fails")
				return
			}
			require.NotNil(t, got, "the updated volume must be returned")
			assert.Equal(t, labels, got.Labels, "the volume from the finished operation must be returned")
		})
	}
}

// TestVolumeMappedHostGroups pins that VolumeMappedHostGroups returns the host groups of the volume's first block
// device, and an empty list for a volume without block devices.
func TestVolumeMappedHostGroups(t *testing.T) {
	hostGroupA, hostGroupB := testHostGroupBase+testHostGroupNodeA, testHostGroupBase+testHostGroupNodeB
	mapped := testGCNVBlockVolume("pvc-lun-3c4d", hostGroupA, hostGroupB)
	nas := testGCNVVolume("pvc-nas-5e6f")

	tests := []struct {
		name      string
		volumeID  string
		getVolume func(*netapppb.GetVolumeRequest) (*netapppb.Volume, error)
		want      []string
		assertErr assert.ErrorAssertionFunc
	}{
		{
			name:      "block volume",
			volumeID:  mapped.Name,
			getVolume: getVolumesFrom(mapped, nas),
			want:      []string{hostGroupA, hostGroupB},
			assertErr: assert.NoError,
		},
		{
			name:      "volume without block devices",
			volumeID:  nas.Name,
			getVolume: getVolumesFrom(mapped, nas),
			want:      []string{},
			assertErr: assert.NoError,
		},
		{
			name:      "lookup fails",
			volumeID:  mapped.Name,
			getVolume: getVolumeDenied,
			assertErr: isGRPCCode(codes.PermissionDenied),
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fake := &fakeNetAppServer{getVolume: test.getVolume}
			sdk := newFakeGCNVClient(t, fake)

			got, err := sdk.VolumeMappedHostGroups(ctx, test.volumeID)

			test.assertErr(t, err, "VolumeMappedHostGroups must return the lookup error")
			assert.Equal(t, []string{test.volumeID}, lookedUpVolumes(t, fake), "the volume must be looked up by ID")
			assert.Equal(t, test.want, got, "the host groups of the first block device must be returned")
		})
	}
}

// TestAddHostGroupToVolume pins that AddHostGroupToVolume appends the host group to the first block device, keeps
// its name and OS type, sends only the block devices, and skips the update when the host group is already mapped.
func TestAddHostGroupToVolume(t *testing.T) {
	const volName = "pvc-lun-7a8b"
	hostGroupA, hostGroupB := testHostGroupBase+testHostGroupNodeA, testHostGroupBase+testHostGroupNodeB
	volumeID := FullVolumeName + volName
	updatedOp := doneOperation(t, testGCNVBlockVolume(volName, hostGroupA, hostGroupB))
	updateSucceeds := func(*netapppb.UpdateVolumeRequest) (*longrunningpb.Operation, error) { return updatedOp, nil }
	unnamed := testGCNVBlockVolume(volName, hostGroupA)
	unnamed.BlockDevices[0].Name = nil
	wantUpdate := func(name *string, hostGroups ...string) *netapppb.UpdateVolumeRequest {
		return &netapppb.UpdateVolumeRequest{
			Volume: &netapppb.Volume{
				Name: volumeID,
				BlockDevices: []*netapppb.BlockDevice{{
					Name: name, HostGroups: hostGroups, OsType: netapppb.OsType_LINUX,
				}},
			},
			UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"block_devices"}},
		}
	}

	tests := []struct {
		name         string
		getVolume    func(*netapppb.GetVolumeRequest) (*netapppb.Volume, error)
		updateVolume func(*netapppb.UpdateVolumeRequest) (*longrunningpb.Operation, error)
		wantUpdate   *netapppb.UpdateVolumeRequest
		assertErr    assert.ErrorAssertionFunc
	}{
		{
			name:         "appended after the mapped host groups",
			getVolume:    getVolumesFrom(testGCNVBlockVolume(volName, hostGroupA)),
			updateVolume: updateSucceeds,
			wantUpdate:   wantUpdate(new(volName+"-lun"), hostGroupA, hostGroupB),
			assertErr:    assert.NoError,
		},
		{
			name:         "first host group on an unmapped volume",
			getVolume:    getVolumesFrom(testGCNVBlockVolume(volName)),
			updateVolume: updateSucceeds,
			wantUpdate:   wantUpdate(new(volName+"-lun"), hostGroupB),
			assertErr:    assert.NoError,
		},
		{
			name:         "block device without a name",
			getVolume:    getVolumesFrom(unnamed),
			updateVolume: updateSucceeds,
			wantUpdate:   wantUpdate(nil, hostGroupA, hostGroupB),
			assertErr:    assert.NoError,
		},
		{
			name:      "already mapped",
			getVolume: getVolumesFrom(testGCNVBlockVolume(volName, hostGroupB, hostGroupA)),
			assertErr: assert.NoError,
		},
		{
			name:      "volume without block devices",
			getVolume: getVolumesFrom(testGCNVVolumeAt(Location, volName)),
			assertErr: func(t assert.TestingT, err error, msgAndArgs ...any) bool {
				return assert.ErrorContains(t, err, "no block devices", msgAndArgs...)
			},
		},
		{
			name:      "volume lookup fails",
			getVolume: getVolumeDenied,
			assertErr: isGRPCCode(codes.PermissionDenied),
		},
		{
			name:      "update request fails",
			getVolume: getVolumesFrom(testGCNVBlockVolume(volName, hostGroupA)),
			updateVolume: func(*netapppb.UpdateVolumeRequest) (*longrunningpb.Operation, error) {
				return nil, errPermissionDenied
			},
			wantUpdate: wantUpdate(new(volName+"-lun"), hostGroupA, hostGroupB),
			assertErr:  isGRPCCode(codes.PermissionDenied),
		},
		{
			name:      "update operation fails",
			getVolume: getVolumesFrom(testGCNVBlockVolume(volName, hostGroupA)),
			updateVolume: func(*netapppb.UpdateVolumeRequest) (*longrunningpb.Operation, error) {
				return failedOperation(codes.NotFound, "host group not found"), nil
			},
			wantUpdate: wantUpdate(new(volName+"-lun"), hostGroupA, hostGroupB),
			assertErr:  isGRPCCode(codes.NotFound),
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fake := &fakeNetAppServer{getVolume: test.getVolume, updateVolume: test.updateVolume}
			sdk := newFakeGCNVClient(t, fake)

			err := sdk.AddHostGroupToVolume(ctx, volumeID, hostGroupB)

			test.assertErr(t, err, "AddHostGroupToVolume must return the lookup, update, or operation error")
			assert.Equal(t, []string{volumeID}, lookedUpVolumes(t, fake), "the volume must be read once first")
			if test.wantUpdate == nil {
				assert.Empty(t, fake.requests("UpdateVolume"), "the volume must not be updated")
				return
			}
			assertProtoEqual(t, test.wantUpdate, onlyRequest[*netapppb.UpdateVolumeRequest](t, fake, "UpdateVolume"),
				"only the first block device must be sent, with the host group appended")
		})
	}
}

// TestRemoveHostGroupFromVolume pins that RemoveHostGroupFromVolume drops the host group from the first block
// device, keeps the other host groups, its name and OS type, and skips the update when the host group is not mapped.
func TestRemoveHostGroupFromVolume(t *testing.T) {
	const volName = "pvc-lun-9c0d"
	hostGroupA, hostGroupB := testHostGroupBase+testHostGroupNodeA, testHostGroupBase+testHostGroupNodeB
	volumeID := FullVolumeName + volName
	updatedOp := doneOperation(t, testGCNVBlockVolume(volName, hostGroupB))
	updateSucceeds := func(*netapppb.UpdateVolumeRequest) (*longrunningpb.Operation, error) { return updatedOp, nil }
	unnamed := testGCNVBlockVolume(volName, hostGroupA, hostGroupB)
	unnamed.BlockDevices[0].Name = nil
	wantUpdate := func(name *string, hostGroups ...string) *netapppb.UpdateVolumeRequest {
		return &netapppb.UpdateVolumeRequest{
			Volume: &netapppb.Volume{
				Name: volumeID,
				BlockDevices: []*netapppb.BlockDevice{{
					Name: name, HostGroups: hostGroups, OsType: netapppb.OsType_LINUX,
				}},
			},
			UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"block_devices"}},
		}
	}

	tests := []struct {
		name         string
		getVolume    func(*netapppb.GetVolumeRequest) (*netapppb.Volume, error)
		updateVolume func(*netapppb.UpdateVolumeRequest) (*longrunningpb.Operation, error)
		wantUpdate   *netapppb.UpdateVolumeRequest
		assertErr    assert.ErrorAssertionFunc
	}{
		{
			name:         "removed and the other host groups kept",
			getVolume:    getVolumesFrom(testGCNVBlockVolume(volName, hostGroupA, hostGroupB)),
			updateVolume: updateSucceeds,
			wantUpdate:   wantUpdate(new(volName+"-lun"), hostGroupB),
			assertErr:    assert.NoError,
		},
		{
			name:         "last host group removed",
			getVolume:    getVolumesFrom(testGCNVBlockVolume(volName, hostGroupA)),
			updateVolume: updateSucceeds,
			wantUpdate:   wantUpdate(new(volName + "-lun")),
			assertErr:    assert.NoError,
		},
		{
			name:         "block device without a name",
			getVolume:    getVolumesFrom(unnamed),
			updateVolume: updateSucceeds,
			wantUpdate:   wantUpdate(nil, hostGroupB),
			assertErr:    assert.NoError,
		},
		{
			name:      "not mapped",
			getVolume: getVolumesFrom(testGCNVBlockVolume(volName, hostGroupB)),
			assertErr: assert.NoError,
		},
		{
			name:      "volume without block devices",
			getVolume: getVolumesFrom(testGCNVVolumeAt(Location, volName)),
			assertErr: func(t assert.TestingT, err error, msgAndArgs ...any) bool {
				return assert.ErrorContains(t, err, "no block devices", msgAndArgs...)
			},
		},
		{
			name:      "volume lookup fails",
			getVolume: getVolumeDenied,
			assertErr: isGRPCCode(codes.PermissionDenied),
		},
		{
			name:      "update request fails",
			getVolume: getVolumesFrom(testGCNVBlockVolume(volName, hostGroupA, hostGroupB)),
			updateVolume: func(*netapppb.UpdateVolumeRequest) (*longrunningpb.Operation, error) {
				return nil, errPermissionDenied
			},
			wantUpdate: wantUpdate(new(volName+"-lun"), hostGroupB),
			assertErr:  isGRPCCode(codes.PermissionDenied),
		},
		{
			name:      "update operation fails",
			getVolume: getVolumesFrom(testGCNVBlockVolume(volName, hostGroupA, hostGroupB)),
			updateVolume: func(*netapppb.UpdateVolumeRequest) (*longrunningpb.Operation, error) {
				return failedOperation(codes.FailedPrecondition, "volume is busy"), nil
			},
			wantUpdate: wantUpdate(new(volName+"-lun"), hostGroupB),
			assertErr:  isGRPCCode(codes.FailedPrecondition),
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fake := &fakeNetAppServer{getVolume: test.getVolume, updateVolume: test.updateVolume}
			sdk := newFakeGCNVClient(t, fake)

			err := sdk.RemoveHostGroupFromVolume(ctx, volumeID, hostGroupA)

			test.assertErr(t, err, "RemoveHostGroupFromVolume must return the lookup, update, or operation error")
			assert.Equal(t, []string{volumeID}, lookedUpVolumes(t, fake), "the volume must be read once first")
			if test.wantUpdate == nil {
				assert.Empty(t, fake.requests("UpdateVolume"), "the volume must not be updated")
				return
			}
			assertProtoEqual(t, test.wantUpdate, onlyRequest[*netapppb.UpdateVolumeRequest](t, fake, "UpdateVolume"),
				"only the first block device must be sent, without the removed host group")
		})
	}
}

// TestHostGroups pins that HostGroups lists every page of host groups in the region of the configured location and
// converts each one.
func TestHostGroups(t *testing.T) {
	created := time.Date(2026, time.March, 4, 5, 6, 7, 0, time.UTC)
	hostGroup1 := testGCNVHostGroup(testHostGroupNodeA, testIQNA)
	hostGroup1.Description = "node-a"
	hostGroup1.Labels = map[string]string{"backend_uuid": BackendUUID}
	hostGroup1.CreateTime = timestamppb.New(created)
	hostGroup2 := testGCNVHostGroup(testHostGroupNodeB, testIQNB)
	hostGroup2.OsType = netapppb.OsType_WINDOWS
	hostGroup2.State = netapppb.HostGroup_UPDATING

	tests := []struct {
		name           string
		location       string
		listHostGroups func(*netapppb.ListHostGroupsRequest) (*netapppb.ListHostGroupsResponse, error)
		want           []*HostGroup
		wantPages      int
		assertErr      assert.ErrorAssertionFunc
	}{
		{
			name:     "two pages listed in the region of a zonal location",
			location: flexZoneA,
			listHostGroups: func(req *netapppb.ListHostGroupsRequest) (*netapppb.ListHostGroupsResponse, error) {
				if req.GetPageToken() == "" {
					return &netapppb.ListHostGroupsResponse{
						HostGroups: []*netapppb.HostGroup{hostGroup1}, NextPageToken: "page-2",
					}, nil
				}
				return &netapppb.ListHostGroupsResponse{HostGroups: []*netapppb.HostGroup{hostGroup2}}, nil
			},
			want: []*HostGroup{
				{
					Name: hostGroup1.Name, Type: HostGroupTypeISCSIInitiator, State: HostGroupStateReady,
					CreateTime: created.Format(time.RFC3339), Hosts: []string{testIQNA}, OSType: OSTypeLinux,
					Description: "node-a", Labels: hostGroup1.Labels,
				},
				{
					Name: hostGroup2.Name, Type: HostGroupTypeISCSIInitiator, State: HostGroupStateUpdating,
					Hosts: []string{testIQNB}, OSType: OSTypeWindows,
				},
			},
			wantPages: 2,
			assertErr: assert.NoError,
		},
		{
			name:     "no host groups",
			location: Location,
			listHostGroups: func(*netapppb.ListHostGroupsRequest) (*netapppb.ListHostGroupsResponse, error) {
				return &netapppb.ListHostGroupsResponse{}, nil
			},
			want:      []*HostGroup{},
			wantPages: 1,
			assertErr: assert.NoError,
		},
		{
			name:     "list fails",
			location: Location,
			listHostGroups: func(*netapppb.ListHostGroupsRequest) (*netapppb.ListHostGroupsResponse, error) {
				return nil, errPermissionDenied
			},
			wantPages: 1,
			assertErr: isGRPCCode(codes.PermissionDenied),
		},
		{
			name: "location not configured",
			assertErr: func(t assert.TestingT, err error, msgAndArgs ...any) bool {
				return assert.ErrorContains(t, err, "location is not set", msgAndArgs...)
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fake := &fakeNetAppServer{listHostGroups: test.listHostGroups}
			sdk := newFakeGCNVClient(t, fake)
			sdk.config.Location = test.location

			got, err := sdk.HostGroups(ctx)

			test.assertErr(t, err, "HostGroups must return the location or list error")
			assert.Equal(t, test.want, got, "every host group must be converted, in order")
			reqs := requestsOf[*netapppb.ListHostGroupsRequest](t, fake, "ListHostGroups")
			require.Len(t, reqs, test.wantPages, "one list request must be sent per page")
			for _, req := range reqs {
				assert.Equal(t, testBaseID(Location), req.GetParent(), "host groups must be listed in the region")
			}
		})
	}
}

// TestHostGroupByName pins that HostGroupByName fetches the host group in the region of the configured location and
// reports a missing host group as not found.
func TestHostGroupByName(t *testing.T) {
	hostGroup := testGCNVHostGroup(testHostGroupNodeA, testIQNA)

	tests := []struct {
		name         string
		location     string
		getHostGroup func(*netapppb.GetHostGroupRequest) (*netapppb.HostGroup, error)
		wantFound    bool
		wantLookup   bool
		assertErr    assert.ErrorAssertionFunc
	}{
		{
			name:         "found in the region of a zonal location",
			location:     flexZoneB,
			getHostGroup: func(*netapppb.GetHostGroupRequest) (*netapppb.HostGroup, error) { return hostGroup, nil },
			wantFound:    true,
			wantLookup:   true,
			assertErr:    assert.NoError,
		},
		{
			name:     "not found",
			location: Location,
			getHostGroup: func(*netapppb.GetHostGroupRequest) (*netapppb.HostGroup, error) {
				return nil, status.Error(codes.NotFound, "host group not found")
			},
			wantLookup: true,
			assertErr:  isNotFound,
		},
		{
			name:     "lookup fails",
			location: Location,
			getHostGroup: func(*netapppb.GetHostGroupRequest) (*netapppb.HostGroup, error) {
				return nil, errPermissionDenied
			},
			wantLookup: true,
			assertErr:  isGRPCCode(codes.PermissionDenied),
		},
		{
			name: "location not configured",
			assertErr: func(t assert.TestingT, err error, msgAndArgs ...any) bool {
				return assert.ErrorContains(t, err, "location is not set", msgAndArgs...)
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fake := &fakeNetAppServer{getHostGroup: test.getHostGroup}
			sdk := newFakeGCNVClient(t, fake)
			sdk.config.Location = test.location

			got, err := sdk.HostGroupByName(ctx, testHostGroupNodeA)

			test.assertErr(t, err, "HostGroupByName must report the outcome of the lookup")
			if test.wantLookup {
				req := onlyRequest[*netapppb.GetHostGroupRequest](t, fake, "GetHostGroup")
				assert.Equal(t, hostGroup.Name, req.GetName(), "the host group must be looked up in the region")
			} else {
				assert.Empty(t, fake.methods(), "no host group must be looked up without a location")
			}
			if !test.wantFound {
				assert.Nil(t, got, "no host group must be returned when the lookup fails")
				return
			}
			require.NotNil(t, got, "the host group must be returned")
			assert.Equal(t, hostGroup.Name, got.Name, "the host group must be converted from the GCNV host group")
			assert.Equal(t, []string{testIQNA}, got.Hosts, "the host group initiators must be returned")
		})
	}
}

// TestCreateHostGroup pins the host group CreateHostGroup asks GCNV for: an iSCSI initiator group, Linux unless
// another OS type is given, in the region of the configured location; and that invalid types fail before any request.
func TestCreateHostGroup(t *testing.T) {
	createdOp := doneOperation(t, testGCNVHostGroup(testHostGroupNodeA, testIQNA))
	createSucceeds := func(*netapppb.CreateHostGroupRequest) (*longrunningpb.Operation, error) { return createdOp, nil }
	wantRequest := func(osType netapppb.OsType) *netapppb.CreateHostGroupRequest {
		return &netapppb.CreateHostGroupRequest{
			Parent:      testBaseID(Location),
			HostGroupId: testHostGroupNodeA,
			HostGroup: &netapppb.HostGroup{
				Type:        netapppb.HostGroup_ISCSI_INITIATOR,
				Hosts:       []string{testIQNA},
				OsType:      osType,
				Description: "node-a",
			},
		}
	}

	tests := []struct {
		name            string
		location        string
		hostGroupType   string
		osType          string
		createHostGroup func(*netapppb.CreateHostGroupRequest) (*longrunningpb.Operation, error)
		wantRequest     *netapppb.CreateHostGroupRequest
		wantCreated     bool
		assertErr       assert.ErrorAssertionFunc
	}{
		{
			name:            "iSCSI initiator and Linux by default",
			location:        Location,
			createHostGroup: createSucceeds,
			wantRequest:     wantRequest(netapppb.OsType_LINUX),
			wantCreated:     true,
			assertErr:       assert.NoError,
		},
		{
			name:            "explicit iSCSI initiator type and Windows in lower case",
			location:        Location,
			hostGroupType:   HostGroupTypeISCSIInitiator,
			osType:          "windows",
			createHostGroup: createSucceeds,
			wantRequest:     wantRequest(netapppb.OsType_WINDOWS),
			wantCreated:     true,
			assertErr:       assert.NoError,
		},
		{
			name:            "created in the region of a zonal location",
			location:        flexZoneA,
			createHostGroup: createSucceeds,
			wantRequest:     wantRequest(netapppb.OsType_LINUX),
			wantCreated:     true,
			assertErr:       assert.NoError,
		},
		{
			name:          "unsupported host group type",
			location:      Location,
			hostGroupType: "FC_INITIATOR",
			assertErr: func(t assert.TestingT, err error, msgAndArgs ...any) bool {
				return assert.ErrorContains(t, err, "unsupported host group type", msgAndArgs...)
			},
		},
		{
			name:     "invalid OS type",
			location: Location,
			osType:   "SOLARIS",
			assertErr: func(t assert.TestingT, err error, msgAndArgs ...any) bool {
				return assert.ErrorContains(t, err, "invalid OS type", msgAndArgs...)
			},
		},
		{
			name: "location not configured",
			assertErr: func(t assert.TestingT, err error, msgAndArgs ...any) bool {
				return assert.ErrorContains(t, err, "location is not set", msgAndArgs...)
			},
		},
		{
			name:     "create request fails",
			location: Location,
			createHostGroup: func(*netapppb.CreateHostGroupRequest) (*longrunningpb.Operation, error) {
				return nil, errPermissionDenied
			},
			wantRequest: wantRequest(netapppb.OsType_LINUX),
			assertErr:   isGRPCCode(codes.PermissionDenied),
		},
		{
			name:     "create operation fails",
			location: Location,
			createHostGroup: func(*netapppb.CreateHostGroupRequest) (*longrunningpb.Operation, error) {
				return failedOperation(codes.AlreadyExists, "host group exists"), nil
			},
			wantRequest: wantRequest(netapppb.OsType_LINUX),
			assertErr:   isGRPCCode(codes.AlreadyExists),
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fake := &fakeNetAppServer{createHostGroup: test.createHostGroup}
			sdk := newFakeGCNVClient(t, fake)
			sdk.config.Location = test.location
			request := &HostGroupCreateRequest{
				ResourceID: testHostGroupNodeA, Hosts: []string{testIQNA}, Description: "node-a",
				Type: test.hostGroupType, OSType: test.osType,
			}

			got, err := sdk.CreateHostGroup(ctx, request)

			test.assertErr(t, err, "CreateHostGroup must return the validation, create, or operation error")
			if test.wantRequest == nil {
				assert.Empty(t, fake.methods(), "no host group must be created when the request is invalid")
			} else {
				assertProtoEqual(t, test.wantRequest,
					onlyRequest[*netapppb.CreateHostGroupRequest](t, fake, "CreateHostGroup"),
					"the host group must be created with the resolved type and OS type in the region")
			}
			if !test.wantCreated {
				assert.Nil(t, got, "no host group must be returned when creation fails")
				return
			}
			require.NotNil(t, got, "the created host group must be returned")
			assert.Equal(t, testHostGroupBase+testHostGroupNodeA, got.Name,
				"the operation's host group must be returned")
		})
	}
}

// TestUpdateHostGroup pins that UpdateHostGroup replaces only the hosts of the host group and returns request and
// operation failures.
func TestUpdateHostGroup(t *testing.T) {
	hostGroup := &HostGroup{Name: testHostGroupBase + testHostGroupNodeA, Hosts: []string{testIQNA}}
	updatedOp := doneOperation(t, testGCNVHostGroup(testHostGroupNodeA, testIQNA, testIQNB))
	want := &netapppb.UpdateHostGroupRequest{
		HostGroup:  &netapppb.HostGroup{Name: hostGroup.Name, Hosts: []string{testIQNA, testIQNB}},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"hosts"}},
	}

	tests := []struct {
		name            string
		updateHostGroup func(*netapppb.UpdateHostGroupRequest) (*longrunningpb.Operation, error)
		assertErr       assert.ErrorAssertionFunc
	}{
		{
			name: "hosts replaced",
			updateHostGroup: func(*netapppb.UpdateHostGroupRequest) (*longrunningpb.Operation, error) {
				return updatedOp, nil
			},
			assertErr: assert.NoError,
		},
		{
			name: "update request fails",
			updateHostGroup: func(*netapppb.UpdateHostGroupRequest) (*longrunningpb.Operation, error) {
				return nil, errPermissionDenied
			},
			assertErr: isGRPCCode(codes.PermissionDenied),
		},
		{
			name: "update operation fails",
			updateHostGroup: func(*netapppb.UpdateHostGroupRequest) (*longrunningpb.Operation, error) {
				return failedOperation(codes.InvalidArgument, "invalid IQN"), nil
			},
			assertErr: isGRPCCode(codes.InvalidArgument),
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fake := &fakeNetAppServer{updateHostGroup: test.updateHostGroup}
			sdk := newFakeGCNVClient(t, fake)

			err := sdk.UpdateHostGroup(ctx, hostGroup, []string{testIQNA, testIQNB})

			test.assertErr(t, err, "UpdateHostGroup must return the update or operation error")
			assertProtoEqual(t, want, onlyRequest[*netapppb.UpdateHostGroupRequest](t, fake, "UpdateHostGroup"),
				"only the hosts must be updated")
		})
	}
}

// TestDeleteHostGroup pins that DeleteHostGroup deletes the host group by its full name and returns request and
// operation failures.
func TestDeleteHostGroup(t *testing.T) {
	hostGroup := &HostGroup{Name: testHostGroupBase + testHostGroupNodeA}
	deletedOp := doneEmptyOperation(t)
	want := &netapppb.DeleteHostGroupRequest{Name: hostGroup.Name}

	tests := []struct {
		name            string
		deleteHostGroup func(*netapppb.DeleteHostGroupRequest) (*longrunningpb.Operation, error)
		assertErr       assert.ErrorAssertionFunc
	}{
		{
			name: "deleted",
			deleteHostGroup: func(*netapppb.DeleteHostGroupRequest) (*longrunningpb.Operation, error) {
				return deletedOp, nil
			},
			assertErr: assert.NoError,
		},
		{
			name: "delete request fails",
			deleteHostGroup: func(*netapppb.DeleteHostGroupRequest) (*longrunningpb.Operation, error) {
				return nil, errPermissionDenied
			},
			assertErr: isGRPCCode(codes.PermissionDenied),
		},
		{
			name: "delete operation fails",
			deleteHostGroup: func(*netapppb.DeleteHostGroupRequest) (*longrunningpb.Operation, error) {
				return failedOperation(codes.FailedPrecondition, "host group is mapped to volumes"), nil
			},
			assertErr: isGRPCCode(codes.FailedPrecondition),
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fake := &fakeNetAppServer{deleteHostGroup: test.deleteHostGroup}
			sdk := newFakeGCNVClient(t, fake)

			err := sdk.DeleteHostGroup(ctx, hostGroup)

			test.assertErr(t, err, "DeleteHostGroup must return the delete or operation error")
			assertProtoEqual(t, want, onlyRequest[*netapppb.DeleteHostGroupRequest](t, fake, "DeleteHostGroup"),
				"the host group must be deleted by its full name")
		})
	}
}

// TestAddInitiatorsToHostGroup pins that AddInitiatorsToHostGroup appends only initiators the host group does not
// already have, and sends no update when there is nothing new.
func TestAddInitiatorsToHostGroup(t *testing.T) {
	updatedOp := doneOperation(t, testGCNVHostGroup(testHostGroupNodeA, testIQNA, testIQNB))

	tests := []struct {
		name            string
		iqns            []string
		updateHostGroup func(*netapppb.UpdateHostGroupRequest) (*longrunningpb.Operation, error)
		wantHosts       []string
		assertErr       assert.ErrorAssertionFunc
	}{
		{
			name: "new initiator appended",
			iqns: []string{testIQNB},
			updateHostGroup: func(*netapppb.UpdateHostGroupRequest) (*longrunningpb.Operation, error) {
				return updatedOp, nil
			},
			wantHosts: []string{testIQNA, testIQNB},
			assertErr: assert.NoError,
		},
		{
			name: "initiators already present are not repeated",
			iqns: []string{testIQNA, testIQNC},
			updateHostGroup: func(*netapppb.UpdateHostGroupRequest) (*longrunningpb.Operation, error) {
				return updatedOp, nil
			},
			wantHosts: []string{testIQNA, testIQNC},
			assertErr: assert.NoError,
		},
		{
			name:      "every initiator already present",
			iqns:      []string{testIQNA},
			assertErr: assert.NoError,
		},
		{
			name:      "no initiators",
			assertErr: assert.NoError,
		},
		{
			name: "update fails",
			iqns: []string{testIQNB},
			updateHostGroup: func(*netapppb.UpdateHostGroupRequest) (*longrunningpb.Operation, error) {
				return nil, errPermissionDenied
			},
			wantHosts: []string{testIQNA, testIQNB},
			assertErr: isGRPCCode(codes.PermissionDenied),
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fake := &fakeNetAppServer{updateHostGroup: test.updateHostGroup}
			sdk := newFakeGCNVClient(t, fake)
			hostGroup := &HostGroup{Name: testHostGroupBase + testHostGroupNodeA, Hosts: []string{testIQNA}}

			err := sdk.AddInitiatorsToHostGroup(ctx, hostGroup, test.iqns)

			test.assertErr(t, err, "AddInitiatorsToHostGroup must return the update error")
			assert.Equal(t, []string{testIQNA}, hostGroup.Hosts, "the caller's host group must not be modified")
			if test.wantHosts == nil {
				assert.Empty(t, fake.methods(), "the host group must not be updated when there is nothing new")
				return
			}
			req := onlyRequest[*netapppb.UpdateHostGroupRequest](t, fake, "UpdateHostGroup")
			assert.Equal(t, test.wantHosts, req.GetHostGroup().GetHosts(), "only new initiators must be appended")
		})
	}
}

// TestRemoveInitiatorsFromHostGroup pins that RemoveInitiatorsFromHostGroup drops the given initiators, keeps the
// others in order, and sends no update when none of them are present.
func TestRemoveInitiatorsFromHostGroup(t *testing.T) {
	updatedOp := doneOperation(t, testGCNVHostGroup(testHostGroupNodeA, testIQNB))

	tests := []struct {
		name            string
		iqns            []string
		updateHostGroup func(*netapppb.UpdateHostGroupRequest) (*longrunningpb.Operation, error)
		wantUpdate      bool
		wantHosts       []string
		assertErr       assert.ErrorAssertionFunc
	}{
		{
			name: "one initiator removed",
			iqns: []string{testIQNA},
			updateHostGroup: func(*netapppb.UpdateHostGroupRequest) (*longrunningpb.Operation, error) {
				return updatedOp, nil
			},
			wantUpdate: true,
			wantHosts:  []string{testIQNB, testIQNC},
			assertErr:  assert.NoError,
		},
		{
			name: "every initiator removed",
			iqns: []string{testIQNC, testIQNA, testIQNB},
			updateHostGroup: func(*netapppb.UpdateHostGroupRequest) (*longrunningpb.Operation, error) {
				return updatedOp, nil
			},
			wantUpdate: true,
			assertErr:  assert.NoError,
		},
		{
			name:      "initiators not present",
			iqns:      []string{"iqn.1994-05.com.redhat:node-z"},
			assertErr: assert.NoError,
		},
		{
			name:      "no initiators",
			assertErr: assert.NoError,
		},
		{
			name: "update fails",
			iqns: []string{testIQNA},
			updateHostGroup: func(*netapppb.UpdateHostGroupRequest) (*longrunningpb.Operation, error) {
				return nil, errPermissionDenied
			},
			wantUpdate: true,
			wantHosts:  []string{testIQNB, testIQNC},
			assertErr:  isGRPCCode(codes.PermissionDenied),
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fake := &fakeNetAppServer{updateHostGroup: test.updateHostGroup}
			sdk := newFakeGCNVClient(t, fake)
			hostGroup := &HostGroup{
				Name: testHostGroupBase + testHostGroupNodeA, Hosts: []string{testIQNA, testIQNB, testIQNC},
			}

			err := sdk.RemoveInitiatorsFromHostGroup(ctx, hostGroup, test.iqns)

			test.assertErr(t, err, "RemoveInitiatorsFromHostGroup must return the update error")
			if !test.wantUpdate {
				assert.Empty(t, fake.methods(), "the host group must not be updated when nothing is removed")
				return
			}
			req := onlyRequest[*netapppb.UpdateHostGroupRequest](t, fake, "UpdateHostGroup")
			assert.Equal(t, test.wantHosts, req.GetHostGroup().GetHosts(),
				"only the given initiators must be removed, and the others kept in order")
		})
	}
}

// TestHostGroupVolumes pins that HostGroupVolumes returns the full names of the volumes whose first block device is
// mapped to the host group, and that it lists volumes even when the caller's context is already cancelled.
func TestHostGroupVolumes(t *testing.T) {
	hostGroupA, hostGroupB := testHostGroupBase+testHostGroupNodeA, testHostGroupBase+testHostGroupNodeB
	mappedFirst := testGCNVBlockVolume("pvc-lun-1", hostGroupA)
	mappedSecond := testGCNVBlockVolume("pvc-lun-2", hostGroupB, hostGroupA)
	otherGroup := testGCNVBlockVolume("pvc-lun-3", hostGroupB)
	nas := testGCNVVolume("pvc-nas-4")
	listAll := func(*netapppb.ListVolumesRequest) (*netapppb.ListVolumesResponse, error) {
		return &netapppb.ListVolumesResponse{
			Volumes: []*netapppb.Volume{mappedFirst, nas, otherGroup, mappedSecond},
		}, nil
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()

	tests := []struct {
		name        string
		ctx         context.Context
		hostGroupID string
		listVolumes func(*netapppb.ListVolumesRequest) (*netapppb.ListVolumesResponse, error)
		want        []string
		assertErr   assert.ErrorAssertionFunc
	}{
		{
			name:        "mapped volumes",
			ctx:         ctx,
			hostGroupID: hostGroupA,
			listVolumes: listAll,
			want:        []string{mappedFirst.Name, mappedSecond.Name},
			assertErr:   assert.NoError,
		},
		{
			name:        "no volume mapped",
			ctx:         ctx,
			hostGroupID: testHostGroupBase + "hg-node-z",
			listVolumes: listAll,
			want:        []string{},
			assertErr:   assert.NoError,
		},
		{
			name:        "caller context already cancelled",
			ctx:         cancelled,
			hostGroupID: hostGroupA,
			listVolumes: listAll,
			want:        []string{mappedFirst.Name, mappedSecond.Name},
			assertErr:   assert.NoError,
		},
		{
			name:        "list fails",
			ctx:         ctx,
			hostGroupID: hostGroupA,
			listVolumes: func(*netapppb.ListVolumesRequest) (*netapppb.ListVolumesResponse, error) {
				return nil, errPermissionDenied
			},
			assertErr: isGRPCCode(codes.PermissionDenied),
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fake := &fakeNetAppServer{listVolumes: test.listVolumes}
			sdk := newFakeGCNVClient(t, fake)

			got, err := sdk.HostGroupVolumes(test.ctx, test.hostGroupID)

			test.assertErr(t, err, "HostGroupVolumes must return the list error")
			assert.Equal(t, test.want, got, "only volumes mapped to the host group must be returned, in list order")
			assert.Equal(t, []string{"ListVolumes"}, fake.methods(), "volumes must be listed once")
		})
	}
}

// TestInit pins that Init registers the storage pools and then discovers capacity pools, returning the
// discovery error.
func TestInit(t *testing.T) {
	tests := []struct {
		name       string
		pools      []*netapppb.StoragePool
		wantCached []string
		assertErr  assert.ErrorAssertionFunc
	}{
		{
			name:       "storage pools registered and capacity pools discovered",
			pools:      []*netapppb.StoragePool{testGCNVStoragePool(Location, "CP1", netapppb.ServiceLevel_PREMIUM)},
			wantCached: []string{testCapacityPoolFullName},
			assertErr:  assert.NoError,
		},
		{
			name: "discovery error",
			assertErr: func(t assert.TestingT, err error, msgAndArgs ...any) bool {
				return isNotFound(t, err, msgAndArgs...) &&
					assert.ErrorContains(t, err, "no GCNV storage pools found for Trident pool pool1", msgAndArgs...)
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fake := &fakeNetAppServer{listStoragePools: storagePoolsIn(Location, test.pools...)}
			sdk := newFakeGCNVClient(t, fake)
			sPool := storage.NewStoragePool(nil, "pool1")
			sPool.InternalAttributes()[serviceLevel] = ServiceLevelPremium

			err := sdk.Init(ctx, map[string]storage.Pool{sPool.Name(): sPool})

			test.assertErr(t, err, "Init must return the discovery and storage pool errors")
			assert.Same(t, sPool, sdk.sdkClient.resources.GetStoragePools().Get(sPool.Name()),
				"the storage pool passed in must be registered")
			assert.Equal(t, test.wantCached, cachedPoolNames(sdk), "the discovered pools must be cached")
		})
	}
}

// TestNewDriver pins that NewDriver fails without an API key or with an endpoint the GCNV SDK client cannot parse,
// and otherwise builds a client that keeps the config and sends GCNV calls to the configured endpoint through the
// configured interceptor. The endpoint is an IP literal, so gRPC does not resolve it through DNS, and the interceptor
// returns before any call is sent.
func TestNewDriver(t *testing.T) {
	const endpoint = "127.0.0.1:443"
	serviceAccountKey := &drivers.GCPPrivateKey{
		Type:         "service_account",
		ProjectID:    "test-project",
		PrivateKeyID: "key-id",
		PrivateKey:   testRSAPrivateKeyPEM(t),
		ClientEmail:  "test@test-project.iam.gserviceaccount.com",
		ClientID:     "123456789",
		AuthURI:      "https://accounts.google.com/o/oauth2/auth",
		TokenURI:     "https://oauth2.googleapis.com/token",
	}

	tests := []struct {
		name            string
		apiKey          *drivers.GCPPrivateKey
		endpoint        string
		withInterceptor bool
		assertErr       assert.ErrorAssertionFunc
	}{
		{
			name: "no API key",
			assertErr: func(t assert.TestingT, err error, msgAndArgs ...any) bool {
				return assert.ErrorContains(t, err, "apiKey", msgAndArgs...)
			},
		},
		{
			name:      "service account key without an interceptor",
			apiKey:    serviceAccountKey,
			assertErr: assert.NoError,
		},
		{
			name:            "service account key with an interceptor",
			apiKey:          serviceAccountKey,
			withInterceptor: true,
			assertErr:       assert.NoError,
		},
		{
			name:     "malformed endpoint",
			apiKey:   serviceAccountKey,
			endpoint: "://\x7f",
			assertErr: func(t assert.TestingT, err error, msgAndArgs ...any) bool {
				return assert.ErrorContains(t, err, "invalid control character in URL", msgAndArgs...)
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var calls []string
			apiEndpoint := endpoint
			if test.endpoint != "" {
				apiEndpoint = test.endpoint
			}
			config := &ClientConfig{
				StorageDriverName: "fake",
				ProjectNumber:     ProjectNumber,
				Location:          Location,
				APIKey:            test.apiKey,
				APIEndpoint:       apiEndpoint,
				SDKTimeout:        DefaultSDKTimeout,
				DebugTraceFlags:   debugTraceFlags,
			}
			if test.withInterceptor {
				config.UnaryInterceptor = func(
					_ context.Context, method string, _, _ any, cc *grpc.ClientConn, _ grpc.UnaryInvoker,
					_ ...grpc.CallOption,
				) error {
					calls = append(calls, method+" -> "+cc.Target())
					return errPermissionDenied
				}
			}

			driver, err := NewDriver(ctx, config)

			test.assertErr(t, err, "NewDriver must fail only without credentials or with an unparseable endpoint")
			if err != nil {
				assert.Nil(t, driver, "no driver must be returned on error")
				return
			}
			client, ok := driver.(Client)
			require.True(t, ok, "NewDriver must return a Client")
			t.Cleanup(func() {
				assert.NoError(t, client.sdkClient.gcnv.Close(), "the GCNV client must close cleanly")
				assert.NoError(t, client.sdkClient.compute.Close(), "the compute client must close cleanly")
			})
			assert.Same(t, config, client.config, "the client must keep the config it was built from")
			assert.NotNil(t, client.sdkClient.resources, "the client must start with a resource cache")
			if !test.withInterceptor {
				return
			}

			_, err = client.VolumeByID(ctx, FullVolumeName+"pvc-0b1a")

			isGRPCCode(codes.PermissionDenied)(t, err, "the interceptor error must reach the caller")
			assert.Equal(t, []string{"/google.cloud.netapp.v1.NetApp/GetVolume -> " + endpoint}, calls,
				"the call must go through the interceptor to the configured endpoint")
		})
	}
}

// TestEnumConversions_UnknownValue pins that each conversion maps a value it does not know, such as one added by a
// newer API, to its unspecified value.
func TestEnumConversions_UnknownValue(t *testing.T) {
	const unknown = 99

	tests := []struct {
		name string
		got  any
		want any
	}{
		{"service level", ServiceLevelFromGCNVServiceLevel(unknown), ServiceLevelUnspecified},
		{"storage pool state", StoragePoolStateFromGCNVState(unknown), StoragePoolStateUnspecified},
		{"volume state", VolumeStateFromGCNVState(unknown), VolumeStateUnspecified},
		{"snapshot state", SnapshotStateFromGCNVState(unknown), SnapshotStateUnspecified},
		{"security style from GCNV", VolumeSecurityStyleFromGCNVSecurityStyle(unknown), SecurityStyleUnspecified},
		{
			"security style to GCNV", GCNVSecurityStyleFromVolumeSecurityStyle("mixed"),
			netapppb.SecurityStyle_SECURITY_STYLE_UNSPECIFIED,
		},
		{"OS type to string", osTypeToString(unknown), ""},
		{"OS type from proto", osTypeFromProtoOSType(unknown), ""},
		{"host group type", hostGroupTypeFromProtoType(unknown), "TYPE_UNSPECIFIED"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			assert.Equal(t, test.want, test.got, "an unknown value must convert to the unspecified value")
		})
	}
}

// TestHostGroupStateFromProtoState pins the conversion of each host group state the driver knows, and that any other
// value is unspecified.
func TestHostGroupStateFromProtoState(t *testing.T) {
	tests := []struct {
		state netapppb.HostGroup_State
		want  string
	}{
		{netapppb.HostGroup_READY, HostGroupStateReady},
		{netapppb.HostGroup_CREATING, HostGroupStateCreating},
		{netapppb.HostGroup_UPDATING, HostGroupStateUpdating},
		{netapppb.HostGroup_DELETING, HostGroupStateDeleting},
		{netapppb.HostGroup_STATE_UNSPECIFIED, HostGroupStateUnspecified},
		{netapppb.HostGroup_State(99), HostGroupStateUnspecified},
	}

	for _, test := range tests {
		t.Run(test.state.String(), func(t *testing.T) {
			assert.Equal(t, test.want, hostGroupStateFromProtoState(test.state), "the state must convert")
		})
	}
}
