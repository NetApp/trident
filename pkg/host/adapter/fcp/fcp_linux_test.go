// Copyright 2026 NetApp, Inc. All Rights Reserved.

package fcp

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/spf13/afero"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	nodeA = "0x500a09800000abcd"
	nodeB = "0x500a09800000beef"
)

func newTestAdapter(t *testing.T, opts ...Option) (Adapter, afero.Fs) {
	t.Helper()
	fs := afero.NewMemMapFs()
	return New(fs, opts...), fs
}

func writeFile(t *testing.T, fs afero.Fs, path, content string) {
	t.Helper()
	require.NoError(t, fs.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, afero.WriteFile(fs, path, []byte(content), 0o644))
}

// mkRemotePort creates /sys/class/fc_remote_ports/<name>/ with the given attributes.
func mkRemotePort(t *testing.T, fs afero.Fs, root, name string, attrs map[string]string) {
	t.Helper()
	dir := filepath.Join(root, "/sys/class/fc_remote_ports", name)
	require.NoError(t, fs.MkdirAll(dir, 0o755))
	for k, v := range attrs {
		writeFile(t, fs, filepath.Join(dir, k), v)
	}
}

func online(node string) map[string]string {
	return map[string]string{"node_name": node + "\n", "port_state": "Online\n"}
}

func onlineWithTarget(node string, target int) map[string]string {
	attrs := online(node)
	attrs[sysfsScsiTargetIDFile] = strconv.Itoa(target) + "\n"
	return attrs
}

func byName(ports []*RemotePort) map[string]*RemotePort {
	m := make(map[string]*RemotePort, len(ports))
	for _, p := range ports {
		m[p.Name()] = p
	}
	return m
}

func TestRemotePorts(t *testing.T) {
	a, fs := newTestAdapter(t)
	// Two HBA ports (hosts 11 and 12), each seeing both target ports of one array.
	mkRemotePort(t, fs, "", "rport-11:0-0", online(nodeA))
	mkRemotePort(t, fs, "", "rport-11:0-1", online(nodeA))
	mkRemotePort(t, fs, "", "rport-12:0-0", online(nodeA))
	mkRemotePort(t, fs, "", "rport-12:0-1", map[string]string{"node_name": nodeA, "port_state": "Linkdown\n"})

	ports, err := a.RemotePorts(context.Background())
	require.NoError(t, err)
	require.Len(t, ports, 4)

	got := byName(ports)
	assert.Equal(t, 11, got["rport-11:0-0"].Host())
	assert.Equal(t, 12, got["rport-12:0-1"].Host())
	assert.Equal(t, nodeA, got["rport-11:0-1"].WWNN(), "trailing newline is trimmed")
	assert.True(t, got["rport-11:0-1"].State().IsOnline())
	assert.Equal(t, PortState("Linkdown"), got["rport-12:0-1"].State())
	assert.False(t, got["rport-12:0-1"].State().IsOnline())
}

func TestRemotePorts_None(t *testing.T) {
	a, fs := newTestAdapter(t)
	require.NoError(t, fs.MkdirAll("/sys/class/fc_remote_ports", 0o755))

	ports, err := a.RemotePorts(context.Background())
	require.NoError(t, err)
	assert.Empty(t, ports)
}

func TestRemotePorts_ClassMissing(t *testing.T) {
	a, _ := newTestAdapter(t)

	ports, err := a.RemotePorts(context.Background())
	assert.Error(t, err)
	assert.Nil(t, ports)
}

func TestRemotePorts_IgnoresEntriesThatAreNotRemotePorts(t *testing.T) {
	a, fs := newTestAdapter(t)
	mkRemotePort(t, fs, "", "rport-11:0-0", online(nodeA))
	mkRemotePort(t, fs, "", "host11", online(nodeA))
	mkRemotePort(t, fs, "", "rport-bad", online(nodeA))

	ports, err := a.RemotePorts(context.Background())
	require.NoError(t, err)
	require.Len(t, ports, 1)
	assert.Equal(t, "rport-11:0-0", ports[0].Name())
}

func TestRemotePorts_UnreadableNodeNameIsSkipped(t *testing.T) {
	a, fs := newTestAdapter(t)
	mkRemotePort(t, fs, "", "rport-11:0-0", map[string]string{"port_state": "Online\n"})
	mkRemotePort(t, fs, "", "rport-11:0-1", online(nodeA))

	ports, err := a.RemotePorts(context.Background())
	require.NoError(t, err)
	require.Len(t, ports, 1)
	assert.Equal(t, "rport-11:0-1", ports[0].Name())
}

func TestRemotePorts_UnreadableStateIsReportedEmpty(t *testing.T) {
	a, fs := newTestAdapter(t)
	mkRemotePort(t, fs, "", "rport-11:0-0", map[string]string{"node_name": nodeA})

	ports, err := a.RemotePorts(context.Background())
	require.NoError(t, err)
	require.Len(t, ports, 1)
	assert.Equal(t, PortState(""), ports[0].State())
	assert.False(t, ports[0].State().IsOnline())
}

func TestRemotePortsByWWNN(t *testing.T) {
	a, fs := newTestAdapter(t)
	mkRemotePort(t, fs, "", "rport-11:0-0", online(nodeA))
	mkRemotePort(t, fs, "", "rport-11:0-1", online(nodeB))
	mkRemotePort(t, fs, "", "rport-12:0-0", online(nodeA))

	ports, err := a.RemotePortsByWWNN(context.Background(), nodeA)
	require.NoError(t, err)
	require.Len(t, ports, 2)
	got := byName(ports)
	assert.Contains(t, got, "rport-11:0-0")
	assert.Contains(t, got, "rport-12:0-0")
	assert.NotContains(t, got, "rport-11:0-1", "a different target is not matched")
}

func TestRemotePortsByWWNN_FormatsMatch(t *testing.T) {
	for _, wwnn := range []string{
		"0x500a09800000abcd",
		"500a09800000abcd",
		"500A09800000ABCD",
		"50:0a:09:80:00:00:ab:cd",
	} {
		t.Run(wwnn, func(t *testing.T) {
			a, fs := newTestAdapter(t)
			mkRemotePort(t, fs, "", "rport-11:0-0", online(nodeA))

			ports, err := a.RemotePortsByWWNN(context.Background(), wwnn)
			require.NoError(t, err)
			assert.Len(t, ports, 1)
		})
	}
}

func TestRemotePortsByWWNN_KernelDropsLeadingZeros(t *testing.T) {
	a, fs := newTestAdapter(t)
	// The kernel prints "0x%llx", so a WWNN with a leading zero byte loses it.
	mkRemotePort(t, fs, "", "rport-11:0-0", online("0x123456789abcdef"))

	ports, err := a.RemotePortsByWWNN(context.Background(), "01:23:45:67:89:ab:cd:ef")
	require.NoError(t, err)
	assert.Len(t, ports, 1)
}

func TestRemotePortsByWWNN_NoMatchIsNotAnError(t *testing.T) {
	a, fs := newTestAdapter(t)
	mkRemotePort(t, fs, "", "rport-11:0-0", online(nodeA))

	ports, err := a.RemotePortsByWWNN(context.Background(), nodeB)
	require.NoError(t, err)
	assert.Empty(t, ports)
}

func TestRemotePortsByWWNN_DoesNotFilterByState(t *testing.T) {
	a, fs := newTestAdapter(t)
	mkRemotePort(t, fs, "", "rport-11:0-0", online(nodeA))
	mkRemotePort(t, fs, "", "rport-12:0-0", map[string]string{"node_name": nodeA, "port_state": "Blocked\n"})

	ports, err := a.RemotePortsByWWNN(context.Background(), nodeA)
	require.NoError(t, err)
	assert.Len(t, ports, 2, "state is a fact for the service to judge, not a filter")
}

func TestRemotePortsByWWNN_EmptyWWNNIsAnError(t *testing.T) {
	a, fs := newTestAdapter(t)
	// The kernel prints 0x0 for a port whose node name is unknown; an empty query must not match it.
	mkRemotePort(t, fs, "", "rport-11:0-0", online("0x0"))

	for _, wwnn := range []string{"", "  ", "0x"} {
		ports, err := a.RemotePortsByWWNN(context.Background(), wwnn)
		assert.ErrorIs(t, err, ErrEmptyWWNN, "%q", wwnn)
		assert.Nil(t, ports)
	}
}

func TestRemotePortsByWWNN_ZeroWWNNIsAnError(t *testing.T) {
	a, fs := newTestAdapter(t)
	// 0x0 normalises to "0" — must not match ports with unknown node names.
	mkRemotePort(t, fs, "", "rport-11:0-0", online("0x0"))

	for _, wwnn := range []string{"0x0", "00:00:00:00:00:00:00:00"} {
		ports, err := a.RemotePortsByWWNN(context.Background(), wwnn)
		assert.ErrorIs(t, err, ErrEmptyWWNN, "%q", wwnn)
		assert.Nil(t, ports)
	}
}

func TestRemotePorts_ClassMissingReturnsErrFCClassUnavailable(t *testing.T) {
	a, _ := newTestAdapter(t)
	// No fc_remote_ports directory at all.
	ports, err := a.RemotePorts(context.Background())
	assert.ErrorIs(t, err, ErrFCClassUnavailable)
	assert.Nil(t, ports)
}

func TestRemotePortsByWWNN_ClassMissing(t *testing.T) {
	a, _ := newTestAdapter(t)

	ports, err := a.RemotePortsByWWNN(context.Background(), nodeA)
	assert.Error(t, err)
	assert.Nil(t, ports)
}

func TestRemotePorts_ChrootPrefix(t *testing.T) {
	a, fs := newTestAdapter(t, WithChrootPrefix("/host"))
	mkRemotePort(t, fs, "/host", "rport-11:0-0", online(nodeA))
	// Present only outside the prefix; must not be read.
	mkRemotePort(t, fs, "", "rport-12:0-0", online(nodeA))

	ports, err := a.RemotePorts(context.Background())
	require.NoError(t, err)
	require.Len(t, ports, 1)
	assert.Equal(t, "rport-11:0-0", ports[0].Name())
}

func TestRemotePorts_ScsiTargetID(t *testing.T) {
	a, fs := newTestAdapter(t)
	// Two HBAs see the same target array; kernel assigns target ID 2 to each.
	mkRemotePort(t, fs, "", "rport-11:0-0", onlineWithTarget(nodeA, 2))
	mkRemotePort(t, fs, "", "rport-12:0-0", onlineWithTarget(nodeA, 2))

	ports, err := a.RemotePorts(context.Background())
	require.NoError(t, err)
	require.Len(t, ports, 2)
	got := byName(ports)
	assert.Equal(t, 2, got["rport-11:0-0"].Target())
	assert.Equal(t, 2, got["rport-12:0-0"].Target())
}

func TestRemotePorts_ScsiTargetIDUnassigned(t *testing.T) {
	a, fs := newTestAdapter(t)
	// Kernel writes "-1" when the port is offline or zoning is incomplete.
	attrs := online(nodeA)
	attrs[sysfsScsiTargetIDFile] = "-1\n"
	mkRemotePort(t, fs, "", "rport-11:0-0", attrs)

	ports, err := a.RemotePorts(context.Background())
	require.NoError(t, err)
	require.Len(t, ports, 1)
	assert.Equal(t, -1, ports[0].Target())
}

func TestRemotePorts_ScsiTargetIDMissingDefaultsToUnassigned(t *testing.T) {
	a, fs := newTestAdapter(t)
	// No scsi_target_id file — older kernels or non-SCSI FC targets.
	mkRemotePort(t, fs, "", "rport-11:0-0", online(nodeA))

	ports, err := a.RemotePorts(context.Background())
	require.NoError(t, err)
	require.Len(t, ports, 1)
	assert.Equal(t, -1, ports[0].Target(), "missing scsi_target_id defaults to -1")
}

type failFs struct {
	afero.Fs
	openErr map[string]error
}

func (f *failFs) Open(name string) (afero.File, error) {
	if err, ok := f.openErr[name]; ok {
		return nil, err
	}
	return f.Fs.Open(name)
}

func mkFCHost(t *testing.T, fs afero.Fs, root, name string, attrs map[string]string) {
	t.Helper()
	dir := filepath.Join(root, "/sys/class/fc_host", name)
	require.NoError(t, fs.MkdirAll(dir, 0o755))
	for k, v := range attrs {
		writeFile(t, fs, filepath.Join(dir, k), v)
	}
}

func TestInitiatorPortNames(t *testing.T) {
	a, fs := newTestAdapter(t)
	mkFCHost(t, fs, "", "host11", map[string]string{"port_name": "0x50014380242c2b7d\n"})
	mkFCHost(t, fs, "", "host12", map[string]string{"port_name": "  0x50014380242c2b7f  "})

	got, err := a.InitiatorPortNames(context.Background())
	require.NoError(t, err)
	assert.Equal(t, map[string]string{
		"host11": "0x50014380242c2b7d",
		"host12": "0x50014380242c2b7f",
	}, got)
}

func TestInitiatorPortNames_ClassMissing(t *testing.T) {
	a, _ := newTestAdapter(t)

	got, err := a.InitiatorPortNames(context.Background())
	assert.ErrorIs(t, err, ErrFCClassUnavailable)
	assert.Nil(t, got)
}

func TestInitiatorPortNames_ReadError(t *testing.T) {
	fs := &failFs{Fs: afero.NewMemMapFs(), openErr: map[string]error{
		"/sys/class/fc_host": os.ErrPermission,
	}}
	a := New(fs)

	got, err := a.InitiatorPortNames(context.Background())
	require.Error(t, err)
	assert.Nil(t, got)
	assert.NotErrorIs(t, err, ErrFCClassUnavailable)
	assert.ErrorIs(t, err, os.ErrPermission)
	assert.Contains(t, err.Error(), "read FC host class /sys/class/fc_host")
}

func TestInitiatorPortNames_EmptyClass(t *testing.T) {
	a, fs := newTestAdapter(t)
	require.NoError(t, fs.MkdirAll("/sys/class/fc_host", 0o755))

	got, err := a.InitiatorPortNames(context.Background())
	require.NoError(t, err)
	assert.NotNil(t, got)
	assert.Empty(t, got)
}

func TestInitiatorPortNames_SkipsNonHostEntries(t *testing.T) {
	a, fs := newTestAdapter(t)
	mkFCHost(t, fs, "", "host1", map[string]string{"port_name": "0xaa"})
	mkFCHost(t, fs, "", "other", map[string]string{"port_name": "0xbb"})
	writeFile(t, fs, "/sys/class/fc_host/stray", "x")

	got, err := a.InitiatorPortNames(context.Background())
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"host1": "0xaa"}, got)
}

func TestInitiatorPortNames_SkipsUnreadablePortName(t *testing.T) {
	a, fs := newTestAdapter(t)
	mkFCHost(t, fs, "", "host1", map[string]string{"port_name": "0xaa"})
	mkFCHost(t, fs, "", "host2", map[string]string{"node_name": "0xcc"})

	got, err := a.InitiatorPortNames(context.Background())
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"host1": "0xaa"}, got)
}

func TestInitiatorPortNames_ChrootPrefix(t *testing.T) {
	a, fs := newTestAdapter(t, WithChrootPrefix("/host"))
	mkFCHost(t, fs, "/host", "host5", map[string]string{"port_name": "0x55"})
	mkFCHost(t, fs, "", "host6", map[string]string{"port_name": "0x66"})

	got, err := a.InitiatorPortNames(context.Background())
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"host5": "0x55"}, got)
}

func TestRemotePorts_ReadError(t *testing.T) {
	fs := &failFs{Fs: afero.NewMemMapFs(), openErr: map[string]error{
		"/sys/class/fc_remote_ports": os.ErrPermission,
	}}
	a := New(fs)

	ports, err := a.RemotePorts(context.Background())
	require.Error(t, err)
	assert.Nil(t, ports)
	assert.NotErrorIs(t, err, ErrFCClassUnavailable)
	assert.ErrorIs(t, err, os.ErrPermission)
	assert.Contains(t, err.Error(), "read FC remote port class")
}

func TestRemotePortsByWWNN_ReadErrorPropagates(t *testing.T) {
	fs := &failFs{Fs: afero.NewMemMapFs(), openErr: map[string]error{
		"/sys/class/fc_remote_ports": os.ErrPermission,
	}}
	a := New(fs)

	ports, err := a.RemotePortsByWWNN(context.Background(), nodeA)
	require.Error(t, err)
	assert.Nil(t, ports)
}

func TestRemotePorts_ScsiTargetIDUnparsableDefaultsToUnassigned(t *testing.T) {
	a, fs := newTestAdapter(t)
	attrs := online(nodeA)
	attrs[sysfsScsiTargetIDFile] = "garbage\n"
	mkRemotePort(t, fs, "", "rport-11:0-0", attrs)

	ports, err := a.RemotePorts(context.Background())
	require.NoError(t, err)
	require.Len(t, ports, 1)
	assert.Equal(t, -1, ports[0].Target())
}

func TestRemotePorts_UnreadableTargetIDAndStateError(t *testing.T) {
	mem := afero.NewMemMapFs()
	mkRemotePort(t, mem, "", "rport-11:0-0", online(nodeA))
	base := "/sys/class/fc_remote_ports/rport-11:0-0"
	fs := &failFs{Fs: mem, openErr: map[string]error{
		filepath.Join(base, sysfsScsiTargetIDFile): os.ErrPermission,
		filepath.Join(base, sysfsPortStateFile):    os.ErrPermission,
	}}
	a := New(fs)

	ports, err := a.RemotePorts(context.Background())
	require.NoError(t, err)
	require.Len(t, ports, 1)
	assert.Equal(t, -1, ports[0].Target())
	assert.Equal(t, PortState(""), ports[0].State())
	assert.Equal(t, nodeA, ports[0].WWNN())
}

func TestRemotePort_NodeNameError(t *testing.T) {
	mem := afero.NewMemMapFs()
	mkRemotePort(t, mem, "", "rport-11:0-0", online(nodeA))
	fs := &failFs{Fs: mem, openErr: map[string]error{
		"/sys/class/fc_remote_ports/rport-11:0-0/node_name": os.ErrPermission,
	}}
	a := New(fs).(*adapter)

	p, err := a.remotePort(context.Background(), "rport-11:0-0", 11)
	require.Error(t, err)
	assert.Nil(t, p)
	assert.ErrorIs(t, err, os.ErrPermission)
	assert.Contains(t, err.Error(), "read node_name")
}

func TestRemotePort_Success(t *testing.T) {
	a, fs := newTestAdapter(t)
	mkRemotePort(t, fs, "", "rport-11:0-0", onlineWithTarget(nodeA, 4))

	p, err := a.(*adapter).remotePort(context.Background(), "rport-11:0-0", 11)
	require.NoError(t, err)
	assert.Equal(t, "rport-11:0-0", p.Name())
	assert.Equal(t, 11, p.Host())
	assert.Equal(t, 4, p.Target())
	assert.Equal(t, nodeA, p.WWNN())
	assert.True(t, p.State().IsOnline())
}

func TestReadAttr(t *testing.T) {
	mem := afero.NewMemMapFs()
	writeFile(t, mem, "/a/v", " \tvalue\n")
	a := New(mem).(*adapter)

	got, err := a.readAttr("/a/v")
	require.NoError(t, err)
	assert.Equal(t, "value", got)

	got, err = a.readAttr("/a/missing")
	require.Error(t, err)
	assert.Empty(t, got)
	assert.ErrorIs(t, err, os.ErrNotExist)
}

func TestConstructRemotePortPaths(t *testing.T) {
	a := New(afero.NewMemMapFs(), WithChrootPrefix("/host")).(*adapter)

	assert.Equal(t, "/host/sys/class/fc_remote_ports", a.constructRemotePortClassPath())
	assert.Equal(t, "/host/sys/class/fc_remote_ports/rport-1:0-2/node_name",
		a.constructRemotePortPath("rport-1:0-2", sysfsNodeNameFile))
}
