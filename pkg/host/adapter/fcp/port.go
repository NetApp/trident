// Copyright 2026 NetApp, Inc. All Rights Reserved.

package fcp

import (
	"regexp"
	"strconv"
	"strings"
)

// PortState is the state the kernel FC transport class reports for a remote port
// (sysfs: port_state), for example "Online", "Offline", "Blocked" or "Linkdown".
// It is empty when the state could not be read.
type PortState string

// portStateOnline is the kernel's name for FC_PORTSTATE_ONLINE.
const portStateOnline PortState = "Online"

// IsOnline returns true when the remote port is reachable through the fabric.
// Only "Online" is accepted. "Marginal" (kernel: still passing I/O but with
// errors) is deliberately excluded; revisit if a CI case requires Marginal.
func (s PortState) IsOnline() bool { return s == portStateOnline }

// RemotePort is a read-only view of an FC remote (target) port as seen by one
// host HBA port. The same target port seen through two HBAs is two RemotePorts.
type RemotePort struct {
	name   string    // Class directory name, e.g. "rport-11:0-1"
	host   int       // SCSI host number of the HBA port that sees it (the 11 in rport-11:0-1)
	target int       // SCSI target ID of the storage array.
	wwnn   string    // Target WWNN as the kernel prints it, e.g. "0x500a09800000abcd" (sysfs: node_name)
	state  PortState // sysfs: port_state
}

func (p *RemotePort) Name() string     { return p.name }
func (p *RemotePort) WWNN() string     { return p.wwnn }
func (p *RemotePort) Host() int        { return p.host }
func (p *RemotePort) Target() int      { return p.target }
func (p *RemotePort) State() PortState { return p.state }

// NewRemotePort constructs a RemotePort for use in tests and fakes.
// Production code should not call this; remote ports are read from sysfs.
func NewRemotePort(name string, host, target int, wwnn string, state PortState) *RemotePort {
	return &RemotePort{name: name, host: host, target: target, wwnn: wwnn, state: state}
}

// remotePortNameRe matches the kernel's remote port name: rport-<host>:<channel>-<number>.
var remotePortNameRe = regexp.MustCompile(`^rport-(\d+):\d+-\d+$`)

// parseRemotePortHost returns the SCSI host number encoded in a remote port
// directory name, and false when the name is not a remote port name.
func parseRemotePortHost(name string) (int, bool) {
	m := remotePortNameRe.FindStringSubmatch(name)
	if m == nil {
		return 0, false
	}
	host, err := strconv.Atoi(m[1])
	if err != nil {
		return 0, false
	}
	return host, true
}

// normalizeWWN reduces a world-wide name to a canonical form for comparison.
// The kernel prints names as "0x%llx", which drops leading zeros, while ONTAP
// and users write colon-separated or zero-padded forms.
func normalizeWWN(wwn string) string {
	s := strings.TrimSpace(wwn)
	s = strings.TrimPrefix(strings.ToLower(s), "0x")
	s = strings.ReplaceAll(s, ":", "")
	if s == "" {
		return ""
	}
	// An all-zero name is a value, not an absent one: keep a single zero.
	if t := strings.TrimLeft(s, "0"); t != "" {
		return t
	}
	return "0"
}
