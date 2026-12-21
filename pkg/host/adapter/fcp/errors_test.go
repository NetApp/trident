// Copyright 2026 NetApp, Inc. All Rights Reserved.

package fcp

import (
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestSentinelErrors(t *testing.T) {
	assert.EqualError(t, ErrEmptyWWNN, "wwnn is empty")
	assert.EqualError(t, ErrFCClassUnavailable, "FC remote port class unavailable")
	assert.NotErrorIs(t, ErrEmptyWWNN, ErrFCClassUnavailable)
	assert.NotErrorIs(t, ErrFCClassUnavailable, ErrEmptyWWNN)

	wrapped := fmt.Errorf("%w: %w", ErrFCClassUnavailable, errors.New("cause"))
	assert.ErrorIs(t, wrapped, ErrFCClassUnavailable)
	assert.NotErrorIs(t, wrapped, ErrEmptyWWNN)
}
