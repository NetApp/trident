// Copyright 2026 NetApp, Inc. All Rights Reserved.

package api

import (
	"fmt"
	"testing"

	"cloud.google.com/go/netapp/apiv1/netapppb"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	drivers "github.com/netapp/trident/storage_drivers"
)

func TestVolumeProtocolFromGCNVProtocol_IncludesISCSI(t *testing.T) {
	assert.Equal(t, ProtocolTypeISCSI, VolumeProtocolFromGCNVProtocol(netapppb.Protocols_ISCSI))
}

func TestNewVolumeFromGCNVVolume_ISCSIBlockDevicesAndPortals(t *testing.T) {
	sdk := getFakeSDK()

	volPB := &netapppb.Volume{
		Name:        "projects/123456789/locations/fake-location/volumes/test-volume",
		Network:     "projects/123456789/global/networks/default",
		StoragePool: "projects/123456789/locations/fake-location/storagePools/CP1",
		CapacityGib: 100,
		Protocols:   []netapppb.Protocols{netapppb.Protocols_ISCSI},
		BlockDevices: []*netapppb.BlockDevice{
			{
				Identifier: "lun-serial-123",
				OsType:     netapppb.OsType_LINUX,
				HostGroups: []string{"projects/123456789/locations/fake-location/hostGroups/hg1"},
			},
		},
		MountOptions: []*netapppb.MountOption{
			{
				Protocol:  netapppb.Protocols_ISCSI,
				IpAddress: "10.0.0.1,10.0.0.2",
			},
		},
	}

	vol, err := sdk.newVolumeFromGCNVVolume(ctx, volPB)
	assert.NoError(t, err)
	assert.NotNil(t, vol)

	assert.Equal(t, "test-volume", vol.Name)
	assert.Equal(t, int64(100)*GiBBytes, vol.SizeBytes)
	assert.Equal(t, "lun-serial-123", vol.SerialNumber)
	assert.Contains(t, vol.ProtocolTypes, ProtocolTypeISCSI)
	assert.Equal(t, "10.0.0.1:3260", vol.ISCSITargetPortal)
	assert.Equal(t, []string{"10.0.0.1:3260", "10.0.0.2:3260"}, vol.ISCSIPortals)
	assert.NotEmpty(t, vol.ISCSITargetIQN)
	assert.Len(t, vol.BlockDevices, 1)
	assert.Equal(t, 0, vol.LunID)
}

// TestNewVolumeFromGCNVVolume_ServiceLevelAndStoragePoolTypeFromSingleLookup verifies that
// ServiceLevel and StoragePoolType are derived from a single capacity pool lookup (no duplicate scan),
// and that StoragePoolType is empty when the pool is not found.
func TestNewVolumeFromGCNVVolume_ServiceLevelAndStoragePoolTypeFromSingleLookup(t *testing.T) {
	sdk := getFakeSDK(true)
	cp1FullName := "projects/123456789/locations/fake-location/storagePools/CP1"

	// Volume with StoragePool that resolves to CP1 (Premium); PoolType not set in getFakeSDK
	volPB := &netapppb.Volume{
		Name:        "projects/123456789/locations/fake-location/volumes/vol1",
		Network:     "projects/123456789/global/networks/default",
		StoragePool: cp1FullName,
		CapacityGib: 10,
		ShareName:   "share1",
		Protocols:   []netapppb.Protocols{netapppb.Protocols_NFSV3},
	}
	vol, err := sdk.newVolumeFromGCNVVolume(ctx, volPB)
	assert.NoError(t, err)
	assert.NotNil(t, vol)
	assert.Equal(t, ServiceLevelPremium, vol.ServiceLevel)
	assert.Equal(t, "", vol.StoragePoolType)

	// When pool is not in cache, StoragePoolType must be empty (nil-safe)
	sdkNoPools := getFakeSDK()
	volPB.StoragePool = cp1FullName
	vol2, err := sdkNoPools.newVolumeFromGCNVVolume(ctx, volPB)
	assert.NoError(t, err)
	assert.NotNil(t, vol2)
	assert.Equal(t, "", vol2.StoragePoolType)
}

func TestNewHostGroupFromGCNVHostGroup_Basic(t *testing.T) {
	sdk := getFakeSDK()
	hgPB := &netapppb.HostGroup{
		Name:   "projects/123456789/locations/fake-location/hostGroups/hg1",
		Type:   netapppb.HostGroup_ISCSI_INITIATOR,
		State:  netapppb.HostGroup_READY,
		Hosts:  []string{"iqn.1993-08.org.debian:01:abc"},
		OsType: netapppb.OsType_LINUX,
		Labels: map[string]string{"k": "v"},
	}

	hg := sdk.convertProtoHostGroupToHostGroup(hgPB)
	assert.NotNil(t, hg)
	assert.Equal(t, hgPB.Name, hg.Name)
	assert.Equal(t, HostGroupTypeISCSIInitiator, hg.Type)
	assert.Equal(t, HostGroupStateReady, hg.State)
	assert.Equal(t, OSTypeLinux, hg.OSType)
	assert.Equal(t, hgPB.Hosts, hg.Hosts)
	assert.Equal(t, hgPB.Labels, hg.Labels)
}

// TestNewVolumeFromGCNVVolume_ISCSIPortals pins that iSCSI portals come only from iSCSI mount options and skip blank
// addresses, and that the fallback target IQN is set only when an iSCSI mount option is present.
func TestNewVolumeFromGCNVVolume_ISCSIPortals(t *testing.T) {
	const serial = "lun-serial-123"
	fallbackIQN := fmt.Sprintf(FallbackIQNFormat, serial)

	tests := []struct {
		name             string
		mountOptions     []*netapppb.MountOption
		wantPortals      []string
		wantTargetPortal string
		wantIQN          string
	}{
		{
			name: "blank addresses are skipped",
			mountOptions: []*netapppb.MountOption{
				{Protocol: netapppb.Protocols_ISCSI, IpAddress: " 10.0.0.1 , ,10.0.0.2,"},
			},
			wantPortals:      []string{"10.0.0.1:3260", "10.0.0.2:3260"},
			wantTargetPortal: "10.0.0.1:3260",
			wantIQN:          fallbackIQN,
		},
		{
			name: "other protocols are ignored",
			mountOptions: []*netapppb.MountOption{
				{Protocol: netapppb.Protocols_NFSV3, IpAddress: "10.0.0.9"},
				{Protocol: netapppb.Protocols_ISCSI, IpAddress: "10.0.0.1"},
			},
			wantPortals:      []string{"10.0.0.1:3260"},
			wantTargetPortal: "10.0.0.1:3260",
			wantIQN:          fallbackIQN,
		},
		{
			name:         "no iSCSI mount option",
			mountOptions: []*netapppb.MountOption{{Protocol: netapppb.Protocols_NFSV3, IpAddress: "10.0.0.9"}},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			volPB := testGCNVBlockVolume("pvc-0b1a")
			volPB.BlockDevices[0].Identifier = serial
			volPB.MountOptions = test.mountOptions

			vol, err := getFakeSDK().newVolumeFromGCNVVolume(ctx, volPB)

			require.NoError(t, err, "the volume must convert")
			assert.Equal(t, test.wantPortals, vol.ISCSIPortals, "portals must come only from iSCSI addresses")
			assert.Equal(t, test.wantTargetPortal, vol.ISCSITargetPortal, "the first portal must be the target")
			assert.Equal(t, test.wantIQN, vol.ISCSITargetIQN, "the fallback IQN must follow the iSCSI mount option")
		})
	}
}

// TestNewVolumeFromGCNVVolume_UnknownTierAction pins that a tier action the driver does not know maps to no tiering
// and ignores the cooling days.
func TestNewVolumeFromGCNVVolume_UnknownTierAction(t *testing.T) {
	volPB := testGCNVVolume("pvc-0b1a")
	volPB.TieringPolicy = &netapppb.TieringPolicy{
		TierAction:           new(netapppb.TieringPolicy_TierAction(99)),
		CoolingThresholdDays: new(int32(30)),
	}

	vol, err := getFakeSDK().newVolumeFromGCNVVolume(ctx, volPB)

	require.NoError(t, err, "the volume must convert")
	assert.Equal(t, drivers.TieringPolicyNone, vol.TieringPolicy, "an unknown tier action must mean no tiering")
	assert.Nil(t, vol.TieringMinimumCoolingDays, "cooling days must be dropped without tiering")
}

// TestConvertProtoHostGroupToHostGroup_Nil pins that a nil host group converts to nil instead of panicking.
func TestConvertProtoHostGroupToHostGroup_Nil(t *testing.T) {
	assert.Nil(t, getFakeSDK().convertProtoHostGroupToHostGroup(nil), "a nil host group must convert to nil")
}
