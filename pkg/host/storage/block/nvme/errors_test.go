// Copyright 2026 NetApp, Inc. All Rights Reserved.

package nvme

import (
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/netapp/trident/pkg/locks/distlock"
)

var (
	errLeaseConflict     = fmt.Errorf("%w: held by node-b", distlock.ErrLockAcquireConflict)
	errLeaseDeleteFailed = fmt.Errorf("%w: lease vol-1", distlock.ErrLockDeleteFailed)
)

func TestIsLeaseError(t *testing.T) {
	assert.True(t, isLeaseError(errLeaseConflict))
	assert.True(t, isLeaseError(errLeaseDeleteFailed))
	critical := fmt.Errorf("%w: %w", distlock.ErrCriticalSectionFailed, errors.New("cryptsetup failed"))
	assert.False(t, isLeaseError(critical), "a failure under the lease is not a lease error")
}
