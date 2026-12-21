// Copyright 2026 NetApp, Inc. All Rights Reserved.

package fcp

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netapp/trident/config"
	"github.com/netapp/trident/pkg/host/adapter/block"
	"github.com/netapp/trident/pkg/host/service/luks"
	"github.com/netapp/trident/pkg/host/service/scsi"
	"github.com/netapp/trident/pkg/locks/distlock"
	tridenterrors "github.com/netapp/trident/utils/errors"
	"github.com/netapp/trident/utils/models"
)

func mountSpec() *models.VolumeMountSpec {
	return &models.VolumeMountSpec{
		MountPoint:   "/pod",
		MountOptions: "ro",
		InternalID:   testInternalID,
		Secrets:      map[string]string{luks.SecretKeyPassphraseName: "name", luks.SecretKeyPassphrase: "pass"},
	}
}

func TestMount_InvalidInputs(t *testing.T) {
	tests := map[string]struct {
		volumeID string
		state    *models.VolumeAttachState
		spec     *models.VolumeMountSpec
		wantErr  string
	}{
		"empty volume ID": {"", fcpStackState(), mountSpec(), "cannot mount FCP volume with no volume ID"},
		"nil state":       {testVolumeID, nil, mountSpec(), "cannot mount FCP volume pvc-1 with no attachment state"},
		"nil spec":        {testVolumeID, fcpStackState(), nil, "cannot mount FCP volume pvc-1 with no specification"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			r := newRig()

			err := r.d.Mount(context.Background(), tt.volumeID, tt.state, tt.spec)

			assert.EqualError(t, err, tt.wantErr)
			assert.Empty(t, r.calls())
		})
	}
}

func TestMount_Filesystem(t *testing.T) {
	r := newRig()

	err := r.d.Mount(context.Background(), testVolumeID, fcpStackState(diskInfo(), mpathInfo()), mountSpec())

	require.NoError(t, err)
	assert.Equal(t, []string{
		"fcp.paths " + testWWNN,
		"scsi.bywwid " + testWWID,
		"block.top",
		"fs.mount /pod",
	}, r.calls())
	assert.Equal(t, []string{"sdb"}, r.block.topNames)
	assert.Equal(t, "/dev/dm-3", r.fs.mountSource.Path)
	assert.Equal(t, "ro", r.fs.mountOptions)
	assert.Equal(t, "ext4", r.fs.mountFS)
}

func TestMount_OnlyNamedDevicesAreResolved(t *testing.T) {
	r := newRig()
	r.scsi.byWWID = []*scsi.Device{
		scsi.NewDeviceForTest("sdb", testWWID, 7),
		scsi.NewDeviceForTest("", testWWID, 7),
		scsi.NewDeviceForTest("sdc", testWWID, 7),
	}

	require.NoError(t, r.d.Mount(context.Background(), testVolumeID, fcpStackState(diskInfo(), mpathInfo()), mountSpec()))

	assert.Equal(t, []string{"sdb", "sdc"}, r.block.topNames)
}

func TestMount_MissingPathsAreTolerated(t *testing.T) {
	r := newRig()
	r.fcp.pathsErr = errBoom

	require.NoError(t, r.d.Mount(context.Background(), testVolumeID, fcpStackState(diskInfo(), mpathInfo()), mountSpec()))

	assert.Contains(t, r.calls(), "fs.mount /pod")
}

func TestMount_Failures(t *testing.T) {
	tests := map[string]struct {
		state   func() *models.VolumeAttachState
		spec    func() *models.VolumeMountSpec
		setup   func(*rig)
		wantErr string
	}{
		"no target path": {
			spec: func() *models.VolumeMountSpec {
				s := mountSpec()
				s.MountPoint = ""
				return s
			},
			wantErr: "target path is required for mounting FCP volume",
		},
		"stack resolution": {
			state:   func() *models.VolumeAttachState { return fcpStackState() },
			setup:   func(r *rig) { r.scsi.bySerialErr = errBoom },
			wantErr: "failed to reconcile device stack: boom",
		},
		"no scsi layer": {
			state:   func() *models.VolumeAttachState { return fcpStackState(mpathInfo()) },
			wantErr: "no SCSI disk in device stack",
		},
		"device discovery": {
			setup:   func(r *rig) { r.scsi.byWWIDErr = errBoom },
			wantErr: "failed to discover devices for WWID " + testWWID + ": boom",
		},
		"top device": {
			setup:   func(r *rig) { r.block.topErr = errBoom },
			wantErr: "failed to resolve top device for WWID " + testWWID + ": boom",
		},
		"mount": {
			setup:   func(r *rig) { r.fs.mountErr = errBoom },
			wantErr: "boom",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			r := newRig()
			state, spec := fcpStackState(diskInfo(), mpathInfo()), mountSpec()
			if tc.state != nil {
				state = tc.state()
			}
			if tc.spec != nil {
				spec = tc.spec()
			}
			if tc.setup != nil {
				tc.setup(r)
			}

			err := r.d.Mount(context.Background(), testVolumeID, state, spec)

			assert.EqualError(t, err, tc.wantErr)
		})
	}
}

func TestMount_LUKS(t *testing.T) {
	newLUKSRig := func() *rig {
		r := newRig()
		r.block.top = block.NewDeviceForTest("dm-4")
		return r
	}

	t.Run("mounts the mapper after verifying the passphrase on the multipath device", func(t *testing.T) {
		r := newLUKSRig()

		require.NoError(t, r.d.Mount(context.Background(), testVolumeID, luksStackState(), mountSpec()))

		assert.Equal(t, "/dev/dm-3", r.luks.passRaw)
		assert.Equal(t, luks.MakeVolumeInfo(testVolumeID, testInternalID, config.ReadWriteMany), r.luks.passVol)
		assert.Equal(t, luks.Secret{Name: "name", Passphrase: "pass"}, r.luks.passSecrets.Current)
		assert.Contains(t, r.calls(), "mpath.bydevuuid "+testMpathUUID)
		assert.Equal(t, "/dev/dm-4", r.fs.mountSource.Path)
	})

	t.Run("refuses to mount when the mapper is not open", func(t *testing.T) {
		r := newLUKSRig()
		r.luks.byUUID = nil
		r.luks.byUUIDErr = tridenterrors.NotFoundError("gone")

		err := r.d.Mount(context.Background(), testVolumeID, luksStackState(), mountSpec())

		assert.ErrorContains(t, err, "is not open; refusing to mount")
		assert.NotContains(t, r.calls(), "fs.mount /pod")
	})

	t.Run("a mapper lookup failure refuses to mount", func(t *testing.T) {
		r := newLUKSRig()
		r.luks.byUUID = nil
		r.luks.byUUIDErr = errBoom

		err := r.d.Mount(context.Background(), testVolumeID, luksStackState(), mountSpec())

		assert.ErrorIs(t, err, errBoom)
		assert.NotContains(t, r.calls(), "fs.mount /pod")
	})

	t.Run("a LUKS volume with no crypt layer in the stack refuses to mount", func(t *testing.T) {
		r := newLUKSRig()
		r.scsi.bySerial = r.scsi.devices
		r.block.stack = hostStack()[:2]
		state := fcpStackState(diskInfo(), mpathInfo())
		state.Encryption = models.EncryptionLUKS

		err := r.d.Mount(context.Background(), testVolumeID, state, mountSpec())

		assert.ErrorContains(t, err, "is not open; refusing to mount")
		assert.NotContains(t, r.calls(), "fs.mount /pod")
	})

	t.Run("a stack without a multipath layer cannot check the passphrase", func(t *testing.T) {
		r := newLUKSRig()
		state := fcpStackState(diskInfo(), cryptInfo())
		state.Encryption = models.EncryptionLUKS

		err := r.d.Mount(context.Background(), testVolumeID, state, mountSpec())

		assert.ErrorContains(t, err, "no multipath device in stack")
		assert.Empty(t, r.luks.passRaw)
		assert.NotContains(t, r.calls(), "fs.mount /pod")
	})

	t.Run("a missing multipath device cannot check the passphrase", func(t *testing.T) {
		r := newLUKSRig()
		r.mpath.byUUIDErr = errBoom

		err := r.d.Mount(context.Background(), testVolumeID, luksStackState(), mountSpec())

		assert.ErrorIs(t, err, errBoom)
		assert.Empty(t, r.luks.passRaw)
		assert.NotContains(t, r.calls(), "fs.mount /pod")
	})

	t.Run("a passphrase failure blocks the mount", func(t *testing.T) {
		r := newLUKSRig()
		r.luks.passErr = errBoom

		err := r.d.Mount(context.Background(), testVolumeID, luksStackState(), mountSpec())

		assert.ErrorIs(t, err, errBoom)
		assert.NotContains(t, r.calls(), "fs.mount /pod")
	})

	t.Run("empty publish secrets skip the passphrase check", func(t *testing.T) {
		r := newLUKSRig()
		spec := mountSpec()
		spec.Secrets = nil

		require.NoError(t, r.d.Mount(context.Background(), testVolumeID, luksStackState(), spec))

		assert.Empty(t, r.luks.passRaw)
		assert.Equal(t, "/dev/dm-4", r.fs.mountSource.Path)
		assert.Contains(t, r.calls(), "fs.mount /pod")
	})

	t.Run("a lease held by another host is returned for core to map", func(t *testing.T) {
		r := newLUKSRig()
		r.luks.passErr = distlock.ErrLockAcquireConflict

		err := r.d.Mount(context.Background(), testVolumeID, luksStackState(), mountSpec())

		assert.ErrorIs(t, err, distlock.ErrLockAcquireConflict)
		assert.NotContains(t, r.calls(), "fs.mount /pod")
	})

	t.Run("a lease that cannot be deleted is returned for core to map", func(t *testing.T) {
		r := newLUKSRig()
		r.luks.passErr = distlock.ErrLockDeleteFailed

		err := r.d.Mount(context.Background(), testVolumeID, luksStackState(), mountSpec())

		assert.ErrorIs(t, err, distlock.ErrLockDeleteFailed)
	})
}
