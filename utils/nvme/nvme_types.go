// Copyright 2023 NetApp, Inc. All Rights Reserved.

package nvme

import (
	"context"
	"time"

	"github.com/spf13/afero"

	"github.com/netapp/trident/utils/devices"
	"github.com/netapp/trident/utils/exec"
	"github.com/netapp/trident/utils/filesystem"
	"github.com/netapp/trident/utils/models"
	"github.com/netapp/trident/utils/mount"
)

//go:generate mockgen -destination=../../mocks/mock_utils/nvme/mock_nvme_utils.go github.com/netapp/trident/utils/nvme NVMeInterface

// TransportAddressEqualTo is a part of Path.Address string. It is used to extract IP address.
const TransportAddressEqualTo = "traddr="

// PathStateLive is the value the kernel reports in a path's state file while that path is able
// to carry I/O. Any other value means the path exists but is not usable.
const PathStateLive = "live"

// The remaining values are the other states the kernel reports in a path's state file. A path in any
// of them is not able to carry I/O.
const (
	// PathStateNew is a controller that has been allocated but has not finished connecting.
	PathStateNew = "new"
	// PathStateConnecting is a controller that is establishing, or re-establishing, its connection. With
	// `ctrl-loss-tmo -1` the kernel keeps retrying it for as long as the controller exists.
	PathStateConnecting = "connecting"
	// PathStateResetting is a controller that is being reset and reconnected by the kernel.
	PathStateResetting = "resetting"
	// PathStateDeleting is a controller that is being removed.
	PathStateDeleting = "deleting"
	// PathStateDeletingNoIO is a controller that is being removed and has already stopped serving I/O.
	PathStateDeletingNoIO = "deleting (no IO)"
	// PathStateDead is a controller that failed and will not be recovered by the kernel.
	PathStateDead = "dead"
)

// NVMeListCmdTimeoutInSeconds is the default timeout supplied to NVMe cli command.
const NVMeListCmdTimeoutInSeconds = 10

// NVMeConnectTimeoutInSeconds bounds `nvme connect`. A connect to a data LIF that is up takes well under a
// second, so this only matters when the LIF is down or unreachable.
const NVMeConnectTimeoutInSeconds = 30

// NVMeDisconnectTimeoutInSeconds bounds every `nvme disconnect`, whether it removes a whole subsystem
// or a single path. Callers hold the subsystem lock and some also hold the session lock or run on the
// self-healing timer, so a disconnect that never returns must not be able to stall the work behind it.
const NVMeDisconnectTimeoutInSeconds = 10

type NVMeDevices struct {
	Devices []NVMeDevice `json:"ONTAPdevices"`
}

// NVMeDevice represents the NVMe device structure present in the cli json output of `nvme netapp ontapdevices`
//
//	 "ONTAPdevices":[
//	  {
//	    "Device":"/dev/nvme0n1",
//	    "Vserver":"nvme_svm0",
//	    "Namespace_Path":"/vol/trident_pvc_402e841e_d6ca_424e_be0b_07d412bf7fdf/namespace0",
//	    "NSID":1,
//	    "UUID":"1055d699-7f4f-4195-a573-5a433b8eb4bc",
//	    "Size":"31.46MB",
//	    "LBA_Data_Size":4096,
//	    "Namespace_Size":7680
//	  }
//	]
type NVMeDevice struct {
	Device        string `json:"Device"`
	NamespacePath string `json:"Namespace_Path"`
	NSID          int    `json:"NSID"`
	UUID          string `json:"UUID"`
	Size          string `json:"Size"`
	NamespaceSize int64  `json:"Namespace_Size"`
	command       exec.Command
}

type Path struct {
	Name      string `json:"Name"`
	Transport string `json:"Transport"`
	Address   string `json:"Address"`
	State     string `json:"State"`
}

// NVMeSubsystem represents the NVMe subsystem structure present in the cli json output of `nvme list-subsys`.
// Paths represent all the sessions present for that subsystem.
// "Subsystems":[
//
//	  {
//	    "Name":"nvme-subsys0",
//	    "NQN":"nqn.1992-08.com.netapp:sn.d65e8c1addb211ed9257005056b32ae5:subsystem.scspa2826047001-02d067a5-a376-4cc1-bcd7-093ed58afe70",
//	    "Paths":[
//	      {
//	        "Name":"nvme0",
//	        "Transport":"tcp",
//	        "Address":"traddr=10.193.96.225,trsvcid=4420",
//	        "State":"live"
//	      },
//	      {
//	        "Name":"nvme1",
//	        "Transport":"tcp",
//	        "Address":"traddr=10.193.96.226,trsvcid=4420",
//	        "State":"live"
//	      }
//	    ]
//	  }
//	]
type NVMeSubsystem struct {
	Name    string `json:"Name"`
	NQN     string `json:"NQN"`
	Paths   []Path `json:"Paths"`
	osFs    afero.Fs
	command exec.Command
}

type Subsystems struct {
	Subsystems []NVMeSubsystem `json:"Subsystems"`
}

// NVMeOperation is a data structure for NVMe self-healing operations.
type NVMeOperation int8

const (
	NoOp NVMeOperation = iota
	ConnectOp
)

// NVMeSessionData contains all the information related to any NVMe session. It has the subsystem information, the
// corresponding backend target IPs (dataLIFs for ONTAP), last access time and remediation. Last access time is used
// in self-healing so that newer sessions will get prioritised.
// In the future, we can add DH-HMAC-CHAP to this structure once we start supporting CHAP for NVMe. Also, if we realise
// at any point that we have a namespace missing use case to handle, we need to store that too in this structure.
type NVMeSessionData struct {
	Subsystem  NVMeSubsystem
	Namespaces map[string]bool
	// namespaceTargetIPs records the target IPs each published namespace was published with.
	// NVMeTargetIPs is a subsystem-wide set, so removing a namespace may only drop the IPs that
	// no remaining namespace still claims.
	namespaceTargetIPs map[string][]string
	NVMeTargetIPs      []string
	LastAccessTime     time.Time
	Remediation        NVMeOperation
}

// NVMeSessions is a map of subsystem NQN and NVMeSessionData used for tracking self-healing information.
type NVMeSessions struct {
	Info map[string]*NVMeSessionData
}

type NVMeSubsystemInterface interface {
	MissingNetworkPaths(targetIPs []string) []string
	Connect(ctx context.Context, nvmeTargetIps []string, connectOnly bool) error
	Disconnect(ctx context.Context) error
	DisconnectIfNoLivePath(ctx context.Context) error
	HasNamespacesOtherThan(ctx context.Context, nsUUID string) (bool, error)
	IsNetworkPathPresent(ip string) bool
	ConnectSubsystemToHost(ctx context.Context, IP string) error
	DisconnectSubsystemFromHost(ctx context.Context) error
	DisconnectPathFromHost(ctx context.Context, path Path) error
	GetNamespaceCountForSubsDevice(ctx context.Context) (int, error)
	GetNVMeDevice(ctx context.Context, nsUUID string) (*NVMeDevice, error)
	GetNVMeDeviceAt(ctx context.Context, nsUUID string) (*NVMeDevice, error)
}

type NVMeDeviceInterface interface {
	GetPath() string
	FlushDevice(ctx context.Context, ignoreErrors, force bool) error
	IsNil() bool
	FlushNVMeDevice(ctx context.Context) error
}

// NVMeHandler implements the NVMeInterface. It acts as a layer to invoke all the NVMe related
// operations on the k8s node. This struct is currently empty as we don't need to store any
// node or NVMe related information yet.
type NVMeHandler struct {
	command       exec.Command
	devicesClient devices.Devices
	mountClient   mount.Mount
	fsClient      filesystem.Filesystem
	osFs          afero.Fs
}

type NVMeInterface interface {
	NVMeActiveOnHost(ctx context.Context) (bool, error)
	GetHostNqn(ctx context.Context) (string, error)
	NewNVMeSubsystem(ctx context.Context, subsNqn string) NVMeSubsystemInterface
	DisconnectSubsystemIfNoLivePath(ctx context.Context, subsNqn string) error
	AddPublishedNVMeSession(pubSessions *NVMeSessions, publishInfo *models.VolumePublishInfo)
	RemovePublishedNVMeSession(pubSessions *NVMeSessions, subNQN, nsUUID string) bool
	PopulateCurrentNVMeSessions(ctx context.Context, currSessions *NVMeSessions) error
	InspectNVMeSessions(ctx context.Context, pubSessions, currSessions *NVMeSessions) []NVMeSubsystem
	RectifyNVMeSession(ctx context.Context, subsystemToFix NVMeSubsystem, pubSessions *NVMeSessions)
	AttachNVMeVolume(
		ctx context.Context, publishInfo *models.VolumePublishInfo,
	) error
	AttachNVMeVolumeRetry(
		ctx context.Context, publishInfo *models.VolumePublishInfo, timeout time.Duration,
	) error
	GetNVMeSubsystem(ctx context.Context, nqn string) (*NVMeSubsystem, error)
	EnsureVolumeFormattedAndMounted(
		ctx context.Context, name string, mountPoint string, publishInfo *models.VolumePublishInfo, luksFormatted bool,
		safeToFsFormat bool,
	) error
	EnsureCryptsetupFormattedAndMappedOnHost(
		ctx context.Context, name string, publishInfo *models.VolumePublishInfo, secrets map[string]string,
	) (bool, bool, error)
}
