// Copyright 2026 NetApp, Inc. All Rights Reserved.

package main

import (
	"context"
	"flag"
	"fmt"
	"math"
	"math/rand"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/afero"

	"github.com/netapp/trident/acp"
	k8sclient "github.com/netapp/trident/cli/k8s_client"
	"github.com/netapp/trident/config"
	"github.com/netapp/trident/core"
	nodecore "github.com/netapp/trident/core/node"
	"github.com/netapp/trident/cosi"
	"github.com/netapp/trident/frontend"
	controllercrd "github.com/netapp/trident/frontend/crd/controller"
	nodecrd "github.com/netapp/trident/frontend/crd/node"
	"github.com/netapp/trident/frontend/csi"
	controllerAPI "github.com/netapp/trident/frontend/csi/controller_api"
	controllerhelpers "github.com/netapp/trident/frontend/csi/controller_helpers"
	k8sctrlhelper "github.com/netapp/trident/frontend/csi/controller_helpers/kubernetes"
	plainctrlhelper "github.com/netapp/trident/frontend/csi/controller_helpers/plain"
	nodehelpers "github.com/netapp/trident/frontend/csi/node_helpers"
	k8snodehelper "github.com/netapp/trident/frontend/csi/node_helpers/kubernetes"
	plainnodehelper "github.com/netapp/trident/frontend/csi/node_helpers/plain"
	"github.com/netapp/trident/frontend/csi/tridentcontroller"
	"github.com/netapp/trident/frontend/docker"
	"github.com/netapp/trident/frontend/metrics"
	"github.com/netapp/trident/frontend/objectprovisioner"
	"github.com/netapp/trident/frontend/rest"
	"github.com/netapp/trident/internal/fiji"
	. "github.com/netapp/trident/logging"
	persistentstore "github.com/netapp/trident/persistent_store"
	adaptblock "github.com/netapp/trident/pkg/host/adapter/block"
	adaptcrypt "github.com/netapp/trident/pkg/host/adapter/cryptsetup"
	adaptfcp "github.com/netapp/trident/pkg/host/adapter/fcp"
	adaptfile "github.com/netapp/trident/pkg/host/adapter/filesystem"
	adaptmpath "github.com/netapp/trident/pkg/host/adapter/multipath"
	adaptnvme "github.com/netapp/trident/pkg/host/adapter/nvme"
	adaptscsi "github.com/netapp/trident/pkg/host/adapter/scsi"
	svcblock "github.com/netapp/trident/pkg/host/service/block"
	svcfcp "github.com/netapp/trident/pkg/host/service/fcp"
	svcfile "github.com/netapp/trident/pkg/host/service/filesystem"
	svcluks "github.com/netapp/trident/pkg/host/service/luks"
	svcmpath "github.com/netapp/trident/pkg/host/service/mpath"
	svcnvme "github.com/netapp/trident/pkg/host/service/nvme"
	svcscsi "github.com/netapp/trident/pkg/host/service/scsi"
	protfcp "github.com/netapp/trident/pkg/host/storage/block/fcp"
	protnvme "github.com/netapp/trident/pkg/host/storage/block/nvme"
	"github.com/netapp/trident/utils/devices"
	"github.com/netapp/trident/utils/errors"
	execCmd "github.com/netapp/trident/utils/exec"
	"github.com/netapp/trident/utils/filesystem"
	"github.com/netapp/trident/utils/iscsi"
	"github.com/netapp/trident/utils/mount"
	"github.com/netapp/trident/utils/osutils"
)

var (
	// Logging
	auditLog  = flag.Bool("disable_audit_log", true, "Disable the audit logger")
	debug     = flag.Bool("debug", false, "Enable debugging output")
	logFormat = flag.String("log_format", "text", "Logging format (text, json)")
	logLevel  = flag.String("log_level", "info", "Logging level (trace, debug, info, warn, "+
		"error, fatal)")
	logWorkflows = flag.String("log_workflows", "", "A comma-delimited list of Trident workflows "+
		"to enable trace logging for")
	logLayers = flag.String("log_layers", "", "A comma-delimited list of Trident layers to enable "+
		"trace logging for")

	// Kubernetes
	k8sAPIServer = flag.String("k8s_api_server", "", "Kubernetes API server "+
		"address to enable dynamic storage provisioning for Kubernetes.")
	k8sConfigPath = flag.String("k8s_config_path", "", "Path to KubeConfig file.")
	k8sPod        = flag.Bool("k8s_pod", false, "Enables dynamic storage provisioning "+
		"for Kubernetes if running in a pod.")
	k8sApiQPS   = flag.Float64("k8s_api_qps", config.DefaultK8sAPIQPS, "Kubernetes client QPS limit")
	k8sApiBurst = flag.Int("k8s_api_burst", config.DefaultK8sAPIBurst, "Kubernetes client burst limit")

	// Docker
	dockerPluginMode = flag.Bool("docker_plugin_mode", false, "Enable docker plugin mode")
	driverName       = flag.String("volume_driver", "netapp", "Register as a Docker "+
		"volume plugin with this driver name")
	driverPort = flag.String("driver_port", "", "Listen on this port instead of using a "+
		"Unix domain socket")
	configPath = flag.String("config", "", "Path to configuration file(s)")

	// CSI
	csiEndpoint = flag.String("csi_endpoint", "", "Register as a CSI storage "+
		"provider with this endpoint")
	csiNodeName = flag.String("csi_node_name", "", "CSI node name")
	csiRole     = flag.String("csi_role", "",
		fmt.Sprintf("CSI role to play: '%s' or '%s'", csi.CSIController, csi.CSINode))

	csiUnsafeNodeDetach = flag.Bool("csi_unsafe_detach", false, "Prefer to detach successfully rather than safely")
	enableForceDetach   = new(bool)
	nodePrep            = flag.Bool("node_prep", true, "Attempt to install required packages on nodes.")

	// Trident-ACP
	// TODO: Remove after 26.04.
	enableACP  = flag.Bool("enable_acp", false, "Enable ACP premium features (obsolete).")
	acpAddress = flag.String("acp_address", acp.DefaultBaseURL, "Specify the Trident-ACP REST API address (obsolete).")

	// Persistence
	useInMemory = flag.Bool("no_persistence", false, "Does not persist "+
		"any metadata.  WILL LOSE TRACK OF VOLUMES ON REBOOT/CRASH.")
	usePassthrough = flag.Bool("passthrough", false, "Uses the storage backends "+
		"as the source of truth.  No data is stored anywhere else.")
	useCRD = flag.Bool("crd_persistence", false, "Uses CRDs for persisting orchestrator state.")

	// HTTP REST interface
	address            = flag.String("address", "127.0.0.1", "Storage orchestrator HTTP API address")
	port               = flag.String("port", "8000", "Storage orchestrator HTTP API port")
	enableREST         = flag.Bool("rest", true, "Enable HTTP REST interface")
	httpRequestTimeout = flag.Duration("http_request_timeout", config.HTTPTimeout,
		"Override the HTTP request timeout for Trident controller’s REST API")

	// HTTPS REST interface
	httpsAddress    = flag.String("https_address", "", "Storage orchestrator HTTPS API address")
	httpsPort       = flag.String("https_port", "8443", "Storage orchestrator HTTPS API port")
	enableHTTPSREST = flag.Bool("https_rest", false, "Enable HTTPS REST interface")
	httpsCACert     = flag.String("https_ca_cert", config.CACertPath, "HTTPS CA certificate")
	httpsServerKey  = flag.String("https_server_key", config.ServerKeyPath, "HTTPS server private key")
	httpsServerCert = flag.String("https_server_cert", config.ServerCertPath, "HTTPS server certificate")
	httpsClientKey  = flag.String("https_client_key", config.ClientKeyPath, "HTTPS client private key")
	httpsClientCert = flag.String("https_client_cert", config.ClientCertPath, "HTTPS client certificate")

	aesKeyPath = flag.String("aes_key", config.AESKeyPath, "AES encryption key")

	// HTTP metrics interface
	metricsAddress = flag.String("metrics_address", "", "Storage orchestrator metrics address")
	metricsPort    = flag.String("metrics_port", "8001", "Storage orchestrator metrics port")
	enableMetrics  = flag.Bool("metrics", false, "Enable metrics interface")

	// HTTPS metrics interface
	httpsMetricsAddress = flag.String("https_metrics_address", "", "Storage orchestrator HTTPS metrics address")
	httpsMetricsPort    = flag.String("https_metrics_port", "8444", "Storage orchestrator HTTPS metrics port")
	httpsMetrics        = flag.Bool("https_metrics", false, "Enable HTTPS metrics interface")

	// iSCSI
	iSCSISelfHealingInterval = flag.Duration("iscsi_self_healing_interval", config.IscsiSelfHealingInterval,
		"Interval at which the iSCSI self-healing job is invoked")
	iSCSISelfHealingWaitTime = flag.Duration("iscsi_self_healing_wait_time",
		config.ISCSISelfHealingWaitTime,
		"Wait time after which iSCSI self-healing attempts to fix stale sessions")

	// NVMe
	nvmeSelfHealingInterval = flag.Duration("nvme_self_healing_interval", config.NVMeSelfHealingInterval,
		"Interval at which the NVMe self-healing thread is invoked")
	enableDataLIFRefresh = flag.Bool("enable_datalif_refresh", false,
		"Enable refreshing NVMe data LIFs during backend reconciliation.")

	// COSI (Container Object Storage Interface)
	enableCOSI = flag.Bool("enable_cosi", false, "Enable the COSI frontend for object bucket "+
		"provisioning. Requires the COSI CRDs to be installed, and that no other COSI "+
		"controller or sidecar is running in the cluster.")

	// core
	enableConcurrency          = flag.Bool("enable_concurrency", false, "Enable Concurrency in trident.")
	backendStoragePollInterval = flag.Duration("backend_storage_poll_interval", config.BackendStoragePollInterval,
		"Interval at which core polls backend storage for its state")

	// Autogrow
	autogrowPeriod = flag.Duration("autogrow_period", 1*time.Minute,
		"Interval at which the Autogrow schedules volumes for polling")
	tagriTimeout = flag.Duration("tagri_timeout",
		time.Duration(config.DefaultTagriTimeoutSeconds)*time.Second,
		"Absolute max age for any Trident Autogrow Request Internal (TAGRI) CRs before forced deletion.")

	storeClient  persistentstore.Client
	enableDocker bool
	enableCSI    bool
)

func printFlag(f *flag.Flag) {
	Logc(context.Background()).WithFields(LogFields{
		"name":  f.Name,
		"value": f.Value,
	}).Debug("Flag")
}

func processCmdLineArgs(ctx context.Context) {
	Logc(ctx).Trace(">>>> processCmdLineArgs")
	defer Logc(ctx).Trace("<<<< processCmdLineArgs")

	var err error

	flag.Visit(printFlag)

	if *k8sApiQPS <= math.MaxFloat32 {
		config.K8sAPIQPS = float32(*k8sApiQPS)
	} else {
		Logc(ctx).Warnf("Kubernetes client QPS value %v is too large, using default value", *k8sApiQPS)
		config.K8sAPIQPS = config.DefaultK8sAPIQPS
	}
	config.K8sAPIBurst = *k8sApiBurst
	config.TagriTimeout = *tagriTimeout

	Logc(ctx).Debugf("Setting Kubernetes client QPS to %v and burst to %v", *k8sApiQPS, *k8sApiBurst)

	// Infer frontend from arguments
	enableCSI = *csiEndpoint != ""
	enableDocker = (*dockerPluginMode || *configPath != "") && !enableCSI

	frontendCount := 0
	if enableDocker {
		frontendCount++
	}
	if enableCSI {
		frontendCount++
	}

	if frontendCount > 1 {
		Logc(ctx).Fatal("Trident can only run one frontend type (Kubernetes, Docker, CSI).")
	} else if !enableDocker && !enableCSI && !*useInMemory {
		Logc(ctx).Fatal("Insufficient arguments provided for Trident to start.  Specify --config (for Docker) " +
			"or --csi_endpoint (for CSI).")
	}

	// Determine persistent store type from arguments
	storeCount := 0
	if *useInMemory {
		storeCount++
	}
	if *usePassthrough {
		storeCount++
	}
	if *useCRD {
		storeCount++
	}
	// Infer persistent store type if not explicitly specified
	if storeCount == 0 && enableDocker {
		Logc(ctx).Debug("Inferred passthrough persistent store.")
		*usePassthrough = true
		storeCount++
	}
	if storeCount != 1 {
		Logc(ctx).Fatal("Trident must be configured with exactly one persistence type.")
	}

	switch {
	case *useInMemory:
		Logc(ctx).Debug("Trident is configured with an in-memory store client.")
		storeClient = persistentstore.NewInMemoryClient()

	case *usePassthrough:
		Logc(ctx).Debug("Trident is configured with passthrough store client.")
		storeClient, err = persistentstore.NewPassthroughClient(*configPath)
		if err != nil {
			Logc(ctx).Fatalf("Unable to create the passthrough store client. %v", err)
		}

	case *useCRD:
		Logc(ctx).Debug("Trident is configured with a CRD client.")
		storeClient, err = persistentstore.NewCRDClientV1(*k8sAPIServer, *k8sConfigPath)
		if err != nil {
			Logc(ctx).Fatalf("Unable to create the Kubernetes store client. %v", err)
		}
	}

	config.UsingPassthroughStore = storeClient.GetType() == persistentstore.PassthroughStore
}

// getenvAsPointerToBool returns the key's value and defaults to false if not set
func getenvAsPointerToBool(ctx context.Context, key string) *bool {
	Logc(ctx).Trace(">>>> getenvAsPointerToBool")
	defer Logc(ctx).Trace("<<<< getenvAsPointerToBool")

	result := false
	if v := os.Getenv(key); v != "" {
		if strings.EqualFold("true", v) {
			result = true
		}
	}
	return &result
}

// ensureDockerPluginExecPath ensures the docker plugin has utility path in PATH
func ensureDockerPluginExecPath(ctx context.Context) {
	Logc(ctx).Trace(">>>> ensureDockerPluginExecPath")
	defer Logc(ctx).Trace("<<<< ensureDockerPluginExecPath")

	path := os.Getenv("PATH")
	if !strings.Contains(path, "/netapp") {
		Logc(ctx).Trace("PATH did not contain /netapp, putting it there.")
		path = "/netapp:" + path
		_ = os.Setenv("PATH", path)
	}
}

// processDockerPluginArgs replaces our container-launch.sh script
// see also:  https://github.com/NetApp/trident/blob/stable/v20.07/contrib/docker/plugin/container-launch.sh
func processDockerPluginArgs(ctx context.Context) error {
	Logc(ctx).Trace(">>>> processDockerPluginArgs")
	defer Logc(ctx).Trace("<<<< processDockerPluginArgs")

	if os.Getenv(config.DockerPluginModeEnvVariable) == "" {
		// not running in docker plugin mode, can stop further processing here
		return nil
	}

	ensureDockerPluginExecPath(ctx)

	enableREST = getenvAsPointerToBool(ctx, "rest")
	if configEnv := os.Getenv("config"); configEnv != "" {
		configFile := configEnv
		if !strings.HasPrefix(configFile, config.DockerPluginConfigLocation) {
			configFile = filepath.Join(config.DockerPluginConfigLocation, configEnv)
		}
		if _, err := os.Stat(configFile); err != nil { // #nosec G703 -- docker plugin config under DockerPluginConfigLocation
			if os.IsNotExist(err) {
				return errors.New("config file '" + configFile + "' does not exist")
			} else {
				return err
			}
		}
		configPath = &configFile
	}
	return nil
}

// newStorageProtocolClients constructs the on-host protocol utilities and drivers shared by the
// CSI node/all-in-one frontend and the node Core orchestrator. It is only called for roles that
// serve Node RPCs.
func newStorageProtocolClients() (csi.StorageProtocolClients, error) {
	iscsiClient, err := iscsi.New()
	if err != nil {
		return csi.StorageProtocolClients{}, err
	}

	mountClient, err := mount.New()
	if err != nil {
		return csi.StorageProtocolClients{}, err
	}

	return csi.StorageProtocolClients{
		ISCSI:   iscsiClient,
		Mount:   mountClient,
		FS:      filesystem.New(mountClient),
		Devices: devices.New(),
		Command: execCmd.NewCommand(),
		OsUtils: osutils.New(),
	}, nil
}

// HostAdapters is a carrier for initialized host adapters.
type HostAdapters struct {
	nvme  adaptnvme.Adapter
	fcp   adaptfcp.Adapter
	block adaptblock.Adapter
	scsi  adaptscsi.Adapter
	mpath adaptmpath.Adapter
	files adaptfile.Adapter
	crypt adaptcrypt.Adapter
}

func NewHostAdapters(chrt string, fs afero.Fs, cmd execCmd.Command) HostAdapters {
	return HostAdapters{
		nvme:  adaptnvme.New(fs, cmd, adaptnvme.WithChrootPrefix(chrt)),
		fcp:   adaptfcp.New(fs, adaptfcp.WithChrootPrefix(chrt)),
		block: adaptblock.New(fs, cmd, adaptblock.WithChrootPrefix(chrt)),
		scsi:  adaptscsi.New(fs, adaptscsi.WithChrootPrefix(chrt)),
		mpath: adaptmpath.New(cmd),
		crypt: adaptcrypt.New(cmd),
		files: adaptfile.New(fs, cmd),
	}
}

// HostServices is a carrier for initialized host services.
type HostServices struct {
	nvme  svcnvme.Service
	fcp   svcfcp.Service
	block svcblock.Service
	mpath svcmpath.Service
	scsi  svcscsi.Service
	files svcfile.Service
	luks  svcluks.Service
}

func NewHostServices(
	adapters HostAdapters, controllerAPI tridentcontroller.Client, nodeHelper nodehelpers.NodeHelper,
) HostServices {
	luksHelper := svcluks.NewHelper(controllerAPI, nodeHelper)
	return HostServices{
		nvme:  svcnvme.New(adapters.nvme, adapters.block),
		fcp:   svcfcp.New(adapters.fcp),
		block: svcblock.New(adapters.block),
		scsi:  svcscsi.New(adapters.scsi, adapters.block),
		mpath: svcmpath.New(adapters.mpath, adapters.block),
		luks:  svcluks.New(adapters.crypt, adapters.block, luksHelper),
		files: svcfile.New(adapters.files),
	}
}

type HostProtocols struct {
	nvme *protnvme.Driver
	fcp  *protfcp.Driver
}

func NewHostProtocols(services HostServices) HostProtocols {
	return HostProtocols{
		nvme: protnvme.New(
			services.nvme,
			services.block,
			services.luks,
			services.files,
			protnvme.WithDriverContext(config.CurrentDriverContext),
		),
		fcp: protfcp.New(
			services.fcp,
			services.block,
			services.scsi,
			services.mpath,
			services.luks,
			services.files,
			protfcp.WithDriverContext(config.CurrentDriverContext),
		),
	}
}

// controllerRestURL builds the HTTPS URL the node core's REST/CHAP client uses to reach the
// Trident controller, honoring the same service host/port env vars the controller's Kubernetes
// Service injects into the node pod.
func controllerRestURL() string {
	port := os.Getenv("TRIDENT_CSI_SERVICE_PORT")
	if port == "" {
		port = "34571"
	}
	hostname := os.Getenv("TRIDENT_CSI_SERVICE_HOST")
	if hostname == "" {
		hostname = config.ServerCertName
	}
	return "https://" + net.JoinHostPort(hostname, port)
}

func main() {
	var err error
	var txnMonitor bool

	runtime.GOMAXPROCS(runtime.NumCPU())

	ctx := GenerateRequestContext(nil, "", "", WorkflowCoreInit, LogLayerCore)

	// These features are only supported on Linux.
	if runtime.GOOS == "linux" {
		Logc(ctx).Trace("On a Linux OS, creating force detach feature flag.")
		enableForceDetach = flag.Bool("enable_force_detach", false, "Enable force detach feature.")
	}

	flag.Parse()
	preBootstrapFrontends := make([]frontend.Plugin, 0)
	postBootstrapFrontends := make([]frontend.Plugin, 0)
	// Pre-bootstrap frontends whose activation failure is fatal rather than logged: Trident must not keep
	// running without a REST interface it was asked to serve.
	requiredFrontends := make(map[frontend.Plugin]bool)

	// Declared here, rather than inside the CSI setup block below, so that shutdown can call
	// nodeCore.Deactivate() directly - mirroring how nodeCore.Bootstrap() is driven directly
	// rather than through the frontend.Plugin Activate()/Deactivate() abstraction the CSI
	// frontend itself uses.
	var nodeCore nodecore.Orchestrator

	if *httpRequestTimeout < 0 {
		Log().Fatalf("HTTP request timeout cannot be a negative duration, cannot continue.")
	}

	// Seed RNG one time
	rand.Seed(time.Now().UnixNano())

	// Process any docker plugin environment variables (after we flag.Parse() the CLI above)
	if *dockerPluginMode {
		os.Setenv("DOCKER_PLUGIN_MODE", "1")
		osutils.SetChrootPathPrefix("/host")
	}

	err = processDockerPluginArgs(ctx)
	if err != nil {
		_, _ = fmt.Fprint(os.Stderr, err)
		os.Exit(1)
	}

	// Set log level
	if *debug {
		*logLevel = "debug"
	}
	err = InitLogLevel(*logLevel)
	if err != nil {
		_, _ = fmt.Fprint(os.Stderr, err)
		os.Exit(1)
	}

	// Set log format
	err = InitLogFormat(*logFormat)
	if err != nil {
		_, _ = fmt.Fprint(os.Stderr, err)
		os.Exit(1)
	}

	// Set logging workflows.
	err = SetWorkflows(*logWorkflows)
	if err != nil {
		_, _ = fmt.Fprint(os.Stderr, err)
		os.Exit(1)
	}

	// Set logging layers.
	err = SetLogLayers(*logLayers)
	if err != nil {
		_, _ = fmt.Fprint(os.Stderr, err)
		os.Exit(1)
	}

	// Initialize the audit logger.
	InitAuditLogger(*auditLog)

	// Only Trident's own variables carry values here; any other variable's value may be a credential.
	Log().WithFields(EnvironmentFields(os.Environ())).Debug("Environment")

	Log().WithFields(LogFields{
		"version":    config.OrchestratorVersion.String(),
		"build_time": config.BuildTime,
		"binary":     os.Args[0],
	}).Info("Running Trident storage orchestrator.")

	processCmdLineArgs(ctx)
	config.EnableDataLIFRefresh = *enableDataLIFRefresh

	var orchestrator core.Orchestrator
	if *enableConcurrency || enableDocker {
		Log().WithField("drivers", strings.Join(config.ConcurrencyGADrivers, ", ")).
			Info("Concurrency is enabled. Controller scalability is generally available for the following drivers.")
		Log().WithField("drivers", strings.Join(config.ConcurrencyTechPreviewDrivers, ", ")).
			Warning("Controller scalability is in technical preview for the following drivers and may not work as expected.")
		orchestrator, err = core.NewConcurrentTridentOrchestrator(storeClient)
		if err != nil {
			_, _ = fmt.Fprint(os.Stderr, err)
			os.Exit(1)
		}
	} else {
		orchestrator, err = core.NewTridentOrchestrator(storeClient)
		if err != nil {
			_, _ = fmt.Fprint(os.Stderr, err)
			os.Exit(1)
		}
	}

	// Create HTTP metrics frontend
	if *enableMetrics {
		if *metricsPort == "" {
			Log().Warning("HTTP metrics interface will not be available (port not specified).")
		} else {
			metricsServer := metrics.NewMetricsServer(*metricsAddress, *metricsPort)
			preBootstrapFrontends = append(preBootstrapFrontends, metricsServer)
			Log().WithFields(LogFields{"name": metricsServer.GetName()}).Info("Added frontend.")
		}
	}

	enableMutualTLS := true

	// Create HTTPS metrics frontend
	if *httpsMetrics {
		if *httpsMetricsPort == "" {
			Log().Warning("HTTPS metrics interface will not be available (httpsMetricsPort not specified).")
		} else {
			httpsMetricsServer, err := metrics.NewHTTPSMetricsServer(
				*httpsMetricsAddress, *httpsMetricsPort, *httpsCACert, *httpsServerCert, *httpsServerKey,
				enableMutualTLS, *httpRequestTimeout)
			if err != nil {
				Log().Fatalf("Unable to start the HTTPS metrics frontend. %v", err)
			}
			preBootstrapFrontends = append(preBootstrapFrontends, httpsMetricsServer)
			Log().WithFields(LogFields{"name": httpsMetricsServer.GetName()}).Info("Added frontend.")
		}
	}
	handler := rest.NewRouter(true)

	// Create Docker *or* CSI/K8S frontend
	if enableDocker {

		config.CurrentDriverContext = config.ContextDocker

		// Set up multi-output logging
		err = InitLoggingForDocker(*driverName, *logFormat)
		if err != nil {
			_, _ = fmt.Fprint(os.Stderr, err)
			os.Exit(1)
		}

		dockerFrontend, err := docker.NewPlugin(*driverName, *driverPort, orchestrator)
		if err != nil {
			Log().Fatalf("Unable to start the Docker frontend. %v", err)
		}
		orchestrator.AddFrontend(ctx, dockerFrontend)
		preBootstrapFrontends = append(preBootstrapFrontends, dockerFrontend)

		// Set up fault-injection server for docker (single instance should run).
		preBootstrapFrontends = append(preBootstrapFrontends, fiji.NewFrontend(":50000"))
	} else if enableCSI {

		config.CurrentDriverContext = config.ContextCSI

		if *csiRole != csi.CSIController && *csiRole != csi.CSINode && *csiRole != csi.CSIAllInOne {
			Log().Fatalf("CSI is enabled but an unknown role has been assigned: '%s'", *csiRole)
		}

		if *csiEndpoint == "" {
			Log().Fatal("CSI is enabled but csi_endpoint was not specified.")
		}

		if *csiNodeName == "" {
			Log().Fatal("CSI is enabled but csi_node_name was not specified.")
		}

		var hybridControllerFrontend frontend.Plugin
		var hybridNodeFrontend frontend.Plugin
		if *k8sAPIServer != "" || *k8sPod {
			hybridControllerFrontend, err = k8sctrlhelper.NewHelper(orchestrator, *k8sAPIServer, *k8sConfigPath,
				*enableForceDetach)
			if err != nil {
				Log().WithError(err).Fatal("Unable to start the K8S hybrid controller frontend.")
			}
			hybridNodeFrontend, err = k8snodehelper.NewHelper(orchestrator, *csiNodeName, *k8sConfigPath, *enableForceDetach)
			if err != nil {
				Log().WithError(err).Fatal("Unable to start the K8S hybrid node frontend.")
			}
		} else {
			hybridControllerFrontend = plainctrlhelper.NewHelper(orchestrator)
			hybridNodeFrontend, err = plainnodehelper.NewHelper(orchestrator)
			if err != nil {
				Log().Fatalf("Unable to start the K8S hybrid controller frontend: '%s'", err)
			}
		}

		if *csiRole == csi.CSIController || *csiRole == csi.CSIAllInOne {
			orchestrator.AddFrontend(ctx, hybridControllerFrontend)
			postBootstrapFrontends = append(postBootstrapFrontends, hybridControllerFrontend)
		}
		controllerHelper, ok := hybridControllerFrontend.(controllerhelpers.ControllerHelper)
		if !ok {
			Log().Fatalf("%v",
				errors.TypeAssertionError("hybridControllerFrontend.(controllerhelpers.ControllerHelper)"))
		}

		if *csiRole == csi.CSINode || *csiRole == csi.CSIAllInOne {
			orchestrator.AddFrontend(ctx, hybridNodeFrontend)
			postBootstrapFrontends = append(postBootstrapFrontends, hybridNodeFrontend)
		}
		nodeHelper, ok := hybridNodeFrontend.(nodehelpers.NodeHelper)
		if !ok {
			Log().Fatalf("%v", errors.TypeAssertionError("hybridNodeFrontend.(nodehelpers.NodeHelper)"))
		}

		Log().WithFields(LogFields{
			"name":    *csiNodeName,
			"version": config.OrchestratorVersion,
		}).Info("Initializing CSI frontend.")

		// Build the AES key and node orchestrator core.
		aesKey, err := csi.ReadAESKey(ctx, *aesKeyPath)
		if err != nil {
			Log().Fatalf("Unable to read AES key. %v", err)
		}

		var hostProtocolClients csi.StorageProtocolClients
		if *csiRole == csi.CSINode || *csiRole == csi.CSIAllInOne {
			hostProtocolClients, err = newStorageProtocolClients()
			if err != nil {
				Log().Fatalf("Unable to initialize node protocol clients. %v", err)
			}

			// Wire the node core's Controller here, rather than inside the CSI frontend
			// constructors: the node core owns registration and all other Trident controller
			// interactions on its own, so it should receive an already-assembled Controller
			// rather than have the frontend build one from pieces after the fact.
			restClient, restErr := controllerAPI.CreateTLSRestClient(
				controllerRestURL(), *httpsCACert, *httpsClientCert, *httpsClientKey,
			)
			if restErr != nil {
				Log().Fatalf("Unable to create Trident controller REST client. %v", restErr)
			}
			controllerClient, wireErr := tridentcontroller.WireClient(nodeHelper, restClient)
			if wireErr != nil {
				Log().Fatalf("Unable to wire Trident controller client. %v", wireErr)
			}

			adapters := NewHostAdapters(osutils.ChrootPathPrefix, afero.NewOsFs(), execCmd.NewCommand())
			services := NewHostServices(adapters, controllerClient, nodeHelper)
			protocols := NewHostProtocols(services)
			nodeCore = nodecore.NewCore(
				protocols.nvme, protocols.fcp,
				nodecore.WithController(nodecore.NewController(controllerClient, restClient)),
				nodecore.WithNodeHelper(nodeHelper),
				nodecore.WithHostName(*csiNodeName),
				nodecore.WithUnsafeDetach(*csiUnsafeNodeDetach),
				nodecore.WithEnableForceDetach(*enableForceDetach),
				nodecore.WithISCSISelfHealingInterval(*iSCSISelfHealingInterval),
				nodecore.WithISCSISelfHealingWaitTime(*iSCSISelfHealingWaitTime),
				nodecore.WithNVMeSelfHealingInterval(*nvmeSelfHealingInterval),
				nodecore.WithLegacyISCSI(hostProtocolClients.ISCSI),
				nodecore.WithMount(hostProtocolClients.Mount),
				nodecore.WithFilesystem(hostProtocolClients.FS),
				nodecore.WithDevices(hostProtocolClients.Devices),
				nodecore.WithCommand(hostProtocolClients.Command),
				nodecore.WithOsUtils(hostProtocolClients.OsUtils),
				nodecore.WithAESKey(aesKey),
			)
		}

		var csiFrontend *csi.Plugin
		var fijiFrontend frontend.Plugin
		switch *csiRole {
		case csi.CSIController:
			txnMonitor = true
			csiFrontend, err = csi.NewControllerPlugin(
				*csiNodeName, *csiEndpoint, aesKey, orchestrator,
				controllerHelper, *enableForceDetach,
			)

			fijiFrontend = fiji.NewFrontend(":50001")
		case csi.CSINode:
			csiFrontend, err = csi.NewNodePlugin(
				*csiNodeName, *csiEndpoint, aesKey,
				orchestrator, nodeCore,
				controllerHelper, nodeHelper,
				*csiUnsafeNodeDetach, *enableForceDetach,
			)
			enableMutualTLS = false
			handler = rest.NewNodeRouter(csiFrontend)

			fijiFrontend = fiji.NewFrontend(":50000")
		case csi.CSIAllInOne:
			txnMonitor = true
			csiFrontend, err = csi.NewAllInOnePlugin(
				*csiNodeName, *csiEndpoint, aesKey,
				orchestrator, nodeCore,
				controllerHelper, nodeHelper,
				*csiUnsafeNodeDetach,
			)

			fijiFrontend = fiji.NewFrontend(":50000")
		}
		if err != nil {
			Log().Fatalf("Unable to start the CSI frontend. %v", err)
		}
		orchestrator.AddFrontend(ctx, csiFrontend)
		postBootstrapFrontends = append(postBootstrapFrontends, csiFrontend)

		// Bootstrap node Core now that it has been constructed and wired with its Controller above.
		// This must run unconditionally for any node-capable role, not just when a CRD frontend is
		// enabled, since node volume operations (and the node CRD controller, when present) reject
		// with a NotReadyError via Core.IsReady/checkReady until this completes.
		if nodeCore != nil {
			go func() {
				bootstrapCtx := GenerateRequestContext(
					nil, "", ContextSourceInternal, WorkflowPluginActivate, LogLayerCSIFrontend,
				)
				if err := nodeCore.Bootstrap(bootstrapCtx); err != nil {
					Log().WithError(err).Error("Failed to bootstrap node orchestrator.")
				}
			}()
		}

		if *k8sAPIServer != "" || *k8sPod {
			switch *csiRole {
			case csi.CSIController:
				crdController, err := controllercrd.NewTridentCrdController(orchestrator, *k8sAPIServer, *k8sConfigPath)
				if err != nil {
					Log().Fatalf("Unable to start the Trident CRD controller frontend. %v", err)
				}
				orchestrator.AddFrontend(ctx, crdController)
				postBootstrapFrontends = append(postBootstrapFrontends, crdController)

				if *enableForceDetach {
					crdController.SetForceDetach(true)
				}

				// COSI runs only on the controller: it watches cluster-scoped bucket objects
				// and talks to the backend, neither of which a node does.
				if *enableCOSI {
					cosiFrontend, err := newCOSIFrontend(orchestrator)
					if err != nil {
						// Deliberately not fatal. COSI is opt-in and additive; refusing to
						// start Trident over it would take CSI provisioning down with it.
						Log().WithError(err).Error("Unable to create the COSI frontend; " +
							"object storage provisioning will be unavailable.")
					} else {
						orchestrator.AddFrontend(ctx, cosiFrontend)
						postBootstrapFrontends = append(postBootstrapFrontends, cosiFrontend)
					}
				}

			case csi.CSINode:
				crdController, err := nodecrd.NewTridentNodeCrdController(
					*k8sAPIServer, *k8sConfigPath, *csiNodeName, nodeCore, nodeHelper, *autogrowPeriod,
				)
				if err != nil {
					Log().Fatalf("Unable to start the Trident Node CRD controller frontend. %v", err)
				}
				orchestrator.AddFrontend(ctx, crdController)
				postBootstrapFrontends = append(postBootstrapFrontends, crdController)
			case csi.CSIAllInOne:
				// TODO (@pshashan): Instantiate both controller and node crdController for CSIAllInOne
			}
		}

		// Add the FIJI frontend to the pre-bootstrap frontends.
		preBootstrapFrontends = append(preBootstrapFrontends, fijiFrontend)
	}

	// Create HTTP REST frontend
	if *enableREST {
		if *port == "" {
			Log().Warning("HTTP REST interface will not be available (port not specified).")
		} else {

			if *address != "127.0.0.1" && *address != "[::1]" {
				*address = "127.0.0.1"
			}
			httpServer := rest.NewHTTPServer(orchestrator, *address, *port, *httpRequestTimeout)
			preBootstrapFrontends = append(preBootstrapFrontends, httpServer)
			requiredFrontends[httpServer] = true
			Log().WithFields(LogFields{"name": httpServer.GetName()}).Info("Added frontend.")
		}
	}

	// Create HTTPS REST frontend
	if *enableHTTPSREST {
		if *httpsPort == "" {
			Log().Warning("HTTPS REST interface will not be available (httpsPort not specified).")
		} else {
			httpsServer, err := rest.NewHTTPSServer(
				orchestrator, *httpsAddress, *httpsPort, *httpsCACert, *httpsServerCert, *httpsServerKey,
				enableMutualTLS, handler, *httpRequestTimeout)
			if err != nil {
				Log().Fatalf("Unable to start the HTTPS REST frontend. %v", err)
			}
			preBootstrapFrontends = append(preBootstrapFrontends, httpsServer)
			requiredFrontends[httpsServer] = true
			Log().WithFields(LogFields{"name": httpsServer.GetName()}).Info("Added frontend.")
		}
	}

	// Set configuration values used for ACP for the lifecycle of Trident.
	// This always needs to happen regardless of if ACP is enabled or not and must happen before bootstrapping.
	acp.Initialize(*acpAddress, *enableACP, config.HTTPTimeout)
	if *enableACP {
		// TODO: Remove this field after 26.10.
		Log().Info("ACP is now obsolete; All workflows are now enabled by default.")
	}

	// Bootstrap the orchestrator and start its frontends.  Some frontends, notably REST and Docker, must
	// start before the core so that the external interfaces are minimally responding while the core is
	// still initializing.  Other frontends such as legacy Kubernetes and CSI benefit from starting after
	// the core is ready.
	for _, f := range preBootstrapFrontends {
		if err := f.Activate(); err != nil {
			if requiredFrontends[f] {
				Log().WithFields(LogFields{"name": f.GetName()}).WithError(err).Fatal("Failed to activate frontend.")
			}
			Log().Error(err)
		}
	}

	if err = orchestrator.Bootstrap(txnMonitor); err != nil {
		Log().Error(err.Error())
	}
	for _, f := range postBootstrapFrontends {
		if err := f.Activate(); err != nil {
			// Terminal errors only come from application states that are unrecoverable or may lead to
			// significant but unintentional changes in behavior.
			if errors.IsTerminalReconciliationError(err) {
				Log().WithError(err).Fatal("Activation failed for one or more helper frontends")
			}
			Log().WithFields(LogFields{"name": f.GetName()}).WithError(err).Error("Failed to activate frontend.")
		}
	}

	if config.CurrentDriverContext == config.ContextCSI {
		go orchestrator.PeriodicallyReconcileNodeAccessOnBackends()
	}
	go orchestrator.PeriodicallyReconcileBackendState(*backendStoragePollInterval)

	// Register and wait for a shutdown signal
	c := make(chan os.Signal, 1)
	signal.Notify(c, os.Interrupt, syscall.SIGTERM)
	<-c
	Log().Info("Shutting down.")
	for _, f := range preBootstrapFrontends {
		if err := f.Deactivate(); err != nil {
			Log().Error(err)
		}
	}
	for _, f := range postBootstrapFrontends {
		if err := f.Deactivate(); err != nil {
			Log().Error(err)
		}
	}
	// Stop node core's background self-healing/publication-reconciliation loops the same way
	// Bootstrap started them: driven directly by whoever constructed the Core, not by the CSI
	// frontend reaching into it.
	if nodeCore != nil {
		if err := nodeCore.Deactivate(); err != nil {
			Log().WithError(err).Error("Failed to deactivate node orchestrator.")
		}
	}
	orchestrator.Stop()
	if err = storeClient.Stop(); err != nil {
		Log().Error(err)
	}
}

// newCOSIFrontend builds the COSI frontend, backed by orchestrator.
//
// The Kubernetes config comes from the shared client factory rather than being rebuilt here, so
// COSI's API traffic carries the same metrics wrapping and connection settings as the rest of
// Trident, and cosi/ never imports anything beyond its agreed seam.
func newCOSIFrontend(orchestrator core.Orchestrator) (frontend.Plugin, error) {
	clients, err := k8sclient.CreateK8SClients(*k8sAPIServer, *k8sConfigPath, "")
	if err != nil {
		return nil, fmt.Errorf("create Kubernetes clients for COSI: %w", err)
	}

	return cosi.NewFrontend(objectprovisioner.New(orchestrator), clients.RestConfig)
}
