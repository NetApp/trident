// Copyright 2026 NetApp, Inc. All Rights Reserved.

package ontap

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	tridentconfig "github.com/netapp/trident/config"
	mockapi "github.com/netapp/trident/mocks/mock_storage_drivers/mock_ontap"
	"github.com/netapp/trident/storage"
	sa "github.com/netapp/trident/storage_attribute"
	drivers "github.com/netapp/trident/storage_drivers"
	"github.com/netapp/trident/storage_drivers/ontap/api"
	"github.com/netapp/trident/utils/errors"
	"github.com/netapp/trident/utils/filesystem"
	"github.com/netapp/trident/utils/models"
)

const (
	ecoPubTridentUUID = "11111111-2222-3333-4444-555555555555"
	ecoPubSubsystem   = "node1_" + ecoPubTridentUUID
)

func newSANEcoNVMePublishDriver(t *testing.T) (*NVMeEconomyStorageDriver, *mockapi.MockOntapAPI) {
	driver, mockAPI := newNVMeEconomyDriverAndMockApi(t)
	driver.ips = []string{"10.0.0.1", "10.0.0.2"}
	return driver, mockAPI
}

// newSANEcoNVMePublishVolume returns the config of a volume whose namespace is in the shared FlexVol.
func newSANEcoNVMePublishVolume(id string) *storage.VolumeConfig {
	volConfig := &storage.VolumeConfig{
		Name:          "pvc-" + id,
		InternalName:  "test_pvc_" + id,
		FileSystem:    filesystem.Ext4,
		FormatOptions: "-E nodiscard",
	}
	volConfig.AccessInfo.NVMeNamespaceUUID = "ns-uuid-" + id
	return volConfig
}

func newSANEcoNVMePublishInfo(node string) *models.VolumePublishInfo {
	return &models.VolumePublishInfo{HostName: node, HostNQN: "nqn." + node, TridentUUID: ecoPubTridentUUID}
}

// expectSANEcoNamespaces makes the namespaces of the given volumes exist in the shared, writable FlexVol.
func expectSANEcoNamespaces(mockAPI *mockapi.MockOntapAPI, volConfigs ...*storage.VolumeConfig) {
	namespaces := make(api.NVMeNamespaces, 0, len(volConfigs))
	for _, volConfig := range volConfigs {
		namespaces = append(namespaces, &api.NVMeNamespace{
			Name:       createNamespacePath(nvmeEcoBucket, volConfig.InternalName),
			VolumeName: nvmeEcoBucket,
			UUID:       volConfig.AccessInfo.NVMeNamespaceUUID,
			Comment:    `{"nsAttribute":{"com.netapp.ndvp.fstype":"xfs","LUKS":"false"}}`,
		})
	}
	mockAPI.EXPECT().NVMeNamespaceList(gomock.Any(), gomock.Any()).Return(namespaces, nil).AnyTimes()
	mockAPI.EXPECT().VolumeInfo(gomock.Any(), nvmeEcoBucket).Return(&api.Volume{AccessType: VolTypeRW}, nil).AnyTimes()
}

func TestSANEcoNVMe_Publish(t *testing.T) {
	ownSubsystem := getNamespaceSpecificSubsystemName("test_pvc_1", "pvc-1")
	superSubsystem := fmt.Sprintf("%s%s_1", superSubsystemNamePrefix, ecoPubTridentUUID)

	tests := []struct {
		name          string
		fileSystem    string
		alternate     bool
		setupMocks    func(mockAPI *mockapi.MockOntapAPI)
		wantSubsystem string
		wantComment   string
		wantOptions   string
	}{
		{
			name:          "filesystem volume uses the per-node subsystem",
			fileSystem:    filesystem.Ext4,
			setupMocks:    func(*mockapi.MockOntapAPI) {},
			wantSubsystem: ecoPubSubsystem,
			wantComment:   ecoPubSubsystem,
		},
		{
			name:          "xfs volume is mounted with nouuid",
			fileSystem:    filesystem.Xfs,
			setupMocks:    func(*mockapi.MockOntapAPI) {},
			wantSubsystem: ecoPubSubsystem,
			wantComment:   ecoPubSubsystem,
			wantOptions:   drivers.MountOptionNoUUID,
		},
		{
			name:       "raw volume uses a super subsystem",
			fileSystem: filesystem.Raw,
			setupMocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().NVMeSubsystemGetByName(gomock.Any(), ownSubsystem).Return(nil, nil)
				mockAPI.EXPECT().NVMeGetSubsystemsForNamespace(gomock.Any(), "ns-uuid-1").Return(nil, nil)
				mockAPI.EXPECT().NVMeSubsystemList(gomock.Any(), gomock.Any()).Return(nil, nil)
			},
			wantSubsystem: superSubsystem,
			wantComment:   superSubsystem,
		},
		{
			name:       "raw volume stays in its existing per-volume subsystem",
			fileSystem: filesystem.Raw,
			setupMocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().NVMeSubsystemGetByName(gomock.Any(), ownSubsystem).Return(
					&api.NVMeSubsystem{Name: ownSubsystem}, nil)
			},
			wantSubsystem: ownSubsystem,
			wantComment:   ownSubsystem,
		},
		{
			name:       "alternate mapping uses a subsystem per namespace, not per FlexVol",
			fileSystem: filesystem.Ext4,
			alternate:  true,
			setupMocks: func(mockAPI *mockapi.MockOntapAPI) {
				mockAPI.EXPECT().NVMeGetSubsystemsForNamespace(gomock.Any(), "ns-uuid-1").Return(nil, nil)
			},
			wantSubsystem: ownSubsystem,
			wantComment:   "pvc-1",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			driver, mockAPI := newSANEcoNVMePublishDriver(t)
			driver.alternateNVMeSubsystemMapping = tt.alternate
			volConfig := newSANEcoNVMePublishVolume("1")
			volConfig.FileSystem = tt.fileSystem
			volConfig.LUKSEncryption = "true"
			publishInfo := newSANEcoNVMePublishInfo("node1")

			expectSANEcoNamespaces(mockAPI, volConfig)
			tt.setupMocks(mockAPI)
			mockAPI.EXPECT().NVMeSubsystemCreate(gomock.Any(), tt.wantSubsystem, tt.wantComment).Return(
				&api.NVMeSubsystem{Name: tt.wantSubsystem, UUID: "ss-uuid", NQN: "nqn.ss"}, nil)
			mockAPI.EXPECT().NVMeAddHostToSubsystem(gomock.Any(), "nqn.node1", "ss-uuid").Return(nil)
			mockAPI.EXPECT().NVMeEnsureNamespaceMapped(gomock.Any(), "ss-uuid", "ns-uuid-1").Return(nil)

			err := driver.Publish(context.Background(), volConfig, publishInfo)

			require.NoError(t, err)
			assert.Equal(t, sa.NVMe, publishInfo.SANType)
			assert.Equal(t, "nqn.ss", publishInfo.NVMeSubsystemNQN)
			assert.Equal(t, "ns-uuid-1", publishInfo.NVMeNamespaceUUID)
			assert.Equal(t, []string{"10.0.0.1", "10.0.0.2"}, publishInfo.NVMeTargetIPs)
			assert.Equal(t, tt.fileSystem, publishInfo.FilesystemType)
			assert.Equal(t, "true", publishInfo.LUKSEncryption)
			assert.Equal(t, "-E nodiscard", publishInfo.FormatOptions)
			assert.Equal(t, tt.wantOptions, publishInfo.MountOptions)
			assert.Equal(t, publishInfo.VolumeAccessInfo, volConfig.AccessInfo)
		})
	}
}

// TestSANEcoNVMe_Publish_UsesReportedNamespaceUUID verifies that a stale UUID on the volume config, such as one copied
// from a clone source, never maps another namespace of the shared FlexVol.
func TestSANEcoNVMe_Publish_UsesReportedNamespaceUUID(t *testing.T) {
	driver, mockAPI := newSANEcoNVMePublishDriver(t)
	source, clone := newSANEcoNVMePublishVolume("1"), newSANEcoNVMePublishVolume("2")
	expectSANEcoNamespaces(mockAPI, source, clone)
	clone.AccessInfo.NVMeNamespaceUUID = source.AccessInfo.NVMeNamespaceUUID
	mockAPI.EXPECT().NVMeSubsystemCreate(gomock.Any(), ecoPubSubsystem, ecoPubSubsystem).Return(
		&api.NVMeSubsystem{UUID: "ss-uuid"}, nil)
	mockAPI.EXPECT().NVMeAddHostToSubsystem(gomock.Any(), "nqn.node1", "ss-uuid").Return(nil)
	mockAPI.EXPECT().NVMeEnsureNamespaceMapped(gomock.Any(), "ss-uuid", "ns-uuid-2").Return(nil)

	require.NoError(t, driver.Publish(context.Background(), clone, newSANEcoNVMePublishInfo("node1")))
	assert.Equal(t, "ns-uuid-2", clone.AccessInfo.NVMeNamespaceUUID)
}

func TestSANEcoNVMe_Publish_Docker(t *testing.T) {
	originalContext := tridentconfig.CurrentDriverContext
	defer func() { tridentconfig.CurrentDriverContext = originalContext }()
	tridentconfig.CurrentDriverContext = tridentconfig.ContextDocker

	driver, mockAPI := newSANEcoNVMePublishDriver(t)
	driver.Config.DriverContext = tridentconfig.ContextDocker
	volConfig := newSANEcoNVMePublishVolume("1")
	volConfig.FileSystem = ""
	publishInfo := newSANEcoNVMePublishInfo("node1")

	expectSANEcoNamespaces(mockAPI, volConfig)
	mockAPI.EXPECT().NVMeSubsystemCreate(gomock.Any(), "test__subsystem", "test__subsystem").Return(
		&api.NVMeSubsystem{UUID: "ss-uuid"}, nil)
	mockAPI.EXPECT().NVMeAddHostToSubsystem(gomock.Any(), "nqn.node1", "ss-uuid").Return(nil)
	mockAPI.EXPECT().NVMeEnsureNamespaceMapped(gomock.Any(), "ss-uuid", "ns-uuid-1").Return(nil)

	require.NoError(t, driver.Publish(context.Background(), volConfig, publishInfo))
	assert.Equal(t, filesystem.Xfs, publishInfo.FilesystemType)
	assert.Equal(t, "false", publishInfo.LUKSEncryption)
}

func TestSANEcoNVMe_Publish_Errors(t *testing.T) {
	apiErr := errors.New("api error")
	subsystem := &api.NVMeSubsystem{UUID: "ss-uuid"}

	tests := []struct {
		name       string
		setup      func(volConfig *storage.VolumeConfig, publishInfo *models.VolumePublishInfo)
		setupMocks func(mockAPI *mockapi.MockOntapAPI, volConfig *storage.VolumeConfig)
		notFound   bool
	}{
		{
			name: "namespace lookup fails",
			setupMocks: func(mockAPI *mockapi.MockOntapAPI, _ *storage.VolumeConfig) {
				mockAPI.EXPECT().NVMeNamespaceList(gomock.Any(), gomock.Any()).Return(nil, apiErr)
			},
		},
		{
			name: "namespace does not exist",
			setupMocks: func(mockAPI *mockapi.MockOntapAPI, _ *storage.VolumeConfig) {
				mockAPI.EXPECT().NVMeNamespaceList(gomock.Any(), gomock.Any()).Return(nil, nil)
			},
			notFound: true,
		},
		{
			name: "shared FlexVol lookup fails",
			setupMocks: func(mockAPI *mockapi.MockOntapAPI, volConfig *storage.VolumeConfig) {
				mockAPI.EXPECT().VolumeInfo(gomock.Any(), nvmeEcoBucket).Return(nil, apiErr)
				expectSANEcoNamespaces(mockAPI, volConfig)
			},
		},
		{
			name: "shared FlexVol is a mirror destination",
			setupMocks: func(mockAPI *mockapi.MockOntapAPI, volConfig *storage.VolumeConfig) {
				mockAPI.EXPECT().VolumeInfo(gomock.Any(), nvmeEcoBucket).Return(&api.Volume{AccessType: VolTypeDP}, nil)
				expectSANEcoNamespaces(mockAPI, volConfig)
			},
		},
		{
			name: "host NQN is unknown",
			setup: func(_ *storage.VolumeConfig, publishInfo *models.VolumePublishInfo) {
				publishInfo.HostNQN = ""
			},
			setupMocks: func(mockAPI *mockapi.MockOntapAPI, volConfig *storage.VolumeConfig) {
				expectSANEcoNamespaces(mockAPI, volConfig)
			},
		},
		{
			name: "subsystem create fails",
			setupMocks: func(mockAPI *mockapi.MockOntapAPI, volConfig *storage.VolumeConfig) {
				expectSANEcoNamespaces(mockAPI, volConfig)
				mockAPI.EXPECT().NVMeSubsystemCreate(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, apiErr)
			},
		},
		{
			name: "subsystem create returns nothing",
			setupMocks: func(mockAPI *mockapi.MockOntapAPI, volConfig *storage.VolumeConfig) {
				expectSANEcoNamespaces(mockAPI, volConfig)
				mockAPI.EXPECT().NVMeSubsystemCreate(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil)
			},
		},
		{
			name: "adding the host fails",
			setupMocks: func(mockAPI *mockapi.MockOntapAPI, volConfig *storage.VolumeConfig) {
				expectSANEcoNamespaces(mockAPI, volConfig)
				mockAPI.EXPECT().NVMeSubsystemCreate(gomock.Any(), gomock.Any(), gomock.Any()).Return(subsystem, nil)
				mockAPI.EXPECT().NVMeAddHostToSubsystem(gomock.Any(), gomock.Any(), "ss-uuid").Return(apiErr)
			},
		},
		{
			name: "mapping the namespace fails",
			setupMocks: func(mockAPI *mockapi.MockOntapAPI, volConfig *storage.VolumeConfig) {
				expectSANEcoNamespaces(mockAPI, volConfig)
				mockAPI.EXPECT().NVMeSubsystemCreate(gomock.Any(), gomock.Any(), gomock.Any()).Return(subsystem, nil)
				mockAPI.EXPECT().NVMeAddHostToSubsystem(gomock.Any(), gomock.Any(), "ss-uuid").Return(nil)
				mockAPI.EXPECT().NVMeEnsureNamespaceMapped(gomock.Any(), "ss-uuid", gomock.Any()).Return(apiErr)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			driver, mockAPI := newSANEcoNVMePublishDriver(t)
			volConfig := newSANEcoNVMePublishVolume("1")
			publishInfo := newSANEcoNVMePublishInfo("node1")
			if tt.setup != nil {
				tt.setup(volConfig, publishInfo)
			}
			tt.setupMocks(mockAPI, volConfig)

			err := driver.Publish(context.Background(), volConfig, publishInfo)

			require.Error(t, err)
			assert.Equal(t, tt.notFound, errors.IsNotFoundError(err))
			assert.Empty(t, volConfig.AccessInfo.NVMeSubsystemUUID)
		})
	}
}

// ecoSubsystem is an in-memory ONTAP subsystem, for tests that check what is left after a series of calls.
type ecoSubsystem struct {
	mutex      sync.Mutex
	exists     bool
	hosts      []string
	namespaces []string
}

// newFakeSubsystemAPI backs the subsystem calls of a mock API with a single in-memory subsystem.
func newFakeSubsystemAPI(mockAPI *mockapi.MockOntapAPI) *ecoSubsystem {
	ss := &ecoSubsystem{}
	remove := func(list []string, item string) []string {
		return slices.DeleteFunc(slices.Clone(list), func(s string) bool { return s == item })
	}

	mockAPI.EXPECT().NVMeSubsystemCreate(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, name, _ string) (*api.NVMeSubsystem, error) {
			ss.mutex.Lock()
			defer ss.mutex.Unlock()
			ss.exists = true
			return &api.NVMeSubsystem{Name: name, UUID: "ss-uuid", NQN: "nqn.ss"}, nil
		}).AnyTimes()
	mockAPI.EXPECT().NVMeAddHostToSubsystem(gomock.Any(), gomock.Any(), "ss-uuid").DoAndReturn(
		func(_ context.Context, hostNQN, _ string) error {
			ss.mutex.Lock()
			defer ss.mutex.Unlock()
			if !ss.exists {
				return errors.NotFoundError("subsystem not found")
			}
			ss.hosts = append(remove(ss.hosts, hostNQN), hostNQN)
			return nil
		}).AnyTimes()
	mockAPI.EXPECT().NVMeEnsureNamespaceMapped(gomock.Any(), "ss-uuid", gomock.Any()).DoAndReturn(
		func(_ context.Context, _, nsUUID string) error {
			ss.mutex.Lock()
			defer ss.mutex.Unlock()
			ss.namespaces = append(remove(ss.namespaces, nsUUID), nsUUID)
			return nil
		}).AnyTimes()
	mockAPI.EXPECT().NVMeGetHostsOfSubsystem(gomock.Any(), "ss-uuid").DoAndReturn(
		func(context.Context, string) ([]*api.NvmeSubsystemHost, error) {
			ss.mutex.Lock()
			defer ss.mutex.Unlock()
			if !ss.exists {
				return nil, errors.NotFoundError("subsystem not found")
			}
			hosts := make([]*api.NvmeSubsystemHost, 0, len(ss.hosts))
			for _, host := range ss.hosts {
				hosts = append(hosts, &api.NvmeSubsystemHost{NQN: host})
			}
			return hosts, nil
		}).AnyTimes()
	mockAPI.EXPECT().NVMeGetNamespaceUUIDsForSubsystem(gomock.Any(), "ss-uuid").DoAndReturn(
		func(context.Context, string) ([]string, error) {
			ss.mutex.Lock()
			defer ss.mutex.Unlock()
			return slices.Clone(ss.namespaces), nil
		}).AnyTimes()
	mockAPI.EXPECT().NVMeRemoveHostFromSubsystem(gomock.Any(), gomock.Any(), "ss-uuid").DoAndReturn(
		func(_ context.Context, hostNQN, _ string) error {
			ss.mutex.Lock()
			defer ss.mutex.Unlock()
			ss.hosts = remove(ss.hosts, hostNQN)
			return nil
		}).AnyTimes()
	mockAPI.EXPECT().NVMeIsNamespaceMapped(gomock.Any(), "ss-uuid", gomock.Any()).DoAndReturn(
		func(_ context.Context, _, nsUUID string) (bool, error) {
			ss.mutex.Lock()
			defer ss.mutex.Unlock()
			return slices.Contains(ss.namespaces, nsUUID), nil
		}).AnyTimes()
	mockAPI.EXPECT().NVMeSubsystemRemoveNamespace(gomock.Any(), "ss-uuid", gomock.Any()).DoAndReturn(
		func(_ context.Context, _, nsUUID string) error {
			ss.mutex.Lock()
			defer ss.mutex.Unlock()
			ss.namespaces = remove(ss.namespaces, nsUUID)
			return nil
		}).AnyTimes()
	mockAPI.EXPECT().NVMeSubsystemGetNamespaceCount(gomock.Any(), "ss-uuid").DoAndReturn(
		func(context.Context, string) (int64, error) {
			ss.mutex.Lock()
			defer ss.mutex.Unlock()
			return int64(len(ss.namespaces)), nil
		}).AnyTimes()
	mockAPI.EXPECT().NVMeSubsystemDelete(gomock.Any(), "ss-uuid").DoAndReturn(
		func(context.Context, string) error {
			ss.mutex.Lock()
			defer ss.mutex.Unlock()
			ss.exists, ss.hosts = false, nil
			return nil
		}).AnyTimes()
	return ss
}

// TestSANEcoNVMe_Unpublish_SharedFlexvol verifies that unpublishing one namespace leaves the other namespaces of its
// FlexVol mapped and reachable, and that the last one removes the subsystem. The mock fails on any FlexVol call.
func TestSANEcoNVMe_Unpublish_SharedFlexvol(t *testing.T) {
	ctx := context.Background()
	driver, mockAPI := newSANEcoNVMePublishDriver(t)
	ss := newFakeSubsystemAPI(mockAPI)
	vol1, vol2 := newSANEcoNVMePublishVolume("1"), newSANEcoNVMePublishVolume("2")
	expectSANEcoNamespaces(mockAPI, vol1, vol2)
	require.NoError(t, driver.Publish(ctx, vol1, newSANEcoNVMePublishInfo("node1")))
	require.NoError(t, driver.Publish(ctx, vol2, newSANEcoNVMePublishInfo("node1")))

	publishInfo := newSANEcoNVMePublishInfo("node1")
	publishInfo.HostNVMeNamespaceUUIDs = []string{"ns-uuid-2"}
	require.NoError(t, driver.Unpublish(ctx, vol1, publishInfo))

	assert.Equal(t, []string{"nqn.node1"}, ss.hosts)
	assert.Equal(t, []string{"ns-uuid-2"}, ss.namespaces)
	assert.Empty(t, vol1.AccessInfo.NVMeSubsystemUUID)
	assert.Equal(t, "ns-uuid-1", vol1.AccessInfo.NVMeNamespaceUUID)
	assert.Equal(t, "ss-uuid", vol2.AccessInfo.NVMeSubsystemUUID)

	// A repeated unpublish must stay successful and must not touch the other namespace.
	mockAPI.EXPECT().NVMeGetSubsystemsForNamespace(gomock.Any(), "ns-uuid-1").Return(nil, nil)
	require.NoError(t, driver.Unpublish(ctx, vol1, publishInfo))
	assert.Equal(t, []string{"ns-uuid-2"}, ss.namespaces)

	require.NoError(t, driver.Unpublish(ctx, vol2, newSANEcoNVMePublishInfo("node1")))
	assert.False(t, ss.exists)
}

// TestSANEcoNVMe_Unpublish_ConcurrentPublish covers a volume that is published to a host after the core listed the
// host's publications for the unpublish of another volume. The host must keep its access to the new volume.
func TestSANEcoNVMe_Unpublish_ConcurrentPublish(t *testing.T) {
	ctx := context.Background()
	driver, mockAPI := newSANEcoNVMePublishDriver(t)
	ss := newFakeSubsystemAPI(mockAPI)
	vol1, vol2 := newSANEcoNVMePublishVolume("1"), newSANEcoNVMePublishVolume("2")
	expectSANEcoNamespaces(mockAPI, vol1, vol2)
	require.NoError(t, driver.Publish(ctx, vol1, newSANEcoNVMePublishInfo("node1")))

	// The core lists the publications of node1 for the unpublish of volume 1. Volume 2 is not in the list yet.
	publishInfo := newSANEcoNVMePublishInfo("node1")
	publishInfo.HostNVMeNamespaceUUIDs = []string{}

	require.NoError(t, driver.Publish(ctx, vol2, newSANEcoNVMePublishInfo("node1")))
	require.NoError(t, driver.Unpublish(ctx, vol1, publishInfo))

	assert.Equal(t, []string{"nqn.node1"}, ss.hosts)
	assert.Equal(t, []string{"ns-uuid-2"}, ss.namespaces)

	require.NoError(t, driver.Unpublish(ctx, vol2, newSANEcoNVMePublishInfo("node1")))
	assert.False(t, ss.exists)
}

// TestSANEcoNVMe_Publish_Parallel publishes and unpublishes many namespaces of one FlexVol on one host at once.
func TestSANEcoNVMe_Publish_Parallel(t *testing.T) {
	const volumes = 40
	ctx := context.Background()
	driver, mockAPI := newSANEcoNVMePublishDriver(t)
	ss := newFakeSubsystemAPI(mockAPI)
	volConfigs := make([]*storage.VolumeConfig, 0, volumes)
	for i := range volumes {
		volConfigs = append(volConfigs, newSANEcoNVMePublishVolume(fmt.Sprint(i)))
	}
	expectSANEcoNamespaces(mockAPI, volConfigs...)

	// An extra volume stays published, so that the subsystem is never empty.
	require.NoError(t, driver.Publish(ctx, volConfigs[0], newSANEcoNVMePublishInfo("node1")))

	var wg sync.WaitGroup
	for i := 1; i < volumes; i++ {
		wg.Go(func() {
			volConfig := volConfigs[i]
			assert.NoError(t, driver.Publish(ctx, volConfig, newSANEcoNVMePublishInfo("node1")))
			if i%2 == 0 {
				assert.NoError(t, driver.Unpublish(ctx, volConfig, newSANEcoNVMePublishInfo("node1")))
			}
		})
	}
	wg.Wait()

	assert.Equal(t, []string{"nqn.node1"}, ss.hosts)
	assert.Len(t, ss.namespaces, volumes/2+1)
	for i := 1; i < volumes; i += 2 {
		assert.Contains(t, ss.namespaces, fmt.Sprintf("ns-uuid-%d", i))
	}
}

// TestNVMe_Unpublish_ConcurrentPublish covers the same case when the new volume belongs to an ontap-san backend on the
// same SVM. Both drivers use the same per-node subsystem.
func TestNVMe_Unpublish_ConcurrentPublish(t *testing.T) {
	ctx := context.Background()
	driver, mockAPI := newSANEcoNVMePublishDriver(t)
	ss := newFakeSubsystemAPI(mockAPI)
	sanDriver := newNVMeDriver(mockAPI, nil, nil)
	vol1, vol2 := newSANEcoNVMePublishVolume("1"), newSANEcoNVMePublishVolume("2")
	expectSANEcoNamespaces(mockAPI, vol1)
	mockAPI.EXPECT().VolumeInfo(gomock.Any(), vol2.InternalName).Return(&api.Volume{AccessType: VolTypeRW}, nil)
	require.NoError(t, driver.Publish(ctx, vol1, newSANEcoNVMePublishInfo("node1")))

	require.NoError(t, sanDriver.Publish(ctx, vol2, newSANEcoNVMePublishInfo("node1")))
	require.NoError(t, driver.Unpublish(ctx, vol1, newSANEcoNVMePublishInfo("node1")))

	assert.Equal(t, []string{"nqn.node1"}, ss.hosts)
	assert.Equal(t, []string{"ns-uuid-2"}, ss.namespaces)

	require.NoError(t, sanDriver.Unpublish(ctx, vol2, newSANEcoNVMePublishInfo("node1")))
	assert.False(t, ss.exists)
}

// TestSANEcoNVMe_Unpublish_ForgetsPublication covers an unpublish that finds the namespace mapped nowhere.
func TestSANEcoNVMe_Unpublish_ForgetsPublication(t *testing.T) {
	driver, mockAPI := newSANEcoNVMePublishDriver(t)
	volConfig := newSANEcoNVMePublishVolume("1")
	volConfig.AccessInfo.NVMeSubsystemUUID = ""
	volConfig.AccessInfo.NVMeNamespaceUUID = "ns-uuid-forgotten"
	publishInfo := newSANEcoNVMePublishInfo("node-forgotten")
	publishedNamespaces.add(publishInfo.HostNQN, "ns-uuid-forgotten")
	mockAPI.EXPECT().NVMeGetSubsystemsForNamespace(gomock.Any(), "ns-uuid-forgotten").Return(nil, nil)

	require.NoError(t, driver.Unpublish(context.Background(), volConfig, publishInfo))

	assert.Empty(t, publishedNamespaces.list(publishInfo.HostNQN))
}
