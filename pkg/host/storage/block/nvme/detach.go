// Copyright 2026 NetApp, Inc. All Rights Reserved.

package nvme

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/netapp/trident/internal/fiji"
	. "github.com/netapp/trident/logging"
	"github.com/netapp/trident/pkg/host/service/luks"
	"github.com/netapp/trident/pkg/host/service/nvme"
	"github.com/netapp/trident/pkg/locks/distlock"
	tridenterrors "github.com/netapp/trident/utils/errors"
	"github.com/netapp/trident/utils/models"
)

const (
	luksCloseMaxWait = 2 * time.Minute
	flushMaxWait     = 6 * time.Minute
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
//   - LUKS close failures fail the detach until the close has failed for longer than luksCloseMaxWait, then the
//     detach continues. Phase 4 closes any lingering mapper after disconnect.
//   - NVMe flush failures fail the detach until the flush has failed for longer than flushMaxWait, then the
//     detach continues. spec.IgnoreFlushErrors (unsafe detach) ignores flush failures from the start.
//   - A MaxWaitExceeded error means the subsystem lock was too slow; the subsystem stays connected and the
//     mapper is not removed, so the caller retries. Other disconnect failures are logged and the detach goes on.
//   - On the final close, only a lease that could not be deleted fails the detach; a lease held by another host
//     is logged and the detach goes on.
//
// A crypt layer found on the host but missing from state (crash between LUKS open and the tracking write) is
// added to state.Devices.
func (d *Driver) Detach(
	ctx context.Context, volumeID string, state *models.VolumeAttachState, spec *models.VolumeDetachSpec,
) error {
	if volumeID == "" {
		return errors.New("cannot detach NVMe volume with no volume ID")
	}
	if state == nil {
		return fmt.Errorf("cannot detach NVMe volume %s with no attachment state", volumeID)
	}
	if spec == nil {
		return fmt.Errorf("cannot detach NVMe volume %s with no specification", volumeID)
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
	if err := d.reconcileDeviceStack(ctx, state, spec.InternalID); err != nil {
		return err
	}
	if err := d.detachBlockStack(ctx, volumeID, state, spec); err != nil {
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

	var mapperClosed bool
	if luksInfo, ok := state.BlockAttachInfo.Devices.Find(models.BlockDeviceCrypt); ok && luksInfo.ID != "" {
		if mapperClosed, err = d.removeMapper(ctx, volumeID, spec.InternalID, state); err != nil {
			return err
		}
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

// detachBlockStack removes the global mount, closes LUKS and flushes the namespace.
func (d *Driver) detachBlockStack(
	ctx context.Context, volumeID string, state *models.VolumeAttachState, spec *models.VolumeDetachSpec,
) error {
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
			return fmt.Errorf("failed to get NVMe device: %w", err)
		}
		Logc(ctx).WithFields(fields).WithError(err).Debug("NVMe namespace not found; continuing with detach.")
	}

	// Phase 1: Remove the temporary mount a failed expand may have left under the staging path, before the LUKS
	// close: a mapper mounted there cannot close.
	if globalMount != "" {
		if err := d.filesystem.RemoveExpandMount(ctx, globalMount); err != nil {
			if !forceDetach {
				return fmt.Errorf("failed to remove temporary directory in staging target path %s; %w", globalMount, err)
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
			return err
		}
		Logc(ctx).WithFields(fields).Warn("Failed to remove global mount for volume; ignoring.")
	}

	// Phase 2: Close the LUKS mapper.
	// This must run even when the namespace and its paths are gone, because the mapper outlives them.
	// Once the close has failed for longer than luksCloseMaxWait, the teardown continues.
	var cryptUUID string
	if luksInfo, ok := deviceStack.Find(models.BlockDeviceCrypt); ok {
		cryptUUID = luksInfo.ID
	}
	if cryptUUID != "" || state.Encryption.IsLUKS() {
		Logc(ctx).WithField("UUID", cryptUUID).Info("Closing LUKS device.")
		volInfo := luks.MakeVolumeInfo(volumeID, spec.InternalID, state.ProvisionerAccessMode)
		if err := d.closeLUKS(ctx, volInfo, cryptUUID); err != nil {
			return err
		}
		if err := afterNvmeLuksDeviceClosed.Inject(); err != nil {
			return err
		}
	}

	// Phase 3: Flush the namespace.
	// The service flushes only while the namespace has a live path; a flush on a dead path would block.
	// Once the flush has failed for longer than flushMaxWait, the teardown continues.
	if nvmeDev != nil {
		Logc(ctx).WithField("namespace", nsUUID).Info("Flushing NVMe device.")
		opts := nvme.FlushOptions{Force: forceDetach, IgnoreErrors: spec.IgnoreFlushErrors}
		flushID := strings.ToLower(nsUUID)
		if err := d.nvme.EnsureFlush(ctx, nvmeDev, opts); err != nil {
			if !d.flushExpired(flushID, err) {
				Logc(ctx).WithField("namespace", nsUUID).WithError(err).Error("Failed to flush NVMe device.")
				return err
			}
			Logc(ctx).WithField("namespace", nsUUID).WithError(err).Warn("NVMe flush window expired; continuing.")
		} else {
			d.clearFailure(d.flushFailedAt, flushID)
		}
	}

	Logc(ctx).WithFields(fields).Info("NVMe volume block stack detached.")
	return nil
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
// busy is left open. Failures are logged, not returned, except a lease that could not be deleted or a failed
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

func (d *Driver) flushExpired(flushID string, err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || !nvme.IsFlushError(err) {
		return false
	}
	if d.failingFor(d.flushFailedAt, flushID) <= flushMaxWait {
		return false
	}
	d.clearFailure(d.flushFailedAt, flushID)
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
