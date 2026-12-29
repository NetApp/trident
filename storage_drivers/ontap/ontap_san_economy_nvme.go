// Copyright 2026 NetApp, Inc. All Rights Reserved.

package ontap

import (
	"context"
	"fmt"
	"math"
	"reflect"
	"strconv"
	"strings"
	"sync"

	"github.com/RoaringBitmap/roaring/v2"

	tridentconfig "github.com/netapp/trident/config"
	"github.com/netapp/trident/internal/crypto"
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
	"github.com/netapp/trident/utils/devices/luks"
	"github.com/netapp/trident/utils/errors"
	"github.com/netapp/trident/utils/models"
)

// nvmeEconomyFlexvolLocks is shared by all backends, because two backends on one SVM that have the same storage
// prefix place namespaces in the same FlexVols.
var nvmeEconomyFlexvolLocks = locks.NewGCNamedMutex()

// NVMeEconomyStorageDriver is for NVMe storage provisioning of namespaces that share FlexVols.
type NVMeEconomyStorageDriver struct {
	initialized                    bool
	Config                         drivers.OntapStorageDriverConfig
	ips                            []string
	dataLIFsPublished              bool
	backendName                    string
	API                            api.OntapAPI
	AWSAPI                         awsapi.AWSAPI
	telemetry                      *Telemetry
	flexvolNamePrefix              string
	helper                         *LUNHelper
	namespacesPerFlexvol           int
	denyNewFlexvols                bool
	maxNamespacesPerSuperSubsystem int64
	alternateNVMeSubsystemMapping  bool
	flexvolLocks                   locks.NamedLocker // Locks for FlexVol-level operations
	flexvolCreationLock            *sync.Mutex       // Global lock for FlexVol find-or-create decisions

	managedPool   storage.Pool
	physicalPools map[string]storage.Pool
	virtualPools  map[string]storage.Pool
}

// lockFlexvol locks the specified FlexVol and returns a locked wrapper
func (d *NVMeEconomyStorageDriver) lockFlexvol(name string) locks.Guard {
	return d.flexvolLocks.LockWithGuard(name)
}

// GetConfig is to get the driver's configuration.
func (d *NVMeEconomyStorageDriver) GetConfig() drivers.DriverConfig {
	return &d.Config
}

func (d *NVMeEconomyStorageDriver) GetOntapConfig() *drivers.OntapStorageDriverConfig {
	return &d.Config
}

// GetAPI returns the ONTAP API interface.
func (d *NVMeEconomyStorageDriver) GetAPI() api.OntapAPI {
	return d.API
}

// GetTelemetry returns the telemetry details of this driver.
func (d *NVMeEconomyStorageDriver) GetTelemetry() *Telemetry {
	return d.telemetry
}

// Name is for returning the name of this driver.
func (d *NVMeEconomyStorageDriver) Name() string {
	return tridentconfig.OntapSANEconomyStorageDriverName
}

// GetResizeDeltaBytes returns the size delta (bytes) below which this driver treats resize as a no-op.
func (d *NVMeEconomyStorageDriver) GetResizeDeltaBytes() int64 {
	return int64(tridentconfig.SANResizeDelta)
}

// BackendName returns the name of the backend managed by this driver instance.
func (d *NVMeEconomyStorageDriver) BackendName() string {
	if d.Config.BackendName == "" {
		// Use the old naming scheme if no name is specified. The name is pinned during
		// Initialize so that refreshing the data LIFs cannot rename the backend.
		if d.backendName != "" {
			return d.backendName
		}
		return d.generatedBackendName()
	} else {
		return d.Config.BackendName
	}
}

// generatedBackendName derives a backend name from the first known data LIF.
func (d *NVMeEconomyStorageDriver) generatedBackendName() string {
	lif0 := "noLIFs"
	if ips := d.DataLIFs(); len(ips) > 0 {
		lif0 = ips[0]
	}
	return CleanBackendName("ontapsaneco_" + lif0)
}

// DataLIFs returns the driver's current view of the backend's NVMe data LIFs.
func (d *NVMeEconomyStorageDriver) DataLIFs() []string {
	return readDataLIFCache(&d.ips)
}

// ConfirmDataLIFsPublished records that the core persisted the driver's data LIFs.
func (d *NVMeEconomyStorageDriver) ConfirmDataLIFsPublished() {
	confirmDataLIFsPublished(&d.dataLIFsPublished)
}

// refreshDataLIFs folds a freshly observed LIF set into the driver's cache, reporting whether
// anything changed.
func (d *NVMeEconomyStorageDriver) refreshDataLIFs(ctx context.Context, observed []string) bool {
	return refreshDataLIFCache(ctx, d.BackendName(), &d.ips, observed)
}

func (d *NVMeEconomyStorageDriver) FlexvolNamePrefix() string {
	return d.flexvolNamePrefix
}

// Initialize from the provided config
func (d *NVMeEconomyStorageDriver) Initialize(
	ctx context.Context, driverContext tridentconfig.DriverContext, configJSON string,
	commonConfig *drivers.CommonStorageDriverConfig, backendSecret map[string]string, backendUUID string,
) error {
	fields := LogFields{"Method": "Initialize", "Type": "NVMeEconomyStorageDriver"}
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
			return fmt.Errorf("error initializing %s driver: %w", d.Name(), err)
		}

		d.Config = *config
	}

	// Initialize AWS API if applicable.
	// Unit tests mock the API layer, so we only use the real API interface if it doesn't already exist.
	if d.AWSAPI == nil {
		d.AWSAPI, err = initializeAWSDriver(ctx, &d.Config)
		if err != nil {
			return fmt.Errorf("error initializing %s AWS driver; %w", d.Name(), err)
		}
	}

	// Initialize the ONTAP API.
	// Unit tests mock the API layer, so we only use the real API interface if it doesn't already exist.
	if d.API == nil {
		if d.API, err = InitializeOntapDriver(ctx, &d.Config); err != nil {
			return fmt.Errorf("error initializing %s driver: %w", d.Name(), err)
		}
	}

	// Load default config parameters
	if err = PopulateConfigurationDefaults(ctx, &d.Config, d.API); err != nil {
		return fmt.Errorf("could not populate configuration defaults: %w", err)
	}

	if d.maxNamespacesPerSuperSubsystem, err = parseMaxNamespacesPerSuperSubsystem(
		ctx, d.Config.MaxNamespacesPerSuperSubsystem,
	); err != nil {
		return fmt.Errorf("error initializing %s driver: %w", d.Name(), err)
	}

	if d.alternateNVMeSubsystemMapping, err = parseAlternateNVMeSubsystemMapping(
		d.Config.AlternateNVMeSubsystemMapping, d.Config.DriverContext,
	); err != nil {
		return fmt.Errorf("error initializing %s driver: %w", d.Name(), err)
	}

	d.helper = NewLUNHelper(d.Config, driverContext)

	// Check NVMe feature support
	if !d.API.SupportsFeature(ctx, api.NVMeProtocol) {
		return fmt.Errorf("error initializing %s driver: ONTAP doesn't support NVMe", d.Name())
	}

	dataLIFs, err := d.API.NetInterfaceGetDataLIFs(ctx, sa.NVMeTransport)
	if err != nil {
		return err
	}
	d.ips = dataLIFs.Up().Addresses()

	if len(d.ips) == 0 {
		return fmt.Errorf("no NVMe data LIFs found on SVM %s", d.API.SVMName())
	}
	Logc(ctx).WithField("dataLIFs", d.ips).Debug("Found NVMe LIFs.")

	// Pin the backend name now, before the reconcile loop can alter the LIF list. A driver recreated
	// for an existing backend keeps its persisted name, so its pools are named consistently with it.
	d.backendName = d.generatedBackendName()
	if name := storage.PersistedBackendName(ctx); name != "" && tridentconfig.EnableDataLIFRefresh {
		d.backendName = name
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

	// Set up internal driver state. The prefix must differ from the one used for LUNs, because the iSCSI
	// economy driver counts only LUNs and would delete a FlexVol that holds nothing but namespaces.
	d.flexvolNamePrefix = fmt.Sprintf("%s_ns_pool_%s_", artifactPrefix, *d.Config.StoragePrefix)
	d.flexvolNamePrefix = strings.Replace(d.flexvolNamePrefix, "-", "_", -1) // ONTAP disallows hyphens
	d.flexvolNamePrefix = strings.Replace(d.flexvolNamePrefix, "__", "_", -1)
	d.denyNewFlexvols, _ = strconv.ParseBool(d.Config.DenyNewVolumePools)

	// ensure namespace cap is valid
	if d.Config.LUNsPerFlexvol == "" {
		d.namespacesPerFlexvol = defaultLUNsPerFlexvol
	} else {
		errstr := "invalid config value for lunsPerFlexvol"
		if d.namespacesPerFlexvol, err = strconv.Atoi(d.Config.LUNsPerFlexvol); err != nil {
			return fmt.Errorf("%s: %w", errstr, err)
		}
		if d.namespacesPerFlexvol < minLUNsPerFlexvol {
			return fmt.Errorf(
				"%s: using %d lunsPerFlexvol (minimum is %d)", errstr, d.namespacesPerFlexvol, minLUNsPerFlexvol,
			)
		} else if d.namespacesPerFlexvol > maxLUNsPerFlexvol {
			return fmt.Errorf(
				"%s: using %d lunsPerFlexvol (maximum is %d)", errstr, d.namespacesPerFlexvol, maxLUNsPerFlexvol,
			)
		}
	}

	Logc(ctx).WithFields(
		LogFields{
			"FlexvolNamePrefix":    d.flexvolNamePrefix,
			"NamespacesPerFlexvol": d.namespacesPerFlexvol,
		},
	).Debugf("NVMe SAN Economy driver settings.")

	d.managedPool, d.physicalPools, d.virtualPools, err = InitializeStoragePoolsCommon(
		ctx, d, d.getStoragePoolAttributes(), d.BackendName(),
	)
	if err != nil {
		return fmt.Errorf("could not configure storage pools: %w", err)
	}

	if err = d.validate(ctx); err != nil {
		return fmt.Errorf("error validating %s driver: %w", d.Name(), err)
	}

	// Identify non-overlapping storage backend pools on the driver backend.
	pools, err := drivers.EncodeStorageBackendPools(ctx, commonConfig, d.getStorageBackendPools(ctx))
	if err != nil {
		return fmt.Errorf("failed to encode storage backend pools: %w", err)
	}
	d.Config.BackendPools = pools

	// Initialize FlexVol-level locks for concurrency protection
	d.flexvolLocks = nvmeEconomyFlexvolLocks
	d.flexvolCreationLock = &sync.Mutex{}

	// Set up the autosupport heartbeat
	d.telemetry = NewOntapTelemetry(ctx, d)
	d.telemetry.Telemetry = tridentconfig.OrchestratorTelemetry
	d.telemetry.TridentBackendUUID = backendUUID
	d.telemetry.Start(ctx)

	d.initialized = true
	return nil
}

// Initialized returns the state of the driver.
func (d *NVMeEconomyStorageDriver) Initialized() bool {
	return d.initialized
}

// Terminate stops the driver processes and updates the driver state to uninitialized.
func (d *NVMeEconomyStorageDriver) Terminate(ctx context.Context, _ string) {
	fields := LogFields{"Method": "Terminate", "Type": "NVMeEconomyStorageDriver"}
	Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> Terminate")
	defer Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< Terminate")

	if d.telemetry != nil {
		d.telemetry.Stop()
	}

	d.API.Terminate()
	d.initialized = false
}

// Validate the driver configuration and execution environment
func (d *NVMeEconomyStorageDriver) validate(ctx context.Context) error {
	fields := LogFields{"Method": "validate", "Type": "NVMeEconomyStorageDriver"}
	Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> validate")
	defer Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< validate")

	if err := ValidateSANDriver(ctx, &d.Config, d.DataLIFs(), nil); err != nil {
		return fmt.Errorf("driver validation failed: %w", err)
	}

	if err := ValidateStoragePrefixEconomy(*d.Config.StoragePrefix); err != nil {
		return err
	}

	if err := ValidateStoragePools(ctx, d.managedPool, d.physicalPools, d.virtualPools, d, 0); err != nil {
		return fmt.Errorf("storage pool validation failed: %w", err)
	}

	// A QoS policy cannot be set on a namespace in a FlexVol, and setting it on the FlexVol would make
	// unrelated volumes share it.
	pools := make([]storage.Pool, 0, len(d.physicalPools)+len(d.virtualPools)+1)
	if d.managedPool != nil {
		pools = append(pools, d.managedPool)
	}
	for _, pool := range d.physicalPools {
		pools = append(pools, pool)
	}
	for _, pool := range d.virtualPools {
		pools = append(pools, pool)
	}
	for _, pool := range pools {
		if pool.InternalAttributes()[QosPolicy] != "" || pool.InternalAttributes()[AdaptiveQosPolicy] != "" {
			return fmt.Errorf("storage pool validation failed: qosPolicy and adaptiveQosPolicy are not supported "+
				"by driver %s with sanType %s in pool %s", d.Name(), sa.NVMe, pool.Name())
		}
	}

	return nil
}

// Create a volume+namespace with the specified options
func (d *NVMeEconomyStorageDriver) Create(
	ctx context.Context, volConfig *storage.VolumeConfig, storagePool storage.Pool, volAttributes map[string]sa.Request,
) error {
	name := volConfig.InternalName
	fields := LogFields{
		"Method": "Create",
		"Type":   "NVMeEconomyStorageDriver",
		"name":   name,
		"attrs":  volAttributes,
	}
	Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> Create")
	defer Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< Create")

	// Record the backend autosize policy (mode, grow threshold, maximum size) in the volume config,
	// matching the policy applied to the namespace's bucket FlexVol.
	saveOntapAutosizeOnVolConfig(volConfig, d.Config.OntapAutosizePolicy)

	// An earlier attempt may have left a namespace behind. It is reconciled below, once the attributes of this
	// request are known.
	existingNamespace, err := d.findNamespace(ctx, name, volConfig.InternalID)
	if err != nil {
		return fmt.Errorf("error checking for existing volume: %w", err)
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
		return fmt.Errorf("could not convert volume size %s: %w", volConfig.Size, err)
	}
	sizeBytes, err := convert.ToUint64(requestedSize)
	if err != nil {
		return fmt.Errorf("%v is an invalid volume size: %w", volConfig.Size, err)
	}
	sizeBytes = GetVolumeSize(sizeBytes, storagePool.InternalAttributes()[Size])

	if err = checkNamespaceName(name); err != nil {
		return err
	}

	// Get options
	opts := d.GetVolumeOpts(ctx, volConfig, volAttributes)

	// ONTAP has no QoS policy at the namespace layer, and one on the Flexvol would affect every volume in it.
	if opts["qosPolicy"] != "" || opts["adaptiveQosPolicy"] != "" {
		return errors.UnsupportedError("QoS policies are not supported for NVMe volumes by backend type " + d.Name())
	}

	// Get Flexvol options with default fallback values
	// see also: ontap_common.go#PopulateConfigurationDefaults
	var (
		spaceReserve    = collection.GetV(opts, "spaceReserve", storagePool.InternalAttributes()[SpaceReserve])
		snapshotPolicy  = collection.GetV(opts, "snapshotPolicy", storagePool.InternalAttributes()[SnapshotPolicy])
		snapshotReserve = collection.GetV(opts, "snapshotReserve", storagePool.InternalAttributes()[SnapshotReserve])
		unixPermissions = collection.GetV(opts, "unixPermissions", storagePool.InternalAttributes()[UnixPermissions])
		exportPolicy    = collection.GetV(opts, "exportPolicy", storagePool.InternalAttributes()[ExportPolicy])
		securityStyle   = collection.GetV(opts, "securityStyle", storagePool.InternalAttributes()[SecurityStyle])
		encryption      = collection.GetV(opts, "encryption", storagePool.InternalAttributes()[Encryption])
		tieringPolicy   = collection.GetV(opts, "tieringPolicy", storagePool.InternalAttributes()[TieringPolicy])
		formatOptions   = collection.GetV(opts, "formatOptions", storagePool.InternalAttributes()[FormatOptions])
		luksEncryption  = storagePool.InternalAttributes()[LUKSEncryption]
	)

	// Add a constant overhead for LUKS volumes to account for LUKS metadata. This overhead is
	// part of the namespace but is not reported to the orchestrator.
	reportedSize := sizeBytes
	sizeBytes = incrementWithLUKSMetadataIfLUKSEnabled(ctx, sizeBytes, luksEncryption)

	if _, _, checkVolumeSizeLimitsError := drivers.CheckVolumeSizeLimits(
		ctx, sizeBytes, d.Config.CommonStorageDriverConfig,
	); checkVolumeSizeLimitsError != nil {
		return checkVolumeSizeLimitsError
	}

	snapshotReserveInt, err := GetSnapshotReserve(snapshotPolicy, snapshotReserve)
	if err != nil {
		return fmt.Errorf("invalid value for snapshotReserve: %w", err)
	}

	enableEncryption, configEncryption, err := GetEncryptionValue(encryption)
	if err != nil {
		return fmt.Errorf("invalid boolean value for encryption: %w", err)
	}

	// Check for a supported file system type
	fstype, err := drivers.CheckSupportedFilesystem(
		ctx, collection.GetV(opts, "fstype|fileSystemType", storagePool.InternalAttributes()[FileSystemType]), name,
	)
	if err != nil {
		return err
	}

	if tieringPolicy == "" {
		tieringPolicy = d.API.TieringPolicyValue(ctx)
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
	volConfig.LUKSEncryption = luksEncryption
	volConfig.FileSystem = fstype
	volConfig.FormatOptions = formatOptions

	// Save the fstype in the namespace comment so we know what to do in Attach
	nsComment, err := d.createNVMeNamespaceCommentString(ctx, map[string]string{
		nsAttributeFSType:    fstype,
		nsAttributeLUKS:      luksEncryption,
		nsAttributeDriverCtx: string(d.Config.DriverContext),
	}, nsMaxCommentLength)
	if err != nil {
		return err
	}

	// The namespace this request asks for. The path is filled in once a FlexVol has been chosen.
	desiredNamespace := api.NVMeNamespace{
		Size:      strconv.FormatUint(sizeBytes, 10),
		OsType:    "linux",
		BlockSize: defaultNamespaceBlockSize,
		Comment:   nsComment,
	}

	if existingNamespace != nil {
		return d.reconcileNamespaceCreateState(ctx, volConfig, existingNamespace, desiredNamespace)
	}

	createErrors := make([]error, 0)
	physicalPoolNames := make([]string, 0)

	for _, physicalPool := range physicalPools {
		aggregate := physicalPool.Name()
		physicalPoolNames = append(physicalPoolNames, aggregate)

		if aggrLimitsErr := checkAggregateLimits(
			ctx, aggregate, spaceReserve, sizeBytes, d.Config, d.GetAPI(),
		); aggrLimitsErr != nil {
			errMessage := fmt.Sprintf(
				"ONTAP-SAN-ECONOMY pool %s/%s; error: %v", storagePool.Name(), aggregate, aggrLimitsErr,
			)
			Logc(ctx).Error(errMessage)
			createErrors = append(createErrors, errors.New(errMessage))

			// Move on to the next pool
			continue
		}

		volAttrs := &api.Volume{
			Aggregates:      []string{aggregate},
			Encrypt:         enableEncryption,
			Name:            d.FlexvolNamePrefix() + "*",
			SnapshotPolicy:  snapshotPolicy,
			SpaceReserve:    spaceReserve,
			SnapshotReserve: snapshotReserveInt,
			TieringPolicy:   tieringPolicy,
		}

		// Make sure we have a Flexvol for the new namespace (with lock)
		lockedFlexvol, newVol, err := d.ensureFlexvolForNamespace(
			ctx, volAttrs, sizeBytes, opts, &d.Config, storagePool,
		)
		if err != nil {
			errMessage := fmt.Sprintf(
				"ONTAP-SAN-ECONOMY pool %s/%s; BucketVol location/creation failed %s: %v",
				storagePool.Name(), aggregate, name, err,
			)
			Logc(ctx).Error(errMessage)
			createErrors = append(createErrors, errors.New(errMessage))

			// Move on to the next pool
			continue
		}
		bucketVol := lockedFlexvol.Name()

		desiredNamespace.Name = createNamespacePath(bucketVol, name)
		err = d.createNamespace(ctx, volConfig, bucketVol, desiredNamespace, sizeBytes)
		if err != nil && newVol && !errors.IsVolumeCreateInProgressError(err) {
			// Don't leave the new Flexvol around if we just created it
			if destroyErr := d.deleteBucketIfEmpty(ctx, bucketVol, 0, nil); destroyErr != nil {
				Logc(ctx).WithField("volume", bucketVol).WithError(destroyErr).Error("Could not clean up volume.")
			} else {
				Logc(ctx).WithField("volume", name).Debugf("Cleaned up volume after namespace create error.")
			}
		}
		lockedFlexvol.Unlock()

		if err == nil || errors.IsVolumeCreateInProgressError(err) {
			// If ONTAP is still creating the namespace, trying another pool could create a second one.
			return err
		}

		errMessage := fmt.Sprintf(
			"ONTAP-SAN-ECONOMY pool %s/%s; error creating namespace %s/%s: %v",
			storagePool.Name(), aggregate, bucketVol, name, err,
		)
		Logc(ctx).Error(errMessage)
		createErrors = append(createErrors, errors.New(errMessage))
	}

	return finishAggregateCreate(storagePool, d.physicalPools, name, createErrors, physicalPoolNames)
}

// createNamespace grows the FlexVol as needed, creates the namespace in it, and records the namespace on the
// volume config. Callers must hold the FlexVol lock. A namespace that ONTAP accepted but has not made visible
// yet returns VolumeCreatingError, so the next retry reconciles it.
func (d *NVMeEconomyStorageDriver) createNamespace(
	ctx context.Context, volConfig *storage.VolumeConfig, bucketVol string, ns api.NVMeNamespace, sizeBytes uint64,
) error {
	// Grow or shrink the Flexvol as needed
	if err := d.resizeFlexvol(ctx, bucketVol, sizeBytes, true); err != nil {
		return err
	}

	if err := d.API.NVMeNamespaceCreate(ctx, ns); err != nil {
		if api.IsVolumeCreateJobExistsError(err) || errors.IsAlreadyExistsError(err) {
			volConfig.InternalID = ns.Name
			return errors.VolumeCreatingError("namespace %s is already being created: %v", ns.Name, err)
		}
		return err
	}

	newNamespace, err := api.WaitForNVMeNamespaceToExist(ctx, d.API, ns.Name, true)
	if err != nil || newNamespace == nil {
		volConfig.InternalID = ns.Name
		return errors.VolumeCreatingError("newly created namespace %s not found: %v", ns.Name, err)
	}

	return d.saveNamespaceOnVolConfig(ctx, volConfig, newNamespace)
}

// reconcileNamespaceCreateState finishes a namespace left behind by an earlier Create, growing it and restamping
// its attributes where they do not match the current request.
func (d *NVMeEconomyStorageDriver) reconcileNamespaceCreateState(
	ctx context.Context, volConfig *storage.VolumeConfig, ns *api.NVMeNamespace, desiredNamespace api.NVMeNamespace,
) error {
	fields := LogFields{
		"Method":    "reconcileNamespaceCreateState",
		"Type":      "NVMeEconomyStorageDriver",
		"namespace": ns.Name,
	}
	Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace(
		">>>> reconcileNamespaceCreateState")
	defer Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace(
		"<<<< reconcileNamespaceCreateState")

	lockedFlexvol := d.lockFlexvol(ns.VolumeName)
	defer lockedFlexvol.Unlock()

	desiredNamespace.Name = ns.Name
	existingSize, desiredSize, err := parseSizes("namespace "+ns.Name, ns.Size, desiredNamespace.Size)
	if err != nil {
		return err
	}
	if existingSize < desiredSize {
		if err = d.resizeFlexvol(ctx, ns.VolumeName, desiredSize-existingSize, true); err != nil {
			return err
		}
	}
	if err = reconcileExistingNamespace(ctx, d.API, ns, desiredNamespace); err != nil {
		return fmt.Errorf("existing namespace %s cannot be used for this volume: %w", ns.Name, err)
	}
	if existingSize < desiredSize {
		ns.Size = desiredNamespace.Size
	}

	if ns.Comment != desiredNamespace.Comment {
		if err = d.API.NVMeNamespaceSetComment(ctx, ns.Name, desiredNamespace.Comment); err != nil {
			return errors.VolumeCreatingError("error saving attributes for namespace %s: %v", ns.Name, err)
		}
	}

	if err = d.saveNamespaceOnVolConfig(ctx, volConfig, ns); err != nil {
		return err
	}

	return drivers.NewVolumeExistsError(volConfig.InternalName)
}

// saveNamespaceOnVolConfig records the identity and the usable size of the namespace on the volume config.
func (d *NVMeEconomyStorageDriver) saveNamespaceOnVolConfig(
	ctx context.Context, volConfig *storage.VolumeConfig, ns *api.NVMeNamespace,
) error {
	volConfig.InternalID = ns.Name
	volConfig.AccessInfo.NVMeNamespaceUUID = ns.UUID

	actualSize, err := getNamespaceSizeBytes(ns)
	if err != nil {
		return err
	}
	// Remove LUKS metadata size from actual size of namespace
	actualSize = decrementWithLUKSMetadataIfLUKSEnabled(ctx, actualSize, volConfig.LUKSEncryption)
	volConfig.Size = strconv.FormatUint(actualSize, 10)

	return nil
}

// Import adds an existing namespace to Trident. For this driver, originalName has the format
// <flexvol>/<namespace>. ONTAP cannot rename a namespace, so a managed import keeps the original namespace name.
func (d *NVMeEconomyStorageDriver) Import(
	ctx context.Context, volConfig *storage.VolumeConfig, originalName string,
) error {
	fields := LogFields{
		"Method":       "Import",
		"Type":         "NVMeEconomyStorageDriver",
		"originalName": originalName,
		"newName":      volConfig.InternalName,
		"notManaged":   volConfig.ImportNotManaged,
		"noRename":     volConfig.ImportNoRename,
	}
	Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> Import")
	defer Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< Import")

	pathElements := strings.Split(originalName, "/")
	if len(pathElements) != 2 {
		return fmt.Errorf("%s is not a valid import vol/namespace path", originalName)
	}
	flexvolName := pathElements[0]
	namespaceName := pathElements[1]

	// Snapshots of this driver are namespaces too, and they are told apart by name only.
	if isSnapshotNamespace(namespaceName + "_") {
		return fmt.Errorf("could not import namespace %s, its name is reserved for snapshots", originalName)
	}

	// Lock the FlexVol to prevent race conditions during import operations.
	lockedFlexvol := d.lockFlexvol(flexvolName)
	defer lockedFlexvol.Unlock()

	flexvol, err := d.API.VolumeInfo(ctx, flexvolName)
	if err != nil {
		return err
	} else if flexvol == nil {
		return errors.NotFoundError("volume %s from vol/namespace %s is not found", flexvolName, originalName)
	}

	// Validate the volume is what it should be.
	if flexvol.AccessType != "" && flexvol.AccessType != "rw" {
		Logc(ctx).WithField("originalName", flexvolName).Error("Could not import volume, type is not rw.")
		return fmt.Errorf("volume %s type is %s, expects rw", flexvolName, flexvol.AccessType)
	}

	// Set the volume to LUKS if backend has LUKS set to true as default.
	if volConfig.LUKSEncryption == "" {
		volConfig.LUKSEncryption = d.Config.LUKSEncryption
	}

	// Set the filesystem type to backend's, if it hasn't been set via annotation
	// in the provided pvc during import.
	if volConfig.FileSystem == "" {
		volConfig.FileSystem = d.Config.FileSystemType
	}

	nsInfo, err := api.WaitForNVMeNamespaceToExist(ctx, d.API, createNamespacePath(flexvolName, namespaceName), true)
	if err != nil {
		return err
	} else if nsInfo == nil {
		return errors.NotFoundError("namespace %s not found", originalName)
	}

	// Lock the namespace until import is done.
	namespaceMutex.Lock(nsInfo.UUID)
	defer namespaceMutex.Unlock(nsInfo.UUID)

	// The namespace should be online
	if nsInfo.State != "online" {
		return fmt.Errorf("namespace %s is not online", nsInfo.Name)
	}

	// The namespace should not be mapped to any subsystem
	mappedSubsystems, err := d.API.NVMeGetSubsystemsForNamespace(ctx, nsInfo.UUID)
	if err != nil {
		return err
	} else if len(mappedSubsystems) > 0 {
		return fmt.Errorf("namespace %s is mapped to a subsystem", nsInfo.Name)
	}

	// Use the namespace size. If the import is a LUKS encrypted volume, then remove the LUKS metadata overhead
	// from the reported size on the volConfig.
	volConfig.Size = nsInfo.Size
	if convert.ToBool(volConfig.LUKSEncryption) {
		newSize, err := subtractUintFromSizeString(volConfig.Size, luks.MetadataSize)
		if err != nil {
			return err
		}
		volConfig.Size = newSize
	}

	hasPrefix := strings.HasPrefix(flexvolName, d.FlexvolNamePrefix())
	if (volConfig.ImportNotManaged || volConfig.ImportNoRename) && !hasPrefix {
		// Reject import if the Flexvol is not following naming conventions.
		return fmt.Errorf("could not import volume/namespace, volume is named incorrectly: %s, expected pattern: %s*",
			flexvolName, d.FlexvolNamePrefix())
	}

	if !volConfig.ImportNotManaged {
		var autosizePolicy *api.VolumeAutosizePolicy
		if d.Config.OntapAutosizePolicy != nil {
			liveSize, sizeErr := convert.ToUint64(flexvol.Size)
			if sizeErr != nil {
				return fmt.Errorf("parse imported volume %s size: %w", flexvolName, sizeErr)
			}
			if autosizePolicy, err = d.resolveBucketAutosizePolicy(ctx, liveSize, liveSize); err != nil {
				return err
			}
		}

		// Rename Flexvol if it does not follow naming convention
		if !hasPrefix {
			newFlexvolName := d.FlexvolNamePrefix() + crypto.RandomString(10)
			if err = d.API.VolumeRename(ctx, flexvolName, newFlexvolName); err != nil {
				Logc(ctx).WithFields(LogFields{
					"originalName": flexvolName,
					"newName":      newFlexvolName,
				}).WithError(err).Debug("Could not import volume, rename Flexvol failed.")
				return fmt.Errorf("volume %s rename failed: %w", flexvolName, err)
			}
			flexvolName = newFlexvolName
		}

		if autosizePolicy != nil {
			if err = applyOntapAutosizePolicy(
				ctx, d.API, flexvolName, flexvol.UUID, autosizePolicy,
			); err != nil {
				return err
			}
			saveOntapAutosizeOnVolConfig(volConfig, d.Config.OntapAutosizePolicy)
		}
	}

	volConfig.InternalName = namespaceName
	volConfig.InternalID = createNamespacePath(flexvolName, namespaceName)
	volConfig.AccessInfo.NVMeNamespaceUUID = nsInfo.UUID

	return nil
}

// Rename changes the volume name.
func (d *NVMeEconomyStorageDriver) Rename(ctx context.Context, name, newName string) error {
	fields := LogFields{
		"Method":  "Rename",
		"Type":    "NVMeEconomyStorageDriver",
		"name":    name,
		"newName": newName,
	}
	Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> Rename")
	defer Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< Rename")

	return errors.UnsupportedError(fmt.Sprintf("renaming volumes is not supported by backend type %s", d.Name()))
}

// Destroy the namespace. The FlexVol is deleted only if nothing is left in it.
func (d *NVMeEconomyStorageDriver) Destroy(ctx context.Context, volConfig *storage.VolumeConfig) error {
	name := volConfig.InternalName

	fields := LogFields{
		"Method": "Destroy",
		"Type":   "NVMeEconomyStorageDriver",
		"Name":   name,
	}
	Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> Destroy")
	defer Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< Destroy")

	// Generic user-facing message
	deleteError := errors.New("volume deletion failed")

	ns, err := d.findNamespace(ctx, name, volConfig.InternalID)
	if err != nil {
		Logc(ctx).WithError(err).Errorf("Error checking for existing namespace %s.", name)
		return err
	}
	if ns == nil {
		Logc(ctx).Warnf("Namespace %s does not exist", name)
		// An earlier attempt may have deleted the namespace but not the FlexVol that it left empty.
		if bucketVol, _, err := parseEconomyNamespacePath(volConfig.InternalID); err == nil {
			return d.deleteLeftoverBucket(ctx, bucketVol)
		}
		return nil
	}
	bucketVol := ns.VolumeName

	// Before deleting the namespace, delete all of its snapshots
	// Note: DeleteSnapshot acquires its own FlexVol lock, so we don't hold the lock here
	if err = d.deleteAllSnapshots(ctx, volConfig); err != nil {
		Logc(ctx).WithError(err).Error("Error deleting snapshots.")
		return deleteError
	}

	// Remove a per-namespace subsystem left behind by a failed or skipped unpublish.
	if err = cleanupPerNamespaceSubsystem(
		ctx, d.API, getNamespaceSpecificSubsystemName(name, volConfig.Name), ns.UUID,
	); err != nil {
		return err
	}

	// Lock the FlexVol to prevent race conditions during namespace deletion and FlexVol cleanup
	lockedFlexvol := d.lockFlexvol(bucketVol)
	defer lockedFlexvol.Unlock()

	// Look again now that the FlexVol is locked, because another delete may have been faster
	if ns, err = d.findNamespace(ctx, name, ns.Name); err != nil {
		Logc(ctx).WithError(err).Errorf("Error checking for existing namespace %s.", name)
		return err
	}
	if ns == nil {
		return d.deleteBucketIfEmpty(ctx, bucketVol, 0, nil)
	}

	// Capture deleted namespace size and flexvol VolumeInfo before the delete (see deleteBucketIfEmpty).
	deletedBytes, sizeErr := getNamespaceSizeBytes(ns)
	if sizeErr != nil {
		Logc(ctx).WithError(sizeErr).Warn("Could not determine deleted namespace size before destroy.")
	}
	preDeleteVol, preDeleteVolErr := d.API.VolumeInfo(ctx, bucketVol)
	if preDeleteVolErr != nil {
		Logc(ctx).WithError(preDeleteVolErr).Warn("Could not read Flexvol VolumeInfo before namespace delete.")
	}

	if err = d.unmapNamespace(ctx, ns.UUID); err != nil {
		msg := "error removing all mappings from namespace"
		Logc(ctx).WithError(err).Error(msg)
		return errors.New(msg)
	}

	if err = d.API.NVMeNamespaceDelete(ctx, ns.Name, false); err != nil {
		Logc(ctx).WithField("namespace", ns.Name).WithError(err).Error("Namespace delete failed.")
		return deleteError
	}

	// Check if a bucket volume has no more namespaces. If none left, delete the bucketVol. Else, call for resize
	return d.deleteBucketIfEmpty(ctx, bucketVol, deletedBytes, preDeleteVol)
}

// unmapNamespace removes the namespace from every subsystem it is still mapped to.
func (d *NVMeEconomyStorageDriver) unmapNamespace(ctx context.Context, nsUUID string) error {
	subsystems, err := d.API.NVMeGetSubsystemsForNamespace(ctx, nsUUID)
	if err != nil {
		return err
	}
	for _, subsystem := range subsystems {
		unlock := lockNamespaceAndSubsystem(nsUUID, subsystem.UUID)
		err = d.API.NVMeSubsystemRemoveNamespace(ctx, subsystem.UUID, nsUUID)
		unlock()
		if err != nil {
			return err
		}
	}
	return nil
}

// deleteLeftoverBucket deletes the given bucket volume if it still exists and is empty.
func (d *NVMeEconomyStorageDriver) deleteLeftoverBucket(ctx context.Context, bucketVol string) error {
	if !strings.HasPrefix(bucketVol, d.FlexvolNamePrefix()) {
		return nil
	}

	lockedFlexvol := d.lockFlexvol(bucketVol)
	defer lockedFlexvol.Unlock()

	if exists, err := d.API.VolumeExists(ctx, bucketVol); err != nil {
		return fmt.Errorf("error checking for existing volume %s: %w", bucketVol, err)
	} else if !exists {
		return nil
	}

	return d.deleteBucketIfEmpty(ctx, bucketVol, 0, nil)
}

// deleteBucketIfEmpty will check if the given bucket volume is empty, if the bucket is empty it will be deleted.
// Otherwise, it will be resized. Callers must hold the FlexVol lock before calling this method.
// deletedBytes is the size in bytes of the namespace just removed (0 if unknown).
// preDeleteVol is VolumeInfo for the flexvol before the namespace was destroyed (nil if unavailable).
func (d *NVMeEconomyStorageDriver) deleteBucketIfEmpty(
	ctx context.Context, bucketVol string, deletedBytes uint64, preDeleteVol *api.Volume,
) error {
	fields := LogFields{
		"Method":    "deleteBucketIfEmpty",
		"Type":      "NVMeEconomyStorageDriver",
		"bucketVol": bucketVol,
	}
	Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> deleteBucketIfEmpty")
	defer Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< deleteBucketIfEmpty")

	namespaces, err := d.listFlexvolNamespaces(ctx, bucketVol)
	if err != nil {
		return err
	}

	if len(namespaces) > 0 {
		// The namespace is already gone, so a FlexVol that keeps its old size must not fail the delete.
		if err = d.resizeFlexvolAfterNamespaceDelete(ctx, bucketVol, deletedBytes, preDeleteVol); err != nil {
			Logc(ctx).WithField("flexvol", bucketVol).WithError(err).Warn(
				"Could not resize Flexvol after namespace delete.")
		}
		return nil
	}

	// An imported FlexVol may also hold LUNs that this driver knows nothing about.
	luns, err := d.API.LunList(ctx, fmt.Sprintf("/vol/%s/*", bucketVol))
	if err != nil {
		return fmt.Errorf("error enumerating LUNs for volume %s: %w", bucketVol, err)
	}
	if len(luns) > 0 {
		Logc(ctx).WithField("flexvol", bucketVol).Warn("Flexvol has no namespaces but contains LUNs; not deleting it.")
		return nil
	}

	// If volume exists and this is FSx, try the FSx SDK first so that any backup mirror relationship
	// is cleaned up.  If the volume isn't found, then FSx may not know about it yet, so just try the
	// underlying ONTAP delete call.  Any race condition with FSx will be resolved on a retry.
	if d.AWSAPI != nil {
		err = destroyFSxVolume(ctx, d.AWSAPI, &storage.VolumeConfig{InternalName: bucketVol}, &d.Config)
		if err == nil || !errors.IsNotFoundError(err) {
			return err
		}
	}

	// Delete the bucketVol (lock is held by caller). It stays in the ONTAP recovery queue unless the backend says
	// otherwise.
	skipRecoveryQueue, _ := strconv.ParseBool(d.Config.SkipRecoveryQueue)
	if err = d.API.VolumeDestroy(ctx, bucketVol, true, skipRecoveryQueue); err != nil {
		return fmt.Errorf("error destroying volume %s: %w", bucketVol, err)
	}
	return nil
}

// resizeFlexvolAfterNamespaceDelete adjusts hosting flexvol size after a namespace was removed. A flexvol whose
// autosize mode is grow gives back exactly the space of the deleted namespace, if both sizes are known.
// Otherwise the flexvol is set to the optimal size for the remaining namespaces.
func (d *NVMeEconomyStorageDriver) resizeFlexvolAfterNamespaceDelete(
	ctx context.Context, flexvol string, deletedBytes uint64, preDeleteVol *api.Volume,
) error {
	if !isAutosizeOnlyGrow(preDeleteVol) || deletedBytes == 0 {
		return d.resizeFlexvol(ctx, flexvol, 0, false)
	}
	flexvolBytesBeforeDelete, err := flexvolSizeBytesFromVolume(preDeleteVol)
	if err != nil {
		return fmt.Errorf("could not read Flexvol size before namespace delete: %w", err)
	}
	return applyFlexvolSizeAfterLUNDelete(
		ctx, d.API, flexvol, flexvolBytesBeforeDelete, addNamespaceMetadataBuffer(deletedBytes),
	)
}

// Get tests for the existence of a volume
func (d *NVMeEconomyStorageDriver) Get(ctx context.Context, volConfig *storage.VolumeConfig) error {
	name := volConfig.InternalName
	fields := LogFields{"Method": "Get", "Type": "NVMeEconomyStorageDriver"}
	Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> Get")
	defer Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< Get")

	ns, err := d.findNamespace(ctx, name, volConfig.InternalID)
	if err != nil {
		return fmt.Errorf("error checking for existing namespace %s: %w", name, err)
	}
	if ns == nil {
		Logc(ctx).WithField("namespace", name).Debug("Namespace not found.")
		return errors.NotFoundError("volume %s not found", name)
	}

	Logc(ctx).WithFields(LogFields{"namespace": name, "bucketVol": ns.VolumeName}).Debug("Volume found.")

	return nil
}

// ensureFlexvolForNamespace accepts a set of Flexvol characteristics and either finds one to contain a new
// namespace or it creates a new Flexvol with the needed attributes.
//
// IMPORTANT: This method returns a locked FlexVol. The caller MUST call Unlock() on the returned object after
// completing the operation, and MUST NOT call this method again while holding it. The lock order is
// flexvolCreationLock, then FlexVol lock.
func (d *NVMeEconomyStorageDriver) ensureFlexvolForNamespace(
	ctx context.Context, volAttrs *api.Volume, sizeBytes uint64, opts map[string]string,
	config *drivers.OntapStorageDriverConfig, storagePool storage.Pool,
) (locks.Guard, bool, error) {
	shouldLimitFlexvolSize, flexvolSizeLimit, checkFlexvolSizeLimitsError := CheckVolumePoolSizeLimits(
		ctx, sizeBytes, config)
	if checkFlexvolSizeLimitsError != nil {
		return nil, false, checkFlexvolSizeLimitsError
	}

	// Check if a suitable Flexvol already exists
	lockedFlexvol, err := d.findFlexvolForNamespace(ctx, volAttrs, sizeBytes, shouldLimitFlexvolSize, flexvolSizeLimit)
	if err != nil {
		return nil, false, fmt.Errorf("error finding Flexvol for namespace: %w", err)
	}
	if lockedFlexvol != nil {
		return lockedFlexvol, false, nil
	}

	// No suitable FlexVol found, so one must be created. Serialize only the creation, to prevent concurrent
	// requests from each creating a FlexVol.
	d.flexvolCreationLock.Lock()
	defer d.flexvolCreationLock.Unlock()

	// Double-check: another goroutine may have created a FlexVol while we waited for the lock
	lockedFlexvol, err = d.findFlexvolForNamespace(ctx, volAttrs, sizeBytes, shouldLimitFlexvolSize, flexvolSizeLimit)
	if err != nil {
		return nil, false, fmt.Errorf("error finding Flexvol for namespace: %w", err)
	}
	if lockedFlexvol != nil {
		return lockedFlexvol, false, nil
	}

	// If we can't create a new Flexvol, fail
	if d.denyNewFlexvols {
		return nil, false, errors.New("new Flexvol creation not permitted")
	}

	// Lock the new FlexVol before it exists, so that no other request can place a namespace in it before this
	// one does. A failed create may then delete the FlexVol safely.
	lockedFlexvol = d.lockFlexvol(d.FlexvolNamePrefix() + crypto.RandomString(10))
	if err = d.createFlexvolForNamespace(ctx, lockedFlexvol.Name(), volAttrs, opts, storagePool); err != nil {
		lockedFlexvol.Unlock()
		return nil, false, fmt.Errorf("error creating Flexvol for namespace: %w", err)
	}

	return lockedFlexvol, true, nil
}

// createFlexvolForNamespace creates a new Flexvol matching the specified attributes for
// the purpose of containing namespaces supplied as container volumes by this driver.
func (d *NVMeEconomyStorageDriver) createFlexvolForNamespace(
	ctx context.Context, flexvol string, volumeAttributes *api.Volume, opts map[string]string, storagePool storage.Pool,
) error {
	var (
		size            = "1g"
		unixPermissions = collection.GetV(opts, "unixPermissions", storagePool.InternalAttributes()[UnixPermissions])
		exportPolicy    = collection.GetV(opts, "exportPolicy", storagePool.InternalAttributes()[ExportPolicy])
		securityStyle   = collection.GetV(opts, "securityStyle", storagePool.InternalAttributes()[SecurityStyle])
	)

	Logc(ctx).WithFields(
		LogFields{
			"name":            flexvol,
			"aggregate":       volumeAttributes.Aggregates[0],
			"size":            size,
			"spaceReserve":    volumeAttributes.SpaceReserve,
			"snapshotPolicy":  volumeAttributes.SnapshotPolicy,
			"snapshotReserve": volumeAttributes.SnapshotReserve,
			"unixPermissions": unixPermissions,
			"exportPolicy":    exportPolicy,
			"securityStyle":   securityStyle,
			"encryption":      convert.ToPrintableBoolPtr(volumeAttributes.Encrypt),
		},
	).Debug("Creating Flexvol for namespaces.")

	// Create the flexvol. The economy driver packs many namespaces into a shared flexvol whose lifecycle is
	// not one-to-one with a volConfig, so the reported UUID is not recorded here.
	if _, err := createFlexvol(
		ctx, d.API, api.Volume{
			Aggregates:      []string{volumeAttributes.Aggregates[0]},
			Encrypt:         volumeAttributes.Encrypt,
			ExportPolicy:    exportPolicy,
			Name:            flexvol,
			SecurityStyle:   securityStyle,
			Size:            size,
			SnapshotPolicy:  volumeAttributes.SnapshotPolicy,
			SnapshotReserve: volumeAttributes.SnapshotReserve,
			SpaceReserve:    volumeAttributes.SpaceReserve,
			TieringPolicy:   volumeAttributes.TieringPolicy,
			UnixPermissions: unixPermissions,
		}); err != nil {
		return fmt.Errorf("error creating volume: %w", err)
	}

	return nil
}

// findFlexvolForNamespace returns a locked FlexVol (from the set of existing Flexvols) that
// matches the specified Flexvol attributes and does not already contain more
// than the maximum configured number of namespaces. No matching Flexvols is not
// considered an error.
//
// IMPORTANT: This method acquires a lock on the FlexVol before checking its capacity
// and namespace count to prevent TOCTOU races. If a suitable FlexVol is found, it is returned
// with the lock held, and the caller MUST call Unlock(). If no FlexVol is found, nil is returned.
func (d *NVMeEconomyStorageDriver) findFlexvolForNamespace(
	ctx context.Context, volumeAttributes *api.Volume, sizeBytes uint64, shouldLimitFlexvolSize bool,
	flexvolSizeLimit uint64,
) (locks.Guard, error) {
	// Get all volumes matching the specified attributes
	volumes, err := d.API.VolumeListByAttrs(ctx, volumeAttributes)
	if err != nil {
		return nil, fmt.Errorf("error listing volumes; %w", err)
	}

	if len(volumes) == 0 {
		return nil, nil
	}

	// Count without locks first, so that requests don't wait for each other just to find that a FlexVol is full
	namespaceCounts, err := d.countNamespacesByFlexvol(ctx)
	if err != nil {
		return nil, err
	}

	// Shuffle the candidate FlexVols to distribute load and avoid thundering herd
	for i := len(volumes) - 1; i > 0; i-- {
		j := crypto.RandomNumber(i + 1)
		volumes[i], volumes[j] = volumes[j], volumes[i]
	}

	for _, volume := range volumes {
		volName := volume.Name

		if namespaceCounts[volName] >= d.namespacesPerFlexvol {
			continue
		}

		// Lock this FlexVol before checking capacity/namespace count
		lockedFlexvol := d.lockFlexvol(volName)

		// A delete that held the lock may have removed the FlexVol together with its last namespace
		if exists, err := d.API.VolumeExists(ctx, volName); err != nil {
			lockedFlexvol.Unlock()
			return nil, fmt.Errorf("error checking for existing volume %s: %w", volName, err)
		} else if !exists {
			lockedFlexvol.Unlock()
			continue
		}

		// Check if flexvol is over the size limit (with proposed new namespace)
		if shouldLimitFlexvolSize {
			sizeWithRequest, _, err := d.getOptimalSizeForFlexvol(ctx, volName, sizeBytes)
			if err != nil {
				Logc(ctx).WithError(err).Errorf("Error checking size for existing Flexvol %s", volName)
				lockedFlexvol.Unlock()
				continue
			}
			if sizeWithRequest > flexvolSizeLimit {
				Logc(ctx).Debugf("Flexvol size for %v is over the limit of %v", volName, flexvolSizeLimit)
				lockedFlexvol.Unlock()
				continue
			}
		}

		// Check namespace count
		namespaces, err := d.listFlexvolNamespaces(ctx, volName)
		if err != nil {
			lockedFlexvol.Unlock()
			return nil, err
		}

		count := 0
		for _, ns := range namespaces {
			if !isSnapshotNamespace(ns.Name) {
				count++
			}
		}

		// Found a suitable FlexVol - return with lock held
		if count < d.namespacesPerFlexvol {
			Logc(ctx).WithFields(LogFields{
				"flexvol":        volName,
				"namespaceCount": count,
				"maxNamespaces":  d.namespacesPerFlexvol,
			}).Debug("Selected FlexVol for new namespace (lock held).")
			return lockedFlexvol, nil
		}

		// This FlexVol is full, unlock and try next
		lockedFlexvol.Unlock()
	}

	// No suitable FlexVol found (no lock held)
	return nil, nil
}

// countNamespacesByFlexvol returns how many volumes each FlexVol of this backend holds, not counting snapshots. No lock
// is held, so a count may be out of date and must be checked again once the FlexVol is locked.
func (d *NVMeEconomyStorageDriver) countNamespacesByFlexvol(ctx context.Context) (map[string]int, error) {
	namespaces, err := d.listFlexvolNamespaces(ctx, d.FlexvolNamePrefix()+"*")
	if err != nil {
		return nil, err
	}

	counts := make(map[string]int)
	for _, ns := range namespaces {
		if !isSnapshotNamespace(ns.Name) {
			counts[ns.VolumeName]++
		}
	}
	return counts, nil
}

func (d *NVMeEconomyStorageDriver) listFlexvolNamespaces(
	ctx context.Context, flexvol string,
) (api.NVMeNamespaces, error) {
	namespaces, err := d.API.NVMeNamespaceList(ctx, namespaceWildcardPath(flexvol))
	if err != nil {
		return nil, fmt.Errorf("error enumerating namespaces for volume %s: %w", flexvol, err)
	}
	return namespaces, nil
}

// getOptimalSizeForFlexvol sums up all the namespace sizes on a Flexvol and adds the size of
// the new namespace being added as well as the current Flexvol snapshot reserve.  This value may be used
// to grow the Flexvol as new namespaces are being added. ONTAP decides whether a namespace is space reserved,
// so the Flexvol also gets the metadata buffer that ontap-san adds.
func (d *NVMeEconomyStorageDriver) getOptimalSizeForFlexvol(
	ctx context.Context, flexvol string, newNamespaceSizeBytes uint64,
) (uint64, *api.Volume, error) {
	volAttrs, err := d.API.VolumeInfo(ctx, flexvol)
	if err != nil {
		return 0, nil, err
	}

	namespaces, err := d.listFlexvolNamespaces(ctx, flexvol)
	if err != nil {
		return 0, nil, err
	}
	var totalNamespaceBytes uint64
	for _, ns := range namespaces {
		size, err := getNamespaceSizeBytes(ns)
		if err != nil {
			return 0, nil, err
		}
		totalNamespaceBytes += size
	}

	flexvolSizeBytes := calculateFlexvolEconomySizeBytes(
		ctx, flexvol, volAttrs, addNamespaceMetadataBuffer(newNamespaceSizeBytes),
		addNamespaceMetadataBuffer(totalNamespaceBytes),
	)

	return flexvolSizeBytes, volAttrs, nil
}

// addNamespaceMetadataBuffer adds extra 10% to account for namespace metadata.
func addNamespaceMetadataBuffer(sizeBytes uint64) uint64 {
	return uint64(LUNMetadataBufferMultiplier * float64(sizeBytes))
}

// getNamespaceSizeBytes returns the size of the namespace
func getNamespaceSizeBytes(ns *api.NVMeNamespace) (uint64, error) {
	size, err := convert.ToUint64(ns.Size)
	if err != nil {
		return 0, fmt.Errorf("invalid size %q for namespace %s: %w", ns.Size, ns.Name, err)
	}
	if size == 0 {
		return 0, fmt.Errorf("invalid size for namespace %s: size is zero", ns.Name)
	}
	return size, nil
}

// isSnapshotNamespace returns true if the namespace name or path belongs to a snapshot of another namespace.
func isSnapshotNamespace(name string) bool {
	return strings.Contains(name[strings.LastIndex(name, "/")+1:], snapshotNameSeparator)
}

// checkNamespaceName returns an error if the name is too long, or if a volume with this name could not be told apart
// from a snapshot of another volume.
func checkNamespaceName(name string) error {
	if len(name) > maxLunNameLength {
		return fmt.Errorf("volume %s name exceeds the limit of %d characters", name, maxLunNameLength)
	}
	if isSnapshotNamespace(name + "_") {
		return fmt.Errorf("volume name %s is reserved for snapshots", name)
	}
	return nil
}

// parseEconomyNamespacePath returns the bucket volume and namespace names in a path of the form
// /vol/<bucketVol>/<namespace>.
func parseEconomyNamespacePath(path string) (bucketVol, namespace string, err error) {
	elements := strings.Split(path, "/")
	if len(elements) != 4 || elements[0] != "" || elements[1] != "vol" || elements[2] == "" || elements[3] == "" {
		return "", "", fmt.Errorf("%s is not a valid namespace path", path)
	}
	return elements[2], elements[3], nil
}

// findNamespace returns the namespace with the given name, or nil if it does not exist. This should be called with
// the actual namespace name, i.e. the internal volume name or snapshot namespace name. If internalID is set, only
// the FlexVol named in it is searched. Otherwise, all FlexVols of this driver are searched.
func (d *NVMeEconomyStorageDriver) findNamespace(
	ctx context.Context, name, internalID string,
) (*api.NVMeNamespace, error) {
	// Before this driver existed, sanType nvme was ignored and such backends created LUNs. Fail instead of
	// reporting such a volume as missing, because a delete would then leave its LUN behind.
	if LUNInternalIDRegex.MatchString(internalID) {
		return nil, fmt.Errorf("volume %s is a LUN and cannot be managed by a backend with sanType %s", name, sa.NVMe)
	}

	flexvol := d.FlexvolNamePrefix() + "*"
	if bucketVol, _, err := parseEconomyNamespacePath(internalID); err == nil {
		flexvol = bucketVol
	}
	nsPath := createNamespacePath(flexvol, name)

	Logc(ctx).WithField("path", nsPath).Debug("Checking if namespace exists.")

	namespaces, err := d.API.NVMeNamespaceList(ctx, nsPath)
	if err != nil {
		return nil, err
	}

	for _, ns := range namespaces {
		if d.helper.GetInternalVolumeNameFromPath(ns.Name) == name {
			Logc(ctx).WithField("flexvol", ns.VolumeName).Debug("Found namespace.")
			return ns, nil
		}
	}

	return nil, nil
}

// GetStorageBackendSpecs retrieves storage backend capabilities
func (d *NVMeEconomyStorageDriver) GetStorageBackendSpecs(_ context.Context, backend storage.Backend) error {
	return getStorageBackendSpecsCommon(backend, d.API, d.managedPool, d.physicalPools, d.virtualPools, d.BackendName())
}

// GetStorageBackendPhysicalPoolNames retrieves storage backend physical pools
func (d *NVMeEconomyStorageDriver) GetStorageBackendPhysicalPoolNames(context.Context) []string {
	return getStorageBackendPhysicalPoolNamesCommon(d.physicalPools)
}

// getStorageBackendPools determines any non-overlapping, discrete storage pools present on a driver's storage backend.
func (d *NVMeEconomyStorageDriver) getStorageBackendPools(
	ctx context.Context,
) []drivers.OntapEconomyStorageBackendPool {
	fields := LogFields{"Method": "getStorageBackendPools", "Type": "NVMeEconomyStorageDriver"}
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

// getStoragePoolAttributes returns the map for storage pool attributes.
func (d *NVMeEconomyStorageDriver) getStoragePoolAttributes() map[string]sa.Offer {
	return map[string]sa.Offer{
		sa.BackendType:      sa.NewStringOffer(d.Name()),
		sa.Snapshots:        sa.NewBoolOffer(true),
		sa.Clones:           sa.NewBoolOffer(true),
		sa.Encryption:       sa.NewBoolOffer(true),
		sa.Replication:      sa.NewBoolOffer(false),
		sa.ProvisioningType: sa.NewStringOffer("thick", "thin"),
		sa.SANType:          sa.NewStringOffer(d.Config.SANType),
	}
}

// GetVolumeOpts populates the volume properties required in volume create.
func (d *NVMeEconomyStorageDriver) GetVolumeOpts(
	ctx context.Context, volConfig *storage.VolumeConfig, requests map[string]sa.Request,
) map[string]string {
	return getVolumeOptsCommon(ctx, volConfig, requests)
}

// GetInternalVolumeName returns ONTAP specific volume name.
func (d *NVMeEconomyStorageDriver) GetInternalVolumeName(
	ctx context.Context, volConfig *storage.VolumeConfig, pool storage.Pool,
) string {
	return getInternalVolumeNameCommon(ctx, &d.Config, volConfig, pool)
}

// CreatePrepare sets appropriate config/attributes values before calling volume create.
func (d *NVMeEconomyStorageDriver) CreatePrepare(
	ctx context.Context, volConfig *storage.VolumeConfig, pool storage.Pool,
) {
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

// CreateFollowup sets up additional attributes once a volume is created.
func (d *NVMeEconomyStorageDriver) CreateFollowup(ctx context.Context, volConfig *storage.VolumeConfig) error {
	fields := LogFields{
		"Method":       "CreateFollowup",
		"Type":         "NVMeEconomyStorageDriver",
		"name":         volConfig.Name,
		"internalName": volConfig.InternalName,
	}
	Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> CreateFollowup")
	defer Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< CreateFollowup")
	Logc(ctx).Debug("No follow-up create actions for ontap-san-economy NVMe volume.")

	return nil
}

// GetProtocol returns the protocol type for this driver.
func (d *NVMeEconomyStorageDriver) GetProtocol(context.Context) tridentconfig.Protocol {
	return tridentconfig.Block
}

// StoreConfig saves the driver configuration to persistent store.
func (d *NVMeEconomyStorageDriver) StoreConfig(_ context.Context, b *storage.PersistentStorageBackendConfig) {
	drivers.SanitizeCommonStorageDriverConfig(d.Config.CommonStorageDriverConfig)
	b.OntapConfig = &d.Config
}

// GetExternalConfig returns the driver configuration attributes exposed to the user.
func (d *NVMeEconomyStorageDriver) GetExternalConfig(ctx context.Context) interface{} {
	return getExternalConfig(ctx, d.Config)
}

// GetVolumeForImport queries the storage backend for all relevant info about
// a single container volume managed by this driver and returns a VolumeExternal
// representation of the volume.  For this driver, volumeID is the path of the
// namespace on the storage system in the format <flexvol>/<namespace>.
func (d *NVMeEconomyStorageDriver) GetVolumeForImport(
	ctx context.Context, volumeID string,
) (*storage.VolumeExternal, error) {
	pathElements := strings.Split(volumeID, "/")
	if len(pathElements) != 2 {
		return nil, fmt.Errorf("%s is not a valid import vol/namespace path", volumeID)
	}

	volumeAttrs, err := d.API.VolumeInfo(ctx, pathElements[0])
	if err != nil {
		return nil, err
	}

	ns, err := api.WaitForNVMeNamespaceToExist(
		ctx, d.API, createNamespacePath(pathElements[0], pathElements[1]), true)
	if err != nil {
		return nil, err
	} else if ns == nil {
		return nil, errors.NotFoundError("namespace %s not found", volumeID)
	}

	return d.getVolumeExternal(ns, volumeAttrs), nil
}

// GetVolumeExternalWrappers queries the storage backend for all relevant info about
// container volumes managed by this driver.  It then writes a VolumeExternal
// representation of each volume to the supplied channel, closing the channel
// when finished.
func (d *NVMeEconomyStorageDriver) GetVolumeExternalWrappers(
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

	// Get all namespaces in volumes matching the storage prefix
	namespaces, err := d.API.NVMeNamespaceList(ctx, namespaceWildcardPath(d.FlexvolNamePrefix()+"*"))
	if err != nil {
		channel <- &storage.VolumeExternalWrapper{Volume: nil, Error: err}
		return
	}

	// Make a map of volumes for faster correlation with namespaces
	volumeMap := make(map[string]*api.Volume)
	for _, volume := range volumes {
		volumeMap[volume.Name] = volume
	}

	// Convert all namespaces to VolumeExternal and write them to the channel
	for _, ns := range namespaces {
		volume, ok := volumeMap[ns.VolumeName]
		if !ok {
			Logc(ctx).WithField("path", ns.Name).Warning("Flexvol not found for namespace.")
			continue
		}

		// Skip over namespaces which are snapshots of other namespaces
		if isSnapshotNamespace(ns.Name) {
			Logc(ctx).WithField("path", ns.Name).Debug("Skipping namespace snapshot.")
			continue
		}

		channel <- &storage.VolumeExternalWrapper{Volume: d.getVolumeExternal(ns, volume), Error: nil}
	}
}

// getVolumeExternal is a private method that accepts info about a volume
// as returned by the storage backend and formats it as a VolumeExternal
// object.
func (d *NVMeEconomyStorageDriver) getVolumeExternal(
	ns *api.NVMeNamespace, volume *api.Volume,
) *storage.VolumeExternal {
	internalName := d.helper.GetInternalVolumeNameFromPath(ns.Name)

	volumeConfig := &storage.VolumeConfig{
		Version:         tridentconfig.OrchestratorAPIVersion,
		Name:            strings.TrimPrefix(internalName, *d.Config.StoragePrefix),
		InternalName:    internalName,
		InternalID:      ns.Name,
		Size:            ns.Size,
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
	volumeConfig.AccessInfo.NVMeNamespaceUUID = ns.UUID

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
func (d *NVMeEconomyStorageDriver) GetUpdateType(_ context.Context, driverOrig storage.Driver) *roaring.Bitmap {
	bitmap := roaring.New()
	dOrig, ok := driverOrig.(*NVMeEconomyStorageDriver)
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

	return bitmap
}

// Resize expands the namespace and the FlexVol that contains it.
func (d *NVMeEconomyStorageDriver) Resize(
	ctx context.Context, volConfig *storage.VolumeConfig, sizeBytes uint64,
) error {
	name := volConfig.InternalName
	fields := LogFields{
		"Method":    "Resize",
		"Type":      "NVMeEconomyStorageDriver",
		"name":      name,
		"sizeBytes": sizeBytes,
	}
	Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> Resize")
	defer Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< Resize")

	if sizeBytes > math.MaxInt64-luks.MetadataSize {
		Logc(ctx).WithFields(fields).Error("Invalid volume size.")
		return errors.New("invalid volume size")
	}

	// Add a constant overhead for LUKS volumes to account for LUKS metadata. This overhead is
	// part of the namespace but is not reported to the orchestrator.
	sizeBytes = incrementWithLUKSMetadataIfLUKSEnabled(ctx, sizeBytes, volConfig.LUKSEncryption)

	// Generic user-facing message
	resizeError := errors.New("storage driver failed to resize the volume")

	ns, err := d.findNamespace(ctx, name, volConfig.InternalID)
	if err != nil {
		Logc(ctx).WithError(err).Errorf("Error checking for existing namespace %s.", name)
		return resizeError
	}
	if ns == nil {
		return errors.NotFoundError("namespace %s does not exist", name)
	}
	volConfig.InternalID = ns.Name

	// Lock the FlexVol to ensure atomic resize operations
	bucketVol := ns.VolumeName
	lockedFlexvol := d.lockFlexvol(bucketVol)
	defer lockedFlexvol.Unlock()

	// Look again now that the FlexVol is locked, so that the sizes below are current
	if ns, err = d.findNamespace(ctx, name, ns.Name); err != nil {
		Logc(ctx).WithError(err).Errorf("Error checking for existing namespace %s.", name)
		return resizeError
	}
	if ns == nil {
		return errors.NotFoundError("namespace %s does not exist", name)
	}

	currentSize, err := getNamespaceSizeBytes(ns)
	if err != nil {
		Logc(ctx).WithError(err).Error("Failed to determine namespace size.")
		return resizeError
	}
	if sizeBytes < currentSize {
		return fmt.Errorf("requested size %d is less than existing volume size %d", sizeBytes, currentSize)
	}

	newSizeInt64, err := convert.Uint64ToInt64(sizeBytes)
	if err != nil {
		return fmt.Errorf("invalid volume size: %w", err)
	}
	currentSizeInt64, err := convert.Uint64ToInt64(currentSize)
	if err != nil {
		return fmt.Errorf("invalid namespace size: %w", err)
	}

	if capacity.VolumeSizeWithinTolerance(newSizeInt64, currentSizeInt64, tridentconfig.SANResizeDelta) {
		Logc(ctx).WithFields(
			LogFields{
				"requestedSize": sizeBytes,
				"currentSize":   currentSize,
				"name":          name,
				"delta":         tridentconfig.SANResizeDelta,
			},
		).Info(
			"Requested size and current namespace size are within the delta and therefore considered the same size for" +
				" SAN resize operations.",
		)
		currentSize = decrementWithLUKSMetadataIfLUKSEnabled(ctx, currentSize, volConfig.LUKSEncryption)
		volConfig.Size = strconv.FormatUint(currentSize, 10)
		return nil
	}

	flexvolSize, volAttrs, err := d.getOptimalSizeForFlexvol(ctx, bucketVol, sizeBytes-currentSize)
	if err != nil {
		Logc(ctx).WithError(err).Error("Could not calculate optimal Flexvol size.")
		return resizeError
	}

	// Enforce aggregate usage limit
	if aggrLimitsErr := checkAggregateLimitsForFlexvol(
		ctx, bucketVol, flexvolSize, d.Config, d.GetAPI(),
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
	if shouldLimitFlexvolSize && flexvolSize > flexvolSizeLimit {
		return errors.UnsupportedCapacityRangeError(fmt.Errorf(
			"requested size %d would exceed the pool size limit %d", sizeBytes, flexvolSizeLimit))
	}

	// Resize FlexVol (honorGrowMode true: do not shrink grow-mode flexvols below current size).
	effectiveBytes, err := resolveFlexvolSetSize(ctx, bucketVol, flexvolSize, volAttrs, true)
	if err != nil {
		Logc(ctx).WithError(err).Error("Volume resize failed.")
		return fmt.Errorf("volume resize failed: %w", err)
	}
	if err = d.setBucketSizeWithAutosizePolicy(ctx, bucketVol, flexvolSize, effectiveBytes, volAttrs); err != nil {
		Logc(ctx).WithError(err).Error("Volume resize failed.")
		return fmt.Errorf("volume resize failed: %w", err)
	}

	// Resize namespace
	if err = d.API.NVMeNamespaceSetSize(ctx, ns.UUID, newSizeInt64); err != nil {
		Logc(ctx).WithError(err).Error("Namespace resize failed.")
		return errors.New("volume resize failed")
	}

	// LUKS metadata is not reported to orchestrator
	sizeBytes = decrementWithLUKSMetadataIfLUKSEnabled(ctx, sizeBytes, volConfig.LUKSEncryption)
	volConfig.Size = strconv.FormatUint(sizeBytes, 10)
	saveOntapAutosizeOnVolConfig(volConfig, d.Config.OntapAutosizePolicy)

	return nil
}

// resizeFlexvol grows or shrinks the hosting flexvol toward the optimal size for sizeBytes (the
// delta added to total namespace capacity, or zero to fit current namespaces only). Callers must hold the
// FlexVol lock.
//
// honorGrowMode: when true (provision, resize, clone), respect ONTAP autosize mode grow by not
// shrinking below current size, and apply the current backend autosize policy after changing the
// FlexVol size. When false (post-delete paths), always apply the optimal target and leave autosize
// untouched.
func (d *NVMeEconomyStorageDriver) resizeFlexvol(
	ctx context.Context, flexvol string, sizeBytes uint64, honorGrowMode bool,
) error {
	flexvolSizeBytes, volAttrs, err := d.getOptimalSizeForFlexvol(ctx, flexvol, sizeBytes)
	if err != nil {
		return fmt.Errorf("could not calculate optimal Flexvol size: %w", err)
	}

	effectiveBytes, err := resolveFlexvolSetSize(ctx, flexvol, flexvolSizeBytes, volAttrs, honorGrowMode)
	if err != nil {
		return err
	}
	if honorGrowMode {
		return d.setBucketSizeWithAutosizePolicy(ctx, flexvol, flexvolSizeBytes, effectiveBytes, volAttrs)
	}
	return setFlexvolSize(ctx, d.API, flexvol, effectiveBytes, volAttrs)
}

// resolveBucketAutosizePolicy evaluates the backend autosize policy for a bucket FlexVol, limited to
// limitVolumePoolSize but never below floorBytes.
func (d *NVMeEconomyStorageDriver) resolveBucketAutosizePolicy(
	ctx context.Context, baseBytes, floorBytes uint64,
) (*api.VolumeAutosizePolicy, error) {
	autosizePolicy, err := resolveOntapAutosizePolicy(d.Config.OntapAutosizePolicy, baseBytes, floorBytes)
	if err != nil || autosizePolicy == nil {
		return autosizePolicy, err
	}
	// Query the limit without validating a requested size; this helper only caps the autosize maximum.
	shouldLimit, limitBytes, err := CheckVolumePoolSizeLimits(ctx, 0, &d.Config)
	if err != nil {
		return nil, err
	}
	if shouldLimit {
		limitOntapAutosizeMaximum(ctx, autosizePolicy, limitBytes, floorBytes)
	}
	return autosizePolicy, nil
}

// setBucketSizeWithAutosizePolicy resizes a bucket FlexVol to targetBytes and then applies the backend
// autosize policy. The maximum is derived from optimalBytes, floored at targetBytes and limited to
// limitVolumePoolSize.
func (d *NVMeEconomyStorageDriver) setBucketSizeWithAutosizePolicy(
	ctx context.Context, flexvol string, optimalBytes, targetBytes uint64, volAttrs *api.Volume,
) error {
	if d.Config.OntapAutosizePolicy == nil {
		return setFlexvolSize(ctx, d.API, flexvol, targetBytes, volAttrs)
	}
	autosizePolicy, err := d.resolveBucketAutosizePolicy(ctx, optimalBytes, targetBytes)
	if err != nil {
		return err
	}
	if err = setFlexvolSize(ctx, d.API, flexvol, targetBytes, volAttrs); err != nil {
		return err
	}
	return applyOntapAutosizePolicy(ctx, d.API, flexvol, volAttrs.UUID, autosizePolicy)
}

// ReconcileNodeAccess manages the k8s node access related changes for the driver.
func (d *NVMeEconomyStorageDriver) ReconcileNodeAccess(
	_ context.Context, _ []*models.Node, _, _ string,
) error {
	return nil
}

func (d *NVMeEconomyStorageDriver) ReconcileVolumeNodeAccess(
	ctx context.Context, _ *storage.VolumeConfig, _ []*models.Node,
) error {
	fields := LogFields{
		"Method": "ReconcileVolumeNodeAccess",
		"Type":   "NVMeEconomyStorageDriver",
	}
	Logd(ctx, d.Name(), d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> ReconcileVolumeNodeAccess")
	defer Logd(ctx, d.Name(),
		d.Config.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< ReconcileVolumeNodeAccess")

	return nil
}

// GetBackendState returns the reason if SVM is offline, and a flag to indicate if there is change
// in physical pools list.
func (d *NVMeEconomyStorageDriver) GetBackendState(ctx context.Context) (string, *roaring.Bitmap) {
	Logc(ctx).Debug(">>>> GetBackendState")
	defer Logc(ctx).Debug("<<<< GetBackendState")

	if !tridentconfig.EnableDataLIFRefresh {
		return getSVMState(ctx, d.API, sa.NVMeTransport, d.GetStorageBackendPhysicalPoolNames(ctx), d.Config.Aggregate)
	}

	reason, changeMap, dataLIFs := getSVMStateWithDataLIFs(
		ctx, d.API, sa.NVMeTransport, d.GetStorageBackendPhysicalPoolNames(ctx), d.Config.Aggregate)

	// Only refresh once the backend looks healthy. There is nothing to learn from an SVM that is
	// unreachable, stopped, or reporting all of its data LIFs down, and a degraded answer must
	// not be mistaken for a LIF change.
	if reason == "" {
		changed := d.refreshDataLIFs(ctx, dataLIFs)
		if updateDataLIFPublishPending(&d.dataLIFsPublished, changed) {
			changeMap.Add(storage.BackendStateDataAccessChange)
		}
	}
	return reason, changeMap
}

// String makes NVMeEconomyStorageDriver satisfy the Stringer interface.
// ips is copied under dataLIFMutex before ToStringRedacted walks the snapshot.
func (d *NVMeEconomyStorageDriver) String() string {
	snapshot, ips := copyDriverWithDataLIFs(d, &d.ips)
	snapshot.ips = ips
	snapshot.helper = nil
	return convert.ToStringRedacted(&snapshot, GetOntapDriverRedactList(), d.GetExternalConfig(context.Background()))
}

// GoString makes NVMeEconomyStorageDriver satisfy the GoStringer interface.
func (d *NVMeEconomyStorageDriver) GoString() string {
	return d.String()
}

// GetCommonConfig returns driver's CommonConfig
func (d *NVMeEconomyStorageDriver) GetCommonConfig(context.Context) *drivers.CommonStorageDriverConfig {
	return d.Config.CommonStorageDriverConfig
}

// EnablePublishEnforcement sets the publishEnforcement on older NVMe volumes.
func (d *NVMeEconomyStorageDriver) EnablePublishEnforcement(_ context.Context, volume *storage.Volume) error {
	volume.Config.AccessInfo.PublishEnforcement = true
	return nil
}

// CanEnablePublishEnforcement dictates if any NVMe volume will get published on a node, depending on the node state.
func (d *NVMeEconomyStorageDriver) CanEnablePublishEnforcement() bool {
	return true
}

func (d *NVMeEconomyStorageDriver) HealVolumePublishEnforcement(ctx context.Context, volume *storage.Volume) bool {
	return HealSANPublishEnforcement(ctx, d, volume)
}

// createNVMeNamespaceCommentString returns the string that needs to be stored in namespace comment field.
func (d *NVMeEconomyStorageDriver) createNVMeNamespaceCommentString(
	ctx context.Context, nsAttributeMap map[string]string, maxCommentLength int,
) (string, error) {
	return (&NVMeStorageDriver{}).createNVMeNamespaceCommentString(ctx, nsAttributeMap, maxCommentLength)
}

// ParseNVMeNamespaceCommentString returns the map of attributes that were stored in namespace comment field.
func (d *NVMeEconomyStorageDriver) ParseNVMeNamespaceCommentString(
	ctx context.Context, comment string,
) (map[string]string, error) {
	return (&NVMeStorageDriver{}).ParseNVMeNamespaceCommentString(ctx, comment)
}
