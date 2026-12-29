// Copyright 2026 NetApp, Inc. All Rights Reserved.

package ontap

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/RoaringBitmap/roaring/v2"
	"github.com/stretchr/testify/assert"
	"go.uber.org/mock/gomock"

	tridentconfig "github.com/netapp/trident/config"
	. "github.com/netapp/trident/logging"
	"github.com/netapp/trident/mocks/mock_pkg/mock_locks"
	mockapi "github.com/netapp/trident/mocks/mock_storage_drivers/mock_ontap"
	"github.com/netapp/trident/mocks/mock_utils/mock_iscsi"
	"github.com/netapp/trident/pkg/locks"
	"github.com/netapp/trident/storage"
	sa "github.com/netapp/trident/storage_attribute"
	drivers "github.com/netapp/trident/storage_drivers"
	"github.com/netapp/trident/storage_drivers/ontap/api"
	"github.com/netapp/trident/storage_drivers/ontap/awsapi"
	utilserrors "github.com/netapp/trident/utils/errors"
	"github.com/netapp/trident/utils/filesystem"
	"github.com/netapp/trident/utils/iscsi"
	"github.com/netapp/trident/utils/models"
)

var failed = errors.New("failed")

func NewTestLUNHelper(storagePrefix string, driverContext tridentconfig.DriverContext) *LUNHelper {
	commonConfigJSON := fmt.Sprintf(`
	{
	    "managementLIF":     "10.0.207.8",
	    "dataLIF":           "10.0.207.7",
	    "svm":               "iscsi_vs",
	    "aggregate":         "aggr1",
	    "username":          "admin",
	    "password":          "password",
	    "storageDriverName": "ontap-san-economy",
	    "storagePrefix":     "%v",
	    "debugTraceFlags":   {"method": true, "api": true},
	    "version":1
	}
	`, storagePrefix)
	// parse commonConfigJSON into a CommonStorageDriverConfig object
	commonConfig, err := drivers.ValidateCommonSettings(context.Background(), commonConfigJSON)
	if err != nil {
		Log().Errorf("could not decode JSON configuration: %v", err)
		return nil
	}
	config := &drivers.OntapStorageDriverConfig{}
	config.CommonStorageDriverConfig = commonConfig
	helper := NewLUNHelper(*config, driverContext)
	return helper
}

func TestSnapshotNames_DockerContext(t *testing.T) {
	helper := NewTestLUNHelper("storagePrefix_", tridentconfig.ContextDocker)

	snapName1 := helper.getInternalSnapshotName("snapshot-123")
	assert.Equal(t, "_snapshot_snapshot_123", snapName1, "Strings not equal")

	snapName2 := helper.getInternalSnapshotName("snapshot")
	assert.Equal(t, "_snapshot_snapshot", snapName2, "Strings not equal")

	snapName3 := helper.getInternalSnapshotName("_snapshot")
	assert.Equal(t, "_snapshot__snapshot", snapName3, "Strings not equal")

	snapName4 := helper.getInternalSnapshotName("_____snapshot")
	assert.Equal(t, "_snapshot______snapshot", snapName4, "Strings not equal")

	k8sSnapName1 := helper.getInternalSnapshotName("snapshot-0bf1ec69_da4b_11e9_bd10_000c29e763d8")
	assert.Equal(t, "_snapshot_snapshot_0bf1ec69_da4b_11e9_bd10_000c29e763d8", k8sSnapName1, "Strings not equal")
}

func TestSnapshotNames_KubernetesContext(t *testing.T) {
	helper := NewTestLUNHelper("storagePrefix_", tridentconfig.ContextCSI)

	k8sSnapName1 := helper.getInternalSnapshotName("snapshot-0bf1ec69_da4b_11e9_bd10_000c29e763d8")
	assert.Equal(t, "_snapshot_snapshot_0bf1ec69_da4b_11e9_bd10_000c29e763d8", k8sSnapName1, "Strings not equal")

	k8sSnapName2 := helper.getInternalSnapshotName("mySnap")
	assert.Equal(t, "_snapshot_mySnap", k8sSnapName2, "Strings not equal")
}

func TestHelperGetters(t *testing.T) {
	helper := NewTestLUNHelper("storagePrefix_", tridentconfig.ContextDocker)

	snapPathPatternForVolume := helper.GetSnapPathPatternForVolume("storagePrefix_my-Vol")
	assert.Equal(t, "/vol/*/storagePrefix_my_Vol_snapshot_*", snapPathPatternForVolume, "Strings not equal")

	snapPath := helper.GetSnapPath("my-Bucket", "storagePrefix_my-Lun", "snap-1")
	assert.Equal(t, "/vol/my_Bucket/storagePrefix_my_Lun_snapshot_snap_1", snapPath, "Strings not equal")

	snapName1 := helper.GetSnapshotName("storagePrefix_my-Lun", "my-Snapshot")
	assert.Equal(t, "storagePrefix_my_Lun_snapshot_my_Snapshot", snapName1, "Strings not equal")

	snapName2 := helper.GetSnapshotName("my-Lun", "snapshot-123")
	assert.Equal(t, "my_Lun_snapshot_snapshot_123", snapName2, "Strings not equal")

	internalVolName := helper.GetInternalVolumeName("my-Lun")
	assert.Equal(t, "my_Lun", internalVolName, "Strings not equal")

	lunPath := helper.GetLUNPath("my-Bucket", "my-Lun")
	assert.Equal(t, "/vol/my_Bucket/my_Lun", lunPath, "Strings not equal")

	lunName := helper.GetInternalVolumeNameFromPath(lunPath)
	assert.Equal(t, "my_Lun", lunName, "Strings not equal")

	lunPathPatternForVolume := helper.GetLUNPathPattern("my-Vol")
	assert.Equal(t, "/vol/*/storagePrefix_my_Vol", lunPathPatternForVolume, "Strings not equal")
}

func TestValidateLUN(t *testing.T) {
	helper := NewTestLUNHelper("storagePrefix_", tridentconfig.ContextDocker)

	isValid := helper.IsValidSnapLUNPath("/vol/myBucket/storagePrefix_myLun_snapshot_mysnap")
	assert.True(t, isValid, "boolean not true")
}

func TestGetComponents_DockerContext(t *testing.T) {
	helper := NewTestLUNHelper("storagePrefix_", tridentconfig.ContextDocker)
	snapName := helper.GetSnapshotNameFromSnapLUNPath("/vol/myBucket/storagePrefix_myLun_snapshot_mysnap")
	assert.Equal(t, "mysnap", snapName, "Strings not equal")

	volName := helper.GetExternalVolumeNameFromPath("/vol/myBucket/storagePrefix_myLun_snapshot_mysnap")
	assert.Equal(t, "myLun", volName, "Strings not equal")

	bucketName := helper.GetBucketName("/vol/myBucket/storagePrefix_myLun_snapshot_mysnap")
	assert.Equal(t, "myBucket", bucketName, "Strings not equal")
}

func TestGetComponents_KubernetesContext(t *testing.T) {
	helper := NewTestLUNHelper("storagePrefix_", tridentconfig.ContextCSI)
	snapName := helper.GetSnapshotNameFromSnapLUNPath("/vol/myBucket/storagePrefix_myLun_snapshot_snapshot_123")
	assert.Equal(t, "snapshot_123", snapName, "Strings not equal")

	snapName2 := helper.GetSnapshotNameFromSnapLUNPath("/vol/myBucket/storagePrefix_myLun_snapshot_mysnap")
	assert.Equal(t, "mysnap", snapName2, "Strings not equal")

	volName := helper.GetExternalVolumeNameFromPath("/vol/myBucket/storagePrefix_myLun_snapshot_mysnap")
	assert.Equal(t, "myLun", volName, "Strings not equal")

	bucketName := helper.GetBucketName("/vol/myBucket/storagePrefix_myLun_snapshot_mysnap")
	assert.Equal(t, "myBucket", bucketName, "Strings not equal")
}

func TestGetComponentsNoSnapshot(t *testing.T) {
	helper := NewTestLUNHelper("storagePrefix_", tridentconfig.ContextDocker)
	snapName := helper.GetSnapshotNameFromSnapLUNPath("/vol/myBucket/storagePrefix_myLun")
	assert.Equal(t, "", snapName, "Strings not equal")

	volName := helper.GetExternalVolumeNameFromPath("/vol/myBucket/storagePrefix_myLun")
	assert.Equal(t, "myLun", volName, "Strings not equal")

	bucketName := helper.GetBucketName("/vol/myBucket/storagePrefix_myLun")
	assert.Equal(t, "myBucket", bucketName, "Strings not equal")

	snapName2 := helper.GetSnapshotNameFromSnapLUNPath("/vol/myBucket/storagePrefix_myLun")
	assert.Equal(t, "", snapName2, "Strings not equal")

	volName2 := helper.GetExternalVolumeNameFromPath("myBucket/storagePrefix_myLun")
	assert.NotEqual(t, "myLun", volName2, "Strings are equal")
	assert.Equal(t, "", volName2, "Strings are NOT equal")
}

func TestGetSnapPathPatternForVolume(t *testing.T) {
	helper := NewTestLUNHelper("storagePrefix_", tridentconfig.ContextCSI)

	tests := []struct {
		name               string
		internalVolumeName string
		expectedPattern    string
	}{
		{
			name:               "prefixed LUN name",
			internalVolumeName: "storagePrefix_pvc_ff297a18_921a_4435_b679_c3fea351f92c",
			expectedPattern:    "/vol/*/storagePrefix_pvc_ff297a18_921a_4435_b679_c3fea351f92c_snapshot_*",
		},
		{
			name:               "dashes are converted to underscores",
			internalVolumeName: "storagePrefix_pvc-ff297a18-921a-4435-b679-c3fea351f92c",
			expectedPattern:    "/vol/*/storagePrefix_pvc_ff297a18_921a_4435_b679_c3fea351f92c_snapshot_*",
		},
		{
			// A nameTemplate LUN name need not start with the storage prefix, and the pattern must still be
			// anchored to the whole LUN name so it cannot match snap-LUNs of unrelated volumes.
			name:               "nameTemplate LUN name without the storage prefix",
			internalVolumeName: "trident_test_pvc_ff297a18",
			expectedPattern:    "/vol/*/trident_test_pvc_ff297a18_snapshot_*",
		},
		{
			name:               "empty LUN name",
			internalVolumeName: "",
			expectedPattern:    "/vol/*/_snapshot_*",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			pattern := helper.GetSnapPathPatternForVolume(test.internalVolumeName)

			assert.Equal(t, test.expectedPattern, pattern)
		})
	}
}

func TestGetSnapshotNameForVolume(t *testing.T) {
	helper := NewTestLUNHelper("storagePrefix_", tridentconfig.ContextCSI)

	tests := []struct {
		name                 string
		snapLunPath          string
		internalVolumeName   string
		expectedSnapshotName string
	}{
		{
			name:                 "prefixed snap-LUN",
			snapLunPath:          "/vol/myBucket/storagePrefix_myLun_snapshot_mySnap",
			internalVolumeName:   "storagePrefix_myLun",
			expectedSnapshotName: "mySnap",
		},
		{
			// The storage prefix is absent from a nameTemplate LUN name, so the snapshot name must still be
			// recovered without relying on it.
			name:                 "nameTemplate snap-LUN without the storage prefix",
			snapLunPath:          "/vol/myBucket/trident_test_myLun_snapshot_mySnap",
			internalVolumeName:   "trident_test_myLun",
			expectedSnapshotName: "mySnap",
		},
		{
			name:                 "dashes in the volume name",
			snapLunPath:          "/vol/myBucket/storagePrefix_my_Lun_snapshot_mySnap",
			internalVolumeName:   "storagePrefix_my-Lun",
			expectedSnapshotName: "mySnap",
		},
		{
			name:                 "snapshot name containing the separator",
			snapLunPath:          "/vol/myBucket/storagePrefix_myLun_snapshot_snapshot_123",
			internalVolumeName:   "storagePrefix_myLun",
			expectedSnapshotName: "snapshot_123",
		},
		{
			name:                 "snap-LUN of another volume",
			snapLunPath:          "/vol/myBucket/storagePrefix_otherLun_snapshot_mySnap",
			internalVolumeName:   "storagePrefix_myLun",
			expectedSnapshotName: "",
		},
		{
			// myLun2 must not be mistaken for a snapshot of myLun.
			name:                 "snap-LUN of a volume whose name extends this one",
			snapLunPath:          "/vol/myBucket/storagePrefix_myLun2_snapshot_mySnap",
			internalVolumeName:   "storagePrefix_myLun",
			expectedSnapshotName: "",
		},
		{
			name:                 "source LUN rather than a snap-LUN",
			snapLunPath:          "/vol/myBucket/storagePrefix_myLun",
			internalVolumeName:   "storagePrefix_myLun",
			expectedSnapshotName: "",
		},
		{
			name:                 "empty volume name",
			snapLunPath:          "/vol/myBucket/storagePrefix_myLun_snapshot_mySnap",
			internalVolumeName:   "",
			expectedSnapshotName: "",
		},
		{
			name:                 "empty path",
			snapLunPath:          "",
			internalVolumeName:   "storagePrefix_myLun",
			expectedSnapshotName: "",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			snapshotName := helper.GetSnapshotNameForVolume(test.snapLunPath, test.internalVolumeName)

			assert.Equal(t, test.expectedSnapshotName, snapshotName)
		})
	}
}

func newTestOntapSanEcoDriver(t *testing.T, vserverAdminHost, vserverAdminPort, vserverAggrName string, useREST bool,
	fsxId *string, apiOverride api.OntapAPI,
) *SANEconomyStorageDriver {
	config := &drivers.OntapStorageDriverConfig{}
	sp := func(s string) *string { return &s }

	config.CommonStorageDriverConfig = &drivers.CommonStorageDriverConfig{}
	config.CommonStorageDriverConfig.DebugTraceFlags = make(map[string]bool)
	config.CommonStorageDriverConfig.DebugTraceFlags["method"] = true
	config.CommonStorageDriverConfig.DebugTraceFlags["api"] = true

	config.ManagementLIF = vserverAdminHost + ":" + vserverAdminPort
	config.SVM = "SVM1"
	config.Aggregate = vserverAggrName
	config.Username = "ontap-san-economy-user"
	config.Password = "password1!"
	config.StorageDriverName = "ontap-san-economy"
	config.StoragePrefix = sp("test_")
	config.UseREST = &useREST

	if fsxId != nil {
		config.AWSConfig = &drivers.AWSConfig{}
		config.AWSConfig.FSxFilesystemID = *fsxId
	}

	iscsiClient, err := iscsi.New()
	assert.NoError(t, err)

	sanEcoDriver := &SANEconomyStorageDriver{
		iscsi:        iscsiClient,
		flexvolLocks: locks.NewGCNamedMutex(),
		managedPool:  getManagedPool(nil),
	}
	sanEcoDriver.Config = *config

	numRecords := api.DefaultZapiRecords
	if config.DriverContext == tridentconfig.ContextDocker {
		numRecords = api.MaxZapiRecords
	}

	var ontapAPI api.OntapAPI

	if apiOverride != nil {
		ontapAPI = apiOverride
	} else {
		if *config.UseREST {
			ontapAPI, _ = api.NewRestClientFromOntapConfig(context.TODO(), config)
		} else {
			ontapAPI, _ = api.NewZAPIClientFromOntapConfig(context.TODO(), config, numRecords)
		}
	}

	sanEcoDriver.API = ontapAPI
	sanEcoDriver.telemetry = &Telemetry{
		Plugin:        sanEcoDriver.Name(),
		SVM:           "SVM1",
		StoragePrefix: *sanEcoDriver.Config.StoragePrefix,
		Driver:        sanEcoDriver,
	}

	return sanEcoDriver
}

func newMockAWSOntapSanEcoDriver(t *testing.T) (*mockapi.MockOntapAPI, *mockapi.MockAWSAPI, *SANEconomyStorageDriver) {
	vserverAdminHost := ONTAPTEST_LOCALHOST
	vserverAdminPort := "0"
	vserverAggrName := ONTAPTEST_VSERVER_AGGR_NAME
	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)
	mockAWSAPI := mockapi.NewMockAWSAPI(mockCtrl)
	mockAPI.EXPECT().IsREST().AnyTimes().Return(false)
	mockAPI.EXPECT().SupportsFeature(gomock.Any(), api.BalancedPlacement).AnyTimes().Return(false)
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)

	mockAPI.EXPECT().EmsAutosupportLog(gomock.Any(), gomock.Any(), "1", false, "heartbeat",
		gomock.Any(), gomock.Any(), 1, "trident", 5).AnyTimes()

	driver := newTestOntapSanEcoDriver(t, vserverAdminHost, vserverAdminPort, vserverAggrName, false, new(FSX_ID), mockAPI)
	driver.AWSAPI = mockAWSAPI
	stopTelemetryOnCleanup(t, driver)
	return mockAPI, mockAWSAPI, driver
}

func newMockOntapSanEcoDriver(t *testing.T) (*mockapi.MockOntapAPI, *SANEconomyStorageDriver) {
	vserverAdminHost := ONTAPTEST_LOCALHOST
	vserverAdminPort := "0"
	vserverAggrName := ONTAPTEST_VSERVER_AGGR_NAME

	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)
	mockAPI.EXPECT().IsREST().AnyTimes().Return(false)
	mockAPI.EXPECT().SupportsFeature(gomock.Any(), api.BalancedPlacement).AnyTimes().Return(false)
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)

	mockAPI.EXPECT().EmsAutosupportLog(gomock.Any(), gomock.Any(), "1", false, "heartbeat",
		gomock.Any(), gomock.Any(), 1, "trident", 5).AnyTimes()

	driver := newTestOntapSanEcoDriver(t, vserverAdminHost, vserverAdminPort, vserverAggrName, false, nil, mockAPI)
	stopTelemetryOnCleanup(t, driver)
	return mockAPI, driver
}

func TestOntapSanEcoStorageDriverConfigString(t *testing.T) {
	vserverAdminHost := ONTAPTEST_LOCALHOST
	vserverAdminPort := "0"
	vserverAggrName := ONTAPTEST_VSERVER_AGGR_NAME

	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)

	sanEcoDrivers := []*SANEconomyStorageDriver{
		newTestOntapSanEcoDriver(t, vserverAdminHost, vserverAdminPort, vserverAggrName, false, nil, mockAPI),
	}

	sensitiveIncludeList := map[string]string{
		"username":        "ontap-san-economy-user",
		"password":        "password1!",
		"client username": "client_username",
		"client password": "client_password",
	}

	externalIncludeList := map[string]string{
		"<REDACTED>":                   "<REDACTED>",
		"username":                     "Username:<REDACTED>",
		"password":                     "Password:<REDACTED>",
		"api":                          "API:<REDACTED>",
		"chap username":                "ChapUsername:<REDACTED>",
		"chap initiator secret":        "ChapInitiatorSecret:<REDACTED>",
		"chap target username":         "ChapTargetUsername:<REDACTED>",
		"chap target initiator secret": "ChapTargetInitiatorSecret:<REDACTED>",
		"client private key":           "ClientPrivateKey:<REDACTED>",
	}

	for _, sanEcoDriver := range sanEcoDrivers {
		for key, val := range externalIncludeList {
			assert.Contains(t, sanEcoDriver.String(), val,
				"ontap-san-economy driver does not contain %v", key)
			assert.Contains(t, sanEcoDriver.GoString(), val,
				"ontap-san-economy driver does not contain %v", key)
		}

		for key, val := range sensitiveIncludeList {
			assert.NotContains(t, sanEcoDriver.String(), val,
				"ontap-san-economy driver contains %v", key)
			assert.NotContains(t, sanEcoDriver.GoString(), val,
				"ontap-san-economy driver contains %v", key)
		}
	}
}

func TestSANEconomyStorageDriverGetResizeDeltaBytes(t *testing.T) {
	_, driver := newMockOntapSanEcoDriver(t)
	assert.Equal(t, int64(tridentconfig.SANResizeDelta), driver.GetResizeDeltaBytes())
}

func TestOntapSanEconomyTerminate(t *testing.T) {
	vserverAdminHost := ONTAPTEST_LOCALHOST
	vserverAggrName := ONTAPTEST_VSERVER_AGGR_NAME

	server := api.NewFakeUnstartedVserver(ctx, vserverAdminHost, vserverAggrName)
	server.StartTLS()

	_, port, err := net.SplitHostPort(server.Listener.Addr().String())
	assert.Nil(t, err, "Unable to get Web host port %s", port)

	defer func() {
		if r := recover(); r != nil {
			server.Close()
			t.Error("Panic in fake filer", r)
		}
	}()

	cases := [][]struct {
		igroupName         string
		igroupExistingIQNs []string
	}{
		// 2 different cluster backends - remove backend
		{
			{
				igroupName:         "igroup1",
				igroupExistingIQNs: []string{"IQN1", "IQN2"},
			},
			{
				igroupName:         "igroup2",
				igroupExistingIQNs: []string{"IQN3", "IQN4"},
			},
		},
		{
			{
				igroupName:         "igroup1",
				igroupExistingIQNs: []string{},
			},
		},
	}

	for _, testCase := range cases {

		api.FakeIgroups = map[string]map[string]struct{}{}

		var ontapSanDrivers []*SANEconomyStorageDriver

		for _, driverInfo := range testCase {

			// simulate existing IQNs on the vserver
			igroupsIQNMap := map[string]struct{}{}
			for _, iqn := range driverInfo.igroupExistingIQNs {
				igroupsIQNMap[iqn] = struct{}{}
			}

			api.FakeIgroups[driverInfo.igroupName] = igroupsIQNMap

			sanEcoStorageDriver := newTestOntapSanEcoDriver(t, vserverAdminHost, port, vserverAggrName, false, nil, nil)
			sanEcoStorageDriver.Config.IgroupName = driverInfo.igroupName
			sanEcoStorageDriver.telemetry = nil
			ontapSanDrivers = append(ontapSanDrivers, sanEcoStorageDriver)
		}

		for driverIndex, driverInfo := range testCase {
			ontapSanDrivers[driverIndex].Terminate(ctx, "")
			assert.NotContains(t, api.FakeIgroups, api.FakeIgroups[driverInfo.igroupName])
		}

	}
}

func TestOntapSanEconomyTerminate_Failed(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	d.Config.DriverContext = tridentconfig.ContextCSI
	d.telemetry = &Telemetry{
		done: make(chan struct{}),
	}

	mockAPI.EXPECT().IgroupDestroy(ctx, gomock.Any()).Times(1).Return(errors.New("failed to destroy igroup"))
	mockAPI.EXPECT().Terminate().AnyTimes()

	d.Terminate(ctx, "")

	assert.False(t, d.initialized)
}

func TestEconomyGetChapInfo(t *testing.T) {
	type fields struct {
		initialized   bool
		Config        drivers.OntapStorageDriverConfig
		ips           []string
		physicalPools map[string]storage.Pool
		virtualPools  map[string]storage.Pool
	}
	type args struct {
		in0 context.Context
		in1 string
		in2 string
	}
	tests := []struct {
		name   string
		fields fields
		args   args
		want   *models.IscsiChapInfo
	}{
		{
			name: "driverInitialized",
			fields: fields{
				initialized: true,
				Config: drivers.OntapStorageDriverConfig{
					UseCHAP:                   true,
					ChapUsername:              "foo",
					ChapInitiatorSecret:       "bar",
					ChapTargetUsername:        "baz",
					ChapTargetInitiatorSecret: "biz",
				},
				ips:           nil,
				physicalPools: nil,
				virtualPools:  nil,
			},
			args: args{
				in0: nil,
				in1: "volume",
				in2: "node",
			},
			want: &models.IscsiChapInfo{
				UseCHAP:              true,
				IscsiUsername:        "foo",
				IscsiInitiatorSecret: "bar",
				IscsiTargetUsername:  "baz",
				IscsiTargetSecret:    "biz",
			},
		},
		{
			name: "driverUninitialized",
			fields: fields{
				initialized: false,
				Config: drivers.OntapStorageDriverConfig{
					UseCHAP:                   true,
					ChapUsername:              "biz",
					ChapInitiatorSecret:       "baz",
					ChapTargetUsername:        "bar",
					ChapTargetInitiatorSecret: "foo",
				},
				ips:           nil,
				physicalPools: nil,
				virtualPools:  nil,
			},
			args: args{
				in0: nil,
				in1: "volume",
				in2: "node",
			},
			want: &models.IscsiChapInfo{
				UseCHAP:              true,
				IscsiUsername:        "biz",
				IscsiInitiatorSecret: "baz",
				IscsiTargetUsername:  "bar",
				IscsiTargetSecret:    "foo",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := &SANEconomyStorageDriver{
				initialized:   tt.fields.initialized,
				Config:        tt.fields.Config,
				ips:           tt.fields.ips,
				physicalPools: tt.fields.physicalPools,
				virtualPools:  tt.fields.virtualPools,
			}
			got, err := d.GetChapInfo(tt.args.in0, tt.args.in1, tt.args.in2)
			if err != nil {
				t.Errorf("GetChapInfo(%v, %v, %v)", tt.args.in0, tt.args.in1, tt.args.in2)
			}
			assert.Equalf(t, tt.want, got, "GetChapInfo(%v, %v, %v)", tt.args.in0, tt.args.in1, tt.args.in2)
		})
	}
}

func TestGetLUNPathEconomy(t *testing.T) {
	lunPathEco := GetLUNPathEconomy("ndvp_lun_pool_ciqptQLQdpAeKPep1_QRFXEBJHCT", "ciqptQLQdpAeKPep1_cFfRTWQibX")
	assert.Equal(t, "/vol/ndvp_lun_pool_ciqptQLQdpAeKPep1_QRFXEBJHCT/ciqptQLQdpAeKPep1_cFfRTWQibX", lunPathEco,
		"Incorrect lun economy path")
}

func TestGetInternalVolumeNamenoPrefix(t *testing.T) {
	helper := NewTestLUNHelper("", tridentconfig.ContextDocker)
	internalVolName := helper.GetInternalVolumeName("my-Lun")
	assert.Equal(t, "my_Lun", internalVolName, "Incorrect lun economy path")
}

func TestGetSnapshotNameFromSnapLUNPathBlank(t *testing.T) {
	helper := NewTestLUNHelper("", tridentconfig.ContextDocker)
	snapName := helper.GetSnapshotNameFromSnapLUNPath("")
	assert.Equal(t, "", snapName, "Incorrect snapshot lun name")
}

func TestGetBucketName(t *testing.T) {
	helper := NewTestLUNHelper("", tridentconfig.ContextDocker)
	snapName := helper.GetBucketName("")
	assert.Equal(t, "", snapName, "Incorrect bucket name")
}

func TestGetAPI(t *testing.T) {
	_, d := newMockOntapSanEcoDriver(t)

	result := d.GetAPI()

	assert.True(t, reflect.DeepEqual(result, d.API), "Incorrect API returned")
}

func TestGetTelemetry(t *testing.T) {
	_, d := newMockOntapSanEcoDriver(t)

	d.telemetry = &Telemetry{
		Plugin:        d.Name(),
		SVM:           d.Config.SVM,
		StoragePrefix: *d.Config.StoragePrefix,
		Driver:        d,
		done:          make(chan struct{}),
	}
	assert.True(t, reflect.DeepEqual(d.telemetry, d.GetTelemetry()), "Incorrect API returned")
}

func TestBackendNameUnset(t *testing.T) {
	_, d := newMockOntapSanEcoDriver(t)

	d.Config.BackendName = ""
	d.ips = []string{"127.0.0.1"}
	assert.Equal(t, d.BackendName(), "ontapsaneco_127.0.0.1", "Incorrect bucket name")
}

func TestBackendNameSet(t *testing.T) {
	_, d := newMockOntapSanEcoDriver(t)
	d.Config.BackendName = "ontapsaneco"
	d.ips = []string{"127.0.0.1"}

	assert.Equal(t, d.BackendName(), "ontapsaneco", "Incorrect backend name")
}

func TestDriverInitialized(t *testing.T) {
	_, d := newMockOntapSanEcoDriver(t)

	d.initialized = true
	assert.Equal(t, d.Initialized(), d.initialized, "Incorrect initialization status")
}

func TestOntapSanEconomyTerminateCSI(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	d.telemetry = nil
	d.Config.DriverContext = tridentconfig.ContextCSI

	mockAPI.EXPECT().IgroupDestroy(ctx, gomock.Any()).Times(1).Return(nil)
	mockAPI.EXPECT().Terminate().AnyTimes()

	d.Terminate(ctx, "")
	assert.False(t, d.initialized)
}

func TestDriverValidate(t *testing.T) {
	_, d := newMockOntapSanEcoDriver(t)

	result := d.validate(ctx)
	assert.NoError(t, result, "San Economy driver validation failed")
}

func TestDriverIgnoresDataLIF(t *testing.T) {
	_, d := newMockOntapSanEcoDriver(t)
	d.Config.DataLIF = "foo"

	assert.NoError(t, d.validate(ctx), "driver validation succeeded: data LIF is ignored")
}

func TestDriverValidateInvalidPrefix(t *testing.T) {
	_, d := newMockOntapSanEcoDriver(t)

	d.Config.StoragePrefix = new("B@D")

	assert.EqualError(t, d.validate(ctx), "storage prefix may only contain letters/digits/underscore/dash")
}

func TestDriverValidateInvalidPools(t *testing.T) {
	_, d := newMockOntapSanEcoDriver(t)
	pool1 := storage.NewStoragePool(nil, "pool1")
	pool1.InternalAttributes()[BalancedPlacement] = "false"
	pool1.InternalAttributes()[SpaceReserve] = "iaminvalid"
	d.physicalPools = map[string]storage.Pool{"pool1": pool1}

	result := d.validate(ctx)
	assert.EqualError(t, result, "storage pool validation failed: invalid spaceReserve iaminvalid in pool pool1")
}

func TestOntapSanEconomyVolumeCreate(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	pool1 := storage.NewStoragePool(nil, "pool1")
	pool1.SetInternalAttributes(map[string]string{
		SpaceReserve:      "none",
		SnapshotPolicy:    "fake-snap-policy",
		SnapshotReserve:   "10",
		UnixPermissions:   "0755",
		ExportPolicy:      "fake-export-policy",
		SecurityStyle:     "mixed",
		Encryption:        "false",
		TieringPolicy:     "none",
		FormatOptions:     "-b 4096",
		QosPolicy:         "fake-qos-policy",
		AdaptiveQosPolicy: "",
		LUKSEncryption:    "false",
	})
	d.physicalPools = map[string]storage.Pool{"pool1": pool1}
	volConfig := &storage.VolumeConfig{
		Size:         "1g",
		Encryption:   "false",
		FileSystem:   "xfs",
		Name:         "pvc-12345678-1234-1234-1234-123456789abc",
		InternalName: "pvc_12345678_1234_1234_1234_123456789abc",
	}
	volAttrs := map[string]sa.Request{}
	d.Config.LimitVolumeSize = "2g"

	// Double-check locking pattern: VolumeListByAttrs called twice when no FlexVol found
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(2).Return(api.Luns{}, nil)
	mockAPI.EXPECT().VolumeListByAttrs(ctx, gomock.Any()).Times(2).Return(api.Volumes{}, nil)
	mockAPI.EXPECT().VolumeCreate(ctx, gomock.Any()).Times(1).Return("", nil)
	mockAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Times(1).Return(&api.Volume{}, nil)
	mockAPI.EXPECT().VolumeSetSize(ctx, gomock.Any(), gomock.Any()).Times(1).Return(nil)
	mockAPI.EXPECT().LunCreate(ctx, gomock.Any()).Times(1).Return(nil)
	mockAPI.EXPECT().LunGetByName(ctx, gomock.Any()).Times(2).Return(&api.Lun{Size: "1073741824"}, nil)
	mockAPI.EXPECT().LunSetAttribute(ctx, gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(),
		gomock.Any(), gomock.Any(), gomock.Any()).Times(1).Return(nil)

	result := d.Create(ctx, volConfig, pool1, volAttrs)

	assert.NoError(t, result)
	assert.Equal(t, "none", volConfig.SpaceReserve)
	assert.Equal(t, "fake-snap-policy", volConfig.SnapshotPolicy)
	assert.Equal(t, "10", volConfig.SnapshotReserve)
	assert.Equal(t, "0755", volConfig.UnixPermissions)
	assert.Equal(t, "fake-export-policy", volConfig.ExportPolicy)
	assert.Equal(t, "mixed", volConfig.SecurityStyle)
	assert.Equal(t, "false", volConfig.Encryption)
	assert.Equal(t, "fake-qos-policy", volConfig.QosPolicy)
	assert.Equal(t, "", volConfig.AdaptiveQosPolicy)
	assert.Equal(t, "false", volConfig.LUKSEncryption)
	assert.Equal(t, "xfs", volConfig.FileSystem)
	assert.Equal(t, "-b 4096", volConfig.FormatOptions)

	// The flexvol pool is randomized, so we can only check the prefix and suffix of the internalID
	assert.True(t, strings.HasPrefix(volConfig.InternalID, "/svm/SVM1/flexvol/"))
	assert.True(t, strings.HasSuffix(volConfig.InternalID, "/lun/pvc_12345678_1234_1234_1234_123456789abc"))
}

func TestOntapSANEconomyInitializeStoragePools_NameTemplatesAndLabels(t *testing.T) {
	ctx := context.Background()

	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)
	mockAPI.EXPECT().IsREST().AnyTimes().Return(false)
	mockAPI.EXPECT().SupportsFeature(gomock.Any(), api.BalancedPlacement).AnyTimes().Return(false)

	d := newTestOntapSanEcoDriver(t, ONTAPTEST_LOCALHOST, "0", ONTAPTEST_VSERVER_AGGR_NAME, true, nil, mockAPI)
	d.API = mockAPI
	d.ips = []string{"127.0.0.1"}

	defer mockCtrl.Finish()
	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)

	d.Config.Storage = []drivers.OntapStorageDriverPool{
		{
			Region: "us_east_1",
			Zone:   "us_east_1a",
			SupportedTopologies: []map[string]string{
				{
					"topology.kubernetes.io/region": "us_east_1",
					"topology.kubernetes.io/zone":   "us_east_1a",
				},
			},
			Labels: map[string]string{"lable": `{{.volume.Name}}`},
			OntapStorageDriverConfigDefaults: drivers.OntapStorageDriverConfigDefaults{
				CommonStorageDriverConfigDefaults: drivers.CommonStorageDriverConfigDefaults{
					NameTemplate: `{{.volume.Name}}`,
				},
			},
		},
	}

	d.telemetry.TridentVersion = tridentconfig.OrchestratorVersion.String()
	d.telemetry.TridentBackendUUID = BackendUUID

	poolAttributes := map[string]sa.Offer{
		sa.BackendType:      sa.NewStringOffer(d.Name()),
		sa.Snapshots:        sa.NewBoolOffer(true),
		sa.Clones:           sa.NewBoolOffer(true),
		sa.Encryption:       sa.NewBoolOffer(true),
		sa.ProvisioningType: sa.NewStringOffer("thick", "thin"),
	}

	// mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)
	mockAPI.EXPECT().GetSVMAggregateNames(gomock.Any()).AnyTimes().Return([]string{ONTAPTEST_VSERVER_AGGR_NAME}, nil)
	mockAPI.EXPECT().GetSVMAggregateAttributes(gomock.Any()).AnyTimes().Return(
		map[string]string{ONTAPTEST_VSERVER_AGGR_NAME: "vmdisk"}, nil,
	)

	volume := storage.VolumeConfig{Name: "newVolume", Namespace: "testNamespace", StorageClass: "testSC"}
	templateData := make(map[string]interface{})
	templateData["volume"] = volume

	cases := []struct {
		name                        string
		physicalPoolLabels          map[string]string
		virtualPoolLabels           map[string]string
		physicalNameTemplate        string
		virtualNameTemplate         string
		physicalExpected            string
		virtualExpected             string
		volumeNamePhysicalExpected  string
		volumeNameVirtualExpected   string
		backendName                 string
		physicalErrorMessage        string
		virtualErrorMessage         string
		physicalVolNameErrorMessage string
		virtualVolNameErrorMessage  string
	}{
		{
			"no name templates and labels",
			nil,
			nil,
			"",
			"",
			"",
			"",
			"test_newVolume",
			"test_newVolume",
			"san-eco-backend",
			"Label is not empty",
			"Label is not empty",
			"",
			"",
		}, // no name templates and labels
		{
			"base name templates and label only",
			map[string]string{"base-key": `{{.volume.Name}}_{{.volume.Namespace}}`},
			nil,
			`{{.volume.Name}}_{{.volume.Namespace}}`,
			"",
			`{"provisioning":{"base-key":"newVolume_testNamespace"}}`,
			`{"provisioning":{"base-key":"newVolume_testNamespace"}}`,
			"newVolume_testNamespace",
			"newVolume_testNamespace",
			"san-eco-backend",
			"Base label is not set correctly",
			"Base label is not set correctly",
			"volume name is not set correctly",
			"volume name is not derived correctly",
		}, // base name templates and label only
		{
			"virtual name templates and label only",
			nil,
			map[string]string{"virtual-key": `{{.volume.Name}}_{{.volume.StorageClass}}`},
			"",
			`{{.volume.Name}}_{{.volume.StorageClass}}`,
			"",
			`{"provisioning":{"virtual-key":"newVolume_testSC"}}`,
			"test_newVolume",
			"newVolume_testSC",
			"san-eco-backend",
			"Base label is not empty",
			"Virtual pool label is not set correctly",
			"volume name is not set correctly",
			"volume name is not set correctly",
		}, // virtual name templates and label only
		{
			"base and virtual labels",
			map[string]string{"base-key": `{{.volume.Name}}_{{.volume.Namespace}}`},
			map[string]string{"virtual-key": `{{.volume.Name}}_{{.volume.StorageClass}}`},
			`{{.volume.Name}}_{{.volume.Namespace}}`,
			`{{.volume.Name}}_{{.volume.StorageClass}}`,
			`{"provisioning":{"base-key":"newVolume_testNamespace"}}`,
			`{"provisioning":{"base-key":"newVolume_testNamespace","virtual-key":"newVolume_testSC"}}`,
			"newVolume_testNamespace",
			"newVolume_testSC",
			"san-eco-backend",
			"Base label is not set correctly",
			"Virtual pool label is not set correctly",
			"volume name is not set correctly",
			"volume name is not set correctly",
		}, // base and virtual labels
	}

	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			d.Config.Labels = test.physicalPoolLabels
			d.Config.NameTemplate = test.physicalNameTemplate
			d.Config.Storage[0].Labels = test.virtualPoolLabels
			d.Config.Storage[0].NameTemplate = test.virtualNameTemplate
			managedPool, physicalPools, virtualPools, err := InitializeStoragePoolsCommon(ctx, d, poolAttributes,
				test.backendName)
			assert.NoError(t, err, "Error is not nil")

			label, err := managedPool.GetTemplatizedLabelsJSON(ctx, "provisioning", 1023, templateData)
			assert.NoError(t, err, "Error is not nil")
			assert.Equal(t, test.physicalExpected, label, test.physicalErrorMessage)

			physicalPool := physicalPools["data"]
			label, err = physicalPool.GetTemplatizedLabelsJSON(ctx, "provisioning", 1023, templateData)
			assert.NoError(t, err, "Error is not nil")
			assert.Equal(t, test.physicalExpected, label, test.physicalErrorMessage)

			d.CreatePrepare(ctx, &volume, physicalPool)
			assert.Equal(t, volume.InternalName, test.volumeNamePhysicalExpected, test.physicalVolNameErrorMessage)

			virtualPool := virtualPools["san-eco-backend_pool_0"]
			label, err = virtualPool.GetTemplatizedLabelsJSON(ctx, "provisioning", 1023, templateData)
			assert.NoError(t, err, "Error is not nil")
			assert.Equal(t, test.virtualExpected, label, test.virtualErrorMessage)

			d.CreatePrepare(ctx, &volume, virtualPool)
			assert.Equal(t, volume.InternalName, test.volumeNameVirtualExpected, test.virtualVolNameErrorMessage)
		})
	}
}

func TestOntapSanEconomyVolumeCreate_LUNExists(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	pool1 := storage.NewStoragePool(nil, "pool1")
	pool1.InternalAttributes()[TieringPolicy] = "none"
	d.physicalPools = map[string]storage.Pool{"pool1": pool1}
	volConfig := &storage.VolumeConfig{
		Size:         "1g",
		Encryption:   "false",
		FileSystem:   "xfs",
		InternalName: "lun_storagePrefix_vol1",
	}
	volAttrs := map[string]sa.Request{}
	threshold := 80
	d.Config.OntapAutosizePolicy = &drivers.OntapAutosizeConfig{
		Mode:                 api.VolumeAutosizeModeGrow,
		GrowThresholdPercent: &threshold,
		MaximumSize:          "50%",
	}
	luns := []api.Lun{
		{Size: "1073741824", Name: "lun_storagePrefix_vol1", VolumeName: "volumeName"},
	}

	tests := []struct {
		message   string
		lunExists bool
	}{
		{"error fetching info", false},
		{"lun already exists", true},
	}
	for _, test := range tests {
		t.Run(test.message, func(t *testing.T) {
			if test.lunExists {
				mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(luns, nil)
			} else {
				mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(nil, errors.New(test.message))
			}

			result := d.Create(ctx, volConfig, pool1, volAttrs)

			if test.lunExists {
				assert.Equal(t, "/svm/SVM1/flexvol/volumeName/lun/lun_storagePrefix_vol1", volConfig.InternalID)
				assert.Equal(t, api.VolumeAutosizeModeGrow, volConfig.OntapAutosizeMode)
				assert.Equal(t, strconv.Itoa(threshold), volConfig.OntapAutosizeGrowThresholdPercent)
				assert.Equal(t, "50%", volConfig.OntapAutosizeMaximumSize)
			} else {
				assert.Equal(t, "", volConfig.InternalID)
			}
			assert.Error(t, result)
		})
	}
}

func TestOntapSanEconomyVolumeCreate_NoPhysicalPool(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	pool1 := storage.NewStoragePool(nil, "pool1")
	pool1.InternalAttributes()[TieringPolicy] = "none"
	d.virtualPools = map[string]storage.Pool{}
	volConfig := &storage.VolumeConfig{
		Size:       "1g",
		Encryption: "false",
		FileSystem: "xfs",
	}
	volAttrs := map[string]sa.Request{}

	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(api.Luns{}, nil)

	result := d.Create(ctx, volConfig, pool1, volAttrs)

	assert.Error(t, result)
}

func TestOntapSanEconomyVolumeCreate_InvalidSize(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	pool1 := storage.NewStoragePool(nil, "pool1")
	pool1.InternalAttributes()[TieringPolicy] = "none"
	d.physicalPools = map[string]storage.Pool{"pool1": pool1}
	volAttrs := map[string]sa.Request{}

	tests := []struct {
		volumeSize string
	}{
		{"invalid"},
		{"-1002947563b"},
	}
	for _, test := range tests {
		t.Run(test.volumeSize, func(t *testing.T) {
			volConfig := &storage.VolumeConfig{
				Size:       test.volumeSize,
				Encryption: "false",
				FileSystem: "xfs",
			}

			mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(api.Luns{}, nil)

			result := d.Create(ctx, volConfig, pool1, volAttrs)

			assert.Error(t, result)
		})
	}
}

func TestOntapSanEconomyVolumeCreate_OverSizeLimit(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	pool1 := storage.NewStoragePool(nil, "pool1")
	pool1.InternalAttributes()[TieringPolicy] = "none"
	d.physicalPools = map[string]storage.Pool{"pool1": pool1}
	volAttrs := map[string]sa.Request{}

	tests := []struct {
		limitVolumeSize string
	}{
		{"invalid"},
		{"1GiB"},
	}
	for _, test := range tests {
		t.Run(test.limitVolumeSize, func(t *testing.T) {
			volConfig := &storage.VolumeConfig{
				Size:       "2GiB",
				Encryption: "false",
				FileSystem: "xfs",
			}
			d.Config.LimitVolumeSize = test.limitVolumeSize

			mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(api.Luns{}, nil)

			result := d.Create(ctx, volConfig, pool1, volAttrs)

			assert.Error(t, result)
		})
	}
}

func TestOntapSanEconomyVolumeCreate_OverPoolSizeLimit_CreateNewFlexvol(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	pool1 := storage.NewStoragePool(nil, "pool1")
	pool1.SetInternalAttributes(map[string]string{
		SpaceReserve:      "none",
		SnapshotPolicy:    "fake-snap-policy",
		SnapshotReserve:   "10",
		UnixPermissions:   "0755",
		ExportPolicy:      "fake-export-policy",
		SecurityStyle:     "mixed",
		Encryption:        "false",
		TieringPolicy:     "none",
		QosPolicy:         "fake-qos-policy",
		AdaptiveQosPolicy: "",
		LUKSEncryption:    "false",
	})
	d.physicalPools = map[string]storage.Pool{"pool1": pool1}
	existingLUN := api.Lun{Size: "1073741824"}
	existingFlexvol := &api.Volume{
		Size: "1g",
		Name: "flexvol1",
	}
	newFlexvol := &api.Volume{
		Size: "1g",
		Name: "flexvol2",
	}
	volConfig := &storage.VolumeConfig{
		Size:       "2g",
		Encryption: "false",
		FileSystem: "xfs",
	}

	volAttrs := map[string]sa.Request{}
	d.Config.LimitVolumePoolSize = "2g"

	// New concurrency implementation flow:
	// 1. First, LUNExists() is called to check if volume already exists - calls LunList (returns empty)
	// 2. findFlexvolForLUN is called twice (initial + double-check after acquiring flexvolCreationMux)
	//    Each call: VolumeListByAttrs, then for each volume: VolumeInfo + LunList (for size check)
	// 3. After creating new FlexVol, resizeFlexvol also calls VolumeInfo + LunList
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(1).Return([]api.Lun{}, nil) // LUNExists check
	mockAPI.EXPECT().VolumeListByAttrs(ctx, gomock.Any()).Times(2).Return([]*api.Volume{existingFlexvol}, nil)
	mockAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Times(2).Return(existingFlexvol, nil)
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(2).Return([]api.Lun{existingLUN}, nil)
	mockAPI.EXPECT().VolumeCreate(ctx, gomock.Any()).Times(1).Return("", nil)
	mockAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Times(1).Return(newFlexvol, nil)
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(1).Return([]api.Lun{}, nil) // resizeFlexvol on new FlexVol
	mockAPI.EXPECT().VolumeSetSize(ctx, gomock.Any(), gomock.Any()).Times(1).Return(nil)
	mockAPI.EXPECT().LunCreate(ctx, gomock.Any()).Times(1).Return(nil)
	mockAPI.EXPECT().LunGetByName(ctx, gomock.Any()).Times(2).Return(&api.Lun{Size: "1073741824"}, nil)
	mockAPI.EXPECT().LunSetAttribute(ctx, gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(),
		gomock.Any(), gomock.Any(), gomock.Any()).Times(1).Return(nil)

	result := d.Create(ctx, volConfig, pool1, volAttrs)

	assert.NoError(t, result)
	assert.Equal(t, "none", volConfig.SpaceReserve)
	assert.Equal(t, "fake-snap-policy", volConfig.SnapshotPolicy)
	assert.Equal(t, "10", volConfig.SnapshotReserve)
	assert.Equal(t, "0755", volConfig.UnixPermissions)
	assert.Equal(t, "fake-export-policy", volConfig.ExportPolicy)
	assert.Equal(t, "mixed", volConfig.SecurityStyle)
	assert.Equal(t, "false", volConfig.Encryption)
	assert.Equal(t, "fake-qos-policy", volConfig.QosPolicy)
	assert.Equal(t, "", volConfig.AdaptiveQosPolicy)
	assert.Equal(t, "false", volConfig.LUKSEncryption)
	assert.Equal(t, "xfs", volConfig.FileSystem)
}

func TestOntapSanEconomyVolumeCreate_NotOverPoolSizeLimit_UseExistingFlexvol(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	d.helper = NewTestLUNHelper("storagePrefix_", tridentconfig.ContextCSI)
	pool1 := storage.NewStoragePool(nil, "pool1")
	pool1.SetInternalAttributes(map[string]string{
		SpaceReserve:      "none",
		SnapshotPolicy:    "fake-snap-policy",
		SnapshotReserve:   "10",
		UnixPermissions:   "0755",
		ExportPolicy:      "fake-export-policy",
		SecurityStyle:     "mixed",
		Encryption:        "false",
		TieringPolicy:     "none",
		QosPolicy:         "fake-qos-policy",
		AdaptiveQosPolicy: "",
		LUKSEncryption:    "false",
	})
	d.physicalPools = map[string]storage.Pool{"pool1": pool1}
	d.lunsPerFlexvol = 100
	existingFlexvol := &api.Volume{
		Size: "1g",
		Name: "flexvol1",
	}
	volConfig := &storage.VolumeConfig{
		Size:       "2g",
		Encryption: "false",
		FileSystem: "xfs",
	}

	volAttrs := map[string]sa.Request{}
	d.Config.LimitVolumePoolSize = "5g"

	mockAPI.EXPECT().LunList(ctx, gomock.Any()).AnyTimes().Return([]api.Lun{}, nil)
	mockAPI.EXPECT().VolumeListByAttrs(ctx, gomock.Any()).Times(1).Return([]*api.Volume{existingFlexvol}, nil)
	mockAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).AnyTimes().Return(existingFlexvol, nil)
	mockAPI.EXPECT().VolumeSetSize(ctx, gomock.Any(), gomock.Any()).Times(1).Return(nil)
	mockAPI.EXPECT().LunCreate(ctx, gomock.Any()).Times(1).Return(nil)
	mockAPI.EXPECT().LunGetByName(ctx, gomock.Any()).Times(2).Return(&api.Lun{Size: "1073741824"}, nil)
	mockAPI.EXPECT().LunSetAttribute(ctx, gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(),
		gomock.Any(), gomock.Any(), gomock.Any()).Times(1).Return(nil)

	result := d.Create(ctx, volConfig, pool1, volAttrs)

	assert.NoError(t, result)
	assert.Equal(t, "none", volConfig.SpaceReserve)
	assert.Equal(t, "fake-snap-policy", volConfig.SnapshotPolicy)
	assert.Equal(t, "10", volConfig.SnapshotReserve)
	assert.Equal(t, "0755", volConfig.UnixPermissions)
	assert.Equal(t, "fake-export-policy", volConfig.ExportPolicy)
	assert.Equal(t, "mixed", volConfig.SecurityStyle)
	assert.Equal(t, "false", volConfig.Encryption)
	assert.Equal(t, "fake-qos-policy", volConfig.QosPolicy)
	assert.Equal(t, "", volConfig.AdaptiveQosPolicy)
	assert.Equal(t, "false", volConfig.LUKSEncryption)
	assert.Equal(t, "xfs", volConfig.FileSystem)
}

func TestOntapSanEconomyVolumeCreate_LUNNameLimitExceeding(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	pool1 := storage.NewStoragePool(nil, "pool1")
	pool1.InternalAttributes()[TieringPolicy] = "none"
	d.physicalPools = map[string]storage.Pool{"pool1": pool1}
	volConfig := &storage.VolumeConfig{
		Size:       "1g",
		Encryption: "false",
		FileSystem: "xfs",
		InternalName: "thisIsATestLabelWhoseLengthShouldExceed1023Characters_AddingSomeRandomCharacters_" +
			"V88bESTQlRIWRSS40sx9ND8P9yPf0LV8jPofiqtTp2iIXgotGh83zZ1HEeFlMGxZlIcOiPdoi07cJ" +
			"bQBuHvTRNX6pHRKUXaIrjEpygM4SpaqHYdZ8O1k2meeugg7eXu4dPhqetI3Sip3W4v9QuFkh1YBaI" +
			"9sHE9w5eRxpmTv0POpCB5xAqzmN6XCkxuXKc4yfNS9PRwcTSpvkA3PcKCF3TD1TJU3NYzcChsFQgm" +
			"bAsR32cbJRdsOwx6BkHNfRCji0xSnBFUFUu1sGHfYCmzzd3OmChADIP6RwRtpnqNzvt0CU6uumBnl",
	}
	volAttrs := map[string]sa.Request{}

	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(api.Luns{}, nil)

	result := d.Create(ctx, volConfig, pool1, volAttrs)

	assert.ErrorContains(t, result, "name exceeds the limit of 254 characters")
}

func TestOntapSanEconomyVolumeCreate_InvalidSnapshotReserve(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	pool1 := storage.NewStoragePool(nil, "pool1")
	pool1.SetInternalAttributes(map[string]string{
		"tieringPolicy": "none",
		SnapshotReserve: "invalid-value",
	})
	d.physicalPools = map[string]storage.Pool{"pool1": pool1}
	volConfig := &storage.VolumeConfig{
		Size:       "1g",
		Encryption: "false",
		FileSystem: "xfs",
	}
	volAttrs := map[string]sa.Request{}

	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(api.Luns{}, nil)

	result := d.Create(ctx, volConfig, pool1, volAttrs)

	assert.Error(t, result)
}

func TestOntapSanEconomyVolumeCreate_InvalidEncryptionValue(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	pool1 := storage.NewStoragePool(nil, "pool1")
	pool1.InternalAttributes()[TieringPolicy] = "none"
	d.physicalPools = map[string]storage.Pool{"pool1": pool1}
	volConfig := &storage.VolumeConfig{
		Size:       "1g",
		Encryption: "invalid-value", // invalid bool value
		FileSystem: "xfs",
	}
	volAttrs := map[string]sa.Request{}

	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(api.Luns{}, nil)

	result := d.Create(ctx, volConfig, pool1, volAttrs)

	assert.Error(t, result)
}

func TestOntapSanEconomyVolumeCreate_InvalidFilesystem(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	pool1 := storage.NewStoragePool(nil, "pool1")
	pool1.InternalAttributes()[TieringPolicy] = "none"
	d.physicalPools = map[string]storage.Pool{"pool1": pool1}
	volConfig := &storage.VolumeConfig{
		Size:       "1g",
		Encryption: "false",
		FileSystem: "nfs",
	}
	volAttrs := map[string]sa.Request{}

	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(api.Luns{}, nil)

	result := d.Create(ctx, volConfig, pool1, volAttrs)

	assert.Error(t, result)
}

func TestOntapSanEconomyVolumeCreate_BothQosPolicies(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	pool1 := storage.NewStoragePool(nil, "pool1")
	pool1.SetInternalAttributes(map[string]string{
		TieringPolicy:     "",
		QosPolicy:         "fake",
		AdaptiveQosPolicy: "fake",
	})
	d.physicalPools = map[string]storage.Pool{"pool1": pool1}
	volConfig := &storage.VolumeConfig{
		Size:       "1g",
		Encryption: "false",
		FileSystem: "xfs",
	}
	volAttrs := map[string]sa.Request{}

	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(api.Luns{}, nil)
	mockAPI.EXPECT().TieringPolicyValue(ctx).Return("none")

	result := d.Create(ctx, volConfig, pool1, volAttrs)

	assert.Error(t, result)
}

func TestOntapSanEconomyVolumeCreate_NoAggregates(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	d.Config.LimitAggregateUsage = "invalid"
	pool1 := storage.NewStoragePool(nil, "")
	pool1.InternalAttributes()[TieringPolicy] = "none"
	d.physicalPools = map[string]storage.Pool{"": pool1}
	volConfig := &storage.VolumeConfig{
		Size:       "1g",
		Encryption: "false",
		FileSystem: "xfs",
	}
	volAttrs := map[string]sa.Request{}

	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(api.Luns{}, nil)

	result := d.Create(ctx, volConfig, pool1, volAttrs)

	assert.Error(t, result)
}

func TestOntapSanEconomyVolumeCreate_PhysicalPoolFailureTriesOnlyThatAggregate(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	poolAttrs := map[string]string{
		TieringPolicy: "none",
		Encryption:    "false",
	}
	aggr1 := storage.NewStoragePool(nil, "aggr1")
	aggr1.SetInternalAttributes(poolAttrs)
	aggr2 := storage.NewStoragePool(nil, "aggr2")
	aggr2.SetInternalAttributes(poolAttrs)
	d.physicalPools = map[string]storage.Pool{"aggr1": aggr1, "aggr2": aggr2}
	d.virtualPools = map[string]storage.Pool{}
	volConfig := &storage.VolumeConfig{
		Size:         "1g",
		Encryption:   "false",
		FileSystem:   "xfs",
		InternalName: "vol1",
	}

	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(api.Luns{}, nil)
	mockAPI.EXPECT().VolumeListByAttrs(ctx, gomock.Any()).DoAndReturn(
		func(_ context.Context, volume *api.Volume) (api.Volumes, error) {
			assert.Equal(t, []string{"aggr1"}, volume.Aggregates)
			return nil, errors.New("failed to list volumes")
		},
	)

	err := d.Create(ctx, volConfig, aggr1, map[string]sa.Request{})

	assert.Error(t, err)
	assert.False(t, drivers.IsBackendIneligibleError(err))
	var backendIneligible *drivers.BackendIneligibleError
	assert.False(t, errors.As(err, &backendIneligible))
	assert.ErrorContains(t, err, "backend cannot satisfy create request")
	assert.ErrorContains(t, err, "aggr1")
	assert.NotContains(t, err.Error(), "aggr2")
}

func TestOntapSanEconomyVolumeCreate_NoFlexvol(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	pool1 := storage.NewStoragePool(nil, "pool1")
	pool1.InternalAttributes()[TieringPolicy] = "none"
	d.physicalPools = map[string]storage.Pool{"pool1": pool1}
	volConfig := &storage.VolumeConfig{
		Size:       "1g",
		Encryption: "false",
		FileSystem: "xfs",
	}
	volAttrs := map[string]sa.Request{}

	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(api.Luns{}, nil)
	mockAPI.EXPECT().VolumeListByAttrs(ctx, gomock.Any()).Return(api.Volumes{}, errors.New("failed to list volumes"))

	result := d.Create(ctx, volConfig, pool1, volAttrs)

	assert.Error(t, result)
}

func TestOntapSanEconomyVolumeCreate_ResizeFailed(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	pool1 := storage.NewStoragePool(nil, "pool1")
	pool1.InternalAttributes()[TieringPolicy] = "none"
	d.physicalPools = map[string]storage.Pool{"pool1": pool1}
	volConfig := &storage.VolumeConfig{
		Size:       "1g",
		Encryption: "false",
		FileSystem: "xfs",
	}
	volAttrs := map[string]sa.Request{}

	tests := []struct {
		message      string
		destroyError bool
	}{
		{"nil", false},
		{"failed to delete volume", true},
	}
	for _, test := range tests {
		t.Run(test.message, func(t *testing.T) {
			// Flow with double-check locking pattern:
			// 1. LUNExists check (LunList #1)
			// 2. findFlexvolForLUN #1 - VolumeListByAttrs #1 returns empty
			// 3. findFlexvolForLUN #2 (double-check) - VolumeListByAttrs #2 returns empty
			// 4. createFlexvolForLUN - VolumeCreate
			// 5. resizeFlexvol - VolumeInfo, LunList #2, VolumeSetSize (fails)
			// 6. deleteBucketIfEmpty - LunList #3, VolumeDestroy (cleanup on error)
			mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(api.Luns{}, nil).Times(3)
			mockAPI.EXPECT().VolumeListByAttrs(ctx, gomock.Any()).Times(2).Return(api.Volumes{}, nil)
			mockAPI.EXPECT().VolumeCreate(ctx, gomock.Any()).Times(1).Return("", nil)
			mockAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Times(1).Return(&api.Volume{}, nil)
			mockAPI.EXPECT().VolumeSetSize(ctx, gomock.Any(), gomock.Any()).Return(errors.New("error resizing volume"))
			if test.destroyError {
				mockAPI.EXPECT().VolumeDestroy(ctx, gomock.Any(), true, true).Return(errors.New(test.message))
			} else {
				mockAPI.EXPECT().VolumeDestroy(ctx, gomock.Any(), true, true).Return(nil)
			}

			result := d.Create(ctx, volConfig, pool1, volAttrs)

			assert.Error(t, result)
		})
	}
}

func TestOntapSanEconomyVolumeCreate_LUNCreateFailed(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	pool1 := storage.NewStoragePool(nil, "pool1")
	pool1.InternalAttributes()[TieringPolicy] = "none"
	d.physicalPools = map[string]storage.Pool{"pool1": pool1}
	volConfig := &storage.VolumeConfig{
		Size:       "1g",
		Encryption: "false",
		FileSystem: "xfs",
	}
	volAttrs := map[string]sa.Request{}

	tests := []struct {
		message      string
		destroyError bool
	}{
		{"nil", false},
		{"failed to delete volume", true},
	}
	for _, test := range tests {
		t.Run(test.message, func(t *testing.T) {
			// Flow with double-check locking pattern:
			// 1. LUNExists check (LunList #1)
			// 2. findFlexvolForLUN #1 - VolumeListByAttrs #1 returns empty
			// 3. findFlexvolForLUN #2 (double-check) - VolumeListByAttrs #2 returns empty
			// 4. createFlexvolForLUN - VolumeCreate
			// 5. resizeFlexvol - VolumeInfo, LunList #2, VolumeSetSize
			// 6. LunCreate (fails)
			// 7. deleteBucketIfEmpty - LunList #3, VolumeDestroy (cleanup on error)
			mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(3).Return(api.Luns{}, nil)
			mockAPI.EXPECT().VolumeListByAttrs(ctx, gomock.Any()).Times(2).Return(api.Volumes{}, nil)
			mockAPI.EXPECT().VolumeCreate(ctx, gomock.Any()).Times(1).Return("", nil)
			mockAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Times(1).Return(&api.Volume{}, nil)
			mockAPI.EXPECT().VolumeSetSize(ctx, gomock.Any(), gomock.Any()).Times(1).Return(nil)
			mockAPI.EXPECT().LunCreate(ctx, gomock.Any()).Times(1).Return(errors.New("failed to create lun"))
			if test.destroyError {
				mockAPI.EXPECT().VolumeDestroy(ctx, gomock.Any(), true, true).Return(errors.New(test.message))
			} else {
				mockAPI.EXPECT().VolumeDestroy(ctx, gomock.Any(), true, true).Return(nil)
			}

			result := d.Create(ctx, volConfig, pool1, volAttrs)

			assert.Error(t, result)
		})
	}
}

func TestOntapSanEconomyVolumeCreate_LUNCreateFailed_FlexvolInUse(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	pool1 := storage.NewStoragePool(nil, "pool1")
	pool1.InternalAttributes()[TieringPolicy] = "none"
	d.physicalPools = map[string]storage.Pool{"pool1": pool1}
	volConfig := &storage.VolumeConfig{
		Size:       "1g",
		Encryption: "false",
		FileSystem: "xfs",
	}
	volAttrs := map[string]sa.Request{}
	otherLUN := api.Lun{Size: "1073741824", Name: "otherLUN"}

	// Another Trident instance places a LUN in the new FlexVol before LunCreate fails, so the cleanup must resize
	// the FlexVol instead of destroying it. VolumeDestroy is not expected.
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(2).Return(api.Luns{}, nil)
	mockAPI.EXPECT().VolumeListByAttrs(ctx, gomock.Any()).Times(2).Return(api.Volumes{}, nil)
	mockAPI.EXPECT().VolumeCreate(ctx, gomock.Any()).Times(1).Return("", nil)
	mockAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Times(2).Return(&api.Volume{}, nil)
	mockAPI.EXPECT().VolumeSetSize(ctx, gomock.Any(), gomock.Any()).Times(2).Return(nil)
	mockAPI.EXPECT().LunCreate(ctx, gomock.Any()).Times(1).Return(errors.New("failed to create lun"))
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(1).Return(api.Luns{otherLUN}, nil)

	result := d.Create(ctx, volConfig, pool1, volAttrs)

	assert.Error(t, result)
}

// TestOntapSanEconomyVolumeCreate_LUNCreateFailed_ConcurrentCreate verifies that a create that finds a FlexVol
// another create has just made cannot place its LUN there and then lose it when the first create fails.
func TestOntapSanEconomyVolumeCreate_LUNCreateFailed_ConcurrentCreate(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	d.helper = NewTestLUNHelper("test_", tridentconfig.ContextCSI)
	d.lunsPerFlexvol = 100
	pool1 := storage.NewStoragePool(nil, "pool1")
	pool1.InternalAttributes()[TieringPolicy] = "none"
	d.physicalPools = map[string]storage.Pool{"pool1": pool1}

	var (
		mutex     sync.Mutex
		flexvols  = make(map[string]api.Luns)
		secondErr error
	)
	secondDone := make(chan struct{})

	mockAPI.EXPECT().VolumeListByAttrs(ctx, gomock.Any()).DoAndReturn(
		func(context.Context, *api.Volume) (api.Volumes, error) {
			mutex.Lock()
			defer mutex.Unlock()
			volumes := api.Volumes{}
			for name := range flexvols {
				volumes = append(volumes, &api.Volume{Name: name})
			}
			return volumes, nil
		}).AnyTimes()
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).DoAndReturn(
		func(_ context.Context, pattern string) (api.Luns, error) {
			mutex.Lock()
			defer mutex.Unlock()
			return flexvols[strings.Split(pattern, "/")[2]], nil
		}).AnyTimes()
	mockAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).DoAndReturn(
		func(_ context.Context, name string) (*api.Volume, error) {
			mutex.Lock()
			defer mutex.Unlock()
			if _, ok := flexvols[name]; !ok {
				return nil, errors.New("volume not found")
			}
			return &api.Volume{Name: name}, nil
		}).AnyTimes()
	mockAPI.EXPECT().VolumeSetSize(ctx, gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, name, _ string) error {
			mutex.Lock()
			defer mutex.Unlock()
			if _, ok := flexvols[name]; !ok {
				return errors.New("volume not found")
			}
			return nil
		}).AnyTimes()
	mockAPI.EXPECT().VolumeCreate(ctx, gomock.Any()).DoAndReturn(
		func(_ context.Context, volume api.Volume) (string, error) {
			mutex.Lock()
			flexvols[volume.Name] = api.Luns{}
			mutex.Unlock()

			// Start the second create while the first one is still busy, and give it time to use the new FlexVol
			go func() {
				defer close(secondDone)
				volConfig := &storage.VolumeConfig{InternalName: "test_second", Size: "1g", FileSystem: "xfs"}
				secondErr = d.Create(ctx, volConfig, pool1, map[string]sa.Request{})
			}()
			select {
			case <-secondDone:
			case <-time.After(100 * time.Millisecond):
			}
			return "", nil
		}).Times(1)
	mockAPI.EXPECT().LunCreate(ctx, gomock.Any()).DoAndReturn(
		func(_ context.Context, lun api.Lun) error {
			if strings.HasSuffix(lun.Name, "test_first") {
				return errors.New("failed to create lun")
			}
			mutex.Lock()
			defer mutex.Unlock()
			flexvol := strings.Split(lun.Name, "/")[2]
			if _, ok := flexvols[flexvol]; !ok {
				return errors.New("volume not found")
			}
			flexvols[flexvol] = append(flexvols[flexvol], lun)
			return nil
		}).AnyTimes()
	mockAPI.EXPECT().LunGetByName(ctx, gomock.Any()).Return(&api.Lun{Size: "1073741824"}, nil).AnyTimes()
	mockAPI.EXPECT().LunSetAttribute(ctx, gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(),
		gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	mockAPI.EXPECT().VolumeDestroy(ctx, gomock.Any(), true, true).DoAndReturn(
		func(_ context.Context, name string, _, _ bool) error {
			mutex.Lock()
			defer mutex.Unlock()
			assert.Empty(t, flexvols[name], "destroyed a FlexVol that holds LUNs")
			delete(flexvols, name)
			return nil
		}).Times(1)

	volConfig := &storage.VolumeConfig{InternalName: "test_first", Size: "1g", FileSystem: "xfs"}
	result := d.Create(ctx, volConfig, pool1, map[string]sa.Request{})
	<-secondDone

	assert.Error(t, result)
	// The second create waited for a FlexVol that is gone, so it fails and the orchestrator retries it
	assert.Error(t, secondErr)
	assert.Empty(t, flexvols)
}

func TestOntapSanEconomyVolumeCreate_TooManyLUNs(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	pool1 := storage.NewStoragePool(nil, "pool1")
	pool1.InternalAttributes()[TieringPolicy] = "none"
	d.physicalPools = map[string]storage.Pool{"pool1": pool1}
	volConfig := &storage.VolumeConfig{
		Size:       "1g",
		Encryption: "false",
		FileSystem: "xfs",
	}
	volAttrs := map[string]sa.Request{}

	// Flow with TooManyLunsError retry and double-check locking:
	// 1. LUNExists check (LunList #1)
	// 2. findFlexvolForLUN #1 + #2 (double-check) - VolumeListByAttrs #1, #2 returns empty
	// 3. createFlexvolForLUN - VolumeCreate #1
	// 4. resizeFlexvol - VolumeInfo #1, LunList #2, VolumeSetSize #1
	// 5. LunCreate #1 fails with TooManyLunsError
	// 6. Retry: findFlexvolForLUN #3 + #4 (double-check) - VolumeListByAttrs #3, #4 returns empty
	// 7. createFlexvolForLUN - VolumeCreate #2
	// 8. resizeFlexvol - VolumeInfo #2, LunList #3, VolumeSetSize #2
	// 9. LunCreate #2 succeeds
	// 10. LunGetByName, LunSetAttribute
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(3).Return(api.Luns{}, nil)
	mockAPI.EXPECT().VolumeListByAttrs(ctx, gomock.Any()).Times(4).Return(api.Volumes{}, nil)
	mockAPI.EXPECT().VolumeCreate(ctx, gomock.Any()).Times(2).Return("", nil)
	mockAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Times(2).Return(&api.Volume{}, nil)
	mockAPI.EXPECT().VolumeSetSize(ctx, gomock.Any(), gomock.Any()).Times(2).Return(nil)
	mockAPI.EXPECT().LunCreate(ctx, gomock.Any()).Times(1).Return(api.TooManyLunsError("too many luns"))
	mockAPI.EXPECT().LunCreate(ctx, gomock.Any()).Times(1).Return(nil)
	mockAPI.EXPECT().LunGetByName(ctx, gomock.Any()).Times(2).Return(&api.Lun{Size: "1073741824"}, nil)
	mockAPI.EXPECT().LunSetAttribute(ctx, gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(),
		gomock.Any(), gomock.Any(), gomock.Any()).Times(1).Return(nil)

	result := d.Create(ctx, volConfig, pool1, volAttrs)

	assert.NoError(t, result)
}

func TestOntapSanEconomyVolumeCreate_GetLUNFailed(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	pool1 := storage.NewStoragePool(nil, "pool1")
	pool1.InternalAttributes()[TieringPolicy] = "none"
	d.physicalPools = map[string]storage.Pool{"pool1": pool1}
	volConfig := &storage.VolumeConfig{
		Size:       "1g",
		Encryption: "false",
		FileSystem: "xfs",
	}
	volAttrs := map[string]sa.Request{}

	// Double-check locking pattern: VolumeListByAttrs called twice when no FlexVol found
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(3).Return(api.Luns{}, nil)
	mockAPI.EXPECT().VolumeListByAttrs(ctx, gomock.Any()).Times(2).Return(api.Volumes{}, nil)
	mockAPI.EXPECT().VolumeCreate(ctx, gomock.Any()).Times(1).Return("", nil)
	mockAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Times(1).Return(&api.Volume{}, nil)
	mockAPI.EXPECT().VolumeSetSize(ctx, gomock.Any(), gomock.Any()).Times(1).Return(nil)
	mockAPI.EXPECT().LunCreate(ctx, gomock.Any()).Times(1).Return(nil)
	mockAPI.EXPECT().LunGetByName(ctx, gomock.Any()).Times(1).Return(nil, errors.New("failed to fetch lun"))
	mockAPI.EXPECT().LunDestroy(ctx, gomock.Any(), false).Return(nil)
	mockAPI.EXPECT().VolumeDestroy(ctx, gomock.Any(), true, true).Return(nil)

	result := d.Create(ctx, volConfig, pool1, volAttrs)

	assert.Error(t, result)
}

func TestOntapSanEconomyVolumeCreate_LUNSetAttributeFailed(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	pool1 := storage.NewStoragePool(nil, "pool1")
	pool1.InternalAttributes()[TieringPolicy] = "none"
	d.physicalPools = map[string]storage.Pool{"pool1": pool1}
	volConfig := &storage.VolumeConfig{
		Size:       "1g",
		Encryption: "false",
		FileSystem: "xfs",
	}
	volAttrs := map[string]sa.Request{}

	tests := []struct {
		message   string
		errorType string
	}{
		{"nil", "None"},
		{"failed to delete volume", "Volume"},
		{"failed to delete lun", "Lun"},
	}
	for _, test := range tests {
		t.Run(test.message, func(t *testing.T) {
			// Double-check locking pattern: VolumeListByAttrs called twice when no FlexVol found
			mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(3).Return(api.Luns{}, nil)
			mockAPI.EXPECT().VolumeListByAttrs(ctx, gomock.Any()).Times(2).Return(api.Volumes{}, nil)
			mockAPI.EXPECT().VolumeCreate(ctx, gomock.Any()).Times(1).Return("", nil)
			mockAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Times(1).Return(&api.Volume{}, nil)
			mockAPI.EXPECT().VolumeSetSize(ctx, gomock.Any(), gomock.Any()).Times(1).Return(nil)
			mockAPI.EXPECT().LunCreate(ctx, gomock.Any()).Times(1).Return(nil)
			mockAPI.EXPECT().LunGetByName(ctx, gomock.Any()).Times(2).Return(&api.Lun{Size: "1073741824"}, nil)
			mockAPI.EXPECT().LunSetAttribute(ctx, gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(),
				gomock.Any(), gomock.Any(), gomock.Any()).Times(1).Return(errors.New("failed to set attribute"))

			switch test.errorType {
			case "Lun":
				mockAPI.EXPECT().LunDestroy(ctx, gomock.Any(), false).Return(errors.New(test.message))
				mockAPI.EXPECT().VolumeDestroy(ctx, gomock.Any(), true, true).Return(nil)
			case "Volume":
				mockAPI.EXPECT().LunDestroy(ctx, gomock.Any(), false).Return(nil)
				mockAPI.EXPECT().VolumeDestroy(ctx, gomock.Any(), true, true).Return(errors.New(test.message))
			default:
				mockAPI.EXPECT().LunDestroy(ctx, gomock.Any(), false).Return(nil)
				mockAPI.EXPECT().VolumeDestroy(ctx, gomock.Any(), true, true).Return(nil)
			}

			result := d.Create(ctx, volConfig, pool1, volAttrs)

			assert.Error(t, result)
		})
	}
}

func TestOntapSanEconomyVolumeCreate_Resize(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	pool1 := storage.NewStoragePool(nil, "pool1")
	pool1.InternalAttributes()[TieringPolicy] = "none"
	d.physicalPools = map[string]storage.Pool{"pool1": pool1}
	volConfig := &storage.VolumeConfig{
		Size:       "1073741824",
		Encryption: "false",
		FileSystem: "xfs",
	}
	volAttrs := map[string]sa.Request{}
	lun := api.Lun{
		Size: "10737418240", Name: "lun_storagePrefix_vol1",
		VolumeName: "volumeName",
	}
	luns := []api.Lun{lun}

	// Double-check locking pattern: VolumeListByAttrs called twice when no FlexVol found
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(api.Luns{}, nil)
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(luns, nil).Times(2)
	mockAPI.EXPECT().VolumeListByAttrs(ctx, gomock.Any()).Times(2).Return(api.Volumes{}, nil)
	mockAPI.EXPECT().VolumeCreate(ctx, gomock.Any()).Times(1).Return("", nil)
	mockAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Times(2).Return(&api.Volume{}, nil)
	mockAPI.EXPECT().VolumeSetSize(ctx, gomock.Any(), gomock.Any()).Return(nil).Times(2)
	mockAPI.EXPECT().LunCreate(ctx, gomock.Any()).Times(1).Return(nil)
	mockAPI.EXPECT().LunGetByName(ctx, gomock.Any()).Times(2).Return(&lun, nil)
	mockAPI.EXPECT().LunSetAttribute(ctx, gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(),
		gomock.Any(), gomock.Any(), gomock.Any()).Times(1).Return(nil)
	mockAPI.EXPECT().VolumeSize(ctx, gomock.Any()).Return(uint64(1073741824), nil).Times(2)

	result := d.Create(ctx, volConfig, pool1, volAttrs)

	assert.NoError(t, result)
}

func TestOntapSanEconomyVolumeCreate_ResizeVolumeSizeFailed(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	pool1 := storage.NewStoragePool(nil, "pool1")
	pool1.InternalAttributes()[TieringPolicy] = "none"
	d.physicalPools = map[string]storage.Pool{"pool1": pool1}
	volConfig := &storage.VolumeConfig{
		Size:       "1073741824",
		Encryption: "false",
		FileSystem: "xfs",
	}
	volAttrs := map[string]sa.Request{}
	lun := api.Lun{
		Size: "10737418240", Name: "lun_storagePrefix_vol1",
		VolumeName: "volumeName",
	}
	luns := []api.Lun{lun}

	// Double-check locking pattern: VolumeListByAttrs called twice when no FlexVol found
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(api.Luns{}, nil)
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(luns, nil)
	mockAPI.EXPECT().VolumeListByAttrs(ctx, gomock.Any()).Times(2).Return(api.Volumes{}, nil)
	mockAPI.EXPECT().VolumeCreate(ctx, gomock.Any()).Times(1).Return("", nil)
	mockAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Return(&api.Volume{}, nil)
	mockAPI.EXPECT().VolumeSetSize(ctx, gomock.Any(), gomock.Any()).Return(nil)
	mockAPI.EXPECT().LunCreate(ctx, gomock.Any()).Times(1).Return(nil)
	mockAPI.EXPECT().LunGetByName(ctx, gomock.Any()).Times(2).Return(&lun, nil)
	mockAPI.EXPECT().LunSetAttribute(ctx, gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(),
		gomock.Any(), gomock.Any(), gomock.Any()).Times(1).Return(nil)
	mockAPI.EXPECT().VolumeSize(ctx, gomock.Any()).Return(uint64(1073741824), errors.New("failed to set size"))

	result := d.Create(ctx, volConfig, pool1, volAttrs)

	assert.NoError(t, result)
}

func TestOntapSanEconomyVolumeCreate_ResizeSetSizeFailed(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	pool1 := storage.NewStoragePool(nil, "pool1")
	pool1.InternalAttributes()[TieringPolicy] = "none"
	d.physicalPools = map[string]storage.Pool{"pool1": pool1}
	volConfig := &storage.VolumeConfig{
		Size:       "1073741824",
		Encryption: "false",
		FileSystem: "xfs",
	}
	volAttrs := map[string]sa.Request{}
	lun := api.Lun{
		Size: "10737418240", Name: "lun_storagePrefix_vol1",
		VolumeName: "volumeName",
	}
	luns := []api.Lun{lun}

	// Double-check locking pattern: VolumeListByAttrs called twice when no FlexVol found
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(api.Luns{}, nil)
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(luns, nil).Times(2)
	mockAPI.EXPECT().VolumeListByAttrs(ctx, gomock.Any()).Times(2).Return(api.Volumes{}, nil)
	mockAPI.EXPECT().VolumeCreate(ctx, gomock.Any()).Times(1).Return("", nil)
	mockAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Return(&api.Volume{}, nil).Times(2)
	mockAPI.EXPECT().VolumeSetSize(ctx, gomock.Any(), gomock.Any()).Return(nil)
	mockAPI.EXPECT().LunCreate(ctx, gomock.Any()).Times(1).Return(nil)
	mockAPI.EXPECT().LunGetByName(ctx, gomock.Any()).Times(2).Return(&lun, nil)
	mockAPI.EXPECT().LunSetAttribute(ctx, gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(),
		gomock.Any(), gomock.Any(), gomock.Any()).Times(1).Return(nil)
	mockAPI.EXPECT().VolumeSize(ctx, gomock.Any()).Return(uint64(1073741824), nil)
	mockAPI.EXPECT().VolumeSetSize(ctx, gomock.Any(), gomock.Any()).Return(errors.New("failed to set volume size"))

	result := d.Create(ctx, volConfig, pool1, volAttrs)

	assert.NoError(t, result)
}

func TestOntapSanEconomyVolumeCreate_ResizeVolumeSizeFailed2(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	pool1 := storage.NewStoragePool(nil, "pool1")
	pool1.InternalAttributes()[TieringPolicy] = "none"
	d.physicalPools = map[string]storage.Pool{"pool1": pool1}
	volConfig := &storage.VolumeConfig{
		Size:       "1073741824",
		Encryption: "false",
		FileSystem: "xfs",
	}
	volAttrs := map[string]sa.Request{}
	lun := api.Lun{
		Size: "10737418240", Name: "lun_storagePrefix_vol1",
		VolumeName: "volumeName",
	}
	luns := []api.Lun{lun}

	// Double-check locking pattern: VolumeListByAttrs called twice when no FlexVol found
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(api.Luns{}, nil)
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(luns, nil).Times(2)
	mockAPI.EXPECT().VolumeListByAttrs(ctx, gomock.Any()).Times(2).Return(api.Volumes{}, nil)
	mockAPI.EXPECT().VolumeCreate(ctx, gomock.Any()).Times(1).Return("", nil)
	mockAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Return(&api.Volume{}, nil).Times(2)
	mockAPI.EXPECT().VolumeSetSize(ctx, gomock.Any(), gomock.Any()).Return(nil)
	mockAPI.EXPECT().LunCreate(ctx, gomock.Any()).Times(1).Return(nil)
	mockAPI.EXPECT().LunGetByName(ctx, gomock.Any()).Times(2).Return(&lun, nil)
	mockAPI.EXPECT().LunSetAttribute(ctx, gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(),
		gomock.Any(), gomock.Any(), gomock.Any()).Times(1).Return(nil)
	mockAPI.EXPECT().VolumeSize(ctx, gomock.Any()).Return(uint64(1073741824), nil)
	mockAPI.EXPECT().VolumeSetSize(ctx, gomock.Any(), gomock.Any()).Return(nil)
	mockAPI.EXPECT().VolumeSize(ctx, gomock.Any()).Return(uint64(1073741824), errors.New("failed to get volume size"))

	result := d.Create(ctx, volConfig, pool1, volAttrs)

	assert.NoError(t, result)
}

func TestOntapSanEconomyVolumeCreate_FormatOptions(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	tempFormatOptions := strings.Join([]string{"-b 4096", "-T stride=256, stripe=16"},
		filesystem.FormatOptionsSeparator)
	pool1 := storage.NewStoragePool(nil, "pool1")
	pool1.SetInternalAttributes(map[string]string{
		SpaceReserve:      "none",
		SnapshotPolicy:    "fake-snap-policy",
		SnapshotReserve:   "10",
		UnixPermissions:   "0755",
		ExportPolicy:      "fake-export-policy",
		SecurityStyle:     "mixed",
		Encryption:        "false",
		TieringPolicy:     "none",
		QosPolicy:         "fake-qos-policy",
		AdaptiveQosPolicy: "",
		LUKSEncryption:    "false",
		FormatOptions:     tempFormatOptions,
	})
	d.physicalPools = map[string]storage.Pool{"pool1": pool1}
	volConfig := &storage.VolumeConfig{
		Size:       "1g",
		Encryption: "false",
		FileSystem: "xfs",
	}
	volAttrs := map[string]sa.Request{}
	d.Config.LimitVolumeSize = "2g"

	// Double-check locking pattern: VolumeListByAttrs called twice when no FlexVol found
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(2).Return(api.Luns{}, nil)
	mockAPI.EXPECT().VolumeListByAttrs(ctx, gomock.Any()).Times(2).Return(api.Volumes{}, nil)
	mockAPI.EXPECT().VolumeCreate(ctx, gomock.Any()).Times(1).Return("", nil)
	mockAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Times(1).Return(&api.Volume{}, nil)
	mockAPI.EXPECT().VolumeSetSize(ctx, gomock.Any(), gomock.Any()).Times(1).Return(nil)
	mockAPI.EXPECT().LunCreate(ctx, gomock.Any()).Times(1).Return(nil)
	mockAPI.EXPECT().LunGetByName(ctx, gomock.Any()).Times(2).Return(&api.Lun{Size: "1073741824"}, nil)

	// This is the assertion of this unit test,
	// checking whether the argument FormatOptions matches with what we pass in the internal attributes.
	mockAPI.EXPECT().LunSetAttribute(ctx, gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(),
		gomock.Any(), tempFormatOptions, gomock.Any()).Times(1).Return(nil)

	result := d.Create(ctx, volConfig, pool1, volAttrs)

	assert.NoError(t, result)
}

func TestOntapSanEconomyVolumeClone(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	pool1 := storage.NewStoragePool(nil, "pool1")
	pool1.InternalAttributes()[TieringPolicy] = "none"
	d.physicalPools = map[string]storage.Pool{"pool1": pool1}
	volConfig := &storage.VolumeConfig{
		CloneSourceVolumeInternal: "storagePrefix_lunName",
		Size:                      "1g",
		Encryption:                "false",
		FileSystem:                "xfs",
		Name:                      "storagePrefix-cloneName",
		InternalName:              "storagePrefix_cloneName",
	}
	sourceLun := api.Lun{
		Size:       "1073741824",
		Name:       "/vol/volumeName/storagePrefix_lunName",
		VolumeName: "volumeName",
	}

	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(1).Return(api.Luns{}, nil)
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(1).Return(api.Luns{sourceLun}, nil)
	mockAPI.EXPECT().LunGetByName(ctx, sourceLun.Name).Return(&sourceLun, nil)
	mockAPI.EXPECT().LunCloneCreate(ctx, gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Times(1).Return(nil)
	mockAPI.EXPECT().LunGetByName(ctx, gomock.Any()).Return(&api.Lun{
		Name: "/vol/volumeName/storagePrefix_cloneName", Size: "1073741824", VolumeName: "volumeName",
	}, nil).Times(1)
	mockAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Times(1).Return(&api.Volume{}, nil)
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(1).Return(api.Luns{}, nil)
	mockAPI.EXPECT().VolumeSetSize(ctx, gomock.Any(), gomock.Any()).Times(1).Return(nil)

	result := d.CreateClone(ctx, nil, volConfig, pool1)

	assert.Equal(t, "/svm/SVM1/flexvol/volumeName/lun/storagePrefix_cloneName", volConfig.InternalID)
	assert.Nil(t, result)
}

func TestOntapSanEconomyVolumeClone_getSizeFailed(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	pool1 := storage.NewStoragePool(nil, "pool1")
	pool1.InternalAttributes()[TieringPolicy] = "none"
	d.physicalPools = map[string]storage.Pool{"pool1": pool1}
	volConfig := &storage.VolumeConfig{
		CloneSourceVolumeInternal: "storagePrefix_lunName",
		Size:                      "1g",
		Encryption:                "false",
		FileSystem:                "xfs",
	}
	sourceLun := api.Lun{
		Size:       "1073741824",
		Name:       "/vol/volumeName/storagePrefix_lunName",
		VolumeName: "volumeName",
	}

	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(1).Return(api.Luns{}, nil)
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(1).Return(api.Luns{sourceLun}, nil)
	mockAPI.EXPECT().LunGetByName(ctx, sourceLun.Name).Return(nil, failed)

	result := d.CreateClone(ctx, nil, volConfig, pool1)

	assert.Error(t, result)
}

func TestOntapSanEconomyVolumeClone_OverPoolSizeLimit_CheckFailed(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	pool1 := storage.NewStoragePool(nil, "pool1")
	pool1.InternalAttributes()[TieringPolicy] = "none"
	d.physicalPools = map[string]storage.Pool{"pool1": pool1}
	volConfig := &storage.VolumeConfig{
		CloneSourceVolumeInternal: "storagePrefix_lunName",
		Size:                      "1g",
		Encryption:                "false",
		FileSystem:                "xfs",
	}
	sourceLun := api.Lun{
		Size:       "1073741824",
		Name:       "/vol/volumeName/storagePrefix_lunName",
		VolumeName: "volumeName",
	}
	d.Config.LimitVolumePoolSize = "1500MiB"

	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(1).Return(api.Luns{}, nil)
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(1).Return(api.Luns{sourceLun}, nil)
	mockAPI.EXPECT().LunGetByName(ctx, sourceLun.Name).Return(&sourceLun, nil)
	mockAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Times(1).Return(&api.Volume{Size: "1073741824"}, nil)
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(1).Return([]api.Lun{sourceLun}, nil)

	result := d.CreateClone(ctx, nil, volConfig, pool1)

	assert.Error(t, result)
	ok, _ := utilserrors.HasUnsupportedCapacityRangeError(result)
	assert.True(t, ok)
}

func TestOntapSanEconomyVolumeClone_OverPoolSizeLimit_CheckPassed(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	d.helper = NewTestLUNHelper("storagePrefix_", tridentconfig.ContextCSI)
	pool1 := storage.NewStoragePool(nil, "pool1")
	pool1.InternalAttributes()[TieringPolicy] = "none"
	d.physicalPools = map[string]storage.Pool{"pool1": pool1}
	volConfig := &storage.VolumeConfig{
		CloneSourceVolumeInternal: "storagePrefix_lunName",
		Size:                      "1g",
		Encryption:                "false",
		FileSystem:                "xfs",
	}
	sourceLun := api.Lun{
		Size:       "1073741824",
		Name:       "/vol/volumeName/storagePrefix_lunName",
		VolumeName: "volumeName",
	}
	cloneLun := api.Lun{
		Size:       "1073741824",
		Name:       "/vol/volumeName/storagePrefix_lunName2",
		VolumeName: "volumeName",
	}
	d.Config.LimitVolumePoolSize = "3g"

	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(1).Return(api.Luns{}, nil)
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(1).Return(api.Luns{sourceLun}, nil)
	mockAPI.EXPECT().LunGetByName(ctx, sourceLun.Name).Return(&sourceLun, nil)
	mockAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Times(1).Return(&api.Volume{Size: "1073741824"}, nil)
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(1).Return([]api.Lun{sourceLun}, nil)
	mockAPI.EXPECT().LunCloneCreate(ctx, gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Times(1).Return(nil)
	mockAPI.EXPECT().LunGetByName(ctx, gomock.Any()).Return(&cloneLun, nil).Times(1)
	mockAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Times(1).Return(&api.Volume{Size: "1073741824"}, nil)
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(1).Return([]api.Lun{sourceLun, cloneLun}, nil)
	mockAPI.EXPECT().VolumeSetSize(ctx, "volumeName", "2147483648").Times(1).Return(nil)

	result := d.CreateClone(ctx, nil, volConfig, pool1)

	assert.Nil(t, result)
}

func TestOntapSanEconomyVolumeClone_OverPoolSizeLimitCheck_VolumeInfoFailed(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	pool1 := storage.NewStoragePool(nil, "pool1")
	pool1.InternalAttributes()[TieringPolicy] = "none"
	d.physicalPools = map[string]storage.Pool{"pool1": pool1}
	volConfig := &storage.VolumeConfig{
		CloneSourceVolumeInternal: "storagePrefix_lunName",
		Size:                      "1g",
		Encryption:                "false",
		FileSystem:                "xfs",
	}
	sourceLun := api.Lun{
		Size:       "1073741824",
		Name:       "/vol/volumeName/storagePrefix_lunName",
		VolumeName: "volumeName",
	}
	d.Config.LimitVolumePoolSize = "1500MiB"

	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(1).Return(api.Luns{}, nil)
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(1).Return(api.Luns{sourceLun}, nil)
	mockAPI.EXPECT().LunGetByName(ctx, sourceLun.Name).Return(&sourceLun, nil)
	mockAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Times(1).Return(nil, failed)

	result := d.CreateClone(ctx, nil, volConfig, pool1)

	assert.Error(t, result)
}

func TestOntapSanEconomyVolumeClone_BothQosPolicy(t *testing.T) {
	_, d := newMockOntapSanEcoDriver(t)
	pool1 := storage.NewStoragePool(nil, "pool1")
	pool1.InternalAttributes()[TieringPolicy] = "none"
	d.physicalPools = map[string]storage.Pool{"pool1": pool1}
	volConfig := &storage.VolumeConfig{
		Size:              "1g",
		Encryption:        "false",
		FileSystem:        "xfs",
		QosPolicy:         "fake",
		AdaptiveQosPolicy: "fake",
	}

	result := d.CreateClone(ctx, volConfig, volConfig, pool1)

	assert.Error(t, result)
}

func TestOntapSanEconomyVolumeImport(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)

	volConfig := &storage.VolumeConfig{
		Size:             "1g",
		Encryption:       "false",
		FileSystem:       "xfs",
		ImportNotManaged: true,
	}
	d.flexvolNamePrefix = "test_lun_pool_"

	tests := []struct {
		name        string // Name of the test case
		volToImport string
		mocks       func(mockAPI *mockapi.MockOntapAPI)
		wantErr     assert.ErrorAssertionFunc
		testOut     string
	}{
		{
			name:        "VolumePath_error",
			volToImport: "my_LUN",
			mocks:       func(mockAPI *mockapi.MockOntapAPI) {},
			wantErr:     assert.Error,
			testOut:     "Import succeeded",
		},
		{
			name:        "VolumeInfo_Error",
			volToImport: "someRandom/my_LUN",
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeInfo(gomock.Any(), gomock.Any()).Return(nil, errors.New("import is not implemented"))
			},
			wantErr: assert.Error,
			testOut: "Import succeeded",
		},
		{
			name:        "VolumeInfo_Nil",
			volToImport: "someRandom/my_LUN",
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeInfo(gomock.Any(), gomock.Any()).Return(nil, nil)
			},
			wantErr: assert.Error,
			testOut: "Import succeeded",
		},
		{
			name:        "VolumeInfo_wrongAccessType",
			volToImport: "someRandom/my_LUN",
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeInfo(gomock.Any(), gomock.Any()).Return(&api.Volume{AccessType: "random"}, nil)
			},
			wantErr: assert.Error,
			testOut: "Import succeeded",
		},
		{
			name:        "VolumeInfo_ErroFindingLUN",
			volToImport: "someRandom/my_LUN",
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeInfo(gomock.Any(), gomock.Any()).Return(&api.Volume{AccessType: "rw"}, nil)
				mockAPI.EXPECT().LunGetByName(gomock.Any(), gomock.Any()).Return(nil, errors.New("LUN not found"))
			},
			wantErr: assert.Error,
			testOut: "Import succeeded",
		},
		{
			name:        "VolumeInfo_ExtantLUN_Nil",
			volToImport: "someRandom/my_LUN",
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeInfo(gomock.Any(), gomock.Any()).Return(&api.Volume{AccessType: "rw"}, nil)
				mockAPI.EXPECT().LunGetByName(gomock.Any(), gomock.Any()).Return(nil, nil)
			},
			wantErr: assert.Error,
			testOut: "Import succeeded",
		},
		{
			name:        "VolumeInfo_dummyLUN_offline",
			volToImport: "someRandom/my_LUN",
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeInfo(gomock.Any(), gomock.Any()).Return(&api.Volume{AccessType: "rw"}, nil)
				mockAPI.EXPECT().LunGetByName(gomock.Any(), gomock.Any()).Return(&api.Lun{State: "offline"}, nil)
			},
			wantErr: assert.Error,
			testOut: "Import succeeded",
		},
		{
			name:        "VolumeInfo_unmanagedImport_wrongnaming",
			volToImport: "someRandom/my_LUN",
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeInfo(gomock.Any(), gomock.Any()).Return(&api.Volume{AccessType: "rw"}, nil)
				mockAPI.EXPECT().LunGetByName(gomock.Any(), gomock.Any()).
					Return(&api.Lun{State: "online", Size: "1073741824"}, nil)
			},
			wantErr: assert.Error,
			testOut: "Import succeeded",
		},
		{
			name:        "VolumeInfo_unmanagedImport",
			volToImport: "test_lun_pool_trident_SOMERANDOM/lun0",
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeInfo(gomock.Any(), gomock.Any()).
					Return(&api.Volume{Name: "test_lun_pool_trident_somerandom", AccessType: "rw"}, nil)
				mockAPI.EXPECT().LunGetByName(gomock.Any(), gomock.Any()).
					Return(&api.Lun{State: "online", Size: "1073741824"}, nil)
			},
			wantErr: assert.NoError,
			testOut: "Import succeeded",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			test.mocks(mockAPI)
			err := d.Import(ctx, volConfig, test.volToImport)
			if !test.wantErr(t, err, test.testOut) {
				// Stop on failure of any tests
				return
			}
		})
	}
}

func TestOntapSanEconomyVolumeImport_Managed(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)

	volConfig := &storage.VolumeConfig{
		InternalName: "pvc-1234",
		Size:         "1g",
		Encryption:   "false",
		FileSystem:   "xfs",
	}
	d.flexvolNamePrefix = "test_lun_pool_"
	originalFlexvol := &api.Volume{
		AccessType: "rw",
		Name:       "my_vol",
	}

	tests := []struct {
		name        string // Name of the test case
		volConfig   *storage.VolumeConfig
		volToImport string
		mocks       func(mockAPI *mockapi.MockOntapAPI)
		wantErr     assert.ErrorAssertionFunc
		testOut     string
		validate    func(t *testing.T, volConfig *storage.VolumeConfig)
	}{
		{
			name:        "VolumeInfo_managedImport_LUNRenameFail",
			volConfig:   volConfig.ConstructClone(),
			volToImport: "my_vol/my_LUN",
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeInfo(gomock.Any(), gomock.Any()).Return(originalFlexvol, nil)
				mockAPI.EXPECT().LunGetByName(gomock.Any(), gomock.Any()).
					Return(&api.Lun{Name: "/vol/my_vol/my_LUN", State: "online", Size: "1073741824"}, nil)
				mockAPI.EXPECT().LunRename(gomock.Any(), gomock.Any(), gomock.Any()).
					Return(errors.New("LUN rename failed"))
			},
			wantErr: assert.Error,
			testOut: "Import succeeded",
		},
		{
			name:        "VolumeInfo_managedImport_VolumeRenameFailed",
			volConfig:   volConfig.ConstructClone(),
			volToImport: "my_vol/my_LUN",
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeInfo(gomock.Any(), gomock.Any()).Return(originalFlexvol, nil)
				mockAPI.EXPECT().LunGetByName(gomock.Any(), gomock.Any()).
					Return(&api.Lun{Name: "/vol/my_vol/importMe", State: "online", Size: "1073741824"}, nil)
				mockAPI.EXPECT().LunRename(gomock.Any(), gomock.Any(), gomock.Any()).Times(2).Return(nil)
				mockAPI.EXPECT().VolumeRename(gomock.Any(), gomock.Any(), gomock.Any()).
					Return(errors.New("volume rename failed"))
			},
			wantErr: assert.Error,
			testOut: "Import succeeded",
		},
		{
			name:        "VolumeInfo_managedImport_LUNNameRestoreFailed",
			volConfig:   volConfig.ConstructClone(),
			volToImport: "my_vol/my_LUN",
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeInfo(gomock.Any(), gomock.Any()).Return(originalFlexvol, nil)
				mockAPI.EXPECT().LunGetByName(gomock.Any(), gomock.Any()).
					Return(&api.Lun{Name: "/vol/my_vol/my_LUN", State: "online", Size: "1073741824"}, nil)
				mockAPI.EXPECT().LunRename(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
				mockAPI.EXPECT().VolumeRename(gomock.Any(), gomock.Any(), gomock.Any()).
					Return(errors.New("volume rename failed"))
				mockAPI.EXPECT().LunRename(gomock.Any(), gomock.Any(), gomock.Any()).
					Return(errors.New("LUN rename failed"))
			},
			wantErr: assert.Error,
			testOut: "Import succeeded",
		},
		{
			name:        "VolumeInfo_managedImport_igroupListFailed",
			volConfig:   volConfig.ConstructClone(),
			volToImport: "my_vol/my_LUN",
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeInfo(gomock.Any(), gomock.Any()).Return(originalFlexvol, nil)
				mockAPI.EXPECT().LunGetByName(gomock.Any(), gomock.Any()).
					Return(&api.Lun{Name: "/vol/my_LUN/my_LUN", State: "online", Size: "1073741824"}, nil)
				mockAPI.EXPECT().LunRename(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
				mockAPI.EXPECT().VolumeRename(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
				mockAPI.EXPECT().LunListIgroupsMapped(gomock.Any(), gomock.Any()).
					Return(nil, errors.New("dummy error"))
			},
			wantErr: assert.Error,
			testOut: "Import succeeded",
		},
		{
			name: "VolumeInfo_managedImport_renameNotNecessary",
			volConfig: &storage.VolumeConfig{
				InternalName: "my_LUN",
				Size:         "1g",
				Encryption:   "false",
				FileSystem:   "xfs",
			},
			volToImport: "my_vol/my_LUN",
			mocks: func(mockAPI *mockapi.MockOntapAPI) {

				mockAPI.EXPECT().VolumeInfo(gomock.Any(), gomock.Any()).Return(originalFlexvol, nil)
				mockAPI.EXPECT().LunGetByName(gomock.Any(), gomock.Any()).
					Return(&api.Lun{Name: "/vol/my_vol/my_LUN", State: "online", Size: "1073741824"}, nil)
				mockAPI.EXPECT().LunListIgroupsMapped(gomock.Any(), gomock.Any()).Return(nil, nil)
			},
			wantErr: assert.NoError,
			testOut: "Import succeeded",
			validate: func(t *testing.T, volConfig *storage.VolumeConfig) {
				assert.Equal(t, "/svm/SVM1/flexvol/my_vol/lun/my_LUN", volConfig.InternalID)
			},
		},
		{
			name:        "VolumeInfo_managedImport_lunAndFlexvolRename",
			volConfig:   volConfig.ConstructClone(),
			volToImport: "my_vol/my_LUN",
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeInfo(gomock.Any(), gomock.Any()).Return(originalFlexvol, nil)
				mockAPI.EXPECT().LunGetByName(gomock.Any(), gomock.Any()).
					Return(&api.Lun{Name: "/vol/my_vol/my_LUN", State: "online", Size: "1073741824"}, nil)
				mockAPI.EXPECT().LunRename(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
				mockAPI.EXPECT().VolumeRename(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
				mockAPI.EXPECT().LunListIgroupsMapped(gomock.Any(), gomock.Any()).Return(nil, nil)
			},
			wantErr: assert.NoError,
			testOut: "Import succeeded",
			validate: func(t *testing.T, volConfig *storage.VolumeConfig) {
				assert.True(t, strings.HasPrefix(volConfig.InternalID, "/svm/SVM1/flexvol/test_lun_pool_"),
					"InternalID should have correct prefix")
				assert.True(t, strings.HasSuffix(volConfig.InternalID, "/lun/pvc-1234"),
					"InternalID should have correct suffix")
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			test.mocks(mockAPI)
			err := d.Import(ctx, test.volConfig, test.volToImport)
			if !test.wantErr(t, err, test.testOut) {
				// Stop on failure of any tests
				return
			}
			if test.validate != nil {
				test.validate(t, test.volConfig)
			}
		})
	}
}

func TestOntapSanEconomyVolumeImport_Autosize(t *testing.T) {
	threshold := 80
	const trackedFlexvol = "test_lun_pool_vol"
	newImportDriver := func(
		t *testing.T, flexvolName, limitVolumePoolSize string,
	) (*mockapi.MockOntapAPI, *SANEconomyStorageDriver) {
		mockAPI, d := newMockOntapSanEcoDriver(t)
		d.flexvolNamePrefix = "test_lun_pool_"
		d.Config.LimitVolumePoolSize = limitVolumePoolSize
		d.Config.OntapAutosizePolicy = &drivers.OntapAutosizeConfig{
			Mode:                 api.VolumeAutosizeModeGrow,
			GrowThresholdPercent: &threshold,
			MaximumSize:          "20%",
		}
		mockAPI.EXPECT().VolumeInfo(gomock.Any(), flexvolName).Return(&api.Volume{
			AccessType: "rw",
			Name:       flexvolName,
			Size:       "1073741824",
			UUID:       "import-uuid",
		}, nil)
		mockAPI.EXPECT().LunGetByName(gomock.Any(), gomock.Any()).
			Return(&api.Lun{Name: "/vol/" + flexvolName + "/my_LUN", State: "online", Size: "1073741824"}, nil)
		return mockAPI, d
	}
	newVolConfig := func() *storage.VolumeConfig {
		return &storage.VolumeConfig{InternalName: "pvc-1234", Size: "1g", Encryption: "false", FileSystem: "xfs"}
	}

	t.Run("applies policy capped at pool limit after rename", func(t *testing.T) {
		mockAPI, d := newImportDriver(t, trackedFlexvol, "1100Mi")
		volConfig := newVolConfig()
		gomock.InOrder(
			mockAPI.EXPECT().LunRename(
				gomock.Any(), "/vol/"+trackedFlexvol+"/my_LUN", "/vol/"+trackedFlexvol+"/pvc-1234",
			).Return(nil),
			mockAPI.EXPECT().VolumeSetAutosizePolicy(gomock.Any(), trackedFlexvol, "import-uuid", api.VolumeAutosizePolicy{
				Mode:                 api.VolumeAutosizeModeGrow,
				GrowThresholdPercent: threshold,
				MaximumSizeBytes:     1100 * 1024 * 1024,
			}).Return(nil),
		)
		mockAPI.EXPECT().LunListIgroupsMapped(gomock.Any(), gomock.Any()).Return(nil, nil)

		err := d.Import(ctx, volConfig, trackedFlexvol+"/my_LUN")

		assert.NoError(t, err)
		assert.Equal(t, api.VolumeAutosizeModeGrow, volConfig.OntapAutosizeMode)
	})

	t.Run("applies policy to renamed FlexVol without backend prefix", func(t *testing.T) {
		mockAPI, d := newImportDriver(t, "my_vol", "")
		volConfig := newVolConfig()
		var renamedFlexvol string
		gomock.InOrder(
			mockAPI.EXPECT().LunRename(gomock.Any(), "/vol/my_vol/my_LUN", "/vol/my_vol/pvc-1234").Return(nil),
			mockAPI.EXPECT().VolumeRename(gomock.Any(), "my_vol", gomock.Any()).
				DoAndReturn(func(_ context.Context, _, newName string) error {
					renamedFlexvol = newName
					return nil
				}),
			mockAPI.EXPECT().VolumeSetAutosizePolicy(gomock.Any(), gomock.Any(), "import-uuid", gomock.Any()).
				DoAndReturn(func(_ context.Context, name, _ string, _ api.VolumeAutosizePolicy) error {
					assert.Equal(t, renamedFlexvol, name)
					return nil
				}),
		)
		mockAPI.EXPECT().LunListIgroupsMapped(gomock.Any(), gomock.Any()).Return(nil, nil)

		err := d.Import(ctx, volConfig, "my_vol/my_LUN")

		assert.NoError(t, err)
		assert.True(t, strings.HasPrefix(renamedFlexvol, "test_lun_pool_"))
		assert.Equal(t, api.VolumeAutosizeModeGrow, volConfig.OntapAutosizeMode)
		assert.Equal(t, d.CreateLUNInternalID(d.Config.SVM, renamedFlexvol, "pvc-1234"), volConfig.InternalID)
	})

	t.Run("rename failure leaves autosize untouched", func(t *testing.T) {
		mockAPI, d := newImportDriver(t, trackedFlexvol, "")
		mockAPI.EXPECT().LunRename(gomock.Any(), gomock.Any(), gomock.Any()).Return(errors.New("rename failed"))

		err := d.Import(ctx, newVolConfig(), trackedFlexvol+"/my_LUN")

		assert.ErrorContains(t, err, "rename failed")
	})

	t.Run("resolve failure leaves names untouched", func(t *testing.T) {
		_, d := newImportDriver(t, trackedFlexvol, "invalid")

		err := d.Import(ctx, newVolConfig(), trackedFlexvol+"/my_LUN")

		assert.ErrorContains(t, err, "limitVolumePoolSize")
	})

	t.Run("unparsable FlexVol size leaves names untouched", func(t *testing.T) {
		mockAPI, d := newMockOntapSanEcoDriver(t)
		d.flexvolNamePrefix = "test_lun_pool_"
		d.Config.OntapAutosizePolicy = &drivers.OntapAutosizeConfig{
			Mode:                 api.VolumeAutosizeModeGrow,
			GrowThresholdPercent: &threshold,
			MaximumSize:          "20%",
		}
		mockAPI.EXPECT().VolumeInfo(gomock.Any(), trackedFlexvol).Return(&api.Volume{
			AccessType: "rw",
			Name:       trackedFlexvol,
			Size:       "abc",
			UUID:       "import-uuid",
		}, nil)
		mockAPI.EXPECT().LunGetByName(gomock.Any(), gomock.Any()).
			Return(&api.Lun{Name: "/vol/" + trackedFlexvol + "/my_LUN", State: "online", Size: "1073741824"}, nil)
		mockAPI.EXPECT().LunRename(gomock.Any(), gomock.Any(), gomock.Any()).Times(0)

		err := d.Import(ctx, newVolConfig(), trackedFlexvol+"/my_LUN")

		assert.ErrorContains(t, err, "parse imported volume "+trackedFlexvol+" size")
	})

	t.Run("autosize apply failure returns error", func(t *testing.T) {
		mockAPI, d := newImportDriver(t, trackedFlexvol, "")
		volConfig := newVolConfig()
		gomock.InOrder(
			mockAPI.EXPECT().LunRename(
				gomock.Any(), "/vol/"+trackedFlexvol+"/my_LUN", "/vol/"+trackedFlexvol+"/pvc-1234",
			).Return(nil),
			mockAPI.EXPECT().VolumeSetAutosizePolicy(gomock.Any(), trackedFlexvol, "import-uuid", gomock.Any()).
				Return(errors.New("autosize modify failed")),
		)
		mockAPI.EXPECT().LunListIgroupsMapped(gomock.Any(), gomock.Any()).Times(0)

		err := d.Import(ctx, volConfig, trackedFlexvol+"/my_LUN")

		assert.EqualError(t, err, "apply ONTAP autosize to volume "+trackedFlexvol+": autosize modify failed")
		assert.Empty(t, volConfig.OntapAutosizeMode)
	})
}

func TestOntapSanEconomyVolumeImport_UnsupportedNameLength(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)

	volConfig := &storage.VolumeConfig{
		InternalName: "my_vol" +
			"/VOLUME_NAME_BIGGER_THAN_SUPPORTED_LENGTH_wsvawgwasvsdgadsfbadsvadsfhbadvbsDFASBsdvsvsdvsdvsvs" +
			"dvsvsbsdvasdvsdvshdbvjsdvgaisuhvASDJKBVsjvglaIvbsKJAhvsJLhvbAHJLSbvcALJSvbjlv" +
			"dsvSJHcbaJScbkajhsvcljhasvfjahsvcljkASBcljaScvh;jkABCjlhavclakcvlJHASVClAKJSCvb." +
			"AKvjlHASHCvAKLHHVCAKLcvlKHvlJAvclvcklASVckASVlkAVclkASVclkSHVlkSHVlkASVclKASVcLKAHSvkSHcvLKvlkSVklhvlaksV",
		Size:       "1g",
		Encryption: "false",
		FileSystem: "xfs",
	}

	mockAPI.EXPECT().VolumeInfo(gomock.Any(), gomock.Any()).Return(&api.Volume{AccessType: "rw"}, nil)
	mockAPI.EXPECT().LunGetByName(gomock.Any(), gomock.Any()).
		Return(&api.Lun{Name: "/vol/my_vol/my_LUN", State: "online", Size: "1073741824"}, nil)

	err := d.Import(ctx, volConfig, volConfig.InternalName)
	assert.Error(t, err, "Import should fail with name length exceeding limits")
}

func TestOntapSanEconomyVolumeImport_ManagedNoRename(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	d.Config.SVM = "test_svm"
	var storagePrefix string
	if d.Config.StoragePrefix != nil {
		storagePrefix = *d.Config.StoragePrefix
	} else {
		storagePrefix = ""
	}
	d.flexvolNamePrefix = fmt.Sprintf("trident_lun_pool_%s_", storagePrefix)
	d.Config.DriverContext = tridentconfig.ContextCSI

	tests := []struct {
		name        string // Name of the test case
		volConfig   *storage.VolumeConfig
		volToImport string
		mocks       func(mockAPI *mockapi.MockOntapAPI)
		wantErr     assert.ErrorAssertionFunc
		testOut     string
		validate    func(t *testing.T, volConfig *storage.VolumeConfig)
	}{
		{
			name: "ManagedImportNoRename_Success",
			volConfig: &storage.VolumeConfig{
				InternalName:   "desired_name",
				Size:           "1g",
				Encryption:     "false",
				FileSystem:     "xfs",
				ImportNoRename: true,
			},
			volToImport: d.FlexvolNamePrefix() + "12345/original_lun",
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeInfo(gomock.Any(), gomock.Any()).
					Return(&api.Volume{Name: d.FlexvolNamePrefix() + "12345", AccessType: "rw"}, nil)
				mockAPI.EXPECT().LunGetByName(gomock.Any(), gomock.Any()).
					Return(&api.Lun{Name: "/vol/" + d.FlexvolNamePrefix() + "12345/original_lun", State: "online", Size: "1073741824"}, nil)
				mockAPI.EXPECT().LunListIgroupsMapped(gomock.Any(), gomock.Any()).Return(nil, nil)
			},
			wantErr: assert.NoError,
			testOut: "Import succeeded",
			validate: func(t *testing.T, volConfig *storage.VolumeConfig) {
				// With ImportNoRename, InternalName should be set to original LUN name
				assert.Equal(t, "original_lun", volConfig.InternalName, "InternalName should be original LUN name")
				// InternalID should be set properly
				expectedID := "/svm/test_svm/flexvol/" + d.FlexvolNamePrefix() + "12345/lun/original_lun"
				assert.Equal(t, expectedID, volConfig.InternalID, "InternalID should be set correctly")
			},
		},
		{
			name: "ManagedImportNoRename_igroupListFailed",
			volConfig: &storage.VolumeConfig{
				InternalName:   "desired_name",
				Size:           "1g",
				Encryption:     "false",
				FileSystem:     "xfs",
				ImportNoRename: true,
			},
			volToImport: d.FlexvolNamePrefix() + "67890/original_lun",
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeInfo(gomock.Any(), gomock.Any()).
					Return(&api.Volume{Name: d.FlexvolNamePrefix() + "67890", AccessType: "rw"}, nil)
				mockAPI.EXPECT().LunGetByName(gomock.Any(), gomock.Any()).
					Return(&api.Lun{Name: "/vol/" + d.FlexvolNamePrefix() + "67890/original_lun", State: "online", Size: "1073741824"}, nil)
				mockAPI.EXPECT().LunListIgroupsMapped(gomock.Any(), gomock.Any()).
					Return(nil, errors.New("igroup list failed"))
			},
			wantErr: assert.Error,
			testOut: "Import failed",
			validate: func(t *testing.T, volConfig *storage.VolumeConfig) {
				// Validate InternalName and InternalID are still set even on failure
				assert.Equal(t, "original_lun", volConfig.InternalName, "InternalName should be original LUN name")
				expectedID := "/svm/test_svm/flexvol/" + d.FlexvolNamePrefix() + "67890/lun/original_lun"
				assert.Equal(t, expectedID, volConfig.InternalID, "InternalID should be set correctly")
			},
		},
		{
			name: "ManagedImportNoRename_WithNonConformingFlexvolName",
			volConfig: &storage.VolumeConfig{
				InternalName:   "desired_name",
				Size:           "1g",
				Encryption:     "false",
				FileSystem:     "xfs",
				ImportNoRename: true,
			},
			volToImport: "non_conforming_vol/my_lun",
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeInfo(gomock.Any(), gomock.Any()).
					Return(&api.Volume{Name: "non_conforming_vol", AccessType: "rw"}, nil)
				mockAPI.EXPECT().LunGetByName(gomock.Any(), gomock.Any()).
					Return(&api.Lun{Name: "/vol/non_conforming_vol/my_lun", State: "online", Size: "1073741824"}, nil)
			},
			wantErr: assert.Error,
			testOut: "Import should fail with non-conforming Flexvol name",
			validate: func(t *testing.T, volConfig *storage.VolumeConfig) {
				// Validation removed as import should fail before this point
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			test.mocks(mockAPI)
			err := d.Import(ctx, test.volConfig, test.volToImport)
			if !test.wantErr(t, err, test.testOut) {
				return
			}
			if test.validate != nil {
				test.validate(t, test.volConfig)
			}
		})
	}
}

func TestOntapSanEconomyVolumeRename(t *testing.T) {
	_, d := newMockOntapSanEcoDriver(t)

	err := d.Rename(ctx, "volInternal", "newVolInternal")

	assert.EqualError(t, err, "rename is not implemented")
}

func economyMainLUNPath(bucketVol string) string {
	return fmt.Sprintf("/vol/%s/storagePrefix_vol1", bucketVol)
}

// expectDestroyEconomySnapDelete mocks DeleteSnapshot when invoked from Destroy.
// Callers must already expect LunList for snapshot LUN existence before this helper.
func expectDestroyEconomySnapDelete(
	mockAPI *mockapi.MockOntapAPI,
	bucketVol string,
	snapLun *api.Lun,
	flexVol *api.Volume,
	remainingLuns api.Luns,
) {
	mockAPI.EXPECT().LunGetByName(ctx, snapLun.Name).Return(snapLun, nil)
	volumeInfoCalls := 1
	if len(remainingLuns) > 0 && !isAutosizeOnlyGrow(flexVol) {
		// Pre-delete VolumeInfo plus resizeFlexvol optimal sizing when not grow-only mode.
		volumeInfoCalls = 2
	}
	mockAPI.EXPECT().VolumeInfo(ctx, bucketVol).Return(flexVol, nil).Times(volumeInfoCalls)
	mockAPI.EXPECT().LunDestroy(ctx, gomock.Any(), false).Return(nil)
	mockAPI.EXPECT().LunList(ctx, economyFlexvolLUNListPath(bucketVol)).Return(remainingLuns, nil).Times(1)
	if len(remainingLuns) > 0 {
		mockAPI.EXPECT().VolumeSetSize(ctx, bucketVol, gomock.Any()).Return(nil).Times(1)
	} else {
		mockAPI.EXPECT().VolumeDestroy(ctx, bucketVol, true, true).Return(nil)
	}
}

// expectDestroyEconomyMainLUNDelete mocks main LUN teardown (pre-delete VolumeInfo, unmap, destroy)
// and empty-bucket VolumeDestroy.
func expectDestroyEconomyMainLUNDelete(
	mockAPI *mockapi.MockOntapAPI,
	bucketVol string,
	mainLun *api.Lun,
	flexVol *api.Volume,
) {
	mockAPI.EXPECT().LunGetByName(ctx, economyMainLUNPath(bucketVol)).Return(mainLun, nil)
	mockAPI.EXPECT().VolumeInfo(ctx, bucketVol).Return(flexVol, nil)
	mockAPI.EXPECT().LunListIgroupsMapped(ctx, gomock.Any()).Return([]string{"igroup1"}, nil)
	mockAPI.EXPECT().LunUnmap(ctx, "igroup1", gomock.Any()).Return(nil)
	mockAPI.EXPECT().LunDestroy(ctx, gomock.Any(), false).Return(nil)
	mockAPI.EXPECT().LunList(ctx, economyFlexvolLUNListPath(bucketVol)).Return(api.Luns{}, nil)
	mockAPI.EXPECT().VolumeDestroy(ctx, bucketVol, true, true).Return(nil)
}

func TestOntapSanEconomyVolumeDestroy(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	d.helper = NewTestLUNHelper("storagePrefix_", tridentconfig.ContextCSI)
	volConfig := &storage.VolumeConfig{
		InternalName: "storagePrefix_vol1",
		Size:         "1g",
		Encryption:   "false",
		FileSystem:   "xfs",
	}
	mainLun := api.Lun{Size: "1073741824", Name: "lun_storagePrefix_vol1", VolumeName: "volumeName"}
	snapLun := api.Lun{
		Size: "1073741824", Name: "/vol/volumeName/storagePrefix_vol1_snapshot_mySnap", VolumeName: "volumeName",
	}
	snapLuns := []api.Lun{snapLun}
	flexVol := &api.Volume{Name: "flexvol", Size: "2147483648", Comment: "flexvol"}

	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(api.Luns{mainLun}, nil)
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(snapLuns, nil)
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(api.Luns{snapLun}, nil)
	expectDestroyEconomySnapDelete(mockAPI, "volumeName", &snapLun, flexVol, api.Luns{mainLun})
	expectDestroyEconomyMainLUNDelete(mockAPI, "volumeName", &mainLun, flexVol)

	result := d.Destroy(ctx, volConfig)

	assert.NoError(t, result)
}

func TestOntapSanEconomyVolumeDestroy_InternalID(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	d.helper = NewTestLUNHelper("storagePrefix_", tridentconfig.ContextCSI)
	volConfig := &storage.VolumeConfig{
		InternalName: "storagePrefix_vol1",
		InternalID:   "/svm/SVM1/flexvol/volumeName/lun/storagePrefix_vol1",
		Size:         "1g",
		Encryption:   "false",
		FileSystem:   "xfs",
	}
	luns := []api.Lun{
		{Size: "1073741824", Name: "lun_storagePrefix_vol1", VolumeName: "volumeName"},
	}
	snapLuns := []api.Lun{
		{Size: "1073741824", Name: "/vol/volumeName/storagePrefix_vol1_snapshot_mySnap", VolumeName: "volumeName"},
	}
	mainLun := luns[0]
	snapLun := snapLuns[0]
	flexVol := &api.Volume{Name: "flexvol", Size: "2147483648", Comment: "flexvol"}

	mockAPI.EXPECT().LunList(ctx, "/vol/volumeName/storagePrefix_vol1").Return(luns, nil)
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(snapLuns, nil)
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(api.Luns{snapLun}, nil)
	expectDestroyEconomySnapDelete(mockAPI, "volumeName", &snapLun, flexVol, luns)
	expectDestroyEconomyMainLUNDelete(mockAPI, "volumeName", &mainLun, flexVol)

	result := d.Destroy(ctx, volConfig)

	assert.NoError(t, result)
}

// TestOntapSanEconomyVolumeDestroy_NameTemplateVolume verifies that snapshots of a LUN whose internal name comes
// from a nameTemplate, and therefore does not start with the configured storage prefix, are still enumerated and
// deleted before the LUN itself.
func TestOntapSanEconomyVolumeDestroy_NameTemplateVolume(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	d.helper = NewTestLUNHelper("storagePrefix_", tridentconfig.ContextCSI)

	bucketVol := "volumeName"
	internalName := "trident_test_vol1"
	volConfig := &storage.VolumeConfig{
		Name:         "pvc-ff297a18-921a-4435-b679-c3fea351f92c",
		InternalName: internalName,
		Size:         "1g",
		Encryption:   "false",
		FileSystem:   "xfs",
	}
	mainLun := api.Lun{Size: "1073741824", Name: GetLUNPathEconomy(bucketVol, internalName), VolumeName: bucketVol}
	snapLun := api.Lun{
		Size:       "1073741824",
		Name:       GetLUNPathEconomy(bucketVol, internalName+"_snapshot_mySnap"),
		VolumeName: bucketVol,
	}
	flexVol := &api.Volume{Name: bucketVol, Size: "2147483648", AutosizeMode: api.VolumeAutosizeModeGrow}

	mockAPI.EXPECT().LunList(ctx, "/vol/*/"+internalName).Return(api.Luns{mainLun}, nil)
	mockAPI.EXPECT().LunList(ctx, "/vol/*/"+internalName+"_snapshot_*").Return(api.Luns{snapLun}, nil)

	// DeleteSnapshot for the snapshot found above.
	mockAPI.EXPECT().LunList(ctx, "/vol/*/"+internalName+"_snapshot_mySnap").Return(api.Luns{snapLun}, nil)
	mockAPI.EXPECT().LunGetByName(ctx, snapLun.Name).Return(&snapLun, nil)
	mockAPI.EXPECT().VolumeInfo(ctx, bucketVol).Return(flexVol, nil)
	mockAPI.EXPECT().LunDestroy(ctx, snapLun.Name, false).Return(nil)
	mockAPI.EXPECT().LunList(ctx, economyFlexvolLUNListPath(bucketVol)).Return(api.Luns{mainLun}, nil)
	mockAPI.EXPECT().VolumeSetSize(ctx, bucketVol, gomock.Any()).Return(nil)

	// Main LUN teardown, which leaves the bucket empty and removes it.
	mockAPI.EXPECT().LunGetByName(ctx, mainLun.Name).Return(&mainLun, nil)
	mockAPI.EXPECT().VolumeInfo(ctx, bucketVol).Return(flexVol, nil)
	mockAPI.EXPECT().LunListIgroupsMapped(ctx, mainLun.Name).Return([]string{"igroup1"}, nil)
	mockAPI.EXPECT().LunUnmap(ctx, "igroup1", mainLun.Name).Return(nil)
	mockAPI.EXPECT().LunDestroy(ctx, mainLun.Name, false).Return(nil)
	mockAPI.EXPECT().LunList(ctx, economyFlexvolLUNListPath(bucketVol)).Return(api.Luns{}, nil)
	mockAPI.EXPECT().VolumeDestroy(ctx, bucketVol, true, true).Return(nil)

	result := d.Destroy(ctx, volConfig)

	assert.NoError(t, result)
}

func TestOntapSanEconomyVolumeDestroy_LUNDoesNotExist(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	d.helper = NewTestLUNHelper("storagePrefix_", tridentconfig.ContextCSI)
	volConfig := &storage.VolumeConfig{
		InternalName: "storagePrefix_vol1",
		Size:         "1g",
		Encryption:   "false",
		FileSystem:   "xfs",
	}

	tests := []struct {
		message     string
		expectError bool
	}{
		{"error fetching info", true},
		{"no luns found", false},
	}
	for _, test := range tests {
		t.Run(test.message, func(t *testing.T) {
			if test.expectError {
				mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(nil, errors.New(test.message))
			} else {
				mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(nil, nil)
			}

			result := d.Destroy(ctx, volConfig)

			if test.expectError {
				assert.Error(t, result)
			} else {
				assert.NoError(t, result)
			}
		})
	}
}

func TestOntapSanEconomyVolumeDestroy_InvalidSize(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	d.helper = NewTestLUNHelper("storagePrefix_", tridentconfig.ContextCSI)
	volConfig := &storage.VolumeConfig{
		InternalName: "storagePrefix_vol1",
		Size:         "1g",
		Encryption:   "false",
		FileSystem:   "xfs",
	}
	luns := []api.Lun{
		{Size: "1073741824", Name: "lun_storagePrefix_vol1", VolumeName: "volumeName"},
	}
	snapLuns := []api.Lun{
		{Size: "invalid_size", Name: "/vol/volumeName/storagePrefix_vol1_snapshot_mySnap", VolumeName: "volumeName"},
	}

	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(luns, nil)
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(snapLuns, nil).AnyTimes()

	result := d.Destroy(ctx, volConfig)

	assert.Error(t, result)
}

func TestOntapSanEconomyVolumeDestroy_DeleteSnapshotFailed(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	d.helper = NewTestLUNHelper("storagePrefix_", tridentconfig.ContextCSI)
	volConfig := &storage.VolumeConfig{
		InternalName: "storagePrefix_vol1",
		Size:         "1g",
		Encryption:   "false",
		FileSystem:   "xfs",
	}
	luns := []api.Lun{
		{Size: "1073741824", Name: "lun_storagePrefix_vol1lun_storagePrefix_vol1", VolumeName: "volumeName"},
	}
	snapLuns := []api.Lun{
		{Size: "1073741824", Name: "/vol/volumeName/storagePrefix_vol1_snapshot_mySnap", VolumeName: "volumeName"},
	}

	snapLun := snapLuns[0]
	flexVol := &api.Volume{Name: "flexvol", Size: "2147483648", Comment: "flexvol"}

	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(luns, nil)
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(snapLuns, nil)
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(api.Luns{snapLun}, nil)
	mockAPI.EXPECT().LunGetByName(ctx, snapLun.Name).Return(&snapLun, nil)
	mockAPI.EXPECT().VolumeInfo(ctx, "volumeName").Return(flexVol, nil)
	mockAPI.EXPECT().LunDestroy(ctx, gomock.Any(), false).Return(errors.New("failed to delete lun"))

	result := d.Destroy(ctx, volConfig)

	assert.Error(t, result)
}

func TestOntapSanEconomyVolumeDestroy_UnmapFailed(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	d.helper = NewTestLUNHelper("storagePrefix_", tridentconfig.ContextCSI)
	volConfig := &storage.VolumeConfig{
		InternalName: "storagePrefix_vol1",
		Size:         "1g",
		Encryption:   "false",
		FileSystem:   "xfs",
	}
	luns := []api.Lun{
		{Size: "1073741824", Name: "lun_storagePrefix_vol1", VolumeName: "volumeName"},
	}
	snapLuns := []api.Lun{
		{Size: "1073741824", Name: "/vol/volumeName/storagePrefix_vol1_snapshot_mySnap", VolumeName: "volumeName"},
	}
	mainLun := luns[0]
	snapLun := snapLuns[0]
	flexVol := &api.Volume{Name: "flexvol", Size: "2147483648", Comment: "flexvol"}

	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(luns, nil)
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(snapLuns, nil)
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(api.Luns{snapLun}, nil)
	expectDestroyEconomySnapDelete(mockAPI, "volumeName", &snapLun, flexVol, luns)
	mockAPI.EXPECT().LunGetByName(ctx, economyMainLUNPath("volumeName")).Return(&mainLun, nil)
	mockAPI.EXPECT().VolumeInfo(ctx, "volumeName").Return(flexVol, nil)
	mockAPI.EXPECT().LunListIgroupsMapped(ctx, gomock.Any()).Return([]string{"igroup1"}, nil)
	mockAPI.EXPECT().LunUnmap(ctx, "igroup1", gomock.Any()).Return(errors.New("failed to unmap lun"))

	result := d.Destroy(ctx, volConfig)

	assert.Error(t, result)
}

func TestOntapSanEconomyVolumeDestroy_LUNDestroyFailed(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	d.helper = NewTestLUNHelper("storagePrefix_", tridentconfig.ContextCSI)
	volConfig := &storage.VolumeConfig{
		InternalName: "storagePrefix_vol1",
		Size:         "1g",
		Encryption:   "false",
		FileSystem:   "xfs",
	}
	luns := []api.Lun{
		{Size: "1073741824", Name: "lun_storagePrefix_vol1", VolumeName: "volumeName"},
	}
	snapLuns := []api.Lun{
		{Size: "1073741824", Name: "/vol/volumeName/storagePrefix_vol1_snapshot_mySnap", VolumeName: "volumeName"},
	}
	mainLun := luns[0]
	snapLun := snapLuns[0]
	flexVol := &api.Volume{Name: "flexvol", Size: "2147483648", Comment: "flexvol"}

	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(luns, nil)
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(snapLuns, nil)
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(api.Luns{snapLun}, nil)
	expectDestroyEconomySnapDelete(mockAPI, "volumeName", &snapLun, flexVol, luns)
	mockAPI.EXPECT().LunGetByName(ctx, economyMainLUNPath("volumeName")).Return(&mainLun, nil)
	mockAPI.EXPECT().VolumeInfo(ctx, "volumeName").Return(flexVol, nil)
	mockAPI.EXPECT().LunListIgroupsMapped(ctx, gomock.Any()).Return([]string{"igroup1"}, nil)
	mockAPI.EXPECT().LunUnmap(ctx, "igroup1", gomock.Any()).Return(nil)
	mockAPI.EXPECT().LunDestroy(ctx, gomock.Any(), false).Return(errors.New("failed to destroy lun"))

	result := d.Destroy(ctx, volConfig)

	assert.Error(t, result)
}

func TestOntapSanEconomyVolumeDestroy_DockerContext(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	d.Config.DriverContext = tridentconfig.ContextDocker
	d.helper = NewTestLUNHelper("storagePrefix_", tridentconfig.ContextDocker)
	volConfig := &storage.VolumeConfig{
		InternalName: "storagePrefix_vol1",
		Size:         "1g",
		Encryption:   "false",
		FileSystem:   "xfs",
	}
	luns := []api.Lun{
		{Size: "1073741824", Name: "lun_storagePrefix_vol1", VolumeName: "volumeName"},
	}
	snapLuns := []api.Lun{
		{Size: "1073741824", Name: "/vol/volumeName/storagePrefix_vol1_snapshot_mySnap", VolumeName: "volumeName"},
	}
	mainLun := luns[0]
	snapLun := snapLuns[0]
	flexVol := &api.Volume{Name: "flexvol", Size: "2147483648", Comment: "flexvol"}

	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(luns, nil)
	mockAPI.EXPECT().IscsiNodeGetNameRequest(ctx).Return("node", nil)
	mockAPI.EXPECT().IscsiInterfaceGet(ctx, "SVM1").Return([]string{"node"}, nil)
	mockAPI.EXPECT().LunMapInfo(ctx, "", gomock.Any()).Return(123, nil)
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(snapLuns, nil)
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(api.Luns{snapLun}, nil)
	expectDestroyEconomySnapDelete(mockAPI, "volumeName", &snapLun, flexVol, luns)
	expectDestroyEconomyMainLUNDelete(mockAPI, "volumeName", &mainLun, flexVol)

	result := d.Destroy(ctx, volConfig)

	assert.NoError(t, result)
}

func TestOntapSanEconomyVolumeDestroy_DockerContext_Failure(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	d.Config.DriverContext = tridentconfig.ContextDocker
	d.helper = NewTestLUNHelper("storagePrefix_", tridentconfig.ContextDocker)
	volConfig := &storage.VolumeConfig{
		InternalName: "storagePrefix_vol1",
		Size:         "1g",
		Encryption:   "false",
		FileSystem:   "xfs",
	}
	luns := []api.Lun{
		{Size: "1073741824", Name: "lun_storagePrefix_vol1", VolumeName: "volumeName"},
	}
	snapLuns := []api.Lun{
		{Size: "1073741824", Name: "/vol/volumeName/storagePrefix_vol1_snapshot_mySnap", VolumeName: "volumeName"},
	}

	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(luns, nil)
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(snapLuns, nil).AnyTimes()
	mockAPI.EXPECT().IscsiNodeGetNameRequest(ctx).Return("", errors.New("error fetching node name"))

	result := d.Destroy(ctx, volConfig)

	assert.Error(t, result)
}

func TestOntapSanEconomyVolumeDestroy_DockerContext_LunMapInfoError(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	d.Config.DriverContext = tridentconfig.ContextDocker
	d.helper = NewTestLUNHelper("storagePrefix_", tridentconfig.ContextDocker)
	volConfig := &storage.VolumeConfig{
		InternalName: "storagePrefix_vol1",
		Size:         "1g",
		Encryption:   "false",
		FileSystem:   "xfs",
	}
	luns := []api.Lun{
		{Size: "1073741824", Name: "lun_storagePrefix_vol1", VolumeName: "volumeName"},
	}
	snapLuns := []api.Lun{
		{Size: "1073741824", Name: "/vol/volumeName/storagePrefix_vol1_snapshot_mySnap", VolumeName: "volumeName"},
	}

	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(luns, nil)
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(snapLuns, nil).AnyTimes()
	mockAPI.EXPECT().IscsiNodeGetNameRequest(ctx).Return("node", nil)
	mockAPI.EXPECT().IscsiInterfaceGet(ctx, "SVM1").Return([]string{"node"}, nil)
	mockAPI.EXPECT().LunMapInfo(ctx, "", gomock.Any()).Return(0, errors.New("failed to fetch lun map info"))

	result := d.Destroy(ctx, volConfig)

	assert.Error(t, result)
}

func TestOntapSanEconomyVolumeDeleteBucketIfEmpty_Fsx(t *testing.T) {
	var bucketVol string = "volumeName"
	mockAPI, mockAWSAPI, d := newMockAWSOntapSanEcoDriver(t)
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(1).Return(api.Luns{}, nil)

	vol := awsapi.Volume{
		State: "AVAILABLE",
	}
	volConfig := &storage.VolumeConfig{
		InternalName: bucketVol,
	}
	mockAWSAPI.EXPECT().VolumeExists(ctx, volConfig).Return(true, &vol, nil)
	mockAWSAPI.EXPECT().WaitForVolumeStates(ctx, &vol, []string{awsapi.StateDeleted}, []string{awsapi.StateFailed}, awsapi.RetryDeleteTimeout).Return("", nil)
	mockAWSAPI.EXPECT().DeleteVolume(ctx, &vol).Return(nil)
	result := d.deleteBucketIfEmpty(ctx, bucketVol, 0, nil)

	assert.NoError(t, result)
}

func TestOntapSanEconomyVolumeDeleteBucketIfEmpty(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)

	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(1).Return(api.Luns{}, nil)
	mockAPI.EXPECT().VolumeDestroy(ctx, "volumeName", true, true).Return(nil)

	result := d.deleteBucketIfEmpty(ctx, "volumeName", 0, nil)

	assert.NoError(t, result)
}

func TestOntapSanEconomyVolumeDeleteBucketIfEmpty_LUNFetchFailed(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)

	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(1).Return(nil, errors.New("error fetching lun"))

	result := d.deleteBucketIfEmpty(ctx, "volumeName", 0, nil)

	assert.Error(t, result)
}

func TestOntapSanEconomyVolumeDeleteBucketIfEmpty_LUNDestroyFailed(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)

	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(1).Return(api.Luns{}, nil)
	mockAPI.EXPECT().VolumeDestroy(ctx, "volumeName", true, true).Return(errors.New("failed to destroy lun"))

	result := d.deleteBucketIfEmpty(ctx, "volumeName", 0, nil)

	assert.Error(t, result)
}

func TestOntapSanEconomyVolumeDeleteBucketIfEmpty_GrowModeShrinksByDeletedLUNSize(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	const (
		flexvolName              = "volumeName"
		flexvolBytesBeforeDelete = uint64(10_000_000_000)
		deletedLunBytes          = uint64(2_000_000_000)
		flexvolBytesAfterDelete  = flexvolBytesBeforeDelete - deletedLunBytes
	)
	luns := []api.Lun{
		{Size: "1073741824", Name: "lun_storagePrefix_vol2", VolumeName: flexvolName},
	}

	preDeleteVol := &api.Volume{
		Name:         flexvolName,
		Size:         strconv.FormatUint(flexvolBytesBeforeDelete, 10),
		AutosizeMode: api.VolumeAutosizeModeGrow,
	}

	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(luns, nil)
	mockAPI.EXPECT().VolumeSetSize(
		ctx, flexvolName, strconv.FormatUint(flexvolBytesAfterDelete, 10),
	).Return(nil)

	result := d.deleteBucketIfEmpty(ctx, flexvolName, deletedLunBytes, preDeleteVol)

	assert.NoError(t, result)
}

func TestOntapSanEconomyVolumeDeleteBucketIfEmpty_VolumeSetSizeFailed(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	luns := []api.Lun{
		{Size: "1073741824", Name: "lun_storagePrefix_vol1", VolumeName: "volumeName"},
	}

	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(luns, nil)
	mockAPI.EXPECT().VolumeInfo(ctx, "volumeName").Return(nil, errors.New("failed to fetch volume info"))

	result := d.deleteBucketIfEmpty(ctx, "volumeName", 0, nil)

	assert.Error(t, result)
}

func TestOntapSanEconomyVolumePublish(t *testing.T) {
	originalContext := tridentconfig.CurrentDriverContext
	tridentconfig.CurrentDriverContext = tridentconfig.ContextCSI
	defer func() { tridentconfig.CurrentDriverContext = originalContext }()

	mockAPI, d := newMockOntapSanEcoDriver(t)
	d.helper = NewTestLUNHelper("storagePrefix_", tridentconfig.ContextCSI)
	d.ips = []string{"127.0.0.1"}
	d.Config.SANType = sa.ISCSI

	volConfig := &storage.VolumeConfig{
		InternalName:     "lunName",
		Size:             "1g",
		Encryption:       "false",
		FileSystem:       "xfs",
		FormatOptions:    "-b 4096",
		ImportNotManaged: true,
	}
	publishInfo := &models.VolumePublishInfo{
		HostName:         "bar",
		HostIQN:          []string{"host_iqn"},
		TridentUUID:      "1234",
		VolumeAccessInfo: models.VolumeAccessInfo{PublishEnforcement: true},
		Unmanaged:        false,
	}

	dummyLun := &api.Lun{
		Comment:      "dummyLun",
		SerialNumber: "testSerialNumber",
	}

	mockAPI.EXPECT().LunList(ctx, "/vol/*/lunName").Times(1).Return(api.Luns{api.Lun{Size: "1g", Name: "lunName", VolumeName: "volumeName"}}, nil)
	mockAPI.EXPECT().IgroupCreate(ctx, gomock.Any(), "iscsi", "linux").Return(nil)
	mockAPI.EXPECT().IscsiNodeGetNameRequest(ctx).Times(1).Return("node1", nil)
	mockAPI.EXPECT().IscsiInterfaceGet(ctx, gomock.Any()).Return([]string{"iscsi_if"}, nil).Times(1)
	mockAPI.EXPECT().LunGetFSType(ctx, "/vol/volumeName/lunName").Return("xfs", nil)
	mockAPI.EXPECT().LunGetByName(ctx, "/vol/volumeName/lunName").Return(dummyLun, nil)
	mockAPI.EXPECT().EnsureIgroupAdded(ctx, gomock.Any(), gomock.Any()).Times(1)
	mockAPI.EXPECT().EnsureLunMapped(ctx, gomock.Any(), gomock.Any()).Times(1).Return(1, nil)
	mockAPI.EXPECT().LunMapGetReportingNodes(ctx, gomock.Any(), gomock.Any()).Times(1).Return([]string{"node1"}, nil)
	mockAPI.EXPECT().GetSLMDataLifs(ctx, gomock.Any(), gomock.Any()).Times(1).Return([]string{"1.1.1.1"}, nil)

	result := d.Publish(ctx, volConfig, publishInfo)

	assert.NoError(t, result)
	assert.Equal(t, "/svm/SVM1/flexvol/volumeName/lun/lunName", volConfig.InternalID)
}

func TestOntapSanEconomyVolumePublish_InternalID(t *testing.T) {
	originalContext := tridentconfig.CurrentDriverContext
	tridentconfig.CurrentDriverContext = tridentconfig.ContextCSI
	defer func() { tridentconfig.CurrentDriverContext = originalContext }()

	mockAPI, d := newMockOntapSanEcoDriver(t)
	d.helper = NewTestLUNHelper("storagePrefix_", tridentconfig.ContextCSI)
	d.ips = []string{"127.0.0.1"}
	d.Config.SANType = sa.ISCSI

	volConfig := &storage.VolumeConfig{
		InternalName:     "lunName",
		InternalID:       "/svm/SVM1/flexvol/volumeName/lun/lunName",
		Size:             "1g",
		Encryption:       "false",
		FileSystem:       "xfs",
		FormatOptions:    "-b 4096",
		ImportNotManaged: true,
	}
	publishInfo := &models.VolumePublishInfo{
		HostName:         "bar",
		HostIQN:          []string{"host_iqn"},
		TridentUUID:      "1234",
		VolumeAccessInfo: models.VolumeAccessInfo{PublishEnforcement: true},
		Unmanaged:        false,
	}

	dummyLun := &api.Lun{
		Comment:      "dummyLun",
		SerialNumber: "testSerialNumber",
	}

	mockAPI.EXPECT().LunList(ctx, "/vol/volumeName/lunName").Times(1).Return(api.Luns{api.Lun{Size: "1g", Name: "lunName", VolumeName: "volumeName"}}, nil)
	mockAPI.EXPECT().IgroupCreate(ctx, gomock.Any(), "iscsi", "linux").Return(nil)
	mockAPI.EXPECT().IscsiNodeGetNameRequest(ctx).Times(1).Return("node1", nil)
	mockAPI.EXPECT().IscsiInterfaceGet(ctx, gomock.Any()).Return([]string{"iscsi_if"}, nil).Times(1)
	mockAPI.EXPECT().LunGetFSType(ctx, "/vol/volumeName/lunName").Return("xfs", nil)
	mockAPI.EXPECT().LunGetByName(ctx, "/vol/volumeName/lunName").Return(dummyLun, nil)
	mockAPI.EXPECT().EnsureIgroupAdded(ctx, gomock.Any(), gomock.Any()).Times(1)
	mockAPI.EXPECT().EnsureLunMapped(ctx, gomock.Any(), gomock.Any()).Times(1).Return(1, nil)
	mockAPI.EXPECT().LunMapGetReportingNodes(ctx, gomock.Any(), gomock.Any()).Times(1).Return([]string{"node1"}, nil)
	mockAPI.EXPECT().GetSLMDataLifs(ctx, gomock.Any(), gomock.Any()).Times(1).Return([]string{"1.1.1.1"}, nil)

	result := d.Publish(ctx, volConfig, publishInfo)

	assert.NoError(t, result)
	assert.Equal(t, "/svm/SVM1/flexvol/volumeName/lun/lunName", volConfig.InternalID)
}

func TestOntapSanEconomyVolumePublishSLMError(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	d.helper = NewTestLUNHelper("storagePrefix_", tridentconfig.ContextCSI)
	d.ips = []string{"127.0.0.1"}
	d.Config.SANType = sa.ISCSI

	volConfig := &storage.VolumeConfig{
		InternalName:  "lunName",
		Size:          "1g",
		Encryption:    "false",
		FileSystem:    "xfs",
		FormatOptions: "-b 4096",
	}
	publishInfo := &models.VolumePublishInfo{
		HostName:         "bar",
		HostIQN:          []string{"host_iqn"},
		TridentUUID:      "1234",
		VolumeAccessInfo: models.VolumeAccessInfo{PublishEnforcement: true},
		Unmanaged:        false,
	}

	dummyLun := &api.Lun{
		Comment:      "dummyLun",
		SerialNumber: "testSerialNumber",
	}

	mockAPI.EXPECT().LunList(ctx,
		gomock.Any()).Times(1).Return(api.Luns{api.Lun{Size: "1g", Name: "lunName", VolumeName: "volumeName"}}, nil)
	mockAPI.EXPECT().IscsiNodeGetNameRequest(ctx).Times(1).Return("node1", nil)
	mockAPI.EXPECT().IscsiInterfaceGet(ctx, gomock.Any()).Return([]string{"iscsi_if"}, nil).Times(1)
	mockAPI.EXPECT().LunGetFSType(ctx, "/vol/volumeName/lunName").Return("xfs", nil)
	mockAPI.EXPECT().LunGetByName(ctx, "/vol/volumeName/lunName").Return(dummyLun, nil)
	mockAPI.EXPECT().EnsureIgroupAdded(ctx, gomock.Any(), gomock.Any()).Times(1)
	mockAPI.EXPECT().EnsureLunMapped(ctx, gomock.Any(), gomock.Any()).Times(1).Return(1, nil)
	mockAPI.EXPECT().LunMapGetReportingNodes(ctx, gomock.Any(), gomock.Any()).Times(1).Return([]string{"node1"}, nil)
	mockAPI.EXPECT().GetSLMDataLifs(ctx, gomock.Any(), gomock.Any()).Times(1).Return([]string{}, nil)

	result := d.Publish(ctx, volConfig, publishInfo)

	assert.Error(t, result)
}

func TestOntapSanEconomyVolumePublish_LUNDoesNotExist(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	d.helper = NewTestLUNHelper("storagePrefix_", tridentconfig.ContextCSI)
	d.ips = []string{"127.0.0.1"}
	volConfig := &storage.VolumeConfig{
		InternalName: "lunName",
		Size:         "1g",
		Encryption:   "false",
		FileSystem:   "xfs",
	}
	publishInfo := &models.VolumePublishInfo{
		HostName:         "bar",
		HostIQN:          []string{"host_iqn"},
		TridentUUID:      "1234",
		VolumeAccessInfo: models.VolumeAccessInfo{PublishEnforcement: true},
		Unmanaged:        false,
	}

	tests := []struct {
		message     string
		expectError bool
	}{
		{"volume does not exist", false},
		{"error checking for existing volume", true},
	}
	for _, test := range tests {
		t.Run(test.message, func(t *testing.T) {
			if test.expectError {
				mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(nil, errors.New(test.message))
			} else {
				mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(api.Luns{}, nil)
			}

			result := d.Publish(ctx, volConfig, publishInfo)

			assert.Error(t, result)
		})
	}
}

func TestOntapSanEconomyVolumePublish_GetISCSITargetInfoFailed(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	d.helper = NewTestLUNHelper("storagePrefix_", tridentconfig.ContextCSI)
	d.ips = []string{"127.0.0.1"}
	volConfig := &storage.VolumeConfig{
		InternalName: "lunName",
		Size:         "1g",
		Encryption:   "false",
		FileSystem:   "xfs",
	}
	publishInfo := &models.VolumePublishInfo{
		HostName:         "bar",
		HostIQN:          []string{"host_iqn"},
		TridentUUID:      "1234",
		VolumeAccessInfo: models.VolumeAccessInfo{PublishEnforcement: true},
		Unmanaged:        false,
	}

	mockAPI.EXPECT().LunList(ctx,
		gomock.Any()).Times(1).Return(api.Luns{api.Lun{Size: "1g", Name: "lunName", VolumeName: "volumeName"}}, nil)
	mockAPI.EXPECT().IscsiNodeGetNameRequest(ctx).Times(1).Return("", errors.New("failed to get name"))

	result := d.Publish(ctx, volConfig, publishInfo)

	assert.Error(t, result)
}

func TestOntapSanEconomyVolumeUnpublish_LegacyVolume(t *testing.T) {
	ctx := context.Background()
	originalContext := tridentconfig.CurrentDriverContext
	tridentconfig.CurrentDriverContext = tridentconfig.ContextCSI
	defer func() { tridentconfig.CurrentDriverContext = originalContext }()

	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)
	d := newTestOntapSanEcoDriver(t, ONTAPTEST_LOCALHOST, "0", ONTAPTEST_VSERVER_AGGR_NAME, true, nil, mockAPI)

	volConfig := &storage.VolumeConfig{
		InternalName: "lun0",
		AccessInfo:   models.VolumeAccessInfo{PublishEnforcement: false},
	}
	publishInfo := &models.VolumePublishInfo{
		HostName:         "bar",
		TridentUUID:      "1234",
		VolumeAccessInfo: models.VolumeAccessInfo{PublishEnforcement: false},
	}

	err := d.Unpublish(ctx, volConfig, publishInfo)

	assert.NoError(t, err)
}

func TestOntapSanEconomyVolumeUnpublish_LunListFails(t *testing.T) {
	ctx := context.Background()
	originalContext := tridentconfig.CurrentDriverContext
	tridentconfig.CurrentDriverContext = tridentconfig.ContextCSI
	defer func() { tridentconfig.CurrentDriverContext = originalContext }()

	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)
	d := newTestOntapSanEcoDriver(t, ONTAPTEST_LOCALHOST, "0", ONTAPTEST_VSERVER_AGGR_NAME, true, nil, mockAPI)
	d.helper = NewTestLUNHelper("", tridentconfig.ContextCSI)

	apiError := errors.New("api error")
	volumeName := "lun0"
	volConfig := &storage.VolumeConfig{
		InternalName: volumeName,
		AccessInfo:   models.VolumeAccessInfo{PublishEnforcement: true},
	}
	publishInfo := &models.VolumePublishInfo{
		HostName:         "bar",
		TridentUUID:      "1234",
		VolumeAccessInfo: models.VolumeAccessInfo{PublishEnforcement: true},
	}

	lunPathPattern := d.helper.GetLUNPathPattern(volumeName)
	mockAPI.EXPECT().LunList(ctx, lunPathPattern).Return(nil, apiError)

	err := d.Unpublish(ctx, volConfig, publishInfo)
	assert.Error(t, err)
}

func TestOntapSanEconomyVolumeUnpublish_LUNDoesNotExist(t *testing.T) {
	ctx := context.Background()
	originalContext := tridentconfig.CurrentDriverContext
	tridentconfig.CurrentDriverContext = tridentconfig.ContextCSI
	defer func() { tridentconfig.CurrentDriverContext = originalContext }()

	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)
	d := newTestOntapSanEcoDriver(t, ONTAPTEST_LOCALHOST, "0", ONTAPTEST_VSERVER_AGGR_NAME, true, nil, mockAPI)
	d.helper = NewTestLUNHelper("", tridentconfig.ContextCSI)
	volumeName := "lun0"
	volConfig := &storage.VolumeConfig{
		InternalName: volumeName,
		AccessInfo:   models.VolumeAccessInfo{PublishEnforcement: true},
	}
	publishInfo := &models.VolumePublishInfo{
		HostName:         "bar",
		TridentUUID:      "1234",
		VolumeAccessInfo: models.VolumeAccessInfo{PublishEnforcement: true},
	}

	lunPathPattern := d.helper.GetLUNPathPattern(volumeName)
	mockAPI.EXPECT().LunList(ctx, lunPathPattern).Return(nil, nil)

	err := d.Unpublish(ctx, volConfig, publishInfo)
	assert.Error(t, err)
}

func TestOntapSanEconomyVolumeUnpublish_LUNMapInfoFails(t *testing.T) {
	ctx := context.Background()
	originalContext := tridentconfig.CurrentDriverContext
	tridentconfig.CurrentDriverContext = tridentconfig.ContextCSI
	defer func() { tridentconfig.CurrentDriverContext = originalContext }()

	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)
	d := newTestOntapSanEcoDriver(t, ONTAPTEST_LOCALHOST, "0", ONTAPTEST_VSERVER_AGGR_NAME, true, nil, mockAPI)
	d.helper = NewTestLUNHelper("", tridentconfig.ContextCSI)

	apiError := errors.New("api error")
	volumeName := "lun0"
	bucketName := "bucket0"
	luns := api.Luns{
		{
			Name:       volumeName,
			VolumeName: bucketName,
		},
	}
	volConfig := &storage.VolumeConfig{
		InternalName: "lun0",
		AccessInfo:   models.VolumeAccessInfo{PublishEnforcement: true},
	}
	publishInfo := &models.VolumePublishInfo{
		HostName:         "bar",
		TridentUUID:      "1234",
		VolumeAccessInfo: models.VolumeAccessInfo{PublishEnforcement: true},
	}

	igroupName := getNodeSpecificIgroupName(publishInfo.HostName, publishInfo.TridentUUID)
	lunPath := d.helper.GetLUNPath(bucketName, volumeName)
	lunPathPattern := d.helper.GetLUNPathPattern(volumeName)

	mockAPI.EXPECT().LunList(ctx, lunPathPattern).Return(luns, nil)
	mockAPI.EXPECT().LunMapInfo(ctx, igroupName, lunPath).Return(0, apiError)

	err := d.Unpublish(ctx, volConfig, publishInfo)
	assert.Error(t, err)
}

func TestOntapSanEconomyVolumeUnpublish_IgroupListLUNsMappedFails(t *testing.T) {
	ctx := context.Background()
	originalContext := tridentconfig.CurrentDriverContext
	tridentconfig.CurrentDriverContext = tridentconfig.ContextCSI
	defer func() { tridentconfig.CurrentDriverContext = originalContext }()

	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)
	d := newTestOntapSanEcoDriver(t, ONTAPTEST_LOCALHOST, "0", ONTAPTEST_VSERVER_AGGR_NAME, true, nil, mockAPI)
	d.helper = NewTestLUNHelper("", tridentconfig.ContextCSI)

	apiError := errors.New("api error")
	volumeName := "lun0"
	bucketName := "bucket0"
	luns := api.Luns{
		{
			Name:       volumeName,
			VolumeName: bucketName,
		},
	}
	volConfig := &storage.VolumeConfig{
		InternalName: "lun0",
		AccessInfo:   models.VolumeAccessInfo{PublishEnforcement: true},
	}
	publishInfo := &models.VolumePublishInfo{
		HostName:         "bar",
		TridentUUID:      "1234",
		VolumeAccessInfo: models.VolumeAccessInfo{PublishEnforcement: true},
	}

	igroupName := getNodeSpecificIgroupName(publishInfo.HostName, publishInfo.TridentUUID)
	lunPath := d.helper.GetLUNPath(bucketName, volumeName)
	lunPathPattern := d.helper.GetLUNPathPattern(volumeName)

	mockAPI.EXPECT().LunList(ctx, lunPathPattern).Return(luns, nil)
	mockAPI.EXPECT().LunMapInfo(ctx, igroupName, lunPath).Return(0, nil)
	mockAPI.EXPECT().LunUnmap(ctx, igroupName, lunPath).Return(nil)
	mockAPI.EXPECT().IgroupListLUNsMapped(ctx, igroupName).Return(nil, apiError)

	err := d.Unpublish(ctx, volConfig, publishInfo)
	assert.Error(t, err)
}

func TestOntapSanEconomyVolumeUnpublish_IgroupDestroyFails(t *testing.T) {
	ctx := context.Background()
	originalContext := tridentconfig.CurrentDriverContext
	tridentconfig.CurrentDriverContext = tridentconfig.ContextCSI
	defer func() { tridentconfig.CurrentDriverContext = originalContext }()

	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)
	d := newTestOntapSanEcoDriver(t, ONTAPTEST_LOCALHOST, "0", ONTAPTEST_VSERVER_AGGR_NAME, true, nil, mockAPI)
	d.helper = NewTestLUNHelper("", tridentconfig.ContextCSI)

	apiError := errors.New("api error")
	volumeName := "lun0"
	bucketName := "bucket0"
	luns := api.Luns{
		{
			Name:       volumeName,
			VolumeName: bucketName,
		},
	}
	volConfig := &storage.VolumeConfig{
		InternalName: "lun0",
		AccessInfo:   models.VolumeAccessInfo{PublishEnforcement: true},
	}
	publishInfo := &models.VolumePublishInfo{
		HostName:         "bar",
		TridentUUID:      "1234",
		VolumeAccessInfo: models.VolumeAccessInfo{PublishEnforcement: true},
	}

	igroupName := getNodeSpecificIgroupName(publishInfo.HostName, publishInfo.TridentUUID)
	lunPath := d.helper.GetLUNPath(bucketName, volumeName)
	lunPathPattern := d.helper.GetLUNPathPattern(volumeName)

	mockAPI.EXPECT().LunList(ctx, lunPathPattern).Return(luns, nil)
	mockAPI.EXPECT().LunMapInfo(ctx, igroupName, lunPath).Return(0, nil)
	mockAPI.EXPECT().LunUnmap(ctx, igroupName, lunPath).Return(nil)
	mockAPI.EXPECT().IgroupListLUNsMapped(ctx, igroupName).Return(nil, nil)
	mockAPI.EXPECT().IgroupDestroy(ctx, igroupName).Return(apiError)

	err := d.Unpublish(ctx, volConfig, publishInfo)
	assert.Error(t, err)
}

func TestOntapSanEconomyVolumeUnpublishX(t *testing.T) {
	ctx := context.Background()
	originalContext := tridentconfig.CurrentDriverContext
	tridentconfig.CurrentDriverContext = tridentconfig.ContextCSI
	defer func() { tridentconfig.CurrentDriverContext = originalContext }()

	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)
	d := newTestOntapSanEcoDriver(t, ONTAPTEST_LOCALHOST, "0", ONTAPTEST_VSERVER_AGGR_NAME, true, nil, mockAPI)
	d.helper = NewTestLUNHelper("", tridentconfig.ContextCSI)

	volumeName := "lun0"
	bucketName := "bucket0"
	luns := api.Luns{
		{
			Name:       volumeName,
			VolumeName: bucketName,
		},
	}
	volConfig := &storage.VolumeConfig{
		InternalName: "lun0",
		InternalID:   "/svm/SVM1/flexvol/bucket0/lun/lun0",
		AccessInfo:   models.VolumeAccessInfo{PublishEnforcement: true},
	}
	publishInfo := &models.VolumePublishInfo{
		HostName:         "bar",
		TridentUUID:      "1234",
		VolumeAccessInfo: models.VolumeAccessInfo{PublishEnforcement: true},
	}

	igroupName := getNodeSpecificIgroupName(publishInfo.HostName, publishInfo.TridentUUID)
	lunPath := d.helper.GetLUNPath(bucketName, volumeName)

	mockAPI.EXPECT().LunList(ctx, "/vol/bucket0/lun0").Return(luns, nil)
	mockAPI.EXPECT().LunMapInfo(ctx, igroupName, lunPath).Return(0, nil)
	mockAPI.EXPECT().LunUnmap(ctx, igroupName, lunPath).Return(nil)
	mockAPI.EXPECT().IgroupListLUNsMapped(ctx, igroupName).Return(nil, nil)
	mockAPI.EXPECT().IgroupDestroy(ctx, igroupName).Return(nil)

	err := d.Unpublish(ctx, volConfig, publishInfo)
	assert.NoError(t, err)
}

func TestOntapSanEconomyVolumeUnpublish(t *testing.T) {
	ctx := context.Background()
	originalContext := tridentconfig.CurrentDriverContext
	tridentconfig.CurrentDriverContext = tridentconfig.ContextCSI
	defer func() { tridentconfig.CurrentDriverContext = originalContext }()

	apiError := errors.New("api error")
	volumeName := "lun0"
	bucketName := "bucket0"
	luns := api.Luns{
		{
			Name:       volumeName,
			VolumeName: bucketName,
		},
	}

	type args struct {
		publishEnforcement bool
	}

	tt := []struct {
		name       string
		args       args
		usePattern bool
		mocks      func(mockAPI *mockapi.MockOntapAPI, igroupName, lunPath, lunPathPattern string)
		wantErr    assert.ErrorAssertionFunc
	}{
		{
			name: "LUNDoesNotExist",
			args: args{publishEnforcement: true},
			mocks: func(mockAPI *mockapi.MockOntapAPI, igroupName, lunPath, lunPathPattern string) {
				mockAPI.EXPECT().LunList(ctx, lunPathPattern).Return(nil, nil)
			},
			wantErr: assert.Error,
		},
		{
			name:       "LUNMapInfoFails",
			args:       args{publishEnforcement: true},
			usePattern: true,
			mocks: func(mockAPI *mockapi.MockOntapAPI, igroupName, lunPath, lunPathPattern string) {
				mockAPI.EXPECT().LunList(ctx, lunPathPattern).Return(luns, nil)
				mockAPI.EXPECT().LunMapInfo(ctx, igroupName, lunPath).Return(0, apiError)
			},
			wantErr: assert.Error,
		},
		{
			name: "LUNUnmapFails",
			args: args{publishEnforcement: true},
			mocks: func(mockAPI *mockapi.MockOntapAPI, igroupName, lunPath, lunPathPattern string) {
				mockAPI.EXPECT().LunList(ctx, lunPathPattern).Return(luns, nil)
				mockAPI.EXPECT().LunMapInfo(ctx, igroupName, lunPath).Return(0, nil)
				mockAPI.EXPECT().LunUnmap(ctx, igroupName, lunPath).Return(apiError)
			},
			wantErr: assert.Error,
		},
		{
			name: "IgroupListLUNsMappedFails",
			args: args{publishEnforcement: true},
			mocks: func(mockAPI *mockapi.MockOntapAPI, igroupName, lunPath, lunPathPattern string) {
				mockAPI.EXPECT().LunList(ctx, lunPathPattern).Return(luns, nil)
				mockAPI.EXPECT().LunMapInfo(ctx, igroupName, lunPath).Return(0, nil)
				mockAPI.EXPECT().LunUnmap(ctx, igroupName, lunPath).Return(nil)
				mockAPI.EXPECT().IgroupListLUNsMapped(ctx, igroupName).Return(nil, apiError)
			},
			wantErr: assert.Error,
		},
		{
			name: "IgroupDestroyFails",
			args: args{publishEnforcement: true},
			mocks: func(mockAPI *mockapi.MockOntapAPI, igroupName, lunPath, lunPathPattern string) {
				mockAPI.EXPECT().LunList(ctx, lunPathPattern).Return(luns, nil)
				mockAPI.EXPECT().LunMapInfo(ctx, igroupName, lunPath).Return(0, nil)
				mockAPI.EXPECT().LunUnmap(ctx, igroupName, lunPath).Return(nil)
				mockAPI.EXPECT().IgroupListLUNsMapped(ctx, igroupName).Return(nil, nil)
				mockAPI.EXPECT().IgroupDestroy(ctx, igroupName).Return(apiError)
			},
			wantErr: assert.Error,
		},
		{
			name: "UnpublishSucceeds",
			args: args{publishEnforcement: true},
			mocks: func(mockAPI *mockapi.MockOntapAPI, igroupName, lunPath, lunPathPattern string) {
				mockAPI.EXPECT().LunList(ctx, lunPathPattern).Return(luns, nil)
				mockAPI.EXPECT().LunMapInfo(ctx, igroupName, lunPath).Return(0, nil)
				mockAPI.EXPECT().LunUnmap(ctx, igroupName, lunPath).Return(nil)
				mockAPI.EXPECT().IgroupListLUNsMapped(ctx, igroupName).Return(nil, nil)
				mockAPI.EXPECT().IgroupDestroy(ctx, igroupName).Return(nil)
			},
			wantErr: assert.NoError,
		},
	}
	for _, tr := range tt {
		t.Run(tr.name, func(t *testing.T) {
			volConfig := &storage.VolumeConfig{
				InternalName: volumeName,
				AccessInfo:   models.VolumeAccessInfo{PublishEnforcement: tr.args.publishEnforcement},
			}

			publishInfo := &models.VolumePublishInfo{
				HostName:         "bar",
				TridentUUID:      "1234",
				VolumeAccessInfo: models.VolumeAccessInfo{PublishEnforcement: tr.args.publishEnforcement},
			}

			mockCtrl := gomock.NewController(t)
			mockAPI := mockapi.NewMockOntapAPI(mockCtrl)
			mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
			mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)
			d := newTestOntapSanEcoDriver(t, ONTAPTEST_LOCALHOST, "0", ONTAPTEST_VSERVER_AGGR_NAME, true, nil, mockAPI)
			d.API = mockAPI
			d.helper = NewTestLUNHelper("", tridentconfig.ContextCSI)

			igroupName := getNodeSpecificIgroupName(publishInfo.HostName, publishInfo.TridentUUID)
			lunPath := d.helper.GetLUNPath(bucketName, volumeName)
			lunPathPattern := d.helper.GetLUNPathPattern(volumeName)

			tr.mocks(mockAPI, igroupName, lunPath, lunPathPattern)

			err := d.Unpublish(ctx, volConfig, publishInfo)
			if !tr.wantErr(t, err, "Unexpected Result") {
				return
			}
		})
	}
}

func TestDriverCanSnapshot(t *testing.T) {
	vserverAdminHost := ONTAPTEST_LOCALHOST
	vserverAdminPort := "0"
	vserverAggrName := ONTAPTEST_VSERVER_AGGR_NAME
	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)
	d := newTestOntapSanEcoDriver(t, vserverAdminHost, vserverAdminPort, vserverAggrName, false, nil, mockAPI)

	result := d.CanSnapshot(ctx, nil, nil)

	assert.NoError(t, result)
}

func TestOntapSanEconomyGetSnapshot(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	d.helper = NewTestLUNHelper("storagePrefix_", tridentconfig.ContextCSI)
	d.ips = []string{"127.0.0.1"}
	snapConfig := &storage.SnapshotConfig{
		InternalName:       "lunName",
		VolumeName:         "volumeName",
		Name:               "lunName",
		VolumeInternalName: "volumeName",
	}

	mockAPI.EXPECT().LunList(ctx,
		gomock.Any()).Times(1).Return(api.Luns{
		api.Lun{
			Size:       "1g",
			Name:       "volumeName_snapshot_lunName",
			VolumeName: "volumeName",
		},
	},
		nil)
	mockAPI.EXPECT().LunGetByName(ctx, gomock.Any()).Times(1).Return(&api.Lun{Size: "1073741824"}, nil)

	snap, err := d.GetSnapshot(ctx, snapConfig, nil)

	assert.NoError(t, err, "Error is not nil")
	assert.NotNil(t, snap, "snapshot is nil")
}

func TestOntapSanEconomyGetSnapshots(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	d.helper = NewTestLUNHelper("storagePrefix_", tridentconfig.ContextCSI)
	d.ips = []string{"127.0.0.1"}
	volConfig := &storage.VolumeConfig{
		Name:         "vol1",
		InternalName: "storagePrefix_vol1",
		Size:         "1g",
		Encryption:   "false",
		FileSystem:   "xfs",
	}
	sourceLun := api.Lun{
		Size: "1073741824", Name: "/vol/volumeName/storagePrefix_vol1", VolumeName: "volumeName",
	}
	snapLun := api.Lun{
		Size: "1073741824", Name: "/vol/volumeName/storagePrefix_vol1_snapshot_mySnap", VolumeName: "volumeName",
	}

	mockAPI.EXPECT().LunList(ctx, "/vol/*/storagePrefix_vol1").Times(1).Return(api.Luns{sourceLun}, nil)
	mockAPI.EXPECT().LunList(ctx, "/vol/*/storagePrefix_vol1_snapshot_*").Times(1).Return(api.Luns{snapLun}, nil)

	snaps, err := d.GetSnapshots(ctx, volConfig)

	assert.NoError(t, err)
	assert.Len(t, snaps, 1)
	assert.Equal(t, "mySnap", snaps[0].Config.Name)
	assert.Equal(t, "mySnap", snaps[0].Config.InternalName)
	assert.Equal(t, "vol1", snaps[0].Config.VolumeName)
	assert.Equal(t, "storagePrefix_vol1", snaps[0].Config.VolumeInternalName)
	assert.Equal(t, int64(1073741824), snaps[0].SizeBytes)
}

// TestOntapSanEconomyGetSnapshots_NameTemplateVolume covers a LUN whose internal name comes from a nameTemplate and
// therefore does not start with the configured storage prefix. Its snapshots must still be enumerated.
func TestOntapSanEconomyGetSnapshots_NameTemplateVolume(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	d.helper = NewTestLUNHelper("storagePrefix_", tridentconfig.ContextCSI)
	d.ips = []string{"127.0.0.1"}
	volConfig := &storage.VolumeConfig{
		Name:         "pvc-ff297a18-921a-4435-b679-c3fea351f92c",
		InternalName: "trident_test_vol1",
		Size:         "1g",
		Encryption:   "false",
		FileSystem:   "xfs",
	}
	sourceLun := api.Lun{
		Size: "1073741824", Name: "/vol/volumeName/trident_test_vol1", VolumeName: "volumeName",
	}
	snapLun := api.Lun{
		Size: "1073741824", Name: "/vol/volumeName/trident_test_vol1_snapshot_mySnap", VolumeName: "volumeName",
	}

	mockAPI.EXPECT().LunList(ctx, "/vol/*/trident_test_vol1").Times(1).Return(api.Luns{sourceLun}, nil)
	mockAPI.EXPECT().LunList(ctx, "/vol/*/trident_test_vol1_snapshot_*").Times(1).Return(api.Luns{snapLun}, nil)

	snaps, err := d.GetSnapshots(ctx, volConfig)

	assert.NoError(t, err)
	assert.Len(t, snaps, 1)
	assert.Equal(t, "mySnap", snaps[0].Config.Name)
	assert.Equal(t, "trident_test_vol1", snaps[0].Config.VolumeInternalName)
}

// TestOntapSanEconomyGetSnapshots_OtherVolumesExcluded ensures LUNs that are not snapshots of the requested volume
// are skipped even when ONTAP returns them for the snapshot path pattern.
func TestOntapSanEconomyGetSnapshots_OtherVolumesExcluded(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	d.helper = NewTestLUNHelper("storagePrefix_", tridentconfig.ContextCSI)
	d.ips = []string{"127.0.0.1"}
	volConfig := &storage.VolumeConfig{
		Name:         "vol1",
		InternalName: "storagePrefix_vol1",
		Size:         "1g",
		Encryption:   "false",
		FileSystem:   "xfs",
	}
	sourceLun := api.Lun{
		Size: "1073741824", Name: "/vol/volumeName/storagePrefix_vol1", VolumeName: "volumeName",
	}
	snapLuns := api.Luns{
		{Size: "1073741824", Name: "/vol/volumeName/storagePrefix_vol1_snapshot_mySnap", VolumeName: "volumeName"},
		{Size: "1073741824", Name: "/vol/volumeName/storagePrefix_vol10_snapshot_mySnap", VolumeName: "volumeName"},
		{Size: "1073741824", Name: "/vol/volumeName/storagePrefix_vol2_snapshot_mySnap", VolumeName: "volumeName"},
		{Size: "1073741824", Name: "/vol/volumeName/storagePrefix_vol1", VolumeName: "volumeName"},
	}

	mockAPI.EXPECT().LunList(ctx, "/vol/*/storagePrefix_vol1").Times(1).Return(api.Luns{sourceLun}, nil)
	mockAPI.EXPECT().LunList(ctx, "/vol/*/storagePrefix_vol1_snapshot_*").Times(1).Return(snapLuns, nil)

	snaps, err := d.GetSnapshots(ctx, volConfig)

	assert.NoError(t, err)
	assert.Len(t, snaps, 1)
	assert.Equal(t, "mySnap", snaps[0].Config.Name)
	assert.Equal(t, "storagePrefix_vol1", snaps[0].Config.VolumeInternalName)
}

func TestOntapSanEconomyGetSnapshots_LUNDoesNotExist(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	d.helper = NewTestLUNHelper("storagePrefix_", tridentconfig.ContextCSI)
	d.ips = []string{"127.0.0.1"}
	volConfig := &storage.VolumeConfig{
		InternalName: "lunName",
		Size:         "1g",
		Encryption:   "false",
		FileSystem:   "xfs",
	}

	tests := []struct {
		message     string
		expectError bool
	}{
		{"volume does not exist", false},
		{"error checking for existing volume", true},
	}
	for _, test := range tests {
		t.Run(test.message, func(t *testing.T) {
			if test.expectError {
				mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(nil, errors.New(test.message))
			} else {
				mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(api.Luns{}, nil)
			}

			snaps, err := d.GetSnapshots(ctx, volConfig)

			assert.Error(t, err, "Error is not nil")
			assert.Nil(t, snaps, "snapshots are nil")
		})
	}
}

func getStructsForSnapshotCreate() (string, *storage.SnapshotConfig, string, api.Lun, api.Lun) {
	storagePrefix := "storagePrefix"

	snapConfig := &storage.SnapshotConfig{
		InternalName:       "snapshot-00c6b55c-afeb-4657-b86e-156d66c0c9fc",
		VolumeName:         "pvc-ff297a18-921a-4435-b679-c3fea351f92c",
		Name:               "snapshot-00c6b55c-afeb-4657-b86e-156d66c0c9fc",
		VolumeInternalName: "storagePrefix_pvc_ff297a18_921a_4435_b679_c3fea351f92c",
	}

	bucketVol := "trident_lun_pool_storagePrefix_MGURDMZTKA"

	sourceLun := api.Lun{
		Size:       "1073741824",
		Name:       "/vol/trident_lun_pool_storagePrefix_MGURDMZTKA/storagePrefix_pvc_ff297a18_921a_4435_b679_c3fea351f92c",
		VolumeName: "trident_lun_pool_storagePrefix_MGURDMZTKA",
	}
	snapLun := api.Lun{
		Size:       "1073741824",
		Name:       "/vol/trident_lun_pool_storagePrefix_MGURDMZTKA/storagePrefix_pvc_ff297a18_921a_4435_b679_c3fea351f92c_snapshot_snapshot_00c6b55c_afeb_4657_b86e_156d66c0c9fc",
		VolumeName: "trident_lun_pool_storagePrefix_MGURDMZTKA",
	}
	return storagePrefix, snapConfig, bucketVol, sourceLun, snapLun
}

// expectEconomySnapLUNClone mocks the ONTAP calls CreateSnapshot makes from the source LUN lookup through the
// snap-LUN clone creation and the ensuing flexvol resize. The caller must additionally expect the LunGetByName of
// the snap-LUN path that CreateSnapshot uses to read the new snap-LUN back; declaring it after this helper keeps it
// distinct from the identical read that WaitForLunToExist performs here.
func expectEconomySnapLUNClone(
	mockAPI *mockapi.MockOntapAPI, flexvolPrefix, bucketVol, internalVolumeName, snapLunName string,
	sourceLun, snapLun api.Lun,
) {
	lunPath := GetLUNPathEconomy(bucketVol, internalVolumeName)

	mockAPI.EXPECT().LunList(ctx, lunPath).Return(api.Luns{sourceLun}, nil)
	mockAPI.EXPECT().LunGetByName(ctx, lunPath).Return(&sourceLun, nil)
	mockAPI.EXPECT().LunList(ctx, fmt.Sprintf("/vol/%s*/%s", flexvolPrefix, snapLunName)).Return(nil, nil)
	mockAPI.EXPECT().LunList(ctx, fmt.Sprintf("/vol/%s*/%s", flexvolPrefix, internalVolumeName)).
		Return(api.Luns{sourceLun}, nil)
	mockAPI.EXPECT().LunGetByName(ctx, lunPath).Return(&sourceLun, nil)
	mockAPI.EXPECT().LunCloneCreate(ctx, bucketVol, internalVolumeName, snapLunName,
		api.QosPolicyGroup{}).Return(nil)
	mockAPI.EXPECT().LunGetByName(ctx, GetLUNPathEconomy(bucketVol, snapLunName)).Return(&snapLun, nil)
	mockAPI.EXPECT().VolumeInfo(ctx, bucketVol).Return(&api.Volume{}, nil)
	mockAPI.EXPECT().LunList(ctx, economyFlexvolLUNListPath(bucketVol)).Return(api.Luns{sourceLun, snapLun}, nil)
	mockAPI.EXPECT().VolumeSetSize(ctx, bucketVol, gomock.Any()).Return(nil)
}

// TestOntapSanEconomyCreateSnapshot asserts that the created snapshot reports the creation time of the new snap-LUN,
// read back by its exact path. Every expectation below matches an exact LUN path, so a snapshot path pattern lookup
// (which could return an unrelated snap-LUN's creation time) would fail the test.
func TestOntapSanEconomyCreateSnapshot(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	d.helper = NewTestLUNHelper("storagePrefix_", tridentconfig.ContextCSI)

	storagePrefix, snapConfig, bucketVol, sourceLun, snapLun := getStructsForSnapshotCreate()
	d.flexvolNamePrefix = storagePrefix
	snapLun.CreateTime = "2026-01-02T03:04:05Z"

	snapLunName := d.helper.GetSnapshotName(snapConfig.VolumeInternalName, snapConfig.InternalName)
	sourceVolConfig := &storage.VolumeConfig{
		InternalName: snapConfig.VolumeInternalName,
		InternalID:   d.CreateLUNInternalID("SVM1", bucketVol, snapConfig.VolumeInternalName),
	}

	expectEconomySnapLUNClone(mockAPI, storagePrefix, bucketVol, snapConfig.VolumeInternalName, snapLunName,
		sourceLun, snapLun)
	mockAPI.EXPECT().LunGetByName(ctx, GetLUNPathEconomy(bucketVol, snapLunName)).Return(&snapLun, nil)

	snap, err := d.CreateSnapshot(ctx, snapConfig, sourceVolConfig)

	assert.NoError(t, err, "Error is not nil")
	assert.NotNil(t, snap, "snapshots are nil")
	assert.Equal(t, snapConfig, snap.Config)
	assert.Equal(t, "2026-01-02T03:04:05Z", snap.Created)
	assert.Equal(t, int64(1073741824), snap.SizeBytes)
	assert.Equal(t, storage.SnapshotStateOnline, snap.State)
}

// TestOntapSanEconomyCreateSnapshot_NameTemplateVolume covers a LUN whose internal name comes from a nameTemplate
// and so does not start with the configured storage prefix. Its snapshot must still be created and returned.
func TestOntapSanEconomyCreateSnapshot_NameTemplateVolume(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	d.helper = NewTestLUNHelper("storagePrefix_", tridentconfig.ContextCSI)

	storagePrefix := "storagePrefix"
	d.flexvolNamePrefix = storagePrefix
	bucketVol := "storagePrefix_lun_pool_MGURDMZTKA"
	internalVolumeName := "trident_test_pvc_ff297a18"
	snapConfig := &storage.SnapshotConfig{
		InternalName:       "snapshot-00c6b55c-afeb-4657-b86e-156d66c0c9fc",
		Name:               "snapshot-00c6b55c-afeb-4657-b86e-156d66c0c9fc",
		VolumeName:         "pvc-ff297a18-921a-4435-b679-c3fea351f92c",
		VolumeInternalName: internalVolumeName,
	}
	snapLunName := d.helper.GetSnapshotName(internalVolumeName, snapConfig.InternalName)
	sourceLun := api.Lun{
		Size:       "1073741824",
		Name:       GetLUNPathEconomy(bucketVol, internalVolumeName),
		VolumeName: bucketVol,
	}
	snapLun := api.Lun{
		Size:       "1073741824",
		Name:       GetLUNPathEconomy(bucketVol, snapLunName),
		VolumeName: bucketVol,
		CreateTime: "2026-01-02T03:04:05Z",
	}
	sourceVolConfig := &storage.VolumeConfig{
		InternalName: internalVolumeName,
		InternalID:   d.CreateLUNInternalID("SVM1", bucketVol, internalVolumeName),
	}

	expectEconomySnapLUNClone(mockAPI, storagePrefix, bucketVol, internalVolumeName, snapLunName, sourceLun, snapLun)
	mockAPI.EXPECT().LunGetByName(ctx, GetLUNPathEconomy(bucketVol, snapLunName)).Return(&snapLun, nil)

	snap, err := d.CreateSnapshot(ctx, snapConfig, sourceVolConfig)

	assert.NoError(t, err)
	assert.NotNil(t, snap)
	assert.Equal(t, "2026-01-02T03:04:05Z", snap.Created)
	assert.Equal(t, int64(1073741824), snap.SizeBytes)
}

func TestOntapSanEconomyCreateSnapshot_LUNDoesNotExist(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	d.helper = NewTestLUNHelper("storagePrefix_", tridentconfig.ContextCSI)

	storagePrefix, snapConfig, _, _, _ := getStructsForSnapshotCreate()
	d.flexvolNamePrefix = storagePrefix

	tests := []struct {
		message     string
		expectError bool
	}{
		{"volume does not exist", false},
		{"error checking for existing volume", true},
	}
	for _, test := range tests {
		t.Run(test.message, func(t *testing.T) {
			if test.expectError {
				mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(nil, errors.New(test.message))
			} else {
				mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(api.Luns{}, nil)
			}

			snap, err := d.CreateSnapshot(ctx, snapConfig, &storage.VolumeConfig{})

			assert.Error(t, err)
			assert.Nil(t, snap)
		})
	}
}

func TestOntapSanEconomyCreateSnapshot_LUNCreateCloneFailed(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	d.helper = NewTestLUNHelper("storagePrefix_", tridentconfig.ContextCSI)

	storagePrefix, snapConfig, _, sourceLun, _ := getStructsForSnapshotCreate()
	d.flexvolNamePrefix = storagePrefix

	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return([]api.Lun{sourceLun}, nil).Times(1)
	mockAPI.EXPECT().LunGetByName(ctx, gomock.Any()).Times(1).Return(&sourceLun, nil)
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(nil, nil)
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return([]api.Lun{sourceLun}, nil).Times(1)
	mockAPI.EXPECT().LunGetByName(ctx, gomock.Any()).Return(&sourceLun, nil)
	mockAPI.EXPECT().LunCloneCreate(ctx, gomock.Any(), gomock.Any(), gomock.Any(),
		api.QosPolicyGroup{}).Return(errors.New("failed to create lun clone"))

	snap, err := d.CreateSnapshot(ctx, snapConfig, &storage.VolumeConfig{})

	assert.Error(t, err)
	assert.Nil(t, snap)
}

func TestOntapSanEconomyCreateSnapshot_LUNGetByNameFailed(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	d.helper = NewTestLUNHelper("storagePrefix_", tridentconfig.ContextCSI)

	storagePrefix, snapConfig, _, sourceLun, _ := getStructsForSnapshotCreate()
	d.flexvolNamePrefix = storagePrefix

	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return([]api.Lun{sourceLun}, nil).Times(1)
	mockAPI.EXPECT().LunGetByName(ctx, gomock.Any()).Return(nil, errors.New("failed to fetch lun"))

	snap, err := d.CreateSnapshot(ctx, snapConfig, &storage.VolumeConfig{})

	assert.Error(t, err)
	assert.Nil(t, snap, "snapshots are nil")
}

func TestOntapSanEconomyCreateSnapshot_CreateLUNClone_LUNDoesNotExist(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	d.helper = NewTestLUNHelper("storagePrefix_", tridentconfig.ContextCSI)
	d.flexvolNamePrefix = "storagePrefix"
	sourceLun := api.Lun{
		Size:       "1073741824",
		Name:       "/vol/trident_lun_pool_storagePrefix_MGURDMZTKA/storagePrefix_pvc_ff297a18_921a_4435_b679_c3fea351f92c",
		VolumeName: "trident_lun_pool_storagePrefix_MGURDMZTKA",
	}
	d.Config.CommonStorageDriverConfig.DebugTraceFlags["method"] = true
	policy := api.QosPolicyGroup{}

	tests := []struct {
		message     string
		expectError bool
	}{
		{"error fetching info", true},
		{"no luns found", false},
	}
	for _, test := range tests {
		t.Run(test.message, func(t *testing.T) {
			if test.expectError {
				mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(nil, errors.New(test.message))
			} else {
				mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return([]api.Lun{sourceLun}, nil)
			}

			internalID, result := d.createLUNClone(ctx, "storagePrefix_pvc_ff297a18_921a_4435_b679_c3fea351f92c",
				"source", "snap", &d.Config, mockAPI, "storagePrefix", true, policy)

			assert.Equal(t, "", internalID)
			assert.Error(t, result)
		})
	}
}

func TestOntapSanEconomyCreateSnapshot_CreateLUNClone_LUNCreatedFromSnapshot(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	d.helper = NewTestLUNHelper("storagePrefix_", tridentconfig.ContextCSI)
	d.flexvolNamePrefix = "storagePrefix"
	d.Config.CommonStorageDriverConfig.DebugTraceFlags["method"] = true
	policy := api.QosPolicyGroup{}

	tests := []struct {
		message     string
		expectError bool
	}{
		{"error fetching info", true},
		{"no luns found", false},
	}
	for _, test := range tests {
		t.Run(test.message, func(t *testing.T) {
			mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(nil, nil)
			if test.expectError {
				mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(nil, errors.New(test.message))
			} else {
				mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(nil, nil)
			}

			internalID, result := d.createLUNClone(ctx, "lun_storagePrefix_vol1", "source", "snap", &d.Config, mockAPI,
				"storagePrefix", true, policy)

			assert.Equal(t, "", internalID)
			assert.Error(t, result)
		})
	}
}

func TestOntapSanEconomyCreateSnapshot_CreateLUNClone_LUNCloneCreateFailed(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	d.helper = NewTestLUNHelper("storagePrefix_", tridentconfig.ContextCSI)
	d.flexvolNamePrefix = "storagePrefix"
	sourceLun := api.Lun{
		Size:       "1073741824",
		Name:       "/vol/trident_lun_pool_storagePrefix_MGURDMZTKA/storagePrefix_pvc_ff297a18_921a_4435_b679_c3fea351f92c_snapshot_snapshot_00c6b55c_afeb_4657_b86e_156d66c0c9fc",
		VolumeName: "trident_lun_pool_storagePrefix_MGURDMZTKA",
	}
	d.Config.CommonStorageDriverConfig.DebugTraceFlags["method"] = true
	policy := api.QosPolicyGroup{}

	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(nil, nil)
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return([]api.Lun{sourceLun}, nil)
	mockAPI.EXPECT().LunGetByName(ctx, gomock.Any()).Times(1).Return(&sourceLun, nil)
	mockAPI.EXPECT().LunCloneCreate(ctx, gomock.Any(), gomock.Any(), gomock.Any(),
		api.QosPolicyGroup{}).Return(errors.New("failed to create lun clone"))

	internalID, result := d.createLUNClone(ctx,
		"storagePrefix_pvc_ff297a18_921a_4435_b679_c3fea351f92c_snapshot_snapshot_e753e1a5-e57b-4f94-adbc-22f7c05e2121",
		"storagePrefix_pvc_ff297a18_921a_4435_b679_c3fea351f92c", "snapshot-00c6b55c-afeb-4657-b86e-156d66c0c9fc",
		&d.Config, mockAPI, "storagePrefix", true, policy)

	assert.Equal(t, "", internalID)
	assert.Error(t, result)
}

// TestOntapSanEconomyCreateSnapshot_SnapLUNGetFailed covers a failure reading the new snap-LUN back by its path.
func TestOntapSanEconomyCreateSnapshot_SnapLUNGetFailed(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	d.helper = NewTestLUNHelper("storagePrefix_", tridentconfig.ContextCSI)

	storagePrefix, snapConfig, bucketVol, sourceLun, snapLun := getStructsForSnapshotCreate()
	d.flexvolNamePrefix = storagePrefix

	snapLunName := d.helper.GetSnapshotName(snapConfig.VolumeInternalName, snapConfig.InternalName)
	sourceVolConfig := &storage.VolumeConfig{
		InternalName: snapConfig.VolumeInternalName,
		InternalID:   d.CreateLUNInternalID("SVM1", bucketVol, snapConfig.VolumeInternalName),
	}

	expectEconomySnapLUNClone(mockAPI, storagePrefix, bucketVol, snapConfig.VolumeInternalName, snapLunName,
		sourceLun, snapLun)
	mockAPI.EXPECT().LunGetByName(ctx, GetLUNPathEconomy(bucketVol, snapLunName)).
		Return(nil, errors.New("failed to fetch lun"))

	snap, err := d.CreateSnapshot(ctx, snapConfig, sourceVolConfig)

	assert.Error(t, err)
	assert.Nil(t, snap, "snapshots are nil")
}

// TestOntapSanEconomyCreateSnapshot_SnapshotNotFound covers ONTAP reporting no snap-LUN at the expected path.
func TestOntapSanEconomyCreateSnapshot_SnapshotNotFound(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	d.helper = NewTestLUNHelper("storagePrefix_", tridentconfig.ContextCSI)

	storagePrefix, snapConfig, bucketVol, sourceLun, snapLun := getStructsForSnapshotCreate()
	d.flexvolNamePrefix = storagePrefix

	snapLunName := d.helper.GetSnapshotName(snapConfig.VolumeInternalName, snapConfig.InternalName)
	sourceVolConfig := &storage.VolumeConfig{
		InternalName: snapConfig.VolumeInternalName,
		InternalID:   d.CreateLUNInternalID("SVM1", bucketVol, snapConfig.VolumeInternalName),
	}

	expectEconomySnapLUNClone(mockAPI, storagePrefix, bucketVol, snapConfig.VolumeInternalName, snapLunName,
		sourceLun, snapLun)
	mockAPI.EXPECT().LunGetByName(ctx, GetLUNPathEconomy(bucketVol, snapLunName)).Return(nil, nil)

	snap, err := d.CreateSnapshot(ctx, snapConfig, sourceVolConfig)

	assert.Error(t, err)
	assert.Nil(t, snap, "snapshots are nil")
}

// TestOntapSanEconomyCreateSnapshot_InvalidSize covers a source LUN whose reported size cannot be represented as a
// positive int64. The clone succeeds first, so the size is only rejected when the snapshot is assembled.
func TestOntapSanEconomyCreateSnapshot_InvalidSize(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	d.helper = NewTestLUNHelper("storagePrefix_", tridentconfig.ContextCSI)

	storagePrefix, snapConfig, bucketVol, sourceLun, snapLun := getStructsForSnapshotCreate()
	d.flexvolNamePrefix = storagePrefix

	internalVolumeName := snapConfig.VolumeInternalName
	snapLunName := d.helper.GetSnapshotName(internalVolumeName, snapConfig.InternalName)
	lunPath := GetLUNPathEconomy(bucketVol, internalVolumeName)
	oversizedLun := sourceLun
	oversizedLun.Size = "18446744073709551615"
	sourceVolConfig := &storage.VolumeConfig{
		InternalName: internalVolumeName,
		InternalID:   d.CreateLUNInternalID("SVM1", bucketVol, internalVolumeName),
	}

	mockAPI.EXPECT().LunList(ctx, lunPath).Return(api.Luns{sourceLun}, nil)
	mockAPI.EXPECT().LunGetByName(ctx, lunPath).Return(&oversizedLun, nil)
	mockAPI.EXPECT().LunList(ctx, fmt.Sprintf("/vol/%s*/%s", storagePrefix, snapLunName)).Return(nil, nil)
	mockAPI.EXPECT().LunList(ctx, fmt.Sprintf("/vol/%s*/%s", storagePrefix, internalVolumeName)).
		Return(api.Luns{sourceLun}, nil)
	mockAPI.EXPECT().LunGetByName(ctx, lunPath).Return(&sourceLun, nil)
	mockAPI.EXPECT().LunCloneCreate(ctx, bucketVol, internalVolumeName, snapLunName,
		api.QosPolicyGroup{}).Return(nil)
	mockAPI.EXPECT().LunGetByName(ctx, GetLUNPathEconomy(bucketVol, snapLunName)).Return(&snapLun, nil).Times(2)
	mockAPI.EXPECT().VolumeInfo(ctx, bucketVol).Return(&api.Volume{}, nil)
	mockAPI.EXPECT().LunList(ctx, economyFlexvolLUNListPath(bucketVol)).Return(api.Luns{sourceLun, snapLun}, nil)
	mockAPI.EXPECT().VolumeSetSize(ctx, bucketVol, gomock.Any()).Return(nil)

	snap, err := d.CreateSnapshot(ctx, snapConfig, sourceVolConfig)

	assert.Error(t, err)
	assert.Nil(t, snap, "snapshots are nil")
}

func getStructsForSnapshotRestore() (
	*storage.SnapshotConfig, string, api.Lun, string, string, api.Lun, string, api.Lun, string,
) {
	snapConfig := &storage.SnapshotConfig{
		InternalName:       "snapshot-00c6b55c-afeb-4657-b86e-156d66c0c9fc",
		VolumeName:         "pvc-ff297a18-921a-4435-b679-c3fea351f92c",
		Name:               "snapshot-00c6b55c-afeb-4657-b86e-156d66c0c9fc",
		VolumeInternalName: "storagePrefix_pvc_ff297a18_921a_4435_b679_c3fea351f92c",
	}

	bucketVol := "trident_lun_pool_storagePrefix_MGURDMZTKA"

	qosPolicy := api.QosPolicyGroup{
		Name: "extreme",
		Kind: api.QosPolicyGroupKind,
	}

	lun := api.Lun{
		Size:       "1073741824",
		Name:       "storagePrefix_pvc_ff297a18_921a_4435_b679_c3fea351f92c",
		VolumeName: "trident_lun_pool_storagePrefix_MGURDMZTKA",
		Qos:        qosPolicy,
	}
	volLunPath := "/vol/trident_lun_pool_storagePrefix_MGURDMZTKA/storagePrefix_pvc_ff297a18_921a_4435_b679_c3fea351f92c"
	tempVolLunPath := volLunPath + "_original"

	snapLun := api.Lun{
		Size:       "1073741824",
		Name:       "storagePrefix_pvc_ff297a18_921a_4435_b679_c3fea351f92c_snapshot_snapshot_00c6b55c_afeb_4657_b86e_156d66c0c9fc",
		VolumeName: "trident_lun_pool_storagePrefix_MGURDMZTKA",
		Qos:        qosPolicy,
	}
	snapLunPath := "/vol/trident_lun_pool_storagePrefix_MGURDMZTKA/storagePrefix_pvc_ff297a18_921a_4435_b679_c3fea351f92c_snapshot_snapshot_00c6b55c_afeb_4657_b86e_156d66c0c9fc"

	snapLunCopy := api.Lun{
		Size:       "1073741824",
		Name:       "storagePrefix_pvc_ff297a18_921a_4435_b679_c3fea351f92c_snapshot_snapshot_00c6b55c_afeb_4657_b86e_156d66c0c9fc_copy",
		VolumeName: "trident_lun_pool_storagePrefix_MGURDMZTKA",
		Qos:        qosPolicy,
	}
	snapLunCopyPath := "/vol/trident_lun_pool_storagePrefix_MGURDMZTKA/storagePrefix_pvc_ff297a18_921a_4435_b679_c3fea351f92c_snapshot_snapshot_00c6b55c_afeb_4657_b86e_156d66c0c9fc_copy"

	return snapConfig, bucketVol, lun, volLunPath, tempVolLunPath, snapLun, snapLunPath, snapLunCopy, snapLunCopyPath
}

func TestOntapSanEconomyVolumeRestoreSnapshot(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)

	snapConfig, bucketVol, lun, volLunPath, tempVolLunPath, snapLun, snapLunPath, snapLunCopy, snapLunCopyPath := getStructsForSnapshotRestore()

	// Preliminary check for volLun
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(1).Return(api.Luns{lun}, nil)
	// Re-validation check for volLun (after lock)
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(1).Return(api.Luns{lun}, nil)
	// Check for snapLun
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(1).Return(api.Luns{snapLun}, nil)
	// Check for snapLunCopy (doesn't exist)
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(1).Return(api.Luns{}, nil)
	mockAPI.EXPECT().LunGetByName(ctx, snapLunPath).Times(1).Return(&snapLun, nil)
	mockAPI.EXPECT().LunCloneCreate(ctx, bucketVol, snapLun.Name, snapLunCopy.Name, snapLun.Qos).Times(1).Return(nil)
	mockAPI.EXPECT().LunRename(ctx, volLunPath, tempVolLunPath).Times(1).Return(nil)
	mockAPI.EXPECT().LunRename(ctx, snapLunCopyPath, volLunPath).Times(1).Return(nil)
	mockAPI.EXPECT().LunListIgroupsMapped(ctx, tempVolLunPath).Times(1).Return([]string{}, nil)
	mockAPI.EXPECT().LunDestroy(ctx, tempVolLunPath, false).Times(1).Return(nil)

	result := d.RestoreSnapshot(ctx, snapConfig, &storage.VolumeConfig{})

	assert.NoError(t, result)
}

func TestOntapSanEconomyVolumeRestoreSnapshot_InternalID(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)

	snapConfig, bucketVol, lun, volLunPath, tempVolLunPath, snapLun, snapLunPath, snapLunCopy, snapLunCopyPath := getStructsForSnapshotRestore()

	sourceVolConfig := &storage.VolumeConfig{
		InternalName: snapConfig.VolumeInternalName,
		InternalID:   d.CreateLUNInternalID("SVM1", bucketVol, snapConfig.VolumeInternalName),
	}

	// Preliminary check for volLun (with InternalID path)
	mockAPI.EXPECT().LunList(ctx, GetLUNPathEconomy(bucketVol, snapConfig.VolumeInternalName)).Times(1).Return(api.Luns{lun}, nil)
	// Re-validation check for volLun (after lock, with InternalID path)
	mockAPI.EXPECT().LunList(ctx, GetLUNPathEconomy(bucketVol, snapConfig.VolumeInternalName)).Times(1).Return(api.Luns{lun}, nil)
	// Check for snapLun
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(1).Return(api.Luns{snapLun}, nil)
	// Check for snapLunCopy (doesn't exist)
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(1).Return(api.Luns{}, nil)
	mockAPI.EXPECT().LunGetByName(ctx, snapLunPath).Times(1).Return(&snapLun, nil)
	mockAPI.EXPECT().LunCloneCreate(ctx, bucketVol, snapLun.Name, snapLunCopy.Name, snapLun.Qos).Times(1).Return(nil)
	mockAPI.EXPECT().LunRename(ctx, volLunPath, tempVolLunPath).Times(1).Return(nil)
	mockAPI.EXPECT().LunRename(ctx, snapLunCopyPath, volLunPath).Times(1).Return(nil)
	mockAPI.EXPECT().LunListIgroupsMapped(ctx, tempVolLunPath).Times(1).Return([]string{}, nil)
	mockAPI.EXPECT().LunDestroy(ctx, tempVolLunPath, false).Times(1).Return(nil)

	result := d.RestoreSnapshot(ctx, snapConfig, sourceVolConfig)

	assert.NoError(t, result)
}

func TestOntapSanEconomyVolumeRestoreSnapshot_VolLunListFailed(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)

	snapConfig, _, _, _, _, _, _, _, _ := getStructsForSnapshotRestore()

	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(1).Return(nil, failed)

	result := d.RestoreSnapshot(ctx, snapConfig, &storage.VolumeConfig{})

	assert.Error(t, result)
}

func TestOntapSanEconomyVolumeRestoreSnapshot_NonexistentVolLun(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)

	snapConfig, _, _, _, _, _, _, _, _ := getStructsForSnapshotRestore()

	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(1).Return(api.Luns{}, nil)

	result := d.RestoreSnapshot(ctx, snapConfig, &storage.VolumeConfig{})

	assert.Error(t, result)
}

func TestOntapSanEconomyVolumeRestoreSnapshot_SnapLunListFailed(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)

	snapConfig, _, lun, _, _, _, _, _, _ := getStructsForSnapshotRestore()

	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(1).Return(api.Luns{lun}, nil)
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(1).Return(nil, failed)

	result := d.RestoreSnapshot(ctx, snapConfig, &storage.VolumeConfig{})

	assert.Error(t, result)
}

func TestOntapSanEconomyVolumeRestoreSnapshot_NonexistentSnapLun(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)

	snapConfig, _, lun, _, _, _, _, _, _ := getStructsForSnapshotRestore()

	// Preliminary check for volLun
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(1).Return(api.Luns{lun}, nil)
	// Re-validation check for volLun (after lock)
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(1).Return(api.Luns{lun}, nil)
	// Check for snapLun (doesn't exist)
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(1).Return(api.Luns{}, nil)

	result := d.RestoreSnapshot(ctx, snapConfig, &storage.VolumeConfig{})

	assert.Error(t, result)
}

func TestOntapSanEconomyVolumeRestoreSnapshot_DifferentFlexvols(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)

	snapConfig, _, lun, _, _, snapLun, _, _, _ := getStructsForSnapshotRestore()
	snapLun.VolumeName = "otherFlexvol"

	// Preliminary check for volLun
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(1).Return(api.Luns{lun}, nil)
	// Re-validation check for volLun (after lock)
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(1).Return(api.Luns{lun}, nil)
	// Check for snapLun (in different FlexVol)
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(1).Return(api.Luns{snapLun}, nil)

	result := d.RestoreSnapshot(ctx, snapConfig, &storage.VolumeConfig{})

	assert.Error(t, result)
}

func TestOntapSanEconomyVolumeRestoreSnapshot_SnapLunCopyGetFailed(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)

	snapConfig, _, lun, _, _, snapLun, _, _, _ := getStructsForSnapshotRestore()

	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(2).Return(api.Luns{lun, snapLun}, nil)
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(1).Return(nil, failed)

	result := d.RestoreSnapshot(ctx, snapConfig, &storage.VolumeConfig{})

	assert.Error(t, result)
}

func TestOntapSanEconomyVolumeRestoreSnapshot_SnapLunCopyExists(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)

	snapConfig, bucketVol, lun, volLunPath, tempVolLunPath, snapLun, snapLunPath, snapLunCopy, snapLunCopyPath := getStructsForSnapshotRestore()

	// Preliminary check for volLun
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(1).Return(api.Luns{lun}, nil)
	// Re-validation check for volLun (after lock)
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(1).Return(api.Luns{lun}, nil)
	// Check for snapLun
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(1).Return(api.Luns{snapLun}, nil)
	// Check for snapLunCopy (exists)
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(1).Return(api.Luns{snapLunCopy}, nil)
	mockAPI.EXPECT().LunListIgroupsMapped(ctx, snapLunCopyPath).Times(1).Return([]string{}, nil)
	mockAPI.EXPECT().LunDestroy(ctx, snapLunCopyPath, false).Times(1).Return(nil)
	mockAPI.EXPECT().LunGetByName(ctx, snapLunPath).Times(1).Return(&snapLun, nil)
	mockAPI.EXPECT().LunCloneCreate(ctx, bucketVol, snapLun.Name, snapLunCopy.Name, snapLun.Qos).Times(1).Return(nil)
	mockAPI.EXPECT().LunRename(ctx, volLunPath, tempVolLunPath).Times(1).Return(nil)
	mockAPI.EXPECT().LunRename(ctx, snapLunCopyPath, volLunPath).Times(1).Return(nil)
	mockAPI.EXPECT().LunListIgroupsMapped(ctx, tempVolLunPath).Times(1).Return([]string{}, nil)
	mockAPI.EXPECT().LunDestroy(ctx, tempVolLunPath, false).Times(1).Return(nil)

	result := d.RestoreSnapshot(ctx, snapConfig, &storage.VolumeConfig{})

	assert.NoError(t, result)
}

func TestOntapSanEconomyVolumeRestoreSnapshot_SnapLunCopyExistsDifferentFlexvols(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)

	snapConfig, _, lun, _, _, snapLun, _, snapLunCopy, _ := getStructsForSnapshotRestore()
	snapLunCopy.VolumeName = "otherFlexvol"

	// Preliminary check for volLun
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(1).Return(api.Luns{lun}, nil)
	// Re-validation check for volLun (after lock)
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(1).Return(api.Luns{lun}, nil)
	// Check for snapLun
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(1).Return(api.Luns{snapLun}, nil)
	// Check for snapLunCopy (exists in different FlexVol)
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(1).Return(api.Luns{snapLunCopy}, nil)

	result := d.RestoreSnapshot(ctx, snapConfig, &storage.VolumeConfig{})

	assert.Error(t, result)
}

func TestOntapSanEconomyVolumeRestoreSnapshot_SnapLunCopyExistsUnmapFailed(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)

	snapConfig, _, lun, _, _, snapLun, _, snapLunCopy, snapLunCopyPath := getStructsForSnapshotRestore()

	// Preliminary check for volLun
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(1).Return(api.Luns{lun}, nil)
	// Re-validation check for volLun (after lock)
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(1).Return(api.Luns{lun}, nil)
	// Check for snapLun
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(1).Return(api.Luns{snapLun}, nil)
	// Check for snapLunCopy (exists)
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(1).Return(api.Luns{snapLunCopy}, nil)
	mockAPI.EXPECT().LunListIgroupsMapped(ctx, snapLunCopyPath).Times(1).Return(nil, failed)

	result := d.RestoreSnapshot(ctx, snapConfig, &storage.VolumeConfig{})

	assert.Error(t, result)
}

func TestOntapSanEconomyVolumeRestoreSnapshot_SnapLunCopyExistsDestroyFailed(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)

	snapConfig, _, lun, _, _, snapLun, _, snapLunCopy, snapLunCopyPath := getStructsForSnapshotRestore()

	// Preliminary check for volLun
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(1).Return(api.Luns{lun}, nil)
	// Re-validation check for volLun (after lock)
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(1).Return(api.Luns{lun}, nil)
	// Check for snapLun
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(1).Return(api.Luns{snapLun}, nil)
	// Check for snapLunCopy (exists)
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(1).Return(api.Luns{snapLunCopy}, nil)
	mockAPI.EXPECT().LunListIgroupsMapped(ctx, snapLunCopyPath).Times(1).Return([]string{}, nil)
	mockAPI.EXPECT().LunDestroy(ctx, snapLunCopyPath, false).Times(1).Return(failed)

	result := d.RestoreSnapshot(ctx, snapConfig, &storage.VolumeConfig{})

	assert.Error(t, result)
}

func TestOntapSanEconomyVolumeRestoreSnapshot_SnapLunGetFailed(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)

	snapConfig, _, lun, _, _, snapLun, snapLunPath, _, _ := getStructsForSnapshotRestore()

	// Preliminary check for volLun
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(1).Return(api.Luns{lun}, nil)
	// Re-validation check for volLun (after lock)
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(1).Return(api.Luns{lun}, nil)
	// Check for snapLun
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(1).Return(api.Luns{snapLun}, nil)
	// Check for snapLunCopy (doesn't exist)
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(1).Return(api.Luns{}, nil)
	mockAPI.EXPECT().LunGetByName(ctx, snapLunPath).Times(1).Return(nil, failed)

	result := d.RestoreSnapshot(ctx, snapConfig, &storage.VolumeConfig{})

	assert.Error(t, result)
}

func TestOntapSanEconomyVolumeRestoreSnapshot_SnapLunCloneFailed(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)

	snapConfig, bucketVol, lun, _, _, snapLun, snapLunPath, snapLunCopy, _ := getStructsForSnapshotRestore()

	// Preliminary check for volLun
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(1).Return(api.Luns{lun}, nil)
	// Re-validation check for volLun (after lock)
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(1).Return(api.Luns{lun}, nil)
	// Check for snapLun
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(1).Return(api.Luns{snapLun}, nil)
	// Check for snapLunCopy (doesn't exist)
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(1).Return(api.Luns{}, nil)
	mockAPI.EXPECT().LunGetByName(ctx, snapLunPath).Times(1).Return(&snapLun, nil)
	mockAPI.EXPECT().LunCloneCreate(ctx, bucketVol, snapLun.Name, snapLunCopy.Name, snapLun.Qos).Times(1).Return(failed)

	result := d.RestoreSnapshot(ctx, snapConfig, &storage.VolumeConfig{})

	assert.Error(t, result)
}

func TestOntapSanEconomyVolumeRestoreSnapshot_VolLunRenameFailed(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)

	snapConfig, bucketVol, lun, volLunPath, tempVolLunPath, snapLun, snapLunPath, snapLunCopy, _ := getStructsForSnapshotRestore()

	// Preliminary check for volLun
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(1).Return(api.Luns{lun}, nil)
	// Re-validation check for volLun (after lock)
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(1).Return(api.Luns{lun}, nil)
	// Check for snapLun
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(1).Return(api.Luns{snapLun}, nil)
	// Check for snapLunCopy (doesn't exist)
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(1).Return(api.Luns{}, nil)
	mockAPI.EXPECT().LunGetByName(ctx, snapLunPath).Times(1).Return(&snapLun, nil)
	mockAPI.EXPECT().LunCloneCreate(ctx, bucketVol, snapLun.Name, snapLunCopy.Name, snapLun.Qos).Times(1).Return(nil)
	mockAPI.EXPECT().LunRename(ctx, volLunPath, tempVolLunPath).Times(1).Return(failed)

	result := d.RestoreSnapshot(ctx, snapConfig, &storage.VolumeConfig{})

	assert.Error(t, result)
}

func TestOntapSanEconomyVolumeRestoreSnapshot_SnapLunCopyRenameFailed(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)

	snapConfig, bucketVol, lun, volLunPath, tempVolLunPath, snapLun, snapLunPath, snapLunCopy, snapLunCopyPath := getStructsForSnapshotRestore()

	// Preliminary check for volLun
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(1).Return(api.Luns{lun}, nil)
	// Re-validation check for volLun (after lock)
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(1).Return(api.Luns{lun}, nil)
	// Check for snapLun
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(1).Return(api.Luns{snapLun}, nil)
	// Check for snapLunCopy (doesn't exist)
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(1).Return(api.Luns{}, nil)
	mockAPI.EXPECT().LunGetByName(ctx, snapLunPath).Times(1).Return(&snapLun, nil)
	mockAPI.EXPECT().LunCloneCreate(ctx, bucketVol, snapLun.Name, snapLunCopy.Name, snapLun.Qos).Times(1).Return(nil)
	mockAPI.EXPECT().LunRename(ctx, volLunPath, tempVolLunPath).Times(1).Return(nil)
	mockAPI.EXPECT().LunRename(ctx, snapLunCopyPath, volLunPath).Times(1).Return(failed)
	mockAPI.EXPECT().LunRename(ctx, tempVolLunPath, volLunPath).Times(1).Return(nil)

	result := d.RestoreSnapshot(ctx, snapConfig, &storage.VolumeConfig{})

	assert.Error(t, result)
}

func TestOntapSanEconomyVolumeRestoreSnapshot_SnapLunCopyRenamesFailed(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)

	snapConfig, bucketVol, lun, volLunPath, tempVolLunPath, snapLun, snapLunPath, snapLunCopy, snapLunCopyPath := getStructsForSnapshotRestore()

	// Preliminary check for volLun
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(1).Return(api.Luns{lun}, nil)
	// Re-validation check for volLun (after lock)
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(1).Return(api.Luns{lun}, nil)
	// Check for snapLun
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(1).Return(api.Luns{snapLun}, nil)
	// Check for snapLunCopy (doesn't exist)
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(1).Return(api.Luns{}, nil)
	mockAPI.EXPECT().LunGetByName(ctx, snapLunPath).Times(1).Return(&snapLun, nil)
	mockAPI.EXPECT().LunCloneCreate(ctx, bucketVol, snapLun.Name, snapLunCopy.Name, snapLun.Qos).Times(1).Return(nil)
	mockAPI.EXPECT().LunRename(ctx, volLunPath, tempVolLunPath).Times(1).Return(nil)
	mockAPI.EXPECT().LunRename(ctx, snapLunCopyPath, volLunPath).Times(1).Return(failed)
	mockAPI.EXPECT().LunRename(ctx, tempVolLunPath, volLunPath).Times(1).Return(failed)

	result := d.RestoreSnapshot(ctx, snapConfig, &storage.VolumeConfig{})

	assert.Error(t, result)
}

func TestOntapSanEconomyVolumeRestoreSnapshot_UnmapFailed(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)

	snapConfig, bucketVol, lun, volLunPath, tempVolLunPath, snapLun, snapLunPath, snapLunCopy, snapLunCopyPath := getStructsForSnapshotRestore()

	// Preliminary check for volLun
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(1).Return(api.Luns{lun}, nil)
	// Re-validation check for volLun (after lock)
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(1).Return(api.Luns{lun}, nil)
	// Check for snapLun
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(1).Return(api.Luns{snapLun}, nil)
	// Check for snapLunCopy (doesn't exist)
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(1).Return(api.Luns{}, nil)
	mockAPI.EXPECT().LunGetByName(ctx, snapLunPath).Times(1).Return(&snapLun, nil)
	mockAPI.EXPECT().LunCloneCreate(ctx, bucketVol, snapLun.Name, snapLunCopy.Name, snapLun.Qos).Times(1).Return(nil)
	mockAPI.EXPECT().LunRename(ctx, volLunPath, tempVolLunPath).Times(1).Return(nil)
	mockAPI.EXPECT().LunRename(ctx, snapLunCopyPath, volLunPath).Times(1).Return(nil)
	mockAPI.EXPECT().LunListIgroupsMapped(ctx, tempVolLunPath).Times(1).Return(nil, failed)
	mockAPI.EXPECT().LunDestroy(ctx, tempVolLunPath, false).Times(1).Return(nil)

	result := d.RestoreSnapshot(ctx, snapConfig, &storage.VolumeConfig{})

	assert.NoError(t, result)
}

func TestOntapSanEconomyVolumeRestoreSnapshot_DestroyFailed(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)

	snapConfig, bucketVol, lun, volLunPath, tempVolLunPath, snapLun, snapLunPath, snapLunCopy, snapLunCopyPath := getStructsForSnapshotRestore()

	// Preliminary check for volLun
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(1).Return(api.Luns{lun}, nil)
	// Re-validation check for volLun (after lock)
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(1).Return(api.Luns{lun}, nil)
	// Check for snapLun
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(1).Return(api.Luns{snapLun}, nil)
	// Check for snapLunCopy (doesn't exist)
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(1).Return(api.Luns{}, nil)
	mockAPI.EXPECT().LunGetByName(ctx, snapLunPath).Times(1).Return(&snapLun, nil)
	mockAPI.EXPECT().LunCloneCreate(ctx, bucketVol, snapLun.Name, snapLunCopy.Name, snapLun.Qos).Times(1).Return(nil)
	mockAPI.EXPECT().LunRename(ctx, volLunPath, tempVolLunPath).Times(1).Return(nil)
	mockAPI.EXPECT().LunRename(ctx, snapLunCopyPath, volLunPath).Times(1).Return(nil)
	mockAPI.EXPECT().LunListIgroupsMapped(ctx, tempVolLunPath).Times(1).Return([]string{}, nil)
	mockAPI.EXPECT().LunDestroy(ctx, tempVolLunPath, false).Times(1).Return(failed)

	result := d.RestoreSnapshot(ctx, snapConfig, &storage.VolumeConfig{})

	assert.NoError(t, result)
}

func TestOntapSanEconomyVolumeDeleteSnapshot(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	snapConfig := &storage.SnapshotConfig{
		Name:               "snap_1",
		InternalName:       "snap_1",
		VolumeName:         "my_Lun",
		VolumeInternalName: "storagePrefix_my_Lun",
	}
	sourceLun := api.Lun{
		Size:       "1073741824",
		Name:       "storagePrefix_my_Lun",
		VolumeName: "my_Bucket",
	}
	snapshotLun := api.Lun{
		Size:       "1073741824",
		Name:       "/vol/my_Bucket/storagePrefix_my_Lun_snapshot_snap_1",
		VolumeName: "my_Bucket",
	}

	snapPath := "/vol/my_Bucket/storagePrefix_my_Lun_snapshot_snap_1"

	mockAPI.EXPECT().LunList(ctx, "/vol/*/storagePrefix_my_Lun_snapshot_snap_1").Return(api.Luns{snapshotLun}, nil)
	mockAPI.EXPECT().LunGetByName(ctx, snapPath).Return(&snapshotLun, nil)
	mockAPI.EXPECT().VolumeInfo(ctx, "my_Bucket").Return(&api.Volume{Size: "1073741824"}, nil).Times(2)
	mockAPI.EXPECT().LunDestroy(ctx, snapPath, false)
	mockAPI.EXPECT().LunList(ctx, "/vol/my_Bucket/*").Return(api.Luns{sourceLun}, nil)

	result := d.DeleteSnapshot(ctx, snapConfig, nil)

	assert.NoError(t, result)
}

func TestOntapSanEconomyVolumeDeleteSnapshot_LUNDoesNotExist(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	snapConfig := &storage.SnapshotConfig{
		InternalName:       "snap_1",
		VolumeName:         "my_Bucket",
		Name:               "/vol/my_Bucket/storagePrefix_my_Lun",
		VolumeInternalName: "storagePrefix_my_Lun_my_Bucket",
	}

	tests := []struct {
		message     string
		expectError bool
	}{
		{"error fetching info", true},
		{"no luns found", false},
	}
	for _, test := range tests {
		t.Run(test.message, func(t *testing.T) {
			if test.expectError {
				mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(nil, errors.New(test.message))
			} else {
				mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(nil, nil)
			}

			result := d.DeleteSnapshot(ctx, snapConfig, &storage.VolumeConfig{})

			assert.Error(t, result)
		})
	}
}

func TestOntapSanEconomyGet(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)

	d.flexvolNamePrefix = fmt.Sprintf("%s_lun_pool_%s", "trident", *d.Config.StoragePrefix)
	path := "/vol/trident_lun_pool_test_my_Bucket/test_my_Lun"
	wildcardPath := "/vol/trident_lun_pool_test_*/test_my_Lun"

	volConfig1 := &storage.VolumeConfig{
		Name:         "my_Lun",
		InternalName: "test_my_Lun",
	}

	mockAPI.EXPECT().LunList(ctx, wildcardPath).Times(1).Return(api.Luns{
		api.Lun{
			Size:       "1073741824",
			Name:       path,
			VolumeName: "trident_lun_pool_test_my_Bucket",
		},
	}, nil)

	result := d.Get(ctx, volConfig1)

	assert.NoError(t, result)
}

func TestOntapSanEconomyGet_InternalID(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)

	d.flexvolNamePrefix = fmt.Sprintf("%s_lun_pool_%s", "trident", *d.Config.StoragePrefix)
	path := "/vol/trident_lun_pool_test_my_Bucket/test_my_Lun"
	internalID := d.CreateLUNInternalID("SVM1", "trident_lun_pool_test_my_Bucket", "test_my_Lun")

	volConfig1 := &storage.VolumeConfig{
		Name:         "my_Lun",
		InternalName: "test_my_Lun",
		InternalID:   internalID,
	}

	mockAPI.EXPECT().LunList(ctx, path).Times(1).Return(api.Luns{
		api.Lun{
			Size:       "1073741824",
			Name:       path,
			VolumeName: "trident_lun_pool_test_my_Bucket",
		},
	}, nil)

	result := d.Get(ctx, volConfig1)

	assert.NoError(t, result)
}

func TestOntapSanEconomyGet_InvalidInternalID(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)

	d.flexvolNamePrefix = fmt.Sprintf("%s_lun_pool_%s", "trident", *d.Config.StoragePrefix)
	path := "/vol/trident_lun_pool_test_my_Bucket/test_my_Lun"
	wildcardPath := "/vol/trident_lun_pool_test_*/test_my_Lun"
	internalID := "invalid"

	volConfig1 := &storage.VolumeConfig{
		Name:         "my_Lun",
		InternalName: "test_my_Lun",
		InternalID:   internalID,
	}

	mockAPI.EXPECT().LunList(ctx, wildcardPath).Times(1).Return(api.Luns{
		api.Lun{
			Size:       "1073741824",
			Name:       path,
			VolumeName: "trident_lun_pool_test_my_Bucket",
		},
	}, nil)

	result := d.Get(ctx, volConfig1)

	assert.NoError(t, result)
}

func TestOntapSanEconomyGet_ImportPath(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)

	testLUN := api.Lun{
		Size:       "1073741824",
		Name:       "/vol/my_Bucket/storagePrefix_my_Lun_my_Bucket",
		VolumeName: "my_Bucket",
	}

	volConfig1 := &storage.VolumeConfig{
		Name:         "my_Bucket",
		InternalName: "my_Bucket",
	}

	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(1).Return(api.Luns{testLUN}, nil)
	result := d.Get(ctx, volConfig1)
	assert.NoError(t, result, "error in LunGetByName")

	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(1).Return(api.Luns{}, nil)
	result = d.Get(ctx, volConfig1)
	assert.Error(t, result, "LUN found")
}

func TestOntapSanEconomyGet_LUNDoesNotExist(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)

	volConfig1 := &storage.VolumeConfig{
		Name:         "my_Bucket",
		InternalName: "my_Bucket",
	}

	tests := []struct {
		message     string
		expectError bool
	}{
		{"error fetching info", true},
		{"no luns found", false},
	}
	for _, test := range tests {
		t.Run(test.message, func(t *testing.T) {
			if test.expectError {
				mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(nil, errors.New(test.message))
			} else {
				mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(nil, nil)
			}

			result := d.Get(ctx, volConfig1)

			assert.Error(t, result)
		})
	}
}

func TestOntapSanEconomyEnsureFlexvolForLUN_InvalidVolumeSize(t *testing.T) {
	_, d := newMockOntapSanEcoDriver(t)
	opts := make(map[string]string)
	pool1 := storage.NewStoragePool(nil, "pool1")
	d.physicalPools = map[string]storage.Pool{"pool1": pool1}
	d.Config.LimitVolumePoolSize = "invalid"

	flexVol, newly, err := d.ensureFlexvolForLUN(ctx, &api.Volume{}, uint64(1073741824), opts, &d.Config, pool1, make(map[string]struct{}))

	assert.Nil(t, flexVol)
	assert.False(t, newly)
	assert.Error(t, err)
}

func TestOntapSanEconomyEnsureFlexvolForLUN_FlexvolFound(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	opts := make(map[string]string)
	pool1 := storage.NewStoragePool(nil, "pool1")
	d.physicalPools = map[string]storage.Pool{"pool1": pool1}
	d.helper = NewTestLUNHelper("storagePrefix_", tridentconfig.ContextCSI)
	d.lunsPerFlexvol = 1
	vol := &api.Volume{
		Name: "storagePrefix_vol1",
	}
	luns := []api.Lun{
		{Size: "1073741824", Name: "/vol/myBucket/storagePrefix_vol1_snapshot_mySnap", VolumeName: "myLun"},
	}

	mockAPI.EXPECT().VolumeListByAttrs(ctx, gomock.Any()).Return(api.Volumes{vol}, nil)
	// New implementation calls LunList once per volume checked
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(luns, nil)

	flexVol, newly, err := d.ensureFlexvolForLUN(ctx, vol, uint64(1073741824), opts, &d.Config, pool1, make(map[string]struct{}))

	assert.NotNil(t, flexVol)
	assert.False(t, newly)
	assert.NoError(t, err)
	if flexVol != nil {
		flexVol.Unlock()
	}
}

func TestOntapSanEconomyEnsureFlexvolForLUN_FlexvolNotFound(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	opts := make(map[string]string)
	pool1 := storage.NewStoragePool(nil, "pool1")
	d.physicalPools = map[string]storage.Pool{"pool1": pool1}
	d.helper = NewTestLUNHelper("storagePrefix_", tridentconfig.ContextCSI)
	d.lunsPerFlexvol = 1
	vol := &api.Volume{
		Name:       "",
		Aggregates: []string{"data"},
	}

	// Double-check locking pattern: VolumeListByAttrs called twice when no FlexVol found
	// 1. First call to findFlexvolForLUN - returns empty
	// 2. Double-check call to findFlexvolForLUN after acquiring lock - returns empty
	// 3. Then VolumeCreate is called (which fails in this test)
	mockAPI.EXPECT().VolumeListByAttrs(ctx, gomock.Any()).Times(2).Return(api.Volumes{}, nil)
	mockAPI.EXPECT().VolumeCreate(ctx, gomock.Any()).Return("", errors.New("failed to create volume"))

	flexVol, newly, err := d.ensureFlexvolForLUN(ctx, vol, uint64(1073741824), opts, &d.Config, pool1, make(map[string]struct{}))

	assert.Nil(t, flexVol)
	assert.False(t, newly)
	assert.Error(t, err)
}

func TestOntapSanEconomyEnsureFlexvolForLUN_NewFlexvolLockedBeforeCreate(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	mockLocker := mock_locks.NewMockNamedLocker(gomock.NewController(t))
	d.flexvolLocks = mockLocker
	opts := make(map[string]string)
	pool1 := storage.NewStoragePool(nil, "pool1")
	vol := &api.Volume{
		Name:       "",
		Aggregates: []string{"data"},
	}
	flexvolLocks := locks.NewGCNamedMutex()
	var lockedName string

	gomock.InOrder(
		mockAPI.EXPECT().VolumeListByAttrs(ctx, gomock.Any()).Times(2).Return(api.Volumes{}, nil),
		mockLocker.EXPECT().LockWithGuard(gomock.Any()).DoAndReturn(func(name string) locks.Guard {
			lockedName = name
			return flexvolLocks.LockWithGuard(name)
		}),
		mockAPI.EXPECT().VolumeCreate(ctx, gomock.Any()).DoAndReturn(
			func(_ context.Context, volume api.Volume) (string, error) {
				assert.Equal(t, lockedName, volume.Name)
				return "", nil
			}),
	)

	flexVol, newly, err := d.ensureFlexvolForLUN(ctx, vol, uint64(1073741824), opts, &d.Config, pool1, make(map[string]struct{}))

	assert.NoError(t, err)
	assert.True(t, newly)
	if assert.NotNil(t, flexVol) {
		assert.Equal(t, lockedName, flexVol.Name())
		flexVol.Unlock()
	}
}

func TestOntapSanEconomyEnsureFlexvolForLUN_NewFlexvolNotPermitted(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	d.Config.CommonStorageDriverConfig = nil
	commonConfig := &drivers.CommonStorageDriverConfig{
		Version:           1,
		StorageDriverName: "ontap-san-economy",
		BackendName:       "myOntapSanEcoBackend",
		DriverContext:     tridentconfig.ContextCSI,
		DebugTraceFlags:   debugTraceFlags,
		StoragePrefix:     new("storagePrefix_"),
	}
	configJSON := `
	{
	    "managementLIF":       "10.0.207.8",
	    "dataLIF":             "10.0.207.7",
	    "svm":                 "SVM1",
	    "aggregate":           "data",
	    "username":            "admin",
	    "password":            "password",
	    "storageDriverName":   "ontap-san-economy",
	    "storagePrefix":       "san-eco",
	    "version":             1,
        "denyNewVolumePools":  "true"
	}`
	secrets := map[string]string{
		"clientcertificate": "dummy-certificate",
	}
	authResponse := api.IscsiInitiatorAuth{
		SVMName:  "SVM1",
		AuthType: "None",
	}
	d.telemetry = &Telemetry{
		Plugin: d.Name(),
		SVM:    "SVM1",
		Driver: d,
		done:   make(chan struct{}),
	}
	d.telemetry.TridentVersion = tridentconfig.OrchestratorVersion.String()
	d.telemetry.TridentBackendUUID = BackendUUID
	d.telemetry.StoragePrefix = "trident_"
	hostname, _ := os.Hostname()
	message, _ := json.Marshal(d.GetTelemetry())

	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)
	mockAPI.EXPECT().NetInterfaceGetDataLIFs(ctx, "iscsi").Return(upDataLIFs("10.0.207.7"), nil)
	mockAPI.EXPECT().GetSVMAggregateNames(ctx).AnyTimes().Return([]string{ONTAPTEST_VSERVER_AGGR_NAME}, nil)
	mockAPI.EXPECT().GetSVMAggregateAttributes(gomock.Any()).AnyTimes().Return(
		map[string]string{ONTAPTEST_VSERVER_AGGR_NAME: "vmdisk"}, nil,
	)
	mockAPI.EXPECT().IscsiInitiatorGetDefaultAuth(ctx).Return(authResponse, nil)
	mockAPI.EXPECT().EmsAutosupportLog(ctx, "ontap-san-economy", "1", false, "heartbeat", hostname, string(message), 1,
		"trident", 5).AnyTimes()
	mockAPI.EXPECT().GetSVMUUID().Return("SVM1-uuid")

	err := d.Initialize(ctx, "csi", configJSON, commonConfig, secrets, BackendUUID)

	opts := make(map[string]string)
	pool1 := storage.NewStoragePool(nil, "pool1")
	d.physicalPools = map[string]storage.Pool{"pool1": pool1}
	d.helper = NewTestLUNHelper("storagePrefix_", tridentconfig.ContextCSI)
	d.lunsPerFlexvol = 100
	vol := &api.Volume{
		Name:       "",
		Aggregates: []string{"data"},
	}

	// Double-check locking pattern: VolumeListByAttrs called twice when no FlexVol found
	mockAPI.EXPECT().VolumeListByAttrs(ctx, gomock.Any()).Times(2).Return(api.Volumes{}, nil)

	flexVol, newly, err := d.ensureFlexvolForLUN(ctx, vol, uint64(1073741824), opts, &d.Config, pool1, make(map[string]struct{}))

	// Expect error as no new flexvol may be created
	assert.Nil(t, flexVol, "Expected no Flexvol, got non-nil")
	assert.False(t, newly)
	assert.Error(t, err, "Expected error when needing to create new Flexvol, got nil")
}

func TestOntapSanEconomyGetStorageBackendSpecs(t *testing.T) {
	_, d := newMockOntapSanEcoDriver(t)
	d.ips = []string{"127.0.0.1"}
	backend := storage.NewTestStorageBackend()
	pool1 := storage.NewStoragePool(nil, "pool1")
	d.physicalPools = map[string]storage.Pool{"pool1": pool1}

	result := d.GetStorageBackendSpecs(ctx, backend)

	assert.NoError(t, result)
}

func TestOntapSanEconomyGetStorageBackendSpecs_NoPools(t *testing.T) {
	_, d := newMockOntapSanEcoDriver(t)
	d.ips = []string{"127.0.0.1"}
	backend := storage.StorageBackend{}

	result := d.GetStorageBackendSpecs(ctx, &backend)

	assert.Error(t, result)
}

func TestOntapSanEconomyGetStorageBackendPhysicalPoolNames(t *testing.T) {
	_, d := newMockOntapSanEcoDriver(t)
	pool1 := storage.NewStoragePool(nil, "pool1")
	d.physicalPools = map[string]storage.Pool{"pool1": pool1}

	poolNames := d.GetStorageBackendPhysicalPoolNames(ctx)

	assert.Equal(t, "pool1", poolNames[0], "Pool names are not equal")
}

func TestOntapSanEconomyGetStorageBackendPools(t *testing.T) {
	mockAPI, driver := newMockOntapSanEcoDriver(t)
	svmUUID := "SVM1-uuid"
	flexVolPrefix := fmt.Sprintf("trident_lun_pool_%s_", *driver.Config.StoragePrefix)
	driver.flexvolNamePrefix = flexVolPrefix
	driver.physicalPools = map[string]storage.Pool{
		"pool1": storage.NewStoragePool(nil, "pool1"),
		"pool2": storage.NewStoragePool(nil, "pool2"),
	}
	mockAPI.EXPECT().GetSVMUUID().Return(svmUUID)

	pools := driver.getStorageBackendPools(ctx)

	assert.NotEmpty(t, pools)
	assert.Equal(t, 1+len(driver.physicalPools), len(pools))

	pool := pools[0]
	assert.NotNil(t, driver.managedPool)
	assert.Equal(t, managedStoragePoolName, pool.Aggregate)
	assert.Equal(t, svmUUID, pool.SvmUUID)
	assert.Equal(t, flexVolPrefix, pool.FlexVolPrefix)

	pool = pools[1]
	assert.NotNil(t, driver.physicalPools[pool.Aggregate])
	assert.Equal(t, driver.physicalPools[pool.Aggregate].Name(), pool.Aggregate)
	assert.Equal(t, svmUUID, pool.SvmUUID)
	assert.Equal(t, flexVolPrefix, pool.FlexVolPrefix)

	pool = pools[2]
	assert.NotNil(t, driver.physicalPools[pool.Aggregate])
	assert.Equal(t, driver.physicalPools[pool.Aggregate].Name(), pool.Aggregate)
	assert.Equal(t, svmUUID, pool.SvmUUID)
	assert.Equal(t, flexVolPrefix, pool.FlexVolPrefix)
}

func TestOntapSanEconomyGetInternalVolumeName(t *testing.T) {
	_, d := newMockOntapSanEcoDriver(t)
	d.Config.StoragePrefix = new("storagePrefix_")
	volConfig := &storage.VolumeConfig{Name: "my-Lun"}
	pool := storage.NewStoragePool(nil, "dummyPool")

	internalVolName := d.GetInternalVolumeName(ctx, volConfig, pool)

	assert.Equal(t, "storagePrefix_my_Lun", internalVolName, "Strings not equal")
}

func TestOntapSanEconomyGetProtocol(t *testing.T) {
	_, d := newMockOntapSanEcoDriver(t)

	protocol := d.GetProtocol(ctx)

	assert.Equal(t, protocol, tridentconfig.Block, "Protocols not equal")
}

func TestOntapSanEconomyStoreConfig(t *testing.T) {
	_, d := newMockOntapSanEcoDriver(t)
	persistentConfig := &storage.PersistentStorageBackendConfig{}

	d.StoreConfig(ctx, persistentConfig)

	assert.Equal(t, json.RawMessage("{}"), d.Config.CommonStorageDriverConfig.StoragePrefixRaw,
		"raw prefix mismatch")
	assert.Equal(t, d.Config, *persistentConfig.OntapConfig, "ontap config mismatch")
}

func TestOntapSanEconomyStoreConfig_AutosizePolicy(t *testing.T) {
	_, driver := newMockOntapSanEcoDriver(t)
	autosizeConfig := &drivers.OntapAutosizeConfig{
		Mode:                 api.VolumeAutosizeModeGrow,
		GrowThresholdPercent: new(85),
		MaximumSize:          "120%",
	}
	driver.Config.OntapAutosizePolicy = autosizeConfig
	persistentConfig := &storage.PersistentStorageBackendConfig{}

	driver.StoreConfig(ctx, persistentConfig)

	if assert.NotNil(t, persistentConfig.OntapConfig) {
		assert.Equal(t, autosizeConfig, persistentConfig.OntapConfig.OntapAutosizePolicy)
	}
}

func TestGetVolumeForImport(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	d.helper = NewTestLUNHelper("storagePrefix_", tridentconfig.ContextCSI)

	mockAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Times(1).Return(&api.Volume{}, nil)
	mockAPI.EXPECT().LunGetByName(ctx,
		gomock.Any()).Times(1).Return(&api.Lun{
		Size:       "1073741824",
		Name:       "/vol/my_Bucket/storagePrefix_my_Lun_my_Bucket",
		VolumeName: "my_Bucket",
	},
		nil)

	result, resultErr := d.GetVolumeForImport(ctx, "my_Bucket/my_Lun")

	assert.Nil(t, resultErr, "not nil")
	assert.IsType(t, &storage.VolumeExternal{}, result, "type mismatch")
	assert.Equal(t, "1", result.Config.Version)
	assert.Equal(t, "my_Lun_my_Bucket", result.Config.Name)
	assert.Equal(t, "storagePrefix_my_Lun_my_Bucket", result.Config.InternalName)
}

func TestGetVolumeForImport_RetriesLunNotFound(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	d.helper = NewTestLUNHelper("storagePrefix_", tridentconfig.ContextCSI)

	mockAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Times(1).Return(&api.Volume{Aggregates: []string{"data"}}, nil)
	var calls int
	mockAPI.EXPECT().LunGetByName(ctx, gomock.Any()).Times(2).DoAndReturn(
		func(_ context.Context, path string) (*api.Lun, error) {
			calls++
			if calls == 1 {
				return nil, utilserrors.NotFoundError("could not get LUN by name %v", path)
			}
			return &api.Lun{
				Size:       "1073741824",
				Name:       "/vol/my_Bucket/storagePrefix_my_Lun_my_Bucket",
				VolumeName: "my_Bucket",
			}, nil
		})

	result, resultErr := d.GetVolumeForImport(ctx, "my_Bucket/my_Lun")
	assert.Nil(t, resultErr)
	assert.NotNil(t, result)
}

func TestGetVolumeExternal_MultipleAggregates(t *testing.T) {
	_, d := newMockOntapSanEcoDriver(t)
	d.helper = NewTestLUNHelper("storagePrefix_", tridentconfig.ContextCSI)
	lun := api.Lun{
		Size: "1073741824", Name: "/vol/myBucket/storagePrefix_vol1_snapshot_mySnap",
		VolumeName: "myLun",
	}
	vol := api.Volume{
		Aggregates: []string{"aggr1", "aggr2"},
	}

	volExt := d.getVolumeExternal(&lun, &vol)

	assert.NotNil(t, volExt)
}

func TestGetVolumeForImport_LUNDoesNotExist(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	d.helper = NewTestLUNHelper("storagePrefix_", tridentconfig.ContextCSI)

	result, err := d.GetVolumeForImport(ctx, "my_Lun")

	assert.Error(t, err)
	assert.Nil(t, result)

	mockAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Return(nil, errors.New("failed to get volume"))
	result, err = d.GetVolumeForImport(ctx, "my_bucket/my_LUN")
	assert.Error(t, err)
	assert.Nil(t, result)
}

func TestGetVolumeForImport_VolumeInfoFailed(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	d.helper = NewTestLUNHelper("storagePrefix_", tridentconfig.ContextCSI)

	mockAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Times(1).Return(nil, errors.New("failed to get volume info"))

	result, err := d.GetVolumeForImport(ctx, "my_Bucket/my_Lun")

	assert.Error(t, err)
	assert.Nil(t, result)
}

func TestGetVolumeForImport_LunGetByNameFailed(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	d.helper = NewTestLUNHelper("storagePrefix_", tridentconfig.ContextCSI)

	mockAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Times(1).Return(&api.Volume{Aggregates: []string{"data"}}, nil)
	mockAPI.EXPECT().LunGetByName(ctx, gomock.Any()).Return(nil, errors.New("failed to get lun by name"))

	result, err := d.GetVolumeForImport(ctx, "my_Bucket/my_Lun")

	assert.Error(t, err)
	assert.Nil(t, result)
}

func TestGetVolumeExternalWrappers(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	d.helper = NewTestLUNHelper("storagePrefix_", tridentconfig.ContextCSI)
	channel := make(chan *storage.VolumeExternalWrapper, 1)

	mockAPI.EXPECT().VolumeListByPrefix(ctx, gomock.Any()).Return(api.Volumes{&api.Volume{}}, nil).Times(1)
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(1).Return(api.Luns{api.Lun{}}, nil)

	d.GetVolumeExternalWrappers(ctx, channel)

	// Read the volumes from the channel
	volumes := make([]*storage.VolumeExternal, 0)
	for wrapper := range channel {
		if wrapper.Error != nil {
			t.FailNow()
		} else {
			volumes = append(volumes, wrapper.Volume)
		}
	}

	assert.Len(t, volumes, 1, "wrong number of volumes")
}

func TestGetVolumeExternalWrappers_Failed(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	d.helper = NewTestLUNHelper("storagePrefix_", tridentconfig.ContextCSI)
	channel := make(chan *storage.VolumeExternalWrapper, 1)

	mockAPI.EXPECT().VolumeListByPrefix(ctx, gomock.Any()).Return(nil, errors.New("failed to list volume by prefix"))

	d.GetVolumeExternalWrappers(ctx, channel)

	// Read the volumes from the channel
	volumes := make([]*storage.VolumeExternal, 0)
	for wrapper := range channel {
		if wrapper.Error != nil {
			assert.Error(t, wrapper.Error)
		} else {
			volumes = append(volumes, wrapper.Volume)
		}
	}
}

func TestGetVolumeExternalWrappers_NoVolumes(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	d.helper = NewTestLUNHelper("storagePrefix_", tridentconfig.ContextCSI)
	channel := make(chan *storage.VolumeExternalWrapper, 1)

	mockAPI.EXPECT().VolumeListByPrefix(ctx, gomock.Any()).Return(nil, nil)

	d.GetVolumeExternalWrappers(ctx, channel)

	// Read the volumes from the channel
	volumes := make([]*storage.VolumeExternal, 0)
	for wrapper := range channel {
		if wrapper.Error != nil {
			t.FailNow()
		} else {
			volumes = append(volumes, wrapper.Volume)
		}
	}

	assert.Len(t, volumes, 0, "wrong number of volumes")
}

func TestGetVolumeExternalWrappers_LUNDoesNotExist(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	d.helper = NewTestLUNHelper("storagePrefix_", tridentconfig.ContextCSI)
	channel := make(chan *storage.VolumeExternalWrapper, 1)

	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(nil, errors.New("failed to fetch lun"))
	mockAPI.EXPECT().VolumeListByPrefix(ctx, gomock.Any()).Return(api.Volumes{&api.Volume{}}, nil).Times(1)

	d.GetVolumeExternalWrappers(ctx, channel)
}

func TestGetVolumeExternalWrappers_VolumeNotAttachedWithLUN(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	d.helper = NewTestLUNHelper("storagePrefix_", tridentconfig.ContextCSI)
	channel := make(chan *storage.VolumeExternalWrapper, 1)

	mockAPI.EXPECT().VolumeListByPrefix(ctx, gomock.Any()).Return(api.Volumes{&api.Volume{Name: "vol1"}}, nil)
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(api.Luns{api.Lun{VolumeName: "vol2"}}, nil)

	d.GetVolumeExternalWrappers(ctx, channel)

	// Read the volumes from the channel
	volumes := make([]*storage.VolumeExternal, 0)
	for wrapper := range channel {
		if wrapper.Error != nil {
			t.FailNow()
		} else {
			volumes = append(volumes, wrapper.Volume)
		}
	}

	assert.Len(t, volumes, 0)
}

func TestGetVolumeExternalWrappers_VolumeAttachedWithLUN(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	d.helper = NewTestLUNHelper("storagePrefix_", tridentconfig.ContextCSI)
	channel := make(chan *storage.VolumeExternalWrapper, 1)
	luns := []api.Lun{
		{Size: "1g", Name: "storagePrefix_my_Lun_my_Bucket_snapshot_snap", VolumeName: "my_Bucket"},
	}

	mockAPI.EXPECT().VolumeListByPrefix(ctx, gomock.Any()).Return(api.Volumes{&api.Volume{Name: "my_Bucket"}},
		nil).Times(1)
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Times(1).Return(luns, nil)

	d.GetVolumeExternalWrappers(ctx, channel)

	// Read the volumes from the channel
	volumes := make([]*storage.VolumeExternal, 0)
	for wrapper := range channel {
		if wrapper.Error != nil {
			t.FailNow()
		} else {
			volumes = append(volumes, wrapper.Volume)
		}
	}

	assert.Len(t, volumes, 0)
}

func TestGetUpdateType_OtherChanges(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)
	mockAPI.EXPECT().GetSVMUUID().AnyTimes().Return("svm-uuid")

	oldDriver := newTestOntapSanEcoDriver(t, ONTAPTEST_LOCALHOST, "0", ONTAPTEST_VSERVER_AGGR_NAME, true, nil, mockAPI)
	oldDriver.API = mockAPI
	oldDriver.Config.StoragePrefix = new("storagePrefix_")
	oldDriver.Config.Credentials = map[string]string{
		drivers.KeyName: "secret1",
		drivers.KeyType: string(drivers.CredentialStoreK8sSecret),
	}
	oldDriver.Config.DataLIF = "10.0.2.11"
	oldDriver.Config.Username = "oldUser"
	oldDriver.Config.Password = "oldPassword"

	newDriver := newTestOntapSanEcoDriver(t, ONTAPTEST_LOCALHOST, "0", ONTAPTEST_VSERVER_AGGR_NAME, true, nil, mockAPI)
	oldDriver.API = mockAPI
	newDriver.Config.StoragePrefix = new("storagePREFIX_")
	newDriver.Config.Credentials = map[string]string{
		drivers.KeyName: "secret2",
		drivers.KeyType: string(drivers.CredentialStoreK8sSecret),
	}
	newDriver.Config.DataLIF = "10.0.2.10"
	newDriver.Config.Username = "newUser"
	newDriver.Config.Password = "newPassword"

	result := newDriver.GetUpdateType(ctx, oldDriver)

	expectedBitmap := &roaring.Bitmap{}
	expectedBitmap.Add(storage.UsernameChange)
	expectedBitmap.Add(storage.PasswordChange)
	expectedBitmap.Add(storage.PrefixChange)
	expectedBitmap.Add(storage.CredentialsChange)

	assert.Equal(t, expectedBitmap, result, "bitmap mismatch")
}

func TestOntapSanEcoGetUpdateType_SVMChange(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)

	oldDriver := newTestOntapSanEcoDriver(t, ONTAPTEST_LOCALHOST, "0", ONTAPTEST_VSERVER_AGGR_NAME, true, nil, mockAPI)
	oldDriver.Config.SVM = "svm1"

	newDriver := newTestOntapSanEcoDriver(t, ONTAPTEST_LOCALHOST, "0", ONTAPTEST_VSERVER_AGGR_NAME, true, nil, mockAPI)
	newDriver.Config.SVM = "svm2"

	result := newDriver.GetUpdateType(ctx, oldDriver)

	assert.True(t, result.Contains(storage.SVMChange), "SVM change should be detected")
	assert.Equal(t, uint64(1), result.GetCardinality(), "only SVMChange should be set")
}

func TestOntapSanEcoGetUpdateType_SVMUUIDChange(t *testing.T) {
	mockOrigCtrl := gomock.NewController(t)
	mockOrig := mockapi.NewMockOntapAPI(mockOrigCtrl)
	mockOrig.EXPECT().GetSVMUUID().AnyTimes().Return("svm-uuid-1")
	oldDriver := newTestOntapSanEcoDriver(t, ONTAPTEST_LOCALHOST, "0", ONTAPTEST_VSERVER_AGGR_NAME, true, nil, mockOrig)
	oldDriver.Config.SVM = "svm1"

	mockNewCtrl := gomock.NewController(t)
	mockNew := mockapi.NewMockOntapAPI(mockNewCtrl)
	mockNew.EXPECT().GetSVMUUID().AnyTimes().Return("svm-uuid-2")
	newDriver := newTestOntapSanEcoDriver(t, ONTAPTEST_LOCALHOST, "0", ONTAPTEST_VSERVER_AGGR_NAME, true, nil, mockNew)
	newDriver.Config.SVM = "svm1"

	result := newDriver.GetUpdateType(ctx, oldDriver)

	assert.True(t, result.Contains(storage.SVMChange), "SVM UUID change should be detected")
	assert.Equal(t, uint64(1), result.GetCardinality(), "only SVMChange should be set")
}

func TestGetUpdateType_NilDataLIF(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)
	mockAPI.EXPECT().GetSVMUUID().AnyTimes().Return("svm-uuid")

	oldDriver := newTestOntapSanEcoDriver(t, ONTAPTEST_LOCALHOST, "0", ONTAPTEST_VSERVER_AGGR_NAME, true, nil, mockAPI)
	oldDriver.Config.DataLIF = "10.0.2.11"

	newDriver := newTestOntapSanEcoDriver(t, ONTAPTEST_LOCALHOST, "0", ONTAPTEST_VSERVER_AGGR_NAME, true, nil, mockAPI)
	newDriver.Config.DataLIF = "10.0.2.10"

	result := newDriver.GetUpdateType(ctx, oldDriver)

	assert.False(t, result.Contains(storage.InvalidVolumeAccessInfoChange), "Nil DataLIF should be valid.")
}

func TestGetUpdateType_Failure(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)
	oldDriver := newTestOntapNASDriver(ONTAPTEST_LOCALHOST, "0", ONTAPTEST_VSERVER_AGGR_NAME, "CSI", false, nil)
	newDriver := newTestOntapSanEcoDriver(t, ONTAPTEST_LOCALHOST, "0", ONTAPTEST_VSERVER_AGGR_NAME, true, nil, mockAPI)
	expectedBitmap := &roaring.Bitmap{}
	expectedBitmap.Add(storage.InvalidUpdate)

	result := newDriver.GetUpdateType(ctx, oldDriver)

	assert.Equal(t, expectedBitmap, result, "bitmap mismatch")
}

func TestGetUpdateType_AutosizeOnly(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)
	mockAPI.EXPECT().GetSVMUUID().AnyTimes().Return("")
	oldDriver := newTestOntapSanEcoDriver(t, ONTAPTEST_LOCALHOST, "0", ONTAPTEST_VSERVER_AGGR_NAME, true, nil, mockAPI)
	newDriver := newTestOntapSanEcoDriver(t, ONTAPTEST_LOCALHOST, "0", ONTAPTEST_VSERVER_AGGR_NAME, true, nil, mockAPI)
	newDriver.Config.OntapAutosizePolicy = &drivers.OntapAutosizeConfig{
		Mode:                 api.VolumeAutosizeModeGrow,
		GrowThresholdPercent: new(85),
		MaximumSize:          "120%",
	}

	result := newDriver.GetUpdateType(ctx, oldDriver)

	assert.Equal(t, uint64(0), result.GetCardinality(), "autosize-only backend update should be accepted")
}

func TestOntapSanEconomy_LUNExists(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)

	mockAPI.EXPECT().LunList(ctx, "/vol/storagePrefix*/storagePrefix_lun0").Return(nil, nil)
	_, _, _ = d.LUNExists(ctx, "storagePrefix_lun0", "", "storagePrefix")

	mockAPI.EXPECT().LunList(ctx, "/vol/my_Bucket/storagePrefix_lun0").Return(nil, nil)
	_, _, _ = d.LUNExists(ctx, "storagePrefix_lun0", "/svm/SVM1/flexvol/my_Bucket/lun/storagePrefix_lun0", "storagePrefix")

	mockAPI.EXPECT().LunList(ctx, "/vol/storagePrefix*/storagePrefix_lun0").Return(nil, nil)
	_, _, _ = d.LUNExists(ctx, "storagePrefix_lun0", "/invalid/internalID", "storagePrefix")
}

func TestOntapSanEconomyVolumeResize(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	threshold := 80
	d.Config.OntapAutosizePolicy = &drivers.OntapAutosizeConfig{
		Mode:                 api.VolumeAutosizeModeGrow,
		GrowThresholdPercent: &threshold,
		MaximumSize:          "20%",
	}
	d.flexvolNamePrefix = "storagePrefix_"
	d.helper = NewTestLUNHelper("storagePrefix_", tridentconfig.ContextCSI)
	volConfig := &storage.VolumeConfig{
		Size:              "1073741824",
		Encryption:        "false",
		FileSystem:        "xfs",
		Name:              "my_Lun",
		InternalName:      "storagePrefix_my_Lun",
		OntapAutosizeMode: api.VolumeAutosizeModeOff,
	}
	lun := api.Lun{
		Size:       "1073741824",
		Name:       "/vol/storagePrefix_my_Bucket/storagePrefix_my_Lun",
		VolumeName: "storagePrefix_my_Bucket",
	}

	mockAPI.EXPECT().LunList(ctx, "/vol/storagePrefix_*/storagePrefix_my_Lun").Return(api.Luns{lun}, nil)
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(api.Luns{lun}, nil)
	mockAPI.EXPECT().LunGetByName(ctx, gomock.Any()).Times(1).Return(&lun, nil)
	mockAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Return(&api.Volume{
		Size: "1073741824",
		UUID: "bucket-uuid",
	}, nil).Times(1)
	mockAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Return(&api.Volume{Aggregates: []string{"data"}}, nil).Times(1)
	mockAPI.EXPECT().VolumeSetAutosizePolicy(ctx, "storagePrefix_my_Bucket", "bucket-uuid", api.VolumeAutosizePolicy{
		Mode:                 api.VolumeAutosizeModeGrow,
		GrowThresholdPercent: threshold,
		MaximumSizeBytes:     2576980377,
	}).Return(nil)
	mockAPI.EXPECT().VolumeSetSize(ctx, gomock.Any(), gomock.Any()).Times(1).Return(nil)
	mockAPI.EXPECT().LunSetSize(ctx, gomock.Any(), "2147483648").Return(uint64(2147483648), nil)

	result := d.Resize(ctx, volConfig, uint64(2147483648))

	assert.Nil(t, result)
	assert.Equal(t, "/svm/SVM1/flexvol/storagePrefix_my_Bucket/lun/storagePrefix_my_Lun", volConfig.InternalID)
	assert.Equal(t, api.VolumeAutosizeModeGrow, volConfig.OntapAutosizeMode)
}

func TestOntapSanEconomyVolumeResize_InternalID(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	d.flexvolNamePrefix = "storagePrefix_"
	d.helper = NewTestLUNHelper("storagePrefix_", tridentconfig.ContextCSI)
	volConfig := &storage.VolumeConfig{
		Size:         "1073741824",
		Encryption:   "false",
		FileSystem:   "xfs",
		Name:         "my_Lun",
		InternalName: "storagePrefix_my_Lun",
		InternalID:   "/svm/SVM1/flexvol/storagePrefix_my_Bucket/lun/storagePrefix_my_Lun",
	}
	lun := api.Lun{
		Size:       "1073741824",
		Name:       "/vol/storagePrefix_my_Bucket/storagePrefix_my_Lun",
		VolumeName: "storagePrefix_my_Bucket",
	}

	mockAPI.EXPECT().LunList(ctx, "/vol/storagePrefix_my_Bucket/storagePrefix_my_Lun").Return(api.Luns{lun}, nil)
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(api.Luns{lun}, nil)
	mockAPI.EXPECT().LunGetByName(ctx, gomock.Any()).Times(1).Return(&lun, nil)
	mockAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Return(&api.Volume{Size: "1073741824"}, nil).Times(1)
	mockAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Return(&api.Volume{Aggregates: []string{"data"}}, nil).Times(1)
	mockAPI.EXPECT().VolumeSetSize(ctx, gomock.Any(), gomock.Any()).Times(1).Return(nil)
	mockAPI.EXPECT().LunSetSize(ctx, gomock.Any(), "2147483648").Return(uint64(2147483648), nil)

	result := d.Resize(ctx, volConfig, uint64(2147483648))

	assert.Nil(t, result)
	assert.Equal(t, "/svm/SVM1/flexvol/storagePrefix_my_Bucket/lun/storagePrefix_my_Lun", volConfig.InternalID)
}

func TestOntapSanEconomyVolumeResize_LUNExists(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	d.helper = NewTestLUNHelper("storagePrefix_", tridentconfig.ContextCSI)
	volConfig := &storage.VolumeConfig{
		Size:       "1073741824",
		Encryption: "false",
		FileSystem: "xfs",
	}

	tests := []struct {
		message string
		isError bool
	}{
		{"volume does not exist", false},
		{"error checking for existing volume", true},
	}
	for _, test := range tests {
		t.Run(test.message, func(t *testing.T) {
			if test.isError {
				mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(nil, errors.New(test.message))
			} else {
				mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(api.Luns{}, nil)
			}

			result := d.Resize(ctx, volConfig, uint64(2147483648))

			assert.Error(t, result)
		})
	}
}

func TestOntapSanEconomyVolumeResize_InvalidLUNSize(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	d.helper = NewTestLUNHelper("storagePrefix_", tridentconfig.ContextCSI)
	volConfig := &storage.VolumeConfig{
		Size:         "1073741824",
		Encryption:   "false",
		FileSystem:   "xfs",
		Name:         "lun-vol1",
		InternalName: "lun_vol1",
		InternalID:   "/svm/SVM1/flexvol/volumeName/lun/lun_vol1",
	}
	luns := []api.Lun{
		{
			Size:       "invalid", // invalid uint64 value
			Name:       "lun_vol1",
			VolumeName: "volumeName",
		},
	}

	mockAPI.EXPECT().LunList(ctx, "/vol/volumeName/lun_vol1").Return(luns, nil)
	mockAPI.EXPECT().LunList(ctx, "/vol/volumeName/*").Return(luns, nil)

	result := d.Resize(ctx, volConfig, uint64(2147483648))

	assert.Error(t, result)
}

func TestOntapSanEconomyVolumeResize_GetSizeFailed(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	d.helper = NewTestLUNHelper("storagePrefix_", tridentconfig.ContextCSI)
	volConfig := &storage.VolumeConfig{
		Size:       "1073741824",
		Encryption: "false",
		FileSystem: "xfs",
	}
	luns := []api.Lun{
		{Size: "1073741824", Name: "lun_vol1", VolumeName: "volumeName"},
	}

	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(luns, nil).Times(2)
	mockAPI.EXPECT().LunGetByName(ctx, gomock.Any()).Return(nil, errors.New("failed to fetch lun"))

	result := d.Resize(ctx, volConfig, uint64(2147483648))

	assert.Error(t, result)
}

func TestOntapSanEconomyVolumeResize_VolumeInfoFailed(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	d.helper = NewTestLUNHelper("storagePrefix_", tridentconfig.ContextCSI)
	volConfig := &storage.VolumeConfig{
		Size:       "1073741824",
		Encryption: "false",
		FileSystem: "xfs",
	}
	lun := api.Lun{
		Size: "1073741824", Name: "lun_vol1",
		VolumeName: "volumeName",
	}
	luns := []api.Lun{lun}

	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(luns, nil).Times(2)
	mockAPI.EXPECT().LunGetByName(ctx, gomock.Any()).Return(&lun, nil)
	mockAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Return(nil, errors.New("failed to get volume info")).Times(2)

	result := d.Resize(ctx, volConfig, uint64(2147483648))

	assert.Error(t, result)
}

func TestOntapSanEconomyVolumeResize_OptimalUnavailableUsesLUNSum(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	d.flexvolNamePrefix = "storagePrefix_"
	d.helper = NewTestLUNHelper("storagePrefix_", tridentconfig.ContextCSI)
	volConfig := &storage.VolumeConfig{
		Size:         "1073741824",
		Encryption:   "false",
		FileSystem:   "xfs",
		Name:         "my_Lun",
		InternalName: "storagePrefix_my_Lun",
	}
	const (
		bucketVol       = "storagePrefix_my_Bucket"
		currentLunBytes = uint64(1_073_741_824)
		requestedBytes  = uint64(2_147_483_648)
	)
	lun := api.Lun{
		Size:       strconv.FormatUint(currentLunBytes, 10),
		Name:       "/vol/storagePrefix_my_Bucket/storagePrefix_my_Lun",
		VolumeName: bucketVol,
	}
	expectedFlexvolSize := strconv.FormatUint(requestedBytes, 10)

	mockAPI.EXPECT().LunList(ctx, "/vol/storagePrefix_*/storagePrefix_my_Lun").Return(api.Luns{lun}, nil)
	mockAPI.EXPECT().LunList(ctx, "/vol/storagePrefix_my_Bucket/*").Return(api.Luns{lun}, nil)
	mockAPI.EXPECT().LunGetByName(ctx, gomock.Any()).Return(&lun, nil)
	mockAPI.EXPECT().VolumeInfo(ctx, bucketVol).Return(nil, errors.New("volume info failed")).Times(1)
	mockAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Return(&api.Volume{Aggregates: []string{"data"}}, nil).Times(1)
	mockAPI.EXPECT().VolumeSetSize(ctx, bucketVol, expectedFlexvolSize).Return(nil)
	mockAPI.EXPECT().LunSetSize(ctx, gomock.Any(), expectedFlexvolSize).Return(requestedBytes, nil)

	err := d.Resize(ctx, volConfig, requestedBytes)
	assert.NoError(t, err)
}

func TestOntapSanEconomyVolumeResize_OptimalUnavailableSkipsAutosize(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	threshold := 80
	d.Config.OntapAutosizePolicy = &drivers.OntapAutosizeConfig{
		Mode:                 api.VolumeAutosizeModeGrow,
		GrowThresholdPercent: &threshold,
		MaximumSize:          "20%",
	}
	d.flexvolNamePrefix = "storagePrefix_"
	d.helper = NewTestLUNHelper("storagePrefix_", tridentconfig.ContextCSI)
	volConfig := &storage.VolumeConfig{
		Size:              "1073741824",
		Encryption:        "false",
		FileSystem:        "xfs",
		Name:              "my_Lun",
		InternalName:      "storagePrefix_my_Lun",
		OntapAutosizeMode: api.VolumeAutosizeModeOff,
	}
	const (
		bucketVol       = "storagePrefix_my_Bucket"
		currentLunBytes = uint64(1_073_741_824)
		requestedBytes  = uint64(2_147_483_648)
	)
	lun := api.Lun{
		Size:       strconv.FormatUint(currentLunBytes, 10),
		Name:       "/vol/storagePrefix_my_Bucket/storagePrefix_my_Lun",
		VolumeName: bucketVol,
	}
	expectedFlexvolSize := strconv.FormatUint(requestedBytes, 10)

	mockAPI.EXPECT().LunList(ctx, "/vol/storagePrefix_*/storagePrefix_my_Lun").Return(api.Luns{lun}, nil)
	mockAPI.EXPECT().LunList(ctx, "/vol/storagePrefix_my_Bucket/*").Return(api.Luns{lun}, nil)
	mockAPI.EXPECT().LunGetByName(ctx, gomock.Any()).Return(&lun, nil)
	mockAPI.EXPECT().VolumeInfo(ctx, bucketVol).Return(nil, errors.New("volume info failed")).Times(1)
	mockAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Return(&api.Volume{Aggregates: []string{"data"}}, nil).Times(1)
	mockAPI.EXPECT().VolumeSetSize(ctx, bucketVol, expectedFlexvolSize).Return(nil)
	mockAPI.EXPECT().LunSetSize(ctx, gomock.Any(), expectedFlexvolSize).Return(requestedBytes, nil)

	err := d.Resize(ctx, volConfig, requestedBytes)

	assert.NoError(t, err)
	assert.Equal(t, api.VolumeAutosizeModeOff, volConfig.OntapAutosizeMode)
}

func TestOntapSanEconomyVolumeResize_SizeError(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	d.helper = NewTestLUNHelper("storagePrefix_", tridentconfig.ContextCSI)
	volConfig := &storage.VolumeConfig{
		Size:       "1073741824",
		Encryption: "false",
		FileSystem: "xfs",
	}

	tests := []struct {
		message       string
		requestedSize uint64
		currentSize   string
		expectError   bool
	}{
		{"same size", 1073741824, "1073741824", false},
		{"requested size is less than current size", 1073741824, "2147483648", true},
	}
	for _, test := range tests {
		t.Run(test.message, func(t *testing.T) {
			lun := api.Lun{
				Size: test.currentSize, Name: "lun_vol1",
				VolumeName: "volumeName",
			}
			luns := make([]api.Lun, 0)
			luns = append(luns, lun)

			mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(luns, nil).Times(2)
			mockAPI.EXPECT().LunGetByName(ctx, gomock.Any()).Return(&lun, nil)
			if !test.expectError {
				mockAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Return(&api.Volume{}, nil)
			}

			result := d.Resize(ctx, volConfig, test.requestedSize)

			if test.expectError {
				assert.Error(t, result)
			} else {
				assert.NoError(t, result)
			}
		})
	}
}

func TestOntapSanEconomyVolumeResize_WithInvalidVolumeSizeLimit(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	d.helper = NewTestLUNHelper("storagePrefix_", tridentconfig.ContextCSI)
	d.Config.LimitVolumeSize = "invalid-value" // invalid int value
	volConfig := &storage.VolumeConfig{
		Size:       "1073741824",
		Encryption: "false",
		FileSystem: "xfs",
	}
	lun := api.Lun{
		Size: "1073741824", Name: "lun_vol1",
		VolumeName: "volumeName",
	}
	luns := []api.Lun{lun}

	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(luns, nil).Times(2)
	mockAPI.EXPECT().LunGetByName(ctx, gomock.Any()).Return(&lun, nil)
	mockAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Return(&api.Volume{Aggregates: []string{"aggr"}}, nil).Times(2)

	result := d.Resize(ctx, volConfig, uint64(2147483648))

	assert.Error(t, result)
}

func TestOntapSanEconomyVolumeResize_OverSizeLimit(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	d.helper = NewTestLUNHelper("storagePrefix_", tridentconfig.ContextCSI)
	d.Config.LimitVolumeSize = "2GB"
	volConfig := &storage.VolumeConfig{
		Size:       "1073741824",
		Encryption: "false",
		FileSystem: "xfs",
	}
	lun := api.Lun{
		Size: "1073741824", Name: "lun_vol1",
		VolumeName: "volumeName",
	}
	luns := []api.Lun{lun}

	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(luns, nil).Times(2)
	mockAPI.EXPECT().LunGetByName(ctx, gomock.Any()).Return(&lun, nil)
	mockAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Return(&api.Volume{Aggregates: []string{"aggr"}}, nil).Times(2)

	result := d.Resize(ctx, volConfig, uint64(2147483648))

	assert.Error(t, result)
}

func TestOntapSanEconomyVolumeResize_OverPoolSizeLimit_OneLUN(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	d.helper = NewTestLUNHelper("storagePrefix_", tridentconfig.ContextCSI)
	d.Config.LimitVolumePoolSize = "2g"
	volConfig := &storage.VolumeConfig{
		Size:       "1073741824",
		Encryption: "false",
		FileSystem: "xfs",
	}
	lun := api.Lun{
		Size:       "1073741824",
		Name:       "lun_vol1",
		VolumeName: "volumeName",
	}
	flexvol := &api.Volume{
		Aggregates: []string{"aggr"},
		Size:       "1073741824",
	}
	luns := []api.Lun{lun}

	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(luns, nil).Times(2)
	mockAPI.EXPECT().LunGetByName(ctx, gomock.Any()).Return(&lun, nil)
	mockAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Return(flexvol, nil).Times(2)

	result := d.Resize(ctx, volConfig, uint64(3221225472))

	assert.Error(t, result)
	ok, _ := utilserrors.HasUnsupportedCapacityRangeError(result)
	assert.True(t, ok)
}

func TestOntapSanEconomyVolumeResize_OverPoolSizeLimit_MultipleLUNs(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	d.helper = NewTestLUNHelper("storagePrefix_", tridentconfig.ContextCSI)
	d.Config.LimitVolumePoolSize = "5g"
	volConfig := &storage.VolumeConfig{
		Size:       "1073741824",
		Encryption: "false",
		FileSystem: "xfs",
	}
	lun1 := api.Lun{
		Size:       "1073741824",
		Name:       "lun1",
		VolumeName: "volumeName",
	}
	lun2 := api.Lun{
		Size:       "3221225472",
		Name:       "lun2",
		VolumeName: "volumeName",
	}
	flexvol := &api.Volume{
		Aggregates: []string{"aggr"},
		Size:       "1073741824",
	}
	luns := []api.Lun{lun1, lun2}

	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(luns, nil).Times(2)
	mockAPI.EXPECT().LunGetByName(ctx, gomock.Any()).Return(&lun1, nil)
	mockAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Return(flexvol, nil).Times(2)

	result := d.Resize(ctx, volConfig, uint64(3221225472))

	assert.Error(t, result)
	ok, _ := utilserrors.HasUnsupportedCapacityRangeError(result)
	assert.True(t, ok)
}

func TestOntapSanEconomyVolumeResize_VolumeSetSizeFailed(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	d.helper = NewTestLUNHelper("storagePrefix_", tridentconfig.ContextCSI)
	volConfig := &storage.VolumeConfig{
		Size:       "1073741824",
		Encryption: "false",
		FileSystem: "xfs",
	}
	lun := api.Lun{
		Size: "1073741824", Name: "lun_vol1",
		VolumeName: "volumeName",
	}
	luns := []api.Lun{lun}

	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(luns, nil).Times(2)
	mockAPI.EXPECT().LunGetByName(ctx, gomock.Any()).Return(&lun, nil)
	mockAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Return(&api.Volume{Size: "1073741824"}, nil).Times(1)
	mockAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Return(&api.Volume{Aggregates: []string{"aggr"}}, nil).Times(1)
	mockAPI.EXPECT().VolumeSetSize(ctx, gomock.Any(), gomock.Any()).Return(errors.New("failed to set volume size"))

	result := d.Resize(ctx, volConfig, uint64(2147483648))

	assert.Error(t, result)
}

func TestOntapSanEconomyVolumeResize_LunSetSizeFailed(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	d.helper = NewTestLUNHelper("storagePrefix_", tridentconfig.ContextCSI)
	volConfig := &storage.VolumeConfig{
		Size:       "1073741824",
		Encryption: "false",
		FileSystem: "xfs",
	}
	lun := api.Lun{
		Size: "1073741824", Name: "lun_vol1",
		VolumeName: "volumeName",
	}
	luns := []api.Lun{lun}

	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(luns, nil).Times(2)
	mockAPI.EXPECT().LunGetByName(ctx, gomock.Any()).Return(&lun, nil)
	mockAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Return(&api.Volume{Size: "1073741824"}, nil).Times(1)
	mockAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Return(&api.Volume{Aggregates: []string{"aggr"}}, nil).Times(1)
	mockAPI.EXPECT().VolumeSetSize(ctx, gomock.Any(), gomock.Any()).Return(nil)
	mockAPI.EXPECT().LunSetSize(ctx, gomock.Any(), "2147483648").Return(uint64(2147483648),
		errors.New("failed to set lun size"))

	result := d.Resize(ctx, volConfig, uint64(2147483648))

	assert.Error(t, result)
}

func TestOntapSanEconomyVolumeResize_FlexvolBiggerThanLUN(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	d.helper = NewTestLUNHelper("storagePrefix_", tridentconfig.ContextCSI)
	volConfig := &storage.VolumeConfig{
		Size:       "1073741824",
		Encryption: "false",
		FileSystem: "xfs",
	}
	lun := api.Lun{
		Size: "1073741824", Name: "lun_vol1",
		VolumeName: "volumeName",
	}
	luns := []api.Lun{lun}

	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(luns, nil).Times(2)
	mockAPI.EXPECT().LunGetByName(ctx, gomock.Any()).Return(&lun, nil)
	mockAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Return(&api.Volume{Size: "1073741824"}, nil).Times(1)
	mockAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Return(&api.Volume{Aggregates: []string{"aggr"}}, nil).Times(1)
	mockAPI.EXPECT().VolumeSetSize(ctx, gomock.Any(), gomock.Any()).Return(nil).Times(2)
	mockAPI.EXPECT().LunSetSize(ctx, gomock.Any(), gomock.Any()).Return(uint64(16106127360), nil)
	mockAPI.EXPECT().VolumeSize(ctx, gomock.Any()).Return(uint64(2147483648), nil)

	result := d.Resize(ctx, volConfig, uint64(2147483648))

	assert.NoError(t, result)
}

func TestOntapSanEconomyVolumeResize_VolumeSizeFailed(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	d.helper = NewTestLUNHelper("storagePrefix_", tridentconfig.ContextCSI)
	volConfig := &storage.VolumeConfig{
		Size:       "1073741824",
		Encryption: "false",
		FileSystem: "xfs",
	}
	lun := api.Lun{
		Size: "1073741824", Name: "lun_vol1",
		VolumeName: "volumeName",
	}
	luns := []api.Lun{lun}

	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(luns, nil).Times(2)
	mockAPI.EXPECT().LunGetByName(ctx, gomock.Any()).Return(&lun, nil)
	mockAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Return(&api.Volume{Size: "1073741824"}, nil).Times(1)
	mockAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Return(&api.Volume{Aggregates: []string{"aggr"}}, nil).Times(1)
	mockAPI.EXPECT().VolumeSetSize(ctx, gomock.Any(), gomock.Any()).Return(nil).Times(2)
	mockAPI.EXPECT().LunSetSize(ctx, gomock.Any(), gomock.Any()).Return(uint64(16106127360), nil)
	mockAPI.EXPECT().VolumeSize(ctx, gomock.Any()).Return(uint64(2147483648), errors.New("failed to get volume size"))

	result := d.Resize(ctx, volConfig, uint64(2147483648))

	assert.NoError(t, result)
}

func TestOntapSanEconomyVolumeResize_VolumeSetSizeFailed2(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	d.helper = NewTestLUNHelper("storagePrefix_", tridentconfig.ContextCSI)
	volConfig := &storage.VolumeConfig{
		Size:       "1073741824",
		Encryption: "false",
		FileSystem: "xfs",
	}
	lun := api.Lun{
		Size: "1073741824", Name: "lun_vol1",
		VolumeName: "volumeName",
	}
	luns := []api.Lun{lun}

	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(luns, nil).Times(2)
	mockAPI.EXPECT().LunGetByName(ctx, gomock.Any()).Return(&lun, nil)
	mockAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Return(&api.Volume{Size: "1073741824"}, nil).Times(1)
	mockAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Return(&api.Volume{Aggregates: []string{"aggr"}}, nil).Times(1)
	mockAPI.EXPECT().VolumeSetSize(ctx, gomock.Any(), gomock.Any()).Return(nil)
	mockAPI.EXPECT().LunSetSize(ctx, gomock.Any(), gomock.Any()).Return(uint64(16106127360), nil)
	mockAPI.EXPECT().VolumeSetSize(ctx, gomock.Any(), gomock.Any()).Return(errors.New("failed to set volume size"))

	result := d.Resize(ctx, volConfig, uint64(2147483648))

	assert.NoError(t, result)
}

func TestOntapSanEconomyInitialize(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	d.Config.CommonStorageDriverConfig = nil
	commonConfig := &drivers.CommonStorageDriverConfig{
		Version:           1,
		StorageDriverName: "ontap-san-economy",
		BackendName:       "myOntapSanEcoBackend",
		DriverContext:     tridentconfig.ContextCSI,
		DebugTraceFlags:   debugTraceFlags,
		StoragePrefix:     new("san-eco-"),
	}
	commonConfigJSON := `
	{
	    "managementLIF":     "10.0.207.8",
	    "dataLIF":           "10.0.207.7",
	    "svm":               "SVM1",
	    "aggregate":         "data",
	    "username":          "admin",
	    "password":          "password",
	    "storageDriverName": "ontap-san-economy",
	    "storagePrefix":     "san-eco",
	    "debugTraceFlags":   {"method": true, "api": true},
	    "version":1
	}`
	secrets := map[string]string{
		"clientcertificate": "dummy-certificate",
	}
	authResponse := api.IscsiInitiatorAuth{
		SVMName:  "SVM1",
		AuthType: "None",
	}
	d.telemetry = &Telemetry{
		Plugin: d.Name(),
		SVM:    "SVM1",
		Driver: d,
		done:   make(chan struct{}),
	}
	d.telemetry.TridentVersion = tridentconfig.OrchestratorVersion.String()
	d.telemetry.TridentBackendUUID = BackendUUID
	d.telemetry.StoragePrefix = "trident_"
	hostname, _ := os.Hostname()
	message, _ := json.Marshal(d.GetTelemetry())

	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)
	mockAPI.EXPECT().NetInterfaceGetDataLIFs(ctx, "iscsi").Return(upDataLIFs("10.0.207.7"), nil)
	mockAPI.EXPECT().GetSVMAggregateNames(ctx).AnyTimes().Return([]string{ONTAPTEST_VSERVER_AGGR_NAME}, nil)
	mockAPI.EXPECT().GetSVMAggregateAttributes(gomock.Any()).AnyTimes().Return(
		map[string]string{ONTAPTEST_VSERVER_AGGR_NAME: "vmdisk"}, nil,
	)
	mockAPI.EXPECT().IscsiInitiatorGetDefaultAuth(ctx).Return(authResponse, nil)
	mockAPI.EXPECT().EmsAutosupportLog(ctx, "ontap-san-economy", "1", false, "heartbeat", hostname, string(message), 1,
		"trident", 5).AnyTimes()
	mockAPI.EXPECT().GetSVMUUID().Return("SVM1-uuid")

	result := d.Initialize(ctx, "csi", commonConfigJSON, commonConfig, secrets, BackendUUID)

	assert.NoError(t, result)
	assert.Equal(t, "trident_lun_pool_san_eco_", d.flexvolNamePrefix, "Invalid FlexvolNamePrefix")
	assert.Same(t, sanEconomyFlexvolLocks, d.flexvolLocks, "FlexVol locks are not shared between backends")
}

func TestOntapSanEconomyInitialize_WithNameTemplate(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)
	mockAPI.EXPECT().IsREST().AnyTimes().Return(false)
	mockAPI.EXPECT().SupportsFeature(gomock.Any(), api.BalancedPlacement).AnyTimes().Return(false)

	d := newTestOntapSanEcoDriver(t, ONTAPTEST_LOCALHOST, "0", ONTAPTEST_VSERVER_AGGR_NAME, true, nil, mockAPI)
	stopTelemetryOnCleanup(t, d)
	d.Config.CommonStorageDriverConfig = nil
	d.API = mockAPI
	d.ips = []string{"127.0.0.1"}

	commonConfig := &drivers.CommonStorageDriverConfig{
		Version:           1,
		StorageDriverName: "ontap-san-economy",
		BackendName:       "myOntapSanEcoBackend",
		DriverContext:     tridentconfig.ContextCSI,
		DebugTraceFlags:   debugTraceFlags,
		StoragePrefix:     new("storagePrefix_"),
	}
	commonConfigJSON := `
	{
	    "managementLIF":     "10.0.207.8",
	    "dataLIF":           "10.0.207.7",
	    "svm":               "SVM1",
	    "aggregate":         "data",
		"defaults": {
				"nameTemplate": "{{.config.StorageDriverName}}_{{.labels.Cluster}}_{{.volume.Namespace}}_{{.volume.RequestName}}"
		},
	    "username":          "admin",
	    "password":          "password",
	    "storageDriverName": "ontap-san-economy",
	    "storagePrefix":     "san-eco",
	    "debugTraceFlags":   {"method": true, "api": true},
	    "version":1
	}`
	secrets := map[string]string{
		"clientcertificate": "dummy-certificate",
	}
	authResponse := api.IscsiInitiatorAuth{
		SVMName:  "SVM1",
		AuthType: "None",
	}

	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)
	mockAPI.EXPECT().EmsAutosupportLog(ctx, "ontap-san-economy", "1", false, "heartbeat", gomock.Any(),
		gomock.Any(), 1, "trident", 5).AnyTimes()
	mockAPI.EXPECT().NetInterfaceGetDataLIFs(ctx, "iscsi").Return(upDataLIFs("10.0.207.7"), nil)
	mockAPI.EXPECT().GetSVMAggregateNames(ctx).AnyTimes().Return([]string{ONTAPTEST_VSERVER_AGGR_NAME}, nil)
	mockAPI.EXPECT().GetSVMAggregateAttributes(gomock.Any()).AnyTimes().Return(
		map[string]string{ONTAPTEST_VSERVER_AGGR_NAME: "vmdisk"}, nil,
	)
	mockAPI.EXPECT().IsSVMDRCapable(ctx).Return(true, nil).AnyTimes()
	mockAPI.EXPECT().IscsiInitiatorGetDefaultAuth(ctx).Return(authResponse, nil)
	mockAPI.EXPECT().GetSVMUUID().Return("SVM1-uuid")

	result := d.Initialize(ctx, "csi", commonConfigJSON, commonConfig, secrets, BackendUUID)
	assert.NoError(t, result)

	nameTemplate := "{{.config.StorageDriverName}}_{{.labels.Cluster}}_{{.volume.Namespace}}_{{.volume.RequestName}}_{{slice .volume.Name 4 9}}"
	assert.Equal(t, nameTemplate, d.physicalPools["data"].InternalAttributes()[NameTemplate])
}

func TestOntapSanEconomyInitialize_NameTemplateDefineInStoragePool(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)
	mockAPI.EXPECT().IsREST().AnyTimes().Return(false)
	mockAPI.EXPECT().SupportsFeature(gomock.Any(), api.BalancedPlacement).AnyTimes().Return(false)

	d := newTestOntapSanEcoDriver(t, ONTAPTEST_LOCALHOST, "0", ONTAPTEST_VSERVER_AGGR_NAME, true, nil, mockAPI)
	stopTelemetryOnCleanup(t, d)
	d.Config.CommonStorageDriverConfig = nil
	d.API = mockAPI
	d.ips = []string{"127.0.0.1"}

	commonConfig := &drivers.CommonStorageDriverConfig{
		Version:           1,
		StorageDriverName: "ontap-san-economy",
		BackendName:       "myOntapSanEcoBackend",
		DriverContext:     tridentconfig.ContextCSI,
		DebugTraceFlags:   debugTraceFlags,
		StoragePrefix:     new("storagePrefix_"),
	}
	commonConfigJSON := `
	{
	    "managementLIF":     "10.0.207.8",
	    "dataLIF":           "10.0.207.7",
	    "svm":               "SVM1",
	    "aggregate":         "data",
		"storage": [
	     {
	        "defaults":
	         {
	               "nameTemplate": "pool_{{.labels.Cluster}}_{{.volume.Namespace}}_{{.volume.RequestName}}"
	         }
	     }
	    ],
	    "username":          "admin",
	    "password":          "password",
	    "storageDriverName": "ontap-san-economy",
	    "storagePrefix":     "san-eco",
	    "debugTraceFlags":   {"method": true, "api": true},
	    "version":1
	}`
	secrets := map[string]string{
		"clientcertificate": "dummy-certificate",
	}
	authResponse := api.IscsiInitiatorAuth{
		SVMName:  "SVM1",
		AuthType: "None",
	}

	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)
	mockAPI.EXPECT().EmsAutosupportLog(ctx, "ontap-san-economy", "1", false, "heartbeat", gomock.Any(),
		gomock.Any(), 1, "trident", 5).AnyTimes()
	mockAPI.EXPECT().NetInterfaceGetDataLIFs(ctx, "iscsi").Return(upDataLIFs("10.0.207.7"), nil)
	mockAPI.EXPECT().GetSVMAggregateNames(ctx).AnyTimes().Return([]string{ONTAPTEST_VSERVER_AGGR_NAME}, nil)
	mockAPI.EXPECT().GetSVMAggregateAttributes(gomock.Any()).AnyTimes().Return(
		map[string]string{ONTAPTEST_VSERVER_AGGR_NAME: "vmdisk"}, nil,
	)
	mockAPI.EXPECT().IsSVMDRCapable(ctx).Return(true, nil).AnyTimes()
	mockAPI.EXPECT().IscsiInitiatorGetDefaultAuth(ctx).Return(authResponse, nil)
	mockAPI.EXPECT().GetSVMUUID().Return("SVM1-uuid")

	result := d.Initialize(ctx, "csi", commonConfigJSON, commonConfig, secrets, BackendUUID)
	assert.NoError(t, result)

	expectedNameTemplate := "pool_{{.labels.Cluster}}_{{.volume.Namespace}}_{{.volume.RequestName}}_{{slice .volume.Name 4 9}}"
	for _, pool := range d.virtualPools {
		assert.Equal(t, expectedNameTemplate, pool.InternalAttributes()[NameTemplate])
	}
}

func TestOntapSanEconomyInitialize_NameTemplateDefineInBothPool(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)
	mockAPI.EXPECT().IsREST().AnyTimes().Return(false)
	mockAPI.EXPECT().SupportsFeature(gomock.Any(), api.BalancedPlacement).AnyTimes().Return(false)

	d := newTestOntapSanEcoDriver(t, ONTAPTEST_LOCALHOST, "0", ONTAPTEST_VSERVER_AGGR_NAME, true, nil, mockAPI)
	stopTelemetryOnCleanup(t, d)
	d.Config.CommonStorageDriverConfig = nil
	d.API = mockAPI
	d.ips = []string{"127.0.0.1"}

	defer mockCtrl.Finish()
	commonConfig := &drivers.CommonStorageDriverConfig{
		Version:           1,
		StorageDriverName: "ontap-san-economy",
		BackendName:       "myOntapSanEcoBackend",
		DriverContext:     tridentconfig.ContextCSI,
		DebugTraceFlags:   debugTraceFlags,
		StoragePrefix:     new("storagePrefix_"),
	}
	commonConfigJSON := `
	{
	    "managementLIF":     "10.0.207.8",
	    "dataLIF":           "10.0.207.7",
	    "svm":               "SVM1",
	    "aggregate":         "data",
		"defaults": {
				"nameTemplate": "{{.config.StorageDriverName}}_{{.labels.Cluster}}_{{.volume.Namespace}}_{{.volume.RequestName}}"
		},
		"storage": [
	     {
	        "defaults":
	         {
	               "nameTemplate": "pool_{{.labels.Cluster}}_{{.volume.Namespace}}_{{.volume.RequestName}}"
	         }
	     }
	    ],
	    "username":          "admin",
	    "password":          "password",
	    "storageDriverName": "ontap-san-economy",
	    "storagePrefix":     "san-eco",
	    "debugTraceFlags":   {"method": true, "api": true},
	    "version":1
	}`
	secrets := map[string]string{
		"clientcertificate": "dummy-certificate",
	}
	authResponse := api.IscsiInitiatorAuth{
		SVMName:  "SVM1",
		AuthType: "None",
	}

	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)
	mockAPI.EXPECT().EmsAutosupportLog(ctx, "ontap-san-economy", "1", false, "heartbeat", gomock.Any(),
		gomock.Any(), 1, "trident", 5).AnyTimes()
	mockAPI.EXPECT().NetInterfaceGetDataLIFs(ctx, "iscsi").Return(upDataLIFs("10.0.207.7"), nil)
	mockAPI.EXPECT().GetSVMAggregateNames(ctx).AnyTimes().Return([]string{ONTAPTEST_VSERVER_AGGR_NAME}, nil)
	mockAPI.EXPECT().GetSVMAggregateAttributes(gomock.Any()).AnyTimes().Return(
		map[string]string{ONTAPTEST_VSERVER_AGGR_NAME: "vmdisk"}, nil,
	)
	mockAPI.EXPECT().IsSVMDRCapable(ctx).Return(true, nil).AnyTimes()
	mockAPI.EXPECT().IscsiInitiatorGetDefaultAuth(ctx).Return(authResponse, nil)
	mockAPI.EXPECT().GetSVMUUID().Return("SVM1-uuid")

	result := d.Initialize(ctx, "csi", commonConfigJSON, commonConfig, secrets, BackendUUID)
	assert.NoError(t, result)

	expectedNameTemplate := "pool_{{.labels.Cluster}}_{{.volume.Namespace}}_{{.volume.RequestName}}_{{slice .volume.Name 4 9}}"
	for _, pool := range d.virtualPools {
		assert.Equal(t, expectedNameTemplate, pool.InternalAttributes()[NameTemplate])
	}
}

func TestOntapSanEconomyInitialize_InvalidConfig(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	d.Config.CommonStorageDriverConfig = nil
	commonConfig := &drivers.CommonStorageDriverConfig{
		Version:           1,
		StorageDriverName: "ontap-san-economy",
		BackendName:       "myOntapSanEcoBackend",
		DriverContext:     tridentconfig.ContextCSI,
		DebugTraceFlags:   debugTraceFlags,
		StoragePrefix:     new("storagePrefix_"),
	}
	commonConfigJSON := `{invalid-json}`
	secrets := map[string]string{
		"clientcertificate": "dummy-certificate",
	}

	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)

	result := d.Initialize(ctx, "csi", commonConfigJSON, commonConfig, secrets, BackendUUID)

	assert.Error(t, result)
}

func TestOntapSanEconomyInitialize_NoDataLIFs(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	commonConfig := &drivers.CommonStorageDriverConfig{
		Version:           1,
		StorageDriverName: "ontap-san-economy",
		BackendName:       "myOntapSanEcoBackend",
		DriverContext:     tridentconfig.ContextCSI,
		DebugTraceFlags:   debugTraceFlags,
		StoragePrefix:     new("storagePrefix_"),
	}
	commonConfigJSON := `
	{
	    "managementLIF":     "10.0.207.8",
	    "dataLIF":           "10.0.207.7",
	    "svm":               "iscsi_vs",
	    "aggregate":         "data",
	    "username":          "admin",
	    "password":          "password",
	    "storageDriverName": "ontap-san-economy",
	    "storagePrefix":     "san-eco",
	    "debugTraceFlags":   {"method": true, "api": true},
	    "version":1
	}`
	secrets := map[string]string{
		"clientcertificate": "dummy-certificate",
	}

	tests := []struct {
		message     string
		expectError bool
	}{
		{"error fetching info", true},
		{"no luns found", false},
	}
	for _, test := range tests {
		t.Run(test.message, func(t *testing.T) {
			mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
			mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)
			if test.expectError {
				mockAPI.EXPECT().NetInterfaceGetDataLIFs(ctx, "iscsi").Return(nil, errors.New(test.message))
			} else {
				mockAPI.EXPECT().NetInterfaceGetDataLIFs(ctx, "iscsi").Return(nil, nil)
			}
			result := initializeWithTelemetryCleanup(t, d, ctx, "csi", commonConfigJSON, commonConfig, secrets, BackendUUID)

			assert.Error(t, result)
		})
	}
}

func TestOntapSanEconomyInitialize_NumOfLUNs(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)

	commonConfig := &drivers.CommonStorageDriverConfig{
		Version:           1,
		StorageDriverName: "ontap-san-economy",
		BackendName:       "myOntapSanEcoBackend",
		DriverContext:     tridentconfig.ContextCSI,
		DebugTraceFlags:   debugTraceFlags,
		StoragePrefix:     new("storagePrefix_"),
	}
	secrets := map[string]string{
		"clientcertificate": "dummy-certificate",
	}
	authResponse := api.IscsiInitiatorAuth{
		SVMName:  "SVM1",
		AuthType: "None",
	}
	hostname, _ := os.Hostname()

	tests := []struct {
		numOfLUNs   string
		expectError bool
	}{
		{"NaN", true},
		{"100", false},
		{"40", true},
		{"500", true},
	}
	for _, test := range tests {
		t.Run(test.numOfLUNs, func(t *testing.T) {
			d.Config.CommonStorageDriverConfig = nil
			commonConfigJSON := fmt.Sprintf(`
			{
			    "managementLIF":     "10.0.207.8",
			    "dataLIF":           "10.0.207.7",
			    "svm":               "iscsi_vs",
			    "aggregate":         "data",
			    "username":          "admin",
			    "password":          "password",
			    "storageDriverName": "ontap-san-economy",
			    "storagePrefix":     "san-eco",
			    "debugTraceFlags":   {"method": true, "api": true},
			    "version":1,
				"lunsPerFlexvol":    "%v"
			}`, test.numOfLUNs)

			mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
			mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)
			mockAPI.EXPECT().NetInterfaceGetDataLIFs(ctx, "iscsi").Return(upDataLIFs("10.0.207.7"), nil)
			mockAPI.EXPECT().GetSVMAggregateNames(ctx).AnyTimes().Return([]string{ONTAPTEST_VSERVER_AGGR_NAME}, nil)
			mockAPI.EXPECT().GetSVMAggregateAttributes(gomock.Any()).AnyTimes().Return(
				map[string]string{ONTAPTEST_VSERVER_AGGR_NAME: "vmdisk"}, nil,
			)
			mockAPI.EXPECT().EmsAutosupportLog(ctx, "ontap-san-economy", "1", false, "heartbeat", hostname,
				gomock.Any(), 1, "trident", 5).AnyTimes()
			if !test.expectError {
				mockAPI.EXPECT().IscsiInitiatorGetDefaultAuth(ctx).Return(authResponse, nil)
				mockAPI.EXPECT().GetSVMUUID().Return("SVM1-uuid").AnyTimes()
			}

			result := initializeWithTelemetryCleanup(t, d, ctx, "csi", commonConfigJSON, commonConfig, secrets, BackendUUID)

			if test.expectError {
				assert.Error(t, result)
			} else {
				assert.NoError(t, result)
			}
		})
	}
}

func TestOntapSanEconomyInitialize_OtherContext(t *testing.T) {
	commonConfig := &drivers.CommonStorageDriverConfig{
		Version:           1,
		StorageDriverName: "ontap-san-economy",
		BackendName:       "myOntapSanEcoBackend",
		DriverContext:     tridentconfig.ContextCSI,
		DebugTraceFlags:   debugTraceFlags,
		StoragePrefix:     new("storagePrefix_"),
	}
	commonConfigJSON := `
	{
	    "managementLIF":     "10.0.207.8",
	    "dataLIF":           "10.0.207.7",
	    "svm":               "iscsi_vs",
	    "aggregate":         "data",
	    "username":          "admin",
	    "password":          "password",
	    "storageDriverName": "ontap-san-economy",
	    "storagePrefix":     "san-eco",
	    "debugTraceFlags":   {"method": true, "api": true},
	    "version":1
	}`
	secrets := map[string]string{
		"clientcertificate": "dummy-certificate",
	}

	tests := []struct {
		driverContext string
		expectError   bool
	}{
		{"docker", true},
		{"invalid", true},
	}
	for _, test := range tests {
		t.Run(test.driverContext, func(t *testing.T) {
			mockAPI, d := newMockOntapSanEcoDriver(t)
			d.Config.CommonStorageDriverConfig = nil
			mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
			mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)
			mockAPI.EXPECT().NetInterfaceGetDataLIFs(ctx, "iscsi").Return(upDataLIFs("10.0.207.7"), nil)
			mockAPI.EXPECT().GetSVMAggregateNames(ctx).AnyTimes().Return([]string{ONTAPTEST_VSERVER_AGGR_NAME}, nil)
			mockAPI.EXPECT().GetSVMAggregateAttributes(gomock.Any()).AnyTimes().Return(
				map[string]string{ONTAPTEST_VSERVER_AGGR_NAME: "vmdisk"}, nil,
			)

			result := d.Initialize(ctx, tridentconfig.DriverContext(test.driverContext), commonConfigJSON, commonConfig,
				secrets, BackendUUID)

			assert.Error(t, result)
		})
	}
}

func TestOntapSanEconomyInitialize_NoSVMAggregates(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	commonConfig := &drivers.CommonStorageDriverConfig{
		Version:           1,
		StorageDriverName: "ontap-san-economy",
		BackendName:       "myOntapSanEcoBackend",
		DriverContext:     tridentconfig.ContextCSI,
		DebugTraceFlags:   debugTraceFlags,
		StoragePrefix:     new("storagePrefix_"),
	}
	commonConfigJSON := `
	{
	    "managementLIF":     "10.0.207.8",
	    "dataLIF":           "10.0.207.7",
	    "svm":               "iscsi_vs",
	    "aggregate":         "data",
	    "username":          "admin",
	    "password":          "password",
	    "storageDriverName": "ontap-san-economy",
	    "storagePrefix":     "san-eco",
	    "debugTraceFlags":   {"method": true, "api": true},
	    "version":1
	}`
	secrets := map[string]string{
		"clientcertificate": "dummy-certificate",
	}

	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)
	mockAPI.EXPECT().NetInterfaceGetDataLIFs(ctx, "iscsi").Return(upDataLIFs("10.0.207.7"), nil)
	mockAPI.EXPECT().GetSVMAggregateNames(ctx).AnyTimes().Return(nil, errors.New("error getting svm aggregate names"))

	result := d.Initialize(ctx, "csi", commonConfigJSON, commonConfig, secrets, BackendUUID)

	assert.Error(t, result)
}

func TestOntapSanEconomyInitialize_FindFlexvolForLUN(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	d.helper = NewTestLUNHelper("storagePrefix_", tridentconfig.ContextCSI)
	d.lunsPerFlexvol = 1
	vol := &api.Volume{
		Name: "storagePrefix_vol1",
	}
	luns := []api.Lun{
		{Size: "1073741824", Name: "/vol/myBucket/storagePrefix_vol1_snapshot_mySnap", VolumeName: "myLun"},
	}

	mockAPI.EXPECT().VolumeListByAttrs(ctx, gomock.Any()).Return(api.Volumes{vol}, nil)
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(luns, nil).Times(2)
	mockAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Times(1).Return(vol, nil)

	lockedFlexvol, err := d.findFlexvolForLUN(ctx, vol, uint64(1073741824), true, uint64(2147483648), make(map[string]struct{}))
	if lockedFlexvol != nil {
		defer lockedFlexvol.Unlock()
	}

	assert.NoError(t, err)
	assert.NotNil(t, lockedFlexvol)
}

func TestOntapSanEconomyInitialize_FindFlexvolForLUN_InvalidLUNPath(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	d.helper = NewTestLUNHelper("storagePrefix_", tridentconfig.ContextCSI)
	d.lunsPerFlexvol = 1
	vol := &api.Volume{
		Name: "storagePref_vol1",
	}
	luns := []api.Lun{
		{Size: "1073741824", Name: "myBucket/storagePref_vol1_snapshot_mySnap", VolumeName: "myLun"},
	}

	mockAPI.EXPECT().VolumeListByAttrs(ctx, gomock.Any()).Return(api.Volumes{vol}, nil)
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(luns, nil)

	lockedFlexvol, err := d.findFlexvolForLUN(ctx, vol, uint64(1073741824), false, uint64(2147483648), make(map[string]struct{}))
	if lockedFlexvol != nil {
		defer lockedFlexvol.Unlock()
	}

	assert.NoError(t, err)
	assert.Nil(t, lockedFlexvol)
}

func TestOntapSanEconomyInitialize_FindFlexvolForLUN_LUNDoesNotExist(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	d.helper = NewTestLUNHelper("storagePrefix_", tridentconfig.ContextCSI)
	d.lunsPerFlexvol = 1
	vol := &api.Volume{
		Name: "storagePrefix_vol1",
	}

	mockAPI.EXPECT().VolumeListByAttrs(ctx, gomock.Any()).Return(api.Volumes{vol}, nil)
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(nil, errors.New("error fetching luns"))

	lockedFlexvol, err := d.findFlexvolForLUN(ctx, vol, uint64(1073741824), false, uint64(2147483648), make(map[string]struct{}))
	if lockedFlexvol != nil {
		defer lockedFlexvol.Unlock()
	}

	assert.Error(t, err)
	assert.Nil(t, lockedFlexvol)
}

func TestOntapSanEconomyInitialize_FindFlexvolForLUN_LimitFlexvolSize_Failed(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	d.helper = NewTestLUNHelper("storagePrefix_", tridentconfig.ContextCSI)
	d.lunsPerFlexvol = 1
	vol := &api.Volume{
		Name: "storagePrefix_vol1",
	}

	mockAPI.EXPECT().VolumeListByAttrs(ctx, gomock.Any()).Return(api.Volumes{vol}, nil)
	mockAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Times(1).Return(nil, errors.New("failed to get volume"))

	lockedFlexvol, err := d.findFlexvolForLUN(ctx, vol, uint64(1073741824), true, uint64(2147483648), make(map[string]struct{}))
	if lockedFlexvol != nil {
		defer lockedFlexvol.Unlock()
	}

	assert.NoError(t, err)
	assert.Nil(t, lockedFlexvol)
}

func TestOntapSanEconomyInitialize_FindFlexvolForLUN_LargeSize(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	d.helper = NewTestLUNHelper("storagePrefix_", tridentconfig.ContextCSI)
	d.lunsPerFlexvol = 1
	vol := &api.Volume{
		Name: "storagePrefix_vol1",
	}
	luns := []api.Lun{
		{Size: "1073741824", Name: "/vol/myBucket/storagePrefix_vol1_snapshot_mySnap", VolumeName: "myLun"},
	}

	mockAPI.EXPECT().VolumeListByAttrs(ctx, gomock.Any()).Return(api.Volumes{vol}, nil)
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(luns, nil)
	mockAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Times(1).Return(vol, nil)

	lockedFlexvol, err := d.findFlexvolForLUN(ctx, vol, uint64(1073741824), true, uint64(1073741824), make(map[string]struct{}))
	if lockedFlexvol != nil {
		defer lockedFlexvol.Unlock()
	}

	assert.NoError(t, err)
	assert.Nil(t, lockedFlexvol)
}

func TestOntapSanEconomyInitialize_FindFlexvolForLUN_MultipleVolumes(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	d.helper = NewTestLUNHelper("storagePrefix_", tridentconfig.ContextCSI)
	d.lunsPerFlexvol = 1
	vol1 := &api.Volume{
		Name: "storagePrefix_vol1",
	}
	vol2 := &api.Volume{
		Name: "storagePrefix_vol2",
	}
	luns := []api.Lun{
		{Size: "1073741824", Name: "/vol/myBucket/storagePrefix_vol1_snapshot_mySnap", VolumeName: "myLun"},
	}

	mockAPI.EXPECT().VolumeListByAttrs(ctx, gomock.Any()).Return(api.Volumes{vol1, vol2}, nil)
	// With shuffle, we might check vol1 or vol2 first. Use AnyTimes() for non-deterministic order
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(luns, nil).AnyTimes()
	mockAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Return(vol1, nil).AnyTimes()
	mockAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Return(vol2, nil).AnyTimes()

	lockedFlexvol, err := d.findFlexvolForLUN(ctx, vol1, uint64(1073741824), true, uint64(2147483648), make(map[string]struct{}))
	if lockedFlexvol != nil {
		defer lockedFlexvol.Unlock()
	}

	assert.NoError(t, err)
	assert.NotNil(t, lockedFlexvol)
}

func TestOntapSanEconomyInitialize_CreateFlexvolForLUN_InvalidSnapshotReserve(t *testing.T) {
	_, d := newMockOntapSanEcoDriver(t)
	vol := &api.Volume{
		Name: "storagePrefix_vol1",
	}
	opts := make(map[string]string)
	pool1 := storage.NewStoragePool(nil, "pool1")
	pool1.InternalAttributes()[SnapshotReserve] = "invalid"
	d.physicalPools = map[string]storage.Pool{"pool1": pool1}

	err := d.createFlexvolForLUN(ctx, "flexvol", vol, opts, pool1)

	assert.Error(t, err)
}

func TestOntapSanEconomyInitialize_CreateFlexvolForLUN_Failed(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	vol := &api.Volume{
		Name:       "storagePrefix_vol1",
		Aggregates: []string{"data"},
	}
	opts := make(map[string]string)
	pool1 := storage.NewStoragePool(nil, "pool1")
	d.physicalPools = map[string]storage.Pool{"pool1": pool1}

	mockAPI.EXPECT().VolumeCreate(ctx, gomock.Any()).Return("", errors.New("failed to create volume"))

	err := d.createFlexvolForLUN(ctx, "flexvol", vol, opts, pool1)

	assert.Error(t, err)
}

// func TestOntapSanEconomyInitialize_CreateFlexvolForLUN_VolumeModifySnapshotDirectoryAccessFailed(t *testing.T) {
//	mockAPI, d := newMockOntapSanEcoDriver(t)
//	vol := &api.Volume{
//		Name:       "storagePrefix_vol1",
//		Aggregates: []string{"data"},
//	}
//	opts := make(map[string]string)
//	pool1 := storage.NewStoragePool(nil, "pool1")
//	d.physicalPools = map[string]storage.Pool{"pool1": pool1}
//
//	mockAPI.EXPECT().VolumeCreate(ctx, gomock.Any()).Return("", nil)
//	mockAPI.EXPECT().VolumeModifySnapshotDirectoryAccess(ctx,
//		gomock.Any(), gomock.Any(), false).Return(errors.New("failed to disable snapshot directory access"))
//	mockAPI.EXPECT().VolumeDestroy(ctx, gomock.Any(), true).Return(errors.New("failed to destroy volume"))
//
//	err := d.createFlexvolForLUN(ctx, "flexvol", vol, opts, pool1)
//
//	assert.Error(t, err)
// }

func TestOntapSanEconomyGetSnapshotEconomy_LUNDoesNotExist(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	snapConfig := &storage.SnapshotConfig{
		InternalName:       "lunName",
		VolumeName:         "volumeName",
		Name:               "lunName",
		VolumeInternalName: "volumeName",
	}

	tests := []struct {
		message     string
		expectError bool
	}{
		{"error fetching info", true},
		{"no luns found", false},
	}
	for _, test := range tests {
		t.Run(test.message, func(t *testing.T) {
			if test.expectError {
				mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(nil, errors.New(test.message))
			} else {
				mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(nil, nil)
			}

			snap, err := d.getSnapshotEconomy(ctx, snapConfig, &d.Config)

			if test.expectError {
				assert.Error(t, err)
				assert.Nil(t, snap)
			} else {
				assert.NoError(t, err)
				assert.Nil(t, snap)
			}
		})
	}
}

func TestOntapSanEconomyGetSnapshotEconomy_LunGetByNameFailed(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	snapConfig := &storage.SnapshotConfig{
		InternalName:       "lunName",
		VolumeName:         "volumeName",
		Name:               "lunName",
		VolumeInternalName: "volumeName",
	}
	luns := []api.Lun{
		{Size: "1073741824", Name: "lun_storagePrefix_volumeName_snapshot_lunName", VolumeName: "volumeName"},
	}

	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(luns, nil)
	mockAPI.EXPECT().LunGetByName(ctx, gomock.Any()).Return(nil, errors.New("failed to get lun by name"))

	snap, err := d.getSnapshotEconomy(ctx, snapConfig, &d.Config)

	assert.Error(t, err)
	assert.Nil(t, snap)
}

func TestOntapSanEconomyGetSnapshotEconomy_InvalidSize(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	snapConfig := &storage.SnapshotConfig{
		InternalName:       "lunName",
		VolumeName:         "volumeName",
		Name:               "lunName",
		VolumeInternalName: "volumeName",
	}
	lun := api.Lun{
		Size: "invalid", Name: "lun_storagePrefix_volumeName_snapshot_lunName",
		VolumeName: "volumeName",
	}
	luns := []api.Lun{lun}

	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(luns, nil)
	mockAPI.EXPECT().LunGetByName(ctx, gomock.Any()).Return(&lun, nil)

	snap, err := d.getSnapshotEconomy(ctx, snapConfig, &d.Config)

	assert.Error(t, err)
	assert.Nil(t, snap)
}

func TestOntapSanEconomyGetLUNSize(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)

	tests := []struct {
		message string
		size    string
	}{
		{"zero size", "0"},
		{"invalid", "invalid"},
	}
	for _, test := range tests {
		t.Run(test.message, func(t *testing.T) {
			mockAPI.EXPECT().LunGetByName(ctx, gomock.Any()).Times(1).Return(&api.Lun{Size: test.size}, nil)

			size, err := d.getLUNSize(ctx, "lun", "vol1")

			assert.Equal(t, uint64(0), size)
			assert.Error(t, err)
		})
	}
}

func TestOntapSanEconomyCreatePrepare(t *testing.T) {
	_, d := newMockOntapSanEcoDriver(t)
	volConfig := &storage.VolumeConfig{
		Size:         "1g",
		Encryption:   "false",
		FileSystem:   "xfs",
		InternalName: "vol1",
	}
	pool := storage.NewStoragePool(nil, "dummyPool")

	d.CreatePrepare(ctx, volConfig, pool)

	assert.NotEqual(t, "", volConfig.InternalName)
}

func TestOntapSanEconomyVolumeCreateFollowup(t *testing.T) {
	ctx := context.Background()
	_, driver := newMockOntapSanEcoDriver(t)
	volConfig := &storage.VolumeConfig{
		Name:         "testVolume",
		InternalName: "trident_lun_pool_trident_1234",
	}
	driver.CreateFollowup(ctx, volConfig)
}

func TestOntapSanEconomyCreatePrepare_StoragePoolUnset(t *testing.T) {
	originalContext := tridentconfig.CurrentDriverContext
	tridentconfig.CurrentDriverContext = tridentconfig.ContextCSI
	defer func() { tridentconfig.CurrentDriverContext = originalContext }()

	_, d := newMockOntapSanEcoDriver(t)
	volConfig := &storage.VolumeConfig{
		Size:             "1g",
		Encryption:       "false",
		FileSystem:       "xfs",
		InternalName:     "vol1",
		ImportNotManaged: false,
	}
	pool := storage.NewStoragePool(nil, "")
	pool.InternalAttributes()[NameTemplate] = "{{.config.StorageDriverName}}_{{.labels.Cluster}}_{{.volume.Namespace}}_{{.volume." + "RequestName}}"

	d.physicalPools = map[string]storage.Pool{"pool1": pool}

	d.CreatePrepare(ctx, volConfig, pool)

	assert.NotEqual(t, "", volConfig.InternalName)
}

func TestOntapSanEconomyCreatePrepare_NilPool(t *testing.T) {
	ctx := context.Background()
	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)
	mockAPI.EXPECT().IsREST().AnyTimes().Return(false)
	mockAPI.EXPECT().SupportsFeature(gomock.Any(), api.BalancedPlacement).AnyTimes().Return(false)

	d := newTestOntapSanEcoDriver(t, ONTAPTEST_LOCALHOST, "0", ONTAPTEST_VSERVER_AGGR_NAME, true, nil, mockAPI)
	d.API = mockAPI
	d.ips = []string{"127.0.0.1"}

	defer mockCtrl.Finish()

	d.Config.NameTemplate = `{{.volume.Name}}_{{.volume.Namespace}}_{{.volume.StorageClass}}`
	volConfig := storage.VolumeConfig{Name: "newVolume", Namespace: "testNamespace", StorageClass: "testSC"}

	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)
	mockAPI.EXPECT().IsSVMDRCapable(ctx).Return(true, nil).AnyTimes()
	mockAPI.EXPECT().GetSVMAggregateNames(ctx).AnyTimes().Return([]string{ONTAPTEST_VSERVER_AGGR_NAME}, nil)
	mockAPI.EXPECT().GetSVMAggregateAttributes(gomock.Any()).AnyTimes().Return(
		map[string]string{ONTAPTEST_VSERVER_AGGR_NAME: "vmdisk"}, nil,
	)

	d.managedPool, d.physicalPools, _, _ = InitializeStoragePoolsCommon(
		ctx, d, d.getStoragePoolAttributes(), d.BackendName())

	d.CreatePrepare(ctx, &volConfig, nil)
	assert.Equal(t, volConfig.InternalName, "newVolume_testNamespace_testSC", "volume name is not set correctly")
}

func TestOntapSanEconomyCreatePrepare_NilPool_templateNotContainVolumeName(t *testing.T) {
	ctx := context.Background()
	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)
	mockAPI.EXPECT().IsREST().AnyTimes().Return(false)
	mockAPI.EXPECT().SupportsFeature(gomock.Any(), api.BalancedPlacement).AnyTimes().Return(false)

	d := newTestOntapSanEcoDriver(t, ONTAPTEST_LOCALHOST, "0", ONTAPTEST_VSERVER_AGGR_NAME, true, nil, mockAPI)
	d.API = mockAPI
	d.ips = []string{"127.0.0.1"}

	defer mockCtrl.Finish()

	d.Config.NameTemplate = `{{.volume.Namespace}}_{{.volume.StorageClass}}_{{slice .volume.Name 4 9}}`
	volConfig := storage.VolumeConfig{Name: "pvc-1234567", Namespace: "testNamespace", StorageClass: "testSC"}

	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)
	mockAPI.EXPECT().IsSVMDRCapable(ctx).Return(true, nil).AnyTimes()
	mockAPI.EXPECT().GetSVMAggregateNames(ctx).AnyTimes().Return([]string{ONTAPTEST_VSERVER_AGGR_NAME}, nil)
	mockAPI.EXPECT().GetSVMAggregateAttributes(gomock.Any()).AnyTimes().Return(
		map[string]string{ONTAPTEST_VSERVER_AGGR_NAME: "vmdisk"}, nil,
	)

	d.managedPool, d.physicalPools, _, _ = InitializeStoragePoolsCommon(
		ctx, d, d.getStoragePoolAttributes(), d.BackendName())

	d.CreatePrepare(ctx, &volConfig, nil)
	assert.Equal(t, volConfig.InternalName, "testNamespace_testSC_12345", "volume name is not set correctly")
}

func TestOntapSanEconomyGetCommonConfig(t *testing.T) {
	_, d := newMockOntapSanEcoDriver(t)

	config := d.GetCommonConfig(ctx)

	assert.NotNil(t, config)
}

func TestOntapSanEconomyEnablePublishEnforcement_FailsCheckingIfLUNExists(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	d.helper = NewTestLUNHelper("storagePrefix_", tridentconfig.ContextCSI)
	volName := "websterj_pvc_63a8ea3d_4213_4753_8b38_2da69c178ed0"
	internalVolName := "pvc_63a8ea3d_4213_4753_8b38_2da69c178ed0"
	volume := &storage.Volume{
		Config: &storage.VolumeConfig{
			Name:         volName,
			InternalName: internalVolName,
			AccessInfo: models.VolumeAccessInfo{
				PublishEnforcement: false,
				IscsiAccessInfo: models.IscsiAccessInfo{
					IscsiLunNumber: 1,
				},
			},
			ImportNotManaged: false,
		},
	}
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(nil, errors.New("ontap api error"))

	err := d.EnablePublishEnforcement(ctx, volume)
	assert.Error(t, err)
	assert.False(t, volume.Config.AccessInfo.PublishEnforcement)
	assert.NotEqual(t, -1, volume.Config.AccessInfo.IscsiAccessInfo.IscsiLunNumber)
}

func TestOntapSanEconomyEnablePublishEnforcement_LUNDoesNotExist(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	d.helper = NewTestLUNHelper("storagePrefix_", tridentconfig.ContextCSI)
	volName := "websterj_pvc_63a8ea3d_4213_4753_8b38_2da69c178ed0"
	internalVolName := "pvc_63a8ea3d_4213_4753_8b38_2da69c178ed0"
	volume := &storage.Volume{
		Config: &storage.VolumeConfig{
			Name:         volName,
			InternalName: internalVolName,
			AccessInfo: models.VolumeAccessInfo{
				PublishEnforcement: false,
				IscsiAccessInfo: models.IscsiAccessInfo{
					IscsiLunNumber: 1,
				},
			},
			ImportNotManaged: false,
		},
	}

	// Add LUNs that do not include the volume.
	luns := []api.Lun{
		{Size: "1073741824", Name: "/vol/myBucket/storagePrefix_vol1_snapshot_mySnap", VolumeName: "myLun"},
	}
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(luns, nil)

	err := d.EnablePublishEnforcement(ctx, volume)
	assert.Error(t, err)
	assert.False(t, volume.Config.AccessInfo.PublishEnforcement)
	assert.NotEqual(t, -1, volume.Config.AccessInfo.IscsiAccessInfo.IscsiLunNumber)
}

func TestOntapSanEconomyEnablePublishEnforcement_FailsToUnmapAllIgroups(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	d.helper = NewTestLUNHelper("storagePrefix_", tridentconfig.ContextCSI)
	volName := "websterj_pvc_63a8ea3d_4213_4753_8b38_2da69c178ed0"
	internalVolName := "pvc_63a8ea3d_4213_4753_8b38_2da69c178ed0"
	volume := &storage.Volume{
		Config: &storage.VolumeConfig{
			Name:         volName,
			InternalName: internalVolName,
			AccessInfo: models.VolumeAccessInfo{
				PublishEnforcement: false,
				IscsiAccessInfo: models.IscsiAccessInfo{
					IscsiLunNumber: 1,
				},
			},
			ImportNotManaged: false,
		},
	}

	// Add LUNs that do include the volume.
	luns := []api.Lun{
		{
			Size:       "1073741824",
			Name:       fmt.Sprintf("/vol/myBucket/storagePrefix_vol1_%s", internalVolName),
			VolumeName: volName,
		},
	}
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(luns, nil)
	mockAPI.EXPECT().LunListIgroupsMapped(ctx, gomock.Any()).Return(nil, errors.New("ontap api error"))

	err := d.EnablePublishEnforcement(ctx, volume)
	assert.Error(t, err)
	assert.False(t, volume.Config.AccessInfo.PublishEnforcement)
	assert.NotEqual(t, -1, volume.Config.AccessInfo.IscsiAccessInfo.IscsiLunNumber)
}

func TestOntapSanEconomyEnablePublishEnforcement_EnablesAccessControl(t *testing.T) {
	mockAPI, d := newMockOntapSanEcoDriver(t)
	d.helper = NewTestLUNHelper("storagePrefix_", tridentconfig.ContextCSI)
	volName := "websterj_pvc_63a8ea3d_4213_4753_8b38_2da69c178ed0"
	internalVolName := "pvc_63a8ea3d_4213_4753_8b38_2da69c178ed0"
	volume := &storage.Volume{
		Config: &storage.VolumeConfig{
			Name:         volName,
			InternalName: internalVolName,
			AccessInfo: models.VolumeAccessInfo{
				PublishEnforcement: false,
				IscsiAccessInfo: models.IscsiAccessInfo{
					IscsiLunNumber: 1,
				},
			},
			ImportNotManaged: false,
		},
	}

	// Add LUNs that do include the volume.
	luns := []api.Lun{
		{
			Size:       "1073741824",
			Name:       fmt.Sprintf("/vol/myBucket/storagePrefix_vol1_%s", internalVolName),
			VolumeName: volName,
		},
	}
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(luns, nil)
	mockAPI.EXPECT().LunListIgroupsMapped(ctx, gomock.Any()).Return(nil, nil)

	err := d.EnablePublishEnforcement(ctx, volume)
	assert.NoError(t, err)
	assert.True(t, volume.Config.AccessInfo.PublishEnforcement)
	assert.Equal(t, int32(-1), volume.Config.AccessInfo.IscsiAccessInfo.IscsiLunNumber)
}

func TestSANEconomyStorageDriverGetBackendState(t *testing.T) {
	mockApi, mockDriver := newMockOntapSanEcoDriver(t)

	mockApi.EXPECT().GetSVMState(gomock.Any()).Return("", errors.New("returning test error"))

	reason, changeMap := mockDriver.GetBackendState(ctx)
	assert.Equal(t, reason, StateReasonSVMUnreachable, "should be 'SVM is not reachable'")
	assert.NotNil(t, changeMap, "should not be nil")
}

func TestCreateLunInternalID(t *testing.T) {
	_, driver := newMockOntapSanEcoDriver(t)

	svm := "fakeSVM"
	flexvol := "fakeFlexVol"
	lun := "fakeLun"
	testString := fmt.Sprintf("/svm/%s/flexvol/%s/lun/%s", svm, flexvol, lun)

	str := driver.CreateLUNInternalID(svm, flexvol, lun)

	assert.Equal(t, testString, str)
}

func TestParseLunInternalID(t *testing.T) {
	_, driver := newMockOntapSanEcoDriver(t)
	testString := "/svm/fakeSVM/flexvol/fakeFlexvol/lun/fakeLun"

	svm, flexvol, lun, err := driver.ParseLunInternalID(testString)

	assert.NoError(t, err, "unexpected error found while parsing InternalId")
	assert.Equal(t, svm, "fakeSVM")
	assert.Equal(t, flexvol, "fakeFlexvol")
	assert.Equal(t, lun, "fakeLun")
}

func TestParseLunInternalIdWithMissingSVM(t *testing.T) {
	_, driver := newMockOntapSanEcoDriver(t)
	testString := "/flexvol/fakeFlexvol/lun/fakeLun"

	_, _, _, err := driver.ParseLunInternalID(testString)

	assert.Error(t, err, "expected an error when SVM Name is missing")
}

func TestSANEconomyStorageDriver_ProcessGroupSnapshot(t *testing.T) {
	ctx := context.Background()

	driver := &SANEconomyStorageDriver{
		helper:       &LUNHelper{}, // fill as needed for your code
		flexvolLocks: locks.NewGCNamedMutex(),
		Config: drivers.OntapStorageDriverConfig{
			CommonStorageDriverConfig: &drivers.CommonStorageDriverConfig{
				StorageDriverName: "testDriver",
				DebugTraceFlags:   map[string]bool{},
			},
			SVM: "svm1",
		},
	}

	volConfigs := []*storage.VolumeConfig{
		{Name: "pvcA", InternalName: "volA", InternalID: "/svm/svm1/flexvol/volA/lun/lunA"},
		{Name: "pvcB", InternalName: "volB", InternalID: "/svm/svm1/flexvol/volB/lun/lunB"},
	}

	groupCfg := &storage.GroupSnapshotConfig{
		Name:         "groupsnapshot-12345678-1234-1234-1234-123456789abc",
		InternalName: "groupsnapshot-12345678-1234-1234-1234-123456789abc",
		VolumeNames:  []string{"pvcA", "pvcB"},
	}

	created := "2021-01-01T00:00:00Z"

	snapName, _ := storage.ConvertGroupSnapshotID(groupCfg.ID())

	type testCase struct {
		name        string
		setupAPI    func(mockAPI *mockapi.MockOntapAPI)
		setupDrv    func(d *SANEconomyStorageDriver)
		assertErr   assert.ErrorAssertionFunc
		expectSnaps int
	}

	tests := []testCase{
		{
			name: "all succeed",
			setupAPI: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeSnapshotInfo(ctx, snapName, "volA").Return(api.Snapshot{CreateTime: created, Name: snapName}, nil)
				mockAPI.EXPECT().VolumeSnapshotInfo(ctx, snapName, "volB").Return(api.Snapshot{CreateTime: created, Name: snapName}, nil)
				mockAPI.EXPECT().LunCloneCreate(ctx, "volA", gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
				mockAPI.EXPECT().LunCloneCreate(ctx, "volB", gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
				mockAPI.EXPECT().LunGetByName(ctx, gomock.Any()).Return(&api.Lun{Size: "100"}, nil).AnyTimes()
				mockAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Return(&api.Volume{}, nil).AnyTimes()
				mockAPI.EXPECT().VolumeSnapshotDeleteWithRetry(ctx, gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
				mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return([]api.Lun{}, nil).AnyTimes()
				mockAPI.EXPECT().VolumeSetSize(ctx, gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
				mockAPI.EXPECT().VolumeSize(ctx, gomock.Any()).Return(uint64(100), nil).AnyTimes()
				mockAPI.EXPECT().LunSetSize(ctx, gomock.Any(), gomock.Any()).Return(uint64(100), nil).AnyTimes()
			},
			setupDrv:    func(d *SANEconomyStorageDriver) {},
			assertErr:   assert.NoError,
			expectSnaps: 2,
		},
		{
			name: "snapshot info fails for one",
			setupAPI: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeSnapshotInfo(ctx, snapName, "volA").Return(api.Snapshot{}, fmt.Errorf("api error"))
				mockAPI.EXPECT().VolumeSnapshotInfo(ctx, snapName, "volB").Return(api.Snapshot{CreateTime: "2021-01-01T00:00:00Z", Name: snapName}, nil)
				mockAPI.EXPECT().LunCloneCreate(ctx, "volB", gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
				mockAPI.EXPECT().LunGetByName(ctx, gomock.Any()).Return(&api.Lun{Size: "100"}, nil).AnyTimes()
				mockAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Return(&api.Volume{}, nil).AnyTimes()
				mockAPI.EXPECT().VolumeSnapshotDeleteWithRetry(ctx, gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
				mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return([]api.Lun{}, nil).AnyTimes()
				mockAPI.EXPECT().VolumeSetSize(ctx, gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
				mockAPI.EXPECT().VolumeSize(ctx, gomock.Any()).Return(uint64(100), nil).AnyTimes()
				mockAPI.EXPECT().LunSetSize(ctx, gomock.Any(), gomock.Any()).Return(uint64(100), nil).AnyTimes()
			},
			setupDrv:    func(d *SANEconomyStorageDriver) {},
			assertErr:   assert.Error,
			expectSnaps: 1,
		},
		{
			name: "clone fails for one",
			setupAPI: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeSnapshotInfo(ctx, snapName, "volA").Return(api.Snapshot{CreateTime: "2021-01-01T00:00:00Z", Name: snapName}, nil)
				mockAPI.EXPECT().VolumeSnapshotInfo(ctx, snapName, "volB").Return(api.Snapshot{CreateTime: "2021-01-01T00:00:00Z", Name: snapName}, nil)
				mockAPI.EXPECT().LunCloneCreate(ctx, "volA", gomock.Any(), gomock.Any(), gomock.Any()).Return(fmt.Errorf("clone error"))
				mockAPI.EXPECT().LunCloneCreate(ctx, "volB", gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
				mockAPI.EXPECT().LunGetByName(ctx, gomock.Any()).Return(&api.Lun{Size: "100"}, nil).AnyTimes()
				mockAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Return(&api.Volume{}, nil).AnyTimes()
				mockAPI.EXPECT().VolumeSnapshotDeleteWithRetry(ctx, gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
				mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return([]api.Lun{}, nil).AnyTimes()
				mockAPI.EXPECT().VolumeSetSize(ctx, gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
				mockAPI.EXPECT().VolumeSize(ctx, gomock.Any()).Return(uint64(100), nil).AnyTimes()
				mockAPI.EXPECT().LunSetSize(ctx, gomock.Any(), gomock.Any()).Return(uint64(100), nil).AnyTimes()
			},
			setupDrv:    func(d *SANEconomyStorageDriver) {},
			assertErr:   assert.Error,
			expectSnaps: 1,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			mockCtrl := gomock.NewController(t)
			defer mockCtrl.Finish()
			mockAPI := mockapi.NewMockOntapAPI(mockCtrl)
			driver.API = mockAPI

			if test.setupAPI != nil {
				test.setupAPI(mockAPI)
			}
			if test.setupDrv != nil {
				test.setupDrv(driver)
			}

			snaps, err := driver.ProcessGroupSnapshot(ctx, groupCfg, volConfigs)
			test.assertErr(t, err)
			assert.Equal(t, test.expectSnaps, len(snaps))
		})
	}
}

func TestSANEconomyStorageDriver_destroyBucketSnapshots(t *testing.T) {
	ctx := context.Background()

	driver := &SANEconomyStorageDriver{
		flexvolLocks: locks.NewGCNamedMutex(),
		Config: drivers.OntapStorageDriverConfig{
			CommonStorageDriverConfig: &drivers.CommonStorageDriverConfig{
				StorageDriverName: "testDriver",
				DebugTraceFlags:   map[string]bool{},
			},
			SVM: "svm1",
		},
	}

	type testCase struct {
		name      string
		snapshots map[string]api.Snapshot
		setupAPI  func(api *mockapi.MockOntapAPI)
		expectErr bool
	}

	tests := []testCase{
		{
			name: "all succeed",
			snapshots: map[string]api.Snapshot{
				"volA": {Name: "snapA"},
				"volB": {Name: "snapB"},
			},
			setupAPI: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeSnapshotDeleteWithRetry(ctx, "snapA", "volA", gomock.Any(), gomock.Any()).Return(nil)
				mockAPI.EXPECT().VolumeSnapshotDeleteWithRetry(ctx, "snapB", "volB", gomock.Any(), gomock.Any()).Return(nil)
			},
			expectErr: false,
		},
		{
			name: "one fails, one succeeds",
			snapshots: map[string]api.Snapshot{
				"volA": {Name: "snapA"},
				"volB": {Name: "snapB"},
			},
			setupAPI: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeSnapshotDeleteWithRetry(ctx, "snapA", "volA", gomock.Any(), gomock.Any()).Return(fmt.Errorf("delete error"))
				mockAPI.EXPECT().VolumeSnapshotDeleteWithRetry(ctx, "snapB", "volB", gomock.Any(), gomock.Any()).Return(nil)
			},
			expectErr: true,
		},
		{
			name: "all fail",
			snapshots: map[string]api.Snapshot{
				"volA": {Name: "snapA"},
				"volB": {Name: "snapB"},
			},
			setupAPI: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeSnapshotDeleteWithRetry(ctx, "snapA", "volA", gomock.Any(), gomock.Any()).Return(fmt.Errorf("delete error"))
				mockAPI.EXPECT().VolumeSnapshotDeleteWithRetry(ctx, "snapB", "volB", gomock.Any(), gomock.Any()).Return(fmt.Errorf("delete error"))
			},
			expectErr: true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			mockCtrl := gomock.NewController(t)
			defer mockCtrl.Finish()
			mockAPI := mockapi.NewMockOntapAPI(mockCtrl)
			driver.API = mockAPI

			if test.setupAPI != nil {
				test.setupAPI(mockAPI)
			}

			err := driver.destroyBucketSnapshots(ctx, test.snapshots)
			if test.expectErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestSANEconomyStorageDriver_cloneLUNFromSnapshot(t *testing.T) {
	ctx := context.Background()

	driver := &SANEconomyStorageDriver{
		flexvolLocks: locks.NewGCNamedMutex(),
		Config: drivers.OntapStorageDriverConfig{
			CommonStorageDriverConfig: &drivers.CommonStorageDriverConfig{
				StorageDriverName: "testDriver",
				DebugTraceFlags:   map[string]bool{},
			},
			SVM: "svm1",
		},
	}

	bucketVolume := "volA"
	sourcePath := "/vol/volA/.snapshot/snap1/lunA"
	lunName := "lunA_clone"
	qos := api.QosPolicyGroup{}

	type testCase struct {
		name      string
		setupAPI  func(mockAPI *mockapi.MockOntapAPI)
		setupDrv  func(d *SANEconomyStorageDriver)
		expectErr bool
	}

	tests := []testCase{
		{
			name: "success",
			setupAPI: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().LunCloneCreate(ctx, bucketVolume, sourcePath, lunName, qos).Return(nil)
				mockAPI.EXPECT().LunGetByName(ctx, gomock.Any()).Return(
					&api.Lun{Name: "/vol/volA/lunA_clone", Size: "1073741824", State: "online"}, nil)
				mockAPI.EXPECT().VolumeInfo(ctx, bucketVolume).Return(&api.Volume{}, nil).AnyTimes()
				mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return([]api.Lun{}, nil).AnyTimes()
				mockAPI.EXPECT().VolumeSetSize(ctx, bucketVolume, gomock.Any()).Return(nil).AnyTimes()
				mockAPI.EXPECT().VolumeSize(ctx, bucketVolume).Return(uint64(100), nil).AnyTimes()
				mockAPI.EXPECT().LunSetSize(ctx, gomock.Any(), gomock.Any()).Return(uint64(100), nil).AnyTimes()
			},
			setupDrv:  func(d *SANEconomyStorageDriver) {},
			expectErr: false,
		},
		{
			name: "clone fails",
			setupAPI: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().LunCloneCreate(ctx, bucketVolume, sourcePath, lunName, qos).Return(fmt.Errorf("clone error"))
			},
			setupDrv:  func(d *SANEconomyStorageDriver) {},
			expectErr: true,
		},
		{
			name: "resize fails",
			setupAPI: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().LunCloneCreate(ctx, bucketVolume, sourcePath, lunName, qos).Return(nil)
				mockAPI.EXPECT().LunGetByName(ctx, gomock.Any()).Return(
					&api.Lun{Name: "/vol/volA/lunA_clone", Size: "1073741824", State: "online"}, nil)
				mockAPI.EXPECT().VolumeInfo(ctx, bucketVolume).Return(&api.Volume{}, nil).AnyTimes()
				mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return([]api.Lun{}, nil).AnyTimes()
				mockAPI.EXPECT().VolumeSetSize(ctx, bucketVolume, gomock.Any()).Return(fmt.Errorf("resize error")).AnyTimes()
				mockAPI.EXPECT().VolumeSize(ctx, bucketVolume).Return(uint64(100), nil).AnyTimes()
				mockAPI.EXPECT().LunSetSize(ctx, gomock.Any(), gomock.Any()).Return(uint64(100), nil).AnyTimes()
			},
			setupDrv:  func(d *SANEconomyStorageDriver) {},
			expectErr: true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			mockCtrl := gomock.NewController(t)
			defer mockCtrl.Finish()
			mockAPI := mockapi.NewMockOntapAPI(mockCtrl)
			driver.API = mockAPI

			if test.setupAPI != nil {
				test.setupAPI(mockAPI)
			}
			if test.setupDrv != nil {
				test.setupDrv(driver)
			}

			internalID, err := driver.cloneLUNFromSnapshot(ctx, bucketVolume, sourcePath, lunName, qos)
			if test.expectErr {
				assert.Error(t, err)
				assert.Empty(t, internalID)
			} else {
				assert.NoError(t, err)
				assert.NotEmpty(t, internalID)
				assert.Contains(t, internalID, bucketVolume)
				assert.Contains(t, internalID, lunName)
			}
		})
	}
}

// TestOntapSanEconomyVolumeDestroy_DockerRemovesSCSIDevice pins that SAN-economy Destroy in Docker
// context sets SANType to iSCSI so RemoveSCSIDeviceByPublishInfo removes the host SCSI device before
// LUN deletion.
func TestOntapSanEconomyVolumeDestroy_DockerRemovesSCSIDevice(t *testing.T) {
	const (
		targetIQN = "iqn.1992-08.com.netapp:sn.9012:vs.1"
		lunNumber = 123
	)
	mockCtrl := gomock.NewController(t)
	mockReconcile := mock_iscsi.NewMockIscsiReconcileUtils(mockCtrl)
	prevReconcile := iscsi.IscsiUtils
	t.Cleanup(func() { iscsi.IscsiUtils = prevReconcile })
	iscsi.IscsiUtils = mockReconcile

	mockAPI, d := newMockOntapSanEcoDriver(t)
	mockISCSI := mock_iscsi.NewMockISCSI(mockCtrl)
	d.iscsi = mockISCSI
	d.Config.DriverContext = tridentconfig.ContextDocker
	d.helper = NewTestLUNHelper("storagePrefix_", tridentconfig.ContextDocker)

	volConfig := &storage.VolumeConfig{
		InternalName: "storagePrefix_vol1",
		Size:         "1g",
		Encryption:   "false",
		FileSystem:   "xfs",
	}
	luns := []api.Lun{
		{Size: "1073741824", Name: "lun_storagePrefix_vol1", VolumeName: "volumeName"},
	}
	mainLun := luns[0]
	flexVol := &api.Volume{Name: "flexvol", Size: "2147483648", Comment: "flexvol"}
	hostSessions := map[int]int{3: 7}
	device := &models.ScsiDeviceInfo{MultipathDevice: "dm-3"}
	publishMatcher := gomock.Cond(func(info *models.VolumePublishInfo) bool {
		return info.SANType == sa.ISCSI &&
			info.IscsiTargetIQN == targetIQN &&
			info.IscsiLunNumber == lunNumber
	})

	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(luns, nil).Times(1)
	mockAPI.EXPECT().IscsiNodeGetNameRequest(ctx).Return(targetIQN, nil).Times(1)
	mockAPI.EXPECT().IscsiInterfaceGet(ctx, "SVM1").Return([]string{"10.0.0.1"}, nil).Times(1)
	mockAPI.EXPECT().LunMapInfo(ctx, "", gomock.Any()).Return(lunNumber, nil).Times(1)
	gomock.InOrder(
		mockReconcile.EXPECT().GetISCSIHostSessionMapForTarget(ctx, targetIQN).Return(hostSessions).Times(1),
		mockISCSI.EXPECT().GetDeviceInfoForLUN(ctx, hostSessions, lunNumber, targetIQN, false).
			Return(device, nil).Times(1),
		mockISCSI.EXPECT().PrepareDeviceForRemoval(ctx, device, publishMatcher, nil, true, false).
			Return("", nil).Times(1),
	)
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return([]api.Lun{}, nil).Times(1)
	expectDestroyEconomyMainLUNDelete(mockAPI, "volumeName", &mainLun, flexVol)

	err := d.Destroy(ctx, volConfig)

	assert.NoError(t, err, "SAN-economy Destroy in Docker context must remove the SCSI device and succeed")
}
