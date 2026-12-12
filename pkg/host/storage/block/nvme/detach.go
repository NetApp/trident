// Copyright 2026 NetApp, Inc. All Rights Reserved.

package nvme

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/netapp/trident/internal/fiji"
	. "github.com/netapp/trident/logging"
	"github.com/netapp/trident/pkg/host/service/nvme"
	"github.com/netapp/trident/pkg/locks/distlock"
	tridenterrors "github.com/netapp/trident/utils/errors"
	"github.com/netapp/trident/utils/models"
)

const (
	// luksCloseMaxWait is how long a busy LUKS mapper fails the detach before the detach goes on without it.
	luksCloseMaxWait = 2 * time.Minute
	// flushMaxWait is how long a failing flush fails the detach before the detach goes on without it.
	flushMaxWait = 6 * time.Minute
)

var (
	afterNvmeLuksDeviceClosed fiji.Injector = fiji.Register("afterNvmeLuksDeviceClosed", "node_core")
	afterNvmeDisconnect       fiji.Injector = fiji.Register("afterNvmeDisconnect", "node_core")
)

// Detach detaches an NVMe namespace from the host: it removes the temporary expand mount and the global mount,
// closes LUKS and flushes the namespace, then unpublishes it and disconnects the subsystem if no other published
// namespace uses it, then closes a LUKS mapper still open. A state without a device stack, or a LUKS state
// without its crypt layer, is resolved from the host first.
//
// Failures the caller retries (kubelet retries NodeUnstageVolume):
//   - A busy mapper fails the detach until its first failure is luksCloseMaxWait old; after that the detach goes on
//     and the mapper is closed again after the disconnect; a mapper still busy then is left open.
//   - A failed flush fails the detach until its first failure is flushMaxWait old; after that the detach goes on.
//     spec.IgnoreFlushErrors (unsafe detach) ignores flush failures from the start.
//   - A MaxWaitExceeded error means the subsystem lock was too slow; the subsystem stays connected and the
//     mapper is not removed, so the caller retries. Other disconnect failures are logged and the detach goes on.
//   - A LUKS lease error on the first close fails the detach. On the final close, only a lease that could not be
//     deleted fails it; a lease held by another host is logged and the detach goes on.
//
// A crypt layer found on the host but missing from state (crash between LUKS open and the tracking write) is
// added to state.Devices.
func (d *Driver) Detach(
	ctx context.Context, volumeID string, state *models.VolumeAttachState, spec *models.VolumeDetachSpec,
) error {
	if state == nil {
		return fmt.Errorf("nil attachment state for volume %s detach", volumeID)
	}
	subNQN := state.NVMeSubsystemNQN
	nsUUID := state.NVMeNamespaceUUID
	targetIPs := state.NVMeTargetIPs
	fields := LogFields{
		"volumeID":  volumeID,
		"subsystem": subNQN,
		"namespace": nsUUID,
		"targetIPs": targetIPs,
	}
	Logc(ctx).WithFields(fields).Info("Detaching NVMe volume.")

	release, err := d.acquireLimiter(ctx, detachKey)
	if err != nil {
		return err
	}
	defer release()

	d.waitLock.RLock()
	defer d.waitLock.RUnlock()
	if err := d.resolveDevices(ctx, state, spec.InternalID); err != nil {
		return err
	}
	luksCloseDeferred, err := d.detachBlockStack(ctx, volumeID, state, spec)
	if err != nil {
		return err
	}

	d.unpublish(state.NVMeSubsystemNQN, state.NVMeNamespaceUUID)
	if err := d.disconnectIfUnpublished(ctx, state, true); err != nil {
		if tridenterrors.IsMaxWaitExceededError(err) {
			return err
		}
		Logc(ctx).WithError(err).Warn("Error during subsystem disconnect check.")
	}
	if err := afterNvmeDisconnect.Inject(); err != nil {
		return err
	}

	// Only a close deferred past the wait is left for removeMapper; otherwise the mapper and its lease are gone.
	var mapperClosed bool
	if luksCloseDeferred {
		if mapperClosed, err = d.removeMapper(ctx, volumeID, spec.InternalID, state); err != nil {
			return err
		}
	}
	if _, hasCrypt := state.BlockAttachInfo.Devices.Find(models.BlockDeviceCrypt); hasCrypt || state.Encryption.IsLUKS() {
		d.clearFailure(d.luksCloseFailedAt, volumeID)
	}

	// A mapper that was still open at the first check kept a subsystem with no live path connected. Now that it
	// is closed, check again so the subsystem is not left connected with dead paths.
	if mapperClosed {
		if err := d.disconnectIfUnpublished(ctx, state, false); err != nil {
			Logc(ctx).WithError(err).Warn("Error during subsystem disconnect check after removing the mapper.")
		}
	}
	return nil
}

// detachBlockStack removes the global mount, closes LUKS and flushes the namespace. It reports whether the
// LUKS close was deferred past luksCloseMaxWait, which leaves the mapper, and its lease, for removeMapper.
func (d *Driver) detachBlockStack(
	ctx context.Context, volumeID string, state *models.VolumeAttachState, spec *models.VolumeDetachSpec,
) (luksCloseDeferred bool, err error) {
	nqn := state.NVMeSubsystemNQN
	nsUUID := state.NVMeNamespaceUUID
	deviceStack := state.BlockAttachInfo.Devices
	globalMount := state.GlobalMount
	forceDetach := spec.Force

	fields := LogFields{
		"volumeID":    volumeID,
		"subsystem":   nqn,
		"namespace":   nsUUID,
		"forceDetach": forceDetach,
		"deviceStack": deviceStack,
		"globalMount": globalMount,
	}
	Logc(ctx).WithFields(fields).Info("Detaching NVMe volume.")

	// Phase 0: Find what is still on the host.
	// A namespace that is not found does not stop the detach; the remaining host state is still cleaned up.
	nvmeDev, err := d.nvme.DeviceByUUID(ctx, nqn, nsUUID)
	if err != nil {
		if !tridenterrors.IsNotFoundError(err) {
			return false, fmt.Errorf("failed to get NVMe device: %w", err)
		}
		Logc(ctx).WithFields(fields).WithError(err).Debug("NVMe namespace not found; continuing with detach.")
	}

	// Phase 1: Remove the temporary mount a failed expand may have left under the staging path, before the LUKS
	// close: a mapper mounted there cannot close.
	if globalMount != "" {
		if err := d.filesystem.RemoveExpandMount(ctx, globalMount); err != nil {
			if !forceDetach {
				return false, fmt.Errorf("failed to remove temporary directory in staging target path %s; %w", globalMount, err)
			}
			Logc(ctx).WithFields(fields).WithError(err).Warn("Failed to remove temporary expand mount; ignoring.")
		}
	}

	// Remove the global mount.
	// If force == true, ignore errors.
	// This is a NOP for raw block volumes and for volumes staged without a global mount (CSI).
	if globalMount == "" {
		Logc(ctx).WithFields(fields).Debug("No global mount to remove.")
	} else if err := d.filesystem.EnsureUnmount(ctx, globalMount, forceDetach); err != nil {
		if !forceDetach {
			Logc(ctx).WithFields(fields).Error("Failed to remove global mount for volume.")
			return false, err
		}
		Logc(ctx).WithFields(fields).Warn("Failed to remove global mount for volume; ignoring.")
	}

	// Phase 2: Close the LUKS mapper.
	// This must run even when the namespace and its paths are gone, because the mapper outlives them.
	var cryptUUID string
	if luksInfo, ok := deviceStack.Find(models.BlockDeviceCrypt); ok {
		cryptUUID = luksInfo.ID
	}
	if cryptUUID != "" || state.Encryption.IsLUKS() {
		Logc(ctx).WithField("UUID", cryptUUID).Info("Closing LUKS device.")
		// A force detach still waits for the mapper to close, up to luksCloseMaxWait.
		volInfo := luksVolume(volumeID, spec.InternalID, state.ProvisionerAccessMode)
		if err := d.luks.EnsureClose(ctx, volInfo, cryptUUID, false); err != nil {
			// A lease error is not a busy mapper, so it fails the detach without starting the wait.
			if isLeaseError(err) {
				Logc(ctx).WithField("UUID", cryptUUID).WithError(err).Error("Failed to close LUKS device.")
				return false, err
			}
			// Past the wait, removeMapper closes the mapper once the transport is gone.
			if !errors.Is(err, context.DeadlineExceeded) &&
				d.failingFor(d.luksCloseFailedAt, volumeID) <= luksCloseMaxWait {
				Logc(ctx).WithField("UUID", cryptUUID).WithError(err).Error("Failed to close LUKS device.")
				return false, err
			}
			Logc(ctx).WithField("UUID", cryptUUID).WithError(err).Debug("LUKS close wait time exceeded, continuing with device removal.")
			luksCloseDeferred = true
		}
		if err := afterNvmeLuksDeviceClosed.Inject(); err != nil {
			return false, err
		}
	}

	// Phase 3: Flush the namespace.
	// The service flushes only while the namespace has a live path; a flush on a dead path would block.
	if nvmeDev != nil {
		Logc(ctx).WithField("namespace", nsUUID).Info("Flushing NVMe device.")
		opts := nvme.FlushOptions{Force: forceDetach, IgnoreErrors: spec.IgnoreFlushErrors}
		if err := d.nvme.EnsureFlush(ctx, nvmeDev, opts); err != nil {
			if !nvme.IsFlushError(err) {
				Logc(ctx).WithField("namespace", nsUUID).WithError(err).Error("Failed to flush NVMe device.")
				return false, err
			}
			if elapsed := d.failingFor(d.nvmeFlushFailedAt, nsUUID); elapsed <= flushMaxWait {
				Logc(ctx).WithFields(LogFields{
					"namespace": nsUUID,
					"elapsed":   elapsed,
				}).WithError(err).Debug("Could not flush NVMe device.")
				return false, fmt.Errorf("failed to flush NVMe device; %v", err)
			}
			Logc(ctx).WithFields(LogFields{
				"namespace": nsUUID,
				"maxWait":   flushMaxWait,
			}).Warn("Could not flush device within expected time period.")
		}
		d.clearFailure(d.nvmeFlushFailedAt, nsUUID)
	}

	Logc(ctx).WithFields(fields).Info("NVMe volume block stack detached.")
	return luksCloseDeferred, nil
}

// disconnect disconnects the namespace's subsystem from the host unless a namespace device on it may be in use.
// The caller has already found that no published namespace uses the subsystem and holds its subsystem lock.
// Idle namespaces of other volumes do not keep the subsystem connected, since they would leave dead paths behind.
func (d *Driver) disconnect(ctx context.Context, state *models.VolumeAttachState) error {
	nqn := state.NVMeSubsystemNQN
	sub, err := d.nvme.Subsystem(ctx, nqn)
	if err != nil {
		if tridenterrors.IsNotFoundError(err) {
			return nil
		}
		Logc(ctx).WithField("subsystem", nqn).WithError(err).Debug("Error disconnecting subsystem.")
		return err
	}
	return d.disconnectIfIdle(ctx, nqn, sub, "is idle")
}

// removeMapper closes the volume's LUKS mapper if one is still open after the disconnect step, whether
// the subsystem was disconnected: a mapper left over may be a ghost with dirty buffers. A mapper that is still
// busy is left open. Failures are logged, not returned, except a lease that could not be deleted or a
// critical-section failure under an RWX lease (sticky holder): those fail the detach so kubelet retries
// instead of dropping tracking while peers stay blocked. Other close failures (RWO ghost mappers, conflict)
// are logged so unstage can finish as on master. It reports whether it closed a mapper that was open.
func (d *Driver) removeMapper(
	ctx context.Context, volumeID, internalID string, state *models.VolumeAttachState,
) (bool, error) {
	luksInfo, ok := state.BlockAttachInfo.Devices.Find(models.BlockDeviceCrypt)
	if !ok || luksInfo.ID == "" {
		return false, nil
	}
	Logc(ctx).WithField("UUID", luksInfo.ID).Info("Ensuring LUKS device is removed.")

	_, lookupErr := d.luks.DeviceByUUID(ctx, luksInfo.ID)
	volInfo := luksVolume(volumeID, internalID, state.ProvisionerAccessMode)
	if err := d.luks.EnsureClose(ctx, volInfo, luksInfo.ID, true); err != nil {
		if errors.Is(err, distlock.ErrLockDeleteFailed) || errors.Is(err, distlock.ErrCriticalSectionFailed) {
			Logc(ctx).WithField("devicePath", luksInfo.ID).Error(err.Error())
			return false, err
		}
		Logc(ctx).WithField("UUID", luksInfo.ID).WithError(err).Warn("Unable to remove LUKS mapper device.")
		return false, nil
	}
	return lookupErr == nil, nil
}

// failingFor starts the clock for key in failures if this is its first failure, and returns the time since then.
// Entries are cleared by clearFailure on the success path. A volume deleted mid-detach never calls clearFailure,
// so its entry remains until the process exits — the same behavior as master's LuksCloseDurations. The maps
// are small (one entry per volume in its retry window) and reset on restart, so this is acceptable.
func (d *Driver) failingFor(failures map[string]time.Time, key string) time.Duration {
	d.failuresLock.Lock()
	defer d.failuresLock.Unlock()
	if _, ok := failures[key]; !ok {
		failures[key] = time.Now()
	}
	return time.Since(failures[key])
}

func (d *Driver) clearFailure(failures map[string]time.Time, key string) {
	d.failuresLock.Lock()
	defer d.failuresLock.Unlock()
	delete(failures, key)
}
