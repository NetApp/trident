// Copyright 2026 NetApp, Inc. All Rights Reserved.

package fcp

import "errors"

var (
	// ErrEmptyWWNN is returned when a WWNN is empty, all-whitespace, reduces to
	// an empty string after normalisation (e.g. "0x", ":"), or normalises to the
	// all-zero sentinel "0" (i.e. "0x0" or "00:00:00:00:00:00:00:00"). The kernel
	// reports 0x0 for a port whose node name is unknown; a query against it would
	// match every such port. Callers can use errors.Is to distinguish it from
	// retryable errors.
	ErrEmptyWWNN = errors.New("wwnn is empty")

	// ErrFCClassUnavailable is returned when the fc_remote_ports sysfs class
	// directory cannot be read. This typically means no FC HBA driver is loaded
	// or the host does not have an FC HBA. Unlike a transient I/O error, this
	// condition is not retryable. Callers can use errors.Is to distinguish it.
	ErrFCClassUnavailable = errors.New("FC remote port class unavailable")
)
