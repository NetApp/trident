package scsi

import (
	"github.com/netapp/trident/pkg/host/adapter/block"
	"github.com/netapp/trident/pkg/host/adapter/scsi"
)

func NewDeviceForTest(name, wwid string, lun int) *Device {
	addr := scsi.NewAddressForTest(0, 0, 0, lun)
	return newDevice(block.NewDeviceForTest(name), scsi.NewDeviceForTest(name, wwid, "", addr, scsi.StateRunning))
}

// NewSizedDeviceForTest is like NewDeviceForTest but reports sizeBytes.
func NewSizedDeviceForTest(name, wwid string, lun int, sizeBytes uint64) *Device {
	addr := scsi.NewAddressForTest(0, 0, 0, lun)
	return newDevice(
		block.NewSizedDeviceForTest(name, sizeBytes),
		scsi.NewDeviceForTest(name, wwid, "", addr, scsi.StateRunning),
	)
}
