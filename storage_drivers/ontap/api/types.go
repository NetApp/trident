// Copyright 2026 NetApp, Inc. All Rights Reserved.

package api

import "time"

//go:generate mockgen -destination=../../../mocks/mock_storage_drivers/mock_ontap/mock_api.go github.com/netapp/trident/storage_drivers/ontap/api OntapAPI,AggregateSpace,Response

type Feature string

// Define new version-specific feature constants here
const (
	MinimumONTAPIVersion      Feature = "MINIMUM_ONTAPI_VERSION"
	NetAppFlexGroups          Feature = "NETAPP_FLEXGROUPS"
	NetAppFlexGroupsClone     Feature = "NETAPP_FLEXGROUPS_CLONE_ONTAPI_MINIMUM"
	NetAppFabricPoolFlexVol   Feature = "NETAPP_FABRICPOOL_FLEXVOL"
	NetAppFabricPoolFlexGroup Feature = "NETAPP_FABRICPOOL_FLEXGROUP"
	LunGeometrySkip           Feature = "LUN_GEOMETRY_SKIP"
	FabricPoolForSVMDR        Feature = "FABRICPOOL_FOR_SVMDR"
	QosPolicies               Feature = "QOS_POLICIES"
	LIFServices               Feature = "LIF_SERVICES"
	NVMeProtocol              Feature = "NVME_PROTOCOL"
	BalancedPlacement         Feature = "BALANCED_PLACEMENT"
	SkipRecoveryQueue         Feature = "SKIP_RECOVERY_QUEUE"
)

// ONTAP FlexVol autosize.mode values.
const (
	VolumeAutosizeModeOff        = "off"
	VolumeAutosizeModeGrow       = "grow"
	VolumeAutosizeModeGrowShrink = "grow_shrink"
)

// ONTAP requires a shrink threshold between 1 and 99 for autosize requests. Trident does not
// configure shrink mode, so use the minimum supported value for this required but unused field.
const volumeAutosizeShrinkThresholdPercent = 1

// VolumeAutosizePolicy is the writable FlexVol autosize policy.
type VolumeAutosizePolicy struct {
	Mode                 string
	GrowThresholdPercent int
	MaximumSizeBytes     uint64
}

type Volume struct {
	AccessType        string
	Aggregates        []string
	AutosizePolicy    *VolumeAutosizePolicy
	AutosizeMode      string
	Comment           string
	Encrypt           *bool
	ExportPolicy      string
	JunctionPath      string
	Name              string
	Qos               QosPolicyGroup
	SecurityStyle     string
	Size              string
	SnapshotDir       *bool
	SnapshotPolicy    string
	SnapshotReserve   int
	SnapshotSpaceUsed int
	SpaceReserve      string
	State             string
	TieringPolicy     string
	UnixPermissions   string
	UnixGroupID       string
	UUID              string
	DPVolume          bool
}

type (
	Volumes        []*Volume
	VolumeNameList []string
)

type Node struct {
	Name string
	UUID string
}

type JobState string

const (
	JobStateSuccess JobState = "success"
	JobStateFailure JobState = "failure"
	JobStateRunning JobState = "running"
)

type Job struct {
	State     JobState
	Error     string
	Message   string
	StartTime *time.Time
	EndTime   *time.Time
}

type Snapshot struct {
	CreateTime string
	Name       string
}

type Snapshots []Snapshot

type Lun struct {
	Comment        string
	CreateTime     string
	Enabled        bool
	LunMaps        []LunMap
	Name           string
	Qos            QosPolicyGroup
	Size           string
	Mapped         bool
	UUID           string
	SerialNumber   string
	State          string
	VolumeName     string
	OsType         string
	SpaceReserved  *bool
	SpaceAllocated *bool
}

type LunMap struct {
	IgroupName string
	LunID      int
}

type Luns []Lun

type IscsiInitiatorAuth struct {
	SVMName                string
	ChapUser               string
	ChapPassphrase         string
	ChapOutboundUser       string
	ChapOutboundPassphrase string
	Initiator              string
	AuthType               string
}

type Qtree struct {
	ExportPolicy    string
	Name            string
	UnixPermissions string
	SecurityStyle   string
	Volume          string
	Vserver         string
}

type (
	Qtrees        []*Qtree
	QtreeNameList []string
)

type QuotaEntry struct {
	Target         string
	DiskLimitBytes int64
}
type QuotaEntries []*QuotaEntry

const (
	SnapmirrorPolicyRuleAll = "all_source_snapshots"
)

type SnapmirrorState string

const (
	SnapmirrorStateUninitialized = SnapmirrorState("uninitialized")
	SnapmirrorStateSnapmirrored  = SnapmirrorState("snapmirrored")
	SnapmirrorStateBrokenOffZapi = SnapmirrorState("broken-off")
	SnapmirrorStateBrokenOffRest = SnapmirrorState("broken_off")
	SnapmirrorStateSynchronizing = SnapmirrorState("synchronizing")
	SnapmirrorStateInSync        = SnapmirrorState("in_sync")
)

func (s SnapmirrorState) IsUninitialized() bool {
	return s == SnapmirrorStateUninitialized
}

type SnapmirrorStatus string

const (
	SnapmirrorStatusIdle         = SnapmirrorStatus("idle")
	SnapmirrorStatusAborting     = SnapmirrorStatus("aborting")
	SnapmirrorStatusBreaking     = SnapmirrorStatus("breaking")
	SnapmirrorStatusQuiescing    = SnapmirrorStatus("quiescing")
	SnapmirrorStatusTransferring = SnapmirrorStatus("transferring")
	SnapmirrorStatusFinalizing   = SnapmirrorStatus("finalizing")
	// Snapmirror transfer status for REST
	SnapmirrorStatusAborted     = SnapmirrorStatus("aborted")
	SnapmirrorStatusFailed      = SnapmirrorStatus("failed")
	SnapmirrorStatusHardAborted = SnapmirrorStatus("hard_aborted")
	SnapmirrorStatusQueued      = SnapmirrorStatus("queued")
	SnapmirrorStatusSuccess     = SnapmirrorStatus("success")
)

func (s SnapmirrorStatus) IsAborting() bool {
	return s == SnapmirrorStatusAborting
}

func (s SnapmirrorStatus) IsIdle() bool {
	return s == SnapmirrorStatusIdle
}

func (s SnapmirrorStatus) IsBreaking() bool {
	return s == SnapmirrorStatusBreaking
}

func (s SnapmirrorStatus) IsTransferring() bool {
	return s == SnapmirrorStatusTransferring
}

type Snapmirror struct {
	State               SnapmirrorState
	RelationshipStatus  SnapmirrorStatus
	LastTransferType    string
	IsHealthy           bool
	UnhealthyReason     string
	ReplicationPolicy   string
	ReplicationSchedule string
	EndTransferTime     *time.Time
}

type SnapmirrorPolicyType string

const (
	SnapmirrorPolicyZAPITypeSync  = SnapmirrorPolicyType("sync_mirror")
	SnapmirrorPolicyZAPITypeAsync = SnapmirrorPolicyType("async_mirror")
	SnapmirrorPolicyRESTTypeSync  = SnapmirrorPolicyType("sync")
	SnapmirrorPolicyRESTTypeAsync = SnapmirrorPolicyType("async")
)

type SnapmirrorPolicy struct {
	Type             SnapmirrorPolicyType
	CopyAllSnapshots bool
}

func (s SnapmirrorPolicyType) IsSnapmirrorPolicyTypeSync() bool {
	return (s == SnapmirrorPolicyZAPITypeSync || s == SnapmirrorPolicyRESTTypeSync)
}

func (s SnapmirrorPolicyType) IsSnapmirrorPolicyTypeAsync() bool {
	return (s == SnapmirrorPolicyZAPITypeAsync || s == SnapmirrorPolicyRESTTypeAsync)
}

type NVMeNamespaces []*NVMeNamespace

type NVMeNamespace struct {
	UUID       string
	Name       string
	OsType     string
	VolumeName string
	Size       string
	BlockSize  int
	State      string
	Comment    string
	CreateTime string
	QosPolicy  QosPolicyGroup
}

type NVMeSubsystem struct {
	Name string
	UUID string
	NQN  string
}

type NVMeSubsystemMap struct {
	SubsystemUUID string
	NamespaceUUID string
	SubsystemName string
}

// NVMeSubsystemHost represents a host (initiator) connected to an NVMe subsystem
type NvmeSubsystemHost struct {
	NQN string
}

type DataLIFState string

const (
	DataLIFStateUp   DataLIFState = "up"
	DataLIFStateDown DataLIFState = "down"
)

type DataLIF struct {
	Address string
	State   DataLIFState
}

type DataLIFs []DataLIF

// Up returns only the DataLIF elements that are
// in the DataLIFStateUp state.
func (d DataLIFs) Up() DataLIFs {
	up := make(DataLIFs, 0, len(d))
	for _, l := range d {
		if l.State == DataLIFStateUp {
			up = append(up, l)
		}
	}
	return up
}

func (d DataLIFs) Down() DataLIFs {
	down := make(DataLIFs, 0, len(d))
	for _, l := range d {
		if l.State == DataLIFStateDown {
			down = append(down, l)
		}
	}
	return down
}

// Addresses returns a slice of addresses in DataLIFs.
// Callers should check if a filter should first be used
// before calling and consuming the result.
func (d DataLIFs) Addresses() []string {
	addresses := make([]string, 0, len(d))
	for _, l := range d {
		addresses = append(addresses, l.Address)
	}
	return addresses
}
