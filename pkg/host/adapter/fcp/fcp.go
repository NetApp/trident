// Copyright 2026 NetApp, Inc. All Rights Reserved.

// Package fcp provides a platform-agnostic adapter for Fibre Channel transport
// facts: the remote (target) ports the host's FC HBAs can see. Platform-specific
// mechanisms are implemented in _<GOOS>.go files behind the Adapter interface.
package fcp

import (
	"context"
	"fmt"

	"github.com/spf13/afero"
)

const msgFailedConstructor = "failed to construct FCP adapter"

// Adapter defines the Fibre Channel host transport API.
type Adapter interface {
	// RemotePorts returns every FC remote port the host can see, across all HBAs.
	// Implementations may drop individual unreadable remote ports and log them
	// rather than failing the whole call. It fails when the FC remote port class
	// cannot be read, for example when no FC HBA driver is loaded.
	RemotePorts(ctx context.Context) ([]*RemotePort, error)

	// RemotePortsByWWNN returns the remote ports whose node name (WWNN)
	// matches wwnn. The comparison ignores a 0x prefix, colons, leading zeros
	// and case, so "0x500a09800000abcd" and "50:0a:09:80:00:00:ab:cd" match.
	// It returns an empty slice, not an error, when nothing matches. An empty wwnn
	// is an error, so it can never match a port whose name the kernel reports as unknown (0x0).
	RemotePortsByWWNN(ctx context.Context, wwnn string) ([]*RemotePort, error)

	// InitiatorPortNames returns the WWPN for each FC HBA port on this host,
	// keyed by host name (e.g. "host11" → "0x50014380242c2b7d").
	InitiatorPortNames(ctx context.Context) (map[string]string, error)
}

type adapter struct {
	chrt string
	fs   afero.Fs
}

type Option func(*adapter)

func WithChrootPrefix(rootPrefix string) Option { return func(a *adapter) { a.chrt = rootPrefix } }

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
