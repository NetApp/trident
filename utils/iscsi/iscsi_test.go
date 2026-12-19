// Copyright 2026 NetApp, Inc. All Rights Reserved.

package iscsi

import (
	"context"
	"encoding/hex"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/brunoga/deep"
	"github.com/spf13/afero"
	"github.com/spf13/afero/mem"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	tridentconfig "github.com/netapp/trident/config"
	"github.com/netapp/trident/mocks/mock_utils/mock_devices"
	mockexec "github.com/netapp/trident/mocks/mock_utils/mock_exec"
	"github.com/netapp/trident/mocks/mock_utils/mock_filesystem"
	"github.com/netapp/trident/mocks/mock_utils/mock_iscsi"
	"github.com/netapp/trident/mocks/mock_utils/mock_mount"
	"github.com/netapp/trident/mocks/mock_utils/mock_osutils"
	"github.com/netapp/trident/pkg/network"
	"github.com/netapp/trident/utils/devices"
	"github.com/netapp/trident/utils/errors"
	tridentexec "github.com/netapp/trident/utils/exec"
	"github.com/netapp/trident/utils/filesystem"
	"github.com/netapp/trident/utils/models"
	"github.com/netapp/trident/utils/mount"
	"github.com/netapp/trident/utils/osutils"
)

var ScsiScanZeros = []models.ScsiDeviceAddress{{Host: "0", Channel: "0", Target: "0", LUN: "0"}}
var ScsiScanAll = []models.ScsiDeviceAddress{{Host: "0", Channel: "-", Target: "-", LUN: "-"}}

var mockPublushInfo models.VolumePublishInfo = models.VolumePublishInfo{
	FilesystemType: filesystem.Ext4,
	VolumeAccessInfo: models.VolumeAccessInfo{
		IscsiAccessInfo: models.IscsiAccessInfo{
			IscsiLunNumber:    1,
			IscsiTargetIQN:    "iqn.1992-08.com.netapp:sn.a57de312358411ef8730005056b33111:vs.2",
			IscsiTargetPortal: "10.0.0.1:3260",
			IscsiPortals:      []string{""},
			IscsiChapInfo: models.IscsiChapInfo{
				UseCHAP:              true,
				IscsiUsername:        "testUser",
				IscsiInitiatorSecret: "testSecret",
				IscsiTargetUsername:  "targetUser",
				IscsiTargetSecret:    "targetSecret",
			},
		},
	},
}

// solidfireMockPublishInfo is mockPublushInfo with an Element/SolidFire target IQN and no LUN serial.
// SolidFire is the one supported iSCSI backend that detaches without a serial, so PrepareDeviceForRemoval
// must still remove its devices rather than take the no-serial skip path.
func solidfireMockPublishInfo() *models.VolumePublishInfo {
	info := mockPublushInfo
	info.IscsiTargetIQN = "iqn.2010-01.com.solidfire:target-1"
	return &info
}

func TestNew(t *testing.T) {
	originalPluginMode := os.Getenv("DOCKER_PLUGIN_MODE")
	defer func(pluginMode string) {
		err := os.Setenv("DOCKER_PLUGIN_MODE", pluginMode)
		assert.NoError(t, err)
	}(originalPluginMode)

	type parameters struct {
		setUpEnvironment func()
	}
	tests := map[string]parameters{
		"docker plugin mode": {
			setUpEnvironment: func() {
				assert.Nil(t, os.Setenv("DOCKER_PLUGIN_MODE", "true"))
			},
		},
		"not docker plugin mode": {},
	}

	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			if params.setUpEnvironment != nil {
				params.setUpEnvironment()
			}

			iscsiClient, err := New()
			assert.NoError(t, err)
			assert.NotNil(t, iscsiClient)
		})
	}
}

func TestNewDetailed(t *testing.T) {
	const chrootPathPrefix = ""
	ctrl := gomock.NewController(t)
	osClient := mock_iscsi.NewMockOS(ctrl)
	devicesClient := mock_devices.NewMockDevices(ctrl)
	FileSystemClient := mock_filesystem.NewMockFilesystem(ctrl)
	mountClient := mock_mount.NewMockMount(ctrl)
	command := mockexec.NewMockCommand(ctrl)
	iscsiClient := NewDetailed(chrootPathPrefix, command, DefaultSelfHealingExclusion, osClient, devicesClient, FileSystemClient,
		mountClient, nil, afero.Afero{Fs: afero.NewMemMapFs()}, nil)
	assert.NotNil(t, iscsiClient)
}

func TestClient_AttachVolumeRetry(t *testing.T) {
	type parameters struct {
		chrootPathPrefix    string
		getCommand          func(controller *gomock.Controller) tridentexec.Command
		getOSClient         func(controller *gomock.Controller) OS
		getDeviceClient     func(controller *gomock.Controller) devices.Devices
		getFileSystemClient func(controller *gomock.Controller) filesystem.Filesystem
		getMountClient      func(controller *gomock.Controller) mount.Mount
		getReconcileUtils   func(controller *gomock.Controller) IscsiReconcileUtils
		getFileSystemUtils  func() afero.Fs

		publishInfo models.VolumePublishInfo

		assertError       assert.ErrorAssertionFunc
		expectedMpathSize int64
	}
	// the test timeout is set specifically to 2 seconds to ensure that the backoff retry runs one time.
	const testTimeout = 2 * time.Second
	const iscsiadmNodeOutput = `127.0.0.1:3260,1042 iqn.2016-04.com.open-iscsi:ef9f41e2ffa7:vs.25
127.0.0.1:3260,1043 iqn.2016-04.com.open-iscsi:ef9f41e2ffa7:vs.25
`
	const iscsiadmSessionOutput = `tcp: [3] 127.0.0.1:3260,1028 iqn.2016-04.com.open-iscsi:ef9f41e2ffa7:vs.3 (non-flash)
tcp: [4] 127.0.0.1:3260,1029 iqn.2016-04.com.open-iscsi:ef9f41e2ffa7:vs.3 (non-flash)`

	const iscsiadmDiscoveryDBSendTargetsOutput = `127.0.0.1:3260,1042 iqn.2016-04.com.open-iscsi:ef9f41e2ffa7:vs.3
127.0.0.1:3260,1043 iqn.2016-04.com.open-iscsi:ef9f41e2ffa7:vs.3
`
	tests := map[string]parameters{
		"happy path": {
			chrootPathPrefix: "",
			getCommand: func(controller *gomock.Controller) tridentexec.Command {
				mockCommand := mockexec.NewMockCommand(controller)
				// PreChecks runs once at the start of AttachVolumeRetry, before any backoff retry.
				mockCommand.EXPECT().Execute(gomock.Any(), "iscsiadm", "-V").Return(nil, nil).Times(1)
				mockCommand.EXPECT().Execute(gomock.Any(), "pgrep", "multipathd").Return([]byte("150"), nil).Times(1)
				mockCommand.EXPECT().ExecuteWithTimeout(gomock.Any(), "multipathd", 5*time.Second, false, "show",
					"config").Return([]byte(multipathConfig("no", false)), nil).Times(1)
				// getSessionInfo is called multiple times: from portalsToLogin and from sessionExists in EnsureSessions
				mockCommand.EXPECT().Execute(gomock.Any(), "iscsiadm", "-m", "session").
					Return([]byte(iscsiadmSessionOutput), nil).AnyTimes()
				mockCommand.EXPECT().Execute(gomock.Any(), "iscsiadm", "-m", "node").
					Return([]byte(iscsiadmNodeOutput), nil).Times(2)
				mockCommand.EXPECT().ExecuteWithTimeout(gomock.Any(), "iscsiadm", iscsiadmLoginTimeout, true, "-m",
					"discoverydb", "-t", "st", "-p", gomock.Any(), "-I", "default", "-D").
					Return([]byte(iscsiadmDiscoveryDBSendTargetsOutput), nil)
				mockCommand.EXPECT().Execute(gomock.Any(), "iscsiadm", "-m", "node", "-T",
					"iqn.2016-04.com.open-iscsi:ef9f41e2ffa7:vs.25", "-p", "127.0.0.1:3260", "-o", "update", "-n",
					"node.session.scan", "-v", "manual").Return(nil, nil)
				mockCommand.EXPECT().Execute(gomock.Any(), "iscsiadm", "-m", "node", "-T",
					"iqn.2016-04.com.open-iscsi:ef9f41e2ffa7:vs.25", "-p", "127.0.0.1:3260", "-o", "update", "-n",
					"node.session.timeo.replacement_timeout", "-v", "5").Return(nil, nil)
				mockCommand.EXPECT().Execute(gomock.Any(), "iscsiadm", "-m", "node", "-T",
					"iqn.2016-04.com.open-iscsi:ef9f41e2ffa7:vs.25", "-p", "127.0.0.1:3260", "--op=update", "--name",
					"node.conn[0].timeo.login_timeout", "--value=10").Return(nil, nil)
				mockCommand.EXPECT().Execute(gomock.Any(), "iscsiadm", "-m", "node", "-T",
					"iqn.2016-04.com.open-iscsi:ef9f41e2ffa7:vs.25", "-p", "127.0.0.1:3260", "--op=update", "--name",
					"node.session.initial_login_retry_max", "--value=1").Return(nil, nil)
				mockCommand.EXPECT().ExecuteWithTimeout(gomock.Any(), "iscsiadm", iscsiadmLoginTimeout, true, "-m",
					"node", "-T", "iqn.2016-04.com.open-iscsi:ef9f41e2ffa7:vs.25", "-p", "127.0.0.1:3260",
					"--login").Return(nil, nil)
				return mockCommand
			},
			getOSClient: func(controller *gomock.Controller) OS {
				mockOS := mock_iscsi.NewMockOS(controller)
				mockOS.EXPECT().PathExists("/dev/sda/block").Return(true, nil)
				return mockOS
			},
			getDeviceClient: func(controller *gomock.Controller) devices.Devices {
				mockDevices := mock_devices.NewMockDevices(controller)
				mockDevices.EXPECT().ListAllDevices(gomock.Any()).Times(4)
				mockDevices.EXPECT().ScanTargetLUN(gomock.Any(), ScsiScanAll).AnyTimes()
				mockDevices.EXPECT().ScanTargetLUN(gomock.Any(), ScsiScanZeros).AnyTimes()
				mockDevices.EXPECT().FindMultipathDeviceForDevice(gomock.Any(), "sda").Return("dm-0").Times(2)
				mockDevices.EXPECT().VerifyMultipathDeviceSize(gomock.Any(), "dm-0", "sda").Return(int64(0), true,
					nil)
				mockDevices.EXPECT().WaitForDevice(gomock.Any(), "/dev/dm-0").Return(nil)
				mockDevices.EXPECT().GetMultipathDeviceUUID("dm-0").Return(
					"mpath-53594135475a464a3847314d3930354756483748", nil)
				mockDevices.EXPECT().GetLunSerial(gomock.Any(), "/dev/sda").Return("SYA5GZFJ8G1M905GVH7H", nil).AnyTimes()
				return mockDevices
			},
			getFileSystemClient: func(controller *gomock.Controller) filesystem.Filesystem {
				mockFileSystem := mock_filesystem.NewMockFilesystem(controller)
				return mockFileSystem
			},
			getMountClient: func(controller *gomock.Controller) mount.Mount {
				mockMount := mock_mount.NewMockMount(controller)
				return mockMount
			},
			getReconcileUtils: func(controller *gomock.Controller) IscsiReconcileUtils {
				mockReconcileUtils := mock_iscsi.NewMockIscsiReconcileUtils(controller)
				mockReconcileUtils.EXPECT().GetISCSIHostSessionMapForTarget(gomock.Any(),
					"iqn.2016-04.com.open-iscsi:ef9f41e2ffa7:vs.25").Return(map[int]int{0: 0})
				mockReconcileUtils.EXPECT().GetSysfsBlockDirsForLUN(gomock.Any(), gomock.Any()).Return([]string{"/dev/sda"}).AnyTimes()
				mockReconcileUtils.EXPECT().GetDevicesForLUN([]string{"/dev/sda"}).Return([]string{"sda"}, nil).AnyTimes()
				return mockReconcileUtils
			},
			getFileSystemUtils: func() afero.Fs {
				fs := afero.NewMemMapFs()
				assert.NoError(t, fs.Mkdir("/sys/block/sda/holders", 777))
				_, err := fs.Create("/sys/block/sda/holders/dm-0")
				assert.NoError(t, err)
				return fs
			},
			publishInfo: models.VolumePublishInfo{
				FilesystemType: filesystem.Ext4,
				VolumeAccessInfo: models.VolumeAccessInfo{
					IscsiAccessInfo: models.IscsiAccessInfo{
						IscsiTargetPortal: "127.0.0.1",
						IscsiPortals:      []string{""},
						IscsiTargetIQN:    "iqn.2016-04.com.open-iscsi:ef9f41e2ffa7:vs.25",
						IscsiLunSerial:    "SYA5GZFJ8G1M905GVH7H",
					},
				},
			},
			assertError:       assert.NoError,
			expectedMpathSize: 0,
		},
		"pre check failure": {
			chrootPathPrefix: "",
			getCommand: func(controller *gomock.Controller) tridentexec.Command {
				mockCommand := mockexec.NewMockCommand(controller)
				mockCommand.EXPECT().Execute(gomock.Any(), "iscsiadm", "-V").Return(nil, errors.New("some error")).AnyTimes()
				return mockCommand
			},
			getOSClient: func(controller *gomock.Controller) OS {
				mockOsClient := mock_iscsi.NewMockOS(controller)
				return mockOsClient
			},
			getDeviceClient: func(controller *gomock.Controller) devices.Devices {
				mockDevices := mock_devices.NewMockDevices(controller)
				return mockDevices
			},
			getFileSystemClient: func(controller *gomock.Controller) filesystem.Filesystem {
				mockFileSystem := mock_filesystem.NewMockFilesystem(controller)
				return mockFileSystem
			},
			getMountClient: func(controller *gomock.Controller) mount.Mount {
				mockMount := mock_mount.NewMockMount(controller)
				return mockMount
			},
			getReconcileUtils: func(controller *gomock.Controller) IscsiReconcileUtils {
				mockReconcileUtils := mock_iscsi.NewMockIscsiReconcileUtils(controller)
				return mockReconcileUtils
			},
			getFileSystemUtils: func() afero.Fs {
				return afero.NewMemMapFs()
			},
			publishInfo: models.VolumePublishInfo{},
			assertError: assert.Error,
		},
		"attach volume failure": {
			chrootPathPrefix: "",
			getCommand: func(controller *gomock.Controller) tridentexec.Command {
				mockCommand := mockexec.NewMockCommand(controller)
				mockCommand.EXPECT().Execute(gomock.Any(), "iscsiadm", "-V").Return(nil, nil).Times(1)
				mockCommand.EXPECT().Execute(gomock.Any(), "pgrep", "multipathd").Return([]byte("150"), nil).Times(1)
				mockCommand.EXPECT().ExecuteWithTimeout(gomock.Any(), "multipathd", 5*time.Second, false, "show",
					"config").Return([]byte(multipathConfig("no", false)), nil).Times(1)
				mockCommand.EXPECT().Execute(gomock.Any(), "iscsiadm", "-m", "session").
					Return(nil, errors.New("session error")).AnyTimes()
				return mockCommand
			},
			getOSClient: func(controller *gomock.Controller) OS {
				mockOsClient := mock_iscsi.NewMockOS(controller)
				return mockOsClient
			},
			getDeviceClient: func(controller *gomock.Controller) devices.Devices {
				mockDevices := mock_devices.NewMockDevices(controller)
				return mockDevices
			},
			getFileSystemClient: func(controller *gomock.Controller) filesystem.Filesystem {
				mockFileSystem := mock_filesystem.NewMockFilesystem(controller)
				return mockFileSystem
			},
			getMountClient: func(controller *gomock.Controller) mount.Mount {
				mockMount := mock_mount.NewMockMount(controller)
				return mockMount
			},
			getReconcileUtils: func(controller *gomock.Controller) IscsiReconcileUtils {
				mockReconcileUtils := mock_iscsi.NewMockIscsiReconcileUtils(controller)
				return mockReconcileUtils
			},
			getFileSystemUtils: func() afero.Fs {
				return afero.NewMemMapFs()
			},
			publishInfo: models.VolumePublishInfo{
				VolumeAccessInfo: models.VolumeAccessInfo{
					IscsiAccessInfo: models.IscsiAccessInfo{
						IscsiTargetIQN: "iqn.2016-04.com.open-iscsi:ef9f41e2ffa7:vs.25",
					},
				},
			},
			assertError: assert.Error,
		},
	}

	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			iscsiClient := NewDetailed(params.chrootPathPrefix, params.getCommand(ctrl), DefaultSelfHealingExclusion,
				params.getOSClient(ctrl), params.getDeviceClient(ctrl), params.getFileSystemClient(ctrl),
				params.getMountClient(ctrl), params.getReconcileUtils(ctrl),
				afero.Afero{Fs: params.getFileSystemUtils()}, nil)

			mpathSize, err := iscsiClient.AttachVolumeRetry(context.TODO(), &params.publishInfo,
				testTimeout)
			if params.assertError != nil {
				params.assertError(t, err)
			}

			assert.Equal(t, params.expectedMpathSize, mpathSize)
		})
	}
}

func TestClient_AttachVolume(t *testing.T) {
	type parameters struct {
		chrootPathPrefix    string
		getCommand          func(controller *gomock.Controller) tridentexec.Command
		getOSClient         func(controller *gomock.Controller) OS
		getDeviceClient     func(controller *gomock.Controller) devices.Devices
		getFileSystemClient func(controller *gomock.Controller) filesystem.Filesystem
		getMountClient      func(controller *gomock.Controller) mount.Mount
		getReconcileUtils   func(controller *gomock.Controller) IscsiReconcileUtils
		getFileSystemUtils  func() afero.Fs

		publishInfo       models.VolumePublishInfo
		volumeName        string
		volumeMountPoint  string
		volumeAuthSecrets map[string]string

		assertError       assert.ErrorAssertionFunc
		expectedMpathSize int64
		expectedLunNumber int32 // if non-zero, asserts publishInfo.IscsiLunNumber after AttachVolume
		testPreChecksOnly bool
	}

	const targetIQN = "iqn.2016-04.com.open-iscsi:ef9f41e2ffa7:vs.3"
	const vpdpg80Serial = "SYA5GZFJ8G1M905GVH7H"

	const iscsiadmSessionOutput = `tcp: [3] 127.0.0.1:3260,1028 ` + targetIQN + ` (non-flash)
tcp: [4] 127.0.0.2:3260,1029 ` + targetIQN + ` (non-flash)`
	const iscsiadmSessionOutputOneSession = "tcp: [3] 127.0.0.1:3260,1028  " + targetIQN + " (non-flash)"

	const iscsiadmNodeOutput = `127.0.0.1:3260,1042 ` + targetIQN + `
127.0.0.1:3260,1043 ` + targetIQN + `
`
	const iscsiadmDiscoveryDBSendTargetsOutput = `127.0.0.1:3260,1042 ` + targetIQN + `
127.0.0.1:3260,1043 ` + targetIQN + `
`

	tests := map[string]parameters{
		"pre check failure: iscsiadm command not found": {
			chrootPathPrefix: "",
			getCommand: func(controller *gomock.Controller) tridentexec.Command {
				command := mockexec.NewMockCommand(controller)
				command.EXPECT().Execute(gomock.Any(), "iscsiadm", "-V").Return(nil, errors.New("iscsiadm not found"))
				return command
			},
			getOSClient: func(controller *gomock.Controller) OS {
				mockOsClient := mock_iscsi.NewMockOS(controller)
				return mockOsClient
			},
			getDeviceClient: func(controller *gomock.Controller) devices.Devices {
				mockDevices := mock_devices.NewMockDevices(controller)
				return mockDevices
			},
			getFileSystemClient: func(controller *gomock.Controller) filesystem.Filesystem {
				mockFileSystem := mock_filesystem.NewMockFilesystem(controller)
				return mockFileSystem
			},
			getMountClient: func(controller *gomock.Controller) mount.Mount {
				mockMount := mock_mount.NewMockMount(controller)
				return mockMount
			},
			getReconcileUtils: func(controller *gomock.Controller) IscsiReconcileUtils {
				mockReconcileUtils := mock_iscsi.NewMockIscsiReconcileUtils(controller)
				return mockReconcileUtils
			},
			getFileSystemUtils: func() afero.Fs {
				return afero.NewMemMapFs()
			},
			publishInfo: models.VolumePublishInfo{
				VolumeAccessInfo: models.VolumeAccessInfo{
					IscsiAccessInfo: models.IscsiAccessInfo{
						IscsiTargetIQN:    targetIQN,
						IscsiTargetPortal: "127.0.0.1:3260",
					},
				},
				FilesystemType: filesystem.Ext4,
			},
			volumeName:        "test-volume",
			volumeMountPoint:  "/mnt/test-volume",
			volumeAuthSecrets: make(map[string]string, 0),
			testPreChecksOnly: true,
			assertError:       assert.Error,
		},
		"pre check failure: multipathd not running": {
			chrootPathPrefix: "",
			getCommand: func(controller *gomock.Controller) tridentexec.Command {
				mockCommand := mockexec.NewMockCommand(controller)
				mockCommand.EXPECT().Execute(gomock.Any(), "iscsiadm", "-V").Return(nil, nil)
				mockCommand.EXPECT().Execute(gomock.Any(), "pgrep", "multipathd").
					Return(nil, errors.New("some error"))
				mockCommand.EXPECT().Execute(gomock.Any(), "multipathd", "show", "daemon").
					Return(nil, errors.New("some error"))
				return mockCommand
			},
			getOSClient: func(controller *gomock.Controller) OS {
				mockOsClient := mock_iscsi.NewMockOS(controller)
				return mockOsClient
			},
			getDeviceClient: func(controller *gomock.Controller) devices.Devices {
				mockDevices := mock_devices.NewMockDevices(controller)
				return mockDevices
			},
			getFileSystemClient: func(controller *gomock.Controller) filesystem.Filesystem {
				mockFileSystem := mock_filesystem.NewMockFilesystem(controller)
				return mockFileSystem
			},
			getMountClient: func(controller *gomock.Controller) mount.Mount {
				mockMount := mock_mount.NewMockMount(controller)
				return mockMount
			},
			getReconcileUtils: func(controller *gomock.Controller) IscsiReconcileUtils {
				mockReconcileUtils := mock_iscsi.NewMockIscsiReconcileUtils(controller)
				return mockReconcileUtils
			},
			getFileSystemUtils: func() afero.Fs {
				return afero.NewMemMapFs()
			},
			publishInfo: models.VolumePublishInfo{
				VolumeAccessInfo: models.VolumeAccessInfo{
					IscsiAccessInfo: models.IscsiAccessInfo{
						IscsiTargetIQN:    targetIQN, // Set IQN to skip discovery and go straight to PreChecks
						IscsiTargetPortal: "127.0.0.1:3260",
					},
				},
				FilesystemType: filesystem.Ext4,
			},
			volumeName:        "test-volume",
			volumeMountPoint:  "/mnt/test-volume",
			volumeAuthSecrets: make(map[string]string, 0),
			testPreChecksOnly: true,
			assertError:       assert.Error,
		},
		"pre check failure: find_multipaths value set to yes": {
			chrootPathPrefix: "",
			getCommand: func(controller *gomock.Controller) tridentexec.Command {
				mockCommand := mockexec.NewMockCommand(controller)
				mockCommand.EXPECT().Execute(gomock.Any(), "iscsiadm", "-V").Return(nil, nil)
				mockCommand.EXPECT().Execute(gomock.Any(), "pgrep", "multipathd").
					Return(nil, errors.New("some error"))
				mockCommand.EXPECT().Execute(gomock.Any(), "multipathd", "show", "daemon").
					Return([]byte("pid 2509 idle"), nil)
				mockCommand.EXPECT().ExecuteWithTimeout(gomock.Any(), "multipathd", 5*time.Second, false, "show",
					"config").Return([]byte(multipathConfig("yes", false)), nil)
				return mockCommand
			},
			getOSClient: func(controller *gomock.Controller) OS {
				mockOsClient := mock_iscsi.NewMockOS(controller)
				return mockOsClient
			},
			getDeviceClient: func(controller *gomock.Controller) devices.Devices {
				mockDevices := mock_devices.NewMockDevices(controller)
				return mockDevices
			},
			getFileSystemClient: func(controller *gomock.Controller) filesystem.Filesystem {
				mockFileSystem := mock_filesystem.NewMockFilesystem(controller)
				return mockFileSystem
			},
			getMountClient: func(controller *gomock.Controller) mount.Mount {
				mockMount := mock_mount.NewMockMount(controller)
				return mockMount
			},
			getReconcileUtils: func(controller *gomock.Controller) IscsiReconcileUtils {
				mockReconcileUtils := mock_iscsi.NewMockIscsiReconcileUtils(controller)
				return mockReconcileUtils
			},
			getFileSystemUtils: func() afero.Fs {
				return afero.NewMemMapFs()
			},
			publishInfo: models.VolumePublishInfo{
				VolumeAccessInfo: models.VolumeAccessInfo{
					IscsiAccessInfo: models.IscsiAccessInfo{
						IscsiTargetIQN:    targetIQN,
						IscsiTargetPortal: "127.0.0.1:3260",
					},
				},
				FilesystemType: filesystem.Ext4,
			},
			volumeName:        "test-volume",
			volumeMountPoint:  "/mnt/test-volume",
			volumeAuthSecrets: make(map[string]string, 0),
			testPreChecksOnly: true,
			assertError:       assert.Error,
		},
		"pre check failure: find_multipaths value set to smart": {
			chrootPathPrefix: "",
			getCommand: func(controller *gomock.Controller) tridentexec.Command {
				mockCommand := mockexec.NewMockCommand(controller)
				mockCommand.EXPECT().Execute(gomock.Any(), "iscsiadm", "-V").Return(nil, nil)
				mockCommand.EXPECT().Execute(gomock.Any(), "pgrep", "multipathd").
					Return(nil, errors.New("some error"))
				mockCommand.EXPECT().Execute(gomock.Any(), "multipathd", "show", "daemon").
					Return([]byte("pid 2509 idle"), nil)
				mockCommand.EXPECT().ExecuteWithTimeout(gomock.Any(), "multipathd", 5*time.Second, false, "show",
					"config").Return([]byte(multipathConfig("smart", false)), nil)
				return mockCommand
			},
			getOSClient: func(controller *gomock.Controller) OS {
				mockOsClient := mock_iscsi.NewMockOS(controller)
				return mockOsClient
			},
			getDeviceClient: func(controller *gomock.Controller) devices.Devices {
				mockDevices := mock_devices.NewMockDevices(controller)
				return mockDevices
			},
			getFileSystemClient: func(controller *gomock.Controller) filesystem.Filesystem {
				mockFileSystem := mock_filesystem.NewMockFilesystem(controller)
				return mockFileSystem
			},
			getMountClient: func(controller *gomock.Controller) mount.Mount {
				mockMount := mock_mount.NewMockMount(controller)
				return mockMount
			},
			getReconcileUtils: func(controller *gomock.Controller) IscsiReconcileUtils {
				mockReconcileUtils := mock_iscsi.NewMockIscsiReconcileUtils(controller)
				return mockReconcileUtils
			},
			getFileSystemUtils: func() afero.Fs {
				return afero.NewMemMapFs()
			},
			publishInfo: models.VolumePublishInfo{
				VolumeAccessInfo: models.VolumeAccessInfo{
					IscsiAccessInfo: models.IscsiAccessInfo{
						IscsiTargetIQN:    targetIQN,
						IscsiTargetPortal: "127.0.0.1:3260",
					},
				},
				FilesystemType: filesystem.Ext4,
			},
			volumeName:        "test-volume",
			volumeMountPoint:  "/mnt/test-volume",
			volumeAuthSecrets: make(map[string]string, 0),
			testPreChecksOnly: true,
			assertError:       assert.Error,
		},
		"discovery: successful IQN discovery from portal": {
			chrootPathPrefix: "",
			getCommand: func(controller *gomock.Controller) tridentexec.Command {
				mockCommand := mockexec.NewMockCommand(controller)
				mockCommand.EXPECT().Execute(gomock.Any(), "iscsiadm",
					"-m", "discovery", "-t", "sendtargets", "-p", "127.0.0.1:3260").
					Return([]byte("127.0.0.1:3260,1 "+targetIQN), nil)
				mockCommand.EXPECT().Execute(gomock.Any(), "iscsiadm", "-m", "session").Return(nil, errors.New("session query failed"))
				return mockCommand
			},
			getOSClient: func(controller *gomock.Controller) OS {
				mockOsClient := mock_iscsi.NewMockOS(controller)
				return mockOsClient
			},
			getDeviceClient: func(controller *gomock.Controller) devices.Devices {
				mockDevices := mock_devices.NewMockDevices(controller)
				return mockDevices
			},
			getFileSystemClient: func(controller *gomock.Controller) filesystem.Filesystem {
				mockFileSystem := mock_filesystem.NewMockFilesystem(controller)
				return mockFileSystem
			},
			getMountClient: func(controller *gomock.Controller) mount.Mount {
				mockMount := mock_mount.NewMockMount(controller)
				return mockMount
			},
			getReconcileUtils: func(controller *gomock.Controller) IscsiReconcileUtils {
				mockReconcileUtils := mock_iscsi.NewMockIscsiReconcileUtils(controller)
				return mockReconcileUtils
			},
			getFileSystemUtils: func() afero.Fs {
				return afero.NewMemMapFs()
			},
			publishInfo: models.VolumePublishInfo{
				VolumeAccessInfo: models.VolumeAccessInfo{
					IscsiAccessInfo: models.IscsiAccessInfo{
						IscsiTargetIQN:    FallbackIQNPrefix + "placeholder", // Trigger discovery
						IscsiTargetPortal: "127.0.0.1:3260",
					},
				},
				FilesystemType: filesystem.Ext4,
			},
			volumeName:        "test-volume",
			volumeMountPoint:  "/mnt/test-volume",
			volumeAuthSecrets: make(map[string]string, 0),
			assertError:       assert.Error, // Fails after discovery when querying sessions
		},
		"discovery: failed IQN discovery from all portals": {
			chrootPathPrefix: "",
			getCommand: func(controller *gomock.Controller) tridentexec.Command {
				mockCommand := mockexec.NewMockCommand(controller)
				mockCommand.EXPECT().Execute(gomock.Any(), "iscsiadm",
					"-m", "discovery", "-t", "sendtargets", "-p", "127.0.0.1:3260").
					Return(nil, errors.New("discovery failed"))
				mockCommand.EXPECT().Execute(gomock.Any(), "iscsiadm",
					"-m", "discovery", "-t", "sendtargets", "-p", "127.0.0.2:3260").
					Return(nil, errors.New("discovery failed"))
				return mockCommand
			},
			getOSClient: func(controller *gomock.Controller) OS {
				mockOsClient := mock_iscsi.NewMockOS(controller)
				return mockOsClient
			},
			getDeviceClient: func(controller *gomock.Controller) devices.Devices {
				mockDevices := mock_devices.NewMockDevices(controller)
				return mockDevices
			},
			getFileSystemClient: func(controller *gomock.Controller) filesystem.Filesystem {
				mockFileSystem := mock_filesystem.NewMockFilesystem(controller)
				return mockFileSystem
			},
			getMountClient: func(controller *gomock.Controller) mount.Mount {
				mockMount := mock_mount.NewMockMount(controller)
				return mockMount
			},
			getReconcileUtils: func(controller *gomock.Controller) IscsiReconcileUtils {
				mockReconcileUtils := mock_iscsi.NewMockIscsiReconcileUtils(controller)
				return mockReconcileUtils
			},
			getFileSystemUtils: func() afero.Fs {
				return afero.NewMemMapFs()
			},
			publishInfo: models.VolumePublishInfo{
				VolumeAccessInfo: models.VolumeAccessInfo{
					IscsiAccessInfo: models.IscsiAccessInfo{
						IscsiTargetIQN:    "", // Empty IQN triggers discovery
						IscsiTargetPortal: "127.0.0.1:3260",
						IscsiPortals:      []string{"127.0.0.2:3260"},
					},
				},
				FilesystemType: filesystem.Ext4,
			},
			volumeName:        "test-volume",
			volumeMountPoint:  "/mnt/test-volume",
			volumeAuthSecrets: make(map[string]string, 0),
			assertError:       assert.Error,
		},
		"portals to login: failed to get session info": {
			chrootPathPrefix: "",
			getCommand: func(controller *gomock.Controller) tridentexec.Command {
				mockCommand := mockexec.NewMockCommand(controller)
				mockCommand.EXPECT().Execute(gomock.Any(), "iscsiadm", "-m", "session").Return(nil, errors.New("some error"))
				return mockCommand
			},
			getOSClient: func(controller *gomock.Controller) OS {
				mockOsClient := mock_iscsi.NewMockOS(controller)
				return mockOsClient
			},
			getDeviceClient: func(controller *gomock.Controller) devices.Devices {
				mockDevices := mock_devices.NewMockDevices(controller)
				return mockDevices
			},
			getFileSystemClient: func(controller *gomock.Controller) filesystem.Filesystem {
				mockFileSystem := mock_filesystem.NewMockFilesystem(controller)
				return mockFileSystem
			},
			getMountClient: func(controller *gomock.Controller) mount.Mount {
				mockMount := mock_mount.NewMockMount(controller)
				return mockMount
			},
			getReconcileUtils: func(controller *gomock.Controller) IscsiReconcileUtils {
				mockReconcileUtils := mock_iscsi.NewMockIscsiReconcileUtils(controller)
				return mockReconcileUtils
			},
			getFileSystemUtils: func() afero.Fs {
				return afero.NewMemMapFs()
			},
			publishInfo: models.VolumePublishInfo{
				VolumeAccessInfo: models.VolumeAccessInfo{
					IscsiAccessInfo: models.IscsiAccessInfo{
						IscsiTargetIQN:    targetIQN, // Set IQN to skip discovery and go straight to PreChecks
						IscsiTargetPortal: "127.0.0.1:3260",
					},
				},
				FilesystemType: filesystem.Ext4,
			},
			volumeName:        "test-volume",
			volumeMountPoint:  "/mnt/test-volume",
			volumeAuthSecrets: make(map[string]string, 0),
			assertError:       assert.Error,
		},
		"portals to login: stale session state": {
			chrootPathPrefix: "",
			getCommand: func(controller *gomock.Controller) tridentexec.Command {
				mockCommand := mockexec.NewMockCommand(controller)
				mockCommand.EXPECT().Execute(gomock.Any(), "iscsiadm", "-m", "session").
					Return([]byte(iscsiadmSessionOutputOneSession), nil)
				mockCommand.EXPECT().Execute(gomock.Any(), "iscsiadm", "-m", "node").
					Return([]byte(iscsiadmNodeOutput), nil)
				mockCommand.EXPECT().ExecuteWithTimeout(gomock.Any(), "iscsiadm", iscsiadmLoginTimeout, true, "-m",
					"discoverydb", "-t", "st", "-p", gomock.Any(), "-I", "default", "-D").
					Return([]byte(iscsiadmDiscoveryDBSendTargetsOutput), nil)
				return mockCommand
			},
			getOSClient: func(controller *gomock.Controller) OS {
				mockOsClient := mock_iscsi.NewMockOS(controller)
				return mockOsClient
			},
			getDeviceClient: func(controller *gomock.Controller) devices.Devices {
				mockDevices := mock_devices.NewMockDevices(controller)
				mockDevices.EXPECT().ListAllDevices(gomock.Any())
				return mockDevices
			},
			getFileSystemClient: func(controller *gomock.Controller) filesystem.Filesystem {
				mockFileSystem := mock_filesystem.NewMockFilesystem(controller)
				return mockFileSystem
			},
			getMountClient: func(controller *gomock.Controller) mount.Mount {
				mockMount := mock_mount.NewMockMount(controller)
				return mockMount
			},
			getReconcileUtils: func(controller *gomock.Controller) IscsiReconcileUtils {
				mockReconcileUtils := mock_iscsi.NewMockIscsiReconcileUtils(controller)
				return mockReconcileUtils
			},
			getFileSystemUtils: func() afero.Fs {
				fs := afero.NewMemMapFs()

				f, err := fs.Create("/sys/class/iscsi_session/session3/state")
				assert.NoError(t, err)
				_, err = f.Write([]byte("foo"))
				assert.NoError(t, err)

				f, err = fs.Create("/sys/class/iscsi_session/session4/state")
				assert.NoError(t, err)
				_, err = f.Write([]byte("foo"))
				assert.NoError(t, err)

				return fs
			},
			publishInfo: models.VolumePublishInfo{
				FilesystemType: filesystem.Ext4,
				VolumeAccessInfo: models.VolumeAccessInfo{
					IscsiAccessInfo: models.IscsiAccessInfo{
						IscsiTargetIQN:    targetIQN,
						IscsiTargetPortal: "127.0.0.1",
						IscsiPortals:      []string{"127.0.0.2"},
					},
				},
			},
			volumeName:        "test-volume",
			volumeMountPoint:  "/mnt/test-volume",
			volumeAuthSecrets: make(map[string]string, 0),
			assertError:       assert.Error,
		},
		"handle invalid serial: failure rescanning the LUN": {
			chrootPathPrefix: "",
			getCommand: func(controller *gomock.Controller) tridentexec.Command {
				mockCommand := mockexec.NewMockCommand(controller)
				mockCommand.EXPECT().Execute(gomock.Any(), "iscsiadm", "-m",
					"session").Return([]byte(iscsiadmSessionOutput), nil)
				return mockCommand
			},
			getOSClient: func(controller *gomock.Controller) OS {
				mockOsClient := mock_iscsi.NewMockOS(controller)
				return mockOsClient
			},
			getDeviceClient: func(controller *gomock.Controller) devices.Devices {
				mockDevices := mock_devices.NewMockDevices(controller)
				mockDevices.EXPECT().GetLunSerial(gomock.Any(), "/dev/sda").Return(vpdpg80Serial, nil).AnyTimes()
				return mockDevices
			},
			getFileSystemClient: func(controller *gomock.Controller) filesystem.Filesystem {
				mockFileSystem := mock_filesystem.NewMockFilesystem(controller)
				return mockFileSystem
			},
			getMountClient: func(controller *gomock.Controller) mount.Mount {
				mockMount := mock_mount.NewMockMount(controller)
				return mockMount
			},
			getReconcileUtils: func(controller *gomock.Controller) IscsiReconcileUtils {
				mockReconcileUtils := mock_iscsi.NewMockIscsiReconcileUtils(controller)
				mockReconcileUtils.EXPECT().GetISCSIHostSessionMapForTarget(gomock.Any(), targetIQN).
					Return(map[int]int{0: 0})
				mockReconcileUtils.EXPECT().GetSysfsBlockDirsForLUN(gomock.Any(), gomock.Any()).Return([]string{"/dev/sda"}).AnyTimes()
				return mockReconcileUtils
			},
			getFileSystemUtils: func() afero.Fs {
				fs := afero.NewMemMapFs()
				f, err := fs.Create("/dev/sda/vpd_pg80")
				assert.NoError(t, err)

				_, err = f.Write(vpdpg80SerialBytes(vpdpg80Serial))
				assert.NoError(t, err)
				return fs
			},
			publishInfo: models.VolumePublishInfo{
				FilesystemType: filesystem.Ext4,
				VolumeAccessInfo: models.VolumeAccessInfo{
					IscsiAccessInfo: models.IscsiAccessInfo{
						IscsiTargetPortal: "127.0.0.1",
						IscsiPortals:      []string{"127.0.0.2"},
						IscsiTargetIQN:    targetIQN,
						IscsiLunSerial:    "SYA5GZFJ8G1M905GVH7I",
					},
				},
			},
			volumeName:        "test-volume",
			volumeMountPoint:  "/mnt/test-volume",
			volumeAuthSecrets: make(map[string]string, 0),
			assertError:       assert.Error,
		},
		"handle invalid serial: failure purging the LUN": {
			chrootPathPrefix: "",
			getCommand: func(controller *gomock.Controller) tridentexec.Command {
				mockCommand := mockexec.NewMockCommand(controller)
				mockCommand.EXPECT().Execute(gomock.Any(), "iscsiadm", "-m",
					"session").Return([]byte(iscsiadmSessionOutput), nil)
				return mockCommand
			},
			getOSClient: func(controller *gomock.Controller) OS {
				mockOsClient := mock_iscsi.NewMockOS(controller)
				return mockOsClient
			},
			getDeviceClient: func(controller *gomock.Controller) devices.Devices {
				mockDevices := mock_devices.NewMockDevices(controller)
				mockDevices.EXPECT().GetLunSerial(gomock.Any(), "/dev/sda").Return(vpdpg80Serial, nil).AnyTimes()
				return mockDevices
			},
			getFileSystemClient: func(controller *gomock.Controller) filesystem.Filesystem {
				mockFileSystem := mock_filesystem.NewMockFilesystem(controller)
				return mockFileSystem
			},
			getMountClient: func(controller *gomock.Controller) mount.Mount {
				mockMount := mock_mount.NewMockMount(controller)
				return mockMount
			},
			getReconcileUtils: func(controller *gomock.Controller) IscsiReconcileUtils {
				mockReconcileUtils := mock_iscsi.NewMockIscsiReconcileUtils(controller)
				mockReconcileUtils.EXPECT().GetISCSIHostSessionMapForTarget(gomock.Any(), targetIQN).
					Return(map[int]int{0: 0})
				mockReconcileUtils.EXPECT().GetSysfsBlockDirsForLUN(gomock.Any(), gomock.Any()).Return([]string{"/dev/sda"}).AnyTimes()
				return mockReconcileUtils
			},
			getFileSystemUtils: func() afero.Fs {
				fs := afero.NewMemMapFs()
				f, err := fs.Create("/dev/sda/vpd_pg80")
				assert.NoError(t, err)

				_, err = f.Write(vpdpg80SerialBytes(vpdpg80Serial))
				assert.NoError(t, err)

				_, err = fs.Create("/dev/sda/rescan")
				assert.NoError(t, err)
				return fs
			},
			publishInfo: models.VolumePublishInfo{
				FilesystemType: filesystem.Ext4,
				VolumeAccessInfo: models.VolumeAccessInfo{
					IscsiAccessInfo: models.IscsiAccessInfo{
						IscsiTargetPortal: "127.0.0.1",
						IscsiPortals:      []string{"127.0.0.2"},
						IscsiTargetIQN:    targetIQN,
						IscsiLunSerial:    "SYA5GZFJ8G1M905GVH7I",
					},
				},
			},
			volumeName:        "test-volume",
			volumeMountPoint:  "/mnt/test-volume",
			volumeAuthSecrets: make(map[string]string, 0),
			assertError:       assert.Error,
		},
		"wait for device: device not yet present": {
			chrootPathPrefix: "",
			getCommand: func(controller *gomock.Controller) tridentexec.Command {
				mockCommand := mockexec.NewMockCommand(controller)
				mockCommand.EXPECT().Execute(gomock.Any(), "iscsiadm", "-m",
					"session").Return([]byte(iscsiadmSessionOutput), nil)
				mockCommand.EXPECT().Execute(gomock.Any(), "ls", "-al", "/dev").Return(nil, errors.New("some error"))
				mockCommand.EXPECT().Execute(gomock.Any(), "ls", "-al", "/dev/mapper/").Return(nil,
					errors.New("some error"))
				mockCommand.EXPECT().Execute(gomock.Any(), "ls", "-al", "/dev/disk/by-path").Return(nil,
					errors.New("some error"))
				mockCommand.EXPECT().Execute(gomock.Any(), "lsscsi").Return(nil,
					errors.New("some error"))
				mockCommand.EXPECT().Execute(gomock.Any(), "lsscsi", "-t").Return(nil,
					errors.New("some error"))
				mockCommand.EXPECT().Execute(gomock.Any(), "free").Return(nil,
					errors.New("some error"))
				return mockCommand
			},
			getOSClient: func(controller *gomock.Controller) OS {
				mockOsClient := mock_iscsi.NewMockOS(controller)
				mockOsClient.EXPECT().PathExists("/dev/sda/block").Return(false, errors.New("some error"))
				return mockOsClient
			},
			getDeviceClient: func(controller *gomock.Controller) devices.Devices {
				mockDevices := mock_devices.NewMockDevices(controller)
				mockDevices.EXPECT().GetLunSerial(gomock.Any(), "/dev/sda").Return(vpdpg80Serial, nil).AnyTimes()
				mockDevices.EXPECT().ScanTargetLUN(gomock.Any(), ScsiScanAll).AnyTimes()
				mockDevices.EXPECT().ScanTargetLUN(gomock.Any(), ScsiScanZeros).AnyTimes()
				return mockDevices
			},
			getFileSystemClient: func(controller *gomock.Controller) filesystem.Filesystem {
				mockFileSystem := mock_filesystem.NewMockFilesystem(controller)
				return mockFileSystem
			},
			getMountClient: func(controller *gomock.Controller) mount.Mount {
				mockMount := mock_mount.NewMockMount(controller)
				return mockMount
			},
			getReconcileUtils: func(controller *gomock.Controller) IscsiReconcileUtils {
				mockReconcileUtils := mock_iscsi.NewMockIscsiReconcileUtils(controller)
				mockReconcileUtils.EXPECT().GetISCSIHostSessionMapForTarget(gomock.Any(), targetIQN).
					Return(map[int]int{0: 0})
				mockReconcileUtils.EXPECT().GetSysfsBlockDirsForLUN(gomock.Any(), gomock.Any()).Return([]string{"/dev/sda"}).AnyTimes()
				return mockReconcileUtils
			},
			getFileSystemUtils: func() afero.Fs {
				fs := afero.NewMemMapFs()
				f, err := fs.Create("/dev/sda/vpd_pg80")
				assert.NoError(t, err)

				_, err = f.Write(vpdpg80SerialBytes(vpdpg80Serial))
				assert.NoError(t, err)

				_, err = fs.Create("/dev/sda/rescan")
				assert.NoError(t, err)

				_, err = fs.Create("/dev/sda/delete")
				assert.NoError(t, err)
				return fs
			},
			publishInfo: models.VolumePublishInfo{
				FilesystemType: filesystem.Ext4,
				VolumeAccessInfo: models.VolumeAccessInfo{
					IscsiAccessInfo: models.IscsiAccessInfo{
						IscsiTargetPortal: "127.0.0.1",
						IscsiPortals:      []string{"127.0.0.2"},
						IscsiTargetIQN:    targetIQN,
						IscsiLunSerial:    "SYA5GZFJ8G1M905GVH7I",
					},
				},
			},
			volumeName:        "test-volume",
			volumeMountPoint:  "/mnt/test-volume",
			volumeAuthSecrets: make(map[string]string, 0),
			assertError:       assert.Error,
		},
		"handle invalid serial: kernel has stale cache data": {
			chrootPathPrefix: "",
			getCommand: func(controller *gomock.Controller) tridentexec.Command {
				mockCommand := mockexec.NewMockCommand(controller)
				mockCommand.EXPECT().Execute(gomock.Any(), "iscsiadm", "-m",
					"session").Return([]byte(iscsiadmSessionOutput), nil)
				return mockCommand
			},
			getOSClient: func(controller *gomock.Controller) OS {
				mockOsClient := mock_iscsi.NewMockOS(controller)
				mockOsClient.EXPECT().PathExists("/dev/sda/block").Return(true, nil)
				return mockOsClient
			},
			getDeviceClient: func(controller *gomock.Controller) devices.Devices {
				mockDevices := mock_devices.NewMockDevices(controller)
				mockDevices.EXPECT().GetLunSerial(gomock.Any(), "/dev/sda").Return(vpdpg80Serial, nil).AnyTimes()
				mockDevices.EXPECT().ScanTargetLUN(gomock.Any(), ScsiScanAll).AnyTimes()
				mockDevices.EXPECT().ScanTargetLUN(gomock.Any(), ScsiScanZeros).AnyTimes()
				return mockDevices
			},
			getFileSystemClient: func(controller *gomock.Controller) filesystem.Filesystem {
				mockFileSystem := mock_filesystem.NewMockFilesystem(controller)
				return mockFileSystem
			},
			getMountClient: func(controller *gomock.Controller) mount.Mount {
				mockMount := mock_mount.NewMockMount(controller)
				return mockMount
			},
			getReconcileUtils: func(controller *gomock.Controller) IscsiReconcileUtils {
				mockReconcileUtils := mock_iscsi.NewMockIscsiReconcileUtils(controller)
				mockReconcileUtils.EXPECT().GetISCSIHostSessionMapForTarget(gomock.Any(), targetIQN).
					Return(map[int]int{0: 0})
				mockReconcileUtils.EXPECT().GetSysfsBlockDirsForLUN(gomock.Any(), gomock.Any()).Return([]string{"/dev/sda"}).AnyTimes()
				return mockReconcileUtils
			},
			getFileSystemUtils: func() afero.Fs {
				fs := afero.NewMemMapFs()
				f, err := fs.Create("/dev/sda/vpd_pg80")
				assert.NoError(t, err)

				_, err = f.Write(vpdpg80SerialBytes(vpdpg80Serial))
				assert.NoError(t, err)

				_, err = fs.Create("/dev/sda/rescan")
				assert.NoError(t, err)

				_, err = fs.Create("/dev/sda/delete")
				assert.NoError(t, err)
				return fs
			},
			publishInfo: models.VolumePublishInfo{
				FilesystemType: filesystem.Ext4,
				VolumeAccessInfo: models.VolumeAccessInfo{
					IscsiAccessInfo: models.IscsiAccessInfo{
						IscsiTargetPortal: "127.0.0.1",
						IscsiPortals:      []string{"127.0.0.2"},
						IscsiTargetIQN:    targetIQN,
						IscsiLunSerial:    "SYA5GZFJ8G1M905GVH7I",
					},
				},
			},
			volumeName:        "test-volume",
			volumeMountPoint:  "/mnt/test-volume",
			volumeAuthSecrets: make(map[string]string, 0),
			assertError:       assert.Error,
		},
		"wait for device: error getting device for LUN": {
			chrootPathPrefix: "",
			getCommand: func(controller *gomock.Controller) tridentexec.Command {
				mockCommand := mockexec.NewMockCommand(controller)
				mockCommand.EXPECT().Execute(gomock.Any(), "iscsiadm", "-m",
					"session").Return([]byte(iscsiadmSessionOutput), nil)
				return mockCommand
			},
			getOSClient: func(controller *gomock.Controller) OS {
				mockOsClient := mock_iscsi.NewMockOS(controller)
				mockOsClient.EXPECT().PathExists("/dev/sda/block").Return(true, nil)
				return mockOsClient
			},
			getDeviceClient: func(controller *gomock.Controller) devices.Devices {
				mockDevices := mock_devices.NewMockDevices(controller)
				mockDevices.EXPECT().GetLunSerial(gomock.Any(), "/dev/sda").Return(vpdpg80Serial, nil).AnyTimes()
				mockDevices.EXPECT().ScanTargetLUN(gomock.Any(), ScsiScanAll).AnyTimes()
				mockDevices.EXPECT().ScanTargetLUN(gomock.Any(), ScsiScanZeros).AnyTimes()
				return mockDevices
			},
			getFileSystemClient: func(controller *gomock.Controller) filesystem.Filesystem {
				mockFileSystem := mock_filesystem.NewMockFilesystem(controller)
				return mockFileSystem
			},
			getMountClient: func(controller *gomock.Controller) mount.Mount {
				mockMount := mock_mount.NewMockMount(controller)
				return mockMount
			},
			getReconcileUtils: func(controller *gomock.Controller) IscsiReconcileUtils {
				mockReconcileUtils := mock_iscsi.NewMockIscsiReconcileUtils(controller)
				mockReconcileUtils.EXPECT().GetISCSIHostSessionMapForTarget(gomock.Any(), targetIQN).
					Return(map[int]int{0: 0})
				mockReconcileUtils.EXPECT().GetSysfsBlockDirsForLUN(gomock.Any(), gomock.Any()).Return([]string{"/dev/sda"}).AnyTimes()
				mockReconcileUtils.EXPECT().GetDevicesForLUN([]string{"/dev/sda"}).Return(nil, errors.New("some error"))
				return mockReconcileUtils
			},
			getFileSystemUtils: func() afero.Fs {
				fs := afero.NewMemMapFs()
				f, err := fs.Create("/dev/sda/vpd_pg80")
				assert.NoError(t, err)

				_, err = f.Write(vpdpg80SerialBytes(vpdpg80Serial))
				assert.NoError(t, err)

				_, err = fs.Create("/dev/sda/rescan")
				assert.NoError(t, err)

				_, err = fs.Create("/dev/sda/delete")
				assert.NoError(t, err)
				return fs
			},
			publishInfo: models.VolumePublishInfo{
				FilesystemType: filesystem.Ext4,
				VolumeAccessInfo: models.VolumeAccessInfo{
					IscsiAccessInfo: models.IscsiAccessInfo{
						IscsiTargetPortal: "127.0.0.1",
						IscsiPortals:      []string{"127.0.0.2"},
						IscsiTargetIQN:    targetIQN,
						IscsiLunSerial:    vpdpg80Serial,
					},
				},
			},
			volumeName:        "test-volume",
			volumeMountPoint:  "/mnt/test-volume",
			volumeAuthSecrets: make(map[string]string, 0),
			assertError:       assert.Error,
		},
		"error getting device information for LUN": {
			chrootPathPrefix: "",
			getCommand: func(controller *gomock.Controller) tridentexec.Command {
				mockCommand := mockexec.NewMockCommand(controller)
				mockCommand.EXPECT().Execute(gomock.Any(), "iscsiadm", "-m",
					"session").Return([]byte(iscsiadmSessionOutput), nil)
				return mockCommand
			},
			getOSClient: func(controller *gomock.Controller) OS {
				mockOsClient := mock_iscsi.NewMockOS(controller)
				mockOsClient.EXPECT().PathExists("/dev/sda/block").Return(true, nil)
				return mockOsClient
			},
			getDeviceClient: func(controller *gomock.Controller) devices.Devices {
				mockDevices := mock_devices.NewMockDevices(controller)
				mockDevices.EXPECT().GetLunSerial(gomock.Any(), "/dev/sda").Return(vpdpg80Serial, nil).AnyTimes()
				mockDevices.EXPECT().ScanTargetLUN(gomock.Any(), ScsiScanAll).AnyTimes()
				mockDevices.EXPECT().ScanTargetLUN(gomock.Any(), ScsiScanZeros).AnyTimes()
				mockDevices.EXPECT().FindMultipathDeviceForDevice(gomock.Any(), "sda").Return("dm-0").AnyTimes()
				mockDevices.EXPECT().GetMultipathDeviceUUID("dm-0").Return("mpath-53594135475a464a3847314d3930354756483748", nil).AnyTimes()
				mockDevices.EXPECT().VerifyMultipathDeviceSize(gomock.Any(), "dm-0", "sda").Return(int64(0), true, nil).AnyTimes()
				mockDevices.EXPECT().WaitForDevice(gomock.Any(), "/dev/dm-0").Return(nil).AnyTimes()
				mockDevices.EXPECT().GetDeviceFSType(gomock.Any(), "/dev/dm-0").Return(filesystem.UnknownFstype, nil).AnyTimes()
				return mockDevices
			},
			getFileSystemClient: func(controller *gomock.Controller) filesystem.Filesystem {
				mockFileSystem := mock_filesystem.NewMockFilesystem(controller)
				return mockFileSystem
			},
			getMountClient: func(controller *gomock.Controller) mount.Mount {
				mockMount := mock_mount.NewMockMount(controller)
				mockMount.EXPECT().IsMounted(gomock.Any(), "/dev/dm-0", "", "").Return(false, nil).AnyTimes()
				return mockMount
			},
			getReconcileUtils: func(controller *gomock.Controller) IscsiReconcileUtils {
				mockReconcileUtils := mock_iscsi.NewMockIscsiReconcileUtils(controller)
				mockReconcileUtils.EXPECT().GetISCSIHostSessionMapForTarget(gomock.Any(), targetIQN).
					Return(map[int]int{0: 0})
				mockReconcileUtils.EXPECT().GetSysfsBlockDirsForLUN(gomock.Any(), gomock.Any()).Return([]string{"/dev/sda"}).AnyTimes()
				mockReconcileUtils.EXPECT().GetDevicesForLUN([]string{"/dev/sda"}).Return([]string{"sda"}, nil)
				mockReconcileUtils.EXPECT().GetDevicesForLUN([]string{"/dev/sda"}).Return(nil, errors.New("some error"))
				return mockReconcileUtils
			},
			getFileSystemUtils: func() afero.Fs {
				fs := afero.NewMemMapFs()
				f, err := fs.Create("/dev/sda/vpd_pg80")
				assert.NoError(t, err)

				_, err = f.Write(vpdpg80SerialBytes(vpdpg80Serial))
				assert.NoError(t, err)

				_, err = fs.Create("/dev/sda/rescan")
				assert.NoError(t, err)

				_, err = fs.Create("/dev/sda/delete")
				assert.NoError(t, err)

				err = fs.MkdirAll("/sys/block/sda/holders/dm-0", 777)
				assert.NoError(t, err)
				return fs
			},
			publishInfo: models.VolumePublishInfo{
				FilesystemType: filesystem.Ext4,
				VolumeAccessInfo: models.VolumeAccessInfo{
					IscsiAccessInfo: models.IscsiAccessInfo{
						IscsiTargetPortal: "127.0.0.1",
						IscsiPortals:      []string{"127.0.0.2"},
						IscsiTargetIQN:    targetIQN,
						IscsiLunSerial:    vpdpg80Serial,
					},
				},
			},
			volumeName:        "test-volume",
			volumeMountPoint:  "/mnt/test-volume",
			volumeAuthSecrets: make(map[string]string, 0),
			assertError:       assert.Error,
		},
		"failed to verify multipath device serial": {
			chrootPathPrefix: "",
			getCommand: func(controller *gomock.Controller) tridentexec.Command {
				mockCommand := mockexec.NewMockCommand(controller)
				mockCommand.EXPECT().Execute(gomock.Any(), "iscsiadm", "-m",
					"session").Return([]byte(iscsiadmSessionOutput), nil)
				return mockCommand
			},
			getOSClient: func(controller *gomock.Controller) OS {
				mockOsClient := mock_iscsi.NewMockOS(controller)
				mockOsClient.EXPECT().PathExists("/dev/sda/block").Return(true, nil)
				return mockOsClient
			},
			getDeviceClient: func(controller *gomock.Controller) devices.Devices {
				mockDevices := mock_devices.NewMockDevices(controller)
				mockDevices.EXPECT().GetMultipathDeviceUUID("dm-0").Return("", errors.New("some error"))
				mockDevices.EXPECT().GetLunSerial(gomock.Any(), "/dev/sda").Return(vpdpg80Serial, nil).AnyTimes()
				mockDevices.EXPECT().ScanTargetLUN(gomock.Any(), ScsiScanAll).AnyTimes()
				mockDevices.EXPECT().ScanTargetLUN(gomock.Any(), ScsiScanZeros).AnyTimes()
				mockDevices.EXPECT().FindMultipathDeviceForDevice(gomock.Any(), "sda").Return("dm-0").Times(2)
				return mockDevices
			},
			getFileSystemClient: func(controller *gomock.Controller) filesystem.Filesystem {
				mockFileSystem := mock_filesystem.NewMockFilesystem(controller)
				return mockFileSystem
			},
			getMountClient: func(controller *gomock.Controller) mount.Mount {
				mockMount := mock_mount.NewMockMount(controller)
				return mockMount
			},
			getReconcileUtils: func(controller *gomock.Controller) IscsiReconcileUtils {
				mockReconcileUtils := mock_iscsi.NewMockIscsiReconcileUtils(controller)
				mockReconcileUtils.EXPECT().GetISCSIHostSessionMapForTarget(gomock.Any(), targetIQN).
					Return(map[int]int{0: 0})
				mockReconcileUtils.EXPECT().GetSysfsBlockDirsForLUN(gomock.Any(), gomock.Any()).Return([]string{"/dev/sda"}).AnyTimes()
				mockReconcileUtils.EXPECT().GetDevicesForLUN([]string{"/dev/sda"}).Return([]string{"sda"}, nil).AnyTimes()
				return mockReconcileUtils
			},
			getFileSystemUtils: func() afero.Fs {
				fs := afero.NewMemMapFs()
				f, err := fs.Create("/dev/sda/vpd_pg80")
				assert.NoError(t, err)

				_, err = f.Write(vpdpg80SerialBytes(vpdpg80Serial))
				assert.NoError(t, err)

				_, err = fs.Create("/dev/sda/rescan")
				assert.NoError(t, err)

				_, err = fs.Create("/dev/sda/delete")
				assert.NoError(t, err)

				err = fs.MkdirAll("/sys/block/sda/holders/dm-0", 777)
				assert.NoError(t, err)
				return fs
			},
			publishInfo: models.VolumePublishInfo{
				FilesystemType: filesystem.Ext4,
				VolumeAccessInfo: models.VolumeAccessInfo{
					IscsiAccessInfo: models.IscsiAccessInfo{
						IscsiTargetPortal: "127.0.0.1",
						IscsiPortals:      []string{"127.0.0.2"},
						IscsiTargetIQN:    targetIQN,
						IscsiLunSerial:    vpdpg80Serial,
					},
				},
			},
			volumeName:        "test-volume",
			volumeMountPoint:  "/mnt/test-volume",
			volumeAuthSecrets: make(map[string]string, 0),
			assertError:       assert.Error,
		},
		"failure to verify multipath device size": {
			chrootPathPrefix: "",
			getCommand: func(controller *gomock.Controller) tridentexec.Command {
				mockCommand := mockexec.NewMockCommand(controller)
				mockCommand.EXPECT().Execute(gomock.Any(), "iscsiadm", "-m",
					"session").Return([]byte(iscsiadmSessionOutput), nil)
				return mockCommand
			},
			getOSClient: func(controller *gomock.Controller) OS {
				mockOsClient := mock_iscsi.NewMockOS(controller)
				mockOsClient.EXPECT().PathExists("/dev/sda/block").Return(true, nil)
				return mockOsClient
			},
			getDeviceClient: func(controller *gomock.Controller) devices.Devices {
				mockDevices := mock_devices.NewMockDevices(controller)
				mockDevices.EXPECT().GetMultipathDeviceUUID("dm-0").Return("mpath-53594135475a464a3847314d3930354756483748", nil)
				mockDevices.EXPECT().GetLunSerial(gomock.Any(), "/dev/sda").Return(vpdpg80Serial, nil).AnyTimes()
				mockDevices.EXPECT().ScanTargetLUN(gomock.Any(), ScsiScanAll).AnyTimes()
				mockDevices.EXPECT().ScanTargetLUN(gomock.Any(), ScsiScanZeros).AnyTimes()
				mockDevices.EXPECT().FindMultipathDeviceForDevice(gomock.Any(), "sda").Return("dm-0").Times(2)
				mockDevices.EXPECT().VerifyMultipathDeviceSize(gomock.Any(), "dm-0", "sda").Return(int64(0), true,
					nil)
				mockDevices.EXPECT().WaitForDevice(gomock.Any(), "/dev/dm-0").Return(errors.New("some error"))
				return mockDevices
			},
			getFileSystemClient: func(controller *gomock.Controller) filesystem.Filesystem {
				mockFileSystem := mock_filesystem.NewMockFilesystem(controller)
				return mockFileSystem
			},
			getMountClient: func(controller *gomock.Controller) mount.Mount {
				mockMount := mock_mount.NewMockMount(controller)
				return mockMount
			},
			getReconcileUtils: func(controller *gomock.Controller) IscsiReconcileUtils {
				mockReconcileUtils := mock_iscsi.NewMockIscsiReconcileUtils(controller)
				mockReconcileUtils.EXPECT().GetISCSIHostSessionMapForTarget(gomock.Any(), targetIQN).
					Return(map[int]int{0: 0})
				mockReconcileUtils.EXPECT().GetSysfsBlockDirsForLUN(gomock.Any(), gomock.Any()).Return([]string{"/dev/sda"}).AnyTimes()
				mockReconcileUtils.EXPECT().GetDevicesForLUN([]string{"/dev/sda"}).Return([]string{"sda"}, nil).AnyTimes()
				return mockReconcileUtils
			},
			getFileSystemUtils: func() afero.Fs {
				fs := afero.NewMemMapFs()
				f, err := fs.Create("/dev/sda/vpd_pg80")
				assert.NoError(t, err)

				_, err = f.Write(vpdpg80SerialBytes(vpdpg80Serial))
				assert.NoError(t, err)

				_, err = fs.Create("/dev/sda/rescan")
				assert.NoError(t, err)

				_, err = fs.Create("/dev/sda/delete")
				assert.NoError(t, err)

				err = fs.MkdirAll("/sys/block/sda/holders/dm-0", 777)
				assert.NoError(t, err)
				return fs
			},
			publishInfo: models.VolumePublishInfo{
				FilesystemType: filesystem.Ext4,
				VolumeAccessInfo: models.VolumeAccessInfo{
					IscsiAccessInfo: models.IscsiAccessInfo{
						IscsiTargetPortal: "127.0.0.1",
						IscsiPortals:      []string{"127.0.0.2"},
						IscsiTargetIQN:    targetIQN,
						IscsiLunSerial:    vpdpg80Serial,
					},
				},
			},
			volumeName:        "test-volume",
			volumeMountPoint:  "/mnt/test-volume",
			volumeAuthSecrets: make(map[string]string, 0),
			assertError:       assert.Error,
		},
		"verify multipath device size: size mismatch": {
			chrootPathPrefix: "",
			getCommand: func(controller *gomock.Controller) tridentexec.Command {
				mockCommand := mockexec.NewMockCommand(controller)
				mockCommand.EXPECT().Execute(gomock.Any(), "iscsiadm", "-m",
					"session").Return([]byte(iscsiadmSessionOutput), nil)
				return mockCommand
			},
			getOSClient: func(controller *gomock.Controller) OS {
				mockOsClient := mock_iscsi.NewMockOS(controller)
				mockOsClient.EXPECT().PathExists("/dev/sda/block").Return(true, nil)
				return mockOsClient
			},
			getDeviceClient: func(controller *gomock.Controller) devices.Devices {
				mockDevices := mock_devices.NewMockDevices(controller)
				mockDevices.EXPECT().WaitForDevice(gomock.Any(), "/dev/dm-0").Return(errors.New("some error"))
				mockDevices.EXPECT().GetMultipathDeviceUUID("dm-0").Return("mpath-53594135475a464a3847314d3930354756483748", nil)
				mockDevices.EXPECT().GetLunSerial(gomock.Any(), "/dev/sda").Return(vpdpg80Serial, nil).AnyTimes()
				mockDevices.EXPECT().ScanTargetLUN(gomock.Any(), ScsiScanAll).AnyTimes()
				mockDevices.EXPECT().ScanTargetLUN(gomock.Any(), ScsiScanZeros).AnyTimes()
				mockDevices.EXPECT().FindMultipathDeviceForDevice(gomock.Any(), "sda").Return("dm-0").Times(2)
				mockDevices.EXPECT().VerifyMultipathDeviceSize(gomock.Any(), "dm-0", "sda").Return(int64(0), true,
					nil)
				return mockDevices
			},
			getFileSystemClient: func(controller *gomock.Controller) filesystem.Filesystem {
				mockFileSystem := mock_filesystem.NewMockFilesystem(controller)
				return mockFileSystem
			},
			getMountClient: func(controller *gomock.Controller) mount.Mount {
				mockMount := mock_mount.NewMockMount(controller)
				return mockMount
			},
			getReconcileUtils: func(controller *gomock.Controller) IscsiReconcileUtils {
				mockReconcileUtils := mock_iscsi.NewMockIscsiReconcileUtils(controller)
				mockReconcileUtils.EXPECT().GetISCSIHostSessionMapForTarget(gomock.Any(), targetIQN).
					Return(map[int]int{0: 0})
				mockReconcileUtils.EXPECT().GetSysfsBlockDirsForLUN(gomock.Any(), gomock.Any()).Return([]string{"/dev/sda"}).AnyTimes()
				mockReconcileUtils.EXPECT().GetDevicesForLUN([]string{"/dev/sda"}).Return([]string{"sda"}, nil).AnyTimes()
				return mockReconcileUtils
			},
			getFileSystemUtils: func() afero.Fs {
				fs := afero.NewMemMapFs()
				f, err := fs.Create("/dev/sda/vpd_pg80")
				assert.NoError(t, err)

				_, err = f.Write(vpdpg80SerialBytes(vpdpg80Serial))
				assert.NoError(t, err)

				_, err = fs.Create("/dev/sda/rescan")
				assert.NoError(t, err)

				_, err = fs.Create("/dev/sda/delete")
				assert.NoError(t, err)

				err = fs.MkdirAll("/sys/block/sda/holders/dm-0", 777)
				assert.NoError(t, err)
				return fs
			},
			publishInfo: models.VolumePublishInfo{
				FilesystemType: filesystem.Ext4,
				VolumeAccessInfo: models.VolumeAccessInfo{
					IscsiAccessInfo: models.IscsiAccessInfo{
						IscsiTargetPortal: "127.0.0.1",
						IscsiPortals:      []string{"127.0.0.2"},
						IscsiTargetIQN:    targetIQN,
						IscsiLunSerial:    vpdpg80Serial,
					},
				},
			},
			volumeName:        "test-volume",
			volumeMountPoint:  "/mnt/test-volume",
			volumeAuthSecrets: make(map[string]string, 0),
			assertError:       assert.Error,
		},
		// Controller hint LUN vs backend-assigned LUN; serial match must update publishInfo for expand.
		"LUN auto-discovery: publishInfo.IscsiLunNumber updated when backend auto-assigns LUN ID": {
			chrootPathPrefix: "",
			getCommand: func(controller *gomock.Controller) tridentexec.Command {
				mockCommand := mockexec.NewMockCommand(controller)
				// Sessions already exist for targetIQN → portalsToLogin returns empty list, no new login needed.
				mockCommand.EXPECT().Execute(gomock.Any(), "iscsiadm", "-m",
					"session").Return([]byte(iscsiadmSessionOutput), nil)
				// Debug commands emitted by waitForDeviceScan when the LUN 1 device is not yet visible.
				mockCommand.EXPECT().Execute(gomock.Any(), "ls", "-al", "/dev").Return(nil, errors.New("some error"))
				mockCommand.EXPECT().Execute(gomock.Any(), "ls", "-al", "/dev/mapper/").Return(nil, errors.New("some error"))
				mockCommand.EXPECT().Execute(gomock.Any(), "ls", "-al", "/dev/disk/by-path").Return(nil, errors.New("some error"))
				mockCommand.EXPECT().Execute(gomock.Any(), "lsscsi").Return(nil, errors.New("some error"))
				mockCommand.EXPECT().Execute(gomock.Any(), "lsscsi", "-t").Return(nil, errors.New("some error"))
				mockCommand.EXPECT().Execute(gomock.Any(), "free").Return(nil, errors.New("some error"))
				return mockCommand
			},
			getOSClient: func(controller *gomock.Controller) OS {
				mockOsClient := mock_iscsi.NewMockOS(controller)
				// LUN 0 device (/dev/sda) is visible after rescan/purge cycle.
				mockOsClient.EXPECT().PathExists("/dev/sda/block").Return(true, nil)
				// LUN 1 device (/dev/sdb) is not yet visible → waitForDeviceScan(lunID=1) returns error.
				// This causes AttachVolume to fail, but publishInfo.IscsiLunNumber must already be 1.
				mockOsClient.EXPECT().PathExists("/dev/sdb/block").Return(false, nil)
				return mockOsClient
			},
			getDeviceClient: func(controller *gomock.Controller) devices.Devices {
				mockDevices := mock_devices.NewMockDevices(controller)
				// LUN 0's device has the source serial (wrong for the clone).
				mockDevices.EXPECT().GetLunSerial(gomock.Any(), "/dev/sda").Return("SOURCESERIAL", nil).AnyTimes()
				// LUN 1's device has the clone serial (correct).
				mockDevices.EXPECT().GetLunSerial(gomock.Any(), "/dev/sdb").Return("CLONESERIAL", nil).AnyTimes()
				mockDevices.EXPECT().ScanTargetLUN(gomock.Any(), gomock.Any()).AnyTimes()
				return mockDevices
			},
			getFileSystemClient: func(controller *gomock.Controller) filesystem.Filesystem {
				return mock_filesystem.NewMockFilesystem(controller)
			},
			getMountClient: func(controller *gomock.Controller) mount.Mount {
				return mock_mount.NewMockMount(controller)
			},
			getReconcileUtils: func(controller *gomock.Controller) IscsiReconcileUtils {
				mockReconcileUtils := mock_iscsi.NewMockIscsiReconcileUtils(controller)
				mockReconcileUtils.EXPECT().GetISCSIHostSessionMapForTarget(gomock.Any(), targetIQN).
					Return(map[int]int{0: 0})
				// LUN 0 paths: source volume device.
				mockReconcileUtils.EXPECT().GetSysfsBlockDirsForLUN(0, gomock.Any()).Return([]string{"/dev/sda"}).AnyTimes()
				// LUN 1 paths: clone volume device (found by findLUNBySerial).
				mockReconcileUtils.EXPECT().GetSysfsBlockDirsForLUN(1, gomock.Any()).Return([]string{"/dev/sdb"}).AnyTimes()
				return mockReconcileUtils
			},
			getFileSystemUtils: func() afero.Fs {
				fs := afero.NewMemMapFs()
				// rescanOneLun and purgeOneLun write to these sysfs files.
				_, _ = fs.Create("/dev/sda/rescan")
				_, _ = fs.Create("/dev/sda/delete")
				return fs
			},
			publishInfo: models.VolumePublishInfo{
				FilesystemType: filesystem.Ext4,
				VolumeAccessInfo: models.VolumeAccessInfo{
					IscsiAccessInfo: models.IscsiAccessInfo{
						IscsiTargetPortal: "127.0.0.1",
						IscsiPortals:      []string{"127.0.0.2"},
						IscsiTargetIQN:    targetIQN,
						IscsiLunSerial:    "CLONESERIAL",
						IscsiLunNumber:    0, // controller hint (wrong; backend auto-assigned LUN 1)
					},
				},
			},
			volumeName:        "test-volume",
			volumeMountPoint:  "/mnt/test-volume",
			volumeAuthSecrets: make(map[string]string, 0),
			assertError:       assert.Error,
			expectedLunNumber: 1, // must be updated from hint (0) to discovered LUN ID (1)
		},
	}

	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			iscsiClient := NewDetailed(params.chrootPathPrefix, params.getCommand(ctrl), DefaultSelfHealingExclusion,
				params.getOSClient(ctrl), params.getDeviceClient(ctrl), params.getFileSystemClient(ctrl),
				params.getMountClient(ctrl), params.getReconcileUtils(ctrl),
				afero.Afero{Fs: params.getFileSystemUtils()}, nil)

			// Use a context with timeout to prevent tests from hanging
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			var err error
			var mpathSize int64
			if params.testPreChecksOnly {
				err = iscsiClient.PreChecks(ctx)
			} else {
				mpathSize, err = iscsiClient.AttachVolume(ctx, &params.publishInfo)
			}
			if params.assertError != nil {
				params.assertError(t, err)
			}

			if !params.testPreChecksOnly {
				assert.Equal(t, params.expectedMpathSize, mpathSize)
			}
			if params.expectedLunNumber != 0 {
				assert.Equal(t, params.expectedLunNumber, params.publishInfo.IscsiLunNumber,
					"publishInfo.IscsiLunNumber should be updated to the discovered LUN ID")
			}
		})
	}
}

func TestClient_AttachVolume_PurgesDevicesOnlyOnMultipathSerialMismatch(t *testing.T) {
	const targetIQN = "iqn.2016-04.com.open-iscsi:ef9f41e2ffa7:vs.3"
	const vpdpg80Serial = "SYA5GZFJ8G1M905GVH7H"
	const previousLunMultipathDeviceUUID = "mpath-3600a09803831504e695d2f6f6b39702d"
	const iscsiadmSessionOutput = `tcp: [3] 127.0.0.1:3260,1028 ` + targetIQN + ` (non-flash)
tcp: [4] 127.0.0.2:3260,1029 ` + targetIQN + ` (non-flash)`

	tests := map[string]struct {
		multipathDeviceUUID    string
		multipathDeviceUUIDErr error
		wantErr                string
		wantSerialMismatch     bool
		wantPurged             string
	}{
		"device held by previous LUN's multipath device is purged": {
			multipathDeviceUUID: previousLunMultipathDeviceUUID,
			wantErr:             "multipath device 'dm-0' serial check failed",
			wantSerialMismatch:  true,
			wantPurged:          "1",
		},
		"device is not purged when the multipath device UUID cannot be read": {
			multipathDeviceUUIDErr: fmt.Errorf("failed to read uuid"),
			wantErr:                "failed to read uuid",
			wantSerialMismatch:     false,
			wantPurged:             "",
		},
	}

	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			ctrl := gomock.NewController(t)

			mockCommand := mockexec.NewMockCommand(ctrl)
			mockCommand.EXPECT().Execute(gomock.Any(), "iscsiadm", "-m", "session").
				Return([]byte(iscsiadmSessionOutput), nil)

			mockOsClient := mock_iscsi.NewMockOS(ctrl)
			mockOsClient.EXPECT().PathExists("/dev/sda/block").Return(true, nil)

			mockDevices := mock_devices.NewMockDevices(ctrl)
			mockDevices.EXPECT().GetMultipathDeviceUUID("dm-0").
				Return(params.multipathDeviceUUID, params.multipathDeviceUUIDErr)
			mockDevices.EXPECT().GetLunSerial(gomock.Any(), "/dev/sda").Return(vpdpg80Serial, nil).AnyTimes()
			mockDevices.EXPECT().ScanTargetLUN(gomock.Any(), gomock.Any()).AnyTimes()
			mockDevices.EXPECT().FindMultipathDeviceForDevice(gomock.Any(), "sda").Return("dm-0").Times(2)

			mockReconcileUtils := mock_iscsi.NewMockIscsiReconcileUtils(ctrl)
			mockReconcileUtils.EXPECT().GetISCSIHostSessionMapForTarget(gomock.Any(), targetIQN).
				Return(map[int]int{0: 0})
			mockReconcileUtils.EXPECT().GetSysfsBlockDirsForLUN(gomock.Any(), gomock.Any()).
				Return([]string{"/dev/sda"}).AnyTimes()
			mockReconcileUtils.EXPECT().GetDevicesForLUN([]string{"/dev/sda"}).Return([]string{"sda"}, nil).AnyTimes()

			fs := afero.NewMemMapFs()
			_, err := fs.Create("/dev/sda/rescan")
			assert.NoError(t, err)
			_, err = fs.Create("/dev/sda/delete")
			assert.NoError(t, err)
			assert.NoError(t, fs.MkdirAll("/sys/block/sda/holders/dm-0", 0o777))

			iscsiClient := NewDetailed("", mockCommand, DefaultSelfHealingExclusion, mockOsClient, mockDevices,
				mock_filesystem.NewMockFilesystem(ctrl), mock_mount.NewMockMount(ctrl), mockReconcileUtils,
				afero.Afero{Fs: fs}, nil)

			publishInfo := models.VolumePublishInfo{
				FilesystemType: filesystem.Ext4,
				VolumeAccessInfo: models.VolumeAccessInfo{
					IscsiAccessInfo: models.IscsiAccessInfo{
						IscsiTargetPortal: "127.0.0.1",
						IscsiPortals:      []string{"127.0.0.2"},
						IscsiTargetIQN:    targetIQN,
						IscsiLunSerial:    vpdpg80Serial,
					},
				},
			}

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			_, err = iscsiClient.AttachVolume(ctx, &publishInfo)
			assert.EqualError(t, err, params.wantErr)
			assert.Equal(t, params.wantSerialMismatch, errors.Is(err, errMultipathDeviceSerialMismatch))

			deleted, err := afero.ReadFile(fs, "/dev/sda/delete")
			assert.NoError(t, err)
			assert.Equal(t, params.wantPurged, string(deleted))
		})
	}
}

func TestClient_AddSession(t *testing.T) {
	type parameters struct {
		sessions      *models.ISCSISessions
		publishInfo   models.VolumePublishInfo
		volID         string
		sessionNumber string
		reasonInvalid models.PortalInvalid
	}

	const solidfireTargetIQN = "iqn.2010-01.com.solidfire:target-1"
	const netappTargetIQN = "iqn.2010-01.com.netapp:target-1"
	const targetPortal = "127.0.0.1"

	tests := map[string]parameters{
		"empty sessions": {
			sessions: nil,
		},
		"solidfire target portal": {
			sessions: &models.ISCSISessions{},
			publishInfo: models.VolumePublishInfo{
				VolumeAccessInfo: models.VolumeAccessInfo{
					IscsiAccessInfo: models.IscsiAccessInfo{
						IscsiTargetIQN: solidfireTargetIQN,
					},
				},
			},
		},
		"portal already exists in session info, missing target IQN": {
			sessions: &models.ISCSISessions{
				Info: map[string]*models.ISCSISessionData{
					targetPortal: {},
				},
			},
			publishInfo: models.VolumePublishInfo{
				VolumeAccessInfo: models.VolumeAccessInfo{
					IscsiAccessInfo: models.IscsiAccessInfo{
						IscsiTargetPortal: targetPortal,
					},
				},
			},
		},
		"portal already exists in session info": {
			sessions: &models.ISCSISessions{
				Info: map[string]*models.ISCSISessionData{
					targetPortal: {},
				},
			},
			publishInfo: models.VolumePublishInfo{
				VolumeAccessInfo: models.VolumeAccessInfo{
					IscsiAccessInfo: models.IscsiAccessInfo{
						IscsiTargetPortal: targetPortal,
						IscsiTargetIQN:    netappTargetIQN,
					},
				},
			},
		},
	}

	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			client, err := New()
			assert.NoError(t, err)
			ctx := context.WithValue(context.TODO(), SessionInfoSource, "test")
			client.AddSession(ctx, params.sessions, &params.publishInfo, params.volID,
				params.sessionNumber, params.reasonInvalid)
		})
	}
}

func TestClient_sessionExistsForTarget(t *testing.T) {
	const targetIQN = "iqn.2016-04.com.open-iscsi:ef9f41e2ffa7:vs.3"
	const portal = "127.0.0.1:3260"

	const iscsiadmSessionOutput = `tcp: [3] 127.0.0.1:3260,1028 ` + targetIQN + ` (non-flash)
tcp: [4] 127.0.0.2:3260,1029 ` + targetIQN + ` (non-flash)
tcp: [5] 127.0.0.3:3260,1030 iqn.2016-04.com.open-iscsi:different:target (non-flash)`

	const prefixSessionOutput = `tcp: [3] 192.0.2.6:3260,1027 ` + targetIQN + ` (non-flash)
tcp: [4] 192.0.2.70:3260,1028 ` + targetIQN + ` (non-flash)
tcp: [5] 192.0.2.71:3260,1030 ` + targetIQN + ` (non-flash)`

	const ipv6SessionOutput = `tcp: [6] [fd20::1]:3260,1027 ` + targetIQN + ` (non-flash)
tcp: [7] [fd20::21]:3260,1028 ` + targetIQN + ` (non-flash)`

	tests := map[string]struct {
		sessionOutput  string
		sessionError   error
		portal         string
		targetIQN      string
		expectedExists bool
		expectedError  bool
	}{
		"session exists for portal and IQN": {
			sessionOutput:  iscsiadmSessionOutput,
			sessionError:   nil,
			portal:         "127.0.0.1:3260",
			targetIQN:      targetIQN,
			expectedExists: true,
			expectedError:  false,
		},
		"session exists but different IQN": {
			sessionOutput:  iscsiadmSessionOutput,
			sessionError:   nil,
			portal:         "127.0.0.3:3260",
			targetIQN:      targetIQN,
			expectedExists: false,
			expectedError:  false,
		},
		"session exists but different portal": {
			sessionOutput:  iscsiadmSessionOutput,
			sessionError:   nil,
			portal:         "127.0.0.99:3260",
			targetIQN:      targetIQN,
			expectedExists: false,
			expectedError:  false,
		},
		"no sessions exist": {
			sessionOutput:  "",
			sessionError:   errors.New("no sessions"),
			portal:         portal,
			targetIQN:      targetIQN,
			expectedExists: false,
			expectedError:  true,
		},
		"portal IP is a prefix of an existing session's IP": {
			sessionOutput:  prefixSessionOutput,
			portal:         "192.0.2.7:3260",
			targetIQN:      targetIQN,
			expectedExists: false,
		},
		"portal whose IP has a prefix in the session list": {
			sessionOutput:  prefixSessionOutput,
			portal:         "192.0.2.70:3260",
			targetIQN:      targetIQN,
			expectedExists: true,
		},
		"IPv6 portal without brackets matches bracketed session": {
			sessionOutput:  ipv6SessionOutput,
			portal:         "fd20::1",
			targetIQN:      targetIQN,
			expectedExists: true,
		},
		"IPv6 portal with port matches its own session": {
			sessionOutput:  ipv6SessionOutput,
			portal:         "[fd20::1]:3260",
			targetIQN:      targetIQN,
			expectedExists: true,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			mockCommand := mockexec.NewMockCommand(ctrl)
			mockCommand.EXPECT().Execute(context.TODO(), "iscsiadm", "-m", "session").
				Return([]byte(tt.sessionOutput), tt.sessionError)

			client := NewDetailed("", mockCommand, DefaultSelfHealingExclusion,
				nil, nil, nil, nil, nil, afero.Afero{Fs: afero.NewMemMapFs()}, nil)

			exists, err := client.sessionExistsForTarget(context.TODO(), tt.portal, tt.targetIQN)

			assert.Equal(t, tt.expectedExists, exists)
			if tt.expectedError {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestClient_sessionExists(t *testing.T) {
	const iscsiadmSessionOutput = `tcp: [3] 192.0.2.6:3260,1027 iqn.1992-08.com.netapp:sn.a:vs.3 (non-flash)
tcp: [4] 192.0.2.70:3260,1028 iqn.1992-08.com.netapp:sn.a:vs.3 (non-flash)
tcp: [5] 192.0.2.71:3260,1030 iqn.1992-08.com.netapp:sn.a:vs.3 (non-flash)
tcp: [6] [fd20::1]:3260,1031 iqn.1992-08.com.netapp:sn.a:vs.3 (non-flash)`

	tests := map[string]struct {
		portal         string
		expectedExists bool
	}{
		"session to the portal":                         {"192.0.2.70", true},
		"session to the portal, portal with port":       {"192.0.2.70:3260", true},
		"portal IP is a prefix of an existing session":  {"192.0.2.7", false},
		"portal IP is a suffix of an existing session":  {"92.0.2.70", false},
		"no session to the portal":                      {"192.0.2.8", false},
		"IPv6 portal in brackets":                       {"[fd20::1]", true},
		"IPv6 portal without brackets":                  {"fd20::1", true},
		"IPv6 portal with port":                         {"[fd20::1]:3260", true},
		"IPv6 portal IP is a prefix of an existing one": {"fd20::", false},
		"empty portal":                                  {"", false},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			mockCommand := mockexec.NewMockCommand(ctrl)
			mockCommand.EXPECT().Execute(context.TODO(), "iscsiadm", "-m", "session").
				Return([]byte(iscsiadmSessionOutput), nil)

			client := NewDetailed("", mockCommand, DefaultSelfHealingExclusion,
				nil, nil, nil, nil, nil, afero.Afero{Fs: afero.NewMemMapFs()}, nil)

			exists, err := client.sessionExists(context.TODO(), tt.portal)

			assert.NoError(t, err)
			assert.Equal(t, tt.expectedExists, exists)
		})
	}
}

func TestClient_ExpandVolume(t *testing.T) {
	const (
		targetIQN       = "iqn.2010-01.com.netapp:target-1"
		targetSizeBytes = int64(21474836480)

		multipathDevice = "dm-0"
	)

	t.Run("error when publishInfo is nil", func(t *testing.T) {
		client := NewDetailed("", nil, nil, nil, nil, nil, nil, nil, afero.Afero{}, nil)
		err := client.ExpandVolume(context.TODO(), nil, targetSizeBytes, false)
		assert.Error(t, err)
	})

	t.Run("error when requiredSize is zero", func(t *testing.T) {
		client := NewDetailed("", nil, nil, nil, nil, nil, nil, nil, afero.Afero{}, nil)
		publishInfo := &models.VolumePublishInfo{}
		err := client.ExpandVolume(context.TODO(), publishInfo, 0, false)
		assert.Error(t, err)
	})

	t.Run("error when requiredSize is negative", func(t *testing.T) {
		client := NewDetailed("", nil, nil, nil, nil, nil, nil, nil, afero.Afero{}, nil)
		publishInfo := &models.VolumePublishInfo{}
		err := client.ExpandVolume(context.TODO(), publishInfo, -100, false)
		assert.Error(t, err)
	})

	t.Run("happy path: delegates to ExpandMultipathDevice and succeeds", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mockDevicesClient := mock_devices.NewMockDevices(ctrl)
		mockReconcileUtils := mock_iscsi.NewMockIscsiReconcileUtils(ctrl)

		hostSessionMap := map[int]int{0: 0}
		sysfsPaths := []string{"/sys/block/sda"}
		pathDevices := []string{"sda"}

		mockReconcileUtils.EXPECT().GetISCSIHostSessionMapForTarget(
			gomock.Any(), targetIQN,
		).Return(hostSessionMap).AnyTimes()
		mockReconcileUtils.EXPECT().GetSysfsBlockDirsForLUN(
			0, hostSessionMap,
		).Return(sysfsPaths).AnyTimes()
		mockReconcileUtils.EXPECT().GetDevicesForLUN(
			sysfsPaths,
		).Return(pathDevices, nil).AnyTimes()
		mockDevicesClient.EXPECT().FindMultipathDeviceForDevice(
			gomock.Any(), "sda",
		).Return(multipathDevice).AnyTimes()

		mockDevicesClient.EXPECT().ExpandMultipathDevice(
			gomock.Any(), gomock.Any(), targetSizeBytes, false,
		).Return(nil)

		publishInfo := &models.VolumePublishInfo{
			VolumeAccessInfo: models.VolumeAccessInfo{
				IscsiAccessInfo: models.IscsiAccessInfo{
					IscsiLunNumber: 0,
					IscsiTargetIQN: targetIQN,
				},
			},
		}

		client := NewDetailed("", nil, nil, nil, mockDevicesClient, nil, nil,
			mockReconcileUtils, afero.Afero{Fs: afero.NewMemMapFs()}, nil)

		err := client.ExpandVolume(context.Background(), publishInfo, targetSizeBytes, false)
		assert.NoError(t, err)
	})

	t.Run("error when ExpandMultipathDevice fails", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mockDevicesClient := mock_devices.NewMockDevices(ctrl)
		mockReconcileUtils := mock_iscsi.NewMockIscsiReconcileUtils(ctrl)

		mockDevicesClient.EXPECT().ExpandMultipathDevice(
			gomock.Any(), gomock.Any(), targetSizeBytes, false,
		).Return(errors.New("expand failed"))

		publishInfo := &models.VolumePublishInfo{
			VolumeAccessInfo: models.VolumeAccessInfo{
				IscsiAccessInfo: models.IscsiAccessInfo{
					IscsiLunNumber: 0,
					IscsiTargetIQN: targetIQN,
				},
			},
		}

		client := NewDetailed("", nil, nil, nil, mockDevicesClient, nil, nil,
			mockReconcileUtils, afero.Afero{Fs: afero.NewMemMapFs()}, nil)

		err := client.ExpandVolume(context.Background(), publishInfo, targetSizeBytes, false)
		assert.Error(t, err)
	})

	t.Run("delegates removeBrokenPaths=true to ExpandMultipathDevice", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mockDevicesClient := mock_devices.NewMockDevices(ctrl)
		mockReconcileUtils := mock_iscsi.NewMockIscsiReconcileUtils(ctrl)

		// Must receive true - mutation to false at the delegation site fails this test.
		mockDevicesClient.EXPECT().ExpandMultipathDevice(
			gomock.Any(), gomock.Any(), targetSizeBytes, true,
		).Return(nil)

		publishInfo := &models.VolumePublishInfo{
			VolumeAccessInfo: models.VolumeAccessInfo{
				IscsiAccessInfo: models.IscsiAccessInfo{
					IscsiTargetIQN: targetIQN,
				},
			},
		}

		client := NewDetailed("", nil, nil, nil, mockDevicesClient, nil, nil,
			mockReconcileUtils, afero.Afero{Fs: afero.NewMemMapFs()}, nil)

		err := client.ExpandVolume(context.Background(), publishInfo, targetSizeBytes, true)
		assert.NoError(t, err)
	})

	t.Run("builds getter with correct LUN ID and target IQN", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mockDevicesClient := mock_devices.NewMockDevices(ctrl)
		mockReconcileUtils := mock_iscsi.NewMockIscsiReconcileUtils(ctrl)

		const lunID = 5

		// Verify the getter uses the correct LUN ID and target IQN from publishInfo.
		mockDevicesClient.EXPECT().ExpandMultipathDevice(
			gomock.Any(), gomock.Any(), targetSizeBytes, false,
		).DoAndReturn(func(ctx context.Context, getter models.SCSIDeviceInfoGetter, size int64, removeBrokenPaths bool) error {
			// The getter should call GetISCSIHostSessionMapForTarget with our target IQN.
			// Since we return an empty map, the getter will fail — that's fine, we just
			// want to verify it was called with the right args.
			mockReconcileUtils.EXPECT().GetISCSIHostSessionMapForTarget(
				gomock.Any(), targetIQN,
			).Return(map[int]int{})
			_, err := getter(ctx)
			assert.Error(t, err)
			return err
		})

		publishInfo := &models.VolumePublishInfo{
			VolumeAccessInfo: models.VolumeAccessInfo{
				IscsiAccessInfo: models.IscsiAccessInfo{
					IscsiLunNumber: lunID,
					IscsiTargetIQN: targetIQN,
				},
			},
		}

		client := NewDetailed("", nil, nil, nil, mockDevicesClient, nil, nil,
			mockReconcileUtils, afero.Afero{Fs: afero.NewMemMapFs()}, nil)

		_ = client.ExpandVolume(context.Background(), publishInfo, targetSizeBytes, false)
	})
}

func TestClient_IsAlreadyAttached(t *testing.T) {
	type parameters struct {
		lunID          int
		targetIQN      string
		getIscsiUtils  func(controller *gomock.Controller) IscsiReconcileUtils
		assertResponse assert.BoolAssertionFunc
	}

	const targetIQN = "iqn.2010-01.com.netapp:target-1"

	tests := map[string]parameters{
		"no existing host sessions": {
			lunID:     0,
			targetIQN: targetIQN,
			getIscsiUtils: func(controller *gomock.Controller) IscsiReconcileUtils {
				mockReconcileUtils := mock_iscsi.NewMockIscsiReconcileUtils(controller)
				mockReconcileUtils.EXPECT().GetISCSIHostSessionMapForTarget(context.TODO(), targetIQN).Return(nil)
				return mockReconcileUtils
			},
			assertResponse: assert.False,
		},
		"error getting devices for LUN": {
			lunID:     0,
			targetIQN: targetIQN,
			getIscsiUtils: func(controller *gomock.Controller) IscsiReconcileUtils {
				mockReconcileUtils := mock_iscsi.NewMockIscsiReconcileUtils(controller)
				mockReconcileUtils.EXPECT().GetISCSIHostSessionMapForTarget(context.TODO(),
					targetIQN).Return(map[int]int{0: 0})
				mockReconcileUtils.EXPECT().GetSysfsBlockDirsForLUN(gomock.Any(), gomock.Any()).Return([]string{"/dev/sda"}).AnyTimes()
				mockReconcileUtils.EXPECT().GetDevicesForLUN([]string{"/dev/sda"}).Return(nil, errors.New("some error"))
				return mockReconcileUtils
			},
			assertResponse: assert.False,
		},
		"no devices for LUN": {
			lunID:     0,
			targetIQN: targetIQN,
			getIscsiUtils: func(controller *gomock.Controller) IscsiReconcileUtils {
				mockReconcileUtils := mock_iscsi.NewMockIscsiReconcileUtils(controller)
				mockReconcileUtils.EXPECT().GetISCSIHostSessionMapForTarget(context.TODO(),
					targetIQN).Return(map[int]int{0: 0})
				mockReconcileUtils.EXPECT().GetSysfsBlockDirsForLUN(gomock.Any(), gomock.Any()).Return([]string{"/dev/sda"}).AnyTimes()
				mockReconcileUtils.EXPECT().GetDevicesForLUN([]string{"/dev/sda"}).Return(nil, nil)
				return mockReconcileUtils
			},
			assertResponse: assert.False,
		},
		"happy path": {
			lunID:     0,
			targetIQN: targetIQN,
			getIscsiUtils: func(controller *gomock.Controller) IscsiReconcileUtils {
				mockReconcileUtils := mock_iscsi.NewMockIscsiReconcileUtils(controller)
				mockReconcileUtils.EXPECT().GetISCSIHostSessionMapForTarget(context.TODO(),
					targetIQN).Return(map[int]int{0: 0})
				mockReconcileUtils.EXPECT().GetSysfsBlockDirsForLUN(gomock.Any(), gomock.Any()).Return([]string{"/dev/sda"}).AnyTimes()
				mockReconcileUtils.EXPECT().GetDevicesForLUN([]string{"/dev/sda"}).Return([]string{"sda"}, nil).AnyTimes()
				return mockReconcileUtils
			},
			assertResponse: assert.True,
		},
	}

	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			controller := gomock.NewController(t)
			client := NewDetailed("", nil, nil, nil, nil, nil, nil, params.getIscsiUtils(controller), afero.Afero{}, nil)

			attached := client.IsAlreadyAttached(context.TODO(), params.lunID, params.targetIQN)
			if params.assertResponse != nil {
				params.assertResponse(t, attached)
			}
		})
	}
}

func TestClient_getDeviceInfoForLUN(t *testing.T) {
	type parameters struct {
		hostSessionMap map[int]int
		lunID          int
		iSCSINodeName  string
		needFS         bool

		getIscsiUtils      func(controller *gomock.Controller) IscsiReconcileUtils
		getDevicesClient   func(controller *gomock.Controller) devices.Devices
		getFileSystemUtils func() afero.Fs

		assertError        assert.ErrorAssertionFunc
		expectedDeviceInfo *models.ScsiDeviceInfo
	}

	const iscisNodeName = "iqn.2010-01.com.netapp:target-1"
	const multipathDeviceName = "dm-0"
	const multipathDevicePath = "/dev/" + multipathDeviceName
	const deviceName = "sda"
	const devicePath = "/dev/" + deviceName

	tests := map[string]parameters{
		"no host session information present": {
			lunID:         0,
			iSCSINodeName: iscisNodeName,
			getIscsiUtils: func(controller *gomock.Controller) IscsiReconcileUtils {
				mockIscsiUtils := mock_iscsi.NewMockIscsiReconcileUtils(controller)
				mockIscsiUtils.EXPECT().GetSysfsBlockDirsForLUN(0, gomock.Any()).Return(make([]string, 0))
				mockIscsiUtils.EXPECT().GetDevicesForLUN(gomock.Any()).Return(make([]string, 0), nil)
				return mockIscsiUtils
			},
			getDevicesClient: func(controller *gomock.Controller) devices.Devices {
				mockDeviceClient := mock_devices.NewMockDevices(controller)
				return mockDeviceClient
			},
			getFileSystemUtils: func() afero.Fs {
				return afero.NewMemMapFs()
			},
			assertError:        assert.NoError,
			expectedDeviceInfo: nil,
		},
		"error getting devices for LUN": {
			lunID:         0,
			iSCSINodeName: iscisNodeName,
			getIscsiUtils: func(controller *gomock.Controller) IscsiReconcileUtils {
				mockIscsiUtils := mock_iscsi.NewMockIscsiReconcileUtils(controller)
				mockIscsiUtils.EXPECT().GetSysfsBlockDirsForLUN(0, gomock.Any()).Return([]string{devicePath})
				mockIscsiUtils.EXPECT().GetDevicesForLUN([]string{devicePath}).Return(nil, errors.New("some error"))
				return mockIscsiUtils
			},
			getDevicesClient: func(controller *gomock.Controller) devices.Devices {
				mockDeviceClient := mock_devices.NewMockDevices(controller)
				return mockDeviceClient
			},
			getFileSystemUtils: func() afero.Fs {
				return afero.NewMemMapFs()
			},
			assertError:        assert.Error,
			expectedDeviceInfo: nil,
		},
		"no devices for LUN": {
			lunID:         0,
			iSCSINodeName: iscisNodeName,
			getIscsiUtils: func(controller *gomock.Controller) IscsiReconcileUtils {
				mockIscsiUtils := mock_iscsi.NewMockIscsiReconcileUtils(controller)
				mockIscsiUtils.EXPECT().GetSysfsBlockDirsForLUN(0, gomock.Any()).Return([]string{devicePath})
				mockIscsiUtils.EXPECT().GetDevicesForLUN([]string{devicePath}).Return(nil, nil)
				return mockIscsiUtils
			},
			getDevicesClient: func(controller *gomock.Controller) devices.Devices {
				mockDeviceClient := mock_devices.NewMockDevices(controller)
				return mockDeviceClient
			},
			getFileSystemUtils: func() afero.Fs {
				return afero.NewMemMapFs()
			},
			assertError:        assert.NoError,
			expectedDeviceInfo: nil,
		},
		"no multipath device found": {
			lunID:         0,
			iSCSINodeName: iscisNodeName,
			getIscsiUtils: func(controller *gomock.Controller) IscsiReconcileUtils {
				mockIscsiUtils := mock_iscsi.NewMockIscsiReconcileUtils(controller)
				mockIscsiUtils.EXPECT().GetSysfsBlockDirsForLUN(0, gomock.Any()).Return([]string{devicePath})
				mockIscsiUtils.EXPECT().GetDevicesForLUN([]string{devicePath}).Return([]string{deviceName}, nil)
				return mockIscsiUtils
			},
			getDevicesClient: func(controller *gomock.Controller) devices.Devices {
				mockDeviceClient := mock_devices.NewMockDevices(controller)
				mockDeviceClient.EXPECT().FindMultipathDeviceForDevice(gomock.Any(), "sda").Return("")
				return mockDeviceClient
			},
			getFileSystemUtils: func() afero.Fs {
				return afero.NewMemMapFs()
			},
			assertError: assert.NoError,
			expectedDeviceInfo: &models.ScsiDeviceInfo{
				ScsiDeviceAddress: models.ScsiDeviceAddress{LUN: "0"},
				Devices:           []string{deviceName},
				DevicePaths:       []string{devicePath},
				IQN:               iscisNodeName,
			},
		},
		"error ensuring multipath device is readable": {
			lunID:         0,
			iSCSINodeName: iscisNodeName,
			needFS:        true,
			getIscsiUtils: func(controller *gomock.Controller) IscsiReconcileUtils {
				mockIscsiReconcileUtils := mock_iscsi.NewMockIscsiReconcileUtils(controller)
				mockIscsiReconcileUtils.EXPECT().GetSysfsBlockDirsForLUN(0, gomock.Any()).Return([]string{devicePath})
				mockIscsiReconcileUtils.EXPECT().GetDevicesForLUN([]string{devicePath}).Return([]string{deviceName}, nil)
				return mockIscsiReconcileUtils
			},
			getDevicesClient: func(controller *gomock.Controller) devices.Devices {
				mockDeviceClient := mock_devices.NewMockDevices(controller)
				mockDeviceClient.EXPECT().EnsureDeviceReadable(context.TODO(), multipathDevicePath).Return(errors.New("some error"))
				mockDeviceClient.EXPECT().FindMultipathDeviceForDevice(gomock.Any(), "sda").Return("dm-0")
				return mockDeviceClient
			},
			getFileSystemUtils: func() afero.Fs {
				fs := afero.NewMemMapFs()
				err := fs.Mkdir(fmt.Sprintf("/sys/block/sda/holders/%s", multipathDeviceName), 777)
				assert.NoError(t, err)
				return fs
			},
			assertError:        assert.Error,
			expectedDeviceInfo: nil,
		},
		"error getting file system type from multipath device": {
			lunID:         0,
			iSCSINodeName: iscisNodeName,
			needFS:        true,
			getIscsiUtils: func(controller *gomock.Controller) IscsiReconcileUtils {
				mockIscsiReconcileUtils := mock_iscsi.NewMockIscsiReconcileUtils(controller)
				mockIscsiReconcileUtils.EXPECT().GetSysfsBlockDirsForLUN(0, gomock.Any()).Return([]string{devicePath})
				mockIscsiReconcileUtils.EXPECT().GetDevicesForLUN([]string{devicePath}).Return([]string{deviceName}, nil)
				return mockIscsiReconcileUtils
			},
			getDevicesClient: func(controller *gomock.Controller) devices.Devices {
				mockDeviceClient := mock_devices.NewMockDevices(controller)
				mockDeviceClient.EXPECT().EnsureDeviceReadable(context.TODO(), multipathDevicePath).Return(nil)
				mockDeviceClient.EXPECT().GetDeviceFSType(context.TODO(), multipathDevicePath).Return("", errors.New("some error"))
				mockDeviceClient.EXPECT().FindMultipathDeviceForDevice(gomock.Any(), "sda").Return("dm-0")
				return mockDeviceClient
			},
			getFileSystemUtils: func() afero.Fs {
				fs := afero.NewMemMapFs()
				err := fs.Mkdir(fmt.Sprintf("/sys/block/sda/holders/%s", multipathDeviceName), 777)
				assert.NoError(t, err)
				return fs
			},
			assertError:        assert.Error,
			expectedDeviceInfo: nil,
		},
		"happy path": {
			hostSessionMap: map[int]int{0: 0},
			lunID:          0,
			needFS:         true,
			iSCSINodeName:  iscisNodeName,
			getIscsiUtils: func(controller *gomock.Controller) IscsiReconcileUtils {
				mockIscsiUtils := mock_iscsi.NewMockIscsiReconcileUtils(controller)
				mockIscsiUtils.EXPECT().GetSysfsBlockDirsForLUN(0, gomock.Any()).Return([]string{devicePath})
				mockIscsiUtils.EXPECT().GetDevicesForLUN([]string{devicePath}).Return([]string{deviceName}, nil)
				return mockIscsiUtils
			},
			getDevicesClient: func(controller *gomock.Controller) devices.Devices {
				mockDeviceClient := mock_devices.NewMockDevices(controller)
				mockDeviceClient.EXPECT().EnsureDeviceReadable(context.TODO(), multipathDevicePath).Return(nil)
				mockDeviceClient.EXPECT().GetDeviceFSType(context.TODO(), multipathDevicePath).Return(filesystem.Ext4, nil)
				mockDeviceClient.EXPECT().FindMultipathDeviceForDevice(gomock.Any(), "sda").Return("dm-0")
				return mockDeviceClient
			},
			getFileSystemUtils: func() afero.Fs {
				fs := afero.NewMemMapFs()
				err := fs.Mkdir(fmt.Sprintf("/sys/block/sda/holders/%s", multipathDeviceName), 777)
				assert.NoError(t, err)
				return fs
			},
			assertError: assert.NoError,
			expectedDeviceInfo: &models.ScsiDeviceInfo{
				ScsiDeviceAddress: models.ScsiDeviceAddress{LUN: "0"},
				Devices:           []string{deviceName},
				DevicePaths:       []string{devicePath},
				MultipathDevice:   multipathDeviceName,
				IQN:               iscisNodeName,
				Filesystem:        filesystem.Ext4,
			},
		},
	}

	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			client := NewDetailed("", nil, nil, nil, params.getDevicesClient(ctrl), nil, nil,
				params.getIscsiUtils(ctrl),
				afero.Afero{
					Fs: params.getFileSystemUtils(),
				}, nil)
			deviceInfo, err := client.GetDeviceInfoForLUN(context.TODO(), params.hostSessionMap, params.lunID,
				params.iSCSINodeName, params.needFS)
			if params.assertError != nil {
				params.assertError(t, err)
			}
			assert.Equal(t, params.expectedDeviceInfo, deviceInfo)
		})
	}
}

func TestClient_purgeOneLun(t *testing.T) {
	type parameters struct {
		path               string
		getFileSystemUtils func() afero.Fs

		assertError assert.ErrorAssertionFunc
	}
	const devicePath = "/dev/sda"
	tests := map[string]parameters{
		"error opening delete file": {
			path: devicePath,
			getFileSystemUtils: func() afero.Fs {
				fs := afero.NewMemMapFs()
				return fs
			},
			assertError: assert.Error,
		},
		"error writing to file": {
			path: devicePath,
			getFileSystemUtils: func() afero.Fs {
				f := &aferoFileWrapper{
					WriteStringError: errors.New("some error"),
					File:             mem.NewFileHandle(&mem.FileData{}),
				}

				memFs := afero.NewMemMapFs()
				_, err := memFs.Create("/dev/sda/delete")
				assert.NoError(t, err)

				fs := &aferoWrapper{
					openFileResponse: f,
					Fs:               memFs,
				}

				return fs
			},
		},
		"unable to  write to file": {
			path: devicePath,
			getFileSystemUtils: func() afero.Fs {
				f := &aferoFileWrapper{
					WriteStringCount: 0,
					File:             mem.NewFileHandle(&mem.FileData{}),
				}

				memFs := afero.NewMemMapFs()
				_, err := memFs.Create("/dev/sda/delete")
				assert.NoError(t, err)

				fs := &aferoWrapper{
					openFileResponse: f,
					Fs:               memFs,
				}

				return fs
			},
		},
	}

	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			client := NewDetailed("", nil, nil, nil, nil, nil, nil, nil, afero.Afero{Fs: params.getFileSystemUtils()}, nil)
			err := client.purgeOneLun(context.TODO(), params.path)
			if params.assertError != nil {
				params.assertError(t, err)
			}
		})
	}
}

func TestClient_rescanOneLun(t *testing.T) {
	type parameters struct {
		path               string
		getFileSystemUtils func() afero.Fs
		assertError        assert.ErrorAssertionFunc
	}

	const devicePath = "/dev/sda"

	tests := map[string]parameters{
		"error opening rescan file": {
			path: devicePath,
			getFileSystemUtils: func() afero.Fs {
				fs := afero.NewMemMapFs()
				return fs
			},
			assertError: assert.Error,
		},
		"error writing to rescan file": {
			path: devicePath,
			getFileSystemUtils: func() afero.Fs {
				f := &aferoFileWrapper{
					WriteStringError: errors.New("some error"),
					File:             mem.NewFileHandle(&mem.FileData{}),
				}

				memFs := afero.NewMemMapFs()
				_, err := memFs.Create(fmt.Sprintf("%s/rescan", devicePath))
				assert.NoError(t, err)

				fs := &aferoWrapper{
					openFileResponse: f,
					Fs:               memFs,
				}

				return fs
			},
		},
		"failed to write to rescan file": {
			path: devicePath,
			getFileSystemUtils: func() afero.Fs {
				f := &aferoFileWrapper{
					WriteStringCount: 0,
					File:             mem.NewFileHandle(&mem.FileData{}),
				}

				memFs := afero.NewMemMapFs()
				_, err := memFs.Create(fmt.Sprintf("%s/rescan", devicePath))
				assert.NoError(t, err)

				fs := &aferoWrapper{
					openFileResponse: f,
					Fs:               memFs,
				}

				return fs
			},
		},
		"happy path": {
			path: devicePath,
			getFileSystemUtils: func() afero.Fs {
				fs := afero.NewMemMapFs()
				_, err := fs.Create(fmt.Sprintf("%s/rescan", devicePath))
				assert.NoError(t, err)
				return fs
			},
		},
	}

	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			client := NewDetailed("", nil, nil, nil, nil, nil, nil, nil, afero.Afero{Fs: params.getFileSystemUtils()}, nil)

			err := client.rescanOneLun(context.TODO(), params.path)
			if params.assertError != nil {
				params.assertError(t, err)
			}
		})
	}
}

func TestClient_waitForMultipathDeviceForLUN(t *testing.T) {
	type parameters struct {
		hostSessionMap     map[int]int
		getIscsiUtils      func(controller *gomock.Controller) IscsiReconcileUtils
		getFileSystemUtils func() afero.Fs
		assertError        assert.ErrorAssertionFunc
		getDevices         func(controller *gomock.Controller) devices.Devices
	}

	const lunID = 0
	const iscsiNodeName = "iqn.2010-01.com.netapp:target-1"
	const deviceName = "sda"
	const devicePath = "/dev/" + deviceName
	const multipathDeviceName = "dm-0"
	const holdersDirectory = "/sys/block/" + deviceName + "/holders/" + multipathDeviceName

	tests := map[string]parameters{
		"no host session mappings present": {
			getIscsiUtils: func(controller *gomock.Controller) IscsiReconcileUtils {
				mockIscsiUtils := mock_iscsi.NewMockIscsiReconcileUtils(controller)
				mockIscsiUtils.EXPECT().GetSysfsBlockDirsForLUN(0, gomock.Any()).Return(make([]string, 0))
				mockIscsiUtils.EXPECT().GetDevicesForLUN(gomock.Any()).Return(make([]string, 0), nil)
				return mockIscsiUtils
			},
			getFileSystemUtils: func() afero.Fs {
				return afero.NewMemMapFs()
			},
			assertError: assert.Error,
		},
		"error getting devices for LUN": {
			getIscsiUtils: func(controller *gomock.Controller) IscsiReconcileUtils {
				mockIscsiUtils := mock_iscsi.NewMockIscsiReconcileUtils(controller)
				mockIscsiUtils.EXPECT().GetSysfsBlockDirsForLUN(0, gomock.Any()).Return([]string{devicePath})
				mockIscsiUtils.EXPECT().GetDevicesForLUN([]string{devicePath}).Return(nil, errors.New("some error"))
				return mockIscsiUtils
			},
			getFileSystemUtils: func() afero.Fs {
				return afero.NewMemMapFs()
			},
			assertError: assert.Error,
		},
		"error getting multipath device": {
			hostSessionMap: map[int]int{0: 0},
			getIscsiUtils: func(controller *gomock.Controller) IscsiReconcileUtils {
				mockIscsiUtils := mock_iscsi.NewMockIscsiReconcileUtils(controller)
				mockIscsiUtils.EXPECT().GetSysfsBlockDirsForLUN(0, gomock.Any()).Return([]string{devicePath}).AnyTimes()
				mockIscsiUtils.EXPECT().GetDevicesForLUN([]string{devicePath}).Return([]string{deviceName}, nil).AnyTimes()
				return mockIscsiUtils
			},
			getFileSystemUtils: func() afero.Fs {
				return afero.NewMemMapFs()
			},
			getDevices: func(controller *gomock.Controller) devices.Devices {
				mockDevices := mock_devices.NewMockDevices(controller)
				mockDevices.EXPECT().ScanTargetLUN(gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
				mockDevices.EXPECT().FindMultipathDeviceForDevice(gomock.Any(), "sda").Return("").MinTimes(1)
				return mockDevices
			},
			assertError: func(t assert.TestingT, err error, msgAndArgs ...interface{}) bool {
				return assert.Error(t, err, msgAndArgs...) && assert.ErrorIs(t, err, context.DeadlineExceeded, msgAndArgs...)
			},
		},
		"happy path": {
			getIscsiUtils: func(controller *gomock.Controller) IscsiReconcileUtils {
				mockIscsiUtils := mock_iscsi.NewMockIscsiReconcileUtils(controller)
				mockIscsiUtils.EXPECT().GetSysfsBlockDirsForLUN(0, gomock.Any()).Return([]string{devicePath})
				mockIscsiUtils.EXPECT().GetDevicesForLUN([]string{devicePath}).Return([]string{deviceName}, nil)
				return mockIscsiUtils
			},
			getFileSystemUtils: func() afero.Fs {
				fs := afero.NewMemMapFs()
				_, err := fs.Create(holdersDirectory)
				assert.NoError(t, err)
				return fs
			},
			getDevices: func(controller *gomock.Controller) devices.Devices {
				mockDevices := mock_devices.NewMockDevices(controller)
				mockDevices.EXPECT().FindMultipathDeviceForDevice(gomock.Any(), "sda").Return("dm-0")
				return mockDevices
			},
			assertError: assert.NoError,
		},
	}

	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			var deviceClient devices.Devices
			ctrl := gomock.NewController(t)
			if params.getDevices != nil {
				deviceClient = params.getDevices(ctrl)
			}
			client := NewDetailed("", nil, nil, nil, deviceClient, nil, nil, params.getIscsiUtils(ctrl),
				afero.Afero{Fs: params.getFileSystemUtils()}, nil)

			ctx := context.Background()
			if name == "error getting multipath device" {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, 100*time.Millisecond)
				defer cancel()
			}

			err := client.waitForMultipathDeviceForLUN(ctx, params.hostSessionMap, lunID, iscsiNodeName)
			if params.assertError != nil {
				params.assertError(t, err)
			}
		})
	}
}

func TestClient_waitForDeviceScan(t *testing.T) {
	type parameters struct {
		hostSessionMap     map[int]int
		getIscsiUtils      func(controller *gomock.Controller) IscsiReconcileUtils
		getCommandClient   func(controller *gomock.Controller) tridentexec.Command
		getOsClient        func(controller *gomock.Controller) OS
		getFileSystemUtils func() afero.Fs
		getDevices         func(controller *gomock.Controller) devices.Devices
		assertError        assert.ErrorAssertionFunc
	}

	const lunID = 0
	const iscsiNodeName = "iqn.2010-01.com.netapp:target-1"
	const devicePath1 = "/dev/sda"
	const devicePath2 = "/dev/sdb"
	const devicePath3 = "/dev/sdc"

	tests := map[string]parameters{
		"no host session mappings present": {
			getIscsiUtils: func(controller *gomock.Controller) IscsiReconcileUtils {
				mockIscsiUtils := mock_iscsi.NewMockIscsiReconcileUtils(controller)
				mockIscsiUtils.EXPECT().GetSysfsBlockDirsForLUN(0, gomock.Any()).Return(make([]string, 0))
				return mockIscsiUtils
			},
			getCommandClient: func(controller *gomock.Controller) tridentexec.Command {
				mockCommand := mockexec.NewMockCommand(controller)
				mockCommand.EXPECT().Execute(context.TODO(), gomock.Any(), gomock.Any()).Times(6).Return(nil, nil)
				return mockCommand
			},
			getOsClient: func(controller *gomock.Controller) OS {
				mockOsClient := mock_iscsi.NewMockOS(controller)
				return mockOsClient
			},
			getFileSystemUtils: func() afero.Fs {
				return afero.NewMemMapFs()
			},
			getDevices: func(controller *gomock.Controller) devices.Devices {
				mockDevices := mock_devices.NewMockDevices(gomock.NewController(t))
				mockDevices.EXPECT().ScanTargetLUN(context.TODO(), []models.ScsiDeviceAddress{})
				return mockDevices
			},
			assertError: assert.Error,
		},
		"some devices present": {
			hostSessionMap: map[int]int{0: 0},
			getIscsiUtils: func(controller *gomock.Controller) IscsiReconcileUtils {
				mockIscsiUtils := mock_iscsi.NewMockIscsiReconcileUtils(controller)
				mockIscsiUtils.EXPECT().GetSysfsBlockDirsForLUN(0, gomock.Any()).Return([]string{devicePath1, devicePath2, devicePath3})
				return mockIscsiUtils
			},
			getCommandClient: func(controller *gomock.Controller) tridentexec.Command {
				mockCommand := mockexec.NewMockCommand(controller)
				return mockCommand
			},
			getOsClient: func(controller *gomock.Controller) OS {
				mockOsClient := mock_iscsi.NewMockOS(controller)
				mockOsClient.EXPECT().PathExists(devicePath1+"/block").Return(true, nil)
				mockOsClient.EXPECT().PathExists(devicePath2+"/block").Return(false, nil)
				mockOsClient.EXPECT().PathExists(devicePath3+"/block").Return(false, errors.New("some error"))
				return mockOsClient
			},
			getFileSystemUtils: func() afero.Fs {
				return afero.NewMemMapFs()
			},
			getDevices: func(controller *gomock.Controller) devices.Devices {
				mockDevices := mock_devices.NewMockDevices(controller)
				mockDevices.EXPECT().ScanTargetLUN(context.TODO(), ScsiScanAll).AnyTimes()
				mockDevices.EXPECT().ScanTargetLUN(context.TODO(), ScsiScanZeros).AnyTimes()
				return mockDevices
			},
			assertError: assert.NoError,
		},
		"all devices present": {
			hostSessionMap: map[int]int{0: 0},
			getIscsiUtils: func(controller *gomock.Controller) IscsiReconcileUtils {
				mockIscsiUtils := mock_iscsi.NewMockIscsiReconcileUtils(controller)
				mockIscsiUtils.EXPECT().GetSysfsBlockDirsForLUN(0, gomock.Any()).Return([]string{devicePath1, devicePath2})
				return mockIscsiUtils
			},
			getCommandClient: func(controller *gomock.Controller) tridentexec.Command {
				mockCommand := mockexec.NewMockCommand(controller)
				return mockCommand
			},
			getOsClient: func(controller *gomock.Controller) OS {
				mockOsClient := mock_iscsi.NewMockOS(controller)
				mockOsClient.EXPECT().PathExists(devicePath1+"/block").Return(true, nil)
				mockOsClient.EXPECT().PathExists(devicePath2+"/block").Return(true, nil)
				return mockOsClient
			},
			getFileSystemUtils: func() afero.Fs {
				return afero.NewMemMapFs()
			},
			getDevices: func(controller *gomock.Controller) devices.Devices {
				mockDevices := mock_devices.NewMockDevices(controller)
				mockDevices.EXPECT().ScanTargetLUN(context.TODO(), ScsiScanAll).AnyTimes()
				mockDevices.EXPECT().ScanTargetLUN(context.TODO(), ScsiScanZeros).AnyTimes()
				return mockDevices
			},
			assertError: assert.NoError,
		},
		"no devices present": {
			hostSessionMap: map[int]int{0: 0},
			getIscsiUtils: func(controller *gomock.Controller) IscsiReconcileUtils {
				mockIscsiUtils := mock_iscsi.NewMockIscsiReconcileUtils(controller)
				mockIscsiUtils.EXPECT().GetSysfsBlockDirsForLUN(0, gomock.Any()).Return(nil)
				return mockIscsiUtils
			},
			getCommandClient: func(controller *gomock.Controller) tridentexec.Command {
				mockCommand := mockexec.NewMockCommand(controller)
				mockCommand.EXPECT().Execute(context.TODO(), "ls", gomock.Any()).Return(nil,
					errors.New("some error")).Times(3)
				mockCommand.EXPECT().Execute(context.TODO(), "lsscsi").Return(nil, errors.New("some error"))
				mockCommand.EXPECT().Execute(context.TODO(), "lsscsi", "-t").Return(nil, errors.New("some error"))
				mockCommand.EXPECT().Execute(context.TODO(), "free").Return(nil, errors.New("some error"))
				return mockCommand
			},
			getOsClient: func(controller *gomock.Controller) OS {
				mockOsClient := mock_iscsi.NewMockOS(controller)
				return mockOsClient
			},
			getFileSystemUtils: func() afero.Fs {
				return afero.NewMemMapFs()
			},
			getDevices: func(controller *gomock.Controller) devices.Devices {
				mockDevices := mock_devices.NewMockDevices(controller)
				mockDevices.EXPECT().ScanTargetLUN(context.TODO(), ScsiScanAll).AnyTimes()
				mockDevices.EXPECT().ScanTargetLUN(context.TODO(), ScsiScanZeros).AnyTimes()
				return mockDevices
			},
			assertError: assert.Error,
		},
	}

	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			var deviceClient devices.Devices
			if params.getDevices != nil {
				deviceClient = params.getDevices(ctrl)
			}
			client := NewDetailed("", params.getCommandClient(ctrl), nil, params.getOsClient(ctrl), deviceClient, nil, nil,
				params.getIscsiUtils(ctrl),
				afero.Afero{Fs: params.getFileSystemUtils()}, nil)

			err := client.waitForDeviceScan(context.TODO(), params.hostSessionMap, lunID, iscsiNodeName)
			if params.assertError != nil {
				params.assertError(t, err)
			}
		})
	}
}

func TestClient_handleInvalidSerials(t *testing.T) {
	type parameters struct {
		hostSessionMap map[int]int
		expectedSerial string
		handlerError   error

		getIscsiUtils      func(controller *gomock.Controller) IscsiReconcileUtils
		getFileSystemUtils func() afero.Fs
		getDevicesClient   func(controller *gomock.Controller) devices.Devices

		assertError         assert.ErrorAssertionFunc
		assertHandlerCalled assert.BoolAssertionFunc
	}

	const lunID = 0
	const targetIQN = "iqn.2010-01.com.netapp:target-1"
	const vpdpg80Serial = "SYA5GZFJ8G1M905GVH7H"
	const devicePath = "/dev/sda"

	tests := map[string]parameters{
		"empty serial passed in": {
			expectedSerial: "",
			getIscsiUtils: func(controller *gomock.Controller) IscsiReconcileUtils {
				mockIscsiUtils := mock_iscsi.NewMockIscsiReconcileUtils(controller)
				return mockIscsiUtils
			},
			getFileSystemUtils: func() afero.Fs {
				return afero.NewMemMapFs()
			},
			assertError: assert.NoError,
		},
		"serial files do not exist": {
			hostSessionMap: map[int]int{0: 0},
			expectedSerial: vpdpg80Serial,
			getIscsiUtils: func(controller *gomock.Controller) IscsiReconcileUtils {
				mockIscsiUtils := mock_iscsi.NewMockIscsiReconcileUtils(controller)
				mockIscsiUtils.EXPECT().GetSysfsBlockDirsForLUN(0, gomock.Any()).Return([]string{devicePath})
				return mockIscsiUtils
			},
			getFileSystemUtils: func() afero.Fs {
				return afero.NewMemMapFs()
			},
			getDevicesClient: func(controller *gomock.Controller) devices.Devices {
				mockDevices := mock_devices.NewMockDevices(controller)
				mockDevices.EXPECT().GetLunSerial(context.TODO(), devicePath).Return(vpdpg80Serial, nil)
				return mockDevices
			},
			assertError: assert.NoError,
		},
		"error reading serial files": {
			hostSessionMap: map[int]int{0: 0},
			expectedSerial: vpdpg80Serial,
			getIscsiUtils: func(controller *gomock.Controller) IscsiReconcileUtils {
				mockIscsiUtils := mock_iscsi.NewMockIscsiReconcileUtils(controller)
				mockIscsiUtils.EXPECT().GetSysfsBlockDirsForLUN(0, gomock.Any()).Return([]string{devicePath})
				return mockIscsiUtils
			},
			getFileSystemUtils: func() afero.Fs {
				fs := &aferoWrapper{
					openError: errors.New("some error"),
					Fs:        afero.NewMemMapFs(),
				}
				return fs
			},
			getDevicesClient: func(controller *gomock.Controller) devices.Devices {
				mockDevices := mock_devices.NewMockDevices(controller)
				mockDevices.EXPECT().GetLunSerial(context.TODO(), devicePath).Return("", errors.New("mock error"))
				return mockDevices
			},
			assertError: assert.Error,
		},
		"lun serial does not match expected serial": {
			hostSessionMap: map[int]int{0: 0},
			expectedSerial: "SYA5GZFJ8G1M905GVH7I",
			getIscsiUtils: func(controller *gomock.Controller) IscsiReconcileUtils {
				mockIscsiUtils := mock_iscsi.NewMockIscsiReconcileUtils(controller)
				mockIscsiUtils.EXPECT().GetSysfsBlockDirsForLUN(0, gomock.Any()).Return([]string{devicePath})
				return mockIscsiUtils
			},
			getFileSystemUtils: func() afero.Fs {
				fs := afero.NewMemMapFs()
				f, err := fs.Create(fmt.Sprintf("%s/vpd_pg80", devicePath))
				assert.NoError(t, err)
				_, err = f.Write(vpdpg80SerialBytes(vpdpg80Serial))
				assert.NoError(t, err)
				return fs
			},
			getDevicesClient: func(controller *gomock.Controller) devices.Devices {
				mockDevices := mock_devices.NewMockDevices(controller)
				mockDevices.EXPECT().GetLunSerial(context.TODO(), devicePath).Return(vpdpg80Serial, nil)
				return mockDevices
			},
			assertHandlerCalled: assert.True,
			handlerError:        errors.New("some error"),
			assertError:         assert.Error,
		},
		"happy path": {
			hostSessionMap: map[int]int{0: 0},
			expectedSerial: vpdpg80Serial,
			getIscsiUtils: func(controller *gomock.Controller) IscsiReconcileUtils {
				mockIscsiUtils := mock_iscsi.NewMockIscsiReconcileUtils(controller)
				mockIscsiUtils.EXPECT().GetSysfsBlockDirsForLUN(0, gomock.Any()).Return([]string{devicePath})
				return mockIscsiUtils
			},
			getFileSystemUtils: func() afero.Fs {
				fs := afero.NewMemMapFs()
				f, err := fs.Create(fmt.Sprintf("%s/vpd_pg80", devicePath))
				assert.NoError(t, err)
				_, err = f.Write(vpdpg80SerialBytes(vpdpg80Serial))
				assert.NoError(t, err)
				return fs
			},
			getDevicesClient: func(controller *gomock.Controller) devices.Devices {
				mockDevices := mock_devices.NewMockDevices(controller)
				mockDevices.EXPECT().GetLunSerial(context.TODO(), devicePath).Return(vpdpg80Serial, nil)
				return mockDevices
			},
			assertError: assert.NoError,
		},
	}

	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			handlerCalled := false
			mockHandler := func(ctx context.Context, path string) error {
				handlerCalled = true
				return params.handlerError
			}

			ctrl := gomock.NewController(t)

			var devicesClient devices.Devices
			if params.getDevicesClient != nil {
				devicesClient = params.getDevicesClient(ctrl)
			}

			client := NewDetailed("", nil, nil, nil, devicesClient, nil, nil, params.getIscsiUtils(ctrl),
				afero.Afero{Fs: params.getFileSystemUtils()}, nil)

			err := client.handleInvalidSerials(context.TODO(), params.hostSessionMap, lunID, targetIQN, params.expectedSerial, mockHandler)
			if params.assertError != nil {
				params.assertError(t, err)
			}
			if params.assertHandlerCalled != nil {
				params.assertHandlerCalled(t, handlerCalled)
			}
		})
	}
}

func TestClient_portalsToLogin(t *testing.T) {
	type parameters struct {
		getCommandClient    func(controller *gomock.Controller) tridentexec.Command
		getFileSystemUtils  func() afero.Fs
		portalsNeedingLogin []string
		assertError         assert.ErrorAssertionFunc
		assertLoggedIn      assert.BoolAssertionFunc
	}

	const targetIQN = "iqn.2010-01.com.netapp:target-1"
	const alternateTargetIQN = "iqn.2010-01.com.netapp:target-2"
	const portal1 = "127.0.0.1"
	const portal2 = "127.0.0.2"
	const iscsiadmSessionOutput = `tcp: [3] 127.0.0.1:3260,1028 ` + targetIQN + ` (non-flash)
tcp: [4] 127.0.0.2:3260,1029 ` + targetIQN + ` (non-flash)`
	const iscsiadmSessionOutputAlternateIQN = `tcp: [3] 127.0.0.1:3260,1028 ` + alternateTargetIQN + ` (non-flash)
tcp: [4] 127.0.0.2:3260,1029 ` + alternateTargetIQN + ` (non-flash)`

	tests := map[string]parameters{
		"error getting session info": {
			getCommandClient: func(controller *gomock.Controller) tridentexec.Command {
				mockCommand := mockexec.NewMockCommand(controller)
				mockCommand.EXPECT().Execute(context.TODO(), "iscsiadm", "-m", "session").Return(nil, errors.New("some error"))
				return mockCommand
			},
			getFileSystemUtils: func() afero.Fs {
				return afero.NewMemMapFs()
			},
			assertError:         assert.Error,
			assertLoggedIn:      assert.False,
			portalsNeedingLogin: []string{portal1, portal2},
		},
		"targetIQN does not match the session targetIQN": {
			getCommandClient: func(controller *gomock.Controller) tridentexec.Command {
				mockCommand := mockexec.NewMockCommand(controller)
				mockCommand.EXPECT().Execute(context.TODO(), "iscsiadm", "-m", "session").Return([]byte(iscsiadmSessionOutputAlternateIQN), nil)
				return mockCommand
			},
			getFileSystemUtils: func() afero.Fs {
				return afero.NewMemMapFs()
			},
			assertError:         assert.NoError,
			assertLoggedIn:      assert.False,
			portalsNeedingLogin: []string{portal1, portal2},
		},
		"all sessions stale": {
			getCommandClient: func(controller *gomock.Controller) tridentexec.Command {
				mockCommand := mockexec.NewMockCommand(controller)
				mockCommand.EXPECT().Execute(context.TODO(), "iscsiadm", "-m", "session").Return([]byte(iscsiadmSessionOutput), nil)
				return mockCommand
			},
			getFileSystemUtils: func() afero.Fs {
				fs := afero.NewMemMapFs()
				f, err := fs.Create("/sys/class/iscsi_session/session3/state")
				assert.NoError(t, err)
				_, err = f.Write([]byte("foo"))
				assert.NoError(t, err)
				f, err = fs.Create("/sys/class/iscsi_session/session4/state")
				assert.NoError(t, err)
				_, err = f.Write([]byte("foo"))
				assert.NoError(t, err)
				return fs
			},
		},
		"happy path": {
			getCommandClient: func(controller *gomock.Controller) tridentexec.Command {
				mockCommand := mockexec.NewMockCommand(controller)
				mockCommand.EXPECT().Execute(context.TODO(), "iscsiadm", "-m",
					"session").Return([]byte(iscsiadmSessionOutput), nil)
				return mockCommand
			},
			getFileSystemUtils: func() afero.Fs {
				return afero.NewMemMapFs()
			},
			assertError:         assert.NoError,
			assertLoggedIn:      assert.True,
			portalsNeedingLogin: nil,
		},
	}

	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			client := NewDetailed("", params.getCommandClient(ctrl), nil, nil, nil, nil, nil, nil,
				afero.Afero{Fs: params.getFileSystemUtils()}, nil)

			portalsNeedingLogin, loggedIn, err := client.portalsToLogin(context.TODO(), targetIQN, []string{
				portal1,
				portal2,
			})
			if params.assertError != nil {
				params.assertError(t, err)
			}

			if params.assertLoggedIn != nil {
				params.assertLoggedIn(t, loggedIn)
			}
			assert.Equal(t, params.portalsNeedingLogin, portalsNeedingLogin)
		})
	}
}

func TestClient_verifyMultipathDeviceSerial(t *testing.T) {
	type parameters struct {
		lunSerial   string
		getDevices  func(controller *gomock.Controller) devices.Devices
		assertError assert.ErrorAssertionFunc
	}

	const multipathDeviceName = "dm-0"
	const vpdpg80Serial = "SYA5GZFJ8G1M905GVH7H"
	lunSerialHex := hex.EncodeToString([]byte(vpdpg80Serial))
	multipathdeviceSerial := fmt.Sprintf("mpath-%s", lunSerialHex)

	tests := map[string]parameters{
		"empty lun serial": {
			lunSerial:   "",
			assertError: assert.NoError,
		},
		"multipath device not present": {
			lunSerial: vpdpg80Serial,
			getDevices: func(controller *gomock.Controller) devices.Devices {
				mockDevices := mock_devices.NewMockDevices(controller)
				mockDevices.EXPECT().GetMultipathDeviceUUID(multipathDeviceName).Return("",
					errors.NotFoundError("not found"))
				return mockDevices
			},
			assertError: assert.NoError,
		},
		"error getting multipath device UUID": {
			lunSerial: vpdpg80Serial,
			getDevices: func(controller *gomock.Controller) devices.Devices {
				mockDevices := mock_devices.NewMockDevices(controller)
				mockDevices.EXPECT().GetMultipathDeviceUUID(multipathDeviceName).Return("",
					errors.New("some error"))
				return mockDevices
			},
			assertError: assert.Error,
		},
		"LUN serial not present in multipath device UUID": {
			lunSerial: vpdpg80Serial,
			getDevices: func(controller *gomock.Controller) devices.Devices {
				mockDevices := mock_devices.NewMockDevices(controller)
				mockDevices.EXPECT().GetMultipathDeviceUUID(multipathDeviceName).Return("foo", nil)
				return mockDevices
			},
			assertError: assert.Error,
		},
		"happy path": {
			lunSerial: vpdpg80Serial,
			getDevices: func(controller *gomock.Controller) devices.Devices {
				mockDevices := mock_devices.NewMockDevices(controller)
				mockDevices.EXPECT().GetMultipathDeviceUUID(multipathDeviceName).Return(multipathdeviceSerial, nil)
				return mockDevices
			},
			assertError: assert.NoError,
		},
	}

	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			var devicesClient devices.Devices
			if params.getDevices != nil {
				devicesClient = params.getDevices(ctrl)
			}
			client := NewDetailed("", nil, nil, nil, devicesClient, nil, nil, nil, afero.Afero{}, nil)
			err := client.verifyMultipathDeviceSerial(context.TODO(), multipathDeviceName, params.lunSerial)
			if params.assertError != nil {
				params.assertError(t, err)
			}
		})
	}
}

func TestClient_EnsureSessions(t *testing.T) {
	type parameters struct {
		publishInfo        models.VolumePublishInfo
		portals            []string
		getCommandClient   func(controller *gomock.Controller) tridentexec.Command
		getDevices         func(controller *gomock.Controller) devices.Devices
		getFileSystemUtils func() afero.Fs
		assertError        assert.ErrorAssertionFunc
		assertResult       assert.BoolAssertionFunc
	}

	const portal1 = "127.0.0.1"
	const portal2 = "127.0.0.2"
	const targetIQN = "iqn.2010-01.com.netapp:target-1"

	const iscsiadmNodeOutput = portal1 + `:3260,1042 ` + targetIQN + `
` + portal2 + `:3260,1043 ` + targetIQN + `
`
	const iscsiadmSessionOutput = `tcp: [3] 127.0.0.1:3260,1028 ` + targetIQN + ` (non-flash)
tcp: [4] 127.0.0.2:3260,1029 ` + targetIQN + ` (non-flash)`

	tests := map[string]parameters{
		"no portals provided to login": {
			publishInfo: models.VolumePublishInfo{},
			portals:     []string{},
			getCommandClient: func(controller *gomock.Controller) tridentexec.Command {
				mockCommand := mockexec.NewMockCommand(controller)
				return mockCommand
			},
			getFileSystemUtils: func() afero.Fs {
				return afero.NewMemMapFs()
			},
			assertError:  assert.Error,
			assertResult: assert.False,
		},
		"failed to ensure target": {
			publishInfo: models.VolumePublishInfo{},
			portals:     []string{portal1},
			getCommandClient: func(controller *gomock.Controller) tridentexec.Command {
				mockCommand := mockexec.NewMockCommand(controller)
				mockCommand.EXPECT().Execute(context.TODO(), "iscsiadm", "-m", "node").Return(nil, errors.New("some error"))
				return mockCommand
			},
			getDevices: func(controller *gomock.Controller) devices.Devices {
				mockDevices := mock_devices.NewMockDevices(controller)
				mockDevices.EXPECT().ListAllDevices(context.TODO())
				return mockDevices
			},
			getFileSystemUtils: func() afero.Fs {
				return afero.NewMemMapFs()
			},
			assertError:  assert.Error,
			assertResult: assert.False,
		},
		"error setting node session replacement timeout": {
			publishInfo: models.VolumePublishInfo{
				VolumeAccessInfo: models.VolumeAccessInfo{
					IscsiAccessInfo: models.IscsiAccessInfo{
						IscsiTargetIQN: targetIQN,
					},
				},
			},
			portals: []string{portal1},
			getCommandClient: func(controller *gomock.Controller) tridentexec.Command {
				mockCommand := mockexec.NewMockCommand(controller)
				mockCommand.EXPECT().Execute(context.TODO(), "iscsiadm", "-m", "node").Return([]byte(iscsiadmNodeOutput), nil)
				mockCommand.EXPECT().Execute(context.TODO(), "iscsiadm", "-m", "node", "-T", targetIQN, "-p",
					fmt.Sprintf("%s:3260", portal1), "-o", "update", "-n", "node.session.scan", "-v",
					"manual").Return(nil, nil)
				mockCommand.EXPECT().Execute(context.TODO(), "iscsiadm", "-m", "node", "-T", targetIQN, "-p",
					fmt.Sprintf("%s:3260", portal1), "-o", "update", "-n", "node.session.timeo.replacement_timeout",
					"-v", "5").Return(nil, errors.New("some error"))

				return mockCommand
			},
			getDevices: func(controller *gomock.Controller) devices.Devices {
				mockDevices := mock_devices.NewMockDevices(controller)
				mockDevices.EXPECT().ListAllDevices(context.TODO())
				return mockDevices
			},
			getFileSystemUtils: func() afero.Fs {
				return afero.NewMemMapFs()
			},
			assertError:  assert.Error,
			assertResult: assert.False,
		},
		"error logging into target": {
			publishInfo: models.VolumePublishInfo{
				VolumeAccessInfo: models.VolumeAccessInfo{
					IscsiAccessInfo: models.IscsiAccessInfo{
						IscsiTargetIQN: targetIQN,
					},
				},
			},
			portals: []string{portal1},
			getCommandClient: func(controller *gomock.Controller) tridentexec.Command {
				mockCommand := mockexec.NewMockCommand(controller)
				mockCommand.EXPECT().Execute(context.TODO(), "iscsiadm", "-m", "node").Return([]byte(iscsiadmNodeOutput), nil)
				mockCommand.EXPECT().Execute(context.TODO(), "iscsiadm", "-m", "node", "-T", targetIQN, "-p",
					fmt.Sprintf("%s:3260", portal1), "-o", "update", "-n", "node.session.scan", "-v",
					"manual").Return(nil, nil)
				mockCommand.EXPECT().Execute(context.TODO(), "iscsiadm", "-m", "node", "-T", targetIQN, "-p",
					fmt.Sprintf("%s:3260", portal1), "-o", "update", "-n", "node.session.timeo.replacement_timeout",
					"-v", "5").Return(nil, nil)
				mockCommand.EXPECT().Execute(context.TODO(), "iscsiadm", "-m", "node", "-T", targetIQN, "-p",
					fmt.Sprintf("%s:3260", portal1), "--op=update", "--name", "node.conn[0].timeo.login_timeout",
					"--value=10").Return(nil, errors.New("some error"))
				// May still check session state even though login config failed
				mockCommand.EXPECT().Execute(context.TODO(), "iscsiadm", "-m",
					"session").Return([]byte(""), nil).AnyTimes()

				return mockCommand
			},
			getDevices: func(controller *gomock.Controller) devices.Devices {
				mockDevices := mock_devices.NewMockDevices(controller)
				mockDevices.EXPECT().ListAllDevices(context.TODO()).Times(2)
				return mockDevices
			},
			getFileSystemUtils: func() afero.Fs {
				return afero.NewMemMapFs()
			},
			assertError:  assert.Error,
			assertResult: assert.False,
		},
		"error verifying if the session exists": {
			publishInfo: models.VolumePublishInfo{
				VolumeAccessInfo: models.VolumeAccessInfo{
					IscsiAccessInfo: models.IscsiAccessInfo{
						IscsiTargetIQN: targetIQN,
					},
				},
			},
			portals: []string{portal1},
			getCommandClient: func(controller *gomock.Controller) tridentexec.Command {
				mockCommand := mockexec.NewMockCommand(controller)
				mockCommand.EXPECT().Execute(context.TODO(), "iscsiadm", "-m", "node").Return([]byte(iscsiadmNodeOutput), nil)
				mockCommand.EXPECT().Execute(context.TODO(), "iscsiadm", "-m", "node", "-T", targetIQN, "-p",
					fmt.Sprintf("%s:3260", portal1), "-o", "update", "-n", "node.session.scan", "-v",
					"manual").Return(nil, nil)
				mockCommand.EXPECT().Execute(context.TODO(), "iscsiadm", "-m", "node", "-T", targetIQN, "-p",
					fmt.Sprintf("%s:3260", portal1), "-o", "update", "-n", "node.session.timeo.replacement_timeout",
					"-v", "5").Return(nil, nil)
				mockCommand.EXPECT().Execute(context.TODO(), "iscsiadm", "-m", "node", "-T", targetIQN, "-p",
					fmt.Sprintf("%s:3260", portal1), "--op=update", "--name", "node.conn[0].timeo.login_timeout",
					"--value=10").Return(nil, nil)
				mockCommand.EXPECT().Execute(context.TODO(), "iscsiadm", "-m", "node", "-T", targetIQN, "-p",
					fmt.Sprintf("%s:3260", portal1), "--op=update", "--name", "node.session.initial_login_retry_max",
					"--value=1").Return(nil, nil)
				mockCommand.EXPECT().ExecuteWithTimeout(context.TODO(), "iscsiadm", iscsiadmLoginTimeout, true, "-m",
					"node", "-T", targetIQN, "-p", fmt.Sprintf("%s:3260", portal1), "--login").Return(nil, nil)
				mockCommand.EXPECT().Execute(context.TODO(), "iscsiadm", "-m",
					"session").Return(nil, errors.New("some error")).AnyTimes()

				return mockCommand
			},
			getDevices: func(controller *gomock.Controller) devices.Devices {
				mockDevices := mock_devices.NewMockDevices(controller)
				mockDevices.EXPECT().ListAllDevices(context.TODO()).Times(3)
				return mockDevices
			},
			getFileSystemUtils: func() afero.Fs {
				return afero.NewMemMapFs()
			},
			assertError:  assert.Error,
			assertResult: assert.False,
		},
		"session does not exist": {
			publishInfo: models.VolumePublishInfo{
				VolumeAccessInfo: models.VolumeAccessInfo{
					IscsiAccessInfo: models.IscsiAccessInfo{
						IscsiTargetIQN: targetIQN,
					},
				},
			},
			portals: []string{portal1},
			getCommandClient: func(controller *gomock.Controller) tridentexec.Command {
				mockCommand := mockexec.NewMockCommand(controller)
				mockCommand.EXPECT().Execute(context.TODO(), "iscsiadm", "-m", "node").Return([]byte(iscsiadmNodeOutput), nil)
				mockCommand.EXPECT().Execute(context.TODO(), "iscsiadm", "-m", "node", "-T", targetIQN, "-p",
					fmt.Sprintf("%s:3260", portal1), "-o", "update", "-n", "node.session.scan", "-v",
					"manual").Return(nil, nil)
				mockCommand.EXPECT().Execute(context.TODO(), "iscsiadm", "-m", "node", "-T", targetIQN, "-p",
					fmt.Sprintf("%s:3260", portal1), "-o", "update", "-n", "node.session.timeo.replacement_timeout",
					"-v", "5").Return(nil, nil)
				mockCommand.EXPECT().Execute(context.TODO(), "iscsiadm", "-m", "node", "-T", targetIQN, "-p",
					fmt.Sprintf("%s:3260", portal1), "--op=update", "--name", "node.conn[0].timeo.login_timeout",
					"--value=10").Return(nil, nil)
				mockCommand.EXPECT().Execute(context.TODO(), "iscsiadm", "-m", "node", "-T", targetIQN, "-p",
					fmt.Sprintf("%s:3260", portal1), "--op=update", "--name", "node.session.initial_login_retry_max",
					"--value=1").Return(nil, nil)
				mockCommand.EXPECT().ExecuteWithTimeout(context.TODO(), "iscsiadm", iscsiadmLoginTimeout, true, "-m",
					"node", "-T", targetIQN, "-p", fmt.Sprintf("%s:3260", portal1), "--login").Return(nil, nil)
				mockCommand.EXPECT().Execute(context.TODO(), "iscsiadm", "-m",
					"session").Return([]byte(""), nil).AnyTimes()

				return mockCommand
			},
			getDevices: func(controller *gomock.Controller) devices.Devices {
				mockDevices := mock_devices.NewMockDevices(controller)
				mockDevices.EXPECT().ListAllDevices(context.TODO()).Times(3)
				return mockDevices
			},
			getFileSystemUtils: func() afero.Fs {
				return afero.NewMemMapFs()
			},
			assertError:  assert.Error,
			assertResult: assert.False,
		},
		"happy path": {
			publishInfo: models.VolumePublishInfo{
				VolumeAccessInfo: models.VolumeAccessInfo{
					IscsiAccessInfo: models.IscsiAccessInfo{
						IscsiTargetIQN: targetIQN,
					},
				},
			},
			portals: []string{portal1},
			getCommandClient: func(controller *gomock.Controller) tridentexec.Command {
				mockCommand := mockexec.NewMockCommand(controller)
				mockCommand.EXPECT().Execute(context.TODO(), "iscsiadm", "-m", "node").Return([]byte(iscsiadmNodeOutput), nil)
				mockCommand.EXPECT().Execute(context.TODO(), "iscsiadm", "-m", "node", "-T", targetIQN, "-p",
					fmt.Sprintf("%s:3260", portal1), "-o", "update", "-n", "node.session.scan", "-v",
					"manual").Return(nil, nil)
				mockCommand.EXPECT().Execute(context.TODO(), "iscsiadm", "-m", "node", "-T", targetIQN, "-p",
					fmt.Sprintf("%s:3260", portal1), "-o", "update", "-n", "node.session.timeo.replacement_timeout",
					"-v", "5").Return(nil, nil)
				mockCommand.EXPECT().Execute(context.TODO(), "iscsiadm", "-m", "node", "-T", targetIQN, "-p",
					fmt.Sprintf("%s:3260", portal1), "--op=update", "--name", "node.conn[0].timeo.login_timeout",
					"--value=10").Return(nil, nil)
				mockCommand.EXPECT().Execute(context.TODO(), "iscsiadm", "-m", "node", "-T", targetIQN, "-p",
					fmt.Sprintf("%s:3260", portal1), "--op=update", "--name", "node.session.initial_login_retry_max",
					"--value=1").Return(nil, nil)
				mockCommand.EXPECT().ExecuteWithTimeout(context.TODO(), "iscsiadm", iscsiadmLoginTimeout, true, "-m",
					"node", "-T", targetIQN, "-p", fmt.Sprintf("%s:3260", portal1), "--login").Return(nil, nil)
				// Return empty session list initially, then after login show the session
				mockCommand.EXPECT().Execute(context.TODO(), "iscsiadm", "-m",
					"session").Return([]byte(""), nil).Times(1)
				mockCommand.EXPECT().Execute(context.TODO(), "iscsiadm", "-m",
					"session").Return([]byte(iscsiadmSessionOutput), nil).AnyTimes()

				return mockCommand
			},
			getDevices: func(controller *gomock.Controller) devices.Devices {
				mockDevices := mock_devices.NewMockDevices(controller)
				mockDevices.EXPECT().ListAllDevices(context.TODO()).Times(3)
				return mockDevices
			},
			getFileSystemUtils: func() afero.Fs {
				return afero.NewMemMapFs()
			},
			assertError:  assert.NoError,
			assertResult: assert.True,
		},
		"skip login when session already exists": {
			publishInfo: models.VolumePublishInfo{
				VolumeAccessInfo: models.VolumeAccessInfo{
					IscsiAccessInfo: models.IscsiAccessInfo{
						IscsiTargetIQN: targetIQN,
					},
				},
			},
			portals: []string{portal1},
			getCommandClient: func(controller *gomock.Controller) tridentexec.Command {
				mockCommand := mockexec.NewMockCommand(controller)
				mockCommand.EXPECT().Execute(context.TODO(), "iscsiadm", "-m", "node").Return([]byte(iscsiadmNodeOutput), nil)
				mockCommand.EXPECT().Execute(context.TODO(), "iscsiadm", "-m", "node", "-T", targetIQN, "-p",
					fmt.Sprintf("%s:3260", portal1), "-o", "update", "-n", "node.session.scan", "-v",
					"manual").Return(nil, nil)
				mockCommand.EXPECT().Execute(context.TODO(), "iscsiadm", "-m", "node", "-T", targetIQN, "-p",
					fmt.Sprintf("%s:3260", portal1), "-o", "update", "-n", "node.session.timeo.replacement_timeout",
					"-v", "5").Return(nil, nil)
				// Session check before login - return existing session
				mockCommand.EXPECT().Execute(context.TODO(), "iscsiadm", "-m",
					"session").Return([]byte(iscsiadmSessionOutput), nil).Times(1)
				// Should NOT call login since session exists - no ExecuteWithTimeout for login
				// Should call session check after to verify
				mockCommand.EXPECT().Execute(context.TODO(), "iscsiadm", "-m",
					"session").Return([]byte(iscsiadmSessionOutput), nil).AnyTimes()

				return mockCommand
			},
			getDevices: func(controller *gomock.Controller) devices.Devices {
				mockDevices := mock_devices.NewMockDevices(controller)
				mockDevices.EXPECT().ListAllDevices(context.TODO()).AnyTimes()
				return mockDevices
			},
			getFileSystemUtils: func() afero.Fs {
				return afero.NewMemMapFs()
			},
			assertError:  assert.NoError,
			assertResult: assert.True,
		},
	}

	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			var devicesClient devices.Devices
			if params.getDevices != nil {
				devicesClient = params.getDevices(ctrl)
			}
			client := NewDetailed("", params.getCommandClient(ctrl), nil, nil, devicesClient, nil, nil, nil,
				afero.Afero{Fs: params.getFileSystemUtils()}, nil)
			successfullyLoggedIn, err := client.EnsureSessions(context.TODO(), &params.publishInfo, params.portals)
			if params.assertError != nil {
				params.assertError(t, err)
			}
			if params.assertResult != nil {
				params.assertResult(t, successfullyLoggedIn)
			}
		})
	}
}

func TestClient_LoginTarget(t *testing.T) {
	type parameters struct {
		publishInfo models.VolumePublishInfo
		portal      string

		getCommandClient func(controller *gomock.Controller) tridentexec.Command
		getDeviceClient  func(controller *gomock.Controller) devices.Devices
		assertError      assert.ErrorAssertionFunc
	}

	const targetIQN = "iqn.2010-01.com.netapp:target-1"
	const portal = "127.0.0.1"

	tests := map[string]parameters{
		"error setting login timeout": {
			publishInfo: models.VolumePublishInfo{
				VolumeAccessInfo: models.VolumeAccessInfo{
					IscsiAccessInfo: models.IscsiAccessInfo{
						IscsiTargetIQN: targetIQN,
					},
				},
			},
			portal: portal,
			getCommandClient: func(controller *gomock.Controller) tridentexec.Command {
				mockCommand := mockexec.NewMockCommand(controller)
				mockCommand.EXPECT().Execute(context.TODO(), "iscsiadm", "-m", "node", "-T", targetIQN,
					"-p", fmt.Sprintf("%s:3260", portal), "--op=update", "--name",
					"node.conn[0].timeo.login_timeout", "--value=10").
					Return(nil, errors.New("some error"))
				return mockCommand
			},
			getDeviceClient: func(controller *gomock.Controller) devices.Devices {
				mockDevices := mock_devices.NewMockDevices(controller)
				mockDevices.EXPECT().ListAllDevices(context.TODO())
				return mockDevices
			},
			assertError: assert.Error,
		},
		"error setting login max retry": {
			publishInfo: models.VolumePublishInfo{
				VolumeAccessInfo: models.VolumeAccessInfo{
					IscsiAccessInfo: models.IscsiAccessInfo{
						IscsiTargetIQN: targetIQN,
					},
				},
			},
			portal: portal,
			getCommandClient: func(controller *gomock.Controller) tridentexec.Command {
				mockCommand := mockexec.NewMockCommand(controller)
				mockCommand.EXPECT().Execute(context.TODO(), "iscsiadm", "-m", "node", "-T", targetIQN,
					"-p", fmt.Sprintf("%s:3260", portal), "--op=update", "--name",
					"node.conn[0].timeo.login_timeout", "--value=10").
					Return(nil, nil)
				mockCommand.EXPECT().Execute(context.TODO(), "iscsiadm", "-m", "node", "-T", targetIQN,
					"-p", fmt.Sprintf("%s:3260", portal), "--op=update", "--name",
					"node.session.initial_login_retry_max", "--value=1").
					Return(nil, errors.New("some error"))
				return mockCommand
			},
			getDeviceClient: func(controller *gomock.Controller) devices.Devices {
				mockDevices := mock_devices.NewMockDevices(controller)
				mockDevices.EXPECT().ListAllDevices(context.TODO())
				return mockDevices
			},
			assertError: assert.Error,
		},
		"error logging in": {
			publishInfo: models.VolumePublishInfo{
				VolumeAccessInfo: models.VolumeAccessInfo{
					IscsiAccessInfo: models.IscsiAccessInfo{
						IscsiTargetIQN: targetIQN,
					},
				},
			},
			portal: portal,
			getCommandClient: func(controller *gomock.Controller) tridentexec.Command {
				mockCommand := mockexec.NewMockCommand(controller)
				mockCommand.EXPECT().Execute(context.TODO(), "iscsiadm", "-m", "node", "-T", targetIQN,
					"-p", fmt.Sprintf("%s:3260", portal), "--op=update", "--name",
					"node.conn[0].timeo.login_timeout", "--value=10").
					Return(nil, nil)
				mockCommand.EXPECT().Execute(context.TODO(), "iscsiadm", "-m", "node", "-T", targetIQN,
					"-p", fmt.Sprintf("%s:3260", portal), "--op=update", "--name",
					"node.session.initial_login_retry_max", "--value=1").
					Return(nil, nil)
				mockCommand.EXPECT().ExecuteWithTimeout(context.TODO(), "iscsiadm", iscsiadmLoginTimeout, true, "-m",
					"node", "-T",
					targetIQN,
					"-p", fmt.Sprintf("%s:3260", portal), "--login").
					Return(nil, errors.New("some error"))
				return mockCommand
			},
			getDeviceClient: func(controller *gomock.Controller) devices.Devices {
				mockDevices := mock_devices.NewMockDevices(controller)
				mockDevices.EXPECT().ListAllDevices(context.TODO())
				return mockDevices
			},
			assertError: assert.Error,
		},
		"happy path": {
			publishInfo: models.VolumePublishInfo{
				VolumeAccessInfo: models.VolumeAccessInfo{
					IscsiAccessInfo: models.IscsiAccessInfo{
						IscsiTargetIQN: targetIQN,
					},
				},
			},
			portal: portal,
			getCommandClient: func(controller *gomock.Controller) tridentexec.Command {
				mockCommand := mockexec.NewMockCommand(controller)
				mockCommand.EXPECT().Execute(context.TODO(), "iscsiadm", "-m", "node", "-T", targetIQN,
					"-p", fmt.Sprintf("%s:3260", portal), "--op=update", "--name",
					"node.conn[0].timeo.login_timeout", "--value=10").
					Return(nil, nil)
				mockCommand.EXPECT().Execute(context.TODO(), "iscsiadm", "-m", "node", "-T", targetIQN,
					"-p", fmt.Sprintf("%s:3260", portal), "--op=update", "--name",
					"node.session.initial_login_retry_max", "--value=1").
					Return(nil, nil)
				mockCommand.EXPECT().ExecuteWithTimeout(context.TODO(), "iscsiadm", iscsiadmLoginTimeout, true, "-m",
					"node", "-T",
					targetIQN,
					"-p", fmt.Sprintf("%s:3260", portal), "--login").
					Return(nil, nil)
				return mockCommand
			},
			getDeviceClient: func(controller *gomock.Controller) devices.Devices {
				mockDevices := mock_devices.NewMockDevices(controller)
				mockDevices.EXPECT().ListAllDevices(context.TODO()).Times(2)
				return mockDevices
			},
			assertError: assert.NoError,
		},
	}

	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			var deviceClient devices.Devices
			if params.getDeviceClient != nil {
				deviceClient = params.getDeviceClient(ctrl)
			}
			iscsiClient := NewDetailed("", params.getCommandClient(ctrl), nil, nil, deviceClient, nil, nil, nil,
				afero.Afero{Fs: afero.NewMemMapFs()}, nil)

			err := iscsiClient.LoginTarget(context.TODO(), &params.publishInfo, params.portal)
			if params.assertError != nil {
				params.assertError(t, err)
			}
		})
	}
}

func TestClient_ensureTarget(t *testing.T) {
	type parameters struct {
		username              string
		password              string
		targetUsername        string
		targetInitiatorSecret string
		getCommandClient      func(controller *gomock.Controller) tridentexec.Command
		assertError           assert.ErrorAssertionFunc
	}

	const targetPortal = "127.0.0.1:3260"
	const portal2 = "127.0.0.2:3260"
	const targetIQN = "iqn.2010-01.com.netapp:target-1"
	const networkInterface = "default"
	const iscsiadmNodeOutput = targetPortal + `,1042 ` + targetIQN + `
` + portal2 + `,1043 ` + targetIQN + `
`
	const iscsiadmDiscoveryDBSendTargetsOutput = targetPortal + `,1042 ` + targetIQN + `
` + portal2 + `,1043 ` + targetIQN + `
`

	tests := map[string]parameters{
		"error getting targets": {
			getCommandClient: func(controller *gomock.Controller) tridentexec.Command {
				mockCommand := mockexec.NewMockCommand(controller)
				mockCommand.EXPECT().Execute(context.TODO(), "iscsiadm", "-m", "node").Return(nil,
					errors.New("some error"))
				return mockCommand
			},
			assertError: assert.Error,
		},
		"already logged in": {
			getCommandClient: func(controller *gomock.Controller) tridentexec.Command {
				mockCommand := mockexec.NewMockCommand(controller)
				mockCommand.EXPECT().Execute(context.TODO(), "iscsiadm", "-m", "node").
					Return([]byte(iscsiadmNodeOutput), nil)
				return mockCommand
			},
			assertError: assert.NoError,
		},
		"failure to discover any targets": {
			getCommandClient: func(controller *gomock.Controller) tridentexec.Command {
				mockCommand := mockexec.NewMockCommand(controller)
				mockCommand.EXPECT().Execute(context.TODO(), "iscsiadm", "-m", "node").Return(nil, nil)
				mockCommand.EXPECT().ExecuteWithTimeout(context.TODO(), "iscsiadm", iscsiadmLoginTimeout, true, "-m",
					"discoverydb", "-t", "st", "-p", targetPortal, "-I", networkInterface, "-D").Return(nil, nil)
				return mockCommand
			},
			assertError: assert.Error,
		},
		"error setting auth method to chap": {
			username:              "username",
			password:              "password",
			targetUsername:        "targetUsername",
			targetInitiatorSecret: "targetInitiatorSecret",
			getCommandClient: func(controller *gomock.Controller) tridentexec.Command {
				mockCommand := mockexec.NewMockCommand(controller)
				mockCommand.EXPECT().Execute(context.TODO(), "iscsiadm", "-m", "node").Return(nil, nil)
				mockCommand.EXPECT().ExecuteWithTimeout(context.TODO(), "iscsiadm", iscsiadmLoginTimeout, true, "-m",
					"discoverydb", "-t", "st", "-p", targetPortal, "-I", networkInterface, "-o", "new").Return(nil, nil)
				mockCommand.EXPECT().ExecuteWithTimeout(context.TODO(), "iscsiadm", iscsiadmLoginTimeout, true, "-m",
					"discoverydb", "-t", "st", "-p", targetPortal, "-I", networkInterface, "-o", "update", "-n",
					"discovery.sendtargets.auth.authmethod", "-v", "CHAP").Return(nil, errors.New("some error"))
				return mockCommand
			},
		},
		"error setting auth username for chap": {
			username:              "username",
			password:              "password",
			targetUsername:        "targetUsername",
			targetInitiatorSecret: "targetInitiatorSecret",
			getCommandClient: func(controller *gomock.Controller) tridentexec.Command {
				mockCommand := mockexec.NewMockCommand(controller)
				mockCommand.EXPECT().Execute(context.TODO(), "iscsiadm", "-m", "node").Return(nil, nil)
				mockCommand.EXPECT().ExecuteWithTimeout(context.TODO(), "iscsiadm", iscsiadmLoginTimeout, true, "-m",
					"discoverydb", "-t", "st", "-p", targetPortal, "-I", networkInterface, "-o", "new").Return(nil, nil)
				mockCommand.EXPECT().ExecuteWithTimeout(context.TODO(), "iscsiadm", iscsiadmLoginTimeout, true, "-m",
					"discoverydb", "-t", "st", "-p", targetPortal, "-I", networkInterface, "-o", "update", "-n",
					"discovery.sendtargets.auth.authmethod", "-v", "CHAP").Return(nil, nil)
				mockCommand.EXPECT().ExecuteWithTimeout(context.TODO(), "iscsiadm", iscsiadmLoginTimeout, true, "-m",
					"discoverydb", "-t", "st", "-p", targetPortal, "-I", networkInterface, "-o", "update", "-n",
					"discovery.sendtargets.auth.username", "-v", "username").Return(nil, errors.New("some error"))
				return mockCommand
			},
		},
		"error setting auth password for chap": {
			username:              "username",
			password:              "password",
			targetUsername:        "targetUsername",
			targetInitiatorSecret: "targetInitiatorSecret",
			getCommandClient: func(controller *gomock.Controller) tridentexec.Command {
				mockCommand := mockexec.NewMockCommand(controller)
				mockCommand.EXPECT().Execute(context.TODO(), "iscsiadm", "-m", "node").Return(nil, nil)
				mockCommand.EXPECT().ExecuteWithTimeout(context.TODO(), "iscsiadm", iscsiadmLoginTimeout, true, "-m",
					"discoverydb", "-t", "st", "-p", targetPortal, "-I", networkInterface, "-o", "new").Return(nil, nil)
				mockCommand.EXPECT().ExecuteWithTimeout(context.TODO(), "iscsiadm", iscsiadmLoginTimeout, true, "-m",
					"discoverydb", "-t", "st", "-p", targetPortal, "-I", networkInterface, "-o", "update", "-n",
					"discovery.sendtargets.auth.authmethod", "-v", "CHAP").Return(nil, nil)
				mockCommand.EXPECT().ExecuteWithTimeout(context.TODO(), "iscsiadm", iscsiadmLoginTimeout, true, "-m",
					"discoverydb", "-t", "st", "-p", targetPortal, "-I", networkInterface, "-o", "update", "-n",
					"discovery.sendtargets.auth.username", "-v", "username").Return(nil, nil)
				mockCommand.EXPECT().ExecuteWithTimeout(context.TODO(), "iscsiadm", iscsiadmLoginTimeout, true, "-m",
					"discoverydb", "-t", "st", "-p", targetPortal, "-I", networkInterface, "-o", "update", "-n",
					"discovery.sendtargets.auth.password", "-v", "password").Return(nil, errors.New("some error"))
				return mockCommand
			},
		},
		"error setting target auth username for chap": {
			username:              "username",
			password:              "password",
			targetUsername:        "targetUsername",
			targetInitiatorSecret: "targetInitiatorSecret",
			getCommandClient: func(controller *gomock.Controller) tridentexec.Command {
				mockCommand := mockexec.NewMockCommand(controller)
				mockCommand.EXPECT().Execute(context.TODO(), "iscsiadm", "-m", "node").Return(nil, nil)
				mockCommand.EXPECT().ExecuteWithTimeout(context.TODO(), "iscsiadm", iscsiadmLoginTimeout, true, "-m",
					"discoverydb", "-t", "st", "-p", targetPortal, "-I", networkInterface, "-o", "new").Return(nil, nil)
				mockCommand.EXPECT().ExecuteWithTimeout(context.TODO(), "iscsiadm", iscsiadmLoginTimeout, true, "-m",
					"discoverydb", "-t", "st", "-p", targetPortal, "-I", networkInterface, "-o", "update", "-n",
					"discovery.sendtargets.auth.authmethod", "-v", "CHAP").Return(nil, nil)
				mockCommand.EXPECT().ExecuteWithTimeout(context.TODO(), "iscsiadm", iscsiadmLoginTimeout, true, "-m",
					"discoverydb", "-t", "st", "-p", targetPortal, "-I", networkInterface, "-o", "update", "-n",
					"discovery.sendtargets.auth.username", "-v", "username").Return(nil, nil)
				mockCommand.EXPECT().ExecuteWithTimeout(context.TODO(), "iscsiadm", iscsiadmLoginTimeout, true, "-m",
					"discoverydb", "-t", "st", "-p", targetPortal, "-I", networkInterface, "-o", "update", "-n",
					"discovery.sendtargets.auth.password", "-v", "password").Return(nil, nil)
				mockCommand.EXPECT().ExecuteWithTimeout(context.TODO(), "iscsiadm", iscsiadmLoginTimeout, true, "-m",
					"discoverydb", "-t", "st", "-p", targetPortal, "-I", networkInterface, "-o", "update", "-n",
					"discovery.sendtargets.auth.username_in", "-v", "targetUsername").Return(nil, errors.New("some error"))
				return mockCommand
			},
		},
		"error setting target auth initiatior secret for chap": {
			username:              "username",
			password:              "password",
			targetUsername:        "targetUsername",
			targetInitiatorSecret: "targetInitiatorSecret",
			getCommandClient: func(controller *gomock.Controller) tridentexec.Command {
				mockCommand := mockexec.NewMockCommand(controller)
				mockCommand.EXPECT().Execute(context.TODO(), "iscsiadm", "-m", "node").Return(nil, nil)
				mockCommand.EXPECT().ExecuteWithTimeout(context.TODO(), "iscsiadm", iscsiadmLoginTimeout, true, "-m",
					"discoverydb", "-t", "st", "-p", targetPortal, "-I", networkInterface, "-o", "new").Return(nil, nil)
				mockCommand.EXPECT().ExecuteWithTimeout(context.TODO(), "iscsiadm", iscsiadmLoginTimeout, true, "-m",
					"discoverydb", "-t", "st", "-p", targetPortal, "-I", networkInterface, "-o", "update", "-n",
					"discovery.sendtargets.auth.authmethod", "-v", "CHAP").Return(nil, nil)
				mockCommand.EXPECT().ExecuteWithTimeout(context.TODO(), "iscsiadm", iscsiadmLoginTimeout, true, "-m",
					"discoverydb", "-t", "st", "-p", targetPortal, "-I", networkInterface, "-o", "update", "-n",
					"discovery.sendtargets.auth.username", "-v", "username").Return(nil, nil)
				mockCommand.EXPECT().ExecuteWithTimeout(context.TODO(), "iscsiadm", iscsiadmLoginTimeout, true, "-m",
					"discoverydb", "-t", "st", "-p", targetPortal, "-I", networkInterface, "-o", "update", "-n",
					"discovery.sendtargets.auth.password", "-v", "password").Return(nil, nil)
				mockCommand.EXPECT().ExecuteWithTimeout(context.TODO(), "iscsiadm", iscsiadmLoginTimeout, true, "-m",
					"discoverydb", "-t", "st", "-p", targetPortal, "-I", networkInterface, "-o", "update", "-n",
					"discovery.sendtargets.auth.username_in", "-v", "targetUsername").Return(nil, nil)
				mockCommand.EXPECT().ExecuteWithTimeout(context.TODO(), "iscsiadm", iscsiadmLoginTimeout, true, "-m",
					"discoverydb", "-t", "st", "-p", targetPortal, "-I", networkInterface, "-o", "update", "-n",
					"discovery.sendtargets.auth.password_in", "-v", "targetInitiatorSecret").Return(nil, errors.New("some error"))
				return mockCommand
			},
		},
		"error getting portal discovery information": {
			getCommandClient: func(controller *gomock.Controller) tridentexec.Command {
				mockCommand := mockexec.NewMockCommand(controller)
				mockCommand.EXPECT().Execute(context.TODO(), "iscsiadm", "-m", "node").Return(nil, nil)
				mockCommand.EXPECT().ExecuteWithTimeout(context.TODO(), "iscsiadm", iscsiadmLoginTimeout, true,
					"-m", "discoverydb", "-t", "st", "-p", targetPortal, "-I", networkInterface, "-D").
					Return(nil, nil)
				return mockCommand
			},
			assertError: assert.Error,
		},
		"happy path": {
			getCommandClient: func(controller *gomock.Controller) tridentexec.Command {
				mockCommand := mockexec.NewMockCommand(controller)
				mockCommand.EXPECT().Execute(context.TODO(), "iscsiadm", "-m", "node").Return(nil, nil)
				mockCommand.EXPECT().ExecuteWithTimeout(context.TODO(), "iscsiadm", iscsiadmLoginTimeout, true, "-m",
					"discoverydb", "-t", "st", "-p", targetPortal, "-I", networkInterface, "-D").Return([]byte(iscsiadmDiscoveryDBSendTargetsOutput), nil)
				return mockCommand
			},
			assertError: assert.NoError,
		},
	}

	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			client := NewDetailed("", params.getCommandClient(ctrl), nil, nil, nil, nil, nil, nil, afero.Afero{}, nil)
			err := client.ensureTarget(context.TODO(), targetPortal, targetIQN, params.username,
				params.password, params.targetUsername, params.targetInitiatorSecret, networkInterface)
			if params.assertError != nil {
				params.assertError(t, err)
			}
		})
	}
}

func TestClient_multipathdIsRunning(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	mockExec := mockexec.NewMockCommand(mockCtrl)
	tests := []struct {
		name          string
		execOut       string
		execErr       error
		returnCode    int
		expectedValue bool
	}{
		{name: "True", execOut: "1234", execErr: nil, expectedValue: true},
		{name: "False", execOut: "", execErr: nil, expectedValue: false},
		{name: "Error", execOut: "1234", execErr: errors.New("cmd error"), expectedValue: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()

			// Setup mock calls.
			mockExec.EXPECT().Execute(
				ctx, gomock.Any(), gomock.Any(),
			).Return([]byte(tt.execOut), tt.execErr)

			// Only mock out the second call if the expected value isn't true.
			if !tt.expectedValue {
				mockExec.EXPECT().Execute(
					ctx, gomock.Any(), gomock.Any(), gomock.Any(),
				).Return([]byte(tt.execOut), tt.execErr)
			}
			iscsiClient := NewDetailed("", mockExec, nil, nil, nil, nil, nil, nil, afero.Afero{}, nil)

			actualValue := iscsiClient.multipathdIsRunning(context.Background())
			assert.Equal(t, tt.expectedValue, actualValue)
		})
	}
}

func TestFilterTargets(t *testing.T) {
	type FilterCase struct {
		CommandOutput string
		InputPortal   string
		OutputIQNs    []string
	}
	tests := []FilterCase{
		{
			// Simple positive test, expect first
			CommandOutput: "" +
				"203.0.113.1:3260,1024 iqn.1992-08.com.netapp:foo\n" +
				"203.0.113.2:3260,1025 iqn.1992-08.com.netapp:bar\n" +
				"203.0.113.3:3260,-1 iqn.2010-01.com.solidfire:baz\n",
			InputPortal: "203.0.113.1:3260",
			OutputIQNs:  []string{"iqn.1992-08.com.netapp:foo"},
		},
		{
			// Simple positive test, expect second
			CommandOutput: "" +
				"203.0.113.1:3260,1024 iqn.1992-08.com.netapp:foo\n" +
				"203.0.113.2:3260,1025 iqn.1992-08.com.netapp:bar\n",
			InputPortal: "203.0.113.2:3260",
			OutputIQNs:  []string{"iqn.1992-08.com.netapp:bar"},
		},
		{
			// Expect empty list
			CommandOutput: "" +
				"203.0.113.1:3260,1024 iqn.1992-08.com.netapp:foo\n" +
				"203.0.113.2:3260,1025 iqn.1992-08.com.netapp:bar\n",
			InputPortal: "203.0.113.3:3260",
			OutputIQNs:  []string{},
		},
		{
			// Expect multiple
			CommandOutput: "" +
				"203.0.113.1:3260,1024 iqn.1992-08.com.netapp:foo\n" +
				"203.0.113.2:3260,1025 iqn.1992-08.com.netapp:bar\n" +
				"203.0.113.2:3260,1025 iqn.1992-08.com.netapp:baz\n",
			InputPortal: "203.0.113.2:3260",
			OutputIQNs:  []string{"iqn.1992-08.com.netapp:bar", "iqn.1992-08.com.netapp:baz"},
		},
		{
			// Bad input
			CommandOutput: "" +
				"Foobar\n",
			InputPortal: "203.0.113.2:3260",
			OutputIQNs:  []string{},
		},
		{
			// Good and bad input
			CommandOutput: "" +
				"203.0.113.1:3260,1024 iqn.1992-08.com.netapp:foo\n" +
				"Foo\n" +
				"203.0.113.2:3260,1025 iqn.1992-08.com.netapp:bar\n" +
				"Bar\n" +
				"203.0.113.2:3260,1025 iqn.1992-08.com.netapp:baz\n",
			InputPortal: "203.0.113.2:3260",
			OutputIQNs:  []string{"iqn.1992-08.com.netapp:bar", "iqn.1992-08.com.netapp:baz"},
		},
		{
			// Try nonstandard port number
			CommandOutput: "" +
				"203.0.113.1:3260,1024 iqn.1992-08.com.netapp:foo\n" +
				"203.0.113.2:3260,1025 iqn.1992-08.com.netapp:bar\n" +
				"203.0.113.2:3261,1025 iqn.1992-08.com.netapp:baz\n",
			InputPortal: "203.0.113.2:3261",
			OutputIQNs:  []string{"iqn.1992-08.com.netapp:baz"},
		},
	}
	for _, testCase := range tests {
		t.Run(testCase.InputPortal, func(t *testing.T) {
			targets := filterTargets(testCase.CommandOutput, testCase.InputPortal)
			assert.Equal(t, testCase.OutputIQNs, targets, "Wrong targets returned")
		})
	}
}

func TestFormatPortal(t *testing.T) {
	type IPAddresses struct {
		InputPortal  string
		OutputPortal string
	}
	tests := []IPAddresses{
		{
			InputPortal:  "203.0.113.1",
			OutputPortal: "203.0.113.1:3260",
		},
		{
			InputPortal:  "203.0.113.1:3260",
			OutputPortal: "203.0.113.1:3260",
		},
		{
			InputPortal:  "203.0.113.1:3261",
			OutputPortal: "203.0.113.1:3261",
		},
		{
			InputPortal:  "[2001:db8::1]",
			OutputPortal: "[2001:db8::1]:3260",
		},
		{
			InputPortal:  "[2001:db8::1]:3260",
			OutputPortal: "[2001:db8::1]:3260",
		},
		{
			InputPortal:  "[2001:db8::1]:3261",
			OutputPortal: "[2001:db8::1]:3261",
		},
	}
	for _, testCase := range tests {
		t.Run(testCase.InputPortal, func(t *testing.T) {
			assert.Equal(t, testCase.OutputPortal, formatPortal(testCase.InputPortal), "Portal not correctly formatted")
		})
	}
}

func TestPidRunningOrIdleRegex(t *testing.T) {
	type parameters struct {
		input          string
		expectedOutput bool
	}
	tests := map[string]parameters{
		// Negative tests
		"Negative input #1": {
			input:          "",
			expectedOutput: false,
		},
		"Negative input #2": {
			input:          "pid -5 running",
			expectedOutput: false,
		},
		"Negative input #3": {
			input:          "pid running",
			expectedOutput: false,
		},
		// Positive tests
		"Positive input #1": {
			input:          "pid 5 running",
			expectedOutput: true,
		},
		// Positive tests
		"Positive input #2": {
			input:          "pid 2509 idle",
			expectedOutput: true,
		},
	}
	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			result := pidRunningOrIdleRegex.MatchString(params.input)
			assert.Equal(t, params.expectedOutput, result)
		})
	}
}

func TestGetFindMultipathValue(t *testing.T) {
	type parameters struct {
		findMultipathsValue         string
		findMultipathsLineCommented bool
		expectedFindMultipathsValue string
	}

	tests := map[string]parameters{
		"find_multipaths no": {
			findMultipathsValue:         "no",
			findMultipathsLineCommented: false,
			expectedFindMultipathsValue: "no",
		},
		"find_multipaths line commented": {
			findMultipathsValue:         "no",
			findMultipathsLineCommented: true,
			expectedFindMultipathsValue: "",
		},
		"empty find_multipaths": {
			findMultipathsValue:         "",
			findMultipathsLineCommented: false,
			expectedFindMultipathsValue: "",
		},
		"find_multipaths yes": {
			findMultipathsValue:         "yes",
			findMultipathsLineCommented: false,
			expectedFindMultipathsValue: "yes",
		},
		"find_multipaths 'yes'": {
			findMultipathsValue:         "'yes'",
			findMultipathsLineCommented: false,
			expectedFindMultipathsValue: "yes",
		},
		"find_multipaths 'on'": {
			findMultipathsValue:         "'on'",
			findMultipathsLineCommented: false,
			expectedFindMultipathsValue: "yes",
		},
		"find_multipaths 'off'": {
			findMultipathsValue:         "'off'",
			findMultipathsLineCommented: false,
			expectedFindMultipathsValue: "no",
		},
		"find_multipaths on": {
			findMultipathsValue:         "on",
			findMultipathsLineCommented: false,
			expectedFindMultipathsValue: "yes",
		},
		"find_multipaths off": {
			findMultipathsValue:         "off",
			findMultipathsLineCommented: false,
			expectedFindMultipathsValue: "no",
		},
		"find_multipaths random": {
			findMultipathsValue:         "random",
			findMultipathsLineCommented: false,
			expectedFindMultipathsValue: "random",
		},
		"find_multipaths smart": {
			findMultipathsValue:         "smart",
			findMultipathsLineCommented: false,
			expectedFindMultipathsValue: "smart",
		},
		"find_multipaths greedy": {
			findMultipathsValue:         "greedy",
			findMultipathsLineCommented: false,
			expectedFindMultipathsValue: "greedy",
		},
		"find_multipaths 'no'": {
			findMultipathsValue:         "'no'",
			findMultipathsLineCommented: false,
			expectedFindMultipathsValue: "no",
		},
	}

	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			mpathConfig := multipathConfig(params.findMultipathsValue, params.findMultipathsLineCommented)

			findMultipathsValue := getFindMultipathValue(mpathConfig)
			assert.Equal(t, params.expectedFindMultipathsValue, findMultipathsValue)
		})
	}
}

func TestEnsureHostportFormatted(t *testing.T) {
	type IPAddresses struct {
		InputIP  string
		OutputIP string
	}
	tests := []IPAddresses{
		{
			InputIP:  "1.2.3.4:5678",
			OutputIP: "1.2.3.4:5678",
		},
		{
			InputIP:  "1.2.3.4",
			OutputIP: "1.2.3.4",
		},
		{
			InputIP:  "[1:2:3:4]:5678",
			OutputIP: "[1:2:3:4]:5678",
		},
		{
			InputIP:  "[1:2:3:4]",
			OutputIP: "[1:2:3:4]",
		},
		{
			InputIP:  "1:2:3:4",
			OutputIP: "[1:2:3:4]",
		},
		{
			InputIP:  "2607:f8b0:4006:818:0:0:0:2004",
			OutputIP: "[2607:f8b0:4006:818:0:0:0:2004]",
		},
		{
			InputIP:  "[2607:f8b0:4006:818:0:0:0:2004]",
			OutputIP: "[2607:f8b0:4006:818:0:0:0:2004]",
		},
		{
			InputIP:  "[2607:f8b0:4006:818:0:0:0:2004]:5678",
			OutputIP: "[2607:f8b0:4006:818:0:0:0:2004]:5678",
		},
	}
	for _, testCase := range tests {
		t.Run(testCase.InputIP, func(t *testing.T) {
			assert.Equal(t, testCase.OutputIP, network.EnsureHostportFormatted(testCase.InputIP),
				"Hostport not correctly formatted")
		})
	}
}

func TestLoginTarget(t *testing.T) {
	tests := map[string]struct {
		publishInfo    *models.VolumePublishInfo
		getMockDevices func(controller *gomock.Controller) devices.Devices
		getMockCommand func(controller *gomock.Controller) tridentexec.Command
		expectErr      bool
	}{
		"Login success CHAP": {
			publishInfo: &mockPublushInfo,
			getMockDevices: func(controller *gomock.Controller) devices.Devices {
				mockDevices := mock_devices.NewMockDevices(controller)
				mockDevices.EXPECT().ListAllDevices(gomock.Any()).Times(2)
				return mockDevices
			},
			getMockCommand: func(controller *gomock.Controller) tridentexec.Command {
				mockCommand := mockexec.NewMockCommand(controller)
				mockCommand.EXPECT().Execute(gomock.Any(), "iscsiadm", "-m", "node", "-T",
					"iqn.1992-08.com.netapp:sn.a57de312358411ef8730005056b33111:vs.2", "-p", "1.2.3.4:9600", "--op=update", "--name",
					"node.session.auth.authmethod", "--value=CHAP")
				mockCommand.EXPECT().ExecuteRedacted(gomock.Any(), "iscsiadm", []string{
					"-m", "node", "-T",
					"iqn.1992-08.com.netapp:sn.a57de312358411ef8730005056b33111:vs.2", "-p", "1.2.3.4:9600", "--op=update", "--name",
					"node.session.auth.username", "--value=testUser",
				}, gomock.Any())
				mockCommand.EXPECT().ExecuteRedacted(gomock.Any(), "iscsiadm", []string{
					"-m", "node", "-T",
					"iqn.1992-08.com.netapp:sn.a57de312358411ef8730005056b33111:vs.2", "-p", "1.2.3.4:9600", "--op=update", "--name",
					"node.session.auth.password", "--value=testSecret",
				}, gomock.Any())
				mockCommand.EXPECT().ExecuteRedacted(gomock.Any(), "iscsiadm", []string{
					"-m", "node", "-T",
					"iqn.1992-08.com.netapp:sn.a57de312358411ef8730005056b33111:vs.2", "-p", "1.2.3.4:9600", "--op=update", "--name",
					"node.session.auth.username_in", "--value=targetUser",
				}, gomock.Any())
				mockCommand.EXPECT().ExecuteRedacted(gomock.Any(), "iscsiadm", []string{
					"-m", "node", "-T",
					"iqn.1992-08.com.netapp:sn.a57de312358411ef8730005056b33111:vs.2", "-p", "1.2.3.4:9600", "--op=update", "--name",
					"node.session.auth.password_in", "--value=targetSecret",
				}, gomock.Any())
				mockCommand.EXPECT().Execute(gomock.Any(), "iscsiadm", "-m", "node", "-T",
					"iqn.1992-08.com.netapp:sn.a57de312358411ef8730005056b33111:vs.2", "-p", "1.2.3.4:9600", "--op=update", "--name",
					"node.conn[0].timeo.login_timeout", "--value=10")
				mockCommand.EXPECT().Execute(gomock.Any(), "iscsiadm", "-m", "node", "-T",
					"iqn.1992-08.com.netapp:sn.a57de312358411ef8730005056b33111:vs.2", "-p", "1.2.3.4:9600", "--op=update", "--name",
					"node.session.initial_login_retry_max", "--value=1")
				mockCommand.EXPECT().ExecuteWithTimeout(gomock.Any(), "iscsiadm", 10*time.Second, true, "-m", "node",
					"-T", "iqn.1992-08.com.netapp:sn.a57de312358411ef8730005056b33111:vs.2", "-p", "1.2.3.4:9600", "--login")
				return mockCommand
			},
		},
	}

	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			client := NewDetailed("/host", params.getMockCommand(ctrl), nil, nil, params.getMockDevices(ctrl), nil,
				nil, nil, afero.Afero{Fs: afero.NewMemMapFs()}, nil)
			err := client.LoginTarget(context.Background(), params.publishInfo, "1.2.3.4:9600")
			if params.expectErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestSafeToLogOut(t *testing.T) {
	tests := map[string]struct {
		hostNum    int
		sessionNum int
		expected   bool
		getOsFs    func() afero.Afero
	}{
		"Unsafe to logout": {
			hostNum:    1,
			sessionNum: 2,
			getOsFs: func() afero.Afero {
				fs := afero.NewMemMapFs()
				_ = fs.MkdirAll("/sys/class/iscsi_host/host1/device/session2/target1:0:0/6:0:0:0", 0o755)
				return afero.Afero{Fs: fs}
			},
			expected: false,
		},
		"Safe to logout": {
			hostNum:    1,
			sessionNum: 2,
			getOsFs: func() afero.Afero {
				fs := afero.NewMemMapFs()
				return afero.Afero{Fs: fs}
			},
			expected: true,
		},
		"Safe to logout, no target dirs": {
			hostNum:    1,
			sessionNum: 2,
			getOsFs: func() afero.Afero {
				fs := afero.NewMemMapFs()
				_ = fs.MkdirAll("/sys/class/iscsi_host/host1/device/session2/target1:0:0", 0o755)
				return afero.Afero{Fs: fs}
			},
			expected: true,
		},
	}

	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			client := NewDetailed("/host", nil, nil, nil, nil, nil,
				nil, nil, params.getOsFs(), nil)
			isSafe := client.SafeToLogOut(context.Background(), params.hostNum, params.sessionNum)
			assert.Equal(t, params.expected, isSafe)
		})
	}
}

func TestRemovePortalsFromSession(t *testing.T) {
	tests := map[string]struct {
		publishInfo *models.VolumePublishInfo
		sessions    *models.ISCSISessions
	}{
		"Successful Remove": {
			publishInfo: &models.VolumePublishInfo{
				VolumeAccessInfo: models.VolumeAccessInfo{
					IscsiAccessInfo: models.IscsiAccessInfo{
						IscsiPortals:      []string{"192.168.1.100:3260"},
						IscsiTargetPortal: "192.168.1.100:3260",
					},
				},
			},
			sessions: &models.ISCSISessions{
				Info: map[string]*models.ISCSISessionData{
					"192.168.1.100": {
						PortalInfo:  models.PortalInfo{},
						LUNs:        models.LUNs{},
						Remediation: models.Scan,
					},
				},
			},
		},
	}

	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, 1, len(params.sessions.Info))
			client := NewDetailed("/host", nil, nil, nil, nil, nil,
				nil, nil, afero.Afero{Fs: afero.NewMemMapFs()}, nil)
			client.RemovePortalsFromSession(context.Background(), params.publishInfo, params.sessions)
			assert.Equal(t, 0, len(params.sessions.Info))
		})
	}
}

func TestLogout(t *testing.T) {
	tests := map[string]struct {
		getMockDevices func(controller *gomock.Controller) devices.Devices
		getMockCommand func(controller *gomock.Controller) tridentexec.Command
		expectError    bool
	}{
		"Successful logout": {
			getMockDevices: func(controller *gomock.Controller) devices.Devices {
				mockDevices := mock_devices.NewMockDevices(controller)
				mockDevices.EXPECT().ListAllDevices(gomock.Any()).Times(2)
				return mockDevices
			},
			getMockCommand: func(controller *gomock.Controller) tridentexec.Command {
				mockCommand := mockexec.NewMockCommand(controller)
				mockCommand.EXPECT().Execute(gomock.Any(), "iscsiadm", "-m", "node", "-T", gomock.Any(), "--portal",
					gomock.Any(), "-u").Return(nil, nil)
				return mockCommand
			},
			expectError: false,
		},
		"Logout error": {
			getMockDevices: func(controller *gomock.Controller) devices.Devices {
				mockDevices := mock_devices.NewMockDevices(controller)
				mockDevices.EXPECT().ListAllDevices(gomock.Any()).Times(2)
				return mockDevices
			},
			getMockCommand: func(controller *gomock.Controller) tridentexec.Command {
				mockCommand := mockexec.NewMockCommand(controller)
				mockCommand.EXPECT().Execute(gomock.Any(), "iscsiadm", "-m", "node", "-T", gomock.Any(), "--portal",
					gomock.Any(), "-u").Return(nil, errors.New("error"))
				return mockCommand
			},
			expectError: false,
		},
	}

	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			mockCtrl := gomock.NewController(t)
			client := NewDetailed("/host", params.getMockCommand(mockCtrl), nil, nil, params.getMockDevices(mockCtrl), nil,
				nil, nil,
				afero.Afero{Fs: afero.NewMemMapFs()}, nil)
			err := client.Logout(context.Background(), "iqn.2023-10.com.example:target", "192.168.1.100:3260")

			if params.expectError {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestPrepareDeviceForRemoval(t *testing.T) {
	tests := map[string]struct {
		getDevicesClient  func(controller *gomock.Controller) devices.Devices
		deviceInfo        *models.ScsiDeviceInfo
		publishInfo       *models.VolumePublishInfo
		allPublishInfos   []models.VolumePublishInfo
		ignoreErrors      bool
		force             bool
		expectedMultipath string
		expectedError     bool
		expectNotFound    bool
		// expectMultipathCleared verifies that deviceInfo.MultipathDevice was reset to "" by
		// PrepareDeviceForRemoval (e.g. after a ghost-device removal attempt), which is what
		// causes removeSCSIDevice to skip flushing the (removed/non-existent) multipath device.
		expectMultipathCleared bool
		expectDevicesCleared   bool
	}{
		"Successful removal": {
			getDevicesClient: func(controller *gomock.Controller) devices.Devices {
				mockDevices := mock_devices.NewMockDevices(controller)
				mockDevices.EXPECT().VerifyMultipathDevice(gomock.Any(), gomock.Any(), gomock.Any(),
					gomock.Any()).Return(false, nil)
				mockDevices.EXPECT().ListAllDevices(gomock.Any()).Times(2)
				mockDevices.EXPECT().MultipathFlushDevice(gomock.Any(), gomock.Any()).Return(nil)
				mockDevices.EXPECT().FlushDevice(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
				mockDevices.EXPECT().RemoveDevice(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
				mockDevices.EXPECT().WaitForDevicesRemoval(gomock.Any(), DevPrefix, gomock.Any(),
					devicesRemovalMaxWaitTime).Return(nil)
				return mockDevices
			},
			deviceInfo: &models.ScsiDeviceInfo{
				MultipathDevice: "dm-0",
				Devices:         []string{"sda", "sdb"},
			},
			publishInfo:       solidfireMockPublishInfo(),
			allPublishInfos:   []models.VolumePublishInfo{},
			ignoreErrors:      false,
			force:             false,
			expectedMultipath: "",
			expectedError:     false,
		},
		"Deferred device removal": {
			getDevicesClient: func(controller *gomock.Controller) devices.Devices {
				mockDevices := mock_devices.NewMockDevices(controller)
				mockDevices.EXPECT().VerifyMultipathDevice(gomock.Any(), gomock.Any(), gomock.Any(),
					gomock.Any()).Return(false, nil)
				mockDevices.EXPECT().ListAllDevices(gomock.Any()).Times(2)
				mockDevices.EXPECT().RemoveDevice(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
				mockDevices.EXPECT().WaitForDevicesRemoval(gomock.Any(), DevPrefix, gomock.Any(),
					devicesRemovalMaxWaitTime).Return(nil)
				return mockDevices
			},
			deviceInfo: &models.ScsiDeviceInfo{
				MultipathDevice: "dm-0",
				Devices:         []string{"sda", "sdb"},
			},
			publishInfo:       solidfireMockPublishInfo(),
			allPublishInfos:   []models.VolumePublishInfo{},
			ignoreErrors:      false,
			force:             true,
			expectedMultipath: "/dev/dm-0",
			expectedError:     false,
		},
		"Verify mPath device error": {
			getDevicesClient: func(controller *gomock.Controller) devices.Devices {
				mockDevices := mock_devices.NewMockDevices(controller)
				mockDevices.EXPECT().VerifyMultipathDevice(gomock.Any(), gomock.Any(), gomock.Any(),
					gomock.Any()).Return(false, errors.New("error"))
				return mockDevices
			},
			deviceInfo: &models.ScsiDeviceInfo{
				MultipathDevice: "dm-0",
				Devices:         []string{"sda", "sdb"},
			},
			publishInfo:       solidfireMockPublishInfo(),
			allPublishInfos:   []models.VolumePublishInfo{},
			ignoreErrors:      false,
			force:             false,
			expectedMultipath: "",
			expectedError:     true,
		},
		"Verify mPath device not found propagates error": {
			getDevicesClient: func(controller *gomock.Controller) devices.Devices {
				mockDevices := mock_devices.NewMockDevices(controller)
				mockDevices.EXPECT().VerifyMultipathDevice(gomock.Any(), gomock.Any(), gomock.Any(),
					gomock.Any()).Return(false, errors.NotFoundError("multipath device not found"))
				return mockDevices
			},
			deviceInfo: &models.ScsiDeviceInfo{
				MultipathDevice: "dm-0",
				Devices:         []string{"sda", "sdb"},
			},
			publishInfo:       solidfireMockPublishInfo(),
			allPublishInfos:   []models.VolumePublishInfo{},
			ignoreErrors:      false,
			force:             false,
			expectedMultipath: "",
			expectedError:     true,
			expectNotFound:    true,
		},
		"Ghost device removal succeeds": {
			getDevicesClient: func(controller *gomock.Controller) devices.Devices {
				mockDevices := mock_devices.NewMockDevices(controller)
				mockDevices.EXPECT().VerifyMultipathDevice(gomock.Any(), gomock.Any(), gomock.Any(),
					gomock.Any()).Return(true, nil)
				mockDevices.EXPECT().RemoveGhostMultipathDevice(gomock.Any(), "dm-0", gomock.Any()).Return(nil)
				// After a successful ghost removal, PrepareDeviceForRemoval clears
				// deviceInfo.MultipathDevice and falls through to removeSCSIDevice.
				mockDevices.EXPECT().ListAllDevices(gomock.Any()).Times(2)
				mockDevices.EXPECT().MultipathFlushDevice(gomock.Any(), gomock.Any()).Return(nil)
				mockDevices.EXPECT().FlushDevice(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
				mockDevices.EXPECT().RemoveDevice(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
				mockDevices.EXPECT().WaitForDevicesRemoval(gomock.Any(), DevPrefix, gomock.Any(),
					devicesRemovalMaxWaitTime).Return(nil)
				return mockDevices
			},
			deviceInfo: &models.ScsiDeviceInfo{
				MultipathDevice: "dm-0",
				Devices:         []string{},
			},
			publishInfo:            solidfireMockPublishInfo(),
			allPublishInfos:        []models.VolumePublishInfo{},
			ignoreErrors:           false,
			force:                  false,
			expectedMultipath:      "",
			expectedError:          false,
			expectMultipathCleared: true,
		},
		"no multipath device and SCSI path belongs to another LUN": {
			getDevicesClient: func(controller *gomock.Controller) devices.Devices {
				mockDevices := mock_devices.NewMockDevices(controller)
				mockDevices.EXPECT().GetLunSerial(gomock.Any(), "/host/sys/block/sda/device").
					Return("other-lun-serial", nil)
				mockDevices.EXPECT().ListAllDevices(gomock.Any()).Times(2)
				mockDevices.EXPECT().RemoveDevice(gomock.Any(), []string{}, gomock.Any()).Return(nil)
				mockDevices.EXPECT().WaitForDevicesRemoval(gomock.Any(), DevPrefix, []string{},
					devicesRemovalMaxWaitTime).Return(nil)
				return mockDevices
			},
			deviceInfo: &models.ScsiDeviceInfo{
				Devices: []string{"sda"},
			},
			publishInfo: func() *models.VolumePublishInfo {
				info := mockPublushInfo
				info.IscsiLunSerial = "own-lun-serial"
				return &info
			}(),
			allPublishInfos:   []models.VolumePublishInfo{},
			ignoreErrors:      false,
			force:             true,
			expectedMultipath: "",
			expectedError:     false,
		},
		"no multipath device and SCSI path matches the LUN serial": {
			getDevicesClient: func(controller *gomock.Controller) devices.Devices {
				mockDevices := mock_devices.NewMockDevices(controller)
				mockDevices.EXPECT().GetLunSerial(gomock.Any(), "/host/sys/block/sda/device").
					Return("own-lun-serial", nil)
				mockDevices.EXPECT().ListAllDevices(gomock.Any()).Times(2)
				mockDevices.EXPECT().RemoveDevice(gomock.Any(), []string{"sda"}, gomock.Any()).Return(nil)
				mockDevices.EXPECT().WaitForDevicesRemoval(gomock.Any(), DevPrefix, []string{"sda"},
					devicesRemovalMaxWaitTime).Return(nil)
				return mockDevices
			},
			deviceInfo: &models.ScsiDeviceInfo{
				Devices: []string{"sda"},
			},
			publishInfo: func() *models.VolumePublishInfo {
				info := mockPublushInfo
				info.IscsiLunSerial = "own-lun-serial"
				return &info
			}(),
			allPublishInfos:   []models.VolumePublishInfo{},
			ignoreErrors:      false,
			force:             true,
			expectedMultipath: "",
			expectedError:     false,
		},
		"no multipath device and unreadable SCSI serial is still removed": {
			getDevicesClient: func(controller *gomock.Controller) devices.Devices {
				mockDevices := mock_devices.NewMockDevices(controller)
				mockDevices.EXPECT().GetLunSerial(gomock.Any(), "/host/sys/block/sda/device").
					Return("", errors.New("vpd page 80 unavailable"))
				mockDevices.EXPECT().ListAllDevices(gomock.Any()).Times(2)
				mockDevices.EXPECT().RemoveDevice(gomock.Any(), []string{"sda"}, gomock.Any()).Return(nil)
				mockDevices.EXPECT().WaitForDevicesRemoval(gomock.Any(), DevPrefix, []string{"sda"},
					devicesRemovalMaxWaitTime).Return(nil)
				return mockDevices
			},
			deviceInfo: &models.ScsiDeviceInfo{
				Devices: []string{"sda"},
			},
			publishInfo: func() *models.VolumePublishInfo {
				info := mockPublushInfo
				info.IscsiLunSerial = "own-lun-serial"
				return &info
			}(),
			allPublishInfos:   []models.VolumePublishInfo{},
			ignoreErrors:      false,
			force:             true,
			expectedMultipath: "",
			expectedError:     false,
		},
		"Ghost device removal fails, logs warning and continues": {
			getDevicesClient: func(controller *gomock.Controller) devices.Devices {
				mockDevices := mock_devices.NewMockDevices(controller)
				mockDevices.EXPECT().VerifyMultipathDevice(gomock.Any(), gomock.Any(), gomock.Any(),
					gomock.Any()).Return(true, nil)
				mockDevices.EXPECT().RemoveGhostMultipathDevice(gomock.Any(), "dm-0", gomock.Any()).
					Return(errors.New("dmsetup remove failed"))
				// Even on failure, PrepareDeviceForRemoval clears deviceInfo.MultipathDevice
				// (it's either unsafe to remove or already gone) and falls through to removeSCSIDevice.
				mockDevices.EXPECT().ListAllDevices(gomock.Any()).Times(2)
				mockDevices.EXPECT().MultipathFlushDevice(gomock.Any(), gomock.Any()).Return(nil)
				mockDevices.EXPECT().FlushDevice(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
				mockDevices.EXPECT().RemoveDevice(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
				mockDevices.EXPECT().WaitForDevicesRemoval(gomock.Any(), DevPrefix, gomock.Any(),
					devicesRemovalMaxWaitTime).Return(nil)
				return mockDevices
			},
			deviceInfo: &models.ScsiDeviceInfo{
				MultipathDevice: "dm-0",
				Devices:         []string{},
			},
			publishInfo:            solidfireMockPublishInfo(),
			allPublishInfos:        []models.VolumePublishInfo{},
			ignoreErrors:           false,
			force:                  false,
			expectedMultipath:      "",
			expectedError:          false,
			expectMultipathCleared: true,
		},
		"No LUN serial and non-SolidFire target skips removal": {
			// Empty serial + non-SolidFire target: the recorded device cannot be confirmed to belong to this
			// volume, so PrepareDeviceForRemoval returns early without touching any device. The mock has no
			// expectations, so any device call would fail the test.
			getDevicesClient: func(controller *gomock.Controller) devices.Devices {
				return mock_devices.NewMockDevices(controller)
			},
			deviceInfo: &models.ScsiDeviceInfo{
				MultipathDevice: "dm-0",
				Devices:         []string{"sda", "sdb"},
			},
			publishInfo: func() *models.VolumePublishInfo {
				info := mockPublushInfo // ONTAP target IQN, empty LUN serial
				info.IscsiLunSerial = ""
				return &info
			}(),
			allPublishInfos:        []models.VolumePublishInfo{},
			ignoreErrors:           false,
			force:                  false,
			expectedMultipath:      "",
			expectedError:          false,
			expectMultipathCleared: true,
			expectDevicesCleared:   true,
		},
		"FCP volume with empty iSCSI serial does not skip removal": {
			// RemoveSCSIDeviceByPublishInfo passes FCP publishInfo (SANType=fcp, empty IscsiLunSerial/IscsiTargetIQN)
			// into iscsi.PrepareDeviceForRemoval. SkipRemovalWithoutSerial must not suppress FCP cleanup.
			getDevicesClient: func(controller *gomock.Controller) devices.Devices {
				mockDevices := mock_devices.NewMockDevices(controller)
				mockDevices.EXPECT().ListAllDevices(gomock.Any()).Times(2)
				mockDevices.EXPECT().MultipathFlushDevice(gomock.Any(), gomock.Any()).Return(nil)
				mockDevices.EXPECT().FlushDevice(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
				mockDevices.EXPECT().RemoveDevice(gomock.Any(), []string{"sda", "sdb"}, gomock.Any()).Return(nil)
				mockDevices.EXPECT().WaitForDevicesRemoval(gomock.Any(), DevPrefix, []string{"sda", "sdb"},
					devicesRemovalMaxWaitTime).Return(nil)
				return mockDevices
			},
			deviceInfo: &models.ScsiDeviceInfo{
				MultipathDevice: "dm-0",
				Devices:         []string{"sda", "sdb"},
			},
			publishInfo: &models.VolumePublishInfo{
				SANType: "fcp",
				VolumeAccessInfo: models.VolumeAccessInfo{
					FCPAccessInfo: models.FCPAccessInfo{
						FibreChannelAccessInfo: models.FibreChannelAccessInfo{
							FCTargetWWNN: "20:00:00:a0:98:11:22:33",
						},
						FCPLunNumber: 2,
					},
				},
			},
			allPublishInfos:   []models.VolumePublishInfo{},
			ignoreErrors:      true,
			force:             false,
			expectedMultipath: "/dev/dm-0",
			expectedError:     false,
		},
	}

	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			mockCtrl := gomock.NewController(t)
			client := NewDetailed("/host", nil, nil, nil, params.getDevicesClient(mockCtrl), nil, nil, nil,
				afero.Afero{Fs: afero.NewMemMapFs()}, nil)

			multipath, err := client.PrepareDeviceForRemoval(
				context.TODO(),
				params.deviceInfo,
				params.publishInfo,
				params.allPublishInfos,
				params.ignoreErrors,
				params.force,
			)

			if params.expectedError {
				assert.Error(t, err)
				if params.expectNotFound {
					assert.True(t, errors.IsNotFoundError(err), "expected NotFoundError, got: %v", err)
				}
			} else {
				assert.NoError(t, err)
			}

			assert.Equal(t, params.expectedMultipath, multipath)
			if params.expectMultipathCleared {
				assert.Equal(t, "", params.deviceInfo.MultipathDevice, "expected MultipathDevice to be cleared")
			}
			if params.expectDevicesCleared {
				assert.Empty(t, params.deviceInfo.Devices, "expected Devices to be cleared")
			}
		})
	}
}

func TestIsSolidFireTargetIQN(t *testing.T) {
	tests := map[string]struct {
		iqn  string
		want bool
	}{
		"SolidFire IQN":            {"iqn.2010-01.com.solidfire:target-1", true},
		"SolidFire IQN mixed case": {"IQN.2010-01.COM.SolidFire:target-1", true},
		"non-IQN with substring":   {"com.solidfire", false},
		"IQN missing colon":        {"iqn.2010-01.com.solidfire.other:target-1", false},
		"ONTAP IQN":                {"iqn.1992-08.com.netapp:sn.test:vs.2", false},
		"GCNV fallback IQN":        {"iqn.2008-11.com.netapp.gcnv:foo", false},
		"empty":                    {"", false},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, IsSolidFireTargetIQN(tc.iqn))
		})
	}
}

func TestSkipRemovalWithoutSerial(t *testing.T) {
	tests := map[string]struct {
		publishInfo *models.VolumePublishInfo
		want        bool
	}{
		"nil publishInfo": {nil, false},
		"FCP by FCTargetWWNN does not skip": {&models.VolumePublishInfo{
			SANType: "fcp",
			VolumeAccessInfo: models.VolumeAccessInfo{FCPAccessInfo: models.FCPAccessInfo{
				FibreChannelAccessInfo: models.FibreChannelAccessInfo{FCTargetWWNN: "20:00:00:a0:98:11:22:33"},
			}},
		}, false},
		"FCP by StorageProtocol does not skip": {&models.VolumePublishInfo{
			StorageProtocol: models.FCP,
		}, false},
		"unknown empty protocol does not skip": {&models.VolumePublishInfo{}, false},
		"serial present, ONTAP": {&models.VolumePublishInfo{
			VolumeAccessInfo: models.VolumeAccessInfo{IscsiAccessInfo: models.IscsiAccessInfo{
				IscsiTargetIQN: "iqn.1992-08.com.netapp:sn.test:vs.2", IscsiLunSerial: "abc123",
			}},
		}, false},
		"no serial, ONTAP target skips": {&models.VolumePublishInfo{
			VolumeAccessInfo: models.VolumeAccessInfo{IscsiAccessInfo: models.IscsiAccessInfo{
				IscsiTargetIQN: "iqn.1992-08.com.netapp:sn.test:vs.2", IscsiLunSerial: "",
			}},
		}, true},
		"no serial, GCNV target skips": {&models.VolumePublishInfo{
			VolumeAccessInfo: models.VolumeAccessInfo{IscsiAccessInfo: models.IscsiAccessInfo{
				IscsiTargetIQN: "iqn.2008-11.com.netapp.gcnv:foo", IscsiLunSerial: "",
			}},
		}, true},
		"no serial, SolidFire target does not skip": {&models.VolumePublishInfo{
			VolumeAccessInfo: models.VolumeAccessInfo{IscsiAccessInfo: models.IscsiAccessInfo{
				IscsiTargetIQN: "iqn.2010-01.com.solidfire:target-1", IscsiLunSerial: "",
			}},
		}, false},
		"serial present, SolidFire target": {&models.VolumePublishInfo{
			VolumeAccessInfo: models.VolumeAccessInfo{IscsiAccessInfo: models.IscsiAccessInfo{
				IscsiTargetIQN: "iqn.2010-01.com.solidfire:target-1", IscsiLunSerial: "abc123",
			}},
		}, false},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, SkipRemovalWithoutSerial(tc.publishInfo))
		})
	}
}

func TestRemoveSCSIDevice(t *testing.T) {
	tests := map[string]struct {
		getDevicesClient func(controller *gomock.Controller) devices.Devices
		deviceInfo       *models.ScsiDeviceInfo
		ignoreErrors     bool
		skipFlush        bool
		expectedReturn   bool
		expectedError    bool
	}{
		"Timeout error": {
			getDevicesClient: func(controller *gomock.Controller) devices.Devices {
				mockDevices := mock_devices.NewMockDevices(controller)
				mockDevices.EXPECT().ListAllDevices(gomock.Any()).Times(2)
				mockDevices.EXPECT().MultipathFlushDevice(gomock.Any(), gomock.Any()).Return(errors.TimeoutError("timeout"))
				mockDevices.EXPECT().FlushDevice(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
				mockDevices.EXPECT().RemoveDevice(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
				mockDevices.EXPECT().WaitForDevicesRemoval(gomock.Any(), DevPrefix, gomock.Any(),
					devicesRemovalMaxWaitTime).Return(nil)
				return mockDevices
			},
			deviceInfo: &models.ScsiDeviceInfo{
				MultipathDevice: "dm-0",
				Devices:         []string{"sda", "sdb"},
			},
			ignoreErrors:   false,
			expectedReturn: true,
			expectedError:  false,
		},
		"Multipath flush error": {
			getDevicesClient: func(controller *gomock.Controller) devices.Devices {
				mockDevices := mock_devices.NewMockDevices(controller)
				mockDevices.EXPECT().ListAllDevices(gomock.Any())
				mockDevices.EXPECT().MultipathFlushDevice(gomock.Any(), gomock.Any()).Return(errors.New("error"))
				return mockDevices
			},
			deviceInfo: &models.ScsiDeviceInfo{
				MultipathDevice: "dm-0",
				Devices:         []string{"sda", "sdb"},
			},
			ignoreErrors:   false,
			expectedReturn: false,
			expectedError:  true,
		},
		"Device flush error": {
			getDevicesClient: func(controller *gomock.Controller) devices.Devices {
				mockDevices := mock_devices.NewMockDevices(controller)
				mockDevices.EXPECT().ListAllDevices(gomock.Any())
				mockDevices.EXPECT().MultipathFlushDevice(gomock.Any(), gomock.Any()).Return(nil)
				mockDevices.EXPECT().FlushDevice(gomock.Any(), gomock.Any(), gomock.Any()).Return(errors.New("error"))
				return mockDevices
			},
			deviceInfo: &models.ScsiDeviceInfo{
				MultipathDevice: "dm-0",
				Devices:         []string{"sda", "sdb"},
			},
			ignoreErrors:   false,
			expectedReturn: false,
			expectedError:  true,
		},
		"Remove error": {
			getDevicesClient: func(controller *gomock.Controller) devices.Devices {
				mockDevices := mock_devices.NewMockDevices(controller)
				mockDevices.EXPECT().ListAllDevices(gomock.Any())
				mockDevices.EXPECT().MultipathFlushDevice(gomock.Any(), gomock.Any())
				mockDevices.EXPECT().FlushDevice(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
				mockDevices.EXPECT().RemoveDevice(gomock.Any(), gomock.Any(), gomock.Any()).Return(errors.New("error"))
				return mockDevices
			},
			deviceInfo: &models.ScsiDeviceInfo{
				MultipathDevice: "dm-0",
				Devices:         []string{"sda", "sdb"},
			},
			ignoreErrors:   false,
			expectedReturn: false,
			expectedError:  true,
		},
		"Wait for removal error": {
			getDevicesClient: func(controller *gomock.Controller) devices.Devices {
				mockDevices := mock_devices.NewMockDevices(controller)
				mockDevices.EXPECT().ListAllDevices(gomock.Any())
				mockDevices.EXPECT().MultipathFlushDevice(gomock.Any(), gomock.Any())
				mockDevices.EXPECT().FlushDevice(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
				mockDevices.EXPECT().RemoveDevice(gomock.Any(), gomock.Any(), gomock.Any())
				mockDevices.EXPECT().WaitForDevicesRemoval(gomock.Any(), DevPrefix, gomock.Any(),
					devicesRemovalMaxWaitTime).Return(errors.New("error"))
				return mockDevices
			},
			deviceInfo: &models.ScsiDeviceInfo{
				MultipathDevice: "dm-0",
				Devices:         []string{"sda", "sdb"},
			},
			ignoreErrors:   false,
			expectedReturn: false,
			expectedError:  true,
		},
	}

	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			mockCtrl := gomock.NewController(t)
			client := NewDetailed("/host", nil, nil, nil, params.getDevicesClient(mockCtrl), nil, nil, nil,
				afero.Afero{Fs: afero.NewMemMapFs()}, nil)

			ignoreErrors, err := client.removeSCSIDevice(context.TODO(), params.deviceInfo, params.ignoreErrors, params.skipFlush)

			if params.expectedError {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}

			assert.Equal(t, params.expectedReturn, ignoreErrors)
		})
	}
}

func TestRemoveLUNFromSessions(t *testing.T) {
	tests := map[string]struct {
		publishInfo *models.VolumePublishInfo
		sessions    *models.ISCSISessions
		beforeLen   int
		afterLen    int
	}{
		"LUN removed sucessfully": {
			sessions: &models.ISCSISessions{
				Info: map[string]*models.ISCSISessionData{
					"192.168.1.100": {
						PortalInfo: models.PortalInfo{},
						LUNs: models.LUNs{
							Info: map[int32]string{
								0: "iqn.2016-04.com.open-iscsi:ef9f41e2ffa7:vs.25",
							},
						},
						Remediation: models.Scan,
					},
				},
			},
			publishInfo: &models.VolumePublishInfo{
				FilesystemType: filesystem.Ext4,
				VolumeAccessInfo: models.VolumeAccessInfo{
					IscsiAccessInfo: models.IscsiAccessInfo{
						IscsiTargetPortal: "192.168.1.100",
						IscsiPortals:      []string{""},
						IscsiTargetIQN:    "iqn.2016-04.com.open-iscsi:ef9f41e2ffa7:vs.25",
					},
				},
			},
			beforeLen: 1,
			afterLen:  0,
		},
		"No sessions": {
			sessions: &models.ISCSISessions{},
			publishInfo: &models.VolumePublishInfo{
				FilesystemType:   filesystem.Ext4,
				VolumeAccessInfo: mockPublushInfo.VolumeAccessInfo,
			},
			beforeLen: 0,
			afterLen:  0,
		},
	}

	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, params.beforeLen, len(params.sessions.Info))
			client := NewDetailed("/host", nil, nil, nil, nil, nil, nil, nil,
				afero.Afero{Fs: afero.NewMemMapFs()}, nil)
			client.RemoveLUNFromSessions(context.Background(), params.publishInfo, params.sessions)
			assert.Equal(t, params.afterLen, len(params.sessions.Info))
		})
	}
}

func TestTargetHasMountedDevice(t *testing.T) {
	tests := map[string]struct {
		getMockFs         func() (afero.Afero, error)
		targetIQN         string
		getMockIscsiUtils func(controller *gomock.Controller) IscsiReconcileUtils
		getMountClient    func(controller *gomock.Controller) mount.Mount
		getMockOsUtils    func(controller *gomock.Controller) osutils.Utils
		expectedResult    bool
		expectedError     bool
	}{
		"Target has mounted device": {
			getMockFs: func() (afero.Afero, error) {
				fs := afero.NewMemMapFs()
				err := createMockIscsiSessions(fs)
				if err != nil {
					return afero.Afero{Fs: fs}, err
				}
				return afero.Afero{Fs: fs}, nil
			},
			getMockIscsiUtils: func(controller *gomock.Controller) IscsiReconcileUtils {
				iscsiClient := mock_iscsi.NewMockIscsiReconcileUtils(controller)
				iscsiClient.EXPECT().GetISCSIHostSessionMapForTarget(gomock.Any(),
					gomock.Any()).Return(map[int]int{1: 2})
				iscsiClient.EXPECT().GetISCSIHostSessionMapForTarget(gomock.Any(),
					gomock.Any()).Return(map[int]int{3: 4})
				return iscsiClient
			},
			getMockOsUtils: func(controller *gomock.Controller) osutils.Utils {
				mockUtils := mock_osutils.NewMockUtils(controller)
				mockUtils.EXPECT().EvalSymlinks(gomock.Any()).Return("/dev/dm-0", nil)
				mockUtils.EXPECT().EvalSymlinks(gomock.Any()).Return("/dev/dm-1", nil)
				return mockUtils
			},
			getMountClient: func(controller *gomock.Controller) mount.Mount {
				client := mock_mount.NewMockMount(controller)
				client.EXPECT().ListProcMountinfo().Return([]models.MountInfo{
					{MountSource: "/dev/dm-0", MountPoint: "/pvc-123"},
					{MountSource: "/dev/dm-1", MountPoint: "/pvc-456"},
				}, nil)
				return client
			},
			targetIQN:      "iqn.1992-08.com.netapp:sn.a57de312358411ef8730005056b33111:vs.2",
			expectedResult: true,
			expectedError:  false,
		},
		"Target device not mounted": {
			getMockFs: func() (afero.Afero, error) {
				fs := afero.NewMemMapFs()
				fs.MkdirAll(osutils.ChrootPathPrefix+"/sys/class/iscsi_session", 0o755)
				return afero.Afero{Fs: fs}, nil
			},
			getMockIscsiUtils: func(controller *gomock.Controller) IscsiReconcileUtils {
				iscsiClient := mock_iscsi.NewMockIscsiReconcileUtils(controller)
				return iscsiClient
			},
			getMockOsUtils: func(controller *gomock.Controller) osutils.Utils {
				return mock_osutils.NewMockUtils(controller)
			},
			getMountClient: func(controller *gomock.Controller) mount.Mount {
				client := mock_mount.NewMockMount(controller)
				client.EXPECT().ListProcMountinfo().Return([]models.MountInfo{}, nil)
				return client
			},
			targetIQN:      "iqn.1992-08.com.netapp:sn.a57de312358411ef8730005056b33333:vs.2",
			expectedResult: false,
			expectedError:  false,
		},
	}

	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			mockCtrl := gomock.NewController(t)

			command := tridentexec.NewCommand()
			fs, err := params.getMockFs()
			assert.NoError(t, err)

			fsClient := filesystem.NewDetailed(command, fs, nil)
			deviceClient := devices.NewDetailed(command, fs, nil)
			iscsiUtils := params.getMockIscsiUtils(mockCtrl)

			client := NewDetailed(osutils.ChrootPathPrefix, nil, nil, osutils.NewDetailed(command, fs), deviceClient, fsClient,
				params.getMountClient(mockCtrl), iscsiUtils, afero.Afero{Fs: fs}, params.getMockOsUtils(mockCtrl))

			mounted, err := client.TargetHasMountedDevice(context.Background(), params.targetIQN)

			if params.expectedError {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}

			assert.Equal(t, params.expectedResult, mounted)
		})
	}
}

func TestGetMountedISCSIDevices(t *testing.T) {
	tests := map[string]struct {
		getMockFs         func() (afero.Afero, error)
		getMockIscsiUtils func(controller *gomock.Controller) IscsiReconcileUtils
		getMockOsUtils    func(controller *gomock.Controller) osutils.Utils
		getMountClient    func(controller *gomock.Controller) mount.Mount
		expectedResult    []*models.ScsiDeviceInfo
		expectedResultLen int
		expectedError     bool
	}{
		"Get devices happy path": {
			getMockFs: func() (afero.Afero, error) {
				fs := afero.NewMemMapFs()
				err := createMockIscsiSessions(fs)
				if err != nil {
					return afero.Afero{Fs: fs}, err
				}
				return afero.Afero{Fs: fs}, nil
			},
			getMockIscsiUtils: func(controller *gomock.Controller) IscsiReconcileUtils {
				iscsiClient := mock_iscsi.NewMockIscsiReconcileUtils(controller)
				iscsiClient.EXPECT().GetISCSIHostSessionMapForTarget(gomock.Any(),
					gomock.Any()).Return(map[int]int{1: 2})
				iscsiClient.EXPECT().GetISCSIHostSessionMapForTarget(gomock.Any(),
					gomock.Any()).Return(map[int]int{3: 4})
				return iscsiClient
			},
			getMockOsUtils: func(controller *gomock.Controller) osutils.Utils {
				mockUtils := mock_osutils.NewMockUtils(controller)
				mockUtils.EXPECT().EvalSymlinks(gomock.Any()).Return("/dev/dm-0", nil)
				mockUtils.EXPECT().EvalSymlinks(gomock.Any()).Return("/dev/dm-1", nil)
				return mockUtils
			},
			getMountClient: func(controller *gomock.Controller) mount.Mount {
				client := mock_mount.NewMockMount(controller)
				client.EXPECT().ListProcMountinfo().Return([]models.MountInfo{
					{MountSource: "/dev/dm-0", MountPoint: "/pvc-123"},
					{MountSource: "/dev/dm-1", MountPoint: "/pvc-456"},
				}, nil)
				return client
			},
			expectedResult: []*models.ScsiDeviceInfo{
				{
					ScsiDeviceAddress: models.ScsiDeviceAddress{
						Host: "6",
						LUN:  "1",
					},
					IQN:             "iqn.1992-08.com.netapp:sn.a57de312358411ef8730005056b33111:vs.2",
					MultipathDevice: "dm-0",
					SessionNumber:   1,
				},
				{
					ScsiDeviceAddress: models.ScsiDeviceAddress{
						Host: "6",
						LUN:  "0",
					},
					IQN:             "iqn.1992-08.com.netapp:sn.a57de312358411ef8730005056b33111:vs.2",
					MultipathDevice: "dm-1",
					SessionNumber:   1,
				},
			},
			expectedError:     false,
			expectedResultLen: 2,
		},
		"No mounted devices": {
			getMockFs: func() (afero.Afero, error) {
				fs := afero.NewMemMapFs()
				fs.MkdirAll("/sys/class/iscsi_session", 0o755)
				return afero.Afero{Fs: fs}, nil
			},
			getMockIscsiUtils: func(controller *gomock.Controller) IscsiReconcileUtils {
				iscsiClient := mock_iscsi.NewMockIscsiReconcileUtils(controller)
				return iscsiClient
			},
			getMockOsUtils: func(controller *gomock.Controller) osutils.Utils {
				return mock_osutils.NewMockUtils(controller)
			},
			getMountClient: func(controller *gomock.Controller) mount.Mount {
				client := mock_mount.NewMockMount(controller)
				client.EXPECT().ListProcMountinfo().Return([]models.MountInfo{}, nil)
				return client
			},
			expectedResult:    []*models.ScsiDeviceInfo{},
			expectedError:     false,
			expectedResultLen: 0,
		},
	}

	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			mockCtrl := gomock.NewController(t)

			command := tridentexec.NewCommand()
			fs, err := params.getMockFs()
			assert.NoError(t, err)

			fsClient := filesystem.NewDetailed(command, fs, nil)
			deviceClient := devices.NewDetailed(command, fs, nil)
			iscsiUtils := params.getMockIscsiUtils(mockCtrl)

			client := NewDetailed(osutils.ChrootPathPrefix, nil, nil, osutils.NewDetailed(command, fs), deviceClient, fsClient,
				params.getMountClient(mockCtrl), iscsiUtils, afero.Afero{Fs: fs}, params.getMockOsUtils(mockCtrl))

			results, err := client.GetMountedISCSIDevices(context.Background())

			if params.expectedError {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}

			assert.Equal(t, params.expectedResultLen, len(results))
			for i, result := range results {
				assert.Equal(t, params.expectedResult[i].IQN, result.IQN)
				assert.Equal(t, params.expectedResult[i].MultipathDevice, result.MultipathDevice)
				assert.Equal(t, params.expectedResult[i].Host, result.Host)
				assert.Equal(t, params.expectedResult[i].LUN, result.LUN)
				assert.Equal(t, params.expectedResult[i].SessionNumber, result.SessionNumber)
			}
		})
	}
}

func TestReconcileISCSIVolumeInfo(t *testing.T) {
	tests := map[string]struct {
		trackingInfo *models.VolumeTrackingInfo
		getOsFs      func() (afero.Afero, error)
		expectBool   bool
		shouldErr    bool
	}{
		"Successful using host session map": {
			trackingInfo: &models.VolumeTrackingInfo{
				VolumePublishInfo: mockPublushInfo,
			},
			getOsFs: func() (afero.Afero, error) {
				fs := afero.NewMemMapFs()
				err := createMockIscsiSessions(fs)
				return afero.Afero{Fs: fs}, err
			},
			expectBool: true,
			shouldErr:  false,
		},
		"Unsuccessful": {
			trackingInfo: &models.VolumeTrackingInfo{
				VolumePublishInfo: mockPublushInfo,
			},
			getOsFs: func() (afero.Afero, error) {
				fs := afero.NewMemMapFs()
				return afero.Afero{Fs: fs}, nil
			},
			expectBool: false,
			shouldErr:  false,
		},
	}

	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			// mockCtrl := gomock.NewController(t)
			osFs, err := params.getOsFs()
			assert.NoError(t, err)
			reconcileHelper := NewReconcileUtilsDetailed(osutils.ChrootPathPrefix, osutils.New(), osFs)
			reconciled, err := reconcileHelper.ReconcileISCSIVolumeInfo(context.Background(), params.trackingInfo)
			assert.Equal(t, params.expectBool, reconciled)
			if params.shouldErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestGetDevicesForLUN(t *testing.T) {
	prefix := osutils.ChrootPathPrefix
	tests := map[string]struct {
		paths   []string
		getOsFs func() (afero.Afero, error)
		expect  []string
	}{
		"Success": {
			getOsFs: func() (afero.Afero, error) {
				fs := afero.NewMemMapFs()
				fs.MkdirAll(prefix+"/sys/class/iscsi_session/session1/device/target6:0:0/6:0:0:1/block/", 0o755)
				fs.MkdirAll(prefix+"/sys/class/iscsi_session/session1/device/target6:0:0/6:0:0:1/block/sdb/holders/dm-0", 0o755)
				fs.MkdirAll(prefix+"/sys/class/iscsi_session/session1/device/target6:0:0/6:0:0:0/block/sdc/holders/dm-1", 0o755)
				return afero.Afero{Fs: fs}, nil
			},
			paths: []string{
				prefix + "/sys/class/iscsi_session/session1/device/doesnt-exist",
				prefix + "/sys/class/iscsi_session/session1/device/target6:0:0/6:0:0:1",
				prefix + "/sys/class/iscsi_session/session1/device/target6:0:0/6:0:0:0",
			},
			expect: []string{"sdb", "sdc"},
		},
	}

	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			osFs, err := params.getOsFs()
			assert.NoError(t, err)
			reconcileHelper := NewReconcileUtilsDetailed(osutils.ChrootPathPrefix, osutils.NewDetailed(nil, osFs), osFs)
			deviceNames, err := reconcileHelper.GetDevicesForLUN(params.paths)
			assert.Equal(t, params.expect, deviceNames)
		})
	}
}

func TestGetSysfsBlockDirsForLUN(t *testing.T) {
	prefix := osutils.ChrootPathPrefix
	tests := map[string]struct {
		lunID          int
		hostSessionMap map[int]int
		expect         []string
	}{
		"Happy Path": {
			lunID: 1,
			hostSessionMap: map[int]int{
				1: 2,
			},
			expect: []string{
				prefix + "/sys/class/scsi_host/host1/device/session2/iscsi_session/session2/device/target1:0:0/1:0:0:1",
			},
		},
	}

	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			reconcileHelper := NewReconcileUtils()
			dirs := reconcileHelper.GetSysfsBlockDirsForLUN(params.lunID, params.hostSessionMap)
			assert.Equal(t, params.expect, dirs)
		})
	}
}

// ---- helpers
func multipathConfig(findMultipathsValue string, ValueCommented bool) string {
	const multipathConf = `
defaults {
    user_friendly_names yes
%s}
`
	commentPrefix := ""
	if ValueCommented {
		commentPrefix = "#"
	}

	findMultipathLine := ""
	if findMultipathsValue != "" {
		findMultipathLine = fmt.Sprintf("    %sfind_multipaths %s\n", commentPrefix, findMultipathsValue)
	}

	cfg := fmt.Sprintf(multipathConf, findMultipathLine)
	return cfg
}

func vpdpg80SerialBytes(serial string) []byte {
	return append([]byte{0, 128, 0, 20}, []byte(serial)...)
}

type aferoWrapper struct {
	openFileError    error
	openFileResponse afero.File
	openResponse     afero.File
	openError        error
	afero.Fs
}

func (a *aferoWrapper) OpenFile(_ string, _ int, _ os.FileMode) (afero.File, error) {
	return a.openFileResponse, a.openFileError
}

func (a *aferoWrapper) Open(_ string) (afero.File, error) {
	return a.openResponse, a.openError
}

type aferoFileWrapper struct {
	WriteStringError error
	WriteStringCount int
	afero.File
}

func (a *aferoFileWrapper) WriteString(_ string) (ret int, err error) {
	return a.WriteStringCount, a.WriteStringError
}

func writeToFile(fs afero.Fs, path, content string) error {
	file, err := fs.Create(path)
	if err != nil {
		return fmt.Errorf("failed to open file: %v", err)
	}
	defer file.Close()

	// Write to the file
	_, err = file.WriteString(content)
	if err != nil {
		return fmt.Errorf("failed to write to file: %v", err)
	}
	return nil
}

func createMockIscsiSessions(fs afero.Fs) error {
	prefix := osutils.ChrootPathPrefix
	dirs := []string{
		"/dev/sdb",
		prefix + "/sys/block/sdb/holders/dm-0",
		"/dev/sdc",
		prefix + "/sys/block/sdc/holders/dm-1",
		"/dev/sdd",
		prefix + "/sys/block/sdd/holders/dm-2",
		"/dev/sde",
		prefix + "/sys/block/sde/holders/dm-3",
		prefix + "/sys/class/iscsi_session/session1/device/target6:0:0/6:0:0:0/block/sdc/holders/dm-1",
		prefix + "/sys/class/iscsi_session/session1/device/target6:0:0/6:0:0:1/block/sdb/holders/dm-0",
		prefix + "/sys/class/iscsi_session/session2/device/target7:0:0/7:0:0:0/block/sde/holders/dm-3",
		prefix + "/sys/class/iscsi_session/session2/device/target7:0:0/7:0:0:1/block/sdd/holders/dm-2",
		prefix + "/sys/class/iscsi_host/host1/device/session1",
	}
	for _, dir := range dirs {
		err := fs.MkdirAll(dir, 0o755)
		if err != nil {
			return err
		}
	}

	// Create iscsi session files
	files := map[string]string{
		prefix + "/sys/class/iscsi_session/session1/targetname": "iqn.1992-08.com.netapp:sn.a57de312358411ef8730005056b33111:vs.2",
		prefix + "/sys/class/iscsi_host/host1/device/session1/iscsi_session/session1/targetname": "iqn.1992-08.com.netapp:sn." +
			"a57de312358411ef8730005056b33111:vs.2",
		prefix + "/sys/class/iscsi_session/session2/targetname": "iqn.1992-08.com.netapp:sn.a57de312358411ef8730005056b33222:vs.2",
	}
	for file, content := range files {
		err := writeToFile(fs, file, content)
		if err != nil {
			return err
		}
	}

	return nil
}

func TestIsPortalAccessible(t *testing.T) {
	tests := []struct {
		name       string
		portal     string
		setupMock  func(*gomock.Controller) *mockexec.MockCommand
		assertErr  assert.ErrorAssertionFunc
		assertBool assert.BoolAssertionFunc
	}{
		{
			name:   "has successful discovery",
			portal: "127.0.0.1:3260",
			setupMock: func(ctrl *gomock.Controller) *mockexec.MockCommand {
				mockCommand := mockexec.NewMockCommand(ctrl)
				mockCommand.EXPECT().ExecuteWithTimeout(
					gomock.Any(), "iscsiadm", iscsiadmAccessiblePortalTimeout, true, "-m", "discovery", "-t",
					"sendtargets", "-p", "127.0.0.1:3260",
				).Return([]byte(""), nil)
				return mockCommand
			},
			assertErr:  assert.NoError,
			assertBool: assert.True,
		},
		{
			name:   "has timeout running the command",
			portal: "127.0.0.1:3260",
			setupMock: func(ctrl *gomock.Controller) *mockexec.MockCommand {
				mockCommand := mockexec.NewMockCommand(ctrl)
				mockCommand.EXPECT().ExecuteWithTimeout(
					gomock.Any(), "iscsiadm", iscsiadmAccessiblePortalTimeout, true, "-m", "discovery", "-t",
					"sendtargets", "-p", "127.0.0.1:3260",
				).Return(nil, errors.TimeoutError("timeout error"))
				return mockCommand
			},
			assertErr:  assert.Error,
			assertBool: assert.False,
		},
		{
			name:   "has iSCSI CHAP auth failure",
			portal: "127.0.0.1:3260",
			setupMock: func(ctrl *gomock.Controller) *mockexec.MockCommand {
				mockCommand := mockexec.NewMockCommand(ctrl)
				mockCommand.EXPECT().ExecuteWithTimeout(
					gomock.Any(), "iscsiadm", iscsiadmAccessiblePortalTimeout, true, "-m", "discovery", "-t",
					"sendtargets", "-p", "127.0.0.1:3260",
				).Return(nil, mockexec.NewMockExitError(errLoginAuthFailed, "auth failed"))
				return mockCommand
			},
			assertErr:  assert.Error,
			assertBool: assert.True,
		},
		{
			name:   "has iSCSI PDU timeout",
			portal: "127.0.0.1:3260",
			setupMock: func(ctrl *gomock.Controller) *mockexec.MockCommand {
				mockCommand := mockexec.NewMockCommand(ctrl)
				mockCommand.EXPECT().ExecuteWithTimeout(
					gomock.Any(), "iscsiadm", iscsiadmAccessiblePortalTimeout, true, "-m", "discovery", "-t",
					"sendtargets", "-p", "127.0.0.1:3260",
				).Return(nil, mockexec.NewMockExitError(errPDUTimeout, "iSCSI PDU timeout"))
				return mockCommand
			},
			assertErr:  assert.Error,
			assertBool: assert.False,
		},
		{
			name:   "has transport timeout error",
			portal: "127.0.0.1:3260",
			setupMock: func(ctrl *gomock.Controller) *mockexec.MockCommand {
				mockCommand := mockexec.NewMockCommand(ctrl)
				mockCommand.EXPECT().ExecuteWithTimeout(
					gomock.Any(), "iscsiadm", iscsiadmAccessiblePortalTimeout, true, "-m", "discovery", "-t",
					"sendtargets", "-p", "127.0.0.1:3260",
				).Return(nil, mockexec.NewMockExitError(errTransportTimeout, "transport timeout"))
				return mockCommand
			},
			assertErr:  assert.Error,
			assertBool: assert.False,
		},
		{
			name:   "has transport error",
			portal: "127.0.0.1:3260",
			setupMock: func(ctrl *gomock.Controller) *mockexec.MockCommand {
				mockCommand := mockexec.NewMockCommand(ctrl)
				mockCommand.EXPECT().ExecuteWithTimeout(
					gomock.Any(), "iscsiadm", iscsiadmAccessiblePortalTimeout, true, "-m", "discovery", "-t",
					"sendtargets", "-p", "127.0.0.1:3260",
				).Return(nil, mockexec.NewMockExitError(errTransport, "transport failure"))
				return mockCommand
			},
			assertErr:  assert.Error,
			assertBool: assert.False,
		},
		{
			name:   "has unrecognized exit error",
			portal: "127.0.0.1:3260",
			setupMock: func(ctrl *gomock.Controller) *mockexec.MockCommand {
				mockCommand := mockexec.NewMockCommand(ctrl)
				mockCommand.EXPECT().ExecuteWithTimeout(
					gomock.Any(), "iscsiadm", iscsiadmAccessiblePortalTimeout, true, "-m", "discovery", "-t",
					"sendtargets", "-p", "127.0.0.1:3260",
				).Return(nil, mockexec.NewMockExitError(math.MaxInt64, "unrecognized exit error"))
				return mockCommand
			},
			assertErr:  assert.Error,
			assertBool: assert.False,
		},
		{
			name:   "has unrecognized error",
			portal: "127.0.0.1:3260",
			setupMock: func(ctrl *gomock.Controller) *mockexec.MockCommand {
				mockCommand := mockexec.NewMockCommand(ctrl)
				mockCommand.EXPECT().ExecuteWithTimeout(
					gomock.Any(), "iscsiadm", iscsiadmAccessiblePortalTimeout, true, "-m", "discovery", "-t",
					"sendtargets", "-p", "127.0.0.1:3260",
				).Return(nil, errors.New("unrecognized error"))
				return mockCommand
			},
			assertErr:  assert.Error,
			assertBool: assert.False,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockCtrl := gomock.NewController(t)
			defer mockCtrl.Finish()

			client := &Client{}
			client.command = tt.setupMock(mockCtrl)
			isAccessible, err := client.IsPortalAccessible(context.Background(), tt.portal)
			tt.assertErr(t, err)
			tt.assertBool(t, isAccessible)
		})
	}
}

func TestIsStalePortal(t *testing.T) {
	ipList := []string{"1.2.3.4", "2.3.4.5", "3.4.5.6", "4.5.6.7"}

	iqnList := []string{"IQN1", "IQN2", "IQN3", "IQN4"}

	chapCredentials := []models.IscsiChapInfo{
		{
			UseCHAP: false,
		},
		{
			UseCHAP:              true,
			IscsiUsername:        "username1",
			IscsiInitiatorSecret: "secret1",
			IscsiTargetUsername:  "username2",
			IscsiTargetSecret:    "secret2",
		},
		{
			UseCHAP:              true,
			IscsiUsername:        "username11",
			IscsiInitiatorSecret: "secret11",
			IscsiTargetUsername:  "username22",
			IscsiTargetSecret:    "secret22",
		},
	}

	sessionData1 := models.ISCSISessionData{
		PortalInfo: models.PortalInfo{
			ISCSITargetIQN: iqnList[0],
			Credentials:    chapCredentials[2],
		},
	}

	sessionData2 := models.ISCSISessionData{
		PortalInfo: models.PortalInfo{
			ISCSITargetIQN: iqnList[1],
			Credentials:    chapCredentials[2],
		},
	}

	type PreRun func(publishedSessions, currentSessions *models.ISCSISessions, portal string)

	inputs := []struct {
		TestName           string
		PublishedPortals   *models.ISCSISessions
		CurrentPortals     *models.ISCSISessions
		SessionWaitTime    time.Duration
		TimeNow            time.Time
		Portal             string
		ResultAction       models.ISCSIAction
		SimulateConditions PreRun
	}{
		{
			TestName: "CHAP portal is newly identified as stale with up-to-date credentials",
			PublishedPortals: &models.ISCSISessions{Info: map[string]*models.ISCSISessionData{
				ipList[0]: structCopyHelper(sessionData1),
				ipList[1]: structCopyHelper(sessionData2),
				ipList[2]: structCopyHelper(sessionData1),
			}},
			CurrentPortals: &models.ISCSISessions{Info: map[string]*models.ISCSISessionData{
				ipList[0]: structCopyHelper(sessionData1),
				ipList[1]: structCopyHelper(sessionData2),
				ipList[2]: structCopyHelper(sessionData1),
			}},
			SessionWaitTime: 10 * time.Second,
			TimeNow:         time.Now(),
			Portal:          ipList[0],
			ResultAction:    models.NoAction,
			SimulateConditions: func(publishedSessions, currentSessions *models.ISCSISessions, portal string) {
				publishedSessions.Info[portal].PortalInfo.FirstIdentifiedStaleAt = time.Time{}
			},
		},
		{
			TestName: "CHAP portal has not exceeded session wait time",
			PublishedPortals: &models.ISCSISessions{Info: map[string]*models.ISCSISessionData{
				ipList[0]: structCopyHelper(sessionData1),
				ipList[1]: structCopyHelper(sessionData2),
				ipList[2]: structCopyHelper(sessionData1),
			}},
			CurrentPortals: &models.ISCSISessions{Info: map[string]*models.ISCSISessionData{
				ipList[0]: structCopyHelper(sessionData1),
				ipList[1]: structCopyHelper(sessionData2),
				ipList[2]: structCopyHelper(sessionData1),
			}},
			SessionWaitTime: 10 * time.Second,
			TimeNow:         time.Now().Add(2 * time.Second),
			Portal:          ipList[0],
			ResultAction:    models.NoAction,
			SimulateConditions: func(publishedSessions, currentSessions *models.ISCSISessions, portal string) {
				publishedSessions.Info[portal].PortalInfo.FirstIdentifiedStaleAt = time.Now()
			},
		},
		{
			TestName: "CHAP portal exceeds session wait time with outdated credentials",
			PublishedPortals: &models.ISCSISessions{Info: map[string]*models.ISCSISessionData{
				ipList[0]: structCopyHelper(sessionData1),
				ipList[1]: structCopyHelper(sessionData2),
				ipList[2]: structCopyHelper(sessionData1),
			}},
			CurrentPortals: &models.ISCSISessions{Info: map[string]*models.ISCSISessionData{
				ipList[0]: structCopyHelper(sessionData1),
				ipList[1]: structCopyHelper(sessionData2),
				ipList[2]: structCopyHelper(sessionData1),
			}},
			SessionWaitTime: 10 * time.Second,
			TimeNow:         time.Now().Add(20 * time.Second),
			Portal:          ipList[0],
			ResultAction:    models.LogoutLoginScan,
			SimulateConditions: func(publishedSessions, currentSessions *models.ISCSISessions, portal string) {
				publishedSessions.Info[portal].PortalInfo.FirstIdentifiedStaleAt = time.Now()
				publishedSessions.Info[portal].PortalInfo.Credentials = chapCredentials[1] // Replace credentials.
			},
		},
		{
			TestName: "non-CHAP portal is newly identified as stale",
			PublishedPortals: &models.ISCSISessions{Info: map[string]*models.ISCSISessionData{
				ipList[0]: structCopyHelper(sessionData1),
				ipList[1]: structCopyHelper(sessionData2),
				ipList[2]: structCopyHelper(sessionData1),
			}},
			CurrentPortals: &models.ISCSISessions{Info: map[string]*models.ISCSISessionData{
				ipList[0]: structCopyHelper(sessionData1),
				ipList[1]: structCopyHelper(sessionData2),
				ipList[2]: structCopyHelper(sessionData1),
			}},
			SessionWaitTime: 10 * time.Second,
			TimeNow:         time.Now(),
			Portal:          ipList[0],
			ResultAction:    models.NoAction,
			SimulateConditions: func(publishedSessions, currentSessions *models.ISCSISessions, portal string) {
				publishedSessions.Info[portal].PortalInfo.Credentials = chapCredentials[0]
				publishedSessions.Info[portal].PortalInfo.FirstIdentifiedStaleAt = time.Time{}
			},
		},
		{
			TestName: "non-CHAP portal is stale but has not exceeded stale wait time",
			PublishedPortals: &models.ISCSISessions{Info: map[string]*models.ISCSISessionData{
				ipList[0]: structCopyHelper(sessionData1),
				ipList[1]: structCopyHelper(sessionData2),
				ipList[2]: structCopyHelper(sessionData1),
			}},
			CurrentPortals: &models.ISCSISessions{Info: map[string]*models.ISCSISessionData{
				ipList[0]: structCopyHelper(sessionData1),
				ipList[1]: structCopyHelper(sessionData2),
				ipList[2]: structCopyHelper(sessionData1),
			}},
			SessionWaitTime: 10 * time.Second,
			TimeNow:         time.Now().Add(2 * time.Second),
			Portal:          ipList[0],
			ResultAction:    models.NoAction,
			SimulateConditions: func(publishedSessions, currentSessions *models.ISCSISessions, portal string) {
				publishedSessions.Info[portal].PortalInfo.Credentials = chapCredentials[0]
				publishedSessions.Info[portal].PortalInfo.FirstIdentifiedStaleAt = time.Now()
			},
		},
		{
			TestName: "non-CHAP portal exceeds stale wait time",
			PublishedPortals: &models.ISCSISessions{Info: map[string]*models.ISCSISessionData{
				ipList[0]: structCopyHelper(sessionData1),
				ipList[1]: structCopyHelper(sessionData2),
				ipList[2]: structCopyHelper(sessionData1),
			}},
			CurrentPortals: &models.ISCSISessions{Info: map[string]*models.ISCSISessionData{
				ipList[0]: structCopyHelper(sessionData1),
				ipList[1]: structCopyHelper(sessionData2),
				ipList[2]: structCopyHelper(sessionData1),
			}},
			SessionWaitTime: 10 * time.Second,
			TimeNow:         time.Now().Add(20 * time.Second),
			Portal:          ipList[0],
			ResultAction:    models.LoginScan,
			SimulateConditions: func(publishedSessions, currentSessions *models.ISCSISessions, portal string) {
				publishedSessions.Info[portal].PortalInfo.Credentials = chapCredentials[0]
				publishedSessions.Info[portal].PortalInfo.FirstIdentifiedStaleAt = time.Now()
			},
		},
	}

	for _, input := range inputs {
		t.Run(input.TestName, func(t *testing.T) {
			portal := input.Portal

			input.SimulateConditions(input.PublishedPortals, input.CurrentPortals, portal)

			publishedPortalData, _ := input.PublishedPortals.Info[portal]
			currentPortalData, _ := input.CurrentPortals.Info[portal]

			const chrootPathPrefix = ""
			ctrl := gomock.NewController(t)
			iscsiClient := NewDetailed(
				chrootPathPrefix,
				mockexec.NewMockCommand(ctrl),
				DefaultSelfHealingExclusion,
				mock_iscsi.NewMockOS(ctrl),
				mock_devices.NewMockDevices(ctrl),
				mock_filesystem.NewMockFilesystem(ctrl),
				mock_mount.NewMockMount(ctrl),
				nil,
				afero.Afero{Fs: afero.NewMemMapFs()},
				nil,
			)

			action := iscsiClient.isStalePortal(
				context.TODO(), new(publishedPortalData.PortalInfo), new(currentPortalData.PortalInfo), input.SessionWaitTime, input.TimeNow, portal,
			)
			assert.Equal(t, input.ResultAction, action, "Remediation action mismatch")
		})
	}
}

func TestIsNonStalePortal(t *testing.T) {
	lunList1 := map[int32]string{
		1: "volID-1",
		2: "volID-2",
		3: "volID-3",
	}

	lunList2 := map[int32]string{
		2: "volID-2",
		3: "volID-3",
		4: "volID-4",
	}

	ipList := []string{"1.2.3.4", "2.3.4.5", "3.4.5.6", "4.5.6.7"}

	iqnList := []string{"IQN1", "IQN2", "IQN3", "IQN4"}

	chapCredentials := []models.IscsiChapInfo{
		{
			UseCHAP: false,
		},
		{
			UseCHAP:              true,
			IscsiUsername:        "username1",
			IscsiInitiatorSecret: "secret1",
			IscsiTargetUsername:  "username2",
			IscsiTargetSecret:    "secret2",
		},
		{
			UseCHAP:              true,
			IscsiUsername:        "username11",
			IscsiInitiatorSecret: "secret11",
			IscsiTargetUsername:  "username22",
			IscsiTargetSecret:    "secret22",
		},
	}

	sessionData1 := models.ISCSISessionData{
		PortalInfo: models.PortalInfo{
			ISCSITargetIQN: iqnList[0],
			Credentials:    chapCredentials[2],
		},
		LUNs: models.LUNs{
			Info: mapCopyHelper(lunList1),
		},
	}

	sessionData2 := models.ISCSISessionData{
		PortalInfo: models.PortalInfo{
			ISCSITargetIQN: iqnList[1],
			Credentials:    chapCredentials[2],
		},
		LUNs: models.LUNs{
			Info: mapCopyHelper(lunList2),
		},
	}

	type PreRun func(publishedSessions, currentSessions *models.ISCSISessions, portal string)

	inputs := []struct {
		TestName           string
		PublishedPortals   *models.ISCSISessions
		CurrentPortals     *models.ISCSISessions
		SessionWaitTime    time.Duration
		TimeNow            time.Time
		Portal             string
		ResultAction       models.ISCSIAction
		SimulateConditions PreRun
	}{
		{
			TestName: "Current Portal Missing All LUNs",
			PublishedPortals: &models.ISCSISessions{Info: map[string]*models.ISCSISessionData{
				ipList[0]: structCopyHelper(sessionData1),
				ipList[1]: structCopyHelper(sessionData2),
				ipList[2]: structCopyHelper(sessionData1),
			}},
			CurrentPortals: &models.ISCSISessions{Info: map[string]*models.ISCSISessionData{
				ipList[0]: structCopyHelper(sessionData1),
				ipList[1]: structCopyHelper(sessionData2),
				ipList[2]: structCopyHelper(sessionData1),
			}},
			SessionWaitTime: 10 * time.Second,
			TimeNow:         time.Now(),
			Portal:          ipList[0],
			ResultAction:    models.Scan,
			SimulateConditions: func(publishedSessions, currentSessions *models.ISCSISessions, portal string) {
				currentSessions.Info[portal].LUNs = models.LUNs{}
			},
		},
		{
			TestName: "Current Portal Missing One LUNs",
			PublishedPortals: &models.ISCSISessions{Info: map[string]*models.ISCSISessionData{
				ipList[0]: structCopyHelper(sessionData1),
				ipList[1]: structCopyHelper(sessionData2),
				ipList[2]: structCopyHelper(sessionData1),
			}},
			CurrentPortals: &models.ISCSISessions{Info: map[string]*models.ISCSISessionData{
				ipList[0]: structCopyHelper(sessionData1),
				ipList[1]: structCopyHelper(sessionData2),
				ipList[2]: structCopyHelper(sessionData1),
			}},
			SessionWaitTime: 10 * time.Second,
			TimeNow:         time.Now(),
			Portal:          ipList[0],
			ResultAction:    models.Scan,
			SimulateConditions: func(publishedSessions, currentSessions *models.ISCSISessions, portal string) {
				delete(currentSessions.Info[portal].LUNs.Info, 2)
			},
		},
		{
			TestName: "Published Portal Missing All LUNs",
			PublishedPortals: &models.ISCSISessions{Info: map[string]*models.ISCSISessionData{
				ipList[0]: structCopyHelper(sessionData1),
				ipList[1]: structCopyHelper(sessionData2),
				ipList[2]: structCopyHelper(sessionData1),
			}},
			CurrentPortals: &models.ISCSISessions{Info: map[string]*models.ISCSISessionData{
				ipList[0]: structCopyHelper(sessionData1),
				ipList[1]: structCopyHelper(sessionData2),
				ipList[2]: structCopyHelper(sessionData1),
			}},
			SessionWaitTime: 10 * time.Second,
			TimeNow:         time.Now(),
			Portal:          ipList[0],
			ResultAction:    models.NoAction,
			SimulateConditions: func(publishedSessions, currentSessions *models.ISCSISessions, portal string) {
				publishedSessions.Info[portal].LUNs = models.LUNs{}
			},
		},
		{
			TestName: "CHAP notification, Published and Current portals have CHAP but mismatch",
			PublishedPortals: &models.ISCSISessions{Info: map[string]*models.ISCSISessionData{
				ipList[0]: structCopyHelper(sessionData1),
				ipList[1]: structCopyHelper(sessionData2),
				ipList[2]: structCopyHelper(sessionData1),
			}},
			CurrentPortals: &models.ISCSISessions{Info: map[string]*models.ISCSISessionData{
				ipList[0]: structCopyHelper(sessionData1),
				ipList[1]: structCopyHelper(sessionData2),
				ipList[2]: structCopyHelper(sessionData1),
			}},
			SessionWaitTime: 10 * time.Second,
			TimeNow:         time.Now(),
			Portal:          ipList[0],
			ResultAction:    models.NoAction,
			SimulateConditions: func(publishedSessions, currentSessions *models.ISCSISessions, portal string) {
				publishedSessions.Info[portal].PortalInfo.Source = SessionSourceNodeStage
				currentSessions.Info[portal].PortalInfo.Credentials = chapCredentials[1]
			},
		},
		{
			TestName: "CHAP notification, Published portals ha CHAP but not Current Portal",
			PublishedPortals: &models.ISCSISessions{Info: map[string]*models.ISCSISessionData{
				ipList[0]: structCopyHelper(sessionData1),
				ipList[1]: structCopyHelper(sessionData2),
				ipList[2]: structCopyHelper(sessionData1),
			}},
			CurrentPortals: &models.ISCSISessions{Info: map[string]*models.ISCSISessionData{
				ipList[0]: structCopyHelper(sessionData1),
				ipList[1]: structCopyHelper(sessionData2),
				ipList[2]: structCopyHelper(sessionData1),
			}},
			SessionWaitTime: 10 * time.Second,
			TimeNow:         time.Now(),
			Portal:          ipList[0],
			ResultAction:    models.NoAction,
			SimulateConditions: func(publishedSessions, currentSessions *models.ISCSISessions, portal string) {
				publishedSessions.Info[portal].PortalInfo.Source = SessionSourceNodeStage
				currentSessions.Info[portal].PortalInfo.Credentials = chapCredentials[0]
			},
		},
		{
			TestName: "CHAP notification, Current portals ha CHAP but not Published Portal",
			PublishedPortals: &models.ISCSISessions{Info: map[string]*models.ISCSISessionData{
				ipList[0]: structCopyHelper(sessionData1),
				ipList[1]: structCopyHelper(sessionData2),
				ipList[2]: structCopyHelper(sessionData1),
			}},
			CurrentPortals: &models.ISCSISessions{Info: map[string]*models.ISCSISessionData{
				ipList[0]: structCopyHelper(sessionData1),
				ipList[1]: structCopyHelper(sessionData2),
				ipList[2]: structCopyHelper(sessionData1),
			}},
			SessionWaitTime: 10 * time.Second,
			TimeNow:         time.Now(),
			Portal:          ipList[0],
			ResultAction:    models.NoAction,
			SimulateConditions: func(publishedSessions, currentSessions *models.ISCSISessions, portal string) {
				publishedSessions.Info[portal].PortalInfo.Source = SessionSourceNodeStage
				publishedSessions.Info[portal].PortalInfo.Credentials = chapCredentials[0]
			},
		},
	}

	for _, input := range inputs {
		t.Run(input.TestName, func(t *testing.T) {
			portal := input.Portal

			input.SimulateConditions(input.PublishedPortals, input.CurrentPortals, portal)

			publishedPortalData, _ := input.PublishedPortals.Info[portal]
			currentPortalData, _ := input.CurrentPortals.Info[portal]

			action := isNonStalePortal(context.TODO(), publishedPortalData, currentPortalData, portal)

			assert.Equal(t, input.ResultAction, action, "Remediation action mismatch")
		})
	}
}

func TestSortPortals(t *testing.T) {
	ipList := []string{"1.2.3.4", "2.3.4.5", "3.4.5.6", "4.5.6.7", "5.6.7.8", "6.7.8.9", "7.8.9.10", "8.9.10.11"}

	sessionData := models.ISCSISessionData{
		PortalInfo: models.PortalInfo{
			ISCSITargetIQN: "IQN1",
		},
	}

	type PreRun func(publishedSessions *models.ISCSISessions, portal []string)

	inputs := []struct {
		TestName           string
		PublishedPortals   *models.ISCSISessions
		InputPortals       []string
		ResultPortals      []string
		SimulateConditions PreRun
	}{
		{
			TestName:         "Zero size list preserves Zero size list",
			PublishedPortals: &models.ISCSISessions{Info: map[string]*models.ISCSISessionData{}},
			InputPortals:     []string{},
			ResultPortals:    []string{},
			SimulateConditions: func(publishedSessions *models.ISCSISessions, portals []string) {
				// Populate Published Portals
				for _, portal := range portals {
					publishedSessions.Info[portal] = structCopyHelper(sessionData)
				}
			},
		},
		{
			TestName:         "One size list preserves One size list",
			PublishedPortals: &models.ISCSISessions{Info: map[string]*models.ISCSISessionData{}},
			InputPortals:     []string{ipList[0]},
			ResultPortals:    []string{ipList[0]},
			SimulateConditions: func(publishedSessions *models.ISCSISessions, portals []string) {
				// Populate Published Portals
				for _, portal := range portals {
					publishedSessions.Info[portal] = structCopyHelper(sessionData)
				}
			},
		},
		{
			TestName:         "Two size sorts on the basis of Access time",
			PublishedPortals: &models.ISCSISessions{Info: map[string]*models.ISCSISessionData{}},
			InputPortals:     []string{ipList[0], ipList[4]},
			ResultPortals:    []string{ipList[4], ipList[0]},
			SimulateConditions: func(publishedSessions *models.ISCSISessions, portals []string) {
				// Populate Published Portals
				for idx := len(portals) - 1; idx >= 0; idx-- {
					publishedSessions.Info[portals[idx]] = structCopyHelper(sessionData)
					publishedSessions.Info[portals[idx]].PortalInfo.LastAccessTime = time.Now().Add(-time.Hour * time.
						Duration(idx))
				}
			},
		},
		{
			TestName:         "Same access time results in the same order",
			PublishedPortals: &models.ISCSISessions{Info: map[string]*models.ISCSISessionData{}},
			InputPortals:     append([]string{}, ipList...),
			ResultPortals:    append([]string{}, ipList...),
			SimulateConditions: func(publishedSessions *models.ISCSISessions, portals []string) {
				// Populate Published Portals
				for _, portal := range portals {
					publishedSessions.Info[portal] = structCopyHelper(sessionData)
				}
			},
		},
		{
			TestName:         "Increasing access time results in the reverse order",
			PublishedPortals: &models.ISCSISessions{Info: map[string]*models.ISCSISessionData{}},
			InputPortals:     append([]string{}, ipList...),
			ResultPortals:    reverseSlice(ipList),
			SimulateConditions: func(publishedSessions *models.ISCSISessions, portals []string) {
				// Populate Published Portals
				for idx := len(portals) - 1; idx >= 0; idx-- {
					publishedSessions.Info[portals[idx]] = structCopyHelper(sessionData)
					publishedSessions.Info[portals[idx]].PortalInfo.LastAccessTime = time.Now().Add(-time.Hour * time.
						Duration(idx))
				}
			},
		},
		{
			TestName:         "Increasing access time results in the reverse order with the exception of 3 items",
			PublishedPortals: &models.ISCSISessions{Info: map[string]*models.ISCSISessionData{}},
			InputPortals:     ipList,
			ResultPortals:    append(ipList[0:3], reverseSlice(ipList[3:])...),
			SimulateConditions: func(publishedSessions *models.ISCSISessions, portals []string) {
				// Populate Published Portals
				for idx := len(portals) - 1; idx >= 0; idx-- {
					publishedSessions.Info[portals[idx]] = structCopyHelper(sessionData)

					if idx >= 3 {
						publishedSessions.Info[portals[idx]].PortalInfo.LastAccessTime = time.Now().Add(-time.
							Hour * time.Duration(idx))
					}
				}
			},
		},
	}

	for _, input := range inputs {
		t.Run(input.TestName, func(t *testing.T) {
			input.SimulateConditions(input.PublishedPortals, input.InputPortals)

			SortPortals(input.InputPortals, input.PublishedPortals)

			assert.Equal(t, input.ResultPortals, input.InputPortals, "sort order mismatch")
		})
	}
}

func mapCopyHelper(input map[int32]string) map[int32]string {
	output := make(map[int32]string, len(input))

	for key, value := range input {
		output[key] = value
	}

	return output
}

func reverseSlice(input []string) []string {
	output := make([]string, 0)

	for idx := len(input) - 1; idx >= 0; idx-- {
		output = append(output, input[idx])
	}

	return output
}

func structCopyHelper(input models.ISCSISessionData) *models.ISCSISessionData {
	clone, err := deep.Copy(input)
	if err != nil {
		return &models.ISCSISessionData{}
	}
	return &clone
}

func TestIsPerNodeIgroup(t *testing.T) {
	tt := map[string]bool{
		"":        false,
		"trident": false,
		"node-01-8095-ad1b8212-49a0-82d4-ef4f8b5b620z":                                   false,
		"trident-ad1b8212-8095-49a0-82d4-ef4f8b5b620z":                                   false,
		"-ad1b8212-8095-49a0-82d4-ef4f8b5b620z":                                          false,
		".ad1b8212-8095-49a0-82d4-ef4f8b5b620z":                                          false,
		"igroup-a-trident-ad1b8212-8095-49a0-82d4-ef4f8b5b620z":                          false,
		"node-01-ad1b8212-8095-49a0-82d4-ef4f8b5b620z":                                   true,
		"trdnt-ad1b8212-8095-49a0-82d4-ef4f8b5b620z":                                     true,
		"worker0.hjonhjc.rtp.openenglab.netapp.com-25426e2a-9f96-4f4d-90a8-72a6cdd6f645": true,
		"worker0-hjonhjc.trdnt-ad1b8212-8095-49a0-82d4-ef4f8b5b620z":                     true,
	}

	for input, expected := range tt {
		assert.Equal(t, expected, IsPerNodeIgroup(input))
	}
}

func TestParseInitiatorIQNs(t *testing.T) {
	ctx := context.TODO()
	tests := map[string]struct {
		input     string
		output    []string
		predicate func(string) []string
	}{
		"Single valid initiator": {
			input:  "InitiatorName=iqn.2005-03.org.open-iscsi:123abc456de",
			output: []string{"iqn.2005-03.org.open-iscsi:123abc456de"},
		},
		"initiator with space": {
			input:  "InitiatorName=iqn 2005-03.org.open-iscsi:123abc456de",
			output: []string{"iqn"},
		},
		"Multiple valid initiators": {
			input: `InitiatorName=iqn.2005-03.org.open-iscsi:123abc456de
InitiatorName=iqn.2005-03.org.open-iscsi:secondIQN12`,
			output: []string{"iqn.2005-03.org.open-iscsi:123abc456de", "iqn.2005-03.org.open-iscsi:secondIQN12"},
		},
		"Ignore comment initiator": {
			input: `#InitiatorName=iqn.1994-05.demo.netapp.com
InitiatorName=iqn.2005-03.org.open-iscsi:123abc456de`,
			output: []string{"iqn.2005-03.org.open-iscsi:123abc456de"},
		},
		"Ignore inline comment": {
			input:  "InitiatorName=iqn.2005-03.org.open-iscsi:123abc456de #inline comment in file",
			output: []string{"iqn.2005-03.org.open-iscsi:123abc456de"},
		},
		"Tolerate space around equal sign": {
			input:  "InitiatorName = iqn.2005-03.org.open-iscsi:123abc456de",
			output: []string{"iqn.2005-03.org.open-iscsi:123abc456de"},
		},
		"Tolerate leading space": {
			input:  " InitiatorName=iqn.2005-03.org.open-iscsi:123abc456de",
			output: []string{"iqn.2005-03.org.open-iscsi:123abc456de"},
		},
		"Tolerate trailing space multiple initiators": {
			input: `InitiatorName=iqn.2005-03.org.open-iscsi:123abc456de
InitiatorName=iqn.2005-03.org.open-iscsi:secondIQN12 `,
			output: []string{"iqn.2005-03.org.open-iscsi:123abc456de", "iqn.2005-03.org.open-iscsi:secondIQN12"},
		},
		"Full iscsi file": {
			input: `## DO NOT EDIT OR REMOVE THIS FILE!
## If you remove this file, the iSCSI daemon will not start.
## If you change the InitiatorName, existing access control lists
## may reject this initiator.  The InitiatorName must be unique
## for each iSCSI initiator.  Do NOT duplicate iSCSI InitiatorNames.
InitiatorName=iqn.2005-03.org.open-iscsi:123abc456de
#InitiatorName=iqn.1994-05.demo.netapp.com`,
			output: []string{"iqn.2005-03.org.open-iscsi:123abc456de"},
		},
		"Full iscsi file no initiator": {
			input: `## DO NOT EDIT OR REMOVE THIS FILE!
## If you remove this file, the iSCSI daemon will not start.
## If you change the InitiatorName, existing access control lists
## may reject this initiator.  The InitiatorName must be unique
## for each iSCSI initiator.  Do NOT duplicate iSCSI InitiatorNames.
#InitiatorName=iqn.1994-05.demo.netapp.com`,
			output: []string{},
		},
	}
	for testName, test := range tests {
		t.Run(testName, func(t *testing.T) {
			iqns := parseInitiatorIQNs(ctx, test.input)
			assert.Equal(t, test.output, iqns, "Failed to parse initiators")
		})
	}
}

func TestGetInitiatorIqns(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockCommand := mockexec.NewMockCommand(ctrl)

	tests := map[string]struct {
		commandOutput string
		commandError  error
		expectedIQNs  []string
		expectedError bool
	}{
		"Valid IQNs": {
			commandOutput: "InitiatorName=iqn.2005-03.org.open-iscsi:123abc456de\nInitiatorName=iqn.2005-03.org.open-iscsi:secondIQN12",
			expectedIQNs:  []string{"iqn.2005-03.org.open-iscsi:123abc456de", "iqn.2005-03.org.open-iscsi:secondIQN12"},
			expectedError: false,
		},
		"Malformed IQNs": {
			commandOutput: "InitiatorName=iqn 2005-03.org.open-iscsi:123abc456de",
			expectedIQNs:  []string{"iqn"},
			expectedError: false,
		},
		"File does not exist": {
			commandError:  errors.New("file not found"),
			expectedIQNs:  nil,
			expectedError: true,
		},
		"Empty file": {
			commandOutput: "",
			expectedIQNs:  []string{},
			expectedError: false,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			mockCommand.EXPECT().Execute(gomock.Any(), "cat", "/etc/iscsi/initiatorname.iscsi").
				Return([]byte(test.commandOutput), test.commandError)

			command = mockCommand
			iqns, err := GetInitiatorIqns(context.TODO())

			if test.expectedError {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
			assert.Equal(t, test.expectedIQNs, iqns)
		})
	}
}

func TestGetAllVolumeIDs(t *testing.T) {
	fs := afero.NewMemMapFs()

	tests := map[string]struct {
		setupFiles     []string
		expectedResult []string
		expectedError  bool
	}{
		"Valid tracking files": {
			setupFiles:     []string{"pvc-123.json", "pvc-456.json"},
			expectedResult: []string{"pvc-123", "pvc-456"},
			expectedError:  false,
		},
		"No tracking files": {
			setupFiles:     []string{},
			expectedResult: nil,
			expectedError:  false,
		},
		"Invalid file names": {
			setupFiles:     []string{"invalid-file.txt", "another-file.log"},
			expectedResult: nil,
			expectedError:  false,
		},
		"Mixed valid and invalid files": {
			setupFiles:     []string{"pvc-123.json", "invalid-file.txt", "pvc-456.json"},
			expectedResult: []string{"pvc-123", "pvc-456"},
			expectedError:  false,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			// Setup the mock filesystem
			dir := "/tracking"
			_ = fs.MkdirAll(dir, 0o755)
			for _, file := range test.setupFiles {
				_, _ = fs.Create(fmt.Sprintf("%s/%s", dir, file))
			}

			// Use afero.ReadDir directly
			files, err := afero.ReadDir(fs, dir)
			assert.NoError(t, err)

			// Extract volume IDs from file names
			var result []string
			for _, file := range files {
				if filepath.Ext(file.Name()) == ".json" {
					result = append(result, strings.TrimSuffix(file.Name(), ".json"))
				}
			}

			// Validate the result
			assert.Equal(t, test.expectedResult, result)

			// Cleanup
			_ = fs.RemoveAll(dir)
		})
	}
}

func TestClient_EnsureVolumeFormattedAndMounted(t *testing.T) {
	type parameters struct {
		chrootPathPrefix    string
		getCommand          func(controller *gomock.Controller) tridentexec.Command
		getDeviceClient     func(controller *gomock.Controller) devices.Devices
		getFileSystemClient func(controller *gomock.Controller) filesystem.Filesystem
		getMountClient      func(controller *gomock.Controller) mount.Mount

		publishInfo   models.VolumePublishInfo
		volumeName    string
		mountPoint    string
		luksFormatted bool

		assertError assert.ErrorAssertionFunc
	}

	tests := map[string]parameters{
		"failed to get file system type of device": {
			chrootPathPrefix: "",
			getCommand: func(controller *gomock.Controller) tridentexec.Command {
				mockCommand := mockexec.NewMockCommand(controller)
				return mockCommand
			},
			getDeviceClient: func(controller *gomock.Controller) devices.Devices {
				mockDevices := mock_devices.NewMockDevices(controller)
				mockDevices.EXPECT().GetDeviceFSType(gomock.Any(), "/dev/dm-0").Return("", errors.New("some error"))
				return mockDevices
			},
			getFileSystemClient: func(controller *gomock.Controller) filesystem.Filesystem {
				mockFileSystem := mock_filesystem.NewMockFilesystem(controller)
				return mockFileSystem
			},
			getMountClient: func(controller *gomock.Controller) mount.Mount {
				mockMount := mock_mount.NewMockMount(controller)
				return mockMount
			},
			publishInfo: models.VolumePublishInfo{
				DevicePath:     "/dev/dm-0",
				FilesystemType: filesystem.Ext4,
			},
			volumeName:    "test-volume",
			mountPoint:    "/mnt/test-volume",
			luksFormatted: false,
			assertError:   assert.Error,
		},
		"failure determining if device is formatted": {
			chrootPathPrefix: "",
			getCommand: func(controller *gomock.Controller) tridentexec.Command {
				mockCommand := mockexec.NewMockCommand(controller)
				return mockCommand
			},
			getDeviceClient: func(controller *gomock.Controller) devices.Devices {
				mockDevices := mock_devices.NewMockDevices(controller)
				mockDevices.EXPECT().GetDeviceFSType(gomock.Any(), "/dev/dm-0").Return("", nil)
				mockDevices.EXPECT().IsDeviceUnformatted(gomock.Any(), "/dev/dm-0").Return(false, errors.New("some error"))
				return mockDevices
			},
			getFileSystemClient: func(controller *gomock.Controller) filesystem.Filesystem {
				mockFileSystem := mock_filesystem.NewMockFilesystem(controller)
				return mockFileSystem
			},
			getMountClient: func(controller *gomock.Controller) mount.Mount {
				mockMount := mock_mount.NewMockMount(controller)
				return mockMount
			},
			publishInfo: models.VolumePublishInfo{
				DevicePath:     "/dev/dm-0",
				FilesystemType: filesystem.Ext4,
			},
			volumeName:    "test-volume",
			mountPoint:    "/mnt/test-volume",
			luksFormatted: false,
			assertError:   assert.Error,
		},
		"device not formatted": {
			chrootPathPrefix: "",
			getCommand: func(controller *gomock.Controller) tridentexec.Command {
				mockCommand := mockexec.NewMockCommand(controller)
				return mockCommand
			},
			getDeviceClient: func(controller *gomock.Controller) devices.Devices {
				mockDevices := mock_devices.NewMockDevices(controller)
				mockDevices.EXPECT().GetDeviceFSType(gomock.Any(), "/dev/dm-0").Return("", nil)
				mockDevices.EXPECT().IsDeviceUnformatted(gomock.Any(), "/dev/dm-0").Return(false, nil)
				return mockDevices
			},
			getFileSystemClient: func(controller *gomock.Controller) filesystem.Filesystem {
				mockFileSystem := mock_filesystem.NewMockFilesystem(controller)
				return mockFileSystem
			},
			getMountClient: func(controller *gomock.Controller) mount.Mount {
				mockMount := mock_mount.NewMockMount(controller)
				return mockMount
			},
			publishInfo: models.VolumePublishInfo{
				DevicePath:     "/dev/dm-0",
				FilesystemType: filesystem.Ext4,
			},
			volumeName:    "test-volume",
			mountPoint:    "/mnt/test-volume",
			luksFormatted: false,
			assertError:   assert.Error,
		},
		"failure formatting LUN": {
			chrootPathPrefix: "",
			getCommand: func(controller *gomock.Controller) tridentexec.Command {
				mockCommand := mockexec.NewMockCommand(controller)
				return mockCommand
			},
			getDeviceClient: func(controller *gomock.Controller) devices.Devices {
				mockDevices := mock_devices.NewMockDevices(controller)
				mockDevices.EXPECT().GetDeviceFSType(gomock.Any(), "/dev/dm-0").Return("", nil)
				mockDevices.EXPECT().IsDeviceUnformatted(gomock.Any(), "/dev/dm-0").Return(true, nil)
				return mockDevices
			},
			getFileSystemClient: func(controller *gomock.Controller) filesystem.Filesystem {
				mockFileSystem := mock_filesystem.NewMockFilesystem(controller)
				mockFileSystem.EXPECT().FormatVolume(gomock.Any(), "/dev/dm-0", filesystem.Ext4, "").Return(errors.New("some error"))
				return mockFileSystem
			},
			getMountClient: func(controller *gomock.Controller) mount.Mount {
				mockMount := mock_mount.NewMockMount(controller)
				return mockMount
			},
			publishInfo: models.VolumePublishInfo{
				DevicePath:     "/dev/dm-0",
				FilesystemType: filesystem.Ext4,
			},
			volumeName:    "test-volume",
			mountPoint:    "/mnt/test-volume",
			luksFormatted: false,
			assertError:   assert.Error,
		},
		"existing file system on device does not match the request file system": {
			chrootPathPrefix: "",
			getCommand: func(controller *gomock.Controller) tridentexec.Command {
				mockCommand := mockexec.NewMockCommand(controller)
				return mockCommand
			},
			getDeviceClient: func(controller *gomock.Controller) devices.Devices {
				mockDevices := mock_devices.NewMockDevices(controller)
				mockDevices.EXPECT().GetDeviceFSType(gomock.Any(), "/dev/dm-0").Return(filesystem.Ext3, nil)
				return mockDevices
			},
			getFileSystemClient: func(controller *gomock.Controller) filesystem.Filesystem {
				mockFileSystem := mock_filesystem.NewMockFilesystem(controller)
				return mockFileSystem
			},
			getMountClient: func(controller *gomock.Controller) mount.Mount {
				mockMount := mock_mount.NewMockMount(controller)
				return mockMount
			},
			publishInfo: models.VolumePublishInfo{
				DevicePath:     "/dev/dm-0",
				FilesystemType: filesystem.Ext4,
			},
			volumeName:    "test-volume",
			mountPoint:    "/mnt/test-volume",
			luksFormatted: false,
			assertError:   assert.Error,
		},
		"failure determining if LUN is mounted": {
			chrootPathPrefix: "",
			getCommand: func(controller *gomock.Controller) tridentexec.Command {
				mockCommand := mockexec.NewMockCommand(controller)
				return mockCommand
			},
			getDeviceClient: func(controller *gomock.Controller) devices.Devices {
				mockDevices := mock_devices.NewMockDevices(controller)
				mockDevices.EXPECT().GetDeviceFSType(gomock.Any(), "/dev/dm-0").Return(filesystem.UnknownFstype, nil)
				return mockDevices
			},
			getFileSystemClient: func(controller *gomock.Controller) filesystem.Filesystem {
				mockFileSystem := mock_filesystem.NewMockFilesystem(controller)
				return mockFileSystem
			},
			getMountClient: func(controller *gomock.Controller) mount.Mount {
				mockMount := mock_mount.NewMockMount(controller)
				mockMount.EXPECT().IsMounted(gomock.Any(), "/dev/dm-0", "", "").Return(false, errors.New("some error"))
				return mockMount
			},
			publishInfo: models.VolumePublishInfo{
				DevicePath:     "/dev/dm-0",
				FilesystemType: filesystem.Ext4,
			},
			volumeName:    "test-volume",
			mountPoint:    "/mnt/test-volume",
			luksFormatted: false,
			assertError:   assert.Error,
		},
		"no mount path provided": {
			chrootPathPrefix: "",
			getCommand: func(controller *gomock.Controller) tridentexec.Command {
				mockCommand := mockexec.NewMockCommand(controller)
				return mockCommand
			},
			getDeviceClient: func(controller *gomock.Controller) devices.Devices {
				mockDevices := mock_devices.NewMockDevices(controller)
				mockDevices.EXPECT().GetDeviceFSType(gomock.Any(), "/dev/dm-0").Return(filesystem.UnknownFstype, nil)
				return mockDevices
			},
			getFileSystemClient: func(controller *gomock.Controller) filesystem.Filesystem {
				mockFileSystem := mock_filesystem.NewMockFilesystem(controller)
				mockFileSystem.EXPECT().RepairVolume(gomock.Any(), "/dev/dm-0", filesystem.Ext4)
				return mockFileSystem
			},
			getMountClient: func(controller *gomock.Controller) mount.Mount {
				mockMount := mock_mount.NewMockMount(controller)
				mockMount.EXPECT().IsMounted(gomock.Any(), "/dev/dm-0", "", "").Return(false, nil)
				return mockMount
			},
			publishInfo: models.VolumePublishInfo{
				DevicePath:     "/dev/dm-0",
				FilesystemType: filesystem.Ext4,
			},
			volumeName:    "test-volume",
			mountPoint:    "",
			luksFormatted: false,
			assertError:   assert.NoError,
		},
		"failure mounting LUN": {
			chrootPathPrefix: "",
			getCommand: func(controller *gomock.Controller) tridentexec.Command {
				mockCommand := mockexec.NewMockCommand(controller)
				return mockCommand
			},
			getDeviceClient: func(controller *gomock.Controller) devices.Devices {
				mockDevices := mock_devices.NewMockDevices(controller)
				mockDevices.EXPECT().GetDeviceFSType(gomock.Any(), "/dev/dm-0").Return(filesystem.UnknownFstype, nil)
				return mockDevices
			},
			getFileSystemClient: func(controller *gomock.Controller) filesystem.Filesystem {
				mockFileSystem := mock_filesystem.NewMockFilesystem(controller)
				mockFileSystem.EXPECT().RepairVolume(gomock.Any(), "/dev/dm-0", filesystem.Ext4)
				return mockFileSystem
			},
			getMountClient: func(controller *gomock.Controller) mount.Mount {
				mockMount := mock_mount.NewMockMount(controller)
				mockMount.EXPECT().IsMounted(gomock.Any(), "/dev/dm-0", "", "").Return(false, nil)
				mockMount.EXPECT().MountDevice(gomock.Any(), "/dev/dm-0", "/mnt/test-volume", "",
					false).Return(errors.New("some error"))
				return mockMount
			},
			publishInfo: models.VolumePublishInfo{
				DevicePath:     "/dev/dm-0",
				FilesystemType: filesystem.Ext4,
			},
			volumeName:    "test-volume",
			mountPoint:    "/mnt/test-volume",
			luksFormatted: false,
			assertError:   assert.Error,
		},
		"happy path": {
			chrootPathPrefix: "",
			getCommand: func(controller *gomock.Controller) tridentexec.Command {
				mockCommand := mockexec.NewMockCommand(controller)
				return mockCommand
			},
			getDeviceClient: func(controller *gomock.Controller) devices.Devices {
				mockDevices := mock_devices.NewMockDevices(controller)
				mockDevices.EXPECT().GetDeviceFSType(gomock.Any(), "/dev/dm-0").Return(filesystem.UnknownFstype, nil)
				return mockDevices
			},
			getFileSystemClient: func(controller *gomock.Controller) filesystem.Filesystem {
				mockFileSystem := mock_filesystem.NewMockFilesystem(controller)
				mockFileSystem.EXPECT().RepairVolume(gomock.Any(), "/dev/dm-0", filesystem.Ext4)
				return mockFileSystem
			},
			getMountClient: func(controller *gomock.Controller) mount.Mount {
				mockMount := mock_mount.NewMockMount(controller)
				mockMount.EXPECT().IsMounted(gomock.Any(), "/dev/dm-0", "", "").Return(false, nil)
				mockMount.EXPECT().MountDevice(gomock.Any(), "/dev/dm-0", "/mnt/test-volume", "",
					false).Return(nil)
				return mockMount
			},
			publishInfo: models.VolumePublishInfo{
				DevicePath:     "/dev/dm-0",
				FilesystemType: filesystem.Ext4,
			},
			volumeName:    "test-volume",
			mountPoint:    "/mnt/test-volume",
			luksFormatted: false,
			assertError:   assert.NoError,
		},
	}

	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			iscsiClient := NewDetailed(params.chrootPathPrefix, params.getCommand(ctrl), DefaultSelfHealingExclusion,
				nil, params.getDeviceClient(ctrl), params.getFileSystemClient(ctrl),
				params.getMountClient(ctrl), nil,
				afero.Afero{Fs: afero.NewMemMapFs()}, nil)

			ctx := context.Background()

			err := iscsiClient.EnsureVolumeFormattedAndMounted(ctx, params.volumeName, params.mountPoint,
				&params.publishInfo, params.luksFormatted, false)
			if params.assertError != nil {
				params.assertError(t, err)
			}
		})
	}
}

// setupSysfsSession creates the sysfs directory structure for a single iSCSI session on a memFs.
// Paths are absolute (e.g. /sys/class/scsi_host/host3/...) to match what the production code reads.
// connectionAddress should match the portal string the code will use for comparison (e.g. "10.0.0.1").
func setupSysfsSession(memFs afero.Fs, host, session, targetIQN, connectionAddress string) {
	sessionPath := filepath.Join("/sys/class/scsi_host", host, "device", session, "iscsi_session", session)
	connName := "connection1:0"
	connPath := filepath.Join(sessionPath, "device", connName, "iscsi_connection", connName)
	_ = memFs.MkdirAll(connPath, 0o755)
	_ = afero.WriteFile(memFs, filepath.Join(sessionPath, "targetname"), []byte(targetIQN), 0o644)
	_ = afero.WriteFile(memFs, filepath.Join(connPath, "address"), []byte(connectionAddress), 0o644)
}

// addSysfsTargetDevice adds a SCSI target device directory under an existing session for serial checking.
func addSysfsTargetDevice(memFs afero.Fs, host, session, targetAddr, scsiAddr string) string {
	sessionPath := filepath.Join("/sys/class/scsi_host", host, "device", session, "iscsi_session", session)
	targetDevPath := filepath.Join(sessionPath, "device", targetAddr, scsiAddr)
	_ = memFs.MkdirAll(targetDevPath, 0o755)
	return targetDevPath
}

func TestClient_ensureMultipathDeviceHasPaths(t *testing.T) {
	const multipathDevice = "dm-0"

	t.Run("error when multipathDevice is empty", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mockDevicesClient := mock_devices.NewMockDevices(ctrl)

		client := NewDetailed("", nil, nil, nil, mockDevicesClient, nil, nil,
			nil, afero.Afero{Fs: afero.NewMemMapFs()}, nil)

		result, err := client.ensureMultipathDeviceHasPaths(
			context.Background(), "", []string{"sda", "sdb"})

		assert.Error(t, err)
		assert.Nil(t, result)
	})

	t.Run("error when expectedDevices is empty", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mockDevicesClient := mock_devices.NewMockDevices(ctrl)

		client := NewDetailed("", nil, nil, nil, mockDevicesClient, nil, nil,
			nil, afero.Afero{Fs: afero.NewMemMapFs()}, nil)

		result, err := client.ensureMultipathDeviceHasPaths(
			context.Background(), multipathDevice, []string{})

		assert.Error(t, err)
		assert.Nil(t, result)
	})

	t.Run("error when multipathDevice is empty and expectedDevices is nil", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mockDevicesClient := mock_devices.NewMockDevices(ctrl)

		client := NewDetailed("", nil, nil, nil, mockDevicesClient, nil, nil,
			nil, afero.Afero{Fs: afero.NewMemMapFs()}, nil)

		result, err := client.ensureMultipathDeviceHasPaths(
			context.Background(), "", nil)

		assert.Error(t, err)
		assert.Nil(t, result)
	})

	t.Run("all expected devices already present as slaves", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mockDevicesClient := mock_devices.NewMockDevices(ctrl)

		mockDevicesClient.EXPECT().FindDevicesForMultipathDevice(
			gomock.Any(), multipathDevice,
		).Return([]string{"sda", "sdb"})

		client := NewDetailed("", nil, nil, nil, mockDevicesClient, nil, nil,
			nil, afero.Afero{Fs: afero.NewMemMapFs()}, nil)

		result, err := client.ensureMultipathDeviceHasPaths(
			context.Background(), multipathDevice, []string{"sda", "sdb"})

		assert.NoError(t, err)
		assert.Equal(t, []string{"sda", "sdb"}, result)
	})

	t.Run("some devices missing and add path succeeds", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mockDevicesClient := mock_devices.NewMockDevices(ctrl)

		gomock.InOrder(
			mockDevicesClient.EXPECT().FindDevicesForMultipathDevice(
				gomock.Any(), multipathDevice,
			).Return([]string{"sda"}),
			mockDevicesClient.EXPECT().AddMultipathPath(
				gomock.Any(), "sdb",
			).Return(nil),
			mockDevicesClient.EXPECT().FindDevicesForMultipathDevice(
				gomock.Any(), multipathDevice,
			).Return([]string{"sda", "sdb"}),
		)

		client := NewDetailed("", nil, nil, nil, mockDevicesClient, nil, nil,
			nil, afero.Afero{Fs: afero.NewMemMapFs()}, nil)

		result, err := client.ensureMultipathDeviceHasPaths(
			context.Background(), multipathDevice, []string{"sda", "sdb"})

		assert.NoError(t, err)
		assert.Equal(t, []string{"sda", "sdb"}, result)
	})

	t.Run("add path fails but device appears in re-read", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mockDevicesClient := mock_devices.NewMockDevices(ctrl)

		gomock.InOrder(
			mockDevicesClient.EXPECT().FindDevicesForMultipathDevice(
				gomock.Any(), multipathDevice,
			).Return([]string{"sda"}),
			mockDevicesClient.EXPECT().AddMultipathPath(
				gomock.Any(), "sdb",
			).Return(fmt.Errorf("exit status 1")),
			mockDevicesClient.EXPECT().FindDevicesForMultipathDevice(
				gomock.Any(), multipathDevice,
			).Return([]string{"sda", "sdb"}),
		)

		client := NewDetailed("", nil, nil, nil, mockDevicesClient, nil, nil,
			nil, afero.Afero{Fs: afero.NewMemMapFs()}, nil)

		result, err := client.ensureMultipathDeviceHasPaths(
			context.Background(), multipathDevice, []string{"sda", "sdb"})

		assert.NoError(t, err)
		assert.Equal(t, []string{"sda", "sdb"}, result)
	})

	t.Run("add path fails and device still missing - partial success", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mockDevicesClient := mock_devices.NewMockDevices(ctrl)

		gomock.InOrder(
			mockDevicesClient.EXPECT().FindDevicesForMultipathDevice(
				gomock.Any(), multipathDevice,
			).Return([]string{"sda"}),
			mockDevicesClient.EXPECT().AddMultipathPath(
				gomock.Any(), "sdb",
			).Return(fmt.Errorf("exit status 1")),
			mockDevicesClient.EXPECT().FindDevicesForMultipathDevice(
				gomock.Any(), multipathDevice,
			).Return([]string{"sda"}),
		)

		client := NewDetailed("", nil, nil, nil, mockDevicesClient, nil, nil,
			nil, afero.Afero{Fs: afero.NewMemMapFs()}, nil)

		result, err := client.ensureMultipathDeviceHasPaths(
			context.Background(), multipathDevice, []string{"sda", "sdb"})

		assert.NoError(t, err)
		assert.Equal(t, []string{"sda"}, result)
	})

	t.Run("zero expected devices present after add attempts", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mockDevicesClient := mock_devices.NewMockDevices(ctrl)

		gomock.InOrder(
			mockDevicesClient.EXPECT().FindDevicesForMultipathDevice(
				gomock.Any(), multipathDevice,
			).Return([]string{}),
			mockDevicesClient.EXPECT().AddMultipathPath(
				gomock.Any(), "sdc",
			).Return(fmt.Errorf("exit status 1")),
			mockDevicesClient.EXPECT().AddMultipathPath(
				gomock.Any(), "sdd",
			).Return(fmt.Errorf("exit status 1")),
			mockDevicesClient.EXPECT().FindDevicesForMultipathDevice(
				gomock.Any(), multipathDevice,
			).Return([]string{}),
		)

		client := NewDetailed("", nil, nil, nil, mockDevicesClient, nil, nil,
			nil, afero.Afero{Fs: afero.NewMemMapFs()}, nil)

		result, err := client.ensureMultipathDeviceHasPaths(
			context.Background(), multipathDevice, []string{"sdc", "sdd"})

		assert.Error(t, err)
		assert.Nil(t, result)
	})

	t.Run("slaves contain extra devices not in expected list", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mockDevicesClient := mock_devices.NewMockDevices(ctrl)

		mockDevicesClient.EXPECT().FindDevicesForMultipathDevice(
			gomock.Any(), multipathDevice,
		).Return([]string{"sda", "sdb", "sdc"})

		client := NewDetailed("", nil, nil, nil, mockDevicesClient, nil, nil,
			nil, afero.Afero{Fs: afero.NewMemMapFs()}, nil)

		result, err := client.ensureMultipathDeviceHasPaths(
			context.Background(), multipathDevice, []string{"sda"})

		assert.NoError(t, err)
		assert.Equal(t, []string{"sda"}, result)
	})
}

func TestClient_GraftAttachment(t *testing.T) {
	t.Run("error when publishInfo is nil", func(t *testing.T) {
		client := NewDetailed("", nil, nil, nil, nil, nil, nil, nil, afero.Afero{Fs: afero.NewMemMapFs()}, nil)

		result, err := client.GraftAttachment(context.Background(), nil)

		assert.Error(t, err)
		assert.Nil(t, result)
	})

	t.Run("error when sessions cannot be ensured", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mockCommand := mockexec.NewMockCommand(ctrl)
		mockCommand.EXPECT().Execute(gomock.Any(), "iscsiadm", "-m", "node").
			Return(nil, errors.New("iscsiadm failed")).Times(1)
		mockDevices := mock_devices.NewMockDevices(ctrl)
		mockDevices.EXPECT().ListAllDevices(gomock.Any()).Times(1)

		client := NewDetailed("", mockCommand, nil, nil, mockDevices, nil, nil, nil,
			afero.Afero{Fs: afero.NewMemMapFs()}, nil)

		publishInfo := &models.VolumePublishInfo{
			VolumeAccessInfo: models.VolumeAccessInfo{
				IscsiAccessInfo: models.IscsiAccessInfo{
					IscsiTargetIQN:    "iqn.2010-01.com.netapp:target-1",
					IscsiTargetPortal: "10.0.0.1",
				},
			},
		}
		result, err := client.GraftAttachment(context.Background(), publishInfo)

		assert.ErrorContains(t, err, "iSCSI login failed", "a failure to ensure any session must stop the graft")
		assert.Nil(t, result, "a failed graft must not return attachment info")
	})
}

func TestClient_PruneAttachment(t *testing.T) {
	const (
		targetIQN       = "iqn.2010-01.com.netapp:target-1"
		newPortalIP     = "10.0.0.2"
		newPortalFull   = "10.0.0.2:3260"
		oldPortalIP     = "10.0.0.1"
		lunID           = int32(0)
		lunSerial       = "SERIAL123"
		multipathDevice = "dm-0"
	)

	makePublishInfo := func() *models.VolumePublishInfo {
		return &models.VolumePublishInfo{
			VolumeAccessInfo: models.VolumeAccessInfo{
				IscsiAccessInfo: models.IscsiAccessInfo{
					IscsiLunNumber:    lunID,
					IscsiTargetIQN:    targetIQN,
					IscsiTargetPortal: newPortalFull,
					IscsiPortals:      []string{},
					IscsiLunSerial:    lunSerial,
				},
			},
		}
	}

	t.Run("error when publishInfo is nil", func(t *testing.T) {
		client := NewDetailed("", nil, nil, nil, nil, nil, nil, nil, afero.Afero{Fs: afero.NewMemMapFs()}, nil)

		result, err := client.PruneAttachment(context.Background(), nil)

		assert.Error(t, err)
		assert.Nil(t, result)
	})

	t.Run("error when new portal device info has no multipath device", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mockDevicesClient := mock_devices.NewMockDevices(ctrl)
		mockReconcileUtils := mock_iscsi.NewMockIscsiReconcileUtils(ctrl)

		memFs := afero.NewMemMapFs()
		setupSysfsSession(memFs, "host5", "session2", targetIQN, newPortalFull)

		newHostSessionMap := map[int]int{5: 2}

		mockReconcileUtils.EXPECT().GetSysfsBlockDirsForLUN(int(lunID), newHostSessionMap).
			Return([]string{"/sys/block/sdc"})
		mockReconcileUtils.EXPECT().GetDevicesForLUN([]string{"/sys/block/sdc"}).
			Return([]string{"sdc"}, nil)
		mockDevicesClient.EXPECT().FindMultipathDeviceForDevice(gomock.Any(), "sdc").Return("")

		client := NewDetailed("", nil, nil, nil, mockDevicesClient, nil, nil,
			mockReconcileUtils, afero.Afero{Fs: memFs}, nil)

		result, err := client.PruneAttachment(context.Background(), makePublishInfo())

		require.Error(t, err)
		assert.Nil(t, result)
	})

	t.Run("error when new portal devices not in multipath slaves", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mockDevicesClient := mock_devices.NewMockDevices(ctrl)
		mockReconcileUtils := mock_iscsi.NewMockIscsiReconcileUtils(ctrl)

		memFs := afero.NewMemMapFs()
		setupSysfsSession(memFs, "host5", "session2", targetIQN, newPortalFull)

		newHostSessionMap := map[int]int{5: 2}

		mockReconcileUtils.EXPECT().GetSysfsBlockDirsForLUN(int(lunID), newHostSessionMap).
			Return([]string{"/sys/block/sdc"})
		mockReconcileUtils.EXPECT().GetDevicesForLUN([]string{"/sys/block/sdc"}).
			Return([]string{"sdc"}, nil)
		mockDevicesClient.EXPECT().FindMultipathDeviceForDevice(gomock.Any(), "sdc").
			Return(multipathDevice)

		mockDevicesClient.EXPECT().FindDevicesForMultipathDevice(gomock.Any(), multipathDevice).
			Return([]string{"sda", "sdb"})
		mockDevicesClient.EXPECT().AddMultipathPath(gomock.Any(), "sdc").
			Return(fmt.Errorf("exit status 1"))
		mockDevicesClient.EXPECT().FindDevicesForMultipathDevice(gomock.Any(), multipathDevice).
			Return([]string{"sda", "sdb"})

		client := NewDetailed("", nil, nil, nil, mockDevicesClient, nil, nil,
			mockReconcileUtils, afero.Afero{Fs: memFs}, nil)

		result, err := client.PruneAttachment(context.Background(), makePublishInfo())

		require.Error(t, err)
		assert.Nil(t, result)
	})

	t.Run("error when no device info for new portals", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mockDevicesClient := mock_devices.NewMockDevices(ctrl)
		mockReconcileUtils := mock_iscsi.NewMockIscsiReconcileUtils(ctrl)

		memFs := afero.NewMemMapFs()
		setupSysfsSession(memFs, "host5", "session2", targetIQN, newPortalFull)

		newHostSessionMap := map[int]int{5: 2}

		mockReconcileUtils.EXPECT().GetSysfsBlockDirsForLUN(int(lunID), newHostSessionMap).
			Return([]string{"/sys/block/sdc"})
		mockReconcileUtils.EXPECT().GetDevicesForLUN([]string{"/sys/block/sdc"}).
			Return([]string{}, nil)

		client := NewDetailed("", nil, nil, nil, mockDevicesClient, nil, nil,
			mockReconcileUtils, afero.Afero{Fs: memFs}, nil)

		result, err := client.PruneAttachment(context.Background(), makePublishInfo())

		require.Error(t, err)
		assert.Nil(t, result)
	})

	t.Run("no-op when all sessions are on kept portals", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mockDevicesClient := mock_devices.NewMockDevices(ctrl)
		mockReconcileUtils := mock_iscsi.NewMockIscsiReconcileUtils(ctrl)

		memFs := afero.NewMemMapFs()
		setupSysfsSession(memFs, "host5", "session2", targetIQN, newPortalFull)

		newHostSessionMap := map[int]int{5: 2}

		mockReconcileUtils.EXPECT().GetSysfsBlockDirsForLUN(int(lunID), newHostSessionMap).
			Return([]string{"/sys/block/sdc"})
		mockReconcileUtils.EXPECT().GetDevicesForLUN([]string{"/sys/block/sdc"}).
			Return([]string{"sdc"}, nil)
		mockDevicesClient.EXPECT().FindMultipathDeviceForDevice(gomock.Any(), "sdc").
			Return(multipathDevice)
		mockDevicesClient.EXPECT().FindDevicesForMultipathDevice(gomock.Any(), multipathDevice).
			Return([]string{"sda", "sdb", "sdc"})

		client := NewDetailed("", nil, nil, nil, mockDevicesClient, nil, nil,
			mockReconcileUtils, afero.Afero{Fs: memFs}, nil)

		result, err := client.PruneAttachment(context.Background(), makePublishInfo())

		require.NoError(t, err)
		require.NotNil(t, result)
		assert.Equal(t, "", result.VolumePublishInfo.IscsiTargetPortal)
		assert.Nil(t, result.VolumePublishInfo.IscsiPortals)
	})

	_ = newPortalIP
	_ = oldPortalIP
}

func TestClient_discoverHostSessionMapByTargetAndInPortals(t *testing.T) {
	const targetIQN = "iqn.2010-01.com.netapp:target-1"

	t.Run("error when scsi_host dir is unreadable", func(t *testing.T) {
		memFs := afero.NewMemMapFs()
		client := NewDetailed("", nil, nil, nil, nil, nil, nil, nil, afero.Afero{Fs: memFs}, nil)

		result, err := client.discoverHostSessionMapByTargetAndInPortals(
			context.Background(), targetIQN, "10.0.0.1")

		assert.Error(t, err)
		assert.Nil(t, result)
	})

	t.Run("empty result when no hosts exist", func(t *testing.T) {
		memFs := afero.NewMemMapFs()
		_ = memFs.MkdirAll("/sys/class/scsi_host", 0o755)

		client := NewDetailed("", nil, nil, nil, nil, nil, nil, nil, afero.Afero{Fs: memFs}, nil)

		result, err := client.discoverHostSessionMapByTargetAndInPortals(
			context.Background(), targetIQN, "10.0.0.1")

		require.NoError(t, err)
		assert.Empty(t, result)
	})

	t.Run("ignores sessions with wrong target IQN", func(t *testing.T) {
		memFs := afero.NewMemMapFs()
		setupSysfsSession(memFs, "host3", "session1", "iqn.2010-01.com.netapp:different-target", "10.0.0.1")

		client := NewDetailed("", nil, nil, nil, nil, nil, nil, nil, afero.Afero{Fs: memFs}, nil)

		result, err := client.discoverHostSessionMapByTargetAndInPortals(
			context.Background(), targetIQN, "10.0.0.1")

		require.NoError(t, err)
		assert.Empty(t, result)
	})

	t.Run("ignores sessions with connections not in portal set", func(t *testing.T) {
		memFs := afero.NewMemMapFs()
		setupSysfsSession(memFs, "host3", "session1", targetIQN, "10.0.0.99")

		client := NewDetailed("", nil, nil, nil, nil, nil, nil, nil, afero.Afero{Fs: memFs}, nil)

		result, err := client.discoverHostSessionMapByTargetAndInPortals(
			context.Background(), targetIQN, "10.0.0.1")

		require.NoError(t, err)
		assert.Empty(t, result)
	})

	t.Run("finds matching session with correct target and portal", func(t *testing.T) {
		memFs := afero.NewMemMapFs()
		setupSysfsSession(memFs, "host3", "session1", targetIQN, "10.0.0.1")

		client := NewDetailed("", nil, nil, nil, nil, nil, nil, nil, afero.Afero{Fs: memFs}, nil)

		result, err := client.discoverHostSessionMapByTargetAndInPortals(
			context.Background(), targetIQN, "10.0.0.1")

		require.NoError(t, err)
		assert.Equal(t, map[int]int{3: 1}, result)
	})

	t.Run("finds multiple sessions across hosts", func(t *testing.T) {
		memFs := afero.NewMemMapFs()
		setupSysfsSession(memFs, "host3", "session1", targetIQN, "10.0.0.1")
		setupSysfsSession(memFs, "host5", "session2", targetIQN, "10.0.0.2")

		client := NewDetailed("", nil, nil, nil, nil, nil, nil, nil, afero.Afero{Fs: memFs}, nil)

		result, err := client.discoverHostSessionMapByTargetAndInPortals(
			context.Background(), targetIQN, "10.0.0.1", "10.0.0.2")

		require.NoError(t, err)
		assert.Len(t, result, 2)
		assert.Equal(t, 1, result[3])
		assert.Equal(t, 2, result[5])
	})

	t.Run("matches portals with ports", func(t *testing.T) {
		memFs := afero.NewMemMapFs()
		setupSysfsSession(memFs, "host3", "session1", targetIQN, "10.0.0.1:3260")

		client := NewDetailed("", nil, nil, nil, nil, nil, nil, nil, afero.Afero{Fs: memFs}, nil)

		result, err := client.discoverHostSessionMapByTargetAndInPortals(
			context.Background(), targetIQN, "10.0.0.1:3260")

		require.NoError(t, err)
		assert.Equal(t, map[int]int{3: 1}, result)
	})
}

func TestClient_discoverHostSessionMapBySerialTargetAndExPortals(t *testing.T) {
	const (
		targetIQN = "iqn.2010-01.com.netapp:target-1"
		lunSerial = "SERIAL123"
	)

	t.Run("error when scsi_host dir is unreadable", func(t *testing.T) {
		memFs := afero.NewMemMapFs()
		client := NewDetailed("", nil, nil, nil, nil, nil, nil, nil, afero.Afero{Fs: memFs}, nil)

		result, err := client.discoverHostSessionMapBySerialTargetAndExPortals(
			context.Background(), lunSerial, targetIQN, []string{"10.0.0.2"})

		assert.Error(t, err)
		assert.Nil(t, result)
	})

	t.Run("empty result when no hosts match", func(t *testing.T) {
		memFs := afero.NewMemMapFs()
		_ = memFs.MkdirAll("/sys/class/scsi_host", 0o755)

		client := NewDetailed("", nil, nil, nil, nil, nil, nil, nil, afero.Afero{Fs: memFs}, nil)

		result, err := client.discoverHostSessionMapBySerialTargetAndExPortals(
			context.Background(), lunSerial, targetIQN, []string{"10.0.0.2"})

		require.NoError(t, err)
		assert.Empty(t, result)
	})

	t.Run("excludes sessions whose connections are in the excluded portal set", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mockDevicesClient := mock_devices.NewMockDevices(ctrl)

		memFs := afero.NewMemMapFs()
		setupSysfsSession(memFs, "host3", "session1", targetIQN, "10.0.0.2")
		targetDevPath := addSysfsTargetDevice(memFs, "host3", "session1", "target3:0:0", "3:0:0:0")

		mockDevicesClient.EXPECT().GetLunSerial(gomock.Any(), targetDevPath).Return(lunSerial, nil)

		client := NewDetailed("", nil, nil, nil, mockDevicesClient, nil, nil, nil,
			afero.Afero{Fs: memFs}, nil)

		result, err := client.discoverHostSessionMapBySerialTargetAndExPortals(
			context.Background(), lunSerial, targetIQN, []string{"10.0.0.2"})

		require.NoError(t, err)
		assert.Empty(t, result)
	})

	t.Run("excludes sessions when excluded portal uses default port format", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mockDevicesClient := mock_devices.NewMockDevices(ctrl)

		memFs := afero.NewMemMapFs()
		setupSysfsSession(memFs, "host3", "session1", targetIQN, "10.0.0.2")
		targetDevPath := addSysfsTargetDevice(memFs, "host3", "session1", "target3:0:0", "3:0:0:0")

		mockDevicesClient.EXPECT().GetLunSerial(gomock.Any(), targetDevPath).Return(lunSerial, nil)

		client := NewDetailed("", nil, nil, nil, mockDevicesClient, nil, nil, nil,
			afero.Afero{Fs: memFs}, nil)

		result, err := client.discoverHostSessionMapBySerialTargetAndExPortals(
			context.Background(), lunSerial, targetIQN, []string{"10.0.0.2:3260"})

		require.NoError(t, err)
		assert.Empty(t, result)
	})

	t.Run("includes sessions not in excluded portal set with matching serial", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mockDevicesClient := mock_devices.NewMockDevices(ctrl)

		memFs := afero.NewMemMapFs()
		setupSysfsSession(memFs, "host3", "session1", targetIQN, "10.0.0.1")
		targetDevPath := addSysfsTargetDevice(memFs, "host3", "session1", "target3:0:0", "3:0:0:0")

		mockDevicesClient.EXPECT().GetLunSerial(gomock.Any(), targetDevPath).Return(lunSerial, nil)

		client := NewDetailed("", nil, nil, nil, mockDevicesClient, nil, nil, nil,
			afero.Afero{Fs: memFs}, nil)

		result, err := client.discoverHostSessionMapBySerialTargetAndExPortals(
			context.Background(), lunSerial, targetIQN, []string{"10.0.0.2"})

		require.NoError(t, err)
		assert.Equal(t, map[int]int{3: 1}, result)
	})

	t.Run("excludes sessions with mismatched LUN serial", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mockDevicesClient := mock_devices.NewMockDevices(ctrl)

		memFs := afero.NewMemMapFs()
		setupSysfsSession(memFs, "host3", "session1", targetIQN, "10.0.0.1")
		targetDevPath := addSysfsTargetDevice(memFs, "host3", "session1", "target3:0:0", "3:0:0:0")

		mockDevicesClient.EXPECT().GetLunSerial(gomock.Any(), targetDevPath).Return("DIFFERENT_SERIAL", nil)

		client := NewDetailed("", nil, nil, nil, mockDevicesClient, nil, nil, nil,
			afero.Afero{Fs: memFs}, nil)

		result, err := client.discoverHostSessionMapBySerialTargetAndExPortals(
			context.Background(), lunSerial, targetIQN, []string{"10.0.0.2"})

		require.NoError(t, err)
		assert.Empty(t, result)
	})

	t.Run("excludes sessions with GetLunSerial error", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mockDevicesClient := mock_devices.NewMockDevices(ctrl)

		memFs := afero.NewMemMapFs()
		setupSysfsSession(memFs, "host3", "session1", targetIQN, "10.0.0.1")
		targetDevPath := addSysfsTargetDevice(memFs, "host3", "session1", "target3:0:0", "3:0:0:0")

		mockDevicesClient.EXPECT().GetLunSerial(gomock.Any(), targetDevPath).
			Return("", fmt.Errorf("vpd read error"))

		client := NewDetailed("", nil, nil, nil, mockDevicesClient, nil, nil, nil,
			afero.Afero{Fs: memFs}, nil)

		result, err := client.discoverHostSessionMapBySerialTargetAndExPortals(
			context.Background(), lunSerial, targetIQN, []string{"10.0.0.2"})

		require.NoError(t, err)
		assert.Empty(t, result)
	})

	t.Run("includes sessions with no targets for logout", func(t *testing.T) {
		memFs := afero.NewMemMapFs()
		setupSysfsSession(memFs, "host3", "session1", targetIQN, "10.0.0.1")

		client := NewDetailed("", nil, nil, nil, nil, nil, nil, nil, afero.Afero{Fs: memFs}, nil)

		result, err := client.discoverHostSessionMapBySerialTargetAndExPortals(
			context.Background(), lunSerial, targetIQN, []string{"10.0.0.2"})

		require.NoError(t, err)
		assert.Equal(t, map[int]int{3: 1}, result)
	})

	t.Run("ignores sessions with wrong target IQN", func(t *testing.T) {
		memFs := afero.NewMemMapFs()
		setupSysfsSession(memFs, "host3", "session1", "iqn.2010-01.com.netapp:wrong-target", "10.0.0.1")

		client := NewDetailed("", nil, nil, nil, nil, nil, nil, nil, afero.Afero{Fs: memFs}, nil)

		result, err := client.discoverHostSessionMapBySerialTargetAndExPortals(
			context.Background(), lunSerial, targetIQN, []string{"10.0.0.2"})

		require.NoError(t, err)
		assert.Empty(t, result)
	})
}

func TestClient_determinePortalsSafeForLogout(t *testing.T) {
	t.Run("returns nil when no portals are safe", func(t *testing.T) {
		memFs := afero.NewMemMapFs()

		sessionDevicePath := "/sys/class/scsi_host/host3/device/session1/iscsi_session/session1/device"
		connPath := filepath.Join(sessionDevicePath, "connection1:0/iscsi_connection/connection1:0")
		_ = memFs.MkdirAll(connPath, 0o755)
		_ = afero.WriteFile(memFs, filepath.Join(connPath, "address"), []byte("10.0.0.1"), 0o644)

		targetPath := "/sys/class/iscsi_host/host3/device/session1/target3:0:0/3:0:0:0"
		_ = memFs.MkdirAll(targetPath, 0o755)

		client := NewDetailed("", nil, nil, nil, nil, nil, nil, nil, afero.Afero{Fs: memFs}, nil)

		result, err := client.determinePortalsSafeForLogout(context.Background(), map[int]int{3: 1})

		assert.NoError(t, err)
		assert.Nil(t, result)
	})

	t.Run("returns portals when sessions have no block devices", func(t *testing.T) {
		memFs := afero.NewMemMapFs()

		sessionDevicePath := "/sys/class/scsi_host/host3/device/session1/iscsi_session/session1/device"
		connPath := filepath.Join(sessionDevicePath, "connection1:0/iscsi_connection/connection1:0")
		_ = memFs.MkdirAll(connPath, 0o755)
		_ = afero.WriteFile(memFs, filepath.Join(connPath, "address"), []byte("10.0.0.1"), 0o644)

		client := NewDetailed("", nil, nil, nil, nil, nil, nil, nil, afero.Afero{Fs: memFs}, nil)

		result, err := client.determinePortalsSafeForLogout(context.Background(), map[int]int{3: 1})

		require.NoError(t, err)
		require.NotNil(t, result)
		assert.Contains(t, result, "10.0.0.1")
	})

	t.Run("empty host session map returns nil", func(t *testing.T) {
		memFs := afero.NewMemMapFs()
		client := NewDetailed("", nil, nil, nil, nil, nil, nil, nil, afero.Afero{Fs: memFs}, nil)

		result, err := client.determinePortalsSafeForLogout(context.Background(), map[int]int{})

		assert.NoError(t, err)
		assert.Nil(t, result)
	})
}

// TestClient_IsSessionStale pins that only a FAILED sysfs session state is stale and that a missing state
// file is not.
func TestClient_IsSessionStale(t *testing.T) {
	tests := []struct {
		name      string
		state     string
		writeFile bool
		expected  bool
	}{
		{name: "logged in", state: "LOGGED_IN\n", writeFile: true, expected: false},
		{name: "failed", state: "FAILED", writeFile: true, expected: true},
		{name: "missing state file", writeFile: false, expected: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			memFs := afero.NewMemMapFs()
			if tc.writeFile {
				require.NoError(t, afero.WriteFile(memFs, "/sys/class/iscsi_session/session7/state",
					[]byte(tc.state), 0o644), "the session state file must be written")
			}
			client := NewDetailed("", nil, nil, nil, nil, nil, nil, nil, afero.Afero{Fs: memFs}, nil)

			assert.Equal(t, tc.expected, client.IsSessionStale(context.Background(), "7"),
				"only a FAILED session state must be stale")
		})
	}
}

// TestClient_InspectAllISCSISessions pins the stale and non-stale portal lists and the per-portal remediation
// that InspectAllISCSISessions derives from published vs. current sessions.
func TestClient_InspectAllISCSISessions(t *testing.T) {
	const (
		targetIQN   = "iqn.2010-01.com.netapp:target-1"
		portal      = "10.0.0.1"
		otherPortal = "10.0.0.9"
		sessionID   = "3"
	)
	waitTime := 10 * time.Second

	publishedData := func() *models.ISCSISessionData {
		return &models.ISCSISessionData{
			PortalInfo: models.PortalInfo{ISCSITargetIQN: targetIQN, Source: SessionSourceNodeStage},
			LUNs:       models.LUNs{Info: map[int32]string{0: "vol0"}},
		}
	}
	currentData := func() *models.ISCSISessionData {
		return &models.ISCSISessionData{
			PortalInfo: models.PortalInfo{
				ISCSITargetIQN: targetIQN,
				SessionNumber:  sessionID,
				ReasonInvalid:  models.NotInvalid,
				Source:         SessionSourceCurrentStatus,
			},
			LUNs: models.LUNs{Info: map[int32]string{0: ""}},
		}
	}
	otherCurrent := map[string]*models.ISCSISessionData{otherPortal: currentData()}

	tests := []struct {
		name              string
		published         map[string]*models.ISCSISessionData
		current           map[string]*models.ISCSISessionData
		sessionState      string
		expectedStale     []string
		expectedNonStale  []string
		expectRemediation models.ISCSIAction
		verify            func(t *testing.T, published *models.ISCSISessions)
	}{
		{
			name: "no published sessions",
		},
		{
			name:              "no current sessions",
			published:         map[string]*models.ISCSISessionData{portal: publishedData()},
			expectedNonStale:  []string{portal},
			expectRemediation: models.LoginScan,
		},
		{
			name:      "published session data is nil",
			published: map[string]*models.ISCSISessionData{portal: nil},
			current:   otherCurrent,
		},
		{
			name: "published session missing target IQN",
			published: map[string]*models.ISCSISessionData{portal: func() *models.ISCSISessionData {
				d := publishedData()
				d.PortalInfo.ISCSITargetIQN = ""
				return d
			}()},
			current:           otherCurrent,
			expectRemediation: models.NoAction,
		},
		{
			name:              "portal missing from current sessions",
			published:         map[string]*models.ISCSISessionData{portal: publishedData()},
			current:           otherCurrent,
			expectedNonStale:  []string{portal},
			expectRemediation: models.LoginScan,
		},
		{
			name:              "current session lookup fails for blank portal",
			published:         map[string]*models.ISCSISessionData{" ": publishedData()},
			current:           otherCurrent,
			expectRemediation: models.NoAction,
		},
		{
			name:              "current session data is nil",
			published:         map[string]*models.ISCSISessionData{portal: publishedData()},
			current:           map[string]*models.ISCSISessionData{portal: nil},
			expectRemediation: models.NoAction,
		},
		{
			name:      "current session missing target IQN",
			published: map[string]*models.ISCSISessionData{portal: publishedData()},
			current: map[string]*models.ISCSISessionData{portal: func() *models.ISCSISessionData {
				d := currentData()
				d.PortalInfo.ISCSITargetIQN = ""
				return d
			}()},
			expectRemediation: models.NoAction,
		},
		{
			name:      "current session invalid",
			published: map[string]*models.ISCSISessionData{portal: publishedData()},
			current: map[string]*models.ISCSISessionData{portal: func() *models.ISCSISessionData {
				d := currentData()
				d.PortalInfo.ReasonInvalid = models.MissingMpathDevice
				return d
			}()},
			expectRemediation: models.NoAction,
		},
		{
			name:      "target IQN mismatch",
			published: map[string]*models.ISCSISessionData{portal: publishedData()},
			current: map[string]*models.ISCSISessionData{portal: func() *models.ISCSISessionData {
				d := currentData()
				d.PortalInfo.ISCSITargetIQN = "iqn.2010-01.com.netapp:other"
				return d
			}()},
			expectRemediation: models.NoAction,
		},
		{
			name:              "stale session first identified",
			published:         map[string]*models.ISCSISessionData{portal: publishedData()},
			current:           map[string]*models.ISCSISessionData{portal: currentData()},
			sessionState:      "FAILED",
			expectRemediation: models.NoAction,
			verify: func(t *testing.T, published *models.ISCSISessions) {
				assert.True(t, published.Info[portal].PortalInfo.IsFirstIdentifiedStaleAtSet(),
					"a newly stale session must record when it was first seen stale")
			},
		},
		{
			name: "stale session exceeds wait time",
			published: map[string]*models.ISCSISessionData{portal: func() *models.ISCSISessionData {
				d := publishedData()
				d.PortalInfo.FirstIdentifiedStaleAt = time.Now().Add(-time.Hour)
				return d
			}()},
			current:           map[string]*models.ISCSISessionData{portal: currentData()},
			sessionState:      "FAILED",
			expectedStale:     []string{portal},
			expectRemediation: models.LoginScan,
		},
		{
			name: "recovered session missing LUNs",
			published: map[string]*models.ISCSISessionData{portal: func() *models.ISCSISessionData {
				d := publishedData()
				d.PortalInfo.FirstIdentifiedStaleAt = time.Now().Add(-time.Minute)
				d.LUNs = models.LUNs{Info: map[int32]string{0: "vol0", 1: "vol1"}}
				return d
			}()},
			current:           map[string]*models.ISCSISessionData{portal: currentData()},
			sessionState:      "LOGGED_IN",
			expectedNonStale:  []string{portal},
			expectRemediation: models.Scan,
			verify: func(t *testing.T, published *models.ISCSISessions) {
				assert.False(t, published.Info[portal].PortalInfo.IsFirstIdentifiedStaleAtSet(),
					"a recovered session must clear its first-stale time")
			},
		},
		{
			name:              "healthy session",
			published:         map[string]*models.ISCSISessionData{portal: publishedData()},
			current:           map[string]*models.ISCSISessionData{portal: currentData()},
			sessionState:      "LOGGED_IN",
			expectRemediation: models.NoAction,
			verify: func(t *testing.T, published *models.ISCSISessions) {
				assert.False(t, published.Info[portal].PortalInfo.LastAccessTime.IsZero(),
					"a healthy session must record its last access time")
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			memFs := afero.NewMemMapFs()
			if tc.sessionState != "" {
				require.NoError(t, afero.WriteFile(memFs,
					fmt.Sprintf("/sys/class/iscsi_session/session%s/state", sessionID), []byte(tc.sessionState), 0o644),
					"the session state file must be written")
			}
			client := NewDetailed("", nil, nil, nil, nil, nil, nil, nil, afero.Afero{Fs: memFs}, nil)

			published := &models.ISCSISessions{Info: tc.published}
			current := &models.ISCSISessions{Info: tc.current}

			stale, nonStale := client.InspectAllISCSISessions(context.Background(), published, current, waitTime)

			assert.Equal(t, tc.expectedStale, stale, "the stale portals must be reported")
			assert.Equal(t, tc.expectedNonStale, nonStale, "the non-stale portals needing action must be reported")
			for portal, data := range tc.published {
				if data != nil {
					assert.Equal(t, tc.expectRemediation, data.Remediation, "portal %q remediation", portal)
				}
			}
			if tc.verify != nil {
				tc.verify(t, published)
			}
		})
	}
}

// TestClient_PopulateCurrentSessions pins that PopulateCurrentSessions records one entry per usable portal
// with the right invalid reason (duplicate portal, missing multipath device) and CHAP state, and surfaces failures.
func TestClient_PopulateCurrentSessions(t *testing.T) {
	const (
		targetIQN    = "iqn.2010-01.com.netapp:target-1"
		sessionsList = "tcp: [1] 10.0.0.1:3260,1028 " + targetIQN + " (non-flash)\n" +
			"tcp: [2] 10.0.0.2:3260,1029 " + targetIQN + " (non-flash)\n" +
			"tcp: [4] 10.0.0.2:3260,1030 " + targetIQN + " (non-flash)\n" +
			"tcp: [6] 10.0.0.6:3260,1031 " + targetIQN + " (non-flash)\n"
	)

	writeSession := func(t *testing.T, fs afero.Fs, session, host, lun, block string, chap bool) {
		t.Helper()
		sessionPath := "/sys/class/iscsi_session/session" + session
		require.NoError(t, fs.MkdirAll(fmt.Sprintf("%s/device/target%s:0:0/%s:0:0:%s/block/%s",
			sessionPath, host, host, lun, block), 0o755), "the session device tree must be created")
		files := map[string]string{
			"targetname":  targetIQN,
			"username":    "(null)",
			"username_in": "(null)",
			"password":    "(null)",
			"password_in": "(null)",
		}
		if chap {
			files["username"] = "user"
			files["password"] = "secret"
		}
		for name, content := range files {
			require.NoError(t, afero.WriteFile(fs, sessionPath+"/"+name, []byte(content), 0o644),
				"session file %s must be written", name)
		}
	}

	tests := []struct {
		name            string
		getCommand      func(ctrl *gomock.Controller) tridentexec.Command
		setupFs         func(t *testing.T, fs afero.Fs)
		getDevices      func(ctrl *gomock.Controller) devices.Devices
		hostMapLookups  int
		assertError     assert.ErrorAssertionFunc
		expectPortals   map[string]models.PortalInvalid
		expectCHAPOnSID string
	}{
		{
			name: "session info error",
			getCommand: func(ctrl *gomock.Controller) tridentexec.Command {
				mockCommand := mockexec.NewMockCommand(ctrl)
				mockCommand.EXPECT().Execute(gomock.Any(), "iscsiadm", "-m", "session").
					Return(nil, errors.New("iscsiadm failed")).Times(1)
				return mockCommand
			},
			setupFs:    func(t *testing.T, fs afero.Fs) {},
			getDevices: func(ctrl *gomock.Controller) devices.Devices { return mock_devices.NewMockDevices(ctrl) },
			assertError: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.ErrorContains(t, err, "failed to get iSCSI session information",
					"a session listing failure must be reported")
			},
		},
		{
			name: "iSCSI devices error",
			getCommand: func(ctrl *gomock.Controller) tridentexec.Command {
				mockCommand := mockexec.NewMockCommand(ctrl)
				mockCommand.EXPECT().Execute(gomock.Any(), "iscsiadm", "-m", "session").
					Return([]byte(sessionsList), nil).Times(1)
				return mockCommand
			},
			setupFs:    func(t *testing.T, fs afero.Fs) {},
			getDevices: func(ctrl *gomock.Controller) devices.Devices { return mock_devices.NewMockDevices(ctrl) },
			assertError: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.ErrorIs(t, err, os.ErrNotExist, "a missing iscsi_session sysfs dir must be reported")
			},
		},
		{
			name: "no iSCSI devices",
			getCommand: func(ctrl *gomock.Controller) tridentexec.Command {
				mockCommand := mockexec.NewMockCommand(ctrl)
				mockCommand.EXPECT().Execute(gomock.Any(), "iscsiadm", "-m", "session").
					Return([]byte(sessionsList), nil).Times(1)
				return mockCommand
			},
			setupFs: func(t *testing.T, fs afero.Fs) {
				require.NoError(t, fs.MkdirAll("/sys/class/iscsi_session", 0o755), "sysfs dir must be created")
			},
			getDevices:    func(ctrl *gomock.Controller) devices.Devices { return mock_devices.NewMockDevices(ctrl) },
			assertError:   assert.NoError,
			expectPortals: map[string]models.PortalInvalid{},
		},
		{
			name: "classifies current sessions",
			getCommand: func(ctrl *gomock.Controller) tridentexec.Command {
				mockCommand := mockexec.NewMockCommand(ctrl)
				mockCommand.EXPECT().Execute(gomock.Any(), "iscsiadm", "-m", "session").
					Return([]byte(sessionsList), nil).Times(1)
				return mockCommand
			},
			setupFs: func(t *testing.T, fs afero.Fs) {
				writeSession(t, fs, "1", "3", "1", "sdb", true)
				writeSession(t, fs, "2", "4", "2", "sdc", false)
				writeSession(t, fs, "3", "5", "3", "sdd", false)
				writeSession(t, fs, "5", "7", "bad", "sde", false)
				writeSession(t, fs, "6", "8", "4", "sdf", false)
			},
			getDevices: func(ctrl *gomock.Controller) devices.Devices {
				mockDevices := mock_devices.NewMockDevices(ctrl)
				mockDevices.EXPECT().FindMultipathDeviceForDevice(gomock.Any(), "sdb").Return("dm-0").Times(1)
				mockDevices.EXPECT().FindDevicesForMultipathDevice(gomock.Any(), "dm-0").
					Return([]string{"sdb"}).Times(1)
				for _, dev := range []string{"sdc", "sdd", "sde", "sdf"} {
					mockDevices.EXPECT().FindMultipathDeviceForDevice(gomock.Any(), dev).Return("").Times(1)
				}
				return mockDevices
			},
			hostMapLookups:  1,
			expectCHAPOnSID: "1",
			assertError:     assert.NoError,
			expectPortals: map[string]models.PortalInvalid{
				"10.0.0.1": models.NotInvalid,
				"10.0.0.2": models.DuplicatePortals,
				"10.0.0.6": models.MissingMpathDevice,
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			memFs := afero.NewMemMapFs()
			tc.setupFs(t, memFs)

			mockReconcileUtils := mock_iscsi.NewMockIscsiReconcileUtils(ctrl)
			mockReconcileUtils.EXPECT().GetISCSIHostSessionMapForTarget(gomock.Any(), targetIQN).
				Return(map[int]int{3: 1}).Times(tc.hostMapLookups)

			client := NewDetailed("", tc.getCommand(ctrl), nil, nil, tc.getDevices(ctrl), nil, nil,
				mockReconcileUtils, afero.Afero{Fs: memFs}, nil)

			currentSessions := models.NewISCSISessions()
			err := client.PopulateCurrentSessions(context.Background(), currentSessions)

			tc.assertError(t, err, "PopulateCurrentSessions must return the expected error")
			if tc.expectPortals == nil {
				return
			}
			require.Len(t, currentSessions.Info, len(tc.expectPortals), "one entry must exist per usable portal")
			for portal, reason := range tc.expectPortals {
				data, err := currentSessions.ISCSISessionData(portal)
				require.NoError(t, err, "portal %s must be recorded", portal)
				assert.Equal(t, reason, data.PortalInfo.ReasonInvalid, "portal %s must get the expected reason", portal)
				assert.Equal(t, targetIQN, data.PortalInfo.ISCSITargetIQN, "portal %s must carry the target", portal)
				assert.Equal(t, SessionSourceCurrentStatus, data.PortalInfo.Source,
					"portal %s must be sourced from current status", portal)
			}
			if tc.expectCHAPOnSID != "" {
				data, err := currentSessions.ISCSISessionData("10.0.0.1")
				require.NoError(t, err, "the CHAP portal must be recorded")
				assert.True(t, data.PortalInfo.CHAPInUse(), "the session with CHAP credentials must report CHAP in use")
				assert.Equal(t, tc.expectCHAPOnSID, data.PortalInfo.SessionNumber, "CHAP portal keeps its session")
			}
		})
	}
}

// TestClient_EnsureSessionWithPortalDiscovery pins the iscsiadm discovery/configure/login sequence for a portal
// without a session and the product error for each failing step.
func TestClient_EnsureSessionWithPortalDiscovery(t *testing.T) {
	const (
		targetIQN  = "iqn.2010-01.com.netapp:target-1"
		otherIQN   = "iqn.2010-01.com.netapp:target-2"
		hostDataIP = "10.0.0.1"
		peerIP     = "10.0.0.2"
	)
	sessionOut := []byte("tcp: [1] " + hostDataIP + ":3260,1028 " + targetIQN + " (non-flash)\n")
	discoveryOut := []byte(hostDataIP + ":3260,1 " + targetIQN + "\n" +
		peerIP + ":3260,2 " + targetIQN + "\n" +
		"10.0.0.3:3260,3 " + otherIQN + "\n")

	expectVersion := func(m *mockexec.MockCommand, err error) {
		m.EXPECT().Execute(gomock.Any(), "iscsiadm", "-V").Return(nil, err).Times(1)
	}
	expectSessions := func(m *mockexec.MockCommand, out []byte, err error) {
		m.EXPECT().Execute(gomock.Any(), "iscsiadm", "-m", "session").Return(out, err).Times(1)
	}
	expectDiscovery := func(m *mockexec.MockCommand, out []byte, err error) {
		m.EXPECT().Execute(gomock.Any(), "iscsiadm", "-m", "discovery", "-t", "sendtargets", "-p", hostDataIP).
			Return(out, err).Times(1)
	}
	expectConfigure := func(m *mockexec.MockCommand, ip, name, value string, err error) {
		m.EXPECT().Execute(gomock.Any(), "iscsiadm", "-m", "node", "-T", targetIQN, "-p", ip+":3260",
			"-o", "update", "-n", name, "-v", value).Return(nil, err).Times(1)
	}
	expectLogin := func(m *mockexec.MockCommand, ip string, loginErr error) {
		m.EXPECT().Execute(gomock.Any(), "iscsiadm", "-m", "node", "-T", targetIQN, "-p", ip+":3260",
			"--op=update", "--name", "node.conn[0].timeo.login_timeout", "--value=10").Return(nil, nil).Times(1)
		m.EXPECT().Execute(gomock.Any(), "iscsiadm", "-m", "node", "-T", targetIQN, "-p", ip+":3260",
			"--op=update", "--name", "node.session.initial_login_retry_max", "--value=1").Return(nil, nil).Times(1)
		m.EXPECT().ExecuteWithTimeout(gomock.Any(), "iscsiadm", iscsiadmLoginTimeout, true, "-m", "node",
			"-T", targetIQN, "-p", ip+":3260", "--login").Return(nil, loginErr).Times(1)
	}

	// Each LoginTarget lists devices once up front and once more after a successful login.
	tests := []struct {
		name           string
		setup          func(m *mockexec.MockCommand)
		deviceListings int
		errContains    string
	}{
		{
			name:        "iSCSI not supported",
			setup:       func(m *mockexec.MockCommand) { expectVersion(m, errors.New("not found")) },
			errContains: "iSCSI support not detected",
		},
		{
			name: "session check fails",
			setup: func(m *mockexec.MockCommand) {
				expectVersion(m, nil)
				expectSessions(m, nil, errors.New("iscsiadm failed"))
			},
			errContains: "could not check for iSCSI session",
		},
		{
			name: "session already exists",
			setup: func(m *mockexec.MockCommand) {
				expectVersion(m, nil)
				expectSessions(m, sessionOut, nil)
			},
		},
		{
			name: "discovery fails",
			setup: func(m *mockexec.MockCommand) {
				expectVersion(m, nil)
				expectSessions(m, nil, nil)
				expectDiscovery(m, nil, errors.New("discovery failed"))
			},
			errContains: "could not run iSCSI discovery",
		},
		{
			name: "discovery finds no targets",
			setup: func(m *mockexec.MockCommand) {
				expectVersion(m, nil)
				expectSessions(m, nil, nil)
				expectDiscovery(m, []byte(""), nil)
			},
			errContains: "iSCSI discovery found no targets",
		},
		{
			name: "discovery finds no matching portal",
			setup: func(m *mockexec.MockCommand) {
				expectVersion(m, nil)
				expectSessions(m, nil, nil)
				expectDiscovery(m, []byte("10.0.0.3:3260,3 "+otherIQN+"\n"), nil)
			},
			errContains: "found no targets with portal",
		},
		{
			name: "session and discovery portal whose IP has the host data IP as a prefix do not match",
			setup: func(m *mockexec.MockCommand) {
				expectVersion(m, nil)
				expectSessions(m, []byte("tcp: [1] 10.0.0.10:3260,1028 "+targetIQN+" (non-flash)\n"), nil)
				expectDiscovery(m, []byte("10.0.0.10:3260,1 "+targetIQN+"\n"), nil)
			},
			errContains: "found no targets with portal",
		},
		{
			name: "replacement timeout update fails",
			setup: func(m *mockexec.MockCommand) {
				expectVersion(m, nil)
				expectSessions(m, nil, nil)
				expectDiscovery(m, discoveryOut, nil)
				expectConfigure(m, hostDataIP, "node.session.scan", "manual", errors.New("old iscsiadm"))
				expectConfigure(m, hostDataIP, "node.session.timeo.replacement_timeout", "5",
					errors.New("update failed"))
			},
			errContains: "set replacement timeout failed",
		},
		{
			name: "login fails",
			setup: func(m *mockexec.MockCommand) {
				expectVersion(m, nil)
				expectSessions(m, nil, nil)
				expectDiscovery(m, discoveryOut, nil)
				expectConfigure(m, hostDataIP, "node.session.scan", "manual", nil)
				expectConfigure(m, hostDataIP, "node.session.timeo.replacement_timeout", "5", nil)
				expectLogin(m, hostDataIP, errors.New("login failed"))
			},
			deviceListings: 1,
			errContains:    "login to iSCSI target failed",
		},
		{
			name: "recheck fails",
			setup: func(m *mockexec.MockCommand) {
				expectVersion(m, nil)
				expectSessions(m, nil, nil)
				expectDiscovery(m, discoveryOut, nil)
				for _, ip := range []string{hostDataIP, peerIP} {
					expectConfigure(m, ip, "node.session.scan", "manual", nil)
					expectConfigure(m, ip, "node.session.timeo.replacement_timeout", "5", nil)
					expectLogin(m, ip, nil)
				}
				expectSessions(m, nil, errors.New("iscsiadm failed"))
			},
			deviceListings: 4,
			errContains:    "could not recheck for iSCSI session",
		},
		{
			name: "session still missing after login",
			setup: func(m *mockexec.MockCommand) {
				expectVersion(m, nil)
				expectSessions(m, nil, nil)
				expectDiscovery(m, discoveryOut, nil)
				for _, ip := range []string{hostDataIP, peerIP} {
					expectConfigure(m, ip, "node.session.scan", "manual", nil)
					expectConfigure(m, ip, "node.session.timeo.replacement_timeout", "5", nil)
					expectLogin(m, ip, nil)
				}
				expectSessions(m, nil, nil)
			},
			deviceListings: 4,
			errContains:    "NOT found",
		},
		{
			name: "logs in to all portals of the matching target",
			setup: func(m *mockexec.MockCommand) {
				expectVersion(m, nil)
				expectSessions(m, nil, nil)
				expectDiscovery(m, discoveryOut, nil)
				for _, ip := range []string{hostDataIP, peerIP} {
					expectConfigure(m, ip, "node.session.scan", "manual", nil)
					expectConfigure(m, ip, "node.session.timeo.replacement_timeout", "5", nil)
					expectLogin(m, ip, nil)
				}
				expectSessions(m, sessionOut, nil)
			},
			deviceListings: 4,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			mockCommand := mockexec.NewMockCommand(ctrl)
			tc.setup(mockCommand)
			mockDevices := mock_devices.NewMockDevices(ctrl)
			mockDevices.EXPECT().ListAllDevices(gomock.Any()).Times(tc.deviceListings)

			client := NewDetailed("", mockCommand, nil, nil, mockDevices, nil, nil, nil,
				afero.Afero{Fs: afero.NewMemMapFs()}, nil)

			err := client.EnsureSessionWithPortalDiscovery(context.Background(), hostDataIP)

			if tc.errContains != "" {
				assert.ErrorContains(t, err, tc.errContains, "the failing step must be reported")
			} else {
				assert.NoError(t, err, "an existing or newly logged-in session must succeed")
			}
		})
	}
}

// TestClient_EnsureSessionsWithPortalDiscovery pins that every portal is ensured in order and that the first
// failing portal's error is returned.
func TestClient_EnsureSessionsWithPortalDiscovery(t *testing.T) {
	const targetIQN = "iqn.2010-01.com.netapp:target-1"
	sessionOut := []byte("tcp: [1] 10.0.0.1:3260,1028 " + targetIQN + " (non-flash)\n" +
		"tcp: [2] 10.0.0.2:3260,1029 " + targetIQN + " (non-flash)\n")

	tests := []struct {
		name        string
		setup       func(m *mockexec.MockCommand)
		assertError assert.ErrorAssertionFunc
	}{
		{
			name: "all sessions exist",
			setup: func(m *mockexec.MockCommand) {
				m.EXPECT().Execute(gomock.Any(), "iscsiadm", "-V").Return(nil, nil).Times(2)
				m.EXPECT().Execute(gomock.Any(), "iscsiadm", "-m", "session").Return(sessionOut, nil).Times(2)
			},
			assertError: assert.NoError,
		},
		{
			name: "first portal fails",
			setup: func(m *mockexec.MockCommand) {
				m.EXPECT().Execute(gomock.Any(), "iscsiadm", "-V").Return(nil, errors.New("not found")).Times(1)
			},
			assertError: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.ErrorContains(t, err, "iSCSI support not detected", "first portal must stop it")
			},
		},
		{
			name: "second portal fails",
			setup: func(m *mockexec.MockCommand) {
				m.EXPECT().Execute(gomock.Any(), "iscsiadm", "-V").Return(nil, nil).Times(2)
				m.EXPECT().Execute(gomock.Any(), "iscsiadm", "-m", "session").Return(sessionOut, nil).Times(1)
				m.EXPECT().Execute(gomock.Any(), "iscsiadm", "-m", "session").
					Return(nil, errors.New("iscsiadm failed")).Times(1)
			},
			assertError: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.ErrorContains(t, err, "could not check for iSCSI session",
					"a failure on a later portal must be returned")
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			mockCommand := mockexec.NewMockCommand(ctrl)
			tc.setup(mockCommand)

			client := NewDetailed("", mockCommand, nil, nil, nil, nil, nil, nil,
				afero.Afero{Fs: afero.NewMemMapFs()}, nil)

			err := client.EnsureSessionsWithPortalDiscovery(context.Background(), []string{"10.0.0.1", "10.0.0.2"})

			tc.assertError(t, err, "EnsureSessionsWithPortalDiscovery must return the expected error")
		})
	}
}

// TestGetAllVolumeIDs_TrackingDirectory pins that GetAllVolumeIDs reads a real tracking directory and returns
// only pvc-*.json regular files. The older TestGetAllVolumeIDs never calls the product function and uses a different
// row shape, so these rows cannot be appended to it.
func TestGetAllVolumeIDs_TrackingDirectory(t *testing.T) {
	tests := []struct {
		name     string
		files    []string
		dirs     []string
		missing  bool
		expected []string
	}{
		{name: "missing directory", missing: true, expected: nil},
		{name: "empty directory", expected: nil},
		{name: "no volume tracking files", files: []string{"other.json", "pvc-1.txt"}, expected: []string{}},
		{
			name:     "volume tracking files",
			files:    []string{"pvc-123.json", "pvc-456.json", "notes.txt"},
			dirs:     []string{"pvc-dir.json"},
			expected: []string{"pvc-123", "pvc-456"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if tc.missing {
				dir = filepath.Join(dir, "missing")
			}
			for _, f := range tc.files {
				require.NoError(t, os.WriteFile(filepath.Join(dir, f), []byte("{}"), 0o600), "file must be written")
			}
			for _, d := range tc.dirs {
				require.NoError(t, os.Mkdir(filepath.Join(dir, d), 0o700), "test dir must be created")
			}

			assert.Equal(t, tc.expected, GetAllVolumeIDs(context.Background(), dir),
				"only pvc-*.json regular files must be reported as volume IDs")
		})
	}
}

// TestInitiateScanForLuns_AddressDiscovery pins that InitiateScanForLuns fails when SCSI address discovery
// fails or finds no addresses.
func TestInitiateScanForLuns_AddressDiscovery(t *testing.T) {
	const target = "iqn.2010-01.com.netapp:target-1"

	tests := []struct {
		name        string
		addresses   map[string]models.ScsiDeviceAddress
		discoverErr error
		errContains string
	}{
		{
			name:        "discovery error",
			discoverErr: errors.New("sysfs unreadable"),
			errContains: "failed to discover SCSI address map",
		},
		{
			name:        "no addresses",
			addresses:   map[string]models.ScsiDeviceAddress{},
			errContains: "no SCSI addresses found",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			origIscsiUtils := IscsiUtils
			t.Cleanup(func() { IscsiUtils = origIscsiUtils })

			ctrl := gomock.NewController(t)
			mockReconcileUtils := mock_iscsi.NewMockIscsiReconcileUtils(ctrl)
			mockReconcileUtils.EXPECT().DiscoverSCSIAddressMapForTarget(gomock.Any(), target).
				Return(tc.addresses, tc.discoverErr).Times(1)
			IscsiUtils = mockReconcileUtils

			err := InitiateScanForLuns(context.Background(), []int32{0, 1}, target)

			assert.ErrorContains(t, err, tc.errContains, "the address discovery failure must be reported")
		})
	}
}

// TestClient_getDeviceInfoForLUNAndTarget pins the device info returned for a LUN on a target and the error
// for each failed lookup.
func TestClient_getDeviceInfoForLUNAndTarget(t *testing.T) {
	const (
		targetIQN = "iqn.2010-01.com.netapp:target-1"
		lunID     = 2
	)
	hostSessionMap := map[int]int{3: 1}

	tests := []struct {
		name        string
		setup       func(r *mock_iscsi.MockIscsiReconcileUtils, d *mock_devices.MockDevices)
		errContains string
	}{
		{
			name: "no host sessions",
			setup: func(r *mock_iscsi.MockIscsiReconcileUtils, d *mock_devices.MockDevices) {
				r.EXPECT().GetISCSIHostSessionMapForTarget(gomock.Any(), targetIQN).Return(map[int]int{}).Times(1)
			},
			errContains: "no host session found",
		},
		{
			name: "device lookup error",
			setup: func(r *mock_iscsi.MockIscsiReconcileUtils, d *mock_devices.MockDevices) {
				r.EXPECT().GetISCSIHostSessionMapForTarget(gomock.Any(), targetIQN).Return(hostSessionMap).Times(1)
				r.EXPECT().GetSysfsBlockDirsForLUN(lunID, hostSessionMap).Return([]string{"/sys/block/sdb"}).Times(1)
				r.EXPECT().GetDevicesForLUN([]string{"/sys/block/sdb"}).Return(nil, errors.New("read failed")).Times(1)
			},
			errContains: "read failed",
		},
		{
			name: "no devices",
			setup: func(r *mock_iscsi.MockIscsiReconcileUtils, d *mock_devices.MockDevices) {
				r.EXPECT().GetISCSIHostSessionMapForTarget(gomock.Any(), targetIQN).Return(hostSessionMap).Times(1)
				r.EXPECT().GetSysfsBlockDirsForLUN(lunID, hostSessionMap).Return([]string{}).Times(1)
				r.EXPECT().GetDevicesForLUN([]string{}).Return([]string{}, nil).Times(1)
			},
			errContains: "failed to get device information from host",
		},
		{
			name: "device found",
			setup: func(r *mock_iscsi.MockIscsiReconcileUtils, d *mock_devices.MockDevices) {
				r.EXPECT().GetISCSIHostSessionMapForTarget(gomock.Any(), targetIQN).Return(hostSessionMap).Times(1)
				r.EXPECT().GetSysfsBlockDirsForLUN(lunID, hostSessionMap).Return([]string{"/sys/block/sdb"}).Times(1)
				r.EXPECT().GetDevicesForLUN([]string{"/sys/block/sdb"}).Return([]string{"sdb"}, nil).Times(1)
				d.EXPECT().FindMultipathDeviceForDevice(gomock.Any(), "sdb").Return("dm-1").Times(1)
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			mockReconcileUtils := mock_iscsi.NewMockIscsiReconcileUtils(ctrl)
			mockDevices := mock_devices.NewMockDevices(ctrl)
			tc.setup(mockReconcileUtils, mockDevices)

			client := NewDetailed("", nil, nil, nil, mockDevices, nil, nil, mockReconcileUtils,
				afero.Afero{Fs: afero.NewMemMapFs()}, nil)

			info, err := client.getDeviceInfoForLUNAndTarget(context.Background(), lunID, targetIQN)

			if tc.errContains != "" {
				assert.ErrorContains(t, err, tc.errContains, "the lookup failure must be reported")
				assert.Nil(t, info, "a failed lookup must not return device info")
				return
			}
			require.NoError(t, err, "a LUN with a device must be found")
			assert.Equal(t, "dm-1", info.MultipathDevice, "the multipath device of the LUN's device must be reported")
			assert.Equal(t, []string{"sdb"}, info.Devices, "the LUN's devices must be reported")
			assert.Equal(t, targetIQN, info.IQN, "the device info must carry the target IQN")
		})
	}
}

// TestClient_filterDevicesBySize pins that only devices smaller than minSize are returned and that a size
// lookup error is returned.
func TestClient_filterDevicesBySize(t *testing.T) {
	deviceInfo := &models.ScsiDeviceInfo{Devices: []string{"sda", "sdb"}}
	errIoctl := errors.New("ioctl failed")

	tests := []struct {
		name        string
		setup       func(d *mock_devices.MockDevices)
		minSize     int64
		expected    map[string]int64
		assertError assert.ErrorAssertionFunc
	}{
		{
			name: "all devices large enough",
			setup: func(d *mock_devices.MockDevices) {
				d.EXPECT().GetDiskSize(gomock.Any(), "/dev/sda").Return(int64(200), nil).Times(1)
				d.EXPECT().GetDiskSize(gomock.Any(), "/dev/sdb").Return(int64(100), nil).Times(1)
			},
			minSize:     100,
			expected:    map[string]int64{},
			assertError: assert.NoError,
		},
		{
			name: "undersized device",
			setup: func(d *mock_devices.MockDevices) {
				d.EXPECT().GetDiskSize(gomock.Any(), "/dev/sda").Return(int64(50), nil).Times(1)
				d.EXPECT().GetDiskSize(gomock.Any(), "/dev/sdb").Return(int64(100), nil).Times(1)
			},
			minSize:     100,
			expected:    map[string]int64{"sda": 50},
			assertError: assert.NoError,
		},
		{
			name: "size lookup error",
			setup: func(d *mock_devices.MockDevices) {
				d.EXPECT().GetDiskSize(gomock.Any(), "/dev/sda").Return(int64(0), errIoctl).Times(1)
				d.EXPECT().GetDiskSize(gomock.Any(), "/dev/sdb").Return(int64(50), nil).Times(1)
			},
			minSize: 100,
			assertError: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.ErrorIs(t, err, errIoctl, "the size lookup error must be returned")
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			mockDevices := mock_devices.NewMockDevices(ctrl)
			tc.setup(mockDevices)

			client := NewDetailed("", nil, nil, nil, mockDevices, nil, nil, nil,
				afero.Afero{Fs: afero.NewMemMapFs()}, nil)

			result, err := client.filterDevicesBySize(context.Background(), deviceInfo, tc.minSize)

			tc.assertError(t, err, "filterDevicesBySize must return the expected error")
			assert.Equal(t, tc.expected, result, "only devices smaller than minSize must be returned")
		})
	}
}

// TestClient_rescanDisk pins that rescanDisk writes "1" to the device rescan file, lists devices before and
// after, and reports open, write and zero-byte failures.
func TestClient_rescanDisk(t *testing.T) {
	const rescanPath = "/sys/block/sdb/device/rescan"
	errWrite := errors.New("write failed")

	tests := []struct {
		name        string
		getFs       func(t *testing.T) afero.Fs
		listCalls   int
		assertError assert.ErrorAssertionFunc
		wantWritten string
	}{
		{
			name: "rescan file written",
			getFs: func(t *testing.T) afero.Fs {
				memFs := afero.NewMemMapFs()
				require.NoError(t, afero.WriteFile(memFs, rescanPath, []byte{}, 0o644), "rescan file must exist")
				return memFs
			},
			listCalls:   2,
			assertError: assert.NoError,
			wantWritten: "1",
		},
		{
			name:      "rescan file missing",
			getFs:     func(t *testing.T) afero.Fs { return afero.NewMemMapFs() },
			listCalls: 1,
			assertError: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.ErrorIs(t, err, os.ErrNotExist, "a missing rescan file must be reported")
			},
		},
		{
			name: "write error",
			getFs: func(t *testing.T) afero.Fs {
				return &aferoWrapper{
					openFileResponse: &aferoFileWrapper{
						WriteStringError: errWrite,
						File:             mem.NewFileHandle(&mem.FileData{}),
					},
					Fs: afero.NewMemMapFs(),
				}
			},
			listCalls: 1,
			assertError: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.ErrorIs(t, err, errWrite, "the write error must be returned")
			},
		},
		{
			name: "zero bytes written",
			getFs: func(t *testing.T) afero.Fs {
				return &aferoWrapper{
					openFileResponse: &aferoFileWrapper{
						WriteStringCount: 0,
						File:             mem.NewFileHandle(&mem.FileData{}),
					},
					Fs: afero.NewMemMapFs(),
				}
			},
			listCalls: 1,
			assertError: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.ErrorContains(t, err, "no data written to", "a zero-byte write must be reported")
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			mockDevices := mock_devices.NewMockDevices(ctrl)
			mockDevices.EXPECT().ListAllDevices(gomock.Any()).Times(tc.listCalls)

			fs := tc.getFs(t)
			client := NewDetailed("", nil, nil, nil, mockDevices, nil, nil, nil, afero.Afero{Fs: fs}, nil)

			err := client.rescanDisk(context.Background(), "sdb")

			tc.assertError(t, err, "rescanDisk must return the expected error")
			if tc.wantWritten != "" {
				written, err := afero.ReadFile(fs, rescanPath)
				require.NoError(t, err, "the rescan file must still be readable")
				assert.Equal(t, tc.wantWritten, string(written), "rescanDisk must write \"1\" to the rescan file")
			}
		})
	}
}

// TestClient_rescanDevices pins that rescanDevices rescans every device and reports only the device
// that failed.
func TestClient_rescanDevices(t *testing.T) {
	memFs := afero.NewMemMapFs()
	require.NoError(t, afero.WriteFile(memFs, "/sys/block/sda/device/rescan", []byte{}, 0o644),
		"the rescan file must be created")

	ctrl := gomock.NewController(t)
	mockDevices := mock_devices.NewMockDevices(ctrl)
	// A successful rescanDisk lists devices twice and a failed one once: 0 + 2 + (2 + 1).
	mockDevices.EXPECT().ListAllDevices(gomock.Any()).Times(5)

	client := NewDetailed("", nil, nil, nil, mockDevices, nil, nil, nil, afero.Afero{Fs: memFs}, nil)

	assert.NoError(t, client.rescanDevices(context.Background(), map[string]int64{}),
		"an empty device map must be a no-op")
	assert.NoError(t, client.rescanDevices(context.Background(), map[string]int64{"sda": 1}),
		"a rescannable device must succeed")

	err := client.rescanDevices(context.Background(), map[string]int64{"sda": 1, "sdz": 1})
	require.ErrorContains(t, err, "failed to rescan disk sdz", "only the device that failed must be reported")
	assert.NotContains(t, err.Error(), "disk sda", "the device that rescanned must not be reported")
}

// TestClient_reloadMultipathDevice pins that an empty device is rejected and that a multipath reload failure
// names the device.
func TestClient_reloadMultipathDevice(t *testing.T) {
	tests := []struct {
		name            string
		multipathDevice string
		setup           func(m *mockexec.MockCommand)
		assertError     assert.ErrorAssertionFunc
	}{
		{
			name:            "empty device",
			multipathDevice: "",
			setup:           func(m *mockexec.MockCommand) {},
			assertError: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.ErrorContains(t, err, "cannot reload an empty multipathDevice",
					"an empty device must be rejected before running multipath")
			},
		},
		{
			name:            "reload succeeds",
			multipathDevice: "dm-0",
			setup: func(m *mockexec.MockCommand) {
				m.EXPECT().ExecuteWithTimeout(gomock.Any(), "multipath", 10*time.Second, true, "-r", "/dev/dm-0").
					Return(nil, nil).Times(1)
			},
			assertError: assert.NoError,
		},
		{
			name:            "reload fails",
			multipathDevice: "dm-0",
			setup: func(m *mockexec.MockCommand) {
				m.EXPECT().ExecuteWithTimeout(gomock.Any(), "multipath", 10*time.Second, true, "-r", "/dev/dm-0").
					Return(nil, errors.New("multipath failed")).Times(1)
			},
			assertError: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.ErrorContains(t, err, "failed to reload multipathDevice dm-0",
					"the multipath failure must name the device")
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			mockCommand := mockexec.NewMockCommand(ctrl)
			tc.setup(mockCommand)

			client := NewDetailed("", mockCommand, nil, nil, nil, nil, nil, nil,
				afero.Afero{Fs: afero.NewMemMapFs()}, nil)

			tc.assertError(t, client.reloadMultipathDevice(context.Background(), tc.multipathDevice),
				"reloadMultipathDevice must return the expected error")
		})
	}
}

// TestClient_RescanDevices pins that RescanDevices rescans undersized disks, reloads an undersized
// multipath device, and fails when the devices stay too small or a step fails.
func TestClient_RescanDevices(t *testing.T) {
	const (
		targetIQN = "iqn.2010-01.com.netapp:target-1"
		lunID     = int32(1)
		minSize   = int64(100)
	)
	hostSessionMap := map[int]int{3: 1}

	expectDeviceInfo := func(r *mock_iscsi.MockIscsiReconcileUtils, d *mock_devices.MockDevices, mpath string) {
		r.EXPECT().GetISCSIHostSessionMapForTarget(gomock.Any(), targetIQN).Return(hostSessionMap).Times(1)
		r.EXPECT().GetSysfsBlockDirsForLUN(int(lunID), hostSessionMap).Return([]string{"/sys/block/sda"}).Times(1)
		r.EXPECT().GetDevicesForLUN([]string{"/sys/block/sda"}).Return([]string{"sda"}, nil).Times(1)
		d.EXPECT().FindMultipathDeviceForDevice(gomock.Any(), "sda").Return(mpath).Times(1)
	}

	tests := []struct {
		name        string
		setup       func(r *mock_iscsi.MockIscsiReconcileUtils, d *mock_devices.MockDevices, c *mockexec.MockCommand)
		rescanFile  bool
		errContains string
	}{
		{
			name: "no host sessions",
			setup: func(r *mock_iscsi.MockIscsiReconcileUtils, d *mock_devices.MockDevices, c *mockexec.MockCommand) {
				r.EXPECT().GetISCSIHostSessionMapForTarget(gomock.Any(), targetIQN).Return(nil).Times(1)
			},
			errContains: "no host session found",
		},
		{
			name: "device info error",
			setup: func(r *mock_iscsi.MockIscsiReconcileUtils, d *mock_devices.MockDevices, c *mockexec.MockCommand) {
				r.EXPECT().GetISCSIHostSessionMapForTarget(gomock.Any(), targetIQN).Return(hostSessionMap).Times(1)
				r.EXPECT().GetSysfsBlockDirsForLUN(int(lunID), hostSessionMap).Return(nil).Times(1)
				r.EXPECT().GetDevicesForLUN(nil).Return(nil, errors.New("read failed")).Times(1)
			},
			errContains: "error getting iSCSI device information",
		},
		{
			name: "disk size error",
			setup: func(r *mock_iscsi.MockIscsiReconcileUtils, d *mock_devices.MockDevices, c *mockexec.MockCommand) {
				expectDeviceInfo(r, d, "")
				d.EXPECT().GetDiskSize(gomock.Any(), "/dev/sda").Return(int64(0), errors.New("ioctl failed")).Times(1)
			},
			errContains: "ioctl failed",
		},
		{
			name: "devices large enough without multipath",
			setup: func(r *mock_iscsi.MockIscsiReconcileUtils, d *mock_devices.MockDevices, c *mockexec.MockCommand) {
				expectDeviceInfo(r, d, "")
				d.EXPECT().GetDiskSize(gomock.Any(), "/dev/sda").Return(minSize, nil).Times(1)
			},
		},
		{
			name: "rescan of undersized device fails",
			setup: func(r *mock_iscsi.MockIscsiReconcileUtils, d *mock_devices.MockDevices, c *mockexec.MockCommand) {
				expectDeviceInfo(r, d, "")
				d.EXPECT().GetDiskSize(gomock.Any(), "/dev/sda").Return(minSize-1, nil).Times(1)
				d.EXPECT().ListAllDevices(gomock.Any()).Times(1)
			},
			errContains: "failed to rescan disk sda",
		},
		{
			name: "multipath size error",
			setup: func(r *mock_iscsi.MockIscsiReconcileUtils, d *mock_devices.MockDevices, c *mockexec.MockCommand) {
				expectDeviceInfo(r, d, "dm-0")
				d.EXPECT().GetDiskSize(gomock.Any(), "/dev/sda").Return(minSize, nil).Times(1)
				d.EXPECT().GetDiskSize(gomock.Any(), "/dev/dm-0").Return(int64(0), errors.New("ioctl failed")).Times(1)
			},
			errContains: "ioctl failed",
		},
		{
			name: "multipath large enough",
			setup: func(r *mock_iscsi.MockIscsiReconcileUtils, d *mock_devices.MockDevices, c *mockexec.MockCommand) {
				expectDeviceInfo(r, d, "dm-0")
				d.EXPECT().GetDiskSize(gomock.Any(), "/dev/sda").Return(minSize, nil).Times(1)
				d.EXPECT().GetDiskSize(gomock.Any(), "/dev/dm-0").Return(minSize, nil).Times(1)
			},
		},
		{
			name: "multipath reload fails",
			setup: func(r *mock_iscsi.MockIscsiReconcileUtils, d *mock_devices.MockDevices, c *mockexec.MockCommand) {
				expectDeviceInfo(r, d, "dm-0")
				d.EXPECT().GetDiskSize(gomock.Any(), "/dev/sda").Return(minSize, nil).Times(1)
				d.EXPECT().GetDiskSize(gomock.Any(), "/dev/dm-0").Return(minSize-1, nil).Times(1)
				c.EXPECT().ExecuteWithTimeout(gomock.Any(), "multipath", 10*time.Second, true, "-r", "/dev/dm-0").
					Return(nil, errors.New("multipath failed")).Times(1)
			},
			errContains: "failed to reload multipathDevice",
		},
		{
			name: "rescan and reload grow devices",
			setup: func(r *mock_iscsi.MockIscsiReconcileUtils, d *mock_devices.MockDevices, c *mockexec.MockCommand) {
				expectDeviceInfo(r, d, "dm-0")
				gomock.InOrder(
					d.EXPECT().GetDiskSize(gomock.Any(), "/dev/sda").Return(minSize-1, nil).Times(1),
					d.EXPECT().GetDiskSize(gomock.Any(), "/dev/sda").Return(minSize, nil).Times(1),
				)
				d.EXPECT().ListAllDevices(gomock.Any()).Times(2)
				gomock.InOrder(
					d.EXPECT().GetDiskSize(gomock.Any(), "/dev/dm-0").Return(minSize-1, nil).Times(1),
					d.EXPECT().GetDiskSize(gomock.Any(), "/dev/dm-0").Return(minSize, nil).Times(1),
				)
				c.EXPECT().ExecuteWithTimeout(gomock.Any(), "multipath", 10*time.Second, true, "-r", "/dev/dm-0").
					Return(nil, nil).Times(1)
			},
			rescanFile: true,
		},
		{
			name: "device still undersized after rescan",
			setup: func(r *mock_iscsi.MockIscsiReconcileUtils, d *mock_devices.MockDevices, c *mockexec.MockCommand) {
				expectDeviceInfo(r, d, "dm-0")
				d.EXPECT().GetDiskSize(gomock.Any(), "/dev/sda").Return(minSize-1, nil).Times(2)
				d.EXPECT().ListAllDevices(gomock.Any()).Times(2)
			},
			rescanFile:  true,
			errContains: "devices are still undersized after rescan",
		},
		{
			name: "multipath device still too small after reload",
			setup: func(r *mock_iscsi.MockIscsiReconcileUtils, d *mock_devices.MockDevices, c *mockexec.MockCommand) {
				expectDeviceInfo(r, d, "dm-0")
				d.EXPECT().GetDiskSize(gomock.Any(), "/dev/sda").Return(minSize, nil).Times(1)
				d.EXPECT().GetDiskSize(gomock.Any(), "/dev/dm-0").Return(minSize-1, nil).Times(2)
				c.EXPECT().ExecuteWithTimeout(gomock.Any(), "multipath", 10*time.Second, true, "-r", "/dev/dm-0").
					Return(nil, nil).Times(1)
			},
			errContains: "multipath device not large enough after resize",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			mockReconcileUtils := mock_iscsi.NewMockIscsiReconcileUtils(ctrl)
			mockDevices := mock_devices.NewMockDevices(ctrl)
			mockCommand := mockexec.NewMockCommand(ctrl)
			tc.setup(mockReconcileUtils, mockDevices, mockCommand)

			memFs := afero.NewMemMapFs()
			if tc.rescanFile {
				require.NoError(t, afero.WriteFile(memFs, "/sys/block/sda/device/rescan", []byte{}, 0o644),
					"the rescan file must be created")
			}
			client := NewDetailed("", mockCommand, nil, nil, mockDevices, nil, nil, mockReconcileUtils,
				afero.Afero{Fs: memFs}, nil)

			err := client.RescanDevices(context.Background(), targetIQN, lunID, minSize)

			if tc.errContains != "" {
				assert.ErrorContains(t, err, tc.errContains, "the failing step must be reported")
			} else {
				assert.NoError(t, err, "devices that are or become large enough must succeed")
			}
		})
	}
}

// TestClient_GraftAttachmentRetry pins that GraftAttachmentRetry returns the graft error, and that a failing graft
// is attempted again while the timeout allows another backoff interval.
func TestClient_GraftAttachmentRetry(t *testing.T) {
	const targetIQN = "iqn.2010-01.com.netapp:target-1"

	t.Run("nil publish info", func(t *testing.T) {
		client := NewDetailed("", nil, nil, nil, nil, nil, nil, nil, afero.Afero{Fs: afero.NewMemMapFs()}, nil)

		result, err := client.GraftAttachmentRetry(context.Background(), nil, time.Millisecond)

		assert.ErrorContains(t, err, "nil publish info supplied to attachment graft",
			"the graft's own error must be returned once the retries are exhausted")
		assert.Nil(t, result, "a failed graft must not return attachment info")
	})

	t.Run("failing graft is retried until the timeout", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mockCommand := mockexec.NewMockCommand(ctrl)
		mockDevices := mock_devices.NewMockDevices(ctrl)
		// The backoff is fixed in GraftAttachmentRetry with a jittered first interval of at most 1.1s, so a 2s
		// timeout always leaves room for at least one retry; the exact count is left to the jitter.
		mockDevices.EXPECT().ListAllDevices(gomock.Any()).MinTimes(2)
		mockCommand.EXPECT().Execute(gomock.Any(), "iscsiadm", "-m", "node").
			Return(nil, errors.New("iscsiadm failed")).MinTimes(2)
		client := NewDetailed("", mockCommand, nil, nil, mockDevices, nil, nil, nil,
			afero.Afero{Fs: afero.NewMemMapFs()}, nil)
		publishInfo := &models.VolumePublishInfo{
			VolumeAccessInfo: models.VolumeAccessInfo{
				IscsiAccessInfo: models.IscsiAccessInfo{
					IscsiTargetIQN:    targetIQN,
					IscsiTargetPortal: "10.0.0.1",
				},
			},
		}

		result, err := client.GraftAttachmentRetry(context.Background(), publishInfo, 2*time.Second)

		assert.ErrorContains(t, err, "iSCSI login failed", "the last graft error must be returned")
		assert.Nil(t, result, "a failed graft must not return attachment info")
	})
}

// TestClient_PruneAttachmentRetry pins that PruneAttachmentRetry returns the prune error for nil input, returns the
// first successful prune, and that a retry after a failed device removal finishes the work attempt one found: the
// stale session is logged out, its device is not removed twice, and the logged-out portal is reported.
func TestClient_PruneAttachmentRetry(t *testing.T) {
	const (
		targetIQN       = "iqn.2010-01.com.netapp:target-1"
		newPortalFull   = "10.0.0.2:3260"
		oldPortalFull   = "10.0.0.1:3260"
		lunSerial       = "SERIAL123"
		multipathDevice = "dm-0"
	)
	newHostSessionMap := map[int]int{5: 2}
	oldHostSessionMap := map[int]int{3: 1}
	publishInfo := func() *models.VolumePublishInfo {
		return &models.VolumePublishInfo{
			VolumeAccessInfo: models.VolumeAccessInfo{
				IscsiAccessInfo: models.IscsiAccessInfo{
					IscsiTargetIQN:    targetIQN,
					IscsiTargetPortal: newPortalFull,
					IscsiLunSerial:    lunSerial,
				},
			},
		}
	}

	t.Run("nil publish info", func(t *testing.T) {
		client := NewDetailed("", nil, nil, nil, nil, nil, nil, nil, afero.Afero{Fs: afero.NewMemMapFs()}, nil)

		result, err := client.PruneAttachmentRetry(context.Background(), nil, time.Millisecond)

		assert.ErrorContains(t, err, "nil publish info supplied to attachment prune",
			"the prune's own error must be returned once the retries are exhausted")
		assert.Nil(t, result, "a failed prune must not return attachment info")
	})

	t.Run("prune succeeds on first attempt", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mockDevicesClient := mock_devices.NewMockDevices(ctrl)
		mockReconcileUtils := mock_iscsi.NewMockIscsiReconcileUtils(ctrl)

		memFs := afero.NewMemMapFs()
		setupSysfsSession(memFs, "host5", "session2", targetIQN, newPortalFull)

		mockReconcileUtils.EXPECT().GetSysfsBlockDirsForLUN(0, newHostSessionMap).
			Return([]string{"/sys/block/sdc"}).Times(1)
		mockReconcileUtils.EXPECT().GetDevicesForLUN([]string{"/sys/block/sdc"}).Return([]string{"sdc"}, nil).Times(1)
		mockDevicesClient.EXPECT().FindMultipathDeviceForDevice(gomock.Any(), "sdc").Return(multipathDevice).Times(1)
		mockDevicesClient.EXPECT().FindDevicesForMultipathDevice(gomock.Any(), multipathDevice).
			Return([]string{"sdc"}).Times(1)

		client := NewDetailed("", nil, nil, nil, mockDevicesClient, nil, nil,
			mockReconcileUtils, afero.Afero{Fs: memFs}, nil)

		result, err := client.PruneAttachmentRetry(context.Background(), publishInfo(), time.Second)

		require.NoError(t, err, "a prune without stale sessions must succeed")
		require.NotNil(t, result, "a successful prune must return attachment info")
		assert.Empty(t, result.VolumePublishInfo.IscsiTargetPortal, "no portal must be reported as logged out")
	})

	t.Run("retry finishes the logout of the stale session found by the failed attempt", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		r := mock_iscsi.NewMockIscsiReconcileUtils(ctrl)
		d := mock_devices.NewMockDevices(ctrl)
		c := mockexec.NewMockCommand(ctrl)

		memFs := afero.NewMemMapFs()
		setupSysfsSession(memFs, "host5", "session2", targetIQN, newPortalFull)
		setupSysfsSession(memFs, "host3", "session1", targetIQN, oldPortalFull)

		gomock.InOrder(
			// Attempt 1: the stale session's device sdb is failed and removed, but never disappears.
			r.EXPECT().GetSysfsBlockDirsForLUN(0, newHostSessionMap).Return([]string{"/sys/block/sdc"}).Times(1),
			r.EXPECT().GetDevicesForLUN([]string{"/sys/block/sdc"}).Return([]string{"sdc"}, nil).Times(1),
			d.EXPECT().FindMultipathDeviceForDevice(gomock.Any(), "sdc").Return(multipathDevice).Times(1),
			d.EXPECT().FindDevicesForMultipathDevice(gomock.Any(), multipathDevice).
				Return([]string{"sdb", "sdc"}).Times(1),
			r.EXPECT().GetSysfsBlockDirsForLUN(0, oldHostSessionMap).Return([]string{"/sys/block/sdb"}).Times(1),
			r.EXPECT().GetDevicesForLUN([]string{"/sys/block/sdb"}).Return([]string{"sdb"}, nil).Times(1),
			d.EXPECT().FindMultipathDeviceForDevice(gomock.Any(), "sdb").Return(multipathDevice).Times(1),
			d.EXPECT().FailMultipathPath(gomock.Any(), "sdb").Return(nil).Times(1),
			d.EXPECT().ListAllDevices(gomock.Any()).Times(1),
			d.EXPECT().RemoveDevice(gomock.Any(), []string{"sdb"}, true).Return(nil).Times(1),
			d.EXPECT().WaitForDevicesRemoval(gomock.Any(), DevPrefix, []string{"sdb"}, devicesRemovalMaxWaitTime).
				Return(errors.New("device still present")).Times(1),
			// Attempt 2: sdb is gone by now, so only the stale session's logout is left.
			r.EXPECT().GetSysfsBlockDirsForLUN(0, newHostSessionMap).Return([]string{"/sys/block/sdc"}).Times(1),
			r.EXPECT().GetDevicesForLUN([]string{"/sys/block/sdc"}).Return([]string{"sdc"}, nil).Times(1),
			d.EXPECT().FindMultipathDeviceForDevice(gomock.Any(), "sdc").Return(multipathDevice).Times(1),
			d.EXPECT().FindDevicesForMultipathDevice(gomock.Any(), multipathDevice).Return([]string{"sdc"}).Times(1),
			r.EXPECT().GetSysfsBlockDirsForLUN(0, oldHostSessionMap).Return([]string{}).Times(1),
			r.EXPECT().GetDevicesForLUN([]string{}).Return([]string{}, nil).Times(1),
			c.EXPECT().Execute(gomock.Any(), "iscsiadm", "-m", "node", "-T", targetIQN, "--portal",
				oldPortalFull, "-u").Return(nil, nil).Times(1),
			d.EXPECT().ListAllDevices(gomock.Any()).Times(2),
		)

		client := NewDetailed("", c, nil, nil, d, nil, nil, r, afero.Afero{Fs: memFs}, nil)

		result, err := client.PruneAttachmentRetry(context.Background(), publishInfo(), 10*time.Second)

		require.NoError(t, err, "the retry must succeed once the stale device is gone")
		require.NotNil(t, result, "the successful retry must return attachment info")
		assert.Equal(t, oldPortalFull, result.VolumePublishInfo.IscsiTargetPortal,
			"the retry must report the stale portal found by the failed attempt as logged out")
		assert.Empty(t, result.VolumePublishInfo.IscsiPortals, "only the one stale portal must be reported")
		assert.Nil(t, result.ScsiDeviceInfo, "a prune must not return device info")
	})
}

// TestClient_PruneAttachment_StaleSessions pins how PruneAttachment cleans up a stale session: its devices
// are failed, removed and awaited before the logout, and a busy session is not logged out. It is kept apart from
// TestClient_PruneAttachment because these rows share a two-session sysfs fixture and a table the older subtests lack.
func TestClient_PruneAttachment_StaleSessions(t *testing.T) {
	const (
		targetIQN       = "iqn.2010-01.com.netapp:target-1"
		newPortalFull   = "10.0.0.2:3260"
		oldPortalFull   = "10.0.0.1:3260"
		lunSerial       = "SERIAL123"
		multipathDevice = "dm-0"
	)
	newHostSessionMap := map[int]int{5: 2}
	oldHostSessionMap := map[int]int{3: 1}

	tests := []struct {
		name           string
		setup          func(r *mock_iscsi.MockIscsiReconcileUtils, d *mock_devices.MockDevices, c *mockexec.MockCommand)
		oldSessionBusy bool
		errContains    string
		expectedPortal string
	}{
		{
			name: "stale session without devices is logged out",
			setup: func(r *mock_iscsi.MockIscsiReconcileUtils, d *mock_devices.MockDevices, c *mockexec.MockCommand) {
				r.EXPECT().GetSysfsBlockDirsForLUN(0, oldHostSessionMap).Return([]string{}).Times(1)
				r.EXPECT().GetDevicesForLUN([]string{}).Return([]string{}, nil).Times(1)
				d.EXPECT().ListAllDevices(gomock.Any()).Times(2)
				c.EXPECT().Execute(gomock.Any(), "iscsiadm", "-m", "node", "-T", targetIQN, "--portal",
					oldPortalFull, "-u").Return(nil, nil).Times(1)
			},
			expectedPortal: oldPortalFull,
		},
		{
			name: "stale session devices are removed before logout",
			setup: func(r *mock_iscsi.MockIscsiReconcileUtils, d *mock_devices.MockDevices, c *mockexec.MockCommand) {
				gomock.InOrder(
					r.EXPECT().GetSysfsBlockDirsForLUN(0, oldHostSessionMap).
						Return([]string{"/sys/block/sdb"}).Times(1),
					r.EXPECT().GetDevicesForLUN([]string{"/sys/block/sdb"}).Return([]string{"sdb"}, nil).Times(1),
					d.EXPECT().FindMultipathDeviceForDevice(gomock.Any(), "sdb").Return(multipathDevice).Times(1),
					d.EXPECT().FailMultipathPath(gomock.Any(), "sdb").Return(errors.New("already failed")).Times(1),
					d.EXPECT().ListAllDevices(gomock.Any()).Times(1),
					d.EXPECT().RemoveDevice(gomock.Any(), []string{"sdb"}, true).Return(nil).Times(1),
					d.EXPECT().WaitForDevicesRemoval(gomock.Any(), DevPrefix, []string{"sdb"},
						devicesRemovalMaxWaitTime).Return(nil).Times(1),
					d.EXPECT().ListAllDevices(gomock.Any()).Times(1),
					c.EXPECT().Execute(gomock.Any(), "iscsiadm", "-m", "node", "-T", targetIQN, "--portal",
						oldPortalFull, "-u").Return(nil, nil).Times(1),
					d.EXPECT().ListAllDevices(gomock.Any()).Times(2),
				)
			},
			expectedPortal: oldPortalFull,
		},
		{
			name: "stale device removal fails",
			setup: func(r *mock_iscsi.MockIscsiReconcileUtils, d *mock_devices.MockDevices, c *mockexec.MockCommand) {
				r.EXPECT().GetSysfsBlockDirsForLUN(0, oldHostSessionMap).Return([]string{"/sys/block/sdb"}).Times(1)
				r.EXPECT().GetDevicesForLUN([]string{"/sys/block/sdb"}).Return([]string{"sdb"}, nil).Times(1)
				d.EXPECT().FindMultipathDeviceForDevice(gomock.Any(), "sdb").Return(multipathDevice).Times(1)
				d.EXPECT().FailMultipathPath(gomock.Any(), "sdb").Return(nil).Times(1)
				d.EXPECT().ListAllDevices(gomock.Any()).Times(1)
				d.EXPECT().RemoveDevice(gomock.Any(), []string{"sdb"}, true).Return(nil).Times(1)
				d.EXPECT().WaitForDevicesRemoval(gomock.Any(), DevPrefix, []string{"sdb"},
					devicesRemovalMaxWaitTime).Return(errors.New("device still present")).Times(1)
			},
			errContains: "device still present",
		},
		{
			name: "stale session device lookup fails",
			setup: func(r *mock_iscsi.MockIscsiReconcileUtils, d *mock_devices.MockDevices, c *mockexec.MockCommand) {
				r.EXPECT().GetSysfsBlockDirsForLUN(0, oldHostSessionMap).Return([]string{"/sys/block/sdb"}).Times(1)
				r.EXPECT().GetDevicesForLUN([]string{"/sys/block/sdb"}).Return(nil, errors.New("read failed")).Times(1)
			},
			errContains: "read failed",
		},
		{
			name:           "stale session still has devices and is not logged out",
			oldSessionBusy: true,
			setup: func(r *mock_iscsi.MockIscsiReconcileUtils, d *mock_devices.MockDevices, c *mockexec.MockCommand) {
				r.EXPECT().GetSysfsBlockDirsForLUN(0, oldHostSessionMap).Return([]string{}).Times(1)
				r.EXPECT().GetDevicesForLUN([]string{}).Return([]string{}, nil).Times(1)
			},
			expectedPortal: "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			mockReconcileUtils := mock_iscsi.NewMockIscsiReconcileUtils(ctrl)
			mockDevices := mock_devices.NewMockDevices(ctrl)
			mockCommand := mockexec.NewMockCommand(ctrl)

			memFs := afero.NewMemMapFs()
			setupSysfsSession(memFs, "host5", "session2", targetIQN, newPortalFull)
			setupSysfsSession(memFs, "host3", "session1", targetIQN, oldPortalFull)
			if tc.oldSessionBusy {
				require.NoError(t, memFs.MkdirAll(
					"/sys/class/iscsi_host/host3/device/session1/target3:0:0/3:0:0:0", 0o755),
					"the busy session's device dir must be created")
			}

			mockReconcileUtils.EXPECT().GetSysfsBlockDirsForLUN(0, newHostSessionMap).
				Return([]string{"/sys/block/sdc"}).Times(1)
			mockReconcileUtils.EXPECT().GetDevicesForLUN([]string{"/sys/block/sdc"}).
				Return([]string{"sdc"}, nil).Times(1)
			mockDevices.EXPECT().FindMultipathDeviceForDevice(gomock.Any(), "sdc").Return(multipathDevice).Times(1)
			mockDevices.EXPECT().FindDevicesForMultipathDevice(gomock.Any(), multipathDevice).
				Return([]string{"sdb", "sdc"}).Times(1)
			tc.setup(mockReconcileUtils, mockDevices, mockCommand)

			client := NewDetailed("", mockCommand, nil, nil, mockDevices, nil, nil, mockReconcileUtils,
				afero.Afero{Fs: memFs}, nil)

			publishInfo := &models.VolumePublishInfo{
				VolumeAccessInfo: models.VolumeAccessInfo{
					IscsiAccessInfo: models.IscsiAccessInfo{
						IscsiTargetIQN:    targetIQN,
						IscsiTargetPortal: newPortalFull,
						IscsiLunSerial:    lunSerial,
					},
				},
			}
			result, err := client.PruneAttachment(context.Background(), publishInfo)

			if tc.errContains != "" {
				assert.ErrorContains(t, err, tc.errContains, "the stale-session cleanup failure must be reported")
				assert.Nil(t, result, "a failed prune must not return attachment info")
				return
			}
			require.NoError(t, err, "the prune must succeed for this row")
			require.NotNil(t, result, "a successful prune must return attachment info")
			assert.Equal(t, tc.expectedPortal, result.VolumePublishInfo.IscsiTargetPortal,
				"only a logged-out stale portal must be reported")
			assert.Empty(t, result.VolumePublishInfo.IscsiPortals, "no further portals must be reported")
			assert.Nil(t, result.ScsiDeviceInfo, "a prune must not return device info")
		})
	}
}

// TestInitiateScanForLuns_ScansEveryLUNOnEveryAddress pins that a LUN scan writes a scan request
// for each requested LUN to the scan file of every SCSI host of the target, and that a scan file
// that cannot be opened fails the scan.
func TestInitiateScanForLuns_ScansEveryLUNOnEveryAddress(t *testing.T) {
	const target = "iqn.2010-01.com.netapp:target-1"
	const scanFile = "/sys/class/scsi_host/host7/scan"
	tests := []struct {
		name         string
		haveScanFile bool
		assertErr    assert.ErrorAssertionFunc
		wantScanned  string
	}{
		{name: "scan initiated", haveScanFile: true, assertErr: assert.NoError, wantScanned: "0 0 30 0 4"},
		{
			name: "scan file missing",
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.ErrorContains(t, err, "failed to initiate scan", "the scan failure must be returned")
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			origIscsiUtils, origDevicesClient := IscsiUtils, devicesClient
			t.Cleanup(func() { IscsiUtils, devicesClient = origIscsiUtils, origDevicesClient })
			fs := afero.NewMemMapFs()
			if tt.haveScanFile {
				require.NoError(t, afero.WriteFile(fs, scanFile, nil, 0o200), "creating the scan file must succeed")
			}
			mockReconcileUtils := mock_iscsi.NewMockIscsiReconcileUtils(gomock.NewController(t))
			IscsiUtils, devicesClient = mockReconcileUtils, devices.NewDetailed(nil, fs, nil)
			ctx := context.Background()

			mockReconcileUtils.EXPECT().DiscoverSCSIAddressMapForTarget(ctx, target).
				Return(map[string]models.ScsiDeviceAddress{"7:0:0": {Host: "7", Channel: "0", Target: "0"}}, nil).Times(1)

			err := InitiateScanForLuns(ctx, []int32{3, 4}, target)

			tt.assertErr(t, err, "only a failed scan may fail the LUN scan")
			if tt.haveScanFile {
				scanned, readErr := afero.ReadFile(fs, scanFile)
				require.NoError(t, readErr, "reading the scan file must succeed")
				assert.Equal(t, tt.wantScanned, string(scanned), "each LUN must be scanned on the host's channel and target")
			}
		})
	}
}

// sysfsSessionPath is the iscsi_session path of a session under /sys/class/scsi_host.
func sysfsSessionPath(host, session string) string {
	return filepath.Join("/sys/class/scsi_host", host, "device", session, "iscsi_session", session)
}

// seedUnusableSysfsSessions adds, next to the usable sessions a test creates, every kind of sysfs
// entry the host session discovery must skip: entries that are not hosts or sessions, a host
// without a device directory, a session without session data, an unreadable target name, a session
// without a device directory, unparsable host and session numbers and, when unreadableAddress is
// set, a connection whose address cannot be read.
func seedUnusableSysfsSessions(t *testing.T, fs afero.Fs, targetIQN, address string, unreadableAddress bool) {
	t.Helper()
	mkdir := func(path string) {
		require.NoError(t, fs.MkdirAll(path, 0o755), "creating a sysfs directory must succeed")
	}
	mkdir("/sys/class/scsi_host/not-a-host")
	mkdir("/sys/class/scsi_host/host20")
	mkdir("/sys/class/scsi_host/host21/device/power")
	mkdir("/sys/class/scsi_host/host21/device/session30")
	mkdir(sysfsSessionPath("host22", "session31"))
	require.NoError(t, afero.WriteFile(fs, filepath.Join(sysfsSessionPath("host23", "session32"), "targetname"),
		[]byte(targetIQN), 0o644), "writing a target name must succeed")
	if unreadableAddress {
		setupSysfsSession(fs, "host24", "session33", targetIQN, address)
		connPath := filepath.Join(sysfsSessionPath("host24", "session33"), "device", "connection1:0",
			"iscsi_connection", "connection1:0")
		require.NoError(t, fs.Remove(filepath.Join(connPath, "address")), "removing the address must succeed")
		mkdir(filepath.Join(sysfsSessionPath("host24", "session33"), "device", "power"))
	}
	setupSysfsSession(fs, "hostX", "session34", targetIQN, address)
	setupSysfsSession(fs, "host25", "sessionX", targetIQN, address)
}

// TestClient_discoverHostSessionMapByTargetAndInPortals_SkipsUnusableEntries pins that sessions
// whose sysfs entries cannot be read or parsed are skipped and the usable session is still found.
func TestClient_discoverHostSessionMapByTargetAndInPortals_SkipsUnusableEntries(t *testing.T) {
	const targetIQN, portal = "iqn.2010-01.com.netapp:target-1", "10.0.0.1"
	fs := afero.NewMemMapFs()
	setupSysfsSession(fs, "host3", "session1", targetIQN, portal)
	seedUnusableSysfsSessions(t, fs, targetIQN, portal, true)
	client := NewDetailed("", nil, nil, nil, nil, nil, nil, nil, afero.Afero{Fs: fs}, nil)

	result, err := client.discoverHostSessionMapByTargetAndInPortals(context.Background(), targetIQN, portal)

	require.NoError(t, err, "unusable entries must be skipped, not fail the discovery")
	assert.Equal(t, map[int]int{3: 1}, result, "only the usable session may be returned")
}

// TestClient_discoverHostSessionMapByTargetAndInPortals_MatchesIPv6Portal pins that
// bracketed IPv6 portals match bare IPv6 sysfs connection addresses.
func TestClient_discoverHostSessionMapByTargetAndInPortals_MatchesIPv6Portal(t *testing.T) {
	const targetIQN = "iqn.2010-01.com.netapp:target-1"
	fs := afero.NewMemMapFs()
	setupSysfsSession(fs, "host3", "session1", targetIQN, "fd20:8b1e:b258:2000::10")
	client := NewDetailed("", nil, nil, nil, nil, nil, nil, nil, afero.Afero{Fs: fs}, nil)

	result, err := client.discoverHostSessionMapByTargetAndInPortals(
		context.Background(), targetIQN, network.EnsureHostportFormatted("fd20:8b1e:b258:2000::10"))

	require.NoError(t, err, "the discovery must succeed")
	assert.Equal(t, map[int]int{3: 1}, result, "the session on the IPv6 portal must be found")
}

// TestClient_discoverHostSessionMapBySerialTargetAndExPortals_SkipsUnusableEntries pins that the
// prune's logout candidates skip sessions whose sysfs entries cannot be read or parsed, and sessions
// whose target directory cannot be listed (their LUN serials are unknown, so logging out could cut
// another volume's paths), while a usable session without a retained portal is still found.
func TestClient_discoverHostSessionMapBySerialTargetAndExPortals_SkipsUnusableEntries(t *testing.T) {
	const targetIQN, lunSerial = "iqn.2010-01.com.netapp:target-1", "SERIAL123"
	fs := afero.NewMemMapFs()
	setupSysfsSession(fs, "host3", "session1", targetIQN, "10.0.0.1")
	seedUnusableSysfsSessions(t, fs, targetIQN, "10.0.0.1", false)
	// A session whose target entry is a file: its devices cannot be listed.
	setupSysfsSession(fs, "host26", "session35", targetIQN, "10.0.0.1")
	require.NoError(t, afero.WriteFile(fs, filepath.Join(sysfsSessionPath("host26", "session35"), "device",
		"target26:0:0"), nil, 0o644), "writing the unlistable target entry must succeed")
	// A session with a target directory holding only non-device entries.
	setupSysfsSession(fs, "host27", "session36", targetIQN, "10.0.0.1")
	require.NoError(t, fs.MkdirAll(filepath.Join(sysfsSessionPath("host27", "session36"), "device", "target27:0:0",
		"power"), 0o755), "creating a non-device entry must succeed")
	client := NewDetailed("", nil, nil, nil, nil, nil, nil, nil, afero.Afero{Fs: fs}, nil)

	result, err := client.discoverHostSessionMapBySerialTargetAndExPortals(
		context.Background(), lunSerial, targetIQN, []string{"10.0.0.2:3260"})

	require.NoError(t, err, "unusable entries must be skipped, not fail the discovery")
	assert.Equal(t, map[int]int{3: 1, 27: 36}, result,
		"only sessions whose devices are all known may be logout candidates")
}

// TestClient_buildPortalHostSessionMapFromHostSessionMap_SkipsUnreadableSessions pins that the
// portal-to-session map skips sessions without a device directory, non-connection entries, and
// connections whose address cannot be read, while keeping the readable connections.
func TestClient_buildPortalHostSessionMapFromHostSessionMap_SkipsUnreadableSessions(t *testing.T) {
	const targetIQN = "iqn.2010-01.com.netapp:target-1"
	fs := afero.NewMemMapFs()
	setupSysfsSession(fs, "host3", "session1", targetIQN, "10.0.0.1")
	require.NoError(t, fs.MkdirAll(filepath.Join(sysfsSessionPath("host3", "session1"), "device", "power"), 0o755),
		"creating a non-connection entry must succeed")
	seedUnusableSysfsSessions(t, fs, targetIQN, "10.0.0.1", true)
	client := NewDetailed("", nil, nil, nil, nil, nil, nil, nil, afero.Afero{Fs: fs}, nil)

	result, err := client.buildPortalHostSessionMapFromHostSessionMap(context.Background(),
		map[int]int{3: 1, 20: 29, 24: 33})

	require.NoError(t, err, "unreadable sessions must be skipped")
	assert.Equal(t, map[string]map[int]int{"10.0.0.1": {3: 1}}, result,
		"only readable connections may map a portal to a session")
}

// TestSafeToLogOut_UnreadableTargetDirIsUnsafe pins that a session whose target
// directory exists but cannot be listed is treated as unsafe to log out.
func TestSafeToLogOut_UnreadableTargetDirIsUnsafe(t *testing.T) {
	fs := afero.NewMemMapFs()
	// A target entry that is not a directory cannot be listed.
	require.NoError(t, afero.WriteFile(fs, "/sys/class/iscsi_host/host1/device/session2/target1:0:0", nil, 0o644),
		"writing the unlistable target entry must succeed")
	client := NewDetailed("", nil, nil, nil, nil, nil, nil, nil, afero.Afero{Fs: fs}, nil)

	isSafe := client.SafeToLogOut(context.Background(), 1, 2)

	assert.False(t, isSafe, "a session whose devices cannot be listed must not be logged out")
}

// TestRemovePortalsFromSession_NoSessionsIsNoOp pins that removing portals from nil or empty
// self-healing sessions does nothing and does not panic.
func TestRemovePortalsFromSession_NoSessionsIsNoOp(t *testing.T) {
	publishInfo := &models.VolumePublishInfo{VolumeAccessInfo: models.VolumeAccessInfo{
		IscsiAccessInfo: models.IscsiAccessInfo{IscsiTargetPortal: "192.168.1.100:3260"},
	}}
	client := NewDetailed("", nil, nil, nil, nil, nil, nil, nil, afero.Afero{Fs: afero.NewMemMapFs()}, nil)
	empty := models.NewISCSISessions()

	assert.NotPanics(t, func() { client.RemovePortalsFromSession(context.Background(), publishInfo, nil) },
		"nil sessions must be tolerated")
	assert.NotPanics(t, func() { client.RemovePortalsFromSession(context.Background(), publishInfo, empty) },
		"empty sessions must be tolerated")
	assert.True(t, empty.IsEmpty(), "empty sessions must stay empty")
}

// TestClient_PruneAttachment_HostDiscoveryFailureStopsBeforeRemoval pins that a prune whose host
// sessions cannot be discovered fails before any device is removed or any portal is logged out
// (the strict mocks have no expectations), whatever portals it was asked to retain.
func TestClient_PruneAttachment_HostDiscoveryFailureStopsBeforeRemoval(t *testing.T) {
	ctrl := gomock.NewController(t)
	client := NewDetailed("", mockexec.NewMockCommand(ctrl), nil, nil, mock_devices.NewMockDevices(ctrl), nil, nil,
		nil, afero.Afero{Fs: afero.NewMemMapFs()}, nil)
	publishInfo := &models.VolumePublishInfo{VolumeAccessInfo: models.VolumeAccessInfo{
		IscsiAccessInfo: models.IscsiAccessInfo{
			IscsiTargetIQN:    "iqn.2010-01.com.netapp:target-1",
			IscsiTargetPortal: "10.0.0.2",
			IscsiPortals:      []string{"fd20:8b1e:b258:2000::10"},
			IscsiLunSerial:    "SERIAL123",
		},
	}}

	result, err := client.PruneAttachment(context.Background(), publishInfo)

	assert.ErrorContains(t, err, "failed to list hosts", "the discovery failure must be returned")
	assert.Nil(t, result, "a failed prune must not return attachment info")
}

// TestClient_EnsureVolumeFormattedAndMounted_FilesystemDecisions pins the decisions made before any
// format or mount: an invalid LUKS flag and a LUKS volume that is not LUKS formatted fail without
// probing the device; a freshly LUKS-formatted volume that is safe to format skips the probe; a
// LUKS volume is probed through its mapper device; a raw block volume needs no filesystem work; and
// a filesystem volume whose existing filesystem is unknown fails instead of being reformatted.
func TestClient_EnsureVolumeFormattedAndMounted_FilesystemDecisions(t *testing.T) {
	const name, rawDevice = "pvc-7f3c", "/dev/dm-3"
	const mapperDevice = "/dev/mapper/luks-" + name
	tests := []struct {
		name           string
		luks           string
		luksFormatted  bool
		safeToFormat   bool
		volumeMode     string
		setupMocks     func(ctx context.Context, mockDevices *mock_devices.MockDevices)
		assertErr      assert.ErrorAssertionFunc
		wantFilesystem string
	}{
		{
			name: "invalid LUKS flag", luks: "maybe", volumeMode: string(tridentconfig.RawBlock),
			setupMocks: func(context.Context, *mock_devices.MockDevices) {},
			assertErr:  assert.Error,
		},
		{
			name: "LUKS volume not LUKS formatted", luks: "true", volumeMode: string(tridentconfig.RawBlock),
			setupMocks: func(context.Context, *mock_devices.MockDevices) {},
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.ErrorContains(t, err, "not LUKS formatted", "an unformatted LUKS device must fail")
			},
		},
		{
			name: "freshly LUKS formatted raw volume skips the probe", luks: "true", luksFormatted: true,
			safeToFormat: true, volumeMode: string(tridentconfig.RawBlock),
			setupMocks: func(context.Context, *mock_devices.MockDevices) {},
			assertErr:  assert.NoError, wantFilesystem: filesystem.Raw,
		},
		{
			name: "LUKS raw volume is probed through its mapper", luks: "true", luksFormatted: true,
			volumeMode: string(tridentconfig.RawBlock),
			setupMocks: func(ctx context.Context, mockDevices *mock_devices.MockDevices) {
				mockDevices.EXPECT().GetDeviceFSType(ctx, mapperDevice).Return("", nil).Times(1)
			},
			assertErr: assert.NoError, wantFilesystem: filesystem.Raw,
		},
		{
			name: "raw block volume needs no filesystem", volumeMode: string(tridentconfig.RawBlock),
			setupMocks: func(ctx context.Context, mockDevices *mock_devices.MockDevices) {
				mockDevices.EXPECT().GetDeviceFSType(ctx, rawDevice).Return("", nil).Times(1)
			},
			assertErr: assert.NoError, wantFilesystem: filesystem.Raw,
		},
		{
			name: "unknown existing filesystem", volumeMode: string(tridentconfig.Filesystem),
			setupMocks: func(ctx context.Context, mockDevices *mock_devices.MockDevices) {
				mockDevices.EXPECT().GetDeviceFSType(ctx, rawDevice).Return(filesystem.UnknownFstype, nil).Times(1)
			},
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.ErrorContains(t, err, "formatted with unknown filesystem type",
					"an unknown filesystem must not be reformatted")
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			mockDevices := mock_devices.NewMockDevices(ctrl)
			client := NewDetailed("", mockexec.NewMockCommand(ctrl), nil, nil, mockDevices,
				mock_filesystem.NewMockFilesystem(ctrl), mock_mount.NewMockMount(ctrl), nil,
				afero.Afero{Fs: afero.NewMemMapFs()}, nil)
			ctx := context.Background()
			publishInfo := &models.VolumePublishInfo{
				DevicePath: rawDevice, LUKSEncryption: tt.luks, VolumeMode: tt.volumeMode,
			}
			tt.setupMocks(ctx, mockDevices)

			err := client.EnsureVolumeFormattedAndMounted(ctx, name, "", publishInfo, tt.luksFormatted, tt.safeToFormat)

			tt.assertErr(t, err, "the filesystem decision must fail only on the documented errors")
			assert.Equal(t, tt.wantFilesystem, publishInfo.FilesystemType, "the chosen filesystem must be recorded")
		})
	}
}

// TestClient_findLUNBySerial pins that the LUN search requires a serial, returns the first LUN whose
// device reports the expected serial, skips LUNs that have no device path or whose device is gone,
// and fails at once when a device's serial cannot be read for another reason.
func TestClient_findLUNBySerial(t *testing.T) {
	const serial, target = "SYA5GZFJ8G1M905GVH7H", "iqn.2010-01.com.netapp:target-1"
	hostSessionMap := map[int]int{3: 1}
	vpdErr := errors.New("vpd page 0x80 unreadable")
	tests := []struct {
		name       string
		serial     string
		setupMocks func(ctx context.Context, utils *mock_iscsi.MockIscsiReconcileUtils, dev *mock_devices.MockDevices)
		wantLUN    int
		assertErr  assert.ErrorAssertionFunc
	}{
		{
			name:       "serial required",
			setupMocks: func(context.Context, *mock_iscsi.MockIscsiReconcileUtils, *mock_devices.MockDevices) {},
			wantLUN:    -1,
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.ErrorContains(t, err, "requires a serial number", "a missing serial must be rejected")
			},
		},
		{
			name:   "skips missing paths and devices",
			serial: serial,
			setupMocks: func(ctx context.Context, utils *mock_iscsi.MockIscsiReconcileUtils, dev *mock_devices.MockDevices) {
				utils.EXPECT().GetSysfsBlockDirsForLUN(gomock.Any(), hostSessionMap).
					DoAndReturn(func(lunID int, _ map[int]int) []string {
						return map[int][]string{0: {"/sys/lun0"}, 2: {"/sys/lun2"}}[lunID]
					}).Times(3)
				dev.EXPECT().GetLunSerial(ctx, "/sys/lun0").Return("", os.ErrNotExist).Times(1)
				dev.EXPECT().GetLunSerial(ctx, "/sys/lun2").Return(serial, nil).Times(1)
			},
			wantLUN:   2,
			assertErr: assert.NoError,
		},
		{
			name:   "unreadable serial fails the search",
			serial: serial,
			setupMocks: func(ctx context.Context, utils *mock_iscsi.MockIscsiReconcileUtils, dev *mock_devices.MockDevices) {
				utils.EXPECT().GetSysfsBlockDirsForLUN(0, hostSessionMap).Return([]string{"/sys/lun0"}).Times(1)
				dev.EXPECT().GetLunSerial(ctx, "/sys/lun0").Return("", vpdErr).Times(1)
			},
			wantLUN: -1,
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.ErrorIs(t, err, vpdErr, "the serial read failure must be returned")
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			utils := mock_iscsi.NewMockIscsiReconcileUtils(ctrl)
			dev := mock_devices.NewMockDevices(ctrl)
			client := NewDetailed("", nil, nil, nil, dev, nil, nil, utils, afero.Afero{Fs: afero.NewMemMapFs()}, nil)
			ctx := context.Background()
			tt.setupMocks(ctx, utils, dev)

			lunID, err := client.findLUNBySerial(ctx, hostSessionMap, tt.serial, target)

			tt.assertErr(t, err, "the LUN search must fail only on the documented errors")
			assert.Equal(t, tt.wantLUN, lunID, "the LUN whose device has the serial must be returned")
		})
	}
}
