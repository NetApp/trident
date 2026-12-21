// Copyright 2026 NetApp, Inc. All Rights Reserved.

package multipath

import (
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestErrorTypes(t *testing.T) {
	cause := errors.New("cause")
	tests := []struct {
		name string
		err  error
		msg  string
	}{
		{"in use", &FlushDeviceInUseError{err: cause}, "multipath device is in use"},
		{"already gone", &FlushDeviceAlreadyGoneError{err: cause}, "multipath device is already gone"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.EqualError(t, tt.err, tt.msg)
			assert.ErrorIs(t, tt.err, cause)
			assert.Equal(t, cause, errors.Unwrap(tt.err))
		})
	}
}

func TestIsErrorHelpers(t *testing.T) {
	inUse := &FlushDeviceInUseError{err: errors.New("x")}
	gone := &FlushDeviceAlreadyGoneError{err: errors.New("x")}
	plain := errors.New("plain")

	tests := []struct {
		name              string
		err               error
		wantUse, wantGone bool
	}{
		{"in use", inUse, true, false},
		{"already gone", gone, false, true},
		{"wrapped in use", fmt.Errorf("w: %w", inUse), true, false},
		{"wrapped already gone", fmt.Errorf("w: %w", gone), false, true},
		{"plain", plain, false, false},
		{"nil", nil, false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.wantUse, IsFlushDeviceInUseError(tt.err))
			assert.Equal(t, tt.wantGone, IsFlushDeviceAlreadyGoneError(tt.err))
		})
	}
}

func TestClassifyError(t *testing.T) {
	base := errors.New("exit status 1")
	tests := []struct {
		name     string
		out      string
		wantType string
	}{
		{"no usable paths", "no usable paths found", "nousable"},
		{"no usable paths mixed case", "Error: No Usable Paths Found\n", "nousable"},
		{"already gone", "'/dev/dm-0' is not a valid argument", "gone"},
		{"already gone mixed case", "IS NOT A VALID ARGUMENT", "gone"},
		{"invalid map name", "flush1: invalid map name.", "gone"},
		{"unknown map", "flush1: unknown map.", "gone"},
		{"in use", "map in use", "inuse"},
		{"in use mixed case", "Device IN USE", "inuse"},
		{"gone wins over no usable paths", "no usable paths found; is not a valid argument", "gone"},
		{"gone wins over in use", "is not a valid argument but in use", "gone"},
		{"unmatched", "something else", "base"},
		{"empty", "", "base"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := classifyError([]byte(tt.out), base)
			assert.ErrorIs(t, err, base)
			assert.Equal(t, tt.wantType == "gone", IsFlushDeviceAlreadyGoneError(err))
			assert.Equal(t, tt.wantType == "inuse", IsFlushDeviceInUseError(err))
			assert.Equal(t, tt.wantType == "nousable", IsNoUsablePathsError(err))
			if tt.wantType == "base" {
				assert.Equal(t, base, err)
			}
		})
	}
}

func TestTestingConstructors(t *testing.T) {
	assert.True(t, IsFlushDeviceInUseError(NewFlushDeviceInUseErrorForTest()))
	assert.True(t, IsFlushDeviceAlreadyGoneError(NewFlushDeviceAlreadyGoneErrorForTest()))
	assert.True(t, IsNoUsablePathsError(NewNoUsablePathsErrorForTest()))
}
