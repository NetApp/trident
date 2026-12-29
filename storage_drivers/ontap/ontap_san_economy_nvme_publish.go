// Copyright 2026 NetApp, Inc. All Rights Reserved.

package ontap

import (
	"context"

	"github.com/netapp/trident/storage"
	"github.com/netapp/trident/utils/errors"
	"github.com/netapp/trident/utils/models"
)

// Publish prepares the volume to attach/mount it to the pod.
func (d *NVMeEconomyStorageDriver) Publish(
	_ context.Context, _ *storage.VolumeConfig, _ *models.VolumePublishInfo,
) error {
	return errors.New("not implemented")
}

// Unpublish removes the attach publication of the volume.
func (d *NVMeEconomyStorageDriver) Unpublish(
	_ context.Context, _ *storage.VolumeConfig, _ *models.VolumePublishInfo,
) error {
	return errors.New("not implemented")
}
