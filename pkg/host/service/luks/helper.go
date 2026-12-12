// Copyright 2026 NetApp, Inc. All Rights Reserved.

package luks

import (
	"context"
	"fmt"

	"github.com/netapp/trident/pkg/locks/distlock"
	"github.com/netapp/trident/utils/models"
)

type recorder interface {
	UpdateVolume(ctx context.Context, volumeName string, update *models.NodeVolumeUpdate) error
}

type provider interface {
	Locker(ctx context.Context, volumeID string) (distlock.Locker, error)
}

// Helper is an adapter to promote collaboration between the LUKS service
// and 1-many helpers.
type Helper interface {
	record(ctx context.Context, volumeID string, names []string) error
	locker(ctx context.Context, volumeID string) (distlock.Locker, error)
}

type helper struct {
	r recorder
	p provider
}

// NewHelper accepts a recorder and a provider that
// help LUKS service collaborate with external systems.
// It panics if either dependency is nil.
func NewHelper(r recorder, p provider) Helper {
	if r == nil {
		panic(fmt.Sprintf("%s: nil recorder", msgFailedHelperConstructor))
	}
	if p == nil {
		panic(fmt.Sprintf("%s: nil provider", msgFailedHelperConstructor))
	}
	return &helper{r: r, p: p}
}

func (h *helper) record(ctx context.Context, volumeID string, names []string) error {
	return h.r.UpdateVolume(ctx, volumeID, &models.NodeVolumeUpdate{
		LUKSPassphraseNames: &names,
	})
}

func (h *helper) locker(ctx context.Context, volumeID string) (distlock.Locker, error) {
	return h.p.Locker(ctx, volumeID)
}

// NewNoopHelper returns a Helper for single-host use: no distributed lock and no passphrase name records.
func NewNoopHelper() Helper { return NewHelper(noopRecorder{}, noopProvider{}) }

type noopRecorder struct{}

func (noopRecorder) UpdateVolume(context.Context, string, *models.NodeVolumeUpdate) error {
	return nil
}

type noopProvider struct{}

func (noopProvider) Locker(context.Context, string) (distlock.Locker, error) {
	return distlock.NewNoopLock(), nil
}
