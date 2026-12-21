// Copyright 2026 NetApp, Inc. All Rights Reserved.

package luks

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netapp/trident/pkg/locks/distlock"

	"github.com/netapp/trident/config"
	"github.com/netapp/trident/pkg/host/adapter/block"
	"github.com/netapp/trident/pkg/host/adapter/cryptsetup"
	tridenterrors "github.com/netapp/trident/utils/errors"
	"github.com/netapp/trident/utils/models"
)

const emptyRegionSize = block.EmptyCheckSize

type stubBlock struct {
	block.Adapter
	buf   []byte
	err   error
	reads int
	zeros int
}

func (b *stubBlock) Read(_ context.Context, _ string, opts block.DataOptions) ([]byte, error) {
	b.reads++
	if opts.BlockSize != block.ProbeBlockSize || opts.BlockCount != block.EmptyCheckBlockCount {
		return nil, errors.New("unexpected read size")
	}
	return b.buf, b.err
}

func (b *stubBlock) Zero(context.Context, string, block.DataOptions) error {
	b.zeros++
	return nil
}

type stubCrypt struct {
	cryptsetup.Adapter
	formatCalls    int
	formatErr      error
	notLUKS        bool
	testFn         func(passphrase string) error
	changeKeyCalls int
	changeKeyErr   error
	events         *[]string
}

func (c *stubCrypt) TestPassphrase(_ context.Context, _, _, passphrase string) error {
	return c.testFn(passphrase)
}

func (c *stubCrypt) ChangeKey(_ context.Context, _, _, _, _ string) error {
	c.changeKeyCalls++
	if c.events != nil {
		*c.events = append(*c.events, "changekey")
	}
	return c.changeKeyErr
}

var errControllerUnavailable = errors.New("controller unavailable")

// recordingHelper records the calls to Record and fails the calls listed in failOn (1-based call numbers).
// Its locker records the volume IDs it is asked to lock, counts records made while the lock is not held,
// and returns lockErr without running the critical section when it is set.
type recordingHelper struct {
	calls  [][]string
	volume []string
	failOn map[int]bool
	events *[]string

	lockErr         error
	releaseErr      error
	releaseCalls    int
	lockedVolumes   []string
	held            bool
	unlockedRecords int
}

func (h *recordingHelper) locker(_ context.Context, volumeID string) (distlock.Locker, error) {
	h.lockedVolumes = append(h.lockedVolumes, volumeID)
	return &recordingLocker{h: h}, nil
}

type recordingLocker struct{ h *recordingHelper }

func (l *recordingLocker) WithLock(ctx context.Context, fn func(ctx context.Context) error) error {
	if l.h.lockErr != nil {
		return l.h.lockErr
	}
	l.h.held = true
	defer func() { l.h.held = false }()
	return fn(ctx)
}

func (l *recordingLocker) Release(context.Context) error {
	l.h.releaseCalls++
	return l.h.releaseErr
}

func (h *recordingHelper) record(_ context.Context, volume string, names []string) error {
	if !h.held {
		h.unlockedRecords++
	}
	h.calls = append(h.calls, names)
	h.volume = append(h.volume, volume)
	if h.events != nil {
		*h.events = append(*h.events, "update")
	}
	if h.failOn[len(h.calls)] {
		return errControllerUnavailable
	}
	return nil
}

func (c *stubCrypt) Format(_ context.Context, _, _ string, _ cryptsetup.FormatOptions) (string, error) {
	c.formatCalls++
	if c.events != nil {
		*c.events = append(*c.events, "format")
	}
	return "", c.formatErr
}

func (c *stubCrypt) IsLUKS(context.Context, string) error {
	if c.notLUKS {
		return &cryptsetup.NotLUKSDeviceError{}
	}
	return nil
}

func TestConstructMapperName(t *testing.T) {
	cases := map[string]struct {
		in   string
		want string
	}{
		"normal": {in: "pvc_123", want: "luks-pvc_123"},
		"empty":  {in: "", want: "luks-"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, constructMapperName(tc.in))
		})
	}
}

func TestRequireEmpty(t *testing.T) {
	nonZeroAt := func(i int) []byte {
		buf := make([]byte, emptyRegionSize)
		buf[i] = 0x1
		return buf
	}

	cases := map[string]struct {
		buf      []byte
		readErr  error
		wantErr  bool
		notEmpty bool
	}{
		"all zeros":             {buf: make([]byte, emptyRegionSize)},
		"non-zero first byte":   {buf: nonZeroAt(0), wantErr: true, notEmpty: true},
		"non-zero last byte":    {buf: nonZeroAt(emptyRegionSize - 1), wantErr: true, notEmpty: true},
		"filesystem superblock": {buf: nonZeroAt(1080), wantErr: true, notEmpty: true},
		"short read":            {buf: make([]byte, block.ProbeBlockSize), wantErr: true},
		"read error":            {readErr: errors.New("io error"), wantErr: true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			s := &service{block: &stubBlock{buf: tc.buf, err: tc.readErr}}
			err := s.requireEmpty(context.Background(), "/dev/dm-0")
			if !tc.wantErr {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Equal(t, tc.notEmpty, errors.Is(err, errDeviceNotEmpty))
			if tc.readErr != nil {
				assert.ErrorIs(t, err, tc.readErr)
			}
		})
	}
}

func TestEnsureFormat_RefusesNonEmptyDevice(t *testing.T) {
	buf := make([]byte, emptyRegionSize)
	buf[512] = 0xff
	crypt := &stubCrypt{}
	s := &service{block: &stubBlock{buf: buf}, crypt: crypt}

	err := s.ensureFormat(
		context.Background(), "vol", "/dev/dm-0",
		Secret{Name: "current", Passphrase: "pass"}, cryptsetup.DefaultFormatOptions(),
	)

	assert.ErrorIs(t, err, errDeviceNotEmpty)
	assert.Zero(t, crypt.formatCalls, "must not format a non-empty device")
}

func TestEnsureFormat_SecretValidatedBeforeDeviceRead(t *testing.T) {
	buf := make([]byte, emptyRegionSize)
	buf[0] = 0xff
	blk := &stubBlock{buf: buf}
	s := &service{block: blk, crypt: &stubCrypt{}, helper: &recordingHelper{}}

	err := s.ensureFormat(context.Background(), "vol", "/dev/dm-0", Secret{}, cryptsetup.DefaultFormatOptions())

	assert.ErrorIs(t, err, ErrEmptyPassphrase)
	assert.Zero(t, blk.reads, "invalid secret must fail before any device I/O")
}

func TestEnsureFormat_FormatFailure(t *testing.T) {
	crypt := &stubCrypt{formatErr: errors.New("boom")}
	blk := &stubBlock{buf: make([]byte, emptyRegionSize)}
	s := &service{block: blk, crypt: crypt, helper: &recordingHelper{}}

	err := s.ensureFormat(
		context.Background(), "vol", "/dev/dm-0",
		Secret{Name: "current", Passphrase: "pass"}, cryptsetup.DefaultFormatOptions(),
	)

	assert.Error(t, err)
	assert.Equal(t, 1, blk.zeros, "a failed format must clear the partial header")
}

func TestEnsureFormat_VerifiesHeaderAfterFormat(t *testing.T) {
	crypt := &stubCrypt{notLUKS: true}
	blk := &stubBlock{buf: make([]byte, emptyRegionSize)}
	s := &service{block: blk, crypt: crypt, helper: &recordingHelper{}}

	err := s.ensureFormat(
		context.Background(), "vol", "/dev/dm-0",
		Secret{Name: "current", Passphrase: "pass"}, cryptsetup.DefaultFormatOptions(),
	)

	assert.Error(t, err)
	assert.Equal(t, 1, crypt.formatCalls)
	assert.Equal(t, 1, blk.zeros, "a device without a header after format must be cleared for the next attempt")
}

func TestEnsureFormat_FormatsEmptyDevice(t *testing.T) {
	crypt := &stubCrypt{}
	blk := &stubBlock{buf: make([]byte, emptyRegionSize)}
	s := &service{
		block:  blk,
		crypt:  crypt,
		helper: &recordingHelper{},
	}

	err := s.ensureFormat(
		context.Background(), "vol", "/dev/dm-0",
		Secret{Name: "current", Passphrase: "pass"}, cryptsetup.DefaultFormatOptions(),
	)

	require.NoError(t, err)
	assert.Equal(t, 1, crypt.formatCalls)
	assert.Equal(t, 1, blk.reads, "the empty-device check must read the device once")
}

func TestEnsureFormat_NoPassphrase(t *testing.T) {
	crypt := &stubCrypt{}
	blk := &stubBlock{buf: make([]byte, emptyRegionSize)}
	s := &service{block: blk, crypt: crypt}

	err := s.ensureFormat(
		context.Background(), "vol", "/dev/dm-0", Secret{}, cryptsetup.DefaultFormatOptions(),
	)

	require.Error(t, err)
	assert.ErrorIs(t, err, ErrEmptyPassphrase)
	assert.Zero(t, crypt.formatCalls)
	assert.Zero(t, blk.reads, "empty passphrase must fail before device read")
}

func TestEnsureFormat_RecordsPassphraseNameBeforeFormat(t *testing.T) {
	var events []string
	crypt := &stubCrypt{events: &events}
	helper := &recordingHelper{events: &events}
	s := &service{block: &stubBlock{buf: make([]byte, emptyRegionSize)}, crypt: crypt, helper: helper}

	err := s.ensureFormat(
		context.Background(), "vol", "/dev/dm-0",
		Secret{Name: "current", Passphrase: "pass"}, cryptsetup.DefaultFormatOptions(),
	)

	require.NoError(t, err)
	assert.Equal(t, []string{"update", "format"}, events)
	assert.Equal(t, [][]string{{"current"}}, helper.calls)
	assert.Equal(t, []string{"vol"}, helper.volume)
}

type notLUKSCrypt struct{ stubCrypt }

func (c *notLUKSCrypt) IsLUKS(context.Context, string) error {
	return &cryptsetup.NotLUKSDeviceError{}
}

func TestEnsureDevice_RecordsPassphraseNameAgainstVolume(t *testing.T) {
	crypt := &notLUKSCrypt{stubCrypt{formatErr: errors.New("stop after format")}}
	helper := &recordingHelper{}
	s := &service{block: &stubBlock{buf: make([]byte, emptyRegionSize)}, crypt: crypt, helper: helper}
	_, err := s.EnsureDevice(context.Background(), "/dev/nvme0n1",
		VolumeInfo{Name: "pvc-volume", UUID: "internal-id", Access: config.ReadWriteMany},
		SecretInfo{Current: Secret{Name: "current", Passphrase: "pass"}}, nil)

	require.Error(t, err)
	assert.Equal(t, 1, crypt.formatCalls)
	assert.Equal(t, []string{"pvc-volume"}, helper.volume)
	assert.Equal(t, []string{"pvc-volume"}, helper.lockedVolumes)
	assert.Zero(t, helper.unlockedRecords, "the initial name must be recorded under the lock")
}

func TestEnsureFormat_RecordFailureBlocksFormat(t *testing.T) {
	crypt := &stubCrypt{}
	helper := &recordingHelper{failOn: map[int]bool{1: true}}
	s := &service{block: &stubBlock{buf: make([]byte, emptyRegionSize)}, crypt: crypt, helper: helper}

	err := s.ensureFormat(
		context.Background(), "vol", "/dev/dm-0",
		Secret{Name: "current", Passphrase: "pass"}, cryptsetup.DefaultFormatOptions(),
	)

	require.Error(t, err)
	assert.ErrorIs(t, err, errControllerUnavailable)
	assert.Zero(t, crypt.formatCalls, "must not format when the name could not be recorded")
}

func TestEnsureFormat_EmptyPassphraseName(t *testing.T) {
	crypt := &stubCrypt{}
	helper := &recordingHelper{}
	s := &service{block: &stubBlock{buf: make([]byte, emptyRegionSize)}, crypt: crypt, helper: helper}

	err := s.ensureFormat(
		context.Background(), "vol", "/dev/dm-0",
		Secret{Passphrase: "pass"}, cryptsetup.DefaultFormatOptions(),
	)

	require.Error(t, err)
	assert.ErrorIs(t, err, ErrEmptyPassphraseName)
	assert.Empty(t, helper.calls)
	assert.Zero(t, crypt.formatCalls)
}

var (
	testVolume  = VolumeInfo{Name: "pvc-1", UUID: "pvc_1", Access: config.ReadWriteMany}
	rotationKey = SecretInfo{
		Current:  Secret{Name: "new-name", Passphrase: "new"},
		Previous: Secret{Name: "old-name", Passphrase: "old"},
	}
)

// rotationCrypt accepts the previous passphrase always and the current one only after ChangeKey.
func rotationCrypt(events *[]string) *stubCrypt {
	c := &stubCrypt{events: events}
	c.testFn = func(passphrase string) error {
		switch {
		case passphrase == "new" && c.changeKeyCalls > 0, passphrase == "old":
			return nil
		}
		return &cryptsetup.IncorrectPassphraseError{}
	}
	return c
}

func TestEnsurePassphrase_RotationRecordsNamesAroundChangeKey(t *testing.T) {
	var events []string
	crypt := rotationCrypt(&events)
	helper := &recordingHelper{events: &events}
	s := &service{crypt: crypt, helper: helper}

	err := s.EnsurePassphrase(context.Background(), "/dev/sdx", testVolume, rotationKey)

	require.NoError(t, err)
	assert.Equal(t, []string{"update", "changekey", "update"}, events)
	assert.Equal(t, [][]string{{"new-name", "old-name"}, {"new-name"}}, helper.calls)
	assert.Zero(t, helper.unlockedRecords, "rotation names must be recorded under the lock")
}

func TestEnsurePassphrase_RecordsNamesAgainstVolume(t *testing.T) {
	crypt := rotationCrypt(nil)
	helper := &recordingHelper{}
	s := &service{crypt: crypt, helper: helper}

	err := s.EnsurePassphrase(context.Background(), "/dev/sdx", VolumeInfo{Name: "pvc-1", UUID: "internal-vol", Access: config.ReadWriteMany}, rotationKey)

	require.NoError(t, err)
	assert.Equal(t, []string{"pvc-1", "pvc-1"}, helper.volume)
	assert.Equal(t, []string{"pvc-1"}, helper.lockedVolumes, "the lock is keyed by the CSI volume ID")
}

func TestEnsurePassphrase_RecordFailureBeforeRotationBlocksChangeKey(t *testing.T) {
	crypt := rotationCrypt(nil)
	helper := &recordingHelper{failOn: map[int]bool{1: true}}
	s := &service{crypt: crypt, helper: helper}

	err := s.EnsurePassphrase(context.Background(), "/dev/sdx", testVolume, rotationKey)

	require.Error(t, err)
	assert.ErrorIs(t, err, errControllerUnavailable)
	assert.Zero(t, crypt.changeKeyCalls, "must not rotate when the names could not be recorded")
}

func TestEnsurePassphrase_RecordFailureAfterRotationIsNotAnError(t *testing.T) {
	crypt := rotationCrypt(nil)
	helper := &recordingHelper{failOn: map[int]bool{2: true}}
	s := &service{crypt: crypt, helper: helper}

	err := s.EnsurePassphrase(context.Background(), "/dev/sdx", testVolume, rotationKey)

	require.NoError(t, err)
	assert.Equal(t, 1, crypt.changeKeyCalls)
	assert.Len(t, helper.calls, 2)
}

func TestEnsurePassphrase_CurrentWorksMakesNoControllerCall(t *testing.T) {
	crypt := &stubCrypt{testFn: func(string) error { return nil }}
	helper := &recordingHelper{}
	s := &service{crypt: crypt, helper: helper}

	key := SecretInfo{Current: Secret{Name: "name", Passphrase: "pass"}}
	require.NoError(t, s.EnsurePassphrase(context.Background(), "/dev/sdx", testVolume, key))
	assert.Empty(t, helper.calls)
	assert.Zero(t, crypt.changeKeyCalls)
}

func TestEnsurePassphrase_NoWorkingPreviousPassphrase(t *testing.T) {
	current := Secret{Name: "new-name", Passphrase: "new"}
	tests := map[string]struct {
		previous Secret
		wantAuth bool
	}{
		"no previous": {wantAuth: true},
		"previous without a name": {
			previous: Secret{Passphrase: "old"},
		},
		"previous is also refused": {
			previous: Secret{Name: "old-name", Passphrase: "stale"},
			wantAuth: true,
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			crypt := rotationCrypt(nil)
			helper := &recordingHelper{}
			s := &service{crypt: crypt, helper: helper}

			err := s.EnsurePassphrase(context.Background(), "/dev/sdx", testVolume,
				SecretInfo{Current: current, Previous: tt.previous})

			require.Error(t, err)
			assert.Equal(t, tt.wantAuth, tridenterrors.IsAuthError(err))
			assert.Empty(t, helper.calls)
			assert.Zero(t, crypt.changeKeyCalls)
		})
	}
}

type mapperBlock struct {
	block.Adapter
	dev     *block.Device
	err     error
	dmNames []string
}

func (b *mapperBlock) DeviceByDMName(_ context.Context, name string) (*block.Device, error) {
	b.dmNames = append(b.dmNames, name)
	return b.dev, b.err
}

func TestDeviceByInternalID(t *testing.T) {
	t.Run("found by mapper name", func(t *testing.T) {
		b := &mapperBlock{dev: block.NewCryptDeviceForTest("dm-0", "luks-pvc_1", "CRYPT-LUKS2-x")}

		dev, err := New(&stubCrypt{}, b, NewNoopHelper()).DeviceByInternalID(context.Background(), "pvc_1")

		require.NoError(t, err)
		assert.Equal(t, []string{"luks-pvc_1"}, b.dmNames)
		assert.Equal(t, "CRYPT-LUKS2-x", dev.ID())
		assert.Equal(t, "luks-pvc_1", dev.MapperName())
	})

	t.Run("not found", func(t *testing.T) {
		b := &mapperBlock{err: &block.DeviceNotFoundError{}}

		dev, err := New(&stubCrypt{}, b, NewNoopHelper()).DeviceByInternalID(context.Background(), "pvc_1")

		assert.True(t, tridenterrors.IsNotFoundError(err))
		assert.Nil(t, dev)
	})

	t.Run("not a crypt device", func(t *testing.T) {
		b := &mapperBlock{dev: block.NewDeviceForTest("dm-0")}

		dev, err := New(&stubCrypt{}, b, NewNoopHelper()).DeviceByInternalID(context.Background(), "pvc_1")

		assert.Error(t, err)
		assert.Nil(t, dev)
	})

	t.Run("empty internal ID", func(t *testing.T) {
		b := &mapperBlock{}

		_, err := New(&stubCrypt{}, b, NewNoopHelper()).DeviceByInternalID(context.Background(), "")

		assert.Error(t, err)
		assert.Empty(t, b.dmNames)
	})
}

type rejectingCrypt struct {
	stubCrypt
	openCalls int
}

func (c *rejectingCrypt) Status(context.Context, string) (string, error) {
	return "", &cryptsetup.DeviceNotActiveError{}
}

func (c *rejectingCrypt) Open(context.Context, string, string, string, cryptsetup.OpenOptions) error {
	c.openCalls++
	return &cryptsetup.IncorrectPassphraseError{}
}

func TestEnsureOpen_AllPassphrasesRejected(t *testing.T) {
	crypt := &rejectingCrypt{}
	s := &service{crypt: crypt}

	err := s.ensureOpen(
		context.Background(), "/dev/nvme0n1", "luks-pvc_1", cryptsetup.DefaultOpenOptions(),
		Secret{Name: "current", Passphrase: "a"}, Secret{Name: "previous", Passphrase: "b"},
	)

	require.Error(t, err)
	assert.True(t, tridenterrors.IsAuthError(err))
	// Whelk and users match on this wording for a failed open.
	assert.Contains(t, err.Error(), "could not open LUKS device")
	assert.Equal(t, 2, crypt.openCalls)
}

// deviceCrypt reports isLUKS from IsLUKS, mapperOpen from Status, and openErr and closeErr from Open and Close.
type deviceCrypt struct {
	stubCrypt
	isLUKS      bool
	mapperOpen  bool
	openErr     error
	closeErr    error
	closeCalls  int
	resizeCalls int
}

func (c *deviceCrypt) Resize(context.Context, string, string) error {
	c.resizeCalls++
	return nil
}

func (c *deviceCrypt) Format(ctx context.Context, device, passphrase string, opts cryptsetup.FormatOptions) (string, error) {
	out, err := c.stubCrypt.Format(ctx, device, passphrase, opts)
	c.isLUKS = c.isLUKS || err == nil
	return out, err
}

func (c *deviceCrypt) IsLUKS(context.Context, string) error {
	if c.isLUKS {
		return nil
	}
	return &cryptsetup.NotLUKSDeviceError{}
}

func (c *deviceCrypt) Status(context.Context, string) (string, error) {
	if c.mapperOpen {
		return "active", nil
	}
	return "", &cryptsetup.DeviceNotActiveError{}
}

func (c *deviceCrypt) Open(context.Context, string, string, string, cryptsetup.OpenOptions) error {
	return c.openErr
}

func (c *deviceCrypt) Close(context.Context, string) error {
	c.closeCalls++
	return c.closeErr
}

// cryptBlock is an empty device with the open mapper luks-pvc_1.
type cryptBlock struct {
	stubBlock
	removeCalls int
	removeForce bool
	removeErr   error
}

func (b *cryptBlock) DeviceByDMName(context.Context, string) (*block.Device, error) {
	return block.NewCryptDeviceForTest("dm-0", "luks-pvc_1", "CRYPT-LUKS2-x"), nil
}

func (b *cryptBlock) DeviceByDMUUID(context.Context, string) (*block.Device, error) {
	return block.NewCryptDeviceForTest("dm-0", "luks-pvc_1", "CRYPT-LUKS2-x"), nil
}

func (b *cryptBlock) RemoveByDMUUID(_ context.Context, _ string, force bool) error {
	b.removeCalls++
	b.removeForce = force
	return b.removeErr
}

func TestEnsureDevice_FreshFormat(t *testing.T) {
	current := SecretInfo{Current: Secret{Name: "current", Passphrase: "pass"}}
	newService := func(crypt *deviceCrypt) *service {
		return &service{
			block:  &cryptBlock{stubBlock: stubBlock{buf: make([]byte, emptyRegionSize)}},
			crypt:  crypt,
			helper: &recordingHelper{},
		}
	}

	t.Run("a device formatted by this call is fresh", func(t *testing.T) {
		crypt := &deviceCrypt{mapperOpen: true}

		dev, err := newService(crypt).EnsureDevice(context.Background(), "/dev/nvme0n1", testVolume, current, nil)

		require.NoError(t, err)
		assert.Equal(t, 1, crypt.formatCalls)
		assert.True(t, dev.IsFreshFormat())
	})

	t.Run("a device that was already LUKS is not fresh", func(t *testing.T) {
		crypt := &deviceCrypt{isLUKS: true, mapperOpen: true}

		dev, err := newService(crypt).EnsureDevice(context.Background(), "/dev/nvme0n1", testVolume, current, nil)

		require.NoError(t, err)
		assert.Zero(t, crypt.formatCalls)
		assert.False(t, dev.IsFreshFormat())
	})
}

func TestEnsureDevice_ExistingHeaderRequiresCurrentPassphrase(t *testing.T) {
	crypt, helper := &deviceCrypt{isLUKS: true}, &recordingHelper{}
	s := &service{block: &cryptBlock{}, crypt: crypt, helper: helper}

	_, err := s.EnsureDevice(context.Background(), "/dev/nvme0n1", testVolume,
		SecretInfo{Previous: Secret{Name: "previous", Passphrase: "old"}}, nil)

	assert.ErrorIs(t, err, ErrEmptyPassphrase)
	assert.Zero(t, crypt.formatCalls)
	assert.Empty(t, helper.lockedVolumes, "invalid input must not take the lease (testVolume is RWX, the only mode that leases)")
}

func TestEnsurePassphrase_InvalidCurrentDoesNotTakeLease(t *testing.T) {
	helper := &recordingHelper{}
	s := &service{block: &cryptBlock{}, crypt: &deviceCrypt{isLUKS: true}, helper: helper}

	err := s.EnsurePassphrase(context.Background(), "/dev/sdx", testVolume,
		SecretInfo{Previous: Secret{Name: "previous", Passphrase: "old"}})

	assert.ErrorIs(t, err, ErrEmptyPassphrase)
	assert.Empty(t, helper.lockedVolumes, "invalid input must not take the lease (testVolume is RWX, the only mode that leases)")
}

func TestOpenDevice_Busy(t *testing.T) {
	t.Run("busy with the mapper open is success", func(t *testing.T) {
		s := &service{crypt: &deviceCrypt{mapperOpen: true, openErr: &cryptsetup.BusyDeviceError{}}}

		err := s.openDevice(context.Background(), "/dev/nvme0n1", "luks-pvc_1", "pass", cryptsetup.DefaultOpenOptions())

		assert.NoError(t, err)
	})

	t.Run("busy with the mapper not open is returned", func(t *testing.T) {
		s := &service{crypt: &deviceCrypt{openErr: &cryptsetup.BusyDeviceError{}}}

		err := s.openDevice(context.Background(), "/dev/nvme0n1", "luks-pvc_1", "pass", cryptsetup.DefaultOpenOptions())

		assert.True(t, tridenterrors.IsBusyDeviceError(err))
	})
}

func TestEnsureClose_CloseErrors(t *testing.T) {
	newService := func(blk *cryptBlock, closeErr error) *service {
		return &service{
			block:        blk,
			crypt:        &deviceCrypt{closeErr: closeErr},
			helper:       &recordingHelper{},
			closeTimeout: 20 * time.Millisecond,
		}
	}

	t.Run("a busy device is returned", func(t *testing.T) {
		err := newService(&cryptBlock{}, &cryptsetup.BusyDeviceError{}).EnsureClose(context.Background(), testVolume, "CRYPT-LUKS2-x")

		assert.True(t, tridenterrors.IsBusyDeviceError(err))
	})

	t.Run("other close errors are returned without removing the mapper", func(t *testing.T) {
		blk := &cryptBlock{}
		err := newService(blk, errors.New("dm ioctl failed")).EnsureClose(context.Background(), testVolume, "CRYPT-LUKS2-x")

		require.Error(t, err)
		assert.Zero(t, blk.removeCalls)
	})
}

func TestTryClose(t *testing.T) {
	const mapperName, mapperUUID = "luks-pvc_1", "CRYPT-LUKS2-x"
	ctx := context.Background()

	t.Run("missing mapper is success", func(t *testing.T) {
		crypt := &deviceCrypt{}
		s := &service{block: &goneBlock{}, crypt: crypt}
		require.NoError(t, s.tryClose(ctx, mapperName, mapperUUID))
		assert.Zero(t, crypt.closeCalls)
	})

	t.Run("closes an active mapper", func(t *testing.T) {
		crypt := &deviceCrypt{}
		s := &service{block: &cryptBlock{}, crypt: crypt}
		require.NoError(t, s.tryClose(ctx, mapperName, mapperUUID))
		assert.Equal(t, 1, crypt.closeCalls)
	})

	t.Run("busy is returned", func(t *testing.T) {
		s := &service{block: &cryptBlock{}, crypt: &deviceCrypt{closeErr: &cryptsetup.BusyDeviceError{}}}
		err := s.tryClose(ctx, mapperName, mapperUUID)
		assert.True(t, tridenterrors.IsBusyDeviceError(err))
	})

	t.Run("lookup errors are returned", func(t *testing.T) {
		sentinel := errors.New("sysfs read failed")
		s := &service{block: &resolveBlock{err: sentinel}, crypt: &deviceCrypt{}}
		assert.ErrorIs(t, s.tryClose(ctx, mapperName, mapperUUID), sentinel)
	})
}

func TestWaitForClose(t *testing.T) {
	const mapperName, mapperUUID = "luks-pvc_1", "CRYPT-LUKS2-x"
	ctx := context.Background()

	t.Run("returns on first success", func(t *testing.T) {
		crypt := &deviceCrypt{}
		s := &service{block: &cryptBlock{}, crypt: crypt, closeTimeout: 20 * time.Millisecond}
		require.NoError(t, s.waitForClose(ctx, mapperName, mapperUUID))
		assert.Equal(t, 1, crypt.closeCalls)
	})

	t.Run("busy until timeout is returned", func(t *testing.T) {
		s := &service{
			block:        &cryptBlock{},
			crypt:        &deviceCrypt{closeErr: &cryptsetup.BusyDeviceError{}},
			closeTimeout: 20 * time.Millisecond,
		}
		err := s.waitForClose(ctx, mapperName, mapperUUID)
		require.Error(t, err)
		assert.True(t, tridenterrors.IsBusyDeviceError(err))
	})

	t.Run("non-busy errors are not polled", func(t *testing.T) {
		closeErr := errors.New("dm ioctl failed")
		crypt := &deviceCrypt{closeErr: closeErr}
		s := &service{block: &cryptBlock{}, crypt: crypt, closeTimeout: time.Second}
		err := s.waitForClose(ctx, mapperName, mapperUUID)
		assert.ErrorIs(t, err, closeErr)
		assert.Equal(t, 1, crypt.closeCalls)
	})
}

func TestEnsureCloseHelper(t *testing.T) {
	const mapperName, mapperUUID = "luks-pvc_1", "CRYPT-LUKS2-x"
	ctx := context.Background()

	t.Run("close succeeds after cryptsetup close", func(t *testing.T) {
		crypt := &deviceCrypt{}
		s := &service{block: &cryptBlock{}, crypt: crypt, closeTimeout: 20 * time.Millisecond}
		require.NoError(t, s.ensureClose(ctx, mapperName, mapperUUID))
		assert.Equal(t, 1, crypt.closeCalls)
	})

	t.Run("a close error is returned without removing the mapper", func(t *testing.T) {
		closeErr := errors.New("cryptsetup failed")
		blk := &cryptBlock{}
		s := &service{block: blk, crypt: &deviceCrypt{closeErr: closeErr}}
		require.ErrorIs(t, s.ensureClose(ctx, mapperName, mapperUUID), closeErr)
		assert.Zero(t, blk.removeCalls)
	})

	t.Run("busy is returned", func(t *testing.T) {
		s := &service{
			block:        &cryptBlock{},
			crypt:        &deviceCrypt{closeErr: &cryptsetup.BusyDeviceError{}},
			closeTimeout: 20 * time.Millisecond,
		}
		err := s.ensureClose(ctx, mapperName, mapperUUID)
		assert.True(t, tridenterrors.IsBusyDeviceError(err))
	})
}

type goneBlock struct{ stubBlock }

func (b *goneBlock) DeviceByDMUUID(context.Context, string) (*block.Device, error) {
	return nil, block.NewDeviceNotFoundErrorForTest("CRYPT-LUKS2-x")
}

func (b *goneBlock) DeviceByDMName(context.Context, string) (*block.Device, error) {
	return nil, block.NewDeviceNotFoundErrorForTest("luks-pvc_1")
}

type resolveBlock struct {
	stubBlock
	byUUID *block.Device
	byName *block.Device
	err    error
	uuids  []string
	names  []string
}

func (b *resolveBlock) DeviceByDMUUID(_ context.Context, uuid string) (*block.Device, error) {
	b.uuids = append(b.uuids, uuid)
	if b.err != nil {
		return nil, b.err
	}
	if b.byUUID == nil {
		return nil, block.NewDeviceNotFoundErrorForTest(uuid)
	}
	return b.byUUID, nil
}

func (b *resolveBlock) DeviceByDMName(_ context.Context, name string) (*block.Device, error) {
	b.names = append(b.names, name)
	if b.err != nil {
		return nil, b.err
	}
	if b.byName == nil {
		return nil, block.NewDeviceNotFoundErrorForTest(name)
	}
	return b.byName, nil
}

func TestResolveMapper(t *testing.T) {
	ctx := context.Background()
	recorded := block.NewCryptDeviceForTest("dm-0", "luks-pvc_1", "CRYPT-LUKS2-x")
	named := block.NewCryptDeviceForTest("dm-1", "luks-pvc_1", "CRYPT-LUKS2-y")

	t.Run("a dm UUID resolves the mapper by UUID only", func(t *testing.T) {
		blk := &resolveBlock{byUUID: recorded, byName: named}

		dmInfo, err := (&service{block: blk}).resolveMapper(ctx, testVolume, "CRYPT-LUKS2-x")

		require.NoError(t, err)
		assert.Equal(t, "CRYPT-LUKS2-x", dmInfo.UUID())
		assert.Equal(t, "luks-pvc_1", dmInfo.Name())
		assert.Equal(t, []string{"CRYPT-LUKS2-x"}, blk.uuids)
		assert.Empty(t, blk.names)
	})

	t.Run("a dm UUID that is not found is not substituted by the mapper name", func(t *testing.T) {
		blk := &resolveBlock{byName: named}

		_, err := (&service{block: blk}).resolveMapper(ctx, testVolume, "CRYPT-LUKS2-x")

		assert.True(t, tridenterrors.IsNotFoundError(err))
		assert.Empty(t, blk.names)
	})

	t.Run("without a dm UUID the mapper named from the internal ID is used", func(t *testing.T) {
		blk := &resolveBlock{byName: named}

		dmInfo, err := (&service{block: blk}).resolveMapper(ctx, testVolume, "")

		require.NoError(t, err)
		assert.Equal(t, "CRYPT-LUKS2-y", dmInfo.UUID())
		assert.Equal(t, []string{"luks-pvc_1"}, blk.names)
		assert.Empty(t, blk.uuids)
	})

	t.Run("without a dm UUID a missing named mapper is not found", func(t *testing.T) {
		blk := &resolveBlock{}

		_, err := (&service{block: blk}).resolveMapper(ctx, testVolume, "")

		assert.True(t, tridenterrors.IsNotFoundError(err))
	})

	t.Run("without a dm UUID or an internal ID nothing is looked up", func(t *testing.T) {
		blk := &resolveBlock{byUUID: recorded, byName: named}

		_, err := (&service{block: blk}).resolveMapper(ctx, VolumeInfo{Name: "pvc-1"}, "")

		assert.True(t, tridenterrors.IsNotFoundError(err))
		assert.Empty(t, blk.uuids)
		assert.Empty(t, blk.names)
	})

	t.Run("a host read failure is returned and is not a not-found", func(t *testing.T) {
		errRead := errors.New("sysfs unreadable")
		for name, dmUUID := range map[string]string{"by UUID": "CRYPT-LUKS2-x", "by name": ""} {
			t.Run(name, func(t *testing.T) {
				_, err := (&service{block: &resolveBlock{err: errRead}}).resolveMapper(ctx, testVolume, dmUUID)

				assert.ErrorIs(t, err, errRead)
				assert.False(t, tridenterrors.IsNotFoundError(err))
			})
		}
	})

	t.Run("a device that is not a LUKS mapper is rejected and is not a not-found", func(t *testing.T) {
		for name, dev := range map[string]*block.Device{
			"multipath map": block.NewMapperDeviceForTest("dm-2", "mpath-3600a0980"),
			"no dm info":    block.NewDeviceForTest("nvme0n1"),
		} {
			t.Run(name, func(t *testing.T) {
				_, err := (&service{block: &resolveBlock{byUUID: dev}}).resolveMapper(ctx, testVolume, "CRYPT-LUKS2-x")

				require.Error(t, err)
				assert.False(t, tridenterrors.IsNotFoundError(err))
			})
		}
	})
}

func TestDeviceByUUID(t *testing.T) {
	ctx := context.Background()

	t.Run("returns the crypt device", func(t *testing.T) {
		blk := &resolveBlock{byUUID: block.NewCryptDeviceForTest("dm-0", "luks-pvc_1", "CRYPT-LUKS2-x")}

		dev, err := (&service{block: blk}).DeviceByUUID(ctx, "CRYPT-LUKS2-x")

		require.NoError(t, err)
		assert.Equal(t, "CRYPT-LUKS2-x", dev.ID())
		assert.Equal(t, "luks-pvc_1", dev.MapperName())
	})

	t.Run("a missing device is not found", func(t *testing.T) {
		_, err := (&service{block: &resolveBlock{}}).DeviceByUUID(ctx, "CRYPT-LUKS2-x")

		assert.True(t, tridenterrors.IsNotFoundError(err))
	})

	t.Run("a device that is not a LUKS mapper is rejected and is not a not-found", func(t *testing.T) {
		for name, dev := range map[string]*block.Device{
			"multipath map": block.NewMapperDeviceForTest("dm-2", "mpath-3600a0980"),
			"no dm info":    block.NewDeviceForTest("nvme0n1"),
		} {
			t.Run(name, func(t *testing.T) {
				_, err := (&service{block: &resolveBlock{byUUID: dev}}).DeviceByUUID(ctx, "CRYPT-LUKS2-x")

				require.Error(t, err)
				assert.False(t, tridenterrors.IsNotFoundError(err))
			})
		}
	})
}

func TestEnsureClose_NonLUKSDeviceIsNotTreatedAsMissing(t *testing.T) {
	helper := &recordingHelper{}
	crypt := &deviceCrypt{}
	blk := &resolveBlock{byUUID: block.NewMapperDeviceForTest("dm-2", "mpath-3600a0980")}
	s := &service{block: blk, crypt: crypt, helper: helper}

	err := s.EnsureClose(context.Background(), testVolume, "CRYPT-LUKS2-x")

	require.Error(t, err)
	assert.False(t, tridenterrors.IsNotFoundError(err))
	assert.Zero(t, crypt.closeCalls)
	assert.Empty(t, helper.lockedVolumes)
}

func TestEnsureResize_MissingDeviceIsNotFound(t *testing.T) {
	helper := &recordingHelper{}
	crypt := &deviceCrypt{}
	s := &service{block: &resolveBlock{}, crypt: crypt, helper: helper}

	err := s.EnsureResize(context.Background(), testVolume, "CRYPT-LUKS2-x", SecretInfo{Current: lockTestSecret})

	assert.True(t, tridenterrors.IsNotFoundError(err))
	assert.Zero(t, crypt.resizeCalls)
	assert.Empty(t, helper.lockedVolumes)
}

func TestEnsureResize_NoPassphraseIsInvalidInput(t *testing.T) {
	helper := &recordingHelper{}
	s := &service{block: &resolveBlock{}, crypt: &deviceCrypt{}, helper: helper}

	err := s.EnsureResize(context.Background(), testVolume, "CRYPT-LUKS2-x", SecretInfo{})

	assert.True(t, tridenterrors.IsInvalidInputError(err))
	assert.Empty(t, helper.lockedVolumes, "invalid input must not take the lease")
}

type namedBlock struct {
	stubBlock
	dmNames []string
	dmUUIDs []string
}

func (b *namedBlock) DeviceByDMName(_ context.Context, name string) (*block.Device, error) {
	b.dmNames = append(b.dmNames, name)
	return block.NewCryptDeviceForTest("dm-0", name, "CRYPT-LUKS2-x"), nil
}

func (b *namedBlock) DeviceByDMUUID(_ context.Context, uuid string) (*block.Device, error) {
	b.dmUUIDs = append(b.dmUUIDs, uuid)
	return block.NewCryptDeviceForTest("dm-0", "luks-pvc_1", uuid), nil
}

func TestEnsureClose_ResolvesMapperByInternalIDWithoutDMUUID(t *testing.T) {
	t.Run("closes the mapper named from the internal ID", func(t *testing.T) {
		blk := &namedBlock{}
		crypt := &deviceCrypt{}
		helper := &recordingHelper{}
		s := &service{block: blk, crypt: crypt, helper: helper}

		require.NoError(t, s.EnsureClose(context.Background(), testVolume, ""))

		assert.Equal(t, []string{"luks-pvc_1"}, blk.dmNames)
		assert.Equal(t, 1, crypt.closeCalls)
		assert.Equal(t, []string{"CRYPT-LUKS2-x"}, blk.dmUUIDs)
		assert.Equal(t, []string{"pvc-1"}, helper.lockedVolumes)
	})

	t.Run("without a dm UUID or an internal ID only the lock is released", func(t *testing.T) {
		blk := &namedBlock{}
		crypt := &deviceCrypt{}
		helper := &recordingHelper{}
		s := &service{block: blk, crypt: crypt, helper: helper}
		vol := VolumeInfo{Name: "pvc-1", Access: config.ReadWriteMany}

		require.NoError(t, s.EnsureClose(context.Background(), vol, ""))

		assert.Empty(t, blk.dmNames)
		assert.Empty(t, blk.dmUUIDs)
		assert.Zero(t, crypt.closeCalls)
		assert.Equal(t, []string{"pvc-1"}, helper.lockedVolumes)
	})
}

func TestEnsureClose_ReleasesLockWithoutDevice(t *testing.T) {
	for name, dmUUID := range map[string]string{"no dm UUID": "", "dm device not found": "CRYPT-LUKS2-x"} {
		t.Run(name+" releases the lock", func(t *testing.T) {
			helper := &recordingHelper{}
			crypt := &deviceCrypt{}
			s := &service{block: &goneBlock{}, crypt: crypt, helper: helper}

			require.NoError(t, s.EnsureClose(context.Background(), testVolume, dmUUID))

			assert.Equal(t, []string{"pvc-1"}, helper.lockedVolumes)
			assert.Equal(t, 1, helper.releaseCalls)
			assert.Zero(t, crypt.closeCalls)
		})

		t.Run(name+" returns a failed lock delete", func(t *testing.T) {
			helper := &recordingHelper{releaseErr: distlock.ErrLockDeleteFailed}
			s := &service{block: &goneBlock{}, crypt: &deviceCrypt{}, helper: helper}

			assert.ErrorIs(t, s.EnsureClose(context.Background(), testVolume, dmUUID), distlock.ErrLockDeleteFailed)
		})

		t.Run(name+" takes no lock unless ReadWriteMany", func(t *testing.T) {
			helper := &recordingHelper{}
			s := &service{block: &goneBlock{}, crypt: &deviceCrypt{}, helper: helper}
			vol := VolumeInfo{Name: "pvc-1", UUID: "pvc_1", Access: config.ReadWriteOnce}

			require.NoError(t, s.EnsureClose(context.Background(), vol, dmUUID))

			assert.Empty(t, helper.lockedVolumes)
			assert.Zero(t, helper.releaseCalls)
		})
	}
}

// The lock and the recorded names are keyed by the volume name and the mapper by its UUID, so neither may be empty.
func TestVolumeInfoIsRequired(t *testing.T) {
	key := SecretInfo{Current: Secret{Name: "current", Passphrase: "pass"}}
	for name, vol := range map[string]VolumeInfo{
		"no name": {UUID: "pvc_1"},
		"no uuid": {Name: "pvc-1"},
	} {
		t.Run("EnsureDevice "+name, func(t *testing.T) {
			helper := &recordingHelper{}
			s := &service{crypt: &deviceCrypt{}, helper: helper}

			_, err := s.EnsureDevice(context.Background(), "/dev/nvme0n1", vol, key, nil)

			assert.Error(t, err)
			assert.Empty(t, helper.lockedVolumes)
		})

		t.Run("EnsurePassphrase "+name, func(t *testing.T) {
			helper := &recordingHelper{}
			s := &service{crypt: &deviceCrypt{}, helper: helper}

			err := s.EnsurePassphrase(context.Background(), "/dev/nvme0n1", vol, key)

			assert.Error(t, err)
			assert.Empty(t, helper.lockedVolumes)
		})
	}
}

var mutatingOperations = map[string]func(s *service, vol VolumeInfo) error{
	"EnsureDevice": func(s *service, vol VolumeInfo) error {
		_, err := s.EnsureDevice(context.Background(), "/dev/nvme0n1", vol, SecretInfo{Current: lockTestSecret}, nil)
		return err
	},
	"EnsurePassphrase": func(s *service, vol VolumeInfo) error {
		return s.EnsurePassphrase(context.Background(), "/dev/nvme0n1", vol, SecretInfo{Current: lockTestSecret})
	},
	"EnsureClose": func(s *service, vol VolumeInfo) error {
		return s.EnsureClose(context.Background(), vol, "CRYPT-LUKS2-x")
	},
	"EnsureResize": func(s *service, vol VolumeInfo) error {
		return s.EnsureResize(context.Background(), vol, "CRYPT-LUKS2-x", SecretInfo{Current: lockTestSecret})
	},
}

var lockTestSecret = Secret{Name: "current", Passphrase: "pass"}

func newLockTestService(helper *recordingHelper) (*service, *deviceCrypt) {
	crypt := &deviceCrypt{stubCrypt: stubCrypt{testFn: func(string) error { return nil }}}
	return &service{
		block:  &cryptBlock{stubBlock: stubBlock{buf: make([]byte, emptyRegionSize)}},
		crypt:  crypt,
		helper: helper,
	}, crypt
}

// Every operation that writes or opens the LUKS header of a ReadWriteMany volume runs under the volume's lock,
// keyed by the CSI volume ID. A lock error is returned unchanged, so a driver can tell a conflict from a
// cryptsetup failure, and no cryptsetup mutation runs without the lock.
func TestMutatingOperationsRunUnderVolumeLock(t *testing.T) {
	errLock := errors.New("lock held by another host")

	for name, run := range mutatingOperations {
		t.Run(name+" locks the volume", func(t *testing.T) {
			helper := &recordingHelper{}
			s, _ := newLockTestService(helper)

			_ = run(s, testVolume)

			assert.Equal(t, []string{"pvc-1"}, helper.lockedVolumes)
			assert.Zero(t, helper.unlockedRecords)
		})

		t.Run(name+" returns the lock error and does not touch the header", func(t *testing.T) {
			helper := &recordingHelper{lockErr: errLock}
			s, crypt := newLockTestService(helper)

			err := run(s, testVolume)

			assert.ErrorIs(t, err, errLock)
			assert.Zero(t, crypt.formatCalls)
			assert.Zero(t, crypt.changeKeyCalls)
			assert.Zero(t, crypt.closeCalls)
			assert.Zero(t, crypt.resizeCalls)
			assert.Empty(t, helper.calls)
		})
	}
}

// Only a volume shared by hosts (ReadWriteMany) needs the lock; any other access mode, including an unset one
// from a tracking file written before access modes were recorded, runs without asking for a lock.
func TestMutatingOperationsSkipLockUnlessReadWriteMany(t *testing.T) {
	for _, access := range []config.AccessMode{"", config.ReadWriteOnce, config.ReadWriteOncePod, config.ReadOnlyMany} {
		vol := VolumeInfo{Name: "pvc-1", UUID: "pvc_1", Access: access}
		for name, run := range mutatingOperations {
			t.Run(name+" "+string(access), func(t *testing.T) {
				errLock := errors.New("lock must not be taken")
				helper := &recordingHelper{lockErr: errLock}
				s, _ := newLockTestService(helper)

				err := run(s, vol)

				assert.NotErrorIs(t, err, errLock)
				assert.Empty(t, helper.lockedVolumes)
			})
		}
	}
}

func TestWithLock_LockerError(t *testing.T) {
	errProvider := errors.New("k8s clients are nil")
	s := &service{helper: NewHelper(noopRecorder{}, &failingProvider{err: errProvider})}
	ran := false

	err := s.withLock(context.Background(), testVolume, func(context.Context) error { ran = true; return nil })

	assert.ErrorIs(t, err, errProvider)
	assert.False(t, ran)
}

type failingProvider struct{ err error }

func (p *failingProvider) Locker(context.Context, string) (distlock.Locker, error) { return nil, p.err }

type capturingRecorder struct {
	volume string
	update *models.NodeVolumeUpdate
	err    error
}

func (r *capturingRecorder) UpdateVolume(_ context.Context, volumeName string, update *models.NodeVolumeUpdate) error {
	r.volume, r.update = volumeName, update
	return r.err
}

func TestHelperRecord_SendsOnlyPassphraseNamesAsVolumeUpdate(t *testing.T) {
	r := &capturingRecorder{}
	h := NewHelper(r, noopProvider{})

	require.NoError(t, h.record(context.Background(), testVolume.Name, []string{"A", "B"}))

	assert.Equal(t, testVolume.Name, r.volume)
	require.NotNil(t, r.update)
	require.NotNil(t, r.update.LUKSPassphraseNames)
	assert.Equal(t, []string{"A", "B"}, *r.update.LUKSPassphraseNames)
	assert.Equal(t, &models.NodeVolumeUpdate{LUKSPassphraseNames: r.update.LUKSPassphraseNames}, r.update,
		"no other volume fields may be updated")
}

func TestHelperRecord_PropagatesUpdateError(t *testing.T) {
	errUpdate := errors.New("tvol patch failed")
	h := NewHelper(&capturingRecorder{err: errUpdate}, noopProvider{})

	assert.ErrorIs(t, h.record(context.Background(), testVolume.Name, []string{"A"}), errUpdate)
}

func TestNew_PanicsOnNilDependency(t *testing.T) {
	assert.PanicsWithValue(t, msgFailedConstructor+": nil cryptsetup adapter", func() {
		New(nil, &stubBlock{}, NewNoopHelper())
	})
	assert.PanicsWithValue(t, msgFailedConstructor+": nil block adapter", func() {
		New(&stubCrypt{}, nil, NewNoopHelper())
	})
	assert.PanicsWithValue(t, msgFailedConstructor+": nil helper", func() {
		New(&stubCrypt{}, &stubBlock{}, nil)
	})
}

func TestNewHelper_PanicsOnNilDependency(t *testing.T) {
	assert.PanicsWithValue(t, msgFailedHelperConstructor+": nil recorder", func() {
		NewHelper(nil, noopProvider{})
	})
	assert.PanicsWithValue(t, msgFailedHelperConstructor+": nil provider", func() {
		NewHelper(noopRecorder{}, nil)
	})
}
