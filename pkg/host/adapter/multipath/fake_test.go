// Copyright 2026 NetApp, Inc. All Rights Reserved.

//go:build linux

package multipath_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netapp/trident/pkg/host/adapter/multipath"
	"github.com/netapp/trident/pkg/host/test"
)

// The multipath fake tears dm nodes out of the shared /sys/block substrate.
// These tests stage and inspect that substrate through the test-package dm
// primitives (the same ones the block fake uses), so the multipath adapter's
// own unit tests stay self-contained — no sibling adapter import. The
// cross-adapter coupling (multipath removal observed through the real block
// parser) belongs in composed service/driver tests.

func TestFakeAdapter_FlushRemovesDMFromSharedSubstrate(t *testing.T) {
	ctx := context.Background()
	fh := test.NewFakeHost()
	mf := multipath.NewFake(fh)

	test.WriteDMNode(fh, "mpath-vol", "mpath-uuid-1", "sda", "sdb")
	require.True(t, test.DMExistsByUUID(fh, "mpath-uuid-1"), "staged map should be present")

	// multipath -f <mapper> removes it from the shared tree.
	_, err := mf.Flush(ctx, "/dev/mapper/mpath-vol")
	require.NoError(t, err)

	assert.False(t, test.DMExistsByUUID(fh, "mpath-uuid-1"),
		"flush should remove the dm node from the shared substrate")

	// Already-gone flush is a success.
	_, err = mf.Flush(ctx, "/dev/mapper/mpath-vol")
	require.NoError(t, err)
}

func TestFakeAdapter_RemoveDeviceViaDmsetup(t *testing.T) {
	ctx := context.Background()
	fh := test.NewFakeHost()
	mf := multipath.NewFake(fh)

	test.WriteDMNode(fh, "mpath-vol", "mpath-uuid-2", "sda")

	// dmsetup remove <mapper> is served by the shared dm-tree handler.
	require.NoError(t, mf.RemoveDevice(ctx, "/dev/mapper/mpath-vol"))
	assert.False(t, test.DMExistsByUUID(fh, "mpath-uuid-2"))

	// Already-gone removal is tolerated ("device does not exist").
	require.NoError(t, mf.RemoveDevice(ctx, "/dev/mapper/mpath-vol"))
}

func TestFakeAdapter_ConfigLiveness(t *testing.T) {
	ctx := context.Background()
	fh := test.NewFakeHost()
	mf := multipath.NewFake(fh)

	cfg, err := mf.Config(ctx)
	require.NoError(t, err)
	assert.NotEmpty(t, cfg)

	require.NoError(t, mf.Resize(ctx, "mpath-vol"))
	require.NoError(t, mf.FailPath(ctx, "sda"))
}
