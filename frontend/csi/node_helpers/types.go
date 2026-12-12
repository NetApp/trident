// Copyright 2026 NetApp, Inc. All Rights Reserved.

package nodehelpers

import (
	"context"
	"os"

	"github.com/netapp/trident/frontend/csi/tridentcontroller"
	"github.com/netapp/trident/pkg/locks/distlock"
	"github.com/netapp/trident/utils/models"
)

//go:generate mockgen -destination=../../../mocks/mock_frontend/mock_csi/mock_node_helpers/mock_node_helpers.go github.com/netapp/trident/frontend/csi/node_helpers NodeHelper,VolumePublishManager,VolumeStatsManager,LockProvider

const (
	KubernetesHelper = "k8s_csi_node_helper"
	PlainCSIHelper   = "plain_csi_node_helper"
)

// LockProvider provides request-bound distlock.Locker instances.
type LockProvider interface {
	// LockFor returns a request-bound distlock.Locker instance for a given resource ID.
	// Depending on the environment, this may return a concrete or a NOOP locker.
	LockFor(ctx context.Context, resourceID string, publishInfo *models.VolumePublishInfo) (distlock.Locker, error)
	Locker(ctx context.Context, resourceID string) (distlock.Locker, error)
}

type NodeHelper interface {
	AddPublishedPath(ctx context.Context, volumeID, pathToAdd string) error
	RemovePublishedPath(ctx context.Context, volumeID, pathToRemove string) error
	UpdatePublishInfo(ctx context.Context, volumeID string, publishInfo *models.VolumePublishInfo) error
	VolumePublishManager
	VolumeStatsManager
	LockProvider
	// TODO(node-core): ClientFactory is bootstrap plumbing for transport selection (CRD vs REST).
	// Node core should construct tridentcontroller.Client once; NodeHelper should stay local-only.
	tridentcontroller.ClientFactory
}

// VolumePublishManager covers node-local volume tracking persistence via NodeHelper (see package doc).
// Helpers supply CO-specific details at certain points of CSI workflows.
type VolumePublishManager interface {
	WriteTrackingInfo(context.Context, string, *models.VolumeTrackingInfo) error
	ReadTrackingInfo(context.Context, string) (*models.VolumeTrackingInfo, error)
	DeleteTrackingInfo(context.Context, string) error
	ListVolumeTrackingInfo(context.Context) (map[string]*models.VolumeTrackingInfo, error)
	UpgradeVolumeTrackingFile(context.Context, string, map[string]struct{}, map[string]string) (bool, error)
	DeleteFailedUpgradeTrackingFile(context.Context, os.FileInfo)
	ValidateTrackingFile(context.Context, string) (bool, error)
	GetVolumeTrackingFiles() ([]os.FileInfo, error)
}

// VolumeStatsManager provides volume statistics retrieval capabilities.
type VolumeStatsManager interface {
	// GetVolumeStatsByID retrieves stats for a volume by ID (auto-detects type)
	GetVolumeStatsByID(ctx context.Context, volumeID string) (*VolumeStats, error)

	// GetBlockDeviceStatsByID retrieves stats for a raw block volume
	GetBlockDeviceStatsByID(ctx context.Context, volumeID string, trackingInfo *models.VolumeTrackingInfo) (*VolumeStats, error)

	// GetFilesystemStatsByID retrieves stats for a filesystem volume (includes inodes)
	GetFilesystemStatsByID(ctx context.Context, volumePath string) (*VolumeStats, error)

	// VerifyVolumePath checks if path exists
	VerifyVolumePath(ctx context.Context, volumePath string) error

	// IsRawBlockVolume checks if the volume is a raw block volume based on tracking info
	IsRawBlockVolume(trackingInfo *models.VolumeTrackingInfo) bool
}

// VolumeStats represents volume statistics for both block and filesystem volumes.
type VolumeStats struct {
	// Byte statistics (populated for both block and filesystem)
	Total          int64
	Used           int64
	Available      int64
	UsedPercentage float32

	// Inode statistics (populated only for filesystem volumes, 0 for block)
	Inodes     int64
	InodesUsed int64
	InodesFree int64
}
