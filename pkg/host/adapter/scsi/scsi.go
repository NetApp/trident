// Copyright 2026 NetApp, Inc. All Rights Reserved.

// Package scsi reads provides an API for managing SCSI devices on a host.
package scsi

import (
	"context"
	"fmt"

	"github.com/spf13/afero"
)

const (
	msgFailedConstructor = "failed to construct SCSI adapter"
	ScanWildCard         = scanWildcard
)

// Adapter defines how to interact with SCSI devices on the system.
// It provides methods to list hosts, addresses, devices, and perform scans and deletions.
// It does not provide higher-level protocol-specifics and knows nothing about transport
// protocols like iSCSI, Fibre Channel, etc.
type Adapter interface {
	// ScanByAddress initiates a SCSI bus rescan on a host for a specific LUN across all channels and targets.
	ScanByAddress(ctx context.Context, host, channel, target, lun int) error // Channel=0, Target=0 stays in adapter

	// ScanAll initiates a SCSI bus rescan on a host for all channels, targets and LUNs.
	ScanAll(ctx context.Context, host int) error

	// Hosts returns a list of SCSI host numbers present on the system.
	Hosts(ctx context.Context) ([]int, error)

	// AddressesForHost returns a list of SCSI device addresses for a given host.
	AddressesForHost(ctx context.Context, host int) ([]Address, error)

	// DevicesByWWID queries the host for all SCSI devices that
	// have a matching WWID. It does not consider SCSI hosts or
	// higher level transport (e.g. this is iSCSI and FCP agnostic).
	DevicesByWWID(ctx context.Context, wwid string) ([]*Device, error)

	// DeviceByAddress returns a SCSI device by SCSI (H:C:T:L) address.
	DeviceByAddress(ctx context.Context, host int, channel int, target int, lun int) (*Device, error)

	// DeviceRescan triggers a SCSI rescan for the specified SCSI (H:C:T:L) address.
	DeviceRescan(ctx context.Context, host int, channel int, target int, lun int) error

	// DeviceRemove removes the SCSI device corresponding to the specified address from the system.
	DeviceRemove(ctx context.Context, host int, channel int, target int, lun int) error

	// UnitSerialForAddress returns the unit serial number under vpd_pg80 for a given SCSI address.
	UnitSerialForAddress(ctx context.Context, host int, channel int, target int, lun int) (string, error)
}

// adapter is a concrete implementation of the Adapter interface.
type adapter struct {
	chrt string
	fs   afero.Fs
}

type Option func(*adapter)

func WithChrootPrefix(rootPrefix string) Option { return func(c *adapter) { c.chrt = rootPrefix } }

func newAdapter(fs afero.Fs, opts ...Option) *adapter {
	a := &adapter{fs: fs}
	for _, opt := range opts {
		opt(a)
	}
	return a
}

// NewDefault initializes an Adapter with stock default values
// and accepts options for testing and certain driver contexts.
func NewDefault(opts ...Option) Adapter {
	return newAdapter(afero.NewOsFs(), opts...)
}

// New requires all structural dependencies for the Adapter.
// If any required dependency is nil, the constructor panics.
func New(fs afero.Fs, opts ...Option) Adapter {
	if fs == nil {
		panic(fmt.Sprintf("%s: nil filesystem", msgFailedConstructor))
	}
	return newAdapter(fs, opts...)
}
