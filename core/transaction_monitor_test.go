// Copyright 2022 NetApp, Inc. All Rights Reserved.

package core

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"go.uber.org/mock/gomock"

	"github.com/netapp/trident/config"
	. "github.com/netapp/trident/logging"
	mockpersistentstore "github.com/netapp/trident/mocks/mock_persistent_store"
	persistentstore "github.com/netapp/trident/persistent_store"
	"github.com/netapp/trident/storage"
	"github.com/netapp/trident/storage/fake"
	sa "github.com/netapp/trident/storage_attribute"
	storageclass "github.com/netapp/trident/storage_class"
	fakeDriver "github.com/netapp/trident/storage_drivers/fake"
	tu "github.com/netapp/trident/storage_drivers/fake/test_utils"
	"github.com/netapp/trident/utils/errors"
)

const (
	period = 100 * time.Millisecond
	maxAge = 500 * time.Millisecond
)

func init() {
	testing.Init()
	_ = InitLogLevel("debug")
}

func waitForTransactionMontitorToStart(o *TridentOrchestrator) {
	// wait for the transaction monitor goroutine to be started
	for {
		if o.bootstrapped {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestStartStop(t *testing.T) {
	storeClient := persistentstore.NewInMemoryClient()
	o, err := NewTridentOrchestrator(storeClient)
	if err != nil {
		Log().Fatal("Unable to create orchestrator: ", err)
	}
	t.Cleanup(o.StopTransactionMonitor)
	if err := o.Bootstrap(true); err != nil {
		Log().Fatal("Failure occurred during bootstrapping: ", err)
	}

	waitForTransactionMontitorToStart(o)

	assert.NotNil(t, o.txnMonitorChannel)
	assert.False(t, o.txnMonitorStopped)

	o.StopTransactionMonitor()
	assert.True(t, o.txnMonitorStopped)
}

// TestLongRunningTransaction uses the Fake driver to simulate Kubernetes sending multiple calls to create a volume.
func TestLongRunningTransaction(t *testing.T) {
	o, storeClient := setupOrchestratorAndBackend(t, true)

	volName := fakeDriver.PVC_creating_01
	volumeConfig := tu.GenerateVolumeConfig(volName, 1, "slow", config.File)

	_, err := o.AddVolume(ctx(), volumeConfig)
	if err != nil {
		assert.True(t, errors.IsVolumeCreatingError(err))
	}

	_, err = o.AddVolume(ctx(), volumeConfig)
	if err != nil {
		assert.True(t, errors.IsVolumeCreatingError(err))
	}

	volTxns, err := storeClient.GetVolumeTransactions(ctx())
	if err != nil {
		t.Errorf("failed to get volume transactions: %v", err)
	}
	assert.Equal(t, volName, volTxns[0].VolumeCreatingConfig.InternalName, "failed to find matching transaction")

	_, err = o.AddVolume(ctx(), volumeConfig)
	if err != nil {
		assert.True(t, errors.IsVolumeCreatingError(err))
	}

	vol, err := o.AddVolume(ctx(), volumeConfig)
	if err != nil {
		t.Errorf("Unable to create volume %s: %v", volName, err)
	}
	assert.Equal(t, volName, vol.Config.Name)

	volTxns, err = storeClient.GetVolumeTransactions(ctx())
	assert.True(t, len(volTxns) == 0, "number of volume transactions should be 0")
}

// TestCancelledLongRunningTransaction tests that a transaction older than the max age is cancelled.
func TestCancelledLongRunningTransaction(t *testing.T) {
	// Disable transaction monitor for now and then restart later with a slower tick interval
	o, storeClient := setupOrchestratorAndBackend(t, false)

	volName := fakeDriver.PVC_creating_01
	volumeConfig := tu.GenerateVolumeConfig(volName, 1, "slow", config.File)

	_, err := o.AddVolume(ctx(), volumeConfig)
	if err != nil {
		assert.True(t, errors.IsVolumeCreatingError(err))
	}

	volTxns, err := storeClient.GetVolumeTransactions(ctx())
	if err != nil {
		t.Errorf("failed to get volume transactions: %v", err)
	}

	volumeTransation := volTxns[0]
	assert.Equal(t, volName, volumeTransation.VolumeCreatingConfig.InternalName, "failed to find matching transaction")

	// Allow time for the transaction to age past maxAge before the monitor reaps it
	time.Sleep(maxAge + (100 * time.Millisecond))

	// now restart the transaction monitor with a helper method with lesser tick
	// interval for running the check that cleans up long running transactions
	restartTransactionMonitor(o)
	waitForTransactionMontitorToStart(o)

	volTxns, err = storeClient.GetVolumeTransactions(ctx())
	if err != nil {
		t.Errorf("failed to get volume transactions: %v", err)
	}
	assert.True(t, len(volTxns) == 0, "number of volume transactions should be 0")
}

// TestUpdateTransactionVolumeCreatingTransaction tests that a VolumeCreatingTransaction can be updated.
func TestUpdateVolumeCreatingTransaction(t *testing.T) {
	o, storeClient := setupOrchestratorAndBackend(t, true)

	volName := fakeDriver.PVC_creating_01
	volumeConfig := tu.GenerateVolumeConfig(volName, 1, "slow", config.File)

	_, err := o.AddVolume(ctx(), volumeConfig)
	if err != nil {
		assert.True(t, errors.IsVolumeCreatingError(err))
	}

	volTxns, err := storeClient.GetVolumeTransactions(ctx())
	if err != nil {
		t.Errorf("failed to get volume transactions: %v", err)
	}

	volumeTransaction := volTxns[0]
	assert.Equal(t, volName, volumeTransaction.VolumeCreatingConfig.InternalName, "failed to find matching transaction")
	assert.Equal(t, "1073741824", volumeTransaction.VolumeCreatingConfig.Size)

	// Update the transaction
	volumeTransaction.VolumeCreatingConfig.Size = "5000000000"
	err = storeClient.UpdateVolumeTransaction(ctx(), volumeTransaction)
	if err != nil {
		t.Errorf("failed to update volume transactions: %v", err)
	}

	// Verify updated size
	volTxns, err = storeClient.GetVolumeTransactions(ctx())
	if err != nil {
		t.Errorf("failed second get volume transactions call: %v", err)
	}
	assert.Equal(t, "5000000000", volTxns[0].VolumeCreatingConfig.Size)
}

// TestErrorVolumeCreatingTransaction tests that the VolumeCreatingTransaction is deleted if an error is thrown
func TestErrorVolumeCreatingTransaction(t *testing.T) {
	o, storeClient := setupOrchestratorAndBackend(t, true)

	volName := fakeDriver.PVC_creating_02
	volumeConfig := tu.GenerateVolumeConfig(volName, 1, "slow", config.File)

	_, err := o.AddVolume(ctx(), volumeConfig)
	if err != nil {
		assert.True(t, errors.IsVolumeCreatingError(err))
	}

	// Verify transaction exists
	volTxns, err := storeClient.GetVolumeTransactions(ctx())
	if err != nil {
		t.Errorf("failed to get volume transactions: %v", err)
	}
	assert.Equal(t, volName, volTxns[0].VolumeCreatingConfig.InternalName, "failed to find matching transaction")

	// Call AddVolume again to receive volume creation error
	_, err = o.AddVolume(ctx(), volumeConfig)
	if err != nil {
		assert.Equal(t, "error occurred during creation on backend", err.Error())
	}

	// Verify transaction deleted after error returned
	volTxns, err = storeClient.GetVolumeTransactions(ctx())
	if err != nil {
		t.Errorf("failed to get volume transactions: %v", err)
	}

	assert.Equal(t, 0, len(volTxns), "did not expect to find any volume transactions")
}

// TestVolumeCreatingTwoTransaction tests that two volumeCreatingTransactions work as expected
func TestVolumeCreatingTwoTransactions(t *testing.T) {
	o, storeClient := setupOrchestratorAndBackend(t, true)

	volName := "volToClone_01"
	cloneName := fakeDriver.PVC_creating_clone_03
	volumeConfig := tu.GenerateVolumeConfig(volName, 1, "slow", config.File)
	cloneVolumeConfig := tu.GenerateVolumeConfig(cloneName, 1, "slow", config.File)

	_, err := o.AddVolume(ctx(), volumeConfig)
	if err != nil {
		t.Errorf("failed to create volume: %v", err)
	}

	cloneVolumeConfig.CloneSourceVolume = volName
	Log().Debugf("CloneSourceVolume %s", cloneVolumeConfig.CloneSourceVolume)

	_, err = o.CloneVolume(ctx(), cloneVolumeConfig)
	if err != nil {
		assert.True(t, errors.IsVolumeCreatingError(err))
	}
	// Verify transaction exists
	volTxns, err := storeClient.GetVolumeTransactions(ctx())
	if err != nil {
		t.Errorf("failed to get volume transactions: %v", err)
	}
	assert.Equal(t, cloneName, volTxns[0].VolumeCreatingConfig.InternalName, "failed to find matching transaction")

	// With existing volumeCreatingTransaction for a clone operation in place verify the same for create volume.
	volName02 := fakeDriver.PVC_creating_01
	volumeConfig02 := tu.GenerateVolumeConfig(volName02, 1, "slow", config.File)

	_, err = o.AddVolume(ctx(), volumeConfig02)
	if err != nil {
		assert.True(t, errors.IsVolumeCreatingError(err))
	}

	// Verify transactions exist
	volTxns, err = storeClient.GetVolumeTransactions(ctx())
	if err != nil {
		t.Errorf("failed to get volume transactions: %v", err)
	}

	assert.Equal(t, 2, len(volTxns))
	for _, v := range volTxns {
		volTxnName := v.VolumeCreatingConfig.InternalName
		if (cloneName != volTxnName) && (volName02 != volTxnName) {
			t.Errorf("did not find expected transaction name %s", volTxnName)
		}
	}
	_, err = o.CloneVolume(ctx(), cloneVolumeConfig)
	if err != nil {
		t.Errorf("failed to clone volume: %v", err)
	}

	// Verify clone transaction is deleted
	volTxns, err = storeClient.GetVolumeTransactions(ctx())
	if err != nil {
		t.Errorf("failed to get volume transactions: %v", err)
	}
	assert.Equal(t, 1, len(volTxns))
	assert.Equal(t, volName02, volTxns[0].VolumeCreatingConfig.InternalName, "failed to find matching transaction")
}

func setupOrchestratorAndBackend(t *testing.T, monitorTransactions bool) (*TridentOrchestrator, *persistentstore.InMemoryClient) {
	storeClient := persistentstore.NewInMemoryClient()
	o, err := NewTridentOrchestrator(storeClient)
	if err != nil {
		t.Fatalf("Unable to create orchestrator: %v", err)
	}
	// Stops the monitor started by Bootstrap or restartTransactionMonitor so it cannot outlive the test.
	t.Cleanup(o.StopTransactionMonitor)
	if err := o.Bootstrap(monitorTransactions); err != nil {
		t.Errorf("Failure occurred during bootstrapping %v", err)
	}
	// Wait for bootstrap to complete
	time.Sleep(2 * time.Second)

	backendName := "fakeOne"
	volumes := make([]fake.Volume, 0)
	fakeConfig, err := fakeDriver.NewFakeStorageDriverConfigJSON(backendName, config.File, tu.GenerateFakePools(1), volumes)
	_, err = o.AddBackend(ctx(), fakeConfig, "")
	if err != nil {
		t.Errorf("Unable to add backend %s: %v", backendName, err)
	}

	backends, err := storeClient.GetBackends(ctx())
	if err != nil {
		t.Errorf("Unable to get backends: %v", err)
	}
	backend := backends[0]
	assert.Equal(t, backendName, backend.Name)

	sc := &storageclass.Config{
		Name: "slow",
		Attributes: map[string]sa.Request{
			sa.IOPS:             sa.NewIntRequest(50),
			sa.Snapshots:        sa.NewBoolRequest(false),
			sa.ProvisioningType: sa.NewStringRequest("thin"),
		},
	}

	_, err = o.AddStorageClass(ctx(), sc)
	if err != nil {
		t.Errorf("Unable to add storage class %s: %v", sc.Name, err)
	}
	return o, storeClient
}

func restartTransactionMonitor(o *TridentOrchestrator) {
	// Bootstrap starts the transaction monitor.
	// Need to stop and reinitialize transaction monitor with testable limits.

	// Does not need to be used for all the test cases by default as it introduces a data race within the
	// orchestrator variables if immediately called after NewTridentOrchestrator, which does start the
	// transaction monitor as part of the bootstrap
	o.StopTransactionMonitor()
	o.StartTransactionMonitor(ctx(), period, maxAge)
	time.Sleep(50 * time.Millisecond)
}

func getSerialOrchestratorForReaperTest(t *testing.T, mockStore *mockpersistentstore.MockStoreClient) *TridentOrchestrator {
	t.Helper()

	orchestrator := newTestTridentOrchestrator(t, mockStore)
	orchestrator.storeClient = mockStore
	orchestrator.bootstrapError = nil
	orchestrator.bootstrapped = true
	return orchestrator
}

func addSerialBackend(orchestrator *TridentOrchestrator, backend storage.Backend) {
	orchestrator.backends[backend.BackendUUID()] = backend
}

func addSerialVolume(orchestrator *TridentOrchestrator, vol *storage.Volume) {
	orchestrator.volumes[vol.Config.Name] = vol
}

func TestSerialCoreReapsExpiredAddVolumeWithCreatePlacement(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	mockStore := mockpersistentstore.NewMockStoreClient(mockCtrl)
	orchestrator := getSerialOrchestratorForReaperTest(t, mockStore)

	backend := getMockBackend(mockCtrl, "testBackend", "backend-uuid1")
	addSerialBackend(orchestrator, backend)
	volumeConfig := storage.VolumeConfig{Name: "vol1", InternalName: "internal-vol1"}
	txn := &storage.VolumeTransaction{
		Config: &volumeConfig,
		Op:     storage.AddVolume,
		VolumeCreatingConfig: &storage.VolumeCreatingConfig{
			StartTime:    time.Now().Add(-25 * time.Hour),
			BackendUUID:  "backend-uuid1",
			Pool:         "pool1",
			VolumeConfig: volumeConfig,
		},
	}

	mockStore.EXPECT().GetVolumeTransactions(gomock.Any()).Return([]*storage.VolumeTransaction{txn}, nil)
	mockStore.EXPECT().GetVolumeTransaction(gomock.Any(), txn).Return(txn, nil)
	backend.EXPECT().RemoveVolume(gomock.Any(), &txn.VolumeCreatingConfig.VolumeConfig).Return(nil)
	mockStore.EXPECT().DeleteVolumeTransaction(gomock.Any(), txn).Return(nil)

	orchestrator.checkLongRunningTransactions(context.Background(), 24*time.Hour)
}

func TestSerialCoreReaperSkipsBackendRemoveWhenVolumeIsKnown(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	mockStore := mockpersistentstore.NewMockStoreClient(mockCtrl)
	orchestrator := getSerialOrchestratorForReaperTest(t, mockStore)

	backend := getMockBackend(mockCtrl, "testBackend", "backend-uuid1")
	addSerialBackend(orchestrator, backend)
	txn := &storage.VolumeTransaction{
		Op: storage.VolumeCreating,
		VolumeCreatingConfig: &storage.VolumeCreatingConfig{
			StartTime:   time.Now().Add(-25 * time.Hour),
			BackendUUID: "backend-uuid1",
			Pool:        "pool1",
			VolumeConfig: storage.VolumeConfig{
				Name:         "vol1",
				InternalName: "internal-vol1",
			},
		},
	}
	addSerialVolume(orchestrator, &storage.Volume{
		Config:      &txn.VolumeCreatingConfig.VolumeConfig,
		BackendUUID: "backend-uuid1",
		Pool:        "pool1",
	})

	mockStore.EXPECT().GetVolumeTransactions(gomock.Any()).Return([]*storage.VolumeTransaction{txn}, nil)
	mockStore.EXPECT().GetVolumeTransaction(gomock.Any(), txn).Return(txn, nil)
	mockStore.EXPECT().DeleteVolumeTransaction(gomock.Any(), txn).Return(nil)

	orchestrator.checkLongRunningTransactions(context.Background(), 24*time.Hour)
}

func TestSerialCoreReaperLeavesTransactionWhenRemoveVolumeFails(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	mockStore := mockpersistentstore.NewMockStoreClient(mockCtrl)
	orchestrator := getSerialOrchestratorForReaperTest(t, mockStore)

	backend := getMockBackend(mockCtrl, "testBackend", "backend-uuid1")
	addSerialBackend(orchestrator, backend)
	txn := &storage.VolumeTransaction{
		Op: storage.VolumeCreating,
		VolumeCreatingConfig: &storage.VolumeCreatingConfig{
			StartTime:   time.Now().Add(-25 * time.Hour),
			BackendUUID: "backend-uuid1",
			Pool:        "pool1",
			VolumeConfig: storage.VolumeConfig{
				Name:         "vol1",
				InternalName: "internal-vol1",
			},
		},
	}

	mockStore.EXPECT().GetVolumeTransactions(gomock.Any()).Return([]*storage.VolumeTransaction{txn}, nil)
	mockStore.EXPECT().GetVolumeTransaction(gomock.Any(), txn).Return(txn, nil)
	backend.EXPECT().RemoveVolume(gomock.Any(), &txn.VolumeCreatingConfig.VolumeConfig).Return(failed)

	orchestrator.checkLongRunningTransactions(context.Background(), 24*time.Hour)
}

func TestSerialCoreReaperSkipsPlainAddVolumeWithoutCreatePlacement(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	mockStore := mockpersistentstore.NewMockStoreClient(mockCtrl)
	orchestrator := getSerialOrchestratorForReaperTest(t, mockStore)

	volumeConfig := storage.VolumeConfig{Name: "vol1", InternalName: "internal-vol1"}
	txn := &storage.VolumeTransaction{
		Config: &volumeConfig,
		Op:     storage.AddVolume,
	}

	mockStore.EXPECT().GetVolumeTransactions(gomock.Any()).Return([]*storage.VolumeTransaction{txn}, nil)

	orchestrator.checkLongRunningTransactions(context.Background(), 24*time.Hour)
}
