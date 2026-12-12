// Copyright 2026 NetApp, Inc. All Rights Reserved.

// Package nvme provides the NVMe attachment Driver for the host storage stack.
// This driver should facilitate all network and device protocol attachment logic for NVMe.
// It orchestrates the full attach/detach lifecycle by composing transport-specific
// (NVMe) and transport-agnostic (LUKS, filesystem, device) services.
//
// The Driver itself contains no sysfs I/O or binary invocations.
// All host interactions flow through services -> adapters -> host.
//
// NVMe differs from iSCSI in the ways that matter to this package:
//   - There is no multipath dm layer. The kernel's native NVMe multipath presents one
//     namespace head device (/dev/nvmeXnY) for all paths, so the device stack is
//     [disk, crypt?] and path health is a transport concern, not a block concern.
//   - Subsystems are shared by many namespaces. Disconnecting a subsystem tears down
//     every namespace on it, so "is this the last namespace" is a safety decision.
//   - Paths are connected with ctrl-loss-tmo=-1, so a dead path is never reaped by the kernel.
//   - A LUKS mapper can outlive its namespace and paths (orphaned/stale mapper).
package nvme

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/netapp/trident/config"
	adapterblock "github.com/netapp/trident/pkg/host/adapter/block"
	"github.com/netapp/trident/pkg/host/adapter/cryptsetup"
	adapterfs "github.com/netapp/trident/pkg/host/adapter/filesystem"
	adapternvme "github.com/netapp/trident/pkg/host/adapter/nvme"
	"github.com/netapp/trident/pkg/host/service/block"
	"github.com/netapp/trident/pkg/host/service/filesystem"
	"github.com/netapp/trident/pkg/host/service/luks"
	"github.com/netapp/trident/pkg/host/service/nvme"
	"github.com/netapp/trident/pkg/host/storage"
	tridenterrors "github.com/netapp/trident/utils/errors"
	"github.com/netapp/trident/utils/limiter"
	"github.com/netapp/trident/utils/models"
	"github.com/netapp/trident/utils/osutils"
)

const msgFailedConstructor = "failed to construct NVMe driver"

const (
	attachKey  = "attach"
	attachOps  = 5
	detachKey  = "detach"
	detachOps  = 10
	mountKey   = "mount"
	mountOps   = 10
	unmountKey = "unmount"
	unmountOps = 10
	expandKey  = "expand"
	expandOps  = 10
	graftKey   = "graft"
	graftOps   = 10
	pruneKey   = "prune"
	pruneOps   = 10
)

var _ storage.Protocol = (*Driver)(nil)

// Driver holds the host's published NVMe sessions and the self-healing loop over them, so one Driver must be
// shared by every caller on the host.
type Driver struct {
	// driverContext is the frontend the Driver serves. Only CSI publishes sessionStore and self-heals them.
	driverContext config.DriverContext

	/** Locks & limiters */
	limiters     map[string]limiter.Limiter
	waitLock     *storage.CountingRWMutex // waitLock counts the current operations waiting for a lock.
	healLock     sync.Mutex               // healLock ensures Start() and Stop() can safely be called multiple times.
	stopHeal     context.CancelFunc       // stopHeal acts as a channel so Stop() can kill the healing loop in Start().
	sessionLock  sync.RWMutex             // sessionLock synchronizes access to sessionStore state.
	sessionStore Sessions                 // sessionStore tracks the attached session state.

	/** Transport & Device Domains */
	nvme       nvme.Service
	block      block.Service
	luks       luks.Service
	filesystem filesystem.Service

	/** Detach retry windows: when a LUKS close (by dm UUID) and a flush (by namespace UUID) first failed. */
	failuresLock      sync.Mutex
	luksCloseFailedAt map[string]time.Time
	nvmeFlushFailedAt map[string]time.Time
}

type Option func(*Driver)

func withBlock(svc block.Service) Option           { return func(d *Driver) { d.block = svc } }
func withNVMe(svc nvme.Service) Option             { return func(d *Driver) { d.nvme = svc } }
func withLUKS(svc luks.Service) Option             { return func(d *Driver) { d.luks = svc } }
func withFilesystem(svc filesystem.Service) Option { return func(d *Driver) { d.filesystem = svc } }

// WithDriverContext sets the frontend the Driver serves; the default is CSI.
// Docker has no self-healing: a Docker attach publishes no session and leaves a failed attach as it is, since
// without sessions the Driver cannot tell whether other volumes use the subsystem.
func WithDriverContext(c config.DriverContext) Option { return func(d *Driver) { d.driverContext = c } }

// newDriver allocates a fresh Driver without validating its services.
// Use this in tests that need isolated instances with per-test service fakes.
func newDriver(opts ...Option) *Driver {
	d := &Driver{
		driverContext:     config.ContextCSI,
		limiters:          make(map[string]limiter.Limiter),
		waitLock:          storage.NewCountingRWMutex(),
		sessionLock:       sync.RWMutex{},
		failuresLock:      sync.Mutex{},
		luksCloseFailedAt: make(map[string]time.Time),
		nvmeFlushFailedAt: make(map[string]time.Time),
	}
	for _, opt := range opts {
		opt(d)
	}
	limiterSizes := map[string]int{
		attachKey:  attachOps,
		detachKey:  detachOps,
		mountKey:   mountOps,
		unmountKey: unmountOps,
		expandKey:  expandOps,
		graftKey:   graftOps,
		pruneKey:   pruneOps,
	}

	ctx := context.Background()
	sharedMap := make(map[string]limiter.Limiter, len(limiterSizes))
	for name, size := range limiterSizes {
		l, err := limiter.New(ctx, name, limiter.TypeSemaphoreN, limiter.WithSemaphoreNSize(ctx, size))
		if err != nil {
			panic(fmt.Sprintf("failed to initialize limiter for %s: %v", name, err))
		}
		sharedMap[name] = l
	}
	d.limiters = sharedMap
	return d
}

// New requires all structural dependencies for the Driver.
// If any required dependency is nil, the constructor panics.
func New(n nvme.Service, b block.Service, l luks.Service, f filesystem.Service, opts ...Option) *Driver {
	switch {
	case n == nil:
		panic(fmt.Sprintf("%s: nil NVMe service", msgFailedConstructor))
	case b == nil:
		panic(fmt.Sprintf("%s: nil block service", msgFailedConstructor))
	case l == nil:
		panic(fmt.Sprintf("%s: nil LUKS service", msgFailedConstructor))
	case f == nil:
		panic(fmt.Sprintf("%s: nil filesystem service", msgFailedConstructor))
	}
	structural := []Option{withNVMe(n), withBlock(b), withLUKS(l), withFilesystem(f)}
	return newDriver(append(structural, opts...)...)
}

// NewStandalone returns a Driver with stock services for a single host in Docker contexts.
func NewStandalone(c config.DriverContext) *Driver {
	// Eventually, the chroot prefix should be injected at startup.
	// But until the other protocol drivers arrive, leave this here as a workaround for Docker.
	chrt := osutils.ChrootPathPrefix
	blockAdapter := adapterblock.NewDefault(adapterblock.WithChrootPrefix(chrt))
	return New(
		nvme.New(adapternvme.NewDefault(adapternvme.WithChrootPrefix(chrt)), blockAdapter),
		block.New(blockAdapter),
		luks.New(cryptsetup.NewDefault(), blockAdapter, luks.NewNoopHelper()),
		filesystem.New(adapterfs.NewDefault()),
		WithDriverContext(c),
	)
}

func (d *Driver) acquireLimiter(ctx context.Context, key string) (release func(), err error) {
	l, ok := d.limiters[key]
	if !ok || l == nil {
		return func() {}, nil
	}
	if err = l.Wait(ctx); err != nil {
		return func() {}, err
	}
	return func() { l.Release(ctx) }, nil
}

// PreChecks verifies that the host has nvme-cli and the NVMe/TCP transport. A missing transport is returned
// wrapping storage.ErrTransportNotLoaded.
func (d *Driver) PreChecks(ctx context.Context) error {
	if err := d.nvme.PreChecks(ctx); err != nil {
		if errors.Is(err, nvme.ErrTransportNotLoaded) {
			return fmt.Errorf("%w: %w", storage.ErrTransportNotLoaded, err)
		}
		return err
	}
	return nil
}

// Register returns a service registrar for this protocol.
func (d *Driver) Register(ctx context.Context, n *models.Node) error {
	if n == nil {
		return fmt.Errorf("host node model is nil")
	}
	nqn, err := d.nvme.HostNQN(ctx)
	if err != nil {
		return err
	}
	// No host NQN means we can't use NVMe on this host.
	if nqn == "" {
		return storage.ErrBrokenProtocol
	}
	n.NQN = nqn // Write the protocol details on this host
	return nil
}

// mapperByInternalID returns the crypt layer of the open LUKS mapper for a volume's internal ID, or nil
// if no such mapper is open. It finds a mapper that outlived its namespace, which Discover cannot reach.
func (d *Driver) mapperByInternalID(ctx context.Context, internalID string) (*models.BlockDeviceInfo, error) {
	dev, err := d.luks.DeviceByInternalID(ctx, internalID)
	if err != nil {
		if tridenterrors.IsNotFoundError(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to look up LUKS mapper: %w", err)
	}
	return new(dev.Info()), nil
}

// luksVolume returns the LUKS service's view of a volume: its name keys the lock and passphrase records, and its
// internal ID names the mapper when no dm UUID is known.
func luksVolume(volumeID, internalID string, access config.AccessMode) luks.VolumeInfo {
	return luks.VolumeInfo{Name: volumeID, UUID: internalID, Access: access}
}
