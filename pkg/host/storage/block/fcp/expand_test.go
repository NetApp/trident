// Copyright 2026 NetApp, Inc. All Rights Reserved.

package fcp

import (
	"context"
	"fmt"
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

func expandSpec() *models.VolumeExpandSpec {
	return &models.VolumeExpandSpec{
		SizeBytes: 200,
		Secrets:   map[string]string{luks.SecretKeyPassphraseName: "name", luks.SecretKeyPassphrase: "pass"},
	}
}

func TestExpand_InvalidInputs(t *testing.T) {
	stateWithFS := func(fsType models.FilesystemType) *models.VolumeAttachState {
		s := fcpStackState()
		s.Filesystem = fsType
		return s
	}
	tests := map[string]struct {
		volumeID string
		state    *models.VolumeAttachState
		spec     *models.VolumeExpandSpec
		wantErr  string
	}{
		"empty volume ID": {"", fcpStackState(), expandSpec(), "cannot expand FCP volume with no volume ID"},
		"nil state":       {testVolumeID, nil, expandSpec(), "cannot expand FCP volume pvc-1 with no attachment state"},
		"nil spec":        {testVolumeID, fcpStackState(), nil, "cannot expand FCP volume pvc-1 with no specification"},
		"empty filesystem": {
			testVolumeID, stateWithFS(""), expandSpec(), "invalid requested filesystem '' for volume expansion",
		},
		"unsupported filesystem": {
			testVolumeID, stateWithFS("zfs"), expandSpec(), "invalid requested filesystem 'zfs' for volume expansion",
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			r := newRig()

			err := r.d.Expand(context.Background(), tt.volumeID, tt.state, tt.spec)

			assert.ErrorContains(t, err, tt.wantErr)
			assert.Empty(t, r.calls())
		})
	}
}

func TestExpand_Filesystem(t *testing.T) {
	r := newRig()
	r.fs.expandPre, r.fs.expandPost = 100, 200
	r.block.top = block.NewSizedDeviceForTest("dm-3", 200)

	err := r.d.Expand(context.Background(), testVolumeID, fcpStackState(diskInfo(), mpathInfo()), expandSpec())

	require.NoError(t, err)
	assert.Equal(t, []string{
		"fcp.paths " + testWWNN,
		"mpath.bydevuuid " + testMpathUUID,
		"scsi.resize " + testWWID + " 200",
		"mpath.expand " + testMpathUUID + " 200",
		"block.top",
		"fs.expand",
	}, r.calls())
	assert.Equal(t, []string{"dm-3"}, r.block.topNames)
	assert.Equal(t, "/dev/dm-3", r.fs.expandSource.Path)
	assert.Equal(t, "/staging", r.fs.expandPoint)
}

func TestExpand_LUKS(t *testing.T) {
	t.Run("resizes the mapper and expands the filesystem on it", func(t *testing.T) {
		r := newRig()
		r.fs.expandPre, r.fs.expandPost = 100, 200
		r.block.top = block.NewSizedDeviceForTest("dm-4", 200)

		err := r.d.Expand(context.Background(), testVolumeID, luksStackState(), expandSpec())

		require.NoError(t, err)
		assert.Equal(t, []string{
			"fcp.paths " + testWWNN,
			"mpath.bydevuuid " + testMpathUUID,
			"scsi.resize " + testWWID + " 200",
			"mpath.expand " + testMpathUUID + " 200",
			"luks.byuuid " + testCryptUUID,
			"luks.resize " + testCryptUUID,
			"block.top",
			"fs.expand",
		}, r.calls())
		assert.Equal(t, luks.MakeVolumeInfo(testVolumeID, "", config.ReadWriteMany), r.luks.resizeVol)
		assert.Equal(t, luks.Secret{Name: "name", Passphrase: "pass"}, r.luks.resizeSecret)
		assert.Equal(t, []string{"dm-4"}, r.block.topNames)
		assert.Equal(t, "/dev/mapper/"+testLUKSName, r.fs.expandSource.Path)
	})

	t.Run("a mapper that is already large enough is not resized", func(t *testing.T) {
		r := newRig()
		r.luks.byUUID = luks.NewSizedDeviceForTest("dm-4", testLUKSName, testCryptUUID, 300)

		require.NoError(t, r.d.Expand(context.Background(), testVolumeID, luksStackState(), expandSpec()))

		assert.NotContains(t, r.calls(), "luks.resize "+testCryptUUID)
	})

	t.Run("mapper lookup failure", func(t *testing.T) {
		r := newRig()
		r.luks.byUUIDErr = errBoom

		err := r.d.Expand(context.Background(), testVolumeID, luksStackState(), expandSpec())

		assert.EqualError(t, err, "failed to get LUKS device "+testCryptUUID+": boom")
	})

	t.Run("incorrect passphrase", func(t *testing.T) {
		r := newRig()
		r.luks.resizeErr = tridenterrors.IncorrectLUKSPassphraseError(
			"no key available with this passphrase; exit status 2")

		err := r.d.Expand(context.Background(), testVolumeID, luksStackState(), expandSpec())

		require.Error(t, err)
		assert.True(t, tridenterrors.IsInvalidInputError(err))
		assert.Equal(t,
			"could not resize LUKS mapping for volume pvc-1; no key available with this passphrase; exit status 2",
			err.Error())
	})

	t.Run("incorrect passphrase under the lease", func(t *testing.T) {
		r := newRig()
		r.luks.resizeErr = fmt.Errorf("%w: %w", distlock.ErrCriticalSectionFailed,
			tridenterrors.IncorrectLUKSPassphraseError("no key available with this passphrase; exit status 2"))

		err := r.d.Expand(context.Background(), testVolumeID, luksStackState(), expandSpec())

		assert.True(t, tridenterrors.IsInvalidInputError(err))
	})

	t.Run("lease held by another host", func(t *testing.T) {
		r := newRig()
		r.luks.resizeErr = fmt.Errorf("%w: held by node-b", distlock.ErrLockAcquireConflict)

		err := r.d.Expand(context.Background(), testVolumeID, luksStackState(), expandSpec())

		assert.ErrorIs(t, err, distlock.ErrLockAcquireConflict)
		assert.False(t, tridenterrors.IsInternalError(err))
		assert.EqualError(t, err,
			"could not resize LUKS mapping for volume pvc-1; lock held by another host: held by node-b")
	})

	t.Run("other resize failure", func(t *testing.T) {
		r := newRig()
		r.luks.resizeErr = errBoom

		err := r.d.Expand(context.Background(), testVolumeID, luksStackState(), expandSpec())

		require.Error(t, err)
		assert.True(t, tridenterrors.IsInternalError(err))
		assert.Equal(t,
			"could not resize LUKS mapping for volume pvc-1; failed to resize LUKS mapping for volume pvc-1: boom",
			err.Error())
	})

	t.Run("secrets are required", func(t *testing.T) {
		r := newRig()
		spec := expandSpec()
		spec.Secrets = nil

		err := r.d.Expand(context.Background(), testVolumeID, luksStackState(), spec)

		assert.EqualError(t, err, "invalid requested secrets 'luks' for encrypted volume expansion")
		assert.Empty(t, r.calls())
	})

	t.Run("encrypted volume without a recorded crypt layer", func(t *testing.T) {
		r := newRig()
		r.scsi.bySerial = r.scsi.devices
		r.block.stack = hostStack()[:2]
		state := fcpStackState(diskInfo(), mpathInfo())
		state.Encryption = models.EncryptionLUKS

		err := r.d.Expand(context.Background(), testVolumeID, state, expandSpec())

		assert.EqualError(t, err, "no LUKS device recorded for encrypted volume pvc-1")
		assert.NotContains(t, r.calls(), "luks.resize "+testCryptUUID)
		assert.NotContains(t, r.calls(), "fs.expand")
	})
}

func TestExpand_RawBlockSkipsFilesystem(t *testing.T) {
	r := newRig()
	state := fcpStackState(diskInfo(), mpathInfo())
	state.Filesystem = "raw"

	require.NoError(t, r.d.Expand(context.Background(), testVolumeID, state, expandSpec()))

	assert.NotContains(t, r.calls(), "fs.expand")
}

func TestExpand_UppercaseRAWSkipsFilesystem(t *testing.T) {
	r := newRig()
	state := fcpStackState(diskInfo(), mpathInfo())
	state.Filesystem = "RAW"

	require.NoError(t, r.d.Expand(context.Background(), testVolumeID, state, expandSpec()))

	assert.NotContains(t, r.calls(), "fs.expand")
	assert.Equal(t, models.FilesystemType("RAW"), state.Filesystem, "Expand must not rewrite the caller's state")
}

func TestExpand_Failures(t *testing.T) {
	stack := func() *models.VolumeAttachState { return fcpStackState(diskInfo(), mpathInfo()) }

	tests := map[string]struct {
		state   func() *models.VolumeAttachState
		spec    func() *models.VolumeExpandSpec
		setup   func(*rig)
		wantErr string
	}{
		"zero size": {
			spec: func() *models.VolumeExpandSpec {
				s := expandSpec()
				s.SizeBytes = 0
				return s
			},
			wantErr: "invalid requested size '0' for volume expansion",
		},
		"stack resolution": {
			state:   func() *models.VolumeAttachState { return fcpStackState() },
			setup:   func(r *rig) { r.scsi.bySerialErr = errBoom },
			wantErr: "failed to reconcile device stack: boom",
		},
		"paths": {
			setup:   func(r *rig) { r.fcp.pathsErr = errBoom },
			wantErr: "failed to find FCP paths for target " + testWWNN + ": boom",
		},
		"no multipath layer": {
			state:   func() *models.VolumeAttachState { return fcpStackState(diskInfo()) },
			wantErr: "no stored multipath disk in device stack",
		},
		"multipath lookup": {
			setup:   func(r *rig) { r.mpath.byUUIDErr = errBoom },
			wantErr: "failed to find multipath device: boom",
		},
		"no scsi layer": {
			state:   func() *models.VolumeAttachState { return fcpStackState(mpathInfo()) },
			wantErr: "no SCSI disk in device stack",
		},
		"scsi rescan": {
			setup:   func(r *rig) { r.scsi.resizeErr = errBoom },
			wantErr: "failed to rescan SCSI paths: boom",
		},
		"multipath expand": {
			setup:   func(r *rig) { r.mpath.expandErr = errBoom },
			wantErr: "failed to expand multipath device '" + testMapperName + "': boom",
		},
		"missing filesystem": {
			state: func() *models.VolumeAttachState {
				s := stack()
				s.Filesystem = ""
				return s
			},
			wantErr: "invalid requested filesystem '' for volume expansion",
		},
		"filesystem expand": {
			setup:   func(r *rig) { r.fs.expandErr = errBoom },
			wantErr: "failed to expand filesystem for volume pvc-1: boom",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			r := newRig()
			state, spec := stack(), expandSpec()
			if tc.state != nil {
				state = tc.state()
			}
			if tc.spec != nil {
				spec = tc.spec()
			}
			if tc.setup != nil {
				tc.setup(r)
			}

			err := r.d.Expand(context.Background(), testVolumeID, state, spec)

			assert.ErrorContains(t, err, tc.wantErr)
		})
	}
}

func TestExpand_PostExpandSizeFailureContinues(t *testing.T) {
	r := newRig()
	r.block.topErr = errBoom
	r.fs.expandPre, r.fs.expandPost = 100, 200

	require.NoError(t, r.d.Expand(context.Background(), testVolumeID, fcpStackState(diskInfo(), mpathInfo()), expandSpec()))

	assert.Contains(t, r.calls(), "fs.expand")
}

func TestExpand_TypedErrors(t *testing.T) {
	t.Run("unhealthy paths block the expansion", func(t *testing.T) {
		r := newRig()
		r.scsi.resizeErr = &scsi.ErrUnhealthyPaths{WWID: testWWID, Devices: []string{"sdb", "sdc"}, Unhealthy: []string{"sdc"}}

		err := r.d.Expand(context.Background(), testVolumeID, fcpStackState(diskInfo(), mpathInfo()), expandSpec())

		assert.True(t, tridenterrors.IsVolumeStateError(err))
		assert.Contains(t, err.Error(), "expansion blocked by unhealthy paths")
	})

	t.Run("a multipath volume state error is returned as is", func(t *testing.T) {
		r := newRig()
		r.mpath.expandErr = tridenterrors.VolumeStateError("map busy")

		err := r.d.Expand(context.Background(), testVolumeID, fcpStackState(diskInfo(), mpathInfo()), expandSpec())

		assert.True(t, tridenterrors.IsVolumeStateError(err))
		assert.EqualError(t, err, "map busy")
	})

	t.Run("filesystem failures are internal errors", func(t *testing.T) {
		r := newRig()
		r.fs.expandErr = errBoom

		err := r.d.Expand(context.Background(), testVolumeID, fcpStackState(diskInfo(), mpathInfo()), expandSpec())

		assert.True(t, tridenterrors.IsInternalError(err))
	})
}

func TestExpand_FilesystemDidNotGrow(t *testing.T) {
	t.Run("device grew but the filesystem did not", func(t *testing.T) {
		r := newRig()
		r.fs.expandPre, r.fs.expandPost = 100, 100
		r.block.top = block.NewSizedDeviceForTest("dm-3", 200)

		err := r.d.Expand(context.Background(), testVolumeID, fcpStackState(diskInfo(), mpathInfo()), expandSpec())

		assert.True(t, tridenterrors.IsInternalError(err))
		assert.Contains(t, err.Error(), "filesystem size did not grow")
	})

	t.Run("device did not grow so an unchanged filesystem is accepted", func(t *testing.T) {
		r := newRig()
		r.fs.expandPre, r.fs.expandPost = 100, 100

		err := r.d.Expand(context.Background(), testVolumeID, fcpStackState(diskInfo(), mpathInfo()), expandSpec())

		assert.NoError(t, err)
	})
}
