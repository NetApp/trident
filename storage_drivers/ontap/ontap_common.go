// Copyright 2026 NetApp, Inc. All Rights Reserved.

package ontap

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"html/template"
	"maps"
	"math"
	"math/rand"
	"net"
	"net/http"
	"os"
	"reflect"
	"regexp"
	"runtime/debug"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/RoaringBitmap/roaring/v2"
	"github.com/cenkalti/backoff/v4"
	"github.com/google/go-cmp/cmp"
	"github.com/google/uuid"
	"k8s.io/apimachinery/pkg/api/resource"

	tridentconfig "github.com/netapp/trident/config"
	"github.com/netapp/trident/internal/fiji"
	. "github.com/netapp/trident/logging"
	"github.com/netapp/trident/pkg/capacity"
	"github.com/netapp/trident/pkg/collection"
	"github.com/netapp/trident/pkg/convert"
	"github.com/netapp/trident/pkg/locks"
	"github.com/netapp/trident/pkg/network"
	"github.com/netapp/trident/storage"
	sa "github.com/netapp/trident/storage_attribute"
	sc "github.com/netapp/trident/storage_class"
	drivers "github.com/netapp/trident/storage_drivers"
	"github.com/netapp/trident/storage_drivers/ontap/api"
	"github.com/netapp/trident/storage_drivers/ontap/api/azgo"
	"github.com/netapp/trident/storage_drivers/ontap/api/rest/models"
	"github.com/netapp/trident/utils/devices/luks"
	"github.com/netapp/trident/utils/errors"
	"github.com/netapp/trident/utils/filesystem"
	"github.com/netapp/trident/utils/iscsi"
	tridentmodels "github.com/netapp/trident/utils/models"
	"github.com/netapp/trident/utils/version"
)

// //////////////////////////////////////////////////////////////////////////////////////////
// /             _____________________
// /            |   <<Interface>>    |
// /            |       ONTAPI       |
// /            |____________________|
// /                ^             ^
// /     Implements |             | Implements
// /   ____________________    ____________________
// /  |  ONTAPAPIREST     |   |  ONTAPAPIZAPI     |
// /  |___________________|   |___________________|
// /  | +API: RestClient  |   | +API: *Client     |
// /  |___________________|   |___________________|
// /
// //////////////////////////////////////////////////////////////////////////////////////////

// //////////////////////////////////////////////////////////////////////////////////////////
// Drivers that offer dual support are to call ONTAP REST or ZAPI's
// via abstraction layer (ONTAPI interface)
// //////////////////////////////////////////////////////////////////////////////////////////

// maxCreateLookupWait bounds how long a resumed Create waits for a LUN or namespace to appear after ONTAP
// rejected its create, which is what a duplicate create looks like when the earlier object is not visible yet.
var maxCreateLookupWait = 5 * time.Second

// maxFlexvolResumeWait bounds how long a resumed Create waits for a Flexvol or FlexGroup left behind by an
// earlier attempt to come online before reporting the volume as still being created.
var maxFlexvolResumeWait = 10 * time.Second

const (
	MinimumVolumeSizeBytes          = 20971520 // 20 MiB
	HousekeepingStartupDelay        = 10 * time.Second
	LUNMetadataBufferMultiplier     = 1.1            // 10%
	MaximumIgroupNameLength         = 96             // 96 characters is the maximum character count for ONTAP igroups.
	ADAdminUserPermission           = "full_control" // AD admin user permission
	DefaultSMBAccessControlUser     = "Everyone"     // Default SMB access control user
	DefaultSMBAccessControlUserType = "windows"      // Default SMB access control user type
	AllAggregates                   = "*"

	// Constants for internal pool attributes
	Size              = "size"
	NameTemplate      = "nameTemplate"
	Region            = "region"
	Zone              = "zone"
	Media             = "media"
	SpaceAllocation   = "spaceAllocation"
	SnapshotDir       = "snapshotDir"
	SpaceReserve      = "spaceReserve"
	SnapshotPolicy    = "snapshotPolicy"
	SnapshotReserve   = "snapshotReserve"
	UnixPermissions   = "unixPermissions"
	ExportPolicy      = "exportPolicy"
	SecurityStyle     = "securityStyle"
	BackendType       = "backendType"
	Replication       = "replication"
	Snapshots         = "snapshots"
	Clones            = "clones"
	Encryption        = "encryption"
	LUKSEncryption    = "LUKSEncryption"
	FileSystemType    = "fileSystemType"
	FormatOptions     = "formatOptions"
	ProvisioningType  = "provisioningType"
	SplitOnClone      = "splitOnClone"
	TieringPolicy     = "tieringPolicy"
	SkipRecoveryQueue = "skipRecoveryQueue"
	QosPolicy         = "qosPolicy"
	AdaptiveQosPolicy = "adaptiveQosPolicy"
	ADAdminUser       = "adAdminUser"
	Aggregates        = "aggregates"
	BalancedPlacement = "balancedPlacement"

	maxFlexGroupCloneWait = 120 * time.Second
	maxFlexvolCloneWait   = 30 * time.Second

	// maxSnapshotDeleteRetry and maxSnapshotDeleteWait should be used
	// together to balance snapshot deletion wait times and retries.
	maxSnapshotDeleteRetry = 10
	// maxSnapshotDeleteWait and maxSnapshotDeleteRetry should be used
	// together to balance snapshot deletion wait times and retries.
	maxSnapshotDeleteWait = 60 * time.Second
	getSVMStateTimeout    = 20 * time.Second
	ontapCleanupTimeout   = 60 * time.Second

	VolTypeRW  = "rw"  // read-write
	VolTypeLS  = "ls"  // load-sharing
	VolTypeDP  = "dp"  // data-protection
	VolTypeDC  = "dc"  // data-cache
	VolTypeTMP = "tmp" // temporary
)

// newCleanupContext preserves request-scoped values while giving rollback its own bounded lifetime.
func newCleanupContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), ontapCleanupTimeout)
}

// For legacy reasons, these strings mustn't change
const (
	artifactPrefixDocker     = "ndvp"
	artifactPrefixKubernetes = "trident"
	LUNAttributeFSType       = "com.netapp.ndvp.fstype"

	// Default storage pool name when aggregates are managed automatically
	managedStoragePoolName = "managed_storage_pool"
)

// StateReason, Change in these strings require change in test automation.
const (
	StateReasonSVMStopped                 = "SVM is not in 'running' state"
	StateReasonDataLIFsDown               = "No data LIFs present or all of them are 'down'"
	StateReasonSVMUnreachable             = "SVM is not reachable"
	StateReasonNoAggregates               = "SVM does not contain any aggregates."
	StateReasonMissingAggregate           = "Aggregate defined in the aggregate field of the backend config is not present in the SVM"
	StateReasonMissingFlexGroupAggregates = "Some of the aggregates defined in the flexgroupAggregateList field of the backend config are not present in the SVM"
)

var (
	volumeCharRegex          = regexp.MustCompile(`[^a-zA-Z0-9_]`)
	volumeNameRegex          = regexp.MustCompile(`\{+.*\.volume.Name[^{a-z]*\}+`)
	volumeNameStartWithRegex = regexp.MustCompile(`^[A-Za-z_].*`)
	smbShareDeleteACL        = map[string]string{DefaultSMBAccessControlUser: DefaultSMBAccessControlUserType}
	exportPolicyMutex        = locks.NewGCNamedMutex()

	// NOTE: The lock order should be lunMutex first, then igroupMutex
	lunMutex    = locks.NewGCNamedMutex()
	igroupMutex = locks.NewGCNamedMutex()

	// NOTE: The lock order should be namespaceMutex first, then subsystemMutex
	namespaceMutex = locks.NewGCNamedMutex()
	subsystemMutex = locks.NewGCNamedMutex()

	// publishedNamespaces records the namespaces this process has mapped for each host.
	publishedNamespaces = &hostNamespaces{namespaces: make(map[string]map[string]struct{})}

	duringVolCloneAfterSnapCreation1 = fiji.Register("duringVolCloneAfterSnapCreation1", "ontap_common")
	duringVolCloneAfterSnapCreation2 = fiji.Register("duringVolCloneAfterSnapCreation2", "ontap_common")
)

// svmChanged reports whether the SVM backing a driver changed across a backend update.
// A name change is sufficient. When the name is unchanged, the SVM UUIDs are compared so
// an SVM-DR failover (management LIF moves to the DR cluster, same SVM name) or a
// same-name SVM delete/recreate is still detected. UUID comparison is skipped when either
// API client is nil or either UUID is unknown, preserving behavior for drivers without a
// client, such as those constructed directly in unit tests.
func svmChanged(svmNew, svmOrig string, apiNew, apiOrig api.OntapAPI) bool {
	if svmNew != svmOrig {
		return true
	}
	if apiNew == nil || apiOrig == nil {
		return false
	}
	uuidNew, uuidOrig := apiNew.GetSVMUUID(), apiOrig.GetSVMUUID()
	return uuidNew != "" && uuidOrig != "" && uuidNew != uuidOrig
}

// CleanBackendName removes brackets and replaces colons with periods to avoid regex parsing errors.
func CleanBackendName(backendName string) string {
	backendName = strings.ReplaceAll(backendName, "[", "")
	backendName = strings.ReplaceAll(backendName, "]", "")
	return strings.ReplaceAll(backendName, ":", ".")
}

func NewOntapTelemetry(ctx context.Context, d StorageDriver) *Telemetry {
	config := d.GetOntapConfig()
	t := &Telemetry{
		Plugin:        d.Name(),
		SVM:           config.SVM,
		StoragePrefix: *config.StoragePrefix,
		Driver:        d,
		done:          make(chan struct{}),
	}

	usageHeartbeat := config.UsageHeartbeat
	heartbeatIntervalInHours := 24.0 // default to 24 hours
	if usageHeartbeat != "" {
		f, err := strconv.ParseFloat(usageHeartbeat, 64)
		if err != nil {
			Logc(ctx).WithField("interval", usageHeartbeat).Warnf("Invalid heartbeat interval. %v", err)
		} else {
			heartbeatIntervalInHours = f
		}
	}
	Logc(ctx).WithField("intervalHours", heartbeatIntervalInHours).Debug("Configured EMS heartbeat.")

	durationInHours := time.Millisecond * time.Duration(MSecPerHour*heartbeatIntervalInHours)
	if durationInHours > 0 {
		t.ticker = time.NewTicker(durationInHours)
	}
	return t
}

// newTelemetryRunContext derives the context Start's heartbeat goroutine runs with: it preserves
// the caller's logging values (request ID, workflow, etc.) via context.WithoutCancel, while
// dropping the caller's cancellation/deadline so the goroutine can outlive the call that started
// it (e.g. a bounded bootstrap context, or a REST/CRD request context that is canceled as soon as
// the handler returns). The returned CancelFunc lets Stop() interrupt an in-flight EMSHeartbeat
// call, instead of only being able to stop between ticks via t.done.
func newTelemetryRunContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithCancel(context.WithoutCancel(ctx))
}

// Start starts the flow of ASUP messages for the driver
// These messages can be viewed via filer::> event log show -severity NOTICE.
func (t *Telemetry) Start(ctx context.Context) {
	ctx, t.cancel = newTelemetryRunContext(ctx)
	tickerC := tickerChannel(t.ticker)

	go func() {
		startupDelay := time.NewTimer(HousekeepingStartupDelay)
		defer startupDelay.Stop()

		select {
		case <-startupDelay.C:
		case <-t.done:
			// Stop() ran before the first heartbeat was due, so there is nothing left to send.
			return
		}

		EMSHeartbeat(ctx, t.Driver)
		for {
			select {
			case tick := <-tickerC:
				Logc(ctx).WithFields(LogFields{
					"tick":   tick,
					"driver": t.Driver.Name(),
				}).Debug("Sending EMS heartbeat.")
				EMSHeartbeat(ctx, t.Driver)
			case <-t.done:
				Logc(ctx).WithFields(LogFields{
					"driver": t.Driver.Name(),
				}).Debugf("Shut down EMS logs for the driver.")
				return
			}
		}
	}()
}

// tickerChannel returns ticker.C, or a nil channel if ticker is nil. A nil channel is never
// selected, so callers can safely read from the result in a select without a nil-pointer
// dereference. ticker is nil when the EMS heartbeat is disabled (usageHeartbeat configured to
// <= 0 hours; see NewOntapTelemetry).
func tickerChannel(ticker *time.Ticker) <-chan time.Time {
	if ticker == nil {
		return nil
	}
	return ticker.C
}

func (t *Telemetry) Stop() {
	if t.ticker != nil {
		t.ticker.Stop()
	}
	if !t.stopped {
		// calling close on an already closed channel causes a panic, guard against that
		close(t.done)
		if t.cancel != nil {
			t.cancel() // interrupt an in-flight EMSHeartbeat call, not just future ticks
		}
		t.stopped = true
	}
}

// String makes Telemetry satisfy the Stringer interface.
func (t Telemetry) String() (out string) {
	defer func() {
		if r := recover(); r != nil {
			Log().Errorf("Panic in Telemetry#ToString; err: %v", r)
			out = "<panic>"
		}
	}()
	elements := reflect.ValueOf(&t).Elem()
	var output strings.Builder
	for i := 0; i < elements.NumField(); i++ {
		fieldName := elements.Type().Field(i).Name
		switch fieldName {
		case "Driver":
			output.WriteString(fmt.Sprintf("%v:%v", "Telemetry.Driver.Name", t.Driver.Name()))
		default:
			output.WriteString(fmt.Sprintf("%v:%v ", fieldName, elements.Field(i)))
		}
	}
	out = output.String()
	return
}

// GoString makes Telemetry satisfy the GoStringer interface.
func (t Telemetry) GoString() string {
	return t.String()
}

func deleteExportPolicy(ctx context.Context, policy string, clientAPI api.OntapAPI) error {
	err := clientAPI.ExportPolicyDestroy(ctx, policy)
	if err != nil {
		err = fmt.Errorf("error deleting export policy: %s", err.Error())
	}
	return err
}

// InitializeOntapConfig parses the ONTAP config, mixing in the specified common config.
func InitializeOntapConfig(
	ctx context.Context, driverContext tridentconfig.DriverContext, configJSON string,
	commonConfig *drivers.CommonStorageDriverConfig, backendSecret map[string]string,
) (*drivers.OntapStorageDriverConfig, error) {
	fields := LogFields{"Method": "InitializeOntapConfig", "Type": "ontap_common"}
	Logd(ctx, commonConfig.StorageDriverName,
		commonConfig.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> InitializeOntapConfig")
	defer Logd(ctx, commonConfig.StorageDriverName,
		commonConfig.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< InitializeOntapConfig")

	commonConfig.DriverContext = driverContext

	config := &drivers.OntapStorageDriverConfig{}
	config.CommonStorageDriverConfig = commonConfig

	// decode configJSON into OntapStorageDriverConfig object
	err := json.Unmarshal([]byte(configJSON), &config)
	if err != nil {
		return nil, fmt.Errorf("could not decode JSON configuration: %v", err)
	}

	if err = checkOntapAutosizeSupport(config); err != nil {
		return nil, err
	}

	// Inject secret if not empty
	if len(backendSecret) != 0 {
		err = config.InjectSecrets(backendSecret)
		if err != nil {
			return nil, fmt.Errorf("could not inject backend secret; err: %v", err)
		}
	}
	// Ensure only one authentication type is specified in the backend config
	if config.ClientPrivateKey != "" && config.Username != "" {
		return nil, fmt.Errorf("more than one authentication method (username/password and clientPrivateKey)" +
			" present in backend config; please ensure only one authentication method is provided")
	}

	if config.StorageAPITimeout != "" {
		if _, err = api.StorageAPITimeoutFromOntapConfig(config); err != nil {
			return nil, err
		}
	}

	return config, nil
}

func ensureExportPolicyExists(ctx context.Context, policyName string, clientAPI api.OntapAPI) error {
	exportPolicyMutex.Lock(policyName)
	defer exportPolicyMutex.Unlock(policyName)

	return clientAPI.ExportPolicyCreate(ctx, policyName)
}

// destroyExportPolicy destroys an export policy.
// NOTE: Caller MUST hold the exportPolicyMutex for policyName before calling this function.
// This function is idempotent - if the export policy doesn't exist, it returns success.
func destroyExportPolicy(ctx context.Context, policyName string, clientAPI api.OntapAPI) error {
	// Check if the policy exists before attempting to delete
	exists, err := clientAPI.ExportPolicyExists(ctx, policyName)
	if err != nil {
		Logc(ctx).WithField("exportPolicy", policyName).WithError(err).Error(
			"Could not check if export policy exists before deletion.")
		return err
	}
	if !exists {
		Logc(ctx).WithField("exportPolicy", policyName).Debug(
			"Export policy does not exist, nothing to delete (idempotent).")
		return nil
	}

	return clientAPI.ExportPolicyDestroy(ctx, policyName)
}

func getExportPolicyName(backendUUID string) string {
	return fmt.Sprintf("trident-%s", backendUUID)
}

func getEmptyExportPolicyName(storagePrefix string) string {
	return fmt.Sprintf("%sempty", storagePrefix)
}

// ensureNodeAccess check to see if the export policy exists and if not it will create it and force a reconcile.
// This should be used during publish to make sure access is available if the policy has somehow been deleted.
// Otherwise we should not need to reconcile, which could be expensive.
func ensureNodeAccess(
	ctx context.Context, publishInfo *tridentmodels.VolumePublishInfo, clientAPI api.OntapAPI,
	config *drivers.OntapStorageDriverConfig,
) error {
	policyName := getExportPolicyName(publishInfo.BackendUUID)
	if exists, err := clientAPI.ExportPolicyExists(ctx, policyName); err != nil {
		return err
	} else if !exists {
		Logc(ctx).WithField("exportPolicy", policyName).Debug("Export policy missing, will create it.")
		return reconcileNASNodeAccess(ctx, publishInfo.Nodes, config, clientAPI, policyName)
	}
	Logc(ctx).WithField("exportPolicy", policyName).Debug("Export policy exists.")
	return nil
}

func reconcileNASNodeAccess(
	ctx context.Context, nodes []*tridentmodels.Node, config *drivers.OntapStorageDriverConfig, clientAPI api.OntapAPI,
	policyName string,
) error {
	if !config.AutoExportPolicy {
		return nil
	}

	err := ensureExportPolicyExists(ctx, policyName, clientAPI)
	if err != nil {
		return err
	}

	desiredRules, err := getDesiredExportPolicyRules(ctx, nodes, config)
	if err != nil {
		err = fmt.Errorf("unable to determine desired export policy rules; %v", err)
		Logc(ctx).Error(err)
		return err
	}

	err = reconcileExportPolicyRules(ctx, policyName, desiredRules, clientAPI, config)
	if err != nil {
		err = fmt.Errorf("unable to reconcile export policy rules; %v", err)
		Logc(ctx).WithField("ExportPolicy", policyName).Error(err)
		return err
	}

	return nil
}

// ensureNodeAccessForPolicy check to see if export policy exists and if not it will create it.
// Add the desired rule(s) to the policy.
func ensureNodeAccessForPolicy(
	ctx context.Context, targetNode *tridentmodels.Node, clientAPI api.OntapAPI,
	config *drivers.OntapStorageDriverConfig, policyName string,
) error {
	fields := LogFields{
		"Method":        "ensureNodeAccessForPolicy",
		"Type":          "ontap_common",
		"policyName":    policyName,
		"targetNodeIPs": targetNode.IPs,
	}

	Logc(ctx).WithFields(fields).Debug(">>>> ensureNodeAccessForPolicy")
	defer Logc(ctx).WithFields(fields).Debug("<<<< ensureNodeAccessForPolicy")

	exportPolicyMutex.Lock(policyName)
	defer exportPolicyMutex.Unlock(policyName)

	if exists, err := clientAPI.ExportPolicyExists(ctx, policyName); err != nil {
		return err
	} else if !exists {
		Logc(ctx).WithField("exportPolicy", policyName).Debug("Export policy missing, will create it.")

		if err = clientAPI.ExportPolicyCreate(ctx, policyName); err != nil {
			return err
		}
	}

	desiredRules, err := network.FilterIPs(ctx, targetNode.IPs, config.AutoExportCIDRs)
	if err != nil {
		err = fmt.Errorf("unable to determine desired export policy rules; %v", err)
		Logc(ctx).Error(err)
		return err
	}
	Logc(ctx).WithField("desiredRules", desiredRules).Debug("Desired export policy rules.")

	// first grab all existing rules
	existingRules, err := clientAPI.ExportRuleList(ctx, policyName)
	if err != nil {
		// Could not list rules, just log it, no action required.
		Logc(ctx).WithField("error", err).Debug("Export policy rules could not be listed.")
	}
	Logc(ctx).WithField("existingRules", existingRules).Debug("Existing export policy rules.")

	for _, desiredRule := range desiredRules {
		desiredRule = strings.TrimSpace(desiredRule)

		desiredIP := net.ParseIP(desiredRule)
		if desiredIP == nil {
			Logc(ctx).WithField("desiredRule", desiredRule).Debug("Invalid desired rule IP")
			continue
		}

		// Loop through the existing rules one by one and compare to make sure we cover the scenario where the
		// existing rule is of format "1.1.1.1, 2.2.2.2" and the desired rule is format "1.1.1.1".
		// This can happen because of the difference in how ONTAP ZAPI and ONTAP REST creates export rule.

		ruleFound := false
		for _, existingRule := range existingRules {
			existingIPs := strings.Split(existingRule, ",")

			for _, ip := range existingIPs {
				ip = strings.TrimSpace(ip)

				existingIP := net.ParseIP(ip)
				if existingIP == nil {
					Logc(ctx).WithField("existingRule", existingRule).Debug("Invalid existing rule IP")
					continue
				}

				if existingIP.Equal(desiredIP) {
					ruleFound = true
					break
				}
			}

			if ruleFound {
				break
			}
		}

		// Rule does not exist, so create it
		if !ruleFound {
			if err = clientAPI.ExportRuleCreate(ctx, policyName, desiredRule, config.NASType); err != nil {
				// Check if error is that the export policy rule already exist error
				if errors.IsAlreadyExistsError(err) {
					Logc(ctx).WithField("desiredRule", desiredRule).WithError(err).Debug(
						"Export policy rule already exists")
					continue
				}
				return err
			}
		}
	}

	return nil
}

// ensureNodeAccessForPolicyAndApply ensures an export policy exists with the correct rules for the target node,
// then calls the provided applyPolicy function while still holding the export policy lock.
// This prevents race conditions where a concurrent unpublish could delete the policy between
// rule creation and policy assignment to a volume/qtree.
//
// The applyPolicy function should perform the actual assignment (e.g., VolumeModifyExportPolicy or
// QtreeModifyExportPolicy) and will be called while the export policy mutex is held.
func ensureNodeAccessForPolicyAndApply(
	ctx context.Context, targetNode *tridentmodels.Node, clientAPI api.OntapAPI,
	config *drivers.OntapStorageDriverConfig, policyName string,
	applyPolicy func() error,
) error {
	fields := LogFields{
		"Method":        "ensureNodeAccessForPolicyAndApply",
		"Type":          "ontap_common",
		"policyName":    policyName,
		"targetNodeIPs": targetNode.IPs,
	}

	Logc(ctx).WithFields(fields).Debug(">>>> ensureNodeAccessForPolicyAndApply")
	defer Logc(ctx).WithFields(fields).Debug("<<<< ensureNodeAccessForPolicyAndApply")

	exportPolicyMutex.Lock(policyName)
	defer exportPolicyMutex.Unlock(policyName)

	if exists, err := clientAPI.ExportPolicyExists(ctx, policyName); err != nil {
		return err
	} else if !exists {
		Logc(ctx).WithField("exportPolicy", policyName).Debug("Export policy missing, will create it.")

		if err = clientAPI.ExportPolicyCreate(ctx, policyName); err != nil {
			return err
		}
	}

	desiredRules, err := network.FilterIPs(ctx, targetNode.IPs, config.AutoExportCIDRs)
	if err != nil {
		err = fmt.Errorf("unable to determine desired export policy rules; %v", err)
		Logc(ctx).Error(err)
		return err
	}
	Logc(ctx).WithField("desiredRules", desiredRules).Debug("Desired export policy rules.")

	// first grab all existing rules
	existingRules, err := clientAPI.ExportRuleList(ctx, policyName)
	if err != nil {
		// Could not list rules, just log it, no action required.
		Logc(ctx).WithField("error", err).Debug("Export policy rules could not be listed.")
	}
	Logc(ctx).WithField("existingRules", existingRules).Debug("Existing export policy rules.")

	for _, desiredRule := range desiredRules {
		desiredRule = strings.TrimSpace(desiredRule)

		desiredIP := net.ParseIP(desiredRule)
		if desiredIP == nil {
			Logc(ctx).WithField("desiredRule", desiredRule).Debug("Invalid desired rule IP")
			continue
		}

		// Loop through the existing rules one by one and compare to make sure we cover the scenario where the
		// existing rule is of format "1.1.1.1, 2.2.2.2" and the desired rule is format "1.1.1.1".
		// This can happen because of the difference in how ONTAP ZAPI and ONTAP REST creates export rule.

		ruleFound := false
		for _, existingRule := range existingRules {
			existingIPs := strings.Split(existingRule, ",")

			for _, ip := range existingIPs {
				ip = strings.TrimSpace(ip)

				existingIP := net.ParseIP(ip)
				if existingIP == nil {
					Logc(ctx).WithField("existingRule", existingRule).Debug("Invalid existing rule IP")
					continue
				}

				if existingIP.Equal(desiredIP) {
					ruleFound = true
					break
				}
			}

			if ruleFound {
				break
			}
		}

		// Rule does not exist, so create it
		if !ruleFound {
			if err = clientAPI.ExportRuleCreate(ctx, policyName, desiredRule, config.NASType); err != nil {
				// Check if error is that the export policy rule already exist error
				if errors.IsAlreadyExistsError(err) {
					Logc(ctx).WithField("desiredRule", desiredRule).WithError(err).Debug(
						"Export policy rule already exists")
					continue
				}
				return err
			}
		}
	}

	// Apply the policy while still holding the lock
	if applyPolicy != nil {
		if err = applyPolicy(); err != nil {
			return err
		}
	}

	return nil
}

func getDesiredExportPolicyRules(
	ctx context.Context, nodes []*tridentmodels.Node, config *drivers.OntapStorageDriverConfig,
) ([]string, error) {
	uniqueRules := make(map[string]struct{})
	for _, node := range nodes {
		// Filter the IPs based on the CIDRs provided by user
		filteredIPs, err := network.FilterIPs(ctx, node.IPs, config.AutoExportCIDRs)
		if err != nil {
			return nil, err
		}
		for _, ip := range filteredIPs {
			uniqueRules[ip] = struct{}{}
		}
	}

	rules := make([]string, 0, len(uniqueRules))
	for ip := range uniqueRules {
		rules = append(rules, ip)
	}

	return rules, nil
}

func reconcileExportPolicyRules(
	ctx context.Context, policyName string, desiredPolicyRules []string, clientAPI api.OntapAPI,
	config *drivers.OntapStorageDriverConfig,
) error {
	fields := LogFields{
		"Method":             "reconcileExportPolicyRules",
		"Type":               "ontap_common",
		"policyName":         policyName,
		"desiredPolicyRules": desiredPolicyRules,
	}
	Logc(ctx).WithFields(fields).Debug(">>>> reconcileExportPolicyRules")
	defer Logc(ctx).WithFields(fields).Debug("<<<< reconcileExportPolicyRules")

	exportPolicyMutex.Lock(policyName)
	defer exportPolicyMutex.Unlock(policyName)

	// first grab all existing rules
	existingRules, err := clientAPI.ExportRuleList(ctx, policyName)
	if err != nil {
		// Could not extract rules, just log it, no action required.
		Logc(ctx).WithField("error", err).Debug("Export policy rules could not be extracted.")
	}
	Logc(ctx).WithField("existingRules", existingRules).Debug("Existing export policy rules.")

	undesiredRules := maps.Clone(existingRules)

	for _, desiredRule := range desiredPolicyRules {
		desiredRule = strings.TrimSpace(desiredRule)

		desiredIP := net.ParseIP(desiredRule)
		if desiredIP == nil {
			Logc(ctx).WithField("desiredRule", desiredRule).Debug("Invalid desired rule IP")
			continue
		}

		// Loop through the existing rules one by one and compare to make sure we cover the scenario where the
		// existing rule is of format "1.1.1.1, 2.2.2.2" and the desired rule is format "1.1.1.1".
		// This can happen because of the difference in how ONTAP ZAPI and ONTAP REST creates export rule.

		existingRuleIndex := -1
		for ruleIndex, rule := range existingRules {
			existingIPs := strings.Split(rule, ",")

			for _, ip := range existingIPs {
				ip = strings.TrimSpace(ip)

				existingIP := net.ParseIP(ip)
				if existingIP == nil {
					Logc(ctx).WithField("existingRule", rule).Debug("Invalid existing rule IP")
					continue
				}

				if existingIP.Equal(desiredIP) {
					existingRuleIndex = ruleIndex
					break
				}
			}

			if existingRuleIndex != -1 {
				break
			}
		}

		if existingRuleIndex != -1 {
			// Rule already exists and we want it, so don't create it or delete it
			delete(undesiredRules, existingRuleIndex)
		} else {
			// Rule does not exist, so create it
			if err = clientAPI.ExportRuleCreate(ctx, policyName, desiredRule, config.NASType); err != nil {
				// Check if error is that the export policy rule already exist error
				if errors.IsAlreadyExistsError(err) {
					Logc(ctx).WithField("desiredRule", desiredRule).WithError(err).Debug(
						"Export policy rule already exists")
					continue
				}
				return err
			}
		}
	}

	Logc(ctx).WithField("undesiredRules", undesiredRules).Debug("Undesired export policy rules.")
	// Now that the desired rules exists, delete the undesired rules.
	// NOTE: With each rule deletion, ONTAP clears and rebuilds the export-policy cache. All I/O operations using the
	// outdated cache are paused until it is fully reconstructed. Therefore, an upper limit is set on how many rules
	// can be deleted during one reconciliation.
	maxDeleteCount := 10
	deleted := 0
	for ruleIndex := range undesiredRules {
		if deleted >= maxDeleteCount {
			Logc(ctx).WithField("maxDeleteCount", maxDeleteCount).Info("Maximum export rule delete count reached.")
			break
		}
		if err = clientAPI.ExportRuleDestroy(ctx, policyName, ruleIndex); err != nil {
			return err
		}
		deleted++
	}
	return nil
}

// getSVMState gets the backend SVM state and reason for offline if any.
// Input:
// protocol - to get the data LIFs of similar service from backend.
// pools - list of known pools to compare with the backend aggregate list and determine the change if any.
func getSVMState(
	ctx context.Context, client api.OntapAPI, protocol string, pools []string, configAggrs ...string,
) (string, *roaring.Bitmap) {
	reason, changeMap, _ := getSVMStateWithDataLIFs(ctx, client, protocol, pools, configAggrs...)
	return reason, changeMap
}

// getSVMStateWithDataLIFs is getSVMState that also returns the up data LIFs it read, so callers
// don't re-query the backend. LIFs are non-empty only when the reason is empty.
// TODO: once all drivers support the datalif refresh feature, getSVMState replaces getSVMStateWithDataLIFs
// (returning data LIFs as well) and this function should be removed.
func getSVMStateWithDataLIFs(
	ctx context.Context, client api.OntapAPI, protocol string, pools []string, configAggrs ...string,
) (string, *roaring.Bitmap, []string) {
	changeMap := roaring.New()

	stateCtx, cancel := context.WithTimeout(ctx, getSVMStateTimeout)
	defer cancel()

	svmState, err := client.GetSVMState(stateCtx)
	if err != nil {
		// Could not get the SVM info or SVM is unreachable. Just log it.
		// Set state offline and reason as unreachable.
		Logc(ctx).WithField("error", err).Debug("Error getting SVM information.")
		return StateReasonSVMUnreachable, changeMap, nil
	}

	if svmState != models.SvmStateRunning {
		return StateReasonSVMStopped, changeMap, nil
	}

	// Get Aggregates list and verify if there is any change.
	// Disaggregated drivers (AFX and ASA r2) report a managed pool, not aggregate names.
	if client.IsDisaggregated() {
		Logc(ctx).Debug("Disaggregated system detected, skipping aggregate checks.")
	} else {
		aggrList, err := client.GetSVMAggregateNames(ctx)
		if err != nil {
			Logc(ctx).WithField("error", err).Debug("Error getting the physical pools from backend.")
		} else {
			if len(aggrList) == 0 {
				changeMap.Add(storage.BackendStatePoolsChange)
				return StateReasonNoAggregates, changeMap, nil
			}
			sort.Strings(aggrList)
			sort.Strings(pools)
			if !cmp.Equal(pools, aggrList) {
				changeMap.Add(storage.BackendStatePoolsChange)
				// For the case where config.Aggregate is "", but due to configAggrs being a variadic parameter,
				// it will be passed as []string{""}.
				if strings.Join(configAggrs, "") != "" {
					if containsAll, _ := collection.ContainsElements(aggrList, configAggrs); !containsAll {
						return StateReasonMissingAggregate, changeMap, nil
					}
				}
			}
		}
	}

	upDataLIFs := make([]string, 0)
	if protocol == sa.FCP {
		// Check dataLIF for FC protocol
		upDataLIFs, err = client.NetFcpInterfaceGetDataLIFs(ctx, protocol)
	} else {
		// Check dataLIF for iSCSI and NVMe protocols
		var dataLIFs api.DataLIFs
		if dataLIFs, err = client.NetInterfaceGetDataLIFs(ctx, protocol); err == nil {
			upDataLIFs = dataLIFs.Up().Addresses()
		}
	}

	if err != nil || len(upDataLIFs) == 0 {
		if err != nil {
			// Log error and keep going.
			fields := LogFields{"error": err, "protocol": protocol}
			Logc(ctx).WithFields(fields).Warn("Error getting list of data LIFs from backend.")
		}
		// No data LIFs with state 'up' found.
		return StateReasonDataLIFsDown, changeMap, nil
	}

	// Get ONTAP version
	ontapVerCached, err := client.APIVersion(ctx, true)
	if err != nil {
		// Could not get the ONTAP version. Just log it.
		Logc(ctx).WithError(err).Debug("Error getting cached ONTAP version.")
		return "", changeMap, upDataLIFs
	}

	ontapVerCurrent, err := client.APIVersion(ctx, false)
	if err != nil {
		// Could not get the ONTAP version. Just log it.
		Logc(ctx).WithError(err).Debug("Error getting ONTAP version.")
		return "", changeMap, upDataLIFs
	}

	var parsedOntapVerCurrent, parsedOntapVerCached *version.Version

	switch client.(type) {
	// versioning is different for ZAPI, for ex: 1.251 which is equivalent to 9.15.1
	case api.OntapAPIZAPI:
		parsedOntapVerCached, err = version.ParseMajorMinorVersion(ontapVerCached)
		if err != nil {
			Logc(ctx).WithField("error", err).Debug("Error parsing cached ONTAP version.")
			return "", changeMap, upDataLIFs
		}
		parsedOntapVerCurrent, err = version.ParseMajorMinorVersion(ontapVerCurrent)
		if err != nil {
			Logc(ctx).WithField("error", err).Debug("Error parsing ONTAP version.")
			return "", changeMap, upDataLIFs
		}

	default:
		parsedOntapVerCached, err = version.ParseSemantic(ontapVerCached)
		if err != nil {
			Logc(ctx).WithField("error", err).Debug("Error parsing cached ONTAP version.")
			return "", changeMap, upDataLIFs
		}
		parsedOntapVerCurrent, err = version.ParseSemantic(ontapVerCurrent)
		if err != nil {
			Logc(ctx).WithField("error", err).Debug("Error parsing ONTAP version.")
			return "", changeMap, upDataLIFs
		}
	}

	// Comparing the retrieved ONTAP version with the cached version.
	if parsedOntapVerCurrent.GreaterThan(parsedOntapVerCached) || parsedOntapVerCurrent.LessThan(parsedOntapVerCached) {
		changeMap.Add(storage.BackendStateAPIVersionChange)
	}

	return "", changeMap, upDataLIFs
}

// resizeValidation performs needed validation checks prior to the resize operation.
func resizeValidation(
	ctx context.Context,
	volConfig *storage.VolumeConfig,
	requestedSizeBytes uint64,
	volumeExists func(context.Context, string) (bool, error),
	volumeSize func(context.Context, string) (uint64, error),
	volumeInfo func(context.Context, string) (*api.Volume, error),
) (uint64, error) {
	name := volConfig.InternalName

	// Ensure the volume exists
	volExists, err := volumeExists(ctx, name)
	if err != nil {
		Logc(ctx).WithField("error", err).Errorf("Error checking for existing volume.")
		return 0, fmt.Errorf("error occurred checking for existing volume")
	}
	if !volExists {
		return 0, fmt.Errorf("volume %s does not exist", name)
	}

	// Lookup the volume's current size on the storage system
	volSize, err := volumeSize(ctx, name)
	if err != nil {
		Logc(ctx).WithField("error", err).Errorf("Error checking volume size.")
		return 0, fmt.Errorf("error occurred when checking volume size")
	}
	volSizeBytes := uint64(volSize)

	// Determine original volume size in bytes
	volConfigSize, err := capacity.ToBytes(volConfig.Size)
	if err != nil {
		return 0, fmt.Errorf("could not convert volume size %s: %v", volConfig.Size, err)
	}
	volConfigSizeBytes, err := convert.ToUint64(volConfigSize)
	if err != nil {
		return 0, fmt.Errorf("%v is an invalid volume size: %v", volConfig.Size, err)
	}

	// Ensure the requested size is greater than the original size that we stored in the vol config
	if requestedSizeBytes < volConfigSizeBytes {
		return 0, errors.UnsupportedCapacityRangeError(fmt.Errorf("requested size %d is less than previous volume size %d",
			requestedSizeBytes, volConfigSizeBytes))
	}

	if requestedSizeBytes == volConfigSizeBytes {
		Logc(ctx).Debugf("Requested volume size %d is the same as current volume size %d.", requestedSizeBytes,
			volSizeBytes)
		// nothing to do
		return 0, nil
	}

	snapshotReserveInt, snapshotReserveErr := getSnapshotReserveFromOntap(ctx, name, volumeInfo)
	if snapshotReserveErr != nil {
		Logc(ctx).WithField("name", name).Errorf("Could not get the snapshot reserve percentage for volume")
	}

	// The volume may already have been grown on ONTAP past what this request needs. Never shrink it, and
	// don't fail the request either, because the CSI resizer retries a failed expand indefinitely.
	newFlexvolSize := drivers.CalculateVolumeSizeBytes(ctx, name, requestedSizeBytes, snapshotReserveInt)
	if newFlexvolSize < volSizeBytes {
		// Without the snapshot reserve, the volume may still be too small. Fail so CSI retries the expand.
		if snapshotReserveErr != nil {
			return 0, fmt.Errorf("could not get the snapshot reserve for volume %s: %w", name, snapshotReserveErr)
		}
		Logc(ctx).WithFields(LogFields{
			"name":          name,
			"requestedSize": requestedSizeBytes,
			"effectiveSize": newFlexvolSize,
			"volumeSize":    volSizeBytes,
		}).Debug("Existing volume is larger than the requested size including snapshot reserve; skipping resize.")
		volConfig.Size = strconv.FormatUint(requestedSizeBytes, 10)
		return 0, nil
	}

	return newFlexvolSize, nil
}

// reconcileSANNodeAccess ensures unused igroups are removed. Unused igroups are the legacy per-backend igroup and
// per-node igroups without publications. Igroups are not removed if any LUNs are mapped; multiple backends may use
// the same vserver, and existing volumes may still use the per-backend igroup.
func reconcileSANNodeAccess(
	ctx context.Context, clientAPI api.OntapAPI, nodes []string, backendUUID, tridentUUID string,
) error {
	// List all igroups in backend
	igroups, err := clientAPI.IgroupList(ctx)
	if err != nil {
		return err
	}

	// Attempt to delete unused igroups
	igroups = filterUnusedTridentIgroups(igroups, nodes, backendUUID, tridentUUID)
	Logc(ctx).WithFields(LogFields{
		"unusedIgroups": igroups,
		"backendUUID":   backendUUID,
	}).Debug("Attempting to delete unused igroups")
	for _, igroup := range igroups {
		// Scoped to release igroupMutex per-iteration; using `defer` directly in the loop
		// would hold every iteration's lock until reconcileSANNodeAccess returns, blocking
		// concurrent Publish/Unpublish operations on every igroup processed so far.
		if err := func() error {
			igroupMutex.Lock(igroup)
			defer igroupMutex.Unlock(igroup)
			return DestroyUnmappedIgroup(ctx, clientAPI, igroup)
		}(); err != nil {
			return err
		}
	}

	return nil
}

// filterUnusedTridentIgroups returns Trident-created igroups not in use for backend. Includes per-backend
// igroup and any of the form <node name>-<trident uuid>.
func filterUnusedTridentIgroups(igroups, nodes []string, backendUUID, tridentUUID string) []string {
	unusedIgroups := make([]string, 0, len(igroups))
	nodeMap := make(map[string]struct{}, len(nodes))
	for _, node := range nodes {
		nodeMap[node] = struct{}{}
	}
	backendIgroup := getDefaultIgroupName(tridentconfig.ContextCSI, backendUUID)

	for _, igroup := range igroups {
		if igroup == backendIgroup {
			// Always include deprecated backend igroup
			unusedIgroups = append(unusedIgroups, igroup)
		} else if strings.HasSuffix(igroup, tridentUUID) {
			// Skip igroups without trident uuid
			igroupNodeName := strings.TrimSuffix(igroup, "-"+tridentUUID)
			if _, ok := nodeMap[igroupNodeName]; !ok {
				// Include igroup that is not part of node map
				unusedIgroups = append(unusedIgroups, igroup)
			}
		}
	}

	return unusedIgroups
}

// GetISCSITargetInfo returns the iSCSI node name and iSCSI interfaces using the provided client's SVM.
func GetISCSITargetInfo(
	ctx context.Context, clientAPI api.OntapAPI, config *drivers.OntapStorageDriverConfig,
) (iSCSINodeName string, iSCSIInterfaces []string, returnError error) {
	// Get the SVM iSCSI IQN
	iSCSINodeName, err := clientAPI.IscsiNodeGetNameRequest(ctx)
	if err != nil {
		returnError = fmt.Errorf("could not get SVM iSCSI node name: %v", err)
		return
	}

	// Get the SVM iSCSI interface with enabled IQNs
	iscsiInterfaces, err := clientAPI.IscsiInterfaceGet(ctx, config.SVM)
	if err != nil {
		returnError = fmt.Errorf("could not get SVM iSCSI node name: %v", err)
		return
	}
	// Get the IQN
	if iscsiInterfaces == nil {
		returnError = fmt.Errorf("SVM %s has no active iSCSI interfaces", config.SVM)
		return
	}

	return
}

func GetFCPTargetInfo(
	ctx context.Context, clientAPI api.OntapAPI, config *drivers.OntapStorageDriverConfig,
) (FCPNodeName string, FCPInterfaces []string, returnError error) {
	// Get the SVM FCP WWPN
	FCPNodeName, err := clientAPI.FcpNodeGetNameRequest(ctx)
	if err != nil {
		returnError = fmt.Errorf("could not get SVM FCP node name: %v", err)
		return
	}

	// Get the SVM FCP interface with enabled WWPNs
	FCPInterfaces, err = clientAPI.FcpInterfaceGet(ctx, config.SVM)
	if err != nil {
		returnError = fmt.Errorf("could not get SVM FCP node name: %v", err)
		return
	}
	// Get the WWPN
	if FCPInterfaces == nil {
		returnError = fmt.Errorf("SVM %s has no active FCP interfaces", config.SVM)
		return
	}

	return
}

var ontapDriverRedactList = [...]string{"API"}

func GetOntapDriverRedactList() []string {
	clone := ontapDriverRedactList
	return clone[:]
}

// getNodeSpecificIgroupName generates a distinct igroup name for node name.
// Igroup names may collide if node names are over 59 characters.
func getNodeSpecificIgroupName(nodeName, tridentUUID string) string {
	igroupName := fmt.Sprintf("%s-%s", nodeName, tridentUUID)

	if len(igroupName) > MaximumIgroupNameLength {
		// If the new igroup name is over the igroup character limit, it means the host name is too long.
		igroupPrefixLength := MaximumIgroupNameLength - len(tridentUUID) - 1
		igroupName = fmt.Sprintf("%s-%s", nodeName[:igroupPrefixLength], tridentUUID)
	}
	return igroupName
}

// getNodeSpecificFCPIgroupName generates a distinct igroup name for node name.
// Igroup names may collide if node names are over 59 characters.
func getNodeSpecificFCPIgroupName(nodeName, tridentUUID string) string {
	igroupName := fmt.Sprintf("%s-fcp-%s", nodeName, tridentUUID)

	if len(igroupName) > MaximumIgroupNameLength {
		// If the new igroup name is over the igroup character limit, it means the host name is too long.
		igroupPrefixLength := MaximumIgroupNameLength - len(tridentUUID) - 5
		igroupName = fmt.Sprintf("%s-fcp-%s", nodeName[:igroupPrefixLength], tridentUUID)
	}
	return igroupName
}

// convertStrToWWNFormat converts a WWN number string to the colon-separated format xx:xx:xx:xx:xx:xx:xx:xx.
func convertStrToWWNFormat(wwnStr string) string {
	wwn := ""
	for i := 0; i < len(wwnStr); i += 2 {
		wwn += wwnStr[i : i+2]
		if i+2 < len(wwnStr) {
			wwn += ":"
		}
	}
	return wwn
}

// PublishLUN publishes the volume to the host specified in publishInfo from ontap-san or
// ontap-san-economy. This method may or may not be running on the host where the volume will be
// mounted, so it should limit itself to updating access rules, initiator groups, etc. that require
// some host identity (but not locality) as well as storage controller API access.
// This function assumes that the list of data LIF IP addresses does not change between driver initialization
// and publish.
// volConfig supplies per-volume settings from create (or import): FileSystem and FormatOptions. When FileSystem is
// non-empty it is used as-is; when empty, fstype is read from the LUN via LunGetFSType, or drivers.DefaultFileSystemType
// if that fails or returns empty. When FormatOptions is non-empty it is used as-is; when empty, format options are
// read from the LUN attribute "formatOptions" (config.FileSystemType is not consulted for fstype here).
func PublishLUN(
	ctx context.Context, clientAPI api.OntapAPI, config *drivers.OntapStorageDriverConfig, ips []string,
	publishInfo *tridentmodels.VolumePublishInfo, lunPath, igroupName, nodeName string, volConfig *storage.VolumeConfig,
) error {
	lunMutex.Lock(lunPath)
	defer lunMutex.Unlock(lunPath)
	igroupMutex.Lock(igroupName)
	defer igroupMutex.Unlock(igroupName)
	fields := LogFields{
		"Method":      "PublishLUN",
		"Type":        "ontap_common",
		"lunPath":     lunPath,
		"igroup":      igroupName,
		"nodeName":    nodeName,
		"publishInfo": publishInfo,
	}
	Logd(ctx, config.StorageDriverName, config.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> PublishLUN")
	defer Logd(ctx, config.StorageDriverName,
		config.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< PublishLUN")

	var iqn string
	var err error

	if config.SANType == sa.ISCSI {
		if publishInfo.Localhost {

			// Lookup local host IQNs
			iqns, err := iscsi.GetInitiatorIqns(ctx)
			if err != nil {
				return fmt.Errorf("error determining host initiator IQN: %v", err)
			} else if len(iqns) == 0 {
				return errors.New("could not determine host initiator IQN")
			}
			iqn = iqns[0]

		} else {

			// Host IQN must have been passed in
			if len(publishInfo.HostIQN) == 0 {
				return errors.New("host initiator IQN not specified")
			}
			iqn = publishInfo.HostIQN[0]
		}
	}

	// Prefer the LUN attribute fstype (authoritative, records what is on disk) over volConfig
	// to catch import mismatches. Fall back to volConfig.
	fstype := volConfig.FileSystem
	lunFstype, lunErr := clientAPI.LunGetFSType(ctx, lunPath)
	if lunErr != nil || lunFstype == "" {
		if lunErr != nil {
			Logc(ctx).WithError(lunErr).Error("failed to get fstype for LUN")
		}
		if fstype == "" {
			Logc(ctx).WithFields(LogFields{
				"LUN":    lunPath,
				"fstype": fstype,
			}).Warning("LUN attribute fstype not found.")
		}
		// else: keep volConfig value ("raw", "ext4", "xfs", etc.) — LUN has no attribute
	} else {
		// LUN attribute is present; it takes precedence over volConfig.
		fstype = lunFstype
	}
	publishInfo.VolumeMode = string(volConfig.VolumeMode)

	// Get the format options
	// An example of how formatOption may look like:
	// "-E stride=256,stripe_width=16 -F -b 2435965"
	formatOptions := volConfig.FormatOptions
	if formatOptions == "" {
		formatOptions, err = clientAPI.LunGetAttribute(ctx, lunPath, "formatOptions")
		if err != nil {
			Logc(ctx).WithError(err).Error("Failed to get format options for LUN")
		}
	}

	// Get LUN Serial Number
	lunResponse, err := clientAPI.LunGetByName(ctx, lunPath)
	if err != nil || lunResponse == nil {
		return fmt.Errorf("problem retrieving LUN info: %v", err)
	}
	serial := lunResponse.SerialNumber

	if serial == "" {
		return fmt.Errorf("LUN '%v' serial number not found", lunPath)
	}

	if config.DriverContext == tridentconfig.ContextCSI {
		// Get the info about the targeted node
		var targetNode *tridentmodels.Node
		for _, node := range publishInfo.Nodes {
			if node.Name == publishInfo.HostName {
				targetNode = node
				break
			}
		}
		if targetNode == nil {
			err = fmt.Errorf("node %s has not registered with Trident", publishInfo.HostName)
			Logc(ctx).Error(err)
			return err
		}
	}

	if config.SANType == sa.ISCSI {
		if iqn != "" {
			// Add IQN to igroup
			err = clientAPI.EnsureIgroupAdded(ctx, igroupName, iqn)
			if err != nil {
				return fmt.Errorf("error adding IQN %v to igroup %v: %v", iqn, igroupName, err)
			}
		}
	} else if config.SANType == sa.FCP {
		// Add wwpns to igroup

		var wwpn string
		// Get the WWPNs and WWNNs from the host and propagate only the ones which are mapped to SVM
		for initiatorPortName, targetPortNames := range publishInfo.HostWWPNMap {
			// Format the WWNNs to match the SVM WWNNs
			for _, targetPortName := range targetPortNames {
				portNameFormatted := convertStrToWWNFormat(strings.TrimPrefix(targetPortName, "0x"))
				// Add initiator port name to igroup, if the target port name is mapped to SVM
				if nodeName == portNameFormatted {
					portName := strings.TrimPrefix(initiatorPortName, "0x")
					wwpn = convertStrToWWNFormat(portName)

					err = clientAPI.EnsureIgroupAdded(ctx, igroupName, wwpn)
					if err != nil {
						return fmt.Errorf("error adding WWPN %v to igroup %v: %v", portName, igroupName, err)
					}
				}
			}
		}

		if wwpn == "" {
			err = fmt.Errorf("no matching WWPN found for node %v", nodeName)
			Logc(ctx).Error(err)
			return err
		}
	}

	// Map LUN (it may already be mapped)
	lunID, err := clientAPI.EnsureLunMapped(ctx, igroupName, lunPath)
	if err != nil {
		return err
	}

	var filteredIPs []string
	if config.SANType == sa.ISCSI {
		// If this publish happens mid-move, the publish info will have the necessary
		// information present so the publish workflow can discover the correct target LIFs.
		if moveInfo := volConfig.MoveInfo; moveInfo != nil {
			fields := LogFields{
				"volume":  volConfig.Name,
				"igroup":  igroupName,
				"lunPath": lunPath,
			}
			if moveInfo.TargetNode == "" {
				// Failing is correct in this situation.
				// The volume is moving, but there is no target node, which
				// means attaching with the reporting node LIFs may be unsafe.
				return fmt.Errorf("volume move info set but missing target node")
			}
			if moveInfo.SourceNode == "" {
				return fmt.Errorf("volume move info set but missing source node")
			}
			sourceNode, targetNode := moveInfo.SourceNode, moveInfo.TargetNode

			// DO NOT rely on moveInfo.TargetAccessInfo!!!
			// ONTAP may not include the target node in the reporting nodes in a new igroup + LUN map.
			// Ensure the new igroup + LUN map has the target node as a reporting node.
			if err := clientAPI.LunMapAddReportingNode(ctx, igroupName, lunPath, targetNode); err != nil {
				Logc(ctx).WithFields(fields).WithField(
					"targetNode", targetNode,
				).Trace("Could not add reporting node to LUN igroup mapping.")
				return fmt.Errorf("failed to add reporting node %s for LUN %s: %w", targetNode, lunPath, err)
			}

			// Additionally, remove the old reporting node from the new LUN igroup mapping.
			// Tolerate not-found: igroup or mapping may already be gone due to a concurrent detach.
			if err := clientAPI.LunMapRemoveReportingNode(ctx, igroupName, lunPath, sourceNode); err != nil {
				if errors.IsNotFoundError(err) {
					Logc(ctx).WithFields(fields).WithFields(LogFields{
						"sourceNode": sourceNode,
						"igroupName": igroupName,
					}).Warning("Source reporting node already removed or igroup no longer exists; skipping.")
				} else {
					Logc(ctx).WithFields(fields).WithField(
						"sourceNode", sourceNode,
					).WithError(err).Error("Could not remove reporting node from LUN igroup mapping.")
					return fmt.Errorf("failed to remove reporting node %s for LUN %s: %w", sourceNode, lunPath, err)
				}
			}
		}

		// This finds ALL LIFs from ALL reporting nodes for the lun igroup mapping.
		// For normal RWO use-cases this will be stable.
		// For RWX use-cases, where a volume is being moved, this relies on the logic above
		// to ensure only the correct target LIFs are added.
		filteredIPs, err = getISCSIDataLIFsForReportingNodes(ctx, clientAPI, ips, lunPath, igroupName,
			publishInfo.Unmanaged)
		if err != nil {
			return err
		}

		if len(filteredIPs) == 0 {
			Logc(ctx).Warn("Unable to find reporting ONTAP nodes for discovered dataLIFs.")
			filteredIPs = ips
		}
	}

	// xfs volumes are always mounted with '-o nouuid' to allow clones to be mounted to the same node as the source
	if fstype == filesystem.Xfs {
		publishInfo.MountOptions = drivers.EnsureMountOption(publishInfo.MountOptions, drivers.MountOptionNoUUID)
	}

	if config.SANType == sa.ISCSI {
		// Add fields needed by Attach
		iscsiLunNumber, lunErr := convert.IntToInt32(lunID)
		if lunErr != nil {
			return fmt.Errorf("LUN ID %d overflows int32: %w", lunID, lunErr)
		}
		publishInfo.IscsiLunNumber = iscsiLunNumber
		publishInfo.IscsiLunSerial = serial
		publishInfo.IscsiTargetPortal = filteredIPs[0]
		publishInfo.IscsiPortals = filteredIPs[1:]
		publishInfo.IscsiTargetIQN = nodeName
		publishInfo.SANType = config.SANType

		if igroupName != "" {
			addUniqueIscsiIGroupName(publishInfo, igroupName)
		}

		publishInfo.FilesystemType = fstype
		publishInfo.FormatOptions = formatOptions
		publishInfo.UseCHAP = config.UseCHAP

		if publishInfo.UseCHAP {
			publishInfo.IscsiUsername = config.ChapUsername
			publishInfo.IscsiInitiatorSecret = config.ChapInitiatorSecret
			publishInfo.IscsiTargetUsername = config.ChapTargetUsername
			publishInfo.IscsiTargetSecret = config.ChapTargetInitiatorSecret
			publishInfo.IscsiInterface = "default"
		}
		publishInfo.SharedTarget = true
	} else if config.SANType == sa.FCP {
		// Add fields needed by Attach
		fcpLunNumber, lunErr := convert.IntToInt32(lunID)
		if lunErr != nil {
			return fmt.Errorf("LUN ID %d overflows int32: %w", lunID, lunErr)
		}
		publishInfo.FCPLunNumber = fcpLunNumber
		publishInfo.FCPLunSerial = serial
		publishInfo.FCTargetWWNN = nodeName
		publishInfo.SANType = config.SANType

		if igroupName != "" {
			addUniqueFCPIGroupName(publishInfo, igroupName)
		}

		publishInfo.FilesystemType = fstype
		publishInfo.FormatOptions = formatOptions
		publishInfo.SharedTarget = true
	}

	return nil
}

// addUniqueIscsiIGroupName added iscsiIgroup name in the IscsiIgroup name string if it is not present.
func addUniqueIscsiIGroupName(publishInfo *tridentmodels.VolumePublishInfo, igroupName string) {
	if publishInfo.IscsiIgroup == "" {
		publishInfo.IscsiIgroup = igroupName
	} else {
		// Validate the iscsiGroupName present in the volume publish info. If not present, add in a string.
		if !strings.Contains(publishInfo.IscsiIgroup, igroupName) {
			publishInfo.IscsiIgroup += "," + igroupName
		}
	}
}

// addUniqueFCPGroupName added FCPIgroup name in the FCPIgroup name string if it is not present.
func addUniqueFCPIGroupName(publishInfo *tridentmodels.VolumePublishInfo, igroupName string) {
	if publishInfo.FCPIgroup == "" {
		publishInfo.FCPIgroup = igroupName
	} else {
		// Validate the FCPGroupName present in the volume publish info. If not present, add in a string.
		if !strings.Contains(publishInfo.FCPIgroup, igroupName) {
			publishInfo.FCPIgroup += "," + igroupName
		}
	}
}

// removeIgroupFromIscsiIgroupList removes iscsiIgroup name in the IscsiIgroup list
func removeIgroupFromIscsiIgroupList(iscsiIgroupList, igroup string) string {
	if iscsiIgroupList != "" {
		newIgroupList := make([]string, 0)
		igroups := strings.Split(iscsiIgroupList, ",")

		for _, value := range igroups {
			if value != igroup {
				newIgroupList = append(newIgroupList, value)
			}
		}
		return strings.Join(newIgroupList, ",")
	}

	return iscsiIgroupList
}

// removeIgroupFromFCPIgroupList removes FCPIgroup name in the FCPIgroup list
func removeIgroupFromFCPIgroupList(fcpIgroupList, igroup string) string {
	if fcpIgroupList != "" {
		newIgroupList := make([]string, 0)
		igroups := strings.Split(fcpIgroupList, ",")

		for _, value := range igroups {
			if value != igroup {
				newIgroupList = append(newIgroupList, value)
			}
		}
		return strings.Join(newIgroupList, ",")
	}

	return fcpIgroupList
}

// getISCSIDataLIFsForReportingNodes finds the data LIFs for the reporting nodes for the LUN.
func getISCSIDataLIFsForReportingNodes(
	ctx context.Context, clientAPI api.OntapAPI, ips []string, lunPath, igroupName string, unmanagedImport bool,
) ([]string, error) {
	fields := LogFields{
		"ips":     ips,
		"lunPath": lunPath,
		"igroup":  igroupName,
	}
	Logc(ctx).WithFields(fields).Debug(">>>> getISCSIDataLIFsForReportingNodes")
	defer Logc(ctx).WithFields(fields).Debug("<<<< getISCSIDataLIFsForReportingNodes")

	if len(ips) < 1 {
		return nil, fmt.Errorf("missing data LIF information")
	}

	reportingNodes, err := clientAPI.LunMapGetReportingNodes(ctx, igroupName, lunPath)
	if err != nil {
		return nil, fmt.Errorf("could not get iSCSI reported nodes: %v", err)
	}

	// TODO(arorar): Since, unmanaged imports do not adhere to Publish Enforcement yet they are not re-assigned to
	//               a Trident managed iGroup, thus it is very much possible to get zero reporting nodes and/or
	//               zero SLM dataLIFs. Thus adding this ugly temporary ugly condition to handle that scenario.
	if !unmanagedImport && len(reportingNodes) < 1 {
		return nil, errors.New("no reporting nodes found")
	}

	reportedDataLIFs, err := clientAPI.GetSLMDataLifs(ctx, ips, reportingNodes)
	if err != nil {
		return nil, err
	} else if !unmanagedImport && len(reportedDataLIFs) < 1 {
		return nil, errors.New("no reporting data LIFs found")
	}

	Logc(ctx).WithField("reportedDataLIFs", reportedDataLIFs).Debug("Data LIFs with reporting nodes.")
	return reportedDataLIFs, nil
}

// ValidateBidirectionalChapCredentials validates the bidirectional CHAP settings
func ValidateBidirectionalChapCredentials(
	defaultAuth api.IscsiInitiatorAuth,
	config *drivers.OntapStorageDriverConfig,
) (*ChapCredentials, error) {
	isDefaultAuthTypeNone := IsDefaultAuthTypeNone(defaultAuth)

	isDefaultAuthTypeCHAP := IsDefaultAuthTypeCHAP(defaultAuth)

	isDefaultAuthTypeDeny := IsDefaultAuthTypeDeny(defaultAuth)

	// make sure it's one of the 3 types we understand
	if !isDefaultAuthTypeNone && !isDefaultAuthTypeCHAP && !isDefaultAuthTypeDeny {
		return nil, errors.New("default initiator's auth type is unsupported")
	}

	// make sure access is allowed
	if isDefaultAuthTypeDeny {
		return nil, errors.New("default initiator's auth type is deny")
	}

	// make sure all 4 fields are set
	var l []string
	if config.ChapUsername == "" {
		l = append(l, "ChapUsername")
	}
	if config.ChapInitiatorSecret == "" {
		l = append(l, "ChapInitiatorSecret")
	}
	if config.ChapTargetUsername == "" {
		l = append(l, "ChapTargetUsername")
	}
	if config.ChapTargetInitiatorSecret == "" {
		l = append(l, "ChapTargetInitiatorSecret")
	}
	if len(l) > 0 {
		return nil, fmt.Errorf("missing value for required field(s) %v", l)
	}

	// if CHAP is already enabled, make sure the usernames match
	if isDefaultAuthTypeCHAP {
		if defaultAuth.ChapUser == "" || defaultAuth.ChapOutboundUser == "" {
			return nil, errors.New("error checking default initiator's credentials")
		}

		if config.ChapUsername != defaultAuth.ChapUser ||
			config.ChapTargetUsername != defaultAuth.ChapOutboundUser {
			return nil, errors.New("provided CHAP usernames do not match default initiator's usernames")
		}
	}

	result := &ChapCredentials{
		ChapUsername:              config.ChapUsername,
		ChapInitiatorSecret:       config.ChapInitiatorSecret,
		ChapTargetUsername:        config.ChapTargetUsername,
		ChapTargetInitiatorSecret: config.ChapTargetInitiatorSecret,
	}

	return result, nil
}

// isDefaultAuthTypeOfType returns true if the default initiator's auth-type field is set to the provided authType value
func isDefaultAuthTypeOfType(
	response api.IscsiInitiatorAuth, authType string,
) bool {
	// case insensitive compare
	return strings.EqualFold(response.AuthType, authType)
}

// IsDefaultAuthTypeNone returns true if the default initiator's auth-type field is set to the value "none"
func IsDefaultAuthTypeNone(response api.IscsiInitiatorAuth) bool {
	return isDefaultAuthTypeOfType(response, "none")
}

// IsDefaultAuthTypeCHAP returns true if the default initiator's auth-type field is set to the value "CHAP"
func IsDefaultAuthTypeCHAP(response api.IscsiInitiatorAuth) bool {
	return isDefaultAuthTypeOfType(response, "CHAP")
}

// IsDefaultAuthTypeDeny returns true if the default initiator's auth-type field is set to the value "deny"
func IsDefaultAuthTypeDeny(response api.IscsiInitiatorAuth) bool {
	return isDefaultAuthTypeOfType(response, "deny")
}

// InitializeSANDriver performs common ONTAP SAN driver initialization.
func InitializeSANDriver(
	ctx context.Context, driverContext tridentconfig.DriverContext, clientAPI api.OntapAPI,
	config *drivers.OntapStorageDriverConfig, validate func(context.Context) error, backendUUID string,
) error {
	fields := LogFields{"Method": "InitializeSANDriver", "Type": "ontap_common"}
	Logd(ctx, config.StorageDriverName,
		config.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> InitializeSANDriver")
	defer Logd(ctx, config.StorageDriverName,
		config.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< InitializeSANDriver")

	// Defer validation to the driver's validate method
	if err := validate(ctx); err != nil {
		return err
	}

	if config.DriverContext != tridentconfig.ContextCSI {
		if config.IgroupName == "" {
			config.IgroupName = getDefaultIgroupName(driverContext, backendUUID)
		}
		err := ensureIGroupExists(ctx, clientAPI, config.IgroupName, config.SANType)
		if err != nil {
			return err
		}
	}

	if config.SANType == sa.ISCSI {
		getDefaultAuthResponse, err := clientAPI.IscsiInitiatorGetDefaultAuth(ctx)
		Logc(ctx).WithFields(LogFields{
			"getDefaultAuthResponse": getDefaultAuthResponse,
		}).WithError(err).Debug("IscsiInitiatorGetDefaultAuth result")
		if err != nil {
			return fmt.Errorf("error checking default initiator's auth type: %v", err)
		}

		isDefaultAuthTypeNone := IsDefaultAuthTypeNone(getDefaultAuthResponse)

		if config.UseCHAP {

			authType := "CHAP"
			chapCredentials, err := ValidateBidirectionalChapCredentials(getDefaultAuthResponse, config)
			if err != nil {
				return fmt.Errorf("error with CHAP credentials: %v", err)
			}
			Logc(ctx).Debug("Using CHAP credentials")

			if isDefaultAuthTypeNone {
				lunsResponse, lunsResponseErr := clientAPI.LunList(ctx, "*")
				if lunsResponseErr != nil {
					return fmt.Errorf("error enumerating LUNs for SVM %v: %v", config.SVM, lunsResponseErr)
				}

				if len(lunsResponse) > 0 {
					return fmt.Errorf(
						"will not enable CHAP for SVM %v; %v existing LUNs would lose access",
						config.SVM, len(lunsResponse))
				}
			}

			err = clientAPI.IscsiInitiatorSetDefaultAuth(ctx, authType, chapCredentials.ChapUsername,
				chapCredentials.ChapInitiatorSecret, chapCredentials.ChapTargetUsername,
				chapCredentials.ChapTargetInitiatorSecret)
			if err != nil {
				return fmt.Errorf("error setting CHAP credentials: %v", err)
			}
			config.ChapUsername = chapCredentials.ChapUsername
			config.ChapInitiatorSecret = chapCredentials.ChapInitiatorSecret
			config.ChapTargetUsername = chapCredentials.ChapTargetUsername
			config.ChapTargetInitiatorSecret = chapCredentials.ChapTargetInitiatorSecret

		} else {
			if !isDefaultAuthTypeNone {
				return errors.New("default initiator's auth type is not 'none'")
			}
		}
	}
	return nil
}

func getDefaultIgroupName(driverContext tridentconfig.DriverContext, backendUUID string) string {
	if driverContext == tridentconfig.ContextCSI {
		return drivers.GetDefaultIgroupName(driverContext) + "-" + backendUUID
	} else {
		return drivers.GetDefaultIgroupName(driverContext)
	}
}

func ensureIGroupExists(ctx context.Context, clientAPI api.OntapAPI, igroupName, sanType string) error {
	err := clientAPI.IgroupCreate(ctx, igroupName, sanType, "linux")
	if err != nil {
		return fmt.Errorf("error creating igroup: %v", err)
	}
	return nil
}

// InitializeOntapDriver sets up the API client and performs all other initialization tasks
// that are common to all the ONTAP drivers. Use InitializeOntapDriverForGCNV when the
// backend is configured for GCNV ONTAP-mode (proxy transport) instead.
func InitializeOntapDriver(
	ctx context.Context, config *drivers.OntapStorageDriverConfig,
) (api.OntapAPI, error) {
	fields := LogFields{"Method": "InitializeOntapDriver", "Type": "ontap_common"}
	Logd(ctx, config.StorageDriverName,
		config.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> InitializeOntapDriver")
	defer Logd(ctx, config.StorageDriverName,
		config.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< InitializeOntapDriver")

	if config.StoragePrefix == nil {
		config.StoragePrefix = new(drivers.GetDefaultStoragePrefix(config.DriverContext))
	}

	// Splitting config.ManagementLIF with colon allows to provide managementLIF value as address:port format
	mgmtLIF := ""
	if network.IPv6Check(config.ManagementLIF) {
		// This is an IPv6 address
		mgmtLIF = strings.Split(config.ManagementLIF, "[")[1]
		mgmtLIF = strings.Split(mgmtLIF, "]")[0]
	} else {
		mgmtLIF = strings.Split(config.ManagementLIF, ":")[0]
	}

	addressesFromHostname, err := net.LookupHost(mgmtLIF)
	if err != nil {
		Logc(ctx).WithField("ManagementLIF", mgmtLIF).Error("Host lookup failed for ManagementLIF. ", err)
		return nil, err
	}

	Logc(ctx).WithFields(LogFields{
		"hostname":  mgmtLIF,
		"addresses": addressesFromHostname,
	}).Debug("Addresses found from ManagementLIF lookup.")

	// Get the API client
	client, err := InitializeOntapAPI(ctx, config)
	if err != nil {
		return nil, fmt.Errorf("could not create Data ONTAP API client: %v", err)
	}

	err = client.ValidateAPIVersion(ctx)
	if err != nil {
		return nil, err
	}

	// Log cluster node serial numbers if we can get them
	config.SerialNumbers, err = client.NodeListSerialNumbers(ctx)
	if err != nil {
		Logc(ctx).Warnf("Could not determine controller serial numbers. %v", err)
	} else {
		Logc(ctx).WithFields(LogFields{
			"serialNumbers": strings.Join(config.SerialNumbers, ","),
		}).Info("Controller serial numbers.")
	}

	return client, nil
}

// InitializeOntapDriverForGCNV initializes the ONTAP API client for GCNV ONTAP-mode backends.
// The transport parameter is the proxy round-tripper returned by initializeGCNVDriver.
// There is no management LIF, no DNS lookup, no ZAPI fallback.
func InitializeOntapDriverForGCNV(
	ctx context.Context, config *drivers.OntapStorageDriverConfig, transport http.RoundTripper,
) (api.OntapAPI, error) {
	fields := LogFields{"Method": "InitializeOntapDriverForGCNV", "Type": "ontap_common"}
	Logd(ctx, config.StorageDriverName,
		config.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> InitializeOntapDriverForGCNV")
	defer Logd(ctx, config.StorageDriverName,
		config.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< InitializeOntapDriverForGCNV")

	if config.StoragePrefix == nil {
		prefix := drivers.GetDefaultStoragePrefix(config.DriverContext)
		config.StoragePrefix = &prefix
	}

	ontapAPI, err := api.NewGcnvRestClientFromOntapConfig(ctx, config, transport)
	if err != nil {
		return nil, fmt.Errorf("could not create ONTAP API client via GCNV proxy: %v", err)
	}

	if err = ontapAPI.ValidateAPIVersion(ctx); err != nil {
		ontapAPI.Terminate()
		return nil, err
	}

	return ontapAPI, nil
}

// InitializeOntapAPI returns an ontap.Client ZAPI or REST client.  If the SVM isn't specified in the config
// file, this method attempts to derive the one to use.
func InitializeOntapAPI(
	ctx context.Context, config *drivers.OntapStorageDriverConfig,
) (api.OntapAPI, error) {
	var ontapAPI api.OntapAPI
	var err error

	useRESTValue := "<nil>"
	if config.UseREST != nil {
		useRESTValue = strconv.FormatBool(*config.UseREST)
	}
	useRESTSQLBypassValue := "<nil>"
	if config.UseRESTSQLBypass != nil {
		useRESTSQLBypassValue = strconv.FormatBool(*config.UseRESTSQLBypass)
	}
	fields := LogFields{
		"Method":           "InitializeOntapAPI",
		"Type":             "ontap_common",
		"useREST":          useRESTValue,
		"useRESTSQLBypass": useRESTSQLBypassValue,
	}
	Logd(ctx, config.StorageDriverName,
		config.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> InitializeOntapAPI")
	defer Logd(ctx, config.StorageDriverName,
		config.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< InitializeOntapAPI")

	// When running in Docker context we want to request MAX number of records from ZAPI for Volume, LUNs and Qtrees
	numRecords := api.DefaultZapiRecords
	if config.DriverContext == tridentconfig.ContextDocker {
		numRecords = api.MaxZapiRecords
	}

	// Initially, the 'ontapAPI' variable is set with a REST client.
	// Based on user-configured options, we either keep the REST client or override it with a ZAPI client.
	ontapAPI, err = api.NewRestClientFromOntapConfig(ctx, config)
	if err != nil {
		// The creation of a REST client may fail due to various reasons.
		// One of the primary reasons could be the lack of authorization for the REST client.
		// In such cases, we attempt to fall back to ZAPI.

		// In proxy mode (e.g. GCNV ONTAP-mode) ZAPI is never valid; fail fast with the REST error.
		if config.GCNVConfig != nil {
			return nil, fmt.Errorf("error creating ONTAP REST API client via proxy: %v", err)
		}

		msg := "Error creating ONTAP REST API client for initial call. Falling back to ZAPI."
		Logc(ctx).WithError(err).Error(msg)

		// If the user has set the useREST flag to true, return an error.
		if config.UseREST != nil && *config.UseREST == true {
			Logc(ctx).Error("useREST is set to true. Returning error, instead of falling back to ZAPI.")
			return nil, fmt.Errorf("error creating ONTAP REST API client: %v", err)
		}

		ontapAPI, err = api.NewZAPIClientFromOntapConfig(ctx, config, numRecords)
		if err != nil {
			return nil, fmt.Errorf("error creating ONTAP API client: %v", err)
		}

		Logc(ctx).WithField("Backend", config.BackendName).Info("Using ZAPI client")
		Logc(ctx).WithField("SVM", ontapAPI.SVMName()).Debug("Using SVM.")
		return ontapAPI, nil
	}

	ontapVer, err := ontapAPI.APIVersion(ctx, true)
	if err != nil {
		return nil, fmt.Errorf("error getting ONTAP version: %v", err)
	}
	Logc(ctx).WithField("ontapVersion", ontapVer).Debug("ONTAP version.")

	// Is the ONTAP version greater than or equal to "9.12.1"?
	IsRESTSupported, err := api.IsRESTSupported(ontapVer)
	if err != nil {
		return nil, err
	}

	// Is the ONTAP version greater than or equal to "9.15.1"?
	IsRESTSupportedDefault, err := api.IsRESTSupportedDefault(ontapVer)
	if err != nil {
		return nil, err
	}

	// Is the ONTAP version lesser than or equal to "9.99.x"?
	IsZAPISupported, err := api.IsZAPISupported(ontapVer)
	if err != nil {
		return nil, err
	}

	/*
		The following if-else code block is responsible for initializing the ONTAP API client
			based on the ONTAP version and user configuration (numbering here is analogous to the if-else block below):
		1. If the ONTAP version is below "9.12.1":
				A. REST calls are not supported by Trident. In this case, if the user has set the useREST flag to true,
					an error is returned.
				B. Otherwise, a ZAPI client is created by default, overriding the `ontapAPI` var,
					thereby discarding the previously created REST client above.
		2. If the ONTAP version lies between "9.12.1" and "9.15.1" (this section of code is mainly for backward compatibility):
				A. Existing or new users, who haven't set the useREST flag or set it to false, will use the ZAPI client by default,
					overriding the `ontapAPI` var, thereby discarding the previously created REST client above.
				B. If the user has set the useREST flag to true, the REST client created earlier is used.
		3. If the ONTAP version lies between "9.15.1" and "9.99.x":
				A. Both REST and ZAPI are supported. If the user has not set the useREST flag or set it to true,
					the REST client created earlier is used.
				B. If the user has set the useREST flag to false, a ZAPI client is created,
					overriding the `ontapAPI` var, thereby discarding the previously created REST client above.
		4. If the ONTAP version is greater than "9.99.x":
				A. ZAPI calls are not supported by ONTAP. In this case, if the user has set the useREST flag to false,
					an error is returned.
				B. Otherwise, the REST client created earlier is used by default.
	*/
	if !IsRESTSupported {
		if config.UseREST != nil && *config.UseREST == true {
			return nil, fmt.Errorf("ONTAP version is %s, trident does not support REST calls, please remove `useRest=true` from the backend config",
				ontapVer)
		} else {
			if ontapAPI, err = api.NewZAPIClientFromOntapConfig(ctx, config, numRecords); err != nil {
				return nil, fmt.Errorf("error creating ONTAP API client: %v", err)
			}
		}
	} else if !IsRESTSupportedDefault {
		if config.UseREST == nil || (config.UseREST != nil && *config.UseREST == false) {
			if ontapAPI, err = api.NewZAPIClientFromOntapConfig(ctx, config, numRecords); err != nil {
				return nil, fmt.Errorf("error creating ONTAP API client: %v", err)
			}
		}
	} else if IsZAPISupported {
		if config.UseREST != nil && *config.UseREST == false {
			ontapAPI, err = api.NewZAPIClientFromOntapConfig(ctx, config, numRecords)
			if err != nil {
				return nil, fmt.Errorf("error creating ONTAP API client: %v", err)
			}
		}
	} else {
		if config.UseREST != nil && *config.UseREST == false {
			return nil, fmt.Errorf("ONTAP version %s does not support ZAPI calls, please remove `useRest=false` from the backend config",
				ontapVer)
		}
	}

	fields = LogFields{
		"Backend": config.BackendName,
	}
	switch ontapAPI.(type) {
	case api.OntapAPIREST:
		Logc(ctx).WithFields(fields).Info("Using REST client")
	case api.OntapAPIZAPI:
		Logc(ctx).WithFields(fields).Info("Using ZAPI client")
	default:
		// We should never reach this point, but putting this here just in case.
		Logc(ctx).WithFields(fields).Warn("Unknown ONTAP API client type.")
	}

	Logc(ctx).WithField("SVM", ontapAPI.SVMName()).Debug("Using SVM.")
	return ontapAPI, nil
}

// ValidateSANDriver contains the validation logic shared between ontap-san and ontap-san-economy.
func ValidateSANDriver(
	ctx context.Context, config *drivers.OntapStorageDriverConfig, ips []string, iscsi iscsi.ISCSI,
) error {
	fields := LogFields{"Method": "ValidateSANDriver", "Type": "ontap_common"}
	Logd(ctx, config.StorageDriverName,
		config.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> ValidateSANDriver")
	defer Logd(ctx, config.StorageDriverName,
		config.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< ValidateSANDriver")

	// Specifying single DataLIF is no longer supported for iSCSI attachments. Please note multipathing should
	// be enabled by default.
	if config.DataLIF != "" {
		Logc(ctx).WithField("dataLIF", config.DataLIF).
			Warning("Specifying data LIF is no longer supported for SAN backends.")
	}

	switch config.DriverContext {
	case tridentconfig.ContextDocker:
		// Make sure this host is logged into the ONTAP iSCSI target
		if config.SANType == sa.ISCSI {
			err := iscsi.EnsureSessionsWithPortalDiscovery(ctx, ips)
			if err != nil {
				return fmt.Errorf("error establishing iSCSI session: %v", err)
			}
		} else if config.SANType == sa.FCP {
			return errors.New("trident does not support FCP in Docker plugin mode")
		}
	case tridentconfig.ContextCSI:
		// ontap-san-* drivers should all support publish enforcement with CSI; if the igroup is set
		// in the backend config, log a warning because it will not be used.
		if config.IgroupName != "" {
			Logc(ctx).WithField("igroup", config.IgroupName).
				Warning("Specifying an igroup is no longer supported for SAN backends in a CSI environment.")
		}
	}

	if config.SANType == sa.FCP && config.UseCHAP {
		return errors.New("CHAP is not supported with FCP protocol")
	}

	return nil
}

// ValidateNASDriver contains the validation logic shared between ontap-nas and ontap-nas-economy.
func ValidateNASDriver(
	ctx context.Context, api api.OntapAPI, config *drivers.OntapStorageDriverConfig,
) error {
	var dataLIFs []string
	var protocol string

	fields := LogFields{"Method": "ValidateNASDriver", "Type": "ontap_common"}
	Logd(ctx, config.StorageDriverName,
		config.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> ValidateNASDriver")
	defer Logd(ctx, config.StorageDriverName,
		config.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< ValidateNASDriver")

	isLuks, err := strconv.ParseBool(config.LUKSEncryption)
	if err != nil {
		return fmt.Errorf("could not parse LUKSEncryption from volume config into a boolean, got %v",
			config.LUKSEncryption)
	}
	if isLuks {
		return errors.New("ONTAP NAS drivers do not support LUKS encrypted volumes")
	}

	if config.NASType == sa.SMB {
		protocol = "cifs"
	} else {
		protocol = "nfs"
	}

	allDataLIFs, err := api.NetInterfaceGetDataLIFs(ctx, protocol)
	if err != nil {
		return err
	}

	// NAS-backends must only consider LIFs that are up.
	dataLIFs = allDataLIFs.Up().Addresses()
	if len(dataLIFs) == 0 {
		return fmt.Errorf("no NAS data LIFs found on SVM %s", api.SVMName())
	}
	Logc(ctx).WithField("dataLIFs", dataLIFs).Debug("Found NAS LIFs.")

	// If they didn't set a LIF to use in the config, we'll set it to the first NFS/SMB LIF we happen to find
	if config.DataLIF == "" {
		if network.IPv6Check(dataLIFs[0]) {
			config.DataLIF = "[" + dataLIFs[0] + "]"
		} else {
			config.DataLIF = dataLIFs[0]
		}
	} else {
		cleanDataLIF := sanitizeDataLIF(config.DataLIF)
		_, err := ValidateDataLIF(ctx, cleanDataLIF, dataLIFs)
		if err != nil {
			return fmt.Errorf("data LIF validation failed: %v", err)
		}
	}

	// Ensure config has a set of valid autoExportCIDRs
	if err := network.ValidateCIDRs(ctx, config.AutoExportCIDRs); err != nil {
		return fmt.Errorf("failed to validate auto-export CIDR(s): %w", err)
	}

	return nil
}

func ValidateStoragePrefix(storagePrefix string) error {
	// Ensure storage prefix is compatible with ONTAP
	matched, err := regexp.MatchString(`^$|^[a-zA-Z_.-][a-zA-Z0-9_.-]*$`, storagePrefix)
	if err != nil {
		err = fmt.Errorf("could not check storage prefix; %v", err)
	} else if !matched {
		err = errors.New(
			"storage prefix may only contain letters/digits/underscore/dash and must begin with letter/underscore/dash")
	}

	return err
}

// Enable space-allocation by default. If not enabled, Data ONTAP takes the LUNs offline
// when they're seen as full.
// see: https://github.com/NetApp/trident/issues/135
const DefaultSpaceAllocation = "true"

const (
	DefaultSpaceReserve                      = "none"
	DefaultSnapshotPolicy                    = "none"
	DefaultSnapshotReserve                   = "5"
	DefaultUnixPermissions                   = "---rwxrwxrwx"
	DefaultSnapshotDir                       = "false"
	DefaultExportPolicy                      = "default"
	DefaultSecurityStyleNFS                  = "unix"
	DefaultSecurityStyleSMB                  = "ntfs"
	DefaultNfsMountOptionsDocker             = "-o nfsvers=3"
	DefaultNfsMountOptionsKubernetes         = ""
	DefaultSplitOnClone                      = "false"
	DefaultCloneSplitDelay                   = 86400
	DefaultLuksEncryption                    = "false"
	DefaultMirroring                         = "false"
	DefaultLimitAggregateUsage               = ""
	DefaultLimitVolumeSize                   = ""
	DefaultLimitVolumePoolSize               = ""
	DefaultDenyNewVolumePools                = "false"
	DefaultTieringPolicy                     = ""
	DefaultSkipRecoveryQueue                 = "false"
	DefaultExt3FormatOptions                 = ""
	DefaultExt4FormatOptions                 = ""
	DefaultXfsFormatOptions                  = ""
	DefaultASAEncryption                     = "true"
	DefaultADAdminUser                       = ""
	DefaultOntapAutosizeMode                 = api.VolumeAutosizeModeOff
	DefaultOntapAutosizeGrowThresholdPercent = 85
	DefaultOntapAutosizeMaximumSize          = "20%"

	// Use of ONTAP's balanced placement algorithm varies by personality
	DefaultUseBalancedPlacementUnified       = "false"
	DefaultUseBalancedPlacementDisaggregated = "true"
)

func checkOntapAutosizeSupport(config *drivers.OntapStorageDriverConfig) error {
	if config.OntapAutosizePolicy == nil {
		return nil
	}

	if config.GCNVConfig != nil {
		return fmt.Errorf("ontapAutosize is not supported by GCNV ONTAP mode backends")
	}

	if config.StorageDriverName == tridentconfig.OntapSANStorageDriverName ||
		config.StorageDriverName == tridentconfig.OntapSANEconomyStorageDriverName {
		return nil
	}

	return fmt.Errorf("ontapAutosize is not supported by storage driver %s", config.StorageDriverName)
}

func populateAndValidateOntapAutosizeConfig(config *drivers.OntapStorageDriverConfig) error {

	if err := checkOntapAutosizeSupport(config); err != nil {
		return err
	}

	autosizeConfig := config.OntapAutosizePolicy
	if autosizeConfig == nil {
		return nil
	}
	if autosizeConfig.Mode == "" {
		autosizeConfig.Mode = DefaultOntapAutosizeMode
	} else {
		autosizeConfig.Mode = strings.ToLower(autosizeConfig.Mode)
	}
	if autosizeConfig.GrowThresholdPercent == nil {
		autosizeConfig.GrowThresholdPercent = convert.ToPtr(DefaultOntapAutosizeGrowThresholdPercent)
	}
	if autosizeConfig.MaximumSize == "" {
		autosizeConfig.MaximumSize = DefaultOntapAutosizeMaximumSize
	}

	// SAN economy LUNs share backing FlexVols whose size changes as the pool grows, so the
	// autosize maximum must be relative to the FlexVol size instead of a fixed capacity.
	if config.StorageDriverName == tridentconfig.OntapSANEconomyStorageDriverName &&
		!strings.HasSuffix(autosizeConfig.MaximumSize, "%") {
		return fmt.Errorf("invalid ontapAutosize maximumSize %q; storage driver %s requires a percentage value",
			autosizeConfig.MaximumSize, config.StorageDriverName)
	}

	if autosizeConfig.Mode != api.VolumeAutosizeModeGrow && autosizeConfig.Mode != api.VolumeAutosizeModeOff {
		return fmt.Errorf("invalid ontapAutosize mode %q; supported values are %q and %q",
			autosizeConfig.Mode, api.VolumeAutosizeModeOff, api.VolumeAutosizeModeGrow)
	}

	if *autosizeConfig.GrowThresholdPercent < 2 || *autosizeConfig.GrowThresholdPercent > 99 {
		return fmt.Errorf("invalid ontapAutosize growThresholdPercent %d; value must be between 2 and 99",
			*autosizeConfig.GrowThresholdPercent)
	}

	if err := validateOntapAutosizeMaximum(autosizeConfig.MaximumSize); err != nil {
		return err
	}

	return nil
}

// validateOntapAutosizeMaximum accepts either a positive integer percentage (for example "20%")
// or a Kubernetes storage quantity (for example "1.5Gi" or a raw byte count).
func validateOntapAutosizeMaximum(value string) error {
	if strings.HasSuffix(value, "%") {
		if matched, _ := regexp.MatchString(`^[1-9][0-9]*%$`, value); !matched {
			return fmt.Errorf("invalid ontapAutosize maximumSize %q; value must be a positive integer percentage",
				value)
		}
		if _, err := strconv.ParseUint(strings.TrimSuffix(value, "%"), 10, 64); err != nil {
			return fmt.Errorf("invalid ontapAutosize maximumSize %q: %w", value, err)
		}
		return nil
	}

	_, err := parseOntapAutosizeMaximumBytes(value)
	if err != nil {
		return fmt.Errorf("invalid ontapAutosize maximumSize %q; value must be a positive integer percentage or a Kubernetes storage quantity: %w",
			value, err)
	}

	return nil
}

func parseOntapAutosizeMaximumBytes(value string) (uint64, error) {
	quantity, err := resource.ParseQuantity(value)
	if err != nil {
		return 0, err
	}
	if quantity.Sign() <= 0 {
		return 0, fmt.Errorf("size must be greater than 0")
	}

	sizeBytes, err := convert.Int64ToUint64(quantity.Value())
	if err != nil {
		return 0, fmt.Errorf("size is out of range: %w", err)
	}
	return sizeBytes, nil
}

// calculateOntapAutosizeMaximum converts a percentage or quantity into an absolute autosize ceiling.
// The configured maximum must cover the requested base size, and the resolved value is then floored
// at the live FlexVol size because ONTAP rejects an autosize maximum below the current volume size.
func calculateOntapAutosizeMaximum(baseFlexvolBytes, floorFlexvolBytes uint64, maximumSize string) (uint64, error) {
	if strings.HasSuffix(maximumSize, "%") {
		percentage, err := strconv.ParseUint(strings.TrimSuffix(maximumSize, "%"), 10, 64)
		if err != nil || percentage == 0 {
			return 0, fmt.Errorf("invalid ontapAutosize maximumSize %q", maximumSize)
		}

		if baseFlexvolBytes > 0 && percentage > math.MaxUint64/baseFlexvolBytes {
			return 0, fmt.Errorf("ontapAutosize maximumSize %q is too large", maximumSize)
		}
		growth := baseFlexvolBytes * percentage / 100
		if growth > math.MaxUint64-baseFlexvolBytes {
			return 0, fmt.Errorf("ontapAutosize maximumSize %q is too large", maximumSize)
		}

		maximum := baseFlexvolBytes + growth
		if maximum < floorFlexvolBytes {
			maximum = floorFlexvolBytes
		}
		return maximum, nil
	}

	maximum, err := parseOntapAutosizeMaximumBytes(maximumSize)
	if err != nil {
		return 0, fmt.Errorf("convert ontapAutosize maximumSize %q to bytes: %w", maximumSize, err)
	}
	if maximum < baseFlexvolBytes {
		return 0, fmt.Errorf("ontapAutosize maximum %d bytes is below required FlexVol size %d bytes",
			maximum, baseFlexvolBytes)
	}
	if maximum < floorFlexvolBytes {
		maximum = floorFlexvolBytes
	}
	return maximum, nil
}

// resolveOntapAutosizePolicy evaluates a backend autosize policy for a specific FlexVol size.
func resolveOntapAutosizePolicy(
	config *drivers.OntapAutosizeConfig, baseFlexvolBytes, floorFlexvolBytes uint64,
) (*api.VolumeAutosizePolicy, error) {
	if config == nil {
		return nil, nil
	}

	autosizePolicy := &api.VolumeAutosizePolicy{Mode: config.Mode}
	if config.Mode == api.VolumeAutosizeModeOff {
		return autosizePolicy, nil
	}
	if config.GrowThresholdPercent == nil {
		return nil, fmt.Errorf("ontapAutosize growThresholdPercent is required when mode is %s", config.Mode)
	}

	maximum, err := calculateOntapAutosizeMaximum(baseFlexvolBytes, floorFlexvolBytes, config.MaximumSize)
	if err != nil {
		return nil, err
	}
	autosizePolicy.GrowThresholdPercent = *config.GrowThresholdPercent
	autosizePolicy.MaximumSizeBytes = maximum
	return autosizePolicy, nil
}

// limitOntapAutosizeMaximum keeps autosize from growing a FlexVol past limitBytes. The limited maximum
// never goes below floorBytes, which must cover both the live FlexVol size and any size Trident is
// about to set, because ONTAP rejects a maximum below the current volume size.
func limitOntapAutosizeMaximum(
	ctx context.Context, autosizePolicy *api.VolumeAutosizePolicy, limitBytes, floorBytes uint64,
) {
	if autosizePolicy == nil ||
		autosizePolicy.Mode != api.VolumeAutosizeModeGrow ||
		autosizePolicy.MaximumSizeBytes <= limitBytes {
		return
	}
	requestedBytes := autosizePolicy.MaximumSizeBytes
	autosizePolicy.MaximumSizeBytes = max(limitBytes, floorBytes)
	Logc(ctx).WithFields(LogFields{
		"requestedMaximumBytes": requestedBytes,
		"limitBytes":            limitBytes,
		"floorBytes":            floorBytes,
		"maximumBytes":          autosizePolicy.MaximumSizeBytes,
	}).Debug("Limited ONTAP autosize maximum to the volume size limit.")
}

// applyOntapAutosizePolicy writes a policy when one is configured.
func applyOntapAutosizePolicy(
	ctx context.Context, client api.OntapAPI, flexvol, volumeUUID string, autosizePolicy *api.VolumeAutosizePolicy,
) error {
	if autosizePolicy == nil {
		return nil
	}
	if err := client.VolumeSetAutosizePolicy(ctx, flexvol, volumeUUID, *autosizePolicy); err != nil {
		return fmt.Errorf("apply ONTAP autosize to volume %s: %w", flexvol, err)
	}
	return nil
}

// applyOntapAutosizePolicyToClone applies the backend's autosize policy to a newly created FlexClone.
//
// When ONTAP creates a FlexClone, the clone starts with the same autosize settings as its source
// volume, which may differ from the backend's policy. This function:
//  1. Looks up the clone to get its UUID and current size.
//  2. Computes the autosize maximum from the clone's size, not the source's.
//  3. Applies the resulting policy to the clone.
//  4. Records the clone's UUID in cloneVolConfig.
func applyOntapAutosizePolicyToClone(
	ctx context.Context, client api.OntapAPI, cloneVolConfig *storage.VolumeConfig,
	config *drivers.OntapAutosizeConfig,
) error {
	name := cloneVolConfig.InternalName
	cloneFlexvol, err := client.VolumeInfo(ctx, name)
	if err != nil {
		return fmt.Errorf("get clone volume %s: %w", name, err)
	}
	if cloneFlexvol == nil {
		return fmt.Errorf("clone volume %s not found after reaching the desired state", name)
	}
	cloneSize, err := convert.ToUint64(cloneFlexvol.Size)
	if err != nil {
		return fmt.Errorf("parse clone volume %s size: %w", name, err)
	}
	autosizePolicy, err := resolveOntapAutosizePolicy(config, cloneSize, cloneSize)
	if err != nil {
		return err
	}
	if err = applyOntapAutosizePolicy(ctx, client, name, cloneFlexvol.UUID, autosizePolicy); err != nil {
		return err
	}
	cloneVolConfig.BackendVolumeID = cloneFlexvol.UUID
	return nil
}

// ontapAutosizeFromVolConfig rebuilds the saved policy. Empty mode means no policy was saved.
func ontapAutosizeFromVolConfig(volConfig *storage.VolumeConfig) (*drivers.OntapAutosizeConfig, error) {
	if volConfig.OntapAutosizeMode == "" {
		return nil, nil
	}

	config := &drivers.OntapAutosizeConfig{
		Mode:        volConfig.OntapAutosizeMode,
		MaximumSize: volConfig.OntapAutosizeMaximumSize,
	}
	if volConfig.OntapAutosizeGrowThresholdPercent == "" {
		return config, nil
	}
	// VolumeConfig persists the threshold as a string, so convert it back to an integer when loading.
	threshold, err := convert.ToPositiveInt(volConfig.OntapAutosizeGrowThresholdPercent)
	if err != nil {
		return nil, fmt.Errorf("parse saved ontapAutosize growThresholdPercent %q: %w",
			volConfig.OntapAutosizeGrowThresholdPercent, err)
	}
	config.GrowThresholdPercent = &threshold
	return config, nil
}

// saveOntapAutosizeOnVolConfig records a policy in its configured form. A nil policy clears it.
func saveOntapAutosizeOnVolConfig(volConfig *storage.VolumeConfig, config *drivers.OntapAutosizeConfig) {
	volConfig.OntapAutosizeMode = ""
	volConfig.OntapAutosizeGrowThresholdPercent = ""
	volConfig.OntapAutosizeMaximumSize = ""
	if config == nil {
		return
	}
	// VolumeConfig persists the threshold as a string, so serialize the integer before saving.
	volConfig.OntapAutosizeMode = config.Mode
	if config.GrowThresholdPercent != nil {
		volConfig.OntapAutosizeGrowThresholdPercent = strconv.Itoa(*config.GrowThresholdPercent)
	}
	volConfig.OntapAutosizeMaximumSize = config.MaximumSize
}

// PopulateConfigurationDefaults fills in default values for configuration settings if not supplied in the config file.
// This function is used by Unified and AFX personalities.
func PopulateConfigurationDefaults(
	ctx context.Context, config *drivers.OntapStorageDriverConfig, ontapi api.OntapAPI,
) error {
	fields := LogFields{"Method": "PopulateConfigurationDefaults", "Type": "ontap_common"}
	Logd(ctx, config.StorageDriverName,
		config.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> PopulateConfigurationDefaults")
	defer Logd(ctx, config.StorageDriverName,
		config.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< PopulateConfigurationDefaults")

	var err error

	if config.OntapAutosizePolicy != nil && ontapi != nil && ontapi.IsDisaggregated() {
		return errors.New("ontapAutosize is not supported by disaggregated ONTAP backends")
	}

	if err = populateAndValidateOntapAutosizeConfig(config); err != nil {
		return err
	}

	// Ensure the default volume size is valid, using a "default default" of 1G if not set
	if config.Size == "" {
		config.Size = drivers.DefaultVolumeSize
	} else {
		_, err := capacity.ToBytes(config.Size)
		if err != nil {
			return fmt.Errorf("invalid config value for default volume size: %v", err)
		}
	}

	if config.SpaceAllocation == "" {
		config.SpaceAllocation = DefaultSpaceAllocation
	}

	if config.SpaceReserve == "" {
		config.SpaceReserve = DefaultSpaceReserve
	}

	if config.SnapshotPolicy == "" {
		config.SnapshotPolicy = DefaultSnapshotPolicy
	}

	if config.SnapshotReserve == "" {
		if config.SnapshotPolicy == "none" {
			config.SnapshotReserve = ""
		} else {
			config.SnapshotReserve = DefaultSnapshotReserve
		}
	}

	// If snapshotDir is provided, ensure it is lower case
	snapDir := DefaultSnapshotDir
	if config.SnapshotDir != "" {
		if snapDir, err = convert.ToFormattedBool(config.SnapshotDir); err != nil {
			Logc(ctx).WithError(err).Errorf("Invalid boolean value for snapshotDir: %v.", config.SnapshotDir)
			return fmt.Errorf("invalid boolean value for snapshotDir: %v", err)
		}
	}
	config.SnapshotDir = snapDir

	if config.DenyNewVolumePools == "" {
		config.DenyNewVolumePools = DefaultDenyNewVolumePools
	} else {
		if _, err = strconv.ParseBool(config.DenyNewVolumePools); err != nil {
			return fmt.Errorf("invalid boolean value for denyNewVolumePools: %v", err)
		}
	}

	if config.DriverContext != tridentconfig.ContextCSI {
		config.AutoExportPolicy = false
	}

	if config.AutoExportPolicy {
		config.ExportPolicy = "<automatic>"
	} else if config.ExportPolicy == "" {
		config.ExportPolicy = DefaultExportPolicy
	}

	if config.NfsMountOptions == "" {
		switch config.DriverContext {
		case tridentconfig.ContextDocker:
			config.NfsMountOptions = DefaultNfsMountOptionsDocker
		default:
			config.NfsMountOptions = DefaultNfsMountOptionsKubernetes
		}
	}

	if config.SplitOnClone == "" {
		config.SplitOnClone = DefaultSplitOnClone
	} else {
		_, err := strconv.ParseBool(config.SplitOnClone)
		if err != nil {
			return fmt.Errorf("invalid boolean value for splitOnClone: %v", err)
		}
	}

	if config.CloneSplitDelay == "" {
		config.CloneSplitDelay = strconv.FormatInt(DefaultCloneSplitDelay, 10)
	} else if v, err := convert.ToPositiveInt64(config.CloneSplitDelay); err != nil || v <= 0 {
		return fmt.Errorf("invalid value for cloneSplitDelay: %v", config.CloneSplitDelay)
	}

	if config.StorageAPITimeout != "" {
		if _, err = api.StorageAPITimeoutFromOntapConfig(config); err != nil {
			return err
		}
	}

	if config.FileSystemType == "" {
		config.FileSystemType = drivers.DefaultFileSystemType
	}

	if config.FormatOptions == "" {
		switch config.FileSystemType {
		case "ext3":
			config.FormatOptions = DefaultExt3FormatOptions
		case "ext4":
			config.FormatOptions = DefaultExt4FormatOptions
		case "xfs":
			config.FormatOptions = DefaultXfsFormatOptions
		}
	}

	if config.LUKSEncryption == "" {
		config.LUKSEncryption = DefaultLuksEncryption
	}

	if config.Mirroring == "" {
		config.Mirroring = DefaultMirroring
	}

	if config.TieringPolicy == "" {
		config.TieringPolicy = DefaultTieringPolicy
	}

	if config.SkipRecoveryQueue == "" {
		config.SkipRecoveryQueue = DefaultSkipRecoveryQueue
	}

	if len(config.AutoExportCIDRs) == 0 {
		config.AutoExportCIDRs = []string{"0.0.0.0/0", "::/0"}
	}

	if len(config.FlexGroupAggregateList) == 0 {
		config.FlexGroupAggregateList = []string{}
	}

	if config.SANType == "" {
		config.SANType = sa.ISCSI
	} else {
		config.SANType = strings.ToLower(config.SANType)
	}

	// If NASType is not provided in the backend config, default to NFS
	if config.NASType == "" {
		config.NASType = sa.NFS
	}

	if config.ADAdminUser == "" {
		config.ADAdminUser = DefaultADAdminUser
	}

	switch config.NASType {
	case sa.SMB:
		if config.SecurityStyle == "" {
			config.SecurityStyle = DefaultSecurityStyleSMB
		}
		// SMB supports "mixed" and "ntfs" security styles.
		// ONTAP supports unix permissions only with security style "mixed" on SMB volume.
		if config.SecurityStyle == "mixed" {
			if config.UnixPermissions == "" {
				config.UnixPermissions = DefaultUnixPermissions
			}
		} else {
			config.UnixPermissions = ""
		}
	case sa.NFS:
		if config.UnixPermissions == "" {
			config.UnixPermissions = DefaultUnixPermissions
		}
		if config.SecurityStyle == "" {
			config.SecurityStyle = DefaultSecurityStyleNFS
		}
	}

	if config.NameTemplate != "" {
		config.NameTemplate = ensureUniquenessInNameTemplate(config.NameTemplate)
	}

	if config.UseBalancedPlacement == "" {
		config.UseBalancedPlacement = DefaultUseBalancedPlacementUnified

		// Always use balanced placement for AFX if possible.
		afx := ontapi.IsDisaggregated() && !ontapi.IsSANOptimized()
		if afx && ontapi.SupportsFeature(ctx, api.BalancedPlacement) {
			config.UseBalancedPlacement = DefaultUseBalancedPlacementDisaggregated
		}
	}

	logFields := LogFields{
		"SpaceAllocation":        config.SpaceAllocation,
		"SpaceReserve":           config.SpaceReserve,
		"SnapshotPolicy":         config.SnapshotPolicy,
		"SnapshotReserve":        config.SnapshotReserve,
		"UnixPermissions":        config.UnixPermissions,
		"SnapshotDir":            config.SnapshotDir,
		"ExportPolicy":           config.ExportPolicy,
		"SecurityStyle":          config.SecurityStyle,
		"NfsMountOptions":        config.NfsMountOptions,
		"SplitOnClone":           config.SplitOnClone,
		"CloneSplitDelay":        config.CloneSplitDelay,
		"FileSystemType":         config.FileSystemType,
		"Encryption":             config.Encryption,
		"LUKSEncryption":         config.LUKSEncryption,
		"Mirroring":              config.Mirroring,
		"LimitAggregateUsage":    config.LimitAggregateUsage,
		"LimitVolumeSize":        config.LimitVolumeSize,
		"LimitVolumePoolSize":    config.LimitVolumePoolSize,
		"DenyNewVolumePools":     config.DenyNewVolumePools,
		"Size":                   config.Size,
		"TieringPolicy":          config.TieringPolicy,
		"AutoExportPolicy":       config.AutoExportPolicy,
		"AutoExportCIDRs":        config.AutoExportCIDRs,
		"FlexgroupAggregateList": config.FlexGroupAggregateList,
		"ADAdminUser":            config.ADAdminUser,
		"NameTemplate":           config.NameTemplate,
		"UseBalancedPlacement":   config.UseBalancedPlacement,
	}

	if config.StoragePrefix != nil {
		logFields["StoragePrefix"] = *config.StoragePrefix
	}

	Logc(ctx).WithFields(logFields).Debugf("Configuration defaults")

	return nil
}

// PopulateASAConfigurationDefaults fills in default values for configuration settings if not supplied in the config
// file.  This function uses defaults appropriate for ONTAP's All-SAN Array personality.
func PopulateASAConfigurationDefaults(ctx context.Context, config *drivers.OntapStorageDriverConfig) error {
	fields := LogFields{"Method": "PopulateASAConfigurationDefaults", "Type": "ontap_common"}
	Logd(ctx, config.StorageDriverName,
		config.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> PopulateASAConfigurationDefaults")
	defer Logd(ctx, config.StorageDriverName,
		config.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< PopulateASAConfigurationDefaults")

	if config.OntapAutosizePolicy != nil {
		return fmt.Errorf("ontapAutosize is not supported by SAN-optimized/ASA r2 storage backends")
	}

	var err error

	// Ensure the default volume size is valid, using a "default default" of 1G if not set
	if config.Size == "" {
		config.Size = drivers.DefaultVolumeSize
	} else {
		if _, err = capacity.ToBytes(config.Size); err != nil {
			return fmt.Errorf("invalid value for default volume size: %v", err)
		}
	}

	if config.StoragePrefix == nil {
		config.StoragePrefix = new(drivers.GetDefaultStoragePrefix(config.DriverContext))
	}

	if config.SpaceAllocation == "" {
		config.SpaceAllocation = DefaultSpaceAllocation
	}

	if config.SpaceReserve == "" {
		config.SpaceReserve = DefaultSpaceReserve
	}

	if config.SnapshotPolicy == "" {
		config.SnapshotPolicy = DefaultSnapshotPolicy
	}

	if config.Encryption == "" {
		config.Encryption = DefaultASAEncryption
	}

	if config.SplitOnClone == "" {
		config.SplitOnClone = DefaultSplitOnClone
	} else {
		if _, err = strconv.ParseBool(config.SplitOnClone); err != nil {
			return fmt.Errorf("invalid boolean value for splitOnClone: %v", err)
		}
	}

	if config.CloneSplitDelay == "" {
		config.CloneSplitDelay = strconv.FormatInt(DefaultCloneSplitDelay, 10)
	} else if v, err := convert.ToPositiveInt64(config.CloneSplitDelay); err != nil || v <= 0 {
		return fmt.Errorf("invalid value for cloneSplitDelay: %v", config.CloneSplitDelay)
	}

	if config.StorageAPITimeout != "" {
		if _, err = api.StorageAPITimeoutFromOntapConfig(config); err != nil {
			return err
		}
	}

	if config.FileSystemType == "" {
		config.FileSystemType = drivers.DefaultFileSystemType
	}

	if config.FormatOptions == "" {
		switch config.FileSystemType {
		case "ext3":
			config.FormatOptions = DefaultExt3FormatOptions
		case "ext4":
			config.FormatOptions = DefaultExt4FormatOptions
		case "xfs":
			config.FormatOptions = DefaultXfsFormatOptions
		}
	}

	if config.LUKSEncryption == "" {
		config.LUKSEncryption = DefaultLuksEncryption
	}

	if config.Mirroring == "" {
		config.Mirroring = DefaultMirroring
	}

	if config.TieringPolicy == "" {
		config.TieringPolicy = DefaultTieringPolicy
	}

	if config.SkipRecoveryQueue == "" {
		config.SkipRecoveryQueue = DefaultSkipRecoveryQueue
	}

	if config.SANType == "" {
		config.SANType = sa.ISCSI
	} else {
		config.SANType = strings.ToLower(config.SANType)
	}

	if config.NameTemplate != "" {
		config.NameTemplate = ensureUniquenessInNameTemplate(config.NameTemplate)
	}

	Logc(ctx).WithFields(LogFields{
		"StoragePrefix":       *config.StoragePrefix,
		"SpaceAllocation":     config.SpaceAllocation,
		"SpaceReserve":        config.SpaceReserve,
		"SnapshotPolicy":      config.SnapshotPolicy,
		"SnapshotReserve":     config.SnapshotReserve,
		"SplitOnClone":        config.SplitOnClone,
		"CloneSplitDelay":     config.CloneSplitDelay,
		"FileSystemType":      config.FileSystemType,
		"Encryption":          config.Encryption,
		"LUKSEncryption":      config.LUKSEncryption,
		"Mirroring":           config.Mirroring,
		"LimitAggregateUsage": config.LimitAggregateUsage,
		"LimitVolumeSize":     config.LimitVolumeSize,
		"Size":                config.Size,
		"TieringPolicy":       config.TieringPolicy,
		"NameTemplate":        config.NameTemplate,
		"SkipRecoveryQueue":   config.SkipRecoveryQueue,
		"SANType":             config.SANType,
		"FormatOptions":       config.FormatOptions,
	}).Debugf("Configuration defaults")

	return nil
}

func checkAggregateLimitsForFlexvol(
	ctx context.Context, flexvol string, requestedSizeInt uint64, config drivers.OntapStorageDriverConfig,
	client api.OntapAPI,
) error {
	volInfo, err := client.VolumeInfo(ctx, flexvol)
	if err != nil {
		return err
	}

	if len(volInfo.Aggregates) < 1 {
		return fmt.Errorf("aggregate info not available from Flexvol %s", flexvol)
	}

	return checkAggregateLimits(ctx, volInfo.Aggregates[0], volInfo.SpaceReserve, requestedSizeInt, config,
		client)
}

func checkAggregateLimits(
	ctx context.Context, aggregate, spaceReserve string, requestedSizeInt uint64,
	config drivers.OntapStorageDriverConfig, client api.OntapAPI,
) error {
	if aggregate == managedStoragePoolName {
		Logc(ctx).Debug("Skipping aggregate limit checks for disaggregated storage")
		return nil // No-op for dummy storage pool aggregates
	}

	requestedSize := float64(requestedSizeInt)

	limitAggregateUsage := config.LimitAggregateUsage
	limitAggregateUsage = strings.Replace(limitAggregateUsage, "%", "", -1) // strip off any %

	Logc(ctx).WithFields(LogFields{
		"aggregate":           aggregate,
		"requestedSize":       requestedSize,
		"limitAggregateUsage": limitAggregateUsage,
	}).Debugf("Checking aggregate limits")

	if limitAggregateUsage == "" {
		Logc(ctx).Debugf("No limits specified")
		return nil
	}

	if aggregate == "" {
		return errors.New("aggregate not provided, cannot check aggregate provisioning limits")
	}

	// lookup aggregate
	SVMAggregateSpaceList, aggrSpaceErr := client.GetSVMAggregateSpace(ctx, aggregate)
	if aggrSpaceErr != nil {
		return aggrSpaceErr
	}

	for _, aggrSpace := range SVMAggregateSpaceList {

		if limitAggregateUsage != "" {
			percentLimit, parseErr := strconv.ParseFloat(limitAggregateUsage, 64)
			if parseErr != nil {
				return parseErr
			}

			usedIncludingSnapshotReserve := float64(aggrSpace.Used())
			aggregateSize := float64(aggrSpace.Size())

			spaceReserveIsThick := false
			if spaceReserve == "volume" {
				spaceReserveIsThick = true
			}

			if spaceReserveIsThick {
				// we SHOULD include the requestedSize in our computation
				percentUsedWithRequest := ((usedIncludingSnapshotReserve + requestedSize) / aggregateSize) * 100.0
				Logc(ctx).WithFields(LogFields{
					"percentUsedWithRequest": percentUsedWithRequest,
					"percentLimit":           percentLimit,
					"spaceReserve":           spaceReserve,
				}).Debugf("Checking usage percentage limits")

				if percentUsedWithRequest >= percentLimit {
					errorMessage := fmt.Sprintf("aggregate usage of %.2f %% would exceed the limit of %.2f %%",
						percentUsedWithRequest, percentLimit)
					return errors.New(errorMessage)
				}
			} else {
				// we should NOT include the requestedSize in our computation
				percentUsedWithoutRequest := ((usedIncludingSnapshotReserve) / aggregateSize) * 100.0
				Logc(ctx).WithFields(LogFields{
					"percentUsedWithoutRequest": percentUsedWithoutRequest,
					"percentLimit":              percentLimit,
					"spaceReserve":              spaceReserve,
				}).Debugf("Checking usage percentage limits")

				if percentUsedWithoutRequest >= percentLimit {
					errorMessage := fmt.Sprintf("aggregate usage of %.2f %% exceeds the limit of %.2f %%",
						percentUsedWithoutRequest, percentLimit)
					return errors.New(errorMessage)
				}
			}
		}

		Logc(ctx).Debugf("Request within specicifed limits, going to create.")
		return nil
	}

	return errors.New("could not find aggregate, cannot check aggregate provisioning limits for " + aggregate)
}

func GetVolumeSize(sizeBytes uint64, poolDefaultSizeBytes string) uint64 {
	if sizeBytes == 0 {
		defaultSize, _ := capacity.ToBytes(poolDefaultSizeBytes)
		sizeBytes, _ = convert.ToUint64(defaultSize)
	}
	if sizeBytes < MinimumVolumeSizeBytes {
		Log().Infof("Requested size %v is too small. Setting volume size to the minimum allowable %v.", sizeBytes,
			MinimumVolumeSizeBytes)
		sizeBytes = MinimumVolumeSizeBytes
	}

	return sizeBytes
}

// CheckVolumePoolSizeLimits checks if a volume pool size limit has been set.
func CheckVolumePoolSizeLimits(
	ctx context.Context, requestedSize uint64, config *drivers.OntapStorageDriverConfig,
) (bool, uint64, error) {
	// If the user specified a limit for volume pool size, parse and enforce it
	limitVolumePoolSize := config.LimitVolumePoolSize
	Logc(ctx).WithFields(LogFields{
		"limitVolumePoolSize": limitVolumePoolSize,
	}).Debugf("Limits")

	if limitVolumePoolSize == "" {
		Logc(ctx).Debugf("No limits specified, not limiting volume pool size")
		return false, 0, nil
	}

	var volumePoolSizeLimit uint64
	volumePoolSizeLimitStr, parseErr := capacity.ToBytes(limitVolumePoolSize)
	if parseErr != nil {
		return false, 0, fmt.Errorf("error parsing limitVolumePoolSize: %v", parseErr)
	}
	volumePoolSizeLimit, _ = convert.ToUint64(volumePoolSizeLimitStr)

	Logc(ctx).WithFields(LogFields{
		"limitVolumePoolSize": limitVolumePoolSize,
		"volumePoolSizeLimit": volumePoolSizeLimit,
		"requestedSizeBytes":  requestedSize,
	}).Debugf("Comparing pool limits")

	// Check whether pool size limit would prevent *any* Flexvol from working
	if requestedSize > volumePoolSizeLimit {
		return true, volumePoolSizeLimit, errors.UnsupportedCapacityRangeError(fmt.Errorf(
			"requested size: %d > the pool size limit: %d", requestedSize, volumePoolSizeLimit))
	}

	return true, volumePoolSizeLimit, nil
}

func GetSnapshotReserve(snapshotPolicy, snapshotReserve string) (int, error) {
	if snapshotReserve != "" {
		// snapshotReserve defaults to "", so if it is explicitly set
		// (either in config or create options), honor the value.
		snapshotReserve, err := convert.ToPositiveInt(snapshotReserve)
		if err != nil {
			return api.NumericalValueNotSet, err
		}
		return snapshotReserve, nil
	} else {
		// If snapshotReserve isn't set, then look at snapshotPolicy.  If the policy is "none",
		// return 0.  Otherwise return -1, indicating that ONTAP should use its own default value.
		if snapshotPolicy == "none" || snapshotPolicy == "" {
			return 0, nil
		} else {
			snapshotReserve, err := convert.ToPositiveInt(DefaultSnapshotReserve)
			if err != nil {
				return api.NumericalValueNotSet, err
			}
			return snapshotReserve, nil
		}
	}
}

const MSecPerHour = 1000 * 60 * 60 // millis * seconds * minutes

// refreshDynamicTelemetry updates dynamic telemetry fields before EMS heartbeat transmission
func refreshDynamicTelemetry(ctx context.Context, driver StorageDriver) {
	// Get the current telemetry object from the driver
	telemetry := driver.GetTelemetry()
	if telemetry == nil {
		Logc(ctx).Debug("No telemetry object found for dynamic refresh.")
		return
	}

	// Update dynamic fields using registered updaters (from CSI helper)
	tridentconfig.UpdateDynamicTelemetry(ctx, &telemetry.Telemetry)

	Logc(ctx).WithFields(LogFields{
		"driver":                driver.Name(),
		"svm":                   telemetry.SVM,
		"platformUID":           telemetry.PlatformUID,
		"platformNodeCount":     telemetry.PlatformNodeCount,
		"platformVersion":       telemetry.PlatformVersion,
		"tridentProtectVersion": telemetry.TridentProtectVersion,
	}).Debug("Dynamic telemetry refresh completed.")
}

// EMSHeartbeat logs an ASUP message on a timer
// view them via filer::> event log show -severity NOTICE
func EMSHeartbeat(ctx context.Context, driver StorageDriver) {
	// Refresh dynamic telemetry fields before sending heartbeat
	refreshDynamicTelemetry(ctx, driver)

	// log an informational message on a timer
	hostname, err := os.Hostname()
	if err != nil {
		Logc(ctx).Warnf("Could not determine hostname. %v", err)
		hostname = "unknown"
	}

	message, _ := json.Marshal(driver.GetTelemetry())

	driver.GetAPI().EmsAutosupportLog(ctx, driver.Name(), strconv.Itoa(drivers.ConfigVersion), false, "heartbeat",
		hostname, string(message), 1, tridentconfig.OrchestratorName, 5)
}

// RestoreSnapshot restores a volume (in place) from a snapshot.
func RestoreSnapshot(
	ctx context.Context, snapConfig *storage.SnapshotConfig, config *drivers.OntapStorageDriverConfig,
	client api.OntapAPI,
) error {
	internalSnapName := snapConfig.InternalName
	internalVolName := snapConfig.VolumeInternalName

	fields := LogFields{
		"Method":       "RestoreSnapshot",
		"Type":         "ontap_common",
		"snapshotName": internalSnapName,
		"volumeName":   internalVolName,
	}
	Logd(ctx, config.StorageDriverName,
		config.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> RestoreSnapshot")
	defer Logd(ctx, config.StorageDriverName,
		config.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< RestoreSnapshot")

	if err := client.SnapshotRestoreVolume(ctx, internalSnapName, internalVolName); err != nil {
		return err
	}

	Logc(ctx).WithFields(LogFields{
		"snapshotName": internalSnapName,
		"volumeName":   internalVolName,
	}).Debug("Restored snapshot.")

	return nil
}

const (
	// snapshotDeleteRetryInitial is the first silence after a busy or SnapMirror-held delete
	// when cloneSplitDelay is the default or longer. A shorter cloneSplitDelay does not arm
	// this gate, so each caller retry issues the storage delete.
	snapshotDeleteRetryInitial = 5 * time.Minute
	// snapshotDeleteRetryMax caps the backoff so a stuck snapshot is not deleted on every retry.
	snapshotDeleteRetryMax = time.Hour
)

// snapshotDeleteHold is stored in cloneSplitTimers.
// splitAfter paces clone splits. deleteAfter paces snapshot DELETE calls.
type snapshotDeleteHold struct {
	splitAfter    time.Time
	deleteAfter   time.Time
	deleteBackoff time.Duration
	cause         error
}

func heldSnapshotError(snapConfig *storage.SnapshotConfig, cause error) error {
	if cause != nil {
		return errors.WrapWithSnapshotBusyError(cause, "")
	}
	return errors.SnapshotBusyError("snapshot %s backing volume %s is busy",
		snapConfig.InternalName, snapConfig.VolumeInternalName)
}

func loadSnapshotDeleteHold(cloneSplitTimers *sync.Map, snapshotID string) (snapshotDeleteHold, bool) {
	value, ok := cloneSplitTimers.Load(snapshotID)
	if !ok {
		return snapshotDeleteHold{}, false
	}
	hold, ok := value.(snapshotDeleteHold)
	return hold, ok
}

func nextSnapshotDeleteInterval(current time.Duration) time.Duration {
	if current < snapshotDeleteRetryInitial {
		return snapshotDeleteRetryInitial
	}
	if current >= snapshotDeleteRetryMax/2 {
		return snapshotDeleteRetryMax
	}
	return current * 2
}

func nextSplitWait(cloneSplitDelay time.Duration, splitStarted bool) time.Duration {
	// A successful split waits one hour before the next attempt, whatever cloneSplitDelay is.
	// cloneSplitDelay paces only the wait before a split has started.
	if splitStarted {
		return time.Hour
	}
	return cloneSplitDelay
}

// snapshotDeleteGateEnabled is false when cloneSplitDelay is shorter than the default.
// Those deletes stay on the caller's retry cadence instead of the five-minute gate.
func snapshotDeleteGateEnabled(cloneSplitDelay time.Duration) bool {
	return cloneSplitDelay >= time.Duration(DefaultCloneSplitDelay)*time.Second
}

func armSnapshotDeleteHold(
	cloneSplitTimers *sync.Map, snapshotID string, cloneSplitDelay time.Duration, cause error,
) snapshotDeleteHold {
	hold := snapshotDeleteHold{
		splitAfter: time.Now().Add(cloneSplitDelay),
		cause:      cause,
	}
	if snapshotDeleteGateEnabled(cloneSplitDelay) {
		hold.deleteAfter = time.Now().Add(snapshotDeleteRetryInitial)
		hold.deleteBackoff = snapshotDeleteRetryInitial
	}
	cloneSplitTimers.Store(snapshotID, hold)
	return hold
}

func advanceSnapshotDeleteBackoff(cloneSplitTimers *sync.Map, snapshotID string, cause error) {
	hold, ok := loadSnapshotDeleteHold(cloneSplitTimers, snapshotID)
	if !ok || hold.deleteBackoff == 0 {
		return
	}
	hold.deleteBackoff = nextSnapshotDeleteInterval(hold.deleteBackoff)
	hold.deleteAfter = time.Now().Add(hold.deleteBackoff)
	if cause != nil {
		hold.cause = cause
	}
	cloneSplitTimers.Store(snapshotID, hold)
}

// startCloneSplitIfDue starts one clone split when splitAfter has passed.
// nothingLeft means no child clone remains; that does not by itself delete the snapshot.
func startCloneSplitIfDue(
	ctx context.Context, snapConfig *storage.SnapshotConfig, config *drivers.OntapStorageDriverConfig,
	cloneSplitTimers *sync.Map, split func(context.Context) error,
) (splitStarted, nothingLeft bool) {
	snapshotID := snapConfig.ID()
	hold, ok := loadSnapshotDeleteHold(cloneSplitTimers, snapshotID)
	cloneSplitDelay := getCloneSplitDelay(config)
	if !ok {
		armSnapshotDeleteHold(cloneSplitTimers, snapshotID, cloneSplitDelay, nil)
		return false, false
	}
	if time.Now().Before(hold.splitAfter) {
		return false, false
	}

	err := split(ctx)
	if err == nil {
		hold.splitAfter = time.Now().Add(nextSplitWait(cloneSplitDelay, true))
		if snapshotDeleteGateEnabled(cloneSplitDelay) {
			hold.deleteBackoff = snapshotDeleteRetryInitial
			hold.deleteAfter = time.Now().Add(snapshotDeleteRetryInitial)
		}
		cloneSplitTimers.Store(snapshotID, hold)
		Logc(ctx).WithField("snapshot", snapshotID).Info("Began splitting clone from snapshot.")
		return true, false
	}
	if errors.IsNotFoundError(err) {
		Logc(ctx).WithField("snapshot", snapshotID).Debug("No clone remains for this snapshot.")
		return false, true
	}

	hold.splitAfter = time.Now().Add(cloneSplitDelay)
	cloneSplitTimers.Store(snapshotID, hold)
	Logc(ctx).WithFields(LogFields{"snapshot": snapshotID, "error": err}).Error(
		"Could not begin splitting clone from snapshot.")
	return false, false
}

func rememberNoCloneUntilDelete(cloneSplitTimers *sync.Map, snapshotID string) {
	hold, ok := loadSnapshotDeleteHold(cloneSplitTimers, snapshotID)
	if !ok || hold.deleteAfter.IsZero() {
		return
	}
	hold.splitAfter = hold.deleteAfter
	cloneSplitTimers.Store(snapshotID, hold)
}

// deleteHeldSnapshot deletes a snapshot, or waits when it is busy or held by SnapMirror.
// A busy snapshot gets one clone split per splitAfter. SnapMirror only waits.
// When cloneSplitDelay is the default or longer, an empty clone list does not issue
// another snapshot DELETE before deleteAfter. A shorter delay leaves that gate unset.
func deleteHeldSnapshot(
	ctx context.Context, snapConfig *storage.SnapshotConfig, config *drivers.OntapStorageDriverConfig,
	cloneSplitTimers *sync.Map, deleteSnapshot func(context.Context) error, split func(context.Context) error,
) error {
	snapshotID := snapConfig.ID()
	hold, found := loadSnapshotDeleteHold(cloneSplitTimers, snapshotID)
	if found && time.Now().Before(hold.deleteAfter) {
		if !api.IsSnapshotReferencedByMirrorError(hold.cause) {
			if _, nothingLeft := startCloneSplitIfDue(
				ctx, snapConfig, config, cloneSplitTimers, split,
			); nothingLeft {
				rememberNoCloneUntilDelete(cloneSplitTimers, snapshotID)
			}
			if current, ok := loadSnapshotDeleteHold(cloneSplitTimers, snapshotID); ok {
				hold = current
			}
		}
		Logc(ctx).WithFields(LogFields{
			"snapshot":           snapshotID,
			"secondsUntilDelete": fmt.Sprintf("%3.2f", time.Until(hold.deleteAfter).Seconds()),
		}).Debug("Skipping snapshot delete until the retry gate opens.")
		return heldSnapshotError(snapConfig, hold.cause)
	}

	err := deleteSnapshot(ctx)
	if err == nil || errors.IsNotFoundError(err) {
		cloneSplitTimers.Delete(snapshotID)
		return nil
	}
	if !api.IsSnapshotBusyError(err) && !api.IsSnapshotReferencedByMirrorError(err) {
		return err
	}
	if !found {
		armSnapshotDeleteHold(cloneSplitTimers, snapshotID, getCloneSplitDelay(config), err)
		return heldSnapshotError(snapConfig, err)
	}
	if api.IsSnapshotReferencedByMirrorError(err) {
		advanceSnapshotDeleteBackoff(cloneSplitTimers, snapshotID, err)
		return heldSnapshotError(snapConfig, err)
	}

	started, nothingLeft := startCloneSplitIfDue(ctx, snapConfig, config, cloneSplitTimers, split)
	if started {
		if current, ok := loadSnapshotDeleteHold(cloneSplitTimers, snapshotID); ok {
			current.cause = err
			cloneSplitTimers.Store(snapshotID, current)
		}
		return heldSnapshotError(snapConfig, err)
	}
	advanceSnapshotDeleteBackoff(cloneSplitTimers, snapshotID, err)
	if nothingLeft {
		rememberNoCloneUntilDelete(cloneSplitTimers, snapshotID)
	}
	return heldSnapshotError(snapConfig, err)
}

func getCloneSplitDelay(config *drivers.OntapStorageDriverConfig) time.Duration {
	delay, err := convert.ToPositiveInt64(config.CloneSplitDelay)
	if err != nil || delay < 0 {
		delay = DefaultCloneSplitDelay
	}
	return time.Duration(delay) * time.Second
}

// deleteVolumeSnapshot deletes a snapshot for the drivers sharing the flexvol workflow.
func deleteVolumeSnapshot(
	ctx context.Context, snapConfig *storage.SnapshotConfig, config *drivers.OntapStorageDriverConfig,
	client api.OntapAPI,
	snapshotDelete func(context.Context, string, string) error,
	cloneSplitStart func(context.Context, string) error,
	cloneSplitTimers *sync.Map,
) error {
	return deleteHeldSnapshot(ctx, snapConfig, config, cloneSplitTimers,
		func(ctx context.Context) error {
			return snapshotDelete(ctx, snapConfig.InternalName, snapConfig.VolumeInternalName)
		},
		func(ctx context.Context) error {
			return SplitVolumeFromBusySnapshot(ctx, snapConfig, config, client, cloneSplitStart)
		},
	)
}

// splitFirstClone starts a split on the first child that still exists.
func splitFirstClone(
	ctx context.Context, snapConfig *storage.SnapshotConfig,
	list func(context.Context) (api.VolumeNameList, error),
	cloneSplitStart func(context.Context, string) error,
) error {
	childVolumes, err := list(ctx)
	if err != nil {
		return err
	}
	if len(childVolumes) == 0 {
		return errors.NotFoundError("could not find volume backing snapshot %s", snapConfig.InternalName)
	}

	for _, cloneName := range childVolumes {
		if err = cloneSplitStart(ctx, cloneName); err != nil {
			if errors.IsNotFoundError(err) {
				Logc(ctx).WithFields(LogFields{
					"snapshotName":    snapConfig.InternalName,
					"cloneVolumeName": cloneName,
				}).Warning("Clone dependency no longer exists, trying next child.")
				continue
			}
			return fmt.Errorf("error splitting clone: %w", err)
		}
		return nil
	}
	return errors.NotFoundError("could not find volume backing snapshot %s", snapConfig.InternalName)
}

// SplitVolumeFromBusySnapshot gets the list of volumes backed by a busy snapshot and starts
// a split on the first child that still exists.
func SplitVolumeFromBusySnapshot(
	ctx context.Context, snapConfig *storage.SnapshotConfig, config *drivers.OntapStorageDriverConfig,
	client api.OntapAPI, cloneSplitStart func(ctx context.Context, cloneName string) error,
) error {
	return splitFirstClone(ctx, snapConfig,
		func(ctx context.Context) (api.VolumeNameList, error) {
			return client.VolumeListBySnapshotParent(ctx, snapConfig.InternalName, snapConfig.VolumeInternalName)
		},
		cloneSplitStart,
	)
}

// SplitASAVolumeFromBusySnapshot is SplitVolumeFromBusySnapshot for ASA storage units.
func SplitASAVolumeFromBusySnapshot(
	ctx context.Context, snapConfig *storage.SnapshotConfig, config *drivers.OntapStorageDriverConfig,
	client api.OntapAPI, cloneSplitStart func(ctx context.Context, cloneName string) error,
) error {
	return splitFirstClone(ctx, snapConfig,
		func(ctx context.Context) (api.VolumeNameList, error) {
			return client.StorageUnitListBySnapshotParent(ctx, snapConfig.InternalName, snapConfig.VolumeInternalName)
		},
		cloneSplitStart,
	)
}

// getVolumeExternal is a method that accepts info about a volume
// as returned by the storage backend and formats it as a VolumeExternal
// object.
func getVolumeExternalCommon(
	volume api.Volume, storagePrefix, svmName string,
) *storage.VolumeExternal {
	internalName := volume.Name
	name := internalName
	if strings.HasPrefix(internalName, storagePrefix) {
		name = internalName[len(storagePrefix):]
	}

	snapshotDir := false
	if volume.SnapshotDir != nil {
		snapshotDir = *volume.SnapshotDir
	}
	volumeConfig := &storage.VolumeConfig{
		Version:         tridentconfig.OrchestratorAPIVersion,
		Name:            name,
		InternalName:    internalName,
		Size:            volume.Size,
		Protocol:        tridentconfig.File,
		SnapshotPolicy:  volume.SnapshotPolicy,
		SnapshotReserve: strconv.Itoa(volume.SnapshotReserve),
		ExportPolicy:    volume.ExportPolicy,
		SnapshotDir:     strconv.FormatBool(snapshotDir),
		UnixPermissions: volume.UnixPermissions,
		StorageClass:    "",
		AccessMode:      tridentconfig.ReadWriteMany,
		AccessInfo:      tridentmodels.VolumeAccessInfo{},
		BlockSize:       "",
		FileSystem:      "",
	}

	pool := drivers.UnsetPool
	if len(volume.Aggregates) > 0 {
		if len(volume.Aggregates) == 1 {
			pool = volume.Aggregates[0]
		} else {
			pool = svmName
		}
	}

	return &storage.VolumeExternal{
		Config: volumeConfig,
		Pool:   pool,
	}
}

const (
	ontapHDD    ontapPerformanceClass = "hdd"
	ontapHybrid ontapPerformanceClass = "hybrid"
	ontapSSD    ontapPerformanceClass = "ssd"
)

var ontapPerformanceClasses = map[ontapPerformanceClass]map[string]sa.Offer{
	ontapHDD:    {sa.Media: sa.NewStringOffer(sa.HDD)},
	ontapHybrid: {sa.Media: sa.NewStringOffer(sa.Hybrid)},
	ontapSSD:    {sa.Media: sa.NewStringOffer(sa.SSD)},
}

// discoverBackendAggrNamesCommon discovers names of the aggregates assigned to the configured SVM
func discoverBackendAggrNamesCommon(ctx context.Context, d StorageDriver) ([]string, error) {
	client := d.GetAPI()
	config := d.GetOntapConfig()
	driverName := d.Name()
	var err error

	// Handle panics from the API layer
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("unable to inspect ONTAP backend: %v\nStack trace:\n%s", r, debug.Stack())
		}
	}()

	// Get the aggregates assigned to the SVM.  There must be at least one!
	vserverAggrs, err := client.GetSVMAggregateNames(ctx)
	if err != nil {
		return nil, err
	}
	if len(vserverAggrs) == 0 {
		err = fmt.Errorf("SVM %s has no assigned aggregates", client.SVMName())
		return nil, err
	}

	Logc(ctx).WithFields(LogFields{
		"svm":   client.SVMName(),
		"pools": vserverAggrs,
	}).Debug("Read storage pools assigned to SVM.")

	var aggrNames []string
	for _, aggrName := range vserverAggrs {
		if config.Aggregate != "" {
			if aggrName != config.Aggregate {
				continue
			}

			Logc(ctx).WithFields(LogFields{
				"driverName": driverName,
				"aggregate":  config.Aggregate,
			}).Debug("Provisioning will be restricted to the aggregate set in the backend config.")
		}

		aggrNames = append(aggrNames, aggrName)
	}

	// Make sure the configured aggregate is available to the SVM
	if config.Aggregate != "" && (len(aggrNames) == 0) {
		err = fmt.Errorf("the assigned aggregates for SVM %s do not include the configured aggregate %s",
			client.SVMName(), config.Aggregate)
		return nil, err
	}

	return aggrNames, nil
}

// getVserverAggrAttributes gets pool attributes using vserver-show-aggr-get-iter,
// which will only succeed on Data ONTAP 9 and later.
// If the aggregate attributes are read successfully, the pools passed to this function are updated accordingly.
func getVserverAggrAttributes(
	ctx context.Context, d StorageDriver, poolsAttributeMap *map[string]map[string]sa.Offer,
) (err error) {
	aggrList, err := d.GetAPI().GetSVMAggregateAttributes(ctx)
	if err != nil {
		return err
	}

	if aggrList != nil {
		for aggrName, aggrType := range aggrList {
			// Find matching pool.  There are likely more aggregates in the cluster than those assigned to this backend's SVM.
			_, ok := (*poolsAttributeMap)[aggrName]
			if !ok {
				continue
			}

			fields := LogFields{"aggregate": aggrName, "mediaType": aggrType}

			// Get the storage attributes (i.e. MediaType) corresponding to the aggregate type
			storageAttrs, ok := ontapPerformanceClasses[ontapPerformanceClass(aggrType)]
			if !ok {
				Logc(ctx).WithFields(fields).Debug("Aggregate has unknown performance characteristics.")
				continue
			}

			Logc(ctx).WithFields(fields).Debug("Read aggregate attributes.")

			// Update the pool with the aggregate storage attributes
			for attrName, attr := range storageAttrs {
				(*poolsAttributeMap)[aggrName][attrName] = attr
			}
		}
	}

	return
}

// poolName constructs the name of the pool reported by this driver instance
func poolName(name, backendName string) string {
	return fmt.Sprintf("%s_%s", backendName, strings.Replace(name, "-", "", -1))
}

// ensureUniquenessInNameTemplate ensure the volume name should present in the name template.
// Trident wants to provide unique custom volume name from template. The volume name generates with the random UUID.
// That is the reason Trident is making volume name mandatory in the name template.
func ensureUniquenessInNameTemplate(nameTemplate string) string {
	match := volumeNameRegex.MatchString(nameTemplate)

	if match || nameTemplate == "" {
		return nameTemplate
	} else {
		// Suffix Nametemplate with unique ID derived from volume name.
		return nameTemplate + "_{{slice .volume.Name 4 9}}"
	}
}

// validateFormatOptions validates the formatOptions provided by the user.
// Currently, it returns an error if the formatOption is empty.
func validateFormatOptions(formatOptions string) error {
	formatOptions = strings.TrimSpace(formatOptions)
	if formatOptions == "" {
		return errors.New("empty formatOptions is provided")
	}
	return nil
}

func InitializeStoragePoolsCommon(
	ctx context.Context, d StorageDriver, poolAttributes map[string]sa.Offer, backendName string,
) (storage.Pool, map[string]storage.Pool, map[string]storage.Pool, error) {
	if d.GetAPI().IsDisaggregated() {
		// For Disaggregated systems, override media type to reflect all-flash nature
		poolAttributes[sa.Media] = sa.NewStringOffer(sa.SSD)
		return initializeManagedStoragePoolsCommon(ctx, d, poolAttributes, backendName)
	}
	return initializeAggregatedStoragePoolsCommon(ctx, d, poolAttributes, backendName)
}

func initializeAggregatedStoragePoolsCommon(
	ctx context.Context, d StorageDriver, poolAttributes map[string]sa.Offer, backendName string,
) (storage.Pool, map[string]storage.Pool, map[string]storage.Pool, error) {
	config := d.GetOntapConfig()

	var err error
	var managedPool storage.Pool
	physicalPools := make(map[string]storage.Pool)
	virtualPools := make(map[string]storage.Pool)

	// To identify list of media types supported by physical pools
	mediaOffers := make([]sa.Offer, 0)

	// Create a backend-level managed pool.  If balanced placement is not supported, it will fail validation.
	managedPool, err = initializeManagedPool(ctx, d, poolAttributes, backendName)
	if err != nil {
		return nil, nil, nil, err
	}

	// Get name of the physical storage pools which in case of ONTAP is list of aggregates
	physicalStoragePoolNames, err := discoverBackendAggrNamesCommon(ctx, d)
	if err != nil || len(physicalStoragePoolNames) == 0 {
		return nil, nil, nil, fmt.Errorf("could not get storage pools from array: %v", err)
	}

	// Create a map of Physical storage pool name to their attributes map
	physicalStoragePoolAttributes := make(map[string]map[string]sa.Offer)
	for _, physicalStoragePoolName := range physicalStoragePoolNames {
		physicalStoragePoolAttributes[physicalStoragePoolName] = make(map[string]sa.Offer)
	}

	// Update physical pool attributes map with aggregate info (i.e. MediaType)
	aggrErr := getVserverAggrAttributes(ctx, d, &physicalStoragePoolAttributes)

	if zerr, ok := aggrErr.(azgo.ZapiError); ok && zerr.IsScopeError() {
		Logc(ctx).WithFields(LogFields{
			"username": config.Username,
		}).Warn("User has insufficient privileges to obtain aggregate info. " +
			"Storage classes with physical attributes such as 'media' will not match pools on this backend.")
	} else if aggrErr != nil {
		Logc(ctx).Errorf("Could not obtain aggregate info; storage classes with physical attributes such as 'media'"+
			" will not match pools on this backend: %v.", aggrErr)
	}

	// Define physical pools
	for _, physicalStoragePoolName := range physicalStoragePoolNames {

		pool := storage.NewStoragePool(nil, physicalStoragePoolName)

		// Update pool with attributes set by default for this backend
		// We do not set internal attributes with these values as this
		// merely means that pools supports these capabilities like
		// encryption, cloning, thick/thin provisioning
		for attrName, offer := range poolAttributes {
			pool.Attributes()[attrName] = offer
		}

		attrMap := physicalStoragePoolAttributes[physicalStoragePoolName]

		// Update pool with attributes based on aggregate attributes discovered on the backend
		for attrName, attrValue := range attrMap {
			pool.Attributes()[attrName] = attrValue
			pool.InternalAttributes()[attrName] = attrValue.ToString()

			if attrName == sa.Media {
				mediaOffers = append(mediaOffers, attrValue)
			}
		}

		err = setStoragePoolAttributes(ctx, pool, config, poolAttributes, d.Name())
		if err != nil {
			return nil, nil, nil, err
		}
		physicalPools[pool.Name()] = pool
	}

	virtualPools, err = initializeVirtualPools(ctx, d, poolAttributes, backendName, mediaOffers)
	if err != nil {
		return nil, nil, nil, err
	}

	return managedPool, physicalPools, virtualPools, err
}

func setStoragePoolAttributes(
	ctx context.Context, pool storage.Pool, config *drivers.OntapStorageDriverConfig,
	poolAttributes map[string]sa.Offer, driverName string,
) error {
	// Update pool with attributes set by default for this backend
	// We do not set internal attributes with these values as this
	// merely means that pools supports these capabilities like
	// encryption, cloning, thick/thin provisioning
	for attrName, offer := range poolAttributes {
		pool.Attributes()[attrName] = offer
	}

	if config.Region != "" {
		pool.Attributes()[sa.Region] = sa.NewStringOffer(config.Region)
	}
	if config.Zone != "" {
		pool.Attributes()[sa.Zone] = sa.NewStringOffer(config.Zone)
	}
	var err error
	if config.SnapshotDir != "" {
		config.SnapshotDir, err = convert.ToFormattedBool(config.SnapshotDir)
		if err != nil {
			Logc(ctx).WithError(err).Errorf("Invalid boolean value for snapshotDir: %v.", config.SnapshotDir)
			return fmt.Errorf("invalid boolean value for snapshotDir: %v", err)
		}
	}

	pool.Attributes()[sa.Labels] = sa.NewLabelOffer(config.Labels)

	pool.InternalAttributes()[Size] = config.Size
	pool.InternalAttributes()[NameTemplate] = config.NameTemplate
	pool.InternalAttributes()[Region] = config.Region
	pool.InternalAttributes()[Zone] = config.Zone
	pool.InternalAttributes()[SpaceReserve] = config.SpaceReserve
	pool.InternalAttributes()[SnapshotPolicy] = config.SnapshotPolicy
	pool.InternalAttributes()[SnapshotReserve] = config.SnapshotReserve
	pool.InternalAttributes()[SplitOnClone] = config.SplitOnClone
	pool.InternalAttributes()[Encryption] = config.Encryption
	pool.InternalAttributes()[LUKSEncryption] = config.LUKSEncryption
	pool.InternalAttributes()[UnixPermissions] = config.UnixPermissions
	pool.InternalAttributes()[SnapshotDir] = config.SnapshotDir
	pool.InternalAttributes()[ExportPolicy] = config.ExportPolicy
	pool.InternalAttributes()[SecurityStyle] = config.SecurityStyle
	pool.InternalAttributes()[TieringPolicy] = config.TieringPolicy
	pool.InternalAttributes()[SkipRecoveryQueue] = config.SkipRecoveryQueue
	pool.InternalAttributes()[QosPolicy] = config.QosPolicy
	pool.InternalAttributes()[AdaptiveQosPolicy] = config.AdaptiveQosPolicy
	pool.InternalAttributes()[ADAdminUser] = config.ADAdminUser
	pool.InternalAttributes()[BalancedPlacement] = config.UseBalancedPlacement
	pool.InternalAttributes()[Aggregates] = AllAggregates

	pool.SetSupportedTopologies(config.SupportedTopologies)

	if driverName == tridentconfig.OntapSANStorageDriverName || driverName == tridentconfig.OntapSANEconomyStorageDriverName {
		pool.InternalAttributes()[SpaceAllocation] = config.SpaceAllocation
		pool.InternalAttributes()[FileSystemType] = config.FileSystemType
		if config.FormatOptions != "" {
			if err = validateFormatOptions(config.FormatOptions); err != nil {
				return err
			}
		}
		pool.InternalAttributes()[FormatOptions] = strings.TrimSpace(config.FormatOptions)
	}
	return nil
}

// initializeManagedStoragePoolsCommon initializes storage pools for systems where aggregate
// selection and placement is managed automatically by the storage system rather than explicitly
// by Trident. This includes disaggregated ONTAP systems and other unified storage
// architectures where Trident doesn't need to be aware of individual aggregates.
func initializeManagedStoragePoolsCommon(
	ctx context.Context, d StorageDriver, poolAttributes map[string]sa.Offer, backendName string,
) (managedPool storage.Pool, physicalPools, virtualPools map[string]storage.Pool, err error) {
	// Create single managed pool
	managedPool, err = initializeManagedPool(ctx, d, poolAttributes, backendName)
	if err != nil {
		return
	}

	physicalPools = make(map[string]storage.Pool)

	mediaOffers := make([]sa.Offer, 0)
	if mediaOffer, ok := poolAttributes[sa.Media]; ok {
		mediaOffers = append(mediaOffers, mediaOffer)
	}

	virtualPools, err = initializeVirtualPools(ctx, d, poolAttributes, backendName, mediaOffers)

	return
}

// initializeManagedPool creates a single storage pool representing an entire backend.
func initializeManagedPool(
	ctx context.Context, d StorageDriver, poolAttributes map[string]sa.Offer, _ string,
) (storage.Pool, error) {
	config := d.GetOntapConfig()

	managedPool := storage.NewStoragePool(nil, managedStoragePoolName)

	err := setStoragePoolAttributes(ctx, managedPool, config, poolAttributes, d.Name())
	if err != nil {
		return nil, err
	}

	return managedPool, nil
}

func initializeVirtualPools(
	ctx context.Context, d StorageDriver, poolAttributes map[string]sa.Offer, backendName string,
	mediaOffers []sa.Offer,
) (map[string]storage.Pool, error) {
	config := d.GetOntapConfig()
	virtualPools := make(map[string]storage.Pool)

	var err error

	// Define virtual pools
	for index, vpool := range config.Storage {

		region := config.Region
		if vpool.Region != "" {
			region = vpool.Region
		}

		zone := config.Zone
		if vpool.Zone != "" {
			zone = vpool.Zone
		}

		size := config.Size
		if vpool.Size != "" {
			size = vpool.Size
		}

		nameTemplate := config.NameTemplate
		if vpool.NameTemplate != "" {
			nameTemplate = vpool.NameTemplate
		}

		supportedTopologies := config.SupportedTopologies
		if vpool.SupportedTopologies != nil {
			supportedTopologies = vpool.SupportedTopologies
		}

		spaceAllocation := config.SpaceAllocation
		if vpool.SpaceAllocation != "" {
			spaceAllocation = vpool.SpaceAllocation
		}

		spaceReserve := config.SpaceReserve
		if vpool.SpaceReserve != "" {
			spaceReserve = vpool.SpaceReserve
		}

		snapshotPolicy := config.SnapshotPolicy
		if vpool.SnapshotPolicy != "" {
			snapshotPolicy = vpool.SnapshotPolicy
		}

		snapshotReserve := config.SnapshotReserve
		if vpool.SnapshotReserve != "" {
			snapshotReserve = vpool.SnapshotReserve
		}

		splitOnClone := config.SplitOnClone
		if vpool.SplitOnClone != "" {
			splitOnClone = vpool.SplitOnClone
		}

		unixPermissions := config.UnixPermissions
		if vpool.UnixPermissions != "" {
			unixPermissions = vpool.UnixPermissions
		}

		snapshotDir := config.SnapshotDir
		if vpool.SnapshotDir != "" {
			snapshotDir, err = convert.ToFormattedBool(vpool.SnapshotDir)
			if err != nil {
				Logc(ctx).WithError(err).Errorf("Invalid boolean value for vpool's snapshotDir: %v.", vpool.SnapshotDir)
				return nil, fmt.Errorf("invalid boolean value for snapshotDir: %v", err)
			}
		}

		exportPolicy := config.ExportPolicy
		if vpool.ExportPolicy != "" {
			exportPolicy = vpool.ExportPolicy
		}

		securityStyle := config.SecurityStyle
		if vpool.SecurityStyle != "" {
			securityStyle = vpool.SecurityStyle
		}

		fileSystemType := config.FileSystemType
		if vpool.FileSystemType != "" {
			fileSystemType = vpool.FileSystemType
		}

		encryption := config.Encryption
		if vpool.Encryption != "" {
			encryption = vpool.Encryption
		}

		luksEncryption := config.LUKSEncryption
		if vpool.LUKSEncryption != "" {
			luksEncryption = vpool.LUKSEncryption
		}

		tieringPolicy := config.TieringPolicy
		if vpool.TieringPolicy != "" {
			tieringPolicy = vpool.TieringPolicy
		}

		skipRecoveryQueue := config.SkipRecoveryQueue
		if vpool.SkipRecoveryQueue != "" {
			skipRecoveryQueue = vpool.SkipRecoveryQueue
		}

		qosPolicy := config.QosPolicy
		if vpool.QosPolicy != "" {
			qosPolicy = vpool.QosPolicy
		}

		adaptiveQosPolicy := config.AdaptiveQosPolicy
		if vpool.AdaptiveQosPolicy != "" {
			adaptiveQosPolicy = vpool.AdaptiveQosPolicy
		}

		adAdminUser := config.ADAdminUser
		if vpool.ADAdminUser != "" {
			adAdminUser = vpool.ADAdminUser
		}

		useBalancedPlacement := config.UseBalancedPlacement
		if vpool.UseBalancedPlacement != "" {
			useBalancedPlacement = vpool.UseBalancedPlacement
		}

		pool := storage.NewStoragePool(nil, poolName(fmt.Sprintf("pool_%d", index), backendName))

		// Update pool with attributes set by default for this backend
		// We do not set internal attributes with these values as this
		// merely means that pools supports these capabilities like
		// encryption, cloning, thick/thin provisioning
		for attrName, offer := range poolAttributes {
			pool.Attributes()[attrName] = offer
		}

		formatOptions := config.FormatOptions
		if vpool.FormatOptions != "" {
			if err = validateFormatOptions(vpool.FormatOptions); err != nil {
				return nil, fmt.Errorf("invalid formatOptions: %w, in pool: %v", err, pool.Name())
			}
			formatOptions = strings.TrimSpace(vpool.FormatOptions)
		}

		pool.Attributes()[sa.Labels] = sa.NewLabelOffer(config.Labels, vpool.Labels)

		if region != "" {
			pool.Attributes()[sa.Region] = sa.NewStringOffer(region)
		}
		if zone != "" {
			pool.Attributes()[sa.Zone] = sa.NewStringOffer(zone)
		}
		if len(mediaOffers) > 0 {
			pool.Attributes()[sa.Media] = sa.NewStringOfferFromOffers(mediaOffers...)
			pool.InternalAttributes()[Media] = pool.Attributes()[sa.Media].ToString()
		}
		if encryption != "" {
			enableEncryption, err := strconv.ParseBool(encryption)
			if err != nil {
				return nil, fmt.Errorf("invalid boolean value for encryption: %v in virtual pool: %s", err, pool.Name())
			}
			pool.Attributes()[sa.Encryption] = sa.NewBoolOffer(enableEncryption)
			pool.InternalAttributes()[Encryption] = encryption
		}

		pool.InternalAttributes()[Size] = size
		pool.InternalAttributes()[NameTemplate] = ensureUniquenessInNameTemplate(nameTemplate)
		pool.InternalAttributes()[Region] = region
		pool.InternalAttributes()[Zone] = zone
		pool.InternalAttributes()[SpaceReserve] = spaceReserve
		pool.InternalAttributes()[SnapshotPolicy] = snapshotPolicy
		pool.InternalAttributes()[SnapshotReserve] = snapshotReserve
		pool.InternalAttributes()[SplitOnClone] = splitOnClone
		pool.InternalAttributes()[UnixPermissions] = unixPermissions
		pool.InternalAttributes()[SnapshotDir] = snapshotDir
		pool.InternalAttributes()[ExportPolicy] = exportPolicy
		pool.InternalAttributes()[SecurityStyle] = securityStyle
		pool.InternalAttributes()[TieringPolicy] = tieringPolicy
		pool.InternalAttributes()[SkipRecoveryQueue] = skipRecoveryQueue
		pool.InternalAttributes()[QosPolicy] = qosPolicy
		pool.InternalAttributes()[LUKSEncryption] = luksEncryption
		pool.InternalAttributes()[AdaptiveQosPolicy] = adaptiveQosPolicy
		pool.InternalAttributes()[ADAdminUser] = adAdminUser
		pool.InternalAttributes()[Aggregates] = AllAggregates
		pool.InternalAttributes()[BalancedPlacement] = useBalancedPlacement
		pool.SetSupportedTopologies(supportedTopologies)

		if d.Name() == tridentconfig.OntapSANStorageDriverName || d.Name() == tridentconfig.OntapSANEconomyStorageDriverName {
			pool.InternalAttributes()[SpaceAllocation] = spaceAllocation
			pool.InternalAttributes()[FileSystemType] = fileSystemType
			pool.InternalAttributes()[FormatOptions] = formatOptions
		}

		virtualPools[pool.Name()] = pool
	}

	return virtualPools, nil
}

// ValidateStoragePools checks that pool attribute values are valid for a traditional ONTAP storage cluster.
// Any fields not explicitly specified would have been set to default values during pool initialization.
func ValidateStoragePools(
	ctx context.Context, managedPool storage.Pool, physicalPools, virtualPools map[string]storage.Pool,
	d StorageDriver, labelLimit int,
) error {
	config := d.GetOntapConfig()
	afx := d.GetAPI().IsDisaggregated() && !d.GetAPI().IsSANOptimized()

	if managedPool == nil {
		return errors.New("managedPool must not be nil")
	}

	// Validate pool-level attributes
	allPools := make([]storage.Pool, 0, 1+len(physicalPools)+len(virtualPools))
	allPools = append(allPools, managedPool)
	for _, pool := range physicalPools {
		allPools = append(allPools, pool)
	}
	for _, pool := range virtualPools {
		allPools = append(allPools, pool)
	}

	for _, pool := range allPools {

		poolName := pool.Name()

		// Validate AFX limitations
		if afx {
			aggregatesAttr, aggrsOK := pool.InternalAttributes()[Aggregates]
			if aggrsOK && (aggregatesAttr != "" && aggregatesAttr != AllAggregates) {
				return fmt.Errorf("AFX does not support explicit aggregate selection")
			}
			if len(config.FlexGroupAggregateList) > 0 {
				return fmt.Errorf("AFX does not support explicit aggregate selection")
			}
		}

		// Validate balanced placement
		if pool.InternalAttributes()[BalancedPlacement] == "" {
			return fmt.Errorf("useBalancedPlacement cannot be empty in pool %s", poolName)
		} else {
			useBP, err := strconv.ParseBool(pool.InternalAttributes()[BalancedPlacement])
			if err != nil {
				return fmt.Errorf("invalid value for useBalancedPlacement in pool %s: %v", poolName, err)
			}
			pool.InternalAttributes()[BalancedPlacement] = strconv.FormatBool(useBP)
		}

		if pool.InternalAttributes()[BalancedPlacement] == "true" {
			if !d.GetAPI().IsREST() {
				return fmt.Errorf("balanced placement requires ONTAP REST API")
			}
			if !d.GetAPI().SupportsFeature(ctx, api.BalancedPlacement) {
				return fmt.Errorf("ONTAP version does not support balanced placement")
			}
			aggregatesAttr, aggrsOK := pool.InternalAttributes()[Aggregates]
			if aggrsOK && (aggregatesAttr != "" && aggregatesAttr != AllAggregates) {
				return fmt.Errorf("balanced placement may not be used with explicit aggregate selection")
			}
			if len(config.FlexGroupAggregateList) > 0 {
				return fmt.Errorf("balanced placement may not be used with FlexGroup aggregate selection")
			}
		} else if pool.InternalAttributes()[BalancedPlacement] == "false" {
			if afx && d.GetAPI().SupportsFeature(ctx, api.BalancedPlacement) {
				return fmt.Errorf("ONTAP version with AFX personality must use balanced placement")
			}
		}

		// Validate SpaceReserve
		switch pool.InternalAttributes()[SpaceReserve] {
		case "none", "volume":
			break
		default:
			return fmt.Errorf("invalid spaceReserve %s in pool %s", pool.InternalAttributes()[SpaceReserve], poolName)
		}

		// Validate SnapshotPolicy
		if pool.InternalAttributes()[SnapshotPolicy] == "" {
			return fmt.Errorf("snapshot policy cannot by empty in pool %s", poolName)
		}

		// Validate Encryption
		if pool.InternalAttributes()[Encryption] != "" {
			_, err := strconv.ParseBool(pool.InternalAttributes()[Encryption])
			if err != nil {
				return fmt.Errorf("invalid value for encryption in pool %s: %v", poolName, err)
			}
		}

		// Validate SnapshotDir
		if pool.InternalAttributes()[SnapshotDir] == "" {
			return fmt.Errorf("snapshotDir cannot be empty in pool %s", poolName)
		} else {
			_, err := strconv.ParseBool(pool.InternalAttributes()[SnapshotDir])
			if err != nil {
				return fmt.Errorf("invalid value for snapshotDir in pool %s: %v", poolName, err)
			}
		}

		_, err := pool.GetLabelsJSON(ctx, storage.ProvisioningLabelTag, labelLimit)
		if err != nil {
			return fmt.Errorf("invalid value for label in pool %s: %v", poolName, err)
		}

		// Validate SecurityStyles
		// SMB supports "mixed" and "ntfs" security styles.
		// NFS supports "mixed" and "unix" security styles.
		if config.NASType == sa.SMB {
			switch pool.InternalAttributes()[SecurityStyle] {
			case "mixed", "ntfs":
				break
			default:
				return fmt.Errorf("invalid securityStyle %s, for NASType %s in pool %s",
					pool.InternalAttributes()[SecurityStyle], config.NASType, poolName)
			}
		} else {
			switch pool.InternalAttributes()[SecurityStyle] {
			case "mixed", "unix":
				break
			default:
				return fmt.Errorf("invalid securityStyle %s, for NASType %s in pool %s",
					pool.InternalAttributes()[SecurityStyle], config.NASType, poolName)
			}
		}

		// Validate ExportPolicy
		if pool.InternalAttributes()[ExportPolicy] == "" {
			return fmt.Errorf("export policy cannot by empty in pool %s", poolName)
		}

		// Validate UnixPermissions
		if config.NASType == sa.NFS {
			if pool.InternalAttributes()[UnixPermissions] == "" {
				return fmt.Errorf("UNIX permissions cannot by empty in pool %s", poolName)
			}
		}

		// Validate TieringPolicy
		switch pool.InternalAttributes()[TieringPolicy] {
		case "snapshot-only", "auto", "none", "backup", "all", "":
			break
		default:
			return fmt.Errorf("invalid tieringPolicy %s in pool %s", pool.InternalAttributes()[TieringPolicy], poolName)
		}

		// Validate SkipRecoveryQueue
		if pool.InternalAttributes()[SkipRecoveryQueue] == "" {
			return fmt.Errorf("skipRecoveryQueue cannot by empty in pool %s", poolName)
		} else {
			if _, err = strconv.ParseBool(pool.InternalAttributes()[SkipRecoveryQueue]); err != nil {
				return fmt.Errorf("invalid value for skipRecoveryQueue in pool %s: %v", poolName, err)
			}
		}

		// Validate QoS policy or adaptive QoS policy
		if pool.InternalAttributes()[QosPolicy] != "" || pool.InternalAttributes()[AdaptiveQosPolicy] != "" {
			if !d.GetAPI().SupportsFeature(ctx, api.QosPolicies) {
				return fmt.Errorf("trident does not support QoS policies for ONTAP version")
			}

			if _, err := api.NewQosPolicyGroup(
				pool.InternalAttributes()[QosPolicy], pool.InternalAttributes()[AdaptiveQosPolicy],
			); err != nil {
				return err
			}

			if d.Name() == tridentconfig.OntapNASQtreeStorageDriverName && pool.InternalAttributes()[AdaptiveQosPolicy] != "" {
				return fmt.Errorf("qtrees do not support adaptive QoS policies")
			}
		}

		// Validate media type
		if pool.InternalAttributes()[Media] != "" {
			for _, mediaType := range strings.Split(pool.InternalAttributes()[Media], ",") {
				switch mediaType {
				case sa.HDD, sa.SSD, sa.Hybrid:
					break
				default:
					Logc(ctx).Errorf("invalid media type in pool %s: %s", pool.Name(), mediaType)
				}
			}
		}

		// Validate default size
		if defaultSize, err := capacity.ToBytes(pool.InternalAttributes()[Size]); err != nil {
			return fmt.Errorf("invalid value for default volume size in pool %s: %v", poolName, err)
		} else {
			sizeBytes, _ := convert.ToUint64(defaultSize)
			if sizeBytes < MinimumVolumeSizeBytes {
				return fmt.Errorf("invalid value for size in pool %s. "+
					"Requested volume size ("+
					"%d bytes) is too small; the minimum volume size is %d bytes", poolName, sizeBytes,
					MinimumVolumeSizeBytes)
			}
		}

		// Validate name template
		if pool.InternalAttributes()[NameTemplate] != "" {
			if _, err = template.New(poolName).Parse(pool.InternalAttributes()[NameTemplate]); err != nil {
				return fmt.Errorf("invalid value for volume name template in pool %s; %v", pool.Name(), err)
			}
		}

		if pool.Attributes()[sa.Labels] != nil {
			// make an array of map of string to string
			labelOffer, ok := pool.Attributes()[sa.Labels].(sa.LabelOffer)
			if !ok {
				return fmt.Errorf("invalid value for labels in pool %s; %v", poolName, err)
			}

			labelOfferMap := labelOffer.Labels()
			if len(labelOfferMap) != 0 {
				for _, v := range labelOfferMap {
					if _, err = template.New(poolName).Parse(v); err != nil {
						return fmt.Errorf("invalid labels template in pool %s; %v", poolName, err)
					}
				}
			}
		}

		// Validate splitOnClone
		if pool.InternalAttributes()[SplitOnClone] == "" {
			return fmt.Errorf("splitOnClone cannot by empty in pool %s", poolName)
		} else {
			_, err := strconv.ParseBool(pool.InternalAttributes()[SplitOnClone])
			if err != nil {
				return fmt.Errorf("invalid value for splitOnClone in pool %s: %v", poolName, err)
			}
		}

		// Validate LUKS configuration, only boolean value and only supported by ONTAP NAS backends
		if _, ok := pool.InternalAttributes()[LUKSEncryption]; ok {
			isLuks, err := strconv.ParseBool(pool.InternalAttributes()[LUKSEncryption])
			if err != nil {
				return fmt.Errorf("could not parse LUKSEncryption from volume config into a boolean, got %v",
					pool.InternalAttributes()[LUKSEncryption])
			}
			if isLuks && !(d.Name() == tridentconfig.OntapSANStorageDriverName || d.Name() == tridentconfig.OntapSANEconomyStorageDriverName) {
				return fmt.Errorf("LUKS encrypted volumes are only supported by the following drivers: %s, %s",
					tridentconfig.OntapSANStorageDriverName, tridentconfig.OntapSANEconomyStorageDriverName)
			}
		}

		if d.Name() == tridentconfig.OntapSANStorageDriverName || d.Name() == tridentconfig.OntapSANEconomyStorageDriverName {

			// Validate SpaceAllocation
			if pool.InternalAttributes()[SpaceAllocation] == "" {
				return fmt.Errorf("spaceAllocation cannot by empty in pool %s", poolName)
			} else {
				_, err := strconv.ParseBool(pool.InternalAttributes()[SpaceAllocation])
				if err != nil {
					return fmt.Errorf("invalid value for SpaceAllocation in pool %s: %v", poolName, err)
				}
			}

			// Validate FileSystemType
			if pool.InternalAttributes()[FileSystemType] == "" {
				return fmt.Errorf("fileSystemType cannot by empty in pool %s", poolName)
			} else {
				_, err := drivers.CheckSupportedFilesystem(ctx, pool.InternalAttributes()[FileSystemType], "")
				if err != nil {
					return fmt.Errorf("invalid value for fileSystemType in pool %s: %v", poolName, err)
				}
			}
		}
	}

	return nil
}

// ValidateASAStoragePools checks that pool attribute values are valid for an All-SAN Array storage cluster.
// Any fields not explicitly specified would have been set to default values during pool initialization.
func ValidateASAStoragePools(
	ctx context.Context, managedPool storage.Pool, virtualPools map[string]storage.Pool, d StorageDriver, labelLimit int,
) error {
	config := d.GetOntapConfig()

	if config.NASType != "" {
		return errors.New("nasType must not be set for a SAN backend")
	}

	if len(config.AutoExportCIDRs) > 0 {
		return errors.New("invalid value for autoExportCIDRs")
	}

	switch config.SANType {
	case sa.ISCSI:
		break
	case sa.NVMe:
		break
	case sa.FCP:
		break
	default:
		return errors.New("invalid value for sanType")
	}

	if managedPool == nil {
		return errors.New("managedPool must not be nil")
	}

	// Validate pool-level attributes
	allPools := make([]storage.Pool, 0, 1+len(virtualPools))
	allPools = append(allPools, managedPool)
	for _, pool := range virtualPools {
		allPools = append(allPools, pool)
	}

	for _, pool := range allPools {

		poolName := pool.Name()

		if pool.InternalAttributes()[SpaceReserve] != "none" {
			return errors.New("spaceReserve must be set to none")
		}

		if pool.InternalAttributes()[SnapshotReserve] != "" {
			return errors.New("snapshotReserve must not be set")
		}

		if pool.InternalAttributes()[SnapshotPolicy] != "none" {
			return errors.New("snapshotPolicy must be set to none")
		}

		if pool.InternalAttributes()[Encryption] != "" {
			if encryption, err := strconv.ParseBool(pool.InternalAttributes()[Encryption]); err != nil {
				return fmt.Errorf("invalid value for encryption in pool %s: %v", poolName, err)
			} else if !encryption {
				return errors.New("encryption must be set to true")
			}
		}

		if pool.InternalAttributes()[SnapshotDir] != "" {
			return errors.New("snapshotDir must not be set")
		}

		if pool.InternalAttributes()[SecurityStyle] != "" {
			return errors.New("invalid value for securityStyle")
		}

		if pool.InternalAttributes()[ExportPolicy] != "" {
			return errors.New("invalid value for exportPolicy")
		}

		if pool.InternalAttributes()[UnixPermissions] != "" {
			return errors.New("invalid value for unixPermissions")
		}

		if pool.InternalAttributes()[TieringPolicy] != "" {
			return errors.New("tieringPolicy must not be set")
		}

		// Validate QoS policy or adaptive QoS policy
		if pool.InternalAttributes()[QosPolicy] != "" || pool.InternalAttributes()[AdaptiveQosPolicy] != "" {
			if _, err := api.NewQosPolicyGroup(
				pool.InternalAttributes()[QosPolicy], pool.InternalAttributes()[AdaptiveQosPolicy],
			); err != nil {
				return err
			}
		}

		// Validate media type
		if pool.InternalAttributes()[Media] != "" {
			for _, mediaType := range strings.Split(pool.InternalAttributes()[Media], ",") {
				if mediaType != sa.SSD {
					Logc(ctx).Errorf("invalid media type %s in pool %s", mediaType, pool.Name())
				}
			}
		}

		// Validate default size
		if defaultSize, err := capacity.ToBytes(pool.InternalAttributes()[Size]); err != nil {
			return fmt.Errorf("invalid value for default volume size in pool %s: %v", poolName, err)
		} else {
			sizeBytes, _ := convert.ToUint64(defaultSize)
			if sizeBytes < MinimumVolumeSizeBytes {
				return fmt.Errorf("invalid value for size in pool %s. Requested volume size ("+
					"%d bytes) is too small; the minimum volume size is %d bytes", poolName, sizeBytes,
					MinimumVolumeSizeBytes)
			}
		}

		// Validate name template
		if pool.InternalAttributes()[NameTemplate] != "" {
			if _, err := template.New(poolName).Parse(pool.InternalAttributes()[NameTemplate]); err != nil {
				return fmt.Errorf("invalid value for volume name template in pool %s; %v", pool.Name(), err)
			}
		}

		if pool.Attributes()[sa.Labels] != nil {
			// make an array of map of string to string
			labelOffer, ok := pool.Attributes()[sa.Labels].(sa.LabelOffer)
			if !ok {
				return fmt.Errorf("invalid value for labels in pool %s", poolName)
			}

			labelOfferMap := labelOffer.Labels()
			if len(labelOfferMap) != 0 {
				for _, v := range labelOfferMap {
					if _, err := template.New(poolName).Parse(v); err != nil {
						return fmt.Errorf("invalid labels template in pool %s; %v", poolName, err)
					}
				}
			}

			if _, err := pool.GetLabelsJSON(ctx, storage.ProvisioningLabelTag, labelLimit); err != nil {
				return fmt.Errorf("invalid value for label in pool %s: %v", poolName, err)
			}
		}

		// Validate splitOnClone
		if pool.InternalAttributes()[SplitOnClone] == "" {
			return fmt.Errorf("splitOnClone cannot by empty in pool %s", poolName)
		} else {
			_, err := strconv.ParseBool(pool.InternalAttributes()[SplitOnClone])
			if err != nil {
				return fmt.Errorf("invalid value for splitOnClone in pool %s: %v", poolName, err)
			}
		}

		// Validate LUKS configuration, only boolean value and only supported by non-ASA SAN backends
		if _, ok := pool.InternalAttributes()[LUKSEncryption]; ok {
			if isLuks, err := strconv.ParseBool(pool.InternalAttributes()[LUKSEncryption]); err != nil {
				return fmt.Errorf("could not parse LUKSEncryption from volume config into a boolean, got %v",
					pool.InternalAttributes()[LUKSEncryption])
			} else if isLuks {
				return fmt.Errorf("LUKS encrypted volumes are not supported by All-SAN Array backends")
			}
		}

		// Validate SpaceAllocation
		if pool.InternalAttributes()[SpaceAllocation] == "" {
			return fmt.Errorf("spaceAllocation cannot by empty in pool %s", poolName)
		} else {
			spaceAllocation, err := strconv.ParseBool(pool.InternalAttributes()[SpaceAllocation])
			if !spaceAllocation || err != nil {
				return fmt.Errorf("invalid value for SpaceAllocation in pool %s: %v", poolName, err)
			}
		}

		// Validate FileSystemType
		if pool.InternalAttributes()[FileSystemType] == "" {
			return fmt.Errorf("fileSystemType cannot by empty in pool %s", poolName)
		} else {
			_, err := drivers.CheckSupportedFilesystem(ctx, pool.InternalAttributes()[FileSystemType], "")
			if err != nil {
				return fmt.Errorf("invalid value for fileSystemType in pool %s: %v", poolName, err)
			}
		}

		// Validate formatOptions
		if pool.InternalAttributes()[FormatOptions] != "" {
			if err := validateFormatOptions(pool.InternalAttributes()[FormatOptions]); err != nil {
				return fmt.Errorf("invalid value for formatOptions in pool %s: %w", poolName, err)
			}
		}

		// Validate skipRecoveryQueue
		if pool.InternalAttributes()[SkipRecoveryQueue] != "" {
			skipRecoveryQueueValue, err := strconv.ParseBool(pool.InternalAttributes()[SkipRecoveryQueue])
			if err != nil {
				return fmt.Errorf("invalid value for skipRecoveryQueue in pool %s: %w", poolName, err)
			}

			if skipRecoveryQueueValue {
				// skipRecoveryQueue is not supported in ONTAP ASAr2, so we log a warning and continue.
				Logc(ctx).WithField("skipRecoveryQueue", skipRecoveryQueueValue).Warn(
					"skipRecoveryQueue is not supported. It will be ignored during delete operation.")
			}
		}
	}

	return nil
}

// getStorageBackendSpecsCommon updates the specified Backend object with StoragePools.  These
// are the pools that get reported to the core and matched against storage classes for incoming
// provisioning requests.
func getStorageBackendSpecsCommon(
	backend storage.Backend, ontapAPI api.OntapAPI, managedPool storage.Pool,
	physicalPools, virtualPools map[string]storage.Pool, backendName string,
) (err error) {
	if backend == nil || managedPool == nil {
		return errors.New("must specify backend and managedPool")
	}

	backend.SetName(backendName)

	// Update all pools with backend
	managedPool.SetBackend(backend)
	for _, pool := range physicalPools {
		pool.SetBackend(backend)
	}
	for _, pool := range virtualPools {
		pool.SetBackend(backend)
	}

	// If virtual pools are present, report only those, ignoring any pool-level
	// physical pool selection (i.e. aggregates) until provisioning time.
	if len(virtualPools) > 0 {
		for _, virtualPool := range virtualPools {
			backend.AddStoragePool(virtualPool)
		}
		return nil
	}

	// Without virtual pools, if balanced placement is configured, then report only
	// the backend-level managed pool.
	if managedPool.InternalAttributes()[BalancedPlacement] == "true" {
		backend.AddStoragePool(managedPool)
		return nil
	}

	// Without virtual pools, if the backend is disaggregated, then report only
	// the backend-level managed pool.
	if ontapAPI.IsDisaggregated() {
		backend.AddStoragePool(managedPool)
		return nil
	}

	// If only physical pools are present, report only those that pass the physical pool
	// filter (aggregates) if set.
	physicalPoolAdded := false
	for _, physicalPool := range physicalPools {

		aggregatesAttr, aggrsOK := physicalPool.InternalAttributes()[Aggregates]
		if !aggrsOK {
			aggregatesAttr = AllAggregates
		}
		aggregates := strings.Split(aggregatesAttr, ",")

		if slices.Contains(aggregates, AllAggregates) || slices.Contains(aggregates, physicalPool.Name()) {
			backend.AddStoragePool(physicalPool)
			physicalPoolAdded = true
		}
	}

	if !physicalPoolAdded {
		return fmt.Errorf("backend %s has no available pools", backendName)
	}

	return nil
}

func getVolumeOptsCommon(
	ctx context.Context, volConfig *storage.VolumeConfig, requests map[string]sa.Request,
) map[string]string {
	opts := make(map[string]string)
	if provisioningTypeReq, ok := requests[sa.ProvisioningType]; ok {
		if p, ok := provisioningTypeReq.Value().(string); ok {
			if p == "thin" {
				opts["spaceReserve"] = "none"
			} else if p == "thick" {
				// p will equal "thick" here
				opts["spaceReserve"] = "volume"
			} else {
				Logc(ctx).WithFields(LogFields{
					"provisioner":      "ONTAP",
					"method":           "getVolumeOptsCommon",
					"provisioningType": provisioningTypeReq.Value(),
				}).Warnf("Expected 'thick' or 'thin' for %s; ignoring.",
					sa.ProvisioningType)
			}
		} else {
			Logc(ctx).WithFields(LogFields{
				"provisioner":      "ONTAP",
				"method":           "getVolumeOptsCommon",
				"provisioningType": provisioningTypeReq.Value(),
			}).Warnf("Expected string for %s; ignoring.", sa.ProvisioningType)
		}
	}
	if encryptionReq, ok := requests[sa.Encryption]; ok {
		if encryption, ok := encryptionReq.Value().(bool); ok {
			if encryption {
				opts["encryption"] = "true"
			} else {
				opts["encryption"] = "false"
			}
		} else {
			Logc(ctx).WithFields(LogFields{
				"provisioner": "ONTAP",
				"method":      "getVolumeOptsCommon",
				"encryption":  encryptionReq.Value(),
			}).Warnf("Expected bool for %s; ignoring.", sa.Encryption)
		}
	}
	if volConfig.SnapshotPolicy != "" {
		opts["snapshotPolicy"] = volConfig.SnapshotPolicy
	}
	if volConfig.SnapshotReserve != "" {
		opts["snapshotReserve"] = volConfig.SnapshotReserve
	}
	if volConfig.UnixPermissions != "" {
		opts["unixPermissions"] = volConfig.UnixPermissions
	}

	// If snapshotDir is provided, ensure it is lower case
	if volConfig.SnapshotDir != "" {
		snapshotDirFormatted, err := convert.ToFormattedBool(volConfig.SnapshotDir)
		if err != nil {
			Logc(ctx).WithError(err).Errorf(
				"Invalid boolean value for volume '%v' snapshotDir: %v.", volConfig.Name, volConfig.SnapshotDir)
		}
		opts["snapshotDir"] = snapshotDirFormatted
	}

	// If skipRecoveryQueue is provided, ensure it is lower case
	if volConfig.SkipRecoveryQueue != "" {
		skipRecoveryQueueFormatted, err := convert.ToFormattedBool(volConfig.SkipRecoveryQueue)
		if err != nil {
			Logc(ctx).WithError(err).Errorf(
				"Invalid boolean value for volume '%v' skipRecoveryQueue: %v.",
				volConfig.Name, volConfig.SkipRecoveryQueue,
			)
		}
		opts["skipRecoveryQueue"] = skipRecoveryQueueFormatted
	}

	if volConfig.ExportPolicy != "" {
		opts["exportPolicy"] = volConfig.ExportPolicy
	}
	if volConfig.SpaceReserve != "" {
		opts["spaceReserve"] = volConfig.SpaceReserve
	}
	if volConfig.SecurityStyle != "" {
		opts["securityStyle"] = volConfig.SecurityStyle
	}
	if volConfig.SplitOnClone != "" {
		opts["splitOnClone"] = volConfig.SplitOnClone
	}
	if volConfig.FileSystem != "" {
		opts["fileSystemType"] = volConfig.FileSystem
	}
	if volConfig.Encryption != "" {
		opts["encryption"] = volConfig.Encryption
	}
	if volConfig.QosPolicy != "" {
		opts["qosPolicy"] = volConfig.QosPolicy
	}
	if volConfig.AdaptiveQosPolicy != "" {
		opts["adaptiveQosPolicy"] = volConfig.AdaptiveQosPolicy
	}

	return opts
}

func getStorageBackendPhysicalPoolNamesCommon(physicalPools map[string]storage.Pool) []string {
	physicalPoolNames := make([]string, 0)
	for poolName := range physicalPools {
		physicalPoolNames = append(physicalPoolNames, poolName)
	}
	return physicalPoolNames
}

// getPoolsForCreate accepts the pool selected for a new volume and returns the physical pool(s)
// that should be used to create the volume. If a physical pool was selected, it is returned
// directly. If a virtual pool was selected, the physical pools that satisfy the virtual pool's
// criteria are returned in random order.
func getPoolsForCreate(
	ctx context.Context, volConfig *storage.VolumeConfig, storagePool storage.Pool,
	volAttributes map[string]sa.Request, managedPool storage.Pool, physicalPools, virtualPools map[string]storage.Pool,
) ([]storage.Pool, error) {
	// If the managed pool was requested, just use it
	if storagePool.Name() == managedPool.Name() {
		return []storage.Pool{managedPool}, nil
	}

	// If a physical pool was requested, just use it
	if _, ok := physicalPools[storagePool.Name()]; ok {
		return []storage.Pool{storagePool}, nil
	}

	// If a virtual pool was requested, find a physical pool to satisfy it
	virtualPool, ok := virtualPools[storagePool.Name()]
	if !ok {
		return nil, fmt.Errorf("could not find pool %s", storagePool.Name())
	}

	// If the virtual pool requires balanced placement, return the managed pool
	if virtualPool.InternalAttributes()[BalancedPlacement] == "true" {
		return []storage.Pool{managedPool}, nil
	}

	// If there are no physical pools before filtering, return the managed pool
	if len(physicalPools) == 0 {
		return []storage.Pool{managedPool}, nil
	}

	// Make a storage class from the volume attributes to simplify pool matching
	attributesCopy := make(map[string]sa.Request)
	for k, v := range volAttributes {
		attributesCopy[k] = v
	}
	delete(attributesCopy, sa.Selector)
	storageClass := sc.NewFromAttributes(attributesCopy)

	// Determine the aggregate(s) for the virtual pool
	aggregatesAttr, aggrsOK := virtualPool.InternalAttributes()[Aggregates]
	if !aggrsOK {
		aggregatesAttr = AllAggregates
	}
	virtualPoolAggrs := strings.Split(aggregatesAttr, ",")

	// Find matching pools
	candidatePools := make([]storage.Pool, 0)

	for _, physicalPool := range physicalPools {

		// First match the storage class attributes
		if storageClass.Matches(ctx, physicalPool) {

			// Then filter on aggregates if specified in the virtual pool's internal attributes
			if slices.Contains(virtualPoolAggrs, AllAggregates) || slices.Contains(virtualPoolAggrs, physicalPool.Name()) {
				candidatePools = append(candidatePools, physicalPool)
			}
		}
	}

	if len(candidatePools) == 0 {
		err := errors.New("backend has no physical pools that can satisfy request")
		return nil, drivers.NewBackendIneligibleError(volConfig.InternalName, []error{err}, []string{})
	}

	// Shuffle physical pools
	rand.Shuffle(len(candidatePools), func(i, j int) { //nolint:gosec // non-cryptographic pool ordering
		candidatePools[i], candidatePools[j] = candidatePools[j], candidatePools[i]
	})

	return candidatePools, nil
}

// finishAggregateCreate returns the error after every pool passed to Create has failed.
// A physical pool is one aggregate, so return a normal error and let the core try this
// backend's other aggregate pools.
func finishAggregateCreate(
	storagePool storage.Pool, physicalPools map[string]storage.Pool, volumeName string,
	createErrors []error, physicalPoolNames []string,
) error {
	if _, isPhysicalPool := physicalPools[storagePool.Name()]; isPhysicalPool {
		if len(createErrors) == 0 {
			return fmt.Errorf("backend cannot satisfy create request for volume %s: no aggregates available on pool %s",
				volumeName, storagePool.Name())
		}
		return fmt.Errorf("backend cannot satisfy create request for volume %s: %w",
			volumeName, errors.Join(createErrors...))
	}
	return drivers.NewBackendIneligibleError(volumeName, createErrors, physicalPoolNames)
}

func getInternalVolumeNameCommon(
	ctx context.Context, config *drivers.OntapStorageDriverConfig, volConfig *storage.VolumeConfig,
	pool storage.Pool,
) string {
	if tridentconfig.UsingPassthroughStore {
		// With a passthrough store, the name mapping must remain reversible
		return *config.StoragePrefix + volConfig.Name
	}

	if pool != nil && pool.InternalAttributes()[NameTemplate] != "" {
		internal, err := GetVolumeNameFromTemplate(ctx, config, volConfig, pool)
		if err == nil {
			return internal
		}
	}
	// With an external store, any transformation of the name is fine
	internal := drivers.GetCommonInternalVolumeName(config.CommonStorageDriverConfig, volConfig.Name)
	internal = strings.Replace(internal, "-", "_", -1) // ONTAP disallows hyphens
	internal = strings.Replace(internal, ".", "_", -1) // ONTAP disallows periods
	for strings.Contains(internal, "__") {
		internal = strings.Replace(internal, "__", "_", -1)
	}
	return internal
}

// GetVolumeNameFromTemplate function generates a volume name from a template. The function parses the name template
// from the pool's internal attributes and creates a map of template data. If the template execution is successful,
// it processes the resulting string to replace any non-alphanumeric characters with underscores,
// remove multiple underscores, and remove any underscores at the beginning or end of the string.
// The function returns the processed string as the generated volume name.
func GetVolumeNameFromTemplate(
	ctx context.Context, config *drivers.OntapStorageDriverConfig, volConfig *storage.VolumeConfig,
	pool storage.Pool,
) (string, error) {
	t, err := template.New("templatizedVolumeName").Parse(pool.InternalAttributes()[NameTemplate])
	if err != nil {
		Logc(ctx).WithError(err).Errorf("invalid name template in pool %s", pool.Name())
		return "", errors.New("invalid name template in pool")
	} else {
		templateData := make(map[string]interface{})
		templateData["volume"] = volConfig
		// Redacted the sensitive data from the backend config
		templateData["config"] = getExternalConfig(ctx, *config).(drivers.OntapStorageDriverConfig)
		templateData["labels"] = pool.GetLabelMapFromTemplate(ctx, templateData)

		var tBuffer bytes.Buffer
		if err := t.Execute(&tBuffer, templateData); err != nil {
			Logc(ctx).WithError(err).Error("Volume name template execution failed, using default name rules.")
			return "", errors.New("Volume name template execution failed")
		} else {
			internal := tBuffer.String()
			internal = volumeCharRegex.ReplaceAllString(internal, "_")

			volumeNameRegex := regexp.MustCompile("__*")
			internal = volumeNameRegex.ReplaceAllString(internal, "_") // Remove any double underscores
			internal = strings.TrimPrefix(internal, "_")               // Remove any underscores at the beginning
			internal = strings.TrimSuffix(internal, "_")               // Remove any underscores at the end

			// ONTAP flexvol volume name must begin with an alphabet or an underscore. If the name generated from the
			// user-defined name template is start other than an alphabet or an underscore Trident will fall back to the
			// old naming method.
			matched := volumeNameStartWithRegex.MatchString(internal)

			if !matched {
				err = fmt.Errorf("invalid volume name: %s is generated from template, it must begin with "+
					"letter/underscore", internal)
				Logc(ctx).Error(err)
				return "", err
			}

			return internal, nil
		}
	}
}

func createPrepareCommon(ctx context.Context, d storage.Driver, volConfig *storage.VolumeConfig, pool storage.Pool) {
	volConfig.InternalName = d.GetInternalVolumeName(ctx, volConfig, pool)
}

// resolveSkipRecoveryQueue merges driver default, storage pool, and per-volume opts.
func resolveSkipRecoveryQueue(
	driverDefault string,
	storagePool storage.Pool,
	opts map[string]string,
) (string, error) {
	skipRecoveryQueue := driverDefault
	if !storage.IsStoragePoolUnset(storagePool) {
		skipRecoveryQueue = storagePool.InternalAttributes()[SkipRecoveryQueue]
	}
	skipRecoveryQueue = collection.GetV(opts, "skipRecoveryQueue", skipRecoveryQueue)
	if _, err := strconv.ParseBool(skipRecoveryQueue); skipRecoveryQueue != "" && err != nil {
		return "", fmt.Errorf("invalid boolean value for skipRecoveryQueue: %v", err)
	}
	return skipRecoveryQueue, nil
}

func getExternalConfig(ctx context.Context, config drivers.OntapStorageDriverConfig) interface{} {
	// Clone the config so we don't risk altering the original
	var cloneConfig drivers.OntapStorageDriverConfig
	drivers.Clone(ctx, config, &cloneConfig)

	drivers.SanitizeCommonStorageDriverConfig(cloneConfig.CommonStorageDriverConfig)

	cloneConfig.Username = tridentconfig.REDACTED         // redact the username
	cloneConfig.Password = tridentconfig.REDACTED         // redact the password
	cloneConfig.ClientPrivateKey = tridentconfig.REDACTED // redact the client private key
	cloneConfig.ChapInitiatorSecret = tridentconfig.REDACTED
	cloneConfig.ChapTargetInitiatorSecret = tridentconfig.REDACTED
	cloneConfig.ChapTargetUsername = tridentconfig.REDACTED
	cloneConfig.ChapUsername = tridentconfig.REDACTED
	cloneConfig.Credentials = map[string]string{
		drivers.KeyName: tridentconfig.REDACTED,
		drivers.KeyType: tridentconfig.REDACTED,
	} // redact the credentials

	if cloneConfig.GCNVConfig != nil {
		if cloneConfig.GCNVConfig.APIKey != nil {
			cloneConfig.GCNVConfig.APIKey = &drivers.GCPPrivateKey{
				Type:                    tridentconfig.REDACTED,
				ProjectID:               tridentconfig.REDACTED,
				PrivateKeyID:            tridentconfig.REDACTED,
				PrivateKey:              tridentconfig.REDACTED,
				ClientEmail:             tridentconfig.REDACTED,
				ClientID:                tridentconfig.REDACTED,
				AuthURI:                 tridentconfig.REDACTED,
				TokenURI:                tridentconfig.REDACTED,
				AuthProviderX509CertURL: tridentconfig.REDACTED,
				ClientX509CertURL:       tridentconfig.REDACTED,
			}
		}
		if cloneConfig.GCNVConfig.WIPCredential != nil {
			cloneConfig.GCNVConfig.WIPCredential = &drivers.GCPWIPCredential{
				UniverseDomain:                 tridentconfig.REDACTED,
				Type:                           tridentconfig.REDACTED,
				Audience:                       tridentconfig.REDACTED,
				SubjectTokenType:               tridentconfig.REDACTED,
				TokenURL:                       tridentconfig.REDACTED,
				ServiceAccountImpersonationURL: tridentconfig.REDACTED,
				CredentialSource: &drivers.GCPWIPCredentialSource{
					File: tridentconfig.REDACTED,
				},
				QuotaProjectID: tridentconfig.REDACTED,
			}
		}
	}

	// https://github.com/golang/go/issues/4609
	// It's how gob encoding-decoding works, it flattens the pointer while encoding,
	// and during the decoding phase, if the default value is encountered, it is assigned as nil.
	if config.UseREST != nil {
		cloneConfig.UseREST = new(*config.UseREST)
	}
	if config.UseRESTSQLBypass != nil {
		cloneConfig.UseRESTSQLBypass = new(*config.UseRESTSQLBypass)
	}

	return cloneConfig
}

// flexvolSizeBytesFromVolume parses Volume.Size from VolumeInfo as a byte count.
func flexvolSizeBytesFromVolume(vol *api.Volume) (uint64, error) {
	if vol == nil || vol.Size == "" {
		return 0, fmt.Errorf("volume size is unknown")
	}
	sizeBytes, err := convert.ToUint64(vol.Size)
	if err != nil {
		return 0, fmt.Errorf("invalid volume size %q: %w", vol.Size, err)
	}
	return sizeBytes, nil
}

// Economy hosting flexvols inherit ONTAP autosize.mode (off, grow, grow_shrink). Trident aligns
// flexvol resize behavior with that setting:
//
//   - off / grow_shrink: use optimal sizing on provision, resize, and LUN delete; shrink is allowed.
//   - grow: optimal sizing on provision and resize but do not shrink below the current flexvol size;
//     after LUN delete set the flexvol to (size before delete − deleted LUN size) when both are known,
//     otherwise fall back to optimal sizing.
//
// honorGrowMode applies grow autosize mode policy on provision/resize paths (do not shrink below
// current flexvol size). Post-delete optimal resize passes honorGrowMode false so off and
// grow_shrink buckets still shrink normally.

// isAutosizeOnlyGrow reports whether vol.AutosizeMode is grow.
// Missing or empty AutosizeMode is treated as not grow (same as off and grow_shrink).
func isAutosizeOnlyGrow(vol *api.Volume) bool {
	if vol == nil {
		return false
	}
	return strings.EqualFold(vol.AutosizeMode, api.VolumeAutosizeModeGrow)
}

// resolveFlexvolSetSize applies autosize grow policy to a desired byte target and returns the
// effective absolute size to request from VolumeSetSize.
func resolveFlexvolSetSize(
	ctx context.Context, flexvol string, desiredBytes uint64, vol *api.Volume, honorGrowMode bool,
) (uint64, error) {
	if honorGrowMode && isAutosizeOnlyGrow(vol) {
		currentFlexvolBytes, err := flexvolSizeBytesFromVolume(vol)
		if err != nil {
			return 0, fmt.Errorf("could not read Flexvol size from VolumeInfo: %w", err)
		}
		if desiredBytes < currentFlexvolBytes {
			Logc(ctx).WithFields(LogFields{
				"flexvol":      flexvol,
				"currentBytes": currentFlexvolBytes,
				"targetBytes":  desiredBytes,
			}).Info("Skipping Flexvol shrink; ONTAP autosize mode is grow.")
			return currentFlexvolBytes, nil
		}
	}
	return desiredBytes, nil
}

// setFlexvolSize sets flexvol to sizeBytes using an absolute VolumeSetSize request. When vol is
// non-nil and sizeBytes matches the current flexvol size, the ONTAP call is skipped.
func setFlexvolSize(
	ctx context.Context, client api.OntapAPI, flexvol string, sizeBytes uint64, vol *api.Volume,
) error {
	if vol != nil {
		currentFlexvolBytes, err := flexvolSizeBytesFromVolume(vol)
		if err == nil && sizeBytes == currentFlexvolBytes {
			return nil
		}
	}
	if err := client.VolumeSetSize(ctx, flexvol, strconv.FormatUint(sizeBytes, 10)); err != nil {
		return fmt.Errorf("flexvol resize failed: %w", err)
	}
	return nil
}

// applyFlexvolSizeAfterLUNDelete sets the flexvol to flexvolBytesBeforeDelete minus deletedLunBytes.
//
// flexvolBytesBeforeDelete must come from VolumeInfo captured before LunDestroy. ONTAP may shrink
// the flexvol after destroy; subtracting deletedLunBytes from that post-delete size would
// over-shrink below the intended flexvolBytesBeforeDelete − deletedLunBytes target.
func applyFlexvolSizeAfterLUNDelete(
	ctx context.Context, client api.OntapAPI, flexvol string, flexvolBytesBeforeDelete, deletedLunBytes uint64,
) error {
	if deletedLunBytes > flexvolBytesBeforeDelete {
		return fmt.Errorf(
			"deleted LUN size %d exceeds Flexvol size %d for %s",
			deletedLunBytes, flexvolBytesBeforeDelete, flexvol,
		)
	}
	flexvolBytesAfterDelete := flexvolBytesBeforeDelete - deletedLunBytes
	Logc(ctx).WithFields(LogFields{
		"flexvol":                  flexvol,
		"flexvolBytesBeforeDelete": flexvolBytesBeforeDelete,
		"deletedLunBytes":          deletedLunBytes,
		"flexvolBytesAfterDelete":  flexvolBytesAfterDelete,
	}).Info("Resizing Flexvol after LUN delete (grow autosize mode).")
	return setFlexvolSize(ctx, client, flexvol, flexvolBytesAfterDelete, nil)
}

func calculateFlexvolEconomySizeBytes(
	ctx context.Context, flexvol string, volAttrs *api.Volume, newLunOrQtreeSizeBytes, totalDiskLimitBytes uint64,
) uint64 {
	snapReserveDivisor := 1.0 - (float64(volAttrs.SnapshotReserve) / 100.0)
	snapshotSizeBytes := float64(volAttrs.SnapshotSpaceUsed)

	usableSpaceBytes := float64(newLunOrQtreeSizeBytes + totalDiskLimitBytes)
	usableSpaceWithSnapshots := usableSpaceBytes + snapshotSizeBytes
	usableSpaceSnapReserve := float64(usableSpaceBytes / snapReserveDivisor)

	var flexvolSizeBytes uint64
	if usableSpaceSnapReserve < usableSpaceWithSnapshots {
		flexvolSizeBytes = uint64(usableSpaceWithSnapshots)
	} else {
		flexvolSizeBytes = uint64(usableSpaceSnapReserve)
	}

	Logc(ctx).WithFields(LogFields{
		"flexvol":                flexvol,
		"snapshotReserve":        volAttrs.SnapshotReserve,
		"snapReserveDivisor":     snapReserveDivisor,
		"snapshotSizeBytes":      snapshotSizeBytes,
		"totalDiskLimitBytes":    totalDiskLimitBytes,
		"newLunOrQtreeSizeBytes": newLunOrQtreeSizeBytes,
		"spaceWithSnapshots":     usableSpaceWithSnapshots,
		"spaceWithSnapReserve":   usableSpaceSnapReserve,
		"flexvolSizeBytes":       flexvolSizeBytes,
	}).Debug("Calculated optimal size for Flexvol with new LUN or QTree.")

	return flexvolSizeBytes
}

type GetVolumeInfoFunc func(ctx context.Context, volumeName string) (volume *api.Volume, err error)

// getSnapshotReserveFromOntap takes a volume name and retrieves the snapshot policy and snapshot reserve
func getSnapshotReserveFromOntap(
	ctx context.Context, name string, GetVolumeInfo GetVolumeInfoFunc,
) (int, error) {
	snapshotPolicy := ""
	snapshotReserveInt := 0

	info, err := GetVolumeInfo(ctx, name)
	if err != nil {
		return snapshotReserveInt, fmt.Errorf("invalid value for snapshotReserve: %v", err)
	}

	snapshotPolicy = info.SnapshotPolicy
	snapshotReserveInt = info.SnapshotReserve

	snapshotReserveInt, err = GetSnapshotReserve(snapshotPolicy, strconv.Itoa(snapshotReserveInt))
	if err != nil {
		return snapshotReserveInt, fmt.Errorf("invalid value for snapshotReserve: %v", err)
	}

	return snapshotReserveInt, nil
}

func isFlexvolRW(ctx context.Context, ontap api.OntapAPI, name string) (bool, error) {
	flexvol, err := ontap.VolumeInfo(ctx, name)
	if err != nil {
		Logc(ctx).Error(err)
		return false, fmt.Errorf("could not get volume %v", name)
	}

	if flexvol.AccessType == VolTypeRW {
		return true, nil
	}
	return false, nil
}

// getVolumeSnapshot gets a snapshot.  To distinguish between an API error reading the snapshot
// and a non-existent snapshot, this method may return (nil, nil).
func getVolumeSnapshot(
	ctx context.Context, snapConfig *storage.SnapshotConfig, config *drivers.OntapStorageDriverConfig,
	client api.OntapAPI, sizeGetter func(context.Context, string) (int, error),
) (*storage.Snapshot, error) {
	internalSnapName := snapConfig.InternalName
	internalVolName := snapConfig.VolumeInternalName

	fields := LogFields{
		"Method":       "getVolumeSnapshot",
		"Type":         "NASStorageDriver",
		"snapshotName": internalSnapName,
		"volumeName":   internalVolName,
	}
	Logd(ctx, config.StorageDriverName, config.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> GetSnapshot")
	defer Logd(ctx, config.StorageDriverName,
		config.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< GetSnapshot")

	size, err := sizeGetter(ctx, internalVolName)
	if err != nil {
		if errors.IsNotFoundError(err) || errors.IsUnsupportedError(err) {
			return nil, err
		} else {
			return nil, fmt.Errorf("error reading volume size: %v", err)
		}
	}

	snap, err := client.VolumeSnapshotInfo(ctx, internalSnapName, internalVolName)
	if err != nil {
		if errors.IsNotFoundError(err) {
			return nil, nil
		} else {
			return nil, err
		}
	}

	Logc(ctx).WithFields(LogFields{
		"snapshotName": internalSnapName,
		"volumeName":   internalVolName,
		"created":      snap.CreateTime,
	}).Debug("Found snapshot.")
	return &storage.Snapshot{
		Config:    snapConfig,
		Created:   snap.CreateTime,
		SizeBytes: int64(size),
		State:     storage.SnapshotStateOnline,
	}, nil
}

// getVolumeSnapshotList returns the list of snapshots associated with the named volume.
func getVolumeSnapshotList(
	ctx context.Context, volConfig *storage.VolumeConfig, config *drivers.OntapStorageDriverConfig,
	client api.OntapAPI, sizeGetter func(context.Context, string) (int, error),
) ([]*storage.Snapshot, error) {
	internalVolName := volConfig.InternalName

	fields := LogFields{
		"Method":     "getVolumeSnapshotList",
		"Type":       "NASStorageDriver",
		"volumeName": internalVolName,
	}
	Logd(ctx, config.StorageDriverName,
		config.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> getVolumeSnapshotList")
	defer Logd(ctx, config.StorageDriverName,
		config.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< getVolumeSnapshotList")

	size, err := sizeGetter(ctx, internalVolName)
	if err != nil {
		return nil, fmt.Errorf("error reading volume size: %v", err)
	}

	snapshots, err := client.VolumeSnapshotList(ctx, internalVolName)
	if err != nil {
		return nil, fmt.Errorf("error enumerating snapshots: %v", err)
	}

	result := make([]*storage.Snapshot, 0)

	for _, snap := range snapshots {

		Logc(ctx).WithFields(LogFields{
			"name":       snap.Name,
			"accessTime": snap.CreateTime,
		}).Debug("Snapshot")

		snapshot := &storage.Snapshot{
			Config: &storage.SnapshotConfig{
				Version:            tridentconfig.OrchestratorAPIVersion,
				Name:               snap.Name,
				InternalName:       snap.Name,
				VolumeName:         volConfig.Name,
				VolumeInternalName: volConfig.InternalName,
			},
			Created:   snap.CreateTime,
			SizeBytes: int64(size),
			State:     storage.SnapshotStateOnline,
		}

		result = append(result, snapshot)
	}

	return result, nil
}

// CreateSnapshot creates a snapshot for the given volume.
func createFlexvolSnapshot(
	ctx context.Context, snapConfig *storage.SnapshotConfig, config *drivers.OntapStorageDriverConfig,
	client api.OntapAPI, sizeGetter func(context.Context, string) (int, error),
) (*storage.Snapshot, error) {
	internalSnapName := snapConfig.InternalName
	internalVolName := snapConfig.VolumeInternalName

	fields := LogFields{
		"Method":       "CreateSnapshot",
		"Type":         "ontap_common",
		"snapshotName": internalSnapName,
		"volumeName":   internalVolName,
	}
	Logd(ctx, config.StorageDriverName,
		config.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> CreateSnapshot")
	defer Logd(ctx, config.StorageDriverName,
		config.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< CreateSnapshot")

	// If the specified volume doesn't exist, return error
	volExists, err := client.VolumeExists(ctx, internalVolName)
	if err != nil {
		return nil, fmt.Errorf("error checking for existing volume: %v", err)
	}
	if !volExists {
		return nil, fmt.Errorf("volume %s does not exist", internalVolName)
	}

	size, err := sizeGetter(ctx, internalVolName)
	if err != nil {
		return nil, fmt.Errorf("error reading volume size: %v", err)
	}

	if err := client.VolumeSnapshotCreate(ctx, internalSnapName, internalVolName); err != nil {
		return nil, err
	}

	snap, err := client.VolumeSnapshotInfo(ctx, internalSnapName, internalVolName)
	if err != nil {
		return nil, err
	}

	Logc(ctx).WithFields(LogFields{
		"snapshotName": internalSnapName,
		"volumeName":   internalVolName,
		"created":      snap.CreateTime,
	}).Debug("Found snapshot.")
	return &storage.Snapshot{
		Config:    snapConfig,
		Created:   snap.CreateTime,
		SizeBytes: int64(size),
		State:     storage.SnapshotStateOnline,
	}, nil
}

// GetGroupSnapshotTarget returns a set of information about the target of a group snapshot.
// This information is used to gather information in a consistent way across storage drivers.
func GetGroupSnapshotTarget(
	ctx context.Context, volConfigs []*storage.VolumeConfig, config *drivers.OntapStorageDriverConfig,
	client api.OntapAPI,
) (*storage.GroupSnapshotTargetInfo, error) {
	fields := LogFields{
		"Method": "GetGroupSnapshotTarget",
		"Type":   "ontap_common",
	}
	Logd(ctx, config.StorageDriverName,
		config.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> GetGroupSnapshotTarget")
	defer Logd(ctx, config.StorageDriverName,
		config.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< GetGroupSnapshotTarget")

	targetType := PersonalityUnified
	if config.Flags != nil && config.Flags[FlagPersonality] != "" {
		targetType = config.Flags[FlagPersonality]
	}

	targetUUID := client.GetSVMUUID()

	// Construct a set of unique source volume IDs to volume names to configs for the group snapshot.
	targetVolumes := make(storage.GroupSnapshotTargetVolumes, 0)
	for _, volumeConfig := range volConfigs {
		volumeName := volumeConfig.Name
		internalVolName := volumeConfig.InternalName

		// If the specified volume doesn't exist, return error
		if volExists, err := client.VolumeExists(ctx, internalVolName); err != nil {
			return nil, fmt.Errorf("error checking for existing volume: %v", err)
		} else if !volExists {
			return nil, errors.NotFoundError("volume %s does not exist", internalVolName)
		}

		if targetVolumes[internalVolName] == nil {
			targetVolumes[internalVolName] = make(map[string]*storage.VolumeConfig)
		}

		// For other drivers such as the SAN-Eco driver, this will be a flexvol name -> pv name -> volume config.
		targetVolumes[internalVolName][volumeName] = volumeConfig
	}

	return storage.NewGroupSnapshotTargetInfo(targetType, targetUUID, targetVolumes), nil
}

func CreateGroupSnapshot(
	ctx context.Context, groupSnapshotConfig *storage.GroupSnapshotConfig, target *storage.GroupSnapshotTargetInfo,
	driverConfig *drivers.OntapStorageDriverConfig, client api.OntapAPI,
) error {
	fields := LogFields{
		"Method": "CreateGroupSnapshot",
		"Type":   "ontap_common",
	}
	Logd(ctx, driverConfig.StorageDriverName,
		driverConfig.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> CreateGroupSnapshot")
	defer Logd(ctx, driverConfig.StorageDriverName,
		driverConfig.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< CreateGroupSnapshot")

	// Assign an internal name at the driver level.
	groupSnapshotConfig.InternalName = groupSnapshotConfig.ID()
	groupName := groupSnapshotConfig.ID()
	snapName, err := storage.ConvertGroupSnapshotID(groupName)
	if err != nil {
		return err
	}

	// Look at all target source internalVolumes and build a list of snapshots.
	// The sourceVolumeID here correlates to a parent FlexVolume.
	// The list of constituentVolumes is a set of internalVolumes that exist under the source internalVolumeName ID.
	internalVolumes := make([]string, 0, len(target.GetVolumes()))
	for vol := range target.GetVolumes() {
		internalVolumes = append(internalVolumes, vol)
	}

	// Group snapshots for volumes that reside in a single internal volume do not require a CG snapshot.
	if len(internalVolumes) == 1 {
		internalVolume := internalVolumes[0] // flexVol name.
		Logc(ctx).WithFields(LogFields{
			"targetVolume": internalVolume,
		}).Debug("Single volume in group snapshot target; creating a snapshot.")
		if err = client.VolumeSnapshotCreate(ctx, snapName, internalVolume); err != nil {
			return err
		}
		return nil
	}

	// There are multiple volumes to snapshot; this requires a consistency group snapshot.
	Logc(ctx).WithField(
		"targetVolumes", internalVolumes,
	).Debug("Multiple volumes in group snapshot; creating a consistency group snapshot.")
	if err = client.ConsistencyGroupSnapshot(ctx, snapName, internalVolumes); err != nil {
		return err
	}

	return nil
}

// ProcessGroupSnapshot may only be used by the SAN and NAS drivers for processing a group snapshot.
func ProcessGroupSnapshot(
	ctx context.Context, config *storage.GroupSnapshotConfig, volConfigs []*storage.VolumeConfig,
	driverConfig *drivers.OntapStorageDriverConfig, client api.OntapAPI,
	sizeGetter func(context.Context, string) (int, error),
) ([]*storage.Snapshot, error) {
	fields := LogFields{
		"Method": "ProcessGroupSnapshot",
		"Type":   "ontap_common",
	}
	Logd(ctx, driverConfig.StorageDriverName,
		driverConfig.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> ProcessGroupSnapshot")
	defer Logd(ctx, driverConfig.StorageDriverName,
		driverConfig.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< ProcessGroupSnapshot")

	// Construct the snapshot name from the group snapshot ID.
	groupName := config.ID()
	snapName, err := storage.ConvertGroupSnapshotID(groupName)
	if err != nil {
		return nil, err
	}

	var errs error
	snapshots := make([]*storage.Snapshot, 0)
	for _, volumeConfig := range volConfigs {
		volumeName := volumeConfig.Name
		internalVolumeName := volumeConfig.InternalName
		snap, err := client.VolumeSnapshotInfo(ctx, snapName, internalVolumeName)
		if err != nil {
			errs = errors.Join(errs, err)
			continue
		}

		size, err := sizeGetter(ctx, internalVolumeName)
		if err != nil {
			errs = errors.Join(errs, fmt.Errorf("error reading volume size: %w", err))
			continue
		}

		// Create a snapshot config and object for each constituent snapshot for the group.
		snapConfig := &storage.SnapshotConfig{
			Name:               snapName,
			InternalName:       snapName,
			VolumeInternalName: internalVolumeName,
			VolumeName:         volumeName,
			ImportNotManaged:   false,
			GroupSnapshotName:  groupName,
		}

		snapshot := &storage.Snapshot{
			Config:    snapConfig,
			Created:   snap.CreateTime,
			SizeBytes: int64(size),
			State:     storage.SnapshotStateOnline,
		}

		// Build the sets of snapshots and IDs.
		snapshots = append(snapshots, snapshot)
	}

	return snapshots, errs
}

// ConstructGroupSnapshot accepts a group snapshot config, a list of snapshots and
// constructs the group snapshot storage model.
func ConstructGroupSnapshot(
	ctx context.Context, config *storage.GroupSnapshotConfig, snapshots []*storage.Snapshot,
	driverConfig *drivers.OntapStorageDriverConfig,
) (*storage.GroupSnapshot, error) {
	fields := LogFields{
		"Method": "ConstructGroupSnapshot",
		"Type":   "ontap_common",
	}
	Logd(ctx, driverConfig.StorageDriverName,
		driverConfig.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> ConstructGroupSnapshot")
	defer Logd(ctx, driverConfig.StorageDriverName,
		driverConfig.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< ConstructGroupSnapshot")

	if config == nil {
		return nil, fmt.Errorf("empty group snapshot config")
	} else if len(snapshots) == 0 {
		return nil, fmt.Errorf("no grouped snapshots provided for: '%s'", config.ID())
	}

	// Construct the group snapshot.
	dateCreated := ""
	snapshotIDs := make([]string, 0, len(snapshots))
	for _, snapshot := range snapshots {
		// Check the creation timestamps.
		if dateCreated == "" {
			dateCreated = snapshot.Created
		} else if dateCreated != snapshot.Created {
			Logc(ctx).Debugf("Snapshots in group '%s' created at different times: '%s' vs '%s'",
				config.ID(), dateCreated, snapshot.Created)
		}

		snapshotIDs = append(snapshotIDs, snapshot.ID())
	}

	return storage.NewGroupSnapshot(config, snapshotIDs, dateCreated), nil
}

func cleanupFailedCloneFlexVol(ctx context.Context, client api.OntapAPI, err error, clonedVolName, sourceVol,
	createdSnapName string,
) {
	// Return if err is nil or if the error is a volume exists error.
	if err == nil || drivers.IsVolumeExistsError(err) {
		return
	}
	// A clone still being built is kept, with its parent snapshot, for the retry to finish.
	if errors.IsVolumeCreatingError(err) {
		return
	}

	Logc(ctx).WithFields(LogFields{
		"clonedVolume": clonedVolName,
		"sourceVol":    sourceVol,
		"snapshot":     createdSnapName,
	}).Debug("Cleaning up after failed flexvol clone.")

	if clonedVolName != "" {
		Logc(ctx).WithFields(LogFields{
			"volume": clonedVolName,
		}).Debug("Deleting volume after failed flexvol clone.")

		if destroyErr := client.VolumeDestroy(ctx, clonedVolName, true, true); destroyErr != nil {
			Logc(ctx).WithError(destroyErr).Warn("Unable to delete volume after failed volume clone.")
		}
	}

	if createdSnapName != "" {
		Logc(ctx).WithFields(LogFields{
			"snapshot": createdSnapName,
		}).Debug("Deleting snapshot after failed flexvol clone.")

		if snapDeleteErr := client.VolumeSnapshotDelete(ctx, createdSnapName, sourceVol); snapDeleteErr != nil {
			Logc(ctx).WithError(snapDeleteErr).Warn("Unable to delete snapshot after failed volume clone.")
		}
	}
}

// volumeCloneJobAPI reads the state of a FlexClone create job, and of the clone itself, so a retry can tell
// a clone that is still being built, or that failed, from one that is complete. The REST abstraction
// implements it; ZAPI does not.
type volumeCloneJobAPI interface {
	CloneJobStatus(ctx context.Context, jobUUID string) (*api.CloneJobStatus, error)
	VolumeCloneSplitState(ctx context.Context, name string) (*api.CloneSplitState, error)
}

var _ volumeCloneJobAPI = api.OntapAPIREST{}

// pendingClone is a clone create whose ONTAP job was still running when the client stopped polling it.
type pendingClone struct {
	// jobUUID is the ONTAP job that creates the clone. It is empty once that job has failed.
	jobUUID string
	// createdSnapName is the parent snapshot Trident created for the clone, if it created one.
	createdSnapName string
	// cleanupPending is set once the clone's create job has failed and the volume it left behind has not yet been
	// deleted. It keeps the failed outcome after ONTAP expires the job, so the leftover is never taken for a
	// finished clone.
	cleanupPending bool
	// failureCode is the failed job's ONTAP code, kept for the cleanup messages.
	failureCode string
	// leftoverUUID is the UUID of the volume the failed job left behind, once it is known. The delete is addressed
	// by it, because a name lookup can trail the volume.
	leftoverUUID string
	// failedAt is when the failure was recorded. It bounds cloneLeftoverVisibilityWait.
	failedAt time.Time
}

// cloneLeftoverVisibilityWait is how long a failed clone's leftover may stay invisible by name, with no UUID
// known, before it is taken for a volume that is gone. A name lookup can trail a volume ONTAP still holds, so
// until then the cleanup stays pending.
var cloneLeftoverVisibilityWait = 2 * time.Minute

func loadPendingClone(pending *sync.Map, name string) (pendingClone, bool) {
	if pending == nil {
		return pendingClone{}, false
	}
	value, ok := pending.Load(name)
	if !ok {
		return pendingClone{}, false
	}
	rec, ok := value.(pendingClone)
	return rec, ok
}

func storePendingClone(pending *sync.Map, name string, rec pendingClone) {
	if pending != nil {
		pending.Store(name, rec)
	}
}

func forgetPendingClone(pending *sync.Map, name string) {
	if pending != nil {
		pending.Delete(name)
	}
}

// cloneFlexvol creates a volume clone. A clone create whose ONTAP job outlives the client's poll is not a
// failure: it returns a VolumeCreatingError and remembers the job in cloneJobs, so the retry waits on the job
// instead of mistaking the half-built volume for a finished clone. When the clone already exists it returns
// a VolumeExistsError only once the clone is finished, including the split when one was requested.
func cloneFlexvol(
	ctx context.Context, cloneVolConfig *storage.VolumeConfig, labels string, split bool,
	config *drivers.OntapStorageDriverConfig, client api.OntapAPI, qosPolicyGroup api.QosPolicyGroup,
	cloneJobs *sync.Map,
) (err error) {
	// Vars used in failed clone cleanup
	var clonedVolName string   // Holds the cloned volume name
	var createdSnapName string // Holds the snapshot name of a Trident created snapshot

	name := cloneVolConfig.InternalName
	source := cloneVolConfig.CloneSourceVolumeInternal
	snapshot := cloneVolConfig.CloneSourceSnapshotInternal

	// A clone config is copied from its source, so drop any inherited backend volume ID before
	// creating the clone; deleting by the source's ID would destroy the wrong volume. Replace the
	// source's autosize record with this backend's policy, which is the policy applied to the clone
	// below and the one Resize rebuilds from; a nil policy clears the record.
	cloneVolConfig.BackendVolumeID = ""
	saveOntapAutosizeOnVolConfig(cloneVolConfig, config.OntapAutosizePolicy)

	// Junction verification can fail after the clone exists, including because the request
	// context was canceled. Rollback needs its own lifetime or VolumeDestroy is canceled too.
	defer func() {
		cleanupCtx, cancel := newCleanupContext(ctx)
		defer cancel()
		cleanupFailedCloneFlexVol(cleanupCtx, client, err, clonedVolName, source, createdSnapName)
	}()

	fields := LogFields{
		"Method":   "cloneFlexvol",
		"Type":     "ontap_common",
		"name":     name,
		"source":   source,
		"snapshot": snapshot,
		"split":    split,
		"labels":   labels,
	}
	Logd(ctx, config.StorageDriverName, config.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> cloneFlexvol")
	defer Logd(ctx, config.StorageDriverName,
		config.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< cloneFlexvol")

	volExists, err := client.VolumeExists(ctx, name)
	if err != nil {
		return fmt.Errorf("error checking for existing volume: %v", err)
	}

	// Only the REST abstraction can read a clone's create job and split state. A client without them (ZAPI)
	// reports an existing clone as existing and fails the create when the split fails. It never has a record
	// either, because a record is stored only after a REST poll timeout.
	jobAPI, _ := client.(volumeCloneJobAPI)
	if volExists && jobAPI == nil {
		return drivers.NewVolumeExistsError(name)
	}

	// An earlier attempt may have left a record of its create job. A name lookup can trail a volume ONTAP is
	// still building, so a missing name does not mean the job is gone: read the job before touching the
	// clone or the parent snapshot the job is using.
	rec, hasRecord := loadPendingClone(cloneJobs, name)
	if hasRecord {
		if err = resolvePendingClone(ctx, client, jobAPI, name, volExists, &rec, cloneJobs); err != nil {
			return err
		}
	}

	if volExists {
		// The core builds a fresh config for each CreateVolume the sidecar sends, so a retry that arrives after the
		// core's own retry budget ran out does not name the parent snapshot Trident created for this clone (a PVC
		// cloned from another PVC, not from a VolumeSnapshot). Restore it, from the record or else from the clone
		// itself, so deleting the clone later deletes that snapshot too.
		if hasRecord && snapshot == "" {
			cloneVolConfig.CloneSourceSnapshotInternal = rec.createdSnapName
		}
		recoverAutomaticSnapshot(ctx, client, cloneVolConfig)

		// Whatever the first attempt did not reach is done now. The volume itself reports whether it is still
		// a FlexClone and whether a split has started, so the split is requested only when it is needed.
		if err = finishFlexvolClone(ctx, cloneVolConfig, name, labels, split, config, client, jobAPI, qosPolicyGroup, true); err != nil {
			var terminalErr *api.TerminalStateError
			if errors.As(err, &terminalErr) {
				// The create fails, so no volume is returned and nothing else would remove this clone.
				if rec.createdSnapName == "" && cloneVolConfig.CloneSourceSnapshot == "" {
					rec.createdSnapName = cloneVolConfig.CloneSourceSnapshotInternal
				}
				return removeAbortedClone(ctx, client, name, rec, cloneJobs, err)
			}
			return err
		}
		forgetPendingClone(cloneJobs, name)
		return drivers.NewVolumeExistsError(name)
	}

	if hasRecord {
		// The job failed or expired and its volume is gone. Keep using the parent snapshot that attempt
		// created, so it is cleaned up with this attempt rather than left behind.
		if snapshot == "" || snapshot == rec.createdSnapName {
			snapshot = rec.createdSnapName
			createdSnapName = rec.createdSnapName
			cloneVolConfig.CloneSourceSnapshotInternal = snapshot
		}
		forgetPendingClone(cloneJobs, name)
	}

	// If no specific snapshot was requested, create one
	if snapshot == "" {
		snapshot = storage.GenerateUniqueSnapshotName()
		if err = client.VolumeSnapshotCreate(ctx, snapshot, source); err != nil {
			return err
		}
		createdSnapName = snapshot
		cloneVolConfig.CloneSourceSnapshotInternal = snapshot
	}

	if err = duringVolCloneAfterSnapCreation1.Inject(); err != nil {
		return err
	}

	// Create the clone based on a snapshot.
	if err = client.VolumeCloneCreate(ctx, name, source, snapshot, false); err != nil {
		if jobErr, ok := api.AsJobNotDoneError(err); ok {
			// ONTAP is still building the clone. Keep the volume and its parent snapshot, and remember the
			// job so a retry waits for it.
			storePendingClone(cloneJobs, name, pendingClone{jobUUID: jobErr.JobUUID, createdSnapName: createdSnapName})
			return errors.VolumeCreatingError("clone volume %s is still being created by job %s", name, jobErr.JobUUID)
		}
		return err
	}
	clonedVolName = name

	return finishFlexvolClone(ctx, cloneVolConfig, name, labels, split, config, client, jobAPI, qosPolicyGroup, false)
}

// resolvePendingClone reads the job an earlier attempt recorded for a clone. It returns a VolumeCreatingError
// while the job is running or cannot be read, when the job finished but the volume is not visible by name yet,
// and after removing what a failed job left behind. It returns nil once the job succeeded, with the UUID of
// the volume it created, or is no longer held by ONTAP.
func resolvePendingClone(
	ctx context.Context, client api.OntapAPI, jobAPI volumeCloneJobAPI, name string, volExists bool,
	rec *pendingClone, cloneJobs *sync.Map,
) error {
	if rec.cleanupPending {
		// The clone's create job failed and its leftover is still here, whatever ONTAP's job history now says.
		if err := removeLeftover(ctx, client, name, rec, cloneJobs); err != nil {
			return err
		}
		return errors.VolumeCreatingError("clone job for volume %s failed (code %s); retrying the clone",
			name, rec.failureCode)
	}
	if rec.jobUUID == "" {
		return nil
	}

	status, err := jobAPI.CloneJobStatus(ctx, rec.jobUUID)
	switch {
	case err != nil && errors.IsNotFoundError(err):
		// ONTAP drops finished jobs after a few minutes, so there is nothing left to wait for.
		rec.jobUUID = ""
		return nil
	case err != nil:
		return errors.VolumeCreatingError("clone job %s for volume %s could not be read: %v",
			rec.jobUUID, name, err)
	case status.Failed():
		return removeFailedClone(ctx, client, name, *rec, status, cloneJobs)
	case status.Succeeded() && !volExists:
		return errors.VolumeCreatingError("clone volume %s is not visible yet after job %s finished",
			name, rec.jobUUID)
	case status.Succeeded():
		return nil
	default:
		return errors.VolumeCreatingError("clone volume %s is still being created by job %s (state %s)",
			name, rec.jobUUID, status.State)
	}
}

// removeFailedClone deletes the volume a failed clone job left behind and asks the caller to retry the clone.
// The parent snapshot stays on record for the retry to reuse.
func removeFailedClone(
	ctx context.Context, client api.OntapAPI, name string, rec pendingClone, status *api.CloneJobStatus,
	cloneJobs *sync.Map,
) error {
	Logc(ctx).WithFields(LogFields{
		"volume":  name,
		"jobUUID": rec.jobUUID,
		"code":    status.Code,
		"message": status.Message,
	}).Warning("Clone job failed; removing the volume it left behind.")

	// Record the failure before deleting, so the leftover is still deleted, and never taken for a finished
	// clone, if the delete fails and ONTAP expires the job before the retry. The failed job is spent; the record
	// keeps the parent snapshot for the retry.
	rec.jobUUID = ""
	rec.cleanupPending, rec.failureCode = true, status.Code
	rec.leftoverUUID, rec.failedAt = status.VolumeUUID, time.Now()
	storePendingClone(cloneJobs, name, rec)
	if err := removeLeftover(ctx, client, name, &rec, cloneJobs); err != nil {
		return err
	}

	// The messages returned carry only the volume name and the failure code, not the job UUID or ONTAP's
	// message (which names the job), so the same failure repeats the same message and the provisioner's
	// repeated-failure accounting can see it.
	return errors.VolumeCreatingError("clone job for volume %s failed (code %s); retrying the clone",
		name, status.Code)
}

// removeAbortedClone deletes an existing clone whose volume reached the abort state and asks the caller to retry
// the clone. A volume in that state never comes online, and the create that found it returns no volume, so
// nothing else removes it. The record keeps the pending cleanup until the delete succeeds, and the parent
// snapshot for the retry to reuse.
func removeAbortedClone(
	ctx context.Context, client api.OntapAPI, name string, rec pendingClone, cloneJobs *sync.Map, cause error,
) error {
	Logc(ctx).WithFields(LogFields{"volume": name, "error": cause}).
		Warning("Clone volume reached the abort state; removing it.")

	rec.jobUUID = ""
	rec.cleanupPending, rec.failureCode = true, "abort state"
	rec.leftoverUUID, rec.failedAt = "", time.Now()
	storePendingClone(cloneJobs, name, rec)
	if err := removeLeftover(ctx, client, name, &rec, cloneJobs); err != nil {
		return err
	}
	return errors.VolumeCreatingError("clone volume %s reached the abort state and was removed; retrying the clone",
		name)
}

// removeLeftover deletes the volume a failed clone job left behind, by UUID. The UUID is the one recorded from
// the job, or when none is known the one the volume reports under its name, which is then recorded so a retry
// does not depend on the name lookup again. A volume that is gone is done.
func removeLeftover(
	ctx context.Context, client api.OntapAPI, name string, rec *pendingClone, cloneJobs *sync.Map,
) error {
	notRemoved := func() error {
		return errors.VolumeCreatingError("clone job for volume %s failed (code %s) and the volume it left "+
			"could not be removed", name, rec.failureCode)
	}

	if rec.leftoverUUID == "" {
		volume, err := client.VolumeInfo(ctx, name)
		switch {
		case err == nil && volume != nil:
			rec.leftoverUUID = volume.UUID
			storePendingClone(cloneJobs, name, *rec)
		case err != nil && !errors.IsNotFoundError(err) && !api.IsVolumeReadError(err),
			time.Since(rec.failedAt) < cloneLeftoverVisibilityWait:
			// A volume that is not there is reported as a not-found or a read error by the REST adapter, as is
			// one the name index has not caught up with.
			return notRemoved()
		}
		if rec.leftoverUUID == "" {
			Logc(ctx).WithFields(LogFields{
				"volume": name,
				"code":   rec.failureCode,
				"waited": cloneLeftoverVisibilityWait,
			}).Warning("Failed clone's volume was not found by name; assuming it is gone.")
		}
	}
	if rec.leftoverUUID != "" {
		leftover := &storage.VolumeConfig{InternalName: name, BackendVolumeID: rec.leftoverUUID}
		if err := destroyFlexvol(ctx, client, leftover, true, true); err != nil {
			return notRemoved()
		}
	}

	rec.cleanupPending, rec.leftoverUUID = false, ""
	storePendingClone(cloneJobs, name, *rec)
	return nil
}

// recoverAutomaticSnapshot puts the name of the parent snapshot Trident created for a clone back on its config
// when the config has lost it, which is what lets deleting the clone delete that snapshot as well. A clone whose
// request named no snapshot was necessarily made from an automatic one, and ONTAP reports a clone's parent
// snapshot on the volume while it is still a FlexClone. Once the clone is split ONTAP no longer reports it, so
// the name is then not recoverable. This is best effort: any failure leaves the config as it was.
func recoverAutomaticSnapshot(ctx context.Context, client api.OntapAPI, config *storage.VolumeConfig) {
	if config.CloneSourceVolumeInternal == "" || config.CloneSourceSnapshot != "" ||
		config.CloneSourceSnapshotInternal != "" {
		return
	}
	jobAPI, ok := client.(volumeCloneJobAPI)
	if !ok {
		return
	}

	state, err := jobAPI.VolumeCloneSplitState(ctx, config.InternalName)
	if err != nil || state.ParentSnapshot == "" {
		Logc(ctx).WithFields(LogFields{"volume": config.InternalName, "error": err}).
			Debug("Could not recover the clone's automatic parent snapshot from the volume.")
		return
	}
	adoptParentSnapshot(config, state.ParentSnapshot)
}

// adoptParentSnapshot records the parent snapshot a clone reports as its automatic snapshot, when the config
// does not already name one and the request did not ask for a specific snapshot.
func adoptParentSnapshot(config *storage.VolumeConfig, parentSnapshot string) {
	if parentSnapshot == "" || config.CloneSourceVolumeInternal == "" || config.CloneSourceSnapshot != "" ||
		config.CloneSourceSnapshotInternal != "" {
		return
	}
	config.CloneSourceSnapshotInternal = parentSnapshot
}

// retryableIfExisting reports a step that failed on a clone that already existed as still creating, so the
// caller retries the step instead of ending the create. An error already classified as still creating is
// returned as it is.
func retryableIfExisting(existing bool, name string, err error) error {
	if existing && !errors.IsVolumeCreatingError(err) {
		return errors.VolumeCreatingError("clone volume %s setup is not finished: %v", name, err)
	}
	return err
}

// finishFlexvolClone completes a clone once ONTAP has created it: it waits for the volume to come online,
// applies labels, mount and QoS, and starts the split when one was requested. On an existing clone, a step
// that cannot finish yet is reported as still creating so the caller retries, rather than as a failure that
// would remove the volume.
func finishFlexvolClone(
	ctx context.Context, cloneVolConfig *storage.VolumeConfig, name, labels string, split bool, config *drivers.OntapStorageDriverConfig,
	client api.OntapAPI, jobAPI volumeCloneJobAPI, qosPolicyGroup api.QosPolicyGroup, existing bool,
) error {
	desiredStates, abortStates := []string{"online"}, []string{"error"}
	volState, err := client.VolumeWaitForStates(ctx, name, desiredStates, abortStates, maxFlexvolCloneWait)
	if err != nil {
		var terminalErr *api.TerminalStateError
		switch {
		case existing && errors.As(err, &terminalErr):
			// A volume in the abort state will never come online, so waiting on it again only delays the failure.
			return fmt.Errorf("clone volume %s reached state %q: %w", name, volState, err)
		case existing:
			return errors.VolumeCreatingError("clone volume %s is not online yet (state %q): %v", name, volState, err)
		}
		return fmt.Errorf("unable to create flexClone for volume %v, volState:%v", name, volState)
	}

	// Set by name: the clone has no UUID yet, and VolumeWaitForStates has already resolved its name.
	if err = client.VolumeSetComment(ctx, name, name, "", labels); err != nil {
		return retryableIfExisting(existing, name, err)
	}

	if config.StorageDriverName == tridentconfig.OntapNASStorageDriverName {
		// Mount the new volume
		if err = client.VolumeMount(ctx, name, "/"+name); err != nil {
			return retryableIfExisting(existing, name, err)
		}
	}

	// Set the QoS Policy if necessary
	if qosPolicyGroup.Kind != api.InvalidQosPolicyGroupKind {
		if err = client.VolumeSetQosPolicyGroupName(ctx, name, qosPolicyGroup); err != nil {
			return retryableIfExisting(existing, name, err)
		}
	}

	if err = duringVolCloneAfterSnapCreation2.Inject(); err != nil {
		return err
	}

	if config.OntapAutosizePolicy != nil {
		if err = applyOntapAutosizePolicyToClone(ctx, client, cloneVolConfig, config.OntapAutosizePolicy); err != nil {
			return retryableIfExisting(existing, name, err)
		}
	}

	if !split {
		return nil
	}

	if existing && jobAPI != nil {
		// A retry splits only a clone that is still a FlexClone and has not started splitting. ONTAP reports
		// split_initiated as true only while a split is running, and false again after a split fails, so a
		// failed split is split again here. The REST split call does not poll the split job, so this state is
		// the only way a failed split is noticed.
		state, stateErr := jobAPI.VolumeCloneSplitState(ctx, name)
		if stateErr != nil {
			return errors.VolumeCreatingError("clone volume %s split state is unavailable: %v", name, stateErr)
		}
		// A clone that was not yet reporting its parent when the retry began reports it now, and a split makes
		// it unrecoverable, so take the name before the split is requested.
		adoptParentSnapshot(cloneVolConfig, state.ParentSnapshot)
		if !state.IsFlexclone || state.SplitInitiated {
			return nil
		}
	}

	// Split the clone. A lookup that misses a clone ONTAP just created is retried against the existing clone.
	if err = client.VolumeCloneSplitStart(ctx, name); err != nil {
		if jobAPI == nil {
			// Without a job lookup (ZAPI) a retry cannot tell a clone whose split never started from a
			// finished one, so fail the create and let the cleanup remove the clone.
			return fmt.Errorf("error splitting clone: %v", err)
		}
		return errors.VolumeCreatingError("clone volume %s split did not start: %v", name, err)
	}
	return nil
}

// LunUnmapAllIgroups removes all maps from a given LUN
func LunUnmapAllIgroups(ctx context.Context, clientAPI api.OntapAPI, lunPath string) error {
	Logc(ctx).WithField("LUN", lunPath).Debug("Unmapping LUN from all igroups.")

	igroups, err := clientAPI.LunListIgroupsMapped(ctx, lunPath)
	if err != nil {
		msg := "error listing igroup mappings"
		Logc(ctx).WithError(err).Error(msg)
		return errors.New(msg)
	}

	errored := false
	for _, igroup := range igroups {
		// Scoped to release igroupMutex per-iteration. Using `defer` directly in the loop
		// would hold every igroup lock taken so far until LunUnmapAllIgroups returns,
		// which can deadlock with PublishLUN/Unpublish flows that take igroupMutex in a
		// different order across multiple LUNs.
		func() {
			igroupMutex.Lock(igroup)
			defer igroupMutex.Unlock(igroup)
			if err = clientAPI.LunUnmap(ctx, igroup, lunPath); err != nil {
				errored = true
				Logc(ctx).WithFields(LogFields{
					"LUN":    lunPath,
					"igroup": igroup,
				}).WithError(err).Error("Error unmapping LUN from igroup.")
			}
		}()
	}
	if errored {
		return fmt.Errorf("error unmapping one or more LUN mappings")
	}
	return nil
}

// LunUnmapIgroup removes a LUN from an igroup.
func LunUnmapIgroup(ctx context.Context, clientAPI api.OntapAPI, igroup, lunPath string) error {
	Logc(ctx).WithFields(LogFields{
		"LUN":    lunPath,
		"igroup": igroup,
	}).Debugf("Unmapping LUN from igroup.")

	lunID, err := clientAPI.LunMapInfo(ctx, igroup, lunPath)
	if err != nil {
		msg := fmt.Sprintf("error reading LUN maps")
		Logc(ctx).WithError(err).Error(msg)
		return errors.New(msg)
	}

	if lunID >= 0 {
		err := clientAPI.LunUnmap(ctx, igroup, lunPath)
		if err != nil {
			msg := "error unmapping LUN"
			Logc(ctx).WithError(err).Error(msg)
			return errors.New(msg)
		}
	}

	return nil
}

// DestroyUnmappedIgroup removes an igroup iff no LUNs are mapped to it.
func DestroyUnmappedIgroup(ctx context.Context, clientAPI api.OntapAPI, igroup string) error {
	luns, err := clientAPI.IgroupListLUNsMapped(ctx, igroup)
	if err != nil {
		msg := fmt.Sprintf("error listing LUNs mapped to igroup %s", igroup)
		Logc(ctx).WithError(err).Error(msg)
		return errors.New(msg)
	}

	if len(luns) == 0 {
		Logc(ctx).WithField(
			"igroup", igroup,
		).Debugf("No LUNs mapped to this igroup; deleting igroup.")
		if err := clientAPI.IgroupDestroy(ctx, igroup); err != nil {
			msg := fmt.Sprintf("error deleting igroup %s", igroup)
			Logc(ctx).WithError(err).Error(msg)
			return errors.New(msg)
		}
	} else {
		Logc(ctx).WithField(
			"igroup", igroup,
		).Debugf("Found LUNs mapped to this igroup; igroup deletion is not safe.")
	}

	return nil
}

// EnableSANPublishEnforcement unmaps a LUN from all igroups to allow per-node igroup mappings during publish volume.
func EnableSANPublishEnforcement(
	ctx context.Context, clientAPI api.OntapAPI, volumeConfig *storage.VolumeConfig, lunPath string,
) error {
	lunMutex.Lock(lunPath)
	defer lunMutex.Unlock(lunPath)
	fields := LogFields{
		"volume": volumeConfig.Name,
		"LUN":    volumeConfig.InternalName,
	}
	Logc(ctx).WithFields(fields).Debug("Unmapping igroups for publish enforcement.")

	// Do not enable publish enforcement on unmanaged imports.
	if volumeConfig.ImportNotManaged {
		Logc(ctx).WithFields(fields).Debug("Unable to remove igroup mappings; imported LUN is not managed.")
		return nil
	}
	err := LunUnmapAllIgroups(ctx, clientAPI, lunPath)
	if err != nil {
		msg := "error removing all igroup mappings from LUN"
		Logc(ctx).WithFields(fields).WithError(err).Error(msg)
		return errors.New(msg)
	}

	volumeConfig.AccessInfo.PublishEnforcement = true
	volumeConfig.AccessInfo.FCPLunNumber = -1
	volumeConfig.AccessInfo.FCPIgroup = ""
	volumeConfig.AccessInfo.IscsiLunNumber = -1
	volumeConfig.AccessInfo.IscsiIgroup = ""

	return nil
}

// HealSANPublishEnforcement is a no-op for ONTAP-SAN volumes because ONTAP-SAN already properly sets
// the LUN mappings during publish/unpublish,
// operations. This function is implemented to satisfy interface assertions on the drivers.
func HealSANPublishEnforcement(_ context.Context, _ storage.Driver, _ *storage.Volume) bool {
	return false
}

// HealNASPublishEnforcement checks if publish enforcement should be enabled on the given NAS volume
// and updates the volume config accordingly. It returns true if the volume config was updated.
func HealNASPublishEnforcement(ctx context.Context, driver storage.Driver, volume *storage.Volume) bool {
	var updated bool
	// Check if publish enforcement is already set.
	if volume.Config.AccessInfo.PublishEnforcement {
		// If publish enforcement is already enabled on the volume, nothing to do.
		return updated
	}

	policy := volume.Config.ExportPolicy
	driverConfig := driver.GetCommonConfig(ctx)
	if policy == getEmptyExportPolicyName(*driverConfig.StoragePrefix) ||
		policy == volume.Config.InternalName {
		volume.Config.AccessInfo.PublishEnforcement = true
		updated = true
	}
	return updated
}

func ValidateStoragePrefixEconomy(storagePrefix string) error {
	// Ensure storage prefix is compatible with ONTAP
	matched, err := regexp.MatchString(`^$|^[a-zA-Z0-9_.-]*$`, storagePrefix)
	if err != nil {
		err = fmt.Errorf("could not check storage prefix; %v", err)
	} else if !matched {
		err = errors.New("storage prefix may only contain letters/digits/underscore/dash")
	}

	return err
}

func parseVolumeHandle(volumeHandle string) (svm, flexvol string, err error) {
	tokens := strings.SplitN(volumeHandle, ":", 2)
	if len(tokens) != 2 {
		return "", "", errors.New("invalid volume handle")
	}
	return tokens[0], tokens[1], nil
}

func ValidateDataLIF(ctx context.Context, dataLIF string, dataLIFs []string) ([]string, error) {
	addressesFromHostname, err := net.LookupHost(dataLIF)
	if err != nil {
		Logc(ctx).Error("Host lookup failed. ", err)
		return nil, err
	}

	Logc(ctx).WithFields(LogFields{
		"hostname":  dataLIF,
		"addresses": addressesFromHostname,
	}).Debug("Addresses found from hostname lookup.")

	for _, hostNameAddress := range addressesFromHostname {
		foundValidLIFAddress := false

	loop:
		for _, lifAddress := range dataLIFs {
			if lifAddress == hostNameAddress {
				foundValidLIFAddress = true
				break loop
			}
		}
		if foundValidLIFAddress {
			Logc(ctx).WithField("hostNameAddress", hostNameAddress).Debug("Found matching Data LIF.")
		} else {
			Logc(ctx).WithField("hostNameAddress", hostNameAddress).Debug("Could not find matching Data LIF.")
			return nil, fmt.Errorf("could not find Data LIF for %s", hostNameAddress)
		}

	}

	return addressesFromHostname, nil
}

// sanitizeDataLIF removes any brackets from the provided data LIF (can be present with IPv6)
func sanitizeDataLIF(dataLIF string) string {
	result := strings.TrimPrefix(dataLIF, "[")
	result = strings.TrimSuffix(result, "]")
	return result
}

// dataLIFMutex guards an NVMe driver's cached data LIF list (d.ips), which the backend reconcile
// loop now refreshes while publish operations read it. All access outside Initialize must go
// through the helpers below.
var dataLIFMutex sync.RWMutex

// readDataLIFCache returns a copy of a cached LIF list.
func readDataLIFCache(cache *[]string) []string {
	dataLIFMutex.RLock()
	defer dataLIFMutex.RUnlock()
	return slices.Clone(*cache)
}

// copyDriverWithDataLIFs shallow-copies driver under dataLIFMutex and clones cache in that
// same critical section. The copy reads the ips slice header, which refreshDataLIFCache
// writes, so it cannot happen outside the lock. Callers store the clone on the copy before
// formatting it.
func copyDriverWithDataLIFs[T any](driver *T, cache *[]string) (T, []string) {
	dataLIFMutex.RLock()
	defer dataLIFMutex.RUnlock()
	return *driver, slices.Clone(*cache)
}

// refreshDataLIFCache folds a freshly observed set of LIFs into a driver's cache, logs any drift,
// and reports whether the cache changed.
func refreshDataLIFCache(
	ctx context.Context, backendName string, cache *[]string, observed []string,
) bool {
	dataLIFMutex.Lock()
	updated, added, removed := reconcileDataLIFs(*cache, observed)
	*cache = updated
	dataLIFMutex.Unlock()

	if len(added) == 0 && len(removed) == 0 {
		return false
	}

	Logc(ctx).WithFields(LogFields{
		"backend":  backendName,
		"added":    added,
		"removed":  removed,
		"dataLIFs": updated,
	}).Info("Data LIF change detected on backend; refreshed the cached data LIFs.")

	return true
}

// updateDataLIFPublishPending marks a driver's data LIF cache unpublished if it just changed, then
// reports whether the cache still has to be published. A new driver instance starts unpublished,
// as its cache is seeded during Initialize and a LIF change made while refresh was disabled or
// Trident was down is otherwise never detected. It stays pending until the core confirms the
// publish with confirmDataLIFsPublished, so a publish that fails is retried by the next poll.
func updateDataLIFPublishPending(published *bool, changed bool) bool {
	dataLIFMutex.Lock()
	defer dataLIFMutex.Unlock()

	if changed {
		*published = false
	}
	return !*published
}

// confirmDataLIFsPublished records that the core persisted a driver's data LIF cache.
func confirmDataLIFsPublished(published *bool) {
	dataLIFMutex.Lock()
	defer dataLIFMutex.Unlock()

	*published = true
}

// reconcileDataLIFs folds the LIFs just observed on an SVM into a driver's cached LIF list.
//
//	cached   - the LIF addresses currently in the driver's cache
//	observed - the LIF addresses ONTAP just reported as operationally up
//	updated  - the new cache contents, which replace cached
//	added    - addresses in updated but not in cached, sorted
//	removed  - addresses in cached that ONTAP no longer reports, sorted
//
// A LIF counts as present while ONTAP reports it as up, so one that goes down for a takeover or an
// upgrade leaves the cache and rejoins it when it comes back. Retained LIFs keep their order.
func reconcileDataLIFs(cached, observed []string) (updated, added, removed []string) {
	present := make(map[string]struct{}, len(observed))
	for _, address := range observed {
		if address != "" {
			present[address] = struct{}{}
		}
	}

	// No usable address means the query failed or every LIF is down, not that the SVM lost
	// every data LIF. Length alone is not enough: [""] is a non-empty slice with nothing to
	// adopt. Callers only refresh a healthy backend, so there is nothing to learn here.
	if len(present) == 0 {
		return slices.Clone(cached), nil, nil
	}

	updated = make([]string, 0, len(cached)+len(present))
	retained := make(map[string]struct{}, len(cached))

	for _, address := range cached {
		if _, seen := retained[address]; seen {
			continue
		}
		retained[address] = struct{}{}

		if _, ok := present[address]; ok {
			updated = append(updated, address)
			continue
		}
		removed = append(removed, address)
	}

	for _, address := range observed {
		if address == "" {
			continue
		}
		if _, ok := retained[address]; ok {
			continue
		}
		retained[address] = struct{}{}
		updated = append(updated, address)
		added = append(added, address)
	}

	sort.Strings(added)
	sort.Strings(removed)

	return updated, added, removed
}

// GetEncryptionValue: Returns "true"/"false" if encryption is explicitely mentioned in the
// backend or storage class. Otherwise, it returns "nil" which enables NAE/NVE on the volume
// depending on the aggregate properties.
func GetEncryptionValue(encryption string) (*bool, string, error) {
	if encryption != "" {
		enable, err := strconv.ParseBool(encryption)
		if err != nil {
			return nil, "", err
		}
		return &enable, encryption, err
	}
	return nil, "", nil
}

// ConstructOntapNASVolumeAccessPath returns volume path for ONTAP NAS.
// Function accepts parameters in following way:
// 1.smbShare : This takes the value given in backend config, without path prefix.
// 2.volumeName : This takes the value of volume's internal name, it is always prefixed with unix styled path separator.
// 3.volConfig : This takes value of volume configuration.
// 4.Protocol : This takes the value of NAS protocol (NFS/SMB).
// Example, ConstructOntapNASVolumeAccessPath(ctx, "test_share", "/vol" , volConfig, "nfs")
func ConstructOntapNASVolumeAccessPath(
	ctx context.Context, smbShare, volumeName string,
	volConfig *storage.VolumeConfig, protocol string,
) string {
	Logc(ctx).Debug(">>>> smb.ConstructOntapNASVolumeAccessPath")
	defer Logc(ctx).Debug("<<<< smb.ConstructOntapNASVolumeAccessPath")

	var completeVolumePath string
	var smbSharePath string
	switch protocol {
	case sa.NFS:
		if volConfig.ReadOnlyClone {
			if volConfig.ImportOriginalName != "" {
				// For an imported volume, use junction path for the mount
				return fmt.Sprintf("/%s/%s/%s", volumeName, ".snapshot", volConfig.CloneSourceSnapshot)
			}
			return fmt.Sprintf("/%s/%s/%s", volConfig.CloneSourceVolumeInternal, ".snapshot",
				volConfig.CloneSourceSnapshot)
		} else if volumeName != tridentconfig.UnixPathSeparator+volConfig.InternalName && strings.HasPrefix(volumeName,
			tridentconfig.UnixPathSeparator) {
			// For managed import, return the original junction path
			return volumeName
		}
		return fmt.Sprintf("/%s", volConfig.InternalName)
	case sa.SMB:
		if smbShare != "" && !volConfig.SecureSMBEnabled {
			smbSharePath = fmt.Sprintf("\\%s", smbShare)
		} else {
			// Set share path as empty, volume name contains the path prefix.
			smbSharePath = ""
		}

		if volConfig.ReadOnlyClone {
			if volConfig.SecureSMBEnabled {
				completeVolumePath = fmt.Sprintf("%s\\%s\\%s\\%s", smbSharePath, volConfig.InternalName, "~snapshot",
					volConfig.CloneSourceSnapshot)
			} else {
				completeVolumePath = fmt.Sprintf("%s\\%s\\%s\\%s", smbSharePath, volConfig.CloneSourceVolumeInternal,
					"~snapshot", volConfig.CloneSourceSnapshot)
			}
		} else {
			if volConfig.SecureSMBEnabled && volConfig.ImportOriginalName != "" {
				// For Secure SMB, Trident creates new share with the internalName of the volume.
				completeVolumePath = smbSharePath + "/" + volConfig.InternalName
			} else {
				// If the user does not specify an SMB Share, Trident creates it with the same name as the flexvol volume name.
				completeVolumePath = smbSharePath + volumeName
			}
		}
	}
	// Replace unix styled path separator, if exists
	return strings.Replace(completeVolumePath, tridentconfig.UnixPathSeparator, tridentconfig.WindowsPathSeparator, -1)
}

// ConstructOntapNASFlexGroupSMBVolumePath returns windows compatible volume path for Ontap NAS FlexGroup
// Function accepts parameters in following way:
// 1.smbShare : This takes the value given in backend config, without path prefix.
// 2.volumeName : This takes the value of volume's internal name, it is always prefixed with unix styled path separator.
// Example, ConstructOntapNASFlexGroupSMBVolumePath(ctx, "test_share", "/vol")
func ConstructOntapNASFlexGroupSMBVolumePath(ctx context.Context, smbShare, volumeName string) string {
	Logc(ctx).Debug(">>>> smb.ConstructOntapNASFlexGroupSMBVolumePath")
	defer Logc(ctx).Debug("<<<< smb.ConstructOntapNASFlexGroupSMBVolumePath")

	var completeVolumePath string
	if smbShare != "" {
		completeVolumePath = tridentconfig.WindowsPathSeparator + smbShare + volumeName
	} else {
		// If the user does not specify an SMB Share, Trident creates it with the same name as the flexGroup volume name.
		completeVolumePath = volumeName
	}

	// Replace unix styled path separator, if exists
	return strings.Replace(completeVolumePath, tridentconfig.UnixPathSeparator, tridentconfig.WindowsPathSeparator, -1)
}

// ConstructOntapNASQTreeVolumePath returns volume path for Ontap NAS QTree
// Function accepts parameters in following way:
// 1.smbShare : This takes the value given in backend config, without path prefix.
// 2.flexVol : This takes the value of the parent volume, without path prefix.
// 3.volConfig : This takes the value of volume configuration.
// 4. protocol: This takes the value of the protocol for which the path needs to be created.
// Example, ConstructOntapNASQTreeVolumePath(ctx, test.smbShare, "flex-vol", volConfig, sa.SMB)
func ConstructOntapNASQTreeVolumePath(
	ctx context.Context, smbShare, flexvol string,
	volConfig *storage.VolumeConfig, protocol string,
) (completeVolumePath string) {
	Logc(ctx).Debug(">>>> smb.ConstructOntapNASQTreeVolumePath")
	defer Logc(ctx).Debug("<<<< smb.ConstructOntapNASQTreeVolumePath")

	switch protocol {
	case sa.NFS:
		if volConfig.ReadOnlyClone {
			completeVolumePath = fmt.Sprintf("/%s/%s/%s/%s", flexvol, volConfig.CloneSourceVolumeInternal,
				".snapshot", volConfig.CloneSourceSnapshot)
		} else {
			completeVolumePath = fmt.Sprintf("/%s/%s", flexvol, volConfig.InternalName)
		}
	case sa.SMB:
		var smbSharePath string
		if smbShare != "" && !volConfig.SecureSMBEnabled {
			smbSharePath = smbShare + tridentconfig.WindowsPathSeparator
		}
		// In Secure SMB mode, Trident creates a unique SMB share for each qtree. Therefore, we use internalName (the qtree name) to construct the SMB path, instead of flexvol.
		if volConfig.ReadOnlyClone {
			if volConfig.SecureSMBEnabled {
				// Secure SMB, read-only clone:
				// Use for SMB client access to a snapshot of a qtree.
				// Example: \qtree1\~snapshot\snap1
				completeVolumePath = fmt.Sprintf("\\%s\\%s\\%s", volConfig.InternalName, "~snapshot", volConfig.CloneSourceSnapshot)
			} else {
				// Non-secure SMB, read-only clone:
				// Use for SMB client access to a snapshot of a qtree via a shared SMB path.
				// Example: \share1\flexvol1\sourceQtree\~snapshot\snap1
				completeVolumePath = fmt.Sprintf("\\%s%s\\%s\\%s\\%s", smbSharePath, flexvol, volConfig.CloneSourceVolumeInternal, "~snapshot", volConfig.CloneSourceSnapshot)
			}
		} else {
			if volConfig.SecureSMBEnabled {
				// Secure SMB :
				// Use for SMB client access to a qtree.
				// Example: \qtree1
				completeVolumePath = fmt.Sprintf("\\%s", volConfig.InternalName)
			} else {
				// Non-secure SMB,:
				// Use for SMB client access to a qtree via a shared SMB path.
				// Example: \share1\flexvol1\qtree1
				completeVolumePath = fmt.Sprintf("\\%s%s\\%s", smbSharePath, flexvol, volConfig.InternalName)
			}
		}
		// Replace unix styled path separator, if exists
		completeVolumePath = strings.Replace(completeVolumePath, tridentconfig.UnixPathSeparator,
			tridentconfig.WindowsPathSeparator,
			-1)
	}

	return
}

// ConstructLabelsFromConfigs  constructs labels from the name templates.
// If there is an error in constructing labels from templates, fall back to earlier method of constructing labels
// Function accepts parameters in following way:
// 1. pool: storage pool from which the template is read.
// 2. volConfig: volume config from which the values are read for .volume options in template.
// 3. driverConfig: driver config from which values are read for .config option in template.
func ConstructLabelsFromConfigs(
	ctx context.Context, pool storage.Pool, volConfig *storage.VolumeConfig,
	driverConfig *drivers.CommonStorageDriverConfig, labelLimit int,
) (string, error) {
	Logc(ctx).Debug(">>>> ConstructLabelsFromConfigs")
	defer Logc(ctx).Debug("<<<< ConstructLabelsFromConfigs")

	templateData := make(map[string]interface{})
	templateData["volume"] = volConfig
	templateData["config"] = driverConfig
	labels, labelErr := pool.GetTemplatizedLabelsJSON(
		ctx, storage.ProvisioningLabelTag, labelLimit, templateData)
	if labelErr != nil {
		labels, labelErr = pool.GetLabelsJSON(ctx, storage.ProvisioningLabelTag, labelLimit)
		if labelErr != nil {
			return "", labelErr
		}
	}

	return labels, labelErr
}

// ConstructPoolForLabels creates a new storage pool with a given name template and labels. It sets the internal
// attributes of the pool with the provided name template and sets the pool's attributes with the provided labels.
// The function returns the newly created storage pool.
func ConstructPoolForLabels(nameTemplate string, labels map[string]string) *storage.StoragePool {
	pool := &storage.StoragePool{}
	pool.SetInternalAttributes(map[string]string{
		NameTemplate: nameTemplate,
	},
	)
	pool.SetAttributes(map[string]sa.Offer{
		sa.Labels: sa.NewLabelOffer(labels),
	})

	return pool
}

func subtractUintFromSizeString(size string, val uint64) (string, error) {
	sizeBytesString, _ := capacity.ToBytes(size)
	sizeBytes, err := convert.ToUint64(sizeBytesString)
	if err != nil {
		return "", fmt.Errorf("invalid size string: %v", err)
	}
	if val > sizeBytes {
		return "", errors.New("right-hand term too large")
	}
	return strconv.FormatUint(sizeBytes-val, 10), nil
}

// adds LUKS overhead iff luksEncryption is a true boolean string. Logs an error if the luksEncryption string is not a boolean.
func incrementWithLUKSMetadataIfLUKSEnabled(ctx context.Context, size uint64, luksEncryption string) uint64 {
	isLUKS, err := strconv.ParseBool(luksEncryption)
	if err != nil && luksEncryption != "" {
		Logc(ctx).WithError(err).Debug("Could not parse luksEncryption string.")
	}

	if isLUKS {
		return size + luks.MetadataSize
	}

	return size
}

// removes LUKS overhead iff luksEncryption is a true boolean string. Logs an error if the luksEncryption string is not a boolean or size is too small.
func decrementWithLUKSMetadataIfLUKSEnabled(ctx context.Context, size uint64, luksEncryption string) uint64 {
	isLUKS, err := strconv.ParseBool(luksEncryption)
	if err != nil && luksEncryption != "" {
		Logc(ctx).WithError(err).Debug("Could not parse luksEncryption string.")
	}

	if luks.MetadataSize > size {
		Logc(ctx).WithError(err).WithField("size", size).Error("Size too small to subtract LUKS metadata.")
		return 0
	}

	if isLUKS {
		return size - luks.MetadataSize
	}

	return size
}

// deleteAutomaticSnapshot deletes a snapshot that was created automatically during volume clone creation.
// An automatic snapshot is detected by the presence of CloneSourceSnapshotInternal in the volume config
// while CloneSourceSnapshot is not set.  This method is called after the volume has been deleted, and it
// will only attempt snapshot deletion if the clone volume deletion completed without error.  This is a
// best-effort method, and any errors encountered will be logged but not returned.
func deleteAutomaticSnapshot(
	ctx context.Context, driver storage.Driver, volDeleteError error, volConfig *storage.VolumeConfig,
	snapshotDelete func(context.Context, string, string) error,
) {
	name := volConfig.InternalName
	source := volConfig.CloneSourceVolumeInternal
	snapshotInternal := volConfig.CloneSourceSnapshotInternal
	snapshot := volConfig.CloneSourceSnapshot

	fields := LogFields{
		"Method":       "DeleteAutomaticSnapshot",
		"Type":         "ontap_common",
		"snapshotName": snapshotInternal,
		"volumeName":   name,
	}

	methodDebugTraceFlags := driver.GetCommonConfig(ctx).DebugTraceFlags["method"]
	Logd(ctx, driver.Name(), methodDebugTraceFlags).WithFields(fields).Trace(">>>> deleteAutomaticSnapshot")
	defer Logd(ctx, driver.Name(), methodDebugTraceFlags).WithFields(fields).Trace("<<<< deleteAutomaticSnapshot")

	logFields := LogFields{
		"snapshotName":    snapshotInternal,
		"cloneSourceName": source,
		"cloneName":       name,
	}

	// Check if there is anything to do
	if !(snapshot == "" && snapshotInternal != "") {
		Logc(ctx).WithFields(logFields).Debug("No automatic clone source snapshot exists, skipping cleanup.")
		return
	}

	// If the clone volume couldn't be deleted, don't attempt to delete any automatic snapshot.
	if volDeleteError != nil {
		Logc(ctx).WithFields(logFields).Debug("Error deleting volume, skipping automatic snapshot cleanup.")
		return
	}

	if err := snapshotDelete(ctx, volConfig.CloneSourceSnapshotInternal, volConfig.CloneSourceVolumeInternal); err != nil {
		if api.IsNotFoundError(err) {
			Logc(ctx).WithFields(logFields).Debug("Automatic snapshot not found, skipping cleanup.")
		} else {
			Logc(ctx).WithFields(logFields).WithError(err).Error("Error deleting automatic snapshot. " +
				"Any automatic snapshot must be manually deleted.")
		}
	}
}

// removeExportPolicyRules takes an export policy name,
// retrieves its rules and matches the rules that exist to the IP addresses from the node.
// Any matched IP addresses will be removed from the export policy.
// NOTE: Caller MUST hold the exportPolicyMutex for exportPolicy before calling this function.
func removeExportPolicyRules(
	ctx context.Context, exportPolicy string, publishInfo *tridentmodels.VolumePublishInfo, clientAPI api.OntapAPI,
) error {
	fields := LogFields{
		"Method":     "removeExportPolicyRules",
		"policyName": exportPolicy,
		"nodeIPs":    publishInfo.HostIP,
	}

	Logc(ctx).WithFields(fields).Debug(">>>> removeExportPolicyRules")
	defer Logc(ctx).WithFields(fields).Debug("<<<< removeExportPolicyRules")

	// CNVA-AWARE EXPORT POLICY MANAGEMENT:
	// Instead of blindly removing rules for the departing node, we implement "keep only active nodes" logic.
	// This is critical for CNVA where multiple PVCs (primary + subordinates) share the same export policy.
	// We must preserve rules for all remaining active nodes that still need access to the shared volume.

	// When all nodes have been unpublished
	if publishInfo.Nodes == nil || len(publishInfo.Nodes) == 0 {
		Logc(ctx).WithFields(fields).Debug("No active nodes remaining, removing ALL export policy rules.")

		// Get all existing rules and remove them
		existingRules, err := clientAPI.ExportRuleList(ctx, exportPolicy)
		if err != nil {
			Logc(ctx).WithFields(LogFields{
				"policyName": exportPolicy,
				"error":      err,
			}).WithError(err).Error("Failed to list export policy rules for cleanup.")
			return err
		}

		// Remove all existing rules
		for ruleIndex := range existingRules {
			if err := clientAPI.ExportRuleDestroy(ctx, exportPolicy, ruleIndex); err != nil {
				Logc(ctx).WithFields(LogFields{
					"policyName": exportPolicy,
					"ruleIndex":  ruleIndex,
				}).WithError(err).Error("Failed to remove export policy rule during full cleanup.")
				// Continue removing other rules even if one fails
			} else {
				Logc(ctx).WithFields(LogFields{
					"policyName": exportPolicy,
					"ruleIndex":  ruleIndex,
				}).Debug("Removed export policy rule during full cleanup.")
			}
		}

		Logc(ctx).WithFields(LogFields{
			"policyName":        exportPolicy,
			"totalRulesRemoved": len(existingRules),
		}).Debug("All export policy rules removed for empty volume.")
		return nil
	}

	// Build set of IPs that should be KEPT (all active nodes)
	activeNodeIPs := make(map[string]struct{})
	for _, node := range publishInfo.Nodes {
		for _, ip := range node.IPs {
			ip = strings.TrimSpace(ip)
			activeNodeIPs[ip] = struct{}{}
		}
	}

	// Get existing export policy rules
	existingExportRules, err := clientAPI.ExportRuleList(ctx, exportPolicy)
	if err != nil {
		Logc(ctx).WithFields(LogFields{
			"policyName": exportPolicy,
			"error":      err,
		}).WithError(err).Error("Failed to list existing export policy rules.")
		return err
	}

	var removeRuleIndexes []int

	// Analyze each existing rule to determine if it should be kept or removed
	for ruleIndex, clientMatch := range existingExportRules {
		clientIPs := strings.Split(clientMatch, ",")
		shouldKeepRule := false

		// Check if ANY IP in this rule should be preserved (belongs to active nodes)
		for _, singleClientIP := range clientIPs {
			singleClientIP = strings.TrimSpace(singleClientIP)
			if _, shouldKeep := activeNodeIPs[singleClientIP]; shouldKeep {
				shouldKeepRule = true
				break
			}
		}

		if !shouldKeepRule {
			// This rule contains ONLY IPs that are no longer active - safe to remove
			removeRuleIndexes = append(removeRuleIndexes, ruleIndex)
		}
	}

	// Remove rules that contain only inactive node IPs
	for _, ruleIndex := range removeRuleIndexes {
		ruleToRemove := existingExportRules[ruleIndex]

		if err = clientAPI.ExportRuleDestroy(ctx, exportPolicy, ruleIndex); err != nil {
			Logc(ctx).WithFields(LogFields{
				"policyName":   exportPolicy,
				"ruleIndex":    ruleIndex,
				"ruleToRemove": ruleToRemove,
				"error":        err,
			}).WithError(err).Error("Failed to remove export policy rule.")
		} else {
			Logc(ctx).WithFields(LogFields{
				"policyName":  exportPolicy,
				"ruleIndex":   ruleIndex,
				"removedRule": ruleToRemove,
			}).Debug("Removed export policy rule.")
		}
	}

	// Get final rules after cleanup
	finalExportRules, err := clientAPI.ExportRuleList(ctx, exportPolicy)
	if err != nil {
		Logc(ctx).WithFields(LogFields{
			"policyName": exportPolicy,
			"error":      err,
		}).WithError(err).Error("Could not list final export policy rules.")
	} else {
		Logc(ctx).WithFields(LogFields{
			"policyName":        exportPolicy,
			"finalExportRules":  finalExportRules,
			"finalRuleCount":    len(finalExportRules),
			"originalRuleCount": len(existingExportRules),
			"removedRuleCount":  len(removeRuleIndexes),
		}).Debug("Export policy cleanup completed.")
	}

	return nil
}

func deleteAutomaticASASnapshot(
	ctx context.Context,
	config *drivers.OntapStorageDriverConfig, client api.OntapAPI,
	volConfig *storage.VolumeConfig,
) {
	name := volConfig.InternalName
	source := volConfig.CloneSourceVolumeInternal
	snapshotInternal := volConfig.CloneSourceSnapshotInternal
	snapshot := volConfig.CloneSourceSnapshot

	fields := LogFields{
		"Method":       "DeleteAutomaticASASnapshot",
		"Type":         "ontap_common",
		"snapshotName": snapshotInternal,
		"volumeName":   name,
	}

	Logd(ctx, config.StorageDriverName,
		config.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> deleteAutomaticASASnapshot")
	defer Logd(ctx, config.StorageDriverName,
		config.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< deleteAutomaticASASnapshot")

	logFields := LogFields{
		"snapshotName":    snapshotInternal,
		"cloneSourceName": source,
		"cloneName":       name,
	}

	// Automatic snapshot when created will set snapshotInternal field and leave snapshot field empty. Check if such exists.
	if !(snapshot == "" && snapshotInternal != "") {
		Logc(ctx).WithFields(logFields).Debug("No automatic ASA clone source snapshot exists, skipping cleanup.")
		return
	}

	// Delete automatic ASA snapshot with backoff retry to handle busy snapshots case
	deleteSnapshot := func() error {
		if err := client.StorageUnitSnapshotDelete(ctx, snapshotInternal, source); err != nil {
			if api.IsNotFoundError(err) {
				// Snapshot is already deleted. Nothing to clean up.
				Logc(ctx).WithFields(logFields).Debug("Automatic ASA snapshot not found, skipping cleanup.")
				return nil
			} else if api.IsSnapshotBusyError(err) {
				// Snapshot is busy. Retry after some time.
				Logc(ctx).WithFields(logFields).WithError(err).Error("Error deleting automatic ASA snapshot. " +
					"Snapshot is busy. Retrying after some time.")
				return err
			} else {
				// Some other error occurred. Log the error and ask to do cleanup manually.
				Logc(ctx).WithFields(logFields).WithError(err).Error("Error deleting automatic ASA snapshot. " +
					"Any automatic snapshot must be manually deleted.")
				return nil
			}
		}

		return nil
	}

	statusNotify := func(err error, duration time.Duration) {
		logFields["increment"] = duration
		Logc(ctx).WithFields(logFields).Debug("Automatic ASA Snapshot is not deleted, waiting.")
	}

	statusBackoff := backoff.NewExponentialBackOff()
	statusBackoff.InitialInterval = 2 * time.Second
	statusBackoff.Multiplier = 2
	statusBackoff.RandomizationFactor = 0.1
	statusBackoff.MaxElapsedTime = 10 * time.Second

	// Delete automatic ASA snapshot using an exponential backoff
	if err := backoff.RetryNotify(deleteSnapshot, statusBackoff, statusNotify); err != nil {
		Logc(ctx).WithFields(logFields).Warnf("Automatic ASA Snapshot not deleted even after %3.2f seconds."+
			"Any automatic snapshot must be manually deleted.",
			statusBackoff.MaxElapsedTime.Seconds())
		return
	}

	return
}

// createASASnapshot Creates a snapshot for ASA unit.
func createASASnapshot(
	ctx context.Context, snapConfig *storage.SnapshotConfig,
	config *drivers.OntapStorageDriverConfig, client api.OntapAPI,
) (*storage.Snapshot, error) {
	internalSnapName := snapConfig.InternalName
	internalVolName := snapConfig.VolumeInternalName

	fields := LogFields{
		"Method":       "createASASnapshot",
		"Type":         "ontap_common",
		"snapshotName": internalSnapName,
		"volumeName":   internalVolName,
	}
	Logd(ctx, config.StorageDriverName,
		config.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> createASASnapshot")
	defer Logd(ctx, config.StorageDriverName,
		config.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< createASASnapshot")

	// Create the snapshot for ASA unit
	if err := client.StorageUnitSnapshotCreate(ctx, internalSnapName, internalVolName); err != nil {
		return nil, err
	}

	snap, err := client.StorageUnitSnapshotInfo(ctx, internalSnapName, internalVolName)
	if err != nil {
		return nil, err
	}

	if snap == nil {
		// unlikely case
		return nil, fmt.Errorf("no snapshot with name %v could be created for volume %v", internalSnapName, internalVolName)
	}

	Logc(ctx).WithFields(LogFields{
		"snapshotName": internalSnapName,
		"volumeName":   internalVolName,
		"created":      snap.CreateTime,
	}).Debug("Found snapshot.")

	return &storage.Snapshot{
		Config:  snapConfig,
		Created: snap.CreateTime,
		State:   storage.SnapshotStateOnline,
	}, nil
}

// getASASnapshot gets an ASA snapshot.  To distinguish between an API error reading the snapshot
// and a non-existent snapshot, this method may return (nil, nil).
func getASASnapshot(
	ctx context.Context, snapConfig *storage.SnapshotConfig,
	config *drivers.OntapStorageDriverConfig, client api.OntapAPI,
) (*storage.Snapshot, error) {
	internalSnapName := snapConfig.InternalName
	internalVolName := snapConfig.VolumeInternalName

	fields := LogFields{
		"Method":       "getASASnapshot",
		"Type":         "ontap_common",
		"snapshotName": internalSnapName,
		"volumeName":   internalVolName,
	}
	Logd(ctx, config.StorageDriverName, config.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> GetSnapshot")
	defer Logd(ctx, config.StorageDriverName,
		config.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< GetSnapshot")

	snap, err := client.StorageUnitSnapshotInfo(ctx, internalSnapName, internalVolName)
	if err != nil {
		if errors.IsNotFoundError(err) {
			return nil, nil
		} else {
			return nil, err
		}
	}

	Logc(ctx).WithFields(LogFields{
		"snapshotName": internalSnapName,
		"volumeName":   internalVolName,
		"created":      snap.CreateTime,
	}).Debug("Found snapshot.")

	return &storage.Snapshot{
		Config:  snapConfig,
		Created: snap.CreateTime,
		State:   storage.SnapshotStateOnline,
	}, nil
}

// getVolumeSnapshotList returns the list of snapshots associated with the named volume.
func getASASnapshotList(
	ctx context.Context, volConfig *storage.VolumeConfig,
	config *drivers.OntapStorageDriverConfig, client api.OntapAPI,
) ([]*storage.Snapshot, error) {
	internalVolName := volConfig.InternalName

	fields := LogFields{
		"Method":     "getASASnapshotList",
		"Type":       "ontap_common",
		"volumeName": internalVolName,
	}
	Logd(ctx, config.StorageDriverName,
		config.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> getASASnapshotList")
	defer Logd(ctx, config.StorageDriverName,
		config.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< getASASnapshotList")

	snapshots, err := client.StorageUnitSnapshotList(ctx, internalVolName)
	if err != nil {
		return nil, fmt.Errorf("error enumerating snapshots: %v", err)
	}

	if snapshots == nil {
		return nil, fmt.Errorf("no snapshots found for volume %v", internalVolName)
	}

	result := make([]*storage.Snapshot, 0)

	for _, snap := range *snapshots {

		Logc(ctx).WithFields(LogFields{
			"name":       snap.Name,
			"accessTime": snap.CreateTime,
		}).Debug("Snapshot")

		snapshot := &storage.Snapshot{
			Config: &storage.SnapshotConfig{
				Version:            tridentconfig.OrchestratorAPIVersion,
				Name:               snap.Name,
				InternalName:       snap.Name,
				VolumeName:         volConfig.Name,
				VolumeInternalName: volConfig.InternalName,
			},
			Created: snap.CreateTime,
			State:   storage.SnapshotStateOnline,
		}

		result = append(result, snapshot)
	}

	return result, nil
}

// restoreASASnapshot restores an ASA volume (in place) from a snapshot.
func restoreASASnapshot(
	ctx context.Context, snapConfig *storage.SnapshotConfig,
	config *drivers.OntapStorageDriverConfig, client api.OntapAPI,
) error {
	internalSnapName := snapConfig.InternalName
	internalVolName := snapConfig.VolumeInternalName

	fields := LogFields{
		"Method":       "restoreASASnapshot",
		"Type":         "ontap_common",
		"snapshotName": internalSnapName,
		"volumeName":   internalVolName,
	}
	Logd(ctx, config.StorageDriverName,
		config.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> RestoreASASnapshot")
	defer Logd(ctx, config.StorageDriverName,
		config.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< RestoreASASnapshot")

	if err := client.StorageUnitSnapshotRestore(ctx, internalSnapName, internalVolName); err != nil {
		return err
	}

	Logc(ctx).WithFields(LogFields{
		"snapshotName": internalSnapName,
		"volumeName":   internalVolName,
	}).Debug("Restored snapshot.")

	return nil
}

func deleteASASnapshot(
	ctx context.Context, snapConfig *storage.SnapshotConfig,
	config *drivers.OntapStorageDriverConfig, client api.OntapAPI,
	cloneSplitTimers *sync.Map,
) error {
	internalSnapName := snapConfig.InternalName
	internalVolName := snapConfig.VolumeInternalName

	fields := LogFields{
		"Method":       "deleteASASnapshot",
		"Type":         "ontap_common",
		"snapshotName": internalSnapName,
		"volumeName":   internalVolName,
	}
	Logd(ctx, config.StorageDriverName,
		config.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> DeleteASASnapshot")
	defer Logd(ctx, config.StorageDriverName,
		config.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< DeleteASASnapshot")

	if err := deleteHeldSnapshot(ctx, snapConfig, config, cloneSplitTimers,
		func(ctx context.Context) error {
			return client.StorageUnitSnapshotDelete(ctx, internalSnapName, internalVolName)
		},
		func(ctx context.Context) error {
			return SplitASAVolumeFromBusySnapshot(
				ctx, snapConfig, config, client, client.StorageUnitCloneSplitStart,
			)
		},
	); err != nil {
		return err
	}

	Logc(ctx).WithFields(LogFields{
		"snapshotName": internalSnapName,
		"volumeName":   internalVolName,
	}).Debug("Deleted ASA snapshot.")

	return nil
}

// cloneASAvol clones an ASA volume from a snapshot.  The clone name must not already exist.
func cloneASAvol(
	ctx context.Context, cloneVolConfig *storage.VolumeConfig,
	split bool, config *drivers.OntapStorageDriverConfig,
	client api.OntapAPI,
) error {
	name := cloneVolConfig.InternalName
	source := cloneVolConfig.CloneSourceVolumeInternal
	snapshot := cloneVolConfig.CloneSourceSnapshotInternal

	fields := LogFields{
		"Method":   "cloneASAvol",
		"Type":     "ontap_common",
		"name":     name,
		"source":   source,
		"snapshot": snapshot,
		"split":    split,
	}
	Logd(ctx, config.StorageDriverName, config.DebugTraceFlags["method"]).WithFields(fields).Trace(">>>> cloneASAvol")
	defer Logd(ctx, config.StorageDriverName,
		config.DebugTraceFlags["method"]).WithFields(fields).Trace("<<<< cloneASAvol")

	// If the storage unit (could be LUN or NVMe namespace) corresponding to the clone name already exists, return an error
	exists, err := client.StorageUnitExists(ctx, name)
	if err != nil {
		return fmt.Errorf("error checking for existing volume: %v", err)
	}

	if exists {
		return drivers.NewVolumeExistsError(name)
	}

	// If no specific snapshot was requested, create one
	if snapshot == "" {
		snapshot = storage.GenerateUniqueSnapshotName()
		if err = client.StorageUnitSnapshotCreate(ctx, snapshot, source); err != nil {
			return err
		}
		cloneVolConfig.CloneSourceSnapshotInternal = snapshot
	}

	// Create the clone based on a snapshot
	if err = client.StorageUnitCloneCreate(ctx, name, source, snapshot); err != nil {
		return err
	}

	// Split the clone if requested
	if split {
		if err := client.StorageUnitCloneSplitStart(ctx, name); err != nil {
			return fmt.Errorf("error splitting clone: %v", err)
		}
	}

	return nil
}

// purgeRecoveryQueueVolume is best effort
func purgeRecoveryQueueVolume(ctx context.Context, api api.OntapAPI, volumeName string) {
	recoveryQueueVolumeName, err := api.VolumeRecoveryQueueGetName(ctx, volumeName)
	if err != nil {
		Logc(ctx).WithField("volume",
			volumeName).Errorf("error getting volume from ONTAP recovery queue: %v", err)
		return
	}

	if err = api.VolumeRecoveryQueuePurge(ctx, recoveryQueueVolumeName); err != nil {
		Logc(ctx).WithField("volume",
			volumeName).Errorf("error purging volume from ONTAP recovery queue: %v", err)
	}
}

// getSMBShareNamePath constructs the SMB share name and path based on the provided parameters.
func getSMBShareNamePath(flexvol, name string, secureSMBEnabled bool) (string, string) {
	if secureSMBEnabled {
		return name, "/" + flexvol + "/" + name
	}
	return flexvol, "/" + flexvol
}

// getUniqueNodeSpecificSubsystemName generates a subsystem name combining node name and Trident UUID along with a prefix.
// If the generated subsystem name exceeds the maximum length, it attempts to shorten the Trident UUID.
// If it still exceeds the maximum length, it generates a hash of the subsystem name and truncates the hash if needed.
func getUniqueNodeSpecificSubsystemName(
	nodeName, tridentUUID, prefix string, maxSubsystemLength int,
) (string, string, error) {
	// Ensure node name is not empty
	if len(nodeName) == 0 {
		return "", "", fmt.Errorf("failed to generate susbsystem name for node %v; node name is empty", nodeName)
	}

	// Ensure Trident UUID is not empty
	if len(tridentUUID) == 0 {
		return "", "", fmt.Errorf("failed to generate susbsystem name for node %v; Trident UUID is empty", nodeName)
	}

	// Construct the subsystem name
	completeSSName := fmt.Sprintf("%s_%s_%s", prefix, nodeName, tridentUUID)
	// Skip any underscores at the beginning
	completeSSName = strings.TrimLeft(completeSSName, "_")
	finalSSName := completeSSName

	// Ensure the final name does not exceed the maximum length
	if len(finalSSName) > maxSubsystemLength {
		// Try reducing character count of Trident UUID.
		// Convert it to raw bytes and then do base64 encoding. This returns 24 character string.
		u, err := uuid.Parse(tridentUUID)
		if err != nil {
			return "", "", fmt.Errorf("failed to generate susbsystem name for node %v; %w", nodeName, err)
		}

		base64Str := base64.StdEncoding.EncodeToString(u[:])
		finalSSName = fmt.Sprintf("%s_%s_%s", prefix, nodeName, base64Str)
		finalSSName = strings.TrimLeft(finalSSName, "_")

		if len(finalSSName) > maxSubsystemLength {
			// If even after Trident UUID reduction, the length is more than max length,
			// then generate a hash and truncate if needed.
			finalSSName = fmt.Sprintf("%x", sha256.Sum256([]byte(completeSSName)))
			if len(finalSSName) > maxSubsystemLength {
				finalSSName = finalSSName[:maxSubsystemLength]
			}
		}
	}

	return completeSSName, finalSSName, nil
}

// nodeSpecificSubsystemNameForUnpublish returns the per-node subsystem name that Publish uses for the host in
// publishInfo, or "" if it can't be determined.
func nodeSpecificSubsystemNameForUnpublish(publishInfo *tridentmodels.VolumePublishInfo, prefix string) string {
	_, name, err := getUniqueNodeSpecificSubsystemName(
		publishInfo.HostName, publishInfo.TridentUUID, prefix, maximumSubsystemNameLength)
	if err != nil {
		return ""
	}
	return name
}

// createFlexvol creates a FlexVol volume using the provided OntapAPI and volume configuration.
// If the API supports balanced placement and the system is disaggregated, it uses VolumeCreateBalanced
// with balanced placement; otherwise, it uses the standard VolumeCreate method.  The use of balanced
// placement is signaled by the use of the virtual aggregate "managed_storage_pool".
// createFlexvol creates a FlexVol and returns the UUID ONTAP assigned to it, which is empty when the
// backend does not report one (the ZAPI and balanced-placement paths). Callers persist the UUID so
// the volume can later be deleted by UUID, avoiding the REST name index that ONTAP updates
// asynchronously.
func createFlexvol(ctx context.Context, ontapAPI api.OntapAPI, volume api.Volume) (string, error) {
	Logc(ctx).WithFields(LogFields{"Method": "createFlexvol", "Name": volume.Name}).Debug(">>>> createFlexvol")
	defer Logc(ctx).WithFields(LogFields{"Method": "createFlexvol", "Name": volume.Name}).Debug("<<<< createFlexvol")

	useBalancedPlacement := len(volume.Aggregates) > 0 && volume.Aggregates[0] == managedStoragePoolName

	// AFX systems always select the managed pool, but we can only use balanced placement on 9.19.1+.
	// If AFX ONTAP is older, we have to use the legacy volume API without specifying aggregates.
	afx := ontapAPI.IsDisaggregated() && !ontapAPI.IsSANOptimized()
	if afx && !ontapAPI.SupportsFeature(ctx, api.BalancedPlacement) {
		useBalancedPlacement = false
		volume.Aggregates = []string{}
	}

	var volumeUUID string
	var err error
	if useBalancedPlacement {
		volumeUUID, err = ontapAPI.VolumeCreateBalanced(ctx, volume)
	} else {
		volumeUUID, err = ontapAPI.VolumeCreate(ctx, volume)
	}
	if err != nil {
		return "", err
	}

	// REST volume create sets autosize in the request; ZAPI volume-create and REST balanced
	// (application container) create have no autosize fields.
	if volume.AutosizePolicy != nil && (useBalancedPlacement || !ontapAPI.IsREST()) {
		if err = applyOntapAutosizePolicy(ctx, ontapAPI, volume.Name, volumeUUID, volume.AutosizePolicy); err != nil {
			newVolConfig := &storage.VolumeConfig{InternalName: volume.Name, BackendVolumeID: volumeUUID}
			if destroyErr := destroyFlexvol(ctx, ontapAPI, newVolConfig, true, true); destroyErr != nil {
				return "", errors.Join(err,
					fmt.Errorf("destroy volume %s after autosize failure: %w", volume.Name, destroyErr))
			}
			return "", err
		}
	}

	Logc(ctx).WithField("name", volume.Name).Debug("Created flexvol.")

	return volumeUUID, nil
}

// destroyFlexvol deletes the FlexVol backing volConfig, treating an already-absent volume as
// success so the delete is idempotent. When volConfig records the backend volume ID (the FlexVol
// UUID on ONTAP) it deletes by UUID, which addresses the volume directly and avoids the REST name
// index that ONTAP updates asynchronously — the index can otherwise report a just-created volume as
// already gone and leave it orphaned. It falls back to deleting by name when no ID is recorded (a
// volume created before the ID was tracked, or a backend such as ZAPI that does not report one) or
// when the backend cannot delete by UUID (ZAPI returns UnsupportedError).
func destroyFlexvol(
	ctx context.Context, ontapAPI api.OntapAPI, volConfig *storage.VolumeConfig, force, skipRecoveryQueue bool,
) error {
	name := volConfig.InternalName

	if volConfig.BackendVolumeID != "" {
		err := ontapAPI.VolumeDestroyByUUID(ctx, volConfig.BackendVolumeID, name, force, skipRecoveryQueue)
		switch {
		case err == nil:
			return nil
		case errors.IsNotFoundError(err):
			Logc(ctx).WithFields(LogFields{"volume": name, "uuid": volConfig.BackendVolumeID}).
				Debug("Volume already deleted.")
			return nil
		case errors.IsUnsupportedError(err):
			// The backend cannot delete by UUID (e.g. ZAPI); delete by name.
			Logc(ctx).WithFields(LogFields{"volume": name, "uuid": volConfig.BackendVolumeID}).
				Debug("Deleting volume by name instead of UUID.")
		default:
			return err
		}
	}

	if err := ontapAPI.VolumeDestroy(ctx, name, force, skipRecoveryQueue); err != nil {
		if errors.IsNotFoundError(err) {
			Logc(ctx).WithField("volume", name).Debug("Volume already deleted.")
			return nil
		}
		return err
	}
	return nil
}

// destroyLeftover removes a FlexVol or FlexGroup left behind by an earlier create attempt that the current
// request cannot reuse. A nil error means the volume is gone: both transports complete the delete before the
// destroy call returns, so its name can be reused immediately. Any failure is reported as VolumeDeletingError,
// because a failed destroy does not prove the volume is gone: the core keeps the create's transaction and retries
// on this pool instead of moving to another one and orphaning the leftover.
//
// Callers destroy into ONTAP's recovery queue: automatic reconciliation must be less destructive than an
// explicit user delete, so a mistaken decision stays recoverable.
func destroyLeftover(
	ctx context.Context, kind, name, reason string, destroy func(context.Context) error,
) error {
	deleteCtx, cancel := context.WithTimeout(ctx, api.VolumeDeleteTimeout())
	defer cancel()

	Logc(ctx).WithFields(LogFields{"volume": name, "reason": reason}).
		Warningf("Destroying %s left over from an earlier create attempt.", kind)

	if err := destroy(deleteCtx); err != nil {
		Logc(ctx).WithError(err).WithField("volume", name).Errorf("Could not clean up %s.", kind)
		if api.IsVolumeBusyError(err) {
			return errors.VolumeDeletingError("%s %s that could not be reused (%s) is still busy deleting: %v",
				kind, name, reason, err)
		}
		return errors.VolumeDeletingError("could not destroy unusable %s %s (%s); cleanup will be retried: %v",
			kind, name, reason, err)
	}
	return nil
}

// destroyUnusableVolume removes a leftover FlexVol, by its UUID when one is known: a REST destroy by UUID
// addresses that exact volume and is not subject to the lag in ONTAP's name index.
func destroyUnusableVolume(ctx context.Context, client api.OntapAPI, name, volumeID, reason string) error {
	leftover := &storage.VolumeConfig{InternalName: name, BackendVolumeID: volumeID}
	destroy := func(ctx context.Context) error { return destroyFlexvol(ctx, client, leftover, true, false) }
	return destroyLeftover(ctx, "volume", name, reason, destroy)
}

// destroyUnusableVolumeForRetry removes a leftover FlexVol and, once it is confirmed gone, drops its UUID from
// volConfig and asks the core to retry the create from scratch.
func destroyUnusableVolumeForRetry(
	ctx context.Context, client api.OntapAPI, volConfig *storage.VolumeConfig, volumeID, reason string,
) error {
	name := volConfig.InternalName
	if err := destroyUnusableVolume(ctx, client, name, volumeID, reason); err != nil {
		return err
	}
	volConfig.BackendVolumeID = ""
	return errors.VolumeCreatingError("destroyed volume %s that could not be reused (%s); retrying the create",
		name, reason)
}

// destroyUnusableFlexgroupForRetry removes a leftover FlexGroup and, once it is confirmed gone, asks the core to
// retry the create from scratch.
func destroyUnusableFlexgroupForRetry(ctx context.Context, client api.OntapAPI, name, reason string) error {
	destroy := func(ctx context.Context) error { return client.FlexgroupDestroy(ctx, name, true, false) }
	if err := destroyLeftover(ctx, "FlexGroup", name, reason, destroy); err != nil {
		return err
	}
	return errors.VolumeCreatingError("destroyed FlexGroup %s that could not be reused (%s); retrying the create",
		name, reason)
}

// rollbackFailedCreate removes the FlexVol a failed LUN or namespace create left behind and, once the FlexVol is
// confirmed gone, returns failure so the caller can report it or try another pool. If the FlexVol may still
// exist, because it stayed busy or the destroy failed, destroyUnusableVolume's VolumeDeletingError is returned
// instead so the create stays on this pool: another attempt would collide with the same name.
func rollbackFailedCreate(
	ctx context.Context, client api.OntapAPI, volConfig *storage.VolumeConfig, failure error,
) error {
	if err := destroyUnusableVolume(ctx, client, volConfig.InternalName, volConfig.BackendVolumeID,
		failure.Error()); err != nil {
		return err
	}
	volConfig.BackendVolumeID = ""
	return failure
}

// reconcileExistingVolumeForCreate prepares a FlexVol left behind by an earlier Create for reuse by the
// current request: it waits for ONTAP to finish building the volume, validates its attributes and repairs
// the ones ONTAP still accepts.
//
// A FlexVol that has not come online, or that cannot be read, is left in place and reported as still
// creating, which keeps the core's transaction pinned to this backend and pool: destroying it would restart a
// slow create or act on a volume whose state is unknown. A FlexVol that does not match the request, or cannot
// be repaired (for instance because the aggregate has no room to grow it), is destroyed: no pod can be using
// it before Create succeeds, and a retry from a clean create can fail over to another pool.
func reconcileExistingVolumeForCreate(
	ctx context.Context, client api.OntapAPI, volConfig *storage.VolumeConfig, desired api.Volume,
	allowedAggregates []string,
) error {
	name := desired.Name

	state, err := client.VolumeWaitForStates(ctx, name, []string{"online"}, []string{"error"},
		maxFlexvolResumeWait)
	if err != nil {
		var terminal *api.TerminalStateError
		if errors.As(err, &terminal) {
			// Destroy the volume that is there now: a recorded UUID may belong to an earlier volume of the same
			// name, and destroying that would report success and leave this one behind.
			return destroyUnusableVolumeForRetry(ctx, client, volConfig, liveVolumeID(ctx, client, volConfig),
				fmt.Sprintf("volume is in state %q", state))
		}
		return errors.VolumeCreatingError("volume %s is not online yet (state %q): %v", name, state, err)
	}

	existing, err := client.VolumeInfo(ctx, name)
	if err != nil {
		// Neither transport distinguishes a missing volume from an unreadable one here: ZAPI and REST both
		// report a VolumeReadError. Ask whether the volume is still there only to report the more specific
		// cause; either way the create is retried.
		if exists, existsErr := client.VolumeExists(ctx, name); existsErr == nil && !exists {
			return errors.VolumeCreatingError("volume %s is no longer present; retrying the create", name)
		}
		return errors.VolumeCreatingError("could not read existing volume %s; retrying the create: %v", name, err)
	}

	if err = reconcileExistingFlexvol(ctx, client, existing, desired, allowedAggregates); err != nil {
		// Destroy the volume that was just inspected, by the UUID ONTAP reported for it when there is one.
		volumeID := existing.UUID
		if volumeID == "" {
			volumeID = volConfig.BackendVolumeID
		}
		return destroyUnusableVolumeForRetry(ctx, client, volConfig, volumeID, err.Error())
	}

	// Record the UUID ONTAP just reported, so a later destroy addresses this exact volume and keeps the
	// protection UUID addressing gives against the lag in ONTAP's name index. The volume name is derived from
	// the PVC and is unique, so a same-name volume is the same logical volume even when it was recreated with a
	// new UUID; the live UUID replaces any recorded one, which a destroy would otherwise treat as already gone.
	if existing.UUID != "" {
		volConfig.BackendVolumeID = existing.UUID
	}

	return nil
}

// reconcileExistingFlexgroupForCreate is the FlexGroup counterpart of reconcileExistingVolumeForCreate. The
// state is read through FlexgroupInfo because the FlexVol state wait cannot see a FlexGroup.
func reconcileExistingFlexgroupForCreate(ctx context.Context, client api.OntapAPI, desired api.Volume) error {
	name := desired.Name
	existing, err := api.WaitForVolumeInfoState(ctx, client.FlexgroupInfo, name, []string{"online"},
		[]string{"error"}, maxFlexvolResumeWait)
	if err != nil {
		state := ""
		if existing != nil {
			state = existing.State
		}
		var terminal *api.TerminalStateError
		if errors.As(err, &terminal) {
			return destroyUnusableFlexgroupForRetry(ctx, client, name, fmt.Sprintf("FlexGroup is in state %q", state))
		}
		return errors.VolumeCreatingError("FlexGroup %s is not online yet (state %q): %v", name, state, err)
	}

	if err = reconcileExistingFlexgroup(ctx, client, existing, desired); err != nil {
		return destroyUnusableFlexgroupForRetry(ctx, client, name, err.Error())
	}
	return nil
}

// liveVolumeID returns the UUID ONTAP reports for the volume named by volConfig, or the recorded one when the
// volume cannot be read or reports none.
func liveVolumeID(ctx context.Context, client api.OntapAPI, volConfig *storage.VolumeConfig) string {
	if info, err := client.VolumeInfo(ctx, volConfig.InternalName); err == nil && info != nil && info.UUID != "" {
		return info.UUID
	}
	return volConfig.BackendVolumeID
}

// checkCreateOnlyAttributes reports whether a FlexVol or FlexGroup left behind by an earlier Create differs from
// the current request in an attribute ONTAP fixes when the volume is created: aggregate placement, space
// guarantee, snapshot policy, snapshot reserve, encryption, security style, owner group, tiering policy and
// whether it is a DP (mirror destination) volume. Such a volume belongs to a different request.
//
// Aggregate placement, encryption, security style, owner group and tiering policy are only compared when both
// sides carry a value, because a request that does not ask for a specific setting takes whatever ONTAP chose, and
// not every transport reports every value; in particular ZAPI does not report a FlexGroup's member aggregates.
func checkCreateOnlyAttributes(existing *api.Volume, desired api.Volume, allowedAggregates []string) error {
	// Balanced placement lets ONTAP choose the aggregates, and the pool stands in for them with a placeholder
	// name no volume reports, so no aggregate is ruled out.
	if len(allowedAggregates) > 0 && !collection.ContainsString(allowedAggregates, managedStoragePoolName) {
		for _, aggregate := range existing.Aggregates {
			if !collection.ContainsString(allowedAggregates, aggregate) {
				return fmt.Errorf("volume uses aggregate %s, which this pool cannot use", aggregate)
			}
		}
	}

	switch {
	case existing.DPVolume != desired.DPVolume:
		return fmt.Errorf("DP volume is %t, request asks for %t", existing.DPVolume, desired.DPVolume)
	case desired.SpaceReserve != "" && existing.SpaceReserve != desired.SpaceReserve:
		return fmt.Errorf("space reserve is %q, request asks for %q", existing.SpaceReserve, desired.SpaceReserve)
	case desired.SnapshotPolicy != "" && existing.SnapshotPolicy != desired.SnapshotPolicy:
		return fmt.Errorf("snapshot policy is %q, request asks for %q", existing.SnapshotPolicy, desired.SnapshotPolicy)
	case desired.SnapshotReserve >= 0 && existing.SnapshotReserve != desired.SnapshotReserve:
		return fmt.Errorf("snapshot reserve is %d%%, request asks for %d%%",
			existing.SnapshotReserve, desired.SnapshotReserve)
	case desired.Encrypt != nil && existing.Encrypt != nil && *existing.Encrypt != *desired.Encrypt:
		return fmt.Errorf("encryption is %t, request asks for %t", *existing.Encrypt, *desired.Encrypt)
	case desired.SecurityStyle != "" && existing.SecurityStyle != "" && existing.SecurityStyle != desired.SecurityStyle:
		return fmt.Errorf("security style is %q, request asks for %q", existing.SecurityStyle, desired.SecurityStyle)
	case desired.TieringPolicy != "" && existing.TieringPolicy != "" &&
		!sameTieringPolicy(existing.TieringPolicy, desired.TieringPolicy):
		return fmt.Errorf("tiering policy is %q, request asks for %q", existing.TieringPolicy, desired.TieringPolicy)
	}
	return nil
}

// lunSizeGranularity is the unit ONTAP rounds a LUN's size up to when it creates it.
const lunSizeGranularity = 512

// roundUpToMultiple returns size rounded up to the next multiple of unit. A unit of zero leaves size unchanged.
func roundUpToMultiple(size, unit uint64) uint64 {
	if unit == 0 || size%unit == 0 {
		return size
	}
	return size + unit - size%unit
}

// parseSizes parses the size ONTAP reports for a leftover object and the size the current request asks for.
func parseSizes(name, existing, desired string) (existingSize, desiredSize uint64, err error) {
	if desiredSize, err = strconv.ParseUint(desired, 10, 64); err != nil {
		return 0, 0, fmt.Errorf("could not parse requested size %q for %s: %w", desired, name, err)
	}
	if existingSize, err = strconv.ParseUint(existing, 10, 64); err != nil {
		return 0, 0, fmt.Errorf("could not parse size %q of %s: %w", existing, name, err)
	}
	return existingSize, desiredSize, nil
}

// reconcileExistingFlexgroup validates a leftover FlexGroup with checkCreateOnlyAttributes and repairs what
// ONTAP accepts on a live FlexGroup: size (grow only), export policy, unix permissions, the label comment and
// the QoS policy group.
func reconcileExistingFlexgroup(
	ctx context.Context, client api.OntapAPI, existing *api.Volume, desired api.Volume,
) error {
	name := desired.Name
	if err := checkCreateOnlyAttributes(existing, desired, desired.Aggregates); err != nil {
		return err
	}

	existingSize, desiredSize, err := parseSizes("FlexGroup "+name, existing.Size, desired.Size)
	if err != nil {
		return err
	}
	if existingSize < desiredSize {
		if err = client.FlexgroupSetSize(ctx, name, desired.Size); err != nil {
			return fmt.Errorf("could not resize FlexGroup %s: %w", name, err)
		}
	}
	if desired.ExportPolicy != "" && existing.ExportPolicy != desired.ExportPolicy {
		if err = client.FlexgroupModifyExportPolicy(ctx, name, desired.ExportPolicy); err != nil {
			return fmt.Errorf("could not set export policy on FlexGroup %s: %w", name, err)
		}
	}
	if desired.UnixPermissions != "" && existing.UnixPermissions != desired.UnixPermissions {
		if err = client.FlexgroupModifyUnixPermissions(ctx, name, name, desired.UnixPermissions); err != nil {
			return fmt.Errorf("could not set unix permissions on FlexGroup %s: %w", name, err)
		}
	}
	if existing.Comment != desired.Comment {
		if err = client.FlexgroupSetComment(ctx, name, name, desired.Comment); err != nil {
			return fmt.Errorf("could not set comment on FlexGroup %s: %w", name, err)
		}
	}
	if desired.Qos.Name != "" && existing.Qos.Name != desired.Qos.Name {
		if err = client.FlexgroupSetQosPolicyGroupName(ctx, name, desired.Qos); err != nil {
			return fmt.Errorf("could not set QoS policy group on FlexGroup %s: %w", name, err)
		}
	}
	return nil
}

// reconcileExistingFlexvol validates a leftover FlexVol with checkCreateOnlyAttributes and repairs what ONTAP
// accepts on a live volume: size, autosize policy, export policy, unix permissions, the label comment and the QoS
// policy group.
//
// The autosize policy is always written when the request carries one. ZAPI and balanced-placement creates set it
// in a separate call once the FlexVol exists, which a create that ONTAP reported as busy never reached, and
// neither transport reports the policy a volume has, so there is nothing to compare it with.
//
// The FlexVol is only ever grown. Shrinking risks discarding blocks ONTAP has already placed, and an
// oversized FlexVol is harmless because the LUN, not the FlexVol, is what the volume reports to the core.
func reconcileExistingFlexvol(
	ctx context.Context, client api.OntapAPI, existing *api.Volume, desired api.Volume,
	allowedAggregates []string,
) error {
	name := desired.Name
	if err := checkCreateOnlyAttributes(existing, desired, allowedAggregates); err != nil {
		return err
	}

	existingSize, desiredSize, err := parseSizes("volume "+name, existing.Size, desired.Size)
	if err != nil {
		return err
	}
	if existingSize < desiredSize {
		Logc(ctx).WithFields(LogFields{
			"volume": name, "size": existingSize, "newSize": desiredSize,
		}).Debug("Growing existing volume to the requested size.")
		if err = client.VolumeSetSize(ctx, name, desired.Size); err != nil {
			return fmt.Errorf("could not resize volume %s: %w", name, err)
		}
	}

	// The autosize maximum is derived from the size the request asks for, so it is written once the volume has
	// been grown to that size.
	if err = applyOntapAutosizePolicy(ctx, client, name, existing.UUID, desired.AutosizePolicy); err != nil {
		return err
	}

	if desired.ExportPolicy != "" && existing.ExportPolicy != desired.ExportPolicy {
		if err = client.VolumeModifyExportPolicy(ctx, name, existing.UUID, desired.ExportPolicy); err != nil {
			return fmt.Errorf("could not set export policy on volume %s: %w", name, err)
		}
	}

	if desired.UnixPermissions != "" && existing.UnixPermissions != desired.UnixPermissions {
		if err = client.VolumeModifyUnixPermissions(ctx, name, name, existing.UUID, desired.UnixPermissions); err != nil {
			return fmt.Errorf("could not set unix permissions on volume %s: %w", name, err)
		}
	}

	if existing.Comment != desired.Comment {
		if err = client.VolumeSetComment(ctx, name, name, existing.UUID, desired.Comment); err != nil {
			return fmt.Errorf("could not set comment on volume %s: %w", name, err)
		}
	}

	// An empty desired policy group means the pool asks for no QoS at all, and ONTAP offers no way to strip one
	// back off a FlexVol, so only a real policy name is worth applying. REST reports fixed and adaptive policy
	// groups in the same field, so the two kinds are compared by name.
	if desired.Qos.Name != "" && existing.Qos.Name != desired.Qos.Name {
		if err = client.VolumeSetQosPolicyGroupName(ctx, name, desired.Qos); err != nil {
			return fmt.Errorf("could not set QoS policy group on volume %s: %w", name, err)
		}
	}

	return nil
}

// sameTieringPolicy reports whether two ONTAP tiering policy values name the same policy. Trident's config
// and ZAPI spell the multi-word policies with a hyphen ("snapshot-only") while REST uses an underscore
// ("snapshot_only"), so the separator carries no meaning in a comparison.
func sameTieringPolicy(a, b string) bool {
	normalize := func(policy string) string {
		return strings.ReplaceAll(strings.ToLower(policy), "-", "_")
	}
	return normalize(a) == normalize(b)
}

// reconcileExistingLun validates a LUN left behind by an earlier Create against the current request and
// grows it or re-points its QoS policy group where ONTAP allows.
//
// OS type, space reservation and space allocation are fixed when the LUN is created, and shrinking a LUN would
// discard blocks ONTAP has already reserved, so any of those means the LUN cannot be reused. Neither transport
// reports the full picture -- ZAPI omits the OS type, and REST omits the space settings -- so each check only
// runs when the value is actually available.
func reconcileExistingLun(ctx context.Context, client api.OntapAPI, existing *api.Lun, desired api.Lun) error {
	if existing.OsType != "" && desired.OsType != "" && existing.OsType != desired.OsType {
		return fmt.Errorf("LUN OS type is %q, request asks for %q", existing.OsType, desired.OsType)
	}
	if existing.SpaceReserved != nil && desired.SpaceReserved != nil &&
		*existing.SpaceReserved != *desired.SpaceReserved {
		return fmt.Errorf("LUN space reservation is %t, request asks for %t",
			*existing.SpaceReserved, *desired.SpaceReserved)
	}
	if existing.SpaceAllocated != nil && desired.SpaceAllocated != nil &&
		*existing.SpaceAllocated != *desired.SpaceAllocated {
		return fmt.Errorf("LUN space allocation is %t, request asks for %t",
			*existing.SpaceAllocated, *desired.SpaceAllocated)
	}

	existingSize, desiredSize, err := parseSizes("LUN "+desired.Name, existing.Size, desired.Size)
	if err != nil {
		return err
	}
	// A LUN created for this request reports its size rounded up to a whole sector, so only a larger LUN is a
	// different one.
	if existingSize > roundUpToMultiple(desiredSize, lunSizeGranularity) {
		return fmt.Errorf("LUN is %d bytes, request asks for %d", existingSize, desiredSize)
	}
	if existingSize < desiredSize {
		Logc(ctx).WithFields(LogFields{
			"LUN": desired.Name, "size": existingSize, "newSize": desiredSize,
		}).Debug("Growing existing LUN to the requested size.")
		if _, err = client.LunSetSize(ctx, desired.Name, desired.Size); err != nil {
			return fmt.Errorf("could not resize LUN %s: %w", desired.Name, err)
		}
	}

	// An empty desired policy group means the pool asks for no QoS at all, and ONTAP offers no way to strip
	// one back off a LUN, so only a real policy name is worth applying.
	if desired.Qos.Name != "" && existing.Qos.Name != desired.Qos.Name {
		if err = client.LunSetQosPolicyGroup(ctx, desired.Name, desired.Qos); err != nil {
			return fmt.Errorf("could not set QoS policy group on LUN %s: %w", desired.Name, err)
		}
	}

	return nil
}

// createFlexgroup creates a FlexGroup volume using the provided OntapAPI and volume configuration.
// If the API supports balanced placement and the system is disaggregated, it uses FlexgroupCreateBalanced
// with balanced placement; otherwise, it uses the standard FlexgroupCreate method.  The calling driver
// signals use of balanced placement via an explicit parameter.
func createFlexgroup(ctx context.Context, ontapAPI api.OntapAPI, volume api.Volume, useBalancedPlacement bool) error {
	Logc(ctx).WithFields(LogFields{"Method": "createFlexgroup", "Name": volume.Name}).Debug(">>>> createFlexgroup")
	defer Logc(ctx).WithFields(LogFields{"Method": "createFlexgroup", "Name": volume.Name}).Debug("<<<< createFlexgroup")

	if useBalancedPlacement {
		if err := ontapAPI.FlexgroupCreateBalanced(ctx, volume); err != nil {
			return err
		}
	} else {
		if err := ontapAPI.FlexgroupCreate(ctx, volume); err != nil {
			return err
		}
	}

	Logc(ctx).WithField("name", volume.Name).Debug("Created flexgroup.")

	return nil
}

// lockNamespaceAndSubsystem acquires the namespace lock first and then the subsystem lock.
// It returns a function that should be deferred to release the locks in reverse order.
func lockNamespaceAndSubsystem(nsUUID, ssUUID string) func() {
	namespaceMutex.Lock(nsUUID)
	subsystemMutex.Lock(ssUUID)

	return func() {
		subsystemMutex.Unlock(ssUUID)
		namespaceMutex.Unlock(nsUUID)
	}
}

// hostNamespaces tracks which namespaces are published to which host, keyed by host NQN and namespace UUID.
//
// The core records a volume publication only after the driver's Publish returns, and an unpublish reads the host's
// publications before it takes the subsystem lock. An unpublish may therefore not know about a namespace that was just
// published to the same host, and would remove the host from the subsystem that namespace relies on. Publish adds to
// this map, and unpublish reads it, while holding the subsystem lock. The map starts empty after a restart, when every
// earlier publication is already known to the core.
type hostNamespaces struct {
	mutex      sync.Mutex
	namespaces map[string]map[string]struct{}
}

// add records that a namespace is published to a host.
func (h *hostNamespaces) add(hostNQN, nsUUID string) {
	h.mutex.Lock()
	defer h.mutex.Unlock()

	if h.namespaces[hostNQN] == nil {
		h.namespaces[hostNQN] = make(map[string]struct{})
	}
	h.namespaces[hostNQN][nsUUID] = struct{}{}
}

// remove records that a namespace is no longer published to a host.
func (h *hostNamespaces) remove(hostNQN, nsUUID string) {
	h.mutex.Lock()
	defer h.mutex.Unlock()

	delete(h.namespaces[hostNQN], nsUUID)
	if len(h.namespaces[hostNQN]) == 0 {
		delete(h.namespaces, hostNQN)
	}
}

// list returns the UUIDs of the namespaces published to a host.
func (h *hostNamespaces) list(hostNQN string) []string {
	h.mutex.Lock()
	defer h.mutex.Unlock()

	nsUUIDs := make([]string, 0, len(h.namespaces[hostNQN]))
	for nsUUID := range h.namespaces[hostNQN] {
		nsUUIDs = append(nsUUIDs, nsUUID)
	}
	return nsUUIDs
}

func parseMaxNamespacesPerSuperSubsystem(ctx context.Context, value string) (int64, error) {
	if value == "" {
		return defaultNamespacesPerSuperSubsystem, nil
	}

	limit, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid config value %q for maxNamespacesPerSuperSubsystem: %w", value, err)
	}
	if limit < minNamespacesPerSuperSubsystem {
		return 0, fmt.Errorf(
			"invalid config value %q for maxNamespacesPerSuperSubsystem (minimum is %d)",
			value, minNamespacesPerSuperSubsystem,
		)
	}
	if limit > maxNamespacesPerSuperSubsystem {
		return 0, fmt.Errorf(
			"invalid config value %q for maxNamespacesPerSuperSubsystem (maximum is %d)",
			value, maxNamespacesPerSuperSubsystem,
		)
	}

	return limit, nil
}

// parseAlternateNVMeSubsystemMapping parses the alternateNVMeSubsystemMapping backend option, which maps
// each namespace to its own subsystem.
func parseAlternateNVMeSubsystemMapping(value string, driverContext tridentconfig.DriverContext) (bool, error) {
	if value == "" {
		return false, nil
	}
	enabled, err := strconv.ParseBool(value)
	if err != nil {
		return false, fmt.Errorf("invalid config value %q for alternateNVMeSubsystemMapping: %w", value, err)
	}
	if enabled && driverContext == tridentconfig.ContextDocker {
		return false, fmt.Errorf("alternateNVMeSubsystemMapping is not supported in Docker plugin mode")
	}
	return enabled, nil
}

// selectPerNamespaceSubsystem returns the subsystem a namespace must be published through when
// alternateNVMeSubsystemMapping is on. A namespace that is not mapped, or is already mapped to its own subsystem,
// uses ownName. A namespace still mapped to a super subsystem or to this node's per-node subsystem stays
// there until it is fully detached, so attached volumes are never disrupted.
func selectPerNamespaceSubsystem(
	ctx context.Context, client api.OntapAPI,
	nsUUID, ownName, hostName, tridentUUID, perNodePrefix string,
) (string, error) {
	if nsUUID == "" {
		return "", fmt.Errorf("namespace UUID is unknown; cannot select a subsystem")
	}

	mapped, err := client.NVMeGetSubsystemsForNamespace(ctx, nsUUID)
	if err != nil {
		return "", fmt.Errorf("failed to get subsystems for namespace %s: %w", nsUUID, err)
	}
	if len(mapped) == 0 {
		return ownName, nil // New volume, or fully unpublished.
	}

	ss := mapped[0] // ONTAP maps a namespace to at most one subsystem.
	switch {
	case ss.Name == ownName:
		return ownName, nil // Already 1:1, including legacy pre-26.02 per-volume subsystems.
	case isSuperSubsystem(ss.Name, tridentUUID):
		Logc(ctx).WithFields(LogFields{"namespace": nsUUID, "subsystem": ss.Name}).Warn(
			"Namespace is still mapped to a shared super subsystem, so alternateNVMeSubsystemMapping does not apply to " +
				"this volume yet. To move it to a per-namespace subsystem, detach it from all nodes " +
				"(e.g. scale the workload to zero) and attach it again.")
		return ss.Name, nil
	case isPerNodeSubsystemOf(ss.Name, hostName, tridentUUID, perNodePrefix):
		Logc(ctx).WithFields(LogFields{"namespace": nsUUID, "subsystem": ss.Name}).Warn(
			"Namespace is still mapped to this node's shared subsystem, so alternateNVMeSubsystemMapping does not apply " +
				"to this volume yet. To move it to a per-namespace subsystem, detach it from all nodes " +
				"(e.g. scale the workload to zero) and attach it again.")
		return ss.Name, nil
	case isAnyPerNodeSubsystem(ss.Name, tridentUUID):
		// Another node's subsystem in this Trident instance, including a node that was renamed or removed.
		// Adding this host there would expose that node's other namespaces. Kubernetes detaches the volume
		// from the old node, which clears the mapping, so return a retryable error.
		return "", errors.VolumeStateError(fmt.Sprintf(
			"namespace %s is still mapped to subsystem %s of another node; waiting for the volume to be "+
				"detached from that node", nsUUID, ss.Name))
	case strings.HasPrefix(ss.Name, superSubsystemNamePrefix):
		// A super subsystem of another Trident instance. Retrying won't clear it.
		return "", errors.PreconditionError(
			"namespace %s is mapped to subsystem %s, which belongs to another Trident instance; a volume "+
				"must be managed by only one Trident instance", nsUUID, ss.Name)
	default:
		// A subsystem Trident does not manage, such as one created by an admin. Retrying won't clear it.
		return "", errors.PreconditionError(
			"namespace %s is mapped to subsystem %s, which is not managed by Trident; unmap the namespace "+
				"from that subsystem so Trident can attach the volume", nsUUID, ss.Name)
	}
}

// hashedPerNodeSubsystemNameRegex matches the SHA-256 form of a per-node subsystem name, used when the
// node name is too long for the other forms.
var hashedPerNodeSubsystemNameRegex = regexp.MustCompile(`^[0-9a-f]{64}$`)

// isAnyPerNodeSubsystem reports whether name is a per-node subsystem of this Trident instance on any node.
// Per-node names end with the Trident UUID or its base64 form. The hashed form carries no owner, but only
// Trident creates names like it, so it is treated as one of ours.
func isAnyPerNodeSubsystem(name, tridentUUID string) bool {
	if tridentUUID == "" {
		return false
	}
	if strings.HasSuffix(name, "_"+tridentUUID) {
		return true
	}
	if u, err := uuid.Parse(tridentUUID); err == nil &&
		strings.HasSuffix(name, "_"+base64.StdEncoding.EncodeToString(u[:])) {
		return true
	}
	return hashedPerNodeSubsystemNameRegex.MatchString(name)
}

// isSuperSubsystem reports whether name is one of this Trident instance's super subsystems.
func isSuperSubsystem(name, tridentUUID string) bool {
	return tridentUUID != "" && strings.HasPrefix(name, fmt.Sprintf("%s%s_", superSubsystemNamePrefix, tridentUUID))
}

// isPerNodeSubsystemOf reports whether name is the per-node subsystem of hostName.
func isPerNodeSubsystemOf(name, hostName, tridentUUID, prefix string) bool {
	full, short, err := getUniqueNodeSpecificSubsystemName(hostName, tridentUUID, prefix, maximumSubsystemNameLength)
	return err == nil && (name == short || name == full)
}

// cleanupPerNamespaceSubsystem removes a leftover per-namespace subsystem for a volume being destroyed.
// Callers must run it before deleting the namespace and fail the delete on error, so the cleanup is
// retried instead of the subsystem being orphaned. A subsystem that is already gone is not an error.
// Only the volume's own subsystem is looked up, and it is never deleted while it still has namespaces.
func cleanupPerNamespaceSubsystem(ctx context.Context, client api.OntapAPI, ssName, nsUUID string) error {
	ss, err := client.NVMeSubsystemGetByName(ctx, ssName)
	if err != nil {
		return fmt.Errorf("failed to look up per-namespace subsystem %s: %w", ssName, err)
	}
	if ss == nil || ss.UUID == "" {
		return nil
	}

	logFields := LogFields{"subsystem": ssName, "subsystemUUID": ss.UUID, "namespace": nsUUID}
	Logc(ctx).WithFields(logFields).Info("Cleaning up per-namespace subsystem.")

	unlock := lockNamespaceAndSubsystem(nsUUID, ss.UUID)
	defer unlock()

	if nsUUID != "" {
		mapped, err := client.NVMeIsNamespaceMapped(ctx, ss.UUID, nsUUID)
		if err != nil {
			return fmt.Errorf("failed to check whether namespace %s is mapped to subsystem %s: %w",
				nsUUID, ssName, err)
		}
		if mapped {
			if err = client.NVMeSubsystemRemoveNamespace(ctx, ss.UUID, nsUUID); err != nil {
				return fmt.Errorf("failed to unmap namespace %s from subsystem %s: %w", nsUUID, ssName, err)
			}
		}
	}

	// deleteSubsystemIfEmpty is not used here because it ignores errors getting the namespace count.
	count, err := client.NVMeSubsystemGetNamespaceCount(ctx, ss.UUID)
	if err != nil {
		return fmt.Errorf("failed to get namespace count of subsystem %s: %w", ssName, err)
	}
	if count > 0 {
		Logc(ctx).WithFields(logFields).WithField("namespaceCount", count).Warn(
			"Per-namespace subsystem still has namespaces; not deleting it.")
		return nil
	}
	if err = client.NVMeSubsystemDelete(ctx, ss.UUID); err != nil {
		return fmt.Errorf("failed to delete per-namespace subsystem %s: %w", ssName, err)
	}
	Logc(ctx).WithFields(logFields).Info("Deleted per-namespace subsystem.")

	return nil
}

// getSuperSubsystemName finds or allocates a SuperSubsystem for the given NVMe namespace.
//
// The function uses an approach with the following priority:
//  1. First checks if the namespace is already mapped to any SuperSubsystem
//  2. If not mapped, retrieves all SuperSubsystems (single wildcard call) and finds one with capacity
//     under maxNamespaces. A subsystem already at or above that limit is skipped so new mappings
//     start on a new SuperSubsystem (for example after lowering the backend limit).
//  3. Otherwise, creates a new SuperSubsystem number by filling gaps in the numbering sequence.
//     For example: if subsystems 1 and 3 exist, it returns 2; if 1,2,3 exist and all are full, it returns 4.
func getSuperSubsystemName(
	ctx context.Context, api api.OntapAPI, nsUUID, tridentUUID string, maxNamespaces int64,
) (string, error) {
	ssPrefix := fmt.Sprintf("%s%s_", superSubsystemNamePrefix, tridentUUID)

	// Get all the subsystems this namespace is mapped to
	mappedSubsystems, err := api.NVMeGetSubsystemsForNamespace(ctx, nsUUID)
	if err != nil {
		return "", fmt.Errorf("failed to get subsystems for namespace: %w", err)
	}

	// Check if any of the mapped subsystems is a SuperSubsystem
	for _, subsys := range mappedSubsystems {
		if strings.HasPrefix(subsys.Name, ssPrefix) {
			// Namespace is already mapped to a SuperSubsystem - return
			Logc(ctx).WithFields(LogFields{
				"namespace":   nsUUID,
				"subsystem":   subsys.Name,
				"subsystemID": subsys.UUID,
			}).Debug("Namespace already mapped to SuperSubsystem.")
			return subsys.Name, nil
		}
	}

	// Namespace is not mapped to any SuperSubsystem yet
	// Get all SuperSubsystems to find one with capacity or create a new one
	Logc(ctx).WithField("tridentUUID", tridentUUID).Debug("Getting all SuperSubsystems.")
	superSubsystems, err := api.NVMeSubsystemList(ctx, fmt.Sprintf("%s%s*", superSubsystemNamePrefix, tridentUUID))
	if err != nil {
		return "", fmt.Errorf("failed to list subsystems: %w", err)
	}

	usedSubsystemNumbers := make(map[int]bool, len(superSubsystems))
	for _, ss := range superSubsystems {
		// Extract number from name (e.g., "trident_subsystem_4321_19" -> 19)
		numStr := strings.TrimPrefix(ss.Name, ssPrefix)
		if num, err := strconv.Atoi(numStr); err == nil {
			usedSubsystemNumbers[num] = true
		}

		// check the capacity of subsystem and return if there is capacity left
		nsCount, err := api.NVMeSubsystemGetNamespaceCount(ctx, ss.UUID)
		if err != nil {
			return "", fmt.Errorf("error getting namespace count for subsystem %s: %w", ss.UUID, err)
		}
		if nsCount < maxNamespaces {
			Logc(ctx).WithFields(LogFields{
				"subsystem":      ss.Name,
				"namespaceCount": nsCount,
				"maxNamespaces":  maxNamespaces,
			}).Debug("Found SuperSubsystem with available capacity.")
			return ss.Name, nil
		}
		Logc(ctx).WithFields(LogFields{
			"subsystem":      ss.Name,
			"namespaceCount": nsCount,
			"maxNamespaces":  maxNamespaces,
		}).Debug("SuperSubsystem is at or above the configured namespace limit; skipping.")
	}

	// Create a new one, fill gaps in numbering (e.g., if 1,3 exist -> return 2)
	nextNumber := 1
	for {
		if !usedSubsystemNumbers[nextNumber] {
			newSubsystemName := fmt.Sprintf("%s%s_%d", superSubsystemNamePrefix, tridentUUID, nextNumber)
			Logc(ctx).WithFields(LogFields{
				"subsystem": newSubsystemName,
				"number":    nextNumber,
			}).Debug("Allocating new SuperSubsystem number.")
			return newSubsystemName, nil
		}
		nextNumber++
	}
}

// nvmeUnpublishHooks holds the fault-injection hooks of an NVMe unpublish. Each hook fires at most once per
// Unpublish call, no matter how many subsystems are processed, and a nil hook is a no-op.
type nvmeUnpublishHooks struct {
	beforeHostRemoval    func() error
	beforeNamespaceUnmap func() error
	hostRemovalFired     bool
	namespaceUnmapFired  bool
}

func (h *nvmeUnpublishHooks) fireBeforeHostRemoval() error {
	if h == nil || h.hostRemovalFired || h.beforeHostRemoval == nil {
		return nil
	}
	h.hostRemovalFired = true
	return h.beforeHostRemoval()
}

func (h *nvmeUnpublishHooks) fireBeforeNamespaceUnmap() error {
	if h == nil || h.namespaceUnmapFired || h.beforeNamespaceUnmap == nil {
		return nil
	}
	h.namespaceUnmapFired = true
	return h.beforeNamespaceUnmap()
}

// nvmeSubsystemUnpublishResult describes what unpublishing a namespace from one subsystem accomplished.
type nvmeSubsystemUnpublishResult struct {
	// subsystemGone is true when the subsystem no longer exists on ONTAP.
	subsystemGone bool
	// namespaceUnmapped is true when the namespace is no longer mapped to the subsystem.
	namespaceUnmapped bool
}

// unpublishNVMeVolume removes a host's access to an NVMe volume's namespace. It is shared by the ONTAP SAN NVMe
// and ASA NVMe drivers. nodeSubsystemName is the per-node subsystem name the driver's Publish uses for this host
// (empty if not applicable). The fault-injection hooks run before host removal and before namespace unmap.
//
// When the volume records its subsystem UUID, only that subsystem is touched, exactly as before. Unpublish must be
// idempotent, so it also succeeds when:
//   - the volume has no recorded subsystem UUID. This happens when a publish failed after the volume publication
//     was saved but before the subsystem UUID was persisted (for example, the namespace map failed because the SVM
//     has no NVMe LIFs), or when an RWX unpublish cleared the shared access info. The subsystems the namespace is
//     mapped to are then looked up on ONTAP, and no REST call is ever made with an empty subsystem UUID.
//   - the recorded subsystem no longer exists on ONTAP. The namespace is then looked up the same way, in case it
//     is still mapped to another subsystem for this host.
//
// A subsystem found by lookup is only cleaned up if Trident owns it for this unpublish (this Trident's
// SuperSubsystems, this host's per-node subsystem, or this volume's per-volume subsystem) or if it contains this
// host. The same safety checks as the recorded path apply: the host is only removed if it has no other published
// namespaces in the subsystem, and the namespace is only unmapped if no other published node is in the subsystem.
func unpublishNVMeVolume(
	ctx context.Context,
	ontapAPI api.OntapAPI,
	volConfig *storage.VolumeConfig,
	publishInfo *tridentmodels.VolumePublishInfo,
	nodeSubsystemName string,
	beforeHostRemoval, beforeNamespaceUnmap func() error,
) error {
	hooks := &nvmeUnpublishHooks{beforeHostRemoval: beforeHostRemoval, beforeNamespaceUnmap: beforeNamespaceUnmap}
	subsystemUUID := volConfig.AccessInfo.NVMeSubsystemUUID
	namespaceUUID := volConfig.AccessInfo.NVMeNamespaceUUID
	fields := LogFields{
		"name":          volConfig.InternalName,
		"namespaceUUID": namespaceUUID,
		"subsystemUUID": subsystemUUID,
		"hostNQN":       publishInfo.HostNQN,
	}

	// Hold the namespace lock for the whole unpublish, so a publish of this namespace can't map it between finding
	// the recorded subsystem gone and looking up the subsystems it is mapped to. Subsystems are locked inside it,
	// in the same order as Publish. Without a namespace UUID there is no namespace to serialize on, and locking the
	// empty key would serialize unrelated unpublishes.
	if namespaceUUID != "" {
		namespaceMutex.Lock(namespaceUUID)
		defer namespaceMutex.Unlock(namespaceUUID)
	}

	// Forget the publication here, because not every path below reaches the subsystem
	publishedNamespaces.remove(publishInfo.HostNQN, namespaceUUID)

	if subsystemUUID != "" {
		result, err := func() (nvmeSubsystemUnpublishResult, error) {
			subsystemMutex.Lock(subsystemUUID)
			defer subsystemMutex.Unlock(subsystemUUID)
			return unpublishNVMeNamespaceFromSubsystem(ctx, ontapAPI, publishInfo, subsystemUUID, namespaceUUID, hooks)
		}()
		if err != nil {
			return err
		}
		if !result.subsystemGone {
			if result.namespaceUnmapped {
				clearNVMeSubsystemAccessInfo(volConfig)
			}
			return nil
		}

		Logc(ctx).WithFields(fields).Info("Recorded NVMe subsystem no longer exists on ONTAP; " +
			"checking whether the namespace is still mapped to another subsystem.")
	}

	if namespaceUUID == "" {
		// Without a subsystem or a namespace UUID there is nothing on ONTAP that can be attributed to this volume.
		// Failing here would block the detach forever, so treat the unpublish as complete.
		Logc(ctx).WithFields(fields).Warning(
			"NVMe namespace UUID unknown; no subsystem can be identified for this volume, nothing to unpublish.")
		clearNVMeSubsystemAccessInfo(volConfig)
		return nil
	}

	if publishInfo.HostNQN == "" {
		// The host can't be matched in subsystems that Trident doesn't own, but Trident-owned subsystems are
		// still cleaned up below.
		Logc(ctx).WithFields(fields).Warning("Host NQN unknown; only Trident-owned NVMe subsystems will be checked.")
	}

	allUnmapped, err := unpublishNVMeVolumeFromMappedSubsystems(
		ctx, ontapAPI, volConfig, publishInfo, nodeSubsystemName, hooks)
	if err != nil {
		return err
	}

	if allUnmapped {
		clearNVMeSubsystemAccessInfo(volConfig)
	}

	return nil
}

// unpublishNVMeVolumeFromMappedSubsystems unpublishes the volume's namespace from the subsystems it is mapped to on
// ONTAP, for use when the subsystem isn't known from the volume's access info. The caller must hold the namespace
// lock for the whole lookup and cleanup, so Trident can't change the namespace's mappings meanwhile. Each subsystem
// is locked while it is processed (same lock order as Publish). Returns whether the namespace is no longer mapped
// to any subsystem this unpublish was responsible for.
func unpublishNVMeVolumeFromMappedSubsystems(
	ctx context.Context,
	ontapAPI api.OntapAPI,
	volConfig *storage.VolumeConfig,
	publishInfo *tridentmodels.VolumePublishInfo,
	nodeSubsystemName string,
	hooks *nvmeUnpublishHooks,
) (bool, error) {
	namespaceUUID := volConfig.AccessInfo.NVMeNamespaceUUID
	fields := LogFields{
		"name":          volConfig.InternalName,
		"namespaceUUID": namespaceUUID,
		"hostNQN":       publishInfo.HostNQN,
	}

	subsystems, err := ontapAPI.NVMeGetSubsystemsForNamespace(ctx, namespaceUUID)
	if err != nil {
		return false, fmt.Errorf("failed to look up subsystems for namespace %s: %w", namespaceUUID, err)
	}

	allUnmapped := true
	processed := 0
	for _, subsystem := range subsystems {
		if subsystem.UUID == "" {
			continue
		}

		ssFields := LogFields{"subsystemUUID": subsystem.UUID, "subsystemName": subsystem.Name}
		owned := isTridentNVMeSubsystemForUnpublish(subsystem.Name, volConfig, publishInfo, nodeSubsystemName)

		skipped, result, err := func() (bool, nvmeSubsystemUnpublishResult, error) {
			subsystemMutex.Lock(subsystem.UUID)
			defer subsystemMutex.Unlock(subsystem.UUID)

			if !owned {
				// Only act on a subsystem Trident doesn't own if this host is in it. Checked under the lock.
				if publishInfo.HostNQN == "" {
					return true, nvmeSubsystemUnpublishResult{}, nil
				}
				hostPresent, err := isHostPresentInSubsystem(ctx, ontapAPI, subsystem.UUID, publishInfo.HostNQN)
				if err != nil {
					if errors.IsNotFoundError(err) {
						return false, nvmeSubsystemUnpublishResult{subsystemGone: true}, nil
					}
					return false, nvmeSubsystemUnpublishResult{}, fmt.Errorf(
						"failed to check host in subsystem %s: %w", subsystem.UUID, err)
				}
				if !hostPresent {
					return true, nvmeSubsystemUnpublishResult{}, nil
				}
			}

			result, err := unpublishNVMeNamespaceFromSubsystem(
				ctx, ontapAPI, publishInfo, subsystem.UUID, namespaceUUID, hooks)
			return false, result, err
		}()
		if err != nil {
			return false, err
		}
		if skipped {
			Logc(ctx).WithFields(fields).WithFields(ssFields).Debug(
				"Namespace is mapped to an NVMe subsystem that Trident doesn't own for this host and the host " +
					"isn't in it; leaving it untouched.")
			continue
		}

		processed++
		Logc(ctx).WithFields(fields).WithFields(ssFields).WithField("namespaceUnmapped", result.namespaceUnmapped).Info(
			"NVMe subsystem not recorded on volume; unpublished from subsystem found on ONTAP.")
		if !result.subsystemGone && !result.namespaceUnmapped {
			allUnmapped = false
		}
	}

	if processed == 0 {
		Logc(ctx).WithFields(fields).Info("No NVMe subsystem on ONTAP maps this namespace for this host; " +
			"unpublish already complete.")
	}

	return allUnmapped, nil
}

// isTridentNVMeSubsystemForUnpublish reports whether the named subsystem is one that this Trident's Publish could
// have used to publish the volume to this host: one of this Trident's SuperSubsystems, the host's per-node
// subsystem, or the volume's per-volume subsystem.
func isTridentNVMeSubsystemForUnpublish(
	subsystemName string,
	volConfig *storage.VolumeConfig,
	publishInfo *tridentmodels.VolumePublishInfo,
	nodeSubsystemName string,
) bool {
	if subsystemName == "" {
		return false
	}
	if nodeSubsystemName != "" && subsystemName == nodeSubsystemName {
		return true
	}
	if publishInfo.TridentUUID != "" &&
		strings.HasPrefix(subsystemName, superSubsystemNamePrefix+publishInfo.TridentUUID+"_") {
		return true
	}
	// getNamespaceSpecificSubsystemName slices the internal name, so only call it with inputs it can handle.
	if internalName := volConfig.InternalName; internalName != "" &&
		(len(internalName)+2 <= maximumSubsystemNameLength ||
			maximumSubsystemNameLength-len(volConfig.Name)-3 >= 0) {
		if subsystemName == getNamespaceSpecificSubsystemName(internalName, volConfig.Name) {
			return true
		}
	}
	return false
}

// unpublishNVMeNamespaceFromSubsystem removes the host from the given subsystem, unmaps the namespace, and deletes
// the subsystem if it is left empty. The caller must hold the namespace and subsystem locks. A subsystem that no
// longer exists on ONTAP is reported as gone, not as an error. That is detected from the host list, which both
// the host removal and the namespace unmap steps read first, so a subsystem deleted between those steps is also
// handled. If it is deleted between a host-list read and the following ONTAP delete call, that call fails and the
// unpublish is retried; the retry then finds the subsystem gone.
func unpublishNVMeNamespaceFromSubsystem(
	ctx context.Context,
	ontapAPI api.OntapAPI,
	publishInfo *tridentmodels.VolumePublishInfo,
	subsystemUUID, namespaceUUID string,
	hooks *nvmeUnpublishHooks,
) (nvmeSubsystemUnpublishResult, error) {
	fields := LogFields{
		"subsystemUUID": subsystemUUID,
		"namespaceUUID": namespaceUUID,
	}
	gone := func() (nvmeSubsystemUnpublishResult, error) {
		Logc(ctx).WithFields(fields).Info("NVMe subsystem no longer exists on ONTAP; nothing left to unpublish from it.")
		return nvmeSubsystemUnpublishResult{subsystemGone: true}, nil
	}

	if err := hooks.fireBeforeHostRemoval(); err != nil {
		return nvmeSubsystemUnpublishResult{}, err
	}

	// Include namespaces published to this host since the core listed its publications
	namespacesPublishedToNode := append(
		slices.Clone(publishInfo.HostNVMeNamespaceUUIDs), publishedNamespaces.list(publishInfo.HostNQN)...)

	// Remove host from subsystem if it has no other published volumes from this subsystem
	if _, err := RemoveHostFromSubsystem(
		ctx,
		ontapAPI,
		publishInfo.HostNQN,
		subsystemUUID,
		namespacesPublishedToNode,
	); err != nil {
		if errors.IsNotFoundError(err) {
			return gone()
		}
		return nvmeSubsystemUnpublishResult{}, fmt.Errorf("failed to remove host from subsystem: %w", err)
	}

	if err := hooks.fireBeforeNamespaceUnmap(); err != nil {
		return nvmeSubsystemUnpublishResult{}, err
	}

	// Unmap namespace from subsystem if no other hosts in SS need it
	namespaceUnmapped, err := UnmapNamespaceFromSubsystem(
		ctx,
		ontapAPI,
		subsystemUUID,
		namespaceUUID,
		publishInfo.Nodes,
	)
	if err != nil {
		if errors.IsNotFoundError(err) {
			return gone()
		}
		return nvmeSubsystemUnpublishResult{}, fmt.Errorf("failed to unmap namespace: %w", err)
	}

	// Delete subsystem if it's now empty, has no namespaces
	if err := deleteSubsystemIfEmpty(ctx, ontapAPI, subsystemUUID); err != nil {
		Logc(ctx).WithError(err).Warning("Failed to delete empty subsystem")
	}

	return nvmeSubsystemUnpublishResult{namespaceUnmapped: namespaceUnmapped}, nil
}

// clearNVMeSubsystemAccessInfo clears the subsystem-related access info once the namespace is no longer mapped.
func clearNVMeSubsystemAccessInfo(volConfig *storage.VolumeConfig) {
	volConfig.AccessInfo.NVMeTargetIPs = []string{}
	volConfig.AccessInfo.NVMeSubsystemNQN = ""
	volConfig.AccessInfo.NVMeSubsystemUUID = ""
}

// RemoveHostFromSubsystem handles the host removal during NVMe volume unpublish operations.
//	This function safely removes a host (NQN) from a subsystem, but only
//	if the host no longer has mounted any other namespaces from that subsystem. This is critical
//	because a single host can have multiple volumes (namespaces) mounted from the same subsystem.

// Algorithm:
//  1. Check if host exists in subsystem, if not no need to remove
//  2. Check if host has mounted any other namespaces from this subsystem
//  3. Remove host only if it has no other namespaces mounted from this subsystem
func RemoveHostFromSubsystem(
	ctx context.Context,
	api api.OntapAPI,
	hostNQN, subsystemUUID string,
	namespacesPublishedToNode []string,
) (bool, error) {
	fields := LogFields{
		"method":        "NVMeRemoveHostFromSubsystem",
		"hostNQN":       hostNQN,
		"subsystemUUID": subsystemUUID,
	}
	Logc(ctx).WithFields(fields).Debug(">>>> NVMeRemoveHostFromSubsystem")
	defer Logc(ctx).WithFields(fields).Debug("<<<< NVMeRemoveHostFromSubsystem")

	// Step 1: Verify host exists in subsystem - if not present, nothing to do
	hostExists, err := isHostPresentInSubsystem(ctx, api, subsystemUUID, hostNQN)
	if err != nil {
		return false, fmt.Errorf("error checking if host %s exists in subsystem %s: %w", hostNQN, subsystemUUID, err)
	}
	if !hostExists {
		Logc(ctx).Debugf("Host %s not found in subsystem %s; no removal needed", hostNQN, subsystemUUID)
		return false, nil
	}

	// Step 2: Check if host has mounted any other namespaces from this subsystem
	otherNamespacesExists, err := namespacesFromSubsystemExistsOnHost(ctx, api, subsystemUUID, namespacesPublishedToNode)
	if err != nil {
		return false, fmt.Errorf("error checking host dependencies in subsystem %s: %w", subsystemUUID, err)
	}
	if otherNamespacesExists {
		Logc(ctx).Debugf("Host %s still has other namespaces from subsystem %s; cannot remove host yet",
			hostNQN, subsystemUUID)
		return false, nil
	}

	// Step 3: Safe to remove - host has no other publications from this subsystem
	if err := api.NVMeRemoveHostFromSubsystem(ctx, hostNQN, subsystemUUID); err != nil {
		return false, fmt.Errorf("failed to remove host %s from subsystem %s: %w", hostNQN, subsystemUUID, err)
	}

	Logc(ctx).Debugf("Successfully removed host %s from subsystem %s", hostNQN, subsystemUUID)
	return true, nil
}

// isHostPresentInSubsystem checks whether a host(NQN) exists in a subsystem
func isHostPresentInSubsystem(
	ctx context.Context,
	api api.OntapAPI,
	subsystemUUID, hostNQN string,
) (bool, error) {
	// Query all hosts currently added in this subsystem
	hosts, err := api.NVMeGetHostsOfSubsystem(ctx, subsystemUUID)
	if err != nil {
		return false, fmt.Errorf("failed to retrieve host list for subsystem %s: %w", subsystemUUID, err)
	}

	// Search for the target host in the subsystem's host list
	for _, host := range hosts {
		if host != nil && host.NQN == hostNQN {
			return true, nil
		}
	}

	// Host not found in subsystem
	return false, nil
}

// namespacesFromSubsystemExistsOnHost checks if a host has mounted any other namespaces (other than the one
// being unpublished) from the specified subsystem.
//
//	Before removing a host from a subsystem, we must ensure the host doesn't have OTHER volumes
//	mounted from that same subsystem. This prevents breaking connectivity to other volumes.
//
// Why this matters:
//   - In SuperSubsystem scenarios: A host may have volumes vol1, vol2, vol3 all using the same subsystem.
//     When unpublishing vol1, we cannot remove the host because vol2 and vol3 still need access.
//   - In PerNode scenarios: A node's personal subsystem may contain namespaces from multiple volumes.
//     Removing the host prematurely would break access to all other volumes.
//
// How it works:
//  1. Get all namespaces that exist in this subsystem from ONTAP
//  2. Check if any of the host's currently mounted namespaces belong to this subsystem
//  3. If a match is found, the host still needs access to the subsystem
func namespacesFromSubsystemExistsOnHost(
	ctx context.Context,
	api api.OntapAPI,
	subsystemUUID string,
	namespacesPublishedToNode []string,
) (bool, error) {
	// Step 1: Get all namespaces that belong to this subsystem from ONTAP
	namespacesInSubsystem, err := api.NVMeGetNamespaceUUIDsForSubsystem(ctx, subsystemUUID)
	if err != nil {
		return false, fmt.Errorf("failed to retrieve namespace list for subsystem %s: %w", subsystemUUID, err)
	}

	// Step 2: Convert subsystem's namespace list to map for O(1) lookup performance
	subsystemNamespaceMap := make(map[string]struct{}, len(namespacesInSubsystem))
	for _, nsUUID := range namespacesInSubsystem {
		subsystemNamespaceMap[nsUUID] = struct{}{}
	}

	// Step 3: Check if any of the host's mounted namespaces belong to this subsystem
	for _, nsUUID := range namespacesPublishedToNode {
		if _, exists := subsystemNamespaceMap[nsUUID]; exists {
			// Found a match - host has at least one other namespace from this subsystem
			Logc(ctx).Debugf("Host has another namespace %s from subsystem %s; host must remain",
				nsUUID, subsystemUUID)
			return true, nil
		}
	}

	// No matches found - host has no other namespaces from this subsystem
	return false, nil
}

// UnmapNamespaceFromSubsystem handles the namespace unmapping.
//
//	This function safely unmaps a namespace from a NVMe subsystem, but only if no other hosts
//	present in the subsystem, still need access to that namespace. This is critical for RWX (ReadWriteMany) volumes where
//	multiple hosts may be accessing the same namespace simultaneously.

// Algorithm:
//  1. Check if namespace is mapped, if not mapped -> nothing to be done
//  2. Check if any other hosts in the subsystem, still need this namespace
//  3. Unmap namespace only if no other hosts need it
func UnmapNamespaceFromSubsystem(
	ctx context.Context,
	api api.OntapAPI,
	subsystemUUID, namespaceUUID string,
	publishedNodes []*tridentmodels.Node,
) (bool, error) {
	fields := LogFields{
		"method":        "NVMeEnsureNamespaceUnmapped",
		"subsystemUUID": subsystemUUID,
		"namespaceUUID": namespaceUUID,
	}
	Logc(ctx).WithFields(fields).Debug(">>>> NVMeEnsureNamespaceUnmapped")
	defer Logc(ctx).WithFields(fields).Debug("<<<< NVMeEnsureNamespaceUnmapped")

	// Step 1: Verify namespace is mapped to subsystem - if not, nothing to do
	isMapped, err := isNamespaceMappedToSubsystem(ctx, api, subsystemUUID, namespaceUUID)
	if err != nil {
		return false, fmt.Errorf("error checking namespace %s mapping status: %w", namespaceUUID, err)
	}
	if !isMapped {
		Logc(ctx).Infof("Namespace %s is not mapped to subsystem %s; already unmapped",
			namespaceUUID, subsystemUUID)
		return true, nil
	}

	// Step 2: Check if any other hosts in the subsystem still need access to this namespace
	// if yes, then don't unmap namespace from this subsystem
	hostsNeedNS, err := otherHostsNeedNamespace(ctx, api, subsystemUUID, publishedNodes)
	if err != nil {
		return false, fmt.Errorf("error checking if other hosts need namespace %s: %w", namespaceUUID, err)
	}
	if hostsNeedNS {
		Logc(ctx).Debug("Other hosts still need access to this namespace; cannot unmap yet")
		return false, nil
	}

	// Step 3: Safe to unmap - no other hosts need this namespace
	if err := api.NVMeSubsystemRemoveNamespace(ctx, subsystemUUID, namespaceUUID); err != nil {
		return false, fmt.Errorf("failed to unmap namespace %s from subsystem %s: %w",
			namespaceUUID, subsystemUUID, err)
	}
	Logc(ctx).Debugf("Successfully unmapped namespace %s from subsystem %s", namespaceUUID, subsystemUUID)

	return true, nil
}

// isNamespaceMappedToSubsystem checks if a namespace is currently mapped to a subsystem.
func isNamespaceMappedToSubsystem(
	ctx context.Context,
	api api.OntapAPI,
	subsystemUUID, namespaceUUID string,
) (bool, error) {
	isMapped, err := api.NVMeIsNamespaceMapped(ctx, subsystemUUID, namespaceUUID)
	if err != nil {
		return false, fmt.Errorf("failed to check mapping status for namespace %s in subsystem %s: %w",
			namespaceUUID, subsystemUUID, err)
	}
	return isMapped, nil
}

// otherHostsNeedNamespace determines if any hosts (other than the one being unpublished) in the subsystem still
// need access to the specified namespace within the subsystem.
//
// How it works:
//  1. Get all hosts currently registered in this subsystem from ONTAP
//  2. Build a map of host NQNs for O(1) lookup performance
//  3. Check if any node which has published this volume, is there in this subsystem
//  4. If a match is found, at least one other host still needs access to this namespace.
func otherHostsNeedNamespace(
	ctx context.Context,
	api api.OntapAPI,
	subsystemUUID string,
	publishedNodes []*tridentmodels.Node,
) (bool, error) {
	// Step 1: Get all hosts (NQNs) currently registered in this subsystem from ONTAP
	hosts, err := api.NVMeGetHostsOfSubsystem(ctx, subsystemUUID)
	if err != nil {
		return false, fmt.Errorf("failed to retrieve host list for subsystem %s: %w", subsystemUUID, err)
	}

	// Step 2: Build a map of host NQNs present in this subsystem for O(1) lookup performance
	hostsInSubsystem := make(map[string]struct{})
	for _, host := range hosts {
		if host != nil && host.NQN != "" {
			hostsInSubsystem[host.NQN] = struct{}{}
		}
	}

	// Step 3:  Check if any node which has published this volume, is there in this subsystem
	// publishedNodes contains the list of nodes that currently have this volume published to them
	for _, node := range publishedNodes {
		if node != nil && node.NQN != "" {
			if _, exists := hostsInSubsystem[node.NQN]; exists {
				// Found a match - at least one other host in this subsystem still needs this namespace
				Logc(ctx).Debugf("Host %s still needs namespace in subsystem %s; cannot unmap yet",
					node.NQN, subsystemUUID)
				return true, nil
			}
		}
	}

	// No matches found - no other hosts in this subsystem need this namespace, safe to unmap
	return false, nil
}

// deleteSubsystemIfEmpty checks if subsystem has no namespaces and deletes it
func deleteSubsystemIfEmpty(ctx context.Context, api api.OntapAPI, subsystemUUID string) error {
	// Check remaining namespace count
	remainingNS, err := api.NVMeSubsystemGetNamespaceCount(ctx, subsystemUUID)
	if err != nil {
		Logc(ctx).WithError(err).Warn("Error getting remaining namespace count, skipping subsystem deletion")
		return nil
	}

	if remainingNS > 0 {
		Logc(ctx).Debugf("Subsystem %s still has %d namespaces, not deleting", subsystemUUID, remainingNS)
		return nil
	}

	// Subsystem has no namespaces, delete it
	if err := api.NVMeSubsystemDelete(ctx, subsystemUUID); err != nil {
		return fmt.Errorf("error deleting empty subsystem %s: %w", subsystemUUID, err)
	}
	Logc(ctx).Debugf("Deleted empty subsystem %s", subsystemUUID)

	return nil
}
