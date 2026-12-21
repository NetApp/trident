// Copyright 2026 NetApp, Inc. All Rights Reserved.

package fcp

import (
	"context"
	"fmt"

	. "github.com/netapp/trident/logging"
	"github.com/netapp/trident/pkg/host/service/block"
	"github.com/netapp/trident/pkg/host/service/filesystem"
	"github.com/netapp/trident/pkg/host/service/luks"
	"github.com/netapp/trident/utils/errors"
	"github.com/netapp/trident/utils/models"
)

// Mount mounts an FCP volume to the given target path.
// This method should be idempotent.
// The spec should contain block attachment information to help the driver discover the topmost device in the stack.
// The target path should be a valid mount point.
func (d *Driver) Mount(
	ctx context.Context, volumeID string, state *models.VolumeAttachState, spec *models.VolumeMountSpec,
) error {
	if volumeID == "" {
		return errors.New("cannot mount FCP volume with no volume ID")
	}
	if state == nil {
		return fmt.Errorf("cannot mount FCP volume %s with no attachment state", volumeID)
	}
	if spec == nil {
		return fmt.Errorf("cannot mount FCP volume %s with no specification", volumeID)
	}
	wwnn := state.FCTargetWWNN
	deviceStack := state.Devices
	targetPath := spec.MountPoint // MountPoint is the publish target path (location in a pod).
	filesystemType := state.Filesystem
	mountOptions := spec.MountOptions
	if targetPath == "" {
		return fmt.Errorf("target path is required for mounting FCP volume")
	}

	fields := LogFields{
		"volumeID":       volumeID,
		"wwnn":           wwnn,
		"deviceStack":    deviceStack,
		"targetPath":     targetPath,
		"mountOptions":   mountOptions,
		"filesystemType": filesystemType,
	}
	Logc(ctx).WithFields(fields).Info("Mounting FCP volume.")

	release, err := d.acquireLimiter(ctx, mountKey)
	if err != nil {
		return err
	}
	defer release()

	// Phase 0: Note the transport state. The staged device is what matters for publish,
	// and multipath may be queuing I/O during a transient path loss, so do not reject.
	if _, err := d.fcp.PathsForTarget(ctx, wwnn); err != nil {
		Logc(ctx).WithFields(fields).WithError(err).Warn("Could not find FCP paths for target; continuing mount.")
	}
	if err := d.reconcileDeviceStack(ctx, state, spec.InternalID); err != nil {
		return err
	}
	deviceStack = state.Devices

	// Phase 1: Discover the underlying device from the bottom-most SCSI disk, then the mount source.
	diskInfo, ok := deviceStack.Find(models.BlockDeviceDisk)
	if !ok || !diskInfo.IsValid() {
		return fmt.Errorf("no SCSI disk in device stack")
	}
	diskWWID := diskInfo.ID

	diskDevices, err := d.scsi.DevicesByWWID(ctx, diskWWID)
	if err != nil {
		return fmt.Errorf("failed to discover devices for WWID %s: %w", diskWWID, err)
	}

	blockNames := make([]string, 0, len(diskDevices))
	for _, diskDevice := range diskDevices {
		if name := diskDevice.Name(); name != "" {
			blockNames = append(blockNames, name)
		}
	}

	device, err := d.block.ResolveTopDevice(ctx, blockNames...)
	if err != nil {
		return fmt.Errorf("failed to resolve top device for WWID %s: %w", diskWWID, err)
	}

	source, err := d.resolveMountSource(ctx, device, state, spec.InternalID)
	if err != nil {
		if errors.IsNotFoundError(err) {
			return fmt.Errorf("LUKS device for WWID %s is not open; refusing to mount", diskWWID)
		}
		return fmt.Errorf("failed to find LUKS device for WWID %s: %w", diskWWID, err)
	}
	devicePath := source.Path

	if state.Encryption.IsLUKS() && len(spec.Secrets) > 0 {
		mpathInfo, ok := deviceStack.Find(models.BlockDeviceMpath)
		if !ok || !mpathInfo.IsValid() {
			return fmt.Errorf("no multipath device in stack for LUKS passphrase check")
		}

		mpathDev, err := d.mpath.DeviceByUUID(ctx, mpathInfo.ID)
		if err != nil {
			return fmt.Errorf("failed to find multipath device for LUKS passphrase check: %w", err)
		}

		volInfo := luks.MakeVolumeInfo(volumeID, spec.InternalID, state.ProvisionerAccessMode)
		if err := d.luks.EnsurePassphrase(ctx, mpathDev.Path(), volInfo, luks.ExtractSecrets(spec.Secrets)); err != nil {
			Logc(ctx).WithError(err).Error("Failed to ensure current LUKS passphrase.")
			return err
		}
	}

	// Phase 2: Mount the device to the target path.
	if err := d.filesystem.EnsureMount(ctx, source, targetPath, mountOptions, filesystemType); err != nil {
		Logc(ctx).WithFields(LogFields{
			"volumeID":    volumeID,
			"devicePath":  devicePath,
			"targetPath":  targetPath,
			"deviceStack": deviceStack,
		}).WithError(err).Error("Failed to mount device at target path.")
		return err
	}

	Logc(ctx).WithFields(fields).Info("FCP volume mounted.")
	return nil
}

// resolveMountSource returns a mount source: this volume's LUKS mapper when it is encrypted, otherwise the
// block device, even if another device sits on top of it. The mapper is found by the dm UUID in the tracked stack,
// or by the internal-ID mapper name for a tracking file that has no stack.
func (d *Driver) resolveMountSource(
	ctx context.Context, blockDev *block.Device, state *models.VolumeAttachState, internalID string,
) (filesystem.Source, error) {
	if !state.Encryption.IsLUKS() {
		if blockDev == nil {
			return filesystem.Source{}, errors.New("cannot resolve top device path; supplied block device is nil")
		}
		return filesystem.Source{Path: blockDev.Path(), ID: blockDev.RuntimeID()}, nil
	}

	var luksDev *luks.Device
	var err error
	if crypt, ok := state.Devices.Find(models.BlockDeviceCrypt); ok && crypt.IsValid() {
		luksDev, err = d.luks.DeviceByUUID(ctx, crypt.ID)
	} else {
		luksDev, err = d.luks.DeviceByInternalID(ctx, internalID)
	}
	if err != nil {
		return filesystem.Source{}, err
	}

	// The mapper is mounted by its device node (/dev/dm-N), not its /dev/mapper symlink: mountinfo records a raw
	// bind mount under the resolved node, so only the node lets a retried mount find the existing one.
	return filesystem.Source{Path: luksDev.Path(), ID: luksDev.SourceID()}, nil
}
