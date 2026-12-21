// Copyright 2026 NetApp, Inc. All Rights Reserved.

package fcp

import (
	"context"
	"encoding/hex"
	"fmt"
	"path"
	"strings"

	"github.com/netapp/trident/pkg/convert"
	"github.com/netapp/trident/pkg/host/adapter/block"
	"github.com/netapp/trident/pkg/host/service/scsi"

	"github.com/netapp/trident/utils/errors"
	"github.com/netapp/trident/utils/models"

	. "github.com/netapp/trident/logging"
)

// Discover is a helper for upgrade paths and other situations
// where the entirety of the attach state must be rebuilt outside Attach.
// It returns a nil state, and no error, when the volume is not live on the host.
func (d *Driver) Discover(
	ctx context.Context, publishInfo *models.VolumePublishInfo,
) (*models.VolumeAttachState, error) {
	if publishInfo == nil {
		return nil, fmt.Errorf("accessInfo is required")
	}

	wwnn := publishInfo.FCTargetWWNN
	lunSerial := publishInfo.FCPLunSerial
	lunID := publishInfo.FCPLunNumber
	fields := LogFields{
		"wwnn":      wwnn,
		"lunSerial": lunSerial,
		"lunID":     lunID,
	}
	Logc(ctx).WithFields(fields).Info("Discovering FCP volume attachment info.")

	// Empty serial cannot rediscover SCSI disks; treat as not live so Detach can
	// fall through to leftover-map cleanup (J3) instead of failing forever.
	if lunSerial == "" {
		Logc(ctx).WithFields(fields).Warn("FCP LUN serial is empty; cannot rediscover volume.")
		return nil, nil
	}

	// Phase 0: Resolve SCSI paths from FC remote ports for the target WWNN.
	// An error means no paths are visible; treat as volume not live.
	fcpPaths, err := d.fcp.PathsForTarget(ctx, wwnn)
	if err != nil {
		Logc(ctx).WithFields(fields).WithError(err).Warn("No FCP paths for target; volume is not live.")
		return nil, nil
	}

	// Phase 1: Find the SCSI disks by serial across the resolved paths.
	scsiDisks, err := d.scsi.DevicesBySerial(ctx, scsi.ConvertPaths(fcpPaths), int(lunID), lunSerial)
	if err != nil {
		if errors.IsNotFoundError(err) {
			Logc(ctx).WithFields(fields).WithError(err).Warn("No SCSI devices found; volume is not live.")
			return nil, nil
		}
		return nil, err
	}
	var scsiDev *scsi.Device
	blockDevices := make([]string, 0)
	for _, dev := range scsiDisks {
		scsiDiskInfo := dev.Info()
		if !scsiDiskInfo.IsValid() {
			continue
		}
		scsiDev = dev
		blockDevices = append(blockDevices, dev.Name())
	}
	if scsiDev == nil {
		return nil, fmt.Errorf("no valid SCSI devices found")
	}

	// Phase 2: Resolve the full device stack from the SCSI disk upward.
	// ResolveDeviceStack walks holders from the bottom (sd*) through any
	// dm layers (multipath, crypt) and returns them ordered bottom-to-top.
	devices, err := d.block.ResolveDeviceStack(ctx, blockDevices[0])
	if err != nil {
		return nil, err
	}

	deviceStack := make(models.BlockDeviceStack, 0, len(devices))
	for _, device := range devices {
		if device == nil {
			continue
		}

		dmInfo := device.DMInfo()
		if dmInfo == nil {
			deviceStack = append(deviceStack, scsiDev.Info())
			continue
		}

		switch dmInfo.Target() {
		case block.DMTargetMpath:
			deviceStack = append(deviceStack, models.BlockDeviceInfo{
				ID:   dmInfo.UUID(),
				Name: dmInfo.Name(),
				Type: models.BlockDeviceMpath,
			})
		case block.DMTargetCrypt:
			deviceStack = append(deviceStack, models.BlockDeviceInfo{
				ID:   dmInfo.UUID(),
				Name: dmInfo.Name(),
				Type: models.BlockDeviceCrypt,
			})
		default:
			Logc(ctx).WithField("dmUUID", dmInfo.UUID()).
				Debug("Skipping unrecognized dm target in device stack.")
		}
	}

	attachState := &models.VolumeAttachState{}
	attachState.VolumeAccessInfo = publishInfo.VolumeAccessInfo
	attachState.SharedTarget = publishInfo.SharedTarget
	attachState.Filesystem = publishInfo.FilesystemType
	if convert.ToBool(publishInfo.LUKSEncryption) {
		attachState.Encryption = models.EncryptionLUKS
	}
	attachState.GlobalMount = publishInfo.GlobalMount
	attachState.BlockAttachInfo.Devices = deviceStack
	return attachState, nil
}

// reconcileDeviceStack ensures state.Devices is usable for mount/detach/expand.
// A stack recorded at Attach is gospel: known layers are never replaced by Discover.
// An empty stack (legacy tracking) is filled from Discover. A LUKS volume missing only
// its crypt layer may gain that layer from Discover or from the mapper named by internalID.
func (d *Driver) reconcileDeviceStack(ctx context.Context, state *models.VolumeAttachState, internalID string) error {
	_, hasCrypt := state.Devices.Find(models.BlockDeviceCrypt)
	isLUKS := state.Encryption.IsLUKS()
	switch {
	case hasCrypt:
	case len(state.Devices) == 0:
		discovered, err := d.Discover(ctx, &models.VolumePublishInfo{VolumeAccessInfo: state.VolumeAccessInfo})
		if err != nil {
			return fmt.Errorf("failed to reconcile device stack: %w", err)
		}
		if discovered != nil {
			state.BlockAttachInfo = discovered.BlockAttachInfo
		}
	case isLUKS:
		discovered, err := d.Discover(ctx, &models.VolumePublishInfo{VolumeAccessInfo: state.VolumeAccessInfo})
		if err != nil {
			return fmt.Errorf("failed to reconcile device stack: %w", err)
		}
		if discovered != nil {
			if crypt, ok := discovered.Devices.Find(models.BlockDeviceCrypt); ok {
				state.BlockAttachInfo.Devices = append(state.BlockAttachInfo.Devices, crypt)
			}
		}
	}

	if _, ok := state.Devices.Find(models.BlockDeviceCrypt); !ok && isLUKS && internalID != "" {
		crypt, err := d.mapperByInternalID(ctx, internalID)
		if err != nil {
			return fmt.Errorf("failed to reconcile device stack: %w", err)
		}
		if crypt != nil {
			state.BlockAttachInfo.Devices = append(state.BlockAttachInfo.Devices, *crypt)
		}
	}

	d.resolveLeftoverMpath(ctx, state, internalID)
	return nil
}

// mapperByInternalID returns the crypt layer of the open LUKS mapper for a volume's internal ID, or nil
// if no such mapper is open.
func (d *Driver) mapperByInternalID(ctx context.Context, internalID string) (*models.BlockDeviceInfo, error) {
	dev, err := d.luks.DeviceByInternalID(ctx, internalID)
	if err != nil {
		if errors.IsNotFoundError(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to look up LUKS mapper: %w", err)
	}
	return new(dev.Info()), nil
}

// resolveLeftoverMpath rebuilds an mpath stack entry from a pre-upgrade DevicePath when
// Discover found no SCSI disks. Identity is by dm UUID + serial hex, never by volatile dm-N alone.
// Without a serial the map is not flushed (warn only).
func (d *Driver) resolveLeftoverMpath(ctx context.Context, state *models.VolumeAttachState, internalID string) {
	if _, ok := state.Devices.Find(models.BlockDeviceMpath); ok {
		return
	}
	devicePath := state.DevicePath
	hasDMPath := strings.HasPrefix(devicePath, "/dev/dm-")
	byMapper := state.Encryption.IsLUKS() && internalID != ""
	if !hasDMPath && !byMapper {
		return
	}
	serial := state.FCPLunSerial
	if serial == "" {
		Logc(ctx).WithField("devicePath", devicePath).Warn(
			"Cannot flush leftover multipath device without FCP LUN serial; skipping map cleanup.")
		return
	}

	if hasDMPath && d.recordLeftoverMpath(ctx, state, devicePath, path.Base(devicePath), serial) {
		return
	}
	if !byMapper {
		return
	}
	name, err := d.mpathBelowMapper(ctx, internalID)
	if err != nil {
		if !errors.IsNotFoundError(err) {
			Logc(ctx).WithField("internalID", internalID).WithError(err).Warn(
				"LUKS mapper could not be followed to a multipath map; continuing without map flush.")
		}
		return
	}
	d.recordLeftoverMpath(ctx, state, devicePath, name, serial)
}

func (d *Driver) mpathBelowMapper(ctx context.Context, internalID string) (string, error) {
	mapper, err := d.luks.DeviceByInternalID(ctx, internalID)
	if err != nil {
		return "", err
	}
	dev, err := d.block.Device(ctx, mapper.Name())
	if err != nil {
		return "", err
	}
	slaves := dev.Slaves()
	if len(slaves) != 1 {
		return "", fmt.Errorf("crypt device %s has %d underlying devices", dev.Name(), len(slaves))
	}
	return slaves[0], nil
}

func (d *Driver) recordLeftoverMpath(
	ctx context.Context, state *models.VolumeAttachState, devicePath, name, serial string,
) bool {
	dev, err := d.block.Device(ctx, name)
	if err != nil {
		Logc(ctx).WithFields(LogFields{"devicePath": devicePath, "name": name}).WithError(err).Warn(
			"Leftover DevicePath could not be resolved; continuing without map flush.")
		return false
	}
	dm := dev.DMInfo()
	if dm == nil || dm.Target() != block.DMTargetMpath {
		Logc(ctx).WithFields(LogFields{"devicePath": devicePath, "name": name}).Warn(
			"Leftover DevicePath is not a multipath map; skipping map flush.")
		return false
	}
	uuid := dm.UUID()
	if !strings.Contains(uuid, hex.EncodeToString([]byte(serial))) {
		Logc(ctx).WithFields(LogFields{
			"devicePath": devicePath, "dmUUID": uuid, "serial": serial,
		}).Warn("Leftover multipath UUID does not match FCP LUN serial; skipping map flush.")
		return false
	}

	state.BlockAttachInfo.Devices = append(state.BlockAttachInfo.Devices, models.BlockDeviceInfo{
		ID:   uuid,
		Name: dm.Name(),
		Type: models.BlockDeviceMpath,
	})
	Logc(ctx).WithFields(LogFields{"devicePath": devicePath, "dmUUID": uuid}).Info(
		"Rebuilt multipath stack entry from leftover DevicePath for teardown.")
	return true
}
