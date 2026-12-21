package mpath

import "github.com/netapp/trident/pkg/host/adapter/block"

func NewDeviceForTest(name, mapperName, dmUUID string, sizeBytes uint64) *Device {
	dev := block.NewSizedDMDeviceForTest(name, mapperName, dmUUID, sizeBytes)
	return newDevice(dev, dev.DMInfo())
}
