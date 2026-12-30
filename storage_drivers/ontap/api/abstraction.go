// Copyright 2026 NetApp, Inc. All Rights Reserved.

package api

import (
	"context"
	"fmt"
	"runtime/debug"
	"strings"
	"time"

	. "github.com/netapp/trident/logging"
	"github.com/netapp/trident/storage_drivers/ontap/api/azgo"
	"github.com/netapp/trident/utils/errors"
)

// //////////////////////////////////////////////////////////////////////////////////////////
// /             _____________________
// /            |   <<Interface>>    |
// /            |       ONTAPI       |
// /            |____________________|
// /                ^             ^
// /     Implements |             | Implements
// /   ____________________    ____________________
// /  |  ONTAPAPIREST     |   |  ONTAPAPIZAPI     |
// /  |___________________|   |___________________|
// /  | +API: RestClient  |   | +API: *Client     |
// /  |___________________|   |___________________|
// /
// //////////////////////////////////////////////////////////////////////////////////////////

// //////////////////////////////////////////////////////////////////////////////////////////
// Drivers that offer dual support are to call ONTAP REST or ZAPI's
// via abstraction layer (ONTAPI interface)
// //////////////////////////////////////////////////////////////////////////////////////////

// //////////////////////////////////////////////////////////////////////////////////////////////////////
// Abstraction layer
// //////////////////////////////////////////////////////////////////////////////////////////////////////

const (
	failureLUNCreate  = "failure_65dc2f4b_adbe_4ed3_8b73_6c61d5eac054"
	failureLUNSetAttr = "failure_7c3a89e2_7d83_457b_9e29_bfdb082c1d8b"

	defaultConstituentsPerAggregate = 4
)

type OntapAPI interface {
	APIVersion(ctx context.Context, cached bool) (string, error)
	IsREST() bool
	SVMName() string
	IsSANOptimized() bool
	IsDisaggregated() bool

	// Terminate frees resources shared between driver instances
	Terminate()

	EmsAutosupportLog(
		ctx context.Context, driverName, appVersion string, autoSupport bool, category string,
		computerName, eventDescription string, eventID int, eventSource string, logLevel int,
	)

	ExportPolicyCreate(ctx context.Context, policy string) error
	ExportPolicyDestroy(ctx context.Context, policy string) error
	ExportPolicyExists(ctx context.Context, policyName string) (bool, error)
	ExportRuleCreate(ctx context.Context, policyName, desiredPolicyRule, nasProtocol string) error
	ExportRuleDestroy(ctx context.Context, policyName string, ruleIndex int) error
	ExportRuleList(ctx context.Context, policyName string) (map[int]string, error)

	FlexgroupCreate(ctx context.Context, volume Volume) error
	FlexgroupCreateBalanced(ctx context.Context, volume Volume) error
	FlexgroupModify(ctx context.Context, volume Volume) error
	FlexgroupExists(ctx context.Context, volumeName string) (bool, error)
	FlexgroupInfo(ctx context.Context, volumeName string) (*Volume, error)
	FlexgroupModifySnapshotDirectoryAccess(ctx context.Context, volumeName string, enable bool) error
	FlexgroupSetComment(ctx context.Context, volumeNameInternal, volumeNameExternal, comment string) error
	FlexgroupModifyUnixPermissions(
		ctx context.Context, volumeNameInternal, volumeNameExternal, unixPermissions string,
	) error
	FlexgroupMount(ctx context.Context, name, junctionPath string) error
	FlexgroupListByPrefix(ctx context.Context, prefix string) (Volumes, error)
	FlexgroupDestroy(ctx context.Context, volumeName string, force, skipRecoveryQueue bool) error
	FlexgroupSetSize(ctx context.Context, name, newSize string) error
	FlexgroupSize(ctx context.Context, volumeName string) (uint64, error)
	FlexgroupUnmount(ctx context.Context, name string, force bool) error
	FlexgroupUsedSize(ctx context.Context, volumeName string) (int, error)
	FlexgroupModifyExportPolicy(ctx context.Context, volumeName, policyName string) error
	FlexgroupSnapshotCreate(ctx context.Context, snapshotName, sourceVolume string) error
	FlexgroupSetQosPolicyGroupName(ctx context.Context, name string, qos QosPolicyGroup) error
	FlexgroupCloneSplitStart(ctx context.Context, cloneName string) error
	FlexgroupSnapshotList(ctx context.Context, sourceVolume string) (Snapshots, error)
	FlexgroupSnapshotDelete(ctx context.Context, snapshotName, sourceVolume string) error

	LunList(ctx context.Context, pattern string) (Luns, error)
	LunCreate(ctx context.Context, lun Lun) error
	LunCloneCreate(ctx context.Context, flexvol, source, lunName string, qosPolicyGroup QosPolicyGroup) error
	LunDestroy(ctx context.Context, lunPath string, skipRecoveryQueue bool) error
	LunGetFSType(ctx context.Context, lunPath string) (string, error)
	LunGetAttribute(ctx context.Context, lunPath, attributeName string) (string, error)
	LunSetAttribute(ctx context.Context, lunPath, attribute, fstype, context, luks, formatOptions, poolName string) error
	LunSetComment(ctx context.Context, lunPath, comment string) error
	LunSetQosPolicyGroup(ctx context.Context, lunPath string, qosPolicyGroup QosPolicyGroup) error
	LunGetByName(ctx context.Context, name string) (*Lun, error)
	LunExists(ctx context.Context, name string) (bool, error)
	LunRename(ctx context.Context, lunPath, newLunPath string) error
	LunMapInfo(ctx context.Context, initiatorGroupName, lunPath string) (int, error)
	EnsureLunMapped(ctx context.Context, initiatorGroupName, lunPath string) (int, error)
	LunUnmap(ctx context.Context, initiatorGroupName, lunPath string) error
	LunSize(ctx context.Context, lunPath string) (int, error)
	LunSetSize(ctx context.Context, lunPath, newSize string) (uint64, error)
	LunMapGetReportingNodes(ctx context.Context, initiatorGroupName, lunPath string) ([]string, error)
	LunMapAddReportingNode(ctx context.Context, initiatorGroupName, lunPath, nodeName string) error
	LunMapRemoveReportingNode(ctx context.Context, initiatorGroupName, lunPath, nodeName string) error
	LunListIgroupsMapped(ctx context.Context, lunPath string) ([]string, error)

	IscsiInitiatorGetDefaultAuth(ctx context.Context) (IscsiInitiatorAuth, error)
	IscsiInitiatorSetDefaultAuth(
		ctx context.Context, authType, userName, passphrase, outboundUserName,
		outboundPassphrase string,
	) error
	IscsiInterfaceGet(ctx context.Context, svm string) ([]string, error)
	IscsiNodeGetNameRequest(ctx context.Context) (string, error)

	IgroupCreate(ctx context.Context, initiatorGroupName, initiatorGroupType, osType string) error
	IgroupDestroy(ctx context.Context, initiatorGroupName string) error
	EnsureIgroupAdded(ctx context.Context, initiatorGroupName, initiator string) error
	IgroupList(ctx context.Context) ([]string, error)
	IgroupRemove(ctx context.Context, initiatorGroupName, initiator string, force bool) error
	IgroupGetByName(ctx context.Context, initiatorGroupName string) (map[string]bool, error)
	IgroupListLUNsMapped(ctx context.Context, initiatorGroupName string) ([]string, error)

	GetNodeForAggregate(ctx context.Context, aggregate string) (*Node, error)

	GetSVMAggregateAttributes(ctx context.Context) (map[string]string, error)
	GetSVMAggregateNames(ctx context.Context) ([]string, error)
	GetSVMAggregateSpace(ctx context.Context, aggregate string) ([]SVMAggregateSpace, error)
	GetSVMPeers(ctx context.Context) ([]string, error)

	GetSVMUUID() string
	GetSVMState(ctx context.Context) (string, error)

	QtreeExists(ctx context.Context, name, volumePattern string) (bool, string, error)
	QtreeCreate(
		ctx context.Context, name, volumeName, unixPermissions, exportPolicy, securityStyle, qosPolicy string,
	) error
	QtreeDestroyAsync(ctx context.Context, path string, force bool) error
	QtreeRename(ctx context.Context, path, newPath string) error
	QtreeModifyExportPolicy(ctx context.Context, name, volumeName, newExportPolicyName string) error
	QtreeCount(ctx context.Context, volumeName string) (int, error)
	QtreeListByPrefix(ctx context.Context, prefix, volumePrefix string) (Qtrees, error)
	QtreeGetByName(ctx context.Context, name, volumePrefix string) (*Qtree, error)

	QuotaEntryList(ctx context.Context, volumeName string) (QuotaEntries, error)
	QuotaOff(ctx context.Context, volumeName string) error
	QuotaOn(ctx context.Context, volumeName string) error
	QuotaResize(ctx context.Context, volumeName string) error
	QuotaStatus(ctx context.Context, volumeName string) (string, error)
	QuotaSetEntry(ctx context.Context, qtreeName, volumeName, quotaType, diskLimit string) error
	QuotaGetEntry(ctx context.Context, volumeName, qtreeName, quotaType string) (*QuotaEntry, error)

	GetSLMDataLifs(ctx context.Context, ips, reportingNodeNames []string) ([]string, error)
	NetInterfaceGetDataLIFs(ctx context.Context, protocol string) (DataLIFs, error)
	NetFcpInterfaceGetDataLIFs(ctx context.Context, protocol string) ([]string, error)
	NodeListSerialNumbers(ctx context.Context) ([]string, error)

	SnapshotRestoreVolume(ctx context.Context, snapshotName, sourceVolume string) error
	SnapshotRestoreFlexgroup(ctx context.Context, snapshotName, sourceVolume string) error

	FcpInterfaceGet(ctx context.Context, svm string) ([]string, error)
	FcpNodeGetNameRequest(ctx context.Context) (string, error)

	SnapmirrorCreate(
		ctx context.Context, localInternalVolumeName, localSVMName, remoteFlexvolName, remoteSVMName,
		replicationPolicy, replicationSchedule string,
	) error
	SnapmirrorResync(
		ctx context.Context, localInternalVolumeName, localSVMName, remoteFlexvolName,
		remoteSVMName string,
	) error
	SnapmirrorDelete(
		ctx context.Context, localInternalVolumeName, localSVMName, remoteFlexvolName,
		remoteSVMName string,
	) error
	SnapmirrorGet(
		ctx context.Context, localInternalVolumeName, localSVMName, remoteFlexvolName,
		remoteSVMName string,
	) (*Snapmirror, error)
	SnapmirrorInitialize(
		ctx context.Context, localInternalVolumeName, localSVMName, remoteFlexvolName, remoteSVMName string,
	) error
	SnapmirrorPolicyGet(ctx context.Context, replicationPolicy string) (*SnapmirrorPolicy, error)
	SnapmirrorQuiesce(
		ctx context.Context, localInternalVolumeName, localSVMName, remoteFlexvolName, remoteSVMName string,
	) error
	SnapmirrorAbort(
		ctx context.Context, localInternalVolumeName, localSVMName, remoteFlexvolName, remoteSVMName string,
	) error
	SnapmirrorBreak(
		ctx context.Context, localInternalVolumeName, localSVMName, remoteFlexvolName, remoteSVMName,
		snapshotName string,
	) error

	JobScheduleExists(ctx context.Context, replicationSchedule string) (bool, error)
	JobGet(ctx context.Context, jobID string) (*Job, error)
	SupportsFeature(ctx context.Context, feature Feature) bool
	ValidateAPIVersion(ctx context.Context) error
	SnapmirrorDeleteViaDestination(ctx context.Context, localInternalVolumeName, localSVMName string) error
	SnapmirrorRelease(ctx context.Context, localInternalVolumeName, localSVMName string) error
	IsSVMDRCapable(ctx context.Context) (bool, error)
	SnapmirrorUpdate(ctx context.Context, localInternalVolumeName, snapshotName string) error

	VolumeCloneCreate(ctx context.Context, cloneName, sourceName, snapshot string, async bool) error
	VolumeCloneSplitStart(ctx context.Context, cloneName string) error

	// VolumeCreate creates a volume and returns the UUID the backend assigned to it, which is empty
	// when the backend does not report one (for example on the ZAPI path).
	VolumeCreate(ctx context.Context, volume Volume) (string, error)
	VolumeCreateBalanced(ctx context.Context, volume Volume) (string, error)
	VolumeModify(ctx context.Context, volume Volume) error
	// VolumeDestroy keeps both flags in the shared abstraction because ZAPI and REST expose
	// delete semantics differently. ZAPI consumes force directly and may need a follow-up
	// recovery-queue purge when skipRecoveryQueue is true. REST only exposes one delete flag at
	// the transport layer, so the REST adapter maps skipRecoveryQueue onto that flag while keeping
	// this caller-facing signature stable.
	VolumeDestroy(ctx context.Context, volumeName string, force, skipRecoveryQueue bool) error
	// VolumeDestroyByUUID deletes the volume identified by volumeUUID. Deleting by UUID avoids the
	// name index, which ONTAP updates asynchronously and which can therefore report a newly created
	// volume as missing. It returns a NotFoundError once the UUID no longer resolves, and an
	// UnsupportedError when the caller must fall back to deleting by name (no UUID provided, or
	// the ZAPI path which cannot delete by UUID).
	VolumeDestroyByUUID(ctx context.Context, volumeUUID, volumeName string, force, skipRecoveryQueue bool) error
	VolumeMove(
		ctx context.Context, volumeName, destinationAggregateName string, dryRun bool,
	) (string, error)
	// The volume modify calls below accept an optional volumeUUID. When provided, REST addresses the volume
	// by UUID rather than name, which avoids ONTAP's lagging name index right after a volume rename.
	VolumeModifySnapshotDirectoryAccess(ctx context.Context, name, volumeUUID string, enable bool) error
	VolumeExists(ctx context.Context, volumeName string) (bool, error)
	VolumeInfo(ctx context.Context, volumeName string) (*Volume, error)
	VolumeListByPrefix(ctx context.Context, prefix string) (Volumes, error)
	VolumeListBySnapshotParent(ctx context.Context, snapshotName, sourceVolume string) (VolumeNameList, error)
	VolumeModifyExportPolicy(ctx context.Context, volumeName, volumeUUID, policyName string) error
	VolumeModifyUnixPermissions(
		ctx context.Context, volumeNameInternal, volumeNameExternal, volumeUUID, unixPermissions string,
	) error
	VolumeMount(ctx context.Context, name, junctionPath string) error
	VolumeListByAttrs(ctx context.Context, volumeAttrs *Volume) (Volumes, error)
	VolumeRename(ctx context.Context, originalName, newName string) error
	VolumeSetComment(ctx context.Context, volumeNameInternal, volumeNameExternal, volumeUUID, comment string) error
	VolumeSetQosPolicyGroupName(ctx context.Context, name string, qos QosPolicyGroup) error
	VolumeSetAutosizePolicy(ctx context.Context, volumeName, volumeUUID string, autosizePolicy VolumeAutosizePolicy) error
	VolumeSetSize(ctx context.Context, name, newSize string) error
	VolumeSize(ctx context.Context, volumeName string) (uint64, error)
	VolumeUsedSize(ctx context.Context, volumeName string) (int, error)
	VolumeSnapshotCreate(ctx context.Context, snapshotName, sourceVolume string) error
	VolumeSnapshotInfo(ctx context.Context, snapshotName, sourceVolume string) (Snapshot, error)
	VolumeSnapshotList(ctx context.Context, sourceVolume string) (Snapshots, error)
	VolumeSnapshotDelete(ctx context.Context, snapshotName, sourceVolume string) error
	VolumeSnapshotDeleteWithRetry(
		ctx context.Context, snapshot, volume string, maxRetries int, timeout time.Duration,
	) error
	VolumeWaitForStates(
		ctx context.Context, volumeName string, desiredStates, abortStates []string,
		maxElapsedTime time.Duration,
	) (string, error)
	VolumeRecoveryQueuePurge(ctx context.Context, recoveryQueueVolumeName string) error
	VolumeRecoveryQueueGetName(ctx context.Context, name string) (string, error)
	SMBShareCreate(ctx context.Context, shareName, path string) error
	SMBShareExists(ctx context.Context, shareName string) (bool, error)
	SMBShareDestroy(ctx context.Context, shareName string) error
	SMBShareAccessControlCreate(ctx context.Context, shareName string, smbShareACL map[string]string) error
	SMBShareAccessControlDelete(ctx context.Context, shareName string, smbShareACL map[string]string) error

	TieringPolicyValue(ctx context.Context) string

	NVMeNamespaceCreate(ctx context.Context, ns NVMeNamespace) error
	NVMeNamespaceCloneCreate(ctx context.Context, clonePath, sourcePath string) error
	NVMeNamespaceRestoreFromClone(ctx context.Context, nsUUID, sourcePath string) error
	NVMeNamespaceSetSize(ctx context.Context, nsUUID string, newSize int64) error
	NVMeNamespaceSetComment(ctx context.Context, name, comment string) error
	NVMeNamespaceSetQosPolicyGroup(ctx context.Context, name string, qosPolicyGroup QosPolicyGroup) error
	NVMeNamespaceRename(ctx context.Context, nsUUID, newName string) error
	NVMeNamespaceExists(ctx context.Context, name string) (bool, error)
	NVMeNamespaceGetByName(ctx context.Context, name string) (*NVMeNamespace, error)
	NVMeNamespaceList(ctx context.Context, pattern string) (NVMeNamespaces, error)
	NVMeNamespaceGetSize(ctx context.Context, namespacePath string) (int, error)
	NVMeNamespaceDelete(ctx context.Context, namespacePath string, skipRecoveryQueue bool) error
	NVMeSubsystemCreate(ctx context.Context, subsystemName, comment string) (*NVMeSubsystem, error)
	NVMeSubsystemDelete(ctx context.Context, subsysUUID string) error
	NVMeSubsystemGetByName(ctx context.Context, subsysName string) (*NVMeSubsystem, error)
	NVMeSubsystemList(ctx context.Context, pattern string) ([]NVMeSubsystem, error)
	NVMeSubsystemAddNamespace(ctx context.Context, subsystemUUID, nsUUID string) error
	NVMeSubsystemRemoveNamespace(ctx context.Context, subsysUUID, nsUUID string) error
	NVMeAddHostToSubsystem(ctx context.Context, hostNQN, subsUUID string) error
	NVMeRemoveHostFromSubsystem(ctx context.Context, hostNQN, subsUUID string) error
	NVMeSubsystemGetNamespaceCount(ctx context.Context, subsysUUID string) (int64, error)
	NVMeIsNamespaceMapped(ctx context.Context, subsysUUID, nsUUID string) (bool, error)
	NVMeEnsureNamespaceMapped(ctx context.Context, subsystemUUID, nsUUID string) error
	NVMeGetNamespaceUUIDsForSubsystem(ctx context.Context, subsysUUID string) ([]string, error)
	NVMeGetSubsystemsForNamespace(ctx context.Context, namespaceUUID string) ([]NVMeSubsystem, error)
	NVMeGetHostsOfSubsystem(ctx context.Context, subsUUID string) ([]*NvmeSubsystemHost, error)

	StorageUnitExists(ctx context.Context, suName string) (bool, error)
	StorageUnitSnapshotCreate(ctx context.Context, snapshotName, suName string) error
	StorageUnitSnapshotInfo(ctx context.Context, snapshotName, suName string) (*Snapshot, error)
	StorageUnitSnapshotList(ctx context.Context, suName string) (*Snapshots, error)
	StorageUnitSnapshotRestore(ctx context.Context, snapshotName, suName string) error
	StorageUnitSnapshotDelete(ctx context.Context, snapshotName, suName string) error
	StorageUnitCloneCreate(ctx context.Context, cloneName, sourceName, snapshot string) error
	StorageUnitCloneSplitStart(ctx context.Context, cloneName string) error
	StorageUnitListBySnapshotParent(ctx context.Context, snapshotName, sourceSU string) (VolumeNameList, error)

	ConsistencyGroupSnapshot(ctx context.Context, snapshotName string, volumes []string) error
}

type AggregateSpace interface {
	Size() int64
	Used() int64
	Footprint() int64
}

type SVMAggregateSpace struct {
	size      int64
	used      int64
	footprint int64
}

func NewSVMAggregateSpace(size, used, footprint int64) SVMAggregateSpace {
	return SVMAggregateSpace{
		size:      size,
		used:      used,
		footprint: footprint,
	}
}

func (o SVMAggregateSpace) Size() int64 {
	return o.size
}

func (o SVMAggregateSpace) Used() int64 {
	return o.used
}

func (o SVMAggregateSpace) Footprint() int64 {
	return o.footprint
}

type Response interface {
	APIName() string
	Client() string
	Name() string
	Version() string
	Status() string
	Reason() string
	Errno() string
}

type APIResponse struct {
	apiName string
	status  string
	reason  string
	errno   string
}

// NewAPIResponse factory method to create a new instance of an APIResponse
func NewAPIResponse(status, reason, errno string) *APIResponse {
	result := &APIResponse{
		status: status,
		reason: reason,
		errno:  errno,
	}
	return result
}

func (o APIResponse) APIName() string {
	return o.apiName
}

func (o APIResponse) Status() string {
	return o.status
}

func (o APIResponse) Reason() string {
	return o.reason
}

func (o APIResponse) Errno() string {
	return o.errno
}

// GetError inspects the supplied *APIResponse and error parameters to determine if an error occurred
func GetError(ctx context.Context, response *APIResponse, errorIn error) (errorOut error) {
	defer func() {
		if r := recover(); r != nil {
			Logc(ctx).Errorf("Panic in ontap#GetError. %v\nStack Trace: %v", response, string(debug.Stack()))
			errorOut = azgo.ZapiError{}
		}
	}()

	if errorIn != nil {
		errorOut = errorIn
		return errorOut
	}

	if response == nil {
		errorOut = errors.New("API error: nil response")
		return errorOut
	}

	responseStatus := response.Status()
	if strings.EqualFold(responseStatus, "passed") {
		errorOut = nil
		return errorOut
	}

	errorOut = fmt.Errorf("API error: %v", response)
	return errorOut
}
