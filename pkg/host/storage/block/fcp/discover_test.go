// Copyright 2026 NetApp, Inc. All Rights Reserved.

package fcp

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netapp/trident/pkg/host/adapter/block"
	"github.com/netapp/trident/pkg/host/service/luks"
	"github.com/netapp/trident/pkg/host/service/scsi"
	tridenterrors "github.com/netapp/trident/utils/errors"
	"github.com/netapp/trident/utils/models"
)

func discoverPublishInfo() *models.VolumePublishInfo {
	pi := &models.VolumePublishInfo{}
	pi.FCTargetWWNN = testWWNN
	pi.FCPLunNumber = 7
	pi.FCPLunSerial = testSerial
	pi.FilesystemType = "ext4"
	pi.GlobalMount = "/staging"
	pi.SharedTarget = true
	return pi
}

func hostStack() []*block.Device {
	return []*block.Device{
		block.NewDeviceForTest("sdb"),
		block.NewCryptDeviceForTest("dm-3", testMapperName, testMpathUUID),
		block.NewCryptDeviceForTest("dm-4", testLUKSName, testCryptUUID),
	}
}

func TestDiscover(t *testing.T) {
	ctx := context.Background()

	t.Run("nil publish info", func(t *testing.T) {
		state, err := newRig().d.Discover(ctx, nil)

		assert.EqualError(t, err, "accessInfo is required")
		assert.Nil(t, state)
	})

	t.Run("no paths means the volume is not live", func(t *testing.T) {
		r := newRig()
		r.fcp.pathsErr = errBoom

		state, err := r.d.Discover(ctx, discoverPublishInfo())

		assert.NoError(t, err)
		assert.Nil(t, state)
	})

	t.Run("no scsi devices means the volume is not live", func(t *testing.T) {
		r := newRig()
		r.scsi.bySerialErr = tridenterrors.NotFoundError("none")

		state, err := r.d.Discover(ctx, discoverPublishInfo())

		assert.NoError(t, err)
		assert.Nil(t, state)
	})

	t.Run("empty serial means the volume cannot be rediscovered", func(t *testing.T) {
		pi := discoverPublishInfo()
		pi.FCPLunSerial = ""

		state, err := newRig().d.Discover(ctx, pi)

		assert.NoError(t, err)
		assert.Nil(t, state)
	})

	t.Run("scsi lookup failure", func(t *testing.T) {
		r := newRig()
		r.scsi.bySerialErr = errBoom

		state, err := r.d.Discover(ctx, discoverPublishInfo())

		assert.ErrorIs(t, err, errBoom)
		assert.Nil(t, state)
	})

	t.Run("no valid scsi devices", func(t *testing.T) {
		r := newRig()
		r.scsi.bySerial = []*scsi.Device{scsi.NewDeviceForTest("sdb", "", 7)}

		state, err := r.d.Discover(ctx, discoverPublishInfo())

		assert.EqualError(t, err, "no valid SCSI devices found")
		assert.Nil(t, state)
	})

	t.Run("stack resolution failure", func(t *testing.T) {
		r := newRig()
		r.scsi.bySerial = r.scsi.devices
		r.block.stackErr = errBoom

		state, err := r.d.Discover(ctx, discoverPublishInfo())

		assert.ErrorIs(t, err, errBoom)
		assert.Nil(t, state)
	})

	t.Run("full stack", func(t *testing.T) {
		r := newRig()
		r.scsi.bySerial = r.scsi.devices
		r.block.stack = hostStack()
		pi := discoverPublishInfo()
		pi.LUKSEncryption = "true"

		state, err := r.d.Discover(ctx, pi)

		require.NoError(t, err)
		assert.Equal(t, "sdb", r.block.stackFrom)
		assert.Contains(t, r.calls(), "scsi.byserial 7 "+testSerial)
		assert.Equal(t, models.BlockDeviceStack{
			{ID: testWWID, Type: models.BlockDeviceDisk, Name: "sdb"},
			{ID: testMpathUUID, Type: models.BlockDeviceMpath, Name: testMapperName},
			{ID: testCryptUUID, Type: models.BlockDeviceCrypt, Name: testLUKSName},
		}, state.Devices)
		assert.Equal(t, models.EncryptionLUKS, state.Encryption)
		assert.Equal(t, "ext4", state.Filesystem)
		assert.Equal(t, "/staging", state.GlobalMount)
		assert.True(t, state.SharedTarget)
		assert.Equal(t, testWWNN, state.FCTargetWWNN)
		assert.Equal(t, testSerial, state.FCPLunSerial)
	})

	t.Run("unencrypted stack without nil or unknown layers", func(t *testing.T) {
		r := newRig()
		r.scsi.bySerial = r.scsi.devices
		r.block.stack = []*block.Device{
			nil,
			block.NewDeviceForTest("sdb"),
			block.NewCryptDeviceForTest("dm-3", testMapperName, testMpathUUID),
			block.NewCryptDeviceForTest("dm-5", "other", "LVM-xyz"),
		}

		state, err := r.d.Discover(ctx, discoverPublishInfo())

		require.NoError(t, err)
		assert.Equal(t, models.EncryptionNone, state.Encryption)
		assert.Equal(t, models.BlockDeviceStack{
			{ID: testWWID, Type: models.BlockDeviceDisk, Name: "sdb"},
			{ID: testMpathUUID, Type: models.BlockDeviceMpath, Name: testMapperName},
		}, state.Devices)
	})
}

func TestReconcileDeviceStack(t *testing.T) {
	ctx := context.Background()

	t.Run("a recorded crypt layer needs no lookup", func(t *testing.T) {
		r := newRig()
		state := luksStackState()

		require.NoError(t, r.d.reconcileDeviceStack(ctx, state, testInternalID))

		assert.Empty(t, r.calls())
	})

	t.Run("a recorded unencrypted stack needs no lookup", func(t *testing.T) {
		r := newRig()
		state := fcpStackState(diskInfo(), mpathInfo())

		require.NoError(t, r.d.reconcileDeviceStack(ctx, state, testInternalID))

		assert.Empty(t, r.calls())
	})

	t.Run("an empty stack is rebuilt from the host", func(t *testing.T) {
		r := newRig()
		r.scsi.bySerial = r.scsi.devices
		r.block.stack = hostStack()[:2]
		state := fcpStackState()

		require.NoError(t, r.d.reconcileDeviceStack(ctx, state, ""))

		assert.Equal(t, models.BlockDeviceStack{
			{ID: testWWID, Type: models.BlockDeviceDisk, Name: "sdb"},
			{ID: testMpathUUID, Type: models.BlockDeviceMpath, Name: testMapperName},
		}, state.Devices)
	})

	t.Run("a volume that is not live keeps its state", func(t *testing.T) {
		r := newRig()
		r.fcp.pathsErr = errBoom
		state := fcpStackState(diskInfo())
		state.Encryption = models.EncryptionLUKS

		require.NoError(t, r.d.reconcileDeviceStack(ctx, state, ""))

		assert.Equal(t, models.BlockDeviceStack{diskInfo()}, state.Devices)
	})

	t.Run("discovery failure", func(t *testing.T) {
		r := newRig()
		r.scsi.bySerialErr = errBoom

		err := r.d.reconcileDeviceStack(ctx, fcpStackState(), "")

		assert.ErrorIs(t, err, errBoom)
		assert.Contains(t, err.Error(), "failed to reconcile device stack")
	})

	t.Run("a discovered crypt layer needs no mapper lookup", func(t *testing.T) {
		r := newRig()
		r.scsi.bySerial = r.scsi.devices
		r.block.stack = hostStack()
		state := fcpStackState()
		state.Encryption = models.EncryptionLUKS

		require.NoError(t, r.d.reconcileDeviceStack(ctx, state, testInternalID))

		assert.Len(t, state.Devices, 3)
		assert.NotContains(t, r.calls(), "luks.byinternal "+testInternalID)
	})

	t.Run("an encrypted stack without a crypt layer finds the open mapper", func(t *testing.T) {
		r := newRig()
		r.scsi.bySerial = r.scsi.devices
		r.block.stack = hostStack()[:2]
		r.luks.byInternal = luks.NewDeviceForTest("dm-4", testLUKSName, testCryptUUID)
		r.luks.byInternalErr = nil
		state := fcpStackState()
		state.Encryption = models.EncryptionLUKS

		require.NoError(t, r.d.reconcileDeviceStack(ctx, state, testInternalID))

		crypt, ok := state.Devices.Find(models.BlockDeviceCrypt)
		require.True(t, ok)
		assert.Equal(t, testCryptUUID, crypt.ID)
		assert.Len(t, state.Devices, 3)
	})

	t.Run("an encrypted stack without an internal ID skips the mapper lookup", func(t *testing.T) {
		r := newRig()
		r.scsi.bySerial = r.scsi.devices
		r.block.stack = hostStack()[:2]
		state := fcpStackState()
		state.Encryption = models.EncryptionLUKS

		require.NoError(t, r.d.reconcileDeviceStack(ctx, state, ""))

		assert.Len(t, state.Devices, 2)
		assert.NotContains(t, r.calls(), "luks.byinternal ")
	})

	t.Run("no open mapper leaves the stack as discovered", func(t *testing.T) {
		r := newRig()
		r.scsi.bySerial = r.scsi.devices
		r.block.stack = hostStack()[:2]
		state := fcpStackState()
		state.Encryption = models.EncryptionLUKS

		require.NoError(t, r.d.reconcileDeviceStack(ctx, state, testInternalID))

		assert.Len(t, state.Devices, 2)
	})

	t.Run("mapper lookup failure", func(t *testing.T) {
		r := newRig()
		r.scsi.bySerial = r.scsi.devices
		r.block.stack = hostStack()[:2]
		r.luks.byInternalErr = errBoom
		state := fcpStackState()
		state.Encryption = models.EncryptionLUKS

		err := r.d.reconcileDeviceStack(ctx, state, testInternalID)

		assert.ErrorIs(t, err, errBoom)
		assert.Contains(t, err.Error(), "failed to reconcile device stack")
	})

	t.Run("known layers are kept when only crypt is missing", func(t *testing.T) {
		r := newRig()
		r.scsi.bySerial = r.scsi.devices
		r.block.stack = hostStack()
		knownDisk := models.BlockDeviceInfo{ID: "recorded-wwid", Type: models.BlockDeviceDisk, Name: "sdz"}
		knownMpath := models.BlockDeviceInfo{ID: "recorded-mpath", Type: models.BlockDeviceMpath, Name: "mpathz"}
		state := fcpStackState(knownDisk, knownMpath)
		state.Encryption = models.EncryptionLUKS

		require.NoError(t, r.d.reconcileDeviceStack(ctx, state, ""))

		require.Len(t, state.Devices, 3)
		assert.Equal(t, knownDisk, state.Devices[0])
		assert.Equal(t, knownMpath, state.Devices[1])
		crypt, ok := state.Devices.Find(models.BlockDeviceCrypt)
		require.True(t, ok)
		assert.Equal(t, testCryptUUID, crypt.ID)
	})

	t.Run("known layers stay when discover finds no crypt and internal ID fills it", func(t *testing.T) {
		r := newRig()
		r.scsi.bySerial = r.scsi.devices
		r.block.stack = hostStack()[:2]
		r.luks.byInternal = luks.NewDeviceForTest("dm-4", testLUKSName, testCryptUUID)
		r.luks.byInternalErr = nil
		known := models.BlockDeviceInfo{ID: "recorded-wwid", Type: models.BlockDeviceDisk, Name: "sdz"}
		state := fcpStackState(known)
		state.Encryption = models.EncryptionLUKS

		require.NoError(t, r.d.reconcileDeviceStack(ctx, state, testInternalID))

		require.Len(t, state.Devices, 2)
		assert.Equal(t, known, state.Devices[0])
		assert.Equal(t, testCryptUUID, state.Devices[1].ID)
	})
}

func TestMapperByInternalID(t *testing.T) {
	ctx := context.Background()

	t.Run("found", func(t *testing.T) {
		r := newRig()
		r.luks.byInternal = luks.NewDeviceForTest("dm-4", testLUKSName, testCryptUUID)
		r.luks.byInternalErr = nil

		info, err := r.d.mapperByInternalID(ctx, testInternalID)

		require.NoError(t, err)
		assert.Equal(t, &models.BlockDeviceInfo{ID: testCryptUUID, Type: models.BlockDeviceCrypt, Name: testLUKSName}, info)
	})

	t.Run("not found", func(t *testing.T) {
		info, err := newRig().d.mapperByInternalID(ctx, testInternalID)

		assert.NoError(t, err)
		assert.Nil(t, info)
	})

	t.Run("lookup failure", func(t *testing.T) {
		r := newRig()
		r.luks.byInternalErr = errBoom

		info, err := r.d.mapperByInternalID(ctx, testInternalID)

		assert.ErrorIs(t, err, errBoom)
		assert.Nil(t, info)
	})
}
