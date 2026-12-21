// Copyright 2026 NetApp, Inc. All Rights Reserved.

package nvme

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netapp/trident/config"
	adapterblock "github.com/netapp/trident/pkg/host/adapter/block"
	adapter "github.com/netapp/trident/pkg/host/adapter/nvme"
	"github.com/netapp/trident/pkg/host/service/filesystem"
	"github.com/netapp/trident/pkg/host/service/luks"
	"github.com/netapp/trident/pkg/host/service/nvme"
	"github.com/netapp/trident/pkg/locks/distlock"
	tridenterrors "github.com/netapp/trident/utils/errors"
	"github.com/netapp/trident/utils/models"
)

type detachNVMe struct {
	nvme.Service
	deviceErr   error
	flushOpts   []nvme.FlushOptions
	flushErr    error
	disconnects []string
}

func (n *detachNVMe) HasLivePath(context.Context, string) bool { return false }

func (n *detachNVMe) DeviceByUUID(context.Context, string, string) (*nvme.Device, error) {
	if n.deviceErr != nil {
		return nil, n.deviceErr
	}
	return &nvme.Device{}, nil
}

func (n *detachNVMe) EnsureFlush(_ context.Context, _ *nvme.Device, opts nvme.FlushOptions) error {
	n.flushOpts = append(n.flushOpts, opts)
	return n.flushErr
}

func (n *detachNVMe) Subsystem(_ context.Context, nqn string) (*nvme.Subsystem, error) {
	return adapter.NewSubsystemForTest(nqn), nil
}

func (n *detachNVMe) Disconnect(_ context.Context, nqn string) error {
	n.disconnects = append(n.disconnects, nqn)
	return nil
}

type liveNVMe struct{ detachNVMe }

func (n *liveNVMe) DeviceByUUID(_ context.Context, nqn, nsUUID string) (*nvme.Device, error) {
	return nvme.NewDeviceForTest(nqn, nsUUID, "nvme0n1"), nil
}

type detachLUKS struct {
	luks.Service
	closes   []string
	vols     []luks.VolumeInfo
	closeErr error
	// stackCloseErr fails only the closes in the stack teardown.
	stackCloseErr error
	// finalCloseErr fails only the final close, which follows a DeviceByUUID lookup.
	finalCloseErr error
	mapper        *luks.Device
	final         bool
}

func (l *detachLUKS) DeviceByInternalID(context.Context, string) (*luks.Device, error) {
	if l.mapper == nil {
		return nil, tridenterrors.NotFoundError("no mapper")
	}
	return l.mapper, nil
}

func (l *detachLUKS) DeviceByUUID(context.Context, string) (*luks.Device, error) {
	l.final = true
	if l.mapper == nil {
		return nil, tridenterrors.NotFoundError("no mapper")
	}
	return l.mapper, nil
}

func (l *detachLUKS) EnsureClose(_ context.Context, volInfo luks.VolumeInfo, uuid string) error {
	l.closes = append(l.closes, uuid)
	l.vols = append(l.vols, volInfo)
	final := l.final
	l.final = false
	if final {
		if l.finalCloseErr != nil {
			return l.finalCloseErr
		}
		return l.closeErr
	}
	if l.stackCloseErr != nil {
		return l.stackCloseErr
	}
	return l.closeErr
}

type detachFS struct{ filesystem.Service }

func (detachFS) EnsureUnmount(context.Context, string, bool) error { return nil }
func (detachFS) RemoveExpandMount(context.Context, string) error   { return nil }

func detachState() *models.VolumeAttachState {
	state := &models.VolumeAttachState{}
	state.NVMeSubsystemNQN = "nqn.sub"
	state.NVMeNamespaceUUID = "ns-1"
	state.Encryption = models.EncryptionLUKS
	state.BlockAttachInfo.Devices = models.BlockDeviceStack{
		{ID: "ns-1", Type: models.BlockDeviceDisk},
		{ID: "CRYPT-LUKS2-x", Type: models.BlockDeviceCrypt, Base: "ns-1"},
	}
	return state
}

func TestDetach_InvalidInputs(t *testing.T) {
	state := &models.VolumeAttachState{}
	spec := &models.VolumeDetachSpec{}
	tests := map[string]struct {
		volumeID string
		state    *models.VolumeAttachState
		spec     *models.VolumeDetachSpec
		wantErr  string
	}{
		"empty volume ID": {"", state, spec, "cannot detach NVMe volume with no volume ID"},
		"nil state":       {"pvc-1", nil, spec, "cannot detach NVMe volume pvc-1 with no attachment state"},
		"nil spec":        {"pvc-1", state, nil, "cannot detach NVMe volume pvc-1 with no specification"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			err := newDriver().Detach(context.Background(), tt.volumeID, tt.state, tt.spec)

			assert.EqualError(t, err, tt.wantErr)
		})
	}
}

func TestDetach_PublishedSessions(t *testing.T) {
	ctx := context.Background()

	t.Run("disconnects the subsystem of the last published namespace and removes the mapper", func(t *testing.T) {
		n, l := &detachNVMe{}, &detachLUKS{}
		d := newDriver(withNVMe(n), withLUKS(l), withFilesystem(detachFS{}))
		d.Store(ctx, "pvc-1", trackingInfo("nqn.sub", "ns-1", "1.1.1.1"))

		err := d.Detach(ctx, "pvc-1", detachState(), &models.VolumeDetachSpec{IgnoreFlushErrors: true})

		require.NoError(t, err)
		assert.False(t, d.sessionStore.SessionExists("nqn.sub"))
		assert.Equal(t, []string{"nqn.sub"}, n.disconnects)
		assert.Equal(t, []string{"CRYPT-LUKS2-x", "CRYPT-LUKS2-x"}, l.closes)
		assert.Equal(t, []nvme.FlushOptions{{IgnoreErrors: true}}, n.flushOpts)
	})

	t.Run("keeps the subsystem while another namespace is published", func(t *testing.T) {
		n := &detachNVMe{}
		d := newDriver(withNVMe(n), withLUKS(&detachLUKS{}), withFilesystem(detachFS{}))
		d.Store(ctx, "pvc-1", trackingInfo("nqn.sub", "ns-1", "1.1.1.1"))
		d.Store(ctx, "pvc-2", trackingInfo("nqn.sub", "ns-2", "1.1.1.1"))

		require.NoError(t, d.Detach(ctx, "pvc-1", detachState(), &models.VolumeDetachSpec{}))

		assert.Equal(t, 1, d.sessionStore.GetNamespaceCountForSession("nqn.sub"))
		assert.Empty(t, n.disconnects)
	})

	t.Run("a failed block stack detach keeps the namespace published", func(t *testing.T) {
		n := &detachNVMe{flushErr: &nvme.FlushError{}}
		d := newDriver(withNVMe(n), withLUKS(&detachLUKS{}), withFilesystem(detachFS{}))
		d.Store(ctx, "pvc-1", trackingInfo("nqn.sub", "ns-1", "1.1.1.1"))

		assert.Error(t, d.Detach(ctx, "pvc-1", detachState(), &models.VolumeDetachSpec{}))

		assert.Equal(t, 1, d.sessionStore.GetNamespaceCountForSession("nqn.sub"))
		assert.Empty(t, n.disconnects)
	})
}

func TestDetach_ResolvesLegacyState(t *testing.T) {
	legacyState := func() *models.VolumeAttachState {
		state := detachState()
		state.BlockAttachInfo.Devices = nil
		return state
	}

	t.Run("closes the mapper of a namespace that is gone", func(t *testing.T) {
		n := &detachNVMe{deviceErr: tridenterrors.NotFoundError("namespace gone")}
		l := &detachLUKS{mapper: luks.NewDeviceForTest("dm-0", "luks-trident_pvc_1", "CRYPT-LUKS2-x")}
		d := newDriver(withNVMe(n), withLUKS(l), withFilesystem(detachFS{}))
		state := legacyState()

		err := d.Detach(context.Background(), "pvc-1", state, &models.VolumeDetachSpec{InternalID: "trident_pvc_1"})

		require.NoError(t, err)
		assert.Equal(t, []string{"CRYPT-LUKS2-x", "CRYPT-LUKS2-x"}, l.closes)
		assert.Equal(t, models.BlockDeviceStack{
			{ID: "CRYPT-LUKS2-x", Type: models.BlockDeviceCrypt, Name: "luks-trident_pvc_1", Base: "ns-1"},
		}, state.BlockAttachInfo.Devices)
		assert.Empty(t, n.flushOpts)
	})

	t.Run("closes an unrecorded mapper of a namespace that is gone", func(t *testing.T) {
		n := &detachNVMe{deviceErr: tridenterrors.NotFoundError("namespace gone")}
		l := &detachLUKS{mapper: luks.NewDeviceForTest("dm-0", "luks-trident_pvc_1", "CRYPT-LUKS2-x")}
		d := newDriver(withNVMe(n), withLUKS(l), withFilesystem(detachFS{}))
		state := detachState()
		state.BlockAttachInfo.Devices = models.BlockDeviceStack{{ID: "ns-1", Type: models.BlockDeviceDisk}}

		err := d.Detach(context.Background(), "pvc-1", state, &models.VolumeDetachSpec{InternalID: "trident_pvc_1"})

		require.NoError(t, err)
		assert.Equal(t, []string{"CRYPT-LUKS2-x", "CRYPT-LUKS2-x"}, l.closes)
	})

	t.Run("closes an unrecorded mapper on a live namespace", func(t *testing.T) {
		l := &detachLUKS{}
		b := &discoverBlock{stack: []*adapterblock.Device{
			adapterblock.NewDeviceForTest("nvme0n1"),
			adapterblock.NewCryptDeviceForTest("dm-0", "luks-trident_pvc_1", "CRYPT-LUKS2-x"),
		}}
		d := newDriver(withNVMe(&liveNVMe{}), withLUKS(l), withBlock(b), withFilesystem(detachFS{}))
		state := detachState()
		state.BlockAttachInfo.Devices = state.BlockAttachInfo.Devices[:1]

		err := d.Detach(context.Background(), "pvc-1", state, &models.VolumeDetachSpec{InternalID: "trident_pvc_1"})

		require.NoError(t, err)
		assert.Equal(t, []string{"CRYPT-LUKS2-x", "CRYPT-LUKS2-x"}, l.closes)
	})

	t.Run("no mapper is looked up without an internal ID", func(t *testing.T) {
		n := &detachNVMe{deviceErr: tridenterrors.NotFoundError("namespace gone")}
		l := &detachLUKS{mapper: luks.NewDeviceForTest("dm-0", "luks-trident_pvc_1", "CRYPT-LUKS2-x")}
		d := newDriver(withNVMe(n), withLUKS(l), withFilesystem(detachFS{}))

		require.NoError(t, d.Detach(context.Background(), "pvc-1", legacyState(), &models.VolumeDetachSpec{}))

		assert.Equal(t, []string{""}, l.closes)
	})

	t.Run("a host read failure fails the detach", func(t *testing.T) {
		readErr := errors.New("sysfs unreadable")
		n := &detachNVMe{deviceErr: readErr}
		d := newDriver(withNVMe(n), withLUKS(&detachLUKS{}), withFilesystem(detachFS{}))

		err := d.Detach(context.Background(), "pvc-1", legacyState(), &models.VolumeDetachSpec{})

		assert.ErrorIs(t, err, readErr)
		assert.Empty(t, n.disconnects)
	})
}

func TestDetach_RechecksSubsystemAfterRemovingOpenMapper(t *testing.T) {
	ctx := context.Background()

	t.Run("a mapper still open at phase 4 is closed and the subsystem checked again", func(t *testing.T) {
		n := &detachNVMe{}
		l := &detachLUKS{
			mapper: luks.NewDeviceForTest("dm-0", "luks-trident_pvc_1", "CRYPT-LUKS2-x"),
		}
		d := newDriver(withNVMe(n), withLUKS(l), withFilesystem(detachFS{}))

		require.NoError(t, d.Detach(ctx, "pvc-1", detachState(), &models.VolumeDetachSpec{}))

		assert.Equal(t, []string{"CRYPT-LUKS2-x", "CRYPT-LUKS2-x"}, l.closes)
		assert.Len(t, n.disconnects, 2, "once before and once after the mapper is removed")
	})

	t.Run("no open mapper at phase 4 means no second check", func(t *testing.T) {
		n := &detachNVMe{}
		d := newDriver(withNVMe(n), withLUKS(&detachLUKS{}), withFilesystem(detachFS{}))

		require.NoError(t, d.Detach(ctx, "pvc-1", detachState(), &models.VolumeDetachSpec{}))

		assert.Len(t, n.disconnects, 1)
	})

	t.Run("a mapper that cannot be closed at phase 4 means no second check", func(t *testing.T) {
		n := &detachNVMe{}
		l := &detachLUKS{
			mapper:        luks.NewDeviceForTest("dm-0", "luks-trident_pvc_1", "CRYPT-LUKS2-x"),
			finalCloseErr: context.DeadlineExceeded,
		}
		d := newDriver(withNVMe(n), withLUKS(l), withFilesystem(detachFS{}))

		require.NoError(t, d.Detach(ctx, "pvc-1", detachState(), &models.VolumeDetachSpec{}))

		assert.Len(t, n.disconnects, 1)
	})
}

func TestDetach_ForceStillWaitsForLUKSClose(t *testing.T) {
	n, l := &detachNVMe{}, &detachLUKS{}
	d := newDriver(withNVMe(n), withLUKS(l), withFilesystem(detachFS{}))

	require.NoError(t, d.Detach(context.Background(), "pvc-1", detachState(), &models.VolumeDetachSpec{Force: true}))
	assert.Equal(t, "CRYPT-LUKS2-x", l.closes[0])
	assert.Equal(t, []nvme.FlushOptions{{Force: true}}, n.flushOpts)
}

func TestDetach_FlushFailure(t *testing.T) {
	ctx := context.Background()
	flushErr := nvme.NewFlushError("io error", nil)
	n := &detachNVMe{flushErr: flushErr}
	d := newDriver(withNVMe(n), withLUKS(&detachLUKS{}), withFilesystem(detachFS{}))

	err := d.Detach(ctx, "pvc-1", detachState(), &models.VolumeDetachSpec{})
	assert.ErrorIs(t, err, flushErr)
	assert.Empty(t, n.disconnects)
}

func TestDetach_FlushFailureWindow(t *testing.T) {
	ctx := context.Background()
	flushErr := nvme.NewFlushError("io error", nil)
	newRig := func(err error) (*detachNVMe, *Driver) {
		n := &detachNVMe{flushErr: err}
		return n, newDriver(withNVMe(n), withLUKS(&detachLUKS{}), withFilesystem(detachFS{}))
	}

	t.Run("first failure starts the window and later failures keep it", func(t *testing.T) {
		_, d := newRig(flushErr)
		require.ErrorIs(t, d.Detach(ctx, "pvc-1", detachState(), &models.VolumeDetachSpec{}), flushErr)
		first, ok := d.flushFailedAt["ns-1"]
		require.True(t, ok)
		require.ErrorIs(t, d.Detach(ctx, "pvc-1", detachState(), &models.VolumeDetachSpec{}), flushErr)
		assert.Equal(t, first, d.flushFailedAt["ns-1"])
	})

	t.Run("expired window continues and clears the window", func(t *testing.T) {
		n, d := newRig(flushErr)
		d.flushFailedAt["ns-1"] = time.Now().Add(-flushMaxWait - time.Second)

		require.NoError(t, d.Detach(ctx, "pvc-1", detachState(), &models.VolumeDetachSpec{}))
		assert.NotEmpty(t, n.disconnects)
		assert.NotContains(t, d.flushFailedAt, "ns-1")
	})

	t.Run("a successful flush clears the window", func(t *testing.T) {
		_, d := newRig(nil)
		d.flushFailedAt["ns-1"] = time.Now()

		require.NoError(t, d.Detach(ctx, "pvc-1", detachState(), &models.VolumeDetachSpec{}))
		assert.NotContains(t, d.flushFailedAt, "ns-1")
	})

	t.Run("errors other than a flush error do not start the window", func(t *testing.T) {
		for _, err := range []error{errors.New("injected"), context.DeadlineExceeded} {
			_, d := newRig(err)
			require.ErrorIs(t, d.Detach(ctx, "pvc-1", detachState(), &models.VolumeDetachSpec{}), err)
			assert.NotContains(t, d.flushFailedAt, "ns-1")
		}
	})
}

func TestDetach_LUKSCloseFailureWindow(t *testing.T) {
	ctx := context.Background()
	closeErr := errors.New("busy")

	t.Run("first failure starts the window and later failures keep it", func(t *testing.T) {
		d := newDriver(withNVMe(&detachNVMe{}), withLUKS(&detachLUKS{stackCloseErr: closeErr}), withFilesystem(detachFS{}))
		require.ErrorIs(t, d.Detach(ctx, "pvc-1", detachState(), &models.VolumeDetachSpec{}), closeErr)
		first, ok := d.luksCloseFailedAt["pvc-1"]
		require.True(t, ok)
		require.ErrorIs(t, d.Detach(ctx, "pvc-1", detachState(), &models.VolumeDetachSpec{}), closeErr)
		assert.Equal(t, first, d.luksCloseFailedAt["pvc-1"])
	})

	t.Run("expired window continues and the final close clears it", func(t *testing.T) {
		n := &detachNVMe{}
		d := newDriver(withNVMe(n), withLUKS(&detachLUKS{stackCloseErr: closeErr}), withFilesystem(detachFS{}))
		d.luksCloseFailedAt["pvc-1"] = time.Now().Add(-luksCloseMaxWait - time.Second)

		require.NoError(t, d.Detach(ctx, "pvc-1", detachState(), &models.VolumeDetachSpec{}))
		assert.NotEmpty(t, n.flushOpts)
		assert.NotContains(t, d.luksCloseFailedAt, "pvc-1")
	})

	t.Run("a failed final close still clears the window", func(t *testing.T) {
		l := &detachLUKS{closeErr: closeErr}
		d := newDriver(withNVMe(&detachNVMe{}), withLUKS(l), withFilesystem(detachFS{}))
		d.luksCloseFailedAt["pvc-1"] = time.Now().Add(-luksCloseMaxWait - time.Second)

		require.NoError(t, d.Detach(ctx, "pvc-1", detachState(), &models.VolumeDetachSpec{}))
		assert.NotContains(t, d.luksCloseFailedAt, "pvc-1")
	})

	t.Run("a lease error on the final close keeps the window", func(t *testing.T) {
		l := &detachLUKS{stackCloseErr: closeErr, finalCloseErr: distlock.ErrLockDeleteFailed}
		d := newDriver(withNVMe(&detachNVMe{}), withLUKS(l), withFilesystem(detachFS{}))
		d.luksCloseFailedAt["pvc-1"] = time.Now().Add(-luksCloseMaxWait - time.Second)

		require.ErrorIs(t, d.Detach(ctx, "pvc-1", detachState(), &models.VolumeDetachSpec{}), distlock.ErrLockDeleteFailed)
		assert.Contains(t, d.luksCloseFailedAt, "pvc-1")
	})

	t.Run("context and lease errors do not start the window", func(t *testing.T) {
		for _, err := range []error{
			context.DeadlineExceeded, context.Canceled, distlock.ErrLockAcquireConflict, distlock.ErrLockDeleteFailed,
		} {
			d := newDriver(withNVMe(&detachNVMe{}), withLUKS(&detachLUKS{stackCloseErr: err}), withFilesystem(detachFS{}))
			require.ErrorIs(t, d.Detach(ctx, "pvc-1", detachState(), &models.VolumeDetachSpec{}), err)
			assert.NotContains(t, d.luksCloseFailedAt, "pvc-1")
		}
	})
}

func TestDetach_LUKSCloseFailure(t *testing.T) {
	ctx := context.Background()
	closeErr := errors.New("busy")
	n := &detachNVMe{}
	d := newDriver(withNVMe(n), withLUKS(&detachLUKS{stackCloseErr: closeErr}), withFilesystem(detachFS{}))

	err := d.Detach(ctx, "pvc-1", detachState(), &models.VolumeDetachSpec{})
	assert.Same(t, closeErr, err)
	assert.Empty(t, n.flushOpts)
}

type expandMountFS struct {
	detachFS
	removed []string
	err     error
}

func (f *expandMountFS) RemoveExpandMount(_ context.Context, stagingPath string) error {
	f.removed = append(f.removed, stagingPath)
	return f.err
}

func TestDetach_RemovesExpandMount(t *testing.T) {
	ctx := context.Background()
	state := detachState()
	state.GlobalMount = "/staging/pvc-1"

	t.Run("removed before the LUKS close", func(t *testing.T) {
		fs, l := &expandMountFS{}, &detachLUKS{}
		d := newDriver(withNVMe(&detachNVMe{}), withLUKS(l), withFilesystem(fs))

		require.NoError(t, d.Detach(ctx, "pvc-1", state, &models.VolumeDetachSpec{}))
		assert.Equal(t, []string{"/staging/pvc-1"}, fs.removed)
	})

	t.Run("a failed removal fails the detach", func(t *testing.T) {
		fs, l := &expandMountFS{err: errors.New("busy")}, &detachLUKS{}
		d := newDriver(withNVMe(&detachNVMe{}), withLUKS(l), withFilesystem(fs))

		err := d.Detach(ctx, "pvc-1", state, &models.VolumeDetachSpec{})
		assert.EqualError(t, err, "failed to remove temporary directory in staging target path /staging/pvc-1; busy")
		assert.Empty(t, l.closes)
	})
}

func TestRemoveMapper(t *testing.T) {
	t.Run("closes the crypt layer", func(t *testing.T) {
		l := &detachLUKS{}
		d := newDriver(withLUKS(l))

		closed, err := d.removeMapper(context.Background(), "pvc-1", "trident_pvc_1", detachState())

		require.NoError(t, err)
		assert.False(t, closed)
		assert.Equal(t, []string{"CRYPT-LUKS2-x"}, l.closes)
	})

	t.Run("no crypt layer", func(t *testing.T) {
		l := &detachLUKS{}
		d := newDriver(withLUKS(l))
		state := detachState()
		state.BlockAttachInfo.Devices = state.BlockAttachInfo.Devices[:1]

		d.removeMapper(context.Background(), "pvc-1", "trident_pvc_1", state)

		assert.Empty(t, l.closes)
	})

	t.Run("a lease that could not be deleted fails the detach", func(t *testing.T) {
		d := newDriver(withLUKS(&detachLUKS{closeErr: errLeaseDeleteFailed}))

		closed, err := d.removeMapper(context.Background(), "pvc-1", "trident_pvc_1", detachState())

		assert.False(t, closed)
		assert.ErrorIs(t, err, distlock.ErrLockDeleteFailed)
	})

	t.Run("a lease held by another host is logged", func(t *testing.T) {
		d := newDriver(withLUKS(&detachLUKS{closeErr: errLeaseConflict}))

		closed, err := d.removeMapper(context.Background(), "pvc-1", "trident_pvc_1", detachState())

		assert.False(t, closed)
		assert.NoError(t, err)
	})

	t.Run("a critical-section failure is returned", func(t *testing.T) {
		csErr := fmt.Errorf("%w: %w", distlock.ErrCriticalSectionFailed, errors.New("cryptsetup failed"))
		d := newDriver(withLUKS(&detachLUKS{closeErr: csErr}))

		closed, err := d.removeMapper(context.Background(), "pvc-1", "trident_pvc_1", detachState())

		assert.False(t, closed)
		assert.ErrorIs(t, err, distlock.ErrCriticalSectionFailed)
	})

	t.Run("a non-lease close failure is logged, not returned", func(t *testing.T) {
		d := newDriver(withLUKS(&detachLUKS{closeErr: context.DeadlineExceeded}))

		closed, err := d.removeMapper(context.Background(), "pvc-1", "trident_pvc_1", detachState())

		assert.False(t, closed)
		assert.NoError(t, err)
	})
}

// A lease error on the first close is not a busy mapper: it fails the detach at once, before the device is
// flushed or the subsystem disconnected, and does not start the busy-mapper wait.
func TestDetach_LeaseErrorOnFirstCloseFailsDetach(t *testing.T) {
	for name, tc := range map[string]struct {
		leaseErr error
	}{
		"held by another host": {errLeaseConflict},
		"could not be deleted": {errLeaseDeleteFailed},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			n, l := &detachNVMe{}, &detachLUKS{closeErr: tc.leaseErr}
			d := newDriver(withNVMe(n), withLUKS(l), withFilesystem(detachFS{}))
			d.Store(ctx, "pvc-1", trackingInfo("nqn.sub", "ns-1", "1.1.1.1"))

			err := d.Detach(ctx, "pvc-1", detachState(), &models.VolumeDetachSpec{})

			assert.ErrorIs(t, err, tc.leaseErr)
			assert.Equal(t, []string{"CRYPT-LUKS2-x"}, l.closes)
			assert.Empty(t, n.flushOpts)
			assert.Empty(t, n.disconnects)
		})
	}
}

// Both LUKS closes in a detach carry the volume's access mode, so the LUKS service locks only shared volumes.
func TestDetach_PassesAccessModeToLUKSClose(t *testing.T) {
	ctx := context.Background()
	n, l := &detachNVMe{}, &detachLUKS{}
	d := newDriver(withNVMe(n), withLUKS(l), withFilesystem(detachFS{}))
	d.Store(ctx, "pvc-1", trackingInfo("nqn.sub", "ns-1", "1.1.1.1"))
	state := detachState()
	state.ProvisionerAccessMode = config.ReadWriteMany

	require.NoError(t, d.Detach(ctx, "pvc-1", state, &models.VolumeDetachSpec{InternalID: "trident_pvc_1"}))

	require.Len(t, l.vols, 2)
	assert.Equal(t, luks.VolumeInfo{Name: "pvc-1", UUID: "trident_pvc_1", Access: config.ReadWriteMany}, l.vols[0])
	assert.Equal(t, luks.VolumeInfo{Name: "pvc-1", UUID: "trident_pvc_1", Access: config.ReadWriteMany}, l.vols[1])
}

func TestDetach_EmptyCryptUUIDStillFailsSoftClose(t *testing.T) {
	ctx := context.Background()
	closeErr := errors.New("busy")
	noCrypt := func() *models.VolumeAttachState {
		state := detachState()
		state.BlockAttachInfo.Devices = state.BlockAttachInfo.Devices[:1]
		return state
	}

	t.Run("IsLUKS without crypt UUID fails soft close", func(t *testing.T) {
		n := &detachNVMe{deviceErr: tridenterrors.NotFoundError("gone")}
		d := newDriver(withNVMe(n), withLUKS(&detachLUKS{closeErr: closeErr}), withFilesystem(detachFS{}))
		d.Store(ctx, "pvc-1", trackingInfo("nqn.sub", "ns-1", "1.1.1.1"))

		err := d.Detach(ctx, "pvc-1", noCrypt(), &models.VolumeDetachSpec{})
		assert.Same(t, closeErr, err)
		assert.Empty(t, n.flushOpts)
	})

	t.Run("crypt layer with empty ID fails soft close", func(t *testing.T) {
		state := detachState()
		state.BlockAttachInfo.Devices = models.BlockDeviceStack{
			{ID: "ns-1", Type: models.BlockDeviceDisk},
			{ID: "", Type: models.BlockDeviceCrypt, Base: "ns-1"},
		}
		n := &detachNVMe{deviceErr: tridenterrors.NotFoundError("gone")}
		d := newDriver(withNVMe(n), withLUKS(&detachLUKS{closeErr: closeErr}), withFilesystem(detachFS{}))

		err := d.Detach(ctx, "pvc-1", state, &models.VolumeDetachSpec{})
		assert.Same(t, closeErr, err)
		assert.Empty(t, n.flushOpts)
	})
}

func TestDetach_ClosesMapperTwice(t *testing.T) {
	ctx := context.Background()

	t.Run("successful close is followed by a phase-4 close", func(t *testing.T) {
		l := &detachLUKS{}
		d := newDriver(withNVMe(&detachNVMe{}), withLUKS(l), withFilesystem(detachFS{}))
		state := detachState()
		state.ProvisionerAccessMode = config.ReadWriteMany

		require.NoError(t, d.Detach(ctx, "pvc-1", state, &models.VolumeDetachSpec{}))

		assert.Equal(t, []string{"CRYPT-LUKS2-x", "CRYPT-LUKS2-x"}, l.closes)
	})

	t.Run("a close failure fails the detach before the phase-4 close", func(t *testing.T) {
		l := &detachLUKS{closeErr: errors.New("busy")}
		d := newDriver(withNVMe(&detachNVMe{}), withLUKS(l), withFilesystem(detachFS{}))

		require.Error(t, d.Detach(ctx, "pvc-1", detachState(), &models.VolumeDetachSpec{}))

		assert.Equal(t, []string{"CRYPT-LUKS2-x"}, l.closes)
	})

	t.Run("phase-4 close whose lease cannot be deleted fails the detach", func(t *testing.T) {
		l := &detachLUKS{finalCloseErr: errLeaseDeleteFailed}
		d := newDriver(withNVMe(&detachNVMe{}), withLUKS(l), withFilesystem(detachFS{}))

		err := d.Detach(ctx, "pvc-1", detachState(), &models.VolumeDetachSpec{})

		assert.ErrorIs(t, err, distlock.ErrLockDeleteFailed)
		assert.Equal(t, []string{"CRYPT-LUKS2-x", "CRYPT-LUKS2-x"}, l.closes)
	})

	t.Run("phase-4 close whose critical section fails fails detach", func(t *testing.T) {
		csErr := fmt.Errorf("%w: %w", distlock.ErrCriticalSectionFailed, errors.New("cryptsetup failed"))
		l := &detachLUKS{finalCloseErr: csErr}
		d := newDriver(withNVMe(&detachNVMe{}), withLUKS(l), withFilesystem(detachFS{}))

		err := d.Detach(ctx, "pvc-1", detachState(), &models.VolumeDetachSpec{})

		assert.ErrorIs(t, err, distlock.ErrCriticalSectionFailed)
		assert.Equal(t, []string{"CRYPT-LUKS2-x", "CRYPT-LUKS2-x"}, l.closes)
	})
}
