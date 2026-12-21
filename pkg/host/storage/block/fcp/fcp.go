// Copyright 2026 NetApp, Inc. All Rights Reserved.

// Package fcp provides the Fibre Channel Protocol attachment Driver for the host storage stack.
// It orchestrates the full attach/detach lifecycle by composing transport-specific
// (FCP) and transport-agnostic (SCSI, multipath, LUKS, filesystem, device) services.
//
// The Driver itself contains no sysfs I/O or binary invocations.
// All host interactions flow through services -> adapters -> host.
//
// FCP differs from iSCSI in the ways that matter to this package:
//   - There is no software session lifecycle. The HBA manages fabric login; the driver
//     only observes remote ports via sysfs and never triggers a connect or logout.
//   - Target identity is a WWNN (hex string) rather than an IQN + portal IP set.
//   - Zoning replaces session establishment: the driver verifies fabric visibility
//     through fc_remote_ports before attempting any SCSI scan.
//   - The SCSI/multipath/LUKS/filesystem stack is otherwise identical to iSCSI.
package fcp

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/netapp/trident/config"
	adapterblock "github.com/netapp/trident/pkg/host/adapter/block"
	"github.com/netapp/trident/pkg/host/adapter/cryptsetup"
	adapterfcp "github.com/netapp/trident/pkg/host/adapter/fcp"
	adapterfs "github.com/netapp/trident/pkg/host/adapter/filesystem"
	adaptermpath "github.com/netapp/trident/pkg/host/adapter/multipath"
	adapterscsi "github.com/netapp/trident/pkg/host/adapter/scsi"
	"github.com/netapp/trident/pkg/host/service/block"
	"github.com/netapp/trident/pkg/host/service/fcp"
	"github.com/netapp/trident/pkg/host/service/filesystem"
	"github.com/netapp/trident/pkg/host/service/luks"
	"github.com/netapp/trident/pkg/host/service/mpath"
	"github.com/netapp/trident/pkg/host/service/scsi"
	"github.com/netapp/trident/pkg/host/storage"
	"github.com/netapp/trident/utils/errors"
	"github.com/netapp/trident/utils/limiter"
	"github.com/netapp/trident/utils/models"
	"github.com/netapp/trident/utils/osutils"
)

const msgFailedConstructor = "failed to construct FCP driver"

const gratuitousResizeTimeout = 30 * time.Second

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

type Driver struct {
	// driverContext is the frontend the Driver serves. Only CSI publishes sessionStore and self-heals them.
	driverContext config.DriverContext

	/** Locks & limiters */
	limiters map[string]limiter.Limiter

	/** Teardown failure windows */
	failedAtLock       sync.Mutex
	luksCloseFailedAt  map[string]time.Time
	mpathFlushFailedAt map[string]time.Time

	/** Transport & Device Domains */
	fcp        fcp.Service
	block      block.Service
	scsi       scsi.Service
	mpath      mpath.Service
	luks       luks.Service
	filesystem filesystem.Service
}

type Option func(*Driver)

func WithFCP(svc fcp.Service) Option               { return func(d *Driver) { d.fcp = svc } }
func WithSCSI(svc scsi.Service) Option             { return func(d *Driver) { d.scsi = svc } }
func WithMpath(svc mpath.Service) Option           { return func(d *Driver) { d.mpath = svc } }
func WithLUKS(svc luks.Service) Option             { return func(d *Driver) { d.luks = svc } }
func WithFilesystem(svc filesystem.Service) Option { return func(d *Driver) { d.filesystem = svc } }
func WithBlock(svc block.Service) Option           { return func(d *Driver) { d.block = svc } }

func withFCP(svc fcp.Service) Option               { return func(d *Driver) { d.fcp = svc } }
func withBlock(svc block.Service) Option           { return func(d *Driver) { d.block = svc } }
func withSCSI(svc scsi.Service) Option             { return func(d *Driver) { d.scsi = svc } }
func withMpath(svc mpath.Service) Option           { return func(d *Driver) { d.mpath = svc } }
func withLUKS(svc luks.Service) Option             { return func(d *Driver) { d.luks = svc } }
func withFilesystem(svc filesystem.Service) Option { return func(d *Driver) { d.filesystem = svc } }

// WithDriverContext sets the frontend the Driver serves; the default is CSI.
// A Docker attach publishes no session and leaves a failed attach as it is, since
// without sessions the Driver cannot tell whether other volumes use the subsystem.
func WithDriverContext(c config.DriverContext) Option { return func(d *Driver) { d.driverContext = c } }

// newDriver constructs a fresh Driver without touching the package-level singleton.
// Use this in tests that need an isolated, option-controlled instance.
func newDriver(opts ...Option) *Driver {
	d := &Driver{
		limiters:           make(map[string]limiter.Limiter),
		luksCloseFailedAt:  make(map[string]time.Time),
		mpathFlushFailedAt: make(map[string]time.Time),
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
func New(
	fcp fcp.Service, b block.Service,
	s scsi.Service, m mpath.Service,
	l luks.Service, f filesystem.Service,
	opts ...Option,
) *Driver {
	switch {
	case fcp == nil:
		panic(fmt.Sprintf("%s: nil FCP service", msgFailedConstructor))
	case b == nil:
		panic(fmt.Sprintf("%s: nil block service", msgFailedConstructor))
	case s == nil:
		panic(fmt.Sprintf("%s: nil SCSI service", msgFailedConstructor))
	case m == nil:
		panic(fmt.Sprintf("%s: nil mpath service", msgFailedConstructor))
	case l == nil:
		panic(fmt.Sprintf("%s: nil LUKS service", msgFailedConstructor))
	case f == nil:
		panic(fmt.Sprintf("%s: nil filesystem service", msgFailedConstructor))
	}
	structural := []Option{
		withFCP(fcp), withBlock(b),
		withSCSI(s), withMpath(m),
		withLUKS(l), withFilesystem(f),
	}
	return newDriver(append(structural, opts...)...)
}

// NewStandalone returns a Driver with stock services for a single host in Docker contexts.
func NewStandalone(c config.DriverContext) *Driver {
	// Eventually, the chroot prefix should be injected at startup.
	chrt := osutils.ChrootPathPrefix
	blockAdapter := adapterblock.NewDefault(adapterblock.WithChrootPrefix(chrt))
	return New(
		fcp.New(adapterfcp.NewDefault(adapterfcp.WithChrootPrefix(chrt))),
		block.New(blockAdapter),
		scsi.New(adapterscsi.NewDefault(adapterscsi.WithChrootPrefix(chrt)), blockAdapter),
		mpath.New(adaptermpath.NewDefault(), blockAdapter),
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

// PreChecks verifies that the host has the necessary services for FCP.
func (d *Driver) PreChecks(ctx context.Context) error {
	if err := d.mpath.PreChecks(ctx); err != nil {
		return err
	}
	return nil
}

// Register writes the host's initiator WWPN map on the node: each initiator port WWPN with the target
// port WWNNs it can see. An empty map (no associations) is recorded and is not an error. The node is
// unchanged on error. The error wraps ErrTransportNotLoaded when the host has no FC HBA or FC discovery
// is unsupported.
func (d *Driver) Register(ctx context.Context, n *models.Node) error {
	if n == nil {
		return fmt.Errorf("host node model is nil")
	}
	wwpnMap, err := d.fcp.InitiatorWWPNMap(ctx)
	if err != nil {
		if errors.Is(err, fcp.ErrTransportNotLoaded) {
			return fmt.Errorf("%w: %w", storage.ErrTransportNotLoaded, err)
		}
		return err
	}
	// Empty map (HBAs present but no initiator→target associations) is not a broken protocol;
	// match master: record the empty map and return nil so registration does not warn every cycle.
	n.HostWWPNMap = wwpnMap
	return nil
}

func (d *Driver) Graft(
	_ context.Context, _ *models.VolumeAttachState, _ *models.GraftAttachmentRequest,
) (*models.VolumeAttachState, error) {
	return nil, errors.UnsupportedError("graft volume attachment is not supported for FCP")
}

func (d *Driver) Prune(
	_ context.Context, _ *models.VolumeAttachState, _ *models.PruneAttachmentRequest,
) error {
	return errors.UnsupportedError("prune volume attachment is not supported for FCP")
}

func (d *Driver) Start(_ context.Context, _ *storage.HealConfig) error {
	return errors.UnsupportedError("self-healing is not supported")
}

func (d *Driver) Stop()                                                           { return }
func (d *Driver) Store(_ context.Context, _ string, _ *models.VolumeTrackingInfo) { return }
