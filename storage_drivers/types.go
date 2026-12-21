// Copyright 2025 NetApp, Inc. All Rights Reserved.

package storagedrivers

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/brunoga/deep"

	trident "github.com/netapp/trident/config"
	. "github.com/netapp/trident/logging"
	"github.com/netapp/trident/pkg/collection"
	"github.com/netapp/trident/pkg/convert"
	"github.com/netapp/trident/storage/fake"
	sfapi "github.com/netapp/trident/storage_drivers/solidfire/api"
)

// DriverConfig provides a common interface for storage config related operations
type DriverConfig interface {
	String() string
	GoString() string
	Marshal() ([]byte, error)
	GetCredentials() (string, string, error)
	HasCredentials() bool
	SetBackendName(backendName string)
	InjectSecrets(secretMap map[string]string) error
	ExtractSecrets() map[string]string
	ResetSecrets()
	HideSensitiveWithSecretName(secretName string)
	GetAndHideSensitive(secretName string) map[string]string
	CheckForCRDControllerForbiddenAttributes() []string
	SpecOnlyValidation() error
}

func GetDriverConfigByName(driverName string) (DriverConfig, error) {
	var storageDriverConfig DriverConfig

	switch driverName {
	case trident.OntapNASStorageDriverName:
		fallthrough
	case trident.OntapNASQtreeStorageDriverName:
		fallthrough
	case trident.OntapSANStorageDriverName:
		fallthrough
	case trident.OntapSANEconomyStorageDriverName:
		fallthrough
	case trident.OntapNASFlexGroupStorageDriverName:
		storageDriverConfig = &OntapStorageDriverConfig{}
	case trident.SolidfireSANStorageDriverName:
		storageDriverConfig = &SolidfireStorageDriverConfig{}
	case trident.AzureNASStorageDriverName:
		storageDriverConfig = &AzureNASStorageDriverConfig{}
	case trident.GCNVNASStorageDriverName:
		storageDriverConfig = &GCNVStorageDriverConfig{}
	case trident.GCNVSANStorageDriverName:
		storageDriverConfig = &GCNVStorageDriverConfig{}
	case trident.FakeStorageDriverName:
		storageDriverConfig = &FakeStorageDriverConfig{}
	default:
		return nil, fmt.Errorf("unknown storage driver: %v", driverName)
	}

	return storageDriverConfig, nil
}

// CommonStorageDriverConfig holds settings in common across all StorageDrivers
type CommonStorageDriverConfig struct {
	Version           int                   `json:"version"`
	StorageDriverName string                `json:"storageDriverName"`
	BackendName       string                `json:"backendName"`
	Debug             bool                  `json:"debug"`           // Unsupported!
	DebugTraceFlags   map[string]bool       `json:"debugTraceFlags"` // Example: {"api":false, "method":true}
	DisableDelete     bool                  `json:"disableDelete"`
	StoragePrefixRaw  json.RawMessage       `json:"storagePrefix,string"`
	StoragePrefix     *string               `json:"-"`
	SerialNumbers     []string              `json:"serialNumbers,omitempty"`
	Flags             map[string]string     `json:"flags"`
	BackendPools      []string              `json:"backendPools,omitempty"`
	DriverContext     trident.DriverContext `json:"-"`
	LimitVolumeSize   string                `json:"limitVolumeSize"`
	Credentials       map[string]string     `json:"credentials"`
	UserState         string                `json:"userState"`
}

type CommonStorageDriverConfigDefaults struct {
	Size         string `json:"size"`
	NameTemplate string `json:"nameTemplate"`
}

// Implement stringer interface for the CommonStorageDriverConfig driver
func (d CommonStorageDriverConfig) String() string {
	return convert.ToStringRedacted(&d, []string{"Credentials"}, nil)
}

// GetCredentials function returns secret name and type  (if set), otherwise empty strings
func (d *CommonStorageDriverConfig) GetCredentials() (string, string, error) {
	return getCredentialNameAndType(d.Credentials)
}

// HasCredentials returns if the credentials field is set, otherwise false
func (d *CommonStorageDriverConfig) HasCredentials() bool {
	return len(d.Credentials) != 0
}

// SetBackendName sets the backend name
func (d *CommonStorageDriverConfig) SetBackendName(backendName string) {
	d.BackendName = backendName
}

// OntapStorageDriverConfig holds settings for OntapStorageDrivers
type OntapStorageDriverConfig struct {
	*CommonStorageDriverConfig                            // embedded types replicate all fields
	AWSConfig                        *AWSConfig           `json:"aws,omitempty"`  // AWS-specific config attributes
	GCNVConfig                       *GCNVConfig          `json:"gcnv,omitempty"` // GCNV ONTAP-mode proxy (expert mode)
	OntapAutosizePolicy              *OntapAutosizeConfig `json:"ontapAutosize,omitempty"`
	ManagementLIF                    string               `json:"managementLIF"`
	DataLIF                          string               `json:"dataLIF"`
	IgroupName                       string               `json:"igroupName"`
	SVM                              string               `json:"svm"`
	Username                         string               `json:"username"`
	Password                         string               `json:"password"`
	Aggregate                        string               `json:"aggregate"`
	UsageHeartbeat                   string               `json:"usageHeartbeat"`                   // in hours, default to 24.0
	QtreePruneFlexvolsPeriod         string               `json:"qtreePruneFlexvolsPeriod"`         // in seconds, default to 600
	QtreeQuotaResizePeriod           string               `json:"qtreeQuotaResizePeriod"`           // in seconds, default to 60
	QtreesPerFlexvol                 string               `json:"qtreesPerFlexvol"`                 // default to 200
	LUNsPerFlexvol                   string               `json:"lunsPerFlexvol"`                   // default to 100
	MaxNamespacesPerSuperSubsystem   string               `json:"maxNamespacesPerSuperSubsystem"`   // default to 1024
	AlternateNVMeSubsystemMapping    string               `json:"alternateNVMeSubsystemMapping"`    // Map each NVMe namespace to its own subsystem, default to false
	EmptyFlexvolDeferredDeletePeriod string               `json:"emptyFlexvolDeferredDeletePeriod"` // in seconds, default to 28800
	CloneSplitDelay                  string               `json:"cloneSplitDelay,omitempty"`        // in seconds, default to 86400
	StorageAPITimeout                string               `json:"storageAPITimeout,omitempty"`      // in seconds; ZAPI defaults to 90s when omitted; REST has no client timeout unless set
	NfsMountOptions                  string               `json:"nfsMountOptions"`
	LimitAggregateUsage              string               `json:"limitAggregateUsage"`
	LimitVolumePoolSize              string               `json:"limitVolumePoolSize"`
	DenyNewVolumePools               string               `json:"denyNewVolumePools"`
	AutoExportPolicy                 bool                 `json:"autoExportPolicy"`
	AutoExportCIDRs                  []string             `json:"autoExportCIDRs"`
	NASType                          string               `json:"nasType"`
	SANType                          string               `json:"sanType"`
	OntapStorageDriverPool
	Storage                   []OntapStorageDriverPool `json:"storage"`
	UseCHAP                   bool                     `json:"useCHAP"`
	UseREST                   *bool                    `json:"useREST"`
	UseRESTSQLBypass          *bool                    `json:"useRESTSQLBypass"`
	ChapUsername              string                   `json:"chapUsername"`
	ChapInitiatorSecret       string                   `json:"chapInitiatorSecret"`
	ChapTargetUsername        string                   `json:"chapTargetUsername"`
	ChapTargetInitiatorSecret string                   `json:"chapTargetInitiatorSecret"`
	ClientPrivateKey          string                   `json:"clientPrivateKey"`
	ClientCertificate         string                   `json:"clientCertificate"`
	TrustedCACertificate      string                   `json:"trustedCACertificate"`
	ReplicationPolicy         string                   `json:"replicationPolicy"`
	ReplicationSchedule       string                   `json:"replicationSchedule"`
	FlexGroupAggregateList    []string                 `json:"flexgroupAggregateList"`
}

// OntapAutosizeConfig controls native ONTAP autosize for FlexVols created by a backend.
// It is intentionally a top-level backend setting so it cannot be overridden by virtual pools.
type OntapAutosizeConfig struct {
	Mode                 string `json:"mode"`
	GrowThresholdPercent *int   `json:"growThresholdPercent,omitempty"`
	// MaximumSize is either a positive integer percentage (for example "20%")
	// or a Kubernetes storage quantity / raw byte count (for example "1.5Gi" or "1073741824").
	MaximumSize string `json:"maximumSize"`
}

type OntapStorageDriverPool struct {
	Labels                           map[string]string   `json:"labels"`
	Region                           string              `json:"region"`
	Zone                             string              `json:"zone"`
	SupportedTopologies              []map[string]string `json:"supportedTopologies"`
	SMBShare                         string              `json:"smbShare"`
	UseBalancedPlacement             string              `json:"useBalancedPlacement"`
	OntapStorageDriverConfigDefaults `json:"defaults"`
}

// AWSConfig holds settings for ONTAP drivers used with AWS, including FSx for NetApp ONTAP.
type AWSConfig struct {
	APIRegion       string `json:"apiRegion"`
	FSxFilesystemID string `json:"fsxFilesystemID"`
	APIKey          string `json:"apiKey"`
	SecretKey       string `json:"secretKey"`
}

// GCNVConfig holds settings for ONTAP drivers when using the GCNV ONTAP proxy (expert mode).
// When set, the driver uses the GCNV proxy URL and GCP auth instead of direct ONTAP cluster access.
type GCNVConfig struct {
	ProxyURL      string            `json:"proxyURL"`                // e.g. https://netappcloudmanager.googleapis.com
	ProjectNumber string            `json:"projectNumber"`           // GCP project number
	Location      string            `json:"location"`                // GCP region/location
	PoolID        string            `json:"poolID"`                  // GCNV storage pool ID (ONTAP-mode pool)
	APIKey        *GCPPrivateKey    `json:"apiKey,omitempty"`        // GCP service account (optional)
	WIPCredential *GCPWIPCredential `json:"wipCredential,omitempty"` // Workload Identity (optional)
}

// String makes GCNVConfig satisfy the Stringer interface. Pointer receiver so nil *GCNVConfig can be formatted safely.
func (c *GCNVConfig) String() string {
	if c == nil {
		return "<nil>"
	}
	return convert.ToStringRedacted(c, []string{"APIKey", "WIPCredential"}, nil)
}

// GoString makes GCNVConfig satisfy the GoStringer interface.
func (c *GCNVConfig) GoString() string {
	if c == nil {
		return "<nil>"
	}
	return c.String()
}

// StorageBackendPool is a type constraint that enables drivers to generically report non-overlapping storage pools
// within a backend.
type StorageBackendPool interface {
	OntapFlexGroupStorageBackendPool | OntapStorageBackendPool | OntapEconomyStorageBackendPool |
		ANFStorageBackendPool | SolidfireStorageBackendPool | GCNVStorageBackendPool
}

// OntapFlexGroupStorageBackendPool is a non-overlapping section of an ONTAP flexgroup backend that may be used for
// provisioning storage.
type OntapFlexGroupStorageBackendPool struct {
	SvmUUID string `json:"svmUUID"`
}

// OntapStorageBackendPool is a non-overlapping section of an ONTAP backend that may be used for provisioning storage.
type OntapStorageBackendPool struct {
	SvmUUID   string `json:"svmUUID"`
	Aggregate string `json:"aggregate,omitempty"`
}

// OntapEconomyStorageBackendPool is a non-overlapping section of an ONTAP economy backend that may be used for
// provisioning storage.
type OntapEconomyStorageBackendPool struct {
	SvmUUID       string `json:"svmUUID"`
	Aggregate     string `json:"aggregate"`
	FlexVolPrefix string `json:"flexVolPrefix"`
}

type OntapStorageDriverConfigDefaults struct {
	SpaceAllocation   string `json:"spaceAllocation"`
	SpaceReserve      string `json:"spaceReserve"`
	SnapshotPolicy    string `json:"snapshotPolicy"`
	SnapshotReserve   string `json:"snapshotReserve"`
	SnapshotDir       string `json:"snapshotDir"`
	UnixPermissions   string `json:"unixPermissions"`
	ExportPolicy      string `json:"exportPolicy"`
	SecurityStyle     string `json:"securityStyle"`
	SplitOnClone      string `json:"splitOnClone"`
	FileSystemType    string `json:"fileSystemType"`
	Encryption        string `json:"encryption"`
	LUKSEncryption    string `json:"LUKSEncryption"`
	Mirroring         string `json:"mirroring"`
	TieringPolicy     string `json:"tieringPolicy"`
	QosPolicy         string `json:"qosPolicy"`
	AdaptiveQosPolicy string `json:"adaptiveQosPolicy"`
	FormatOptions     string `json:"formatOptions"`
	SkipRecoveryQueue string `json:"skipRecoveryQueue"`
	ADAdminUser       string `json:"adAdminUser"`
	CommonStorageDriverConfigDefaults
}

// String makes OntapStorageDriverConfig satisfy the Stringer interface.
func (d OntapStorageDriverConfig) String() string {
	return convert.ToStringRedacted(&d, GetOntapConfigRedactList(), nil)
}

// GoString makes OntapStorageDriverConfig satisfy the GoStringer interface.
func (d OntapStorageDriverConfig) GoString() string {
	return d.String()
}

func (d *OntapStorageDriverConfig) Marshal() ([]byte, error) {
	SanitizeCommonStorageDriverConfig(d.CommonStorageDriverConfig)
	bytes, err := json.Marshal(d) //nolint:gosec // intentional driver config serialization
	if err != nil {
		return nil, fmt.Errorf("could not marshal OntapStorageDriverConfig: %v", err)
	}
	return bytes, nil
}

func (d *OntapStorageDriverConfig) SmartCopy() *OntapStorageDriverConfig {
	return deep.MustCopy(d)
}

// InjectSecrets function replaces sensitive fields in the config with the field values in the map
func (d *OntapStorageDriverConfig) InjectSecrets(secretMap map[string]string) error {
	// NOTE: When the backend secrets are read in the CRD persistance layer they are converted to lower-case.

	var ok bool
	// Inject the credentials from the secretMap into the driver's config
	if _, ok = secretMap[strings.ToLower("ClientPrivateKey")]; ok {
		d.ClientPrivateKey = secretMap[strings.ToLower("ClientPrivateKey")]
	}
	if _, ok = secretMap[strings.ToLower("Username")]; ok {
		d.Username = secretMap[strings.ToLower("Username")]
	}
	if _, ok = secretMap[strings.ToLower("Password")]; ok {
		d.Password = secretMap[strings.ToLower("Password")]
	}
	if d.GCNVConfig != nil {
		if d.GCNVConfig.APIKey == nil {
			d.GCNVConfig.APIKey = &GCPPrivateKey{}
		}
		if val, ok := secretMap["private_key"]; ok {
			d.GCNVConfig.APIKey.PrivateKey = val
		}
		if val, ok := secretMap["private_key_id"]; ok {
			d.GCNVConfig.APIKey.PrivateKeyID = val
		}
	}
	// CHAP settings
	if d.UseCHAP {
		if d.ChapUsername, ok = secretMap[strings.ToLower("ChapUsername")]; !ok {
			return injectionError("ChapUsername")
		}
		if d.ChapInitiatorSecret, ok = secretMap[strings.ToLower("ChapInitiatorSecret")]; !ok {
			return injectionError("ChapInitiatorSecret")
		}
		if d.ChapTargetUsername, ok = secretMap[strings.ToLower("ChapTargetUsername")]; !ok {
			return injectionError("ChapTargetUsername")
		}
		if d.ChapTargetInitiatorSecret, ok = secretMap[strings.ToLower("ChapTargetInitiatorSecret")]; !ok {
			return injectionError("ChapTargetInitiatorSecret")
		}
	}

	return nil
}

// ExtractSecrets function builds a map of any sensitive fields it contains (credentials, etc.),
// and returns the the map.
func (d *OntapStorageDriverConfig) ExtractSecrets() map[string]string {
	secretMap := make(map[string]string)

	secretMap["ClientPrivateKey"] = d.ClientPrivateKey
	secretMap["Username"] = d.Username
	secretMap["Password"] = d.Password
	if d.GCNVConfig != nil && d.GCNVConfig.APIKey != nil {
		secretMap["Private_Key"] = d.GCNVConfig.APIKey.PrivateKey
		secretMap["Private_Key_ID"] = d.GCNVConfig.APIKey.PrivateKeyID
	}

	if d.ClientPrivateKey != "" && d.Username != "" {
		Log().Warn("Defaulting to certificate authentication, " +
			"it is not advised to have both certificate/key and username/password in backend file.")
	}

	// CHAP settings
	if d.UseCHAP {
		secretMap["ChapUsername"] = d.ChapUsername
		secretMap["ChapInitiatorSecret"] = d.ChapInitiatorSecret
		secretMap["ChapTargetUsername"] = d.ChapTargetUsername
		secretMap["ChapTargetInitiatorSecret"] = d.ChapTargetInitiatorSecret
	}

	return secretMap
}

// ResetSecrets function removes sensitive fields it contains (credentials, etc.)
func (d *OntapStorageDriverConfig) ResetSecrets() {
	d.ClientPrivateKey = ""
	d.Username = ""
	d.Password = ""
	if d.GCNVConfig != nil && d.GCNVConfig.APIKey != nil {
		d.GCNVConfig.APIKey.PrivateKey = ""
		d.GCNVConfig.APIKey.PrivateKeyID = ""
	}

	// CHAP settings
	if d.UseCHAP {
		d.ChapUsername = ""
		d.ChapInitiatorSecret = ""
		d.ChapTargetUsername = ""
		d.ChapTargetInitiatorSecret = ""
	}
}

// HideSensitiveWithSecretName function replaces sensitive fields it contains (credentials, etc.),
// with secretName.
func (d *OntapStorageDriverConfig) HideSensitiveWithSecretName(secretName string) {
	if d.ClientPrivateKey != "" {
		d.ClientPrivateKey = secretName
	}
	if d.Username != "" {
		d.Username = secretName
		d.Password = secretName
	}
	if d.GCNVConfig != nil && d.GCNVConfig.APIKey != nil {
		if d.GCNVConfig.APIKey.PrivateKey != "" {
			d.GCNVConfig.APIKey.PrivateKey = secretName
		}
		if d.GCNVConfig.APIKey.PrivateKeyID != "" {
			d.GCNVConfig.APIKey.PrivateKeyID = secretName
		}
	}

	// CHAP settings
	if d.UseCHAP {
		d.ChapUsername = secretName
		d.ChapInitiatorSecret = secretName
		d.ChapTargetUsername = secretName
		d.ChapTargetInitiatorSecret = secretName
	}
}

// GetAndHideSensitive function builds a map of any sensitive fields it contains (credentials, etc.),
// replaces those fields with secretName and returns the the map.
func (d *OntapStorageDriverConfig) GetAndHideSensitive(secretName string) map[string]string {
	secretMap := d.ExtractSecrets()
	d.HideSensitiveWithSecretName(secretName)

	return secretMap
}

// CheckForCRDControllerForbiddenAttributes checks config for the keys forbidden by CRD controller and returns them
func (d OntapStorageDriverConfig) CheckForCRDControllerForbiddenAttributes() []string {
	return checkMapContainsAttributes(d.ExtractSecrets())
}

func (d OntapStorageDriverConfig) SpecOnlyValidation() error {
	if forbiddenList := d.CheckForCRDControllerForbiddenAttributes(); len(forbiddenList) > 0 {
		return fmt.Errorf("input contains forbidden attributes: %v", forbiddenList)
	}

	if !d.HasCredentials() {
		return fmt.Errorf("input is missing the credentials field")
	}

	return nil
}

// SolidfireStorageDriverConfig holds settings for SolidfireStorageDrivers
type SolidfireStorageDriverConfig struct {
	*CommonStorageDriverConfig // embedded types replicate all fields
	TenantName                 string
	EndPoint                   string
	SVIP                       string
	InitiatorIFace             string // iface to use of iSCSI initiator
	Types                      *[]sfapi.VolType
	LegacyNamePrefix           string // name prefix used in earlier ndvp versions
	AccessGroups               []int64
	UseCHAP                    bool
	DefaultBlockSize           int64 // blocksize to use on create when not specified  (512|4096, 512 is default)
	TrustedCACertificate       string

	SolidfireStorageDriverPool
	Storage []SolidfireStorageDriverPool `json:"storage"`
}

type SolidfireStorageDriverPool struct {
	Labels                               map[string]string   `json:"labels"`
	Region                               string              `json:"region"`
	Zone                                 string              `json:"zone"`
	Type                                 string              `json:"type"`
	SupportedTopologies                  []map[string]string `json:"supportedTopologies"`
	SolidfireStorageDriverConfigDefaults `json:"defaults"`
}

// SolidfireStorageBackendPool is a non-overlapping section of a SolidFire backend that may be used for
// provisioning storage.
type SolidfireStorageBackendPool struct {
	AccountID  int64  `json:"accountID,string"`
	TenantName string `json:"tenantName"`
}

type SolidfireStorageDriverConfigDefaults struct {
	CommonStorageDriverConfigDefaults
}

// Implement stringer interface for the Solidfire driver
func (d SolidfireStorageDriverConfig) String() string {
	return convert.ToStringRedacted(&d, []string{"TenantName", "EndPoint"}, nil)
}

// Implement GoStringer interface for the SolidfireStorageDriverConfig driver
func (d SolidfireStorageDriverConfig) GoString() string {
	return d.String()
}

func (d *SolidfireStorageDriverConfig) Marshal() ([]byte, error) {
	SanitizeCommonStorageDriverConfig(d.CommonStorageDriverConfig)
	bytes, err := json.Marshal(d)
	if err != nil {
		return nil, fmt.Errorf("could not marshal SolidfireStorageDriverConfig: %v", err)
	}
	return bytes, nil
}

// InjectSecrets function replaces sensitive fields in the config with the field values in the map
func (d *SolidfireStorageDriverConfig) InjectSecrets(secretMap map[string]string) error {
	// NOTE: When the backend secrets are read in the CRD persistance layer they are converted to lower-case.

	var ok bool
	if d.EndPoint, ok = secretMap[strings.ToLower("EndPoint")]; !ok {
		return injectionError("EndPoint")
	}

	return nil
}

// ExtractSecrets function builds a map of any sensitive fields it contains (credentials, etc.),
// and returns the the map.
func (d *SolidfireStorageDriverConfig) ExtractSecrets() map[string]string {
	secretMap := make(map[string]string)

	secretMap["EndPoint"] = d.EndPoint

	return secretMap
}

// RemoveSecrets function removes sensitive fields it contains (credentials, etc.)
func (d *SolidfireStorageDriverConfig) ResetSecrets() {
	d.EndPoint = ""
}

// HideSensitiveWithSecretName function replaces sensitive fields it contains (credentials, etc.),
// with secretName.
func (d *SolidfireStorageDriverConfig) HideSensitiveWithSecretName(secretName string) {
	d.EndPoint = secretName
}

// GetAndHideSensitive function builds a map of any sensitive fields it contains (credentials, etc.),
// replaces those fields with secretName and returns the the map.
func (d *SolidfireStorageDriverConfig) GetAndHideSensitive(secretName string) map[string]string {
	secretMap := d.ExtractSecrets()
	d.HideSensitiveWithSecretName(secretName)

	return secretMap
}

// CheckForCRDControllerForbiddenAttributes checks config for the keys forbidden by CRD controller and returns them
func (d SolidfireStorageDriverConfig) CheckForCRDControllerForbiddenAttributes() []string {
	return checkMapContainsAttributes(d.ExtractSecrets())
}

func (d SolidfireStorageDriverConfig) SpecOnlyValidation() error {
	if forbiddenList := d.CheckForCRDControllerForbiddenAttributes(); len(forbiddenList) > 0 {
		return fmt.Errorf("input contains forbidden attributes: %v", forbiddenList)
	}

	if !d.HasCredentials() {
		return fmt.Errorf("input is missing the credentials field")
	}

	return nil
}

type AzureNASStorageDriverConfig struct {
	*CommonStorageDriverConfig
	SubscriptionID         string                   `json:"subscriptionID"`
	TenantID               string                   `json:"tenantID"`
	ClientID               string                   `json:"clientID"`
	ClientSecret           string                   `json:"clientSecret"`
	Location               string                   `json:"location"`
	NfsMountOptions        string                   `json:"nfsMountOptions"`
	VolumeCreateTimeout    string                   `json:"volumeCreateTimeout"`
	SDKTimeout             string                   `json:"sdkTimeout"`
	MaxCacheAge            string                   `json:"maxCacheAge"`
	CustomerEncryptionKeys map[string]string        `json:"customerEncryptionKeys"`
	CloudConfiguration     *AzureCloudConfiguration `json:"cloudConfiguration,omitempty"`

	AzureNASStorageDriverPool
	Storage []AzureNASStorageDriverPool `json:"storage"`
}

// AzureCloudConfiguration allows users to specify Azure cloud environment.
type AzureCloudConfiguration struct {
	CloudName       string `json:"cloudName,omitempty"`       // AzurePublic, AzureChina, AzureGovernment
	ADAuthorityHost string `json:"adAuthorityHost,omitempty"` // e.g., https://login.chinacloudapi.cn/
	Audience        string `json:"audience,omitempty"`        // e.g., https://management.core.chinacloudapi.cn
	Endpoint        string `json:"endpoint,omitempty"`        // e.g., https://management.chinacloudapi.cn
}

// AzureNASStorageDriverPool is the virtual pool definition for the ANF driver.  Note that 'Region' and 'Zone'
// are internal specifiers, not related to Azure's 'Location' field.
type AzureNASStorageDriverPool struct {
	Labels                              map[string]string   `json:"labels"`
	Region                              string              `json:"region"`
	Zone                                string              `json:"zone"`
	ServiceLevel                        string              `json:"serviceLevel"`
	VirtualNetwork                      string              `json:"virtualNetwork"`
	Subnet                              string              `json:"subnet"`
	NetworkFeatures                     string              `json:"networkFeatures"`
	SupportedTopologies                 []map[string]string `json:"supportedTopologies"`
	ResourceGroups                      []string            `json:"resourceGroups"`
	NetappAccounts                      []string            `json:"netappAccounts"`
	CapacityPools                       []string            `json:"capacityPools"`
	FilePoolVolumes                     []string            `json:"filePoolVolumes"`
	NASType                             string              `json:"nasType"`
	Kerberos                            string              `json:"kerberos"`
	AzureNASStorageDriverConfigDefaults `json:"defaults"`
}

// ANFStorageBackendPool is a non-overlapping section of an Azure backend that may be used for provisioning storage.
type ANFStorageBackendPool struct {
	SubscriptionID string `json:"subscriptionID"`
	ResourceGroup  string `json:"resourceGroup"`
	NetappAccount  string `json:"netappAccount"`
	Location       string `json:"location"`
	CapacityPool   string `json:"capacityPool"`
}

type AzureNASStorageDriverConfigDefaults struct {
	ExportRule      string `json:"exportRule"`
	SnapshotDir     string `json:"snapshotDir"`
	UnixPermissions string `json:"unixPermissions"`
	MaxThroughput   string `json:"maxThroughput"`
	QOSType         string `json:"qosType"`
	CommonStorageDriverConfigDefaults
}

// Implement stringer interface for the AzureNASStorageDriverConfig driver
func (d AzureNASStorageDriverConfig) String() string {
	return convert.ToStringRedacted(&d, []string{"SubscriptionID", "TenantID", "ClientID", "ClientSecret"}, nil)
}

// Implement GoStringer interface for the AzureNASStorageDriverConfig driver
func (d AzureNASStorageDriverConfig) GoString() string {
	return d.String()
}

func (d *AzureNASStorageDriverConfig) Marshal() ([]byte, error) {
	SanitizeCommonStorageDriverConfig(d.CommonStorageDriverConfig)
	bytes, err := json.Marshal(d) //nolint:gosec // intentional driver config serialization
	if err != nil {
		return nil, fmt.Errorf("could not marshal AzureNASStorageDriverConfig: %v", err)
	}
	return bytes, nil
}

// InjectSecrets function replaces sensitive fields in the config with the field values in the map
func (d *AzureNASStorageDriverConfig) InjectSecrets(secretMap map[string]string) error {
	// NOTE: When the backend secrets are read in the CRD persistance layer they are converted to lower-case.

	var ok bool
	if d.ClientID, ok = secretMap[strings.ToLower("ClientID")]; !ok {
		return injectionError("ClientID")
	}
	if d.ClientSecret, ok = secretMap[strings.ToLower("ClientSecret")]; !ok {
		return injectionError("ClientSecret")
	}

	return nil
}

// ExtractSecrets function builds a map of any sensitive fields it contains (credentials, etc.),
// and returns the the map.
func (d *AzureNASStorageDriverConfig) ExtractSecrets() map[string]string {
	secretMap := make(map[string]string)

	secretMap["ClientID"] = d.ClientID
	secretMap["ClientSecret"] = d.ClientSecret

	return secretMap
}

// RemoveSecrets function removes sensitive fields it contains (credentials, etc.)
func (d *AzureNASStorageDriverConfig) ResetSecrets() {
	d.ClientID = ""
	d.ClientSecret = ""
}

// HideSensitiveWithSecretName function replaces sensitive fields it contains (credentials, etc.),
// with secretName.
func (d *AzureNASStorageDriverConfig) HideSensitiveWithSecretName(secretName string) {
	d.ClientID = secretName
	d.ClientSecret = secretName
}

// GetAndHideSensitive function builds a map of any sensitive fields it contains (credentials, etc.),
// replaces those fields with secretName and returns the the map.
func (d *AzureNASStorageDriverConfig) GetAndHideSensitive(secretName string) map[string]string {
	secretMap := d.ExtractSecrets()
	d.HideSensitiveWithSecretName(secretName)

	return secretMap
}

// CheckForCRDControllerForbiddenAttributes checks config for the keys forbidden by CRD controller and returns them
func (d AzureNASStorageDriverConfig) CheckForCRDControllerForbiddenAttributes() []string {
	return checkMapContainsAttributes(d.ExtractSecrets())
}

func (d AzureNASStorageDriverConfig) SpecOnlyValidation() error {
	if forbiddenList := d.CheckForCRDControllerForbiddenAttributes(); len(forbiddenList) > 0 {
		return fmt.Errorf("input contains forbidden attributes: %v", forbiddenList)
	}

	return nil
}

type GCPPrivateKey struct {
	Type                    string `json:"type"`
	ProjectID               string `json:"project_id"`
	PrivateKeyID            string `json:"private_key_id"`
	PrivateKey              string `json:"private_key"`
	ClientEmail             string `json:"client_email"`
	ClientID                string `json:"client_id"`
	AuthURI                 string `json:"auth_uri"`
	TokenURI                string `json:"token_uri"`
	AuthProviderX509CertURL string `json:"auth_provider_x509_cert_url"`
	ClientX509CertURL       string `json:"client_x509_cert_url"`
}

type GCPWIPCredentialSource struct {
	File string `json:"file"`
}

type GCPWIPCredential struct {
	UniverseDomain                 string                  `json:"universe_domain,omitempty"`
	Type                           string                  `json:"type"`
	Audience                       string                  `json:"audience"`
	SubjectTokenType               string                  `json:"subject_token_type"`
	TokenURL                       string                  `json:"token_url"`
	ServiceAccountImpersonationURL string                  `json:"service_account_impersonation_url,omitempty"`
	CredentialSource               *GCPWIPCredentialSource `json:"credential_source"`
	QuotaProjectID                 string                  `json:"quota_project_id,omitempty"`
}

// GCNVStorageDriverConfig is the unified config for both GCNV NAS and SAN drivers.
// Both drivers connect to the same GCNV service with the same authentication and networking.
type GCNVStorageDriverConfig struct {
	*CommonStorageDriverConfig
	ProjectNumber string        `json:"projectNumber"`
	Location      string        `json:"location"`
	APIKey        GCPPrivateKey `json:"apiKey"`
	// APIEndpoint is a developer-only field for internal testing against autopush/staging GCNV environments.
	APIEndpoint string `json:"apiEndpoint,omitempty"`
	// WIPCredentialConfig is the workload identity pool credential configuration for GCNV API authentication
	WIPCredentialConfig *GCPWIPCredential `json:"wipCredentialConfig,omitempty"`
	VolumeCreateTimeout string            `json:"volumeCreateTimeout"`
	SDKTimeout          string            `json:"sdkTimeout"`
	MaxCacheAge         string            `json:"maxCacheAge"`

	RateLimitPerMinute string `json:"rateLimitPerMinute,omitempty"`

	// NAS-specific fields (embedded, promoted to top level)
	GCNVNASDriverConfig

	// SAN-specific fields (embedded, promoted to top level)
	GCNVSANDriverConfig

	// Common pool settings (top-level defaults)
	GCNVStorageDriverPool
	Storage []GCNVStorageDriverPool `json:"storage"`
}

// GCNVNASDriverConfig holds NAS-specific settings for the GCNV NAS driver.
// These fields are promoted to GCNVStorageDriverConfig via embedding.
type GCNVNASDriverConfig struct {
	NFSMountOptions string `json:"nfsMountOptions,omitempty"`
	NASType         string `json:"nasType,omitempty"`
}

// GCNVSANDriverConfig holds SAN-specific settings for the GCNV SAN driver.
// Note: FileSystemType and FormatOptions are in GCNVStorageDriverConfigDefaults.
// Potentially we will add more fields here in the future.
type GCNVSANDriverConfig struct {
}

// GCNVStorageDriverPool holds pool settings for GCNV drivers.
type GCNVStorageDriverPool struct {
	Labels              map[string]string   `json:"labels"`
	Region              string              `json:"region"`
	Zone                string              `json:"zone"`
	ServiceLevel        string              `json:"serviceLevel"`
	StoragePools        []string            `json:"storagePools"`
	Network             string              `json:"network"`
	SupportedTopologies []map[string]string `json:"supportedTopologies"`
	// Pool defaults
	GCNVStorageDriverConfigDefaults `json:"defaults"`
}

// GCNVStorageDriverConfigDefaults holds default settings for GCNV volumes.
type GCNVStorageDriverConfigDefaults struct {
	ExportRule                string `json:"exportRule,omitempty"`
	SnapshotDir               string `json:"snapshotDir,omitempty"`
	SnapshotReserve           string `json:"snapshotReserve,omitempty"`
	UnixPermissions           string `json:"unixPermissions,omitempty"`
	TieringPolicy             string `json:"tieringPolicy,omitempty"`
	TieringMinimumCoolingDays string `json:"tieringMinimumCoolingDays,omitempty"`
	FileSystemType            string `json:"fileSystemType,omitempty"`
	FormatOptions             string `json:"formatOptions,omitempty"`
	CommonStorageDriverConfigDefaults
}

// Implement stringer interface for the GCNVStorageDriverConfig driver
func (d GCNVStorageDriverConfig) String() string {
	return convert.ToStringRedacted(&d, []string{"ProjectNumber", "HostProjectNumber", "APIKey"}, nil)
}

// Implement GoStringer interface for the GCNVStorageDriverConfig driver
func (d GCNVStorageDriverConfig) GoString() string {
	return d.String()
}

func (d *GCNVStorageDriverConfig) Marshal() ([]byte, error) {
	SanitizeCommonStorageDriverConfig(d.CommonStorageDriverConfig)
	bytes, err := json.Marshal(d)
	if err != nil {
		return nil, fmt.Errorf("could not marshal GCNVStorageDriverConfig: %v", err)
	}
	return bytes, nil
}

// InjectSecrets function replaces sensitive fields in the config with the field values in the map
func (d *GCNVStorageDriverConfig) InjectSecrets(secretMap map[string]string) error {
	// NOTE: When the backend secrets are read in the CRD persistence layer they are converted to lower-case.

	var ok bool
	if d.APIKey.PrivateKey, ok = secretMap[strings.ToLower("Private_Key")]; !ok {
		return injectionError("Private_Key")
	}
	if d.APIKey.PrivateKeyID, ok = secretMap[strings.ToLower("Private_Key_ID")]; !ok {
		return injectionError("Private_Key_ID")
	}

	return nil
}

// ExtractSecrets function builds a map of any sensitive fields it contains (credentials, etc.),
// and returns the map.
func (d *GCNVStorageDriverConfig) ExtractSecrets() map[string]string {
	secretMap := make(map[string]string)

	secretMap["Private_Key"] = d.APIKey.PrivateKey
	secretMap["Private_Key_ID"] = d.APIKey.PrivateKeyID

	return secretMap
}

// ResetSecrets function removes sensitive fields it contains (credentials, etc.)
func (d *GCNVStorageDriverConfig) ResetSecrets() {
	d.APIKey.PrivateKey = ""
	d.APIKey.PrivateKeyID = ""
}

// HideSensitiveWithSecretName function replaces sensitive fields it contains (credentials, etc.),
// with secretName.
func (d *GCNVStorageDriverConfig) HideSensitiveWithSecretName(secretName string) {
	d.APIKey.PrivateKey = secretName
	d.APIKey.PrivateKeyID = secretName
}

// GetAndHideSensitive function builds a map of any sensitive fields it contains (credentials, etc.),
// replaces those fields with secretName and returns the map.
func (d *GCNVStorageDriverConfig) GetAndHideSensitive(secretName string) map[string]string {
	secretMap := d.ExtractSecrets()
	d.HideSensitiveWithSecretName(secretName)

	return secretMap
}

// CheckForCRDControllerForbiddenAttributes checks config for the keys forbidden by CRD controller and returns them
func (d GCNVStorageDriverConfig) CheckForCRDControllerForbiddenAttributes() []string {
	return checkMapContainsAttributes(d.ExtractSecrets())
}

func (d GCNVStorageDriverConfig) SpecOnlyValidation() error {
	if forbiddenList := d.CheckForCRDControllerForbiddenAttributes(); len(forbiddenList) > 0 {
		return fmt.Errorf("input contains forbidden attributes: %v", forbiddenList)
	}

	return nil
}

// GCNVStorageBackendPool is a non-overlapping section of a GCNV backend that may be used for provisioning storage.
type GCNVStorageBackendPool struct {
	ProjectNumber string `json:"projectNumber"`
	Location      string `json:"location"`
	StoragePool   string `json:"storagePool"`
}

type FakeStorageDriverConfig struct {
	*CommonStorageDriverConfig
	Protocol trident.Protocol `json:"protocol"`
	// Pools are the modeled physical pools.  At least one is required.
	Pools map[string]*fake.StoragePool `json:"pools"`
	// Volumes are the modeled backend volumes that exist when the driver starts.  Optional.
	Volumes      []fake.Volume           `json:"volumes"`
	InstanceName string                  `json:"instanceName"`
	Storage      []FakeStorageDriverPool `json:"storage"`
	Username     string                  `json:"username"`
	Password     string                  `json:"password"`
	// Dummy fields for unit tests
	VolumeAccess string `json:"volumeAccess"`
	SVM          string `json:"svm"`
	FakeStorageDriverPool
}

// Implement Stringer interface for the FakeStorageDriverConfig driver
func (d FakeStorageDriverConfig) String() string {
	return convert.ToStringRedacted(&d, []string{"Username", "Password"}, nil)
}

// Implement GoStringer interface for the FakeStorageDriverConfig driver
func (d FakeStorageDriverConfig) GoString() string {
	return d.String()
}

func (d *FakeStorageDriverConfig) Marshal() ([]byte, error) {
	SanitizeCommonStorageDriverConfig(d.CommonStorageDriverConfig)
	bytes, err := json.Marshal(d) //nolint:gosec // intentional driver config serialization
	if err != nil {
		return nil, fmt.Errorf("could not marshal FakeStorageDriverConfig: %v", err)
	}
	return bytes, nil
}

// InjectSecrets function replaces sensitive fields in the config with the field values in the map
func (d *FakeStorageDriverConfig) InjectSecrets(_ map[string]string) error {
	// Nothing to do

	return nil
}

// ExtractSecrets function builds a map of any sensitive fields it contains (credentials, etc.),
// and returns the the map.
func (d *FakeStorageDriverConfig) ExtractSecrets() map[string]string {
	secretMap := make(map[string]string)

	secretMap["Username"] = d.Username
	secretMap["Password"] = d.Password

	return secretMap
}

// RemoveSecrets function removes sensitive fields it contains (credentials, etc.)
func (d *FakeStorageDriverConfig) ResetSecrets() {
	d.Username = ""
	d.Password = ""
}

// HideSensitiveWithSecretName function replaces sensitive fields it contains (credentials, etc.),
// with secretName.
func (d *FakeStorageDriverConfig) HideSensitiveWithSecretName(secretName string) {
	d.Username = secretName
	d.Password = secretName
}

// GetAndHideSensitive function builds a map of any sensitive fields it contains (credentials, etc.),
// replaces those fields with secretName and returns the the map.
func (d *FakeStorageDriverConfig) GetAndHideSensitive(_ string) map[string]string {
	return map[string]string{}
}

// CheckForCRDControllerForbiddenAttributes checks config for the keys forbidden by CRD controller and returns them
func (d FakeStorageDriverConfig) CheckForCRDControllerForbiddenAttributes() []string {
	return checkMapContainsAttributes(d.ExtractSecrets())
}

func (d FakeStorageDriverConfig) SpecOnlyValidation() error {
	if forbiddenList := d.CheckForCRDControllerForbiddenAttributes(); len(forbiddenList) > 0 {
		return fmt.Errorf("input contains forbidden attributes: %v", forbiddenList)
	}

	if !d.HasCredentials() {
		return fmt.Errorf("input is missing the credentials field")
	}

	return nil
}

type FakeStorageDriverPool struct {
	Labels                          map[string]string   `json:"labels"`
	Region                          string              `json:"region"`
	Zone                            string              `json:"zone"`
	SupportedTopologies             []map[string]string `json:"supportedTopologies"`
	FakeStorageDriverConfigDefaults `json:"defaults"`
}

type FakeStorageDriverConfigDefaults struct {
	CommonStorageDriverConfigDefaults
}

type BackendIneligibleError struct {
	message                 string
	ineligiblePhysicalPools []string
}

func (e *BackendIneligibleError) Error() string { return e.message }
func (e *BackendIneligibleError) getIneligiblePhysicalPools() []string {
	return e.ineligiblePhysicalPools
}

func NewBackendIneligibleError(volumeName string, errors []error, ineligiblePhysicalPoolNames []string) error {
	messages := make([]string, 0)
	for _, err := range errors {
		messages = append(messages, err.Error())
	}

	return &BackendIneligibleError{
		message: fmt.Sprintf("backend cannot satisfy create request for volume %s: (%s)",
			volumeName, strings.Join(messages, "; ")),
		ineligiblePhysicalPools: ineligiblePhysicalPoolNames,
	}
}

func IsBackendIneligibleError(err error) bool {
	if err == nil {
		return false
	}
	_, ok := err.(*BackendIneligibleError)
	return ok
}

func GetIneligiblePhysicalPoolNames(err error) (error, []string) {
	if IsBackendIneligibleError(err) {
		return nil, err.(*BackendIneligibleError).getIneligiblePhysicalPools()
	}
	return fmt.Errorf("this method is applicable to BackendIneligibleError type only"), nil
}

type VolumeExistsError struct {
	message string
}

func (e *VolumeExistsError) Error() string { return e.message }

func NewVolumeExistsError(name string) error {
	return &VolumeExistsError{
		message: fmt.Sprintf("volume %s already exists", name),
	}
}

func IsVolumeExistsError(err error) bool {
	if err == nil {
		return false
	}
	_, ok := err.(*VolumeExistsError)
	return ok
}

func injectionError(fieldName string) error {
	return fmt.Errorf("%s field missing from backend secrets", fieldName)
}

// getCredentialNameAndType return secret name and type (if set) otherwise empty strings
func getCredentialNameAndType(credentials map[string]string) (string, string, error) {
	if len(credentials) == 0 {
		return "", "", nil
	}

	// Ensure Credentials does not contain any invalid key/value pair - this check ensures
	// we can expand this list in future without any risk
	credentialKeys := make([]string, 0, len(credentials))

	for k := range credentials {
		credentialKeys = append(credentialKeys, k)
	}

	allowedCredentialKeys := []string{KeyName, KeyType}

	var invalidKeys []string
	for _, key := range credentialKeys {
		if !collection.ContainsString(allowedCredentialKeys, key) {
			invalidKeys = append(invalidKeys, key)
		}
	}

	if len(invalidKeys) > 0 {
		return "", "", fmt.Errorf("credentials field contains invalid fields '%v' attribute", invalidKeys)
	}

	secretName, ok := credentials[KeyName]
	if !ok {
		return "", "", fmt.Errorf("credentials field is missing 'name' attribute")
	}

	secretStore, ok := credentials[KeyType]
	if !ok {
		// if type is missing default to K8s secret
		secretStore = string(CredentialStoreK8sSecret)
	}

	allowedCredentialTypes := []string{
		string(CredentialStoreK8sSecret),
		string(CredentialStoreAWSARN),
	}

	if !collection.ContainsString(allowedCredentialTypes, secretStore) {
		return "", "", fmt.Errorf("credentials field does not support type '%s'", secretStore)
	}

	return secretName, secretStore, nil
}

func checkMapContainsAttributes(forbiddenMap map[string]string) []string {
	var forbiddenList []string
	for key, value := range forbiddenMap {
		if value != "" {
			forbiddenList = append(forbiddenList, key)
		}
	}

	return forbiddenList
}
