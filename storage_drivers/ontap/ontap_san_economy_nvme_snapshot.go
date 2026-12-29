// Copyright 2026 NetApp, Inc. All Rights Reserved.

package ontap

import (
	"context"

	"github.com/netapp/trident/storage"
	"github.com/netapp/trident/utils/errors"
)

// CreateClone creates a volume clone
func (d *NVMeEconomyStorageDriver) CreateClone(
	_ context.Context, _, _ *storage.VolumeConfig, _ storage.Pool,
) error {
	return errors.New("not implemented")
}

// CanSnapshot determines whether a snapshot as specified in the provided snapshot config may be taken.
func (d *NVMeEconomyStorageDriver) CanSnapshot(
	_ context.Context, _ *storage.SnapshotConfig, _ *storage.VolumeConfig,
) error {
	return errors.New("not implemented")
}

// GetSnapshot gets a snapshot.
func (d *NVMeEconomyStorageDriver) GetSnapshot(
	_ context.Context, _ *storage.SnapshotConfig, _ *storage.VolumeConfig,
) (*storage.Snapshot, error) {
	return nil, errors.New("not implemented")
}

// GetSnapshots returns the list of snapshots associated with the specified volume
func (d *NVMeEconomyStorageDriver) GetSnapshots(
	_ context.Context, _ *storage.VolumeConfig,
) ([]*storage.Snapshot, error) {
	return nil, errors.New("not implemented")
}

// CreateSnapshot creates a snapshot for the given volume.
func (d *NVMeEconomyStorageDriver) CreateSnapshot(
	_ context.Context, _ *storage.SnapshotConfig, _ *storage.VolumeConfig,
) (*storage.Snapshot, error) {
	return nil, errors.New("not implemented")
}

// RestoreSnapshot restores a volume (in place) from a snapshot.
func (d *NVMeEconomyStorageDriver) RestoreSnapshot(
	_ context.Context, _ *storage.SnapshotConfig, _ *storage.VolumeConfig,
) error {
	return errors.New("not implemented")
}

// DeleteSnapshot deletes a snapshot of a volume.
func (d *NVMeEconomyStorageDriver) DeleteSnapshot(
	_ context.Context, _ *storage.SnapshotConfig, _ *storage.VolumeConfig,
) error {
	return errors.New("not implemented")
}

// deleteAllSnapshots deletes every snapshot of the volume. Callers must not hold the FlexVol lock.
func (d *NVMeEconomyStorageDriver) deleteAllSnapshots(_ context.Context, _ *storage.VolumeConfig) error {
	return errors.New("not implemented")
}
