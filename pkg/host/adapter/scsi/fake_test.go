// Copyright 2026 NetApp, Inc. All Rights Reserved.

//go:build linux

package scsi_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netapp/trident/pkg/host/adapter/scsi"
	"github.com/netapp/trident/pkg/host/test"
)

// These tests drive the production scsi parser and the real sysfs-write verbs
// against one shared FakeHost substrate, asserting end state.

func TestFakeAdapter_StageAndRead(t *testing.T) {
	ctx := context.Background()
	fh := test.NewFakeHost()
	sa := scsi.NewFake(fh)

	sa.StageDevice(3, 0, 0, 1, scsi.DeviceSpec{
		WWID:   "naa.600a0980",
		Serial: "SN123456",
		Vendor: "NETAPP",
		Model:  "LUN C-Mode",
		Block:  "sdb",
	})

	hosts, err := sa.Hosts(ctx)
	require.NoError(t, err)
	assert.Contains(t, hosts, 3)

	addrs, err := sa.AddressesForHost(ctx, 3)
	require.NoError(t, err)
	require.Len(t, addrs, 1)
	assert.Equal(t, "3:0:0:1", addrs[0].String())

	devs, err := sa.DevicesByWWID(ctx, "naa.600a0980")
	require.NoError(t, err)
	require.Len(t, devs, 1)
	assert.Equal(t, "sdb", devs[0].Block())
	assert.Equal(t, "NETAPP", devs[0].Vendor())
	assert.True(t, devs[0].State().IsRunning())

	serial, err := sa.UnitSerialForAddress(ctx, 3, 0, 0, 1)
	require.NoError(t, err)
	assert.Equal(t, "SN123456", serial)
}

func TestFakeAdapter_DeviceRemoveModelsKernelTeardown(t *testing.T) {
	ctx := context.Background()
	fh := test.NewFakeHost()
	sa := scsi.NewFake(fh)
	sa.StageDevice(3, 0, 0, 1, scsi.DeviceSpec{WWID: "naa.600a0980"})

	// The real verb writes to .../delete; the override tears down the tree.
	require.NoError(t, sa.DeviceRemove(ctx, 3, 0, 0, 1))

	_, err := sa.DeviceByAddress(ctx, 3, 0, 0, 1)
	assert.True(t, scsi.IsResourceNotFoundError(err), "device should be gone from sysfs")

	_, err = sa.DevicesByWWID(ctx, "naa.600a0980")
	assert.True(t, scsi.IsResourceNotFoundError(err))

	// Removing an absent device surfaces not-found (delete file is gone).
	err = sa.DeviceRemove(ctx, 3, 0, 0, 1)
	require.Error(t, err)
}

func TestFakeAdapter_ScanAndRescanSucceed(t *testing.T) {
	ctx := context.Background()
	fh := test.NewFakeHost()
	sa := scsi.NewFake(fh)
	sa.StageDevice(3, 0, 0, 1, scsi.DeviceSpec{WWID: "naa.600a0980"})

	// Magic-file writes succeed against the seeded substrate.
	require.NoError(t, sa.ScanByAddress(ctx, 3, 0, 0, 1))
	require.NoError(t, sa.ScanAll(ctx, 3))
	require.NoError(t, sa.DeviceRescan(ctx, 3, 0, 0, 1))
}
