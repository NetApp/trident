// Copyright 2026 NetApp, Inc. All Rights Reserved.

package scsi

import (
	"errors"
	"fmt"
)

type ResourceNotFoundError struct {
	rsc string
	err error
}

func (e *ResourceNotFoundError) Error() string {
	return fmt.Sprintf("resource %s not found: %v", e.rsc, e.err)
}
func (e *ResourceNotFoundError) Unwrap() error { return e.err }

func IsResourceNotFoundError(err error) bool {
	var target *ResourceNotFoundError
	return errors.As(err, &target)
}

type DeviceDeleteError struct {
	addr string
	err  error
}

func (e *DeviceDeleteError) Error() string {
	return fmt.Sprintf("failed to issue device %s for deletion: %v", e.addr, e.err)
}
func (e *DeviceDeleteError) Unwrap() error { return e.err }

func IsDeviceDeleteError(err error) bool {
	var target *DeviceDeleteError
	return errors.As(err, &target)
}
