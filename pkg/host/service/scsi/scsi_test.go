// Copyright 2026 NetApp, Inc. All Rights Reserved.

package scsi

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netapp/trident/pkg/host/adapter/block"
	"github.com/netapp/trident/pkg/host/adapter/scsi"
	tridenterrors "github.com/netapp/trident/utils/errors"
	"github.com/netapp/trident/utils/models"
)

// fakePath is a path with a fixed state and size.
type fakePath struct {
	name string
	st   scsi.State
	sz   uint64
}

func (p fakePath) Name() string      { return p.name }
func (p fakePath) state() scsi.State { return p.st }
func (p fakePath) size() uint64      { return p.sz }

func TestUnhealthyPathsError(t *testing.T) {
	some := &ErrUnhealthyPaths{WWID: "wwid", Devices: []string{"sda", "sdb"}, Unhealthy: []string{"sdb"}}
	all := &ErrUnhealthyPaths{WWID: "wwid", Devices: []string{"sda", "sdb"}, Unhealthy: []string{"sda", "sdb"}}

	assert.False(t, some.AllUnhealthy())
	assert.True(t, all.AllUnhealthy())

	var target *ErrUnhealthyPaths
	require.ErrorAs(t, fmt.Errorf("wrapped: %w", some), &target)
	assert.Equal(t, []string{"sdb"}, target.Unhealthy)
}

// RemoveDevice with a nil device is a no-op.
func TestRemoveDevice_Nil(t *testing.T) {
	s := &service{}
	assert.NoError(t, s.RemoveDevice(context.Background(), nil))
}

// testPath is a minimal scsi.Path implementation for TestConvertPaths.
type testPath struct{ h, t int }

func (p testPath) Host() int   { return p.h }
func (p testPath) Target() int { return p.t }

// TestConvertPaths verifies that convertPaths wraps any scsi.Path implementation without data loss.
func TestConvertPaths(t *testing.T) {
	input := []testPath{{h: 1, t: 2}, {h: 3, t: 4}}
	paths := ConvertPaths(input)
	require.Len(t, paths, 2)
	for i, p := range paths {
		assert.Equal(t, input[i].Host(), p.Host())
		assert.Equal(t, input[i].Target(), p.Target())
	}
}

const (
	testHost   = 1
	testTarget = 2
	goodSerial = "serial-good"
	testWWID   = "naa.600a0980"
)

type fakeHost struct {
	mu     sync.Mutex
	devs   map[scsi.Address]*scsi.Device
	blocks map[string]*block.Device

	blockErr map[string]error
	serials  map[scsi.Address]string

	scanErr, scanAllErr, rescanErr, removeErr error
	flushErr, wwidErr, byAddrErr, serialErr   error
	addrsErr                                  error

	onScan   func(h, t, l int)
	onRescan func(a scsi.Address)
	onRemove func(a scsi.Address)

	scans, scanAlls, rescans, removes, flushes int
}

func newFakeHost() *fakeHost {
	return &fakeHost{
		devs:     map[scsi.Address]*scsi.Device{},
		blocks:   map[string]*block.Device{},
		blockErr: map[string]error{},
		serials:  map[scsi.Address]string{},
	}
}

func addrFor(lun int) scsi.Address { return scsi.NewAddressForTest(testHost, 0, testTarget, lun) }

func (h *fakeHost) add(name, wwid, serial string, lun int, st scsi.State, size uint64, holders ...string) {
	a := addrFor(lun)
	h.devs[a] = scsi.NewDeviceForTest(name, wwid, serial, a, st)
	h.serials[a] = serial
	if name == "" {
		return
	}
	if len(holders) > 0 {
		h.blocks[name] = block.NewNumberedDeviceForTest(name, 8, 0, nil, holders...)
	} else {
		h.blocks[name] = block.NewSizedDeviceForTest(name, size)
	}
}

func (h *fakeHost) addRunning(name string, lun int) {
	h.add(name, testWWID, goodSerial, lun, scsi.StateRunning, 100)
}

func (h *fakeHost) drop(a scsi.Address) {
	if d := h.devs[a]; d != nil {
		delete(h.blocks, d.Block())
	}
	delete(h.devs, a)
}

func (h *fakeHost) service() *service {
	s := New(&scsiAdapter{h: h}, &blockAdapter{h: h}).(*service)
	s.resizeInterval = time.Millisecond
	return s
}

type scsiAdapter struct {
	scsi.Adapter
	h *fakeHost
}

func (a *scsiAdapter) ScanByAddress(_ context.Context, host, _, target, lun int) error {
	a.h.mu.Lock()
	defer a.h.mu.Unlock()
	a.h.scans++
	if a.h.onScan != nil {
		a.h.onScan(host, target, lun)
	}
	return a.h.scanErr
}

func (a *scsiAdapter) ScanAll(_ context.Context, _ int) error {
	a.h.mu.Lock()
	defer a.h.mu.Unlock()
	a.h.scanAlls++
	return a.h.scanAllErr
}

func (a *scsiAdapter) AddressesForHost(_ context.Context, host int) ([]scsi.Address, error) {
	a.h.mu.Lock()
	defer a.h.mu.Unlock()
	if a.h.addrsErr != nil {
		return nil, a.h.addrsErr
	}
	var out []scsi.Address
	for addr := range a.h.devs {
		if addr.Host() == host {
			out = append(out, addr)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].LUN() < out[j].LUN() })
	return out, nil
}

func (a *scsiAdapter) DevicesByWWID(_ context.Context, wwid string) ([]*scsi.Device, error) {
	a.h.mu.Lock()
	defer a.h.mu.Unlock()
	if a.h.wwidErr != nil {
		return nil, a.h.wwidErr
	}
	var out []*scsi.Device
	for _, d := range a.h.devs {
		if d.WWID() == wwid {
			out = append(out, d)
		}
	}
	if len(out) == 0 {
		return nil, scsi.NewResourceNotFoundErrorForTest(wwid)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].LUN() < out[j].LUN() })
	return out, nil
}

func (a *scsiAdapter) DeviceByAddress(_ context.Context, host, channel, target, lun int) (*scsi.Device, error) {
	a.h.mu.Lock()
	defer a.h.mu.Unlock()
	if a.h.byAddrErr != nil {
		return nil, a.h.byAddrErr
	}
	d := a.h.devs[scsi.NewAddressForTest(host, channel, target, lun)]
	if d == nil {
		return nil, scsi.NewResourceNotFoundErrorForTest("device")
	}
	return d, nil
}

func (a *scsiAdapter) DeviceRescan(_ context.Context, host, channel, target, lun int) error {
	a.h.mu.Lock()
	defer a.h.mu.Unlock()
	a.h.rescans++
	if a.h.onRescan != nil {
		a.h.onRescan(scsi.NewAddressForTest(host, channel, target, lun))
	}
	return a.h.rescanErr
}

func (a *scsiAdapter) DeviceRemove(_ context.Context, host, channel, target, lun int) error {
	a.h.mu.Lock()
	defer a.h.mu.Unlock()
	a.h.removes++
	if a.h.onRemove != nil {
		a.h.onRemove(scsi.NewAddressForTest(host, channel, target, lun))
	}
	return a.h.removeErr
}

func (a *scsiAdapter) UnitSerialForAddress(_ context.Context, host, channel, target, lun int) (string, error) {
	a.h.mu.Lock()
	defer a.h.mu.Unlock()
	if a.h.serialErr != nil {
		return "", a.h.serialErr
	}
	return a.h.serials[scsi.NewAddressForTest(host, channel, target, lun)], nil
}

type blockAdapter struct {
	block.Adapter
	h *fakeHost
}

func (b *blockAdapter) DeviceByName(_ context.Context, name string) (*block.Device, error) {
	b.h.mu.Lock()
	defer b.h.mu.Unlock()
	if err := b.h.blockErr[name]; err != nil {
		return nil, err
	}
	d := b.h.blocks[name]
	if d == nil {
		return nil, block.NewDeviceNotFoundErrorForTest(name)
	}
	return d, nil
}

func (b *blockAdapter) Flush(_ context.Context, _ string) error {
	b.h.mu.Lock()
	defer b.h.mu.Unlock()
	b.h.flushes++
	return b.h.flushErr
}

func testPaths() []Path { return []Path{testPath{h: testHost, t: testTarget}} }

func shortCtx(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Millisecond)
	t.Cleanup(cancel)
	return ctx
}

func TestNew_Defaults(t *testing.T) {
	s := New(scsi.NewDefault(), block.NewDefault()).(*service)
	assert.NotNil(t, s.block)
	assert.NotNil(t, s.scsi)
	assert.Equal(t, resizeLUNInterval, s.resizeInterval)
}

func TestNew_PanicsOnNilDependency(t *testing.T) {
	assert.PanicsWithValue(t, msgFailedConstructor+": nil SCSI adapter", func() { New(nil, block.NewDefault()) })
	assert.PanicsWithValue(t, msgFailedConstructor+": nil block adapter", func() { New(scsi.NewDefault(), nil) })
}

func TestErrSerialMismatch_Error(t *testing.T) {
	err := &ErrSerialMismatch{Path: testPath{h: 1, t: 2}, Expected: "a", Actual: "b"}
	assert.Contains(t, err.Error(), "expected a, got b")
}

func TestDevice_Accessors(t *testing.T) {
	addr := scsi.NewAddressForTest(3, 0, 4, 7)
	sd := scsi.NewDeviceForTest("sdq", "wwid-1", "ser", addr, scsi.StateOffline)
	bd := block.NewNumberedDeviceForTest("sdq", 8, 16, nil)
	d := newDevice(bd, sd)

	assert.Equal(t, "wwid-1", d.ID())
	assert.Equal(t, "wwid-1", d.wwid())
	assert.Equal(t, models.BlockDeviceDisk, d.Type())
	assert.Equal(t, "sdq", d.Name())
	assert.Equal(t, "/dev/sdq", d.Path())
	assert.Equal(t, 7, d.LUN())
	assert.Equal(t, "8:16", d.SourceID())
	assert.Equal(t, addr, d.address())
	assert.Equal(t, scsi.StateOffline, d.state())
	assert.Equal(t, uint64(0), d.size())
	assert.False(t, d.IsHealthy())
	assert.Contains(t, d.String(), "sdq")
	assert.Equal(t, models.BlockDeviceInfo{ID: "wwid-1", Name: "sdq", Type: models.BlockDeviceDisk}, d.Info())

	running := NewDeviceForTest("sdr", "wwid-2", 5)
	assert.True(t, running.IsHealthy())
	assert.Equal(t, 5, running.LUN())
	assert.Equal(t, "wwid-2", running.ID())
}

func TestUniqueHosts(t *testing.T) {
	hosts := uniqueHosts([]Path{testPath{1, 1}, testPath{2, 1}, testPath{1, 2}})
	assert.Equal(t, []int{1, 2}, hosts)
}

func TestEnsureDevices_Validation(t *testing.T) {
	s := newFakeHost().service()
	tests := []struct {
		name   string
		paths  []Path
		lun    int
		serial string
		msg    string
	}{
		{"invalid lun", testPaths(), -1, goodSerial, "invalid lun ID"},
		{"empty serial", testPaths(), 0, "", "empty serial"},
		{"no paths", nil, 0, goodSerial, "no paths"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			devs, err := s.EnsureDevices(context.Background(), tt.paths, tt.lun, tt.serial)
			assert.Nil(t, devs)
			assert.ErrorContains(t, err, tt.msg)
		})
	}
}

func TestEnsureDevices_ImmediateSuccess(t *testing.T) {
	h := newFakeHost()
	h.addRunning("sda", 3)
	h.add("sdb", testWWID, goodSerial, 4, scsi.StateRunning, 100)
	s := h.service()

	devs, err := s.EnsureDevices(context.Background(), testPaths(), 3, goodSerial)
	require.NoError(t, err)
	require.Len(t, devs, 1)
	assert.Equal(t, "sda", devs[0].Name())
	assert.Equal(t, 1, h.scans)
	assert.Equal(t, 0, h.scanAlls)
}

func TestEnsureDevices_ScanErrorTolerated(t *testing.T) {
	h := newFakeHost()
	h.addRunning("sda", 3)
	h.scanErr = errors.New("scan failed")

	devs, err := h.service().EnsureDevices(context.Background(), testPaths(), 3, goodSerial)
	require.NoError(t, err)
	assert.Len(t, devs, 1)
}

func TestEnsureDevices_RetryUntilDevicesAppear(t *testing.T) {
	t.Parallel()
	h := newFakeHost()
	h.onScan = func(_, _, l int) {
		if h.scans >= 2 {
			h.addRunning("sda", l)
		}
	}

	devs, err := h.service().EnsureDevices(context.Background(), testPaths(), 3, goodSerial)
	require.NoError(t, err)
	require.Len(t, devs, 1)
	assert.Equal(t, 2, h.scans)
}

func TestEnsureDevices_Timeout(t *testing.T) {
	h := newFakeHost()
	devs, err := h.service().EnsureDevices(shortCtx(t), testPaths(), 3, goodSerial)
	assert.Nil(t, devs)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.ErrorContains(t, err, "timed out waiting for SCSI devices for LUN 3")
}

func TestEnsureDevices_SerialMismatchCorrectsLUN(t *testing.T) {
	h := newFakeHost()
	h.add("sdx", "wwid-other", "other", 0, scsi.StateRunning, 100, "dm-0")
	h.addRunning("sdy", 5)
	s := h.service()

	devs, err := s.EnsureDevices(context.Background(), testPaths(), 0, goodSerial)
	require.NoError(t, err)
	require.Len(t, devs, 1)
	assert.Equal(t, 5, devs[0].LUN())
	assert.Equal(t, 1, h.scanAlls)
	assert.Equal(t, 1, h.rescans)
	assert.Equal(t, 0, h.removes)
}

func TestEnsureDevices_SerialMismatchNoCorrection(t *testing.T) {
	tests := []struct {
		name  string
		setup func(h *fakeHost)
	}{
		{"serial not found", func(h *fakeHost) {}},
		{"scan all fails", func(h *fakeHost) { h.scanAllErr = errors.New("scan all") }},
		{"addresses fail", func(h *fakeHost) { h.addrsErr = errors.New("addrs") }},
		{"serial read fails", func(h *fakeHost) { h.serialErr = errors.New("serial") }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newFakeHost()
			h.add("sdx", "wwid-other", "other", 0, scsi.StateRunning, 100, "dm-0")
			tt.setup(h)

			devs, err := h.service().EnsureDevices(shortCtx(t), testPaths(), 0, goodSerial)
			assert.Nil(t, devs)
			require.ErrorIs(t, err, context.DeadlineExceeded)
		})
	}
}

func TestEnsureDevices_PurgesStaleDevice(t *testing.T) {
	h := newFakeHost()
	h.add("sdx", testWWID, "old", 0, scsi.StateRunning, 100)
	h.onRemove = func(a scsi.Address) { h.drop(a) }
	h.onScan = func(_, _, l int) {
		if _, ok := h.devs[addrFor(l)]; !ok {
			h.addRunning("sdn", l)
		}
	}

	devs, err := h.service().EnsureDevices(context.Background(), testPaths(), 0, goodSerial)
	require.NoError(t, err)
	require.Len(t, devs, 1)
	assert.Equal(t, "sdn", devs[0].Name())
	assert.Equal(t, 1, h.removes)
	assert.Equal(t, 1, h.rescans)
}

func TestEnsureDevices_RepairErrors(t *testing.T) {
	t.Run("rescan fails then purge succeeds", func(t *testing.T) {
		h := newFakeHost()
		h.add("sdx", testWWID, "old", 0, scsi.StateRunning, 100)
		h.rescanErr = errors.New("rescan boom")
		h.onRemove = func(a scsi.Address) { h.drop(a) }
		h.onScan = func(_, _, l int) {
			if _, ok := h.devs[addrFor(l)]; !ok {
				h.addRunning("sdn", l)
			}
		}

		devs, err := h.service().EnsureDevices(context.Background(), testPaths(), 0, goodSerial)
		require.NoError(t, err)
		require.Len(t, devs, 1)
		assert.Equal(t, "sdn", devs[0].Name())
		assert.Equal(t, 1, h.rescans)
		assert.Equal(t, 1, h.removes)
	})

	t.Run("rescan fails and purge fails", func(t *testing.T) {
		h := newFakeHost()
		h.add("sdx", testWWID, "old", 0, scsi.StateRunning, 100)
		h.rescanErr = errors.New("rescan boom")
		h.removeErr = errors.New("remove boom")

		devs, err := h.service().EnsureDevices(context.Background(), testPaths(), 0, goodSerial)
		assert.Nil(t, devs)
		assert.ErrorContains(t, err, "failed to purge")
		assert.ErrorContains(t, err, "remove boom")
		assert.NotContains(t, err.Error(), "failed to rescan")
		assert.Equal(t, 1, h.rescans)
		assert.Equal(t, 1, h.removes)
	})

	t.Run("purge fails", func(t *testing.T) {
		h := newFakeHost()
		h.add("sdx", testWWID, "old", 0, scsi.StateRunning, 100)
		h.removeErr = errors.New("remove boom")

		devs, err := h.service().EnsureDevices(context.Background(), testPaths(), 0, goodSerial)
		assert.Nil(t, devs)
		assert.ErrorContains(t, err, "failed to purge")
		assert.ErrorContains(t, err, "remove boom")
	})
}

func TestSafeToPurge(t *testing.T) {
	tests := []struct {
		name  string
		setup func(h *fakeHost)
		want  bool
	}{
		{"no holders", func(h *fakeHost) { h.add("sdx", testWWID, "old", 0, scsi.StateRunning, 1) }, true},
		{"holders", func(h *fakeHost) { h.add("sdx", testWWID, "old", 0, scsi.StateRunning, 1, "dm-1") }, false},
		{"empty block name", func(h *fakeHost) { h.add("", testWWID, "old", 0, scsi.StateRunning, 1) }, true},
		{"block missing", func(h *fakeHost) {
			h.add("sdx", testWWID, "old", 0, scsi.StateRunning, 1)
			delete(h.blocks, "sdx")
		}, false},
		{"block lookup fails", func(h *fakeHost) {
			h.add("sdx", testWWID, "old", 0, scsi.StateRunning, 1)
			h.blockErr["sdx"] = errors.New("boom")
		}, false},
		{"device missing", func(h *fakeHost) {}, false},
		{"device lookup fails", func(h *fakeHost) {
			h.add("sdx", testWWID, "old", 0, scsi.StateRunning, 1)
			h.byAddrErr = errors.New("boom")
		}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newFakeHost()
			tt.setup(h)
			assert.Equal(t, tt.want, h.service().safeToPurge(context.Background(), addrFor(0)))
		})
	}
}

func TestStaleAddresses(t *testing.T) {
	h := newFakeHost()
	h.add("sda", testWWID, "old", 0, scsi.StateRunning, 1)
	h.add("sdb", testWWID, "", 1, scsi.StateRunning, 1)
	s := h.service()

	assert.Nil(t, s.staleAddresses(context.Background(), testPaths(), 0, ""))
	assert.Equal(t, []scsi.Address{addrFor(0)}, s.staleAddresses(context.Background(), testPaths(), 0, goodSerial))
	assert.Empty(t, s.staleAddresses(context.Background(), testPaths(), 1, goodSerial))

	h.byAddrErr = errors.New("boom")
	assert.Empty(t, s.staleAddresses(context.Background(), testPaths(), 0, goodSerial))
}

func TestDevicesBySerial(t *testing.T) {
	t.Run("no paths", func(t *testing.T) {
		devs, err := newFakeHost().service().DevicesBySerial(context.Background(), nil, 0, goodSerial)
		assert.Empty(t, devs)
		assert.ErrorContains(t, err, "at least one path")
	})

	t.Run("empty serial", func(t *testing.T) {
		devs, err := newFakeHost().service().DevicesBySerial(context.Background(), testPaths(), 0, "")
		assert.Nil(t, devs)
		assert.ErrorContains(t, err, "empty serial")
	})

	t.Run("success scoped by target", func(t *testing.T) {
		h := newFakeHost()
		h.addRunning("sda", 0)
		other := scsi.NewAddressForTest(testHost, 0, 9, 0)
		h.devs[other] = scsi.NewDeviceForTest("sdb", testWWID, goodSerial, other, scsi.StateRunning)
		h.blocks["sdb"] = block.NewDeviceForTest("sdb")

		devs, err := h.service().DevicesBySerial(context.Background(), testPaths(), 0, goodSerial)
		require.NoError(t, err)
		require.Len(t, devs, 1)
		assert.Equal(t, "sda", devs[0].Name())
	})

	t.Run("wildcard target", func(t *testing.T) {
		h := newFakeHost()
		h.addRunning("sda", 0)
		other := scsi.NewAddressForTest(testHost, 0, 9, 0)
		h.devs[other] = scsi.NewDeviceForTest("sdb", testWWID, goodSerial, other, scsi.StateRunning)
		h.blocks["sdb"] = block.NewDeviceForTest("sdb")

		paths := []Path{testPath{h: testHost, t: scsi.ScanWildCard}}
		devs, err := h.service().DevicesBySerial(context.Background(), paths, 0, goodSerial)
		require.NoError(t, err)
		assert.Len(t, devs, 2)
	})

	t.Run("no addresses", func(t *testing.T) {
		h := newFakeHost()
		h.addrsErr = errors.New("boom")
		_, err := h.service().DevicesBySerial(context.Background(), testPaths(), 0, goodSerial)
		assert.True(t, tridenterrors.IsNotFoundError(err))
	})

	t.Run("serial mismatch", func(t *testing.T) {
		h := newFakeHost()
		h.add("sda", testWWID, "other", 0, scsi.StateRunning, 1)
		_, err := h.service().DevicesBySerial(context.Background(), testPaths(), 0, goodSerial)
		mismatch, ok := errors.AsType[*ErrSerialMismatch](err)
		require.True(t, ok)
		assert.Equal(t, "other", mismatch.Actual)
		assert.Equal(t, goodSerial, mismatch.Expected)
	})

	skipped := []struct {
		name  string
		setup func(h *fakeHost)
	}{
		{"empty serial", func(h *fakeHost) { h.add("sda", testWWID, "", 0, scsi.StateRunning, 1) }},
		{"no wwid", func(h *fakeHost) { h.add("sda", "", goodSerial, 0, scsi.StateRunning, 1) }},
		{"offline", func(h *fakeHost) { h.add("sda", testWWID, goodSerial, 0, scsi.StateOffline, 1) }},
		{"blocked", func(h *fakeHost) { h.add("sda", testWWID, goodSerial, 0, scsi.StateBlocked, 1) }},
		{"deleted", func(h *fakeHost) { h.add("sda", testWWID, goodSerial, 0, scsi.StateDeleted, 1) }},
		{"no block name", func(h *fakeHost) { h.add("", testWWID, goodSerial, 0, scsi.StateRunning, 1) }},
		{"block missing", func(h *fakeHost) {
			h.addRunning("sda", 0)
			delete(h.blocks, "sda")
		}},
		{"device lookup fails", func(h *fakeHost) {
			h.addRunning("sda", 0)
			h.byAddrErr = errors.New("boom")
		}},
	}
	for _, tt := range skipped {
		t.Run("skips "+tt.name, func(t *testing.T) {
			h := newFakeHost()
			tt.setup(h)
			devs, err := h.service().DevicesBySerial(context.Background(), testPaths(), 0, goodSerial)
			assert.Nil(t, devs)
			assert.True(t, tridenterrors.IsNotFoundError(err))
		})
	}
}

func TestDevicesByWWID(t *testing.T) {
	t.Run("not found", func(t *testing.T) {
		devs, err := newFakeHost().service().DevicesByWWID(context.Background(), testWWID)
		assert.Nil(t, devs)
		assert.True(t, tridenterrors.IsNotFoundError(err))
	})

	t.Run("adapter error", func(t *testing.T) {
		h := newFakeHost()
		h.wwidErr = errors.New("boom")
		devs, err := h.service().DevicesByWWID(context.Background(), testWWID)
		assert.Nil(t, devs)
		assert.False(t, tridenterrors.IsNotFoundError(err))
		assert.ErrorContains(t, err, "failed to list any SCSI devices")
	})

	t.Run("all found", func(t *testing.T) {
		h := newFakeHost()
		h.addRunning("sda", 0)
		h.addRunning("sdb", 1)
		devs, err := h.service().DevicesByWWID(context.Background(), testWWID)
		require.NoError(t, err)
		assert.Len(t, devs, 2)
	})

	t.Run("partial blocks", func(t *testing.T) {
		h := newFakeHost()
		h.addRunning("sda", 0)
		h.addRunning("sdb", 1)
		h.add("", testWWID, goodSerial, 2, scsi.StateRunning, 1)
		h.addRunning("sdc", 3)
		delete(h.blocks, "sdc")
		h.addRunning("sdd", 4)
		h.blockErr["sdd"] = errors.New("boom")
		devs, err := h.service().DevicesByWWID(context.Background(), testWWID)
		require.NoError(t, err)
		assert.Len(t, devs, 2)
	})

	t.Run("no block devices", func(t *testing.T) {
		h := newFakeHost()
		h.add("", testWWID, goodSerial, 0, scsi.StateRunning, 1)
		devs, err := h.service().DevicesByWWID(context.Background(), testWWID)
		assert.Nil(t, devs)
		assert.True(t, tridenterrors.IsNotFoundError(err))
	})
}

func TestRemoveDevice(t *testing.T) {
	ctx := context.Background()

	t.Run("running flushes and removes", func(t *testing.T) {
		h := newFakeHost()
		h.addRunning("sda", 0)
		s := h.service()
		devs, err := s.DevicesByWWID(ctx, testWWID)
		require.NoError(t, err)

		require.NoError(t, s.RemoveDevice(ctx, devs[0]))
		assert.Equal(t, 1, h.flushes)
		assert.Equal(t, 1, h.removes)
	})

	for _, st := range []scsi.State{scsi.StateOffline, scsi.StateBlocked, scsi.StateDeleted, scsi.StateTransportOffline} {
		t.Run("no flush when "+st.String(), func(t *testing.T) {
			h := newFakeHost()
			h.add("sda", testWWID, goodSerial, 0, st, 1)
			s := h.service()
			devs, err := s.DevicesByWWID(ctx, testWWID)
			require.NoError(t, err)

			require.NoError(t, s.RemoveDevice(ctx, devs[0]))
			assert.Equal(t, 0, h.flushes)
			assert.Equal(t, 1, h.removes)
		})
	}

	t.Run("flush and remove errors ignored", func(t *testing.T) {
		h := newFakeHost()
		h.addRunning("sda", 0)
		h.flushErr = errors.New("flush")
		h.removeErr = errors.New("remove")
		s := h.service()
		devs, _ := s.DevicesByWWID(ctx, testWWID)

		require.NoError(t, s.RemoveDevice(ctx, devs[0]))
		assert.Equal(t, 1, h.flushes)
		assert.Equal(t, 1, h.removes)
	})

	t.Run("block device already gone still removes scsi", func(t *testing.T) {
		// Named sd is gone from /sys/block, but SCSI delete must still run (ghost scsi_device).
		h := newFakeHost()
		s := h.service()
		dev := NewDeviceForTest("sdgone", testWWID, 0)

		require.NoError(t, s.RemoveDevice(ctx, dev))
		assert.Equal(t, 0, h.flushes)
		assert.Equal(t, 1, h.removes)
	})

	t.Run("nil", func(t *testing.T) {
		assert.NoError(t, newFakeHost().service().RemoveDevice(ctx, nil))
	})
}

func TestRemoveDevice_NonForce(t *testing.T) {
	ctx := context.Background()

	t.Run("flush error returned", func(t *testing.T) {
		h := newFakeHost()
		h.addRunning("sda", 0)
		h.flushErr = errors.New("flush")
		s := h.service()
		devs, _ := s.DevicesByWWID(ctx, testWWID)

		assert.ErrorContains(t, s.removeDevice(ctx, devs[0].scsi, false), "flush")
		assert.Equal(t, 0, h.removes)
	})

	t.Run("block lookup error returned", func(t *testing.T) {
		h := newFakeHost()
		h.addRunning("sda", 0)
		h.blockErr["sda"] = errors.New("lookup boom")
		s := h.service()
		devs, err := s.scsi.DevicesByWWID(ctx, testWWID)
		require.NoError(t, err)
		require.Len(t, devs, 1)

		err = s.removeDevice(ctx, devs[0], false)
		assert.ErrorContains(t, err, "failed to lookup block device sda")
		assert.ErrorContains(t, err, "lookup boom")
		assert.Equal(t, 0, h.flushes)
		assert.Equal(t, 0, h.removes)
	})

	t.Run("remove error returned", func(t *testing.T) {
		h := newFakeHost()
		h.addRunning("sda", 0)
		h.removeErr = errors.New("remove")
		s := h.service()
		devs, _ := s.DevicesByWWID(ctx, testWWID)

		assert.ErrorContains(t, s.removeDevice(ctx, devs[0].scsi, false), "remove")
	})

	t.Run("nil device", func(t *testing.T) {
		assert.NoError(t, newFakeHost().service().removeDevice(ctx, nil, false))
	})
}

func TestTryFlush_BlockLookup(t *testing.T) {
	ctx := context.Background()

	t.Run("not found skips flush", func(t *testing.T) {
		h := newFakeHost()
		h.addRunning("sda", 0)
		delete(h.blocks, "sda")
		s := h.service()
		devs, err := s.scsi.DevicesByWWID(ctx, testWWID)
		require.NoError(t, err)

		require.NoError(t, s.tryFlush(ctx, devs[0]))
		assert.Equal(t, 0, h.flushes)
	})

	t.Run("other lookup error surfaces", func(t *testing.T) {
		h := newFakeHost()
		h.addRunning("sda", 0)
		h.blockErr["sda"] = errors.New("lookup boom")
		s := h.service()
		devs, err := s.scsi.DevicesByWWID(ctx, testWWID)
		require.NoError(t, err)

		err = s.tryFlush(ctx, devs[0])
		assert.ErrorContains(t, err, "failed to lookup block device sda")
		assert.ErrorContains(t, err, "lookup boom")
		assert.Equal(t, 0, h.flushes)
	})
}

func TestRemoveDevice_ForceIgnoresBlockLookupError(t *testing.T) {
	h := newFakeHost()
	h.addRunning("sda", 0)
	h.blockErr["sda"] = errors.New("lookup boom")
	h.onRemove = func(a scsi.Address) { h.drop(a) }
	s := h.service()
	devs, err := s.scsi.DevicesByWWID(context.Background(), testWWID)
	require.NoError(t, err)
	require.Len(t, devs, 1)

	require.NoError(t, s.removeDevice(context.Background(), devs[0], true))
	assert.Equal(t, 0, h.flushes)
	assert.Equal(t, 1, h.removes)
}

func TestRemoveDevices_NilAndEmpty(t *testing.T) {
	h := newFakeHost()
	h.addRunning("sda", 0)
	s := h.service()
	devs, _ := s.DevicesByWWID(context.Background(), testWWID)

	assert.NoError(t, s.removeDevices(context.Background(), nil, false))
	assert.NoError(t, s.removeDevices(context.Background(), []*scsi.Device{nil, devs[0].scsi}, false))
	assert.Equal(t, 1, h.removes)
}

func TestVerifyRemoved_NilEntry(t *testing.T) {
	assert.NoError(t, newFakeHost().service().verifyRemoved(context.Background(), []*scsi.Device{nil}))
}

func TestEnsureDelete_EmptyWWID(t *testing.T) {
	assert.ErrorContains(t, newFakeHost().service().EnsureDelete(context.Background(), "", false), "wwid required")
	assert.ErrorContains(t, newFakeHost().service().ensureDelete(context.Background(), "", false), "wwid required")
}

func TestEnsureDelete_NoDevices(t *testing.T) {
	h := newFakeHost()
	require.NoError(t, h.service().EnsureDelete(context.Background(), testWWID, false))
	assert.Equal(t, 0, h.removes)
}

func TestEnsureDelete_Success(t *testing.T) {
	h := newFakeHost()
	h.addRunning("sda", 0)
	h.addRunning("sdb", 1)
	h.onRemove = func(a scsi.Address) { h.drop(a) }

	require.NoError(t, h.service().EnsureDelete(context.Background(), testWWID, false))
	assert.Equal(t, 2, h.flushes)
	assert.Equal(t, 2, h.removes)
	assert.Empty(t, h.devs)
}

func TestEnsureDelete_RetryUntilGone(t *testing.T) {
	t.Parallel()
	h := newFakeHost()
	h.addRunning("sda", 0)
	h.onRemove = func(a scsi.Address) {
		if h.removes >= 2 {
			h.drop(a)
		}
	}

	require.NoError(t, h.service().EnsureDelete(context.Background(), testWWID, false))
	assert.Equal(t, 2, h.removes)
}

func TestEnsureDelete_Failures(t *testing.T) {
	tests := []struct {
		name    string
		force   bool
		setup   func(h *fakeHost)
		removes int
	}{
		{"devices linger", false, func(h *fakeHost) { h.addRunning("sda", 0) }, 1},
		{"devices linger forced", true, func(h *fakeHost) { h.addRunning("sda", 0) }, 1},
		{"flush error", false, func(h *fakeHost) {
			h.addRunning("sda", 0)
			h.flushErr = errors.New("flush")
			h.onRemove = func(a scsi.Address) { h.drop(a) }
		}, 0},
		{"remove error", false, func(h *fakeHost) {
			h.addRunning("sda", 0)
			h.removeErr = errors.New("remove")
			h.onRemove = func(a scsi.Address) { h.drop(a) }
		}, 1},
		{"lookup error", false, func(h *fakeHost) { h.wwidErr = errors.New("boom") }, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newFakeHost()
			tt.setup(h)
			err := h.service().EnsureDelete(shortCtx(t), testWWID, tt.force)
			require.ErrorIs(t, err, context.DeadlineExceeded)
			assert.ErrorContains(t, err, "timed out waiting for devices with WWID")
			assert.Equal(t, tt.removes, h.removes)
		})
	}
}

func TestEnsureDelete_TimeoutWrapsLastError(t *testing.T) {
	errFlush := errors.New("flush")
	errLookup := errors.New("lookup")
	tests := []struct {
		name    string
		setup   func(h *fakeHost)
		lastErr error
	}{
		{"flush error", func(h *fakeHost) {
			h.addRunning("sda", 0)
			h.flushErr = errFlush
		}, errFlush},
		{"lookup error", func(h *fakeHost) { h.wwidErr = errLookup }, errLookup},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newFakeHost()
			tt.setup(h)

			err := h.service().EnsureDelete(shortCtx(t), testWWID, false)

			require.ErrorIs(t, err, context.DeadlineExceeded)
			assert.ErrorIs(t, err, tt.lastErr)
			assert.ErrorContains(t, err, "timed out waiting for devices with WWID: "+testWWID)
		})
	}
}

func TestEnsureDelete_ForceIgnoresErrors(t *testing.T) {
	h := newFakeHost()
	h.addRunning("sda", 0)
	h.flushErr = errors.New("flush")
	h.removeErr = errors.New("remove")
	h.onRemove = func(a scsi.Address) { h.drop(a) }

	require.NoError(t, h.service().EnsureDelete(context.Background(), testWWID, true))
	assert.Equal(t, 1, h.flushes)
	assert.Equal(t, 1, h.removes)
}

func TestEnsureDelete_VerifyErrorMessage(t *testing.T) {
	h := newFakeHost()
	h.addRunning("sda", 0)
	h.onRemove = func(scsi.Address) { h.byAddrErr = errors.New("verify boom") }
	s := h.service()

	err := s.ensureDelete(context.Background(), testWWID, false)
	assert.ErrorContains(t, err, "failed to verify removal of SCSI device")
	assert.ErrorContains(t, err, "verify boom")
}

func TestEnsureDelete_EmptyBlockNameStillRemoves(t *testing.T) {
	// devicesByWWID skips empty Block() and would report NotFound; ensureDelete must still
	// DeviceRemove by H:C:T:L when the SCSI node exists without an sd name yet.
	h := newFakeHost()
	h.add("", testWWID, goodSerial, 0, scsi.StateRunning, 100)
	h.onRemove = func(a scsi.Address) { h.drop(a) }
	s := h.service()

	_, err := s.DevicesByWWID(context.Background(), testWWID)
	require.True(t, tridenterrors.IsNotFoundError(err), "composed discovery still skips empty Block()")

	require.NoError(t, s.EnsureDelete(context.Background(), testWWID, false))
	assert.Equal(t, 0, h.flushes, "no sd path means no blockdev flush")
	assert.Equal(t, 1, h.removes)
	assert.Empty(t, h.devs)
}

func TestEnsureResize_AlreadyAtSize(t *testing.T) {
	h := newFakeHost()
	h.addRunning("sda", 0)
	h.addRunning("sdb", 1)

	require.NoError(t, h.service().EnsureResize(context.Background(), testWWID, 100))
	assert.Equal(t, 0, h.rescans)
}

func TestEnsureResize_GrowsAfterRescan(t *testing.T) {
	h := newFakeHost()
	h.addRunning("sda", 0)
	h.addRunning("sdb", 1)
	h.onRescan = func(a scsi.Address) {
		d := h.devs[a]
		h.blocks[d.Block()] = block.NewSizedDeviceForTest(d.Block(), 200)
	}

	require.NoError(t, h.service().EnsureResize(context.Background(), testWWID, 200))
	assert.Equal(t, 2, h.rescans)
}

func TestEnsureResize_OnlyUndersizedRescanned(t *testing.T) {
	h := newFakeHost()
	h.addRunning("sda", 0)
	h.add("sdb", testWWID, goodSerial, 1, scsi.StateRunning, 300)
	h.onRescan = func(a scsi.Address) {
		d := h.devs[a]
		h.blocks[d.Block()] = block.NewSizedDeviceForTest(d.Block(), 200)
	}

	require.NoError(t, h.service().EnsureResize(context.Background(), testWWID, 200))
	assert.Equal(t, 1, h.rescans)
}

func TestEnsureResize_UnhealthyPaths(t *testing.T) {
	for _, st := range []scsi.State{scsi.StateOffline, scsi.StateBlocked, scsi.StateDeleted, scsi.StateTransportOffline} {
		t.Run(st.String(), func(t *testing.T) {
			h := newFakeHost()
			h.addRunning("sda", 0)
			h.add("sdb", testWWID, goodSerial, 1, st, 1)

			err := h.service().EnsureResize(context.Background(), testWWID, 200)
			unhealthy, ok := errors.AsType[*ErrUnhealthyPaths](err)
			require.True(t, ok)
			assert.Equal(t, testWWID, unhealthy.WWID)
			assert.Equal(t, []string{"sda", "sdb"}, unhealthy.Devices)
			assert.Equal(t, []string{"sdb"}, unhealthy.Unhealthy)
			assert.False(t, unhealthy.AllUnhealthy())
			assert.Equal(t, 0, h.rescans)
		})
	}
}

func TestEnsureResize_AllUnhealthy(t *testing.T) {
	h := newFakeHost()
	h.add("sda", testWWID, goodSerial, 0, scsi.StateOffline, 1)
	err := h.service().EnsureResize(context.Background(), testWWID, 200)
	unhealthy, ok := errors.AsType[*ErrUnhealthyPaths](err)
	require.True(t, ok)
	assert.True(t, unhealthy.AllUnhealthy())
}

func TestEnsureResize_Timeouts(t *testing.T) {
	tests := []struct {
		name  string
		setup func(h *fakeHost)
	}{
		{"never grows", func(h *fakeHost) { h.addRunning("sda", 0) }},
		{"rescan fails", func(h *fakeHost) {
			h.addRunning("sda", 0)
			h.rescanErr = errors.New("rescan boom")
		}},
		{"wwid not found", func(h *fakeHost) {}},
		{"lookup error", func(h *fakeHost) { h.wwidErr = errors.New("boom") }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newFakeHost()
			tt.setup(h)
			err := h.service().EnsureResize(shortCtx(t), testWWID, 200)
			require.ErrorIs(t, err, context.DeadlineExceeded)
			assert.ErrorContains(t, err, "to reach 200 bytes")
		})
	}
}

func TestEnsureResize_RescanErrorMessage(t *testing.T) {
	h := newFakeHost()
	h.addRunning("sda", 0)
	h.rescanErr = errors.New("rescan boom")

	err := h.service().ensureResize(context.Background(), testWWID, 200)
	assert.ErrorContains(t, err, "failed to rescan sda")

	h.rescanErr = nil
	err = h.service().ensureResize(context.Background(), testWWID, 200)
	assert.ErrorContains(t, err, "rescanned 1 device(s)")
}

func TestScanHostsAndLUN_Errors(t *testing.T) {
	h := newFakeHost()
	h.scanErr = errors.New("scan")
	h.scanAllErr = errors.New("scan all")
	s := h.service()

	assert.ErrorContains(t, s.scanLUN(context.Background(), testPaths(), 0), "scan")
	assert.ErrorContains(t, s.scanHosts(context.Background(), []int{1, 2}), "scan all")
	assert.Equal(t, 2, h.scanAlls)

	h.scanErr, h.scanAllErr = nil, nil
	assert.NoError(t, s.scanLUN(context.Background(), testPaths(), 0))
	assert.NoError(t, s.scanHosts(context.Background(), []int{1}))
}
