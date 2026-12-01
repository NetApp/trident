// Copyright 2026 NetApp, Inc. All Rights Reserved.

package node

import (
	"context"
	"runtime"
	"testing"
	"time"

	"github.com/spf13/afero"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/netapp/trident/config"
	mockTridentController "github.com/netapp/trident/mocks/mock_frontend/mock_csi/mock_tridentcontroller"
	"github.com/netapp/trident/mocks/mock_utils/mock_devices/mock_luks"
	"github.com/netapp/trident/pkg/locks"
	"github.com/netapp/trident/utils/errors"
	"github.com/netapp/trident/utils/models"
	"github.com/netapp/trident/utils/nvme"
)

func TestAttemptLock_FastPathSucceeds(t *testing.T) {
	ctx := context.Background()
	lockID := "attemptLock-fast-" + t.Name()

	ok := attemptLock(ctx, "test", lockID, 5*time.Second)

	assert.True(t, ok)
	locks.Unlock(ctx, "test", lockID)
}

func TestAttemptLock_ReturnsFalseWhenQueuedTooLong(t *testing.T) {
	ctx := context.Background()
	lockID := "attemptLock-slow-" + t.Name()

	// Hold the lock ourselves first so attemptLock's call to locks.Lock blocks.
	locks.Lock(ctx, "holder", lockID)

	resultCh := make(chan bool, 1)
	go func() { resultCh <- attemptLock(ctx, "test", lockID, 1*time.Nanosecond) }()

	// Give the goroutine time to be queued waiting on the mutex, and to guarantee elapsed time
	// exceeds the 1ns timeout once it does acquire the lock.
	time.Sleep(50 * time.Millisecond)
	locks.Unlock(ctx, "holder", lockID)

	select {
	case result := <-resultCh:
		assert.False(t, result, "attemptLock should report it waited too long")
	case <-time.After(2 * time.Second):
		t.Fatal("attemptLock did not return")
	}
	// attemptLock still acquired the underlying mutex even though it reported timeout; release it
	// to avoid leaking global lock state into other tests.
	locks.Unlock(ctx, "test", lockID)
}

func TestAcquireVolumeLock_SucceedsWhenUncontended(t *testing.T) {
	core, _ := newTestCore(t)

	release, err := core.acquireVolumeLock(context.Background(), "vol1")
	require.NoError(t, err)
	require.NotNil(t, release)
	release()
}

func TestAcquireVolumeLock_BlocksUntilVolumeLockReleased(t *testing.T) {
	core, _ := newTestCore(t)
	core.volumeLocks.Lock("vol1")

	done := make(chan struct{})
	go func() {
		release, err := core.acquireVolumeLock(context.Background(), "vol1")
		require.NoError(t, err)
		release()
		close(done)
	}()

	select {
	case <-done:
		t.Fatal("acquireVolumeLock proceeded before the volume lock was released")
	default:
	}

	core.volumeLocks.Unlock("vol1")

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("acquireVolumeLock did not proceed after the volume lock was released")
	}
}

func TestEnsureLUKSVolumePassphrase_EmptyPassphrase(t *testing.T) {
	ctrl := gomock.NewController(t)
	luksDevice := mock_luks.NewMockDevice(ctrl)

	err := ensureLUKSVolumePassphrase(context.Background(), luksDevice, "vol-1", map[string]string{}, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "LUKS passphrase cannot be empty")
}

func TestEnsureLUKSVolumePassphrase_EmptyPassphraseName(t *testing.T) {
	ctrl := gomock.NewController(t)
	luksDevice := mock_luks.NewMockDevice(ctrl)
	secrets := map[string]string{"luks-passphrase": "secret"}

	err := ensureLUKSVolumePassphrase(context.Background(), luksDevice, "vol-1", secrets, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "LUKS passphrase name cannot be empty")
}

func TestEnsureLUKSVolumePassphrase_CheckPassphraseErrorPropagates(t *testing.T) {
	ctrl := gomock.NewController(t)
	luksDevice := mock_luks.NewMockDevice(ctrl)
	secrets := map[string]string{"luks-passphrase": "secret", "luks-passphrase-name": "name-a"}
	luksDevice.EXPECT().CheckPassphrase(gomock.Any(), "secret").Return(false, errors.New("device busy"))

	err := ensureLUKSVolumePassphrase(context.Background(), luksDevice, "vol-1", secrets, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "could not verify passphrase name-a")
	assert.Contains(t, err.Error(), "device busy")
}

func TestEnsureLUKSVolumePassphrase_CurrentPassphraseAlreadyMatches(t *testing.T) {
	ctrl := gomock.NewController(t)
	luksDevice := mock_luks.NewMockDevice(ctrl)
	secrets := map[string]string{"luks-passphrase": "secret", "luks-passphrase-name": "name-a"}
	luksDevice.EXPECT().CheckPassphrase(gomock.Any(), "secret").Return(true, nil)
	// No UpdateVolume expectation: an attach or mount with the current passphrase must not write.
	controller := mockTridentController.NewMockClient(ctrl)

	err := ensureLUKSVolumePassphrase(context.Background(), luksDevice, "vol-1", secrets, controller)
	assert.NoError(t, err)
}

func TestEnsureLUKSVolumePassphrase_NoPreviousPassphraseProvided(t *testing.T) {
	ctrl := gomock.NewController(t)
	luksDevice := mock_luks.NewMockDevice(ctrl)
	secrets := map[string]string{"luks-passphrase": "secret", "luks-passphrase-name": "name-a"}
	luksDevice.EXPECT().CheckPassphrase(gomock.Any(), "secret").Return(false, nil)

	err := ensureLUKSVolumePassphrase(context.Background(), luksDevice, "vol-1", secrets, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no working passphrase provided")
}

func TestEnsureLUKSVolumePassphrase_PreviousPassphraseNameEmpty(t *testing.T) {
	ctrl := gomock.NewController(t)
	luksDevice := mock_luks.NewMockDevice(ctrl)
	secrets := map[string]string{
		"luks-passphrase":          "secret",
		"luks-passphrase-name":     "name-a",
		"previous-luks-passphrase": "old-secret",
	}
	luksDevice.EXPECT().CheckPassphrase(gomock.Any(), "secret").Return(false, nil)

	err := ensureLUKSVolumePassphrase(context.Background(), luksDevice, "vol-1", secrets, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "previous LUKS passphrase name cannot be empty")
}

func TestEnsureLUKSVolumePassphrase_PreviousPassphraseDoesNotCheckOut(t *testing.T) {
	ctrl := gomock.NewController(t)
	luksDevice := mock_luks.NewMockDevice(ctrl)
	secrets := map[string]string{
		"luks-passphrase":               "secret",
		"luks-passphrase-name":          "name-a",
		"previous-luks-passphrase":      "old-secret",
		"previous-luks-passphrase-name": "name-b",
	}
	luksDevice.EXPECT().CheckPassphrase(gomock.Any(), "secret").Return(false, nil)
	luksDevice.EXPECT().CheckPassphrase(gomock.Any(), "old-secret").Return(false, nil)

	err := ensureLUKSVolumePassphrase(context.Background(), luksDevice, "vol-1", secrets, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no working passphrase provided")
}

func TestEnsureLUKSVolumePassphrase_PreviousPassphraseCheckErrorPropagates(t *testing.T) {
	ctrl := gomock.NewController(t)
	luksDevice := mock_luks.NewMockDevice(ctrl)
	secrets := map[string]string{
		"luks-passphrase":               "secret",
		"luks-passphrase-name":          "name-a",
		"previous-luks-passphrase":      "old-secret",
		"previous-luks-passphrase-name": "name-b",
	}
	luksDevice.EXPECT().CheckPassphrase(gomock.Any(), "secret").Return(false, nil)
	luksDevice.EXPECT().CheckPassphrase(gomock.Any(), "old-secret").Return(false, errors.New("device error"))

	err := ensureLUKSVolumePassphrase(context.Background(), luksDevice, "vol-1", secrets, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "could not verify passphrase name-b")
	assert.Contains(t, err.Error(), "device error")
}

func TestEnsureLUKSVolumePassphrase_SuccessfulRotation(t *testing.T) {
	ctrl := gomock.NewController(t)
	luksDevice := mock_luks.NewMockDevice(ctrl)
	secrets := map[string]string{
		"luks-passphrase":               "secret",
		"luks-passphrase-name":          "name-a",
		"previous-luks-passphrase":      "old-secret",
		"previous-luks-passphrase-name": "name-b",
	}
	luksDevice.EXPECT().CheckPassphrase(gomock.Any(), "secret").Return(false, nil)
	luksDevice.EXPECT().CheckPassphrase(gomock.Any(), "old-secret").Return(true, nil)
	controller := mockTridentController.NewMockClient(ctrl)
	gomock.InOrder(
		controller.EXPECT().UpdateVolume(gomock.Any(), "vol-1", luksNamesUpdate("name-a", "name-b")).Return(nil),
		luksDevice.EXPECT().RotatePassphrase(gomock.Any(), "vol-1", "old-secret", "secret").Return(nil),
		controller.EXPECT().UpdateVolume(gomock.Any(), "vol-1", luksNamesUpdate("name-a")).Return(nil),
	)

	err := ensureLUKSVolumePassphrase(context.Background(), luksDevice, "vol-1", secrets, controller)
	assert.NoError(t, err)
}

func TestEnsureLUKSVolumePassphrase_RotatePassphraseErrorPropagates(t *testing.T) {
	ctrl := gomock.NewController(t)
	luksDevice := mock_luks.NewMockDevice(ctrl)
	secrets := map[string]string{
		"luks-passphrase":               "secret",
		"luks-passphrase-name":          "name-a",
		"previous-luks-passphrase":      "old-secret",
		"previous-luks-passphrase-name": "name-b",
	}
	luksDevice.EXPECT().CheckPassphrase(gomock.Any(), "secret").Return(false, nil)
	luksDevice.EXPECT().CheckPassphrase(gomock.Any(), "old-secret").Return(true, nil)
	luksDevice.EXPECT().RotatePassphrase(gomock.Any(), "vol-1", "old-secret", "secret").Return(errors.New("cryptsetup failed"))
	// Only the pre-rotation write: the device is still on the previous passphrase, which both names cover.
	controller := mockTridentController.NewMockClient(ctrl)
	controller.EXPECT().UpdateVolume(gomock.Any(), "vol-1", luksNamesUpdate("name-a", "name-b")).Return(nil)

	err := ensureLUKSVolumePassphrase(context.Background(), luksDevice, "vol-1", secrets, controller)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to rotate LUKS passphrase")
	assert.Contains(t, err.Error(), "cryptsetup failed")
}

func TestEnsureLUKSVolumePassphrase_PreRotationUpdateFailsSkipsRotation(t *testing.T) {
	ctrl := gomock.NewController(t)
	luksDevice := mock_luks.NewMockDevice(ctrl)
	secrets := rotationSecrets()
	luksDevice.EXPECT().CheckPassphrase(gomock.Any(), "secret").Return(false, nil)
	luksDevice.EXPECT().CheckPassphrase(gomock.Any(), "old-secret").Return(true, nil)
	// No RotatePassphrase expectation: the device must not change if its names can't be recorded first.
	controller := mockTridentController.NewMockClient(ctrl)
	controller.EXPECT().UpdateVolume(gomock.Any(), "vol-1", luksNamesUpdate("name-a", "name-b")).
		Return(errors.New("controller unavailable"))

	err := ensureLUKSVolumePassphrase(context.Background(), luksDevice, "vol-1", secrets, controller)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "error updating LUKS passphrase names")
	assert.Contains(t, err.Error(), "controller unavailable")
}

func TestEnsureLUKSVolumePassphrase_NilControllerSkipsRotation(t *testing.T) {
	ctrl := gomock.NewController(t)
	luksDevice := mock_luks.NewMockDevice(ctrl)
	secrets := rotationSecrets()
	luksDevice.EXPECT().CheckPassphrase(gomock.Any(), "secret").Return(false, nil)
	luksDevice.EXPECT().CheckPassphrase(gomock.Any(), "old-secret").Return(true, nil)

	err := ensureLUKSVolumePassphrase(context.Background(), luksDevice, "vol-1", secrets, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "error updating LUKS passphrase names")
	assert.Contains(t, err.Error(), "Trident controller client is nil")
}

func TestEnsureLUKSVolumePassphrase_PostRotationUpdateFailureIsNonFatal(t *testing.T) {
	ctrl := gomock.NewController(t)
	luksDevice := mock_luks.NewMockDevice(ctrl)
	secrets := rotationSecrets()
	luksDevice.EXPECT().CheckPassphrase(gomock.Any(), "secret").Return(false, nil)
	luksDevice.EXPECT().CheckPassphrase(gomock.Any(), "old-secret").Return(true, nil)
	controller := mockTridentController.NewMockClient(ctrl)
	gomock.InOrder(
		controller.EXPECT().UpdateVolume(gomock.Any(), "vol-1", luksNamesUpdate("name-a", "name-b")).Return(nil),
		luksDevice.EXPECT().RotatePassphrase(gomock.Any(), "vol-1", "old-secret", "secret").Return(nil),
		controller.EXPECT().UpdateVolume(gomock.Any(), "vol-1", luksNamesUpdate("name-a")).
			Return(errors.New("controller unavailable")),
	)

	err := ensureLUKSVolumePassphrase(context.Background(), luksDevice, "vol-1", secrets, controller)
	assert.NoError(t, err)
}

func TestRecordInitialLUKSPassphraseName_SkipsNonLUKSVolume(t *testing.T) {
	core, _ := newTestCore(t)
	publishInfo := samplePublishInfo(ISCSI)

	err := core.recordInitialLUKSPassphraseName(context.Background(), "vol-1", publishInfo, nil)
	assert.NoError(t, err)
}

// rotationSecrets returns secrets where "secret"/name-a is current and "old-secret"/name-b is previous.
func rotationSecrets() map[string]string {
	return map[string]string{
		"luks-passphrase":               "secret",
		"luks-passphrase-name":          "name-a",
		"previous-luks-passphrase":      "old-secret",
		"previous-luks-passphrase-name": "name-b",
	}
}

// luksNamesUpdate is the NodeVolumeUpdate the node sends to record the given LUKS passphrase names.
func luksNamesUpdate(names ...string) *models.NodeVolumeUpdate {
	return &models.NodeVolumeUpdate{LUKSPassphraseNames: &names}
}

func TestGetVolumeProtocolFromPublishInfo(t *testing.T) {
	tests := []struct {
		name         string
		publishInfo  *models.VolumePublishInfo
		expectedProt config.Protocol
		expectErr    bool
	}{
		{
			name:         "SMB alone is File",
			publishInfo:  samplePublishInfo(SMB),
			expectedProt: config.File,
		},
		{
			name:         "NFS alone is File",
			publishInfo:  samplePublishInfo(NFS),
			expectedProt: config.File,
		},
		{
			name:         "iSCSI alone is Block",
			publishInfo:  samplePublishInfo(ISCSI),
			expectedProt: config.Block,
		},
		{
			name:         "NVMe alone is Block",
			publishInfo:  samplePublishInfo(NVMe),
			expectedProt: config.Block,
		},
		{
			name:         "FCP alone is Block",
			publishInfo:  samplePublishInfo(FCP),
			expectedProt: config.Block,
		},
		{
			name: "ambiguous NFS + iSCSI is an error",
			publishInfo: &models.VolumePublishInfo{
				VolumeAccessInfo: models.VolumeAccessInfo{
					NfsAccessInfo:   models.NfsAccessInfo{NfsServerIP: "192.0.2.1"},
					IscsiAccessInfo: models.IscsiAccessInfo{IscsiTargetIQN: "iqn.test"},
				},
			},
			expectErr: true,
		},
		// Regression coverage: isNfs/isSmb previously did not exclude nqnSet/fcpSet, so these
		// combinations silently misclassified as File instead of erroring on ambiguous input.
		{
			name: "ambiguous NFS + NVMe is an error",
			publishInfo: &models.VolumePublishInfo{
				VolumeAccessInfo: models.VolumeAccessInfo{
					NfsAccessInfo:  models.NfsAccessInfo{NfsServerIP: "192.0.2.1"},
					NVMeAccessInfo: models.NVMeAccessInfo{NVMeSubsystemNQN: "nqn.test"},
				},
			},
			expectErr: true,
		},
		{
			name: "ambiguous NFS + FCP is an error",
			publishInfo: &models.VolumePublishInfo{
				VolumeAccessInfo: models.VolumeAccessInfo{
					NfsAccessInfo: models.NfsAccessInfo{NfsServerIP: "192.0.2.1"},
					FCPAccessInfo: models.FCPAccessInfo{
						FibreChannelAccessInfo: models.FibreChannelAccessInfo{FCTargetWWNN: "wwnn.test"},
					},
				},
			},
			expectErr: true,
		},
		{
			name: "ambiguous SMB + NVMe is an error",
			publishInfo: &models.VolumePublishInfo{
				VolumeAccessInfo: models.VolumeAccessInfo{
					SMBAccessInfo:  models.SMBAccessInfo{SMBPath: "\\\\server\\share"},
					NVMeAccessInfo: models.NVMeAccessInfo{NVMeSubsystemNQN: "nqn.test"},
				},
			},
			expectErr: true,
		},
		{
			name: "ambiguous SMB + FCP is an error",
			publishInfo: &models.VolumePublishInfo{
				VolumeAccessInfo: models.VolumeAccessInfo{
					SMBAccessInfo: models.SMBAccessInfo{SMBPath: "\\\\server\\share"},
					FCPAccessInfo: models.FCPAccessInfo{
						FibreChannelAccessInfo: models.FibreChannelAccessInfo{FCTargetWWNN: "wwnn.test"},
					},
				},
			},
			expectErr: true,
		},
		{
			name:        "all empty is an error",
			publishInfo: &models.VolumePublishInfo{},
			expectErr:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			protocol, err := getVolumeProtocolFromPublishInfo(tt.publishInfo)
			if tt.expectErr {
				require.Error(t, err)
				assert.Contains(t, err.Error(), "unable to infer volume protocol")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.expectedProt, protocol)
		})
	}
}

func TestReadAllTrackingFiles_NoTrackingDirReturnsEmpty(t *testing.T) {
	core, _ := newTestCore(t)

	// GetAllVolumeIDs does a real os.ReadDir against tridentDeviceInfoPath, which won't exist in
	// this sandbox; it handles that gracefully by returning nil, so no NodeHelper calls should
	// ever be made (no expectations are set on mocks.NodeHelper).
	publishInfos := core.readAllTrackingFiles(context.Background())

	assert.Empty(t, publishInfos)
}

// fakeNVMeSubsystem is a minimal hand-rolled fake for nvme.NVMeSubsystemInterface: no gomock
// mock exists for this interface under mocks/mock_utils/nvme, only for NVMeInterface. Any method
// besides Disconnect, DisconnectIfNoLivePath and HasNamespacesOtherThan is intentionally left
// unimplemented (nil-embedded) since the code under test never calls them; using any of them would
// panic, which is the desired failure mode if the code under test changes to call something unexpected.
type fakeNVMeSubsystem struct {
	nvme.NVMeSubsystemInterface
	disconnectErr      error
	disconnectCalls    int
	otherNamespaces    bool
	otherNamespacesErr error
	// queriedNsUUID records the namespace identity the code under test excluded from the host
	// enumeration, so tests can pin that the namespace being released is the one exempted.
	queriedNsUUID string
	// resetCalls counts DisconnectIfNoLivePath calls, which attach registration makes when this node has
	// no published namespace for the subsystem. onReset runs inside that call, and resetErr is returned.
	resetCalls int
	resetErr   error
	onReset    func()
}

func (f *fakeNVMeSubsystem) Disconnect(_ context.Context) error {
	f.disconnectCalls++
	return f.disconnectErr
}

func (f *fakeNVMeSubsystem) DisconnectIfNoLivePath(_ context.Context) error {
	f.resetCalls++
	if f.onReset != nil {
		f.onReset()
	}
	return f.resetErr
}

// disconnectIfNoLivePathForNQN stands in for NVMeInterface.DisconnectSubsystemIfNoLivePath, which attach registration
// calls when this node has no published namespace for the subsystem.
func (f *fakeNVMeSubsystem) disconnectIfNoLivePathForNQN(ctx context.Context, _ string) error {
	return f.DisconnectIfNoLivePath(ctx)
}

func (f *fakeNVMeSubsystem) HasNamespacesOtherThan(_ context.Context, nsUUID string) (bool, error) {
	f.queriedNsUUID = nsUUID
	return f.otherNamespaces, f.otherNamespacesErr
}

// withCleanPublishedNVMeSessions snapshots and restores the package-level publishedNVMeSessions
// global so this test's seeding doesn't bleed into other tests in the package.
func withCleanPublishedNVMeSessions(t *testing.T) {
	original := publishedNVMeSessions
	publishedNVMeSessions = nvme.NVMeSessions{}
	t.Cleanup(func() { publishedNVMeSessions = original })
}

const (
	// nodeLockTimeoutForTests is a node lock wait that is short, but long enough that an uncontended lock never
	// reaches it.
	nodeLockTimeoutForTests = 50 * time.Millisecond
	// nodeLockHoldTime is how long holdLock keeps a lock, which is comfortably longer than nodeLockTimeoutForTests.
	nodeLockHoldTime = 200 * time.Millisecond
)

// useShortNodeLockTimeout shortens the time an operation will wait for a node lock before it gives up, for the
// duration of the test.
func useShortNodeLockTimeout(t *testing.T) {
	t.Helper()
	previous := sharedLocksNodeLockTimeout
	sharedLocksNodeLockTimeout = nodeLockTimeoutForTests
	t.Cleanup(func() { sharedLocksNodeLockTimeout = previous })
}

// holdLock takes the lock now and releases it after the given time. The test waits for the release when it
// ends, so the lock is never left held and a test that never reaches the lock cannot hang.
func holdLock(t *testing.T, lockID string, holdTime time.Duration) {
	t.Helper()
	locks.Lock(context.Background(), "holdLock", lockID)
	released := make(chan struct{})
	go func() {
		time.Sleep(holdTime)
		locks.Unlock(context.Background(), "holdLock", lockID)
		close(released)
	}()
	t.Cleanup(func() { <-released })
}

// lockAcquiredWithin reports whether the lock can be taken within the time. It probes from another goroutine,
// which takes the lock only once the holder lets go, and then releases it again.
func lockAcquiredWithin(lockID string, wait time.Duration) bool {
	acquired := make(chan struct{})
	go func() {
		locks.Lock(context.Background(), "lockAcquiredWithin", lockID)
		close(acquired)
		locks.Unlock(context.Background(), "lockAcquiredWithin", lockID)
	}()

	select {
	case <-acquired:
		return true
	case <-time.After(wait):
		return false
	}
}

// assertNVMeSubsystemLockHeld fails the test unless the operation lock of the subsystem is held right now.
func assertNVMeSubsystemLockHeld(t *testing.T, subsystemNQN string) {
	t.Helper()
	if lockAcquiredWithin(nvmeSubsystemOperationLockID(subsystemNQN), 100*time.Millisecond) {
		t.Error("the NVMe subsystem lock was not held")
	}
}

// assertNVMeSessionLockHeld fails the test if the global NVMe session lock is free right now.
func assertNVMeSessionLockHeld(t *testing.T) {
	t.Helper()
	if lockAcquiredWithin(nvmeSelfHealingSessionLock, 100*time.Millisecond) {
		t.Error("the NVMe session lock was not held")
	}
}

// assertNVMeSessionLockFree fails the test if the global NVMe session lock is held right now.
func assertNVMeSessionLockFree(t *testing.T) {
	t.Helper()
	if !lockAcquiredWithin(nvmeSelfHealingSessionLock, 2*time.Second) {
		t.Error("the NVMe session lock was held")
	}
}

func TestDisconnectNVMeSubsystemIfNeeded_PublishedNamespacePresent_NoDisconnect(t *testing.T) {
	withCleanPublishedNVMeSessions(t)
	core, _ := newTestCore(t, WithNVMeSelfHealingInterval(5*time.Second))
	pi := samplePublishInfo(NVMe)
	publishedNVMeSessions.AddNVMeSession(nvme.NVMeSubsystem{NQN: pi.NVMeSubsystemNQN}, nil)
	publishedNVMeSessions.AddNamespaceToSession(pi.NVMeSubsystemNQN, "ns-1", nil)
	fakeSubsys := &fakeNVMeSubsystem{}

	err := core.disconnectNVMeSubsystemIfNeeded(context.Background(), fakeSubsys, pi)

	require.NoError(t, err)
	assert.Equal(t, 0, fakeSubsys.disconnectCalls)
}

// Once no published sessions remain, host namespace identity is the tie-breaker: another namespace
// means a concurrent NodeStage still owns the subsystem, while no other namespace permits disconnect.
// When the host's namespaces cannot be listed, the decision is left to DisconnectIfNoLivePath, which
// disconnects only when no namespace device is in use, instead of disconnecting blindly.
func TestDisconnectNVMeSubsystemIfNeeded_NoPublishedNamespaces_HostNamespacesDecide(t *testing.T) {
	tests := map[string]struct {
		otherNamespaces     bool
		otherNamespacesErr  error
		wantDisconnectCalls int
		wantResetCalls      int
	}{
		"another namespace still attached on host": {otherNamespaces: true},
		"only our own namespace attached":          {wantDisconnectCalls: 1},
		"host namespaces unreadable": {
			otherNamespacesErr: errors.New("failed to enumerate namespaces"),
			wantResetCalls:     1,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			withCleanPublishedNVMeSessions(t)
			core, mocks := newTestCore(t)
			pi := samplePublishInfo(NVMe)
			fakeSubsys := &fakeNVMeSubsystem{
				otherNamespaces:    test.otherNamespaces,
				otherNamespacesErr: test.otherNamespacesErr,
			}
			if test.otherNamespacesErr != nil {
				// The subsystem is read again under the lock; that read failing keeps the first snapshot.
				mocks.NVMe.EXPECT().GetNVMeSubsystem(gomock.Any(), pi.NVMeSubsystemNQN).Return(nil, errors.New("read failed"))
			}

			err := core.disconnectNVMeSubsystemIfNeeded(context.Background(), fakeSubsys, pi)

			require.NoError(t, err)
			assert.Equal(t, test.wantDisconnectCalls, fakeSubsys.disconnectCalls)
			assert.Equal(t, test.wantResetCalls, fakeSubsys.resetCalls)
			assert.Equal(t, pi.NVMeNamespaceUUID, fakeSubsys.queriedNsUUID)
		})
	}
}

// A failed attach is rolled back the same way: when the host's namespaces cannot be listed, the subsystem
// is only disconnected if no namespace device is in use.
func TestDisconnectNVMeSubsystemForAttachCleanup_HostNamespacesUnreadable_LeavesDecisionToInUseCheck(t *testing.T) {
	withCleanPublishedNVMeSessions(t)
	core, mocks := newTestCore(t)
	pi := samplePublishInfo(NVMe)
	fakeSubsys := &fakeNVMeSubsystem{otherNamespacesErr: errors.New("nvme paths are down, couldn't enumerate namespaces")}
	mocks.NVMe.EXPECT().GetNVMeSubsystem(gomock.Any(), pi.NVMeSubsystemNQN).Return(nil, errors.New("read failed"))

	err := core.disconnectNVMeSubsystemForAttachCleanup(context.Background(), fakeSubsys, pi)

	require.NoError(t, err)
	assert.Zero(t, fakeSubsys.disconnectCalls)
	assert.Equal(t, 1, fakeSubsys.resetCalls)
}

func TestDisconnectNVMeSubsystemIfNeeded_HostNamespacesUnreadable_InUseCheckErrorPropagates(t *testing.T) {
	withCleanPublishedNVMeSessions(t)
	core, mocks := newTestCore(t)
	pi := samplePublishInfo(NVMe)
	fakeSubsys := &fakeNVMeSubsystem{
		otherNamespacesErr: errors.New("failed to enumerate namespaces"),
		resetErr:           errors.New("nvme disconnect failed"),
	}
	mocks.NVMe.EXPECT().GetNVMeSubsystem(gomock.Any(), pi.NVMeSubsystemNQN).Return(nil, errors.New("read failed"))

	err := core.disconnectNVMeSubsystemIfNeeded(context.Background(), fakeSubsys, pi)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "nvme disconnect failed")
	assert.Zero(t, fakeSubsys.disconnectCalls)
}

// When the namespaces cannot be listed from the snapshot taken before the locks were held, the subsystem is read
// again. A subsystem the host no longer has any controllers for needs no disconnect, and nothing is decided on the
// stale snapshot.
func TestDisconnectNVMeSubsystemIfNeeded_HostNamespacesUnreadable_SubsystemGoneOnReread(t *testing.T) {
	withCleanPublishedNVMeSessions(t)
	core, mocks := newTestCore(t)
	pi := samplePublishInfo(NVMe)
	fakeSubsys := &fakeNVMeSubsystem{otherNamespacesErr: errors.New("failed to enumerate namespaces")}
	mocks.NVMe.EXPECT().GetNVMeSubsystem(gomock.Any(), pi.NVMeSubsystemNQN).Return(nil, errors.NotFoundError("gone"))

	err := core.disconnectNVMeSubsystemIfNeeded(context.Background(), fakeSubsys, pi)

	require.NoError(t, err)
	assert.Zero(t, fakeSubsys.disconnectCalls)
	assert.Zero(t, fakeSubsys.resetCalls)
}

// All paths being down is a property of the snapshot already held, so it is not read again: the in-use check
// decides at once.
func TestDisconnectNVMeSubsystemIfNeeded_NoLivePath_DoesNotRereadSubsystem(t *testing.T) {
	withCleanPublishedNVMeSessions(t)
	core, _ := newTestCore(t)
	pi := samplePublishInfo(NVMe)
	fakeSubsys := &fakeNVMeSubsystem{otherNamespacesErr: nvme.ErrNoLivePath}
	// GetNVMeSubsystem is not expected on the node.

	err := core.disconnectNVMeSubsystemIfNeeded(context.Background(), fakeSubsys, pi)

	require.NoError(t, err)
	assert.Equal(t, 1, fakeSubsys.resetCalls)
	assert.Zero(t, fakeSubsys.disconnectCalls)
}

// When the first listing failed on a stale snapshot, the namespaces are listed again on the fresh subsystem and
// that answer decides: another namespace on the host means no disconnect.
func TestDisconnectNVMeSubsystemIfNeeded_HostNamespacesUnreadable_RereadFindsOtherNamespace(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("lists namespaces from sysfs, which only the linux implementation does")
	}
	withCleanPublishedNVMeSessions(t)
	core, mocks := newTestCore(t)
	pi := samplePublishInfo(NVMe)
	fakeSubsys := &fakeNVMeSubsystem{otherNamespacesErr: errors.New("failed to enumerate namespaces")}

	const subsystemDir = "/sys/class/nvme-subsystem/nvme-subsys0"
	fs := afero.NewMemMapFs()
	require.NoError(t, afero.WriteFile(fs, subsystemDir+"/nvme0n1/uuid", []byte("some-other-namespace\n"), 0o600))
	fresh := nvme.NewNVMeSubsystemDetailed(pi.NVMeSubsystemNQN, subsystemDir,
		[]nvme.Path{{Name: "nvme0", State: nvme.PathStateLive}}, nil, fs)
	mocks.NVMe.EXPECT().GetNVMeSubsystem(gomock.Any(), pi.NVMeSubsystemNQN).Return(fresh, nil)

	err := core.disconnectNVMeSubsystemIfNeeded(context.Background(), fakeSubsys, pi)

	require.NoError(t, err)
	assert.Zero(t, fakeSubsys.disconnectCalls)
	assert.Zero(t, fakeSubsys.resetCalls, "the in-use fallback runs only when the re-read also fails")
}

func TestDisconnectNVMeSubsystemForAttachCleanup_SkipsWhenOtherNamespacePresent(t *testing.T) {
	withCleanPublishedNVMeSessions(t)
	core, _ := newTestCore(t)
	pi := samplePublishInfo(NVMe)
	fakeSubsys := &fakeNVMeSubsystem{otherNamespaces: true}

	err := core.disconnectNVMeSubsystemForAttachCleanup(context.Background(), fakeSubsys, pi)

	require.NoError(t, err)
	assert.Zero(t, fakeSubsys.disconnectCalls)
	assert.Equal(t, pi.NVMeNamespaceUUID, fakeSubsys.queriedNsUUID)
}

func TestDisconnectNVMeSubsystemIfNeeded_DisconnectErrorPropagates(t *testing.T) {
	withCleanPublishedNVMeSessions(t)
	core, _ := newTestCore(t)
	pi := samplePublishInfo(NVMe)
	fakeSubsys := &fakeNVMeSubsystem{disconnectErr: errors.New("disconnect failed")}

	err := core.disconnectNVMeSubsystemIfNeeded(context.Background(), fakeSubsys, pi)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "disconnect failed")
}

func TestDisconnectNVMeSubsystemIfNeeded_LockTimeoutReturnsError(t *testing.T) {
	withCleanPublishedNVMeSessions(t)
	core, _ := newTestCore(t)
	pi := samplePublishInfo(NVMe)
	fakeSubsys := &fakeNVMeSubsystem{}

	previousTimeout := sharedLocksNodeLockTimeout
	sharedLocksNodeLockTimeout = -time.Nanosecond
	t.Cleanup(func() { sharedLocksNodeLockTimeout = previousTimeout })

	err := core.disconnectNVMeSubsystemIfNeeded(context.Background(), fakeSubsys, pi)

	require.Error(t, err)
	assert.True(t, errors.IsMaxWaitExceededError(err))
	assert.Zero(t, fakeSubsys.disconnectCalls)
}

func TestDisconnectNVMeSubsystemForAttachCleanup_LockTimeoutStillDisconnects(t *testing.T) {
	withCleanPublishedNVMeSessions(t)
	core, _ := newTestCore(t)
	pi := samplePublishInfo(NVMe)
	fakeSubsys := &fakeNVMeSubsystem{}

	previousTimeout := sharedLocksNodeLockTimeout
	sharedLocksNodeLockTimeout = -time.Nanosecond
	t.Cleanup(func() { sharedLocksNodeLockTimeout = previousTimeout })

	err := core.disconnectNVMeSubsystemForAttachCleanup(context.Background(), fakeSubsys, pi)

	require.NoError(t, err)
	assert.Equal(t, 1, fakeSubsys.disconnectCalls)
}
