// Copyright 2026 NetApp, Inc. All Rights Reserved.

package nvme

import (
	"context"
	"fmt"
	"runtime/debug"
	"slices"
	"time"

	"github.com/netapp/trident/config"
	. "github.com/netapp/trident/logging"
	"github.com/netapp/trident/pkg/host/service/block"
	"github.com/netapp/trident/pkg/host/service/filesystem"
	"github.com/netapp/trident/pkg/host/service/nvme"
	"github.com/netapp/trident/pkg/host/storage"
	"github.com/netapp/trident/pkg/locks"
	"github.com/netapp/trident/utils/errors"
	"github.com/netapp/trident/utils/models"
)

const (
	// healPassMaxRuntime is how long a heal pass runs before it yields to waiting operations.
	healPassMaxRuntime = 60 * time.Second
	// subsystemLockTimeout fails an operation that queued this long for a subsystem lock, so that it
	// returns before the kubelet's own timeout.
	subsystemLockTimeout = 60 * time.Second
)

// Start starts the periodic self-healing loop. A non-positive cfg.Interval disables it. The first pass runs
// after cfg.Delay, so that the NVMe and iSCSI loops run apart; later passes run every cfg.Interval.
// The loop outlives ctx: it keeps ctx's values (log fields) but not its cancellation, and runs until Stop.
// Calling Start again replaces the running loop.
func (d *Driver) Start(parentCtx context.Context, cfg *storage.HealConfig) error {
	if cfg == nil {
		return errors.New("cannot start NVMe self-healing with no configuration")
	}
	if d.driverContext != config.ContextCSI {
		Logc(parentCtx).WithField("driverContext", d.driverContext).Info("NVMe self-healing is not compatible with this context.")
		return nil
	}
	if cfg.Interval <= 0 {
		Logc(parentCtx).Info("NVMe self-healing is disabled.")
		return nil
	}

	ctx := GenerateRequestContext(context.WithoutCancel(parentCtx), "", ContextSourcePeriodic, WorkflowNodeHealNVMe, LogLayerCore)
	Logc(ctx).WithFields(LogFields{
		"NVMeSelfHealingInterval": cfg.Interval,
		"delay":                   cfg.Delay,
	}).Info("NVMe self-healing is enabled.")

	delay := cfg.Delay
	if delay <= 0 {
		delay = cfg.Interval
	}

	d.healLock.Lock()
	defer d.healLock.Unlock()
	if d.stopHeal != nil {
		d.stopHeal()
	}
	healCtx, stopHeal := context.WithCancel(ctx)
	ticker := time.NewTicker(delay)
	d.stopHeal = stopHeal

	go func() {
		defer ticker.Stop()
		resetTicker := true
		for {
			select {
			case tick := <-ticker.C:
				Logc(healCtx).WithField("tick", tick).Debug("NVMe self-healing is running.")
				d.performSelfHealing(healCtx)
				if resetTicker {
					ticker.Reset(cfg.Interval)
					resetTicker = false
				}
			case <-healCtx.Done():
				Logc(healCtx).Info("NVMe self-healing stopped.")
				return
			}
		}
	}()

	return nil
}

// Stop stops the self-healing loop. It is safe to call more than once, before Start, and between Starts. A heal
// pass already running finishes before the loop exits.
func (d *Driver) Stop() {
	d.healLock.Lock()
	defer d.healLock.Unlock()
	if d.stopHeal != nil {
		d.stopHeal()
		d.stopHeal = nil
	}
}

// Store records a volume that is already attached as published, so that self-healing keeps its paths up.
// The caller registers each volume from its tracking file once, before Start.
func (d *Driver) Store(ctx context.Context, volumeID string, info *models.VolumeTrackingInfo) {
	if volumeID == "" || info == nil {
		Logc(ctx).WithField("volumeID", volumeID).Warn("Cannot record NVMe session with no volume ID or tracking info.")
		return
	}
	Logc(ctx).WithFields(LogFields{
		"volumeID":  volumeID,
		"subsystem": info.NVMeSubsystemNQN,
		"namespace": info.NVMeNamespaceUUID,
		"targetIPs": info.NVMeTargetIPs,
	}).Debug("Recording published NVMe session.")

	d.sessionLock.Lock()
	defer d.sessionLock.Unlock()
	d.sessionStore.AddPublished(info.NVMeSubsystemNQN, info.NVMeNamespaceUUID, info.NVMeTargetIPs)
}

// lockSubsystem takes the lock that orders publish, unpublish and disconnect for one subsystem. The lock is
// held when it returns, also when ok is false because the wait exceeded subsystemLockTimeout.
func lockSubsystem(ctx context.Context, lockContext, nqn string) (unlock func(), ok bool) {
	lockID := "nvmeSubsystemOperation:" + nqn
	start := time.Now()
	locks.Lock(ctx, lockContext, lockID)
	ok = time.Since(start) <= subsystemLockTimeout
	if !ok {
		Logc(ctx).Debugf("Request spent more than %v waiting for the subsystem lock.", subsystemLockTimeout)
	}
	return func() { locks.Unlock(ctx, lockContext, lockID) }, ok
}

// publishForAttach records the namespace as published before attach connects, so that a concurrent detach
// of another namespace does not disconnect the subsystem. It reports whether this call added the namespace.
// When this node has no published namespace on the subsystem, it first resets the subsystem if no path is
// live, so that the connect that follows can create fresh paths.
func (d *Driver) publishForAttach(ctx context.Context, nqn, nsUUID string, targetIPs []string) (bool, error) {
	unlock, ok := lockSubsystem(ctx, "publishForAttach", nqn)
	defer unlock()
	if !ok {
		return false, errors.MaxWaitExceededError("request waited too long for the lock")
	}

	// Every writer of the published sessions holds the subsystem lock, so no session appears while the session
	// lock is released around the reset.
	d.sessionLock.RLock()
	published := d.sessionStore.Info[nqn] != nil
	d.sessionLock.RUnlock()
	if !published {
		// A failed reset can leave a path present but not live, which the connect would skip rather than
		// retry, so its error is returned instead of a later, misleading namespace lookup failure.
		if err := d.resetIfNoLivePath(ctx, nqn); err != nil {
			return false, err
		}
	}

	d.sessionLock.Lock()
	defer d.sessionLock.Unlock()
	session := d.sessionStore.Info[nqn]
	added := session == nil || !session.Namespaces[nsUUID]
	d.sessionStore.AddPublished(nqn, nsUUID, targetIPs)
	return added, nil
}

// resetIfNoLivePath disconnects the subsystem when the host has paths to it and none is live. With
// ctrl-loss-tmo -1 the kernel keeps such paths indefinitely, even after the target deleted the subsystem, and
// while they exist a new connect to the same address and NQN is refused. A subsystem whose namespace device
// may be in use is left connected: something may depend on it and be waiting for its paths to return.
// A subsystem that is not on the host has nothing to reset. The caller holds the subsystem lock.
func (d *Driver) resetIfNoLivePath(ctx context.Context, nqn string) error {
	sub, err := d.nvme.Subsystem(ctx, nqn)
	if err != nil {
		if errors.IsNotFoundError(err) {
			return nil
		}
		return err
	}
	if sub.HasLivePath() {
		return nil
	}
	return d.disconnectIfIdle(ctx, nqn, sub, "has no live path")
}

// disconnectIfIdle disconnects the subsystem unless a namespace device on it may be in use. Namespaces of other
// volumes that nothing uses do not matter: the caller has found nothing published on the subsystem. An
// unknown state counts as in use. The reason is logged. The caller holds the subsystem lock.
func (d *Driver) disconnectIfIdle(ctx context.Context, nqn string, sub *nvme.Subsystem, reason string) error {
	fields := LogFields{"subsystem": nqn}
	if inUse, err := d.namespaceDeviceInUse(ctx, sub); err != nil || inUse {
		logEntry := Logc(ctx).WithFields(fields)
		if err != nil {
			logEntry = logEntry.WithError(err)
		}
		logEntry.Warn("NVMe namespace device may be in use; leaving subsystem connected.")
		return nil
	}

	Logc(ctx).WithFields(fields).WithField("paths", len(sub.Paths())).
		Infof("NVMe subsystem %s; disconnecting it from the host.", reason)
	return d.nvme.Disconnect(ctx, nqn)
}

// namespaceDeviceInUse reports whether a namespace device of the subsystem, or one of its partitions, is held
// by another device such as a dm or LUKS mapping, or is mounted. A namespace device that is gone is not in use.
// An error means use could not be determined.
func (d *Driver) namespaceDeviceInUse(ctx context.Context, sub *nvme.Subsystem) (bool, error) {
	for _, ns := range sub.Namespaces() {
		dev, err := d.block.Device(ctx, ns.Name())
		if err != nil {
			if errors.IsNotFoundError(err) {
				continue
			}
			return false, err
		}
		if inUse, err := d.deviceInUse(ctx, dev); err != nil || inUse {
			return inUse, err
		}

		for _, name := range dev.Partitions() {
			partition, err := d.block.Device(ctx, name)
			if err != nil {
				if errors.IsNotFoundError(err) {
					continue
				}
				return false, err
			}
			if inUse, err := d.deviceInUse(ctx, partition); err != nil || inUse {
				return inUse, err
			}
		}
	}
	return false, nil
}

// deviceInUse reports whether the block device is held by another device or is mounted.
func (d *Driver) deviceInUse(ctx context.Context, dev *block.Device) (bool, error) {
	if len(dev.Holders()) > 0 {
		return true, nil
	}
	if dev.RuntimeID() == "" {
		return false, fmt.Errorf("could not read the device number of %s", dev.Name())
	}
	// mountinfo records a filesystem mount under the device number, whatever path was mounted, and a raw block
	// bind mount under the device node's name.
	for _, source := range []filesystem.Source{{ID: dev.RuntimeID()}, {Path: dev.Path()}} {
		mounted, err := d.filesystem.IsMounted(ctx, source, "")
		if err != nil {
			return false, err
		}
		if mounted {
			return true, nil
		}
	}
	return false, nil
}

// unpublishAfterAttachError removes the namespace that a failed attach published and disconnects the subsystem
// if no published namespace remains on it. Cleanup goes ahead even if the locks were slow.
func (d *Driver) unpublishAfterAttachError(ctx context.Context, state *models.VolumeAttachState) {
	unlock, ok := lockSubsystem(ctx, "unpublishAfterAttachError", state.NVMeSubsystemNQN)
	if !ok {
		Logc(ctx).Warn("NVMe session cleanup waited longer than expected for the subsystem lock.")
	}
	last := d.unpublish(state.NVMeSubsystemNQN, state.NVMeNamespaceUUID)
	unlock()

	if last {
		if err := d.disconnectIfUnpublished(ctx, state, false); err != nil {
			Logc(ctx).WithError(err).Warn("Error during subsystem disconnect check after attach cleanup.")
		}
	}
}

// unpublish removes the namespace from the published sessions and reports whether it was the subsystem's last.
func (d *Driver) unpublish(nqn, nsUUID string) bool {
	d.sessionLock.Lock()
	defer d.sessionLock.Unlock()
	return d.sessionStore.RemovePublished(nqn, nsUUID)
}

// republish replaces the subsystem's published target IPs with targetIPs, as graft and prune changed them.
func (d *Driver) republish(nqn, nsUUID string, targetIPs []string) {
	d.sessionLock.Lock()
	defer d.sessionLock.Unlock()
	// AddPublished merges target IPs, so the previous set is removed first.
	if session := d.sessionStore.Info[nqn]; session != nil {
		d.sessionStore.RemoveTargetIPsFromSession(nqn, slices.Clone(session.NVMeTargetIPs))
	}
	d.sessionStore.AddPublished(nqn, nsUUID, targetIPs)
}

// disconnectIfUnpublished disconnects the subsystem if no published namespace remains on it. With strict, a
// slow subsystem lock fails with MaxWaitExceeded instead of going ahead.
func (d *Driver) disconnectIfUnpublished(ctx context.Context, state *models.VolumeAttachState, strict bool) error {
	nqn := state.NVMeSubsystemNQN
	unlock, ok := lockSubsystem(ctx, "disconnectIfUnpublished", nqn)
	defer unlock()
	if !ok {
		Logc(ctx).Warn("NVMe disconnect check waited longer than expected for the subsystem lock.")
		if strict {
			return errors.MaxWaitExceededError("request waited too long for the lock")
		}
	}

	d.sessionLock.RLock()
	numNs := d.sessionStore.GetNamespaceCountForSession(nqn)
	d.sessionLock.RUnlock()
	Logc(ctx).WithFields(LogFields{
		"subsystem":      nqn,
		"namespaceCount": numNs,
	}).Info("Checking if subsystem should be disconnected.")

	// Another volume still has a published namespace on the subsystem.
	if numNs > 0 {
		return nil
	}
	return d.disconnect(ctx, state)
}

// performSelfHealing runs one self-healing pass: it reconnects the missing paths of published subsystems. Operations wait
// for the pass; once it has run healPassMaxRuntime, it stops early if any are waiting.
func (d *Driver) performSelfHealing(ctx context.Context) {
	// Lock the wait lock; concurrent writers can take a RLock() to tell us
	// they're waiting; self-healing can preempt itself if necessary.
	d.waitLock.Lock()
	defer d.waitLock.Unlock()

	// Lock the known session state.
	d.sessionLock.Lock()
	defer d.sessionLock.Unlock()

	defer func() {
		if r := recover(); r != nil {
			Logc(ctx).Errorf("Panic in NVMeSelfHealing. \nStack Trace: %v", string(debug.Stack()))
		}
	}()

	if d.sessionStore.IsEmpty() {
		Logc(ctx).Debug("No NVMe volumes are published. Self healing is not required.")
		return
	}

	stopAt := time.Now().Add(healPassMaxRuntime)
	d.sessionStore.ResetRemediationForAll()
	Logc(ctx).Debugf("Published NVMe sessions %v.", d.sessionStore)

	nqns := d.inspectSessions(ctx, &d.sessionStore)

	Logc(ctx).Debug("Start NVMe healing.")
	for index, nqn := range nqns {
		if !d.sessionStore.SessionExists(nqn) {
			continue
		}
		if index > 0 && d.waitLock.Waiting() > 0 && time.Now().After(stopAt) {
			Logc(ctx).Info("Self-healing has exceeded maximum runtime; preempting NVMe session self-healing.")
			break
		}
		d.rectifySession(ctx, nqn, &d.sessionStore)
	}
	Logc(ctx).Debug("NVMe healing finished.")
}

// inspectSessions compares the published sessions with what the host has. A published subsystem that has some
// of its published target IPs without a path, while it still has at least one path, needs a connect: its NQN is
// returned and its Remediation is set to ConnectOp. A subsystem with all published paths gets its LastAccessTime
// updated. The returned NQNs are sorted by LastAccessTime, oldest first.
//
// A subsystem that cannot be read from the host is logged and skipped; it does not stop the sweep.
func (d *Driver) inspectSessions(ctx context.Context, published *Sessions) []string {
	var nqnsToFix []string
	if published.IsEmpty() {
		return nqnsToFix
	}

	for nqn, data := range published.Info {
		if data == nil {
			continue
		}

		sub, err := d.nvme.Subsystem(ctx, nqn)
		if err != nil {
			if errors.IsNotFoundError(err) {
				// The service reports an absent subsystem and one with no paths the same way.
				Logc(ctx).Warnf("Published nqn %s not present in current sessions.", nqn)
			} else {
				Logc(ctx).WithField("Error", err).Errorf("Failed to get subsystem %s: %v", nqn, err)
			}
			continue
		}

		if len(missingTargetIPs(sub, data.NVMeTargetIPs)) == 0 {
			// All desired paths are present for the subsystem.
			data.LastAccessTime = time.Now()
			continue
		}

		if len(sub.Paths()) == 0 {
			// We can reconnect with all the subsystem paths in this case, but that leads to change in the NVMe device
			// names which are already mounted. So, we don't do self-healing in this case. It is better that the Admin
			// takes care of this issue and then restart the node.
			Logc(ctx).Warnf("All the paths to %s subsystem are down. Please check the network connectivity to"+
				" these IPs %v.", nqn, data.NVMeTargetIPs)
			continue
		}

		// At least one path of the subsystem is connected. We should try to connect with other remaining paths.
		data.SetRemediation(ConnectOp)
		nqnsToFix = append(nqnsToFix, nqn)
	}

	published.SortByLastAccess(nqnsToFix)
	return nqnsToFix
}

// rectifySession applies the remediation set by inspectSessions on the subsystem to make it working again.
// IPs whose only paths are terminal (dead or deleting) are reconnected; connecting paths are left to the kernel.
func (d *Driver) rectifySession(ctx context.Context, nqn string, published *Sessions) {
	if published.IsEmpty() {
		return
	}

	data := published.Info[nqn]
	if data == nil {
		return
	}

	// Updating the access time as we are trying to do some NVMeOperation on this subsystem.
	data.LastAccessTime = time.Now()

	if data.Remediation == ConnectOp {
		if err := d.nvme.ConnectPaths(ctx, nqn, data.NVMeTargetIPs); err != nil {
			Logc(ctx).Errorf("NVMe Self healing failed for subsystem %s; %v", nqn, err)
		} else {
			Logc(ctx).Infof("NVMe Self healing succeeded for %s", nqn)
		}
	}
}

// missingTargetIPs returns the target IPs that have no non-terminal path on the subsystem. Terminal paths
// (dead or deleting) are treated as absent because the kernel will not recover them and a new connect to the
// same address is not refused. Path addresses are bare IPs; the adapter has already parsed them out of sysfs.
func missingTargetIPs(sub *nvme.Subsystem, targetIPs []string) []string {
	var missing []string
	paths := sub.Paths()
	for _, ip := range targetIPs {
		present := false
		for _, p := range paths {
			if p.Address() == ip && !p.State().IsTerminal() {
				present = true
				break
			}
		}
		if !present {
			missing = append(missing, ip)
		}
	}
	return missing
}
