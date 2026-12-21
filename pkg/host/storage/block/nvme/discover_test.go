// Copyright 2026 NetApp, Inc. All Rights Reserved.

package nvme

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	adapterblock "github.com/netapp/trident/pkg/host/adapter/block"
	"github.com/netapp/trident/pkg/host/service/block"
	"github.com/netapp/trident/pkg/host/service/luks"
	tridenterrors "github.com/netapp/trident/utils/errors"
	"github.com/netapp/trident/utils/models"
)

type discoverBlock struct {
	block.Service
	stack []*adapterblock.Device
}

func (b *discoverBlock) ResolveDeviceStack(context.Context, string) ([]*adapterblock.Device, error) {
	return b.stack, nil
}

type discoverLUKS struct {
	luks.Service
	dev *luks.Device
	err error
}

func (l *discoverLUKS) DeviceByUUID(context.Context, string) (*luks.Device, error) {
	return l.dev, l.err
}

func (l *discoverLUKS) DeviceByInternalID(context.Context, string) (*luks.Device, error) {
	return l.dev, l.err
}

func TestDiscover_CryptLayer(t *testing.T) {
	ctx := context.Background()
	publishInfo := &models.VolumePublishInfo{}
	publishInfo.NVMeSubsystemNQN = "nqn.sub"
	publishInfo.NVMeNamespaceUUID = "ns-1"
	stack := []*adapterblock.Device{
		adapterblock.NewDeviceForTest("nvme0n1"),
		adapterblock.NewCryptDeviceForTest("dm-0", "luks-trident_pvc_1", "CRYPT-LUKS2-x"),
	}
	discover := func(l *discoverLUKS) (*models.VolumeAttachState, error) {
		d := newDriver(withBlock(&discoverBlock{stack: stack}), withLUKS(l), withNVMe(&mountNVMe{}))
		return d.Discover(ctx, publishInfo)
	}

	t.Run("an open mapper is recorded on top of the namespace", func(t *testing.T) {
		state, err := discover(&discoverLUKS{dev: luks.NewDeviceForTest("dm-0", "luks-trident_pvc_1", "CRYPT-LUKS2-x")})

		require.NoError(t, err)
		require.Len(t, state.Devices, 2)
		assert.Equal(t, models.BlockDeviceCrypt, state.Devices[1].Type)
		assert.Equal(t, "/dev/nvme0n1", state.DevicePath, "an older Trident expects the namespace path under LUKS")
	})
}

func TestReconcileDeviceStack(t *testing.T) {
	ctx := context.Background()
	const (
		nqn        = "nqn.sub"
		nsUUID     = "ns-1"
		cryptUUID  = "CRYPT-LUKS2-x"
		internalID = "trident_pvc_1"
	)
	cryptStack := []*adapterblock.Device{
		adapterblock.NewDeviceForTest("nvme0n1"),
		adapterblock.NewCryptDeviceForTest("dm-0", "luks-trident_pvc_1", cryptUUID),
	}
	nsOnlyStack := []*adapterblock.Device{adapterblock.NewDeviceForTest("nvme0n1")}

	luksState := func(devices ...models.BlockDeviceInfo) *models.VolumeAttachState {
		state := &models.VolumeAttachState{Encryption: models.EncryptionLUKS}
		state.NVMeSubsystemNQN = nqn
		state.NVMeNamespaceUUID = nsUUID
		state.BlockAttachInfo.Devices = devices
		return state
	}

	t.Run("a recorded crypt layer needs no lookup", func(t *testing.T) {
		state := luksState(
			models.BlockDeviceInfo{ID: nsUUID, Type: models.BlockDeviceDisk},
			models.BlockDeviceInfo{ID: cryptUUID, Type: models.BlockDeviceCrypt, Base: nsUUID},
		)
		d := newDriver(withBlock(&discoverBlock{stack: cryptStack}), withNVMe(&mountNVMe{}),
			withLUKS(&discoverLUKS{err: assert.AnError}))

		require.NoError(t, d.reconcileDeviceStack(ctx, state, internalID))
		assert.Len(t, state.Devices, 2)
	})

	t.Run("a recorded unencrypted stack needs no lookup", func(t *testing.T) {
		state := &models.VolumeAttachState{}
		state.NVMeSubsystemNQN = nqn
		state.NVMeNamespaceUUID = nsUUID
		state.BlockAttachInfo.Devices = models.BlockDeviceStack{
			{ID: nsUUID, Type: models.BlockDeviceDisk},
		}
		d := newDriver(withBlock(&discoverBlock{stack: cryptStack}), withNVMe(&mountNVMe{}))

		require.NoError(t, d.reconcileDeviceStack(ctx, state, internalID))
		assert.Equal(t, nsUUID, state.Devices[0].ID)
		assert.Len(t, state.Devices, 1)
	})

	t.Run("an empty stack is rebuilt from the host", func(t *testing.T) {
		state := luksState()
		d := newDriver(withBlock(&discoverBlock{stack: cryptStack}), withNVMe(&mountNVMe{}),
			withLUKS(&discoverLUKS{dev: luks.NewDeviceForTest("dm-0", "luks-trident_pvc_1", cryptUUID)}))

		require.NoError(t, d.reconcileDeviceStack(ctx, state, ""))

		require.Len(t, state.Devices, 2)
		assert.Equal(t, models.BlockDeviceCrypt, state.Devices[1].Type)
		assert.Equal(t, cryptUUID, state.Devices[1].ID)
	})

	t.Run("known namespace is kept when only crypt is missing", func(t *testing.T) {
		known := models.BlockDeviceInfo{ID: "recorded-ns", Type: models.BlockDeviceDisk, Name: "nvme9n9"}
		state := luksState(known)
		d := newDriver(withBlock(&discoverBlock{stack: cryptStack}), withNVMe(&mountNVMe{}),
			withLUKS(&discoverLUKS{dev: luks.NewDeviceForTest("dm-0", "luks-trident_pvc_1", cryptUUID)}))

		require.NoError(t, d.reconcileDeviceStack(ctx, state, ""))

		require.Len(t, state.Devices, 2)
		assert.Equal(t, known, state.Devices[0])
		assert.Equal(t, cryptUUID, state.Devices[1].ID)
		assert.Equal(t, nsUUID, state.Devices[1].Base)
	})

	t.Run("known layers stay when discover finds no crypt and internal ID fills it", func(t *testing.T) {
		known := models.BlockDeviceInfo{ID: "recorded-ns", Type: models.BlockDeviceDisk}
		state := luksState(known)
		d := newDriver(withBlock(&discoverBlock{stack: nsOnlyStack}), withNVMe(&mountNVMe{}),
			withLUKS(&discoverLUKS{dev: luks.NewDeviceForTest("dm-0", "luks-trident_pvc_1", cryptUUID)}))

		require.NoError(t, d.reconcileDeviceStack(ctx, state, internalID))

		require.Len(t, state.Devices, 2)
		assert.Equal(t, known, state.Devices[0])
		assert.Equal(t, cryptUUID, state.Devices[1].ID)
	})

	t.Run("an empty stack whose namespace is gone gains the leftover mapper by internal ID", func(t *testing.T) {
		state := luksState()
		d := newDriver(withBlock(&discoverBlock{}), withNVMe(&mountNVMe{deviceErr: tridenterrors.NotFoundError("gone")}),
			withLUKS(&discoverLUKS{dev: luks.NewDeviceForTest("dm-0", "luks-trident_pvc_1", cryptUUID)}))

		require.NoError(t, d.reconcileDeviceStack(ctx, state, internalID))

		require.Len(t, state.Devices, 1)
		assert.Equal(t, cryptUUID, state.Devices[0].ID)
		assert.Equal(t, nsUUID, state.Devices[0].Base)
	})

	t.Run("a volume that is not live keeps its state", func(t *testing.T) {
		known := models.BlockDeviceInfo{ID: "recorded-ns", Type: models.BlockDeviceDisk}
		state := luksState(known)
		d := newDriver(withBlock(&discoverBlock{}), withNVMe(&mountNVMe{deviceErr: tridenterrors.NotFoundError("gone")}),
			withLUKS(&discoverLUKS{err: tridenterrors.NotFoundError("gone")}))

		require.NoError(t, d.reconcileDeviceStack(ctx, state, ""))
		assert.Equal(t, models.BlockDeviceStack{known}, state.Devices)
	})
}
