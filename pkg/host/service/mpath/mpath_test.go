// Copyright 2026 NetApp, Inc. All Rights Reserved.

package mpath

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netapp/trident/pkg/host/adapter/block"
	"github.com/netapp/trident/pkg/host/adapter/multipath"
	tridenterrors "github.com/netapp/trident/utils/errors"
	"github.com/netapp/trident/utils/models"
)

type stubBlock struct {
	block.Adapter

	mu            sync.Mutex
	byDMUUID      func(ctx context.Context, uuid string) (*block.Device, error)
	byName        func(ctx context.Context, name string) (*block.Device, error)
	holders       func(ctx context.Context, name string) ([]string, error)
	flush         func(ctx context.Context, path string) error
	removeByUUID  func(ctx context.Context, uuid string, force bool) error
	flushCalls    int
	removedUUID   string
	removedForce  bool
	removeInvoked int
}

func (b *stubBlock) DeviceByDMUUID(ctx context.Context, uuid string) (*block.Device, error) {
	return b.byDMUUID(ctx, uuid)
}

func (b *stubBlock) DeviceByName(ctx context.Context, name string) (*block.Device, error) {
	return b.byName(ctx, name)
}

func (b *stubBlock) Holders(ctx context.Context, name string) ([]string, error) {
	return b.holders(ctx, name)
}

func (b *stubBlock) Flush(ctx context.Context, path string) error {
	b.mu.Lock()
	b.flushCalls++
	b.mu.Unlock()
	if b.flush == nil {
		return nil
	}
	return b.flush(ctx, path)
}

func (b *stubBlock) RemoveByDMUUID(ctx context.Context, uuid string, force bool) error {
	b.mu.Lock()
	b.removeInvoked++
	b.removedUUID = uuid
	b.removedForce = force
	b.mu.Unlock()
	if b.removeByUUID == nil {
		return nil
	}
	return b.removeByUUID(ctx, uuid, force)
}

type stubMpath struct {
	multipath.Adapter

	config      func(ctx context.Context) (string, error)
	flush       func(ctx context.Context, path string) (string, error)
	resize      func(ctx context.Context, name string) error
	failPath    func(ctx context.Context, name string) error
	usable      func(ctx context.Context, path string) error
	flushCalls  int
	resizeCalls int
	flushedPath string
	resizedName string
	failedName  string
}

func (m *stubMpath) Config(ctx context.Context) (string, error) { return m.config(ctx) }

func (m *stubMpath) Flush(ctx context.Context, path string) (string, error) {
	m.flushCalls++
	m.flushedPath = path
	if m.flush == nil {
		return "", nil
	}
	return m.flush(ctx, path)
}

func (m *stubMpath) Check(ctx context.Context, devicePath string) error {
	if m.usable == nil {
		return nil
	}
	return m.usable(ctx, devicePath)
}

func (m *stubMpath) Resize(ctx context.Context, name string) error {
	m.resizeCalls++
	m.resizedName = name
	if m.resize == nil {
		return nil
	}
	return m.resize(ctx, name)
}

func (m *stubMpath) FailPath(ctx context.Context, name string) error {
	m.failedName = name
	return m.failPath(ctx, name)
}

func inUseErr() error { return fmt.Errorf("wrapped: %w", multipath.NewFlushDeviceInUseErrorForTest()) }
func goneErr() error {
	return fmt.Errorf("wrapped: %w", multipath.NewFlushDeviceAlreadyGoneErrorForTest())
}
func notFoundErr() error         { return block.NewDeviceNotFoundErrorForTest("dm-0") }
func serialUUID(s string) string { return "mpath-3600a0980" + hex.EncodeToString([]byte(s)) }

func newSvc(b *stubBlock, m *stubMpath, opts ...Option) *service {
	s := New(m, b, opts...).(*service)
	s.expandInterval = time.Millisecond
	return s
}

func TestParseFindMultipathsValue(t *testing.T) {
	tests := []struct {
		name, in, want string
	}{
		{"empty", "", ""},
		{"absent", "defaults {\n\tpolling_interval 5\n}\n", ""},
		{"no", "defaults {\n\tfind_multipaths no\n}", "no"},
		{"off normalized", "\tfind_multipaths off\n", "no"},
		{"on normalized", "find_multipaths on\n", "yes"},
		{"yes quoted", "  find_multipaths \"yes\"\n", "yes"},
		{"smart single quoted", "find_multipaths 'smart'\n", "smart"},
		{"greedy", "find_multipaths greedy", "greedy"},
		{"strict", "find_multipaths strict\n", "strict"},
		{"commented out", "# find_multipaths yes\n", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, parseFindMultipathsValue(tt.in))
		})
	}
}

func TestNew_Defaults(t *testing.T) {
	s := New(multipath.NewDefault(), block.NewDefault()).(*service)
	assert.NotNil(t, s.block)
	assert.NotNil(t, s.mpath)
	assert.Equal(t, expandMapInterval, s.expandInterval)
}

func TestNew_PanicsOnNilDependency(t *testing.T) {
	assert.PanicsWithValue(t, msgFailedConstructor+": nil multipath adapter", func() { New(nil, block.NewDefault()) })
	assert.PanicsWithValue(t, msgFailedConstructor+": nil block adapter", func() { New(multipath.NewDefault(), nil) })
}

func TestPreChecks(t *testing.T) {
	tests := []struct {
		name    string
		config  string
		err     error
		wantErr string
	}{
		{"config error", "", errors.New("boom"), "multipathd is not running"},
		{
			"yes rejected", "find_multipaths yes", nil,
			"multipathd: unsupported find_multipaths: yes value; please set the value to no in /etc/multipath.conf file",
		},
		{
			"smart rejected", "find_multipaths smart", nil,
			"multipathd: unsupported find_multipaths: smart value; please set the value to no in /etc/multipath.conf file",
		},
		{
			"on rejected", "find_multipaths on", nil,
			"multipathd: unsupported find_multipaths: yes value; please set the value to no in /etc/multipath.conf file",
		},
		{"no ok", "find_multipaths no", nil, ""},
		{"greedy ok", "find_multipaths greedy", nil, ""},
		{"unset ok", "defaults {}", nil, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := &stubMpath{config: func(context.Context) (string, error) { return tt.config, tt.err }}
			err := newSvc(&stubBlock{}, m).PreChecks(context.Background())
			if tt.wantErr == "" {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
			if tt.err != nil {
				assert.ErrorIs(t, err, tt.err)
			}
		})
	}
}

func TestDeviceByUUID(t *testing.T) {
	ctx := context.Background()

	t.Run("empty uuid", func(t *testing.T) {
		dev, err := newSvc(&stubBlock{}, &stubMpath{}).DeviceByUUID(ctx, "")
		assert.Nil(t, dev)
		assert.Error(t, err)
	})

	t.Run("success", func(t *testing.T) {
		b := &stubBlock{byDMUUID: func(_ context.Context, u string) (*block.Device, error) {
			assert.Equal(t, "mpath-abc", u)
			return block.NewSizedDMDeviceForTest("dm-3", "mapper3", "mpath-abc", 1024), nil
		}}
		dev, err := newSvc(b, &stubMpath{}).DeviceByUUID(ctx, "mpath-abc")
		require.NoError(t, err)
		assert.Equal(t, "dm-3", dev.Name())
		assert.Equal(t, "mpath-abc", dev.ID())
	})

	t.Run("not found", func(t *testing.T) {
		b := &stubBlock{byDMUUID: func(context.Context, string) (*block.Device, error) { return nil, notFoundErr() }}
		dev, err := newSvc(b, &stubMpath{}).DeviceByUUID(ctx, "mpath-abc")
		assert.Nil(t, dev)
		assert.True(t, tridenterrors.IsNotFoundError(err))
	})

	t.Run("other error", func(t *testing.T) {
		sentinel := errors.New("sysfs broke")
		b := &stubBlock{byDMUUID: func(context.Context, string) (*block.Device, error) { return nil, sentinel }}
		dev, err := newSvc(b, &stubMpath{}).DeviceByUUID(ctx, "mpath-abc")
		assert.Nil(t, dev)
		assert.ErrorIs(t, err, sentinel)
		assert.False(t, tridenterrors.IsNotFoundError(err))
	})
}

func mpathHolder(name, uuid string) *block.Device {
	return block.NewSizedDMDeviceForTest(name, "map-"+name, uuid, 4096)
}

func TestEnsureDevice_InputValidation(t *testing.T) {
	s := newSvc(&stubBlock{}, &stubMpath{})
	_, err := s.EnsureDevice(context.Background(), nil, "serial")
	assert.Error(t, err)
	_, err = s.EnsureDevice(context.Background(), []string{"sda"}, "")
	assert.Error(t, err)
}

func TestEnsureDevice_Found(t *testing.T) {
	uuid := serialUUID("SERIAL123")
	b := &stubBlock{
		holders: func(_ context.Context, name string) ([]string, error) {
			if name == "sda" {
				return nil, errors.New("holders failed")
			}
			return []string{"dm-bad", "dm-nil", "sdx", "dm-9"}, nil
		},
		byName: func(_ context.Context, name string) (*block.Device, error) {
			switch name {
			case "dm-bad":
				return nil, errors.New("read failed")
			case "dm-nil":
				return nil, nil
			case "sdx":
				return block.NewDeviceForTest("sdx"), nil
			default:
				return mpathHolder(name, uuid), nil
			}
		},
	}
	s := newSvc(b, &stubMpath{})
	dev, err := s.EnsureDevice(context.Background(), []string{"sda", "sdb"}, "SERIAL123")
	require.NoError(t, err)
	assert.Equal(t, "dm-9", dev.Name())
	assert.Equal(t, uuid, dev.ID())
}

func TestEnsureDevice_NotFoundTimesOut(t *testing.T) {
	b := &stubBlock{
		holders: func(context.Context, string) ([]string, error) { return nil, nil },
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	dev, err := newSvc(b, &stubMpath{}).EnsureDevice(ctx, []string{"sda"}, "S")
	assert.Nil(t, dev)
	assert.ErrorIs(t, err, context.DeadlineExceeded)
}

func TestEnsureDevice_AppearsAfterPolling(t *testing.T) {
	t.Parallel()
	uuid := serialUUID("S1")
	var calls int
	b := &stubBlock{
		holders: func(context.Context, string) ([]string, error) {
			calls++
			if calls < 2 {
				return nil, nil
			}
			return []string{"dm-1"}, nil
		},
		byName: func(_ context.Context, name string) (*block.Device, error) { return mpathHolder(name, uuid), nil },
	}
	dev, err := newSvc(b, &stubMpath{}).EnsureDevice(context.Background(), []string{"sda"}, "S1")
	require.NoError(t, err)
	assert.Equal(t, "dm-1", dev.Name())
	assert.Equal(t, 2, calls)
}

func TestEnsureDevice_SerialMismatch(t *testing.T) {
	uuid := serialUUID("OTHER")
	flushID := strings.TrimPrefix(strings.ToLower(uuid), "mpath-")
	holders := func(context.Context, string) ([]string, error) { return []string{"dm-2"}, nil }
	byName := func(_ context.Context, name string) (*block.Device, error) { return mpathHolder(name, uuid), nil }
	byDMUUID := func(_ context.Context, id string) (*block.Device, error) {
		if id == uuid {
			return mpathHolder("dm-2", uuid), nil
		}
		return nil, notFoundErr()
	}

	tests := []struct {
		name      string
		flushErr  error
		wantIs    bool
		wantBusy  bool
		wantFlush int
	}{
		{"flush ok", nil, false, false, 1},
		{"flush already gone", goneErr(), false, false, 1},
		{"flush in use", inUseErr(), false, true, 1},
		{"flush other error", errors.New("flush broke"), true, false, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := &stubMpath{flush: func(context.Context, string) (string, error) { return "", tt.flushErr }}
			s := newSvc(&stubBlock{holders: holders, byName: byName, byDMUUID: byDMUUID}, m)
			if tt.name == "flush in use" {
				s = newSvc(
					&stubBlock{holders: holders, byName: byName, byDMUUID: byDMUUID},
					m,
					WithFlushTimeout(40*time.Millisecond),
				)
			}
			dev, err := s.EnsureDevice(context.Background(), []string{"sda"}, "WANTED")
			assert.Nil(t, dev)
			require.Error(t, err)
			if tt.wantIs {
				assert.ErrorIs(t, err, tt.flushErr)
			}
			assert.GreaterOrEqual(t, m.flushCalls, tt.wantFlush)
			assert.Equal(t, flushID, m.flushedPath)
			assert.Equal(t, tt.wantBusy, tridenterrors.IsBusyDeviceError(err))
		})
	}
}

func TestVerifySerial(t *testing.T) {
	s := newSvc(&stubBlock{}, &stubMpath{})
	ctx := context.Background()
	assert.NoError(t, s.verifySerial(ctx, nil, "x"))
	dev := NewDeviceForTest("dm-1", "m", "MPATH-"+hex.EncodeToString([]byte("abc")), 1)
	assert.NoError(t, s.verifySerial(ctx, dev, ""))
	assert.NoError(t, s.verifySerial(ctx, dev, "abc"))
	assert.Error(t, s.verifySerial(ctx, dev, "zzz"))
}

const flushUUID = "mpath-flush1"

func flushDevice() *block.Device {
	return block.NewMapperDeviceForTest("dm-4", flushUUID, "sda")
}

func flushBlock() *stubBlock {
	return &stubBlock{
		byDMUUID: func(context.Context, string) (*block.Device, error) { return flushDevice(), nil },
	}
}

func TestEnsureFlush_EmptyUUID(t *testing.T) {
	err := newSvc(&stubBlock{}, &stubMpath{}).EnsureFlush(context.Background(), "", false)
	assert.Error(t, err)
}

func TestEnsureFlush_AlreadyGone(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name   string
		mutate func(b *stubBlock)
	}{
		{"dm uuid lookup not found", func(b *stubBlock) {
			b.byDMUUID = func(context.Context, string) (*block.Device, error) { return nil, notFoundErr() }
		}},
		{"multipath reports map already gone", func(b *stubBlock) {}},
	}
	for _, tt := range tests {
		for _, force := range []bool{false, true} {
			t.Run(tt.name, func(t *testing.T) {
				b := flushBlock()
				tt.mutate(b)
				m := &stubMpath{}
				if tt.name == "multipath reports map already gone" {
					m.flush = func(context.Context, string) (string, error) { return "", goneErr() }
				}
				require.NoError(t, newSvc(b, m).EnsureFlush(ctx, flushUUID, force))
				if tt.name == "dm uuid lookup not found" {
					assert.Zero(t, m.flushCalls)
				}
			})
		}
	}
}

func TestEnsureFlush_LookupError(t *testing.T) {
	sentinel := errors.New("lookup failed")
	for _, force := range []bool{false, true} {
		b := flushBlock()
		b.byDMUUID = func(context.Context, string) (*block.Device, error) { return nil, sentinel }
		s := newSvc(b, &stubMpath{})
		err := s.EnsureFlush(context.Background(), flushUUID, force)
		assert.ErrorIs(t, err, sentinel)
	}
}

func TestEnsureFlush_Success(t *testing.T) {
	b := flushBlock()
	m := &stubMpath{}
	require.NoError(t, newSvc(b, m).EnsureFlush(context.Background(), flushUUID, false))
	assert.Equal(t, 1, m.flushCalls)
	assert.Equal(t, "flush1", m.flushedPath, "flush must use WWID (dm UUID without mpath-), not /dev/dm-N")
	assert.Zero(t, b.flushCalls, "blockdev --flushbufs must not run; multipath -f owns map flush")
}

func TestEnsureFlush_UsablePathCheck(t *testing.T) {
	ctx := context.Background()
	noUsablePaths := func(context.Context, string) error { return multipath.NewNoUsablePathsErrorForTest() }

	t.Run("a usable path is flushed", func(t *testing.T) {
		m := &stubMpath{}
		require.NoError(t, newSvc(flushBlock(), m).EnsureFlush(ctx, flushUUID, false))
		assert.Equal(t, 1, m.flushCalls)
	})

	t.Run("no usable paths is reported without a flush", func(t *testing.T) {
		m := &stubMpath{usable: noUsablePaths}
		err := newSvc(flushBlock(), m).EnsureFlush(ctx, flushUUID, false)
		assert.True(t, IsNoUsablePathsError(err))
		assert.Zero(t, m.flushCalls)
	})

	t.Run("a map without paths has no usable paths and is not checked", func(t *testing.T) {
		b := flushBlock()
		b.byDMUUID = func(context.Context, string) (*block.Device, error) {
			return block.NewMapperDeviceForTest("dm-4", flushUUID), nil
		}
		m := &stubMpath{usable: func(context.Context, string) error {
			t.Fatal("Check must not run without paths")
			return nil
		}}
		err := newSvc(b, m).EnsureFlush(ctx, flushUUID, false)
		assert.True(t, IsNoUsablePathsError(err))
		assert.Zero(t, m.flushCalls)
	})

	t.Run("a failed check is returned without a flush", func(t *testing.T) {
		checkErr := errors.New("check failed")
		m := &stubMpath{usable: func(context.Context, string) error { return checkErr }}
		err := newSvc(flushBlock(), m).EnsureFlush(ctx, flushUUID, false)
		assert.ErrorIs(t, err, checkErr)
		assert.False(t, IsNoUsablePathsError(err))
		assert.Zero(t, m.flushCalls)
	})

	t.Run("force flushes without usable paths", func(t *testing.T) {
		m := &stubMpath{usable: noUsablePaths}
		require.NoError(t, newSvc(flushBlock(), m).EnsureFlush(ctx, flushUUID, true))
		assert.Equal(t, 1, m.flushCalls)
	})

	t.Run("a failed forced flush without usable paths reports no usable paths and the flush error", func(t *testing.T) {
		flushErr := errors.New("multipath -f failed")
		m := &stubMpath{
			usable: noUsablePaths,
			flush:  func(context.Context, string) (string, error) { return "", flushErr },
		}
		err := newSvc(flushBlock(), m).EnsureFlush(ctx, flushUUID, true)
		assert.True(t, IsNoUsablePathsError(err))
		assert.ErrorIs(t, err, flushErr)
	})

	t.Run("a failed forced flush with a usable path returns only the flush error", func(t *testing.T) {
		flushErr := errors.New("multipath -f failed")
		m := &stubMpath{flush: func(context.Context, string) (string, error) { return "", flushErr }}
		err := newSvc(flushBlock(), m).EnsureFlush(ctx, flushUUID, true)
		assert.ErrorIs(t, err, flushErr)
		assert.False(t, IsNoUsablePathsError(err))
	})
}

func TestEnsureFlush_GoneDevice(t *testing.T) {
	b := flushBlock()
	b.byDMUUID = func(context.Context, string) (*block.Device, error) { return nil, notFoundErr() }
	m := &stubMpath{}
	require.NoError(t, newSvc(b, m).EnsureFlush(context.Background(), flushUUID, false))
	assert.Zero(t, m.flushCalls)
}

func TestTryFlush_UsesWWIDNotPath(t *testing.T) {
	ctx := context.Background()
	b := flushBlock()
	m := &stubMpath{}
	require.NoError(t, newSvc(b, m).tryFlush(ctx, flushUUID))
	assert.Equal(t, "flush1", m.flushedPath)
	assert.NotEqual(t, "/dev/dm-4", m.flushedPath)
	assert.Zero(t, b.flushCalls)
}

func TestTryFlush_SkipsDeviceByNameReverify(t *testing.T) {
	b := &stubBlock{
		byDMUUID: func(context.Context, string) (*block.Device, error) { return flushDevice(), nil },
		byName: func(context.Context, string) (*block.Device, error) {
			t.Fatal("DeviceByName must not be called from tryFlush")
			return nil, nil
		},
	}
	m := &stubMpath{}
	require.NoError(t, newSvc(b, m).tryFlush(context.Background(), flushUUID))
	assert.Equal(t, "flush1", m.flushedPath)
}

func TestEnsureFlush_MpathFlushError(t *testing.T) {
	sentinel := errors.New("multipath -f failed")
	tests := []struct {
		name    string
		err     error
		force   bool
		wantErr bool
	}{
		{"already gone", goneErr(), false, false},
		{"already gone forced", goneErr(), true, false},
		{"other error", sentinel, false, true},
		{"other error forced", sentinel, true, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := &stubMpath{flush: func(context.Context, string) (string, error) { return "", tt.err }}
			s := newSvc(flushBlock(), m)
			err := s.EnsureFlush(context.Background(), flushUUID, tt.force)
			if tt.wantErr {
				assert.ErrorIs(t, err, sentinel)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestEnsureFlush_InUseTimeout(t *testing.T) {
	newCtx := func() (context.Context, context.CancelFunc) {
		return context.WithTimeout(context.Background(), 30*time.Millisecond)
	}
	m := func() *stubMpath {
		return &stubMpath{flush: func(context.Context, string) (string, error) { return "", inUseErr() }}
	}

	t.Run("not forced returns the error", func(t *testing.T) {
		ctx, cancel := newCtx()
		defer cancel()
		s := newSvc(flushBlock(), m())
		err := s.EnsureFlush(ctx, flushUUID, false)
		require.Error(t, err)
		assert.True(t, multipath.IsFlushDeviceInUseError(err))
	})
	t.Run("forced polls then returns the error", func(t *testing.T) {
		ctx, cancel := newCtx()
		defer cancel()
		mp := m()
		err := newSvc(flushBlock(), mp, WithFlushTimeout(40*time.Millisecond)).EnsureFlush(ctx, flushUUID, true)
		assert.True(t, multipath.IsFlushDeviceInUseError(err))
		assert.GreaterOrEqual(t, mp.flushCalls, 1)
	})
	// A long CSI-style parent deadline must not let busy flush poll past flushTimeout.
	t.Run("flushTimeout caps a long parent deadline", func(t *testing.T) {
		parent, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		start := time.Now()
		err := newSvc(flushBlock(), m(), WithFlushTimeout(40*time.Millisecond)).
			EnsureFlush(parent, flushUUID, false)
		elapsed := time.Since(start)

		require.Error(t, err)
		assert.Less(t, elapsed, 500*time.Millisecond, "poll must stop at flushTimeout, not the parent deadline")
	})
}

func TestEnsureFlush_InUseThenSuccess(t *testing.T) {
	t.Parallel()
	calls := 0
	m := &stubMpath{flush: func(context.Context, string) (string, error) {
		calls++
		if calls == 1 {
			return "", inUseErr()
		}
		return "", nil
	}}
	require.NoError(t, newSvc(flushBlock(), m).EnsureFlush(context.Background(), flushUUID, false))
	assert.Equal(t, 2, calls)
}

func TestEnsureFlush_InUseThenOtherError(t *testing.T) {
	t.Parallel()
	sentinel := errors.New("fatal during poll")
	calls := 0
	m := &stubMpath{flush: func(context.Context, string) (string, error) {
		calls++
		if calls == 1 {
			return "", inUseErr()
		}
		return "", sentinel
	}}
	err := newSvc(flushBlock(), m).EnsureFlush(context.Background(), flushUUID, false)
	assert.ErrorIs(t, err, sentinel)
}

func TestEnsureFlush_InUseThenInUseThenSuccess(t *testing.T) {
	t.Parallel()
	calls := 0
	m := &stubMpath{flush: func(context.Context, string) (string, error) {
		calls++
		if calls < 3 {
			return "", inUseErr()
		}
		return "", nil
	}}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, newSvc(flushBlock(), m).EnsureFlush(ctx, flushUUID, false))
	assert.Equal(t, 3, calls)
}

func TestFailPath(t *testing.T) {
	sentinel := errors.New("fail path error")
	for _, err := range []error{nil, sentinel} {
		m := &stubMpath{failPath: func(context.Context, string) error { return err }}
		got := newSvc(&stubBlock{}, m).FailPath(context.Background(), "sdb")
		assert.Equal(t, err, got)
		assert.Equal(t, "sdb", m.failedName)
	}
}

const expandUUID = "mpath-expand1"

func sizedMpath(size uint64) *block.Device {
	return block.NewSizedDMDeviceForTest("dm-5", "m5", expandUUID, size)
}

func TestEnsureExpand_ZeroTarget(t *testing.T) {
	err := newSvc(&stubBlock{}, &stubMpath{}).EnsureExpand(context.Background(), expandUUID, 0)
	assert.Error(t, err)
}

func TestEnsureExpand_ResizesThenConverges(t *testing.T) {
	sizes := []uint64{100, 100, 200, 200, 200, 200}
	i := 0
	b := &stubBlock{byDMUUID: func(context.Context, string) (*block.Device, error) {
		sz := sizes[min(i, len(sizes)-1)]
		i++
		return sizedMpath(sz), nil
	}}
	resizeErr := errors.New("resize failed once")
	m := &stubMpath{resize: func(context.Context, string) error {
		if i == 1 {
			return resizeErr
		}
		return nil
	}}
	require.NoError(t, newSvc(b, m).EnsureExpand(context.Background(), expandUUID, 200))
	assert.Equal(t, 2, m.resizeCalls)
	assert.Equal(t, "m5", m.resizedName)
	assert.GreaterOrEqual(t, i, 5)
}

func TestEnsureExpand_AlreadyAtTarget(t *testing.T) {
	b := &stubBlock{byDMUUID: func(context.Context, string) (*block.Device, error) { return sizedMpath(500), nil }}
	m := &stubMpath{}
	require.NoError(t, newSvc(b, m).EnsureExpand(context.Background(), expandUUID, 400))
	assert.Zero(t, m.resizeCalls)
}

func TestEnsureExpand_DeviceChangeResetsStableReads(t *testing.T) {
	calls := 0
	b := &stubBlock{byDMUUID: func(context.Context, string) (*block.Device, error) {
		calls++
		if calls == 3 {
			return block.NewSizedDMDeviceForTest("dm-5", "m5", expandUUID, 300), nil
		}
		return sizedMpath(200), nil
	}}
	require.NoError(t, newSvc(b, &stubMpath{}).EnsureExpand(context.Background(), expandUUID, 200))
	assert.Equal(t, 6, calls)
}

func TestEnsureExpand_LookupErrorRetriesThenTimesOut(t *testing.T) {
	calls := 0
	b := &stubBlock{byDMUUID: func(context.Context, string) (*block.Device, error) {
		calls++
		return nil, notFoundErr()
	}}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	err := newSvc(b, &stubMpath{}).EnsureExpand(ctx, expandUUID, 100)
	require.Error(t, err)
	assert.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Greater(t, calls, 1)
}

func TestEnsureExpand_UndersizedTimesOut(t *testing.T) {
	b := &stubBlock{byDMUUID: func(context.Context, string) (*block.Device, error) { return sizedMpath(10), nil }}
	m := &stubMpath{}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	err := newSvc(b, m).EnsureExpand(ctx, expandUUID, 100)
	require.Error(t, err)
	assert.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Greater(t, m.resizeCalls, 1)
}

func TestEnsureExpand_NoMapperInfo(t *testing.T) {
	b := &stubBlock{byDMUUID: func(context.Context, string) (*block.Device, error) {
		return block.NewDeviceForTest("dm-5"), nil
	}}
	err := newSvc(b, &stubMpath{}).EnsureExpand(context.Background(), expandUUID, 100)
	assert.Error(t, err)
}

func TestEnsureExpand_NotMpath(t *testing.T) {
	b := &stubBlock{byDMUUID: func(context.Context, string) (*block.Device, error) {
		return block.NewCryptDeviceForTest("dm-5", "luks", "CRYPT-LUKS2-abc"), nil
	}}
	err := newSvc(b, &stubMpath{}).EnsureExpand(context.Background(), expandUUID, 100)
	assert.Error(t, err)
}

func ghostBlock(dev *block.Device, err error) *stubBlock {
	return &stubBlock{
		byDMUUID:     func(context.Context, string) (*block.Device, error) { return dev, err },
		removeByUUID: func(context.Context, string, bool) error { return nil },
	}
}

func TestRemoveGhostDevice(t *testing.T) {
	ctx := context.Background()
	uuid := serialUUID("SER42")
	removeErr := errors.New("dmsetup remove failed")
	lookupErr := errors.New("sysfs lookup failed")

	tests := []struct {
		name       string
		dev        *block.Device
		lookupErr  error
		removeErr  error
		serial     string
		wantErr    bool
		wantErrIs  error
		notFound   bool
		wantRemove bool
	}{
		{name: "success with serial", dev: block.NewMapperDeviceForTest("dm-7", uuid), serial: "SER42", wantRemove: true},
		{name: "success empty serial", dev: block.NewMapperDeviceForTest("dm-7", uuid), serial: "", wantRemove: true},
		{name: "not found", lookupErr: notFoundErr(), notFound: true, wantErr: true},
		{name: "lookup error", lookupErr: lookupErr, wantErr: true, wantErrIs: lookupErr},
		{name: "has slaves", dev: block.NewMapperDeviceForTest("dm-7", uuid, "sda", "sdb"), wantErr: true},
		{
			name: "missing mpath prefix", dev: block.NewMapperDeviceForTest("dm-7", "CRYPT-"+hexOf("SER42")),
			serial: "SER42", wantErr: true,
		},
		{name: "serial hex not in uuid", dev: block.NewMapperDeviceForTest("dm-7", uuid), serial: "OTHER", wantErr: true},
		{
			name: "remove error", dev: block.NewMapperDeviceForTest("dm-7", uuid), removeErr: removeErr,
			serial: "SER42", wantRemove: true, wantErrIs: removeErr, wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := ghostBlock(tt.dev, tt.lookupErr)
			b.removeByUUID = func(context.Context, string, bool) error { return tt.removeErr }
			err := newSvc(b, &stubMpath{}).RemoveGhostDevice(ctx, "mpath-anything", tt.serial)
			if tt.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			if tt.wantErrIs != nil {
				assert.ErrorIs(t, err, tt.wantErrIs)
			}
			assert.Equal(t, tt.notFound, tridenterrors.IsNotFoundError(err))
			if tt.wantRemove {
				assert.Equal(t, 1, b.removeInvoked)
				assert.Equal(t, uuid, b.removedUUID)
				assert.True(t, b.removedForce)
			} else {
				assert.Zero(t, b.removeInvoked)
			}
		})
	}
}

func hexOf(s string) string {
	const digits = "0123456789abcdef"
	var sb strings.Builder
	for _, c := range []byte(s) {
		sb.WriteByte(digits[c>>4])
		sb.WriteByte(digits[c&0xf])
	}
	return sb.String()
}

func TestDevice_Accessors(t *testing.T) {
	d := NewDeviceForTest("dm-3", "mapper3", "mpath-uuid3", 2048)
	assert.Equal(t, "mpath-uuid3", d.ID())
	assert.Equal(t, models.BlockDeviceMpath, d.Type())
	assert.Equal(t, "dm-3", d.Name())
	assert.Equal(t, "/dev/dm-3", d.Path())
	assert.Equal(t, "mapper3", d.MapperName())
	assert.Equal(t, "/dev/mapper/mapper3", d.MapperPath())
	assert.Equal(t, "", d.SourceID())
	assert.Equal(t, uint64(2048), d.Size())
	assert.Contains(t, d.String(), "type: "+string(models.BlockDeviceMpath))
	assert.Contains(t, d.String(), "dm-3")
	assert.Equal(t, models.BlockDeviceInfo{ID: "mpath-uuid3", Name: "mapper3", Type: models.BlockDeviceMpath}, d.Info())
}

func TestDevice_SourceID(t *testing.T) {
	bd := block.NewNumberedDeviceForTest("dm-8", 253, 8, nil)
	d := newDevice(bd, block.NewMapperDeviceForTest("dm-8", "mpath-x").DMInfo())
	assert.Equal(t, "253:8", d.SourceID())
}
