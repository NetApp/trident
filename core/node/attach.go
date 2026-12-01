// Copyright 2026 NetApp, Inc. All Rights Reserved.

package node

import (
	"context"
	"fmt"
	"time"

	"github.com/netapp/trident/internal/fiji"
	. "github.com/netapp/trident/logging"
	"github.com/netapp/trident/pkg/convert"
	"github.com/netapp/trident/pkg/locks"
	"github.com/netapp/trident/pkg/locks/distlock"
	"github.com/netapp/trident/utils/devices/luks"
	"github.com/netapp/trident/utils/errors"
	"github.com/netapp/trident/utils/iscsi"
	"github.com/netapp/trident/utils/models"
	"github.com/netapp/trident/utils/nvme"
)

const (
	AttachISCSIVolumeTimeoutShort = 20 * time.Second
	AttachFCPVolumeTimeoutShort   = 20 * time.Second
)

var (
	afterInitialTrackingInfoWrite  = fiji.Register("afterInitialTrackingInfoWrite", "node_core")
	betweenAttachAndLUKSPassphrase = fiji.Register("betweenAttachAndLUKSPassphrase", "node_core")
	beforeTrackingInfoWrite        = fiji.Register("beforeTrackingInfoWrite", "node_core")

	// afterLuksMapBeforeFormatAndMount fires after the LUKS format/map lease section completed and the Lease was
	// released, but before the filesystem step and the passphrase lease section. The dm mapping is open on
	// this host, the passphrase has not been verified/rotated, and other hosts may now take the Lease.
	afterLuksMapBeforeFormatAndMount = fiji.Register("afterLuksMapBeforeFormatAndMount", "node_core")
)

// AttachRequest holds inputs for staging a volume on the node (CSI NodeStageVolume).
// PublishInfo carries protocol-specific publish context; SharedTarget applies to block
// protocols and controls shared-target iSCSI logout behavior during detach.
// Secrets carries transient per-call credentials (e.g. LUKS passphrase) and are never persisted.
type AttachRequest struct {
	PublishInfo *models.VolumePublishInfo
	Secrets     map[string]string
}

func (c *Core) Attach(ctx context.Context, volumeID string, req AttachRequest) (err error) {
	if volumeID == "" {
		return errors.InvalidInputError("volumeID is empty")
	}
	publishInfo := req.PublishInfo
	if publishInfo == nil {
		return errors.InvalidInputError("nil publishInfo")
	}

	protocol := publishInfo.GetStorageProtocol()
	targetPath := publishInfo.GlobalMount
	fields := LogFields{
		"Method":     "Attach",
		"Type":       "Node_Core",
		"Volume":     volumeID,
		"TargetPath": targetPath,
	}
	Logc(ctx).WithFields(fields).Debug(">>>> Attach")
	defer Logc(ctx).WithFields(fields).Debug("<<<< Attach")

	if err = c.checkReady(); err != nil {
		return err
	}
	release, err := c.acquireVolumeLock(ctx, volumeID)
	if err != nil {
		return err
	}
	defer release()

	locker, err := c.nodeHelper.LockFor(ctx, volumeID, c.hostName, publishInfo)
	if err != nil {
		return fmt.Errorf("failed to create distributed lock for volume %s: %v", volumeID, err)
	}

	trackingInfo := &models.VolumeTrackingInfo{
		VolumePublishInfo: *publishInfo,
		PublishedPaths:    map[string]struct{}{},
	}
	if err = c.nodeHelper.WriteTrackingInfo(ctx, volumeID, trackingInfo); err != nil {
		Logc(ctx).WithFields(LogFields{
			"volumeID":          volumeID,
			"stagingTargetPath": targetPath,
		}).WithError(err).Error("Could not write tracking file.")
		return err
	}

	// afterInitialTrackingInfoWrite/beforeTrackingInfoWrite below are scoped to FCP/iSCSI/NVMe
	// (and NVMe-only, respectively) to match the fault points these protocols exercised prior to
	// the node core: NFS/SMB never had an equivalent initial tracking-file write to hook.
	switch protocol {
	case FCP, ISCSI, NVMe:
		if err := afterInitialTrackingInfoWrite.Inject(); err != nil {
			return err
		}
	}

	defer func() {
		if protocol == NVMe {
			if injectErr := beforeTrackingInfoWrite.Inject(); injectErr != nil {
				err = injectErr
			}
		}

		// Always write a volume tracking info for use in node publish & unstage calls.
		trackingInfo = &models.VolumeTrackingInfo{
			VolumePublishInfo: *publishInfo, // This may be healed during attach. Update it to the latest value.
			PublishedPaths:    map[string]struct{}{},
		}
		if fileErr := c.nodeHelper.WriteTrackingInfo(ctx, volumeID, trackingInfo); fileErr != nil {
			Logc(ctx).WithFields(LogFields{
				"volumeID":          volumeID,
				"stagingTargetPath": targetPath,
			}).WithError(fileErr).Error("Could not write tracking file.")

			// If an attachment error exists, then we should capture that failure along with a write file error.
			if err != nil {
				err = fmt.Errorf("attachment failed: %v; could not write tracking file: %v", err, fileErr)
			} else {
				err = fmt.Errorf("could not write tracking file: %v", fileErr)
			}
		}
	}()

	// Dispatch to the various protocols.
	switch protocol {
	case NFS:
		err = c.attachNFSVolume(ctx, publishInfo)
	case SMB:
		err = c.attachSMBVolume(ctx, volumeID, publishInfo)
	case NVMe:
		err = c.attachNVMeVolume(ctx, volumeID, publishInfo, req.Secrets)
	case ISCSI:
		err = c.attachISCSIVolume(ctx, volumeID, publishInfo, req.Secrets, locker)
	case FCP:
		err = c.attachFCPVolume(ctx, volumeID, publishInfo, req.Secrets)
	default:
		err = errors.UnsupportedError("unknown storage protocol")
	}
	return err
}

func (c *Core) attachNFSVolume(ctx context.Context, publishInfo *models.VolumePublishInfo) error {
	Logc(ctx).Debug(">>>> attachNFSVolume")
	defer Logc(ctx).Debug("<<<< attachNFSVolume")

	release, err := c.acquireLimiter(ctx, attachNFSVolumeKey)
	if err != nil {
		return err
	}
	defer release()

	return c.mount.IsCompatible(ctx, publishInfo.FilesystemType)
}

func (c *Core) attachSMBVolume(ctx context.Context, volume string, publishInfo *models.VolumePublishInfo) error {
	Logc(ctx).Debug(">>>> attachSMBVolume")
	defer Logc(ctx).Debug("<<<< attachSMBVolume")

	release, err := c.acquireLimiter(ctx, attachSMBVolumeKey)
	if err != nil {
		return err
	}
	defer release()

	if err := c.mount.IsCompatible(ctx, publishInfo.FilesystemType); err != nil {
		return err
	}

	// Remote-map the SMB share to the staging path.
	return c.mount.AttachSMBVolume(
		ctx, volume, publishInfo.GlobalMount, publishInfo.SMBADUser, publishInfo.SMBADPass, publishInfo,
	)
}

func (c *Core) attachISCSIVolume(
	ctx context.Context, volume string,
	publishInfo *models.VolumePublishInfo,
	secrets map[string]string,
	locker distlock.Locker,
) (err error) {
	Logc(ctx).Debug(">>>> attachISCSIVolume")
	defer Logc(ctx).Debug("<<<< attachISCSIVolume")

	release, err := c.acquireLimiter(ctx, attachISCSIVolumeKey)
	if err != nil {
		return err
	}
	defer release()

	iSCSINodeOperationWaitingCount.Add(1)
	iSCSISelfHealingLock.RLock()
	defer iSCSISelfHealingLock.RUnlock()
	iSCSINodeOperationWaitingCount.Add(-1)

	var mpathSize int64
	mpathSize, err = c.ensureAttachISCSIVolume(ctx, volume, publishInfo, AttachISCSIVolumeTimeoutShort)
	if err != nil {
		return err
	}

	var luksFormatted, safeToFsFormat bool
	if err = locker.WithLock(ctx, func(ctx context.Context) error {
		// The passphrase name is updated only for a new volume that has never had it set.
		if recordErr := c.recordInitialLUKSPassphraseName(ctx, volume, publishInfo, secrets); recordErr != nil {
			return recordErr
		}
		var luksErr error
		luksFormatted, safeToFsFormat, luksErr = luks.EnsureCryptsetupFormattedAndMappedOnHost(
			ctx, publishInfo.InternalID, publishInfo, secrets, c.cmd, c.dev,
		)
		return luksErr
	}); err != nil {
		return fmt.Errorf("could not map LUKS volume on host; %w", orchestratorErrorForLockError(err))
	}

	if convert.ToBool(publishInfo.LUKSEncryption) {
		if err = afterLuksMapBeforeFormatAndMount.Inject(); err != nil {
			return err
		}
	}

	if err = c.iscsi.EnsureVolumeFormattedAndMounted(
		ctx, publishInfo.InternalID, "", publishInfo, luksFormatted, safeToFsFormat,
	); err != nil {
		return err
	}

	if convert.ToBool(publishInfo.LUKSEncryption) {
		if err = betweenAttachAndLUKSPassphrase.Inject(); err != nil {
			return err
		}

		if err = locker.WithLock(ctx, func(ctx context.Context) error {
			luksDevice := luks.NewDevice(publishInfo.DevicePath, publishInfo.InternalID, c.cmd, c.dev)
			return ensureLUKSVolumePassphrase(ctx, luksDevice, volume, secrets, c.controller)
		}); err != nil {
			return fmt.Errorf("could not set LUKS volume passphrase; %w", orchestratorErrorForLockError(err))
		}
	}

	if mpathSize > 0 {
		Logc(ctx).Warn("Multipath device size may not be correct, performing gratuitous resize.")
		if err = c.expandISCSIVolume(ctx, volume, publishInfo, mpathSize, "", secrets); err != nil {
			Logc(ctx).WithFields(LogFields{
				"volumeID":        volume,
				"multipathSize":   mpathSize,
				"multipathDevice": publishInfo.DevicePath,
			}).WithError(err).Warn("Attempt to perform gratuitous resize failed.")
		}
	}

	// Update in-mem map used for self-healing; do it after a volume has been staged.
	// Beyond here if there is a problem with the session or there are missing LUNs
	// then self-healing should be able to fix those issues.
	newCtx := context.WithValue(ctx, iscsi.SessionInfoSource, iscsi.SessionSourceNodeStage)

	// Acquiring the global self-healing session lock may impact parallelism,
	// but self-healing session operations are minimal and should complete quickly.
	// Therefore, a slight performance impact is acceptable to keep the code clean and maintainable.
	lockContext := "attachISCSIVolume.AddSession"
	if !attemptLock(ctx, lockContext, iSCSISelfHealingSessionLock, sharedLocksNodeLockTimeout) {
		locks.Unlock(ctx, lockContext, iSCSISelfHealingSessionLock)
		return errors.MaxWaitExceededError("request waited too long for the lock")
	}
	c.iscsi.AddSession(newCtx, publishedISCSISessions, publishInfo, volume, "", models.NotInvalid)
	locks.Unlock(ctx, lockContext, iSCSISelfHealingSessionLock)
	return nil
}

// ensureAttachISCSIVolume attempts to attach the volume to the local host with a retry logic
// based on the publish information passed in. It returns the multipath device size, if any,
// so callers can perform a gratuitous resize after formatting/mounting.
func (c *Core) ensureAttachISCSIVolume(
	ctx context.Context, volume string, publishInfo *models.VolumePublishInfo, attachTimeout time.Duration,
) (int64, error) {
	var err error
	var mpathSize int64

	Logc(ctx).Debug(">>>> ensureAttachISCSIVolume")
	defer Logc(ctx).Debug("<<<< ensureAttachISCSIVolume")

	// Perform the login/rescan/discovery/(optionally)format, mount & get the device back in the publish info
	if mpathSize, err = c.iscsi.AttachVolumeRetry(ctx, publishInfo, attachTimeout); err != nil {
		// Did we fail to log in?
		if !errors.IsAuthError(err) {
			return mpathSize, err
		}

		// Update CHAP info from the controller and try one more time.
		Logc(ctx).Warn("iSCSI login failed; will retrieve CHAP credentials from Trident controller and try again.")
		chapInfo, chapErr := c.controller.CHAPInfo(ctx, volume, c.hostName)
		if chapErr != nil {
			msg := "could not retrieve CHAP credentials from Trident controller"
			Logc(ctx).WithError(chapErr).Error(msg)
			return mpathSize, errors.New(msg)
		}
		publishInfo.IscsiChapInfo = *chapInfo

		if mpathSize, err = c.iscsi.AttachVolumeRetry(ctx, publishInfo, attachTimeout); err != nil {
			// Bail out no matter what as we've now tried with updated credentials
			return mpathSize, err
		}
	}

	return mpathSize, nil
}

func (c *Core) attachFCPVolume(
	ctx context.Context, volume string, publishInfo *models.VolumePublishInfo, secrets map[string]string,
) (err error) {
	Logc(ctx).Debug(">>>> attachFCPVolume")
	defer Logc(ctx).Debug("<<<< attachFCPVolume")

	release, err := c.acquireLimiter(ctx, attachFCPVolumeKey)
	if err != nil {
		return err
	}
	defer release()

	var mpathSize int64
	// Attach the volume to the node
	mpathSize, err = c.ensureAttachFCPVolume(ctx, publishInfo, AttachFCPVolumeTimeoutShort)
	if err != nil {
		return err
	}

	// The passphrase name is updated only for a new volume that has never had it set.
	if err = c.recordInitialLUKSPassphraseName(ctx, volume, publishInfo, secrets); err != nil {
		return err
	}

	// Cryptsetup format if necessary and map to host
	luksFormatted, safeToFsFormat, err := luks.EnsureCryptsetupFormattedAndMappedOnHost(
		ctx, publishInfo.InternalID, publishInfo, secrets, c.cmd, c.dev,
	)
	if err != nil {
		return err
	}

	// Format and mount if necessary
	if err = c.fcp.EnsureVolumeFormattedAndMounted(
		ctx, publishInfo.InternalID, "", publishInfo, luksFormatted, safeToFsFormat,
	); err != nil {
		return err
	}

	if convert.ToBool(publishInfo.LUKSEncryption) {
		if err = betweenAttachAndLUKSPassphrase.Inject(); err != nil {
			return err
		}
		luksDevice := luks.NewDevice(publishInfo.DevicePath, publishInfo.InternalID, c.cmd, c.dev)

		err = ensureLUKSVolumePassphrase(ctx, luksDevice, volume, secrets, c.controller)
		if err != nil {
			return fmt.Errorf("could not set LUKS volume passphrase; %w", err)
		}
	}

	if mpathSize > 0 {
		Logc(ctx).Warn("Multipath device size may not be correct, performing gratuitous resize.")
		err = c.expandFCPVolume(ctx, volume, publishInfo, mpathSize, "", secrets)
		if err != nil {
			Logc(ctx).WithFields(LogFields{
				"volumeID":        volume,
				"multipathSize":   mpathSize,
				"multipathDevice": publishInfo.DevicePath,
			}).WithError(err).Warn("Attempt to perform gratuitous resize failed.")
		}
	}

	return nil
}

// ensureAttachFCPVolume attempts to attach the volume to the local host
// with a retry logic based on the publish information passed in.
func (c *Core) ensureAttachFCPVolume(
	ctx context.Context, publishInfo *models.VolumePublishInfo, attachTimeout time.Duration,
) (int64, error) {
	var err error
	var mpathSize int64

	Logc(ctx).Debug(">>>> ensureAttachFCPVolume")
	defer Logc(ctx).Debug("<<<< ensureAttachFCPVolume")

	// Perform the login/rescan/discovery/(optionally)format, mount & get the device back in the publish info
	if mpathSize, err = c.fcp.AttachVolumeRetry(ctx, publishInfo, attachTimeout); err != nil {
		return mpathSize, err
	}

	return mpathSize, nil
}

func (c *Core) attachNVMeVolume(
	ctx context.Context, volume string, publishInfo *models.VolumePublishInfo, secrets map[string]string,
) (err error) {
	Logc(ctx).Debug(">>>> attachNVMeVolume")
	defer Logc(ctx).Debug("<<<< attachNVMeVolume")

	release, err := c.acquireLimiter(ctx, attachNVMeVolumeKey)
	if err != nil {
		return err
	}
	defer release()

	// Acquire self-healing read lock to allow parallel operations
	nvmeNodeOperationWaitingCount.Add(1)
	nvmeSelfHealingLock.RLock()
	defer nvmeSelfHealingLock.RUnlock()
	nvmeNodeOperationWaitingCount.Add(-1)

	// This also clears out host controllers that a prior unstage left behind for this subsystem.
	addedNamespace, err := c.prepareNVMeSubsystemForAttach(ctx, publishInfo)
	if err != nil {
		return err
	}
	// Once the volume is formatted and mounted, the namespace is in use on this node. A later failure
	// leaves it published, so self-healing keeps its paths up and NodeUnstageVolume (which reads the
	// tracking info Attach always writes) tears it down. Disconnecting the subsystem here would pull the
	// device out from under the mount.
	mounted := false
	defer func() {
		if addedNamespace && err != nil && !mounted {
			c.removePublishedNVMeSessionAfterAttachError(ctx, publishInfo)
		}
	}()

	if err = c.nvme.AttachNVMeVolumeRetry(ctx, publishInfo, nvme.NVMeAttachTimeout); err != nil {
		return err
	}

	// The passphrase name is updated only for a new volume that has never had it set.
	if err = c.recordInitialLUKSPassphraseName(ctx, volume, publishInfo, secrets); err != nil {
		return err
	}

	// Cryptsetup format if necessary and map to host
	luksFormatted, safeToFormat, err := c.nvme.EnsureCryptsetupFormattedAndMappedOnHost(
		ctx, publishInfo.InternalID, publishInfo, secrets,
	)
	if err != nil {
		return err
	}

	// Format and mount if necessary
	if err = c.nvme.EnsureVolumeFormattedAndMounted(
		ctx, publishInfo.InternalID, "", publishInfo, luksFormatted, safeToFormat,
	); err != nil {
		return err
	}
	mounted = true

	if convert.ToBool(publishInfo.LUKSEncryption) {
		if err = betweenAttachAndLUKSPassphrase.Inject(); err != nil {
			return err
		}
		luksDevice := luks.NewDevice(publishInfo.DevicePath, publishInfo.InternalID, c.cmd, c.dev)

		err = ensureLUKSVolumePassphrase(ctx, luksDevice, volume, secrets, c.controller)
		if err != nil {
			return fmt.Errorf("could not set LUKS volume passphrase; %w", err)
		}
	}

	return nil
}

// prepareNVMeSubsystemForAttach readies the host for the connect work of an attach. It does two things
// under the subsystem lock:
//
//   - It removes the host's controllers for the subsystem when this node has no published namespace for
//     it and none of them is live. Such controllers can be left behind, for example after the target
//     deleted the empty subsystem, and while they exist the connect is refused. They are removed before
//     the connect so that it can create fresh ones.
//   - It publishes the namespace, which makes attach ownership visible. It reports whether this call
//     published the namespace, so a failed attach removes only what it added; the published session
//     tracks which target IPs that namespace claimed.
func (c *Core) prepareNVMeSubsystemForAttach(
	ctx context.Context, publishInfo *models.VolumePublishInfo,
) (bool, error) {
	lockContext := "prepareNVMeSubsystemForAttach"
	subsystemLockID := nvmeSubsystemOperationLockID(publishInfo.NVMeSubsystemNQN)
	if !attemptLock(ctx, lockContext, subsystemLockID, sharedLocksNodeLockTimeout) {
		locks.Unlock(ctx, lockContext, subsystemLockID)
		return false, errors.MaxWaitExceededError("request waited too long for the lock")
	}
	defer locks.Unlock(ctx, lockContext, subsystemLockID)

	// The subsystem lock held above keeps a session from appearing while the session lock is released
	// around the reset below; see publishedNVMeSessions.
	hasSession, err := hasPublishedNVMeSession(ctx, publishInfo.NVMeSubsystemNQN)
	if err != nil {
		return false, err
	}

	if !hasSession {
		// The session lock is global, so it is not held while the reset runs its disconnect. A failed
		// reset can leave a stale controller present but not live, which the connect that follows would
		// silently skip instead of retrying; fail here so the real error surfaces instead of a
		// misleading namespace lookup failure.
		if err := c.nvme.DisconnectSubsystemIfNoLivePath(ctx, publishInfo.NVMeSubsystemNQN); err != nil {
			return false, err
		}
	}

	return c.addPublishedNVMeSession(ctx, publishInfo)
}

// hasPublishedNVMeSession reports whether the subsystem already has a published session on this node.
func hasPublishedNVMeSession(ctx context.Context, subsystemNQN string) (bool, error) {
	sessionLockContext := "hasPublishedNVMeSession"
	if !attemptLock(ctx, sessionLockContext, nvmeSelfHealingSessionLock, sharedLocksNodeLockTimeout) {
		locks.Unlock(ctx, sessionLockContext, nvmeSelfHealingSessionLock)
		return false, errors.MaxWaitExceededError("request waited too long for the lock")
	}
	defer locks.Unlock(ctx, sessionLockContext, nvmeSelfHealingSessionLock)

	return publishedNVMeSessions.Info[subsystemNQN] != nil, nil
}

// addPublishedNVMeSession records the namespace in the published sessions under the session lock.
// addedNamespace reports whether the namespace was not already published. The caller must hold the
// subsystem lock.
func (c *Core) addPublishedNVMeSession(
	ctx context.Context, publishInfo *models.VolumePublishInfo,
) (bool, error) {
	sessionLockContext := "addPublishedNVMeSession"
	if !attemptLock(ctx, sessionLockContext, nvmeSelfHealingSessionLock, sharedLocksNodeLockTimeout) {
		locks.Unlock(ctx, sessionLockContext, nvmeSelfHealingSessionLock)
		return false, errors.MaxWaitExceededError("request waited too long for the lock")
	}
	defer locks.Unlock(ctx, sessionLockContext, nvmeSelfHealingSessionLock)

	sessionData := publishedNVMeSessions.Info[publishInfo.NVMeSubsystemNQN]
	addedNamespace := sessionData == nil || !sessionData.Namespaces[publishInfo.NVMeNamespaceUUID]
	c.nvme.AddPublishedNVMeSession(&publishedNVMeSessions, publishInfo)
	return addedNamespace, nil
}

func (c *Core) removePublishedNVMeSessionAfterAttachError(
	ctx context.Context, publishInfo *models.VolumePublishInfo,
) {
	subsystemLockContext := "removePublishedNVMeSessionAfterAttachError"
	subsystemLockID := nvmeSubsystemOperationLockID(publishInfo.NVMeSubsystemNQN)
	if !attemptLock(ctx, subsystemLockContext, subsystemLockID, sharedLocksNodeLockTimeout) {
		Logc(ctx).Warn("NVMe session cleanup waited longer than expected for the subsystem lock.")
	}

	sessionLockContext := "removePublishedNVMeSessionAfterAttachError.RemoveSession"
	if !attemptLock(ctx, sessionLockContext, nvmeSelfHealingSessionLock, sharedLocksNodeLockTimeout) {
		Logc(ctx).Warn("NVMe session cleanup waited longer than expected for the session lock.")
	}

	requiresDisconnectCheck := c.nvme.RemovePublishedNVMeSession(
		&publishedNVMeSessions, publishInfo.NVMeSubsystemNQN, publishInfo.NVMeNamespaceUUID,
	)
	locks.Unlock(ctx, sessionLockContext, nvmeSelfHealingSessionLock)
	locks.Unlock(ctx, subsystemLockContext, subsystemLockID)

	if requiresDisconnectCheck {
		nvmeSubsys := c.nvme.NewNVMeSubsystem(ctx, publishInfo.NVMeSubsystemNQN)
		if err := c.disconnectNVMeSubsystemForAttachCleanup(ctx, nvmeSubsys, publishInfo); err != nil {
			Logc(ctx).WithError(err).Warn("Error during subsystem disconnect check after attach cleanup.")
		}
	}
}
