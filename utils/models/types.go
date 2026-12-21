// Copyright 2026 NetApp, Inc. All Rights Reserved.

package models

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/brunoga/deep"

	"github.com/netapp/trident/config"
	"github.com/netapp/trident/internal/crypto"
	. "github.com/netapp/trident/logging"
	"github.com/netapp/trident/pkg/collection"
	"github.com/netapp/trident/pkg/convert"
	"github.com/netapp/trident/pkg/network"
	"github.com/netapp/trident/utils/errors"
)

type VolumeAccessInfo struct {
	IscsiAccessInfo
	NVMeAccessInfo
	NfsAccessInfo
	SMBAccessInfo
	FCPAccessInfo
	SharedTarget          bool              `json:"sharedTarget,omitempty"`
	MountOptions          string            `json:"mountOptions,omitempty"`
	FormatOptions         string            `json:"formatOptions,omitempty"`
	PublishEnforcement    bool              `json:"publishEnforcement,omitempty"`
	ReadOnly              bool              `json:"readOnly,omitempty"`
	AccessMode            int32             `json:"-"` // The access modes defined by CSI. Deprecated in v26.10; fully remove in v27.10.
	ProvisionerAccessMode config.AccessMode `json:"provisionerAccessMode,omitempty"`
}

func (v *VolumeAccessInfo) DeepCopyInto(out *VolumeAccessInfo) {
	if v == nil {
		return
	}
	*out = *deep.MustCopy(v)
}

func (v *VolumeAccessInfo) DeepCopy() *VolumeAccessInfo {
	return deep.MustCopy(v)
}

func (v *VolumeAccessInfo) SmartCopy() interface{} {
	return deep.MustCopy(v)
}

type VolumeMoveState string

func (v VolumeMoveState) String() string {
	return string(v)
}

const (
	VolumeMoveStatePending             VolumeMoveState = "Pending"
	VolumeMoveStateControllerStaging   VolumeMoveState = "ControllerStaging"
	VolumeMoveStateNodeStaging         VolumeMoveState = "NodeStaging"
	VolumeMoveStateMoving              VolumeMoveState = "Moving"
	VolumeMoveStateControllerUnstaging VolumeMoveState = "ControllerUnstaging"
	VolumeMoveStateNodeUnstaging       VolumeMoveState = "NodeUnstaging"
	VolumeMoveStateSucceeded           VolumeMoveState = "Succeeded"
	VolumeMoveStateFailed              VolumeMoveState = "Failed"
)

func (v VolumeMoveState) IsEmpty() bool               { return v == "" }
func (v VolumeMoveState) IsPending() bool             { return v == VolumeMoveStatePending }
func (v VolumeMoveState) IsControllerStaging() bool   { return v == VolumeMoveStateControllerStaging }
func (v VolumeMoveState) IsNodeStaging() bool         { return v == VolumeMoveStateNodeStaging }
func (v VolumeMoveState) IsMoving() bool              { return v == VolumeMoveStateMoving }
func (v VolumeMoveState) IsControllerUnstaging() bool { return v == VolumeMoveStateControllerUnstaging }
func (v VolumeMoveState) IsNodeUnstaging() bool       { return v == VolumeMoveStateNodeUnstaging }
func (v VolumeMoveState) IsFailed() bool              { return v == VolumeMoveStateFailed }
func (v VolumeMoveState) IsSucceeded() bool           { return v == VolumeMoveStateSucceeded }
func (v VolumeMoveState) IsTerminal() bool            { return v.IsSucceeded() || v.IsFailed() }

func (v VolumeMoveState) IsActive() bool {
	if v == "" {
		return false
	}
	switch v {
	case VolumeMoveStatePending,
		VolumeMoveStateControllerStaging,
		VolumeMoveStateNodeStaging,
		VolumeMoveStateMoving,
		VolumeMoveStateControllerUnstaging,
		VolumeMoveStateNodeUnstaging:
		return true
	case VolumeMoveStateSucceeded, VolumeMoveStateFailed:
		return false
	default:
		return false
	}
}

func (v VolumeMoveState) HasMoved() bool {
	if v == "" {
		return false
	}
	switch v {
	case VolumeMoveStatePending,
		VolumeMoveStateControllerStaging,
		VolumeMoveStateNodeStaging,
		VolumeMoveStateMoving:
		return false
	}
	return true
}

type VolumeMoveAttachmentState string

func (v VolumeMoveAttachmentState) String() string {
	return string(v)
}

const (
	VolumeMoveAttachmentStatePending  VolumeMoveAttachmentState = "Pending"
	VolumeMoveAttachmentStateBridged  VolumeMoveAttachmentState = "Bridged"
	VolumeMoveAttachmentStateMigrated VolumeMoveAttachmentState = "Migrated"
	VolumeMoveAttachmentStateDetached VolumeMoveAttachmentState = "Detached"
	VolumeMoveAttachmentStateCleaned  VolumeMoveAttachmentState = "Cleaned"
	VolumeMoveAttachmentStateFailed   VolumeMoveAttachmentState = "Failed"
)

type VolumeMoveInfo struct {
	// State is the current VolumeMoveState.
	State VolumeMoveState `json:"moveState,omitempty"`
	// VolumeName is the name of the Trident volume being moved.
	VolumeName string `json:"volumeName,omitempty"`
	// SourcePool is an opaque storage pool identifier from which the volume is being moved (backend-specific).
	SourcePool string `json:"sourcePool,omitempty"`
	// SourceNode is an opaque pool identifier from which the volume is being moved (backend-specific).
	SourceNode string `json:"sourceNode,omitempty"`
	// TargetPool is an opaque pool identifier to which the volume is being moved (backend-specific).
	TargetPool string `json:"targetPool,omitempty"`
	// TargetNode is an opaque node identifier to which the volume is being moved (backend-specific).
	TargetNode string `json:"targetNode,omitempty"`
	// BackendContext is an opaque context needed to monitor and complete the move (backend-specific).
	BackendContext json.RawMessage `json:"backendContext,omitempty"`
	// InitialAccessInfo is the access information for the volume before the move.
	InitialAccessInfo *VolumeAccessInfo `json:"initialAccessInfo,omitempty"`
	// TargetAccessInfo is the access information for the volume after the move.
	TargetAccessInfo *VolumeAccessInfo `json:"targetAccessInfo,omitempty"`
	// DeleteAfterSuccess is the duration after which the TVM CR should be automatically deleted if the move succeeds.
	DeleteAfterSuccess *time.Duration `json:"deleteAfterSuccess,omitempty"`
	// DryRun validates a move but does not actually stage or perform it.
	DryRun bool `json:"dryRun,omitempty"`
}

// Equals compares the meaningful state changes to values in a VolumeMoveInfo.
// Two VolumeMoveInfo's are equivalent if State, TargetNode, TargetPool, and BackendContext values are equivalent.
func (i *VolumeMoveInfo) Equals(other *VolumeMoveInfo) bool {
	if i == nil {
		return other == nil
	}
	if other == nil {
		return false
	}

	if i.State != other.State {
		return false
	}
	if i.TargetNode != other.TargetNode {
		return false
	}
	if i.TargetPool != other.TargetPool {
		return false
	}
	if !collection.EqualValues(i.BackendContext, other.BackendContext) {
		return false
	}
	return true
}

func (i *VolumeMoveInfo) DeepCopy() *VolumeMoveInfo {
	return deep.MustCopy(i)
}

// AutogrowPolicyReason indicates why the effective Autogrow policy is in its current state
type AutogrowPolicyReason string

const (
	AutogrowPolicyReasonActive        AutogrowPolicyReason = "Active"
	AutogrowPolicyReasonNotConfigured AutogrowPolicyReason = "NotConfigured"
	AutogrowPolicyReasonDisabled      AutogrowPolicyReason = "Disabled"
	AutogrowPolicyReasonNotFound      AutogrowPolicyReason = "NotFound"
	AutogrowPolicyReasonUnusable      AutogrowPolicyReason = "Unusable"
	AutogrowPolicyReasonIneligible    AutogrowPolicyReason = "Ineligible"
)

// String returns a human-readable message for the Autogrow policy reason
func (r AutogrowPolicyReason) String() string {
	switch r {
	case AutogrowPolicyReasonActive:
		return "Autogrow policy is active"
	case AutogrowPolicyReasonNotConfigured:
		return "No autogrow policy configured"
	case AutogrowPolicyReasonDisabled:
		return "Autogrow explicitly disabled via 'none' annotation"
	case AutogrowPolicyReasonNotFound:
		return "Configured autogrow policy does not exist"
	case AutogrowPolicyReasonUnusable:
		return "Autogrow policy exists but is in Failed or Deleting state"
	case AutogrowPolicyReasonIneligible:
		return "Volume is ineligible for autogrow (unmanaged import, thick provisioned san raw block, or read-only clone)"
	default:
		return string(r)
	}
}

func (r AutogrowPolicyReason) MarshalJSON() ([]byte, error) {
	return json.Marshal(r.String())
}

// EffectiveAutogrowPolicyInfo contains the resolved Autogrow policy and why it's in that state
// This is computed at runtime and not persisted
type EffectiveAutogrowPolicyInfo struct {
	// PolicyName is the name of the effective Autogrow policy
	PolicyName string

	// Reason explains why the policy is in its current state
	Reason AutogrowPolicyReason
}

// VolumeAutogrowStatus tracks the autogrow feature state and history for a volume
type VolumeAutogrowStatus struct {
	// LastAutogrowPolicyUsed is the autogrow policy used latest
	// Precedence: PVC annotation > SC annotation > Backend config
	LastAutogrowPolicyUsed string `json:"lastAutogrowPolicyUsed,omitempty"`

	// LastAutogrowAttemptedAt is the timestamp of the most recent attempt
	LastAutogrowAttemptedAt *time.Time `json:"lastAutogrowAttemptedAt,omitempty"`

	// LastProposedSize is the size that was last attempted (may have failed)
	LastProposedSize string `json:"lastProposedSize,omitempty"`

	// LastSuccessfulAutogrowAt is when the last successful autogrow completed
	LastSuccessfulAutogrowAt *time.Time `json:"lastSuccessfulAutogrowAt,omitempty"`

	// LastSuccessfulSize is the size after the last successful autogrow
	LastSuccessfulSize string `json:"lastSuccessfulSize,omitempty"`

	// LastError contains the most recent error message (empty on success)
	LastError string `json:"lastError,omitempty"`

	// TotalAutogrowAttempted is cumulative count of all autogrow attempts
	TotalAutogrowAttempted int `json:"totalAutogrowAttempted"`

	// TotalSuccessfulAutogrow is cumulative count of successful autogrows
	TotalSuccessfulAutogrow int `json:"totalSuccessfulAutogrow"`
}

// ISCSIDiscoveryInfo contains information about discovered iSCSI targets.
type ISCSIDiscoveryInfo struct {
	Portal     string
	PortalIP   string
	TargetName string
}

type IscsiChapInfo struct {
	UseCHAP              bool   `json:"useCHAP"`
	IscsiUsername        string `json:"iscsiUsername,omitempty"`
	IscsiInitiatorSecret string `json:"iscsiInitiatorSecret,omitempty"`
	IscsiTargetUsername  string `json:"iscsiTargetUsername,omitempty"`
	IscsiTargetSecret    string `json:"iscsiTargetSecret,omitempty"`
}

// String implements the stringer interface and ensures that sensitive fields are redacted before being logged/printed
func (i IscsiChapInfo) String() string {
	return convert.ToStringRedacted(&i,
		[]string{"IscsiUsername", "IscsiInitiatorSecret", "IscsiTargetUsername", "IscsiTargetSecret"}, nil)
}

type FibreChannelAccessInfo struct {
	FCTargetWWNN string `json:"fcTargetWWNN,omitempty"`
}
type FCPAccessInfo struct {
	FibreChannelAccessInfo
	FCPLunNumber int32  `json:"fcpLunNumber,omitempty"`
	FCPIgroup    string `json:"fcpIgroup,omitempty"`
	FCPLunSerial string `json:"fcpLunSerial,omitempty"`
}

type IscsiAccessInfo struct {
	IscsiTargetPortal string   `json:"iscsiTargetPortal,omitempty"`
	IscsiPortals      []string `json:"iscsiPortals,omitempty"`
	IscsiTargetIQN    string   `json:"iscsiTargetIqn,omitempty"`
	IscsiLunNumber    int32    `json:"iscsiLunNumber,omitempty"`
	IscsiInterface    string   `json:"iscsiInterface,omitempty"`
	IscsiIgroup       string   `json:"iscsiIgroup,omitempty"`
	IscsiVAGs         []int64  `json:"iscsiVags,omitempty"`
	IscsiLunSerial    string   `json:"iscsiLunSerial,omitempty"`
	IscsiChapInfo
}

// AllISCSIPortals returns a set of all specified iSCSI portals in the IscsiAccessInfo.
func (i *IscsiAccessInfo) AllISCSIPortals() []string {
	visited := make(map[string]struct{}, len(i.IscsiPortals)+1)
	portals := make([]string, 0, len(i.IscsiPortals)+1)
	for _, portal := range append([]string{i.IscsiTargetPortal}, i.IscsiPortals...) {
		if portal == "" {
			continue
		}
		if _, ok := visited[portal]; !ok {
			portals = append(portals, portal)
			visited[portal] = struct{}{}
		}
	}
	return portals
}

// ScsiDeviceInfo contains information about SCSI devices
type ScsiDeviceInfo struct {
	ScsiDeviceAddress
	Devices         []string
	DevicePaths     []string
	MultipathDevice string
	Filesystem      string
	IQN             string
	WWNN            string
	SessionNumber   int
	CHAPInfo        IscsiChapInfo
}

func (s *ScsiDeviceInfo) String() string {
	fields := []string{
		fmt.Sprintf("address: %s", s.ScsiDeviceAddress.String()),
		fmt.Sprintf("devices: [%s]", strings.Join(s.Devices, ", ")),
		fmt.Sprintf("devicePaths: [%s]", strings.Join(s.DevicePaths, ", ")),
		fmt.Sprintf("multipathDevice: %s", s.MultipathDevice),
		fmt.Sprintf("filesystem: %s", s.Filesystem),
		fmt.Sprintf("IQN: %s", s.IQN),
		fmt.Sprintf("WWNN: %s", s.WWNN),
		fmt.Sprintf("sessionNumber: %d", s.SessionNumber),
		fmt.Sprintf("chapInfo: %s", s.CHAPInfo.String()),
	}
	return strings.Join(fields, ", ")
}

func (s *ScsiDeviceInfo) Copy() *ScsiDeviceInfo {
	devices := make([]string, len(s.Devices))
	copy(devices, s.Devices)

	paths := make([]string, len(s.DevicePaths))
	copy(paths, s.DevicePaths)

	return &ScsiDeviceInfo{
		ScsiDeviceAddress: s.ScsiDeviceAddress,
		Devices:           devices,
		DevicePaths:       paths,
		MultipathDevice:   s.MultipathDevice,
		Filesystem:        s.Filesystem,
		IQN:               s.IQN,
		WWNN:              s.WWNN,
		SessionNumber:     s.SessionNumber,
		CHAPInfo:          s.CHAPInfo,
	}
}

func (s *ScsiDeviceInfo) Equal(other *ScsiDeviceInfo) bool {
	if s.ScsiDeviceAddress != other.ScsiDeviceAddress {
		return false
	}
	if s.MultipathDevice != other.MultipathDevice {
		return false
	}
	if s.Filesystem != other.Filesystem {
		return false
	}
	if s.IQN != other.IQN {
		return false
	}
	if s.WWNN != other.WWNN {
		return false
	}
	if s.SessionNumber != other.SessionNumber {
		return false
	}
	if s.CHAPInfo != other.CHAPInfo {
		return false
	}
	if !collection.EqualValues(s.Devices, other.Devices) {
		return false
	}
	if !collection.EqualValues(s.DevicePaths, other.DevicePaths) {
		return false
	}
	return true
}

type SCSIDeviceInfoGetter func(ctx context.Context) (*ScsiDeviceInfo, error)

// ScsiDeviceAddress is a data structure for representing a SCSI device address
type ScsiDeviceAddress struct {
	Host    string
	Channel string
	Target  string
	LUN     string
}

func (s ScsiDeviceAddress) String() string {
	return fmt.Sprintf("%s:%s:%s:%s", s.Host, s.Channel, s.Target, s.LUN)
}

const (
	ScanAllSCSIDeviceAddress  = "-"
	ScanSCSIDeviceAddressZero = "0"
)

type NfsAccessInfo struct {
	NfsServerIP string `json:"nfsServerIp,omitempty"`
	NfsPath     string `json:"nfsPath,omitempty"`
	NfsUniqueID string `json:"nfsUniqueID,omitempty"`
}

type SMBAccessInfo struct {
	SMBServer string `json:"smbServer,omitempty"`
	SMBPath   string `json:"smbPath,omitempty"`
	SMBADUser string `json:"-"`
	SMBADPass string `json:"-"`
}

type NVMeAccessInfo struct {
	NVMeTargetIPs     []string `json:"nvmeTargetIPs,omitempty"`
	NVMeSubsystemNQN  string   `json:"nvmeSubsystemNqn,omitempty"`
	NVMeSubsystemUUID string   `json:"nvmeSubsystemUUID,omitempty"`
	NVMeNamespaceUUID string   `json:"nvmeNamespaceUUID,omitempty"`
}

// BlockDeviceType classifies a layer in a block device stack as persisted in the
// volume tracking file. These values are part of the tracking file schema — they
// are serialized to disk at attach time and read back at detach time (potentially
// after a reboot or Trident upgrade) to determine the correct cleanup strategy
// for each device layer. Do not change existing values without a migration path.
type BlockDeviceType string

const (
	// BlockDeviceDisk indicates base block device (SCSI sd*, NVMe nvme*n*). ID is the device WWID.
	BlockDeviceDisk BlockDeviceType = "disk"
	// BlockDeviceMpath indicates a device-mapper multipath layer. ID is the dm UUID.
	BlockDeviceMpath BlockDeviceType = "mpath"
	// BlockDeviceCrypt indicates a device-mapper encryption layer. ID is the dm UUID.
	BlockDeviceCrypt BlockDeviceType = "crypt"
)

// BlockDeviceInfo captures persistent, reboot-safe identity for a single layer
// in a SAN volume's block device stack.
//
// Each entry represents one of:
//   - A physical device identity (WWID) — the LUN or NVMe namespace
//   - A device-mapper layer (multipath, LUKS) — stacked on top of the physical device
//
// The Type field indicates what kind of device this represents and determines
// how Trident discovers and cleans up the device at detach time.
//
// The ID is the primary stable identifier. For WWID entries, this is the sysfs
// wwid value (e.g., "naa.600a0980..." for SCSI, "uuid.ffce3179-..." for NVMe).
// For device-mapper entries, this is the dm UUID from /sys/block/dm-#/dm/uuid.
//
// The Name is the device-mapper name from /sys/block/dm-#/dm/name. It is empty
// for WWID entries. It provides a fallback cleanup path via /dev/mapper/<name>
// when the sysfs dm node is already gone.
type BlockDeviceInfo struct {
	// ID is a stable identifier for a block device.
	// This is a general ID that can be a SCSI WWID, DM UUID, NVMe Namespace UUID and more.
	// This value should always be globally unique and stable between host boot cycles.
	// For dm devices (LUKS, Mpath), this is almost always a dm node UUID.
	// For SCSI devices, this is a WWID.
	// For NVMe devices, this is a UUID.
	// Required.
	ID string `json:"id"`
	// Type helps Trident know what kind of ID is stored.
	// This provides semantic meaning to observers.
	// Required.
	Type BlockDeviceType `json:"type"`
	// Name is a unique device name.
	// This may be particularly useful in a situation where the underlying dm node
	// of a mapper device is already gone (making ID useless), but the mapper device
	// is present under /dev/mapper/.
	// Optional, but recommended for visibility and legacy.
	// NOTE: THIS IS NOT A RELIABLE IDENTIFIER.
	// For uniquely identifying a device, use ID.
	Name string `json:"name,omitempty"`
	// Base is a reference to the device that sits under a single device in the stack.
	// This is particularly useful for observability and nested device stacks that need
	// to be managed in an ordered fashion.
	// Optional, but recommended for visibility.
	Base string `json:"base,omitempty"`
}

// NewBlockDeviceInfo creates a BlockDeviceInfo with the given type, persistent identifier, and optional name.
func NewBlockDeviceInfo(id, name string, deviceType BlockDeviceType) BlockDeviceInfo {
	return BlockDeviceInfo{Type: deviceType, ID: id, Name: name}
}

func (b BlockDeviceInfo) String() string {
	return fmt.Sprintf("{type: %s, id: %s, name: %s}", b.Type, b.ID, b.Name)
}

// IsValid checks if the stored device info has both Type and ID set.
func (b BlockDeviceInfo) IsValid() bool {
	return b.Type != "" && b.ID != ""
}

// BlockDeviceStack is a special type for interacting with the device stack
// Trident tracks for volume attachments.
//
// This is a named slice type because:
//   - The persisted form is a bare JSON array.
//   - All current operations are read-only or append-only.
//   - Operations own their stack single-threadedly.
//
// If any of those stop being true: e.g., if the tracking file grows
// metadata siblings to the device list, or if concurrent readers and
// writers both need access to a shared stack.
type BlockDeviceStack []BlockDeviceInfo

// Find returns the first BlockDeviceInfo matching the given type, searching
// from the top of the stack (last element) to the bottom (first element).
// The second return value indicates whether a match was found.
func (s BlockDeviceStack) Find(t BlockDeviceType) (BlockDeviceInfo, bool) {
	for i := len(s) - 1; i >= 0; i-- {
		if s[i].Type == t {
			return s[i], true
		}
	}
	return BlockDeviceInfo{}, false
}

// BlockAttachInfo is a SAN protocol-agnostic representation of the block volume attachment state.
// All SAN protocols (iSCSI, FCP, NVMe) produce block devices on the host, so this is the common base.
type BlockAttachInfo struct {
	// Devices holds persistent identity for every layer in the block device
	// stack, ordered bottom (physical device) to top (outermost mapper).
	// The first entry is typically a WWID identifying the LUN or NVMe namespace.
	// Subsequent entries are device-mapper layers (multipath, LUKS) stacked on top.
	Devices BlockDeviceStack `json:"devices,omitempty"`
}

type FilesystemType = string

const (
	FilesystemRaw   FilesystemType = "raw"
	FilesystemExt3  FilesystemType = "ext3"
	FilesystemExt4  FilesystemType = "ext4"
	FilesystemXFS   FilesystemType = "xfs"
	FilesystemEmpty FilesystemType = "<unknown>"
)

type EncryptionType string

const (
	EncryptionNone EncryptionType = ""
	EncryptionLUKS EncryptionType = "luks"
)

func (e EncryptionType) String() string { return string(e) }
func (e EncryptionType) IsLUKS() bool   { return e == EncryptionLUKS }

// VolumeAttachInfo is what's actually been established for a volume attachment.
//
// This value should be persisted after an attachment and read from subsequent driver calls.
type VolumeAttachInfo struct {
	BlockAttachInfo
}

// VolumeAttachState is a runtime currency for communicating the recorded state of the
// attachment to attachment drivers. This structure carries facts about the attachment.
//
// It should be constructed at Attach() time, consumed by callers for persistence, and
// reconstructed for every subsequent call by consuming the VolumeAttachInfo and the
// VolumeAccessInfo.
//
// It should not be persisted.
type VolumeAttachState struct {
	VolumeAccessInfo                // VolumeAccessInfo contains transport identity. e.g. "how and what should I access?"
	BlockAttachInfo                 // BlockAttachInfo contains facts about the block attachment. e.g. "what's really there?"
	Filesystem       FilesystemType // Filesystem type set at attach, never changes.
	Encryption       EncryptionType // Encryption type set at attach, never changes.
	GlobalMount      string         // Staging target path set once at attach time.
	// DevicePath offers a bridge for legacy block protocols: each driver reports the device path an older
	// Trident expects in the chance a customer downgrades. For NVMe, that is the namespace path, also under LUKS.
	// However, this path is not a stable identity: kernel names can change across reboots.
	// As a result, this field must be deprecated after v28.02. Do not rely on this unless necessary.
	DevicePath string
}

// VolumeAttachSpec is a runtime currency from the CSI frontends to attach a volume.
//
// It should not be persisted.
type VolumeAttachSpec struct {
	VolumeAccessInfo                   // VolumeAccessInfo is required for attaching a volume.
	InternalID       string            // InternalID is the volume internal ID. This is useful for things like LUKS.
	MountPoint       string            // MountPoint is the desired global mount point.
	Filesystem       FilesystemType    // Filesystem is the filesystem type to use for the volume. e.g. "ext4", "xfs", "raw", etc.
	VolumeMode       string            // VolumeMode ("Filesystem" or "Block") resolves an empty Filesystem.
	Encryption       EncryptionType    // Encryption is the encryption type to use for the volume. e.g. "luks", "none", etc.
	Secrets          map[string]string // Secrets are the secrets to use for the volume. e.g. "password", "key", etc.
}

// NewAttachSpec builds the spec to attach the volume described by publishInfo. internalID names the LUKS mapper,
// and mountPoint is where the device is globally mounted; it is empty when the volume is only formatted.
func NewAttachSpec(
	publishInfo *VolumePublishInfo, internalID, mountPoint string, secrets map[string]string,
) *VolumeAttachSpec {
	spec := &VolumeAttachSpec{
		VolumeAccessInfo: publishInfo.VolumeAccessInfo,
		InternalID:       internalID,
		MountPoint:       mountPoint,
		Filesystem:       publishInfo.FilesystemType,
		VolumeMode:       publishInfo.VolumeMode,
		Secrets:          secrets,
	}
	if publishInfo.UseLUKS() {
		spec.Encryption = EncryptionLUKS
	}
	return spec
}

// VolumeDetachSpec is a runtime currency from frontends to detach an attached volume.
//
// It should not be persisted.
type VolumeDetachSpec struct {
	Force bool
	// IgnoreFlushErrors logs flush failures instead of returning them (unsafe detach).
	IgnoreFlushErrors bool
	// InternalID is the volume internal ID. It names the LUKS mapper of an encrypted volume whose namespace is
	// already gone, for a state with no device stack.
	InternalID string
}

// VolumeMountSpec is a runtime currency from frontends to mount an attached volume.
// to a specific MountPoint with the supplied MountOptions.
//
// It should not be persisted.
type VolumeMountSpec struct {
	MountPoint   string // MountPoint - Publish target path (pod mount).
	MountOptions string // MountOptions - Specified mount options for this specific publish.
	// InternalID and Secrets are used to verify or rotate the LUKS passphrase of an encrypted volume.
	InternalID string
	Secrets    map[string]string
}

// VolumeUnmountSpec is a runtime currency from frontends to unmount a volume
// from a specified MountPoint.
//
// It should not be persisted.
type VolumeUnmountSpec struct {
	MountPoint string
}

// VolumeExpandSpec is a runtime currency from frontends to expand an attached volume.
//
// It should not be persisted.
type VolumeExpandSpec struct {
	SizeBytes uint64            // SizeBytes is the target size of the attached volume.
	Secrets   map[string]string // Secrets contain things like LUKS passphrases; never persist.
	// RemoveBrokenPaths evicts unhealthy paths during expansion instead of failing.
	// Set it only when iSCSI self-healing runs, because self-healing is what recovers the evicted paths.
	RemoveBrokenPaths bool
}

// DFInfo data structure for wrapping the parsed output from the 'df' command
type DFInfo struct {
	Target string
	Source string
}

type StorageProtocol string

const (
	ISCSI StorageProtocol = "iscsi"
	NVMe  StorageProtocol = "nvme"
	FCP   StorageProtocol = "fcp"
	SMB   StorageProtocol = "smb"
	NFS   StorageProtocol = "nfs"
)

func SupportedStorageProtocols() []StorageProtocol {
	return []StorageProtocol{
		ISCSI,
		NVMe,
		FCP,
		SMB,
		NFS,
	}
}

type VolumePublishInfo struct {
	Localhost         bool                `json:"localhost,omitempty"`
	HostIQN           []string            `json:"hostIQN,omitempty"`
	HostNQN           string              `json:"hostNQN,omitempty"`
	HostWWPNMap       map[string][]string `json:"hostWWPNMap,omitempty"`
	HostIP            []string            `json:"hostIP,omitempty"`
	BackendUUID       string              `json:"backendUUID,omitempty"`
	Nodes             []*Node             `json:"nodes,omitempty"`
	HostName          string              `json:"hostName,omitempty"`
	FilesystemType    string              `json:"fstype,omitempty"`
	SharedTarget      bool                `json:"sharedTarget,omitempty"`
	DevicePath        string              `json:"devicePath,omitempty"`
	RawDevicePath     string              `json:"rawDevicePath,omitempty"` // NOTE: devicePath was renamed to this 23.01-23.04
	Unmanaged         bool                `json:"unmanaged,omitempty"`
	StagingMountpoint string              `json:"stagingMountpoint,omitempty"` // NOTE: Added in 22.04 release
	TridentUUID       string              `json:"tridentUUID,omitempty"`       // NOTE: Added in 22.07 release
	LUKSEncryption    string              `json:"LUKSEncryption,omitempty"`
	SANType           string              `json:"SANType,omitempty"`
	VolumeMode        string              `json:"volumeMode,omitempty"`
	GlobalMount       string              `json:"stagingTargetPath"`
	InternalID        string              `json:"internalID,omitempty"`
	StorageProtocol   StorageProtocol     `json:"storageProtocol,omitempty"`
	StorageClass      string              `json:"storageClass,omitempty"`
	Secrets           map[string]string   `json:"-"` // Secrets must never be persisted.
	// HostNVMeNamespaceUUIDs contains namespace UUIDs that remain published
	// to the host where this volume is mounted. Used by NVMe drivers to
	// determine if host should be removed from shared subsystems.
	HostNVMeNamespaceUUIDs []string `json:"-"`
	Pool                   string   `json:"pool,omitempty"`
	VolumeAccessInfo
}

func (v *VolumePublishInfo) DeepCopy() *VolumePublishInfo {
	return deep.MustCopy(v)
}

// GetStorageProtocol returns the persisted storage protocol when set, otherwise infers it
// from protocol identity fields and legacy stage metadata (SANType, fstype).
func (v *VolumePublishInfo) GetStorageProtocol() StorageProtocol {
	if v == nil {
		return ""
	}
	if v.StorageProtocol != "" {
		return v.StorageProtocol
	}
	if protocol := storageProtocolFromIdentityFields(v); protocol != "" {
		return protocol
	}
	return storageProtocolFromLegacyStageFields(v)
}

func (v *VolumePublishInfo) UseLUKS() bool {
	if v == nil {
		return false
	}
	return convert.ToBool(v.LUKSEncryption)
}

// storageProtocolFromIdentityFields infers StorageProtocol from protocol-identifying
// attributes using the same mutual-exclusion rules as node core's getVolumeProtocolFromPublishInfo.
func storageProtocolFromIdentityFields(publishInfo *VolumePublishInfo) StorageProtocol {
	nfsSet := publishInfo.NfsServerIP != ""
	iqnSet := publishInfo.IscsiTargetIQN != ""
	smbSet := publishInfo.SMBPath != ""
	nqnSet := publishInfo.NVMeSubsystemNQN != ""
	fcpSet := publishInfo.FCTargetWWNN != ""

	switch {
	case smbSet && !nfsSet && !iqnSet && !nqnSet && !fcpSet:
		return SMB
	case nfsSet && !iqnSet && !smbSet && !nqnSet && !fcpSet:
		return NFS
	case iqnSet && !nfsSet && !smbSet && !nqnSet && !fcpSet:
		return ISCSI
	case nqnSet && !nfsSet && !smbSet && !iqnSet && !fcpSet:
		return NVMe
	case fcpSet && !nfsSet && !smbSet && !iqnSet && !nqnSet:
		return FCP
	default:
		return ""
	}
}

// storageProtocolFromLegacyStageFields infers StorageProtocol from NodeStageVolume metadata
// when protocol identity fields are absent (e.g. pre-node-core tracking files).
func storageProtocolFromLegacyStageFields(publishInfo *VolumePublishInfo) StorageProtocol {
	nfsSet := publishInfo.NfsServerIP != "" || publishInfo.NfsPath != ""
	iqnSet := publishInfo.IscsiTargetIQN != ""
	smbSet := publishInfo.SMBPath != ""
	nqnSet := publishInfo.NVMeSubsystemNQN != ""
	fcpSet := publishInfo.FCTargetWWNN != ""

	signalCount := 0
	for _, set := range []bool{nfsSet, iqnSet, smbSet, nqnSet, fcpSet} {
		if set {
			signalCount++
		}
	}
	if signalCount > 1 {
		return ""
	}
	if signalCount == 1 {
		if nfsSet && publishInfo.NfsServerIP == "" && publishInfo.NfsPath != "" {
			return NFS
		}
		return ""
	}

	switch strings.ToLower(publishInfo.SANType) {
	case string(ISCSI):
		return ISCSI
	case string(NVMe):
		return NVMe
	case string(FCP):
		return FCP
	}

	switch publishInfo.FilesystemType {
	case string(NFS):
		return NFS
	case string(SMB):
		return SMB
	}

	return ""
}

// InferSANTypeFromIdentityKeys infers the SAN type from the three protocol identity strings
// (iSCSI target IQN, NVMe subsystem NQN, FCP target WWNN). Exactly one must be non-empty;
// if none or more than one is set the SAN type cannot be determined and "" is returned.
// This is the shared inference kernel used by both GetSANType and sanTypeFromPublishContext.
func InferSANTypeFromIdentityKeys(iscsiTargetIQN, nvmeSubsystemNQN, fcpTargetWWNN string) string {
	iqnSet := iscsiTargetIQN != ""
	nqnSet := nvmeSubsystemNQN != ""
	fcpSet := fcpTargetWWNN != ""
	switch {
	case iqnSet && !nqnSet && !fcpSet:
		return string(ISCSI)
	case nqnSet && !iqnSet && !fcpSet:
		return string(NVMe)
	case fcpSet && !iqnSet && !nqnSet:
		return string(FCP)
	}
	return ""
}

// GetSANType returns the persisted SAN type when set, otherwise infers it from the SAN identity fields (iSCSI target
// IQN, NVMe subsystem NQN, FCP target WWNN) and finally from the storage protocol. It returns an empty string for
// non-SAN volumes and when the SAN type can't be determined. It never assumes a default.
func (v *VolumePublishInfo) GetSANType() string {
	if v == nil {
		return ""
	}
	if v.SANType != "" {
		return strings.ToLower(v.SANType)
	}

	if inferred := InferSANTypeFromIdentityKeys(v.IscsiTargetIQN, v.NVMeSubsystemNQN, v.FCTargetWWNN); inferred != "" {
		return inferred
	}

	// SANType was made unnecessary with the addition of StorageProtocol.
	// In the case where the SANType could not be inferred, use the StorageProtocol.
	switch v.StorageProtocol {
	case ISCSI, NVMe, FCP:
		return string(v.StorageProtocol)
	}
	return ""
}

const VolumeTrackingVersion = "2"

type VolumeTrackingInfo struct {
	VolumePublishInfo
	VolumeAttachInfo
	Version        string              `json:"version"`
	PublishedPaths map[string]struct{} `json:"publishedTargetPaths"`
}

// AttachState rebuilds the attachment state recorded in the tracking info. Devices is empty for a tracking file
// written before the device stack was recorded.
func (t *VolumeTrackingInfo) AttachState() *VolumeAttachState {
	state := &VolumeAttachState{
		VolumeAccessInfo: t.VolumeAccessInfo,
		BlockAttachInfo:  t.BlockAttachInfo,
		Filesystem:       t.FilesystemType,
		GlobalMount:      t.GlobalMount,
		DevicePath:       t.DevicePath,
	}
	if t.UseLUKS() {
		state.Encryption = EncryptionLUKS
	}
	return state
}

// RecordAttachState records what an attachment driver established.
func (t *VolumeTrackingInfo) RecordAttachState(state *VolumeAttachState) {
	if state == nil {
		return
	}
	t.BlockAttachInfo = state.BlockAttachInfo
	t.DevicePath = state.DevicePath
	if state.Filesystem != "" {
		t.FilesystemType = state.Filesystem
	}
}

type VolumePublication struct {
	Name       string `json:"name"`
	NodeName   string `json:"node"`
	VolumeName string `json:"volume"`
	ReadOnly   bool   `json:"readOnly"`
	// The access mode values are defined by CSI
	// See https://github.com/container-storage-interface/spec/blob/release-1.5/lib/go/csi/csi.pb.go#L135
	AccessMode         int32             `json:"accessMode"`
	AutogrowPolicy     string            `json:"autogrowPolicy,omitempty"`
	AutogrowIneligible bool              `json:"autogrowIneligible,omitempty"` // Indicates if volume is ineligible for autogrow monitoring
	StorageClass       string            `json:"storageClass,omitempty"`       // StorageClass used by this volume
	BackendUUID        string            `json:"backendUUID,omitempty"`        // Backend UUID hosting this volume
	Pool               string            `json:"pool,omitempty"`               // Storage pool hosting this volume
	Labels             map[string]string `json:"labels,omitempty"`             // Labels mirrored from CRD metadata labels
}

type VolumePublicationExternal struct {
	Name       string `json:"name"`
	NodeName   string `json:"node"`
	VolumeName string `json:"volume"`
	ReadOnly   bool   `json:"readOnly"`
	// The access mode values are defined by CSI
	// See https://github.com/container-storage-interface/spec/blob/release-1.5/lib/go/csi/csi.pb.go#L135
	AccessMode         int32             `json:"accessMode"`
	AutogrowPolicy     string            `json:"autogrowPolicy,omitempty"`
	AutogrowIneligible bool              `json:"autogrowIneligible,omitempty"` // Indicates if volume is ineligible for autogrow monitoring
	StorageClass       string            `json:"storageClass,omitempty"`       // StorageClass used by this volume
	BackendUUID        string            `json:"backendUUID,omitempty"`        // Backend UUID hosting this volume
	Pool               string            `json:"pool,omitempty"`               // Storage pool hosting this volume
	Labels             map[string]string `json:"labels,omitempty"`             // Labels mirrored from CRD metadata labels
}

// Copy returns a new copy of the VolumePublication.
func (v *VolumePublication) Copy() *VolumePublication {
	copy := &VolumePublication{
		Name:               v.Name,
		NodeName:           v.NodeName,
		VolumeName:         v.VolumeName,
		ReadOnly:           v.ReadOnly,
		AccessMode:         v.AccessMode,
		AutogrowPolicy:     v.AutogrowPolicy,
		AutogrowIneligible: v.AutogrowIneligible,
		StorageClass:       v.StorageClass,
		BackendUUID:        v.BackendUUID,
		Pool:               v.Pool,
	}

	// Deep copy labels map
	if v.Labels != nil {
		copy.Labels = make(map[string]string, len(v.Labels))
		for k, val := range v.Labels {
			copy.Labels[k] = val
		}
	}

	return copy
}

func (v *VolumePublication) SmartCopy() interface{} {
	return deep.MustCopy(v)
}

func (v *VolumePublication) GetVolumeID() string {
	return v.VolumeName
}

func (v *VolumePublication) GetNodeID() string {
	return v.NodeName
}

// ConstructExternal returns an externally facing representation of the VolumePublication.
func (v *VolumePublication) ConstructExternal() *VolumePublicationExternal {
	return &VolumePublicationExternal{
		Name:               v.Name,
		NodeName:           v.NodeName,
		VolumeName:         v.VolumeName,
		ReadOnly:           v.ReadOnly,
		AccessMode:         v.AccessMode,
		AutogrowPolicy:     v.AutogrowPolicy,
		AutogrowIneligible: v.AutogrowIneligible,
		StorageClass:       v.StorageClass,
		BackendUUID:        v.BackendUUID,
		Pool:               v.Pool,
	}
}

// VolumeUpdateInfo is a backend-driver-level volume update (snapshot directory, pool level)
// originating from tridentctl via PUT /volume/{volume}, routed through
// core.Orchestrator.UpdateVolume to the storage.Driver. Not to be confused with NodeVolumeUpdate
// below, which is a node-originated update to a different, disjoint set of fields.
type VolumeUpdateInfo struct {
	SnapshotDirectory string `json:"snapshotDirectory"`
	PoolLevel         bool   `json:"poolLevel"`
}

// NodeVolumeUpdate carries volume fields that originate on a Trident node and are pushed to the
// controller via the TridentController UpdateVolume API. A nil field is left unchanged. A non-nil
// field, including a pointer to an empty slice, is an explicit value - so passing &[]string{}
// explicitly clears the field, distinct from passing nil (leave alone). To clear, construct the
// pointer directly (&[]string{}); a pointer to a nil slice (var s []string; &s) also marshals to
// JSON null, which a merge patch treats as "remove this key" rather than "set to empty" -
// transports normalize a pointer-to-nil-slice to an empty slice defensively so this footgun can't
// surface. Only the fields present on this struct may ever be written by a node; adding a field
// here is the single point at which a node's write authority over a volume is widened.
//
// Not to be confused with VolumeUpdateInfo above, which is a backend-driver-level volume update
// originating from tridentctl.
type NodeVolumeUpdate struct {
	LUKSPassphraseNames *[]string `json:"luksPassphraseNames,omitempty"`
}

// IsEmpty reports whether the update has nothing to apply, i.e. every field is nil. A non-nil
// pointer to an empty slice is NOT empty - it is an explicit clear.
func (u *NodeVolumeUpdate) IsEmpty() bool {
	return u == nil || u.LUKSPassphraseNames == nil
}

type Node struct {
	Name             string               `json:"name"`
	IQN              string               `json:"iqn,omitempty"`
	NQN              string               `json:"nqn,omitempty"`
	HostWWPNMap      map[string][]string  `json:"hostWWPNMap,omitempty"`
	IPs              []string             `json:"ips,omitempty"`
	TopologyLabels   map[string]string    `json:"topologyLabels,omitempty"`
	NodePrep         *NodePrep            `json:"nodePrep,omitempty"`
	HostInfo         *HostSystem          `json:"hostInfo,omitempty"`
	Deleted          bool                 `json:"deleted"`
	PublicationState NodePublicationState `json:"publicationState"`
	LogLevel         string               `json:"logLevel"`
	LogWorkflows     string               `json:"logWorkflows"`
	LogLayers        string               `json:"logLayers"`
}

type NodeExternal struct {
	Name             string               `json:"name"`
	IQN              string               `json:"iqn,omitempty"`
	NQN              string               `json:"nqn,omitempty"`
	HostWWPNMap      map[string][]string  `json:"hostWWPNMap,omitempty"`
	IPs              []string             `json:"ips,omitempty"`
	TopologyLabels   map[string]string    `json:"topologyLabels,omitempty"`
	NodePrep         *NodePrep            `json:"nodePrep,omitempty"`
	HostInfo         *HostSystem          `json:"hostInfo,omitempty"`
	Deleted          *bool                `json:"deleted,omitempty"`
	PublicationState NodePublicationState `json:"publicationState,omitempty"`
	LogLevel         string               `json:"logLevel"`
	LogWorkflows     string               `json:"logWorkflows"`
	LogLayers        string               `json:"logLayers"`
}

func (n *Node) Copy() *Node {
	clone, err := deep.Copy(n)
	if err != nil {
		return &Node{}
	}

	return clone
}

func (n *Node) SmartCopy() interface{} {
	return deep.MustCopy(n)
}

// ConstructExternal returns an externally facing representation of the Node.
func (n *Node) ConstructExternal() *NodeExternal {
	node := n.Copy()

	if n.PublicationState == "" {
		node.PublicationState = NodeClean
	}

	return &NodeExternal{
		Name:             node.Name,
		IQN:              node.IQN,
		NQN:              node.NQN,
		HostWWPNMap:      node.HostWWPNMap,
		IPs:              node.IPs,
		TopologyLabels:   node.TopologyLabels,
		NodePrep:         node.NodePrep,
		HostInfo:         node.HostInfo,
		Deleted:          new(node.Deleted),
		PublicationState: node.PublicationState,
		LogLevel:         node.LogLevel,
		LogWorkflows:     node.LogWorkflows,
		LogLayers:        node.LogLayers,
	}
}

type NodePublicationState string

const (
	NodeDirty     = NodePublicationState("dirty")
	NodeCleanable = NodePublicationState("cleanable")
	NodeClean     = NodePublicationState("clean")
)

type NodePublicationStateFlags struct {
	OrchestratorReady  *bool `json:"orchestratorReady,omitempty"`  // Is the node in a state such that volumes may be published?
	AdministratorReady *bool `json:"administratorReady,omitempty"` // Should new publications be allowed?
	ProvisionerReady   *bool `json:"provisionerReady,omitempty"`   // Is publishing volumes to this node safe for the backend?
}

func (f *NodePublicationStateFlags) IsNodeDirty() bool {
	if f.OrchestratorReady == nil || f.AdministratorReady == nil {
		return false
	}

	return !*f.OrchestratorReady && !*f.AdministratorReady
}

func (f *NodePublicationStateFlags) IsNodeCleanable() bool {
	if f.OrchestratorReady == nil || f.AdministratorReady == nil {
		return false
	}

	return *f.OrchestratorReady && *f.AdministratorReady
}

func (f *NodePublicationStateFlags) IsNodeCleaned() bool {
	if f.OrchestratorReady == nil || f.AdministratorReady == nil || f.ProvisionerReady == nil {
		return false
	}

	return *f.ProvisionerReady && *f.OrchestratorReady && *f.AdministratorReady
}

func (f *NodePublicationStateFlags) String() string {
	return fmt.Sprintf("OrchestratorReady: %s; AdministratorReady: %s; ProvisionerReady: %s",
		convert.PtrToString(f.OrchestratorReady), convert.PtrToString(f.AdministratorReady),
		convert.PtrToString(f.ProvisionerReady))
}

// NodePrep struct is deprecated and only here for backwards compatibility
type NodePrep struct {
	Enabled            bool           `json:"enabled"`
	NFS                NodePrepStatus `json:"nfs,omitempty"`
	NFSStatusMessage   string         `json:"nfsStatusMessage,omitempty"`
	ISCSI              NodePrepStatus `json:"iscsi,omitempty"`
	ISCSIStatusMessage string         `json:"iscsiStatusMessage,omitempty"`
}

type NodePrepStatus string

type HostSystem struct {
	OS       SystemOS `json:"os"`
	Services []string `json:"services,omitempty"`
}

type SystemOS struct {
	Distro  string `json:"distro"` // ubuntu/centos/rhel/windows
	Version string `json:"version"`
	Release string `json:"release,omitempty"`
}

type NodePrepBreadcrumb struct {
	TridentVersion string `json:"tridentVersion"`
	NFS            string `json:"nfs,omitempty"`
	ISCSI          string `json:"iscsi,omitempty"`
}

// Data structure and related interfaces to help iSCSI self-healing

// PortalInvalid is a data structure for iSCSI self-healing capturing Portal's invalid non-recoverable state
type PortalInvalid int8

const (
	NotInvalid PortalInvalid = iota
	MissingTargetIQN
	MissingMpathDevice
	DuplicatePortals
)

func (a PortalInvalid) String() string {
	switch a {
	case NotInvalid:
		return "not invalid"
	case MissingTargetIQN:
		return "missing target IQN"
	case MissingMpathDevice:
		return "missing multipath device"
	case DuplicatePortals:
		return "duplicate portals found"
	}

	return "unknown"
}

// ISCSIAction is a data structure for iSCSI self-healing actions
type ISCSIAction int8

const (
	NoAction ISCSIAction = iota
	Scan
	LoginScan
	LogoutLoginScan
)

func (a ISCSIAction) String() string {
	switch a {
	case NoAction:
		return "no action"
	case Scan:
		return "LUN scanning"
	case LoginScan:
		return "login and LUN scanning"
	case LogoutLoginScan:
		return "re-login and LUN scanning"
	}

	return "unknown"
}

/*
	Sessions {
		Info (map)
			Key: Portal (string)
			Value: <PortalInfo, LUNs, Remediation (ISCSIAction)>

	}

	PortalInfo {
		ISCSITargetIQN (string)
		Credentials (IscsiChapInfo) {
			UseCHAP	(bool)
			IscsiUsername
			IscsiInitiatorSecret
			IscsiTargetUsername
			IscsiTargetSecret (string)
		}
		SessionNumber (string)
		ReasonInvalid (PortalInvalid)
		LastAccessTime (time.Time)
		FirstIdentifiedStaleAt (time.Time)
		Source (string)
	}

	LUNs {
		Info (map)
			key: LUN (int32)
			value: VolumeID (string)
	}

e.g.
(Published Sessions)
[10.193.156.185]:
        PortalInfo: {ISCSITargetIQN:iqn.1992-08.com.netapp:sn.something1:vs.17 SessionNumber: Credentials:UseCHAP:true IscsiUsername:<REDACTED> IscsiInitiatorSecret:<REDACTED> IscsiTargetUsername:<REDACTED> IscsiTargetSecret:<REDACTED>  ReasonInvalid:not invalid LastAccessTime:2023-01-04 08:40:58.620794241 -0500 EST m=+1080.812296147 FirstIdentifiedStaleAt:0001-01-01 00:00:00 +0000 UTC Source:nodeStage}
        LUNInfo: {Info:map[0:pvc-be27afff-0054-4672-b796-0329fa870462]}

(Current Sessions)
[Portal: 10.193.156.185]:
         PortalInfo: {ISCSITargetIQN:iqn.1992-08.com.netapp:sn.something1:vs.17 SessionNumber:40 Credentials:UseCHAP:true IscsiUsername:<REDACTED> IscsiInitiatorSecret:<REDACTED> IscsiTargetUsername:<REDACTED> IscsiTargetSecret:<REDACTED>  ReasonInvalid:not invalid LastAccessTime:0001-01-01 00:00:00 +0000 UTC FirstIdentifiedStaleAt:0001-01-01 00:00:00 +0000 UTC Source:currentStatus}
        LUNInfo: {Info:map[0:]}
*/

type LUNData struct {
	LUN   int32
	VolID string
}

type LUNs struct {
	Info map[int32]string
}

// AddLUN adds a LUN to LUNs map
func (l *LUNs) AddLUN(m LUNData) {
	if l.Info == nil {
		l.Info = make(map[int32]string)
	}

	l.Info[m.LUN] = m.VolID
}

// RemoveLUN removes a given LUN from LUNs map
func (l *LUNs) RemoveLUN(x int32) {
	delete(l.Info, x)
}

// IsEmpty verifies whether there are any LUN entries in the map
func (l *LUNs) IsEmpty() bool {
	if l == nil || len(l.Info) == 0 {
		return true
	}

	return false
}

// AllLUNs returns a list of LUN Numbers.
func (l *LUNs) AllLUNs() []int32 {
	luns := make([]int32, 0, len(l.Info))
	for k := range l.Info {
		luns = append(luns, k)
	}

	return luns
}

// CheckLUNExists verifies whether the given LUN exists in LUNs map
func (l *LUNs) CheckLUNExists(x int32) bool {
	if _, ok := l.Info[x]; ok {
		return true
	}
	return false
}

// IdentifyMissingLUNs returns the missing LUNs i.e., existing in m but not in l.
func (l *LUNs) IdentifyMissingLUNs(m LUNs) []int32 {
	if l == nil || len(l.Info) == 0 {
		return m.AllLUNs()
	}

	if len(m.Info) == 0 {
		return []int32{}
	}

	var luns []int32
	for k := range m.Info {
		if !l.CheckLUNExists(k) {
			luns = append(luns, k)
		}
	}

	return luns
}

// VolumeID returns volume ID associated with a LUN.
func (l *LUNs) VolumeID(x int32) (string, error) {
	if volId, ok := l.Info[x]; ok {
		return volId, nil
	}

	return "", errors.NotFoundError("LUN not found")
}

func (l *LUNs) String() string {
	return fmt.Sprintf("LUNs: %v", l.AllLUNs())
}

type PortalInfo struct {
	ISCSITargetIQN         string
	SessionNumber          string // Should only be set when capturing current state of the Portal
	Credentials            IscsiChapInfo
	ReasonInvalid          PortalInvalid // A portal may be in an invalid state, if so then why?
	LastAccessTime         time.Time     // Time at which there was an attempt to self-heal session
	FirstIdentifiedStaleAt time.Time     // Time at which session was first identified to be stale
	Source                 string        // Source of the portal Info
}

// IsValid verifies if PortalInfo is valid or not
func (p *PortalInfo) IsValid() bool {
	if p.ReasonInvalid != NotInvalid {
		return false
	}
	return true
}

// HasTargetIQN verifies if target IQN is set or not
func (p *PortalInfo) HasTargetIQN() bool {
	if p.ISCSITargetIQN != "" {
		return true
	}
	return false
}

// CHAPInUse identifies whether CHAP is set or not
func (p *PortalInfo) CHAPInUse() bool {
	return p.Credentials.UseCHAP
}

// UpdateCHAPCredentials updates Portal's CHAP credentials
func (p *PortalInfo) UpdateCHAPCredentials(credentials IscsiChapInfo) {
	p.Credentials = credentials
}

// IsFirstIdentifiedStaleAtSet identifies if FirstIdentifiedStaleAt time is set or not
func (p *PortalInfo) IsFirstIdentifiedStaleAtSet() bool {
	return p.FirstIdentifiedStaleAt != time.Time{}
}

// ResetFirstIdentifiedStaleAt reset FirstIdentifiedStaleAt time to its zero value
func (p *PortalInfo) ResetFirstIdentifiedStaleAt() {
	p.FirstIdentifiedStaleAt = time.Time{}
}

// RecordChanges compares a given portal info with another portal info and record changes
func (p *PortalInfo) RecordChanges(m PortalInfo) string {
	var sb strings.Builder

	if p.ISCSITargetIQN != m.ISCSITargetIQN {
		sb.WriteString(fmt.Sprintf("TargetIQN changed from '%v' to '%v'.\n", p.ISCSITargetIQN, m.ISCSITargetIQN))
	}

	if p.SessionNumber != m.SessionNumber {
		sb.WriteString(fmt.Sprintf("Session number changed from '%v' to '%v'.\n", p.SessionNumber, m.SessionNumber))
	}

	if p.ReasonInvalid != m.ReasonInvalid {
		sb.WriteString(fmt.Sprintf("Reason invalid changed from '%v' to '%v'.\n", p.ReasonInvalid, m.ReasonInvalid))
	}

	if p.Credentials.UseCHAP != m.Credentials.UseCHAP {
		sb.WriteString(fmt.Sprintf("CHAP changed from '%v' to '%v'.\n", p.Credentials.UseCHAP, m.Credentials.
			UseCHAP))
	}

	if p.Credentials.IscsiUsername != m.Credentials.IscsiUsername ||
		p.Credentials.IscsiTargetUsername != m.Credentials.IscsiTargetUsername ||
		p.Credentials.IscsiInitiatorSecret != m.Credentials.IscsiInitiatorSecret ||
		p.Credentials.IscsiTargetSecret != m.Credentials.IscsiTargetSecret {
		sb.WriteString("CHAP credentials have changed.\n")
	}

	return sb.String()
}

func (p *PortalInfo) String() string {
	return fmt.Sprintf("iSCSITargetIQN: %v, useCHAP: %v, lastAccessTime: %v, firstIdentifiedStaleAt: %v, "+
		"sessionNumber: %v, reasonInvalid: %v, source: %v", p.ISCSITargetIQN, p.Credentials.UseCHAP, p.LastAccessTime,
		p.FirstIdentifiedStaleAt, p.SessionNumber, p.ReasonInvalid, p.Source)
}

type ISCSISessionData struct {
	PortalInfo  PortalInfo
	LUNs        LUNs
	Remediation ISCSIAction
}

type ISCSISessions struct {
	Info map[string]*ISCSISessionData
}

func NewISCSISessions() *ISCSISessions {
	return &ISCSISessions{
		Info: make(map[string]*ISCSISessionData),
	}
}

// IsEmpty identifies whether portal to LUN mapping is empty or not.
func (p *ISCSISessions) IsEmpty() bool {
	return p == nil || len(p.Info) == 0
}

// ISCSISessionData returns the PortalInfo and LUNInfo associated to a portal
func (p *ISCSISessions) ISCSISessionData(portal string) (*ISCSISessionData, error) {
	if p.IsEmpty() {
		return nil, errors.New("no iSCSI sessions exist")
	}

	if strings.TrimSpace(portal) == "" {
		return nil, errors.New("portal value cannot be empty")
	}

	if iSCSISessionData, found := p.Info[network.ParseHostportIP(portal)]; found {
		return iSCSISessionData, nil
	}

	return nil, errors.NotFoundError("portal not found")
}

// AddPortal creates a portal entry along with PortalInfo but without any LUNInfo
func (p *ISCSISessions) AddPortal(portal string, portalInfo PortalInfo) error {
	if p == nil {
		return errors.New("ISCSISession has not been initialized")
	}

	if strings.TrimSpace(portal) == "" {
		return errors.New("portal value cannot be empty")
	}

	if !portalInfo.HasTargetIQN() {
		return errors.New("portal info is missing target IQN")
	}

	if _, err := p.ISCSISessionData(portal); err == nil {
		return fmt.Errorf("unable to add new portal '%v' to the mapping; portal already exists", portal)
	}

	if p.Info == nil {
		p.Info = make(map[string]*ISCSISessionData)
	}

	var newLUNInfo LUNs
	newLUNInfo.Info = make(map[int32]string)

	iSCSISessionData := ISCSISessionData{
		PortalInfo: portalInfo,
		LUNs:       newLUNInfo,
	}
	p.Info[network.ParseHostportIP(portal)] = &iSCSISessionData

	return nil
}

// UpdateAndRecordPortalInfoChanges updates the portal information associated with the portal
// and identifies changes to the portal info (if any)
func (p *ISCSISessions) UpdateAndRecordPortalInfoChanges(portal string, portalInfo PortalInfo) (string, error) {
	var portalInfoChanges string

	if !portalInfo.HasTargetIQN() {
		return portalInfoChanges, errors.New("new portal info is missing target IQN")
	}

	iSCSISessionData, err := p.ISCSISessionData(portal)
	if err != nil {
		return portalInfoChanges, fmt.Errorf("unable to update portal '%v' info in the mapping; %w", portal, err)
	} else if iSCSISessionData == nil {
		// Initialize current Portal LUN data to an empty value so that it can be updated.
		iSCSISessionData = &ISCSISessionData{}
	}

	currentPortalInfo := iSCSISessionData.PortalInfo

	// Identify portal information that may have changed
	portalInfoChanges = currentPortalInfo.RecordChanges(portalInfo)

	if portalInfoChanges != "" {
		portalInfo.LastAccessTime = currentPortalInfo.LastAccessTime
		portalInfo.FirstIdentifiedStaleAt = currentPortalInfo.FirstIdentifiedStaleAt
		iSCSISessionData.PortalInfo = portalInfo
	}

	return portalInfoChanges, nil
}

// UpdateCHAPForPortal updates the CHAP information associated with the portal
func (p *ISCSISessions) UpdateCHAPForPortal(portal string, newCHAP IscsiChapInfo) error {
	iSCSISessionData, err := p.ISCSISessionData(portal)
	if err != nil {
		return fmt.Errorf("failed to update CHAP; unable to get portal info for '%v'; %v", portal, err)
	} else if iSCSISessionData == nil {
		return fmt.Errorf("failed to update CHAP; portal info not set for portal '%v'", portal)
	}

	// Ensure current portal information has target IQN
	if !iSCSISessionData.PortalInfo.HasTargetIQN() {
		return fmt.Errorf("failed to update CHAP; portal '%v' is missing Target IQN", portal)
	}

	// Update portal's CHAP information
	iSCSISessionData.PortalInfo.UpdateCHAPCredentials(newCHAP)

	return nil
}

// AddLUNToPortal adds a LUNInfo to a pre-existing portal entry in the map
func (p *ISCSISessions) AddLUNToPortal(portal string, lData LUNData) error {
	iSCSISessionData, err := p.ISCSISessionData(portal)
	if err != nil {
		return fmt.Errorf("unable to add LUN '%v' to the portal '%v' in mapping; %v", lData, portal, err)
	} else if iSCSISessionData == nil {
		return fmt.Errorf("failed to add LUN; portal info not set for portal '%v'", portal)
	}

	// Ensure current portal information has target IQN
	if !iSCSISessionData.PortalInfo.HasTargetIQN() {
		return fmt.Errorf("failed to add LUN; portal '%v' is missing Target IQN", portal)
	}

	iSCSISessionData.LUNs.AddLUN(lData)

	return nil
}

// RemoveLUNFromPortal removes a LUNInfo from the given portal mapping
// If it is the last LUNInfo corresponding to a portal, then portal is
// removed from the map as well
func (p *ISCSISessions) RemoveLUNFromPortal(portal string, lunID int32) {
	fields := LogFields{"portal": portal, "lunID": lunID}

	iSCSISessionData, err := p.ISCSISessionData(portal)
	if err != nil {
		Log().WithFields(fields).WithError(err).Debug("Failed to get session data for portal.")
		return
	} else if iSCSISessionData == nil {
		Log().WithFields(fields).Debug("No session data found for portal.")
		return
	}
	iSCSISessionData.LUNs.RemoveLUN(lunID)

	// If this is the last LUN, remove the portal entry
	if iSCSISessionData.LUNs.IsEmpty() {
		p.RemovePortal(portal)
	}
	Log().WithFields(fields).Debug("Removed LUN from portal.")
}

// RemovePortal removes portal (along with its PortalInfo and LUNInfo) from the map
func (p *ISCSISessions) RemovePortal(portal string) {
	if p != nil {
		delete(p.Info, network.ParseHostportIP(portal))
	}
}

// CheckPortalExists checks whether the portal is already in the map
func (p *ISCSISessions) CheckPortalExists(portal string) bool {
	if _, err := p.ISCSISessionData(portal); err != nil {
		return false
	}

	return true
}

// PortalInfo returns portal info for a given portal.
func (p *ISCSISessions) PortalInfo(portal string) (*PortalInfo, error) {
	iSCSISessionData, err := p.ISCSISessionData(portal)
	if err != nil {
		return nil, fmt.Errorf("unable to get portal info for portal '%v' in mapping; %v", portal, err)
	} else if iSCSISessionData == nil {
		return nil, fmt.Errorf("failed to get portal info; portal info not set for portal '%v'", portal)
	}

	return &iSCSISessionData.PortalInfo, nil
}

// LUNInfo returns LUNInfo for a given portal.
func (p *ISCSISessions) LUNInfo(portal string) (*LUNs, error) {
	iSCSISessionData, err := p.ISCSISessionData(portal)
	if err != nil {
		return nil, fmt.Errorf("unable to get LUN info for portal '%v' in mapping; %v", portal, err)
	} else if iSCSISessionData == nil {
		return nil, fmt.Errorf("failed to get LUN info; portal & LUN info not set for portal '%v'", portal)
	}

	return &iSCSISessionData.LUNs, nil
}

// LUNsForPortal returns the list of LUNs associated with this portal
func (p *ISCSISessions) LUNsForPortal(portal string) ([]int32, error) {
	iSCSISessionData, err := p.ISCSISessionData(portal)
	if err != nil {
		return nil, fmt.Errorf("unable to get LUNs for portal '%v' in mapping; %v", portal, err)
	} else if iSCSISessionData == nil {
		return nil, fmt.Errorf("failed to get LUNs; portal & LUN info not set for portal '%v'", portal)
	}

	return iSCSISessionData.LUNs.AllLUNs(), nil
}

// VolumeIDForPortal to get any valid volume ID behind a given portal.
func (p *ISCSISessions) VolumeIDForPortal(portal string) (string, error) {
	iSCSISessionData, err := p.ISCSISessionData(portal)
	if err != nil {
		return "", fmt.Errorf("unable to get volume ID for portal '%v' in mapping; %v", portal, err)
	} else if iSCSISessionData == nil {
		return "", fmt.Errorf("failed to get volume ID; portal & LUN info not set for portal '%v'", portal)
	}

	for _, volID := range iSCSISessionData.LUNs.Info {
		if volID != "" {
			return volID, nil
		}
	}

	return "", fmt.Errorf("no volume ID found for the portal: %v", portal)
}

// VolumeIDForPortalAndLUN to get any valid volume ID behind a given portal.
func (p *ISCSISessions) VolumeIDForPortalAndLUN(portal string, lunID int32) (string, error) {
	if portal == "" {
		return "", fmt.Errorf("empty portal '%s' specified", portal)
	} else if lunID < 0 {
		return "", fmt.Errorf("invalid lunID '%v' specified", lunID)
	}

	iSCSISessionData, err := p.ISCSISessionData(portal)
	if err != nil {
		return "", fmt.Errorf("unable to get volume ID for portal '%s' in mapping; %v", portal, err)
	} else if iSCSISessionData == nil {
		return "", fmt.Errorf("failed to get volume ID; portal & LUN info not set for portal '%s'", portal)
	}

	volumeID, err := iSCSISessionData.LUNs.VolumeID(lunID)
	if err != nil {
		// Published sessions should always have a Volume GUID.
		return "", fmt.Errorf("no volume ID for lun ID: %v; %w", lunID, err)
	}

	return volumeID, nil
}

// ResetPortalRemediationValue resets remediation information associated with the portal
func (p *ISCSISessions) ResetPortalRemediationValue(portal string) error {
	iSCSISessionData, err := p.ISCSISessionData(portal)
	if err != nil {
		return fmt.Errorf("failed to update remediation value; unable to get portal info for '%v'; %v", portal, err)
	} else if iSCSISessionData == nil {
		return fmt.Errorf("failed to update remediation value; portal info not set for portal '%v'", portal)
	}

	iSCSISessionData.Remediation = NoAction

	return nil
}

// ResetAllRemediationValues resets remediation information associated with all the portals
func (p *ISCSISessions) ResetAllRemediationValues() error {
	if p.IsEmpty() {
		return nil
	}

	var sb strings.Builder
	for portal := range p.Info {
		if err := p.ResetPortalRemediationValue(portal); err != nil {
			sb.WriteString(fmt.Sprintf("\n%v", err))
		}
	}

	errVal := sb.String()
	if errVal != "" {
		return errors.New(errVal)
	}

	return nil
}

func (p *ISCSISessions) GeneratePublishInfo(portal string) (*VolumePublishInfo, error) {
	iSCSISessionData, err := p.ISCSISessionData(portal)
	if err != nil {
		return nil, fmt.Errorf("unable to generate publish info for portal '%v' in mapping; %v", portal, err)
	} else if iSCSISessionData == nil {
		return nil, fmt.Errorf("failed to generate publish info; portal & LUN info not set for portal '%v'",
			portal)
	}

	// Ensure current portal information has target IQN
	if !iSCSISessionData.PortalInfo.HasTargetIQN() {
		return nil, fmt.Errorf("cannot generate publish info; portal '%v' is missing target IQN", portal)
	}

	// Trident will Scan for all LUNs in this portal after a Login. As a result, this LUN ID is only used during Login
	// to simulate a valid CSI request.
	var lunID int32
	sessionLUNs := iSCSISessionData.LUNs.AllLUNs()
	if len(sessionLUNs) > 0 {
		lunID = sessionLUNs[crypto.RandomNumber(len(sessionLUNs))]
	}

	return &VolumePublishInfo{
		VolumeAccessInfo: VolumeAccessInfo{
			IscsiAccessInfo: IscsiAccessInfo{
				IscsiLunNumber:    lunID,
				IscsiTargetIQN:    iSCSISessionData.PortalInfo.ISCSITargetIQN,
				IscsiChapInfo:     iSCSISessionData.PortalInfo.Credentials,
				IscsiTargetPortal: portal,
			},
		},
	}, nil
}

// String prints values of the map
func (p *ISCSISessions) String() string {
	if p.IsEmpty() {
		return "empty portal to LUN mapping"
	}

	var sb strings.Builder
	for portal, iSCSISessionData := range p.Info {
		if strings.TrimSpace(portal) == "" {
			sb.WriteString("\n[Portal: portal value missing]:")

			if iSCSISessionData != nil {
				sb.WriteString(fmt.Sprintf("\n\tPortalInfo: %+v \n\tLUNInfo: %+v",
					iSCSISessionData.PortalInfo, iSCSISessionData.LUNs))
			}
		} else if iSCSISessionData == nil {
			sb.WriteString(fmt.Sprintf("\n[Portal: %v]: session information is missing", portal))
		} else {
			sb.WriteString(fmt.Sprintf("\n[Portal: %v]: \n\tPortalInfo: %+v \n\tLUNInfo: %+v",
				portal, iSCSISessionData.PortalInfo, iSCSISessionData.LUNs))
		}
	}

	return sb.String()
}

// GoString prints Go-syntax representation of the map
func (p *ISCSISessions) GoString() string {
	return p.String()
}

// MountPoint represents a single line in /proc/mounts or /etc/fstab.
type MountPoint struct {
	Device string
	Path   string
	Type   string
	Opts   []string
	Freq   int
	Pass   int
}

// MountInfo represents a single line in /proc/self/mountinfo.
type MountInfo struct {
	MountId      int
	ParentId     int
	DeviceId     string
	Root         string
	MountPoint   string
	MountOptions []string
	FsType       string
	MountSource  string
	SuperOptions []string
}

func GenerateVolumePublishName(volumeID, nodeID string) string {
	return fmt.Sprintf("%s.%s", volumeID, nodeID)
}

// TODO: Refine these request and response objects.
type GraftAttachmentRequest struct {
	VolumeAccessInfo `json:"volumeAccessInfo"`
	VolumeName       string          `json:"volumeName"`
	Protocol         config.Protocol `json:"protocol"`
}

type GraftAttachmentResponse struct {
	VolumeAccessInfo `json:"volumeAccessInfo"`
	VolumeName       string          `json:"volumeName"`
	Protocol         config.Protocol `json:"protocol"`
}

type PruneAttachmentRequest struct {
	VolumeAccessInfo `json:"volumeAccessInfo"`
	VolumeName       string          `json:"volumeName"`
	Protocol         config.Protocol `json:"protocol"`
}

type PruneAttachmentResponse struct {
	VolumeAccessInfo `json:"volumeAccessInfo"`
	VolumeName       string          `json:"volumeName"`
	Protocol         config.Protocol `json:"protocol"`
}

// AttachmentInfo describes the result of a GraftAttachment/PruneAttachment operation: the
// (possibly healed) publish info for the volume, and the SCSI device discovered for the LUN,
// if any.
type AttachmentInfo struct {
	*VolumePublishInfo `json:"volumePublishInfo"`
	*ScsiDeviceInfo    `json:"scsiDeviceInfo,omitempty"`
}
