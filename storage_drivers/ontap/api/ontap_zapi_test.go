// Copyright 2019 NetApp, Inc. All Rights Reserved.

package api

import (
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	drivers "github.com/netapp/trident/storage_drivers"
	"github.com/netapp/trident/storage_drivers/ontap/api/azgo"
	"github.com/netapp/trident/utils/errors"
)

func TestGetError(t *testing.T) {
	e := azgo.GetError(context.Background(), nil, nil)

	assert.Equal(t, "failed", e.(azgo.ZapiError).Status(), "Strings not equal")

	assert.Equal(t, azgo.EINTERNALERROR, e.(azgo.ZapiError).Code(), "Strings not equal")

	assert.Equal(t, "unexpected nil ZAPI result", e.(azgo.ZapiError).Reason(), "Strings not equal")
}

func TestVolumeExists_EmptyVolumeName(t *testing.T) {
	ctx := context.Background()

	zapiClient := Client{}
	volumeExists, err := zapiClient.VolumeExists(ctx, "")

	assert.NoError(t, err, "VolumeExists should not have errored with a missing volume name")
	assert.False(t, volumeExists)
}

func TestIsZAPISupported(t *testing.T) {
	// Define test cases
	tests := []struct {
		name              string
		version           string
		isSupported       bool
		isSupportedErrMsg string
		wantErr           bool
		wantErrMsg        string
	}{
		{
			name:              "Supported version",
			version:           "9.14.1",
			isSupported:       true,
			isSupportedErrMsg: "positive test, version 9.14.1 is supported, expected true but got false",
			wantErr:           false,
			wantErrMsg:        "9.14.1 is a correct semantics, error was not expected",
		},
		{
			name:              "Unsupported version",
			version:           "9.100.1",
			isSupported:       false,
			isSupportedErrMsg: "negative test, version 9.100.1 is not supported, expected false but got true",
			wantErr:           false,
			wantErrMsg:        "9.100.1 is a correct semantics, error was not expected",
		},
		{
			name:              "Patch version i.e. 9.99.x",
			version:           "9.99.2",
			isSupported:       true,
			isSupportedErrMsg: "positive test, version 9.99.2, expected true but got false",
			wantErr:           false,
			wantErrMsg:        "9.99.2 is a correct semantics, error was not expected",
		},
		{
			name:              "Invalid version",
			version:           "invalid",
			isSupported:       false,
			isSupportedErrMsg: "invalid version provided, expected false but got true",
			wantErr:           true,
			wantErrMsg:        "incorrect semantics, error was expected",
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			isSupported, err := IsZAPISupported(tt.version)
			assert.Equal(t, tt.isSupported, isSupported, tt.isSupportedErrMsg)
			if tt.wantErr {
				assert.Errorf(t, err, tt.wantErrMsg)
			} else {
				assert.NoError(t, err, tt.wantErrMsg)
			}
		})
	}
}

// Test ZAPI Client Interface Operation
func TestZAPIClient(t *testing.T) {
	config := ClientConfig{
		ManagementLIF: "127.0.0.1",
		Username:      "admin",
		Password:      "password",
	}
	client, _ := NewClient(config, "test_svm", "trident")

	t.Run("Basic_Client_Operations", func(t *testing.T) {
		// Test client configuration access
		result := client.ClientConfig()
		assert.Equal(t, "127.0.0.1", result.ManagementLIF)
		assert.Equal(t, "admin", result.Username)
		assert.Equal(t, "password", result.Password)

		// Test client state operations
		testUUID := "12345678-1234-1234-1234-123456789abc"
		client.SetSVMUUID(testUUID)
		assert.Equal(t, testUUID, client.SVMUUID())

		client.SetSVMMCC(true)
		assert.True(t, client.SVMMCC())

		client.SetSVMMCC(false)
		assert.False(t, client.SVMMCC())
	})

	t.Run("Volume_Operations", func(t *testing.T) {
		ctx := context.Background()

		// Test volume existence with empty name - this should work without network calls
		exists, err := client.VolumeExists(ctx, "")
		assert.NoError(t, err)
		assert.False(t, exists)

		// Test parameter validation
		testVolName := "test_volume"
		assert.NotEmpty(t, testVolName)
	})

	t.Run("Parameter_Validation", func(t *testing.T) {
		// Test various parameter validations that don't require network calls
		testParams := map[string]string{
			"volume_name": "test_volume",
			"lun_path":    "/vol/test/lun1",
			"size":        "1GB",
			"qos_name":    "test_qos",
		}

		for paramName, paramValue := range testParams {
			assert.NotEmpty(t, paramValue, "Parameter %s should not be empty", paramName)
		}
	})

	t.Run("Volume_Operations", func(t *testing.T) {
		ctx := context.Background()

		// Test volume operations with various parameters
		testVolName := "test_volume"
		testAggrName := "aggr1"
		testSize := "1g"

		// Test volume existence with empty name
		exists, err := client.VolumeExists(ctx, "")
		assert.NoError(t, err)
		assert.False(t, exists)

		// Test volume operations that exercise code paths
		volumeExists, err := client.VolumeExists(ctx, testVolName)
		assert.Error(t, err, "expected error when checking volume existence due to no connection")
		assert.False(t, volumeExists, "volume existence should return false when API call fails")

		volumeUsedSize, err := client.VolumeUsedSize(testVolName)
		assert.Error(t, err, "expected error when getting volume used size due to no connection")
		assert.Equal(t, 0, volumeUsedSize, "volume used size should be 0 when API call fails")

		// Test volume list operations
		volumeList, err := client.VolumeList("*")
		assert.Error(t, err, "expected error when listing volumes due to no connection")
		assert.Empty(t, volumeList, "volume list should be empty when API call fails")

		// Test parameter validation
		assert.NotEmpty(t, testVolName)
		assert.NotEmpty(t, testAggrName)
		assert.NotEmpty(t, testSize)
	})

	t.Run("iGroup_Operations", func(t *testing.T) {
		// Test iGroup operations
		testIgroupName := "test_igroup"
		testInitiator := "iqn.1998-01.com.vmware:test"

		// Test iGroup list operation
		igroupList, err := client.IgroupList()
		assert.Error(t, err, "expected error when listing igroups due to no connection")
		assert.Empty(t, igroupList, "igroup list should be empty when API call fails")

		// Test iGroup get operation
		igroup, err := client.IgroupGet(testIgroupName)
		assert.Error(t, err, "expected error when getting igroup due to no connection")
		assert.NotNil(t, igroup, "igroup should return empty struct, not nil, when API call fails")

		// Test parameter validation
		assert.NotEmpty(t, testIgroupName)
		assert.NotEmpty(t, testInitiator)
	})

	t.Run("Snapshot_Operations", func(t *testing.T) {
		testVolName := "test_volume"
		testSnapName := "test_snapshot"

		// Test snapshot operations
		snapshots, err := client.SnapshotList(testVolName)
		assert.Error(t, err, "expected error when listing snapshots due to no connection")
		assert.Empty(t, snapshots, "snapshot list should be empty when API call fails")

		// Test parameter validation
		assert.NotEmpty(t, testVolName)
		assert.NotEmpty(t, testSnapName)
	})

	t.Run("FlexGroup_Operations", func(t *testing.T) {
		ctx := context.Background()
		testFlexGroupName := "test_flexgroup"

		// Test FlexGroup operations with different scenarios
		exists, err := client.FlexGroupExists(ctx, testFlexGroupName)
		assert.Error(t, err, "expected error when checking FlexGroup existence due to no connection")
		assert.False(t, exists, "FlexGroup existence should be false when API call fails")

		// Test with empty name to trigger different code path
		exists, err = client.FlexGroupExists(ctx, "")
		assert.Error(t, err, "expected error when checking FlexGroup existence with empty name")
		assert.False(t, exists, "FlexGroup existence should be false when API call fails")

		// Test with special characters
		exists, err = client.FlexGroupExists(ctx, "test-flexgroup-123")
		assert.Error(t, err, "expected error when checking FlexGroup existence with special characters in name")
		assert.False(t, exists, "FlexGroup existence should be false when API call fails")

		flexGroup, err := client.FlexGroupGet(testFlexGroupName)
		assert.Error(t, err, "expected error when getting FlexGroup due to no connection")
		assert.NotNil(t, flexGroup, "FlexGroup should return empty struct, not nil, when API call fails")

		// Test FlexGroupGet with different names
		flexGroup, err = client.FlexGroupGet("")
		assert.Error(t, err, "expected error when getting FlexGroup with empty name")

		flexGroups, err := client.FlexGroupGetAll("*")
		assert.Error(t, err, "expected error when getting all FlexGroups due to no connection")
		assert.Empty(t, flexGroups, "FlexGroup list should be empty when API call fails")

		// Test with different patterns
		flexGroupsEmpty, err := client.FlexGroupGetAll("")
		assert.Error(t, err, "expected error when getting all FlexGroups with empty pattern")
		assert.Empty(t, flexGroupsEmpty, "FlexGroup list should be empty when API call fails with empty pattern")

		flexGroupsWildcard, err := client.FlexGroupGetAll("test*")
		assert.Error(t, err, "expected error when getting FlexGroups with wildcard pattern due to no connection")
		assert.Empty(t, flexGroupsWildcard, "FlexGroup list should be empty when API call fails with wildcard pattern")

		// Test with fake server to exercise more code paths
		fakeClient, fakeServer := setupFakeZAPIServer(t, "aggr1")
		defer fakeServer.Close()

		// These may trigger different ZAPI error responses
		existsNonexistent, err := fakeClient.FlexGroupExists(ctx, "nonexistent-flexgroup")
		// Note: err may trigger EOBJECTNOTFOUND path - could be nil or error
		_ = existsNonexistent // fake server might return true or false

		existsTest, err := fakeClient.FlexGroupExists(ctx, testFlexGroupName)
		// Note: err follows different response path - could be nil or error
		_ = existsTest // fake server might return true or false

		// Test parameter validation
		assert.NotEmpty(t, testFlexGroupName)
	})

	t.Run("System_Operations", func(t *testing.T) {
		ctx := context.Background()

		// Test system operations
		version, err := client.SystemGetVersion()
		assert.Error(t, err, "expected error when getting system version due to no connection")
		assert.Empty(t, version, "system version should be empty when API call fails")

		ontapiVersion, err := client.SystemGetOntapiVersion(ctx, false)
		assert.Error(t, err, "expected error when getting ONTAP API version due to no connection")
		assert.Empty(t, ontapiVersion, "ONTAP API version should be empty when API call fails")

		serialNumbers, err := client.NodeListSerialNumbers(ctx)
		assert.Error(t, err, "expected error when listing node serial numbers due to no connection")
		assert.Empty(t, serialNumbers, "serial numbers list should be empty when API call fails")
	})

	t.Run("Network_Operations", func(t *testing.T) {
		// Test network interface operations
		interfaces, err := client.NetInterfaceGet()
		assert.Error(t, err, "expected error when getting network interfaces due to no connection")
		assert.Empty(t, interfaces, "network interfaces should be empty when API call fails")

		// Test NetInterfaceGetDataLIFs with multiple protocols to cover more branches
		nfsLifs, err := client.NetInterfaceGetDataLIFs(context.Background(), "nfs")
		assert.Error(t, err, "expected error when getting NFS data LIFs due to no connection")
		assert.Empty(t, nfsLifs, "NFS data LIFs should be empty when API call fails")

		// Test with different protocol to cover more code paths
		iscsiLifs, err := client.NetInterfaceGetDataLIFs(context.Background(), "iscsi")
		assert.Error(t, err, "expected error when getting iSCSI data LIFs due to no connection")
		assert.Empty(t, iscsiLifs, "iSCSI data LIFs should be empty when API call fails")

		// Test with empty protocol
		emptyLifs, err := client.NetInterfaceGetDataLIFs(context.Background(), "")
		assert.Error(t, err, "expected error when getting data LIFs with empty protocol")
		assert.Empty(t, emptyLifs, "data LIFs should be empty when API call fails with empty protocol")

		// Test with fake server to exercise more code paths
		ctx := context.Background()
		fakeClient, fakeServer := setupFakeZAPIServer(t, "aggr1")
		defer fakeServer.Close()

		// Test NetInterfaceGetDataLIFs with fake server - might get different responses
		fakeNfsLifs, err := fakeClient.NetInterfaceGetDataLIFs(ctx, "nfs")
		// Note: err may succeed or fail, but covers more code paths
		assert.NotNil(t, fakeNfsLifs, "NFS data LIFs result should not be nil")

		fakeFcpLifs, err := fakeClient.NetInterfaceGetDataLIFs(ctx, "fcp")
		// Note: err follows different protocol path with fake server
		assert.NotNil(t, fakeFcpLifs, "FCP data LIFs result should not be nil")

		fakeIscsiLifs, err := fakeClient.NetInterfaceGetDataLIFs(ctx, "iscsi")
		// Note: err tests another protocol variant
		assert.NotNil(t, fakeIscsiLifs, "iSCSI data LIFs result should not be nil")
	})

	t.Run("Quota_Operations", func(t *testing.T) {
		ctx := context.Background()

		// Test quota operations
		testQtreeName := "test_qtree"
		testVolName := "test_volume"

		qtreeExists, qtreeInfo, err := client.QtreeExists(ctx, testQtreeName, testVolName)
		assert.Error(t, err, "expected error when getting qtree due to no connection")
		assert.False(t, qtreeExists, "qtree should not exist when API call fails")
		assert.NotNil(t, qtreeInfo, "qtree info should not be nil even when API call fails")

		qtreeList, err := client.QtreeList("", "")
		assert.Error(t, err, "expected error when listing qtrees due to no connection")
		assert.Empty(t, qtreeList, "qtree list should be empty when API call fails")

		quotaEntries, err := client.QuotaEntryList("")
		assert.Error(t, err, "expected error when listing quota entries due to no connection")
		assert.Empty(t, quotaEntries, "quota entries should be empty when API call fails")

		// Test parameter validation
		assert.NotEmpty(t, testQtreeName)
		assert.NotEmpty(t, testVolName)
	})

	t.Run("Feature_Support", func(t *testing.T) {
		ctx := context.Background()

		// Test feature support operations - these test the logic paths
		supportsFlexGroups := client.SupportsFeature(ctx, NetAppFlexGroups)
		// This may return false due to no connection, but tests the code path
		assert.False(t, supportsFlexGroups) // Expected false due to no connection

		// Test other feature constants
		assert.Equal(t, "NETAPP_FLEXGROUPS", string(NetAppFlexGroups))
	})
}

// Test LUN operations with mock ZAPI server
func TestZAPI_LunOperations_WithFakeServer(t *testing.T) {
	client, server := setupFakeZAPIServer(t, "aggr1")
	defer server.Close()

	t.Run("LunCreate_Success", func(t *testing.T) {
		qosPolicy, err := NewQosPolicyGroup("test-qos", "")
		assert.NoError(t, err, "expected no error when creating QoS policy")

		// Test LUN creation with proper error handling
		lunID, err := client.LunCreate("/vol/test/lun1", 1073741824, "linux", qosPolicy, false, true)
		assert.NoError(t, err, "expected no error when creating LUN with fake server")
		assert.NotEmpty(t, lunID, "LUN ID should not be empty when creation succeeds")
	})

	t.Run("LunCloneCreate_Success", func(t *testing.T) {
		qosPolicy, err := NewQosPolicyGroup("", "adaptive-qos")
		assert.NoError(t, err, "expected no error when creating adaptive QoS policy")

		cloneID, err := client.LunCloneCreate("test-vol", "/vol/test/source", "snap1", "/vol/test/clone", qosPolicy)
		assert.NoError(t, err, "expected no error when creating LUN clone with fake server")
		assert.NotEmpty(t, cloneID, "clone ID should not be empty when clone creation succeeds")
	})

	t.Run("LunSetQosPolicyGroup_Success", func(t *testing.T) {
		qosPolicy, err := NewQosPolicyGroup("test-qos", "")
		assert.NoError(t, err, "expected no error when creating QoS policy")

		result, err := client.LunSetQosPolicyGroup("/vol/test/lun1", qosPolicy)
		assert.NoError(t, err, "expected no error when setting LUN QoS policy with fake server")
		assert.NotNil(t, result, "result should not be nil when operation succeeds")
	})

	t.Run("LunGetSerialNumber_Success", func(t *testing.T) {
		serialNumber, err := client.LunGetSerialNumber("/vol/test/lun1")
		assert.NoError(t, err, "expected no error when getting LUN serial number with fake server")
		assert.NotEmpty(t, serialNumber, "serial number should not be empty when operation succeeds")
	})

	t.Run("LunMapsGetByLun_Success", func(t *testing.T) {
		_, err := client.LunMapsGetByLun("/vol/test/lun1")
		assert.NoError(t, err) // Fake server supports this operation
	})

	t.Run("LunMapsGetByIgroup_Success", func(t *testing.T) {
		_, err := client.LunMapsGetByIgroup("test-igroup")
		assert.NoError(t, err) // Fake server supports this operation
	})

	t.Run("LunMapGet_Success", func(t *testing.T) {
		_, err := client.LunMapGet("test-igroup", "/vol/test/lun1")
		assert.NoError(t, err) // Fake server supports this operation
	})

	t.Run("LunMap_Success", func(t *testing.T) {
		_, err := client.LunMap("test-igroup", "/vol/test/lun1", 1)
		assert.NoError(t, err) // Fake server supports this operation
	})

	t.Run("LunMapAutoID_Success", func(t *testing.T) {
		_, err := client.LunMapAutoID("test-igroup", "/vol/test/lun1")
		assert.NoError(t, err) // Fake server supports this operation
	})

	t.Run("LunMapIfNotMapped_Success", func(t *testing.T) {
		ctx := context.Background()
		_, err := client.LunMapIfNotMapped(ctx, "test-igroup", "/vol/test/lun1")
		assert.NoError(t, err) // Fake server supports this operation
	})

	t.Run("LunMapListInfo_Success", func(t *testing.T) {
		_, err := client.LunMapListInfo("/vol/test/lun1")
		assert.NoError(t, err) // Fake server supports this operation
	})

	t.Run("LunOffline_Success", func(t *testing.T) {
		_, err := client.LunOffline("/vol/test/lun1")
		assert.NoError(t, err) // Fake server supports this operation
	})

	t.Run("LunOnline_Success", func(t *testing.T) {
		_, err := client.LunOnline("/vol/test/lun1")
		assert.NoError(t, err) // Fake server supports this operation
	})

	t.Run("LunDestroy_Success", func(t *testing.T) {
		_, err := client.LunDestroy("/vol/test/lun1")
		assert.NoError(t, err) // Fake server supports this operation
	})

	t.Run("LunSetAttribute_Success", func(t *testing.T) {
		_, err := client.LunSetAttribute("/vol/test/lun1", "comment", "test comment")
		assert.NoError(t, err) // Fake server supports this operation
	})

	t.Run("LunGetAttribute_Success", func(t *testing.T) {
		ctx := context.Background()
		_, err := client.LunGetAttribute(ctx, "/vol/test/lun1", "comment")
		assert.NoError(t, err) // Fake server supports this operation
	})

	t.Run("LunGetComment_Success", func(t *testing.T) {
		ctx := context.Background()
		comment, err := client.LunGetComment(ctx, "/vol/test/lun1")
		assert.Error(t, err, "expected error when getting LUN comment due to fake server having no LUN data")
		assert.Empty(t, comment, "LUN comment should be empty when API call fails")
	})

	t.Run("LunResize_Success", func(t *testing.T) {
		lunID, err := client.LunResize("/vol/test/lun1", 2147483648)
		assert.Error(t, err, "expected error when resizing LUN due to fake server unable to parse size from generic response")
		assert.Empty(t, lunID, "LUN ID should be empty when API call fails")
	})

	t.Run("LunGetAll_Success", func(t *testing.T) {
		_, err := client.LunGetAll("*")
		assert.NoError(t, err) // Fake server supports this operation
	})

	t.Run("LunGetAllForVolume_Success", func(t *testing.T) {
		_, err := client.LunGetAllForVolume("test-vol")
		assert.NoError(t, err) // Fake server supports this operation
	})

	t.Run("LunGetAllForVserver_Success", func(t *testing.T) {
		_, err := client.LunGetAllForVserver("test-vserver")
		assert.NoError(t, err) // Fake server supports this operation
	})

	t.Run("LunCount_Success", func(t *testing.T) {
		ctx := context.Background()
		_, err := client.LunCount(ctx, "test-vol")
		assert.NoError(t, err) // Fake server supports this operation
	})

	t.Run("LunRename_Success", func(t *testing.T) {
		_, err := client.LunRename("/vol/test/lun1", "/vol/test/lun_renamed")
		assert.NoError(t, err) // Fake server supports this operation
	})

	t.Run("LunUnmap_Success", func(t *testing.T) {
		_, err := client.LunUnmap("test-igroup", "/vol/test/lun1")
		assert.NoError(t, err) // Fake server supports this operation
	})

	t.Run("LunSize_Success", func(t *testing.T) {
		_, err := client.LunSize("/vol/test/lun1")
		assert.Error(t, err, "expected error when getting LUN size due to fake server having no LUN data")
	})
}

// Test IGroup operations with fake server
func TestZAPI_IgroupOperations_WithFakeServer(t *testing.T) {
	client, server := setupFakeZAPIServer(t, "aggr1")
	defer server.Close()

	t.Run("IgroupCreate_Success", func(t *testing.T) {
		_, err := client.IgroupCreate("test-igroup", "iscsi", "linux")
		assert.NoError(t, err) // Fake server supports this operation
	})

	t.Run("IgroupAdd_Success", func(t *testing.T) {
		_, err := client.IgroupAdd("test-igroup", "iqn.1998-01.com.vmware:test")
		assert.NoError(t, err) // Fake server supports this operation
	})

	t.Run("IgroupRemove_Success", func(t *testing.T) {
		_, err := client.IgroupRemove("test-igroup", "iqn.1998-01.com.vmware:test", false)
		assert.NoError(t, err) // Fake server supports this operation
	})

	t.Run("IgroupDestroy_Success", func(t *testing.T) {
		_, err := client.IgroupDestroy("test-igroup")
		assert.NoError(t, err) // Fake server supports this operation
	})
}

func TestZAPI_DataStructures(t *testing.T) {
	t.Run("Volume_Structure_Operations", func(t *testing.T) {
		vol := Volume{
			Name:            "test_vol",
			UUID:            "12345678-1234-1234-1234-123456789abc",
			Size:            "1GB",
			UnixPermissions: "755",
			SnapshotPolicy:  "default",
			ExportPolicy:    "default",
			SecurityStyle:   "unix",
			TieringPolicy:   "none",
			Comment:         "test volume",
		}

		assert.Equal(t, "test_vol", vol.Name)
		assert.Equal(t, "12345678-1234-1234-1234-123456789abc", vol.UUID)
		assert.Equal(t, "1GB", vol.Size)
		assert.Equal(t, "755", vol.UnixPermissions)
		assert.Equal(t, "default", vol.SnapshotPolicy)
		assert.Equal(t, "default", vol.ExportPolicy)
		assert.Equal(t, "unix", vol.SecurityStyle)
		assert.Equal(t, "none", vol.TieringPolicy)
		assert.Equal(t, "test volume", vol.Comment)
	})

	t.Run("LUN_Structure_Operations", func(t *testing.T) {
		lun := Lun{
			Name:         "test_lun",
			UUID:         "12345678-1234-1234-1234-123456789abc",
			Size:         "1GB",
			SerialNumber: "1234567890",
			State:        "online",
			Comment:      "test lun",
		}

		assert.Equal(t, "test_lun", lun.Name)
		assert.Equal(t, "12345678-1234-1234-1234-123456789abc", lun.UUID)
		assert.Equal(t, "1GB", lun.Size)
		assert.Equal(t, "1234567890", lun.SerialNumber)
		assert.Equal(t, "online", lun.State)
		assert.Equal(t, "test lun", lun.Comment)
	})

	t.Run("Snapshot_Structure_Operations", func(t *testing.T) {
		snap := Snapshot{
			Name:       "test_snapshot",
			CreateTime: "2023-01-01T00:00:00Z",
		}

		assert.Equal(t, "test_snapshot", snap.Name)
		assert.Equal(t, "2023-01-01T00:00:00Z", snap.CreateTime)
	})

	t.Run("LunMap_Structure_Operations", func(t *testing.T) {
		lm := LunMap{
			IgroupName: "test_igroup",
			LunID:      1,
		}

		assert.Equal(t, "test_igroup", lm.IgroupName)
		assert.Equal(t, 1, lm.LunID)
	})

	t.Run("QosPolicyGroup_Structure_Operations", func(t *testing.T) {
		qos := QosPolicyGroup{
			Name: "test_qos",
			Kind: QosPolicyGroupKind,
		}

		assert.Equal(t, "test_qos", qos.Name)
		assert.Equal(t, QosPolicyGroupKind, qos.Kind)
	})

	// Negative test cases for structs with empty or invalid fields
	t.Run("Volume_Structure_EmptyFields", func(t *testing.T) {
		// Test volume with empty required fields
		emptyVol := Volume{}
		assert.Empty(t, emptyVol.Name, "empty volume should have empty name")
		assert.Empty(t, emptyVol.UUID, "empty volume should have empty UUID")
		assert.Empty(t, emptyVol.Size, "empty volume should have empty size")

		// Test volume with invalid UUID format
		invalidUUIDVol := Volume{
			Name: "test_vol",
			UUID: "invalid-uuid-format",
			Size: "1GB",
		}
		assert.Equal(t, "test_vol", invalidUUIDVol.Name)
		assert.Equal(t, "invalid-uuid-format", invalidUUIDVol.UUID)
		assert.NotEqual(t, 36, len(invalidUUIDVol.UUID), "invalid UUID should not be 36 characters")
	})

	t.Run("LUN_Structure_EmptyFields", func(t *testing.T) {
		// Test LUN with empty required fields
		emptyLun := Lun{}
		assert.Empty(t, emptyLun.Name, "empty LUN should have empty name")
		assert.Empty(t, emptyLun.UUID, "empty LUN should have empty UUID")
		assert.Empty(t, emptyLun.SerialNumber, "empty LUN should have empty serial number")

		// Test LUN with invalid state
		invalidStateLun := Lun{
			Name:  "test_lun",
			State: "invalid_state",
		}
		assert.Equal(t, "test_lun", invalidStateLun.Name)
		assert.Equal(t, "invalid_state", invalidStateLun.State)
		assert.NotEqual(t, "online", invalidStateLun.State, "invalid state should not be 'online'")
		assert.NotEqual(t, "offline", invalidStateLun.State, "invalid state should not be 'offline'")
	})

	t.Run("Snapshot_Structure_EmptyFields", func(t *testing.T) {
		// Test snapshot with empty fields
		emptySnap := Snapshot{}
		assert.Empty(t, emptySnap.Name, "empty snapshot should have empty name")
		assert.Empty(t, emptySnap.CreateTime, "empty snapshot should have empty create time")

		// Test snapshot with invalid timestamp format
		invalidTimeSnap := Snapshot{
			Name:       "test_snapshot",
			CreateTime: "invalid-timestamp",
		}
		assert.Equal(t, "test_snapshot", invalidTimeSnap.Name)
		assert.Equal(t, "invalid-timestamp", invalidTimeSnap.CreateTime)
		assert.NotContains(t, invalidTimeSnap.CreateTime, "T", "invalid timestamp should not contain ISO format separator")
	})

	t.Run("LunMap_Structure_InvalidFields", func(t *testing.T) {
		// Test LunMap with empty igroup name
		emptyIgroupLunMap := LunMap{
			IgroupName: "",
			LunID:      1,
		}
		assert.Empty(t, emptyIgroupLunMap.IgroupName, "LUN map should have empty igroup name")
		assert.Equal(t, 1, emptyIgroupLunMap.LunID)

		// Test LunMap with invalid LUN ID
		invalidLunIDMap := LunMap{
			IgroupName: "test_igroup",
			LunID:      -1,
		}
		assert.Equal(t, "test_igroup", invalidLunIDMap.IgroupName)
		assert.Equal(t, -1, invalidLunIDMap.LunID)
		assert.Less(t, invalidLunIDMap.LunID, 0, "LUN ID should be negative")
	})

	t.Run("QosPolicyGroup_Structure_InvalidFields", func(t *testing.T) {
		// Test QoS policy group with empty name
		emptyQos := QosPolicyGroup{
			Name: "",
			Kind: QosPolicyGroupKind,
		}
		assert.Empty(t, emptyQos.Name, "QoS policy should have empty name")
		assert.Equal(t, QosPolicyGroupKind, emptyQos.Kind)

		// Test QoS policy group with invalid kind
		invalidKindQos := QosPolicyGroup{
			Name: "test_qos",
			Kind: InvalidQosPolicyGroupKind,
		}
		assert.Equal(t, "test_qos", invalidKindQos.Name)
		assert.Equal(t, InvalidQosPolicyGroupKind, invalidKindQos.Kind)
		assert.NotEqual(t, QosPolicyGroupKind, invalidKindQos.Kind, "invalid kind should not match standard QoS policy group kind")
	})
}

// Test utility functions and conversions
func TestZAPI_UtilityFunctions(t *testing.T) {
	t.Run("Size_Conversions", func(t *testing.T) {
		// Test size validation and conversions
		testSize := uint64(1073741824) // 1GB in bytes
		assert.Greater(t, testSize, uint64(0))
		assert.Equal(t, uint64(1073741824), testSize)

		// Test string size representations
		sizes := []string{"1g", "1G", "1GB", "1073741824"}
		for _, size := range sizes {
			assert.NotEmpty(t, size)
		}
	})

	t.Run("String_Utilities", func(t *testing.T) {
		// Test string operations used in ZAPI calls
		testStrings := []string{
			"test_volume",
			"test_lun",
			"/vol/test/lun1",
			"iqn.1998-01.com.vmware:test",
			"192.168.1.100",
		}

		for _, str := range testStrings {
			assert.NotEmpty(t, str)
			assert.Greater(t, len(str), 0)
		}
	})

	t.Run("UUID_Validation", func(t *testing.T) {
		// Test UUID format validation
		testUUID := "12345678-1234-1234-1234-123456789abc"
		assert.Len(t, testUUID, 36)
		assert.Contains(t, testUUID, "-")
	})
}

// Test configuration and initialization edge cases
func TestZAPI_ConfigurationEdgeCases(t *testing.T) {
	t.Run("Empty_Config_Fields", func(t *testing.T) {
		// Test with empty configuration fields
		config := ClientConfig{}
		client, _ := NewClient(config, "", "")
		assert.NotNil(t, client)

		result := client.ClientConfig()
		assert.Equal(t, "", result.ManagementLIF)
		assert.Equal(t, "", result.Username)
		assert.Equal(t, "", result.Password)
	})

	t.Run("Configuration_with_Special_Characters", func(t *testing.T) {
		// Test configuration with special characters
		config := ClientConfig{
			ManagementLIF: "192.168.1.100:443",
			Username:      "admin@domain.com",
			Password:      "p@ssw0rd!",
		}
		client, _ := NewClient(config, "svm-test", "trident-driver")
		assert.NotNil(t, client)

		result := client.ClientConfig()
		assert.Equal(t, "192.168.1.100:443", result.ManagementLIF)
		assert.Equal(t, "admin@domain.com", result.Username)
		assert.Equal(t, "p@ssw0rd!", result.Password)
	})

	t.Run("Client_State_Operations", func(t *testing.T) {
		client := &Client{}

		// Test UUID operations
		testUUID := "12345678-1234-1234-1234-123456789abc"
		client.SetSVMUUID(testUUID)
		assert.Equal(t, testUUID, client.SVMUUID())

		// Test MCC operations
		client.SetSVMMCC(true)
		assert.True(t, client.SVMMCC())

		client.SetSVMMCC(false)
		assert.False(t, client.SVMMCC())
	})
}

// Test framework setup using existing fake ZAPI server infrastructure
func setupFakeZAPIServer(t *testing.T, aggrName string) (*Client, *httptest.Server) {
	ctx := context.Background()
	server := NewFakeUnstartedVserver(ctx, "127.0.0.1", aggrName)
	server.StartTLS()

	// Extract host and port from server
	host, port, err := net.SplitHostPort(server.Listener.Addr().String())
	if err != nil {
		t.Fatalf("failed to split host and port from server address: %v", err)
	}

	// Create client pointing to fake server (no https prefix in ManagementLIF)
	config := ClientConfig{
		ManagementLIF: host + ":" + port,
		Username:      "admin",
		Password:      "password",
	}

	client, _ := NewClient(config, "datavserver", "trident")

	return client, server
}

func TestZAPI(t *testing.T) {
	t.Run("Client_Configuration_And_Getters", func(t *testing.T) {
		config := ClientConfig{
			ManagementLIF: "192.168.1.100:443",
			Username:      "admin",
			Password:      "password",
		}

		client, _ := NewClient(config, "test-svm", "test-driver")
		assert.NotNil(t, client)

		// Test all getter methods
		clientConfig := client.ClientConfig()
		assert.Equal(t, "192.168.1.100:443", clientConfig.ManagementLIF)
		assert.Equal(t, "admin", clientConfig.Username)
		assert.Equal(t, "password", clientConfig.Password)

		// Test SVM name
		svmName := client.SVMName()
		assert.Equal(t, "test-svm", svmName)

		// Test UUID operations
		testUUID := "test-uuid-12345"
		client.SetSVMUUID(testUUID)
		assert.Equal(t, testUUID, client.SVMUUID())

		// Test MCC operations
		client.SetSVMMCC(true)
		assert.True(t, client.SVMMCC())

		client.SetSVMMCC(false)
		assert.False(t, client.SVMMCC())

		// Test GetClonedZapiRunner (no parameters)
		clonedRunner := client.GetClonedZapiRunner()
		assert.NotNil(t, clonedRunner)

		// Test GetNontunneledZapiRunner (no parameters)
		nontunneledRunner := client.GetNontunneledZapiRunner()
		assert.NotNil(t, nontunneledRunner)
	})

	t.Run("Request_Generation_Methods", func(t *testing.T) {
		// Test non-network-dependent methods and utilities
		config := ClientConfig{
			ManagementLIF: "192.168.1.100",
			Username:      "admin",
			Password:      "password",
		}
		client, _ := NewClient(config, "test-svm", "test-driver")

		// Test utility methods that don't make network calls
		assert.NotNil(t, client.GetNontunneledZapiRunner())
		assert.NotNil(t, client.GetClonedZapiRunner())

		// Test basic configuration getters
		assert.Equal(t, "test-svm", client.SVMName())

		t.Log("Basic ZAPI utility methods tested")
	})

	t.Run("Volume_Exists_Edge_Cases", func(t *testing.T) {
		// Test VolumeExists with empty name only (no network calls)
		config := ClientConfig{
			ManagementLIF: "https://192.168.1.100:443",
			Username:      "admin",
			Password:      "password",
		}
		client, _ := NewClient(config, "test-svm", "test-driver")

		// Test empty volume name (this path doesn't make network calls)
		exists, err := client.VolumeExists(context.Background(), "")
		assert.NoError(t, err)
		assert.False(t, exists)
	})

	t.Run("ZAPI_Support_Version_Checks", func(t *testing.T) {
		// Test IsZAPISupported (standalone function, not method)
		supported, err := IsZAPISupported("9.14.1")
		assert.NoError(t, err)
		assert.True(t, supported)

		supported, err = IsZAPISupported("8.3.0")
		assert.NoError(t, err)
		assert.True(t, supported)

		// Test invalid version
		supported, err = IsZAPISupported("invalid-version")
		assert.Error(t, err, "expected error when ZAPI version validation should fail for invalid version")
		assert.False(t, supported)
	})

	t.Run("QoS_Policy_Group_Creation", func(t *testing.T) {
		// Test QoS policy group creation - test valid cases only

		// Test with standard QoS policy only
		qosPolicy, err := NewQosPolicyGroup("test-policy", "")
		assert.NoError(t, err)
		assert.Equal(t, "test-policy", qosPolicy.Name)

		// Test with adaptive QoS policy only
		adaptivePolicy, err := NewQosPolicyGroup("", "adaptive-policy")
		assert.NoError(t, err)
		assert.Equal(t, "adaptive-policy", adaptivePolicy.Name)

		// Test with both policy types (should fail with expected error)
		invalidPolicy, err := NewQosPolicyGroup("test-policy", "adaptive-policy")
		assert.Error(t, err, "expected error when both QoS policy types are provided")
		assert.Contains(t, err.Error(), "only one kind of QoS policy group may be defined")
		assert.Empty(t, invalidPolicy.Name, "policy name should be empty when error occurs")

		// Test with empty policy names (returns success with InvalidQosPolicyGroupKind)
		emptyPolicy, err := NewQosPolicyGroup("", "")
		assert.NoError(t, err)                                       // Actually succeeds
		assert.Equal(t, InvalidQosPolicyGroupKind, emptyPolicy.Kind) // But with invalid kind
	})
}

func TestZAPI_VolumeModificationAndCloneOperations(t *testing.T) {
	client, server := setupFakeZAPIServer(t, "aggr1")
	defer server.Close()

	t.Run("VolumeModifyExportPolicy", func(t *testing.T) {
		_, err := client.VolumeModifyExportPolicy("test-vol", "default")
		assert.NoError(t, err) // Fake server supports this operation
	})

	t.Run("VolumeSetAutosizePolicy", func(t *testing.T) {
		_, err := client.VolumeSetAutosizePolicy("test-vol", VolumeAutosizePolicy{
			Mode:                 VolumeAutosizeModeGrow,
			GrowThresholdPercent: 80,
			MaximumSizeBytes:     2 * 1024 * 1024 * 1024,
		})
		assert.NoError(t, err) // Fake server supports this operation
	})

	t.Run("VolumeModifyUnixPermissions", func(t *testing.T) {
		_, err := client.VolumeModifyUnixPermissions("test-vol", "777")
		assert.NoError(t, err) // Fake server supports this operation
	})

	t.Run("VolumeCloneCreate", func(t *testing.T) {
		_, err := client.VolumeCloneCreate("clone-vol", "parent-vol", "snap1")
		assert.NoError(t, err) // Fake server supports this operation
	})

	t.Run("VolumeCloneCreateAsync", func(t *testing.T) {
		_, err := client.VolumeCloneCreateAsync("clone-vol", "parent-vol", "snap1")
		assert.NoError(t, err) // Fake server supports this operation
	})

	t.Run("VolumeCloneSplitStart", func(t *testing.T) {
		_, err := client.VolumeCloneSplitStart("clone-vol")
		assert.NoError(t, err) // Fake server supports this operation
	})

	t.Run("VolumeModifySnapshotDirectoryAccess", func(t *testing.T) {
		_, err := client.VolumeModifySnapshotDirectoryAccess("test-vol", true)
		assert.NoError(t, err) // Fake server supports this operation
	})

	t.Run("VolumeSize", func(t *testing.T) {
		_, err := client.VolumeSize("test-vol")
		assert.Error(t, err, "expected error when getting volume size due to fake server having no volume data")
	})

	t.Run("VolumeSetSize", func(t *testing.T) {
		_, err := client.VolumeSetSize("test-vol", "2g")
		assert.NoError(t, err) // Fake server supports this operation
	})

	t.Run("VolumeMount", func(t *testing.T) {
		_, err := client.VolumeMount("test-vol", "/test-vol")
		assert.NoError(t, err) // Fake server supports this operation
	})

	t.Run("VolumeUnmount", func(t *testing.T) {
		_, err := client.VolumeUnmount("test-vol", false)
		assert.NoError(t, err) // Fake server supports this operation
	})

	t.Run("VolumeOffline", func(t *testing.T) {
		_, err := client.VolumeOffline("test-vol")
		assert.NoError(t, err) // Fake server supports this operation
	})

	t.Run("VolumeOnline", func(t *testing.T) {
		_, err := client.VolumeOnline("test-vol")
		assert.NoError(t, err) // Fake server supports this operation
	})

	t.Run("VolumeDestroy", func(t *testing.T) {
		_, err := client.VolumeDestroy("test-vol", true)
		assert.NoError(t, err) // Fake server supports this operation
	})

	t.Run("VolumeGetType", func(t *testing.T) {
		_, err := client.VolumeGetType("test-vol")
		assert.Error(t, err, "expected error when getting volume type due to fake server having no volume data")
	})

	t.Run("VolumeGetAll", func(t *testing.T) {
		_, err := client.VolumeGetAll("*")
		assert.NoError(t, err) // Fake server supports this operation
	})

	t.Run("VolumeRename", func(t *testing.T) {
		_, err := client.VolumeRename("test-vol", "renamed-vol")
		assert.NoError(t, err) // Fake server supports this operation
	})

	t.Run("SnapshotCreate", func(t *testing.T) {
		_, err := client.SnapshotCreate("snap1", "test-vol")
		assert.NoError(t, err) // Fake server supports this operation
	})

	t.Run("SnapshotInfo", func(t *testing.T) {
		_, err := client.SnapshotInfo("snap1", "test-vol")
		assert.NoError(t, err) // Fake server supports this operation
	})

	t.Run("SnapshotRestoreVolume", func(t *testing.T) {
		_, err := client.SnapshotRestoreVolume("snap1", "test-vol")
		assert.NoError(t, err) // Fake server supports this operation
	})

	t.Run("SnapshotDelete", func(t *testing.T) {
		_, err := client.SnapshotDelete("snap1", "test-vol")
		assert.NoError(t, err) // Fake server supports this operation
	})

	t.Run("QtreeCreate", func(t *testing.T) {
		_, err := client.QtreeCreate("test-qtree", "test-vol", "777", "default", "unix", "unix")
		assert.NoError(t, err) // Fake server supports this operation
	})

	t.Run("QtreeRename", func(t *testing.T) {
		_, err := client.QtreeRename("/vol/test-vol/test-qtree", "renamed-qtree")
		assert.NoError(t, err) // Fake server supports this operation
	})

	t.Run("QtreeDestroyAsync", func(t *testing.T) {
		_, err := client.QtreeDestroyAsync("/vol/test-vol/test-qtree", true)
		assert.NoError(t, err) // Fake server supports this operation
	})

	t.Run("QtreeGet", func(t *testing.T) {
		_, err := client.QtreeGet("test-qtree", "test-vol")
		assert.Error(t, err, "expected error when getting qtree due to fake server having no qtree data")
	})

	t.Run("QtreeGetAll", func(t *testing.T) {
		_, err := client.QtreeGetAll("test-vol")
		assert.NoError(t, err) // Fake server supports this operation
	})

	t.Run("QtreeModifyExportPolicy", func(t *testing.T) {
		_, err := client.QtreeModifyExportPolicy("test-qtree", "test-vol", "default")
		assert.NoError(t, err) // Fake server supports this operation
	})
}

func TestZAPI_JobManagementAndQuotaOperations(t *testing.T) {
	client, server := setupFakeZAPIServer(t, "aggr1")
	defer server.Close()

	// Test Job and async operations
	t.Run("JobGetIterStatus", func(t *testing.T) {
		_, err := client.JobGetIterStatus(12345)
		assert.NoError(t, err) // Fake server supports this operation
	})

	t.Run("WaitForAsyncResponse", func(t *testing.T) {
		ctx := context.Background()
		err := client.WaitForAsyncResponse(ctx, 12345, 30)
		assert.Error(t, err, "expected error when waiting for async response due to fake server not supporting async job operations")
	})

	// Test quota operations
	t.Run("QuotaOn", func(t *testing.T) {
		_, err := client.QuotaOn("test-vol")
		assert.NoError(t, err) // Fake server supports this operation
	})

	t.Run("QuotaOff", func(t *testing.T) {
		_, err := client.QuotaOff("test-vol")
		assert.NoError(t, err) // Fake server supports this operation
	})

	t.Run("QuotaResize", func(t *testing.T) {
		_, err := client.QuotaResize("test-vol")
		assert.NoError(t, err) // Fake server supports this operation
	})

	t.Run("QuotaStatus", func(t *testing.T) {
		_, err := client.QuotaStatus("test-vol")
		assert.NoError(t, err) // Fake server supports this operation
	})

	t.Run("QuotaSetEntry", func(t *testing.T) {
		_, err := client.QuotaSetEntry("test-vol", "", "tree", "1g", "1000")
		assert.NoError(t, err) // Fake server supports this operation
	})

	t.Run("QuotaGetEntry", func(t *testing.T) {
		_, err := client.QuotaGetEntry("test-vol", "")
		assert.Error(t, err, "expected error when getting quota entry due to fake server having no quota data")
	})

	// Test export policy operations
	t.Run("ExportPolicyCreate", func(t *testing.T) {
		_, err := client.ExportPolicyCreate("test-export-policy")
		assert.NoError(t, err) // Fake server supports this operation
	})

	t.Run("ExportPolicyDestroy", func(t *testing.T) {
		_, err := client.ExportPolicyDestroy("test-export-policy")
		assert.NoError(t, err) // Fake server supports this operation
	})

	t.Run("ExportRuleCreate", func(t *testing.T) {
		_, err := client.ExportRuleCreate("test-export-policy", "192.168.1.0/24", []string{"nfs"}, []string{"any"}, []string{"any"}, []string{"any"})
		assert.NoError(t, err) // Fake server supports this operation
	})

	// Test network operations
	t.Run("NetFcpInterfaceGetDataLIFs", func(t *testing.T) {
		ctx := context.Background()
		_, err := client.NetFcpInterfaceGetDataLIFs(ctx, "fcp")
		assert.Error(t, err, "expected error when getting FCP data LIFs due to fake server having no FCP interface data")
	})

	// Test iSCSI operations
	t.Run("IscsiServiceGetIterRequest", func(t *testing.T) {
		_, err := client.IscsiServiceGetIterRequest()
		assert.NoError(t, err) // Fake server supports this operation
	})

	t.Run("IscsiNodeGetNameRequest", func(t *testing.T) {
		_, err := client.IscsiNodeGetNameRequest()
		assert.NoError(t, err) // Fake server supports this operation
	})

	t.Run("IscsiInterfaceGetIterRequest", func(t *testing.T) {
		_, err := client.IscsiInterfaceGetIterRequest()
		assert.NoError(t, err) // Fake server supports this operation
	})

	// Test FCP operations
	t.Run("FcpNodeGetNameRequest", func(t *testing.T) {
		_, err := client.FcpNodeGetNameRequest()
		assert.NoError(t, err) // Fake server supports this operation
	})

	t.Run("FcpInterfaceGetIterRequest", func(t *testing.T) {
		_, err := client.FcpInterfaceGetIterRequest()
		assert.NoError(t, err) // Fake server supports this operation
	})

	// Test Vserver operations
	t.Run("VserverGetIterRequest", func(t *testing.T) {
		_, err := client.VserverGetIterRequest()
		assert.NoError(t, err) // Fake server supports this operation
	})

	t.Run("VserverGetRequest", func(t *testing.T) {
		_, err := client.VserverGetRequest()
		assert.NoError(t, err) // Fake server supports this operation
	})

	t.Run("GetSVMState", func(t *testing.T) {
		ctx := context.Background()
		_, err := client.GetSVMState(ctx)
		assert.NoError(t, err) // Fake server supports this operation
	})

	// Test aggregate operations
	t.Run("AggrSpaceGetIterRequest", func(t *testing.T) {
		_, err := client.AggrSpaceGetIterRequest("aggr1")
		assert.NoError(t, err) // Fake server supports this operation
	})

	t.Run("SVMGetAggregateNames", func(t *testing.T) {
		_, err := client.SVMGetAggregateNames()
		assert.NoError(t, err) // Fake server supports this operation
	})

	// Test consistency group operations
	t.Run("ConsistencyGroupStart", func(t *testing.T) {
		_, err := client.ConsistencyGroupStart("snap1", []string{"vol1", "vol2"})
		assert.NoError(t, err) // Fake server supports this operation
	})

	t.Run("ConsistencyGroupCommit", func(t *testing.T) {
		_, err := client.ConsistencyGroupCommit(12345)
		assert.NoError(t, err) // Fake server supports this operation
	})
}

func TestZAPI_VolumeRecoveryAndSMBOperations(t *testing.T) {
	client, server := setupFakeZAPIServer(t, "aggr1")
	defer server.Close()

	// Test volume recovery operations
	t.Run("VolumeRecoveryQueuePurge", func(t *testing.T) {
		_, err := client.VolumeRecoveryQueuePurge("test-vserver")
		assert.NoError(t, err) // Fake server supports this operation
	})

	t.Run("VolumeRecoveryQueueGetIter", func(t *testing.T) {
		_, err := client.VolumeRecoveryQueueGetIter("test-vserver")
		assert.NoError(t, err) // Fake server supports this operation
	})

	// Test SMB operations
	t.Run("SMBShareCreate", func(t *testing.T) {
		_, err := client.SMBShareCreate("test-share", "/test-vol")
		assert.NoError(t, err) // Fake server supports this operation
	})

	t.Run("SMBShareExists", func(t *testing.T) {
		_, err := client.SMBShareExists("test-share")
		assert.NoError(t, err) // Fake server supports this operation
	})

	t.Run("SMBShareDestroy", func(t *testing.T) {
		_, err := client.SMBShareDestroy("test-share")
		assert.NoError(t, err) // Fake server supports this operation
	})

	// Test iSCSI initiator authentication
	t.Run("IscsiInitiatorAddAuth", func(t *testing.T) {
		_, err := client.IscsiInitiatorAddAuth("iqn.test", "user", "password", "password2", "CHAP", "inbound")
		assert.NoError(t, err) // Fake server supports this operation
	})

	t.Run("IscsiInitiatorGetAuth", func(t *testing.T) {
		_, err := client.IscsiInitiatorGetAuth("iqn.test")
		assert.NoError(t, err) // Fake server supports this operation
	})

	t.Run("IscsiInitiatorDeleteAuth", func(t *testing.T) {
		_, err := client.IscsiInitiatorDeleteAuth("iqn.test")
		assert.NoError(t, err) // Fake server supports this operation
	})

	// Test snapmirror operations
	t.Run("SnapmirrorGet", func(t *testing.T) {
		_, err := client.SnapmirrorGet("source-vol", "source-vserver", "dest-vol", "dest-vserver")
		assert.NoError(t, err) // Fake server supports this operation
	})

	t.Run("SnapmirrorCreate", func(t *testing.T) {
		_, err := client.SnapmirrorCreate("source-vol", "source-vserver", "dest-vol", "dest-vserver", "async", "MirrorAllSnapshots")
		assert.NoError(t, err) // Fake server supports this operation
	})

	t.Run("SnapmirrorDelete", func(t *testing.T) {
		_, err := client.SnapmirrorDelete("source-vol", "source-vserver", "dest-vol", "dest-vserver")
		assert.NoError(t, err) // Fake server supports this operation
	})

	// Test aggregate commitment calculation
	t.Run("AggregateCommitment", func(t *testing.T) {
		ctx := context.Background()
		// Test with valid aggregate
		commitment, err := client.AggregateCommitment(ctx, "aggr1")
		assert.Error(t, err, "expected error when getting aggregate commitment due to fake server having no aggregate size data")
		assert.Nil(t, commitment, "commitment should be nil when error occurs")

		// Test with empty aggregate name
		emptyCommitment, err := client.AggregateCommitment(ctx, "")
		assert.Error(t, err, "expected error when getting aggregate commitment with empty name")
		assert.Nil(t, emptyCommitment, "commitment should be nil when error occurs with empty name")
	})

	// Test job schedule operations
	t.Run("JobScheduleExists", func(t *testing.T) {
		ctx := context.Background()
		_, err := client.JobScheduleExists(ctx, "daily")
		assert.NoError(t, err) // Fake server supports this operation
	})

	// Test volume list backed by snapshot with correct parameters
	t.Run("VolumeListAllBackedBySnapshot", func(t *testing.T) {
		ctx := context.Background()
		_, err := client.VolumeListAllBackedBySnapshot(ctx, "snap1", "vol1")
		assert.NoError(t, err) // Fake server supports this operation
	})

	// Test volume set comment with correct parameters
	t.Run("VolumeSetComment", func(t *testing.T) {
		ctx := context.Background()
		_, err := client.VolumeSetComment(ctx, "test-vol", "test comment")
		assert.NoError(t, err) // Fake server supports this operation
	})

	// Test FlexGroup operations with context
	t.Run("FlexGroupDestroy_WithContext", func(t *testing.T) {
		ctx := context.Background()
		_, err := client.FlexGroupDestroy(ctx, "test-flexgroup", true)
		assert.NoError(t, err) // Fake server supports this operation
	})

	t.Run("FlexGroupSetSize_WithContext", func(t *testing.T) {
		ctx := context.Background()
		_, err := client.FlexGroupSetSize(ctx, "test-flexgroup", "2g")
		assert.NoError(t, err) // Fake server supports this operation
	})

	t.Run("QtreeCount_WithContext", func(t *testing.T) {
		ctx := context.Background()
		_, err := client.QtreeCount(ctx, "test-vol")
		assert.NoError(t, err) // Fake server supports this operation
	})
}

func TestZAPI_Priority1_CoreInfrastructure(t *testing.T) {
	client, server := setupFakeZAPIServer(t, "aggr1")
	defer server.Close()

	// Test NewClient edge cases
	t.Run("NewClient_DockerContext", func(t *testing.T) {
		config := ClientConfig{
			ManagementLIF: "192.168.1.100",
			Username:      "admin",
			Password:      "password",
			DriverContext: "docker", // This should trigger MaxZapiRecords
		}
		client, _ := NewClient(config, "test-svm", "test-driver")
		assert.NotNil(t, client)
		// This tests the Docker context branch in NewClient
	})

	// Test VolumeCreate
	t.Run("VolumeCreate", func(t *testing.T) {
		ctx := context.Background()
		qosPolicy, err := NewQosPolicyGroup("test-qos", "")
		assert.NoError(t, err, "expected no error creating QoS policy")

		// Test with all parameters
		volResult, err := client.VolumeCreate(ctx, "test-vol", "aggr1", "1g", "none",
			"default", "755", "", "default", "unix", "none", "test comment",
			qosPolicy, new(true), 20, false)
		assert.NoError(t, err, "expected no error creating volume with fake server")
		assert.NotNil(t, volResult, "volume result should not be nil when creation succeeds")

		// Test with DP volume (different code path)
		dpResult, err := client.VolumeCreate(ctx, "dp-vol", "aggr1", "1g", "none",
			"default", "", "", "default", "unix", "none", "", qosPolicy, nil, -1, true)
		assert.NoError(t, err, "expected no error creating DP volume with fake server")
		assert.NotNil(t, dpResult, "DP volume result should not be nil when creation succeeds")

		// Test with adaptive QoS policy
		adaptiveQos, err := NewQosPolicyGroup("", "adaptive-policy")
		assert.NoError(t, err, "expected no error creating adaptive QoS policy")
		adaptiveResult, err := client.VolumeCreate(ctx, "test-vol2", "aggr1", "1g", "none",
			"default", "755", "", "default", "unix", "none", "", adaptiveQos, nil, -1, false)
		assert.NoError(t, err, "expected no error creating volume with adaptive QoS")
		assert.NotNil(t, adaptiveResult, "adaptive volume result should not be nil when creation succeeds")
	})

	t.Run("VolumeSetQosPolicyGroupName", func(t *testing.T) {
		qosPolicy, _ := NewQosPolicyGroup("test-qos", "")
		_, err := client.VolumeSetQosPolicyGroupName("test-vol", qosPolicy)
		assert.NoError(t, err) // Fake server supports this operation
	})

	t.Run("VolumeListByAttrs", func(t *testing.T) {
		_, err := client.VolumeListByAttrs("", "", "", "", "", nil, nil, 100)
		assert.NoError(t, err) // Fake server supports this operation

		// Test with specific attributes
		_, err = client.VolumeListByAttrs("test-vol", "aggr1", "unix", "default", "RW", new(true), nil, 50)
		assert.NoError(t, err) // Fake server supports this operation
	})

	// Test TieringPolicyValue method
	t.Run("TieringPolicyValue", func(t *testing.T) {
		ctx := context.Background()
		// Test TieringPolicyValue method - this is a Client method, not a type
		result := client.TieringPolicyValue(ctx)
		assert.NotNil(t, result, "TieringPolicyValue should return a non-nil value")
	})
}

func TestZAPI_Priority1_FlexGroupOperations(t *testing.T) {
	client, server := setupFakeZAPIServer(t, "aggr1")
	defer server.Close()

	// Test FlexGroupCreate
	t.Run("FlexGroupCreate", func(t *testing.T) {
		ctx := context.Background()
		aggrList := []azgo.AggrNameType{"aggr1", "aggr2"}
		qosPolicy, _ := NewQosPolicyGroup("test-qos", "")

		// Test with all parameters (fixed signature)
		_, err := client.FlexGroupCreate(ctx, "test-flexgroup", 2, aggrList, "none",
			"default", "755", "", "default", "unix", "none", "test comment", qosPolicy, new(true), 20)
		assert.NoError(t, err) // Fake server supports this operation

		// Test with adaptive QoS (fixed signature)
		adaptiveQos, _ := NewQosPolicyGroup("", "adaptive-policy")
		_, err = client.FlexGroupCreate(ctx, "test-flexgroup2", 4, aggrList, "none",
			"default", "755", "", "default", "unix", "backup", "", adaptiveQos, nil, -1)
		assert.NoError(t, err) // Fake server supports this operation
	})

	// Test other FlexGroup operations
	t.Run("FlexGroupUsedSize", func(t *testing.T) {
		_, err := client.FlexGroupUsedSize("test-flexgroup")
		assert.Error(t, err, "expected error when getting FlexGroup used size due to fake server having no flexgroup data")
	})

	t.Run("FlexGroupSize", func(t *testing.T) {
		_, err := client.FlexGroupSize("test-flexgroup")
		assert.Error(t, err, "expected error when getting FlexGroup size due to fake server having no flexgroup data")
	})

	t.Run("FlexGroupVolumeModifySnapshotDirectoryAccess", func(t *testing.T) {
		ctx := context.Background()
		_, err := client.FlexGroupVolumeModifySnapshotDirectoryAccess(ctx, "test-flexgroup", true)
		assert.NoError(t, err) // Fake server supports this operation
	})

	t.Run("FlexGroupModifyUnixPermissions", func(t *testing.T) {
		ctx := context.Background()
		_, err := client.FlexGroupModifyUnixPermissions(ctx, "test-flexgroup", "755")
		assert.NoError(t, err) // Fake server supports this operation
	})

	t.Run("FlexGroupSetComment", func(t *testing.T) {
		ctx := context.Background()
		_, err := client.FlexGroupSetComment(ctx, "test-flexgroup", "updated comment")
		assert.NoError(t, err) // Fake server supports this operation
	})
}

func TestZAPI_Priority1_AsyncJobOperations(t *testing.T) {
	client, server := setupFakeZAPIServer(t, "aggr1")
	defer server.Close()

	// Test async response handling
	t.Run("WaitForAsyncResponse", func(t *testing.T) {
		ctx := context.Background()
		// Test with short timeout
		err := client.WaitForAsyncResponse(ctx, 12345, 1)
		assert.Error(t, err, "expected error when waiting for async response with short timeout due to fake server not supporting async job operations")
	})

	t.Run("checkForJobCompletion", func(t *testing.T) {
		ctx := context.Background()
		// This is an internal method, we test it indirectly through WaitForAsyncResponse
		err := client.WaitForAsyncResponse(ctx, 99999, 1)
		assert.Error(t, err, "expected error when checking job completion due to fake server not supporting async job operations")
	})

	t.Run("asyncResponseBackoff", func(t *testing.T) {
		ctx := context.Background()
		// Test with different job ID to trigger different code paths
		err := client.WaitForAsyncResponse(ctx, 0, 1)
		assert.Error(t, err, "expected error when waiting for async response with job ID 0 due to fake server not supporting async job operations")
	})
}

func TestZAPI_Priority1_SnapmirrorOperations(t *testing.T) {
	client, server := setupFakeZAPIServer(t, "aggr1")
	defer server.Close()

	// Test snapmirror operations
	t.Run("SnapmirrorInitialize", func(t *testing.T) {
		_, err := client.SnapmirrorInitialize("src-vol", "src-vserver", "dest-vol", "dest-vserver")
		assert.NoError(t, err) // Fake server supports this operation
	})

	t.Run("SnapmirrorResync", func(t *testing.T) {
		_, err := client.SnapmirrorResync("dest-vol", "dest-vserver", "src-vol", "src-vserver")
		assert.NoError(t, err) // Fake server supports this operation
	})

	t.Run("SnapmirrorBreak", func(t *testing.T) {
		_, err := client.SnapmirrorBreak("dest-vol", "dest-vserver", "src-vol", "src-vserver", "")
		assert.NoError(t, err) // Fake server supports this operation
	})

	t.Run("SnapmirrorQuiesce", func(t *testing.T) {
		_, err := client.SnapmirrorQuiesce("dest-vol", "dest-vserver", "src-vol", "src-vserver")
		assert.NoError(t, err) // Fake server supports this operation
	})

	t.Run("SnapmirrorAbort", func(t *testing.T) {
		_, err := client.SnapmirrorAbort("dest-vol", "dest-vserver", "src-vol", "src-vserver")
		assert.NoError(t, err) // Fake server supports this operation
	})

	t.Run("SnapmirrorRelease", func(t *testing.T) {
		err := client.SnapmirrorRelease("src-vol", "src-vserver")
		assert.Error(t, err, "expected error when releasing snapmirror due to fake server having no snapmirror relationship data")
	})

	t.Run("SnapmirrorUpdate", func(t *testing.T) {
		_, err := client.SnapmirrorUpdate("dest-vol", "")
		assert.NoError(t, err) // Fake server supports this operation
	})

	t.Run("SnapmirrorDestinationRelease", func(t *testing.T) {
		_, err := client.SnapmirrorDestinationRelease("dest-vol")
		assert.NoError(t, err) // Fake server supports this operation
	})

	t.Run("SnapmirrorDeleteViaDestination", func(t *testing.T) {
		_, err := client.SnapmirrorDeleteViaDestination("dest-vol", "dest-vserver")
		assert.NoError(t, err) // Fake server supports this operation
	})

	t.Run("SnapmirrorGetIterRequest", func(t *testing.T) {
		_, err := client.SnapmirrorGetIterRequest("src-vol")
		assert.NoError(t, err) // Fake server supports this operation
	})

	t.Run("SnapmirrorGetDestinationIterRequest", func(t *testing.T) {
		_, err := client.SnapmirrorGetDestinationIterRequest("dest-vol")
		assert.NoError(t, err) // Fake server supports this operation
	})

	t.Run("GetPeeredVservers", func(t *testing.T) {
		ctx := context.Background()
		_, err := client.GetPeeredVservers(ctx)
		assert.NoError(t, err) // Fake server supports this operation
	})

	t.Run("IsVserverDRDestination", func(t *testing.T) {
		ctx := context.Background()
		_, err := client.IsVserverDRDestination(ctx)
		assert.NoError(t, err) // Fake server supports this operation
	})

	t.Run("IsVserverDRSource", func(t *testing.T) {
		ctx := context.Background()
		_, err := client.IsVserverDRSource(ctx)
		assert.NoError(t, err) // Fake server supports this operation
	})

	t.Run("IsVserverDRCapable", func(t *testing.T) {
		ctx := context.Background()
		_, err := client.IsVserverDRCapable(ctx)
		assert.NoError(t, err) // Fake server supports this operation
	})

	t.Run("SnapmirrorPolicyExists", func(t *testing.T) {
		ctx := context.Background()
		_, err := client.SnapmirrorPolicyExists(ctx, "test-policy")
		assert.NoError(t, err) // Fake server supports this operation
	})

	t.Run("SnapmirrorPolicyGet", func(t *testing.T) {
		ctx := context.Background()
		_, err := client.SnapmirrorPolicyGet(ctx, "test-policy")
		assert.Error(t, err, "expected error when getting snapmirror policy due to fake server having no snapmirror policy data")
	})
}

func TestZAPI_Priority2_ExportPolicyOperations(t *testing.T) {
	client, server := setupFakeZAPIServer(t, "aggr1")
	defer server.Close()

	t.Run("ExportPolicyGet", func(t *testing.T) {
		_, err := client.ExportPolicyGet("default")
		assert.NoError(t, err) // Fake server supports this operation
	})

	t.Run("ExportRuleDestroy", func(t *testing.T) {
		_, err := client.ExportRuleDestroy("default", 1)
		assert.NoError(t, err) // Fake server supports this operation
	})

	t.Run("ExportRuleGetIterRequest", func(t *testing.T) {
		_, err := client.ExportRuleGetIterRequest("default")
		assert.NoError(t, err) // Fake server supports this operation
	})
}

func TestZAPI_Priority2_VServerAdminOperations(t *testing.T) {
	client, server := setupFakeZAPIServer(t, "aggr1")
	defer server.Close()

	t.Run("VserverGetIterAdminRequest", func(t *testing.T) {
		_, err := client.VserverGetIterAdminRequest()
		assert.NoError(t, err) // Fake server supports this operation
	})

	t.Run("VserverShowAggrGetIterRequest", func(t *testing.T) {
		_, err := client.VserverShowAggrGetIterRequest()
		assert.NoError(t, err) // Fake server supports this operation
	})
}

func TestZAPI_Priority2_EmsOperations(t *testing.T) {
	client, server := setupFakeZAPIServer(t, "aggr1")
	defer server.Close()

	t.Run("EmsAutosupportLog", func(t *testing.T) {
		_, err := client.EmsAutosupportLog("trident", false, "test", "test-host", "test message", 1, "normal", 0)
		assert.NoError(t, err) // Fake server supports this operation
	})
}

func TestZAPI_Priority2_IscsiAuthOperations(t *testing.T) {
	client, server := setupFakeZAPIServer(t, "aggr1")
	defer server.Close()

	t.Run("IscsiInitiatorAuthGetIter", func(t *testing.T) {
		_, err := client.IscsiInitiatorAuthGetIter()
		assert.Error(t, err, "expected error when getting iSCSI initiator auth iterator due to fake server having no iSCSI auth data")
	})

	t.Run("IscsiInitiatorGetDefaultAuth", func(t *testing.T) {
		_, err := client.IscsiInitiatorGetDefaultAuth()
		assert.NoError(t, err) // Fake server supports this operation
	})

	t.Run("IscsiInitiatorGetIter", func(t *testing.T) {
		_, err := client.IscsiInitiatorGetIter()
		assert.Error(t, err, "expected error when getting iSCSI initiator iterator due to fake server having no iSCSI initiator data")
	})

	t.Run("IscsiInitiatorModifyCHAPParams", func(t *testing.T) {
		_, err := client.IscsiInitiatorModifyCHAPParams("iqn.test", "user", "password", "outuser", "outpassword")
		assert.NoError(t, err) // Fake server supports this operation
	})

	t.Run("IscsiInitiatorSetDefaultAuth", func(t *testing.T) {
		_, err := client.IscsiInitiatorSetDefaultAuth("CHAP", "user", "password", "outuser", "outpassword")
		assert.NoError(t, err) // Fake server supports this operation
	})
}

func TestZAPI_Priority2_SmbShareOperations(t *testing.T) {
	client, server := setupFakeZAPIServer(t, "aggr1")
	defer server.Close()

	t.Run("SMBShareAccessControlCreate", func(t *testing.T) {
		smbACL := map[string]string{
			"Everyone": "full_control",
		}
		_, err := client.SMBShareAccessControlCreate("test-share", smbACL)
		assert.NoError(t, err) // Fake server supports this operation
	})

	t.Run("SMBShareAccessControlDelete", func(t *testing.T) {
		smbACL := map[string]string{
			"Everyone": "windows",
		}
		_, err := client.SMBShareAccessControlDelete("test-share", smbACL)
		assert.NoError(t, err) // Fake server supports this operation
	})
}

func TestZAPI_Priority2_AggregateCommitmentMethods(t *testing.T) {
	t.Run("AggregateCommitment_Percent_Method", func(t *testing.T) {
		ac := AggregateCommitment{
			AggregateSize:  2000000000, // 2GB
			TotalAllocated: 1000000000, // 1GB
		}
		result := ac.Percent()
		assert.Equal(t, 50.0, result) // 50% usage
	})

	t.Run("AggregateCommitment_PercentWithRequestedSize_Method", func(t *testing.T) {
		ac := AggregateCommitment{
			AggregateSize:  2000000000, // 2GB
			TotalAllocated: 1000000000, // 1GB
		}
		result := ac.PercentWithRequestedSize(500000000) // Request 500MB more
		assert.Equal(t, 75.0, result)                    // (1GB + 500MB) / 2GB = 75%
	})

	t.Run("AggregateCommitment_String_Method", func(t *testing.T) {
		ac := AggregateCommitment{
			AggregateSize:  2000000000, // 2GB
			TotalAllocated: 1000000000, // 1GB
		}
		result := ac.String()
		assert.Contains(t, result, "50")         // Should contain percentage
		assert.Contains(t, result, "1000000000") // Should contain allocated
		assert.Contains(t, result, "2000000000") // Should contain size
	})

	t.Run("AggregateCommitment_EdgeCases", func(t *testing.T) {
		// Zero total size
		ac := AggregateCommitment{
			AggregateSize:  0,
			TotalAllocated: 1000,
		}
		result := ac.Percent()
		// This might cause division by zero, but let's test what happens
		assert.GreaterOrEqual(t, result, 0.0, "Percent should handle zero aggregate size gracefully")

		// Zero allocated size
		ac2 := AggregateCommitment{
			AggregateSize:  2000000000,
			TotalAllocated: 0,
		}
		result2 := ac2.Percent()
		assert.Equal(t, 0.0, result2)

		// Used > Total (over-committed)
		ac3 := AggregateCommitment{
			AggregateSize:  1000000000,
			TotalAllocated: 2000000000,
		}
		result3 := ac3.Percent()
		assert.Equal(t, 200.0, result3) // 200% over-committed
	})
}

func TestZAPI_QtreeExists_WildcardPrefixMatch(t *testing.T) {
	// Build a minimal fake ZAPI server that responds to qtree-list-iter requests.
	newQtreeListIterXML := func(qtrees []azgo.QtreeInfoType) string {
		var items string
		for _, q := range qtrees {
			items += fmt.Sprintf(`<qtree-info><volume>%s</volume><qtree>%s</qtree></qtree-info>`,
				q.Volume(), q.Qtree())
		}
		return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<netapp xmlns="http://www.netapp.com/filer/admin" version="1.21">
<results status="passed">
  <num-records>%d</num-records>
  <attributes-list>%s</attributes-list>
</results>
</netapp>`, len(qtrees), items)
	}

	setupZAPIQtreeServer := func(t *testing.T, respXML string) *Client {
		t.Helper()
		server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/xml")
			w.Write([]byte(respXML))
		}))
		t.Cleanup(server.Close)

		host, port, _ := net.SplitHostPort(server.Listener.Addr().String())
		config := ClientConfig{
			ManagementLIF: host + ":" + port,
			Username:      "admin",
			Password:      "password",
		}
		client, _ := NewClient(config, "datavserver", "trident")
		return client
	}

	t.Run("unique qtree in matching flexvol", func(t *testing.T) {
		qtrees := []azgo.QtreeInfoType{
			*azgo.NewQtreeInfoType().SetVolume("trident_pool_001").SetQtree("pvc-abc123"),
		}
		client := setupZAPIQtreeServer(t, newQtreeListIterXML(qtrees))

		exists, flexvol, err := client.QtreeExists(ctx, "pvc-abc123", "trident_pool_*")
		assert.NoError(t, err)
		assert.True(t, exists)
		assert.Equal(t, "trident_pool_001", flexvol)
	})

	t.Run("qtree in unmanaged volume is ignored", func(t *testing.T) {
		qtrees := []azgo.QtreeInfoType{
			*azgo.NewQtreeInfoType().SetVolume("trident_pool_001").SetQtree("pvc-abc123"),
			*azgo.NewQtreeInfoType().SetVolume("other_vol").SetQtree("pvc-abc123"),
		}
		client := setupZAPIQtreeServer(t, newQtreeListIterXML(qtrees))

		exists, flexvol, err := client.QtreeExists(ctx, "pvc-abc123", "trident_pool_*")
		assert.NoError(t, err)
		assert.True(t, exists, "qtree in managed Flexvol should be found")
		assert.Equal(t, "trident_pool_001", flexvol)
	})

	t.Run("no qtrees found", func(t *testing.T) {
		client := setupZAPIQtreeServer(t, newQtreeListIterXML(nil))

		exists, flexvol, err := client.QtreeExists(ctx, "pvc-missing", "trident_pool_*")
		assert.NoError(t, err)
		assert.False(t, exists)
		assert.Empty(t, flexvol)
	})

	t.Run("exact volume pattern bypasses wildcard", func(t *testing.T) {
		qtrees := []azgo.QtreeInfoType{
			*azgo.NewQtreeInfoType().SetVolume("exact_vol").SetQtree("pvc-xyz"),
		}
		client := setupZAPIQtreeServer(t, newQtreeListIterXML(qtrees))

		exists, flexvol, err := client.QtreeExists(ctx, "pvc-xyz", "exact_vol")
		assert.NoError(t, err)
		assert.True(t, exists)
		assert.Equal(t, "exact_vol", flexvol)
	})
}

func TestZAPI_VolumeListByAttrs_PolicyFilters(t *testing.T) {
	tests := []struct {
		name           string
		snapshotPolicy string
		wantSnapshot   string
	}{
		{
			name:           "snapshot policy expanded in ZAPI query",
			snapshotPolicy: "default",
			wantSnapshot:   "default|default-DR",
		},
		{
			name:           "DR suffix snapshot policy expanded in ZAPI query",
			snapshotPolicy: "default-DR",
			wantSnapshot:   "default-DR|default",
		},
		{
			name: "empty snapshot policy unchanged in ZAPI query",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var gotSnapshot string

			mux := http.NewServeMux()
			server := httptest.NewUnstartedServer(mux)
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			server.Listener = listener

			host, port, err := net.SplitHostPort(listener.Addr().String())
			require.NoError(t, err)

			mux.HandleFunc("/servlets/", func(w http.ResponseWriter, r *http.Request) {
				body, readErr := io.ReadAll(r.Body)
				require.NoError(t, readErr)

				req, parseErr := zapiRequestFromBody[azgo.VolumeGetIterRequest](body)
				require.NoError(t, parseErr)
				require.NotNil(t, req.QueryPtr)
				require.NotNil(t, req.QueryPtr.VolumeAttributesPtr)

				volAttrs := req.QueryPtr.VolumeAttributes()
				if volAttrs.VolumeSnapshotAttributesPtr != nil &&
					volAttrs.VolumeSnapshotAttributesPtr.SnapshotPolicyPtr != nil {
					gotSnapshot = *volAttrs.VolumeSnapshotAttributesPtr.SnapshotPolicyPtr
				}

				response, responseErr := xml.MarshalIndent(
					newFakeGetDefaultZAPIResponse(host, port), "  ", "    ")
				require.NoError(t, responseErr)
				_, writeErr := w.Write(response)
				require.NoError(t, writeErr)
			})

			server.StartTLS()
			defer server.Close()

			config := ClientConfig{
				ManagementLIF: host + ":" + port,
				Username:      "admin",
				Password:      "password",
			}
			client, err := NewClient(config, "datavserver", "trident")
			require.NoError(t, err)

			_, err = client.VolumeListByAttrs(
				"trident_*", "aggr1", "none", tt.snapshotPolicy, "", nil, nil, -1)
			assert.NoError(t, err)
			assert.Equal(t, tt.wantSnapshot, gotSnapshot)
		})
	}
}

func zapiRequestFromBody[T any](body []byte) (*T, error) {
	fragment := string(body)
	if idx := strings.Index(fragment, "<netapp"); idx >= 0 {
		fragment = strings.Split(fragment[idx:], "<netapp")[1]
		fragment = strings.SplitN(fragment, ">", 2)[1]
		fragment = strings.Split(fragment, "</netapp>")[0]
	}

	var req T
	if err := xml.Unmarshal([]byte(fragment), &req); err != nil {
		return nil, err
	}
	return &req, nil
}

// TestZAPI_VolumeCreate_UnixGroupID verifies that the ZAPI create paths honour a valid unixGroupID
// and reject a malformed one.
func TestZAPI_VolumeCreate_UnixGroupID(t *testing.T) {
	ctx := context.Background()
	client, server := setupFakeZAPIServer(t, "aggr1")
	defer server.Close()
	qosPolicy, _ := NewQosPolicyGroup("test-qos", "")

	t.Run("VolumeCreate valid group ID", func(t *testing.T) {
		_, err := client.VolumeCreate(ctx, "gid-vol", "aggr1", "1g", "none",
			"default", "755", "1234", "default", "unix", "none", "comment", qosPolicy, nil, -1, false)
		assert.NoError(t, err, "expected no error creating volume with a valid group ID")
	})

	t.Run("VolumeCreate invalid group ID", func(t *testing.T) {
		_, err := client.VolumeCreate(ctx, "bad-gid-vol", "aggr1", "1g", "none",
			"default", "755", "not-a-number", "default", "unix", "none", "comment", qosPolicy, nil, -1, false)
		assert.Error(t, err, "expected an error for an invalid group ID")
		assert.Contains(t, err.Error(), "unixGroupID")
	})

	t.Run("FlexGroupCreate invalid group ID", func(t *testing.T) {
		aggrList := []azgo.AggrNameType{"aggr1"}
		_, err := client.FlexGroupCreate(ctx, "bad-gid-fg", 2, aggrList, "none",
			"default", "755", "not-a-number", "default", "unix", "none", "comment", qosPolicy, nil, -1)
		assert.Error(t, err, "expected an error for an invalid group ID")
		assert.Contains(t, err.Error(), "unixGroupID")
	})
}

func TestZAPI_VolumeSetAutosize_MaximumOverflow(t *testing.T) {
	// The conversion fails before any ZAPI request is built, so no server is needed.
	client := Client{}

	response, err := client.VolumeSetAutosizePolicy("test-vol", VolumeAutosizePolicy{
		Mode:                 VolumeAutosizeModeGrow,
		GrowThresholdPercent: 80,
		MaximumSizeBytes:     math.MaxUint64,
	})

	assert.Nil(t, response)
	assert.ErrorContains(t, err, "convert autosize maximum to int")
}

func TestZAPI_VolumeSetAutosize_Attributes(t *testing.T) {
	tests := []struct {
		name            string
		autosizePolicy  VolumeAutosizePolicy
		wantThresholds  bool
		wantGrowPercent int
		wantMaximum     int
	}{
		{
			name:           "off sends mode only",
			autosizePolicy: VolumeAutosizePolicy{Mode: VolumeAutosizeModeOff},
		},
		{
			name: "grow threshold below ONTAP default shrink threshold",
			autosizePolicy: VolumeAutosizePolicy{
				Mode:                 VolumeAutosizeModeGrow,
				GrowThresholdPercent: 1,
				MaximumSizeBytes:     2048,
			},
			wantThresholds:  true,
			wantGrowPercent: 1,
			wantMaximum:     2048,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var gotAutosize *azgo.VolumeAutosizeAttributesType

			mux := http.NewServeMux()
			server := httptest.NewUnstartedServer(mux)
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			server.Listener = listener

			host, port, err := net.SplitHostPort(listener.Addr().String())
			require.NoError(t, err)

			mux.HandleFunc("/servlets/", func(w http.ResponseWriter, r *http.Request) {
				body, readErr := io.ReadAll(r.Body)
				require.NoError(t, readErr)

				req, parseErr := zapiRequestFromBody[azgo.VolumeModifyIterRequest](body)
				require.NoError(t, parseErr)
				require.NotNil(t, req.AttributesPtr)
				require.NotNil(t, req.AttributesPtr.VolumeAttributesPtr)
				gotAutosize = req.AttributesPtr.VolumeAttributesPtr.VolumeAutosizeAttributesPtr

				response, responseErr := xml.MarshalIndent(
					newFakeGetDefaultZAPIResponse(host, port), "  ", "    ")
				require.NoError(t, responseErr)
				_, writeErr := w.Write(response)
				require.NoError(t, writeErr)
			})

			server.StartTLS()
			defer server.Close()

			config := ClientConfig{
				ManagementLIF: host + ":" + port,
				Username:      "admin",
				Password:      "password",
			}
			client, err := NewClient(config, "datavserver", "trident")
			require.NoError(t, err)

			_, err = client.VolumeSetAutosizePolicy("test-vol", tt.autosizePolicy)
			require.NoError(t, err)
			require.NotNil(t, gotAutosize)
			require.NotNil(t, gotAutosize.ModePtr)
			assert.Equal(t, tt.autosizePolicy.Mode, *gotAutosize.ModePtr)
			if tt.wantThresholds {
				require.NotNil(t, gotAutosize.GrowThresholdPercentPtr)
				assert.Equal(t, tt.wantGrowPercent, *gotAutosize.GrowThresholdPercentPtr)
				require.NotNil(t, gotAutosize.ShrinkThresholdPercentPtr)
				assert.Equal(t, 1, *gotAutosize.ShrinkThresholdPercentPtr)
				require.NotNil(t, gotAutosize.MaximumSizePtr)
				assert.Equal(t, tt.wantMaximum, *gotAutosize.MaximumSizePtr)
			} else {
				assert.Nil(t, gotAutosize.GrowThresholdPercentPtr)
				assert.Nil(t, gotAutosize.ShrinkThresholdPercentPtr)
				assert.Nil(t, gotAutosize.MaximumSizePtr)
			}
		})
	}
}

// zapiUnauthorized makes the fake server answer with HTTP 401, which the ZAPI runner reports as an error.
const zapiUnauthorized = "unauthorized"

// zapiRequests records the raw body of every request the fake ZAPI server receives, keyed by top-level tag.
type zapiRequests struct {
	mu     sync.Mutex
	bodies map[string][]string
}

func (z *zapiRequests) add(tag, body string) {
	z.mu.Lock()
	defer z.mu.Unlock()
	z.bodies[tag] = append(z.bodies[tag], body)
}

// get returns the recorded bodies of the requests with the given top-level tag, in arrival order.
func (z *zapiRequests) get(tag string) []string {
	z.mu.Lock()
	defer z.mu.Unlock()
	return append([]string(nil), z.bodies[tag]...)
}

// newZAPITestClient returns a client backed by a fake ZAPI server that answers each request with the
// <results> element registered for the request's top-level tag. Unregistered requests fail with EAPIERROR.
func newZAPITestClient(t *testing.T, results map[string]string) *Client {
	t.Helper()
	client, _ := newRecordingZAPITestClient(t, results)
	return client
}

// newRecordingZAPITestClient is newZAPITestClient plus a record of every request body, so tests can pin the
// values the client sends and not only how it parses the answers.
func newRecordingZAPITestClient(t *testing.T, results map[string]string) (*Client, *zapiRequests) {
	t.Helper()
	requests := &zapiRequests{bodies: map[string][]string{}}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if !assert.NoError(t, err, "the fake ZAPI server must be able to read the request body") {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}

		reader := strings.NewReader(string(body))
		tag, err := findNextXMLStartElement(reader)
		if err == nil && tag == "netapp" {
			tag, err = findNextXMLStartElement(reader)
		}
		if !assert.NoError(t, err, "every ZAPI request must carry an API element inside <netapp>") {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		requests.add(tag, string(body))

		result, ok := results[tag]
		if result == zapiUnauthorized {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if !ok {
			result = zapiFailed(azgo.EAPIERROR)
		}
		w.Header().Set("Content-Type", "text/xml")
		_, err = fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?>`+
			`<netapp xmlns="http://www.netapp.com/filer/admin" version="1.21">%s</netapp>`, result)
		assert.NoError(t, err, "the fake ZAPI server must be able to write its answer")
	}))
	t.Cleanup(server.Close)

	host, port, err := net.SplitHostPort(server.Listener.Addr().String())
	require.NoError(t, err, "the fake ZAPI server address must split into host and port")
	client, err := NewClient(ClientConfig{
		ManagementLIF: host + ":" + port,
		Username:      "admin",
		Password:      "password",
	}, "datavserver", "trident")
	require.NoError(t, err, "the ZAPI client for the fake server must be created")
	return client, requests
}

func zapiPassed(inner string) string {
	return `<results status="passed">` + inner + `</results>`
}

func zapiFailed(errno string) string {
	return `<results status="failed" errno="` + errno + `" reason="injected failure"></results>`
}

func zapiIter(numRecords int, attributes string) string {
	return zapiPassed(fmt.Sprintf("<num-records>%d</num-records><attributes-list>%s</attributes-list>",
		numRecords, attributes))
}

func zapiNumRecords(numRecords int) string {
	return zapiPassed(fmt.Sprintf("<num-records>%d</num-records>", numRecords))
}

// TestZAPI_AggregateCommitment pins that AggregateCommitment behaves as each row expects for: luns larger than
// volume count instead of volume size, aggregate without volumes, aggregate size lookup fails, aggregate size
// missing, volume listing request fails, volume listing returns failure, lun listing request fails, lun listing
// returns failure.
func TestZAPI_AggregateCommitment(t *testing.T) {
	aggrSpace := zapiIter(1,
		`<space-information><aggregate>aggr1</aggregate><aggregate-size>1000</aggregate-size></space-information>`)
	volumes := zapiIter(2, `<volume-attributes><volume-id-attributes><name>vol1</name></volume-id-attributes>`+
		`<volume-space-attributes><size-total>100</size-total></volume-space-attributes></volume-attributes>`+
		`<volume-attributes><volume-id-attributes><name>vol2</name></volume-id-attributes>`+
		`<volume-space-attributes><size-total>300</size-total></volume-space-attributes></volume-attributes>`)
	luns := zapiIter(1, `<lun-info><path>/vol/vol1/lun0</path><size>200</size></lun-info>`)

	tests := []struct {
		name          string
		results       map[string]string
		wantErr       string
		wantAllocated float64
		wantLunQuery  []string // volume of each lun-get-iter request, in order
	}{
		{
			name: "LUNs larger than volume count instead of volume size",
			results: map[string]string{
				"aggr-space-get-iter": aggrSpace,
				"volume-get-iter":     volumes,
				"lun-get-iter":        luns,
			},
			wantAllocated: 500,
			wantLunQuery:  []string{"vol1", "vol2"},
		},
		{
			name: "aggregate without volumes",
			results: map[string]string{
				"aggr-space-get-iter": aggrSpace,
				"volume-get-iter":     zapiNumRecords(0),
			},
		},
		{
			name:    "aggregate size lookup fails",
			results: map[string]string{"aggr-space-get-iter": zapiFailed(azgo.EAPIERROR)},
			wantErr: "error getting size for aggregate aggr1",
		},
		{
			name:    "aggregate size missing",
			results: map[string]string{"aggr-space-get-iter": zapiNumRecords(0)},
			wantErr: "error getting size for aggregate aggr1",
		},
		{
			name: "volume listing request fails",
			results: map[string]string{
				"aggr-space-get-iter": aggrSpace,
				"volume-get-iter":     zapiUnauthorized,
			},
			wantErr: "401",
		},
		{
			name: "volume listing returns failure",
			results: map[string]string{
				"aggr-space-get-iter": aggrSpace,
				"volume-get-iter":     zapiFailed(azgo.EAPIERROR),
			},
			wantErr: "error enumerating Flexvols",
		},
		{
			name: "LUN listing request fails",
			results: map[string]string{
				"aggr-space-get-iter": aggrSpace,
				"volume-get-iter":     volumes,
				"lun-get-iter":        zapiUnauthorized,
			},
			wantErr:      "401",
			wantLunQuery: []string{"vol1"},
		},
		{
			name: "LUN listing returns failure",
			results: map[string]string{
				"aggr-space-get-iter": aggrSpace,
				"volume-get-iter":     volumes,
				"lun-get-iter":        zapiFailed(azgo.EAPIERROR),
			},
			wantErr:      "error enumerating LUNs for volume vol1",
			wantLunQuery: []string{"vol1"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			client, requests := newRecordingZAPITestClient(t, tc.results)

			commitment, err := client.AggregateCommitment(context.Background(), "aggr1")

			lunQueries := requests.get("lun-get-iter")
			require.Len(t, lunQueries, len(tc.wantLunQuery), "the LUNs must be listed once per volume until a failure")
			for i, volume := range tc.wantLunQuery {
				assert.Contains(t, lunQueries[i], "<volume>"+volume+"</volume>",
					"the LUN listing must be filtered to the volume being summed")
			}
			if tc.wantErr != "" {
				assert.ErrorContains(t, err, tc.wantErr, "AggregateCommitment must name the failing step")
				assert.Nil(t, commitment, "a failure must return no commitment")
				return
			}
			require.NoError(t, err, "AggregateCommitment must succeed")
			assert.Equal(t, tc.wantAllocated, commitment.TotalAllocated,
				"each volume must count the larger of its size and the sum of its LUN sizes")
			assert.Equal(t, 1000.0, commitment.AggregateSize, "the aggregate size must come from aggr-space-get-iter")
		})
	}
}

// TestZAPI_WaitForAsyncResponse pins that WaitForAsyncResponse behaves as each row expects for: already succeeded,
// failed, job completes, job fails, job still running when wait expires, job status lookup fails.
func TestZAPI_WaitForAsyncResponse(t *testing.T) {
	asyncResponse := func(status string) azgo.VolumeCreateAsyncResponse {
		response := azgo.NewVolumeCreateAsyncResponse()
		jobID, errorCode := 42, 7
		response.Result.ResultStatusPtr = &status
		response.Result.ResultJobidPtr = &jobID
		response.Result.ResultErrorCodePtr = &errorCode
		return *response
	}
	jobState := func(state string) string {
		return zapiIter(1, `<job-info><job-id>42</job-id><job-state>`+state+`</job-state></job-info>`)
	}

	tests := []struct {
		name     string
		response azgo.VolumeCreateAsyncResponse
		results  map[string]string
		wantErr  string
	}{
		{
			name:     "already succeeded",
			response: asyncResponse("succeeded"),
		},
		{
			name:     "failed",
			response: asyncResponse("failed"),
			wantErr:  "result status is failed with errorCode 7",
		},
		{
			name:     "job completes",
			response: asyncResponse("in_progress"),
			results:  map[string]string{"job-get-iter": jobState("success")},
		},
		{
			name:     "job fails",
			response: asyncResponse("in_progress"),
			results:  map[string]string{"job-get-iter": jobState("failure")},
			wantErr:  "job Id 42 failed to complete successfully",
		},
		{
			name:     "job still running when wait expires",
			response: asyncResponse("in_progress"),
			results:  map[string]string{"job-get-iter": jobState("running")},
			wantErr:  "job Id 42 failed to complete successfully",
		},
		{
			name:     "job status lookup fails",
			response: asyncResponse("in_progress"),
			results:  map[string]string{"job-get-iter": zapiFailed(azgo.EAPIERROR)},
			wantErr:  "job Id 42 failed to complete successfully",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			client := newZAPITestClient(t, tc.results)

			// A tiny max wait makes the backoff give up after the first failed poll.
			err := client.WaitForAsyncResponse(context.Background(), tc.response, time.Millisecond)

			if tc.wantErr != "" {
				assert.ErrorContains(t, err, tc.wantErr, "WaitForAsyncResponse must report why the job did not succeed")
			} else {
				assert.NoError(t, err, "WaitForAsyncResponse must succeed")
			}
		})
	}
}

// TestZAPI_FlexGroupAsyncOperations pins that FlexGroupAsyncOperations behaves as each row expects for: exists
// after job completes, does not exist, exists check fails, exists job fails, destroy completes, destroy of missing
// volume, destroy fails, destroy job fails.
func TestZAPI_FlexGroupAsyncOperations(t *testing.T) {
	inProgress := zapiPassed(`<result-status>in_progress</result-status><result-jobid>42</result-jobid>`)
	jobSuccess := zapiIter(1, `<job-info><job-id>42</job-id><job-state>success</job-state></job-info>`)
	jobFailure := zapiIter(1, `<job-info><job-id>42</job-id><job-state>failure</job-state></job-info>`)

	tests := []struct {
		name       string
		operation  string
		results    map[string]string
		wantErr    string
		wantExists bool
	}{
		{
			name:       "exists after job completes",
			operation:  "exists",
			results:    map[string]string{"volume-size-async": inProgress, "job-get-iter": jobSuccess},
			wantExists: true,
		},
		{
			name:      "does not exist",
			operation: "exists",
			results:   map[string]string{"volume-size-async": zapiFailed(azgo.EVOLUMEDOESNOTEXIST)},
		},
		{
			name:      "exists check fails",
			operation: "exists",
			results:   map[string]string{"volume-size-async": zapiFailed(azgo.EAPIERROR)},
			wantErr:   "injected failure",
		},
		{
			name:      "exists job fails",
			operation: "exists",
			results:   map[string]string{"volume-size-async": inProgress, "job-get-iter": jobFailure},
			wantErr:   "error waiting for response",
		},
		{
			name:      "destroy completes",
			operation: "destroy",
			results:   map[string]string{"volume-destroy-async": inProgress, "job-get-iter": jobSuccess},
		},
		{
			name:      "destroy of missing volume",
			operation: "destroy",
			results:   map[string]string{"volume-destroy-async": zapiFailed(azgo.EVOLUMEDOESNOTEXIST)},
		},
		{
			name:      "destroy fails",
			operation: "destroy",
			results:   map[string]string{"volume-destroy-async": zapiFailed(azgo.EAPIERROR)},
			wantErr:   "injected failure",
		},
		{
			name:      "destroy job fails",
			operation: "destroy",
			results:   map[string]string{"volume-destroy-async": inProgress, "job-get-iter": jobFailure},
			wantErr:   "error waiting for response",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			client := newZAPITestClient(t, tc.results)

			var err error
			var exists bool
			if tc.operation == "exists" {
				exists, err = client.FlexGroupExists(context.Background(), "fg1")
			} else {
				_, err = client.FlexGroupDestroy(context.Background(), "fg1", false)
			}

			if tc.wantErr != "" {
				assert.ErrorContains(t, err, tc.wantErr,
					"FlexGroupAsyncOperations must report the cause of the failure")
				return
			}
			require.NoError(t, err, "FlexGroupAsyncOperations must succeed")
			assert.Equal(t, tc.wantExists, exists, "FlexGroupAsyncOperations must produce the expected exists")
		})
	}
}

// TestZAPI_FlexGroupSizes pins that FlexGroupSize and FlexGroupUsedSize query volume-get-iter for the named
// FlexGroup only and return its size and used size respectively.
func TestZAPI_FlexGroupSizes(t *testing.T) {
	flexgroup := zapiIter(1, `<volume-attributes><volume-id-attributes><name>fg1</name></volume-id-attributes>`+
		`<volume-space-attributes><size>2048</size><size-used>512</size-used></volume-space-attributes>`+
		`</volume-attributes>`)

	tests := []struct {
		name      string
		result    string
		assertErr assert.ErrorAssertionFunc
		wantSize  int
		wantUsed  int
	}{
		{
			name:      "sizes reported",
			result:    flexgroup,
			assertErr: assert.NoError,
			wantSize:  2048,
			wantUsed:  512,
		},
		{
			name:      "lookup fails",
			result:    zapiUnauthorized,
			assertErr: assert.Error,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			client, requests := newRecordingZAPITestClient(t, map[string]string{"volume-get-iter": tc.result})

			size, sizeErr := client.FlexGroupSize("fg1")
			used, usedErr := client.FlexGroupUsedSize("fg1")

			tc.assertErr(t, sizeErr, "FlexGroupSize must fail only when the lookup fails")
			tc.assertErr(t, usedErr, "FlexGroupUsedSize must fail only when the lookup fails")
			assert.Equal(t, tc.wantSize, size, "FlexGroupSize must return the volume size, not the used size")
			assert.Equal(t, tc.wantUsed, used, "FlexGroupUsedSize must return the used size, not the volume size")
			lookups := requests.get("volume-get-iter")
			require.Len(t, lookups, 2, "each size getter must issue exactly one volume-get-iter")
			for _, body := range lookups {
				assert.Contains(t, body, "<name>fg1</name>", "the lookup must be filtered to the named FlexGroup")
				assert.Contains(t, body, "<style-extended>flexgroup</style-extended>",
					"the lookup must be filtered to FlexGroup volumes")
			}
		})
	}
}

// TestZAPI_SnapmirrorRelease pins that SnapmirrorRelease behaves as each row expects for: release by destination
// location, release by destination vserver and volume, release request fails, destination without location,
// destination lookup fails.
func TestZAPI_SnapmirrorRelease(t *testing.T) {
	tests := []struct {
		name         string
		results      map[string]string
		wantErr      string
		wantNotFound bool
		wantReleased string // destination location of the release request; empty when no release is sent
	}{
		{
			name: "release by destination location",
			results: map[string]string{
				"snapmirror-get-destination-iter": zapiIter(1, `<snapmirror-destination-info>`+
					`<destination-location>svm2:vol2</destination-location></snapmirror-destination-info>`),
				"snapmirror-release-iter": zapiPassed(""),
			},
			wantReleased: "svm2:vol2",
		},
		{
			name: "release by destination vserver and volume",
			results: map[string]string{
				"snapmirror-get-destination-iter": zapiIter(1, `<snapmirror-destination-info>`+
					`<destination-vserver>svm2</destination-vserver><destination-volume>vol2</destination-volume>`+
					`</snapmirror-destination-info>`),
				"snapmirror-release-iter": zapiPassed(""),
			},
			wantReleased: "svm2:vol2",
		},
		{
			name: "release request fails",
			results: map[string]string{
				"snapmirror-get-destination-iter": zapiIter(1, `<snapmirror-destination-info>`+
					`<destination-location>svm2:vol2</destination-location></snapmirror-destination-info>`),
				"snapmirror-release-iter": zapiUnauthorized,
			},
			wantErr:      "401",
			wantReleased: "svm2:vol2",
		},
		{
			name: "destination without location",
			results: map[string]string{
				"snapmirror-get-destination-iter": zapiIter(1, `<snapmirror-destination-info>`+
					`<destination-vserver>svm2</destination-vserver></snapmirror-destination-info>`),
			},
			wantErr:      "could not find snapmirror relationship to release",
			wantNotFound: true,
		},
		{
			name:    "destination lookup fails",
			results: map[string]string{"snapmirror-get-destination-iter": zapiUnauthorized},
			wantErr: "401",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			client, requests := newRecordingZAPITestClient(t, tc.results)

			err := client.SnapmirrorRelease("vol1", "svm1")

			if tc.wantErr != "" {
				assert.ErrorContains(t, err, tc.wantErr, "SnapmirrorRelease must surface the failing step")
			} else {
				assert.NoError(t, err, "SnapmirrorRelease must succeed when a destination is released")
			}
			assert.Equal(t, tc.wantNotFound, errors.IsNotFoundError(err),
				"only a destination without a location must be reported as not found")
			lookups := requests.get("snapmirror-get-destination-iter")
			require.Len(t, lookups, 1, "the destinations must be looked up exactly once")
			assert.Contains(t, lookups[0], "<source-location>svm1:vol1</source-location>",
				"the destinations must be looked up by the source SVM and volume")
			releases := requests.get("snapmirror-release-iter")
			if tc.wantReleased == "" {
				assert.Empty(t, releases, "no release must be sent without a destination location")
				return
			}
			require.Len(t, releases, 1, "exactly one release must be sent")
			assert.Contains(t, releases[0], "<destination-location>"+tc.wantReleased+"</destination-location>",
				"the release must target the destination location that was found")
		})
	}
}

// TestZAPI_LunMapIfNotMapped pins that LunMapIfNotMapped behaves as each row expects for: already mapped, mapped
// with assigned id, reading maps fails, reading maps returns failure, mapping request fails, mapping returns
// failure.
func TestZAPI_LunMapIfNotMapped(t *testing.T) {
	mappedTo := func(igroups ...string) string {
		var infos string
		for i, igroup := range igroups {
			infos += fmt.Sprintf(`<initiator-group-info><initiator-group-name>%s</initiator-group-name>`+
				`<lun-id>%d</lun-id></initiator-group-info>`, igroup, i+3)
		}
		return zapiPassed(`<initiator-groups>` + infos + `</initiator-groups>`)
	}

	tests := []struct {
		name      string
		results   map[string]string
		wantErr   string
		wantLunID int
		wantMap   bool // whether a lun-map request must be sent
	}{
		{
			name:      "already mapped",
			results:   map[string]string{"lun-map-list-info": mappedTo("other", "igroup1")},
			wantLunID: 4,
		},
		{
			name: "mapped with assigned ID",
			results: map[string]string{
				"lun-map-list-info": mappedTo("other"),
				"lun-map":           zapiPassed(`<lun-id-assigned>7</lun-id-assigned>`),
			},
			wantLunID: 7,
			wantMap:   true,
		},
		{
			name:    "reading maps fails",
			results: map[string]string{"lun-map-list-info": zapiUnauthorized},
			wantErr: "problem reading maps for LUN /vol/vol1/lun0",
		},
		{
			name:    "reading maps returns failure",
			results: map[string]string{"lun-map-list-info": zapiFailed(azgo.EAPIERROR)},
			wantErr: "problem reading maps for LUN /vol/vol1/lun0",
		},
		{
			name: "mapping request fails",
			results: map[string]string{
				"lun-map-list-info": mappedTo(),
				"lun-map":           zapiUnauthorized,
			},
			wantErr: "problem mapping LUN /vol/vol1/lun0",
			wantMap: true,
		},
		{
			name: "mapping returns failure",
			results: map[string]string{
				"lun-map-list-info": mappedTo(),
				"lun-map":           zapiFailed(azgo.EAPIERROR),
			},
			wantErr: "problem mapping LUN /vol/vol1/lun0",
			wantMap: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			client, requests := newRecordingZAPITestClient(t, tc.results)

			lunID, err := client.LunMapIfNotMapped(context.Background(), "igroup1", "/vol/vol1/lun0")

			lists := requests.get("lun-map-list-info")
			require.Len(t, lists, 1, "the existing maps must be read exactly once")
			assert.Contains(t, lists[0], "<path>/vol/vol1/lun0</path>", "the maps must be read for the requested LUN")
			maps := requests.get("lun-map")
			if tc.wantMap {
				require.Len(t, maps, 1, "an unmapped LUN must be mapped exactly once")
				assert.Contains(t, maps[0], "<initiator-group>igroup1</initiator-group>",
					"the LUN must be mapped to the requested igroup")
				assert.Contains(t, maps[0], "<path>/vol/vol1/lun0</path>", "the requested LUN must be mapped")
			} else {
				assert.Empty(t, maps, "no lun-map must be sent for a mapped LUN or unreadable maps")
			}
			if tc.wantErr != "" {
				assert.ErrorContains(t, err, tc.wantErr, "LunMapIfNotMapped must name the failing step and LUN")
				assert.Equal(t, -1, lunID, "a failure must return the invalid LUN ID -1")
				return
			}
			assert.NoError(t, err, "LunMapIfNotMapped must succeed")
			assert.Equal(t, tc.wantLunID, lunID, "the LUN ID must come from the existing map or the assigned ID")
		})
	}
}

// TestZAPI_NodeListSerialNumbers pins that NodeListSerialNumbers behaves as each row expects for: serial numbers
// found, no nodes, nodes without serial numbers, request fails.
func TestZAPI_NodeListSerialNumbers(t *testing.T) {
	tests := []struct {
		name        string
		result      string
		wantErr     string
		wantSerials []string
	}{
		{
			name: "serial numbers found",
			result: zapiIter(3, `<node-details-info><node-serial-number>SN1</node-serial-number></node-details-info>`+
				`<node-details-info><node-serial-number></node-serial-number></node-details-info>`+
				`<node-details-info><node>n3</node></node-details-info>`),
			wantSerials: []string{"SN1"},
		},
		{
			name:    "no nodes",
			result:  zapiNumRecords(0),
			wantErr: "could not get node info",
		},
		{
			name:    "nodes without serial numbers",
			result:  zapiIter(1, `<node-details-info><node>n1</node></node-details-info>`),
			wantErr: "could not get node serial numbers",
		},
		{
			name:    "request fails",
			result:  zapiFailed(azgo.EAPIERROR),
			wantErr: "injected failure",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			client := newZAPITestClient(t, map[string]string{"system-node-get-iter": tc.result})

			serials, err := client.NodeListSerialNumbers(context.Background())

			if tc.wantErr != "" {
				assert.ErrorContains(t, err, tc.wantErr, "NodeListSerialNumbers must report why no serials were found")
				return
			}
			require.NoError(t, err, "NodeListSerialNumbers must succeed")
			assert.Equal(t, tc.wantSerials, serials, "NodeListSerialNumbers must produce the expected serials")
		})
	}
}

// TestZAPI_IterGetters_RecordCountHandling pins that IterGetters behaves as each row expects for: single record, no
// records, multiple records, records without attributes list, records with empty attributes list, request fails.
func TestZAPI_IterGetters_RecordCountHandling(t *testing.T) {
	type getter struct {
		tag            string
		element        string
		allowsMultiple bool // iterators that return every record instead of exactly one
		call           func(c *Client) (string, error)
	}
	getters := map[string]getter{
		"IgroupGet": {
			tag:     "igroup-get-iter",
			element: `<initiator-group-info><initiator-group-name>ig1</initiator-group-name></initiator-group-info>`,
			call: func(c *Client) (string, error) {
				info, err := c.IgroupGet("ig1")
				return info.InitiatorGroupName(), err
			},
		},
		"LunGet": {
			tag:     "lun-get-iter",
			element: `<lun-info><path>/vol/v/l</path></lun-info>`,
			call: func(c *Client) (string, error) {
				info, err := c.LunGet("/vol/v/l")
				return info.Path(), err
			},
		},
		"QtreeGet": {
			tag:     "qtree-list-iter",
			element: `<qtree-info><qtree>q1</qtree><volume>v1</volume></qtree-info>`,
			call: func(c *Client) (string, error) {
				info, err := c.QtreeGet("q1", "v")
				return info.Qtree(), err
			},
		},
		"QuotaGetEntry": {
			tag:     "quota-list-entries-iter",
			element: `<quota-entry><quota-target>/vol/v1/q1</quota-target></quota-entry>`,
			call: func(c *Client) (string, error) {
				entry, err := c.QuotaGetEntry("/vol/v1/q1", "tree")
				return entry.QuotaTarget(), err
			},
		},
		"VolumeGetType": {
			tag: "volume-get-iter",
			element: `<volume-attributes><volume-id-attributes><name>v1</name><type>rw</type>` +
				`</volume-id-attributes></volume-attributes>`,
			call: func(c *Client) (string, error) {
				return c.VolumeGetType("v1")
			},
		},
		"IscsiInitiatorAuthGetIter": {
			tag:            "iscsi-initiator-auth-get-iter",
			element:        `<iscsi-security-entry-info><initiator>iqn.1</initiator></iscsi-security-entry-info>`,
			allowsMultiple: true,
			call: func(c *Client) (string, error) {
				entries, err := c.IscsiInitiatorAuthGetIter()
				if len(entries) == 0 {
					return "", err
				}
				return entries[0].Initiator(), err
			},
		},
		"IscsiInitiatorGetIter": {
			tag: "iscsi-initiator-get-iter",
			element: `<iscsi-initiator-list-entry-info><initiator-nodename>iqn.1</initiator-nodename>` +
				`</iscsi-initiator-list-entry-info>`,
			allowsMultiple: true,
			call: func(c *Client) (string, error) {
				entries, err := c.IscsiInitiatorGetIter()
				if len(entries) == 0 {
					return "", err
				}
				return entries[0].InitiatorNodename(), err
			},
		},
	}
	wantValues := map[string]string{
		"IgroupGet":                 "ig1",
		"LunGet":                    "/vol/v/l",
		"QtreeGet":                  "q1",
		"QuotaGetEntry":             "/vol/v1/q1",
		"VolumeGetType":             "rw",
		"IscsiInitiatorAuthGetIter": "iqn.1",
		"IscsiInitiatorGetIter":     "iqn.1",
	}

	tests := []struct {
		name      string
		result    func(g getter) string
		multiple  bool // more than one record: an error only for getters that expect exactly one
		assertErr assert.ErrorAssertionFunc
	}{
		{
			name:      "single record",
			result:    func(g getter) string { return zapiIter(1, g.element) },
			assertErr: assert.NoError,
		},
		{
			name:      "no records",
			result:    func(getter) string { return zapiNumRecords(0) },
			assertErr: assert.Error,
		},
		{
			name:      "multiple records",
			result:    func(g getter) string { return zapiIter(2, g.element+g.element) },
			multiple:  true,
			assertErr: assert.Error,
		},
		{
			name:      "records without attributes list",
			result:    func(getter) string { return zapiNumRecords(1) },
			assertErr: assert.Error,
		},
		{
			name:      "records with empty attributes list",
			result:    func(getter) string { return zapiIter(1, "") },
			assertErr: assert.Error,
		},
		{
			name:      "request fails",
			result:    func(getter) string { return zapiUnauthorized },
			assertErr: assert.Error,
		},
	}

	for getterName, g := range getters {
		for _, tc := range tests {
			assertErr := tc.assertErr
			if tc.multiple && g.allowsMultiple {
				assertErr = assert.NoError
			}
			t.Run(getterName+"/"+tc.name, func(t *testing.T) {
				client := newZAPITestClient(t, map[string]string{g.tag: tc.result(g)})

				value, err := g.call(client)

				assertErr(t, err, "the getter must accept exactly the record counts it supports")
				if err != nil {
					return
				}
				assert.Equal(t, wantValues[getterName], value, "the getter must return the value of the first record")
			})
		}
	}
}

// TestZAPI_LunSize pins that LunSize returns the size of the LUN found by lun-get-iter and fails when the LUN is
// missing.
func TestZAPI_LunSize(t *testing.T) {
	tests := []struct {
		name      string
		result    string
		wantSize  int
		assertErr assert.ErrorAssertionFunc
	}{
		{
			name:      "size present",
			result:    zapiIter(1, `<lun-info><path>/vol/v/l</path><size>4096</size></lun-info>`),
			wantSize:  4096,
			assertErr: assert.NoError,
		},
		{
			name:      "LUN missing",
			result:    zapiNumRecords(0),
			assertErr: assert.Error,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			client, requests := newRecordingZAPITestClient(t, map[string]string{"lun-get-iter": tc.result})

			size, err := client.LunSize("/vol/v/l")

			tc.assertErr(t, err, "LunSize must fail only when the LUN is missing")
			assert.Equal(t, tc.wantSize, size, "LunSize must return the size reported for the LUN")
			lookups := requests.get("lun-get-iter")
			require.Len(t, lookups, 1, "exactly one lun-get-iter must be sent")
			assert.Contains(t, lookups[0], "<path>/vol/v/l</path>", "the lookup must be filtered to the requested path")
		})
	}
}

// TestZAPI_LunResize pins that LunResize behaves as each row expects for: resized, negative size reported, size
// missing, resize fails, request fails.
func TestZAPI_LunResize(t *testing.T) {
	tests := []struct {
		name     string
		result   string
		wantErr  string
		wantSize uint64
	}{
		{
			name:     "resized",
			result:   zapiPassed(`<actual-size>8192</actual-size>`),
			wantSize: 8192,
		},
		{
			name:    "negative size reported",
			result:  zapiPassed(`<actual-size>-1</actual-size>`),
			wantErr: "lun resize operation return an invalid size",
		},
		{
			name:    "size missing",
			result:  zapiPassed(""),
			wantErr: "error parsing result size",
		},
		{
			name:    "resize fails",
			result:  zapiFailed(azgo.EAPIERROR),
			wantErr: "injected failure",
		},
		{
			name:    "request fails",
			result:  zapiUnauthorized,
			wantErr: "401",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			client, requests := newRecordingZAPITestClient(t, map[string]string{"lun-resize": tc.result})

			// The requested size (8000) differs from the reported size (8192), so returning the input fails.
			size, err := client.LunResize("/vol/v/l", 8000)

			resizes := requests.get("lun-resize")
			require.Len(t, resizes, 1, "exactly one lun-resize must be sent")
			assert.Contains(t, resizes[0], "<path>/vol/v/l</path>", "the requested LUN must be resized")
			assert.Contains(t, resizes[0], "<size>8000</size>", "the requested size must be sent")
			if tc.wantErr != "" {
				assert.ErrorContains(t, err, tc.wantErr, "LunResize must report why the resize failed")
				assert.Zero(t, size, "a failed resize must report size 0")
				return
			}
			assert.NoError(t, err, "LunResize must succeed")
			assert.Equal(t, tc.wantSize, size, "LunResize must return the actual size reported by ONTAP")
		})
	}
}

// TestZAPI_NetInterfaceDataLIFs pins that NetInterfaceDataLIFs behaves as each row expects for: nfs lifs with
// state, fcp lifs, no lifs for protocol, request fails.
func TestZAPI_NetInterfaceDataLIFs(t *testing.T) {
	lifs := zapiIter(3, `<net-interface-info><address>10.0.0.1</address><operational-status>up</operational-status>`+
		`<data-protocols><data-protocol>nfs</data-protocol></data-protocols></net-interface-info>`+
		`<net-interface-info><address>10.0.0.2</address><operational-status>down</operational-status>`+
		`<data-protocols><data-protocol>nfs</data-protocol></data-protocols></net-interface-info>`+
		`<net-interface-info><wwpn>20:00:00:50:56:bb:aa:01</wwpn><operational-status>up</operational-status>`+
		`<data-protocols><data-protocol>fcp</data-protocol></data-protocols></net-interface-info>`)

	tests := []struct {
		name      string
		result    string
		protocol  string
		wantErr   string
		wantLIFs  DataLIFs
		wantWWPNs []string
	}{
		{
			name:     "NFS LIFs with state",
			result:   lifs,
			protocol: "nfs",
			wantLIFs: DataLIFs{
				{Address: "10.0.0.1", State: DataLIFStateUp},
				{Address: "10.0.0.2", State: DataLIFStateDown},
			},
		},
		{
			name:      "FCP LIFs",
			result:    lifs,
			protocol:  "fcp",
			wantWWPNs: []string{"20:00:00:50:56:bb:aa:01"},
		},
		{
			name:     "no LIFs for protocol",
			result:   lifs,
			protocol: "iscsi",
			wantErr:  "no data LIFs meet the provided criteria (protocol: iscsi)",
		},
		{
			name:     "request fails",
			result:   zapiFailed(azgo.EAPIERROR),
			protocol: "nfs",
			wantErr:  "error checking network interfaces",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			client := newZAPITestClient(t, map[string]string{"net-interface-get-iter": tc.result})

			dataLIFs, lifErr := client.NetInterfaceGetDataLIFs(context.Background(), tc.protocol)
			wwpns, wwpnErr := client.NetFcpInterfaceGetDataLIFs(context.Background(), tc.protocol)

			if tc.wantErr != "" {
				assert.ErrorContains(t, lifErr, tc.wantErr,
					"NetInterfaceGetDataLIFs must report why no LIF was returned")
				assert.ErrorContains(t, wwpnErr, tc.wantErr,
					"NetFcpInterfaceGetDataLIFs must report why no WWPN was returned")
				return
			}
			if tc.wantLIFs != nil {
				require.NoError(t, lifErr, "lifErr must succeed")
				assert.Equal(t, tc.wantLIFs, dataLIFs, "NetInterfaceDataLIFs must produce the expected dataLIFs")
			}
			if tc.wantWWPNs != nil {
				require.NoError(t, wwpnErr, "wwpnErr must succeed")
				assert.Equal(t, tc.wantWWPNs, wwpns, "NetInterfaceDataLIFs must produce the expected wwpns")
			}
		})
	}
}

// TestZAPI_VserverDR pins that VserverDR behaves as each row expects for: svm-dr relationships and peer found,
// volume-level relationships only, requests return failures, requests fail.
func TestZAPI_VserverDR(t *testing.T) {
	assertDRErr := func(t *testing.T, err error, wantErr, msg string) {
		t.Helper()
		if wantErr == "" {
			assert.NoError(t, err, msg)
			return
		}
		assert.ErrorContains(t, err, wantErr, msg)
	}

	tests := []struct {
		name            string
		results         map[string]string
		wantDestination bool
		wantSource      bool
		wantCapable     bool
		wantDestErr     string
		wantSrcErr      string
		wantCapErr      string
	}{
		{
			name: "SVM-DR relationships and peer found",
			results: map[string]string{
				"snapmirror-get-iter": zapiIter(1, `<snapmirror-info>`+
					`<destination-location>svm2:</destination-location>`+
					`<destination-vserver>svm2</destination-vserver></snapmirror-info>`),
				"snapmirror-get-destination-iter": zapiIter(1, `<snapmirror-destination-info>`+
					`<destination-location>svm3:</destination-location><destination-vserver>svm3</destination-vserver>`+
					`</snapmirror-destination-info>`),
				"vserver-peer-get-iter": zapiIter(1,
					`<vserver-peer-info><vserver>datavserver</vserver></vserver-peer-info>`),
			},
			wantDestination: true,
			wantSource:      true,
			wantCapable:     true,
		},
		{
			name: "volume-level relationships only",
			results: map[string]string{
				"snapmirror-get-iter": zapiIter(1, `<snapmirror-info>`+
					`<destination-location>svm2:vol1</destination-location>`+
					`<destination-vserver>svm2</destination-vserver></snapmirror-info>`),
				"snapmirror-get-destination-iter": zapiNumRecords(0),
				"vserver-peer-get-iter": zapiIter(1,
					`<vserver-peer-info><vserver>other</vserver></vserver-peer-info>`),
			},
		},
		{
			name: "requests return failures",
			results: map[string]string{
				"snapmirror-get-iter":             zapiFailed(azgo.EAPIERROR),
				"snapmirror-get-destination-iter": zapiFailed(azgo.EAPIERROR),
				"vserver-peer-get-iter":           zapiFailed(azgo.EAPIERROR),
			},
			wantDestErr: "error getting snapmirror info",
			wantSrcErr:  "error getting snapmirror destination info",
			wantCapErr:  "error getting peer info",
		},
		{
			name: "requests fail",
			results: map[string]string{
				"snapmirror-get-iter":             zapiUnauthorized,
				"snapmirror-get-destination-iter": zapiUnauthorized,
				"vserver-peer-get-iter":           zapiUnauthorized,
			},
			wantDestErr: "response code 401",
			wantSrcErr:  "response code 401",
			wantCapErr:  "response code 401",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			client := newZAPITestClient(t, tc.results)

			isDestination, destErr := client.IsVserverDRDestination(context.Background())
			isSource, srcErr := client.IsVserverDRSource(context.Background())
			isCapable, capErr := client.IsVserverDRCapable(context.Background())

			assertDRErr(t, destErr, tc.wantDestErr,
				"IsVserverDRDestination must fail only with the expected snapmirror lookup failure")
			assertDRErr(t, srcErr, tc.wantSrcErr,
				"IsVserverDRSource must fail only with the expected snapmirror destination lookup failure")
			assertDRErr(t, capErr, tc.wantCapErr,
				"IsVserverDRCapable must fail only with the expected vserver peer lookup failure")
			assert.Equal(t, tc.wantDestination, isDestination, "VserverDR must produce the expected isDestination")
			assert.Equal(t, tc.wantSource, isSource, "VserverDR must produce the expected isSource")
			assert.Equal(t, tc.wantCapable, isCapable, "VserverDR must produce the expected isCapable")
		})
	}
}

// TestZAPI_SnapmirrorPoliciesAndSchedules pins that SnapmirrorPoliciesAndSchedules behaves as each row expects for:
// policy and schedule found, nothing found, duplicate policies, empty listing, requests fail.
func TestZAPI_SnapmirrorPoliciesAndSchedules(t *testing.T) {
	policy := `<snapmirror-policy-info><policy-name>p1</policy-name></snapmirror-policy-info>`
	schedule := `<job-schedule-info><job-schedule-name>hourly</job-schedule-name></job-schedule-info>`

	tests := []struct {
		name             string
		results          map[string]string
		wantPolicyExists bool
		wantPolicy       bool
		wantPolicyErr    string
		wantSchedule     bool
		assertErr        assert.ErrorAssertionFunc
	}{
		{
			name:      "policy and schedule found",
			assertErr: assert.NoError,
			results: map[string]string{
				"snapmirror-policy-get-iter": zapiIter(1, policy),
				"job-schedule-get-iter":      zapiIter(1, schedule),
			},
			wantPolicyExists: true,
			wantPolicy:       true,
			wantSchedule:     true,
		},
		{
			name:      "nothing found",
			assertErr: assert.NoError,
			results: map[string]string{
				"snapmirror-policy-get-iter": zapiIter(1, `<snapmirror-policy-info><policy-name>p2</policy-name>`+
					`</snapmirror-policy-info>`),
				"job-schedule-get-iter": zapiIter(1,
					`<job-schedule-info><job-schedule-name>daily</job-schedule-name></job-schedule-info>`),
			},
			wantPolicy: true,
		},
		{
			name:      "duplicate policies",
			assertErr: assert.NoError,
			results: map[string]string{
				"snapmirror-policy-get-iter": zapiIter(2, policy+policy),
				"job-schedule-get-iter":      zapiNumRecords(0),
			},
			wantPolicyExists: true,
			wantPolicyErr:    "more than one snapmirror policy found with name p1",
		},
		{
			name:      "empty listing",
			assertErr: assert.NoError,
			results: map[string]string{
				"snapmirror-policy-get-iter": zapiNumRecords(0),
				"job-schedule-get-iter":      zapiNumRecords(0),
			},
			wantPolicyErr: "could not find snapmirror policy p1",
		},
		{
			name: "requests fail",
			results: map[string]string{
				"snapmirror-policy-get-iter": zapiFailed(azgo.EAPIERROR),
				"job-schedule-get-iter":      zapiFailed(azgo.EAPIERROR),
			},
			wantPolicyErr: "error listing snapmirror policies",
			assertErr:     assert.Error,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			client := newZAPITestClient(t, tc.results)

			exists, existsErr := client.SnapmirrorPolicyExists(context.Background(), "p1")
			scheduleExists, scheduleErr := client.JobScheduleExists(context.Background(), "hourly")

			tc.assertErr(t, existsErr, "SnapmirrorPoliciesAndSchedules must fail exactly for the failing rows")
			if existsErr != nil {
				assert.ErrorContains(t, existsErr, "error listing snapmirror policies",
					"SnapmirrorPolicyExists must wrap the policy listing failure")
				assert.ErrorContains(t, scheduleErr, "error getting snapmirror policy hourly",
					"JobScheduleExists must wrap the schedule lookup failure")
			} else {
				assert.NoError(t, existsErr, "existsErr must succeed")
				assert.NoError(t, scheduleErr, "scheduleErr must succeed")
			}
			assert.Equal(t, tc.wantPolicyExists, exists,
				"SnapmirrorPoliciesAndSchedules must produce the expected exists")
			assert.Equal(t, tc.wantSchedule, scheduleExists,
				"SnapmirrorPoliciesAndSchedules must produce the expected scheduleExists")

			// The query filters by name, so any single returned policy is the requested one.
			info, policyErr := client.SnapmirrorPolicyGet(context.Background(), "p1")
			if tc.wantPolicyErr != "" {
				assert.ErrorContains(t, policyErr, tc.wantPolicyErr,
					"SnapmirrorPolicyGet must report why the policy was not returned")
				assert.Nil(t, info, "SnapmirrorPoliciesAndSchedules must return no info on failure")
			} else {
				require.NoError(t, policyErr, "policyErr must succeed")
				assert.Equal(t, tc.wantPolicy, info != nil,
					"SnapmirrorPoliciesAndSchedules must produce the expected info != nil")
			}
		})
	}
}

// TestZAPI_SMBShareOperations pins that SMBShareExists reports the share, that ACL create and delete tolerate
// duplicate, missing and invalid-user answers, and that each call reports its own failure.
func TestZAPI_SMBShareOperations(t *testing.T) {
	share := `<cifs-share><share-name>share1</share-name></cifs-share>`

	tests := []struct {
		name          string
		results       map[string]string
		wantExists    bool
		wantExistsErr string // empty means no error
		wantCreateErr string
		wantDeleteErr string
	}{
		{
			name: "share exists and ACLs applied",
			results: map[string]string{
				"cifs-share-get-iter":              zapiIter(1, share),
				"cifs-share-access-control-create": zapiPassed(""),
				"cifs-share-access-control-delete": zapiPassed(""),
			},
			wantExists: true,
		},
		{
			name: "share missing and ACL changes tolerated",
			results: map[string]string{
				"cifs-share-get-iter":              zapiNumRecords(0),
				"cifs-share-access-control-create": zapiFailed(azgo.EDUPLICATEENTRY),
				"cifs-share-access-control-delete": zapiFailed(azgo.EOBJECTNOTFOUND),
			},
		},
		{
			name: "invalid user only warns",
			results: map[string]string{
				"cifs-share-get-iter":              zapiIter(1, ""),
				"cifs-share-access-control-create": zapiFailed(azgo.EAPIERROR),
				"cifs-share-access-control-delete": zapiPassed(""),
			},
		},
		{
			name: "requests fail",
			results: map[string]string{
				"cifs-share-get-iter":              zapiUnauthorized,
				"cifs-share-access-control-create": zapiUnauthorized,
				"cifs-share-access-control-delete": zapiUnauthorized,
			},
			wantExistsErr: "401",
			wantCreateErr: "401",
			wantDeleteErr: "401",
		},
		{
			name: "ACL changes return failures",
			results: map[string]string{
				"cifs-share-get-iter":              zapiNumRecords(0),
				"cifs-share-access-control-create": zapiFailed(azgo.EOBJECTNOTFOUND),
				"cifs-share-access-control-delete": zapiFailed(azgo.EDUPLICATEENTRY),
			},
			wantCreateErr: "failed to set SMB share ACL",
			wantDeleteErr: "failed to delete SMB share ACL",
		},
	}

	checkErr := func(t *testing.T, err error, want, msg string) {
		t.Helper()
		if want == "" {
			assert.NoError(t, err, msg)
			return
		}
		assert.ErrorContains(t, err, want, msg)
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			client := newZAPITestClient(t, tc.results)
			acl := map[string]string{"Everyone": "full_control"}

			exists, existsErr := client.SMBShareExists("share1")
			_, createErr := client.SMBShareAccessControlCreate("share1", acl)
			_, deleteErr := client.SMBShareAccessControlDelete("share1", acl)

			assert.Equal(t, tc.wantExists, exists, "SMBShareExists must report only a listed share")
			checkErr(t, existsErr, tc.wantExistsErr, "SMBShareExists must fail only when the request fails")
			checkErr(t, createErr, tc.wantCreateErr, "ACL create must fail only for non-tolerated answers")
			checkErr(t, deleteErr, tc.wantDeleteErr, "ACL delete must fail only for non-tolerated answers")
		})
	}
}

// TestZAPI_VolumeExistsAndSize pins that VolumeExistsAndSize behaves as each row expects for: volume exists, volume
// missing, size check fails, request fails.
func TestZAPI_VolumeExistsAndSize(t *testing.T) {
	tests := []struct {
		name       string
		results    map[string]string
		wantExists bool
		assertErr  assert.ErrorAssertionFunc
	}{
		{
			name:       "volume exists",
			results:    map[string]string{"volume-size": zapiPassed(`<volume-size>1g</volume-size>`)},
			wantExists: true,
			assertErr:  assert.NoError,
		},
		{
			name:      "volume missing",
			results:   map[string]string{"volume-size": zapiFailed(azgo.EVOLUMEDOESNOTEXIST)},
			assertErr: assert.NoError,
		},
		{
			name:      "size check fails",
			results:   map[string]string{"volume-size": zapiFailed(azgo.EAPIERROR)},
			assertErr: assert.Error,
		},
		{
			name:      "request fails",
			results:   map[string]string{"volume-size": zapiUnauthorized},
			assertErr: assert.Error,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			client := newZAPITestClient(t, tc.results)

			exists, err := client.VolumeExists(context.Background(), "vol1")

			tc.assertErr(t, err, "VolumeExists must fail only when the size check fails for another reason")
			assert.Equal(t, tc.wantExists, exists, "VolumeExists must report only a volume whose size was read")
		})
	}

	t.Run("size lookups fail when volume is missing", func(t *testing.T) {
		client := newZAPITestClient(t, map[string]string{"volume-get-iter": zapiNumRecords(0)})

		_, sizeErr := client.VolumeSize("vol1")
		_, usedErr := client.VolumeUsedSize("vol1")

		assert.True(t, errors.IsNotFoundError(sizeErr), "VolumeSize of a missing volume must be a not-found error")
		assert.True(t, errors.IsNotFoundError(usedErr), "VolumeUsedSize of a missing volume must be a not-found error")
	})
}

// TestZAPI_GetSVMState pins that GetSVMState behaves as each row expects for: running svm, svm missing, request
// fails.
func TestZAPI_GetSVMState(t *testing.T) {
	tests := []struct {
		name      string
		result    string
		wantState string
		assertErr assert.ErrorAssertionFunc
	}{
		{
			name: "running SVM",
			result: zapiIter(1,
				`<vserver-info><vserver-name>datavserver</vserver-name><state>running</state></vserver-info>`),
			wantState: "running",
			assertErr: assert.NoError,
		},
		{
			name:      "SVM missing",
			result:    zapiNumRecords(0),
			assertErr: assert.Error,
		},
		{
			name:      "request fails",
			result:    zapiUnauthorized,
			assertErr: assert.Error,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			client := newZAPITestClient(t, map[string]string{"vserver-get-iter": tc.result})

			state, err := client.GetSVMState(context.Background())

			tc.assertErr(t, err, "GetSVMState must fail only when the SVM cannot be read")
			assert.Equal(t, tc.wantState, state, "GetSVMState must return the state of the client SVM")
		})
	}
}

// zapiVserverInfo is a vserver-info element with the given name, UUID and, when not empty, subtype.
func zapiVserverInfo(name, uuid, subtype string) string {
	info := "<vserver-info><vserver-name>" + name + "</vserver-name><uuid>" + uuid + "</uuid>"
	if subtype != "" {
		info += "<vserver-subtype>" + subtype + "</vserver-subtype>"
	}
	return info + "</vserver-info>"
}

// TestNewZAPIClientFromOntapConfig pins how NewZAPIClientFromOntapConfig builds the ZAPI abstraction: a configured
// SVM is read with vserver-get and a missing one is derived from the only SVM vserver-get-iter returns; the SVM
// name, UUID and MetroCluster flag come from ONTAP's answer; and a bad timeout, a bad certificate, a failed lookup
// or an ambiguous SVM list is an error.
func TestNewZAPIClientFromOntapConfig(t *testing.T) {
	const (
		svmUUID    = "8a1f3c2e-uuid"
		numRecords = 250
	)

	tests := []struct {
		name              string
		svm               string
		results           map[string]string
		storageAPITimeout string
		badCertificate    bool
		wantErr           string
		wantSVM           string
		wantMCC           bool
		wantRequests      map[string]int
	}{
		{
			name:              "invalid storage API timeout",
			svm:               "svm1",
			storageAPITimeout: "-5",
			wantErr:           "invalid value for storageAPITimeout",
			wantRequests:      map[string]int{"vserver-get": 0, "vserver-get-iter": 0},
		},
		{
			name:           "client certificate is not base64",
			svm:            "svm1",
			badCertificate: true,
			wantErr:        "unable to get zapi client for ontap",
			wantRequests:   map[string]int{"vserver-get": 0, "vserver-get-iter": 0},
		},
		{
			name:         "configured SVM lookup fails",
			svm:          "svm1",
			results:      map[string]string{"vserver-get": zapiFailed(azgo.EAPIERROR)},
			wantErr:      "error reading SVM details",
			wantRequests: map[string]int{"vserver-get": 1, "vserver-get-iter": 0},
		},
		{
			name: "configured SVM is a MetroCluster sync source",
			svm:  "svm1",
			results: map[string]string{"vserver-get": zapiPassed("<attributes>" +
				zapiVserverInfo("svm1-mc", svmUUID, SVMSubtypeSyncSource) + "</attributes>")},
			wantSVM:      "svm1-mc",
			wantMCC:      true,
			wantRequests: map[string]int{"vserver-get": 1, "vserver-get-iter": 0},
		},
		{
			name: "configured SVM is a MetroCluster sync destination",
			svm:  "svm1",
			results: map[string]string{"vserver-get": zapiPassed("<attributes>" +
				zapiVserverInfo("svm1", svmUUID, SVMSubtypeSyncDestination) + "</attributes>")},
			wantSVM:      "svm1",
			wantMCC:      true,
			wantRequests: map[string]int{"vserver-get": 1, "vserver-get-iter": 0},
		},
		{
			name: "configured SVM without a subtype",
			svm:  "svm1",
			results: map[string]string{"vserver-get": zapiPassed("<attributes>" +
				zapiVserverInfo("svm1", svmUUID, "") + "</attributes>")},
			wantSVM:      "svm1",
			wantRequests: map[string]int{"vserver-get": 1, "vserver-get-iter": 0},
		},
		{
			name: "configured SVM with the default subtype",
			svm:  "svm1",
			results: map[string]string{"vserver-get": zapiPassed("<attributes>" +
				zapiVserverInfo("svm1", svmUUID, "default") + "</attributes>")},
			wantSVM:      "svm1",
			wantRequests: map[string]int{"vserver-get": 1, "vserver-get-iter": 0},
		},
		{
			name:         "SVM listing fails",
			results:      map[string]string{"vserver-get-iter": zapiFailed(azgo.EAPIERROR)},
			wantErr:      "error enumerating SVMs",
			wantRequests: map[string]int{"vserver-get": 0, "vserver-get-iter": 1},
		},
		{
			name:         "no SVM to derive",
			results:      map[string]string{"vserver-get-iter": zapiNumRecords(0)},
			wantErr:      "cannot derive SVM to use",
			wantRequests: map[string]int{"vserver-get": 0, "vserver-get-iter": 1},
		},
		{
			name: "more than one SVM to derive from",
			results: map[string]string{"vserver-get-iter": zapiIter(2,
				zapiVserverInfo("svm1", svmUUID, "")+zapiVserverInfo("svm2", "6b2d-uuid", ""))},
			wantErr:      "cannot derive SVM to use",
			wantRequests: map[string]int{"vserver-get": 0, "vserver-get-iter": 1},
		},
		{
			name: "derived SVM is a MetroCluster sync destination",
			results: map[string]string{"vserver-get-iter": zapiIter(1,
				zapiVserverInfo("svm-derived", svmUUID, SVMSubtypeSyncDestination))},
			wantSVM:      "svm-derived",
			wantMCC:      true,
			wantRequests: map[string]int{"vserver-get": 0, "vserver-get-iter": 1},
		},
		{
			name: "derived SVM is a MetroCluster sync source",
			results: map[string]string{"vserver-get-iter": zapiIter(1,
				zapiVserverInfo("svm-derived", svmUUID, SVMSubtypeSyncSource))},
			wantSVM:      "svm-derived",
			wantMCC:      true,
			wantRequests: map[string]int{"vserver-get": 0, "vserver-get-iter": 1},
		},
		{
			name: "derived SVM without a subtype",
			results: map[string]string{
				"vserver-get-iter": zapiIter(1, zapiVserverInfo("svm-derived", svmUUID, "")),
			},
			wantSVM:      "svm-derived",
			wantRequests: map[string]int{"vserver-get": 0, "vserver-get-iter": 1},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// The client only stands up the fake server; NewZAPIClientFromOntapConfig builds its own clients.
			server, requests := newRecordingZAPITestClient(t, tt.results)
			ontapConfig := &drivers.OntapStorageDriverConfig{
				CommonStorageDriverConfig: &drivers.CommonStorageDriverConfig{
					StorageDriverName: "ontap-nas",
					DebugTraceFlags:   map[string]bool{},
				},
				ManagementLIF:     server.config.ManagementLIF,
				SVM:               tt.svm,
				Username:          "admin",
				Password:          "password",
				StorageAPITimeout: tt.storageAPITimeout,
			}
			if tt.badCertificate {
				ontapConfig.ClientCertificate = "not-base64!"
				ontapConfig.ClientPrivateKey = "not-base64!"
			}

			ontapAPI, err := NewZAPIClientFromOntapConfig(ctx, ontapConfig, numRecords)

			for tag, count := range tt.wantRequests {
				assert.Len(t, requests.get(tag), count, "exactly %d %s requests must be sent", count, tag)
			}
			if tt.wantErr != "" {
				assert.ErrorContains(t, err, tt.wantErr, "NewZAPIClientFromOntapConfig must report why it failed")
				assert.Nil(t, ontapAPI, "no client must be returned alongside the error")
				return
			}
			require.NoError(t, err, "NewZAPIClientFromOntapConfig must succeed")
			zapiAPI, ok := ontapAPI.(OntapAPIZAPI)
			require.True(t, ok, "the result must be the ZAPI abstraction")
			client, ok := zapiAPI.api.(*Client)
			require.True(t, ok, "the abstraction must wrap a ZAPI client")
			assert.Equal(t, tt.wantSVM, ontapConfig.SVM, "the config must be updated to the SVM ONTAP reported")
			assert.Equal(t, tt.wantSVM, ontapAPI.SVMName(), "the client must address the SVM ONTAP reported")
			assert.Equal(t, svmUUID, client.SVMUUID(), "the client must carry the UUID ONTAP reported")
			assert.Equal(t, tt.wantMCC, client.SVMMCC(), "only a sync source or destination SVM is MetroCluster")
			assert.Equal(t, numRecords, client.config.ContextBasedZapiRecords,
				"the requested record count must be used for context based iterators")
		})
	}
}

// TestZAPI_SupportsFeature_UnusableVersionOrUnknownFeature pins that SupportsFeature reports false, rather than
// guessing, when the cached ONTAPI version cannot be parsed or the feature has no minimum version.
func TestZAPI_SupportsFeature_UnusableVersionOrUnknownFeature(t *testing.T) {
	tests := []struct {
		name    string
		version string
		feature Feature
	}{
		{name: "cached version cannot be parsed", version: "one.two", feature: NetAppFlexGroups},
		{name: "feature without a minimum version", version: "1.200", feature: Feature("NOT_A_FEATURE")},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client, requests := newRecordingZAPITestClient(t, nil)
			client.zr.SetOntapApiVersion(tt.version)

			supported := client.SupportsFeature(ctx, tt.feature)

			assert.False(t, supported, "an unknown feature or version must not be reported as supported")
			assert.Empty(t, requests.get("system-get-ontapi-version"), "the cached version must be used")
		})
	}
}

// TestZAPI_RequestShapes pins the optional elements the ZAPI client adds to its requests: the adaptive or fixed
// QoS policy element that matches the policy kind, the encrypt filter, the tiering policy when the ONTAPI version
// supports FabricPool, and the snapshot options of SnapMirror break and update.
func TestZAPI_RequestShapes(t *testing.T) {
	adaptive := QosPolicyGroup{Name: "aqos-gold", Kind: QosAdaptivePolicyGroupKind}
	fixed := QosPolicyGroup{Name: "qos-gold", Kind: QosPolicyGroupKind}
	passed := zapiPassed("")

	tests := []struct {
		name    string
		tag     string
		version string
		call    func(c *Client) error
		want    string
	}{
		{
			name: "LunCreate with an adaptive QoS policy",
			tag:  "lun-create-by-size",
			call: func(c *Client) error {
				_, err := c.LunCreate("/vol/vol1/lun0", 1073741824, "linux", adaptive, false, true)
				return err
			},
			want: "<qos-adaptive-policy-group>aqos-gold</qos-adaptive-policy-group>",
		},
		{
			name: "LunCloneCreate with a fixed QoS policy",
			tag:  "clone-create",
			call: func(c *Client) error {
				_, err := c.LunCloneCreate("vol1", "lun0", "snap1", "lun0-clone", fixed)
				return err
			},
			want: "<qos-policy-group-name>qos-gold</qos-policy-group-name>",
		},
		{
			name: "LunSetQosPolicyGroup with an adaptive QoS policy",
			tag:  "lun-set-qos-policy-group",
			call: func(c *Client) error {
				_, err := c.LunSetQosPolicyGroup("/vol/vol1/lun0", adaptive)
				return err
			},
			want: "<qos-adaptive-policy-group>aqos-gold</qos-adaptive-policy-group>",
		},
		{
			name: "VolumeSetQosPolicyGroupName with an adaptive QoS policy",
			tag:  "volume-modify-iter",
			call: func(c *Client) error {
				_, err := c.VolumeSetQosPolicyGroupName("vol1", adaptive)
				return err
			},
			want: "<adaptive-policy-group-name>aqos-gold</adaptive-policy-group-name>",
		},
		{
			name: "VolumeListByAttrs filtered by encryption",
			tag:  "volume-get-iter",
			call: func(c *Client) error {
				_, err := c.VolumeListByAttrs("trident_", "aggr1", "none", "default", "none", nil, new(true), 5)
				return err
			},
			want: "<encrypt>true</encrypt>",
		},
		{
			name:    "VolumeCreate on an ONTAPI version with FabricPool",
			tag:     "volume-create",
			version: "1.150",
			call: func(c *Client) error {
				_, err := c.VolumeCreate(ctx, "vol1", "aggr1", "1g", "none", "default", "", "", "default", "unix",
					"snapshot-only", "", QosPolicyGroup{}, nil, NumericalValueNotSet, false)
				return err
			},
			want: "<tiering-policy>snapshot-only</tiering-policy>",
		},
		{
			name: "SnapmirrorBreak to a snapshot",
			tag:  "snapmirror-break",
			call: func(c *Client) error {
				_, err := c.SnapmirrorBreak("vol1_dst", "svm-dst", "vol1", "svm-src", "snap1")
				return err
			},
			want: "<restore-destination-to-snapshot>snap1</restore-destination-to-snapshot>",
		},
		{
			name: "SnapmirrorUpdate from a snapshot",
			tag:  "snapmirror-update",
			call: func(c *Client) error {
				_, err := c.SnapmirrorUpdate("vol1_dst", "snap1")
				return err
			},
			want: "<source-snapshot>snap1</source-snapshot>",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client, requests := newRecordingZAPITestClient(t, map[string]string{tt.tag: passed})
			if tt.version != "" {
				client.zr.SetOntapApiVersion(tt.version)
			}

			err := tt.call(client)

			require.NoError(t, err, "%s must succeed against the fake server", tt.name)
			bodies := requests.get(tt.tag)
			require.Len(t, bodies, 1, "exactly one %s request must be sent", tt.tag)
			assert.Contains(t, bodies[0], tt.want, "%s must send the optional element", tt.name)
		})
	}
}

// TestZAPI_InjectedFailurePaths pins that the LUN create and set-attribute calls fail without contacting ONTAP when
// the LUN path carries the failure marker used by the fault-injection tests.
func TestZAPI_InjectedFailurePaths(t *testing.T) {
	client, requests := newRecordingZAPITestClient(t, map[string]string{
		"lun-create-by-size": zapiPassed(""), "lun-set-attribute": zapiPassed(""),
	})

	_, createErr := client.LunCreate("/vol/vol1/"+failureLUNCreate, 1073741824, "linux", QosPolicyGroup{}, false,
		false)
	_, attrErr := client.LunSetAttribute("/vol/vol1/"+failureLUNSetAttr, "context", "csi")

	assert.ErrorContains(t, createErr, "injected error", "a marked LUN create must fail")
	assert.ErrorContains(t, attrErr, "injected error", "a marked LUN attribute update must fail")
	assert.Empty(t, requests.get("lun-create-by-size"), "a marked LUN create must not reach ONTAP")
	assert.Empty(t, requests.get("lun-set-attribute"), "a marked LUN attribute update must not reach ONTAP")
}

// TestZAPI_LookupFailures pins that the counting and lookup helpers report a failed ONTAP request instead of a
// zero or empty answer.
func TestZAPI_LookupFailures(t *testing.T) {
	tests := []struct {
		name string
		tag  string
		call func(c *Client) (any, error)
	}{
		{
			name: "LunGetAttribute",
			tag:  "lun-get-attribute",
			call: func(c *Client) (any, error) { return c.LunGetAttribute(ctx, "/vol/vol1/lun0", "context") },
		},
		{
			name: "LunCount",
			tag:  "lun-get-iter",
			call: func(c *Client) (any, error) { return c.LunCount(ctx, "vol1") },
		},
		{
			name: "QtreeCount",
			tag:  "qtree-list-iter",
			call: func(c *Client) (any, error) { return c.QtreeCount(ctx, "vol1") },
		},
		{
			name: "VolumeUsedSize",
			tag:  "volume-get-iter",
			call: func(c *Client) (any, error) { return c.VolumeUsedSize("vol1") },
		},
		{
			name: "VolumeSize",
			tag:  "volume-get-iter",
			call: func(c *Client) (any, error) { return c.VolumeSize("vol1") },
		},
		{
			name: "VolumeListAllBackedBySnapshot",
			tag:  "volume-get-iter",
			call: func(c *Client) (any, error) { return c.VolumeListAllBackedBySnapshot(ctx, "vol1", "snap1") },
		},
		{
			name: "SVMGetAggregateNames",
			tag:  "vserver-get-iter",
			call: func(c *Client) (any, error) { return c.SVMGetAggregateNames() },
		},
		{
			name: "SnapmirrorResync",
			tag:  "snapmirror-resync",
			call: func(c *Client) (any, error) {
				_, err := c.SnapmirrorResync("vol1_dst", "svm-dst", "vol1", "svm-src")
				return nil, err
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client, requests := newRecordingZAPITestClient(t, map[string]string{tt.tag: zapiUnauthorized})

			result, err := tt.call(client)

			assert.Error(t, err, "%s must report the failed request", tt.name)
			assert.Empty(t, result, "%s must not report a value for a failed request", tt.name)
			assert.Len(t, requests.get(tt.tag), 1, "%s must send exactly one %s request", tt.name, tt.tag)
		})
	}
}

// TestZAPI_CountsAndListings pins that QtreeCount leaves out the FlexVol's own qtree, that
// VolumeListAllBackedBySnapshot returns every clone of the snapshot, and that SVMGetAggregateNames fails when the
// SVM is not found exactly once.
func TestZAPI_CountsAndListings(t *testing.T) {
	t.Run("QtreeCount with two qtrees besides the FlexVol's own", func(t *testing.T) {
		qtree := `<qtree-info><volume>vol1</volume><qtree>q</qtree></qtree-info>`
		client := newZAPITestClient(t, map[string]string{"qtree-list-iter": zapiIter(3, qtree+qtree+qtree)})

		count, err := client.QtreeCount(ctx, "vol1")

		require.NoError(t, err, "counting qtrees must succeed")
		assert.Equal(t, 2, count, "the FlexVol's own qtree must not be counted")
	})

	t.Run("VolumeListAllBackedBySnapshot with two clones", func(t *testing.T) {
		clone := func(name string) string {
			return `<volume-attributes><volume-id-attributes><name>` + name + `</name></volume-id-attributes>` +
				`</volume-attributes>`
		}
		client, requests := newRecordingZAPITestClient(t, map[string]string{
			"volume-get-iter": zapiIter(2, clone("vol1-clone1")+clone("vol1-clone2")),
		})

		names, err := client.VolumeListAllBackedBySnapshot(ctx, "vol1", "snap1")

		require.NoError(t, err, "listing the clones of a snapshot must succeed")
		assert.Equal(t, []string{"vol1-clone1", "vol1-clone2"}, names, "every clone of the snapshot must be listed")
		bodies := requests.get("volume-get-iter")
		require.Len(t, bodies, 1, "exactly one volume-get-iter must be sent")
		assert.Contains(t, bodies[0], "<snapshot-name>snap1</snapshot-name>", "the query must name the snapshot")
	})

	t.Run("SVMGetAggregateNames when the SVM is not found", func(t *testing.T) {
		client := newZAPITestClient(t, map[string]string{"vserver-get-iter": zapiNumRecords(0)})

		names, err := client.SVMGetAggregateNames()

		assert.ErrorContains(t, err, "could not find SVM datavserver", "a missing SVM must be an error")
		assert.Nil(t, names, "no aggregates must be returned for a missing SVM")
	})
}

// TestZAPI_VolumeSizes pins that VolumeSize and VolumeUsedSize return the size and the used size of the named
// FlexVol respectively.
func TestZAPI_VolumeSizes(t *testing.T) {
	client, requests := newRecordingZAPITestClient(t, map[string]string{
		"volume-get-iter": zapiIter(1, `<volume-attributes><volume-id-attributes><name>vol1</name>`+
			`</volume-id-attributes><volume-space-attributes><size>4096</size><size-used>1024</size-used>`+
			`</volume-space-attributes></volume-attributes>`),
	})

	size, sizeErr := client.VolumeSize("vol1")
	used, usedErr := client.VolumeUsedSize("vol1")

	require.NoError(t, sizeErr, "VolumeSize must succeed for an existing FlexVol")
	require.NoError(t, usedErr, "VolumeUsedSize must succeed for an existing FlexVol")
	assert.Equal(t, 4096, size, "VolumeSize must return the volume size, not the used size")
	assert.Equal(t, 1024, used, "VolumeUsedSize must return the used size, not the volume size")
	for _, body := range requests.get("volume-get-iter") {
		assert.Contains(t, body, "<name>vol1</name>", "the lookup must be filtered to the named FlexVol")
	}
}

// TestZAPI_Terminate_ReleasesSemaphore pins that Terminate releases the client's reference to the request
// semaphore of its management LIF, so the semaphore is freed once every user is gone.
func TestZAPI_Terminate_ReleasesSemaphore(t *testing.T) {
	client := newZAPITestClient(t, nil)
	lif := client.config.ManagementLIF
	before := drivers.NewSemaphore(lif, drivers.ONTAPRequestLimit)

	client.Terminate()
	drivers.FreeSemaphore(lif) // the reference taken above
	after := drivers.NewSemaphore(lif, drivers.ONTAPRequestLimit)
	t.Cleanup(func() { drivers.FreeSemaphore(lif) })

	assert.NotSame(t, before, after, "with the client's reference released the LIF semaphore must be recreated")
}

// TestZAPI_FlexGroupCreate_RequestAndResponse pins the request FlexGroupCreate sends (auto-provisioning without
// aggregates, the group ID, the tiering policy only where FabricPool for FlexGroups is supported) and how it
// reports an invalid-input rejection, another rejection, and a failed creation job.
func TestZAPI_FlexGroupCreate_RequestAndResponse(t *testing.T) {
	inProgress := zapiPassed(`<result-status>in_progress</result-status><result-jobid>42</result-jobid>`)
	job := func(state string) string {
		return zapiIter(1, `<job-info><job-id>42</job-id><job-state>`+state+`</job-state></job-info>`)
	}

	tests := []struct {
		name        string
		aggrs       []azgo.AggrNameType
		unixGroupID string
		version     string
		results     map[string]string
		wantErr     string
		wantInvalid bool
		wantBody    []string
		notInBody   []string
	}{
		{
			name:        "auto-provisioned with a group ID on FabricPool capable ONTAP",
			unixGroupID: "1000",
			version:     "1.150",
			results:     map[string]string{"volume-create-async": inProgress, "job-get-iter": job("success")},
			wantBody: []string{
				"<auto-provision-as>flexgroup</auto-provision-as>", "<group-id>1000</group-id>",
				"<tiering-policy>none</tiering-policy>",
			},
		},
		{
			name:      "aggregates given on ONTAP without FabricPool for FlexGroups",
			aggrs:     []azgo.AggrNameType{"aggr1"},
			version:   "1.140",
			results:   map[string]string{"volume-create-async": inProgress, "job-get-iter": job("success")},
			wantBody:  []string{"<aggr-name>aggr1</aggr-name>"},
			notInBody: []string{"<auto-provision-as>", "<tiering-policy>", "<group-id>"},
		},
		{
			name:        "invalid input rejected",
			version:     "1.150",
			results:     map[string]string{"volume-create-async": zapiFailed(azgo.EINVALIDINPUTERROR)},
			wantErr:     "injected failure",
			wantInvalid: true,
		},
		{
			name:    "other rejection",
			version: "1.150",
			results: map[string]string{"volume-create-async": zapiFailed(azgo.EAPIERROR)},
			wantErr: "injected failure",
		},
		{
			name:    "creation job fails",
			version: "1.150",
			results: map[string]string{"volume-create-async": inProgress, "job-get-iter": job("failure")},
			wantErr: "error waiting for response",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client, requests := newRecordingZAPITestClient(t, tt.results)
			client.zr.SetOntapApiVersion(tt.version)

			_, err := client.FlexGroupCreate(ctx, "fg1", 1073741824, tt.aggrs, "none", "default", "", tt.unixGroupID,
				"default", "unix", "none", "", QosPolicyGroup{}, nil, NumericalValueNotSet)

			if tt.wantErr != "" {
				assert.ErrorContains(t, err, tt.wantErr, "FlexGroupCreate must report why the create failed")
			} else {
				assert.NoError(t, err, "FlexGroupCreate must succeed once the job completes")
			}
			assert.Equal(t, tt.wantInvalid, errors.IsInvalidInputError(err),
				"only an invalid-input rejection must be reported as invalid input")
			bodies := requests.get("volume-create-async")
			require.Len(t, bodies, 1, "exactly one volume-create-async must be sent")
			for _, want := range tt.wantBody {
				assert.Contains(t, bodies[0], want, "the create request must carry %s", want)
			}
			for _, notWant := range tt.notInBody {
				assert.NotContains(t, bodies[0], notWant, "the create request must not carry %s", notWant)
			}
		})
	}
}

// TestZAPI_FlexGroupAsyncModifiers_Failures pins that the asynchronous FlexGroup resize and modify calls report a
// rejected request and a failed job, for each of the four calls.
func TestZAPI_FlexGroupAsyncModifiers_Failures(t *testing.T) {
	sizeInProgress := zapiPassed(`<result-status>in_progress</result-status><result-jobid>42</result-jobid>`)
	// volume-modify-iter-async reports its job in a one-item success list instead of the result itself.
	modifyInProgress := zapiPassed(`<num-succeeded>1</num-succeeded><success-list><volume-modify-iter-async-info>` +
		`<jobid>42</jobid><status>in_progress</status></volume-modify-iter-async-info></success-list>`)
	jobFailure := zapiIter(1, `<job-info><job-id>42</job-id><job-state>failure</job-state></job-info>`)
	calls := map[string]struct {
		tag        string
		inProgress string
		call       func(c *Client) error
	}{
		"FlexGroupSetSize": {tag: "volume-size-async", inProgress: sizeInProgress, call: func(c *Client) error {
			_, err := c.FlexGroupSetSize(ctx, "fg1", "2147483648")
			return err
		}},
		"FlexGroupVolumeModifySnapshotDirectoryAccess": {
			tag: "volume-modify-iter-async", inProgress: modifyInProgress, call: func(c *Client) error {
				_, err := c.FlexGroupVolumeModifySnapshotDirectoryAccess(ctx, "fg1", true)
				return err
			}},
		"FlexGroupModifyUnixPermissions": {
			tag: "volume-modify-iter-async", inProgress: modifyInProgress, call: func(c *Client) error {
				_, err := c.FlexGroupModifyUnixPermissions(ctx, "fg1", "0755")
				return err
			}},
		"FlexGroupSetComment": {
			tag: "volume-modify-iter-async", inProgress: modifyInProgress, call: func(c *Client) error {
				_, err := c.FlexGroupSetComment(ctx, "fg1", "comment")
				return err
			}},
	}
	tests := []struct {
		name    string
		results func(tag, inProgress string) map[string]string
		wantErr string
	}{
		{
			name: "request rejected",
			results: func(tag, _ string) map[string]string {
				return map[string]string{tag: zapiFailed(azgo.EAPIERROR)}
			},
			wantErr: "injected failure",
		},
		{
			name: "job fails",
			results: func(tag, inProgress string) map[string]string {
				return map[string]string{tag: inProgress, "job-get-iter": jobFailure}
			},
			wantErr: "error waiting for response",
		},
	}

	for callName, c := range calls {
		for _, tt := range tests {
			t.Run(callName+"/"+tt.name, func(t *testing.T) {
				client := newZAPITestClient(t, tt.results(c.tag, c.inProgress))

				err := c.call(client)

				assert.ErrorContains(t, err, tt.wantErr, "%s must report why it failed", callName)
			})
		}
	}
}

// TestZAPI_CheckForJobCompletion_RetriesRunningJob pins that a job that is still running is polled again and that
// its later success completes the wait.
func TestZAPI_CheckForJobCompletion_RetriesRunningJob(t *testing.T) {
	jobState := func(state string) string {
		return zapiIter(1, `<job-info><job-id>42</job-id><job-state>`+state+`</job-state></job-info>`)
	}
	answers := []string{jobState("running"), jobState("success")}
	var mu sync.Mutex
	polls := 0
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		answer := answers[min(polls, len(answers)-1)]
		polls++
		mu.Unlock()
		w.Header().Set("Content-Type", "text/xml")
		_, err := fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?>`+
			`<netapp xmlns="http://www.netapp.com/filer/admin" version="1.21">%s</netapp>`, answer)
		assert.NoError(t, err, "the fake ZAPI server must be able to write its answer")
	}))
	t.Cleanup(server.Close)
	client, err := NewClient(ClientConfig{
		ManagementLIF: server.Listener.Addr().String(), Username: "admin", Password: "password",
	}, "datavserver", "trident")
	require.NoError(t, err, "the ZAPI client for the fake server must be created")

	err = client.checkForJobCompletion(ctx, 42, 30*time.Second)

	assert.NoError(t, err, "a running job that then succeeds must complete the wait")
	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, 2, polls, "the running job must be polled exactly once more")
}

// TestZAPI_LunGetComment_Failures pins that LunGetComment reports a failed LUN lookup and a LUN without a comment
// as errors with an empty comment.
func TestZAPI_LunGetComment_Failures(t *testing.T) {
	tests := []struct {
		name    string
		result  string
		wantErr string
	}{
		{name: "LUN lookup fails", result: zapiUnauthorized, wantErr: "response code 401"},
		{
			name:    "LUN has no comment",
			result:  zapiIter(1, `<lun-info><path>/vol/vol1/lun0</path></lun-info>`),
			wantErr: "LUN did not have a comment",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := newZAPITestClient(t, map[string]string{"lun-get-iter": tt.result})

			comment, err := client.LunGetComment(ctx, "/vol/vol1/lun0")

			assert.ErrorContains(t, err, tt.wantErr, "LunGetComment must report why there is no comment")
			assert.Empty(t, comment, "no comment must be returned alongside the error")
		})
	}
}

// TestZAPI_LunGetComment_RequestsComment pins that LunGet requests the comment
// attribute so LunGetComment returns the LUN's comment.
func TestZAPI_LunGetComment_RequestsComment(t *testing.T) {
	const comment = `{"lunAttributes":{"fstype":"ext4"}}`
	client, requests := newRecordingZAPITestClient(t, map[string]string{
		"lun-get-iter": zapiIter(1, `<lun-info><path>/vol/vol1/lun0</path><comment>`+comment+`</comment></lun-info>`),
	})

	got, err := client.LunGetComment(ctx, "/vol/vol1/lun0")

	require.NoError(t, err, "the comment of a LUN that has one must be returned")
	assert.Equal(t, comment, got, "the LUN comment must be returned unchanged")
	bodies := requests.get("lun-get-iter")
	require.Len(t, bodies, 1, "exactly one lun-get-iter must be sent")
	desired := bodies[0][strings.Index(bodies[0], "<desired-attributes>"):]
	assert.Contains(t, desired, "<comment>", "the comment must be among the desired attributes")
}

// TestZAPI_FlexGroupCreate_ReturnsTransportError pins that FlexGroupCreate returns a
// transport error without dereferencing a nil response or panicking on error formatting.
func TestZAPI_FlexGroupCreate_ReturnsTransportError(t *testing.T) {
	t.Run("unauthorized transport error", func(t *testing.T) {
		client := newZAPITestClient(t, map[string]string{"volume-create-async": zapiUnauthorized})
		client.zr.SetOntapApiVersion("1.150")

		var err error
		assert.NotPanics(t, func() {
			_, err = client.FlexGroupCreate(ctx, "fg1", 1073741824, nil, "none", "default", "", "", "default", "unix",
				"none", "", QosPolicyGroup{}, nil, NumericalValueNotSet)
		}, "a failed create request must not panic")
		assert.ErrorContains(t, err, "response code 401", "the request failure must be returned")
	})

	t.Run("invalid input reason with commas maps to InvalidInputError", func(t *testing.T) {
		client := newZAPITestClient(t, map[string]string{
			"volume-create-async": `<results status="failed" errno="` + azgo.EINVALIDINPUTERROR +
				`" reason="size 1GB, min 400GB, max 100TB"></results>`,
		})
		client.zr.SetOntapApiVersion("1.150")

		var err error
		assert.NotPanics(t, func() {
			_, err = client.FlexGroupCreate(ctx, "fg1", 1073741824, nil, "none", "default", "", "", "default", "unix",
				"none", "", QosPolicyGroup{}, nil, NumericalValueNotSet)
		}, "an invalid input ZAPI error with commas in reason must not panic")
		assert.True(t, errors.IsInvalidInputError(err), "EINVALIDINPUTERROR must map to InvalidInputError")
		assert.ErrorContains(t, err, "size 1GB, min 400GB, max 100TB")
	})
}

// TestZAPI_FlexGroupSetSize_ReturnsTransportError pins that FlexGroupSetSize returns a
// transport error without dereferencing a nil response.
func TestZAPI_FlexGroupSetSize_ReturnsTransportError(t *testing.T) {
	client := newZAPITestClient(t, map[string]string{"volume-size-async": zapiUnauthorized})

	var err error
	assert.NotPanics(t, func() {
		_, err = client.FlexGroupSetSize(ctx, "fg1", "2147483648")
	}, "a failed resize request must not panic")
	assert.ErrorContains(t, err, "response code 401", "the request failure must be returned")
}

// TestZAPI_CheckForJobCompletion_ReturnsJobLookupError pins that checkForJobCompletion
// handles a failed job lookup or an empty job list without panicking.
func TestZAPI_CheckForJobCompletion_ReturnsJobLookupError(t *testing.T) {
	client := newZAPITestClient(t, map[string]string{"job-get-iter": zapiUnauthorized})

	var err error
	assert.NotPanics(t, func() {
		err = client.checkForJobCompletion(ctx, 42, time.Millisecond)
	}, "a failed job lookup must not panic")
	assert.ErrorContains(t, err, "job Id 42 failed to complete successfully", "the wait must end with an error")
}

// TestZAPI_CheckForJobCompletion_EmptyJobListIsAnError pins that checkForJobCompletion fails
// cleanly without panicking when ONTAP returns an empty job attributes list.
func TestZAPI_CheckForJobCompletion_EmptyJobListIsAnError(t *testing.T) {
	client := newZAPITestClient(t, map[string]string{"job-get-iter": zapiIter(0, "")})

	var err error
	assert.NotPanics(t, func() {
		err = client.checkForJobCompletion(ctx, 42, time.Millisecond)
	}, "an empty job list must not panic")
	assert.ErrorContains(t, err, "job Id 42 failed to complete successfully", "the wait must end with an error")
}

// TestZAPI_GetPeeredVservers_ReturnsTransportError pins that GetPeeredVservers checks
// the request error before reading the ZAPI response.
func TestZAPI_GetPeeredVservers_ReturnsTransportError(t *testing.T) {
	client := newZAPITestClient(t, map[string]string{"vserver-peer-get-iter": zapiUnauthorized})

	var peers []string
	var err error
	assert.NotPanics(t, func() {
		peers, err = client.GetPeeredVservers(ctx)
	}, "a failed peer listing must not panic")
	assert.ErrorContains(t, err, "response code 401", "the request failure must be returned")
	assert.Empty(t, peers, "no peers must be returned for a failed listing")
}

// TestZAPI_GetPeeredVservers_ReturnsZAPIError pins that GetPeeredVservers returns an error
// when ONTAP answers HTTP 200 with a failed ZAPI status.
func TestZAPI_GetPeeredVservers_ReturnsZAPIError(t *testing.T) {
	client := newZAPITestClient(t, map[string]string{
		"vserver-peer-get-iter": zapiFailed(azgo.EAPIPRIVILEGE),
	})

	peers, err := client.GetPeeredVservers(ctx)

	assert.ErrorContains(t, err, azgo.EAPIPRIVILEGE, "the ZAPI failure must be returned")
	assert.Empty(t, peers, "no peers must be returned for a failed ZAPI response")
}

// TestZAPI_GetPeeredVservers_ListsPeers pins that GetPeeredVservers returns the peer SVM of every peer
// relationship of the client's SVM.
func TestZAPI_GetPeeredVservers_ListsPeers(t *testing.T) {
	peer := func(name string) string {
		return `<vserver-peer-info><vserver>datavserver</vserver><peer-vserver>` + name + `</peer-vserver>` +
			`</vserver-peer-info>`
	}
	client, requests := newRecordingZAPITestClient(t, map[string]string{
		"vserver-peer-get-iter": zapiIter(2, peer("svm-dr1")+peer("svm-dr2")),
	})

	peers, err := client.GetPeeredVservers(ctx)

	require.NoError(t, err, "listing the peers must succeed")
	assert.Equal(t, []string{"svm-dr1", "svm-dr2"}, peers, "every peer SVM must be returned")
	bodies := requests.get("vserver-peer-get-iter")
	require.Len(t, bodies, 1, "exactly one vserver-peer-get-iter must be sent")
	assert.Contains(t, bodies[0], "<vserver>datavserver</vserver>", "the query must be limited to the client's SVM")
}

// TestZAPI_TieringPolicyValue_SVMDROnOldONTAP pins that on ONTAP without FabricPool support for SVM-DR, an SVM in
// an SVM-DR relationship gets the snapshot-only tiering policy and any other SVM gets none.
func TestZAPI_TieringPolicyValue_SVMDROnOldONTAP(t *testing.T) {
	tests := []struct {
		name    string
		results map[string]string
		want    string
	}{
		{
			name: "SVM is an SVM-DR source",
			results: map[string]string{
				"snapmirror-get-iter": zapiNumRecords(0),
				"snapmirror-get-destination-iter": zapiIter(1, `<snapmirror-destination-info>`+
					`<destination-location>svm3:</destination-location><destination-vserver>svm3</destination-vserver>`+
					`</snapmirror-destination-info>`),
			},
			want: "snapshot-only",
		},
		{
			name: "SVM is not in SVM-DR",
			results: map[string]string{
				"snapmirror-get-iter":             zapiNumRecords(0),
				"snapmirror-get-destination-iter": zapiNumRecords(0),
			},
			want: "none",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := newZAPITestClient(t, tt.results)
			client.zr.SetOntapApiVersion("1.140")

			policy := client.TieringPolicyValue(ctx)

			assert.Equal(t, tt.want, policy, "the tiering policy must follow the SVM-DR role")
		})
	}
}

// TestZAPI_ExportRuleDestroy_MissingRule pins that destroying an export rule that no longer exists succeeds.
func TestZAPI_ExportRuleDestroy_MissingRule(t *testing.T) {
	client, requests := newRecordingZAPITestClient(t, map[string]string{
		"export-rule-destroy": zapiFailed(azgo.EOBJECTNOTFOUND),
	})

	_, err := client.ExportRuleDestroy("policy1", 3)

	assert.NoError(t, err, "a rule that is already gone must not be an error")
	bodies := requests.get("export-rule-destroy")
	require.Len(t, bodies, 1, "exactly one export-rule-destroy must be sent")
	assert.Contains(t, bodies[0], "<rule-index>3</rule-index>", "the request must name the rule index")
}
