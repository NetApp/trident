// Copyright 2026 NetApp, Inc. All Rights Reserved.

package eventbus

import (
	"context"
	"errors"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	mockeventbus "github.com/netapp/trident/mocks/mock_pkg/mock_eventbus"
	mockworkerpool "github.com/netapp/trident/mocks/mock_pkg/mock_workerpool"
	"github.com/netapp/trident/pkg/eventbus/mutexbus/simple"
	"github.com/netapp/trident/pkg/eventbus/types"
	"github.com/netapp/trident/pkg/workerpool"
	"github.com/netapp/trident/pkg/workerpool/ants"
	workerpooltypes "github.com/netapp/trident/pkg/workerpool/types"
	tridenterrors "github.com/netapp/trident/utils/errors"
)

// unsupportedConfig satisfies types.Config but is not a config any bus
// implementation understands.
type unsupportedConfig struct {
	pool workerpooltypes.Pool
}

func (*unsupportedConfig) EventBusConfig()                           {}
func (c *unsupportedConfig) GetWorkerPool() workerpooltypes.Pool     { return c.pool }
func (c *unsupportedConfig) SetWorkerPool(pool workerpooltypes.Pool) { c.pool = pool }
func (c *unsupportedConfig) Copy() types.Config                      { return &unsupportedConfig{pool: c.pool} }

// startedPool returns a started worker pool with a distinctive capacity, shut down when the test ends.
func startedPool(t *testing.T, workers int) workerpooltypes.Pool {
	t.Helper()
	ctx := context.Background()
	pool, err := workerpool.New[workerpooltypes.Pool](ctx, ants.NewConfig(ants.WithNumWorkers(workers)))
	require.NoError(t, err, "a worker pool must build")
	require.NoError(t, pool.Start(ctx), "a worker pool must start")
	t.Cleanup(func() { assert.NoError(t, pool.Shutdown(ctx), "the test pool must shut down") })
	return pool
}

// isUnsupportedConfigError is an assertErr that requires an UnsupportedConfigError.
func isUnsupportedConfigError(t assert.TestingT, err error, msgAndArgs ...any) bool {
	return assert.True(t, tridenterrors.IsUnsupportedConfigError(err), msgAndArgs...)
}

// TestNewManager_OwnsPool pins that a manager without options creates and starts its own pool and shuts it
// down with itself.
func TestNewManager_OwnsPool(t *testing.T) {
	ctx := context.Background()

	mgr, err := NewManager(ctx)
	require.NoError(t, err, "a default manager must build")
	require.NotNil(t, mgr, "a default manager must be returned")
	// Shutdown is a no-op once the manager is closed, so this only stops the pool when an assert below fails.
	t.Cleanup(func() { assert.NoError(t, mgr.Shutdown(ctx), "the manager must shut down on cleanup") })

	pool := mgr.Pool()
	require.NotNil(t, pool, "a default manager must have a pool")
	assert.True(t, mgr.ownsPool, "a default manager must own its pool")
	assert.True(t, pool.IsStarted(), "an owned pool must be started")
	assert.False(t, mgr.IsClosed(), "a new manager must be open")

	require.NoError(t, mgr.Shutdown(ctx), "the manager must shut down cleanly")
	assert.True(t, mgr.IsClosed(), "a shut-down manager must report closed")
	assert.True(t, pool.IsClosed(), "an owned pool must be shut down with the manager")
	assert.Nil(t, mgr.Pool(), "a shut-down manager must not hand out its pool")
}

// TestNewManager_Options pins that an external pool and a bus config template are kept as given, and that the
// external pool is neither started nor shut down by the manager.
func TestNewManager_Options(t *testing.T) {
	ctx := context.Background()
	mockCtrl := gomock.NewController(t)
	pool := mockworkerpool.NewMockPool(mockCtrl)
	template := simple.NewConfig(simple.WithNoHooks())

	// An external pool is neither started nor shut down by the manager.
	mgr, err := NewManager(ctx, WithWorkerPool(pool), WithBusConfigTemplate(template))
	require.NoError(t, err, "a manager with options must build")

	assert.Same(t, pool, mgr.Pool(), "the manager must use the external pool")
	assert.False(t, mgr.ownsPool, "the manager must not own an external pool")
	assert.Same(t, template, mgr.busConfigTemplate, "the manager must keep the bus config template")
	assert.NoError(t, mgr.Shutdown(ctx), "the manager must shut down without touching the external pool")
}

// TestEventManager_Register pins that an open manager registers buses and closes them on shutdown, and that a
// closed manager rejects new buses.
func TestEventManager_Register(t *testing.T) {
	ctx := context.Background()
	mockCtrl := gomock.NewController(t)
	pool := mockworkerpool.NewMockPool(mockCtrl)
	bus := mockeventbus.NewMockEventBus[string](mockCtrl)

	mgr, err := NewManager(ctx, WithWorkerPool(pool))
	require.NoError(t, err, "a manager with an external pool must build")

	assert.True(t, mgr.Register(bus), "an open manager must accept a bus")
	assert.Len(t, mgr.buses, 1, "the registered bus must be tracked")

	bus.EXPECT().Close(ctx).Return(nil).Times(1)
	require.NoError(t, mgr.Shutdown(ctx), "the manager must close its bus on shutdown")

	assert.False(t, mgr.Register(bus), "a closed manager must not accept buses")
	assert.Empty(t, mgr.buses, "a closed manager must not track buses")
}

// TestEventManager_Shutdown pins that shutdown closes every bus, shuts down only an owned pool, collects every
// error, and is a no-op the second time.
func TestEventManager_Shutdown(t *testing.T) {
	ctx := context.Background()
	busErr := errors.New("bus close failed")
	poolErr := errors.New("pool shutdown failed")

	tests := []struct {
		name       string
		ownsPool   bool
		busErrs    []error
		poolErr    error
		wantErrs   []error
		poolCloses int
	}{
		{
			name:       "owned pool and buses close cleanly",
			ownsPool:   true,
			busErrs:    []error{nil, nil},
			poolCloses: 1,
		},
		{
			name:       "external pool is left running",
			ownsPool:   false,
			busErrs:    []error{nil},
			poolCloses: 0,
		},
		{
			name:       "all errors are collected",
			ownsPool:   true,
			busErrs:    []error{busErr, nil, busErr},
			poolErr:    poolErr,
			wantErrs:   []error{busErr, poolErr},
			poolCloses: 1,
		},
		{
			name:       "bus errors without an owned pool",
			ownsPool:   false,
			busErrs:    []error{busErr},
			wantErrs:   []error{busErr},
			poolCloses: 0,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mockCtrl := gomock.NewController(t)
			pool := mockworkerpool.NewMockPool(mockCtrl)
			pool.EXPECT().Shutdown(ctx).Return(tc.poolErr).Times(tc.poolCloses)

			mgr := &EventManager{pool: pool, ownsPool: tc.ownsPool}
			for _, closeErr := range tc.busErrs {
				bus := mockeventbus.NewMockEventBus[string](mockCtrl)
				bus.EXPECT().Close(ctx).Return(closeErr).Times(1)
				require.True(t, mgr.Register(bus), "an open manager must accept a bus")
			}

			err := mgr.Shutdown(ctx)
			if len(tc.wantErrs) == 0 {
				assert.NoError(t, err, "a clean shutdown must not fail")
			} else {
				for _, want := range tc.wantErrs {
					assert.ErrorIs(t, err, want, "every bus and pool error must be collected")
				}
			}

			// A second shutdown is a no-op, which the Times(1) expectations enforce.
			assert.NoError(t, mgr.Shutdown(ctx), "a second shutdown must be a no-op")
		})
	}
}

// TestNewBus pins which config and worker pool a new bus gets: the manager pool by default and for a template
// without a pool, the bus's own pool for an explicit config, and an UnsupportedConfigError for a config no bus
// understands. Every created bus is registered with the manager.
func TestNewBus(t *testing.T) {
	ctx := context.Background()
	const managerPoolSize = 113

	tests := []struct {
		name      string
		template  types.Config
		cfgs      []types.Config
		assertErr assert.ErrorAssertionFunc
		wantCap   int
	}{
		{
			name:      "default config uses the manager pool",
			assertErr: assert.NoError,
			wantCap:   managerPoolSize,
		},
		{
			name:      "nil explicit config falls back to the default",
			cfgs:      []types.Config{nil},
			assertErr: assert.NoError,
			wantCap:   managerPoolSize,
		},
		{
			name:      "template without a pool gets the manager pool injected",
			template:  simple.NewConfig(simple.WithNoHooks()),
			assertErr: assert.NoError,
			wantCap:   managerPoolSize,
		},
		{
			name:      "explicit config overrides the template and keeps its own pool",
			template:  simple.NewConfig(simple.WithNoHooks()),
			cfgs:      []types.Config{simple.NewConfig()},
			assertErr: assert.NoError,
			wantCap:   runtime.NumCPU(),
		},
		{
			name:      "unsupported explicit config",
			cfgs:      []types.Config{&unsupportedConfig{}},
			assertErr: isUnsupportedConfigError,
		},
		{
			name:      "unsupported template",
			template:  &unsupportedConfig{},
			assertErr: isUnsupportedConfigError,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			opts := []ManagerOption{WithWorkerPool(startedPool(t, managerPoolSize))}
			if tc.template != nil {
				opts = append(opts, WithBusConfigTemplate(tc.template))
			}
			mgr, err := NewManager(ctx, opts...)
			require.NoError(t, err, "a manager with an external pool must build")
			defer func() { assert.NoError(t, mgr.Shutdown(ctx), "the manager must close its buses") }()

			bus, err := NewBus[string, types.EventBus[string]](ctx, mgr, tc.cfgs...)
			if !tc.assertErr(t, err, "only an unsupported config may fail") || err != nil {
				assert.Nil(t, bus, "a failed build must not return a bus")
				assert.Empty(t, mgr.buses, "a failed build must not register a bus")
				return
			}
			require.NotNil(t, bus, "a successful build must return a bus")
			assert.Len(t, mgr.buses, 1, "the bus must be registered for shutdown")
			capacity, _, _ := bus.GetWorkerPoolStats()
			assert.Equal(t, tc.wantCap, capacity, "the bus must run on the expected worker pool")
			if tc.template != nil {
				assert.Nil(t, tc.template.GetWorkerPool(), "the template itself must not be mutated")
			}
		})
	}
}

// TestNewBus_TemplateWithPoolKeepsIt pins that a template that already names a pool keeps it instead of getting
// the manager pool injected.
func TestNewBus_TemplateWithPoolKeepsIt(t *testing.T) {
	ctx := context.Background()
	const managerPoolSize, templatePoolSize = 113, 41

	templatePool := startedPool(t, templatePoolSize)
	template := simple.NewConfig(simple.WithWorkerPoolConfig(templatePool))
	mgr, err := NewManager(ctx, WithWorkerPool(startedPool(t, managerPoolSize)), WithBusConfigTemplate(template))
	require.NoError(t, err, "a manager with a template must build")
	defer func() { assert.NoError(t, mgr.Shutdown(ctx), "the manager must close its bus") }()

	bus, err := NewBus[string, *simple.EventBus[string]](ctx, mgr)
	require.NoError(t, err, "a bus must build from the template")
	require.NotNil(t, bus, "a bus must be returned")
	capacity, _, _ := bus.GetWorkerPoolStats()
	assert.Equal(t, templatePoolSize, capacity, "the bus must run on the template's pool, not the manager's")
	assert.Same(t, templatePool, template.GetWorkerPool(), "the template must keep its pool")
}

// TestNewBus_ClosedManager pins that a closed manager refuses to create a bus.
func TestNewBus_ClosedManager(t *testing.T) {
	ctx := context.Background()

	mgr, err := NewManager(ctx)
	require.NoError(t, err, "a default manager must build")
	require.NoError(t, mgr.Shutdown(ctx), "the manager must shut down cleanly")

	bus, err := NewBus[string, types.EventBus[string]](ctx, mgr)
	assert.ErrorContains(t, err, "manager is closed", "a closed manager must refuse new buses")
	assert.Nil(t, bus, "a refused build must not return a bus")
}

// closingTemplate is a bus config template that closes its manager while NewBus copies it, which reproduces a
// Shutdown that lands between NewBus's closed check and the bus registration.
type closingTemplate struct {
	unsupportedConfig
	mgr *EventManager
}

func (c *closingTemplate) Copy() types.Config {
	c.mgr.closed.Store(true)
	return simple.NewConfig(simple.WithNoHooks())
}

// TestNewBus_ManagerClosedBeforeRegister pins that a bus built while the manager shuts down is refused at
// registration: no bus is returned and none is left registered.
func TestNewBus_ManagerClosedBeforeRegister(t *testing.T) {
	ctx := context.Background()

	template := &closingTemplate{}
	mgr, err := NewManager(ctx, WithWorkerPool(startedPool(t, 5)), WithBusConfigTemplate(template))
	require.NoError(t, err, "a manager with an external pool must build")
	template.mgr = mgr

	bus, err := NewBus[string, types.EventBus[string]](ctx, mgr)
	assert.ErrorContains(t, err, "cannot register bus", "a manager closed before registration must refuse the bus")
	assert.Nil(t, bus, "a refused bus must not be returned")
	assert.Empty(t, mgr.buses, "a refused bus must not stay registered")
	assert.True(t, mgr.IsClosed(), "the manager must stay closed")
}
