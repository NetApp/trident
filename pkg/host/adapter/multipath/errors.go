// Copyright 2026 NetApp, Inc. All Rights Reserved.

package multipath

import (
	"errors"
	"strings"
)

const (
	outFlushDeviceInUse       = "in use"
	outFlushDeviceAlreadyGone = "is not a valid argument"
	outFlushInvalidMapName    = "invalid map name"
	outFlushUnknownMap        = "unknown map"
	outNoUsablePaths          = "no usable paths found"
)

type FlushDeviceInUseError struct {
	err error
}

func (e *FlushDeviceInUseError) Error() string {
	return "multipath device is in use"
}
func (e *FlushDeviceInUseError) Unwrap() error { return e.err }

func IsFlushDeviceInUseError(err error) bool {
	var target *FlushDeviceInUseError
	return errors.As(err, &target)
}

type FlushDeviceAlreadyGoneError struct {
	err error
}

func (e *FlushDeviceAlreadyGoneError) Error() string {
	return "multipath device is already gone"
}
func (e *FlushDeviceAlreadyGoneError) Unwrap() error { return e.err }

func IsFlushDeviceAlreadyGoneError(err error) bool {
	var target *FlushDeviceAlreadyGoneError
	return errors.As(err, &target)
}

type NoUsablePathsError struct {
	err error
}

func (e *NoUsablePathsError) Error() string { return "multipath device has no usable paths" }
func (e *NoUsablePathsError) Unwrap() error { return e.err }

func IsNoUsablePathsError(err error) bool {
	var target *NoUsablePathsError
	return errors.As(err, &target)
}

func classifyError(out []byte, err error) error {
	output := strings.ToLower(string(out))
	switch {
	case strings.Contains(output, outFlushDeviceAlreadyGone) ||
		strings.Contains(output, outFlushInvalidMapName) ||
		strings.Contains(output, outFlushUnknownMap):
		return &FlushDeviceAlreadyGoneError{err: err}
	case strings.Contains(output, outNoUsablePaths):
		return &NoUsablePathsError{err: err}
	case strings.Contains(output, outFlushDeviceInUse):
		return &FlushDeviceInUseError{err: err}
	}
	return err
}
