// Copyright 2026 NetApp, Inc. All Rights Reserved.

package fcp

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	tridenterrors "github.com/netapp/trident/utils/errors"
	"github.com/netapp/trident/utils/models"
)

func TestUnmount(t *testing.T) {
	spec := &models.VolumeUnmountSpec{MountPoint: "/pod"}

	t.Run("an empty volume ID is rejected", func(t *testing.T) {
		r := newRig()

		assert.EqualError(t, r.d.Unmount(context.Background(), "", spec), "cannot unmount FCP volume with no volume ID")
		assert.Empty(t, r.calls())
	})

	t.Run("a nil spec is rejected", func(t *testing.T) {
		r := newRig()

		err := r.d.Unmount(context.Background(), testVolumeID, nil)

		assert.EqualError(t, err, "cannot unmount FCP volume pvc-1 with no specification")
		assert.Empty(t, r.calls())
	})

	t.Run("unmounts a mounted target path", func(t *testing.T) {
		r := newRig()
		r.fs.mounted = true

		require.NoError(t, r.d.Unmount(context.Background(), testVolumeID, spec))

		assert.Equal(t, "/pod", r.fs.isMountedPoint)
		assert.Empty(t, r.fs.isMountedSrc.Path)
		assert.Equal(t, []string{"fs.ismounted", "fs.unmount /pod force=false"}, r.calls())
	})

	t.Run("a target path that is not mounted is a no-op", func(t *testing.T) {
		r := newRig()

		require.NoError(t, r.d.Unmount(context.Background(), testVolumeID, spec))

		assert.Equal(t, []string{"fs.ismounted"}, r.calls())
	})

	t.Run("a failed mount check is an internal error", func(t *testing.T) {
		r := newRig()
		r.fs.mountedErr = errBoom

		err := r.d.Unmount(context.Background(), testVolumeID, spec)

		assert.True(t, tridenterrors.IsInternalError(err))
		assert.EqualError(t, err, "unable to check if targetPath (/pod) is mounted; boom")
	})

	t.Run("unmount failure is an invalid-input error", func(t *testing.T) {
		r := newRig()
		r.fs.mounted = true
		r.fs.unmountErr = errBoom

		err := r.d.Unmount(context.Background(), testVolumeID, spec)

		assert.True(t, tridenterrors.IsInvalidInputError(err))
		assert.EqualError(t, err, "unable to unmount volume; boom")
	})
}
