// Copyright 2026 NetApp, Inc. All Rights Reserved.

//go:build linux

// Focused regression tests for mpath.RemoveGhostDevice's safety guards, run over
// the shared in-memory FakeHost (block fake + multipath fake on one substrate).
//
// The guard must only remove a slaveless, mpath-prefixed map whose UUID carries
// the expected LUN serial, so a reused dm minor belonging to another volume is
// never torn out from underneath it.
package mpath_test

import (
	"context"
	"encoding/hex"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	adapterblock "github.com/netapp/trident/pkg/host/adapter/block"
	adaptermpath "github.com/netapp/trident/pkg/host/adapter/multipath"
	svcmpath "github.com/netapp/trident/pkg/host/service/mpath"
	"github.com/netapp/trident/pkg/host/test"
	tridenterrors "github.com/netapp/trident/utils/errors"
)

type ghostHarness struct {
	fh    *test.FakeHost
	block *adapterblock.FakeAdapter
	svc   svcmpath.Service
}

func newGhostHarness() *ghostHarness {
	fh := test.NewFakeHost()
	bf := adapterblock.NewFake(fh)
	mf := adaptermpath.NewFake(fh)
	return &ghostHarness{
		fh:    fh,
		block: bf,
		svc:   svcmpath.New(mf, bf),
	}
}

// Matching serial + no slaves => the ghost is genuinely ours and is removed.
func TestRemoveGhostDevice_MatchingSerial_Removes(t *testing.T) {
	ctx := context.Background()
	h := newGhostHarness()

	serial := "lun-serial-mine-01"
	uuid := "mpath-3600a0980" + hex.EncodeToString([]byte(serial))
	h.block.StageMultipathMap("mpath-ghost", uuid) // slaveless ghost

	err := h.svc.RemoveGhostDevice(ctx, uuid, serial)
	require.NoError(t, err)

	_, derr := h.block.DeviceByDMUUID(ctx, uuid)
	assert.Truef(t, adapterblock.IsDeviceNotFoundError(derr),
		"ghost carrying the expected serial must be removed; got %v", derr)
}

// Mismatched serial => the UUID belongs to a different (reused) map; refuse.
func TestRemoveGhostDevice_MismatchedSerial_Refuses(t *testing.T) {
	ctx := context.Background()
	h := newGhostHarness()

	serial := "lun-serial-mine-01"
	otherHex := hex.EncodeToString([]byte("lun-serial-other-02"))
	uuid := "mpath-3600a0980" + otherHex
	h.block.StageMultipathMap("mpath-ghost", uuid)

	err := h.svc.RemoveGhostDevice(ctx, uuid, serial)
	require.Error(t, err)

	_, derr := h.block.DeviceByDMUUID(ctx, uuid)
	assert.NoError(t, derr, "map with a mismatched serial must be left intact")
}

// A map that still has slave paths is not a ghost; removal must be refused
// regardless of serial, since a live map must go through multipath flush.
func TestRemoveGhostDevice_WithSlaves_Refuses(t *testing.T) {
	ctx := context.Background()
	h := newGhostHarness()

	serial := "lun-serial-mine-01"
	uuid := "mpath-3600a0980" + hex.EncodeToString([]byte(serial))
	h.block.StageMultipathMap("mpath-live", uuid, "sda", "sdb") // has paths

	err := h.svc.RemoveGhostDevice(ctx, uuid, serial)
	require.Error(t, err)

	_, derr := h.block.DeviceByDMUUID(ctx, uuid)
	assert.NoError(t, derr, "a map with live paths must not be ghost-removed")
}

// An absent dm device yields a NotFound error (idempotent teardown relies on it).
func TestRemoveGhostDevice_NotFound(t *testing.T) {
	ctx := context.Background()
	h := newGhostHarness()

	err := h.svc.RemoveGhostDevice(ctx, "mpath-3600a0980deadbeef", "whatever")
	require.Error(t, err)
	assert.True(t, tridenterrors.IsNotFoundError(err),
		"absent ghost device should surface as NotFound")
}

// A non-mpath UUID must be refused even with no slaves and an empty serial,
// so the guard never removes a crypt/other dm node it does not own.
func TestRemoveGhostDevice_NonMpathUUID_Refuses(t *testing.T) {
	ctx := context.Background()
	h := newGhostHarness()

	uuid := "CRYPT-LUKS2-deadbeef-luks-pvc" // not an mpath- map
	h.block.StageMultipathMap("luks-pvc", uuid)

	err := h.svc.RemoveGhostDevice(ctx, uuid, "")
	require.Error(t, err)

	_, derr := h.block.DeviceByDMUUID(ctx, uuid)
	assert.NoError(t, derr, "a non-mpath dm node must never be ghost-removed")
}
