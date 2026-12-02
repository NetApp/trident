// Copyright 2025 NetApp, Inc. All Rights Reserved.

package core

import (
	"context"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/RoaringBitmap/roaring/v2"
	"golang.org/x/time/rate"

	"github.com/netapp/trident/config"
	"github.com/netapp/trident/core/metrics"
	. "github.com/netapp/trident/logging"
	"github.com/netapp/trident/storage"
	"github.com/netapp/trident/utils/errors"
	"github.com/netapp/trident/utils/models"
)

// backgroundTasks tracks detached goroutines spawned by an orchestrator (such as
// the asynchronous volume-publication sync started during bootstrap). It lets the
// orchestrator cancel and wait for that work instead of letting it outlive the
// orchestrator, which keeps shutdown deterministic and unit tests free of leaked
// goroutines that can fail on a completed *testing.T. The zero value is ready to
// use and is shared by both the serial and concurrent cores.
type backgroundTasks struct {
	mu      sync.Mutex
	wg      sync.WaitGroup
	nextID  uint64
	cancels map[uint64]context.CancelFunc
	stopped bool
}

// launch runs fn in a tracked goroutine under a cancelable context derived from
// parent (preserving its logging values). The context is cancelled when fn
// returns or when stop is called, whichever happens first.
func (b *backgroundTasks) launch(parent context.Context, fn func(ctx context.Context)) {
	ctx, cancel := context.WithCancel(parent)

	b.mu.Lock()
	if b.stopped {
		b.mu.Unlock()
		cancel()
		return
	}
	if b.cancels == nil {
		b.cancels = make(map[uint64]context.CancelFunc)
	}
	id := b.nextID
	b.nextID++
	b.cancels[id] = cancel
	b.wg.Add(1)
	b.mu.Unlock()

	go func() {
		defer b.wg.Done()
		defer func() {
			cancel()
			b.mu.Lock()
			delete(b.cancels, id)
			b.mu.Unlock()
		}()
		fn(ctx)
	}()
}

// backgroundTaskStopTimeout bounds how long stop waits for tracked goroutines to
// finish before giving up. It is generous enough never to trip when tasks honor
// context cancellation; exceeding it indicates a task that ignores its context
// (a bug worth surfacing) rather than normal shutdown.
var backgroundTaskStopTimeout = 30 * time.Second

// stop cancels every in-flight task's context and waits (up to
// backgroundTaskStopTimeout) for all tracked goroutines to finish. It is safe to
// call when no task is running and may be called more than once. If the timeout
// elapses it logs a warning and returns rather than blocking forever, so a task
// that ignores cancellation cannot wedge shutdown.
func (b *backgroundTasks) stop() {
	b.mu.Lock()
	b.stopped = true
	cancels := make([]context.CancelFunc, 0, len(b.cancels))
	for _, cancel := range b.cancels {
		cancels = append(cancels, cancel)
	}
	b.mu.Unlock()

	for _, cancel := range cancels {
		cancel()
	}

	done := make(chan struct{})
	go func() {
		b.wg.Wait()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(backgroundTaskStopTimeout):
		Log().Warn("Timed out waiting for background tasks to stop; continuing without them.")
	}
}

const (
	NodeAccessReconcilePeriod      = time.Second * 30
	NodeRegistrationCooldownPeriod = time.Second * 30
	AttachISCSIVolumeTimeoutLong   = time.Second * 90
)

// isBackendBootstrapTimeout reports whether a backend init call failed because its bounded
// bootstrap context (config.BackendBootstrapTimeout) expired, as opposed to some other init
// error, so callers can log a distinguishing message. bCtx must be the context
// actually passed to the failed call, not the parent it was derived from.
func isBackendBootstrapTimeout(ctx context.Context, err error) bool {
	return err != nil && errors.Is(ctx.Err(), context.DeadlineExceeded)
}

// restorePersistedBackendName keeps a bootstrapped or updated backend under its existing name.
// Drivers without a configured backendName derive one from their first data LIF, so a LIF change
// would otherwise rename the backend on restart or on the next update. Only applied with data LIF
// refresh, and only for drivers that support it, since that is what persists the backend after
// such a change.
func restorePersistedBackendName(ctx context.Context, backend storage.Backend, persistedName string) {
	if !config.EnableDataLIFRefresh || persistedName == "" || backend.Name() == persistedName ||
		!backend.CanRefreshDataAccess() {
		return
	}

	Logc(ctx).WithFields(LogFields{
		"backendUUID":   backend.BackendUUID(),
		"generatedName": backend.Name(),
		"persistedName": persistedName,
	}).Info("Restoring persisted backend name.")
	backend.SetName(persistedName)
}

// carrySnapshotDeleteState hands the original driver's busy snapshot delete state to the driver
// replacing it, so a backend update does not restart clone split waits. The state is shared, not
// copied, because the original driver may still finish an in-flight delete. State is not carried
// when the update points the backend at a different SVM, or when it changes cloneSplitDelay, because
// the carried waits were armed with the old delay.
func carrySnapshotDeleteState(
	ctx context.Context, originalBackend, backend storage.Backend, updateTypes *roaring.Bitmap,
) {
	from, ok := originalBackend.Driver().(storage.SnapshotDeleteStateCarrier)
	if !ok {
		return
	}
	to, ok := backend.Driver().(storage.SnapshotDeleteStateCarrier)
	if !ok {
		return
	}

	fields := LogFields{"backend": backend.Name(), "backendUUID": backend.BackendUUID()}
	switch {
	case updateTypes.Contains(storage.SVMChange):
		Logc(ctx).WithFields(fields).Info("Backend SVM changed; not carrying snapshot delete state forward.")
		return
	case updateTypes.Contains(storage.CloneSplitDelayChange):
		Logc(ctx).WithFields(fields).Info(
			"Backend cloneSplitDelay changed; not carrying snapshot delete state forward.")
		return
	}

	state := from.SnapshotDeleteState()
	if state == nil {
		return
	}
	to.SetSnapshotDeleteState(state)
	Logc(ctx).WithFields(fields).Debug("Carried snapshot delete state forward to the updated backend.")
}

var (
	// VP sync rate limiter tuning (overridden in unit tests for speed).
	// Production limits VP field propagation to 1 QPS with burst of 2.
	vpUpdateRateLimit = rate.Limit(1)
	vpUpdateBurst     = 2

	vpSyncRateLimiter *rate.Limiter // Rate limiter for VP field updates

	// VP sync backoff tuning (overridden in unit tests for speed).
	vpSyncRateLimiterBackoffInitial = 500 * time.Millisecond
	vpStoreBackoffInitialInterval   = 1 * time.Second
	vpStoreBackoffMaxInterval       = 30 * time.Second

	FlagConcurrent = "concurrent"
)

// recordTiming is used to record in Prometheus the total time taken for an operation as follows:
//
//	defer recordTiming("backend_add")()
//
// see also: https://play.golang.org/p/6xRXlhFdqBd
func recordTiming(operation string, err *error) func() {
	startTime := time.Now()
	return func() {
		endTime := time.Since(startTime)
		endTimeMS := float64(endTime.Milliseconds())
		success := "true"
		if *err != nil {
			success = "false"
		}
		metrics.OperationDurationInMsSummary.WithLabelValues(operation, success).Observe(endTimeMS)
	}
}

func recordTransactionTiming(txn *storage.VolumeTransaction, err *error) {
	if txn == nil || txn.VolumeCreatingConfig == nil {
		// for unit tests, there will be no txn to record
		return
	}

	operation := "transaction_volume_finish"

	startTime := txn.VolumeCreatingConfig.StartTime
	endTime := time.Since(startTime)
	endTimeMS := float64(endTime.Milliseconds())
	success := "true"
	if *err != nil {
		success = "false"
	}
	metrics.OperationDurationInMsSummary.WithLabelValues(operation, success).Observe(endTimeMS)
}

// getProtocol returns the appropriate protocol based on a specified volume mode, access mode and protocol, or
// an error if the two settings are incompatible.
// NOTE: We do not support raw block volumes with NFS protocol.
func getProtocol(
	ctx context.Context, volumeMode config.VolumeMode, accessMode config.AccessMode, protocol config.Protocol,
) (config.Protocol, error) {
	Logc(ctx).WithFields(LogFields{
		"volumeMode": volumeMode,
		"accessMode": accessMode,
		"protocol":   protocol,
	}).Debug("Orchestrator#getProtocol")

	resultProtocol := protocol
	var err error = nil

	defer Logc(ctx).WithFields(LogFields{
		"resultProtocol": resultProtocol,
		"err":            err,
	}).Debug("Orchestrator#getProtocol")

	type accessVariables struct {
		volumeMode config.VolumeMode
		accessMode config.AccessMode
		protocol   config.Protocol
	}
	type protocolResult struct {
		protocol config.Protocol
		err      error
	}

	err = fmt.Errorf("incompatible volume mode (%s), access mode (%s) and protocol (%s)", volumeMode, accessMode,
		protocol)

	protocolTable := map[accessVariables]protocolResult{
		{config.Filesystem, config.ModeAny, config.ProtocolAny}: {config.ProtocolAny, nil},
		{config.Filesystem, config.ModeAny, config.File}:        {config.File, nil},
		{config.Filesystem, config.ModeAny, config.Block}:       {config.Block, nil},

		{config.Filesystem, config.ReadWriteOnce, config.ProtocolAny}: {config.ProtocolAny, nil},
		{config.Filesystem, config.ReadWriteOnce, config.File}:        {config.File, nil},
		{config.Filesystem, config.ReadWriteOnce, config.Block}:       {config.Block, nil},

		{config.Filesystem, config.ReadWriteOncePod, config.ProtocolAny}: {config.ProtocolAny, nil},
		{config.Filesystem, config.ReadWriteOncePod, config.File}:        {config.File, nil},
		{config.Filesystem, config.ReadWriteOncePod, config.Block}:       {config.Block, nil},

		{config.Filesystem, config.ReadOnlyMany, config.ProtocolAny}: {config.ProtocolAny, nil},
		{config.Filesystem, config.ReadOnlyMany, config.File}:        {config.File, nil},
		{config.Filesystem, config.ReadOnlyMany, config.Block}:       {config.Block, nil},

		{config.Filesystem, config.ReadWriteMany, config.ProtocolAny}: {config.File, nil},
		{config.Filesystem, config.ReadWriteMany, config.File}:        {config.File, nil},
		{config.Filesystem, config.ReadWriteMany, config.Block}:       {config.ProtocolAny, err},

		{config.RawBlock, config.ModeAny, config.ProtocolAny}: {config.Block, nil},
		{config.RawBlock, config.ModeAny, config.File}:        {config.ProtocolAny, err},
		{config.RawBlock, config.ModeAny, config.Block}:       {config.Block, nil},

		{config.RawBlock, config.ReadWriteOnce, config.ProtocolAny}: {config.Block, nil},
		{config.RawBlock, config.ReadWriteOnce, config.File}:        {config.ProtocolAny, err},
		{config.RawBlock, config.ReadWriteOnce, config.Block}:       {config.Block, nil},

		{config.RawBlock, config.ReadWriteOncePod, config.ProtocolAny}: {config.Block, nil},
		{config.RawBlock, config.ReadWriteOncePod, config.File}:        {config.ProtocolAny, err},
		{config.RawBlock, config.ReadWriteOncePod, config.Block}:       {config.Block, nil},

		{config.RawBlock, config.ReadOnlyMany, config.ProtocolAny}: {config.Block, nil},
		{config.RawBlock, config.ReadOnlyMany, config.File}:        {config.ProtocolAny, err},
		{config.RawBlock, config.ReadOnlyMany, config.Block}:       {config.Block, nil},

		{config.RawBlock, config.ReadWriteMany, config.ProtocolAny}: {config.Block, nil},
		{config.RawBlock, config.ReadWriteMany, config.File}:        {config.ProtocolAny, err},
		{config.RawBlock, config.ReadWriteMany, config.Block}:       {config.Block, nil},
	}

	res, isValid := protocolTable[accessVariables{volumeMode, accessMode, protocol}]

	if !isValid {
		return config.ProtocolAny, fmt.Errorf("invalid volume mode (%s), access mode (%s) or protocol (%s)", volumeMode,
			accessMode, protocol)
	}

	return res.protocol, res.err
}

// validateCloneProtocol rejects a clone whose requested volume mode and access mode are illegal for the
// protocol the clone will keep. A clone stays on the source backend, so that protocol is the source volume's
// protocol, or the backend protocol when the source does not record one. An empty requested access mode keeps
// the source access mode. When neither is set, the request is not changing access and is left alone.
func validateCloneProtocol(
	ctx context.Context, requested *storage.VolumeConfig, source *storage.Volume, backend storage.Backend,
) error {
	accessMode := requested.AccessMode
	if accessMode == "" {
		accessMode = source.Config.AccessMode
	}
	if accessMode == "" {
		return nil
	}

	sourceProtocol := source.Config.Protocol
	if sourceProtocol == config.ProtocolAny {
		sourceProtocol = backend.GetProtocol(ctx)
	}
	if sourceProtocol == config.ProtocolAny {
		return nil
	}

	if _, err := getProtocol(ctx, requested.VolumeMode, accessMode, sourceProtocol); err != nil {
		return fmt.Errorf(
			"requested volume mode (%s) and access mode (%s) are incompatible with source protocol %s on backend %s: %w",
			requested.VolumeMode, accessMode, sourceProtocol, backend.Name(), err)
	}
	return nil
}

// isVolumeAutogrowIneligible returns true if the volume should be excluded
// from autogrow monitoring based on its configuration.
//
// A volume is ineligible if:
// 1. Unmanaged Import - Trident doesn't manage it, can't resize
// 2. Thick Provisioning on SAN volumes - space-reserved volumes can't be autogrown (NAS/file can autogrow)
// 3. Read-Only Clone - Immutable, can't be resized
func isVolumeAutogrowIneligible(volConfig *storage.VolumeConfig) bool {
	// Unmanaged imports are ineligible
	if volConfig.ImportNotManaged {
		return true
	}

	// Read-only clones are ineligible
	if volConfig.ReadOnlyClone {
		return true
	}

	// Thick provisioning (SpaceReserve == "volume") is ineligible for SAN volumes
	// NAS volumes can be autogrown regardless of thick/thin provisioning
	if volConfig.SpaceReserve == "volume" {
		protocol, err := getProtocol(context.Background(), volConfig.VolumeMode, volConfig.AccessMode, volConfig.Protocol)
		// If protocol determination succeeds and it's NOT file (i.e., it's block/SAN), the volume is ineligible
		if err == nil && protocol != config.File {
			return true
		}
	}

	return false
}

func generateVolumePublication(volName string, publishInfo *models.VolumePublishInfo, volConfig *storage.VolumeConfig) *models.VolumePublication {
	vp := &models.VolumePublication{
		Name:               models.GenerateVolumePublishName(volName, publishInfo.HostName),
		VolumeName:         volName,
		NodeName:           publishInfo.HostName,
		ReadOnly:           publishInfo.ReadOnly,
		AccessMode:         publishInfo.AccessMode,
		StorageClass:       publishInfo.StorageClass,
		BackendUUID:        publishInfo.BackendUUID,
		Pool:               publishInfo.Pool,
		AutogrowPolicy:     volConfig.RequestedAutogrowPolicy,
		AutogrowIneligible: isVolumeAutogrowIneligible(volConfig),
	}

	// Initialize labels with node name label
	vp.Labels = map[string]string{
		config.TridentNodeNameLabel: publishInfo.HostName,
	}

	return vp
}

// isDockerPluginMode returns true if the ENV variable config.DockerPluginModeEnvVariable is set
func isDockerPluginMode() bool {
	return os.Getenv(config.DockerPluginModeEnvVariable) != ""
}

func isCRDContext(ctx context.Context) bool {
	ctxSource := ctx.Value(ContextKeyRequestSource)
	return ctxSource != nil && ctxSource == ContextSourceCRD
}

func isPeriodicContext(ctx context.Context) bool {
	ctxSource := ctx.Value(ContextKeyRequestSource)
	return ctxSource != nil && ctxSource == ContextSourcePeriodic
}

// syncVolumePublicationFields compares TVol and VP fields and returns which fields need syncing.
// Modifies the VP in place to match the source volume's current state.
func syncVolumePublicationFields(vol *storage.Volume, vp *models.VolumePublication) bool {
	syncNeeded := false

	// Sync legacy fields (remove this logic once 26.02 reaches its EOL)
	{
		if vp.StorageClass != vol.Config.StorageClass {
			vp.StorageClass = vol.Config.StorageClass
			syncNeeded = true
		}

		if vp.BackendUUID != vol.BackendUUID {
			vp.BackendUUID = vol.BackendUUID
			syncNeeded = true
		}

		if vp.Pool != vol.Pool {
			vp.Pool = vol.Pool
			syncNeeded = true
		}

		isIneligible := isVolumeAutogrowIneligible(vol.Config)
		if vp.AutogrowIneligible != isIneligible {
			vp.AutogrowIneligible = isIneligible
			syncNeeded = true
		}

		// Check if labels need sync
		expectedLabels := map[string]string{
			config.TridentNodeNameLabel: vp.NodeName,
		}

		if labelsNeedSync(vp.Labels, expectedLabels) {
			// Initialize labels if nil
			if vp.Labels == nil {
				vp.Labels = make(map[string]string)
			}

			// Update labels
			for k, v := range expectedLabels {
				vp.Labels[k] = v
			}

			syncNeeded = true
		}
	}

	if vp.AutogrowPolicy != vol.Config.RequestedAutogrowPolicy {
		vp.AutogrowPolicy = vol.Config.RequestedAutogrowPolicy
		syncNeeded = true
	}

	return syncNeeded
}

// labelsNeedSync returns true if any desired label is missing from current or has a different value
func labelsNeedSync(current, desired map[string]string) bool {
	if current == nil && desired == nil {
		return false
	}

	// Check if all desired labels are present and have correct values
	for k, desiredVal := range desired {
		if currentVal, exists := current[k]; !exists || currentVal != desiredVal {
			return true
		}
	}

	return false
}
