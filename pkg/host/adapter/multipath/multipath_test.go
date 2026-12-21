// Copyright 2026 NetApp, Inc. All Rights Reserved.

package multipath

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"go.uber.org/mock/gomock"

	mockexec "github.com/netapp/trident/mocks/mock_utils/mock_exec"
)

func TestNew_UsesCommand(t *testing.T) {
	ctrl := gomock.NewController(t)
	cmd := mockexec.NewMockCommand(ctrl)

	a := New(cmd).(*adapter)
	assert.Same(t, cmd, a.cmd)
}

func TestNewDefault(t *testing.T) {
	a := NewDefault().(*adapter)
	assert.NotNil(t, a.cmd)
}

func TestNew_PanicsOnNilDependency(t *testing.T) {
	assert.PanicsWithValue(t, msgFailedConstructor+": nil command", func() { New(nil) })
}
