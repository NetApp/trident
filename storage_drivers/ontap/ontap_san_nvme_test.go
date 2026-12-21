// Copyright 2025 NetApp, Inc. All Rights Reserved.

package ontap

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"go.uber.org/mock/gomock"

	tridentconfig "github.com/netapp/trident/config"
	mockapi "github.com/netapp/trident/mocks/mock_storage_drivers/mock_ontap"
	"github.com/netapp/trident/pkg/capacity"
	"github.com/netapp/trident/storage"
	sa "github.com/netapp/trident/storage_attribute"
	drivers "github.com/netapp/trident/storage_drivers"
	"github.com/netapp/trident/storage_drivers/ontap/api"
	"github.com/netapp/trident/storage_drivers/ontap/awsapi"
	"github.com/netapp/trident/utils/errors"
	"github.com/netapp/trident/utils/filesystem"
	"github.com/netapp/trident/utils/models"
)

var mockIPs = []string{"0.0.0.0", "1.1.1.1"}

func newNVMeDriver(apiOverride api.OntapAPI, awsApiOverride awsapi.AWSAPI, fsxId *string) *NVMeStorageDriver {
	config := &drivers.OntapStorageDriverConfig{}
	config.ManagementLIF = ONTAPTEST_LOCALHOST
	config.SVM = "svm"
	config.Aggregate = "data"
	config.Username = "ontap-san-user"
	config.Password = "password1!"
	config.UseREST = func() *bool { return new(true) }()
	config.CommonStorageDriverConfig = &drivers.CommonStorageDriverConfig{
		DebugTraceFlags:   debugTraceFlags,
		StoragePrefix:     new("test_"),
		StorageDriverName: "ontap-san",
	}

	if fsxId != nil {
		config.AWSConfig = &drivers.AWSConfig{}
		config.AWSConfig.FSxFilesystemID = *fsxId
	}

	driver := &NVMeStorageDriver{
		Config:                         *config,
		API:                            apiOverride,
		AWSAPI:                         awsApiOverride,
		maxNamespacesPerSuperSubsystem: defaultNamespacesPerSuperSubsystem,
	}
	driver.telemetry = &Telemetry{
		Plugin:        driver.Name(),
		SVM:           config.SVM,
		StoragePrefix: *driver.Config.StoragePrefix,
		Driver:        driver,
	}

	pool1 := storage.NewStoragePool(nil, "pool1")
	pool1.InternalAttributes()[FileSystemType] = filesystem.Ext4
	driver.managedPool = getManagedPool(nil)
	driver.virtualPools = map[string]storage.Pool{"pool1": pool1}
	driver.physicalPools = map[string]storage.Pool{"pool1": pool1}

	return driver
}

func newNVMeDriverAndMockApiAndAwsApi(t *testing.T) (*NVMeStorageDriver, *mockapi.MockOntapAPI, *mockapi.MockAWSAPI) {
	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)
	mockAWSAPI := mockapi.NewMockAWSAPI(mockCtrl)
	mockAPI.EXPECT().IsREST().AnyTimes().Return(false)
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)
	mockAPI.EXPECT().SupportsFeature(gomock.Any(), api.BalancedPlacement).AnyTimes().Return(false)

	mockAPI.EXPECT().EmsAutosupportLog(gomock.Any(), gomock.Any(), "1", false, "heartbeat",
		gomock.Any(), gomock.Any(), 1, "trident", 5).AnyTimes()

	driver := newNVMeDriver(mockAPI, mockAWSAPI, new(FSX_ID))
	stopTelemetryOnCleanup(t, driver)
	return driver, mockAPI, mockAWSAPI
}

func newNVMeDriverAndMockApi(t *testing.T) (*NVMeStorageDriver, *mockapi.MockOntapAPI) {
	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)
	mockAPI.EXPECT().IsREST().AnyTimes().Return(false)
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)
	mockAPI.EXPECT().SupportsFeature(gomock.Any(), api.BalancedPlacement).AnyTimes().Return(false)

	mockAPI.EXPECT().EmsAutosupportLog(gomock.Any(), gomock.Any(), "1", false, "heartbeat",
		gomock.Any(), gomock.Any(), 1, "trident", 5).AnyTimes()
	mockAPI.EXPECT().Terminate().AnyTimes()

	driver := newNVMeDriver(mockAPI, nil, nil)
	stopTelemetryOnCleanup(t, driver)
	return driver, mockAPI
}

func TestNVMeStorageDriverGetResizeDeltaBytes(t *testing.T) {
	driver, _ := newNVMeDriverAndMockApi(t)
	assert.Equal(t, int64(tridentconfig.SANResizeDelta), driver.GetResizeDeltaBytes())
}

func TestNVMeBackendName(t *testing.T) {
	d := newNVMeDriver(nil, nil, nil)

	// Backend name non-empty
	d.Config.BackendName = "san-nvme-backend"
	assert.Equal(t, d.BackendName(), "san-nvme-backend", "Backend name is not correct.")

	d.Config.BackendName = ""
	d.ips = []string{}
	assert.Equal(t, d.BackendName(), "ontapsan_noLIFs", "Backend name is not correct.")

	d.ips = mockIPs
	assert.Equal(t, d.BackendName(), "ontapsan_0.0.0.0", "Backend name is not correct.")
}

func TestNVMeBackendName_PinnedAcrossRefresh(t *testing.T) {
	d := newNVMeDriver(nil, nil, nil)
	d.Config.BackendName = ""
	d.ips = []string{"1.1.1.1"}
	d.backendName = d.generatedBackendName()

	assert.True(t, d.refreshDataLIFs(ctx, []string{"2.2.2.2"}))
	assert.Equal(t, []string{"2.2.2.2"}, d.DataLIFs())
	assert.Equal(t, "ontapsan_1.1.1.1", d.BackendName(),
		"refreshing data LIFs must not rename a generated backend")
}

func TestNVMeInitialize_ConfigUnmarshalError(t *testing.T) {
	d := newNVMeDriver(nil, nil, nil)
	stopTelemetryOnCleanup(t, d)
	d.Config.CommonStorageDriverConfig = nil
	commonConfig := &drivers.CommonStorageDriverConfig{
		StorageDriverName: "ontap-san",
		DriverContext:     tridentconfig.ContextCSI,
	}
	configJSON := `{"SANType": }`

	err := d.Initialize(ctx, tridentconfig.ContextCSI, configJSON, commonConfig, nil, BackendUUID)

	assert.ErrorContains(t, err, "could not decode JSON configuration")
}

func TestNVMeInitialize_NVMeNotSupported(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	commonConfig := &drivers.CommonStorageDriverConfig{
		StorageDriverName: "ontap-san",
		DriverContext:     tridentconfig.ContextCSI,
	}
	configJSON := `{"SANType": "nvme"}`
	mAPI.EXPECT().SupportsFeature(ctx, gomock.Any()).Return(false)

	err := d.Initialize(ctx, tridentconfig.ContextCSI, configJSON, commonConfig, nil, BackendUUID)

	assert.ErrorContains(t, err, "ONTAP doesn't support NVMe")
}

func TestNVMeInitialize_GetDataLifError(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	commonConfig := &drivers.CommonStorageDriverConfig{
		StorageDriverName: "ontap-san",
		DriverContext:     tridentconfig.ContextCSI,
	}
	configJSON := `{"SANType": "nvme"}`
	mAPI.EXPECT().SupportsFeature(ctx, gomock.Any()).Return(true)
	mAPI.EXPECT().NetInterfaceGetDataLIFs(ctx, sa.NVMeTransport).Return(nil, errors.New("error getting dataLifs"))

	err := d.Initialize(ctx, tridentconfig.ContextCSI, configJSON, commonConfig, nil, BackendUUID)

	assert.ErrorContains(t, err, "error getting dataLifs")
}

func TestNVMeInitialize_NoDataLifs(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	commonConfig := &drivers.CommonStorageDriverConfig{
		StorageDriverName: "ontap-san",
		DriverContext:     tridentconfig.ContextCSI,
	}
	configJSON := `{"SANType": "nvme"}`
	mAPI.EXPECT().SupportsFeature(ctx, gomock.Any()).Return(true)
	mAPI.EXPECT().NetInterfaceGetDataLIFs(ctx, sa.NVMeTransport).Return(upDataLIFs(), nil)
	mAPI.EXPECT().SVMName().Return("svm")

	err := d.Initialize(ctx, tridentconfig.ContextCSI, configJSON, commonConfig, nil, BackendUUID)

	assert.ErrorContains(t, err, "no NVMe data LIFs found on SVM svm")
}

func TestNVMeInitialize_GetAggrNamesError(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	commonConfig := &drivers.CommonStorageDriverConfig{
		StorageDriverName: "ontap-san",
		DriverContext:     tridentconfig.ContextCSI,
	}
	configJSON := `{"SANType": "nvme"}`
	mAPI.EXPECT().SupportsFeature(ctx, gomock.Any()).Return(true)
	mAPI.EXPECT().NetInterfaceGetDataLIFs(ctx, sa.NVMeTransport).Return(upDataLIFs(mockIPs...), nil)
	mAPI.EXPECT().IsSVMDRCapable(ctx).Return(true, nil)
	mAPI.EXPECT().IsDisaggregated().Return(false).AnyTimes()
	mAPI.EXPECT().GetSVMAggregateNames(ctx).Return(nil, errors.New("failed to get aggrs"))

	err := d.Initialize(ctx, tridentconfig.ContextCSI, configJSON, commonConfig, nil, BackendUUID)

	assert.ErrorContains(t, err, "failed to get aggrs")
}

func TestNVMeInitialize_ValidateStoragePrefixError(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	d.Config.CommonStorageDriverConfig = nil
	commonConfig := &drivers.CommonStorageDriverConfig{
		StorageDriverName: "ontap-san",
		DriverContext:     tridentconfig.ContextCSI,
		StoragePrefix:     new("abc&$#"),
	}
	configJSON := `{"SANType": "nvme"}`
	mAPI.EXPECT().SupportsFeature(ctx, gomock.Any()).Return(true)
	mAPI.EXPECT().NetInterfaceGetDataLIFs(ctx, sa.NVMeTransport).Return(upDataLIFs(mockIPs...), nil)
	mAPI.EXPECT().IsSVMDRCapable(ctx).Return(true, nil)
	mAPI.EXPECT().GetSVMAggregateNames(ctx).Return([]string{"data"}, nil)
	mAPI.EXPECT().GetSVMAggregateAttributes(ctx).Return(nil, nil)
	mAPI.EXPECT().SVMName().Return("svm")
	mAPI.EXPECT().IsDisaggregated().Return(false).AnyTimes()

	err := d.Initialize(ctx, tridentconfig.ContextCSI, configJSON, commonConfig, nil, BackendUUID)

	assert.ErrorContains(t, err, "storage prefix may only contain letters/digits/underscore/dash")
}

func TestNVMeInitialize_Success(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	commonConfig := &drivers.CommonStorageDriverConfig{
		StorageDriverName: "ontap-san",
		DriverContext:     tridentconfig.ContextCSI,
	}
	configJSON := `{"SANType": "nvme"}`
	mAPI.EXPECT().SupportsFeature(ctx, gomock.Any()).Return(true)
	mAPI.EXPECT().NetInterfaceGetDataLIFs(ctx, sa.NVMeTransport).Return(upDataLIFs(mockIPs...), nil)
	mAPI.EXPECT().IsSVMDRCapable(ctx).Return(true, nil)
	mAPI.EXPECT().GetSVMAggregateNames(ctx).Return([]string{"data"}, nil)
	mAPI.EXPECT().GetSVMAggregateAttributes(ctx).Return(nil, nil)
	mAPI.EXPECT().SVMName().Return("svm")
	mAPI.EXPECT().IsDisaggregated().Return(false).AnyTimes()
	mAPI.EXPECT().EmsAutosupportLog(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(),
		gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes()
	mAPI.EXPECT().GetSVMUUID().Return("svm-uuid")

	err := d.Initialize(ctx, tridentconfig.ContextCSI, configJSON, commonConfig, nil, BackendUUID)

	assert.NoError(t, err, "Failed to initialize NVMe driver.")
	assert.True(t, d.Initialized(), "NVMe driver is not initialized.")
	assert.Equal(t, defaultNamespacesPerSuperSubsystem, d.maxNamespacesPerSuperSubsystem)
}

func TestNVMeInitialize_PersistedBackendName(t *testing.T) {
	const persistedName = "ontapsan_1.1.1.1"

	tests := []struct {
		name           string
		refresh        bool
		configuredName string
		expectedName   string
	}{
		{"RefreshEnabled", true, "", persistedName},
		{"RefreshDisabled", false, "", "ontapsan_0.0.0.0"},
		{"NamedBackend", true, "named", "named"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			orig := tridentconfig.EnableDataLIFRefresh
			tridentconfig.EnableDataLIFRefresh = tt.refresh
			defer func() { tridentconfig.EnableDataLIFRefresh = orig }()

			d, mAPI := newNVMeDriverAndMockApi(t)
			d.Config.CommonStorageDriverConfig = nil
			commonConfig := &drivers.CommonStorageDriverConfig{
				StorageDriverName: "ontap-san",
				DriverContext:     tridentconfig.ContextCSI,
				BackendName:       tt.configuredName,
				StoragePrefix:     new("trident_"),
			}
			configJSON := `{"SANType": "nvme", "storage": [{}]}`
			mAPI.EXPECT().SupportsFeature(gomock.Any(), gomock.Any()).Return(true)
			mAPI.EXPECT().NetInterfaceGetDataLIFs(gomock.Any(), sa.NVMeTransport).Return(upDataLIFs(mockIPs...), nil)
			mAPI.EXPECT().IsSVMDRCapable(gomock.Any()).Return(true, nil)
			mAPI.EXPECT().GetSVMAggregateNames(gomock.Any()).Return([]string{"data"}, nil)
			mAPI.EXPECT().GetSVMAggregateAttributes(gomock.Any()).Return(nil, nil)
			mAPI.EXPECT().SVMName().Return("svm").AnyTimes()
			mAPI.EXPECT().IsDisaggregated().Return(false).AnyTimes()
			mAPI.EXPECT().EmsAutosupportLog(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(),
				gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes()
			mAPI.EXPECT().GetSVMUUID().Return("svm-uuid").AnyTimes()

			err := d.Initialize(storage.WithPersistedBackendName(ctx, persistedName), tridentconfig.ContextCSI,
				configJSON, commonConfig, nil, BackendUUID)

			assert.NoError(t, err)
			assert.Equal(t, tt.expectedName, d.BackendName())
			assert.Contains(t, d.virtualPools, tt.expectedName+"_pool_0")
		})
	}
}

func TestNVMeInitialize_ValidMaxNamespacesPerSuperSubsystemIsStored(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	d.Config.MaxNamespacesPerSuperSubsystem = "100"
	commonConfig := &drivers.CommonStorageDriverConfig{
		StorageDriverName: "ontap-san",
		DriverContext:     tridentconfig.ContextCSI,
	}
	configJSON := `{"SANType": "nvme"}`
	mAPI.EXPECT().SupportsFeature(ctx, gomock.Any()).Return(true)
	mAPI.EXPECT().NetInterfaceGetDataLIFs(ctx, sa.NVMeTransport).Return(upDataLIFs(mockIPs...), nil)
	mAPI.EXPECT().IsSVMDRCapable(ctx).Return(true, nil)
	mAPI.EXPECT().GetSVMAggregateNames(ctx).Return([]string{"data"}, nil)
	mAPI.EXPECT().GetSVMAggregateAttributes(ctx).Return(nil, nil)
	mAPI.EXPECT().SVMName().Return("svm")
	mAPI.EXPECT().IsDisaggregated().Return(false).AnyTimes()
	mAPI.EXPECT().EmsAutosupportLog(ctx, gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(),
		gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes()
	mAPI.EXPECT().GetSVMUUID().Return("svm-uuid")

	err := d.Initialize(ctx, tridentconfig.ContextCSI, configJSON, commonConfig, nil, BackendUUID)

	assert.NoError(t, err, "Failed to initialize NVMe driver.")
	assert.True(t, d.Initialized(), "NVMe driver is not initialized.")
	assert.Equal(t, int64(100), d.maxNamespacesPerSuperSubsystem)
}

func TestNVMeInitialize_BelowMinMaxNamespacesPerSuperSubsystemIsRejected(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	d.Config.MaxNamespacesPerSuperSubsystem = "49"
	commonConfig := &drivers.CommonStorageDriverConfig{
		StorageDriverName: "ontap-san",
		DriverContext:     tridentconfig.ContextCSI,
	}
	mAPI.EXPECT().IsDisaggregated().Return(false).AnyTimes()

	err := d.Initialize(ctx, tridentconfig.ContextCSI, `{"SANType": "nvme"}`, commonConfig, nil, BackendUUID)

	assert.ErrorContains(t, err, "minimum is 50")
	assert.False(t, d.Initialized())
}

func TestNVMeInitialize_WithNameTemplate(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	mAPI := mockapi.NewMockOntapAPI(mockCtrl)
	mAPI.EXPECT().IsREST().AnyTimes().Return(false)
	d := newNVMeDriver(mAPI, nil, nil)
	stopTelemetryOnCleanup(t, d)
	d.Config.CommonStorageDriverConfig = nil
	defer mockCtrl.Finish()
	commonConfig := &drivers.CommonStorageDriverConfig{
		StorageDriverName: "ontap-san",
		DriverContext:     tridentconfig.ContextCSI,
		StoragePrefix:     new("storagePrefix_"),
	}
	configJSON := `
	{
		"SANType": "nvme",
		"defaults": {
				"nameTemplate": "{{.config.StorageDriverName}}_{{.labels.Cluster}}_{{.volume.Namespace}}_{{.volume.RequestName}}"
		}
	}`
	mAPI.EXPECT().SupportsFeature(ctx, gomock.Any()).Return(true)
	mAPI.EXPECT().NetInterfaceGetDataLIFs(ctx, sa.NVMeTransport).Return(upDataLIFs(mockIPs...), nil)
	mAPI.EXPECT().IsSVMDRCapable(ctx).Return(true, nil)
	mAPI.EXPECT().GetSVMAggregateNames(ctx).Return([]string{"data"}, nil)
	mAPI.EXPECT().GetSVMAggregateAttributes(ctx).Return(nil, nil)
	mAPI.EXPECT().SVMName().Return("svm")
	mAPI.EXPECT().IsDisaggregated().Return(false).AnyTimes()
	mAPI.EXPECT().EmsAutosupportLog(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(),
		gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes()
	mAPI.EXPECT().GetSVMUUID().Return("svm-uuid")

	err := d.Initialize(ctx, tridentconfig.ContextCSI, configJSON, commonConfig, nil, BackendUUID)

	assert.NoError(t, err, "Failed to initialize NVMe driver.")
	assert.True(t, d.Initialized(), "NVMe driver is not initialized.")

	nameTemplate := "{{.config.StorageDriverName}}_{{.labels.Cluster}}_{{.volume.Namespace}}_{{.volume.RequestName}}_{{slice .volume.Name 4 9}}"
	assert.Equal(t, nameTemplate, d.physicalPools["data"].InternalAttributes()[NameTemplate])
}

func TestNVMeInitialize_NameTemplateDefineInStoragePool(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	mAPI := mockapi.NewMockOntapAPI(mockCtrl)
	mAPI.EXPECT().IsREST().AnyTimes().Return(false)
	d := newNVMeDriver(mAPI, nil, nil)
	stopTelemetryOnCleanup(t, d)
	defer mockCtrl.Finish()
	commonConfig := &drivers.CommonStorageDriverConfig{
		StorageDriverName: "ontap-san",
		DriverContext:     tridentconfig.ContextCSI,
		StoragePrefix:     new("storagePrefix_"),
	}
	configJSON := `
	{
		"SANType": "nvme",
		"storage": [
	     {
	        "defaults":
	         {
	               "nameTemplate": "pool_{{.labels.Cluster}}_{{.volume.Namespace}}_{{.volume.RequestName}}"
	         }
	     }
	    ]
	}`
	mAPI.EXPECT().SupportsFeature(ctx, gomock.Any()).Return(true)
	mAPI.EXPECT().NetInterfaceGetDataLIFs(ctx, sa.NVMeTransport).Return(upDataLIFs(mockIPs...), nil)
	mAPI.EXPECT().IsSVMDRCapable(ctx).Return(true, nil)
	mAPI.EXPECT().GetSVMAggregateNames(ctx).Return([]string{"data"}, nil)
	mAPI.EXPECT().GetSVMAggregateAttributes(ctx).Return(nil, nil)
	mAPI.EXPECT().SVMName().Return("svm")
	mAPI.EXPECT().IsDisaggregated().Return(false).AnyTimes()
	mAPI.EXPECT().EmsAutosupportLog(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(),
		gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes()
	mAPI.EXPECT().GetSVMUUID().Return("svm-uuid")

	err := d.Initialize(ctx, tridentconfig.ContextCSI, configJSON, commonConfig, nil, BackendUUID)

	assert.NoError(t, err, "Failed to initialize NVMe driver.")
	assert.True(t, d.Initialized(), "NVMe driver is not initialized.")

	expectedNameTemplate := "pool_{{.labels.Cluster}}_{{.volume.Namespace}}_{{.volume.RequestName}}_{{slice .volume.Name 4 9}}"
	assert.NoError(t, err)
	for _, pool := range d.virtualPools {
		assert.Equal(t, expectedNameTemplate, pool.InternalAttributes()[NameTemplate])
	}
}

func TestNVMeInitialize_NameTemplateDefineInBothPool(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	mAPI := mockapi.NewMockOntapAPI(mockCtrl)
	mAPI.EXPECT().IsREST().AnyTimes().Return(false)
	d := newNVMeDriver(mAPI, nil, nil)
	stopTelemetryOnCleanup(t, d)
	defer mockCtrl.Finish()
	commonConfig := &drivers.CommonStorageDriverConfig{
		StorageDriverName: "ontap-san",
		DriverContext:     tridentconfig.ContextCSI,
		StoragePrefix:     new("storagePrefix_"),
	}
	configJSON := `
	{
		"SANType": "nvme",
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
	    ]
	}`
	mAPI.EXPECT().SupportsFeature(ctx, gomock.Any()).Return(true)
	mAPI.EXPECT().NetInterfaceGetDataLIFs(ctx, sa.NVMeTransport).Return(upDataLIFs(mockIPs...), nil)
	mAPI.EXPECT().IsSVMDRCapable(ctx).Return(true, nil)
	mAPI.EXPECT().GetSVMAggregateNames(ctx).Return([]string{"data"}, nil)
	mAPI.EXPECT().GetSVMAggregateAttributes(ctx).Return(nil, nil)
	mAPI.EXPECT().SVMName().Return("svm")
	mAPI.EXPECT().IsDisaggregated().Return(false).AnyTimes()
	mAPI.EXPECT().EmsAutosupportLog(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(),
		gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes()
	mAPI.EXPECT().GetSVMUUID().Return("svm-uuid")

	err := d.Initialize(ctx, tridentconfig.ContextCSI, configJSON, commonConfig, nil, BackendUUID)

	assert.NoError(t, err, "Failed to initialize NVMe driver.")
	assert.True(t, d.Initialized(), "NVMe driver is not initialized.")

	expectedNameTemplate := "pool_{{.labels.Cluster}}_{{.volume.Namespace}}_{{.volume.RequestName}}_{{slice .volume.Name 4 9}}"
	assert.NoError(t, err)
	for _, pool := range d.virtualPools {
		assert.Equal(t, expectedNameTemplate, pool.InternalAttributes()[NameTemplate])
	}
}

func TestNVMeTerminate_Success(t *testing.T) {
	d, _ := newNVMeDriverAndMockApi(t)
	d.telemetry = NewOntapTelemetry(ctx, d)

	d.Terminate(ctx, "")

	assert.False(t, d.Initialized(), "NVMe driver is still running.")
}

func TestNVMeValidate_ReplicationValidationError(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	d.Config.ReplicationPolicy = "pol1"
	mAPI.EXPECT().SnapmirrorPolicyGet(ctx, gomock.Any()).Return(nil, errors.New("failed to get policy"))

	err := d.validate(ctx)

	assert.ErrorContains(t, err, "replication validation failed")
}

func TestNVMeValidate_SANValidationError(t *testing.T) {
	d, _ := newNVMeDriverAndMockApi(t)
	d.Config.SANType = "fcp"
	d.Config.UseCHAP = true

	err := d.validate(ctx)

	assert.Error(t, err, "SAN validation must have failed")
}

func TestNVMeValidate_StoragePoolError(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)
	d := newNVMeDriver(mockAPI, nil, nil)
	defer mockCtrl.Finish()
	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)
	mockAPI.EXPECT().IsSANOptimized().AnyTimes().Return(false)
	mockAPI.EXPECT().SupportsFeature(gomock.Any(), api.BalancedPlacement).Return(false).AnyTimes()
	pool1 := storage.NewStoragePool(nil, "pool1")
	pool1.InternalAttributes()[SnapshotPolicy] = ""
	d.virtualPools = map[string]storage.Pool{"pool1": pool1}

	err := d.validate(ctx)

	assert.ErrorContains(t, err, "storage pool validation failed")
}

func TestNVMeInitializeStoragePools_NameTemplatesAndLabels(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)
	d := newNVMeDriver(mockAPI, nil, nil)
	defer mockCtrl.Finish()
	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)
	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsSVMDRCapable(ctx).Return(true, nil).AnyTimes()
	mockAPI.EXPECT().GetSVMAggregateNames(ctx).AnyTimes().Return([]string{ONTAPTEST_VSERVER_AGGR_NAME}, nil)
	mockAPI.EXPECT().GetSVMAggregateAttributes(gomock.Any()).AnyTimes().Return(
		map[string]string{ONTAPTEST_VSERVER_AGGR_NAME: "vmdisk"}, nil,
	)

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
			"nvme-backend",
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
			"nvme-backend",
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
			"nvme-backend",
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
			"nvme-backend",
			"Base label is not set correctly",
			"Virtual pool label is not set correctly",
			"volume name is not set correctly",
			"volume name is not set correctly",
		}, // base and virtual labels
	}

	for _, test := range cases {
		t.Run(test.testName, func(t *testing.T) {
			d.Config.Labels = test.physicalPoolLabels
			d.Config.NameTemplate = test.physicalNameTemplate
			d.Config.Storage[0].Labels = test.virtualPoolLabels
			d.Config.Storage[0].NameTemplate = test.virtualNameTemplate
			_, physicalPools, virtualPools, err := InitializeStoragePoolsCommon(ctx, d, poolAttributes,
				test.backendName)
			assert.NoError(t, err, "Error is not nil")

			physicalPool := physicalPools["data"]
			label, err := physicalPool.GetTemplatizedLabelsJSON(ctx, "provisioning", 1023, templateData)
			assert.NoError(t, err, "Error is not nil")
			assert.Equal(t, test.physicalExpected, label, test.physicalErrorMessage)

			d.CreatePrepare(ctx, &volume, physicalPool)
			assert.Equal(t, volume.InternalName, test.volumeNamePhysicalExpected, test.physicalVolNameErrorMessage)

			virtualPool := virtualPools["nvme-backend_pool_0"]
			label, err = virtualPool.GetTemplatizedLabelsJSON(ctx, "provisioning", 1023, templateData)
			assert.NoError(t, err, "Error is not nil")
			assert.Equal(t, test.virtualExpected, label, test.virtualErrorMessage)

			d.CreatePrepare(ctx, &volume, virtualPool)
			assert.Equal(t, volume.InternalName, test.volumeNameVirtualExpected, test.virtualVolNameErrorMessage)
		})
	}
}

func TestNVMeGetStorageBackendSpecs(t *testing.T) {
	d := newNVMeDriver(nil, nil, nil)
	backend := storage.StorageBackend{}

	backend.ClearStoragePools()
	d.managedPool = getManagedPool(nil)

	assert.NoError(t, d.GetStorageBackendSpecs(ctx, &backend), "Backend specs not updated.")
}

func TestNVMeGetStorageBackendPhysicalPoolNames(t *testing.T) {
	d := newNVMeDriver(nil, nil, nil)
	assert.Equal(t, d.GetStorageBackendPhysicalPoolNames(ctx), []string{"pool1"}, "Physical pools are different.")
}

func TestNVMeGetStorageBackendPools(t *testing.T) {
	driver, mockAPI := newNVMeDriverAndMockApi(t)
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

func TestNVMeGetVolumeOpts(t *testing.T) {
	d := newNVMeDriver(nil, nil, nil)
	volConfig := storage.VolumeConfig{}
	assert.NotNil(t, d.GetVolumeOpts(ctx, &volConfig, nil), "Couldn't get VolumeOpts.")
}

func TestNVMeGetInternalVolumeName(t *testing.T) {
	d := newNVMeDriver(nil, nil, nil)
	volConfig := &storage.VolumeConfig{Name: "vol1"}
	pool := storage.NewStoragePool(nil, "dummyPool")

	result := d.GetInternalVolumeName(ctx, volConfig, pool)

	assert.Equal(t, result, "test_vol1", "Got different volume.")
}

func TestNVMeGetProtocol(t *testing.T) {
	d := newNVMeDriver(nil, nil, nil)
	assert.Equal(t, d.GetProtocol(ctx), tridentconfig.Block, "Incorrect protocol.")
}

func TestNVMeStoreConfig(t *testing.T) {
	d := newNVMeDriver(nil, nil, nil)
	persistentConfig := &storage.PersistentStorageBackendConfig{}

	d.StoreConfig(ctx, persistentConfig)

	assert.Equal(t, json.RawMessage("{}"), d.Config.CommonStorageDriverConfig.StoragePrefixRaw,
		"Raw prefix mismatch.")
	assert.Equal(t, d.Config, *persistentConfig.OntapConfig, "Ontap config mismatch.")
}

func TestNVMeStoreConfig_AutosizePolicy(t *testing.T) {
	d := newNVMeDriver(nil, nil, nil)
	autosizeConfig := &drivers.OntapAutosizeConfig{
		Mode:                 api.VolumeAutosizeModeGrow,
		GrowThresholdPercent: new(85),
		MaximumSize:          "120%",
	}
	d.Config.OntapAutosizePolicy = autosizeConfig
	persistentConfig := &storage.PersistentStorageBackendConfig{}

	d.StoreConfig(ctx, persistentConfig)

	if assert.NotNil(t, persistentConfig.OntapConfig) {
		assert.Equal(t, autosizeConfig, persistentConfig.OntapConfig.OntapAutosizePolicy)
	}
}

func TestNVMeGetUpdateType_InvalidUpdate(t *testing.T) {
	d1 := newNVMeDriver(nil, nil, nil)
	_, d2 := newMockOntapNASDriverWithSVM(t, "SVM1")

	bMap := d1.GetUpdateType(ctx, d2)

	assert.True(t, bMap.Contains(storage.InvalidUpdate), "Valid driver update.")
}

func TestNVMeGetUpdateType_OtherUpdates(t *testing.T) {
	d1 := newNVMeDriver(nil, nil, nil)
	d2 := newNVMeDriver(nil, nil, nil)

	d2.Config.DataLIF = "1.1.1.1"
	d2.Config.Password = "diff-password"
	d2.Config.Username = "diff-username"
	d2.Config.Credentials = map[string]string{"diff": "diff"}
	d2.Config.StoragePrefix = new("diff")

	bMap := d1.GetUpdateType(ctx, d2)

	assert.True(t, bMap.Contains(storage.PasswordChange), "Unchanged password.")
	assert.True(t, bMap.Contains(storage.UsernameChange), "Unchanged username.")
	assert.True(t, bMap.Contains(storage.CredentialsChange), "Unchanged credentials.")
	assert.True(t, bMap.Contains(storage.PrefixChange), "Unchanged prefix.")
}

func TestNVMeGetUpdateType_SVMChange(t *testing.T) {
	oldDriver := newNVMeDriver(nil, nil, nil)
	oldDriver.Config.SVM = "svm1"

	newDriver := newNVMeDriver(nil, nil, nil)
	newDriver.Config.SVM = "svm2"

	result := newDriver.GetUpdateType(ctx, oldDriver)

	assert.True(t, result.Contains(storage.SVMChange), "SVM change should be detected")
	assert.Equal(t, uint64(1), result.GetCardinality(), "only SVMChange should be set")
}

func TestNVMeGetUpdateType_SVMUUIDChange(t *testing.T) {
	oldDriver, mockOrig := newNVMeDriverAndMockApi(t)
	mockOrig.EXPECT().GetSVMUUID().AnyTimes().Return("svm-uuid-1")
	oldDriver.Config.SVM = "svm1"

	newDriver, mockNew := newNVMeDriverAndMockApi(t)
	mockNew.EXPECT().GetSVMUUID().AnyTimes().Return("svm-uuid-2")
	newDriver.Config.SVM = "svm1"

	result := newDriver.GetUpdateType(ctx, oldDriver)

	assert.True(t, result.Contains(storage.SVMChange), "SVM UUID change should be detected")
	assert.Equal(t, uint64(1), result.GetCardinality(), "only SVMChange should be set")
}

func TestNVMeGetUpdateType_CloneSplitDelayChange(t *testing.T) {
	for _, tt := range cloneSplitDelayUpdateTests {
		t.Run(tt.name, func(t *testing.T) {
			oldDriver := newNVMeDriver(nil, nil, nil)
			oldDriver.Config.CloneSplitDelay = tt.origDelay

			newDriver := newNVMeDriver(nil, nil, nil)
			newDriver.Config.CloneSplitDelay = tt.newDelay

			result := newDriver.GetUpdateType(ctx, oldDriver)

			assert.ElementsMatch(t, tt.expected, result.ToArray())
		})
	}
}

func TestNVMeGetUpdateType_NilDataLIF(t *testing.T) {
	d1 := newNVMeDriver(nil, nil, nil)
	d2 := newNVMeDriver(nil, nil, nil)

	d2.Config.DataLIF = ""

	bMap := d1.GetUpdateType(ctx, d2)

	assert.False(t, bMap.Contains(storage.InvalidVolumeAccessInfoChange), "Nil DataLIF should be valid.")
}

func TestNVMeGetUpdateType_AutosizeOnly(t *testing.T) {
	oldDriver := newNVMeDriver(nil, nil, nil)
	newDriver := newNVMeDriver(nil, nil, nil)
	newDriver.Config.OntapAutosizePolicy = &drivers.OntapAutosizeConfig{
		Mode:                 api.VolumeAutosizeModeGrow,
		GrowThresholdPercent: new(85),
		MaximumSize:          "120%",
	}

	result := newDriver.GetUpdateType(ctx, oldDriver)

	assert.Equal(t, uint64(0), result.GetCardinality(), "autosize-only backend update should be accepted")
}

func TestNVMeGetCommonConfig(t *testing.T) {
	d := newNVMeDriver(nil, nil, nil)
	assert.Equal(t, d.GetCommonConfig(ctx), d.Config.CommonStorageDriverConfig, "Driver configuration not found.")
}

func TestNVMeEstablishMirror_Errors(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	snapmirrorPolicy := &api.SnapmirrorPolicy{
		Type:             "async",
		CopyAllSnapshots: true,
	}

	// Empty replication policy and schedule trying out synchronously.
	mAPI.EXPECT().SVMName().Return("svm")
	err := d.EstablishMirror(ctx, "vol1", "vol1", "", "")
	assert.ErrorContains(t, err, "could not parse remoteVolumeHandle")

	// Empty replication policy and schedule trying out synchronously.
	d.Config.ReplicationPolicy = "pol1"
	mAPI.EXPECT().SnapmirrorPolicyGet(ctx, "pol1").Return(snapmirrorPolicy,
		errors.New("failed to get policy")).Times(2)
	mAPI.EXPECT().SVMName().Return("svm")

	err = d.EstablishMirror(ctx, "vol1", "vol1", "", "")

	assert.ErrorContains(t, err, "could not parse remoteVolumeHandle")

	// Empty replication policy and schedule trying out asynchronously.
	mAPI.EXPECT().SnapmirrorPolicyGet(ctx, "pol1").Return(snapmirrorPolicy, nil)
	mAPI.EXPECT().SVMName().Return("svm")
	err = d.EstablishMirror(ctx, "vol1", "vol1", "", "")
	assert.ErrorContains(t, err, "could not parse remoteVolumeHandle")

	// Non-empty replication schedule trying out asynchronously.
	mAPI.EXPECT().SnapmirrorPolicyGet(ctx, "pol1").Return(snapmirrorPolicy, nil)
	mAPI.EXPECT().JobScheduleExists(ctx, "sch1").Return(false, errors.New("failed to get schedule"))
	mAPI.EXPECT().SVMName().Return("svm")
	err = d.EstablishMirror(ctx, "vol1", "vol1", "", "sch1")
	assert.ErrorContains(t, err, "could not parse remoteVolumeHandle")
}

func TestNVMeReestablishMirror_Errors(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)

	// Empty replication policy and schedule trying out synchronously.
	mAPI.EXPECT().SVMName().Return("svm")
	err := d.ReestablishMirror(ctx, "vol1", "vol1", "", "")
	assert.ErrorContains(t, err, "could not parse remoteVolumeHandle")

	// Empty replication policy and schedule trying out synchronously.
	d.Config.ReplicationPolicy = "pol1"
	snapmirrorPolicy := &api.SnapmirrorPolicy{
		Type:             "async",
		CopyAllSnapshots: true,
	}
	mAPI.EXPECT().SnapmirrorPolicyGet(ctx, "pol1").Return(snapmirrorPolicy,
		errors.New("failed to get policy")).Times(2)
	mAPI.EXPECT().SVMName().Return("svm")
	err = d.ReestablishMirror(ctx, "vol1", "vol1", "", "")

	assert.ErrorContains(t, err, "could not parse remoteVolumeHandle")

	// Empty replication policy and schedule trying out asynchronously.
	mAPI.EXPECT().SnapmirrorPolicyGet(ctx, "pol1").Return(snapmirrorPolicy, nil)
	mAPI.EXPECT().SVMName().Return("svm")

	err = d.ReestablishMirror(ctx, "vol1", "vol1", "", "")

	assert.ErrorContains(t, err, "could not parse remoteVolumeHandle")

	// Non-empty replication schedule trying out asynchronously.
	mAPI.EXPECT().SnapmirrorPolicyGet(ctx, "pol1").Return(snapmirrorPolicy, nil)
	mAPI.EXPECT().JobScheduleExists(ctx, "sch1").Return(false, errors.New("failed to get schedule"))
	mAPI.EXPECT().SVMName().Return("svm")
	err = d.ReestablishMirror(ctx, "vol1", "vol1", "", "sch1")
	assert.ErrorContains(t, err, "could not parse remoteVolumeHandle")
}

func TestNVMePromoteMirror_Error(t *testing.T) {
	d := newNVMeDriver(nil, nil, nil)

	promote, err := d.PromoteMirror(ctx, "", "remoteHandle", "")

	assert.False(t, promote, "Mirror promotion succeeded.")
	assert.ErrorContains(t, err, "invalid volume name")
}

func TestNVMeGetMirrorStatus_Error(t *testing.T) {
	d := newNVMeDriver(nil, nil, nil)

	status, err := d.GetMirrorStatus(ctx, "", "remoteHandle")

	assert.Empty(t, status, "Mirror status non-empty.")
	assert.ErrorContains(t, err, "invalid volume name")
}

func TestNVMeReleaseMirror_Error(t *testing.T) {
	d := newNVMeDriver(nil, nil, nil)

	err := d.ReleaseMirror(ctx, "")

	assert.ErrorContains(t, err, "invalid volume name")
}

func TestNVMeGetReplicationDetails_Error(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	mAPI.EXPECT().SVMName().Return("svm")

	_, _, _, err := d.GetReplicationDetails(ctx, "", "remoteHandle")

	assert.ErrorContains(t, err, "invalid volume name")
}

func TestNVMeUpdateMirror_Error(t *testing.T) {
	d := newNVMeDriver(nil, nil, nil)

	err := d.UpdateMirror(ctx, "", "")

	assert.ErrorContains(t, err, "invalid volume name")
}

func TestNVMeCheckMirrorTransferState_Error(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	mAPI.EXPECT().SVMName().Return("svm")

	_, err := d.CheckMirrorTransferState(ctx, "")

	assert.ErrorContains(t, err, "invalid volume name")
}

func TestNVMeGetMirrorTransferTime_Error(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	mAPI.EXPECT().SVMName().Return("svm")

	_, err := d.GetMirrorTransferTime(ctx, "")

	assert.ErrorContains(t, err, "invalid volume name")
}

func getNVMeCreateArgs(d *NVMeStorageDriver) (storage.Pool, *storage.VolumeConfig, map[string]sa.Request) {
	pool1 := d.virtualPools["pool1"]
	volConfig := &storage.VolumeConfig{InternalName: "vol1", Size: "200000000"}
	volAttrs := map[string]sa.Request{}

	return pool1, volConfig, volAttrs
}

// testNVMeResumeNamespaceSize is the namespace size Create derives from the volume config the NVMe create
// tests share, so an existing namespace can be handed back at exactly the requested size.
const testNVMeResumeNamespaceSize = "200000000"

// expectExistingNVMeVolumeOnline sets up the reads a resumed create makes on a healthy existing FlexVol
// whose attributes already match the request. The label comment is the one attribute the shared test pool
// leaves unset on the existing volume, so its repair is allowed but not required.
func expectExistingNVMeVolumeOnline(mAPI *mockapi.MockOntapAPI, name string) {
	mAPI.EXPECT().VolumeWaitForStates(ctx, name, []string{"online"}, []string{"error"},
		gomock.Any()).Return("online", nil)
	mAPI.EXPECT().VolumeInfo(ctx, name).Return(&api.Volume{Name: name, Size: "10000000000000"}, nil)
	mAPI.EXPECT().VolumeSetComment(ctx, name, name, gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
}

// newMatchingNVMeNamespace returns the namespace NVMeNamespaceGetByName reports for one that matches the
// request the shared NVMe create tests make.
func newMatchingNVMeNamespace(t *testing.T, d *NVMeStorageDriver, nsPath string) *api.NVMeNamespace {
	comment, err := d.createNVMeNamespaceCommentString(ctx, map[string]string{
		nsAttributeFSType:    filesystem.Ext4,
		nsAttributeLUKS:      "",
		nsAttributeDriverCtx: string(d.Config.DriverContext),
	}, nsMaxCommentLength)
	assert.NoError(t, err, "could not build the namespace comment the driver stamps")

	return &api.NVMeNamespace{
		Name:      nsPath,
		UUID:      uuid.New().String(),
		Size:      testNVMeResumeNamespaceSize,
		OsType:    "linux",
		BlockSize: defaultNamespaceBlockSize,
		Comment:   comment,
	}
}

func TestNVMeCreate_VolumeExists(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	pool1, volConfig, volAttrs := getNVMeCreateArgs(d)
	nsPath := fmt.Sprintf("/vol/%s/namespace0", volConfig.InternalName)

	// Volume exists API error test case.
	mAPI.EXPECT().VolumeExists(ctx, volConfig.InternalName).Return(false, errors.New("api invocation error"))

	err := d.Create(ctx, volConfig, pool1, volAttrs)

	assert.ErrorContains(t, err, "api invocation error")

	// Volume and namespace both exist and match the request -- should return VolumeExistsError.
	threshold := 80
	d.Config.OntapAutosizePolicy = &drivers.OntapAutosizeConfig{
		Mode:                 api.VolumeAutosizeModeGrow,
		GrowThresholdPercent: &threshold,
		MaximumSize:          "50%",
	}
	existingNamespace := newMatchingNVMeNamespace(t, d, nsPath)
	volConfig.FileSystem = "ext4"
	mAPI.EXPECT().VolumeExists(ctx, volConfig.InternalName).Return(true, nil)
	mAPI.EXPECT().TieringPolicyValue(ctx).Return("TPolicy")
	expectExistingNVMeVolumeOnline(mAPI, volConfig.InternalName)
	mAPI.EXPECT().VolumeSetAutosizePolicy(ctx, volConfig.InternalName, gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, _, _ string, policy api.VolumeAutosizePolicy) error {
			assert.Equal(t, api.VolumeAutosizeModeGrow, policy.Mode)
			assert.Equal(t, threshold, policy.GrowThresholdPercent)
			return nil
		})
	mAPI.EXPECT().NVMeNamespaceGetByName(ctx, nsPath).Return(existingNamespace, nil)

	err = d.Create(ctx, volConfig, pool1, volAttrs)

	assert.True(t, drivers.IsVolumeExistsError(err), "Volume doesn't exist.")
	assert.Equal(t, existingNamespace.UUID, volConfig.AccessInfo.NVMeNamespaceUUID,
		"Namespace UUID should be populated when volume+namespace already exist")
	assert.Equal(t, nsPath, volConfig.InternalID,
		"InternalID should be the ONTAP namespace path when volume+namespace already exist")
	assert.Equal(t, api.VolumeAutosizeModeGrow, volConfig.OntapAutosizeMode)
	assert.Equal(t, strconv.Itoa(threshold), volConfig.OntapAutosizeGrowThresholdPercent)
	assert.Equal(t, "50%", volConfig.OntapAutosizeMaximumSize)
}

func TestNVMeCreate_ExistingNamespaceIsRestamped(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	pool1, volConfig, volAttrs := getNVMeCreateArgs(d)
	nsPath := fmt.Sprintf("/vol/%s/namespace0", volConfig.InternalName)

	// The namespace exists but carries no attributes, which is what Publish reads back, so it must be
	// restamped rather than destroyed.
	staleNamespace := newMatchingNVMeNamespace(t, d, nsPath)
	staleNamespace.Comment = ""

	mAPI.EXPECT().VolumeExists(ctx, volConfig.InternalName).Return(true, nil)
	mAPI.EXPECT().TieringPolicyValue(ctx).Return("TPolicy")
	expectExistingNVMeVolumeOnline(mAPI, volConfig.InternalName)
	mAPI.EXPECT().NVMeNamespaceGetByName(ctx, nsPath).Return(staleNamespace, nil)
	mAPI.EXPECT().NVMeNamespaceSetComment(ctx, nsPath, gomock.Any()).Return(nil)

	err := d.Create(ctx, volConfig, pool1, volAttrs)

	assert.NoError(t, err, "Create should restamp the existing namespace.")
	assert.Equal(t, staleNamespace.UUID, volConfig.AccessInfo.NVMeNamespaceUUID,
		"Namespace UUID should be recorded on the volume config")
}

func TestNVMeCreate_UndersizedNamespaceIsGrown(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	pool1, volConfig, volAttrs := getNVMeCreateArgs(d)
	nsPath := fmt.Sprintf("/vol/%s/namespace0", volConfig.InternalName)

	smallNamespace := newMatchingNVMeNamespace(t, d, nsPath)
	smallNamespace.Size = "100000000"

	mAPI.EXPECT().VolumeExists(ctx, volConfig.InternalName).Return(true, nil)
	mAPI.EXPECT().TieringPolicyValue(ctx).Return("TPolicy")
	expectExistingNVMeVolumeOnline(mAPI, volConfig.InternalName)
	mAPI.EXPECT().NVMeNamespaceGetByName(ctx, nsPath).Return(smallNamespace, nil)
	mAPI.EXPECT().NVMeNamespaceSetSize(ctx, smallNamespace.UUID, int64(200000000)).Return(nil)

	err := d.Create(ctx, volConfig, pool1, volAttrs)

	assert.True(t, drivers.IsVolumeExistsError(err),
		"An undersized namespace should be grown and reported as existing, got %v", err)
}

func TestNVMeCreate_UnusableNamespaceIsDestroyed(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	pool1, volConfig, volAttrs := getNVMeCreateArgs(d)
	nsPath := fmt.Sprintf("/vol/%s/namespace0", volConfig.InternalName)

	// A namespace ONTAP cannot shrink has to go, along with the FlexVol that contains it.
	bigNamespace := newMatchingNVMeNamespace(t, d, nsPath)
	bigNamespace.Size = "900000000"

	mAPI.EXPECT().VolumeExists(ctx, volConfig.InternalName).Return(true, nil)
	mAPI.EXPECT().TieringPolicyValue(ctx).Return("TPolicy")
	expectExistingNVMeVolumeOnline(mAPI, volConfig.InternalName)
	mAPI.EXPECT().NVMeNamespaceGetByName(ctx, nsPath).Return(bigNamespace, nil)
	mAPI.EXPECT().VolumeDestroy(gomock.Any(), volConfig.InternalName, true, false).Return(nil)

	err := d.Create(ctx, volConfig, pool1, volAttrs)

	assert.True(t, errors.IsVolumeCreatingError(err),
		"A destroyed namespace should leave the create retryable, got %v", err)
}

func TestNVMeCreate_UnusableNamespaceStillDeleting(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	pool1, volConfig, volAttrs := getNVMeCreateArgs(d)
	nsPath := fmt.Sprintf("/vol/%s/namespace0", volConfig.InternalName)

	bigNamespace := newMatchingNVMeNamespace(t, d, nsPath)
	bigNamespace.Size = "900000000"

	mAPI.EXPECT().VolumeExists(ctx, volConfig.InternalName).Return(true, nil)
	mAPI.EXPECT().TieringPolicyValue(ctx).Return("TPolicy")
	expectExistingNVMeVolumeOnline(mAPI, volConfig.InternalName)
	mAPI.EXPECT().NVMeNamespaceGetByName(ctx, nsPath).Return(bigNamespace, nil)
	// The FlexVol stays busy for the whole delete budget, so no create may be attempted on the name yet.
	mAPI.EXPECT().VolumeDestroy(gomock.Any(), volConfig.InternalName, true, false).
		Return(errors.New("API State: failure, Message: Volume busy., Code: 524486"))

	err := d.Create(ctx, volConfig, pool1, volAttrs)

	assert.True(t, errors.IsVolumeDeletingError(err),
		"A delete still in progress should be reported as such, got %v", err)
}

func TestNVMeCreate_VolumeStillCreatingIsRetryable(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	pool1, volConfig, volAttrs := getNVMeCreateArgs(d)

	// A FlexVol ONTAP has not brought online yet must be left alone: no namespace work and no destroy, so
	// gomock fails the test if either is attempted.
	mAPI.EXPECT().VolumeExists(ctx, volConfig.InternalName).Return(true, nil)
	mAPI.EXPECT().TieringPolicyValue(ctx).Return("TPolicy")
	mAPI.EXPECT().VolumeWaitForStates(ctx, volConfig.InternalName, []string{"online"}, []string{"error"},
		gomock.Any()).Return("creating", errors.New("timed out"))

	err := d.Create(ctx, volConfig, pool1, volAttrs)

	assert.True(t, errors.IsVolumeCreatingError(err), "expected VolumeCreatingError, got %v", err)
}

func TestNVMeCreate_ReconcileNamespace_ResumesNamespaceCreate(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	mAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)
	pool1, volConfig, volAttrs := getNVMeCreateArgs(d)
	nsPath := fmt.Sprintf("/vol/%s/namespace0", volConfig.InternalName)

	// FlexVol exists but namespace missing -> keep the FlexVol and resume namespace creation on it. No
	// VolumeDestroy and no VolumeCreate may be issued, so gomock fails the test if either is called.
	mAPI.EXPECT().VolumeExists(ctx, volConfig.InternalName).Return(true, nil)
	mAPI.EXPECT().TieringPolicyValue(ctx).Return("TPolicy")
	expectExistingNVMeVolumeOnline(mAPI, volConfig.InternalName)
	gomock.InOrder(
		mAPI.EXPECT().NVMeNamespaceGetByName(ctx, nsPath).Return(nil, nil),
		mAPI.EXPECT().NVMeNamespaceCreate(ctx, gomock.Any()).Return(nil),
		mAPI.EXPECT().NVMeNamespaceGetByName(ctx, nsPath).Return(
			&api.NVMeNamespace{Name: volConfig.InternalName, UUID: uuid.New().String()}, nil),
	)

	err := d.Create(ctx, volConfig, pool1, volAttrs)

	assert.NoError(t, err, "Create should resume namespace creation on the existing volume.")
}

func TestNVMeCreate_ResumeNamespaceCreate_NamespaceCreateFails(t *testing.T) {
	shortenCreateLookupWait(t)
	d, mAPI := newNVMeDriverAndMockApi(t)
	pool1, volConfig, volAttrs := getNVMeCreateArgs(d)
	nsPath := fmt.Sprintf("/vol/%s/namespace0", volConfig.InternalName)
	volConfig.BackendVolumeID = "volume-uuid"

	// FlexVol exists without its namespace, and ONTAP reports the namespace as already existing. The namespace
	// stays invisible, but an accepted namespace may simply not be visible yet, so the FlexVol is kept for the
	// retry: gomock fails the test on VolumeDestroy.
	mAPI.EXPECT().VolumeExists(ctx, volConfig.InternalName).Return(true, nil)
	mAPI.EXPECT().TieringPolicyValue(ctx).Return("TPolicy")
	expectExistingNVMeVolumeOnline(mAPI, volConfig.InternalName)
	mAPI.EXPECT().NVMeNamespaceGetByName(gomock.Any(), nsPath).Return(nil, nil).AnyTimes()
	mAPI.EXPECT().NVMeNamespaceCreate(ctx, gomock.Any()).Return(errors.AlreadyExistsError("namespace exists"))

	err := d.Create(ctx, volConfig, pool1, volAttrs)

	assert.True(t, errors.IsVolumeCreatingError(err),
		"a resumed namespace create that stays invisible must be retried on the same FlexVol, got %v", err)
	assert.Equal(t, "volume-uuid", volConfig.BackendVolumeID,
		"the ID of the FlexVol kept for the retry must stay on the volume config")
}

func TestNVMeCreate_ReconcileNamespace_LookupFailureStaysRetryable(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	pool1, volConfig, volAttrs := getNVMeCreateArgs(d)
	nsPath := fmt.Sprintf("/vol/%s/namespace0", volConfig.InternalName)

	// The FlexVol is healthy but its namespace cannot be read. Both stay in place, so the create has to remain
	// pinned to this pool; gomock fails the test if the FlexVol is destroyed.
	mAPI.EXPECT().VolumeExists(ctx, volConfig.InternalName).Return(true, nil)
	mAPI.EXPECT().TieringPolicyValue(ctx).Return("TPolicy")
	expectExistingNVMeVolumeOnline(mAPI, volConfig.InternalName)
	mAPI.EXPECT().NVMeNamespaceGetByName(ctx, nsPath).Return(nil, errors.New("read failed"))

	err := d.Create(ctx, volConfig, pool1, volAttrs)

	assert.True(t, errors.IsVolumeCreatingError(err), "expected VolumeCreatingError, got %v", err)
}

func TestNVMeCreate_ResumeNamespaceCreate_NamespaceCreateInProgress(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	pool1, volConfig, volAttrs := getNVMeCreateArgs(d)
	nsPath := fmt.Sprintf("/vol/%s/namespace0", volConfig.InternalName)

	// FlexVol exists without its namespace, and namespace create is already in progress. Leave the FlexVol;
	// gomock fails if VolumeDestroy is attempted.
	mAPI.EXPECT().VolumeExists(ctx, volConfig.InternalName).Return(true, nil)
	mAPI.EXPECT().TieringPolicyValue(ctx).Return("TPolicy")
	expectExistingNVMeVolumeOnline(mAPI, volConfig.InternalName)
	mAPI.EXPECT().NVMeNamespaceGetByName(ctx, nsPath).Return(nil, nil)
	mAPI.EXPECT().NVMeNamespaceCreate(ctx, gomock.Any()).
		Return(api.VolumeCreateJobExistsError("volume is busy creating NVMe namespace"))

	err := d.Create(ctx, volConfig, pool1, volAttrs)

	assert.True(t, errors.IsVolumeCreatingError(err), "expected VolumeCreatingError, got %v", err)
}

func TestNVMeCreate_ResumeNamespaceCreate_DuplicateIsReconciledOnRetry(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	pool1, volConfig, volAttrs := getNVMeCreateArgs(d)
	nsPath := fmt.Sprintf("/vol/%s/namespace0", volConfig.InternalName)

	// The namespace exists but was not visible to the first lookup, so the create fails as a duplicate. The
	// FlexVol must survive, and the namespace is reconciled by the next attempt, whose first lookup finds it:
	// gomock fails the test on VolumeDestroy or on any resize or comment write in this attempt.
	mAPI.EXPECT().VolumeExists(ctx, volConfig.InternalName).Return(true, nil)
	mAPI.EXPECT().TieringPolicyValue(ctx).Return("TPolicy")
	expectExistingNVMeVolumeOnline(mAPI, volConfig.InternalName)
	existing := newMatchingNVMeNamespace(t, d, nsPath)
	gomock.InOrder(
		mAPI.EXPECT().NVMeNamespaceGetByName(ctx, nsPath).Return(nil, nil),
		mAPI.EXPECT().NVMeNamespaceCreate(ctx, gomock.Any()).Return(errors.AlreadyExistsError("duplicate entry")),
		mAPI.EXPECT().NVMeNamespaceGetByName(gomock.Any(), nsPath).Return(existing, nil).AnyTimes(),
	)

	err := d.Create(ctx, volConfig, pool1, volAttrs)

	assert.True(t, errors.IsVolumeCreatingError(err),
		"a namespace that turns out to exist must be reconciled on the retry, got %v", err)
}

func TestNVMeCreate_ReconcileNamespace_HardCreateFailureRollsBack(t *testing.T) {
	shortenCreateLookupWait(t)
	d, mAPI := newNVMeDriverAndMockApi(t)
	pool1, volConfig, volAttrs := getNVMeCreateArgs(d)
	nsPath := fmt.Sprintf("/vol/%s/namespace0", volConfig.InternalName)
	volConfig.BackendVolumeID = "volume-uuid"

	// An earlier attempt left the FlexVol without its namespace. A namespace create that fails for good
	// (not as a duplicate) must remove the FlexVol and report that failure, not hand the core a retryable
	// error that would loop forever.
	mAPI.EXPECT().VolumeExists(ctx, volConfig.InternalName).Return(true, nil).Times(1)
	mAPI.EXPECT().TieringPolicyValue(ctx).Return("TPolicy")
	expectExistingNVMeVolumeOnline(mAPI, volConfig.InternalName)
	mAPI.EXPECT().NVMeNamespaceGetByName(gomock.Any(), nsPath).Return(nil, nil).AnyTimes()
	mAPI.EXPECT().NVMeNamespaceCreate(ctx, gomock.Any()).Return(errors.New("failed to create namespace"))
	mAPI.EXPECT().VolumeDestroyByUUID(gomock.Any(), "volume-uuid", volConfig.InternalName, true, false).Return(nil)

	err := d.Create(ctx, volConfig, pool1, volAttrs)

	assert.ErrorContains(t, err, "failed to create namespace")
	assert.False(t, errors.IsVolumeCreatingError(err),
		"a hard namespace failure must not be retryable after cleanup, got %v", err)
	assert.False(t, errors.IsVolumeDeletingError(err),
		"a confirmed cleanup must not report deletion still in progress, got %v", err)
	assert.Empty(t, volConfig.BackendVolumeID,
		"the ID of a destroyed FlexVol must not be left on the volume config")
}

func TestNVMeCreate_ReconcileNamespace_MirrorDestination(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	pool1, volConfig, volAttrs := getNVMeCreateArgs(d)
	volConfig.IsMirrorDestination = true

	// Mirror destination: volume exists -> skip namespace check, return VolumeExistsError
	threshold := 80
	d.Config.OntapAutosizePolicy = &drivers.OntapAutosizeConfig{
		Mode:                 api.VolumeAutosizeModeGrow,
		GrowThresholdPercent: &threshold,
		MaximumSize:          "50%",
	}
	mAPI.EXPECT().VolumeExists(ctx, volConfig.InternalName).Return(true, nil)

	err := d.Create(ctx, volConfig, pool1, volAttrs)

	assert.True(t, drivers.IsVolumeExistsError(err))
	assert.Equal(t, api.VolumeAutosizeModeGrow, volConfig.OntapAutosizeMode)
	assert.Equal(t, strconv.Itoa(threshold), volConfig.OntapAutosizeGrowThresholdPercent)
	assert.Equal(t, "50%", volConfig.OntapAutosizeMaximumSize)
}

func TestNVMeCreate_NamespaceRepairFailureDestroysLeftover(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	pool1, volConfig, volAttrs := getNVMeCreateArgs(d)
	nsPath := fmt.Sprintf("/vol/%s/namespace0", volConfig.InternalName)

	smallNamespace := newMatchingNVMeNamespace(t, d, nsPath)
	smallNamespace.Size = "1000"

	// The namespace is smaller than requested and cannot be grown (for instance, no room). Leaving it pinned to
	// this pool could wait on it forever, so the leftover is removed and the create retried clean.
	mAPI.EXPECT().VolumeExists(ctx, volConfig.InternalName).Return(true, nil)
	mAPI.EXPECT().TieringPolicyValue(ctx).Return("TPolicy")
	expectExistingNVMeVolumeOnline(mAPI, volConfig.InternalName)
	mAPI.EXPECT().NVMeNamespaceGetByName(ctx, nsPath).Return(smallNamespace, nil)
	mAPI.EXPECT().NVMeNamespaceSetSize(ctx, smallNamespace.UUID, gomock.Any()).Return(errors.New("no space to grow"))
	mAPI.EXPECT().VolumeDestroy(gomock.Any(), volConfig.InternalName, true, false).Return(nil)

	err := d.Create(ctx, volConfig, pool1, volAttrs)

	assert.True(t, errors.IsVolumeCreatingError(err), "expected a clean retry after cleanup, got %v", err)
}

func TestNVMeCreate_UnusableNamespaceDestroyFails(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	pool1, volConfig, volAttrs := getNVMeCreateArgs(d)
	nsPath := fmt.Sprintf("/vol/%s/namespace0", volConfig.InternalName)

	bigNamespace := newMatchingNVMeNamespace(t, d, nsPath)
	bigNamespace.Size = "900000000"

	mAPI.EXPECT().VolumeExists(ctx, volConfig.InternalName).Return(true, nil)
	mAPI.EXPECT().TieringPolicyValue(ctx).Return("TPolicy")
	expectExistingNVMeVolumeOnline(mAPI, volConfig.InternalName)
	mAPI.EXPECT().NVMeNamespaceGetByName(ctx, nsPath).Return(bigNamespace, nil)
	mAPI.EXPECT().VolumeDestroy(gomock.Any(), volConfig.InternalName, true, false).Return(fmt.Errorf("destroy failed"))

	err := d.Create(ctx, volConfig, pool1, volAttrs)

	assert.ErrorContains(t, err, "could not destroy unusable volume")
}

func TestNVMeCreate_InvalidVolHandle(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	pool1, volConfig, volAttrs := getNVMeCreateArgs(d)
	volConfig.PeerVolumeHandle = "volHandle"

	mAPI.EXPECT().TieringPolicyValue(ctx).Return("TPolicy")
	mAPI.EXPECT().VolumeExists(ctx, volConfig.InternalName).Return(false, nil)
	mAPI.EXPECT().SVMName().Return("svm")

	err := d.Create(ctx, volConfig, pool1, volAttrs)

	assert.ErrorContains(t, err, "invalid volume handle")
}

func TestNVMeCreate_GetPoolsError(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	_, volConfig, volAttrs := getNVMeCreateArgs(d)
	pool1 := storage.NewStoragePool(nil, "invalid-pool")

	mAPI.EXPECT().VolumeExists(ctx, volConfig.InternalName).Return(false, nil)

	err := d.Create(ctx, volConfig, pool1, volAttrs)

	assert.ErrorContains(t, err, "could not find pool")
}

func TestNVMeCreate_InvalidSnapshotReserve(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	pool1, volConfig, volAttrs := getNVMeCreateArgs(d)
	pool1.InternalAttributes()[SnapshotReserve] = "snapReserve"

	mAPI.EXPECT().VolumeExists(ctx, volConfig.InternalName).Return(false, nil)

	err := d.Create(ctx, volConfig, pool1, volAttrs)

	assert.ErrorContains(t, err, "invalid value for snapshotReserve")
}

func TestNVMeCreate_AutosizeMaximumBelowFlexvolSize(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	pool1, volConfig, volAttrs := getNVMeCreateArgs(d)
	threshold := 80
	d.Config.OntapAutosizePolicy = &drivers.OntapAutosizeConfig{
		Mode:                 api.VolumeAutosizeModeGrow,
		GrowThresholdPercent: &threshold,
		MaximumSize:          "1Mi",
	}

	mAPI.EXPECT().VolumeExists(ctx, volConfig.InternalName).Return(false, nil)
	mAPI.EXPECT().VolumeCreate(gomock.Any(), gomock.Any()).Times(0)

	err := d.Create(ctx, volConfig, pool1, volAttrs)

	assert.ErrorContains(t, err, "ontapAutosize maximum 1048576 bytes is below required FlexVol size")
}

func TestNVMeCreate_VolSize(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	pool1, volConfig, volAttrs := getNVMeCreateArgs(d)

	mAPI.EXPECT().VolumeExists(ctx, volConfig.InternalName).Return(false, nil).AnyTimes()

	// Convert volume size error.
	volConfig.Size = "convert-size"

	err := d.Create(ctx, volConfig, pool1, volAttrs)

	assert.ErrorContains(t, err, "could not convert volume size")

	// Invalid volume size error.
	volConfig.Size = "-100"

	err = d.Create(ctx, volConfig, pool1, volAttrs)

	assert.ErrorContains(t, err, "invalid size")

	// Required volume size more than backend config volume size.
	volConfig.Size = "200000000"
	d.Config.LimitVolumeSize = "2000"

	err = d.Create(ctx, volConfig, pool1, volAttrs)
	isUnsupportedErr, _ := errors.HasUnsupportedCapacityRangeError(err)

	assert.True(t, isUnsupportedErr, "Volume size as per backend config.")
}

func TestNVMeCreate_InvalidEncryptionValue(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	pool1, volConfig, volAttrs := getNVMeCreateArgs(d)
	pool1.InternalAttributes()[Encryption] = "encrypt"

	mAPI.EXPECT().VolumeExists(ctx, volConfig.InternalName).Return(false, nil)

	err := d.Create(ctx, volConfig, pool1, volAttrs)

	assert.ErrorContains(t, err, "invalid boolean value for encryption")
}

func TestNVMeCreate_InvalidFSType(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	pool1, volConfig, volAttrs := getNVMeCreateArgs(d)
	pool1.InternalAttributes()[FileSystemType] = "fake-fs"

	mAPI.EXPECT().VolumeExists(ctx, volConfig.InternalName).Return(false, nil)

	err := d.Create(ctx, volConfig, pool1, volAttrs)

	assert.ErrorContains(t, err, "unsupported fileSystemType option")
}

func TestNVMeCreate_BothQoSPolicyError(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	pool1, volConfig, volAttrs := getNVMeCreateArgs(d)
	pool1.InternalAttributes()[QosPolicy] = "QoSPol1"
	pool1.InternalAttributes()[AdaptiveQosPolicy] = "AQoSPol1"

	mAPI.EXPECT().VolumeExists(ctx, volConfig.InternalName).Return(false, nil)
	mAPI.EXPECT().TieringPolicyValue(ctx).Return("TPolicy")

	err := d.Create(ctx, volConfig, pool1, volAttrs)

	assert.ErrorContains(t, err, "only one kind of QoS policy group may be defined")
}

func TestNVMeCreate_AggSpaceError(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	pool1, volConfig, volAttrs := getNVMeCreateArgs(d)
	d.Config.LimitAggregateUsage = "10000000"

	mAPI.EXPECT().TieringPolicyValue(ctx).Return("TPolicy")
	mAPI.EXPECT().VolumeExists(ctx, volConfig.InternalName).Return(false, nil)
	mAPI.EXPECT().GetSVMAggregateSpace(ctx, gomock.Any()).Return(nil, errors.New("failed to get aggr space"))

	err := d.Create(ctx, volConfig, pool1, volAttrs)

	assert.ErrorContains(t, err, "failed to get aggr space")
}

func TestNVMeCreate_LongLabelError(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	pool1, volConfig, volAttrs := getNVMeCreateArgs(d)

	longLabelVal := "thisIsATestLabelWhoseLengthShouldExceed1023Characters_AddingSomeRandomCharacters_" +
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
	labelMap := map[string]string{"key": longLabelVal}
	pool1.Attributes()[sa.Labels] = sa.NewLabelOffer(labelMap)

	mAPI.EXPECT().TieringPolicyValue(ctx).Return("TPolicy")
	mAPI.EXPECT().VolumeExists(ctx, volConfig.InternalName).Return(false, nil)

	err := d.Create(ctx, volConfig, pool1, volAttrs)

	assert.ErrorContains(t, err, "exceeds the character limit")
}

func TestNVMeCreate_PhysicalPoolFailureTriesOnlyThatAggregate(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	aggr1 := storage.NewStoragePool(nil, "aggr1")
	aggr1.InternalAttributes()[FileSystemType] = filesystem.Ext4
	aggr2 := storage.NewStoragePool(nil, "aggr2")
	aggr2.InternalAttributes()[FileSystemType] = filesystem.Ext4
	d.physicalPools = map[string]storage.Pool{"aggr1": aggr1, "aggr2": aggr2}
	d.virtualPools = map[string]storage.Pool{}
	volConfig := &storage.VolumeConfig{InternalName: "vol1", Size: "200000000"}

	mAPI.EXPECT().TieringPolicyValue(ctx).Return("TPolicy")
	mAPI.EXPECT().VolumeExists(ctx, volConfig.InternalName).Return(false, nil)
	mAPI.EXPECT().VolumeCreate(ctx, gomock.Any()).DoAndReturn(
		func(_ context.Context, volume api.Volume) (string, error) {
			assert.Equal(t, []string{"aggr1"}, volume.Aggregates)
			return "", errors.New("volume create failed")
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

func TestNVMeCreate_VolumeCreateAPIError(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	pool1, volConfig, volAttrs := getNVMeCreateArgs(d)

	mAPI.EXPECT().TieringPolicyValue(ctx).Return("TPolicy")
	mAPI.EXPECT().VolumeExists(ctx, volConfig.InternalName).Return(false, nil)
	mAPI.EXPECT().VolumeCreate(ctx, gomock.Any()).Return("", errors.New("volume create failed"))

	err := d.Create(ctx, volConfig, pool1, volAttrs)

	assert.ErrorContains(t, err, "volume create failed")
}

func TestNVMeCreate_VolumeCreateInProgress(t *testing.T) {
	// An async ONTAP job is already creating this volume. The driver must report the volume as still being
	// created and leave it alone: no namespace create and no VolumeDestroy, so gomock fails on either call.
	d, mAPI := newNVMeDriverAndMockApi(t)
	pool1, volConfig, volAttrs := getNVMeCreateArgs(d)

	mAPI.EXPECT().TieringPolicyValue(ctx).Return("TPolicy")
	mAPI.EXPECT().VolumeExists(ctx, volConfig.InternalName).Return(false, nil)
	mAPI.EXPECT().VolumeCreate(ctx, gomock.Any()).Return("",
		api.VolumeCreateJobExistsError("volume is busy: Volume is busy with a volume create, job ID [abc]"))

	err := d.Create(ctx, volConfig, pool1, volAttrs)

	assert.True(t, errors.IsVolumeCreatingError(err), "expected VolumeCreatingError, got %v", err)
}

func TestNVMeCreate_NamespaceCreateInProgress(t *testing.T) {
	// Namespace create is already running on this FlexVol. Leave the volume; gomock fails if VolumeDestroy
	// is attempted.
	d, mAPI := newNVMeDriverAndMockApi(t)
	pool1, volConfig, volAttrs := getNVMeCreateArgs(d)

	mAPI.EXPECT().TieringPolicyValue(ctx).Return("TPolicy")
	mAPI.EXPECT().VolumeExists(ctx, volConfig.InternalName).Return(false, nil)
	mAPI.EXPECT().VolumeCreate(ctx, gomock.Any()).Return("", nil)
	mAPI.EXPECT().NVMeNamespaceCreate(ctx, gomock.Any()).
		Return(api.VolumeCreateJobExistsError("volume is busy creating NVMe namespace"))

	err := d.Create(ctx, volConfig, pool1, volAttrs)

	assert.True(t, errors.IsVolumeCreatingError(err), "expected VolumeCreatingError, got %v", err)
}

func TestNVMeCreate_NamespaceAlreadyExistsKeepsFlexvolOnAFreshCreate(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	pool1, volConfig, volAttrs := getNVMeCreateArgs(d)

	// ONTAP says the namespace already exists, so it may be one an earlier attempt had accepted: even on a fresh
	// create the FlexVol is kept and the retry reconciles the namespace. gomock fails the test on any destroy,
	// and on a second VolumeCreate for another pool.
	mAPI.EXPECT().TieringPolicyValue(ctx).Return("TPolicy")
	mAPI.EXPECT().VolumeExists(ctx, volConfig.InternalName).Return(false, nil)
	mAPI.EXPECT().VolumeCreate(ctx, gomock.Any()).Return("volume-uuid", nil)
	mAPI.EXPECT().NVMeNamespaceCreate(ctx, gomock.Any()).Return(errors.AlreadyExistsError("namespace exists"))

	err := d.Create(ctx, volConfig, pool1, volAttrs)

	assert.True(t, errors.IsVolumeCreatingError(err), "expected VolumeCreatingError, got %v", err)
	assert.Equal(t, "volume-uuid", volConfig.BackendVolumeID)
}

func TestNVMeCreate_NamespaceCreateAPIError(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	pool1, volConfig, volAttrs := getNVMeCreateArgs(d)

	mAPI.EXPECT().TieringPolicyValue(ctx).Return("TPolicy").Times(2)
	mAPI.EXPECT().VolumeExists(ctx, volConfig.InternalName).Return(false, nil).Times(2)
	mAPI.EXPECT().VolumeCreate(ctx, gomock.Any()).Return("volume-uuid", nil).Times(2)
	mAPI.EXPECT().NVMeNamespaceCreate(ctx, gomock.Any()).
		Return(errors.New("failed to create namespace")).
		Times(2)
	// Volume destroy error test case. The FlexVol is destroyed by the UUID VolumeCreate reported.
	mAPI.EXPECT().VolumeDestroyByUUID(gomock.Any(), "volume-uuid", gomock.Any(), true, false).
		Return(errors.New("failed to delete volume"))

	err := d.Create(ctx, volConfig, pool1, volAttrs)

	assert.ErrorContains(t, err, "failed to create namespace")

	// A confirmed delete lets the pool loop finish with a terminal create error.
	mAPI.EXPECT().VolumeDestroyByUUID(gomock.Any(), "volume-uuid", gomock.Any(), true, false).Return(nil)

	err = d.Create(ctx, volConfig, pool1, volAttrs)
	assert.ErrorContains(t, err, "failed to create namespace")
	assert.False(t, errors.IsVolumeCreatingError(err),
		"a confirmed delete must not make a hard namespace failure retryable, got %v", err)
	assert.False(t, errors.IsVolumeDeletingError(err),
		"a confirmed delete must not report deletion still in progress, got %v", err)
	assert.Empty(t, volConfig.BackendVolumeID,
		"the ID of a destroyed FlexVol must not be left on the volume config")
}

func TestNVMeCreate_NamespaceCreateAPIErrorTriesNextAggregate(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	_, volConfig, volAttrs := getNVMeCreateArgs(d)

	backend := storage.NewTestStorageBackend()
	backend.SetName("test-backend")
	pool1 := storage.NewStoragePool(backend, "pool1")
	pool1.InternalAttributes()[FileSystemType] = filesystem.Ext4
	pool2 := storage.NewStoragePool(backend, "pool2")
	pool2.InternalAttributes()[FileSystemType] = filesystem.Ext4

	virtualPool := storage.NewStoragePool(backend, "virtual")
	virtualPool.InternalAttributes()[FileSystemType] = filesystem.Ext4
	d.virtualPools = map[string]storage.Pool{"virtual": virtualPool}
	d.physicalPools = map[string]storage.Pool{"pool1": pool1, "pool2": pool2}

	mAPI.EXPECT().TieringPolicyValue(ctx).Return("TPolicy")
	// The first lookup is Create's own existence check; the two that follow are the waits for each
	// aggregate's rollback to confirm the FlexVol is gone.
	mAPI.EXPECT().VolumeExists(ctx, volConfig.InternalName).Return(false, nil).Times(1)
	mAPI.EXPECT().VolumeCreate(ctx, gomock.Any()).Return("volume-uuid", nil).Times(2)
	mAPI.EXPECT().NVMeNamespaceCreate(ctx, gomock.Any()).
		Return(errors.New("failed to create namespace")).Times(2)
	mAPI.EXPECT().VolumeDestroyByUUID(gomock.Any(), "volume-uuid", gomock.Any(), true, false).Return(nil).Times(2)

	err := d.Create(ctx, volConfig, virtualPool, volAttrs)

	assert.ErrorContains(t, err, "failed to create namespace")
	assert.False(t, errors.IsVolumeCreatingError(err),
		"hard namespace failures must not be retryable after cleanup, got %v", err)
	assert.False(t, errors.IsVolumeDeletingError(err),
		"confirmed cleanup must not report deletion still in progress, got %v", err)
	assert.Empty(t, volConfig.BackendVolumeID,
		"the ID of a destroyed FlexVol must not be left on the volume config")
}

func TestNVMeCreate_LUKSVolume(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	pool1, volConfig, volAttrs := getNVMeCreateArgs(d)
	nsPath := fmt.Sprintf("/vol/%s/namespace0", volConfig.InternalName)

	volConfig.LUKSEncryption = "true"
	mAPI.EXPECT().TieringPolicyValue(ctx).Return("TPolicy")
	mAPI.EXPECT().VolumeExists(ctx, volConfig.InternalName).Return(false, nil)
	mAPI.EXPECT().VolumeCreate(ctx, gomock.Any()).Return("", nil)
	mAPI.EXPECT().NVMeNamespaceCreate(ctx, gomock.Any()).Return(nil)
	mAPI.EXPECT().NVMeNamespaceGetByName(ctx, nsPath).Return(
		&api.NVMeNamespace{Name: volConfig.InternalName, UUID: uuid.New().String()}, nil)

	err := d.Create(ctx, volConfig, pool1, volAttrs)

	assert.NoError(t, err, "Failed to create NVMe volume.")
}

func TestNVMeCreate_InvalidSkipRecoveryQueue(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	pool1, volConfig, volAttrs := getNVMeCreateArgs(d)

	volConfig.SkipRecoveryQueue = "asdf"
	mAPI.EXPECT().VolumeExists(ctx, volConfig.InternalName).Return(false, nil)
	mAPI.EXPECT().TieringPolicyValue(ctx).Return("TPolicy")

	err := d.Create(ctx, volConfig, pool1, volAttrs)

	assert.Error(t, err, "Invalid skipRecoveryQueue value should have failed.")
}

func TestNVMeCreate_Success(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	pool1, volConfig, volAttrs := getNVMeCreateArgs(d)
	nsPath := fmt.Sprintf("/vol/%s/namespace0", volConfig.InternalName)
	threshold := 80
	d.Config.OntapAutosizePolicy = &drivers.OntapAutosizeConfig{
		Mode:                 api.VolumeAutosizeModeGrow,
		GrowThresholdPercent: &threshold,
		MaximumSize:          "20%",
	}
	var createdVolume api.Volume

	mAPI.EXPECT().TieringPolicyValue(ctx).Return("TPolicy")
	mAPI.EXPECT().VolumeExists(ctx, volConfig.InternalName).Return(false, nil)
	mAPI.EXPECT().VolumeCreate(ctx, gomock.Any()).DoAndReturn(
		func(_ context.Context, volume api.Volume) (string, error) {
			createdVolume = volume
			return "", nil
		},
	)
	mAPI.EXPECT().VolumeSetAutosizePolicy(ctx, volConfig.InternalName, "", api.VolumeAutosizePolicy{
		Mode:                 api.VolumeAutosizeModeGrow,
		GrowThresholdPercent: threshold,
		MaximumSizeBytes:     264000000,
	}).Return(nil)
	mAPI.EXPECT().NVMeNamespaceCreate(ctx, gomock.Any()).Return(nil)
	mAPI.EXPECT().NVMeNamespaceGetByName(ctx, nsPath).Return(
		&api.NVMeNamespace{Name: volConfig.InternalName, UUID: uuid.New().String()}, nil)

	err := d.Create(ctx, volConfig, pool1, volAttrs)

	assert.NoError(t, err, "Failed to create NVMe volume.")
	assert.Equal(t, api.VolumeAutosizeModeGrow, volConfig.OntapAutosizeMode)
	assert.Equal(t, strconv.Itoa(threshold), volConfig.OntapAutosizeGrowThresholdPercent)
	assert.Equal(t, "20%", volConfig.OntapAutosizeMaximumSize)
	assert.NotNil(t, createdVolume.AutosizePolicy)
	assert.Equal(t, api.VolumeAutosizeModeGrow, createdVolume.AutosizePolicy.Mode)
}

func TestNVMeCreate_MirrorDestination(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	pool1, volConfig, volAttrs := getNVMeCreateArgs(d)
	threshold := 80
	d.Config.OntapAutosizePolicy = &drivers.OntapAutosizeConfig{
		Mode:                 api.VolumeAutosizeModeGrow,
		GrowThresholdPercent: &threshold,
		MaximumSize:          "20%",
	}
	volConfig.IsMirrorDestination = true
	var createdVolume api.Volume

	mAPI.EXPECT().TieringPolicyValue(ctx).Return("TPolicy")
	mAPI.EXPECT().VolumeExists(ctx, volConfig.InternalName).Return(false, nil)
	mAPI.EXPECT().VolumeCreate(ctx, gomock.Any()).DoAndReturn(
		func(_ context.Context, volume api.Volume) (string, error) {
			createdVolume = volume
			return "dest-uuid", nil
		},
	)
	mAPI.EXPECT().VolumeSetAutosizePolicy(ctx, volConfig.InternalName, "dest-uuid", api.VolumeAutosizePolicy{
		Mode:                 api.VolumeAutosizeModeGrow,
		GrowThresholdPercent: threshold,
		MaximumSizeBytes:     264000000,
	}).Return(nil)

	err := d.Create(ctx, volConfig, pool1, volAttrs)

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

func TestNVMeCreate_NamespaceGetByNameRetriesOnError(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	pool1, volConfig, volAttrs := getNVMeCreateArgs(d)
	nsPath := fmt.Sprintf("/vol/%s/namespace0", volConfig.InternalName)

	mAPI.EXPECT().TieringPolicyValue(ctx).Return("TPolicy")
	mAPI.EXPECT().VolumeExists(ctx, volConfig.InternalName).Return(false, nil)
	mAPI.EXPECT().VolumeCreate(ctx, gomock.Any()).Return("", nil)
	mAPI.EXPECT().NVMeNamespaceCreate(ctx, gomock.Any()).Return(nil)

	// First call returns NotFound (ONTAP eventual consistency), second call succeeds
	gomock.InOrder(
		mAPI.EXPECT().NVMeNamespaceGetByName(ctx, nsPath).Return(
			nil, errors.NotFoundError("could not find namespace with name %s", nsPath)),
		mAPI.EXPECT().NVMeNamespaceGetByName(ctx, nsPath).Return(
			&api.NVMeNamespace{Name: volConfig.InternalName, UUID: uuid.New().String()}, nil),
	)

	err := d.Create(ctx, volConfig, pool1, volAttrs)

	assert.NoError(t, err, "Create should succeed after retrying NVMeNamespaceGetByName on NotFound.")
}

func TestNVMeCreate_NamespaceGetByNameRetriesOnNil(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	pool1, volConfig, volAttrs := getNVMeCreateArgs(d)
	nsPath := fmt.Sprintf("/vol/%s/namespace0", volConfig.InternalName)

	mAPI.EXPECT().TieringPolicyValue(ctx).Return("TPolicy")
	mAPI.EXPECT().VolumeExists(ctx, volConfig.InternalName).Return(false, nil)
	mAPI.EXPECT().VolumeCreate(ctx, gomock.Any()).Return("", nil)
	mAPI.EXPECT().NVMeNamespaceCreate(ctx, gomock.Any()).Return(nil)

	// First two calls return nil namespace (no error), third succeeds
	gomock.InOrder(
		mAPI.EXPECT().NVMeNamespaceGetByName(ctx, nsPath).Return(nil, nil),
		mAPI.EXPECT().NVMeNamespaceGetByName(ctx, nsPath).Return(nil, nil),
		mAPI.EXPECT().NVMeNamespaceGetByName(ctx, nsPath).Return(
			&api.NVMeNamespace{Name: volConfig.InternalName, UUID: uuid.New().String()}, nil),
	)

	err := d.Create(ctx, volConfig, pool1, volAttrs)

	assert.NoError(t, err, "Create should succeed after retrying NVMeNamespaceGetByName on nil result.")
}

func TestNVMeCreate_NamespaceGetByNameAllRetriesFail(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	pool1, volConfig, volAttrs := getNVMeCreateArgs(d)
	nsPath := fmt.Sprintf("/vol/%s/namespace0", volConfig.InternalName)

	testCtx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
	defer cancel()

	mAPI.EXPECT().TieringPolicyValue(testCtx).Return("TPolicy")
	mAPI.EXPECT().VolumeExists(testCtx, volConfig.InternalName).Return(false, nil)
	mAPI.EXPECT().VolumeCreate(testCtx, gomock.Any()).Return("", nil)
	mAPI.EXPECT().NVMeNamespaceCreate(testCtx, gomock.Any()).Return(nil)
	// Backoff retries NotFound until budget is exhausted (see api/ontap_wait.go).
	mAPI.EXPECT().NVMeNamespaceGetByName(testCtx, nsPath).Return(
		nil, errors.NotFoundError("could not find namespace with name %s", nsPath)).AnyTimes()

	err := d.Create(testCtx, volConfig, pool1, volAttrs)

	assert.Error(t, err, "Create should fail when all NVMeNamespaceGetByName retries fail.")
	assert.ErrorContains(t, err, "error retrieving namespace")
	// ONTAP accepted the create, so the retry must keep backend/pool affinity rather than start over.
	assert.True(t, errors.IsVolumeCreatingError(err), "expected VolumeCreatingError, got %v", err)
}

func TestNVMeCreate_NamespaceGetByNameAllRetriesReturnNil(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	pool1, volConfig, volAttrs := getNVMeCreateArgs(d)
	nsPath := fmt.Sprintf("/vol/%s/namespace0", volConfig.InternalName)

	testCtx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
	defer cancel()

	mAPI.EXPECT().TieringPolicyValue(testCtx).Return("TPolicy")
	mAPI.EXPECT().VolumeExists(testCtx, volConfig.InternalName).Return(false, nil)
	mAPI.EXPECT().VolumeCreate(testCtx, gomock.Any()).Return("", nil)
	mAPI.EXPECT().NVMeNamespaceCreate(testCtx, gomock.Any()).Return(nil)
	// Backoff retries empty results until budget is exhausted (see api/ontap_wait.go).
	mAPI.EXPECT().NVMeNamespaceGetByName(testCtx, nsPath).Return(nil, nil).MinTimes(2)

	err := d.Create(testCtx, volConfig, pool1, volAttrs)

	assert.Error(t, err, "Create should fail when namespace is nil after all retries.")
	assert.ErrorContains(t, err, "error retrieving namespace")
	// With a tight ctx deadline, backoff may stop on context expiry before the NotFound retry
	// budget is exhausted. Either outcome proves nil results were retried (MinTimes above).
	assert.True(t, errors.IsVolumeCreatingError(err), "expected VolumeCreatingError, got %v", err)
}

func TestNVMeCreate_NamespaceGetByNameFailsImmediatelyOnNonNotFound(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	pool1, volConfig, volAttrs := getNVMeCreateArgs(d)
	nsPath := fmt.Sprintf("/vol/%s/namespace0", volConfig.InternalName)

	mAPI.EXPECT().TieringPolicyValue(ctx).Return("TPolicy")
	mAPI.EXPECT().VolumeExists(ctx, volConfig.InternalName).Return(false, nil)
	mAPI.EXPECT().VolumeCreate(ctx, gomock.Any()).Return("", nil)
	mAPI.EXPECT().NVMeNamespaceCreate(ctx, gomock.Any()).Return(nil)
	mAPI.EXPECT().NVMeNamespaceGetByName(ctx, nsPath).Return(nil, fmt.Errorf("transient API error"))

	err := d.Create(ctx, volConfig, pool1, volAttrs)

	assert.Error(t, err)
	assert.ErrorContains(t, err, "transient API error")
	assert.True(t, errors.IsVolumeCreatingError(err), "expected VolumeCreatingError, got %v", err)
}

func TestNVMeCreate_ReconcileNamespace_NamespaceLookupError(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	pool1, volConfig, volAttrs := getNVMeCreateArgs(d)
	nsPath := fmt.Sprintf("/vol/%s/namespace0", volConfig.InternalName)

	// Volume exists, but NVMeNamespaceGetByName returns a real API error (not NotFoundError).
	// Should propagate the error without attempting VolumeDestroy.
	mAPI.EXPECT().VolumeExists(ctx, volConfig.InternalName).Return(true, nil)
	mAPI.EXPECT().TieringPolicyValue(ctx).Return("TPolicy")
	expectExistingNVMeVolumeOnline(mAPI, volConfig.InternalName)
	mAPI.EXPECT().NVMeNamespaceGetByName(ctx, nsPath).Return(
		nil, fmt.Errorf("ONTAP API timeout"))

	err := d.Create(ctx, volConfig, pool1, volAttrs)

	assert.Error(t, err)
	assert.ErrorContains(t, err, "error checking for existing namespace")
	assert.ErrorContains(t, err, "ONTAP API timeout")
}

func TestNVMeCreate_ReconcileNamespace_NotFoundErrorResumesNamespaceCreate(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	pool1, volConfig, volAttrs := getNVMeCreateArgs(d)
	nsPath := fmt.Sprintf("/vol/%s/namespace0", volConfig.InternalName)

	// Volume exists, NVMeNamespaceGetByName returns NotFoundError.
	// Should treat as namespace-missing and resume namespace creation on the existing FlexVol.
	mAPI.EXPECT().VolumeExists(ctx, volConfig.InternalName).Return(true, nil)
	mAPI.EXPECT().TieringPolicyValue(ctx).Return("TPolicy")
	expectExistingNVMeVolumeOnline(mAPI, volConfig.InternalName)
	gomock.InOrder(
		mAPI.EXPECT().NVMeNamespaceGetByName(ctx, nsPath).Return(
			nil, errors.NotFoundError("namespace %s not found", nsPath)),
		mAPI.EXPECT().NVMeNamespaceCreate(ctx, gomock.Any()).Return(nil),
		mAPI.EXPECT().NVMeNamespaceGetByName(ctx, nsPath).Return(
			&api.NVMeNamespace{Name: volConfig.InternalName, UUID: uuid.New().String()}, nil),
	)

	err := d.Create(ctx, volConfig, pool1, volAttrs)

	assert.NoError(t, err, "Create should resume namespace creation after a NotFoundError.")
}

func TestNVMeDestroy_VolumeExists(t *testing.T) {
	type parameters struct {
		configureMockOntapAPI func(mockAPI *mockapi.MockOntapAPI)
		expectError           bool
	}

	tests := map[string]parameters{
		"volume exists API call return error": {
			configureMockOntapAPI: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeExists(ctx, gomock.Any()).Return(false, errors.New("api call failed"))
			},
			expectError: true,
		},
		"volume does not exist": {
			configureMockOntapAPI: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeExists(ctx, gomock.Any()).Return(false, nil)
			},
			expectError: false,
		},
	}

	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			d, mockAPI := newNVMeDriverAndMockApi(t)
			_, volConfig, _ := getNVMeCreateArgs(d)

			if params.configureMockOntapAPI != nil {
				params.configureMockOntapAPI(mockAPI)
			}
			err := d.Destroy(ctx, volConfig)
			if params.expectError {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestNVMeDestroy_SnapMirrorAPIError(t *testing.T) {
	type parameters struct {
		configureMockOntapAPI func(mockAPI *mockapi.MockOntapAPI)
		getVolumeConfig       func(driver *NVMeStorageDriver) storage.VolumeConfig
	}
	tests := map[string]parameters{
		"volume configuration without internal snapshot": {
			configureMockOntapAPI: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeExists(ctx, gomock.Any()).Return(true, nil)
				mockAPI.EXPECT().NVMeSubsystemGetByName(ctx, gomock.Any()).Return(nil, nil)
				mockAPI.EXPECT().SVMName().Return("svm")
				mockAPI.EXPECT().SnapmirrorDeleteViaDestination(ctx, gomock.Any(), gomock.Any()).
					Return(errors.New("snap mirror api call failed"))
			},
			getVolumeConfig: func(driver *NVMeStorageDriver) storage.VolumeConfig {
				_, volConfig, _ := getNVMeCreateArgs(driver)
				return *volConfig
			},
		},
		"volume configuration with internal snapshot": {
			configureMockOntapAPI: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeExists(ctx, gomock.Any()).Return(true, nil)
				mockAPI.EXPECT().NVMeSubsystemGetByName(ctx, gomock.Any()).Return(nil, nil)
				mockAPI.EXPECT().SVMName().Return("svm")
				mockAPI.EXPECT().SnapmirrorDeleteViaDestination(ctx, gomock.Any(), gomock.Any()).
					Return(errors.New("snap mirror api call failed"))
			},
			getVolumeConfig: func(driver *NVMeStorageDriver) storage.VolumeConfig {
				_, volConfig, _ := getNVMeCreateArgs(driver)
				volConfig.CloneSourceSnapshotInternal = "mockSnapshot"
				return *volConfig
			},
		},
	}
	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			d, mockAPI := newNVMeDriverAndMockApi(t)
			d.Config.DriverContext = tridentconfig.ContextDocker

			if params.configureMockOntapAPI != nil {
				params.configureMockOntapAPI(mockAPI)
			}
			err := d.Destroy(ctx, new(params.getVolumeConfig(d)))

			assert.ErrorContains(t, err, "snap mirror api call failed")
		})
	}
}

func TestNVMeDestroy_VolumeDestroy_FSx(t *testing.T) {
	svmName := "SVM1"
	d, mAPI, mAWSAPI := newNVMeDriverAndMockApiAndAwsApi(t)
	d.Config.DriverContext = tridentconfig.ContextDocker
	_, volConfig, _ := getNVMeCreateArgs(d)

	tests := []struct {
		message  string
		nasType  string
		smbShare string
		state    string
	}{
		{"Test volume in FSx in available state", "nfs", "", "AVAILABLE"},
		{"Test volume in FSx in deleting state", "nfs", "", "DELETING"},
	}

	for _, test := range tests {
		t.Run(test.message, func(t *testing.T) {
			vol := awsapi.Volume{
				State: test.state,
			}
			isVolumeExists := vol.State != ""
			mAPI.EXPECT().VolumeExists(ctx, volConfig.InternalName).Return(true, nil)
			mAPI.EXPECT().NVMeSubsystemGetByName(ctx, gomock.Any()).Return(nil, nil)
			mAWSAPI.EXPECT().VolumeExists(ctx, volConfig).Return(isVolumeExists, &vol, nil)
			if isVolumeExists {
				mAWSAPI.EXPECT().WaitForVolumeStates(
					ctx, &vol, []string{awsapi.StateDeleted}, []string{awsapi.StateFailed}, awsapi.RetryDeleteTimeout).Return("", nil)
				if vol.State == awsapi.StateAvailable {
					mAWSAPI.EXPECT().DeleteVolume(ctx, &vol).Return(nil)
				}
			} else {
				mAPI.EXPECT().SVMName().AnyTimes().Return(svmName)
				mAPI.EXPECT().SnapmirrorDeleteViaDestination(ctx, volConfig.InternalName, svmName).Return(nil)
				// mockAPI.EXPECT().SnapmirrorRelease(ctx, volConfig.InternalName, svmName).Return(nil)
				mAPI.EXPECT().VolumeDestroy(ctx, volConfig.InternalName, true, false).Return(nil)
			}
			result := d.Destroy(ctx, volConfig)

			assert.NoError(t, result)
		})
	}
}

func TestNVMeDestroy_FSx_PerNamespaceSubsystemCleanup(t *testing.T) {
	d, mAPI, mAWSAPI := newNVMeDriverAndMockApiAndAwsApi(t)
	d.Config.DriverContext = tridentconfig.ContextCSI
	internalName := "trident_pvc_5c1e2d3f_1111_2222_3333_444455556666"
	nsUUID := "fakeNsUUID"
	volConfig := &storage.VolumeConfig{
		Name:         "pvc-5c1e2d3f-1111-2222-3333-444455556666",
		InternalName: internalName,
		AccessInfo: models.VolumeAccessInfo{
			NVMeAccessInfo: models.NVMeAccessInfo{NVMeNamespaceUUID: nsUUID},
		},
	}
	subsystem := &api.NVMeSubsystem{Name: "s_" + internalName, UUID: "fakeSsUUID"}
	vol := awsapi.Volume{State: awsapi.StateAvailable}

	// The FSx delete returns early on success, so the leftover subsystem must be removed before it.
	mAPI.EXPECT().VolumeExists(ctx, internalName).Return(true, nil)
	mAPI.EXPECT().NVMeSubsystemGetByName(ctx, subsystem.Name).Return(subsystem, nil)
	mAPI.EXPECT().NVMeIsNamespaceMapped(ctx, subsystem.UUID, nsUUID).Return(true, nil)
	mAPI.EXPECT().NVMeSubsystemRemoveNamespace(ctx, subsystem.UUID, nsUUID).Return(nil)
	mAPI.EXPECT().NVMeSubsystemGetNamespaceCount(ctx, subsystem.UUID).Return(int64(0), nil)
	mAPI.EXPECT().NVMeSubsystemDelete(ctx, subsystem.UUID).Return(nil)
	mAWSAPI.EXPECT().VolumeExists(ctx, volConfig).Return(true, &vol, nil)
	mAWSAPI.EXPECT().DeleteVolume(ctx, &vol).Return(nil)
	mAWSAPI.EXPECT().WaitForVolumeStates(
		ctx, &vol, []string{awsapi.StateDeleted}, []string{awsapi.StateFailed}, awsapi.RetryDeleteTimeout).Return("", nil)

	assert.NoError(t, d.Destroy(ctx, volConfig))
}

func TestNVMeDestroy_VolumeDestroy(t *testing.T) {
	type parameters struct {
		configureMockOntapAPI func(mockAPI *mockapi.MockOntapAPI)
		getVolumeConfig       func(driver *NVMeStorageDriver) storage.VolumeConfig
		expectError           bool
	}

	ctx := context.Background()
	const cloneSourceSnapshot = "mockSnapshot"

	tests := map[string]parameters{
		"Volume destroy API call return error": {
			configureMockOntapAPI: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeExists(ctx, gomock.Any()).Return(true, nil)
				mockAPI.EXPECT().SVMName().Return("svm").AnyTimes()
				mockAPI.EXPECT().SnapmirrorDeleteViaDestination(ctx, gomock.Any(), gomock.Any()).Return(nil)
				mockAPI.EXPECT().SnapmirrorRelease(ctx, gomock.Any(), gomock.Any()).Return(nil)
				mockAPI.EXPECT().NVMeSubsystemGetByName(ctx, gomock.Any()).Return(nil, nil)
				mockAPI.EXPECT().VolumeDestroy(ctx, gomock.Any(), true,
					false).Return(errors.New("destroy volume failed"))
			},
			getVolumeConfig: func(driver *NVMeStorageDriver) storage.VolumeConfig {
				_, volConfig, _ := getNVMeCreateArgs(driver)
				return *volConfig
			},
			expectError: true,
		},
		"volume Destroy error: volume config with internal snapshot": {
			configureMockOntapAPI: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeExists(ctx, gomock.Any()).Return(true, nil)
				mockAPI.EXPECT().SVMName().Return("svm").AnyTimes()
				mockAPI.EXPECT().SnapmirrorDeleteViaDestination(ctx, gomock.Any(), gomock.Any()).Return(nil)
				mockAPI.EXPECT().SnapmirrorRelease(ctx, gomock.Any(), gomock.Any()).Return(nil)
				mockAPI.EXPECT().NVMeSubsystemGetByName(ctx, gomock.Any()).Return(nil, nil)
				mockAPI.EXPECT().VolumeDestroy(ctx, gomock.Any(), true,
					false).Return(errors.New("destroy volume failed"))
			},
			getVolumeConfig: func(driver *NVMeStorageDriver) storage.VolumeConfig {
				_, volConfig, _ := getNVMeCreateArgs(driver)
				volConfig.CloneSourceSnapshotInternal = cloneSourceSnapshot
				volConfig.CloneSourceSnapshot = ""
				return *volConfig
			},
			expectError: true,
		},
		"happy path": {
			configureMockOntapAPI: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeExists(ctx, gomock.Any()).Return(true, nil)
				mockAPI.EXPECT().SVMName().Return("svm").AnyTimes()
				mockAPI.EXPECT().SnapmirrorDeleteViaDestination(ctx, gomock.Any(), gomock.Any()).Return(nil)
				mockAPI.EXPECT().SnapmirrorRelease(ctx, gomock.Any(), gomock.Any()).Return(nil)
				mockAPI.EXPECT().NVMeSubsystemGetByName(ctx, gomock.Any()).Return(nil, nil)
				mockAPI.EXPECT().VolumeDestroy(ctx, gomock.Any(), true, false).Return(nil)
			},
			getVolumeConfig: func(driver *NVMeStorageDriver) storage.VolumeConfig {
				_, volConfig, _ := getNVMeCreateArgs(driver)
				return *volConfig
			},
			expectError: false,
		},
		"happy path: volume config with internal snapshot": {
			configureMockOntapAPI: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeExists(ctx, gomock.Any()).Return(true, nil)
				mockAPI.EXPECT().SVMName().Return("svm").AnyTimes()
				mockAPI.EXPECT().SnapmirrorDeleteViaDestination(ctx, gomock.Any(), gomock.Any()).Return(nil)
				mockAPI.EXPECT().SnapmirrorRelease(ctx, gomock.Any(), gomock.Any()).Return(nil)
				mockAPI.EXPECT().NVMeSubsystemGetByName(ctx, gomock.Any()).Return(nil, nil)
				mockAPI.EXPECT().VolumeDestroy(ctx, gomock.Any(), true, false).Return(nil)
				mockAPI.EXPECT().VolumeSnapshotDelete(ctx, cloneSourceSnapshot, "").Return(nil)
			},
			getVolumeConfig: func(driver *NVMeStorageDriver) storage.VolumeConfig {
				_, volConfig, _ := getNVMeCreateArgs(driver)
				volConfig.CloneSourceSnapshotInternal = cloneSourceSnapshot
				volConfig.CloneSourceSnapshot = ""
				return *volConfig
			},
			expectError: false,
		},
		"volume config with internal snapshot: snapshot delete error": {
			configureMockOntapAPI: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeExists(ctx, gomock.Any()).Return(true, nil)
				mockAPI.EXPECT().SVMName().Return("svm").AnyTimes()
				mockAPI.EXPECT().SnapmirrorDeleteViaDestination(ctx, gomock.Any(), gomock.Any()).Return(nil)
				mockAPI.EXPECT().SnapmirrorRelease(ctx, gomock.Any(), gomock.Any()).Return(nil)
				mockAPI.EXPECT().NVMeSubsystemGetByName(ctx, gomock.Any()).Return(nil, nil)
				mockAPI.EXPECT().VolumeDestroy(ctx, gomock.Any(), true, false).Return(nil)
				mockAPI.EXPECT().VolumeSnapshotDelete(ctx, cloneSourceSnapshot, "").
					Return(errors.New("failed to delete snapshot"))
			},
			getVolumeConfig: func(driver *NVMeStorageDriver) storage.VolumeConfig {
				_, volConfig, _ := getNVMeCreateArgs(driver)
				volConfig.CloneSourceSnapshotInternal = cloneSourceSnapshot
				volConfig.CloneSourceSnapshot = ""
				return *volConfig
			},
			expectError: false,
		},
		"volume config with internal snapshot: snapshot delete not found error": {
			configureMockOntapAPI: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeExists(ctx, gomock.Any()).Return(true, nil)
				mockAPI.EXPECT().SVMName().Return("svm").AnyTimes()
				mockAPI.EXPECT().SnapmirrorDeleteViaDestination(ctx, gomock.Any(), gomock.Any()).Return(nil)
				mockAPI.EXPECT().SnapmirrorRelease(ctx, gomock.Any(), gomock.Any()).Return(nil)
				mockAPI.EXPECT().NVMeSubsystemGetByName(ctx, gomock.Any()).Return(nil, nil)
				mockAPI.EXPECT().VolumeDestroy(ctx, gomock.Any(), true, false).Return(nil)
				mockAPI.EXPECT().VolumeSnapshotDelete(ctx, cloneSourceSnapshot, "").
					Return(api.NotFoundError("snapshot not found"))
			},
			getVolumeConfig: func(driver *NVMeStorageDriver) storage.VolumeConfig {
				_, volConfig, _ := getNVMeCreateArgs(driver)
				volConfig.CloneSourceSnapshotInternal = cloneSourceSnapshot
				volConfig.CloneSourceSnapshot = ""
				return *volConfig
			},
			expectError: false,
		},
		"skipRecoveryQueue volume": {
			configureMockOntapAPI: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeExists(ctx, gomock.Any()).Return(true, nil)
				mockAPI.EXPECT().SVMName().Return("svm").AnyTimes()
				mockAPI.EXPECT().SnapmirrorDeleteViaDestination(ctx, gomock.Any(), gomock.Any()).Return(nil)
				mockAPI.EXPECT().SnapmirrorRelease(ctx, gomock.Any(), gomock.Any()).Return(nil)
				mockAPI.EXPECT().NVMeSubsystemGetByName(ctx, gomock.Any()).Return(nil, nil)
				mockAPI.EXPECT().VolumeDestroy(ctx, gomock.Any(), true, true).Return(nil)
			},
			getVolumeConfig: func(driver *NVMeStorageDriver) storage.VolumeConfig {
				_, volConfig, _ := getNVMeCreateArgs(driver)
				volConfig.SkipRecoveryQueue = "true"
				return *volConfig
			},
			expectError: false,
		},
	}

	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			d, mockAPI := newNVMeDriverAndMockApi(t)
			d.Config.DriverContext = tridentconfig.ContextDocker

			if params.configureMockOntapAPI != nil {
				params.configureMockOntapAPI(mockAPI)
			}
			err := d.Destroy(ctx, new(params.getVolumeConfig(d)))

			if params.expectError {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestNVMeDestroy_PerNamespaceSubsystemCleanupError(t *testing.T) {
	d, mockAPI := newNVMeDriverAndMockApi(t)
	d.Config.DriverContext = tridentconfig.ContextCSI
	internalName := "trident_pvc_5c1e2d3f_1111_2222_3333_444455556666"
	volConfig := &storage.VolumeConfig{
		Name:         "pvc-5c1e2d3f-1111-2222-3333-444455556666",
		InternalName: internalName,
		AccessInfo: models.VolumeAccessInfo{
			NVMeAccessInfo: models.NVMeAccessInfo{NVMeNamespaceUUID: "fakeNsUUID"},
		},
	}

	// A failed cleanup fails Destroy before the volume is deleted, so the retried delete cleans up again.
	mockAPI.EXPECT().VolumeExists(ctx, internalName).Return(true, nil)
	mockAPI.EXPECT().NVMeSubsystemGetByName(ctx, "s_"+internalName).Return(nil, errors.New("api error"))

	assert.Error(t, d.Destroy(ctx, volConfig))
}

func TestNVMeGetVolumeForImport_GetVolumeError(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	mAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Return(nil, errors.New("failed to get volume"))

	_, err := d.GetVolumeForImport(ctx, "vol")

	assert.ErrorContains(t, err, "failed to get volume")
}

func TestNVMeGetVolumeForImport_GetNamespaceError(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)

	mAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Return(&api.Volume{}, nil)
	mAPI.EXPECT().NVMeNamespaceGetByName(ctx, gomock.Any()).Return(nil, errors.New("failed to get ns"))

	_, err := d.GetVolumeForImport(ctx, "vol")

	assert.ErrorContains(t, err, "failed to get ns")
}

func TestNVMeGetVolumeForImport_Success(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	v := &api.Volume{Name: "test_vol", SnapshotPolicy: "pol", Aggregates: []string{"data"}}

	mAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Return(v, nil)
	mAPI.EXPECT().NVMeNamespaceGetByName(ctx, gomock.Any()).Return(&api.NVMeNamespace{Size: "10"}, nil)

	vol, err := d.GetVolumeForImport(ctx, "vol")

	assert.NoError(t, err, "Failed to get Volume External struct.")
	assert.Equal(t, "vol", vol.Config.Name, "Found different volume.")
	assert.Equal(t, "test_vol", vol.Config.InternalName, "Found different volume.")
	assert.Equal(t, "10", vol.Config.Size, "Wrong volume size.")
	assert.Equal(t, "data", vol.Pool, "Found wrong pool.")
}

func TestNVMeGetVolumeExternalWrappers_VolumeListError(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	sChannel := make(chan *storage.VolumeExternalWrapper)

	mAPI.EXPECT().VolumeListByPrefix(ctx, gomock.Any()).Return(nil, errors.New("failed to get volumes"))

	go d.GetVolumeExternalWrappers(ctx, sChannel)

	v := <-sChannel

	assert.ErrorContains(t, v.Error, "failed to get volumes")
	assert.Nil(t, v.Volume, "Found a volume.")
}

func TestNVMeGetVolumeExternalWrappers_NamespaceListError(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	sChannel := make(chan *storage.VolumeExternalWrapper)

	mAPI.EXPECT().VolumeListByPrefix(ctx, gomock.Any()).Return(nil, nil)
	mAPI.EXPECT().NVMeNamespaceList(ctx, gomock.Any()).Return(nil, errors.New("failed to get namespaces"))

	go d.GetVolumeExternalWrappers(ctx, sChannel)

	v := <-sChannel

	assert.ErrorContains(t, v.Error, "failed to get namespaces")
	assert.Nil(t, v.Volume, "Found a volume.")
}

func TestNVMeGetVolumeExternalWrappers_Success(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	sChannel := make(chan *storage.VolumeExternalWrapper)
	vols := api.Volumes{&api.Volume{Name: "vol1", SnapshotPolicy: "pol1"}}
	namespaces := api.NVMeNamespaces{
		&api.NVMeNamespace{Name: "ns1", VolumeName: "vol1", Size: "10"},
		&api.NVMeNamespace{Name: "ns2", VolumeName: "vol2", Size: "20"},
	}

	mAPI.EXPECT().VolumeListByPrefix(ctx, gomock.Any()).Return(vols, nil)
	mAPI.EXPECT().NVMeNamespaceList(ctx, gomock.Any()).Return(namespaces, nil)

	go d.GetVolumeExternalWrappers(ctx, sChannel)

	v := <-sChannel

	assert.NoError(t, v.Error, "failed to get namespaces")
	assert.Equal(t, "vol1", v.Volume.Config.Name, "Found different volume.")
	assert.Equal(t, "vol1", v.Volume.Config.InternalName, "Found different volume.")
	assert.Equal(t, "10", v.Volume.Config.Size, "Wrong volume size.")
	assert.Equal(t, drivers.UnsetPool, v.Volume.Pool, "Found wrong pool.")
}

func TestNVMeCreateNVMeNamespaceCommentString(t *testing.T) {
	d := newNVMeDriver(nil, nil, nil)
	nsAttr := map[string]string{
		nsAttributeFSType:    "ext4",
		nsAttributeLUKS:      "luks",
		nsAttributeDriverCtx: "docker",
	}

	nsCommentString := `{"nsAttribute":{"LUKS":"luks","com.netapp.ndvp.fstype":"ext4","driverContext":"docker"}}`

	// Comment string exceeds max length
	nsComment, err := d.createNVMeNamespaceCommentString(ctx, nsAttr, 10)

	assert.ErrorContains(t, err, "exceeds the character limit")

	assert.Equal(t, "", nsComment, "Comment has garbage string.")

	// Success case
	nsComment, err = d.createNVMeNamespaceCommentString(ctx, nsAttr, nsMaxCommentLength)
	assert.NoError(t, err, "Failed to get namespace comment.")
	assert.Equal(t, nsCommentString, nsComment, "Incorrect namespace comment.")
}

func TestNVMeParseNVMeNamespaceCommentString(t *testing.T) {
	d := newNVMeDriver(nil, nil, nil)

	nsCommentString := `{"nsAttribute":{"LUKS":"luks","com.netapp.ndvp.fstype":"ext4","driverContext":"docker"}}`

	nsComment, err := d.ParseNVMeNamespaceCommentString(ctx, nsCommentString)

	assert.NoError(t, err)
	assert.Equal(t, "ext4", nsComment[nsAttributeFSType])
	assert.Equal(t, "luks", nsComment[nsAttributeLUKS])
	assert.Equal(t, "docker", nsComment[nsAttributeDriverCtx])
}

func TestGetNamespaceSpecificSubsystemName(t *testing.T) {
	// case 1: subsystem name is shorter than 64 char
	name := "fakeName_pvc_b0d71710-8bb3-4334-8621-fe3c211c5f02"
	volName := "pvc-b0d71710-8bb3-4334-8621-fe3c211c5f02"
	expected_name := "s_fakeName_pvc_b0d71710-8bb3-4334-8621-fe3c211c5f02"

	got_name := getNamespaceSpecificSubsystemName(name, volName)

	assert.Equal(t, got_name, expected_name)

	// case 2: subsystem name is longer than 64 char
	name = "fakeNodeNamefakeNodeNamefakeNodeNamefakeNodeName_pvc_b0d71710-8bb3-4334-8621-fe3c211c5f02"
	volName = "pvc-b0d71710-8bb3-4334-8621-fe3c211c5f02"
	expected_name = "s_fakeNodeNamefakeNodeN_pvc-b0d71710-8bb3-4334-8621-fe3c211c5f02"
	got_name = getNamespaceSpecificSubsystemName(name, volName)

	assert.Equal(t, got_name, expected_name)

	// case 3: subsystem name is exactly 64 char
	name = "fakeNodeNamefakeNodeN_pvc_b0d71710-8bb3-4334-8621-fe3c211c5f02"
	volName = "pvc-b0d71710-8bb3-4334-8621-fe3c211c5f02"
	expected_name = "s_fakeNodeNamefakeNodeN_pvc_b0d71710-8bb3-4334-8621-fe3c211c5f02"

	got_name = getNamespaceSpecificSubsystemName(name, volName)

	assert.Equal(t, got_name, expected_name)

	// case 4: pvName alone is longer than 61 char; must not panic and must be bounded and stable
	volName = strings.Repeat("v", 70)
	name = "prefix_" + volName
	assert.NotPanics(t, func() { got_name = getNamespaceSpecificSubsystemName(name, volName) })
	assert.Len(t, got_name, maximumSubsystemNameLength)
	assert.True(t, strings.HasPrefix(got_name, "s_"))
	assert.Equal(t, got_name, getNamespaceSpecificSubsystemName(name, volName))

	// case 5: pvName is exactly 61 char; keeps the legacy "s__<pvName>" name instead of hashing
	volName = strings.Repeat("v", 61)
	name = "prefix_" + volName
	got_name = getNamespaceSpecificSubsystemName(name, volName)
	assert.Equal(t, "s__"+volName, got_name)
	assert.Len(t, got_name, maximumSubsystemNameLength)
}

func TestPublish(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	mock := mockapi.NewMockOntapAPI(mockCtrl)
	d := newNVMeDriver(mock, nil, nil)

	originalContext := tridentconfig.CurrentDriverContext
	defer func() { tridentconfig.CurrentDriverContext = originalContext }()

	volConfig := &storage.VolumeConfig{
		Name:         "fakeVolName",
		InternalName: "fakeInternalName",
	}

	flexVol := &api.Volume{
		AccessType: VolTypeRW,
	}

	publishInfo := &models.VolumePublishInfo{
		HostName:    "fakeHostName",
		TridentUUID: "fakeUUID",
	}

	subsystem := &api.NVMeSubsystem{
		Name: "fakeSubsysName",
		NQN:  "fakeNQN",
		UUID: "fakeUUID",
	}

	namespace := &api.NVMeNamespace{
		UUID:    "fakeNsUUID",
		Comment: "fakeComment",
	}

	// Test case 1: VolumeInfo returns error
	mock.EXPECT().VolumeInfo(ctx, volConfig.InternalName).Return(flexVol, errors.New("Error Getting Volume Info")).Times(1)
	err := d.Publish(ctx, volConfig, publishInfo)
	assert.Error(t, err)

	// Test case 2: Volume is DP type
	flexVol.AccessType = VolTypeDP
	mock.EXPECT().VolumeInfo(ctx, volConfig.InternalName).Return(flexVol, nil).Times(1)
	err = d.Publish(ctx, volConfig, publishInfo)
	assert.Error(t, err)

	// Test case 3: Docker context - namespace fetch error
	flexVol.AccessType = VolTypeRW
	d.Config.DriverContext = tridentconfig.ContextDocker
	tridentconfig.CurrentDriverContext = tridentconfig.ContextDocker
	d.Config.StoragePrefix = new("netappdvp_")
	publishInfo.HostNQN = "fakeHostNQN"
	mock.EXPECT().VolumeInfo(ctx, volConfig.InternalName).Return(flexVol, nil).Times(1)
	mock.EXPECT().NVMeNamespaceGetByName(ctx, gomock.Any()).Return(nil, errors.New("Error getting namespace by name")).Times(1)
	err = d.Publish(ctx, volConfig, publishInfo)
	assert.Error(t, err)

	// Test case 4: Docker context - namespace is nil
	d.Config.DriverContext = tridentconfig.ContextDocker
	tridentconfig.CurrentDriverContext = tridentconfig.ContextDocker
	d.Config.StoragePrefix = new("netappdvp_")
	publishInfo.HostNQN = "fakeHostNQN"
	mock.EXPECT().VolumeInfo(ctx, volConfig.InternalName).Return(flexVol, nil).Times(1)
	mock.EXPECT().NVMeNamespaceGetByName(ctx, gomock.Any()).Return(nil, nil).Times(1)
	err = d.Publish(ctx, volConfig, publishInfo)
	assert.Error(t, err)

	// Test case 5: Docker context - subsystem creation fails
	d.Config.DriverContext = tridentconfig.ContextDocker
	tridentconfig.CurrentDriverContext = tridentconfig.ContextDocker
	d.Config.StoragePrefix = new("netappdvp_")
	publishInfo.HostNQN = "fakeHostNQN"
	mock.EXPECT().VolumeInfo(ctx, volConfig.InternalName).Return(flexVol, nil).Times(1)
	mock.EXPECT().NVMeNamespaceGetByName(ctx, gomock.Any()).Return(namespace, nil).Times(1)
	mock.EXPECT().NVMeSubsystemCreate(ctx, "netappdvp__subsystem", "netappdvp__subsystem").Return(subsystem, errors.New("Error creating subsystem")).Times(1)
	err = d.Publish(ctx, volConfig, publishInfo)
	assert.Error(t, err)

	// Test case 6: Docker context - success path
	d.Config.DriverContext = tridentconfig.ContextDocker
	tridentconfig.CurrentDriverContext = tridentconfig.ContextDocker
	d.Config.StoragePrefix = new("netappdvp_")
	publishInfo.HostNQN = "fakeHostNQN"
	publishInfo.MountOptions = ""
	volConfig.FileSystem = ""
	volConfig.InternalID = "fakeInternalID"
	volConfig.AccessInfo.NVMeNamespaceUUID = "fakeNsUUID"
	mock.EXPECT().VolumeInfo(ctx, volConfig.InternalName).Return(flexVol, nil).Times(1)
	mock.EXPECT().NVMeNamespaceGetByName(ctx, gomock.Any()).Return(namespace, nil).Times(1)
	mock.EXPECT().NVMeSubsystemCreate(ctx, "netappdvp__subsystem", "netappdvp__subsystem").Return(subsystem, nil).Times(1)
	mock.EXPECT().NVMeAddHostToSubsystem(ctx, publishInfo.HostNQN, subsystem.UUID).Return(nil).Times(1)
	mock.EXPECT().NVMeEnsureNamespaceMapped(ctx, subsystem.UUID, volConfig.AccessInfo.NVMeNamespaceUUID).Return(nil).Times(1)
	err = d.Publish(ctx, volConfig, publishInfo)
	assert.NoError(t, err)

	// Test case 7: CSI context - subsystem creation error
	d.Config.DriverContext = tridentconfig.ContextCSI
	tridentconfig.CurrentDriverContext = tridentconfig.ContextCSI
	publishInfo.FilesystemType = ""
	publishInfo.LUKSEncryption = ""
	volConfig.FileSystem = ""
	mock.EXPECT().VolumeInfo(ctx, volConfig.InternalName).Return(flexVol, nil).Times(1)
	mock.EXPECT().NVMeSubsystemCreate(ctx, "fakeHostName_fakeUUID", "fakeHostName_fakeUUID").Return(subsystem, errors.New("Error creating subsystem")).Times(1)
	err = d.Publish(ctx, volConfig, publishInfo)
	assert.Error(t, err)

	// Test case 8: Host NQN missing
	flexVol.AccessType = VolTypeRW
	publishInfo.HostNQN = ""
	mock.EXPECT().VolumeInfo(ctx, volConfig.InternalName).Return(flexVol, nil).Times(1)
	err = d.Publish(ctx, volConfig, publishInfo)
	assert.Error(t, err)

	// Test case 9: Adding host to subsystem fails
	publishInfo.HostNQN = "fakeHostNQN"
	mock.EXPECT().VolumeInfo(ctx, volConfig.InternalName).Return(flexVol, nil).Times(1)
	mock.EXPECT().NVMeSubsystemCreate(ctx, "fakeHostName_fakeUUID", "fakeHostName_fakeUUID").Return(subsystem, nil).Times(1)
	mock.EXPECT().NVMeAddHostToSubsystem(ctx, publishInfo.HostNQN, subsystem.UUID).Return(errors.New("Error adding host nqnq to subsystem")).Times(1)
	err = d.Publish(ctx, volConfig, publishInfo)
	assert.Error(t, err)

	// Test case 10: Namespace mapping fails
	mock.EXPECT().VolumeInfo(ctx, volConfig.InternalName).Return(flexVol, nil).Times(1)
	mock.EXPECT().NVMeSubsystemCreate(ctx, "fakeHostName_fakeUUID", "fakeHostName_fakeUUID").Return(subsystem, nil).Times(1)
	mock.EXPECT().NVMeAddHostToSubsystem(ctx, publishInfo.HostNQN, subsystem.UUID).Return(nil).Times(1)
	mock.EXPECT().NVMeEnsureNamespaceMapped(ctx, gomock.Any(), gomock.Any()).Return(errors.New("Error returned by NVMeEnsureNamespaceMapped")).Times(1)
	err = d.Publish(ctx, volConfig, publishInfo)
	assert.Error(t, err)

	// Test case 11: Success path
	mock.EXPECT().VolumeInfo(ctx, volConfig.InternalName).Return(flexVol, nil).Times(1)
	mock.EXPECT().NVMeSubsystemCreate(ctx, "fakeHostName_fakeUUID", "fakeHostName_fakeUUID").Return(subsystem, nil).Times(1)
	mock.EXPECT().NVMeAddHostToSubsystem(ctx, publishInfo.HostNQN, subsystem.UUID).Return(nil).Times(1)
	mock.EXPECT().NVMeEnsureNamespaceMapped(ctx, gomock.Any(), gomock.Any()).Return(nil).Times(1)
	err = d.Publish(ctx, volConfig, publishInfo)
	assert.NoError(t, err)

	// Test case 12: XFS with nouuid
	volConfig.FileSystem = filesystem.Xfs
	publishInfo.MountOptions = ""
	mock.EXPECT().VolumeInfo(ctx, volConfig.InternalName).Return(flexVol, nil).Times(1)
	mock.EXPECT().NVMeSubsystemCreate(ctx, "fakeHostName_fakeUUID", "fakeHostName_fakeUUID").Return(subsystem, nil).Times(1)
	mock.EXPECT().NVMeAddHostToSubsystem(ctx, publishInfo.HostNQN, subsystem.UUID).Return(nil).Times(1)
	mock.EXPECT().NVMeEnsureNamespaceMapped(ctx, gomock.Any(), gomock.Any()).Return(nil).Times(1)
	err = d.Publish(ctx, volConfig, publishInfo)
	assert.NoError(t, err)
	assert.Contains(t, publishInfo.MountOptions, "nouuid", "XFS volumes should have nouuid mount option")

	// Test case 13: XFS preserves existing options
	volConfig.FileSystem = filesystem.Xfs
	publishInfo.MountOptions = "rw,relatime"
	mock.EXPECT().VolumeInfo(ctx, volConfig.InternalName).Return(flexVol, nil).Times(1)
	mock.EXPECT().NVMeSubsystemCreate(ctx, "fakeHostName_fakeUUID", "fakeHostName_fakeUUID").Return(subsystem, nil).Times(1)
	mock.EXPECT().NVMeAddHostToSubsystem(ctx, publishInfo.HostNQN, subsystem.UUID).Return(nil).Times(1)
	mock.EXPECT().NVMeEnsureNamespaceMapped(ctx, gomock.Any(), gomock.Any()).Return(nil).Times(1)
	err = d.Publish(ctx, volConfig, publishInfo)
	assert.NoError(t, err)
	assert.Contains(t, publishInfo.MountOptions, "rw,relatime")
	assert.Contains(t, publishInfo.MountOptions, "nouuid")
	assert.Equal(t, "rw,relatime,nouuid", publishInfo.MountOptions)

	// Test case 14: Non-XFS without nouuid
	volConfig.FileSystem = filesystem.Ext4
	publishInfo.MountOptions = ""
	mock.EXPECT().VolumeInfo(ctx, volConfig.InternalName).Return(flexVol, nil).Times(1)
	mock.EXPECT().NVMeSubsystemCreate(ctx, "fakeHostName_fakeUUID", "fakeHostName_fakeUUID").Return(subsystem, nil).Times(1)
	mock.EXPECT().NVMeAddHostToSubsystem(ctx, publishInfo.HostNQN, subsystem.UUID).Return(nil).Times(1)
	mock.EXPECT().NVMeEnsureNamespaceMapped(ctx, gomock.Any(), gomock.Any()).Return(nil).Times(1)
	err = d.Publish(ctx, volConfig, publishInfo)
	assert.NoError(t, err)
	assert.NotContains(t, publishInfo.MountOptions, "nouuid")

	// Test case 15: XFS no duplicate nouuid
	volConfig.FileSystem = filesystem.Xfs
	publishInfo.MountOptions = "rw,nouuid,relatime"
	mock.EXPECT().VolumeInfo(ctx, volConfig.InternalName).Return(flexVol, nil).Times(1)
	mock.EXPECT().NVMeSubsystemCreate(ctx, "fakeHostName_fakeUUID", "fakeHostName_fakeUUID").Return(subsystem, nil).Times(1)
	mock.EXPECT().NVMeAddHostToSubsystem(ctx, publishInfo.HostNQN, subsystem.UUID).Return(nil).Times(1)
	mock.EXPECT().NVMeEnsureNamespaceMapped(ctx, gomock.Any(), gomock.Any()).Return(nil).Times(1)
	err = d.Publish(ctx, volConfig, publishInfo)
	assert.NoError(t, err)
	assert.Equal(t, "rw,nouuid,relatime", publishInfo.MountOptions)

	// Test case 16: RAW - per-volume subsystem check error
	volConfig.FileSystem = filesystem.Raw
	volConfig.Name = "pvc-12345"
	volConfig.InternalName = "trident_pvc_12345"
	volConfig.AccessInfo.NVMeNamespaceUUID = "fakeNsUUID"
	publishInfo.MountOptions = ""
	mock.EXPECT().VolumeInfo(ctx, volConfig.InternalName).Return(flexVol, nil).Times(1)
	mock.EXPECT().NVMeSubsystemGetByName(ctx, "s_trident_pvc_12345").Return(nil, fmt.Errorf("error checking per-volume subsystem"))
	err = d.Publish(ctx, volConfig, publishInfo)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "failed to check per-volume subsystem")

	// Test case 17: RAW - per-volume subsystem exists
	perVolumeSS := &api.NVMeSubsystem{
		Name: "s_trident_pvc_12345",
		UUID: "perVolumeSSUUID",
		NQN:  "perVolumeNQN",
	}
	mock.EXPECT().VolumeInfo(ctx, volConfig.InternalName).Return(flexVol, nil).Times(1)
	mock.EXPECT().NVMeSubsystemGetByName(ctx, "s_trident_pvc_12345").Return(perVolumeSS, nil).Times(1)
	mock.EXPECT().NVMeSubsystemCreate(ctx, "s_trident_pvc_12345", "s_trident_pvc_12345").Return(perVolumeSS, nil).Times(1)
	mock.EXPECT().NVMeAddHostToSubsystem(ctx, publishInfo.HostNQN, perVolumeSS.UUID).Return(nil).Times(1)
	mock.EXPECT().NVMeEnsureNamespaceMapped(ctx, perVolumeSS.UUID, "fakeNsUUID").Return(nil).Times(1)
	err = d.Publish(ctx, volConfig, publishInfo)
	assert.NoError(t, err)

	// Test case 18: RAW - use SuperSubsystem
	superSubsystem := &api.NVMeSubsystem{
		Name: "trident_subsystem_fakeUUID_1",
		UUID: "superSSUUID",
		NQN:  "superNQN",
	}
	mock.EXPECT().VolumeInfo(ctx, volConfig.InternalName).Return(flexVol, nil).Times(1)
	mock.EXPECT().NVMeSubsystemGetByName(ctx, "s_trident_pvc_12345").Return(nil, nil).Times(1)
	mock.EXPECT().NVMeGetSubsystemsForNamespace(ctx, "fakeNsUUID").Return([]api.NVMeSubsystem{}, nil).Times(1)
	mock.EXPECT().NVMeSubsystemList(ctx, "trident_subsystem_fakeUUID*").Return([]api.NVMeSubsystem{}, nil).Times(1)
	mock.EXPECT().NVMeSubsystemCreate(ctx, "trident_subsystem_fakeUUID_1", "trident_subsystem_fakeUUID_1").Return(superSubsystem, nil).Times(1)
	mock.EXPECT().NVMeAddHostToSubsystem(ctx, publishInfo.HostNQN, superSubsystem.UUID).Return(nil).Times(1)
	mock.EXPECT().NVMeEnsureNamespaceMapped(ctx, superSubsystem.UUID, "fakeNsUUID").Return(nil).Times(1)
	err = d.Publish(ctx, volConfig, publishInfo)
	assert.NoError(t, err)

	// Test case 18a: RAW - configured namespace limit creates next SuperSubsystem
	d.maxNamespacesPerSuperSubsystem = 50
	nextSuperSubsystem := &api.NVMeSubsystem{
		Name: "trident_subsystem_fakeUUID_2",
		UUID: "superSSUUID2",
		NQN:  "superNQN2",
	}
	mock.EXPECT().VolumeInfo(ctx, volConfig.InternalName).Return(flexVol, nil).Times(1)
	mock.EXPECT().NVMeSubsystemGetByName(ctx, "s_trident_pvc_12345").Return(nil, nil).Times(1)
	mock.EXPECT().NVMeGetSubsystemsForNamespace(ctx, "fakeNsUUID").Return([]api.NVMeSubsystem{}, nil).Times(1)
	mock.EXPECT().NVMeSubsystemList(ctx, "trident_subsystem_fakeUUID*").Return([]api.NVMeSubsystem{
		{Name: "trident_subsystem_fakeUUID_1", UUID: "superSSUUID"},
	}, nil).Times(1)
	mock.EXPECT().NVMeSubsystemGetNamespaceCount(ctx, "superSSUUID").Return(int64(50), nil).Times(1)
	mock.EXPECT().NVMeSubsystemCreate(ctx, "trident_subsystem_fakeUUID_2", "trident_subsystem_fakeUUID_2").
		Return(nextSuperSubsystem, nil).Times(1)
	mock.EXPECT().NVMeAddHostToSubsystem(ctx, publishInfo.HostNQN, nextSuperSubsystem.UUID).Return(nil).Times(1)
	mock.EXPECT().NVMeEnsureNamespaceMapped(ctx, nextSuperSubsystem.UUID, "fakeNsUUID").Return(nil).Times(1)
	err = d.Publish(ctx, volConfig, publishInfo)
	assert.NoError(t, err)
	d.maxNamespacesPerSuperSubsystem = defaultNamespacesPerSuperSubsystem

	// Test case 19: RAW - SuperSubsystem lookup error
	mock.EXPECT().VolumeInfo(ctx, volConfig.InternalName).Return(flexVol, nil).Times(1)
	mock.EXPECT().NVMeSubsystemGetByName(ctx, "s_trident_pvc_12345").Return(nil, nil).Times(1)
	mock.EXPECT().NVMeGetSubsystemsForNamespace(ctx, "fakeNsUUID").Return(nil, fmt.Errorf("API error getting subsystems for namespace"))
	err = d.Publish(ctx, volConfig, publishInfo)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "failed to get SuperSubsystem")

	// Test case 20: RAW - namespace already in SuperSubsystem
	existingSuperSS := &api.NVMeSubsystem{
		Name: "trident_subsystem_fakeUUID_2",
		UUID: "existingSuperSSUUID",
		NQN:  "existingSuperNQN",
	}
	mock.EXPECT().VolumeInfo(ctx, volConfig.InternalName).Return(flexVol, nil).Times(1)
	mock.EXPECT().NVMeSubsystemGetByName(ctx, "s_trident_pvc_12345").Return(nil, nil).Times(1)
	mock.EXPECT().NVMeGetSubsystemsForNamespace(ctx, "fakeNsUUID").Return([]api.NVMeSubsystem{{
		Name: "trident_subsystem_fakeUUID_2",
		UUID: "existingSuperSSUUID",
	}}, nil).Times(1)
	mock.EXPECT().NVMeSubsystemCreate(ctx, "trident_subsystem_fakeUUID_2", "trident_subsystem_fakeUUID_2").Return(existingSuperSS, nil).Times(1)
	mock.EXPECT().NVMeAddHostToSubsystem(ctx, publishInfo.HostNQN, existingSuperSS.UUID).Return(nil).Times(1)
	mock.EXPECT().NVMeEnsureNamespaceMapped(ctx, existingSuperSS.UUID, "fakeNsUUID").Return(nil).Times(1)
	err = d.Publish(ctx, volConfig, publishInfo)
	assert.NoError(t, err)
}

func TestPublish_UsesRefreshedDataLIFCopy(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	mock := mockapi.NewMockOntapAPI(mockCtrl)
	d := newNVMeDriver(mock, nil, nil)
	d.Config.DriverContext = tridentconfig.ContextCSI
	d.ips = []string{"1.1.1.1"}
	refreshed := []string{"1.1.1.1", "2.2.2.2"}
	assert.True(t, d.refreshDataLIFs(ctx, refreshed))

	volConfig := &storage.VolumeConfig{
		Name:         "fakeVolName",
		InternalName: "fakeInternalName",
		FileSystem:   filesystem.Ext4,
	}
	publishInfo := &models.VolumePublishInfo{
		HostName:    "fakeHostName",
		TridentUUID: "fakeUUID",
		HostNQN:     "fakeHostNQN",
	}
	subsystem := &api.NVMeSubsystem{Name: "fakeSubsysName", NQN: "fakeNQN", UUID: "fakeUUID"}

	mock.EXPECT().VolumeInfo(ctx, volConfig.InternalName).Return(&api.Volume{AccessType: VolTypeRW}, nil)
	mock.EXPECT().NVMeSubsystemCreate(ctx, "fakeHostName_fakeUUID", "fakeHostName_fakeUUID").Return(subsystem, nil)
	mock.EXPECT().NVMeAddHostToSubsystem(ctx, publishInfo.HostNQN, subsystem.UUID).Return(nil)
	mock.EXPECT().NVMeEnsureNamespaceMapped(ctx, subsystem.UUID, gomock.Any()).Return(nil)

	err := d.Publish(ctx, volConfig, publishInfo)
	assert.NoError(t, err)
	assert.Equal(t, refreshed, publishInfo.VolumeAccessInfo.NVMeTargetIPs)

	publishInfo.VolumeAccessInfo.NVMeTargetIPs[0] = "9.9.9.9"
	assert.Equal(t, refreshed, d.DataLIFs(), "Publish must hand out a copy, not the cache slice")
}

func TestPublish_AlternateNVMeSubsystemMapping(t *testing.T) {
	const (
		tridentUUID  = "0b7c4a3e-8f0e-4b4e-9a3e-6a5d3c2b1a00"
		pvName       = "pvc-5c1e2d3f-1111-2222-3333-444455556666"
		internalName = "trident_pvc_5c1e2d3f_1111_2222_3333_444455556666"
		nsUUID       = "fakeNsUUID"
	)
	ownName := "s_" + internalName
	subsystem := &api.NVMeSubsystem{Name: ownName, UUID: "fakeSsUUID", NQN: "fakeSsNQN"}
	rwVolume := &api.Volume{AccessType: VolTypeRW}

	newVolConfig := func(fsType string) *storage.VolumeConfig {
		return &storage.VolumeConfig{
			Name:         pvName,
			InternalName: internalName,
			InternalID:   "/vol/" + internalName + "/namespace0",
			FileSystem:   fsType,
			AccessInfo: models.VolumeAccessInfo{
				NVMeAccessInfo: models.NVMeAccessInfo{NVMeNamespaceUUID: nsUUID},
			},
		}
	}
	newPublishInfo := func(host, hostNQN string) *models.VolumePublishInfo {
		return &models.VolumePublishInfo{HostName: host, TridentUUID: tridentUUID, HostNQN: hostNQN}
	}

	for _, fsType := range []string{filesystem.Ext4, filesystem.Raw} {
		t.Run("first publish uses own subsystem for "+fsType, func(t *testing.T) {
			d, mockAPI := newNVMeDriverAndMockApi(t)
			d.alternateNVMeSubsystemMapping = true
			d.Config.DriverContext = tridentconfig.ContextCSI
			volConfig := newVolConfig(fsType)
			publishInfo := newPublishInfo("node-a", "nqn.host.a")

			mockAPI.EXPECT().VolumeInfo(ctx, internalName).Return(rwVolume, nil)
			mockAPI.EXPECT().NVMeGetSubsystemsForNamespace(ctx, nsUUID).Return([]api.NVMeSubsystem{}, nil)
			mockAPI.EXPECT().NVMeSubsystemCreate(ctx, ownName, pvName).Return(subsystem, nil)
			mockAPI.EXPECT().NVMeAddHostToSubsystem(ctx, "nqn.host.a", subsystem.UUID).Return(nil)
			mockAPI.EXPECT().NVMeEnsureNamespaceMapped(ctx, subsystem.UUID, nsUUID).Return(nil)

			assert.NoError(t, d.Publish(ctx, volConfig, publishInfo))
			assert.Equal(t, subsystem.NQN, publishInfo.NVMeSubsystemNQN)
			assert.Equal(t, subsystem.UUID, volConfig.AccessInfo.NVMeSubsystemUUID)
		})
	}

	t.Run("second node joins the same subsystem", func(t *testing.T) {
		d, mockAPI := newNVMeDriverAndMockApi(t)
		d.alternateNVMeSubsystemMapping = true

		mockAPI.EXPECT().VolumeInfo(ctx, internalName).Return(rwVolume, nil)
		mockAPI.EXPECT().NVMeGetSubsystemsForNamespace(ctx, nsUUID).Return(
			[]api.NVMeSubsystem{{Name: ownName, UUID: subsystem.UUID}}, nil)
		mockAPI.EXPECT().NVMeSubsystemCreate(ctx, ownName, pvName).Return(subsystem, nil)
		mockAPI.EXPECT().NVMeAddHostToSubsystem(ctx, "nqn.host.b", subsystem.UUID).Return(nil)
		mockAPI.EXPECT().NVMeEnsureNamespaceMapped(ctx, subsystem.UUID, nsUUID).Return(nil)

		assert.NoError(t, d.Publish(ctx, newVolConfig(filesystem.Raw), newPublishInfo("node-b", "nqn.host.b")))
	})

	t.Run("still mapped to another node's subsystem", func(t *testing.T) {
		d, mockAPI := newNVMeDriverAndMockApi(t)
		d.alternateNVMeSubsystemMapping = true
		_, otherNodeSS, _ := getUniqueNodeSpecificSubsystemName("node-b", tridentUUID, nvmeSubsystemPrefix,
			maximumSubsystemNameLength)

		mockAPI.EXPECT().VolumeInfo(ctx, internalName).Return(rwVolume, nil)
		mockAPI.EXPECT().NVMeGetSubsystemsForNamespace(ctx, nsUUID).Return(
			[]api.NVMeSubsystem{{Name: otherNodeSS}}, nil)

		err := d.Publish(ctx, newVolConfig(filesystem.Ext4), newPublishInfo("node-a", "nqn.host.a"))
		assert.True(t, errors.IsVolumeStateError(err))
	})

	t.Run("flag off uses per-node subsystem", func(t *testing.T) {
		d, mockAPI := newNVMeDriverAndMockApi(t)
		d.Config.DriverContext = tridentconfig.ContextCSI
		full, short, _ := getUniqueNodeSpecificSubsystemName("node-a", tridentUUID, nvmeSubsystemPrefix,
			maximumSubsystemNameLength)

		mockAPI.EXPECT().VolumeInfo(ctx, internalName).Return(rwVolume, nil)
		mockAPI.EXPECT().NVMeSubsystemCreate(ctx, short, full).Return(subsystem, nil)
		mockAPI.EXPECT().NVMeAddHostToSubsystem(ctx, "nqn.host.a", subsystem.UUID).Return(nil)
		mockAPI.EXPECT().NVMeEnsureNamespaceMapped(ctx, subsystem.UUID, nsUUID).Return(nil)

		assert.NoError(t, d.Publish(ctx, newVolConfig(filesystem.Ext4), newPublishInfo("node-a", "nqn.host.a")))
	})
}

func TestUnpublish(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	mock := mockapi.NewMockOntapAPI(mockCtrl)
	d := newNVMeDriver(mock, nil, nil)

	volConfig := &storage.VolumeConfig{
		Name:         "fakeVolName",
		InternalName: "fakeInternalName",
	}

	publishInfo := &models.VolumePublishInfo{
		HostName:    "fakeHostName",
		TridentUUID: "fakeUUID",
		HostNQN:     "nqn.2014-08.org.nvmexpress:uuid:fake-host-nqn",
	}

	// case 1: NVMeRemoveHostFromSubsystem - error checking if host present
	volConfig.AccessInfo.NVMeNamespaceUUID = "fakeUUID"
	volConfig.AccessInfo.NVMeSubsystemUUID = "fakeSubsystemUUID"
	restoreOnCleanup(t, &tridentconfig.CurrentDriverContext)
	tridentconfig.CurrentDriverContext = tridentconfig.ContextCSI

	mock.EXPECT().NVMeGetHostsOfSubsystem(ctx, "fakeSubsystemUUID").
		Return(nil, fmt.Errorf("NVMeGetHostsOfSubsystem returned error"))

	err := d.Unpublish(ctx, volConfig, publishInfo)

	assert.Error(t, err, "expected error when NVMeGetHostsOfSubsystem fails, got none")

	// case 2: NVMeEnsureNamespaceUnmapped - error checking if namespace is mapped
	mock.EXPECT().NVMeGetHostsOfSubsystem(ctx, "fakeSubsystemUUID").
		Return([]*api.NvmeSubsystemHost{}, nil)
	mock.EXPECT().NVMeIsNamespaceMapped(ctx, "fakeSubsystemUUID", "fakeUUID").
		Return(false, fmt.Errorf("NVMeIsNamespaceMapped returned error"))

	err = d.Unpublish(ctx, volConfig, publishInfo)

	assert.Error(t, err, "expected error when NVMeIsNamespaceMapped fails, got none")

	// case 3: Namespace not mapped (nothing to do, but deleteSubsystemIfEmpty still called)
	mock.EXPECT().NVMeGetHostsOfSubsystem(ctx, "fakeSubsystemUUID").
		Return([]*api.NvmeSubsystemHost{}, nil)
	mock.EXPECT().NVMeIsNamespaceMapped(ctx, "fakeSubsystemUUID", "fakeUUID").
		Return(false, nil)
	mock.EXPECT().NVMeSubsystemGetNamespaceCount(ctx, "fakeSubsystemUUID").
		Return(int64(1), nil)

	err = d.Unpublish(ctx, volConfig, publishInfo)

	assert.NoError(t, err, "expected no error when namespace not mapped")

	// case 4: Success - namespace mapped, no other hosts or namespaces, complete flow
	volConfig.AccessInfo.PublishEnforcement = true
	volConfig.AccessInfo.NVMeNamespaceUUID = "fakeUUID"
	volConfig.AccessInfo.NVMeSubsystemUUID = "fakeSubsystemUUID"
	volConfig.AccessInfo.NVMeTargetIPs = []string{"1.2.3.4"}
	volConfig.AccessInfo.NVMeSubsystemNQN = "nqn.fake.subsystem"
	tridentconfig.CurrentDriverContext = tridentconfig.ContextCSI

	// Step 1: NVMeRemoveHostFromSubsystem
	mock.EXPECT().NVMeGetHostsOfSubsystem(ctx, "fakeSubsystemUUID").
		Return([]*api.NvmeSubsystemHost{
			{NQN: "nqn.2014-08.org.nvmexpress:uuid:fake-host-nqn"},
		}, nil)
	mock.EXPECT().NVMeGetNamespaceUUIDsForSubsystem(ctx, "fakeSubsystemUUID").
		Return([]string{"fakeUUID"}, nil)
	mock.EXPECT().NVMeRemoveHostFromSubsystem(ctx, "nqn.2014-08.org.nvmexpress:uuid:fake-host-nqn", "fakeSubsystemUUID").
		Return(nil)

	// Step 2: NVMeEnsureNamespaceUnmapped
	mock.EXPECT().NVMeIsNamespaceMapped(ctx, "fakeSubsystemUUID", "fakeUUID").
		Return(true, nil)
	mock.EXPECT().NVMeGetHostsOfSubsystem(ctx, "fakeSubsystemUUID").
		Return([]*api.NvmeSubsystemHost{}, nil)
	mock.EXPECT().NVMeSubsystemRemoveNamespace(ctx, "fakeSubsystemUUID", "fakeUUID").
		Return(nil)

	// Step 3: deleteSubsystemIfEmpty
	mock.EXPECT().NVMeSubsystemGetNamespaceCount(ctx, "fakeSubsystemUUID").
		Return(int64(0), nil)
	mock.EXPECT().NVMeSubsystemDelete(ctx, "fakeSubsystemUUID").
		Return(nil)

	err = d.Unpublish(ctx, volConfig, publishInfo)

	assert.NoError(t, err, "expected no error during unpublish, got one")
	assert.Empty(t, volConfig.AccessInfo.NVMeTargetIPs, "expected NVMeTargetIPs to be cleared")
	assert.Empty(t, volConfig.AccessInfo.NVMeSubsystemNQN, "expected NVMeSubsystemNQN to be cleared")
	assert.Empty(t, volConfig.AccessInfo.NVMeSubsystemUUID, "expected NVMeSubsystemUUID to be cleared")

	// case 5: Namespace mapped but other hosts need it (RWX scenario) - AccessInfo should be preserved
	volConfig = &storage.VolumeConfig{
		Name:         "fakeVolName",
		InternalName: "fakeInternalName",
	}
	volConfig.AccessInfo.PublishEnforcement = true
	volConfig.AccessInfo.NVMeNamespaceUUID = "fakeUUID"
	volConfig.AccessInfo.NVMeSubsystemUUID = "fakeSubsystemUUID"
	volConfig.AccessInfo.NVMeTargetIPs = []string{"1.2.3.4"}
	volConfig.AccessInfo.NVMeSubsystemNQN = "nqn.fake.subsystem"
	tridentconfig.CurrentDriverContext = tridentconfig.ContextCSI

	publishInfo.Nodes = []*models.Node{
		{
			Name: "node1",
			NQN:  "nqn.2014-08.org.nvmexpress:uuid:fake-host-nqn",
		},
		{
			Name: "node2",
			NQN:  "nqn.2014-08.org.nvmexpress:uuid:other-host-nqn",
		},
	}

	// NVMeRemoveHostFromSubsystem - removes current host
	mock.EXPECT().NVMeGetHostsOfSubsystem(ctx, "fakeSubsystemUUID").
		Return([]*api.NvmeSubsystemHost{
			{NQN: "nqn.2014-08.org.nvmexpress:uuid:fake-host-nqn"},
		}, nil)
	mock.EXPECT().NVMeGetNamespaceUUIDsForSubsystem(ctx, "fakeSubsystemUUID").
		Return([]string{"fakeUUID"}, nil)
	mock.EXPECT().NVMeRemoveHostFromSubsystem(ctx, "nqn.2014-08.org.nvmexpress:uuid:fake-host-nqn", "fakeSubsystemUUID").
		Return(nil)

	// NVMeEnsureNamespaceUnmapped - namespace stays mapped because other hosts need it
	mock.EXPECT().NVMeIsNamespaceMapped(ctx, "fakeSubsystemUUID", "fakeUUID").
		Return(true, nil)
	mock.EXPECT().NVMeGetHostsOfSubsystem(ctx, "fakeSubsystemUUID").
		Return([]*api.NvmeSubsystemHost{
			{NQN: "nqn.2014-08.org.nvmexpress:uuid:other-host-nqn"}, // Other host still present
		}, nil)
	// NVMeSubsystemRemoveNamespace should NOT be called because other hosts need this namespace

	// deleteSubsystemIfEmpty - subsystem still has namespaces
	mock.EXPECT().NVMeSubsystemGetNamespaceCount(ctx, "fakeSubsystemUUID").
		Return(int64(1), nil)

	err = d.Unpublish(ctx, volConfig, publishInfo)

	assert.NoError(t, err, "expected no error during unpublish for RWX volume")
	// AccessInfo should NOT be cleared because namespace was not unmapped
	assert.Equal(t, []string{"1.2.3.4"}, volConfig.AccessInfo.NVMeTargetIPs, "expected NVMeTargetIPs to be preserved")
	assert.Equal(t, "nqn.fake.subsystem", volConfig.AccessInfo.NVMeSubsystemNQN, "expected NVMeSubsystemNQN to be preserved")
	assert.Equal(t, "fakeSubsystemUUID", volConfig.AccessInfo.NVMeSubsystemUUID, "expected NVMeSubsystemUUID to be preserved")
}

// Constants and helpers for the unpublish tests below, which cover volumes whose NVMe subsystem isn't known from
// the volume's access info. In every test gomock fails on any call that isn't expected, so a test that only
// mocks reads also proves nothing is removed, unmapped or deleted.
const (
	unpubHostNQN       = "nqn.2014-08.org.nvmexpress:uuid:fake-host-nqn"
	unpubOtherHostNQN  = "nqn.2014-08.org.nvmexpress:uuid:other-host-nqn"
	unpubNamespaceUUID = "fakeNamespaceUUID"
	unpubOtherNSUUID   = "otherNamespaceUUID"
	unpubTridentUUID   = "fakeUUID"
	unpubHostName      = "fakeHostName"
	// Names Trident's Publish would use for unpubHostName / unpubTridentUUID
	unpubSuperSSName   = superSubsystemNamePrefix + unpubTridentUUID + "_1"
	unpubNodeSSName    = unpubHostName + "_" + unpubTridentUUID
	unpubForeignSSName = "customer_managed_subsystem"
)

func newUnpublishVolConfig(subsystemUUID string) *storage.VolumeConfig {
	volConfig := &storage.VolumeConfig{Name: "pvc-fake", InternalName: "trident_pvc_fake"}
	volConfig.AccessInfo.NVMeNamespaceUUID = unpubNamespaceUUID
	volConfig.AccessInfo.NVMeSubsystemUUID = subsystemUUID
	volConfig.AccessInfo.NVMeSubsystemNQN = "nqn.fake.subsystem"
	volConfig.AccessInfo.NVMeTargetIPs = []string{"1.2.3.4"}
	return volConfig
}

func newUnpublishPublishInfo(hostNQN string) *models.VolumePublishInfo {
	return &models.VolumePublishInfo{HostName: unpubHostName, TridentUUID: unpubTridentUUID, HostNQN: hostNQN}
}

// expectFullSubsystemCleanup expects the calls that remove the host from a subsystem holding only this volume's
// namespace, unmap the namespace and delete the then empty subsystem. hostPresent says whether the host is still
// in the subsystem.
func expectFullSubsystemCleanup(mock *mockapi.MockOntapAPI, ssUUID string, hostPresent bool) {
	hosts := []*api.NvmeSubsystemHost{}
	if hostPresent {
		hosts = []*api.NvmeSubsystemHost{{NQN: unpubHostNQN}}
	}
	gomock.InOrder(
		mock.EXPECT().NVMeGetHostsOfSubsystem(ctx, ssUUID).Return(hosts, nil),
		mock.EXPECT().NVMeGetHostsOfSubsystem(ctx, ssUUID).Return([]*api.NvmeSubsystemHost{}, nil),
	)
	if hostPresent {
		mock.EXPECT().NVMeGetNamespaceUUIDsForSubsystem(ctx, ssUUID).Return([]string{unpubNamespaceUUID}, nil)
		mock.EXPECT().NVMeRemoveHostFromSubsystem(ctx, unpubHostNQN, ssUUID).Return(nil)
	}
	mock.EXPECT().NVMeIsNamespaceMapped(ctx, ssUUID, unpubNamespaceUUID).Return(true, nil)
	mock.EXPECT().NVMeSubsystemRemoveNamespace(ctx, ssUUID, unpubNamespaceUUID).Return(nil)
	mock.EXPECT().NVMeSubsystemGetNamespaceCount(ctx, ssUUID).Return(int64(0), nil)
	mock.EXPECT().NVMeSubsystemDelete(ctx, ssUUID).Return(nil)
}

// TestUnpublish_EmptySubsystemUUID covers volumes whose NVMeSubsystemUUID was never persisted (for example, a
// publish failed after the volume publication was saved, or an RWX unpublish cleared the shared access info).
// Unpublish must never call the subsystem APIs with an empty UUID, must only touch subsystems that Trident owns for
// this host or that contain the host, and must keep every safety check of the recorded-subsystem path.
func TestUnpublish_EmptySubsystemUUID(t *testing.T) {
	tests := []struct {
		name        string
		hostNQN     string
		nsUUID      string
		setupMocks  func(mock *mockapi.MockOntapAPI)
		expectError bool
		// expectCleared says whether the subsystem access info (NQN, target IPs) must be cleared afterwards.
		expectCleared bool
	}{
		{
			name:          "NoNamespaceUUID",
			hostNQN:       unpubHostNQN,
			nsUUID:        "",
			setupMocks:    func(mock *mockapi.MockOntapAPI) {},
			expectCleared: true,
		},
		{
			// Customer case: the namespace was never mapped (the map failed because the SVM has no NVMe LIFs).
			name:    "NamespaceNotMappedToAnySubsystem",
			hostNQN: unpubHostNQN,
			nsUUID:  unpubNamespaceUUID,
			setupMocks: func(mock *mockapi.MockOntapAPI) {
				mock.EXPECT().NVMeGetSubsystemsForNamespace(ctx, unpubNamespaceUUID).Return([]api.NVMeSubsystem{}, nil)
			},
			expectCleared: true,
		},
		{
			name:    "SubsystemLookupFails",
			hostNQN: unpubHostNQN,
			nsUUID:  unpubNamespaceUUID,
			setupMocks: func(mock *mockapi.MockOntapAPI) {
				mock.EXPECT().NVMeGetSubsystemsForNamespace(ctx, unpubNamespaceUUID).
					Return(nil, fmt.Errorf("ONTAP unavailable"))
			},
			expectError: true,
		},
		{
			name:    "OwnedSuperSubsystemIsCleanedUp",
			hostNQN: unpubHostNQN,
			nsUUID:  unpubNamespaceUUID,
			setupMocks: func(mock *mockapi.MockOntapAPI) {
				mock.EXPECT().NVMeGetSubsystemsForNamespace(ctx, unpubNamespaceUUID).
					Return([]api.NVMeSubsystem{{UUID: "superSSUUID", Name: unpubSuperSSName}}, nil)
				expectFullSubsystemCleanup(mock, "superSSUUID", true)
			},
			expectCleared: true,
		},
		{
			// Review comment: an earlier unpublish removed the host but failed before unmapping the namespace.
			name:    "OwnedNodeSubsystemHostAlreadyRemovedNamespaceStillMapped",
			hostNQN: unpubHostNQN,
			nsUUID:  unpubNamespaceUUID,
			setupMocks: func(mock *mockapi.MockOntapAPI) {
				mock.EXPECT().NVMeGetSubsystemsForNamespace(ctx, unpubNamespaceUUID).
					Return([]api.NVMeSubsystem{{UUID: "nodeSSUUID", Name: unpubNodeSSName}}, nil)
				expectFullSubsystemCleanup(mock, "nodeSSUUID", false)
			},
			expectCleared: true,
		},
		{
			name:    "OwnedPerVolumeSubsystemIsCleanedUp",
			hostNQN: unpubHostNQN,
			nsUUID:  unpubNamespaceUUID,
			setupMocks: func(mock *mockapi.MockOntapAPI) {
				mock.EXPECT().NVMeGetSubsystemsForNamespace(ctx, unpubNamespaceUUID).
					Return([]api.NVMeSubsystem{{
						UUID: "perVolSSUUID",
						Name: getNamespaceSpecificSubsystemName("trident_pvc_fake", "pvc-fake"),
					}}, nil)
				expectFullSubsystemCleanup(mock, "perVolSSUUID", true)
			},
			expectCleared: true,
		},
		{
			// A subsystem Trident doesn't own is only touched if the host is in it.
			name:    "ForeignSubsystemContainingHostIsCleanedUp",
			hostNQN: unpubHostNQN,
			nsUUID:  unpubNamespaceUUID,
			setupMocks: func(mock *mockapi.MockOntapAPI) {
				mock.EXPECT().NVMeGetSubsystemsForNamespace(ctx, unpubNamespaceUUID).
					Return([]api.NVMeSubsystem{{UUID: "foreignSSUUID", Name: unpubForeignSSName}}, nil)
				// Ownership check under the subsystem lock, then the same calls as any other cleanup.
				mock.EXPECT().NVMeGetHostsOfSubsystem(ctx, "foreignSSUUID").
					Return([]*api.NvmeSubsystemHost{{NQN: unpubHostNQN}}, nil)
				expectFullSubsystemCleanup(mock, "foreignSSUUID", true)
			},
			expectCleared: true,
		},
		{
			name:    "ForeignSubsystemWithoutHostIsUntouched",
			hostNQN: unpubHostNQN,
			nsUUID:  unpubNamespaceUUID,
			setupMocks: func(mock *mockapi.MockOntapAPI) {
				mock.EXPECT().NVMeGetSubsystemsForNamespace(ctx, unpubNamespaceUUID).
					Return([]api.NVMeSubsystem{{UUID: ""}, {UUID: "foreignSSUUID", Name: unpubForeignSSName}}, nil)
				mock.EXPECT().NVMeGetHostsOfSubsystem(ctx, "foreignSSUUID").
					Return([]*api.NvmeSubsystemHost{{NQN: unpubOtherHostNQN}}, nil)
			},
			expectCleared: true,
		},
		{
			name:    "ForeignSubsystemDisappeared",
			hostNQN: unpubHostNQN,
			nsUUID:  unpubNamespaceUUID,
			setupMocks: func(mock *mockapi.MockOntapAPI) {
				mock.EXPECT().NVMeGetSubsystemsForNamespace(ctx, unpubNamespaceUUID).
					Return([]api.NVMeSubsystem{{UUID: "foreignSSUUID", Name: unpubForeignSSName}}, nil)
				mock.EXPECT().NVMeGetHostsOfSubsystem(ctx, "foreignSSUUID").
					Return(nil, errors.NotFoundError("subsystem not found"))
			},
			expectCleared: true,
		},
		{
			name:    "ForeignSubsystemHostCheckFails",
			hostNQN: unpubHostNQN,
			nsUUID:  unpubNamespaceUUID,
			setupMocks: func(mock *mockapi.MockOntapAPI) {
				mock.EXPECT().NVMeGetSubsystemsForNamespace(ctx, unpubNamespaceUUID).
					Return([]api.NVMeSubsystem{{UUID: "foreignSSUUID", Name: unpubForeignSSName}}, nil)
				mock.EXPECT().NVMeGetHostsOfSubsystem(ctx, "foreignSSUUID").
					Return(nil, fmt.Errorf("ONTAP unavailable"))
			},
			expectError: true,
		},
		{
			// Review comment: the host NQN is unknown. Trident-owned subsystems are still cleaned up, and a
			// subsystem Trident doesn't own is left alone without any call, since the host can't be matched.
			name:    "NoHostNQN",
			hostNQN: "",
			nsUUID:  unpubNamespaceUUID,
			setupMocks: func(mock *mockapi.MockOntapAPI) {
				mock.EXPECT().NVMeGetSubsystemsForNamespace(ctx, unpubNamespaceUUID).Return([]api.NVMeSubsystem{
					{UUID: "foreignSSUUID", Name: unpubForeignSSName},
					{UUID: "nodeSSUUID", Name: unpubNodeSSName},
				}, nil)
				expectFullSubsystemCleanup(mock, "nodeSSUUID", false)
			},
			expectCleared: true,
		},
		{
			// Review comment: the subsystem is deleted on ONTAP between host removal and namespace unmap.
			name:    "SubsystemDisappearsBeforeUnmap",
			hostNQN: unpubHostNQN,
			nsUUID:  unpubNamespaceUUID,
			setupMocks: func(mock *mockapi.MockOntapAPI) {
				mock.EXPECT().NVMeGetSubsystemsForNamespace(ctx, unpubNamespaceUUID).
					Return([]api.NVMeSubsystem{{UUID: "superSSUUID", Name: unpubSuperSSName}}, nil)
				gomock.InOrder(
					mock.EXPECT().NVMeGetHostsOfSubsystem(ctx, "superSSUUID").
						Return([]*api.NvmeSubsystemHost{{NQN: unpubHostNQN}}, nil),
					mock.EXPECT().NVMeGetHostsOfSubsystem(ctx, "superSSUUID").
						Return(nil, errors.NotFoundError("subsystem not found")),
				)
				mock.EXPECT().NVMeGetNamespaceUUIDsForSubsystem(ctx, "superSSUUID").
					Return([]string{unpubNamespaceUUID}, nil)
				mock.EXPECT().NVMeRemoveHostFromSubsystem(ctx, unpubHostNQN, "superSSUUID").Return(nil)
				mock.EXPECT().NVMeIsNamespaceMapped(ctx, "superSSUUID", unpubNamespaceUUID).Return(true, nil)
			},
			expectCleared: true,
		},
		{
			name:    "HostRemovalFails",
			hostNQN: unpubHostNQN,
			nsUUID:  unpubNamespaceUUID,
			setupMocks: func(mock *mockapi.MockOntapAPI) {
				mock.EXPECT().NVMeGetSubsystemsForNamespace(ctx, unpubNamespaceUUID).
					Return([]api.NVMeSubsystem{{UUID: "superSSUUID", Name: unpubSuperSSName}}, nil)
				mock.EXPECT().NVMeGetHostsOfSubsystem(ctx, "superSSUUID").
					Return([]*api.NvmeSubsystemHost{{NQN: unpubHostNQN}}, nil)
				mock.EXPECT().NVMeGetNamespaceUUIDsForSubsystem(ctx, "superSSUUID").
					Return([]string{unpubNamespaceUUID}, nil)
				mock.EXPECT().NVMeRemoveHostFromSubsystem(ctx, unpubHostNQN, "superSSUUID").
					Return(fmt.Errorf("ONTAP unavailable"))
			},
			expectError: true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			mockCtrl := gomock.NewController(t)
			mock := mockapi.NewMockOntapAPI(mockCtrl)
			d := newNVMeDriver(mock, nil, nil)
			test.setupMocks(mock)

			volConfig := newUnpublishVolConfig("")
			volConfig.AccessInfo.NVMeNamespaceUUID = test.nsUUID
			err := d.Unpublish(ctx, volConfig, newUnpublishPublishInfo(test.hostNQN))

			if test.expectError {
				assert.Error(t, err)
				assert.False(t, errors.IsNotFoundError(err), "a NotFound error would be treated as success")
			} else {
				assert.NoError(t, err)
			}
			assert.Empty(t, volConfig.AccessInfo.NVMeSubsystemUUID)
			if test.expectCleared {
				assert.Empty(t, volConfig.AccessInfo.NVMeSubsystemNQN)
				assert.Empty(t, volConfig.AccessInfo.NVMeTargetIPs)
			} else {
				assert.Equal(t, "nqn.fake.subsystem", volConfig.AccessInfo.NVMeSubsystemNQN)
				assert.Equal(t, []string{"1.2.3.4"}, volConfig.AccessInfo.NVMeTargetIPs)
			}
		})
	}
}

// TestUnpublish_EmptySubsystemUUID_SharedSubsystem pins that a subsystem found on ONTAP (not recorded on the
// volume) is left alone while other nodes or other namespaces still need it. Only reads are mocked, so gomock
// fails if the host is removed, the namespace is unmapped or the subsystem is deleted.
func TestUnpublish_EmptySubsystemUUID_SharedSubsystem(t *testing.T) {
	for _, tc := range []struct {
		name   string
		ssName string
	}{
		{name: "OwnedSuperSubsystem", ssName: unpubSuperSSName},
		{name: "ForeignSubsystemContainingHost", ssName: unpubForeignSSName},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mockCtrl := gomock.NewController(t)
			mock := mockapi.NewMockOntapAPI(mockCtrl)
			d := newNVMeDriver(mock, nil, nil)

			sharedHosts := []*api.NvmeSubsystemHost{{NQN: unpubHostNQN}, {NQN: unpubOtherHostNQN}}
			mock.EXPECT().NVMeGetSubsystemsForNamespace(ctx, unpubNamespaceUUID).
				Return([]api.NVMeSubsystem{{UUID: "sharedSSUUID", Name: tc.ssName}}, nil)
			// Host check (foreign only), RemoveHostFromSubsystem check, otherHostsNeedNamespace check
			mock.EXPECT().NVMeGetHostsOfSubsystem(ctx, "sharedSSUUID").Return(sharedHosts, nil).MinTimes(2).MaxTimes(3)
			mock.EXPECT().NVMeGetNamespaceUUIDsForSubsystem(ctx, "sharedSSUUID").
				Return([]string{unpubNamespaceUUID, unpubOtherNSUUID}, nil)
			mock.EXPECT().NVMeIsNamespaceMapped(ctx, "sharedSSUUID", unpubNamespaceUUID).Return(true, nil)
			mock.EXPECT().NVMeSubsystemGetNamespaceCount(ctx, "sharedSSUUID").Return(int64(2), nil)

			volConfig := newUnpublishVolConfig("")
			publishInfo := newUnpublishPublishInfo(unpubHostNQN)
			// This host still has another namespace from the subsystem, and another node still has this volume.
			publishInfo.HostNVMeNamespaceUUIDs = []string{unpubOtherNSUUID}
			publishInfo.Nodes = []*models.Node{{Name: "otherNode", NQN: unpubOtherHostNQN}}

			assert.NoError(t, d.Unpublish(ctx, volConfig, publishInfo))
			// The namespace is still mapped for the other node, so the access info is kept.
			assert.Equal(t, "nqn.fake.subsystem", volConfig.AccessInfo.NVMeSubsystemNQN)
			assert.Equal(t, []string{"1.2.3.4"}, volConfig.AccessInfo.NVMeTargetIPs)
		})
	}
}

// TestUnpublish_EmptySubsystemUUID_TwoSubsystems covers the loop continuing after the first subsystem is cleaned
// up, firing each fault-injection hook only once, and keeping the access info when a later subsystem fails.
func TestUnpublish_EmptySubsystemUUID_TwoSubsystems(t *testing.T) {
	twoSubsystems := []api.NVMeSubsystem{
		{UUID: "nodeSSUUID", Name: unpubNodeSSName},
		{UUID: "superSSUUID", Name: unpubSuperSSName},
	}

	t.Run("BothCleanedUpHooksFireOnce", func(t *testing.T) {
		mockCtrl := gomock.NewController(t)
		mock := mockapi.NewMockOntapAPI(mockCtrl)
		mock.EXPECT().NVMeGetSubsystemsForNamespace(ctx, unpubNamespaceUUID).Return(twoSubsystems, nil)
		expectFullSubsystemCleanup(mock, "nodeSSUUID", true)
		expectFullSubsystemCleanup(mock, "superSSUUID", true)

		hostHookCalls, unmapHookCalls := 0, 0
		volConfig := newUnpublishVolConfig("")
		err := unpublishNVMeVolume(ctx, mock, volConfig, newUnpublishPublishInfo(unpubHostNQN), unpubNodeSSName,
			func() error { hostHookCalls++; return nil }, func() error { unmapHookCalls++; return nil })

		assert.NoError(t, err)
		assert.Equal(t, 1, hostHookCalls)
		assert.Equal(t, 1, unmapHookCalls)
		assert.Empty(t, volConfig.AccessInfo.NVMeSubsystemNQN)
		assert.Empty(t, volConfig.AccessInfo.NVMeTargetIPs)
	})

	t.Run("SecondFailsAccessInfoKept", func(t *testing.T) {
		mockCtrl := gomock.NewController(t)
		mock := mockapi.NewMockOntapAPI(mockCtrl)
		mock.EXPECT().NVMeGetSubsystemsForNamespace(ctx, unpubNamespaceUUID).Return(twoSubsystems, nil)
		expectFullSubsystemCleanup(mock, "nodeSSUUID", true)
		mock.EXPECT().NVMeGetHostsOfSubsystem(ctx, "superSSUUID").Return(nil, fmt.Errorf("ONTAP unavailable"))

		volConfig := newUnpublishVolConfig("")
		err := unpublishNVMeVolume(ctx, mock, volConfig, newUnpublishPublishInfo(unpubHostNQN), unpubNodeSSName,
			nil, nil)

		assert.Error(t, err)
		assert.Equal(t, "nqn.fake.subsystem", volConfig.AccessInfo.NVMeSubsystemNQN)
		assert.Equal(t, []string{"1.2.3.4"}, volConfig.AccessInfo.NVMeTargetIPs)
	})

	t.Run("NilHooksDoNotPanic", func(t *testing.T) {
		mockCtrl := gomock.NewController(t)
		mock := mockapi.NewMockOntapAPI(mockCtrl)
		mock.EXPECT().NVMeGetSubsystemsForNamespace(ctx, unpubNamespaceUUID).
			Return([]api.NVMeSubsystem{{UUID: "nodeSSUUID", Name: unpubNodeSSName}}, nil)
		expectFullSubsystemCleanup(mock, "nodeSSUUID", true)

		assert.NotPanics(t, func() {
			assert.NoError(t, unpublishNVMeVolume(ctx, mock, newUnpublishVolConfig(""),
				newUnpublishPublishInfo(unpubHostNQN), unpubNodeSSName, nil, nil))
		})
	})

	t.Run("HookErrorIsReturned", func(t *testing.T) {
		mockCtrl := gomock.NewController(t)
		mock := mockapi.NewMockOntapAPI(mockCtrl)
		mock.EXPECT().NVMeGetSubsystemsForNamespace(ctx, unpubNamespaceUUID).Return(twoSubsystems, nil)

		err := unpublishNVMeVolume(ctx, mock, newUnpublishVolConfig(""), newUnpublishPublishInfo(unpubHostNQN),
			unpubNodeSSName, func() error { return fmt.Errorf("injected") }, nil)

		assert.ErrorContains(t, err, "injected")
	})
}

// TestUnpublish_SubsystemNoLongerExists verifies that a recorded subsystem that was removed from ONTAP is treated
// as already unpublished, that the namespace is then looked up in case it is still mapped elsewhere for this host,
// and that the stale subsystem access info is cleared only once that succeeds.
func TestUnpublish_SubsystemNoLongerExists(t *testing.T) {
	deletedErr := errors.WrapWithNotFoundError(fmt.Errorf("404"), "subsystem %s not found", "deletedSubsystemUUID")

	tests := []struct {
		name        string
		setupMocks  func(mock *mockapi.MockOntapAPI)
		expectError bool
	}{
		{
			name: "NamespaceNotMappedElsewhere",
			setupMocks: func(mock *mockapi.MockOntapAPI) {
				mock.EXPECT().NVMeGetHostsOfSubsystem(ctx, "deletedSubsystemUUID").Return(nil, deletedErr)
				mock.EXPECT().NVMeGetSubsystemsForNamespace(ctx, unpubNamespaceUUID).Return([]api.NVMeSubsystem{}, nil)
			},
		},
		{
			name: "NamespaceStillMappedToHostsNodeSubsystem",
			setupMocks: func(mock *mockapi.MockOntapAPI) {
				mock.EXPECT().NVMeGetHostsOfSubsystem(ctx, "deletedSubsystemUUID").Return(nil, deletedErr)
				mock.EXPECT().NVMeGetSubsystemsForNamespace(ctx, unpubNamespaceUUID).
					Return([]api.NVMeSubsystem{{UUID: "nodeSSUUID", Name: unpubNodeSSName}}, nil)
				expectFullSubsystemCleanup(mock, "nodeSSUUID", true)
			},
		},
		{
			name: "LookupFails",
			setupMocks: func(mock *mockapi.MockOntapAPI) {
				mock.EXPECT().NVMeGetHostsOfSubsystem(ctx, "deletedSubsystemUUID").Return(nil, deletedErr)
				mock.EXPECT().NVMeGetSubsystemsForNamespace(ctx, unpubNamespaceUUID).
					Return(nil, fmt.Errorf("ONTAP unavailable"))
			},
			expectError: true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			mockCtrl := gomock.NewController(t)
			mock := mockapi.NewMockOntapAPI(mockCtrl)
			d := newNVMeDriver(mock, nil, nil)
			test.setupMocks(mock)

			volConfig := newUnpublishVolConfig("deletedSubsystemUUID")
			err := d.Unpublish(ctx, volConfig, newUnpublishPublishInfo(unpubHostNQN))

			if test.expectError {
				assert.Error(t, err)
				assert.Equal(t, "deletedSubsystemUUID", volConfig.AccessInfo.NVMeSubsystemUUID,
					"access info must be kept until the unpublish succeeds")
				return
			}
			assert.NoError(t, err)
			assert.Empty(t, volConfig.AccessInfo.NVMeSubsystemUUID)
			assert.Empty(t, volConfig.AccessInfo.NVMeSubsystemNQN)
			assert.Empty(t, volConfig.AccessInfo.NVMeTargetIPs)
		})
	}
}

// namespaceLockAcquirable reports whether the namespace lock for uuid can be taken within timeout. If it can't, the
// goroutine trying to take it stays blocked until the lock is released.
func namespaceLockAcquirable(uuid string, timeout time.Duration) bool {
	acquired := make(chan struct{})
	go func() {
		namespaceMutex.Lock(uuid)
		namespaceMutex.Unlock(uuid)
		close(acquired)
	}()
	select {
	case <-acquired:
		return true
	case <-time.After(timeout):
		return false
	}
}

// When the recorded subsystem is gone, the namespace lock must be held without a gap from the recorded-subsystem
// check through the lookup of the subsystems the namespace is mapped to. Otherwise a concurrent publish of the
// namespace could map it in between, and the lookup would treat that new mapping as leftover state. The gap can't
// be observed from the mocks, so this checks that unpublishNVMeVolume holds the lock during both steps and that
// unpublishNVMeVolumeFromMappedSubsystems doesn't take it itself, which it would only need to if the caller had
// released it.
func TestUnpublish_SubsystemNoLongerExists_NamespaceLockHeldThroughLookup(t *testing.T) {
	t.Run("MappedSubsystemsLookupDoesNotTakeNamespaceLock", func(t *testing.T) {
		mockCtrl := gomock.NewController(t)
		mock := mockapi.NewMockOntapAPI(mockCtrl)
		mock.EXPECT().NVMeGetSubsystemsForNamespace(ctx, unpubNamespaceUUID).DoAndReturn(
			func(_ context.Context, _ string) ([]api.NVMeSubsystem, error) {
				assert.True(t, namespaceLockAcquirable(unpubNamespaceUUID, 5*time.Second),
					"unpublishNVMeVolumeFromMappedSubsystems must not take the namespace lock; the caller holds it")
				return []api.NVMeSubsystem{}, nil
			})

		allUnmapped, err := unpublishNVMeVolumeFromMappedSubsystems(ctx, mock, newUnpublishVolConfig(""),
			newUnpublishPublishInfo(unpubHostNQN), unpubNodeSSName, &nvmeUnpublishHooks{})

		assert.NoError(t, err)
		assert.True(t, allUnmapped)
	})

	t.Run("UnpublishHoldsNamespaceLockDuringCheckAndLookup", func(t *testing.T) {
		deletedErr := errors.WrapWithNotFoundError(fmt.Errorf("404"), "subsystem %s not found",
			"deletedSubsystemUUID")

		mockCtrl := gomock.NewController(t)
		mock := mockapi.NewMockOntapAPI(mockCtrl)
		d := newNVMeDriver(mock, nil, nil)

		mock.EXPECT().NVMeGetHostsOfSubsystem(ctx, "deletedSubsystemUUID").DoAndReturn(
			func(_ context.Context, _ string) ([]*api.NvmeSubsystemHost, error) {
				assert.False(t, namespaceLockAcquirable(unpubNamespaceUUID, 50*time.Millisecond),
					"namespace lock not held during the recorded-subsystem check")
				return nil, deletedErr
			})
		mock.EXPECT().NVMeGetSubsystemsForNamespace(ctx, unpubNamespaceUUID).DoAndReturn(
			func(_ context.Context, _ string) ([]api.NVMeSubsystem, error) {
				assert.False(t, namespaceLockAcquirable(unpubNamespaceUUID, 50*time.Millisecond),
					"namespace lock not held during the lookup of mapped subsystems")
				return []api.NVMeSubsystem{}, nil
			})

		assert.NoError(t, d.Unpublish(ctx, newUnpublishVolConfig("deletedSubsystemUUID"),
			newUnpublishPublishInfo(unpubHostNQN)))
		assert.True(t, namespaceLockAcquirable(unpubNamespaceUUID, 5*time.Second),
			"namespace lock not released after unpublish")
	})
}

// With no namespace UUID there is nothing to serialize on, so unpublish must not take the namespace lock on the
// empty key, which would serialize unrelated unpublishes.
func TestUnpublish_EmptyNamespaceUUID_DoesNotTakeNamespaceLock(t *testing.T) {
	deletedErr := errors.WrapWithNotFoundError(fmt.Errorf("404"), "subsystem %s not found", "deletedSubsystemUUID")

	mockCtrl := gomock.NewController(t)
	mock := mockapi.NewMockOntapAPI(mockCtrl)
	mock.EXPECT().NVMeGetHostsOfSubsystem(ctx, "deletedSubsystemUUID").Return(nil, deletedErr)

	volConfig := newUnpublishVolConfig("deletedSubsystemUUID")
	volConfig.AccessInfo.NVMeNamespaceUUID = ""

	namespaceMutex.Lock("")
	defer namespaceMutex.Unlock("")

	done := make(chan error, 1)
	go func() {
		done <- unpublishNVMeVolume(ctx, mock, volConfig, newUnpublishPublishInfo(unpubHostNQN), unpubNodeSSName,
			nil, nil)
	}()

	select {
	case err := <-done:
		assert.NoError(t, err)
		assert.Empty(t, volConfig.AccessInfo.NVMeSubsystemUUID)
	case <-time.After(5 * time.Second):
		t.Fatal("unpublish with an empty namespace UUID blocked on the namespace lock for the empty key")
	}
}

func TestIsTridentNVMeSubsystemForUnpublish(t *testing.T) {
	volConfig := &storage.VolumeConfig{Name: "pvc-fake", InternalName: "trident_pvc_fake"}
	publishInfo := newUnpublishPublishInfo(unpubHostNQN)

	assert.True(t, isTridentNVMeSubsystemForUnpublish(unpubSuperSSName, volConfig, publishInfo, unpubNodeSSName))
	assert.True(t, isTridentNVMeSubsystemForUnpublish(unpubNodeSSName, volConfig, publishInfo, unpubNodeSSName))
	assert.True(t, isTridentNVMeSubsystemForUnpublish("s_trident_pvc_fake", volConfig, publishInfo, unpubNodeSSName))

	// Another Trident's SuperSubsystem, another node's subsystem, foreign and empty names are not owned.
	assert.False(t, isTridentNVMeSubsystemForUnpublish(
		superSubsystemNamePrefix+"otherTridentUUID_1", volConfig, publishInfo, unpubNodeSSName))
	assert.False(t, isTridentNVMeSubsystemForUnpublish(
		"otherHost_"+unpubTridentUUID, volConfig, publishInfo, unpubNodeSSName))
	assert.False(t, isTridentNVMeSubsystemForUnpublish(unpubForeignSSName, volConfig, publishInfo, unpubNodeSSName))
	assert.False(t, isTridentNVMeSubsystemForUnpublish("", volConfig, publishInfo, ""))
	assert.False(t, isTridentNVMeSubsystemForUnpublish(unpubNodeSSName, volConfig, publishInfo, ""))
	assert.False(t, isTridentNVMeSubsystemForUnpublish(unpubSuperSSName, volConfig,
		&models.VolumePublishInfo{HostNQN: unpubHostNQN}, ""))

	// Names that getNamespaceSpecificSubsystemName can't handle must not panic.
	longVolConfig := &storage.VolumeConfig{Name: strings.Repeat("p", 70), InternalName: strings.Repeat("i", 70)}
	assert.NotPanics(t, func() {
		assert.False(t, isTridentNVMeSubsystemForUnpublish(unpubForeignSSName, longVolConfig, publishInfo, ""))
	})
}

func TestNodeSpecificSubsystemNameForUnpublish(t *testing.T) {
	_, expected, err := getUniqueNodeSpecificSubsystemName(
		unpubHostName, unpubTridentUUID, nvmeSubsystemPrefix, maximumSubsystemNameLength)
	assert.NoError(t, err)
	assert.Equal(t, unpubNodeSSName, expected)
	assert.Equal(t, expected, nodeSpecificSubsystemNameForUnpublish(newUnpublishPublishInfo(""), nvmeSubsystemPrefix))
	assert.Empty(t, nodeSpecificSubsystemNameForUnpublish(&models.VolumePublishInfo{}, nvmeSubsystemPrefix))
}

func TestUnpublish_PerNamespaceSubsystem(t *testing.T) {
	const (
		ssUUID = "fakeSsUUID"
		nsUUID = "fakeNsUUID"
	)
	newVolConfig := func() *storage.VolumeConfig {
		return &storage.VolumeConfig{
			Name:         "pvc-5c1e2d3f-1111-2222-3333-444455556666",
			InternalName: "trident_pvc_5c1e2d3f_1111_2222_3333_444455556666",
			FileSystem:   filesystem.Raw,
			AccessInfo: models.VolumeAccessInfo{
				NVMeAccessInfo: models.NVMeAccessInfo{
					NVMeNamespaceUUID: nsUUID,
					NVMeSubsystemUUID: ssUUID,
					NVMeSubsystemNQN:  "fakeSsNQN",
				},
			},
		}
	}

	t.Run("migration peer still published keeps mapping", func(t *testing.T) {
		d, mockAPI := newNVMeDriverAndMockApi(t)
		volConfig := newVolConfig()
		publishInfo := &models.VolumePublishInfo{
			HostNQN: "nqn.host.a",
			Nodes:   []*models.Node{{Name: "node-b", NQN: "nqn.host.b"}},
		}

		mockAPI.EXPECT().NVMeGetHostsOfSubsystem(ctx, ssUUID).Return(
			[]*api.NvmeSubsystemHost{{NQN: "nqn.host.a"}, {NQN: "nqn.host.b"}}, nil)
		mockAPI.EXPECT().NVMeGetNamespaceUUIDsForSubsystem(ctx, ssUUID).Return([]string{nsUUID}, nil)
		mockAPI.EXPECT().NVMeRemoveHostFromSubsystem(ctx, "nqn.host.a", ssUUID).Return(nil)
		mockAPI.EXPECT().NVMeIsNamespaceMapped(ctx, ssUUID, nsUUID).Return(true, nil)
		mockAPI.EXPECT().NVMeGetHostsOfSubsystem(ctx, ssUUID).Return(
			[]*api.NvmeSubsystemHost{{NQN: "nqn.host.b"}}, nil)
		mockAPI.EXPECT().NVMeSubsystemGetNamespaceCount(ctx, ssUUID).Return(int64(1), nil)

		assert.NoError(t, d.Unpublish(ctx, volConfig, publishInfo))
		assert.Equal(t, ssUUID, volConfig.AccessInfo.NVMeSubsystemUUID)
	})

	t.Run("last node unmaps namespace and deletes subsystem", func(t *testing.T) {
		d, mockAPI := newNVMeDriverAndMockApi(t)
		volConfig := newVolConfig()
		publishInfo := &models.VolumePublishInfo{HostNQN: "nqn.host.b"}

		mockAPI.EXPECT().NVMeGetHostsOfSubsystem(ctx, ssUUID).Return(
			[]*api.NvmeSubsystemHost{{NQN: "nqn.host.b"}}, nil)
		mockAPI.EXPECT().NVMeGetNamespaceUUIDsForSubsystem(ctx, ssUUID).Return([]string{nsUUID}, nil)
		mockAPI.EXPECT().NVMeRemoveHostFromSubsystem(ctx, "nqn.host.b", ssUUID).Return(nil)
		mockAPI.EXPECT().NVMeIsNamespaceMapped(ctx, ssUUID, nsUUID).Return(true, nil)
		mockAPI.EXPECT().NVMeGetHostsOfSubsystem(ctx, ssUUID).Return([]*api.NvmeSubsystemHost{}, nil)
		mockAPI.EXPECT().NVMeSubsystemRemoveNamespace(ctx, ssUUID, nsUUID).Return(nil)
		mockAPI.EXPECT().NVMeSubsystemGetNamespaceCount(ctx, ssUUID).Return(int64(0), nil)
		mockAPI.EXPECT().NVMeSubsystemDelete(ctx, ssUUID).Return(nil)

		assert.NoError(t, d.Unpublish(ctx, volConfig, publishInfo))
		assert.Empty(t, volConfig.AccessInfo.NVMeSubsystemUUID)
	})
}
func TestCreatePrepare(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	mock := mockapi.NewMockOntapAPI(mockCtrl)
	d := newNVMeDriver(mock, nil, nil)
	volConfig := &storage.VolumeConfig{
		Name:         "fakeVolName",
		InternalName: "fakeInternalName",
	}
	volConfig.ImportNotManaged = false
	restoreOnCleanup(t, &tridentconfig.CurrentDriverContext)
	tridentconfig.CurrentDriverContext = tridentconfig.ContextCSI
	pool := storage.NewStoragePool(nil, "dummyPool")

	d.CreatePrepare(ctx, volConfig, pool)

	assert.Equal(t, "test_fakeVolName", volConfig.InternalName, "Incorrect volume internal name.")
	assert.True(t, volConfig.AccessInfo.PublishEnforcement, "Publish enforcement not enabled.")
}

func TestNVMeCreatePrepare_NilPool(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)
	d := newNVMeDriver(mockAPI, nil, nil)
	defer mockCtrl.Finish()

	volConfig := storage.VolumeConfig{Name: "newVolume", Namespace: "testNamespace", StorageClass: "testSC"}

	volConfig.ImportNotManaged = false
	originalContext := tridentconfig.CurrentDriverContext
	tridentconfig.CurrentDriverContext = tridentconfig.ContextCSI
	defer func() { tridentconfig.CurrentDriverContext = originalContext }()

	d.Config.NameTemplate = `{{.volume.Name}}_{{.volume.Namespace}}_{{.volume.StorageClass}}`

	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)
	mockAPI.EXPECT().IsSVMDRCapable(ctx).Return(true, nil).AnyTimes()
	mockAPI.EXPECT().GetSVMAggregateNames(ctx).AnyTimes().Return([]string{ONTAPTEST_VSERVER_AGGR_NAME}, nil)
	mockAPI.EXPECT().GetSVMAggregateAttributes(gomock.Any()).AnyTimes().Return(
		map[string]string{ONTAPTEST_VSERVER_AGGR_NAME: "vmdisk"}, nil,
	)

	d.managedPool, d.physicalPools, _, _ = InitializeStoragePoolsCommon(
		ctx, d, d.getStoragePoolAttributes(ctx), d.BackendName())

	d.CreatePrepare(ctx, &volConfig, nil)
	assert.Equal(t, "newVolume_testNamespace_testSC", volConfig.InternalName, "Incorrect volume internal name.")
}

func TestNVMeCreatePrepare_NilPool_templateNotContainVolumeName(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)
	d := newNVMeDriver(mockAPI, nil, nil)
	defer mockCtrl.Finish()

	volConfig := storage.VolumeConfig{Name: "pvc-1234567", Namespace: "testNamespace", StorageClass: "testSC"}

	volConfig.ImportNotManaged = false
	originalContext := tridentconfig.CurrentDriverContext
	tridentconfig.CurrentDriverContext = tridentconfig.ContextCSI
	defer func() { tridentconfig.CurrentDriverContext = originalContext }()

	d.Config.NameTemplate = `{{.volume.Namespace}}_{{.volume.StorageClass}}_{{slice .volume.Name 4 9}}`

	mockAPI.EXPECT().SVMName().AnyTimes().Return("SVM1")
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)
	mockAPI.EXPECT().IsSVMDRCapable(ctx).Return(true, nil).AnyTimes()
	mockAPI.EXPECT().GetSVMAggregateNames(ctx).AnyTimes().Return([]string{ONTAPTEST_VSERVER_AGGR_NAME}, nil)
	mockAPI.EXPECT().GetSVMAggregateAttributes(gomock.Any()).AnyTimes().Return(
		map[string]string{ONTAPTEST_VSERVER_AGGR_NAME: "vmdisk"}, nil,
	)

	d.managedPool, d.physicalPools, _, _ = InitializeStoragePoolsCommon(
		ctx, d, d.getStoragePoolAttributes(ctx), d.BackendName())

	d.CreatePrepare(ctx, &volConfig, nil)
	assert.Equal(t, "testNamespace_testSC_12345", volConfig.InternalName, "Incorrect volume internal name.")
}

func TestNVMeResize_VolumeExistsErrors(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	_, volConfig, _ := getNVMeCreateArgs(d)

	// API call fails use case.
	mAPI.EXPECT().VolumeExists(ctx, gomock.Any()).Return(false, errors.New("api call failed"))

	err := d.Resize(ctx, volConfig, 100)

	assert.ErrorContains(t, err, "error occurred checking for existing volume")

	// Volume doesn't exist.
	mAPI.EXPECT().VolumeExists(ctx, gomock.Any()).Return(false, nil)

	err = d.Resize(ctx, volConfig, 100)

	assert.ErrorContains(t, err, "does not exist")
}

func TestNVMeResize_GetVolumeSizeError(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	_, volConfig, _ := getNVMeCreateArgs(d)

	mAPI.EXPECT().VolumeExists(ctx, gomock.Any()).Return(true, nil)
	mAPI.EXPECT().VolumeSize(ctx, gomock.Any()).Return(uint64(0), errors.New("api call failed"))

	err := d.Resize(ctx, volConfig, 100)

	assert.ErrorContains(t, err, "error occurred when checking volume size")
}

func TestNVMeResize_GetNamespaceError(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	_, volConfig, _ := getNVMeCreateArgs(d)

	mAPI.EXPECT().VolumeExists(ctx, gomock.Any()).Return(true, nil)
	mAPI.EXPECT().VolumeSize(ctx, gomock.Any()).Return(uint64(200), nil)
	mAPI.EXPECT().NVMeNamespaceGetByName(ctx, gomock.Any()).Return(nil, errors.New("api call failed"))

	err := d.Resize(ctx, volConfig, 100)

	assert.ErrorContains(t, err, "api call failed")
}

func TestNVMeResize_ParseNamespaceSizeError(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	_, volConfig, _ := getNVMeCreateArgs(d)
	ns := &api.NVMeNamespace{Name: "/vol/vol1/namespace0", Size: "-100"}

	mAPI.EXPECT().VolumeExists(ctx, gomock.Any()).Return(true, nil)
	mAPI.EXPECT().VolumeSize(ctx, gomock.Any()).Return(uint64(200), nil)
	mAPI.EXPECT().NVMeNamespaceGetByName(ctx, gomock.Any()).Return(ns, nil)

	err := d.Resize(ctx, volConfig, 100)

	assert.ErrorContains(t, err, "error while parsing namespace size")
}

func TestNVMeResize_LessRequestedSizeError(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	_, volConfig, _ := getNVMeCreateArgs(d)
	ns := &api.NVMeNamespace{Name: "/vol/vol1/namespace0", Size: "100"}

	mAPI.EXPECT().VolumeExists(ctx, gomock.Any()).Return(true, nil)
	mAPI.EXPECT().VolumeSize(ctx, gomock.Any()).Return(uint64(200), nil)
	mAPI.EXPECT().NVMeNamespaceGetByName(ctx, gomock.Any()).Return(ns, nil)

	err := d.Resize(ctx, volConfig, 99)

	assert.ErrorContains(t, err, "less than existing volume size")
}

func TestNVMeResize_SameNamespaceSize(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	_, volConfig, _ := getNVMeCreateArgs(d)
	ns := &api.NVMeNamespace{Name: "/vol/vol1/namespace0", Size: "100"}

	mAPI.EXPECT().VolumeExists(ctx, gomock.Any()).Return(true, nil)
	mAPI.EXPECT().VolumeSize(ctx, gomock.Any()).Return(uint64(200), nil)
	mAPI.EXPECT().NVMeNamespaceGetByName(ctx, gomock.Any()).Return(ns, nil)
	mAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Return(nil, errors.New("api call failed"))

	err := d.Resize(ctx, volConfig, 120)

	assert.NoError(t, err, "Failed to resize.")
	assert.Equal(t, "100", volConfig.Size, "Resize failed.")
}

func TestNVMeResize_AggrLimitsError(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	_, volConfig, _ := getNVMeCreateArgs(d)
	ns := &api.NVMeNamespace{Name: "/vol/vol1/namespace0", Size: "100"}

	mAPI.EXPECT().VolumeExists(ctx, gomock.Any()).Return(true, nil)
	mAPI.EXPECT().VolumeSize(ctx, gomock.Any()).Return(uint64(200), nil)
	mAPI.EXPECT().NVMeNamespaceGetByName(ctx, gomock.Any()).Return(ns, nil)
	mAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Return(nil, errors.New("api call failed")).Times(2)

	err := d.Resize(ctx, volConfig, tridentconfig.SANResizeDelta+200)

	assert.ErrorContains(t, err, "api call failed")
}

func TestNVMeResize_DriverVolumeLimitError(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	_, volConfig, _ := getNVMeCreateArgs(d)
	ns := &api.NVMeNamespace{Name: "/vol/vol1/namespace0", Size: "100"}
	vol := &api.Volume{Aggregates: []string{"data"}}
	d.Config.LimitVolumeSize = "1000.1000"

	mAPI.EXPECT().VolumeExists(ctx, gomock.Any()).Return(true, nil)
	mAPI.EXPECT().VolumeSize(ctx, gomock.Any()).Return(uint64(200), nil)
	mAPI.EXPECT().NVMeNamespaceGetByName(ctx, gomock.Any()).Return(ns, nil)
	mAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Return(nil, errors.New("failed"))
	mAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Return(vol, nil)

	err := d.Resize(ctx, volConfig, tridentconfig.SANResizeDelta+200)

	assert.ErrorContains(t, err, "error parsing limitVolumeSize")
}

func TestNVMeResize_VolumeSetSizeError(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	_, volConfig, _ := getNVMeCreateArgs(d)
	ns := &api.NVMeNamespace{Name: "/vol/vol1/namespace0", Size: "100"}
	vol := &api.Volume{Aggregates: []string{"data"}}

	mAPI.EXPECT().VolumeExists(ctx, gomock.Any()).Return(true, nil)
	mAPI.EXPECT().VolumeSize(ctx, gomock.Any()).Return(uint64(200), nil)
	mAPI.EXPECT().NVMeNamespaceGetByName(ctx, gomock.Any()).Return(ns, nil)
	mAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Return(nil, errors.New("failed"))
	mAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Return(vol, nil)
	mAPI.EXPECT().VolumeSetSize(ctx, gomock.Any(), gomock.Any()).Return(errors.New("api call failed"))

	err := d.Resize(ctx, volConfig, tridentconfig.SANResizeDelta+200)

	assert.ErrorContains(t, err, "volume resize failed")
}

func TestNVMeResize_NamespaceSetSizeError(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	_, volConfig, _ := getNVMeCreateArgs(d)
	ns := &api.NVMeNamespace{Name: "/vol/vol1/namespace0", Size: "100"}
	vol := &api.Volume{Aggregates: []string{"data"}}

	mAPI.EXPECT().VolumeExists(ctx, gomock.Any()).Return(true, nil)
	mAPI.EXPECT().VolumeSize(ctx, gomock.Any()).Return(uint64(200), nil)
	mAPI.EXPECT().NVMeNamespaceGetByName(ctx, gomock.Any()).Return(ns, nil)
	mAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Return(nil, errors.New("failed"))
	mAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Return(vol, nil)
	mAPI.EXPECT().VolumeSetSize(ctx, gomock.Any(), gomock.Any()).Return(nil)
	mAPI.EXPECT().NVMeNamespaceSetSize(ctx, gomock.Any(), gomock.Any()).Return(errors.New("api call failed"))

	err := d.Resize(ctx, volConfig, tridentconfig.SANResizeDelta+200)

	assert.ErrorContains(t, err, "volume resize failed")
}

func TestNVMeResize_Success(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	_, volConfig, _ := getNVMeCreateArgs(d)
	ns := &api.NVMeNamespace{Name: "/vol/vol1/namespace0", Size: "100"}
	vol := &api.Volume{Aggregates: []string{"data"}}

	mAPI.EXPECT().VolumeExists(ctx, gomock.Any()).Return(true, nil)
	mAPI.EXPECT().VolumeSize(ctx, gomock.Any()).Return(uint64(200), nil)
	mAPI.EXPECT().NVMeNamespaceGetByName(ctx, gomock.Any()).Return(ns, nil)
	mAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Return(nil, errors.New("failed"))
	mAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Return(vol, nil)
	mAPI.EXPECT().VolumeSetSize(ctx, gomock.Any(), gomock.Any()).Return(nil)
	mAPI.EXPECT().NVMeNamespaceSetSize(ctx, gomock.Any(), gomock.Any()).Return(nil)

	err := d.Resize(ctx, volConfig, tridentconfig.SANResizeDelta+200)

	assert.NoError(t, err, "Volume resize failed.")
	assert.Equal(t, "50000200", volConfig.Size, "Incorrect namespace size after resize.")
}

func TestNVMeResize_VolumeLargerThanResizeRequest(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	_, volConfig, _ := getNVMeCreateArgs(d)
	threshold := 80
	volConfig.OntapAutosizeMode = api.VolumeAutosizeModeGrow
	volConfig.OntapAutosizeGrowThresholdPercent = strconv.Itoa(threshold)
	volConfig.OntapAutosizeMaximumSize = "5%"
	ns := &api.NVMeNamespace{Name: "/vol/vol1/namespace0", Size: "100"}
	vol := &api.Volume{Aggregates: []string{"data"}}

	mAPI.EXPECT().VolumeExists(ctx, gomock.Any()).Return(true, nil)
	mAPI.EXPECT().VolumeSize(ctx, gomock.Any()).Return(uint64(tridentconfig.SANResizeDelta*2), nil)
	mAPI.EXPECT().NVMeNamespaceGetByName(ctx, gomock.Any()).Return(ns, nil)
	mAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Return(nil, errors.New("failed"))
	mAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Return(vol, nil)
	mAPI.EXPECT().VolumeSetAutosizePolicy(ctx, volConfig.InternalName, "", api.VolumeAutosizePolicy{
		Mode:                 api.VolumeAutosizeModeGrow,
		GrowThresholdPercent: threshold,
		MaximumSizeBytes:     uint64(tridentconfig.SANResizeDelta * 2),
	}).Return(nil)
	mAPI.EXPECT().NVMeNamespaceSetSize(ctx, gomock.Any(), gomock.Any()).Return(nil)

	err := d.Resize(ctx, volConfig, tridentconfig.SANResizeDelta+200)

	assert.NoError(t, err, "Volume resize failed.")
	assert.Equal(t, "50000200", volConfig.Size, "Incorrect namespace size after resize.")
}

func TestNVMeResize_GrowAutosizeOrdering(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	_, volConfig, _ := getNVMeCreateArgs(d)
	threshold := 80
	volConfig.OntapAutosizeMode = api.VolumeAutosizeModeGrow
	volConfig.OntapAutosizeGrowThresholdPercent = strconv.Itoa(threshold)
	volConfig.OntapAutosizeMaximumSize = "20%"
	ns := &api.NVMeNamespace{Name: "/vol/vol1/namespace0", Size: "100"}
	vol := &api.Volume{Aggregates: []string{"data"}}

	mAPI.EXPECT().VolumeExists(ctx, gomock.Any()).Return(true, nil)
	mAPI.EXPECT().VolumeSize(ctx, gomock.Any()).Return(uint64(200), nil)
	mAPI.EXPECT().NVMeNamespaceGetByName(ctx, gomock.Any()).Return(ns, nil)
	mAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Return(nil, errors.New("failed"))
	mAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Return(vol, nil)

	setSizeCall := mAPI.EXPECT().VolumeSetSize(ctx, gomock.Any(), gomock.Any()).Return(nil)
	autosizeCall := mAPI.EXPECT().VolumeSetAutosizePolicy(
		ctx, volConfig.InternalName, "", gomock.Any(),
	).DoAndReturn(func(_ context.Context, _, _ string, policy api.VolumeAutosizePolicy) error {
		assert.Equal(t, api.VolumeAutosizeModeGrow, policy.Mode)
		assert.Equal(t, threshold, policy.GrowThresholdPercent)
		return nil
	})
	namespaceSizeCall := mAPI.EXPECT().NVMeNamespaceSetSize(ctx, gomock.Any(), gomock.Any()).Return(nil)
	gomock.InOrder(setSizeCall, autosizeCall, namespaceSizeCall)

	err := d.Resize(ctx, volConfig, tridentconfig.SANResizeDelta+200)

	assert.NoError(t, err, "Volume resize failed.")
}

func TestNVMeResize_AutosizeWriteFailure(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	_, volConfig, _ := getNVMeCreateArgs(d)
	threshold := 80
	volConfig.OntapAutosizeMode = api.VolumeAutosizeModeGrow
	volConfig.OntapAutosizeGrowThresholdPercent = strconv.Itoa(threshold)
	volConfig.OntapAutosizeMaximumSize = "20%"
	ns := &api.NVMeNamespace{Name: "/vol/vol1/namespace0", Size: "100"}
	vol := &api.Volume{Aggregates: []string{"data"}}

	mAPI.EXPECT().VolumeExists(ctx, gomock.Any()).Return(true, nil)
	mAPI.EXPECT().VolumeSize(ctx, gomock.Any()).Return(uint64(200), nil)
	mAPI.EXPECT().NVMeNamespaceGetByName(ctx, gomock.Any()).Return(ns, nil)
	mAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Return(nil, errors.New("failed"))
	mAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Return(vol, nil)

	setSizeCall := mAPI.EXPECT().VolumeSetSize(ctx, gomock.Any(), gomock.Any()).Return(nil)
	autosizeCall := mAPI.EXPECT().VolumeSetAutosizePolicy(
		ctx, volConfig.InternalName, "", gomock.Any(),
	).Return(errors.New("autosize modify failed"))
	gomock.InOrder(setSizeCall, autosizeCall)

	err := d.Resize(ctx, volConfig, tridentconfig.SANResizeDelta+200)

	assert.ErrorContains(t, err, "autosize modify failed")
}

func TestNVMeResize_AutosizeMaximumBelowRequestedSize(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	_, volConfig, _ := getNVMeCreateArgs(d)
	volConfig.OntapAutosizeMode = api.VolumeAutosizeModeGrow
	volConfig.OntapAutosizeGrowThresholdPercent = strconv.Itoa(80)
	volConfig.OntapAutosizeMaximumSize = "1"
	ns := &api.NVMeNamespace{Name: "/vol/vol1/namespace0", Size: "100"}
	vol := &api.Volume{Aggregates: []string{"data"}}

	mAPI.EXPECT().VolumeExists(ctx, gomock.Any()).Return(true, nil)
	mAPI.EXPECT().VolumeSize(ctx, gomock.Any()).Return(uint64(200), nil)
	mAPI.EXPECT().NVMeNamespaceGetByName(ctx, gomock.Any()).Return(ns, nil)
	mAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Return(nil, errors.New("failed"))
	mAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Return(vol, nil)

	err := d.Resize(ctx, volConfig, tridentconfig.SANResizeDelta+200)

	assert.ErrorContains(t, err, "below required FlexVol size")
}

func TestNVMeResize_CorruptSavedAutosizeThreshold(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	_, volConfig, _ := getNVMeCreateArgs(d)
	volConfig.OntapAutosizeMode = api.VolumeAutosizeModeGrow
	volConfig.OntapAutosizeGrowThresholdPercent = "abc"
	volConfig.OntapAutosizeMaximumSize = "20%"
	ns := &api.NVMeNamespace{Name: "/vol/vol1/namespace0", Size: "100"}
	vol := &api.Volume{Aggregates: []string{"data"}}

	mAPI.EXPECT().VolumeExists(ctx, gomock.Any()).Return(true, nil)
	mAPI.EXPECT().VolumeSize(ctx, gomock.Any()).Return(uint64(200), nil)
	mAPI.EXPECT().NVMeNamespaceGetByName(ctx, gomock.Any()).Return(ns, nil)
	mAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Return(nil, errors.New("failed"))
	mAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Return(vol, nil)
	mAPI.EXPECT().VolumeSetSize(gomock.Any(), gomock.Any(), gomock.Any()).Times(0)

	err := d.Resize(ctx, volConfig, tridentconfig.SANResizeDelta+200)

	assert.ErrorContains(t, err, `parse saved ontapAutosize growThresholdPercent "abc"`)
}

func TestCreateClone(t *testing.T) {
	type parameters struct {
		configureMockOntapAPI     func(mockAPI *mockapi.MockOntapAPI)
		configureDriver           func(driver *NVMeStorageDriver)
		cloneVolConfig            storage.VolumeConfig
		pool                      *storage.StoragePool
		expectError               bool
		validateCloneVolumeConfig func(t *testing.T, volConfig *storage.VolumeConfig)
	}

	pool := storage.NewStoragePool(nil, "fakepool")
	pool.InternalAttributes()[FileSystemType] = filesystem.Ext4
	pool.InternalAttributes()[SplitOnClone] = "true"
	pool.Attributes()["labels"] = sa.NewLabelOffer(map[string]string{
		"type": "clone",
	})

	poolWithBadName := storage.NewStoragePool(nil, "")
	poolWithBadName.InternalAttributes()[FileSystemType] = filesystem.Ext4
	poolWithBadName.InternalAttributes()[SplitOnClone] = "true"
	poolWithBadName.Attributes()["labels"] = sa.NewLabelOffer(map[string]string{
		"type": "clone",
	})

	poolWithNameTemplate := storage.NewStoragePool(nil, "fakepool")
	poolWithNameTemplate.InternalAttributes()[FileSystemType] = filesystem.Ext4
	poolWithNameTemplate.InternalAttributes()[SplitOnClone] = "true"
	poolWithNameTemplate.Attributes()["labels"] = sa.NewLabelOffer(map[string]string{
		"type": "clone",
	})
	poolWithNameTemplate.InternalAttributes()[NameTemplate] = "{{.config.StorageDriverName}}_{{.labels.Cluster}}_{{.volume.Namespace}}_{{.volume." + "RequestName}}"

	longLabelVal := "thisIsATestLabelWhoseLengthShouldExceed1023Characters_AddingSomeRandomCharacters_" +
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

	poolWithLongLabelVal := storage.NewStoragePool(nil, "fakepool")
	poolWithLongLabelVal.InternalAttributes()[FileSystemType] = filesystem.Ext4
	poolWithLongLabelVal.InternalAttributes()[SplitOnClone] = "true"
	poolWithLongLabelVal.Attributes()["labels"] = sa.NewLabelOffer(map[string]string{
		"type": "clone",
	})
	poolWithLongLabelVal.Attributes()[sa.Labels] = sa.NewLabelOffer(map[string]string{"key": longLabelVal})

	threshold := 80
	tests := map[string]parameters{
		"Success creating clone with autosize": {
			configureMockOntapAPI: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeExists(ctx, "cloneVol1").Return(false, nil)
				mockAPI.EXPECT().VolumeInfo(ctx, "fakeSource").Return(&api.Volume{
					Aggregates: []string{"data"},
				}, nil)
				mockAPI.EXPECT().VolumeCloneCreate(ctx, "cloneVol1", "fakeSource", "fakeSourceSnapshot", false).
					Return(nil)
				mockAPI.EXPECT().VolumeWaitForStates(
					ctx, "cloneVol1", []string{"online"}, []string{"error"}, maxFlexvolCloneWait,
				).Return("online", nil)
				mockAPI.EXPECT().VolumeSetComment(ctx, "cloneVol1", "cloneVol1", "", gomock.Any()).Return(nil)
				mockAPI.EXPECT().VolumeCloneSplitStart(ctx, "cloneVol1").Return(nil)
				mockAPI.EXPECT().VolumeInfo(ctx, "cloneVol1").Return(&api.Volume{
					Name: "cloneVol1",
					Size: "1000",
					UUID: "clone-uuid",
				}, nil)
				mockAPI.EXPECT().VolumeSetAutosizePolicy(ctx, "cloneVol1", "clone-uuid", api.VolumeAutosizePolicy{
					Mode:                 api.VolumeAutosizeModeGrow,
					GrowThresholdPercent: threshold,
					MaximumSizeBytes:     1200,
				}).Return(nil)
				mockAPI.EXPECT().NVMeNamespaceGetByName(ctx, "/vol/cloneVol1/namespace0").Return(
					&api.NVMeNamespace{Name: "/vol/cloneVol1/namespace0", Size: "100"}, nil,
				)
			},
			configureDriver: func(driver *NVMeStorageDriver) {
				driver.Config.OntapAutosizePolicy = &drivers.OntapAutosizeConfig{
					Mode:                 api.VolumeAutosizeModeGrow,
					GrowThresholdPercent: &threshold,
					MaximumSize:          "20%",
				}
			},
			cloneVolConfig: storage.VolumeConfig{
				InternalName:                "cloneVol1",
				Size:                        "200000000",
				CloneSourceVolumeInternal:   "fakeSource",
				CloneSourceSnapshotInternal: "fakeSourceSnapshot",
			},
			pool:        pool,
			expectError: false,
			validateCloneVolumeConfig: func(t *testing.T, volConfig *storage.VolumeConfig) {
				assert.Equal(t, api.VolumeAutosizeModeGrow, volConfig.OntapAutosizeMode)
				assert.Equal(t, strconv.Itoa(threshold), volConfig.OntapAutosizeGrowThresholdPercent)
				assert.Equal(t, "20%", volConfig.OntapAutosizeMaximumSize)
			},
		},
		"Success creating clone": {
			configureMockOntapAPI: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeExists(ctx, gomock.Any()).AnyTimes().Return(false, nil)
				vol := &api.Volume{Aggregates: []string{"data"}}
				mockAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Return(vol, nil)
				ns := &api.NVMeNamespace{Name: "/vol/cloneVol1/namespace0", Size: "100"}
				mockAPI.EXPECT().NVMeNamespaceGetByName(ctx, gomock.Any()).AnyTimes().Return(ns, nil)
				mockAPI.EXPECT().VolumeCloneCreate(ctx, gomock.Any(), gomock.Any(), gomock.Any(), false).AnyTimes().Return(nil)
				mockAPI.EXPECT().VolumeWaitForStates(ctx, "cloneVol1", []string{"online"}, []string{"error"}, maxFlexvolCloneWait).AnyTimes().Return("online", nil)
				mockAPI.EXPECT().VolumeSetComment(ctx, gomock.Any(), gomock.Any(), "", gomock.Any()).AnyTimes().Return(nil)
				mockAPI.EXPECT().VolumeCloneSplitStart(ctx, gomock.Any()).AnyTimes().Return(nil)
			},
			cloneVolConfig: storage.VolumeConfig{
				InternalName:                "cloneVol1",
				Size:                        "200000000",
				CloneSourceVolumeInternal:   "fakeSource",
				CloneSourceSnapshotInternal: "fakeSourceSnapshot",
			},
			pool:        pool,
			expectError: false,
		},
		"Success creating clone without autosize clears inherited record": {
			configureMockOntapAPI: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeExists(ctx, gomock.Any()).AnyTimes().Return(false, nil)
				vol := &api.Volume{Aggregates: []string{"data"}}
				mockAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Return(vol, nil)
				ns := &api.NVMeNamespace{Name: "/vol/cloneVol1/namespace0", Size: "100"}
				mockAPI.EXPECT().NVMeNamespaceGetByName(ctx, gomock.Any()).AnyTimes().Return(ns, nil)
				mockAPI.EXPECT().VolumeCloneCreate(ctx, gomock.Any(), gomock.Any(), gomock.Any(), false).AnyTimes().Return(nil)
				mockAPI.EXPECT().VolumeWaitForStates(ctx, "cloneVol1", []string{"online"}, []string{"error"}, maxFlexvolCloneWait).AnyTimes().Return("online", nil)
				mockAPI.EXPECT().VolumeSetComment(ctx, gomock.Any(), gomock.Any(), "", gomock.Any()).AnyTimes().Return(nil)
				mockAPI.EXPECT().VolumeCloneSplitStart(ctx, gomock.Any()).AnyTimes().Return(nil)
			},
			cloneVolConfig: storage.VolumeConfig{
				InternalName:                      "cloneVol1",
				Size:                              "200000000",
				CloneSourceVolumeInternal:         "fakeSource",
				CloneSourceSnapshotInternal:       "fakeSourceSnapshot",
				OntapAutosizeMode:                 api.VolumeAutosizeModeGrow,
				OntapAutosizeGrowThresholdPercent: "80",
				OntapAutosizeMaximumSize:          "500Gi",
			},
			pool:        pool,
			expectError: false,
			validateCloneVolumeConfig: func(t *testing.T, volConfig *storage.VolumeConfig) {
				assert.Empty(t, volConfig.OntapAutosizeMode)
				assert.Empty(t, volConfig.OntapAutosizeGrowThresholdPercent)
				assert.Empty(t, volConfig.OntapAutosizeMaximumSize)
			},
		},
		"Success creating clone with snapshot": {
			configureMockOntapAPI: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeExists(ctx, gomock.Any()).AnyTimes().Return(false, nil)
				vol := &api.Volume{Aggregates: []string{"data"}}
				mockAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Return(vol, nil)
				ns := &api.NVMeNamespace{Name: "/vol/cloneVol1/namespace0", Size: "100"}
				mockAPI.EXPECT().NVMeNamespaceGetByName(ctx, gomock.Any()).AnyTimes().Return(ns, nil)
				mockAPI.EXPECT().VolumeCloneCreate(ctx, gomock.Any(), gomock.Any(), gomock.Any(), false).AnyTimes().Return(nil)
				mockAPI.EXPECT().VolumeWaitForStates(ctx, "cloneVol1", []string{"online"}, []string{"error"}, maxFlexvolCloneWait).AnyTimes().Return("online", nil)
				mockAPI.EXPECT().VolumeSetComment(ctx, gomock.Any(), gomock.Any(), "", gomock.Any()).AnyTimes().Return(nil)
				mockAPI.EXPECT().VolumeCloneSplitStart(ctx, gomock.Any()).AnyTimes().Return(nil)
				mockAPI.EXPECT().VolumeSnapshotCreate(ctx, gomock.Any(), gomock.Any())
			},
			cloneVolConfig: storage.VolumeConfig{
				InternalName:                "cloneVol1",
				Size:                        "200000000",
				CloneSourceVolumeInternal:   "fakeSource",
				CloneSourceSnapshotInternal: "",
			},
			pool:        pool,
			expectError: false,
			validateCloneVolumeConfig: func(t *testing.T, volConfig *storage.VolumeConfig) {
				assert.Empty(t, volConfig.CloneSourceSnapshot)
				assert.NotEmpty(t, volConfig.CloneSourceSnapshotInternal)
			},
		},
		"Unable to check the volume": {
			configureMockOntapAPI: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeExists(ctx, gomock.Any()).AnyTimes().Return(false, nil)
				ns := &api.NVMeNamespace{Name: "/vol/cloneVol1/namespace0", Size: "100"}
				mockAPI.EXPECT().NVMeNamespaceGetByName(ctx, gomock.Any()).AnyTimes().Return(ns, nil)
				mockAPI.EXPECT().VolumeCloneCreate(ctx, gomock.Any(), gomock.Any(), gomock.Any(), false).AnyTimes().Return(nil)
				mockAPI.EXPECT().VolumeWaitForStates(ctx, "cloneVol1", []string{"online"}, []string{"error"}, maxFlexvolCloneWait).AnyTimes().Return("online", nil)
				mockAPI.EXPECT().VolumeSetComment(ctx, gomock.Any(), gomock.Any(), "", gomock.Any()).AnyTimes().Return(nil)
				mockAPI.EXPECT().VolumeCloneSplitStart(ctx, gomock.Any()).AnyTimes().Return(nil)
				mockAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Return(nil, errors.New("unable to get volume Info"))
			},
			cloneVolConfig: storage.VolumeConfig{
				InternalName:                "cloneVol1",
				Size:                        "200000000",
				CloneSourceVolumeInternal:   "fakeSource",
				CloneSourceSnapshotInternal: "fakeSourceSnapshot",
			},
			pool:        pool,
			expectError: true,
		},
		"Flexvol not found": {
			configureMockOntapAPI: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeExists(ctx, gomock.Any()).AnyTimes().Return(false, nil)
				ns := &api.NVMeNamespace{Name: "/vol/cloneVol1/namespace0", Size: "100"}
				mockAPI.EXPECT().NVMeNamespaceGetByName(ctx, gomock.Any()).AnyTimes().Return(ns, nil)
				mockAPI.EXPECT().VolumeCloneCreate(ctx, gomock.Any(), gomock.Any(), gomock.Any(), false).AnyTimes().Return(nil)
				mockAPI.EXPECT().VolumeWaitForStates(ctx, "cloneVol1", []string{"online"}, []string{"error"}, maxFlexvolCloneWait).AnyTimes().Return("online", nil)
				mockAPI.EXPECT().VolumeSetComment(ctx, gomock.Any(), gomock.Any(), "", gomock.Any()).AnyTimes().Return(nil)
				mockAPI.EXPECT().VolumeCloneSplitStart(ctx, gomock.Any()).AnyTimes().Return(nil)
				mockAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Return(nil, nil)
			},
			cloneVolConfig: storage.VolumeConfig{
				InternalName:                "cloneVol1",
				Size:                        "200000000",
				CloneSourceVolumeInternal:   "fakeSource",
				CloneSourceSnapshotInternal: "fakeSourceSnapshot",
			},
			pool:        pool,
			expectError: true,
		},
		"Success setting comment": {
			configureMockOntapAPI: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeExists(ctx, gomock.Any()).AnyTimes().Return(false, nil)
				ns := &api.NVMeNamespace{Name: "/vol/cloneVol1/namespace0", Size: "100"}
				mockAPI.EXPECT().NVMeNamespaceGetByName(ctx, gomock.Any()).AnyTimes().Return(ns, nil)
				mockAPI.EXPECT().VolumeCloneCreate(ctx, gomock.Any(), gomock.Any(), gomock.Any(), false).AnyTimes().Return(nil)
				mockAPI.EXPECT().VolumeWaitForStates(ctx, "cloneVol1", []string{"online"}, []string{"error"}, maxFlexvolCloneWait).AnyTimes().Return("online", nil)
				mockAPI.EXPECT().VolumeSetComment(ctx, gomock.Any(), gomock.Any(), "", gomock.Any()).AnyTimes().Return(nil)
				mockAPI.EXPECT().VolumeCloneSplitStart(ctx, gomock.Any()).AnyTimes().Return(nil)
				vol := &api.Volume{Aggregates: []string{"data"}, Comment: "fakeComment"}
				mockAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Return(vol, nil)
			},
			cloneVolConfig: storage.VolumeConfig{
				InternalName:                "cloneVol1",
				Size:                        "200000000",
				CloneSourceVolumeInternal:   "fakeSource",
				CloneSourceSnapshotInternal: "fakeSourceSnapshot",
			},
			pool:        pool,
			expectError: false,
		},
		"Storage pool name not set": {
			configureMockOntapAPI: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeExists(ctx, gomock.Any()).AnyTimes().Return(false, nil)
				ns := &api.NVMeNamespace{Name: "/vol/cloneVol1/namespace0", Size: "100"}
				mockAPI.EXPECT().NVMeNamespaceGetByName(ctx, gomock.Any()).AnyTimes().Return(ns, nil)
				mockAPI.EXPECT().VolumeCloneCreate(ctx, gomock.Any(), gomock.Any(), gomock.Any(), false).AnyTimes().Return(nil)
				mockAPI.EXPECT().VolumeWaitForStates(ctx, "cloneVol1", []string{"online"}, []string{"error"}, maxFlexvolCloneWait).AnyTimes().Return("online", nil)
				mockAPI.EXPECT().VolumeSetComment(ctx, gomock.Any(), gomock.Any(), "", gomock.Any()).AnyTimes().Return(nil)
				mockAPI.EXPECT().VolumeCloneSplitStart(ctx, gomock.Any()).AnyTimes().Return(nil)
			},
			cloneVolConfig: storage.VolumeConfig{
				InternalName:                "cloneVol1",
				Size:                        "200000000",
				CloneSourceVolumeInternal:   "fakeSource",
				CloneSourceSnapshotInternal: "fakeSourceSnapshot",
			},
			pool:        poolWithBadName,
			expectError: true,
		},
		"Success using Name Template": {
			configureMockOntapAPI: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeExists(ctx, gomock.Any()).AnyTimes().Return(false, nil)
				ns := &api.NVMeNamespace{Name: "/vol/cloneVol1/namespace0", Size: "100"}
				mockAPI.EXPECT().NVMeNamespaceGetByName(ctx, gomock.Any()).AnyTimes().Return(ns, nil)
				mockAPI.EXPECT().VolumeCloneCreate(ctx, gomock.Any(), gomock.Any(), gomock.Any(), false).AnyTimes().Return(nil)
				mockAPI.EXPECT().VolumeWaitForStates(ctx, "cloneVol1", []string{"online"}, []string{"error"}, maxFlexvolCloneWait).AnyTimes().Return("online", nil)
				mockAPI.EXPECT().VolumeSetComment(ctx, gomock.Any(), gomock.Any(), "", gomock.Any()).AnyTimes().Return(nil)
				mockAPI.EXPECT().VolumeCloneSplitStart(ctx, gomock.Any()).AnyTimes().Return(nil)
				vol := &api.Volume{Aggregates: []string{"data"}, Comment: "fakeComment"}
				mockAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Return(vol, nil)
			},
			configureDriver: func(driver *NVMeStorageDriver) {
				driver.physicalPools = map[string]storage.Pool{"pool1": poolWithNameTemplate}
				driver.Config.SplitOnClone = "false"
			},
			cloneVolConfig: storage.VolumeConfig{
				InternalName:                "cloneVol1",
				Size:                        "200000000",
				CloneSourceVolumeInternal:   "fakeSource",
				CloneSourceSnapshotInternal: "fakeSourceSnapshot",
			},
			pool:        poolWithNameTemplate,
			expectError: false,
		},
		"Storage pool attribute label too long": {
			configureMockOntapAPI: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeExists(ctx, gomock.Any()).AnyTimes().Return(false, nil)
				ns := &api.NVMeNamespace{Name: "/vol/cloneVol1/namespace0", Size: "100"}
				mockAPI.EXPECT().NVMeNamespaceGetByName(ctx, gomock.Any()).AnyTimes().Return(ns, nil)
				mockAPI.EXPECT().VolumeCloneCreate(ctx, gomock.Any(), gomock.Any(), gomock.Any(), false).AnyTimes().Return(nil)
				mockAPI.EXPECT().VolumeWaitForStates(ctx, "cloneVol1", []string{"online"}, []string{"error"}, maxFlexvolCloneWait).AnyTimes().Return("online", nil)
				mockAPI.EXPECT().VolumeSetComment(ctx, gomock.Any(), gomock.Any(), "", gomock.Any()).AnyTimes().Return(nil)
				mockAPI.EXPECT().VolumeCloneSplitStart(ctx, gomock.Any()).AnyTimes().Return(nil)
				vol := &api.Volume{Aggregates: []string{"data"}, Comment: "fakeComment"}
				mockAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Return(vol, nil)
			},
			configureDriver: func(driver *NVMeStorageDriver) {
				driver.physicalPools = map[string]storage.Pool{"pool1": poolWithLongLabelVal}
				driver.Config.SplitOnClone = "false"
			},
			cloneVolConfig: storage.VolumeConfig{
				InternalName:                "cloneVol1",
				Size:                        "200000000",
				CloneSourceVolumeInternal:   "fakeSource",
				CloneSourceSnapshotInternal: "fakeSourceSnapshot",
			},
			pool:        poolWithLongLabelVal,
			expectError: true,
		},
		"GetLabelsJSON attribute label too long": {
			configureMockOntapAPI: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().VolumeExists(ctx, gomock.Any()).AnyTimes().Return(false, nil)
				ns := &api.NVMeNamespace{Name: "/vol/cloneVol1/namespace0", Size: "100"}
				mockAPI.EXPECT().NVMeNamespaceGetByName(ctx, gomock.Any()).AnyTimes().Return(ns, nil)
				mockAPI.EXPECT().VolumeCloneCreate(ctx, gomock.Any(), gomock.Any(), gomock.Any(), false).AnyTimes().Return(nil)
				mockAPI.EXPECT().VolumeWaitForStates(ctx, "cloneVol1", []string{"online"}, []string{"error"}, maxFlexvolCloneWait).AnyTimes().Return("online", nil)
				mockAPI.EXPECT().VolumeSetComment(ctx, gomock.Any(), gomock.Any(), "", gomock.Any()).AnyTimes().Return(nil)
				mockAPI.EXPECT().VolumeCloneSplitStart(ctx, gomock.Any()).AnyTimes().Return(nil)
				vol := &api.Volume{Aggregates: []string{"data"}, Comment: "fakeComment"}
				mockAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Return(vol, nil)
			},
			configureDriver: func(driver *NVMeStorageDriver) {
				driver.physicalPools = nil
				driver.Config.Labels = map[string]string{
					"cloud":      "anf",
					longLabelVal: "dev-test-cluster-1",
				}
				driver.Config.SplitOnClone = "false"
			},
			cloneVolConfig: storage.VolumeConfig{
				InternalName:                "cloneVol1",
				Size:                        "200000000",
				CloneSourceVolumeInternal:   "fakeSource",
				CloneSourceSnapshotInternal: "fakeSourceSnapshot",
			},
			pool:        poolWithLongLabelVal,
			expectError: true,
		},
	}

	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			d, mockAPI := newNVMeDriverAndMockApi(t)
			d.Config.Labels = params.pool.GetLabels(ctx, "")

			if params.configureDriver != nil {
				params.configureDriver(d)
			}

			if params.configureMockOntapAPI != nil {
				params.configureMockOntapAPI(mockAPI)
			}

			_, volConfig, _ := getNVMeCreateArgs(d)
			volConfig.InternalID = "/vol/cloneVol1/namespace0"

			err := d.CreateClone(ctx, volConfig, &params.cloneVolConfig, params.pool)

			if params.expectError {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}

			if params.validateCloneVolumeConfig != nil {
				params.validateCloneVolumeConfig(t, &params.cloneVolConfig)
			}
		})
	}
}

func TestNVMeCreateClone_VolumeExists(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	pool1, sourceVolConfig, _ := getNVMeCreateArgs(d)
	d.Config.SplitOnClone = "false"

	sourceNamespaceUUID := uuid.New().String()
	sourceVolConfig.InternalID = fmt.Sprintf("/vol/%s/namespace0", sourceVolConfig.InternalName)
	sourceVolConfig.AccessInfo.NVMeNamespaceUUID = sourceNamespaceUUID

	// Core copies the source's access info into the clone before CreateClone runs, so the clone
	// starts out pointing at the source's namespace.
	cloneVolConfig := &storage.VolumeConfig{
		InternalName:              "cloneVol1",
		Size:                      "200000000",
		CloneSourceVolumeInternal: sourceVolConfig.InternalName,
	}
	cloneVolConfig.AccessInfo.NVMeNamespaceUUID = sourceNamespaceUUID

	cloneNsPath := fmt.Sprintf("/vol/%s/namespace0", cloneVolConfig.InternalName)
	cloneNamespaceUUID := uuid.New().String()

	threshold := 80
	d.Config.OntapAutosizePolicy = &drivers.OntapAutosizeConfig{
		Mode:                 api.VolumeAutosizeModeGrow,
		GrowThresholdPercent: &threshold,
		MaximumSize:          "50%",
	}
	// Autosize record copied from the source volume.
	cloneVolConfig.OntapAutosizeMode = api.VolumeAutosizeModeOff
	cloneVolConfig.OntapAutosizeMaximumSize = "500Gi"

	mAPI.EXPECT().VolumeInfo(ctx, sourceVolConfig.InternalName).Return(
		&api.Volume{Aggregates: []string{"data"}}, nil)
	// A previous attempt timed out after ONTAP had already built the flexvol, so cloneFlexvol
	// reports it exists. VolumeCloneCreate is intentionally not mocked: reaching it would fail.
	mAPI.EXPECT().VolumeExists(ctx, cloneVolConfig.InternalName).Return(true, nil)
	mAPI.EXPECT().NVMeNamespaceGetByName(ctx, cloneNsPath).Return(
		&api.NVMeNamespace{Name: cloneNsPath, UUID: cloneNamespaceUUID}, nil)

	err := d.CreateClone(ctx, sourceVolConfig, cloneVolConfig, pool1)

	assert.True(t, drivers.IsVolumeExistsError(err),
		"CreateClone must return VolumeExistsError so Backend.CloneVolume keeps treating the clone as "+
			"pre-existing and does not destroy a volume it did not create")
	assert.Equal(t, cloneNamespaceUUID, cloneVolConfig.AccessInfo.NVMeNamespaceUUID,
		"clone must be given its own namespace UUID when the flexvol already exists")
	assert.NotEqual(t, sourceNamespaceUUID, cloneVolConfig.AccessInfo.NVMeNamespaceUUID,
		"keeping the source's namespace UUID makes Publish map the source's namespace into the "+
			"target node's subsystem, which ONTAP rejects with 72089790")
	assert.Equal(t, cloneNsPath, cloneVolConfig.InternalID,
		"InternalID must be the clone's own namespace path")
	assert.Equal(t, api.VolumeAutosizeModeGrow, cloneVolConfig.OntapAutosizeMode)
	assert.Equal(t, strconv.Itoa(threshold), cloneVolConfig.OntapAutosizeGrowThresholdPercent)
	assert.Equal(t, "50%", cloneVolConfig.OntapAutosizeMaximumSize)
}

func TestImport(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	_, volConfig, _ := getNVMeCreateArgs(d)
	originalName := "fakeOriginalName"
	vol := &api.Volume{Aggregates: []string{"data"}}
	ns := &api.NVMeNamespace{Name: "/vol/cloneVol1/namespace0", Size: "100", UUID: "fakeUUID"}

	// Test1: Error - Error getting volume info
	mAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Return(nil, errors.New("Error getting volume info"))

	err := d.Import(ctx, volConfig, originalName)

	assert.Error(t, err)

	// Test2: Error - Failed to get the volume info
	mAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Return(nil, nil)

	err = d.Import(ctx, volConfig, originalName)

	assert.Error(t, err)

	// Test3: Error - volume is not read-write
	mAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Return(vol, nil)
	vol.AccessType = "dp"

	err = d.Import(ctx, volConfig, originalName)

	assert.Error(t, err)

	// Test4: Error - Error getting namespace
	mAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Return(vol, nil)
	expectNVMeNamespaceGetByNameWildcard(mAPI, ctx, originalName).Return(nil,
		errors.New("error getting namespace info"))
	vol.AccessType = "rw"

	err = d.Import(ctx, volConfig, originalName)

	assert.Error(t, err)

	// Test5: Error - Failed to get namespace
	mAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Return(vol, nil)
	expectNVMeNamespaceGetByNameWildcard(mAPI, ctx, originalName).Return(nil, nil)

	err = d.Import(ctx, volConfig, originalName)

	assert.Error(t, err)

	// Test6: Error - Namespace not online
	mAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Return(vol, nil)
	expectNVMeNamespaceGetByNameWildcard(mAPI, ctx, originalName).Return(ns, nil)
	ns.State = "offline"

	err = d.Import(ctx, volConfig, originalName)

	assert.Error(t, err)

	// Test7: Error - Namespace mapped to subsystem
	mAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Return(vol, nil)
	expectNVMeNamespaceGetByNameWildcard(mAPI, ctx, originalName).Return(ns, nil)
	mAPI.EXPECT().NVMeGetSubsystemsForNamespace(ctx, ns.UUID).Return([]api.NVMeSubsystem{{Name: "mappedSubsystem", UUID: "mappedSubsystemUUID"}}, nil)
	ns.State = "online"

	err = d.Import(ctx, volConfig, originalName)

	assert.Error(t, err)

	// Test8: Error - Checking if namespace is mapped returns error
	mAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Return(vol, nil)
	expectNVMeNamespaceGetByNameWildcard(mAPI, ctx, originalName).Return(ns, nil)
	mAPI.EXPECT().NVMeGetSubsystemsForNamespace(ctx, ns.UUID).Return(nil, errors.New("error while checking namespace mapped"))

	err = d.Import(ctx, volConfig, originalName)

	assert.Error(t, err)

	// Test9: Error - while renaming the volume
	volConfig.ImportNotManaged = false
	mAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Return(vol, nil)
	expectNVMeNamespaceGetByNameWildcard(mAPI, ctx, originalName).Return(ns, nil)
	mAPI.EXPECT().NVMeGetSubsystemsForNamespace(ctx, ns.UUID).Return([]api.NVMeSubsystem{}, nil)
	mAPI.EXPECT().VolumeRename(ctx, originalName,
		volConfig.InternalName).Return(errors.New("error renaming volume"))

	err = d.Import(ctx, volConfig, originalName)

	assert.Error(t, err)

	// Test10: Success
	threshold := 80
	d.Config.OntapAutosizePolicy = &drivers.OntapAutosizeConfig{
		Mode:                 api.VolumeAutosizeModeGrow,
		GrowThresholdPercent: &threshold,
		MaximumSize:          "20%",
	}
	vol.Comment = "fakeComment"
	vol.Size = "1000"
	vol.UUID = "import-uuid"
	mAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Return(vol, nil)
	expectNVMeNamespaceGetByNameWildcard(mAPI, ctx, originalName).Return(ns, nil)
	mAPI.EXPECT().NVMeGetSubsystemsForNamespace(ctx, ns.UUID).Return([]api.NVMeSubsystem{}, nil)
	mAPI.EXPECT().VolumeRename(ctx, originalName, volConfig.InternalName).Return(nil)
	mAPI.EXPECT().VolumeSetAutosizePolicy(ctx, volConfig.InternalName, "import-uuid", api.VolumeAutosizePolicy{
		Mode:                 api.VolumeAutosizeModeGrow,
		GrowThresholdPercent: threshold,
		MaximumSizeBytes:     1200,
	}).Return(nil)

	err = d.Import(ctx, volConfig, originalName)

	assert.NoError(t, err)
	assert.Equal(t, "import-uuid", volConfig.BackendVolumeID)
	assert.Equal(t, api.VolumeAutosizeModeGrow, volConfig.OntapAutosizeMode)
}

func TestImport_AutosizeResolveFailSkipsRename(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	_, volConfig, _ := getNVMeCreateArgs(d)
	volConfig.ImportNotManaged = false
	originalName := "fakeOriginalName"
	threshold := 80
	d.Config.OntapAutosizePolicy = &drivers.OntapAutosizeConfig{
		Mode:                 api.VolumeAutosizeModeGrow,
		GrowThresholdPercent: &threshold,
		MaximumSize:          "500",
	}
	vol := &api.Volume{Aggregates: []string{"data"}, AccessType: "rw", Size: "1000", UUID: "import-uuid"}
	ns := &api.NVMeNamespace{Name: "/vol/cloneVol1/namespace0", Size: "100", UUID: "fakeUUID", State: "online"}
	mAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Return(vol, nil)
	expectNVMeNamespaceGetByNameWildcard(mAPI, ctx, originalName).Return(ns, nil)
	mAPI.EXPECT().NVMeGetSubsystemsForNamespace(ctx, ns.UUID).Return([]api.NVMeSubsystem{}, nil)

	err := d.Import(ctx, volConfig, originalName)

	assert.ErrorContains(t, err, "below required FlexVol size")
}

func TestNVMeImport_AutosizeUnparsableFlexvolSize(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	_, volConfig, _ := getNVMeCreateArgs(d)
	volConfig.ImportNotManaged = false
	originalName := "fakeOriginalName"
	threshold := 80
	d.Config.OntapAutosizePolicy = &drivers.OntapAutosizeConfig{
		Mode:                 api.VolumeAutosizeModeGrow,
		GrowThresholdPercent: &threshold,
		MaximumSize:          "20%",
	}
	vol := &api.Volume{Aggregates: []string{"data"}, AccessType: "rw", Size: "abc", UUID: "import-uuid"}
	ns := &api.NVMeNamespace{Name: "/vol/cloneVol1/namespace0", Size: "100", UUID: "fakeUUID", State: "online"}
	mAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Return(vol, nil)
	expectNVMeNamespaceGetByNameWildcard(mAPI, ctx, originalName).Return(ns, nil)
	mAPI.EXPECT().NVMeGetSubsystemsForNamespace(ctx, ns.UUID).Return([]api.NVMeSubsystem{}, nil)
	mAPI.EXPECT().VolumeRename(gomock.Any(), gomock.Any(), gomock.Any()).Times(0)

	err := d.Import(ctx, volConfig, originalName)

	assert.ErrorContains(t, err, "parse imported volume fakeOriginalName size")
}

func TestNVMeImport_AutosizeApplyFailure(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	_, volConfig, _ := getNVMeCreateArgs(d)
	volConfig.ImportNotManaged = false
	originalName := "fakeOriginalName"
	threshold := 80
	d.Config.OntapAutosizePolicy = &drivers.OntapAutosizeConfig{
		Mode:                 api.VolumeAutosizeModeGrow,
		GrowThresholdPercent: &threshold,
		MaximumSize:          "20%",
	}
	vol := &api.Volume{Aggregates: []string{"data"}, AccessType: "rw", Size: "1000", UUID: "import-uuid"}
	ns := &api.NVMeNamespace{Name: "/vol/cloneVol1/namespace0", Size: "100", UUID: "fakeUUID", State: "online"}
	mAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Return(vol, nil)
	expectNVMeNamespaceGetByNameWildcard(mAPI, ctx, originalName).Return(ns, nil)
	mAPI.EXPECT().NVMeGetSubsystemsForNamespace(ctx, ns.UUID).Return([]api.NVMeSubsystem{}, nil)
	// Import does not undo this rename when the autosize apply below fails, so a retry cannot find the volume.
	// When Import rolls back, expect the VolumeRename back to originalName here.
	mAPI.EXPECT().VolumeRename(ctx, originalName, volConfig.InternalName).Return(nil)
	mAPI.EXPECT().VolumeSetAutosizePolicy(ctx, volConfig.InternalName, "import-uuid", api.VolumeAutosizePolicy{
		Mode:                 api.VolumeAutosizeModeGrow,
		GrowThresholdPercent: threshold,
		MaximumSizeBytes:     1200,
	}).Return(errors.New("autosize modify failed"))
	mAPI.EXPECT().VolumeSetComment(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Times(0)

	err := d.Import(ctx, volConfig, originalName)

	assert.EqualError(t, err, "apply ONTAP autosize to volume vol1: autosize modify failed")
	assert.Empty(t, volConfig.BackendVolumeID)
	assert.Empty(t, volConfig.OntapAutosizeMode)
}

func TestImport_NoRename(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	_, volConfig, _ := getNVMeCreateArgs(d)
	originalName := "fakeOriginalName"
	volConfig.ImportNotManaged = false
	volConfig.ImportNoRename = true       // Enable --no-rename flag
	volConfig.InternalName = originalName // With --no-rename, InternalName should be the original name

	vol := &api.Volume{
		Aggregates: []string{"data"},
		AccessType: "rw",
		Comment:    "fakeComment",
	}
	ns := &api.NVMeNamespace{
		Name:  "/vol/cloneVol1/namespace0",
		Size:  "100",
		UUID:  "fakeUUID",
		State: "online",
	}

	// Test successful import with --no-rename (VolumeRename should NOT be called)
	mAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Return(vol, nil)
	expectNVMeNamespaceGetByNameWildcard(mAPI, ctx, originalName).Return(ns, nil)
	mAPI.EXPECT().NVMeGetSubsystemsForNamespace(ctx, ns.UUID).Return([]api.NVMeSubsystem{}, nil)
	// With --no-rename, VolumeRename should NOT be called
	// Only label updates should happen (VolumeSetComment is called in the label update logic)

	err := d.Import(ctx, volConfig, originalName)

	assert.NoError(t, err, "Error in Volume import with --no-rename, expected no error")
	assert.Equal(t, originalName, volConfig.InternalName, "Expected volume internal name to remain as original name with --no-rename")
}

func TestImport_LUKSNamespace(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	threshold := 80
	d.Config.OntapAutosizePolicy = &drivers.OntapAutosizeConfig{
		Mode:                 api.VolumeAutosizeModeGrow,
		GrowThresholdPercent: &threshold,
		MaximumSize:          "20%",
	}
	_, volConfig, _ := getNVMeCreateArgs(d)
	originalName := "fakeOriginalName"
	vol := &api.Volume{Aggregates: []string{"data"}}
	ns := &api.NVMeNamespace{
		Name: "/vol/cloneVol1/namespace0",
		Size: "20GB",
		UUID: "fakeUUID",
	}
	ns.State = "online"

	vol.Comment = "fakeComment"
	volConfig.LUKSEncryption = "true"
	volConfig.ImportNotManaged = true
	volConfig.Size = "20GB"
	mAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Return(vol, nil)
	expectNVMeNamespaceGetByNameWildcard(mAPI, ctx, originalName).Return(ns, nil)
	mAPI.EXPECT().NVMeGetSubsystemsForNamespace(ctx, ns.UUID).Return([]api.NVMeSubsystem{}, nil)

	beforeLUKSOverheadBytesStr, err := capacity.ToBytes(volConfig.Size)
	if err != nil {
		t.Fatalf("failed to convert volume size")
	}
	beforeLUKSOverhead, err := strconv.ParseUint(beforeLUKSOverheadBytesStr, 10, 64)
	if err != nil {
		t.Fatalf("failed to convert volume size")
	}

	err = d.Import(ctx, volConfig, originalName)

	afterLUKSOverheadBytesStr, err := capacity.ToBytes(volConfig.Size)
	if err != nil {
		t.Fatalf("failed to convert volume size")
	}
	afterLUKSOverhead, err := strconv.ParseUint(afterLUKSOverheadBytesStr, 10, 64)
	if err != nil {
		t.Fatalf("failed to convert volume size")
	}

	assert.NoError(t, err)
	assert.Less(t, afterLUKSOverhead, beforeLUKSOverhead)
	assert.Equal(t, beforeLUKSOverhead, incrementWithLUKSMetadataIfLUKSEnabled(ctx, afterLUKSOverhead, "true"))
	assert.Empty(t, volConfig.OntapAutosizeMode)
}

func TestImport_NameTemplate(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	_, volConfig, _ := getNVMeCreateArgs(d)
	originalName := "fakeOriginalName"
	vol := &api.Volume{Aggregates: []string{"data"}, UUID: "import-uuid"}
	ns := &api.NVMeNamespace{Name: "/vol/cloneVol1/namespace0", Size: "100", UUID: "fakeUUID"}
	ns.State = "online"

	pool := storage.NewStoragePool(nil, "fakepool")
	pool.InternalAttributes()[FileSystemType] = filesystem.Ext4
	pool.InternalAttributes()[SplitOnClone] = "true"
	pool.InternalAttributes()[NameTemplate] = "{{.config.StorageDriverName}}_{{.labels.Cluster}}_{{.volume.Namespace}}_{{.volume." + "RequestName}}"

	d.physicalPools = map[string]storage.Pool{"pool1": pool}
	d.Config.SplitOnClone = "false"

	vol.Comment = "{\"provisioning\": {\"storageDriverName\": \"ontap-san\", \"backendName\": \"customBackendName\"}}"
	mAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Return(vol, nil)
	expectNVMeNamespaceGetByNameWildcard(mAPI, ctx, originalName).Return(ns, nil)
	mAPI.EXPECT().NVMeGetSubsystemsForNamespace(ctx, ns.UUID).Return([]api.NVMeSubsystem{}, nil)
	mAPI.EXPECT().VolumeRename(ctx, originalName, volConfig.InternalName).Return(nil)
	mAPI.EXPECT().VolumeSetComment(ctx, volConfig.InternalName, originalName, "import-uuid", gomock.Any()).Return(nil)

	err := d.Import(ctx, volConfig, originalName)

	assert.NoError(t, err)
}

func TestImport_LongLabelError(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	_, volConfig, _ := getNVMeCreateArgs(d)
	originalName := "fakeOriginalName"
	vol := &api.Volume{Aggregates: []string{"data"}}
	ns := &api.NVMeNamespace{Name: "/vol/cloneVol1/namespace0", Size: "100", UUID: "fakeUUID"}
	ns.State = "online"

	longLabelVal := "thisIsATestLabelWhoseLengthShouldExceed1023Characters_AddingSomeRandomCharacters_" +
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
	labelMap := map[string]string{"key": longLabelVal}

	pool := storage.NewStoragePool(nil, "fakepool")
	pool.InternalAttributes()[FileSystemType] = filesystem.Ext4
	pool.InternalAttributes()[SplitOnClone] = "true"
	pool.InternalAttributes()[NameTemplate] = "{{.config.StorageDriverName}}_{{.labels.Cluster}}_{{.volume.Namespace}}_{{.volume." + "RequestName}}"

	pool.Attributes()[sa.Labels] = sa.NewLabelOffer(labelMap)

	d.physicalPools = map[string]storage.Pool{"pool1": pool}
	d.Config.SplitOnClone = "false"
	d.Config.Labels = pool.GetLabels(ctx, "")

	vol.Comment = "{\"provisioning\": {\"storageDriverName\": \"ontap-san\", \"backendName\": \"customBackendName\"}}"
	mAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Return(vol, nil)
	expectNVMeNamespaceGetByNameWildcard(mAPI, ctx, originalName).Return(ns, nil)
	mAPI.EXPECT().NVMeGetSubsystemsForNamespace(ctx, ns.UUID).Return([]api.NVMeSubsystem{}, nil)
	mAPI.EXPECT().VolumeRename(ctx, originalName, volConfig.InternalName).Return(nil)

	err := d.Import(ctx, volConfig, originalName)

	assert.Error(t, err)
}

func TestExtractNamespaceName(t *testing.T) {
	var nsStr, nsNameGot, nsNameExpected string
	// Test 1 : Empty String
	nsStr = ""
	nsNameExpected = "namespace0"

	nsNameGot = extractNamespaceName(nsStr)

	assert.Equal(t, nsNameExpected, nsNameGot)

	// Test 2 : Success - Namespace Name in proper format
	nsStr = "/vol/fakeFlexVolName/fakeNamespaceName"
	nsNameExpected = "fakeNamespaceName"

	nsNameGot = extractNamespaceName(nsStr)

	assert.Equal(t, nsNameExpected, nsNameGot)

	// Test 3 : Namespace Name has more length
	nsStr = "/vol/fakeFlexVolName/hasMoreLength/fakeNamespaceName"
	nsNameExpected = "MalformedNamespace"

	nsNameGot = extractNamespaceName(nsStr)

	assert.Equal(t, nsNameExpected, nsNameGot)

	// Test 4 : Namespace Name doesn't match the format
	nsStr = "/vol/fakeFlexVolName"
	nsNameExpected = "MalformedNamespace"

	nsNameGot = extractNamespaceName(nsStr)

	assert.Equal(t, nsNameExpected, nsNameGot)
}

func TestCreateNamespacePath(t *testing.T) {
	nsNameExpected := "/vol/fakeFlexVolName/fakeNamespaceName"
	flexVolName := "fakeFlexVolName"
	nsName := "fakeNamespaceName"

	nsNameGot := createNamespacePath(flexVolName, nsName)

	assert.Equal(t, nsNameExpected, nsNameGot)
}

func TestNVMeStorageDriverDataLIFs(t *testing.T) {
	d := &NVMeStorageDriver{}
	assert.Nil(t, d.DataLIFs())

	d.ips = []string{}
	got := d.DataLIFs()
	assert.NotNil(t, got)
	assert.Empty(t, got)

	d.ips = []string{"192.0.2.10", "192.0.2.11"}
	assert.Equal(t, []string{"192.0.2.10", "192.0.2.11"}, d.DataLIFs())
}

func TestGetBackendState(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)

	mAPI.EXPECT().GetSVMState(gomock.Any()).Return("", errors.New("returning test error"))

	reason, changeMap := d.GetBackendState(ctx)

	assert.Equal(t, reason, StateReasonSVMUnreachable, "should be 'SVM is not reachable'")
	assert.NotNil(t, changeMap, "should not be nil")
}

func TestGetBackendState_DataLIFRefresh(t *testing.T) {
	tests := []struct {
		name         string
		enabled      bool
		published    bool
		seed         []string
		observed     []string
		expectChange bool
		expectLIFs   []string
	}{
		{
			name:         "enabled_false",
			enabled:      false,
			seed:         []string{"1.1.1.1"},
			observed:     []string{"1.2.3.4"},
			expectChange: false,
			expectLIFs:   []string{"1.1.1.1"},
		},
		{
			name:         "enabled_true_change",
			enabled:      true,
			published:    true,
			seed:         []string{"1.1.1.1"},
			observed:     []string{"1.2.3.4"},
			expectChange: true,
			expectLIFs:   []string{"1.2.3.4"},
		},
		{
			name:         "enabled_true_unchanged",
			enabled:      true,
			published:    true,
			seed:         []string{"1.1.1.1"},
			observed:     []string{"1.1.1.1"},
			expectChange: false,
			expectLIFs:   []string{"1.1.1.1"},
		},
		{
			name:         "enabled_true_first_poll_unchanged",
			enabled:      true,
			seed:         []string{"1.1.1.1"},
			observed:     []string{"1.1.1.1"},
			expectChange: true,
			expectLIFs:   []string{"1.1.1.1"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			original := tridentconfig.EnableDataLIFRefresh
			tridentconfig.EnableDataLIFRefresh = tt.enabled
			defer func() { tridentconfig.EnableDataLIFRefresh = original }()

			driver, mockAPI := newNVMeDriverAndMockApi(t)
			driver.ips = tt.seed
			driver.dataLIFsPublished = tt.published

			mockAPI.EXPECT().GetSVMState(gomock.Any()).Return("running", nil).Times(1)
			mockAPI.EXPECT().IsSANOptimized().Return(false).AnyTimes()
			mockAPI.EXPECT().GetSVMAggregateNames(ctx).Return([]string{"data", "pool1"}, nil).Times(1)
			mockAPI.EXPECT().NetInterfaceGetDataLIFs(ctx, gomock.Any()).Return(upDataLIFs(tt.observed...), nil).Times(1)
			mockAPI.EXPECT().APIVersion(ctx, true).Return("9.14.1", nil).Times(1)
			mockAPI.EXPECT().APIVersion(ctx, false).Return("9.14.1", nil).Times(1)

			reason, changeMap := driver.GetBackendState(ctx)

			assert.Empty(t, reason)
			assert.Equal(t, tt.expectChange, changeMap.Contains(storage.BackendStateDataAccessChange))
			assert.Equal(t, tt.expectLIFs, driver.DataLIFs())
		})
	}
}

func TestGetBackendState_DataLIFsReportedUntilConfirmed(t *testing.T) {
	original := tridentconfig.EnableDataLIFRefresh
	tridentconfig.EnableDataLIFRefresh = true
	defer func() { tridentconfig.EnableDataLIFRefresh = original }()

	driver, mockAPI := newNVMeDriverAndMockApi(t)
	driver.ips = []string{"1.1.1.1"}

	mockAPI.EXPECT().GetSVMState(gomock.Any()).Return("running", nil).Times(4)
	mockAPI.EXPECT().IsSANOptimized().Return(false).AnyTimes()
	mockAPI.EXPECT().GetSVMAggregateNames(ctx).Return([]string{"data", "pool1"}, nil).Times(4)
	gomock.InOrder(
		mockAPI.EXPECT().NetInterfaceGetDataLIFs(ctx, gomock.Any()).Return(upDataLIFs("1.1.1.1"), nil).Times(3),
		mockAPI.EXPECT().NetInterfaceGetDataLIFs(ctx, gomock.Any()).Return(upDataLIFs("1.2.3.4"), nil).Times(1),
	)
	mockAPI.EXPECT().APIVersion(ctx, true).Return("9.14.1", nil).Times(4)
	mockAPI.EXPECT().APIVersion(ctx, false).Return("9.14.1", nil).Times(4)

	_, first := driver.GetBackendState(ctx)
	assert.True(t, first.Contains(storage.BackendStateDataAccessChange),
		"the first healthy poll must publish the data LIFs")

	_, second := driver.GetBackendState(ctx)
	assert.True(t, second.Contains(storage.BackendStateDataAccessChange),
		"an unconfirmed publish must be retried by the next poll")

	driver.ConfirmDataLIFsPublished()
	_, third := driver.GetBackendState(ctx)
	assert.False(t, third.Contains(storage.BackendStateDataAccessChange),
		"a confirmed publish must not be repeated while the data LIFs are unchanged")

	_, fourth := driver.GetBackendState(ctx)
	assert.True(t, fourth.Contains(storage.BackendStateDataAccessChange),
		"a data LIF change after a confirmed publish must be reported")
	assert.False(t, driver.dataLIFsPublished)
}

func TestGetBackendState_UnhealthyPollDoesNotMarkPublished(t *testing.T) {
	original := tridentconfig.EnableDataLIFRefresh
	tridentconfig.EnableDataLIFRefresh = true
	defer func() { tridentconfig.EnableDataLIFRefresh = original }()

	driver, mockAPI := newNVMeDriverAndMockApi(t)
	driver.ips = []string{"1.1.1.1"}

	mockAPI.EXPECT().GetSVMState(gomock.Any()).Return("stopped", nil).Times(1)

	reason, changeMap := driver.GetBackendState(ctx)
	assert.NotEmpty(t, reason)
	assert.False(t, changeMap.Contains(storage.BackendStateDataAccessChange))
	assert.False(t, driver.dataLIFsPublished, "an unhealthy poll must leave the first publish to a healthy one")
}

func TestEnablePublishEnforcement(t *testing.T) {
	d := newNVMeDriver(nil, nil, nil)
	vol := storage.Volume{Config: new(getVolumeConfig())}

	assert.True(t, d.CanEnablePublishEnforcement(), "Cannot enable publish enforcement.")

	d.EnablePublishEnforcement(ctx, &vol)

	assert.True(t, vol.Config.AccessInfo.PublishEnforcement, "Incorrect publish enforcement value.")
}

func TestNVMeGetConfig(t *testing.T) {
	d := newNVMeDriver(nil, nil, nil)
	config := d.GetConfig()
	assert.NotNil(t, config)
	assert.Equal(t, &d.Config, config)
}

func TestNVMeGetTelemetry(t *testing.T) {
	d := newNVMeDriver(nil, nil, nil)
	telemetry := d.GetTelemetry()
	assert.NotNil(t, telemetry)
	assert.Equal(t, d.telemetry, telemetry)
}

func TestNVMeString(t *testing.T) {
	d := newNVMeDriver(nil, nil, nil)
	d.Config.Username = "admin"
	d.Config.Password = "secret"
	d.Config.ClientPrivateKey = "privateKey"

	s := d.String()
	assert.NotContains(t, s, "<panic> in convert#ToStringRedacted")
	assert.Contains(t, s, "Username:"+tridentconfig.REDACTED)
	assert.Contains(t, s, "Password:"+tridentconfig.REDACTED)
	assert.Contains(t, s, "ClientPrivateKey:"+tridentconfig.REDACTED)
	assert.Contains(t, s, `ManagementLIF:"`+d.Config.ManagementLIF+`"`)
	assert.Contains(t, s, `SVM:"`+d.Config.SVM+`"`)
}

func TestNVMeString_SnapshotsDataLIFs(t *testing.T) {
	d := newNVMeDriver(nil, nil, nil)
	d.ips = []string{"1.2.3.4", "5.6.7.8"}

	formatted := d.String()
	assert.Contains(t, formatted, "1.2.3.4")
	assert.Contains(t, formatted, "5.6.7.8")
	assert.NotContains(t, formatted, "<panic>")
	assert.Contains(t, d.GoString(), "1.2.3.4")

	// refreshDataLIFCache writes ips while String formats a snapshot of it.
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
			d.refreshDataLIFs(context.Background(), []string{"1.2.3.4", fmt.Sprintf("10.0.0.%d", i%8)})
		}
	}()
	for i := 0; i < 4; i++ {
		readers.Add(1)
		go func() {
			defer readers.Done()
			for j := 0; j < 200; j++ {
				formatted := d.String()
				assert.Contains(t, formatted, "1.2.3.4")
				assert.NotContains(t, formatted, "<panic>")
			}
		}()
	}
	readers.Wait()
	close(stop)
	writer.Wait()
}

func TestNVMeGoString(t *testing.T) {
	d := newNVMeDriver(nil, nil, nil)
	s := d.GoString()
	assert.NotContains(t, s, "<panic> in convert#ToStringRedacted")
	assert.Contains(t, s, "Username:"+tridentconfig.REDACTED)
}

func TestNVMeGetExternalConfig(t *testing.T) {
	// Define test values as constants
	const (
		testManagementLIF = "1.2.3.4"
		testSVM           = "test-svm"
		testPassword      = "secret123"
		redactedPassword  = "<REDACTED>"
	)

	d := newNVMeDriver(nil, nil, nil)
	d.Config.ManagementLIF = testManagementLIF
	d.Config.SVM = testSVM
	d.Config.Password = testPassword

	config := d.GetExternalConfig(ctx)

	ontapConfig, ok := config.(drivers.OntapStorageDriverConfig)
	assert.True(t, ok)
	assert.Equal(t, testManagementLIF, ontapConfig.ManagementLIF)
	assert.Equal(t, testSVM, ontapConfig.SVM)
	assert.Equal(t, redactedPassword, ontapConfig.Password) // Password is redacted with angle brackets
}

func TestNVMeCanSnapshot(t *testing.T) {
	d := newNVMeDriver(nil, nil, nil)
	snapConfig := &storage.SnapshotConfig{
		InternalName:       "test-snap",
		VolumeInternalName: "test-vol",
	}
	volConfig := &storage.VolumeConfig{
		InternalName: "test-vol",
	}

	err := d.CanSnapshot(ctx, snapConfig, volConfig)
	assert.NoError(t, err, "Should support snapshots")
}

func TestNamespaceWildcardPath(t *testing.T) {
	assert.Equal(t, "/vol/flex/*", namespaceWildcardPath("flex"))
}

func TestNVMeNamespaceLookup_KnownInternalIDUsesExactOnly(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	ns := &api.NVMeNamespace{Name: "/vol/flex/namespace0", UUID: "uuid-1"}

	mAPI.EXPECT().NVMeNamespaceGetByName(ctx, "/vol/flex/namespace0").Return(ns, nil)

	got, err := d.nvmeNamespaceLookup(ctx, "flex", "/vol/flex/namespace0")
	assert.NoError(t, err)
	assert.Equal(t, ns, got)
}

func TestNVMeNamespaceLookup_ExactPathFailsImmediatelyOnNonNotFound(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	apiErr := errors.New("permission denied")

	mAPI.EXPECT().NVMeNamespaceGetByName(ctx, "/vol/flex/namespace0").Return(nil, apiErr)

	got, err := d.nvmeNamespaceLookup(ctx, "flex", "/vol/flex/namespace0")
	assert.ErrorIs(t, err, apiErr)
	assert.Nil(t, got)
}

func TestNVMeNamespaceLookup_UnknownInternalIDUsesWildcard(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	ns := &api.NVMeNamespace{Name: "/vol/flex/namespace0", UUID: "uuid-1"}

	mAPI.EXPECT().NVMeNamespaceGetByName(ctx, "/vol/flex/*").Return(ns, nil)

	got, err := d.nvmeNamespaceLookup(ctx, "flex", "")
	assert.NoError(t, err)
	assert.Equal(t, ns, got)
}

func TestNVMeNamespaceLookup_UnknownInternalIDRetriesWildcardOnNotFound(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	ns := &api.NVMeNamespace{Name: "/vol/flex/namespace0", UUID: "uuid-1"}

	gomock.InOrder(
		mAPI.EXPECT().NVMeNamespaceGetByName(ctx, "/vol/flex/*").Return(nil, errors.NotFoundError("not found")),
		mAPI.EXPECT().NVMeNamespaceGetByName(ctx, "/vol/flex/*").Return(ns, nil),
	)

	got, err := d.nvmeNamespaceLookup(ctx, "flex", "")
	assert.NoError(t, err)
	assert.Equal(t, ns, got)
}

func TestNVMeNamespaceGetSize_UnknownInternalIDRetriesWildcardOnNotFound(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)

	gomock.InOrder(
		mAPI.EXPECT().NVMeNamespaceGetSize(ctx, "/vol/flex/*").Return(0, errors.NotFoundError("not found")),
		mAPI.EXPECT().NVMeNamespaceGetSize(ctx, "/vol/flex/*").Return(1024, nil),
	)

	size, err := d.nvmeNamespaceGetSize(ctx, "flex", "")
	assert.NoError(t, err)
	assert.Equal(t, 1024, size)
}

func TestNVMeNamespaceGetSize_KnownInternalIDRetriesExact(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)

	gomock.InOrder(
		mAPI.EXPECT().NVMeNamespaceGetSize(ctx, "/vol/flex/namespace0").Return(0, errors.NotFoundError("not found")),
		mAPI.EXPECT().NVMeNamespaceGetSize(ctx, "/vol/flex/namespace0").Return(1024, nil),
	)

	size, err := d.nvmeNamespaceGetSize(ctx, "flex", "/vol/flex/namespace0")
	assert.NoError(t, err)
	assert.Equal(t, 1024, size)
}

func expectNVMeNamespaceGetSizeWildcard(
	m *mockapi.MockOntapAPI, ctx context.Context, flexvol string,
) *gomock.Call {
	return m.EXPECT().NVMeNamespaceGetSize(ctx, namespaceWildcardPath(flexvol))
}

func expectNVMeNamespaceGetByNameWildcard(
	m *mockapi.MockOntapAPI, ctx context.Context, flexvol string,
) *gomock.Call {
	return m.EXPECT().NVMeNamespaceGetByName(ctx, namespaceWildcardPath(flexvol))
}

func TestNVMeGetSnapshot_UsesInternalID(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	snapConfig := &storage.SnapshotConfig{
		InternalName:       "test-snap",
		VolumeInternalName: "test-vol",
	}
	volConfig := &storage.VolumeConfig{
		InternalName: "test-vol",
		InternalID:   "/vol/test-vol/namespace0",
	}

	apiSnapshot := api.Snapshot{
		Name:       "test-snap",
		CreateTime: "2023-01-01T12:00:00Z",
	}

	mAPI.EXPECT().NVMeNamespaceGetSize(ctx, "/vol/test-vol/namespace0").Return(1024, nil)
	mAPI.EXPECT().VolumeSnapshotInfo(ctx, "test-snap", "test-vol").Return(apiSnapshot, nil)

	snapshot, err := d.GetSnapshot(ctx, snapConfig, volConfig)

	assert.NoError(t, err)
	assert.NotNil(t, snapshot)
}

func TestNVMeGetSnapshot_Success(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	snapConfig := &storage.SnapshotConfig{
		InternalName:       "test-snap",
		VolumeInternalName: "test-vol",
	}
	volConfig := &storage.VolumeConfig{InternalName: "test-vol"}

	apiSnapshot := api.Snapshot{
		Name:       "test-snap",
		CreateTime: "2023-01-01T12:00:00Z",
	}

	expectNVMeNamespaceGetSizeWildcard(mAPI, ctx, "test-vol").Return(1024, nil)
	mAPI.EXPECT().VolumeSnapshotInfo(ctx, "test-snap", "test-vol").Return(apiSnapshot, nil)

	snapshot, err := d.GetSnapshot(ctx, snapConfig, volConfig)

	assert.NoError(t, err)
	assert.NotNil(t, snapshot)
	assert.Equal(t, "test-snap", snapshot.Config.InternalName)
}

func TestNVMeGetSnapshot_NotFound(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	snapConfig := &storage.SnapshotConfig{
		InternalName:       "missing-snap",
		VolumeInternalName: "test-vol",
	}
	volConfig := &storage.VolumeConfig{InternalName: "test-vol"}

	var emptySnapshot api.Snapshot
	expectNVMeNamespaceGetSizeWildcard(mAPI, ctx, "test-vol").Return(1024, nil)
	mAPI.EXPECT().VolumeSnapshotInfo(ctx, "missing-snap", "test-vol").Return(emptySnapshot, errors.NotFoundError("not found"))

	snapshot, err := d.GetSnapshot(ctx, snapConfig, volConfig)

	assert.NoError(t, err)
	assert.Nil(t, snapshot)
}

func TestNVMeGetSnapshot_APIError(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	snapConfig := &storage.SnapshotConfig{
		InternalName:       "test-snap",
		VolumeInternalName: "test-vol",
	}
	volConfig := &storage.VolumeConfig{InternalName: "test-vol"}

	var emptySnapshot api.Snapshot
	expectNVMeNamespaceGetSizeWildcard(mAPI, ctx, "test-vol").Return(1024, nil)
	mAPI.EXPECT().VolumeSnapshotInfo(ctx, "test-snap", "test-vol").Return(emptySnapshot, errors.New("API error"))

	snapshot, err := d.GetSnapshot(ctx, snapConfig, volConfig)

	assert.Error(t, err)
	assert.Nil(t, snapshot)
}

func TestNVMeGetSnapshots_Success(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	volConfig := &storage.VolumeConfig{InternalName: "test-vol"}

	apiSnapshots := api.Snapshots{
		{Name: "snap1", CreateTime: "2023-01-01T12:00:00Z"},
		{Name: "snap2", CreateTime: "2023-01-02T12:00:00Z"},
	}

	expectNVMeNamespaceGetSizeWildcard(mAPI, ctx, "test-vol").Return(1024, nil)
	mAPI.EXPECT().VolumeSnapshotList(ctx, "test-vol").Return(apiSnapshots, nil)

	snapshots, err := d.GetSnapshots(ctx, volConfig)

	assert.NoError(t, err)
	assert.Len(t, snapshots, 2)
	assert.Equal(t, "snap1", snapshots[0].Config.InternalName)
}

func TestNVMeGetSnapshots_ListError(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	volConfig := &storage.VolumeConfig{InternalName: "test-vol"}

	var emptySnapshots api.Snapshots
	expectNVMeNamespaceGetSizeWildcard(mAPI, ctx, "test-vol").Return(1024, nil)
	mAPI.EXPECT().VolumeSnapshotList(ctx, "test-vol").Return(emptySnapshots, errors.New("API error"))

	snapshots, err := d.GetSnapshots(ctx, volConfig)

	assert.Error(t, err)
	assert.Nil(t, snapshots)
}

func TestNVMeCreateSnapshot_Success(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	snapConfig := &storage.SnapshotConfig{
		InternalName:       "new-snap",
		VolumeInternalName: "test-vol",
	}
	volConfig := &storage.VolumeConfig{InternalName: "test-vol"}

	mAPI.EXPECT().VolumeExists(ctx, "test-vol").Return(true, nil)
	expectNVMeNamespaceGetSizeWildcard(mAPI, ctx, "test-vol").Return(1024, nil)
	mAPI.EXPECT().VolumeSnapshotCreate(ctx, "new-snap", "test-vol").Return(nil)
	mAPI.EXPECT().VolumeSnapshotInfo(ctx, "new-snap", "test-vol").Return(api.Snapshot{
		Name:       "new-snap",
		CreateTime: "2023-01-01T12:00:00Z",
	}, nil)

	snapshot, err := d.CreateSnapshot(ctx, snapConfig, volConfig)

	assert.NoError(t, err)
	assert.NotNil(t, snapshot)
	assert.Equal(t, "new-snap", snapshot.Config.InternalName)
}

func TestNVMeCreateSnapshot_CreateError(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	snapConfig := &storage.SnapshotConfig{
		InternalName:       "new-snap",
		VolumeInternalName: "test-vol",
	}
	volConfig := &storage.VolumeConfig{InternalName: "test-vol"}

	mAPI.EXPECT().VolumeExists(ctx, "test-vol").Return(true, nil)
	expectNVMeNamespaceGetSizeWildcard(mAPI, ctx, "test-vol").Return(1024, nil)
	mAPI.EXPECT().VolumeSnapshotCreate(ctx, "new-snap", "test-vol").Return(errors.New("create error"))

	snapshot, err := d.CreateSnapshot(ctx, snapConfig, volConfig)

	assert.Error(t, err)
	assert.Nil(t, snapshot)
}

func TestNVMeRestoreSnapshot_Success(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	snapConfig := &storage.SnapshotConfig{
		InternalName:       "restore-snap",
		VolumeInternalName: "test-vol",
	}
	volConfig := &storage.VolumeConfig{InternalName: "test-vol"}

	mAPI.EXPECT().SnapshotRestoreVolume(ctx, "restore-snap", "test-vol").Return(nil)

	err := d.RestoreSnapshot(ctx, snapConfig, volConfig)

	assert.NoError(t, err)
}

func TestNVMeRestoreSnapshot_Error(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	snapConfig := &storage.SnapshotConfig{
		InternalName:       "restore-snap",
		VolumeInternalName: "test-vol",
	}
	volConfig := &storage.VolumeConfig{InternalName: "test-vol"}

	mAPI.EXPECT().SnapshotRestoreVolume(ctx, "restore-snap", "test-vol").Return(errors.New("restore error"))

	err := d.RestoreSnapshot(ctx, snapConfig, volConfig)

	assert.Error(t, err)
}

func TestNVMeDeleteSnapshot_Success(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	d.cloneSplitTimers = &sync.Map{} // Initialize to prevent nil pointer
	snapConfig := &storage.SnapshotConfig{
		InternalName:       "delete-snap",
		VolumeInternalName: "test-vol",
	}
	volConfig := &storage.VolumeConfig{InternalName: "test-vol"}

	mAPI.EXPECT().VolumeSnapshotDelete(ctx, "delete-snap", "test-vol").Return(nil)

	err := d.DeleteSnapshot(ctx, snapConfig, volConfig)

	assert.NoError(t, err)
}

func TestNVMeDeleteSnapshot_Error(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)
	d.cloneSplitTimers = &sync.Map{} // Initialize to prevent nil pointer
	snapConfig := &storage.SnapshotConfig{
		InternalName:       "delete-snap",
		VolumeInternalName: "test-vol",
	}
	volConfig := &storage.VolumeConfig{InternalName: "test-vol"}

	mAPI.EXPECT().VolumeSnapshotDelete(ctx, "delete-snap", "test-vol").Return(errors.New("delete error"))

	err := d.DeleteSnapshot(ctx, snapConfig, volConfig)

	assert.Error(t, err)
}

func TestNVMeCreateVolumeGroupSnapshot(t *testing.T) {
	ctx := context.Background()

	driver, mockAPI := newNVMeDriverAndMockApi(t)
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

func TestNVMeProcessVolumeGroupSnapshot(t *testing.T) {
	ctx := context.Background()

	driver, mockAPI := newNVMeDriverAndMockApi(t)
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
	mockAPI.EXPECT().NVMeNamespaceGetSize(ctx, gomock.Any()).Return(1073741824, nil).Times(2)

	snaps, err := driver.ProcessGroupSnapshot(ctx, groupSnapshotConfig, storageVols)
	assert.NoError(t, err, "Group snapshot processing failed")
	assert.NotNil(t, snaps, "Grouped snapshot extraction failed")
	for _, snap := range snaps {
		assert.Equal(t, snapName, snap.Config.Name)
		assert.Equal(t, int64(size), snap.SizeBytes)
	}
}

func TestNVMeGetGroupSnapshotTarget(t *testing.T) {
	ctx := context.Background()

	driver, mockAPI := newNVMeDriverAndMockApi(t)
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

// Phase 3: Volume Management Tests
func TestNVMeGet_Success(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)

	volConfig1 := &storage.VolumeConfig{
		Name:         "test-vol",
		InternalName: "trident_test_vol",
	}

	mAPI.EXPECT().VolumeExists(ctx, "trident_test_vol").Return(true, nil)

	err := d.Get(ctx, volConfig1)

	assert.NoError(t, err)
}

func TestNVMeGet_NotFound(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)

	volConfig1 := &storage.VolumeConfig{
		Name:         "missing-vol",
		InternalName: "trident_missing_vol",
	}

	mAPI.EXPECT().VolumeExists(ctx, "trident_missing_vol").Return(false, nil)

	err := d.Get(ctx, volConfig1)

	assert.Error(t, err)
	assert.Contains(t, err.Error(), "does not exist")
}

func TestNVMeGet_APIError(t *testing.T) {
	d, mAPI := newNVMeDriverAndMockApi(t)

	volConfig1 := &storage.VolumeConfig{
		Name:         "test-vol",
		InternalName: "trident_test_vol",
	}

	mAPI.EXPECT().VolumeExists(ctx, "trident_test_vol").Return(false, errors.New("API error"))

	err := d.Get(ctx, volConfig1)

	assert.Error(t, err)
	assert.Contains(t, err.Error(), "error checking for existing volume")
}

func TestNVMeRename_UnsupportedOperation(t *testing.T) {
	d, _ := newNVMeDriverAndMockApi(t)

	err := d.Rename(ctx, "old-vol", "new-vol")

	assert.Error(t, err)
	assert.Contains(t, err.Error(), "renaming volumes is not supported")
}

// Phase 4: Advanced Features and Utility Tests
func TestNVMeCanEnablePublishEnforcement(t *testing.T) {
	d, _ := newNVMeDriverAndMockApi(t)

	canEnable := d.CanEnablePublishEnforcement()

	assert.True(t, canEnable)
}

func TestNVMeEnablePublishEnforcement(t *testing.T) {
	d, _ := newNVMeDriverAndMockApi(t)
	volume := &storage.Volume{
		Config: &storage.VolumeConfig{
			AccessInfo: models.VolumeAccessInfo{},
		},
	}

	err := d.EnablePublishEnforcement(ctx, volume)

	assert.NoError(t, err)
	assert.True(t, volume.Config.AccessInfo.PublishEnforcement)
}

func TestNVMeNoOpMethods(t *testing.T) {
	d, _ := newNVMeDriverAndMockApi(t)
	volConfig := &storage.VolumeConfig{InternalName: "test-vol"}
	nodes := []*models.Node{{Name: "node1", IQN: "iqn.test"}}

	// Test all no-op methods in one consolidated test
	assert.NoError(t, d.ReconcileNodeAccess(ctx, nodes, "backend1", "context1"))
	assert.NoError(t, d.ReconcileVolumeNodeAccess(ctx, volConfig, nodes))
	assert.NoError(t, d.CreateFollowup(ctx, volConfig))
	assert.True(t, d.CanEnablePublishEnforcement())
}

// TestNVMeStorageDriverGetStoragePrefixSubsystemName tests the getStoragePrefixSubsystemName method
func TestNVMeStorageDriverGetStoragePrefixSubsystemName(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()

	mockAPI := mockapi.NewMockOntapAPI(mockCtrl)
	mockAWSAPI := mockapi.NewMockAWSAPI(mockCtrl)

	tests := []struct {
		name           string
		storagePrefix  string
		expectedResult string
		description    string
	}{
		{
			name:           "DefaultDockerPrefix",
			storagePrefix:  "netappdvp_",
			expectedResult: "netappdvp__subsystem",
			description:    "Default Docker storage prefix with trailing underscore",
		},
		{
			name:           "CustomShortPrefix",
			storagePrefix:  "app1_",
			expectedResult: "app1__subsystem",
			description:    "Custom short prefix with trailing underscore",
		},
		{
			name:           "CustomPrefixWithoutUnderscore",
			storagePrefix:  "myapp",
			expectedResult: "myapp_subsystem",
			description:    "Custom prefix without trailing underscore",
		},
		{
			name:           "EmptyPrefix",
			storagePrefix:  "",
			expectedResult: "_subsystem",
			description:    "Empty storage prefix",
		},
		{
			name:           "LongPrefixTriggeringTruncation",
			storagePrefix:  "very_long_application_name_with_lots_of_characters_that_exceeds_limit_",
			expectedResult: "very_long_application_name_with_lots_of_characters_th_subsystem",
			description:    "Long prefix that triggers truncation to fit 64 char limit",
		},
		{
			name:           "PrefixExactly53Chars",
			storagePrefix:  "exactly_fifty_three_characters_prefix_name_here_",
			expectedResult: "exactly_fifty_three_characters_prefix_name_here__subsystem",
			description:    "Prefix that should not trigger truncation",
		},
		{
			name:           "PrefixTriggeringTruncationEdgeCase",
			storagePrefix:  "this_is_a_very_long_prefix_that_will_definitely_trigger_truncation_mechanism_in_code",
			expectedResult: "this_is_a_very_long_prefix_that_will_definitely_trigg_subsystem",
			description:    "Edge case prefix that triggers truncation at boundary",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Create a mock driver with the test storage prefix
			d := &NVMeStorageDriver{
				Config: drivers.OntapStorageDriverConfig{
					CommonStorageDriverConfig: &drivers.CommonStorageDriverConfig{
						StoragePrefix: &tt.storagePrefix,
					},
				},
				API:    mockAPI,
				AWSAPI: mockAWSAPI,
			}

			result := d.getStoragePrefixSubsystemName()

			// Verify the result matches expected
			assert.Equal(t, tt.expectedResult, result, tt.description)

			// Verify the result doesn't exceed maximum length
			assert.LessOrEqual(t, len(result), maximumSubsystemNameLength,
				"Subsystem name should not exceed maximum length of %d characters", maximumSubsystemNameLength)

			// Verify the result contains "_subsystem" suffix
			assert.True(t, strings.HasSuffix(result, "_subsystem"),
				"Subsystem name should end with '_subsystem'")

			// Log the test result for debugging
			t.Logf("Test: %s | Input: '%s' (%d chars) | Output: '%s' (%d chars)",
				tt.name, tt.storagePrefix, len(tt.storagePrefix), result, len(result))
		})
	}
}

// A clone that already exists must come back with its namespace metadata, or be retried while the namespace
// lookup trails the volume, instead of being bound with incomplete metadata.
func TestCreateClone_ExistingClone(t *testing.T) {
	pool := storage.NewStoragePool(nil, "fakepool")
	pool.InternalAttributes()[FileSystemType] = filesystem.Ext4
	pool.InternalAttributes()[SplitOnClone] = "false"
	pool.Attributes()["labels"] = sa.NewLabelOffer(map[string]string{"type": "clone"})

	tests := map[string]struct {
		ns             *api.NVMeNamespace
		nsErr          error
		expectCreating bool
		expectExists   bool
	}{
		"namespace readable": {
			ns:           &api.NVMeNamespace{Name: "/vol/cloneVol1/namespace0", UUID: "ns-uuid"},
			expectExists: true,
		},
		"namespace trails the volume": {
			nsErr:          errors.NotFoundError("namespace not found"),
			expectCreating: true,
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			d, mockAPI := newNVMeDriverAndMockApi(t)
			// The namespace lookup retries until its budget runs out, so bound it.
			testCtx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
			defer cancel()
			d.Config.Labels = pool.GetLabels(ctx, "")
			mockAPI.EXPECT().VolumeExists(gomock.Any(), gomock.Any()).Return(true, nil)
			mockAPI.EXPECT().VolumeInfo(gomock.Any(), gomock.Any()).Return(&api.Volume{Aggregates: []string{"data"}}, nil)
			mockAPI.EXPECT().NVMeNamespaceGetByName(gomock.Any(), "/vol/cloneVol1/namespace0").Return(tc.ns, tc.nsErr).AnyTimes()

			_, volConfig, _ := getNVMeCreateArgs(d)
			volConfig.InternalID = "/vol/cloneVol1/namespace0"
			cloneVolConfig := storage.VolumeConfig{
				InternalName:                "cloneVol1",
				Size:                        "200000000",
				CloneSourceVolumeInternal:   "fakeSource",
				CloneSourceSnapshotInternal: "fakeSourceSnapshot",
			}

			err := d.CreateClone(testCtx, volConfig, &cloneVolConfig, pool)

			assert.Error(t, err)
			assert.Equal(t, tc.expectCreating, errors.IsVolumeCreatingError(err), "got %v", err)
			assert.Equal(t, tc.expectExists, drivers.IsVolumeExistsError(err), "got %v", err)
			if tc.expectExists {
				assert.Equal(t, "ns-uuid", cloneVolConfig.AccessInfo.NVMeNamespaceUUID)
				assert.Equal(t, "/vol/cloneVol1/namespace0", cloneVolConfig.InternalID)
			}
		})
	}
}

// The record of a clone create that outlived the poll must not outlive the volume.
func TestNVMeDestroy_ForgetsPendingCloneRecord(t *testing.T) {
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
			d, mockAPI := newNVMeDriverAndMockApi(t)
			_, volConfig, _ := getNVMeCreateArgs(d)
			d.cloneJobs = &sync.Map{}
			storePendingClone(d.cloneJobs, volConfig.InternalName, pendingClone{jobUUID: "job-1"})
			mockAPI.EXPECT().SVMName().Return("svm").AnyTimes()
			mockAPI.EXPECT().VolumeExists(gomock.Any(), volConfig.InternalName).Return(tc.volumeExists, nil)
			if tc.volumeExists {
				mockAPI.EXPECT().NVMeSubsystemGetByName(gomock.Any(), gomock.Any()).Return(nil, nil)
				mockAPI.EXPECT().SnapmirrorDeleteViaDestination(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
				mockAPI.EXPECT().SnapmirrorRelease(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
				mockAPI.EXPECT().VolumeDestroy(gomock.Any(), volConfig.InternalName, true, false).Return(tc.destroyErr)
			}

			err := d.Destroy(ctx, volConfig)

			assert.Equal(t, tc.expectError, err != nil, "got %v", err)
			_, ok := loadPendingClone(d.cloneJobs, volConfig.InternalName)
			assert.Equal(t, tc.expectRecord, ok)
		})
	}
}

// A clone whose config lost the name of its automatic snapshot gets it back from the volume, so the snapshot is
// deleted along with the clone.
func TestNVMeDestroy_DeletesRecoveredAutomaticSnapshot(t *testing.T) {
	const sourceInternal = "sourceVolInternal"
	d, mockAPI := newNVMeDriverAndMockApi(t)
	d.API = &cloneJobMockAPI{
		MockOntapAPI: mockAPI, split: &api.CloneSplitState{IsFlexclone: true, ParentSnapshot: "snapshot-auto"},
	}
	_, volConfig, _ := getNVMeCreateArgs(d)
	volConfig.CloneSourceVolumeInternal = sourceInternal
	volConfig.CloneSourceSnapshot, volConfig.CloneSourceSnapshotInternal = "", ""
	mockAPI.EXPECT().SVMName().Return("svm").AnyTimes()
	mockAPI.EXPECT().VolumeExists(gomock.Any(), volConfig.InternalName).Return(true, nil)
	mockAPI.EXPECT().NVMeSubsystemGetByName(gomock.Any(), gomock.Any()).Return(nil, nil)
	mockAPI.EXPECT().SnapmirrorDeleteViaDestination(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
	mockAPI.EXPECT().SnapmirrorRelease(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
	mockAPI.EXPECT().VolumeDestroy(gomock.Any(), volConfig.InternalName, true, false).Return(nil)
	mockAPI.EXPECT().VolumeSnapshotDelete(gomock.Any(), "snapshot-auto", sourceInternal).Return(nil)

	err := d.Destroy(ctx, volConfig)

	assert.NoError(t, err)
}
