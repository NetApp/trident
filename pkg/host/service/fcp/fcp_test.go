// Copyright 2026 NetApp, Inc. All Rights Reserved.

package fcp

import (
	"context"
	"errors"
	"fmt"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	fcpadapter "github.com/netapp/trident/pkg/host/adapter/fcp"
	tridenterrors "github.com/netapp/trident/utils/errors"
)

// --- fake adapter -----------------------------------------------------------

// fakeAdapter is a minimal in-memory fcpadapter.Adapter for service tests.
// RemotePorts is unused by the service; only RemotePortsByWWNN is tested.
type fakeAdapter struct {
	ports []*fcpadapter.RemotePort
	err   error
}

func (f *fakeAdapter) RemotePorts(_ context.Context) ([]*fcpadapter.RemotePort, error) {
	return f.ports, f.err
}

func (f *fakeAdapter) RemotePortsByWWNN(_ context.Context, wwnn string) ([]*fcpadapter.RemotePort, error) {
	if f.err != nil {
		return nil, f.err
	}
	if wwnn == "" {
		return nil, fcpadapter.ErrEmptyWWNN
	}
	var matched []*fcpadapter.RemotePort
	for _, p := range f.ports {
		if p.WWNN() == wwnn {
			matched = append(matched, p)
		}
	}
	return matched, nil
}

func (f *fakeAdapter) InitiatorPortNames(_ context.Context) (map[string]string, error) {
	return nil, nil
}

func newService(ports []*fcpadapter.RemotePort, err error) Service {
	return New(&fakeAdapter{ports: ports, err: err})
}

const (
	wwnA = "0x500a09800000abcd"
	wwnB = "0x500a09800000beef"
)

func onlinePort(name string, host, target int, wwnn string) *fcpadapter.RemotePort {
	return fcpadapter.NewRemotePort(name, host, target, wwnn, "Online")
}

func offlinePort(name string, host, target int, wwnn string) *fcpadapter.RemotePort {
	return fcpadapter.NewRemotePort(name, host, target, wwnn, "Offline")
}

func blockedPort(name string, host, target int, wwnn string) *fcpadapter.RemotePort {
	return fcpadapter.NewRemotePort(name, host, target, wwnn, "Blocked")
}

// --- EnsureZoning -----------------------------------------------------------

func TestEnsureZoning_ImmediatelyOnline(t *testing.T) {
	svc := newService([]*fcpadapter.RemotePort{onlinePort("rport-11:0-0", 11, 2, wwnA)}, nil)
	err := svc.EnsureZoning(context.Background(), wwnA)
	assert.NoError(t, err)
}

// A port that comes Online after the first poll succeeds once zoning is visible.
func TestEnsureZoning_BecomesOnlineOnLaterPoll(t *testing.T) {
	fa := &flippingPortsAdapter{}
	svc := New(fa)
	// First check is immediate (Offline); the next is after zoningPollInterval (1s).
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	require.NoError(t, svc.EnsureZoning(ctx, wwnA))
	assert.GreaterOrEqual(t, fa.calls, 2)
}

// flippingPortsAdapter returns Offline on the first RemotePortsByWWNN call and Online after.
type flippingPortsAdapter struct {
	calls int
}

func (f *flippingPortsAdapter) RemotePorts(context.Context) ([]*fcpadapter.RemotePort, error) {
	return nil, nil
}

func (f *flippingPortsAdapter) RemotePortsByWWNN(_ context.Context, wwnn string) ([]*fcpadapter.RemotePort, error) {
	if wwnn == "" {
		return nil, fcpadapter.ErrEmptyWWNN
	}
	f.calls++
	if f.calls == 1 {
		return []*fcpadapter.RemotePort{offlinePort("rport-11:0-0", 11, 2, wwnn)}, nil
	}
	return []*fcpadapter.RemotePort{onlinePort("rport-11:0-0", 11, 2, wwnn)}, nil
}

func (f *flippingPortsAdapter) InitiatorPortNames(context.Context) (map[string]string, error) {
	return nil, nil
}

func TestEnsureZoning_TimesOutWhenNoOnlinePort(t *testing.T) {
	// Offline port — never Online.
	svc := newService([]*fcpadapter.RemotePort{offlinePort("rport-11:0-0", 11, 2, wwnA)}, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	err := svc.EnsureZoning(ctx, wwnA)
	assert.ErrorIs(t, err, ErrNoZonedPorts)
}

func TestEnsureZoning_TimesOutWhenNoMatchingPort(t *testing.T) {
	// Wrong WWNN — no port matches.
	svc := newService([]*fcpadapter.RemotePort{onlinePort("rport-11:0-0", 11, 2, wwnA)}, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	err := svc.EnsureZoning(ctx, wwnB)
	assert.ErrorIs(t, err, ErrNoZonedPorts)
}

func TestEnsureZoning_OnlinePortAmongOthers(t *testing.T) {
	svc := newService([]*fcpadapter.RemotePort{
		offlinePort("rport-11:0-0", 11, 2, wwnA),
		onlinePort("rport-12:0-0", 12, 2, wwnA),
	}, nil)
	err := svc.EnsureZoning(context.Background(), wwnA)
	assert.NoError(t, err)
}

func TestEnsureZoning_AdapterReadErrorReturnsLastErr(t *testing.T) {
	readErr := errors.New("fc class unreadable")
	svc := newService(nil, readErr)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	err := svc.EnsureZoning(ctx, wwnA)
	// The adapter's error is returned as-is (not wrapped as ErrNoZonedPorts).
	assert.ErrorIs(t, err, readErr)
}

func TestEnsureZoning_EmptyWWNNFastFails(t *testing.T) {
	svc := newService(nil, nil)
	err := svc.EnsureZoning(context.Background(), "")
	assert.ErrorIs(t, err, fcpadapter.ErrEmptyWWNN)
}

func TestEnsureZoning_FCClassUnavailableFastFails(t *testing.T) {
	// ErrFCClassUnavailable means no FC HBA driver — not retryable.
	svc := newService(nil, fcpadapter.ErrFCClassUnavailable)
	err := svc.EnsureZoning(context.Background(), wwnA)
	assert.ErrorIs(t, err, fcpadapter.ErrFCClassUnavailable)
}

func TestEnsureZoning_MarginalBlockedLinkdownAreNotZoned(t *testing.T) {
	for _, state := range []fcpadapter.PortState{"Marginal", "Blocked", "Linkdown", "Offline", "Not Present", ""} {
		t.Run(string(state), func(t *testing.T) {
			port := fcpadapter.NewRemotePort("rport-11:0-0", 11, 2, wwnA, state)
			svc := newService([]*fcpadapter.RemotePort{port}, nil)
			ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
			defer cancel()
			err := svc.EnsureZoning(ctx, wwnA)
			assert.ErrorIs(t, err, ErrNoZonedPorts, "state %q should not satisfy zoning", state)
		})
	}
}

// Pins the ErrNoZonedPorts error text.
func TestEnsureZoning_ErrorTextMatchesMaster(t *testing.T) {
	svc := newService([]*fcpadapter.RemotePort{offlinePort("rport-11:0-0", 11, 2, wwnA)}, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	err := svc.EnsureZoning(ctx, wwnA)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no zoned ports found")
}

// --- PathsForTarget ---------------------------------------------------------

func TestPathsForTarget_ReturnsSortedDeduplicatedPaths(t *testing.T) {
	// Two HBAs (hosts 12 and 11) see the same target (ID 2); host 11 has a duplicate entry.
	svc := newService([]*fcpadapter.RemotePort{
		onlinePort("rport-12:0-0", 12, 2, wwnA),
		onlinePort("rport-11:0-0", 11, 2, wwnA),
		onlinePort("rport-11:0-1", 11, 2, wwnA), // duplicate (host=11, target=2)
	}, nil)
	paths, err := svc.PathsForTarget(context.Background(), wwnA)
	require.NoError(t, err)
	require.Len(t, paths, 2)
	// Sorted by host then target.
	assert.Equal(t, Path{host: 11, target: 2}, paths[0])
	assert.Equal(t, Path{host: 12, target: 2}, paths[1])
}

func TestPathsForTarget_MultipleTargetsOnSameHost(t *testing.T) {
	// One HBA sees two arrays (FCP multi-target fabric).
	svc := newService([]*fcpadapter.RemotePort{
		onlinePort("rport-11:0-0", 11, 0, wwnA), // array A at target 0
		onlinePort("rport-11:0-1", 11, 1, wwnA), // array B at target 1
	}, nil)
	paths, err := svc.PathsForTarget(context.Background(), wwnA)
	require.NoError(t, err)
	require.Len(t, paths, 2)
	assert.Equal(t, Path{host: 11, target: 0}, paths[0])
	assert.Equal(t, Path{host: 11, target: 1}, paths[1])
}

func TestPathsForTarget_CountsPortsInAnyState(t *testing.T) {
	// Offline/blocked ports still have a SCSI target; they are included.
	// Change this test if the decision is reversed.
	svc := newService([]*fcpadapter.RemotePort{
		offlinePort("rport-11:0-0", 11, 2, wwnA),
		blockedPort("rport-12:0-0", 12, 2, wwnA),
	}, nil)
	paths, err := svc.PathsForTarget(context.Background(), wwnA)
	require.NoError(t, err)
	assert.Len(t, paths, 2)
}

func TestPathsForTarget_SkipsPortsWithNoTargetID(t *testing.T) {
	// target = -1 means the kernel has not assigned a SCSI target number.
	noTarget := fcpadapter.NewRemotePort("rport-11:0-0", 11, -1, wwnA, "Online")
	withTarget := onlinePort("rport-12:0-0", 12, 2, wwnA)
	svc := newService([]*fcpadapter.RemotePort{noTarget, withTarget}, nil)
	paths, err := svc.PathsForTarget(context.Background(), wwnA)
	require.NoError(t, err)
	require.Len(t, paths, 1)
	assert.Equal(t, 12, paths[0].Host())
}

func TestPathsForTarget_ErrNoHostsWhenWWNNUnmatched(t *testing.T) {
	svc := newService([]*fcpadapter.RemotePort{onlinePort("rport-11:0-0", 11, 2, wwnA)}, nil)
	_, err := svc.PathsForTarget(context.Background(), wwnB)
	assert.ErrorIs(t, err, ErrNoHosts)
}

func TestPathsForTarget_ErrNoTargetIDsWhenAllPortsUnassigned(t *testing.T) {
	noTarget := fcpadapter.NewRemotePort("rport-11:0-0", 11, -1, wwnA, "Online")
	svc := newService([]*fcpadapter.RemotePort{noTarget}, nil)
	_, err := svc.PathsForTarget(context.Background(), wwnA)
	assert.ErrorIs(t, err, ErrNoTargetIDs)
}

func TestPathsForTarget_AdapterErrorWrapped(t *testing.T) {
	readErr := errors.New("fc class unreadable")
	svc := newService(nil, readErr)
	_, err := svc.PathsForTarget(context.Background(), wwnA)
	require.Error(t, err)
	assert.ErrorIs(t, err, readErr)
	assert.Contains(t, err.Error(), "no FCP hosts found for target")
}

// Pins the ErrNoHosts error text including the WWNN.
func TestPathsForTarget_ErrorTextMatchesMaster(t *testing.T) {
	svc := newService(nil, nil)
	_, err := svc.PathsForTarget(context.Background(), wwnA)
	require.Error(t, err)
	assert.Contains(t, err.Error(), fmt.Sprintf("no FCP hosts found for target %s", wwnA))
}

func TestPathsForTarget_WWNNPassedThroughUnchanged(t *testing.T) {
	// WWNN matching and normalisation are tested in adapter/fcp; the service
	// passes the string unchanged so the adapter's rules apply.
	svc := newService([]*fcpadapter.RemotePort{onlinePort("rport-11:0-0", 11, 2, wwnA)}, nil)
	paths, err := svc.PathsForTarget(context.Background(), wwnA)
	require.NoError(t, err)
	assert.Len(t, paths, 1)
}

// --- Path accessors ---------------------------------------------------------

func TestPath_Accessors(t *testing.T) {
	p := Path{host: 11, target: 2}
	assert.Equal(t, 11, p.Host())
	assert.Equal(t, 2, p.Target())
}

// --- InitiatorWWPNMap -------------------------------------------------------

// initiatorAdapter overrides InitiatorPortNames so we can inject a known map.
type initiatorAdapter struct {
	fakeAdapter
	initiators map[string]string
	initErr    error
}

func (a *initiatorAdapter) InitiatorPortNames(_ context.Context) (map[string]string, error) {
	return a.initiators, a.initErr
}

func newInitiatorService(initiators map[string]string, ports []*fcpadapter.RemotePort) Service {
	return New(&initiatorAdapter{
		fakeAdapter: fakeAdapter{ports: ports},
		initiators:  initiators,
	})
}

func TestInitiatorWWPNMap(t *testing.T) {
	const (
		initiatorWWPN = "0x50014380242c2b7d"
		targetWWNN1   = "0x500a09800000abcd"
		targetWWNN2   = "0x500a09800000beef"
	)

	t.Run("maps initiator to its visible targets", func(t *testing.T) {
		initiators := map[string]string{"host11": initiatorWWPN}
		ports := []*fcpadapter.RemotePort{
			onlinePort("rport-11:0-1", 11, 0, targetWWNN1),
			onlinePort("rport-11:0-2", 11, 1, targetWWNN2),
		}
		svc := newInitiatorService(initiators, ports)

		got, err := svc.InitiatorWWPNMap(context.Background())

		require.NoError(t, err)
		require.Contains(t, got, initiatorWWPN)
		assert.ElementsMatch(t, []string{targetWWNN1, targetWWNN2}, got[initiatorWWPN])
	})

	t.Run("deduplicates target WWNNs", func(t *testing.T) {
		initiators := map[string]string{"host11": initiatorWWPN}
		ports := []*fcpadapter.RemotePort{
			onlinePort("rport-11:0-1", 11, 0, targetWWNN1),
			onlinePort("rport-11:0-2", 11, 1, targetWWNN1), // duplicate
		}
		svc := newInitiatorService(initiators, ports)

		got, err := svc.InitiatorWWPNMap(context.Background())

		require.NoError(t, err)
		assert.Equal(t, []string{targetWWNN1}, got[initiatorWWPN])
	})

	t.Run("no remote ports → empty map", func(t *testing.T) {
		initiators := map[string]string{"host11": initiatorWWPN}
		svc := newInitiatorService(initiators, nil)

		got, err := svc.InitiatorWWPNMap(context.Background())

		require.NoError(t, err)
		assert.Empty(t, got)
	})

	for _, tt := range []struct {
		name        string
		initErr     error
		remoteErr   error
		unavailable bool
	}{
		{
			name:        "missing FC host class",
			initErr:     fmt.Errorf("%w: %w", fcpadapter.ErrFCClassUnavailable, syscall.ENOENT),
			unavailable: true,
		},
		{
			name:        "unsupported initiator discovery",
			initErr:     tridenterrors.UnsupportedError("FCP is not supported"),
			unavailable: true,
		},
		{name: "initiator read failure", initErr: syscall.EIO},
		{name: "remote port read failure", remoteErr: syscall.EIO},
		{name: "missing remote port class after reading initiators", remoteErr: fcpadapter.ErrFCClassUnavailable},
	} {
		t.Run(tt.name, func(t *testing.T) {
			svc := New(&initiatorAdapter{
				fakeAdapter: fakeAdapter{err: tt.remoteErr},
				initiators:  map[string]string{"host11": initiatorWWPN},
				initErr:     tt.initErr,
			})

			got, err := svc.InitiatorWWPNMap(context.Background())

			assert.Nil(t, got)
			if tt.initErr != nil {
				assert.ErrorIs(t, err, tt.initErr)
			} else {
				assert.ErrorIs(t, err, tt.remoteErr)
			}
			if tt.unavailable {
				assert.ErrorIs(t, err, ErrTransportNotLoaded)
			} else {
				assert.NotErrorIs(t, err, ErrTransportNotLoaded)
			}
		})
	}

	t.Run("remote ports with node_name 0x0 are excluded", func(t *testing.T) {
		initiators := map[string]string{"host11": initiatorWWPN}
		ports := []*fcpadapter.RemotePort{
			onlinePort("rport-11:0-1", 11, 0, "0x0"),
			onlinePort("rport-11:0-2", 11, 1, targetWWNN1),
		}
		svc := newInitiatorService(initiators, ports)

		got, err := svc.InitiatorWWPNMap(context.Background())

		require.NoError(t, err)
		require.Contains(t, got, initiatorWWPN)
		assert.Equal(t, []string{targetWWNN1}, got[initiatorWWPN], "0x0 node_name port must be excluded")
	})

	t.Run("initiator with only 0x0 remote ports is dropped from map", func(t *testing.T) {
		initiators := map[string]string{"host11": initiatorWWPN}
		ports := []*fcpadapter.RemotePort{
			onlinePort("rport-11:0-1", 11, 0, "0x0"),
		}
		svc := newInitiatorService(initiators, ports)

		got, err := svc.InitiatorWWPNMap(context.Background())

		require.NoError(t, err)
		assert.Empty(t, got, "initiator with only unnamed targets must be dropped")
	})
}
