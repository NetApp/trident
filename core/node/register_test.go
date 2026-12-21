// Copyright 2026 NetApp, Inc. All Rights Reserved.

package node

import (
	"context"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/netapp/trident/frontend/csi/tridentcontroller"
	mockNode "github.com/netapp/trident/mocks/mock_core/mock_node"
	mockTridentController "github.com/netapp/trident/mocks/mock_frontend/mock_csi/mock_tridentcontroller"
	"github.com/netapp/trident/pkg/host/storage"
	"github.com/netapp/trident/utils/errors"
	"github.com/netapp/trident/utils/models"
)

// setIPDiscoveryRetries makes IP discovery retry quickly, independent of the platform default.
func setIPDiscoveryRetries(t *testing.T) {
	originalAttempts, originalInterval := ipDiscoveryAttempts, ipDiscoveryRetryInterval
	ipDiscoveryAttempts, ipDiscoveryRetryInterval = 3, time.Millisecond
	t.Cleanup(func() { ipDiscoveryAttempts, ipDiscoveryRetryInterval = originalAttempts, originalInterval })
}

func TestDefaultIPDiscoveryAttempts(t *testing.T) {
	if runtime.GOOS == "linux" {
		assert.Equal(t, 3, defaultIPDiscoveryAttempts())
	} else {
		assert.Equal(t, 1, defaultIPDiscoveryAttempts())
	}
}

func TestDiscoverIPAddresses_NotRetriedWhenSingleAttempt(t *testing.T) {
	setIPDiscoveryRetries(t)
	ipDiscoveryAttempts = 1
	core, mocks := newTestCore(t)
	mocks.OsUtils.EXPECT().GetIPAddresses(gomock.Any()).
		Return(nil, errors.UnsupportedError("getIPAddresses is not supported for windows")).Times(1)

	ips, err := core.discoverIPAddresses(context.Background(), true)

	assert.Error(t, err)
	assert.Nil(t, ips)
}

func TestDiscoverIPAddresses_FirstAttemptSucceeds(t *testing.T) {
	core, mocks := newTestCore(t)
	mocks.OsUtils.EXPECT().GetIPAddresses(gomock.Any()).Return([]string{"10.58.43.100"}, nil).Times(1)

	ips, err := core.discoverIPAddresses(context.Background(), true)

	assert.NoError(t, err)
	assert.Equal(t, []string{"10.58.43.100"}, ips)
}

func TestDiscoverIPAddresses_RetriesUntilAddressesFound(t *testing.T) {
	setIPDiscoveryRetries(t)
	core, mocks := newTestCore(t)
	gomock.InOrder(
		mocks.OsUtils.EXPECT().GetIPAddresses(gomock.Any()).Return(nil, errors.New("interrupted")),
		mocks.OsUtils.EXPECT().GetIPAddresses(gomock.Any()).Return([]string{}, nil),
		mocks.OsUtils.EXPECT().GetIPAddresses(gomock.Any()).Return([]string{"10.58.43.100", "10.58.79.100"}, nil),
	)

	ips, err := core.discoverIPAddresses(context.Background(), true)

	assert.NoError(t, err)
	assert.Equal(t, []string{"10.58.43.100", "10.58.79.100"}, ips)
}

func TestDiscoverIPAddresses_GivesUpAfterBoundedAttempts(t *testing.T) {
	setIPDiscoveryRetries(t)
	core, mocks := newTestCore(t)
	mocks.OsUtils.EXPECT().GetIPAddresses(gomock.Any()).Return([]string{}, nil).Times(ipDiscoveryAttempts)

	ips, err := core.discoverIPAddresses(context.Background(), true)

	assert.NoError(t, err)
	assert.Empty(t, ips)
}

func TestDiscoverIPAddresses_StopsWhenContextDone(t *testing.T) {
	core, mocks := newTestCore(t)
	mocks.OsUtils.EXPECT().GetIPAddresses(gomock.Any()).Return(nil, errors.New("interrupted")).Times(1)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	ips, err := core.discoverIPAddresses(ctx, true)

	assert.Error(t, err)
	assert.Nil(t, ips)
}

func TestBuildNodeInfo_UsesRediscoveredIPAddresses(t *testing.T) {
	setIPDiscoveryRetries(t)
	core, mocks := newTestCore(t)
	mocks.OsUtils.EXPECT().GetHostSystemInfo(gomock.Any()).Return(&models.HostSystem{}, nil).AnyTimes()
	mocks.OsUtils.EXPECT().NFSActiveOnHost(gomock.Any()).Return(true, nil).AnyTimes()
	mocks.ISCSI.EXPECT().ISCSIActiveOnHost(gomock.Any(), gomock.Any()).Return(false, nil).AnyTimes()
	mocks.FCPDriver.EXPECT().Register(gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	mocks.NVMeHost.preChecks = func(context.Context) error { return storage.ErrTransportNotLoaded }
	gomock.InOrder(
		mocks.OsUtils.EXPECT().GetIPAddresses(gomock.Any()).Return(nil, errors.New("interrupted")),
		mocks.OsUtils.EXPECT().GetIPAddresses(gomock.Any()).Return([]string{"10.58.43.100"}, nil),
	)

	node, _ := core.buildNodeInfo(context.Background(), false)

	assert.Equal(t, []string{"10.58.43.100"}, node.IPs)
}

// TestNewController_UpdateVolumeReachable locks in the wiring that lets UpdateVolume flow through
// NewController for free: tridentcontroller.Client is embedded in controllerFromClients, so adding
// UpdateVolume to that interface required no change to NewController or controllerFromClients
// themselves - only the mock needed regenerating.
func TestNewController_UpdateVolumeReachable(t *testing.T) {
	ctrl := gomock.NewController(t)
	mockClient := mockTridentController.NewMockClient(ctrl)
	mockChap := mockNode.NewMockChapClient(ctrl)

	names := []string{"a", "b"}
	update := &models.NodeVolumeUpdate{LUKSPassphraseNames: &names}
	mockClient.EXPECT().UpdateVolume(gomock.Any(), "vol1", update).Return(nil)

	controller := NewController(mockClient, mockChap)

	err := controller.UpdateVolume(context.Background(), "vol1", update)

	assert.NoError(t, err)
}

func TestRefreshNodeInfo(t *testing.T) {
	const nqn1 = "nqn.2014-08.org.nvmexpress:uuid:host1"
	const nqn2 = "nqn.2014-08.org.nvmexpress:uuid:host2"
	ips1, ips12 := []string{"192.0.2.1"}, []string{"192.0.2.1", "192.0.2.2"}

	tests := []struct {
		name          string
		before, after fakeHost
		wantRegister  bool
	}{
		{"unchanged identity", fakeHost{ips1, nqn1}, fakeHost{ips1, nqn1}, false},
		{"NQN appears", fakeHost{ips1, ""}, fakeHost{ips1, nqn1}, true},
		{"NQN changes", fakeHost{ips1, nqn1}, fakeHost{ips1, nqn2}, true},
		{"IP address added", fakeHost{ips1, nqn1}, fakeHost{ips12, nqn1}, true},
		{"partial IP discovery keeps the registered IPs", fakeHost{ips12, nqn1}, fakeHost{ips1, nqn1}, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			core, mocks := newTestCore(t)
			host := tc.before
			expectHost(mocks, &host)
			core.registeredNode, _ = core.buildNodeInfo(context.Background(), false)
			host = tc.after
			want := tc.before
			if tc.wantRegister {
				want = tc.after
				mocks.Controller.MockClient.EXPECT().RegisterNode(gomock.Any(), gomock.Any(), gomock.Any()).
					Return(&tridentcontroller.RegistrationInfo{}, nil)
			}

			assert.NoError(t, core.register(context.Background(), nodeInfoRefreshInterval, false))
			assert.Equal(t, want.ips, core.registeredNode.IPs)
			assert.Equal(t, want.nqn, core.registeredNode.NQN)
		})
	}

	t.Run("a successful probe drops a stopped service", func(t *testing.T) {
		core, mocks := newTestCore(t)
		host := fakeHost{ips1, nqn1}
		expectHost(mocks, &host)
		core.registeredNode, _ = core.buildNodeInfo(context.Background(), false)
		// The NVMe probe now succeeds and reports NVMe inactive, so the host also reports no NQN.
		host.nqn = ""
		mocks.Controller.MockClient.EXPECT().RegisterNode(gomock.Any(), gomock.Any(), gomock.Any()).
			Return(&tridentcontroller.RegistrationInfo{}, nil)

		assert.NoError(t, core.register(context.Background(), nodeInfoRefreshInterval, false))
		assert.Empty(t, core.registeredNode.HostInfo.Services)
		assert.Equal(t, nqn1, core.registeredNode.NQN)
	})

	t.Run("a failed probe keeps the registered service", func(t *testing.T) {
		core, mocks := newTestCore(t)
		var nvmeErr error
		host := fakeHost{ips1, nqn1}
		expectHost(mocks, &host)
		mocks.NVMeHost.preChecks = func(context.Context) error { return nvmeErr }
		core.registeredNode, _ = core.buildNodeInfo(context.Background(), false)
		nvmeErr = errors.New("nvme probe failed")

		// The mocks fail the test if register calls RegisterNode.
		assert.NoError(t, core.register(context.Background(), nodeInfoRefreshInterval, false))
		assert.Equal(t, []string{"nvme"}, core.registeredNode.HostInfo.Services)
		assert.Equal(t, nqn1, core.registeredNode.NQN)
	})

	t.Run("a failed NVMe registration keeps the service listed and the NQN empty", func(t *testing.T) {
		for name, registerErr := range map[string]error{
			"host NQN error":  errors.New("nvme config unreadable"),
			"broken protocol": storage.ErrBrokenProtocol,
		} {
			t.Run(name, func(t *testing.T) {
				core, mocks := newTestCore(t)
				expectHost(mocks, &fakeHost{ips: ips1, nqn: nqn1})
				mocks.NVMeHost.hostNQN = func(context.Context) (string, error) { return "", registerErr }

				node, unknown := core.buildNodeInfo(context.Background(), false)

				assert.Empty(t, node.NQN)
				assert.Equal(t, []string{"nvme"}, node.HostInfo.Services, "the probe passed, so the service is active")
				assert.Empty(t, unknown)
				assert.Equal(t, ips1, node.IPs, "other discovery is unaffected")
			})
		}
	})

	t.Run("a failed NVMe registration keeps the registered service and NQN on refresh", func(t *testing.T) {
		core, mocks := newTestCore(t)
		nqnErr := errors.New("nvme config unreadable")
		expectHost(mocks, &fakeHost{ips: ips1, nqn: nqn1})
		core.registeredNode, _ = core.buildNodeInfo(context.Background(), false)
		mocks.NVMeHost.hostNQN = func(context.Context) (string, error) { return "", nqnErr }

		// The mocks fail the test if register calls RegisterNode: nothing changed.
		assert.NoError(t, core.register(context.Background(), nodeInfoRefreshInterval, false))
		assert.Equal(t, []string{"nvme"}, core.registeredNode.HostInfo.Services)
		assert.Equal(t, nqn1, core.registeredNode.NQN)
	})

	t.Run("a successful NVMe registration lists the service and sets the NQN", func(t *testing.T) {
		core, mocks := newTestCore(t)
		expectHost(mocks, &fakeHost{ips: ips1, nqn: nqn1})

		node, unknown := core.buildNodeInfo(context.Background(), false)

		assert.Equal(t, nqn1, node.NQN)
		assert.Equal(t, []string{"nvme"}, node.HostInfo.Services)
		assert.Empty(t, unknown)
	})

	t.Run("an inactive transport skips registration", func(t *testing.T) {
		core, mocks := newTestCore(t)
		expectHost(mocks, &fakeHost{ips: ips1})
		// A call to Register on the NVMe driver would run the fake's hostNQN.
		mocks.NVMeHost.hostNQN = func(context.Context) (string, error) {
			t.Error("Register must not be called when the probe reports the transport not loaded")
			return nqn1, nil
		}

		node, unknown := core.buildNodeInfo(context.Background(), false)

		assert.Empty(t, node.NQN)
		assert.Empty(t, node.HostInfo.Services)
		assert.Empty(t, unknown)
	})

	t.Run("a probe error marks NVMe unknown and skips registration", func(t *testing.T) {
		core, mocks := newTestCore(t)
		expectHost(mocks, &fakeHost{ips: ips1, nqn: nqn1})
		mocks.NVMeHost.preChecks = func(context.Context) error { return errors.New("nvme not found") }
		mocks.NVMeHost.hostNQN = func(context.Context) (string, error) {
			t.Error("Register must not be called when the probe fails")
			return nqn1, nil
		}

		node, unknown := core.buildNodeInfo(context.Background(), false)

		assert.Empty(t, node.NQN)
		assert.Equal(t, []string{"nvme"}, unknown)
	})

	t.Run("a probe that keeps failing does not block other services", func(t *testing.T) {
		core, mocks := newTestCore(t)
		iscsiActive := false
		// The NVMe probe fails on every scan, as on a host without the nvme CLI. Set before
		// expectNodeInfoDiscovery, which keeps a probe already set.
		mocks.NVMeHost.preChecks = func(context.Context) error { return errors.New("nvme not found") }
		mocks.ISCSI.EXPECT().ISCSIActiveOnHost(gomock.Any(), gomock.Any()).DoAndReturn(
			func(context.Context, models.HostSystem) (bool, error) { return iscsiActive, nil }).AnyTimes()
		expectNodeInfoDiscovery(mocks)
		core.registeredNode, _ = core.buildNodeInfo(context.Background(), false)
		iscsiActive = true
		mocks.Controller.MockClient.EXPECT().RegisterNode(gomock.Any(), gomock.Any(), gomock.Any()).
			Return(&tridentcontroller.RegistrationInfo{}, nil)

		assert.NoError(t, core.register(context.Background(), nodeInfoRefreshInterval, false))
		assert.Equal(t, []string{"iSCSI"}, core.registeredNode.HostInfo.Services)
	})

	t.Run("registration failure keeps the previous identity", func(t *testing.T) {
		core, mocks := newTestCore(t)
		host := fakeHost{ips: ips1}
		expectHost(mocks, &host)
		core.registeredNode, _ = core.buildNodeInfo(context.Background(), false)
		host.nqn = nqn1
		mocks.Controller.MockClient.EXPECT().RegisterNode(gomock.Any(), gomock.Any(), gomock.Any()).
			Return(nil, errors.New("controller unavailable"))
		// The deadline stops register's backoff after the first attempt.
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()

		assert.Error(t, core.register(ctx, nodeInfoRefreshInterval, false))
		assert.Empty(t, core.registeredNode.NQN)
	})
}

func TestKeepRegisteredIdentity(t *testing.T) {
	registered := &models.Node{
		IQN:      "iqn.1994-05.com.redhat:host",
		NQN:      "nqn.2014-08.org.nvmexpress:uuid:host",
		IPs:      []string{"192.0.2.1"},
		HostInfo: &models.HostSystem{Services: []string{"iSCSI", "nvme"}},
		HostWWPNMap: map[string][]string{
			"0x1000000000000001": {"0x2000000000000001"},
			"0x1000000000000002": {"0x2000000000000001"},
		},
	}

	t.Run("failed probes keep the registered identity", func(t *testing.T) {
		discovered := &models.Node{HostInfo: &models.HostSystem{}}
		keepRegisteredIdentity(discovered, registered, []string{"iSCSI", "nvme"})
		assert.Equal(t, registered, discovered)
	})

	t.Run("services follow the probes that succeeded", func(t *testing.T) {
		// iSCSI was probed and is inactive, the NVMe probe failed, and NFS is new.
		discovered := &models.Node{HostInfo: &models.HostSystem{Services: []string{"NFS"}}}
		keepRegisteredIdentity(discovered, registered, []string{"nvme"})
		assert.Equal(t, []string{"nvme", "NFS"}, discovered.HostInfo.Services)
	})

	t.Run("a partial FC scan keeps the registered initiators", func(t *testing.T) {
		// The second initiator's port name could not be read, and the first reaches a new target.
		discovered := &models.Node{
			HostInfo:    &models.HostSystem{},
			HostWWPNMap: map[string][]string{"0x1000000000000001": {"0x2000000000000001", "0x2000000000000002"}},
		}
		keepRegisteredIdentity(discovered, registered, nil)
		assert.Equal(t, map[string][]string{
			"0x1000000000000001": {"0x2000000000000001", "0x2000000000000002"},
			"0x1000000000000002": {"0x2000000000000001"},
		}, discovered.HostWWPNMap)
	})
}

func TestBuildNodeInfoReusesHostOS(t *testing.T) {
	ctx := context.Background()
	ubuntu := models.SystemOS{Distro: "ubuntu", Version: "24.04"}
	core, mocks := newTestCore(t)
	// The OS is looked up until a lookup succeeds, then reused for iSCSI discovery without another lookup.
	gomock.InOrder(
		mocks.OsUtils.EXPECT().GetHostSystemInfo(gomock.Any()).Return(nil, errors.New("lookup failed")),
		mocks.OsUtils.EXPECT().GetHostSystemInfo(gomock.Any()).Return(&models.HostSystem{OS: ubuntu}, nil),
	)
	mocks.ISCSI.EXPECT().ISCSIActiveOnHost(gomock.Any(), models.HostSystem{}).Return(false, nil)
	mocks.ISCSI.EXPECT().ISCSIActiveOnHost(gomock.Any(), models.HostSystem{OS: ubuntu}).Return(true, nil).Times(2)
	mocks.OsUtils.EXPECT().GetIPAddresses(gomock.Any()).Return([]string{"192.0.2.10"}, nil).AnyTimes()
	mocks.OsUtils.EXPECT().NFSActiveOnHost(gomock.Any()).Return(false, nil).AnyTimes()
	mocks.FCPDriver.EXPECT().Register(gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	mocks.NVMeHost.preChecks = func(context.Context) error { return storage.ErrTransportNotLoaded }

	node, _ := core.buildNodeInfo(ctx, false)
	assert.Empty(t, node.HostInfo.OS)
	for range 2 {
		node, _ = core.buildNodeInfo(ctx, false)
		assert.Equal(t, ubuntu, node.HostInfo.OS)
		assert.Equal(t, []string{"iSCSI"}, node.HostInfo.Services)
	}
}

func TestBuildNodeInfoReportsUnknownServices(t *testing.T) {
	core, mocks := newTestCore(t)
	// Declared before expectNodeInfoDiscovery because gomock uses the first matching expectation.
	mocks.OsUtils.EXPECT().NFSActiveOnHost(gomock.Any()).Return(false, errors.New("systemctl failed")).AnyTimes()
	mocks.NVMeHost.preChecks = func(context.Context) error { return errors.New("nvme not found") }
	expectNodeInfoDiscovery(mocks)

	node, unknownServices := core.buildNodeInfo(context.Background(), false)

	// SMB discovery is unsupported off Windows, which does not make SMB unknown.
	assert.Equal(t, []string{"NFS", "nvme"}, unknownServices)
	assert.Empty(t, node.HostInfo.Services)
}

func TestNodeInfoRefreshLoop(t *testing.T) {
	interval, enabled := nodeInfoRefreshInterval, nodeInfoRefreshEnabled
	nodeInfoRefreshInterval, nodeInfoRefreshEnabled = 10*time.Millisecond, true
	t.Cleanup(func() { nodeInfoRefreshInterval, nodeInfoRefreshEnabled = interval, enabled })
	core, mocks := newTestCore(t)
	// The host reports a new IP address after the first refresh; the old one stays registered.
	mocks.OsUtils.EXPECT().GetIPAddresses(gomock.Any()).Return([]string{"192.0.2.1"}, nil)
	mocks.OsUtils.EXPECT().GetIPAddresses(gomock.Any()).Return([]string{"192.0.2.2"}, nil).AnyTimes()
	expectNodeInfoDiscovery(mocks)
	registered := make(chan []string, 2)
	mocks.Controller.MockClient.EXPECT().RegisterNode(gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(
			_ context.Context, node *models.Node, _ time.Duration,
		) (*tridentcontroller.RegistrationInfo, error) {
			registered <- node.IPs
			return &tridentcontroller.RegistrationInfo{}, nil
		}).Times(2)

	core.startNodeInfoRefresh()
	for _, want := range [][]string{{"192.0.2.1"}, {"192.0.2.1", "192.0.2.2"}} {
		select {
		case ips := <-registered:
			assert.Equal(t, want, ips)
		case <-time.After(5 * time.Second):
			t.Fatalf("node info refresh did not register %v", want)
		}
	}
	core.stopNodeInfoRefresh()
}

func TestNodeInfoRefreshDisabled(t *testing.T) {
	enabled := nodeInfoRefreshEnabled
	nodeInfoRefreshEnabled = false
	t.Cleanup(func() { nodeInfoRefreshEnabled = enabled })
	// The mocks fail the test on any host discovery or registration call.
	core, _ := newTestCore(t)

	core.startNodeInfoRefresh()

	assert.Nil(t, core.cancelNodeInfoRefresh)
	core.stopNodeInfoRefresh()
}

// fakeHost is what the mocked host discovery reports; tests change it between refreshes.
type fakeHost struct {
	ips []string
	nqn string
}

// expectHost sets up host discovery that reports host's current IP addresses and NVMe host NQN.
func expectHost(mocks *testMocks, host *fakeHost) {
	// Declared before expectNodeInfoDiscovery because gomock uses the first matching expectation.
	mocks.OsUtils.EXPECT().GetIPAddresses(gomock.Any()).DoAndReturn(
		func(context.Context) ([]string, error) { return host.ips, nil }).AnyTimes()
	mocks.NVMeHost.preChecks = func(context.Context) error {
		if host.nqn == "" {
			return storage.ErrTransportNotLoaded
		}
		return nil
	}
	mocks.NVMeHost.hostNQN = func(context.Context) (string, error) { return host.nqn, nil }
	expectNodeInfoDiscovery(mocks)
}

// TestDiscoverIPAddresses_CancelledContextEndsRetryWait pins that a cancelled context ends the wait
// between IP discovery attempts at once and returns the last result, without another attempt.
func TestDiscoverIPAddresses_CancelledContextEndsRetryWait(t *testing.T) {
	setIPDiscoveryRetries(t)
	ipDiscoveryRetryInterval = time.Hour
	core, mocks := newTestCore(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	discoveryErr := errors.New("netlink interrupted")
	mocks.OsUtils.EXPECT().GetIPAddresses(ctx).Return(nil, discoveryErr).Times(1)

	ips, err := core.discoverIPAddresses(ctx, true)

	assert.ErrorIs(t, err, discoveryErr, "the last discovery error must be returned")
	assert.Nil(t, ips, "no addresses were discovered")
}

// TestBuildNodeInfo_DiscoveryProblemsAreReportedNotFatal pins that IP, iSCSI and NVMe host NQN
// discovery problems still produce a node: a failed iSCSI probe makes iSCSI an unknown service,
// and an unreadable host NQN keeps NVMe as a service with an empty NQN.
func TestBuildNodeInfo_DiscoveryProblemsAreReportedNotFatal(t *testing.T) {
	tests := []struct {
		name            string
		ips             []string
		ipErr           error
		iscsiErr        error
		nvmeActive      bool
		nqnErr          error
		wantIPs         []string
		wantServices    []string
		wantUnknown     []string
		wantNQNDiscover bool
	}{
		{name: "IP discovery fails", ipErr: errors.New("netlink failed"), wantIPs: nil},
		{name: "no usable IP addresses", ips: []string{}, wantIPs: []string{}},
		{
			name: "iSCSI probe fails", ips: []string{"192.0.2.10"}, iscsiErr: errors.New("iscsiadm not found"),
			wantIPs: []string{"192.0.2.10"}, wantUnknown: []string{"iSCSI"},
		},
		{
			name: "host NQN unreadable", ips: []string{"192.0.2.10"}, nvmeActive: true,
			nqnErr: errors.New("hostnqn file missing"), wantIPs: []string{"192.0.2.10"},
			wantServices: []string{"nvme"}, wantNQNDiscover: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setIPDiscoveryRetries(t)
			ipDiscoveryAttempts = 1
			core, mocks := newTestCore(t)
			ctx := context.Background()
			mocks.OsUtils.EXPECT().GetHostSystemInfo(ctx).Return(&models.HostSystem{}, nil).Times(1)
			mocks.OsUtils.EXPECT().GetIPAddresses(ctx).Return(tt.ips, tt.ipErr).Times(1)
			mocks.OsUtils.EXPECT().NFSActiveOnHost(ctx).Return(false, nil).Times(1)
			mocks.ISCSI.EXPECT().ISCSIActiveOnHost(ctx, models.HostSystem{}).Return(false, tt.iscsiErr).Times(1)
			mocks.FCPDriver.EXPECT().Register(ctx, gomock.Any()).Return(nil).Times(1)
			mocks.NVMeHost.preChecks = func(context.Context) error {
				if tt.nvmeActive {
					return nil
				}
				return storage.ErrTransportNotLoaded
			}
			mocks.NVMeHost.hostNQN = func(context.Context) (string, error) { return "", tt.nqnErr }

			node, unknown := core.buildNodeInfo(ctx, true)

			require.NotNil(t, node, "discovery problems must still produce a node")
			assert.Equal(t, tt.wantIPs, node.IPs, "the node must carry what IP discovery found")
			assert.Equal(t, tt.wantServices, node.HostInfo.Services, "only services found active may be listed")
			assert.Equal(t, tt.wantUnknown, unknown, "only services whose probe failed may be unknown")
			assert.Empty(t, node.NQN, "an unreadable host NQN must leave the NQN empty")
		})
	}
}

// fakeLogSetter records the log settings applied to it and returns err from each setter.
type fakeLogSetter struct {
	err                    error
	level, flows, layers   string
	levelCalls, flowsCalls int
	layersCalls            int
}

func (f *fakeLogSetter) SetLogLevel(_ context.Context, level string) error {
	f.levelCalls++
	f.level = level
	return f.err
}

func (f *fakeLogSetter) SetLoggingWorkflows(_ context.Context, flows string) error {
	f.flowsCalls++
	f.flows = flows
	return f.err
}

func (f *fakeLogSetter) SetLogLayers(_ context.Context, layers string) error {
	f.layersCalls++
	f.layers = layers
	return f.err
}

// TestRegister_AppliesControllerLogSettings pins that a successful registration applies each log
// setting the controller returned to the configured LogSetter, skips the empty ones, and still
// succeeds when applying a setting fails.
func TestRegister_AppliesControllerLogSettings(t *testing.T) {
	tests := []struct {
		name       string
		info       *tridentcontroller.RegistrationInfo
		setterErr  error
		wantCalls  int
		wantLevel  string
		wantFlows  string
		wantLayers string
	}{
		{
			name:      "every setting applied",
			info:      &tridentcontroller.RegistrationInfo{LogLevel: "debug", LogWorkflows: "core=attach", LogLayers: "core"},
			wantCalls: 1, wantLevel: "debug", wantFlows: "core=attach", wantLayers: "core",
		},
		{
			name:      "setter failures are only logged",
			info:      &tridentcontroller.RegistrationInfo{LogLevel: "trace", LogWorkflows: "all", LogLayers: "all"},
			setterErr: errors.New("unknown log level"),
			wantCalls: 1, wantLevel: "trace", wantFlows: "all", wantLayers: "all",
		},
		{name: "empty settings are skipped", info: &tridentcontroller.RegistrationInfo{}, wantCalls: 0},
		{name: "no registration info", info: nil, wantCalls: 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setter := &fakeLogSetter{err: tt.setterErr}
			core, mocks := newTestCore(t, WithLogSetter(setter))
			expectNodeInfoDiscovery(mocks)
			ctx := context.Background()
			mocks.Controller.MockClient.EXPECT().RegisterNode(ctx, gomock.Any(), time.Minute).
				Return(tt.info, nil).Times(1)

			err := core.register(ctx, time.Minute, true)

			require.NoError(t, err, "a log setting that cannot be applied must not fail registration")
			assert.Equal(t, tt.wantCalls, setter.levelCalls, "the log level must be applied when set")
			assert.Equal(t, tt.wantCalls, setter.flowsCalls, "the log workflows must be applied when set")
			assert.Equal(t, tt.wantCalls, setter.layersCalls, "the log layers must be applied when set")
			assert.Equal(t, tt.wantLevel, setter.level, "the controller's log level must be applied")
			assert.Equal(t, tt.wantFlows, setter.flows, "the controller's log workflows must be applied")
			assert.Equal(t, tt.wantLayers, setter.layers, "the controller's log layers must be applied")
		})
	}
}

// TestRegister_NilControllerIsAnError pins that registering without a controller fails before any
// host discovery (the strict mocks have no expectations).
func TestRegister_NilControllerIsAnError(t *testing.T) {
	core, _ := newTestCore(t)
	core.controller = nil

	err := core.register(context.Background(), time.Minute, true)

	assert.ErrorContains(t, err, "controller is not configured", "a missing controller must be reported")
	assert.Nil(t, core.registeredNode, "nothing may be recorded as registered")
}

// TestNewController_CHAPInfoUsesChapClient pins that the composed controller answers CHAP lookups
// from the CHAP client, for the volume and node it was asked about.
func TestNewController_CHAPInfoUsesChapClient(t *testing.T) {
	ctrl := gomock.NewController(t)
	mockChap := mockNode.NewMockChapClient(ctrl)
	ctx := context.Background()
	want := &models.IscsiChapInfo{UseCHAP: true, IscsiUsername: "chap-user"}
	mockChap.EXPECT().GetChap(ctx, "vol1", "node-a").Return(want, nil).Times(1)

	controller := NewController(mockTridentController.NewMockClient(ctrl), mockChap)
	got, err := controller.CHAPInfo(ctx, "vol1", "node-a")

	require.NoError(t, err, "a CHAP lookup that succeeds must not fail")
	assert.Same(t, want, got, "the CHAP client's answer must be returned as is")
}

// TestMergeHostWWPNMap pins that discovered FC initiators and targets are added to the registered
// map without duplicates or loss, that an empty side yields the other side, and that the registered
// map is not modified.
func TestMergeHostWWPNMap(t *testing.T) {
	const initiatorA, initiatorB = "0x1000000000000001", "0x1000000000000002"
	const target1, target2 = "0x2000000000000001", "0x2000000000000002"
	tests := []struct {
		name       string
		registered map[string][]string
		discovered map[string][]string
		want       map[string][]string
	}{
		{
			name:       "nothing discovered keeps the registered map",
			registered: map[string][]string{initiatorA: {target1}},
			want:       map[string][]string{initiatorA: {target1}},
		},
		{
			name:       "nothing registered takes the discovered map",
			discovered: map[string][]string{initiatorB: {target2}},
			want:       map[string][]string{initiatorB: {target2}},
		},
		{
			name:       "both are merged without duplicates",
			registered: map[string][]string{initiatorA: {target1}},
			discovered: map[string][]string{initiatorA: {target1, target2}, initiatorB: {target2}},
			want:       map[string][]string{initiatorA: {target1, target2}, initiatorB: {target2}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var before map[string][]string
			if tt.registered != nil {
				before = map[string][]string{}
				for k, v := range tt.registered {
					before[k] = append([]string(nil), v...)
				}
			}

			got := mergeHostWWPNMap(tt.registered, tt.discovered)

			assert.Equal(t, tt.want, got, "the merged map must hold every registered and discovered target once")
			assert.Equal(t, before, tt.registered, "the registered map must not be modified")
		})
	}
}
