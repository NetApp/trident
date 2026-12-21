// Copyright 2026 NetApp, Inc. All Rights Reserved.

package fcp

import (
	"context"
	"errors"
	"fmt"

	. "github.com/netapp/trident/logging"
	"github.com/netapp/trident/pkg/host/service/filesystem"
	"github.com/netapp/trident/pkg/host/service/luks"
	"github.com/netapp/trident/pkg/host/service/scsi"
	blockshared "github.com/netapp/trident/pkg/host/storage/block"
	tridenterrors "github.com/netapp/trident/utils/errors"
	"github.com/netapp/trident/utils/models"
)

// Expand expands the usable space for an FCP volume attachment given the current attachment state and expand spec.
func (d *Driver) Expand(
	ctx context.Context, volumeID string, state *models.VolumeAttachState, spec *models.VolumeExpandSpec,
) error {
	if volumeID == "" {
		return errors.New("cannot expand FCP volume with no volume ID")
	}
	if state == nil {
		return fmt.Errorf("cannot expand FCP volume %s with no attachment state", volumeID)
	}
	if spec == nil {
		return fmt.Errorf("cannot expand FCP volume %s with no specification", volumeID)
	}

	fsType, err := filesystem.ValidateType(state.Filesystem)
	if err != nil {
		return fmt.Errorf("invalid requested filesystem '%v' for volume expansion: %w", state.Filesystem, err)
	}

	wwnn := state.FCTargetWWNN
	deviceStack := state.Devices
	sizeBytes := spec.SizeBytes
	mountPnt := state.GlobalMount
	fields := LogFields{
		"volumeID":    volumeID,
		"wwnn":        wwnn,
		"deviceStack": deviceStack,
		"sizeBytes":   sizeBytes,
		"filesystem":  fsType,
		"mountPoint":  mountPnt,
	}
	Logc(ctx).WithFields(fields).Info("Expanding FCP volume.")

	if sizeBytes == 0 {
		return fmt.Errorf("invalid requested size '%d' for volume expansion", sizeBytes)
	}
	if state.Encryption.IsLUKS() && spec.Secrets == nil {
		return fmt.Errorf("invalid requested secrets '%v' for encrypted volume expansion", state.Encryption)
	}

	release, err := d.acquireLimiter(ctx, expandKey)
	if err != nil {
		return err
	}
	defer release()

	if err := d.reconcileDeviceStack(ctx, state, ""); err != nil {
		return err
	}
	deviceStack = state.Devices

	// Phase 0: Verify transport is healthy before attempting resize.
	if _, err := d.fcp.PathsForTarget(ctx, wwnn); err != nil {
		return fmt.Errorf("failed to find FCP paths for target %s: %w", wwnn, err)
	}

	// Phase 1: Resize the multipath device.
	mpathInfo, ok := deviceStack.Find(models.BlockDeviceMpath)
	if !ok || !mpathInfo.IsValid() {
		return fmt.Errorf("no stored multipath disk in device stack")
	}
	mpathUUID := mpathInfo.ID

	mpathDev, err := d.mpath.DeviceByUUID(ctx, mpathUUID)
	if err != nil {
		return fmt.Errorf("failed to find multipath device: %w", err)
	}

	// Capture multipath size before EnsureSize so the growth check has an accurate baseline.
	// For non-LUKS volumes this is the topmost device; for LUKS it is overwritten below once
	// the LUKS mapper size (pre-resize) is known.
	deviceName := mpathDev.Name()
	preExpandDeviceSize := mpathDev.Size()
	fsSource := filesystem.Source{Path: mpathDev.Path(), ID: mpathDev.SourceID()}

	// Step 1a: Identify the SCSI WWID from the device stack.
	// FCP has no self-healing, so unhealthy paths are not evicted before rescanning — the HBA manages fabric
	// path recovery. scsi.EnsureResize rescans all undersized paths and the mpath layer works with whatever
	// is healthy.
	diskInfo, ok := deviceStack.Find(models.BlockDeviceDisk)
	if !ok || !diskInfo.IsValid() {
		return fmt.Errorf("no SCSI disk in device stack")
	}
	diskWWID := diskInfo.ID

	// Step 1b: Rescan each undersized path so it learns the new device size.
	if err := d.scsi.EnsureResize(ctx, diskWWID, sizeBytes); err != nil {
		if eup, ok := errors.AsType[*scsi.ErrUnhealthyPaths](err); ok {
			return tridenterrors.VolumeStateError("expansion blocked by unhealthy paths: %s", eup.Error())
		}
		return fmt.Errorf("failed to rescan SCSI paths: %w", err)
	}

	// Step 1c: Resize the multipath map. The paths are already at the new size.
	if err := d.mpath.EnsureExpand(ctx, mpathUUID, sizeBytes); err != nil {
		Logc(ctx).WithFields(fields).WithError(err).Error("Failed to expand multipath device.")
		if tridenterrors.IsVolumeStateError(err) {
			return err
		}
		return fmt.Errorf("failed to expand multipath device '%s': %w", mpathInfo.Name, err)
	}

	// Phase 2: Resize the LUKS device. This is a NOP if there is no crypt layer in the attachment state.
	luksInfo, hasLUKS := deviceStack.Find(models.BlockDeviceCrypt)
	hasLUKS = hasLUKS && luksInfo.IsValid()
	if state.Encryption.IsLUKS() && !hasLUKS {
		return fmt.Errorf("no LUKS device recorded for encrypted volume %s", volumeID)
	}
	if hasLUKS {
		dmUUID := luksInfo.ID
		Logc(ctx).WithFields(LogFields{"dmUUID": dmUUID}).Debug("LUKS encryption used on device; resizing.")

		luksDev, err := d.luks.DeviceByUUID(ctx, luksInfo.ID)
		if err != nil {
			return fmt.Errorf("failed to get LUKS device %s: %w", luksInfo.ID, err)
		}
		deviceName = luksDev.Name()
		preExpandDeviceSize = luksDev.Size()
		fsSource = filesystem.Source{Path: luksDev.MapperPath(), ID: luksDev.SourceID()}

		if luksDev.Size() < sizeBytes {
			// The internal ID is empty on purpose: the resize resolves the mapper by its dm UUID, which is required.
			// Passphrase presence/validity is owned by the LUKS service (EnsureResize / Secret).
			secInfo := luks.ExtractSecrets(spec.Secrets)
			volInfo := luks.MakeVolumeInfo(volumeID, "", state.ProvisionerAccessMode)
			if err := d.luks.EnsureResize(ctx, volInfo, luksDev.ID(), secInfo); err != nil {
				Logc(ctx).WithFields(fields).WithError(err).Error("Failed to resize LUKS device.")
				if tridenterrors.IsIncorrectLUKSPassphraseError(err) {
					err = tridenterrors.InvalidInputError(err.Error())
				} else if !blockshared.IsLUKSLockError(err) && !tridenterrors.IsInvalidInputError(err) {
					err = tridenterrors.InternalError("failed to resize LUKS mapping for volume %s: %v", volumeID, err)
				}
				return fmt.Errorf("could not resize LUKS mapping for volume %s; %w", volumeID, err)
			}
		}
	}

	// Re-read the top-most device to get a fresh size reading after LUKS resize.
	// This might seem unnecessary, but this is a guard on async path sizing issues in the block layer.
	// Do not remove this.
	//
	// We only consider the highest device in the stack for a few reasons:
	//	1. In raw block scenarios, this is presented to the application.
	//	2. In general, a mapper device cannot outgrow the devices it sits on.
	var postExpandDeviceSize uint64
	topDevice, err := d.block.ResolveTopDevice(ctx, deviceName)
	if err != nil {
		Logc(ctx).WithFields(fields).WithError(err).
			Warn("Failed to read post-expand block device size; skipping device growth check.")
	} else {
		postExpandDeviceSize = topDevice.Size()
	}
	devicesGrew := preExpandDeviceSize > 0 && postExpandDeviceSize > preExpandDeviceSize

	// Phase 3: Resize the filesystem.
	switch fsType {
	case filesystem.Raw:
		Logc(ctx).WithFields(fields).Info("FCP raw block volume expanded.")
		return nil
	}

	preExpandFSSize, postExpandFSSize, err := d.filesystem.EnsureExpand(
		ctx, fsSource, mountPnt, state.MountOptions, fsType,
	)
	if err != nil {
		Logc(ctx).WithFields(fields).WithError(err).Error("Failed to expand filesystem.")
		return tridenterrors.InternalError("failed to expand filesystem for volume %s: %v", volumeID, err)
	}

	// If the block device grew but the filesystem did not, the resize tool silently failed.
	if devicesGrew && postExpandFSSize <= preExpandFSSize {
		Logc(ctx).WithFields(LogFields{
			"preExpandFilesystemSize":  preExpandFSSize,
			"postExpandFilesystemSize": postExpandFSSize,
			"preExpandDeviceSize":      preExpandDeviceSize,
			"postExpandDeviceSize":     postExpandDeviceSize,
		}).Error("Filesystem did not grow despite block device growing during expand.")
		return tridenterrors.InternalError("filesystem size did not grow")
	}

	Logc(ctx).WithFields(fields).Info("FCP volume expanded.")
	return nil
}
