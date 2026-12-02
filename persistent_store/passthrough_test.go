// Copyright 2025 NetApp, Inc. All Rights Reserved.

package persistentstore

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netapp/trident/config"
	"github.com/netapp/trident/pkg/convert"
	"github.com/netapp/trident/storage"
	sa "github.com/netapp/trident/storage_attribute"
	sc "github.com/netapp/trident/storage_class"
	drivers "github.com/netapp/trident/storage_drivers"
	fakedriver "github.com/netapp/trident/storage_drivers/fake"
	testutils "github.com/netapp/trident/storage_drivers/fake/test_utils"
	"github.com/netapp/trident/utils/models"
)

func getFakeBackend() *storage.StorageBackend {
	return getFakeBackendWithName("fake_backend")
}

func getFakeBackendWithName(name string) *storage.StorageBackend {
	fakeConfig := drivers.FakeStorageDriverConfig{
		CommonStorageDriverConfig: &drivers.CommonStorageDriverConfig{
			Version:           drivers.ConfigVersion,
			StorageDriverName: config.FakeStorageDriverName,
		},
		Protocol:     config.File,
		Pools:        testutils.GenerateFakePools(2),
		InstanceName: name,
	}

	fakeStorageDriver := fakedriver.NewFakeStorageDriver(ctx(), fakeConfig)
	fakeBackend, _ := storage.NewStorageBackend(ctx(), fakeStorageDriver)
	return fakeBackend
}

func getFakeVolume(fakeBackend *storage.StorageBackend) *storage.Volume {
	return getFakeVolumeWithName("fake_volume", fakeBackend)
}

func getFakeVolumeWithName(name string, fakeBackend *storage.StorageBackend) *storage.Volume {
	volumeConfig := &storage.VolumeConfig{
		Name:         name,
		InternalName: name + "_internal",
	}

	p, _ := fakeBackend.StoragePools().Load("pool-0")
	return storage.NewVolume(volumeConfig, fakeBackend.BackendUUID(), p.(storage.Pool).Name(), false,
		storage.VolumeStateOnline)
}

func getFakeVolumeTransaction() *storage.VolumeTransaction {
	return getFakeVolumeTransactionWithName("fake_volume")
}

func getFakeVolumeTransactionWithName(name string) *storage.VolumeTransaction {
	volumeConfig := &storage.VolumeConfig{
		Name:         name,
		InternalName: name + "_internal",
	}
	snapshotConfig := &storage.SnapshotConfig{}

	return &storage.VolumeTransaction{
		Config:         volumeConfig,
		SnapshotConfig: snapshotConfig,
		Op:             storage.AddVolume,
	}
}

func getFakeStorageClass() *sc.StorageClass {
	return getFakeStorageClassWithName("fake_sc", 40, true, "thin")
}

func getFakeStorageClassWithName(name string, iops int, snapshots bool, provType string) *sc.StorageClass {
	scConfig := &sc.Config{
		Version: config.OrchestratorAPIVersion,
		Name:    name,
		Attributes: map[string]sa.Request{
			sa.IOPS:             sa.NewIntRequest(iops),
			sa.Snapshots:        sa.NewBoolRequest(snapshots),
			sa.ProvisioningType: sa.NewStringRequest(provType),
		},
	}
	return sc.New(scConfig)
}

func getFakeNode() *models.Node {
	return &models.Node{
		Name:    "testNode",
		IQN:     "myIQN",
		IPs:     []string{"1.1.1.1", "2.2.2.2"},
		Deleted: false,
	}
}

func getFakeSnapshot() *storage.Snapshot {
	snapConfig := &storage.SnapshotConfig{
		Version:            config.OrchestratorAPIVersion,
		Name:               "snap1",
		InternalName:       "snap1",
		VolumeName:         "vol1",
		VolumeInternalName: "trident_vol1",
	}
	return &storage.Snapshot{
		Config:    snapConfig,
		Created:   time.Now().UTC().Format(convert.TimestampFormat),
		SizeBytes: 1000000000,
		State:     storage.SnapshotStateOnline,
	}
}

func newPassthroughClient() *PassthroughClient {
	return &PassthroughClient{
		bootBackends: make([]*storage.BackendPersistent, 0),
		liveBackends: make(map[string]storage.Backend),
		version: &config.PersistentStateVersion{
			PersistentStoreVersion: "passthrough",
			OrchestratorAPIVersion: config.OrchestratorAPIVersion,
		},
	}
}

func TestPassthroughClient_NewPassthroughClientSingleFile(t *testing.T) {
	var configPath string
	if runtime.GOOS == "windows" {
		configPath = os.Getenv("TEMP") + "\\fake_backend"
	} else {
		configPath = "/tmp/fake_backend"
	}
	backendJSON, _ := getFakeBackend().ConstructPersistent(ctx()).MarshalConfig()
	err := os.WriteFile(configPath, []byte(backendJSON), 0o644)
	if err != nil {
		t.Error(err.Error())
	}

	p, err := NewPassthroughClient(configPath)

	if p == nil || err != nil {
		t.Errorf("Failed to create a working passthrough client! %v", err)
	}
	if len(p.bootBackends) != 1 {
		t.Error("Passthrough client failed to initialize one backend!")
	}
	if len(p.liveBackends) != 0 {
		t.Error("Passthrough client should not have created a live backend!")
	}
	err = os.Remove(configPath)
	if err != nil {
		t.Fatalf("could not remove file: %v", err)
	}
}

func TestPassthroughClient_NewPassthroughClientDirectory(t *testing.T) {
	configPath := "/tmp/fake_backends"
	if err := os.MkdirAll(configPath, 0o755); err != nil {
		t.Errorf("Error creating dir path: %v %v", configPath, err)
	}
	backend1JSON, _ := getFakeBackend().ConstructPersistent(ctx()).MarshalConfig()
	err := os.WriteFile(configPath+"/backend1", []byte(backend1JSON), 0o644)
	if err != nil {
		t.Error(err.Error())
	}
	backend2JSON, _ := getFakeBackend().ConstructPersistent(ctx()).MarshalConfig()
	err = os.WriteFile(configPath+"/backend2", []byte(backend2JSON), 0o644)
	if err != nil {
		t.Error(err.Error())
	}

	p, err := NewPassthroughClient(configPath)

	if p == nil || err != nil {
		t.Errorf("Failed to create a working passthrough client! %v", err)
	}
	if len(p.bootBackends) != 2 {
		t.Error("Passthrough client failed to initialize two backends!")
	}
	if len(p.liveBackends) != 0 {
		t.Error("Passthrough client should not have created a live backend!")
	}
	err = os.Remove(configPath + "/backend1")
	if err != nil {
		t.Fatalf("could not remove file: %v", err)
	}
	err = os.Remove(configPath + "/backend2")
	if err != nil {
		t.Fatalf("could not remove file: %v", err)
	}
	err = os.Remove(configPath)
	if err != nil {
		t.Fatalf("could not remove file: %v", err)
	}
}

func TestPassthroughClient_GetType(t *testing.T) {
	p := newPassthroughClient()

	storeType := p.GetType()

	if storeType != PassthroughStore {
		t.Error("Passthrough client returned the wrong type!")
	}
}

func TestPassthroughClient_Stop(t *testing.T) {
	p := newPassthroughClient()
	fakeBackend := getFakeBackend()
	if err := p.AddBackend(ctx(), fakeBackend); err != nil {
		t.Errorf("Failure adding backend: %v %v", fakeBackend, err)
	}
	if len(p.liveBackends) == 0 {
		t.Error("Could not add backend to passthrough client!")
	}

	if err := p.Stop(); err != nil {
		t.Errorf("Error stopping passthrough client: %v %v", p, err)
	}

	if len(p.liveBackends) != 0 {
		t.Errorf("Passthrough client failed to stop!")
	}
}

func TestPassthroughClient_GetConfig(t *testing.T) {
	p := newPassthroughClient()

	result := p.GetConfig()

	expected := &ClientConfig{}
	if *result != *expected {
		t.Error("Passthrough client returned unexpected config!")
	}
}

func TestPassthroughClient_GetVersion(t *testing.T) {
	p := newPassthroughClient()

	result, _ := p.GetVersion(ctx())

	expected := &config.PersistentStateVersion{
		PersistentStoreVersion: "passthrough",
		OrchestratorAPIVersion: config.OrchestratorAPIVersion,
	}
	if *result != *expected {
		t.Error("Passthrough client returned unexpected version!")
	}
}

func TestPassthroughClient_SetVersion(t *testing.T) {
	p := newPassthroughClient()

	if err := p.SetVersion(ctx(), &config.PersistentStateVersion{
		PersistentStoreVersion: "invalid",
		OrchestratorAPIVersion: "unknown",
	}); err != nil {
		t.Errorf("Error setting version: %v", err)
	}

	result, _ := p.GetVersion(ctx())
	expected := &config.PersistentStateVersion{
		PersistentStoreVersion: "passthrough",
		OrchestratorAPIVersion: config.OrchestratorAPIVersion,
	}
	if *result != *expected {
		t.Error("Passthrough client returned unexpected version!")
	}
}

func TestPassthroughClient_AddBackend(t *testing.T) {
	p := newPassthroughClient()
	fakeBackend := getFakeBackend()

	err := p.AddBackend(ctx(), fakeBackend)
	if err != nil {
		t.Error("Could not add backend to passthrough client!")
	}
	if len(p.liveBackends) != 1 {
		t.Error("Could not add backend to passthrough client!")
	}

	if err := p.AddBackend(ctx(), fakeBackend); err != nil {
		t.Errorf("Failure adding backend: %v %v", fakeBackend, err)
	}
	if len(p.liveBackends) != 1 {
		t.Error("Added backend a second time to passthrough client!")
	}
}

func TestPassthroughClient_GetBackend(t *testing.T) {
	p := newPassthroughClient()
	fakeBackend := getFakeBackend()
	if err := p.AddBackend(ctx(), fakeBackend); err != nil {
		t.Errorf("Error adding backend: %v %v", fakeBackend, err)
	}
	result, err := p.GetBackend(ctx(), fakeBackend.Name())
	if err != nil {
		t.Fatal("Could not get backend from passthrough client!")
	}
	if result.Name != fakeBackend.Name() {
		t.Error("Got incorrect backend from passthrough client!")
	}
}

func TestPassthroughClient_GetBackendNonexistent(t *testing.T) {
	p := newPassthroughClient()
	fakeBackend := getFakeBackend()

	result, err := p.GetBackend(ctx(), fakeBackend.Name())

	if result != nil || err == nil {
		t.Error("Got incorrect backend from passthrough client!")
	}
}

func TestPassthroughClient_UpdateBackend(t *testing.T) {
	p := newPassthroughClient()
	fakeBackend := getFakeBackend()
	if err := p.AddBackend(ctx(), fakeBackend); err != nil {
		t.Errorf("Error adding backend: %v %v", fakeBackend, err)
	}
	fakeBackend.SetState(storage.Deleting)

	err := p.UpdateBackend(ctx(), fakeBackend)
	if err != nil {
		t.Error("Could not update backend on passthrough client!")
	}
	result, err := p.GetBackend(ctx(), fakeBackend.Name())
	if err != nil {
		t.Fatal("Could not get backend from passthrough client!")
	}
	if !result.State.IsDeleting() {
		t.Error("Backend not updated on passthrough client!")
	}
}

func TestPassthroughClient_UpdateBackendNonexistent(t *testing.T) {
	p := newPassthroughClient()
	fakeBackend := getFakeBackend()

	err := p.UpdateBackend(ctx(), fakeBackend)

	if err == nil {
		t.Error("Backend update should have failed on passthrough client!")
	}
}

func TestPassthroughClient_DeleteBackend(t *testing.T) {
	p := newPassthroughClient()
	fakeBackend := getFakeBackend()
	if err := p.AddBackend(ctx(), fakeBackend); err != nil {
		t.Errorf("Failure adding backend: %v %v", fakeBackend, err)
	}
	if len(p.liveBackends) != 1 {
		t.Error("Could not add backend to passthrough client!")
	}

	err := p.DeleteBackend(ctx(), fakeBackend)
	if err != nil {
		t.Error("Could not delete backend on passthrough client!")
	}
	if len(p.liveBackends) != 0 {
		t.Error("Could not delete backend on passthrough client!")
	}
}

func TestPassthroughClient_DeleteBackendNonexistent(t *testing.T) {
	p := newPassthroughClient()
	fakeBackend := getFakeBackend()

	err := p.DeleteBackend(ctx(), fakeBackend)
	if err != nil {
		t.Error("Backend delete should have succeeded on passthrough client!")
	}
}

func TestPassthroughClient_GetBackends(t *testing.T) {
	p := newPassthroughClient()
	fakeBackend1 := getFakeBackend()
	fakeBackend1.SetName("fake1")
	p.bootBackends = append(p.bootBackends, fakeBackend1.ConstructPersistent(ctx()))
	fakeBackend2 := getFakeBackend()
	fakeBackend2.SetName("fake2")
	p.bootBackends = append(p.bootBackends, fakeBackend2.ConstructPersistent(ctx()))

	result, err := p.GetBackends(ctx())
	if err != nil {
		t.Error("Could not get backends from passthrough client!")
	}
	if len(result) != 2 {
		t.Error("Got wrong number of boot backends from passthrough client!")
	}
	if len(p.liveBackends) != 0 {
		t.Error("Got wrong number of live backends from passthrough client!")
	}
}

func TestPassthroughClient_GetBackendsNonexistent(t *testing.T) {
	p := newPassthroughClient()
	fakeBackend := getFakeBackend()
	if err := p.AddBackend(ctx(), fakeBackend); err != nil {
		t.Errorf("Failure adding backend: %v %v", fakeBackend, err)
	}
	result, err := p.GetBackends(ctx())
	if err != nil {
		t.Error("Could not get backends from passthrough client!")
	}
	if len(result) != 0 {
		t.Error("Got wrong number of backends from passthrough client!")
	}
}

func TestPassthroughClient_DeleteBackends(t *testing.T) {
	p := newPassthroughClient()
	fakeBackend1 := getFakeBackend()
	fakeBackend1.SetName("fake1")
	if err := p.AddBackend(ctx(), fakeBackend1); err != nil {
		t.Errorf("Failure adding backend: %v %v", fakeBackend1, err)
	}
	p.bootBackends = append(p.bootBackends, fakeBackend1.ConstructPersistent(ctx()))
	fakeBackend2 := getFakeBackend()
	fakeBackend2.SetName("fake2")
	if err := p.AddBackend(ctx(), fakeBackend2); err != nil {
		t.Errorf("Failure adding backend: %v %v", fakeBackend2, err)
	}
	p.bootBackends = append(p.bootBackends, fakeBackend2.ConstructPersistent(ctx()))

	err := p.DeleteBackends(ctx())
	if err != nil {
		t.Error("Could not delete backends from passthrough client!")
	}
	if len(p.liveBackends) != 0 {
		t.Error("Could not delete live backends from passthrough client!")
	}
	if len(p.bootBackends) != 2 {
		t.Error("Got wrong number of boot backends from passthrough client!")
	}
}

func TestPassthroughClient_DeleteBackendsNonexistent(t *testing.T) {
	p := newPassthroughClient()

	err := p.DeleteBackends(ctx())
	if err != nil {
		t.Error("Could not delete backends from passthrough client!")
	}
	backends, _ := p.GetBackends(ctx())
	if len(backends) != 0 {
		t.Error("Could not delete backends from passthrough client!")
	}
}

func TestPassthroughClient_AddVolume(t *testing.T) {
	p := newPassthroughClient()
	fakeBackend := getFakeBackend()
	if err := p.AddBackend(ctx(), fakeBackend); err != nil {
		t.Errorf("Failure adding backend: %v %v", fakeBackend, err)
	}
	fakeVolume := getFakeVolume(fakeBackend)

	err := p.AddVolume(ctx(), fakeVolume)
	if err != nil {
		t.Error("Could not add volume to passthrough client!")
	}
}

func TestPassthroughClient_GetVolume(t *testing.T) {
	p := newPassthroughClient()
	fakeBackend := getFakeBackend()
	if err := p.AddBackend(ctx(), fakeBackend); err != nil {
		t.Errorf("Failure adding backend: %v %v", fakeBackend, err)
	}
	fakeVolume := getFakeVolume(fakeBackend)
	if err := p.AddVolume(ctx(), fakeVolume); err != nil {
		t.Errorf("Error adding volume: %v %v", fakeVolume, err)
	}
	vol, err := p.GetVolume(ctx(), "fake_volume")

	if vol != nil || err == nil {
		t.Error("Get volume should have failed on passthrough client!")
	}
}

func TestPassthroughClient_GetVolumeNonexistent(t *testing.T) {
	p := newPassthroughClient()
	fakeBackend := getFakeBackend()
	if err := p.AddBackend(ctx(), fakeBackend); err != nil {
		t.Errorf("Failure adding backend: %v %v", fakeBackend, err)
	}
	vol, err := p.GetVolume(ctx(), "fake_volume")

	if vol != nil || err == nil {
		t.Error("Get volume should have failed on passthrough client!")
	}
}

func TestPassthroughClient_UpdateVolume(t *testing.T) {
	p := newPassthroughClient()
	fakeBackend := getFakeBackend()
	if err := p.AddBackend(ctx(), fakeBackend); err != nil {
		t.Errorf("Failure adding backend: %v %v", fakeBackend, err)
	}
	fakeVolume := getFakeVolume(fakeBackend)
	if err := p.AddVolume(ctx(), fakeVolume); err != nil {
		t.Errorf("Error adding volume: %v %v", fakeVolume, err)
	}
	err := p.UpdateVolume(ctx(), fakeVolume)
	if err != nil {
		t.Error("Could not update volume on passthrough client!")
	}
}

func TestPassthroughClient_UpdateVolumeNodeConfig(t *testing.T) {
	p := newPassthroughClient()
	names := []string{"a"}
	err := p.UpdateVolumeNodeConfig(ctx(), "any-volume", &models.NodeVolumeUpdate{LUKSPassphraseNames: &names})
	if err != nil {
		t.Error("UpdateVolumeNodeConfig must be a no-op on the passthrough client, not an error")
	}
}

func TestPassthroughClient_UpdateVolumeNonexistent(t *testing.T) {
	p := newPassthroughClient()
	fakeBackend := getFakeBackend()
	if err := p.AddBackend(ctx(), fakeBackend); err != nil {
		t.Errorf("Failure adding backend: %v %v", fakeBackend, err)
	}
	fakeVolume := getFakeVolume(fakeBackend)

	err := p.UpdateVolume(ctx(), fakeVolume)
	if err != nil {
		t.Error("Could not update volume on passthrough client!")
	}
}

func TestPassthroughClient_DeleteVolume(t *testing.T) {
	p := newPassthroughClient()
	fakeBackend := getFakeBackend()
	if err := p.AddBackend(ctx(), fakeBackend); err != nil {
		t.Errorf("Failure adding backend: %v %v", fakeBackend, err)
	}
	fakeVolume := getFakeVolume(fakeBackend)
	if err := p.AddVolume(ctx(), fakeVolume); err != nil {
		t.Errorf("Error adding volume: %v %v", fakeVolume, err)
	}

	err := p.DeleteVolume(ctx(), fakeVolume)
	if err != nil {
		t.Error("Could not delete volume from passthrough client!")
	}
}

func TestPassthroughClient_DeleteVolumeNonexistent(t *testing.T) {
	p := newPassthroughClient()
	fakeBackend := getFakeBackend()
	if err := p.AddBackend(ctx(), fakeBackend); err != nil {
		t.Errorf("Failure adding backend: %v %v", fakeBackend, err)
	}
	fakeVolume := getFakeVolume(fakeBackend)

	err := p.DeleteVolume(ctx(), fakeVolume)
	if err != nil {
		t.Error("Could not delete volume on passthrough client!")
	}
}

func TestPassthroughClient_DeleteVolumes(t *testing.T) {
	p := newPassthroughClient()
	fakeBackend := getFakeBackend()
	if err := p.AddBackend(ctx(), fakeBackend); err != nil {
		t.Errorf("Failure adding backend: %v %v", fakeBackend, err)
	}
	fakeVolume := getFakeVolume(fakeBackend)
	if err := p.AddVolume(ctx(), fakeVolume); err != nil {
		t.Errorf("Error adding volume: %v %v", fakeVolume, err)
	}
	err := p.DeleteVolumes(ctx())
	if err != nil {
		t.Error("Could not delete volumes on passthrough client!")
	}
}

func TestPassthroughClient_DeleteVolumesNonexistent(t *testing.T) {
	p := newPassthroughClient()
	fakeBackend := getFakeBackend()
	if err := p.AddBackend(ctx(), fakeBackend); err != nil {
		t.Errorf("Failure adding backend: %v %v", fakeBackend, err)
	}
	err := p.DeleteVolumes(ctx())
	if err != nil {
		t.Error("Could not delete volumes on passthrough client!")
	}
}

func TestPassthroughClient_GetVolumes(t *testing.T) {
	p := newPassthroughClient()
	fakeBackend := getFakeBackend()

	volConfig := &storage.VolumeConfig{
		Name:         "fake_volume_1",
		InternalName: "fake_volume_1",
		Size:         "1000000000",
	}
	pool, _ := fakeBackend.StoragePools().Load("pool-0")
	err := fakeBackend.Driver().Create(ctx(), volConfig, pool.(storage.Pool), make(map[string]sa.Request))
	if err != nil {
		t.Error(err)
	}

	volConfig = &storage.VolumeConfig{
		Name:         "fake_volume_2",
		InternalName: "fake_volume_2",
		Size:         "2000000000",
	}
	err = fakeBackend.Driver().Create(ctx(), volConfig, pool.(storage.Pool), make(map[string]sa.Request))
	if err != nil {
		t.Error(err)
	}

	if err := p.AddBackend(ctx(), fakeBackend); err != nil {
		t.Errorf("Failure adding backend: %v %v", fakeBackend, err)
	}
	result, err := p.GetVolumes(ctx())
	if err != nil {
		t.Error("Could not get volumes from passthrough client!")
	}
	volMap := make(map[string]*storage.VolumeExternal)
	for _, vol := range result {
		volMap[vol.Config.Name] = vol
	}
	if _, ok := volMap["fake_volume_1"]; !ok {
		t.Error("Could not get fake_volume_1 from passthrough client!")
	}
	if _, ok := volMap["fake_volume_2"]; !ok {
		t.Error("Could not get fake_volume_2 from passthrough client!")
	}
	if len(volMap) != 2 {
		t.Error("Got wrong number of volumes from passthrough client!")
	}
}

func TestPassthroughClient_GetVolumesNonexistent(t *testing.T) {
	p := newPassthroughClient()
	fakeBackend := getFakeBackend()
	if err := p.AddBackend(ctx(), fakeBackend); err != nil {
		t.Errorf("Failure adding backend: %v %v", fakeBackend, err)
	}
	result, err := p.GetVolumes(ctx())
	if err != nil {
		t.Error("Could not get volumes from passthrough client!")
	}
	if len(result) != 0 {
		t.Error("Got wrong number of volumes from passthrough client!")
	}
}

func TestPassthroughClient_AddVolumeTransaction(t *testing.T) {
	p := newPassthroughClient()
	fakeBackend := getFakeBackend()
	if err := p.AddBackend(ctx(), fakeBackend); err != nil {
		t.Errorf("Failure adding backend: %v %v", fakeBackend, err)
	}
	fakeTransaction := getFakeVolumeTransaction()

	err := p.AddVolumeTransaction(ctx(), fakeTransaction)
	if err != nil {
		t.Error("Could not add volume transaction to passthrough client!")
	}
}

func TestPassthroughClient_GetVolumeTransactions(t *testing.T) {
	p := newPassthroughClient()
	fakeBackend := getFakeBackend()
	if err := p.AddBackend(ctx(), fakeBackend); err != nil {
		t.Errorf("Failure adding backend: %v %v", fakeBackend, err)
	}
	fakeTransaction := getFakeVolumeTransaction()
	if err := p.AddVolumeTransaction(ctx(), fakeTransaction); err != nil {
		t.Errorf("Error adding volume transaction: %v %v", fakeTransaction, err)
	}
	result, err := p.GetVolumeTransactions(ctx())
	if err != nil {
		t.Error("Could not get volume transactions from passthrough client!")
	}
	if len(result) != 0 {
		t.Error("Did not expect to get volume transaction from passthrough client!")
	}
}

func TestPassthroughClient_GetExistingVolumeTransaction(t *testing.T) {
	p := newPassthroughClient()
	fakeBackend := getFakeBackend()
	if err := p.AddBackend(ctx(), fakeBackend); err != nil {
		t.Errorf("Failure adding backend: %v %v", fakeBackend, err)
	}
	fakeTransaction := getFakeVolumeTransaction()
	if err := p.AddVolumeTransaction(ctx(), fakeTransaction); err != nil {
		t.Errorf("Error adding volume transaction: %v %v", fakeTransaction, err)
	}
	result, err := p.GetVolumeTransaction(ctx(), fakeTransaction)
	if err != nil {
		t.Error("Could not get volume transaction from passthrough client!")
	}
	if result != nil {
		t.Error("Did not expect to get volume transaction from passthrough client!")
	}
}

func TestPassthroughClient_DeleteVolumeTransaction(t *testing.T) {
	p := newPassthroughClient()
	fakeBackend := getFakeBackend()
	if err := p.AddBackend(ctx(), fakeBackend); err != nil {
		t.Errorf("Failure adding backend: %v %v", fakeBackend, err)
	}
	fakeTransaction := getFakeVolumeTransaction()
	if err := p.AddVolumeTransaction(ctx(), fakeTransaction); err != nil {
		t.Errorf("Error adding volume transaction: %v %v", fakeTransaction, err)
	}

	err := p.DeleteVolumeTransaction(ctx(), fakeTransaction)
	if err != nil {
		t.Error("Could not delete volume transaction from passthrough client!")
	}
}

func TestPassthroughClient_AddStorageClass(t *testing.T) {
	p := newPassthroughClient()
	fakeBackend := getFakeBackend()
	if err := p.AddBackend(ctx(), fakeBackend); err != nil {
		t.Errorf("Failure adding backend: %v %v", fakeBackend, err)
	}
	fakeSC := getFakeStorageClass()

	err := p.AddStorageClass(ctx(), fakeSC)
	if err != nil {
		t.Error("Could not add storage class to passthrough client!")
	}
}

func TestPassthroughClient_GetStorageClass(t *testing.T) {
	p := newPassthroughClient()
	fakeBackend := getFakeBackend()
	if err := p.AddBackend(ctx(), fakeBackend); err != nil {
		t.Errorf("Failure adding backend: %v %v", fakeBackend, err)
	}
	fakeSC := getFakeStorageClass()
	if err := p.AddStorageClass(ctx(), fakeSC); err != nil {
		t.Errorf("Failure adding storage class: %v %v", fakeSC, err)
	}
	result, err := p.GetStorageClass(ctx(), fakeSC.GetName())

	if result != nil || err == nil {
		t.Error("Did not expect to get storage class from passthrough client!")
	}
}

func TestPassthroughClient_GetStorageClasses(t *testing.T) {
	p := newPassthroughClient()
	fakeBackend := getFakeBackend()
	if err := p.AddBackend(ctx(), fakeBackend); err != nil {
		t.Errorf("Failure adding backend: %v %v", fakeBackend, err)
	}
	fakeSC := getFakeStorageClass()
	if err := p.AddStorageClass(ctx(), fakeSC); err != nil {
		t.Errorf("Failure adding storage class: %v %v", fakeSC, err)
	}
	result, err := p.GetStorageClasses(ctx())
	if err != nil {
		t.Error("Could not get storage classes from passthrough client!")
	}
	if len(result) != 0 {
		t.Error("Did not expect to get storage classes from passthrough client!")
	}
}

func TestPassthroughClient_DeleteStorageClass(t *testing.T) {
	p := newPassthroughClient()
	fakeBackend := getFakeBackend()
	if err := p.AddBackend(ctx(), fakeBackend); err != nil {
		t.Errorf("Failure adding backend: %v %v", fakeBackend, err)
	}
	fakeSC := getFakeStorageClass()
	if err := p.AddStorageClass(ctx(), fakeSC); err != nil {
		t.Errorf("Failure adding storage class: %v %v", fakeSC, err)
	}

	err := p.DeleteStorageClass(ctx(), fakeSC)
	if err != nil {
		t.Error("Could not delete storage class from passthrough client!")
	}
}

func TestPassthroughClient_AddNode(t *testing.T) {
	p := newPassthroughClient()
	fakeNode := getFakeNode()

	err := p.AddOrUpdateNode(ctx(), fakeNode)
	if err != nil {
		t.Error("Could not add node to passthrough client!")
	}
}

func TestPassthroughClient_GetNode(t *testing.T) {
	p := newPassthroughClient()
	fakeNode := getFakeNode()
	if err := p.AddOrUpdateNode(ctx(), fakeNode); err != nil {
		t.Errorf("Failure adding or updating node: %v %v", fakeNode, err)
	}
	result, err := p.GetNode(ctx(), fakeNode.Name)

	if result != nil || err == nil {
		t.Error("Did not expect to get node from passthrough client!")
	}
}

func TestPassthroughClient_GetNodes(t *testing.T) {
	p := newPassthroughClient()
	fakeNode := getFakeNode()
	if err := p.AddOrUpdateNode(ctx(), fakeNode); err != nil {
		t.Errorf("Failure adding or updating node: %v %v", fakeNode, err)
	}
	result, err := p.GetNodes(ctx())
	if err != nil {
		t.Error("Could not get nodes from passthrough client!")
	}
	if len(result) != 0 {
		t.Error("Did not expect to get nodes from passthrough client!")
	}
}

func TestPassthroughClient_DeleteNode(t *testing.T) {
	p := newPassthroughClient()
	fakeNode := getFakeNode()
	if err := p.AddOrUpdateNode(ctx(), fakeNode); err != nil {
		t.Errorf("Failure adding or updating node: %v %v", fakeNode, err)
	}

	err := p.DeleteNode(ctx(), fakeNode)
	if err != nil {
		t.Error("Could not delete node from passthrough client!")
	}
}

func TestPassthroughClient_AddSnapshot(t *testing.T) {
	p := newPassthroughClient()
	fakeSnapshot := getFakeSnapshot()

	err := p.AddSnapshot(ctx(), fakeSnapshot)
	if err != nil {
		t.Error("Could not add snapshot to passthrough client!")
	}
}

func TestPassthroughClient_GetSnapshot(t *testing.T) {
	p := newPassthroughClient()
	fakeSnapshot := getFakeSnapshot()
	_ = p.AddSnapshot(ctx(), fakeSnapshot)

	result, err := p.GetSnapshot(ctx(), fakeSnapshot.Config.VolumeName, fakeSnapshot.Config.Name)

	if result != nil || err == nil {
		t.Error("Did not expect to get snapshot from passthrough client!")
	}
}

func TestPassthroughClient_GetSnapshots(t *testing.T) {
	p := newPassthroughClient()
	fakeSnapshot := getFakeSnapshot()
	_ = p.AddSnapshot(ctx(), fakeSnapshot)

	result, err := p.GetSnapshots(ctx())
	if err != nil {
		t.Error("Could not get snapshots from passthrough client!")
	}
	if len(result) != 0 {
		t.Error("Did not expect to get snapshots from passthrough client!")
	}
}

func TestPassthroughClient_DeleteSnapshot(t *testing.T) {
	p := newPassthroughClient()
	fakeSnapshot := getFakeSnapshot()
	_ = p.AddSnapshot(ctx(), fakeSnapshot)

	err := p.DeleteSnapshot(ctx(), fakeSnapshot)
	if err != nil {
		t.Error("Could not delete snapshot from passthrough client!")
	}
}

func TestPassthroughClient_DeleteSnapshots(t *testing.T) {
	p := newPassthroughClient()
	fakeSnapshot := getFakeSnapshot()
	_ = p.AddSnapshot(ctx(), fakeSnapshot)

	err := p.DeleteSnapshots(ctx())
	if err != nil {
		t.Error("Could not delete snapshots from passthrough client!")
	}
}

func TestPassthroughClient_GetAutogrowPolicy(t *testing.T) {
	p := newPassthroughClient()

	tests := []struct {
		name          string
		policyName    string
		expectError   bool
		errorContains string
	}{
		{
			name:          "Get any policy returns not supported error",
			policyName:    "test-policy",
			expectError:   true,
			errorContains: "Unable to find key",
		},
		{
			name:          "Get with empty policy name",
			policyName:    "",
			expectError:   true,
			errorContains: "Unable to find key",
		},
		{
			name:          "Get with special characters in name",
			policyName:    "policy-with-special_chars.123",
			expectError:   true,
			errorContains: "Unable to find key",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			policy, err := p.GetAutogrowPolicy(ctx(), tt.policyName)

			if tt.expectError {
				if err == nil {
					t.Error("Expected error but got none")
				}
				if policy != nil {
					t.Error("Expected nil policy but got non-nil")
				}
				if tt.errorContains != "" {
					if err != nil && err.Error() != "" {
						found := false
						if err.Error() == tt.errorContains {
							found = true
						}
						// Also check if it contains the substring
						if !found {
							t.Errorf("Expected error to contain '%s', got '%s'", tt.errorContains, err.Error())
						}
					}
				}
			} else {
				if err != nil {
					t.Errorf("Expected no error but got: %v", err)
				}
			}
		})
	}
}

func TestPassthroughClient_GetObjectStore(t *testing.T) {
	p := newPassthroughClient()

	store, err := p.GetObjectStore(ctx(), "store")
	if !MatchKeyNotFoundErr(err) {
		t.Errorf("Expected key-not-found error but got: %v", err)
	}
	if store != nil {
		t.Errorf("Expected nil store but got: %v", store)
	}
}

func TestPassthroughClient_GetObjectStores(t *testing.T) {
	p := newPassthroughClient()

	stores, err := p.GetObjectStores(ctx())
	if err != nil {
		t.Errorf("Expected no error but got: %v", err)
	}
	if stores == nil {
		t.Error("Expected non-nil slice but got nil")
	}
	if len(stores) != 0 {
		t.Errorf("Expected empty slice but got %d stores", len(stores))
	}
}

func TestPassthroughClient_GetBuckets(t *testing.T) {
	p := newPassthroughClient()

	buckets, err := p.GetBuckets(ctx())
	if err != nil {
		t.Errorf("Expected no error but got: %v", err)
	}
	if buckets == nil {
		t.Error("Expected non-nil slice but got nil")
	}
	if len(buckets) != 0 {
		t.Errorf("Expected empty slice but got %d buckets", len(buckets))
	}

	accesses, err := p.GetBucketAccesses(ctx())
	if err != nil {
		t.Errorf("Expected no error but got: %v", err)
	}
	if accesses == nil {
		t.Error("Expected non-nil slice but got nil")
	}
	if len(accesses) != 0 {
		t.Errorf("Expected empty slice but got %d bucket accesses", len(accesses))
	}
}

func TestPassthroughClient_GetAutogrowPolicies(t *testing.T) {
	p := newPassthroughClient()

	// GetAutogrowPolicies always returns empty slice, no error
	policies, err := p.GetAutogrowPolicies(ctx())

	if err != nil {
		t.Errorf("Expected no error but got: %v", err)
	}
	if policies == nil {
		t.Error("Expected non-nil slice but got nil")
	}
	if len(policies) != 0 {
		t.Errorf("Expected empty slice but got %d policies", len(policies))
	}
}

func TestPassthroughClient_GetAutogrowPolicies_MultipleCallsConsistent(t *testing.T) {
	p := newPassthroughClient()

	// Call multiple times to ensure consistent behavior
	for i := 0; i < 3; i++ {
		policies, err := p.GetAutogrowPolicies(ctx())

		if err != nil {
			t.Errorf("Call %d: Expected no error but got: %v", i+1, err)
		}
		if policies == nil {
			t.Errorf("Call %d: Expected non-nil slice but got nil", i+1)
		}
		if len(policies) != 0 {
			t.Errorf("Call %d: Expected empty slice but got %d policies", i+1, len(policies))
		}
	}
}

// TestPassthroughClient_Initialize pins that the passthrough store needs an existing config path, loads every
// regular file in a directory while skipping subdirectories, and fails on a file it cannot convert.
func TestPassthroughClient_Initialize(t *testing.T) {
	backendJSON, err := getFakeBackend().ConstructPersistent(ctx()).MarshalConfig()
	require.NoError(t, err, "the fake backend config must marshal")

	tests := []struct {
		name         string
		path         func(t *testing.T) string
		wantBackends int
		assertErr    assert.ErrorAssertionFunc
	}{
		{
			name:      "empty path",
			path:      func(*testing.T) string { return "" },
			assertErr: errContains("config path must be specified"),
		},
		{
			name:      "missing path",
			path:      func(t *testing.T) string { return filepath.Join(t.TempDir(), "missing") },
			assertErr: errContains("config path does not exist"),
		},
		{
			name: "directory with a subdirectory",
			path: func(t *testing.T) string {
				dir := t.TempDir()
				require.NoError(t, os.Mkdir(filepath.Join(dir, "subdir"), 0o755), "the subdirectory must be created")
				require.NoError(t, os.WriteFile(filepath.Join(dir, "backend1"), []byte(backendJSON), 0o600),
					"the backend file must be written")
				return dir
			},
			wantBackends: 1,
			assertErr:    assert.NoError,
		},
		{
			name: "directory with an unknown driver",
			path: func(t *testing.T) string {
				dir := t.TempDir()
				contents := []byte(`{"version":1,"storageDriverName":"not-a-driver"}`)
				require.NoError(t, os.WriteFile(filepath.Join(dir, "backend1"), contents, 0o600),
					"the backend file must be written")
				return dir
			},
			assertErr: errContains("unknown storage driver: not-a-driver"),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			client := newPassthroughClient()

			err := client.initialize(ctx(), tc.path(t))

			tc.assertErr(t, err, "only a missing path or an unconvertible file may fail")
			assert.Len(t, client.bootBackends, tc.wantBackends, "every regular config file must become a boot backend")
			assert.NotEmpty(t, client.uuid, "the store must always get a UUID")
		})
	}
}

// TestPassthroughClient_UnmarshalConfig pins that each supported driver's config is wrapped under its persistent
// config key, and that invalid YAML, a config that fails validation and an unknown driver are refused.
func TestPassthroughClient_UnmarshalConfig(t *testing.T) {
	configFor := func(driver string) string {
		return `{"version":1,"storageDriverName":"` + driver + `"}`
	}

	tests := []struct {
		name      string
		contents  string
		wantKey   string
		assertErr assert.ErrorAssertionFunc
	}{
		{
			name:      "ontap-nas",
			contents:  configFor(config.OntapNASStorageDriverName),
			wantKey:   `"ontap_config":`,
			assertErr: assert.NoError,
		},
		{
			name:      "solidfire-san",
			contents:  configFor(config.SolidfireSANStorageDriverName),
			wantKey:   `"solidfire_config":`,
			assertErr: assert.NoError,
		},
		{
			name:      "azure-netapp-files",
			contents:  configFor(config.AzureNASStorageDriverName),
			wantKey:   `"azure_config":`,
			assertErr: assert.NoError,
		},
		{
			name:      "google-cloud-netapp-volumes",
			contents:  configFor(config.GCNVNASStorageDriverName),
			wantKey:   `"gcnv_config":`,
			assertErr: assert.NoError,
		},
		{
			name:      "fake",
			contents:  configFor(config.FakeStorageDriverName),
			wantKey:   `"fake_config":`,
			assertErr: assert.NoError,
		},
		{
			name:      "YAML config",
			contents:  "version: 1\nstorageDriverName: fake\n",
			wantKey:   `"fake_config":`,
			assertErr: assert.NoError,
		},
		{name: "invalid YAML", contents: "version: [1", assertErr: assert.Error},
		{
			name:      "fails validation",
			contents:  `{"version":2,"storageDriverName":"fake"}`,
			assertErr: errContains("input failed validation"),
		},
		{
			name:      "unknown driver",
			contents:  configFor("not-a-driver"),
			assertErr: errContains("unknown storage driver: not-a-driver"),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			backendJSON, err := newPassthroughClient().unmarshalConfig(ctx(), []byte(tc.contents))

			if !tc.assertErr(t, err, "only a supported, valid config may convert") || err != nil {
				assert.Empty(t, backendJSON, "a refused config must not produce a backend")
				return
			}
			assert.Contains(t, backendJSON, `"config":{`+tc.wantKey, "the config must sit under its driver key")
			var backend storage.BackendPersistent
			require.NoError(t, json.Unmarshal([]byte(backendJSON), &backend), "the backend JSON must be valid")
			assert.Equal(t, storage.Online, backend.State, "a boot backend must start online")
		})
	}
}

// TestPassthroughClient_StoresNothing pins that the passthrough store accepts every write without storing it, reads
// back nothing, and refuses ReplaceBackendAndUpdateVolumes as unsupported.
func TestPassthroughClient_StoresNothing(t *testing.T) {
	p := newPassthroughClient()
	p.uuid = "passthrough-uuid"

	pub := &models.VolumePublication{}
	writes := map[string]func() error{
		"UpdateVolumeTransaction": func() error { return p.UpdateVolumeTransaction(ctx(), getFakeVolumeTransaction()) },
		"UpdateStorageClass":      func() error { return p.UpdateStorageClass(ctx(), getFakeStorageClass()) },
		"AddVolumePublication":    func() error { return p.AddVolumePublication(ctx(), pub) },
		"UpdateVolumePublication": func() error { return p.UpdateVolumePublication(ctx(), pub) },
		"DeleteVolumePublication": func() error { return p.DeleteVolumePublication(ctx(), pub) },
		"UpdateSnapshot":          func() error { return p.UpdateSnapshot(ctx(), getFakeSnapshot()) },
		"AddGroupSnapshot":        func() error { return p.AddGroupSnapshot(ctx(), &storage.GroupSnapshot{}) },
		"UpdateGroupSnapshot":     func() error { return p.UpdateGroupSnapshot(ctx(), &storage.GroupSnapshot{}) },
		"DeleteGroupSnapshot":     func() error { return p.DeleteGroupSnapshot(ctx(), &storage.GroupSnapshot{}) },
		"DeleteGroupSnapshots":    func() error { return p.DeleteGroupSnapshots(ctx()) },
		"AddObjectStore":          func() error { return p.AddObjectStore(ctx(), nil) },
		"UpdateObjectStore":       func() error { return p.UpdateObjectStore(ctx(), nil) },
		"DeleteObjectStore":       func() error { return p.DeleteObjectStore(ctx(), nil) },
		"UpsertBucket":            func() error { return p.UpsertBucket(ctx(), nil) },
		"DeleteBucket":            func() error { return p.DeleteBucket(ctx(), nil) },
		"UpsertBucketAccess":      func() error { return p.UpsertBucketAccess(ctx(), nil) },
		"DeleteBucketAccess":      func() error { return p.DeleteBucketAccess(ctx(), nil) },
	}
	for name, write := range writes {
		assert.NoError(t, write(), "%s must be accepted without storing anything", name)
	}

	uuid, err := p.GetTridentUUID(ctx())
	assert.NoError(t, err, "the UUID lookup must not fail")
	assert.Equal(t, "passthrough-uuid", uuid, "the store's own UUID must be returned")
	secret, err := p.GetBackendSecret(ctx(), "tbe-secret")
	assert.NoError(t, err, "the secret lookup must not fail")
	assert.Nil(t, secret, "the passthrough store holds no backend secrets")
	assert.False(t, p.IsBackendDeleting(ctx(), getFakeBackend()), "no backend is ever deleting")
	moves, err := p.GetVolumeMoves(ctx())
	assert.NoError(t, err, "listing volume moves must not fail")
	assert.Empty(t, moves, "the passthrough store has no volume moves")
	publication, err := p.GetVolumePublication(ctx(), "pub1")
	assert.True(t, MatchKeyNotFoundErr(err), "a publication lookup must be KeyNotFound")
	assert.Nil(t, publication, "no publication may be returned")
	publications, err := p.GetVolumePublications(ctx())
	assert.NoError(t, err, "listing publications must not fail")
	assert.Empty(t, publications, "the passthrough store has no publications")
	groupSnapshot, err := p.GetGroupSnapshot(ctx(), "group1")
	assert.NoError(t, err, "a group snapshot lookup must not fail")
	assert.Nil(t, groupSnapshot, "no group snapshot may be returned")
	groupSnapshots, err := p.GetGroupSnapshots(ctx())
	assert.NoError(t, err, "listing group snapshots must not fail")
	assert.Empty(t, groupSnapshots, "the passthrough store has no group snapshots")

	err = p.ReplaceBackendAndUpdateVolumes(ctx(), getFakeBackend(), getFakeBackend())
	var storeErr *Error
	if assert.ErrorAs(t, err, &storeErr, "replacing a backend must be a persistent store error") {
		assert.Equal(t, NotSupported, storeErr.Message, "replacing a backend must be unsupported")
	}
}
