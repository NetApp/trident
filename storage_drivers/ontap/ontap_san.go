// Copyright 2026 NetApp, Inc. All Rights Reserved.

package ontap

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/RoaringBitmap/roaring/v2"

	tridentconfig "github.com/netapp/trident/config"
	. "github.com/netapp/trident/logging"
	"github.com/netapp/trident/pkg/capacity"
	"github.com/netapp/trident/pkg/collection"
	"github.com/netapp/trident/pkg/convert"
	"github.com/netapp/trident/storage"
	sa "github.com/netapp/trident/storage_attribute"
	drivers "github.com/netapp/trident/storage_drivers"
	"github.com/netapp/trident/storage_drivers/ontap/api"
	"github.com/netapp/trident/storage_drivers/ontap/awsapi"
	"github.com/netapp/trident/utils/devices/luks"
	"github.com/netapp/trident/utils/errors"
	"github.com/netapp/trident/utils/iscsi"
	"github.com/netapp/trident/utils/models"
)

func lunPath(name string) string {
	return fmt.Sprintf("/vol/%v/lun0", name)
}

func lunSizeGetterFromFlexvol(
	baseGetter func(context.Context, string) (int, error),
) func(context.Context, string) (int, error) {
	return func(ctx context.Context, volumeName string) (int, error) {
		return baseGetter(ctx, lunPath(volumeName))
	}
}

// SANStorageDriver is for iSCSI storage provisioning
type SANStorageDriver struct {
	initialized bool
	Config      drivers.OntapStorageDriverConfig
	ips         []string
	wwpns       []string
	API         api.OntapAPI
	AWSAPI      awsapi.AWSAPI
	telemetry   *Telemetry
	iscsi       iscsi.ISCSI

	managedPool   storage.Pool
	physicalPools map[string]storage.Pool
	virtualPools  map[string]storage.Pool

	cloneSplitTimers *sync.Map
	// cloneJobs tracks clone creates whose ONTAP job outlived the client's poll, keyed by clone volume name.
	cloneJobs *sync.Map
}

func (d *SANStorageDriver) GetConfig() drivers.DriverConfig {
	return &d.Config
}

func (d *SANStorageDriver) GetOntapConfig() *drivers.OntapStorageDriverConfig {
	return &d.Config
}

func (d *SANStorageDriver) GetAPI() api.OntapAPI {
	return d.API
}

func (d *SANStorageDriver) GetTelemetry() *Telemetry {
	return d.telemetry
}

// Name is for returning the name of this driver
func (d SANStorageDriver) Name() string {
	return tridentconfig.OntapSANStorageDriverName
}

// GetResizeDeltaBytes returns the size delta (bytes) below which this driver treats resize as a no-op.
func (d *SANStorageDriver) GetResizeDeltaBytes() int64 {
	return int64(tridentconfig.SANResizeDelta)
}

// BackendName returns the name of the backend managed by this driver instance
func (d *SANStorageDriver) BackendName() string {
	if d.Config.BackendName == "" {
		// Use the old naming scheme if no name is specified
		lif0 := "noLIFs"
		if len(d.ips) > 0 {
			lif0 = d.ips[0]
		} else if len(d.wwpns) > 0 {
			lif0 = strings.ReplaceAll(d.wwpns[0], ":", ".")
		}
		return CleanBackendName("ontapsan_" + lif0)
	} else {
		return d.Config.BackendName
	}
}

// Initialize from the provided config
func (d *SANStorageDriver) Initialize(
	ctx context.Context, driverContext tridentconfig.DriverContext, configJSON string,
	commonConfig *drivers.CommonStorageDriverConfig, backendSecret map[string]string, backendUUID string,
) error {
	fields := LogFields{"Method": "Initialize", "Type": "SANStorageDriver"}
	Logd(ctx, commonConfig.StorageDriverName,
		commonConfig.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> Initialize")
	defer Logd(ctx, commonConfig.StorageDriverName,
		commonConfig.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< Initialize")

	// Initialize the iSCSI client
	var err error
	d.iscsi, err = iscsi.New()
	if err != nil {
		return fmt.Errorf("could not initialize iSCSI client; %v", err)
	}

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
	// Unit tests mock the API layer, so we only use the real API interface if it doesn't already exist.
	if d.API == nil {
		if d.Config.GCNVConfig != nil {
			var transport http.RoundTripper
			transport, err = initializeGCNVDriver(ctx, &d.Config)
			if err != nil {
				return fmt.Errorf("error initializing %s GCNV driver; %v", d.Name(), err)
			}
			d.API, err = InitializeOntapDriverForGCNV(ctx, &d.Config, transport)
		} else {
			d.API, err = InitializeOntapDriver(ctx, &d.Config)
		}
		if err != nil {
			return fmt.Errorf("error initializing %s driver: %v", d.Name(), err)
		}
	}

	// Load default config parameters
	if err = PopulateConfigurationDefaults(ctx, &d.Config, d.API); err != nil {
		return fmt.Errorf("could not populate configuration defaults: %v", err)
	}

	if d.Config.SANType == sa.FCP {
		if d.wwpns, err = d.API.NetFcpInterfaceGetDataLIFs(ctx, d.Config.SANType); err != nil {
			return err
		}

		if len(d.wwpns) == 0 {
			return fmt.Errorf("no FC data LIFs found on SVM %s", d.API.SVMName())
		} else {
			Logc(ctx).WithField("dataLIFs", d.wwpns).Debug("Found FC LIFs.")
		}
	} else {
		dataLIFs, err := d.API.NetInterfaceGetDataLIFs(ctx, d.Config.SANType)
		if err != nil {
			return err
		}

		switch {
		case len(dataLIFs.Up()) == 0:
			return fmt.Errorf("no iSCSI data LIFs found on SVM %s", d.API.SVMName())
		case len(dataLIFs.Down()) != 0:
			Logc(ctx).WithField("unhealthyLIFs", dataLIFs.Down().Addresses()).
				Warnf("Some data LIFs are in an unhealthy state on this SVM %s. "+
					"Volume attachments may succeed but in a temporarily degraded state until LIF health is remediated. "+
					"Please work with the storage administrator to remediate the unhealthy LIFs.", d.API.SVMName())
		}

		if driverContext == tridentconfig.ContextDocker {
			dataLIFs = dataLIFs.Up()
		}
		d.ips = dataLIFs.Addresses()
		Logc(ctx).WithField("dataLIFs", d.ips).Debug("Found iSCSI LIFs.")
	}

	d.managedPool, d.physicalPools, d.virtualPools, err = InitializeStoragePoolsCommon(ctx, d,
		d.getStoragePoolAttributes(ctx), d.BackendName())
	if err != nil {
		return fmt.Errorf("could not configure storage pools: %v", err)
	}

	err = InitializeSANDriver(ctx, driverContext, d.API, &d.Config, d.validate, backendUUID)
	if err != nil {
		if d.Config.DriverContext == tridentconfig.ContextCSI {
			// Clean up igroup for failed driver.
			if igroupErr := d.API.IgroupDestroy(ctx, d.Config.IgroupName); igroupErr != nil {
				Logc(ctx).WithError(igroupErr).WithField("igroup", d.Config.IgroupName).Warn("Error deleting igroup.")
			}
		}
		return fmt.Errorf("error initializing %s driver: %v", d.Name(), err)
	}

	// Identify non-overlapping storage backend pools on the driver backend.
	pools, err := drivers.EncodeStorageBackendPools(ctx, commonConfig, d.getStorageBackendPools(ctx))
	if err != nil {
		return fmt.Errorf("failed to encode storage backend pools: %v", err)
	}
	d.Config.BackendPools = pools

	// Set up the autosupport heartbeat
	d.telemetry = NewOntapTelemetry(ctx, d)
	d.telemetry.Telemetry = tridentconfig.OrchestratorTelemetry
	d.telemetry.TridentBackendUUID = backendUUID
	d.telemetry.Start(ctx)

	// Set up the clone split timers
	d.cloneSplitTimers = &sync.Map{}
	d.cloneJobs = &sync.Map{}

	d.initialized = true
	return nil
}

func (d *SANStorageDriver) Initialized() bool {
	return d.initialized
}

func (d *SANStorageDriver) Terminate(ctx context.Context, _ string) {
	fields := LogFields{"Method": "Terminate", "Type": "SANStorageDriver"}
	Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> Terminate")
	defer Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< Terminate")

	if d.Config.DriverContext == tridentconfig.ContextCSI {
		// clean up igroup for terminated driver
		err := d.API.IgroupDestroy(ctx, d.Config.IgroupName)
		if err != nil {
			Logc(ctx).WithError(err).Warn("Error deleting igroup.")
		}
	}

	if d.telemetry != nil {
		d.telemetry.Stop()
	}
	d.API.Terminate()
	d.initialized = false
}

// Validate the driver configuration and execution environment
func (d *SANStorageDriver) validate(ctx context.Context) error {
	fields := LogFields{"Method": "validate", "Type": "SANStorageDriver"}
	Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> validate")
	defer Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< validate")

	if err := validateReplicationConfig(ctx, d.Config.ReplicationPolicy, d.Config.ReplicationSchedule,
		d.API); err != nil {
		return fmt.Errorf("replication validation failed: %v", err)
	}

	if err := ValidateSANDriver(ctx, &d.Config, d.ips, d.iscsi); err != nil {
		return fmt.Errorf("driver validation failed: %v", err)
	}

	if err := ValidateStoragePrefix(*d.Config.StoragePrefix); err != nil {
		return err
	}

	err := ValidateStoragePools(ctx, d.managedPool, d.physicalPools, d.virtualPools, d, api.MaxSANLabelLength)
	if err != nil {
		return fmt.Errorf("storage pool validation failed: %v", err)
	}

	return nil
}

// lunAttributes are the values Trident stamps onto a LUN once it exists. Attach reads them back to learn how
// to format and mount the LUN, so they have to survive a resumed create.
type lunAttributes struct {
	fsType         string
	driverContext  string
	luksEncryption string
	formatOptions  string
	poolName       string
}

// reconcileLUNCreateState drives a FlexVol/LUN pair left behind by an earlier Create to the state this request
// asks for, so that Create() is idempotent: it finishes or repairs what the earlier attempt started instead of
// starting over. The FlexVol is known to exist and not to be a mirror destination; it is handled by
// reconcileExistingVolumeForCreate, and the LUN is created, repaired, restamped or destroyed with it here.
//
// A nil error means the pair now matches this request and a VolumeExistsError that it already did. A
// VolumeCreatingError or VolumeDeletingError asks the core to retry on this pool; any other error is final.
func (d *SANStorageDriver) reconcileLUNCreateState(
	ctx context.Context, volConfig *storage.VolumeConfig, desiredVolume api.Volume, desiredLUN api.Lun,
	desiredAttrs lunAttributes, allowedAggregates []string,
) error {
	name := volConfig.InternalName
	poolName := desiredAttrs.poolName
	fields := LogFields{
		"Method":   "reconcileLUNCreateState",
		"Type":     "SANStorageDriver",
		"name":     name,
		"poolName": poolName,
	}
	Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> reconcileLUNCreateState")
	defer Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< reconcileLUNCreateState")

	if err := reconcileExistingVolumeForCreate(ctx, d.API, volConfig, desiredVolume, allowedAggregates); err != nil {
		return err
	}

	// Verify if LUN exists.
	newLUNPath := desiredLUN.Name
	extantLUN, err := d.API.LunGetByName(ctx, newLUNPath)
	if err != nil && !errors.IsNotFoundError(err) {
		// The FlexVol, and possibly its LUN, stay in place, so keep the retry on this pool instead of letting
		// the core drop the transaction and orphan them.
		return errors.VolumeCreatingError("error checking for existing LUN %s; retrying the create: %v",
			newLUNPath, err)
	}

	if extantLUN == nil {
		// The volume exists without its LUN because an earlier LUN create never finished. Keep the volume,
		// now that its attributes match, and finish the job here.
		Logc(ctx).WithFields(LogFields{
			"volume": name,
			"LUN":    newLUNPath,
		}).Debug("Volume exists without its LUN; resuming LUN create on the existing volume.")

		if err = d.createLUN(ctx, volConfig, desiredLUN, desiredAttrs, true); err != nil {
			if errors.IsVolumeCreateInProgressError(err) {
				return err
			}
			return fmt.Errorf("ONTAP-SAN pool %s; %w", poolName, err)
		}

		return nil
	}

	if err = reconcileExistingLun(ctx, d.API, extantLUN, desiredLUN); err != nil {
		// A LUN that does not match or cannot be repaired is removed with its FlexVol, so the retry starts from
		// a clean create that can fail over to another pool.
		return destroyUnusableVolumeForRetry(ctx, d.API, volConfig, volConfig.BackendVolumeID, err.Error())
	}

	// The pool name is the last attribute LunSetAttribute writes, so a LUN carrying this pool's name also
	// carries the rest of the set from the same request.
	lunPoolName, attrErr := d.API.LunGetAttribute(ctx, newLUNPath, "poolName")
	if attrErr == nil && lunPoolName == poolName {
		return drivers.NewVolumeExistsError(name)
	}

	// The attributes are missing or were written for a different pool. They are only read when the LUN is
	// attached, and a LUN whose create never returned has never been attached, so rewriting them is both
	// safe and far cheaper than destroying the volume.
	Logc(ctx).WithFields(LogFields{
		"LUN":           newLUNPath,
		"lunPoolName":   lunPoolName,
		"inputPoolName": poolName,
		"error":         attrErr,
	}).Info("Pool name not found or mismatch detected. Restamping LUN attributes.")

	// A failed attribute write says nothing about the pool, and writing the same values again is cheap, so the
	// LUN and its Flexvol stay in place and the retry stays on this pool.
	if err = d.setLunAttributes(ctx, newLUNPath, desiredAttrs); err != nil {
		return errors.VolumeCreatingError("ONTAP-SAN pool %s; error saving attributes for LUN %s: %v",
			poolName, newLUNPath, err)
	}

	return nil
}

// createLUN creates the LUN for a FlexVol and stamps the attributes Attach later reads back. A busy volume, or a
// LUN ONTAP accepted but has not made visible yet, leaves both objects in place and returns VolumeCreatingError
// for the next retry to reconcile. A hard failure removes the FlexVol (rollbackFailedCreate).
//
// A rejected create may only mean an earlier attempt already made the LUN. If ONTAP reports the LUN as already
// existing, or, when resuming, the LUN turns out to be visible, the FlexVol is kept and the retry reconciles the
// LUN it finds, so a LUN that does not match the request is repaired or destroyed there; destroying the FlexVol
// here could delete a LUN ONTAP already accepted.
func (d *SANStorageDriver) createLUN(
	ctx context.Context, volConfig *storage.VolumeConfig, lun api.Lun, attrs lunAttributes, resuming bool,
) error {
	volumeName := volConfig.InternalName

	if err := d.API.LunCreate(ctx, lun); err != nil {
		if api.IsVolumeCreateJobExistsError(err) {
			return errors.VolumeCreatingError("volume %s is busy: %v", volumeName, err)
		}
		alreadyExists := errors.VolumeCreatingError(
			"LUN %s already exists; reconciling it on the next attempt on volume %s: %v", lun.Name, volumeName, err)
		if errors.IsAlreadyExistsError(err) {
			return alreadyExists
		}
		createErr := fmt.Errorf("error creating LUN %s: %w", lun.Name, err)
		if !resuming {
			return rollbackFailedCreate(ctx, d.API, volConfig, createErr)
		}
		lookupCtx, cancel := context.WithTimeout(ctx, maxCreateLookupWait)
		defer cancel()
		if _, waitErr := api.WaitForLunToExist(lookupCtx, d.API, lun.Name); waitErr == nil {
			return alreadyExists
		}
		return rollbackFailedCreate(ctx, d.API, volConfig, createErr)
	}

	if _, err := api.WaitForLunToExist(ctx, d.API, lun.Name); err != nil {
		return errors.VolumeCreatingError(
			"LUN %s is not visible after ONTAP accepted its create; retrying on volume %s: %v",
			lun.Name, volumeName, err,
		)
	}

	if err := d.setLunAttributes(ctx, lun.Name, attrs); err != nil {
		return rollbackFailedCreate(ctx, d.API, volConfig,
			fmt.Errorf("error saving attributes for LUN %s: %w", lun.Name, err))
	}

	return nil
}

// setLunAttributes records the fstype, driver context, LUKS setting, format options and pool name on a LUN.
// The pool name is written last and marks the set as complete.
func (d *SANStorageDriver) setLunAttributes(ctx context.Context, lunPath string, attrs lunAttributes) error {
	return d.API.LunSetAttribute(ctx, lunPath, LUNAttributeFSType, attrs.fsType, attrs.driverContext,
		attrs.luksEncryption, attrs.formatOptions, attrs.poolName)
}

// Create a volume+LUN with the specified options
func (d *SANStorageDriver) Create(
	ctx context.Context, volConfig *storage.VolumeConfig, storagePool storage.Pool, volAttributes map[string]sa.Request,
) (err error) {
	ctx = NewContextBuilder(ctx).WithLayer(LogLayerOntapSANDriver).BuildContext()

	name := volConfig.InternalName
	var fstype string

	fields := LogFields{
		"Method": "Create",
		"Type":   "SANStorageDriver",
		"name":   name,
		"attrs":  volAttributes,
	}
	Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> Create")
	defer Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< Create")

	// Record the backend autosize policy (mode, grow threshold, maximum size) in the volume config.
	// Resize rebuilds the policy from this record to recompute the autosize maximum for the new size.
	// Set before the existence check so it is also present when an existing volume is returned.
	saveOntapAutosizeOnVolConfig(volConfig, d.Config.OntapAutosizePolicy)

	// An earlier attempt may have left a Flexvol behind. Note it here so the create fails fast if the backend
	// cannot be reached; its attributes and its LUN are reconciled further down, once this request's own
	// attributes have been resolved.
	volExists, err := d.API.VolumeExists(ctx, name)
	if err != nil {
		return fmt.Errorf("error checking for existing volume: %v", err)
	}
	if volExists && volConfig.IsMirrorDestination {
		// A DP volume's contents arrive by snapmirror, so there is no LUN for Trident to create or check.
		return drivers.NewVolumeExistsError(name)
	}

	// If volume shall be mirrored, check that the SVM is peered with the other side
	if volConfig.PeerVolumeHandle != "" {
		if err = checkSVMPeered(ctx, volConfig, d.API.SVMName(), d.API); err != nil {
			return err
		}
	}

	// Get candidate physical pools
	physicalPools, err := getPoolsForCreate(ctx, volConfig, storagePool, volAttributes,
		d.managedPool, d.physicalPools, d.virtualPools)
	if err != nil {
		return err
	}

	// Get options
	opts := d.GetVolumeOpts(ctx, volConfig, volAttributes)

	// Get options with default fallback values
	// see also: ontap_common.go#PopulateConfigurationDefaults

	spaceAllocation, _ := strconv.ParseBool(
		collection.GetV(opts, "spaceAllocation", storagePool.InternalAttributes()[SpaceAllocation]))
	var (
		spaceReserve      = collection.GetV(opts, "spaceReserve", storagePool.InternalAttributes()[SpaceReserve])
		snapshotPolicy    = collection.GetV(opts, "snapshotPolicy", storagePool.InternalAttributes()[SnapshotPolicy])
		snapshotReserve   = collection.GetV(opts, "snapshotReserve", storagePool.InternalAttributes()[SnapshotReserve])
		unixPermissions   = collection.GetV(opts, "unixPermissions", storagePool.InternalAttributes()[UnixPermissions])
		exportPolicy      = collection.GetV(opts, "exportPolicy", storagePool.InternalAttributes()[ExportPolicy])
		securityStyle     = collection.GetV(opts, "securityStyle", storagePool.InternalAttributes()[SecurityStyle])
		encryption        = collection.GetV(opts, "encryption", storagePool.InternalAttributes()[Encryption])
		tieringPolicy     = collection.GetV(opts, "tieringPolicy", storagePool.InternalAttributes()[TieringPolicy])
		skipRecoveryQueue = collection.GetV(opts, "skipRecoveryQueue", storagePool.InternalAttributes()[SkipRecoveryQueue])
		formatOptions     = collection.GetV(opts, "formatOptions", storagePool.InternalAttributes()[FormatOptions])
		qosPolicy         = storagePool.InternalAttributes()[QosPolicy]
		adaptiveQosPolicy = storagePool.InternalAttributes()[AdaptiveQosPolicy]
		luksEncryption    = storagePool.InternalAttributes()[LUKSEncryption]
	)

	snapshotReserveInt, err := GetSnapshotReserve(snapshotPolicy, snapshotReserve)
	if err != nil {
		return fmt.Errorf("invalid value for snapshotReserve: %v", err)
	}

	// Determine volume size in bytes
	requestedSize, err := capacity.ToBytes(volConfig.Size)
	if err != nil {
		return fmt.Errorf("could not convert volume size %s: %v", volConfig.Size, err)
	}

	requestedSizeBytes, err := convert.ToUint64(requestedSize)
	if err != nil {
		return fmt.Errorf("%v is an invalid volume size: %v", volConfig.Size, err)
	}
	lunSizeBytes := GetVolumeSize(requestedSizeBytes, storagePool.InternalAttributes()[Size])

	// Add a constant overhead for LUKS volumes to account for LUKS metadata. This overhead is
	// part of the LUN but is not reported to the orchestrator.
	reportedSize := lunSizeBytes
	lunSizeBytes = incrementWithLUKSMetadataIfLUKSEnabled(ctx, lunSizeBytes, luksEncryption)
	lunSize := strconv.FormatUint(lunSizeBytes, 10)

	// Get the flexvol size based on the snapshot reserve
	flexvolSize := drivers.CalculateVolumeSizeBytes(ctx, name, lunSizeBytes, snapshotReserveInt)
	// Add extra 10% to the Flexvol to account for LUN metadata
	flexvolBufferSize := uint64(LUNMetadataBufferMultiplier * float64(flexvolSize))

	volumeSize := strconv.FormatUint(flexvolBufferSize, 10)
	autosizePolicy, err := resolveOntapAutosizePolicy(
		d.Config.OntapAutosizePolicy, flexvolBufferSize, flexvolBufferSize,
	)
	if err != nil {
		return err
	}

	if _, _, checkVolumeSizeLimitsError := drivers.CheckVolumeSizeLimits(
		ctx, lunSizeBytes, d.Config.CommonStorageDriverConfig,
	); checkVolumeSizeLimitsError != nil {
		return checkVolumeSizeLimitsError
	}

	enableEncryption, configEncryption, err := GetEncryptionValue(encryption)
	if err != nil {
		return fmt.Errorf("invalid boolean value for encryption: %v", err)
	}

	fstype, err = drivers.CheckSupportedFilesystem(
		ctx, collection.GetV(opts, "fstype|fileSystemType", storagePool.InternalAttributes()[FileSystemType]), name)
	if err != nil {
		return err
	}

	if tieringPolicy == "" {
		tieringPolicy = d.API.TieringPolicyValue(ctx)
	}

	if _, err = strconv.ParseBool(skipRecoveryQueue); skipRecoveryQueue != "" && err != nil {
		return fmt.Errorf("invalid boolean value for skipRecoveryQueue: %v", err)
	}

	qosPolicyGroup, err := api.NewQosPolicyGroup(qosPolicy, adaptiveQosPolicy)
	if err != nil {
		return err
	}

	// Update config to reflect values used to create volume
	volConfig.Size = strconv.FormatUint(reportedSize, 10)
	volConfig.SpaceReserve = spaceReserve
	volConfig.SnapshotPolicy = snapshotPolicy
	volConfig.SnapshotReserve = snapshotReserve
	volConfig.UnixPermissions = unixPermissions
	volConfig.ExportPolicy = exportPolicy
	volConfig.SecurityStyle = securityStyle
	volConfig.Encryption = configEncryption
	volConfig.SkipRecoveryQueue = skipRecoveryQueue
	volConfig.QosPolicy = qosPolicy
	volConfig.AdaptiveQosPolicy = adaptiveQosPolicy
	volConfig.LUKSEncryption = luksEncryption
	volConfig.FileSystem = fstype
	volConfig.FormatOptions = formatOptions

	Logc(ctx).WithFields(LogFields{
		"name":              name,
		"lunSize":           lunSize,
		"flexvolSize":       flexvolBufferSize,
		"spaceAllocation":   spaceAllocation,
		"spaceReserve":      spaceReserve,
		"snapshotPolicy":    snapshotPolicy,
		"snapshotReserve":   snapshotReserveInt,
		"unixPermissions":   unixPermissions,
		"exportPolicy":      exportPolicy,
		"securityStyle":     securityStyle,
		"LUKSEncryption":    luksEncryption,
		"encryption":        convert.ToPrintableBoolPtr(enableEncryption),
		"tieringPolicy":     tieringPolicy,
		"skipRecoveryQueue": skipRecoveryQueue,
		"qosPolicy":         qosPolicy,
		"adaptiveQosPolicy": adaptiveQosPolicy,
		"formatOptions":     formatOptions,
	}).Debug("Creating Flexvol.")

	// Make comment field from labels
	labels, err := ConstructLabelsFromConfigs(ctx, storagePool, volConfig,
		d.Config.CommonStorageDriverConfig, api.MaxSANLabelLength)
	if err != nil {
		return err
	}

	// The Flexvol and LUN this request asks for. The aggregate is filled in per candidate pool below; a
	// resumed create keeps the aggregate the existing Flexvol already sits on.
	desiredVolume := api.Volume{
		Comment:         labels,
		Encrypt:         enableEncryption,
		ExportPolicy:    exportPolicy,
		Name:            name,
		SecurityStyle:   securityStyle,
		Size:            volumeSize,
		SnapshotPolicy:  snapshotPolicy,
		SnapshotReserve: snapshotReserveInt,
		SpaceReserve:    spaceReserve,
		TieringPolicy:   tieringPolicy,
		UnixPermissions: unixPermissions,
		DPVolume:        volConfig.IsMirrorDestination,
		AutosizePolicy:  autosizePolicy,
	}
	desiredLUN := api.Lun{
		Name:           lunPath(name),
		Qos:            qosPolicyGroup,
		Size:           lunSize,
		OsType:         "linux",
		SpaceReserved:  new(false),
		SpaceAllocated: new(spaceAllocation),
	}
	desiredAttrs := lunAttributes{
		fsType:         fstype,
		driverContext:  string(d.Config.DriverContext),
		luksEncryption: luksEncryption,
		formatOptions:  formatOptions,
		poolName:       storagePool.Name(),
	}

	physicalPoolNames := make([]string, 0, len(physicalPools))
	for _, physicalPool := range physicalPools {
		physicalPoolNames = append(physicalPoolNames, physicalPool.Name())
	}

	// Reconcile whatever the earlier attempt left behind against this request, repairing what ONTAP allows,
	// so a retry finishes the job instead of starting over.
	if volExists {
		return d.reconcileLUNCreateState(ctx, volConfig, desiredVolume, desiredLUN, desiredAttrs,
			physicalPoolNames)
	}

	createErrors := make([]error, 0)

	for _, physicalPool := range physicalPools {
		aggregate := physicalPool.Name()

		if aggrLimitsErr := checkAggregateLimits(
			ctx, aggregate, spaceReserve, flexvolBufferSize, d.Config, d.GetAPI(),
		); aggrLimitsErr != nil {
			errMessage := fmt.Sprintf("ONTAP-SAN pool %s/%s; error: %v", storagePool.Name(), aggregate, aggrLimitsErr)
			Logc(ctx).Error(errMessage)
			createErrors = append(createErrors, errors.New(errMessage))

			// Move on to the next pool
			continue
		}

		// Create the volume
		desiredVolume.Aggregates = []string{aggregate}
		volumeUUID, err := createFlexvol(ctx, d.API, desiredVolume)
		if err != nil {
			if api.IsVolumeCreateJobExistsError(err) {
				// ONTAP has a job against this volume. Creating the LUN now could fail and take the volume
				// down with it, so hand the retry back to the core and keep the volume.
				return errors.VolumeCreatingError("volume %s is busy: %v", name, err)
			}

			errMessage := fmt.Sprintf(
				"ONTAP-SAN pool %s/%s; error creating volume %s: %v", storagePool.Name(),
				aggregate, name, err,
			)
			Logc(ctx).Error(errMessage)
			createErrors = append(createErrors, errors.New(errMessage))

			// Move on to the next pool
			continue
		}
		volConfig.BackendVolumeID = volumeUUID

		// If a DP volume, do not create the LUN, it will be copied over by snapmirror
		if !volConfig.IsMirrorDestination {
			if err = d.createLUN(ctx, volConfig, desiredLUN, desiredAttrs, false); err != nil {
				if errors.IsVolumeCreateInProgressError(err) {
					// ONTAP is still creating or deleting an object for this volume, so trying another physical
					// pool would lose placement affinity and race work already accepted for the same name.
					return err
				}

				errMessage := fmt.Sprintf("ONTAP-SAN pool %s/%s; %v", storagePool.Name(), aggregate, err)
				Logc(ctx).Error(errMessage)
				createErrors = append(createErrors, errors.New(errMessage))

				// Move on to the next pool
				continue
			}
		}

		return nil
	}

	return finishAggregateCreate(storagePool, d.physicalPools, name, createErrors, physicalPoolNames)
}

// CreateClone creates a volume clone
func (d *SANStorageDriver) CreateClone(
	ctx context.Context, _, cloneVolConfig *storage.VolumeConfig, storagePool storage.Pool,
) error {
	name := cloneVolConfig.InternalName
	source := cloneVolConfig.CloneSourceVolumeInternal
	snapshot := cloneVolConfig.CloneSourceSnapshotInternal

	fields := LogFields{
		"Method":      "CreateClone",
		"Type":        "SANStorageDriver",
		"name":        name,
		"source":      source,
		"snapshot":    snapshot,
		"storagePool": storagePool,
	}
	Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> CreateClone")
	defer Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< CreateClone")

	opts := d.GetVolumeOpts(ctx, cloneVolConfig, make(map[string]sa.Request))

	skipRecoveryQueue, err := resolveSkipRecoveryQueue(d.Config.SkipRecoveryQueue, storagePool, opts)
	if err != nil {
		return err
	}
	cloneVolConfig.SkipRecoveryQueue = skipRecoveryQueue

	// How "splitOnClone" value gets set:
	// In the Core we first check clone's VolumeConfig for splitOnClone value
	// If it is not set then (again in Core) we check source PV's VolumeConfig for splitOnClone value
	// If we still don't have splitOnClone value then HERE we check for value in the source PV's Storage/Virtual Pool
	// If the value for "splitOnClone" is still empty then HERE we set it to backend config's SplitOnClone value

	// Attempt to get splitOnClone value based on storagePool (source Volume's StoragePool)
	var storagePoolSplitOnCloneVal string

	// Ensure the volume exists
	sourceFlexvol, err := d.API.VolumeInfo(ctx, cloneVolConfig.CloneSourceVolumeInternal)
	if err != nil {
		return err
	} else if sourceFlexvol == nil {
		return fmt.Errorf("volume %s not found", cloneVolConfig.CloneSourceVolumeInternal)
	}

	// Get the source volume's label
	labels := ""
	if sourceFlexvol.Comment != "" {
		labels = sourceFlexvol.Comment
	}

	var labelErr error
	if storage.IsStoragePoolUnset(storagePool) {
		// Set the base label
		storagePoolTemp := ConstructPoolForLabels(d.Config.NameTemplate, d.Config.Labels)

		if labels, labelErr = ConstructLabelsFromConfigs(ctx, storagePoolTemp, cloneVolConfig,
			d.Config.CommonStorageDriverConfig, api.MaxNASLabelLength); labelErr != nil {
			return labelErr
		}
	} else {
		storagePoolSplitOnCloneVal = storagePool.InternalAttributes()[SplitOnClone]

		if labels, labelErr = ConstructLabelsFromConfigs(ctx, storagePool, cloneVolConfig,
			d.Config.CommonStorageDriverConfig, api.MaxSANLabelLength); labelErr != nil {
			return labelErr
		}
	}

	// If storagePoolSplitOnCloneVal is still unknown, set it to backend's default value
	if storagePoolSplitOnCloneVal == "" {
		storagePoolSplitOnCloneVal = d.Config.SplitOnClone
	}

	split, err := strconv.ParseBool(collection.GetV(opts, "splitOnClone", storagePoolSplitOnCloneVal))
	if err != nil {
		return fmt.Errorf("invalid boolean value for splitOnClone: %v", err)
	}

	qosPolicy := collection.GetV(opts, "qosPolicy", "")
	adaptiveQosPolicy := collection.GetV(opts, "adaptiveQosPolicy", "")
	qosPolicyGroup, err := api.NewQosPolicyGroup(qosPolicy, adaptiveQosPolicy)
	if err != nil {
		return err
	}

	Logc(ctx).WithField("splitOnClone", split).Debug("Creating volume clone.")
	cloneErr := cloneFlexvol(
		ctx, cloneVolConfig, labels, split, &d.Config, d.API, api.QosPolicyGroup{}, d.cloneJobs,
	)
	cloneExists := drivers.IsVolumeExistsError(cloneErr)
	if cloneErr != nil && !cloneExists {
		return cloneErr
	}

	// The LUN's QoS policy applies to a clone that already existed too, so a retry that finds the clone
	// leaves it with the same policy as a clone created on the first attempt.
	if qosPolicyGroup.Kind != api.InvalidQosPolicyGroupKind {
		err = d.API.LunSetQosPolicyGroup(ctx, lunPath(name), qosPolicyGroup)
		if err != nil {
			err = fmt.Errorf("error setting QoS policy group: %w", err)
			if errors.IsNotFoundError(err) {
				// On a clone that already exists, its LUN can trail it, so ask the caller to retry.
				return retryableIfExisting(cloneExists, name, err)
			}
			return err
		}
	}

	if cloneExists {
		return cloneErr
	}
	return nil
}

func (d *SANStorageDriver) Import(ctx context.Context, volConfig *storage.VolumeConfig, originalName string) error {
	fields := LogFields{
		"Method":       "Import",
		"Type":         "SANStorageDriver",
		"originalName": originalName,
		"newName":      volConfig.InternalName,
		"notManaged":   volConfig.ImportNotManaged,
		"noRename":     volConfig.ImportNoRename,
	}
	Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> Import")
	defer Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< Import")

	// Ensure the volume exists
	flexvol, err := d.API.VolumeInfo(ctx, originalName)
	if err != nil {
		return err
	} else if flexvol == nil {
		return fmt.Errorf("volume %s not found", originalName)
	}

	// Validate the volume is what it should be
	if !api.IsVolumeIdAttributesReadError(err) {
		if flexvol.AccessType != "" && flexvol.AccessType != "rw" {
			Logc(ctx).WithField("originalName", originalName).Error("Could not import volume, type is not rw.")
			return fmt.Errorf("volume %s type is %s, not rw", originalName, flexvol.AccessType)
		}
	}

	// Set the volume to LUKS if backend has LUKS true as default
	if volConfig.LUKSEncryption == "" {
		volConfig.LUKSEncryption = d.Config.LUKSEncryption
	}

	// Ensure the volume has only one LUN (retry REST read-after-not-found when the LUN was just created).
	lunInfo, err := api.WaitForLunToExist(ctx, d.API, "/vol/"+originalName+"/*")
	if err != nil {
		return err
	}
	targetPath := "/vol/" + originalName + "/lun0"

	// The LUN should be online
	if lunInfo.State != "online" {
		return fmt.Errorf("LUN %s is not online", lunInfo.Name)
	}

	// Use the LUN size
	volConfig.Size = lunInfo.Size

	if convert.ToBool(volConfig.LUKSEncryption) {
		newSize, err := subtractUintFromSizeString(volConfig.Size, luks.MetadataSize)
		if err != nil {
			return err
		}
		volConfig.Size = newSize
	}

	// Resolve the backend policy only for managed imports. Unmanaged imports leave autosizePolicy nil,
	// so the apply block below does not change the FlexVol.
	var autosizePolicy *api.VolumeAutosizePolicy
	if !volConfig.ImportNotManaged && d.Config.OntapAutosizePolicy != nil {
		liveSize, sizeErr := convert.ToUint64(flexvol.Size)
		if sizeErr != nil {
			return fmt.Errorf("parse imported volume %s size: %w", originalName, sizeErr)
		}
		if autosizePolicy, err = resolveOntapAutosizePolicy(
			d.Config.OntapAutosizePolicy, liveSize, liveSize,
		); err != nil {
			return err
		}
	}

	// Rename the volume or LUN if Trident will manage its lifecycle and the names are different
	if !volConfig.ImportNotManaged && !volConfig.ImportNoRename {
		if lunInfo.Name != targetPath {
			err = d.API.LunRename(ctx, lunInfo.Name, targetPath)
			if err != nil {
				Logc(ctx).WithField("path", lunInfo.Name).Errorf("Could not import volume, rename LUN failed: %v", err)
				return fmt.Errorf("LUN path %s rename failed: %v", lunInfo.Name, err)
			}
		}

		err = d.API.VolumeRename(ctx, originalName, volConfig.InternalName)
		if err != nil {
			Logc(ctx).WithField("originalName", originalName).Errorf(
				"Could not import volume, rename volume failed: %v", err)
			return fmt.Errorf("volume %s rename failed: %v", originalName, err)
		}
	}

	// autosizePolicy is nil for unmanaged imports, including when the backend has ontapAutosize set.
	if autosizePolicy != nil {
		finalName := originalName
		if !volConfig.ImportNoRename {
			finalName = volConfig.InternalName
		}
		if applyErr := applyOntapAutosizePolicy(
			ctx, d.API, finalName, flexvol.UUID, autosizePolicy,
		); applyErr != nil {
			return applyErr
		}
		volConfig.BackendVolumeID = flexvol.UUID
		saveOntapAutosizeOnVolConfig(volConfig, d.Config.OntapAutosizePolicy)
	}

	// Update volume labels if Trident will manage its lifecycle
	if !volConfig.ImportNotManaged {
		if storage.AllowPoolLabelOverwrite(storage.ProvisioningLabelTag, flexvol.Comment) {
			// Set the base label
			storagePoolTemp := ConstructPoolForLabels(d.Config.NameTemplate, d.Config.Labels)

			// Make comment field from labels
			labels, labelErr := ConstructLabelsFromConfigs(ctx, storagePoolTemp, volConfig,
				d.Config.CommonStorageDriverConfig, api.MaxNASLabelLength)
			if labelErr != nil {
				return labelErr
			}

			err = d.API.VolumeSetComment(ctx, volConfig.InternalName, originalName, flexvol.UUID, labels)
			if err != nil {
				Logc(ctx).WithField("originalName", originalName).Warnf("Modifying comment failed: %v", err)
				return fmt.Errorf("volume %s modify failed: %v", originalName, err)
			}
		}
		err = LunUnmapAllIgroups(ctx, d.GetAPI(), lunPath(volConfig.InternalName))
		if err != nil {
			Logc(ctx).WithField("LUN", lunInfo.Name).Warnf("Unmapping of igroups failed: %v", err)
			return fmt.Errorf("failed to unmap igroups for LUN %s: %v", lunInfo.Name, err)
		}
	} else {
		// Volume import is not managed by Trident
		if lunInfo.Name != targetPath {
			return fmt.Errorf("could not import volume, LUN is nammed incorrectly: %s", lunInfo.Name)
		}
	}

	if !volConfig.ImportNotManaged {
		opts := d.GetVolumeOpts(ctx, volConfig, make(map[string]sa.Request))
		skipRecoveryQueue, err := resolveSkipRecoveryQueue(d.Config.SkipRecoveryQueue, nil, opts)
		if err != nil {
			return err
		}
		volConfig.SkipRecoveryQueue = skipRecoveryQueue
	}

	return nil
}

func (d *SANStorageDriver) Rename(ctx context.Context, name, newName string) error {
	fields := LogFields{
		"Method":  "Rename",
		"Type":    "SANStorageDriver",
		"name":    name,
		"newName": newName,
	}
	Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> Rename")
	defer Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< Rename")

	err := d.API.VolumeRename(ctx, name, newName)
	if err != nil {
		Logc(ctx).WithField("name", name).Warnf("Could not rename volume: %v", err)
		return fmt.Errorf("could not rename volume %s: %v", name, err)
	}

	return nil
}

// Destroy the requested (volume,lun) storage tuple
func (d *SANStorageDriver) Destroy(ctx context.Context, volConfig *storage.VolumeConfig) (err error) {
	ctx = NewContextBuilder(ctx).WithLayer(LogLayerOntapSANDriver).BuildContext()

	name := volConfig.InternalName

	fields := LogFields{
		"Method": "Destroy",
		"Type":   "SANStorageDriver",
		"name":   name,
	}
	Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> Destroy")
	defer Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< Destroy")

	if moveInfo := volConfig.MoveInfo; moveInfo != nil && moveInfo.State.IsActive() {
		return errors.VolumeStateError(fmt.Sprintf("cannot delete volume %q while in the %q move state", volConfig.Name, moveInfo.State))
	}

	// The record of a clone create that outlived the poll must not outlive the volume.
	defer func() {
		if err == nil {
			forgetPendingClone(d.cloneJobs, name)
		}
	}()

	var (
		lunID         int
		iSCSINodeName string
	)

	defer func() {
		deleteAutomaticSnapshot(ctx, d, err, volConfig, d.API.VolumeSnapshotDelete)
	}()

	if d.Config.DriverContext == tridentconfig.ContextDocker {
		if d.Config.SANType == sa.ISCSI {
			// Get target info
			iSCSINodeName, _, err = GetISCSITargetInfo(ctx, d.API, &d.Config)
			if err != nil {
				Logc(ctx).WithField("error", err).Error("Could not get target info.")
				return err
			}

			// Get the LUN ID
			lunPath := lunPath(name)
			lunID, err = d.API.LunMapInfo(ctx, d.Config.IgroupName, lunPath)
			if err != nil {
				return fmt.Errorf("error reading LUN maps for volume %s: %v", name, err)
			}
			if lunID >= 0 {
				iscsiLunNumber, lunErr := convert.IntToInt32(lunID)
				if lunErr != nil {
					return fmt.Errorf("LUN ID %d overflows int32: %w", lunID, lunErr)
				}
				publishInfo := models.VolumePublishInfo{
					DevicePath: "",
					SANType:    sa.ISCSI,
					VolumeAccessInfo: models.VolumeAccessInfo{
						IscsiAccessInfo: models.IscsiAccessInfo{
							IscsiTargetIQN: iSCSINodeName,
							IscsiLunNumber: iscsiLunNumber,
						},
					},
				}
				drivers.RemoveSCSIDeviceByPublishInfo(ctx, &publishInfo, d.iscsi)

			}
		}
	}

	// The config may have lost the name of the automatic snapshot made for this clone, for example when the
	// create was interrupted. Read it back while the volume still exists, so it is deleted with the volume.
	recoverAutomaticSnapshot(ctx, d.API, volConfig)

	skipRecoveryQueue := false
	if skipRecoveryQueueValue, err := strconv.ParseBool(volConfig.SkipRecoveryQueue); err == nil {
		skipRecoveryQueue = skipRecoveryQueueValue
	}

	// If volume exists and this is FSx, try the FSx SDK first so that any backup mirror relationship
	// is cleaned up.  If the volume isn't found, then FSx may not know about it yet, so just try the
	// underlying ONTAP delete call.  Any race condition with FSx will be resolved on a retry.
	if d.AWSAPI != nil {
		err = destroyFSxVolume(ctx, d.AWSAPI, volConfig, &d.Config)
		if skipRecoveryQueue && (err == nil || errors.IsNotFoundError(err)) {
			purgeRecoveryQueueVolume(ctx, d.API, volConfig.InternalName)
		}
		if err == nil || !errors.IsNotFoundError(err) {
			return err
		}
	}

	// Volumes without a recorded ONTAP UUID (created before it was tracked, or on a backend that does
	// not report one) fall back to a name-based existence check so an out-of-band deletion is still
	// treated as success. Volumes with a UUID are deleted directly by UUID below, which tolerates a
	// not-yet-indexed or already-deleted volume without consulting the name index.
	if volConfig.BackendVolumeID == "" {
		volExists, volExistsErr := d.API.VolumeExists(ctx, name)
		if volExistsErr != nil {
			return fmt.Errorf("error checking for existing volume: %v", volExistsErr)
		}
		if !volExists {
			Logc(ctx).WithField("volume", name).Debug("Volume already deleted, skipping destroy.")
			return nil
		}
	}

	// If flexvol has been a snapmirror destination
	if err = d.API.SnapmirrorDeleteViaDestination(ctx, name, d.API.SVMName()); err != nil {
		if !api.IsNotFoundError(err) {
			return err
		}
	}

	// If flexvol has been a snapmirror source
	if err = d.API.SnapmirrorRelease(ctx, name, d.API.SVMName()); err != nil {
		if !api.IsNotFoundError(err) {
			return err
		}
	}

	// Delete the Flexvol & LUN, preferring delete-by-UUID so a volume ONTAP created but has not yet
	// indexed by name is still removed. The shared OntapAPI signature takes both force and
	// skipRecoveryQueue: the REST adapter collapses that to one transport flag with skipRecoveryQueue
	// semantics, while ZAPI uses the force argument directly.
	if err = destroyFlexvol(ctx, d.API, volConfig, true, skipRecoveryQueue); err != nil {
		return fmt.Errorf("error destroying volume %v: %v", name, err)
	}

	return nil
}

// Publish the volume to the host specified in publishInfo.  This method may or may not be running on the host
// where the volume will be mounted, so it should limit itself to updating access rules, initiator groups, etc.
// that require some host identity (but not locality) as well as storage controller API access.
func (d *SANStorageDriver) Publish(
	ctx context.Context, volConfig *storage.VolumeConfig, publishInfo *models.VolumePublishInfo,
) error {
	var nodeName string
	name := volConfig.InternalName

	fields := LogFields{
		"Method": "Publish",
		"Type":   "SANStorageDriver",
		"name":   name,
	}
	Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> Publish")
	defer Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< Publish")

	// Check if the volume is DP or RW and don't publish if DP
	volIsRW, err := isFlexvolRW(ctx, d.GetAPI(), name)
	if err != nil {
		return err
	}
	if !volIsRW {
		return errors.New("volume is not read-write")
	}

	lunPath := lunPath(name)
	igroupName := d.Config.IgroupName

	// Use the node specific igroup if publish enforcement is enabled and this is for CSI.
	if tridentconfig.CurrentDriverContext == tridentconfig.ContextCSI {
		if d.Config.SANType == sa.FCP {
			igroupName = getNodeSpecificFCPIgroupName(publishInfo.HostName, publishInfo.TridentUUID)
		} else {
			igroupName = getNodeSpecificIgroupName(publishInfo.HostName, publishInfo.TridentUUID)
		}
		err = ensureIGroupExists(ctx, d.GetAPI(), igroupName, d.Config.SANType)
		if err != nil {
			return err
		}
	}

	if d.Config.SANType == sa.FCP {
		// Get FCP target info.
		FCPNodeName, _, err := GetFCPTargetInfo(ctx, d.API, &d.Config)
		if err != nil {
			return err
		}

		nodeName = FCPNodeName

	} else {
		// Get iSCSI target info.
		iSCSINodeName, _, err := GetISCSITargetInfo(ctx, d.API, &d.Config)
		if err != nil {
			return err
		}

		nodeName = iSCSINodeName
	}

	err = PublishLUN(ctx, d.API, &d.Config, d.ips, publishInfo, lunPath, igroupName, nodeName, volConfig)
	if err != nil {
		return fmt.Errorf("error publishing %s driver: %v", d.Name(), err)
	}
	// Fill in the volume access fields as well.
	volConfig.AccessInfo = publishInfo.VolumeAccessInfo

	return nil
}

// Unpublish the volume from the host specified in publishInfo.  This method may or may not be running on the host
// where the volume will be mounted, so it should limit itself to updating access rules, initiator groups, etc.
// that require some host identity (but not locality) as well as storage controller API access.
func (d *SANStorageDriver) Unpublish(
	ctx context.Context, volConfig *storage.VolumeConfig, publishInfo *models.VolumePublishInfo,
) error {
	name := volConfig.InternalName
	lunMutex.Lock(lunPath(name))
	defer lunMutex.Unlock(lunPath(name))

	fields := LogFields{
		"Method": "Unpublish",
		"Type":   "SANStorageDriver",
		"name":   name,
	}
	Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> Unpublish")
	defer Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< Unpublish")

	if tridentconfig.CurrentDriverContext != tridentconfig.ContextCSI {
		return nil
	}

	// Attempt to unmap the LUN from the per-node igroup.
	var igroupName string
	if d.Config.SANType == sa.FCP {
		igroupName = getNodeSpecificFCPIgroupName(publishInfo.HostName, publishInfo.TridentUUID)
		igroupMutex.Lock(igroupName)
		defer igroupMutex.Unlock(igroupName)
		lunPath := lunPath(name)
		if err := LunUnmapIgroup(ctx, d.API, igroupName, lunPath); err != nil {
			return fmt.Errorf("error unmapping LUN %s from igroup %s; %v", lunPath, igroupName, err)
		}

		// Remove igroup from volume config's FCP access Info
		volConfig.AccessInfo.FCPIgroup = removeIgroupFromFCPIgroupList(volConfig.AccessInfo.FCPIgroup,
			igroupName)
	} else {
		igroupName = getNodeSpecificIgroupName(publishInfo.HostName, publishInfo.TridentUUID)
		igroupMutex.Lock(igroupName)
		defer igroupMutex.Unlock(igroupName)
		lunPath := lunPath(name)
		if err := LunUnmapIgroup(ctx, d.API, igroupName, lunPath); err != nil {
			return fmt.Errorf("error unmapping LUN %s from igroup %s; %v", lunPath, igroupName, err)
		}

		// Remove igroup from volume config's iscsi access Info
		volConfig.AccessInfo.IscsiIgroup = removeIgroupFromIscsiIgroupList(volConfig.AccessInfo.IscsiIgroup, igroupName)
	}

	// Remove igroup if no LUNs are mapped.
	if err := DestroyUnmappedIgroup(ctx, d.API, igroupName); err != nil {
		return fmt.Errorf("error removing empty igroup; %v", err)
	}

	return nil
}

// CanSnapshot determines whether a snapshot as specified in the provided snapshot config may be taken.
func (d *SANStorageDriver) CanSnapshot(_ context.Context, _ *storage.SnapshotConfig, _ *storage.VolumeConfig) error {
	return nil
}

// GetSnapshot gets a snapshot.  To distinguish between an API error reading the snapshot
// and a non-existent snapshot, this method may return (nil, nil).
func (d *SANStorageDriver) GetSnapshot(
	ctx context.Context, snapConfig *storage.SnapshotConfig, _ *storage.VolumeConfig,
) (*storage.Snapshot, error) {
	fields := LogFields{
		"Method":       "GetSnapshot",
		"Type":         "SANStorageDriver",
		"snapshotName": snapConfig.InternalName,
		"volumeName":   snapConfig.VolumeInternalName,
	}
	Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> GetSnapshot")
	defer Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< GetSnapshot")

	return getVolumeSnapshot(ctx, snapConfig, &d.Config, d.API, lunSizeGetterFromFlexvol(d.API.LunSize))
}

// GetSnapshots returns the list of snapshots associated with the specified volume
func (d *SANStorageDriver) GetSnapshots(ctx context.Context, volConfig *storage.VolumeConfig) (
	[]*storage.Snapshot, error,
) {
	fields := LogFields{
		"Method":     "GetSnapshots",
		"Type":       "SANStorageDriver",
		"volumeName": volConfig.InternalName,
	}
	Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> GetSnapshots")
	defer Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< GetSnapshots")

	return getVolumeSnapshotList(ctx, volConfig, &d.Config, d.API, lunSizeGetterFromFlexvol(d.API.LunSize))
}

// CreateSnapshot creates a snapshot for the given volume
func (d *SANStorageDriver) CreateSnapshot(
	ctx context.Context, snapConfig *storage.SnapshotConfig, _ *storage.VolumeConfig,
) (*storage.Snapshot, error) {
	internalSnapName := snapConfig.InternalName
	internalVolName := snapConfig.VolumeInternalName

	fields := LogFields{
		"Method":       "CreateSnapshot",
		"Type":         "SANStorageDriver",
		"snapshotName": internalSnapName,
		"sourceVolume": internalVolName,
	}
	Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> CreateSnapshot")
	defer Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< CreateSnapshot")

	return createFlexvolSnapshot(ctx, snapConfig, &d.Config, d.API, lunSizeGetterFromFlexvol(d.API.LunSize))
}

// RestoreSnapshot restores a volume (in place) from a snapshot.
func (d *SANStorageDriver) RestoreSnapshot(
	ctx context.Context, snapConfig *storage.SnapshotConfig, _ *storage.VolumeConfig,
) error {
	fields := LogFields{
		"Method":       "RestoreSnapshot",
		"Type":         "SANStorageDriver",
		"snapshotName": snapConfig.InternalName,
		"volumeName":   snapConfig.VolumeInternalName,
	}
	Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> RestoreSnapshot")
	defer Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< RestoreSnapshot")

	return RestoreSnapshot(ctx, snapConfig, &d.Config, d.API)
}

// DeleteSnapshot creates a snapshot of a volume.
func (d *SANStorageDriver) DeleteSnapshot(
	ctx context.Context, snapConfig *storage.SnapshotConfig, _ *storage.VolumeConfig,
) error {
	fields := LogFields{
		"Method":       "DeleteSnapshot",
		"Type":         "SANStorageDriver",
		"snapshotName": snapConfig.InternalName,
		"volumeName":   snapConfig.VolumeInternalName,
	}
	Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> DeleteSnapshot")
	defer Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< DeleteSnapshot")

	if err := deleteVolumeSnapshot(
		ctx, snapConfig, &d.Config, d.API, d.API.VolumeSnapshotDelete, d.API.VolumeCloneSplitStart, d.cloneSplitTimers,
	); err != nil {
		return err
	}

	Logc(ctx).WithField("snapshotName", snapConfig.InternalName).Debug("Deleted snapshot.")
	return nil
}

// SnapshotDeleteState returns the clone split timers for busy snapshot deletes.
func (d *SANStorageDriver) SnapshotDeleteState() *sync.Map {
	return d.cloneSplitTimers
}

// SetSnapshotDeleteState adopts the clone split timers of the driver this one replaces.
func (d *SANStorageDriver) SetSnapshotDeleteState(state *sync.Map) {
	d.cloneSplitTimers = state
}

// GetGroupSnapshotTarget returns a set of information about the target of a group snapshot.
// This information is used to gather information in a consistent way across storage drivers.
func (d *SANStorageDriver) GetGroupSnapshotTarget(
	ctx context.Context, volConfigs []*storage.VolumeConfig,
) (*storage.GroupSnapshotTargetInfo, error) {
	fields := LogFields{
		"Method": "GetGroupSnapshotTarget",
		"Type":   "SANStorageDriver",
	}
	Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> GetGroupSnapshotTarget")
	defer Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< GetGroupSnapshotTarget")

	return GetGroupSnapshotTarget(ctx, volConfigs, &d.Config, d.API)
}

func (d *SANStorageDriver) CreateGroupSnapshot(
	ctx context.Context, config *storage.GroupSnapshotConfig, target *storage.GroupSnapshotTargetInfo,
) error {
	fields := LogFields{
		"Method": "CreateGroupSnapshot",
		"Type":   "SANStorageDriver",
	}
	Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> CreateGroupSnapshot")
	defer Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< CreateGroupSnapshot")

	return CreateGroupSnapshot(ctx, config, target, &d.Config, d.API)
}

func (d *SANStorageDriver) ProcessGroupSnapshot(
	ctx context.Context, config *storage.GroupSnapshotConfig, volConfigs []*storage.VolumeConfig,
) ([]*storage.Snapshot, error) {
	fields := LogFields{
		"Method": "ProcessGroupSnapshot",
		"Type":   "SANStorageDriver",
	}
	Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> ProcessGroupSnapshot")
	defer Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< ProcessGroupSnapshot")

	sizeGetter := lunSizeGetterFromFlexvol(d.API.LunSize)
	return ProcessGroupSnapshot(ctx, config, volConfigs, &d.Config, d.API, sizeGetter)
}

func (d *SANStorageDriver) ConstructGroupSnapshot(
	ctx context.Context, config *storage.GroupSnapshotConfig, snapshots []*storage.Snapshot,
) (*storage.GroupSnapshot, error) {
	fields := LogFields{
		"Method": "ConstructGroupSnapshot",
		"Type":   "SANStorageDriver",
	}
	Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> ConstructGroupSnapshot")
	defer Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< ConstructGroupSnapshot")

	return ConstructGroupSnapshot(ctx, config, snapshots, &d.Config)
}

// Get tests for the existence of a volume
func (d *SANStorageDriver) Get(ctx context.Context, volConfig *storage.VolumeConfig) error {
	name := volConfig.InternalName
	fields := LogFields{"Method": "Get", "Type": "SANStorageDriver"}
	Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> Get")
	defer Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< Get")

	volExists, err := d.API.VolumeExists(ctx, name)
	if err != nil {
		return fmt.Errorf("error checking for existing volume: %v", err)
	}
	if !volExists {
		Logc(ctx).WithField("Flexvol", name).Debug("Flexvol not found.")
		return fmt.Errorf("volume %s does not exist", name)
	}

	return nil
}

// GetStorageBackendSpecs retrieves storage backend capabilities
func (d *SANStorageDriver) GetStorageBackendSpecs(_ context.Context, backend storage.Backend) error {
	return getStorageBackendSpecsCommon(backend, d.API, d.managedPool, d.physicalPools, d.virtualPools, d.BackendName())
}

// GetStorageBackendPhysicalPoolNames retrieves storage backend physical pools
func (d *SANStorageDriver) GetStorageBackendPhysicalPoolNames(context.Context) []string {
	return getStorageBackendPhysicalPoolNamesCommon(d.physicalPools)
}

// getStorageBackendPools determines any non-overlapping, discrete storage pools present on a driver's storage backend.
func (d *SANStorageDriver) getStorageBackendPools(ctx context.Context) []drivers.OntapStorageBackendPool {
	fields := LogFields{"Method": "getStorageBackendPools", "Type": "SANStorageDriver"}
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
	svmUUID := d.GetAPI().GetSVMUUID()
	backendPools := make([]drivers.OntapStorageBackendPool, 0)
	for _, pool := range allPools {
		backendPool := drivers.OntapStorageBackendPool{
			SvmUUID:   svmUUID,
			Aggregate: pool.Name(),
		}
		backendPools = append(backendPools, backendPool)
	}

	return backendPools
}

func (d *SANStorageDriver) getStoragePoolAttributes(ctx context.Context) map[string]sa.Offer {
	client := d.GetAPI()
	mirroring, _ := client.IsSVMDRCapable(ctx)
	return map[string]sa.Offer{
		sa.BackendType:      sa.NewStringOffer(d.Name()),
		sa.Snapshots:        sa.NewBoolOffer(true),
		sa.Clones:           sa.NewBoolOffer(true),
		sa.Encryption:       sa.NewBoolOffer(true),
		sa.Replication:      sa.NewBoolOffer(mirroring),
		sa.ProvisioningType: sa.NewStringOffer("thick", "thin"),
		sa.SANType:          sa.NewStringOffer(d.Config.SANType),
	}
}

func (d *SANStorageDriver) GetVolumeOpts(
	ctx context.Context, volConfig *storage.VolumeConfig, requests map[string]sa.Request,
) map[string]string {
	return getVolumeOptsCommon(ctx, volConfig, requests)
}

func (d *SANStorageDriver) GetInternalVolumeName(
	ctx context.Context, volConfig *storage.VolumeConfig, pool storage.Pool,
) string {
	return getInternalVolumeNameCommon(ctx, &d.Config, volConfig, pool)
}

func (d *SANStorageDriver) CreatePrepare(ctx context.Context, volConfig *storage.VolumeConfig, pool storage.Pool) {
	if !volConfig.ImportNotManaged && tridentconfig.CurrentDriverContext == tridentconfig.ContextCSI {
		// All new CSI ONTAP SAN volumes start with publish enforcement on, unless they're unmanaged imports
		volConfig.AccessInfo.PublishEnforcement = true
	}

	// If no pool is specified, a new pool is created and assigned a name template and label from the common configuration.
	// The process of generating a custom volume name necessitates a name template and label.
	if storage.IsStoragePoolUnset(pool) {
		pool = ConstructPoolForLabels(d.Config.NameTemplate, d.Config.Labels)
	}
	createPrepareCommon(ctx, d, volConfig, pool)
}

func (d *SANStorageDriver) CreateFollowup(ctx context.Context, volConfig *storage.VolumeConfig) error {
	fields := LogFields{
		"Method":       "CreateFollowup",
		"Type":         "SANStorageDriver",
		"name":         volConfig.Name,
		"internalName": volConfig.InternalName,
	}
	Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> CreateFollowup")
	defer Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< CreateFollowup")
	Logc(ctx).Debug("No follow-up create actions for ontap-san volume.")

	return nil
}

func (d *SANStorageDriver) GetProtocol(context.Context) tridentconfig.Protocol {
	return tridentconfig.Block
}

func (d *SANStorageDriver) StoreConfig(_ context.Context, b *storage.PersistentStorageBackendConfig) {
	config := d.Config.SmartCopy()
	drivers.SanitizeCommonStorageDriverConfig(config.CommonStorageDriverConfig)
	b.OntapConfig = config
}

func (d *SANStorageDriver) GetExternalConfig(ctx context.Context) interface{} {
	return getExternalConfig(ctx, d.Config)
}

// GetVolumeForImport queries the storage backend for all relevant info about
// a single container volume managed by this driver and returns a VolumeExternal
// representation of the volume.  For this driver, volumeID is the name of the
// Flexvol on the storage system.
func (d *SANStorageDriver) GetVolumeForImport(ctx context.Context, volumeID string) (*storage.VolumeExternal, error) {
	volumeAttrs, err := d.API.VolumeInfo(ctx, volumeID)
	if err != nil {
		return nil, err
	}

	lunPath := fmt.Sprintf("/vol/%v/*", volumeID)
	lunAttrs, err := api.WaitForLunToExist(ctx, d.API, lunPath)
	if err != nil {
		return nil, err
	}

	return d.getVolumeExternal(lunAttrs, volumeAttrs), nil
}

// GetVolumeExternalWrappers queries the storage backend for all relevant info about
// container volumes managed by this driver.  It then writes a VolumeExternal
// representation of each volume to the supplied channel, closing the channel
// when finished.
func (d *SANStorageDriver) GetVolumeExternalWrappers(ctx context.Context, channel chan *storage.VolumeExternalWrapper) {
	// Let the caller know we're done by closing the channel
	defer close(channel)

	// Get all volumes matching the storage prefix
	volumes, err := d.API.VolumeListByPrefix(ctx, *d.Config.StoragePrefix)
	if err != nil {
		channel <- &storage.VolumeExternalWrapper{Volume: nil, Error: err}
		return
	}

	// Get all LUNs named 'lun0' in volumes matching the storage prefix
	lunPathPattern := lunPath(*d.Config.StoragePrefix + "*")
	luns, err := d.API.LunList(ctx, lunPathPattern)
	if err != nil {
		channel <- &storage.VolumeExternalWrapper{Volume: nil, Error: err}
		return
	}

	// Make a map of volumes for faster correlation with LUNs
	volumeMap := make(map[string]api.Volume)
	if volumes != nil {
		for _, volumeAttrs := range volumes {
			internalName := volumeAttrs.Name
			volumeMap[internalName] = *volumeAttrs
		}
	}

	// Convert all LUNs to VolumeExternal and write them to the channel
	if luns != nil {
		for idx := range luns {
			lun := &luns[idx]
			volume, ok := volumeMap[lun.VolumeName]
			if !ok {
				Logc(ctx).WithField("path", lun.Name).Warning("Flexvol not found for LUN.")
				continue
			}

			channel <- &storage.VolumeExternalWrapper{Volume: d.getVolumeExternal(lun, &volume), Error: nil}
		}
	}
}

// getVolumeExternal is a private method that accepts info about a volume
// as returned by the storage backend and formats it as a VolumeExternal
// object.
func (d *SANStorageDriver) getVolumeExternal(
	lun *api.Lun, volume *api.Volume,
) *storage.VolumeExternal {
	internalName := volume.Name
	name := internalName
	if strings.HasPrefix(internalName, *d.Config.StoragePrefix) {
		name = internalName[len(*d.Config.StoragePrefix):]
	}

	volumeConfig := &storage.VolumeConfig{
		Version:         tridentconfig.OrchestratorAPIVersion,
		Name:            name,
		InternalName:    internalName,
		Size:            lun.Size,
		Protocol:        tridentconfig.Block,
		SnapshotPolicy:  volume.SnapshotPolicy,
		ExportPolicy:    "",
		UnixPermissions: "",
		StorageClass:    "",
		AccessMode:      tridentconfig.ReadWriteOnce,
		AccessInfo:      models.VolumeAccessInfo{},
		BlockSize:       "",
		FileSystem:      "",
	}

	pool := drivers.UnsetPool
	if len(volume.Aggregates) > 0 {
		pool = volume.Aggregates[0]
	}
	return &storage.VolumeExternal{
		Config: volumeConfig,
		Pool:   pool,
	}
}

// GetUpdateType returns a bitmap populated with updates to the driver
func (d *SANStorageDriver) GetUpdateType(_ context.Context, driverOrig storage.Driver) *roaring.Bitmap {
	bitmap := roaring.New()
	dOrig, ok := driverOrig.(*SANStorageDriver)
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

// Resize expands the volume size.
func (d *SANStorageDriver) Resize(
	ctx context.Context, volConfig *storage.VolumeConfig, requestedSizeBytes uint64,
) error {
	name := volConfig.InternalName
	fields := LogFields{
		"Method":             "Resize",
		"Type":               "SANStorageDriver",
		"name":               name,
		"requestedSizeBytes": requestedSizeBytes,
	}
	Logd(ctx, d.Config.StorageDriverName, d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> Resize")
	defer Logd(ctx, d.Config.StorageDriverName,
		d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< Resize")

	if moveInfo := volConfig.MoveInfo; moveInfo != nil && !moveInfo.State.HasMoved() {
		// Resize is not allowed at any point before we have moved the volume.
		// This protects against device size divergence between the source and target paths.
		return errors.VolumeStateError(fmt.Sprintf("cannot resize volume %q while in the %q move state", volConfig.Name, moveInfo.State))
	}

	if requestedSizeBytes > math.MaxInt64 {
		Logc(ctx).WithFields(fields).Error("Invalid volume size.")
		return errors.New("invalid volume size")
	}

	// Validation checks
	volExists, err := d.API.VolumeExists(ctx, name)
	if err != nil {
		Logc(ctx).WithFields(LogFields{
			"error": err,
			"name":  name,
		}).Error("Error checking for existing volume.")
		return fmt.Errorf("error occurred checking for existing volume")
	}
	if !volExists {
		return fmt.Errorf("volume %s does not exist", name)
	}

	currentFlexvolSize, err := d.API.VolumeSize(ctx, name)
	if err != nil {
		Logc(ctx).WithFields(LogFields{
			"error": err,
			"name":  name,
		}).Error("Error checking volume size.")
		return fmt.Errorf("error occurred when checking volume size")
	}

	currentLunSize, err := d.API.LunSize(ctx, lunPath(name))
	if err != nil {
		return fmt.Errorf("error occurred when checking lun size")
	}

	lunSizeBytes, lunSizeErr := convert.IntToUint64(currentLunSize)
	if lunSizeErr != nil {
		Logc(ctx).WithFields(fields).WithError(lunSizeErr).Error("Invalid volume size.")
		return errors.New("invalid volume size")
	}
	if requestedSizeBytes < lunSizeBytes {
		return fmt.Errorf("requested size %d is less than existing volume size %d", requestedSizeBytes, lunSizeBytes)
	}

	// Add a constant overhead for LUKS volumes to account for LUKS metadata.
	requestedSizeBytes = incrementWithLUKSMetadataIfLUKSEnabled(ctx, requestedSizeBytes, volConfig.LUKSEncryption)

	snapshotReserveInt, err := getSnapshotReserveFromOntap(ctx, name, d.API.VolumeInfo)
	if err != nil {
		Logc(ctx).WithField("name", name).Errorf("Could not get the snapshot reserve percentage for volume")
	}

	newFlexvolSize := drivers.CalculateVolumeSizeBytes(ctx, name, requestedSizeBytes, snapshotReserveInt)

	newFlexvolSize = uint64(LUNMetadataBufferMultiplier * float64(newFlexvolSize))

	requestedSizeInt64, sizeErr := convert.Uint64ToInt64(requestedSizeBytes)
	if sizeErr != nil {
		Logc(ctx).WithFields(fields).WithError(sizeErr).Error("Invalid volume size.")
		return errors.New("invalid volume size")
	}

	sameLUNSize := capacity.VolumeSizeWithinTolerance(requestedSizeInt64, int64(currentLunSize),
		tridentconfig.SANResizeDelta)

	newFlexvolSizeInt64, flexvolSizeErr := convert.Uint64ToInt64(newFlexvolSize)
	if flexvolSizeErr != nil {
		Logc(ctx).WithFields(fields).WithError(flexvolSizeErr).Error("Invalid volume size.")
		return errors.New("invalid volume size")
	}
	currentFlexvolSizeInt64, currentFlexvolErr := convert.Uint64ToInt64(currentFlexvolSize)
	if currentFlexvolErr != nil {
		Logc(ctx).WithFields(fields).WithError(currentFlexvolErr).Error("Invalid volume size.")
		return errors.New("invalid volume size")
	}

	sameFlexvolSize := capacity.VolumeSizeWithinTolerance(newFlexvolSizeInt64, currentFlexvolSizeInt64,
		tridentconfig.SANResizeDelta)

	if sameLUNSize && sameFlexvolSize {
		Logc(ctx).WithFields(LogFields{
			"requestedSize":  requestedSizeBytes,
			"currentLUNSize": currentLunSize,
			"name":           name,
			"delta":          tridentconfig.SANResizeDelta,
		}).Info("Requested size and current LUN size are within the delta and therefore considered the same size" +
			" for SAN resize operations.")
		currentLunSizeU64, lunSizeErr := convert.IntToUint64(currentLunSize)
		if lunSizeErr != nil {
			Logc(ctx).WithFields(fields).WithError(lunSizeErr).Error("Invalid volume size.")
			return errors.New("invalid volume size")
		}
		volConfig.Size = strconv.FormatUint(currentLunSizeU64, 10)
		return nil
	}

	if !sameFlexvolSize && (currentFlexvolSize > newFlexvolSize) {
		Logc(ctx).WithFields(LogFields{
			"requestedSize":      requestedSizeBytes,
			"currentFlexvolSize": currentFlexvolSize,
			"name":               name,
		}).Info("Requested size is less than current FlexVol size. FlexVol will not be resized.")
	}

	if aggrLimitsErr := checkAggregateLimitsForFlexvol(
		ctx, name, newFlexvolSize, d.Config, d.GetAPI(),
	); aggrLimitsErr != nil {
		return aggrLimitsErr
	}

	if _, _, checkVolumeSizeLimitsError := drivers.CheckVolumeSizeLimits(
		ctx, requestedSizeBytes, d.Config.CommonStorageDriverConfig,
	); checkVolumeSizeLimitsError != nil {
		return checkVolumeSizeLimitsError
	}

	// Rebuild the saved per-volume policy so resize preserves its settings and
	// floors the new maximum at the current FlexVol size.
	savedAutosizeConfig, err := ontapAutosizeFromVolConfig(volConfig)
	if err != nil {
		return err
	}
	autosizePolicy, err := resolveOntapAutosizePolicy(
		savedAutosizeConfig, newFlexvolSize, currentFlexvolSize,
	)
	if err != nil {
		return err
	}

	// Resize FlexVol
	if !sameFlexvolSize && (currentFlexvolSize < newFlexvolSize) {
		err := d.API.VolumeSetSize(ctx, name, strconv.FormatUint(newFlexvolSize, 10))
		if err != nil {
			Logc(ctx).WithField("error", err).Error("Volume resize failed.")
			return errors.New("volume resize failed")
		}
	}

	// Apply the saved autosize policy, with its maximum recalculated for the new FlexVol size.
	if err = applyOntapAutosizePolicy(
		ctx, d.API, name, volConfig.BackendVolumeID, autosizePolicy,
	); err != nil {
		return err
	}

	// Resize LUN0
	returnSize := lunSizeBytes
	if !sameLUNSize {
		returnSize, err = d.API.LunSetSize(ctx, lunPath(name), strconv.FormatUint(requestedSizeBytes, 10))
		if err != nil {
			Logc(ctx).WithField("error", err).Error("LUN resize failed.")
			return errors.New("volume resize failed")
		}
	}

	// LUKS metadata size is not reported so remove it from LUN size
	returnSize = decrementWithLUKSMetadataIfLUKSEnabled(ctx, returnSize, volConfig.LUKSEncryption)

	volConfig.Size = strconv.FormatUint(returnSize, 10)
	return nil
}

func (d *SANStorageDriver) ReconcileNodeAccess(
	ctx context.Context, nodes []*models.Node, backendUUID, tridentUUID string,
) error {
	nodeNames := make([]string, len(nodes))
	for _, n := range nodes {
		nodeNames = append(nodeNames, n.Name)
	}
	fields := LogFields{
		"Method": "ReconcileNodeAccess",
		"Type":   "SANStorageDriver",
		"Nodes":  nodeNames,
	}

	Logd(ctx, d.Config.StorageDriverName,
		d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> ReconcileNodeAccess")
	defer Logd(ctx, d.Config.StorageDriverName,
		d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< ReconcileNodeAccess")

	return reconcileSANNodeAccess(ctx, d.API, nodeNames, backendUUID, tridentUUID)
}

func (d *SANStorageDriver) ReconcileVolumeNodeAccess(
	ctx context.Context, _ *storage.VolumeConfig, _ []*models.Node,
) error {
	fields := LogFields{
		"Method": "ReconcileVolumeNodeAccess",
		"Type":   "SANStorageDriver",
	}
	Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> ReconcileVolumeNodeAccess")
	defer Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< ReconcileVolumeNodeAccess")

	return nil
}

// GetBackendState returns the reason if SVM is offline, and a flag to indicate if there is change
// in physical pools list.
func (d *SANStorageDriver) GetBackendState(ctx context.Context) (string, *roaring.Bitmap) {
	Logc(ctx).Debug(">>>> GetBackendState")
	defer Logc(ctx).Debug("<<<< GetBackendState")

	return getSVMState(ctx, d.API, d.Config.SANType, d.GetStorageBackendPhysicalPoolNames(ctx), d.Config.Aggregate)
}

// String makes SANStorageDriver satisfy the Stringer interface.
func (d SANStorageDriver) String() string {
	return convert.ToStringRedacted(&d, GetOntapDriverRedactList(), d.GetExternalConfig(context.Background()))
}

// GoString makes SANStorageDriver satisfy the GoStringer interface.
func (d *SANStorageDriver) GoString() string {
	return d.String()
}

// GetCommonConfig returns driver's CommonConfig
func (d SANStorageDriver) GetCommonConfig(context.Context) *drivers.CommonStorageDriverConfig {
	return d.Config.CommonStorageDriverConfig
}

// EstablishMirror will create a new mirror relationship between a RW and a DP volume that have not previously
// had a relationship
func (d *SANStorageDriver) EstablishMirror(
	ctx context.Context, localInternalVolumeName, remoteVolumeHandle, replicationPolicy, replicationSchedule string,
) error {
	// If replication policy in TMR is empty use the backend policy
	if replicationPolicy == "" {
		replicationPolicy = d.Config.ReplicationPolicy
	}

	// Validate replication policy, if it is invalid, use the backend policy
	isAsync, err := validateReplicationPolicy(ctx, replicationPolicy, d.API)
	if err != nil {
		Logc(ctx).Debugf("Replication policy given in TMR %s is invalid, using policy %s from backend.",
			replicationPolicy, d.Config.ReplicationPolicy)
		replicationPolicy = d.Config.ReplicationPolicy
		isAsync, err = validateReplicationPolicy(ctx, replicationPolicy, d.API)
		if err != nil {
			Logc(ctx).Debugf("Replication policy %s in backend should be valid.", replicationPolicy)
		}
	}

	// If replication policy is async type, validate the replication schedule from TMR or use backend schedule
	if isAsync {
		if replicationSchedule != "" {
			if err := validateReplicationSchedule(ctx, replicationSchedule, d.API); err != nil {
				Logc(ctx).Debugf("Replication schedule given in TMR %s is invalid, using schedule %s from backend.",
					replicationSchedule, d.Config.ReplicationSchedule)
				replicationSchedule = d.Config.ReplicationSchedule
			}
		} else {
			replicationSchedule = d.Config.ReplicationSchedule
		}
	} else {
		replicationSchedule = ""
	}

	return establishMirror(ctx, localInternalVolumeName, remoteVolumeHandle, replicationPolicy, replicationSchedule,
		d.API)
}

// ReestablishMirror will attempt to resync a mirror relationship, if and only if the relationship existed previously
func (d *SANStorageDriver) ReestablishMirror(
	ctx context.Context, localInternalVolumeName, remoteVolumeHandle, replicationPolicy, replicationSchedule string,
) error {
	// If replication policy in TMR is empty use the backend policy
	if replicationPolicy == "" {
		replicationPolicy = d.Config.ReplicationPolicy
	}

	// Validate replication policy, if it is invalid, use the backend policy
	isAsync, err := validateReplicationPolicy(ctx, replicationPolicy, d.API)
	if err != nil {
		Logc(ctx).Debugf("Replication policy given in TMR %s is invalid, using policy %s from backend.",
			replicationPolicy, d.Config.ReplicationPolicy)
		replicationPolicy = d.Config.ReplicationPolicy
		isAsync, err = validateReplicationPolicy(ctx, replicationPolicy, d.API)
		if err != nil {
			Logc(ctx).Debugf("Replication policy %s in backend should be valid.", replicationPolicy)
		}
	}

	// If replication policy is async type, validate the replication schedule from TMR or use backend schedule
	if isAsync {
		if replicationSchedule != "" {
			if err := validateReplicationSchedule(ctx, replicationSchedule, d.API); err != nil {
				Logc(ctx).Debugf("Replication schedule given in TMR %s is invalid, using schedule %s from backend.",
					replicationSchedule, d.Config.ReplicationSchedule)
				replicationSchedule = d.Config.ReplicationSchedule
			}
		} else {
			replicationSchedule = d.Config.ReplicationSchedule
		}
	} else {
		replicationSchedule = ""
	}

	return reestablishMirror(ctx, localInternalVolumeName, remoteVolumeHandle, replicationPolicy, replicationSchedule,
		d.API)
}

// PromoteMirror will break the mirror relationship and make the destination volume RW,
// optionally after a given snapshot has synced
func (d *SANStorageDriver) PromoteMirror(
	ctx context.Context, localInternalVolumeName, remoteVolumeHandle, snapshotName string,
) (bool, error) {
	return promoteMirror(ctx, localInternalVolumeName, remoteVolumeHandle, snapshotName,
		d.Config.ReplicationPolicy, d.API)
}

// GetMirrorStatus returns the current state of a mirror relationship
func (d *SANStorageDriver) GetMirrorStatus(
	ctx context.Context, localInternalVolumeName, remoteVolumeHandle string,
) (string, error) {
	return getMirrorStatus(ctx, localInternalVolumeName, remoteVolumeHandle, d.API)
}

// ReleaseMirror will release the mirror relationship data of the source volume
func (d *SANStorageDriver) ReleaseMirror(ctx context.Context, localInternalVolumeName string) error {
	return releaseMirror(ctx, localInternalVolumeName, d.API)
}

// GetReplicationDetails returns the replication policy and schedule of a mirror relationship
func (d *SANStorageDriver) GetReplicationDetails(
	ctx context.Context, localInternalVolumeName, remoteVolumeHandle string,
) (string, string, string, error) {
	return getReplicationDetails(ctx, localInternalVolumeName, remoteVolumeHandle, d.API)
}

// UpdateMirror will attempt a mirror update for the given destination volume
func (d *SANStorageDriver) UpdateMirror(ctx context.Context, localInternalVolumeName, snapshotName string) error {
	return mirrorUpdate(ctx, localInternalVolumeName, snapshotName, d.API)
}

// CheckMirrorTransferState will look at the transfer state of the mirror relationship to determine if it is failed,
// succeeded or in progress
func (d *SANStorageDriver) CheckMirrorTransferState(
	ctx context.Context, localInternalVolumeName string,
) (*time.Time, error) {
	return checkMirrorTransferState(ctx, localInternalVolumeName, d.API)
}

// GetMirrorTransferTime will return the transfer time of the mirror relationship
func (d *SANStorageDriver) GetMirrorTransferTime(
	ctx context.Context, localInternalVolumeName string,
) (*time.Time, error) {
	return getMirrorTransferTime(ctx, localInternalVolumeName, d.API)
}

func (d *SANStorageDriver) GetChapInfo(_ context.Context, _, _ string) (*models.IscsiChapInfo, error) {
	return &models.IscsiChapInfo{
		UseCHAP:              d.Config.UseCHAP,
		IscsiUsername:        d.Config.ChapUsername,
		IscsiInitiatorSecret: d.Config.ChapInitiatorSecret,
		IscsiTargetUsername:  d.Config.ChapTargetUsername,
		IscsiTargetSecret:    d.Config.ChapTargetInitiatorSecret,
	}, nil
}

// EnablePublishEnforcement prepares a volume for per-node igroup mapping allowing greater access control.
func (d *SANStorageDriver) EnablePublishEnforcement(ctx context.Context, volume *storage.Volume) error {
	return EnableSANPublishEnforcement(ctx, d.GetAPI(), volume.Config, lunPath(volume.Config.InternalName))
}

func (d *SANStorageDriver) CanEnablePublishEnforcement() bool {
	return true
}

func (d *SANStorageDriver) HealVolumePublishEnforcement(ctx context.Context, volume *storage.Volume) bool {
	return HealSANPublishEnforcement(ctx, d, volume)
}

func (d *SANStorageDriver) StageVolumeMove(
	ctx context.Context, volConfig *storage.VolumeConfig, volumeMoveInfo *models.VolumeMoveInfo,
) error {
	Logc(ctx).Debug(">>>> StageVolumeMove")
	defer Logc(ctx).Debug("<<<< StageVolumeMove")

	internalLUN := lunPath(volConfig.InternalName)
	lunMutex.Lock(internalLUN)
	defer lunMutex.Unlock(internalLUN)

	// Ensure the specified source pool is the aggregate this volume is on.
	volumeInfo, err := d.API.VolumeInfo(ctx, volConfig.InternalName)
	if err != nil {
		if api.IsVolumeReadError(err) {
			return errors.NotFoundError(fmt.Sprintf("specified volume %q not found", volConfig.InternalName))
		}
		return fmt.Errorf("failed to get volume info for %s: %v", volConfig.InternalName, err)
	}
	if volumeInfo == nil || len(volumeInfo.Aggregates) == 0 {
		return fmt.Errorf("failed to get aggregates for volume %s", volConfig.InternalName)
	}
	if len(volumeInfo.Aggregates) > 1 {
		return fmt.Errorf("volume %s is in multiple aggregates: %v",
			volConfig.InternalName, volumeInfo.Aggregates)
	}

	// Do not let a volume move proceed if the specified source pool isn't what the API reports.
	if volumeInfo.Aggregates[0] != volumeMoveInfo.SourcePool {
		return errors.InvalidInputError(fmt.Sprintf("known source pool %q is different than specified pool %q", volumeInfo.Aggregates[0], volumeMoveInfo.SourcePool))
	}

	// RWO LUNs store the igroups as a simple string. e.g. "igroup-A"
	// RWX LUNs store the igroups as a comma-delimited list. e.g. "igroup-A,igroupB,..."
	igroups := strings.Split(volConfig.AccessInfo.IscsiIgroup, ",")
	if len(igroups) == 1 && igroups[0] == "" {
		Logc(ctx).WithFields(LogFields{
			"volume": volConfig.Name,
		}).Debug("Volume has no igroups. Continuing with move.")
		return nil
	}

	// Build the initial access info before adding any nodes.
	if volumeMoveInfo.InitialAccessInfo == nil {
		volumeMoveInfo.InitialAccessInfo = volConfig.AccessInfo.DeepCopy()

		// Read the original data LIFs before adding any nodes.
		reportingNodes, err := d.API.LunMapGetReportingNodes(ctx, igroups[0], internalLUN)
		if err != nil {
			return fmt.Errorf("failed to get reporting nodes for igroup %s: %v", igroups[0], err)
		}

		// Do not let a volume move proceed if the specified source node is a reporting node.
		if !collection.ContainsString(reportingNodes, volumeMoveInfo.SourceNode) {
			return errors.InvalidInputError(fmt.Sprintf("specified source node %q is not a reporting node", volumeMoveInfo.SourceNode))
		}

		oldLIFs, err := d.API.GetSLMDataLifs(ctx, d.ips, reportingNodes)
		if err != nil {
			return fmt.Errorf("failed to get pre-move reporting node data LIFs for %s: %v", volConfig.Name, err)
		}
		if len(oldLIFs) == 0 {
			return fmt.Errorf("no reporting LIFs found for volume %s before adding target nodes", volConfig.InternalName)
		}

		// Replace the initial access info with the pre-move data LIFs.
		volumeMoveInfo.InitialAccessInfo.IscsiTargetPortal = oldLIFs[0]
		oldLIFs = oldLIFs[1:]
		volumeMoveInfo.InitialAccessInfo.IscsiPortals = oldLIFs
	}

	// Add the destination reporting node and build a list of unique LIFs using the target node and igroups.
	var wg sync.WaitGroup
	errChan := make(chan error, len(igroups))
	targetNode := volumeMoveInfo.TargetNode
	for _, igroup := range igroups {
		wg.Go(func() {
			igroupMutex.Lock(igroup)
			defer igroupMutex.Unlock(igroup)

			if err := d.API.LunMapAddReportingNode(ctx, igroup, internalLUN, targetNode); err != nil {
				Logc(ctx).WithFields(LogFields{
					"volume":     volConfig.Name,
					"igroup":     igroup,
					"lunPath":    internalLUN,
					"targetNode": targetNode,
				}).Trace("Could not add reporting node to LUN igroup mapping.")
				errChan <- fmt.Errorf("failed to add reporting node %s for LUN %s: %v", targetNode, internalLUN, err)
			}
		})
	}
	wg.Wait()
	close(errChan)

	var errs error
	for res := range errChan {
		if res != nil {
			errs = errors.Join(errs, res)
		}
	}
	if errs != nil {
		Logc(ctx).WithFields(LogFields{
			"volume":     volConfig.Name,
			"lunPath":    internalLUN,
			"targetNode": targetNode,
		}).WithError(errs).Error("Failed to add target node to LUN igroup mapping(s).")
		return fmt.Errorf("failed to add target node %s for volume %s: %v", targetNode, volConfig.Name, errs)
	}

	// Copy the initial access info.
	// This includes all original LIFs and iSCSI access info.
	volumeMoveInfo.TargetAccessInfo = volumeMoveInfo.InitialAccessInfo.DeepCopy()

	// Build a unique set of LIFs from the initial access info.
	oldLIFs := make(map[string]struct{}, len(volumeMoveInfo.InitialAccessInfo.IscsiPortals)+1)
	oldLIFs[volumeMoveInfo.InitialAccessInfo.IscsiTargetPortal] = struct{}{}
	for _, lif := range volumeMoveInfo.InitialAccessInfo.IscsiPortals {
		oldLIFs[lif] = struct{}{}
	}

	// The data LIFs may have changed now due to new reporting nodes.
	// Rediscover the updated data LIFs for the volume and discover
	// what the target access info data LIFs should be.
	reportingNodes, err := d.API.LunMapGetReportingNodes(ctx, igroups[0], internalLUN)
	if err != nil {
		return fmt.Errorf("failed to get reporting nodes for igroup %s: %v", igroups[0], err)
	}
	allLIFs, err := d.API.GetSLMDataLifs(ctx, d.ips, reportingNodes)
	if err != nil {
		return fmt.Errorf("failed to get new reporting node data LIFs for %s: %v", volConfig.Name, err)
	}
	if len(allLIFs) == 0 {
		return fmt.Errorf("no reporting LIFs found for volume %s", volConfig.InternalName)
	}

	// Find the delta between the old LIFs and the new LIFs.
	// If no delta exists, default to the LIFs we read from ONTAP.
	newLIFs := make([]string, 0, len(allLIFs))
	for _, lif := range allLIFs {
		if _, exists := oldLIFs[lif]; !exists {
			newLIFs = append(newLIFs, lif)
		}
	}
	if len(newLIFs) < 1 {
		Logc(ctx).WithFields(LogFields{
			"volume":     volConfig.Name,
			"sourceNode": volumeMoveInfo.SourceNode,
			"targetNode": targetNode,
			"sourceLIFs": oldLIFs,
			"targetLIFs": allLIFs,
		}).Info("No new reporting node data LIFs post-filtering; using all discovered LIFs as target LIFs.")
		newLIFs = allLIFs
	}

	volumeMoveInfo.TargetAccessInfo.IscsiTargetPortal = newLIFs[0]
	newLIFs = newLIFs[1:]
	volumeMoveInfo.TargetAccessInfo.IscsiPortals = newLIFs

	// The CHAP credentials may have changed from the time of attachment
	// to the time of TVM happening. Update the CHAP credentials.
	if volConfig.AccessInfo.UseCHAP {
		volumeMoveInfo.TargetAccessInfo.IscsiUsername = d.Config.ChapUsername
		volumeMoveInfo.TargetAccessInfo.IscsiInitiatorSecret = d.Config.ChapInitiatorSecret
		volumeMoveInfo.TargetAccessInfo.IscsiTargetUsername = d.Config.ChapTargetUsername
		volumeMoveInfo.TargetAccessInfo.IscsiTargetSecret = d.Config.ChapTargetInitiatorSecret
	}

	return nil
}

// MoveVolume moves a FlexVol and LUN in ONTAP.
// This function treats a nil return as a special value.
// Nil returns should be reserved for when a job is truly finished.
// All other errors are either deferred or terminal reconciliation errors.
func (d *SANStorageDriver) MoveVolume(
	ctx context.Context, volConfig *storage.VolumeConfig, volumeMoveInfo *models.VolumeMoveInfo,
) error {
	Logc(ctx).Debug(">>>> MoveVolume")
	defer Logc(ctx).Debug("<<<< MoveVolume")

	internalLUN := lunPath(volConfig.InternalName)
	lunMutex.Lock(internalLUN)
	defer lunMutex.Unlock(internalLUN)

	var moveContext VolumeMoveContext
	if volumeMoveInfo.BackendContext != nil {
		if err := json.Unmarshal(volumeMoveInfo.BackendContext, &moveContext); err != nil {
			return fmt.Errorf("failed to unmarshal move context: %v", err)
		}
	}

	defer func() {
		if rawBytes, mErr := json.Marshal(moveContext); mErr == nil {
			volumeMoveInfo.BackendContext = rawBytes
		} else {
			Logc(ctx).WithError(mErr).Warn("Failed to serialize volume move backend context.")
		}
	}()

	// First check if the jobID is already set in the VolumeMoveInfo.
	// If so, check the job status and update the volumeMoveInfo.
	if moveContext.JobID != "" {
		jobID := moveContext.JobID
		Logc(ctx).WithField("jobID", jobID).Debug("Checking existing job status.")

		job, err := d.API.JobGet(ctx, jobID)
		if err != nil {
			return fmt.Errorf("failed to get job status for jobID %s: %v", jobID, err)
		}

		// Record the start and ending timestamps for the job if they are set.
		if job.StartTime != nil {
			moveContext.JobStartTime = *job.StartTime
		}
		if job.EndTime != nil {
			moveContext.JobEndTime = *job.EndTime
		}

		switch job.State {
		case api.JobStateSuccess:
			// The volume is now moved to the target node.
			// Update the volume with the new access info.
			if volumeMoveInfo.TargetAccessInfo != nil {
				volConfig.AccessInfo = *volumeMoveInfo.TargetAccessInfo.DeepCopy()
			}
			moveContext.JobState = api.JobStateSuccess
			return nil
		case api.JobStateRunning:
			moveContext.JobState = api.JobStateRunning
			return errors.ReconcileDeferredError(fmt.Sprintf("ONTAP volume move job state: %s", api.JobStateRunning))
		case api.JobStateFailure:
			moveContext.JobState = api.JobStateFailure
			return errors.TerminalReconciliationError(fmt.Sprintf("ONTAP volume move job failed: %s", job.Message))
		}
		return errors.ReconcileDeferredError(fmt.Sprintf("Awaiting ONTAP volume move job %s completion", jobID))
	}

	jobID, err := d.API.VolumeMove(ctx, volConfig.InternalName, volumeMoveInfo.TargetPool, volumeMoveInfo.DryRun)
	if volumeMoveInfo.DryRun {
		if err != nil {
			return errors.TerminalReconciliationError(fmt.Sprintf("Dry run failed: %s", err))
		}
		Logc(ctx).WithField("jobID", jobID).Debug("Dry run successful, no volume move performed.")
		return nil
	}
	if err != nil {
		return fmt.Errorf("failed to move volume %s: %v", volConfig.InternalName, err)
	}

	// Update the volume move context.
	moveContext.JobID = jobID
	moveContext.JobState = api.JobStateRunning // Initialize to running always.
	moveContext.SVMName = d.Config.SVM
	moveContext.BackendName = d.Config.BackendName

	return errors.ReconcileDeferredError(fmt.Sprintf("ONTAP volume move job %s submitted; awaiting completion", jobID))
}

func (d *SANStorageDriver) UnstageVolumeMove(
	ctx context.Context, volConfig *storage.VolumeConfig, volumeMoveInfo *models.VolumeMoveInfo,
) error {
	Logc(ctx).Debug(">>>> UnstageVolumeMove")
	defer Logc(ctx).Debug("<<<< UnstageVolumeMove")

	internalLUN := lunPath(volConfig.InternalName)
	lunMutex.Lock(internalLUN)
	defer lunMutex.Unlock(internalLUN)

	sourceNode, targetNode := volumeMoveInfo.SourceNode, volumeMoveInfo.TargetNode
	if volumeMoveInfo.InitialAccessInfo == nil || volumeMoveInfo.TargetAccessInfo == nil {
		Logc(ctx).Warn("InitialAccessInfo or TargetAccessInfo is nil; skipping unstage.")
		return nil
	}

	oldLIFs := make([]string, 0, len(volumeMoveInfo.InitialAccessInfo.IscsiPortals)+1)
	oldLIFs = append(oldLIFs, volumeMoveInfo.InitialAccessInfo.IscsiTargetPortal)
	for _, lif := range volumeMoveInfo.InitialAccessInfo.IscsiPortals {
		oldLIFs = append(oldLIFs, lif)
	}

	newLIFs := make([]string, 0, len(volumeMoveInfo.TargetAccessInfo.IscsiPortals)+1)
	newLIFs = append(newLIFs, volumeMoveInfo.TargetAccessInfo.IscsiTargetPortal)
	for _, lif := range volumeMoveInfo.TargetAccessInfo.IscsiPortals {
		newLIFs = append(newLIFs, lif)
	}

	// Nothing to do if the old and new LIFs are equivalent.
	if collection.EqualValues(oldLIFs, newLIFs) {
		Logc(ctx).WithFields(LogFields{
			"volume":     volConfig.Name,
			"sourceNode": sourceNode,
			"targetNode": targetNode,
			"sourceLIFs": oldLIFs,
			"targetLIFs": newLIFs,
		}).Info("Initial and target LIFs are equivalent; skipping source reporting node removal.")
		return nil
	}

	// RWO LUNs store the igroups as a simple string. e.g. "igroup-A"
	// RWX LUNs store the igroups as a comma-delimited list. e.g. "igroup-A,igroupB,..."
	igroups := strings.Split(volConfig.AccessInfo.IscsiIgroup, ",")
	if len(igroups) == 1 && igroups[0] == "" {
		Logc(ctx).WithFields(LogFields{
			"volume": volConfig.Name,
		}).Debug("Volume has no igroups; skipping unstage.")
		return nil
	}

	// Unmap the source node.
	// Remove the source reporting node using the source node.
	var wg sync.WaitGroup
	errChan := make(chan error, len(igroups))
	for _, igroup := range igroups {
		wg.Go(func() {
			igroupMutex.Lock(igroup)
			defer igroupMutex.Unlock(igroup)

			if err := d.API.LunMapRemoveReportingNode(ctx, igroup, internalLUN, sourceNode); err != nil {
				if errors.IsNotFoundError(err) {
					Logc(ctx).WithFields(LogFields{
						"volume":     volConfig.Name,
						"igroup":     igroup,
						"lunPath":    internalLUN,
						"sourceNode": sourceNode,
					}).Warning("Source reporting node already removed or igroup no longer exists; skipping.")
					return
				}

				Logc(ctx).WithFields(LogFields{
					"volume":     volConfig.Name,
					"igroup":     igroup,
					"lunPath":    internalLUN,
					"sourceNode": sourceNode,
				}).WithError(err).Error("Could not remove source node from LUN igroup mapping.")
				errChan <- fmt.Errorf("failed to remove reporting node %s for LUN %s: %v", sourceNode, internalLUN, err)
			}
		})
	}
	wg.Wait()
	close(errChan)

	// Reduce the errors into a single error.
	var errs error
	for res := range errChan {
		if res != nil {
			errs = errors.Join(errs, res)
		}
	}
	if errs != nil {
		Logc(ctx).WithFields(LogFields{
			"volume":     volConfig.Name,
			"lunPath":    internalLUN,
			"sourceNode": sourceNode,
		}).Error("Failed to remove source node from LUN igroup mapping(s).")
		return errs
	}

	return nil
}
