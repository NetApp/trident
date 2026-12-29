// Copyright 2026 NetApp, Inc. All Rights Reserved.

package ontap

import (
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	tridentconfig "github.com/netapp/trident/config"
	"github.com/netapp/trident/pkg/locks"
	"github.com/netapp/trident/storage"
	drivers "github.com/netapp/trident/storage_drivers"
	"github.com/netapp/trident/utils/models"
)

const (
	nvmeEcoTestVolumeSize = 1073741824
	nvmeEcoTestTimeout    = 60 * time.Second
	// nvmeEcoTestPublishAttempts is how often a publish is tried before it counts as failed.
	nvmeEcoTestPublishAttempts = 10
)

// ============================================================================
// Test helpers
// ============================================================================

// newNVMeEcoVolConfig returns the config of a 1 GiB volume.
func newNVMeEcoVolConfig(id int) *storage.VolumeConfig {
	return &storage.VolumeConfig{
		Name:         fmt.Sprintf("pvc-%d", id),
		InternalName: fmt.Sprintf("test_pvc_%d", id),
		Size:         sizeString(nvmeEcoTestVolumeSize),
		FileSystem:   "ext4",
	}
}

// newNVMeEcoSnapshotConfig returns the config of a snapshot of volConfig.
func newNVMeEcoSnapshotConfig(volConfig *storage.VolumeConfig, id int) *storage.SnapshotConfig {
	name := fmt.Sprintf("snap-%d", id)
	return &storage.SnapshotConfig{
		Name:               name,
		InternalName:       name,
		VolumeName:         volConfig.Name,
		VolumeInternalName: volConfig.InternalName,
	}
}

// runConcurrently calls work count times in parallel and fails the test if the calls do not all return,
// which is how a deadlock shows up.
func runConcurrently(t *testing.T, count int, work func(id int)) {
	t.Helper()

	start := make(chan struct{})
	done := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < count; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			<-start
			work(id)
		}(i)
	}
	go func() {
		wg.Wait()
		close(done)
	}()
	close(start)

	select {
	case <-done:
	case <-time.After(nvmeEcoTestTimeout):
		require.FailNow(t, "Concurrent calls did not finish, possible deadlock")
	}
}

// hookedLocker runs hook once, just before the next FlexVol lock is taken.
type hookedLocker struct {
	locks.NamedLocker
	m    sync.Mutex
	hook func()
}

func (l *hookedLocker) set(hook func()) {
	l.m.Lock()
	defer l.m.Unlock()
	l.hook = hook
}

func (l *hookedLocker) LockWithGuard(name string) locks.Guard {
	l.m.Lock()
	hook := l.hook
	l.hook = nil
	l.m.Unlock()
	if hook != nil {
		hook()
	}
	return l.NamedLocker.LockWithGuard(name)
}

// newNVMeEcoSimulatorDriver returns an NVMe economy driver that is initialized from a backend config and uses the
// real REST client to talk to the simulated ONTAP.
func newNVMeEcoSimulatorDriver(
	t *testing.T, sim *nvmeEcoSimulator, namespacesPerFlexvol int,
) (*NVMeEconomyStorageDriver, storage.Pool) {
	t.Helper()

	configJSON := fmt.Sprintf(`{
		"version": 1,
		"storageDriverName": "ontap-san-economy",
		"sanType": "nvme",
		"managementLIF": %q,
		"svm": %q,
		"username": "admin",
		"password": "password",
		"useREST": true,
		"storagePrefix": "test_"
	}`, sim.address(), nvmeEcoSimSVMName)
	commonConfig, err := drivers.ValidateCommonSettings(ctx, configJSON)
	require.NoError(t, err)

	driver := &NVMeEconomyStorageDriver{}
	require.NoError(t, driver.Initialize(ctx, tridentconfig.ContextCSI, configJSON, commonConfig, nil, uuid.NewString()))
	t.Cleanup(func() { driver.Terminate(ctx, "") })
	// The backend config does not accept such a small limit.
	driver.namespacesPerFlexvol = namespacesPerFlexvol

	pool, ok := driver.physicalPools[nvmeEcoSimAggregate]
	require.True(t, ok)
	return driver, pool
}

// createNVMeEcoVolumes creates count volumes one after another and returns their configs.
func createNVMeEcoVolumes(
	t *testing.T, driver *NVMeEconomyStorageDriver, pool storage.Pool, count int,
) []*storage.VolumeConfig {
	t.Helper()

	volConfigs := make([]*storage.VolumeConfig, count)
	for i := range volConfigs {
		volConfigs[i] = newNVMeEcoVolConfig(i)
		require.NoError(t, driver.Create(ctx, volConfigs[i], pool, nil))
	}
	return volConfigs
}

// assertNVMeEcoVolumeExists checks that a volume has exactly one namespace and returns it.
func assertNVMeEcoVolumeExists(
	t *testing.T, sim *nvmeEcoSimulator, volConfig *storage.VolumeConfig,
) nvmeEcoSimNamespace {
	t.Helper()

	found := sim.find(volConfig.InternalName)
	require.Len(t, found, 1, "Volume %s should have one namespace", volConfig.InternalName)
	return found[0]
}

// ============================================================================
// Create and delete
// ============================================================================

// TestNVMeEco_Create_ConcurrentSharedFlexvols verifies that parallel creates share FlexVols
// without going over the namespace limit
func TestNVMeEco_Create_ConcurrentSharedFlexvols(t *testing.T) {
	const numVolumes = 40
	const namespacesPerFlexvol = 10

	sim := newNVMeEcoSimulator(t)
	driver, pool := newNVMeEcoSimulatorDriver(t, sim, namespacesPerFlexvol)

	volConfigs := make([]*storage.VolumeConfig, numVolumes)
	runConcurrently(t, numVolumes, func(id int) {
		volConfigs[id] = newNVMeEcoVolConfig(id)
		assert.NoError(t, driver.Create(ctx, volConfigs[id], pool, nil))
	})

	uuids := make(map[string]struct{})
	for _, volConfig := range volConfigs {
		namespace := assertNVMeEcoVolumeExists(t, sim, volConfig)
		assert.Equal(t, namespace.uuid, volConfig.AccessInfo.NVMeNamespaceUUID)
		uuids[namespace.uuid] = struct{}{}
	}
	assert.Len(t, uuids, numVolumes, "Every volume should have its own namespace UUID")
	assert.Len(t, sim.volumes, numVolumes/namespacesPerFlexvol, "Creates should fill a FlexVol before adding another")
	for name, flexvol := range sim.volumes {
		assert.LessOrEqual(t, len(flexvol.namespaces), namespacesPerFlexvol, "FlexVol %s is over the limit", name)
	}
	sim.assertConsistent(t)
}

// TestNVMeEco_Destroy_ConcurrentSameFlexvol verifies that parallel deletes remove only their own
// namespaces while the FlexVol is in use, and remove the FlexVol once with its last namespace
func TestNVMeEco_Destroy_ConcurrentSameFlexvol(t *testing.T) {
	const numVolumes = 20
	const numDeleted = 15

	sim := newNVMeEcoSimulator(t)
	driver, pool := newNVMeEcoSimulatorDriver(t, sim, numVolumes)
	volConfigs := createNVMeEcoVolumes(t, driver, pool, numVolumes)
	require.Len(t, sim.volumes, 1)

	runConcurrently(t, numDeleted, func(id int) {
		assert.NoError(t, driver.Destroy(ctx, volConfigs[id]))
	})

	for _, volConfig := range volConfigs[:numDeleted] {
		found := sim.find(volConfig.InternalName)
		assert.Empty(t, found, "Volume %s should be deleted", volConfig.InternalName)
	}
	for _, volConfig := range volConfigs[numDeleted:] {
		assertNVMeEcoVolumeExists(t, sim, volConfig)
	}
	assert.Zero(t, sim.destroyed, "The shared FlexVol should stay while it has namespaces")
	sim.assertConsistent(t)

	runConcurrently(t, numVolumes-numDeleted, func(id int) {
		assert.NoError(t, driver.Destroy(ctx, volConfigs[numDeleted+id]))
	})

	assert.Empty(t, sim.volumes)
	assert.Equal(t, 1, sim.destroyed, "The FlexVol should be destroyed once")
	sim.assertConsistent(t)
}

// TestNVMeEco_Destroy_RacingCreate verifies that a volume created while the last namespace of
// the only FlexVol is deleted is never lost with that FlexVol
func TestNVMeEco_Destroy_RacingCreate(t *testing.T) {
	const numRounds = 20

	for round := 0; round < numRounds; round++ {
		sim := newNVMeEcoSimulator(t)
		driver, pool := newNVMeEcoSimulatorDriver(t, sim, 10)
		oldVolume := createNVMeEcoVolumes(t, driver, pool, 1)[0]
		newVolume := newNVMeEcoVolConfig(1)

		runConcurrently(t, 2, func(id int) {
			if id == 0 {
				assert.NoError(t, driver.Destroy(ctx, oldVolume))
			} else {
				assert.NoError(t, driver.Create(ctx, newVolume, pool, nil))
			}
		})

		found := sim.find(oldVolume.InternalName)
		assert.Empty(t, found)
		assertNVMeEcoVolumeExists(t, sim, newVolume)
		sim.assertConsistent(t)
	}
}

// TestNVMeEco_Create_FailureKeepsOtherVolumes verifies that a failed create does not destroy a new
// FlexVol after another create has put its namespace there
func TestNVMeEco_Create_FailureKeepsOtherVolumes(t *testing.T) {
	const numVolumes = 20

	sim := newNVMeEcoSimulator(t)
	sim.rejectNamespace = func(name string) bool {
		return strings.HasSuffix(name, "0") || strings.HasSuffix(name, "5")
	}
	driver, pool := newNVMeEcoSimulatorDriver(t, sim, numVolumes)

	// Create volume 1 at the moment volume 0 takes its next lock after creating the FlexVol.
	locker := &hookedLocker{NamedLocker: driver.flexvolLocks}
	driver.flexvolLocks = locker
	sim.fail = func(r *http.Request) int {
		if r.Method == http.MethodPost && r.URL.Path == "/api/storage/volumes" {
			locker.set(func() {
				assert.NoError(t, driver.Create(ctx, newNVMeEcoVolConfig(1), pool, nil))
			})
		}
		return 0
	}
	assert.Error(t, driver.Create(ctx, newNVMeEcoVolConfig(0), pool, nil))
	sim.fail = nil
	locker.set(nil)
	sim.assertConsistent(t)

	// Then mix failing and working creates without a fixed order.
	runConcurrently(t, numVolumes, func(id int) {
		err := driver.Create(ctx, newNVMeEcoVolConfig(100+id), pool, nil)
		if id%5 == 0 {
			assert.Error(t, err)
		} else {
			assert.NoError(t, err)
		}
	})
	for id := 0; id < numVolumes; id++ {
		if id%5 != 0 {
			assertNVMeEcoVolumeExists(t, sim, newNVMeEcoVolConfig(100+id))
		}
	}
	sim.assertConsistent(t)
}

// TestNVMeEco_Destroy_ListErrorKeepsFlexvol verifies that a FlexVol is kept when its namespaces
// cannot be listed, and that a retry finishes the delete
func TestNVMeEco_Destroy_ListErrorKeepsFlexvol(t *testing.T) {
	sim := newNVMeEcoSimulator(t)
	driver, pool := newNVMeEcoSimulatorDriver(t, sim, 10)
	volConfigs := createNVMeEcoVolumes(t, driver, pool, 2)

	failLists := func(r *http.Request) int {
		if r.URL.Path == "/api/storage/namespaces" && strings.HasSuffix(r.URL.Query().Get("name"), "/*") {
			return http.StatusInternalServerError
		}
		return 0
	}
	sim.fail = failLists
	assert.Error(t, driver.Destroy(ctx, volConfigs[0]))
	assertNVMeEcoVolumeExists(t, sim, volConfigs[1])
	assert.Zero(t, sim.destroyed)

	sim.fail = nil
	assert.NoError(t, driver.Destroy(ctx, volConfigs[0]), "A repeated delete should succeed")
	assertNVMeEcoVolumeExists(t, sim, volConfigs[1])

	// The last namespace is deleted, but the FlexVol stays until a retry can see that it is empty.
	sim.fail = failLists
	assert.Error(t, driver.Destroy(ctx, volConfigs[1]))
	assert.Len(t, sim.volumes, 1)
	sim.fail = nil
	assert.NoError(t, driver.Destroy(ctx, volConfigs[1]))
	assert.Empty(t, sim.volumes)
	sim.assertConsistent(t)
}

// ============================================================================
// Resize
// ============================================================================

// TestNVMeEco_Resize_ConcurrentSameFlexvol verifies that parallel resizes on one FlexVol leave
// it large enough for all of its namespaces
func TestNVMeEco_Resize_ConcurrentSameFlexvol(t *testing.T) {
	const numVolumes = 15

	sim := newNVMeEcoSimulator(t)
	driver, pool := newNVMeEcoSimulatorDriver(t, sim, numVolumes)
	volConfigs := createNVMeEcoVolumes(t, driver, pool, numVolumes)

	runConcurrently(t, numVolumes, func(id int) {
		assert.NoError(t, driver.Resize(ctx, volConfigs[id], uint64(id+2)*nvmeEcoTestVolumeSize))
	})

	for id, volConfig := range volConfigs {
		namespace := assertNVMeEcoVolumeExists(t, sim, volConfig)
		assert.Equal(t, int64(id+2)*nvmeEcoTestVolumeSize, namespace.size)
	}
	sim.assertConsistent(t)
}

// ============================================================================
// Snapshots
// ============================================================================

// TestNVMeEco_Snapshot_ConcurrentSameVolume verifies that snapshots of one volume can be created
// and deleted in parallel without touching the volume
func TestNVMeEco_Snapshot_ConcurrentSameVolume(t *testing.T) {
	const numSnapshots = 10

	sim := newNVMeEcoSimulator(t)
	driver, pool := newNVMeEcoSimulatorDriver(t, sim, 10)
	volConfig := createNVMeEcoVolumes(t, driver, pool, 1)[0]
	before := assertNVMeEcoVolumeExists(t, sim, volConfig)

	runConcurrently(t, numSnapshots, func(id int) {
		_, err := driver.CreateSnapshot(ctx, newNVMeEcoSnapshotConfig(volConfig, id), volConfig)
		assert.NoError(t, err)
	})
	snapshots, err := driver.GetSnapshots(ctx, volConfig)
	assert.NoError(t, err)
	assert.Len(t, snapshots, numSnapshots)

	runConcurrently(t, numSnapshots, func(id int) {
		assert.NoError(t, driver.DeleteSnapshot(ctx, newNVMeEcoSnapshotConfig(volConfig, id), volConfig))
	})
	snapshots, err = driver.GetSnapshots(ctx, volConfig)
	assert.NoError(t, err)
	assert.Empty(t, snapshots)

	after := assertNVMeEcoVolumeExists(t, sim, volConfig)
	assert.Equal(t, before.uuid, after.uuid)
	assert.Zero(t, sim.destroyed)
	sim.assertConsistent(t)
}

// TestNVMeEco_Restore_KeepsUUIDBesideOtherCalls verifies that a restore keeps the namespace UUID
// while other volumes on the same FlexVol are created and deleted
func TestNVMeEco_Restore_KeepsUUIDBesideOtherCalls(t *testing.T) {
	const numVolumes = 5

	sim := newNVMeEcoSimulator(t)
	driver, pool := newNVMeEcoSimulatorDriver(t, sim, 50)
	volConfigs := createNVMeEcoVolumes(t, driver, pool, numVolumes*2)
	data := make([]string, numVolumes)
	for id, volConfig := range volConfigs[:numVolumes] {
		_, err := driver.CreateSnapshot(ctx, newNVMeEcoSnapshotConfig(volConfig, 0), volConfig)
		require.NoError(t, err)
		data[id] = sim.write(t, volConfig.InternalName)
	}

	runConcurrently(t, numVolumes*3, func(id int) {
		switch id / numVolumes {
		case 0:
			assert.NoError(t, driver.RestoreSnapshot(ctx, newNVMeEcoSnapshotConfig(volConfigs[id], 0), volConfigs[id]))
		case 1:
			assert.NoError(t, driver.Destroy(ctx, volConfigs[id]))
		default:
			assert.NoError(t, driver.Create(ctx, newNVMeEcoVolConfig(100+id), pool, nil))
		}
	})

	for id, volConfig := range volConfigs[:numVolumes] {
		namespace := assertNVMeEcoVolumeExists(t, sim, volConfig)
		assert.Equal(t, volConfig.AccessInfo.NVMeNamespaceUUID, namespace.uuid, "Restore should keep the UUID")
		assert.Equal(t, data[id], namespace.data, "The namespace should hold the snapshot's data")
	}
	sim.assertConsistent(t)
}

// ============================================================================
// Mixed calls
// ============================================================================

// TestNVMeEco_MixedOperationsNoDataLoss runs each volume through its life in parallel with the others
func TestNVMeEco_MixedOperationsNoDataLoss(t *testing.T) {
	const numVolumes = 30

	sim := newNVMeEcoSimulator(t)
	driver, pool := newNVMeEcoSimulatorDriver(t, sim, 5)

	runConcurrently(t, numVolumes, func(id int) {
		volConfig := newNVMeEcoVolConfig(id)
		snapConfig := newNVMeEcoSnapshotConfig(volConfig, 0)
		if !assert.NoError(t, driver.Create(ctx, volConfig, pool, nil)) {
			return
		}
		_, err := driver.CreateSnapshot(ctx, snapConfig, volConfig)
		assert.NoError(t, err)
		assert.NoError(t, driver.Resize(ctx, volConfig, 2*nvmeEcoTestVolumeSize))
		assert.NoError(t, driver.RestoreSnapshot(ctx, snapConfig, volConfig))
		if id%2 == 0 {
			// Destroy also deletes the snapshot.
			assert.NoError(t, driver.Destroy(ctx, volConfig))
		} else {
			assert.NoError(t, driver.DeleteSnapshot(ctx, snapConfig, volConfig))
		}
	})

	for id := 0; id < numVolumes; id++ {
		if id%2 == 0 {
			found := sim.find(newNVMeEcoVolConfig(id).InternalName)
			assert.Empty(t, found)
		} else {
			assertNVMeEcoVolumeExists(t, sim, newNVMeEcoVolConfig(id))
		}
	}
	sim.assertConsistent(t)
}

// TestNVMeEco_TwoBackendsSameFlexvols verifies that two backends with the same SVM and storage
// prefix do not destroy each other's volumes
func TestNVMeEco_TwoBackendsSameFlexvols(t *testing.T) {
	const numRounds = 20

	for round := 0; round < numRounds; round++ {
		sim := newNVMeEcoSimulator(t)
		driver1, pool1 := newNVMeEcoSimulatorDriver(t, sim, 10)
		driver2, pool2 := newNVMeEcoSimulatorDriver(t, sim, 10)
		oldVolume := createNVMeEcoVolumes(t, driver1, pool1, 1)[0]
		newVolume := newNVMeEcoVolConfig(1)

		runConcurrently(t, 2, func(id int) {
			if id == 0 {
				assert.NoError(t, driver1.Destroy(ctx, oldVolume))
			} else {
				assert.NoError(t, driver2.Create(ctx, newVolume, pool2, nil))
			}
		})

		assertNVMeEcoVolumeExists(t, sim, newVolume)
		sim.assertConsistent(t)
	}
}

// ============================================================================
// Attach
// ============================================================================

// nvmeEcoPublications stands in for the core, which tells the driver at each unpublish what else is published. Like
// the core, it records a publication only after the driver has published the volume.
type nvmeEcoPublications struct {
	m          sync.Mutex
	namespaces map[string]map[string]struct{} // host NQN to namespace UUIDs
	core       string
}

func newNVMeEcoPublications() *nvmeEcoPublications {
	return &nvmeEcoPublications{namespaces: make(map[string]map[string]struct{}), core: uuid.NewString()}
}

func (p *nvmeEcoPublications) publishInfo(node string) *models.VolumePublishInfo {
	return &models.VolumePublishInfo{HostName: node, HostNQN: "nqn." + node, TridentUUID: p.core}
}

func (p *nvmeEcoPublications) publish(
	t *testing.T, driver *NVMeEconomyStorageDriver, volConfig *storage.VolumeConfig, node string,
) {
	t.Helper()

	// Publish finds the node's subsystem before it locks it, so it fails if the unpublish of the node's last other volume
	// deletes the subsystem in between. The CSI sidecar calls again after such an error.
	publishInfo := p.publishInfo(node)
	err := driver.Publish(ctx, volConfig, publishInfo)
	for attempt := 1; err != nil && attempt < nvmeEcoTestPublishAttempts; attempt++ {
		publishInfo = p.publishInfo(node)
		err = driver.Publish(ctx, volConfig, publishInfo)
	}
	assert.NoError(t, err)
	assert.Equal(t, []string{"192.0.2.10"}, publishInfo.NVMeTargetIPs)

	p.m.Lock()
	defer p.m.Unlock()
	if p.namespaces[publishInfo.HostNQN] == nil {
		p.namespaces[publishInfo.HostNQN] = make(map[string]struct{})
	}
	p.namespaces[publishInfo.HostNQN][publishInfo.NVMeNamespaceUUID] = struct{}{}
}

func (p *nvmeEcoPublications) unpublish(
	t *testing.T, driver *NVMeEconomyStorageDriver, volConfig *storage.VolumeConfig, node string,
) {
	t.Helper()

	publishInfo := p.publishInfo(node)
	p.m.Lock()
	delete(p.namespaces[publishInfo.HostNQN], volConfig.AccessInfo.NVMeNamespaceUUID)
	for namespaceUUID := range p.namespaces[publishInfo.HostNQN] {
		publishInfo.HostNVMeNamespaceUUIDs = append(publishInfo.HostNVMeNamespaceUUIDs, namespaceUUID)
	}
	p.m.Unlock()

	// Let other volumes be published after the list was made, which the core allows too.
	time.Sleep(20 * time.Millisecond)
	assert.NoError(t, driver.Unpublish(ctx, volConfig, publishInfo))
}

// TestNVMeEco_Publish_ConcurrentSameNodes verifies that a node keeps access to its volumes while other volumes on the
// same FlexVol are attached to and detached from that node
func TestNVMeEco_Publish_ConcurrentSameNodes(t *testing.T) {
	const numVolumes = 30
	const numNodes = 3

	sim := newNVMeEcoSimulator(t)
	driver, pool := newNVMeEcoSimulatorDriver(t, sim, numVolumes)
	volConfigs := createNVMeEcoVolumes(t, driver, pool, numVolumes)
	core := newNVMeEcoPublications()

	runConcurrently(t, numVolumes, func(id int) {
		node := fmt.Sprintf("node%d", id%numNodes)
		core.publish(t, driver, volConfigs[id], node)
		if id%2 == 0 {
			core.unpublish(t, driver, volConfigs[id], node)
			assert.NoError(t, driver.Destroy(ctx, volConfigs[id]))
		}
	})

	for id, volConfig := range volConfigs {
		if id%2 == 0 {
			assert.Empty(t, sim.find(volConfig.InternalName))
			continue
		}
		namespace := assertNVMeEcoVolumeExists(t, sim, volConfig)
		for node := 0; node < numNodes; node++ {
			assert.Equal(t, node == id%numNodes, sim.hasAccess(fmt.Sprintf("nqn.node%d", node), namespace.uuid),
				"Volume %d should be attached to its own node only", id)
		}
	}
	sim.assertConsistent(t)

	runConcurrently(t, numVolumes/2, func(id int) {
		volConfig := volConfigs[id*2+1]
		core.unpublish(t, driver, volConfig, fmt.Sprintf("node%d", (id*2+1)%numNodes))
		assert.NoError(t, driver.Destroy(ctx, volConfig))
	})
	assert.Empty(t, sim.volumes)
	assert.Empty(t, sim.maps)
	assert.Empty(t, sim.subsystems, "Unused subsystems should be deleted")
	sim.assertConsistent(t)
}

// ============================================================================
// Whole life of a volume
// ============================================================================

// TestNVMeEco_VolumeLifecycle runs every operation once, in the order in which a user would
func TestNVMeEco_VolumeLifecycle(t *testing.T) {
	sim := newNVMeEcoSimulator(t)
	driver, pool := newNVMeEcoSimulatorDriver(t, sim, 10)
	core := newNVMeEcoPublications()
	volConfigs := createNVMeEcoVolumes(t, driver, pool, 2)
	volConfig, neighbor := volConfigs[0], volConfigs[1]
	created := assertNVMeEcoVolumeExists(t, sim, volConfig)
	require.NoError(t, driver.Get(ctx, volConfig))

	// Attach, then snapshot the volume while it is in use.
	core.publish(t, driver, volConfig, "node0")
	assert.True(t, sim.hasAccess("nqn.node0", created.uuid))
	snapConfig := newNVMeEcoSnapshotConfig(volConfig, 0)
	snapshot, err := driver.CreateSnapshot(ctx, snapConfig, volConfig)
	require.NoError(t, err)
	assert.Equal(t, int64(nvmeEcoTestVolumeSize), snapshot.SizeBytes)
	assert.NotEmpty(t, snapshot.Created)
	sim.write(t, volConfig.InternalName)
	require.NoError(t, driver.Resize(ctx, volConfig, 2*nvmeEcoTestVolumeSize))

	// A clone gets the data of the snapshot, its own UUID, and no attachments.
	cloneConfig := newNVMeEcoVolConfig(2)
	cloneConfig.CloneSourceVolumeInternal = volConfig.InternalName
	cloneConfig.CloneSourceSnapshotInternal = snapConfig.InternalName
	cloneConfig.AccessInfo = volConfig.AccessInfo
	require.NoError(t, driver.CreateClone(ctx, volConfig, cloneConfig, pool))
	clone := assertNVMeEcoVolumeExists(t, sim, cloneConfig)
	assert.Equal(t, created.data, clone.data)
	assert.Equal(t, clone.uuid, cloneConfig.AccessInfo.NVMeNamespaceUUID)
	assert.NotEqual(t, created.uuid, clone.uuid)
	assert.Empty(t, cloneConfig.AccessInfo.NVMeSubsystemUUID)
	assert.False(t, sim.hasAccess("nqn.node0", clone.uuid))

	// A restore brings back the data and keeps everything else.
	require.NoError(t, driver.RestoreSnapshot(ctx, snapConfig, volConfig))
	restored := assertNVMeEcoVolumeExists(t, sim, volConfig)
	assert.Equal(t, created.data, restored.data)
	assert.Equal(t, created.uuid, restored.uuid, "Restore should keep the UUID")
	assert.Equal(t, created.comment, restored.comment, "Restore should keep the comment")
	assert.Equal(t, int64(2*nvmeEcoTestVolumeSize), restored.size, "Restore should keep the size")
	assert.True(t, sim.hasAccess("nqn.node0", restored.uuid), "Restore should keep the attachment")

	// Deleting the volume also deletes its snapshot, but nothing else.
	core.unpublish(t, driver, volConfig, "node0")
	assert.Empty(t, sim.subsystems)
	require.NoError(t, driver.Destroy(ctx, volConfig))
	assert.Error(t, driver.Get(ctx, volConfig))
	assertNVMeEcoVolumeExists(t, sim, neighbor)
	assertNVMeEcoVolumeExists(t, sim, cloneConfig)
	assert.Len(t, sim.volumes, 1)
	for _, volume := range sim.volumes {
		assert.Len(t, volume.namespaces, 2)
	}
	sim.assertConsistent(t)

	require.NoError(t, driver.Destroy(ctx, neighbor))
	require.NoError(t, driver.Destroy(ctx, cloneConfig))
	assert.Empty(t, sim.volumes)
	sim.assertConsistent(t)
}

// TestNVMeEco_GroupSnapshot_BesideOtherCalls verifies that the snapshots of a group hold the data of the same moment
// while other volumes on the same FlexVols are created and deleted
func TestNVMeEco_GroupSnapshot_BesideOtherCalls(t *testing.T) {
	const numVolumes = 6

	sim := newNVMeEcoSimulator(t)
	driver, pool := newNVMeEcoSimulatorDriver(t, sim, 5)
	volConfigs := createNVMeEcoVolumes(t, driver, pool, numVolumes*2)
	members := volConfigs[:numVolumes]
	data := make([]string, numVolumes)
	groupConfig := &storage.GroupSnapshotConfig{Name: "groupsnapshot-" + uuid.NewString()}
	for id, volConfig := range members {
		data[id] = assertNVMeEcoVolumeExists(t, sim, volConfig).data
		groupConfig.VolumeNames = append(groupConfig.VolumeNames, volConfig.Name)
	}

	runConcurrently(t, 1+numVolumes*2, func(id int) {
		switch {
		case id == 0:
			target, err := driver.GetGroupSnapshotTarget(ctx, members)
			if !assert.NoError(t, err) {
				return
			}
			assert.NoError(t, driver.CreateGroupSnapshot(ctx, groupConfig, target))
			for _, volConfig := range members {
				sim.write(t, volConfig.InternalName)
			}
			snapshots, err := driver.ProcessGroupSnapshot(ctx, groupConfig, members)
			assert.NoError(t, err)
			assert.Len(t, snapshots, numVolumes)
			for _, snapshot := range snapshots {
				assert.Equal(t, snapshots[0].Created, snapshot.Created)
			}
		case id <= numVolumes:
			assert.NoError(t, driver.Destroy(ctx, volConfigs[numVolumes+id-1]))
		default:
			assert.NoError(t, driver.Create(ctx, newNVMeEcoVolConfig(100+id), pool, nil))
		}
	})

	for id, volConfig := range members {
		snapshots, err := driver.GetSnapshots(ctx, volConfig)
		require.NoError(t, err)
		require.Len(t, snapshots, 1)
		assert.NoError(t, driver.RestoreSnapshot(ctx, snapshots[0].Config, volConfig))
		assert.Equal(t, data[id], assertNVMeEcoVolumeExists(t, sim, volConfig).data)
	}
	for name, volume := range sim.volumes {
		assert.Empty(t, volume.snapshots, "FlexVol %s should have no snapshot left", name)
	}
	assert.Empty(t, sim.groups)
	sim.assertConsistent(t)
}
