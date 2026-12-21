// Copyright 2026 NetApp, Inc. All Rights Reserved.

//go:build linux

package block_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netapp/trident/pkg/host/adapter/block"
	"github.com/netapp/trident/pkg/host/test"
)

// These tests exercise the production block parser and the real command argv
// construction (dmsetup/blkid/mkfs/wipefs) against the fake exec handlers, all
// over ONE shared FakeHost substrate. They assert end state, never call order.

func TestFakeAdapter_MultipathLifecycle(t *testing.T) {
	ctx := context.Background()
	fh := test.NewFakeHost()
	ba := block.NewFake(fh)

	dm := ba.StageMultipathMap("mpath-vol", "mpath-abc123", "sda", "sdb")

	// Real parser reads the staged dm node over the shared fs.
	dev, err := ba.DeviceByDMUUID(ctx, "mpath-abc123")
	require.NoError(t, err)
	require.NotNil(t, dev.DMInfo())
	assert.Equal(t, dm.Name(), dev.DMInfo().Name())
	assert.True(t, dev.IsMpath())
	assert.ElementsMatch(t, []string{"sda", "sdb"}, dev.Slaves())

	// DeviceByDMName resolves the same node by its mapper name.
	byName, err := ba.DeviceByDMName(ctx, "mpath-vol")
	require.NoError(t, err)
	assert.Equal(t, dev.Name(), byName.Name())

	// Real RemoveByDMUUID builds `dmsetup remove -u ...`; the fake handler frees
	// the node. A now-stale uuid resolves to DeviceNotFound.
	require.NoError(t, ba.RemoveByDMUUID(ctx, "mpath-abc123", false))
	_, err = ba.DeviceByDMUUID(ctx, "mpath-abc123")
	assert.True(t, block.IsDeviceNotFoundError(err))

	// Removing an unknown uuid is a wrapped non-zero exit, NOT a
	// DeviceNotFoundError — matching real dmsetup.
	err = ba.RemoveByDMUUID(ctx, "mpath-does-not-exist", false)
	require.Error(t, err)
	assert.False(t, block.IsDeviceNotFoundError(err))
}

func TestFakeAdapter_FilesystemSignatureLifecycle(t *testing.T) {
	ctx := context.Background()
	fh := test.NewFakeHost()
	ba := block.NewFake(fh)

	ba.StageDisk("sdc", 1<<30)
	dev := block.DevicePath("sdc")

	// Fresh disk: blkid finds no signature.
	_, err := ba.Type(ctx, dev)
	assert.True(t, block.IsNoFilesystemSignatureError(err))

	// mkfs writes the signature; Type now reports it.
	require.NoError(t, ba.Format(ctx, dev, block.Xfs, ""))
	fsType, err := ba.Type(ctx, dev)
	require.NoError(t, err)
	assert.Equal(t, block.Xfs, fsType)

	// wipefs clears it again.
	require.NoError(t, ba.Wipe(ctx, dev, block.DefaultEraseOptions()))
	_, err = ba.Type(ctx, dev)
	assert.True(t, block.IsNoFilesystemSignatureError(err))
}

func TestFakeAdapter_SharedSubstrateIsCoherent(t *testing.T) {
	ctx := context.Background()
	fh := test.NewFakeHost()
	ba := block.NewFake(fh)

	// A pre-seeded signature (customer "device already formatted" scenario) is
	// visible both as a Type and as non-empty content, from one store.
	ba.StageDisk("sdd", 1<<30)
	ba.SetFilesystem(block.DevicePath("sdd"), block.Ext4)

	fsType, err := ba.Type(ctx, block.DevicePath("sdd"))
	require.NoError(t, err)
	assert.Equal(t, block.Ext4, fsType)

	data, err := ba.Read(ctx, block.DevicePath("sdd"), block.DataOptions{BlockSize: 4096, BlockCount: 1})
	require.NoError(t, err)
	assert.NotEqual(t, make([]byte, 4096), data, "formatted device must not read back as all-zero")
}
