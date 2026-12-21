// Copyright 2026 NetApp, Inc. All Rights Reserved.

package fcp

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netapp/trident/config"
	"github.com/netapp/trident/pkg/host/adapter/block"
	fcpadapter "github.com/netapp/trident/pkg/host/adapter/fcp"
	"github.com/netapp/trident/pkg/host/service/fcp"
	"github.com/netapp/trident/pkg/host/service/luks"
	"github.com/netapp/trident/pkg/host/service/mpath"
	"github.com/netapp/trident/pkg/host/service/scsi"
	"github.com/netapp/trident/pkg/locks/distlock"
	tridenterrors "github.com/netapp/trident/utils/errors"
	"github.com/netapp/trident/utils/models"
)

var noUsablePaths = &mpath.NoUsablePathsError{}

func luksStackState() *models.VolumeAttachState {
	state := fcpStackState(diskInfo(), mpathInfo(), cryptInfo())
	state.Encryption = models.EncryptionLUKS
	state.ProvisionerAccessMode = config.ReadWriteMany
	return state
}

func detachSpec() *models.VolumeDetachSpec {
	return &models.VolumeDetachSpec{InternalID: testInternalID}
}

func TestDetach_FullStack(t *testing.T) {
	r := newRig()

	err := r.d.Detach(context.Background(), testVolumeID, luksStackState(), detachSpec())

	require.NoError(t, err)
	assert.Equal(t, []string{
		"fcp.paths " + testWWNN,
		"fs.removeexpandmount /staging",
		"fs.unmount /staging force=false",
		"luks.close " + testCryptUUID,
		"mpath.flush " + testMpathUUID + " force=false",
		"scsi.delete " + testWWID + " force=false",
		"mpath.ghost " + testMpathUUID + " " + testSerial,
		"luks.byuuid " + testCryptUUID,
		"luks.close " + testCryptUUID,
		"mpath.flush " + testMpathUUID + " force=true",
		"scsi.delete " + testWWID + " force=false",
	}, r.calls())
	require.Len(t, r.luks.closeVols, 2)
	assert.Equal(t, "trident_pvc_1", r.luks.closeVols[0].UUID)
	assert.Equal(t, testVolumeID, r.luks.closeVols[0].Name)
	assert.Equal(t, config.ReadWriteMany, r.luks.closeVols[0].Access)
}

func TestDetach_WithoutEncryption(t *testing.T) {
	r := newRig()

	err := r.d.Detach(context.Background(), testVolumeID, fcpStackState(diskInfo(), mpathInfo()), detachSpec())

	require.NoError(t, err)
	assert.Zero(t, r.luks.closeN)
	assert.Contains(t, r.calls(), "mpath.flush "+testMpathUUID+" force=false")
	assert.Contains(t, r.calls(), "scsi.delete "+testWWID+" force=false")
}

func TestDetach_InvalidInputs(t *testing.T) {
	tests := map[string]struct {
		volumeID string
		state    *models.VolumeAttachState
		spec     *models.VolumeDetachSpec
		wantErr  string
	}{
		"empty volume ID": {"", luksStackState(), detachSpec(), "cannot detach FCP volume with no volume ID"},
		"nil state":       {testVolumeID, nil, detachSpec(), "cannot detach FCP volume pvc-1 with no attachment state"},
		"nil spec":        {testVolumeID, luksStackState(), nil, "cannot detach FCP volume pvc-1 with no specification"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			r := newRig()

			err := r.d.Detach(context.Background(), tt.volumeID, tt.state, tt.spec)

			assert.EqualError(t, err, tt.wantErr)
			assert.Empty(t, r.calls())
		})
	}
}

func TestDetach_EmptyStackOnlyUnmounts(t *testing.T) {
	r := newRig()
	r.scsi.bySerial = nil
	r.scsi.bySerialErr = tridenterrors.NotFoundError("gone")
	state := fcpStackState(models.BlockDeviceInfo{Type: models.BlockDeviceMpath}, models.BlockDeviceInfo{ID: testWWID})

	err := r.d.Detach(context.Background(), testVolumeID, state, detachSpec())

	require.NoError(t, err)
	assert.Equal(t, []string{
		"fcp.paths " + testWWNN,
		"fs.removeexpandmount /staging",
		"fs.unmount /staging force=false",
	}, r.calls())
}

func TestDetach_WithoutGlobalMount(t *testing.T) {
	r := newRig()
	state := fcpStackState(diskInfo(), mpathInfo())
	state.GlobalMount = ""

	require.NoError(t, r.d.Detach(context.Background(), testVolumeID, state, detachSpec()))

	for _, c := range r.calls() {
		assert.NotContains(t, c, "fs.")
	}
}

func TestDetach_GlobalMountFailures(t *testing.T) {
	t.Run("expand mount cleanup failure", func(t *testing.T) {
		r := newRig()
		r.fs.expandMountErr = errBoom

		err := r.d.Detach(context.Background(), testVolumeID, luksStackState(), detachSpec())

		assert.EqualError(t, err, "failed to remove temporary directory in staging target path /staging; boom")
		assert.Zero(t, r.luks.closeN)
	})

	t.Run("unmount failure fails the detach", func(t *testing.T) {
		r := newRig()
		r.fs.unmountErr = errBoom

		err := r.d.Detach(context.Background(), testVolumeID, luksStackState(), detachSpec())

		assert.ErrorIs(t, err, errBoom)
		assert.Zero(t, r.luks.closeN)
	})

	t.Run("unmount failure is ignored on force", func(t *testing.T) {
		r := newRig()
		r.fs.unmountErr = errBoom
		spec := detachSpec()
		spec.Force = true

		require.NoError(t, r.d.Detach(context.Background(), testVolumeID, luksStackState(), spec))

		assert.True(t, r.fs.unmountForce)
		assert.NotContains(t, r.calls(), "mpath.flush "+testMpathUUID+" force=false", "force skips the flush")
		assert.Contains(t, r.calls(), "mpath.flush "+testMpathUUID+" force=true")
	})
}

func TestDetach_TransportState(t *testing.T) {
	escalating := map[string]error{
		"no hosts":          fmt.Errorf("%w %s", fcp.ErrNoHosts, testWWNN),
		"no target ids":     fmt.Errorf("%w %s", fcp.ErrNoTargetIDs, testWWNN),
		"empty wwnn":        fcpadapter.ErrEmptyWWNN,
		"fc class missing":  fcpadapter.ErrFCClassUnavailable,
		"unsupported":       tridenterrors.UnsupportedError("no fc"),
		"wrapped no hosts":  fmt.Errorf("lookup: %w", fcp.ErrNoHosts),
		"wrapped empty wwn": fmt.Errorf("lookup: %w", fcpadapter.ErrEmptyWWNN),
	}
	for name, pathsErr := range escalating {
		t.Run(name+" escalates to force detach", func(t *testing.T) {
			r := newRig()
			r.fcp.pathsErr = pathsErr

			require.NoError(t, r.d.Detach(context.Background(), testVolumeID, luksStackState(), detachSpec()))

			assert.True(t, r.fs.unmountForce)
			assert.Contains(t, r.calls(), "mpath.flush "+testMpathUUID+" force=true")
			assert.Contains(t, r.calls(), "scsi.delete "+testWWID+" force=true")
		})
	}

	t.Run("a phase-4 removal failure on a map with no usable paths is tolerated", func(t *testing.T) {
		r := newRig()
		r.mpath.flushErrs = []error{noUsablePaths}
		spec := detachSpec()
		spec.Force = true

		require.NoError(t, r.d.Detach(context.Background(), testVolumeID, luksStackState(), spec))

		assert.Equal(t, 1, r.mpath.flushN)
	})

	t.Run("a forced phase-4 removal failure fails the detach", func(t *testing.T) {
		r := newRig()
		r.mpath.flushErrs = []error{errBoom}
		spec := detachSpec()
		spec.Force = true

		require.ErrorIs(t, r.d.Detach(context.Background(), testVolumeID, luksStackState(), spec), errBoom)
	})

	t.Run("other path errors are returned", func(t *testing.T) {
		r := newRig()
		r.fcp.pathsErr = errBoom

		err := r.d.Detach(context.Background(), testVolumeID, luksStackState(), detachSpec())

		assert.ErrorIs(t, err, errBoom)
		assert.Equal(t, []string{"fcp.paths " + testWWNN}, r.calls())
	})
}

func TestDetach_LUKSCloseFailure(t *testing.T) {
	t.Run("close failure fails the detach", func(t *testing.T) {
		r := newRig()
		r.luks.closeErrs = []error{errBoom}

		err := r.d.Detach(context.Background(), testVolumeID, luksStackState(), detachSpec())

		assert.ErrorIs(t, err, errBoom)
		assert.Zero(t, r.mpath.flushN)
	})

	t.Run("first failure starts the window and later failures keep it", func(t *testing.T) {
		r := newRig()
		r.luks.closeErrs = []error{errBoom, errBoom}

		require.ErrorIs(t, r.d.Detach(context.Background(), testVolumeID, luksStackState(), detachSpec()), errBoom)
		first, ok := r.d.luksCloseFailedAt[testVolumeID]
		require.True(t, ok)
		require.ErrorIs(t, r.d.Detach(context.Background(), testVolumeID, luksStackState(), detachSpec()), errBoom)
		assert.Equal(t, first, r.d.luksCloseFailedAt[testVolumeID])
	})

	t.Run("expired window continues the teardown and a failed final close still clears it", func(t *testing.T) {
		r := newRig()
		r.luks.closeErrs = []error{errBoom, errBoom}
		r.d.luksCloseFailedAt[testVolumeID] = time.Now().Add(-luksCloseMaxWait - time.Second)

		require.NoError(t, r.d.Detach(context.Background(), testVolumeID, luksStackState(), detachSpec()))

		assert.Contains(t, r.calls(), "mpath.flush "+testMpathUUID+" force=false")
		assert.Contains(t, r.calls(), "scsi.delete "+testWWID+" force=false")
		assert.Equal(t, 2, r.luks.closeN)
		assert.NotContains(t, r.d.luksCloseFailedAt, testVolumeID)
	})

	t.Run("a successful close clears the window", func(t *testing.T) {
		r := newRig()
		r.d.luksCloseFailedAt[testVolumeID] = time.Now()

		require.NoError(t, r.d.Detach(context.Background(), testVolumeID, luksStackState(), detachSpec()))

		assert.NotContains(t, r.d.luksCloseFailedAt, testVolumeID)
	})

	t.Run("the phase-4 close clears an expired window", func(t *testing.T) {
		r := newRig()
		r.luks.closeErrs = []error{errBoom}
		r.d.luksCloseFailedAt[testVolumeID] = time.Now().Add(-luksCloseMaxWait - time.Second)

		require.NoError(t, r.d.Detach(context.Background(), testVolumeID, luksStackState(), detachSpec()))

		assert.NotContains(t, r.d.luksCloseFailedAt, testVolumeID)
	})

	t.Run("context and lease errors do not start the window", func(t *testing.T) {
		for _, err := range []error{
			context.DeadlineExceeded, context.Canceled, distlock.ErrLockAcquireConflict, distlock.ErrLockDeleteFailed,
		} {
			r := newRig()
			r.luks.closeErrs = []error{err}

			require.ErrorIs(t, r.d.Detach(context.Background(), testVolumeID, luksStackState(), detachSpec()), err)
			assert.NotContains(t, r.d.luksCloseFailedAt, testVolumeID)
		}
	})

	t.Run("force does not skip a soft close failure", func(t *testing.T) {
		r := newRig()
		r.luks.closeErrs = []error{errBoom}
		spec := detachSpec()
		spec.Force = true

		assert.ErrorIs(t, r.d.Detach(context.Background(), testVolumeID, luksStackState(), spec), errBoom)
	})
}

func TestDetach_LeaseErrorOnFirstCloseFailsDetach(t *testing.T) {
	for name, leaseErr := range map[string]error{
		"held by another host": distlock.ErrLockAcquireConflict,
		"could not be deleted": distlock.ErrLockDeleteFailed,
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig()
			r.luks.closeErrs = []error{leaseErr}

			err := r.d.Detach(context.Background(), testVolumeID, luksStackState(), detachSpec())

			assert.ErrorIs(t, err, leaseErr)
			assert.Zero(t, r.mpath.flushN)
			assert.Zero(t, r.scsi.deleteN)
			assert.Equal(t, []string{
				"fcp.paths " + testWWNN,
				"fs.removeexpandmount /staging",
				"fs.unmount /staging force=false",
				"luks.close " + testCryptUUID,
			}, r.calls())
		})
	}
}

func TestDetach_MpathFlushFailureWindow(t *testing.T) {
	t.Run("failure fails the detach and removes a ghost", func(t *testing.T) {
		r := newRig()
		r.mpath.flushErrs = []error{errBoom}

		err := r.d.Detach(context.Background(), testVolumeID, luksStackState(), detachSpec())

		assert.ErrorIs(t, err, errBoom)
		assert.Contains(t, r.calls(), "mpath.ghost "+testMpathUUID+" "+testSerial)
		assert.Zero(t, r.scsi.deleteN)
	})

	t.Run("flush failure without expiry is not continued by the driver", func(t *testing.T) {
		r := newRig()
		r.mpath.flushErrs = []error{fmt.Errorf("flush: %w", errBoom)}

		err := r.d.Detach(context.Background(), testVolumeID, luksStackState(), detachSpec())

		assert.ErrorIs(t, err, errBoom)
		assert.Zero(t, r.scsi.deleteN)
	})

	t.Run("failure with no usable path starts the window and later failures keep it", func(t *testing.T) {
		r := newRig()
		r.mpath.flushErrs = []error{noUsablePaths, noUsablePaths}

		require.ErrorIs(t, r.d.Detach(context.Background(), testVolumeID, luksStackState(), detachSpec()), noUsablePaths)
		first, ok := r.d.mpathFlushFailedAt[testMpathUUID]
		require.True(t, ok)
		require.ErrorIs(t, r.d.Detach(context.Background(), testVolumeID, luksStackState(), detachSpec()), noUsablePaths)
		assert.Equal(t, first, r.d.mpathFlushFailedAt[testMpathUUID])
	})

	t.Run("another failure clears the window and is returned", func(t *testing.T) {
		r := newRig()
		r.mpath.flushErrs = []error{errBoom}
		r.d.mpathFlushFailedAt[testMpathUUID] = time.Now().Add(-mpathFlushMaxWait - time.Second)

		require.ErrorIs(t, r.d.Detach(context.Background(), testVolumeID, luksStackState(), detachSpec()), errBoom)
		assert.NotContains(t, r.d.mpathFlushFailedAt, testMpathUUID)
	})

	t.Run("a context error leaves the window as it is", func(t *testing.T) {
		r := newRig()
		r.mpath.flushErrs = []error{context.DeadlineExceeded}
		since := time.Now().Add(-time.Minute)
		r.d.mpathFlushFailedAt[testMpathUUID] = since

		require.ErrorIs(t, r.d.Detach(context.Background(), testVolumeID, luksStackState(), detachSpec()),
			context.DeadlineExceeded)
		assert.Equal(t, since, r.d.mpathFlushFailedAt[testMpathUUID])
	})

	t.Run("a successful flush clears the window", func(t *testing.T) {
		r := newRig()
		r.d.mpathFlushFailedAt[testMpathUUID] = time.Now()

		require.NoError(t, r.d.Detach(context.Background(), testVolumeID, luksStackState(), detachSpec()))
		assert.NotContains(t, r.d.mpathFlushFailedAt, testMpathUUID)
	})

	t.Run("expired window continues the teardown and clears the window", func(t *testing.T) {
		r := newRig()
		r.mpath.flushErrs = []error{noUsablePaths}
		r.d.mpathFlushFailedAt[testMpathUUID] = time.Now().Add(-mpathFlushMaxWait - time.Second)

		require.NoError(t, r.d.Detach(context.Background(), testVolumeID, luksStackState(), detachSpec()))

		assert.Contains(t, r.calls(), "mpath.ghost "+testMpathUUID+" "+testSerial)
		assert.Contains(t, r.calls(), "scsi.delete "+testWWID+" force=true", "an expired window ignores disk removal errors")
		assert.NotContains(t, r.d.mpathFlushFailedAt, testMpathUUID)
	})

	t.Run("a phase-4 removal failure after an expired window fails the detach", func(t *testing.T) {
		r := newRig()
		r.mpath.flushErrs = []error{noUsablePaths, errBoom}
		r.d.mpathFlushFailedAt[testMpathUUID] = time.Now().Add(-mpathFlushMaxWait - time.Second)

		require.ErrorIs(t, r.d.Detach(context.Background(), testVolumeID, luksStackState(), detachSpec()), errBoom)
	})

	t.Run("unsafe detach ignores the failure", func(t *testing.T) {
		r := newRig()
		r.mpath.flushErrs = []error{errBoom}
		spec := detachSpec()
		spec.IgnoreFlushErrors = true

		require.NoError(t, r.d.Detach(context.Background(), testVolumeID, luksStackState(), spec))

		assert.Contains(t, r.calls(), "scsi.delete "+testWWID+" force=true")
	})
}

func TestDetach_SCSIDeleteFailure(t *testing.T) {
	t.Run("fails the detach", func(t *testing.T) {
		r := newRig()
		r.scsi.deleteErrs = []error{errBoom}

		err := r.d.Detach(context.Background(), testVolumeID, luksStackState(), detachSpec())

		assert.EqualError(t, err, "failed to delete SCSI devices with WWID: "+testWWID+"; boom")
		assert.ErrorIs(t, err, errBoom)
	})

	t.Run("unsafe detach continues", func(t *testing.T) {
		r := newRig()
		r.scsi.deleteErrs = []error{errBoom}
		spec := detachSpec()
		spec.IgnoreFlushErrors = true

		require.NoError(t, r.d.Detach(context.Background(), testVolumeID, luksStackState(), spec))

		assert.Equal(t, 2, r.scsi.deleteN)
	})
}

func TestDetach_CleanupFailuresAreTolerated(t *testing.T) {
	r := newRig()
	r.scsi.deleteErrs = []error{nil, errBoom}
	r.mpath.ghostErr = errBoom

	require.NoError(t, r.d.Detach(context.Background(), testVolumeID, luksStackState(), detachSpec()))

	assert.Equal(t, 2, r.luks.closeN)
	assert.Equal(t, 2, r.mpath.flushN)
	assert.Equal(t, 2, r.scsi.deleteN)
}

func TestDetach_FinalMpathFlushFailureFailsDetach(t *testing.T) {
	r := newRig()
	r.mpath.flushErrs = []error{nil, errBoom}

	err := r.d.Detach(context.Background(), testVolumeID, luksStackState(), detachSpec())

	assert.ErrorIs(t, err, errBoom)
	assert.Equal(t, 2, r.mpath.flushN)
}

func TestRemoveMapper(t *testing.T) {
	t.Run("closes the crypt layer", func(t *testing.T) {
		r := newRig()
		r.luks.byUUIDErr = errBoom

		closed, err := r.d.removeMapper(context.Background(), testVolumeID, testInternalID, luksStackState())

		require.NoError(t, err)
		assert.False(t, closed)
		assert.Equal(t, []string{"luks.byuuid " + testCryptUUID, "luks.close " + testCryptUUID}, r.calls())
		require.Len(t, r.luks.closeVols, 1)
		assert.Equal(t, luks.MakeVolumeInfo(testVolumeID, testInternalID, config.ReadWriteMany), r.luks.closeVols[0])
	})

	t.Run("no crypt layer", func(t *testing.T) {
		r := newRig()
		state := fcpStackState(diskInfo(), mpathInfo())

		closed, err := r.d.removeMapper(context.Background(), testVolumeID, testInternalID, state)

		require.NoError(t, err)
		assert.False(t, closed)
		assert.Zero(t, r.luks.closeN)
	})

	t.Run("a lease that could not be deleted fails the detach", func(t *testing.T) {
		r := newRig()
		r.luks.closeErrs = []error{distlock.ErrLockDeleteFailed}

		closed, err := r.d.removeMapper(context.Background(), testVolumeID, testInternalID, luksStackState())

		assert.False(t, closed)
		assert.ErrorIs(t, err, distlock.ErrLockDeleteFailed)
	})

	t.Run("a lease held by another host is logged", func(t *testing.T) {
		r := newRig()
		r.luks.closeErrs = []error{distlock.ErrLockAcquireConflict}

		closed, err := r.d.removeMapper(context.Background(), testVolumeID, testInternalID, luksStackState())

		assert.False(t, closed)
		assert.NoError(t, err)
	})

	t.Run("a critical-section failure is returned", func(t *testing.T) {
		r := newRig()
		csErr := fmt.Errorf("%w: %w", distlock.ErrCriticalSectionFailed, errBoom)
		r.luks.closeErrs = []error{csErr}

		closed, err := r.d.removeMapper(context.Background(), testVolumeID, testInternalID, luksStackState())

		assert.False(t, closed)
		assert.ErrorIs(t, err, distlock.ErrCriticalSectionFailed)
	})

	t.Run("a non-lease close failure is logged, not returned", func(t *testing.T) {
		r := newRig()
		r.luks.closeErrs = []error{context.DeadlineExceeded}

		closed, err := r.d.removeMapper(context.Background(), testVolumeID, testInternalID, luksStackState())

		assert.False(t, closed)
		assert.NoError(t, err)
	})
}

func TestDetach_Phase4LeaseAndCriticalSection(t *testing.T) {
	t.Run("delete-failed on final close fails detach", func(t *testing.T) {
		r := newRig()
		r.luks.closeErrs = []error{nil, distlock.ErrLockDeleteFailed}

		err := r.d.Detach(context.Background(), testVolumeID, luksStackState(), detachSpec())

		assert.ErrorIs(t, err, distlock.ErrLockDeleteFailed)
		assert.Equal(t, 1, r.mpath.flushN, "mpath soft flush ran; phase-4 force flush did not")
	})

	t.Run("critical-section on final close fails detach", func(t *testing.T) {
		r := newRig()
		r.luks.closeErrs = []error{nil, fmt.Errorf("%w: %w", distlock.ErrCriticalSectionFailed, errBoom)}

		err := r.d.Detach(context.Background(), testVolumeID, luksStackState(), detachSpec())

		assert.ErrorIs(t, err, distlock.ErrCriticalSectionFailed)
		assert.Equal(t, 1, r.mpath.flushN)
	})

	t.Run("conflict on final close is tolerated", func(t *testing.T) {
		r := newRig()
		r.luks.closeErrs = []error{nil, distlock.ErrLockAcquireConflict}

		require.NoError(t, r.d.Detach(context.Background(), testVolumeID, luksStackState(), detachSpec()))

		assert.Equal(t, 2, r.luks.closeN)
		assert.Equal(t, 2, r.mpath.flushN)
	})
}

func TestDetach_ClosesMapperTwice(t *testing.T) {
	t.Run("successful close is followed by a phase-4 close", func(t *testing.T) {
		r := newRig()

		require.NoError(t, r.d.Detach(context.Background(), testVolumeID, luksStackState(), detachSpec()))

		assert.Equal(t, 2, r.luks.closeN)
	})

	t.Run("a close failure fails the detach before the phase-4 close", func(t *testing.T) {
		r := newRig()
		r.luks.closeErrs = []error{errBoom}

		require.Error(t, r.d.Detach(context.Background(), testVolumeID, luksStackState(), detachSpec()))

		assert.Equal(t, 1, r.luks.closeN)
	})
}

func TestDetach_MissingGhostIsSilent(t *testing.T) {
	r := newRig()
	r.mpath.ghostErr = tridenterrors.NotFoundError("gone")

	require.NoError(t, r.d.Detach(context.Background(), testVolumeID, luksStackState(), detachSpec()))
}

func TestDetach_LeftoverDevicePathRebuildsMpath(t *testing.T) {
	r := newRig()
	r.scsi.bySerialErr = tridenterrors.NotFoundError("none")
	leftoverUUID := "mpath-53455249414c3031" // hex(SERIAL01)
	r.block.byName = block.NewSizedDMDeviceForTest("dm-9", testMapperName, leftoverUUID, 100)
	state := &models.VolumeAttachState{GlobalMount: "/staging", DevicePath: "/dev/dm-9"}
	state.FCTargetWWNN = testWWNN
	state.FCPLunSerial = testSerial

	require.NoError(t, r.d.Detach(context.Background(), testVolumeID, state, detachSpec()))

	assert.Equal(t, "dm-9", r.block.byNameArg)
	assert.Contains(t, r.calls(), "mpath.flush "+leftoverUUID+" force=false")
}

func TestDetach_LeftoverLegacyDevicePathEdgeCases(t *testing.T) {
	const leftoverUUID = "mpath-53455249414c3031"
	legacyState := func(devicePath string) *models.VolumeAttachState {
		state := &models.VolumeAttachState{GlobalMount: "/staging", DevicePath: devicePath}
		state.FCTargetWWNN = testWWNN
		state.FCPLunSerial = testSerial
		return state
	}
	newLegacyRig := func() *rig {
		r := newRig()
		r.scsi.bySerialErr = tridenterrors.NotFoundError("none")
		return r
	}

	t.Run("a /dev/mapper path is not resolved", func(t *testing.T) {
		r := newLegacyRig()
		r.block.byName = block.NewSizedDMDeviceForTest("dm-9", testMapperName, leftoverUUID, 100)

		state := legacyState("/dev/mapper/" + testMapperName)

		require.NoError(t, r.d.Detach(context.Background(), testVolumeID, state, detachSpec()))

		assert.NotContains(t, r.calls(), "mpath.flush "+leftoverUUID+" force=false")
	})

	t.Run("a crypt dm-N path is not a multipath map and is not flushed", func(t *testing.T) {
		r := newLegacyRig()
		r.block.byNames = map[string]*block.Device{
			"dm-4": block.NewCryptDeviceOnForTest("dm-4", testLUKSName, testCryptUUID, "dm-9"),
			"dm-9": block.NewSizedDMDeviceForTest("dm-9", testMapperName, leftoverUUID, 100),
		}

		require.NoError(t, r.d.Detach(context.Background(), testVolumeID, legacyState("/dev/dm-4"), detachSpec()))

		assert.NotContains(t, r.calls(), "mpath.flush "+leftoverUUID+" force=false")
	})

	luksState := func(devicePath string) *models.VolumeAttachState {
		state := legacyState(devicePath)
		state.Encryption = models.EncryptionLUKS
		return state
	}
	luksRig := func(slaves ...string) *rig {
		r := newLegacyRig()
		r.luks.byInternal = luks.NewDeviceForTest("dm-4", testLUKSName, testCryptUUID)
		r.luks.byInternalErr = nil
		r.block.byNames = map[string]*block.Device{
			"dm-4": block.NewCryptDeviceOnForTest("dm-4", testLUKSName, testCryptUUID, slaves...),
			"dm-9": block.NewSizedDMDeviceForTest("dm-9", testMapperName, leftoverUUID, 100),
			"dm-7": block.NewSizedDMDeviceForTest("dm-7", "stale", "mpath-ffff", 100),
		}
		return r
	}

	t.Run("a stale dm-N falls back to the map below the LUKS mapper found by internal ID", func(t *testing.T) {
		r := luksRig("dm-9")

		require.NoError(t, r.d.Detach(context.Background(), testVolumeID, luksState("/dev/dm-7"), detachSpec()))

		assert.NotContains(t, r.calls(), "mpath.flush mpath-ffff force=false")
		assert.Contains(t, r.calls(), "mpath.flush "+leftoverUUID+" force=false")
	})

	t.Run("a /dev/mapper path on a LUKS volume falls back to the internal ID", func(t *testing.T) {
		r := luksRig("dm-9")

		state := luksState("/dev/mapper/" + testLUKSName)

		require.NoError(t, r.d.Detach(context.Background(), testVolumeID, state, detachSpec()))

		assert.Contains(t, r.calls(), "mpath.flush "+leftoverUUID+" force=false")
	})

	t.Run("a LUKS mapper without exactly one underlying device is not followed", func(t *testing.T) {
		r := luksRig("dm-8", "dm-9")

		state := luksState("/dev/mapper/" + testLUKSName)

		require.NoError(t, r.d.Detach(context.Background(), testVolumeID, state, detachSpec()))

		assert.NotContains(t, r.calls(), "mpath.flush "+leftoverUUID+" force=false")
	})

	t.Run("a LUKS volume with no open mapper leaves nothing to flush", func(t *testing.T) {
		r := newLegacyRig()

		state := luksState("/dev/mapper/" + testLUKSName)

		require.NoError(t, r.d.Detach(context.Background(), testVolumeID, state, detachSpec()))

		assert.NotContains(t, r.calls(), "mpath.flush "+leftoverUUID+" force=false")
	})
}

func TestDetach_LeftoverDevicePathWithoutSerialSkipsFlush(t *testing.T) {
	r := newRig()
	r.scsi.bySerialErr = tridenterrors.NotFoundError("none")
	r.block.byName = block.NewSizedDMDeviceForTest("dm-9", testMapperName, "mpath-53455249414c3031", 100)
	state := &models.VolumeAttachState{GlobalMount: "/staging", DevicePath: "/dev/dm-9"}
	state.FCTargetWWNN = testWWNN

	require.NoError(t, r.d.Detach(context.Background(), testVolumeID, state, detachSpec()))

	assert.Zero(t, r.mpath.flushN)
	assert.NotContains(t, r.calls(), "block.device dm-9")
}

func TestDetach_RebuildsStackFromTheHost(t *testing.T) {
	r := newRig()
	r.scsi.bySerial = []*scsi.Device{scsi.NewDeviceForTest("sdb", testWWID, 7)}
	r.block.stack = []*block.Device{
		block.NewDeviceForTest("sdb"),
		block.NewCryptDeviceForTest("dm-3", testMapperName, testMpathUUID),
	}
	state := &models.VolumeAttachState{GlobalMount: "/staging"}
	state.FCTargetWWNN = testWWNN
	state.FCPLunSerial = testSerial

	require.NoError(t, r.d.Detach(context.Background(), testVolumeID, state, detachSpec()))

	assert.Equal(t, "sdb", r.block.stackFrom)
	assert.Contains(t, r.calls(), "mpath.flush "+testMpathUUID+" force=false")
	assert.Contains(t, r.calls(), "scsi.delete "+testWWID+" force=false")
}

func TestDetach_RebuildsEncryptedStackFromRecordedMapper(t *testing.T) {
	r := newRig()
	r.scsi.bySerial = []*scsi.Device{scsi.NewDeviceForTest("sdb", testWWID, 7)}
	r.block.stack = []*block.Device{
		block.NewDeviceForTest("sdb"),
		block.NewCryptDeviceForTest("dm-3", testMapperName, testMpathUUID),
	}
	r.luks.byInternal = luks.NewDeviceForTest("dm-4", testLUKSName, testCryptUUID)
	r.luks.byInternalErr = nil
	state := &models.VolumeAttachState{GlobalMount: "/staging", Encryption: models.EncryptionLUKS}
	state.FCTargetWWNN = testWWNN
	state.FCPLunSerial = testSerial

	require.NoError(t, r.d.Detach(context.Background(), testVolumeID, state, detachSpec()))

	assert.Contains(t, r.calls(), "luks.byinternal "+testInternalID)
	assert.Contains(t, r.calls(), "luks.close "+testCryptUUID)
}

func TestDetach_ResolveDevicesErrorFailsDetach(t *testing.T) {
	r := newRig()
	r.block.stackErr = errBoom
	r.scsi.bySerial = []*scsi.Device{scsi.NewDeviceForTest("sdb", testWWID, 7)}
	state := &models.VolumeAttachState{GlobalMount: "/staging"}
	state.FCTargetWWNN = testWWNN
	state.FCPLunSerial = testSerial

	err := r.d.Detach(context.Background(), testVolumeID, state, detachSpec())

	assert.ErrorIs(t, err, errBoom)
	assert.Equal(t, []string{
		"fcp.paths " + testWWNN,
		"scsi.byserial 0 " + testSerial,
		"block.stack sdb",
	}, r.calls())
	assert.Zero(t, r.mpath.flushN)
	assert.Zero(t, r.luks.closeN)
}

func TestDetach_ResolveDevicesErrorFailsEvenWithForce(t *testing.T) {
	r := newRig()
	r.block.stackErr = errBoom
	r.scsi.bySerial = []*scsi.Device{scsi.NewDeviceForTest("sdb", testWWID, 7)}
	state := &models.VolumeAttachState{GlobalMount: "/staging"}
	state.FCTargetWWNN = testWWNN
	state.FCPLunSerial = testSerial
	spec := detachSpec()
	spec.Force = true

	err := r.d.Detach(context.Background(), testVolumeID, state, spec)

	assert.ErrorIs(t, err, errBoom)
	for _, c := range r.calls() {
		assert.NotContains(t, c, "fs.")
		assert.NotContains(t, c, "mpath.")
		assert.NotContains(t, c, "luks.close")
	}
}
