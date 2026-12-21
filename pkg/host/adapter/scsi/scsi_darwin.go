// Copyright 2026 NetApp, Inc. All Rights Reserved.

package scsi

import (
	"context"

	. "github.com/netapp/trident/logging"
	"github.com/netapp/trident/utils/errors"
)

const scanWildcard = -1

func (a *adapter) Hosts(ctx context.Context) ([]int, error) {
	Logc(ctx).Trace(">>>> scsi_darwin.Hosts")
	defer Logc(ctx).Trace("<<<< scsi_darwin.Hosts")
	return nil, errors.UnsupportedError("scsi is not supported on darwin")
}

func (a *adapter) AddressesForHost(ctx context.Context, _ int) ([]Address, error) {
	Logc(ctx).Trace(">>>> scsi_darwin.AddressesForHost")
	defer Logc(ctx).Trace("<<<< scsi_darwin.AddressesForHost")
	return nil, errors.UnsupportedError("scsi is not supported on darwin")
}

func (a *adapter) ScanByAddress(ctx context.Context, _, _, _, _ int) error {
	Logc(ctx).Trace(">>>> scsi_darwin.ScanByAddress")
	defer Logc(ctx).Trace("<<<< scsi_darwin.ScanByAddress")
	return errors.UnsupportedError("scsi is not supported on darwin")
}

func (a *adapter) ScanAll(ctx context.Context, _ int) error {
	Logc(ctx).Trace(">>>> scsi_darwin.ScanAll")
	defer Logc(ctx).Trace("<<<< scsi_darwin.ScanAll")
	return errors.UnsupportedError("scsi is not supported on darwin")
}

func (a *adapter) DevicesByWWID(ctx context.Context, _ string) ([]*Device, error) {
	Logc(ctx).Trace(">>>> scsi_darwin.DevicesByWWID")
	defer Logc(ctx).Trace("<<<< scsi_darwin.DevicesByWWID")
	return nil, errors.UnsupportedError("scsi is not supported on darwin")
}

func (a *adapter) DeviceByAddress(ctx context.Context, _, _, _, _ int) (*Device, error) {
	Logc(ctx).Trace(">>>> scsi_darwin.DeviceByAddress")
	defer Logc(ctx).Trace("<<<< scsi_darwin.DeviceByAddress")
	return nil, errors.UnsupportedError("scsi is not supported on darwin")
}
func (a *adapter) DeviceRescan(ctx context.Context, _, _, _, _ int) error {
	Logc(ctx).Trace(">>>> scsi_darwin.DeviceRescan")
	defer Logc(ctx).Trace("<<<< scsi_darwin.DeviceRescan")
	return errors.UnsupportedError("scsi is not supported on darwin")
}

func (a *adapter) DeviceRemove(ctx context.Context, _, _, _, _ int) error {
	Logc(ctx).Trace(">>>> scsi_darwin.DeviceRemove")
	defer Logc(ctx).Trace("<<<< scsi_darwin.DeviceRemove")
	return errors.UnsupportedError("scsi is not supported on darwin")
}

func (a *adapter) UnitSerialForAddress(ctx context.Context, _ int, _ int, _ int, _ int) (string, error) {
	Logc(ctx).Trace(">>>> scsi_darwin.UnitSerialForAddress")
	defer Logc(ctx).Trace("<<<< scsi_darwin.UnitSerialForAddress")
	return "", errors.UnsupportedError("scsi is not supported on darwin")
}
