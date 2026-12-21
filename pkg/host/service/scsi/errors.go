// Copyright 2026 NetApp, Inc. All Rights Reserved.

package scsi

import "fmt"

// ErrSerialMismatch is returned when a SCSI device's vpd_pg80 serial
// doesn't match the expected value. The driver uses this to decide
// whether to attempt LUN discovery (GCNV) or hard-fail.
type ErrSerialMismatch struct {
	Path     Path
	Expected string
	Actual   string
}

func (e *ErrSerialMismatch) Error() string {
	return fmt.Sprintf(
		"LUN serial mismatch at %s: expected %s, got %s",
		e.Path, e.Expected, e.Actual,
	)
}

// ErrUnhealthyPaths is returned by RescanDevices when some SCSI devices for a WWID are not running.
type ErrUnhealthyPaths struct {
	WWID string
	// Devices holds the block names of every device found for the WWID.
	Devices []string
	// Unhealthy holds the block names of the devices that are not running.
	Unhealthy []string
}

func (e *ErrUnhealthyPaths) Error() string {
	return fmt.Sprintf(
		"%v of %v devices for WWID %s are unhealthy",
		e.Unhealthy, e.Devices, e.WWID,
	)
}

// AllUnhealthy returns true if no device for the WWID is running.
func (e *ErrUnhealthyPaths) AllUnhealthy() bool {
	return len(e.Devices) != 0 && len(e.Unhealthy) >= len(e.Devices)
}
