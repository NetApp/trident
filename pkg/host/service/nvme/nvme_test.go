// Copyright 2026 NetApp, Inc. All Rights Reserved.

package nvme

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/netapp/trident/pkg/host/adapter/block"
	"github.com/netapp/trident/pkg/host/adapter/nvme"
)

func TestNew_PanicsOnNilDependency(t *testing.T) {
	assert.PanicsWithValue(t, msgFailedConstructor+": nil NVMe adapter", func() { New(nil, block.NewDefault()) })
	assert.PanicsWithValue(t, msgFailedConstructor+": nil block adapter", func() { New(nvme.NewDefault(), nil) })
}

func TestNew_DefaultsIntervalsAndAppliesOptions(t *testing.T) {
	s := New(nvme.NewDefault(), block.NewDefault(), WithResizeInterval(1)).(*service)
	assert.Equal(t, ensureConnectionsInterval, s.connectInterval)
	assert.Equal(t, ensureDeviceInterval, s.deviceInterval)
	assert.EqualValues(t, 1, s.resizeInterval)
}
