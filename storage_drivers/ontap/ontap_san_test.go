// Copyright 2026 NetApp, Inc. All Rights Reserved.

package ontap

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/RoaringBitmap/roaring/v2"
	"github.com/stretchr/testify/assert"
	"go.uber.org/mock/gomock"
	"golang.org/x/oauth2/google"

	tridentconfig "github.com/netapp/trident/config"
	mockapi "github.com/netapp/trident/mocks/mock_storage_drivers/mock_ontap"
	"github.com/netapp/trident/mocks/mock_utils/mock_iscsi"
	"github.com/netapp/trident/storage"
	sa "github.com/netapp/trident/storage_attribute"
	drivers "github.com/netapp/trident/storage_drivers"
	"github.com/netapp/trident/storage_drivers/ontap/api"
	"github.com/netapp/trident/storage_drivers/ontap/awsapi"
	"github.com/netapp/trident/storage_drivers/ontap/gcpapi"
	"github.com/netapp/trident/utils/errors"
	"github.com/netapp/trident/utils/filesystem"
	"github.com/netapp/trident/utils/iscsi"
	"github.com/netapp/trident/utils/models"
)

const (
	// Test constants to improve test readability and maintainability
	testDefaultVolumeSize      = "1g"
	testRecoveryQueuePostfix   = 1234
	testLunSizeBytes           = 1073741824 // 1GB in bytes
	testCloneSplitDelaySeconds = 10
	testDefaultPort            = "0"
	testLocalHostIP            = "127.0.0.1"
	testSnapshotReserve        = "10"
	testVolumeName             = "test-volume"
)

func anyCtx() gomock.Matcher {
	return gomock.AssignableToTypeOf(context.Background())
}

func getCommonConfig() *drivers.CommonStorageDriverConfig {
	return &drivers.CommonStorageDriverConfig{
		Version:           1,
		StorageDriverName: "ontap-san",
		BackendName:       "myOntapSANBackend",
		DriverContext:     tridentconfig.ContextCSI,
		DebugTraceFlags:   debugTraceFlags,
		StoragePrefix:     new("trident_"),
	}
}

func getVolumeConfig() storage.VolumeConfig {
	return storage.VolumeConfig{
		Size:         testDefaultVolumeSize,
		Encryption:   "false",
		FileSystem:   "xfs",
		Name:         "vol1",
		InternalName: "trident-pvc-1234",
	}
}

func newMockAWSOntapSANDriver(t *testing.T) (*mockapi.MockOntapAPI, *mockapi.MockAWSAPI, *SANStorageDriver) {
	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)
	mockAWSAPI := mockapi.NewMockAWSAPI(mockCtrl)

	mockAPI.EXPECT().EmsAutosupportLog(gomock.Any(), gomock.Any(), "1", false, "heartbeat",
		gomock.Any(), gomock.Any(), 1, "trident", 5).AnyTimes()

	driver := newTestOntapSANDriver(ONTAPTEST_LOCALHOST, testDefaultPort, ONTAPTEST_VSERVER_AGGR_NAME, true, new(FSX_ID), mockAPI)
	driver.API = mockAPI
	driver.ips = []string{testLocalHostIP}

	driver.AWSAPI = mockAWSAPI
	stopTelemetryOnCleanup(t, driver)
	return mockAPI, mockAWSAPI, driver
}

func newMockOntapSANDriver(t *testing.T) (*mockapi.MockOntapAPI, *SANStorageDriver) {
	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)
	mockAPI.EXPECT().IsDisaggregated().Return(false).AnyTimes()

	// Set up common mock expectations
	setupCommonMockExpectations(mockAPI)

	driver := newTestOntapSANDriver(ONTAPTEST_LOCALHOST, testDefaultPort, ONTAPTEST_VSERVER_AGGR_NAME, true, nil, mockAPI)
	driver.API = mockAPI
	driver.ips = []string{testLocalHostIP}

	iscsiClient, err := iscsi.New()
	assert.NoError(t, err)
	driver.iscsi = iscsiClient
	driver.cloneSplitTimers = &sync.Map{}
	stopTelemetryOnCleanup(t, driver)

	return mockAPI, driver
}

// setupCommonMockExpectations sets up mock expectations that are commonly used across tests
func setupCommonMockExpectations(mockAPI *mockapi.MockOntapAPI) {
	mockAPI.EXPECT().EmsAutosupportLog(gomock.Any(), gomock.Any(), "1", false, "heartbeat",
		gomock.Any(), gomock.Any(), 1, "trident", 5).AnyTimes()
	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
}

// TestOntapSANStorageDriverConfigString validates the driver configuration string output
func TestOntapSANStorageDriverConfigString(t *testing.T) {
	vserverAdminHost := ONTAPTEST_LOCALHOST
	vserverAdminPort := "0"
	vserverAggrName := ONTAPTEST_VSERVER_AGGR_NAME

	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)

	mockAPI.EXPECT().EmsAutosupportLog(gomock.Any(), gomock.Any(), "1", false, "heartbeat",
		gomock.Any(), gomock.Any(), 1, "trident", 5).AnyTimes()
	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)

	ontapSanDrivers := []SANStorageDriver{
		*newTestOntapSANDriver(vserverAdminHost, vserverAdminPort, vserverAggrName, true, nil, mockAPI),
		*newTestOntapSANDriver(vserverAdminHost, vserverAdminPort, vserverAggrName, false, nil, mockAPI),
	}

	sensitiveIncludeList := map[string]string{
		"username":        "ontap-san-user",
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

	for _, ontapSanDriver := range ontapSanDrivers {
		for key, val := range externalIncludeList {
			assert.Contains(t, ontapSanDriver.String(), val, "ontap-san driver does not contain %v", key)
			assert.Contains(t, ontapSanDriver.GoString(), val, "ontap-san driver does not contain %v", key)
		}

		for key, val := range sensitiveIncludeList {
			assert.NotContains(t, ontapSanDriver.String(), val, "ontap-san driver contains %v", key)
			assert.NotContains(t, ontapSanDriver.GoString(), val, "ontap-san driver contains %v", key)
		}
	}
}

func newTestOntapSANDriver(
	vserverAdminHost, vserverAdminPort, vserverAggrName string, useREST bool, fsxId *string, apiOverride api.OntapAPI,
) *SANStorageDriver {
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
	config.UseREST = &useREST

	if fsxId != nil {
		config.AWSConfig = &drivers.AWSConfig{}
		config.AWSConfig.FSxFilesystemID = *fsxId
	}

	sanDriver := &SANStorageDriver{
		managedPool: getManagedPool(nil),
	}
	sanDriver.Config = *config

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

	sanDriver.API = ontapAPI
	sanDriver.telemetry = &Telemetry{
		Plugin:        sanDriver.Name(),
		StoragePrefix: *sanDriver.Config.StoragePrefix,
		Driver:        sanDriver,
	}

	return sanDriver
}

// TestOntapSANTerminate tests the driver termination process
func TestOntapSANTerminate(t *testing.T) {
	ctx := context.Background()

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

		var ontapSanDrivers []SANStorageDriver

		for _, driverInfo := range testCase {

			// simulate existing IQNs on the vserver
			igroupsIQNMap := map[string]struct{}{}
			for _, iqn := range driverInfo.igroupExistingIQNs {
				igroupsIQNMap[iqn] = struct{}{}
			}

			api.FakeIgroups[driverInfo.igroupName] = igroupsIQNMap

			sanStorageDriver := newTestOntapSANDriver(vserverAdminHost, port, vserverAggrName, false, nil, nil)
			sanStorageDriver.Config.IgroupName = driverInfo.igroupName
			sanStorageDriver.telemetry = nil
			ontapSanDrivers = append(ontapSanDrivers, *sanStorageDriver)
		}

		for driverIndex, driverInfo := range testCase {
			ontapSanDrivers[driverIndex].Terminate(ctx, "")
			assert.NotContains(t, api.FakeIgroups, api.FakeIgroups[driverInfo.igroupName])
		}

	}
}

func TestOntapSANStorageDriverTerminate_TelemetryFailure(t *testing.T) {
	ctx := context.Background()
	mockAPI, driver := newMockOntapSANDriver(t)
	driver.Config.IgroupName = "igroup1"
	driver.Config.DriverContext = tridentconfig.ContextCSI
	driver.telemetry = &Telemetry{
		Plugin:        driver.Name(),
		SVM:           "SVM1",
		StoragePrefix: *driver.Config.StoragePrefix,
		Driver:        driver,
		done:          make(chan struct{}),
	}
	driver.initialized = true

	mockAPI.EXPECT().IgroupDestroy(ctx, "igroup1").Return(errors.New("igroup not found"))
	mockAPI.EXPECT().Terminate().AnyTimes()

	driver.Terminate(ctx, "dummy")

	assert.False(t, driver.initialized)
}

func expectLunAndVolumeCreateSequence(mockAPI *mockapi.MockOntapAPI, fsType, luks string) *api.Volume {
	// expected call sequenece is:
	//   check the volume exists (should return false)
	//   create the volume
	//   create the LUN
	//   set attributes on the LUN

	mockAPI.EXPECT().VolumeExists(gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, volumeName string) (bool, error) {
			return false, nil
		},
	).MaxTimes(1)

	createdVolume := &api.Volume{}
	mockAPI.EXPECT().VolumeCreate(gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, volume api.Volume) (string, error) {
			*createdVolume = volume
			return "", nil
		},
	).MaxTimes(1)

	mockAPI.EXPECT().LunCreate(gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, lun api.Lun) error {
			return nil
		},
	).MaxTimes(1)

	mockAPI.EXPECT().LunGetByName(gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, lunPath string) (*api.Lun, error) {
			return &api.Lun{Name: lunPath, Size: "1073741824", State: "online"}, nil
		},
	).MaxTimes(10)

	mockAPI.EXPECT().LunSetAttribute(gomock.Any(), gomock.Any(), gomock.Any(), fsType, gomock.Any(), luks, gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, lunPath, attribute, fstype, context, luks, formatOptions, poolName string) error {
			return nil
		},
	).MaxTimes(1)

	return createdVolume
}

// TestOntapSANVolumeCreate tests successful volume creation
func TestOntapSANVolumeCreate(t *testing.T) {
	ctx := context.Background()
	mockAPI, d := newMockOntapSANDriver(t)

	luks := "true"
	threshold := 80
	d.Config.OntapAutosizePolicy = &drivers.OntapAutosizeConfig{
		Mode:                 api.VolumeAutosizeModeGrow,
		GrowThresholdPercent: &threshold,
		MaximumSize:          "20%",
	}
	createdVolume := expectLunAndVolumeCreateSequence(mockAPI, "xfs", luks)
	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsREST().AnyTimes().Return(true)
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)
	mockAPI.EXPECT().IsSANOptimized().AnyTimes().Return(false)
	mockAPI.EXPECT().SupportsFeature(gomock.Any(), gomock.Any()).AnyTimes().Return(false)

	pool1 := storage.NewStoragePool(nil, "pool1")
	pool1.SetInternalAttributes(map[string]string{
		SpaceReserve:      "none",
		SnapshotPolicy:    "fake-snap-policy",
		SnapshotReserve:   testSnapshotReserve,
		UnixPermissions:   "0755",
		ExportPolicy:      "fake-export-policy",
		SecurityStyle:     "mixed",
		Encryption:        "false",
		TieringPolicy:     "none",
		FormatOptions:     "-b 4096",
		SkipRecoveryQueue: "true",
		QosPolicy:         "fake-qos-policy",
		AdaptiveQosPolicy: "",
		LUKSEncryption:    luks,
	})
	d.physicalPools = map[string]storage.Pool{"pool1": pool1}

	volConfig := getVolumeConfig()
	volAttrs := map[string]sa.Request{}

	err := d.Create(ctx, &volConfig, pool1, volAttrs)

	assert.Nil(t, err, "Error is not nil")
	assert.Equal(t, "none", volConfig.SpaceReserve)
	assert.Equal(t, "fake-snap-policy", volConfig.SnapshotPolicy)
	assert.Equal(t, testSnapshotReserve, volConfig.SnapshotReserve)
	assert.Equal(t, "0755", volConfig.UnixPermissions)
	assert.Equal(t, "fake-export-policy", volConfig.ExportPolicy)
	assert.Equal(t, "mixed", volConfig.SecurityStyle)
	assert.Equal(t, "false", volConfig.Encryption)
	assert.Equal(t, "true", volConfig.SkipRecoveryQueue)
	assert.Equal(t, "fake-qos-policy", volConfig.QosPolicy)
	assert.Equal(t, "", volConfig.AdaptiveQosPolicy)
	assert.Equal(t, "true", volConfig.LUKSEncryption)
	assert.Equal(t, "xfs", volConfig.FileSystem)
	assert.Equal(t, "-b 4096", volConfig.FormatOptions)
	assert.Equal(t, api.VolumeAutosizeModeGrow, volConfig.OntapAutosizeMode)
	assert.Equal(t, strconv.Itoa(threshold), volConfig.OntapAutosizeGrowThresholdPercent)
	assert.Equal(t, "20%", volConfig.OntapAutosizeMaximumSize)
	assert.NotNil(t, createdVolume.AutosizePolicy)
	assert.Equal(t, api.VolumeAutosizeModeGrow, createdVolume.AutosizePolicy.Mode)
	assert.Equal(t, threshold, createdVolume.AutosizePolicy.GrowThresholdPercent)
}

// TestOntapSANVolumeCreate_MirrorDestination creates a DP volume and still applies the backend autosize policy.
func TestOntapSANVolumeCreate_MirrorDestination(t *testing.T) {
	ctx := context.Background()
	mockAPI, d := newMockOntapSANDriver(t)

	threshold := 80
	d.Config.OntapAutosizePolicy = &drivers.OntapAutosizeConfig{
		Mode:                 api.VolumeAutosizeModeGrow,
		GrowThresholdPercent: &threshold,
		MaximumSize:          "20%",
	}
	mockAPI.EXPECT().IsREST().AnyTimes().Return(true)
	mockAPI.EXPECT().VolumeExists(gomock.Any(), gomock.Any()).Return(false, nil)
	var createdVolume api.Volume
	mockAPI.EXPECT().VolumeCreate(gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, volume api.Volume) (string, error) {
			createdVolume = volume
			return "dest-uuid", nil
		},
	)

	pool1 := storage.NewStoragePool(nil, "pool1")
	pool1.SetInternalAttributes(map[string]string{
		SpaceReserve:    "none",
		SnapshotPolicy:  "fake-snap-policy",
		SnapshotReserve: testSnapshotReserve,
		Encryption:      "false",
		TieringPolicy:   "none",
	})
	d.physicalPools = map[string]storage.Pool{"pool1": pool1}

	volConfig := getVolumeConfig()
	volConfig.IsMirrorDestination = true

	err := d.Create(ctx, &volConfig, pool1, map[string]sa.Request{})

	assert.NoError(t, err)
	assert.True(t, createdVolume.DPVolume)
	assert.NotNil(t, createdVolume.AutosizePolicy)
	assert.Equal(t, api.VolumeAutosizeModeGrow, createdVolume.AutosizePolicy.Mode)
	assert.Equal(t, threshold, createdVolume.AutosizePolicy.GrowThresholdPercent)
	assert.Equal(t, "dest-uuid", volConfig.BackendVolumeID)
	assert.Equal(t, api.VolumeAutosizeModeGrow, volConfig.OntapAutosizeMode)
	assert.Equal(t, strconv.Itoa(threshold), volConfig.OntapAutosizeGrowThresholdPercent)
	assert.Equal(t, "20%", volConfig.OntapAutosizeMaximumSize)
}

// TestOntapSanVolumeCreate_InvalidSkipRecoveryQueue tests volume creation with invalid recovery queue configuration
func TestOntapSanVolumeCreate_InvalidSkipRecoveryQueue(t *testing.T) {
	ctx := context.Background()
	mockAPI, d := newMockOntapSANDriver(t)

	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)
	mockAPI.EXPECT().VolumeExists(gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, volumeName string) (bool, error) {
			return false, nil
		},
	).MaxTimes(1)
	mockAPI.EXPECT().TieringPolicyValue(gomock.Any()).Return("fake-tier-policy")

	pool1 := storage.NewStoragePool(nil, "pool1")
	pool1.SetInternalAttributes(map[string]string{
		SkipRecoveryQueue: "asdf",
	})
	d.physicalPools = map[string]storage.Pool{"pool1": pool1}

	volAttrs := map[string]sa.Request{}

	err := d.Create(ctx, new(getVolumeConfig()), pool1, volAttrs)

	assert.Error(t, err, "Expected error for invalid skipRecoveryQueue value")
}

// TestGetChapInfo tests CHAP authentication information retrieval
func TestGetChapInfo(t *testing.T) {
	type fields struct {
		initialized   bool
		Config        drivers.OntapStorageDriverConfig
		ips           []string
		API           api.OntapAPI
		telemetry     *Telemetry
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
				API:           nil,
				telemetry:     nil,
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
				API:           nil,
				telemetry:     nil,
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
			d := &SANStorageDriver{
				initialized:   tt.fields.initialized,
				Config:        tt.fields.Config,
				ips:           tt.fields.ips,
				API:           tt.fields.API,
				telemetry:     tt.fields.telemetry,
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

func TestOntapSanUnpublish(t *testing.T) {
	ctx := context.Background()
	originalContext := tridentconfig.CurrentDriverContext
	tridentconfig.CurrentDriverContext = tridentconfig.ContextCSI
	defer func() { tridentconfig.CurrentDriverContext = originalContext }()

	type args struct {
		publishEnforcement bool
	}

	tt := []struct {
		name    string
		args    args
		mocks   func(mockAPI *mockapi.MockOntapAPI, igroupName, lunPath string)
		wantErr assert.ErrorAssertionFunc
	}{
		{
			name: "LegacyVolume",
			args: args{publishEnforcement: false},
			mocks: func(mockAPI *mockapi.MockOntapAPI, igroupName, lunPath string) {
				mockAPI.EXPECT().LunMapInfo(ctx, igroupName, lunPath)
				mockAPI.EXPECT().LunUnmap(ctx, igroupName, lunPath)
				mockAPI.EXPECT().IgroupListLUNsMapped(ctx, igroupName)
				mockAPI.EXPECT().IgroupDestroy(ctx, igroupName)
			},
			wantErr: assert.NoError,
		},
		{
			name: "LastLunOnIgroup",
			args: args{publishEnforcement: true},
			mocks: func(mockAPI *mockapi.MockOntapAPI, igroupName, lunPath string) {
				mockAPI.EXPECT().LunMapInfo(ctx, igroupName, lunPath).Return(1, nil)
				mockAPI.EXPECT().LunUnmap(ctx, igroupName, lunPath).Return(nil)
				mockAPI.EXPECT().IgroupListLUNsMapped(ctx, igroupName).Return([]string{}, nil) // Return 0 LUNs
				mockAPI.EXPECT().IgroupDestroy(ctx,
					igroupName).Return(nil) // iGroup should be deleted
			},
			wantErr: assert.NoError,
		},
		{
			name: "NotLastLunOnIgroup",
			args: args{publishEnforcement: true},
			mocks: func(mockAPI *mockapi.MockOntapAPI, igroupName, lunPath string) {
				mockAPI.EXPECT().LunMapInfo(ctx, igroupName, lunPath).Return(1, nil)
				mockAPI.EXPECT().LunUnmap(ctx, igroupName, lunPath).Return(nil)
				mockAPI.EXPECT().IgroupListLUNsMapped(ctx, igroupName).Return([]string{"/vol/v/l"}, nil) // Return 1 LUN
				// iGroup should not be deleted
			},
			wantErr: assert.NoError,
		},
		{
			name: "LunAlreadyUnmapped",
			args: args{publishEnforcement: true},
			mocks: func(mockAPI *mockapi.MockOntapAPI, igroupName, lunPath string) {
				mockAPI.EXPECT().LunMapInfo(ctx, igroupName, lunPath).Return(-1, nil)          // -1 indicates not mapped
				mockAPI.EXPECT().IgroupListLUNsMapped(ctx, igroupName).Return([]string{}, nil) // Return 0 LUNs
				mockAPI.EXPECT().IgroupDestroy(ctx,
					igroupName).Return(nil) // iGroup should be deleted
			},
			wantErr: assert.NoError,
		},
		{
			name: "LunMapInfoApiFailure",
			args: args{publishEnforcement: true},
			mocks: func(mockAPI *mockapi.MockOntapAPI, igroupName, lunPath string) {
				mockAPI.EXPECT().LunMapInfo(ctx, igroupName, lunPath).Return(-1, errors.New("some api error"))
			},
			wantErr: assert.Error,
		},
		{
			name: "LunUnmapApiFailure",
			args: args{publishEnforcement: true},
			mocks: func(mockAPI *mockapi.MockOntapAPI, igroupName, lunPath string) {
				mockAPI.EXPECT().LunMapInfo(ctx, igroupName, lunPath).Return(1, nil)
				mockAPI.EXPECT().LunUnmap(ctx, igroupName, lunPath).Return(errors.New("some api error"))
			},
			wantErr: assert.Error,
		},
		{
			name: "IgroupListLUNsMappedApiFailure",
			args: args{publishEnforcement: true},
			mocks: func(mockAPI *mockapi.MockOntapAPI, igroupName, lunPath string) {
				mockAPI.EXPECT().LunMapInfo(ctx, igroupName, lunPath).Return(1, nil)
				mockAPI.EXPECT().LunUnmap(ctx, igroupName, lunPath).Return(nil)
				mockAPI.EXPECT().IgroupListLUNsMapped(ctx, igroupName).Return([]string{}, errors.New("some api error"))
			},
			wantErr: assert.Error,
		},
		{
			name: "IgroupDestroyApiFailure",
			args: args{publishEnforcement: true},
			mocks: func(mockAPI *mockapi.MockOntapAPI, igroupName, lunPath string) {
				mockAPI.EXPECT().LunMapInfo(ctx, igroupName, lunPath).Return(1, nil)
				mockAPI.EXPECT().LunUnmap(ctx, igroupName, lunPath).Return(nil)
				mockAPI.EXPECT().IgroupListLUNsMapped(ctx, igroupName).Return([]string{}, nil)
				mockAPI.EXPECT().IgroupDestroy(ctx, igroupName).Return(errors.New("some api error"))
			},
			wantErr: assert.Error,
		},
		{
			name: "CurrentDriverContextNotCSI",
			args: args{publishEnforcement: true},
			mocks: func(mockAPI *mockapi.MockOntapAPI, igroupName, lunPath string) {
				tridentconfig.CurrentDriverContext = tridentconfig.ContextDocker
			},
			wantErr: assert.NoError,
		},
	}
	for _, tr := range tt {
		t.Run(tr.name, func(t *testing.T) {
			volConfig := &storage.VolumeConfig{
				InternalName: "foo",
				AccessInfo:   models.VolumeAccessInfo{PublishEnforcement: tr.args.publishEnforcement},
			}

			publishInfo := &models.VolumePublishInfo{
				HostName:         "bar",
				TridentUUID:      "1234",
				VolumeAccessInfo: models.VolumeAccessInfo{PublishEnforcement: tr.args.publishEnforcement},
			}

			igroupName := getNodeSpecificIgroupName(publishInfo.HostName, publishInfo.TridentUUID)
			lunPath := lunPath(volConfig.InternalName)

			mockCtrl := gomock.NewController(t)
			mockAPI := mockapi.NewMockOntapAPI(mockCtrl)

			mockAPI.EXPECT().EmsAutosupportLog(gomock.Any(), gomock.Any(), "1", false, "heartbeat",
				gomock.Any(), gomock.Any(), 1, "trident", 5).AnyTimes()
			mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
			mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)

			d := newTestOntapSANDriver(ONTAPTEST_LOCALHOST, "0", ONTAPTEST_VSERVER_AGGR_NAME, true, nil, mockAPI)
			d.API = mockAPI

			tr.mocks(mockAPI, igroupName, lunPath)

			err := d.Unpublish(ctx, volConfig, publishInfo)
			if !tr.wantErr(t, err, "Unexpected Result") {
				return
			}
		})
	}
}

func TestOntapSanVolumePublishManaged(t *testing.T) {
	ctx := context.Background()

	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)

	mockAPI.EXPECT().EmsAutosupportLog(gomock.Any(), gomock.Any(), "1", false, "heartbeat",
		gomock.Any(), gomock.Any(), 1, "trident", 5).AnyTimes()
	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)

	d := newTestOntapSANDriver(ONTAPTEST_LOCALHOST, "0", ONTAPTEST_VSERVER_AGGR_NAME, true, nil, mockAPI)
	d.API = mockAPI
	d.ips = []string{"127.0.0.1"}
	d.Config.SANType = sa.ISCSI

	volConfig := getVolumeConfig()
	volConfig.InternalName = "lunName"
	volConfig.FormatOptions = "-b 4096"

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

	mockAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Times(1).Return(&api.Volume{AccessType: VolTypeRW}, nil)
	mockAPI.EXPECT().IscsiNodeGetNameRequest(ctx).Times(1).Return("node1", nil)
	mockAPI.EXPECT().IscsiInterfaceGet(ctx, gomock.Any()).Return([]string{"iscsi_if"}, nil).Times(1)
	mockAPI.EXPECT().LunGetFSType(ctx, "/vol/lunName/lun0").Return("xfs", nil)
	mockAPI.EXPECT().LunGetByName(ctx, "/vol/lunName/lun0").Return(dummyLun, nil)
	mockAPI.EXPECT().EnsureIgroupAdded(ctx, gomock.Any(), gomock.Any()).Times(1)
	mockAPI.EXPECT().EnsureLunMapped(ctx, gomock.Any(), gomock.Any()).Times(1).Return(1, nil)
	mockAPI.EXPECT().LunMapGetReportingNodes(ctx, gomock.Any(), gomock.Any()).Times(1).Return([]string{"node1"}, nil)
	mockAPI.EXPECT().GetSLMDataLifs(ctx, gomock.Any(), gomock.Any()).Times(1).Return([]string{"1.1.1.1"}, nil)

	err := d.Publish(ctx, &volConfig, publishInfo)
	assert.Nil(t, err, "Error is not nil")
}

func TestOntapSanVolumePublishUnmanaged(t *testing.T) {
	ctx := context.Background()

	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)

	mockAPI.EXPECT().EmsAutosupportLog(gomock.Any(), gomock.Any(), "1", false, "heartbeat",
		gomock.Any(), gomock.Any(), 1, "trident", 5).AnyTimes()
	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)

	d := newTestOntapSANDriver(ONTAPTEST_LOCALHOST, testDefaultPort, ONTAPTEST_VSERVER_AGGR_NAME, true, nil, mockAPI)
	d.API = mockAPI
	d.ips = []string{testLocalHostIP}
	d.Config.SANType = sa.ISCSI

	volConfig := getVolumeConfig()
	volConfig.InternalName = "lunName"
	volConfig.FormatOptions = "-b 4096"

	publishInfo := &models.VolumePublishInfo{
		HostName:    "bar",
		HostIQN:     []string{"host_iqn"},
		TridentUUID: fmt.Sprintf("%d", testRecoveryQueuePostfix),
		// VolumeAccessInfo: utils.VolumeAccessInfo{PublishEnforcement: true},
		Unmanaged: true,
	}

	dummyLun := &api.Lun{
		Comment:      "dummyLun",
		SerialNumber: "testSerialNumber",
	}

	mockAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Times(1).Return(&api.Volume{AccessType: VolTypeRW}, nil)
	mockAPI.EXPECT().IscsiNodeGetNameRequest(ctx).Times(1).Return("node1", nil)
	mockAPI.EXPECT().IscsiInterfaceGet(ctx, gomock.Any()).Return([]string{"iscsi_if"}, nil).Times(1)
	mockAPI.EXPECT().LunGetFSType(ctx, "/vol/lunName/lun0").Return("xfs", nil)
	mockAPI.EXPECT().LunGetByName(ctx, "/vol/lunName/lun0").Return(dummyLun, nil)
	mockAPI.EXPECT().EnsureIgroupAdded(ctx, gomock.Any(), gomock.Any()).Times(1)
	mockAPI.EXPECT().EnsureLunMapped(ctx, gomock.Any(), gomock.Any()).Times(1).Return(1, nil)
	mockAPI.EXPECT().LunMapGetReportingNodes(ctx, gomock.Any(), gomock.Any()).Times(1).Return([]string{"node1"}, nil)
	mockAPI.EXPECT().GetSLMDataLifs(ctx, gomock.Any(), gomock.Any()).Times(1).Return([]string{"1.1.1.1"}, nil)

	err := d.Publish(ctx, &volConfig, publishInfo)
	assert.Nil(t, err, "Error is not nil")
}

func TestOntapSanVolumePublishSLMError(t *testing.T) {
	ctx := context.Background()

	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)

	mockAPI.EXPECT().EmsAutosupportLog(gomock.Any(), gomock.Any(), "1", false, "heartbeat",
		gomock.Any(), gomock.Any(), 1, "trident", 5).AnyTimes()
	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)

	d := newTestOntapSANDriver(ONTAPTEST_LOCALHOST, "0", ONTAPTEST_VSERVER_AGGR_NAME, true, nil, mockAPI)
	d.API = mockAPI
	d.ips = []string{"127.0.0.1"}
	d.Config.SANType = sa.ISCSI

	volConfig := getVolumeConfig()
	volConfig.InternalName = "lunName"
	volConfig.FormatOptions = "-b 4096"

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

	mockAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Times(1).Return(&api.Volume{AccessType: VolTypeRW}, nil)
	mockAPI.EXPECT().IscsiNodeGetNameRequest(ctx).Times(1).Return("node1", nil)
	mockAPI.EXPECT().IscsiInterfaceGet(ctx, gomock.Any()).Return([]string{"iscsi_if"}, nil).Times(1)
	mockAPI.EXPECT().LunGetFSType(ctx, "/vol/lunName/lun0").Return("xfs", nil)
	mockAPI.EXPECT().LunGetByName(ctx, "/vol/lunName/lun0").Return(dummyLun, nil)
	mockAPI.EXPECT().EnsureIgroupAdded(ctx, gomock.Any(), gomock.Any()).Times(1)
	mockAPI.EXPECT().EnsureLunMapped(ctx, gomock.Any(), gomock.Any()).Times(1).Return(1, nil)
	mockAPI.EXPECT().LunMapGetReportingNodes(ctx, gomock.Any(), gomock.Any()).Times(1).Return([]string{"node1"}, nil)
	mockAPI.EXPECT().GetSLMDataLifs(ctx, gomock.Any(), gomock.Any()).Times(1).Return([]string{}, nil)

	err := d.Publish(ctx, &volConfig, publishInfo)
	assert.Errorf(t, err, "no reporting nodes found")
}

func TestSANStorageDriverGetBackendState(t *testing.T) {
	ctx := context.Background()

	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)

	mockAPI.EXPECT().EmsAutosupportLog(gomock.Any(), gomock.Any(), "1", false, "heartbeat",
		gomock.Any(), gomock.Any(), 1, "trident", 5).AnyTimes()
	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)

	mockDriver := newTestOntapSANDriver(ONTAPTEST_LOCALHOST, "0", ONTAPTEST_VSERVER_AGGR_NAME, true, nil, mockAPI)
	mockDriver.API = mockAPI

	mockAPI.EXPECT().GetSVMState(gomock.Any()).Return("", errors.New("returning test error"))

	reason, changeMap := mockDriver.GetBackendState(ctx)
	assert.Equal(t, reason, StateReasonSVMUnreachable, "should be 'SVM is not reachable'")
	assert.NotNil(t, changeMap, "should not be nil")
}

func TestOntapSanVolumeCreate_LabelLengthExceeding(t *testing.T) {
	ctx := context.Background()
	mockAPI, driver := newMockOntapSANDriver(t)

	luks := "true"
	expectLunAndVolumeCreateSequence(mockAPI, "xfs", luks)
	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)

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
		LUKSEncryption:    luks,
	})
	pool1.Attributes()["labels"] = sa.NewLabelOffer(map[string]string{
		"cloud": "anf",
		"thisIsATestLabelWhoseLengthShouldExceed1023Characters_AddingSomeRandomCharacters_" +
			"V88bESTQlRIWRSS40sx9ND8P9yPf0LV8jPofiqtTp2iIXgotGh83zZ1HEeFlMGxZlIcOiPdoi07cJ" +
			"bQBuHvTRNX6pHRKUXaIrjEpygM4SpaqHYdZ8O1k2meeugg7eXu4dPhqetI3Sip3W4v9QuFkh1YBaI" +
			"9sHE9w5eRxpmTv0POpCB5xAqzmN6XCkxuXKc4yfNS9PRwcTSpvkA3PcKCF3TD1TJU3NYzcChsFQgm" +
			"bAsR32cbJRdsOwx6BkHNfRCji0xSnBFUFUu1sGHfYCmzzd3OmChADIP6RwRtpnqNzvt0CU6uumBnl" +
			"Lc5U7mBI1Ndmqhn0BBSh588thKOQcpD4bvnSBYU788tBeVxQtE8KkdUgKl8574eWldqWDiALwoiCS" +
			"Ae2GuZzwG4ACw2uHdIkjb6FEwapSKCEogr4yWFAVCYPp2pA37Mj88QWN82BEpyoTV6BRAOsubNPfT" +
			"N94X0qCcVaQp4L5bA4SPTQu0ag20a2k9LmVsocy5y11U3ewpzVGtENJmxyuyyAbxOFOkDxKLRMhgs" +
			"uJMhhplD894tkEcPoiFhdsYZbBZ4MOBF6KkuBF5aqMrQbOCFt2vvTN843nRhomVMpY01SNuUeb5mh" +
			"UN53wsqqHSGoYb1eUBDlTUDLFcCcNacxfsILqmthnrD1B5u85jRm1SfkFfuIDOgaaTM9UhxNQ1U6M" +
			"mBaRYBkuGtTScoVTXyF4lij2sj1WWrKb7qWlaUUjxHiaxgLovPWErldCXXkNFsHgc7UYLQLF4j6lO" +
			"I1QdTAyrtCcSxRwdkjBxj8mQy1HblHnaaBwP7Nax9FvIvxpeqyD6s3X1vfFNGAMuRsc9DKmPDfxjh" +
			"qGzRQawFEbbURWij9xleKsUr0yCjukyKsxuaOlwbXnoFh4V3wtidrwrNXieFD608EANwvCp7u2S8Q" +
			"px99T4O87AdQGa5cAX8Ccojd9tENOmQRmOAwVEuFtuogos96TFlq0YHyfESDTB2TWayIuGJvgTIpX" +
			"lthQFQfHVgPpUZdzZMjXry": "dev-test-cluster-1",
	})

	driver.physicalPools = map[string]storage.Pool{"pool1": pool1}

	volAttrs := map[string]sa.Request{}

	err := driver.Create(ctx, new(getVolumeConfig()), pool1, volAttrs)

	assert.Error(t, err, "Error is nil")
}

// testResumeLUNPath is the LUN path Create derives from the volume config the SAN tests share.
const testResumeLUNPath = "/vol/trident-pvc-1234/lun0"

// newResumeDesiredVolume returns the Flexvol a resumed Create asks reconcileLUNCreateState to validate against.
func newResumeDesiredVolume() api.Volume {
	return api.Volume{
		Name:            "trident-pvc-1234",
		Comment:         "testComment",
		ExportPolicy:    "default",
		Size:            "1000000000",
		SnapshotPolicy:  "none",
		SnapshotReserve: 0,
		SpaceReserve:    "none",
	}
}

// newResumeExistingVolume returns the Flexvol VolumeInfo reports for a volume that matches the request.
func newResumeExistingVolume() *api.Volume {
	existing := newResumeDesiredVolume()
	existing.Aggregates = []string{ONTAPTEST_VSERVER_AGGR_NAME}
	return &existing
}

// newResumeDesiredLUN returns the LUN a resumed Create asks reconcileLUNCreateState to validate against.
func newResumeDesiredLUN() api.Lun {
	return api.Lun{
		Name:           testResumeLUNPath,
		Size:           "1000000000",
		OsType:         "linux",
		SpaceReserved:  new(false),
		SpaceAllocated: new(false),
	}
}

// newResumeDesiredAttrs returns the attributes a resumed Create stamps onto the LUN it reconciles.
func newResumeDesiredAttrs() lunAttributes {
	return lunAttributes{
		fsType:         "ext4",
		driverContext:  "csi",
		luksEncryption: "false",
		formatOptions:  "",
		poolName:       "testPool",
	}
}

// expectExistingVolumeOnline sets up the reads every resumed create makes on a healthy existing Flexvol
// whose attributes already match the request.
func expectExistingVolumeOnline(mockAPI *mockapi.MockOntapAPI) {
	mockAPI.EXPECT().VolumeWaitForStates(gomock.Any(), "trident-pvc-1234", []string{"online"},
		[]string{"error"}, gomock.Any()).Return("online", nil)
	mockAPI.EXPECT().VolumeInfo(gomock.Any(), "trident-pvc-1234").Return(newResumeExistingVolume(), nil)
}

// expectVolumeDestroyed sets up the destroy and the wait for the volume to disappear that
// destroyUnusableVolume performs on a Flexvol this request cannot reuse.
func expectVolumeDestroyed(mockAPI *mockapi.MockOntapAPI, name string) {
	mockAPI.EXPECT().VolumeDestroy(gomock.Any(), name, true, false).Return(nil)
}

// assertVolumeExistsError asserts a reconcile reported the pair as already matching this request.
func assertVolumeExistsError(t assert.TestingT, err error, msgAndArgs ...interface{}) bool {
	return assert.True(t, drivers.IsVolumeExistsError(err), msgAndArgs...)
}

// expectLUNRestamped sets up the attribute write reconcile performs on a LUN whose attributes are missing or
// were written for another pool.
func expectLUNRestamped(mockAPI *mockapi.MockOntapAPI, err error) {
	attrs := newResumeDesiredAttrs()
	mockAPI.EXPECT().LunSetAttribute(gomock.Any(), testResumeLUNPath, LUNAttributeFSType, attrs.fsType,
		attrs.driverContext, attrs.luksEncryption, attrs.formatOptions, attrs.poolName).Return(err)
}

// expectLUNCreated sets up the create, the read-back and the attribute write reconcile performs when the
// Flexvol exists without its LUN.
func expectLUNCreated(mockAPI *mockapi.MockOntapAPI, createdLun *api.Lun) {
	mockAPI.EXPECT().LunCreate(gomock.Any(), newResumeDesiredLUN()).Return(nil)
	mockAPI.EXPECT().LunGetByName(gomock.Any(), testResumeLUNPath).Return(createdLun, nil)
	expectLUNRestamped(mockAPI, nil)
}

func TestOntapSanVolume_ReconcileLUNCreateState(t *testing.T) {
	ctx = context.Background()
	volConfig := getVolumeConfig()

	matchingLun := &api.Lun{
		Name:           testResumeLUNPath,
		Comment:        "dummyLun",
		SerialNumber:   "testSerialNumber",
		Size:           "1000000000",
		SpaceAllocated: new(false),
	}

	tests := []struct {
		name          string
		mocks         func(mockAPI *mockapi.MockOntapAPI)
		wantErr       assert.ErrorAssertionFunc
		assertMessage string // This message prints when the test case fails
	}{
		{
			name: "VolumeStillCreating",
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeWaitForStates(gomock.Any(), volConfig.InternalName, []string{"online"},
					[]string{"error"}, gomock.Any()).Return("creating", errors.New("timed out"))
			},
			wantErr:       assert.Error,
			assertMessage: "A volume ONTAP is still building must not be touched.",
		},
		{
			name: "LUNExists_EmptyPoolName",
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				expectExistingVolumeOnline(mockAPI)
				mockAPI.EXPECT().LunGetByName(gomock.Any(), testResumeLUNPath).Return(matchingLun, nil)
				mockAPI.EXPECT().LunGetAttribute(gomock.Any(), testResumeLUNPath, "poolName").Return("", nil)
				expectLUNRestamped(mockAPI, nil)
			},
			wantErr:       assert.NoError,
			assertMessage: "An unstamped LUN should be restamped rather than destroyed",
		},
		{
			name: "LUNExists_PoolNameMatches",
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				expectExistingVolumeOnline(mockAPI)
				mockAPI.EXPECT().LunGetByName(gomock.Any(), testResumeLUNPath).Return(matchingLun, nil)
				mockAPI.EXPECT().LunGetAttribute(gomock.Any(), testResumeLUNPath, "poolName").Return("testPool", nil)
			},
			wantErr:       assertVolumeExistsError,
			assertMessage: "A LUN that already matches this request should be reported as existing",
		},
		{
			name: "LUNExists_PoolNameMismatch",
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				expectExistingVolumeOnline(mockAPI)
				mockAPI.EXPECT().LunGetByName(gomock.Any(), testResumeLUNPath).Return(matchingLun, nil)
				mockAPI.EXPECT().LunGetAttribute(gomock.Any(), testResumeLUNPath, "poolName").Return("differentPool", nil)
				expectLUNRestamped(mockAPI, nil)
			},
			wantErr:       assert.NoError,
			assertMessage: "A LUN stamped for another pool should be restamped, not destroyed",
		},
		{
			name: "LUNExists_GetPoolNameAttributeFails",
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				expectExistingVolumeOnline(mockAPI)
				mockAPI.EXPECT().LunGetByName(gomock.Any(), testResumeLUNPath).Return(matchingLun, nil)
				mockAPI.EXPECT().LunGetAttribute(gomock.Any(), testResumeLUNPath, "poolName").Return("",
					errors.New("failed to get attribute"))
				expectLUNRestamped(mockAPI, nil)
			},
			wantErr:       assert.NoError,
			assertMessage: "An unreadable pool name attribute should be rewritten",
		},
		{
			name: "LUNExists_RestampFails",
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				expectExistingVolumeOnline(mockAPI)
				mockAPI.EXPECT().LunGetByName(gomock.Any(), testResumeLUNPath).Return(matchingLun, nil)
				mockAPI.EXPECT().LunGetAttribute(gomock.Any(), testResumeLUNPath, "poolName").Return("", nil)
				expectLUNRestamped(mockAPI, errors.New("set attribute failed"))
			},
			wantErr: func(t assert.TestingT, err error, i ...interface{}) bool {
				return assert.True(t, errors.IsVolumeCreatingError(err), i...)
			},
			assertMessage: "A failed attribute write must keep the retry on this pool",
		},
		{
			name: "LUNExists_Undersized",
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				smallLun := *matchingLun
				smallLun.Size = "500000000"

				expectExistingVolumeOnline(mockAPI)
				mockAPI.EXPECT().LunGetByName(gomock.Any(), testResumeLUNPath).Return(&smallLun, nil)
				mockAPI.EXPECT().LunSetSize(gomock.Any(), testResumeLUNPath, "1000000000").Return(uint64(1000000000), nil)
				mockAPI.EXPECT().LunGetAttribute(gomock.Any(), testResumeLUNPath, "poolName").Return("testPool", nil)
			},
			wantErr:       assertVolumeExistsError,
			assertMessage: "An undersized LUN should be grown, not destroyed",
		},
		{
			name: "LUNExists_Oversized",
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				bigLun := *matchingLun
				bigLun.Size = "2000000000"

				expectExistingVolumeOnline(mockAPI)
				mockAPI.EXPECT().LunGetByName(gomock.Any(), testResumeLUNPath).Return(&bigLun, nil)
				expectVolumeDestroyed(mockAPI, volConfig.InternalName)
			},
			wantErr:       assert.Error,
			assertMessage: "A LUN that cannot be shrunk should be destroyed",
		},
		{
			name: "VolumeOnWrongAggregate",
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				strayVolume := newResumeExistingVolume()
				strayVolume.Aggregates = []string{"someOtherAggr"}

				mockAPI.EXPECT().VolumeWaitForStates(gomock.Any(), volConfig.InternalName, []string{"online"},
					[]string{"error"}, gomock.Any()).Return("online", nil)
				mockAPI.EXPECT().VolumeInfo(gomock.Any(), volConfig.InternalName).Return(strayVolume, nil)
				expectVolumeDestroyed(mockAPI, volConfig.InternalName)
			},
			wantErr:       assert.Error,
			assertMessage: "A volume on an aggregate this pool cannot use should be destroyed",
		},
		{
			name: "VolumeSpaceReserveMismatch_DestroyFails",
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				strayVolume := newResumeExistingVolume()
				strayVolume.SpaceReserve = "volume"

				mockAPI.EXPECT().VolumeWaitForStates(gomock.Any(), volConfig.InternalName, []string{"online"},
					[]string{"error"}, gomock.Any()).Return("online", nil)
				mockAPI.EXPECT().VolumeInfo(gomock.Any(), volConfig.InternalName).Return(strayVolume, nil)
				mockAPI.EXPECT().VolumeDestroy(gomock.Any(), volConfig.InternalName, true, false).Return(
					errors.New("volume destroy failed"))
			},
			wantErr:       assert.Error,
			assertMessage: "Should error when the destroy of an unusable volume fails",
		},
		{
			name: "VolumeNeedsRepair",
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				staleVolume := newResumeExistingVolume()
				staleVolume.Size = "500000000"
				staleVolume.ExportPolicy = "stale-policy"
				staleVolume.Comment = "stale comment"

				mockAPI.EXPECT().VolumeWaitForStates(gomock.Any(), volConfig.InternalName, []string{"online"},
					[]string{"error"}, gomock.Any()).Return("online", nil)
				mockAPI.EXPECT().VolumeInfo(gomock.Any(), volConfig.InternalName).Return(staleVolume, nil)
				mockAPI.EXPECT().VolumeSetSize(gomock.Any(), volConfig.InternalName, "1000000000").Return(nil)
				mockAPI.EXPECT().VolumeModifyExportPolicy(gomock.Any(), volConfig.InternalName, gomock.Any(), "default").Return(nil)
				mockAPI.EXPECT().VolumeSetComment(gomock.Any(), volConfig.InternalName, volConfig.InternalName,
					gomock.Any(), "testComment").Return(nil)
				mockAPI.EXPECT().LunGetByName(gomock.Any(), testResumeLUNPath).Return(nil,
					errors.NotFoundError("LUN does not exist"))
				expectLUNCreated(mockAPI, matchingLun)
			},
			wantErr:       assert.NoError,
			assertMessage: "A repairable volume should be fixed and its LUN created",
		},
		{
			name: "LUNFindError",
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				expectExistingVolumeOnline(mockAPI)
				mockAPI.EXPECT().LunGetByName(gomock.Any(), testResumeLUNPath).Return(nil, nil)
				expectLUNCreated(mockAPI, matchingLun)
			},
			wantErr:       assert.NoError,
			assertMessage: "LUN create should resume on the existing volume when no LUN is returned.",
		},
		{
			name: "LUNGetByName_ReturnsNonNotFoundError",
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				expectExistingVolumeOnline(mockAPI)
				mockAPI.EXPECT().LunGetByName(gomock.Any(), testResumeLUNPath).Return(nil,
					errors.New("API connection error"))
			},
			wantErr:       assert.Error,
			assertMessage: "Should return error when LunGetByName returns a non-NotFoundError",
		},
		{
			name: "LUNDoesNotExist_LUNCreated",
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				expectExistingVolumeOnline(mockAPI)
				mockAPI.EXPECT().LunGetByName(gomock.Any(), testResumeLUNPath).Return(nil,
					errors.NotFoundError("LUN does not exist"))
				expectLUNCreated(mockAPI, matchingLun)
			},
			wantErr:       assert.NoError,
			assertMessage: "The volume must be kept and its LUN created on it.",
		},
		{
			name: "LUNDoesNotExist_LUNCreateStillInProgress",
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				// A LUN create ONTAP rejects because the Flexvol is still being built must leave both alone,
				// so gomock fails the test if a destroy is attempted.
				expectExistingVolumeOnline(mockAPI)
				mockAPI.EXPECT().LunGetByName(gomock.Any(), testResumeLUNPath).Return(nil,
					errors.NotFoundError("LUN does not exist"))
				mockAPI.EXPECT().LunCreate(gomock.Any(), newResumeDesiredLUN()).Return(
					api.VolumeCreateJobExistsError("job exists"))
			},
			wantErr: func(t assert.TestingT, err error, msgAndArgs ...interface{}) bool {
				return assert.True(t, errors.IsVolumeCreatingError(err), msgAndArgs...)
			},
			assertMessage: "A Flexvol ONTAP is still building must be handed back to the core as still creating",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			mockAPI, driver := newMockOntapSANDriver(t)
			test.mocks(mockAPI)

			err := driver.reconcileLUNCreateState(ctx, &volConfig, newResumeDesiredVolume(),
				newResumeDesiredLUN(), newResumeDesiredAttrs(), []string{ONTAPTEST_VSERVER_AGGR_NAME})

			if !test.wantErr(t, err, test.assertMessage) {
				return
			}
		})
	}
}

func TestOntapSanVolume_ReconcileLUNCreateState_StillCreatingIsRetryable(t *testing.T) {
	ctx := context.Background()
	mockAPI, driver := newMockOntapSANDriver(t)
	volConfig := getVolumeConfig()

	// A Flexvol ONTAP has not brought online yet must be left alone: no VolumeInfo, no LUN work and no
	// destroy, so gomock fails the test if any of those are called.
	mockAPI.EXPECT().VolumeWaitForStates(gomock.Any(), volConfig.InternalName, []string{"online"},
		[]string{"error"}, gomock.Any()).Return("creating", errors.New("timed out"))

	err := driver.reconcileLUNCreateState(ctx, &volConfig, newResumeDesiredVolume(), newResumeDesiredLUN(),
		newResumeDesiredAttrs(), []string{ONTAPTEST_VSERVER_AGGR_NAME})

	assert.True(t, errors.IsVolumeCreatingError(err), "expected VolumeCreatingError, got %v", err)
}

func TestOntapSanVolumeCreate_ValidationFail(t *testing.T) {
	ctx := context.Background()

	mockAPI, driver := newMockOntapSANDriver(t)

	volConfig := getVolumeConfig()
	volAttrs := map[string]sa.Request{}

	type args struct {
		snapshotReserve   string
		encryption        string
		PeerVolumeHandle  string
		FileSystem        string
		QosPolicy         string
		AdaptiveQosPolicy string
		LimitVolumeSize   string
	}

	tests := []struct {
		name          string
		arg           args
		mocks         func(mockAPI *mockapi.MockOntapAPI)
		wantErr       assert.ErrorAssertionFunc
		assertMessage string // This message prints when the test case fails
	}{
		{
			name: "VolumeExists_Fail",
			arg: args{
				snapshotReserve:  "10",
				encryption:       "false",
				PeerVolumeHandle: "",
				FileSystem:       "xfs",
			},
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeExists(gomock.Any(), volConfig.InternalName).Return(false,
					errors.New("volume checks fail"))
			},
			wantErr:       assert.Error,
			assertMessage: "Volume is not present in backend",
		},
		{
			name: "Volume_Found_Unusable",
			arg: args{
				snapshotReserve:  "10",
				encryption:       "false",
				PeerVolumeHandle: "",
				FileSystem:       "xfs",
			},
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				strayVolume := newSANCreateExistingVolume(volConfig.InternalName)
				strayVolume.SnapshotPolicy = "some-other-policy"

				mockAPI.EXPECT().VolumeExists(gomock.Any(), volConfig.InternalName).Return(true, nil).Times(1)
				mockAPI.EXPECT().TieringPolicyValue(gomock.Any()).Return("fake-tier-policy").Times(1)
				mockAPI.EXPECT().VolumeWaitForStates(gomock.Any(), volConfig.InternalName, []string{"online"},
					[]string{"error"}, gomock.Any()).Return("online", nil).Times(1)
				mockAPI.EXPECT().VolumeInfo(gomock.Any(), volConfig.InternalName).Return(strayVolume, nil).Times(1)
				expectVolumeDestroyed(mockAPI, volConfig.InternalName)
			},
			wantErr:       assert.Error,
			assertMessage: "A leftover volume this request cannot reuse should be destroyed",
		},
		{
			name: "SnapshotReserve_Fail",
			arg: args{
				snapshotReserve:  "InvalidValue",
				encryption:       "false",
				PeerVolumeHandle: "",
				FileSystem:       "xfs",
			},
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeExists(gomock.Any(), volConfig.InternalName).Return(false, nil).Times(1)
				mockAPI.EXPECT().TieringPolicyValue(gomock.Any()).Return("fake-tier-policy").Times(1)
				mockAPI.EXPECT().GetSVMAggregateSpace(gomock.Any(), "pool1").Return(nil, errors.New("aggregate not found")).Times(1)
			},
			wantErr:       assert.Error,
			assertMessage: "SnapshotReserve validation passed",
		},
		{
			name: "Encryption_fail",
			arg: args{
				snapshotReserve:  "10",
				encryption:       "InvalidValue",
				PeerVolumeHandle: "",
				FileSystem:       "xfs",
			},
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeExists(gomock.Any(), volConfig.InternalName).Return(false, nil)
			},
			wantErr:       assert.Error,
			assertMessage: "Encryption validation pass",
		},
		{
			name: "PeerVolumeHandle",
			arg: args{
				snapshotReserve:  "10",
				encryption:       "false",
				PeerVolumeHandle: "svm2:vol1",
				FileSystem:       "xfs",
			},
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeExists(gomock.Any(), volConfig.InternalName).Return(false, nil)
				mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
				mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)
				mockAPI.EXPECT().GetSVMPeers(gomock.Any()).Return([]string{"InvalidSVM"}, nil)
			},
			wantErr:       assert.Error,
			assertMessage: "Get the peer storage pool and volume information",
		},
		{
			name: "CheckSupportedFilesystem",
			arg: args{
				snapshotReserve:  "10",
				encryption:       "false",
				PeerVolumeHandle: "",
				FileSystem:       "InvalidFilesystem",
			},
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeExists(gomock.Any(), volConfig.InternalName).Return(false, nil)
				mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
				mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)
			},
			wantErr:       assert.Error,
			assertMessage: "File system type is valid",
		},
		{
			name: "QosPolicy",
			arg: args{
				snapshotReserve:   "10",
				encryption:        "false",
				PeerVolumeHandle:  "",
				FileSystem:        "xfs",
				QosPolicy:         "fake-qos-policy",
				AdaptiveQosPolicy: "fake-adaptive-policy",
			},
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeExists(gomock.Any(), volConfig.InternalName).Return(false, nil)
				mockAPI.EXPECT().TieringPolicyValue(gomock.Any()).Return("fake-tier-policy")
			},
			wantErr:       assert.Error,
			assertMessage: "QosPolicy is valid",
		},
		{
			name: "getAggregates_fail",
			arg: args{
				snapshotReserve:   "10",
				encryption:        "false",
				PeerVolumeHandle:  "",
				FileSystem:        "xfs",
				QosPolicy:         "fake-qos-policy",
				AdaptiveQosPolicy: "",
			},
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeExists(gomock.Any(), volConfig.InternalName).Return(false, nil)
				mockAPI.EXPECT().TieringPolicyValue(gomock.Any()).Return("fake-tier-policy")
				mockAPI.EXPECT().GetSVMAggregateSpace(gomock.Any(), "pool1").Return(nil, errors.New("aggregate not found"))
			},
			wantErr:       assert.Error,
			assertMessage: "Get the SVM aggregates",
		},
		{
			name: "InvalidVolumeSizeLimits",
			arg: args{
				snapshotReserve:   "10",
				encryption:        "false",
				PeerVolumeHandle:  "",
				FileSystem:        "xfs",
				QosPolicy:         "fake-qos-policy",
				AdaptiveQosPolicy: "",
				LimitVolumeSize:   "InvalidSize",
			},
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeExists(gomock.Any(), volConfig.InternalName).Return(false, nil)
			},
			wantErr:       assert.Error,
			assertMessage: "Volume size limit validation has passed",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			pool1 := storage.NewStoragePool(nil, "pool1")
			pool1.SetInternalAttributes(map[string]string{
				SnapshotPolicy:    "fake-snap-policy",
				SnapshotReserve:   test.arg.snapshotReserve,
				QosPolicy:         test.arg.QosPolicy,
				AdaptiveQosPolicy: test.arg.AdaptiveQosPolicy,
			})
			driver.physicalPools = map[string]storage.Pool{"pool1": pool1}
			volConfig.Encryption = test.arg.encryption
			volConfig.PeerVolumeHandle = test.arg.PeerVolumeHandle
			volConfig.FileSystem = test.arg.FileSystem
			driver.Config.LimitAggregateUsage = "10"
			driver.Config.CommonStorageDriverConfig.LimitVolumeSize = test.arg.LimitVolumeSize

			test.mocks(mockAPI)

			err := driver.Create(ctx, &volConfig, pool1, volAttrs)
			if !test.wantErr(t, err, test.assertMessage) {
				return
			}
		})
	}
}

func TestOntapSanVolumeCreate_VolumeExistsRecordsAutosize(t *testing.T) {
	ctx := context.Background()
	mockAPI, driver := newMockOntapSANDriver(t)

	pool1 := storage.NewStoragePool(nil, ONTAPTEST_VSERVER_AGGR_NAME)
	driver.physicalPools = map[string]storage.Pool{ONTAPTEST_VSERVER_AGGR_NAME: pool1}
	threshold := 80
	driver.Config.OntapAutosizePolicy = &drivers.OntapAutosizeConfig{
		Mode:                 api.VolumeAutosizeModeGrow,
		GrowThresholdPercent: &threshold,
		MaximumSize:          "50%",
	}
	volConfig := getVolumeConfig()
	matchingLun := &api.Lun{
		Name:           testResumeLUNPath,
		Comment:        "dummyLun",
		SerialNumber:   "testSerialNumber",
		Size:           "1073741824",
		SpaceAllocated: new(false),
	}

	mockAPI.EXPECT().VolumeExists(gomock.Any(), volConfig.InternalName).Return(true, nil)
	mockAPI.EXPECT().TieringPolicyValue(gomock.Any()).Return("fake-tier-policy")
	existingVolume := newResumeExistingVolume()
	existingVolume.Size = "9000000000"
	mockAPI.EXPECT().VolumeWaitForStates(gomock.Any(), volConfig.InternalName, []string{"online"},
		[]string{"error"}, gomock.Any()).Return("online", nil)
	mockAPI.EXPECT().VolumeInfo(gomock.Any(), volConfig.InternalName).Return(existingVolume, nil)
	// A FlexVol left by a create that never reached the autosize call has no policy, so the resume writes it.
	mockAPI.EXPECT().VolumeSetAutosizePolicy(gomock.Any(), volConfig.InternalName, existingVolume.UUID, gomock.Any()).
		DoAndReturn(func(_ context.Context, _, _ string, policy api.VolumeAutosizePolicy) error {
			assert.Equal(t, api.VolumeAutosizeModeGrow, policy.Mode)
			assert.Equal(t, threshold, policy.GrowThresholdPercent)
			return nil
		})
	mockAPI.EXPECT().VolumeSetComment(gomock.Any(), volConfig.InternalName, volConfig.InternalName,
		gomock.Any(), gomock.Any()).Return(nil)
	mockAPI.EXPECT().LunGetByName(gomock.Any(), testResumeLUNPath).Return(matchingLun, nil)
	mockAPI.EXPECT().LunGetAttribute(gomock.Any(), testResumeLUNPath, "poolName").Return(ONTAPTEST_VSERVER_AGGR_NAME, nil)

	err := driver.Create(ctx, &volConfig, pool1, map[string]sa.Request{})

	assert.True(t, drivers.IsVolumeExistsError(err))
	assert.Equal(t, api.VolumeAutosizeModeGrow, volConfig.OntapAutosizeMode)
	assert.Equal(t, strconv.Itoa(threshold), volConfig.OntapAutosizeGrowThresholdPercent)
	assert.Equal(t, "50%", volConfig.OntapAutosizeMaximumSize)
}

func TestOntapSanVolumeCreate_AutosizeMaximumBelowFlexvolSize(t *testing.T) {
	ctx := context.Background()
	mockAPI, driver := newMockOntapSANDriver(t)

	pool1 := storage.NewStoragePool(nil, "pool1")
	driver.physicalPools = map[string]storage.Pool{"pool1": pool1}
	threshold := 80
	driver.Config.OntapAutosizePolicy = &drivers.OntapAutosizeConfig{
		Mode:                 api.VolumeAutosizeModeGrow,
		GrowThresholdPercent: &threshold,
		MaximumSize:          "1Mi",
	}
	volConfig := getVolumeConfig()

	mockAPI.EXPECT().VolumeExists(gomock.Any(), volConfig.InternalName).Return(false, nil)
	mockAPI.EXPECT().VolumeCreate(gomock.Any(), gomock.Any()).Times(0)

	err := driver.Create(ctx, &volConfig, pool1, map[string]sa.Request{})

	assert.ErrorContains(t, err, "ontapAutosize maximum 1048576 bytes is below required FlexVol size")
}

func TestOntapSanVolumeCreate_GetPool(t *testing.T) {
	ctx := context.Background()

	mockAPI, driver := newMockOntapSANDriver(t)

	pool1 := storage.NewStoragePool(nil, "pool1")
	pool2 := storage.NewStoragePool(nil, "pool2")
	driver.physicalPools = map[string]storage.Pool{"pool1": pool1}
	driver.virtualPools = map[string]storage.Pool{"pool1": pool1}

	volAttrs := map[string]sa.Request{}

	mockAPI.EXPECT().VolumeExists(gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, volumeName string) (bool, error) {
			return false, nil
		},
	).MaxTimes(1)

	err := driver.Create(ctx, new(getVolumeConfig()), pool2, volAttrs)

	assert.Error(t, err, "Storage pool is present in backend")
}

func TestOntapSanVolumeCreate_VolumeCreateFail(t *testing.T) {
	ctx := context.Background()

	mockAPI, driver := newMockOntapSANDriver(t)

	pool1 := storage.NewStoragePool(nil, "pool1")
	pool1.SetInternalAttributes(map[string]string{
		QosPolicy:         "fake-qos-policy",
		AdaptiveQosPolicy: "",
	})
	driver.physicalPools = map[string]storage.Pool{"pool1": pool1}

	volConfig := getVolumeConfig()
	volAttrs := map[string]sa.Request{}

	tests := []struct {
		name          string
		mocks         func(mockAPI *mockapi.MockOntapAPI)
		wantErr       assert.ErrorAssertionFunc
		wantTerminal  bool
		assertMessage string // This message prints when the test case fails
	}{
		{
			name: "volumeCreateFail",
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeExists(gomock.Any(), volConfig.InternalName).Return(false, nil)
				mockAPI.EXPECT().TieringPolicyValue(gomock.Any()).Return("fake-tier-policy")
				mockAPI.EXPECT().VolumeCreate(gomock.Any(), gomock.Any()).Return("", errors.New("volume creation failed"))
				mockAPI.EXPECT().SupportsFeature(gomock.Any(), gomock.Any()).AnyTimes().Return(false)
			},
			wantErr:       assert.Error,
			assertMessage: "Volume is created",
		},
		{
			name: "LunCreateFail",
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeExists(gomock.Any(), volConfig.InternalName).Return(false, nil)
				mockAPI.EXPECT().TieringPolicyValue(gomock.Any()).Return("fake-tier-policy")
				mockAPI.EXPECT().VolumeCreate(gomock.Any(), gomock.Any()).Return("volume-uuid", nil)
				mockAPI.EXPECT().LunCreate(gomock.Any(), gomock.Any()).Return(errors.New("lun creation failed"))
				mockAPI.EXPECT().VolumeDestroyByUUID(gomock.Any(), "volume-uuid", gomock.Any(), gomock.Any(),
					gomock.Any()).Return(nil)
				mockAPI.EXPECT().VolumeExists(gomock.Any(), volConfig.InternalName).Return(false, nil)
			},
			wantErr:       assert.Error,
			wantTerminal:  true,
			assertMessage: "LUN is created",
		},
		{
			name: "LunCreateFail_volumeDestroyFail",
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeExists(gomock.Any(), volConfig.InternalName).Return(false, nil)
				mockAPI.EXPECT().TieringPolicyValue(gomock.Any()).Return("fake-tier-policy")
				mockAPI.EXPECT().VolumeCreate(gomock.Any(), gomock.Any()).Return("", nil)
				mockAPI.EXPECT().LunCreate(gomock.Any(), gomock.Any()).Return(errors.New("lun creation failed"))
				mockAPI.EXPECT().VolumeDestroy(gomock.Any(), gomock.Any(),
					gomock.Any(), gomock.Any()).Return(errors.New("volume destroy failed"))
			},
			wantErr:       assert.Error,
			assertMessage: "LUN creation failed and respective volume deleted",
		},
		{
			name: "UpdateLunAttributeFailed",
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeExists(gomock.Any(), volConfig.InternalName).Return(false, nil)
				mockAPI.EXPECT().TieringPolicyValue(gomock.Any()).Return("fake-tier-policy")
				mockAPI.EXPECT().VolumeCreate(gomock.Any(), gomock.Any()).Return("volume-uuid", nil)
				mockAPI.EXPECT().LunCreate(gomock.Any(), gomock.Any()).Return(nil)
				mockAPI.EXPECT().LunGetByName(gomock.Any(), gomock.Any()).Return(&api.Lun{Size: "1", State: "online"}, nil).MaxTimes(10)
				mockAPI.EXPECT().LunSetAttribute(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(),
					gomock.Any(), gomock.Any(), gomock.Any()).Return(errors.New("failed to set LUN attribute"))
				mockAPI.EXPECT().VolumeDestroyByUUID(gomock.Any(), "volume-uuid", gomock.Any(), gomock.Any(),
					gomock.Any()).Return(nil)
			},
			wantErr:       assert.Error,
			wantTerminal:  true,
			assertMessage: "LUN attributes are updated",
		},
		{
			name: "LunCreateFail_VolumeDestroyFail",
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().TieringPolicyValue(gomock.Any()).Return("fake-tier-policy")
				mockAPI.EXPECT().VolumeCreate(gomock.Any(), gomock.Any()).Return("", nil)
				mockAPI.EXPECT().LunCreate(gomock.Any(), gomock.Any()).Return(nil)
				mockAPI.EXPECT().LunGetByName(gomock.Any(), gomock.Any()).Return(&api.Lun{Size: "1", State: "online"}, nil).MaxTimes(10)
				mockAPI.EXPECT().LunSetAttribute(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(),
					gomock.Any(), gomock.Any(), gomock.Any()).Return(errors.New("failed to set LUN attribute"))
				mockAPI.EXPECT().VolumeDestroy(gomock.Any(), gomock.Any(),
					gomock.Any(), gomock.Any()).Return(errors.New("volume destroy failed"))
			},
			wantErr:       assert.Error,
			assertMessage: "Volume deletion failed",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			test.mocks(mockAPI)

			err := driver.Create(ctx, &volConfig, pool1, volAttrs)

			if !test.wantErr(t, err, test.assertMessage) {
				return
			}
			if test.wantTerminal {
				assert.False(t, errors.IsVolumeCreatingError(err),
					"hard LUN failure must not be retryable after cleanup: %v", err)
				assert.False(t, errors.IsVolumeDeletingError(err),
					"confirmed cleanup must not report deletion still in progress: %v", err)
				assert.Empty(t, volConfig.BackendVolumeID,
					"the ID of a destroyed Flexvol must not be left on the volume config")
			}
		})
	}
}

func TestOntapSanVolumeCreate_PhysicalPoolFailureTriesOnlyThatAggregate(t *testing.T) {
	ctx := context.Background()
	mockAPI, driver := newMockOntapSANDriver(t)

	poolAttrs := map[string]string{
		QosPolicy:         "fake-qos-policy",
		AdaptiveQosPolicy: "",
	}
	aggr1 := storage.NewStoragePool(nil, "aggr1")
	aggr1.SetInternalAttributes(poolAttrs)
	aggr2 := storage.NewStoragePool(nil, "aggr2")
	aggr2.SetInternalAttributes(poolAttrs)
	driver.physicalPools = map[string]storage.Pool{"aggr1": aggr1, "aggr2": aggr2}
	driver.virtualPools = map[string]storage.Pool{}

	volConfig := getVolumeConfig()

	mockAPI.EXPECT().VolumeExists(gomock.Any(), volConfig.InternalName).Return(false, nil)
	mockAPI.EXPECT().TieringPolicyValue(gomock.Any()).Return("fake-tier-policy")
	mockAPI.EXPECT().SupportsFeature(gomock.Any(), gomock.Any()).AnyTimes().Return(false)
	mockAPI.EXPECT().VolumeCreate(gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, volume api.Volume) (string, error) {
			assert.Equal(t, []string{"aggr1"}, volume.Aggregates)
			return "", errors.New("volume creation failed")
		},
	)

	err := driver.Create(ctx, &volConfig, aggr1, map[string]sa.Request{})

	assert.Error(t, err)
	assert.False(t, drivers.IsBackendIneligibleError(err))
	var backendIneligible *drivers.BackendIneligibleError
	assert.False(t, errors.As(err, &backendIneligible))
	assert.ErrorContains(t, err, "backend cannot satisfy create request")
	assert.ErrorContains(t, err, "aggr1")
	assert.NotContains(t, err.Error(), "aggr2")
}

// newSANCreatePool returns a pool with the minimum attributes Create needs for a LUN-backed volume.
func newSANCreatePool() storage.Pool {
	pool := storage.NewStoragePool(nil, "pool1")
	pool.SetInternalAttributes(map[string]string{
		SnapshotPolicy:  "fake-snap-policy",
		SnapshotReserve: "10",
	})
	return pool
}

// newSANCreateExistingVolume returns the Flexvol VolumeInfo reports for a leftover volume whose unfixable
// attributes -- aggregate, snapshot policy and snapshot reserve -- already match newSANCreatePool.
func newSANCreateExistingVolume(name string) *api.Volume {
	return &api.Volume{
		Name:            name,
		Aggregates:      []string{"pool1"},
		Size:            "10000000000000",
		SnapshotPolicy:  "fake-snap-policy",
		SnapshotReserve: 10,
	}
}

func TestOntapSanVolumeCreate_VolumeCreateInProgress(t *testing.T) {
	ctx := context.Background()
	mockAPI, driver := newMockOntapSANDriver(t)

	pool1 := newSANCreatePool()
	driver.physicalPools = map[string]storage.Pool{"pool1": pool1}

	volConfig := getVolumeConfig()
	volAttrs := map[string]sa.Request{}

	// ONTAP is still creating the volume; no LunCreate and no VolumeDestroy may be issued, so gomock fails
	// the test if either is called.
	mockAPI.EXPECT().VolumeExists(gomock.Any(), volConfig.InternalName).Return(false, nil)
	mockAPI.EXPECT().TieringPolicyValue(gomock.Any()).Return("fake-tier-policy")
	mockAPI.EXPECT().VolumeCreate(gomock.Any(), gomock.Any()).Return("",
		api.VolumeCreateJobExistsError("volume vol1 is busy: Volume is busy with a volume create, job ID [abc]"))
	mockAPI.EXPECT().IsSANOptimized().AnyTimes().Return(false)
	mockAPI.EXPECT().SupportsFeature(gomock.Any(), gomock.Any()).AnyTimes().Return(false)

	err := driver.Create(ctx, &volConfig, pool1, volAttrs)

	assert.True(t, errors.IsVolumeCreatingError(err), "expected VolumeCreatingError, got %v", err)
}

func TestOntapSanVolumeCreate_LunCreateInProgress(t *testing.T) {
	ctx := context.Background()
	mockAPI, driver := newMockOntapSANDriver(t)

	pool1 := newSANCreatePool()
	driver.physicalPools = map[string]storage.Pool{"pool1": pool1}

	volConfig := getVolumeConfig()
	volAttrs := map[string]sa.Request{}

	// The volume is still being created, so the LUN create is rejected; the volume must not be destroyed.
	mockAPI.EXPECT().VolumeExists(gomock.Any(), volConfig.InternalName).Return(false, nil)
	mockAPI.EXPECT().TieringPolicyValue(gomock.Any()).Return("fake-tier-policy")
	mockAPI.EXPECT().VolumeCreate(gomock.Any(), gomock.Any()).Return("", nil)
	mockAPI.EXPECT().LunCreate(gomock.Any(), gomock.Any()).Return(
		api.VolumeCreateJobExistsError("volume is busy creating LUN /vol/vol1/lun0: Volume is busy, job id 1234"))
	mockAPI.EXPECT().IsSANOptimized().AnyTimes().Return(false)
	mockAPI.EXPECT().SupportsFeature(gomock.Any(), gomock.Any()).AnyTimes().Return(false)

	err := driver.Create(ctx, &volConfig, pool1, volAttrs)

	assert.True(t, errors.IsVolumeCreatingError(err), "expected VolumeCreatingError, got %v", err)
}

func TestOntapSanVolumeCreate_LunCreateFailCleanupStillDeleting(t *testing.T) {
	ctx := context.Background()
	mockAPI, driver := newMockOntapSANDriver(t)

	pool1 := newSANCreatePool()
	driver.physicalPools = map[string]storage.Pool{"pool1": pool1}

	volConfig := getVolumeConfig()
	volAttrs := map[string]sa.Request{}

	// The LUN create fails for good, but the Flexvol stays busy for the whole delete budget. The name is not
	// free for any aggregate yet, so the create has to stay retryable on this pool instead of being reported
	// as a terminal failure.
	mockAPI.EXPECT().VolumeExists(gomock.Any(), volConfig.InternalName).Return(false, nil).Times(1)
	mockAPI.EXPECT().TieringPolicyValue(gomock.Any()).Return("fake-tier-policy")
	mockAPI.EXPECT().VolumeCreate(gomock.Any(), gomock.Any()).Return("volume-uuid", nil)
	mockAPI.EXPECT().LunCreate(gomock.Any(), gomock.Any()).Return(errors.New("lun creation failed"))
	mockAPI.EXPECT().VolumeDestroyByUUID(gomock.Any(), "volume-uuid", volConfig.InternalName, true, false).
		Return(errors.New("API State: failure, Message: Volume busy., Code: 524486"))
	mockAPI.EXPECT().IsSANOptimized().AnyTimes().Return(false)
	mockAPI.EXPECT().SupportsFeature(gomock.Any(), gomock.Any()).AnyTimes().Return(false)

	err := driver.Create(ctx, &volConfig, pool1, volAttrs)

	assert.True(t, errors.IsVolumeDeletingError(err),
		"a cleanup still in progress must keep the create retryable, got %v", err)
	assert.False(t, errors.IsVolumeCreatingError(err),
		"a delete still in progress is not a create in progress, got %v", err)
	assert.Equal(t, "volume-uuid", volConfig.BackendVolumeID,
		"the volume ID must remain available while cleanup is still in progress")
}

func TestRollbackFailedCreate_ReturnsCauseAfterCleanup(t *testing.T) {
	mockAPI, _ := newMockOntapSANDriver(t)
	cause := errors.New("lun creation failed")
	volConfig := &storage.VolumeConfig{InternalName: "vol1", BackendVolumeID: "volume-uuid"}

	// The FlexVol is destroyed by the UUID recorded when it was created; its LUN goes with it.
	mockAPI.EXPECT().VolumeDestroyByUUID(gomock.Any(), "volume-uuid", volConfig.InternalName, true, false).
		Return(nil)

	err := rollbackFailedCreate(context.Background(), mockAPI, volConfig, cause)

	assert.ErrorIs(t, err, cause)
	assert.False(t, errors.IsVolumeCreatingError(err))
	assert.False(t, errors.IsVolumeDeletingError(err))
	assert.Empty(t, volConfig.BackendVolumeID)
}

func TestOntapSanCreateLUN_AcceptedCreateReadBackFailureIsRetryable(t *testing.T) {
	mockAPI, driver := newMockOntapSANDriver(t)
	lun := newResumeDesiredLUN()

	// Once ONTAP accepts the LUN create, a read-back failure must leave the LUN and Flexvol in place.
	// No destroy is expected; gomock fails the test if cleanup is attempted.
	mockAPI.EXPECT().LunCreate(gomock.Any(), lun).Return(nil)
	mockAPI.EXPECT().LunGetByName(gomock.Any(), lun.Name).Return(nil, nil)

	volConfig := &storage.VolumeConfig{InternalName: newResumeDesiredVolume().Name}
	err := driver.createLUN(context.Background(), volConfig, lun, newResumeDesiredAttrs(), false)

	assert.True(t, errors.IsVolumeCreatingError(err), "expected VolumeCreatingError, got %v", err)
}

func TestOntapSanVolumeCreate_ResumesLunCreateOnExistingVolume(t *testing.T) {
	ctx := context.Background()
	mockAPI, driver := newMockOntapSANDriver(t)

	pool1 := newSANCreatePool()
	driver.physicalPools = map[string]storage.Pool{"pool1": pool1}

	volConfig := getVolumeConfig()
	volAttrs := map[string]sa.Request{}

	// The volume exists without its LUN, so Create must keep the volume (no VolumeDestroy), skip VolumeCreate
	// and create the LUN on the existing volume.
	mockAPI.EXPECT().VolumeExists(gomock.Any(), volConfig.InternalName).Return(true, nil)
	mockAPI.EXPECT().VolumeWaitForStates(gomock.Any(), volConfig.InternalName, []string{"online"},
		[]string{"error"}, gomock.Any()).Return("online", nil)
	mockAPI.EXPECT().VolumeInfo(gomock.Any(), volConfig.InternalName).Return(
		newSANCreateExistingVolume(volConfig.InternalName), nil)
	mockAPI.EXPECT().VolumeSetComment(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		Return(nil).AnyTimes()
	mockAPI.EXPECT().LunGetByName(gomock.Any(), gomock.Any()).Return(nil,
		errors.NotFoundError("LUN does not exist")).Times(1)
	mockAPI.EXPECT().TieringPolicyValue(gomock.Any()).Return("fake-tier-policy")
	mockAPI.EXPECT().LunCreate(gomock.Any(), gomock.Any()).Return(nil)
	mockAPI.EXPECT().LunGetByName(gomock.Any(), gomock.Any()).Return(
		&api.Lun{Size: "1", State: "online"}, nil).MaxTimes(10)
	mockAPI.EXPECT().LunSetAttribute(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(),
		gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
	mockAPI.EXPECT().IsSANOptimized().AnyTimes().Return(false)
	mockAPI.EXPECT().SupportsFeature(gomock.Any(), gomock.Any()).AnyTimes().Return(false)

	err := driver.Create(ctx, &volConfig, pool1, volAttrs)

	assert.NoError(t, err, "expected Create to resume LUN creation on the existing volume")
}

func TestOntapSanVolumeCreate_ResumeDuplicateLunIsReconciledOnRetry(t *testing.T) {
	ctx := context.Background()
	mockAPI, driver := newMockOntapSANDriver(t)

	pool1 := newSANCreatePool()
	driver.physicalPools = map[string]storage.Pool{"pool1": pool1}

	volConfig := getVolumeConfig()

	mockAPI.EXPECT().VolumeExists(gomock.Any(), volConfig.InternalName).Return(true, nil)
	mockAPI.EXPECT().VolumeWaitForStates(gomock.Any(), volConfig.InternalName, []string{"online"},
		[]string{"error"}, gomock.Any()).Return("online", nil)
	mockAPI.EXPECT().VolumeInfo(gomock.Any(), volConfig.InternalName).Return(
		newSANCreateExistingVolume(volConfig.InternalName), nil)
	mockAPI.EXPECT().VolumeSetComment(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		Return(nil).AnyTimes()
	mockAPI.EXPECT().TieringPolicyValue(gomock.Any()).Return("fake-tier-policy")
	// The first lookup misses because the LUN is not visible yet; the create then fails as a duplicate, and
	// the LUN shows up afterwards. The Flexvol must survive and the LUN is reconciled by the next attempt:
	// gomock fails the test on VolumeDestroy or on stamping the LUN in this attempt.
	gomock.InOrder(
		mockAPI.EXPECT().LunGetByName(gomock.Any(), gomock.Any()).Return(nil, errors.NotFoundError("not yet")),
		mockAPI.EXPECT().LunCreate(gomock.Any(), gomock.Any()).Return(errors.AlreadyExistsError("duplicate entry")),
		mockAPI.EXPECT().LunGetByName(gomock.Any(), gomock.Any()).Return(&api.Lun{Size: "1", State: "online"}, nil).
			MaxTimes(10),
	)
	mockAPI.EXPECT().IsSANOptimized().AnyTimes().Return(false)
	mockAPI.EXPECT().SupportsFeature(gomock.Any(), gomock.Any()).AnyTimes().Return(false)

	err := driver.Create(ctx, &volConfig, pool1, map[string]sa.Request{})

	assert.True(t, errors.IsVolumeCreatingError(err),
		"a LUN that turns out to exist must be reconciled on the retry, got %v", err)
}

func TestOntapSanVolumeCreate_FormatOptions(t *testing.T) {
	ctx := context.Background()
	mockAPI, d := newMockOntapSANDriver(t)

	luks := "true"
	fsType := "xfs"

	// Setting up what formatOptions could look like.
	tempFormatOptions := strings.Join([]string{"-b 4096", "-T stirde=2056, stripe=16"},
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
		LUKSEncryption:    luks,
		FormatOptions:     tempFormatOptions,
	})
	d.physicalPools = map[string]storage.Pool{"pool1": pool1}

	// Setting up expected calls.
	mockAPI.EXPECT().VolumeExists(gomock.Any(), gomock.Any()).Return(false, nil).MaxTimes(1)
	mockAPI.EXPECT().VolumeCreate(gomock.Any(), gomock.Any()).Return("", nil).MaxTimes(1)
	mockAPI.EXPECT().LunCreate(gomock.Any(), gomock.Any()).Return(nil).MaxTimes(1)
	mockAPI.EXPECT().LunGetByName(gomock.Any(), gomock.Any()).Return(&api.Lun{Size: "1", State: "online"}, nil).MaxTimes(10)
	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsREST().AnyTimes().Return(true)
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)
	mockAPI.EXPECT().IsSANOptimized().AnyTimes().Return(false)
	mockAPI.EXPECT().SupportsFeature(gomock.Any(), gomock.Any()).AnyTimes().Return(false)

	// This is the assertion of this unit test,
	// checking whether the argument FormatOptions matches with what we pass in the internal attributes.
	mockAPI.EXPECT().LunSetAttribute(gomock.Any(), gomock.Any(), gomock.Any(), fsType, gomock.Any(), luks, tempFormatOptions, gomock.Any()).Return(nil).MaxTimes(1)

	volAttrs := map[string]sa.Request{}

	err := d.Create(ctx, new(getVolumeConfig()), pool1, volAttrs)

	assert.Nil(t, err, "Error is not nil")
}

func TestOntapSanVolumeCreate_InvalidVolumeSize(t *testing.T) {
	mockAPI, driver := newMockOntapSANDriver(t)

	pool1 := storage.NewStoragePool(nil, "pool1")
	pool1.SetInternalAttributes(map[string]string{
		SnapshotPolicy:  "fake-snap-policy",
		SnapshotReserve: "10",
	})
	driver.physicalPools = map[string]storage.Pool{"pool1": pool1}
	tests := []struct {
		volumeSize string
	}{
		{"invalid"},
		{"-1002947563b"},
	}

	for _, test := range tests {
		t.Run(test.volumeSize, func(t *testing.T) {
			ctx := context.Background()

			volConfig := getVolumeConfig()
			volConfig.Size = test.volumeSize
			volAttrs := map[string]sa.Request{}

			mockAPI.EXPECT().VolumeExists(gomock.Any(), gomock.Any()).DoAndReturn(
				func(ctx context.Context, volumeName string) (bool, error) {
					return false, nil
				},
			).MaxTimes(1)

			err := driver.Create(ctx, &volConfig, pool1, volAttrs)
			assert.Error(t, err, "Test has passed with invalid Volume size. Expected to fail")
		})
	}
}

func TestOntapSanVolumeClone(t *testing.T) {
	ctx := context.Background()
	mockAPI, driver := newMockOntapSANDriver(t)
	luks := "true"
	threshold := 80
	driver.Config.OntapAutosizePolicy = &drivers.OntapAutosizeConfig{
		Mode:                 api.VolumeAutosizeModeGrow,
		GrowThresholdPercent: &threshold,
		MaximumSize:          "20%",
	}
	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)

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
		LUKSEncryption:    luks,
		SplitOnClone:      "false",
	})
	driver.physicalPools = map[string]storage.Pool{"pool1": pool1}
	pool1.Attributes()["labels"] = sa.NewLabelOffer(map[string]string{
		"type": "clone",
	})

	driver.Config.Labels = pool1.GetLabels(ctx, "")

	volConfig := getVolumeConfig()
	volume := api.Volume{
		Name:    "vol1",
		Comment: "iscsi volume",
	}
	mockAPI.EXPECT().VolumeInfo(gomock.Any(), volConfig.CloneSourceVolume).Return(&volume, nil)
	mockAPI.EXPECT().VolumeExists(gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, volumeName string) (bool, error) {
			return false, nil
		},
	).MaxTimes(1)

	mockAPI.EXPECT().VolumeSnapshotCreate(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
	mockAPI.EXPECT().VolumeCloneCreate(gomock.Any(), gomock.Any(), gomock.Any(),
		gomock.Any(), gomock.Any()).Return(nil)
	mockAPI.EXPECT().VolumeWaitForStates(gomock.Any(), volConfig.InternalName, []string{"online"}, []string{"error"},
		maxFlexvolCloneWait).AnyTimes().Return("online", nil)
	mockAPI.EXPECT().VolumeSetComment(gomock.Any(), gomock.Any(), gomock.Any(), "", gomock.Any()).Return(nil)
	mockAPI.EXPECT().VolumeInfo(gomock.Any(), volConfig.InternalName).Return(&api.Volume{
		Name: volConfig.InternalName,
		Size: "1000",
		UUID: "clone-uuid",
	}, nil)
	mockAPI.EXPECT().VolumeSetAutosizePolicy(ctx, volConfig.InternalName, "clone-uuid", api.VolumeAutosizePolicy{
		Mode:                 api.VolumeAutosizeModeGrow,
		GrowThresholdPercent: threshold,
		MaximumSizeBytes:     1200,
	}).Return(nil)

	err := driver.CreateClone(ctx, &volConfig, &volConfig, pool1)

	assert.Empty(t, volConfig.CloneSourceVolume, "Clone source volume name is not empty")
	assert.NotEmpty(t, volConfig.CloneSourceSnapshotInternal, "Clone source snapshot internal name is empty")
	assert.Equal(t, api.VolumeAutosizeModeGrow, volConfig.OntapAutosizeMode)
	assert.Equal(t, strconv.Itoa(threshold), volConfig.OntapAutosizeGrowThresholdPercent)
	assert.Equal(t, "20%", volConfig.OntapAutosizeMaximumSize)

	assert.NoError(t, err, "Clone creation failed. Expected no error")
}

func TestOntapSanVolumeClone_WithoutAutosizeClearsInheritedRecord(t *testing.T) {
	ctx := context.Background()
	mockAPI, driver := newMockOntapSANDriver(t)
	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)

	pool1 := storage.NewStoragePool(nil, "pool1")
	pool1.SetInternalAttributes(map[string]string{SplitOnClone: "false"})
	pool1.Attributes()["labels"] = sa.NewLabelOffer(map[string]string{"type": "clone"})
	driver.Config.Labels = pool1.GetLabels(ctx, "")

	volConfig := getVolumeConfig()
	volConfig.OntapAutosizeMode = api.VolumeAutosizeModeGrow
	volConfig.OntapAutosizeGrowThresholdPercent = "80"
	volConfig.OntapAutosizeMaximumSize = "500Gi"

	mockAPI.EXPECT().VolumeInfo(gomock.Any(), volConfig.CloneSourceVolumeInternal).
		Return(&api.Volume{Name: "vol1"}, nil)
	mockAPI.EXPECT().VolumeExists(gomock.Any(), volConfig.InternalName).Return(false, nil)
	mockAPI.EXPECT().VolumeSnapshotCreate(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
	mockAPI.EXPECT().VolumeCloneCreate(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		Return(nil)
	mockAPI.EXPECT().VolumeWaitForStates(gomock.Any(), volConfig.InternalName, []string{"online"}, []string{"error"},
		maxFlexvolCloneWait).Return("online", nil)
	mockAPI.EXPECT().VolumeSetComment(gomock.Any(), gomock.Any(), gomock.Any(), "", gomock.Any()).Return(nil)

	err := driver.CreateClone(ctx, &volConfig, &volConfig, pool1)

	assert.NoError(t, err)
	assert.Empty(t, volConfig.OntapAutosizeMode)
	assert.Empty(t, volConfig.OntapAutosizeGrowThresholdPercent)
	assert.Empty(t, volConfig.OntapAutosizeMaximumSize)
}

func TestOntapSanVolumeClone_VolumeInfoFail(t *testing.T) {
	ctx := context.Background()

	mockAPI, driver := newMockOntapSANDriver(t)
	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)

	pool1 := storage.NewStoragePool(nil, "pool1")

	volConfig := &storage.VolumeConfig{
		Size:                      testDefaultVolumeSize,
		CloneSourceVolumeInternal: fmt.Sprintf("trident-pvc-%d", testRecoveryQueuePostfix),
	}

	tests := []struct {
		name          string
		mocks         func(mockAPI *mockapi.MockOntapAPI)
		wantErr       assert.ErrorAssertionFunc
		assertMessage string
	}{
		{
			name: "VolumeInfo_Fail",
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeInfo(gomock.Any(), volConfig.CloneSourceVolumeInternal).Return(nil,
					errors.New("volume check fail"))
			},
			wantErr:       assert.Error,
			assertMessage: "Get the volume info from the backend",
		},
		{
			name: "VolumeInfo_NotFound",
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeInfo(gomock.Any(), volConfig.CloneSourceVolumeInternal).Return(nil, nil)
			},
			wantErr:       assert.Error,
			assertMessage: "Get the volume info from the backend",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			test.mocks(mockAPI)

			err := driver.CreateClone(ctx, volConfig, volConfig, pool1)
			if !test.wantErr(t, err, test.assertMessage) {
				return
			}
		})
	}
}

func TestOntapSanVolumeClone_ValidationTest(t *testing.T) {
	ctx := context.Background()

	mockAPI, driver := newMockOntapSANDriver(t)

	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)
	pool1 := storage.NewStoragePool(nil, "pool1")

	type args struct {
		SplitOnClone      string
		QosPolicy         string
		AdaptiveQosPolicy string
	}

	tests := []struct {
		name          string
		arg           args
		mocks         func(mockAPI *mockapi.MockOntapAPI)
		wantErr       assert.ErrorAssertionFunc
		assertMessage string
	}{
		{
			name: "LunSetQosPolicyGroup_Success",
			arg: args{
				SplitOnClone: "False",
				QosPolicy:    "fake-qos-policy",
			},
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeExists(ctx, gomock.Any()).DoAndReturn(
					func(ctx context.Context, volumeName string) (bool, error) {
						return false, nil
					},
				).MaxTimes(1)
				mockAPI.EXPECT().VolumeSnapshotCreate(ctx, gomock.Any(), gomock.Any()).Return(nil)
				mockAPI.EXPECT().VolumeCloneCreate(ctx, gomock.Any(), gomock.Any(),
					gomock.Any(), gomock.Any()).Return(nil)
				mockAPI.EXPECT().VolumeWaitForStates(ctx, getVolumeConfig().InternalName, []string{"online"}, []string{"error"},
					maxFlexvolCloneWait).AnyTimes().Return("online", nil)
				mockAPI.EXPECT().VolumeSetComment(ctx, gomock.Any(), gomock.Any(), "", gomock.Any()).Return(nil)
				mockAPI.EXPECT().LunSetQosPolicyGroup(ctx, gomock.Any(), gomock.Any()).Return(nil)
			},
			wantErr:       assert.NoError,
			assertMessage: "Failed to update the Qos policy on LUN",
		},
		{
			name: "LunSetQosPolicyGroup_Fail",
			arg: args{
				SplitOnClone: "False",
				QosPolicy:    "fake-qos-policy",
			},
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeExists(ctx, gomock.Any()).DoAndReturn(
					func(ctx context.Context, volumeName string) (bool, error) {
						return false, nil
					},
				).MaxTimes(1)

				mockAPI.EXPECT().VolumeSnapshotCreate(ctx, gomock.Any(), gomock.Any()).Return(nil)
				mockAPI.EXPECT().VolumeCloneCreate(ctx, gomock.Any(), gomock.Any(),
					gomock.Any(), gomock.Any()).Return(nil)
				mockAPI.EXPECT().VolumeSetComment(ctx, gomock.Any(), gomock.Any(), "", gomock.Any()).Return(nil)
				mockAPI.EXPECT().LunSetQosPolicyGroup(ctx, gomock.Any(),
					gomock.Any()).Return(errors.New("update QOS policy on LUN failed"))
			},
			wantErr:       assert.Error,
			assertMessage: "Updated the Qos policy on LUN",
		},
		{
			name: "CloneFlexVolFail",
			arg: args{
				SplitOnClone: "False",
				QosPolicy:    "fake-qos-policy",
			},
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeExists(ctx, gomock.Any()).DoAndReturn(
					func(ctx context.Context, volumeName string) (bool, error) {
						return true, errors.New("failed to verify clone volume")
					},
				).MaxTimes(1)
			},
			wantErr:       assert.Error,
			assertMessage: "Validate the clone volume",
		},
		{
			name: "QosPolicy_fail",
			arg: args{
				SplitOnClone:      "False",
				QosPolicy:         "fake-qos-policy",
				AdaptiveQosPolicy: "fake-Adaptive-policy",
			},
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
			},
			wantErr:       assert.Error,
			assertMessage: "Updated the Qos policy on volume",
		},
		{
			name: "splitClone_fail",
			arg: args{
				SplitOnClone: "InvalidValue",
			},
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
			},
			wantErr:       assert.Error,
			assertMessage: "Updated the split clone value on volume",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			driver.Config.SplitOnClone = test.arg.SplitOnClone
			volConfig := getVolumeConfig()
			volConfig.QosPolicy = test.arg.QosPolicy
			volConfig.AdaptiveQosPolicy = test.arg.AdaptiveQosPolicy

			volume := api.Volume{}
			volume.Name = "vol1"
			mockAPI.EXPECT().VolumeInfo(ctx, volConfig.CloneSourceVolume).Return(&volume, nil)

			test.mocks(mockAPI)

			err := driver.CreateClone(ctx, &volConfig, &volConfig, pool1)
			if !test.wantErr(t, err, test.assertMessage) {
				return
			}
		})
	}
}

func TestOntapSanVolumeClone_LabelLengthExceeding(t *testing.T) {
	ctx := context.Background()

	mockAPI, driver := newMockOntapSANDriver(t)
	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)

	pool1 := storage.NewStoragePool(nil, "")
	pool1.SetInternalAttributes(map[string]string{
		"tieringPolicy": "none",
	})
	longLabel := "thisIsATestLabelWhoseLengthShouldExceed1023Characters_AddingSomeRandomCharacters_" +
		"V88bESTQlRIWRSS40sx9ND8P9yPf0LV8jPofiqtTp2iIXgotGh83zZ1HEeFlMGxZlIcOiPdoi07cJ" +
		"bQBuHvTRNX6pHRKUXaIrjEpygM4SpaqHYdZ8O1k2meeugg7eXu4dPhqetI3Sip3W4v9QuFkh1YBaI" +
		"9sHE9w5eRxpmTv0POpCB5xAqzmN6XCkxuXKc4yfNS9PRwcTSpvkA3PcKCF3TD1TJU3NYzcChsFQgm" +
		"bAsR32cbJRdsOwx6BkHNfRCji0xSnBFUFUu1sGHfYCmzzd3OmChADIP6RwRtpnqNzvt0CU6uumBnl" +
		"Lc5U7mBI1Ndmqhn0BBSh588thKOQcpD4bvnSBYU788tBeVxQtE8KkdUgKl8574eWldqWDiALwoiCS" +
		"Ae2GuZzwG4ACw2uHdIkjb6FEwapSKCEogr4yWFAVCYPp2pA37Mj88QWN82BEpyoTV6BRAOsubNPfT" +
		"N94X0qCcVaQp4L5bA4SPTQu0ag20a2k9LmVsocy5y11U3ewpzVGtENJmxyuyyAbxOFOkDxKLRMhgs" +
		"uJMhhplD894tkEcPoiFhdsYZbBZ4MOBF6KkuBF5aqMrQbOCFt2vvTN843nRhomVMpY01SNuUeb5mh" +
		"UN53wsqqHSGoYb1eUBDlTUDLFcCcNacxfsILqmthnrD1B5u85jRm1SfkFfuIDOgaaTM9UhxNQ1U6M" +
		"mBaRYBkuGtTScoVTXyF4lij2sj1WWrKb7qWlaUUjxHiaxgLovPWErldCXXkNFsHgc7UYLQLF4j6lO" +
		"I1QdTAyrtCcSxRwdkjBxj8mQy1HblHnaaBwP7Nax9FvIvxpeqyD6s3X1vfFNGAMuRsc9DKmPDfxjh" +
		"qGzRQawFEbbURWij9xleKsUr0yCjukyKsxuaOlwbXnoFh4V3wtidrwrNXieFD608EANwvCp7u2S8Q" +
		"px99T4O87AdQGa5cAX8Ccojd9tENOmQRmOAwVEuFtuogos96TFlq0YHyfESDTB2TWayIuGJvgTIpX" +
		"lthQFQfHVgPpUZdzZMjXry"
	driver.Config.SplitOnClone = "false"
	driver.Config.Labels = map[string]string{
		"cloud":   "anf",
		longLabel: "dev-test-cluster-1",
	}

	volConfig := getVolumeConfig()

	volume := api.Volume{Name: "vol1"}
	mockAPI.EXPECT().VolumeInfo(ctx, volConfig.CloneSourceVolume).Return(&volume, nil)

	err := driver.CreateClone(ctx, &volConfig, &volConfig, nil)

	assert.Error(t, err, "Clone of a volume is created.")
}

func TestOntapSanVolumeClone_NameTemplate(t *testing.T) {
	ctx := context.Background()
	mockAPI, driver := newMockOntapSANDriver(t)
	luks := "true"
	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)

	pool1 := storage.NewStoragePool(nil, "pool1")
	pool1.SetInternalAttributes(map[string]string{
		SpaceReserve:      "none",
		SnapshotPolicy:    "fake-snap-policy",
		SnapshotReserve:   "10",
		UnixPermissions:   "0755",
		SnapshotDir:       "true",
		ExportPolicy:      "fake-export-policy",
		SecurityStyle:     "mixed",
		Encryption:        "false",
		TieringPolicy:     "none",
		QosPolicy:         "fake-qos-policy",
		AdaptiveQosPolicy: "",
		LUKSEncryption:    luks,
		SplitOnClone:      "false",
	})
	driver.physicalPools = map[string]storage.Pool{"pool1": pool1}

	volume := api.Volume{
		Name:    "vol1",
		Comment: "iscsi volume",
	}

	tests := []struct {
		labelTestName string
		labelKey      string
		labelValue    string
		expectedLabel string
	}{
		{
			"label", "nameTemplate", "dev-test-cluster-1",
			"{\"provisioning\":{\"nameTemplate\":\"dev-test-cluster-1\"}}",
		},
		{
			"emptyLabelKey", "", "dev-test-cluster-1",
			"{\"provisioning\":{\"\":\"dev-test-cluster-1\"}}",
		},
		{
			"emptyLabelValue", "nameTemplate", "",
			"{\"provisioning\":{\"nameTemplate\":\"\"}}",
		},
		{
			"labelValueSpecialCharacter", "nameTemplate^%^^\\u0026\\u0026^%_________", "dev-test-cluster-1%^%",
			"{\"provisioning\":{\"nameTemplate^%^^\\\\u0026\\\\u0026^%_________\":\"dev-test-cluster-1%^%\"}}",
		},
	}

	for _, test := range tests {
		t.Run(test.labelTestName, func(t *testing.T) {
			driver.Config.Labels = map[string]string{
				test.labelKey: test.labelValue,
			}
			pool1.SetAttributes(map[string]sa.Offer{
				sa.Labels: sa.NewLabelOffer(driver.Config.Labels),
			})

			driver.physicalPools = map[string]storage.Pool{"pool1": pool1}

			volConfig := getVolumeConfig()

			mockAPI.EXPECT().VolumeInfo(ctx, volConfig.CloneSourceVolume).Return(&volume, nil)
			mockAPI.EXPECT().VolumeExists(ctx, gomock.Any()).DoAndReturn(
				func(ctx context.Context, volumeName string) (bool, error) {
					return false, nil
				},
			).MaxTimes(1)

			mockAPI.EXPECT().VolumeSnapshotCreate(ctx, gomock.Any(), gomock.Any()).Return(nil)
			mockAPI.EXPECT().VolumeCloneCreate(ctx, gomock.Any(), gomock.Any(),
				gomock.Any(), gomock.Any()).Return(nil)
			mockAPI.EXPECT().VolumeWaitForStates(ctx, volConfig.InternalName, []string{"online"}, []string{"error"},
				maxFlexvolCloneWait).AnyTimes().Return("online", nil)
			mockAPI.EXPECT().VolumeSetComment(ctx, gomock.Any(), gomock.Any(), "", gomock.Any()).Return(nil)

			err := driver.CreateClone(ctx, &volConfig, &volConfig, pool1)

			assert.NoError(t, err, "Clone creation failed. Expected no error")
		})
	}
}

func TestOntapSanVolumeClone_NameTemplateLabelLengthExceeding(t *testing.T) {
	ctx := context.Background()

	mockAPI, driver := newMockOntapSANDriver(t)
	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)

	pool1 := storage.NewStoragePool(nil, "")
	pool1.SetInternalAttributes(map[string]string{
		"tieringPolicy": "none",
	})
	longLabel := "thisIsATestLabelWhoseLengthShouldExceed1023Characters_AddingSomeRandomCharacters_" +
		"V88bESTQlRIWRSS40sx9ND8P9yPf0LV8jPofiqtTp2iIXgotGh83zZ1HEeFlMGxZlIcOiPdoi07cJ" +
		"bQBuHvTRNX6pHRKUXaIrjEpygM4SpaqHYdZ8O1k2meeugg7eXu4dPhqetI3Sip3W4v9QuFkh1YBaI" +
		"9sHE9w5eRxpmTv0POpCB5xAqzmN6XCkxuXKc4yfNS9PRwcTSpvkA3PcKCF3TD1TJU3NYzcChsFQgm" +
		"bAsR32cbJRdsOwx6BkHNfRCji0xSnBFUFUu1sGHfYCmzzd3OmChADIP6RwRtpnqNzvt0CU6uumBnl" +
		"Lc5U7mBI1Ndmqhn0BBSh588thKOQcpD4bvnSBYU788tBeVxQtE8KkdUgKl8574eWldqWDiALwoiCS" +
		"Ae2GuZzwG4ACw2uHdIkjb6FEwapSKCEogr4yWFAVCYPp2pA37Mj88QWN82BEpyoTV6BRAOsubNPfT" +
		"N94X0qCcVaQp4L5bA4SPTQu0ag20a2k9LmVsocy5y11U3ewpzVGtENJmxyuyyAbxOFOkDxKLRMhgs" +
		"uJMhhplD894tkEcPoiFhdsYZbBZ4MOBF6KkuBF5aqMrQbOCFt2vvTN843nRhomVMpY01SNuUeb5mh" +
		"UN53wsqqHSGoYb1eUBDlTUDLFcCcNacxfsILqmthnrD1B5u85jRm1SfkFfuIDOgaaTM9UhxNQ1U6M" +
		"mBaRYBkuGtTScoVTXyF4lij2sj1WWrKb7qWlaUUjxHiaxgLovPWErldCXXkNFsHgc7UYLQLF4j6lO" +
		"I1QdTAyrtCcSxRwdkjBxj8mQy1HblHnaaBwP7Nax9FvIvxpeqyD6s3X1vfFNGAMuRsc9DKmPDfxjh" +
		"qGzRQawFEbbURWij9xleKsUr0yCjukyKsxuaOlwbXnoFh4V3wtidrwrNXieFD608EANwvCp7u2S8Q" +
		"px99T4O87AdQGa5cAX8Ccojd9tENOmQRmOAwVEuFtuogos96TFlq0YHyfESDTB2TWayIuGJvgTIpX" +
		"lthQFQfHVgPpUZdzZMjXry"
	driver.Config.SplitOnClone = "false"
	driver.Config.Labels = map[string]string{
		"cloud":   "anf",
		longLabel: "dev-test-cluster-1",
	}

	pool1.InternalAttributes()[NameTemplate] = "{{.config.StorageDriverName}}_{{.labels.Cluster}}_{{.volume.Namespace}}_{{.volume." +
		"RequestName}}"
	pool1.SetAttributes(map[string]sa.Offer{
		sa.Labels: sa.NewLabelOffer(driver.Config.Labels),
	})

	driver.physicalPools = map[string]storage.Pool{"pool1": pool1}
	driver.Config.NameTemplate = "{{.config.StorageDriverName}}_{{.labels.Cluster}}_{{.volume.Namespace}}_{{.volume.RequestName}}"

	volConfig := getVolumeConfig()

	volume := api.Volume{Name: "vol1"}
	mockAPI.EXPECT().VolumeInfo(ctx, volConfig.CloneSourceVolume).Return(&volume, nil)

	err := driver.CreateClone(ctx, &volConfig, &volConfig, nil)

	assert.Error(t, err, "Clone of a volume is created.")

	// Storage pool is not unset

	pool1.SetName("pool1")
	volume = api.Volume{
		AccessType: "rw",
		Comment:    "{\"provisioning\":{\"cloud\":\"anf\",\"clusterName\":\"dev-test-cluster-1\"}}",
	}

	mockAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Return(&volume, nil)

	err = driver.CreateClone(ctx, &volConfig, &volConfig, pool1)

	assert.Error(t, err, "Clone of a volume is created.")
}

func TestOntapSanVolumeImport(t *testing.T) {
	ctx := context.Background()

	mockAPI, driver := newMockOntapSANDriver(t)
	threshold := 80
	driver.Config.OntapAutosizePolicy = &drivers.OntapAutosizeConfig{
		Mode:                 api.VolumeAutosizeModeGrow,
		GrowThresholdPercent: &threshold,
		MaximumSize:          "20%",
	}
	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)

	pool1 := storage.NewStoragePool(nil, "pool1")
	driver.Config.Labels = map[string]string{
		"cloud": "san",
		"label": "dev-test-cluster-1",
	}

	pool1.InternalAttributes()[NameTemplate] = "{{.config.StorageDriverName}}_{{.labels.Cluster}}_{{.volume.Namespace}}_{{.volume." +
		"RequestName}}"
	pool1.SetAttributes(map[string]sa.Offer{
		sa.Labels: sa.NewLabelOffer(driver.Config.Labels),
	})
	driver.physicalPools = map[string]storage.Pool{"pool1": pool1}

	originalVolumeName := "originalVolume"
	volConfig := getVolumeConfig()
	volConfig.ImportNotManaged = false

	volume := api.Volume{
		AccessType: "rw",
		Comment:    "{\"provisioning\":{\"cloud\":\"anf\",\"clusterName\":\"dev-test-cluster-1\"}}",
		Size:       "1000",
		UUID:       "import-uuid",
	}
	lun := api.Lun{
		Size:  testDefaultVolumeSize,
		Name:  "/vol/" + originalVolumeName + "/lun1",
		State: "online",
	}

	mockAPI.EXPECT().VolumeInfo(ctx, originalVolumeName).Return(&volume, nil)
	mockAPI.EXPECT().LunGetByName(ctx, "/vol/"+originalVolumeName+"/*").Return(&lun, nil)
	mockAPI.EXPECT().LunRename(ctx, "/vol/"+originalVolumeName+"/lun1",
		"/vol/"+originalVolumeName+"/lun0").Return(nil)
	mockAPI.EXPECT().VolumeRename(ctx, originalVolumeName, volConfig.InternalName).Return(nil)
	mockAPI.EXPECT().VolumeSetAutosizePolicy(ctx, volConfig.InternalName, "import-uuid", api.VolumeAutosizePolicy{
		Mode:                 api.VolumeAutosizeModeGrow,
		GrowThresholdPercent: threshold,
		MaximumSizeBytes:     1200,
	}).Return(nil)
	mockAPI.EXPECT().VolumeSetComment(ctx, volConfig.InternalName, originalVolumeName,
		"import-uuid",
		"{\"provisioning\":{\"cloud\":\"san\",\"label\":\"dev-test-cluster-1\"}}").Return(nil)
	mockAPI.EXPECT().LunListIgroupsMapped(ctx, "/vol/trident-pvc-1234/lun0").Return(nil, nil)

	err := driver.Import(ctx, &volConfig, originalVolumeName)

	assert.NoError(t, err, "Error in Volume import, expected no error")
	assert.Equal(t, "import-uuid", volConfig.BackendVolumeID)
	assert.Equal(t, api.VolumeAutosizeModeGrow, volConfig.OntapAutosizeMode)
}

func TestOntapSanVolumeImport_AutosizeResolveFailSkipsRename(t *testing.T) {
	ctx := context.Background()

	mockAPI, driver := newMockOntapSANDriver(t)
	threshold := 80
	driver.Config.OntapAutosizePolicy = &drivers.OntapAutosizeConfig{
		Mode:                 api.VolumeAutosizeModeGrow,
		GrowThresholdPercent: &threshold,
		MaximumSize:          "500",
	}
	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)

	originalVolumeName := "originalVolume"
	volConfig := getVolumeConfig()
	volConfig.ImportNotManaged = false

	volume := api.Volume{AccessType: "rw", Size: "1000", UUID: "import-uuid"}
	lun := api.Lun{
		Size:  testDefaultVolumeSize,
		Name:  "/vol/" + originalVolumeName + "/lun1",
		State: "online",
	}
	mockAPI.EXPECT().VolumeInfo(ctx, originalVolumeName).Return(&volume, nil)
	mockAPI.EXPECT().LunGetByName(ctx, "/vol/"+originalVolumeName+"/*").Return(&lun, nil)

	err := driver.Import(ctx, &volConfig, originalVolumeName)

	assert.ErrorContains(t, err, "below required FlexVol size")
}

func TestOntapSanVolumeImport_AutosizeUnparsableFlexvolSize(t *testing.T) {
	ctx := context.Background()

	mockAPI, driver := newMockOntapSANDriver(t)
	threshold := 80
	driver.Config.OntapAutosizePolicy = &drivers.OntapAutosizeConfig{
		Mode:                 api.VolumeAutosizeModeGrow,
		GrowThresholdPercent: &threshold,
		MaximumSize:          "20%",
	}

	originalVolumeName := "originalVolume"
	volConfig := getVolumeConfig()
	volConfig.ImportNotManaged = false

	volume := api.Volume{AccessType: "rw", Size: "abc", UUID: "import-uuid"}
	lun := api.Lun{
		Size:  testDefaultVolumeSize,
		Name:  "/vol/" + originalVolumeName + "/lun1",
		State: "online",
	}
	mockAPI.EXPECT().VolumeInfo(ctx, originalVolumeName).Return(&volume, nil)
	mockAPI.EXPECT().LunGetByName(ctx, "/vol/"+originalVolumeName+"/*").Return(&lun, nil)
	mockAPI.EXPECT().LunRename(gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
	mockAPI.EXPECT().VolumeRename(gomock.Any(), gomock.Any(), gomock.Any()).Times(0)

	err := driver.Import(ctx, &volConfig, originalVolumeName)

	assert.ErrorContains(t, err, "parse imported volume originalVolume size")
}

func TestOntapSanVolumeImport_AutosizeApplyFailure(t *testing.T) {
	ctx := context.Background()

	mockAPI, driver := newMockOntapSANDriver(t)
	threshold := 80
	driver.Config.OntapAutosizePolicy = &drivers.OntapAutosizeConfig{
		Mode:                 api.VolumeAutosizeModeGrow,
		GrowThresholdPercent: &threshold,
		MaximumSize:          "20%",
	}

	originalVolumeName := "originalVolume"
	volConfig := getVolumeConfig()
	volConfig.ImportNotManaged = false

	volume := api.Volume{AccessType: "rw", Size: "1000", UUID: "import-uuid"}
	lun := api.Lun{
		Size:  testDefaultVolumeSize,
		Name:  "/vol/" + originalVolumeName + "/lun1",
		State: "online",
	}
	mockAPI.EXPECT().VolumeInfo(ctx, originalVolumeName).Return(&volume, nil)
	mockAPI.EXPECT().LunGetByName(ctx, "/vol/"+originalVolumeName+"/*").Return(&lun, nil)
	// Import does not undo these renames when the autosize apply below fails, so a retry cannot find the volume.
	// When Import rolls back, expect the VolumeRename and LunRename back to the original names here.
	mockAPI.EXPECT().LunRename(ctx, "/vol/"+originalVolumeName+"/lun1",
		"/vol/"+originalVolumeName+"/lun0").Return(nil)
	mockAPI.EXPECT().VolumeRename(ctx, originalVolumeName, volConfig.InternalName).Return(nil)
	mockAPI.EXPECT().VolumeSetAutosizePolicy(ctx, volConfig.InternalName, "import-uuid", api.VolumeAutosizePolicy{
		Mode:                 api.VolumeAutosizeModeGrow,
		GrowThresholdPercent: threshold,
		MaximumSizeBytes:     1200,
	}).Return(errors.New("autosize modify failed"))
	mockAPI.EXPECT().VolumeSetComment(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Times(0)

	err := driver.Import(ctx, &volConfig, originalVolumeName)

	assert.EqualError(t, err, "apply ONTAP autosize to volume trident-pvc-1234: autosize modify failed")
	assert.Empty(t, volConfig.BackendVolumeID)
	assert.Empty(t, volConfig.OntapAutosizeMode)
}

func TestOntapSanVolumeImport_VolumeInfoFail(t *testing.T) {
	ctx := context.Background()

	mockAPI, driver := newMockOntapSANDriver(t)
	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)

	originalVolumeName := "vol1"
	volConfig := getVolumeConfig()
	volConfig.ImportNotManaged = false

	tests := []struct {
		name          string
		mocks         func(mockAPI *mockapi.MockOntapAPI)
		wantErr       assert.ErrorAssertionFunc
		assertMessage string
	}{
		{
			name: "VolumeInfo_Fail",
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeInfo(ctx, originalVolumeName).Return(nil,
					errors.New("volume check fail"))
			},
			wantErr:       assert.Error,
			assertMessage: "Volume is present in backend",
		},
		{
			name: "VolumeInfo_NotFound",
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeInfo(ctx, originalVolumeName).Return(nil, nil)
			},
			wantErr:       assert.Error,
			assertMessage: "Volume is present in backend",
		},
		{
			name: "LunInfo_Fail",
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				volume := api.Volume{
					Name:    originalVolumeName,
					Comment: "{\"provisioning\":{\"cloud\":\"anf\",\"clusterName\":\"dev-test-cluster-1\"}}",
				}

				mockAPI.EXPECT().VolumeInfo(ctx, originalVolumeName).Return(&volume, nil)
				mockAPI.EXPECT().LunGetByName(ctx, "/vol/"+originalVolumeName+"/*").Return(
					nil, errors.New("lun not found"))
			},
			wantErr:       assert.Error,
			assertMessage: "LUN is present in backend",
		},
		{
			name: "LunInfo_NotFound",
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				volume := api.Volume{
					Name:    originalVolumeName,
					Comment: "{\"provisioning\":{\"cloud\":\"anf\",\"clusterName\":\"dev-test-cluster-1\"}}",
				}

				mockAPI.EXPECT().VolumeInfo(ctx, originalVolumeName).Return(&volume, nil)
				mockAPI.EXPECT().LunGetByName(ctx, "/vol/"+originalVolumeName+"/*").Return(nil, nil)
			},
			wantErr:       assert.Error,
			assertMessage: "LUN is present in backend",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			test.mocks(mockAPI)

			err := driver.Import(ctx, &volConfig, originalVolumeName)

			if !test.wantErr(t, err, test.assertMessage) {
				return
			}
		})
	}
}

func TestOntapSanVolumeImport_RenameFail(t *testing.T) {
	ctx := context.Background()

	mockAPI, driver := newMockOntapSANDriver(t)
	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)

	originalVolumeName := "vol1"
	volConfig := getVolumeConfig()
	volConfig.ImportNotManaged = false

	volume := api.Volume{
		Comment: "{\"provisioning\":{\"cloud\":\"anf\",\"clusterName\":\"dev-test-cluster-1\"}}",
	}
	lun := api.Lun{
		Size:  testDefaultVolumeSize,
		Name:  "/vol/" + originalVolumeName + "/lun1",
		State: "online",
	}

	tests := []struct {
		name          string
		mocks         func(mockAPI *mockapi.MockOntapAPI)
		wantErr       assert.ErrorAssertionFunc
		assertMessage string
	}{
		{
			name: "LunRename",
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().LunRename(ctx, "/vol/"+originalVolumeName+"/lun1",
					"/vol/"+originalVolumeName+"/lun0").Return(errors.New("LUN rename failed"))
			},
			wantErr:       assert.Error,
			assertMessage: "Renamed the LUN",
		},
		{
			name: "VolumeRename",
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().LunRename(ctx, "/vol/"+originalVolumeName+"/lun1",
					"/vol/"+originalVolumeName+"/lun0").Return(nil)
				mockAPI.EXPECT().VolumeRename(ctx, originalVolumeName, volConfig.InternalName).Return(
					errors.New("volume rename failed"))
			},
			wantErr:       assert.Error,
			assertMessage: "Renamed the Volume",
		},
		{
			name: "LunOnline",
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				lun.State = "offline"
			},
			wantErr:       assert.Error,
			assertMessage: "LUN is online",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			mockAPI.EXPECT().VolumeInfo(ctx, originalVolumeName).Return(&volume, nil)
			mockAPI.EXPECT().LunGetByName(ctx, "/vol/"+originalVolumeName+"/*").Return(&lun, nil)

			test.mocks(mockAPI)

			err := driver.Import(ctx, &volConfig, originalVolumeName)

			if !test.wantErr(t, err, test.assertMessage) {
				return
			}
		})
	}
}

func TestOntapSanVolumeImport_VolumeUpdateFail(t *testing.T) {
	ctx := context.Background()

	mockAPI, driver := newMockOntapSANDriver(t)
	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)

	originalVolumeName := "vol1"
	volConfig := getVolumeConfig()
	volConfig.ImportNotManaged = false

	volume := api.Volume{
		UUID:    "import-uuid",
		Comment: "{\"provisioning\":{\"cloud\":\"anf\",\"clusterName\":\"dev-test-cluster-1\"}}",
	}
	lun := api.Lun{
		Size:  "1g",
		Name:  "/vol/" + originalVolumeName + "/lun1",
		State: "online",
	}

	tests := []struct {
		name          string
		mocks         func(mockAPI *mockapi.MockOntapAPI)
		wantErr       assert.ErrorAssertionFunc
		assertMessage string
	}{
		{
			name: "VolumeSetComment_Fail",
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().LunGetByName(ctx, "/vol/"+originalVolumeName+"/*").Return(&lun, nil)
				mockAPI.EXPECT().LunRename(ctx, "/vol/"+originalVolumeName+"/lun1",
					"/vol/"+originalVolumeName+"/lun0").Return(nil)
				mockAPI.EXPECT().VolumeRename(ctx, originalVolumeName, volConfig.InternalName).Return(nil)
				mockAPI.EXPECT().VolumeSetComment(ctx, volConfig.InternalName, originalVolumeName,
					"import-uuid",
					"").Return(errors.New("volume comment update failed"))
			},
			wantErr:       assert.Error,
			assertMessage: "comment updated on volume",
		},
		{
			name: "LunListIgroupsMapped_Fail",
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().LunGetByName(ctx, "/vol/"+originalVolumeName+"/*").Return(&lun, nil)
				mockAPI.EXPECT().LunRename(ctx, "/vol/"+originalVolumeName+"/lun1",
					"/vol/"+originalVolumeName+"/lun0").Return(nil)
				mockAPI.EXPECT().VolumeRename(ctx, originalVolumeName, volConfig.InternalName).Return(nil)
				mockAPI.EXPECT().VolumeSetComment(ctx, volConfig.InternalName, originalVolumeName,
					"import-uuid",
					"").Return(nil)
				mockAPI.EXPECT().LunListIgroupsMapped(ctx, "/vol/trident-pvc-1234/lun0").Return(
					nil, errors.New("LUN igroup mapping failed"))
			},
			wantErr:       assert.Error,
			assertMessage: "LUN is mapped to igroup",
		},
		{
			name: "AcessTypeReadOnly",
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				volume.AccessType = "ro"
			},
			wantErr:       assert.Error,
			assertMessage: "Volume access type is read/write",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			mockAPI.EXPECT().VolumeInfo(ctx, originalVolumeName).Return(&volume, nil)

			test.mocks(mockAPI)

			err := driver.Import(ctx, &volConfig, originalVolumeName)

			if !test.wantErr(t, err, test.assertMessage) {
				return
			}
		})
	}
}

func TestOntapSanVolumeImport_ImportNotManaged(t *testing.T) {
	ctx := context.Background()

	mockAPI, driver := newMockOntapSANDriver(t)
	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)

	originalVolumeName := "vol1"
	volConfig := getVolumeConfig()
	volConfig.ImportNotManaged = true
	threshold := 80
	driver.Config.OntapAutosizePolicy = &drivers.OntapAutosizeConfig{
		Mode:                 api.VolumeAutosizeModeGrow,
		GrowThresholdPercent: &threshold,
		MaximumSize:          "20%",
	}

	volume := api.Volume{
		Comment: "{\"provisioning\":{\"cloud\":\"anf\",\"clusterName\":\"dev-test-cluster-1\"}}",
	}
	lun := api.Lun{
		Size:  "1g",
		Name:  "/vol/" + originalVolumeName + "/lun0",
		State: "online",
	}

	mockAPI.EXPECT().VolumeInfo(ctx, originalVolumeName).Return(&volume, nil)
	mockAPI.EXPECT().LunGetByName(ctx, "/vol/"+originalVolumeName+"/*").Return(&lun, nil)

	err := driver.Import(ctx, &volConfig, originalVolumeName)

	assert.NoError(t, err, "Unmanaged volume import failed")
	assert.Empty(t, volConfig.OntapAutosizeMode, "unmanaged import should not persist autosize")
	assert.Empty(t, volConfig.BackendVolumeID, "unmanaged import should not persist a backend volume ID")
}

func TestOntapSanVolumeImport_NameTemplateLabel(t *testing.T) {
	ctx := context.Background()

	mockAPI, driver := newMockOntapSANDriver(t)
	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)

	pool1 := storage.NewStoragePool(nil, "pool1")

	pool1.InternalAttributes()[NameTemplate] = "{{.config.StorageDriverName}}_{{.labels.Cluster}}_{{.volume.Namespace}}_{{.volume." +
		"RequestName}}"

	originalVolumeName := "originalVolume"
	volConfig := getVolumeConfig()
	volConfig.ImportNotManaged = false

	volume := api.Volume{
		UUID:       "import-uuid",
		AccessType: "rw",
		Comment:    "{\"provisioning\":{\"cloud\":\"anf\",\"clusterName\":\"dev-test-cluster-1\"}}",
	}
	lun := api.Lun{
		Size:  "1g",
		Name:  "/vol/" + originalVolumeName + "/lun1",
		State: "online",
	}

	tests := []struct {
		labelTestName string
		labelKey      string
		labelValue    string
		expectedLabel string
	}{
		{
			"label", "nameTemplate", "dev-test-cluster-1",
			"{\"provisioning\":{\"nameTemplate\":\"dev-test-cluster-1\"}}",
		},
		{
			"emptyLabelKey", "", "dev-test-cluster-1",
			"{\"provisioning\":{\"\":\"dev-test-cluster-1\"}}",
		},
		{
			"emptyLabelValue", "nameTemplate", "",
			"{\"provisioning\":{\"nameTemplate\":\"\"}}",
		},
		{
			"labelValueSpecialCharacter", "nameTemplate^%^^\\u0026\\u0026^%_________", "dev-test-cluster-1%^%",
			"{\"provisioning\":{\"nameTemplate^%^^\\\\u0026\\\\u0026^%_________\":\"dev-test-cluster-1%^%\"}}",
		},
	}

	for i, test := range tests {
		t.Run(fmt.Sprintf("Unix Permissions: %d", i), func(t *testing.T) {
			driver.Config.Labels = map[string]string{
				test.labelKey: test.labelValue,
			}
			pool1.SetAttributes(map[string]sa.Offer{
				sa.Labels: sa.NewLabelOffer(driver.Config.Labels),
			})
			driver.physicalPools = map[string]storage.Pool{"pool1": pool1}

			mockAPI.EXPECT().VolumeInfo(ctx, originalVolumeName).Return(&volume, nil)
			mockAPI.EXPECT().LunGetByName(ctx, "/vol/"+originalVolumeName+"/*").Return(&lun, nil)
			mockAPI.EXPECT().LunRename(ctx, "/vol/"+originalVolumeName+"/lun1",
				"/vol/"+originalVolumeName+"/lun0").Return(nil)
			mockAPI.EXPECT().VolumeRename(ctx, originalVolumeName, volConfig.InternalName).Return(nil)
			mockAPI.EXPECT().VolumeSetComment(ctx, volConfig.InternalName, originalVolumeName,
				"import-uuid",
				test.expectedLabel).Return(nil)
			mockAPI.EXPECT().LunListIgroupsMapped(ctx, "/vol/trident-pvc-1234/lun0").Return(
				nil, nil)

			err := driver.Import(ctx, &volConfig, originalVolumeName)

			assert.NoError(t, err, "Volume import fail")
		})
	}
}

func TestOntapSanVolumeImport_NameTemplateLabelLengthExceeding(t *testing.T) {
	ctx := context.Background()

	mockAPI, driver := newMockOntapSANDriver(t)
	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)

	longLabel := "thisIsATestLabelWhoseLengthShouldExceed1023Characters_AddingSomeRandomCharacters_" +
		"V88bESTQlRIWRSS40sx9ND8P9yPf0LV8jPofiqtTp2iIXgotGh83zZ1HEeFlMGxZlIcOiPdoi07cJ" +
		"bQBuHvTRNX6pHRKUXaIrjEpygM4SpaqHYdZ8O1k2meeugg7eXu4dPhqetI3Sip3W4v9QuFkh1YBaI" +
		"9sHE9w5eRxpmTv0POpCB5xAqzmN6XCkxuXKc4yfNS9PRwcTSpvkA3PcKCF3TD1TJU3NYzcChsFQgm" +
		"bAsR32cbJRdsOwx6BkHNfRCji0xSnBFUFUu1sGHfYCmzzd3OmChADIP6RwRtpnqNzvt0CU6uumBnl" +
		"Lc5U7mBI1Ndmqhn0BBSh588thKOQcpD4bvnSBYU788tBeVxQtE8KkdUgKl8574eWldqWDiALwoiCS" +
		"Ae2GuZzwG4ACw2uHdIkjb6FEwapSKCEogr4yWFAVCYPp2pA37Mj88QWN82BEpyoTV6BRAOsubNPfT" +
		"N94X0qCcVaQp4L5bA4SPTQu0ag20a2k9LmVsocy5y11U3ewpzVGtENJmxyuyyAbxOFOkDxKLRMhgs" +
		"uJMhhplD894tkEcPoiFhdsYZbBZ4MOBF6KkuBF5aqMrQbOCFt2vvTN843nRhomVMpY01SNuUeb5mh" +
		"UN53wsqqHSGoYb1eUBDlTUDLFcCcNacxfsILqmthnrD1B5u85jRm1SfkFfuIDOgaaTM9UhxNQ1U6M" +
		"mBaRYBkuGtTScoVTXyF4lij2sj1WWrKb7qWlaUUjxHiaxgLovPWErldCXXkNFsHgc7UYLQLF4j6lO" +
		"I1QdTAyrtCcSxRwdkjBxj8mQy1HblHnaaBwP7Nax9FvIvxpeqyD6s3X1vfFNGAMuRsc9DKmPDfxjh" +
		"qGzRQawFEbbURWij9xleKsUr0yCjukyKsxuaOlwbXnoFh4V3wtidrwrNXieFD608EANwvCp7u2S8Q" +
		"px99T4O87AdQGa5cAX8Ccojd9tENOmQRmOAwVEuFtuogos96TFlq0YHyfESDTB2TWayIuGJvgTIpX" +
		"lthQFQfHVgPpUZdzZMjXry"

	pool1 := storage.NewStoragePool(nil, "pool1")
	driver.Config.Labels = map[string]string{
		"cloud":   "san",
		longLabel: "dev-test-cluster-1",
	}

	pool1.InternalAttributes()[NameTemplate] = "{{.config.StorageDriverName}}_{{.labels.Cluster}}_{{.volume.Namespace}}_{{.volume." +
		"RequestName}}"
	pool1.SetAttributes(map[string]sa.Offer{
		sa.Labels: sa.NewLabelOffer(driver.Config.Labels),
	})
	driver.physicalPools = map[string]storage.Pool{"pool1": pool1}

	originalVolumeName := "originalVolume"
	volConfig := getVolumeConfig()
	volConfig.ImportNotManaged = false

	volume := api.Volume{
		AccessType: "rw",
		Comment:    "{\"provisioning\":{\"cloud\":\"anf\",\"clusterName\":\"dev-test-cluster-1\"}}",
	}
	lun := api.Lun{
		Size:  "1g",
		Name:  "/vol/" + originalVolumeName + "/lun1",
		State: "online",
	}

	mockAPI.EXPECT().VolumeInfo(ctx, originalVolumeName).Return(&volume, nil)
	mockAPI.EXPECT().LunGetByName(ctx, "/vol/"+originalVolumeName+"/*").Return(&lun, nil)
	mockAPI.EXPECT().LunRename(ctx, "/vol/"+originalVolumeName+"/lun1",
		"/vol/"+originalVolumeName+"/lun0").Return(nil)
	mockAPI.EXPECT().VolumeRename(ctx, originalVolumeName, volConfig.InternalName).Return(nil)

	err := driver.Import(ctx, &volConfig, originalVolumeName)

	assert.Error(t, err, "Volume imported, expected an error")
}

func TestOntapSanVolumeImport_NoRename(t *testing.T) {
	ctx := context.Background()

	mockAPI, driver := newMockOntapSANDriver(t)
	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")

	pool1 := storage.NewStoragePool(nil, "pool1")
	driver.Config.Labels = map[string]string{
		"cloud": "san",
		"label": "dev-test-cluster-1",
	}

	pool1.InternalAttributes()[NameTemplate] = "{{.config.StorageDriverName}}_{{.labels.Cluster}}_{{.volume.Namespace}}_{{.volume." +
		"RequestName}}"
	pool1.SetAttributes(map[string]sa.Offer{
		sa.Labels: sa.NewLabelOffer(driver.Config.Labels),
	})
	driver.physicalPools = map[string]storage.Pool{"pool1": pool1}

	originalVolumeName := "originalVolume"
	volConfig := getVolumeConfig()
	volConfig.ImportNotManaged = false
	volConfig.ImportNoRename = true             // Enable --no-rename flag
	volConfig.InternalName = originalVolumeName // With --no-rename, InternalName should be the original name

	volume := api.Volume{
		UUID:       "import-uuid",
		AccessType: "rw",
		Comment:    "{\"provisioning\":{\"cloud\":\"anf\",\"clusterName\":\"dev-test-cluster-1\"}}",
	}
	lun := api.Lun{
		Size:  testDefaultVolumeSize,
		Name:  "/vol/" + originalVolumeName + "/lun1",
		State: "online",
	}

	mockAPI.EXPECT().VolumeInfo(ctx, originalVolumeName).Return(&volume, nil)
	mockAPI.EXPECT().LunGetByName(ctx, "/vol/"+originalVolumeName+"/*").Return(&lun, nil)
	// With --no-rename, VolumeRename and LunRename should NOT be called
	// Only label updates should happen
	mockAPI.EXPECT().VolumeSetComment(ctx, originalVolumeName, originalVolumeName,
		"import-uuid",
		"{\"provisioning\":{\"cloud\":\"san\",\"label\":\"dev-test-cluster-1\"}}").Return(nil)
	mockAPI.EXPECT().LunListIgroupsMapped(ctx, "/vol/"+originalVolumeName+"/lun0").Return(nil, nil)

	err := driver.Import(ctx, &volConfig, originalVolumeName)

	assert.NoError(t, err, "Error in Volume import with --no-rename, expected no error")
	assert.Equal(t, originalVolumeName, volConfig.InternalName, "Expected volume internal name to remain as original name with --no-rename")
}

func TestOntapSanVolumeRename(t *testing.T) {
	ctx := context.Background()

	mockAPI, driver := newMockOntapSANDriver(t)
	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)

	originalVolumeName := "vol1"
	newVolumeName := "vol2"

	mockAPI.EXPECT().VolumeRename(ctx, originalVolumeName, newVolumeName).Return(nil)

	err := driver.Rename(ctx, originalVolumeName, newVolumeName)

	assert.NoError(t, err, "Volume rename failed")
}

func TestOntapSanVolumeRename_fail(t *testing.T) {
	ctx := context.Background()

	mockAPI, driver := newMockOntapSANDriver(t)
	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)

	originalVolumeName := "vol1"
	newVolumeName := "vol2"

	mockAPI.EXPECT().VolumeRename(ctx, originalVolumeName, newVolumeName).Return(
		errors.New("failed to rename volume"))

	err := driver.Rename(ctx, originalVolumeName, newVolumeName)

	assert.Error(t, err, "Renamed the volume, expected to fail")
}

func TestOntapSanVolumeDestroy_FSx(t *testing.T) {
	type parameters struct {
		configureOntapAPI func(api *mockapi.MockOntapAPI)
		ConfigureAwsAPI   func(api *mockapi.MockAWSAPI)
		volumeConfig      storage.VolumeConfig
		assertError       assert.ErrorAssertionFunc
	}

	const recoveryQueueNamePostfix = 1234

	mockAPI, mockAWSAPI, driver := newMockAWSOntapSANDriver(t)
	volConfig := getVolumeConfig()

	skipRecoveryQueueVolumeConfig := getVolumeConfig()
	skipRecoveryQueueVolumeConfig.SkipRecoveryQueue = "true"

	tests := map[string]parameters{
		"FSx volume in available state": {
			ConfigureAwsAPI: func(api *mockapi.MockAWSAPI) {
				vol := awsapi.Volume{
					State: awsapi.StateAvailable,
				}
				api.EXPECT().VolumeExists(gomock.Any(), &volConfig).Return(true, &vol, nil)
				api.EXPECT().WaitForVolumeStates(
					gomock.Any(), &vol, []string{awsapi.StateDeleted}, []string{awsapi.StateFailed}, awsapi.RetryDeleteTimeout).
					Return("", nil)
				api.EXPECT().DeleteVolume(gomock.Any(), &vol).Return(nil)
			},
			volumeConfig: volConfig,
			assertError:  assert.NoError,
		},
		"FSx volume in deleting state": {
			ConfigureAwsAPI: func(api *mockapi.MockAWSAPI) {
				vol := awsapi.Volume{
					State: awsapi.StateDeleting,
				}
				api.EXPECT().VolumeExists(gomock.Any(), &volConfig).Return(true, &vol, nil)
				api.EXPECT().WaitForVolumeStates(
					gomock.Any(), &vol, []string{awsapi.StateDeleted}, []string{awsapi.StateFailed}, awsapi.RetryDeleteTimeout).Return("", nil)
			},
			volumeConfig: volConfig,
			assertError:  assert.NoError,
		},
		"SkipRecoveryQueue FSx Fexvol volume: error purging the recovery queue": {
			configureOntapAPI: func(a *mockapi.MockOntapAPI) {
				recoveryQueueVolumeName := fmt.Sprintf("%s_%d", skipRecoveryQueueVolumeConfig.InternalName,
					recoveryQueueNamePostfix)
				a.EXPECT().VolumeRecoveryQueueGetName(gomock.Any(), skipRecoveryQueueVolumeConfig.InternalName).Return(recoveryQueueVolumeName, nil)
				a.EXPECT().VolumeRecoveryQueuePurge(gomock.Any(), recoveryQueueVolumeName).Return(assert.AnError)
			},
			ConfigureAwsAPI: func(api *mockapi.MockAWSAPI) {
				vol := awsapi.Volume{
					State: awsapi.StateAvailable,
				}
				api.EXPECT().VolumeExists(gomock.Any(), &skipRecoveryQueueVolumeConfig).Return(true, &vol, nil)
				api.EXPECT().WaitForVolumeStates(
					gomock.Any(), &vol, []string{awsapi.StateDeleted}, []string{awsapi.StateFailed}, awsapi.RetryDeleteTimeout).
					Return("", nil)
				api.EXPECT().DeleteVolume(gomock.Any(), &vol).Return(nil)
			},
			volumeConfig: skipRecoveryQueueVolumeConfig,
			assertError:  assert.NoError,
		},
		"SkipRecoveryQueue FSx Fexvol volume: happy path": {
			configureOntapAPI: func(a *mockapi.MockOntapAPI) {
				recoveryQueueVolumeName := fmt.Sprintf("%s_%d", skipRecoveryQueueVolumeConfig.InternalName,
					recoveryQueueNamePostfix)
				a.EXPECT().VolumeRecoveryQueueGetName(gomock.Any(), skipRecoveryQueueVolumeConfig.InternalName).Return(recoveryQueueVolumeName, nil)
				a.EXPECT().VolumeRecoveryQueuePurge(gomock.Any(), recoveryQueueVolumeName).Return(nil)
			},
			ConfigureAwsAPI: func(api *mockapi.MockAWSAPI) {
				vol := awsapi.Volume{
					State: awsapi.StateAvailable,
				}
				api.EXPECT().VolumeExists(gomock.Any(), &skipRecoveryQueueVolumeConfig).Return(true, &vol, nil)
				api.EXPECT().WaitForVolumeStates(
					gomock.Any(), &vol, []string{awsapi.StateDeleted}, []string{awsapi.StateFailed}, awsapi.RetryDeleteTimeout).
					Return("", nil)
				api.EXPECT().DeleteVolume(gomock.Any(), &vol).Return(nil)
			},
			volumeConfig: skipRecoveryQueueVolumeConfig,
			assertError:  assert.NoError,
		},
		"SkipRecoveryQueue FSx Fexvol volume: error getting recovery queue volumeName": {
			configureOntapAPI: func(a *mockapi.MockOntapAPI) {
				a.EXPECT().VolumeRecoveryQueueGetName(gomock.Any(), skipRecoveryQueueVolumeConfig.InternalName).
					Return("", assert.AnError)
			},
			ConfigureAwsAPI: func(api *mockapi.MockAWSAPI) {
				vol := awsapi.Volume{
					State: awsapi.StateAvailable,
				}
				api.EXPECT().VolumeExists(gomock.Any(), &skipRecoveryQueueVolumeConfig).Return(true, &vol, nil)
				api.EXPECT().WaitForVolumeStates(
					gomock.Any(), &vol, []string{awsapi.StateDeleted}, []string{awsapi.StateFailed}, awsapi.RetryDeleteTimeout).Return("", nil)
				api.EXPECT().DeleteVolume(gomock.Any(), &vol).Return(nil)
			},
			volumeConfig: skipRecoveryQueueVolumeConfig,
			assertError:  assert.NoError,
		},
	}

	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			if params.configureOntapAPI != nil {
				params.configureOntapAPI(mockAPI)
			}
			if params.ConfigureAwsAPI != nil {
				params.ConfigureAwsAPI(mockAWSAPI)
			}

			err := driver.Destroy(ctx, &params.volumeConfig)
			if params.assertError != nil {
				params.assertError(t, err)
			}
		})
	}
}

func TestOntapSanVolumeDestroy(t *testing.T) {
	type parameters struct {
		configureOntapAPI func(mockAPI *mockapi.MockOntapAPI)
		volumeConfig      storage.VolumeConfig
	}

	const svmName = "SVM1"
	const nodeName = "node1"
	const iscsiInterface = "iscsi_if"
	const cloneSourceSnapshotInternal = "20240717T102157Z"

	volConfig := getVolumeConfig()
	volConfig.ImportNotManaged = false

	volConfigWithInternalSnapshot := getVolumeConfig()
	volConfigWithInternalSnapshot.ImportNotManaged = false
	volConfigWithInternalSnapshot.CloneSourceSnapshotInternal = cloneSourceSnapshotInternal

	volConfigSkipRecoveryQueue := getVolumeConfig()
	volConfig.ImportNotManaged = false
	volConfigSkipRecoveryQueue.SkipRecoveryQueue = "true"

	tests := map[string]parameters{
		"happy path": {
			configureOntapAPI: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().SVMName().AnyTimes().Return(svmName)
				mockAPI.EXPECT().VolumeExists(gomock.Any(), volConfig.InternalName).Return(true, nil)
				mockAPI.EXPECT().IscsiNodeGetNameRequest(gomock.Any()).Times(1).Return(nodeName, nil)
				mockAPI.EXPECT().IscsiInterfaceGet(gomock.Any(), gomock.Any()).Return([]string{iscsiInterface}, nil).Times(1)
				mockAPI.EXPECT().LunMapInfo(gomock.Any(), gomock.Any(), gomock.Any()).Return(0, nil)
				mockAPI.EXPECT().SnapmirrorDeleteViaDestination(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
				mockAPI.EXPECT().SnapmirrorRelease(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
				mockAPI.EXPECT().SVMName().AnyTimes().Return(svmName)
				mockAPI.EXPECT().VolumeDestroy(gomock.Any(), gomock.Any(), gomock.Any(), false).Return(nil)
			},
			volumeConfig: volConfig,
		},
		"source volume with internal snapshot": {
			configureOntapAPI: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().SVMName().AnyTimes().Return(svmName)
				mockAPI.EXPECT().VolumeExists(gomock.Any(), volConfig.InternalName).Return(true, nil)
				mockAPI.EXPECT().IscsiNodeGetNameRequest(gomock.Any()).Times(1).Return(nodeName, nil)
				mockAPI.EXPECT().IscsiInterfaceGet(gomock.Any(), gomock.Any()).Return([]string{iscsiInterface}, nil).Times(1)
				mockAPI.EXPECT().LunMapInfo(gomock.Any(), gomock.Any(), gomock.Any()).Return(0, nil)
				mockAPI.EXPECT().SnapmirrorDeleteViaDestination(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
				mockAPI.EXPECT().SnapmirrorRelease(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
				mockAPI.EXPECT().SVMName().AnyTimes().Return(svmName)
				mockAPI.EXPECT().VolumeDestroy(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
				mockAPI.EXPECT().VolumeSnapshotDelete(gomock.Any(), cloneSourceSnapshotInternal, "").Return(nil).Times(1)
			},
			volumeConfig: volConfigWithInternalSnapshot,
		},
		"SkipRecoveryQueue volume": {
			configureOntapAPI: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().SVMName().AnyTimes().Return(svmName)
				mockAPI.EXPECT().VolumeExists(gomock.Any(), volConfig.InternalName).Return(true, nil)
				mockAPI.EXPECT().IscsiNodeGetNameRequest(gomock.Any()).Times(1).Return(nodeName, nil)
				mockAPI.EXPECT().IscsiInterfaceGet(gomock.Any(), gomock.Any()).Return([]string{iscsiInterface}, nil).Times(1)
				mockAPI.EXPECT().LunMapInfo(gomock.Any(), gomock.Any(), gomock.Any()).Return(0, nil)
				mockAPI.EXPECT().SnapmirrorDeleteViaDestination(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
				mockAPI.EXPECT().SnapmirrorRelease(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
				mockAPI.EXPECT().SVMName().AnyTimes().Return(svmName)
				mockAPI.EXPECT().VolumeDestroy(gomock.Any(), gomock.Any(), gomock.Any(), true).Return(nil)
			},
			volumeConfig: volConfigSkipRecoveryQueue,
		},
	}

	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			mockAPI, driver := newMockOntapSANDriver(t)

			if params.configureOntapAPI != nil {
				params.configureOntapAPI(mockAPI)
			}

			driver.Config.DriverContext = tridentconfig.ContextDocker
			driver.Config.SANType = sa.ISCSI

			err := driver.Destroy(ctx, &params.volumeConfig)
			assert.NoError(t, err, "Volume destroy failed")
		})
	}
}

func TestOntapSanVolumeDestroy_fail(t *testing.T) {
	type parameters struct {
		configureOntapAPI func(mockAPI *mockapi.MockOntapAPI)
		volConfig         storage.VolumeConfig
		expectedError     error
	}

	const svmName = "SVM1"
	const nodeName = "node1"
	const iscsiInterface = "iscsi_if"
	const cloneSourceSnapshotInternal = "20240717T102157Z"

	volConfig := getVolumeConfig()
	volConfig.ImportNotManaged = true

	volConfigWithInternalSnapshot := getVolumeConfig()
	volConfigWithInternalSnapshot.ImportNotManaged = true
	volConfigWithInternalSnapshot.CloneSourceSnapshotInternal = cloneSourceSnapshotInternal

	tests := map[string]parameters{
		"GetISCSITargetInfo_fail": {
			configureOntapAPI: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().IscsiInterfaceGet(gomock.Any(), gomock.Any()).Return([]string{iscsiInterface},
					errors.New("failed to get target iscsi info")).Times(1)
			},
			volConfig:     volConfig,
			expectedError: errors.New("could not get SVM iSCSI node name: failed to get target iscsi info"),
		},
		"GetISCSITargetInfo_fail: source volume has an internal snapshot": {
			configureOntapAPI: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().IscsiInterfaceGet(gomock.Any(), gomock.Any()).Return([]string{iscsiInterface},
					errors.New("failed to get target iscsi info")).Times(1)
			},
			volConfig:     volConfigWithInternalSnapshot,
			expectedError: errors.New("could not get SVM iSCSI node name: failed to get target iscsi info"),
		},
		"LunMapInfo_fail": {
			configureOntapAPI: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().IscsiInterfaceGet(gomock.Any(), gomock.Any()).Return([]string{iscsiInterface}, nil).Times(1)
				mockAPI.EXPECT().LunMapInfo(gomock.Any(), gomock.Any(), gomock.Any()).Return(0,
					errors.New("LUN map to iscsi device failed"))
			},
			volConfig: volConfig,
			expectedError: fmt.Errorf(
				"error reading LUN maps for volume %v: LUN map to iscsi device failed", volConfig.InternalName,
			),
		},
		"LunMapInfo_fail: source volume has an internal snapshot": {
			configureOntapAPI: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().IscsiInterfaceGet(gomock.Any(), gomock.Any()).Return([]string{iscsiInterface}, nil).Times(1)
				mockAPI.EXPECT().LunMapInfo(gomock.Any(), gomock.Any(), gomock.Any()).Return(0,
					errors.New("LUN map to iscsi device failed"))
			},
			volConfig: volConfigWithInternalSnapshot,
			expectedError: fmt.Errorf(
				"error reading LUN maps for volume %v: LUN map to iscsi device failed", volConfig.InternalName,
			),
		},
		"SnapmirrorDeleteViaDestination_fail": {
			configureOntapAPI: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().IscsiInterfaceGet(gomock.Any(), gomock.Any()).Return([]string{iscsiInterface}, nil).Times(1)
				mockAPI.EXPECT().VolumeExists(gomock.Any(), volConfig.InternalName).Return(true, nil)
				mockAPI.EXPECT().LunMapInfo(gomock.Any(), gomock.Any(), gomock.Any()).Return(0, nil)
				mockAPI.EXPECT().SnapmirrorDeleteViaDestination(gomock.Any(), gomock.Any(), gomock.Any()).Return(
					errors.New("snapmirror delete failed"))
			},
			volConfig:     volConfig,
			expectedError: errors.New("snapmirror delete failed"),
		},
		"SnapmirrorDeleteViaDestination_fail: source volume has an internal snapshot": {
			configureOntapAPI: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().IscsiInterfaceGet(gomock.Any(), gomock.Any()).Return([]string{iscsiInterface}, nil).Times(1)
				mockAPI.EXPECT().VolumeExists(gomock.Any(), volConfig.InternalName).Return(true, nil)
				mockAPI.EXPECT().LunMapInfo(gomock.Any(), gomock.Any(), gomock.Any()).Return(0, nil)
				mockAPI.EXPECT().SnapmirrorDeleteViaDestination(gomock.Any(), gomock.Any(), gomock.Any()).Return(
					errors.New("snapmirror delete failed"))
			},
			volConfig:     volConfigWithInternalSnapshot,
			expectedError: errors.New("snapmirror delete failed"),
		},
		"VolumeDestroy_fail": {
			configureOntapAPI: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().IscsiInterfaceGet(gomock.Any(), gomock.Any()).Return([]string{iscsiInterface}, nil).Times(1)
				mockAPI.EXPECT().VolumeExists(gomock.Any(), volConfig.InternalName).Return(true, nil)
				mockAPI.EXPECT().LunMapInfo(gomock.Any(), gomock.Any(), gomock.Any()).Return(0, nil)
				mockAPI.EXPECT().SnapmirrorDeleteViaDestination(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
				mockAPI.EXPECT().SnapmirrorRelease(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
				mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
				mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)
				mockAPI.EXPECT().VolumeDestroy(gomock.Any(), gomock.Any(),
					gomock.Any(), gomock.Any()).Return(errors.New("volume destroy failed"))
			},
			volConfig:     volConfig,
			expectedError: fmt.Errorf("error destroying volume %v: volume destroy failed", volConfig.InternalName),
		},
		"VolumeDestroy_fail: source volume has an internal snapshot": {
			configureOntapAPI: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().IscsiInterfaceGet(gomock.Any(), gomock.Any()).Return([]string{iscsiInterface}, nil).Times(1)
				mockAPI.EXPECT().VolumeExists(gomock.Any(), volConfig.InternalName).Return(true, nil)
				mockAPI.EXPECT().LunMapInfo(gomock.Any(), gomock.Any(), gomock.Any()).Return(0, nil)
				mockAPI.EXPECT().SnapmirrorDeleteViaDestination(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
				mockAPI.EXPECT().SnapmirrorRelease(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
				mockAPI.EXPECT().SVMName().AnyTimes().Return(svmName)
				mockAPI.EXPECT().VolumeDestroy(gomock.Any(), gomock.Any(),
					gomock.Any(), gomock.Any()).Return(errors.New("volume destroy failed"))
			},
			volConfig:     volConfigWithInternalSnapshot,
			expectedError: fmt.Errorf("error destroying volume %v: volume destroy failed", volConfig.InternalName),
		},
		"internal volume cleanup failure: internal snapshot not found": {
			configureOntapAPI: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().IscsiInterfaceGet(gomock.Any(), gomock.Any()).Return([]string{iscsiInterface}, nil).Times(1)
				mockAPI.EXPECT().VolumeExists(gomock.Any(), volConfig.InternalName).Return(true, nil)
				mockAPI.EXPECT().LunMapInfo(gomock.Any(), gomock.Any(), gomock.Any()).Return(0, nil)
				mockAPI.EXPECT().SnapmirrorDeleteViaDestination(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
				mockAPI.EXPECT().SnapmirrorRelease(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
				mockAPI.EXPECT().VolumeDestroy(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
				mockAPI.EXPECT().VolumeSnapshotDelete(gomock.Any(), cloneSourceSnapshotInternal, "").Return(api.NotFoundError("snapshot not found")).Times(1)
			},
			volConfig:     volConfigWithInternalSnapshot,
			expectedError: nil,
		},
		"internal volume cleanup failure: internal snapshot deletion error": {
			configureOntapAPI: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().IscsiInterfaceGet(gomock.Any(), gomock.Any()).Return([]string{iscsiInterface}, nil).Times(1)
				mockAPI.EXPECT().VolumeExists(gomock.Any(), volConfig.InternalName).Return(true, nil)
				mockAPI.EXPECT().LunMapInfo(gomock.Any(), gomock.Any(), gomock.Any()).Return(0, nil)
				mockAPI.EXPECT().SnapmirrorDeleteViaDestination(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
				mockAPI.EXPECT().SnapmirrorRelease(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
				mockAPI.EXPECT().VolumeDestroy(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
				mockAPI.EXPECT().VolumeSnapshotDelete(gomock.Any(), cloneSourceSnapshotInternal, "").Return(errors.New("snapshot not found")).Times(1)
			},
			volConfig:     volConfigWithInternalSnapshot,
			expectedError: nil,
		},
	}

	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()

			mockAPI, driver := newMockOntapSANDriver(t)
			mockAPI.EXPECT().SVMName().AnyTimes().Return(svmName)
			mockAPI.EXPECT().IscsiNodeGetNameRequest(gomock.Any()).Times(1).Return(nodeName, nil)

			driver.Config.DriverContext = tridentconfig.ContextDocker
			driver.Config.SANType = sa.ISCSI

			if params.configureOntapAPI != nil {
				params.configureOntapAPI(mockAPI)
			}

			err := driver.Destroy(ctx, &params.volConfig)
			assert.Equal(t, params.expectedError, err)
		})
	}
}

func TestOntapSanVolumeDestroy_VolumeExistsFail(t *testing.T) {
	const svmName = "SVM1"

	mockAPI, driver := newMockOntapSANDriver(t)
	mockAPI.EXPECT().SVMName().AnyTimes().Return(svmName)

	driver.Config.DriverContext = tridentconfig.ContextDocker

	volConfig := getVolumeConfig()

	tests := []struct {
		name          string
		mocks         func(mockAPI *mockapi.MockOntapAPI)
		wantErr       assert.ErrorAssertionFunc
		assertMessage string
	}{
		{
			name: "VolumeExists_Fail",
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeExists(gomock.Any(), volConfig.InternalName).Return(false,
					errors.New("volume check fail"))
			},
			wantErr:       assert.Error,
			assertMessage: "Volume is present in backend",
		},
		{
			name: "VolumeExists_NotFound",
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeExists(gomock.Any(), volConfig.InternalName).Return(false, nil)
			},
			wantErr:       assert.NoError,
			assertMessage: "Volume is present in backend",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			test.mocks(mockAPI)
			err := driver.Destroy(ctx, &volConfig)
			if !test.wantErr(t, err, test.assertMessage) {
				return
			}
		})
	}
}

func TestOntapSanVolumeSnapshot(t *testing.T) {
	ctx := context.Background()

	mockAPI, driver := newMockOntapSANDriver(t)
	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)

	snapshotConfig := &storage.SnapshotConfig{
		Name:               "snap_vol1",
		InternalName:       "trident-pvc-1234_snap",
		VolumeName:         "vol1",
		VolumeInternalName: "trident-pvc-1234",
	}

	mockAPI.EXPECT().VolumeExists(ctx, gomock.Any()).DoAndReturn(
		func(ctx context.Context, volumeName string) (bool, error) {
			return true, nil
		},
	).MaxTimes(1)

	mockAPI.EXPECT().LunSize(ctx, gomock.Any()).Return(testLunSizeBytes, nil)
	mockAPI.EXPECT().VolumeSnapshotCreate(ctx, snapshotConfig.InternalName,
		snapshotConfig.VolumeInternalName).Return(nil)
	mockAPI.EXPECT().VolumeSnapshotInfo(ctx,
		snapshotConfig.InternalName, snapshotConfig.VolumeInternalName).Return(
		api.Snapshot{
			CreateTime: "",
			Name:       snapshotConfig.InternalName,
		},
		nil)

	snap, err := driver.CreateSnapshot(ctx, snapshotConfig, new(getVolumeConfig()))

	assert.Equal(t, snap.Config.InternalName, snapshotConfig.InternalName)
	assert.Equal(t, snap.Config.VolumeInternalName, snapshotConfig.VolumeInternalName)
	assert.Equal(t, snap.SizeBytes, int64(1073741824))
	assert.Equal(t, snap.State, storage.SnapshotStateOnline)
	assert.NoError(t, err, "Snapshot creation failed")
}

func TestOntapSanVolumeSnapshot_SnapshotNotFound(t *testing.T) {
	ctx := context.Background()

	mockAPI, driver := newMockOntapSANDriver(t)
	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)

	snapshotConfig := &storage.SnapshotConfig{
		Name:               "snap_vol1",
		InternalName:       "trident-pvc-1234_snap",
		VolumeName:         "vol1",
		VolumeInternalName: "trident-pvc-1234",
	}

	mockAPI.EXPECT().VolumeExists(ctx, gomock.Any()).DoAndReturn(
		func(ctx context.Context, volumeName string) (bool, error) {
			return true, nil
		},
	).MaxTimes(1)

	mockAPI.EXPECT().LunSize(ctx, gomock.Any()).Return(1073741824, nil)
	mockAPI.EXPECT().VolumeSnapshotCreate(ctx, snapshotConfig.InternalName,
		snapshotConfig.VolumeInternalName).Return(nil)
	mockAPI.EXPECT().VolumeSnapshotInfo(ctx,
		snapshotConfig.InternalName, snapshotConfig.VolumeInternalName).Return(
		api.Snapshot{
			CreateTime: "",
			Name:       snapshotConfig.InternalName,
		},
		errors.NotFoundError("snapshot %v not found for volume %v", snapshotConfig.InternalName,
			snapshotConfig.VolumeInternalName))

	_, err := driver.CreateSnapshot(ctx, snapshotConfig, new(getVolumeConfig()))

	assert.Error(t, err, "Snapshot created")
}

func TestOntapSanVolumeSnapshotRestore(t *testing.T) {
	ctx := context.Background()

	mockAPI, driver := newMockOntapSANDriver(t)
	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)

	snapshotConfig := &storage.SnapshotConfig{
		Name:               "snap_vol1",
		InternalName:       "trident-pvc-1234_snap",
		VolumeName:         "vol1",
		VolumeInternalName: "trident-pvc-1234",
	}

	mockAPI.EXPECT().SnapshotRestoreVolume(ctx, snapshotConfig.InternalName,
		snapshotConfig.VolumeInternalName).Return(nil)

	err := driver.RestoreSnapshot(ctx, snapshotConfig, new(getVolumeConfig()))

	assert.NoError(t, err, "Snapshot restore failed")
}

func TestOntapSanVolumeSnapshotDelete(t *testing.T) {
	ctx := context.Background()

	mockAPI, driver := newMockOntapSANDriver(t)
	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)

	snapshotConfig := &storage.SnapshotConfig{
		Name:               "snap_vol1",
		InternalName:       "trident-pvc-1234_snap",
		VolumeName:         "vol1",
		VolumeInternalName: "trident-pvc-1234",
	}

	mockAPI.EXPECT().VolumeSnapshotDelete(ctx, snapshotConfig.InternalName,
		snapshotConfig.VolumeInternalName).Return(nil)

	err := driver.DeleteSnapshot(ctx, snapshotConfig, new(getVolumeConfig()))

	assert.NoError(t, err, "Snapshot delete failed")
}

func TestOntapSanVolumeSnapshotDelete_fail(t *testing.T) {
	ctx := context.Background()

	mockAPI, driver := newMockOntapSANDriver(t)
	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)

	snapshotConfig := &storage.SnapshotConfig{
		Name:               "snap_vol1",
		InternalName:       "trident-pvc-1234_snap",
		VolumeName:         "vol1",
		VolumeInternalName: "trident-pvc-1234",
	}

	snapBusyError := api.SnapshotBusyError("Snapshot is in use")
	mockAPI.EXPECT().VolumeSnapshotDelete(ctx, snapshotConfig.InternalName,
		snapshotConfig.VolumeInternalName).Return(snapBusyError).Times(1)
	mockAPI.EXPECT().VolumeListBySnapshotParent(ctx, snapshotConfig.InternalName,
		snapshotConfig.VolumeInternalName).Return(nil, nil)

	driver.cloneSplitTimers = &sync.Map{}
	driver.cloneSplitTimers.Store(snapshotConfig.ID(), snapshotDeleteHold{splitAfter: time.Now().Add(-time.Second)})
	err := driver.DeleteSnapshot(ctx, snapshotConfig, new(getVolumeConfig()))

	assert.True(t, errors.IsSnapshotBusyError(err), "expected a deferred snapshot-busy error")
}

func TestOntapSanVolumeSnapshotGet(t *testing.T) {
	ctx := context.Background()

	mockAPI, driver := newMockOntapSANDriver(t)
	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)

	volConfig1 := &storage.VolumeConfig{
		Name:         "pvc-1234_snap",
		InternalName: "trident-pvc-1234_snap",
	}

	snapshotConfig := &storage.SnapshotConfig{
		InternalName: "trident-pvc-1234_snap",
	}

	mockAPI.EXPECT().VolumeExists(ctx, snapshotConfig.InternalName).Return(true, nil)

	err := driver.Get(ctx, volConfig1)

	assert.NoError(t, err, "Failed to get the snapshot")
}

func TestOntapSanVolumeSnapshotGet_fail(t *testing.T) {
	ctx := context.Background()

	mockAPI, driver := newMockOntapSANDriver(t)
	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)

	volConfig1 := &storage.VolumeConfig{
		Name:         "pvc-1234_snap",
		InternalName: "trident-pvc-1234_snap",
	}

	snapshotConfig := &storage.SnapshotConfig{
		InternalName: "trident-pvc-1234_snap",
	}

	tests := []struct {
		name          string
		mocks         func(mockAPI *mockapi.MockOntapAPI)
		wantErr       assert.ErrorAssertionFunc
		assertMessage string
	}{
		{
			name: "VolumeExists_Fail",
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeExists(ctx, snapshotConfig.InternalName).Return(false,
					errors.New("volume check fail"))
			},
			wantErr:       assert.Error,
			assertMessage: "Volume is present in backend",
		},
		{
			name: "VolumeExists_NotFound",
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeExists(ctx, snapshotConfig.InternalName).Return(false, nil)
			},
			wantErr:       assert.Error,
			assertMessage: "Volume is present in backend",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			test.mocks(mockAPI)

			err := driver.Get(ctx, volConfig1)
			if !test.wantErr(t, err, test.assertMessage) {
				return
			}
		})
	}
}

func TestOntapSanVolumeGetStorageBackendSpecs(t *testing.T) {
	ctx := context.Background()

	mockAPI, driver := newMockOntapSANDriver(t)
	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)

	pool1 := storage.NewStoragePool(nil, "pool1")
	driver.physicalPools = map[string]storage.Pool{"pool1": pool1}
	driver.virtualPools = map[string]storage.Pool{"pool1": pool1}
	driver.ips = []string{"1.2.3.1", "1.2.3.2", "1.2.3.3"}

	backend, _ := storage.NewStorageBackend(ctx, driver)
	err := driver.GetStorageBackendSpecs(ctx, backend)
	assert.NoError(t, err, "Failed to get the storage backend specification")
}

func TestOntapSanStorageDriverGetStorageBackendPools(t *testing.T) {
	mockAPI, driver := newMockOntapSANDriver(t)
	svmUUID := "SVM1-uuid"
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

	pool = pools[1]
	assert.NotNil(t, driver.physicalPools[pool.Aggregate])
	assert.Equal(t, driver.physicalPools[pool.Aggregate].Name(), pool.Aggregate)
	assert.Equal(t, svmUUID, pool.SvmUUID)

	pool = pools[2]
	assert.NotNil(t, driver.physicalPools[pool.Aggregate])
	assert.Equal(t, driver.physicalPools[pool.Aggregate].Name(), pool.Aggregate)
	assert.Equal(t, svmUUID, pool.SvmUUID)
}

func TestOntapSanVolumeGetInternalVolumeName(t *testing.T) {
	ctx := context.Background()

	mockAPI, driver := newMockOntapSANDriver(t)
	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)

	commonConfig := getCommonConfig()
	driver.Config.CommonStorageDriverConfig = commonConfig
	volConfig := &storage.VolumeConfig{Name: "vol1"}
	pool := storage.NewStoragePool(nil, "dummyPool")

	internalName := driver.GetInternalVolumeName(ctx, volConfig, pool)

	assert.Equal(t, "trident_vol1", internalName)
}

func TestOntapSanVolumeCreatePrepare(t *testing.T) {
	ctx := context.Background()

	mockAPI, driver := newMockOntapSANDriver(t)
	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)

	pool := storage.NewStoragePool(nil, "dummyPool")

	driver.CreatePrepare(ctx, new(getVolumeConfig()), pool)
}

func TestOntapSanVolumeCreatePrepare_NilPool(t *testing.T) {
	ctx := context.Background()

	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)

	driver := newTestOntapSANDriver(ONTAPTEST_LOCALHOST, "0", ONTAPTEST_VSERVER_AGGR_NAME, true, nil, mockAPI)
	driver.API = mockAPI
	driver.ips = []string{"127.0.0.1"}

	defer mockCtrl.Finish()

	mockAPI.EXPECT().EmsAutosupportLog(gomock.Any(), gomock.Any(), "1", false, "heartbeat",
		gomock.Any(), gomock.Any(), 1, "trident", 5).AnyTimes()
	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)

	driver.Config.NameTemplate = `{{.volume.Name}}_{{.volume.Namespace}}_{{.volume.StorageClass}}`
	volConfig := storage.VolumeConfig{Name: "newVolume", Namespace: "testNamespace", StorageClass: "testSC"}

	mockAPI.EXPECT().IsSVMDRCapable(ctx).Return(true, nil).AnyTimes()
	mockAPI.EXPECT().GetSVMAggregateNames(ctx).AnyTimes().Return([]string{ONTAPTEST_VSERVER_AGGR_NAME}, nil)
	mockAPI.EXPECT().GetSVMAggregateAttributes(gomock.Any()).AnyTimes().Return(
		map[string]string{ONTAPTEST_VSERVER_AGGR_NAME: "vmdisk"}, nil,
	)

	driver.managedPool, driver.physicalPools, _, _ = InitializeStoragePoolsCommon(ctx, driver,
		driver.getStoragePoolAttributes(ctx), driver.BackendName())

	driver.CreatePrepare(ctx, &volConfig, nil)
	assert.Equal(t, volConfig.InternalName, "newVolume_testNamespace_testSC", "volume name is not set correctly")
}

func TestOntapSanVolumeCreatePrepare_NilPool_templateNotContainVolumeName(t *testing.T) {
	ctx := context.Background()

	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)

	driver := newTestOntapSANDriver(ONTAPTEST_LOCALHOST, "0", ONTAPTEST_VSERVER_AGGR_NAME, true, nil, mockAPI)
	driver.API = mockAPI
	driver.ips = []string{"127.0.0.1"}

	defer mockCtrl.Finish()

	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)

	driver.Config.NameTemplate = `{{.volume.Namespace}}_{{.volume.StorageClass}}_{{slice .volume.Name 4 9}}`
	volConfig := storage.VolumeConfig{Name: "pvc-1234567", Namespace: "testNamespace", StorageClass: "testSC"}

	mockAPI.EXPECT().IsSVMDRCapable(ctx).Return(true, nil).AnyTimes()
	mockAPI.EXPECT().GetSVMAggregateNames(ctx).AnyTimes().Return([]string{ONTAPTEST_VSERVER_AGGR_NAME}, nil)
	mockAPI.EXPECT().GetSVMAggregateAttributes(gomock.Any()).AnyTimes().Return(
		map[string]string{ONTAPTEST_VSERVER_AGGR_NAME: "vmdisk"}, nil,
	)

	driver.managedPool, driver.physicalPools, _, _ = InitializeStoragePoolsCommon(ctx, driver,
		driver.getStoragePoolAttributes(ctx), driver.BackendName())

	driver.CreatePrepare(ctx, &volConfig, nil)
	assert.Equal(t, volConfig.InternalName, "testNamespace_testSC_12345", "volume name is not set correctly")
}

func TestOntapSanVolumeCreateFollowup(t *testing.T) {
	ctx := context.Background()
	_, driver := newMockOntapSANDriver(t)

	_ = driver.CreateFollowup(ctx, new(getVolumeConfig()))
}

func TestOntapSanVolumeGetVolumeForImport(t *testing.T) {
	ctx := context.Background()

	mockAPI, driver := newMockOntapSANDriver(t)

	driver.Config.StoragePrefix = new("trident-")

	originalVolumeName := "trident-vol1"
	volume := api.Volume{
		Aggregates:     []string{"svm1"},
		Name:           "trident-vol1",
		SnapshotPolicy: "none",
		AccessType:     VolTypeRW,
	}

	lun := api.Lun{
		Size:  "1g",
		Name:  "/vol/" + originalVolumeName + "/lun1",
		State: "online",
	}

	mockAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Times(1).Return(&volume, nil)
	mockAPI.EXPECT().LunGetByName(ctx, "/vol/"+originalVolumeName+"/*").Return(&lun, nil)

	volumeExternal, err := driver.GetVolumeForImport(ctx, "trident-vol1")

	assert.NoError(t, err, "Failed to get the external volume")
	assert.Equal(t, "svm1", volumeExternal.Pool)
	assert.Equal(t, "vol1", volumeExternal.Config.Name)
	assert.Equal(t, "trident-vol1", volumeExternal.Config.InternalName)
	assert.Equal(t, testDefaultVolumeSize, volumeExternal.Config.Size)
	assert.Equal(t, tridentconfig.Block, volumeExternal.Config.Protocol)
	assert.Equal(t, "none", volumeExternal.Config.SnapshotPolicy)
}

func TestOntapSanVolumeGetVolumeForImport_Fail(t *testing.T) {
	ctx := context.Background()

	mockAPI, driver := newMockOntapSANDriver(t)

	driver.Config.StoragePrefix = new("trident-")

	originalVolumeName := "vol1"
	volume := api.Volume{
		Aggregates:     []string{"svm1"},
		Name:           "vol1",
		SnapshotPolicy: "none",
		AccessType:     VolTypeRW,
	}

	tests := []struct {
		name          string
		mocks         func(mockAPI *mockapi.MockOntapAPI)
		wantErr       assert.ErrorAssertionFunc
		assertMessage string
	}{
		{
			name: "VolumeInfo_Fail",
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Times(1).Return(
					nil, errors.New("failed to verify volume"))
			},
			wantErr:       assert.Error,
			assertMessage: "Volume is present in backend",
		},
		{
			name: "LunGetByName_fail",
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Times(1).Return(&volume, nil)
				mockAPI.EXPECT().LunGetByName(ctx, "/vol/"+originalVolumeName+"/*").Return(
					nil, errors.New("failed to get lun with specified name"))
			},
			wantErr:       assert.Error,
			assertMessage: "LUN is present in backend",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			test.mocks(mockAPI)

			_, err := driver.GetVolumeForImport(ctx, "vol1")
			if !test.wantErr(t, err, test.assertMessage) {
				return
			}
		})
	}
}

func TestOntapSANStorageDriverGetVolumeExternalWrappers(t *testing.T) {
	mockAPI, driver := newMockOntapSANDriver(t)
	channel := make(chan *storage.VolumeExternalWrapper, 1)
	*driver.Config.StoragePrefix = "Test_"

	volume := api.Volume{
		Aggregates:     []string{"svm1"},
		Name:           "vol1",
		SnapshotPolicy: "none",
		AccessType:     VolTypeRW,
	}

	lun := api.Lun{
		Size:  "1g",
		Name:  "/vol/" + "vol1" + "/lun1",
		State: "online",
	}

	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)
	mockAPI.EXPECT().VolumeListByPrefix(ctx, gomock.Any()).Return(api.Volumes{&volume}, nil).Times(1)
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(api.Luns{lun}, nil).Times(1)

	driver.GetVolumeExternalWrappers(ctx, channel)
	assert.Equal(t, 0, len(channel))
}

func TestOntapSANStorageDriverGetVolumeExternalWrappers_1(t *testing.T) {
	mockAPI, driver := newMockOntapSANDriver(t)
	channel := make(chan *storage.VolumeExternalWrapper, 1)
	*driver.Config.StoragePrefix = "Test_"

	volume := api.Volume{
		Aggregates:     []string{"svm1"},
		Name:           "vol1",
		SnapshotPolicy: "none",
		AccessType:     VolTypeRW,
	}

	lun := api.Lun{
		Size:       "1g",
		Name:       "/vol/" + "vol1" + "/lun1",
		State:      "online",
		VolumeName: "vol1",
	}

	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)
	mockAPI.EXPECT().VolumeListByPrefix(ctx, gomock.Any()).Return(api.Volumes{&volume}, nil).Times(1)
	mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(api.Luns{lun}, nil).Times(1)

	driver.GetVolumeExternalWrappers(ctx, channel)
	assert.Equal(t, 1, len(channel))
}

func TestOntapSANStorageDriverGetVolumeExternalWrappers_Failure(t *testing.T) {
	mockAPI, driver := newMockOntapSANDriver(t)
	*driver.Config.StoragePrefix = "Test_"

	tests := []struct {
		name    string
		mocks   func(mockAPI *mockapi.MockOntapAPI)
		wantErr assert.ErrorAssertionFunc
	}{
		{
			name: "VolumeListByPrefix_fail",
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeListByPrefix(ctx, gomock.Any()).Return(nil, errors.New("no volume found"))
			},
			wantErr: assert.Error,
		},
		{
			name: "LunList_fail",
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeListByPrefix(ctx, gomock.Any()).Return(api.Volumes{&api.Volume{}}, nil).Times(1)
				mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(nil, errors.New("LUN not found"))
			},
			wantErr: assert.Error,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			channel := make(chan *storage.VolumeExternalWrapper, 1)
			mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
			mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)
			test.mocks(mockAPI)

			driver.GetVolumeExternalWrappers(ctx, channel)

			assert.Equal(t, 1, len(channel))
		})
	}
}

func TestOntapSANStorageDriverGetUpdateType(t *testing.T) {
	mockAPI, oldDriver := newMockOntapSANDriver(t)
	mockAPI.EXPECT().GetSVMUUID().AnyTimes().Return("svm-uuid")

	oldDriver.API = mockAPI
	oldDriver.Config.StoragePrefix = new("test_")
	oldDriver.Config.Username = "user1"
	oldDriver.Config.Password = "password1"
	oldDriver.Config.Credentials = map[string]string{
		drivers.KeyName: "secret1",
		drivers.KeyType: string(drivers.CredentialStoreK8sSecret),
	}
	oldDriver.Config.DataLIF = "1.2.3.1"

	newDriver := newTestOntapSANDriver(ONTAPTEST_LOCALHOST, "0", ONTAPTEST_VSERVER_AGGR_NAME, true, nil, mockAPI)

	newDriver.API = mockAPI
	prefix2 := "storage_"
	newDriver.Config.StoragePrefix = &prefix2
	newDriver.Config.Username = "user2"
	newDriver.Config.Password = "password2"
	newDriver.Config.StoragePrefix = &prefix2
	newDriver.Config.Credentials = map[string]string{
		drivers.KeyName: "secret2",
		drivers.KeyType: string(drivers.CredentialStoreK8sSecret),
	}
	newDriver.Config.DataLIF = "1.2.3.2"

	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)

	result := newDriver.GetUpdateType(ctx, oldDriver)

	expectedBitmap := &roaring.Bitmap{}
	expectedBitmap.Add(storage.UsernameChange)
	expectedBitmap.Add(storage.PasswordChange)
	expectedBitmap.Add(storage.PrefixChange)
	expectedBitmap.Add(storage.CredentialsChange)

	assert.Equal(t, expectedBitmap, result, "bitmap mismatch")
}

func TestOntapSANStorageDriverGetUpdateType_SVMChange(t *testing.T) {
	mockAPI, oldDriver := newMockOntapSANDriver(t)
	oldDriver.Config.SVM = "svm1"

	newDriver := newTestOntapSANDriver(ONTAPTEST_LOCALHOST, "0", ONTAPTEST_VSERVER_AGGR_NAME, true, nil, mockAPI)
	newDriver.API = mockAPI
	newDriver.Config.SVM = "svm2"

	result := newDriver.GetUpdateType(ctx, oldDriver)

	assert.True(t, result.Contains(storage.SVMChange), "SVM change should be detected")
	assert.Equal(t, uint64(1), result.GetCardinality(), "only SVMChange should be set")
}

func TestOntapSANStorageDriverGetUpdateType_SVMUUIDChange(t *testing.T) {
	mockOrig, oldDriver := newMockOntapSANDriver(t)
	mockOrig.EXPECT().GetSVMUUID().AnyTimes().Return("svm-uuid-1")
	oldDriver.Config.SVM = "svm1"

	mockNew, newDriver := newMockOntapSANDriver(t)
	mockNew.EXPECT().GetSVMUUID().AnyTimes().Return("svm-uuid-2")
	newDriver.Config.SVM = "svm1"

	result := newDriver.GetUpdateType(ctx, oldDriver)

	assert.True(t, result.Contains(storage.SVMChange), "SVM UUID change should be detected")
	assert.Equal(t, uint64(1), result.GetCardinality(), "only SVMChange should be set")
}

func TestOntapSANStorageDriverGetUpdateType_CloneSplitDelayChange(t *testing.T) {
	for _, tt := range cloneSplitDelayUpdateTests {
		t.Run(tt.name, func(t *testing.T) {
			mockOrig, oldDriver := newMockOntapSANDriver(t)
			mockOrig.EXPECT().GetSVMUUID().AnyTimes().Return("svm-uuid")
			oldDriver.Config.CloneSplitDelay = tt.origDelay

			mockNew, newDriver := newMockOntapSANDriver(t)
			mockNew.EXPECT().GetSVMUUID().AnyTimes().Return("svm-uuid")
			newDriver.Config.CloneSplitDelay = tt.newDelay

			result := newDriver.GetUpdateType(ctx, oldDriver)

			assert.ElementsMatch(t, tt.expected, result.ToArray())
		})
	}
}

func TestOntapSANStorageDriverGetUpdateType_NilDataLIF(t *testing.T) {
	mockAPI, oldDriver := newMockOntapSANDriver(t)
	mockAPI.EXPECT().GetSVMUUID().AnyTimes().Return("svm-uuid")
	oldDriver.Config.DataLIF = "1.2.3.1"

	newDriver := newTestOntapSANDriver(ONTAPTEST_LOCALHOST, "0", ONTAPTEST_VSERVER_AGGR_NAME, true, nil, mockAPI)
	newDriver.Config.DataLIF = ""

	result := newDriver.GetUpdateType(ctx, oldDriver)

	assert.False(t, result.Contains(storage.InvalidVolumeAccessInfoChange), "Nil DataLIF should be valid.")
}

func TestOntapSANStorageDriverGetUpdateType_Failure(t *testing.T) {
	mockAPI, _ := newMockOntapSANDriver(t)
	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)

	oldDriver := newTestOntapSanEcoDriver(t, ONTAPTEST_LOCALHOST, "0", ONTAPTEST_VSERVER_AGGR_NAME, false, nil, mockAPI)
	oldDriver.API = mockAPI
	oldDriver.Config.StoragePrefix = new("test_")

	// Created a SAN driver
	newDriver := newTestOntapSANDriver(ONTAPTEST_LOCALHOST, "0", ONTAPTEST_VSERVER_AGGR_NAME, true, nil, mockAPI)

	newDriver.API = mockAPI
	newDriver.Config.StoragePrefix = new("storage_")

	expectedBitmap := &roaring.Bitmap{}
	expectedBitmap.Add(storage.InvalidUpdate)

	result := newDriver.GetUpdateType(ctx, oldDriver)

	assert.Equal(t, expectedBitmap, result, "bitmap mismatch")
}

func TestOntapSANStorageDriverGetUpdateType_AutosizeOnly(t *testing.T) {
	oldDriver := &SANStorageDriver{Config: drivers.OntapStorageDriverConfig{
		CommonStorageDriverConfig: &drivers.CommonStorageDriverConfig{},
	}}
	newDriver := &SANStorageDriver{Config: drivers.OntapStorageDriverConfig{
		CommonStorageDriverConfig: &drivers.CommonStorageDriverConfig{},
		OntapAutosizePolicy: &drivers.OntapAutosizeConfig{
			Mode:                 api.VolumeAutosizeModeGrow,
			GrowThresholdPercent: new(85),
			MaximumSize:          "120%",
		},
	}}

	result := newDriver.GetUpdateType(ctx, oldDriver)

	assert.Equal(t, uint64(0), result.GetCardinality(), "autosize-only backend update should be accepted")
}

func TestOntapSANStorageDriverResize(t *testing.T) {
	mockAPI, driver := newMockOntapSANDriver(t)
	aggr := make([]string, 0)
	aggr = append(aggr, "aggr1")
	volume := api.Volume{
		Name:           "vol1",
		Comment:        "",
		Aggregates:     aggr,
		SnapshotPolicy: "none",
	}
	mockAPI.EXPECT().VolumeExists(ctx, "trident-pvc-1234").Return(true, nil)
	mockAPI.EXPECT().VolumeSize(ctx, "trident-pvc-1234").Return(uint64(1073741824), nil)
	mockAPI.EXPECT().LunSize(ctx, "/vol/trident-pvc-1234/lun0").Return(1073741824, nil)
	mockAPI.EXPECT().VolumeInfo(ctx, "trident-pvc-1234").AnyTimes().Return(&volume, nil)
	mockAPI.EXPECT().VolumeSetSize(ctx, "trident-pvc-1234",
		"2362232012").Return(nil) // LUNMetadataBufferMultiplier * 1.1
	mockAPI.EXPECT().LunSetSize(ctx, "/vol/trident-pvc-1234/lun0", "2147483648").Return(uint64(214748364), nil)

	err := driver.Resize(ctx, new(getVolumeConfig()), 2147483648) // 2GB

	assert.NoError(t, err, "Volume resize failed")
}

func TestOntapSANStorageDriverResize_SameSize(t *testing.T) {
	mockAPI, driver := newMockOntapSANDriver(t)
	aggr := make([]string, 0)
	aggr = append(aggr, "aggr1")
	volume := api.Volume{
		Name:           "vol1",
		Comment:        "",
		Aggregates:     aggr,
		SnapshotPolicy: "none",
	}
	mockAPI.EXPECT().VolumeExists(ctx, "trident-pvc-1234").Return(true, nil)
	mockAPI.EXPECT().VolumeSize(ctx, "trident-pvc-1234").Return(uint64(1181116006), nil)
	mockAPI.EXPECT().LunSize(ctx, "/vol/trident-pvc-1234/lun0").Return(1073741824, nil)
	mockAPI.EXPECT().VolumeInfo(ctx, "trident-pvc-1234").AnyTimes().Return(&volume, nil)

	err := driver.Resize(ctx, new(getVolumeConfig()), 1073741824) // 2GB

	assert.NoError(t, err, "able to update volume size smaller than actual size")
}

func TestOntapSANStorageDriverResize_VolumeLargerThanResizeRequest(t *testing.T) {
	mockAPI, driver := newMockOntapSANDriver(t)
	threshold := 80
	aggr := make([]string, 0)
	aggr = append(aggr, "aggr1")
	volume := api.Volume{
		Name:           "vol1",
		Comment:        "",
		Aggregates:     aggr,
		SnapshotPolicy: "none",
	}
	mockAPI.EXPECT().VolumeExists(ctx, "trident-pvc-1234").Return(true, nil)
	mockAPI.EXPECT().VolumeSize(ctx, "trident-pvc-1234").Return(uint64(2684354560), nil) // 2.5 Gi
	mockAPI.EXPECT().LunSize(ctx, "/vol/trident-pvc-1234/lun0").Return(1073741824, nil)  // 1 Gi
	mockAPI.EXPECT().VolumeInfo(ctx, "trident-pvc-1234").AnyTimes().Return(&volume, nil)
	mockAPI.EXPECT().VolumeSetAutosizePolicy(ctx, "trident-pvc-1234", "", api.VolumeAutosizePolicy{
		Mode:                 api.VolumeAutosizeModeGrow,
		GrowThresholdPercent: threshold,
		MaximumSizeBytes:     2684354560,
	}).Return(nil)
	mockAPI.EXPECT().LunSetSize(ctx, "/vol/trident-pvc-1234/lun0", "2147483648").Return(uint64(214748364), nil)

	volConfig := getVolumeConfig()
	volConfig.OntapAutosizeMode = api.VolumeAutosizeModeGrow
	volConfig.OntapAutosizeGrowThresholdPercent = strconv.Itoa(threshold)
	volConfig.OntapAutosizeMaximumSize = "5%"
	err := driver.Resize(ctx, &volConfig, 2147483648) // 2Gi

	assert.NoError(t, err, "Volume resize failed")
}

func TestOntapSANStorageDriverResize_GrowAutosizeOrdering(t *testing.T) {
	mockAPI, driver := newMockOntapSANDriver(t)
	volume := api.Volume{
		Name:           "vol1",
		Comment:        "",
		Aggregates:     []string{"aggr1"},
		SnapshotPolicy: "none",
	}
	threshold := 80
	volConfig := getVolumeConfig()
	volConfig.OntapAutosizeMode = api.VolumeAutosizeModeGrow
	volConfig.OntapAutosizeGrowThresholdPercent = strconv.Itoa(threshold)
	volConfig.OntapAutosizeMaximumSize = "20%"

	mockAPI.EXPECT().VolumeExists(ctx, "trident-pvc-1234").Return(true, nil)
	mockAPI.EXPECT().VolumeSize(ctx, "trident-pvc-1234").Return(uint64(1073741824), nil)
	mockAPI.EXPECT().LunSize(ctx, "/vol/trident-pvc-1234/lun0").Return(1073741824, nil)
	mockAPI.EXPECT().VolumeInfo(ctx, "trident-pvc-1234").AnyTimes().Return(&volume, nil)

	setSizeCall := mockAPI.EXPECT().VolumeSetSize(ctx, "trident-pvc-1234", "2362232012").Return(nil)
	autosizeCall := mockAPI.EXPECT().VolumeSetAutosizePolicy(
		ctx, "trident-pvc-1234", "", gomock.Any(),
	).DoAndReturn(func(_ context.Context, _, _ string, policy api.VolumeAutosizePolicy) error {
		assert.Equal(t, api.VolumeAutosizeModeGrow, policy.Mode)
		assert.Equal(t, threshold, policy.GrowThresholdPercent)
		return nil
	})
	lunSizeCall := mockAPI.EXPECT().LunSetSize(
		ctx, "/vol/trident-pvc-1234/lun0", "2147483648",
	).Return(uint64(2147483648), nil)
	gomock.InOrder(setSizeCall, autosizeCall, lunSizeCall)

	err := driver.Resize(ctx, &volConfig, 2147483648)

	assert.NoError(t, err, "Volume resize failed")
}

func TestOntapSANStorageDriverResize_AutosizeWriteFailure(t *testing.T) {
	mockAPI, driver := newMockOntapSANDriver(t)
	volume := api.Volume{
		Name:           "vol1",
		Comment:        "",
		Aggregates:     []string{"aggr1"},
		SnapshotPolicy: "none",
	}
	threshold := 80
	volConfig := getVolumeConfig()
	volConfig.OntapAutosizeMode = api.VolumeAutosizeModeGrow
	volConfig.OntapAutosizeGrowThresholdPercent = strconv.Itoa(threshold)
	volConfig.OntapAutosizeMaximumSize = "20%"

	mockAPI.EXPECT().VolumeExists(ctx, "trident-pvc-1234").Return(true, nil)
	mockAPI.EXPECT().VolumeSize(ctx, "trident-pvc-1234").Return(uint64(1073741824), nil)
	mockAPI.EXPECT().LunSize(ctx, "/vol/trident-pvc-1234/lun0").Return(1073741824, nil)
	mockAPI.EXPECT().VolumeInfo(ctx, "trident-pvc-1234").AnyTimes().Return(&volume, nil)

	setSizeCall := mockAPI.EXPECT().VolumeSetSize(ctx, "trident-pvc-1234", "2362232012").Return(nil)
	autosizeCall := mockAPI.EXPECT().VolumeSetAutosizePolicy(
		ctx, "trident-pvc-1234", "", gomock.Any(),
	).Return(errors.New("autosize modify failed"))
	gomock.InOrder(setSizeCall, autosizeCall)

	err := driver.Resize(ctx, &volConfig, 2147483648)

	assert.ErrorContains(t, err, "autosize modify failed")
}

func TestOntapSANStorageDriverResize_AutosizeMaximumBelowRequestedSize(t *testing.T) {
	mockAPI, driver := newMockOntapSANDriver(t)
	volume := api.Volume{
		Name:           "vol1",
		Comment:        "",
		Aggregates:     []string{"aggr1"},
		SnapshotPolicy: "none",
	}
	volConfig := getVolumeConfig()
	volConfig.OntapAutosizeMode = api.VolumeAutosizeModeGrow
	volConfig.OntapAutosizeGrowThresholdPercent = strconv.Itoa(80)
	volConfig.OntapAutosizeMaximumSize = "1Gi"

	mockAPI.EXPECT().VolumeExists(ctx, "trident-pvc-1234").Return(true, nil)
	mockAPI.EXPECT().VolumeSize(ctx, "trident-pvc-1234").Return(uint64(1073741824), nil)
	mockAPI.EXPECT().LunSize(ctx, "/vol/trident-pvc-1234/lun0").Return(1073741824, nil)
	mockAPI.EXPECT().VolumeInfo(ctx, "trident-pvc-1234").AnyTimes().Return(&volume, nil)

	err := driver.Resize(ctx, &volConfig, 2147483648)

	assert.ErrorContains(t, err, "below required FlexVol size")
}

func TestOntapSANStorageDriverResize_CorruptSavedAutosizeThreshold(t *testing.T) {
	mockAPI, driver := newMockOntapSANDriver(t)
	volume := api.Volume{
		Name:           "vol1",
		Comment:        "",
		Aggregates:     []string{"aggr1"},
		SnapshotPolicy: "none",
	}
	volConfig := getVolumeConfig()
	volConfig.OntapAutosizeMode = api.VolumeAutosizeModeGrow
	volConfig.OntapAutosizeGrowThresholdPercent = "abc"
	volConfig.OntapAutosizeMaximumSize = "20%"

	mockAPI.EXPECT().VolumeExists(ctx, "trident-pvc-1234").Return(true, nil)
	mockAPI.EXPECT().VolumeSize(ctx, "trident-pvc-1234").Return(uint64(1073741824), nil)
	mockAPI.EXPECT().LunSize(ctx, "/vol/trident-pvc-1234/lun0").Return(1073741824, nil)
	mockAPI.EXPECT().VolumeInfo(ctx, "trident-pvc-1234").AnyTimes().Return(&volume, nil)
	mockAPI.EXPECT().VolumeSetSize(gomock.Any(), gomock.Any(), gomock.Any()).Times(0)

	err := driver.Resize(ctx, &volConfig, 2147483648)

	assert.ErrorContains(t, err, `parse saved ontapAutosize growThresholdPercent "abc"`)
}

func TestOntapSANStorageDriverResize_UpdateSmallerSize(t *testing.T) {
	mockAPI, driver := newMockOntapSANDriver(t)
	aggr := make([]string, 0)
	aggr = append(aggr, "aggr1")
	volume := api.Volume{
		Name:           "vol1",
		Comment:        "",
		Aggregates:     aggr,
		SnapshotPolicy: "none",
	}
	mockAPI.EXPECT().VolumeExists(ctx, "trident-pvc-1234").Return(true, nil)
	mockAPI.EXPECT().VolumeSize(ctx, "trident-pvc-1234").Return(uint64(1181116006), nil)
	mockAPI.EXPECT().LunSize(ctx, "/vol/trident-pvc-1234/lun0").Return(1073741824, nil)
	mockAPI.EXPECT().VolumeInfo(ctx, "trident-pvc-1234").AnyTimes().Return(&volume, nil)

	err := driver.Resize(ctx, new(getVolumeConfig()), 107374182)

	assert.Error(t, err, "Update the size of a volume")
}

func TestOntapSANStorageDriverResize_VolumeExistsFail(t *testing.T) {
	ctx := context.Background()

	mockAPI, driver := newMockOntapSANDriver(t)

	volConfig := getVolumeConfig()

	tests := []struct {
		name          string
		mocks         func(mockAPI *mockapi.MockOntapAPI)
		wantErr       assert.ErrorAssertionFunc
		assertMessage string
	}{
		{
			name: "VolumeExists_Fail",
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeExists(ctx, volConfig.InternalName).Return(false,
					errors.New("volume check fail"))
			},
			wantErr:       assert.Error,
			assertMessage: "Volume is present in backend",
		},
		{
			name: "VolumeExists_NotFound",
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeExists(ctx, volConfig.InternalName).Return(false, nil)
			},
			wantErr:       assert.Error,
			assertMessage: "Volume is present in backend",
		},
		{
			name: "VolumeInfo_Fail",
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeExists(ctx, "trident-pvc-1234").Return(true, nil)
				mockAPI.EXPECT().VolumeSize(ctx, "trident-pvc-1234").Return(uint64(1073741824), nil)
				mockAPI.EXPECT().LunSize(ctx, "/vol/trident-pvc-1234/lun0").Return(1073741824, nil)
				mockAPI.EXPECT().VolumeInfo(ctx, "trident-pvc-1234").AnyTimes().Return(
					nil, errors.New("failed to get volume"))
			},
			wantErr:       assert.Error,
			assertMessage: "Volume is present in backend",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			test.mocks(mockAPI)

			err := driver.Resize(ctx, &volConfig, 2147483648) // 2GB

			if !test.wantErr(t, err, test.assertMessage) {
				return
			}
		})
	}
}

func TestOntapSANStorageDriverResize_VolumeSizeFail(t *testing.T) {
	mockAPI, driver := newMockOntapSANDriver(t)
	aggr := make([]string, 0)
	aggr = append(aggr, "aggr1")

	volConfig := getVolumeConfig()

	volume := api.Volume{
		Name:           "vol1",
		Comment:        "",
		Aggregates:     aggr,
		SnapshotPolicy: "none",
	}

	tests := []struct {
		name          string
		mocks         func(mockAPI *mockapi.MockOntapAPI)
		wantErr       assert.ErrorAssertionFunc
		assertMessage string
	}{
		{
			name: "GetVolumeSizeFail",
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeSize(ctx, "trident-pvc-1234").Return(
					uint64(0), errors.New("error occurred while checking volume size"))
			},
			wantErr:       assert.Error,
			assertMessage: "Get the volume size",
		},
		{
			name: "GetLUNSizeFail",
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeSize(ctx, "trident-pvc-1234").Return(uint64(1073741824), nil)
				mockAPI.EXPECT().LunSize(ctx, "/vol/trident-pvc-1234/lun0").Return(0,
					errors.New("error occurred while checking LUN size"))
			},
			wantErr:       assert.Error,
			assertMessage: "Get the LUN size",
		},
		{
			name: "VolumeSetSizeFail",
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeSize(ctx, "trident-pvc-1234").Return(uint64(1073741824), nil)
				mockAPI.EXPECT().LunSize(ctx, "/vol/trident-pvc-1234/lun0").Return(1073741824, nil)
				mockAPI.EXPECT().VolumeInfo(ctx, "trident-pvc-1234").AnyTimes().Return(&volume, nil)
				mockAPI.EXPECT().VolumeSetSize(ctx, "trident-pvc-1234",
					"2362232012").Return(errors.New("error occurred while updating volume size"))
			},
			wantErr:       assert.Error,
			assertMessage: "Updated the volume size",
		},
		{
			name: "LunSetSizeFail",
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeSize(ctx, "trident-pvc-1234").Return(uint64(1073741824), nil)
				mockAPI.EXPECT().LunSize(ctx, "/vol/trident-pvc-1234/lun0").Return(1073741824, nil)
				mockAPI.EXPECT().VolumeInfo(ctx, "trident-pvc-1234").AnyTimes().Return(&volume, nil)
				mockAPI.EXPECT().VolumeSetSize(ctx, "trident-pvc-1234", "2362232012").Return(nil)
				mockAPI.EXPECT().LunSetSize(ctx, "/vol/trident-pvc-1234/lun0", "2147483648").Return(uint64(0),
					errors.New("error occurred while updating LUn size"))
			},
			wantErr:       assert.Error,
			assertMessage: "Updated the volume size",
		},
		{
			name: "limitVolumeSizeFail",
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				driver.Config.CommonStorageDriverConfig.LimitVolumeSize = "InvalidLimitSize"
				mockAPI.EXPECT().VolumeSize(ctx, "trident-pvc-1234").Return(uint64(1073741824), nil)
				mockAPI.EXPECT().LunSize(ctx, "/vol/trident-pvc-1234/lun0").Return(1073741824, nil)
				mockAPI.EXPECT().VolumeInfo(ctx, "trident-pvc-1234").AnyTimes().Return(&volume, nil)
			},
			wantErr:       assert.Error,
			assertMessage: "Updated the volume size limit",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			mockAPI.EXPECT().VolumeExists(ctx, "trident-pvc-1234").Return(true, nil)
			test.mocks(mockAPI)

			err := driver.Resize(ctx, &volConfig, 2147483648) // 2GB

			if !test.wantErr(t, err, test.assertMessage) {
				return
			}
		})
	}
}

func TestOntapSANStorageDriverReconcileNodeAccess(t *testing.T) {
	ctx := context.Background()
	mockAPI, driver := newMockOntapSANDriver(t)
	nodes := make([]*models.Node, 0)
	nodes = append(nodes, &models.Node{Name: "node1"})

	igroupName := "igroup1"
	mockAPI.EXPECT().IgroupList(ctx).Return([]string{igroupName}, nil)
	mockAPI.EXPECT().IgroupListLUNsMapped(ctx, igroupName)
	mockAPI.EXPECT().IgroupDestroy(ctx, igroupName)

	err := driver.ReconcileNodeAccess(ctx, nodes, "1234", "")

	assert.NoError(t, err, "Node reconcile failed")
}

func TestOntapSANStorageDriverReconcileNodeAccess_fail(t *testing.T) {
	ctx := context.Background()
	mockAPI, driver := newMockOntapSANDriver(t)
	nodes := make([]*models.Node, 0)
	nodes = append(nodes, &models.Node{Name: "node1"})

	igroupName := "igroup1"
	mockAPI.EXPECT().IgroupList(ctx).Return([]string{igroupName}, nil)
	mockAPI.EXPECT().IgroupListLUNsMapped(ctx, igroupName)
	mockAPI.EXPECT().IgroupDestroy(ctx, igroupName).Return(errors.New("failed to delete Igroup"))

	err := driver.ReconcileNodeAccess(ctx, nodes, "1234", "")

	assert.Error(t, err, "Node reconciled")
}

func TestOntapSanVolumePublishisFlexvolRW(t *testing.T) {
	ctx := context.Background()

	mockAPI, driver := newMockOntapSANDriver(t)
	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)

	driver.ips = []string{"127.0.0.1"}
	driver.Config.DriverContext = tridentconfig.ContextCSI
	driver.Config.SANType = sa.ISCSI

	volConfig := getVolumeConfig()
	volConfig.InternalName = "lunName"
	volConfig.FormatOptions = "-b 4096"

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

	tests := []struct {
		name          string
		mocks         func(mockAPI *mockapi.MockOntapAPI)
		wantErr       assert.ErrorAssertionFunc
		assertMessage string
	}{
		{
			name: "VolumeInfo_Fail",
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Times(1).Return(
					nil, errors.New("failed to get volume"))
			},
			wantErr:       assert.Error,
			assertMessage: "Get the volume from backend",
		},
		{
			name: "VolumeInfo_NotFound",
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Times(1).Return(&api.Volume{AccessType: VolTypeLS}, nil)
			},
			wantErr:       assert.Error,
			assertMessage: "Get the volume from backend",
		},
		{
			name: "GetISCSITargetInfo_fail",
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Times(1).Return(&api.Volume{AccessType: VolTypeRW}, nil)
				mockAPI.EXPECT().IscsiNodeGetNameRequest(ctx).Times(1).Return(
					"node1", errors.New("node not found"))
			},
			wantErr:       assert.Error,
			assertMessage: "Get the reporting node info",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			test.mocks(mockAPI)

			err := driver.Publish(ctx, &volConfig, publishInfo)
			if !test.wantErr(t, err, test.assertMessage) {
				return
			}
		})
	}

	restoreOnCleanup(t, &tridentconfig.CurrentDriverContext)
	tridentconfig.CurrentDriverContext = tridentconfig.ContextCSI
	mockAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Times(1).Return(&api.Volume{AccessType: VolTypeRW}, nil)
	mockAPI.EXPECT().IgroupCreate(ctx, gomock.Any(), "iscsi", "linux").Return(nil)
	mockAPI.EXPECT().IscsiNodeGetNameRequest(ctx).Times(1).Return("node1", nil)
	mockAPI.EXPECT().IscsiInterfaceGet(ctx, gomock.Any()).Return([]string{"iscsi_if"}, nil).Times(1)
	mockAPI.EXPECT().LunGetFSType(ctx, "/vol/lunName/lun0").Return("xfs", nil)
	mockAPI.EXPECT().LunGetByName(ctx, "/vol/lunName/lun0").Return(dummyLun, nil)

	err := driver.Publish(ctx, &volConfig, publishInfo)
	assert.Errorf(t, err, "no reporting nodes found")
}

func TestOntapSANStorageDriverInitialize_WithNameTemplate(t *testing.T) {
	{
		ctx := context.Background()

		mockCtrl := gomock.NewController(t)
		mockAPI := newMockOntapAPIWithFlags(t, true, false, false)

		driver := newTestOntapSANDriver(ONTAPTEST_LOCALHOST, "0", ONTAPTEST_VSERVER_AGGR_NAME, true, nil, mockAPI)
		stopTelemetryOnCleanup(t, driver)
		driver.API = mockAPI
		driver.Config.CommonStorageDriverConfig = nil
		driver.ips = []string{"127.0.0.1"}

		defer mockCtrl.Finish()

		mockAPI.EXPECT().EmsAutosupportLog(gomock.Any(), gomock.Any(), "1", false, "heartbeat",
			gomock.Any(), gomock.Any(), 1, "trident", 5).AnyTimes()
		mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
		mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)

		commonConfig := getCommonConfig()

		configJSON := `
	{
		"version":           1,
		"storageDriverName": "ontap-san",
		"managementLIF":     "127.0.0.1:0",
		"svm":               "SVM1",
		"aggregate":         "data",
		"defaults": {
				"nameTemplate": "{{.config.StorageDriverName}}_{{.labels.Cluster}}_{{.volume.Namespace}}_{{.volume.RequestName}}"
		},
		"username":          "dummyuser",
		"password":          "dummypassword"
	}`
		secrets := map[string]string{
			"clientcertificate": "dummy-certificate",
		}
		driver.telemetry = &Telemetry{
			Plugin: driver.Name(),
			SVM:    "SVM1",
			Driver: driver,
			done:   make(chan struct{}),
		}

		iscsiInitiatorAuth := api.IscsiInitiatorAuth{
			SVMName:                "SVM1",
			ChapUser:               "dummyuser",
			ChapPassphrase:         "dummypassword",
			ChapOutboundUser:       "",
			ChapOutboundPassphrase: "",
			Initiator:              "iqn",
			AuthType:               "none",
		}

		driver.telemetry.TridentVersion = tridentconfig.OrchestratorVersion.String()
		driver.telemetry.TridentBackendUUID = BackendUUID
		message, _ := json.Marshal(driver.GetTelemetry())

		mockAPI.EXPECT().IsSVMDRCapable(ctx).Return(true, nil).AnyTimes()
		mockAPI.EXPECT().GetSVMAggregateNames(ctx).AnyTimes().Return([]string{ONTAPTEST_VSERVER_AGGR_NAME}, nil)
		mockAPI.EXPECT().GetSVMAggregateAttributes(gomock.Any()).AnyTimes().Return(
			map[string]string{ONTAPTEST_VSERVER_AGGR_NAME: "vmdisk"}, nil,
		)
		mockAPI.EXPECT().IgroupCreate(ctx, gomock.Any(), "iscsi", "linux").Return(nil)
		mockAPI.EXPECT().IscsiInitiatorGetDefaultAuth(ctx).Return(iscsiInitiatorAuth, nil)
		mockAPI.EXPECT().NetInterfaceGetDataLIFs(ctx, "iscsi").Return(upDataLIFs("1.1.1.1"), nil)
		mockAPI.EXPECT().EmsAutosupportLog(ctx, "ontap-san", "1", false, "heartbeat", "hostname",
			string(message), 1, "trident", 5).AnyTimes()
		mockAPI.EXPECT().GetSVMUUID().Return("SVM1-uuid")

		result := driver.Initialize(ctx, "CSI", configJSON, commonConfig, secrets, BackendUUID)
		assert.NoError(t, result, "Ontap SAN storage driver initialization failed")

		nameTemplate := "{{.config.StorageDriverName}}_{{.labels.Cluster}}_{{.volume.Namespace}}_{{.volume.RequestName}}_{{slice .volume.Name 4 9}}"
		assert.Equal(t, nameTemplate, driver.physicalPools["data"].InternalAttributes()[NameTemplate])
	}
}

func TestOntapSANStorageDriverInitialize_NameTemplateDefineInStoragePool(t *testing.T) {
	{
		ctx := context.Background()

		mockCtrl := gomock.NewController(t)
		mockAPI := newMockOntapAPIWithFlags(t, true, false, false)

		driver := newTestOntapSANDriver(ONTAPTEST_LOCALHOST, "0", ONTAPTEST_VSERVER_AGGR_NAME, true, nil, mockAPI)
		stopTelemetryOnCleanup(t, driver)
		driver.API = mockAPI
		driver.ips = []string{"127.0.0.1"}

		defer mockCtrl.Finish()

		mockAPI.EXPECT().EmsAutosupportLog(gomock.Any(), gomock.Any(), "1", false, "heartbeat",
			gomock.Any(), gomock.Any(), 1, "trident", 5).AnyTimes()
		mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
		mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)

		commonConfig := getCommonConfig()

		configJSON := `
	{
		"version":           1,
		"storageDriverName": "ontap-san",
		"managementLIF":     "127.0.0.1:0",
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
		"username":          "dummyuser",
		"password":          "dummypassword"
	}`
		secrets := map[string]string{
			"clientcertificate": "dummy-certificate",
		}
		driver.telemetry = &Telemetry{
			Plugin: driver.Name(),
			SVM:    "SVM1",
			Driver: driver,
			done:   make(chan struct{}),
		}

		iscsiInitiatorAuth := api.IscsiInitiatorAuth{
			SVMName:                "SVM1",
			ChapUser:               "dummyuser",
			ChapPassphrase:         "dummypassword",
			ChapOutboundUser:       "",
			ChapOutboundPassphrase: "",
			Initiator:              "iqn",
			AuthType:               "none",
		}

		driver.telemetry.TridentVersion = tridentconfig.OrchestratorVersion.String()
		driver.telemetry.TridentBackendUUID = BackendUUID
		message, _ := json.Marshal(driver.GetTelemetry())

		mockAPI.EXPECT().IsSVMDRCapable(ctx).Return(true, nil).AnyTimes()
		mockAPI.EXPECT().GetSVMAggregateNames(ctx).AnyTimes().Return([]string{ONTAPTEST_VSERVER_AGGR_NAME}, nil)
		mockAPI.EXPECT().GetSVMAggregateAttributes(gomock.Any()).AnyTimes().Return(
			map[string]string{ONTAPTEST_VSERVER_AGGR_NAME: "vmdisk"}, nil,
		)
		mockAPI.EXPECT().IgroupCreate(ctx, gomock.Any(), "iscsi", "linux").Return(nil)
		mockAPI.EXPECT().IscsiInitiatorGetDefaultAuth(ctx).Return(iscsiInitiatorAuth, nil)
		mockAPI.EXPECT().NetInterfaceGetDataLIFs(ctx, "iscsi").Return(upDataLIFs("1.1.1.1"), nil)
		mockAPI.EXPECT().EmsAutosupportLog(ctx, "ontap-san", "1", false, "heartbeat", "hostname",
			string(message), 1, "trident", 5).AnyTimes()
		mockAPI.EXPECT().GetSVMUUID().Return("SVM1-uuid")

		result := driver.Initialize(ctx, "CSI", configJSON, commonConfig, secrets, BackendUUID)
		assert.NoError(t, result, "Ontap SAN storage driver initialization failed")

		expectedNameTemplate := "pool_{{.labels.Cluster}}_{{.volume.Namespace}}_{{.volume.RequestName}}_{{slice .volume.Name 4 9}}"

		assert.NoError(t, result)
		for _, pool := range driver.virtualPools {
			assert.Equal(t, expectedNameTemplate, pool.InternalAttributes()[NameTemplate])
		}
	}
}

func TestOntapSANStorageDriverInitialize_NameTemplateDefineInBothPool(t *testing.T) {
	{
		ctx := context.Background()

		mockCtrl := gomock.NewController(t)
		mockAPI := newMockOntapAPIWithFlags(t, true, false, false)

		driver := newTestOntapSANDriver(ONTAPTEST_LOCALHOST, "0", ONTAPTEST_VSERVER_AGGR_NAME, true, nil, mockAPI)
		stopTelemetryOnCleanup(t, driver)
		driver.API = mockAPI
		driver.Config.CommonStorageDriverConfig = nil
		driver.ips = []string{"127.0.0.1"}

		defer mockCtrl.Finish()

		mockAPI.EXPECT().EmsAutosupportLog(gomock.Any(), gomock.Any(), "1", false, "heartbeat",
			gomock.Any(), gomock.Any(), 1, "trident", 5).AnyTimes()
		mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
		mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)

		commonConfig := getCommonConfig()

		configJSON := `
	{
		"version":           1,
		"storageDriverName": "ontap-san",
		"managementLIF":     "127.0.0.1:0",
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
		"username":          "dummyuser",
		"password":          "dummypassword"
	}`
		secrets := map[string]string{
			"clientcertificate": "dummy-certificate",
		}
		driver.telemetry = &Telemetry{
			Plugin: driver.Name(),
			SVM:    "SVM1",
			Driver: driver,
			done:   make(chan struct{}),
		}

		iscsiInitiatorAuth := api.IscsiInitiatorAuth{
			SVMName:                "SVM1",
			ChapUser:               "dummyuser",
			ChapPassphrase:         "dummypassword",
			ChapOutboundUser:       "",
			ChapOutboundPassphrase: "",
			Initiator:              "iqn",
			AuthType:               "none",
		}

		driver.telemetry.TridentVersion = tridentconfig.OrchestratorVersion.String()
		driver.telemetry.TridentBackendUUID = BackendUUID
		message, _ := json.Marshal(driver.GetTelemetry())

		mockAPI.EXPECT().IsSVMDRCapable(ctx).Return(true, nil).AnyTimes()
		mockAPI.EXPECT().GetSVMAggregateNames(ctx).AnyTimes().Return([]string{ONTAPTEST_VSERVER_AGGR_NAME}, nil)
		mockAPI.EXPECT().GetSVMAggregateAttributes(gomock.Any()).AnyTimes().Return(
			map[string]string{ONTAPTEST_VSERVER_AGGR_NAME: "vmdisk"}, nil,
		)
		mockAPI.EXPECT().IgroupCreate(ctx, gomock.Any(), "iscsi", "linux").Return(nil)
		mockAPI.EXPECT().IscsiInitiatorGetDefaultAuth(ctx).Return(iscsiInitiatorAuth, nil)
		mockAPI.EXPECT().NetInterfaceGetDataLIFs(ctx, "iscsi").Return(upDataLIFs("1.1.1.1"), nil)
		mockAPI.EXPECT().EmsAutosupportLog(ctx, "ontap-san", "1", false, "heartbeat", "hostname",
			string(message), 1, "trident", 5).AnyTimes()
		mockAPI.EXPECT().GetSVMUUID().Return("SVM1-uuid")

		result := driver.Initialize(ctx, "CSI", configJSON, commonConfig, secrets, BackendUUID)
		assert.NoError(t, result, "Ontap SAN storage driver initialization failed")

		expectedNameTemplate := "{{.config.StorageDriverName}}_{{.labels.Cluster}}_{{.volume.Namespace}}_{{.volume.RequestName}}_{{slice .volume.Name 4 9}}"

		assert.NoError(t, result)
		for _, pool := range driver.physicalPools {
			assert.Equal(t, expectedNameTemplate, pool.InternalAttributes()[NameTemplate])
		}
	}
}

func TestOntapSANStorageDriverInitialize_WithTwoAuthMethodsWithSecrets(t *testing.T) {
	vserverAdminHost := ONTAPTEST_LOCALHOST
	vserverAdminPort := "0"
	vserverAggrName := ONTAPTEST_VSERVER_AGGR_NAME

	commonConfig := getCommonConfig()

	configJSON := `
	{
		"version":           1,
		"storageDriverName": "ontap-san",
		"managementLIF":     "1.1.1.1:10",
		"svm":               "SVM1",
		"aggregate":         "data"
	}`
	secrets := map[string]string{
		"username":          "dummyuser",
		"password":          "dummypassword",
		"clientprivatekey":  "dummy-client-private-key",
		"clientcertificate": "dummy-certificate",
	}
	sanStorageDriver := newTestOntapSANDriver(vserverAdminHost, vserverAdminPort, vserverAggrName, false, nil, nil)
	stopTelemetryOnCleanup(t, sanStorageDriver)
	sanStorageDriver.Config.CommonStorageDriverConfig = nil

	result := sanStorageDriver.Initialize(ctx, "CSI", configJSON, commonConfig, secrets,
		BackendUUID)

	assert.Error(t, result, "driver initialization succeeded even with more than one authentication methods in config")
	assert.Contains(t, result.Error(), "more than one authentication method", "expected error string not found")
}

func TestOntapSANStorageDriverInitialize_WithTwoAuthMethodsWithConfigAndSecrets(t *testing.T) {
	vserverAdminHost := ONTAPTEST_LOCALHOST
	vserverAdminPort := "0"
	vserverAggrName := ONTAPTEST_VSERVER_AGGR_NAME

	commonConfig := getCommonConfig()

	configJSON := `
	{
		"version":           1,
		"storageDriverName": "ontap-san",
		"managementLIF":     "1.1.1.1:10",
		"svm":               "SVM1",
		"aggregate":         "data",
		"username":          "dummyuser",
		"password":          "dummypassword"
	}`
	secrets := map[string]string{
		"clientprivatekey":  "dummy-client-private-key",
		"clientcertificate": "dummy-certificate",
	}
	sanStorageDriver := newTestOntapSANDriver(vserverAdminHost, vserverAdminPort, vserverAggrName, false, nil, nil)
	stopTelemetryOnCleanup(t, sanStorageDriver)
	sanStorageDriver.Config.CommonStorageDriverConfig = nil

	result := sanStorageDriver.Initialize(ctx, "CSI", configJSON, commonConfig, secrets,
		BackendUUID)

	assert.Error(t, result, "driver initialization succeeded even with more than one authentication methods in config")
	assert.Contains(t, result.Error(), "more than one authentication method", "expected error string not found")
}

func TestOntapSanStorageDriverInitialize(t *testing.T) {
	ctx := context.Background()

	mockAPI, driver := newMockOntapSANDriver(t)
	driver.Config.CommonStorageDriverConfig = nil
	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsREST().AnyTimes().Return(true)
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)
	mockAPI.EXPECT().IsSANOptimized().AnyTimes().Return(false)
	mockAPI.EXPECT().SupportsFeature(ctx, gomock.Any()).AnyTimes().Return(false)

	commonConfig := getCommonConfig()

	configJSON := `
	{
		"version":           1,
		"storageDriverName": "ontap-san",
		"managementLIF":     "127.0.0.1:0",
		"svm":               "SVM1",
		"aggregate":         "data",
		"username":          "dummyuser",
		"password":          "dummypassword"
	}`
	secrets := map[string]string{
		"clientcertificate": "dummy-certificate",
	}
	driver.telemetry = &Telemetry{
		Plugin: driver.Name(),
		SVM:    "SVM1",
		Driver: driver,
		done:   make(chan struct{}),
	}

	iscsiInitiatorAuth := api.IscsiInitiatorAuth{
		SVMName:                "SVM1",
		ChapUser:               "dummyuser",
		ChapPassphrase:         "dummypassword",
		ChapOutboundUser:       "",
		ChapOutboundPassphrase: "",
		Initiator:              "iqn",
		AuthType:               "none",
	}

	driver.telemetry.TridentVersion = tridentconfig.OrchestratorVersion.String()
	driver.telemetry.TridentBackendUUID = BackendUUID
	message, _ := json.Marshal(driver.GetTelemetry())

	mockAPI.EXPECT().IsSVMDRCapable(ctx).Return(true, nil).AnyTimes()
	mockAPI.EXPECT().GetSVMAggregateNames(ctx).AnyTimes().Return([]string{ONTAPTEST_VSERVER_AGGR_NAME}, nil)
	mockAPI.EXPECT().GetSVMAggregateAttributes(gomock.Any()).AnyTimes().Return(
		map[string]string{ONTAPTEST_VSERVER_AGGR_NAME: "vmdisk"}, nil,
	)
	mockAPI.EXPECT().IgroupCreate(ctx, gomock.Any(), "iscsi", "linux").Return(nil)
	mockAPI.EXPECT().IscsiInitiatorGetDefaultAuth(ctx).Return(iscsiInitiatorAuth, nil)
	mockAPI.EXPECT().NetInterfaceGetDataLIFs(ctx, "iscsi").Return(upDataLIFs("1.1.1.1"), nil)
	mockAPI.EXPECT().EmsAutosupportLog(ctx, "ontap-san", "1", false, "heartbeat", "hostname",
		string(message), 1, "trident", 5).AnyTimes()
	mockAPI.EXPECT().GetSVMUUID().Return("SVM1-uuid")

	result := driver.Initialize(ctx, "CSI", configJSON, commonConfig, secrets, BackendUUID)

	assert.NoError(t, result, "Ontap SAN storage driver initialization failed")
}

func TestOntapSanStorageDriverInitialize_DataLIFStates(t *testing.T) {
	mixedDataLIFs := api.DataLIFs{
		{Address: "1.1.1.1", State: api.DataLIFStateUp},
		{Address: "2.2.2.2", State: api.DataLIFStateDown},
	}
	allDownDataLIFs := api.DataLIFs{
		{Address: "1.1.1.1", State: api.DataLIFStateDown},
		{Address: "2.2.2.2", State: api.DataLIFStateDown},
	}

	tests := []struct {
		name          string
		driverContext tridentconfig.DriverContext
		dataLIFs      api.DataLIFs
		expectedIPs   []string
		expectedError string
	}{
		{"CSIRetainsDownDataLIFs", tridentconfig.ContextCSI, mixedDataLIFs, []string{"1.1.1.1", "2.2.2.2"}, ""},
		{"CSIFailsWhenAllDataLIFsDown", tridentconfig.ContextCSI, allDownDataLIFs, nil, "no iSCSI data LIFs found on SVM"},
		{"DockerFailsWhenAllDataLIFsDown", tridentconfig.ContextDocker, allDownDataLIFs, nil, "no iSCSI data LIFs found on SVM"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()

			mockAPI, driver := newMockOntapSANDriver(t)
			driver.Config.CommonStorageDriverConfig = nil
			mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
			mockAPI.EXPECT().IsREST().AnyTimes().Return(true)
			mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)
			mockAPI.EXPECT().IsSANOptimized().AnyTimes().Return(false)
			mockAPI.EXPECT().SupportsFeature(ctx, gomock.Any()).AnyTimes().Return(false)

			configJSON := `
			{
				"version":           1,
				"storageDriverName": "ontap-san",
				"managementLIF":     "127.0.0.1:0",
				"svm":               "SVM1",
				"aggregate":         "data",
				"username":          "dummyuser",
				"password":          "dummypassword"
			}`
			secrets := map[string]string{
				"clientcertificate": "dummy-certificate",
			}
			driver.telemetry = &Telemetry{
				Plugin: driver.Name(),
				SVM:    "SVM1",
				Driver: driver,
				done:   make(chan struct{}),
			}
			driver.telemetry.TridentVersion = tridentconfig.OrchestratorVersion.String()
			driver.telemetry.TridentBackendUUID = BackendUUID
			message, _ := json.Marshal(driver.GetTelemetry())

			mockAPI.EXPECT().IsSVMDRCapable(ctx).Return(true, nil).AnyTimes()
			mockAPI.EXPECT().GetSVMAggregateNames(ctx).AnyTimes().Return([]string{ONTAPTEST_VSERVER_AGGR_NAME}, nil)
			mockAPI.EXPECT().GetSVMAggregateAttributes(gomock.Any()).AnyTimes().Return(
				map[string]string{ONTAPTEST_VSERVER_AGGR_NAME: "vmdisk"}, nil,
			)
			mockAPI.EXPECT().IgroupCreate(ctx, gomock.Any(), "iscsi", "linux").AnyTimes().Return(nil)
			mockAPI.EXPECT().IscsiInitiatorGetDefaultAuth(ctx).AnyTimes().Return(api.IscsiInitiatorAuth{
				SVMName:   "SVM1",
				Initiator: "iqn",
				AuthType:  "none",
			}, nil)
			mockAPI.EXPECT().NetInterfaceGetDataLIFs(ctx, "iscsi").Return(test.dataLIFs, nil)
			mockAPI.EXPECT().EmsAutosupportLog(ctx, "ontap-san", "1", false, "heartbeat", "hostname",
				string(message), 1, "trident", 5).AnyTimes()
			mockAPI.EXPECT().GetSVMUUID().AnyTimes().Return("SVM1-uuid")

			err := driver.Initialize(ctx, test.driverContext, configJSON, getCommonConfig(), secrets, BackendUUID)

			if test.expectedError != "" {
				assert.ErrorContains(t, err, test.expectedError)
				return
			}
			assert.NoError(t, err)
			assert.Equal(t, test.expectedIPs, driver.ips)
		})
	}
}

// TestOntapSanStorageDriverInitialize_WithGCNVConfig_TakesGCNVPath verifies that when API is nil and
// config contains gcnv, Initialize uses the GCNV path and propagates resolver errors.
func TestOntapSanStorageDriverInitialize_WithGCNVConfig_TakesGCNVPath(t *testing.T) {
	const stubErr = "stub: no credentials for GCNV SAN test"
	prev := resolveCredentialsForGCNV
	resolveCredentialsForGCNV = func(_ context.Context, _ *gcpapi.ClientConfig) (*google.Credentials, error) {
		return nil, fmt.Errorf("%s", stubErr)
	}
	defer func() { resolveCredentialsForGCNV = prev }()

	driver := &SANStorageDriver{} // API is nil
	commonConfig := &drivers.CommonStorageDriverConfig{
		Version:           1,
		StorageDriverName: "ontap-san",
		BackendName:       "gcnv-san-backend",
		DriverContext:     tridentconfig.ContextCSI,
		DebugTraceFlags:   debugTraceFlags,
	}
	configJSON := `{
		"version": 1,
		"storageDriverName": "ontap-san",
		"gcnv": {
			"proxyURL": "https://netapp.googleapis.com",
			"projectNumber": "12345",
			"location": "us-central1-a",
			"poolID": "test-pool"
		}
	}`

	err := driver.Initialize(ctx, tridentconfig.ContextCSI, configJSON, commonConfig, map[string]string{}, BackendUUID)

	assert.Error(t, err)
	assert.Contains(t, err.Error(), "GCNV", "expected error from GCNV init path")
	assert.Contains(t, err.Error(), "error resolving GCP credentials", "expected error from stubbed credential resolution")
	assert.Contains(t, err.Error(), stubErr, "expected stub error to propagate")
}

func TestOntapSanStorageDriverInitialize_WithFC(t *testing.T) {
	ctx := context.Background()

	mockAPI, driver := newMockOntapSANDriver(t)
	driver.Config.CommonStorageDriverConfig = nil
	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsREST().AnyTimes().Return(true)
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)
	mockAPI.EXPECT().IsSANOptimized().AnyTimes().Return(false)
	mockAPI.EXPECT().SupportsFeature(ctx, gomock.Any()).AnyTimes().Return(false)

	commonConfig := getCommonConfig()

	configJSON := `
	{
		"version":           1,
		"storageDriverName": "ontap-san",
		"managementLIF":     "127.0.0.1:0",
		"svm":               "SVM1",
		"aggregate":         "data",
		"username":          "dummyuser",
		"sanType":           "fcp",
		"password":          "dummypassword"
	}`
	secrets := map[string]string{
		"clientcertificate": "dummy-certificate",
	}
	driver.telemetry = &Telemetry{
		Plugin: driver.Name(),
		SVM:    "SVM1",
		Driver: driver,
		done:   make(chan struct{}),
	}

	driver.telemetry.TridentVersion = tridentconfig.OrchestratorVersion.String()
	driver.telemetry.TridentBackendUUID = BackendUUID
	message, _ := json.Marshal(driver.GetTelemetry())

	mockAPI.EXPECT().IsSVMDRCapable(ctx).Return(true, nil).AnyTimes()
	mockAPI.EXPECT().GetSVMAggregateNames(ctx).AnyTimes().Return([]string{ONTAPTEST_VSERVER_AGGR_NAME}, nil)
	mockAPI.EXPECT().GetSVMAggregateAttributes(gomock.Any()).AnyTimes().Return(
		map[string]string{ONTAPTEST_VSERVER_AGGR_NAME: "vmdisk"}, nil,
	)
	mockAPI.EXPECT().IgroupCreate(ctx, gomock.Any(), "fcp", "linux").Return(nil)
	mockAPI.EXPECT().NetFcpInterfaceGetDataLIFs(ctx, "fcp").Return([]string{"10:20:30:40:50:60:70:80"}, nil)
	mockAPI.EXPECT().EmsAutosupportLog(ctx, "ontap-san", "1", false, "heartbeat", "hostname",
		string(message), 1, "trident", 5).AnyTimes()
	mockAPI.EXPECT().GetSVMUUID().Return("SVM1-uuid")

	result := driver.Initialize(ctx, "CSI", configJSON, commonConfig, secrets, BackendUUID)

	assert.NoError(t, result, "Ontap SAN storage driver initialization failed")
}

func TestOntapSANStorageDriverInitialize_Failure(t *testing.T) {
	mockAPI, driver := newMockOntapSANDriver(t)
	driver.Config.CommonStorageDriverConfig = nil
	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)
	driver.API = nil // setting driver API nil

	commonConfig := getCommonConfig()

	configJSON := `
	{
		"version":           1,
		"storageDriverName": "ontap-san",
		"managementLIF":     "127.0.0.1:0",
		"svm":               "SVM1",
		"aggregate":         "data",
		"username":          "dummyuser",
		"password":          "dummypassword"
	}`
	secrets := map[string]string{
		"clientcertificate": "dummy-certificate",
	}

	result := driver.Initialize(ctx, "CSI", configJSON, commonConfig, secrets, BackendUUID)

	assert.Error(t, result, "Ontap SAN driver initialization succeeded even with driver API is nil")
	assert.Contains(t, result.Error(), "could not create Data ONTAP API client")
}

func TestOntapSanStorageDriverInitialize_NetInterfaceGetDataLIFsFail(t *testing.T) {
	ctx := context.Background()

	mockAPI, driver := newMockOntapSANDriver(t)
	driver.Config.CommonStorageDriverConfig = nil
	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsREST().AnyTimes().Return(true)
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)
	mockAPI.EXPECT().IsSANOptimized().AnyTimes().Return(false)
	mockAPI.EXPECT().SupportsFeature(ctx, gomock.Any()).AnyTimes().Return(false)

	commonConfig := getCommonConfig()

	configJSON := `
	{
		"version":           1,
		"storageDriverName": "ontap-san",
		"managementLIF":     "127.0.0.1:0",
		"svm":               "SVM1",
		"aggregate":         "data",
		"username":          "dummyuser",
		"password":          "dummypassword"
	}`
	secrets := map[string]string{
		"clientcertificate": "dummy-certificate",
	}
	driver.telemetry = &Telemetry{
		Plugin: driver.Name(),
		SVM:    "SVM1",
		Driver: driver,
		done:   make(chan struct{}),
	}

	driver.telemetry.TridentVersion = tridentconfig.OrchestratorVersion.String()
	driver.telemetry.TridentBackendUUID = BackendUUID
	message, _ := json.Marshal(driver.GetTelemetry())

	mockAPI.EXPECT().IsSVMDRCapable(ctx).Return(true, nil).AnyTimes()
	mockAPI.EXPECT().GetSVMAggregateNames(ctx).AnyTimes().Return([]string{ONTAPTEST_VSERVER_AGGR_NAME}, nil)
	mockAPI.EXPECT().GetSVMAggregateAttributes(gomock.Any()).AnyTimes().Return(
		map[string]string{ONTAPTEST_VSERVER_AGGR_NAME: "vmdisk"}, nil,
	)
	mockAPI.EXPECT().NetInterfaceGetDataLIFs(ctx, "iscsi").
		Return(nil, errors.New("error in getting datalifs"))
	mockAPI.EXPECT().EmsAutosupportLog(ctx, "ontap-san", "1", false, "heartbeat", "hostname",
		string(message), 1, "trident", 5).AnyTimes()

	result := driver.Initialize(ctx, "CSI", configJSON, commonConfig, secrets, BackendUUID)

	assert.Error(t, result, "Ontap SAN driver initialized")
}

func TestOntapSanStorageDriverInitialize_FcpInterfaceGetFail(t *testing.T) {
	ctx := context.Background()

	mockAPI, driver := newMockOntapSANDriver(t)
	driver.Config.CommonStorageDriverConfig = nil
	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsREST().AnyTimes().Return(true)
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)
	mockAPI.EXPECT().IsSANOptimized().AnyTimes().Return(false)
	mockAPI.EXPECT().SupportsFeature(ctx, gomock.Any()).AnyTimes().Return(false)

	commonConfig := getCommonConfig()

	configJSON := `
	{
		"version":           1,
		"storageDriverName": "ontap-san",
		"managementLIF":     "127.0.0.1:0",
		"svm":               "SVM1",
		"aggregate":         "data",
		"username":          "dummyuser",
		"sanType":           "fcp",
		"password":          "dummypassword"
	}`
	secrets := map[string]string{
		"clientcertificate": "dummy-certificate",
	}
	driver.telemetry = &Telemetry{
		Plugin: driver.Name(),
		SVM:    "SVM1",
		Driver: driver,
		done:   make(chan struct{}),
	}

	driver.telemetry.TridentVersion = tridentconfig.OrchestratorVersion.String()
	driver.telemetry.TridentBackendUUID = BackendUUID
	message, _ := json.Marshal(driver.GetTelemetry())

	mockAPI.EXPECT().IsSVMDRCapable(ctx).Return(true, nil).AnyTimes()
	mockAPI.EXPECT().GetSVMAggregateNames(ctx).AnyTimes().Return([]string{ONTAPTEST_VSERVER_AGGR_NAME}, nil)
	mockAPI.EXPECT().GetSVMAggregateAttributes(gomock.Any()).AnyTimes().Return(
		map[string]string{ONTAPTEST_VSERVER_AGGR_NAME: "vmdisk"}, nil,
	)
	mockAPI.EXPECT().NetFcpInterfaceGetDataLIFs(ctx, "fcp").Return(nil, errors.New("error in getting datalifs"))
	mockAPI.EXPECT().EmsAutosupportLog(ctx, "ontap-san", "1", false, "heartbeat", "hostname",
		string(message), 1, "trident", 5).AnyTimes()

	result := driver.Initialize(ctx, "CSI", configJSON, commonConfig, secrets, BackendUUID)

	assert.Error(t, result, "Ontap SAN driver initialized")
}

func TestOntapSANStorageDriverInitialize_StoragePoolFailed(t *testing.T) {
	mockAPI, driver := newMockOntapSANDriver(t)
	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsREST().AnyTimes().Return(true)
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)
	mockAPI.EXPECT().IsSANOptimized().AnyTimes().Return(false)
	mockAPI.EXPECT().SupportsFeature(ctx, gomock.Any()).AnyTimes().Return(false)

	commonConfig := getCommonConfig()

	configJSON := `
	{
		"version":           1,
		"storageDriverName": "ontap-san",
		"managementLIF":     "127.0.0.1:0",
		"svm":               "SVM1",
		"aggregate":         "data",
		"username":          "dummyuser",
		"password":          "dummypassword"
	}`
	secrets := map[string]string{
		"clientcertificate": "dummy-certificate",
	}

	tests := []struct {
		name          string
		mocks         func(mockAPI *mockapi.MockOntapAPI)
		wantErr       assert.ErrorAssertionFunc
		assertMessage string
	}{
		{
			name: "AggregatesNotFound",
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().NetInterfaceGetDataLIFs(ctx, "iscsi").Return(upDataLIFs("1.1.1.1"), nil)
				mockAPI.EXPECT().GetSVMAggregateNames(ctx).Return(nil, errors.New("aggregates not found"))
			},
			wantErr:       assert.NoError,
			assertMessage: "Get the ONTAP SAN storage pool aggregates",
		},
		{
			name: "AggregatesListEmpty",
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().NetInterfaceGetDataLIFs(ctx, "iscsi").Return(upDataLIFs("1.1.1.1"), nil)
				mockAPI.EXPECT().GetSVMAggregateNames(ctx).Return([]string{}, nil)
			},
			wantErr:       assert.NoError,
			assertMessage: "Get the ONTAP SAN storage pool aggregates",
		},
		{
			name: "AggregatesIpListEmpty",
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().NetInterfaceGetDataLIFs(ctx, "iscsi").Return(upDataLIFs(), nil)
			},
			wantErr:       assert.NoError,
			assertMessage: "Get the ips of ONTAP SAN storage pool aggregates",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			driver.Config.CommonStorageDriverConfig = nil
			test.mocks(mockAPI)
			mockAPI.EXPECT().IsSVMDRCapable(ctx).Return(true, nil).AnyTimes()
			mockAPI.EXPECT().IsDisaggregated().Return(false).AnyTimes()

			result := initializeWithTelemetryCleanup(t, driver, ctx, "CSI", configJSON, commonConfig, secrets, BackendUUID)

			assert.Error(t, result, test.assertMessage)
		})
	}
}

func TestOntapSANStorageDriverInitializeStoragePools_NameTemplatesAndLabels(t *testing.T) {
	ctx := context.Background()

	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)

	d := newTestOntapSANDriver(ONTAPTEST_LOCALHOST, "0", ONTAPTEST_VSERVER_AGGR_NAME, true, nil, mockAPI)
	d.API = mockAPI
	d.ips = []string{"127.0.0.1"}

	defer mockCtrl.Finish()

	mockAPI.EXPECT().EmsAutosupportLog(gomock.Any(), gomock.Any(), "1", false, "heartbeat",
		gomock.Any(), gomock.Any(), 1, "trident", 5).AnyTimes()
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

	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)
	mockAPI.EXPECT().GetSVMAggregateNames(gomock.Any()).AnyTimes().Return([]string{ONTAPTEST_VSERVER_AGGR_NAME}, nil)
	mockAPI.EXPECT().GetSVMAggregateAttributes(gomock.Any()).AnyTimes().Return(
		map[string]string{ONTAPTEST_VSERVER_AGGR_NAME: "vmdisk"}, nil,
	)

	volume := storage.VolumeConfig{Name: "newVolume", Namespace: "testNamespace", StorageClass: "testSC"}
	templateData := make(map[string]interface{})
	templateData["volume"] = volume

	cases := []struct {
		testName                    string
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
			"san-backend",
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
			"san-backend",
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
			"san-backend",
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
			"san-backend",
			"Base label is not set correctly",
			"Virtual pool label is not set correctly",
			"volume name is not set correctly",
			"volume name is not set correctly",
		}, // base and virtual labels
	}

	for _, c := range cases {
		t.Run(c.testName, func(t *testing.T) {
			d.Config.Labels = c.physicalPoolLabels
			d.Config.NameTemplate = c.physicalNameTemplate
			d.Config.Storage[0].Labels = c.virtualPoolLabels
			d.Config.Storage[0].NameTemplate = c.virtualNameTemplate
			managedPool, physicalPools, virtualPools, err := InitializeStoragePoolsCommon(ctx, d, poolAttributes,
				c.backendName)
			assert.NoError(t, err, "Error is not nil")

			label, err := managedPool.GetTemplatizedLabelsJSON(ctx, "provisioning", 1023, templateData)
			assert.NoError(t, err, "Error is not nil")
			assert.Equal(t, c.physicalExpected, label, c.physicalErrorMessage)

			physicalPool := physicalPools["data"]
			label, err = physicalPool.GetTemplatizedLabelsJSON(ctx, "provisioning", 1023, templateData)
			assert.NoError(t, err, "Error is not nil")
			assert.Equal(t, c.physicalExpected, label, c.physicalErrorMessage)

			d.CreatePrepare(ctx, &volume, physicalPool)
			assert.Equal(t, volume.InternalName, c.volumeNamePhysicalExpected, c.physicalVolNameErrorMessage)

			virtualPool := virtualPools["san-backend_pool_0"]
			label, err = virtualPool.GetTemplatizedLabelsJSON(ctx, "provisioning", 1023, templateData)
			assert.NoError(t, err, "Error is not nil")
			assert.Equal(t, c.virtualExpected, label, c.virtualErrorMessage)

			d.CreatePrepare(ctx, &volume, virtualPool)
			assert.Equal(t, volume.InternalName, c.volumeNameVirtualExpected, c.virtualVolNameErrorMessage)
		})
	}
}

func getOntapSANStorageDriverConfigJson() ([]byte, error) {
	commonConfig := getCommonConfig()
	commonConfig.StoragePrefix = new("Test_")

	ontapStorageDriverConfig := drivers.OntapStorageDriverConfig{
		CommonStorageDriverConfig: commonConfig,
		ManagementLIF:             "127.0.0.1:0",
		SVM:                       "SVM1",
		Aggregate:                 "data",
		Username:                  "dummyuser",
		Password:                  "dummypassword",
		Storage:                   nil,
		ReplicationPolicy:         "fake-rep-policy",
		IgroupName:                "igroup1",
	}

	return json.Marshal(ontapStorageDriverConfig)
}

func TestOntapSANStorageDriverInitialize_ValidationFailed(t *testing.T) {
	mockAPI, driver := newMockOntapSANDriver(t)
	driver.Config.CommonStorageDriverConfig = nil
	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsREST().AnyTimes().Return(true)
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)
	mockAPI.EXPECT().IsSANOptimized().AnyTimes().Return(false)
	mockAPI.EXPECT().SupportsFeature(ctx, gomock.Any()).AnyTimes().Return(false)

	commonConfig := getCommonConfig()

	secrets := map[string]string{
		"clientcertificate": "dummy-certificate",
	}

	configJSON, _ := getOntapSANStorageDriverConfigJson()
	mockAPI.EXPECT().IsSVMDRCapable(ctx).Return(true, nil).AnyTimes()
	mockAPI.EXPECT().SupportsFeature(ctx, gomock.Any()).AnyTimes().Return(true) // feature not supported
	mockAPI.EXPECT().GetSVMAggregateNames(ctx).AnyTimes().Return([]string{ONTAPTEST_VSERVER_AGGR_NAME}, nil)
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)
	mockAPI.EXPECT().GetSVMAggregateAttributes(gomock.Any()).AnyTimes().Return(
		map[string]string{ONTAPTEST_VSERVER_AGGR_NAME: "vmdisk"}, nil,
	)
	mockAPI.EXPECT().NetInterfaceGetDataLIFs(ctx, "iscsi").Return(upDataLIFs("1.1.1.1"), nil)
	mockAPI.EXPECT().SnapmirrorPolicyGet(ctx, gomock.Any()).Return(nil,
		errors.New("failed to validate replication policy"))
	mockAPI.EXPECT().IgroupDestroy(ctx, "igroup1").Return(errors.New("igroup not found"))

	result := driver.Initialize(ctx, tridentconfig.ContextCSI, string(configJSON), commonConfig, secrets, BackendUUID)

	assert.Error(t, result,
		"SAN driver initialization succeeded even with ONTAP version does not support")
	assert.Contains(t, result.Error(), "failed to validate replication policy")
}

func TestOntapSANStorageDriverInitialized(t *testing.T) {
	mockAPI, driver := newMockOntapSANDriver(t)
	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)

	driver.initialized = true
	result := driver.Initialized()
	assert.Equal(t, true, result, "Incorrect initialization status")

	driver.initialized = false
	result = driver.Initialized()
	assert.Equal(t, false, result, "Incorrect initialization status")
}

func TestOntapSantorageDriverVolumeCanSnapshot(t *testing.T) {
	_, driver := newMockOntapSANDriver(t)
	result := driver.CanSnapshot(ctx, nil, nil)
	assert.NoError(t, result, "failed to check that snapshot is supported")
}

func TestOntapSANStorageDriverGetCommonConfig(t *testing.T) {
	mockAPI, driver := newMockOntapSANDriver(t)
	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)

	commonConfig := getCommonConfig()

	driver.Config.CommonStorageDriverConfig = commonConfig

	config := driver.GetCommonConfig(ctx)

	assert.Equal(t, commonConfig.StorageDriverName, config.StorageDriverName)
	assert.Equal(t, commonConfig.BackendName, config.BackendName)
}

func TestOntapSANStorageDriverEstablishMirror(t *testing.T) {
	mockAPI, driver := newMockOntapSANDriver(t)
	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)

	commonConfig := getCommonConfig()

	driver.Config.CommonStorageDriverConfig = commonConfig
	driver.Config.ReplicationSchedule = "none"
	driver.Config.ReplicationPolicy = "fake-rep-policy"

	volume := api.Volume{
		Name:           "vol1",
		Comment:        "",
		SnapshotPolicy: "none",
		DPVolume:       true,
	}

	snapmirrorPolicy := api.SnapmirrorPolicy{
		Type: api.SnapmirrorPolicyZAPITypeAsync, CopyAllSnapshots: true,
	}
	mockAPI.EXPECT().SnapmirrorPolicyGet(ctx, gomock.Any()).Return(&snapmirrorPolicy, nil)
	mockAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Return(&volume, nil)
	mockAPI.EXPECT().SnapmirrorGet(ctx, gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(
		&api.Snapmirror{State: api.SnapmirrorStateSynchronizing}, nil)

	err := driver.EstablishMirror(ctx, "trident-pvc-1234", "svm1:vol1",
		"", "")

	assert.NoError(t, err, "Failed to established the snapshot mirror")
}

func TestOntapSANStorageDriverEstablishMirror_Failure(t *testing.T) {
	mockAPI, driver := newMockOntapSANDriver(t)
	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)

	commonConfig := getCommonConfig()

	driver.Config.CommonStorageDriverConfig = commonConfig
	driver.Config.ReplicationSchedule = "none"
	driver.Config.ReplicationPolicy = "fake-rep-policy"

	volume := api.Volume{
		Name:           "vol1",
		Comment:        "",
		SnapshotPolicy: "none",
		DPVolume:       true,
	}

	tests := []struct {
		name          string
		mocks         func(mockAPI *mockapi.MockOntapAPI)
		wantErr       assert.ErrorAssertionFunc
		assertMessage string
	}{
		{
			name: "ReplicationPolicyValidation_Fail",
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().SnapmirrorPolicyGet(ctx, gomock.Any()).Times(2).Return(nil,
					errors.New("snap mirror fail"))
				mockAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Return(&volume, nil)
				mockAPI.EXPECT().SnapmirrorGet(ctx, gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(
					&api.Snapmirror{State: api.SnapmirrorStateSynchronizing}, nil)
			},
			wantErr:       assert.NoError,
			assertMessage: "Validate the replication policy for establish mirror",
		},
		{
			name: "validateReplicationSchedule_Fail",
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				snapmirrorPolicy := api.SnapmirrorPolicy{
					Type: api.SnapmirrorPolicyZAPITypeAsync, CopyAllSnapshots: true,
				}
				mockAPI.EXPECT().SnapmirrorPolicyGet(ctx, gomock.Any()).Return(&snapmirrorPolicy, nil)
				mockAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Return(&volume, nil)
				mockAPI.EXPECT().SnapmirrorGet(ctx, gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(
					&api.Snapmirror{State: api.SnapmirrorStateSynchronizing}, nil)
				mockAPI.EXPECT().JobScheduleExists(ctx, "none").Return(false, errors.New("job failed"))
			},
			wantErr:       assert.NoError,
			assertMessage: "Validate the replication schedule for establish mirror",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			test.mocks(mockAPI)

			err := driver.EstablishMirror(ctx, "trident-pvc-1234", "svm1:vol1", "", "none")
			if !test.wantErr(t, err, test.assertMessage) {
				return
			}
		})
	}
}

func TestOntapSANStorageDriverReestablishMirror(t *testing.T) {
	mockAPI, driver := newMockOntapSANDriver(t)
	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)

	commonConfig := getCommonConfig()

	driver.Config.CommonStorageDriverConfig = commonConfig
	driver.Config.ReplicationSchedule = "none"
	driver.Config.ReplicationPolicy = "fake-rep-policy"

	snapmirrorPolicy := api.SnapmirrorPolicy{
		Type: api.SnapmirrorPolicyZAPITypeAsync, CopyAllSnapshots: true,
	}
	mockAPI.EXPECT().SnapmirrorPolicyGet(ctx, gomock.Any()).Return(&snapmirrorPolicy, nil)
	mockAPI.EXPECT().SnapmirrorGet(ctx, gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(
		&api.Snapmirror{State: api.SnapmirrorStateSynchronizing}, nil)

	err := driver.ReestablishMirror(ctx, "trident-pvc-1234", "svm1:vol1", "", "")

	assert.NoError(t, err, "Failed to reestablished the snapshot mirror")
}

func TestOntapSANStorageDriverReestablishMirror_Failure(t *testing.T) {
	mockAPI, driver := newMockOntapSANDriver(t)
	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)

	commonConfig := getCommonConfig()

	driver.Config.CommonStorageDriverConfig = commonConfig
	driver.Config.ReplicationSchedule = "none"
	driver.Config.ReplicationPolicy = "fake-rep-policy"

	tests := []struct {
		name          string
		mocks         func(mockAPI *mockapi.MockOntapAPI)
		wantErr       assert.ErrorAssertionFunc
		assertMessage string
	}{
		{
			name: "ReplicationPolicyValidation_Fail",
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().SnapmirrorPolicyGet(ctx, gomock.Any()).Times(2).Return(
					nil, errors.New("snap mirror fail"))
				mockAPI.EXPECT().SnapmirrorGet(ctx, gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(
					&api.Snapmirror{State: api.SnapmirrorStateSynchronizing}, nil)
			},
			wantErr:       assert.NoError,
			assertMessage: "Validate the replication policy for reestablish mirror",
		},
		{
			name: "validateReplicationSchedule_Fail",
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				snapmirrorPolicy := api.SnapmirrorPolicy{
					Type: api.SnapmirrorPolicyZAPITypeAsync, CopyAllSnapshots: true,
				}
				mockAPI.EXPECT().SnapmirrorPolicyGet(ctx, gomock.Any()).Return(&snapmirrorPolicy, nil)
				mockAPI.EXPECT().SnapmirrorGet(ctx, gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(
					&api.Snapmirror{State: api.SnapmirrorStateSynchronizing}, nil)
				mockAPI.EXPECT().JobScheduleExists(ctx, "none").Return(false, errors.New("job failed"))
			},
			wantErr:       assert.NoError,
			assertMessage: "Validate the replication schedule for establish mirror",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			test.mocks(mockAPI)

			err := driver.ReestablishMirror(ctx, "trident-pvc-1234", "svm1:vol1", "", "none")

			if !test.wantErr(t, err, test.assertMessage) {
				return
			}
		})
	}
}

func TestOntapSANStorageDriverPromoteMirror(t *testing.T) {
	mockAPI, driver := newMockOntapSANDriver(t)
	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)

	driver.Config.ReplicationSchedule = "none"
	driver.Config.ReplicationPolicy = "fake-rep-policy"

	snapmirrorPolicy := api.SnapmirrorPolicy{
		Type: api.SnapmirrorPolicyZAPITypeAsync, CopyAllSnapshots: true,
	}
	mockAPI.EXPECT().SnapmirrorPolicyGet(ctx, gomock.Any()).Return(&snapmirrorPolicy, nil)
	mockAPI.EXPECT().SnapmirrorGet(ctx, gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(
		&api.Snapmirror{State: api.SnapmirrorStateSynchronizing}, nil)
	mockAPI.EXPECT().VolumeSnapshotInfo(ctx,
		"snapshot-a", "volume-a").Return(
		api.Snapshot{Name: "snapshot-1", CreateTime: "1"},
		nil)

	mirror, err := driver.PromoteMirror(ctx, "volume-a",
		"svm1:vol1", "volume-a/snapshot-a")

	assert.NoError(t, err, "Failed to promote the snapshot mirror")
	assert.Equal(t, true, mirror)
}

func TestOntapSANStorageDriverGetMirrorStatus(t *testing.T) {
	mockAPI, driver := newMockOntapSANDriver(t)
	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)

	driver.Config.ReplicationSchedule = "none"
	driver.Config.ReplicationPolicy = "fake-rep-policy"

	mockAPI.EXPECT().SnapmirrorGet(ctx, gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(
		&api.Snapmirror{State: api.SnapmirrorStateSynchronizing}, nil)

	mirror, err := driver.GetMirrorStatus(ctx, "volume-a", "svm1:vol1")

	assert.NoError(t, err, "Failed to get the snapshot mirror status")
	assert.Equal(t, "establishing", mirror)
}

func TestOntapSANStorageDriverReleaseMirror(t *testing.T) {
	mockAPI, driver := newMockOntapSANDriver(t)
	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)

	mockAPI.EXPECT().SnapmirrorRelease(ctx, "volume-a", "SVM1")

	err := driver.ReleaseMirror(ctx, "volume-a")

	assert.NoError(t, err, "release mirror should not return an error")
}

func TestOntapSANStorageDriverGetReplicationDetails(t *testing.T) {
	mockAPI, driver := newMockOntapSANDriver(t)
	ctx := context.Background()

	mockAPI.EXPECT().SnapmirrorGet(ctx, "volume-a", "SVM1", "volume-a", "svm-1").Times(1).
		Return(&api.Snapmirror{ReplicationPolicy: "MirrorAllSnapshots", ReplicationSchedule: "1min"}, nil)

	policy, schedule, SVMName, err := driver.GetReplicationDetails(ctx, "volume-a", "svm-1:volume-a")

	assert.Equal(t, "MirrorAllSnapshots", policy, "policy should match what snapmirror returns")
	assert.Equal(t, "1min", schedule, "schedule should match what snapmirror returns")
	assert.Equal(t, "SVM1", SVMName, "SVM name should match")
	assert.NoError(t, err, "get replication details should not return an error")
}

func TestOntapSANStorageDriverUpdateMirror(t *testing.T) {
	mockAPI, driver := newMockOntapSANDriver(t)
	ctx := context.Background()

	tests := []struct {
		name          string
		mocks         func(mockAPI *mockapi.MockOntapAPI)
		wantErr       assert.ErrorAssertionFunc
		assertMessage string
	}{
		{
			name: "SnapmirrorUpdate_success",
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().SnapmirrorUpdate(ctx, "trident-pvc-1234", "trident-pvc-1234-snap").Return(nil)
			},
			wantErr:       assert.Error,
			assertMessage: "Snap mirror update failed",
		},
		{
			name: "SnapmirrorUpdate_fail",
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().SnapmirrorUpdate(ctx, "trident-pvc-1234", "trident-pvc-1234-snap").Return(
					errors.New("snapmirror update failed"))
			},
			wantErr:       assert.Error,
			assertMessage: "Snap mirror updated",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			test.mocks(mockAPI)

			err := driver.UpdateMirror(ctx, "trident-pvc-1234", "trident-pvc-1234-snap")

			if !test.wantErr(t, err, test.assertMessage) {
				return
			}
		})
	}
}

func TestOntapSANStorageDriverCheckMirrorTransferState(t *testing.T) {
	mockAPI, driver := newMockOntapSANDriver(t)
	ctx := context.Background()

	transferTime := "2023-06-01T10:15:36-04:00"
	transferFormat := "2006-01-02T15:04:05-07:00"
	endTime, _ := time.Parse(transferFormat, transferTime)
	endTransferTime = endTime.UTC()

	tests := []struct {
		name          string
		mocks         func(mockAPI *mockapi.MockOntapAPI)
		wantErr       assert.ErrorAssertionFunc
		assertMessage string
	}{
		{
			name: "CheckMirrorTransferState_success",
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().SnapmirrorGet(ctx, "trident-pvc-1234", "SVM1", "", "").
					Return(&api.Snapmirror{
						RelationshipStatus: api.SnapmirrorStatusSuccess,
						IsHealthy:          true,
						EndTransferTime:    &endTransferTime,
					}, nil)
			},
			wantErr:       assert.NoError,
			assertMessage: "Mirror transfer state is failed",
		},
		{
			name: "CheckMirrorTransferState_fail",
			mocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().SnapmirrorGet(ctx, "trident-pvc-1234", "SVM1", "", "").
					Return(&api.Snapmirror{
						RelationshipStatus: api.SnapmirrorStatusFailed,
						UnhealthyReason:    "transfer failed",
						EndTransferTime:    nil,
					}, nil)
			},
			wantErr:       assert.Error,
			assertMessage: "Mirror transfer state is success",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			test.mocks(mockAPI)

			endTransferTime, err := driver.CheckMirrorTransferState(ctx, "trident-pvc-1234")

			if !test.wantErr(t, err, test.assertMessage) {
				return
			}
			if endTransferTime != nil {
				assert.Equal(t, endTransferTime.String(), endTransferTime.String())
			}
		})
	}
}

func TestOntapSANStorageDriverEnablePublishEnforcement(t *testing.T) {
	ctx := context.Background()
	mockAPI, driver := newMockOntapSANDriver(t)

	volName := "trident_pvc_63a8ea3d_4213_4753_8b38_2da69c178ed0"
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
	mockAPI.EXPECT().LunListIgroupsMapped(ctx, gomock.Any()).Return(nil, nil)

	err := driver.EnablePublishEnforcement(ctx, volume)

	assert.NoError(t, err, "Failed to enable publish enforcement")
	assert.True(t, volume.Config.AccessInfo.PublishEnforcement)
	assert.Equal(t, int32(-1), volume.Config.AccessInfo.IscsiAccessInfo.IscsiLunNumber)
}

func TestOntapSANStorageDriverCanEnablePublishEnforcement(t *testing.T) {
	_, driver := newMockOntapSANDriver(t)
	enforcement := driver.CanEnablePublishEnforcement()

	assert.Equal(t, true, enforcement)
}

func TestOntapSANStorageDriverGetChapInfo(t *testing.T) {
	ctx := context.Background()
	_, driver := newMockOntapSANDriver(t)

	driver.Config = drivers.OntapStorageDriverConfig{
		UseCHAP:                   true,
		ChapUsername:              "foo",
		ChapInitiatorSecret:       "bar",
		ChapTargetUsername:        "baz",
		ChapTargetInitiatorSecret: "biz",
	}

	iscsiChapInfo, err := driver.GetChapInfo(ctx, "", "")

	assert.NoError(t, err, "Failed to get the chap info")
	assert.Equal(t, driver.Config.UseCHAP, iscsiChapInfo.UseCHAP)
	assert.Equal(t, driver.Config.ChapUsername, iscsiChapInfo.IscsiUsername)
	assert.Equal(t, driver.Config.ChapInitiatorSecret, iscsiChapInfo.IscsiInitiatorSecret)
	assert.Equal(t, driver.Config.ChapTargetUsername, iscsiChapInfo.IscsiTargetUsername)
	assert.Equal(t, driver.Config.ChapTargetInitiatorSecret, iscsiChapInfo.IscsiTargetSecret)
}

func TestOntapSANStorageDriverGetProtocol(t *testing.T) {
	ctx := context.Background()
	_, driver := newMockOntapSANDriver(t)
	protocol := driver.GetProtocol(ctx)

	assert.Equal(t, tridentconfig.Block, protocol)
}

func TestOntapSANStorageDriverStoreConfig(t *testing.T) {
	ctx := context.Background()
	_, driver := newMockOntapSANDriver(t)
	commonConfig := getCommonConfig()

	driver.Config.CommonStorageDriverConfig = commonConfig
	persistentStorageBackendConfig := storage.PersistentStorageBackendConfig{}

	driver.StoreConfig(ctx, &persistentStorageBackendConfig)

	assert.Equal(t, driver.Config.StorageDriverName, persistentStorageBackendConfig.OntapConfig.StorageDriverName)
}

func TestOntapSANStorageDriverStoreConfig_AutosizePolicy(t *testing.T) {
	autosizeConfig := &drivers.OntapAutosizeConfig{
		Mode:                 api.VolumeAutosizeModeGrow,
		GrowThresholdPercent: new(85),
		MaximumSize:          "120%",
	}
	driver := &SANStorageDriver{Config: drivers.OntapStorageDriverConfig{
		CommonStorageDriverConfig: &drivers.CommonStorageDriverConfig{},
		OntapAutosizePolicy:       autosizeConfig,
	}}
	persistent := &storage.PersistentStorageBackendConfig{}

	driver.StoreConfig(ctx, persistent)

	if assert.NotNil(t, persistent.OntapConfig) {
		assert.Equal(t, autosizeConfig, persistent.OntapConfig.OntapAutosizePolicy)
	}
}

func TestOntapSanVolumeGetSnapshot(t *testing.T) {
	ctx := context.Background()

	mockAPI, driver := newMockOntapSANDriver(t)
	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)

	snapshotConfig := &storage.SnapshotConfig{
		InternalName:       "trident-pvc-1234_snap",
		VolumeInternalName: "trident-pvc-1234",
		VolumeName:         "vol1",
	}

	mockAPI.EXPECT().LunSize(ctx, "/vol/trident-pvc-1234/lun0").Return(1073741824, nil)
	mockAPI.EXPECT().VolumeSnapshotInfo(ctx,
		snapshotConfig.InternalName, snapshotConfig.VolumeInternalName).Return(
		api.Snapshot{
			CreateTime: "time",
			Name:       snapshotConfig.InternalName,
		},
		nil)

	snapshot, err := driver.GetSnapshot(ctx, snapshotConfig, new(getVolumeConfig()))

	assert.NoError(t, err, "Failed to get a snaphot")
	assert.Equal(t, "vol1", snapshot.Config.VolumeName)
	assert.Equal(t, "trident-pvc-1234_snap", snapshot.Config.InternalName)
}

func TestOntapSanVolumeGetSnapshots(t *testing.T) {
	ctx := context.Background()

	mockAPI, driver := newMockOntapSANDriver(t)
	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)

	snapshots := api.Snapshots{}
	snapshots = append(snapshots, api.Snapshot{
		CreateTime: "time",
		Name:       "trident-pvc-1234_snap",
	})

	mockAPI.EXPECT().LunSize(ctx, "/vol/trident-pvc-1234/lun0").Return(1073741824, nil)
	mockAPI.EXPECT().VolumeSnapshotList(ctx, "trident-pvc-1234").Return(snapshots, nil)

	snapshot, err := driver.GetSnapshots(ctx, new(getVolumeConfig()))

	assert.NoError(t, err, "Failed to get a snaphot list")
	assert.Equal(t, "vol1", snapshot[0].Config.VolumeName)
	assert.Equal(t, "trident-pvc-1234_snap", snapshot[0].Config.InternalName)
}

func TestOntapSanVolumeCreatePrepare_EnablePublishEnforcement(t *testing.T) {
	ctx := context.Background()

	mockAPI, driver := newMockOntapSANDriver(t)
	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)

	volConfig := getVolumeConfig()
	volConfig.ImportNotManaged = false
	pool := storage.NewStoragePool(nil, "dummyPool")

	commonConfig := getCommonConfig()

	driver.Config.CommonStorageDriverConfig = commonConfig

	restoreOnCleanup(t, &tridentconfig.CurrentDriverContext)
	tridentconfig.CurrentDriverContext = tridentconfig.ContextCSI

	driver.CreatePrepare(ctx, &volConfig, pool)
	assert.Equal(t, true, volConfig.AccessInfo.PublishEnforcement)
}

func TestOntapSanVolumeValidate(t *testing.T) {
	ctx := context.Background()

	mockAPI, driver := newMockOntapSANDriver(t)
	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)

	commonConfig := getCommonConfig()
	commonConfig.StoragePrefix = new("trident_")

	ips := []string{"1.1.1.1", "2.2.2.2", "3.3.3.3", "4.4.4.4", "5.5.5.5", "6.6.6.6", "::1", "127.0.0.1"}

	config := drivers.OntapStorageDriverConfig{
		CommonStorageDriverConfig: commonConfig,
		AutoExportPolicy:          true,
		UseCHAP:                   true,
		DataLIF:                   "1.1.1.1",
	}

	driver.Config = config
	driver.ips = ips

	driver.Config.CommonStorageDriverConfig = commonConfig

	err := driver.validate(ctx)
	assert.NoError(t, err, "Failed to validate ONTAP SAN driver configuration")
}

func TestOntapSanVolumeValidate_ValidateSANDriver(t *testing.T) {
	ctx := context.Background()

	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)

	mockAPI.EXPECT().EmsAutosupportLog(gomock.Any(), gomock.Any(), "1", false, "heartbeat",
		gomock.Any(), gomock.Any(), 1, "trident", 5).AnyTimes()
	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)

	driver := newTestOntapSANDriver(ONTAPTEST_LOCALHOST, "0", ONTAPTEST_VSERVER_AGGR_NAME, true, nil, mockAPI)
	driver.API = mockAPI

	commonConfig := getCommonConfig()
	commonConfig.StoragePrefix = new("trident&#")
	commonConfig.DriverContext = tridentconfig.ContextDocker

	ips := []string{"1.1.1.1", "2.2.2.2", "3.3.3.3", "4.4.4.4", "5.5.5.5", "6.6.6.6", "::1", "127.0.0.1"}

	config := drivers.OntapStorageDriverConfig{
		CommonStorageDriverConfig: commonConfig,
		AutoExportPolicy:          true,
		UseCHAP:                   true,
		DataLIF:                   "1.1.1.1",
	}

	driver.Config = config
	driver.ips = ips

	driver.Config.CommonStorageDriverConfig = commonConfig

	err := driver.validate(ctx)
	assert.Error(t, err, "Validate the ONTAP SAN driver")
}

func TestOntapSanVolumeValidate_ValidateStoragePrefix(t *testing.T) {
	ctx := context.Background()

	mockAPI, driver := newMockOntapSANDriver(t)
	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)

	commonConfig := getCommonConfig()
	commonConfig.StoragePrefix = new("trident&#")

	ips := []string{"1.1.1.1", "2.2.2.2", "3.3.3.3", "4.4.4.4", "5.5.5.5", "6.6.6.6", "::1", "127.0.0.1"}

	config := drivers.OntapStorageDriverConfig{
		CommonStorageDriverConfig: commonConfig,
		AutoExportPolicy:          true,
		UseCHAP:                   true,
		DataLIF:                   "1.1.1.1",
	}

	driver.Config = config
	driver.ips = ips

	driver.Config.CommonStorageDriverConfig = commonConfig

	err := driver.validate(ctx)
	assert.Error(t, err, "Validate the ONTAP SAN storage prefix")
}

func TestOntapSanVolumeValidate_ValidateStoragePools(t *testing.T) {
	ctx := context.Background()

	mockAPI, driver := newMockOntapSANDriver(t)
	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)

	commonConfig := getCommonConfig()
	commonConfig.StoragePrefix = new("trident_")

	ips := []string{"1.1.1.1", "2.2.2.2", "3.3.3.3", "4.4.4.4", "5.5.5.5", "6.6.6.6", "::1", "127.0.0.1"}

	config := drivers.OntapStorageDriverConfig{
		CommonStorageDriverConfig: commonConfig,
		AutoExportPolicy:          true,
		UseCHAP:                   true,
		DataLIF:                   "1.1.1.1",
	}

	driver.Config = config
	driver.ips = ips

	physicalPools := map[string]storage.Pool{}
	virtualPools := map[string]storage.Pool{"test": getValidOntapNASPool()}
	driver.virtualPools = virtualPools
	driver.physicalPools = physicalPools
	driver.virtualPools["test"].InternalAttributes()[SecurityStyle] = "invalidValue"

	driver.Config.CommonStorageDriverConfig = commonConfig

	err := driver.validate(ctx)
	assert.Error(t, err, "Unexpected error")
}

func TestOntapSanStorageDriverVolumeRestoreSnapshot(t *testing.T) {
	mockAPI, driver := newMockOntapSANDriver(t)
	volConfig := &storage.VolumeConfig{
		Size:         "1g",
		Encryption:   "false",
		FileSystem:   "nfs",
		InternalName: "vol1",
	}

	snapConfig := &storage.SnapshotConfig{
		InternalName:       "snap1",
		VolumeInternalName: "vol1",
	}

	mockAPI.EXPECT().SnapshotRestoreVolume(ctx, "snap1", "vol1").Return(nil)

	result := driver.RestoreSnapshot(ctx, snapConfig, volConfig)

	assert.NoError(t, result)
}

func TestOntapSanStorageDriverVolumeRestoreSnapshot_Failure(t *testing.T) {
	mockAPI, driver := newMockOntapSANDriver(t)

	volConfig := &storage.VolumeConfig{
		Size:         "1g",
		Encryption:   "false",
		FileSystem:   "nfs",
		InternalName: "vol1",
	}

	snapConfig := &storage.SnapshotConfig{
		InternalName:       "snap1",
		VolumeInternalName: "vol1",
	}

	mockAPI.EXPECT().SnapshotRestoreVolume(ctx, "snap1", "vol1").Return(errors.New("failed to restore volume"))

	result := driver.RestoreSnapshot(ctx, snapConfig, volConfig)

	assert.Error(t, result)
}

func TestOntapSan_CreateVolumeGroupSnapshot(t *testing.T) {
	ctx := context.Background()

	mockAPI, driver := newMockOntapSANDriver(t)
	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)

	groupSnapshotConfig := &storage.GroupSnapshotConfig{
		Name:         "groupsnapshot-1234",
		InternalName: "groupsnapshot-1234",
		VolumeNames:  []string{"vol1", "vol2"},
	}
	storageVols := storage.GroupSnapshotTargetVolumes{
		"trident_vol1": {
			"vol1": &storage.VolumeConfig{Name: "vol1"},
		},
		"trident_vol2": {
			"vol2": &storage.VolumeConfig{Name: "vol2"},
		},
	}
	targetInfo := &storage.GroupSnapshotTargetInfo{
		StorageType:    "unified",
		StorageUUID:    "12345",
		StorageVolumes: storageVols,
	}
	storageVolNames := []string{"trident_vol1", "trident_vol2"}
	snapName, _ := storage.ConvertGroupSnapshotID(groupSnapshotConfig.Name)

	mockAPI.EXPECT().ConsistencyGroupSnapshot(ctx, snapName, gomock.InAnyOrder(storageVolNames)).Return(nil).Times(1)

	err := driver.CreateGroupSnapshot(ctx, groupSnapshotConfig, targetInfo)
	assert.NoError(t, err, "Group snapshot creation failed")
}

func TestOntapSanStorageDriver_ProcessVolumeGroupSnapshot(t *testing.T) {
	ctx := context.Background()

	mockAPI, driver := newMockOntapSANDriver(t)
	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)

	groupSnapshotConfig := &storage.GroupSnapshotConfig{
		Name:         "groupsnapshot-1234",
		InternalName: "groupsnapshot-1234",
		VolumeNames:  []string{"vol1", "vol2"},
	}
	storageVols := []*storage.VolumeConfig{
		{Name: "vol1"},
		{Name: "vol2"},
	}
	snapName, _ := storage.ConvertGroupSnapshotID(groupSnapshotConfig.Name)
	snapInfoResult := api.Snapshot{CreateTime: "1"}
	size := 1073741824

	mockAPI.EXPECT().VolumeSnapshotInfo(ctx, snapName, gomock.Any()).Return(snapInfoResult, nil).Times(2)
	mockAPI.EXPECT().LunSize(ctx, gomock.Any()).Return(1073741824, nil).Times(2)

	snaps, err := driver.ProcessGroupSnapshot(ctx, groupSnapshotConfig, storageVols)
	assert.NoError(t, err, "Group snapshot processing failed")
	assert.NotNil(t, snaps, "Grouped snapshot extraction failed")
	for _, snap := range snaps {
		assert.Equal(t, snapName, snap.Config.Name)
		assert.Equal(t, int64(size), snap.SizeBytes)
	}
}

func TestOntapSan_GetGroupSnapshotTarget(t *testing.T) {
	ctx := context.Background()

	mockAPI, driver := newMockOntapSANDriver(t)
	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)

	volumeConfigs := []*storage.VolumeConfig{
		{
			Name:         "vol1",
			InternalName: "trident_vol1",
		},
		{
			Name:         "vol2",
			InternalName: "trident_vol2",
		},
	}

	storageVols := storage.GroupSnapshotTargetVolumes{
		"trident_vol1": {
			"vol1": &storage.VolumeConfig{Name: "vol1", InternalName: "trident_vol1"},
		},
		"trident_vol2": {
			"vol2": &storage.VolumeConfig{Name: "vol2", InternalName: "trident_vol2"},
		},
	}
	expectedTargetInfo := &storage.GroupSnapshotTargetInfo{
		StorageType:    "Unified",
		StorageUUID:    "12345",
		StorageVolumes: storageVols,
	}

	mockAPI.EXPECT().GetSVMUUID().Return("12345").Times(1)
	mockAPI.EXPECT().VolumeExists(ctx, gomock.Any()).Return(true, nil).Times(2)

	targetInfo, err := driver.GetGroupSnapshotTarget(ctx, volumeConfigs)

	assert.Equal(t, targetInfo, expectedTargetInfo)
	assert.NoError(t, err, "Volume group target failed")
}

// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
// Core Driver Functions Tests
// ////////////////////////////////////////////////////////////////////////////////////////////////////////////

func TestOntapSANDriverGetConfig(t *testing.T) {
	_, driver := newMockOntapSANDriver(t)

	config := driver.GetConfig()

	assert.NotNil(t, config)
}

func TestOntapSANDriverGetOntapConfig(t *testing.T) {
	_, driver := newMockOntapSANDriver(t)

	ontapConfig := driver.GetOntapConfig()

	assert.NotNil(t, ontapConfig)
}

func TestOntapSANDriverGetAPI(t *testing.T) {
	_, driver := newMockOntapSANDriver(t)

	api := driver.GetAPI()

	assert.NotNil(t, api)
}

func TestOntapSANDriverGetTelemetry(t *testing.T) {
	_, driver := newMockOntapSANDriver(t)

	telemetry := driver.GetTelemetry()

	assert.NotNil(t, telemetry)
}

func TestOntapSANDriverName(t *testing.T) {
	_, driver := newMockOntapSANDriver(t)

	name := driver.Name()

	assert.Equal(t, tridentconfig.OntapSANStorageDriverName, name)
}

func TestOntapSANDriverGetResizeDeltaBytes(t *testing.T) {
	_, driver := newMockOntapSANDriver(t)
	assert.Equal(t, int64(tridentconfig.SANResizeDelta), driver.GetResizeDeltaBytes())
}

// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
// Utility Functions Tests
// ////////////////////////////////////////////////////////////////////////////////////////////////////////////

func TestLunPath(t *testing.T) {
	name := testVolumeName
	expected := "/vol/" + testVolumeName + "/lun0"

	result := lunPath(name)

	assert.Equal(t, expected, result)
}

func TestLunSizeGetterFromFlexvol(t *testing.T) {
	ctx := context.Background()
	volumeName := testVolumeName

	// Create a mock base getter function
	baseGetter := func(ctx context.Context, lunPath string) (int, error) {
		if lunPath == "/vol/"+testVolumeName+"/lun0" {
			return testLunSizeBytes, nil // 1GB in bytes
		}
		return 0, fmt.Errorf("LUN not found")
	}

	// Get the function from lunSizeGetterFromFlexvol
	sizeGetter := lunSizeGetterFromFlexvol(baseGetter)

	// Test the returned function
	size, err := sizeGetter(ctx, volumeName)

	assert.NoError(t, err)
	assert.Equal(t, 1073741824, size)
}

// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
// Additional Driver Functions Tests
// ////////////////////////////////////////////////////////////////////////////////////////////////////////////

func TestOntapSANDriverReconcileVolumeNodeAccess(t *testing.T) {
	ctx := context.Background()
	_, driver := newMockOntapSANDriver(t)

	volConfig := &storage.VolumeConfig{
		Name:         "test-volume",
		InternalName: "trident_test_volume",
	}

	nodes := []*models.Node{
		{
			Name: "node1",
		},
	}

	err := driver.ReconcileVolumeNodeAccess(ctx, volConfig, nodes)

	// The SAN driver ReconcileVolumeNodeAccess simply returns nil
	assert.NoError(t, err, "ReconcileVolumeNodeAccess should always succeed for SAN driver")
}

func TestOntapSANDriverGetMirrorTransferTime(t *testing.T) {
	ctx := context.Background()
	mockAPI, driver := newMockOntapSANDriver(t)

	internalVolumeName := "trident_test_volume"

	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().SnapmirrorGet(ctx, internalVolumeName, "SVM1", "", "").Return(nil, fmt.Errorf("snapmirror not found")).Times(1)

	transferTime, err := driver.GetMirrorTransferTime(ctx, internalVolumeName)

	// Test that function handles error case correctly
	assert.Error(t, err, "GetMirrorTransferTime should return error when snapmirror not found")
	assert.Nil(t, transferTime, "Transfer time should be nil when error occurs")
}

func TestStageVolumeMove(t *testing.T) {
	const (
		volumeName   = "pvc-stage-test"
		internalName = "trident_pvc_stage_test"
		sourceNode   = "node-source"
		targetNode   = "node-target"
		sourcePool   = "aggr1"
		targetPool   = "aggr2"
		igroupA      = "igroup-A"
		igroupB      = "igroup-B"
	)
	internalLUN := lunPath(internalName)

	sourceLIFs := []string{"10.0.0.1", "10.0.0.2"}
	targetLIFs := []string{"10.1.0.1", "10.1.0.2"}
	allLIFs := append(append([]string{}, sourceLIFs...), targetLIFs...)

	newVolConfig := func(igroups string, useCHAP bool) *storage.VolumeConfig {
		return &storage.VolumeConfig{
			Name:         volumeName,
			InternalName: internalName,
			AccessInfo: models.VolumeAccessInfo{
				IscsiAccessInfo: models.IscsiAccessInfo{
					IscsiIgroup:       igroups,
					IscsiTargetPortal: "10.0.0.1",
					IscsiPortals:      []string{"10.0.0.2"},
					IscsiChapInfo: models.IscsiChapInfo{
						UseCHAP: useCHAP,
					},
				},
			},
		}
	}

	newMoveInfo := func() *models.VolumeMoveInfo {
		return &models.VolumeMoveInfo{
			VolumeName: volumeName,
			SourceNode: sourceNode,
			SourcePool: sourcePool,
			TargetNode: targetNode,
			TargetPool: targetPool,
		}
	}

	happyVolumeInfo := &api.Volume{Aggregates: []string{sourcePool}}

	setupHappyPath := func(m *mockapi.MockOntapAPI) {
		m.EXPECT().VolumeInfo(ctx, internalName).Return(happyVolumeInfo, nil)
		m.EXPECT().LunMapGetReportingNodes(ctx, igroupA, internalLUN).
			Return([]string{sourceNode}, nil)
		m.EXPECT().GetSLMDataLifs(ctx, gomock.Any(), []string{sourceNode}).
			Return(sourceLIFs, nil)
		m.EXPECT().LunMapAddReportingNode(ctx, igroupA, internalLUN, targetNode).
			Return(nil)
		m.EXPECT().LunMapGetReportingNodes(ctx, igroupA, internalLUN).
			Return([]string{sourceNode, targetNode}, nil)
		m.EXPECT().GetSLMDataLifs(ctx, gomock.Any(), []string{sourceNode, targetNode}).
			Return(allLIFs, nil)
	}

	t.Run("happy path: single igroup, target LIFs computed via delta", func(t *testing.T) {
		mockAPI, driver := newMockOntapSANDriver(t)
		setupHappyPath(mockAPI)

		volConfig := newVolConfig(igroupA, false)
		moveInfo := newMoveInfo()

		err := driver.StageVolumeMove(ctx, volConfig, moveInfo)
		assert.NoError(t, err)

		assert.NotNil(t, moveInfo.InitialAccessInfo)
		assert.Equal(t, sourceLIFs[0], moveInfo.InitialAccessInfo.IscsiTargetPortal)
		assert.Equal(t, sourceLIFs[1:], moveInfo.InitialAccessInfo.IscsiPortals)

		assert.NotNil(t, moveInfo.TargetAccessInfo)
		assert.Equal(t, targetLIFs[0], moveInfo.TargetAccessInfo.IscsiTargetPortal)
		assert.Equal(t, targetLIFs[1:], moveInfo.TargetAccessInfo.IscsiPortals)
	})

	t.Run("happy path: multiple igroups adds reporting node for each", func(t *testing.T) {
		mockAPI, driver := newMockOntapSANDriver(t)
		twoIgroups := igroupA + "," + igroupB

		m := mockAPI
		m.EXPECT().VolumeInfo(ctx, internalName).Return(happyVolumeInfo, nil)
		m.EXPECT().LunMapGetReportingNodes(ctx, igroupA, internalLUN).
			Return([]string{sourceNode}, nil)
		m.EXPECT().GetSLMDataLifs(ctx, gomock.Any(), []string{sourceNode}).
			Return(sourceLIFs, nil)
		m.EXPECT().LunMapAddReportingNode(ctx, igroupA, internalLUN, targetNode).
			Return(nil)
		m.EXPECT().LunMapAddReportingNode(ctx, igroupB, internalLUN, targetNode).
			Return(nil)
		m.EXPECT().LunMapGetReportingNodes(ctx, igroupA, internalLUN).
			Return([]string{sourceNode, targetNode}, nil)
		m.EXPECT().GetSLMDataLifs(ctx, gomock.Any(), []string{sourceNode, targetNode}).
			Return(allLIFs, nil)

		volConfig := newVolConfig(twoIgroups, false)
		moveInfo := newMoveInfo()

		err := driver.StageVolumeMove(ctx, volConfig, moveInfo)
		assert.NoError(t, err)
		assert.Equal(t, targetLIFs[0], moveInfo.TargetAccessInfo.IscsiTargetPortal)
	})

	t.Run("successive move: stale tracking file portals are corrected", func(t *testing.T) {
		mockAPI, driver := newMockOntapSANDriver(t)

		staleLIFs := []string{"10.2.0.1", "10.2.0.2"}
		volConfig := newVolConfig(igroupA, false)
		volConfig.AccessInfo.IscsiTargetPortal = staleLIFs[0]
		volConfig.AccessInfo.IscsiPortals = staleLIFs[1:]

		m := mockAPI
		m.EXPECT().VolumeInfo(ctx, internalName).Return(happyVolumeInfo, nil)
		m.EXPECT().LunMapGetReportingNodes(ctx, igroupA, internalLUN).
			Return([]string{sourceNode}, nil)
		m.EXPECT().GetSLMDataLifs(ctx, gomock.Any(), []string{sourceNode}).
			Return(sourceLIFs, nil)
		m.EXPECT().LunMapAddReportingNode(ctx, igroupA, internalLUN, targetNode).
			Return(nil)
		m.EXPECT().LunMapGetReportingNodes(ctx, igroupA, internalLUN).
			Return([]string{sourceNode, targetNode}, nil)
		m.EXPECT().GetSLMDataLifs(ctx, gomock.Any(), []string{sourceNode, targetNode}).
			Return(allLIFs, nil)

		moveInfo := newMoveInfo()
		err := driver.StageVolumeMove(ctx, volConfig, moveInfo)
		assert.NoError(t, err)

		assert.Equal(t, sourceLIFs[0], moveInfo.InitialAccessInfo.IscsiTargetPortal,
			"InitialAccessInfo should reflect ONTAP reporting nodes, not stale tracking file")
		assert.Equal(t, targetLIFs[0], moveInfo.TargetAccessInfo.IscsiTargetPortal,
			"TargetAccessInfo should have target node LIFs")
	})

	t.Run("CHAP credentials are set on target access info", func(t *testing.T) {
		mockAPI, driver := newMockOntapSANDriver(t)
		driver.Config.ChapUsername = "chap-user"
		driver.Config.ChapInitiatorSecret = "chap-secret"
		driver.Config.ChapTargetUsername = "chap-target-user"
		driver.Config.ChapTargetInitiatorSecret = "chap-target-secret"
		setupHappyPath(mockAPI)

		volConfig := newVolConfig(igroupA, true)
		moveInfo := newMoveInfo()

		err := driver.StageVolumeMove(ctx, volConfig, moveInfo)
		assert.NoError(t, err)
		assert.Equal(t, "chap-user", moveInfo.TargetAccessInfo.IscsiUsername)
		assert.Equal(t, "chap-secret", moveInfo.TargetAccessInfo.IscsiInitiatorSecret)
		assert.Equal(t, "chap-target-user", moveInfo.TargetAccessInfo.IscsiTargetUsername)
		assert.Equal(t, "chap-target-secret", moveInfo.TargetAccessInfo.IscsiTargetSecret)
	})

	t.Run("no delta falls back to all LIFs", func(t *testing.T) {
		mockAPI, driver := newMockOntapSANDriver(t)

		m := mockAPI
		m.EXPECT().VolumeInfo(ctx, internalName).Return(happyVolumeInfo, nil)
		m.EXPECT().LunMapGetReportingNodes(ctx, igroupA, internalLUN).
			Return([]string{sourceNode}, nil)
		m.EXPECT().GetSLMDataLifs(ctx, gomock.Any(), []string{sourceNode}).
			Return(sourceLIFs, nil)
		m.EXPECT().LunMapAddReportingNode(ctx, igroupA, internalLUN, targetNode).
			Return(nil)
		m.EXPECT().LunMapGetReportingNodes(ctx, igroupA, internalLUN).
			Return([]string{sourceNode}, nil)
		m.EXPECT().GetSLMDataLifs(ctx, gomock.Any(), []string{sourceNode}).
			Return(sourceLIFs, nil)

		volConfig := newVolConfig(igroupA, false)
		moveInfo := newMoveInfo()

		err := driver.StageVolumeMove(ctx, volConfig, moveInfo)
		assert.NoError(t, err)
		assert.Equal(t, sourceLIFs[0], moveInfo.TargetAccessInfo.IscsiTargetPortal)
		assert.Equal(t, sourceLIFs[1:], moveInfo.TargetAccessInfo.IscsiPortals)
	})

	t.Run("empty igroup skips stage without error", func(t *testing.T) {
		mockAPI, driver := newMockOntapSANDriver(t)
		mockAPI.EXPECT().VolumeInfo(ctx, internalName).Return(happyVolumeInfo, nil)
		volConfig := newVolConfig("", false)
		moveInfo := newMoveInfo()

		err := driver.StageVolumeMove(ctx, volConfig, moveInfo)
		assert.NoError(t, err)
	})

	t.Run("VolumeInfo error returns error", func(t *testing.T) {
		mockAPI, driver := newMockOntapSANDriver(t)
		mockAPI.EXPECT().VolumeInfo(ctx, internalName).
			Return(nil, fmt.Errorf("connection refused"))

		volConfig := newVolConfig(igroupA, false)
		moveInfo := newMoveInfo()

		err := driver.StageVolumeMove(ctx, volConfig, moveInfo)
		assert.Error(t, err)
	})

	t.Run("source pool mismatch returns error", func(t *testing.T) {
		mockAPI, driver := newMockOntapSANDriver(t)
		mockAPI.EXPECT().VolumeInfo(ctx, internalName).
			Return(&api.Volume{Aggregates: []string{"wrong_aggr"}}, nil)

		volConfig := newVolConfig(igroupA, false)
		moveInfo := newMoveInfo()

		err := driver.StageVolumeMove(ctx, volConfig, moveInfo)
		assert.Error(t, err)
		assert.True(t, errors.IsInvalidInputError(err))
	})

	t.Run("LunMapGetReportingNodes error in initial access info returns error", func(t *testing.T) {
		mockAPI, driver := newMockOntapSANDriver(t)
		mockAPI.EXPECT().VolumeInfo(ctx, internalName).Return(happyVolumeInfo, nil)
		mockAPI.EXPECT().LunMapGetReportingNodes(ctx, igroupA, internalLUN).
			Return(nil, fmt.Errorf("ONTAP error"))

		volConfig := newVolConfig(igroupA, false)
		moveInfo := newMoveInfo()

		err := driver.StageVolumeMove(ctx, volConfig, moveInfo)
		assert.Error(t, err)
	})

	t.Run("no pre-move LIFs returns error", func(t *testing.T) {
		mockAPI, driver := newMockOntapSANDriver(t)
		mockAPI.EXPECT().VolumeInfo(ctx, internalName).Return(happyVolumeInfo, nil)
		mockAPI.EXPECT().LunMapGetReportingNodes(ctx, igroupA, internalLUN).
			Return([]string{sourceNode}, nil)
		mockAPI.EXPECT().GetSLMDataLifs(ctx, gomock.Any(), []string{sourceNode}).
			Return([]string{}, nil)

		volConfig := newVolConfig(igroupA, false)
		moveInfo := newMoveInfo()

		err := driver.StageVolumeMove(ctx, volConfig, moveInfo)
		assert.Error(t, err)
		assert.Nil(t, moveInfo.TargetAccessInfo)
	})

	t.Run("LunMapAddReportingNode error returns error", func(t *testing.T) {
		mockAPI, driver := newMockOntapSANDriver(t)
		mockAPI.EXPECT().VolumeInfo(ctx, internalName).Return(happyVolumeInfo, nil)
		mockAPI.EXPECT().LunMapGetReportingNodes(ctx, igroupA, internalLUN).
			Return([]string{sourceNode}, nil)
		mockAPI.EXPECT().GetSLMDataLifs(ctx, gomock.Any(), []string{sourceNode}).
			Return(sourceLIFs, nil)
		mockAPI.EXPECT().LunMapAddReportingNode(ctx, igroupA, internalLUN, targetNode).
			Return(fmt.Errorf("permission denied"))

		volConfig := newVolConfig(igroupA, false)
		moveInfo := newMoveInfo()

		err := driver.StageVolumeMove(ctx, volConfig, moveInfo)
		assert.Error(t, err)
	})

	t.Run("no post-move reporting LIFs returns error", func(t *testing.T) {
		mockAPI, driver := newMockOntapSANDriver(t)
		mockAPI.EXPECT().VolumeInfo(ctx, internalName).Return(happyVolumeInfo, nil)
		mockAPI.EXPECT().LunMapGetReportingNodes(ctx, igroupA, internalLUN).
			Return([]string{sourceNode}, nil)
		mockAPI.EXPECT().GetSLMDataLifs(ctx, gomock.Any(), []string{sourceNode}).
			Return(sourceLIFs, nil)
		mockAPI.EXPECT().LunMapAddReportingNode(ctx, igroupA, internalLUN, targetNode).
			Return(nil)
		mockAPI.EXPECT().LunMapGetReportingNodes(ctx, igroupA, internalLUN).
			Return([]string{sourceNode, targetNode}, nil)
		mockAPI.EXPECT().GetSLMDataLifs(ctx, gomock.Any(), []string{sourceNode, targetNode}).
			Return([]string{}, nil)

		volConfig := newVolConfig(igroupA, false)
		moveInfo := newMoveInfo()

		err := driver.StageVolumeMove(ctx, volConfig, moveInfo)
		assert.Error(t, err)
	})

	t.Run("pre-populated InitialAccessInfo skips ONTAP query", func(t *testing.T) {
		mockAPI, driver := newMockOntapSANDriver(t)

		m := mockAPI
		m.EXPECT().VolumeInfo(ctx, internalName).Return(happyVolumeInfo, nil)
		m.EXPECT().LunMapAddReportingNode(ctx, igroupA, internalLUN, targetNode).
			Return(nil)
		m.EXPECT().LunMapGetReportingNodes(ctx, igroupA, internalLUN).
			Return([]string{sourceNode, targetNode}, nil)
		m.EXPECT().GetSLMDataLifs(ctx, gomock.Any(), []string{sourceNode, targetNode}).
			Return(allLIFs, nil)

		volConfig := newVolConfig(igroupA, false)
		moveInfo := newMoveInfo()
		moveInfo.InitialAccessInfo = &models.VolumeAccessInfo{
			IscsiAccessInfo: models.IscsiAccessInfo{
				IscsiTargetPortal: sourceLIFs[0],
				IscsiPortals:      sourceLIFs[1:],
			},
		}

		err := driver.StageVolumeMove(ctx, volConfig, moveInfo)
		assert.NoError(t, err)
		assert.Equal(t, targetLIFs[0], moveInfo.TargetAccessInfo.IscsiTargetPortal)
	})
}

func TestUnstageVolumeMove(t *testing.T) {
	const (
		volumeName   = "pvc-test"
		internalName = "trident_pvc_test"
		sourceNode   = "ontap-node-source"
		igroupA      = "igroup-A"
		igroupB      = "igroup-B"
	)
	internalLUN := lunPath(internalName)

	newVolConfig := func(igroups string) *storage.VolumeConfig {
		return &storage.VolumeConfig{
			Name:         volumeName,
			InternalName: internalName,
			AccessInfo: models.VolumeAccessInfo{
				IscsiAccessInfo: models.IscsiAccessInfo{
					IscsiIgroup:       igroups,
					IscsiTargetPortal: "10.0.0.1",
					IscsiPortals:      []string{"10.0.0.2"},
				},
			},
		}
	}

	newMoveInfo := func() *models.VolumeMoveInfo {
		return &models.VolumeMoveInfo{
			VolumeName: volumeName,
			State:      models.VolumeMoveStateMoving,
			SourceNode: sourceNode,
			TargetNode: "ontap-node-target",
			InitialAccessInfo: &models.VolumeAccessInfo{
				IscsiAccessInfo: models.IscsiAccessInfo{
					IscsiTargetPortal: "10.0.0.1",
					IscsiPortals:      []string{"10.0.0.2"},
				},
			},
			TargetAccessInfo: &models.VolumeAccessInfo{
				IscsiAccessInfo: models.IscsiAccessInfo{
					IscsiTargetPortal: "10.1.0.1",
					IscsiPortals:      []string{"10.1.0.2"},
				},
			},
		}
	}

	tests := []struct {
		name      string
		igroups   string
		setupMock func(m *mockapi.MockOntapAPI)
		assertErr assert.ErrorAssertionFunc
	}{
		{
			name:    "happy path single igroup removes source and updates LIFs",
			igroups: igroupA,
			setupMock: func(m *mockapi.MockOntapAPI) {
				m.EXPECT().
					LunMapRemoveReportingNode(ctx, igroupA, internalLUN, sourceNode).
					Return(nil)
			},
			assertErr: assert.NoError,
		},
		{
			name:    "happy path multiple igroups removes source from all",
			igroups: igroupA + "," + igroupB,
			setupMock: func(m *mockapi.MockOntapAPI) {
				m.EXPECT().
					LunMapRemoveReportingNode(ctx, igroupA, internalLUN, sourceNode).
					Return(nil)
				m.EXPECT().
					LunMapRemoveReportingNode(ctx, igroupB, internalLUN, sourceNode).
					Return(nil)
			},
			assertErr: assert.NoError,
		},
		{
			name:    "not-found error from LunMapRemoveReportingNode is tolerated",
			igroups: igroupA,
			setupMock: func(m *mockapi.MockOntapAPI) {
				m.EXPECT().
					LunMapRemoveReportingNode(ctx, igroupA, internalLUN, sourceNode).
					Return(errors.NotFoundError("igroup %s not found", igroupA))
			},
			assertErr: assert.NoError,
		},
		{
			name:    "not-found error tolerated for one igroup while other succeeds",
			igroups: igroupA + "," + igroupB,
			setupMock: func(m *mockapi.MockOntapAPI) {
				m.EXPECT().
					LunMapRemoveReportingNode(ctx, igroupA, internalLUN, sourceNode).
					Return(nil)
				m.EXPECT().
					LunMapRemoveReportingNode(ctx, igroupB, internalLUN, sourceNode).
					Return(errors.NotFoundError("reporting node not found"))
			},
			assertErr: assert.NoError,
		},
		{
			name:    "real error from LunMapRemoveReportingNode fails unstage",
			igroups: igroupA,
			setupMock: func(m *mockapi.MockOntapAPI) {
				m.EXPECT().
					LunMapRemoveReportingNode(ctx, igroupA, internalLUN, sourceNode).
					Return(fmt.Errorf("ONTAP connection refused"))
			},
			assertErr: assert.Error,
		},
		{
			name:    "real error on one igroup fails even if other succeeds",
			igroups: igroupA + "," + igroupB,
			setupMock: func(m *mockapi.MockOntapAPI) {
				m.EXPECT().
					LunMapRemoveReportingNode(ctx, igroupA, internalLUN, sourceNode).
					Return(nil)
				m.EXPECT().
					LunMapRemoveReportingNode(ctx, igroupB, internalLUN, sourceNode).
					Return(fmt.Errorf("permission denied"))
			},
			assertErr: assert.Error,
		},
		{
			name:    "nil InitialAccessInfo skips unstage without error",
			igroups: igroupA,
			setupMock: func(m *mockapi.MockOntapAPI) {
			},
			assertErr: assert.NoError,
		},
		{
			name:    "empty igroup string skips unstage without error",
			igroups: "",
			setupMock: func(m *mockapi.MockOntapAPI) {
			},
			assertErr: assert.NoError,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockAPI, driver := newMockOntapSANDriver(t)
			tt.setupMock(mockAPI)

			volConfig := newVolConfig(tt.igroups)
			moveInfo := newMoveInfo()

			if tt.name == "nil InitialAccessInfo skips unstage without error" {
				moveInfo.InitialAccessInfo = nil
				moveInfo.TargetAccessInfo = nil
			}

			err := driver.UnstageVolumeMove(ctx, volConfig, moveInfo)
			tt.assertErr(t, err)
		})
	}
}

func TestOntapSanReconcileLUNCreateState_LunLookupFailureStaysRetryable(t *testing.T) {
	mockAPI, driver := newMockOntapSANDriver(t)
	volConfig := getVolumeConfig()

	// The Flexvol is healthy but its LUN cannot be read. Both objects stay in place, so the create has to
	// remain pinned to this pool; gomock fails the test if either is destroyed.
	expectExistingVolumeOnline(mockAPI)
	mockAPI.EXPECT().LunGetByName(gomock.Any(), testResumeLUNPath).Return(nil, errors.New("read failed"))

	err := driver.reconcileLUNCreateState(context.Background(), &volConfig, newResumeDesiredVolume(),
		newResumeDesiredLUN(), newResumeDesiredAttrs(), []string{ONTAPTEST_VSERVER_AGGR_NAME})

	assert.True(t, errors.IsVolumeCreatingError(err), "expected VolumeCreatingError, got %v", err)
}

func TestOntapSanCreateLUN_ResumedCreateFailureKeepsFlexvolWhenLunStaysInvisible(t *testing.T) {
	shortenCreateLookupWait(t)
	mockAPI, driver := newMockOntapSANDriver(t)
	lun := newResumeDesiredLUN()

	// ONTAP reports the LUN as already existing, so an earlier attempt may have had it accepted: a slow lookup
	// must not cost the Flexvol, and gomock fails the test on VolumeDestroy or LunDestroy.
	mockAPI.EXPECT().LunCreate(gomock.Any(), lun).Return(errors.AlreadyExistsError("LUN already exists"))
	mockAPI.EXPECT().LunGetByName(gomock.Any(), lun.Name).Return(nil, errors.NotFoundError("not found")).AnyTimes()

	volConfig := &storage.VolumeConfig{InternalName: newResumeDesiredVolume().Name, BackendVolumeID: "volume-uuid"}
	err := driver.createLUN(context.Background(), volConfig, lun, newResumeDesiredAttrs(), true)

	assert.True(t, errors.IsVolumeCreatingError(err), "expected VolumeCreatingError, got %v", err)
	assert.Equal(t, "volume-uuid", volConfig.BackendVolumeID, "the Flexvol kept for the retry keeps its ID")
}

func TestOntapSanCreateLUN_AlreadyExistsKeepsFlexvolEvenWhenNotResuming(t *testing.T) {
	mockAPI, driver := newMockOntapSANDriver(t)
	lun := newResumeDesiredLUN()

	// ONTAP says the LUN already exists, so it may be one an earlier attempt had accepted: the FlexVol is kept
	// and the retry reconciles the LUN, whether or not this call is resuming. gomock fails the test on any
	// destroy.
	mockAPI.EXPECT().LunCreate(gomock.Any(), lun).Return(errors.AlreadyExistsError("LUN already exists"))

	volConfig := &storage.VolumeConfig{InternalName: newResumeDesiredVolume().Name, BackendVolumeID: "volume-uuid"}
	err := driver.createLUN(context.Background(), volConfig, lun, newResumeDesiredAttrs(), false)

	assert.True(t, errors.IsVolumeCreatingError(err), "expected VolumeCreatingError, got %v", err)
	assert.Equal(t, "volume-uuid", volConfig.BackendVolumeID)
}

func TestOntapSanCreateLUN_ResumedHardCreateFailureRollsBack(t *testing.T) {
	shortenCreateLookupWait(t)
	mockAPI, driver := newMockOntapSANDriver(t)
	lun := newResumeDesiredLUN()
	name := newResumeDesiredVolume().Name

	// A create that failed for a reason other than a duplicate is a hard failure. The LUN never appears, so
	// the Flexvol is removed rather than left to be retried forever.
	mockAPI.EXPECT().LunCreate(gomock.Any(), lun).Return(errors.New("insufficient space"))
	mockAPI.EXPECT().LunGetByName(gomock.Any(), lun.Name).Return(nil, errors.NotFoundError("not found")).AnyTimes()
	mockAPI.EXPECT().VolumeDestroyByUUID(gomock.Any(), "volume-uuid", name, true, false).Return(nil)

	volConfig := &storage.VolumeConfig{InternalName: name, BackendVolumeID: "volume-uuid"}
	err := driver.createLUN(context.Background(), volConfig, lun, newResumeDesiredAttrs(), true)

	assert.ErrorContains(t, err, "insufficient space")
	assert.False(t, errors.IsVolumeCreatingError(err), "a hard failure must not stay retryable, got %v", err)
	assert.False(t, errors.IsVolumeDeletingError(err), "a confirmed cleanup is not a delete in progress, got %v", err)
	assert.Empty(t, volConfig.BackendVolumeID)
}

func TestOntapSanCreateLUN_ResumedDuplicateWithVisibleLunIsReconciledOnRetry(t *testing.T) {
	mockAPI, driver := newMockOntapSANDriver(t)
	lun := newResumeDesiredLUN()

	// The LUN was made by an earlier attempt and shows up after this create is rejected as a duplicate. It may
	// not match this request, so it is not stamped here: the next attempt's first lookup finds it and runs the
	// full reconcile. gomock fails the test on LunSetAttribute, LunDestroy or VolumeDestroy.
	mockAPI.EXPECT().LunCreate(gomock.Any(), lun).Return(errors.AlreadyExistsError("LUN already exists"))
	mockAPI.EXPECT().LunGetByName(gomock.Any(), lun.Name).Return(&api.Lun{Name: lun.Name}, nil).AnyTimes()

	volConfig := &storage.VolumeConfig{InternalName: newResumeDesiredVolume().Name, BackendVolumeID: "volume-uuid"}
	err := driver.createLUN(context.Background(), volConfig, lun, newResumeDesiredAttrs(), true)

	assert.True(t, errors.IsVolumeCreatingError(err), "expected VolumeCreatingError, got %v", err)
	assert.Equal(t, "volume-uuid", volConfig.BackendVolumeID)
}

func TestOntapSanCreateLUN_ResumedFreshLunAttributeFailureStillCleansUp(t *testing.T) {
	mockAPI, driver := newMockOntapSANDriver(t)
	lun := newResumeDesiredLUN()

	// This attempt created the LUN itself, so nothing else can depend on it and cleanup stays the response.
	// Destroying the FlexVol removes the LUN with it; gomock fails the test on a separate LunDestroy.
	mockAPI.EXPECT().LunCreate(gomock.Any(), lun).Return(nil)
	mockAPI.EXPECT().LunGetByName(gomock.Any(), lun.Name).Return(&api.Lun{Name: lun.Name}, nil).AnyTimes()
	expectLUNRestamped(mockAPI, errors.New("failed to set LUN attribute"))
	mockAPI.EXPECT().VolumeDestroyByUUID(gomock.Any(), "volume-uuid", newResumeDesiredVolume().Name, true, false).
		Return(nil)

	volConfig := &storage.VolumeConfig{InternalName: newResumeDesiredVolume().Name, BackendVolumeID: "volume-uuid"}
	err := driver.createLUN(context.Background(), volConfig, lun, newResumeDesiredAttrs(), true)

	assert.Error(t, err)
	assert.False(t, errors.IsVolumeCreatingError(err), "a completed cleanup is not a create in progress: %v", err)
	assert.Empty(t, volConfig.BackendVolumeID)
}

func TestRollbackFailedCreate_UnconfirmedDestroyKeepsTheCreateOnThisPool(t *testing.T) {
	mockAPI, _ := newMockOntapSANDriver(t)
	cause := errors.New("lun creation failed")
	volConfig := &storage.VolumeConfig{InternalName: "vol1", BackendVolumeID: "volume-uuid"}

	// The FlexVol may still exist, so the failure must not read as a finished rollback: the pool loop would
	// otherwise move on and create the same name on the next aggregate.
	mockAPI.EXPECT().VolumeDestroyByUUID(gomock.Any(), "volume-uuid", "vol1", true, false).
		Return(errors.New("permission denied"))

	err := rollbackFailedCreate(context.Background(), mockAPI, volConfig, cause)

	assert.True(t, errors.IsVolumeDeletingError(err), "expected VolumeDeletingError, got %v", err)
	assert.ErrorContains(t, err, "permission denied")
	assert.Equal(t, "volume-uuid", volConfig.BackendVolumeID, "the FlexVol may still exist, so its ID is kept")
}

// On a clone that already exists, a LUN that trails the volume is retried; any other QoS failure stays permanent.
func TestOntapSanVolumeClone_ExistingCloneLUNQos(t *testing.T) {
	tests := map[string]struct {
		qosErr          error
		expectCreating  bool
		expectExistsErr bool
	}{
		"QoS applied":         {expectExistsErr: true},
		"LUN not visible yet": {qosErr: errors.NotFoundError("could not find LUN"), expectCreating: true},
		"genuine QoS failure": {qosErr: errors.New("policy group not found")},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			mockAPI, driver := newMockOntapSANDriver(t)
			mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
			mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)

			pool := storage.NewStoragePool(nil, "pool1")
			pool.SetInternalAttributes(map[string]string{SplitOnClone: "false"})
			volConfig := getVolumeConfig()
			volConfig.CloneSourceVolume = "source"
			volConfig.CloneSourceVolumeInternal = "source-internal"
			volConfig.QosPolicy = "qos-policy"

			mockAPI.EXPECT().VolumeInfo(ctx, volConfig.CloneSourceVolumeInternal).Return(&api.Volume{Name: "source"}, nil)
			mockAPI.EXPECT().VolumeExists(ctx, volConfig.InternalName).Return(true, nil)
			mockAPI.EXPECT().VolumeInfo(ctx, volConfig.InternalName).
				Return(&api.Volume{Name: volConfig.InternalName, UUID: "clone-volume-uuid"}, nil).AnyTimes()
			mockAPI.EXPECT().LunSetQosPolicyGroup(ctx, lunPath(volConfig.InternalName), gomock.Any()).Return(tc.qosErr)

			err := driver.CreateClone(ctx, nil, &volConfig, pool)

			assert.Error(t, err)
			assert.Equal(t, tc.expectCreating, errors.IsVolumeCreatingError(err), "got %v", err)
			assert.Equal(t, tc.expectExistsErr, drivers.IsVolumeExistsError(err), "got %v", err)
		})
	}
}

// The record of a clone create that outlived the poll must not outlive the volume.
func TestOntapSanVolumeDestroy_ForgetsPendingCloneRecord(t *testing.T) {
	tests := map[string]struct {
		volumeExists bool
		destroyErr   error
		expectError  bool
		expectRecord bool
	}{
		"volume destroyed":    {volumeExists: true},
		"volume already gone": {volumeExists: false},
		"destroy fails":       {volumeExists: true, destroyErr: errors.New("busy"), expectError: true, expectRecord: true},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			mockAPI, driver := newMockOntapSANDriver(t)
			driver.Config.DriverContext = tridentconfig.ContextCSI
			volConfig := getVolumeConfig()
			driver.cloneJobs = &sync.Map{}
			storePendingClone(driver.cloneJobs, volConfig.InternalName, pendingClone{jobUUID: "job-1"})
			mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
			mockAPI.EXPECT().VolumeExists(gomock.Any(), volConfig.InternalName).Return(tc.volumeExists, nil)
			if tc.volumeExists {
				mockAPI.EXPECT().SnapmirrorDeleteViaDestination(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
				mockAPI.EXPECT().SnapmirrorRelease(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
				mockAPI.EXPECT().VolumeDestroy(gomock.Any(), volConfig.InternalName, true, false).Return(tc.destroyErr)
			}

			err := driver.Destroy(ctx, &volConfig)

			assert.Equal(t, tc.expectError, err != nil, "got %v", err)
			_, ok := loadPendingClone(driver.cloneJobs, volConfig.InternalName)
			assert.Equal(t, tc.expectRecord, ok)
		})
	}
}

// A clone whose config lost the name of its automatic snapshot gets it back from the volume, so the snapshot is
// deleted along with the clone.
func TestOntapSanVolumeDestroy_DeletesRecoveredAutomaticSnapshot(t *testing.T) {
	const sourceInternal = "sourceVolInternal"
	mockAPI, driver := newMockOntapSANDriver(t)
	driver.Config.DriverContext = tridentconfig.ContextCSI
	driver.API = &cloneJobMockAPI{
		MockOntapAPI: mockAPI, split: &api.CloneSplitState{IsFlexclone: true, ParentSnapshot: "snapshot-auto"},
	}
	volConfig := getVolumeConfig()
	volConfig.CloneSourceVolumeInternal = sourceInternal
	volConfig.CloneSourceSnapshot, volConfig.CloneSourceSnapshotInternal = "", ""
	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().VolumeExists(gomock.Any(), volConfig.InternalName).Return(true, nil)
	mockAPI.EXPECT().SnapmirrorDeleteViaDestination(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
	mockAPI.EXPECT().SnapmirrorRelease(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
	mockAPI.EXPECT().VolumeDestroy(gomock.Any(), volConfig.InternalName, true, false).Return(nil)
	mockAPI.EXPECT().VolumeSnapshotDelete(gomock.Any(), "snapshot-auto", sourceInternal).Return(nil)

	err := driver.Destroy(ctx, &volConfig)

	assert.NoError(t, err)
}

// TestOntapSanVolumeDestroy_DockerRemovesSCSIDevice pins that Destroy in Docker context sets
// SANType to iSCSI so RemoveSCSIDeviceByPublishInfo removes the host SCSI device before volume deletion.
func TestOntapSanVolumeDestroy_DockerRemovesSCSIDevice(t *testing.T) {
	const (
		svmName   = "SVM1"
		targetIQN = "iqn.1992-08.com.netapp:sn.1234:vs.1"
		lunNumber = 5
	)
	ctx := context.Background()

	mockCtrl := gomock.NewController(t)
	mockReconcile := mock_iscsi.NewMockIscsiReconcileUtils(mockCtrl)
	prevReconcile := iscsi.IscsiUtils
	t.Cleanup(func() { iscsi.IscsiUtils = prevReconcile })
	iscsi.IscsiUtils = mockReconcile

	mockAPI, driver := newMockOntapSANDriver(t)
	mockISCSI := mock_iscsi.NewMockISCSI(mockCtrl)
	driver.iscsi = mockISCSI
	driver.Config.DriverContext = tridentconfig.ContextDocker
	driver.Config.SANType = sa.ISCSI
	driver.Config.SVM = svmName
	driver.Config.IgroupName = "trident"

	volConfig := getVolumeConfig()
	hostSessions := map[int]int{3: 7}
	device := &models.ScsiDeviceInfo{MultipathDevice: "dm-3"}
	publishMatcher := gomock.Cond(func(info *models.VolumePublishInfo) bool {
		return info.SANType == sa.ISCSI &&
			info.IscsiTargetIQN == targetIQN &&
			info.IscsiLunNumber == lunNumber
	})

	mockAPI.EXPECT().SVMName().AnyTimes().Return(svmName)
	gomock.InOrder(
		mockAPI.EXPECT().IscsiNodeGetNameRequest(gomock.Any()).Return(targetIQN, nil).Times(1),
		mockAPI.EXPECT().IscsiInterfaceGet(gomock.Any(), svmName).Return([]string{"10.0.0.1"}, nil).Times(1),
		mockAPI.EXPECT().LunMapInfo(gomock.Any(), "trident", lunPath(volConfig.InternalName)).
			Return(lunNumber, nil).Times(1),
		mockReconcile.EXPECT().GetISCSIHostSessionMapForTarget(gomock.Any(), targetIQN).Return(hostSessions).Times(1),
		mockISCSI.EXPECT().GetDeviceInfoForLUN(gomock.Any(), hostSessions, lunNumber, targetIQN, false).
			Return(device, nil).Times(1),
		mockISCSI.EXPECT().PrepareDeviceForRemoval(gomock.Any(), device, publishMatcher, nil, true, false).
			Return("", nil).Times(1),
		mockAPI.EXPECT().VolumeExists(gomock.Any(), volConfig.InternalName).Return(true, nil).Times(1),
		mockAPI.EXPECT().SnapmirrorDeleteViaDestination(gomock.Any(), volConfig.InternalName, svmName).
			Return(nil).Times(1),
		mockAPI.EXPECT().SnapmirrorRelease(gomock.Any(), volConfig.InternalName, svmName).Return(nil).Times(1),
		mockAPI.EXPECT().VolumeDestroy(gomock.Any(), volConfig.InternalName, true, false).Return(nil).Times(1),
	)

	err := driver.Destroy(ctx, &volConfig)

	assert.NoError(t, err, "Destroy in Docker context must remove the SCSI device and succeed")
}
