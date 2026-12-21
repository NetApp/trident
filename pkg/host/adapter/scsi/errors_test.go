// Copyright 2026 NetApp, Inc. All Rights Reserved.

package scsi

import (
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestResourceNotFoundError(t *testing.T) {
	cause := errors.New("boom")
	err := &ResourceNotFoundError{rsc: "/sys/foo", err: cause}

	assert.Equal(t, "resource /sys/foo not found: boom", err.Error())
	assert.Equal(t, cause, err.Unwrap())
	assert.ErrorIs(t, err, cause)
}

func TestIsResourceNotFoundError(t *testing.T) {
	notFound := &ResourceNotFoundError{rsc: "r", err: errors.New("x")}
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"direct", notFound, true},
		{"wrapped", fmt.Errorf("outer: %w", notFound), true},
		{"other type", &DeviceDeleteError{addr: "1:0:0:0", err: errors.New("x")}, false},
		{"plain error", errors.New("plain"), false},
		{"nil", nil, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, IsResourceNotFoundError(tt.err))
		})
	}
}

func TestDeviceDeleteError(t *testing.T) {
	cause := errors.New("denied")
	err := &DeviceDeleteError{addr: "2:0:1:3", err: cause}

	assert.Equal(t, "failed to issue device 2:0:1:3 for deletion: denied", err.Error())
	assert.Equal(t, cause, err.Unwrap())
	assert.ErrorIs(t, err, cause)
}

func TestIsDeviceDeleteError(t *testing.T) {
	del := &DeviceDeleteError{addr: "a", err: errors.New("x")}
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"direct", del, true},
		{"wrapped", fmt.Errorf("outer: %w", del), true},
		{"other type", &ResourceNotFoundError{rsc: "r", err: errors.New("x")}, false},
		{"plain error", errors.New("plain"), false},
		{"nil", nil, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, IsDeviceDeleteError(tt.err))
		})
	}
}

func TestNewResourceNotFoundErrorForTest(t *testing.T) {
	err := NewResourceNotFoundErrorForTest("/sys/x")
	assert.True(t, IsResourceNotFoundError(err))
	assert.Contains(t, err.Error(), "/sys/x")
}
