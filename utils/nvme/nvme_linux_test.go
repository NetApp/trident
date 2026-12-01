package nvme

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/spf13/afero"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/netapp/trident/mocks/mock_utils/mock_devices"
	mockexec "github.com/netapp/trident/mocks/mock_utils/mock_exec"
	"github.com/netapp/trident/mocks/mock_utils/mock_filesystem"
	"github.com/netapp/trident/mocks/mock_utils/mock_mount"
	"github.com/netapp/trident/utils/devices"
	tridenterrors "github.com/netapp/trident/utils/errors"
	"github.com/netapp/trident/utils/exec"
	"github.com/netapp/trident/utils/filesystem"
	"github.com/netapp/trident/utils/models"
	"github.com/netapp/trident/utils/mount"
)

var (
	mockNqn        = "nqn.1992-08.com.netapp:sn.2f3c5176e28711ec8545d039ea1dc5ad:subsystem.ubuntu-linux-22-04-02-deskt-8fd4ddef-9f86-4004-aab1-6d6961542088"
	mockNqnAddress = "traddr=10.193.156.237,trsvcid=4420"
)

func TestGetHostNQN(t *testing.T) {
	// Test1: Success - Able to get Host NQN
	expectedNqn := "fakeNQN"
	ctx := context.Background()

	mockCtrl := gomock.NewController(t)
	mockCommand := mockexec.NewMockCommand(mockCtrl)
	mockCommand.EXPECT().Execute(ctx, "cat", "/etc/nvme/hostnqn").Return([]byte("fakeNQN"), nil)

	handler := NewNVMeHandlerDetailed(mockCommand, nil, nil, nil, nil)

	gotNqn, err := handler.GetHostNqn(ctx)

	assert.Equal(t, expectedNqn, gotNqn)
	assert.NoError(t, err)

	// Test2: Error - Unable to get Host NQN
	expectedNqn = ""
	mockCommand.EXPECT().Execute(ctx, "cat", "/etc/nvme/hostnqn").Return([]byte("fakeNQN"),
		errors.New("Error getting host NQN"))

	gotNqn, err = handler.GetHostNqn(ctx)

	assert.Equal(t, expectedNqn, gotNqn)
	assert.Error(t, err)
}

func TestNVMeActiveOnHostLoadedModule(t *testing.T) {
	ctx := context.Background()
	mockCtrl := gomock.NewController(t)
	mockCommand := mockexec.NewMockCommand(mockCtrl)
	mockCommand.EXPECT().ExecuteWithTimeout(ctx, "nvme", NVMeListCmdTimeoutInSeconds*time.Second,
		false, "version").Return([]byte(""), nil)
	mockCommand.EXPECT().ExecuteWithTimeout(ctx, "lsmod", NVMeListCmdTimeoutInSeconds*time.Second,
		false).Return([]byte("nvme_tcp"), nil)

	handler := NewNVMeHandlerDetailed(mockCommand, nil, nil, nil, afero.NewMemMapFs())
	active, err := handler.NVMeActiveOnHost(ctx)

	assert.True(t, active)
	assert.NoError(t, err)
}

func TestNVMeActiveOnHostBuiltinTransport(t *testing.T) {
	ctx := context.Background()
	mockCtrl := gomock.NewController(t)
	mockCommand := mockexec.NewMockCommand(mockCtrl)
	fs := afero.NewMemMapFs()
	assert.NoError(t, fs.MkdirAll(nvmeTCPDir, 0o755))
	mockCommand.EXPECT().ExecuteWithTimeout(ctx, "nvme", NVMeListCmdTimeoutInSeconds*time.Second,
		false, "version").Return([]byte(""), nil)

	handler := NewNVMeHandlerDetailed(mockCommand, nil, nil, nil, fs)
	active, err := handler.NVMeActiveOnHost(ctx)

	assert.True(t, active)
	assert.NoError(t, err)
}

func TestNVMeActiveOnHostCLIMissing(t *testing.T) {
	ctx := context.Background()
	mockCtrl := gomock.NewController(t)
	mockCommand := mockexec.NewMockCommand(mockCtrl)
	mockCommand.EXPECT().ExecuteWithTimeout(ctx, "nvme", NVMeListCmdTimeoutInSeconds*time.Second,
		false, "version").Return([]byte(""), errors.New("NVMe CLI not installed"))

	handler := NewNVMeHandlerDetailed(mockCommand, nil, nil, nil, afero.NewMemMapFs())
	active, err := handler.NVMeActiveOnHost(ctx)

	assert.False(t, active)
	assert.Error(t, err)
}

func TestNVMeActiveOnHostLsmodFails(t *testing.T) {
	ctx := context.Background()
	mockCtrl := gomock.NewController(t)
	mockCommand := mockexec.NewMockCommand(mockCtrl)
	mockCommand.EXPECT().ExecuteWithTimeout(ctx, "nvme", NVMeListCmdTimeoutInSeconds*time.Second,
		false, "version").Return([]byte(""), nil)
	mockCommand.EXPECT().ExecuteWithTimeout(ctx, "lsmod", NVMeListCmdTimeoutInSeconds*time.Second,
		false).Return([]byte(""), errors.New("error getting NVMe driver info"))

	handler := NewNVMeHandlerDetailed(mockCommand, nil, nil, nil, afero.NewMemMapFs())
	active, err := handler.NVMeActiveOnHost(ctx)

	assert.False(t, active)
	assert.Error(t, err)
}

func TestNVMeActiveOnHostTransportAbsent(t *testing.T) {
	ctx := context.Background()
	mockCtrl := gomock.NewController(t)
	mockCommand := mockexec.NewMockCommand(mockCtrl)
	mockCommand.EXPECT().ExecuteWithTimeout(ctx, "nvme", NVMeListCmdTimeoutInSeconds*time.Second,
		false, "version").Return([]byte(""), nil)
	mockCommand.EXPECT().ExecuteWithTimeout(ctx, "lsmod", NVMeListCmdTimeoutInSeconds*time.Second,
		false).Return([]byte(""), nil)

	handler := NewNVMeHandlerDetailed(mockCommand, nil, nil, nil, afero.NewMemMapFs())
	active, err := handler.NVMeActiveOnHost(ctx)

	assert.False(t, active)
	assert.Error(t, err)
}

func TestGetNVMeSubsystemListRHEL(t *testing.T) {
	// Test1: Success - Able to get NVMe subsystem list
	expectedSubystem := []Subsystems{
		{
			[]NVMeSubsystem{
				{
					Name: "fakeName",
					NQN:  "fakeNqn",
				},
			},
		},
	}
	ctx := context.Background()
	mockCtrl := gomock.NewController(t)
	mockCommand := mockexec.NewMockCommand(mockCtrl)
	bytesBuffer := new(bytes.Buffer)
	json.NewEncoder(bytesBuffer).Encode(expectedSubystem)
	mockCommand.EXPECT().ExecuteWithTimeout(ctx, "nvme", NVMeListCmdTimeoutInSeconds*time.Second,
		false, "list-subsys", "-o", "json").Return(bytesBuffer.Bytes(), nil)

	gotValue, err := GetNVMeSubsystemList(ctx, mockCommand)

	assert.Equal(t, expectedSubystem[0], gotValue)
	assert.NoError(t, err)

	// Test2: Error - Unable to get subsystem list
	expectedSubystem = []Subsystems{
		{},
	}
	mockCommand.EXPECT().ExecuteWithTimeout(ctx, "nvme", NVMeListCmdTimeoutInSeconds*time.Second,
		false, "list-subsys", "-o", "json").Return([]byte(""), errors.New("Error getting NVMe subsystems"))

	_, err = GetNVMeSubsystemList(ctx, mockCommand)

	assert.Error(t, err)

	// Test3: Success - No subsystem present
	expectedSubystem = []Subsystems{}

	bytesBuffer = new(bytes.Buffer)
	json.NewEncoder(bytesBuffer).Encode(expectedSubystem)
	mockCommand.EXPECT().ExecuteWithTimeout(ctx, "nvme", NVMeListCmdTimeoutInSeconds*time.Second,
		false, "list-subsys", "-o", "json").Return(bytesBuffer.Bytes(), nil)

	_, err = GetNVMeSubsystemList(ctx, mockCommand)

	assert.NoError(t, err)

	// Test4: Error - Valid json but not mapping to subsystem
	expectedVal := []string{`{"some":"json"}`, `{"foo":"bar"}`}
	bytesBuffer = new(bytes.Buffer)
	json.NewEncoder(bytesBuffer).Encode(expectedVal)
	mockCommand.EXPECT().ExecuteWithTimeout(ctx, "nvme", NVMeListCmdTimeoutInSeconds*time.Second,
		false, "list-subsys", "-o", "json").Return(bytesBuffer.Bytes(), nil)

	_, err = GetNVMeSubsystemList(ctx, mockCommand)

	assert.Error(t, err)
}

func TestGetNVMeSubsystemList(t *testing.T) {
	// Test1: Success - Able to get NVMe subsystem list
	expectedSubystem := Subsystems{
		Subsystems: []NVMeSubsystem{
			{
				Name: "fakeName",
				NQN:  "fakeNQN",
			},
		},
	}
	ctx := context.Background()
	mockCtrl := gomock.NewController(t)
	mockCommand := mockexec.NewMockCommand(mockCtrl)
	bytesBuffer := new(bytes.Buffer)
	json.NewEncoder(bytesBuffer).Encode(expectedSubystem)
	mockCommand.EXPECT().ExecuteWithTimeout(ctx, "nvme", NVMeListCmdTimeoutInSeconds*time.Second,
		false, "list-subsys", "-o", "json").Return(bytesBuffer.Bytes(), nil)

	gotValue, err := GetNVMeSubsystemList(ctx, mockCommand)

	assert.Equal(t, expectedSubystem, gotValue)
	assert.NoError(t, err)

	// Test2: Error - Valid json but not mapping to subsystem
	expectedVal := `{"some":"json"}`
	bytesBuffer = new(bytes.Buffer)
	json.NewEncoder(bytesBuffer).Encode(expectedVal)
	mockCommand.EXPECT().ExecuteWithTimeout(ctx, "nvme", NVMeListCmdTimeoutInSeconds*time.Second,
		false, "list-subsys", "-o", "json").Return(bytesBuffer.Bytes(), nil)

	gotValue, err = GetNVMeSubsystemList(ctx, mockCommand)

	assert.Error(t, err)
}

// expectConnect expects one `nvme connect` of the subsystem to the data LIF, which returns err.
func expectConnect(command *mockexec.MockCommand, nqn, dataLIF string, err error) {
	command.EXPECT().ExecuteWithTimeout(gomock.Any(), "nvme", NVMeConnectTimeoutInSeconds*time.Second, false,
		"connect", "-t", "tcp", "-n", nqn, "-a", dataLIF, "-s", "4420", "-l", "-1").Return([]byte{}, err)
}

func TestConnectSubsystemToHost(t *testing.T) {
	// Test1: Success - Able to connect to subsystem
	ctx := context.Background()
	mockCtrl := gomock.NewController(t)
	mockCommand := mockexec.NewMockCommand(mockCtrl)
	expectConnect(mockCommand, "fakeNqn", "fakeDataLif", nil)
	subsystem := NewNVMeSubsystem("fakeNqn", mockCommand, nil)
	err := subsystem.ConnectSubsystemToHost(ctx, "fakeDataLif")

	assert.NoError(t, err)

	// Test2: Error - Unable to connect to subsystem
	expectConnect(mockCommand, "fakeNqn", "fakeDataLif", errors.New("Error connecting to subsystem"))
	err = subsystem.ConnectSubsystemToHost(ctx, "fakeDataLif")

	assert.Error(t, err)
}

func TestDisconnectSubsystemFromHost(t *testing.T) {
	// Test1: Success - Able to disconnect from subsystem. The command is bounded like every other
	// disconnect.
	ctx := context.Background()
	mockCtrl := gomock.NewController(t)
	mockCommand := mockexec.NewMockCommand(mockCtrl)
	mockCommand.EXPECT().ExecuteWithTimeout(ctx, "nvme", NVMeDisconnectTimeoutInSeconds*time.Second,
		false, "disconnect", "-n", "fakeNqn").Return([]byte(""), nil)

	subsystem := NewNVMeSubsystem("fakeNqn", mockCommand, nil)
	err := subsystem.Disconnect(ctx)

	assert.NoError(t, err)

	// Test2: Error - Unable to disconnect from subsystem
	mockCommand.EXPECT().ExecuteWithTimeout(ctx, "nvme", NVMeDisconnectTimeoutInSeconds*time.Second,
		false, "disconnect", "-n", "fakeNqn").Return([]byte(""), errors.New("Error disconnecting subsytem"))

	err = subsystem.Disconnect(ctx)

	assert.Error(t, err)
}

func TestDisconnectIfNoLivePath(t *testing.T) {
	ctx := context.Background()

	connecting := []Path{{Name: "nvme0", State: PathStateConnecting}, {Name: "nvme1", State: PathStateConnecting}}

	tests := map[string]struct {
		paths []Path
		// host describes what is on the host: namespace devices, the devices that hold them, and the mount table.
		// An empty mountInfo means the mount table cannot be read, and noSubsystemDir that the subsystem
		// directory is gone.
		host          fakeHost
		disconnectErr error
		expectCommand bool
		expectErr     bool
	}{
		"no paths runs no command": {
			paths: nil,
		},
		"a live path runs no command": {
			paths: []Path{
				{Name: "nvme0", State: PathStateLive},
				{Name: "nvme1", State: PathStateConnecting},
			},
		},
		"every path connecting disconnects the subsystem": {
			paths:         connecting,
			host:          fakeHost{mountInfo: unrelatedMounts},
			expectCommand: true,
		},
		"a mix of non-live states disconnects the subsystem": {
			paths: []Path{
				{Name: "nvme0", State: PathStateResetting},
				{Name: "nvme1", State: PathStateDeleting},
				{Name: "nvme2", State: PathStateDead},
			},
			host:          fakeHost{mountInfo: unrelatedMounts},
			expectCommand: true,
		},
		"an unmounted namespace device with no holders is disconnected": {
			paths:         connecting,
			host:          fakeHost{namespaces: []string{"nvme0n1"}, mountInfo: unrelatedMounts},
			expectCommand: true,
		},
		"a failed disconnect is returned": {
			paths:         []Path{{Name: "nvme0", State: PathStateConnecting}},
			host:          fakeHost{mountInfo: unrelatedMounts},
			disconnectErr: errors.New("nvme disconnect failed"),
			expectCommand: true,
			expectErr:     true,
		},
		"a mounted namespace device is left connected": {
			paths: connecting,
			host:  fakeHost{namespaces: []string{"nvme0n1"}, mountInfo: unrelatedMounts + mountedDevice},
		},
		"a bind-mounted device node is left connected": {
			paths: connecting,
			host:  fakeHost{namespaces: []string{"nvme0n1"}, mountInfo: unrelatedMounts + bindMountedDeviceNode},
		},
		"a namespace device held by another device is left connected": {
			paths: connecting,
			host: fakeHost{
				namespaces: []string{"nvme0n1"}, holders: map[string]string{"nvme0n1": "dm-0"},
				mountInfo: unrelatedMounts,
			},
		},
		"a mount table that cannot be read leaves it connected": {
			paths: connecting,
			host:  fakeHost{namespaces: []string{"nvme0n1"}},
		},
		"a subsystem directory that cannot be read leaves it connected": {
			paths: connecting,
			host:  fakeHost{noSubsystemDir: true, mountInfo: unrelatedMounts},
		},
		"a mounted partition is left connected": {
			paths: connecting,
			host: fakeHost{
				namespaces: []string{"nvme0n1"},
				partitions: map[string][]string{"nvme0n1": {"nvme0n1p1"}},
				mountInfo:  unrelatedMounts + mountedPartition,
			},
		},
		"an unmounted namespace with an unmounted partition is disconnected": {
			paths: connecting,
			host: fakeHost{
				namespaces: []string{"nvme0n1"},
				partitions: map[string][]string{"nvme0n1": {"nvme0n1p1"}},
				mountInfo:  unrelatedMounts,
			},
			expectCommand: true,
		},
		"a partition held by another device is left connected": {
			paths: connecting,
			host: fakeHost{
				namespaces: []string{"nvme0n1"},
				partitions: map[string][]string{"nvme0n1": {"nvme0n1p1"}},
				holders:    map[string]string{"nvme0n1p1": "dm-0"},
				mountInfo:  unrelatedMounts,
			},
		},
		"a namespace mounted through an alias is left connected": {
			paths: connecting,
			host: fakeHost{
				namespaces: []string{"nvme0n1"},
				mountInfo:  unrelatedMounts + aliasedMountedDevice,
			},
		},
		"a namespace device removed after the subsystem was listed is not in use": {
			paths: connecting,
			host: fakeHost{
				namespaces: []string{"nvme0n1"}, goneNamespaces: map[string]bool{"nvme0n1": true},
				mountInfo: unrelatedMounts,
			},
			expectCommand: true,
		},
		"a removed namespace does not hide a mounted one": {
			paths: connecting,
			host: fakeHost{
				// The removed namespace comes after the mounted one, so dropping it must keep what was found before.
				namespaces: []string{"nvme0n1", "nvme0n2"}, goneNamespaces: map[string]bool{"nvme0n2": true},
				mountInfo: unrelatedMounts + mountedDevice,
			},
		},
		"an undetermined device number leaves it connected": {
			paths: connecting,
			host: fakeHost{
				namespaces:    []string{"nvme0n1"},
				missingDevNum: map[string]bool{"nvme0n1": true},
				mountInfo:     unrelatedMounts,
			},
		},
	}

	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			mockCtrl := gomock.NewController(t)
			mockCommand := mockexec.NewMockCommand(mockCtrl)
			if params.expectCommand {
				mockCommand.EXPECT().ExecuteWithTimeout(ctx, "nvme", NVMeDisconnectTimeoutInSeconds*time.Second,
					false, "disconnect", "-n", "fakeNqn").Return([]byte(""), params.disconnectErr)
			}
			subsystem := NewNVMeSubsystemDetailed("fakeNqn", fakeSubsystemDir, params.paths, mockCommand,
				params.host.build(t))

			err := subsystem.DisconnectIfNoLivePath(ctx)

			if params.expectErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

// Mount table lines, in /proc/self/mountinfo format.
const (
	unrelatedMounts = "22 21 0:21 / /sys rw,nosuid shared:7 - sysfs sysfs rw\n" +
		"23 21 259:5 / /boot rw,relatime shared:9 - ext4 /dev/nvme0n10 rw\n"
	mountedDevice = "36 25 259:1 / /var/lib/kubelet/plugins/kubernetes.io/csi/csi.trident.netapp.io/abc/globalmount " +
		"rw,relatime shared:12 - ext4 /dev/nvme0n1 rw\n"
	bindMountedDeviceNode = "40 25 0:6 /nvme0n1 /var/lib/kubelet/plugins/kubernetes.io/csi/volumeDevices/publish/pvc-x " +
		"rw,nosuid shared:2 - devtmpfs devtmpfs rw,size=4096k\n"
	// mountedPartition mounts the device with major:minor 259:2, which fakeHost.build assigns to the
	// first partition of the first namespace device.
	mountedPartition = "37 25 259:2 / /var/lib/kubelet/plugins/kubernetes.io/csi/csi.trident.netapp.io/def/globalmount " +
		"rw,relatime shared:13 - ext4 /dev/nvme0n1p1 rw\n"
	// aliasedMountedDevice mounts the device with major:minor 259:1, the same number mountedDevice uses,
	// but through a source path that is not the device's canonical name.
	aliasedMountedDevice = "38 25 259:1 / /var/lib/kubelet/plugins/kubernetes.io/csi/csi.trident.netapp.io/ghi/globalmount " +
		"rw,relatime shared:14 - ext4 /dev/disk/by-id/nvme-eui.0000000000000001 rw\n"
)

// fakeHost describes the parts of a host that decide whether a subsystem's namespace devices are in use.
type fakeHost struct {
	namespaces []string
	partitions map[string][]string // namespace device -> its partition devices, e.g. "nvme0n1": {"nvme0n1p1"}
	holders    map[string]string   // namespace or partition device -> a device holding it
	// devNums overrides the sysfs "dev" file content assigned to a namespace or partition device.
	// Without an override, namespaces and partitions are each assigned "259:N" in the order they appear.
	devNums map[string]string
	// missingDevNum marks a namespace or partition device whose sysfs "dev" file cannot be read.
	missingDevNum map[string]bool
	// goneNamespaces marks a namespace that is listed under the subsystem but has no /sys/block directory.
	goneNamespaces map[string]bool
	mountInfo      string // empty means the mount table does not exist
	noSubsystemDir bool
}

func (h fakeHost) build(t *testing.T) afero.Fs {
	fs := afero.NewMemMapFs()
	if !h.noSubsystemDir {
		require.NoError(t, fs.MkdirAll(fakeSubsystemDir, 0o755))
	}
	for _, namespace := range h.namespaces {
		require.NoError(t, fs.MkdirAll(fakeSubsystemDir+"/"+namespace, 0o755))
	}

	devNum := 0
	writeDevFile := func(device, dir string) {
		devNum++
		if h.missingDevNum[device] {
			// The device's sysfs directory exists; only its "dev" file cannot be read.
			require.NoError(t, fs.MkdirAll(dir, 0o755))
			return
		}
		value := fmt.Sprintf("259:%d", devNum)
		if override, ok := h.devNums[device]; ok {
			value = override
		}
		require.NoError(t, afero.WriteFile(fs, dir+"/dev", []byte(value+"\n"), 0o600))
	}
	for _, namespace := range h.namespaces {
		if h.goneNamespaces[namespace] {
			continue
		}
		writeDevFile(namespace, sysBlockPath+"/"+namespace)
		for _, partition := range h.partitions[namespace] {
			require.NoError(t, fs.MkdirAll(sysBlockPath+"/"+namespace+"/"+partition, 0o755))
			writeDevFile(partition, sysBlockPath+"/"+namespace+"/"+partition)
		}
	}
	for device, holder := range h.holders {
		require.NoError(t, afero.WriteFile(fs, blockDeviceSysfsDir(device)+"/holders/"+holder, nil, 0o600))
	}
	if h.mountInfo != "" {
		require.NoError(t, afero.WriteFile(fs, procMountInfoPath, []byte(h.mountInfo), 0o600))
	}

	return fs
}

func TestParseMountInfo(t *testing.T) {
	const otherDeviceNodeBindMount = "40 25 0:6 /nvme1n2 /mnt rw shared:3 - devtmpfs devtmpfs rw\n"
	notDevices := "22 21 0:21 / /sys rw shared:7 - sysfs sysfs rw\n"

	tests := map[string]struct {
		mountInfo          string
		expectedDevNums    map[string]bool
		expectedBoundNodes map[string]bool
		expectErr          bool
	}{
		"empty mount table": {
			mountInfo: "", expectedDevNums: map[string]bool{}, expectedBoundNodes: map[string]bool{},
		},
		"a device is mounted": {
			mountInfo: mountedDevice, expectedDevNums: map[string]bool{"259:1": true}, expectedBoundNodes: map[string]bool{},
		},
		"a device node is bind mounted": {
			mountInfo: bindMountedDeviceNode, expectedDevNums: map[string]bool{},
			expectedBoundNodes: map[string]bool{"nvme0n1": true},
		},
		"an aliased device mount is identified by its device number": {
			mountInfo: aliasedMountedDevice, expectedDevNums: map[string]bool{"259:1": true},
			expectedBoundNodes: map[string]bool{},
		},
		"only other devices are mounted": {
			mountInfo: unrelatedMounts, expectedDevNums: map[string]bool{"0:21": true, "259:5": true},
			expectedBoundNodes: map[string]bool{},
		},
		"a malformed line fails the whole parse": {
			mountInfo: "garbage line\n", expectErr: true,
		},
		"a truncated line fails the whole parse": {
			mountInfo: "1 2 3 - ext4\n", expectErr: true,
		},
		"a mount that is not a device": {
			mountInfo: notDevices, expectedDevNums: map[string]bool{"0:21": true}, expectedBoundNodes: map[string]bool{},
		},
		"devtmpfs mounted at /dev": {
			mountInfo:       "5 1 0:6 / /dev rw shared:4 - devtmpfs devtmpfs rw\n",
			expectedDevNums: map[string]bool{}, expectedBoundNodes: map[string]bool{},
		},
		"every mount in the table counts": {
			mountInfo:          mountedDevice + otherDeviceNodeBindMount,
			expectedDevNums:    map[string]bool{"259:1": true},
			expectedBoundNodes: map[string]bool{"nvme1n2": true},
		},
	}

	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			devNums, boundNodes, err := parseMountInfo([]byte(params.mountInfo))
			if params.expectErr {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, params.expectedDevNums, devNums)
			assert.Equal(t, params.expectedBoundNodes, boundNodes)
		})
	}
}

func TestDisconnectPathFromHost(t *testing.T) {
	ctx := context.Background()

	// `nvme disconnect` takes the controller device name, which is the last element of the path's
	// sysfs directory, and not the whole directory.
	mockCtrl := gomock.NewController(t)
	mockCommand := mockexec.NewMockCommand(mockCtrl)
	mockCommand.EXPECT().ExecuteWithTimeout(ctx, "nvme", NVMeDisconnectTimeoutInSeconds*time.Second,
		false, "disconnect", "-d", "nvme3").Return([]byte(""), nil)

	subsystem := NewNVMeSubsystemDetailed("fakeNqn", "fakeSubsysDevice", nil, mockCommand, nil)
	err := subsystem.DisconnectPathFromHost(ctx, Path{Name: "/sys/class/nvme-subsystem/nvme-subsys0/nvme3"})

	assert.NoError(t, err)

	// A failure to disconnect is reported so that the caller can leave the path alone and retry.
	mockCommand.EXPECT().ExecuteWithTimeout(ctx, "nvme", NVMeDisconnectTimeoutInSeconds*time.Second,
		false, "disconnect", "-d", "nvme3").Return([]byte(""), errors.New("error disconnecting path"))

	err = subsystem.DisconnectPathFromHost(ctx, Path{Name: "/sys/class/nvme-subsystem/nvme-subsys0/nvme3"})

	assert.Error(t, err)

	// A path with no name at all would disconnect nothing, or worse be interpreted by the CLI as
	// something else, so it is rejected before running anything.
	err = subsystem.DisconnectPathFromHost(ctx, Path{})

	assert.Error(t, err)
}

func TestPrunePaths_KeepsPathOfALIFThatIsStillDesired(t *testing.T) {
	// A data LIF that is briefly unreachable, flapping, or down for maintenance is still part of
	// the desired set, so its path must be left alone for the kernel to recover in place.
	ctrl := gomock.NewController(t)
	subsystem, _ := newFakeSubsystem(t, ctrl,
		fakePath{controller: "nvme0", state: PathStateLive, ip: "1.1.1.1"},
		fakePath{controller: "nvme1", state: PathStateConnecting, ip: "2.2.2.2"})

	subsystem.PrunePaths(context.Background(), []string{"1.1.1.1", "2.2.2.2"})

	assert.Equal(t, []string{"1.1.1.1", "2.2.2.2"}, pathIPs(subsystem.Paths), "A desired path was removed.")
}

func TestPrunePaths_RemovesAnUndesiredPathEvenWhenLive(t *testing.T) {
	// The controller is the authority on whether a data LIF still exists. Liveness does not keep
	// an undesired path when another path can still carry I/O.
	ctrl := gomock.NewController(t)
	subsystem, command := newFakeSubsystem(t, ctrl,
		fakePath{controller: "nvme0", state: PathStateLive, ip: "1.1.1.1"},
		fakePath{controller: "nvme1", state: PathStateLive, ip: "2.2.2.2"})
	expectPathDisconnect(subsystem, command, "nvme1")

	subsystem.PrunePaths(context.Background(), []string{"1.1.1.1"})

	assert.Equal(t, []string{"1.1.1.1"}, pathIPs(subsystem.Paths),
		"The path of a data LIF that is no longer desired should have been removed.")
}

func TestPrunePaths_KeepsTheOnlyLivePathUntilADesiredPathIsLive(t *testing.T) {
	// The desired replacement is not yet able to carry I/O. Removing the live path now would stop
	// a subsystem that is degraded but still serving; a later prune removes it once the desired
	// path is live.
	ctrl := gomock.NewController(t)
	subsystem, _ := newFakeSubsystem(t, ctrl,
		fakePath{controller: "nvme0", state: PathStateLive, ip: "1.1.1.1"},
		fakePath{controller: "nvme1", state: PathStateConnecting, ip: "2.2.2.2"})

	subsystem.PrunePaths(context.Background(), []string{"2.2.2.2"})

	assert.Equal(t, []string{"1.1.1.1", "2.2.2.2"}, pathIPs(subsystem.Paths),
		"The only live path was removed while no desired path was live.")
}

func TestPrunePaths_IsANoOpWhenNoLIFHasChanged(t *testing.T) {
	// The steady state: every path matches a desired data LIF, including one that is down but
	// still served by the array. Nothing is executed and nothing is removed.
	ctrl := gomock.NewController(t)
	subsystem, _ := newFakeSubsystem(t, ctrl,
		fakePath{controller: "nvme0", state: PathStateLive, ip: "1.1.1.1"},
		fakePath{controller: "nvme1", state: PathStateConnecting, ip: "2.2.2.2"})

	subsystem.PrunePaths(context.Background(), []string{"1.1.1.1", "2.2.2.2"})

	assert.Equal(t, []string{"1.1.1.1", "2.2.2.2"}, pathIPs(subsystem.Paths), "Paths changed.")
}

func TestPrunePaths_NeverRemovesTheLastPath(t *testing.T) {
	// Emptying a subsystem renames the NVMe devices under volumes that are already mounted.
	// However many of a subsystem's data LIFs have gone away, one path always survives.
	ctrl := gomock.NewController(t)
	subsystem, command := newFakeSubsystem(t, ctrl,
		fakePath{controller: "nvme0", state: PathStateConnecting, ip: "1.1.1.1"},
		fakePath{controller: "nvme1", state: PathStateConnecting, ip: "2.2.2.2"})
	expectPathDisconnect(subsystem, command, "nvme0")

	subsystem.PrunePaths(context.Background(), nil)

	assert.Equal(t, []string{"2.2.2.2"}, pathIPs(subsystem.Paths),
		"The subsystem should have been left with exactly one path.")
}

func TestPrunePaths_KeepsPathWhenTheDisconnectFails(t *testing.T) {
	// Nothing is assumed about host state that the disconnect did not actually change; the path
	// stays and the next data LIF change tries again.
	ctrl := gomock.NewController(t)
	subsystem, command := newFakeSubsystem(t, ctrl,
		fakePath{controller: "nvme0", state: PathStateLive, ip: "1.1.1.1"},
		fakePath{controller: "nvme1", state: PathStateConnecting, ip: "2.2.2.2"})
	command.EXPECT().ExecuteWithTimeout(gomock.Any(), "nvme", gomock.Any(), false, "disconnect", "-d", "nvme1").
		Return([]byte(""), errors.New("nvme disconnect failed"))

	subsystem.PrunePaths(context.Background(), []string{"1.1.1.1"})

	assert.Equal(t, []string{"1.1.1.1", "2.2.2.2"}, pathIPs(subsystem.Paths),
		"The path was dropped from the subsystem even though the disconnect failed.")
}

// fakePath describes one path of a subsystem as the kernel would present it under sysfs.
type fakePath struct {
	controller, state, ip string
}

const fakeSubsystemDir = NVME_PATH + "/nvme-subsys0"

// newFakeSubsystem builds a subsystem backed by a fake sysfs, so that a path the code under test
// disconnects really does disappear from the subsystem's own view of itself when it re-reads.
func newFakeSubsystem(t *testing.T, ctrl *gomock.Controller, paths ...fakePath) (*NVMeSubsystem, *mockexec.MockCommand) {
	fs := afero.NewMemMapFs()
	for _, path := range paths {
		writeControllerFiles(t, fs, fakeSubsystemDir, path.controller, map[string]string{
			"state": path.state, "address": fmt.Sprintf("traddr=%s,trsvcid=4420", path.ip), "transport": "tcp",
		})
	}

	command := mockexec.NewMockCommand(ctrl)
	subsystem := NewNVMeSubsystemDetailed("nqn-reap", fakeSubsystemDir, nil, command, fs)
	require.NoError(t, subsystem.updatePaths(context.Background()))

	return subsystem, command
}

// expectPathDisconnect expects one disconnect of the given controller, and makes it take effect in
// the fake sysfs the way a real one would.
func expectPathDisconnect(subsystem *NVMeSubsystem, command *mockexec.MockCommand, controller string) {
	command.EXPECT().ExecuteWithTimeout(gomock.Any(), "nvme", gomock.Any(), false, "disconnect", "-d", controller).
		DoAndReturn(func(_ context.Context, _ string, _ time.Duration, _ bool, _ ...string) ([]byte, error) {
			return []byte(""), subsystem.osFs.RemoveAll(fmt.Sprintf("%s/%s", fakeSubsystemDir, controller))
		})
}

func pathIPs(paths []Path) []string {
	ips := make([]string, 0, len(paths))
	for _, path := range paths {
		ips = append(ips, extractIPFromNVMeAddress(path.Address))
	}

	return ips
}

func TestGetNamespaceCountForSubsDevice(t *testing.T) {
	// Test1: Success - Able to get namespace count
	ctx := context.Background()
	expectedCount := 2
	mockCtrl := gomock.NewController(t)
	mockCommand := mockexec.NewMockCommand(mockCtrl)
	mockCommand.EXPECT().ExecuteWithTimeout(ctx, "nvme", NVMeListCmdTimeoutInSeconds*time.Second,
		false, "list-ns", gomock.Any()).Return([]byte("[], []"), nil)

	subsys := NewNVMeSubsystemDetailed("fakeNqn", "fakeSubsysDevice", nil, mockCommand, nil)
	gotCount, err := subsys.GetNamespaceCountForSubsDevice(ctx)

	assert.Equal(t, expectedCount, gotCount)
	assert.NoError(t, err)

	// Test2: Error - Unable to get namespace count
	expectedCount = 0
	mockCommand.EXPECT().ExecuteWithTimeout(ctx, "nvme", NVMeListCmdTimeoutInSeconds*time.Second,
		false, "list-ns", gomock.Any()).Return([]byte(""), errors.New("Error getting namespace count"))

	gotCount, err = subsys.GetNamespaceCountForSubsDevice(ctx)

	assert.Equal(t, expectedCount, gotCount)
	assert.Error(t, err)
}

func getMockNvmeDevices() NVMeDevices {
	return NVMeDevices{
		Devices: []NVMeDevice{
			{
				Device: "fakeDevice",
				UUID:   "fakeUUID",
			},
		},
	}
}

func TestFlushNVMeDevice(t *testing.T) {
	tests := map[string]struct {
		ignoreErrors   bool
		force          bool
		getMockCommand func(ctrl *gomock.Controller) exec.Command
		expectErr      bool
	}{
		"Flush success": {
			ignoreErrors: false,
			force:        false,
			getMockCommand: func(ctrl *gomock.Controller) exec.Command {
				mockCmd := mockexec.NewMockCommand(ctrl)
				mockCmd.EXPECT().Execute(gomock.Any(), "nvme", "flush", gomock.Any()).Return([]byte(""), nil)
				return mockCmd
			},
			expectErr: false,
		},
		"Flush error": {
			ignoreErrors: false,
			force:        false,
			getMockCommand: func(ctrl *gomock.Controller) exec.Command {
				mockCmd := mockexec.NewMockCommand(ctrl)
				mockCmd.EXPECT().Execute(context.Background(), "nvme", "flush", gomock.Any()).Return([]byte(""),
					errors.New("Error flushing NVMe device"))
				return mockCmd
			},
			expectErr: true,
		},
		"Force": {
			ignoreErrors: false,
			force:        true,
			getMockCommand: func(ctrl *gomock.Controller) exec.Command {
				return mockexec.NewMockCommand(ctrl)
			},
			expectErr: false,
		},
		"Ignore errors": {
			ignoreErrors: true,
			force:        false,
			getMockCommand: func(ctrl *gomock.Controller) exec.Command {
				mockCmd := mockexec.NewMockCommand(ctrl)
				mockCmd.EXPECT().Execute(context.Background(), "nvme", "flush", gomock.Any()).Return([]byte(""),
					errors.New("Error flushing NVMe device"))
				return mockCmd
			},
			expectErr: false,
		},
	}

	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			device := NVMeDevice{
				Device:  "fakeDevice",
				command: params.getMockCommand(ctrl),
			}
			err := device.FlushDevice(context.Background(), params.ignoreErrors, params.force)
			if params.expectErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func createMockNvmeSubsystem(fs afero.Fs) error {
	subsysPath := NVME_PATH + "/nvme-subsys0"
	nvmePath := subsysPath + "/nvme1"
	fs.MkdirAll(nvmePath, 0o755)
	nvmePath2 := subsysPath + "/nvme0n1"
	fs.MkdirAll(nvmePath2, 0o755)

	nqnFilePath := subsysPath + SUBSYSNQN
	fileContent := []byte(mockNqn)
	err := afero.WriteFile(fs, nqnFilePath, fileContent, 0o644)
	if err != nil {
		return err
	}

	filePath := nvmePath + "/state"
	fileContent = []byte("live")
	err = afero.WriteFile(fs, filePath, fileContent, 0o644)
	if err != nil {
		return err
	}

	filePath = nvmePath + "/transport"
	fileContent = []byte("tcp")
	err = afero.WriteFile(fs, filePath, fileContent, 0o644)
	if err != nil {
		return err
	}

	filePath = nvmePath + "/address"
	fileContent = []byte(mockNqnAddress)
	err = afero.WriteFile(fs, filePath, fileContent, 0o644)
	if err != nil {
		return err
	}

	filePath = nvmePath2 + "/uuid"
	fileContent = []byte("1234")
	err = afero.WriteFile(fs, filePath, fileContent, 0o644)
	if err != nil {
		return err
	}

	return nil
}

func TestNewNVMeSubsystem(t *testing.T) {
	tests := map[string]struct {
		subsNqn  string
		getFs    func(ctrl *gomock.Controller) (afero.Fs, error)
		expected NVMeSubsystem
	}{
		"Subsystem found": {
			subsNqn: mockNqn,
			expected: NVMeSubsystem{
				NQN:  mockNqn,
				Name: "/sys/class/nvme-subsystem/nvme-subsys0",
				Paths: []Path{
					{
						Name:      "/sys/class/nvme-subsystem/nvme-subsys0/nvme1",
						Address:   mockNqnAddress,
						State:     "live",
						Transport: "tcp",
					},
				},
			},
			getFs: func(ctrl *gomock.Controller) (afero.Fs, error) {
				fs := afero.NewMemMapFs()
				err := createMockNvmeSubsystem(fs)
				if err != nil {
					return nil, err
				}
				return fs, err
			},
		},
		"Subsystem not found": {
			subsNqn: "notFound",
			expected: NVMeSubsystem{
				NQN:   "notFound",
				Name:  "",
				Paths: []Path{},
			},
			getFs: func(ctrl *gomock.Controller) (afero.Fs, error) {
				return afero.NewMemMapFs(), nil
			},
		},
	}

	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			fs, err := params.getFs(ctrl)
			assert.NoError(t, err)
			handler := NewNVMeHandlerDetailed(nil, nil, nil, nil, fs)
			subSystem := handler.NewNVMeSubsystem(context.Background(), params.subsNqn)
			s, ok := subSystem.(*NVMeSubsystem)
			assert.Equal(t, true, ok)
			assert.Equal(t, params.expected.Name, s.Name)
			assert.Equal(t, params.expected.Paths, s.Paths)
			assert.Equal(t, params.expected.NQN, s.NQN)
		})
	}
}

func TestAttachNVMeVolumeRetry(t *testing.T) {
	tests := map[string]struct {
		name           string
		mountpoint     string
		publishInfo    *models.VolumePublishInfo
		secrets        map[string]string
		timeout        time.Duration
		getFs          func() (afero.Fs, error)
		getMockCommand func(ctrl *gomock.Controller) exec.Command
		expectErr      bool
	}{
		"Attach success on retry": {
			name:       "/sys/class/nvme-subsystem/subsystem0/nvme123n456",
			mountpoint: "/mock/mountpoint",
			publishInfo: &models.VolumePublishInfo{
				FilesystemType: filesystem.Ext4,
				VolumeAccessInfo: models.VolumeAccessInfo{
					NVMeAccessInfo: models.NVMeAccessInfo{
						NVMeSubsystemNQN:  mockNqn,
						NVMeSubsystemUUID: "1234",
						NVMeNamespaceUUID: "1234",
					},
				},
			},
			secrets: map[string]string{},
			timeout: 5 * time.Second,
			getFs: func() (afero.Fs, error) {
				fs := afero.NewMemMapFs()
				err := createMockNvmeSubsystem(fs)
				if err != nil {
					return nil, err
				}
				return fs, nil
			},
			expectErr: false,
		},
		"Attach connects a missing desired path despite a stale path": {
			name:       "/sys/class/nvme-subsystem/subsystem0/nvme123n456",
			mountpoint: "/mock/mountpoint",
			publishInfo: &models.VolumePublishInfo{
				FilesystemType: filesystem.Ext4,
				VolumeAccessInfo: models.VolumeAccessInfo{
					NVMeAccessInfo: models.NVMeAccessInfo{
						NVMeSubsystemNQN:  mockNqn,
						NVMeSubsystemUUID: "1234",
						NVMeNamespaceUUID: "1234",
						NVMeTargetIPs:     []string{"10.193.156.237", "10.193.156.239"},
					},
				},
			},
			secrets: map[string]string{},
			timeout: 5 * time.Second,
			getMockCommand: func(ctrl *gomock.Controller) exec.Command {
				mockCommand := mockexec.NewMockCommand(ctrl)
				expectConnect(mockCommand, mockNqn, "10.193.156.239", nil)
				return mockCommand
			},
			getFs: func() (afero.Fs, error) {
				fs := afero.NewMemMapFs()
				if err := createMockNvmeSubsystem(fs); err != nil {
					return nil, err
				}

				nvmePath := NVME_PATH + "/nvme-subsys0/nvme2"
				if err := fs.MkdirAll(nvmePath, 0o755); err != nil {
					return nil, err
				}
				for filePath, content := range map[string][]byte{
					nvmePath + "/state":     []byte("live"),
					nvmePath + "/transport": []byte("tcp"),
					nvmePath + "/address":   []byte("traddr=10.193.156.238,trsvcid=4420"),
				} {
					if err := afero.WriteFile(fs, filePath, content, 0o644); err != nil {
						return nil, err
					}
				}
				return fs, nil
			},
			expectErr: false,
		},
	}

	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			fs, err := params.getFs()
			assert.NoError(t, err)
			ctrl := gomock.NewController(t)
			var command exec.Command
			if params.getMockCommand != nil {
				command = params.getMockCommand(ctrl)
			}
			handler := NewNVMeHandlerDetailed(command, nil, nil, nil, fs)
			err = handler.AttachNVMeVolumeRetry(context.Background(), params.publishInfo, params.timeout)
			if params.expectErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestEnsureVolumeFormattedAndMounted(t *testing.T) {
	tests := map[string]struct {
		name           string
		mountpoint     string
		publishInfo    *models.VolumePublishInfo
		luksFormatted  bool
		getMockCommand func(ctrl *gomock.Controller) exec.Command
		getMockDevices func(ctrl *gomock.Controller) devices.Devices
		getMockMount   func(ctrl *gomock.Controller) mount.Mount
		getFsClient    func(ctrl *gomock.Controller) filesystem.Filesystem
		expectErr      bool
	}{
		"Mount success, formatted": {
			name:       "mockName",
			mountpoint: "/mock/mountpoint",
			publishInfo: &models.VolumePublishInfo{
				FilesystemType: filesystem.Ext4,
				DevicePath:     "/dev/mock-device",
				VolumeAccessInfo: models.VolumeAccessInfo{
					NVMeAccessInfo: models.NVMeAccessInfo{
						NVMeSubsystemNQN:  "mock-nqn",
						NVMeSubsystemUUID: "1234",
						NVMeNamespaceUUID: "1234",
					},
				},
			},
			luksFormatted: false,
			getMockCommand: func(ctrl *gomock.Controller) exec.Command {
				return mockexec.NewMockCommand(ctrl)
			},
			getMockDevices: func(ctrl *gomock.Controller) devices.Devices {
				mockDevices := mock_devices.NewMockDevices(ctrl)
				mockDevices.EXPECT().GetDeviceFSType(gomock.Any(), "/dev/mock-device").Return("", nil)
				mockDevices.EXPECT().IsDeviceUnformatted(gomock.Any(), "/dev/mock-device").Return(true, nil)
				return mockDevices
			},
			getMockMount: func(ctrl *gomock.Controller) mount.Mount {
				mockMount := mock_mount.NewMockMount(ctrl)
				mockMount.EXPECT().IsMounted(gomock.Any(), "/dev/mock-device", "", "").Return(true, nil)
				mockMount.EXPECT().MountDevice(gomock.Any(), "/dev/mock-device", "/mock/mountpoint", "", false).Return(nil)
				return mockMount
			},
			getFsClient: func(ctrl *gomock.Controller) filesystem.Filesystem {
				fsClient := mock_filesystem.NewMockFilesystem(ctrl)
				fsClient.EXPECT().FormatVolume(gomock.Any(), "/dev/mock-device", filesystem.Ext4, "").Return(nil)
				return fsClient
			},
			expectErr: false,
		},
		"Mount success with LUKS formatted device": {
			name:       "mockName",
			mountpoint: "/mock/mountpoint",
			publishInfo: &models.VolumePublishInfo{
				FilesystemType: filesystem.Ext4,
				LUKSEncryption: "true",
				DevicePath:     "/dev/mock-device",
				VolumeAccessInfo: models.VolumeAccessInfo{
					NVMeAccessInfo: models.NVMeAccessInfo{
						NVMeSubsystemNQN:  "mock-nqn",
						NVMeSubsystemUUID: "1234",
						NVMeNamespaceUUID: "1234",
					},
				},
			},
			luksFormatted: true,
			getMockCommand: func(ctrl *gomock.Controller) exec.Command {
				return mockexec.NewMockCommand(ctrl)
			},
			getMockDevices: func(ctrl *gomock.Controller) devices.Devices {
				mockDevices := mock_devices.NewMockDevices(ctrl)
				mockDevices.EXPECT().GetDeviceFSType(gomock.Any(), "/dev/mapper/luks-mockName").Return(filesystem.Ext4, nil)
				return mockDevices
			},
			getMockMount: func(ctrl *gomock.Controller) mount.Mount {
				mockMount := mock_mount.NewMockMount(ctrl)
				mockMount.EXPECT().IsMounted(gomock.Any(), "/dev/mapper/luks-mockName", "", "").Return(true, nil)
				mockMount.EXPECT().MountDevice(gomock.Any(), "/dev/mapper/luks-mockName", "/mock/mountpoint", "", false).Return(nil)
				return mockMount
			},
			getFsClient: func(ctrl *gomock.Controller) filesystem.Filesystem {
				return mock_filesystem.NewMockFilesystem(ctrl)
			},
			expectErr: false,
		},
		"Mount failure unknown format": {
			name:       "mockName",
			mountpoint: "/mock/mountpoint",
			publishInfo: &models.VolumePublishInfo{
				FilesystemType: filesystem.Ext4,
				DevicePath:     "/dev/mock-device",
				VolumeAccessInfo: models.VolumeAccessInfo{
					NVMeAccessInfo: models.NVMeAccessInfo{
						NVMeSubsystemNQN:  "mock-nqn",
						NVMeSubsystemUUID: "1234",
						NVMeNamespaceUUID: "1234",
					},
				},
			},
			luksFormatted: false,
			getMockCommand: func(ctrl *gomock.Controller) exec.Command {
				return mockexec.NewMockCommand(ctrl)
			},
			getMockDevices: func(ctrl *gomock.Controller) devices.Devices {
				mockDevices := mock_devices.NewMockDevices(ctrl)
				mockDevices.EXPECT().GetDeviceFSType(gomock.Any(), "/dev/mock-device").Return("", nil)
				mockDevices.EXPECT().IsDeviceUnformatted(gomock.Any(), "/dev/mock-device").Return(true, errors.New("error"))
				return mockDevices
			},
			getMockMount: func(ctrl *gomock.Controller) mount.Mount {
				return mock_mount.NewMockMount(ctrl)
			},
			getFsClient: func(ctrl *gomock.Controller) filesystem.Filesystem {
				return mock_filesystem.NewMockFilesystem(ctrl)
			},
			expectErr: true,
		},
		"Mount failure not formatted": {
			name:       "mockName",
			mountpoint: "/mock/mountpoint",
			publishInfo: &models.VolumePublishInfo{
				FilesystemType: filesystem.Ext4,
				DevicePath:     "/dev/mock-device",
				VolumeAccessInfo: models.VolumeAccessInfo{
					NVMeAccessInfo: models.NVMeAccessInfo{
						NVMeSubsystemNQN:  "mock-nqn",
						NVMeSubsystemUUID: "1234",
						NVMeNamespaceUUID: "1234",
					},
				},
			},
			luksFormatted: false,
			getMockCommand: func(ctrl *gomock.Controller) exec.Command {
				return mockexec.NewMockCommand(ctrl)
			},
			getMockDevices: func(ctrl *gomock.Controller) devices.Devices {
				mockDevices := mock_devices.NewMockDevices(ctrl)
				mockDevices.EXPECT().GetDeviceFSType(gomock.Any(), "/dev/mock-device").Return("", nil)
				mockDevices.EXPECT().IsDeviceUnformatted(gomock.Any(), "/dev/mock-device").Return(false, nil)
				return mockDevices
			},
			getMockMount: func(ctrl *gomock.Controller) mount.Mount {
				return mock_mount.NewMockMount(ctrl)
			},
			getFsClient: func(ctrl *gomock.Controller) filesystem.Filesystem {
				return mock_filesystem.NewMockFilesystem(ctrl)
			},
			expectErr: true,
		},
		"Mount failure already formated unexpected type": {
			name:       "mockName",
			mountpoint: "/mock/mountpoint",
			publishInfo: &models.VolumePublishInfo{
				FilesystemType: filesystem.Ext3,
				DevicePath:     "/dev/mock-device",
				VolumeAccessInfo: models.VolumeAccessInfo{
					NVMeAccessInfo: models.NVMeAccessInfo{
						NVMeSubsystemNQN:  "mock-nqn",
						NVMeSubsystemUUID: "1234",
						NVMeNamespaceUUID: "1234",
					},
				},
			},
			luksFormatted: false,
			getMockCommand: func(ctrl *gomock.Controller) exec.Command {
				return mockexec.NewMockCommand(ctrl)
			},
			getMockDevices: func(ctrl *gomock.Controller) devices.Devices {
				mockDevices := mock_devices.NewMockDevices(ctrl)
				mockDevices.EXPECT().GetDeviceFSType(gomock.Any(), "/dev/mock-device").Return(filesystem.Ext4, nil)
				return mockDevices
			},
			getMockMount: func(ctrl *gomock.Controller) mount.Mount {
				return mock_mount.NewMockMount(ctrl)
			},
			getFsClient: func(ctrl *gomock.Controller) filesystem.Filesystem {
				return mock_filesystem.NewMockFilesystem(ctrl)
			},
			expectErr: true,
		},
		"Mount error": {
			name:       "mockName",
			mountpoint: "/mock/mountpoint",
			publishInfo: &models.VolumePublishInfo{
				FilesystemType: filesystem.Ext4,
				DevicePath:     "/dev/mock-device",
				VolumeAccessInfo: models.VolumeAccessInfo{
					NVMeAccessInfo: models.NVMeAccessInfo{
						NVMeSubsystemNQN:  "mock-nqn",
						NVMeSubsystemUUID: "1234",
						NVMeNamespaceUUID: "1234",
					},
				},
			},
			luksFormatted: false,
			getMockCommand: func(ctrl *gomock.Controller) exec.Command {
				return mockexec.NewMockCommand(ctrl)
			},
			getMockDevices: func(ctrl *gomock.Controller) devices.Devices {
				mockDevices := mock_devices.NewMockDevices(ctrl)
				mockDevices.EXPECT().GetDeviceFSType(gomock.Any(), "/dev/mock-device").Return("", nil)
				mockDevices.EXPECT().IsDeviceUnformatted(gomock.Any(), "/dev/mock-device").Return(true, nil)
				return mockDevices
			},
			getMockMount: func(ctrl *gomock.Controller) mount.Mount {
				mockMount := mock_mount.NewMockMount(ctrl)
				mockMount.EXPECT().IsMounted(gomock.Any(), "/dev/mock-device", "", "").Return(true, nil)
				mockMount.EXPECT().MountDevice(gomock.Any(), "/dev/mock-device", "/mock/mountpoint", "",
					false).Return(errors.New("error"))
				return mockMount
			},
			getFsClient: func(ctrl *gomock.Controller) filesystem.Filesystem {
				fsClient := mock_filesystem.NewMockFilesystem(ctrl)
				fsClient.EXPECT().FormatVolume(gomock.Any(), "/dev/mock-device", filesystem.Ext4, "").Return(nil)
				return fsClient
			},
			expectErr: true,
		},
		"Raw filesystem - no formatting or mounting": {
			name:       "mockName",
			mountpoint: "/mock/mountpoint",
			publishInfo: &models.VolumePublishInfo{
				FilesystemType: filesystem.Raw,
				DevicePath:     "/dev/mock-device",
				VolumeAccessInfo: models.VolumeAccessInfo{
					NVMeAccessInfo: models.NVMeAccessInfo{
						NVMeSubsystemNQN:  "mock-nqn",
						NVMeSubsystemUUID: "1234",
						NVMeNamespaceUUID: "1234",
					},
				},
			},
			luksFormatted: false,
			getMockCommand: func(ctrl *gomock.Controller) exec.Command {
				return mockexec.NewMockCommand(ctrl)
			},
			getMockDevices: func(ctrl *gomock.Controller) devices.Devices {
				return mock_devices.NewMockDevices(ctrl)
			},
			getMockMount: func(ctrl *gomock.Controller) mount.Mount {
				return mock_mount.NewMockMount(ctrl)
			},
			getFsClient: func(ctrl *gomock.Controller) filesystem.Filesystem {
				return mock_filesystem.NewMockFilesystem(ctrl)
			},
			expectErr: false,
		},
	}

	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			handler := NewNVMeHandlerDetailed(params.getMockCommand(ctrl), params.getMockDevices(ctrl),
				params.getMockMount(ctrl), params.getFsClient(ctrl), nil)
			err := handler.EnsureVolumeFormattedAndMounted(
				context.Background(), params.name, params.mountpoint, params.publishInfo, params.luksFormatted, false,
			)
			if params.expectErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestEnsureCryptsetupFormattedAndMappedOnHost(t *testing.T) {
	tests := map[string]struct {
		name               string
		publishInfo        *models.VolumePublishInfo
		secrets            map[string]string
		getMockCommand     func(ctrl *gomock.Controller) exec.Command
		getMockDevices     func(ctrl *gomock.Controller) devices.Devices
		expectSafeToFormat bool
		expectFormatted    bool
		expectErr          bool
	}{
		"LUKS format and map success": {
			name: "mockName",
			publishInfo: &models.VolumePublishInfo{
				FilesystemType: filesystem.Ext4,
				LUKSEncryption: "true",
				DevicePath:     "/dev/mock-device",
				VolumeAccessInfo: models.VolumeAccessInfo{
					NVMeAccessInfo: models.NVMeAccessInfo{
						NVMeSubsystemNQN:  "mock-nqn",
						NVMeSubsystemUUID: "1234",
						NVMeNamespaceUUID: "1234",
					},
				},
			},
			secrets: map[string]string{
				"luks-passphrase":      "mockPassphrase",
				"luks-passphrase-name": "mockPassphraseName",
			},
			getMockCommand: func(ctrl *gomock.Controller) exec.Command {
				mockCommand := mockexec.NewMockCommand(ctrl)
				mockCommand.EXPECT().ExecuteWithTimeoutAndInput(
					gomock.Any(), gomock.Eq("cryptsetup"), gomock.Any(), gomock.Any(), gomock.Eq(""), "status", gomock.Any()).
					Return([]byte{}, mockexec.NewMockExitError(4, "device does not exist")).Times(1)
				mockCommand.EXPECT().ExecuteWithTimeoutAndInput(
					gomock.Any(), gomock.Eq("cryptsetup"), gomock.Any(), gomock.Any(), gomock.Any(), "isLuks", gomock.Any()).
					Return([]byte{}, mockexec.NewMockExitError(1, "not a luks device")).Times(1)
				mockCommand.EXPECT().ExecuteWithTimeoutAndInput(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(),
					gomock.Any(), "luksFormat", gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(),
					gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(),
				).Return([]byte{}, nil).Times(1)
				mockCommand.EXPECT().ExecuteWithTimeoutAndInput(
					gomock.Any(), gomock.Eq("cryptsetup"), gomock.Any(), gomock.Any(), gomock.Any(), "isLuks", gomock.Any()).
					Return([]byte{}, nil).Times(1)
				mockCommand.EXPECT().ExecuteWithTimeoutAndInput(
					gomock.Any(), gomock.Eq("cryptsetup"), gomock.Any(), gomock.Any(), gomock.Any(), "open", gomock.Any(),
					gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
					Return([]byte{}, nil).Times(1)
				return mockCommand
			},
			getMockDevices: func(ctrl *gomock.Controller) devices.Devices {
				mockDevices := mock_devices.NewMockDevices(ctrl)
				mockDevices.EXPECT().IsDeviceUnformatted(gomock.Any(), gomock.Any()).Return(true, nil).Times(1)
				return mockDevices
			},
			expectSafeToFormat: true,
			expectFormatted:    true,
			expectErr:          false,
		},
		"LUKS already formatted and mapped": {
			name: "mockName",
			publishInfo: &models.VolumePublishInfo{
				FilesystemType: filesystem.Ext4,
				LUKSEncryption: "true",
				DevicePath:     "/dev/mock-device",
				VolumeAccessInfo: models.VolumeAccessInfo{
					NVMeAccessInfo: models.NVMeAccessInfo{
						NVMeSubsystemNQN:  "mock-nqn",
						NVMeSubsystemUUID: "1234",
						NVMeNamespaceUUID: "1234",
					},
				},
			},
			secrets: map[string]string{
				"luks-passphrase":      "mockPassphrase",
				"luks-passphrase-name": "mockPassphraseName",
			},
			getMockCommand: func(ctrl *gomock.Controller) exec.Command {
				mockCommand := mockexec.NewMockCommand(ctrl)
				mockCommand.EXPECT().ExecuteWithTimeoutAndInput(
					gomock.Any(), gomock.Eq("cryptsetup"), gomock.Any(), gomock.Any(), gomock.Eq(""), "status", gomock.Any()).
					Return([]byte{}, mockexec.NewMockExitError(4, "device does not exist")).Times(1)
				mockCommand.EXPECT().ExecuteWithTimeoutAndInput(
					gomock.Any(), gomock.Eq("cryptsetup"), gomock.Any(), gomock.Any(), gomock.Any(), "isLuks", gomock.Any()).
					Return([]byte{}, nil).Times(1)
				mockCommand.EXPECT().ExecuteWithTimeoutAndInput(
					gomock.Any(), gomock.Eq("cryptsetup"), gomock.Any(), gomock.Any(), gomock.Any(), "open", gomock.Any(),
					gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
					Return([]byte{}, nil).Times(1)
				return mockCommand
			},
			getMockDevices: func(ctrl *gomock.Controller) devices.Devices {
				return mock_devices.NewMockDevices(ctrl)
			},
			expectSafeToFormat: false,
			expectFormatted:    true,
			expectErr:          false,
		},
		"Non-LUKS device returns false": {
			name: "mockName",
			publishInfo: &models.VolumePublishInfo{
				FilesystemType: filesystem.Ext4,
				LUKSEncryption: "false",
				DevicePath:     "/dev/mock-device",
				VolumeAccessInfo: models.VolumeAccessInfo{
					NVMeAccessInfo: models.NVMeAccessInfo{
						NVMeSubsystemNQN:  "mock-nqn",
						NVMeSubsystemUUID: "1234",
						NVMeNamespaceUUID: "1234",
					},
				},
			},
			secrets: map[string]string{},
			getMockCommand: func(ctrl *gomock.Controller) exec.Command {
				return mockexec.NewMockCommand(ctrl)
			},
			getMockDevices: func(ctrl *gomock.Controller) devices.Devices {
				return mock_devices.NewMockDevices(ctrl)
			},
			expectSafeToFormat: false,
			expectFormatted:    false,
			expectErr:          false,
		},
		"LUKS with invalid encryption value": {
			name: "mockName",
			publishInfo: &models.VolumePublishInfo{
				FilesystemType: filesystem.Ext4,
				LUKSEncryption: "invalid",
				DevicePath:     "/dev/mock-device",
				VolumeAccessInfo: models.VolumeAccessInfo{
					NVMeAccessInfo: models.NVMeAccessInfo{
						NVMeSubsystemNQN:  "mock-nqn",
						NVMeSubsystemUUID: "1234",
						NVMeNamespaceUUID: "1234",
					},
				},
			},
			secrets: map[string]string{},
			getMockCommand: func(ctrl *gomock.Controller) exec.Command {
				return mockexec.NewMockCommand(ctrl)
			},
			getMockDevices: func(ctrl *gomock.Controller) devices.Devices {
				return mock_devices.NewMockDevices(ctrl)
			},
			expectSafeToFormat: false,
			expectFormatted:    false,
			expectErr:          true,
		},
	}

	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			handler := NewNVMeHandlerDetailed(params.getMockCommand(ctrl), params.getMockDevices(ctrl),
				nil, nil, nil)
			luksFormatted, safeToFormat, err := handler.EnsureCryptsetupFormattedAndMappedOnHost(context.Background(),
				params.name, params.publishInfo, params.secrets)

			assert.Equal(t, params.expectSafeToFormat, safeToFormat)
			assert.Equal(t, params.expectFormatted, luksFormatted)
			if params.expectErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestConnect(t *testing.T) {
	tests := map[string]struct {
		nvmeTargetIps  []string
		getMockCommand func(ctrl *gomock.Controller) exec.Command
		getFs          func() (afero.Fs, error)
		paths          []Path
		connectOnly    bool
		expectErr      bool
	}{
		"Connect only happy path": {
			nvmeTargetIps: []string{"10.193.108.74", "10.193.108.75"},
			paths: []Path{
				{Address: "traddr=10.193.108.74,trsvcid=4420", State: PathStateLive},
				{Address: "traddr=10.193.108.75,trsvcid=4420", State: PathStateLive},
			},
			getMockCommand: func(ctrl *gomock.Controller) exec.Command {
				mockCommand := mockexec.NewMockCommand(ctrl)
				return mockCommand
			},
			getFs: func() (afero.Fs, error) {
				return afero.NewMemMapFs(), nil
			},
			connectOnly: true,
			expectErr:   false,
		},
		"Fail to connect": {
			nvmeTargetIps: []string{"1.2.3.4"},
			paths: []Path{
				{Address: "traddr=10.193.108.74,trsvcid=4420", State: PathStateLive},
			},
			getMockCommand: func(ctrl *gomock.Controller) exec.Command {
				mockCommand := mockexec.NewMockCommand(ctrl)
				expectConnect(mockCommand, mockNqn, "1.2.3.4", errors.New("error"))
				return mockCommand
			},
			getFs: func() (afero.Fs, error) {
				return afero.NewMemMapFs(), nil
			},
			connectOnly: true,
			expectErr:   true,
		},
		"Fail to connect with only an unrelated path": {
			nvmeTargetIps: []string{"1.2.3.4"},
			paths: []Path{
				{Address: "traddr=10.193.108.74,trsvcid=4420", State: PathStateLive},
			},
			getMockCommand: func(ctrl *gomock.Controller) exec.Command {
				mockCommand := mockexec.NewMockCommand(ctrl)
				expectConnect(mockCommand, mockNqn, "1.2.3.4", errors.New("error"))
				return mockCommand
			},
			getFs: func() (afero.Fs, error) {
				return afero.NewMemMapFs(), nil
			},
			connectOnly: false,
			expectErr:   true,
		},
		"Connect and update RHEL": {
			nvmeTargetIps: []string{"10.193.108.74"},
			paths:         []Path{},
			getMockCommand: func(ctrl *gomock.Controller) exec.Command {
				mockCommand := mockexec.NewMockCommand(ctrl)
				expectConnect(mockCommand, mockNqn, "10.193.108.74", nil)
				return mockCommand
			},
			getFs: func() (afero.Fs, error) {
				fs := afero.NewMemMapFs()
				err := createMockNvmeSubsystem(fs)
				return fs, err
			},
			connectOnly: false,
			expectErr:   false,
		},
		"Connect and update Ubuntu": {
			nvmeTargetIps: []string{"10.193.108.74"},
			paths:         []Path{},
			getMockCommand: func(ctrl *gomock.Controller) exec.Command {
				mockCommand := mockexec.NewMockCommand(ctrl)
				expectConnect(mockCommand, mockNqn, "10.193.108.74", nil)
				return mockCommand
			},
			getFs: func() (afero.Fs, error) {
				fs := afero.NewMemMapFs()
				err := createMockNvmeSubsystem(fs)
				return fs, err
			},
			connectOnly: false,
			expectErr:   false,
		},
		"Connect and update error": {
			nvmeTargetIps: []string{"10.193.108.74"},
			paths:         []Path{},
			getMockCommand: func(ctrl *gomock.Controller) exec.Command {
				mockCommand := mockexec.NewMockCommand(ctrl)
				expectConnect(mockCommand, mockNqn, "10.193.108.74", errors.New("error"))
				return mockCommand
			},
			getFs: func() (afero.Fs, error) {
				fs := afero.NewMemMapFs()
				err := createMockNvmeSubsystem(fs)
				return fs, err
			},
			connectOnly: false,
			expectErr:   true,
		},
		"Partially connected": {
			nvmeTargetIps: []string{"10.193.108.74", "10.193.108.75"},
			paths: []Path{
				{Address: "traddr=10.193.108.74,trsvcid=4420", State: PathStateLive},
				{Address: "traddr=10.193.108.75,trsvcid=4420", State: PathStateLive},
			},
			getMockCommand: func(ctrl *gomock.Controller) exec.Command {
				mockCommand := mockexec.NewMockCommand(ctrl)
				return mockCommand
			},
			getFs: func() (afero.Fs, error) {
				return afero.NewMemMapFs(), nil
			},
			connectOnly: false,
			expectErr:   false,
		},
		"One desired path live and the other fails to connect": {
			nvmeTargetIps: []string{"10.193.108.74", "10.193.108.75"},
			paths: []Path{
				{Address: "traddr=10.193.108.74,trsvcid=4420", State: PathStateLive},
			},
			getMockCommand: func(ctrl *gomock.Controller) exec.Command {
				mockCommand := mockexec.NewMockCommand(ctrl)
				expectConnect(mockCommand, mockNqn, "10.193.108.75", errors.New("error"))
				return mockCommand
			},
			getFs: func() (afero.Fs, error) {
				return afero.NewMemMapFs(), nil
			},
			connectOnly: false,
			expectErr:   false,
		},
		"One desired path connecting and the other fails to connect": {
			nvmeTargetIps: []string{"10.193.108.74", "10.193.108.75"},
			paths: []Path{
				{Address: "traddr=10.193.108.74,trsvcid=4420", State: PathStateConnecting},
			},
			getMockCommand: func(ctrl *gomock.Controller) exec.Command {
				mockCommand := mockexec.NewMockCommand(ctrl)
				expectConnect(mockCommand, mockNqn, "10.193.108.75", errors.New("error"))
				return mockCommand
			},
			getFs: func() (afero.Fs, error) {
				return afero.NewMemMapFs(), nil
			},
			connectOnly: false,
			expectErr:   true,
		},
		"Only desired path is connecting so no connect is attempted": {
			nvmeTargetIps: []string{"10.193.108.74"},
			paths: []Path{
				{Address: "traddr=10.193.108.74,trsvcid=4420", State: PathStateConnecting},
			},
			getMockCommand: func(ctrl *gomock.Controller) exec.Command {
				return mockexec.NewMockCommand(ctrl)
			},
			getFs: func() (afero.Fs, error) {
				return afero.NewMemMapFs(), nil
			},
			connectOnly: false,
			expectErr:   false,
		},
		"Desired path is being deleted so it is reconnected": {
			nvmeTargetIps: []string{"10.193.108.74"},
			paths: []Path{
				{Address: "traddr=10.193.108.74,trsvcid=4420", State: PathStateDeleting},
			},
			getMockCommand: func(ctrl *gomock.Controller) exec.Command {
				mockCommand := mockexec.NewMockCommand(ctrl)
				expectConnect(mockCommand, mockNqn, "10.193.108.74", nil)
				return mockCommand
			},
			getFs: func() (afero.Fs, error) {
				return afero.NewMemMapFs(), nil
			},
			connectOnly: true,
			expectErr:   false,
		},
		"Desired path is dead so it is reconnected": {
			nvmeTargetIps: []string{"10.193.108.74"},
			paths: []Path{
				{Address: "traddr=10.193.108.74,trsvcid=4420", State: PathStateDead},
			},
			getMockCommand: func(ctrl *gomock.Controller) exec.Command {
				mockCommand := mockexec.NewMockCommand(ctrl)
				expectConnect(mockCommand, mockNqn, "10.193.108.74", nil)
				return mockCommand
			},
			getFs: func() (afero.Fs, error) {
				return afero.NewMemMapFs(), nil
			},
			connectOnly: true,
			expectErr:   false,
		},
	}

	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			fs, err := params.getFs()
			assert.NoError(t, err)
			subsystem := NewNVMeSubsystemDetailed(mockNqn, "/sys/class/nvme-subsystem/nvme-subsys0", params.paths, params.getMockCommand(ctrl),
				fs)
			err = subsystem.Connect(context.Background(), params.nvmeTargetIps, params.connectOnly)
			if params.expectErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestListSubsystemsFromSysFs(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	osFs := afero.NewMemMapFs()
	handler := NewNVMeHandlerDetailed(nil, nil, nil, nil, osFs)

	_, err := handler.listSubsystemsFromSysFs(context.Background())
	assert.Error(t, err)

	filePath := "/sys/class/nvme-subsystem/nvme1/subsysnqn"
	fileContent := []byte("This is a test file")
	err = afero.WriteFile(osFs, filePath, fileContent, 0o644)
	if err != nil {
		t.Errorf("Failed to create test file: %v", err)
	}

	_, err = handler.listSubsystemsFromSysFs(context.Background())
	assert.Nil(t, err)
}

func TestGetNVMeSubsystem(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	osFs := afero.NewMemMapFs()
	handler := NewNVMeHandlerDetailed(nil, nil, nil, nil, osFs)

	_, err := handler.GetNVMeSubsystem(context.Background(), "nqn")
	assert.NotNil(t, err)

	filePath := "/sys/class/nvme-subsystem/"
	fileContent := []byte("This is a test file")
	err = afero.WriteFile(osFs, filePath, fileContent, 0o644)
	if err != nil {
		t.Errorf("Failed to create test file: %v", err)
	}

	_, err = handler.GetNVMeSubsystem(context.Background(), "/sys/class/nvme-subsystem")
	assert.NotNil(t, err)
}

// No subsystems directory means the kernel has no NVMe subsystem registered yet, which is not a failure.
func TestGetNVMeSubsystem_NoSubsystemsDirectoryIsNotFound(t *testing.T) {
	handler := NewNVMeHandlerDetailed(nil, nil, nil, nil, afero.NewMemMapFs())

	_, err := handler.GetNVMeSubsystem(context.Background(), "nqn.test:subsystem")

	assert.True(t, tridenterrors.IsNotFoundError(err))
}

// A subsystem that disappears while the directory is scanned must not fail the lookup of another one.
func TestGetNVMeSubsystem_SkipsSubsystemThatVanishedWhileListing(t *testing.T) {
	fs := afero.NewMemMapFs()
	nqn := "nqn.test:subsystem.sought"
	vanished := NVME_PATH + "/nvme-subsys0"
	sought := NVME_PATH + "/nvme-subsys1"
	require.NoError(t, fs.MkdirAll(vanished, 0o755))
	require.NoError(t, afero.WriteFile(fs, sought+SUBSYSNQN, []byte(nqn+"\n"), 0o600))
	writeControllerFiles(t, fs, sought, "nvme0", map[string]string{
		"state": PathStateLive, "address": "traddr=10.0.0.1,trsvcid=4420", "transport": "tcp",
	})
	handler := NewNVMeHandlerDetailed(nil, nil, nil, nil, fs)

	subsystem, err := handler.GetNVMeSubsystem(context.Background(), nqn)

	require.NoError(t, err)
	assert.Equal(t, sought, subsystem.Name)
	assert.Len(t, subsystem.Paths, 1)
}

// hostWithSubsystem builds a fake host that holds the subsystem with the NQN, with one namespace and one controller
// in the given state.
func hostWithSubsystem(t *testing.T, nqn, controllerState string) afero.Fs {
	t.Helper()
	fs := fakeHost{namespaces: []string{"nvme0n1"}, mountInfo: unrelatedMounts}.build(t)
	require.NoError(t, afero.WriteFile(fs, fakeSubsystemDir+SUBSYSNQN, []byte(nqn+"\n"), 0o600))
	writeControllerFiles(t, fs, fakeSubsystemDir, "nvme0", map[string]string{
		"state": controllerState, "address": "traddr=10.0.0.1,trsvcid=4420", "transport": "tcp",
	})
	return fs
}

func TestDisconnectSubsystemIfNoLivePath(t *testing.T) {
	ctx := context.Background()
	nqn := "nqn.test:subsystem.reset"

	tests := map[string]struct {
		fs            func(t *testing.T) afero.Fs
		expectCommand bool
		expectErr     bool
		expectNotErr  bool
	}{
		"a host with no NVMe subsystems has nothing to reset": {
			fs: func(*testing.T) afero.Fs { return afero.NewMemMapFs() },
		},
		"a host without this subsystem has nothing to reset": {
			fs: func(t *testing.T) afero.Fs { return hostWithSubsystem(t, "nqn.test:another", PathStateConnecting) },
		},
		"a lookup that fails is an error, not a host with nothing to reset": {
			fs: func(t *testing.T) afero.Fs {
				fs := afero.NewMemMapFs()
				// The subsystems "directory" is a file, so it cannot be listed.
				require.NoError(t, afero.WriteFile(fs, NVME_PATH, []byte("not a directory"), 0o600))
				return fs
			},
			expectErr: true,
		},
		"a subsystem with a live path is left connected": {
			fs: func(t *testing.T) afero.Fs { return hostWithSubsystem(t, nqn, PathStateLive) },
		},
		"a subsystem with no live path and nothing in use is disconnected": {
			fs:            func(t *testing.T) afero.Fs { return hostWithSubsystem(t, nqn, PathStateConnecting) },
			expectCommand: true,
		},
	}

	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			mockCtrl := gomock.NewController(t)
			mockCommand := mockexec.NewMockCommand(mockCtrl)
			if params.expectCommand {
				mockCommand.EXPECT().ExecuteWithTimeout(ctx, "nvme", NVMeDisconnectTimeoutInSeconds*time.Second,
					false, "disconnect", "-n", nqn).Return([]byte(""), nil)
			}
			handler := NewNVMeHandlerDetailed(mockCommand, nil, nil, nil, params.fs(t))

			err := handler.DisconnectSubsystemIfNoLivePath(ctx, nqn)

			if params.expectErr {
				require.Error(t, err)
				assert.False(t, tridenterrors.IsNotFoundError(err))
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

// Listing the namespaces of a subsystem with no live path fails in a way callers can recognize, so they do not
// look the subsystem up again to find out whether it is stale.
func TestHasNamespacesOtherThan_NoLivePathIsAKnownError(t *testing.T) {
	subsystem := NewNVMeSubsystemDetailed("nqn", fakeSubsystemDir,
		[]Path{{Name: "nvme0", State: PathStateConnecting}}, nil, afero.NewMemMapFs())

	_, err := subsystem.HasNamespacesOtherThan(context.Background(), "uuid")

	assert.True(t, tridenterrors.Is(err, ErrNoLivePath))
}

func TestGetNVMeSubsystemPaths(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	osFs := afero.NewMemMapFs()

	filePath := "/sys/class/nvme-subsystem/test"
	fileContent := []byte("This is a test file")
	err := afero.WriteFile(osFs, filePath, fileContent, 0o644)
	if err != nil {
		t.Errorf("Failed to create test file: %v", err)
	}
	_, err = GetNVMeSubsystemPaths(context.Background(), osFs, "/sys/class/nvme-subsystem")
	assert.Nil(t, err)
}

// writeControllerFiles creates a controller directory in the fake sysfs, with the files given as name to content.
func writeControllerFiles(t *testing.T, fs afero.Fs, subsystemDir, controller string, files map[string]string) {
	t.Helper()
	require.NoError(t, fs.MkdirAll(subsystemDir+"/"+controller, 0o755))
	for name, content := range files {
		require.NoError(t, afero.WriteFile(fs, subsystemDir+"/"+controller+"/"+name, []byte(content), 0o600))
	}
}

func TestGetNVMeSubsystemPaths_SkipsControllerThatVanished(t *testing.T) {
	healthy := map[string]string{"state": PathStateLive, "address": "traddr=10.0.0.1,trsvcid=4420", "transport": "tcp"}
	without := func(missing string) map[string]string {
		files := map[string]string{
			"state": PathStateConnecting, "address": "traddr=10.0.0.2,trsvcid=4420", "transport": "tcp",
		}
		delete(files, missing)
		return files
	}

	tests := map[string]map[string]string{
		"the state file is gone":     without("state"),
		"the address file is gone":   without("address"),
		"the transport file is gone": without("transport"),
		"every file is gone":         {},
	}

	for name, vanishedFiles := range tests {
		t.Run(name, func(t *testing.T) {
			fs := afero.NewMemMapFs()
			writeControllerFiles(t, fs, fakeSubsystemDir, "nvme0", healthy)
			writeControllerFiles(t, fs, fakeSubsystemDir, "nvme1", vanishedFiles)

			paths, err := GetNVMeSubsystemPaths(context.Background(), fs, fakeSubsystemDir)

			require.NoError(t, err)
			require.Len(t, paths, 1, "Only the controller that can still be read is a path.")
			assert.Equal(t, fakeSubsystemDir+"/nvme0", paths[0].Name)
			assert.Equal(t, PathStateLive, paths[0].State)
		})
	}
}

// The controllers that remain must still be found when another one is being removed, so that a subsystem whose
// remaining controllers are all down is disconnected instead of being mistaken for one with no paths.
func TestNewNVMeSubsystem_DisconnectsWhenTheRemainingControllersAreDownAndAnotherVanished(t *testing.T) {
	ctx := context.Background()
	fs := afero.NewMemMapFs()
	nqn := "nqn.test:subsystem.vanishing"
	require.NoError(t, afero.WriteFile(fs, fakeSubsystemDir+SUBSYSNQN, []byte(nqn+"\n"), 0o600))
	writeControllerFiles(t, fs, fakeSubsystemDir, "nvme0", map[string]string{
		"state": PathStateConnecting, "address": "traddr=10.0.0.1,trsvcid=4420", "transport": "tcp",
	})
	writeControllerFiles(t, fs, fakeSubsystemDir, "nvme1", map[string]string{"address": "traddr=10.0.0.2,trsvcid=4420"})

	mockCtrl := gomock.NewController(t)
	mockCommand := mockexec.NewMockCommand(mockCtrl)
	mockCommand.EXPECT().ExecuteWithTimeout(gomock.Any(), "nvme", NVMeDisconnectTimeoutInSeconds*time.Second,
		false, "disconnect", "-n", nqn).Return([]byte(""), nil)
	handler := NewNVMeHandlerDetailed(mockCommand, nil, nil, nil, fs)

	subsystem := handler.NewNVMeSubsystem(ctx, nqn)

	require.NoError(t, subsystem.DisconnectIfNoLivePath(ctx))
}

func TestHasNamespacesOtherThan(t *testing.T) {
	tests := map[string]struct {
		namespaceUUID string
		paths         []Path
		getFs         func() (afero.Fs, error)
		expectOther   bool
		expectErr     bool
	}{
		"only requested namespace": {
			namespaceUUID: "1234",
			paths:         []Path{{State: "live"}},
			getFs: func() (afero.Fs, error) {
				fs := afero.NewMemMapFs()
				return fs, createMockNvmeSubsystem(fs)
			},
		},
		"different namespace": {
			namespaceUUID: "9999",
			paths:         []Path{{State: "live"}},
			getFs: func() (afero.Fs, error) {
				fs := afero.NewMemMapFs()
				return fs, createMockNvmeSubsystem(fs)
			},
			expectOther: true,
		},
		"unreadable namespace UUID": {
			namespaceUUID: "1234",
			paths:         []Path{{State: "live"}},
			getFs: func() (afero.Fs, error) {
				fs := afero.NewMemMapFs()
				if err := createMockNvmeSubsystem(fs); err != nil {
					return nil, err
				}
				return fs, fs.MkdirAll(NVME_PATH+"/nvme-subsys0/nvme0n2", 0o755)
			},
			expectOther: true,
		},
		"no live path": {
			namespaceUUID: "1234",
			paths:         []Path{{State: "connecting"}},
			getFs: func() (afero.Fs, error) {
				fs := afero.NewMemMapFs()
				return fs, createMockNvmeSubsystem(fs)
			},
			expectErr: true,
		},
	}

	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			fs, err := params.getFs()
			require.NoError(t, err)
			subsystem := NewNVMeSubsystemDetailed(mockNqn, NVME_PATH+"/nvme-subsys0", params.paths, nil, fs)

			other, err := subsystem.HasNamespacesOtherThan(context.Background(), params.namespaceUUID)

			assert.Equal(t, params.expectOther, other)
			assert.Equal(t, params.expectErr, err != nil)
		})
	}
}

func TestPopulateCurrentNVMeSessions(t *testing.T) {
	tests := map[string]struct {
		getFs           func() (afero.Fs, error)
		currSessions    *NVMeSessions
		key             string
		expectKeyExists bool
		expectErr       bool
	}{
		"Happy path": {
			getFs: func() (afero.Fs, error) {
				fs := afero.NewMemMapFs()
				err := createMockNvmeSubsystem(fs)
				return fs, err
			},
			currSessions:    &NVMeSessions{},
			key:             mockNqn,
			expectKeyExists: true,
			expectErr:       false,
		},
		"Subsystem not found": {
			getFs: func() (afero.Fs, error) {
				return afero.NewMemMapFs(), nil
			},
			currSessions:    &NVMeSessions{},
			key:             mockNqn,
			expectKeyExists: false,
			expectErr:       true,
		},
	}

	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			fs, err := params.getFs()
			assert.NoError(t, err)
			handler := NewNVMeHandlerDetailed(nil, nil, nil, nil, fs)
			err = handler.PopulateCurrentNVMeSessions(context.Background(), params.currSessions)
			if params.expectErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
			_, exists := params.currSessions.Info[params.key]
			assert.Equal(t, params.expectKeyExists, exists)
		})
	}
}

func TestUpdateNVMeSubsystemPathAttributes_NegTests(t *testing.T) {
	tests := map[string]struct {
		getFs     func() (afero.Fs, error)
		path      *Path
		expectErr bool
	}{
		"Nil Path": {
			getFs: func() (afero.Fs, error) {
				return afero.NewMemMapFs(), nil
			},
			path:      nil,
			expectErr: true,
		},
		"Missing NVMe state file": {
			getFs: func() (afero.Fs, error) {
				fs := afero.NewMemMapFs()
				err := createMockNvmeSubsystem(fs)
				fs.Remove("/sys/class/nvme-subsystem/nvme-subsys0/nvme1/state")
				return fs, err
			},
			path:      &Path{Name: "/sys/class/nvme-subsystem/nvme-subsys0/nvme1"},
			expectErr: true,
		},
		"Missing NVMe address file": {
			getFs: func() (afero.Fs, error) {
				fs := afero.NewMemMapFs()
				err := createMockNvmeSubsystem(fs)
				fs.Remove("/sys/class/nvme-subsystem/nvme-subsys0/nvme1/address")
				return fs, err
			},
			path:      &Path{Name: "/sys/class/nvme-subsystem/nvme-subsys0/nvme1"},
			expectErr: true,
		},
		"Missing NVMe transport file": {
			getFs: func() (afero.Fs, error) {
				fs := afero.NewMemMapFs()
				err := createMockNvmeSubsystem(fs)
				fs.Remove("/sys/class/nvme-subsystem/nvme-subsys0/nvme1/transport")
				return fs, err
			},
			path:      &Path{Name: "/sys/class/nvme-subsystem/nvme-subsys0/nvme1"},
			expectErr: true,
		},
	}

	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			fs, err := params.getFs()
			assert.NoError(t, err)
			err = updateNVMeSubsystemPathAttributes(context.Background(), fs, params.path)
			if params.expectErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}
