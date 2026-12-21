// Copyright 2026 NetApp, Inc. All Rights Reserved.

package nvme

import (
	"context"
	"fmt"

	"github.com/netapp/trident/pkg/convert"
	"github.com/netapp/trident/pkg/host/adapter/block"
	"github.com/netapp/trident/utils/errors"
	"github.com/netapp/trident/utils/models"

	. "github.com/netapp/trident/logging"
)

// Discover is a helper for upgrade paths and other situations
// where the entirety of the attach state must be rebuilt outside of Attach.
// It returns a nil state, and no error, when the namespace is not live on the host.
//
// The namespace UUID is the stable identity used to rebuild the stack.
func (d *Driver) Discover(
	ctx context.Context, publishInfo *models.VolumePublishInfo,
) (*models.VolumeAttachState, error) {
	if publishInfo == nil {
		return nil, fmt.Errorf("accessInfo is required")
	}

	nqn := publishInfo.NVMeSubsystemNQN
	nsUUID := publishInfo.NVMeNamespaceUUID
	fields := LogFields{
		"subsystem": nqn,
		"namespace": nsUUID,
	}
	Logc(ctx).WithFields(fields).Info("Discovering NVMe volume attachment info.")

	if nqn == "" {
		return nil, fmt.Errorf("empty nqn; cannot discover attachment state")
	}
	if nsUUID == "" {
		return nil, fmt.Errorf("empty namespace UUID; cannot discover attachment state")
	}

	// Start with what we know.
	attachState := &models.VolumeAttachState{}
	attachState.VolumeAccessInfo = publishInfo.VolumeAccessInfo

	// The namespace head persists in sysfs even when every path is down (ctrl-loss-tmo=-1).
	// Discover is a snapshot for upgrade/reconciliation; a path may come back after it runs,
	// so continue building the attach state rather than returning nil.
	if !d.nvme.HasLivePath(ctx, nqn) {
		Logc(ctx).WithFields(fields).Warn("NVMe subsystem has no live path; attach state may be incomplete.")
	}

	// Phase 1: Find the namespace by its stored identity.
	nvmeDev, err := d.nvme.DeviceByUUID(ctx, nqn, nsUUID)
	if err != nil {
		if errors.IsNotFoundError(err) {
			Logc(ctx).WithFields(fields).WithError(err).Warn("NVMe namespace not found; volume is not live.")
			return nil, nil
		}
		return nil, err
	}

	// Phase 2: Resolve the full device stack from the namespace upward.
	// ResolveDeviceStack walks holders from the bottom (nvme*n*) through any dm layers
	// and returns them ordered bottom-to-top.
	devices, err := d.block.ResolveDeviceStack(ctx, nvmeDev.Name())
	if err != nil {
		return nil, err
	}

	// An older Trident expects the namespace path as the device path, also under LUKS.
	attachState.DevicePath = nvmeDev.Path()

	deviceStack := make(models.BlockDeviceStack, 0, len(devices))
	for _, device := range devices {
		if device == nil {
			continue
		}

		dmInfo := device.DMInfo()
		if dmInfo == nil {
			// No dm info means this is the raw namespace. Use the namespace UUID.
			deviceStack = append(deviceStack, nvmeDev.Info())
			continue
		}

		switch dmInfo.Target() {
		case block.DMTargetCrypt:
			deviceStack = append(deviceStack, models.BlockDeviceInfo{
				ID:   dmInfo.UUID(),
				Name: dmInfo.Name(), // Device name should be the visible name.
				Type: models.BlockDeviceCrypt,
				Base: nvmeDev.ID(),
			})
		default:
			// dm-multipath over NVMe is unsupported, so an mpath layer is never expected here.
			Logc(ctx).WithField("dmUUID", dmInfo.UUID()).
				Debug("Skipping unrecognized dm target in device stack.")
		}
	}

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
	_, hasCrypt := state.BlockAttachInfo.Devices.Find(models.BlockDeviceCrypt)
	if hasCrypt || (len(state.BlockAttachInfo.Devices) > 0 && !state.Encryption.IsLUKS()) {
		return nil
	}

	if len(state.BlockAttachInfo.Devices) == 0 {
		discovered, err := d.Discover(ctx, &models.VolumePublishInfo{VolumeAccessInfo: state.VolumeAccessInfo})
		if err != nil {
			return fmt.Errorf("failed to reconcile device stack: %w", err)
		}
		if discovered != nil {
			state.BlockAttachInfo = discovered.BlockAttachInfo
		}
	} else if state.Encryption.IsLUKS() {
		discovered, err := d.Discover(ctx, &models.VolumePublishInfo{VolumeAccessInfo: state.VolumeAccessInfo})
		if err != nil {
			return fmt.Errorf("failed to reconcile device stack: %w", err)
		}
		if discovered != nil {
			if crypt, ok := discovered.Devices.Find(models.BlockDeviceCrypt); ok {
				crypt.Base = state.NVMeNamespaceUUID
				state.BlockAttachInfo.Devices = append(state.BlockAttachInfo.Devices, crypt)
			}
		}
	}

	if _, ok := state.BlockAttachInfo.Devices.Find(models.BlockDeviceCrypt); ok ||
		!state.Encryption.IsLUKS() || internalID == "" {
		return nil
	}
	crypt, err := d.mapperByInternalID(ctx, internalID)
	if err != nil {
		return fmt.Errorf("failed to reconcile device stack: %w", err)
	}
	if crypt != nil {
		crypt.Base = state.NVMeNamespaceUUID
		state.BlockAttachInfo.Devices = append(state.BlockAttachInfo.Devices, *crypt)
	}
	return nil
}
