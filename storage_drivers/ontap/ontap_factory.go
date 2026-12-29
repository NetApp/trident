// Copyright 2025 NetApp, Inc. All Rights Reserved.

package ontap

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/netapp/trident/config"
	. "github.com/netapp/trident/logging"
	"github.com/netapp/trident/storage"
	sa "github.com/netapp/trident/storage_attribute"
	drivers "github.com/netapp/trident/storage_drivers"
	"github.com/netapp/trident/storage_drivers/ontap/api"
	"github.com/netapp/trident/storage_drivers/ontap/awsapi"
)

const (
	FlagPersonality   = "personality"
	FlagDisaggregated = "disaggregated"
	FlagSANOptimized  = "sanOptimized"

	PersonalityUnified = "Unified"
	PersonalityASAr2   = "ASAr2"
	PersonalityAFX     = "AFX"
)

// GetStorageDriver uses a backend config to create an ONTAP API client and constructs the necessary storage driver.
func GetStorageDriver(
	ctx context.Context, configJSON string, commonConfig *drivers.CommonStorageDriverConfig,
	backendSecret map[string]string,
) (storage.Driver, error) {
	var storageDriver storage.Driver
	driverProtocol, err := GetDriverProtocol(commonConfig.StorageDriverName, configJSON)
	if err != nil {
		Logc(ctx).WithField("error", err).Error("Failed to get driver protocol.")
		return nil, err
	}

	// Parse the config
	ontapConfig, err := InitializeOntapConfig(ctx, config.CurrentDriverContext, configJSON, commonConfig, backendSecret)
	if err != nil {
		return nil, fmt.Errorf("error initializing %s driver: %v", commonConfig.StorageDriverName, err)
	}

	// GCNV ONTAP-mode is supported only with ontap-san and ontap-nas. Reject other driver types.
	if ontapConfig.GCNVConfig != nil &&
		ontapConfig.StorageDriverName != config.OntapSANStorageDriverName &&
		ontapConfig.StorageDriverName != config.OntapNASStorageDriverName {
		return nil, fmt.Errorf("GCNV ONTAP-mode (gcnv config) is only supported with driver %s or %s; got %s",
			config.OntapSANStorageDriverName, config.OntapNASStorageDriverName, ontapConfig.StorageDriverName)
	}

	// Initialize AWS API if applicable.
	// Unit tests mock the API layer, so we only use the real API interface if it doesn't already exist.
	AWSAPI, err := initializeAWSDriver(ctx, ontapConfig)
	if err != nil {
		return nil, fmt.Errorf("error initializing %s AWS driver; %v", commonConfig.StorageDriverName, err)
	}

	// Connect to ONTAP: use GCNV path when GCNVConfig is set, else normal LIF-based path.
	var API api.OntapAPI
	if ontapConfig.GCNVConfig != nil {
		var transport http.RoundTripper
		transport, err = initializeGCNVDriver(ctx, ontapConfig)
		if err != nil {
			return nil, fmt.Errorf("error initializing %s GCNV driver; %v", commonConfig.StorageDriverName, err)
		}
		API, err = InitializeOntapDriverForGCNV(ctx, ontapConfig, transport)
	} else {
		API, err = InitializeOntapDriver(ctx, ontapConfig)
	}
	if API == nil {
		Logc(ctx).WithError(err).Errorf("error initializing %s driver", commonConfig.StorageDriverName)
		storageDriver, err = getEmptyStorageDriver(commonConfig.StorageDriverName, driverProtocol)
		if err != nil {
			return nil, err
		}
		return storageDriver, nil
	}

	// Set up driver flags
	if ontapConfig.Flags == nil {
		ontapConfig.Flags = make(map[string]string)
	}
	ontapConfig.Flags[FlagPersonality] = PersonalityUnified
	ontapConfig.Flags[FlagDisaggregated] = strconv.FormatBool(API.IsDisaggregated())
	ontapConfig.Flags[FlagSANOptimized] = strconv.FormatBool(API.IsSANOptimized())

	switch ontapConfig.StorageDriverName {

	case config.OntapNASStorageDriverName:
		if !API.IsSANOptimized() && API.IsDisaggregated() {
			// Setup personality to be used by ASUP
			ontapConfig.Flags[FlagPersonality] = PersonalityAFX
		}
		storageDriver = &NASStorageDriver{API: API, AWSAPI: AWSAPI, Config: *ontapConfig}
	case config.OntapNASFlexGroupStorageDriverName:
		storageDriver = &NASFlexGroupStorageDriver{API: API, AWSAPI: AWSAPI, Config: *ontapConfig}
	case config.OntapNASQtreeStorageDriverName:
		storageDriver = &NASQtreeStorageDriver{API: API, AWSAPI: AWSAPI, Config: *ontapConfig}
	case config.OntapSANEconomyStorageDriverName:
		if driverProtocol == sa.NVMe {
			if API.IsSANOptimized() && API.IsDisaggregated() {
				return nil, fmt.Errorf("driver %s with SAN protocol %s is not supported on ASA r2",
					ontapConfig.StorageDriverName, driverProtocol)
			}
			storageDriver = &NVMeEconomyStorageDriver{API: API, AWSAPI: AWSAPI, Config: *ontapConfig}
		} else {
			storageDriver = &SANEconomyStorageDriver{API: API, AWSAPI: AWSAPI, Config: *ontapConfig}
		}

	// ontap-san uses additional system details to choose the needed driver
	case config.OntapSANStorageDriverName:
		if storageDriver, err = getSANStorageDriverBasedOnPersonality(
			API.IsSANOptimized(), API.IsDisaggregated(),
			driverProtocol, ontapConfig,
			API, AWSAPI); err != nil {
			return nil, fmt.Errorf("error initializing %s driver: %v", ontapConfig.StorageDriverName, err)
		}

	default:
		return nil, fmt.Errorf("unsupported ONTAP driver type %s", ontapConfig.StorageDriverName)
	}

	Logc(ctx).WithFields(LogFields{
		"disaggregated":  API.IsDisaggregated(),
		"sanOptimized":   API.IsSANOptimized(),
		"driverProtocol": driverProtocol,
	}).Infof("ONTAP factory creating %T backend.", storageDriver)

	return storageDriver, nil
}

func getSANStorageDriverBasedOnPersonality(
	sanOptimized, disaggregated bool,
	driverProtocol string, ontapConfig *drivers.OntapStorageDriverConfig,
	api api.OntapAPI, awsapi awsapi.AWSAPI,
) (storage.Driver, error) {
	isASAr2 := false
	if sanOptimized && disaggregated {
		// Setup personality to be used by ASUP
		ontapConfig.Flags[FlagPersonality] = PersonalityASAr2
		isASAr2 = true
	}

	// GCNV ONTAP-mode supports only unified (non-ASAr2) iSCSI SAN. ASAr2 uses a different backend path.
	if ontapConfig.GCNVConfig != nil {
		if isASAr2 {
			return nil, fmt.Errorf("GCNV ONTAP-mode is only supported with unified ontap-san; ASA r2 is not supported")
		}
		if driverProtocol != sa.ISCSI {
			return nil, fmt.Errorf(
				"GCNV ONTAP-mode is only supported with unified ontap-san using iSCSI; SAN protocol %s is not supported",
				driverProtocol,
			)
		}
	}

	switch driverProtocol {
	case sa.ISCSI:
		if isASAr2 {
			// ASAr2 iSCSI SAN driver
			return &ASAStorageDriver{API: api, Config: *ontapConfig}, nil
		} else {
			// Unified iSCSI SAN driver (and the only SAN personality supported with GCNV ONTAP-mode)
			return &SANStorageDriver{API: api, AWSAPI: awsapi, Config: *ontapConfig}, nil
		}
	case sa.NVMe:
		if isASAr2 {
			// ASAr2 NVMe SAN driver
			return &ASANVMeStorageDriver{API: api, Config: *ontapConfig}, nil
		} else {
			// Unified NVMe SAN driver
			return &NVMeStorageDriver{API: api, AWSAPI: awsapi, Config: *ontapConfig}, nil
		}
	case sa.FCP:
		if isASAr2 {
			// ASAr2 FCP SAN driver
			return &ASAStorageDriver{API: api, Config: *ontapConfig}, nil
		} else {
			return &SANStorageDriver{API: api, AWSAPI: awsapi, Config: *ontapConfig}, nil
		}
	default:
		return nil, fmt.Errorf("unsupported SAN protocol %s", driverProtocol)
	}
}

func getEmptyStorageDriver(driverName, driverProtocol string) (storage.Driver, error) {
	var storageDriver storage.Driver

	// Pre-driver initialization setup
	switch driverName {
	case config.OntapNASStorageDriverName:
		storageDriver = &NASStorageDriver{}
	case config.OntapNASFlexGroupStorageDriverName:
		storageDriver = &NASFlexGroupStorageDriver{}
	case config.OntapNASQtreeStorageDriverName:
		storageDriver = &NASQtreeStorageDriver{}
	case config.OntapSANStorageDriverName:
		if driverProtocol == sa.ISCSI || driverProtocol == sa.FCP {
			storageDriver = &SANStorageDriver{}
		} else {
			storageDriver = &NVMeStorageDriver{}
		}
	case config.OntapSANEconomyStorageDriverName:
		if driverProtocol == sa.NVMe {
			storageDriver = &NVMeEconomyStorageDriver{}
		} else {
			storageDriver = &SANEconomyStorageDriver{}
		}
	default:
		return nil, fmt.Errorf("unknown storage driver: %v", driverName)
	}

	return storageDriver, nil
}

// GetDriverProtocol returns the protocol type for SAN Drivers using the backend config.
// This function can be extended for NAS drivers if required.
func GetDriverProtocol(driverName, configJSON string) (string, error) {
	cfg := drivers.OntapStorageDriverConfig{}
	if err := json.Unmarshal([]byte(configJSON), &cfg); err != nil {
		return "", fmt.Errorf("failed to get config values: %v", err)
	}

	if driverName == config.OntapSANStorageDriverName || driverName == config.OntapSANEconomyStorageDriverName {
		SANType := strings.ToLower(cfg.SANType)
		switch SANType {
		case sa.ISCSI, sa.NVMe:
			return SANType, nil
		case sa.FCP:
			if driverName == config.OntapSANEconomyStorageDriverName {
				return "", fmt.Errorf("SAN protocol %s is not supported by driver %s", SANType, driverName)
			}
			return SANType, nil
		case "":
			// Old iSCSI backends will have no value for SANType
			return sa.ISCSI, nil
		default:
			return "", fmt.Errorf("unsupported SAN protocol %s", SANType)
		}
	}

	return "", nil
}
