// Copyright 2026 NetApp, Inc. All Rights Reserved.

package fcp

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netapp/trident/config"
	"github.com/netapp/trident/pkg/host/service/block"
	"github.com/netapp/trident/pkg/host/service/luks"
	"github.com/netapp/trident/pkg/host/service/mpath"
	"github.com/netapp/trident/pkg/host/service/scsi"
	blockshared "github.com/netapp/trident/pkg/host/storage/block"
	"github.com/netapp/trident/pkg/locks/distlock"
	tridenterrors "github.com/netapp/trident/utils/errors"
	"github.com/netapp/trident/utils/models"
)

// staleLUKS stubs the DeviceByInternalID and EnsureClose methods on luks.Service
// so TestCloseStaleMapper can inject any combination of outcomes.
type staleLUKS struct {
	luks.Service
	mapper   *luks.Device
	err      error
	closed   string
	closeVol luks.VolumeInfo
	closeErr error
}

func (l *staleLUKS) DeviceByInternalID(_ context.Context, _ string) (*luks.Device, error) {
	return l.mapper, l.err
}

func (l *staleLUKS) EnsureClose(_ context.Context, volInfo luks.VolumeInfo, dmUUID string) error {
	l.closed, l.closeVol = dmUUID, volInfo
	return l.closeErr
}

// staleBlock stubs IsMapperStale on block.Service.
type staleBlock struct {
	block.Service
	stale        bool
	err          error
	uuid, device string
}

func (b *staleBlock) IsMapperStale(_ context.Context, dmUUID, baseDeviceName string) (bool, error) {
	b.uuid, b.device = dmUUID, baseDeviceName
	return b.stale, b.err
}

func TestCloseStaleMapper(t *testing.T) {
	ctx := context.Background()
	// mapper represents a LUKS device sitting on a multipath device.
	mapper := luks.NewDeviceForTest("dm-0", "luks-trident_pvc_1", "CRYPT-LUKS2-x")
	volInfo := luks.MakeVolumeInfo("pvc-1", "trident_pvc_1", config.ReadWriteMany)

	tests := map[string]struct {
		luks      *staleLUKS
		block     *staleBlock
		wantClose bool
		wantErr   string
	}{
		"no mapper open": {
			luks: &staleLUKS{err: tridenterrors.NotFoundError("gone")}, block: &staleBlock{},
		},
		"mapper on the mpath device": {
			luks: &staleLUKS{mapper: mapper}, block: &staleBlock{},
		},
		"stale mapper closed": {
			luks: &staleLUKS{mapper: mapper}, block: &staleBlock{stale: true}, wantClose: true,
		},
		"unreadable stack is closed": {
			luks:      &staleLUKS{mapper: mapper},
			block:     &staleBlock{err: errors.New("sysfs unreadable")},
			wantClose: true,
		},
		"lookup failure": {
			luks:    &staleLUKS{err: errors.New("sysfs unreadable")},
			block:   &staleBlock{},
			wantErr: "failed to look up LUKS mapper: sysfs unreadable",
		},
		"close failure": {
			luks:      &staleLUKS{mapper: mapper, closeErr: errors.New("busy")},
			block:     &staleBlock{stale: true},
			wantClose: true,
			wantErr:   "could not remove LUKS mapping 'luks-trident_pvc_1' for device 'dm-7'; busy",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			d := newDriver(WithLUKS(tc.luks), WithBlock(tc.block))

			err := d.closeStaleMapper(ctx, volInfo, "dm-7")

			if tc.wantErr != "" {
				assert.EqualError(t, err, tc.wantErr)
			} else {
				assert.NoError(t, err)
			}
			if tc.luks.mapper != nil {
				assert.Equal(t, "CRYPT-LUKS2-x", tc.block.uuid)
				assert.Equal(t, "dm-7", tc.block.device)
			}
			if tc.wantClose {
				assert.Equal(t, "CRYPT-LUKS2-x", tc.luks.closed)
				assert.Equal(t, volInfo, tc.luks.closeVol)
			} else {
				assert.Empty(t, tc.luks.closed)
			}
		})
	}
}

// passphraseLUKS stubs the passphrase-related methods on luks.Service.
type passphraseLUKS struct {
	luks.Service
	called     bool
	devicePath string
	volInfo    luks.VolumeInfo
	secInfo    luks.SecretInfo
	err        error
}

func (l *passphraseLUKS) EnsurePassphrase(
	_ context.Context, rawPath string, volInfo luks.VolumeInfo, secInfo luks.SecretInfo,
) error {
	l.called, l.devicePath, l.volInfo, l.secInfo = true, rawPath, volInfo, secInfo
	return l.err
}

func TestEnsureAttachedPassphrase(t *testing.T) {
	spec := &models.VolumeAttachSpec{InternalID: "trident_pvc_1"}
	spec.Encryption = models.EncryptionLUKS
	spec.ProvisionerAccessMode = config.ReadWriteMany
	spec.Secrets = map[string]string{luks.SecretKeyPassphraseName: "name", luks.SecretKeyPassphrase: "pass"}

	t.Run("records against the volume", func(t *testing.T) {
		l := &passphraseLUKS{}
		d := newDriver(WithLUKS(l))

		require.NoError(t, d.ensureAttachedPassphrase(context.Background(), "pvc-1", spec, "/dev/dm-5"))
		assert.Equal(t, luks.MakeVolumeInfo("pvc-1", "trident_pvc_1", config.ReadWriteMany), l.volInfo)
		assert.Equal(t, "/dev/dm-5", l.devicePath)
		assert.Equal(t, luks.Secret{Name: "name", Passphrase: "pass"}, l.secInfo.Current)
	})

	t.Run("failure is a passphrase error", func(t *testing.T) {
		rotateErr := errors.New("no working passphrase provided")
		d := newDriver(WithLUKS(&passphraseLUKS{err: rotateErr}))

		err := d.ensureAttachedPassphrase(context.Background(), "pvc-1", spec, "/dev/dm-5")

		assert.True(t, blockshared.IsLUKSPassphraseError(err))
		assert.ErrorIs(t, err, rotateErr)
		assert.EqualError(t, err, "could not set LUKS volume passphrase; no working passphrase provided")
	})

	t.Run("a lease held by another host is a retriable passphrase error", func(t *testing.T) {
		leaseErr := fmt.Errorf("%w: held by node-b", distlock.ErrLockAcquireConflict)
		d := newDriver(WithLUKS(&passphraseLUKS{err: leaseErr}))

		err := d.ensureAttachedPassphrase(context.Background(), "pvc-1", spec, "/dev/dm-5")

		assert.True(t, blockshared.IsLUKSPassphraseError(err))
		assert.ErrorIs(t, err, distlock.ErrLockAcquireConflict)
		assert.EqualError(t, err, "could not set LUKS volume passphrase; lock held by another host: held by node-b")
	})

	t.Run("not encrypted skips passphrase", func(t *testing.T) {
		l := &passphraseLUKS{}
		d := newDriver(WithLUKS(l))

		require.NoError(t, d.ensureAttachedPassphrase(context.Background(), "pvc-1", &models.VolumeAttachSpec{}, ""))
		assert.False(t, l.called)
	})
}

var errBoom = errors.New("boom")

func luksAttachSpec() *models.VolumeAttachSpec {
	spec := fcpAttachSpec()
	spec.Encryption = models.EncryptionLUKS
	spec.ProvisionerAccessMode = config.ReadWriteMany
	spec.Secrets = map[string]string{luks.SecretKeyPassphraseName: "name", luks.SecretKeyPassphrase: "pass"}
	return spec
}

func TestAttach_InvalidInputs(t *testing.T) {
	tests := map[string]struct {
		volumeID string
		spec     *models.VolumeAttachSpec
		wantErr  string
	}{
		"empty volume ID": {"", fcpAttachSpec(), "cannot attach FCP volume with no volume ID"},
		"nil spec":        {testVolumeID, nil, "cannot attach FCP volume pvc-1 with no specification"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			r := newRig()

			state, err := r.d.Attach(context.Background(), tt.volumeID, tt.spec)

			assert.EqualError(t, err, tt.wantErr)
			assert.Nil(t, state)
			assert.Empty(t, r.calls())
		})
	}
}

func TestAttach_StaleMpathSizeExpands(t *testing.T) {
	r := newRig()
	r.scsi.devices = []*scsi.Device{scsi.NewSizedDeviceForTest("sdb", testWWID, 7, 200)}
	r.mpath.ensureDev = mpath.NewDeviceForTest("dm-3", testMapperName, testMpathUUID, 100)

	_, err := r.d.Attach(context.Background(), testVolumeID, fcpAttachSpec())

	require.NoError(t, err)
	assert.Contains(t, r.calls(), "mpath.expand "+testMpathUUID+" 200")
}

func TestAttach_StaleMpathSizeExpandFailureContinues(t *testing.T) {
	r := newRig()
	r.scsi.devices = []*scsi.Device{scsi.NewSizedDeviceForTest("sdb", testWWID, 7, 200)}
	r.mpath.ensureDev = mpath.NewDeviceForTest("dm-3", testMapperName, testMpathUUID, 100)
	r.mpath.expandErr = errBoom

	_, err := r.d.Attach(context.Background(), testVolumeID, fcpAttachSpec())

	require.NoError(t, err)
	assert.Contains(t, r.calls(), "mpath.expand "+testMpathUUID+" 200")
}

func TestAttach_Filesystem(t *testing.T) {
	r := newRig()

	state, err := r.d.Attach(context.Background(), testVolumeID, fcpAttachSpec())

	require.NoError(t, err)
	assert.Equal(t, []string{
		"mpath.prechecks",
		"fcp.zoning " + testWWNN,
		"fcp.paths " + testWWNN,
		"scsi.ensure",
		"mpath.ensure",
		"block.resolvetype /dev/dm-3",
		"block.format /dev/dm-3",
		"fs.ismounted",
		"block.repair /dev/dm-3",
		"fs.mount /staging",
	}, r.calls())
	assert.Equal(t, models.BlockDeviceStack{
		{ID: testWWID, Type: models.BlockDeviceDisk},
		{ID: testMpathUUID, Type: models.BlockDeviceMpath, Name: testMapperName, Base: testWWID},
	}, state.Devices)
	assert.Equal(t, "/dev/dm-3", state.DevicePath)
	assert.Equal(t, "ext4", state.Filesystem)
	assert.Equal(t, "/staging", state.GlobalMount)
	assert.EqualValues(t, 7, state.FCPLunNumber)
	assert.Equal(t, 7, r.scsi.ensureLUN)
	assert.Equal(t, testSerial, r.scsi.ensureSerial)
	assert.Equal(t, []string{"sdb", testSerial}, r.mpath.ensureArgs)
	assert.Equal(t, block.ProbeFull, r.block.formatProbe)
	assert.False(t, r.block.resolveSkip)
	assert.Equal(t, "/dev/dm-3", r.fs.mountSource.Path)
	assert.Equal(t, "ext4", r.fs.mountFS)
}

func TestAttach_AlreadyMountedSkipsRepair(t *testing.T) {
	r := newRig()
	r.fs.mounted = true

	_, err := r.d.Attach(context.Background(), testVolumeID, fcpAttachSpec())

	require.NoError(t, err)
	assert.Equal(t, "/dev/dm-3", r.fs.isMountedSrc.Path)
	assert.Zero(t, r.block.repairs)
	assert.Contains(t, r.calls(), "fs.mount /staging")
}

func TestAttach_WithoutMountPointOnlyFormats(t *testing.T) {
	r := newRig()
	spec := fcpAttachSpec()
	spec.MountPoint = ""

	state, err := r.d.Attach(context.Background(), testVolumeID, spec)

	require.NoError(t, err)
	assert.Empty(t, state.GlobalMount)
	assert.Equal(t, "/dev/dm-3", r.block.formatPath)
	for _, c := range r.calls() {
		assert.NotContains(t, c, "fs.mount")
	}
}

func TestAttach_RawBlock(t *testing.T) {
	r := newRig()
	r.block.resolved = "raw"

	state, err := r.d.Attach(context.Background(), testVolumeID, fcpAttachSpec())

	require.NoError(t, err)
	assert.Equal(t, "raw", state.Filesystem)
	assert.Equal(t, "block.resolvetype /dev/dm-3", r.calls()[len(r.calls())-1])
}

func TestAttach_RawBlockLUKSChecksPassphrase(t *testing.T) {
	r := newRig()
	r.block.resolved = "raw"

	_, err := r.d.Attach(context.Background(), testVolumeID, luksAttachSpec())

	require.NoError(t, err)
	assert.Equal(t, "/dev/dm-3", r.luks.passRaw)
}

func TestAttach_Failures(t *testing.T) {
	tests := map[string]struct {
		spec    func() *models.VolumeAttachSpec
		setup   func(*rig)
		wantErr string
		devices int
	}{
		"mpath preflight": {
			setup:   func(r *rig) { r.mpath.preErr = errBoom },
			wantErr: "multipath preflight failed: boom",
		},
		"luks preflight": {
			spec:    luksAttachSpec,
			setup:   func(r *rig) { r.luks.preErr = errBoom },
			wantErr: "LUKS preflight failed: boom",
		},
		"luks without secrets": {
			spec: func() *models.VolumeAttachSpec {
				s := luksAttachSpec()
				s.Secrets = nil
				return s
			},
			wantErr: "LUKS secrets are required for LUKS encryption",
		},
		"zoning": {
			setup:   func(r *rig) { r.fcp.zoningErr = errBoom },
			wantErr: "FCP zoning check failed for target " + testWWNN + ": boom",
		},
		"paths": {
			setup:   func(r *rig) { r.fcp.pathsErr = errBoom },
			wantErr: "no FCP paths for target " + testWWNN + ": boom",
		},
		"scsi ensure": {
			setup:   func(r *rig) { r.scsi.ensureErr = errBoom },
			wantErr: "boom",
		},
		"no scsi devices": {
			setup:   func(r *rig) { r.scsi.devices = nil },
			wantErr: "no active FCP devices found for target " + testWWNN,
		},
		"scsi devices without identity": {
			setup: func(r *rig) {
				r.scsi.devices = []*scsi.Device{nil, scsi.NewDeviceForTest("sdc", "", 7)}
			},
			wantErr: "no active FCP device found for target " + testWWNN,
		},
		"mpath ensure": {
			setup:   func(r *rig) { r.mpath.ensureErr = errBoom },
			wantErr: "boom",
			devices: 1,
		},
		"unknown filesystem": {
			setup:   func(r *rig) { r.block.resolveErr = block.ErrUnknownFilesystem },
			wantErr: "LUN pvc-1, device /dev/dm-3 is formatted with unknown filesystem type",
			devices: 2,
		},
		"resolve type": {
			setup:   func(r *rig) { r.block.resolveErr = errBoom },
			wantErr: "boom",
			devices: 2,
		},
		"missing filesystem": {
			setup:   func(r *rig) { r.block.resolved = "" },
			wantErr: "filesystem type is required for non-raw volumes",
			devices: 2,
		},
		"format": {
			setup:   func(r *rig) { r.block.formatErr = errBoom },
			wantErr: "filesystem format failed: boom",
			devices: 2,
		},
		"is mounted": {
			setup:   func(r *rig) { r.fs.mountedErr = errBoom },
			wantErr: "boom",
			devices: 2,
		},
		"mount": {
			setup:   func(r *rig) { r.fs.mountErr = errBoom },
			wantErr: "filesystem mount failed: boom",
			devices: 2,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			r := newRig()
			spec := fcpAttachSpec()
			if tc.spec != nil {
				spec = tc.spec()
			}
			if tc.setup != nil {
				tc.setup(r)
			}

			state, err := r.d.Attach(context.Background(), testVolumeID, spec)

			assert.EqualError(t, err, tc.wantErr)
			require.NotNil(t, state)
			assert.Len(t, state.Devices, tc.devices)
		})
	}
}

func TestAttach_LUKS(t *testing.T) {
	t.Run("reopened mapper", func(t *testing.T) {
		r := newRig()

		state, err := r.d.Attach(context.Background(), testVolumeID, luksAttachSpec())

		require.NoError(t, err)
		assert.Equal(t, models.BlockDeviceStack{
			{ID: testWWID, Type: models.BlockDeviceDisk},
			{ID: testMpathUUID, Type: models.BlockDeviceMpath, Name: testMapperName, Base: testWWID},
			{ID: testCryptUUID, Type: models.BlockDeviceCrypt, Name: testLUKSName, Base: testMpathUUID},
		}, state.Devices)
		assert.Equal(t, "/dev/dm-3", state.DevicePath, "downgrade reads the mpath device path, even with LUKS")
		assert.Equal(t, "/dev/dm-3", r.luks.ensureRaw)
		assert.Equal(t, luks.MakeVolumeInfo(testVolumeID, testInternalID, config.ReadWriteMany), r.luks.ensureVol)
		assert.Equal(t, "/dev/dm-4", r.block.resolvePath)
		assert.Equal(t, "/dev/dm-4", r.block.formatPath)
		assert.Equal(t, "/dev/dm-4", r.fs.mountSource.Path)
		assert.False(t, r.block.resolveSkip)
		assert.Equal(t, block.ProbeFilesystem, r.block.formatProbe)
		assert.Equal(t, "/dev/dm-3", r.luks.passRaw)
		assert.Equal(t, luks.MakeVolumeInfo(testVolumeID, testInternalID, config.ReadWriteMany), r.luks.passVol)
		assert.Equal(t, luks.Secret{Name: "name", Passphrase: "pass"}, r.luks.passSecrets.Current)
	})

	t.Run("fresh format skips the data probe", func(t *testing.T) {
		r := newRig()
		r.luks.ensureDev = luks.NewFreshFormatDeviceForTest("dm-4", testLUKSName, testCryptUUID)

		_, err := r.d.Attach(context.Background(), testVolumeID, luksAttachSpec())

		require.NoError(t, err)
		assert.True(t, r.block.resolveSkip)
		assert.Equal(t, block.ProbeNone, r.block.formatProbe)
	})

	t.Run("stale mapper is closed before opening", func(t *testing.T) {
		r := newRig()
		r.luks.byInternal = luks.NewDeviceForTest("dm-9", testLUKSName, "CRYPT-LUKS2-old")
		r.luks.byInternalErr = nil
		r.block.stale = true

		_, err := r.d.Attach(context.Background(), testVolumeID, luksAttachSpec())

		require.NoError(t, err)
		assert.Contains(t, r.calls(), "luks.close CRYPT-LUKS2-old")
		assert.Less(t, indexOf(r.calls(), "luks.close CRYPT-LUKS2-old"), indexOf(r.calls(), "luks.ensure /dev/dm-3"))
	})

	t.Run("mapper on the current mpath device is kept", func(t *testing.T) {
		r := newRig()
		r.luks.byInternal = luks.NewDeviceForTest("dm-9", testLUKSName, "CRYPT-LUKS2-same")
		r.luks.byInternalErr = nil

		_, err := r.d.Attach(context.Background(), testVolumeID, luksAttachSpec())

		require.NoError(t, err)
		assert.Zero(t, r.luks.closeN)
	})

	failures := map[string]struct {
		setup   func(*rig)
		wantErr string
		devices int
	}{
		"stale mapper close": {
			setup: func(r *rig) {
				r.luks.byInternal = luks.NewDeviceForTest("dm-9", testLUKSName, "CRYPT-LUKS2-old")
				r.luks.byInternalErr = nil
				r.block.stale = true
				r.luks.closeErrs = []error{errBoom}
			},
			wantErr: "LUKS device setup failed: could not remove LUKS mapping 'luks-trident_pvc_1' for device 'dm-3'; boom",
			devices: 2,
		},
		"mapper lookup": {
			setup:   func(r *rig) { r.luks.byInternalErr = errBoom },
			wantErr: "LUKS device setup failed: failed to look up LUKS mapper: boom",
			devices: 2,
		},
		"ensure device": {
			setup:   func(r *rig) { r.luks.ensureErr = errBoom },
			wantErr: "LUKS device setup failed: boom",
			devices: 2,
		},
	}
	for name, tc := range failures {
		t.Run(name, func(t *testing.T) {
			r := newRig()
			tc.setup(r)

			state, err := r.d.Attach(context.Background(), testVolumeID, luksAttachSpec())

			assert.EqualError(t, err, tc.wantErr)
			assert.Len(t, state.Devices, tc.devices)
		})
	}

	t.Run("passphrase failure is a passphrase error with the stack kept", func(t *testing.T) {
		r := newRig()
		r.luks.passErr = errBoom

		state, err := r.d.Attach(context.Background(), testVolumeID, luksAttachSpec())

		assert.True(t, blockshared.IsLUKSPassphraseError(err))
		assert.ErrorIs(t, err, errBoom)
		assert.Len(t, state.Devices, 3)
		assert.Contains(t, r.calls(), "fs.mount /staging")
	})

	t.Run("passphrase lease conflict stays typed and retriable", func(t *testing.T) {
		r := newRig()
		r.luks.passErr = fmt.Errorf("%w: held by node-b", distlock.ErrLockAcquireConflict)

		state, err := r.d.Attach(context.Background(), testVolumeID, luksAttachSpec())

		assert.True(t, blockshared.IsLUKSPassphraseError(err))
		assert.ErrorIs(t, err, distlock.ErrLockAcquireConflict)
		assert.Len(t, state.Devices, 3)
	})

	t.Run("raw block passphrase failure", func(t *testing.T) {
		r := newRig()
		r.block.resolved = "raw"
		r.luks.passErr = errBoom

		_, err := r.d.Attach(context.Background(), testVolumeID, luksAttachSpec())

		assert.True(t, blockshared.IsLUKSPassphraseError(err))
	})
}

func TestAttach_StateCarriesSpec(t *testing.T) {
	r := newRig()
	spec := luksAttachSpec()
	spec.Filesystem = "xfs"
	r.block.resolved = "xfs"

	state, err := r.d.Attach(context.Background(), testVolumeID, spec)

	require.NoError(t, err)
	assert.Equal(t, testWWNN, state.FCTargetWWNN)
	assert.Equal(t, testSerial, state.FCPLunSerial)
	assert.Equal(t, models.EncryptionLUKS, state.Encryption)
	assert.Equal(t, "xfs", state.Filesystem)
	assert.Equal(t, config.ReadWriteMany, state.ProvisionerAccessMode)
}

func TestAttach_MpathDeviceIdentity(t *testing.T) {
	r := newRig()
	r.mpath.ensureDev = mpath.NewDeviceForTest("dm-8", "other", "mpath-other", 1)

	state, err := r.d.Attach(context.Background(), testVolumeID, fcpAttachSpec())

	require.NoError(t, err)
	assert.Equal(t, "/dev/dm-8", state.DevicePath)
	assert.Equal(t, models.BlockDeviceInfo{ID: "mpath-other", Type: models.BlockDeviceMpath, Name: "other", Base: testWWID}, state.Devices[1])
}

func TestAttach_NilSCSIDevicesAreSkipped(t *testing.T) {
	r := newRig()
	r.scsi.devices = []*scsi.Device{nil, scsi.NewDeviceForTest("sdb", testWWID, 7), scsi.NewDeviceForTest("sdc", testWWID, 7)}

	_, err := r.d.Attach(context.Background(), testVolumeID, fcpAttachSpec())

	require.NoError(t, err)
	assert.Equal(t, []string{"sdb", "sdc", testSerial}, r.mpath.ensureArgs)
}

func TestCloseStaleMapper_ErrorMessageUsesMapperName(t *testing.T) {
	r := newRig()
	r.luks.byInternal = luks.NewDeviceForTest("dm-9", testLUKSName, "CRYPT-LUKS2-old")
	r.luks.byInternalErr = nil
	r.block.staleErr = tridenterrors.NotFoundError("unreadable")

	err := r.d.closeStaleMapper(context.Background(), luks.MakeVolumeInfo("", testInternalID, ""), "dm-3")

	require.NoError(t, err)
	assert.Equal(t, 1, r.luks.closeN)
}

func indexOf(calls []string, want string) int {
	for i, c := range calls {
		if c == want {
			return i
		}
	}
	return -1
}
