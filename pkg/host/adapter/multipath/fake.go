// Copyright 2026 NetApp, Inc. All Rights Reserved.

//go:build linux

// The multipath adapter is purely command-based — it has no afero fs of its own;
// its real state is the device-mapper tree in /sys/block. That tree is
// cross-cutting substrate, so its write/remove primitives live on the shared
// host in the test package (test.WriteDMNode / test.RemoveDMByRef /
// test.DMSetupRemoveHandler). This fake routes the multipath/multipathd/dmsetup
// CLIs through the shared exec router into those primitives, which lets it tear
// down the same dm nodes the block fake stages WITHOUT importing block — no
// cross-adapter dependency in either direction.
//
// It is linux-tagged only to match the other adapter fakes; nothing here is
// platform-specific.

package multipath

import (
	"context"
	"strings"

	"github.com/spf13/afero"

	"github.com/netapp/trident/pkg/host/test"
)

// FakeAdapter is an in-memory multipath.Adapter for service- and driver-level
// tests. It embeds the real adapter wired to the shared *test.FakeHost exec
// router, and registers fake handlers for the multipath/multipathd CLIs.
//
// Removal verbs operate on the shared dm tree via the test-package primitives:
//
//   - Flush ("multipath -f <dev>") removes the dm node from /sys/block via
//     test.RemoveDMByRef, so a composed block fake's DeviceByDMUUID then reports
//     it gone — the dm minor-reuse coupling (S1/S2).
//   - RemoveDevice ("dmsetup remove <dev>") is served by test.DMSetupRemoveHandler,
//     the one shared dmsetup handler (block registers the same function, so
//     composing the two fakes is order-independent).
//
// Config/Resize/FailPath succeed without synthesizing state.
var _ Adapter = (*FakeAdapter)(nil)

type FakeAdapter struct {
	Adapter
	fh *test.FakeHost
}

// NewFake builds a multipath FakeAdapter over the shared host.
func NewFake(fh *test.FakeHost) *FakeAdapter {
	fa := &FakeAdapter{
		Adapter: New(fh),
		fh:      fh,
	}
	fa.registerHandlers()
	return fa
}

// FakeHost exposes the shared host so callers can compose multiple adapters
// over one substrate.
func (fa *FakeAdapter) FakeHost() *test.FakeHost { return fa.fh }

func (fa *FakeAdapter) registerHandlers() {
	fa.fh.OnExec(multipathCLI, handleMultipath)
	fa.fh.OnExec(multipathDMN, handleMultipathd)
	// RemoveDevice runs `dmsetup remove`. The shared dm-tree handler lives in the
	// test package; registering it here (block registers the same function) keeps
	// multipath self-contained while staying collision-free when composed.
	fa.fh.OnExec(dmsetupCLI, test.DMSetupRemoveHandler)
}

// fakeMultipathdConfig is a minimal non-empty config dump so Config() (which
// doubles as a multipathd liveness check) succeeds.
const fakeMultipathdConfig = "defaults {\n\tfind_multipaths yes\n}\n"

// handleMultipath serves the `multipath` CLI: -f (flush/remove) and -C (usable path check).
func handleMultipath(_ context.Context, fs afero.Fs, _ string, args []string) ([]byte, error) {
	if len(args) == 0 {
		return nil, &test.ExitError{Code: 1, Msg: "multipath: no arguments"}
	}
	switch args[0] {
	case "-f": // flush: remove the dm map from the shared substrate
		if len(args) < 2 {
			return nil, &test.ExitError{Code: 1, Msg: "multipath -f: device required"}
		}
		// A map that is still open (a stacked layer or a mount holds it) cannot be
		// flushed: multipath reports "map in use". The "in use" text classifies as
		// a FlushDeviceInUseError, which the service treats as a retryable busy
		// condition and polls until it clears or the caller's context expires.
		if n, ok := test.DMHolderCountByRef(fs, args[1]); ok && n > 0 {
			return []byte("multipath: map in use"),
				&test.ExitError{Code: 1, Msg: "multipath -f: map in use"}
		}
		// A ghost map (present but with no remaining paths/slaves) cannot be
		// flushed by multipath: the pre-check fails on every retry. The driver
		// falls back to a UUID-addressed dmsetup removal, which is serial-guarded.
		// The "Flush pre-check failed" text maps to a generic error (not "in
		// use"), so callers fail fast without polling.
		if n, ok := test.DMSlaveCountByRef(fs, args[1]); ok && n == 0 {
			return []byte("Flush pre-check failed for the device"),
				&test.ExitError{Code: 1, Msg: "multipath -f: flush pre-check failed"}
		}
		test.RemoveDMByRef(fs, args[1]) // already-gone flush is a success
		return nil, nil
	case "-C": // usable path check
		if len(args) < 2 {
			return nil, &test.ExitError{Code: 1, Msg: "multipath -C: device required"}
		}
		if n, ok := test.DMSlaveCountByRef(fs, args[1]); ok && n == 0 {
			return []byte("multipath: no usable paths found"),
				&test.ExitError{Code: 1, Msg: "multipath -C: no usable paths found"}
		}
		return nil, nil
	default:
		return nil, nil
	}
}

// handleMultipathd serves the `multipathd` CLI: `show config` plus the
// single-argv `-kresize map <m>` / `-kfail path <d>` forms.
func handleMultipathd(_ context.Context, _ afero.Fs, _ string, args []string) ([]byte, error) {
	if len(args) == 0 {
		return nil, &test.ExitError{Code: 1, Msg: "multipathd: no arguments"}
	}
	if args[0] == "show" && len(args) > 1 && args[1] == "config" {
		return []byte(fakeMultipathdConfig), nil
	}
	switch {
	case strings.HasPrefix(args[0], "-kresize"): // resize map <m>
		return nil, nil
	case strings.HasPrefix(args[0], "-kfail"): // fail path <d>
		return nil, nil
	default:
		return nil, nil
	}
}
