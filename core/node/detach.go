// Copyright 2026 NetApp, Inc. All Rights Reserved.

package node

import (
	"context"
	"encoding/hex"
	"fmt"
	"path"
	"strings"
	"time"

	"github.com/cenkalti/backoff/v4"

	tridentconfig "github.com/netapp/trident/config"
	"github.com/netapp/trident/internal/fiji"
	. "github.com/netapp/trident/logging"
	"github.com/netapp/trident/pkg/convert"
	"github.com/netapp/trident/pkg/locks"
	"github.com/netapp/trident/pkg/locks/distlock"
	"github.com/netapp/trident/utils"
	"github.com/netapp/trident/utils/devices"
	"github.com/netapp/trident/utils/devices/luks"
	"github.com/netapp/trident/utils/errors"
	"github.com/netapp/trident/utils/iscsi"
	"github.com/netapp/trident/utils/models"
)

const (
	fcpNodeUnstageMaxDuration   = 15 * time.Second
	iSCSINodeUnstageMaxDuration = 15 * time.Second
	nvmeMaxFlushWaitDuration    = 6 * time.Minute

	// removeMultipathDeviceMappingRetries/Delay bound how long we retry tearing down
	// a multipath device mapping before giving up.
	removeMultipathDeviceMappingRetries    = 4
	removeMultipathDeviceMappingRetryDelay = 500 * time.Millisecond

	// nvmeFlushRetryMapLock is the LockID for the self-healing global lock guarding
	// NVMeNamespacesFlushRetry.
	nvmeFlushRetryMapLock = "nvmeFlushRetryMapLock"
)

var (
	fcpUtils   = utils.FcpUtils
	iscsiUtils = iscsi.IscsiUtils

	// NVMeNamespacesFlushRetry - Non-persistent map of Namespaces to maintain the flush errors if any.
	// During NodeUnstageVolume, Trident shall return success after specific wait time (nvmeMaxFlushWaitDuration).
	NVMeNamespacesFlushRetry = make(map[string]time.Time)

	duringIscsiLogout         = fiji.Register("duringIscsiLogout", "node_core")
	afterNvmeLuksDeviceClosed = fiji.Register("afterNvmeLuksDeviceClosed", "node_core")
	afterNvmeDisconnect       = fiji.Register("afterNvmeDisconnect", "node_core")

	// afterLuksCloseBeforeDeviceRemoval fires in iSCSI detach after the lease-protected LUKS close succeeded
	// (Lease released) but before the SCSI/multipath devices are removed. The dm-crypt mapping is gone while the
	// tracking file and underlying devices remain; a retry must tolerate the missing LUKS mapper.
	afterLuksCloseBeforeDeviceRemoval = fiji.Register("afterLuksCloseBeforeDeviceRemoval", "node_core")
	// beforeLuksCloseAfterIscsiLogout fires in iSCSI detach after the sessions were logged out but before the
	// leftover LUKS mapper is closed under the Lease. The block devices are gone and the LUKS mapping is stale;
	// a retry takes the "no sessions" recovery path, which must close the mapping under the Lease.
	beforeLuksCloseAfterIscsiLogout = fiji.Register("beforeLuksCloseAfterIscsiLogout", "node_core")
)

// DetachRequest holds inputs for unstaging a volume (CSI NodeUnstageVolume).
type DetachRequest struct{}

func (c *Core) Detach(ctx context.Context, volumeID string, _ DetachRequest) error {
	fields := LogFields{
		"Method": "Detach",
		"Type":   "Node_Core",
		"Volume": volumeID,
	}
	Logc(ctx).WithFields(fields).Debug(">>>> Detach")
	defer Logc(ctx).WithFields(fields).Debug("<<<< Detach")

	if volumeID == "" {
		return errors.New("volume is empty")
	}

	if err := c.checkReady(); err != nil {
		return err
	}
	release, err := c.acquireVolumeLock(ctx, volumeID)
	if err != nil {
		return err
	}
	defer release()

	return c.detach(ctx, volumeID, false)
}

// detach tears down a volume attachment on a host.
// It assumes the caller holds any required locking.
func (c *Core) detach(ctx context.Context, volumeID string, force bool) error {
	if volumeID == "" {
		return errors.New("volume is empty")
	}

	fields := LogFields{
		"Method": "detach",
		"Type":   "Node_Core",
		"Volume": volumeID,
		"Force":  force,
	}
	Logc(ctx).WithFields(fields).Trace(">>>> detach")
	defer Logc(ctx).WithFields(fields).Trace("<<<< detach")

	trackingInfo, err := c.nodeHelper.ReadTrackingInfo(ctx, volumeID)
	if err != nil {
		if errors.IsNotFoundError(err) {
			Logc(ctx).WithFields(fields).Warning("Volume tracking info file not found, returning success.")
			return nil
		}

		file := c.trackingFilePath(volumeID)
		if errors.IsInvalidJSONError(err) {
			errMsgTemplate := "The volume tracking file is not readable because it was not valid JSON: %s ."
			Logc(ctx).WithFields(fields).WithError(err).Errorf(errMsgTemplate, file)
		} else {
			Logc(ctx).WithFields(fields).WithError(err).Errorf("Unable to read the volume tracking file %s", file)
		}
		if errors.IsInvalidJSONError(err) {
			return errors.InternalError("unable to read the volume tracking file %s; %v", file, err)
		}
		return err
	}
	publishInfo := &trackingInfo.VolumePublishInfo
	protocol := publishInfo.GetStorageProtocol()
	fields["Protocol"] = protocol

	locker, err := c.nodeHelper.LockFor(ctx, volumeID, c.hostName, publishInfo)
	if err != nil {
		return fmt.Errorf("failed to create distributed lock for volume %s: %v", volumeID, err)
	}

	switch protocol {
	case NFS:
		return c.detachNFSVolume(ctx, volumeID)
	case SMB:
		return c.detachSMBVolume(ctx, volumeID, trackingInfo)
	case FCP:
		return c.detachFCPVolumeRetry(ctx, volumeID, publishInfo, force)
	case ISCSI:
		return c.detachISCSIVolumeRetry(ctx, volumeID, trackingInfo, force, locker)
	case NVMe:
		return c.detachNVMeVolume(ctx, volumeID, publishInfo, force)
	default:
		return errors.PreconditionError("unknown storage protocol")
	}
}

func (c *Core) detachNFSVolume(ctx context.Context, volume string) error {
	Logc(ctx).Debug(">>>> detachNFSVolume")
	defer Logc(ctx).Debug("<<<< detachNFSVolume")

	release, err := c.acquireLimiter(ctx, detachNFSVolumeKey)
	if err != nil {
		return err
	}
	defer release()

	// Delete the device info we saved to the volume tracking info path so unstage can succeed.
	if err := c.nodeHelper.DeleteTrackingInfo(ctx, volume); err != nil {
		return err
	}
	return nil
}

func (c *Core) detachSMBVolume(ctx context.Context, volume string, trackingInfo *models.VolumeTrackingInfo) error {
	Logc(ctx).Debug(">>>> detachSMBVolume")
	defer Logc(ctx).Debug("<<<< detachSMBVolume")

	release, err := c.acquireLimiter(ctx, detachSMBVolumeKey)
	if err != nil {
		return err
	}
	defer release()

	stagingTargetPath := trackingInfo.VolumePublishInfo.GlobalMount

	mappingPath, err := c.fs.GetUnmountPath(ctx, trackingInfo)
	if err != nil {
		return err
	}

	err = c.mount.UmountSMBPath(ctx, mappingPath, stagingTargetPath)

	// Delete the device info we saved to the volume tracking info path so unstage can succeed,
	// regardless of the unmount outcome above.
	if delErr := c.nodeHelper.DeleteTrackingInfo(ctx, volume); delErr != nil {
		return delErr
	}

	return err
}

func (c *Core) detachFCPVolumeRetry(
	ctx context.Context, volume string, publishInfo *models.VolumePublishInfo, force bool,
) error {
	Logc(ctx).Debug(">>>> detachFCPVolumeRetry")
	defer Logc(ctx).Debug("<<<< detachFCPVolumeRetry")

	// Acquired once here rather than per detachFCPVolume retry attempt below.
	release, err := c.acquireLimiter(ctx, detachFCPVolumeKey)
	if err != nil {
		return err
	}
	defer release()

	detachFCPVolumeNotify := func(err error, duration time.Duration) {
		Logc(ctx).WithField("increment", duration).Debug("Failed to unstage the volume, retrying.")
	}

	detachFCPVolumeAttempt := func() error {
		return c.detachFCPVolume(ctx, volume, publishInfo, force)
	}

	detachFCPVolumeBackoff := backoff.NewExponentialBackOff()
	detachFCPVolumeBackoff.InitialInterval = 1 * time.Second
	detachFCPVolumeBackoff.Multiplier = 1.414 // approx sqrt(2)
	detachFCPVolumeBackoff.RandomizationFactor = 0.1
	detachFCPVolumeBackoff.MaxElapsedTime = fcpNodeUnstageMaxDuration

	if err := backoff.RetryNotify(detachFCPVolumeAttempt, detachFCPVolumeBackoff, detachFCPVolumeNotify); err != nil {
		Logc(ctx).Error("failed to unstage volume")
		return err
	}
	return nil
}

func (c *Core) detachFCPVolume(
	ctx context.Context, volume string, publishInfo *models.VolumePublishInfo, force bool,
) error {
	hostSessionMap := fcpUtils.GetFCPHostSessionMapForTarget(ctx, publishInfo.FCTargetWWNN)
	paths := fcpUtils.GetSysfsBlockDirsForLUN(int(publishInfo.FCPLunNumber), hostSessionMap)
	deviceNames, err := fcpUtils.GetDevicesForLUN(paths)
	if err != nil {
		return fmt.Errorf("could not get devices for LUN: %v", err)
	}
	if len(deviceNames) == 0 {
		// If we are in this block it likely means we have errored or had a pod restart
		// before the tracking file has been removed. We need to ensure the device was removed and remove the
		// tracking file, without going through the rest of the detach process.
		if convert.ToBool(publishInfo.LUKSEncryption) {
			var luksMapperPath string
			fields := LogFields{"device": publishInfo.DevicePath}
			// Set device path to dm device to correctly verify legacy volumes.
			if luks.IsLegacyDevicePath(publishInfo.DevicePath) {
				luksMapperPath = publishInfo.DevicePath
				dmPath, dmErr := luks.GetDmDevicePathFromLUKSLegacyPath(ctx, c.cmd, publishInfo.DevicePath)
				if dmErr != nil {
					Logc(ctx).WithFields(fields).WithError(dmErr).Warn(
						"Could not determine dm device path from legacy LUKS device path. " +
							"Continuing with device removal.")
				} else {
					publishInfo.DevicePath = dmPath
				}
			} else {
				luksMapperPath, err = c.dev.GetLUKSDeviceForMultipathDevice(publishInfo.DevicePath)
				if err != nil {
					if !errors.IsNotFoundError(err) {
						Logc(ctx).WithFields(fields).WithError(err).Warn(
							"Could not determine LUKS device path from multipath device. " +
								"Continuing with device removal.")
					}
					Logc(ctx).WithFields(fields).Info("No LUKS device path found from multipath device.")
				}
			}
			if err = c.dev.EnsureLUKSDeviceClosedWithMaxWaitLimit(ctx, luksMapperPath); err != nil {
				Logc(ctx).WithError(err).Debug("Unable to remove LUKS device. Continuing with tracking file removal.")
			}
		}
		if err = c.dev.RemoveMultipathDeviceMappingWithRetries(ctx, publishInfo.DevicePath,
			removeMultipathDeviceMappingRetries, removeMultipathDeviceMappingRetryDelay); err != nil {
			Logc(ctx).Warn("Unable to remove multipath device. Continuing with tracking file removal.")
		}
		if err = c.nodeHelper.DeleteTrackingInfo(ctx, volume); err != nil {
			return err
		}
		return nil
	}

	deviceInfo, err := c.fcp.GetDeviceInfoForLUN(ctx, hostSessionMap, int(publishInfo.FCPLunNumber),
		publishInfo.FCTargetWWNN, false)
	if err != nil {
		return fmt.Errorf("could not get device info: %v", err)
	}
	if deviceInfo == nil {
		Logc(ctx).Debug("Could not find devices, nothing to do.")
		return nil
	}

	var luksMapperPath string
	if convert.ToBool(publishInfo.LUKSEncryption) && deviceInfo.MultipathDevice != "" {
		fields := LogFields{
			"luksDevicePath":  publishInfo.DevicePath,
			"lunID":           publishInfo.FCPLunNumber,
			"multipathDevice": deviceInfo.MultipathDevice,
		}

		luksMapperPath, err = c.dev.GetLUKSDeviceForMultipathDevice(deviceInfo.MultipathDevice)
		if err != nil {
			if !errors.IsNotFoundError(err) {
				Logc(ctx).WithFields(fields).WithError(err).Error("Failed to get LUKS device path from multipath device.")
				return err
			}
			Logc(ctx).WithFields(fields).Info("No LUKS device path found from multipath device.")
		}

		if luksMapperPath != "" {
			fields["mapperPath"] = luksMapperPath
			if err = c.dev.EnsureLUKSDeviceClosedWithMaxWaitLimit(ctx, luksMapperPath); err != nil {
				if !errors.IsMaxWaitExceededError(err) {
					Logc(ctx).WithFields(fields).WithError(err).Error("Failed to close LUKS device.")
					return err
				}
				Logc(ctx).WithFields(fields).WithError(err).
					Debug("LUKS close wait time exceeded continuing with device removal.")
			}
		}

		if luks.IsLegacyDevicePath(publishInfo.DevicePath) {
			publishInfo.DevicePath = deviceInfo.MultipathDevice
		}
	}

	// Delete the device from the host.
	unmappedMpathDevice, err := c.fcp.PrepareDeviceForRemoval(ctx, deviceInfo, publishInfo, nil, c.unsafeDetach, force)
	if err != nil {
		if errors.IsFCPSameLunNumberError(err) {
			// There is a need to pass all the publish infos this time
			unmappedMpathDevice, err = c.fcp.PrepareDeviceForRemoval(ctx, deviceInfo, publishInfo,
				c.readAllTrackingFiles(ctx), c.unsafeDetach, force)
		}
		if err != nil && !c.unsafeDetach {
			return err
		}
	}

	stagingTargetPath := publishInfo.GlobalMount

	// Ensure that the temporary mount point created during a filesystem expand operation is removed.
	if err = c.mount.UmountAndRemoveTemporaryMountPoint(ctx, stagingTargetPath); err != nil {
		Logc(ctx).WithFields(LogFields{
			"volumeId":          volume,
			"stagingTargetPath": stagingTargetPath,
		}).WithError(err).Errorf("Failed to remove directory in staging target path.")
		return fmt.Errorf("failed to remove temporary directory in staging target path %s; %w", stagingTargetPath, err)
	}

	// If the LUKS device still exists, it means the device was unable to be closed prior to removing the block
	// device. This can happen if the LUN was deleted or offline. It should be removable by this point.
	// It needs to be removed prior to removing the 'unmappedMpathDevice' device below.
	if luksMapperPath != "" {
		if err = c.dev.EnsureLUKSDeviceClosed(ctx, luksMapperPath); err != nil {
			Logc(ctx).WithFields(LogFields{
				"devicePath": luksMapperPath,
			}).WithError(err).Warning("Unable to remove LUKS mapper device.")
		}
		devices.LuksCloseDurations.RemoveDurationTracking(luksMapperPath)
	}

	// If there is multipath device, flush(remove) mappings
	if err = c.dev.RemoveMultipathDeviceMappingWithRetries(ctx, unmappedMpathDevice,
		removeMultipathDeviceMappingRetries, removeMultipathDeviceMappingRetryDelay); err != nil {
		return err
	}

	if err = c.nodeHelper.DeleteTrackingInfo(ctx, volume); err != nil {
		return err
	}

	return nil
}

func (c *Core) detachISCSIVolumeRetry(
	ctx context.Context, volume string,
	trackingInfo *models.VolumeTrackingInfo, force bool,
	locker distlock.Locker,
) error {
	Logc(ctx).Debug(">>>> detachISCSIVolumeRetry")
	defer Logc(ctx).Debug("<<<< detachISCSIVolumeRetry")

	// Acquired once here rather than per detachISCSIVolume retry attempt below.
	release, err := c.acquireLimiter(ctx, detachISCSIVolumeKey)
	if err != nil {
		return err
	}
	defer release()

	// TODO (websterj): Rip this out when self-healing is refactored. Mirrors the RLock taken by
	// attachISCSIVolume: without it, the self-healing sweep's write lock can run a re-login/rescan
	// against a portal concurrently with this detach's own logout/device teardown.
	iSCSINodeOperationWaitingCount.Add(1)
	iSCSISelfHealingLock.RLock()
	defer iSCSISelfHealingLock.RUnlock()
	iSCSINodeOperationWaitingCount.Add(-1)

	detachISCSIVolumeNotify := func(err error, duration time.Duration) {
		Logc(ctx).WithField("increment", duration).Debug("Failed to unstage the volume, retrying.")
	}

	detachISCSIVolumeAttempt := func() error {
		return c.detachISCSIVolume(ctx, volume, trackingInfo, force, locker)
	}

	detachISCSIVolumeBackoff := backoff.NewExponentialBackOff()
	detachISCSIVolumeBackoff.InitialInterval = 1 * time.Second
	detachISCSIVolumeBackoff.Multiplier = 1.414 // approx sqrt(2)
	detachISCSIVolumeBackoff.RandomizationFactor = 0.1
	detachISCSIVolumeBackoff.MaxElapsedTime = iSCSINodeUnstageMaxDuration

	if err := backoff.RetryNotify(detachISCSIVolumeAttempt, detachISCSIVolumeBackoff, detachISCSIVolumeNotify); err != nil {
		Logc(ctx).Error("failed to unstage volume")
		return err
	}
	return nil
}

func (c *Core) detachISCSIVolume(
	ctx context.Context, volume string, trackingInfo *models.VolumeTrackingInfo, force bool,
	locker distlock.Locker,
) error {
	Logc(ctx).Debug(">>>> detachISCSIVolume")
	defer Logc(ctx).Debug("<<<< detachISCSIVolume")

	publishInfo := &trackingInfo.VolumePublishInfo

	// With no LUN serial on a non-SolidFire iSCSI target we cannot confirm that the recorded
	// dm minor, LUKS holder, or LUN number still belongs to this volume. Leave host devices
	// and iSCSI sessions untouched; only clean up the volume-specific temporary staging mount
	// point, remove this volume's own entry from publishedISCSISessions, and delete the tracking file.
	if iscsi.SkipRemovalWithoutSerial(publishInfo) {
		Logc(ctx).WithFields(LogFields{
			"volume":     volume,
			"targetIQN":  publishInfo.IscsiTargetIQN,
			"devicePath": publishInfo.DevicePath,
		}).Debug("No LUN serial for non-SolidFire iSCSI volume; skipping device cleanup.")

		stagingTargetPath := publishInfo.GlobalMount
		if stagingTargetPath != "" {
			if err := c.mount.UmountAndRemoveTemporaryMountPoint(ctx, stagingTargetPath); err != nil {
				Logc(ctx).WithFields(LogFields{
					"volumeId":          volume,
					"stagingTargetPath": stagingTargetPath,
				}).WithError(err).Errorf("Failed to remove directory in staging target path.")
				return fmt.Errorf("failed to remove temporary directory in staging target path %s; %w",
					stagingTargetPath, err)
			}
		}
		if err := c.removeLUNFromPublishedISCSISessions(ctx, volume, publishInfo); err != nil {
			return err
		}
		return c.nodeHelper.DeleteTrackingInfo(ctx, volume)
	}

	// Default the device path to the value in the tracking file.
	devicePath := publishInfo.DevicePath

	// For some iSCSI backends, Trident cannot rely on the LUN serial.
	if publishInfo.IscsiLunSerial != "" {
		// Derive the device path using the LunSerial. The publishInfo.DevicePath may be incorrect due to Kernel
		// actions. Fallback to using the publishInfo.DevicePath if the multipath device cannot be derived.
		multipathDevice, err := c.dev.GetMultipathDeviceBySerial(ctx, hex.EncodeToString([]byte(publishInfo.IscsiLunSerial)))
		if err != nil {
			Logc(ctx).WithError(err).WithField("LunSerial", publishInfo.IscsiLunSerial).Debug(
				"Error finding multipath device by serial.")
		} else {
			Logc(ctx).WithFields(LogFields{
				"multipathDevice": multipathDevice,
				"LunSerial":       publishInfo.IscsiLunSerial,
			}).Debug("Found multipath device by serial.")
			devicePath = iscsi.DevPrefix + multipathDevice
		}
	}
	publishInfo.DevicePath = devicePath

	hostSessionMap := iscsiUtils.GetISCSIHostSessionMapForTarget(ctx, publishInfo.IscsiTargetIQN)
	if len(hostSessionMap) == 0 {
		// If we are in this block it likely means we have errored or had a pod restart after the iSCSI logout
		// and before the tracking file has been removed. We need to ensure the device was removed and remove
		// the tracking file, without going through the rest of the detach process.
		if convert.ToBool(publishInfo.LUKSEncryption) {
			var (
				err            error
				luksMapperPath string
			)
			fields := LogFields{"device": publishInfo.DevicePath}

			// Set device path to dm device to correctly verify legacy volumes.
			if luks.IsLegacyDevicePath(publishInfo.DevicePath) {
				luksMapperPath = publishInfo.DevicePath
				dmPath, dmErr := luks.GetDmDevicePathFromLUKSLegacyPath(ctx, c.cmd, publishInfo.DevicePath)
				if dmErr != nil {
					Logc(ctx).WithFields(fields).WithError(dmErr).Warn(
						"Could not determine dm device path from legacy LUKS device path. " +
							"Continuing with device removal.")
				} else {
					publishInfo.DevicePath = dmPath
				}
			} else if c.multipathDeviceBelongsToLUN(ctx, publishInfo.DevicePath, publishInfo.IscsiLunSerial) {
				luksMapperPath, err = c.dev.GetLUKSDeviceForMultipathDevice(publishInfo.DevicePath)
				if err != nil {
					if !errors.IsNotFoundError(err) {
						Logc(ctx).WithFields(fields).WithError(err).Warn(
							"Could not determine LUKS device path from multipath device. " +
								"Continuing with device removal.")
					}
					Logc(ctx).WithFields(fields).Info("No LUKS device path found from multipath device.")
				}
			}

			if err = locker.WithLock(ctx, func(ctx context.Context) error {
				return c.dev.EnsureLUKSDeviceClosedWithMaxWaitLimit(ctx, luksMapperPath)
			}); err != nil {
				if errors.Is(err, distlock.ErrLockDeleteFailed) {
					// In this case, we couldn't delete the lock.
					// Return an error so the caller can try again.
					Logc(ctx).WithFields(fields).WithError(err).Warn(
						"Distributed LUKS lock could not be deleted. " +
							"Returning an error so the caller can retry. " +
							"Manual cleanup may be required.",
					)
					return orchestratorErrorForLockError(err)
				}
				// ErrLockAcquireConflict and other transient errors: log and continue cleanup.
				Logc(ctx).WithError(err).Debug("Unable to remove LUKS device. Continuing with tracking file removal.")
			}
		}
		if c.multipathDeviceBelongsToLUN(ctx, publishInfo.DevicePath, publishInfo.IscsiLunSerial) {
			if err := c.dev.RemoveMultipathDeviceMappingWithRetries(ctx, publishInfo.DevicePath,
				removeMultipathDeviceMappingRetries, removeMultipathDeviceMappingRetryDelay); err != nil {
				Logc(ctx).Warn("Unable to remove multipath device. Continuing with tracking file removal.")
			}
		}
		return c.nodeHelper.DeleteTrackingInfo(ctx, volume)
	}

	deviceInfo, err := c.iscsi.GetDeviceInfoForLUN(ctx, hostSessionMap, int(publishInfo.IscsiLunNumber),
		publishInfo.IscsiTargetIQN, false)
	if err != nil {
		Logc(ctx).WithError(err).Debug("Could not find devices.")
		return fmt.Errorf("could not get device info: %v", err)
	} else if deviceInfo == nil {
		Logc(ctx).Debug("No devices found.")
	}

	if err = c.removeLUNFromPublishedISCSISessions(ctx, volume, publishInfo); err != nil {
		return err
	}

	var luksMapperPath string
	if convert.ToBool(publishInfo.LUKSEncryption) && publishInfo.DevicePath != "" {
		fields := LogFields{
			"lunID":           publishInfo.IscsiLunNumber,
			"publishedDevice": publishInfo.DevicePath,
		}

		// Use publishInfo.DevicePath (serial-resolved) rather than deviceInfo.MultipathDevice
		// (sysfs LUN discovery); the two can disagree when the kernel renumbers dm devices or
		// discovery finds a stale/wrong multipath node.
		// If the serial lookup failed, the path is the tracking file value, whose dm minor may now belong to
		// another volume; its LUKS device must not be closed.
		if c.multipathDeviceBelongsToLUN(ctx, publishInfo.DevicePath, publishInfo.IscsiLunSerial) {
			luksMapperPath, err = c.dev.GetLUKSDeviceForMultipathDevice(publishInfo.DevicePath)
			if err != nil {
				if !errors.IsNotFoundError(err) {
					Logc(ctx).WithFields(fields).WithError(err).Error(
						"Failed to get LUKS device path from multipath device.")
					return err
				}
				Logc(ctx).WithFields(fields).Info("No LUKS device path found from multipath device.")
			}
		}

		if luksMapperPath != "" {
			fields["luksDevice"] = luksMapperPath
			if err = locker.WithLock(ctx, func(ctx context.Context) error {
				return c.dev.EnsureLUKSDeviceClosedWithMaxWaitLimit(ctx, luksMapperPath)
			}); err != nil {
				if !errors.IsMaxWaitExceededError(err) {
					Logc(ctx).WithFields(fields).WithError(err).Error("Failed to close LUKS device.")
					return orchestratorErrorForLockError(err)
				}
				Logc(ctx).WithFields(fields).WithError(err).Debug("LUKS close wait time exceeded, continuing with device removal.")
			}

			if err = afterLuksCloseBeforeDeviceRemoval.Inject(); err != nil {
				return err
			}
		}

		// Set device path to dm device to correctly verify legacy volumes.
		if deviceInfo != nil && luks.IsLegacyDevicePath(publishInfo.DevicePath) {
			publishInfo.DevicePath = deviceInfo.MultipathDevice
		}
	}

	// Delete the device from the host.
	// mpathDevicePath is the device checked for a ghost multipath device below.
	// Default this value to the healed value from before. This must be tracked because if the SCSI devices
	// are already gone, the deviceInfo above may be nil.
	mpathDevicePath := publishInfo.DevicePath

	// flushDevicePath is the device given to the final 'multipath -f' below; empty means no final flush.
	// It defaults to the healed value for when PrepareDeviceForRemoval cannot flush the device itself.
	flushDevicePath := mpathDevicePath
	if deviceInfo != nil {
		// unmappedMpathDevice is the multipath device PrepareDeviceForRemoval left for the caller to remove.
		// It is empty when PrepareDeviceForRemoval already flushed the multipath device.
		unmappedMpathDevice, prepErr := c.iscsi.PrepareDeviceForRemoval(ctx, deviceInfo, publishInfo, nil,
			c.unsafeDetach, force)
		if prepErr != nil {
			if errors.IsISCSISameLunNumberError(prepErr) {
				// There is a need to pass all the publish infos this time
				unmappedMpathDevice, prepErr = c.iscsi.PrepareDeviceForRemoval(ctx, deviceInfo, publishInfo,
					c.readAllTrackingFiles(ctx), c.unsafeDetach, force)
				mpathDevicePath = unmappedMpathDevice
			}
			if prepErr != nil && !c.unsafeDetach {
				return prepErr
			}
		}
		if unmappedMpathDevice != "" {
			mpathDevicePath = unmappedMpathDevice
		} else if prepErr == nil && deviceInfo.MultipathDevice != "" {
			// PrepareDeviceForRemoval may have verified and flushed the discovered dm rather than the
			// stale recorded DevicePath; check that device for a ghost map instead of the recorded one.
			mpathDevicePath = iscsi.DevPrefix + strings.TrimPrefix(deviceInfo.MultipathDevice, iscsi.DevPrefix)
		}

		// If PrepareDeviceForRemoval succeeded, only flush the device it returned: an empty value means it already
		// flushed the map, and that must not be repeated because the dm minor can be reused by another device.
		// If it failed (unsafe detach), keep the default since the first flush may not have run.
		if prepErr == nil && deviceInfo.MultipathDevice != "" {
			flushDevicePath = unmappedMpathDevice
		}

		// If PrepareDeviceForRemoval unset deviceInfo.MultipathDevice and the recorded device no longer belongs to
		// this LUN, its dm minor may have been reused by another volume. Skip the flush and the ghost check for it.
		// The tracking file is still removed below.
		if prepErr == nil && deviceInfo.MultipathDevice == "" && publishInfo.IscsiLunSerial != "" &&
			!c.multipathDeviceBelongsToLUN(ctx, flushDevicePath, publishInfo.IscsiLunSerial) {
			flushDevicePath = ""
			mpathDevicePath = ""
		}
	}

	// Always check for a ghost multipath device.
	if mpathDevicePath != "" {
		if err = c.dev.RemoveGhostMultipathDevice(ctx, mpathDevicePath, publishInfo.IscsiLunSerial); err != nil {
			if !errors.IsNotFoundError(err) {
				Logc(ctx).WithFields(LogFields{
					"devicePath": mpathDevicePath,
				}).WithError(err).Warn("Failed to remove ghost multipath device.")
			}
		}
	}

	// Logout of the iSCSI session if appropriate for each applicable host.
	logout := true
	if publishInfo.SharedTarget {
		// Check for any remaining mounts for this iSCSI target.
		anyMounts, mountErr := c.iscsi.TargetHasMountedDevice(ctx, publishInfo.IscsiTargetIQN)
		// It's only safe to logout if there are no mounts and no error occurred when checking.
		logout = !anyMounts && mountErr == nil

		// Since there are no mounts and no error occurred, we should check the hosts for any remaining devices.
		if logout {
			for hostNumber, sessionNumber := range hostSessionMap {
				if !c.iscsi.SafeToLogOut(ctx, hostNumber, sessionNumber) {
					// If even one host session is in use, we can't logout of the iSCSI sessions.
					logout = false
					break
				}
			}
		}
	}

	if logout {
		Logc(ctx).Debug("Safe to log out.")

		// Acquiring the global self-healing session lock may impact parallelism,
		// but self-healing session operations are minimal and should complete quickly.
		// Therefore, a slight performance impact is acceptable to keep the code clean and maintainable.
		lockContext := "detachISCSIVolume.RemovePortalsFromSession"
		if !attemptLock(ctx, lockContext, iSCSISelfHealingSessionLock, sharedLocksNodeLockTimeout) {
			locks.Unlock(ctx, lockContext, iSCSISelfHealingSessionLock)
			return errors.MaxWaitExceededError("request waited too long for the lock")
		}
		c.iscsi.RemovePortalsFromSession(ctx, publishInfo, publishedISCSISessions)
		locks.Unlock(ctx, lockContext, iSCSISelfHealingSessionLock)

		if err = c.iscsi.Logout(ctx, publishInfo.IscsiTargetIQN, publishInfo.IscsiTargetPortal); err != nil {
			Logc(ctx).Error(err)
		}

		for _, portal := range publishInfo.IscsiPortals {
			if err = duringIscsiLogout.Inject(); err != nil {
				return err
			}

			if err = c.iscsi.Logout(ctx, publishInfo.IscsiTargetIQN, portal); err != nil {
				Logc(ctx).Error(err)
			}
		}
	}

	stagingTargetPath := publishInfo.GlobalMount

	// Ensure that the temporary mount point created during a filesystem expand operation is removed.
	if err = c.mount.UmountAndRemoveTemporaryMountPoint(ctx, stagingTargetPath); err != nil {
		Logc(ctx).WithFields(LogFields{
			"volumeId":          volume,
			"stagingTargetPath": stagingTargetPath,
		}).WithError(err).Errorf("Failed to remove directory in staging target path.")
		return fmt.Errorf("failed to remove temporary directory in staging target path %s; %w", stagingTargetPath, err)
	}

	// If the LUKS device still exists, it means the device was unable to be closed prior to removing the block
	// device. This can happen if the LUN was deleted or offline. It should be removable by this point. It needs
	// to be removed prior to removing the 'flushDevicePath' device below.
	if luksMapperPath != "" {
		if err = beforeLuksCloseAfterIscsiLogout.Inject(); err != nil {
			return err
		}

		if err = locker.WithLock(ctx, func(ctx context.Context) error {
			return c.dev.EnsureLUKSDeviceClosed(ctx, luksMapperPath)
		}); err != nil {
			if errors.Is(err, distlock.ErrLockDeleteFailed) {
				Logc(ctx).WithField("devicePath", luksMapperPath).Error(err.Error())
				return orchestratorErrorForLockError(err)
			}
			// ErrLockAcquireConflict and other transient errors: log warning and continue cleanup.
			Logc(ctx).WithFields(LogFields{
				"devicePath": luksMapperPath,
			}).WithError(err).Warning("Unable to remove LUKS mapper device.")
		}
		devices.LuksCloseDurations.RemoveDurationTracking(luksMapperPath)
	}

	// If there is multipath device, flush(remove) mappings
	if flushDevicePath != "" && c.multipathDeviceBelongsToLUN(ctx, flushDevicePath, publishInfo.IscsiLunSerial) {
		if err = c.dev.RemoveMultipathDeviceMappingWithRetries(ctx, flushDevicePath,
			removeMultipathDeviceMappingRetries, removeMultipathDeviceMappingRetryDelay); err != nil {
			return err
		}
	}

	return c.nodeHelper.DeleteTrackingInfo(ctx, volume)
}

// multipathDeviceBelongsToLUN reports whether devicePath still names the multipath map for the LUN with the
// given serial. The kernel reuses dm minor numbers, so a /dev/dm-N path resolved earlier may now refer to an
// unrelated device-mapper device; acting on it would fail or, worse, close another volume's LUKS device or
// remove another volume's map.
// Paths that are not /dev/dm-N, or LUNs without a serial, cannot be verified and are assumed to match.
func (c *Core) multipathDeviceBelongsToLUN(ctx context.Context, devicePath, lunSerial string) bool {
	if lunSerial == "" || !strings.HasPrefix(strings.TrimPrefix(devicePath, iscsi.DevPrefix), "dm-") {
		return true
	}
	fields := LogFields{"devicePath": devicePath, "lunSerial": lunSerial}
	deviceUUID, err := c.dev.GetMultipathDeviceUUID(devicePath)
	if err != nil {
		if errors.IsNotFoundError(err) {
			Logc(ctx).WithFields(fields).Debug("Multipath device no longer exists.")
			return false
		}
		Logc(ctx).WithFields(fields).WithError(err).Warn("Could not read multipath device UUID.")
		return true
	}
	expectedSerialHex := hex.EncodeToString([]byte(lunSerial))
	if !strings.HasPrefix(deviceUUID, "mpath-") || !strings.Contains(deviceUUID, expectedSerialHex) {
		fields["deviceUUID"] = deviceUUID
		Logc(ctx).WithFields(fields).Warn(
			"Device no longer belongs to this LUN; the multipath map was already removed.")
		return false
	}
	return true
}

func (c *Core) detachNVMeVolume(
	ctx context.Context, volume string, publishInfo *models.VolumePublishInfo, force bool,
) error {
	Logc(ctx).Debug(">>>> detachNVMeVolume")
	defer Logc(ctx).Debug("<<<< detachNVMeVolume")

	release, err := c.acquireLimiter(ctx, detachNVMeVolumeKey)
	if err != nil {
		return err
	}
	defer release()

	// Acquire self-healing read lock to allow parallel operations
	nvmeNodeOperationWaitingCount.Add(1)
	nvmeSelfHealingLock.RLock()
	defer nvmeSelfHealingLock.RUnlock()
	nvmeNodeOperationWaitingCount.Add(-1)

	nvmeSubsys := c.nvme.NewNVMeSubsystem(ctx, publishInfo.NVMeSubsystemNQN)
	// Get the device using 'nvme-cli' commands. Flush the device IOs.
	// Proceed further with detach flow, if device is not found.
	nvmeDev, err := nvmeSubsys.GetNVMeDevice(ctx, publishInfo.NVMeNamespaceUUID)
	if err != nil && !errors.IsNotFoundError(err) {
		return fmt.Errorf("failed to get NVMe device; %v", err)
	}

	devicePath := publishInfo.DevicePath
	if nvmeDev != nil {
		devicePath = nvmeDev.GetPath()
	}

	var luksMapperPath string
	if convert.ToBool(publishInfo.LUKSEncryption) && devicePath != "" {
		fields := LogFields{
			"namespace":     publishInfo.NVMeNamespaceUUID,
			"devicePath":    devicePath,
			"publishedPath": publishInfo.DevicePath,
		}

		luksMapperPath, err = c.dev.GetLUKSDevicePathForDevicePath(ctx, devicePath)
		if err != nil {
			if !errors.IsNotFoundError(err) {
				Logc(ctx).WithFields(fields).WithError(err).Error("Failed to get LUKS device path from device path.")
				return err
			}
			Logc(ctx).WithFields(fields).WithError(err).Debug("Failed to get LUKS device path from device path. " +
				"Device may already be removed.")
		}

		if luksMapperPath != "" {
			fields["luksMapperPath"] = luksMapperPath
			if err = c.dev.EnsureLUKSDeviceClosedWithMaxWaitLimit(ctx, luksMapperPath); err != nil {
				if !errors.IsMaxWaitExceededError(err) {
					Logc(ctx).WithFields(fields).WithError(err).Error("Failed to close LUKS device.")
					return err
				}
				Logc(ctx).WithFields(fields).WithError(err).Debug("LUKS close wait time exceeded, continuing with device removal.")
			}
			if err = afterNvmeLuksDeviceClosed.Inject(); err != nil {
				return err
			}
		}
	}

	// Attempt to flush the NVMe device.
	if !nvmeDev.IsNil() {
		if err = nvmeDev.FlushDevice(ctx, c.unsafeDetach, force); err != nil {
			locks.Lock(ctx, "detachNVMeVolume.FlushRetryCheck", nvmeFlushRetryMapLock)
			if NVMeNamespacesFlushRetry[publishInfo.NVMeNamespaceUUID].IsZero() {
				NVMeNamespacesFlushRetry[publishInfo.NVMeNamespaceUUID] = time.Now()
				locks.Unlock(ctx, "detachNVMeVolume.FlushRetryCheck", nvmeFlushRetryMapLock)
				return fmt.Errorf("failed to flush NVMe device; %v", err)
			}

			elapsed := time.Since(NVMeNamespacesFlushRetry[publishInfo.NVMeNamespaceUUID])
			locks.Unlock(ctx, "detachNVMeVolume.FlushRetryCheck", nvmeFlushRetryMapLock)

			if elapsed <= nvmeMaxFlushWaitDuration {
				Logc(ctx).WithFields(LogFields{
					"devicePath": devicePath,
					"namespace":  publishInfo.NVMeNamespaceUUID,
					"elapsed":    elapsed,
				}).WithError(err).Debug("Could not flush NVMe device.")
				return fmt.Errorf("failed to flush NVMe device; %v", err)
			}

			Logc(ctx).WithFields(LogFields{
				"namespace": publishInfo.NVMeNamespaceUUID,
				"elapsed":   elapsed,
				"maxWait":   nvmeMaxFlushWaitDuration,
			}).Warn("Could not flush device within expected time period.")
		}

		locks.Lock(ctx, "detachNVMeVolume.FlushRetryDelete", nvmeFlushRetryMapLock)
		delete(NVMeNamespacesFlushRetry, publishInfo.NVMeNamespaceUUID)
		locks.Unlock(ctx, "detachNVMeVolume.FlushRetryDelete", nvmeFlushRetryMapLock)
	}

	lockContext := "detachNVMeVolume.RemovePublishedNVMeSession"
	if !attemptLock(ctx, lockContext, nvmeSelfHealingSessionLock, sharedLocksNodeLockTimeout) {
		locks.Unlock(ctx, lockContext, nvmeSelfHealingSessionLock)
		return errors.MaxWaitExceededError("request waited too long for the lock")
	}
	c.nvme.RemovePublishedNVMeSession(&publishedNVMeSessions, publishInfo.NVMeSubsystemNQN,
		publishInfo.NVMeNamespaceUUID)
	locks.Unlock(ctx, lockContext, nvmeSelfHealingSessionLock)

	// Disconnect the subsystem if needed (handled under lock to prevent race conditions).
	if err = c.disconnectNVMeSubsystemIfNeeded(ctx, nvmeSubsys, publishInfo); err != nil {
		if errors.IsMaxWaitExceededError(err) {
			// Disconnect safety could not be checked in time. Return without disconnecting rather than risk
			// tearing down a subsystem a concurrent attach is using. The published-session state is already
			// released above; the temporary-mount unmount, LUKS close and tracking-info deletion are skipped
			// and run when kubelet retries NodeUnstageVolume.
			return err
		}
		Logc(ctx).WithError(err).Warn("Error during subsystem disconnect check.")
		// Any other disconnect failure is logged and cleanup continues.
	}

	if err = afterNvmeDisconnect.Inject(); err != nil {
		return err
	}

	stagingTargetPath := publishInfo.GlobalMount

	// Ensure that the temporary mount point created during a filesystem expand operation is removed.
	if err = c.mount.UmountAndRemoveTemporaryMountPoint(ctx, stagingTargetPath); err != nil {
		Logc(ctx).WithField("stagingTargetPath", stagingTargetPath).Errorf(
			"Failed to remove directory in staging target path; %v", err)
		return fmt.Errorf("failed to remove temporary directory in staging target path %s; %w", stagingTargetPath, err)
	}

	if luksMapperPath != "" {
		if err = c.dev.EnsureLUKSDeviceClosed(ctx, luksMapperPath); err != nil {
			Logc(ctx).WithFields(LogFields{
				"devicePath": luksMapperPath,
			}).WithError(err).Warning("Unable to remove LUKS mapper device.")
		}
		devices.LuksCloseDurations.RemoveDurationTracking(luksMapperPath)
	}

	if err = c.nodeHelper.DeleteTrackingInfo(ctx, volume); err != nil {
		return err
	}

	return nil
}

// removeLUNFromPublishedISCSISessions removes this volume's LUN entries from publishedISCSISessions
// under the global self-healing session lock, skipping any portal where the LUN number is owned by
// another volume.
func (c *Core) removeLUNFromPublishedISCSISessions(
	ctx context.Context, volume string, publishInfo *models.VolumePublishInfo,
) error {
	// Acquiring the global self-healing session lock may impact parallelism,
	// but self-healing session operations are minimal and should complete quickly.
	// Therefore, a slight performance impact is acceptable to keep the code clean and maintainable.
	lockContext := "detachISCSIVolume.RemoveLUNFromSessions"
	if !attemptLock(ctx, lockContext, iSCSISelfHealingSessionLock, sharedLocksNodeLockTimeout) {
		locks.Unlock(ctx, lockContext, iSCSISelfHealingSessionLock)
		return errors.MaxWaitExceededError("request waited too long for the lock")
	}
	if sessionPublishInfo := publishInfoForSessionLUNRemoval(ctx, volume, publishInfo, publishedISCSISessions); sessionPublishInfo != nil {
		c.iscsi.RemoveLUNFromSessions(ctx, sessionPublishInfo, publishedISCSISessions)
	}
	locks.Unlock(ctx, lockContext, iSCSISelfHealingSessionLock)
	return nil
}

// publishInfoForSessionLUNRemoval returns a VolumePublishInfo scoped to portals where the recorded
// LUN number is not currently owned by another volume in sessions. When a stale tracking file's LUN
// number has been reused by a live volume on the same portal, skipping that portal prevents removing
// the live volume from iSCSI self-healing tracking. Returns nil if every portal belongs to another volume.
func publishInfoForSessionLUNRemoval(
	ctx context.Context, volume string, publishInfo *models.VolumePublishInfo, sessions *models.ISCSISessions,
) *models.VolumePublishInfo {
	if publishInfo == nil || sessions == nil || volume == "" {
		return publishInfo
	}

	allPortals := allISCSIPortals(publishInfo)
	if len(allPortals) == 0 {
		return publishInfo
	}

	keptPortals := make([]string, 0, len(allPortals))
	skipped := false
	for _, portal := range allPortals {
		if ownerVolID, err := sessions.VolumeIDForPortalAndLUN(portal, publishInfo.IscsiLunNumber); err == nil &&
			ownerVolID != "" && ownerVolID != volume {
			skipped = true
			Logc(ctx).WithFields(LogFields{
				"volume":      volume,
				"ownerVolume": ownerVolID,
				"portal":      portal,
				"lunID":       publishInfo.IscsiLunNumber,
			}).Debug("LUN number in published iSCSI sessions belongs to another volume; skipping session removal for portal.")
			continue
		}
		keptPortals = append(keptPortals, portal)
	}

	if !skipped {
		return publishInfo
	}
	if len(keptPortals) == 0 {
		return nil
	}

	filtered := publishInfo.DeepCopy()
	filtered.IscsiTargetPortal = keptPortals[0]
	filtered.IscsiPortals = keptPortals[1:]
	return filtered
}

func allISCSIPortals(publishInfo *models.VolumePublishInfo) []string {
	visited := make(map[string]struct{}, len(publishInfo.IscsiPortals)+1)
	portals := make([]string, 0, len(publishInfo.IscsiPortals)+1)
	for _, portal := range append([]string{publishInfo.IscsiTargetPortal}, publishInfo.IscsiPortals...) {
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

func (c *Core) trackingFilePath(volume string) string {
	return path.Join(tridentconfig.VolumeTrackingInfoPath, volume+".json")
}
