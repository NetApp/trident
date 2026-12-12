// Copyright 2026 NetApp, Inc. All Rights Reserved.

package filesystem

import (
	"testing"

	"github.com/spf13/afero"
	"github.com/stretchr/testify/assert"

	tridentexec "github.com/netapp/trident/utils/exec"
)

func TestNew_PanicsOnNilDependency(t *testing.T) {
	assert.PanicsWithValue(t, msgFailedConstructor+": nil filesystem", func() { New(nil, tridentexec.NewCommand()) })
	assert.PanicsWithValue(t, msgFailedConstructor+": nil command", func() { New(afero.NewMemMapFs(), nil) })
}

func TestNewDefault(t *testing.T) {
	assert.NotNil(t, NewDefault())
}
