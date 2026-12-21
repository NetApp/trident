package multipath

import "errors"

func NewFlushDeviceInUseErrorForTest() error {
	return &FlushDeviceInUseError{err: errors.New("in use")}
}

func NewFlushDeviceAlreadyGoneErrorForTest() error {
	return &FlushDeviceAlreadyGoneError{err: errors.New("not a valid argument")}
}

func NewNoUsablePathsErrorForTest() error {
	return &NoUsablePathsError{err: errors.New("no usable paths found")}
}
