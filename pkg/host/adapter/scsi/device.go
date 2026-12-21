// Copyright 2026 NetApp, Inc. All Rights Reserved.

package scsi

import "fmt"

// State represents the runtime state of a SCSI device state.
type State string

const (
	StateRunning          State = "running"
	StateOffline          State = "offline"
	StateTransportOffline State = "transport-offline"
	StateBlocked          State = "blocked"
	StateDeleted          State = "deleted"
)

func (s State) String() string {
	return string(s)
}

// IsRunning returns true only if the device is actively running.
// All other states are considered unhealthy or transitional.
func (s State) IsRunning() bool {
	return s == StateRunning
}
func (s State) IsDeleted() bool          { return s == StateDeleted }
func (s State) IsBlocked() bool          { return s == StateBlocked }
func (s State) IsOffline() bool          { return s == StateOffline }
func (s State) IsTransportOffline() bool { return s == StateTransportOffline }

// Device is a read-only view of a SCSI device on a host.
// This struct deals with SCSI identity, not block device layer concepts.
type Device struct {
	// Runtime state — reflects state at time of snapshot; re-fetch for fresh reads
	state   State   // from device/state
	address Address // H:C:T:L — from the device symlink target basename

	// Identity — from SCSI VPD pages
	serial string // VPD pg80: unit serial number — used for iSCSI LUN validation
	wwid   string // VPD pg83: device identification — e.g. "naa.600a098..."

	// Block device — kernel-assigned name at: /sys/class/scsi_device/<H:C:T:L>/device/block/<sdX>.
	// The kernel creates exactly one block device per SCSI address.
	block string

	// Metadata — may be empty; useful for logging and diagnostics
	vendor string // from device/vendor, e.g. "NETAPP"
	model  string // from device/model,  e.g. "LUN C55"
}

func (d *Device) State() State     { return d.state }
func (d *Device) Address() Address { return d.address }
func (d *Device) Serial() string   { return d.serial }
func (d *Device) WWID() string     { return d.wwid }
func (d *Device) Block() string    { return d.block }
func (d *Device) Vendor() string   { return d.vendor }
func (d *Device) Model() string    { return d.model }
func (d *Device) Host() int        { return d.address.Host() }
func (d *Device) Channel() int     { return d.address.Channel() }
func (d *Device) Target() int      { return d.address.Target() }
func (d *Device) LUN() int         { return d.address.LUN() }

func (d *Device) String() string {
	return fmt.Sprintf(
		"{block: %s, address: %s, serial: %s, state: %s, wwid: %s, vendor: %s, model: %s}",
		d.block, d.address, d.serial, d.state, d.wwid, d.vendor, d.model,
	)
}

// HasValidIdentity ensures the SCSI device has a real identity.
// A SCSI device should have:
//  1. WWID
//  2. Address
func (d *Device) HasValidIdentity() bool {
	return d.address.IsValid() && d.wwid != ""
}
