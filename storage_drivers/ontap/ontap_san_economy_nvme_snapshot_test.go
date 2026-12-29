// Copyright 2026 NetApp, Inc. All Rights Reserved.

package ontap

import (
	"context"
	"fmt"
	"path"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	mockapi "github.com/netapp/trident/mocks/mock_storage_drivers/mock_ontap"
	"github.com/netapp/trident/storage"
	sa "github.com/netapp/trident/storage_attribute"
	drivers "github.com/netapp/trident/storage_drivers"
	"github.com/netapp/trident/storage_drivers/ontap/api"
	"github.com/netapp/trident/utils/devices/luks"
	"github.com/netapp/trident/utils/errors"
	"github.com/netapp/trident/utils/models"
)

const (
	nvmeEcoSnapTestBucket  = "trident_ns_pool_test_AAAAAAAAAA"
	nvmeEcoSnapTestBucket2 = "trident_ns_pool_test_BBBBBBBBBB"
	nvmeEcoSnapTestVol     = "test_pvc_1"
	nvmeEcoSnapTestVol2    = "test_pvc_2"
	nvmeEcoSnapTestSnap    = "snapshot-123"
	nvmeEcoSnapTestSnapNs  = "test_pvc_1_snapshot_snapshot_123"
	nvmeEcoSnapTestSize    = uint64(1073741824)
	nvmeEcoSnapTestComment = `{"nsAttribute":{"LUKS":"false","com.netapp.ndvp.fstype":"xfs","driverContext":"csi"}}`
)

// nvmeEcoSnapNamespace is a namespace held by nvmeEcoSnapBackend. The data field stands for its contents.
type nvmeEcoSnapNamespace struct {
	api.NVMeNamespace
	data string
}

// nvmeEcoSnapBackend is an in-memory stand-in for the namespaces of an SVM. It backs a MockOntapAPI, so the tests check
// what is left on the storage system rather than the order of the calls. Its clone and restore calls follow the ONTAP
// REST documentation: both need the source in the same volume, a clone takes the size of its source, and a restore
// keeps the UUID of the namespace it overwrites.
type nvmeEcoSnapBackend struct {
	mu           sync.Mutex
	namespaces   map[string]*nvmeEcoSnapNamespace
	flexvolSizes map[string]string
	errs         map[string]error // Error to return, keyed by API method name
	copyComment  bool             // Whether a clone inherits the comment of its source
	nextUUID     int
	cloneCalls   int
	onList       func(pattern string)
}

func (b *nvmeEcoSnapBackend) add(bucket, name, data string, size uint64, comment string) *nvmeEcoSnapNamespace {
	b.nextUUID++
	nsPath := createNamespacePath(bucket, name)
	b.namespaces[nsPath] = &nvmeEcoSnapNamespace{
		NVMeNamespace: api.NVMeNamespace{
			UUID:       fmt.Sprintf("uuid-%d", b.nextUUID),
			Name:       nsPath,
			VolumeName: bucket,
			Size:       strconv.FormatUint(size, 10),
			State:      "online",
			Comment:    comment,
			CreateTime: "2026-12-29T00:00:00.000Z",
		},
		data: data,
	}
	return b.namespaces[nsPath]
}

func (b *nvmeEcoSnapBackend) names() []string {
	names := make([]string, 0, len(b.namespaces))
	for name := range b.namespaces {
		names = append(names, name)
	}
	return names
}

// cloneSource resolves a clone source, which may be inside a volume snapshot.
func (b *nvmeEcoSnapBackend) cloneSource(sourcePath, bucket string) (*nvmeEcoSnapNamespace, error) {
	source := b.namespaces[sourcePath]
	if elements := strings.Split(sourcePath, "/"); len(elements) == 6 && elements[3] == ".snapshot" {
		if live := b.namespaces[createNamespacePath(elements[2], elements[5])]; live != nil {
			frozen := *live
			frozen.data = "frozen " + live.data
			source = &frozen
		}
	}
	if source == nil {
		return nil, errors.New("the specified clone.source was not found")
	}
	if source.VolumeName != bucket {
		return nil, errors.New("cloning a namespace to a volume different than the source volume is not supported")
	}
	return source, nil
}

func newNVMeEcoSnapTestDriver(t *testing.T) (*nvmeEcoSnapBackend, *mockapi.MockOntapAPI, *NVMeEconomyStorageDriver) {
	t.Helper()

	b := &nvmeEcoSnapBackend{
		namespaces:   make(map[string]*nvmeEcoSnapNamespace),
		flexvolSizes: make(map[string]string),
		errs:         make(map[string]error),
	}
	mockAPI := mockapi.NewMockOntapAPI(gomock.NewController(t))

	mockAPI.EXPECT().NVMeNamespaceList(gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, pattern string) (api.NVMeNamespaces, error) {
			if b.onList != nil {
				b.onList(pattern)
			}
			b.mu.Lock()
			defer b.mu.Unlock()
			if err := b.errs["NVMeNamespaceList"]; err != nil {
				return nil, err
			}
			found := api.NVMeNamespaces{}
			for _, ns := range b.namespaces {
				if matched, _ := path.Match(pattern, ns.Name); matched {
					nsCopy := ns.NVMeNamespace
					found = append(found, &nsCopy)
				}
			}
			return found, nil
		}).AnyTimes()
	mockAPI.EXPECT().NVMeNamespaceGetByName(gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, name string) (*api.NVMeNamespace, error) {
			b.mu.Lock()
			defer b.mu.Unlock()
			if err := b.errs["NVMeNamespaceGetByName"]; err != nil {
				return nil, err
			}
			if ns := b.namespaces[name]; ns != nil {
				nsCopy := ns.NVMeNamespace
				return &nsCopy, nil
			}
			return nil, errors.New("could not find namespace")
		}).AnyTimes()
	mockAPI.EXPECT().NVMeNamespaceCloneCreate(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, clonePath, sourcePath string) error {
			b.mu.Lock()
			defer b.mu.Unlock()
			b.cloneCalls++
			if err := b.errs["NVMeNamespaceCloneCreate"]; err != nil {
				return err
			}
			elements := strings.Split(clonePath, "/")
			source, err := b.cloneSource(sourcePath, elements[2])
			if err != nil {
				return err
			}
			if b.namespaces[clonePath] != nil {
				return errors.New("the specified destination for a clone operation already exists")
			}
			size, _ := strconv.ParseUint(source.Size, 10, 64)
			comment := ""
			if b.copyComment {
				comment = source.Comment
			}
			b.add(elements[2], elements[3], source.data, size, comment)
			return nil
		}).AnyTimes()
	mockAPI.EXPECT().NVMeNamespaceRestoreFromClone(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, nsUUID, sourcePath string) error {
			b.mu.Lock()
			defer b.mu.Unlock()
			if err := b.errs["NVMeNamespaceRestoreFromClone"]; err != nil {
				return err
			}
			for _, ns := range b.namespaces {
				if ns.UUID == nsUUID {
					source, err := b.cloneSource(sourcePath, ns.VolumeName)
					if err != nil {
						return err
					}
					ns.data, ns.Size, ns.Comment = source.data, source.Size, ""
					return nil
				}
			}
			return errors.New("namespace not found")
		}).AnyTimes()
	mockAPI.EXPECT().NVMeNamespaceSetSize(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, nsUUID string, newSize int64) error {
			b.mu.Lock()
			defer b.mu.Unlock()
			if err := b.errs["NVMeNamespaceSetSize"]; err != nil {
				return err
			}
			for _, ns := range b.namespaces {
				if ns.UUID == nsUUID {
					ns.Size = strconv.FormatInt(newSize, 10)
				}
			}
			return nil
		}).AnyTimes()
	mockAPI.EXPECT().NVMeNamespaceSetComment(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, name, comment string) error {
			b.mu.Lock()
			defer b.mu.Unlock()
			if err := b.errs["NVMeNamespaceSetComment"]; err != nil {
				return err
			}
			b.namespaces[name].Comment = comment
			return nil
		}).AnyTimes()
	mockAPI.EXPECT().NVMeNamespaceDelete(gomock.Any(), gomock.Any(), false).DoAndReturn(
		func(_ context.Context, name string, _ bool) error {
			b.mu.Lock()
			defer b.mu.Unlock()
			if err := b.errs["NVMeNamespaceDelete"]; err != nil {
				return err
			}
			if b.namespaces[name] == nil {
				return errors.New("namespace not found")
			}
			delete(b.namespaces, name)
			return nil
		}).AnyTimes()
	mockAPI.EXPECT().VolumeInfo(gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, name string) (*api.Volume, error) {
			if err := b.errs["VolumeInfo"]; err != nil {
				return nil, err
			}
			return &api.Volume{Name: name, UUID: name + "-uuid", Size: "1073741824"}, nil
		}).AnyTimes()
	mockAPI.EXPECT().VolumeSetSize(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, name, size string) error {
			b.mu.Lock()
			defer b.mu.Unlock()
			if err := b.errs["VolumeSetSize"]; err != nil {
				return err
			}
			b.flexvolSizes[name] = size
			return nil
		}).AnyTimes()
	// VolumeDestroy is not expected, so any attempt to destroy a shared Flexvol fails the test.

	return b, mockAPI, newNVMeEconomyDriver(mockAPI)
}

// nvmeEcoSnapFlexvolSize returns the Flexvol size that fits the given number of namespaces.
func nvmeEcoSnapFlexvolSize(namespaces uint64) string {
	return strconv.FormatUint(addNamespaceMetadataBuffer(namespaces*nvmeEcoSnapTestSize), 10)
}

func nvmeEcoSnapVolConfig(bucket, name string) *storage.VolumeConfig {
	return &storage.VolumeConfig{
		Name:         strings.ReplaceAll(strings.TrimPrefix(name, "test_"), "_", "-"),
		InternalName: name,
		InternalID:   createNamespacePath(bucket, name),
		Size:         strconv.FormatUint(nvmeEcoSnapTestSize, 10),
	}
}

func nvmeEcoSnapConfig(name string) *storage.SnapshotConfig {
	return &storage.SnapshotConfig{
		Name:               name,
		InternalName:       name,
		VolumeName:         "pvc-1",
		VolumeInternalName: nvmeEcoSnapTestVol,
	}
}

func TestNVMeEconomy_CreateSnapshot(t *testing.T) {
	for _, copyComment := range []bool{false, true} {
		t.Run(fmt.Sprintf("clone inherits comment %v", copyComment), func(t *testing.T) {
			b, _, driver := newNVMeEcoSnapTestDriver(t)
			b.copyComment = copyComment
			b.add(nvmeEcoSnapTestBucket, nvmeEcoSnapTestVol, "v1", nvmeEcoSnapTestSize, nvmeEcoSnapTestComment)
			b.add(nvmeEcoSnapTestBucket, nvmeEcoSnapTestVol2, "other", nvmeEcoSnapTestSize, "")

			snapshot, err := driver.CreateSnapshot(ctx, nvmeEcoSnapConfig(nvmeEcoSnapTestSnap),
				nvmeEcoSnapVolConfig(nvmeEcoSnapTestBucket, nvmeEcoSnapTestVol))

			require.NoError(t, err)
			assert.Equal(t, int64(nvmeEcoSnapTestSize), snapshot.SizeBytes)
			assert.Equal(t, "2026-12-29T00:00:00.000Z", snapshot.Created)
			assert.Equal(t, storage.SnapshotStateOnline, snapshot.State)

			snapNs := b.namespaces[createNamespacePath(nvmeEcoSnapTestBucket, nvmeEcoSnapTestSnapNs)]
			require.NotNil(t, snapNs, "the snapshot must be a namespace in the Flexvol of its volume")
			assert.Equal(t, "v1", snapNs.data)
			assert.Equal(t, nvmeEcoSnapTestComment, snapNs.Comment, "the snapshot must keep the volume's attributes")
			assert.Equal(t, nvmeEcoSnapFlexvolSize(3), b.flexvolSizes[nvmeEcoSnapTestBucket],
				"the Flexvol must be resized to fit all of its namespaces")
		})
	}
}

func TestNVMeEconomy_CreateSnapshot_ResumesEarlierAttempt(t *testing.T) {
	b, _, driver := newNVMeEcoSnapTestDriver(t)
	b.add(nvmeEcoSnapTestBucket, nvmeEcoSnapTestVol, "v2", nvmeEcoSnapTestSize, nvmeEcoSnapTestComment)
	b.add(nvmeEcoSnapTestBucket, nvmeEcoSnapTestSnapNs, "v1", nvmeEcoSnapTestSize, "")

	_, err := driver.CreateSnapshot(ctx, nvmeEcoSnapConfig(nvmeEcoSnapTestSnap),
		nvmeEcoSnapVolConfig(nvmeEcoSnapTestBucket, nvmeEcoSnapTestVol))

	require.NoError(t, err)
	snapNs := b.namespaces[createNamespacePath(nvmeEcoSnapTestBucket, nvmeEcoSnapTestSnapNs)]
	assert.Equal(t, "v1", snapNs.data, "an existing snapshot must not be taken again")
	assert.Equal(t, nvmeEcoSnapTestComment, snapNs.Comment)
	assert.Zero(t, b.cloneCalls)
}

func TestNVMeEconomy_CreateSnapshot_Errors(t *testing.T) {
	for _, method := range []string{
		"NVMeNamespaceList", "NVMeNamespaceCloneCreate", "NVMeNamespaceGetByName", "NVMeNamespaceSetComment", "VolumeSetSize",
	} {
		t.Run(method, func(t *testing.T) {
			b, _, driver := newNVMeEcoSnapTestDriver(t)
			b.add(nvmeEcoSnapTestBucket, nvmeEcoSnapTestVol, "v1", nvmeEcoSnapTestSize, nvmeEcoSnapTestComment)
			b.errs[method] = errors.New("injected error")

			snapshot, err := driver.CreateSnapshot(ctx, nvmeEcoSnapConfig(nvmeEcoSnapTestSnap),
				nvmeEcoSnapVolConfig(nvmeEcoSnapTestBucket, nvmeEcoSnapTestVol))

			assert.ErrorContains(t, err, "injected error")
			assert.Nil(t, snapshot)
		})
	}

	t.Run("volume not found", func(t *testing.T) {
		_, _, driver := newNVMeEcoSnapTestDriver(t)
		_, err := driver.CreateSnapshot(ctx, nvmeEcoSnapConfig(nvmeEcoSnapTestSnap),
			nvmeEcoSnapVolConfig(nvmeEcoSnapTestBucket, nvmeEcoSnapTestVol))
		assert.ErrorContains(t, err, "does not exist")
	})
}

func TestNVMeEconomy_GetSnapshot(t *testing.T) {
	b, _, driver := newNVMeEcoSnapTestDriver(t)
	volConfig := nvmeEcoSnapVolConfig(nvmeEcoSnapTestBucket, nvmeEcoSnapTestVol)
	snapConfig := nvmeEcoSnapConfig(nvmeEcoSnapTestSnap)
	b.add(nvmeEcoSnapTestBucket, nvmeEcoSnapTestVol, "v1", nvmeEcoSnapTestSize, "")

	snapshot, err := driver.GetSnapshot(ctx, snapConfig, volConfig)
	assert.NoError(t, err, "a missing snapshot is not an error")
	assert.Nil(t, snapshot)

	snapNs := b.add(nvmeEcoSnapTestBucket, nvmeEcoSnapTestSnapNs, "v1", nvmeEcoSnapTestSize, "")
	snapshot, err = driver.GetSnapshot(ctx, snapConfig, volConfig)
	require.NoError(t, err)
	assert.Equal(t, snapConfig, snapshot.Config)
	assert.Equal(t, int64(nvmeEcoSnapTestSize), snapshot.SizeBytes)

	snapNs.Size = "invalid"
	_, err = driver.GetSnapshot(ctx, snapConfig, volConfig)
	assert.Error(t, err)

	b.errs["NVMeNamespaceList"] = errors.New("injected error")
	_, err = driver.GetSnapshot(ctx, snapConfig, volConfig)
	assert.ErrorContains(t, err, "injected error", "a failed lookup must not look like a missing snapshot")
}

func TestNVMeEconomy_GetSnapshots(t *testing.T) {
	b, _, driver := newNVMeEcoSnapTestDriver(t)
	volConfig := nvmeEcoSnapVolConfig(nvmeEcoSnapTestBucket, nvmeEcoSnapTestVol)

	_, err := driver.GetSnapshots(ctx, volConfig)
	assert.True(t, errors.IsNotFoundError(err), "expected NotFoundError, got %v", err)

	b.add(nvmeEcoSnapTestBucket, nvmeEcoSnapTestVol, "v1", nvmeEcoSnapTestSize, "")
	snapshots, err := driver.GetSnapshots(ctx, volConfig)
	assert.NoError(t, err)
	assert.Empty(t, snapshots)

	b.add(nvmeEcoSnapTestBucket, nvmeEcoSnapTestVol+"_snapshot_a", "v1", nvmeEcoSnapTestSize, "")
	b.add(nvmeEcoSnapTestBucket, nvmeEcoSnapTestVol+"_snapshot_b", "v1", nvmeEcoSnapTestSize, "")
	b.add(nvmeEcoSnapTestBucket, nvmeEcoSnapTestVol2+"_snapshot_c", "other", nvmeEcoSnapTestSize, "")
	b.add(nvmeEcoSnapTestBucket, nvmeEcoSnapTestVol+"0_snapshot_d", "other", nvmeEcoSnapTestSize, "")

	snapshots, err = driver.GetSnapshots(ctx, volConfig)
	require.NoError(t, err)
	names := make([]string, 0)
	for _, snapshot := range snapshots {
		names = append(names, snapshot.Config.InternalName)
		assert.Equal(t, volConfig.Name, snapshot.Config.VolumeName)
		assert.Equal(t, volConfig.InternalName, snapshot.Config.VolumeInternalName)
	}
	assert.ElementsMatch(t, []string{"a", "b"}, names, "only snapshots of this volume belong in the list")
}

func TestNVMeEconomy_RestoreSnapshot(t *testing.T) {
	tests := []struct {
		name         string
		currentSize  uint64
		configSize   string
		luks         string
		expectedSize uint64
	}{
		{"same size", nvmeEcoSnapTestSize, "1073741824", "", nvmeEcoSnapTestSize},
		{"no configured size", nvmeEcoSnapTestSize, "", "", nvmeEcoSnapTestSize},
		{"volume resized since snapshot", 2 * nvmeEcoSnapTestSize, "2147483648", "", 2 * nvmeEcoSnapTestSize},
		{"earlier restore failed before growing", nvmeEcoSnapTestSize, "2147483648", "", 2 * nvmeEcoSnapTestSize},
		{
			"LUKS volume resized since snapshot", 2*nvmeEcoSnapTestSize + luks.MetadataSize, "2147483648", "true",
			2*nvmeEcoSnapTestSize + luks.MetadataSize,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			b, _, driver := newNVMeEcoSnapTestDriver(t)
			vol := b.add(nvmeEcoSnapTestBucket, nvmeEcoSnapTestVol, "v2", test.currentSize, nvmeEcoSnapTestComment)
			snap := b.add(nvmeEcoSnapTestBucket, nvmeEcoSnapTestSnapNs, "v1", nvmeEcoSnapTestSize, "")
			other := b.add(nvmeEcoSnapTestBucket, nvmeEcoSnapTestVol2, "other", nvmeEcoSnapTestSize, "")
			volUUID, snapBefore, otherBefore := vol.UUID, *snap, *other
			volConfig := nvmeEcoSnapVolConfig(nvmeEcoSnapTestBucket, nvmeEcoSnapTestVol)
			volConfig.Size, volConfig.LUKSEncryption = test.configSize, test.luks

			err := driver.RestoreSnapshot(ctx, nvmeEcoSnapConfig(nvmeEcoSnapTestSnap), volConfig)

			require.NoError(t, err)
			restored := b.namespaces[createNamespacePath(nvmeEcoSnapTestBucket, nvmeEcoSnapTestVol)]
			require.NotNil(t, restored)
			assert.Equal(t, "v1", restored.data)
			assert.Equal(t, volUUID, restored.UUID, "a restore must keep the namespace UUID")
			assert.Equal(t, nvmeEcoSnapTestComment, restored.Comment)
			assert.Equal(t, strconv.FormatUint(test.expectedSize, 10), restored.Size)
			assert.Equal(t, snapBefore, *snap, "a restore must keep the snapshot")
			assert.Equal(t, otherBefore, *other, "a restore must not touch other volumes in the Flexvol")
			assert.Len(t, b.namespaces, 3, "a restore must not leave anything behind")
		})
	}
}

func TestNVMeEconomy_RestoreSnapshot_RetryRecoversComment(t *testing.T) {
	b, _, driver := newNVMeEcoSnapTestDriver(t)
	vol := b.add(nvmeEcoSnapTestBucket, nvmeEcoSnapTestVol, "v2", nvmeEcoSnapTestSize, nvmeEcoSnapTestComment)
	b.add(nvmeEcoSnapTestBucket, nvmeEcoSnapTestSnapNs, "v1", nvmeEcoSnapTestSize, nvmeEcoSnapTestComment)
	volConfig := nvmeEcoSnapVolConfig(nvmeEcoSnapTestBucket, nvmeEcoSnapTestVol)

	b.errs["NVMeNamespaceSetComment"] = errors.New("injected error")
	assert.Error(t, driver.RestoreSnapshot(ctx, nvmeEcoSnapConfig(nvmeEcoSnapTestSnap), volConfig))
	assert.Empty(t, vol.Comment)
	delete(b.errs, "NVMeNamespaceSetComment")

	assert.NoError(t, driver.RestoreSnapshot(ctx, nvmeEcoSnapConfig(nvmeEcoSnapTestSnap), volConfig))
	assert.Equal(t, nvmeEcoSnapTestComment, vol.Comment)
}

func TestNVMeEconomy_RestoreSnapshot_Errors(t *testing.T) {
	setup := func(t *testing.T) (*nvmeEcoSnapBackend, *NVMeEconomyStorageDriver, *storage.VolumeConfig) {
		b, _, driver := newNVMeEcoSnapTestDriver(t)
		b.add(nvmeEcoSnapTestBucket, nvmeEcoSnapTestVol, "v2", 2*nvmeEcoSnapTestSize, nvmeEcoSnapTestComment)
		b.add(nvmeEcoSnapTestBucket, nvmeEcoSnapTestSnapNs, "v1", nvmeEcoSnapTestSize, "")
		return b, driver, nvmeEcoSnapVolConfig(nvmeEcoSnapTestBucket, nvmeEcoSnapTestVol)
	}
	snapConfig := nvmeEcoSnapConfig(nvmeEcoSnapTestSnap)
	volPath := createNamespacePath(nvmeEcoSnapTestBucket, nvmeEcoSnapTestVol)

	for _, method := range []string{
		"NVMeNamespaceList", "NVMeNamespaceRestoreFromClone", "NVMeNamespaceGetByName", "NVMeNamespaceSetComment",
		"VolumeSetSize", "NVMeNamespaceSetSize",
	} {
		t.Run(method, func(t *testing.T) {
			b, driver, volConfig := setup(t)
			volUUID := b.namespaces[volPath].UUID
			b.errs[method] = errors.New("injected error")

			assert.ErrorContains(t, driver.RestoreSnapshot(ctx, snapConfig, volConfig), "injected error")
			assert.Equal(t, volUUID, b.namespaces[volPath].UUID, "a failed restore must leave the namespace in place")
		})
	}

	t.Run("volume not found", func(t *testing.T) {
		b, driver, volConfig := setup(t)
		delete(b.namespaces, volPath)
		err := driver.RestoreSnapshot(ctx, snapConfig, volConfig)
		assert.True(t, errors.IsNotFoundError(err), "expected NotFoundError, got %v", err)
	})

	t.Run("snapshot not found", func(t *testing.T) {
		b, driver, volConfig := setup(t)
		delete(b.namespaces, createNamespacePath(nvmeEcoSnapTestBucket, nvmeEcoSnapTestSnapNs))
		err := driver.RestoreSnapshot(ctx, snapConfig, volConfig)
		assert.True(t, errors.IsNotFoundError(err), "expected NotFoundError, got %v", err)
		assert.Equal(t, "v2", b.namespaces[volPath].data)
	})

	t.Run("invalid configured size", func(t *testing.T) {
		b, driver, volConfig := setup(t)
		volConfig.Size = "invalid"
		assert.Error(t, driver.RestoreSnapshot(ctx, snapConfig, volConfig))
		assert.Equal(t, "v2", b.namespaces[volPath].data, "the size must be known before any data is touched")
	})
}

func TestNVMeEconomy_DeleteSnapshot(t *testing.T) {
	b, _, driver := newNVMeEcoSnapTestDriver(t)
	volConfig := nvmeEcoSnapVolConfig(nvmeEcoSnapTestBucket, nvmeEcoSnapTestVol)
	snapConfig := nvmeEcoSnapConfig(nvmeEcoSnapTestSnap)
	b.add(nvmeEcoSnapTestBucket, nvmeEcoSnapTestVol, "v1", nvmeEcoSnapTestSize, "")
	b.add(nvmeEcoSnapTestBucket, nvmeEcoSnapTestVol2, "other", nvmeEcoSnapTestSize, "")
	b.add(nvmeEcoSnapTestBucket, nvmeEcoSnapTestSnapNs, "v1", nvmeEcoSnapTestSize, "")
	remaining := []string{
		createNamespacePath(nvmeEcoSnapTestBucket, nvmeEcoSnapTestVol),
		createNamespacePath(nvmeEcoSnapTestBucket, nvmeEcoSnapTestVol2),
	}

	b.errs["NVMeNamespaceDelete"] = errors.New("injected error")
	assert.ErrorContains(t, driver.DeleteSnapshot(ctx, snapConfig, volConfig), "injected error")
	assert.Len(t, b.namespaces, 3)
	delete(b.errs, "NVMeNamespaceDelete")

	assert.NoError(t, driver.DeleteSnapshot(ctx, snapConfig, volConfig))
	assert.ElementsMatch(t, remaining, b.names(), "only the snapshot may be deleted")
	assert.Equal(t, nvmeEcoSnapFlexvolSize(2), b.flexvolSizes[nvmeEcoSnapTestBucket])

	err := driver.DeleteSnapshot(ctx, snapConfig, volConfig)
	assert.True(t, errors.IsNotFoundError(err), "expected NotFoundError, got %v", err)
	assert.ElementsMatch(t, remaining, b.names())
}

func TestNVMeEconomy_DeleteSnapshot_ResizeFailureIsNotFatal(t *testing.T) {
	b, _, driver := newNVMeEcoSnapTestDriver(t)
	b.add(nvmeEcoSnapTestBucket, nvmeEcoSnapTestVol, "v1", nvmeEcoSnapTestSize, "")
	b.add(nvmeEcoSnapTestBucket, nvmeEcoSnapTestSnapNs, "v1", nvmeEcoSnapTestSize, "")
	b.errs["VolumeSetSize"] = errors.New("injected error")

	assert.NoError(t, driver.DeleteSnapshot(ctx, nvmeEcoSnapConfig(nvmeEcoSnapTestSnap),
		nvmeEcoSnapVolConfig(nvmeEcoSnapTestBucket, nvmeEcoSnapTestVol)))
	assert.Len(t, b.namespaces, 1)
}

func TestNVMeEconomy_DeleteSnapshot_KeepsFlexvolThatLooksEmpty(t *testing.T) {
	b, _, driver := newNVMeEcoSnapTestDriver(t)
	b.add(nvmeEcoSnapTestBucket, nvmeEcoSnapTestSnapNs, "v1", nvmeEcoSnapTestSize, "")

	// The mock does not expect VolumeDestroy, so destroying the Flexvol would fail the test.
	assert.NoError(t, driver.DeleteSnapshot(ctx, nvmeEcoSnapConfig(nvmeEcoSnapTestSnap),
		nvmeEcoSnapVolConfig(nvmeEcoSnapTestBucket, nvmeEcoSnapTestVol)))
	assert.Empty(t, b.namespaces)
}

func TestNVMeEconomy_DeleteAllSnapshots(t *testing.T) {
	b, _, driver := newNVMeEcoSnapTestDriver(t)
	volConfig := nvmeEcoSnapVolConfig(nvmeEcoSnapTestBucket, nvmeEcoSnapTestVol)
	b.add(nvmeEcoSnapTestBucket, nvmeEcoSnapTestVol, "v1", nvmeEcoSnapTestSize, "")
	b.add(nvmeEcoSnapTestBucket, nvmeEcoSnapTestVol+"_snapshot_a", "v1", nvmeEcoSnapTestSize, "")
	b.add(nvmeEcoSnapTestBucket, nvmeEcoSnapTestVol+"_snapshot_b", "v1", nvmeEcoSnapTestSize, "")
	b.add(nvmeEcoSnapTestBucket, nvmeEcoSnapTestVol2+"_snapshot_c", "other", nvmeEcoSnapTestSize, "")

	assert.NoError(t, driver.deleteAllSnapshots(ctx, volConfig))
	assert.ElementsMatch(t, []string{
		createNamespacePath(nvmeEcoSnapTestBucket, nvmeEcoSnapTestVol),
		createNamespacePath(nvmeEcoSnapTestBucket, nvmeEcoSnapTestVol2+"_snapshot_c"),
	}, b.names())
}

// TestNVMeEconomy_SimilarVolumeNames checks that volumes whose names differ only in '-' and '_' don't share snapshots.
func TestNVMeEconomy_SimilarVolumeNames(t *testing.T) {
	b, _, driver := newNVMeEcoSnapTestDriver(t)
	b.add(nvmeEcoSnapTestBucket, "a-b", "dash", nvmeEcoSnapTestSize, "")
	b.add(nvmeEcoSnapTestBucket, "a_b", "underscore", nvmeEcoSnapTestSize, "")
	dash := nvmeEcoSnapVolConfig(nvmeEcoSnapTestBucket, "a-b")
	underscore := nvmeEcoSnapVolConfig(nvmeEcoSnapTestBucket, "a_b")
	dashSnap, underscoreSnap := nvmeEcoSnapConfig("snap-1"), nvmeEcoSnapConfig("snap-1")
	dashSnap.VolumeInternalName, underscoreSnap.VolumeInternalName = "a-b", "a_b"

	_, err := driver.CreateSnapshot(ctx, dashSnap, dash)
	require.NoError(t, err)

	snapshots, err := driver.GetSnapshots(ctx, underscore)
	assert.NoError(t, err)
	assert.Empty(t, snapshots)
	snapshot, err := driver.GetSnapshot(ctx, underscoreSnap, underscore)
	assert.NoError(t, err)
	assert.Nil(t, snapshot)

	_, err = driver.CreateSnapshot(ctx, underscoreSnap, underscore)
	require.NoError(t, err)
	assert.Equal(t, "underscore", b.namespaces[createNamespacePath(nvmeEcoSnapTestBucket, "a_b_snapshot_snap_1")].data)

	assert.NoError(t, driver.deleteAllSnapshots(ctx, underscore))
	snapshots, err = driver.GetSnapshots(ctx, dash)
	assert.NoError(t, err)
	assert.Len(t, snapshots, 1, "deleting the snapshots of a_b must keep those of a-b")
}

// TestNVMeEconomy_ReservedVolumeNames checks that no volume can get a name that reads as a snapshot of another volume,
// because deleting that other volume would delete it too.
func TestNVMeEconomy_ReservedVolumeNames(t *testing.T) {
	b, _, driver := newNVMeEcoSnapTestDriver(t)
	pool := driver.physicalPools["pool1"]

	for _, reserved := range []string{"test_db_snapshot_1", "test_db_snapshot"} {
		volConfig := nvmeEcoSnapVolConfig(nvmeEcoSnapTestBucket, reserved)
		assert.ErrorContains(t, driver.Create(ctx, volConfig, pool, make(map[string]sa.Request)), "reserved for snapshots")
		assert.ErrorContains(t, driver.Import(ctx, volConfig, nvmeEcoSnapTestBucket+"/"+reserved),
			"reserved for snapshots")
	}
	assert.Empty(t, b.namespaces)
}

func nvmeEcoSnapCloneConfig(snapshot string) *storage.VolumeConfig {
	return &storage.VolumeConfig{
		Name:                        "clone-1",
		InternalName:                "test_clone_1",
		CloneSourceVolumeInternal:   nvmeEcoSnapTestVol,
		CloneSourceSnapshotInternal: snapshot,
		LUKSEncryption:              "false",
		AccessInfo: models.VolumeAccessInfo{NVMeAccessInfo: models.NVMeAccessInfo{
			NVMeNamespaceUUID: "source-uuid",
			NVMeSubsystemNQN:  "source-nqn",
			NVMeSubsystemUUID: "source-subsystem-uuid",
		}},
	}
}

func TestNVMeEconomy_CreateClone(t *testing.T) {
	tests := []struct {
		name         string
		snapshot     string
		expectedData string
	}{
		{"from volume", "", "v2"},
		{"from snapshot", nvmeEcoSnapTestSnap, "v1"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			b, _, driver := newNVMeEcoSnapTestDriver(t)
			b.add(nvmeEcoSnapTestBucket, nvmeEcoSnapTestVol, "v2", nvmeEcoSnapTestSize, nvmeEcoSnapTestComment)
			b.add(nvmeEcoSnapTestBucket, nvmeEcoSnapTestSnapNs, "v1", nvmeEcoSnapTestSize, nvmeEcoSnapTestComment)
			cloneConfig := nvmeEcoSnapCloneConfig(test.snapshot)

			err := driver.CreateClone(ctx, nvmeEcoSnapVolConfig(nvmeEcoSnapTestBucket, nvmeEcoSnapTestVol), cloneConfig, nil)

			require.NoError(t, err)
			clonePath := createNamespacePath(nvmeEcoSnapTestBucket, "test_clone_1")
			clone := b.namespaces[clonePath]
			require.NotNil(t, clone, "the clone must be in the Flexvol of its source")
			assert.Equal(t, test.expectedData, clone.data)
			assert.Equal(t, nvmeEcoSnapTestComment, clone.Comment)
			assert.Equal(t, clonePath, cloneConfig.InternalID)
			assert.Equal(t, clone.UUID, cloneConfig.AccessInfo.NVMeNamespaceUUID)
			assert.Empty(t, cloneConfig.AccessInfo.NVMeSubsystemNQN, "the clone must not point at the source's subsystem")
			assert.Empty(t, cloneConfig.AccessInfo.NVMeSubsystemUUID)
			assert.Empty(t, cloneConfig.BackendVolumeID, "the shared Flexvol must not be recorded as the clone's own")
			assert.Equal(t, strconv.FormatUint(nvmeEcoSnapTestSize, 10), cloneConfig.Size)
			assert.NotEqual(t, b.namespaces[createNamespacePath(nvmeEcoSnapTestBucket, nvmeEcoSnapTestVol)].UUID, clone.UUID)
			assert.Equal(t, nvmeEcoSnapFlexvolSize(3), b.flexvolSizes[nvmeEcoSnapTestBucket])
		})
	}
}

func TestNVMeEconomy_CreateClone_Comment(t *testing.T) {
	const luksComment = `{"nsAttribute":{"LUKS":"true","com.netapp.ndvp.fstype":"xfs","driverContext":"docker"}}`
	tests := []struct {
		name          string
		sourceComment string
		fileSystem    string
		luks          string
		expected      string
		expectedSize  uint64
	}{
		{
			"driver context differs", luksComment, "", "true",
			`{"nsAttribute":{"LUKS":"true","com.netapp.ndvp.fstype":"xfs","driverContext":"csi"}}`,
			nvmeEcoSnapTestSize - luks.MetadataSize,
		},
		{
			"LUKS only in comment", luksComment, "", "",
			`{"nsAttribute":{"LUKS":"true","com.netapp.ndvp.fstype":"xfs","driverContext":"csi"}}`,
			nvmeEcoSnapTestSize - luks.MetadataSize,
		},
		{
			"no comment", "", "ext4", "false",
			`{"nsAttribute":{"LUKS":"false","com.netapp.ndvp.fstype":"ext4","driverContext":"csi"}}`,
			nvmeEcoSnapTestSize,
		},
		{
			"unreadable comment", "imported", "ext4", "false",
			`{"nsAttribute":{"LUKS":"false","com.netapp.ndvp.fstype":"ext4","driverContext":"csi"}}`,
			nvmeEcoSnapTestSize,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			b, _, driver := newNVMeEcoSnapTestDriver(t)
			b.copyComment = true
			b.add(nvmeEcoSnapTestBucket, nvmeEcoSnapTestVol, "v1", nvmeEcoSnapTestSize, test.sourceComment)
			cloneConfig := nvmeEcoSnapCloneConfig("")
			cloneConfig.FileSystem, cloneConfig.LUKSEncryption = test.fileSystem, test.luks

			err := driver.CreateClone(ctx, nvmeEcoSnapVolConfig(nvmeEcoSnapTestBucket, nvmeEcoSnapTestVol), cloneConfig, nil)

			require.NoError(t, err)
			assert.Equal(t, test.expected, b.namespaces[cloneConfig.InternalID].Comment)
			assert.Equal(t, strconv.FormatUint(test.expectedSize, 10), cloneConfig.Size)
		})
	}
}

func TestNVMeEconomy_CreateClone_AlreadyExists(t *testing.T) {
	b, _, driver := newNVMeEcoSnapTestDriver(t)
	volConfig := nvmeEcoSnapVolConfig(nvmeEcoSnapTestBucket, nvmeEcoSnapTestVol)
	b.add(nvmeEcoSnapTestBucket, nvmeEcoSnapTestVol, "v1", nvmeEcoSnapTestSize, nvmeEcoSnapTestComment)

	// The first attempt creates the clone but fails to finish it.
	b.errs["VolumeSetSize"] = errors.New("injected error")
	assert.ErrorContains(t, driver.CreateClone(ctx, volConfig, nvmeEcoSnapCloneConfig(""), nil), "injected error")
	delete(b.errs, "VolumeSetSize")

	cloneConfig := nvmeEcoSnapCloneConfig("")
	err := driver.CreateClone(ctx, volConfig, cloneConfig, nil)

	assert.True(t, drivers.IsVolumeExistsError(err), "expected VolumeExistsError, got %v", err)
	clone := b.namespaces[createNamespacePath(nvmeEcoSnapTestBucket, "test_clone_1")]
	assert.Equal(t, clone.UUID, cloneConfig.AccessInfo.NVMeNamespaceUUID)
	assert.Equal(t, clone.Name, cloneConfig.InternalID)
	assert.Equal(t, nvmeEcoSnapFlexvolSize(2), b.flexvolSizes[nvmeEcoSnapTestBucket])
	assert.Equal(t, 1, b.cloneCalls)
}

func TestNVMeEconomy_CreateClone_Errors(t *testing.T) {
	setup := func(t *testing.T) (*nvmeEcoSnapBackend, *NVMeEconomyStorageDriver, *storage.VolumeConfig) {
		b, _, driver := newNVMeEcoSnapTestDriver(t)
		b.add(nvmeEcoSnapTestBucket, nvmeEcoSnapTestVol, "v1", nvmeEcoSnapTestSize, "")
		return b, driver, nvmeEcoSnapVolConfig(nvmeEcoSnapTestBucket, nvmeEcoSnapTestVol)
	}

	t.Run("name in use in another Flexvol", func(t *testing.T) {
		b, driver, volConfig := setup(t)
		b.add(nvmeEcoSnapTestBucket2, "test_clone_1", "other", nvmeEcoSnapTestSize, "")
		err := driver.CreateClone(ctx, volConfig, nvmeEcoSnapCloneConfig(""), nil)
		assert.ErrorContains(t, err, "already exists in Flexvol")
		assert.False(t, drivers.IsVolumeExistsError(err), "a different volume must not be reported as the clone")
	})

	t.Run("snapshot not found", func(t *testing.T) {
		_, driver, volConfig := setup(t)
		err := driver.CreateClone(ctx, volConfig, nvmeEcoSnapCloneConfig(nvmeEcoSnapTestSnap), nil)
		assert.True(t, errors.IsNotFoundError(err), "expected NotFoundError, got %v", err)
	})

	t.Run("QoS policy", func(t *testing.T) {
		b, driver, volConfig := setup(t)
		cloneConfig := nvmeEcoSnapCloneConfig("")
		cloneConfig.QosPolicy = "gold"
		err := driver.CreateClone(ctx, volConfig, cloneConfig, nil)
		assert.True(t, errors.IsUnsupportedError(err), "expected UnsupportedError, got %v", err)
		cloneConfig.QosPolicy, cloneConfig.AdaptiveQosPolicy = "", "gold"
		err = driver.CreateClone(ctx, volConfig, cloneConfig, nil)
		assert.True(t, errors.IsUnsupportedError(err), "expected UnsupportedError, got %v", err)
		assert.Len(t, b.namespaces, 1)
	})

	t.Run("name too long", func(t *testing.T) {
		_, driver, volConfig := setup(t)
		cloneConfig := nvmeEcoSnapCloneConfig("")
		cloneConfig.InternalName = strings.Repeat("a", maxLunNameLength+1)
		assert.ErrorContains(t, driver.CreateClone(ctx, volConfig, cloneConfig, nil), "exceeds the limit")
	})

	t.Run("name reserved for snapshots", func(t *testing.T) {
		b, driver, volConfig := setup(t)
		for _, reserved := range []string{"test_db_snapshot_1", "test_db_snapshot"} {
			cloneConfig := nvmeEcoSnapCloneConfig("")
			cloneConfig.InternalName = reserved
			assert.ErrorContains(t, driver.CreateClone(ctx, volConfig, cloneConfig, nil), "reserved for snapshots")
		}
		assert.Len(t, b.namespaces, 1)
	})

	t.Run("pool size limit", func(t *testing.T) {
		b, driver, volConfig := setup(t)
		driver.Config.LimitVolumePoolSize = "1500m"
		err := driver.CreateClone(ctx, volConfig, nvmeEcoSnapCloneConfig(""), nil)
		isCapacityError, _ := errors.HasUnsupportedCapacityRangeError(err)
		assert.True(t, isCapacityError, "expected UnsupportedCapacityRangeError, got %v", err)
		assert.Len(t, b.namespaces, 1)
	})
}

// TestNVMeEconomy_ConcurrentSnapshotsAndClones runs snapshots, clones and deletes against one Flexvol in parallel and
// checks that nothing is lost and that the Flexvol ends up sized for what is left.
func TestNVMeEconomy_ConcurrentSnapshotsAndClones(t *testing.T) {
	b, _, driver := newNVMeEcoSnapTestDriver(t)
	volConfig := nvmeEcoSnapVolConfig(nvmeEcoSnapTestBucket, nvmeEcoSnapTestVol)
	b.add(nvmeEcoSnapTestBucket, nvmeEcoSnapTestVol, "v1", nvmeEcoSnapTestSize, nvmeEcoSnapTestComment)

	const workers = 10
	var wg sync.WaitGroup
	for i := range workers {
		wg.Go(func() {
			snapConfig := nvmeEcoSnapConfig(fmt.Sprintf("snap-%d", i))
			_, err := driver.CreateSnapshot(ctx, snapConfig, volConfig)
			assert.NoError(t, err)

			cloneConfig := nvmeEcoSnapCloneConfig(snapConfig.InternalName)
			cloneConfig.InternalName = fmt.Sprintf("test_clone_%d", i)
			assert.NoError(t, driver.CreateClone(ctx, volConfig, cloneConfig, nil))
			assert.NoError(t, driver.DeleteSnapshot(ctx, snapConfig, volConfig))
		})
	}
	wg.Wait()

	assert.Len(t, b.namespaces, 1+workers)
	assert.Equal(t, nvmeEcoSnapFlexvolSize((1 + workers)), b.flexvolSizes[nvmeEcoSnapTestBucket])
}

// TestNVMeEconomy_ConcurrentDeleteSnapshot checks that a snapshot deleted while another delete waits for the Flexvol
// lock is reported as not found, not as a failure.
func TestNVMeEconomy_ConcurrentDeleteSnapshot(t *testing.T) {
	b, _, driver := newNVMeEcoSnapTestDriver(t)
	volConfig := nvmeEcoSnapVolConfig(nvmeEcoSnapTestBucket, nvmeEcoSnapTestVol)
	b.add(nvmeEcoSnapTestBucket, nvmeEcoSnapTestVol, "v1", nvmeEcoSnapTestSize, "")
	b.add(nvmeEcoSnapTestBucket, nvmeEcoSnapTestSnapNs, "v1", nvmeEcoSnapTestSize, "")

	results := make([]error, 2)
	lock := driver.lockFlexvol(nvmeEcoSnapTestBucket)
	var lookups, wg sync.WaitGroup
	lookups.Add(len(results))
	var lookupCount int
	var lookupMutex sync.Mutex
	b.onList = func(string) {
		lookupMutex.Lock()
		defer lookupMutex.Unlock()
		if lookupCount < len(results) {
			lookups.Done()
		}
		lookupCount++
	}
	for i := range results {
		wg.Go(func() {
			results[i] = driver.DeleteSnapshot(ctx, nvmeEcoSnapConfig(nvmeEcoSnapTestSnap), volConfig)
		})
	}
	lookups.Wait()
	lock.Unlock()
	wg.Wait()

	succeeded, notFound := 0, 0
	for _, err := range results {
		if err == nil {
			succeeded++
		} else if errors.IsNotFoundError(err) {
			notFound++
		}
	}
	assert.Equal(t, 1, succeeded)
	assert.Equal(t, 1, notFound, "got %v", results)
}

func TestNVMeEconomy_GroupSnapshot(t *testing.T) {
	const groupName = "groupsnapshot-fd0ea6a3-4e4c-4d7b-9d4e-1e2c5a0a5c6a"
	const snapName = "snapshot-fd0ea6a3-4e4c-4d7b-9d4e-1e2c5a0a5c6a"
	const created = "2026-12-28T00:00:00Z"

	b, mockAPI, driver := newNVMeEcoSnapTestDriver(t)
	b.add(nvmeEcoSnapTestBucket, nvmeEcoSnapTestVol, "one", nvmeEcoSnapTestSize, "")
	b.add(nvmeEcoSnapTestBucket, nvmeEcoSnapTestVol2, "two", nvmeEcoSnapTestSize, "")
	b.add(nvmeEcoSnapTestBucket2, "test_pvc_3", "three", nvmeEcoSnapTestSize, "")
	volConfigs := []*storage.VolumeConfig{
		nvmeEcoSnapVolConfig(nvmeEcoSnapTestBucket, nvmeEcoSnapTestVol),
		nvmeEcoSnapVolConfig(nvmeEcoSnapTestBucket, nvmeEcoSnapTestVol2),
		nvmeEcoSnapVolConfig(nvmeEcoSnapTestBucket2, "test_pvc_3"),
	}
	config := &storage.GroupSnapshotConfig{Name: groupName}

	mockAPI.EXPECT().GetSVMUUID().Return("svm-uuid")
	target, err := driver.GetGroupSnapshotTarget(ctx, volConfigs)
	require.NoError(t, err)
	assert.Len(t, target.GetVolumes(), 2, "the target must hold each Flexvol once")
	assert.Len(t, target.GetVolumes()[nvmeEcoSnapTestBucket], 2)

	mockAPI.EXPECT().ConsistencyGroupSnapshot(gomock.Any(), snapName, gomock.InAnyOrder(
		[]string{nvmeEcoSnapTestBucket, nvmeEcoSnapTestBucket2})).Return(nil)
	require.NoError(t, driver.CreateGroupSnapshot(ctx, config, target))

	// Each Flexvol snapshot is read once and always deleted once its namespaces are cloned out.
	for _, bucket := range []string{nvmeEcoSnapTestBucket, nvmeEcoSnapTestBucket2} {
		mockAPI.EXPECT().VolumeSnapshotInfo(gomock.Any(), snapName, bucket).Return(
			api.Snapshot{Name: snapName, CreateTime: created}, nil)
		mockAPI.EXPECT().VolumeSnapshotDeleteWithRetry(gomock.Any(), snapName, bucket, gomock.Any(), gomock.Any()).
			Return(nil)
	}
	snapshots, err := driver.ProcessGroupSnapshot(ctx, config, volConfigs)
	require.NoError(t, err)
	require.Len(t, snapshots, 3)
	for i, snapshot := range snapshots {
		assert.Equal(t, created, snapshot.Created, "the creation time is that of the group")
		assert.Equal(t, groupName, snapshot.Config.GroupSnapshotName)
		assert.Equal(t, volConfigs[i].Name, snapshot.Config.VolumeName)

		// A snapshot from a group must be usable like any other.
		found, getErr := driver.GetSnapshot(ctx, snapshot.Config, volConfigs[i])
		assert.NoError(t, getErr)
		assert.NotNil(t, found)
	}
	snapNs := b.namespaces[createNamespacePath(nvmeEcoSnapTestBucket,
		driver.getSnapshotNamespaceName(nvmeEcoSnapTestVol, snapName))]
	require.NotNil(t, snapNs)
	assert.Equal(t, "frozen one", snapNs.data, "the clone must come from the Flexvol snapshot, not the live namespace")

	groupSnapshot, err := driver.ConstructGroupSnapshot(ctx, config, snapshots)
	assert.NoError(t, err)
	assert.NotNil(t, groupSnapshot)
}

func TestNVMeEconomy_ProcessGroupSnapshot_Errors(t *testing.T) {
	config := &storage.GroupSnapshotConfig{Name: "groupsnapshot-fd0ea6a3-4e4c-4d7b-9d4e-1e2c5a0a5c6a"}

	b, mockAPI, driver := newNVMeEcoSnapTestDriver(t)
	b.add(nvmeEcoSnapTestBucket, nvmeEcoSnapTestVol, "one", nvmeEcoSnapTestSize, "")
	invalid := nvmeEcoSnapVolConfig(nvmeEcoSnapTestBucket, nvmeEcoSnapTestVol2)
	invalid.InternalID = "invalid"
	missing := nvmeEcoSnapVolConfig(nvmeEcoSnapTestBucket, "test_pvc_missing")
	noSnapshot := nvmeEcoSnapVolConfig(nvmeEcoSnapTestBucket2, "test_pvc_3")
	good := nvmeEcoSnapVolConfig(nvmeEcoSnapTestBucket, nvmeEcoSnapTestVol)

	mockAPI.EXPECT().VolumeSnapshotInfo(gomock.Any(), gomock.Any(), nvmeEcoSnapTestBucket).Return(
		api.Snapshot{Name: "snap"}, nil)
	mockAPI.EXPECT().VolumeSnapshotInfo(gomock.Any(), gomock.Any(), nvmeEcoSnapTestBucket2).Return(
		api.Snapshot{}, errors.New("no bucket snapshot"))
	mockAPI.EXPECT().VolumeSnapshotDeleteWithRetry(
		gomock.Any(), "snap", nvmeEcoSnapTestBucket, gomock.Any(), gomock.Any()).Return(errors.New("snapshot busy"))

	snapshots, err := driver.ProcessGroupSnapshot(ctx, config,
		[]*storage.VolumeConfig{invalid, missing, noSnapshot, good})

	assert.Len(t, snapshots, 1, "one failed volume must not stop the others")
	assert.ErrorContains(t, err, "not a valid namespace path")
	assert.ErrorContains(t, err, "clone.source was not found")
	assert.ErrorContains(t, err, "no bucket snapshot")
	assert.ErrorContains(t, err, "snapshot busy")

	mockAPI.EXPECT().GetSVMUUID().Return("svm-uuid")
	_, err = driver.GetGroupSnapshotTarget(ctx, []*storage.VolumeConfig{missing})
	assert.True(t, errors.IsNotFoundError(err), "expected NotFoundError, got %v", err)
}

func TestParseEconomyNamespacePath(t *testing.T) {
	bucketVol, namespace, err := parseEconomyNamespacePath("/vol/bucket/ns")
	assert.NoError(t, err)
	assert.Equal(t, "bucket", bucketVol)
	assert.Equal(t, "ns", namespace)

	for _, invalid := range []string{"", "/vol/bucket", "/vol//ns", "/vol/bucket/", "/svm/a/b", "/vol/a/b/c"} {
		_, _, err = parseEconomyNamespacePath(invalid)
		assert.Error(t, err, "path %q must be rejected", invalid)
	}
}
