// Copyright 2026 NetApp, Inc. All Rights Reserved.

package fcp

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/spf13/afero"

	. "github.com/netapp/trident/logging"
)

const (
	// sysfsRemotePortPath is the kernel FC transport class directory that holds one
	// entry per remote port per HBA port (scsi_transport_fc: fc_remote_ports).
	sysfsRemotePortPath = "/sys/class/fc_remote_ports"

	// sysfsHostPath is the FC transport class directory for local HBA ports.
	sysfsHostPath = "/sys/class/fc_host"

	sysfsNodeNameFile     = "node_name"
	sysfsPortStateFile    = "port_state"
	sysfsScsiTargetIDFile = "scsi_target_id"
	sysfsPortNameFile     = "port_name"
)

func (a *adapter) RemotePorts(ctx context.Context) ([]*RemotePort, error) {
	Logc(ctx).Trace(">>>> fcp_linux.RemotePorts")
	defer Logc(ctx).Trace("<<<< fcp_linux.RemotePorts")

	root := a.constructRemotePortClassPath()
	entries, err := afero.ReadDir(a.fs, root)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("%w: %w", ErrFCClassUnavailable, err)
		}
		return nil, fmt.Errorf("read FC remote port class %s: %w", root, err)
	}

	ports := make([]*RemotePort, 0, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		host, ok := parseRemotePortHost(name)
		if !ok {
			continue
		}
		port, err := a.remotePort(ctx, name, host)
		if err != nil {
			Logc(ctx).WithField("remotePort", name).WithError(err).Debug("Skipping remote port that could not be read.")
			continue
		}
		ports = append(ports, port)
	}
	Logc(ctx).WithField("remotePorts", len(ports)).Debug("Gathered all FC remote ports.")
	return ports, nil
}

func (a *adapter) RemotePortsByWWNN(ctx context.Context, wwnn string) ([]*RemotePort, error) {
	fields := LogFields{"wwnn": wwnn}
	Logc(ctx).WithFields(fields).Trace(">>>> fcp_linux.RemotePortsByWWNN")
	defer Logc(ctx).WithFields(fields).Trace("<<<< fcp_linux.RemotePortsByWWNN")

	want := normalizeWWN(wwnn)
	// Reject empty and all-zero WWNNs. The kernel reports 0x0 ("0" after
	// normalisation) when a port's node name is unknown; matching it would
	// return every port with an unresolved name, not the intended target.
	if want == "" || want == "0" {
		return nil, ErrEmptyWWNN
	}

	ports, err := a.RemotePorts(ctx)
	if err != nil {
		return nil, err
	}

	matched := make([]*RemotePort, 0, len(ports))
	for _, p := range ports {
		if normalizeWWN(p.wwnn) == want {
			matched = append(matched, p)
		}
	}
	return matched, nil
}

// InitiatorPortNames returns the WWPN for each FC HBA port on this host.
// It reads /sys/class/fc_host/host*/port_name and skips any host whose
// port_name cannot be read, logging the failure.
func (a *adapter) InitiatorPortNames(ctx context.Context) (map[string]string, error) {
	Logc(ctx).Trace(">>>> fcp_linux.InitiatorPortNames")
	defer Logc(ctx).Trace("<<<< fcp_linux.InitiatorPortNames")

	root := filepath.Join(a.chrt, sysfsHostPath)
	entries, err := afero.ReadDir(a.fs, root)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("%w: %w", ErrFCClassUnavailable, err)
		}
		return nil, fmt.Errorf("read FC host class %s: %w", root, err)
	}

	result := make(map[string]string, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, "host") {
			continue
		}
		portName, err := a.readAttr(filepath.Join(root, name, sysfsPortNameFile))
		if err != nil {
			Logc(ctx).WithField("host", name).WithError(err).Debug("Skipping FC host with unreadable port_name.")
			continue
		}
		result[name] = portName
	}
	Logc(ctx).WithField("initiatorPorts", len(result)).Debug("Gathered FC initiator port names.")
	return result, nil
}

// remotePort reads one remote port. The node name is required, because it is
// what a port is matched by; the port state and scsi_target_id are best effort
// and are reported as empty/unassigned (-1) when they cannot be read.
func (a *adapter) remotePort(ctx context.Context, name string, host int) (*RemotePort, error) {
	wwnn, err := a.readAttr(a.constructRemotePortPath(name, sysfsNodeNameFile))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", sysfsNodeNameFile, err)
	}

	var state PortState
	if s, err := a.readAttr(a.constructRemotePortPath(name, sysfsPortStateFile)); err != nil {
		Logc(ctx).WithField("remotePort", name).WithError(err).Debug("Could not read remote port state.")
	} else {
		state = PortState(s)
	}

	// Read the SCSI target ID assigned by the kernel to this remote port.
	// The kernel writes "-1" when no target has been assigned yet (port offline
	// or zoning not complete). Missing or unparsable values also default to -1.
	target := -1
	if raw, err := a.readAttr(a.constructRemotePortPath(name, sysfsScsiTargetIDFile)); err != nil {
		Logc(ctx).WithField("remotePort", name).WithError(err).Debug("Could not read remote port scsi_target_id.")
	} else if n, err := strconv.Atoi(raw); err == nil {
		target = n
	}

	return &RemotePort{name: name, host: host, target: target, wwnn: wwnn, state: state}, nil
}

// readAttr reads a single-line sysfs attribute and trims surrounding whitespace.
func (a *adapter) readAttr(path string) (string, error) {
	data, err := afero.ReadFile(a.fs, path)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(data)), nil
}

// constructRemotePortClassPath assembles the FC remote port subsystem root.
// Every remote port on every HBA port appears as a child of this directory.
//
// Example: <chroot>/sys/class/fc_remote_ports
func (a *adapter) constructRemotePortClassPath() string {
	return filepath.Join(a.chrt, sysfsRemotePortPath)
}

// constructRemotePortPath assembles the path of an attribute of a single remote port.
//
// Example: <chroot>/sys/class/fc_remote_ports/rport-11:0-1/node_name
func (a *adapter) constructRemotePortPath(name, attr string) string {
	return filepath.Join(a.constructRemotePortClassPath(), name, attr)
}
