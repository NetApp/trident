// Copyright 2026 NetApp, Inc. All Rights Reserved.

package scsi

import (
	"context"

	. "github.com/netapp/trident/logging"
	"github.com/netapp/trident/utils/errors"
)

const scanWildcard = -1

func (a *adapter) Hosts(ctx context.Context) ([]int, error) {
	Logc(ctx).Trace(">>>> scsi_windows.Hosts")
	defer Logc(ctx).Trace("<<<< scsi_windows.Hosts")
	return nil, errors.UnsupportedError("scsi is not supported on windows")
}

func (a *adapter) AddressesForHost(ctx context.Context, _ int) ([]Address, error) {
	Logc(ctx).Trace(">>>> scsi_windows.AddressesForHost")
	defer Logc(ctx).Trace("<<<< scsi_windows.AddressesForHost")
	return nil, errors.UnsupportedError("scsi is not supported on windows")
}

func (a *adapter) ScanByAddress(ctx context.Context, _, _, _, _ int) error {
	Logc(ctx).Trace(">>>> scsi_darwin.ScanByAddress")
	defer Logc(ctx).Trace("<<<< scsi_darwin.ScanByAddress")
	return errors.UnsupportedError("scsi is not supported on windows")
}

func (a *adapter) ScanAll(ctx context.Context, _ int) error {
	Logc(ctx).Trace(">>>> scsi_windows.ScanAll")
	defer Logc(ctx).Trace("<<<< scsi_windows.ScanAll")
	return errors.UnsupportedError("scsi is not supported on windows")
}

func (a *adapter) DevicesByWWID(ctx context.Context, _ string) ([]*Device, error) {
	Logc(ctx).Trace(">>>> scsi_windows.DevicesByWWID")
	defer Logc(ctx).Trace("<<<< scsi_windows.DevicesByWWID")
	return nil, errors.UnsupportedError("scsi is not supported on windows")
}

func (a *adapter) DeviceByAddress(ctx context.Context, _, _, _, _ int) (*Device, error) {
	Logc(ctx).Trace(">>>> scsi_windows.DeviceByAddress")
	defer Logc(ctx).Trace("<<<< scsi_windows.DeviceByAddress")
	return nil, errors.UnsupportedError("scsi is not supported on windows")
}

func (a *adapter) DeviceRescan(ctx context.Context, _, _, _, _ int) error {
	Logc(ctx).Trace(">>>> scsi_windows.DeviceRescan")
	defer Logc(ctx).Trace("<<<< scsi_windows.DeviceRescan")
	return errors.UnsupportedError("scsi is not supported on windows")
}

func (a *adapter) DeviceRemove(ctx context.Context, _, _, _, _ int) error {
	Logc(ctx).Trace(">>>> scsi_windows.DeviceRemove")
	defer Logc(ctx).Trace("<<<< scsi_windows.DeviceRemove")
	return errors.UnsupportedError("scsi is not supported on windows")
}

func (a *adapter) UnitSerialForAddress(ctx context.Context, _ int, _ int, _ int, _ int) (string, error) {
	Logc(ctx).Trace(">>>> scsi_windows.UnitSerialForAddress")
	defer Logc(ctx).Trace("<<<< scsi_windows.UnitSerialForAddress")
	return "", errors.UnsupportedError("scsi is not supported on windows")
}
