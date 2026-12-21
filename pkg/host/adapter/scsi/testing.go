package scsi

import "errors"

func NewAddressForTest(host, channel, target, lun int) Address {
	return Address{host: host, channel: channel, target: target, lun: lun}
}

func NewDeviceForTest(blockName, wwid, serial string, addr Address, st State) *Device {
	return &Device{block: blockName, wwid: wwid, serial: serial, address: addr, state: st}
}

func NewResourceNotFoundErrorForTest(rsc string) error {
	return &ResourceNotFoundError{rsc: rsc, err: errors.New("no such resource")}
}
