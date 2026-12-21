// Copyright 2026 NetApp, Inc. All Rights Reserved.

package scsi

import (
	"fmt"

	"github.com/netapp/trident/pkg/host/adapter/block"
	"github.com/netapp/trident/pkg/host/adapter/scsi"
	"github.com/netapp/trident/utils/models"
)

type (
	address = scsi.Address
	state   = scsi.State
)

// deviceType is a Trident-domain device type for devices managed by the SCSI service.
// All scsi service Device models share this value.
// Do not change it.
const deviceType = models.BlockDeviceDisk

// Device is a service model of a block.Device.
// It has a scsi.Device representation on the host.
type Device struct {
	block *block.Device
	scsi  *scsi.Device
	kind  models.BlockDeviceType
}

// newDevice creates a service model of a SCSI block device.
// It stitches the adapters SCSI and block device models together with service-specific metadata.
func newDevice(bd *block.Device, sd *scsi.Device) *Device {
	return &Device{
		block: bd,
		scsi:  sd,
		kind:  deviceType,
	}
}

func (d *Device) ID() string                   { return d.scsi.WWID() }
func (d *Device) Type() models.BlockDeviceType { return d.kind }
func (d *Device) Name() string                 { return d.block.Name() }
func (d *Device) Path() string                 { return d.block.Path() }
func (d *Device) LUN() int                     { return d.scsi.LUN() }
func (d *Device) SourceID() string             { return d.block.RuntimeID() }
func (d *Device) Size() uint64                 { return d.block.Size() }
func (d *Device) wwid() string                 { return d.scsi.WWID() }
func (d *Device) address() address             { return d.scsi.Address() }
func (d *Device) state() state                 { return d.scsi.State() }
func (d *Device) size() uint64                 { return d.Size() }

// IsHealthy returns true when the device is in the SCSI "running" state.
// On Linux every SCSI path exposed to the OS is a block device; running is the one healthy state.
func (d *Device) IsHealthy() bool { return d.state().IsRunning() }

func (d *Device) String() string {
	return fmt.Sprintf("{device: %s, scsi: %s, type: %s}", d.block.String(), d.scsi.String(), d.kind)
}

func (d *Device) Info() models.BlockDeviceInfo {
	return models.BlockDeviceInfo{ID: d.scsi.WWID(), Name: d.block.Name(), Type: d.kind}
}
