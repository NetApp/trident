// Copyright 2026 NetApp, Inc. All Rights Reserved.

package fcp

import (
	"context"
	"errors"
	"fmt"

	. "github.com/netapp/trident/logging"
	"github.com/netapp/trident/pkg/host/service/block"
	"github.com/netapp/trident/pkg/host/service/filesystem"
	"github.com/netapp/trident/pkg/host/service/luks"
	"github.com/netapp/trident/pkg/host/service/scsi"
	blockshared "github.com/netapp/trident/pkg/host/storage/block"
	tridenterrors "github.com/netapp/trident/utils/errors"
	"github.com/netapp/trident/utils/models"
)

// Attach attaches an FCP volume to the host and returns attachment state.
// This will also globally mount the device if the device has a filesystem.
func (d *Driver) Attach(
	ctx context.Context, volumeID string, spec *models.VolumeAttachSpec,
) (state *models.VolumeAttachState, retErr error) {
	if volumeID == "" {
		return nil, errors.New("cannot attach FCP volume with no volume ID")
	}
	if spec == nil {
		return nil, fmt.Errorf("cannot attach FCP volume %s with no specification", volumeID)
	}
	wwnn := spec.FCTargetWWNN
	lunID := int(spec.FCPLunNumber)
	serial := spec.FCPLunSerial

	fields := LogFields{
		"volumeID": volumeID,
		"wwnn":     wwnn,
		"lunID":    lunID,
	}
	Logc(ctx).WithFields(fields).Info("Attaching FCP volume.")

	// State is accumulated progressively; it is returned even on error so
	// the caller knows what was created on the node and can clean up.
	state = &models.VolumeAttachState{}
	state.VolumeAccessInfo = spec.VolumeAccessInfo
	state.Filesystem = spec.Filesystem
	state.Encryption = spec.Encryption
	state.GlobalMount = spec.MountPoint

	if spec.Encryption.IsLUKS() && spec.Secrets == nil {
		return state, fmt.Errorf("LUKS secrets are required for LUKS encryption")
	}

	release, err := d.acquireLimiter(ctx, attachKey)
	if err != nil {
		return state, err
	}
	defer release()

	// Phase 0: Preflight. FCP has no software initiator or virtual HBAs to check; only mpath and optionally LUKS.
	if err := d.mpath.PreChecks(ctx); err != nil {
		return state, fmt.Errorf("multipath preflight failed: %w", err)
	}
	if spec.Encryption.IsLUKS() {
		if err := d.luks.PreChecks(ctx); err != nil {
			return state, fmt.Errorf("LUKS preflight failed: %w", err)
		}
	}

	// Phase 1: Verify FCP fabric visibility and resolve SCSI paths.
	// EnsureZoning polls until an Online remote port is found for the target WWNN.
	if err := d.fcp.EnsureZoning(ctx, wwnn); err != nil {
		return state, fmt.Errorf("FCP zoning check failed for target %s: %w", wwnn, err)
	}

	fcpPaths, err := d.fcp.PathsForTarget(ctx, wwnn)
	if err != nil {
		return state, fmt.Errorf("no FCP paths for target %s: %w", wwnn, err)
	}

	// Phase 2: SCSI device scan and wait for the LUN to appear.
	scsiDevices, err := d.scsi.EnsureDevices(ctx, scsi.ConvertPaths(fcpPaths), lunID, serial)
	if err != nil {
		return state, err
	} else if len(scsiDevices) == 0 {
		return state, fmt.Errorf("no active FCP devices found for target %s", wwnn)
	}

	var scsiDevice *scsi.Device
	blockDevices := make([]string, 0, len(scsiDevices))
	for _, dev := range scsiDevices {
		if dev == nil {
			continue
		}
		blockDevices = append(blockDevices, dev.Name())
		if scsiDevice == nil && dev.ID() != "" {
			scsiDevice = dev
		}
	}
	if scsiDevice == nil {
		return state, fmt.Errorf("no active FCP device found for target %s", wwnn)
	}

	state.FCPLunNumber = int32(scsiDevice.LUN()) //nolint:gosec
	state.BlockAttachInfo.Devices = append(state.BlockAttachInfo.Devices, models.BlockDeviceInfo{
		ID:   scsiDevice.ID(),
		Type: scsiDevice.Type(),
	})

	// Phase 3: Multipath device.
	mpathDev, err := d.mpath.EnsureDevice(ctx, blockDevices, serial)
	if err != nil {
		return state, err
	}

	diskSize := scsiDevice.Size()
	mpathSize := mpathDev.Size()
	if mpathSize < diskSize {
		Logc(ctx).WithFields(LogFields{
			"mpathUUID": mpathDev.ID(),
			"mpathSize": mpathSize,
			"diskSize":  diskSize,
		}).Error("Multipath device size does not match device size.")
		expandCtx, cancel := context.WithTimeout(ctx, gratuitousResizeTimeout)
		expandErr := d.mpath.EnsureExpand(expandCtx, mpathDev.ID(), diskSize)
		cancel()
		if expandErr != nil {
			Logc(ctx).WithFields(LogFields{
				"mpathUUID": mpathDev.ID(),
				"diskSize":  diskSize,
			}).WithError(expandErr).Warn("Attempt to perform gratuitous resize failed.")
		}
	}

	state.BlockAttachInfo.Devices = append(state.BlockAttachInfo.Devices, models.BlockDeviceInfo{
		ID:   mpathDev.ID(),
		Type: mpathDev.Type(),
		Name: mpathDev.MapperName(),
		Base: scsiDevice.ID(),
	})
	devicePath := mpathDev.Path()
	// Legacy bridge - a downgrade reads DevicePath as the mpath device, even with LUKS.
	// Store the multipath device path.
	state.DevicePath = devicePath
	source := filesystem.Source{Path: devicePath, ID: mpathDev.SourceID()}

	Logc(ctx).WithFields(LogFields{
		"devicePath": devicePath,
		"mapperPath": mpathDev.MapperPath(),
		"mapperUUID": mpathDev.ID(),
		"sourceID":   mpathDev.SourceID(),
	}).WithFields(fields).Info("Discovered multipath device.")

	// Phase 4: LUKS device.
	var (
		luksDev       *luks.Device
		rawDevicePath string
	)
	if spec.Encryption.IsLUKS() {
		// LUKS service wants the "raw" device path.
		// This is the literal device path of the underlying device.
		rawDevicePath = mpathDev.Path()

		// The mapper is named from the internalID;
		// The passphrase name is recorded against volumeID.
		// EnsureDevice owns the full lifecycle:
		// 	check formatted → check empty → record passphrase name → format → open → resolve device.
		volInfo := luks.MakeVolumeInfo(volumeID, spec.InternalID, spec.ProvisionerAccessMode)
		if err := d.closeStaleMapper(ctx, volInfo, mpathDev.Name()); err != nil {
			return state, fmt.Errorf("LUKS device setup failed: %w", err)
		}

		var luksErr error
		secInfo := luks.ExtractSecrets(spec.Secrets)
		defOpts := luks.DefaultEnsureDeviceOptions()
		luksDev, luksErr = d.luks.EnsureDevice(ctx, rawDevicePath, volInfo, secInfo, defOpts)
		if luksErr != nil {
			return state, fmt.Errorf("LUKS device setup failed: %w", luksErr)
		}

		// Store the LUKS device identity.
		state.BlockAttachInfo.Devices = append(state.BlockAttachInfo.Devices, models.BlockDeviceInfo{
			ID:   luksDev.ID(),
			Type: luksDev.Type(),
			Name: luksDev.MapperName(),
			Base: mpathDev.ID(), // Enrich the luks info with the underlying multipath UUID.
		})

		// Use the top-most device in the stack for any filesystem and mount operations.
		devicePath = luksDev.Path()
		source = filesystem.Source{Path: devicePath, ID: luksDev.SourceID()}
		Logc(ctx).WithFields(LogFields{
			"devicePath": devicePath,
			"mapperPath": luksDev.MapperPath(),
			"deviceInfo": luksDev.Info(),
			"sourceID":   luksDev.SourceID(),
		}).WithFields(fields).Info("Opened LUKS device.")
	}

	// A LUKS mapper formatted by this attach holds random data: skip data probe, use ProbeNone.
	// A re-opened mapper may hold a different FS: use ProbeFilesystem to guard against reformatting.
	probe := block.ProbeFull
	if luksDev != nil {
		probe = block.ProbeFilesystem
		if luksDev.IsFreshFormat() {
			probe = block.ProbeNone
		}
	}

	// Phase 5: Filesystem detect, format, repair, mount.
	fsType, err := d.block.ResolveType(ctx, devicePath, spec.Filesystem, spec.VolumeMode, probe == block.ProbeNone)
	if err != nil {
		if errors.Is(err, block.ErrUnknownFilesystem) {
			return state, fmt.Errorf("LUN %s, device %s is formatted with unknown filesystem type", volumeID, devicePath)
		}
		return state, err
	}
	state.Filesystem = fsType

	// Build the final log message for raw and filesystem operations.
	fields = LogFields{
		"lunID":             scsiDevice.LUN(),
		"devicePath":        devicePath,
		"blockDevices":      state.BlockAttachInfo.Devices,
		"filesystemType":    fsType,
		"formatOptions":     spec.FormatOptions,
		"underlyingDevices": blockDevices,
	}
	switch fsType {
	case filesystem.Raw:
		if err := d.ensureAttachedPassphrase(ctx, volumeID, spec, rawDevicePath); err != nil {
			return state, err
		}
		Logc(ctx).WithFields(fields).Info("FCP raw block volume attached.")
		return state, nil
	case "":
		return state, fmt.Errorf("filesystem type is required for non-raw volumes")
	default:
		Logc(ctx).WithFields(fields).Infof("Formatting FCP volume with %s filesystem.", fsType)
	}

	// Ensure we format the device with a filesystem.
	if err := d.block.EnsureFormat(ctx, devicePath, fsType, spec.FormatOptions, probe); err != nil {
		return state, fmt.Errorf("filesystem format failed: %w", err)
	}
	// Best-effort repair. fsck is only safe on a device that is not mounted.
	mounted, err := d.filesystem.IsMounted(ctx, source, "")
	if err != nil {
		return state, err
	}
	if !mounted {
		d.block.Repair(ctx, devicePath, fsType)
	}

	// Globally mount the device. Without a mount point (CSI stage), the volume is only formatted.
	if spec.MountPoint != "" {
		if err := d.filesystem.EnsureMount(ctx, source, spec.MountPoint, spec.MountOptions, fsType); err != nil {
			return state, fmt.Errorf("filesystem mount failed: %w", err)
		}
	}

	if err := d.ensureAttachedPassphrase(ctx, volumeID, spec, rawDevicePath); err != nil {
		return state, err
	}
	Logc(ctx).WithFields(fields).Info("FCP volume attached.")
	return state, nil
}

// closeStaleMapper closes the volume's LUKS mapper if it is open but no longer on the mpath device mpathName.
// luks.EnsureDevice reuses a mapper that exists by name. After a node is removed and re-added, the mpath
// device may come back under a new name and the old mapper is left on a device that is gone.
func (d *Driver) closeStaleMapper(ctx context.Context, volInfo luks.VolumeInfo, mpathName string) error {
	mapper, err := d.luks.DeviceByInternalID(ctx, volInfo.UUID)
	if tridenterrors.IsNotFoundError(err) {
		return nil
	} else if err != nil {
		return fmt.Errorf("failed to look up LUKS mapper: %w", err)
	}

	stale, err := d.block.IsMapperStale(ctx, mapper.ID(), mpathName)
	if err == nil && !stale {
		return nil
	}

	Logc(ctx).WithFields(LogFields{
		"mapper": mapper.MapperName(),
		"device": mpathName},
	).WithError(err).Info("Removing stale LUKS mapping.")
	if err := d.luks.EnsureClose(ctx, volInfo, mapper.ID()); err != nil {
		return fmt.Errorf("could not remove LUKS mapping '%s' for device '%s'; %w", mapper.MapperName(), mpathName, err)
	}
	return nil
}

// ensureAttachedPassphrase verifies or rotates the LUKS passphrase once the volume is attached.
// Any failure is returned as a *LUKSPassphraseError.
func (d *Driver) ensureAttachedPassphrase(
	ctx context.Context, volumeID string, spec *models.VolumeAttachSpec, rawDevicePath string,
) error {
	if !spec.Encryption.IsLUKS() {
		return nil
	}

	volInfo := luks.MakeVolumeInfo(volumeID, spec.InternalID, spec.ProvisionerAccessMode)
	secInfo := luks.ExtractSecrets(spec.Secrets)
	if err := d.luks.EnsurePassphrase(ctx, rawDevicePath, volInfo, secInfo); err != nil {
		return blockshared.NewLUKSPassphraseError(fmt.Errorf("could not set LUKS volume passphrase; %w", err))
	}
	return nil
}
