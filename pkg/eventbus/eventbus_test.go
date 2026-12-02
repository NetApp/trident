// Copyright 2026 NetApp, Inc. All Rights Reserved.

package eventbus

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	mockeventbus "github.com/netapp/trident/mocks/mock_pkg/mock_eventbus"
	"github.com/netapp/trident/pkg/eventbus/mutexbus/simple"
	"github.com/netapp/trident/pkg/eventbus/types"
	tridenterrors "github.com/netapp/trident/utils/errors"
)

// distinctDefaultConfigs replaces every per-interface default config with one that carries a distinct
// PreAllocHandlers value, so a test can tell which default was chosen; the previous values are restored on cleanup.
func distinctDefaultConfigs(t *testing.T) {
	t.Helper()
	defaults := []**simple.Config{
		&defaultConfigEventBusHooksMetricsOptions,
		&defaultConfigEventBusHooksMetrics,
		&defaultConfigEventBusHooksOptions,
		&defaultConfigEventBusMetricsOptions,
		&defaultConfigEventBusWithHooks,
		&defaultConfigEventBusWithMetrics,
		&defaultConfigEventBusWithOptions,
		&defaultConfigEventBus,
	}
	for i, cfg := range defaults {
		prev := *cfg
		t.Cleanup(func() { *cfg = prev })
		*cfg = simple.NewConfig(simple.WithPreAllocHandlers(i + 1))
	}
}

// TestDefaultConfigFor pins that each concrete bus type gets the default config of the most specific interface it
// implements, as a copy that does not share state with the package default.
func TestDefaultConfigFor(t *testing.T) {
	tests := []struct {
		name         string
		configFor    func() (types.Config, error)
		defaultCfg   **simple.Config
		wantPreAlloc int
	}{
		{
			name:         "hooks, metrics and options",
			configFor:    defaultConfigFor[string, *mockeventbus.MockEventBusHooksMetricsOptions[string]],
			defaultCfg:   &defaultConfigEventBusHooksMetricsOptions,
			wantPreAlloc: 1,
		},
		{
			name:         "hooks and metrics",
			configFor:    defaultConfigFor[string, *mockeventbus.MockEventBusHooksMetrics[string]],
			defaultCfg:   &defaultConfigEventBusHooksMetrics,
			wantPreAlloc: 2,
		},
		{
			name:         "hooks and options",
			configFor:    defaultConfigFor[string, *mockeventbus.MockEventBusHooksOptions[string]],
			defaultCfg:   &defaultConfigEventBusHooksOptions,
			wantPreAlloc: 3,
		},
		{
			name:         "metrics and options",
			configFor:    defaultConfigFor[string, *mockeventbus.MockEventBusMetricsOptions[string]],
			defaultCfg:   &defaultConfigEventBusMetricsOptions,
			wantPreAlloc: 4,
		},
		{
			name:         "hooks only",
			configFor:    defaultConfigFor[string, *mockeventbus.MockEventBusWithHooks[string]],
			defaultCfg:   &defaultConfigEventBusWithHooks,
			wantPreAlloc: 5,
		},
		{
			name:         "metrics only",
			configFor:    defaultConfigFor[string, *mockeventbus.MockEventBusWithMetrics[string]],
			defaultCfg:   &defaultConfigEventBusWithMetrics,
			wantPreAlloc: 6,
		},
		{
			name:         "options only",
			configFor:    defaultConfigFor[string, *mockeventbus.MockEventBusWithOptions[string]],
			defaultCfg:   &defaultConfigEventBusWithOptions,
			wantPreAlloc: 7,
		},
		{
			name:         "basic bus",
			configFor:    defaultConfigFor[string, *mockeventbus.MockEventBus[string]],
			defaultCfg:   &defaultConfigEventBus,
			wantPreAlloc: 8,
		},
		{
			name:         "simple bus implements every interface",
			configFor:    defaultConfigFor[string, *simple.EventBus[string]],
			defaultCfg:   &defaultConfigEventBusHooksMetricsOptions,
			wantPreAlloc: 1,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			distinctDefaultConfigs(t)

			cfg, err := tc.configFor()
			require.NoError(t, err, "a concrete bus type must get a default config")
			got, ok := cfg.(*simple.Config)
			require.True(t, ok, "the default config must be a simple config")
			assert.Equal(t, tc.wantPreAlloc, got.PreAllocHandlers,
				"the default of the most specific interface the bus implements must be chosen")
			assert.NotSame(t, *tc.defaultCfg, got, "the package default must be copied, not shared")
		})
	}
}

// TestNew_DefaultAndTypeMismatch pins that New builds a bus from the default config of the most specific interface
// when none (or nil) is given, which for the simple bus enables hooks, and that a bus that cannot be returned as the
// requested type is reported as an unsupported interface.
func TestNew_DefaultAndTypeMismatch(t *testing.T) {
	ctx := context.Background()

	tests := []struct {
		name      string
		build     func(t *testing.T) (types.EventBus[string], error)
		assertErr assert.ErrorAssertionFunc
		wantHooks bool
	}{
		{
			name: "no config uses the default",
			build: func(t *testing.T) (types.EventBus[string], error) {
				return New[string, *simple.EventBus[string]](ctx)
			},
			assertErr: assert.NoError,
			wantHooks: true,
		},
		{
			name: "nil config uses the default",
			build: func(t *testing.T) (types.EventBus[string], error) {
				return New[string, *simple.EventBus[string]](ctx, nil)
			},
			assertErr: assert.NoError,
			wantHooks: true,
		},
		{
			name: "built bus is not the requested type",
			build: func(t *testing.T) (types.EventBus[string], error) {
				bus, err := New[string, *mockeventbus.MockEventBus[string]](ctx,
					simple.NewConfig(simple.WithWorkerPoolConfig(startedPool(t, 7))))
				assert.Nil(t, bus, "no bus may be returned when its type does not match")
				return nil, err
			},
			assertErr: func(t assert.TestingT, err error, msgAndArgs ...any) bool {
				return assert.True(t, tridenterrors.IsInterfaceNotSupportedError(err), msgAndArgs...)
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			bus, err := tc.build(t)
			tc.assertErr(t, err, "the build result must match the requested bus type")
			if err != nil {
				return
			}
			require.NotNil(t, bus, "a successful build must return a bus")
			assert.False(t, bus.IsClosed(), "a new bus must be open")
			hooked, ok := bus.(types.EventBusWithHooks[string])
			require.True(t, ok, "the simple bus must support hooks")
			assert.Equal(t, tc.wantHooks, hooked.HooksEnabled(),
				"the default for the complete interface must enable hooks")
			assert.NoError(t, bus.Close(ctx), "the default bus must close and stop its own pool")
		})
	}
}

// SUSPECTED BUG: defaultConfigFor type-switches on the zero value of K, which is a nil interface when K is an EventBus
//   interface, so it always takes the default case.
// Expected: New[T, types.EventBus[T]](ctx) with no config returns a bus built from the default config, as the first
//   example in New's doc comment and the per-interface default configs intend.
// Today: an InterfaceNotSupportedError for requested type "<nil>" for every interface K; only concrete K such as
//   *simple.EventBus[T] gets a default.
// Uncomment this test when the fix merges; it fails on the current code and must pass with the fix.
//
// func TestNew_SuspectedBug_InterfaceTypeWithoutConfigGetsDefault(t *testing.T) {
// 	ctx := context.Background()
//
// 	tests := []struct {
// 		name  string
// 		build func() (types.EventBus[string], error)
// 	}{
// 		{
// 			name: "basic interface",
// 			build: func() (types.EventBus[string], error) {
// 				return New[string, types.EventBus[string]](ctx)
// 			},
// 		},
// 		{
// 			name: "complete interface",
// 			build: func() (types.EventBus[string], error) {
// 				return New[string, types.EventBusHooksMetricsOptions[string]](ctx)
// 			},
// 		},
// 	}
//
// 	for _, tc := range tests {
// 		t.Run(tc.name, func(t *testing.T) {
// 			bus, err := tc.build()
// 			require.NoError(t, err, "an EventBus interface with no config must get the default config")
// 			require.NotNil(t, bus, "a bus must be returned")
// 			assert.NoError(t, bus.Close(ctx), "the default bus must close and stop its own pool")
// 		})
// 	}
// }
