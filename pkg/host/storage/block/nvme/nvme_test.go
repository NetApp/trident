// Copyright 2026 NetApp, Inc. All Rights Reserved.

package nvme

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netapp/trident/config"
	"github.com/netapp/trident/pkg/host/service/block"
	"github.com/netapp/trident/pkg/host/service/filesystem"
	"github.com/netapp/trident/pkg/host/service/luks"
	"github.com/netapp/trident/pkg/host/service/nvme"
	"github.com/netapp/trident/pkg/host/storage"
	tridenterrors "github.com/netapp/trident/utils/errors"
	"github.com/netapp/trident/utils/models"
)

type mapperLUKS struct {
	luks.Service
	internalID string
	dev        *luks.Device
	err        error
}

func (l *mapperLUKS) DeviceByInternalID(_ context.Context, internalID string) (*luks.Device, error) {
	l.internalID = internalID
	return l.dev, l.err
}

func TestMapperByInternalID(t *testing.T) {
	t.Run("found", func(t *testing.T) {
		l := &mapperLUKS{dev: luks.NewDeviceForTest("dm-0", "luks-trident_pvc_1", "CRYPT-LUKS2-x")}

		info, err := newDriver(withLUKS(l)).mapperByInternalID(context.Background(), "trident_pvc_1")

		require.NoError(t, err)
		assert.Equal(t, "trident_pvc_1", l.internalID)
		assert.Equal(t,
			&models.BlockDeviceInfo{ID: "CRYPT-LUKS2-x", Type: models.BlockDeviceCrypt, Name: "luks-trident_pvc_1"}, info)
	})

	t.Run("not found", func(t *testing.T) {
		l := &mapperLUKS{err: tridenterrors.NotFoundError("gone")}

		info, err := newDriver(withLUKS(l)).mapperByInternalID(context.Background(), "trident_pvc_1")

		require.NoError(t, err)
		assert.Nil(t, info)
	})

	t.Run("lookup failure", func(t *testing.T) {
		lookupErr := errors.New("sysfs unreadable")

		info, err := newDriver(withLUKS(&mapperLUKS{err: lookupErr})).mapperByInternalID(context.Background(), "trident_pvc_1")

		assert.ErrorIs(t, err, lookupErr)
		assert.Nil(t, info)
	})
}

type preCheckNVMe struct {
	nvme.Service
	err error
}

func (n preCheckNVMe) PreChecks(context.Context) error { return n.err }

func TestPreChecks(t *testing.T) {
	ctx := context.Background()

	assert.NoError(t, newDriver(withNVMe(preCheckNVMe{})).PreChecks(ctx))

	err := newDriver(withNVMe(preCheckNVMe{err: nvme.ErrTransportNotLoaded})).PreChecks(ctx)
	assert.ErrorIs(t, err, storage.ErrTransportNotLoaded, "the caller sees an inactive protocol")
	assert.ErrorIs(t, err, nvme.ErrTransportNotLoaded)

	cliErr := errors.New("nvme-cli not found")
	err = newDriver(withNVMe(preCheckNVMe{err: cliErr})).PreChecks(ctx)
	assert.Same(t, cliErr, err)
}

// hostNQNService answers only HostNQN. Any other Service method panics on the nil embedded interface.
type hostNQNService struct {
	nvme.Service

	nqn string
	err error
}

func (h hostNQNService) HostNQN(context.Context) (string, error) { return h.nqn, h.err }

func TestDriver_RegisterNode(t *testing.T) {
	ctx := context.Background()

	t.Run("writes the host NQN on the node", func(t *testing.T) {
		d := newDriver(withNVMe(hostNQNService{nqn: "nqn.host"}))
		node := &models.Node{Name: "node1", IQN: "iqn.keep"}

		assert.NoError(t, d.Register(ctx, node))

		assert.Equal(t, "nqn.host", node.NQN)
		assert.Equal(t, "node1", node.Name, "Register writes only the protocol's own fields")
		assert.Equal(t, "iqn.keep", node.IQN)
	})

	t.Run("a nil node is rejected", func(t *testing.T) {
		d := newDriver(withNVMe(hostNQNService{nqn: "nqn.host"}))

		assert.Error(t, d.Register(ctx, nil))
	})

	t.Run("a host NQN error is returned and the node is unchanged", func(t *testing.T) {
		nqnErr := errors.New("nvme config unreadable")
		d := newDriver(withNVMe(hostNQNService{err: nqnErr}))
		node := &models.Node{NQN: "nqn.previous"}

		assert.ErrorIs(t, d.Register(ctx, node), nqnErr)

		assert.Equal(t, "nqn.previous", node.NQN)
	})

	t.Run("an empty host NQN is a broken protocol and the node is unchanged", func(t *testing.T) {
		d := newDriver(withNVMe(hostNQNService{nqn: ""}))
		node := &models.Node{NQN: "nqn.previous"}

		assert.ErrorIs(t, d.Register(ctx, node), storage.ErrBrokenProtocol)

		assert.Equal(t, "nqn.previous", node.NQN)
	})
}

type (
	nvmeSvc  struct{ nvme.Service }
	blockSvc struct{ block.Service }
	luksSvc  struct{ luks.Service }
	fsSvc    struct{ filesystem.Service }
)

func TestNew(t *testing.T) {
	n, b, l, f := nvmeSvc{}, blockSvc{}, luksSvc{}, fsSvc{}

	t.Run("panics on a nil service", func(t *testing.T) {
		assert.PanicsWithValue(t, msgFailedConstructor+": nil NVMe service", func() { New(nil, b, l, f) })
		assert.PanicsWithValue(t, msgFailedConstructor+": nil block service", func() { New(n, nil, l, f) })
		assert.PanicsWithValue(t, msgFailedConstructor+": nil LUKS service", func() { New(n, b, nil, f) })
		assert.PanicsWithValue(t, msgFailedConstructor+": nil filesystem service", func() { New(n, b, l, nil) })
	})

	t.Run("wires the services and defaults to the CSI context", func(t *testing.T) {
		d := New(n, b, l, f)

		assert.Equal(t, n, d.nvme)
		assert.Equal(t, b, d.block)
		assert.Equal(t, l, d.luks)
		assert.Equal(t, f, d.filesystem)
		assert.Equal(t, config.ContextCSI, d.driverContext)
		assert.NotEmpty(t, d.limiters)
	})

	t.Run("applies options", func(t *testing.T) {
		d := New(n, b, l, f, WithDriverContext(config.ContextDocker))

		assert.Equal(t, config.ContextDocker, d.driverContext)
	})
}
