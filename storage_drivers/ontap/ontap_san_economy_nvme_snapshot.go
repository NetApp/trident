// Copyright 2026 NetApp, Inc. All Rights Reserved.

package ontap

import (
	"context"
	"fmt"
	"strings"
	"sync"

	tridentconfig "github.com/netapp/trident/config"
	. "github.com/netapp/trident/logging"
	"github.com/netapp/trident/pkg/capacity"
	"github.com/netapp/trident/pkg/convert"
	"github.com/netapp/trident/storage"
	drivers "github.com/netapp/trident/storage_drivers"
	"github.com/netapp/trident/storage_drivers/ontap/api"
	"github.com/netapp/trident/utils/errors"
)

// Snapshots of an economy NVMe volume are namespace clones that live next to the volume's namespace in the same
// Flexvol, named <volume>_snapshot_<snapshot>. This is the same layout the iSCSI economy driver uses for its snap-LUNs,
// except that the volume name is used verbatim, so that volumes a-b and a_b never share snapshots.
//
// Unlike LUNs, namespaces cannot be renamed on unified ONTAP, so a restore overwrites the volume's namespace in place
// instead of swapping a copy into its name.

// CreateClone creates a volume clone
func (d *NVMeEconomyStorageDriver) CreateClone(
	ctx context.Context, sourceVolConfig, cloneVolConfig *storage.VolumeConfig, _ storage.Pool,
) error {
	source := cloneVolConfig.CloneSourceVolumeInternal
	name := cloneVolConfig.InternalName
	snapshot := cloneVolConfig.CloneSourceSnapshotInternal

	fields := LogFields{
		"Method":            "CreateClone",
		"Type":              "NVMeEconomyStorageDriver",
		"name":              name,
		"source":            source,
		"snapshot":          snapshot,
		"qosPolicy":         cloneVolConfig.QosPolicy,
		"adaptiveQosPolicy": cloneVolConfig.AdaptiveQosPolicy,
		"LUKSEncryption":    cloneVolConfig.LUKSEncryption,
	}
	Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> CreateClone")
	defer Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< CreateClone")

	// ONTAP has no QoS policy at the namespace layer, and one on the Flexvol would affect every volume in it.
	if cloneVolConfig.QosPolicy != "" || cloneVolConfig.AdaptiveQosPolicy != "" {
		return errors.UnsupportedError("QoS policies are not supported for NVMe volumes by backend type " + d.Name())
	}

	// Ensure namespace name isn't too long
	if len(name) > maxLunNameLength {
		return fmt.Errorf("volume %s name exceeds the limit of %d characters", name, maxLunNameLength)
	}

	// A volume with such a name could not be told apart from a snapshot of another volume.
	if isSnapshotNamespace(name + "_") {
		return fmt.Errorf("volume name %s is reserved for snapshots", name)
	}

	sourceInternalID := ""
	if sourceVolConfig != nil {
		sourceInternalID = sourceVolConfig.InternalID
	}

	// A clone from a snapshot is a clone of the snapshot's namespace.
	if snapshot != "" {
		source = d.getSnapshotNamespaceName(source, snapshot)
	}

	clone, cloneExists, err := d.createNamespaceClone(ctx, name, source, sourceInternalID, cloneVolConfig)
	if err != nil {
		return err
	}

	// The clone's config starts as a copy of the source's, so replace everything that identifies the source.
	cloneVolConfig.AccessInfo.NVMeSubsystemNQN = ""
	cloneVolConfig.AccessInfo.NVMeSubsystemUUID = ""
	if err = d.saveNamespaceOnVolConfig(ctx, cloneVolConfig, clone); err != nil {
		return err
	}
	saveOntapAutosizeOnVolConfig(cloneVolConfig, d.Config.OntapAutosizePolicy)

	if cloneExists {
		return drivers.NewVolumeExistsError(name)
	}
	return nil
}

// getSnapshotNamespaceName returns the name of the namespace that holds a snapshot of the volume.
func (d *NVMeEconomyStorageDriver) getSnapshotNamespaceName(internalVolName, snapName string) string {
	return internalVolName + d.helper.getInternalSnapshotName(snapName)
}

// getCloneComment returns the comment for a clone of a namespace with the given comment. The file system type comes
// from the source. In Docker context the volume config has neither it nor the LUKS setting, so both are read from the
// comment, and the LUKS setting is saved on the volume config.
func (d *NVMeEconomyStorageDriver) getCloneComment(
	ctx context.Context, sourceComment string, cloneVolConfig *storage.VolumeConfig,
) (string, error) {
	fstype := cloneVolConfig.FileSystem
	if sourceComment != "" {
		nsAttrs, err := d.ParseNVMeNamespaceCommentString(ctx, sourceComment)
		if err != nil {
			Logc(ctx).WithError(err).Warn("Could not parse the comment of the source namespace.")
		}
		if nsAttrs[nsAttributeFSType] != "" {
			fstype = nsAttrs[nsAttributeFSType]
		}
		if cloneVolConfig.LUKSEncryption == "" {
			cloneVolConfig.LUKSEncryption = nsAttrs[nsAttributeLUKS]
		}
	}

	return d.createNVMeNamespaceCommentString(ctx, map[string]string{
		nsAttributeFSType:    fstype,
		nsAttributeLUKS:      cloneVolConfig.LUKSEncryption,
		nsAttributeDriverCtx: string(d.Config.DriverContext),
	}, nsMaxCommentLength)
}

// createNamespaceClone clones the namespace named source into a new namespace named cloneName in the same Flexvol. It
// returns true if the clone was already there from an earlier attempt, in which case that attempt is completed.
// cloneVolConfig is nil if the clone is a snapshot, which keeps the comment of its source.
func (d *NVMeEconomyStorageDriver) createNamespaceClone(
	ctx context.Context, cloneName, source, sourceInternalID string, cloneVolConfig *storage.VolumeConfig,
) (*api.NVMeNamespace, bool, error) {
	fields := LogFields{
		"Method":           "createNamespaceClone",
		"Type":             "NVMeEconomyStorageDriver",
		"cloneName":        cloneName,
		"source":           source,
		"sourceInternalID": sourceInternalID,
	}
	Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> createNamespaceClone")
	defer Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< createNamespaceClone")

	// PRELIMINARY check to determine which Flexvol contains the source, and so which lock to acquire.
	sourceNamespace, err := d.findNamespace(ctx, source, sourceInternalID)
	if err != nil {
		return nil, false, fmt.Errorf("error checking for existing source namespace: %w", err)
	}
	if sourceNamespace == nil {
		return nil, false, errors.NotFoundError("source namespace %s does not exist", source)
	}
	flexvol := sourceNamespace.VolumeName

	// Lock the source Flexvol to ensure atomic clone and resize operations
	lockedFlexvol := d.lockFlexvol(flexvol)
	defer lockedFlexvol.Unlock()

	// RE-VALIDATE: the source could have been deleted or resized after the preliminary check.
	sourceNamespace, err = d.findNamespace(ctx, source, createNamespacePath(flexvol, source))
	if err != nil {
		return nil, false, fmt.Errorf("error re-checking for existing source namespace: %w", err)
	}
	if sourceNamespace == nil {
		return nil, false, errors.NotFoundError("source namespace %s does not exist", source)
	}

	comment := sourceNamespace.Comment
	if cloneVolConfig != nil {
		if comment, err = d.getCloneComment(ctx, comment, cloneVolConfig); err != nil {
			return nil, false, err
		}
	}

	existingClone, err := d.findNamespace(ctx, cloneName, "")
	if err != nil {
		return nil, false, fmt.Errorf("error checking for existing destination namespace: %w", err)
	}
	if existingClone != nil {
		// A clone always lives in the Flexvol of its source, so a namespace anywhere else is a different volume.
		if existingClone.VolumeName != flexvol {
			return nil, false, fmt.Errorf("destination namespace %s already exists in Flexvol %s", cloneName,
				existingClone.VolumeName)
		}
		if err = d.finishNamespaceClone(ctx, flexvol, existingClone, comment); err != nil {
			return nil, false, err
		}
		return existingClone, true, nil
	}

	sourceSizeBytes, err := getNamespaceSizeBytes(sourceNamespace)
	if err != nil {
		return nil, false, err
	}

	shouldLimitFlexvolSize, flexvolSizeLimit, checkFlexvolSizeLimitsError := CheckVolumePoolSizeLimits(
		ctx, sourceSizeBytes, &d.Config)
	if checkFlexvolSizeLimitsError != nil {
		return nil, false, checkFlexvolSizeLimitsError
	}

	if shouldLimitFlexvolSize {
		sizeWithRequest, _, flexvolSizeErr := d.getOptimalSizeForFlexvol(ctx, flexvol, sourceSizeBytes)
		if flexvolSizeErr != nil {
			return nil, false, fmt.Errorf("could not calculate optimal Flexvol size; %w", flexvolSizeErr)
		}
		if sizeWithRequest > flexvolSizeLimit {
			return nil, false, errors.UnsupportedCapacityRangeError(fmt.Errorf(
				"requested size %d would exceed the pool size limit %d", sourceSizeBytes, flexvolSizeLimit))
		}
	}

	clone, err := d.cloneNamespace(ctx, flexvol, sourceNamespace.Name, cloneName, comment)
	if err != nil {
		return nil, false, err
	}
	return clone, false, nil
}

// cloneNamespace clones the namespace at sourcePath, which may be inside a snapshot of the Flexvol, and grows the
// Flexvol to fit. Callers must hold the Flexvol lock before calling this method.
func (d *NVMeEconomyStorageDriver) cloneNamespace(
	ctx context.Context, flexvol, sourcePath, cloneName, comment string,
) (*api.NVMeNamespace, error) {
	clonePath := createNamespacePath(flexvol, cloneName)

	if err := d.API.NVMeNamespaceCloneCreate(ctx, clonePath, sourcePath); err != nil {
		return nil, err
	}

	clone, err := api.WaitForNVMeNamespaceToExist(ctx, d.API, clonePath, true)
	if err != nil {
		return nil, err
	}

	if err = d.finishNamespaceClone(ctx, flexvol, clone, comment); err != nil {
		return nil, err
	}
	return clone, nil
}

// finishNamespaceClone gives a clone the attributes of its source and resizes the Flexvol to fit it. An empty comment
// is ignored. Callers must hold the Flexvol lock before calling this method.
func (d *NVMeEconomyStorageDriver) finishNamespaceClone(
	ctx context.Context, flexvol string, clone *api.NVMeNamespace, comment string,
) error {
	// Publish reads the file system type and LUKS setting back out of the comment in Docker context.
	if comment != "" && clone.Comment != comment {
		if err := d.API.NVMeNamespaceSetComment(ctx, clone.Name, comment); err != nil {
			return fmt.Errorf("error saving attributes for namespace %s: %w", clone.Name, err)
		}
	}

	// Grow or shrink the Flexvol as needed
	return d.resizeFlexvol(ctx, flexvol, 0, true)
}

// CanSnapshot determines whether a snapshot as specified in the provided snapshot config may be taken.
func (d *NVMeEconomyStorageDriver) CanSnapshot(
	_ context.Context, _ *storage.SnapshotConfig, _ *storage.VolumeConfig,
) error {
	return nil
}

// GetSnapshot gets a snapshot.  To distinguish between an API error reading the snapshot
// and a non-existent snapshot, this method may return (nil, nil).
func (d *NVMeEconomyStorageDriver) GetSnapshot(
	ctx context.Context, snapConfig *storage.SnapshotConfig, volConfig *storage.VolumeConfig,
) (*storage.Snapshot, error) {
	fields := LogFields{
		"Method":       "GetSnapshot",
		"Type":         "NVMeEconomyStorageDriver",
		"snapshotName": snapConfig.InternalName,
		"volumeName":   snapConfig.VolumeInternalName,
	}
	Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> GetSnapshot")
	defer Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< GetSnapshot")

	snapNamespaceName := d.getSnapshotNamespaceName(snapConfig.VolumeInternalName, snapConfig.InternalName)

	// A snapshot is always in the Flexvol of its volume, so the volume's internal ID says where to look.
	snapNamespace, err := d.findNamespace(ctx, snapNamespaceName, volConfig.InternalID)
	if err != nil {
		Logc(ctx).WithError(err).Errorf("Error checking for existing snapshot namespace %s.", snapNamespaceName)
		return nil, err
	}
	if snapNamespace == nil {
		return nil, nil
	}

	return newSnapshotFromNamespace(snapConfig, snapNamespace)
}

// newSnapshotFromNamespace returns the snapshot held by a snapshot namespace.
func newSnapshotFromNamespace(
	snapConfig *storage.SnapshotConfig, snapNamespace *api.NVMeNamespace,
) (*storage.Snapshot, error) {
	sizeBytes, err := convert.ToPositiveInt64(snapNamespace.Size)
	if err != nil {
		return nil, fmt.Errorf("%v is an invalid volume size: %w", snapNamespace.Size, err)
	}

	return &storage.Snapshot{
		Config:    snapConfig,
		Created:   snapNamespace.CreateTime,
		SizeBytes: sizeBytes,
		State:     storage.SnapshotStateOnline,
	}, nil
}

// GetSnapshots returns the list of snapshots associated with the specified volume.
func (d *NVMeEconomyStorageDriver) GetSnapshots(
	ctx context.Context, volConfig *storage.VolumeConfig,
) ([]*storage.Snapshot, error) {
	fields := LogFields{
		"Method":             "GetSnapshots",
		"Type":               "NVMeEconomyStorageDriver",
		"internalVolumeName": volConfig.InternalName,
		"volumeName":         volConfig.Name,
	}
	Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> GetSnapshots")
	defer Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< GetSnapshots")

	namespace, err := d.findNamespace(ctx, volConfig.InternalName, volConfig.InternalID)
	if err != nil {
		Logc(ctx).WithError(err).Errorf("Error checking for existing namespace %s", volConfig.InternalName)
		return nil, err
	}
	if namespace == nil {
		return nil, errors.NotFoundError("namespace %s does not exist", volConfig.InternalName)
	}

	// The pattern is <volume>_snapshot_* in the volume's own Flexvol.
	snapPathPattern := createNamespacePath(namespace.VolumeName, d.getSnapshotNamespaceName(volConfig.InternalName, "*"))

	snapNamespaces, err := d.API.NVMeNamespaceList(ctx, snapPathPattern)
	if err != nil {
		return nil, fmt.Errorf("error enumerating snapshots: %w", err)
	}

	Logc(ctx).Debugf("Found %v snapshots.", len(snapNamespaces))
	snapshots := make([]*storage.Snapshot, 0)

	for _, snapNamespace := range snapNamespaces {
		// Only namespaces that are snapshots of this volume belong in the list; skip anything else.
		snapName, isSnapshot := strings.CutPrefix(
			d.helper.GetInternalVolumeNameFromPath(snapNamespace.Name), volConfig.InternalName+snapshotNameSeparator)
		if !isSnapshot || snapName == "" {
			continue
		}

		snapshot, err := newSnapshotFromNamespace(&storage.SnapshotConfig{
			Version:            tridentconfig.OrchestratorAPIVersion,
			Name:               snapName,
			InternalName:       snapName,
			VolumeName:         volConfig.Name,
			VolumeInternalName: volConfig.InternalName,
		}, snapNamespace)
		if err != nil {
			return nil, err
		}
		snapshots = append(snapshots, snapshot)
	}
	return snapshots, nil
}

// CreateSnapshot creates a snapshot for the given volume.
func (d *NVMeEconomyStorageDriver) CreateSnapshot(
	ctx context.Context, snapConfig *storage.SnapshotConfig, volConfig *storage.VolumeConfig,
) (*storage.Snapshot, error) {
	fields := LogFields{
		"Method":       "CreateSnapshot",
		"Type":         "NVMeEconomyStorageDriver",
		"snapshotName": snapConfig.InternalName,
		"volumeName":   snapConfig.VolumeInternalName,
	}
	Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> CreateSnapshot")
	defer Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< CreateSnapshot")

	snapNamespaceName := d.getSnapshotNamespaceName(snapConfig.VolumeInternalName, snapConfig.InternalName)

	// The snapshot is a clone of the volume's namespace
	snapNamespace, _, err := d.createNamespaceClone(
		ctx, snapNamespaceName, snapConfig.VolumeInternalName, volConfig.InternalID, nil,
	)
	if err != nil {
		return nil, fmt.Errorf("could not create snapshot: %w", err)
	}

	snapshot, err := newSnapshotFromNamespace(snapConfig, snapNamespace)
	if err != nil {
		return nil, err
	}

	Logc(ctx).WithFields(LogFields{
		"snapshotName": snapConfig.InternalName,
		"volumeName":   snapConfig.VolumeInternalName,
	}).Info("Snapshot created.")

	return snapshot, nil
}

// RestoreSnapshot restores a volume (in place) from a snapshot. The volume's namespace is overwritten with a clone of
// the snapshot's namespace, so it keeps its UUID and its subsystem mappings.
func (d *NVMeEconomyStorageDriver) RestoreSnapshot(
	ctx context.Context, snapConfig *storage.SnapshotConfig, volConfig *storage.VolumeConfig,
) error {
	volNamespaceName := snapConfig.VolumeInternalName
	snapNamespaceName := d.getSnapshotNamespaceName(snapConfig.VolumeInternalName, snapConfig.InternalName)

	fields := LogFields{
		"Method":       "RestoreSnapshot",
		"Type":         "NVMeEconomyStorageDriver",
		"snapshotName": snapConfig.InternalName,
		"volumeName":   snapConfig.VolumeInternalName,
	}
	Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> RestoreSnapshot")
	defer Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< RestoreSnapshot")

	// PRELIMINARY check to determine which Flexvol contains the volume, and so which lock to acquire.
	volNamespace, err := d.findNamespace(ctx, volNamespaceName, volConfig.InternalID)
	if err != nil {
		Logc(ctx).WithError(err).Errorf("Error checking for existing volume namespace %s", volNamespaceName)
		return err
	}
	if volNamespace == nil {
		return errors.NotFoundError("volume namespace %s does not exist", volNamespaceName)
	}
	bucketVol := volNamespace.VolumeName

	lockedFlexvol := d.lockFlexvol(bucketVol)
	defer lockedFlexvol.Unlock()

	// RE-VALIDATE: the volume could have been deleted or resized after the preliminary check.
	volNamespace, err = d.findNamespace(ctx, volNamespaceName, createNamespacePath(bucketVol, volNamespaceName))
	if err != nil {
		Logc(ctx).WithError(err).Errorf("Error re-checking for existing volume namespace %s", volNamespaceName)
		return err
	}
	if volNamespace == nil {
		return errors.NotFoundError("volume namespace %s does not exist", volNamespaceName)
	}

	// Check to see if the snapshot namespace exists. It must be in the same Flexvol to be a clone source.
	snapNamespace, err := d.findNamespace(ctx, snapNamespaceName, createNamespacePath(bucketVol, snapNamespaceName))
	if err != nil {
		Logc(ctx).WithError(err).Errorf("Error checking for existing snapshot namespace %s", snapNamespaceName)
		return err
	}
	if snapNamespace == nil {
		return errors.NotFoundError("snapshot namespace %s does not exist", snapNamespaceName)
	}

	// Determine the size to keep before any data is touched.
	volSizeBytes, err := d.getSizeToKeepOnRestore(ctx, volConfig, volNamespace)
	if err != nil {
		return err
	}

	// Overwrite the volume namespace with a clone of the snapshot namespace
	if err = d.API.NVMeNamespaceRestoreFromClone(ctx, volNamespace.UUID, snapNamespace.Name); err != nil {
		return fmt.Errorf("could not restore namespace %s from snapshot namespace %s: %w", volNamespace.Name,
			snapNamespace.Name, err)
	}

	restoredNamespace, err := api.WaitForNVMeNamespaceToExist(ctx, d.API, volNamespace.Name, true)
	if err != nil {
		return fmt.Errorf("could not get restored namespace %s: %w", volNamespace.Name, err)
	}
	if restoredNamespace.UUID != volNamespace.UUID {
		return fmt.Errorf("UUID of namespace %s changed from %s to %s during restore", volNamespace.Name,
			volNamespace.UUID, restoredNamespace.UUID)
	}

	// The comment is not among the properties that ONTAP preserves when it overwrites a namespace. An earlier restore
	// may have failed before it could save the comment again, but the snapshot has a copy.
	comment := volNamespace.Comment
	if comment == "" {
		comment = snapNamespace.Comment
	}
	if comment != "" && restoredNamespace.Comment != comment {
		if err = d.API.NVMeNamespaceSetComment(ctx, volNamespace.Name, comment); err != nil {
			return fmt.Errorf("error saving attributes for namespace %s: %w", volNamespace.Name, err)
		}
	}

	// The restored namespace has the size of the snapshot, so grow it back if the volume was resized since.
	restoredSizeBytes, err := getNamespaceSizeBytes(restoredNamespace)
	if err != nil {
		return err
	}
	if restoredSizeBytes < volSizeBytes {
		if err = d.resizeFlexvol(ctx, bucketVol, volSizeBytes-restoredSizeBytes, true); err != nil {
			return err
		}
		newSize, sizeErr := convert.Uint64ToInt64(volSizeBytes)
		if sizeErr != nil {
			return fmt.Errorf("invalid volume size: %w", sizeErr)
		}
		if err = d.API.NVMeNamespaceSetSize(ctx, volNamespace.UUID, newSize); err != nil {
			return fmt.Errorf("could not resize restored namespace %s: %w", volNamespace.Name, err)
		}
	}

	return nil
}

// getSizeToKeepOnRestore returns the size that a volume's namespace must have after a restore. This is the larger of
// the current and the configured size, because an earlier restore may have failed before it could grow the namespace
// back.
func (d *NVMeEconomyStorageDriver) getSizeToKeepOnRestore(
	ctx context.Context, volConfig *storage.VolumeConfig, volNamespace *api.NVMeNamespace,
) (uint64, error) {
	currentSizeBytes, err := getNamespaceSizeBytes(volNamespace)
	if err != nil {
		return 0, err
	}

	if volConfig.Size == "" {
		return currentSizeBytes, nil
	}
	configuredSize, err := capacity.ToBytes(volConfig.Size)
	if err != nil {
		return 0, fmt.Errorf("could not convert volume size %s: %w", volConfig.Size, err)
	}
	configuredSizeBytes, err := convert.ToUint64(configuredSize)
	if err != nil {
		return 0, fmt.Errorf("%v is an invalid volume size: %w", volConfig.Size, err)
	}
	configuredSizeBytes = incrementWithLUKSMetadataIfLUKSEnabled(ctx, configuredSizeBytes, volConfig.LUKSEncryption)

	return max(currentSizeBytes, configuredSizeBytes), nil
}

// DeleteSnapshot deletes a snapshot of a volume. Only the snapshot's namespace is deleted, never the Flexvol, which
// other volumes share.
func (d *NVMeEconomyStorageDriver) DeleteSnapshot(
	ctx context.Context, snapConfig *storage.SnapshotConfig, volConfig *storage.VolumeConfig,
) error {
	fields := LogFields{
		"Method":                "DeleteSnapshot",
		"Type":                  "NVMeEconomyStorageDriver",
		"snapshotName":          snapConfig.InternalName,
		"volumeName":            snapConfig.VolumeInternalName,
		"snapConfig.VolumeName": snapConfig.VolumeName,
	}
	Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> DeleteSnapshot")
	defer Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< DeleteSnapshot")

	snapNamespaceName := d.getSnapshotNamespaceName(snapConfig.VolumeInternalName, snapConfig.InternalName)

	// PRELIMINARY check to determine which Flexvol contains the snapshot, and so which lock to acquire.
	snapNamespace, err := d.findNamespace(ctx, snapNamespaceName, volConfig.InternalID)
	if err != nil {
		Logc(ctx).WithError(err).Errorf("Error checking for existing namespace %s", snapNamespaceName)
		return err
	}
	if snapNamespace == nil {
		return errors.NotFoundError("snapshot namespace %s does not exist", snapNamespaceName)
	}
	bucketVol := snapNamespace.VolumeName

	lockedFlexvol := d.lockFlexvol(bucketVol)
	defer lockedFlexvol.Unlock()

	// RE-VALIDATE: a concurrent delete could have removed the snapshot after the preliminary check.
	snapNamespace, err = d.findNamespace(ctx, snapNamespaceName, createNamespacePath(bucketVol, snapNamespaceName))
	if err != nil {
		Logc(ctx).WithError(err).Errorf("Error re-checking for existing namespace %s", snapNamespaceName)
		return err
	}
	if snapNamespace == nil {
		return errors.NotFoundError("snapshot namespace %s does not exist", snapNamespaceName)
	}

	if err = d.API.NVMeNamespaceDelete(ctx, snapNamespace.Name, false); err != nil {
		Logc(ctx).WithField("namespace", snapNamespace.Name).WithError(err).Error("Snapshot namespace delete failed.")
		return fmt.Errorf("error deleting snapshot: %w", err)
	}

	// The snapshot is gone, so failing to reclaim its space must not fail the delete. The next operation that resizes
	// the Flexvol will catch up.
	if err = d.resizeFlexvol(ctx, bucketVol, 0, false); err != nil {
		Logc(ctx).WithField("flexvol", bucketVol).WithError(err).Warn("Could not resize Flexvol after snapshot delete.")
	}

	return nil
}

// deleteAllSnapshots deletes every snapshot of a volume. DeleteSnapshot acquires the Flexvol lock, so callers must not
// hold it.
func (d *NVMeEconomyStorageDriver) deleteAllSnapshots(ctx context.Context, volConfig *storage.VolumeConfig) error {
	snapshots, err := d.GetSnapshots(ctx, volConfig)
	if err != nil {
		return err
	}
	for _, snapshot := range snapshots {
		if err = d.DeleteSnapshot(ctx, snapshot.Config, volConfig); err != nil && !errors.IsNotFoundError(err) {
			return err
		}
	}
	return nil
}

// GetGroupSnapshotTarget returns a set of information about the target of a group snapshot.
// This information is used to gather information in a consistent way across storage drivers.
func (d *NVMeEconomyStorageDriver) GetGroupSnapshotTarget(
	ctx context.Context, volConfigs []*storage.VolumeConfig,
) (*storage.GroupSnapshotTargetInfo, error) {
	fields := LogFields{
		"Method": "GetGroupSnapshotTarget",
		"Type":   "NVMeEconomyStorageDriver",
	}
	Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> GetGroupSnapshotTarget")
	defer Logd(ctx, d.Name(),
		d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< GetGroupSnapshotTarget")

	targetType := PersonalityUnified
	if d.Config.Flags != nil && d.Config.Flags[FlagPersonality] != "" {
		targetType = d.Config.Flags[FlagPersonality]
	}
	targetUUID := d.API.GetSVMUUID()

	// For this driver, there can be 1-many volume configs per source name.
	// Construct a set of unique bucket volume IDs to volume names to configs for the group snapshot.
	targetVolumes := make(storage.GroupSnapshotTargetVolumes)
	for _, volumeConfig := range volConfigs {
		volumeName := volumeConfig.Name

		// Check if the parent volume and namespace exist; if they do, add it to the target volumes.
		namespace, err := d.findNamespace(ctx, volumeConfig.InternalName, volumeConfig.InternalID)
		if err != nil {
			Logc(ctx).WithError(err).Errorf("Error checking for existing namespace %s.", volumeName)
			return nil, err
		}
		if namespace == nil {
			return nil, errors.NotFoundError("namespace %s does not exist", volumeName)
		}
		bucketVol := namespace.VolumeName

		if targetVolumes[bucketVol] == nil {
			targetVolumes[bucketVol] = make(map[string]*storage.VolumeConfig)
		}

		// bucket volume name -> pv name -> volume config.
		targetVolumes[bucketVol][volumeName] = volumeConfig
	}

	return storage.NewGroupSnapshotTargetInfo(targetType, targetUUID, targetVolumes), nil
}

// CreateGroupSnapshot takes one consistent snapshot of all the bucket volumes in the target.
func (d *NVMeEconomyStorageDriver) CreateGroupSnapshot(
	ctx context.Context, config *storage.GroupSnapshotConfig, target *storage.GroupSnapshotTargetInfo,
) error {
	fields := LogFields{
		"Method": "CreateGroupSnapshot",
		"Type":   "NVMeEconomyStorageDriver",
	}
	Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> CreateGroupSnapshot")
	defer Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< CreateGroupSnapshot")

	return CreateGroupSnapshot(ctx, config, target, &d.Config, d.API)
}

// destroyBucketSnapshots destroys a snapshot on each of a set of bucket volumes.
func (d *NVMeEconomyStorageDriver) destroyBucketSnapshots(
	ctx context.Context, snapshots map[string]api.Snapshot,
) error {
	fields := LogFields{
		"Method": "destroyBucketSnapshots",
		"Type":   "NVMeEconomyStorageDriver",
	}
	Logd(ctx, d.Name(),
		d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> destroyBucketSnapshots")
	defer Logd(ctx, d.Name(),
		d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< destroyBucketSnapshots")

	// Delete the bucket volume snapshots.
	// The backoff retry may take time; spawn go routines to handle deleting each bucket volume snapshot.
	var errs error
	errCh := make(chan error, len(snapshots))
	wg := sync.WaitGroup{}
	for volume, snapshot := range snapshots {
		wg.Add(1)

		go func(snap, vol string) {
			defer wg.Done()

			err := d.API.VolumeSnapshotDeleteWithRetry(ctx, snap, vol, maxSnapshotDeleteRetry, maxSnapshotDeleteWait)
			if err != nil {
				// The function call above should handle transient ONTAP errors like "snapshot is busy".
				// An error at this point means there was a terminal error. Capture the error.
				Logc(ctx).WithFields(LogFields{
					"bucketVolume":   vol,
					"bucketSnapshot": snap,
				}).WithError(err).Warn("Could not remove snapshot for volume. Snapshot may require removal.")
				errCh <- err
				return
			}

			Logc(ctx).Debugf("Removed bucket snapshot %s for bucket volume %s", snap, vol)
		}(snapshot.Name, volume)
	}

	// Wait for all deletes to complete.
	wg.Wait()
	close(errCh)

	// Read all errors from the channel.
	for deleteErr := range errCh {
		errs = errors.Join(errs, deleteErr)
	}
	return errs
}

// ProcessGroupSnapshot accepts a group snapshot config, a slice of volumes relative to this driver,
// and processes as much of the group snapshot by volumes as it can. It returns a set of snapshots
// relative to the slice of volumes that were owned by this driver.
func (d *NVMeEconomyStorageDriver) ProcessGroupSnapshot(
	ctx context.Context, config *storage.GroupSnapshotConfig, volConfigs []*storage.VolumeConfig,
) (snapshots []*storage.Snapshot, errs error) {
	fields := LogFields{
		"Method": "ProcessGroupSnapshot",
		"Type":   "NVMeEconomyStorageDriver",
	}
	Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> ProcessGroupSnapshot")
	defer Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< ProcessGroupSnapshot")

	// Assign an internal name at the driver level.
	config.InternalName = config.ID()
	groupName := config.ID()
	snapName, err := storage.ConvertGroupSnapshotID(groupName)
	if err != nil {
		return nil, err
	}

	snapshots = make([]*storage.Snapshot, 0)
	bucketSnapshots := make(map[string]api.Snapshot)

	defer func() {
		// Always delete the bucket volume snapshots.
		if err := d.destroyBucketSnapshots(ctx, bucketSnapshots); err != nil {
			Logc(ctx).WithError(err).Error("Failed to cleanup bucket volume snapshots in group snapshot.")
			errs = errors.Join(errs, err)
		}
	}()

	// Clone snapshot namespaces directly out of the bucket volume snapshots.
	// NOTE: If any failures occur, handling them should be deferred to the higher levels of Trident.
	// Each driver should clean up the bits that the core won't know about.
	for _, volConfig := range volConfigs {
		fields := LogFields{
			"volumeName":         volConfig.Name,
			"internalVolumeID":   volConfig.InternalID,
			"internalVolumeName": volConfig.InternalName,
			"snapshotName":       snapName,
			"groupName":          groupName,
		}

		// Get the bucket volume and source namespace name from the internal ID.
		bucketVol, namespaceName, err := parseEconomyNamespacePath(volConfig.InternalID)
		if err != nil {
			errs = errors.Join(errs, err)
			continue
		}
		fields["bucketVolume"], fields["namespaceName"] = bucketVol, namespaceName

		// A single bucket volume snapshot may contain many namespaces.
		// Cache the snapshots as we move through the volumes to save API calls.
		snap, ok := bucketSnapshots[bucketVol]
		if !ok {
			snap, err = d.API.VolumeSnapshotInfo(ctx, snapName, bucketVol)
			if err != nil {
				Logc(ctx).WithFields(fields).WithError(err).Error("Could not find snapshot for bucket volume.")
				errs = errors.Join(errs, err)
				continue
			}
			bucketSnapshots[bucketVol] = snap
			Logc(ctx).WithFields(fields).Debug("Found snapshot for bucket volume.")
		}

		snapNamespace, err := d.cloneNamespaceFromBucketSnapshot(
			ctx, bucketVol, namespaceName, snapName, d.getSnapshotNamespaceName(volConfig.InternalName, snapName),
		)
		if err != nil {
			// We must continue in case there are other bucketVol snapshots that need cleansing.
			Logc(ctx).WithFields(fields).WithError(err).Error("Failed to create clone from namespace in snapshot.")
			errs = errors.Join(errs, err)
			continue
		}

		snapshot, err := newSnapshotFromNamespace(&storage.SnapshotConfig{
			Name:               snapName,
			InternalName:       snapName,
			VolumeName:         volConfig.Name,
			VolumeInternalName: volConfig.InternalName,
			ImportNotManaged:   false,
			GroupSnapshotName:  groupName,
		}, snapNamespace)
		if err != nil {
			errs = errors.Join(errs, err)
			continue
		}
		// For group snapshots the creation time is when the bucket volume snapshot was taken, which is
		// congruent across all snapshots in the group, not when the snapshot namespace was cloned.
		snapshot.Created = snap.CreateTime
		snapshots = append(snapshots, snapshot)
	}

	if errs != nil {
		Logc(ctx).WithFields(fields).Error("Failed to process group snapshot.")
		return snapshots, errs
	}
	return snapshots, nil
}

// cloneNamespaceFromBucketSnapshot clones a namespace out of a snapshot of its bucket volume.
func (d *NVMeEconomyStorageDriver) cloneNamespaceFromBucketSnapshot(
	ctx context.Context, bucketVol, namespaceName, bucketSnapshot, cloneName string,
) (*api.NVMeNamespace, error) {
	// Lock the Flexvol to ensure atomic clone and resize operations
	lockedFlexvol := d.lockFlexvol(bucketVol)
	defer lockedFlexvol.Unlock()

	sourcePath := GetEconomyLUNPathInSnapshot(bucketVol, bucketSnapshot, namespaceName)

	// The comment only matters in Docker context, which has no group snapshots.
	return d.cloneNamespace(ctx, bucketVol, sourcePath, cloneName, "")
}

// ConstructGroupSnapshot builds the group snapshot from its constituent snapshots.
func (d *NVMeEconomyStorageDriver) ConstructGroupSnapshot(
	ctx context.Context, config *storage.GroupSnapshotConfig, snapshots []*storage.Snapshot,
) (*storage.GroupSnapshot, error) {
	fields := LogFields{
		"Method": "ConstructGroupSnapshot",
		"Type":   "NVMeEconomyStorageDriver",
	}
	Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> ConstructGroupSnapshot")
	defer Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< ConstructGroupSnapshot")

	return ConstructGroupSnapshot(ctx, config, snapshots, &d.Config)
}

// parseEconomyNamespacePath returns the bucket volume and namespace names in a path of the form
// /vol/<bucketVol>/<namespace>.
func parseEconomyNamespacePath(path string) (bucketVol, namespace string, err error) {
	elements := strings.Split(path, "/")
	if len(elements) != 4 || elements[0] != "" || elements[1] != "vol" || elements[2] == "" || elements[3] == "" {
		return "", "", fmt.Errorf("%s is not a valid namespace path", path)
	}
	return elements[2], elements[3], nil
}
