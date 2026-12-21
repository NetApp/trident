// Copyright 2026 NetApp, Inc. All Rights Reserved.

package block

import (
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/netapp/trident/pkg/locks/distlock"
)

func TestLUKSPassphraseError(t *testing.T) {
	cause := errors.New("no working passphrase")

	err := NewLUKSPassphraseError(cause)

	assert.EqualError(t, err, "no working passphrase")
	assert.Same(t, cause, err.Unwrap())
	assert.ErrorIs(t, err, cause)
}

func TestIsLUKSPassphraseError(t *testing.T) {
	err := NewLUKSPassphraseError(errors.New("boom"))

	assert.True(t, IsLUKSPassphraseError(err))
	assert.True(t, IsLUKSPassphraseError(fmt.Errorf("attach: %w", err)))
	assert.False(t, IsLUKSPassphraseError(errors.New("boom")))
	assert.False(t, IsLUKSPassphraseError(nil))
}

func TestIsLeaseError(t *testing.T) {
	assert.True(t, IsLUKSLockError(distlock.ErrLockAcquireConflict))
	assert.True(t, IsLUKSLockError(distlock.ErrLockDeleteFailed))
	assert.True(t, IsLUKSLockError(fmt.Errorf("wrapped: %w", distlock.ErrLockAcquireConflict)))
	assert.True(t, IsLUKSLockError(fmt.Errorf("%w: held by node-b", distlock.ErrLockAcquireConflict)))
	critical := fmt.Errorf("%w: %w", distlock.ErrCriticalSectionFailed, errors.New("cryptsetup failed"))
	assert.False(t, IsLUKSLockError(critical), "a failure under the lease is not a lease error")
	assert.False(t, IsLUKSLockError(errors.New("boom")))
	assert.False(t, IsLUKSLockError(nil))
}
