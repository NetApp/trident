// Copyright 2026 NetApp, Inc. All Rights Reserved.

// Package multipath provides an API for managing multipath devices on a host.
package multipath

import (
	"context"
	"fmt"

	tridentexec "github.com/netapp/trident/utils/exec"
)

const msgFailedConstructor = "failed to construct multipath adapter"

// Adapter defines an interface for initiating multipath operations.
type Adapter interface {
	// Config retrieves the running multipathd configuration by running
	// "multipathd show config".  If multipathd is not running the call will
	// fail, so this doubles as a liveness check.
	Config(ctx context.Context) (string, error)

	// Flush runs "multipath -f <mapID>", which flushes and removes the map.
	// With multipathd, mapID may be:
	//   - WWID (preferred): suffix of dm/uuid after "mpath-" (e.g. uuid "mpath-3600a0980…" → "3600a0980…")
	//   - map alias (dm/name): e.g. WWID-as-name (ONTAP) or "mpatha" (friendly names)
	//   - dm node: "dm-0" or "/dev/dm-0" (volatile under concurrent stage/unstage; avoid)
	// Do not pass the DM UUID ("mpath-<WWID>"); that is not a valid -f key.
	Flush(ctx context.Context, mapID string) (string, error)

	// Check runs "multipath -C <devicePath>" and returns nil if the map has a path that is up and active.
	// Output of "no usable paths found" returns a NoUsablePathsError; any other failure returns the error.
	Check(ctx context.Context, devicePath string) error

	// Resize issues "multipathd resize map <map name>" which causes the daemon to
	// re-read path sizes and update the device-mapper table. All underlying paths
	// should be rescanned to their new size before calling this; otherwise the map
	// may resize to the smallest path size rather than the expected target.
	Resize(ctx context.Context, mapperName string) error

	// FailPath issues "multipathd fail path <block device>", which marks the path as failed so multipathd
	// fails I/O over to the remaining paths before the device is removed.
	// blockDevice is the bare sysfs block device name (e.g. "sda", not "/dev/sda").
	FailPath(ctx context.Context, deviceName string) error

	// RemoveDevice issues "dmsetup remove <devicePath>" to forcibly remove an orphaned dm device.
	// Use only when the device has no active slaves (ghost device). The caller must verify safety
	// gates (no slaves, correct UUID prefix, serial match) before calling this.
	RemoveDevice(ctx context.Context, devicePath string) error
}

type adapter struct {
	cmd tridentexec.Command
}

type Option func(*adapter)

func newAdapter(cmd tridentexec.Command, opts ...Option) *adapter {
	a := &adapter{cmd: cmd}
	for _, opt := range opts {
		opt(a)
	}
	return a
}

// NewDefault initializes an Adapter with stock default values
// and accepts options for testing and certain driver contexts.
func NewDefault(opts ...Option) Adapter {
	return newAdapter(tridentexec.NewCommand(), opts...)
}

// New requires all structural dependencies for the Adapter.
// If any required dependency is nil, the constructor panics.
func New(cmd tridentexec.Command, opts ...Option) Adapter {
	if cmd == nil {
		panic(fmt.Sprintf("%s: nil command", msgFailedConstructor))
	}
	return newAdapter(cmd, opts...)
}
