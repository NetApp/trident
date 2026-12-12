// Copyright 2026 NetApp, Inc. All Rights Reserved.

package cryptsetup

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestNew_PanicsOnNilCommand(t *testing.T) {
	assert.PanicsWithValue(t, msgFailedConstructor+": nil command", func() { New(nil) })
}

func TestNewDefault(t *testing.T) {
	assert.NotNil(t, NewDefault())
}
