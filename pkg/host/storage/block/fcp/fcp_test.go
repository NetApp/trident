// Copyright 2026 NetApp, Inc. All Rights Reserved.

package fcp

import (
	"context"
	"fmt"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netapp/trident/config"
	"github.com/netapp/trident/pkg/host/adapter/block"
	blocksvc "github.com/netapp/trident/pkg/host/service/block"
	"github.com/netapp/trident/pkg/host/service/fcp"
	"github.com/netapp/trident/pkg/host/service/filesystem"
	"github.com/netapp/trident/pkg/host/service/luks"
	"github.com/netapp/trident/pkg/host/service/mpath"
	"github.com/netapp/trident/pkg/host/service/scsi"
	"github.com/netapp/trident/pkg/host/storage"
	tridenterrors "github.com/netapp/trident/utils/errors"
	"github.com/netapp/trident/utils/models"
)

const (
	testWWNN       = "20:00:00:a0:98:00:00:01"
	testSerial     = "SERIAL01"
	testWWID       = "naa.600a0980"
	testMpathUUID  = "mpath-3600a0980"
	testCryptUUID  = "CRYPT-LUKS2-abc"
	testInternalID = "trident_pvc_1"
	testVolumeID   = "pvc-1"
	testMapperName = "3600a0980"
	testLUKSName   = "luks-trident_pvc_1"
)

func seqErr(errs []error, i int) error {
	if i < len(errs) {
		return errs[i]
	}
	return nil
}

type fcpStub struct {
	fcp.Service
	log       *[]string
	zoningErr error
	paths     []fcp.Path
	pathsErr  error
}

func (f *fcpStub) EnsureZoning(_ context.Context, wwnn string) error {
	*f.log = append(*f.log, "fcp.zoning "+wwnn)
	return f.zoningErr
}

func (f *fcpStub) PathsForTarget(_ context.Context, wwnn string) ([]fcp.Path, error) {
	*f.log = append(*f.log, "fcp.paths "+wwnn)
	return f.paths, f.pathsErr
}

type scsiStub struct {
	scsi.Service
	log          *[]string
	devices      []*scsi.Device
	ensureErr    error
	deleteErrs   []error
	deleteN      int
	resizeErr    error
	byWWID       []*scsi.Device
	byWWIDErr    error
	bySerial     []*scsi.Device
	bySerialErr  error
	ensureLUN    int
	ensureSerial string
}

func (s *scsiStub) EnsureDevices(_ context.Context, _ []scsi.Path, lun int, serial string) ([]*scsi.Device, error) {
	s.ensureLUN, s.ensureSerial = lun, serial
	*s.log = append(*s.log, "scsi.ensure")
	return s.devices, s.ensureErr
}

func (s *scsiStub) EnsureDelete(_ context.Context, wwid string, force bool) error {
	*s.log = append(*s.log, fmt.Sprintf("scsi.delete %s force=%t", wwid, force))
	err := seqErr(s.deleteErrs, s.deleteN)
	s.deleteN++
	return err
}

func (s *scsiStub) EnsureResize(_ context.Context, wwid string, size uint64) error {
	*s.log = append(*s.log, fmt.Sprintf("scsi.resize %s %d", wwid, size))
	return s.resizeErr
}

func (s *scsiStub) DevicesByWWID(_ context.Context, wwid string) ([]*scsi.Device, error) {
	*s.log = append(*s.log, "scsi.bywwid "+wwid)
	return s.byWWID, s.byWWIDErr
}

func (s *scsiStub) DevicesBySerial(_ context.Context, _ []scsi.Path, lun int, serial string) ([]*scsi.Device, error) {
	*s.log = append(*s.log, fmt.Sprintf("scsi.byserial %d %s", lun, serial))
	return s.bySerial, s.bySerialErr
}

type mpathStub struct {
	mpath.Service
	log        *[]string
	preErr     error
	ensureDev  *mpath.Device
	ensureErr  error
	dev        *mpath.Device
	byUUIDErr  error
	flushErrs  []error
	flushN     int
	expandErr  error
	ghostErr   error
	ensureArgs []string
}

func (m *mpathStub) PreChecks(context.Context) error {
	*m.log = append(*m.log, "mpath.prechecks")
	return m.preErr
}

func (m *mpathStub) EnsureDevice(_ context.Context, sd []string, serial string) (*mpath.Device, error) {
	m.ensureArgs = append(append([]string{}, sd...), serial)
	*m.log = append(*m.log, "mpath.ensure")
	return m.ensureDev, m.ensureErr
}

func (m *mpathStub) DeviceByUUID(_ context.Context, uuid string) (*mpath.Device, error) {
	*m.log = append(*m.log, "mpath.bydevuuid "+uuid)
	return m.dev, m.byUUIDErr
}

func (m *mpathStub) EnsureFlush(_ context.Context, uuid string, force bool) error {
	*m.log = append(*m.log, fmt.Sprintf("mpath.flush %s force=%t", uuid, force))
	err := seqErr(m.flushErrs, m.flushN)
	m.flushN++
	return err
}

func (m *mpathStub) EnsureExpand(_ context.Context, uuid string, size uint64) error {
	*m.log = append(*m.log, fmt.Sprintf("mpath.expand %s %d", uuid, size))
	return m.expandErr
}

func (m *mpathStub) RemoveGhostDevice(_ context.Context, uuid, serial string) error {
	*m.log = append(*m.log, fmt.Sprintf("mpath.ghost %s %s", uuid, serial))
	return m.ghostErr
}

type luksStub struct {
	luks.Service
	log           *[]string
	preErr        error
	ensureDev     *luks.Device
	ensureErr     error
	closeErrs     []error
	closeN        int
	closeVols     []luks.VolumeInfo
	byInternal    *luks.Device
	byInternalErr error
	byUUID        *luks.Device
	byUUIDErr     error
	resizeErr     error
	resizeVol     luks.VolumeInfo
	resizeSecret  luks.Secret
	passErr       error
	passRaw       string
	passVol       luks.VolumeInfo
	passSecrets   luks.SecretInfo
	ensureRaw     string
	ensureVol     luks.VolumeInfo
}

func (l *luksStub) PreChecks(context.Context) error {
	*l.log = append(*l.log, "luks.prechecks")
	return l.preErr
}

func (l *luksStub) DeviceByInternalID(_ context.Context, id string) (*luks.Device, error) {
	*l.log = append(*l.log, "luks.byinternal "+id)
	return l.byInternal, l.byInternalErr
}

func (l *luksStub) DeviceByUUID(_ context.Context, uuid string) (*luks.Device, error) {
	*l.log = append(*l.log, "luks.byuuid "+uuid)
	return l.byUUID, l.byUUIDErr
}

func (l *luksStub) EnsureDevice(
	_ context.Context, raw string, vol luks.VolumeInfo, _ luks.SecretInfo, _ *luks.EnsureDeviceOptions,
) (*luks.Device, error) {
	l.ensureRaw, l.ensureVol = raw, vol
	*l.log = append(*l.log, "luks.ensure "+raw)
	return l.ensureDev, l.ensureErr
}

func (l *luksStub) EnsureClose(_ context.Context, vol luks.VolumeInfo, uuid string) error {
	l.closeVols = append(l.closeVols, vol)
	*l.log = append(*l.log, "luks.close "+uuid)
	err := seqErr(l.closeErrs, l.closeN)
	l.closeN++
	return err
}

func (l *luksStub) EnsureResize(_ context.Context, vol luks.VolumeInfo, uuid string, secInfo luks.SecretInfo) error {
	l.resizeVol, l.resizeSecret = vol, secInfo.Current
	*l.log = append(*l.log, "luks.resize "+uuid)
	return l.resizeErr
}

func (l *luksStub) EnsurePassphrase(
	_ context.Context, raw string, vol luks.VolumeInfo, sec luks.SecretInfo,
) error {
	l.passRaw, l.passVol, l.passSecrets = raw, vol, sec
	*l.log = append(*l.log, "luks.passphrase "+raw)
	return l.passErr
}

type blockStub struct {
	blocksvc.Service
	log         *[]string
	resolved    blocksvc.FilesystemType
	resolveErr  error
	resolvePath string
	resolveSkip bool
	formatErr   error
	formatProbe blocksvc.ProbeMode
	formatPath  string
	formatFS    string
	repairs     int
	top         *block.Device
	topErr      error
	topNames    []string
	stack       []*block.Device
	stackErr    error
	stackFrom   string
	stale       bool
	staleErr    error
	byName      *block.Device
	byNames     map[string]*block.Device
	byNameErr   error
	byNameArg   string
}

func (b *blockStub) ResolveType(
	_ context.Context, path, _, _ string, skip bool,
) (blocksvc.FilesystemType, error) {
	b.resolvePath, b.resolveSkip = path, skip
	*b.log = append(*b.log, "block.resolvetype "+path)
	return b.resolved, b.resolveErr
}

func (b *blockStub) EnsureFormat(
	_ context.Context, path, fsType, _ string, probe blocksvc.ProbeMode,
) error {
	b.formatPath, b.formatFS, b.formatProbe = path, fsType, probe
	*b.log = append(*b.log, "block.format "+path)
	return b.formatErr
}

func (b *blockStub) Repair(_ context.Context, path string, _ blocksvc.FilesystemType) {
	b.repairs++
	*b.log = append(*b.log, "block.repair "+path)
}

func (b *blockStub) ResolveTopDevice(_ context.Context, names ...string) (*block.Device, error) {
	b.topNames = names
	*b.log = append(*b.log, "block.top")
	return b.top, b.topErr
}

func (b *blockStub) ResolveDeviceStack(_ context.Context, name string) ([]*block.Device, error) {
	b.stackFrom = name
	*b.log = append(*b.log, "block.stack "+name)
	return b.stack, b.stackErr
}

func (b *blockStub) IsMapperStale(context.Context, string, string) (bool, error) {
	return b.stale, b.staleErr
}

func (b *blockStub) Device(_ context.Context, name string) (*block.Device, error) {
	b.byNameArg = name
	*b.log = append(*b.log, "block.device "+name)
	if dev, ok := b.byNames[name]; ok {
		return dev, nil
	}
	if b.byName == nil && b.byNameErr == nil {
		return nil, tridenterrors.NotFoundError("device %s not found", name)
	}
	return b.byName, b.byNameErr
}

type fsStub struct {
	filesystem.Service
	log            *[]string
	mounted        bool
	mountedErr     error
	mountErr       error
	mountSource    filesystem.Source
	mountPoint     string
	mountOptions   string
	mountFS        string
	unmountErr     error
	unmountForce   bool
	expandMountErr error
	expandPre      uint64
	expandPost     uint64
	expandErr      error
	expandSource   filesystem.Source
	expandPoint    string
	isMountedSrc   filesystem.Source
	isMountedPoint string
}

func (f *fsStub) IsMounted(_ context.Context, src filesystem.Source, point string) (bool, error) {
	f.isMountedSrc, f.isMountedPoint = src, point
	*f.log = append(*f.log, "fs.ismounted")
	return f.mounted, f.mountedErr
}

func (f *fsStub) EnsureMount(
	_ context.Context, src filesystem.Source, point, options string, fsType filesystem.Type,
) error {
	f.mountSource, f.mountPoint, f.mountOptions, f.mountFS = src, point, options, fsType
	*f.log = append(*f.log, "fs.mount "+point)
	return f.mountErr
}

func (f *fsStub) EnsureUnmount(_ context.Context, point string, force bool) error {
	f.unmountForce = force
	*f.log = append(*f.log, fmt.Sprintf("fs.unmount %s force=%t", point, force))
	return f.unmountErr
}

func (f *fsStub) RemoveExpandMount(_ context.Context, staging string) error {
	*f.log = append(*f.log, "fs.removeexpandmount "+staging)
	return f.expandMountErr
}

func (f *fsStub) EnsureExpand(
	_ context.Context, src filesystem.Source, point, _ string, _ filesystem.Type,
) (uint64, uint64, error) {
	f.expandSource, f.expandPoint = src, point
	*f.log = append(*f.log, "fs.expand")
	return f.expandPre, f.expandPost, f.expandErr
}

type rig struct {
	log   *[]string
	fcp   *fcpStub
	scsi  *scsiStub
	mpath *mpathStub
	luks  *luksStub
	block *blockStub
	fs    *fsStub
	d     *Driver
}

func newRig() *rig {
	log := &[]string{}
	r := &rig{
		log: log,
		fcp: &fcpStub{log: log, paths: []fcp.Path{fcp.NewPathForTest(1, 2)}},
		scsi: &scsiStub{
			log:     log,
			devices: []*scsi.Device{scsi.NewDeviceForTest("sdb", testWWID, 7)},
			byWWID:  []*scsi.Device{scsi.NewDeviceForTest("sdb", testWWID, 7)},
		},
		mpath: &mpathStub{
			log:       log,
			ensureDev: mpath.NewDeviceForTest("dm-3", testMapperName, testMpathUUID, 100),
			dev:       mpath.NewDeviceForTest("dm-3", testMapperName, testMpathUUID, 100),
		},
		luks: &luksStub{
			log:           log,
			ensureDev:     luks.NewDeviceForTest("dm-4", testLUKSName, testCryptUUID),
			byInternalErr: tridenterrors.NotFoundError("no mapper open"),
			byUUID:        luks.NewSizedDeviceForTest("dm-4", testLUKSName, testCryptUUID, 100),
		},
		block: &blockStub{
			log:      log,
			resolved: "ext4",
			top:      block.NewSizedDeviceForTest("dm-3", 100),
		},
		fs: &fsStub{log: log},
	}
	r.d = newDriver(
		WithFCP(r.fcp), WithSCSI(r.scsi), WithMpath(r.mpath), WithLUKS(r.luks), WithBlock(r.block),
		WithFilesystem(r.fs),
	)
	return r
}

func (r *rig) calls() []string { return *r.log }

func fcpAttachSpec() *models.VolumeAttachSpec {
	spec := &models.VolumeAttachSpec{InternalID: testInternalID, MountPoint: "/staging"}
	spec.FCTargetWWNN = testWWNN
	spec.FCPLunNumber = 7
	spec.FCPLunSerial = testSerial
	spec.Filesystem = "ext4"
	return spec
}

func fcpStackState(devices ...models.BlockDeviceInfo) *models.VolumeAttachState {
	state := &models.VolumeAttachState{GlobalMount: "/staging", Filesystem: "ext4"}
	state.FCTargetWWNN = testWWNN
	state.FCPLunSerial = testSerial
	state.Devices = devices
	return state
}

func diskInfo() models.BlockDeviceInfo {
	return models.BlockDeviceInfo{ID: testWWID, Type: models.BlockDeviceDisk, Name: "sdb"}
}

func mpathInfo() models.BlockDeviceInfo {
	return models.BlockDeviceInfo{ID: testMpathUUID, Type: models.BlockDeviceMpath, Name: testMapperName, Base: testWWID}
}

func cryptInfo() models.BlockDeviceInfo {
	return models.BlockDeviceInfo{ID: testCryptUUID, Type: models.BlockDeviceCrypt, Name: testLUKSName, Base: testMpathUUID}
}

// wwpnService answers only InitiatorWWPNMap. Any other Service method panics on the nil embedded interface.
type wwpnService struct {
	fcp.Service

	wwpns map[string][]string
	err   error
}

func (w wwpnService) InitiatorWWPNMap(context.Context) (map[string][]string, error) {
	return w.wwpns, w.err
}

func TestDriver_RegisterNode(t *testing.T) {
	ctx := context.Background()
	wwpns := map[string][]string{"10:00:00:00:00:00:00:01": {"20:00:00:00:00:00:00:01"}}

	t.Run("writes the initiator WWPN map on the node", func(t *testing.T) {
		d := newDriver(WithFCP(wwpnService{wwpns: wwpns}))
		node := &models.Node{Name: "node1", NQN: "nqn.keep"}

		assert.NoError(t, d.Register(ctx, node))

		assert.Equal(t, wwpns, node.HostWWPNMap)
		assert.Equal(t, "node1", node.Name, "Register writes only the protocol's own fields")
		assert.Equal(t, "nqn.keep", node.NQN)
	})

	t.Run("a nil node is rejected", func(t *testing.T) {
		d := newDriver(WithFCP(wwpnService{wwpns: wwpns}))

		assert.Error(t, d.Register(ctx, nil))
	})

	t.Run("a host without an FC HBA is an inactive transport and the node is unchanged", func(t *testing.T) {
		cause := fmt.Errorf("%w: %w", fcp.ErrTransportNotLoaded, syscall.ENOENT)
		d := newDriver(WithFCP(wwpnService{err: cause}))
		node := &models.Node{HostWWPNMap: map[string][]string{"previous": nil}}

		err := d.Register(ctx, node)

		assert.ErrorIs(t, err, storage.ErrTransportNotLoaded)
		assert.ErrorIs(t, err, syscall.ENOENT)
		assert.Equal(t, map[string][]string{"previous": nil}, node.HostWWPNMap)
	})

	t.Run("a sysfs read failure does not mark the transport inactive and the node is unchanged", func(t *testing.T) {
		cause := fmt.Errorf("could not read FC remote ports: %w", syscall.EIO)
		d := newDriver(WithFCP(wwpnService{err: cause}))
		node := &models.Node{HostWWPNMap: map[string][]string{"previous": nil}}

		err := d.Register(ctx, node)

		assert.ErrorIs(t, err, cause)
		assert.NotErrorIs(t, err, storage.ErrTransportNotLoaded)
		assert.Equal(t, map[string][]string{"previous": nil}, node.HostWWPNMap)
	})

	t.Run("empty initiator map is recorded and is not an error", func(t *testing.T) {
		d := newDriver(WithFCP(wwpnService{wwpns: map[string][]string{}}))
		node := &models.Node{HostWWPNMap: wwpns}

		assert.NoError(t, d.Register(ctx, node))
		assert.Equal(t, map[string][]string{}, node.HostWWPNMap)
	})
}

func TestPreChecks(t *testing.T) {
	ctx := context.Background()

	assert.NoError(t, newRig().d.PreChecks(ctx))

	r := newRig()
	r.mpath.preErr = errBoom
	assert.ErrorIs(t, r.d.PreChecks(ctx), errBoom)
}

func TestNew_AppliesOptions(t *testing.T) {
	r := newRig()

	d := New(r.fcp, r.block, r.scsi, r.mpath, r.luks, r.fs, WithDriverContext(config.ContextCSI))

	assert.Equal(t, config.ContextCSI, d.driverContext)
	assert.Same(t, r.fcp, d.fcp)
	assert.Len(t, d.limiters, 7)
}

func TestUnsupportedOperations(t *testing.T) {
	ctx := context.Background()
	d := newRig().d

	state, err := d.Graft(ctx, &models.VolumeAttachState{}, &models.GraftAttachmentRequest{})
	assert.Nil(t, state)
	assert.True(t, tridenterrors.IsUnsupportedError(err))

	assert.True(t, tridenterrors.IsUnsupportedError(d.Prune(ctx, &models.VolumeAttachState{}, &models.PruneAttachmentRequest{})))
	assert.True(t, tridenterrors.IsUnsupportedError(d.Start(ctx, nil)))
	assert.NotPanics(t, func() {
		d.Stop()
		d.Store(ctx, testVolumeID, &models.VolumeTrackingInfo{})
	})
}

func TestAcquireLimiter(t *testing.T) {
	ctx := context.Background()

	t.Run("an unknown key is unlimited", func(t *testing.T) {
		release, err := newRig().d.acquireLimiter(ctx, "unknown")

		require.NoError(t, err)
		assert.NotPanics(t, release)
	})

	t.Run("a full limiter blocks until a slot is released", func(t *testing.T) {
		d := newRig().d
		var releases []func()
		for range attachOps {
			release, err := d.acquireLimiter(ctx, attachKey)
			require.NoError(t, err)
			releases = append(releases, release)
		}

		timeout, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
		defer cancel()
		_, err := d.acquireLimiter(timeout, attachKey)
		assert.Error(t, err)

		releases[0]()
		release, err := d.acquireLimiter(ctx, attachKey)
		require.NoError(t, err)
		release()
		for _, r := range releases[1:] {
			r()
		}
	})
}

func TestOperationsFailWhenTheLimiterTimesOut(t *testing.T) {
	saturate := func(d *Driver, key string, n int) {
		for range n {
			_, err := d.acquireLimiter(context.Background(), key)
			require.NoError(t, err)
		}
	}
	expired := func() context.Context {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		return ctx
	}

	t.Run("attach", func(t *testing.T) {
		d := newRig().d
		saturate(d, attachKey, attachOps)
		_, err := d.Attach(expired(), testVolumeID, fcpAttachSpec())
		assert.Error(t, err)
	})
	t.Run("detach", func(t *testing.T) {
		d := newRig().d
		saturate(d, detachKey, detachOps)
		assert.Error(t, d.Detach(expired(), testVolumeID, luksStackState(), detachSpec()))
	})
	t.Run("mount", func(t *testing.T) {
		d := newRig().d
		saturate(d, mountKey, mountOps)
		assert.Error(t, d.Mount(expired(), testVolumeID, luksStackState(), mountSpec()))
	})
	t.Run("unmount", func(t *testing.T) {
		d := newRig().d
		saturate(d, unmountKey, unmountOps)
		assert.Error(t, d.Unmount(expired(), testVolumeID, &models.VolumeUnmountSpec{MountPoint: "/pod"}))
	})
	t.Run("expand", func(t *testing.T) {
		d := newRig().d
		saturate(d, expandKey, expandOps)
		assert.Error(t, d.Expand(expired(), testVolumeID, luksStackState(), expandSpec()))
	})
}
