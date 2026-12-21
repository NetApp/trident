// Copyright 2026 NetApp, Inc. All Rights Reserved.

// Package fcp provides the Fibre Channel Protocol transport service layer.
// It owns the FCP transport facts: zoning visibility and SCSI path resolution.
// Session lifecycle is absent — the HBA manages fabric login and logout; this
// service only observes the result through sysfs.
//
// The driver calls EnsureZoning before scanning, then PathsForTarget to get
// the (host, target) pairs it passes to service/scsi.EnsureDevices. The SCSI,
// multipath, LUKS, and filesystem layers are reused unchanged from the iSCSI
// driver path; only this transport layer differs.
package fcp

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	. "github.com/netapp/trident/logging"
	fcpadapter "github.com/netapp/trident/pkg/host/adapter/fcp"
	tridenterrors "github.com/netapp/trident/utils/errors"
)

const (
	msgFailedConstructor = "failed to construct FCP service"

	// zoningPollInterval is how often EnsureZoning re-checks remote ports.
	zoningPollInterval = 1 * time.Second

	// zoningPollTimeout is the default maximum time EnsureZoning waits when
	// the context carries no deadline.
	zoningPollTimeout = 20 * time.Second
)

// Sentinel errors. Callers can use errors.Is to distinguish them.
var (
	// ErrNoZonedPorts is returned by EnsureZoning when no remote port for the
	// target is Online after the wait.
	ErrNoZonedPorts = errors.New("no zoned ports found")

	// ErrNoHosts is returned by PathsForTarget when no remote port matches the
	// WWNN. Wrapped with the WWNN.
	ErrNoHosts = errors.New("no FCP hosts found for target")

	// ErrNoTargetIDs is returned by PathsForTarget when ports match the WWNN
	// but none has been assigned a SCSI target number (all have target_id == -1).
	// This state is transient: the kernel assigns a number at FCP target login.
	ErrNoTargetIDs = errors.New("no FCP target IDs found for target")

	ErrTransportNotLoaded = errors.New("FCP initiator discovery is unavailable")
)

// Path is a SCSI path produced from an FC remote port: the SCSI host number
// of the HBA and the SCSI target ID assigned to the remote port by the kernel.
// Channel is always a wildcard for FCP and is not stored. Path satisfies
// service/scsi.Path implicitly (Host() int, Target() int).
type Path struct {
	host   int
	target int
}

func (p Path) Host() int   { return p.host }
func (p Path) Target() int { return p.target }

// Service defines the FCP transport service API.
type Service interface {
	// EnsureZoning polls until at least one remote port for the target WWNN
	// is Online with a SCSI target number.
	//
	// Returns ErrNoZonedPorts when the wait ends without an Online port.
	// Returns the adapter read error immediately when the FC remote port class
	// cannot be read (no HBA driver loaded).
	// Returns immediately on an unusable WWNN (ErrEmptyWWNN) or UnsupportedError.
	EnsureZoning(ctx context.Context, wwnn string) error

	// PathsForTarget returns the SCSI paths ((host, target) pairs) from every
	// FC remote port whose WWNN matches wwnn, in any port state, that has been
	// assigned a SCSI target number (scsi_target_id >= 0). Results are sorted
	// by host then target and deduplicated. One sysfs read; does not wait.
	// Returns ErrNoHosts when no port matches the WWNN.
	// Returns ErrNoTargetIDs when ports match but none has a target number.
	PathsForTarget(ctx context.Context, wwnn string) ([]Path, error)

	// InitiatorWWPNMap returns a map of this host's initiator port WWPN to the
	// target port WWNNs it can see, for node registration.
	InitiatorWWPNMap(ctx context.Context) (map[string][]string, error)
}

type service struct {
	fcp fcpadapter.Adapter
}

type Option func(*service)

// New requires all structural dependencies for the Service.
// If any required dependency is nil, the constructor panics.
func New(fcp fcpadapter.Adapter, opts ...Option) Service {
	if fcp == nil {
		panic(fmt.Sprintf("%s: nil FCP adapter", msgFailedConstructor))
	}
	s := &service{fcp: fcp}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// EnsureZoning polls fc_remote_ports until at least one port for the target WWNN
// is Online with a SCSI target number.
//
// Errors that polling cannot fix are returned immediately:
//   - unusable WWNN (ErrEmptyWWNN from the adapter: "", whitespace, "0x", ":")
//   - UnsupportedError (non-linux host with no FC HBA support)
//
// All other errors (including a missing FC class dir) are observed on every
// tick and returned as-is when the wait expires so the caller can retry attach.
func (s *service) EnsureZoning(ctx context.Context, wwnn string) error {
	fields := LogFields{"wwnn": wwnn}
	Logc(ctx).WithFields(fields).Debug(">>>> fcp.EnsureZoning")
	defer Logc(ctx).WithFields(fields).Debug("<<<< fcp.EnsureZoning")

	// Apply a default deadline when the caller did not set one.
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, zoningPollTimeout)
		defer cancel()
	}

	ticker := time.NewTicker(zoningPollInterval)
	defer ticker.Stop()

	var lastErr error
	check := func() (bool, error) {
		ports, err := s.fcp.RemotePortsByWWNN(ctx, wwnn)
		if err != nil {
			if isNonRetryable(err) {
				return false, err
			}
			lastErr = err
			return false, nil
		}
		for _, p := range ports {
			if p.State().IsOnline() && p.Target() >= 0 {
				return true, nil
			}
		}
		lastErr = ErrNoZonedPorts
		return false, nil
	}

	// Run once immediately before the first tick.
	if zoned, err := check(); err != nil {
		return err
	} else if zoned {
		Logc(ctx).WithFields(fields).Debug("FC zoning confirmed.")
		return nil
	}

	// FCP setups are static; the polling here is in the case where we
	// attach during a temporary zoning loss. The kernel FC transport
	// might still be completing PLOGI in the background.
	// In most cases, this will check once then return immediately.
	for {
		select {
		case <-ctx.Done():
			if lastErr != nil {
				return lastErr
			}
			return ErrNoZonedPorts
		case <-ticker.C:
			if zoned, err := check(); err != nil {
				return err
			} else if zoned {
				Logc(ctx).WithFields(fields).Debug("FC zoning confirmed.")
				return nil
			}
		}
	}
}

// isNonRetryable reports whether err should cause EnsureZoning to return
// immediately rather than continue polling. Polling cannot fix:
//   - an unusable WWNN (empty, all-zero, or un-normalizable)
//   - no FC HBA driver loaded on this node
//   - an unsupported platform (darwin, windows)
func isNonRetryable(err error) bool {
	return errors.Is(err, fcpadapter.ErrEmptyWWNN) ||
		errors.Is(err, fcpadapter.ErrFCClassUnavailable) ||
		tridenterrors.IsUnsupportedError(err)
}

// IsNonRetryable reports whether a PathsForTarget error is permanent and cannot
// be resolved by retrying: missing HBA driver, unsupported platform, or
// empty/zero WWNN. Callers (e.g. detach) use this to escalate to force detach.
func IsNonRetryable(err error) bool { return isNonRetryable(err) }

// PathsForTarget returns the deduplicated, sorted (host, target) pairs of every
// FC remote port matching wwnn that has a valid SCSI target number. It does not
// wait: callers that need a live result (e.g. Discover, Detach) call it once,
// and callers that poll (e.g. the attach loop) call it on each attempt so a
// target number assigned after zoning passes is picked up.
//
// Port state is not filtered: a Blocked or Offline port keeps its SCSI target
// number and its devices. The driver relies on service/scsi to determine whether
// those devices are healthy.
func (s *service) PathsForTarget(ctx context.Context, wwnn string) ([]Path, error) {
	fields := LogFields{"wwnn": wwnn}
	Logc(ctx).WithFields(fields).Debug(">>>> fcp.PathsForTarget")
	defer Logc(ctx).WithFields(fields).Debug("<<<< fcp.PathsForTarget")

	ports, err := s.fcp.RemotePortsByWWNN(ctx, wwnn)
	if err != nil {
		return nil, fmt.Errorf("no FCP hosts found for target %s: %w", wwnn, err)
	}
	if len(ports) == 0 {
		return nil, fmt.Errorf("%w %s", ErrNoHosts, wwnn)
	}

	type key struct{ host, target int }
	seen := make(map[key]struct{}, len(ports))
	paths := make([]Path, 0, len(ports))

	for _, p := range ports {
		t := p.Target()
		if t < 0 {
			// Port has no SCSI target number yet; skip it.
			continue
		}
		k := key{host: p.Host(), target: t}
		if _, ok := seen[k]; ok {
			continue
		}
		seen[k] = struct{}{}
		paths = append(paths, Path{host: p.Host(), target: t})
	}

	if len(paths) == 0 {
		return nil, fmt.Errorf("%w %s", ErrNoTargetIDs, wwnn)
	}

	sort.Slice(paths, func(i, j int) bool {
		if paths[i].host != paths[j].host {
			return paths[i].host < paths[j].host
		}
		return paths[i].target < paths[j].target
	})

	Logc(ctx).WithFields(LogFields{
		"wwnn":  wwnn,
		"paths": paths,
	}).Debug("Found SCSI paths for FCP target.")
	return paths, nil
}

// InitiatorWWPNMap returns a map of this host's initiator port WWPN to the target
// port WWNNs visible through that HBA port, for use in node registration.
func (s *service) InitiatorWWPNMap(ctx context.Context) (map[string][]string, error) {
	Logc(ctx).Debug(">>>> fcp.InitiatorWWPNMap")
	defer Logc(ctx).Debug("<<<< fcp.InitiatorWWPNMap")

	// Step 1: read each HBA port's own WWPN from /sys/class/fc_host/host*/port_name.
	initiatorPorts, err := s.fcp.InitiatorPortNames(ctx)
	if err != nil {
		if errors.Is(err, fcpadapter.ErrFCClassUnavailable) || tridenterrors.IsUnsupportedError(err) {
			err = fmt.Errorf("%w: %w", ErrTransportNotLoaded, err)
		}
		return nil, fmt.Errorf("could not read FC initiator port names: %w", err)
	}

	// Step 2: read all visible remote ports.
	remotePorts, err := s.fcp.RemotePorts(ctx)
	if err != nil {
		return nil, fmt.Errorf("could not read FC remote ports: %w", err)
	}

	// Index target WWNNs by host number for O(n) correlation.
	// Skip remote ports with node_name == 0x0: these are uninitialized ports, not real targets.
	targetsByHost := make(map[int][]string, len(remotePorts))
	for _, rp := range remotePorts {
		if rp.WWNN() == "0x0" {
			continue
		}
		targetsByHost[rp.Host()] = append(targetsByHost[rp.Host()], rp.WWNN())
	}

	result := make(map[string][]string, len(initiatorPorts))
	for hostName, initiatorWWPN := range initiatorPorts {
		hostNum, err := parseHostNumber(hostName)
		if err != nil {
			Logc(ctx).WithField("host", hostName).WithError(err).Debug("Skipping FC host with unparseable name.")
			continue
		}
		targets := dedup(targetsByHost[hostNum])
		if len(targets) > 0 {
			result[initiatorWWPN] = targets
		}
	}

	Logc(ctx).WithField("initiators", len(result)).Debug("Built FCP WWPN map.")
	return result, nil
}

// parseHostNumber extracts the host number from a name like "host11" → 11.
func parseHostNumber(hostName string) (int, error) {
	const prefix = "host"
	if !strings.HasPrefix(hostName, prefix) {
		return 0, fmt.Errorf("unexpected host name %q", hostName)
	}
	n, err := strconv.Atoi(hostName[len(prefix):])
	if err != nil {
		return 0, fmt.Errorf("non-numeric host name %q", hostName)
	}
	return n, nil
}

// dedup removes duplicate strings, preserving order of first appearance.
func dedup(ss []string) []string {
	seen := make(map[string]struct{}, len(ss))
	out := make([]string, 0, len(ss))
	for _, s := range ss {
		if _, ok := seen[s]; !ok {
			seen[s] = struct{}{}
			out = append(out, s)
		}
	}
	return out
}
