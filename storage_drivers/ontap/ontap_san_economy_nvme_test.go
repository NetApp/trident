// Copyright 2026 NetApp, Inc. All Rights Reserved.

package ontap

import (
	"context"
	"fmt"
	"path"
	"slices"
	"strconv"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"go.uber.org/mock/gomock"

	tridentconfig "github.com/netapp/trident/config"
	mockapi "github.com/netapp/trident/mocks/mock_storage_drivers/mock_ontap"
	"github.com/netapp/trident/pkg/locks"
	"github.com/netapp/trident/storage"
	sa "github.com/netapp/trident/storage_attribute"
	drivers "github.com/netapp/trident/storage_drivers"
	"github.com/netapp/trident/storage_drivers/ontap/api"
	"github.com/netapp/trident/utils/errors"
	"github.com/netapp/trident/utils/filesystem"
)

const (
	nvmeEcoPrefix  = "trident_ns_pool_test_"
	nvmeEcoBucket  = nvmeEcoPrefix + "ABCDEFGHIJ"
	nvmeEcoVolume  = "test_pvc_1"
	nvmeEcoPath    = "/vol/" + nvmeEcoBucket + "/" + nvmeEcoVolume
	nvmeEcoAnyPath = "/vol/" + nvmeEcoPrefix + "*/" + nvmeEcoVolume
	nvmeEcoAll     = "/vol/" + nvmeEcoBucket + "/*"
	nvmeEcoAllVols = "/vol/" + nvmeEcoPrefix + "*/*"
	nvmeEcoSize    = 1073741824
)

func newNVMeEconomyDriver(apiOverride api.OntapAPI) *NVMeEconomyStorageDriver {
	config := &drivers.OntapStorageDriverConfig{}
	config.ManagementLIF = ONTAPTEST_LOCALHOST
	config.SVM = "svm"
	config.Aggregate = "data"
	config.Username = "ontap-san-economy-user"
	config.Password = "password1!"
	config.SANType = sa.NVMe
	config.CommonStorageDriverConfig = &drivers.CommonStorageDriverConfig{
		DebugTraceFlags:   debugTraceFlags,
		StoragePrefix:     new("test_"),
		StorageDriverName: tridentconfig.OntapSANEconomyStorageDriverName,
		DriverContext:     tridentconfig.ContextCSI,
	}

	driver := &NVMeEconomyStorageDriver{
		Config:                         *config,
		API:                            apiOverride,
		flexvolNamePrefix:              nvmeEcoPrefix,
		namespacesPerFlexvol:           defaultLUNsPerFlexvol,
		maxNamespacesPerSuperSubsystem: defaultNamespacesPerSuperSubsystem,
		flexvolLocks:                   locks.NewGCNamedMutex(),
		flexvolCreationLock:            &sync.Mutex{},
	}
	driver.helper = NewLUNHelper(driver.Config, tridentconfig.ContextCSI)

	pool1 := storage.NewStoragePool(nil, "pool1")
	pool1.SetInternalAttributes(map[string]string{
		SpaceReserve:    "none",
		SnapshotPolicy:  "none",
		SnapshotReserve: "0",
		Encryption:      "false",
		TieringPolicy:   "none",
		FileSystemType:  filesystem.Ext4,
		LUKSEncryption:  "false",
	})
	driver.physicalPools = map[string]storage.Pool{"pool1": pool1}
	driver.virtualPools = map[string]storage.Pool{}
	driver.managedPool = storage.NewStoragePool(nil, managedStoragePoolName)

	return driver
}

func newNVMeEconomyDriverAndMockApi(t *testing.T) (*NVMeEconomyStorageDriver, *mockapi.MockOntapAPI) {
	mockAPI := mockapi.NewMockOntapAPI(gomock.NewController(t))
	mockAPI.EXPECT().IsREST().AnyTimes().Return(true)
	mockAPI.EXPECT().IsDisaggregated().AnyTimes().Return(false)
	mockAPI.EXPECT().SVMName().AnyTimes().Return("svm")

	return newNVMeEconomyDriver(mockAPI), mockAPI
}

func nvmeEcoNamespace(name string, size uint64) *api.NVMeNamespace {
	return &api.NVMeNamespace{
		UUID:       "uuid-" + name,
		Name:       createNamespacePath(nvmeEcoBucket, name),
		VolumeName: nvmeEcoBucket,
		OsType:     "linux",
		Size:       strconv.FormatUint(size, 10),
		BlockSize:  defaultNamespaceBlockSize,
		State:      "online",
	}
}

func nvmeEcoVolConfig() *storage.VolumeConfig {
	return &storage.VolumeConfig{
		Name:         "pvc-1",
		InternalName: nvmeEcoVolume,
		InternalID:   nvmeEcoPath,
		Size:         strconv.FormatUint(nvmeEcoSize, 10),
		FileSystem:   filesystem.Ext4,
	}
}

func nvmeEcoFlexvol(size uint64) *api.Volume {
	return &api.Volume{
		Name:       nvmeEcoBucket,
		UUID:       "vol-uuid",
		Size:       strconv.FormatUint(size, 10),
		AccessType: "rw",
		Aggregates: []string{"data"},
	}
}

func TestNVMeEconomy_BackendName(t *testing.T) {
	d := newNVMeEconomyDriver(nil)

	d.Config.BackendName = "eco-nvme-backend"
	assert.Equal(t, "eco-nvme-backend", d.BackendName())

	d.Config.BackendName = ""
	assert.Equal(t, "ontapsaneco_noLIFs", d.BackendName())

	d.ips = mockIPs
	assert.Equal(t, "ontapsaneco_0.0.0.0", d.BackendName())

	d.backendName = "pinned"
	assert.Equal(t, "pinned", d.BackendName())
}

func TestNVMeEconomy_Initialize(t *testing.T) {
	upLIFs := api.DataLIFs{{Address: "1.1.1.1", State: "up"}}

	tests := []struct {
		name          string
		modify        func(*drivers.OntapStorageDriverConfig)
		nvmeSupported bool
		dataLIFs      api.DataLIFs
		expectedError string
	}{
		{"Success", func(*drivers.OntapStorageDriverConfig) {}, true, upLIFs, ""},
		{"NVMe not supported", func(*drivers.OntapStorageDriverConfig) {}, false, upLIFs, "doesn't support NVMe"},
		{"No LIFs", func(*drivers.OntapStorageDriverConfig) {}, true, nil, "no NVMe data LIFs"},
		{"LUNsPerFlexvol invalid", func(c *drivers.OntapStorageDriverConfig) { c.LUNsPerFlexvol = "x" }, true, upLIFs,
			"invalid config value for lunsPerFlexvol"},
		{"LUNsPerFlexvol too small", func(c *drivers.OntapStorageDriverConfig) { c.LUNsPerFlexvol = "49" }, true, upLIFs,
			"minimum is 50"},
		{"LUNsPerFlexvol too large", func(c *drivers.OntapStorageDriverConfig) { c.LUNsPerFlexvol = "201" }, true, upLIFs,
			"maximum is 200"},
		{"QoS policy", func(c *drivers.OntapStorageDriverConfig) { c.QosPolicy = "gold" }, true, upLIFs,
			"qosPolicy and adaptiveQosPolicy are not supported"},
		{"Adaptive QoS policy", func(c *drivers.OntapStorageDriverConfig) { c.AdaptiveQosPolicy = "gold" }, true, upLIFs,
			"qosPolicy and adaptiveQosPolicy are not supported"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			d, mockAPI := newNVMeEconomyDriverAndMockApi(t)
			test.modify(&d.Config)

			mockAPI.EXPECT().SupportsFeature(gomock.Any(), api.NVMeProtocol).AnyTimes().Return(test.nvmeSupported)
			mockAPI.EXPECT().SupportsFeature(gomock.Any(), api.QosPolicies).AnyTimes().Return(true)
			mockAPI.EXPECT().SupportsFeature(gomock.Any(), gomock.Any()).AnyTimes().Return(false)
			mockAPI.EXPECT().NetInterfaceGetDataLIFs(gomock.Any(), sa.NVMeTransport).AnyTimes().Return(test.dataLIFs, nil)
			mockAPI.EXPECT().GetSVMAggregateNames(gomock.Any()).AnyTimes().Return([]string{"data"}, nil)
			mockAPI.EXPECT().GetSVMAggregateAttributes(gomock.Any()).AnyTimes().Return(map[string]string{"data": "ssd"}, nil)
			mockAPI.EXPECT().GetSVMUUID().AnyTimes().Return("svm-uuid")
			mockAPI.EXPECT().IsSANOptimized().AnyTimes().Return(false)
			mockAPI.EXPECT().Terminate().AnyTimes()
			mockAPI.EXPECT().EmsAutosupportLog(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(),
				gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes()

			err := d.Initialize(ctx, tridentconfig.ContextCSI, "", d.Config.CommonStorageDriverConfig, nil, BackendUUID)
			if test.expectedError != "" {
				assert.ErrorContains(t, err, test.expectedError)
				assert.False(t, d.Initialized())
				return
			}

			assert.NoError(t, err)
			assert.True(t, d.Initialized())
			assert.Equal(t, nvmeEcoPrefix, d.FlexvolNamePrefix())
			assert.Equal(t, []string{"1.1.1.1"}, d.DataLIFs())
			d.Terminate(ctx, "")
			assert.False(t, d.Initialized())
		})
	}
}

func TestNVMeEconomy_Create_NewFlexvol(t *testing.T) {
	d, mockAPI := newNVMeEconomyDriverAndMockApi(t)
	volConfig := nvmeEcoVolConfig()
	volConfig.InternalID = ""
	volConfig.FileSystem = ""

	var bucket string
	mockAPI.EXPECT().NVMeNamespaceList(ctx, nvmeEcoAnyPath).Return(nil, nil)
	mockAPI.EXPECT().VolumeListByAttrs(ctx, gomock.Any()).Times(2).Return(api.Volumes{}, nil)
	mockAPI.EXPECT().VolumeCreate(ctx, gomock.Any()).DoAndReturn(func(_ context.Context, v api.Volume) (string, error) {
		bucket = v.Name
		assert.Contains(t, bucket, nvmeEcoPrefix)
		return "vol-uuid", nil
	})
	mockAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Return(nvmeEcoFlexvol(nvmeEcoSize), nil)
	mockAPI.EXPECT().NVMeNamespaceList(ctx, gomock.Any()).Return(nil, nil)
	mockAPI.EXPECT().VolumeSetSize(ctx, gomock.Any(),
		strconv.FormatUint(addNamespaceMetadataBuffer(nvmeEcoSize), 10)).Return(nil)
	mockAPI.EXPECT().NVMeNamespaceCreate(ctx, gomock.Any()).DoAndReturn(
		func(_ context.Context, ns api.NVMeNamespace) error {
			assert.Equal(t, createNamespacePath(bucket, nvmeEcoVolume), ns.Name)
			assert.Contains(t, ns.Comment, filesystem.Ext4)
			return nil
		})
	mockAPI.EXPECT().NVMeNamespaceGetByName(gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, path string) (*api.NVMeNamespace, error) {
			ns := nvmeEcoNamespace(nvmeEcoVolume, nvmeEcoSize)
			ns.Name = path
			return ns, nil
		})

	err := d.Create(ctx, volConfig, d.physicalPools["pool1"], map[string]sa.Request{})

	assert.NoError(t, err)
	assert.Equal(t, createNamespacePath(bucket, nvmeEcoVolume), volConfig.InternalID)
	assert.Equal(t, "uuid-"+nvmeEcoVolume, volConfig.AccessInfo.NVMeNamespaceUUID)
	assert.Equal(t, filesystem.Ext4, volConfig.FileSystem)
	assert.Empty(t, volConfig.BackendVolumeID, "the shared FlexVol must not be recorded on the volume")
}

func TestNVMeEconomy_Create_ExistingNamespace(t *testing.T) {
	d, mockAPI := newNVMeEconomyDriverAndMockApi(t)
	volConfig := nvmeEcoVolConfig()
	volConfig.InternalID = ""
	volConfig.FileSystem = ""

	mockAPI.EXPECT().NVMeNamespaceList(ctx, nvmeEcoAnyPath).Return(
		api.NVMeNamespaces{nvmeEcoNamespace(nvmeEcoVolume, nvmeEcoSize)}, nil)
	mockAPI.EXPECT().NVMeNamespaceSetComment(ctx, nvmeEcoPath, gomock.Any()).Return(nil)

	err := d.Create(ctx, volConfig, d.physicalPools["pool1"], map[string]sa.Request{})

	assert.True(t, drivers.IsVolumeExistsError(err))
	assert.Equal(t, nvmeEcoPath, volConfig.InternalID)
	assert.Equal(t, "uuid-"+nvmeEcoVolume, volConfig.AccessInfo.NVMeNamespaceUUID)
	assert.Equal(t, filesystem.Ext4, volConfig.FileSystem)
	assert.Equal(t, "false", volConfig.LUKSEncryption)
}

func TestNVMeEconomy_Create_ExistingNamespaceTooLarge(t *testing.T) {
	d, mockAPI := newNVMeEconomyDriverAndMockApi(t)

	mockAPI.EXPECT().NVMeNamespaceList(ctx, nvmeEcoPath).Return(
		api.NVMeNamespaces{nvmeEcoNamespace(nvmeEcoVolume, 2*nvmeEcoSize)}, nil)

	err := d.Create(ctx, nvmeEcoVolConfig(), d.physicalPools["pool1"], map[string]sa.Request{})

	assert.ErrorContains(t, err, "cannot be used for this volume")
	assert.False(t, drivers.IsVolumeExistsError(err))
}

func TestNVMeEconomy_Create_QosPolicyRefused(t *testing.T) {
	for _, volConfig := range []*storage.VolumeConfig{
		{InternalName: nvmeEcoVolume, Size: "1Gi", QosPolicy: "gold"},
		{InternalName: nvmeEcoVolume, Size: "1Gi", AdaptiveQosPolicy: "gold"},
	} {
		d, mockAPI := newNVMeEconomyDriverAndMockApi(t)
		mockAPI.EXPECT().NVMeNamespaceList(ctx, nvmeEcoAnyPath).Return(nil, nil)

		err := d.Create(ctx, volConfig, d.physicalPools["pool1"], map[string]sa.Request{})

		assert.True(t, errors.IsUnsupportedError(err))
	}
}

func TestNVMeEconomy_Create_NamespaceCreateFails(t *testing.T) {
	other := nvmeEcoNamespace("test_pvc_2", nvmeEcoSize)

	tests := []struct {
		name       string
		newFlexvol bool
		createErr  error
		inProgress bool
		destroyed  bool
	}{
		{"New FlexVol is removed", true, errors.New("failed"), false, true},
		{"Shared FlexVol is kept", false, errors.New("failed"), false, false},
		{"Namespace still being created", true, errors.WrapWithAlreadyExistsError(errors.New("exists"), "exists"), true,
			false},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			d, mockAPI := newNVMeEconomyDriverAndMockApi(t)
			volConfig := nvmeEcoVolConfig()
			volConfig.InternalID = ""

			mockAPI.EXPECT().NVMeNamespaceList(ctx, nvmeEcoAnyPath).Return(nil, nil)
			if test.newFlexvol {
				mockAPI.EXPECT().VolumeListByAttrs(ctx, gomock.Any()).Times(2).Return(nil, nil)
				mockAPI.EXPECT().VolumeCreate(ctx, gomock.Any()).Return("vol-uuid", nil)
				mockAPI.EXPECT().NVMeNamespaceList(ctx, gomock.Any()).AnyTimes().Return(nil, nil)
			} else {
				mockAPI.EXPECT().VolumeListByAttrs(ctx, gomock.Any()).Return(
					api.Volumes{nvmeEcoFlexvol(nvmeEcoSize)}, nil)
				mockAPI.EXPECT().VolumeExists(ctx, nvmeEcoBucket).Return(true, nil)
				mockAPI.EXPECT().NVMeNamespaceList(ctx, nvmeEcoAllVols).AnyTimes().Return(api.NVMeNamespaces{other}, nil)
				mockAPI.EXPECT().NVMeNamespaceList(ctx, nvmeEcoAll).AnyTimes().Return(api.NVMeNamespaces{other}, nil)
			}
			mockAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).Return(nvmeEcoFlexvol(nvmeEcoSize), nil)
			mockAPI.EXPECT().VolumeSetSize(ctx, gomock.Any(), gomock.Any()).Return(nil)
			mockAPI.EXPECT().NVMeNamespaceCreate(ctx, gomock.Any()).Return(test.createErr)
			if test.destroyed {
				mockAPI.EXPECT().LunList(ctx, gomock.Any()).Return(nil, nil)
				mockAPI.EXPECT().VolumeDestroy(ctx, gomock.Any(), true, false).Return(nil)
			}

			err := d.Create(ctx, volConfig, d.physicalPools["pool1"], map[string]sa.Request{})

			assert.Error(t, err)
			assert.Equal(t, test.inProgress, errors.IsVolumeCreateInProgressError(err))
		})
	}
}

func TestNVMeEconomy_FindFlexvolForNamespace(t *testing.T) {
	full := make(api.NVMeNamespaces, 0)
	for i := range defaultLUNsPerFlexvol {
		full = append(full, nvmeEcoNamespace(fmt.Sprintf("test_pvc_%d", i), nvmeEcoSize))
	}
	withSnapshots := append(api.NVMeNamespaces{}, full[1:]...)
	withSnapshots = append(withSnapshots, nvmeEcoNamespace("test_pvc_1_snapshot_a", nvmeEcoSize),
		nvmeEcoNamespace("test_pvc_1_snapshot_b", nvmeEcoSize))

	tests := []struct {
		name       string
		counted    api.NVMeNamespaces
		countErr   error
		locked     bool
		exists     bool
		namespaces api.NVMeNamespaces
		listErr    error
		found      bool
	}{
		{"Has room", full[1:], nil, true, true, full[1:], nil, true},
		{"Snapshots do not count", withSnapshots, nil, true, true, withSnapshots, nil, true},
		{"Full", full, nil, false, true, nil, nil, false},
		{"Filled while waiting for the lock", full[1:], nil, true, true, full, nil, false},
		{"Deleted while waiting for the lock", full[1:], nil, true, false, nil, nil, false},
		{"Count error", nil, errors.New("failed"), false, true, nil, nil, false},
		{"List error", full[1:], nil, true, true, nil, errors.New("failed"), false},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			d, mockAPI := newNVMeEconomyDriverAndMockApi(t)
			mockAPI.EXPECT().VolumeListByAttrs(ctx, gomock.Any()).Return(api.Volumes{nvmeEcoFlexvol(nvmeEcoSize)}, nil)
			mockAPI.EXPECT().NVMeNamespaceList(ctx, nvmeEcoAllVols).Return(test.counted, test.countErr)
			if test.locked {
				mockAPI.EXPECT().VolumeExists(ctx, nvmeEcoBucket).Return(test.exists, nil)
			}
			if test.locked && test.exists {
				mockAPI.EXPECT().NVMeNamespaceList(ctx, nvmeEcoAll).Return(test.namespaces, test.listErr)
			}

			locked, err := d.findFlexvolForNamespace(ctx, &api.Volume{}, nvmeEcoSize, false, 0)

			assert.Equal(t, test.countErr != nil || test.listErr != nil, err != nil)
			if test.found {
				assert.Equal(t, nvmeEcoBucket, locked.Name())
				locked.Unlock()
			} else {
				assert.Nil(t, locked)
			}
			// The lock must be free again in every case
			d.lockFlexvol(nvmeEcoBucket).Unlock()
		})
	}
}

func TestNVMeEconomy_EnsureFlexvolForNamespace_Denied(t *testing.T) {
	d, mockAPI := newNVMeEconomyDriverAndMockApi(t)
	d.denyNewFlexvols = true
	mockAPI.EXPECT().VolumeListByAttrs(ctx, gomock.Any()).Times(2).Return(nil, nil)

	_, _, err := d.ensureFlexvolForNamespace(ctx, &api.Volume{}, nvmeEcoSize, nil, &d.Config, d.physicalPools["pool1"])

	assert.ErrorContains(t, err, "new Flexvol creation not permitted")
}

func TestNVMeEconomy_DeleteBucketIfEmpty(t *testing.T) {
	other := api.NVMeNamespaces{nvmeEcoNamespace("test_pvc_2", nvmeEcoSize)}
	snapshot := api.NVMeNamespaces{nvmeEcoNamespace("test_pvc_1_snapshot_a", nvmeEcoSize)}
	growVol := nvmeEcoFlexvol(10 * nvmeEcoSize)
	growVol.AutosizeMode = api.VolumeAutosizeModeGrow

	tests := []struct {
		name          string
		namespaces    api.NVMeNamespaces
		listErr       error
		luns          api.Luns
		preDeleteVol  *api.Volume
		skipQueue     string
		expectedSize  uint64
		destroyed     bool
		expectedError bool
	}{
		{name: "Another volume remains", namespaces: other, expectedSize: addNamespaceMetadataBuffer(nvmeEcoSize)},
		{name: "A snapshot remains", namespaces: snapshot, expectedSize: addNamespaceMetadataBuffer(nvmeEcoSize)},
		{name: "Grow mode gives back only the deleted size", namespaces: other, preDeleteVol: growVol,
			expectedSize: 10*nvmeEcoSize - addNamespaceMetadataBuffer(nvmeEcoSize)},
		{name: "List fails", listErr: errors.New("failed"), expectedError: true},
		{name: "LUNs remain", luns: api.Luns{{Name: "lun0"}}},
		{name: "Empty", destroyed: true},
		{name: "Empty, skip recovery queue", destroyed: true, skipQueue: "true"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			d, mockAPI := newNVMeEconomyDriverAndMockApi(t)
			d.Config.SkipRecoveryQueue = test.skipQueue
			mockAPI.EXPECT().NVMeNamespaceList(ctx, nvmeEcoAll).MinTimes(1).Return(test.namespaces, test.listErr)
			mockAPI.EXPECT().VolumeInfo(ctx, nvmeEcoBucket).AnyTimes().Return(nvmeEcoFlexvol(10*nvmeEcoSize), nil)
			mockAPI.EXPECT().LunList(ctx, gomock.Any()).AnyTimes().Return(test.luns, nil)
			if test.expectedSize != 0 {
				mockAPI.EXPECT().VolumeSetSize(ctx, nvmeEcoBucket, strconv.FormatUint(test.expectedSize, 10)).Return(nil)
			}
			if test.destroyed {
				mockAPI.EXPECT().VolumeDestroy(ctx, nvmeEcoBucket, true, test.skipQueue == "true").Return(nil)
			}

			err := d.deleteBucketIfEmpty(ctx, nvmeEcoBucket, nvmeEcoSize, test.preDeleteVol)

			assert.Equal(t, test.expectedError, err != nil)
		})
	}
}

func TestNVMeEconomy_Destroy(t *testing.T) {
	other := nvmeEcoNamespace("test_pvc_2", nvmeEcoSize)
	ns := nvmeEcoNamespace(nvmeEcoVolume, nvmeEcoSize)
	otherSnapshot := nvmeEcoNamespace("test_pvc_2_snapshot_a", nvmeEcoSize)
	snapshot := nvmeEcoNamespace(nvmeEcoVolume+"_snapshot_a", nvmeEcoSize)

	tests := []struct {
		name       string
		internalID string
		namespaces api.NVMeNamespaces
		deleteErr  error
		deleted    []string
		remaining  int
		destroyed  bool
	}{
		{"Shared FlexVol is kept", nvmeEcoPath, api.NVMeNamespaces{ns, other}, nil, []string{ns.Name}, 1, false},
		{"Only this volume's snapshots are deleted", nvmeEcoPath,
			api.NVMeNamespaces{ns, snapshot, other, otherSnapshot}, nil, []string{snapshot.Name, ns.Name}, 2, false},
		{"Last volume", nvmeEcoPath, api.NVMeNamespaces{ns, snapshot}, nil, []string{snapshot.Name, ns.Name}, 0, true},
		{"Delete fails", nvmeEcoPath, api.NVMeNamespaces{ns}, errors.New("failed"), nil, 1, false},
		{"No internal ID", "", api.NVMeNamespaces{ns, other}, nil, []string{ns.Name}, 1, false},
		{"Malformed internal ID", "/lun/unknown/" + nvmeEcoVolume, api.NVMeNamespaces{ns, other}, nil,
			[]string{ns.Name}, 1, false},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			d, mockAPI := newNVMeEconomyDriverAndMockApi(t)
			namespaces := append(api.NVMeNamespaces{}, test.namespaces...)
			var deleted []string

			mockAPI.EXPECT().NVMeNamespaceList(ctx, gomock.Any()).AnyTimes().DoAndReturn(
				func(_ context.Context, pattern string) (api.NVMeNamespaces, error) {
					matches := make(api.NVMeNamespaces, 0)
					for _, namespace := range namespaces {
						if ok, _ := path.Match(pattern, namespace.Name); ok {
							matches = append(matches, namespace)
						}
					}
					return matches, nil
				})
			mockAPI.EXPECT().NVMeNamespaceDelete(ctx, gomock.Any(), false).MinTimes(1).DoAndReturn(
				func(_ context.Context, name string, _ bool) error {
					if test.deleteErr != nil {
						return test.deleteErr
					}
					deleted = append(deleted, name)
					namespaces = slices.DeleteFunc(namespaces, func(namespace *api.NVMeNamespace) bool {
						return namespace.Name == name
					})
					return nil
				})
			mockAPI.EXPECT().NVMeSubsystemGetByName(ctx, gomock.Any()).Return(nil, nil)
			mockAPI.EXPECT().NVMeGetSubsystemsForNamespace(ctx, ns.UUID).Return([]api.NVMeSubsystem{{UUID: "ss1"}}, nil)
			mockAPI.EXPECT().NVMeSubsystemRemoveNamespace(ctx, "ss1", ns.UUID).Return(nil)
			mockAPI.EXPECT().VolumeInfo(ctx, nvmeEcoBucket).AnyTimes().Return(nvmeEcoFlexvol(10*nvmeEcoSize), nil)
			mockAPI.EXPECT().VolumeSetSize(ctx, nvmeEcoBucket, gomock.Any()).AnyTimes().Return(nil)
			if test.destroyed {
				mockAPI.EXPECT().LunList(ctx, nvmeEcoAll).Return(nil, nil)
				mockAPI.EXPECT().VolumeDestroy(ctx, nvmeEcoBucket, true, false).Return(nil)
			}

			volConfig := nvmeEcoVolConfig()
			volConfig.InternalID = test.internalID
			err := d.Destroy(ctx, volConfig)

			assert.Equal(t, test.deleteErr != nil, err != nil)
			assert.Equal(t, test.deleted, deleted)
			assert.Len(t, namespaces, test.remaining)
		})
	}
}

func TestNVMeEconomy_Destroy_LeftoverFlexvol(t *testing.T) {
	d, mockAPI := newNVMeEconomyDriverAndMockApi(t)
	mockAPI.EXPECT().NVMeNamespaceList(ctx, nvmeEcoPath).Return(nil, nil)
	mockAPI.EXPECT().VolumeExists(ctx, nvmeEcoBucket).Return(true, nil)
	mockAPI.EXPECT().NVMeNamespaceList(ctx, nvmeEcoAll).Return(nil, nil)
	mockAPI.EXPECT().LunList(ctx, nvmeEcoAll).Return(nil, nil)
	mockAPI.EXPECT().VolumeDestroy(ctx, nvmeEcoBucket, true, false).Return(nil)

	assert.NoError(t, d.Destroy(ctx, nvmeEcoVolConfig()))
}

func TestNVMeEconomy_Destroy_AlreadyDeleted(t *testing.T) {
	d, mockAPI := newNVMeEconomyDriverAndMockApi(t)
	mockAPI.EXPECT().NVMeNamespaceList(ctx, nvmeEcoPath).Return(nil, nil)
	mockAPI.EXPECT().VolumeExists(ctx, nvmeEcoBucket).Return(false, nil)

	assert.NoError(t, d.Destroy(ctx, nvmeEcoVolConfig()))
}

func TestNVMeEconomy_Destroy_LUNFromOlderBackend(t *testing.T) {
	d, _ := newNVMeEconomyDriverAndMockApi(t)
	volConfig := nvmeEcoVolConfig()
	volConfig.InternalID = "/svm/svm/flexvol/trident_lun_pool_test_ABC/lun/" + nvmeEcoVolume

	assert.ErrorContains(t, d.Destroy(ctx, volConfig), "is a LUN")
}

func TestNVMeEconomy_UnmapNamespace(t *testing.T) {
	d, mockAPI := newNVMeEconomyDriverAndMockApi(t)
	mockAPI.EXPECT().NVMeGetSubsystemsForNamespace(ctx, "ns-uuid").Return(
		[]api.NVMeSubsystem{{UUID: "ss1"}, {UUID: "ss2"}}, nil)
	mockAPI.EXPECT().NVMeSubsystemRemoveNamespace(ctx, "ss1", "ns-uuid").Return(nil)
	mockAPI.EXPECT().NVMeSubsystemRemoveNamespace(ctx, "ss2", "ns-uuid").Return(errors.New("failed"))

	assert.Error(t, d.unmapNamespace(ctx, "ns-uuid"))
}

func TestNVMeEconomy_FindNamespace(t *testing.T) {
	d, mockAPI := newNVMeEconomyDriverAndMockApi(t)

	// A name that only ends with the requested name is a different namespace
	mockAPI.EXPECT().NVMeNamespaceList(ctx, nvmeEcoAnyPath).Return(
		api.NVMeNamespaces{nvmeEcoNamespace("other_"+nvmeEcoVolume, nvmeEcoSize)}, nil)
	ns, err := d.findNamespace(ctx, nvmeEcoVolume, "")
	assert.NoError(t, err)
	assert.Nil(t, ns)

	mockAPI.EXPECT().NVMeNamespaceList(ctx, nvmeEcoPath).Return(
		api.NVMeNamespaces{nvmeEcoNamespace(nvmeEcoVolume, nvmeEcoSize)}, nil)
	ns, err = d.findNamespace(ctx, nvmeEcoVolume, nvmeEcoPath)
	assert.NoError(t, err)
	assert.Equal(t, nvmeEcoBucket, ns.VolumeName)
}

func TestNVMeEconomy_Get(t *testing.T) {
	d, mockAPI := newNVMeEconomyDriverAndMockApi(t)

	mockAPI.EXPECT().NVMeNamespaceList(ctx, nvmeEcoPath).Return(
		api.NVMeNamespaces{nvmeEcoNamespace(nvmeEcoVolume, nvmeEcoSize)}, nil)
	assert.NoError(t, d.Get(ctx, nvmeEcoVolConfig()))

	mockAPI.EXPECT().NVMeNamespaceList(ctx, nvmeEcoPath).Return(nil, nil)
	assert.True(t, errors.IsNotFoundError(d.Get(ctx, nvmeEcoVolConfig())))

	mockAPI.EXPECT().NVMeNamespaceList(ctx, nvmeEcoPath).Return(nil, errors.New("failed"))
	err := d.Get(ctx, nvmeEcoVolConfig())
	assert.Error(t, err)
	assert.False(t, errors.IsNotFoundError(err))
}

func TestNVMeEconomy_Resize(t *testing.T) {
	tests := []struct {
		name          string
		requested     uint64
		poolLimit     string
		resized       bool
		expectedSize  uint64
		expectedError string
	}{
		{"Grow", 4 * nvmeEcoSize, "", true, 4 * nvmeEcoSize, ""},
		{"Same size", nvmeEcoSize, "", false, nvmeEcoSize, ""},
		{"Shrink", nvmeEcoSize / 2, "", false, nvmeEcoSize, "less than existing volume size"},
		{"Pool limit", 4 * nvmeEcoSize, "5Gi", false, nvmeEcoSize, "would exceed the pool size limit"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			d, mockAPI := newNVMeEconomyDriverAndMockApi(t)
			d.Config.LimitVolumePoolSize = test.poolLimit
			volConfig := nvmeEcoVolConfig()
			ns := nvmeEcoNamespace(nvmeEcoVolume, nvmeEcoSize)
			other := nvmeEcoNamespace("test_pvc_2", nvmeEcoSize)

			mockAPI.EXPECT().NVMeNamespaceList(ctx, nvmeEcoPath).Times(2).Return(api.NVMeNamespaces{ns}, nil)
			mockAPI.EXPECT().NVMeNamespaceList(ctx, nvmeEcoAll).AnyTimes().Return(api.NVMeNamespaces{ns, other}, nil)
			mockAPI.EXPECT().VolumeInfo(ctx, nvmeEcoBucket).AnyTimes().Return(nvmeEcoFlexvol(2*nvmeEcoSize), nil)
			if test.resized {
				flexvolSize := addNamespaceMetadataBuffer(2*nvmeEcoSize) + addNamespaceMetadataBuffer(3*nvmeEcoSize)
				gomock.InOrder(
					mockAPI.EXPECT().VolumeSetSize(ctx, nvmeEcoBucket, strconv.FormatUint(flexvolSize, 10)).Return(nil),
					mockAPI.EXPECT().NVMeNamespaceSetSize(ctx, ns.UUID, int64(test.requested)).Return(nil),
				)
			}

			err := d.Resize(ctx, volConfig, test.requested)

			if test.expectedError != "" {
				assert.ErrorContains(t, err, test.expectedError)
			} else {
				assert.NoError(t, err)
			}
			assert.Equal(t, strconv.FormatUint(test.expectedSize, 10), volConfig.Size)
		})
	}
}

func TestNVMeEconomy_Resize_NotFound(t *testing.T) {
	d, mockAPI := newNVMeEconomyDriverAndMockApi(t)
	mockAPI.EXPECT().NVMeNamespaceList(ctx, nvmeEcoPath).Return(nil, nil)

	assert.True(t, errors.IsNotFoundError(d.Resize(ctx, nvmeEcoVolConfig(), 2*nvmeEcoSize)))
}

func TestNVMeEconomy_Import(t *testing.T) {
	tests := []struct {
		name          string
		originalName  string
		notManaged    bool
		noRename      bool
		mapped        bool
		state         string
		renamed       bool
		expectedError string
	}{
		{name: "Managed, pool FlexVol", originalName: nvmeEcoBucket + "/my-ns"},
		{name: "Managed, other FlexVol", originalName: "vol1/my-ns", renamed: true},
		{name: "Managed without rename, other FlexVol", originalName: "vol1/my-ns", noRename: true,
			expectedError: "named incorrectly"},
		{name: "Not managed, pool FlexVol", originalName: nvmeEcoBucket + "/my-ns", notManaged: true},
		{name: "Not managed, other FlexVol", originalName: "vol1/my-ns", notManaged: true,
			expectedError: "named incorrectly"},
		{name: "Mapped", originalName: nvmeEcoBucket + "/my-ns", mapped: true, expectedError: "is mapped"},
		{name: "Offline", originalName: nvmeEcoBucket + "/my-ns", state: "offline", expectedError: "not online"},
		{name: "No namespace name", originalName: "vol1", expectedError: "not a valid import"},
		{name: "Qtree", originalName: "vol1/qtree1/my-ns", expectedError: "not a valid import"},
		{name: "Snapshot", originalName: nvmeEcoBucket + "/x_snapshot_y", expectedError: "reserved for snapshots"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			d, mockAPI := newNVMeEconomyDriverAndMockApi(t)
			volConfig := nvmeEcoVolConfig()
			volConfig.InternalID = ""
			volConfig.ImportNotManaged = test.notManaged
			volConfig.ImportNoRename = test.noRename

			ns := nvmeEcoNamespace("my-ns", nvmeEcoSize)
			ns.Name = "/vol/" + test.originalName
			if test.state != "" {
				ns.State = test.state
			}
			var subsystems []api.NVMeSubsystem
			if test.mapped {
				subsystems = append(subsystems, api.NVMeSubsystem{UUID: "ss1"})
			}
			mockAPI.EXPECT().VolumeInfo(ctx, gomock.Any()).AnyTimes().Return(nvmeEcoFlexvol(nvmeEcoSize), nil)
			mockAPI.EXPECT().NVMeNamespaceGetByName(gomock.Any(), ns.Name).AnyTimes().Return(ns, nil)
			mockAPI.EXPECT().NVMeGetSubsystemsForNamespace(ctx, ns.UUID).AnyTimes().Return(subsystems, nil)
			newFlexvol := nvmeEcoBucket
			if test.renamed {
				mockAPI.EXPECT().VolumeRename(ctx, "vol1", gomock.Any()).DoAndReturn(
					func(_ context.Context, _, name string) error {
						newFlexvol = name
						return nil
					})
			}

			err := d.Import(ctx, volConfig, test.originalName)

			if test.expectedError != "" {
				assert.ErrorContains(t, err, test.expectedError)
				return
			}
			assert.NoError(t, err)
			assert.Contains(t, newFlexvol, nvmeEcoPrefix)
			assert.Equal(t, "my-ns", volConfig.InternalName)
			assert.Equal(t, createNamespacePath(newFlexvol, "my-ns"), volConfig.InternalID)
			assert.Equal(t, ns.UUID, volConfig.AccessInfo.NVMeNamespaceUUID)
			assert.Empty(t, volConfig.BackendVolumeID)
		})
	}
}

func TestNVMeEconomy_GetVolumeForImport(t *testing.T) {
	d, mockAPI := newNVMeEconomyDriverAndMockApi(t)
	mockAPI.EXPECT().VolumeInfo(ctx, nvmeEcoBucket).Return(nvmeEcoFlexvol(nvmeEcoSize), nil)
	mockAPI.EXPECT().NVMeNamespaceGetByName(gomock.Any(), nvmeEcoPath).Return(
		nvmeEcoNamespace(nvmeEcoVolume, nvmeEcoSize), nil)

	external, err := d.GetVolumeForImport(ctx, nvmeEcoBucket+"/"+nvmeEcoVolume)
	assert.NoError(t, err)
	assert.Equal(t, "pvc_1", external.Config.Name)
	assert.Equal(t, nvmeEcoVolume, external.Config.InternalName)
	assert.Equal(t, nvmeEcoPath, external.Config.InternalID)

	_, err = d.GetVolumeForImport(ctx, nvmeEcoBucket)
	assert.Error(t, err)
}

func TestNVMeEconomy_GetVolumeExternalWrappers(t *testing.T) {
	d, mockAPI := newNVMeEconomyDriverAndMockApi(t)
	mockAPI.EXPECT().VolumeListByPrefix(ctx, nvmeEcoPrefix).Return(api.Volumes{nvmeEcoFlexvol(nvmeEcoSize)}, nil)
	mockAPI.EXPECT().NVMeNamespaceList(ctx, "/vol/"+nvmeEcoPrefix+"*/*").Return(api.NVMeNamespaces{
		nvmeEcoNamespace(nvmeEcoVolume, nvmeEcoSize),
		nvmeEcoNamespace(nvmeEcoVolume+"_snapshot_a", nvmeEcoSize),
		{Name: "/vol/unknown/test_pvc_3", VolumeName: "unknown"},
	}, nil)

	channel := make(chan *storage.VolumeExternalWrapper, 3)
	d.GetVolumeExternalWrappers(ctx, channel)

	names := make([]string, 0)
	for wrapper := range channel {
		assert.NoError(t, wrapper.Error)
		names = append(names, wrapper.Volume.Config.InternalName)
	}
	assert.Equal(t, []string{nvmeEcoVolume}, names)
}

func TestNVMeEconomy_GetUpdateType(t *testing.T) {
	d, mockAPI := newNVMeEconomyDriverAndMockApi(t)
	mockAPI.EXPECT().GetSVMUUID().AnyTimes().Return("svm-uuid")

	// Changing sanType on an existing backend is not allowed
	assert.True(t, d.GetUpdateType(ctx, &SANEconomyStorageDriver{}).Contains(storage.InvalidUpdate))
	assert.True(t, (&SANEconomyStorageDriver{}).GetUpdateType(ctx, d).Contains(storage.InvalidUpdate))

	orig := newNVMeEconomyDriver(mockAPI)
	assert.True(t, d.GetUpdateType(ctx, orig).IsEmpty())

	orig.Config.Password = "other"
	orig.Config.StoragePrefix = new("other_")
	bitmap := d.GetUpdateType(ctx, orig)
	assert.True(t, bitmap.Contains(storage.PasswordChange))
	assert.True(t, bitmap.Contains(storage.PrefixChange))
}

func TestNVMeEconomy_String(t *testing.T) {
	d, _ := newNVMeEconomyDriverAndMockApi(t)
	assert.NotContains(t, d.String(), "password1!")
	assert.NotContains(t, d.GoString(), "password1!")
}
