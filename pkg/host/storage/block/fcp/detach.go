// Copyright 2026 NetApp, Inc. All Rights Reserved.

package fcp

import (
	"context"
	"errors"
	"fmt"
	"time"

	. "github.com/netapp/trident/logging"
	"github.com/netapp/trident/pkg/host/service/fcp"
	"github.com/netapp/trident/pkg/host/service/luks"
	"github.com/netapp/trident/pkg/host/service/mpath"
	"github.com/netapp/trident/pkg/locks/distlock"
	tridenterrors "github.com/netapp/trident/utils/errors"
	"github.com/netapp/trident/utils/models"
)

const (
	luksCloseMaxWait  = 2 * time.Minute
	mpathFlushMaxWait = 6 * time.Minute
)

// Detach tears down an FCP volume's block device stack.
// Unlike iSCSI, there is no session logout: the HBA manages fabric connectivity
// and Trident never issues a disconnect command.
func (d *Driver) Detach(
	ctx context.Context, volumeID string, state *models.VolumeAttachState, spec *models.VolumeDetachSpec,
) error {
	if volumeID == "" {
		return errors.New("cannot detach FCP volume with no volume ID")
	}
	if state == nil {
		return fmt.Errorf("cannot detach FCP volume %s with no attachment state", volumeID)
	}
	if spec == nil {
		return fmt.Errorf("cannot detach FCP volume %s with no specification", volumeID)
	}
	wwnn := state.FCTargetWWNN
	deviceStack := state.BlockAttachInfo.Devices
	globalMount := state.GlobalMount
	forceDetach := spec.Force

	fields := LogFields{
		"volumeID":    volumeID,
		"wwnn":        wwnn,
		"forceDetach": forceDetach,
		"deviceStack": deviceStack,
		"globalMount": globalMount,
	}
	Logc(ctx).WithFields(fields).Info("Detaching FCP volume.")

	release, err := d.acquireLimiter(ctx, detachKey)
	if err != nil {
		return err
	}
	defer release()

	if err := d.reconcileDeviceStack(ctx, state, spec.InternalID); err != nil {
		return err
	}
	deviceStack = state.Devices

	// Phase 0: Assess transport state.
	// If no remote ports are visible for the target, the device stack cannot be
	// flushed safely. Escalate to force detach, matching iSCSI's behavior when
	// sessions are missing.
	if _, err := d.fcp.PathsForTarget(ctx, wwnn); err != nil {
		if errors.Is(err, fcp.ErrNoHosts) || errors.Is(err, fcp.ErrNoTargetIDs) || fcp.IsNonRetryable(err) {
			Logc(ctx).WithError(err).Warn("No FCP paths to target; escalating to force detach.")
			forceDetach = true
		} else {
			Logc(ctx).WithError(err).Error("Failed to query FCP paths for target.")
			return err
		}
	}

	// Phase 1: Remove the global mount.
	// First, clean up any temporary expand mount that a failed expand may have left under the staging path —
	// a mapper mounted there cannot close. Then remove the main global mount.
	if globalMount != "" {
		if err := d.filesystem.RemoveExpandMount(ctx, globalMount); err != nil {
			Logc(ctx).WithFields(fields).WithError(err).Error("Failed to remove the temporary expand mount.")
			return fmt.Errorf("failed to remove temporary directory in staging target path %s; %w", globalMount, err)
		}
	}
	if globalMount == "" {
		Logc(ctx).WithFields(fields).Debug("No global mount to remove.")
	} else if err := d.filesystem.EnsureUnmount(ctx, globalMount, forceDetach); err != nil {
		if !forceDetach {
			Logc(ctx).WithFields(fields).Error("Failed to remove global mount for volume.")
			return err
		}
		Logc(ctx).WithFields(fields).Warn("Failed to remove global mount for volume; ignoring.")
	}

	// Phase 2: Tear down the device stack (LUKS → mpath → SCSI).
	var (
		cryptUUID string
		mpathUUID string
		diskUUID  string
	)

	// Close the LUKS device first (top of stack). Done even if underlying mpath and SCSI devices are gone.
	// A LUKS volume with no crypt entry still calls EnsureClose so an RWX lease left by a failed attach is released.
	// Once the close has failed for longer than luksCloseMaxWait, the teardown continues.
	volInfo := luks.MakeVolumeInfo(volumeID, spec.InternalID, state.ProvisionerAccessMode)
	if luksInfo, ok := deviceStack.Find(models.BlockDeviceCrypt); ok {
		cryptUUID = luksInfo.ID
	}
	if cryptUUID != "" || state.Encryption.IsLUKS() {
		Logc(ctx).WithField("UUID", cryptUUID).Info("Closing LUKS device.")
		if err := d.closeLUKS(ctx, volInfo, cryptUUID); err != nil {
			return err
		}
	}

	// Flush the mpath device. Done even if SCSI devices are already gone.
	// The teardown continues once the flush has failed with no usable path for longer than mpathFlushMaxWait,
	// honors IgnoreFlushErrors, and cleans up ghosts on failure.
	// Force skips the flush; the map is removed after the disks.
	ignoreFlushErrors := spec.IgnoreFlushErrors
	if mpathInfo, ok := deviceStack.Find(models.BlockDeviceMpath); ok && mpathInfo.ID != "" {
		mpathUUID = mpathInfo.ID
	}
	if mpathUUID != "" && !forceDetach {
		Logc(ctx).WithField("UUID", mpathUUID).Info("Flushing multipath device.")
		expired, err := d.flushMpath(ctx, mpathUUID, state.FCPLunSerial, spec.IgnoreFlushErrors)
		if err != nil {
			return err
		}
		ignoreFlushErrors = ignoreFlushErrors || expired
	}

	// Remove all SCSI disks matching the WWID. EnsureDelete is idempotent.
	if diskInfo, ok := deviceStack.Find(models.BlockDeviceDisk); ok && diskInfo.ID != "" {
		Logc(ctx).WithField("WWID", diskInfo.ID).Info("Removing SCSI disk(s).")
		if err := d.scsi.EnsureDelete(ctx, diskInfo.ID, forceDetach || ignoreFlushErrors); err != nil {
			if !ignoreFlushErrors {
				Logc(ctx).WithField("WWID", diskInfo.ID).Error("Failed to remove SCSI disk(s).")
				return fmt.Errorf("failed to delete SCSI devices with WWID: %s; %w", diskInfo.ID, err)
			}
			Logc(ctx).WithField("WWID", diskInfo.ID).WithError(err).Warn("Failed to remove SCSI disk(s); continuing.")
		}
		diskUUID = diskInfo.ID
	}

	// Always check for and remove any ghost multipath device.
	if mpathUUID != "" {
		d.removeGhostDevice(ctx, mpathUUID, state.FCPLunSerial)
	}

	// Phase 3: NO transport teardown.
	// FCP has no software session to log out. The HBA manages fabric connectivity;
	// Trident never disconnects an FC HBA from the fabric.

	// Phase 4: Remove any lingering devices.
	if cryptUUID != "" {
		if _, err := d.removeMapper(ctx, volumeID, spec.InternalID, state); err != nil {
			return err
		}
	}

	if mpathUUID != "" {
		Logc(ctx).WithField("UUID", mpathUUID).Info("Ensuring multipath device is removed.")
		if err := d.mpath.EnsureFlush(ctx, mpathUUID, true); err != nil {
			Logc(ctx).WithError(err).Warn("Multipath device removal failed; device may be orphaned.")
			if !mpath.IsNoUsablePathsError(err) {
				return err
			}
		}
	}

	if diskUUID != "" {
		Logc(ctx).WithField("WWID", diskUUID).Info("Ensuring SCSI disk(s) are removed.")
		if err := d.scsi.EnsureDelete(ctx, diskUUID, forceDetach || ignoreFlushErrors); err != nil {
			Logc(ctx).WithField("WWID", diskUUID).Warn("Failed to remove SCSI disk(s); disks may be orphaned.")
		}
	}

	Logc(ctx).WithFields(fields).Info("FCP volume detached.")
	return nil
}

// removeMapper closes the volume's LUKS mapper if one is still open after the stack teardown. A mapper that is
// still busy is left open. Failures are logged, not returned, except a lease that could not be deleted or a failed
// critical section under an RWX lease, which keeps the lease sticky until a retry (as on master).
// It reports whether it closed a mapper that was open.
func (d *Driver) removeMapper(
	ctx context.Context, volumeID, internalID string, state *models.VolumeAttachState,
) (bool, error) {
	luksInfo, ok := state.BlockAttachInfo.Devices.Find(models.BlockDeviceCrypt)
	if !ok || luksInfo.ID == "" {
		return false, nil
	}
	Logc(ctx).WithField("UUID", luksInfo.ID).Info("Ensuring LUKS device is removed.")

	_, lookupErr := d.luks.DeviceByUUID(ctx, luksInfo.ID)
	volInfo := luks.MakeVolumeInfo(volumeID, internalID, state.ProvisionerAccessMode)
	err := d.luks.EnsureClose(ctx, volInfo, luksInfo.ID)
	if errors.Is(err, distlock.ErrLockDeleteFailed) || errors.Is(err, distlock.ErrCriticalSectionFailed) {
		Logc(ctx).WithField("devicePath", luksInfo.ID).Error(err.Error())
		return false, err
	}
	d.clearFailure(d.luksCloseFailedAt, volumeID)
	if err != nil {
		Logc(ctx).WithField("UUID", luksInfo.ID).WithError(err).Warn("Unable to remove LUKS mapper device.")
		return false, nil
	}
	return lookupErr == nil, nil
}

func (d *Driver) closeLUKS(ctx context.Context, volInfo luks.VolumeInfo, cryptUUID string) error {
	err := d.luks.EnsureClose(ctx, volInfo, cryptUUID)
	switch {
	case err == nil:
		d.clearFailure(d.luksCloseFailedAt, volInfo.Name)
		return nil
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded),
		errors.Is(err, distlock.ErrLockAcquireConflict), errors.Is(err, distlock.ErrLockDeleteFailed),
		d.failingFor(d.luksCloseFailedAt, volInfo.Name) <= luksCloseMaxWait:
		Logc(ctx).WithField("UUID", cryptUUID).WithError(err).Error("Failed to close LUKS device.")
		return err
	}
	Logc(ctx).WithField("UUID", cryptUUID).WithError(err).
		Warn("LUKS close window expired; continuing with device removal.")
	return nil
}

func (d *Driver) mpathFlushExpired(mpathUUID string, err error) bool {
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return false
	case !mpath.IsNoUsablePathsError(err):
		d.clearFailure(d.mpathFlushFailedAt, mpathUUID)
		return false
	case d.failingFor(d.mpathFlushFailedAt, mpathUUID) <= mpathFlushMaxWait:
		return false
	}
	d.clearFailure(d.mpathFlushFailedAt, mpathUUID)
	return true
}

func (d *Driver) failingFor(failedAt map[string]time.Time, id string) time.Duration {
	d.failedAtLock.Lock()
	defer d.failedAtLock.Unlock()
	first, ok := failedAt[id]
	if !ok {
		failedAt[id] = time.Now()
		return 0
	}
	return time.Since(first)
}

func (d *Driver) clearFailure(failedAt map[string]time.Time, id string) {
	d.failedAtLock.Lock()
	defer d.failedAtLock.Unlock()
	delete(failedAt, id)
}

// flushMpath asks the mpath service to flush/remove the map, then applies driver policy: continue once the
// failure window expires or on IgnoreFlushErrors, and best-effort ghost cleanup on failure.
func (d *Driver) flushMpath(
	ctx context.Context, mpathUUID, lunSerial string, ignoreErrors bool,
) (windowExpired bool, err error) {
	err = d.mpath.EnsureFlush(ctx, mpathUUID, false)
	if err == nil {
		d.clearFailure(d.mpathFlushFailedAt, mpathUUID)
		return false, nil
	}
	expired := d.mpathFlushExpired(mpathUUID, err)
	d.removeGhostDevice(ctx, mpathUUID, lunSerial)

	fields := LogFields{"UUID": mpathUUID}
	if expired {
		Logc(ctx).WithFields(fields).WithError(err).Warn("Ignoring multipath flush failure; continuing with device removal.")
		return true, nil
	}
	if ignoreErrors {
		Logc(ctx).WithFields(fields).WithError(err).Warn("Ignoring multipath flush failure; continuing with device removal.")
		return false, nil
	}

	Logc(ctx).WithFields(fields).WithError(err).Error("Failed to flush multipath device.")
	return false, err
}

func (d *Driver) removeGhostDevice(ctx context.Context, mpathUUID, lunSerial string) {
	if err := d.mpath.RemoveGhostDevice(ctx, mpathUUID, lunSerial); err != nil && !tridenterrors.IsNotFoundError(err) {
		Logc(ctx).WithField("UUID", mpathUUID).WithError(err).Warn("Failed to remove ghost multipath device.")
	}
}
