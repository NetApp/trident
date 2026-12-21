// Copyright 2026 NetApp, Inc. All Rights Reserved.

package node

import (
	"context"
	stderrors "errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/netapp/trident/config"
	mockTridentController "github.com/netapp/trident/mocks/mock_frontend/mock_csi/mock_tridentcontroller"
	"github.com/netapp/trident/mocks/mock_utils/mock_devices/mock_luks"
	"github.com/netapp/trident/pkg/locks"
	"github.com/netapp/trident/pkg/locks/distlock"
	"github.com/netapp/trident/utils/errors"
	"github.com/netapp/trident/utils/models"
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

// TestReadAllTrackingFiles_NoTrackingFilesReturnsEmpty pins that an empty tracking directory yields no
// publish info and no NodeHelper calls.
func TestReadAllTrackingFiles_NoTrackingFilesReturnsEmpty(t *testing.T) {
	core, _ := newTestCore(t)

	publishInfos := core.readAllTrackingFiles(context.Background())

	assert.Empty(t, publishInfos, "an empty tracking directory must yield no publish info")
}

// TestReadAllTrackingFiles_MissingTrackingDirReturnsEmpty pins that readAllTrackingFiles returns no
// publish infos when the tracking directory does not exist.
func TestReadAllTrackingFiles_MissingTrackingDirReturnsEmpty(t *testing.T) {
	core, _ := newTestCore(t)
	tridentDeviceInfoPath = filepath.Join(tridentDeviceInfoPath, "does-not-exist")

	publishInfos := core.readAllTrackingFiles(context.Background())

	assert.Empty(t, publishInfos, "a missing tracking directory must yield no publish infos")
}

// TestReadAllTrackingFiles pins that readAllTrackingFiles reads only "pvc-*.json" tracking files and
// returns the publish info of each readable, non-empty one.
func TestReadAllTrackingFiles(t *testing.T) {
	const goodVol, errVol, emptyVol = "pvc-good", "pvc-read-error", "pvc-empty"

	core, mocks := newTestCore(t)
	seedTrackingFiles(t, goodVol+".json", errVol+".json", emptyVol+".json", "not-a-volume.json", "pvc-no-ext")

	goodInfo := &models.VolumeTrackingInfo{VolumePublishInfo: *samplePublishInfo(ISCSI)}
	mocks.NodeHelper.EXPECT().ReadTrackingInfo(gomock.Any(), goodVol).Return(goodInfo, nil).Times(1)
	mocks.NodeHelper.EXPECT().ReadTrackingInfo(gomock.Any(), errVol).
		Return(nil, errors.New("read failed")).Times(1)
	mocks.NodeHelper.EXPECT().ReadTrackingInfo(gomock.Any(), emptyVol).Return(nil, nil).Times(1)

	publishInfos := core.readAllTrackingFiles(context.Background())

	require.Len(t, publishInfos, 1, "only the readable, non-empty volume tracking file must be returned")
	assert.Equal(t, goodInfo.VolumePublishInfo, publishInfos[0], "the tracking file's publish info must be returned")
}

func TestOrchestratorError(t *testing.T) {
	conflict := fmt.Errorf("%w: held by node-b", distlock.ErrLockAcquireConflict)
	deleteFailed := fmt.Errorf("%w: lease vol-1", distlock.ErrLockDeleteFailed)
	critical := fmt.Errorf("%w: %w", distlock.ErrCriticalSectionFailed, stderrors.New("cryptsetup failed"))
	other := stderrors.New("cryptsetup failed")

	err := orchestratorError(conflict)
	assert.True(t, errors.IsVolumeStateError(err))
	assert.ErrorIs(t, err, distlock.ErrLockAcquireConflict)

	err = orchestratorError(deleteFailed)
	assert.True(t, errors.IsInternalError(err))
	assert.ErrorIs(t, err, distlock.ErrLockDeleteFailed)

	err = orchestratorError(critical)
	assert.False(t, errors.IsVolumeStateError(err), "CS failures pass through like master")
	assert.ErrorIs(t, err, distlock.ErrCriticalSectionFailed)
	assert.Same(t, critical, err)

	passphrase := fmt.Errorf("%w: %w", distlock.ErrCriticalSectionFailed,
		errors.IncorrectLUKSPassphraseError("wrong passphrase"))
	err = orchestratorError(passphrase)
	assert.True(t, errors.IsIncorrectLUKSPassphraseError(err))
	assert.False(t, errors.IsVolumeStateError(err))

	assert.Same(t, other, orchestratorError(other))
	assert.NoError(t, orchestratorError(nil))

	critical = fmt.Errorf("%w: %w", distlock.ErrCriticalSectionFailed, stderrors.New("cryptsetup failed"))
	conflict = fmt.Errorf("%w: held by node-b", distlock.ErrLockAcquireConflict)
	err = orchestratorError(critical)
	assert.False(t, errors.IsInternalError(err), "CS failures pass through like master")
	assert.ErrorIs(t, err, distlock.ErrCriticalSectionFailed)

	err = orchestratorError(conflict)
	assert.True(t, errors.IsVolumeStateError(err))
	assert.ErrorIs(t, err, distlock.ErrLockAcquireConflict)
}
