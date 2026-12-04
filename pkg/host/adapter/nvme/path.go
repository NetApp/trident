// Copyright 2026 NetApp, Inc. All Rights Reserved.

package nvme

import "strings"

// PathState is the state of an NVMe controller (path) as the kernel reports it in sysfs.
type PathState string

// Controller states the kernel reports in /sys/class/nvme-subsystem/<subsys>/<ctrl>/state.
// Only live can carry I/O.
const (
	PathStateLive PathState = "live"
	// PathStateConnecting is a controller establishing, or re-establishing, its connection. With
	// ctrl-loss-tmo -1 the kernel keeps retrying it for as long as the controller exists.
	PathStateConnecting PathState = "connecting"
	// PathStateDeleting is a controller that is being removed.
	PathStateDeleting PathState = "deleting"
	// PathStateDeletingNoIO is a controller that is being removed and has already stopped serving I/O.
	PathStateDeletingNoIO PathState = "deleting (no IO)"
	// PathStateDead is a controller that failed and that the kernel will not recover.
	PathStateDead    PathState = "dead"
	PathStateUnknown PathState = ""
)

// IsLive reports whether the controller can currently carry I/O.
func (s PathState) IsLive() bool { return s == PathStateLive }

// IsTerminal reports whether the controller is on its way out and will not come back: the kernel is removing
// it, or has given up on it. A new connect to the same address is not refused for such a controller.
// Any other state, including one this package does not recognize, is left to the kernel to recover.
func (s PathState) IsTerminal() bool {
	switch s {
	case PathStateDeleting, PathStateDeletingNoIO, PathStateDead:
		return true
	default:
		return false
	}
}

func (s PathState) String() string { return string(s) }

// Path is one NVMe controller of a subsystem: a single connection from this host to a target address.
type Path struct {
	name      string    // Controller name, the sysfs directory name. Example: "nvme0"
	address   string    // Target transport address (sysfs: traddr). Example: "10.193.108.74" or "nn-0x2000:pn-0x1000"
	port      string    // Target service id (sysfs: trsvcid). Example: "4420"
	transport Transport // Transport (sysfs: transport). Example: "tcp"
	state     PathState // Controller state (sysfs: state). Example: "live"
}

func (p *Path) Name() string         { return p.name }
func (p *Path) Address() string      { return p.address }
func (p *Path) Port() string         { return p.port }
func (p *Path) Transport() Transport { return p.transport }
func (p *Path) State() PathState     { return p.state }
func (p *Path) IsLive() bool         { return p.state.IsLive() }

// parseAddress extracts the transport address and service id from a controller's sysfs address.
//
// The kernel separates the fields with a comma on some hosts and a space on others:
//
//	RHEL:   "traddr=10.193.108.74,trsvcid=4420"
//	Ubuntu: "traddr=10.193.108.74 trsvcid=4420"
//
// A transport without a service id reports no trsvcid. Fields other than traddr and trsvcid
// (for example host_traddr and src_addr) are ignored. A missing field is returned as "".
func parseAddress(address string) (traddr, port string) {
	fields := strings.FieldsFunc(address, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' })
	for _, field := range fields {
		key, value, ok := strings.Cut(field, "=")
		if !ok {
			continue
		}
		switch key {
		case "traddr":
			traddr = value
		case "trsvcid":
			port = value
		}
	}
	return traddr, port
}
