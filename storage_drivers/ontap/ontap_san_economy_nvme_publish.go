// Copyright 2026 NetApp, Inc. All Rights Reserved.

package ontap

import (
	"context"
	"fmt"

	tridentconfig "github.com/netapp/trident/config"
	"github.com/netapp/trident/internal/fiji"
	. "github.com/netapp/trident/logging"
	adapterblock "github.com/netapp/trident/pkg/host/adapter/block"
	adapternvme "github.com/netapp/trident/pkg/host/adapter/nvme"
	hostnvme "github.com/netapp/trident/pkg/host/service/nvme"
	"github.com/netapp/trident/storage"
	drivers "github.com/netapp/trident/storage_drivers"
	"github.com/netapp/trident/utils/errors"
	"github.com/netapp/trident/utils/filesystem"
	"github.com/netapp/trident/utils/models"
)

var (
	beforeEcoNQNRemovalFromSubsystem     = fiji.Register("beforeEcoNQNRemovalFromSubsystem", "ontap_san_economy_nvme")
	beforeEcoNamespaceUnmapFromSubsystem = fiji.Register("beforeEcoNamespaceUnmapFromSubsystem", "ontap_san_economy_nvme")
)

// Publish the volume to the host specified in publishInfo.  This method may or may not be running on the host
// where the volume will be mounted, so it should limit itself to updating subsystems and namespace mappings
// that require some host identity (but not locality) as well as storage controller API access.
func (d *NVMeEconomyStorageDriver) Publish(
	ctx context.Context, volConfig *storage.VolumeConfig, publishInfo *models.VolumePublishInfo,
) error {
	// InternalName is the namespace name, of the format <storagePrefix><pvc-UUID>
	name := volConfig.InternalName
	// volConfig.Name is same as <pvc-UUID>
	pvName := volConfig.Name

	fields := LogFields{
		"Method": "Publish",
		"Type":   "NVMeEconomyStorageDriver",
		"name":   name,
	}
	Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> Publish")
	defer Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< Publish")

	ns, err := d.findNamespace(ctx, name, volConfig.InternalID)
	if err != nil {
		Logc(ctx).WithError(err).Error("Error checking for existing namespace.")
		return err
	}
	if ns == nil {
		return errors.NotFoundError("namespace %s does not exist", name)
	}

	// Check if the shared FlexVol is DP or RW and don't publish if DP
	volIsRW, err := isFlexvolRW(ctx, d.GetAPI(), ns.VolumeName)
	if err != nil {
		return err
	}
	if !volIsRW {
		return errors.UnsupportedError(fmt.Sprintf("the volume %v is not enabled for read or writes", ns.VolumeName))
	}

	if publishInfo.Localhost {
		// Get its HostNQN and populate it in publishInfo.
		nqn, err := hostnvme.New(adapternvme.NewDefault(), adapterblock.NewDefault()).HostNQN(ctx)
		if err != nil {
			return err
		}
		publishInfo.HostNQN = nqn
	}

	// Use the UUID that ONTAP reports, as the UUID is what selects one of the namespaces in the shared FlexVol.
	nsUUID := ns.UUID

	// For docker context, some of the attributes like fsType, luks needs to be
	// fetched from namespace where they were stored while creating the namespace.
	if d.Config.DriverContext == tridentconfig.ContextDocker {
		nsAttrs, err := d.ParseNVMeNamespaceCommentString(ctx, ns.Comment)
		if err != nil {
			return fmt.Errorf("failed to parse namespace %v comment %v; %w", ns.Name, ns.Comment, err)
		}
		publishInfo.FilesystemType = nsAttrs[nsAttributeFSType]
		publishInfo.LUKSEncryption = nsAttrs[nsAttributeLUKS]
		publishInfo.FormatOptions = nsAttrs[FormatOptions]
	} else {
		publishInfo.FilesystemType = volConfig.FileSystem
		publishInfo.LUKSEncryption = volConfig.LUKSEncryption
		publishInfo.FormatOptions = volConfig.FormatOptions
	}

	// Get host nqn
	if publishInfo.HostNQN == "" {
		Logc(ctx).Error("Host NQN is empty")
		return fmt.Errorf("hostNQN not found")
	} else {
		Logc(ctx).Debug("Host NQN is ", publishInfo.HostNQN)
	}

	// When FS type is RAW, we create a new super subsystem where we can add multiple NQNs and NS,
	// else we use the subsystem created for that particular node
	var ssName string
	var completeSSName string

	if d.alternateNVMeSubsystemMapping {
		// One subsystem per namespace. Volumes still mapped to a shared subsystem stay there until fully detached.
		ownName := getNamespaceSpecificSubsystemName(name, pvName)
		if ssName, err = selectPerNamespaceSubsystem(ctx, d.API, nsUUID, ownName,
			publishInfo.HostName, publishInfo.TridentUUID, nvmeSubsystemPrefix); err != nil {
			return err
		}
		// The subsystem comment is the PV name so the subsystem can be traced back to its PVC.
		completeSSName = pvName
	} else if volConfig.FileSystem == filesystem.Raw {
		// Check if per-volume subsystem already exists for this volume
		perVolumeSSName := getNamespaceSpecificSubsystemName(name, pvName)
		perVolumeSS, err := d.API.NVMeSubsystemGetByName(ctx, perVolumeSSName)
		if err != nil {
			return fmt.Errorf("failed to check per-volume subsystem: %w", err)
		}

		if perVolumeSS != nil {
			ssName = perVolumeSSName
			Logc(ctx).Infof("Using existing per-volume subsystem for volume %v", name)
		}

		if ssName == "" {
			ssName, err = getSuperSubsystemName(
				ctx, d.API, nsUUID, publishInfo.TridentUUID, d.maxNamespacesPerSuperSubsystem,
			)
			if err != nil {
				return fmt.Errorf("failed to get SuperSubsystem for volume %v: %w", name, err)
			}
			Logc(ctx).WithField("superSubsystem", ssName).Infof("Using SuperSubsystem for volume %v", name)
		}
		completeSSName = ssName
	} else if tridentconfig.CurrentDriverContext == tridentconfig.ContextDocker {
		// For Docker plugin mode, use storage prefix for stable subsystem naming
		ssName = (&NVMeStorageDriver{Config: d.Config}).getStoragePrefixSubsystemName()
		completeSSName = ssName
	} else {
		completeSSName, ssName, err = getUniqueNodeSpecificSubsystemName(
			publishInfo.HostName, publishInfo.TridentUUID, nvmeSubsystemPrefix, maximumSubsystemNameLength)
		if err != nil {
			return fmt.Errorf("failed to create node specific subsystem name: %w", err)
		}
	}

	// If 2 concurrent requests try to create the same subsystem, one will succeed and ONTAP is guaranteed to return
	// "already exists" error code for the other. So no need for locking around subsystem creation.
	subsystem, err := d.API.NVMeSubsystemCreate(ctx, ssName, completeSSName)
	if err != nil {
		Logc(ctx).WithError(err).Error("subsystem create failed")
		return err
	}

	if subsystem == nil {
		return fmt.Errorf("no subsystem returned after subsystem create")
	}

	unlock := lockNamespaceAndSubsystem(nsUUID, subsystem.UUID)
	defer unlock()

	// Fill important info in publishInfo
	publishInfo.NVMeSubsystemNQN = subsystem.NQN
	publishInfo.NVMeSubsystemUUID = subsystem.UUID
	publishInfo.NVMeNamespaceUUID = nsUUID
	publishInfo.SANType = d.Config.SANType

	// Add HostNQN to the subsystem using api call
	if err := d.API.NVMeAddHostToSubsystem(ctx, publishInfo.HostNQN, subsystem.UUID); err != nil {
		Logc(ctx).WithError(err).Error("add host to subsystem failed")
		return err
	}

	if err := d.API.NVMeEnsureNamespaceMapped(ctx, subsystem.UUID, nsUUID); err != nil {
		return err
	}
	publishedNamespaces.add(publishInfo.HostNQN, nsUUID)

	publishInfo.VolumeAccessInfo.NVMeTargetIPs = d.DataLIFs()

	// xfs volumes are always mounted with '-o nouuid' to allow clones to be mounted to the same node as the source
	if publishInfo.FilesystemType == filesystem.Xfs {
		publishInfo.MountOptions = drivers.EnsureMountOption(publishInfo.MountOptions, drivers.MountOptionNoUUID)
	}

	// Fill in the volume config fields as well
	volConfig.AccessInfo = publishInfo.VolumeAccessInfo

	return nil
}

// Unpublish the volume from the host specified in publishInfo.  Only the volume's own namespace is unmapped; other
// namespaces in the same FlexVol or subsystem keep their mappings.
func (d *NVMeEconomyStorageDriver) Unpublish(
	ctx context.Context, volConfig *storage.VolumeConfig, publishInfo *models.VolumePublishInfo,
) error {
	name := volConfig.InternalName

	fields := LogFields{
		"Method":            "Unpublish",
		"Type":              "NVMeEconomyStorageDriver",
		"name":              name,
		"NVMeNamespaceUUID": volConfig.AccessInfo.NVMeNamespaceUUID,
		"NVMeSubsystemUUID": volConfig.AccessInfo.NVMeSubsystemUUID,
		"hostNQN":           publishInfo.HostNQN,
	}
	Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> Unpublish")
	defer Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< Unpublish")

	// Per-node subsystem name used by Publish for this host. Docker uses a storage-prefix subsystem shared by
	// hosts, which is never treated as owned by a single host.
	nodeSubsystemName := ""
	if tridentconfig.CurrentDriverContext != tridentconfig.ContextDocker {
		nodeSubsystemName = nodeSpecificSubsystemNameForUnpublish(publishInfo, nvmeSubsystemPrefix)
	}

	return unpublishNVMeVolume(
		ctx, d.API, volConfig, publishInfo, nodeSubsystemName,
		beforeEcoNQNRemovalFromSubsystem.Inject, beforeEcoNamespaceUnmapFromSubsystem.Inject,
	)
}
