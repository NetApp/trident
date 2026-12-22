// Copyright 2026 NetApp, Inc. All Rights Reserved.

package ontap

import (
	"context"
	"fmt"
	"math"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/RoaringBitmap/roaring/v2"
	"github.com/google/uuid"

	"github.com/netapp/trident/acp"
	tridentconfig "github.com/netapp/trident/config"
	"github.com/netapp/trident/internal/crypto"
	"github.com/netapp/trident/internal/fiji"
	. "github.com/netapp/trident/logging"
	"github.com/netapp/trident/pkg/capacity"
	"github.com/netapp/trident/pkg/collection"
	"github.com/netapp/trident/pkg/convert"
	"github.com/netapp/trident/pkg/locks"
	"github.com/netapp/trident/storage"
	sa "github.com/netapp/trident/storage_attribute"
	drivers "github.com/netapp/trident/storage_drivers"
	"github.com/netapp/trident/storage_drivers/ontap/api"
	"github.com/netapp/trident/storage_drivers/ontap/awsapi"
	"github.com/netapp/trident/utils/errors"
	"github.com/netapp/trident/utils/models"
)

var QtreeInternalIDRegex = regexp.MustCompile(`^/svm/(?P<svm>[^/]+)/flexvol/(?P<flexvol>[^/]+)/qtree/(?P<qtree>[^/]+)$`)

var (
	// FIJI injection point: triggers after export policy is destroyed during unpublish (qtree)
	duringUnpublishQtreeAfterExportPolicyDestroy = fiji.Register("duringUnpublishQtreeAfterExportPolicyDestroy", "ontap_nas_qtree")
	// FIJI injection point: simulates ONTAP omitting the parent FlexVol junction from a successful qtree follow-up read.
	afterQtreeParentVolumeReadMissingJunction fiji.Injector = fiji.Register(
		"afterQtreeParentVolumeReadMissingJunction", "ontap_nas_qtree",
	)
)

const (
	deletedQtreeNamePrefix                  = "deleted_"
	maxQtreeNameLength                      = 64
	minQtreesPerFlexvol                     = 50
	defaultQtreesPerFlexvol                 = 200
	maxQtreesPerFlexvol                     = 300
	defaultPruneFlexvolsPeriod              = 10 * time.Minute // default to 10 minutes
	defaultResizeQuotasPeriod               = 1 * time.Minute  // default to 1 minute
	defaultEmptyFlexvolDeferredDeletePeriod = 8 * time.Hour    // default to 8 hours
	pruneTask                               = "prune"
	resizeTask                              = "resize"
)

// NASQtreeStorageDriver is for NFS and SMB storage provisioning of qtrees
type NASQtreeStorageDriver struct {
	initialized                      bool
	Config                           drivers.OntapStorageDriverConfig
	API                              api.OntapAPI
	AWSAPI                           awsapi.AWSAPI
	telemetry                        *Telemetry
	quotaResizeMap                   *quotaResizeMap
	flexvolNamePrefix                string
	flexvolExportPolicy              string
	housekeepingTasks                map[string]*HousekeepingTask
	housekeepingWaitGroup            *sync.WaitGroup
	flexvolLocks                     *locks.GCNamedMutex
	flexvolCreationLock              sync.Mutex // Global lock for FlexVol find-or-create decisions
	emptyFlexvolMap                  map[string]time.Time
	emptyFlexvolDeferredDeletePeriod time.Duration
	qtreesPerFlexvol                 int
	denyNewFlexvols                  bool

	managedPool   storage.Pool
	physicalPools map[string]storage.Pool
	virtualPools  map[string]storage.Pool

	cloneSplitTimers *sync.Map
}

// lockedFlexVol represents a FlexVol with an acquired lock.
// The lock is released when Unlock() is called.
// Usage:
//
//	lockedFlexvol, err := d.ensureFlexvolForQtree(...)
//	if err != nil { return err }
//	defer lockedFlexvol.Unlock()
//	// ... use lockedFlexvol.Name() ...
//
// NOTE: lockedFlexVol structs should not be shared between goroutines.
// If one was, there'd be race in Unlock().

func (d *NASQtreeStorageDriver) GetConfig() drivers.DriverConfig {
	return &d.Config
}

func (d *NASQtreeStorageDriver) GetOntapConfig() *drivers.OntapStorageDriverConfig {
	return &d.Config
}

func (d *NASQtreeStorageDriver) GetAPI() api.OntapAPI {
	return d.API
}

func (d *NASQtreeStorageDriver) GetTelemetry() *Telemetry {
	return d.telemetry
}

// Name is for returning the name of this driver
func (d *NASQtreeStorageDriver) Name() string {
	return tridentconfig.OntapNASQtreeStorageDriverName
}

// BackendName returns the name of the backend managed by this driver instance
func (d *NASQtreeStorageDriver) BackendName() string {
	if d.Config.BackendName == "" {
		// Use the old naming scheme if no name is specified
		return CleanBackendName("ontapnaseco_" + d.Config.DataLIF)
	} else {
		return d.Config.BackendName
	}
}

func (d *NASQtreeStorageDriver) FlexvolNamePrefix() string {
	return d.flexvolNamePrefix
}

// Initialize from the provided config
func (d *NASQtreeStorageDriver) Initialize(
	ctx context.Context, driverContext tridentconfig.DriverContext, configJSON string,
	commonConfig *drivers.CommonStorageDriverConfig, backendSecret map[string]string, backendUUID string,
) error {
	fields := LogFields{"Method": "Initialize", "Type": "NASQtreeStorageDriver"}
	Logd(ctx, commonConfig.StorageDriverName,
		commonConfig.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> Initialize")
	defer Logd(ctx, commonConfig.StorageDriverName,
		commonConfig.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< Initialize")

	var err error

	if d.Config.CommonStorageDriverConfig == nil {

		// Initialize the driver's CommonStorageDriverConfig
		d.Config.CommonStorageDriverConfig = commonConfig

		// Parse the config
		config, err := InitializeOntapConfig(ctx, driverContext, configJSON, commonConfig, backendSecret)
		if err != nil {
			return fmt.Errorf("error initializing %s driver: %v", d.Name(), err)
		}

		d.Config = *config
	}

	// Initialize AWS API if applicable.
	// Unit tests mock the API layer, so we only use the real API interface if it doesn't already exist.
	if d.AWSAPI == nil {
		d.AWSAPI, err = initializeAWSDriver(ctx, &d.Config)
		if err != nil {
			return fmt.Errorf("error initializing %s AWS driver; %v", d.Name(), err)
		}
	}

	// Initialize the ONTAP API.
	// Initialize ONTAP driver. Unit test uses mock driver, so initialize only if driver not already set
	if d.API == nil {
		if d.API, err = InitializeOntapDriver(ctx, &d.Config); err != nil {
			return fmt.Errorf("error initializing %s driver: %v", d.Name(), err)
		}
	}

	// Load default config parameters
	if err = PopulateConfigurationDefaults(ctx, &d.Config, d.API); err != nil {
		return fmt.Errorf("could not populate configuration defaults: %v", err)
	}

	// Remap driverContext for artifact naming so the names remain stable over time
	var artifactPrefix string
	switch driverContext {
	case tridentconfig.ContextDocker:
		artifactPrefix = artifactPrefixDocker
	case tridentconfig.ContextCSI:
		artifactPrefix = artifactPrefixKubernetes
	default:
		return fmt.Errorf("unknown driver context: %s", driverContext)
	}

	// Set up internal driver state
	d.quotaResizeMap = newQuotaResizeMap()
	d.flexvolLocks = locks.NewGCNamedMutex()
	d.flexvolNamePrefix = fmt.Sprintf("%s_qtree_pool_%s_", artifactPrefix, *d.Config.StoragePrefix)
	d.flexvolNamePrefix = strings.Replace(d.flexvolNamePrefix, "-", "_", -1)  // ONTAP disallows hyphens
	d.flexvolNamePrefix = strings.Replace(d.flexvolNamePrefix, "__", "_", -1) // Remove any double underscores
	if d.Config.AutoExportPolicy {
		d.flexvolExportPolicy = "<automatic>"
	} else {
		d.flexvolExportPolicy = fmt.Sprintf("%s_qtree_pool_export_policy", artifactPrefix)
	}
	d.emptyFlexvolMap = make(map[string]time.Time)
	d.denyNewFlexvols, _ = strconv.ParseBool(d.Config.DenyNewVolumePools)

	// Ensure the qtree cap is valid
	if d.Config.QtreesPerFlexvol == "" {
		d.qtreesPerFlexvol = defaultQtreesPerFlexvol
	} else {
		if d.qtreesPerFlexvol, err = strconv.Atoi(d.Config.QtreesPerFlexvol); err != nil {
			return fmt.Errorf("invalid config value for qtreesPerFlexvol: %v", err)
		}
		if d.qtreesPerFlexvol < minQtreesPerFlexvol {
			return fmt.Errorf("invalid config value for qtreesPerFlexvol (minimum is %d)", minQtreesPerFlexvol)
		}
		if d.qtreesPerFlexvol > maxQtreesPerFlexvol {
			return fmt.Errorf("invalid config value for qtreesPerFlexvol (maximum is %d)", maxQtreesPerFlexvol)
		}
	}

	Logc(ctx).WithFields(LogFields{
		"FlexvolNamePrefix":   d.flexvolNamePrefix,
		"FlexvolExportPolicy": d.flexvolExportPolicy,
		"QtreesPerFlexvol":    d.qtreesPerFlexvol,
	}).Debugf("Qtree driver settings.")

	d.managedPool, d.physicalPools, d.virtualPools, err = InitializeStoragePoolsCommon(ctx, d,
		d.getStoragePoolAttributes(), d.BackendName())
	if err != nil {
		return fmt.Errorf("could not configure storage pools: %v", err)
	}

	err = d.validate(ctx)
	if err != nil {
		return fmt.Errorf("error validating %s driver: %v", d.Name(), err)
	}

	// Identify non-overlapping storage backend pools on the driver backend.
	pools, err := drivers.EncodeStorageBackendPools(ctx, commonConfig, d.getStorageBackendPools(ctx))
	if err != nil {
		return fmt.Errorf("failed to encode storage backend pools: %v", err)
	}
	d.Config.BackendPools = pools

	// Ensure all quotas are in force after a driver restart
	d.queueAllFlexvolsForQuotaResize(ctx)

	// Start periodic housekeeping tasks like cleaning up unused Flexvols
	d.housekeepingWaitGroup = &sync.WaitGroup{}
	d.housekeepingTasks = make(map[string]*HousekeepingTask, 2)
	// pruneTasks := []func(){d.pruneUnusedFlexvols, d.reapDeletedQtrees}
	// d.housekeepingTasks[pruneTask] = NewPruneTask(d, pruneTasks)
	resizeTasks := []func(context.Context){d.resizeQuotas}
	d.housekeepingTasks[resizeTask] = NewResizeTask(ctx, d, resizeTasks)
	for _, task := range d.housekeepingTasks {
		task.Start(ctx)
	}

	// Set up the autosupport heartbeat
	d.telemetry = NewOntapTelemetry(ctx, d)
	d.telemetry.Telemetry = tridentconfig.OrchestratorTelemetry
	d.telemetry.TridentBackendUUID = backendUUID
	d.telemetry.Start(ctx)

	// Set up the clone split timers.
	d.cloneSplitTimers = &sync.Map{}

	d.initialized = true
	return nil
}

func (d *NASQtreeStorageDriver) Initialized() bool {
	return d.initialized
}

func (d *NASQtreeStorageDriver) Terminate(ctx context.Context, backendUUID string) {
	fields := LogFields{"Method": "Terminate", "Type": "NASQtreeStorageDriver"}
	Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> Terminate")
	defer Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< Terminate")

	if d.housekeepingWaitGroup != nil {
		for _, task := range d.housekeepingTasks {
			task.Stop(ctx)
		}
	}

	if d.Config.AutoExportPolicy {
		policyName := getExportPolicyName(backendUUID)
		if err := deleteExportPolicy(ctx, policyName, d.API); err != nil {
			Logc(ctx).Warn(err)
		}
	}

	if d.telemetry != nil {
		d.telemetry.Stop()
	}

	if d.housekeepingWaitGroup != nil {
		Logc(ctx).Debug("Waiting for housekeeping tasks to exit.")
		d.housekeepingWaitGroup.Wait()
	}

	d.API.Terminate()
	d.initialized = false
}

// Validate the driver configuration and execution environment
func (d *NASQtreeStorageDriver) validate(ctx context.Context) error {
	fields := LogFields{"Method": "validate", "Type": "NASQtreeStorageDriver"}
	Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> validate")
	defer Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< validate")

	if err := ValidateNASDriver(ctx, d.API, &d.Config); err != nil {
		return fmt.Errorf("driver validation failed: %v", err)
	}

	if err := ValidateStoragePrefixEconomy(*d.Config.StoragePrefix); err != nil {
		return err
	}

	if err := ValidateStoragePools(ctx, d.managedPool, d.physicalPools, d.virtualPools, d, 0); err != nil {
		return fmt.Errorf("storage pool validation failed: %v", err)
	}

	if !d.Config.AutoExportPolicy {
		// Make sure we have an export policy for all the Flexvols we create
		if err := d.ensureDefaultExportPolicy(ctx); err != nil {
			return fmt.Errorf("error configuring export policy: %v", err)
		}
	}

	return nil
}

// Create a qtree-backed volume with the specified options
func (d *NASQtreeStorageDriver) Create(
	ctx context.Context, volConfig *storage.VolumeConfig, storagePool storage.Pool, volAttributes map[string]sa.Request,
) error {
	name := volConfig.InternalName

	fields := LogFields{
		"Method": "Create",
		"Type":   "NASQtreeStorageDriver",
		"name":   name,
		"attrs":  volAttributes,
	}
	Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> Create")
	defer Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< Create")

	// unixGroupID maps to ONTAP volume nas.gid / group-id, which qtrees do not support.
	// Fail create when the annotation is set so the request is not silently ignored.
	if volConfig.UnixGroupID != "" {
		return errors.InvalidInputError(fmt.Sprintf(
			"unixGroupID is not supported by backend type %s", d.Name()))
	}

	// Generic user-facing message
	createError := errors.New("volume creation failed")

	volumePattern, name, err := d.SetVolumePatternToFindQtree(ctx, volConfig.InternalID, volConfig.InternalName,
		d.FlexvolNamePrefix())
	if err != nil {
		return err
	}
	// Ensure volume doesn't already exist
	exists, existsInFlexvol, err := d.API.QtreeExists(ctx, name, volumePattern)
	if err != nil {
		Logc(ctx).Errorf("Error checking for existing volume: %v.", err)
		return createError
	}
	if exists {
		Logc(ctx).WithFields(LogFields{"qtree": name, "flexvol": existsInFlexvol}).Debug("Qtree already exists.")
		// If qtree exists, update the volConfig.InternalID in case it was not set
		// This is useful for "legacy" volumes which do not have InternalID set when they were created
		if volConfig.InternalID == "" {
			volConfig.InternalID = d.CreateQtreeInternalID(d.Config.SVM, existsInFlexvol, name)
			Logc(ctx).WithFields(LogFields{"InternalID": volConfig.InternalID}).Debug("setting InternalID")
		}
		return drivers.NewVolumeExistsError(name)
	}

	// Get candidate physical pools
	physicalPools, err := getPoolsForCreate(ctx, volConfig, storagePool, volAttributes,
		d.managedPool, d.physicalPools, d.virtualPools)
	if err != nil {
		return err
	}

	// Determine volume size in bytes
	requestedSize, err := capacity.ToBytes(volConfig.Size)
	if err != nil {
		return fmt.Errorf("could not convert volume size %s: %v", volConfig.Size, err)
	}
	sizeBytes, err := convert.ToUint64(requestedSize)
	if err != nil {
		return fmt.Errorf("%v is an invalid volume size: %v", volConfig.Size, err)
	}
	sizeBytes = GetVolumeSize(sizeBytes, storagePool.InternalAttributes()[Size])

	if _, _, checkVolumeSizeLimitsError := drivers.CheckVolumeSizeLimits(
		ctx, sizeBytes, d.Config.CommonStorageDriverConfig,
	); checkVolumeSizeLimitsError != nil {
		return checkVolumeSizeLimitsError
	}

	// Ensure qtree name isn't too long
	if len(name) > maxQtreeNameLength {
		return fmt.Errorf("volume %s name exceeds the limit of %d characters", name, maxQtreeNameLength)
	}

	// Get options
	opts := d.GetVolumeOpts(ctx, volConfig, volAttributes)

	// Get Flexvol options with default fallback values
	// see also: ontap_common.go#PopulateConfigurationDefaults
	var (
		spaceReserve    = collection.GetV(opts, "spaceReserve", storagePool.InternalAttributes()[SpaceReserve])
		snapshotPolicy  = collection.GetV(opts, "snapshotPolicy", storagePool.InternalAttributes()[SnapshotPolicy])
		snapshotReserve = storagePool.InternalAttributes()[SnapshotReserve]
		adAdminUser     = collection.GetV(opts, "adAdminUser", storagePool.InternalAttributes()[ADAdminUser])
		snapshotDir     = collection.GetV(opts, "snapshotDir", storagePool.InternalAttributes()[SnapshotDir])
		encryption      = collection.GetV(opts, "encryption", storagePool.InternalAttributes()[Encryption])

		// Get qtree options with default fallback values
		unixPermissions = collection.GetV(opts, "unixPermissions", storagePool.InternalAttributes()[UnixPermissions])
		exportPolicy    = collection.GetV(opts, "exportPolicy", storagePool.InternalAttributes()[ExportPolicy])
		securityStyle   = collection.GetV(opts, "securityStyle", storagePool.InternalAttributes()[SecurityStyle])
		tieringPolicy   = collection.GetV(opts, "tieringPolicy", storagePool.InternalAttributes()[TieringPolicy])
		qosPolicy       = storagePool.InternalAttributes()[QosPolicy]
	)

	enableSnapshotDir, err := strconv.ParseBool(snapshotDir)
	if err != nil {
		return fmt.Errorf("invalid boolean value for snapshotDir: %v", err)
	}

	enableEncryption, configEncryption, err := GetEncryptionValue(encryption)
	if err != nil {
		return fmt.Errorf("invalid boolean value for encryption: %v", err)
	}

	if tieringPolicy == "" {
		tieringPolicy = d.API.TieringPolicyValue(ctx)
	}

	if d.Config.AutoExportPolicy {
		// set empty export policy on qtree creation
		exportPolicy = getEmptyExportPolicyName(*d.Config.StoragePrefix)

		// only create the empty policy if autoExportPolicy = true
		err = ensureExportPolicyExists(ctx, exportPolicy, d.API)
		if err != nil {
			return fmt.Errorf("error ensuring export policy exists: %v", err)
		}

		volConfig.AccessInfo.PublishEnforcement = true
	}

	// Update config to reflect values used to create volume
	volConfig.Size = strconv.FormatUint(sizeBytes, 10)
	volConfig.SpaceReserve = spaceReserve
	volConfig.SnapshotPolicy = snapshotPolicy
	volConfig.SnapshotReserve = snapshotReserve
	volConfig.SnapshotDir = snapshotDir
	volConfig.Encryption = configEncryption
	volConfig.UnixPermissions = unixPermissions
	volConfig.ExportPolicy = exportPolicy
	volConfig.SecurityStyle = securityStyle
	volConfig.QosPolicy = qosPolicy

	createErrors := make([]error, 0)
	physicalPoolNames := make([]string, 0)

	for _, physicalPool := range physicalPools {
		aggregate := physicalPool.Name()
		physicalPoolNames = append(physicalPoolNames, aggregate)

		if aggrLimitsErr := checkAggregateLimits(
			ctx, aggregate, spaceReserve, sizeBytes, d.Config, d.GetAPI(),
		); aggrLimitsErr != nil {
			errMessage := fmt.Sprintf("ONTAP-NAS-QTREE pool %s/%s; error: %v", storagePool.Name(), aggregate,
				aggrLimitsErr)
			Logc(ctx).Error(errMessage)
			createErrors = append(createErrors, errors.New(errMessage))
			continue
		}

		// Make sure we have a Flexvol for the new qtree
		// NOTE: ensureFlexvolForQtree returns a lockedFlexVol with the lock held.
		lockedFlexvol, flexvolErr := d.ensureFlexvolForQtree(
			ctx, aggregate, spaceReserve, snapshotPolicy, tieringPolicy, enableSnapshotDir, enableEncryption, sizeBytes,
			&d.Config, snapshotReserve, exportPolicy)
		if flexvolErr != nil {
			errMessage := fmt.Sprintf("ONTAP-NAS-QTREE pool %s/%s; Flexvol location/creation failed %s: %v",
				storagePool.Name(), aggregate, name, flexvolErr)
			Logc(ctx).Error(errMessage)
			createErrors = append(createErrors, errors.New(errMessage))
			continue
		}

		// Release the FlexVol lock when done
		defer lockedFlexvol.Unlock()

		// Extract FlexVol name for use throughout the operation
		flexvol := lockedFlexvol.Name()

		volConfig.InternalID = d.CreateQtreeInternalID(d.Config.SVM, flexvol, name)
		Logc(ctx).WithFields(LogFields{"InternalID": volConfig.InternalID}).Debug("Creating new qtree.")

		// Grow or shrink the Flexvol as needed
		err = d.resizeFlexvol(ctx, flexvol, sizeBytes)
		if err != nil {
			errMessage := fmt.Sprintf("ONTAP-NAS-QTREE pool %s/%s; Flexvol resize failed %s/%s: %v", storagePool.Name(),
				aggregate, flexvol, name, err)
			Logc(ctx).Error(errMessage)
			createErrors = append(createErrors, errors.New(errMessage))
			continue
		}

		// Create the qtree
		err = d.API.QtreeCreate(ctx, name, flexvol, unixPermissions, exportPolicy, securityStyle, qosPolicy)
		if err != nil {
			errMessage := fmt.Sprintf("ONTAP-NAS-QTREE pool %s/%s; Qtree creation failed %s/%s: %v",
				storagePool.Name(), aggregate, flexvol, name, err)
			Logc(ctx).Error(errMessage)
			createErrors = append(createErrors, errors.New(errMessage))
			continue
		}

		// Add the quota
		err = d.setQuotaForQtree(ctx, name, flexvol, sizeBytes)
		if err != nil {
			Logc(ctx).Errorf("Qtree quota definition failed. %v", err)
			return fmt.Errorf("ONTAP-NAS-QTREE pool %s/%s; Qtree quota definition failed %s/%s: %v", storagePool.Name(),
				aggregate, flexvol, name, err)
		}

		if d.Config.NASType == sa.SMB {
			if adAdminUser != "" {
				if _, exists := volConfig.SMBShareACL[adAdminUser]; !exists {
					volConfig.SMBShareACL[adAdminUser] = ADAdminUserPermission
				}
			}

			shareName, sharePath := getSMBShareNamePath(flexvol, name, volConfig.SecureSMBEnabled)
			if err = d.EnsureSMBShare(ctx, shareName, sharePath, volConfig.SMBShareACL, volConfig.SecureSMBEnabled); err != nil {
				return err
			}
		}

		return nil
	}

	return finishAggregateCreate(storagePool, d.physicalPools, name, createErrors, physicalPoolNames)
}

// CreateClone creates a volume clone
func (d *NASQtreeStorageDriver) CreateClone(
	ctx context.Context, sourceVolConfig, cloneVolConfig *storage.VolumeConfig, storagePool storage.Pool,
) error {
	name := cloneVolConfig.InternalName
	source := cloneVolConfig.CloneSourceVolumeInternal
	snapshot := cloneVolConfig.CloneSourceSnapshotInternal

	fields := LogFields{
		"Method":   "CreateClone",
		"Type":     "NASQtreeStorageDriver",
		"name":     name,
		"source":   source,
		"snapshot": snapshot,
	}
	Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> CreateClone")
	defer Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< CreateClone")

	// If RO clone is requested, validate the snapshot directory access and return
	if cloneVolConfig.ReadOnlyClone {
		_, flexvol, _, err := d.ParseQtreeInternalID(sourceVolConfig.InternalID)
		if err != nil {
			return errors.WrapWithNotFoundError(err, "error while getting flexvol")
		}
		storageVolume, err := d.API.VolumeInfo(ctx, flexvol)
		if err != nil {
			return errors.WrapWithNotFoundError(err, "error while getting flexvol attributes")
		}

		// Return error, if snapshot directory visibility is not enabled for the source volume
		if storageVolume.SnapshotDir == nil {
			return fmt.Errorf("snapshot directory access is undefined on storage volume %s", storageVolume.Name)
		}
		if *storageVolume.SnapshotDir == false {
			return fmt.Errorf("snapshot directory access is set to %t and readOnly clone is set to %t ",
				*storageVolume.SnapshotDir, cloneVolConfig.ReadOnlyClone)
		}

		// If the NAS type is SMB and Secure SMB is enabled, configure SMB share and ACLs for the clone.
		if d.Config.NASType == sa.SMB && cloneVolConfig.SecureSMBEnabled {
			adAdminUser := d.Config.ADAdminUser

			// If a storage pool is set, prefer its AD admin user if available.
			if !storage.IsStoragePoolUnset(storagePool) {
				if spAdminUser := storagePool.InternalAttributes()[ADAdminUser]; spAdminUser != "" {
					adAdminUser = spAdminUser
				}
			}

			// Add the AD admin user to the SMB share ACL with the necessary permissions if not already present.
			if adAdminUser != "" {
				if _, exists := cloneVolConfig.SMBShareACL[adAdminUser]; !exists {
					cloneVolConfig.SMBShareACL[adAdminUser] = ADAdminUserPermission
				}
			}

			// Determine the SMB share path to create new SMB Share.
			_, sharePath := getSMBShareNamePath(flexvol, source, cloneVolConfig.SecureSMBEnabled)
			if err := d.EnsureSMBShare(ctx, name, sharePath, cloneVolConfig.SMBShareACL,
				cloneVolConfig.SecureSMBEnabled); err != nil {
				return err
			}
		}
	} else {
		return fmt.Errorf("cloning is not supported by backend type %s", d.Name())
	}

	return nil
}

func (d *NASQtreeStorageDriver) Import(
	ctx context.Context, volConfig *storage.VolumeConfig, originalName string,
) error {
	fields := LogFields{
		"Method":       "Import",
		"Type":         "NASQtreeStorageDriver",
		"originalName": originalName,
		"newName":      volConfig.InternalName,
		"notManaged":   volConfig.ImportNotManaged,
		"noRename":     volConfig.ImportNoRename,
	}
	Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> Import")
	defer Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< Import")

	// Parse import path, which must be in "flexvol/qtree" format.
	originalPath := "/vol/" + originalName
	pathElements := strings.Split(originalName, "/")
	if len(pathElements) != 2 {
		return fmt.Errorf("%s is not a valid import vol/qtree path", originalName)
	}
	originalFlexvolName := pathElements[0]
	originalQtreeName := pathElements[1]
	originalInternalID := d.CreateQtreeInternalID(d.Config.SVM, originalFlexvolName, originalQtreeName)

	// Ensure the volume exists, volume validation already occurred.
	flexvol, err := d.API.VolumeInfo(ctx, originalFlexvolName)
	if api.IsVolumeReadError(err) {
		return err
	}

	// Validate the volume is what it should be
	if !api.IsVolumeIdAttributesReadError(err) {
		if flexvol.AccessType != "" && flexvol.AccessType != "rw" {
			Logc(ctx).WithField("originalName", originalFlexvolName).Error("Could not import volume, type is not rw.")
			return fmt.Errorf("volume %s type is %s, not rw", originalFlexvolName, flexvol.AccessType)
		}

		// Make sure we're not importing a volume without a junction path on the volume when not managed
		if volConfig.ImportNotManaged && flexvol.JunctionPath == "" {
			return fmt.Errorf("junction path is not set for volume %s", originalName)
		}
	} else {
		if volConfig.ImportNotManaged {
			return err
		}
	}

	// CanSnapshot parses volConfig.SnapshotDir, which an imported volume does not carry. Without this, every
	// snapshot of an imported ontap-nas-economy volume fails with strconv.ParseBool(""). Use the FlexVol's own
	// snapdir state, which is what a snapshot of the qtree is subject to.
	if flexvol != nil && flexvol.SnapshotDir != nil {
		volConfig.SnapshotDir = strconv.FormatBool(*flexvol.SnapshotDir)
	} else {
		Logc(ctx).WithFields(LogFields{
			"flexvol": originalFlexvolName,
		}).Warn("ONTAP did not report the FlexVol snapshot directory state; imported volume SnapshotDir left empty.")
	}

	// Ensure the qtree exists.
	qtree, err := d.API.QtreeGetByName(ctx, originalQtreeName, originalFlexvolName)
	if err != nil {
		return err
	} else if qtree == nil {
		return errors.NotFoundError("Qtree %s not found in volume %s", originalQtreeName, originalFlexvolName)
	}
	Logc(ctx).WithField("Qtree", qtree.Name).Trace("Import, Qtree found.")

	// Lock the FlexVol to prevent race conditions during import operations.
	// This prevents concurrent Create/Delete/Resize/Clone operations from
	// interfering with qtree rename, FlexVol rename, and export policy changes.
	d.flexvolLocks.Lock(originalFlexvolName)
	defer d.flexvolLocks.Unlock(originalFlexvolName)

	// Not managed scenario
	if volConfig.ImportNotManaged {
		// Volume/qtree import is not managed by Trident it must be in the same naming conventions
		if !strings.HasPrefix(flexvol.Name, d.FlexvolNamePrefix()) {
			// Reject import if the Flexvol is not following naming conventions.
			return fmt.Errorf("could not import volume/qtree, volume is named incorrectly: %s, expected pattern: %s*",
				flexvol.Name, d.FlexvolNamePrefix())
		}
		volConfig.InternalName = originalQtreeName
		volConfig.InternalID = originalInternalID
		volConfig.SecureSMBEnabled = false
		return nil
	}

	var targetPath string
	// Managed, but no rename scenario
	// Managed import with no rename only supported for csi workflow
	if volConfig.ImportNoRename && d.Config.DriverContext != tridentconfig.ContextDocker {
		if !strings.HasPrefix(flexvol.Name, d.FlexvolNamePrefix()) {
			// Reject import if the Flexvol is not following naming conventions.
			return fmt.Errorf("could not import volume/qtree, volume is named incorrectly: %s, expected pattern: %s*",
				flexvol.Name, d.FlexvolNamePrefix())
		}
		volConfig.InternalName = originalQtreeName
		volConfig.InternalID = originalInternalID
		targetPath = "/vol/" + originalFlexvolName + "/" + volConfig.InternalName
	} else {
		// Managed with rename as if it were created by Trident in the first place
		volConfig.InternalID = d.CreateQtreeInternalID(d.Config.SVM, originalFlexvolName, originalQtreeName)
		targetPath = "/vol/" + originalFlexvolName + "/" + volConfig.InternalName

		// Rename qtree if the desired name differs from the original.
		qtreeRenamed := false
		if originalPath != targetPath {

			// Ensure qtree name isn't too long
			if len(volConfig.InternalName) > maxQtreeNameLength {
				return fmt.Errorf("volume %s name exceeds the limit of %d characters", volConfig.InternalName,
					maxQtreeNameLength)
			}

			// OriginalName will be the /testvol/qtree and target path will be the new qtree name testvol/pvc_123
			err = d.API.QtreeRename(ctx, originalPath, targetPath)
			if err != nil {
				Logc(ctx).WithFields(LogFields{
					"path":    originalName,
					"newPath": targetPath,
				}).WithError(err).Debug("Could not import volume, renaming qtree failed.")
				return fmt.Errorf("qtree path %s rename failed: %w", originalName, err)
			}
			qtreeRenamed = true
		}

		// Rename the FlexVol if it does not conform to the naming prefix
		flexVolName := originalFlexvolName
		if !strings.HasPrefix(flexvol.Name, d.FlexvolNamePrefix()) {
			newFlexvolName := d.FlexvolNamePrefix() + crypto.RandomString(10)
			err = d.API.VolumeRename(ctx, originalFlexvolName, newFlexvolName)
			if err != nil {
				Logc(ctx).WithFields(LogFields{
					"originalName": originalFlexvolName,
					"newName":      newFlexvolName,
				}).WithError(err).Debug("Could not import volume, rename Flexvol failed.")

				// Restore qtree to old name if it was renamed above.
				if qtreeRenamed {
					if renameErr := d.API.QtreeRename(ctx, targetPath, originalPath); renameErr != nil {
						Logc(ctx).WithFields(LogFields{
							"originalName": qtree.Name,
							"newName":      targetPath,
						}).WithError(renameErr).Warn("Failed restoring qtree name to original name.")
					}
				}
				return fmt.Errorf("volume %s rename failed: %w", originalFlexvolName, err)
			}
			flexVolName = newFlexvolName
		}

		// Update InternalID and target path to reflect the final FlexVol name.
		targetPath = "/vol/" + flexVolName + "/" + volConfig.InternalName
		volConfig.InternalID = d.CreateQtreeInternalID(d.Config.SVM, flexVolName, volConfig.InternalName)
	}

	// If autoExportPolicy is turned on and Trident is managing the volume, set qtree to empty export policy so that
	// subsequent qtree publish will set the correct per-qtree export policy.
	_, flexVolName, qtreeName, err := d.ParseQtreeInternalID(volConfig.InternalID)
	if err != nil {
		return fmt.Errorf("error parsing internal ID %s", volConfig.InternalID)
	}
	if d.Config.AutoExportPolicy && !volConfig.ImportNotManaged {
		// set empty export policy on qtree creation
		if err = d.setQtreeToEmptyPolicy(ctx, qtreeName, flexVolName); err != nil {
			return err
		}
	}

	// For SMB backends, ensure share ACL defaults are present and the share/path exist.
	if d.Config.NASType == sa.SMB {
		if volConfig.SMBShareACL == nil {
			volConfig.SMBShareACL = map[string]string{}
		}

		adAdminUser := d.Config.ADAdminUser
		if adAdminUser != "" {
			if _, exists := volConfig.SMBShareACL[adAdminUser]; !exists {
				volConfig.SMBShareACL[adAdminUser] = ADAdminUserPermission
			}
		}

		if flexvol.JunctionPath != "" {
			shareName, sharePath := getSMBShareNamePath(flexvol.JunctionPath, qtreeName, volConfig.SecureSMBEnabled)
			if err := d.EnsureSMBShare(ctx, shareName, sharePath, volConfig.SMBShareACL,
				volConfig.SecureSMBEnabled); err != nil {
				return err
			}
		}
	}

	return nil
}

// Rename renames a qtree in place. newName may also be a "flexvol/qtree" path (the
// format Import() stores as ImportOriginalName) to revert a failed import; in that
// case the FlexVol is renamed back too, but only if it holds no other qtrees.
func (d *NASQtreeStorageDriver) Rename(ctx context.Context, name, newName string) error {
	fields := LogFields{
		"Method":  "Rename",
		"Type":    "NASQtreeStorageDriver",
		"name":    name,
		"newName": newName,
	}
	Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> Rename")
	defer Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< Rename")

	volumePattern, qtreeName, err := d.SetVolumePatternToFindQtree(ctx, "", name, d.FlexvolNamePrefix())
	if err != nil {
		return err
	}

	exists, flexvol, err := d.API.QtreeExists(ctx, qtreeName, volumePattern)
	if err != nil {
		return fmt.Errorf("error checking for existing qtree %s: %v", name, err)
	}
	if !exists {
		return errors.NotFoundError("qtree %s not found", name)
	}

	d.flexvolLocks.Lock(flexvol)
	defer d.flexvolLocks.Unlock(flexvol)

	targetFlexvol := flexvol
	targetQtreeName := newName
	if pathElements := strings.Split(newName, "/"); len(pathElements) == 2 {
		targetFlexvol = pathElements[0]
		targetQtreeName = pathElements[1]
	}

	currentPath := fmt.Sprintf("/vol/%s/%s", flexvol, qtreeName)
	targetPath := fmt.Sprintf("/vol/%s/%s", flexvol, targetQtreeName)

	if err := d.API.QtreeRename(ctx, currentPath, targetPath); err != nil {
		return fmt.Errorf("error renaming qtree %s to %s: %v", name, targetQtreeName, err)
	}

	if targetFlexvol == flexvol {
		return nil
	}

	// The caller also wants the FlexVol renamed back. Only do so if this FlexVol is
	// exclusive to the qtree we just renamed.
	count, err := d.API.QtreeCount(ctx, flexvol)
	if err != nil {
		Logc(ctx).WithError(err).WithField("flexvol", flexvol).
			Warn("Could not verify FlexVol holds only this qtree; leaving FlexVol name unchanged.")
		return nil
	}
	if count != 1 {
		Logc(ctx).WithFields(LogFields{
			"flexvol":    flexvol,
			"qtreeCount": count,
		}).Warn("FlexVol holds other qtrees; leaving FlexVol name unchanged to avoid orphaning them.")
		return nil
	}

	flexvolExists, err := d.API.VolumeExists(ctx, targetFlexvol)
	if err != nil {
		return fmt.Errorf("error checking for existing FlexVol %s: %v", targetFlexvol, err)
	}
	if flexvolExists {
		Logc(ctx).WithField("flexvol", targetFlexvol).
			Warn("Target FlexVol name is already in use; leaving FlexVol name unchanged.")
		return nil
	}

	if err := d.API.VolumeRename(ctx, flexvol, targetFlexvol); err != nil {
		// Roll back the qtree rename so we don't leave a half-reverted state.
		if renameErr := d.API.QtreeRename(ctx, targetPath, currentPath); renameErr != nil {
			Logc(ctx).WithError(renameErr).Warn("Failed to restore qtree name after FlexVol rename failure.")
		}
		return fmt.Errorf("error renaming FlexVol %s to %s: %v", flexvol, targetFlexvol, err)
	}

	return nil
}

// Destroy the volume
func (d *NASQtreeStorageDriver) Destroy(ctx context.Context, volConfig *storage.VolumeConfig) error {
	name := volConfig.InternalName

	fields := LogFields{
		"Method": "Destroy",
		"Type":   "NASQtreeStorageDriver",
		"name":   name,
	}

	Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> Destroy")
	defer Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< Destroy")

	// Handle ReadOnlyClone case early
	if volConfig.ReadOnlyClone {
		if d.Config.NASType == sa.SMB && volConfig.SecureSMBEnabled {
			if err := d.DestroySMBShare(ctx, name); err != nil {
				return err
			}
		}
		return nil // Return early for all ReadOnlyClone cases
	}

	// Generic user-facing message
	deleteError := errors.New("volume deletion failed")

	volumePattern, name, err := d.SetVolumePatternToFindQtree(ctx, volConfig.InternalID, volConfig.InternalName,
		d.FlexvolNamePrefix())
	if err != nil {
		return err
	}
	// Check that volume exists
	exists, flexvol, err := d.API.QtreeExists(ctx, name, volumePattern)
	if err != nil {
		Logc(ctx).Errorf("Error checking for existing qtree. %s", err.Error())
		return deleteError
	}
	if !exists {
		Logc(ctx).WithField("qtree", name).Warn("Qtree not found.")
		return nil
	}

	// Lock this specific FlexVol to prevent concurrent operations
	d.flexvolLocks.Lock(flexvol)
	defer d.flexvolLocks.Unlock(flexvol)

	// If qtree exists, update the volConfig.InternalID in case it was not set
	// This is useful for "legacy" volumes which do not have InternalID set when they were created
	if volConfig.InternalID == "" {
		volConfig.InternalID = d.CreateQtreeInternalID(d.Config.SVM, flexvol, name)
		Logc(ctx).WithFields(LogFields{"InternalID": volConfig.InternalID}).Debug("setting InternalID")
	}

	// Rename qtree so it doesn't show up in lists while ONTAP is deleting it in the background.
	// Ensure the deleted name doesn't exceed the qtree name length limit of 64 characters.
	path := fmt.Sprintf("/vol/%s/%s", flexvol, name)
	deletedName := deletedQtreeNamePrefix + name + "_" + crypto.RandomString(5)
	if len(deletedName) > maxQtreeNameLength {
		trimLength := len(deletedQtreeNamePrefix) + 10
		deletedName = deletedQtreeNamePrefix + name[trimLength:] + "_" + crypto.RandomString(5)
	}
	deletedPath := fmt.Sprintf("/vol/%s/%s", flexvol, deletedName)

	err = d.API.QtreeRename(ctx, path, deletedPath)
	if err != nil {
		Logc(ctx).Errorf("Qtree rename failed. %v", err)
		return deleteError
	}

	// Destroy the qtree in the background.  If this fails, try to restore the original qtree name.
	err = d.API.QtreeDestroyAsync(ctx, deletedPath, true)
	if err != nil {
		Logc(ctx).Errorf("Qtree async delete failed. %v", err)
		if err := d.API.QtreeRename(ctx, deletedPath, path); err != nil {
			Logc(ctx).Error(err)
		}
		return deleteError
	}

	if d.Config.NASType == sa.SMB && volConfig.SecureSMBEnabled {
		if err := d.DestroySMBShare(ctx, name); err != nil {
			return err
		}
	}

	return nil
}

// Publish the volume to the host specified in publishInfo.  This method may or may not be running on the host
// where the volume will be mounted, so it should limit itself to updating access rules, initiator groups, etc.
// that require some host identity (but not locality) as well as storage controller API access.
func (d *NASQtreeStorageDriver) Publish(
	ctx context.Context, volConfig *storage.VolumeConfig, publishInfo *models.VolumePublishInfo,
) error {
	name := volConfig.InternalName

	fields := LogFields{
		"Method": "Publish",
		"Type":   "NASQtreeStorageDriver",
		"name":   name,
	}
	Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> Publish")
	defer Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< Publish")

	volumePattern, name, err := d.SetVolumePatternToFindQtree(ctx, volConfig.InternalID, volConfig.InternalName,
		d.FlexvolNamePrefix())
	if err != nil {
		return err
	}
	// Check if qtree exists, and find its Flexvol so we can build the export location
	exists, flexvol, err := d.API.QtreeExists(ctx, name, volumePattern)
	if err != nil {
		Logc(ctx).Errorf("Error checking for existing qtree. %s", err.Error())
		return errors.New("volume mount failed")
	}
	if !exists {
		Logc(ctx).WithField("qtree", name).Debug("Qtree not found.")
		return fmt.Errorf("volume %s not found", name)
	}

	// NOTE: FlexVol lock is NOT needed here even though publishQtreeShare modifies the FlexVol's export policy.
	// Reasons:
	// 1. VolumeModifyExportPolicy is idempotent - setting the same value multiple times is safe
	// 2. All concurrent Publish operations set FlexVol policy to the same value (backendPolicyName)
	// 3. Destroy already holds the FlexVol lock, preventing races with qtree deletion
	// 4. ONTAP API calls are atomic - no partial state is visible
	// 5. If qtree is deleted mid-Publish, the operation fails gracefully with "not found"
	// 6. Export policy modifications are protected by exportPolicyMutex (per-policy locking)
	// Adding FlexVol lock here causes massive serialization of concurrent mount operations, harming performance

	// If qtree exists, update the volConfig.InternalID in case it was not set
	// This is useful for "legacy" volumes which do not have InternalID set when they were created
	if volConfig.InternalID == "" {
		volConfig.InternalID = d.CreateQtreeInternalID(d.Config.SVM, flexvol, name)
		Logc(ctx).WithFields(LogFields{"InternalID": volConfig.InternalID}).Debug("setting InternalID")
	}

	// Determine mount options (volume config wins, followed by backend config)
	mountOptions := d.Config.NfsMountOptions
	if volConfig.MountOptions != "" {
		mountOptions = volConfig.MountOptions
	}

	// Add fields needed by Attach
	if d.Config.NASType == sa.SMB {
		publishInfo.SMBPath = volConfig.AccessInfo.SMBPath
		publishInfo.SMBServer = d.Config.DataLIF
		publishInfo.FilesystemType = sa.SMB
	} else {
		publishInfo.NfsPath = volConfig.AccessInfo.NfsPath
		publishInfo.NfsServerIP = d.Config.DataLIF
		publishInfo.FilesystemType = sa.NFS
		publishInfo.MountOptions = mountOptions
	}

	return d.publishQtreeShare(ctx, name, flexvol, volConfig, publishInfo)
}

func (d *NASQtreeStorageDriver) publishQtreeShare(
	ctx context.Context, qtree, flexvol string, volConfig *storage.VolumeConfig,
	publishInfo *models.VolumePublishInfo,
) error {
	fields := LogFields{
		"Method": "publishQtreeShare",
		"Type":   "ontap_nas_qtree",
		"Share":  qtree,
	}
	Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> publishQtreeShare")
	defer Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< publishQtreeShare")

	if !d.Config.AutoExportPolicy || publishInfo.Unmanaged {
		return nil
	}

	var targetNode *models.Node
	for _, node := range publishInfo.Nodes {
		if node.Name == publishInfo.HostName {
			targetNode = node
			break
		}
	}
	if targetNode == nil {
		err := fmt.Errorf("node %s has not registered with Trident", publishInfo.HostName)
		Logc(ctx).Error(err)
		return err
	}

	// Ensure the qtree has the correct export policy and rules applied.
	backendPolicyName := getExportPolicyName(publishInfo.BackendUUID)
	qtreePolicyName := qtree
	// Trident versions <23.04 may not have the exportPolicy field set in the volume config,
	// if this is the case we need to use the export policy from the qtree info from ONTAP.
	if volConfig.ExportPolicy != backendPolicyName && volConfig.ExportPolicy != qtreePolicyName &&
		volConfig.ExportPolicy != getEmptyExportPolicyName(*d.Config.StoragePrefix) {
		backendQtree, err := d.API.QtreeGetByName(ctx, qtree, flexvol)
		if err != nil {
			return err
		}
		if backendQtree == nil {
			return errors.NotFoundError("qtree %s not found", qtree)
		}
		volConfig.ExportPolicy = backendQtree.ExportPolicy
	}

	// If the qtree already have backend policy, leave it as it is. We will have an opportunity to migrate it
	// to qtree policy during unpublish.
	switch volConfig.ExportPolicy {
	case getEmptyExportPolicyName(*d.Config.StoragePrefix), qtree:
		qtreePolicyName = qtree
	case backendPolicyName:
		qtreePolicyName = backendPolicyName
	default:
		// This can happen if the customer switched from autoExportPolicy=false to true and the volume is still using
		// default or user supplied export policy.
		Logc(ctx).Debugf("Export policy %s is not managed by Trident.", volConfig.ExportPolicy)
		return nil
	}

	volConfig.ExportPolicy = qtreePolicyName

	// Use ensureNodeAccessForPolicyAndApply to hold the lock for both rule creation and policy assignment.
	// This prevents a race condition where a concurrent unpublish could delete the policy between
	// ensureNodeAccessForPolicy releasing the lock and QtreeModifyExportPolicy being called.
	applyQtreePolicy := func() error {
		if err := d.API.QtreeModifyExportPolicy(ctx, qtree, flexvol, qtreePolicyName); err != nil {
			err = fmt.Errorf("error modifying qtree export policy; %v", err)
			Logc(ctx).WithFields(LogFields{
				"Qtree":        qtree,
				"FlexVol":      flexvol,
				"ExportPolicy": qtreePolicyName,
			}).Error(err)
			return err
		}
		return nil
	}

	if err := ensureNodeAccessForPolicyAndApply(ctx, targetNode, d.API, &d.Config, qtreePolicyName, applyQtreePolicy); err != nil {
		return err
	}

	// Ensure the parent flex-vol has the correct export policy and rules applied.
	// Use ensureNodeAccessForPolicyAndApply to hold the lock for both rule creation and policy assignment.
	applyFlexvolPolicy := func() error {
		// Name path: QtreeExists just resolved the parent flexvol by name, and its UUID is not stored on the qtree.
		if err := d.API.VolumeModifyExportPolicy(ctx, flexvol, "", backendPolicyName); err != nil {
			err = fmt.Errorf("error modifying flexvol export policy; %v", err)
			Logc(ctx).WithFields(LogFields{
				"FlexVol":      flexvol,
				"ExportPolicy": backendPolicyName,
			}).Error(err)
			return err
		}
		return nil
	}

	return ensureNodeAccessForPolicyAndApply(ctx, targetNode, d.API, &d.Config, backendPolicyName, applyFlexvolPolicy)
}

// Unpublish the volume from the host specified in publishInfo.  This method may or may not be running on the host
// where the volume will be mounted, so it should limit itself to updating access rules, export policies, etc.
// that require some host identity (but not locality) as well as storage controller API access.
func (d *NASQtreeStorageDriver) Unpublish(
	ctx context.Context, volConfig *storage.VolumeConfig, publishInfo *models.VolumePublishInfo,
) error {
	if !d.Config.AutoExportPolicy {
		Logc(ctx).Debug("Auto export policies are not turned on.")
		return nil
	}

	qtreeName := volConfig.InternalName

	fields := LogFields{
		"Method":    "Unpublish",
		"Type":      "NASQtreeStorageDriver",
		"qtreeName": qtreeName,
	}
	Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> Unpublish")
	defer Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< Unpublish")

	if tridentconfig.CurrentDriverContext != tridentconfig.ContextCSI {
		return nil
	}

	// Check if the qtree is using a qtree level export policy
	// qtreeName: trident_pvc_492cea4e_e23f_48a1_98ba_902ce6137af7
	// Check if qtree exists, and find its FlexVol so that we can build the export location
	volumePattern, qtreeName, err := d.SetVolumePatternToFindQtree(ctx, volConfig.InternalID, volConfig.InternalName,
		d.FlexvolNamePrefix())
	if err != nil {
		Logc(ctx).WithError(err).Error("Error getting volume pattern.")
		return err
	}
	qtree, err := d.API.QtreeGetByName(ctx, qtreeName, volumePattern)
	if err != nil {
		Logc(ctx).WithError(err).Error("Error checking for existing qtree.")
		return err
	}
	if qtree == nil {
		Logc(ctx).WithField("qtree", qtreeName).Debug("Qtree not found.")
		return errors.NotFoundError("qtree not found")
	}

	// Use ONTAP as source of truth for export policy state
	// This prevents issues where volConfig.ExportPolicy is stale after a restart
	actualExportPolicy := qtree.ExportPolicy
	emptyPolicyName := getEmptyExportPolicyName(*d.Config.StoragePrefix)

	Logc(ctx).WithFields(LogFields{
		"cachedPolicy": volConfig.ExportPolicy,
		"actualPolicy": actualExportPolicy,
	}).Debug("Export policy state check.")

	// Sync volConfig with ONTAP's actual state
	volConfig.ExportPolicy = actualExportPolicy

	// If qtree is already using the empty policy, nothing to clean up
	if actualExportPolicy == emptyPolicyName {
		Logc(ctx).Debug("Qtree already using empty export policy, nothing to clean up.")
		return nil
	}

	// Handle qtree-level export policy (named after the qtree)
	if actualExportPolicy == qtreeName {
		return d.unpublishQtreePolicy(ctx, volConfig, publishInfo, qtreeName, qtree.Volume, emptyPolicyName)
	}

	// Qtree is using a backend-based policy or migrating to using autoExportPolicies.
	if len(publishInfo.Nodes) == 0 {
		Logc(ctx).Debug("No remaining nodes, switching qtree to empty policy.")
		if err = d.setQtreeToEmptyPolicy(ctx, qtreeName, qtree.Volume); err != nil {
			return err
		}
		volConfig.ExportPolicy = emptyPolicyName
	}

	return nil
}

// unpublishQtreePolicy handles unpublishing for qtree-level export policies.
// It holds the export policy mutex for the entire operation to prevent race conditions.
func (d *NASQtreeStorageDriver) unpublishQtreePolicy(
	ctx context.Context, volConfig *storage.VolumeConfig, publishInfo *models.VolumePublishInfo,
	qtreeName, flexvol, emptyPolicyName string,
) error {
	policyName := qtreeName // Qtree-level policy is named after the qtree

	fields := LogFields{
		"Method":     "unpublishQtreePolicy",
		"policyName": policyName,
		"qtreeName":  qtreeName,
	}
	Logc(ctx).WithFields(fields).Debug(">>>> unpublishQtreePolicy")
	defer Logc(ctx).WithFields(fields).Debug("<<<< unpublishQtreePolicy")

	// Ensure empty policy exists BEFORE acquiring qtree policy lock.
	// This prevents nested locking (qtree_policy -> empty_policy) which could
	// cause unnecessary contention. The empty policy creation is idempotent.
	if err := ensureExportPolicyExists(ctx, emptyPolicyName, d.API); err != nil {
		Logc(ctx).WithField("emptyPolicy", emptyPolicyName).WithError(err).Error(
			"Could not ensure empty export policy exists.")
		return err
	}

	// Hold the export policy mutex for the entire operation to prevent race conditions
	// This ensures that rule removal, rule listing, and policy deletion are atomic
	exportPolicyMutex.Lock(policyName)
	defer exportPolicyMutex.Unlock(policyName)

	// Check if policy still exists (another operation might have deleted it)
	exists, err := d.API.ExportPolicyExists(ctx, policyName)
	if err != nil {
		Logc(ctx).WithField("policy", policyName).WithError(err).Error(
			"Could not check if export policy exists")
		return err
	}
	if !exists {
		Logc(ctx).WithField("policy", policyName).Debug(
			"Export policy already deleted, switching qtree to empty policy.")
		// Policy already gone - just update the qtree to use empty policy
		if err = d.setQtreeToEmptyPolicy(ctx, qtreeName, flexvol); err != nil {
			return err
		}
		volConfig.ExportPolicy = emptyPolicyName
		return nil
	}

	// Remove export policy rules for departing node(s)
	if err = removeExportPolicyRules(ctx, policyName, publishInfo, d.API); err != nil {
		Logc(ctx).WithError(err).Errorf("Error cleaning up export policy rules in %s.", policyName)
		return err
	}

	// Check if any rules remain in the export policy
	allExportRules, err := d.API.ExportRuleList(ctx, policyName)
	if err != nil {
		Logc(ctx).Errorf("Could not list export rules for policy %s.", policyName)
		return err
	}

	// If no rules remain, clean up the policy
	if len(allExportRules) == 0 {
		// First, switch qtree to empty policy
		if err = d.setQtreeToEmptyPolicy(ctx, qtreeName, flexvol); err != nil {
			return err
		}

		volConfig.ExportPolicy = emptyPolicyName

		// Delete the old export policy
		if err = destroyExportPolicy(ctx, policyName, d.API); err != nil {
			Logc(ctx).WithError(err).Errorf("Could not delete export policy %s.", policyName)
			return err
		}

		// FIJI: Inject fault after export policy is destroyed but before returning
		// This simulates a crash after ONTAP state changes but before cache/CR update
		if err = duringUnpublishQtreeAfterExportPolicyDestroy.Inject(); err != nil {
			return err
		}
	}

	return nil
}

// setQtreeToEmptyPolicy takes an existing qtree and sets its export policy to the empty policy.
func (d *NASQtreeStorageDriver) setQtreeToEmptyPolicy(ctx context.Context, qtreeName, flexvol string) error {
	fields := LogFields{"qtree": qtreeName, "flexvol": flexvol}

	emptyExportPolicy := getEmptyExportPolicyName(*d.Config.StoragePrefix)

	fields["exportPolicy"] = emptyExportPolicy
	exists, err := d.API.ExportPolicyExists(ctx, emptyExportPolicy)
	if err != nil {
		Logc(ctx).WithFields(fields).WithError(err).Errorf("Could not check if export policy %s exists.", emptyExportPolicy)
		return err
	}

	if !exists {
		Logc(ctx).WithFields(fields).Debug("Export policy not found, attempting to create it.")
		if err = ensureExportPolicyExists(ctx, emptyExportPolicy, d.API); err != nil {
			Logc(ctx).WithFields(fields).
				WithError(err).Errorf("Could not create export policy %s.", emptyExportPolicy)
			return err
		}
	}

	err = d.API.QtreeModifyExportPolicy(ctx, qtreeName, flexvol, emptyExportPolicy)
	if err != nil {
		Logc(ctx).WithFields(fields).WithError(err).Errorf("Error setting qtree %s to export policy.", qtreeName)
		return err
	}

	return nil
}

// CanSnapshot determines whether a snapshot as specified in the provided snapshot config may be taken.
func (d *NASQtreeStorageDriver) CanSnapshot(
	ctx context.Context, snapConfig *storage.SnapshotConfig, volConfig *storage.VolumeConfig,
) error {
	fields := LogFields{
		"Method":       "CanSnapshot",
		"Type":         "NASQtreeStorageDriver",
		"snapshotName": snapConfig.InternalName,
		"volumeName":   snapConfig.VolumeInternalName,
	}
	Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> CanSnapshot")
	defer Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< CanSnapshot")

	snapshotDirBool, err := strconv.ParseBool(volConfig.SnapshotDir)
	if err != nil {
		return fmt.Errorf("invalid value for snapshotDir; %v", err)
	}
	if !snapshotDirBool {
		return errors.UnsupportedError(fmt.Sprintf("snapshots cannot be taken if snapdir access is disabled"))
	}

	return nil
}

// getQtreeSnapshot gets a snapshot.  To distinguish between an API error reading the snapshot
// and a non-existent snapshot, this method may return (nil, nil).
func getQtreeSnapshot(
	ctx context.Context, snapConfig *storage.SnapshotConfig, flexvol string,
	config *drivers.OntapStorageDriverConfig, client api.OntapAPI,
) (*storage.Snapshot, error) {
	internalSnapName := snapConfig.InternalName

	fields := LogFields{
		"Method":       "getQtreeSnapshot",
		"Type":         "NASQtreeStorageDriver",
		"snapshotName": internalSnapName,
		"volumeName":   snapConfig.VolumeInternalName,
	}
	Logd(ctx, config.StorageDriverName,
		config.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> getQtreeSnapshot")
	defer Logd(ctx, config.StorageDriverName,
		config.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< getQtreeSnapshot")

	snap, err := client.VolumeSnapshotInfo(ctx, internalSnapName, flexvol)
	if err != nil {
		if errors.IsNotFoundError(err) {
			return nil, nil
		} else {
			return nil, err
		}
	}

	Logc(ctx).WithFields(LogFields{
		"snapshotName": internalSnapName,
		"volumeName":   snapConfig.VolumeInternalName,
		"created":      snap.CreateTime,
	}).Debug("Found snapshot.")
	return &storage.Snapshot{
		Config:    snapConfig,
		Created:   snap.CreateTime,
		SizeBytes: int64(0),
		State:     storage.SnapshotStateOnline,
	}, nil
}

// GetSnapshot returns a snapshot of a volume, or an error if it does not exist.
func (d *NASQtreeStorageDriver) GetSnapshot(
	ctx context.Context, snapConfig *storage.SnapshotConfig, volConfig *storage.VolumeConfig,
) (*storage.Snapshot, error) {
	fields := LogFields{
		"Method":       "GetSnapshot",
		"Type":         "NASQtreeStorageDriver",
		"snapshotName": snapConfig.InternalName,
		"volumeName":   snapConfig.VolumeInternalName,
	}
	Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> GetSnapshot")
	defer Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< GetSnapshot")

	_, flexvol, _, err := d.ParseQtreeInternalID(volConfig.InternalID)
	if err != nil {
		return nil, errors.WrapWithNotFoundError(err, "error while getting flexvol")
	}

	return getQtreeSnapshot(ctx, snapConfig, flexvol, &d.Config, d.API)
}

// getQtreeSnapshotList returns the list of snapshots associated with the named volume.
func getQtreeSnapshotList(
	ctx context.Context, volConfig *storage.VolumeConfig, flexvol string,
	config *drivers.OntapStorageDriverConfig, client api.OntapAPI,
) ([]*storage.Snapshot, error) {
	fields := LogFields{
		"Method":     "getQtreeSnapshotList",
		"Type":       "NASQtreeStorageDriver",
		"volumeName": flexvol,
	}
	Logd(ctx, config.StorageDriverName,
		config.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> getQtreeSnapshotList")
	defer Logd(ctx, config.StorageDriverName,
		config.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< getQtreeSnapshotList")

	// In the Docker context, Trident does not maintain a snapshot to qtree association.
	// Hence, in the Docker context, we should not return any qtree snapshots.
	if config.DriverContext == tridentconfig.ContextDocker {
		return nil, nil
	}

	snapshots, err := client.VolumeSnapshotList(ctx, flexvol)
	if err != nil {
		return nil, err
	}

	result := make([]*storage.Snapshot, 0)

	for _, snap := range snapshots {

		Logc(ctx).WithFields(LogFields{
			"name":       snap.Name,
			"accessTime": snap.CreateTime,
		}).Debug("Found snapshot.")

		snapshot := &storage.Snapshot{
			Config: &storage.SnapshotConfig{
				Version:            tridentconfig.OrchestratorAPIVersion,
				Name:               snap.Name,
				InternalName:       snap.Name,
				VolumeName:         volConfig.Name,
				VolumeInternalName: volConfig.InternalName,
			},
			Created:   snap.CreateTime,
			SizeBytes: int64(0),
			State:     storage.SnapshotStateOnline,
		}

		result = append(result, snapshot)
	}

	return result, nil
}

// GetSnapshots returns the list of snapshots associated with the specified volume
func (d *NASQtreeStorageDriver) GetSnapshots(ctx context.Context, volConfig *storage.VolumeConfig) (
	[]*storage.Snapshot, error,
) {
	fields := LogFields{
		"Method":     "GetSnapshots",
		"Type":       "NASQtreeStorageDriver",
		"volumeName": volConfig.InternalName,
	}
	Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> GetSnapshots")
	defer Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< GetSnapshots")

	_, flexvol, _, err := d.ParseQtreeInternalID(volConfig.InternalID)
	if err != nil {
		return nil, errors.WrapWithNotFoundError(err, "error while getting flexvol")
	}

	return getQtreeSnapshotList(ctx, volConfig, flexvol, &d.Config, d.API)
}

// createQtreeSnapshot creates a snapshot for the given volume.
func createQtreeSnapshot(
	ctx context.Context, snapConfig *storage.SnapshotConfig, flexvol string,
	config *drivers.OntapStorageDriverConfig, client api.OntapAPI,
) (*storage.Snapshot, error) {
	internalSnapName := snapConfig.InternalName
	fields := LogFields{
		"Method":       "createQtreeSnapshot",
		"Type":         "NASQtreeStorageDriver",
		"snapshotName": internalSnapName,
		"volumeName":   flexvol,
	}
	Logd(ctx, config.StorageDriverName,
		config.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> createQtreeSnapshot")
	defer Logd(ctx, config.StorageDriverName,
		config.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< createQtreeSnapshot")

	// If the specified volume doesn't exist, return error
	volExists, err := client.VolumeExists(ctx, flexvol)
	if err != nil {
		return nil, fmt.Errorf("error checking for existing volume: %v", err)
	}
	if !volExists {
		return nil, fmt.Errorf("volume %s does not exist", flexvol)
	}

	if err = client.VolumeSnapshotCreate(ctx, internalSnapName, flexvol); err != nil {
		return nil, err
	}

	snap, err := client.VolumeSnapshotInfo(ctx, internalSnapName, flexvol)
	if err != nil {
		return nil, err
	}

	Logc(ctx).WithFields(LogFields{
		"snapshotName": internalSnapName,
		"volumeName":   snapConfig.VolumeInternalName,
		"created":      snap.CreateTime,
	}).Debug("Snapshot created.")
	return &storage.Snapshot{
		Config:    snapConfig,
		Created:   snap.CreateTime,
		SizeBytes: int64(0),
		State:     storage.SnapshotStateOnline,
	}, nil
}

// CreateSnapshot creates a snapshot for the given volume
func (d *NASQtreeStorageDriver) CreateSnapshot(
	ctx context.Context, snapConfig *storage.SnapshotConfig, volConfig *storage.VolumeConfig,
) (*storage.Snapshot, error) {
	fields := LogFields{
		"Method":       "CreateSnapshot",
		"Type":         "NASQtreeStorageDriver",
		"snapshotName": snapConfig.InternalName,
		"sourceVolume": snapConfig.VolumeInternalName,
	}
	Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> CreateSnapshot")
	defer Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< CreateSnapshot")

	if err := acp.API().IsFeatureEnabled(ctx, acp.FeatureReadOnlyClone); err != nil {
		Logc(ctx).WithFields(fields).WithError(err).Error("Could not create snapshot.")
		return nil, err
	}

	if volConfig.ReadOnlyClone {
		// This is a read-only volume and hence do not create snapshot of it
		return nil, fmt.Errorf("snapshot is not supported for a read-only volume")
	}
	_, flexvol, _, err := d.ParseQtreeInternalID(volConfig.InternalID)
	if err != nil {
		return nil, errors.WrapWithNotFoundError(err, "error while getting flexvol")
	}

	return createQtreeSnapshot(ctx, snapConfig, flexvol, &d.Config, d.API)
}

// RestoreSnapshot restores a volume (in place) from a snapshot.
func (d *NASQtreeStorageDriver) RestoreSnapshot(
	ctx context.Context, snapConfig *storage.SnapshotConfig, _ *storage.VolumeConfig,
) error {
	fields := LogFields{
		"Method":       "RestoreSnapshot",
		"Type":         "NASQtreeStorageDriver",
		"snapshotName": snapConfig.InternalName,
		"sourceVolume": snapConfig.VolumeInternalName,
	}
	Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> RestoreSnapshot")
	defer Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< RestoreSnapshot")

	return errors.UnsupportedError(fmt.Sprintf("snapshot restore is not supported by backend type %s", d.Name()))
}

// DeleteSnapshot deletes a snapshot of a volume.
func (d *NASQtreeStorageDriver) DeleteSnapshot(
	ctx context.Context, snapConfig *storage.SnapshotConfig, volConfig *storage.VolumeConfig,
) error {
	fields := LogFields{
		"Method":       "DeleteSnapshot",
		"Type":         "NASQtreeStorageDriver",
		"snapshotName": snapConfig.InternalName,
		"volumeName":   snapConfig.VolumeInternalName,
	}
	Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> DeleteSnapshot")
	defer Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< DeleteSnapshot")

	_, flexvol, _, err := d.ParseQtreeInternalID(volConfig.InternalID)
	if err != nil {
		return errors.WrapWithNotFoundError(err, "error while getting flexvol")
	}

	snapshotDelete := func(ctx context.Context, snapshotName, _ string) error {
		return d.API.VolumeSnapshotDelete(ctx, snapshotName, flexvol)
	}
	if err = deleteVolumeSnapshot(
		ctx, snapConfig, &d.Config, d.API, snapshotDelete, d.API.VolumeCloneSplitStart, d.cloneSplitTimers,
	); err != nil {
		return err
	}

	Logc(ctx).WithField("snapshotName", snapConfig.InternalName).Debug("Deleted snapshot.")
	return nil
}

// SnapshotDeleteState returns the clone split timers for busy snapshot deletes.
func (d *NASQtreeStorageDriver) SnapshotDeleteState() *sync.Map {
	return d.cloneSplitTimers
}

// SetSnapshotDeleteState adopts the clone split timers of the driver this one replaces.
func (d *NASQtreeStorageDriver) SetSnapshotDeleteState(state *sync.Map) {
	d.cloneSplitTimers = state
}

// Get tests for the existence of a volume
func (d *NASQtreeStorageDriver) Get(ctx context.Context, volConfig *storage.VolumeConfig) error {
	name := volConfig.InternalName
	fields := LogFields{"Method": "Get", "Type": "NASQtreeStorageDriver"}
	Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> Get")
	defer Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< Get")

	// Generic user-facing message
	getError := fmt.Errorf("volume %s not found", name)

	volumePattern, name, err := d.SetVolumePatternToFindQtree(ctx, volConfig.InternalID, volConfig.InternalName,
		d.FlexvolNamePrefix())
	if err != nil {
		return err
	}
	// Check that volume exists
	exists, flexvol, err := d.API.QtreeExists(ctx, name, volumePattern)
	if err != nil {
		Logc(ctx).Errorf("Error checking for existing qtree. %s", err.Error())
		return getError
	}
	if !exists {
		Logc(ctx).WithField("qtree", name).Debug("Qtree not found.")
		return getError
	}

	// If qtree exists, update the volConfig.InternalID in case it was not set
	// This is useful for "legacy" volumes which do not have InternalID set when they were created
	if volConfig.InternalID == "" {
		volConfig.InternalID = d.CreateQtreeInternalID(d.Config.SVM, flexvol, name)
		Logc(ctx).WithFields(LogFields{"InternalID": volConfig.InternalID}).Debug("setting InternalID")
	}

	Logc(ctx).WithFields(LogFields{"qtree": name, "flexvol": flexvol}).Debug("Qtree found.")

	return nil
}

// ensureFlexvolForQtree accepts a set of Flexvol characteristics and either finds one to contain a new
// qtree or it creates a new Flexvol with the needed attributes.
//
// IMPORTANT: This method returns a LockedResource object with a lock held. The caller MUST call
// Unlock() on the returned object (typically via defer) after completing the operation. This ensures
// no TOCTOU race between capacity checks and qtree creation.
func (d *NASQtreeStorageDriver) ensureFlexvolForQtree(
	ctx context.Context, aggregate, spaceReserve, snapshotPolicy, tieringPolicy string, enableSnapshotDir bool,
	enableEncryption *bool, sizeBytes uint64, config *drivers.OntapStorageDriverConfig, snapshotReserve,
	exportPolicy string,
) (locks.Guard, error) {
	shouldLimitFlexvolSize, flexvolSizeLimit, checkFlexvolSizeLimitsError := CheckVolumePoolSizeLimits(
		ctx, sizeBytes, config)
	if checkFlexvolSizeLimitsError != nil {
		return nil, checkFlexvolSizeLimitsError
	}

	// Check if a suitable Flexvol already exists
	// NOTE: findFlexvolForQtree returns a LockedResource with lock held if it finds a suitable FlexVol
	lockedFlexvol, err := d.findFlexvolForQtree(ctx, aggregate, spaceReserve, snapshotPolicy, tieringPolicy, snapshotReserve,
		enableSnapshotDir, enableEncryption, shouldLimitFlexvolSize, sizeBytes, flexvolSizeLimit)
	if err != nil {
		return nil, fmt.Errorf("error finding Flexvol for qtree: %v", err)
	}

	// Found one (lock is already held)!
	if lockedFlexvol != nil {
		return lockedFlexvol, nil
	}

	// No suitable FlexVol found - need to create one
	// Use flexvolCreationLock to prevent concurrent creation races (double-check locking pattern)
	// This allows the "find FlexVol" decision to happen in parallel across all threads, only serializing
	// the actual Flexvol creation.
	d.flexvolCreationLock.Lock()

	// Double-check: another goroutine may have created a FlexVol while we waited for the lock
	lockedFlexvol, err = d.findFlexvolForQtree(ctx, aggregate, spaceReserve, snapshotPolicy, tieringPolicy, snapshotReserve,
		enableSnapshotDir, enableEncryption, shouldLimitFlexvolSize, sizeBytes, flexvolSizeLimit)
	if err != nil {
		d.flexvolCreationLock.Unlock()
		return nil, fmt.Errorf("error finding Flexvol for qtree: %v", err)
	}
	if lockedFlexvol != nil {
		// Another goroutine created one - use it (lock already held by findFlexvolForQtree)
		// Release global lock before returning with per-FlexVol lock
		d.flexvolCreationLock.Unlock()
		return lockedFlexvol, nil
	}

	// If we can't create a new Flexvol, fail
	if d.denyNewFlexvols {
		d.flexvolCreationLock.Unlock()
		return nil, errors.New("new Flexvol creation not permitted")
	}

	// Nothing found, so create a suitable Flexvol
	flexvolName, err := d.createFlexvolForQtree(
		ctx, aggregate, spaceReserve, snapshotPolicy, tieringPolicy, enableSnapshotDir, enableEncryption,
		snapshotReserve, exportPolicy)
	if err != nil {
		d.flexvolCreationLock.Unlock()
		return nil, fmt.Errorf("error creating Flexvol for qtree: %v", err)
	}

	// Release global lock BEFORE acquiring per-FlexVol lock to maintain proper lock hierarchy
	d.flexvolCreationLock.Unlock()

	// Lock the newly created FlexVol before returning
	return d.flexvolLocks.LockWithGuard(flexvolName), nil
}

// createFlexvolForQtree creates a new Flexvol matching the specified attributes for
// the purpose of containing qtrees supplied as container volumes by this driver.
// Once this method returns, the Flexvol exists, is mounted, and has a default tree
// quota.
func (d *NASQtreeStorageDriver) createFlexvolForQtree(
	ctx context.Context, aggregate, spaceReserve, snapshotPolicy, tieringPolicy string, enableSnapshotDir bool,
	enableEncryption *bool, snapshotReserve, exportPolicy string,
) (string, error) {
	var unixPermissions string
	var securityStyle string

	flexvol := d.FlexvolNamePrefix() + crypto.RandomString(10)
	size := "1g"

	if !d.Config.AutoExportPolicy {
		exportPolicy = d.flexvolExportPolicy
	}

	// Set Unix permission for NFS volume only.
	switch d.Config.NASType {
	case sa.SMB:
		unixPermissions = ""
		securityStyle = DefaultSecurityStyleSMB
	case sa.NFS:
		unixPermissions = "0711"
		securityStyle = DefaultSecurityStyleNFS
	}

	snapshotReserveInt, err := GetSnapshotReserve(snapshotPolicy, snapshotReserve)
	if err != nil {
		return "", fmt.Errorf("invalid value for snapshotReserve: %v", err)
	}

	Logc(ctx).WithFields(LogFields{
		"name":            flexvol,
		"aggregate":       aggregate,
		"size":            size,
		"spaceReserve":    spaceReserve,
		"snapshotPolicy":  snapshotPolicy,
		"snapshotReserve": snapshotReserveInt,
		"unixPermissions": unixPermissions,
		"snapshotDir":     enableSnapshotDir,
		"exportPolicy":    exportPolicy,
		"securityStyle":   securityStyle,
		"encryption":      convert.ToPrintableBoolPtr(enableEncryption),
	}).Debug("Creating Flexvol for qtrees.")

	// Create the Flexvol. The qtree driver packs many qtrees into a shared flexvol whose lifecycle is
	// not one-to-one with a volConfig, so the reported UUID is not recorded here. It is used for the
	// snapshot-directory modify below, which runs before the new name is in ONTAP's name index.
	volumeUUID, err := createFlexvol(ctx, d.API, api.Volume{
		Aggregates:      []string{aggregate},
		Encrypt:         enableEncryption,
		ExportPolicy:    exportPolicy,
		Name:            flexvol,
		Qos:             api.QosPolicyGroup{},
		SecurityStyle:   securityStyle,
		Size:            size,
		SnapshotDir:     new(enableSnapshotDir),
		SnapshotPolicy:  snapshotPolicy,
		SnapshotReserve: snapshotReserveInt,
		SpaceReserve:    spaceReserve,
		TieringPolicy:   tieringPolicy,
		UnixPermissions: unixPermissions,
		DPVolume:        false,
	})
	if err != nil {
		return "", fmt.Errorf("error creating Flexvol: %v", err)
	}

	// Disable '.snapshot' as needed
	if !enableSnapshotDir {
		err := d.API.VolumeModifySnapshotDirectoryAccess(ctx, flexvol, volumeUUID, false)
		if err != nil {
			d.cleanupFailedFlexvolCreate(ctx, flexvol)
			return "", fmt.Errorf("error disabling snapshot directory access: %v", err)
		}
	}

	// Mount the volume at the specified junction
	err = d.API.VolumeMount(ctx, flexvol, "/"+flexvol)
	if err != nil {
		d.cleanupFailedFlexvolCreate(ctx, flexvol)
		return "", fmt.Errorf("error mounting Flexvol: %w", err)
	}

	// Create the default quota rule so we can use quota-resize for new qtrees
	err = d.addDefaultQuotaForFlexvol(ctx, flexvol)
	if err != nil {
		d.cleanupFailedFlexvolCreate(ctx, flexvol)
		return "", fmt.Errorf("error adding default quota to Flexvol: %v", err)
	}

	return flexvol, nil
}

func (d *NASQtreeStorageDriver) cleanupFailedFlexvolCreate(ctx context.Context, flexvol string) {
	cleanupCtx, cancel := newCleanupContext(ctx)
	defer cancel()

	if err := d.API.VolumeDestroy(cleanupCtx, flexvol, true, true); err != nil {
		Logc(ctx).WithField("volume", flexvol).WithError(err).Error("Could not clean up FlexVol after create failed.")
	}
}

// findFlexvolForQtree returns a locked FlexVol (from the set of existing Flexvols) that
// matches the specified Flexvol attributes and does not already contain more
// than the maximum configured number of qtrees.  No matching Flexvols is not
// considered an error.  If more than one matching Flexvol is found, one of those
// is returned at random.
//
// IMPORTANT: This method acquires a lock on the FlexVol before checking its capacity
// and qtree count to prevent TOCTOU races. If a suitable FlexVol is found, this method
// returns a lockedFlexVol object with the lock held. The caller MUST call Unlock() on
// the returned object (typically via defer). If no FlexVol is found, nil is returned.
func (d *NASQtreeStorageDriver) findFlexvolForQtree(
	ctx context.Context, aggregate, spaceReserve, snapshotPolicy, tieringPolicy, snapshotReserve string,
	enableSnapshotDir bool, enableEncryption *bool, shouldLimitFlexvolSize bool,
	sizeBytes, flexvolSizeLimit uint64,
) (locks.Guard, error) {
	snapshotReserveInt, err := GetSnapshotReserve(snapshotPolicy, snapshotReserve)
	if err != nil {
		return nil, fmt.Errorf("invalid value for snapshotReserve: %v", err)
	}

	// Get all volumes matching the specified attributes
	volAttrs := &api.Volume{
		Aggregates:      []string{aggregate},
		Encrypt:         enableEncryption,
		Name:            d.FlexvolNamePrefix() + "*",
		SnapshotDir:     new(enableSnapshotDir),
		SnapshotPolicy:  snapshotPolicy,
		SpaceReserve:    spaceReserve,
		SnapshotReserve: snapshotReserveInt,
		TieringPolicy:   tieringPolicy,
	}
	volumes, err := d.API.VolumeListByAttrs(ctx, volAttrs)
	if err != nil {
		return nil, fmt.Errorf("error listing volumes; %v", err)
	}

	// Shuffle the candidate FlexVols to distribute load and avoid thundering herd
	if len(volumes) > 1 {
		for i := len(volumes) - 1; i > 0; i-- {
			j := crypto.RandomNumber(i + 1)
			volumes[i], volumes[j] = volumes[j], volumes[i]
		}
	}

	// Check each candidate FlexVol for eligibility.
	// Lock each FlexVol BEFORE reading its size/quota data to prevent TOCTOU races.
	// If a FlexVol is suitable, return with the lock still held (caller inherits it).
	// If not suitable, unlock and continue to the next candidate.
	for _, volume := range volumes {
		if volume.JunctionPath == "" {
			continue
		}
		volName := volume.Name

		// Lock this FlexVol before checking capacity/qtree count
		lockedFlexvol := d.flexvolLocks.LockWithGuard(volName)

		// Check if flexvol is over the size limit (with proposed new qtree)
		if shouldLimitFlexvolSize {
			sizeWithRequest, err := d.getOptimalSizeForFlexvol(ctx, volName, sizeBytes)
			if err != nil {
				Logc(ctx).Errorf("Error checking size for existing qtree. %v %v", volName, err)
				lockedFlexvol.Unlock()
				continue
			}
			if sizeWithRequest > flexvolSizeLimit {
				Logc(ctx).Debugf("Flexvol quota size for %v is over the limit of %v", volName, flexvolSizeLimit)
				lockedFlexvol.Unlock()
				continue
			}
		}

		// Check qtree count
		count, err := d.API.QtreeCount(ctx, volName)
		if err != nil {
			lockedFlexvol.Unlock()
			return nil, fmt.Errorf("error enumerating qtrees: %v", err)
		}

		// Found a suitable FlexVol - return with lock held
		if count < d.qtreesPerFlexvol {
			Logc(ctx).WithFields(LogFields{
				"flexvol":    volName,
				"qtreeCount": count,
				"maxQtrees":  d.qtreesPerFlexvol,
			}).Debug("Selected FlexVol for new qtree (lock held).")
			return lockedFlexvol, nil
		}

		// This FlexVol is full, unlock and try next
		lockedFlexvol.Unlock()
	}

	// No suitable FlexVol found (no lock held)
	return nil, nil
}

// getOptimalSizeForFlexvol sums up all the disk limit quota rules on a Flexvol and adds the size of
// the new qtree being added as well as the current Flexvol snapshot reserve.  This value may be used
// to grow (or shrink) the Flexvol as new qtrees are being added.
func (d *NASQtreeStorageDriver) getOptimalSizeForFlexvol(
	ctx context.Context, flexvol string, newQtreeSizeBytes uint64,
) (uint64, error) {
	// Get more info about the Flexvol
	volAttrs, err := d.API.VolumeInfo(ctx, flexvol)
	if err != nil {
		return 0, err
	}
	totalDiskLimitBytes, err := d.getTotalHardDiskLimitQuota(ctx, flexvol)
	if err != nil {
		return 0, err
	}

	return calculateFlexvolEconomySizeBytes(ctx, flexvol, volAttrs, newQtreeSizeBytes, totalDiskLimitBytes), nil
}

// addDefaultQuotaForFlexvol adds a default quota rule to a Flexvol so that quotas for
// new qtrees may be added on demand with simple quota resize instead of a heavyweight
// quota reinitialization.
func (d *NASQtreeStorageDriver) addDefaultQuotaForFlexvol(ctx context.Context, flexvol string) error {
	err := d.API.QuotaSetEntry(ctx, "", flexvol, "tree", "")
	if err != nil {
		return fmt.Errorf("error adding default quota: %v", err)
	}

	if err := d.disableQuotas(ctx, flexvol, true); err != nil {
		Logc(ctx).Warningf("Could not disable quotas after adding a default quota: %v", err)
	}

	if err := d.enableQuotas(ctx, flexvol, true); err != nil {
		Logc(ctx).Warningf("Could not enable quotas after adding a default quota: %v", err)
	}

	return nil
}

// setQuotaForQtree adds a tree quota to a Flexvol/qtree with a hard disk size limit if it doesn't exist.
// If the quota already exists the hard disk size limit is updated.
func (d *NASQtreeStorageDriver) setQuotaForQtree(ctx context.Context, qtree, flexvol string, sizeBytes uint64) error {
	sizeKB := strconv.FormatUint(sizeBytes/1024, 10)

	err := d.API.QuotaSetEntry(ctx, qtree, flexvol, "tree", sizeKB)
	if err != nil {
		return fmt.Errorf("error adding qtree quota: %v", err)
	}

	// Mark this Flexvol as needing a quota resize
	d.quotaResizeMap.Set(flexvol, true)

	return nil
}

// getQuotaDiskLimitSize returns the disk limit size for the specified quota.
func (d *NASQtreeStorageDriver) getQuotaDiskLimitSize(ctx context.Context, name, flexvol string) (uint64, error) {
	quota, err := d.API.QuotaGetEntry(ctx, flexvol, name, "tree")
	if err != nil {
		return 0, err
	}

	// Report no quota as 0
	return uint64(max(0, quota.DiskLimitBytes)), nil
}

// enableQuotas disables quotas on a Flexvol, optionally waiting for the operation to finish.
func (d *NASQtreeStorageDriver) disableQuotas(ctx context.Context, flexvol string, wait bool) error {
	status, err := d.API.QuotaStatus(ctx, flexvol)
	if err != nil {
		return fmt.Errorf("error disabling quotas: %v", err)
	}
	if status == "corrupt" {
		return fmt.Errorf("error disabling quotas: quotas are corrupt on Flexvol %s", flexvol)
	}

	if status != "off" {
		err := d.API.QuotaOff(ctx, flexvol)
		if err != nil {
			return fmt.Errorf("error disabling quotas: %v", err)
		}
	}

	if wait {
		for status != "off" {
			time.Sleep(1 * time.Second)

			status, err = d.API.QuotaStatus(ctx, flexvol)
			if err != nil {
				return fmt.Errorf("error disabling quotas: %v", err)
			}
			if status == "corrupt" {
				return fmt.Errorf("error disabling quotas: quotas are corrupt on flexvol %s", flexvol)
			}
		}
	}

	return nil
}

// enableQuotas enables quotas on a Flexvol, optionally waiting for the operation to finish.
func (d *NASQtreeStorageDriver) enableQuotas(ctx context.Context, flexvol string, wait bool) error {
	status, err := d.API.QuotaStatus(ctx, flexvol)
	if err != nil {
		return fmt.Errorf("error enabling quotas: %v", err)
	}
	if status == "corrupt" {
		return fmt.Errorf("error enabling quotas: quotas are corrupt on flexvol %s", flexvol)
	}

	if status == "off" {
		err := d.API.QuotaOn(ctx, flexvol)
		if err != nil {
			return fmt.Errorf("error enabling quotas: %v", err)
		}
	}

	if wait {
		for status != "on" {
			time.Sleep(1 * time.Second)

			status, err = d.API.QuotaStatus(ctx, flexvol)
			if err != nil {
				return fmt.Errorf("error enabling quotas: %v", err)
			}
			if status == "corrupt" {
				return fmt.Errorf("error enabling quotas: quotas are corrupt on flexvol %s", flexvol)
			}
		}
	}

	return nil
}

// queueAllFlexvolsForQuotaResize flags every Flexvol managed by this driver as
// needing a quota resize.  This is called once on driver startup to handle the
// case where the driver was shut down with pending quota resize operations.
func (d *NASQtreeStorageDriver) queueAllFlexvolsForQuotaResize(ctx context.Context) {
	// Get list of Flexvols managed by this driver
	volumes, err := d.API.VolumeListByPrefix(ctx, d.FlexvolNamePrefix())
	if err != nil {
		Logc(ctx).Errorf("Error listing Flexvols: %v", err)
	}

	for _, volume := range volumes {
		d.quotaResizeMap.Set(volume.Name, true)
	}
}

// resizeQuotas may be called by a background task, or by a method that changed
// the qtree population on a Flexvol.  Flexvols needing an update must be flagged
// in quotaResizeMap.  Any failures that occur are simply logged, and the resize
// operation will be attempted each time this method is called until it succeeds.
func (d *NASQtreeStorageDriver) resizeQuotas(ctx context.Context) {
	Logc(ctx).Debug("Housekeeping, resizing quotas.")

	// Get snapshot of pending FlexVols to avoid holding lock during iteration
	pendingFlexvols := d.quotaResizeMap.GetPending()

	for _, flexvol := range pendingFlexvols {
		// Lock this specific FlexVol during quota resize
		d.flexvolLocks.Lock(flexvol)

		err := d.API.QuotaResize(ctx, flexvol)
		if err != nil {
			d.flexvolLocks.Unlock(flexvol)
			if errors.IsNotFoundError(err) {
				// Volume gone, so no need to try again
				Logc(ctx).WithField("flexvol", flexvol).Debug("Volume does not exist.")
				d.quotaResizeMap.Delete(flexvol)
			}
			Logc(ctx).WithFields(LogFields{"flexvol": flexvol, "error": err}).Debug("Error resizing quotas.")
			continue
		}

		Logc(ctx).WithField("flexvol", flexvol).Debug("Started quota resize.")

		// Resize start succeeded, so no need to try again
		d.quotaResizeMap.Delete(flexvol)
		d.flexvolLocks.Unlock(flexvol)
	}
}

// getTotalHardDiskLimitQuota returns the sum of all disk limit quota rules on a Flexvol
func (d *NASQtreeStorageDriver) getTotalHardDiskLimitQuota(ctx context.Context, flexvol string) (uint64, error) {
	quotaEntries, err := d.API.QuotaEntryList(ctx, flexvol)
	if err != nil {
		return 0, err
	}

	var totalDiskLimitBytes uint64
	for _, rule := range quotaEntries {
		diskLimitBytes, _ := convert.Int64ToUint64(max(0, rule.DiskLimitBytes))
		totalDiskLimitBytes += diskLimitBytes
	}

	return totalDiskLimitBytes, nil
}

// pruneUnusedFlexvols is called periodically by a background task.  Any Flexvols
// that are managed by this driver (discovered by virtue of having a well-known
// hardcoded prefix on their names) that have no qtrees are deleted.
func (d *NASQtreeStorageDriver) pruneUnusedFlexvols(ctx context.Context) {
	Logc(ctx).Debug("Housekeeping, checking for managed Flexvols with no qtrees.")

	// Get list of Flexvols managed by this driver
	volumes, err := d.API.VolumeListByPrefix(ctx, d.FlexvolNamePrefix())
	if err != nil {
		Logc(ctx).WithError(err).Error("Could not list Flexvols.")
		return
	}

	var flexvols []string
	for _, volume := range volumes {
		flexvols = append(flexvols, volume.Name)
	}

	// Update map of empty Flexvols
	for _, flexvol := range flexvols {
		// Lock this specific FlexVol for qtree count check
		d.flexvolLocks.Lock(flexvol)

		qtreeCount, err := d.API.QtreeCount(ctx, flexvol)
		if err != nil {
			// Couldn't count qtrees, so remove Flexvol from deletion map as a precaution
			Logc(ctx).WithFields(LogFields{
				"flexvol": flexvol,
				"error":   err,
			}).Warning("Could not count qtrees in Flexvol.")
			delete(d.emptyFlexvolMap, flexvol)
		} else if qtreeCount == 0 {
			// No qtrees exist, so add Flexvol to map if it isn't there already
			if _, ok := d.emptyFlexvolMap[flexvol]; !ok {
				Logc(ctx).WithField("flexvol", flexvol).Debug("Flexvol has no qtrees, saving to delete deferral map.")
				d.emptyFlexvolMap[flexvol] = time.Now()
			} else {
				Logc(ctx).WithField("flexvol", flexvol).Debug("Flexvol has no qtrees, already in delete deferral map.")
			}
		} else {
			// Qtrees exist, so ensure Flexvol isn't in deletion map
			Logc(ctx).WithFields(LogFields{"flexvol": flexvol, "qtrees": qtreeCount}).Debug("Flexvol has qtrees.")
			delete(d.emptyFlexvolMap, flexvol)
		}

		d.flexvolLocks.Unlock(flexvol)
	}

	// Destroy any Flexvol if it is devoid of qtrees and has remained empty for the configured time to live
	for flexvol, initialEmptyTime := range d.emptyFlexvolMap {

		// If Flexvol is no longer known to the driver, remove from map and move on
		if !collection.StringInSlice(flexvol, flexvols) {
			Logc(ctx).WithField("flexvol", flexvol).Debug(
				"Flexvol no longer extant, removing from delete deferral map.")
			delete(d.emptyFlexvolMap, flexvol)
			continue
		}

		now := time.Now()
		expirationTime := initialEmptyTime.Add(d.emptyFlexvolDeferredDeletePeriod)
		if expirationTime.Before(now) {
			// Lock this specific FlexVol for deletion
			d.flexvolLocks.Lock(flexvol)

			// CRITICAL: Recheck qtree count while holding lock to prevent TOCTOU race.
			// Race scenario without this check:
			// 1. Thread A (prune): Checks FlexVol → 0 qtrees → adds to emptyFlexvolMap → unlocks
			// 2. Thread B (Create): Finds same FlexVol → locks → adds qtree → unlocks
			// 3. TTL expires, Thread A: locks → deletes FlexVol WITH qtree inside!
			// By rechecking here while holding the lock, we ensure no qtree was added between
			// the initial check and deletion.
			qtreeCount, err := d.API.QtreeCount(ctx, flexvol)
			if err != nil {
				Logc(ctx).WithFields(LogFields{"flexvol": flexvol, "error": err}).Warning(
					"Could not recheck qtree count before deletion, skipping.")
				delete(d.emptyFlexvolMap, flexvol)
				d.flexvolLocks.Unlock(flexvol)
				continue
			}
			if qtreeCount > 0 {
				Logc(ctx).WithFields(LogFields{"flexvol": flexvol, "qtrees": qtreeCount}).Debug(
					"Flexvol now has qtrees, skipping deletion.")
				delete(d.emptyFlexvolMap, flexvol)
				d.flexvolLocks.Unlock(flexvol)
				continue
			}

			Logc(ctx).WithField("flexvol", flexvol).Debug("Deleting managed Flexvol with no qtrees.")
			err = d.API.VolumeDestroy(ctx, flexvol, true, true)
			if err != nil {
				Logc(ctx).WithFields(LogFields{"flexvol": flexvol, "error": err}).Error("Could not delete Flexvol.")
			} else {
				delete(d.emptyFlexvolMap, flexvol)
			}

			d.flexvolLocks.Unlock(flexvol)
		} else {
			Logc(ctx).WithFields(LogFields{
				"flexvol":          flexvol,
				"timeToExpiration": expirationTime.Sub(now),
			}).Debug("Flexvol with no qtrees not past expiration time.")
		}
	}
}

// reapDeletedQtrees is called periodically by a background task.  Any qtrees
// that have been deleted (discovered by virtue of having a well-known hardcoded
// prefix on their names) are destroyed.  This is only needed for the exceptional case
// in which a qtree was renamed (prior to being destroyed) but the subsequent
// destroy call failed or was never made due to a process interruption.
func (d *NASQtreeStorageDriver) reapDeletedQtrees(ctx context.Context) {
	Logc(ctx).Debug("Housekeeping, checking for deleted qtrees.")

	// Get all deleted qtrees in all Flexvols managed by this driver
	prefix := deletedQtreeNamePrefix + *d.Config.StoragePrefix
	qtrees, err := d.API.QtreeListByPrefix(ctx, prefix, d.FlexvolNamePrefix())
	if err != nil {
		Logc(ctx).Errorf("Error listing deleted qtrees. %v", err)
		return
	}

	// Group qtrees by FlexVol to batch locking
	qtreesByFlexvol := make(map[string][]*api.Qtree)
	for _, qtree := range qtrees {
		qtreesByFlexvol[qtree.Volume] = append(qtreesByFlexvol[qtree.Volume], qtree)
	}

	// Process qtrees per FlexVol with individual locking
	for flexvol, qtreeList := range qtreesByFlexvol {
		// Lock this specific FlexVol
		d.flexvolLocks.Lock(flexvol)

		for _, qtree := range qtreeList {
			qtreePath := fmt.Sprintf("/vol/%s/%s", qtree.Volume, qtree.Name)
			Logc(ctx).WithField("qtree", qtreePath).Debug("Housekeeping, reaping deleted qtree.")
			if err := d.API.QtreeDestroyAsync(ctx, qtreePath, true); err != nil {
				Logc(ctx).Error(err)
			}
		}

		d.flexvolLocks.Unlock(flexvol)
	}
}

// ensureDefaultExportPolicy checks for an export policy with a well-known name that will be suitable
// for setting on a Flexvol and will enable access to all qtrees therein.  If the policy exists, the
// method assumes it created the policy itself and that all is good.  If the policy does not exist,
// it is created and populated with a rule that allows access to NFS qtrees.  This method should be
// called once during driver initialization.
func (d *NASQtreeStorageDriver) ensureDefaultExportPolicy(ctx context.Context) error {
	err := d.API.ExportPolicyCreate(ctx, d.flexvolExportPolicy)
	if err != nil {
		return fmt.Errorf("error creating export policy %s: %v", d.flexvolExportPolicy, err)
	}
	return d.ensureDefaultExportPolicyRule(ctx)
}

// ensureDefaultExportPolicyRule guarantees that the export policy used on Flexvols managed by this
// driver has at least one rule, which is necessary (but not always sufficient) to enable qtrees
// to be mounted by clients.
func (d *NASQtreeStorageDriver) ensureDefaultExportPolicyRule(ctx context.Context) error {
	ruleList, err := d.API.ExportRuleList(ctx, d.flexvolExportPolicy)
	if err != nil {
		return fmt.Errorf("error listing export policy rules: %v", err)
	}

	if len(ruleList) == 0 {

		// No rules, so create one for IPv4 and IPv6
		rules := []string{"0.0.0.0/0", "::/0"}
		for _, rule := range rules {
			err := d.API.ExportRuleCreate(ctx, d.flexvolExportPolicy, rule, d.Config.NASType)
			if err != nil {
				return fmt.Errorf("error creating export rule: %v", err)
			}
		}
	} else {
		Logc(ctx).WithField("exportPolicy", d.flexvolExportPolicy).Debug("Export policy has at least one rule.")
	}

	return nil
}

// GetStorageBackendSpecs retrieves storage backend capabilities
func (d *NASQtreeStorageDriver) GetStorageBackendSpecs(_ context.Context, backend storage.Backend) error {
	return getStorageBackendSpecsCommon(backend, d.API, d.managedPool, d.physicalPools, d.virtualPools, d.BackendName())
}

// GetStorageBackendPhysicalPoolNames retrieves storage backend physical pools
func (d *NASQtreeStorageDriver) GetStorageBackendPhysicalPoolNames(context.Context) []string {
	return getStorageBackendPhysicalPoolNamesCommon(d.physicalPools)
}

// getStorageBackendPools determines any non-overlapping, discrete storage pools present on a driver's storage backend.
func (d *NASQtreeStorageDriver) getStorageBackendPools(ctx context.Context) []drivers.OntapEconomyStorageBackendPool {
	fields := LogFields{"Method": "getStorageBackendPools", "Type": "NASQtreeStorageDriver"}
	Logc(ctx).WithFields(fields).Debug(">>>> getStorageBackendPools")
	defer Logc(ctx).WithFields(fields).Debug("<<<< getStorageBackendPools")

	allPools := make([]storage.Pool, 0, len(d.physicalPools))
	if d.managedPool != nil {
		allPools = append(allPools, d.managedPool)
	}
	for _, pool := range d.physicalPools {
		allPools = append(allPools, pool)
	}

	// For this driver, a discrete storage pool is composed of the following:
	// 1. SVM UUID
	// 2. Aggregate (physical pool)
	// 3. FlexVol Name Prefix
	svmUUID := d.GetAPI().GetSVMUUID()
	flexVolPrefix := d.FlexvolNamePrefix()
	backendPools := make([]drivers.OntapEconomyStorageBackendPool, 0)
	for _, pool := range allPools {
		backendPool := drivers.OntapEconomyStorageBackendPool{
			SvmUUID:       svmUUID,
			Aggregate:     pool.Name(),
			FlexVolPrefix: flexVolPrefix,
		}
		backendPools = append(backendPools, backendPool)
	}

	return backendPools
}

func (d *NASQtreeStorageDriver) getStoragePoolAttributes() map[string]sa.Offer {
	return map[string]sa.Offer{
		sa.BackendType:      sa.NewStringOffer(d.Name()),
		sa.Snapshots:        sa.NewBoolOffer(false),
		sa.Clones:           sa.NewBoolOffer(false),
		sa.Encryption:       sa.NewBoolOffer(true),
		sa.Replication:      sa.NewBoolOffer(false),
		sa.ProvisioningType: sa.NewStringOffer("thick", "thin"),
		sa.NASType:          sa.NewStringOffer(d.Config.NASType),
	}
}

func (d *NASQtreeStorageDriver) GetVolumeOpts(
	ctx context.Context, volConfig *storage.VolumeConfig, requests map[string]sa.Request,
) map[string]string {
	return getVolumeOptsCommon(ctx, volConfig, requests)
}

func (d *NASQtreeStorageDriver) GetInternalVolumeName(
	ctx context.Context, volConfig *storage.VolumeConfig, pool storage.Pool,
) string {
	name := volConfig.Name

	if tridentconfig.UsingPassthroughStore {
		// With a passthrough store, the name mapping must remain reversible
		return *d.Config.StoragePrefix + name
	} else {
		if pool != nil && pool.InternalAttributes()[NameTemplate] != "" {
			internal, err := GetVolumeNameFromTemplate(ctx, &d.Config, volConfig, pool)
			if err == nil {
				if len(internal) > 64 {
					Logc(ctx).Error("Custom volume name length for ontap-nas-economy volume is " +
						"exceeding the 64 character limit. Created volume with UUID-based name.")
				} else {
					return internal
				}
			}
		}
		// With an external store, any transformation of the name is fine
		internal := drivers.GetCommonInternalVolumeName(d.Config.CommonStorageDriverConfig, name)
		internal = strings.Replace(internal, "-", "_", -1) // ONTAP disallows hyphens
		internal = strings.Replace(internal, ".", "_", -1) // ONTAP disallows periods
		for strings.Contains(internal, "__") {
			internal = strings.Replace(internal, "__", "_", -1)
		}

		if len(internal) > 64 {
			// ONTAP imposes a 64-character limit on qtree names.  We are unlikely to exceed
			// that with CSI unless the storage prefix is really long, but non-CSI can hit the
			// limit more easily.  If the computed name is over the limit, the safest approach is
			// simply to generate a new name.
			internal = fmt.Sprintf("%s_%s",
				strings.Replace(drivers.GetDefaultStoragePrefix(d.Config.DriverContext), "_", "", -1),
				strings.Replace(uuid.New().String(), "-", "", -1))

			Logc(ctx).WithFields(LogFields{
				"Name":         name,
				"InternalName": internal,
			}).Debug("Created UUID-based name for ontap-nas-economy volume.")
		}

		return internal
	}
}

func (d *NASQtreeStorageDriver) CreatePrepare(
	ctx context.Context, volConfig *storage.VolumeConfig, pool storage.Pool,
) {
	// If no pool is specified, a new pool is created and assigned a name template and label from the common configuration.
	// The process of generating a custom volume name necessitates a name template and label.
	if storage.IsStoragePoolUnset(pool) {
		pool = ConstructPoolForLabels(d.Config.NameTemplate, d.Config.Labels)
	}
	createPrepareCommon(ctx, d, volConfig, pool)
}

func (d *NASQtreeStorageDriver) CreateFollowup(ctx context.Context, volConfig *storage.VolumeConfig) error {
	// Determine which Flexvol contains the qtree
	var volumePattern, name string
	var err error

	if volConfig.ReadOnlyClone {
		volumePattern, name, err = d.SetVolumePatternToFindQtree(ctx, volConfig.InternalID,
			volConfig.CloneSourceVolumeInternal,
			d.FlexvolNamePrefix())
	} else {
		volumePattern, name, err = d.SetVolumePatternToFindQtree(ctx, volConfig.InternalID, volConfig.InternalName,
			d.FlexvolNamePrefix())
	}
	if err != nil {
		return err
	}

	// Check that volume exists
	exists, flexvolName, err := d.API.QtreeExists(ctx, name, volumePattern)
	if err != nil {
		return fmt.Errorf("could not determine if qtree %s exists: %v", volConfig.InternalName, err)
	}
	if !exists {
		return fmt.Errorf("could not find qtree %s", volConfig.InternalName)
	}
	// If qtree exists, update the volConfig.InternalID in case it was not set
	// This is useful for "legacy" volumes which do not have InternalID set when they were created
	if volConfig.InternalID == "" {
		volConfig.InternalID = d.CreateQtreeInternalID(d.Config.SVM, flexvolName, name)
		Logc(ctx).WithFields(LogFields{"InternalID": volConfig.InternalID}).Debug("setting InternalID")
	}

	// Find junction path, do not assume junction path is the same as the flexvol name, for case in import.
	var flexVol *api.Volume
	if qtreeAccessPathNeedsFlexvolJunction(volConfig, d.Config.NASType) {
		// The FlexVol's own junction is unknown here (it may differ from its name after an import),
		// so accept any non-empty junction rather than a specific path.
		flexVol, err = api.WaitForJunctionPath(ctx, d.qtreeParentVolumeInfo, flexvolName, "")
		if err != nil {
			return fmt.Errorf("could not get a valid junction path for flexvol %s: %w", flexvolName, err)
		}
	} else {
		flexVol, err = d.API.VolumeInfo(ctx, flexvolName)
		if err != nil {
			return fmt.Errorf("could not find flexvol %s: %v", flexvolName, err)
		}
		if flexVol == nil {
			return fmt.Errorf("could not find flexvol %s", flexvolName)
		}
	}

	// Set export path info on the volume config
	junctionPath := strings.Trim(flexVol.JunctionPath, "/")
	if d.Config.NASType == sa.SMB {
		volConfig.AccessInfo.SMBServer = d.Config.DataLIF
		volConfig.AccessInfo.SMBPath = ConstructOntapNASQTreeVolumePath(ctx, d.Config.SMBShare, junctionPath,
			volConfig, sa.SMB)
		volConfig.FileSystem = sa.SMB
	} else {
		volConfig.AccessInfo.NfsServerIP = d.Config.DataLIF
		volConfig.AccessInfo.NfsPath = ConstructOntapNASQTreeVolumePath(ctx, "", junctionPath, volConfig, sa.NFS)
		volConfig.AccessInfo.MountOptions = strings.TrimPrefix(d.Config.NfsMountOptions, "-o ")
		volConfig.FileSystem = sa.NFS
	}

	return nil
}

// qtreeParentVolumeInfo reads the qtree's parent FlexVol and applies the Qtree-specific FIJI fault
// that reproduces ONTAP returning no pool junction, which previously produced an incomplete /<qtree> path.
func (d *NASQtreeStorageDriver) qtreeParentVolumeInfo(ctx context.Context, flexvolName string) (*api.Volume, error) {
	flexVol, err := d.API.VolumeInfo(ctx, flexvolName)
	if err != nil || flexVol == nil {
		return flexVol, err
	}

	// FIJI handlers signal that a fault fired by returning an error. Here the signal deliberately
	// corrupts the successful read instead of being returned as an API error.
	if err := afterQtreeParentVolumeReadMissingJunction.Inject(); err != nil {
		faultedFlexVol := *flexVol
		// Dropping the junction is what makes ConstructOntapNASQTreeVolumePath emit //<qtree>.
		faultedFlexVol.JunctionPath = ""
		Logc(ctx).WithFields(LogFields{
			"fault":                "afterQtreeParentVolumeReadMissingJunction",
			"volume":               flexVol.Name,
			"originalJunctionPath": flexVol.JunctionPath,
		}).WithError(err).Warn("FIJI removed the parent FlexVol junction from an ONTAP qtree follow-up read.")
		return &faultedFlexVol, nil
	}

	return flexVol, nil
}

// qtreeAccessPathNeedsFlexvolJunction reports whether ConstructOntapNASQTreeVolumePath uses the FlexVol junction as a path component.
// Secure SMB paths are qtree-scoped and do not use the parent FlexVol junction. Example: `\qtree1`.
func qtreeAccessPathNeedsFlexvolJunction(volConfig *storage.VolumeConfig, nasType string) bool {
	return !(nasType == sa.SMB && volConfig.SecureSMBEnabled)
}

func (d *NASQtreeStorageDriver) GetProtocol(context.Context) tridentconfig.Protocol {
	return tridentconfig.File
}

func (d *NASQtreeStorageDriver) StoreConfig(_ context.Context, b *storage.PersistentStorageBackendConfig) {
	drivers.SanitizeCommonStorageDriverConfig(d.Config.CommonStorageDriverConfig)
	b.OntapConfig = &d.Config
}

func (d *NASQtreeStorageDriver) GetExternalConfig(ctx context.Context) interface{} {
	return getExternalConfig(ctx, d.Config)
}

// GetVolumeForImport queries the storage backend for all relevant info about
// a single container volume managed by this driver and returns a VolumeExternal
// representation of the volume. For this driver, volumeID is the path of the
// Qtree on the storage system in the format <flexvol>/<qtree>.
func (d *NASQtreeStorageDriver) GetVolumeForImport(
	ctx context.Context, volumeID string,
) (*storage.VolumeExternal, error) {

	pathElements := strings.Split(volumeID, "/")
	if len(pathElements) != 2 {
		return nil, fmt.Errorf("%s is not a valid import vol/qtree path", volumeID)
	}
	originalFlexvolName := pathElements[0]
	originalQtreeName := pathElements[1]

	volume, err := d.API.VolumeInfo(ctx, originalFlexvolName)
	if err != nil {
		return nil, err
	}

	qtree, err := d.API.QtreeGetByName(ctx, originalQtreeName, originalFlexvolName)
	if err != nil {
		return nil, err
	}

	quota, err := d.API.QuotaGetEntry(ctx, qtree.Volume, qtree.Name, "tree")
	if err != nil {
		return nil, err
	}

	Logc(ctx).WithFields(LogFields{
		"name":   qtree.Name,
		"volume": qtree.Volume,
		"Type":   "NASQtreeStorageDriver",
	}).Trace("GetVolumeForImport, Qtree found.")
	return d.getVolumeExternal(qtree, volume, quota), nil
}

// GetVolumeExternalWrappers queries the storage backend for all relevant info about
// container volumes managed by this driver.  It then writes a VolumeExternal
// representation of each volume to the supplied channel, closing the channel
// when finished.
func (d *NASQtreeStorageDriver) GetVolumeExternalWrappers(
	ctx context.Context, channel chan *storage.VolumeExternalWrapper,
) {
	// Let the caller know we're done by closing the channel
	defer close(channel)

	// Get all volumes matching the storage prefix
	volumes, err := d.API.VolumeListByPrefix(ctx, d.FlexvolNamePrefix())
	if err != nil {
		channel <- &storage.VolumeExternalWrapper{Volume: nil, Error: err}
		return
	}

	// Bail out early if there aren't any Flexvols
	if len(volumes) == 0 {
		return
	}

	// Get all qtrees in all Flexvols matching the storage prefix
	qtrees, err := d.API.QtreeListByPrefix(ctx, "", d.FlexvolNamePrefix())
	if err != nil {
		channel <- &storage.VolumeExternalWrapper{Volume: nil, Error: err}
		return
	}

	// Bail out early if there aren't any qtrees
	if len(qtrees) == 0 {
		return
	}

	// Get all quotas in all Flexvols matching the storage prefix
	quotaEntries, err := d.API.QuotaEntryList(ctx, d.FlexvolNamePrefix()+"*")
	if err != nil {
		channel <- &storage.VolumeExternalWrapper{Volume: nil, Error: err}
		return
	}

	// Make a map of volumes for faster correlation with qtrees
	volumeMap := make(map[string]*api.Volume)
	for _, volume := range volumes {
		volumeMap[volume.Name] = volume
	}

	// Make a map of quotas for faster correlation with qtrees
	quotaMap := make(map[string]*api.QuotaEntry)
	for _, quotaEntry := range quotaEntries {
		quotaMap[quotaEntry.Target] = quotaEntry
	}

	// Convert all qtrees to VolumeExternal and write them to the channel
	for _, qtree := range qtrees {

		// Ignore Flexvol-level qtrees
		if qtree.Name == "" {
			continue
		}

		// Don't include deleted qtrees
		if strings.HasPrefix(qtree.Name, deletedQtreeNamePrefix) {
			continue
		}

		volume, ok := volumeMap[qtree.Volume]
		if !ok {
			Logc(ctx).WithField("qtree", qtree.Name).Warning("Flexvol not found for qtree.")
			continue
		}

		quotaTarget := fmt.Sprintf("/vol/%s/%s", qtree.Volume, qtree.Name)
		quota, ok := quotaMap[quotaTarget]
		if !ok {
			Logc(ctx).WithField("qtree", qtree.Name).Warning("Quota rule not found for qtree.")
			continue
		}

		channel <- &storage.VolumeExternalWrapper{Volume: d.getVolumeExternal(qtree, volume, quota), Error: nil}
	}
}

// getVolumeExternal is a private method that accepts info about a volume
// as returned by the storage backend and formats it as a VolumeExternal
// object.
func (d *NASQtreeStorageDriver) getVolumeExternal(
	qtree *api.Qtree, volume *api.Volume, quota *api.QuotaEntry,
) *storage.VolumeExternal {
	internalName := qtree.Name
	name := internalName
	if strings.HasPrefix(internalName, *d.Config.StoragePrefix) {
		name = internalName[len(*d.Config.StoragePrefix):]
	}

	size := quota.DiskLimitBytes
	snapshotDir := false
	if volume.SnapshotDir != nil {
		snapshotDir = *volume.SnapshotDir
	}
	volumeConfig := &storage.VolumeConfig{
		Version:         tridentconfig.OrchestratorAPIVersion,
		Name:            name,
		InternalName:    internalName,
		Size:            strconv.FormatInt(size, 10),
		Protocol:        tridentconfig.File,
		SnapshotPolicy:  volume.SnapshotPolicy,
		ExportPolicy:    qtree.ExportPolicy,
		SnapshotDir:     strconv.FormatBool(snapshotDir),
		UnixPermissions: qtree.UnixPermissions,
		StorageClass:    "",
		AccessMode:      tridentconfig.ReadWriteMany,
		AccessInfo:      models.VolumeAccessInfo{},
		BlockSize:       "",
		FileSystem:      "",
		InternalID:      d.CreateQtreeInternalID(d.Config.SVM, qtree.Volume, qtree.Name),
	}

	return &storage.VolumeExternal{
		Config: volumeConfig,
		Pool:   volume.Aggregates[0],
	}
}

func convertDiskLimitToBytes(diskLimitKB int64) int64 {
	size := diskLimitKB * 1024 // convert KB to bytes
	return size
}

// GetUpdateType returns a bitmap populated with updates to the driver
func (d *NASQtreeStorageDriver) GetUpdateType(_ context.Context, driverOrig storage.Driver) *roaring.Bitmap {
	bitmap := roaring.New()
	dOrig, ok := driverOrig.(*NASQtreeStorageDriver)
	if !ok {
		bitmap.Add(storage.InvalidUpdate)
		return bitmap
	}

	if d.Config.Password != dOrig.Config.Password {
		bitmap.Add(storage.PasswordChange)
	}

	if d.Config.Username != dOrig.Config.Username {
		bitmap.Add(storage.UsernameChange)
	}

	if !drivers.AreSameCredentials(d.Config.Credentials, dOrig.Config.Credentials) {
		bitmap.Add(storage.CredentialsChange)
	}

	if !reflect.DeepEqual(d.Config.StoragePrefix, dOrig.Config.StoragePrefix) {
		bitmap.Add(storage.PrefixChange)
	}

	if svmChanged(d.Config.SVM, dOrig.Config.SVM, d.API, dOrig.API) {
		bitmap.Add(storage.SVMChange)
	}

	if getCloneSplitDelay(&d.Config) != getCloneSplitDelay(&dOrig.Config) {
		bitmap.Add(storage.CloneSplitDelayChange)
	}

	return bitmap
}

type HousekeepingTask struct {
	Name         string
	Ticker       *time.Ticker
	InitialDelay time.Duration
	Done         chan struct{}
	Tasks        []func(context.Context)
	Driver       *NASQtreeStorageDriver
	stopped      bool
}

func (t *HousekeepingTask) Start(ctx context.Context) {
	t.Driver.housekeepingWaitGroup.Add(1)
	// Detach from the caller's cancellation/deadline: this goroutine must outlive the call that
	// started it (e.g. a bounded bootstrap context, or a REST/CRD request context that is canceled
	// as soon as the handler returns), and is only meant to stop via t.Done/Stop().
	ctx = context.WithoutCancel(ctx)
	go func() {
		defer t.Driver.housekeepingWaitGroup.Done()

		initialDelay := time.NewTimer(t.InitialDelay)
		defer initialDelay.Stop()

		select {
		case <-initialDelay.C:
		case <-t.Done:
			// Stop() ran before the first pass was due and already ran the tasks one last time.
			return
		}

		t.run(ctx, time.Now())
		for {
			select {
			case tick := <-t.Ticker.C:
				t.run(ctx, tick)
			case <-t.Done:
				Logc(ctx).WithFields(LogFields{
					"driver": t.Driver.Name(),
					"task":   t.Name,
				}).Debugf("Shut down housekeeping tasks for the driver.")
				return
			}
		}
	}()
}

func (t *HousekeepingTask) Stop(ctx context.Context) {
	if !t.stopped {
		if t.Ticker != nil {
			t.Ticker.Stop()
		}
		close(t.Done)
		t.stopped = true
		// Run the housekeeping tasks one last time
		for _, task := range t.Tasks {
			task(ctx)
		}
	}
}

func (t *HousekeepingTask) run(ctx context.Context, tick time.Time) {
	for i, task := range t.Tasks {
		Logc(ctx).WithFields(LogFields{
			"tick":   tick,
			"driver": t.Driver.Name(),
			"task":   t.Name,
		}).Debugf("Performing housekeeping task %d.", i)
		task(ctx)
	}
}

func NewPruneTask(ctx context.Context, d *NASQtreeStorageDriver, tasks []func(context.Context)) *HousekeepingTask {
	// Read background task timings from config file, use defaults if missing or invalid
	pruneFlexvolsPeriod := defaultPruneFlexvolsPeriod
	if d.Config.QtreePruneFlexvolsPeriod != "" {
		i, err := convert.ToPositiveInt64(d.Config.QtreePruneFlexvolsPeriod)
		if err != nil {
			Logc(ctx).WithField("defaultInterval", pruneFlexvolsPeriod).WithError(err).Warnf(
				"Invalid Flexvol pruning interval, using default interval.")
		} else {
			pruneFlexvolsPeriod = time.Duration(i) * time.Second
		}
	}
	emptyFlexvolDeferredDeletePeriod := defaultEmptyFlexvolDeferredDeletePeriod
	if d.Config.EmptyFlexvolDeferredDeletePeriod != "" {
		i, err := convert.ToPositiveInt(d.Config.EmptyFlexvolDeferredDeletePeriod)
		if err != nil {
			Logc(ctx).WithField("defaultInterval", emptyFlexvolDeferredDeletePeriod).WithError(err).Warnf(
				"Invalid Flexvol deferred delete period, using default interval.")
		} else {
			emptyFlexvolDeferredDeletePeriod = time.Duration(i) * time.Second
		}
	}
	d.emptyFlexvolDeferredDeletePeriod = emptyFlexvolDeferredDeletePeriod
	Logc(ctx).WithFields(LogFields{
		"Interval":        pruneFlexvolsPeriod,
		"EmptyFlexvolTTL": emptyFlexvolDeferredDeletePeriod,
	}).Debug("Configured Flexvol pruning period.")

	task := &HousekeepingTask{
		Name:         pruneTask,
		Ticker:       time.NewTicker(pruneFlexvolsPeriod),
		InitialDelay: HousekeepingStartupDelay,
		Done:         make(chan struct{}),
		Tasks:        tasks,
		Driver:       d,
	}

	return task
}

func NewResizeTask(ctx context.Context, d *NASQtreeStorageDriver, tasks []func(context.Context)) *HousekeepingTask {
	// Read background task timings from config file, use defaults if missing or invalid
	resizeQuotasPeriod := defaultResizeQuotasPeriod
	if d.Config.QtreeQuotaResizePeriod != "" {
		i, err := convert.ToPositiveInt64(d.Config.QtreeQuotaResizePeriod)
		if err != nil {
			Logc(ctx).WithField("defaultInterval", resizeQuotasPeriod).WithError(err).Warnf(
				"Invalid quota resize interval, using default interval.")
		} else {
			resizeQuotasPeriod = time.Duration(i) * time.Second
		}
	}
	Logc(ctx).WithFields(LogFields{
		"Interval": resizeQuotasPeriod,
	}).Debug("Configured quota resize period.")

	task := &HousekeepingTask{
		Name:         resizeTask,
		Ticker:       time.NewTicker(resizeQuotasPeriod),
		InitialDelay: HousekeepingStartupDelay,
		Done:         make(chan struct{}),
		Tasks:        tasks,
		Driver:       d,
	}

	return task
}

// Resize expands the Flexvol containing the Qtree and updates the Qtree quota.
func (d *NASQtreeStorageDriver) Resize(ctx context.Context, volConfig *storage.VolumeConfig, sizeBytes uint64) error {
	name := volConfig.InternalName
	fields := LogFields{
		"Method":    "Resize",
		"Type":      "NASQtreeStorageDriver",
		"name":      name,
		"sizeBytes": sizeBytes,
	}
	Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> Resize")
	defer Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< Resize")

	if volConfig.ReadOnlyClone {
		return fmt.Errorf("resizing is not supported on a read-only volume")
	}

	if sizeBytes > math.MaxInt64 {
		return fmt.Errorf("invalid volume size")
	}

	// Generic user-facing message
	resizeError := errors.New("storage driver failed to resize the volume")

	volumePattern, name, err := d.SetVolumePatternToFindQtree(ctx, volConfig.InternalID, volConfig.InternalName,
		d.FlexvolNamePrefix())
	if err != nil {
		return err
	}
	// Check that volume exists
	exists, flexvol, err := d.API.QtreeExists(ctx, name, volumePattern)
	if err != nil {
		Logc(ctx).WithField("error", err).Error("Error checking for existing volume.")
		return resizeError
	}
	if !exists {
		Logc(ctx).WithFields(LogFields{"qtree": name, "flexvol": flexvol}).Debug("Qtree does not exist.")
		return fmt.Errorf("volume %s does not exist", name)
	}

	// Lock this specific FlexVol to prevent concurrent operations
	d.flexvolLocks.Lock(flexvol)
	defer d.flexvolLocks.Unlock(flexvol)

	// If qtree exists, update the volConfig.InternalID in case it was not set
	// This is useful for "legacy" volumes which do not have InternalID set when they were created
	if volConfig.InternalID == "" {
		volConfig.InternalID = d.CreateQtreeInternalID(d.Config.SVM, flexvol, name)
		Logc(ctx).WithFields(LogFields{"InternalID": volConfig.InternalID}).Debug("setting InternalID")
	}

	// Calculate the delta size needed to resize the Qtree quota
	quotaSize, err := d.getQuotaDiskLimitSize(ctx, name, flexvol)
	if err != nil {
		Logc(ctx).WithField("error", err).Error("Failed to determine quota size.")
		return resizeError
	}

	volConfig.Size = strconv.FormatUint(quotaSize, 10)
	if sizeBytes == quotaSize {
		Logc(ctx).Infof("Requested size and existing volume size are the same for volume %s.", name)
		return nil
	}

	if sizeBytes < quotaSize {
		return fmt.Errorf("requested size %d is less than existing volume size %d", sizeBytes, quotaSize)
	}
	deltaQuotaSize := sizeBytes - quotaSize

	// Enforce aggregate usage limit
	if aggrLimitsErr := checkAggregateLimitsForFlexvol(
		ctx, flexvol, sizeBytes, d.Config, d.GetAPI(),
	); aggrLimitsErr != nil {
		return aggrLimitsErr
	}

	// Enforce volume size limit
	if _, _, checkVolumeSizeLimitsError := drivers.CheckVolumeSizeLimits(
		ctx, sizeBytes, d.Config.CommonStorageDriverConfig,
	); checkVolumeSizeLimitsError != nil {
		return checkVolumeSizeLimitsError
	}

	// Enforce Flexvol pool size limit
	shouldLimitFlexvolSize, flexvolSizeLimit, checkFlexvolSizeLimitsError := CheckVolumePoolSizeLimits(
		ctx, sizeBytes, &d.Config)
	if checkFlexvolSizeLimitsError != nil {
		return checkFlexvolSizeLimitsError
	}
	if shouldLimitFlexvolSize {
		flexvolSize, flexvolSizeErr := d.getOptimalSizeForFlexvol(ctx, flexvol, uint64(deltaQuotaSize))
		if flexvolSizeErr != nil {
			return flexvolSizeErr
		}
		if flexvolSize > flexvolSizeLimit {
			return errors.UnsupportedCapacityRangeError(fmt.Errorf(
				"requested size %d would exceed the pool size limit %d", sizeBytes, flexvolSizeLimit))
		}
	}

	// Resize the Flexvol
	err = d.resizeFlexvol(ctx, flexvol, uint64(deltaQuotaSize))
	if err != nil {
		Logc(ctx).WithField("error", err).Error("Failed to resize flexvol.")
		return resizeError
	}

	// Update the quota
	err = d.setQuotaForQtree(ctx, name, flexvol, sizeBytes)
	if err != nil {
		Logc(ctx).WithField("error", err).Error("Qtree quota update failed.")
		return resizeError
	}

	volConfig.Size = strconv.FormatUint(sizeBytes, 10)
	return nil
}

// resizeFlexvol grows or shrinks the Flexvol to an optimal size if possible. Otherwise
// the Flexvol is expanded by the value of sizeBytes
func (d *NASQtreeStorageDriver) resizeFlexvol(ctx context.Context, flexvol string, sizeBytes uint64) error {
	flexvolSizeBytes, err := d.getOptimalSizeForFlexvol(ctx, flexvol, sizeBytes)
	if err != nil {
		Logc(ctx).Warnf("Could not calculate optimal Flexvol size. %v", err)

		// Lacking the optimal size, just grow the Flexvol to contain the new qtree if Flexvol size isn't capped
		size := strconv.FormatUint(sizeBytes, 10)
		if err = d.API.VolumeSetSize(ctx, flexvol, "+"+size); err != nil {
			return fmt.Errorf("flexvol resize failed: %v", err)
		}
		return nil
	}

	// Got optimal size, so just set the Flexvol to that value
	flexvolSizeStr := strconv.FormatUint(flexvolSizeBytes, 10)
	if err = d.API.VolumeSetSize(ctx, flexvol, flexvolSizeStr); err != nil {
		return fmt.Errorf("flexvol resize failed: %v", err)
	}

	return nil
}

func (d *NASQtreeStorageDriver) ReconcileNodeAccess(
	ctx context.Context, nodes []*models.Node, backendUUID, _ string,
) error {
	validNodes := make([]*models.Node, 0, len(nodes))
	for _, n := range nodes {
		if n == nil {
			Logc(ctx).Warning("Skipping nil node during NAS qtree node access reconcile.")
			continue
		}
		validNodes = append(validNodes, n)
	}

	nodeNames := make([]string, 0, len(validNodes))
	for _, n := range validNodes {
		nodeNames = append(nodeNames, n.Name)
	}
	fields := LogFields{
		"Method": "ReconcileNodeAccess",
		"Type":   "NASQtreeStorageDriver",
		"Nodes":  nodeNames,
	}
	Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> ReconcileNodeAccess")
	defer Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< ReconcileNodeAccess")

	// We set the backend policy for parent flex-vol and for legacy qtrees.
	// Reconcile backend policy to make sure it has the correct ip addresses.
	backendPolicyName := getExportPolicyName(backendUUID)
	return reconcileNASNodeAccess(ctx, validNodes, &d.Config, d.API, backendPolicyName)
}

func (d *NASQtreeStorageDriver) ReconcileVolumeNodeAccess(ctx context.Context, volConfig *storage.VolumeConfig, nodes []*models.Node) error {
	fields := LogFields{
		"Method": "ReconcileVolumeNodeAccess",
		"Type":   "NASQtreeStorageDriver",
	}
	Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> ReconcileVolumeNodeAccess")
	defer Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< ReconcileVolumeNodeAccess")

	return nil
}

// GetBackendState returns the reason if SVM is offline, and a flag to indicate if there is change
// in physical pools list.
func (d *NASQtreeStorageDriver) GetBackendState(ctx context.Context) (string, *roaring.Bitmap) {
	Logc(ctx).Debug(">>>> GetBackendState")
	defer Logc(ctx).Debug("<<<< GetBackendState")

	return getSVMState(ctx, d.API, "nfs", d.GetStorageBackendPhysicalPoolNames(ctx), d.Config.Aggregate)
}

// String makes NASQtreeStorageDriver satisfy the Stringer interface.
func (d *NASQtreeStorageDriver) String() string {
	return convert.ToStringRedacted(d, GetOntapDriverRedactList(), d.GetExternalConfig(context.Background()))
}

// GoString makes NASQtreeStorageDriver satisfy the GoStringer interface.
func (d *NASQtreeStorageDriver) GoString() string {
	return d.String()
}

// GetCommonConfig returns driver's CommonConfig
func (d *NASQtreeStorageDriver) GetCommonConfig(context.Context) *drivers.CommonStorageDriverConfig {
	return d.Config.CommonStorageDriverConfig
}

// ParseQtreeInternalID parses the passed string which is in the format /svm/<svm_name>/flexvol/<flexvol_name>/qtree/<qtree_name>
// and returns svm, flexvol and qtree name
func (d *NASQtreeStorageDriver) ParseQtreeInternalID(internalId string) (svm, flexvol, qtree string, err error) {
	match := QtreeInternalIDRegex.FindStringSubmatch(internalId)
	if match == nil {
		err = fmt.Errorf("internalId ID %s is invalid", internalId)
		return
	}

	paramsMap := make(map[string]string)
	for idx, subExpName := range QtreeInternalIDRegex.SubexpNames() {
		if idx > 0 && idx <= len(match) {
			paramsMap[subExpName] = match[idx]
		}
	}

	svm = paramsMap["svm"]
	flexvol = paramsMap["flexvol"]
	qtree = paramsMap["qtree"]
	return
}

// CreateQtreeInternalID creates a string in the format /svm/<svm_name>/flexvol/<flexvol_name>/qtree/<qtree_name>
func (d *NASQtreeStorageDriver) CreateQtreeInternalID(svm, flexvol, name string) string {
	return fmt.Sprintf("/svm/%s/flexvol/%s/qtree/%s", svm, flexvol, name)
}

// SetVolumePatternToFindQtree appropriately sets volumePattern with '*' or with flexvol name depending on internalId
func (d *NASQtreeStorageDriver) SetVolumePatternToFindQtree(
	ctx context.Context, internalID, internalName, volumePrefix string,
) (string, string, error) {
	volumePattern := "*"
	qtreeName := internalName
	flexVolumeName := ""
	var err error
	if internalID == "" {
		if volumePrefix != "" {
			volumePattern = volumePrefix + "*"
		}
	} else {
		if _, flexVolumeName, qtreeName, err = d.ParseQtreeInternalID(internalID); err == nil {
			volumePattern = flexVolumeName
		} else {
			return "", "", fmt.Errorf("error in parsing Internal ID %s", internalID)
		}
	}

	fields := LogFields{
		"volumePattern": volumePattern,
		"qtreeName":     qtreeName,
		"internalID":    internalID,
	}
	if internalID != "" {
		Logc(ctx).WithFields(fields).Trace("Optimized qtree search: targeting specific flexvol.")
	} else {
		Logc(ctx).WithFields(fields).Trace("Unoptimized qtree search: using wildcard pattern.")
	}

	return volumePattern, qtreeName, nil
}

func (d *NASQtreeStorageDriver) getQtreesInPool(
	poolName string, allVolumes map[string]*storage.Volume,
) map[string]*storage.Volume {
	poolVolumes := make(map[string]*storage.Volume)

	for _, vol := range allVolumes {
		_, flexvol, _, err := d.ParseQtreeInternalID(vol.Config.InternalID)
		if err == nil && flexvol == poolName {
			poolVolumes[vol.Config.Name] = vol
		}
	}

	return poolVolumes
}

// EnsureSMBShare ensures that required SMB share is made available.
func (d *NASQtreeStorageDriver) EnsureSMBShare(
	ctx context.Context, name, path string, smbShareACL map[string]string, secureSMBEnabled bool,
) error {
	shareName := name
	sharePath := path

	// Determine share name and path based on secureSMBEnabled and configuration
	if !secureSMBEnabled && d.Config.SMBShare != "" {
		shareName = d.Config.SMBShare
		sharePath = "/"
	}

	// Check if the share exists
	if shareExists, err := d.API.SMBShareExists(ctx, shareName); err != nil {
		return err
	} else if !shareExists {
		// Create the share if it does not exist
		if err = d.API.SMBShareCreate(ctx, shareName, sharePath); err != nil {
			return err
		}
	}

	// If secure SMB is enabled, configure access control
	if secureSMBEnabled {
		// Delete the Everyone Access Control created by default during share creation by ONTAP
		if err := d.API.SMBShareAccessControlDelete(ctx, shareName, smbShareDeleteACL); err != nil {
			return err
		}

		if err := d.API.SMBShareAccessControlCreate(ctx, shareName, smbShareACL); err != nil {
			return err
		}
	}
	return nil
}

// DestroySMBShare destroys an SMB share
func (d *NASQtreeStorageDriver) DestroySMBShare(
	ctx context.Context, name string,
) error {
	// If the share being deleted matches with the backend config, Trident will not delete the SMB share.
	if d.Config.SMBShare == name {
		return nil
	}

	if shareExists, err := d.API.SMBShareExists(ctx, name); err != nil {
		return err
	} else if shareExists {
		if err := d.API.SMBShareDestroy(ctx, name); err != nil {
			return err
		}
	}
	return nil
}

func (d *NASQtreeStorageDriver) Update(
	ctx context.Context, volConfig *storage.VolumeConfig,
	updateInfo *models.VolumeUpdateInfo, allVolumes map[string]*storage.Volume,
) (map[string]*storage.Volume, error) {
	fields := LogFields{
		"Method":     "Update",
		"Type":       "NASQtreeStorageDriver",
		"name":       volConfig.Name,
		"updateInfo": updateInfo,
	}
	Logc(ctx).WithFields(fields).Debug(">>>> Update")
	defer Logc(ctx).WithFields(fields).Debug("<<<< Update")

	updateGenericError := fmt.Sprintf("failed to update volume %v", volConfig.Name)

	if updateInfo == nil {
		msg := fmt.Sprintf("nothing to update for volume %v", volConfig.Name)
		err := errors.InvalidInputError(msg)
		Logc(ctx).WithError(err).Error(updateGenericError)
		return nil, err
	}

	// Get the qtree and parent flexvol
	volumePattern, name, err := d.SetVolumePatternToFindQtree(ctx, volConfig.InternalID, volConfig.InternalName,
		d.FlexvolNamePrefix())
	if err != nil {
		return nil, err
	}

	exists, flexvol, err := d.API.QtreeExists(ctx, name, volumePattern)
	if err != nil {
		Logc(ctx).WithField("error", err).Error("Error checking for existing volume.")
		return nil, err
	}
	if !exists {
		Logc(ctx).WithFields(LogFields{"qtree": name, "flexvol": flexvol}).Debug("Qtree does not exist.")
		return nil, fmt.Errorf("volume %s does not exist", name)
	}

	var updatedVols map[string]*storage.Volume
	var updateErr error

	// Update snapshot directory
	if updateInfo.SnapshotDirectory != "" {
		updatedVols, updateErr = d.updateSnapshotDirectory(ctx, volConfig, updateInfo.SnapshotDirectory,
			updateInfo.PoolLevel, flexvol, allVolumes)
		if updateErr != nil {
			Logc(ctx).WithError(updateErr).Error(updateGenericError)
			return nil, updateErr
		}
	}

	// If qtree exists, update the volConfig.InternalID in case it was not set
	// This is useful for "legacy" volumes which do not have InternalID set when they were created
	if volConfig.InternalID == "" {
		volConfig.InternalID = d.CreateQtreeInternalID(d.Config.SVM, flexvol, name)
		Logc(ctx).WithFields(LogFields{"InternalID": volConfig.InternalID}).Debug("setting InternalID")
	}

	return updatedVols, updateErr
}

func (d *NASQtreeStorageDriver) updateSnapshotDirectory(
	ctx context.Context, volConfig *storage.VolumeConfig,
	snapshotDir string, poolLevel bool,
	poolName string, allVolumes map[string]*storage.Volume,
) (map[string]*storage.Volume, error) {
	fields := LogFields{
		"Method":      "updateSnapshotDirectory",
		"Type":        "NASQtreeStorageDriver",
		"name":        volConfig.Name,
		"snapshotDir": snapshotDir,
		"poolLevel":   poolLevel,
		"poolName":    poolName,
	}
	Logc(ctx).WithFields(fields).Debug(">>>> updateSnapshotDirectory")
	defer Logc(ctx).WithFields(fields).Debug("<<<< updateSnapshotDirectory")

	genericErrMsg := fmt.Sprintf("Failed to update snapshot directory for %v.", volConfig.Name)

	// Ensure ACP is enabled
	if err := acp.API().IsFeatureEnabled(ctx, acp.FeatureReadOnlyClone); err != nil {
		Logc(ctx).WithFields(fields).WithError(err).Error(genericErrMsg)
		return nil, err
	}

	// Validate request
	snapDirRequested, err := strconv.ParseBool(snapshotDir)
	if err != nil {
		msg := fmt.Sprintf("invalid value for snapshot directory %v", snapshotDir)
		Logc(ctx).WithError(err).Error(msg)
		inputErr := errors.InvalidInputError(msg)
		return nil, inputErr
	}

	// Ensure poolLevel is always set to true for modifying snapshot directory
	if !poolLevel {
		msg := fmt.Sprintf("pool level must be set to true for updating snapshot directory of %v volume",
			d.Config.StorageDriverName)
		inputErr := errors.InvalidInputError(msg)
		Logc(ctx).WithError(inputErr).Error(genericErrMsg)
		return nil, inputErr
	}

	// Modify snapshotDirectory access for the pool i.e parent flexvol
	err = d.API.VolumeModifySnapshotDirectoryAccess(ctx, poolName, "", snapDirRequested)
	if err != nil {
		Logc(ctx).WithError(err).Error(genericErrMsg)
		return nil, err
	}

	// Once snapshot directory is modified for the parent flexvol aka qtree pool,
	// find all volumes belonging to same qtree pool and update their value
	allQtreePoolVols := d.getQtreesInPool(poolName, allVolumes)
	for _, vol := range allQtreePoolVols {
		vol.Config.SnapshotDir = snapshotDir
	}

	return allQtreePoolVols, nil
}

// EnablePublishEnforcement prepares a volume for per-qtree export policy allowing greater access control.
func (d *NASQtreeStorageDriver) EnablePublishEnforcement(ctx context.Context, volume *storage.Volume) error {
	// NOTE: This logic is currently handled in the Unpublish code.
	return nil
}

func (d *NASQtreeStorageDriver) CanEnablePublishEnforcement() bool {
	// Only do publish enforcement if the auto export policy is turned on
	return d.Config.AutoExportPolicy
}

func (d *NASQtreeStorageDriver) HealVolumePublishEnforcement(
	ctx context.Context, vol *storage.Volume,
) bool {
	return HealNASPublishEnforcement(ctx, d, vol)
}
