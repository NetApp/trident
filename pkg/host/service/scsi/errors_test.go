// Copyright 2026 NetApp, Inc. All Rights Reserved.

package scsi

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"

	tridenterrors "github.com/netapp/trident/utils/errors"
)

func TestErrSerialMismatch_AsType(t *testing.T) {
	inner := &ErrSerialMismatch{Expected: "abc", Actual: "xyz"}
	wrapped := tridenterrors.New(inner.Error())

	// errors.As matches the concrete type directly.
	var target *ErrSerialMismatch
	assert.False(t, errors.As(wrapped, &target), "wrapped string error should not match concrete type")
	assert.True(t, errors.As(inner, &target))
	assert.Equal(t, "abc", target.Expected)
}

func TestErrUnhealthyPaths_Error(t *testing.T) {
	err := &ErrUnhealthyPaths{
		WWID:      "wwid-1",
		Devices:   []string{"sda", "sdb", "sdc"},
		Unhealthy: []string{"sdb"},
	}
	msg := err.Error()
	assert.Contains(t, msg, "wwid-1")
	assert.Contains(t, msg, "sdb")
}

func TestErrUnhealthyPaths_AllUnhealthy(t *testing.T) {
	t.Run("partial", func(t *testing.T) {
		err := &ErrUnhealthyPaths{
			Devices:   []string{"sda", "sdb"},
			Unhealthy: []string{"sdb"},
		}
		assert.False(t, err.AllUnhealthy())
	})

	t.Run("all", func(t *testing.T) {
		err := &ErrUnhealthyPaths{
			Devices:   []string{"sda", "sdb"},
			Unhealthy: []string{"sda", "sdb"},
		}
		assert.True(t, err.AllUnhealthy())
	})

	t.Run("empty", func(t *testing.T) {
		err := &ErrUnhealthyPaths{}
		assert.False(t, err.AllUnhealthy())
	})
}

func TestErrUnhealthyPaths_AsType(t *testing.T) {
	err := &ErrUnhealthyPaths{WWID: "wwid-1", Devices: []string{"sda"}, Unhealthy: []string{"sda"}}

	matched, ok := errors.AsType[*ErrUnhealthyPaths](err)
	assert.True(t, ok)
	assert.NotNil(t, matched)

	// Wrapped in a plain fmt.Errorf chain — AsType should still find it.
	wrapped := errors.New(err.Error())
	_, ok = errors.AsType[*ErrUnhealthyPaths](wrapped)
	assert.False(t, ok, "plain string wrapping should not match concrete type")
}
