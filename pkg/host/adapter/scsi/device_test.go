// Copyright 2026 NetApp, Inc. All Rights Reserved.

package scsi

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestStateHelpers(t *testing.T) {
	tests := []struct {
		state            State
		running          bool
		deleted          bool
		blocked          bool
		offline          bool
		transportOffline bool
	}{
		{StateRunning, true, false, false, false, false},
		{StateDeleted, false, true, false, false, false},
		{StateBlocked, false, false, true, false, false},
		{StateOffline, false, false, false, true, false},
		{StateTransportOffline, false, false, false, false, true},
		{State(""), false, false, false, false, false},
		{State("other"), false, false, false, false, false},
	}
	for _, tt := range tests {
		t.Run(string(tt.state), func(t *testing.T) {
			assert.Equal(t, string(tt.state), tt.state.String())
			assert.Equal(t, tt.running, tt.state.IsRunning())
			assert.Equal(t, tt.deleted, tt.state.IsDeleted())
			assert.Equal(t, tt.blocked, tt.state.IsBlocked())
			assert.Equal(t, tt.offline, tt.state.IsOffline())
			assert.Equal(t, tt.transportOffline, tt.state.IsTransportOffline())
		})
	}
}

func TestDeviceAccessors(t *testing.T) {
	addr := NewAddressForTest(1, 2, 3, 4)
	d := &Device{
		state:   StateRunning,
		address: addr,
		serial:  "SER",
		wwid:    "naa.123",
		block:   "sdb",
		vendor:  "NETAPP",
		model:   "LUN C55",
	}

	assert.Equal(t, StateRunning, d.State())
	assert.Equal(t, addr, d.Address())
	assert.Equal(t, "SER", d.Serial())
	assert.Equal(t, "naa.123", d.WWID())
	assert.Equal(t, "sdb", d.Block())
	assert.Equal(t, "NETAPP", d.Vendor())
	assert.Equal(t, "LUN C55", d.Model())
	assert.Equal(t, 1, d.Host())
	assert.Equal(t, 2, d.Channel())
	assert.Equal(t, 3, d.Target())
	assert.Equal(t, 4, d.LUN())
	assert.Equal(t,
		"{block: sdb, address: 1:2:3:4, serial: SER, state: running, wwid: naa.123, vendor: NETAPP, model: LUN C55}",
		d.String())
}

func TestDeviceHasValidIdentity(t *testing.T) {
	tests := []struct {
		name string
		dev  *Device
		want bool
	}{
		{"valid", &Device{address: Address{}, wwid: "naa.1"}, true},
		{"missing wwid", &Device{address: Address{}}, false},
		{"invalid address", &Device{address: Address{host: -1}, wwid: "naa.1"}, false},
		{"both bad", &Device{address: Address{lun: -1}}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, tt.dev.HasValidIdentity())
		})
	}
}

func TestNewDeviceForTest(t *testing.T) {
	addr := NewAddressForTest(5, 0, 1, 2)
	d := NewDeviceForTest("sdc", "naa.9", "S9", addr, StateBlocked)
	assert.Equal(t, "sdc", d.Block())
	assert.Equal(t, "naa.9", d.WWID())
	assert.Equal(t, "S9", d.Serial())
	assert.Equal(t, addr, d.Address())
	assert.Equal(t, StateBlocked, d.State())
}
