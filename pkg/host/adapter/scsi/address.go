// Copyright 2026 NetApp, Inc. All Rights Reserved.

package scsi

import (
	"fmt"
	"strconv"
	"strings"
)

// Address is a read-only view of a SCSI HCTL as viewed by the SCSI subsystem.
// This can function as a non-persistent identifier of a LUN but can
// change between system reboots, so should not be persisted.
type Address struct {
	// host is an initiator side HBA. A single machine can have multiple HBAs.
	// Each gets a sequential kernel number (host0, host1, etc.).
	// In iSCSI, one host corresponds to one session transport endpoint.
	host int
	// channel is a bus within the HBA. HBAs may have one or more. Typically always zero.
	channel int
	// target is the target side of the initiator-target relationship.
	// A single storage array may present multiple targets (one per FC port, or one per ISCSI portal).
	// Each target gets a target number scoped to the host:channel pair.
	target int
	// lun is the logical unit number within the target. This corresponds to an single
	// block device (represented as a block device node in /sys/block, and as a disk).
	// A target may present multiple LUNs.
	lun int
}

func (a Address) Host() int    { return a.host }
func (a Address) Channel() int { return a.channel }
func (a Address) Target() int  { return a.target }
func (a Address) LUN() int     { return a.lun }

func (a Address) String() string {
	return fmt.Sprintf("%d:%d:%d:%d", a.host, a.channel, a.target, a.lun)
}

func (a Address) IsValid() bool {
	return a.host >= 0 && a.channel >= 0 && a.target >= 0 && a.lun >= 0
}

// parseAddress parses a "H:C:T:L" string into an Address.
func parseAddress(s string) (Address, error) {
	parts := strings.Split(s, ":")
	if len(parts) != 4 {
		return Address{}, fmt.Errorf("invalid SCSI address %s: expected H:C:T:L", s)
	}
	nums := [4]int{}
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil {
			return Address{}, fmt.Errorf("invalid SCSI address %s: %w", s, err)
		}
		nums[i] = n
	}
	return Address{host: nums[0], channel: nums[1], target: nums[2], lun: nums[3]}, nil
}
