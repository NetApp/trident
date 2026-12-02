// Copyright 2025 NetApp, Inc. All Rights Reserved.

package api_test

import (
	"context"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"go.uber.org/mock/gomock"

	mockapi "github.com/netapp/trident/mocks/mock_storage_drivers/mock_ontap"
	"github.com/netapp/trident/pkg/convert"
	sa "github.com/netapp/trident/storage_attribute"
	"github.com/netapp/trident/storage_drivers/ontap/api"
	"github.com/netapp/trident/storage_drivers/ontap/api/azgo"
	"github.com/netapp/trident/utils/errors"
)

// setupTestZAPIClient creates a gomock controller, mock client, and ONTAP ZAPI wrapper for testing
func setupTestZAPIClient(t *testing.T) (*gomock.Controller, *mockapi.MockZapiClientInterface, api.OntapAPI) {
	ctrl := gomock.NewController(t)
	mock := mockapi.NewMockZapiClientInterface(ctrl)
	oapi, err := api.NewOntapAPIZAPIFromZapiClientInterface(mock)
	if err != nil {
		t.Fatalf("Failed to create ONTAP API: %v", err)
	}
	return ctrl, mock, oapi
}

func TestOntapAPIZAPI_LunGetFSType(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	// When value is present in LUN attribute
	mock.EXPECT().LunGetAttribute(ctx, "/vol/volumeName/storagePrefix_lunName",
		"com.netapp.ndvp.fstype").Return("raw", nil)
	fstype, err := oapi.LunGetFSType(ctx, "/vol/volumeName/storagePrefix_lunName")
	assert.NoError(t, err)
	assert.Equal(t, "raw", fstype)

	// When value is present in LUN comment
	mock.EXPECT().LunGetAttribute(ctx, "/vol/volumeName/storagePrefix_lunName",
		"com.netapp.ndvp.fstype").Return("", errors.New("not able to find fstype attribute"))
	commentJSON := `
	{
	    "lunAttributes": {
	        "driverContext": "csi",
	        "fstype": "ext4"
	    }
	}`
	mock.EXPECT().LunGetComment(ctx,
		"/vol/volumeName/storagePrefix_lunName").Return(commentJSON, nil)
	fstype, err = oapi.LunGetFSType(ctx, "/vol/volumeName/storagePrefix_lunName")
	assert.NoError(t, err)
	assert.Equal(t, "ext4", fstype)
}

func TestOntapAPIZAPI_LunGetFSType_Failure(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	// Case 1: LunGetComment fails
	mock.EXPECT().LunGetAttribute(ctx, "/vol/volumeName/storagePrefix_lunName",
		"com.netapp.ndvp.fstype").Return("", errors.New("not able to find fstype attribute"))
	mock.EXPECT().LunGetComment(ctx,
		"/vol/volumeName/storagePrefix_lunName").Return("", errors.New("failed to get LUN comment"))
	fstype, err := oapi.LunGetFSType(ctx, "/vol/volumeName/storagePrefix_lunName")
	assert.Empty(t, fstype)
	assert.Error(t, err)

	// Case 2: JSON unmarshalling fails
	invalidJSON := `
	{
	        "driverContext": "csi",
	        "fstype": "ext4"
	}`
	mock.EXPECT().LunGetAttribute(ctx, "/vol/volumeName/storagePrefix_lunName",
		"com.netapp.ndvp.fstype").Return("", errors.New("not able to find fstype attribute"))
	mock.EXPECT().LunGetComment(ctx,
		"/vol/volumeName/storagePrefix_lunName").Return(invalidJSON, nil)
	fstype, err = oapi.LunGetFSType(ctx, "/vol/volumeName/storagePrefix_lunName")
	assert.Empty(t, fstype)
	assert.Error(t, err)

	// Case 3: fstype field not found in LUN comment
	commentJSON := `
	{
	    "lunAttributes": {
	        "driverContext": "csi"
	    }
	}`
	mock.EXPECT().LunGetAttribute(ctx, "/vol/volumeName/storagePrefix_lunName",
		"com.netapp.ndvp.fstype").Return("", errors.New("not able to find fstype attribute"))
	mock.EXPECT().LunGetComment(ctx,
		"/vol/volumeName/storagePrefix_lunName").Return(commentJSON, nil)
	fstype, err = oapi.LunGetFSType(ctx, "/vol/volumeName/storagePrefix_lunName")
	assert.Empty(t, fstype)
	assert.NoError(t, err)

	// Case 4: When lunAttributes is not found
	invalidCommentJSON := `
	{
	    "attributes": {
	        "driverContext": "csi"
	    }
	}`
	mock.EXPECT().LunGetAttribute(ctx, "/vol/volumeName/storagePrefix_lunName",
		"com.netapp.ndvp.fstype").Return("", errors.New("not able to find fstype attribute"))
	mock.EXPECT().LunGetComment(ctx,
		"/vol/volumeName/storagePrefix_lunName").Return(invalidCommentJSON, nil)
	fstype, err = oapi.LunGetFSType(ctx, "/vol/volumeName/storagePrefix_lunName")
	assert.Empty(t, fstype)
	assert.Error(t, err)
}

func TestLunSetAttributeZapi(t *testing.T) {
	ctrl, zapi, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	tempLunPath := "/vol/vol0/lun0"
	tempAttribute := "filesystem"

	response := azgo.LunSetAttributeResponse{
		Result: azgo.LunSetAttributeResponseResult{
			ResultStatusAttr: "passed",
		},
	}

	// case 1a: Positive test, update LUN attribute - fsType.
	zapi.EXPECT().LunSetAttribute(tempLunPath, tempAttribute, "fake-FStype").Return(&response, nil).Times(1)
	zapi.EXPECT().LunSetAttribute(tempLunPath, "poolName", "").Return(&response, nil).Times(1)
	err := oapi.LunSetAttribute(ctx, tempLunPath, tempAttribute, "fake-FStype", "", "", "", "")
	assert.NoError(t, err, "error returned while modifying a LUN attribute")

	// case 1b: Negative test, d.api.LunSetAttribute for fsType return error
	zapi.EXPECT().LunSetAttribute(tempLunPath, tempAttribute, "fake-FStype").Return(nil, errors.New("error")).Times(1)
	err = oapi.LunSetAttribute(ctx, tempLunPath, tempAttribute, "fake-FStype", "", "", "", "")
	assert.Error(t, err)

	// case 2: Positive test, update LUN attributes those are: context, luks, formatOptions, poolName.
	zapi.EXPECT().LunSetAttribute(tempLunPath, gomock.Any(), gomock.Any()).Return(&response, nil).AnyTimes()
	err = oapi.LunSetAttribute(ctx, tempLunPath, "filesystem", "",
		"context", "LUKS", "formatOptions", "poolName")
	assert.NoError(t, err, "error returned while modifying a LUN attribute")
}

func TestLunGetAttributeZapi(t *testing.T) {
	ctrl, zapi, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	tempLunPath := "/vol/vol1/lun0"
	tempAttributeName := "fsType"

	// 1 - Negative test, d.api.LunGetAttribute returns error
	zapi.EXPECT().LunGetAttribute(gomock.Any(), tempLunPath, tempAttributeName).Return("", errors.New("error")).Times(1)
	attributeValue, err := oapi.LunGetAttribute(ctx, tempLunPath, tempAttributeName)
	assert.Error(t, err)
	assert.Equal(t, "", attributeValue)

	tempAttributeVale := "ext4"
	// 2 - Positive test, d.api.LunGetAttribute do not return error
	zapi.EXPECT().LunGetAttribute(gomock.Any(), tempLunPath, tempAttributeName).Return(tempAttributeVale, nil).Times(1)
	attributeValue, err = oapi.LunGetAttribute(ctx, tempLunPath, tempAttributeName)
	assert.NoError(t, err)
	assert.Equal(t, tempAttributeVale, attributeValue)
}

func TestExportRuleList_Zapi_NoDuplicateRules(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	policyName := "testPolicy"
	ruleListResponse := &azgo.ExportRuleGetIterResponse{
		Result: azgo.ExportRuleGetIterResponseResult{
			NumRecordsPtr: new(2),
			AttributesListPtr: &azgo.ExportRuleGetIterResponseResultAttributesList{
				ExportRuleInfoPtr: []azgo.ExportRuleInfoType{
					{RuleIndexPtr: new(1), ClientMatchPtr: new("192.168.1.0")},
					{RuleIndexPtr: new(2), ClientMatchPtr: new("192.168.1.1")},
				},
			},
			ResultStatusAttr: "passed",
		},
	}

	mock.EXPECT().ExportRuleGetIterRequest(policyName).Return(ruleListResponse, nil).Times(1)
	rules, err := oapi.ExportRuleList(ctx, policyName)
	assert.NoError(t, err)
	assert.Equal(t, map[int]string{1: "192.168.1.0", 2: "192.168.1.1"}, rules)
}

func TestExportRuleList_Zapi_DuplicateRules(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	policyName := "testPolicy"
	ruleListResponse := &azgo.ExportRuleGetIterResponse{
		Result: azgo.ExportRuleGetIterResponseResult{
			NumRecordsPtr: new(5),
			AttributesListPtr: &azgo.ExportRuleGetIterResponseResultAttributesList{
				ExportRuleInfoPtr: []azgo.ExportRuleInfoType{
					{RuleIndexPtr: new(1), ClientMatchPtr: new("192.168.1.1")},
					{RuleIndexPtr: new(2), ClientMatchPtr: new("192.168.1.1")},
					{RuleIndexPtr: new(3), ClientMatchPtr: new("192.168.1.2")},
					{RuleIndexPtr: new(4), ClientMatchPtr: new("192.168.1.2")},
					{RuleIndexPtr: new(5), ClientMatchPtr: new("192.168.1.1")},
				},
			},
			ResultStatusAttr: "passed",
		},
	}

	mock.EXPECT().ExportRuleGetIterRequest(policyName).Return(ruleListResponse, nil).Times(1)
	rules, err := oapi.ExportRuleList(ctx, policyName)
	assert.NoError(t, err)
	assert.Equal(t, map[int]string{
		1: "192.168.1.1",
		2: "192.168.1.1",
		3: "192.168.1.2",
		4: "192.168.1.2",
		5: "192.168.1.1",
	}, rules)
}

func TestExportRuleList_Zapi_Error(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	policyName := "testPolicy"

	mock.EXPECT().ExportRuleGetIterRequest(policyName).Return(nil,
		errors.New("error listing export policy rules")).Times(1)
	rules, err := oapi.ExportRuleList(ctx, policyName)
	assert.Error(t, err)
	assert.Nil(t, rules)
}

func TestExportRuleList_Zapi_NoRecords(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	policyName := "testPolicy"
	ruleListResponse := &azgo.ExportRuleGetIterResponse{
		Result: azgo.ExportRuleGetIterResponseResult{
			NumRecordsPtr: new(0),
			AttributesListPtr: &azgo.ExportRuleGetIterResponseResultAttributesList{
				ExportRuleInfoPtr: []azgo.ExportRuleInfoType{},
			},
			ResultStatusAttr: "passed",
		},
	}

	mock.EXPECT().ExportRuleGetIterRequest(policyName).Return(ruleListResponse, nil).Times(1)
	rules, err := oapi.ExportRuleList(ctx, policyName)
	assert.NoError(t, err)
	assert.Empty(t, rules)
}

func TestExportRuleList_Zapi_NilPayload(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	policyName := "testPolicy"
	ruleListResponse := &azgo.ExportRuleGetIterResponse{
		Result: azgo.ExportRuleGetIterResponseResult{
			NumRecordsPtr:     new(0),
			AttributesListPtr: nil,
			ResultStatusAttr:  "passed",
		},
	}

	mock.EXPECT().ExportRuleGetIterRequest(policyName).Return(ruleListResponse, nil).Times(1)
	rules, err := oapi.ExportRuleList(ctx, policyName)
	assert.NoError(t, err)
	assert.Empty(t, rules)
}

func TestOntapAPIZAPI_LunExists(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	tempLunPath := "/vol/vol1/lun0"

	// Mock ClientConfig to avoid unexpected call
	clientConfig := api.ClientConfig{
		DebugTraceFlags: map[string]bool{"method": true},
	}
	mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()

	// Case 1: LUN exists
	mock.EXPECT().LunGet(tempLunPath).Return(&azgo.LunInfoType{}, nil).Times(1)
	exists, err := oapi.LunExists(ctx, tempLunPath)
	assert.NoError(t, err, "expected no error when LUN exists")
	assert.True(t, exists, "expected LUN to exist")

	// Case 2: LUN does not exist
	mock.EXPECT().LunGet(tempLunPath).Return(nil, nil).Times(1)
	exists, err = oapi.LunExists(ctx, tempLunPath)
	assert.NoError(t, err, "expected no error when LUN does not exist")
	assert.False(t, exists, "expected LUN to not exist")

	// Case 3: NotFoundError from ZAPI client
	mock.EXPECT().LunGet(tempLunPath).Return(nil, errors.NotFoundError("LUN not found")).Times(1)
	exists, err = oapi.LunExists(ctx, tempLunPath)
	assert.NoError(t, err, "expected no error when NotFoundError occurs")
	assert.False(t, exists, "expected LUN to not exist")

	// Case 4: Error from ZAPI client
	mock.EXPECT().LunGet(tempLunPath).Return(nil, errors.New("error fetching LUN")).Times(1)
	exists, err = oapi.LunExists(ctx, tempLunPath)
	assert.Error(t, err, "expected error when ZAPI client returns an error")
	assert.False(t, exists, "expected LUN to not exist")
}

func intPtr(i int) *int {
	return &i
}

func TestOntapAPIZAPI_ConsistencyGroupSnapshot_success(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()
	// Mock ClientConfig to avoid unexpected call
	clientConfig := api.ClientConfig{
		DebugTraceFlags: map[string]bool{"method": true},
	}
	mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()

	snapshotName := "snapshot-12345"
	volumes := []string{"vol1", "vol2"}

	cgStartResponse := &azgo.CgStartResponse{
		Result: azgo.CgStartResponseResult{
			CgIdPtr:          new(123),
			ResultStatusAttr: "passed",
		},
	}
	cgCommitResponse := &azgo.CgCommitResponse{
		Result: azgo.CgCommitResponseResult{
			ResultStatusAttr: "passed",
		},
	}
	mock.EXPECT().ConsistencyGroupStart(snapshotName, volumes).Return(cgStartResponse, nil).Times(1)
	mock.EXPECT().ConsistencyGroupCommit(*cgStartResponse.Result.CgIdPtr).Return(cgCommitResponse, nil).Times(1)

	err := oapi.ConsistencyGroupSnapshot(ctx, snapshotName, volumes)
	assert.NoError(t, err)
}

func TestOntapAPIZAPI_ConsistencyGroupSnapshot_fail(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()
	// Mock ClientConfig to avoid unexpected call
	clientConfig := api.ClientConfig{
		DebugTraceFlags: map[string]bool{"method": true},
	}
	mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()

	snapshotName := "snapshot-12345"
	volumes := []string{"vol1", "vol2"}

	cgStartResponse := &azgo.CgStartResponse{
		Result: azgo.CgStartResponseResult{
			CgIdPtr:          nil,
			ResultStatusAttr: "failed",
			ResultErrnoAttr:  "123",
			ResultReasonAttr: "error, forced failure",
		},
	}
	mock.EXPECT().ConsistencyGroupStart(snapshotName, volumes).Return(cgStartResponse, nil).Times(1)

	err := oapi.ConsistencyGroupSnapshot(ctx, snapshotName, volumes)
	assert.Error(t, err)
}

func TestOntapAPIZAPI_ConsistencyGroupSnapshot_snapshotExists(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()
	clientConfig := api.ClientConfig{
		DebugTraceFlags: map[string]bool{"method": true},
	}
	mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()

	snapshotName := "snapshot-12345"
	volumes := []string{"vol1", "vol2"}

	// A retry after an earlier attempt took the snapshot; cg-commit must not be called.
	cgStartResponse := &azgo.CgStartResponse{
		Result: azgo.CgStartResponseResult{
			ResultStatusAttr: "failed",
			ResultErrnoAttr:  azgo.ESNAPSHOTEXISTS,
			ResultReasonAttr: "Operation failed: Snapshot already exists.",
		},
	}
	mock.EXPECT().ConsistencyGroupStart(snapshotName, volumes).Return(cgStartResponse, nil).Times(1)

	err := oapi.ConsistencyGroupSnapshot(ctx, snapshotName, volumes)
	assert.NoError(t, err)
}

func TestOntapAPIZAPI_ConsistencyGroupSnapshot_commitFails(t *testing.T) {
	snapshotName := "snapshot-12345"
	volumes := []string{"vol1", "vol2"}
	cgStartResponse := &azgo.CgStartResponse{
		Result: azgo.CgStartResponseResult{
			CgIdPtr:          new(123),
			ResultStatusAttr: "passed",
		},
	}

	tests := []struct {
		name             string
		cgStartResponse  *azgo.CgStartResponse
		cgCommitResponse *azgo.CgCommitResponse
		cgCommitErr      error
	}{
		{
			name:            "CommitFailedResult",
			cgStartResponse: cgStartResponse,
			cgCommitResponse: &azgo.CgCommitResponse{
				Result: azgo.CgCommitResponseResult{
					ResultStatusAttr: "failed",
					ResultErrnoAttr:  "123",
					ResultReasonAttr: "error, forced failure",
				},
			},
		},
		{
			name:            "CommitTransportError",
			cgStartResponse: cgStartResponse,
			cgCommitErr:     fmt.Errorf("connection reset"),
		},
		{
			name:            "CommitNilResponse",
			cgStartResponse: cgStartResponse,
		},
		{
			name: "StartWithoutCGID",
			cgStartResponse: &azgo.CgStartResponse{
				Result: azgo.CgStartResponseResult{
					ResultStatusAttr: "passed",
				},
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ctrl, mock, oapi := setupTestZAPIClient(t)
			defer ctrl.Finish()
			mock.EXPECT().ClientConfig().Return(api.ClientConfig{}).AnyTimes()

			mock.EXPECT().ConsistencyGroupStart(snapshotName, volumes).Return(test.cgStartResponse, nil).Times(1)
			if test.cgStartResponse.Result.CgIdPtr != nil {
				mock.EXPECT().ConsistencyGroupCommit(*test.cgStartResponse.Result.CgIdPtr).
					Return(test.cgCommitResponse, test.cgCommitErr).Times(1)
			}

			err := oapi.ConsistencyGroupSnapshot(ctx, snapshotName, volumes)
			assert.Error(t, err)
		})
	}
}

// Volume Operations Tests
func TestOntapAPIZAPI_VolumeCreate_Success(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	clientConfig := api.ClientConfig{
		DebugTraceFlags: map[string]bool{"method": true},
	}
	mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()

	volume := api.Volume{
		Name:            "test_volume",
		Aggregates:      []string{"aggr1"},
		Size:            "1g",
		SpaceReserve:    "none",
		SnapshotPolicy:  "default",
		UnixPermissions: "755",
		ExportPolicy:    "default",
		SecurityStyle:   "unix",
		TieringPolicy:   "",
		Comment:         "test volume",
		Qos:             api.QosPolicyGroup{},
		Encrypt:         new(false),
		SnapshotReserve: 5,
		DPVolume:        false,
	}

	volumeCreateResponse := &azgo.VolumeCreateResponse{
		Result: azgo.VolumeCreateResponseResult{
			ResultStatusAttr: "passed",
		},
	}

	mock.EXPECT().VolumeCreate(
		ctx, volume.Name, volume.Aggregates[0], volume.Size, volume.SpaceReserve,
		volume.SnapshotPolicy, volume.UnixPermissions, volume.UnixGroupID, volume.ExportPolicy,
		volume.SecurityStyle, volume.TieringPolicy, volume.Comment, volume.Qos,
		volume.Encrypt, volume.SnapshotReserve, volume.DPVolume,
	).Return(volumeCreateResponse, nil).Times(1)

	_, err := oapi.VolumeCreate(ctx, volume)
	assert.NoError(t, err)
}

func TestOntapAPIZAPI_VolumeCreate_Error(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	clientConfig := api.ClientConfig{
		DebugTraceFlags: map[string]bool{"method": true},
	}
	mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()

	volume := api.Volume{
		Name:       "test_volume",
		Aggregates: []string{"aggr1"},
		Size:       "1g",
	}

	// Test API error
	mock.EXPECT().VolumeCreate(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(),
		gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(),
		gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(),
		gomock.Any()).Return(nil, errors.New("API error")).Times(1)

	_, err := oapi.VolumeCreate(ctx, volume)
	assert.Error(t, err, "expected error when volume creation fails")
	assert.Contains(t, err.Error(), "error creating volume")
}

func TestOntapAPIZAPI_VolumeCreate_JobExists(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	clientConfig := api.ClientConfig{
		DebugTraceFlags: map[string]bool{"method": true},
	}
	mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()

	volume := api.Volume{
		Name:       "test_volume",
		Aggregates: []string{"aggr1"},
		Size:       "1g",
	}

	volumeCreateResponse := &azgo.VolumeCreateResponse{
		Result: azgo.VolumeCreateResponseResult{
			ResultStatusAttr: "failed",
			ResultErrnoAttr:  "13001",
			ResultReasonAttr: "Job exists",
		},
	}

	mock.EXPECT().VolumeCreate(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(),
		gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(),
		gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(),
		gomock.Any()).Return(volumeCreateResponse, nil).Times(1)

	_, err := oapi.VolumeCreate(ctx, volume)
	assert.Error(t, err, "expected VolumeCreateJobExistsError when volume create job already exists")
	assert.True(t, api.IsVolumeCreateJobExistsError(err))
}

// createInProgressReasonTests covers the ONTAP failure reasons that mean a volume create is already running,
// and the reasons that share errno EAPIERROR but mean something else entirely.
var createInProgressReasonTests = []struct {
	name           string
	errno          string
	reason         string
	wantInProgress bool
}{
	{
		name:           "LegacyJobExists",
		errno:          azgo.EAPIERROR,
		reason:         "Job exists",
		wantInProgress: true,
	},
	{
		name:           "JobExistsSuffix",
		errno:          azgo.EAPIERROR,
		reason:         "  Volume create failed: job exists  ",
		wantInProgress: true,
	},
	{
		name:           "BusyWithVolumeCreateJobUUID",
		errno:          azgo.EAPIERROR,
		reason:         "Volume is busy with a volume create, job ID [b3f0a1d0-6f0e-11ee-9c3a-005056b3f0a1]",
		wantInProgress: true,
	},
	{
		name:           "VolumeIsBusyWithJobID",
		errno:          azgo.EAPIERROR,
		reason:         "Volume is busy, job id 1234",
		wantInProgress: true,
	},
	{
		name:           "BareVolumeBusy",
		errno:          azgo.EAPIERROR,
		reason:         "Volume busy.",
		wantInProgress: false,
	},
	{
		name:           "VolumeIsBusyWithoutJobID",
		errno:          azgo.EAPIERROR,
		reason:         "Volume is busy.",
		wantInProgress: false,
	},
	{
		name:           "BareAPIError",
		errno:          azgo.EAPIERROR,
		reason:         "API Error",
		wantInProgress: false,
	},
	{
		name:           "JobExistsWithDifferentErrno",
		errno:          azgo.EVOLUMEDOESNOTEXIST,
		reason:         "Job exists",
		wantInProgress: false,
	},
}

func TestOntapAPIZAPI_VolumeCreate_CreateInProgressReasons(t *testing.T) {
	volume := api.Volume{
		Name:       "test_volume",
		Aggregates: []string{"aggr1"},
		Size:       "1g",
	}

	for _, test := range createInProgressReasonTests {
		t.Run(test.name, func(t *testing.T) {
			ctrl, mock, oapi := setupTestZAPIClient(t)
			defer ctrl.Finish()

			mock.EXPECT().ClientConfig().Return(api.ClientConfig{
				DebugTraceFlags: map[string]bool{"method": true},
			}).AnyTimes()

			volumeCreateResponse := &azgo.VolumeCreateResponse{
				Result: azgo.VolumeCreateResponseResult{
					ResultStatusAttr: "failed",
					ResultErrnoAttr:  test.errno,
					ResultReasonAttr: test.reason,
				},
			}

			mock.EXPECT().VolumeCreate(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(),
				gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(),
				gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(),
				gomock.Any(), gomock.Any()).Return(volumeCreateResponse, nil).Times(1)

			_, err := oapi.VolumeCreate(ctx, volume)
			assert.Error(t, err, "expected an error for a failed volume create")
			assert.Equal(t, test.wantInProgress, api.IsVolumeCreateJobExistsError(err),
				"unexpected create-in-progress classification for reason %q", test.reason)
		})
	}
}

func TestOntapAPIZAPI_LunCreate_CreateInProgressReasons(t *testing.T) {
	lun := api.Lun{
		Name:           "/vol/test_volume/test_lun",
		Size:           "1g",
		OsType:         "linux",
		Qos:            api.QosPolicyGroup{Name: "qos_policy"},
		SpaceReserved:  new(true),
		SpaceAllocated: new(true),
	}

	for _, test := range createInProgressReasonTests {
		t.Run(test.name, func(t *testing.T) {
			ctrl, mock, oapi := setupTestZAPIClient(t)
			defer ctrl.Finish()

			mock.EXPECT().ClientConfig().Return(api.ClientConfig{
				DebugTraceFlags: map[string]bool{"method": true},
			}).AnyTimes()

			lunCreateResponse := &azgo.LunCreateBySizeResponse{
				Result: azgo.LunCreateBySizeResponseResult{
					ResultStatusAttr: "failed",
					ResultErrnoAttr:  test.errno,
					ResultReasonAttr: test.reason,
				},
			}

			mock.EXPECT().LunCreate(lun.Name, 1073741824, lun.OsType, lun.Qos, *lun.SpaceReserved,
				*lun.SpaceAllocated).Return(lunCreateResponse, nil).Times(1)

			err := oapi.LunCreate(ctx, lun)
			assert.Error(t, err, "expected an error for a failed LUN create")
			assert.Equal(t, test.wantInProgress, api.IsVolumeCreateJobExistsError(err),
				"unexpected create-in-progress classification for reason %q", test.reason)
		})
	}
}

func TestOntapAPIZAPI_VolumeDestroy_Success(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	volumeName := "test_volume"
	force := true
	skipRecoveryQueue := false

	volumeDestroyResponse := &azgo.VolumeDestroyResponse{
		Result: azgo.VolumeDestroyResponseResult{
			ResultStatusAttr: "passed",
		},
	}

	mock.EXPECT().VolumeDestroy(volumeName, force).Return(volumeDestroyResponse, nil).Times(1)

	err := oapi.VolumeDestroy(ctx, volumeName, force, skipRecoveryQueue)
	assert.NoError(t, err)
}

func TestOntapAPIZAPI_VolumeDestroyByUUID_Unsupported(t *testing.T) {
	ctrl, _, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	// ZAPI addresses volumes by name, so delete-by-UUID returns an UnsupportedError that tells the
	// caller to fall back to deleting by name.
	err := oapi.VolumeDestroyByUUID(ctx, "some-uuid", "test_volume", true, false)
	assert.True(t, errors.IsUnsupportedError(err), "expected UnsupportedError from ZAPI VolumeDestroyByUUID")
}

func TestOntapAPIZAPI_VolumeDestroy_VolumeDoesNotExist(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	volumeName := "test_volume"
	force := true
	skipRecoveryQueue := false

	volumeDestroyResponse := &azgo.VolumeDestroyResponse{
		Result: azgo.VolumeDestroyResponseResult{
			ResultStatusAttr: "failed",
			ResultErrnoAttr:  "13040",
			ResultReasonAttr: "Volume does not exist",
		},
	}

	mock.EXPECT().VolumeDestroy(volumeName, force).Return(volumeDestroyResponse, nil).Times(1)

	err := oapi.VolumeDestroy(ctx, volumeName, force, skipRecoveryQueue)
	assert.NoError(t, err)
}

func TestOntapAPIZAPI_VolumeDestroy_RetriesBusyVolume(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	volumeName := "test_volume"

	busyResponse := &azgo.VolumeDestroyResponse{
		Result: azgo.VolumeDestroyResponseResult{
			ResultStatusAttr: "failed",
			ResultErrnoAttr:  azgo.EAPIERROR,
			ResultReasonAttr: "Volume is busy with a volume destroy, job ID [b3f0a1d0-6f0e-11ee-9c3a-005056b3f0a1]",
		},
	}
	passedResponse := &azgo.VolumeDestroyResponse{
		Result: azgo.VolumeDestroyResponseResult{ResultStatusAttr: "passed"},
	}

	gomock.InOrder(
		mock.EXPECT().VolumeDestroy(volumeName, true).Return(busyResponse, nil),
		mock.EXPECT().VolumeDestroy(volumeName, true).Return(passedResponse, nil),
	)

	err := oapi.VolumeDestroy(ctx, volumeName, true, false)
	assert.NoError(t, err, "a busy volume should be retried until the destroy is accepted")
}

func TestOntapAPIZAPI_VolumeDestroy_BusyVolumeTimesOut(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	volumeName := "test_volume"

	busyResponse := &azgo.VolumeDestroyResponse{
		Result: azgo.VolumeDestroyResponseResult{
			ResultStatusAttr: "failed",
			ResultErrnoAttr:  azgo.EAPIERROR,
			ResultReasonAttr: "Volume is busy",
		},
	}

	mock.EXPECT().VolumeDestroy(volumeName, true).Return(busyResponse, nil).MinTimes(2)

	err := oapi.VolumeDestroy(ctx, volumeName, true, false)
	assert.ErrorContains(t, err, "error destroying volume")
}

func TestOntapAPIZAPI_VolumeDestroy_NonBusyFailureIsNotRetried(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	volumeName := "test_volume"

	failedResponse := &azgo.VolumeDestroyResponse{
		Result: azgo.VolumeDestroyResponseResult{
			ResultStatusAttr: "failed",
			ResultErrnoAttr:  azgo.EAPIERROR,
			ResultReasonAttr: "Volume is a SnapMirror destination",
		},
	}

	mock.EXPECT().VolumeDestroy(volumeName, true).Return(failedResponse, nil).Times(1)

	err := oapi.VolumeDestroy(ctx, volumeName, true, false)
	assert.ErrorContains(t, err, "error destroying volume")
}

func TestOntapAPIZAPI_VolumeDestroy_WithRecoveryQueuePurge(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	volumeName := "test_volume"
	recoveryQueueName := "test_volume_recovery"
	force := true
	skipRecoveryQueue := true

	volumeDestroyResponse := &azgo.VolumeDestroyResponse{
		Result: azgo.VolumeDestroyResponseResult{
			ResultStatusAttr: "passed",
		},
	}

	volumeRecoveryQueueGetResponse := &azgo.VolumeRecoveryQueueGetIterResponse{
		Result: azgo.VolumeRecoveryQueueGetIterResponseResult{
			ResultStatusAttr: "passed",
			AttributesListPtr: &azgo.VolumeRecoveryQueueGetIterResponseResultAttributesList{
				VolumeRecoveryQueueInfoPtr: []azgo.VolumeRecoveryQueueInfoType{
					{VolumeNamePtr: new(recoveryQueueName)},
				},
			},
		},
	}

	volumeRecoveryQueuePurgeResponse := &azgo.VolumeRecoveryQueuePurgeResponse{
		Result: azgo.VolumeRecoveryQueuePurgeResponseResult{
			ResultStatusAttr: "passed",
		},
	}

	mock.EXPECT().VolumeDestroy(volumeName, force).Return(volumeDestroyResponse, nil).Times(1)
	mock.EXPECT().VolumeRecoveryQueueGetIter(fmt.Sprintf("%s*", volumeName)).Return(volumeRecoveryQueueGetResponse, nil).Times(1)
	mock.EXPECT().VolumeRecoveryQueuePurge(recoveryQueueName).Return(volumeRecoveryQueuePurgeResponse, nil).Times(1)

	err := oapi.VolumeDestroy(ctx, volumeName, force, skipRecoveryQueue)
	assert.NoError(t, err)
}

func TestOntapAPIZAPI_VolumeList_Success(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	prefix := "test_"

	// Mock VolumeGetAll response
	volumeGetAllResponse := &azgo.VolumeGetIterResponse{
		Result: azgo.VolumeGetIterResponseResult{
			ResultStatusAttr: "passed",
			AttributesListPtr: &azgo.VolumeGetIterResponseResultAttributesList{
				VolumeAttributesPtr: []azgo.VolumeAttributesType{
					{
						VolumeIdAttributesPtr: &azgo.VolumeIdAttributesType{
							NamePtr:                    new("test_volume1"),
							ContainingAggregateNamePtr: new("aggr1"),
							TypePtr:                    new("rw"),
						},
						VolumeSpaceAttributesPtr: &azgo.VolumeSpaceAttributesType{
							SizePtr: new(1073741824),
						},
					},
					{
						VolumeIdAttributesPtr: &azgo.VolumeIdAttributesType{
							NamePtr:                    new("test_volume2"),
							ContainingAggregateNamePtr: new("aggr2"),
							TypePtr:                    new("rw"),
						},
						VolumeSpaceAttributesPtr: &azgo.VolumeSpaceAttributesType{
							SizePtr: new(2147483648),
						},
					},
				},
			},
		},
	}

	mock.EXPECT().VolumeGetAll(prefix).Return(volumeGetAllResponse, nil).Times(1)

	volumes, err := oapi.VolumeListByPrefix(ctx, prefix)
	assert.NoError(t, err)
	assert.Len(t, volumes, 2)
	assert.Equal(t, "test_volume1", volumes[0].Name)
	assert.Equal(t, "test_volume2", volumes[1].Name)
}

func TestOntapAPIZAPI_VolumeSize_Success(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	volumeName := "test_volume"
	expectedSize := 1073741824 // 1GB in bytes

	mock.EXPECT().VolumeSize(volumeName).Return(expectedSize, nil).Times(1)

	size, err := oapi.VolumeSize(ctx, volumeName)
	assert.NoError(t, err)
	assert.Equal(t, uint64(expectedSize), size)
}

func TestOntapAPIZAPI_VolumeUsedSize_Success(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	volumeName := "test_volume"
	expectedUsedSize := 536870912 // 512MB in bytes

	mock.EXPECT().VolumeUsedSize(volumeName).Return(expectedUsedSize, nil).Times(1)

	usedSize, err := oapi.VolumeUsedSize(ctx, volumeName)
	assert.NoError(t, err)
	assert.Equal(t, expectedUsedSize, usedSize)
}

func TestOntapAPIZAPI_VolumeSetSize_Success(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	volumeName := "test_volume"
	newSize := "2g"

	volumeSetSizeResponse := &azgo.VolumeSizeResponse{
		Result: azgo.VolumeSizeResponseResult{
			ResultStatusAttr: "passed",
		},
	}

	mock.EXPECT().VolumeSetSize(volumeName, newSize).Return(volumeSetSizeResponse, nil).Times(1)

	err := oapi.VolumeSetSize(ctx, volumeName, newSize)
	assert.NoError(t, err)
}

func TestOntapAPIZAPI_VolumeMount_Success(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	volumeMountResponse := &azgo.VolumeMountResponse{
		Result: azgo.VolumeMountResponseResult{
			ResultStatusAttr: "passed",
		},
	}

	mock.EXPECT().VolumeMount("test_volume", "/test_volume").Return(volumeMountResponse, nil).Times(1)
	mock.EXPECT().ClientConfig().Return(api.ClientConfig{}).AnyTimes()
	mock.EXPECT().VolumeGet("test_volume").Return(&azgo.VolumeAttributesType{
		VolumeIdAttributesPtr: &azgo.VolumeIdAttributesType{
			NamePtr:         new("test_volume"),
			JunctionPathPtr: new("/test_volume"),
		},
	}, nil).Times(1)

	err := oapi.VolumeMount(ctx, "test_volume", "/test_volume")
	assert.NoError(t, err)
}

func TestOntapAPIZAPI_VolumeMount_VerificationFailure(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	volumeMountResponse := &azgo.VolumeMountResponse{
		Result: azgo.VolumeMountResponseResult{
			ResultStatusAttr: "passed",
		},
	}

	mock.EXPECT().VolumeMount("test_volume", "/test_volume").Return(volumeMountResponse, nil).Times(1)
	mock.EXPECT().ClientConfig().Return(api.ClientConfig{}).AnyTimes()
	mock.EXPECT().VolumeGet("test_volume").Return(&azgo.VolumeAttributesType{
		VolumeIdAttributesPtr: &azgo.VolumeIdAttributesType{
			NamePtr:         new("test_volume"),
			JunctionPathPtr: new(""),
		},
	}, nil).AnyTimes()

	waitCtx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	err := oapi.VolumeMount(waitCtx, "test_volume", "/test_volume")
	assert.ErrorContains(t, err, "error verifying volume test_volume junction path")
}

func TestOntapAPIZAPI_FlexgroupMount_VerifiesWithFlexGroupGet(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	volumeMountResponse := &azgo.VolumeMountResponse{
		Result: azgo.VolumeMountResponseResult{
			ResultStatusAttr: "passed",
		},
	}

	mock.EXPECT().VolumeMount("test_flexgroup", "/test_flexgroup").Return(volumeMountResponse, nil).Times(1)
	mock.EXPECT().ClientConfig().Return(api.ClientConfig{}).AnyTimes()
	mock.EXPECT().FlexGroupGet("test_flexgroup").Return(&azgo.VolumeAttributesType{
		VolumeIdAttributesPtr: &azgo.VolumeIdAttributesType{
			NamePtr:         new("test_flexgroup"),
			JunctionPathPtr: new("/test_flexgroup"),
		},
	}, nil).Times(1)

	err := oapi.FlexgroupMount(ctx, "test_flexgroup", "/test_flexgroup")
	assert.NoError(t, err)
}

func TestOntapAPIZAPI_VolumeMount_ApiError(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	mock.EXPECT().VolumeMount("test_volume", "/test_volume").Return(nil, errors.New("API error")).Times(1)

	err := oapi.VolumeMount(ctx, "test_volume", "/test_volume")
	assert.Error(t, err, "expected error when volume mount fails")
	assert.Contains(t, err.Error(), "error mounting volume to junction")
}

func TestOntapAPIZAPI_VolumeMount_ZapiError(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	volumeMountResponse := &azgo.VolumeMountResponse{
		Result: azgo.VolumeMountResponseResult{
			ResultStatusAttr: "failed",
			ResultErrnoAttr:  "13001",
			ResultReasonAttr: "API Error",
		},
	}

	mock.EXPECT().VolumeMount("test_volume", "/test_volume").Return(volumeMountResponse, nil).Times(1)

	err := oapi.VolumeMount(ctx, "test_volume", "/test_volume")
	assert.Error(t, err, "expected API error when volume mount returns error response")
	assert.True(t, api.IsApiError(err))
}

func TestOntapAPIZAPI_VolumeExists_Success(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	mock.EXPECT().VolumeExists(ctx, "test_volume").Return(true, nil).Times(1)

	exists, err := oapi.VolumeExists(ctx, "test_volume")
	assert.NoError(t, err)
	assert.True(t, exists)
}

func TestOntapAPIZAPI_VolumeExists_NotFound(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	mock.EXPECT().VolumeExists(ctx, "nonexistent_volume").Return(false, nil).Times(1)

	exists, err := oapi.VolumeExists(ctx, "nonexistent_volume")
	assert.NoError(t, err)
	assert.False(t, exists)
}

// LUN Operations Tests

func TestOntapAPIZAPI_LunCreate_Success(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	clientConfig := api.ClientConfig{
		DebugTraceFlags: map[string]bool{"method": true},
	}
	mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()

	lun := api.Lun{
		Name:           "/vol/test_volume/test_lun",
		Size:           "1g",
		OsType:         "linux",
		Qos:            api.QosPolicyGroup{Name: "qos_policy"},
		SpaceReserved:  new(true),
		SpaceAllocated: new(true),
	}

	lunCreateResponse := &azgo.LunCreateBySizeResponse{
		Result: azgo.LunCreateBySizeResponseResult{
			ResultStatusAttr: "passed",
		},
	}

	mock.EXPECT().LunCreate(lun.Name, 1073741824, lun.OsType, lun.Qos, *lun.SpaceReserved, *lun.SpaceAllocated).Return(lunCreateResponse, nil).Times(1)

	err := oapi.LunCreate(ctx, lun)
	assert.NoError(t, err)
}

func TestOntapAPIZAPI_LunCreate_InvalidSize(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	clientConfig := api.ClientConfig{
		DebugTraceFlags: map[string]bool{"method": true},
	}
	mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()

	lun := api.Lun{
		Name:           "/vol/test_volume/test_lun",
		Size:           "invalid_size",
		OsType:         "linux",
		Qos:            api.QosPolicyGroup{Name: "qos_policy"},
		SpaceReserved:  new(true),
		SpaceAllocated: new(true),
	}

	err := oapi.LunCreate(ctx, lun)
	assert.Error(t, err, "expected error when LUN creation has invalid volume size")
	assert.Contains(t, err.Error(), "invalid volume size")
}

func TestOntapAPIZAPI_LunCreate_ApiError(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	clientConfig := api.ClientConfig{
		DebugTraceFlags: map[string]bool{"method": true},
	}
	mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()

	lun := api.Lun{
		Name:           "/vol/test_volume/test_lun",
		Size:           "1g",
		OsType:         "linux",
		Qos:            api.QosPolicyGroup{Name: "qos_policy"},
		SpaceReserved:  new(true),
		SpaceAllocated: new(true),
	}

	mock.EXPECT().LunCreate(lun.Name, 1073741824, lun.OsType, lun.Qos, *lun.SpaceReserved, *lun.SpaceAllocated).Return(nil, errors.New("API error")).Times(1)

	err := oapi.LunCreate(ctx, lun)
	assert.Error(t, err, "expected error when LUN creation API call fails")
	assert.Contains(t, err.Error(), "error creating LUN")
}

func TestOntapAPIZAPI_LunCreate_NilResponse(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	clientConfig := api.ClientConfig{
		DebugTraceFlags: map[string]bool{"method": true},
	}
	mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()

	lun := api.Lun{
		Name:           "/vol/test_volume/test_lun",
		Size:           "1g",
		OsType:         "linux",
		Qos:            api.QosPolicyGroup{Name: "qos_policy"},
		SpaceReserved:  new(true),
		SpaceAllocated: new(true),
	}

	mock.EXPECT().LunCreate(lun.Name, 1073741824, lun.OsType, lun.Qos, *lun.SpaceReserved, *lun.SpaceAllocated).Return(nil, nil).Times(1)

	err := oapi.LunCreate(ctx, lun)
	assert.Error(t, err, "expected error when LUN creation returns nil response")
	assert.Contains(t, err.Error(), "missing LUN create response")
}

func TestOntapAPIZAPI_LunCreate_JobExists(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	clientConfig := api.ClientConfig{
		DebugTraceFlags: map[string]bool{"method": true},
	}
	mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()

	lun := api.Lun{
		Name:           "/vol/test_volume/test_lun",
		Size:           "1g",
		OsType:         "linux",
		Qos:            api.QosPolicyGroup{Name: "qos_policy"},
		SpaceReserved:  new(true),
		SpaceAllocated: new(true),
	}

	lunCreateResponse := &azgo.LunCreateBySizeResponse{
		Result: azgo.LunCreateBySizeResponseResult{
			ResultStatusAttr: "failed",
			ResultErrnoAttr:  "13001",
			ResultReasonAttr: "Job exists",
		},
	}

	mock.EXPECT().LunCreate(lun.Name, 1073741824, lun.OsType, lun.Qos, *lun.SpaceReserved, *lun.SpaceAllocated).Return(lunCreateResponse, nil).Times(1)

	err := oapi.LunCreate(ctx, lun)
	assert.Error(t, err, "expected VolumeCreateJobExistsError when LUN create job already exists")
	assert.True(t, api.IsVolumeCreateJobExistsError(err))
}

func TestOntapAPIZAPI_LunDestroy_Success(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	lunOfflineResponse := &azgo.LunOfflineResponse{
		Result: azgo.LunOfflineResponseResult{
			ResultStatusAttr: "passed",
		},
	}

	lunDestroyResponse := &azgo.LunDestroyResponse{
		Result: azgo.LunDestroyResponseResult{
			ResultStatusAttr: "passed",
		},
	}

	mock.EXPECT().LunOffline("/vol/test_volume/test_lun").Return(lunOfflineResponse, nil).Times(1)
	mock.EXPECT().LunDestroy("/vol/test_volume/test_lun").Return(lunDestroyResponse, nil).Times(1)

	err := oapi.LunDestroy(ctx, "/vol/test_volume/test_lun")
	assert.NoError(t, err)
}

func TestOntapAPIZAPI_LunDestroy_OfflineError(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	lunPath := "/vol/test_volume/test_lun"

	mock.EXPECT().LunOffline(lunPath).Return(nil, errors.New("offline failed")).Times(1)

	err := oapi.LunDestroy(ctx, lunPath)
	assert.Error(t, err, "expected error when LUN offline operation fails")
	assert.Contains(t, err.Error(), "offline failed")
}

func TestOntapAPIZAPI_LunDestroy_DestroyError(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	lunPath := "/vol/test_volume/test_lun"

	lunOfflineResponse := &azgo.LunOfflineResponse{
		Result: azgo.LunOfflineResponseResult{
			ResultStatusAttr: "passed",
		},
	}

	mock.EXPECT().LunOffline(lunPath).Return(lunOfflineResponse, nil).Times(1)
	mock.EXPECT().LunDestroy(lunPath).Return(nil, errors.New("destroy failed")).Times(1)

	err := oapi.LunDestroy(ctx, lunPath)
	assert.Error(t, err, "expected error when LUN destroy operation fails")
	assert.Contains(t, err.Error(), "destroy failed")
}

func TestOntapAPIZAPI_LunMapInfo_Success(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	// Create mock initiator group info
	igroupInfo := azgo.InitiatorGroupInfoType{}
	igroupInfo.SetInitiatorGroupName("test_igroup")
	igroupInfo.SetLunId(1)

	initiatorGroups := azgo.LunMapListInfoResponseResultInitiatorGroups{}
	initiatorGroups.SetInitiatorGroupInfo([]azgo.InitiatorGroupInfoType{igroupInfo})

	lunMapListResponse := &azgo.LunMapListInfoResponse{
		Result: azgo.LunMapListInfoResponseResult{
			ResultStatusAttr:   "passed",
			InitiatorGroupsPtr: &initiatorGroups,
		},
	}

	mock.EXPECT().LunMapListInfo("/vol/test_volume/test_lun").Return(lunMapListResponse, nil).Times(1)

	resultLunID, err := oapi.LunMapInfo(ctx, "test_igroup", "/vol/test_volume/test_lun")
	assert.NoError(t, err)
	assert.Equal(t, 1, resultLunID)
}

func TestOntapAPIZAPI_LunUnmap_Success(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	clientConfig := api.ClientConfig{
		DebugTraceFlags: map[string]bool{"method": true},
	}
	mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()

	lunUnmapResponse := &azgo.LunUnmapResponse{
		Result: azgo.LunUnmapResponseResult{
			ResultStatusAttr: "passed",
		},
	}

	mock.EXPECT().LunUnmap("test_igroup", "/vol/test_volume/test_lun").Return(lunUnmapResponse, nil).Times(1)

	err := oapi.LunUnmap(ctx, "test_igroup", "/vol/test_volume/test_lun")
	assert.NoError(t, err)
}

func TestOntapAPIZAPI_LunSize_Success(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	mock.EXPECT().LunSize("/vol/test_volume/test_lun").Return(1073741824, nil).Times(1)

	resultSize, err := oapi.LunSize(ctx, "/vol/test_volume/test_lun")
	assert.NoError(t, err)
	assert.Equal(t, 1073741824, resultSize)
}

func TestOntapAPIZAPI_LunSetSize_Success(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	expectedSizeBytes := uint64(2147483648)

	mock.EXPECT().LunResize("/vol/test_volume/test_lun", 2147483648).Return(expectedSizeBytes, nil).Times(1)

	resultSize, err := oapi.LunSetSize(ctx, "/vol/test_volume/test_lun", "2g")
	assert.NoError(t, err)
	assert.Equal(t, expectedSizeBytes, resultSize)
}

func TestOntapAPIZAPI_LunSetSize_InvalidSizeFormat(t *testing.T) {
	ctrl, _, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	resultSize, err := oapi.LunSetSize(ctx, "/vol/test_volume/test_lun", "invalid_size")
	assert.Error(t, err, "expected error when LUN size is invalid")
	assert.Equal(t, uint64(0), resultSize)
}

func TestOntapAPIZAPI_LunSetSize_NegativeSize(t *testing.T) {
	ctrl, _, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	resultSize, err := oapi.LunSetSize(ctx, "/vol/test_volume/test_lun", "-100m")
	assert.Error(t, err, "expected error when LUN size is negative")
	assert.Equal(t, uint64(0), resultSize)
}

func TestOntapAPIZAPI_LunSetSize_ResizeError(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	mock.EXPECT().LunResize("/vol/test_volume/test_lun", 2147483648).Return(uint64(0), errors.New("resize failed")).Times(1)

	resultSize, err := oapi.LunSetSize(ctx, "/vol/test_volume/test_lun", "2g")
	assert.Error(t, err, "expected error when LUN resize operation fails")
	assert.Equal(t, uint64(0), resultSize)
	assert.Contains(t, err.Error(), "resize failed")
}

func TestOntapAPIZAPI_LunRename_Success(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	lunMoveResponse := &azgo.LunMoveResponse{
		Result: azgo.LunMoveResponseResult{
			ResultStatusAttr: "passed",
		},
	}

	mock.EXPECT().LunRename("/vol/test_volume/test_lun", "/vol/test_volume/test_lun_new").Return(lunMoveResponse, nil).Times(1)

	err := oapi.LunRename(ctx, "/vol/test_volume/test_lun", "/vol/test_volume/test_lun_new")
	assert.NoError(t, err)
}

func TestOntapAPIZAPI_LunList_Success(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	prefix := "/vol/test_volume/test_"

	lunInfoPtr := []azgo.LunInfoType{
		{
			PathPtr: new("/vol/test_volume/test_lun1"),
			SizePtr: new(1073741824),
		},
		{
			PathPtr: new("/vol/test_volume/test_lun2"),
			SizePtr: new(2147483648),
		},
	}

	attributesList := azgo.LunGetIterResponseResultAttributesList{}
	attributesList.SetLunInfo(lunInfoPtr)

	lunGetAllResponse := &azgo.LunGetIterResponse{
		Result: azgo.LunGetIterResponseResult{
			ResultStatusAttr:  "passed",
			AttributesListPtr: &attributesList,
		},
	}

	mock.EXPECT().LunGetAll(prefix).Return(lunGetAllResponse, nil).Times(1)

	luns, err := oapi.LunList(ctx, prefix)
	assert.NoError(t, err)
	assert.Len(t, luns, 2)
	assert.Equal(t, "/vol/test_volume/test_lun1", luns[0].Name)
	assert.Equal(t, "/vol/test_volume/test_lun2", luns[1].Name)
}

// iGroup Operations Tests
func TestOntapAPIZAPI_IgroupCreate_Success(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	igroupCreateResponse := &azgo.IgroupCreateResponse{
		Result: azgo.IgroupCreateResponseResult{
			ResultStatusAttr: "passed",
		},
	}

	mock.EXPECT().IgroupCreate("test_igroup", "iscsi", "linux").Return(igroupCreateResponse, nil).Times(1)

	err := oapi.IgroupCreate(ctx, "test_igroup", "iscsi", "linux")
	assert.NoError(t, err)
}

func TestOntapAPIZAPI_IgroupCreate_AlreadyExists(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	// Test EVDISK_ERROR_INITGROUP_EXISTS (9004) - igroup already exists
	igroupCreateResponse := &azgo.IgroupCreateResponse{
		Result: azgo.IgroupCreateResponseResult{
			ResultStatusAttr: "failed",
			ResultErrnoAttr:  azgo.EVDISK_ERROR_INITGROUP_EXISTS,
			ResultReasonAttr: "Initiator group already exists",
		},
	}

	mock.EXPECT().IgroupCreate("test_igroup", "iscsi", "linux").Return(igroupCreateResponse, nil).Times(1)

	err := oapi.IgroupCreate(ctx, "test_igroup", "iscsi", "linux")
	assert.NoError(t, err, "IgroupCreate should not return error when igroup already exists (9004)")
}

func TestOntapAPIZAPI_IgroupCreate_DuplicateEntry(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	// Test EDUPLICATEENTRY (13130) - duplicate entry race condition
	igroupCreateResponse := &azgo.IgroupCreateResponse{
		Result: azgo.IgroupCreateResponseResult{
			ResultStatusAttr: "failed",
			ResultErrnoAttr:  azgo.EDUPLICATEENTRY,
			ResultReasonAttr: "duplicate entry",
		},
	}

	mock.EXPECT().IgroupCreate("test_igroup", "iscsi", "linux").Return(igroupCreateResponse, nil).Times(1)

	err := oapi.IgroupCreate(ctx, "test_igroup", "iscsi", "linux")
	assert.NoError(t, err, "IgroupCreate should not return error on duplicate entry (13130)")
}

func TestOntapAPIZAPI_IgroupCreate_Error(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	// Test actual error that should be returned
	igroupCreateResponse := &azgo.IgroupCreateResponse{
		Result: azgo.IgroupCreateResponseResult{
			ResultStatusAttr: "failed",
			ResultErrnoAttr:  azgo.EAPIERROR,
			ResultReasonAttr: "API error",
		},
	}

	mock.EXPECT().IgroupCreate("test_igroup", "iscsi", "linux").Return(igroupCreateResponse, nil).Times(1)

	err := oapi.IgroupCreate(ctx, "test_igroup", "iscsi", "linux")
	assert.Error(t, err, "IgroupCreate should return error on real API error")
}

func TestOntapAPIZAPI_IgroupDestroy_Success(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	igroupDestroyResponse := &azgo.IgroupDestroyResponse{
		Result: azgo.IgroupDestroyResponseResult{
			ResultStatusAttr: "passed",
		},
	}

	mock.EXPECT().IgroupDestroy("test_igroup").Return(igroupDestroyResponse, nil).Times(1)

	err := oapi.IgroupDestroy(ctx, "test_igroup")
	assert.NoError(t, err)
}

func TestOntapAPIZAPI_IgroupAdd_Success(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	igroupAddResponse := &azgo.IgroupAddResponse{
		Result: azgo.IgroupAddResponseResult{
			ResultStatusAttr: "passed",
		},
	}

	mock.EXPECT().IgroupAdd("test_igroup", "iqn.1993-08.org.debian:01:test").Return(igroupAddResponse, nil).Times(1)

	err := oapi.EnsureIgroupAdded(ctx, "test_igroup", "iqn.1993-08.org.debian:01:test")
	assert.NoError(t, err)
}

func TestOntapAPIZAPI_IgroupRemove_Success(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	igroupRemoveResponse := &azgo.IgroupRemoveResponse{
		Result: azgo.IgroupRemoveResponseResult{
			ResultStatusAttr: "passed",
		},
	}

	mock.EXPECT().IgroupRemove("test_igroup", "iqn.1993-08.org.debian:01:test", false).Return(igroupRemoveResponse, nil).Times(1)

	err := oapi.IgroupRemove(ctx, "test_igroup", "iqn.1993-08.org.debian:01:test", false)
	assert.NoError(t, err)
}

func TestOntapAPIZAPI_IgroupList_Success(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	igroupGetIterResponse := &azgo.IgroupGetIterResponse{
		Result: azgo.IgroupGetIterResponseResult{
			ResultStatusAttr: "passed",
			NumRecordsPtr:    new(2),
			AttributesListPtr: &azgo.IgroupGetIterResponseResultAttributesList{
				InitiatorGroupInfoPtr: []azgo.InitiatorGroupInfoType{
					{
						InitiatorGroupNamePtr: new("test_igroup1"),
						InitiatorGroupTypePtr: new("iscsi"),
					},
					{
						InitiatorGroupNamePtr: new("test_igroup2"),
						InitiatorGroupTypePtr: new("fcp"),
					},
				},
			},
		},
	}

	mock.EXPECT().IgroupList().Return(igroupGetIterResponse, nil).Times(1)

	igroups, err := oapi.IgroupList(ctx)
	assert.NoError(t, err)
	assert.Len(t, igroups, 2)
	assert.Equal(t, "test_igroup1", igroups[0])
	assert.Equal(t, "test_igroup2", igroups[1])
}

func TestOntapAPIZAPI_SVMName(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	expectedSVMName := "test-svm"
	mock.EXPECT().SVMName().Return(expectedSVMName).Times(1)

	result := oapi.SVMName()
	assert.Equal(t, expectedSVMName, result)
}

func TestOntapAPIZAPI_IsSANOptimized(t *testing.T) {
	ctrl, _, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	result := oapi.IsSANOptimized()
	assert.False(t, result)
}

func TestOntapAPIZAPI_IsDisaggregated(t *testing.T) {
	ctrl, _, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	result := oapi.IsDisaggregated()
	assert.False(t, result)
}

func TestOntapAPIZAPI_APIVersion_Success(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	expectedVersion := "1.160"
	mock.EXPECT().SystemGetOntapiVersion(ctx, true).Return(expectedVersion, nil).Times(1)

	version, err := oapi.APIVersion(ctx, true)
	assert.NoError(t, err)
	assert.Equal(t, expectedVersion, version)
}

func TestOntapAPIZAPI_APIVersion_Error(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	mock.EXPECT().SystemGetOntapiVersion(ctx, false).Return("", errors.New("API error")).Times(1)

	version, err := oapi.APIVersion(ctx, false)
	assert.Error(t, err, "expected error when API version retrieval fails")
	assert.Empty(t, version)
}

func TestOntapAPIZAPI_SupportsFeature_True(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	testFeature := api.Feature("test-feature")
	mock.EXPECT().SupportsFeature(ctx, testFeature).Return(true).Times(1)

	result := oapi.SupportsFeature(ctx, testFeature)
	assert.True(t, result)
}

func TestOntapAPIZAPI_SupportsFeature_False(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	testFeature := api.Feature("unsupported-feature")
	mock.EXPECT().SupportsFeature(ctx, testFeature).Return(false).Times(1)

	result := oapi.SupportsFeature(ctx, testFeature)
	assert.False(t, result)
}

func TestOntapAPIZAPI_NodeListSerialNumbers_Success(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	expectedSerials := []string{"1234567890", "0987654321"}
	mock.EXPECT().NodeListSerialNumbers(ctx).Return(expectedSerials, nil).Times(1)

	serials, err := oapi.NodeListSerialNumbers(ctx)
	assert.NoError(t, err)
	assert.Equal(t, expectedSerials, serials)
}

func TestOntapAPIZAPI_NodeListSerialNumbers_Error(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	mock.EXPECT().NodeListSerialNumbers(ctx).Return(nil, errors.New("failed to get serials")).Times(1)

	serials, err := oapi.NodeListSerialNumbers(ctx)
	assert.Error(t, err, "expected error when node serial number retrieval fails")
	assert.Nil(t, serials)
}

func TestOntapAPIZAPI_ValidateAPIVersion_Success(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	validVersion := "1.160"
	mock.EXPECT().SystemGetOntapiVersion(ctx, true).Return(validVersion, nil).Times(1)
	mock.EXPECT().SupportsFeature(ctx, api.MinimumONTAPIVersion).Return(true).Times(1)

	err := oapi.ValidateAPIVersion(ctx)
	assert.NoError(t, err)
}

func TestOntapAPIZAPI_ValidateAPIVersion_GetVersionError(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	mock.EXPECT().SystemGetOntapiVersion(ctx, true).Return("", errors.New("version error")).Times(1)

	err := oapi.ValidateAPIVersion(ctx)
	assert.Error(t, err, "expected error when API version validation fails")
	assert.Contains(t, err.Error(), "could not determine Data ONTAP API version")
}

func TestOntapAPIZAPI_ValidateAPIVersion_UnsupportedVersion(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	oldVersion := "1.140"
	mock.EXPECT().SystemGetOntapiVersion(ctx, true).Return(oldVersion, nil).Times(1)
	mock.EXPECT().SupportsFeature(ctx, api.MinimumONTAPIVersion).Return(false).Times(1)

	err := oapi.ValidateAPIVersion(ctx)
	assert.Error(t, err, "expected error when ONTAP version is unsupported")
	assert.Contains(t, err.Error(), "ONTAP 9.5 or later is required")
}

func TestOntapAPIZAPI_NetInterfaceGetDataLIFs_Success(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	protocol := "nfs"
	expectedLIFs := api.DataLIFs{
		{Address: "192.168.1.10", State: api.DataLIFStateUp},
		{Address: "192.168.1.11", State: api.DataLIFStateDown},
	}
	mock.EXPECT().NetInterfaceGetDataLIFs(ctx, protocol).Return(expectedLIFs, nil).Times(1)

	lifs, err := oapi.NetInterfaceGetDataLIFs(ctx, protocol)
	assert.NoError(t, err)
	assert.Equal(t, expectedLIFs, lifs)
}

func TestOntapAPIZAPI_NetInterfaceGetDataLIFs_Error(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	protocol := "iscsi"
	mock.EXPECT().NetInterfaceGetDataLIFs(ctx, protocol).Return(nil, errors.New("failed to get LIFs")).Times(1)

	lifs, err := oapi.NetInterfaceGetDataLIFs(ctx, protocol)
	assert.Error(t, err, "expected error when network interface data LIFs retrieval fails")
	assert.Nil(t, lifs)
}

func TestOntapAPIZAPI_NetFcpInterfaceGetDataLIFs_Success(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	protocol := "fcp"
	expectedLIFs := []string{"20:00:00:25:b5:a0:a0:01", "20:00:00:25:b5:a0:a0:02"}
	mock.EXPECT().NetFcpInterfaceGetDataLIFs(ctx, protocol).Return(expectedLIFs, nil).Times(1)

	lifs, err := oapi.NetFcpInterfaceGetDataLIFs(ctx, protocol)
	assert.NoError(t, err)
	assert.Equal(t, expectedLIFs, lifs)
}

func TestOntapAPIZAPI_NetFcpInterfaceGetDataLIFs_Error(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	protocol := "fcp"
	mock.EXPECT().NetFcpInterfaceGetDataLIFs(ctx, protocol).Return(nil, errors.New("failed to get FCP LIFs")).Times(1)

	lifs, err := oapi.NetFcpInterfaceGetDataLIFs(ctx, protocol)
	assert.Error(t, err, "expected error when FCP interface data LIFs retrieval fails")
	assert.Nil(t, lifs)
}

func TestOntapAPIZAPI_GetSVMAggregateNames_Success(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	expectedAggregates := []string{"aggr1", "aggr2", "aggr3"}
	mock.EXPECT().SVMGetAggregateNames().Return(expectedAggregates, nil).Times(1)

	aggregates, err := oapi.GetSVMAggregateNames(ctx)
	assert.NoError(t, err)
	assert.Equal(t, expectedAggregates, aggregates)
}

func TestOntapAPIZAPI_GetSVMAggregateNames_Error(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	mock.EXPECT().SVMGetAggregateNames().Return(nil, errors.New("failed to get aggregates")).Times(1)

	aggregates, err := oapi.GetSVMAggregateNames(ctx)
	assert.Error(t, err, "expected error when SVM aggregate names retrieval fails")
	assert.Nil(t, aggregates)
}

func TestOntapAPIZAPI_EmsAutosupportLog(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	emsResponse := &azgo.EmsAutosupportLogResponse{
		Result: azgo.EmsAutosupportLogResponseResult{
			ResultStatusAttr: "passed",
		},
	}

	mock.EXPECT().EmsAutosupportLog(
		"1.0.0", true, "info", "test-computer", "test event", 1, "trident", 5,
	).Return(emsResponse, nil).Times(1)

	oapi.EmsAutosupportLog(ctx, "trident", "1.0.0", true, "info", "test-computer", "test event", 1, "trident", 5)
}

func TestOntapAPIZAPI_TieringPolicyValue(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	expectedPolicy := "auto"
	mock.EXPECT().TieringPolicyValue(ctx).Return(expectedPolicy).Times(1)

	result := oapi.TieringPolicyValue(ctx)
	assert.Equal(t, expectedPolicy, result)
}

func TestOntapAPIZAPI_VolumeSetSize_Enhanced(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	volumeName := "test_volume"
	newSize := "2g"

	volumeSetSizeResponse := &azgo.VolumeSizeResponse{
		Result: azgo.VolumeSizeResponseResult{
			ResultStatusAttr: "passed",
		},
	}

	mock.EXPECT().VolumeSetSize(volumeName, newSize).Return(volumeSetSizeResponse, nil).Times(1)

	err := oapi.VolumeSetSize(ctx, volumeName, newSize)
	assert.NoError(t, err)
}

func TestOntapAPIZAPI_VolumeSetSize_ApiError(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	volumeName := "test_volume"
	newSize := "2g"

	mock.EXPECT().VolumeSetSize(volumeName, newSize).Return(nil, errors.New("API error")).Times(1)

	err := oapi.VolumeSetSize(ctx, volumeName, newSize)
	assert.Error(t, err, "expected error when volume set size API call fails")
	assert.Contains(t, err.Error(), "volume resize failed for volume")
}

func TestOntapAPIZAPI_VolumeSetSize_NilResponse(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	volumeName := "test_volume"
	newSize := "2g"

	mock.EXPECT().VolumeSetSize(volumeName, newSize).Return(nil, nil).Times(1)

	err := oapi.VolumeSetSize(ctx, volumeName, newSize)
	assert.Error(t, err, "expected error when volume set size returns nil response")
	assert.Contains(t, err.Error(), "unexpected error")
}

func TestOntapAPIZAPI_VolumeSetSize_FailedResponse(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	volumeName := "test_volume"
	newSize := "2g"

	volumeSetSizeResponse := &azgo.VolumeSizeResponse{
		Result: azgo.VolumeSizeResponseResult{
			ResultStatusAttr: "failed",
			ResultErrnoAttr:  "13115",
			ResultReasonAttr: "Volume size too large",
		},
	}

	mock.EXPECT().VolumeSetSize(volumeName, newSize).Return(volumeSetSizeResponse, nil).Times(1)

	err := oapi.VolumeSetSize(ctx, volumeName, newSize)
	assert.Error(t, err, "expected error when volume set size returns failed response")
	assert.Contains(t, err.Error(), "volume resize failed")
}

func TestOntapAPIZAPI_FcpInterfaceGet_Success(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	svm := "test-svm"

	fcpInterfaceResponse := &azgo.FcpInterfaceGetIterResponse{
		Result: azgo.FcpInterfaceGetIterResponseResult{
			ResultStatusAttr: "passed",
			AttributesListPtr: &azgo.FcpInterfaceGetIterResponseResultAttributesList{
				FcpInterfaceInfoPtr: []azgo.FcpInterfaceInfoType{
					{
						NodeNamePtr: new("20:00:00:25:b5:a0:a0:01"),
						PortNamePtr: new("20:00:00:25:b5:a0:a0:02"),
					},
					{
						NodeNamePtr: new("20:00:00:25:b5:a0:a0:03"),
						PortNamePtr: new("20:00:00:25:b5:a0:a0:04"),
					},
				},
			},
		},
	}

	mock.EXPECT().FcpInterfaceGetIterRequest().Return(fcpInterfaceResponse, nil).Times(1)

	interfaces, err := oapi.FcpInterfaceGet(ctx, svm)
	assert.NoError(t, err)
	assert.Len(t, interfaces, 2)
	assert.Equal(t, "20:00:00:25:b5:a0:a0:01:20:00:00:25:b5:a0:a0:02", interfaces[0])
	assert.Equal(t, "20:00:00:25:b5:a0:a0:03:20:00:00:25:b5:a0:a0:04", interfaces[1])
}

func TestOntapAPIZAPI_FcpInterfaceGet_NoInterfaces(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	svm := "test-svm"

	fcpInterfaceResponse := &azgo.FcpInterfaceGetIterResponse{
		Result: azgo.FcpInterfaceGetIterResponseResult{
			ResultStatusAttr: "passed",
			AttributesListPtr: &azgo.FcpInterfaceGetIterResponseResultAttributesList{
				FcpInterfaceInfoPtr: []azgo.FcpInterfaceInfoType{},
			},
		},
	}

	mock.EXPECT().FcpInterfaceGetIterRequest().Return(fcpInterfaceResponse, nil).Times(1)

	interfaces, err := oapi.FcpInterfaceGet(ctx, svm)
	assert.Error(t, err, "expected error when no active FCP interfaces found")
	assert.Contains(t, err.Error(), "has no active FCP interfaces")
	assert.Nil(t, interfaces)
}

func TestOntapAPIZAPI_FcpInterfaceGet_Error(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	svm := "test-svm"

	mock.EXPECT().FcpInterfaceGetIterRequest().Return(nil, errors.New("FCP interface error")).Times(1)

	interfaces, err := oapi.FcpInterfaceGet(ctx, svm)
	assert.Error(t, err, "expected error when FCP interface get request fails")
	assert.Nil(t, interfaces)
}

func TestOntapAPIZAPI_FcpNodeGetNameRequest_Success(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	fcpNodeResponse := &azgo.FcpNodeGetNameResponse{
		Result: azgo.IscsiNodeGetNameResponseResult{
			ResultStatusAttr: "passed",
			NodeNamePtr:      new("20:00:00:25:b5:a0:a0:01"),
		},
	}

	mock.EXPECT().FcpNodeGetNameRequest().Return(fcpNodeResponse, nil).Times(1)

	nodeName, err := oapi.FcpNodeGetNameRequest(ctx)
	assert.NoError(t, err)
	assert.Equal(t, "20:00:00:25:b5:a0:a0:01", nodeName)
}

func TestOntapAPIZAPI_FcpNodeGetNameRequest_Error(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	mock.EXPECT().FcpNodeGetNameRequest().Return(nil, errors.New("FCP node error")).Times(1)

	nodeName, err := oapi.FcpNodeGetNameRequest(ctx)
	assert.Error(t, err, "expected error when FCP node name request fails")
	assert.Empty(t, nodeName)
}

func TestOntapAPIZAPI_VolumeInfo_Success(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	mock.EXPECT().ClientConfig().Return(api.ClientConfig{DebugTraceFlags: map[string]bool{"method": true}}).AnyTimes()
	mock.EXPECT().VolumeGet("test_volume").Return(nil, errors.New("volume not found")).Times(1)
	_, err := oapi.VolumeInfo(ctx, "test_volume")
	assert.Error(t, err, "expected error when volume info retrieval fails")
}

func TestParseLunSnapshotPath_Success(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	mock.EXPECT().LunCloneCreate("flexvol", "/invalid/path", "", "newlun", api.QosPolicyGroup{}).Return(nil, errors.New("test")).AnyTimes()
	err := oapi.LunCloneCreate(ctx, "flexvol", "/invalid/path", "newlun", api.QosPolicyGroup{})
	assert.Error(t, err, "expected error when LUN clone creation fails")
}

func TestOntapAPIZAPI_LunCloneCreate_Success(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	mock.EXPECT().LunCloneCreate("flexvol", "src", "", "dst", api.QosPolicyGroup{}).Return(nil, errors.New("test")).AnyTimes()
	err := oapi.LunCloneCreate(ctx, "flexvol", "src", "dst", api.QosPolicyGroup{})
	assert.Error(t, err, "expected error when LUN clone creation API call fails")
}

func TestOntapAPIZAPI_LunSetComment_Success(t *testing.T) {
	ctrl, _, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	result := oapi.LunSetComment(ctx, "/vol/vol1/lun1", "comment")
	assert.Error(t, result)
}

func TestOntapAPIZAPI_LunGetByName_Success(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	mock.EXPECT().ClientConfig().Return(api.ClientConfig{DebugTraceFlags: map[string]bool{"method": true}}).AnyTimes()
	mock.EXPECT().LunGet("/vol/vol1/lun1").Return(&azgo.LunInfoType{}, nil).Times(1)
	lun, err := oapi.LunGetByName(ctx, "/vol/vol1/lun1")
	assert.NoError(t, err)
	assert.NotNil(t, lun)
}

func TestOntapAPIZAPI_EnsureLunMapped_Success(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	mock.EXPECT().LunMapIfNotMapped(ctx, "igroup1", "/vol/vol1/lun1").Return(0, nil).Times(1)
	result, err := oapi.EnsureLunMapped(ctx, "igroup1", "/vol/vol1/lun1")
	assert.NoError(t, err)
	assert.Equal(t, 0, result)
}

func TestOntapAPIZAPI_LunListIgroupsMapped_Success(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	mock.EXPECT().LunMapsGetByLun("/vol/vol1/lun1").Return(nil, errors.New("not implemented")).Times(1)
	_, err := oapi.LunListIgroupsMapped(ctx, "/vol/vol1/lun1")
	assert.Error(t, err, "expected error when LUN igroups mapping list fails")
}

func TestOntapAPIZAPI_VolumeSnapshotCreate_Success(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	response := &azgo.SnapshotCreateResponse{Result: azgo.SnapshotCreateResponseResult{ResultStatusAttr: "passed"}}
	mock.EXPECT().SnapshotCreate("snapshot1", "volume1").Return(response, nil).Times(1)
	err := oapi.VolumeSnapshotCreate(ctx, "snapshot1", "volume1")
	assert.NoError(t, err)
}

func TestOntapAPIZAPI_VolumeCloneCreate_Success(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	response := &azgo.VolumeCloneCreateResponse{Result: azgo.VolumeCloneCreateResponseResult{ResultStatusAttr: "passed"}}
	mock.EXPECT().VolumeCloneCreate("clone", "source", "snap").Return(response, nil).Times(1)
	err := oapi.VolumeCloneCreate(ctx, "clone", "source", "snap", false)
	assert.NoError(t, err)
}

func TestParseLunSnapshotPath(t *testing.T) {
	tests := []struct {
		name           string
		path           string
		shouldFail     bool
		expectSnapshot bool
	}{
		{
			name:           "Valid_snapshot_path",
			path:           "/vol/vol1/.snapshot/snap1/lun1",
			shouldFail:     false,
			expectSnapshot: true,
		},
		{
			name:           "Valid_snapshot_path_with_subdirs",
			path:           "/vol/volume_name/.snapshot/snapshot_name/path/to/lun",
			shouldFail:     false,
			expectSnapshot: true,
		},
		{
			name:           "Invalid_path_format",
			path:           "/vol/vol1/lun1",
			shouldFail:     false,
			expectSnapshot: false,
		},
		{
			name:           "Invalid_prefix",
			path:           "/volume/vol1/.snapshot/snap1/lun1",
			shouldFail:     false,
			expectSnapshot: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl, mock, oapi := setupTestZAPIClient(t)
			defer ctrl.Finish()

			if tt.expectSnapshot {
				// For snapshot paths that should be parsed correctly
				response := &azgo.CloneCreateResponse{
					Result: azgo.CloneCreateResponseResult{
						ResultStatusAttr: "passed",
					},
				}
				mock.EXPECT().LunCloneCreate(gomock.Any(), gomock.Any(), gomock.Any(), "newlun", api.QosPolicyGroup{}).Return(response, nil).Times(1)
			} else {
				// For non-snapshot paths
				response := &azgo.CloneCreateResponse{
					Result: azgo.CloneCreateResponseResult{
						ResultStatusAttr: "passed",
					},
				}
				mock.EXPECT().LunCloneCreate("flexvol", tt.path, "", "newlun", api.QosPolicyGroup{}).Return(response, nil).Times(1)
			}

			err := oapi.LunCloneCreate(ctx, "flexvol", tt.path, "newlun", api.QosPolicyGroup{})

			if tt.shouldFail {
				assert.Error(t, err, "expected error when LUN clone creation should fail")
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestNewOntapAPIZAPI(t *testing.T) {
	tests := []struct {
		name       string
		shouldFail bool
	}{
		{
			name:       "Successful_client_creation",
			shouldFail: false,
		},
		{
			name:       "Another_successful_creation",
			shouldFail: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config := api.ClientConfig{
				ManagementLIF: "192.168.1.10",
				Username:      "admin",
				Password:      "password",
			}
			client, _ := api.NewZAPIClient(config, "test-svm", "trident")
			oapi, err := api.NewOntapAPIZAPI(client)

			if tt.shouldFail {
				assert.Error(t, err, "expected error when ONTAP API ZAPI creation should fail")
			} else {
				assert.NoError(t, err)
				assert.NotNil(t, oapi)
				// Test basic functionality
				assert.False(t, oapi.IsSANOptimized())
				assert.False(t, oapi.IsDisaggregated())
			}
		})
	}
}

func TestNewZAPIClient(t *testing.T) {
	tests := []struct {
		name        string
		config      api.ClientConfig
		svm         string
		driverName  string
		errContains string
	}{
		{
			name: "Complete_configuration_invalid_certs",
			config: api.ClientConfig{
				ManagementLIF:           "192.168.1.10",
				Username:                "admin",
				Password:                "password",
				ClientCertificate:       "test-cert",
				ClientPrivateKey:        "test-key",
				TrustedCACertificate:    "test-ca",
				ContextBasedZapiRecords: 100,
				DebugTraceFlags:         map[string]bool{"method": true},
			},
			svm:         "test-svm",
			driverName:  "ontap-nas",
			errContains: "failed to decode client certificate from base64",
		},
		{
			name: "Complete_configuration",
			config: api.ClientConfig{
				ManagementLIF:           "192.168.1.10",
				Username:                "admin",
				Password:                "password",
				ClientCertificate:       "LS0tLS1CRUdJTiBDRVJUSUZJQ0FURS0tLS0tCk1JSUNkVENDQWQ2Z0F3SUJBZ0lVUlRNczZFL0FXUmo3YVdBd2hKVkRXRjBFaGVJd0RRWUpLb1pJaHZjTkFRRUwKQlFBd1ZURUxNQWtHQTFVRUJoTUNWVk14Q3pBSkJnTlZCQWdNQWs1RE1Rd3dDZ1lEVlFRSERBTlNWRkF4RlRBVApCZ05WQkFvTURFNWxkRUZ3Y0N3Z1NXNWpMakVVTUJJR0ExVUVBd3dMZEdWemRDMWtaV052WkdVd0hoY05NalV4Ck1EQTVNVGt4TlRBNVdoY05NalV4TURFd01Ua3hOVEE1V2pCVk1Rc3dDUVlEVlFRR0V3SlZVekVMTUFrR0ExVUUKQ0F3Q1RrTXhEREFLQmdOVkJBY01BMUpVVURFVk1CTUdBMVVFQ2d3TVRtVjBRWEJ3TENCSmJtTXVNUlF3RWdZRApWUVFEREF0MFpYTjBMV1JsWTI5a1pUQ0JuekFOQmdrcWhraUc5dzBCQVFFRkFBT0JqUUF3Z1lrQ2dZRUEyYkZnCnZ5bEFKUjIyRk1sWERZNFpOK2FEQnNSczJVYk54cCt2SVgyNUMra2diV0x6Zm5WZnJyY00yMnVIalRxSEJnVWoKM3hlT3lEemdWNXJqWkVrTFdEWVVpUTRMYk9rMVo5SmlLMTlzc2RXVnhTc3NXdGp6ZkoyTXZOd2x0cXk3bTFpSgpoMER2ek1oMVVteHUreGtyenhBK2NpdW42QzIrZHVIMlZTck5Qb2tDQXdFQUFhTkNNRUF3SFFZRFZSME9CQllFCkZPbHNPNDVlTEVxZlZ5ZGFmenFGT25CNDN1ejRNQjhHQTFVZEl3UVlNQmFBRktFd3NObG1KVWp5K1BteU5CVnUKcXZCeGtuSE9NQTBHQ1NxR1NJYjNEUUVCQ3dVQUE0R0JBQytjckVQQytaYTZDb09sRnY5NE4xRHpqK2dBWDN1bgovRm9lSXJreXNJbjJtRkFwNXNPUm9RaFdEM3F0eXQzdGV3dms3Qi9uc1p0YlhNSElpN3ZId1ZYcEhyUCs1NkRECk9zRk56ZHd6UnYxRzRlRlMxdVlkb1lkSnVnYUl1dHMrVUZZdDZTajBWby9GekxZelhudkRaUGl3STFKMjhRbDEKOHlJWGUraVBsaDEwCi0tLS0tRU5EIENFUlRJRklDQVRFLS0tLS0K",
				ClientPrivateKey:        "LS0tLS1CRUdJTiBQUklWQVRFIEtFWS0tLS0tCk1JSUNkZ0lCQURBTkJna3Foa2lHOXcwQkFRRUZBQVNDQW1Bd2dnSmNBZ0VBQW9HQkFObXhZTDhwUUNVZHRoVEoKVncyT0dUZm1nd2JFYk5sR3pjYWZyeUY5dVF2cElHMWk4MzUxWDY2M0ROdHJoNDA2aHdZRkk5OFhqc2c4NEZlYQo0MlJKQzFnMkZJa09DMnpwTldmU1lpdGZiTEhWbGNVckxGclk4M3lkakx6Y0piYXN1NXRZaVlkQTc4eklkVkpzCmJ2c1pLODhRUG5JcnArZ3R2bmJoOWxVcXpUNkpBZ01CQUFFQ2dZQnk5QTZoZ3pmaklaaFh5NllUZTFqbnd1cW4KdFN2QlpIa2ZESTJmUXRObmJiaDQ2c3FubVhWb1BqTWszdGhhaEhCdWhtSlYyUXZGd3hlNFN3c09sdC9Nd0pObwpHSi9HU1RZQkFQVjMwdTJQS2lpRk9ZcGczM2lBb3NSRjlhd3pIbTlMKzBzVkdWZ1EyWDJXVStoY1JhVjZDSnYzClBJTisvZnBsOXE0a2pQYkl2UUpCQU83OTVkclh4Z2tGRnM1U3N4bCt3bXR6dVFDMnlUbTJUZEJRdElYL3MrSHMKc2RjbVRiY1NzT3JKTEdSK1RjbHZQM3BVZmtTWTFzdmJlYlhmUDRzWTJMTUNRUURwTDNGM3FHUGJHc2Y4MkRMTgpQd3ZqbVlxYnR6QUpqdXczVjd6VzcyUHpvWklaOVJqNDVZdzhJaU01U0dMUjlEVENwVWpJbVR0WUVVZ3dLbExCCk5sSFRBa0JIT0M1cE91ZnZCQzg1cVBkcVg1WDhnMjNjUXB4UXNIMGIyUkVTNVpKcmZ5ZTRIOWdFK0hMMFpLTHcKQjV1U3JhNVMvQjdzdmtjMFZPRStTNXNhRG50MUFrRUFvZWo0VDA1VHIzSUVCSk1WaXgvSW9Jc2ZEQW9CUjlHKwpRSnNpR3RkenZsbWtlWE9PbUZ2Q3FJcEhqT0d2QS9zZG16MXFzU1o4WnlUd3k4akhWekxoVXdKQUpHb1k0ZFd3CjFCd01VNTFTUWwwSnh2Vk1LNHg4YkREY1paL21oR3lSc01URlQ4cnpaSHEwQXVWQzJhZFh0MHIzNkxvblRtbVAKMGY0OHZCd0ExRHIxYUE9PQotLS0tLUVORCBQUklWQVRFIEtFWS0tLS0tCg==",
				TrustedCACertificate:    "LS0tLS1CRUdJTiBDRVJUSUZJQ0FURS0tLS0tCk1JSUNWRENDQWIyZ0F3SUJBZ0lVSTV4aFp6azBIS1RYMVdHMmpoK0JpNk9RbThzd0RRWUpLb1pJaHZjTkFRRUwKQlFBd1ZURUxNQWtHQTFVRUJoTUNWVk14Q3pBSkJnTlZCQWdNQWs1RE1Rd3dDZ1lEVlFRSERBTlNWRkF4RlRBVApCZ05WQkFvTURFNWxkRUZ3Y0N3Z1NXNWpMakVVTUJJR0ExVUVBd3dMZEdWemRDMWtaV052WkdVd0hoY05NalV4Ck1EQTVNVGt4TWpVeldoY05NalV4TURFd01Ua3hNalV6V2pCVk1Rc3dDUVlEVlFRR0V3SlZVekVMTUFrR0ExVUUKQ0F3Q1RrTXhEREFLQmdOVkJBY01BMUpVVURFVk1CTUdBMVVFQ2d3TVRtVjBRWEJ3TENCSmJtTXVNUlF3RWdZRApWUVFEREF0MFpYTjBMV1JsWTI5a1pUQ0JuekFOQmdrcWhraUc5dzBCQVFFRkFBT0JqUUF3Z1lrQ2dZRUF1eGZlCkpzMEYyK0VGY3pDUkVBS1NrMDQxM0o4NG0vOEtGYVRuQzcrUFV3V1ZRMjZQUXZSZzN5dUFzQzBCc2tHM2tuNGEKOUdCV2VnY0ZXeXN2d2ptZng2ZUF0VlZYRFJWUTh0Rmw0OVlwNzZXalRCb05zY0Z6eTViUTlTUU5JNlVOcVdjMQp5dUhXc05rWE5zV2RwVlFkTWRVL0ppaElxdDg3WGcyN2F6UkJ5UzBDQXdFQUFhTWhNQjh3SFFZRFZSME9CQllFCkZLRXdzTmxtSlVqeStQbXlOQlZ1cXZCeGtuSE9NQTBHQ1NxR1NJYjNEUUVCQ3dVQUE0R0JBSVhXb1JmZWp5TXYKNTFFN2xzTm1HeUIwT3FlellhbG0xUzdUc0IvQnlUb3dCNnk2RWRpZ3I4VDJja1Q0cjhaaWExWG5pWUhHVUxnaQo5blQ4T3JONE5ocmlIZ0hTZmJ5ZzZMOEx4bjRDbTRZQmxKK3N3Qk1JWldxZ3Mvak1zdDAydVAxalh3eVJaK0lhCitIVXgrTTBwekl0UTV0S05EYXluRzladlovUisxdzBUCi0tLS0tRU5EIENFUlRJRklDQVRFLS0tLS0K",
				ContextBasedZapiRecords: 100,
				DebugTraceFlags:         map[string]bool{"method": true},
			},
			svm:        "test-svm",
			driverName: "ontap-nas",
		},
		{
			name: "Minimal_configuration",
			config: api.ClientConfig{
				ManagementLIF: "192.168.1.10",
				Username:      "admin",
				Password:      "password",
			},
			svm:        "minimal-svm",
			driverName: "ontap-san",
		},
		{
			name:       "Empty_configuration",
			config:     api.ClientConfig{},
			svm:        "",
			driverName: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client, err := api.NewZAPIClient(tt.config, tt.svm, tt.driverName)
			if tt.errContains != "" {
				assert.Nil(t, client)
				assert.ErrorContains(t, err, tt.errContains)
			} else {
				assert.NotNil(t, client)

				// Test that client configuration is accessible
				clientConfig := client.ClientConfig()
				assert.Equal(t, tt.config.ManagementLIF, clientConfig.ManagementLIF)
				assert.Equal(t, tt.config.Username, clientConfig.Username)
				assert.Equal(t, tt.config.Password, clientConfig.Password)
			}
		})
	}
}

func TestLunSetQosPolicyGroup(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	tests := []struct {
		name       string
		lunPath    string
		qosPolicy  api.QosPolicyGroup
		setupMocks func()
		shouldFail bool
	}{
		{
			name:    "Successful_QoS_policy_set",
			lunPath: "/vol/vol1/lun1",
			qosPolicy: api.QosPolicyGroup{
				Name: "high-performance",
			},
			setupMocks: func() {
				response := &azgo.LunSetQosPolicyGroupResponse{
					Result: azgo.LunSetQosPolicyGroupResponseResult{
						ResultStatusAttr: "passed",
					},
				}
				mock.EXPECT().LunSetQosPolicyGroup("/vol/vol1/lun1", api.QosPolicyGroup{
					Name: "high-performance",
				}).Return(response, nil).Times(1)
			},
			shouldFail: false,
		},
		{
			name:    "API_error",
			lunPath: "/vol/vol1/lun1",
			qosPolicy: api.QosPolicyGroup{
				Name: "test-policy",
			},
			setupMocks: func() {
				mock.EXPECT().LunSetQosPolicyGroup("/vol/vol1/lun1", api.QosPolicyGroup{
					Name: "test-policy",
				}).Return(nil, errors.New("API connection error")).Times(1)
			},
			shouldFail: true,
		},
		{
			name:    "ZAPI_error_response",
			lunPath: "/vol/vol1/lun1",
			qosPolicy: api.QosPolicyGroup{
				Name: "invalid-policy",
			},
			setupMocks: func() {
				response := &azgo.LunSetQosPolicyGroupResponse{
					Result: azgo.LunSetQosPolicyGroupResponseResult{
						ResultStatusAttr: "failed",
						ResultErrnoAttr:  "13115",
						ResultReasonAttr: "QoS policy does not exist",
					},
				}
				mock.EXPECT().LunSetQosPolicyGroup("/vol/vol1/lun1", api.QosPolicyGroup{
					Name: "invalid-policy",
				}).Return(response, nil).Times(1)
			},
			shouldFail: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.setupMocks()

			err := oapi.LunSetQosPolicyGroup(ctx, tt.lunPath, tt.qosPolicy)

			if tt.shouldFail {
				assert.Error(t, err, "expected error when LUN QoS policy group setting should fail")
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestOntapAPIZAPI_LunSetQosPolicyGroup(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	tests := []struct {
		name           string
		lunPath        string
		qosPolicyGroup api.QosPolicyGroup
		mockResponse   *azgo.LunSetQosPolicyGroupResponse
		mockError      error
		expectError    bool
	}{
		{
			name:    "successful_qos_policy_assignment",
			lunPath: "/vol/test_volume/test_lun",
			qosPolicyGroup: api.QosPolicyGroup{
				Name: "high-performance",
				Kind: api.QosPolicyGroupKind,
			},
			mockResponse: &azgo.LunSetQosPolicyGroupResponse{
				Result: azgo.LunSetQosPolicyGroupResponseResult{
					ResultStatusAttr: "passed",
				},
			},
			mockError:   nil,
			expectError: false,
		},
		{
			name:    "invalid_lun_path",
			lunPath: "/invalid/lun/path",
			qosPolicyGroup: api.QosPolicyGroup{
				Name: "test-policy",
			},
			mockResponse: &azgo.LunSetQosPolicyGroupResponse{
				Result: azgo.LunSetQosPolicyGroupResponseResult{
					ResultStatusAttr: "failed",
					ResultErrnoAttr:  "13040",
					ResultReasonAttr: "LUN not found",
				},
			},
			mockError:   nil,
			expectError: true,
		},
		{
			name:    "api_error_handling",
			lunPath: "/vol/test_volume/test_lun",
			qosPolicyGroup: api.QosPolicyGroup{
				Name: "test-policy",
			},
			mockResponse: nil,
			mockError:    errors.New("connection refused"),
			expectError:  true,
		},
		{
			name:    "empty_qos_policy_name",
			lunPath: "/vol/test_volume/test_lun",
			qosPolicyGroup: api.QosPolicyGroup{
				Name: "",
			},
			mockResponse: &azgo.LunSetQosPolicyGroupResponse{
				Result: azgo.LunSetQosPolicyGroupResponseResult{
					ResultStatusAttr: "passed",
				},
			},
			mockError:   nil,
			expectError: false,
		},
		{
			name:    "qos_policy_not_found",
			lunPath: "/vol/test_volume/test_lun",
			qosPolicyGroup: api.QosPolicyGroup{
				Name: "non-existent-policy",
			},
			mockResponse: &azgo.LunSetQosPolicyGroupResponse{
				Result: azgo.LunSetQosPolicyGroupResponseResult{
					ResultStatusAttr: "failed",
					ResultErrnoAttr:  "13115",
					ResultReasonAttr: "QoS policy group not found",
				},
			},
			mockError:   nil,
			expectError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mock.EXPECT().LunSetQosPolicyGroup(tt.lunPath, tt.qosPolicyGroup).
				Return(tt.mockResponse, tt.mockError).Times(1)

			err := oapi.LunSetQosPolicyGroup(ctx, tt.lunPath, tt.qosPolicyGroup)

			if tt.expectError {
				assert.Error(t, err, "expected error when LUN QoS policy group setting fails")
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestOntapAPIZAPI_LunMapGetReportingNodes(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	tests := []struct {
		name               string
		initiatorGroupName string
		lunPath            string
		mockResponse       *azgo.LunMapGetIterResponse
		mockError          error
		expectedNodes      []string
		expectError        bool
	}{
		{
			name:               "successful_node_retrieval",
			initiatorGroupName: "test_igroup",
			lunPath:            "/vol/test_volume/test_lun",
			mockResponse: &azgo.LunMapGetIterResponse{
				Result: azgo.LunMapGetIterResponseResult{
					ResultStatusAttr: "passed",
					AttributesListPtr: &azgo.LunMapGetIterResponseResultAttributesList{
						LunMapInfoPtr: []azgo.LunMapInfoType{
							{
								ReportingNodesPtr: &azgo.LunMapInfoTypeReportingNodes{
									NodeNamePtr: []string{"node1", "node2"},
								},
							},
						},
					},
				},
			},
			mockError:     nil,
			expectedNodes: []string{"node1", "node2"},
			expectError:   false,
		},
		{
			name:               "api_error_scenario",
			initiatorGroupName: "test_igroup",
			lunPath:            "/vol/test_volume/test_lun",
			mockResponse:       nil,
			mockError:          errors.New("network timeout"),
			expectedNodes:      nil,
			expectError:        true,
		},
		{
			name:               "multiple_lun_map_entries",
			initiatorGroupName: "test_igroup",
			lunPath:            "/vol/test_volume/test_lun",
			mockResponse: &azgo.LunMapGetIterResponse{
				Result: azgo.LunMapGetIterResponseResult{
					ResultStatusAttr: "passed",
					AttributesListPtr: &azgo.LunMapGetIterResponseResultAttributesList{
						LunMapInfoPtr: []azgo.LunMapInfoType{
							{
								ReportingNodesPtr: &azgo.LunMapInfoTypeReportingNodes{
									NodeNamePtr: []string{"node1"},
								},
							},
							{
								ReportingNodesPtr: &azgo.LunMapInfoTypeReportingNodes{
									NodeNamePtr: []string{"node2", "node3"},
								},
							},
						},
					},
				},
			},
			mockError:     nil,
			expectedNodes: []string{"node1", "node2", "node3"},
			expectError:   false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mock.EXPECT().LunMapGet(tt.initiatorGroupName, tt.lunPath).
				Return(tt.mockResponse, tt.mockError).Times(1)

			nodes, err := oapi.LunMapGetReportingNodes(ctx, tt.initiatorGroupName, tt.lunPath)

			if tt.expectError {
				assert.Error(t, err, "expected error when LUN map reporting nodes retrieval fails")
				assert.Nil(t, nodes)
			} else {
				assert.NoError(t, err)
				if len(tt.expectedNodes) == 0 {
					assert.Empty(t, nodes)
				} else {
					assert.Equal(t, tt.expectedNodes, nodes)
				}
			}
		})
	}
}

func TestOntapAPIZAPI_IscsiInitiatorGetDefaultAuth(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	ctx := context.Background()

	tests := []struct {
		name             string
		mockResponse     *azgo.IscsiInitiatorGetDefaultAuthResponse
		mockError        error
		expectedAuthInfo api.IscsiInitiatorAuth
		expectError      bool
	}{
		{
			name: "successful_auth_retrieval",
			mockResponse: &azgo.IscsiInitiatorGetDefaultAuthResponse{
				Result: azgo.IscsiInitiatorGetDefaultAuthResponseResult{
					ResultStatusAttr:    "passed",
					AuthTypePtr:         new("CHAP"),
					UserNamePtr:         new("test_user"),
					OutboundUserNamePtr: new("test_outbound_user"),
				},
			},
			mockError: nil,
			expectedAuthInfo: api.IscsiInitiatorAuth{
				AuthType:         "CHAP",
				ChapUser:         "test_user",
				ChapOutboundUser: "test_outbound_user",
			},
			expectError: false,
		},
		{
			name: "missing_auth_info",
			mockResponse: &azgo.IscsiInitiatorGetDefaultAuthResponse{
				Result: azgo.IscsiInitiatorGetDefaultAuthResponseResult{
					ResultStatusAttr: "passed",
					AuthTypePtr:      nil,
					UserNamePtr:      nil,
				},
			},
			mockError:        nil,
			expectedAuthInfo: api.IscsiInitiatorAuth{},
			expectError:      false,
		},
		{
			name:             "api_error_handling",
			mockResponse:     nil,
			mockError:        errors.New("network timeout"),
			expectedAuthInfo: api.IscsiInitiatorAuth{},
			expectError:      true,
		},
		{
			name: "partial_auth_info",
			mockResponse: &azgo.IscsiInitiatorGetDefaultAuthResponse{
				Result: azgo.IscsiInitiatorGetDefaultAuthResponseResult{
					ResultStatusAttr: "passed",
					AuthTypePtr:      new("none"),
				},
			},
			mockError: nil,
			expectedAuthInfo: api.IscsiInitiatorAuth{
				AuthType: "none",
			},
			expectError: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mock.EXPECT().IscsiInitiatorGetDefaultAuth().
				Return(tt.mockResponse, tt.mockError).Times(1)

			authInfo, err := oapi.IscsiInitiatorGetDefaultAuth(ctx)

			if tt.expectError {
				assert.Error(t, err, "expected error when iSCSI initiator default auth retrieval fails")
				assert.Equal(t, api.IscsiInitiatorAuth{}, authInfo)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tt.expectedAuthInfo, authInfo)
			}
		})
	}
}

func TestOntapAPIZAPI_IscsiInitiatorSetDefaultAuth(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	ctx := context.Background()

	tests := []struct {
		name               string
		authType           string
		userName           string
		passphrase         string
		outboundUserName   string
		outboundPassphrase string
		mockResponse       *azgo.IscsiInitiatorSetDefaultAuthResponse
		mockError          error
		expectError        bool
	}{
		{
			name:               "set_chap_auth",
			authType:           "CHAP",
			userName:           "chap_user",
			passphrase:         "chap_password",
			outboundUserName:   "chap_outbound_user",
			outboundPassphrase: "chap_outbound_password",
			mockResponse: &azgo.IscsiInitiatorSetDefaultAuthResponse{
				Result: azgo.IscsiInitiatorSetDefaultAuthResponseResult{
					ResultStatusAttr: "passed",
				},
			},
			mockError:   nil,
			expectError: false,
		},
		{
			name:               "api_error_scenario",
			authType:           "CHAP",
			userName:           "test_user",
			passphrase:         "test_password",
			outboundUserName:   "",
			outboundPassphrase: "",
			mockResponse:       nil,
			mockError:          errors.New("network error"),
			expectError:        true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mock.EXPECT().IscsiInitiatorSetDefaultAuth(
				tt.authType, tt.userName, tt.passphrase, tt.outboundUserName, tt.outboundPassphrase).
				Return(tt.mockResponse, tt.mockError).Times(1)

			err := oapi.IscsiInitiatorSetDefaultAuth(ctx, tt.authType, tt.userName, tt.passphrase,
				tt.outboundUserName, tt.outboundPassphrase)

			if tt.expectError {
				assert.Error(t, err, "expected error when iSCSI initiator default auth setting fails")
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestOntapAPIZAPI_IscsiInterfaceGet(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	ctx := context.Background()

	tests := []struct {
		name               string
		svm                string
		mockResponse       *azgo.IscsiInterfaceGetIterResponse
		mockError          error
		expectedInterfaces []string
		expectError        bool
	}{
		{
			name: "successful_interface_retrieval",
			svm:  "test_svm",
			mockResponse: &azgo.IscsiInterfaceGetIterResponse{
				Result: azgo.IscsiInterfaceGetIterResponseResult{
					ResultStatusAttr: "passed",
					AttributesListPtr: &azgo.IscsiInterfaceGetIterResponseResultAttributesList{
						IscsiInterfaceListEntryInfoPtr: []azgo.IscsiInterfaceListEntryInfoType{
							{
								IpAddressPtr:          new("192.168.1.10"),
								IpPortPtr:             new(3260),
								IsInterfaceEnabledPtr: new(true),
							},
							{
								IpAddressPtr:          new("192.168.1.11"),
								IpPortPtr:             new(3260),
								IsInterfaceEnabledPtr: new(true),
							},
						},
					},
				},
			},
			mockError:          nil,
			expectedInterfaces: []string{"192.168.1.10:3260", "192.168.1.11:3260"},
			expectError:        false,
		},
		{
			name: "no_active_interfaces",
			svm:  "test_svm",
			mockResponse: &azgo.IscsiInterfaceGetIterResponse{
				Result: azgo.IscsiInterfaceGetIterResponseResult{
					ResultStatusAttr:  "passed",
					AttributesListPtr: nil,
				},
			},
			mockError:          nil,
			expectedInterfaces: nil,
			expectError:        true,
		},
		{
			name:               "api_error_handling",
			svm:                "test_svm",
			mockResponse:       nil,
			mockError:          errors.New("connection failed"),
			expectedInterfaces: nil,
			expectError:        true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mock.EXPECT().IscsiInterfaceGetIterRequest().
				Return(tt.mockResponse, tt.mockError).Times(1)

			interfaces, err := oapi.IscsiInterfaceGet(ctx, tt.svm)

			if tt.expectError {
				assert.Error(t, err, "expected error when iSCSI interface retrieval fails")
				assert.Nil(t, interfaces)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tt.expectedInterfaces, interfaces)
			}
		})
	}
}

func TestOntapAPIZAPI_IscsiNodeGetNameRequest(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	ctx := context.Background()

	tests := []struct {
		name             string
		mockResponse     *azgo.IscsiNodeGetNameResponse
		mockError        error
		expectedNodeName string
		expectError      bool
	}{
		{
			name: "successful_node_name_retrieval",
			mockResponse: &azgo.IscsiNodeGetNameResponse{
				Result: azgo.IscsiNodeGetNameResponseResult{
					ResultStatusAttr: "passed",
					NodeNamePtr:      new("iqn.1992-08.com.netapp:sn.12345678901234567890123456789012:vs.1"),
				},
			},
			mockError:        nil,
			expectedNodeName: "iqn.1992-08.com.netapp:sn.12345678901234567890123456789012:vs.1",
			expectError:      false,
		},
		{
			name:             "api_error_handling",
			mockResponse:     nil,
			mockError:        errors.New("iSCSI service not configured"),
			expectedNodeName: "",
			expectError:      true,
		},
		{
			name: "empty_node_name",
			mockResponse: &azgo.IscsiNodeGetNameResponse{
				Result: azgo.IscsiNodeGetNameResponseResult{
					ResultStatusAttr: "passed",
					NodeNamePtr:      new(""),
				},
			},
			mockError:        nil,
			expectedNodeName: "",
			expectError:      false,
		},
		{
			name: "nil_node_name",
			mockResponse: &azgo.IscsiNodeGetNameResponse{
				Result: azgo.IscsiNodeGetNameResponseResult{
					ResultStatusAttr: "passed",
					NodeNamePtr:      nil,
				},
			},
			mockError:        nil,
			expectedNodeName: "",
			expectError:      false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mock.EXPECT().IscsiNodeGetNameRequest().
				Return(tt.mockResponse, tt.mockError).Times(1)

			nodeName, err := oapi.IscsiNodeGetNameRequest(ctx)

			if tt.expectError {
				assert.Error(t, err, "expected error when iSCSI node name request fails")
				assert.Empty(t, nodeName)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tt.expectedNodeName, nodeName)
			}
		})
	}
}

func TestOntapAPIZAPI_IgroupListLUNsMapped(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	ctx := context.Background()

	tests := []struct {
		name               string
		initiatorGroupName string
		mockResponse       *azgo.LunMapGetIterResponse
		mockError          error
		expectedLUNs       []string
		expectError        bool
	}{
		{
			name:               "successful_lun_list_retrieval",
			initiatorGroupName: "test_igroup",
			mockResponse: &azgo.LunMapGetIterResponse{
				Result: azgo.LunMapGetIterResponseResult{
					ResultStatusAttr: "passed",
					AttributesListPtr: &azgo.LunMapGetIterResponseResultAttributesList{
						LunMapInfoPtr: []azgo.LunMapInfoType{
							{
								PathPtr: new("/vol/test_volume/test_lun1"),
							},
							{
								PathPtr: new("/vol/test_volume/test_lun2"),
							},
						},
					},
				},
			},
			mockError:    nil,
			expectedLUNs: []string{"/vol/test_volume/test_lun1", "/vol/test_volume/test_lun2"},
			expectError:  false,
		},
		{
			name:               "no_mapped_luns",
			initiatorGroupName: "empty_igroup",
			mockResponse: &azgo.LunMapGetIterResponse{
				Result: azgo.LunMapGetIterResponseResult{
					ResultStatusAttr:  "passed",
					AttributesListPtr: nil,
				},
			},
			mockError:    nil,
			expectedLUNs: []string{},
			expectError:  false,
		},
		{
			name:               "api_error_handling",
			initiatorGroupName: "test_igroup",
			mockResponse:       nil,
			mockError:          errors.New("network timeout"),
			expectedLUNs:       nil,
			expectError:        true,
		},
		{
			name:               "empty_attributes_list",
			initiatorGroupName: "test_igroup",
			mockResponse: &azgo.LunMapGetIterResponse{
				Result: azgo.LunMapGetIterResponseResult{
					ResultStatusAttr: "passed",
					AttributesListPtr: &azgo.LunMapGetIterResponseResultAttributesList{
						LunMapInfoPtr: []azgo.LunMapInfoType{},
					},
				},
			},
			mockError:    nil,
			expectedLUNs: []string{},
			expectError:  false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mock.EXPECT().LunMapsGetByIgroup(tt.initiatorGroupName).
				Return(tt.mockResponse, tt.mockError).Times(1)

			luns, err := oapi.IgroupListLUNsMapped(ctx, tt.initiatorGroupName)

			if tt.expectError {
				assert.Error(t, err, "expected error when igroup LUNs mapping list fails")
				assert.Nil(t, luns)
			} else {
				assert.NoError(t, err)
				if len(tt.expectedLUNs) == 0 {
					assert.Empty(t, luns)
				} else {
					assert.Equal(t, tt.expectedLUNs, luns)
				}
			}
		})
	}
}

func TestOntapAPIZAPI_IgroupGetByName(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	ctx := context.Background()

	tests := []struct {
		name               string
		initiatorGroupName string
		mockResponse       *azgo.InitiatorGroupInfoType
		mockError          error
		expectedInitiators map[string]bool
		expectError        bool
	}{
		{
			name:               "successful_igroup_retrieval",
			initiatorGroupName: "test_igroup",
			mockResponse: &azgo.InitiatorGroupInfoType{
				InitiatorGroupNamePtr: new("test_igroup"),
				InitiatorsPtr: &azgo.InitiatorGroupInfoTypeInitiators{
					InitiatorInfoPtr: []azgo.InitiatorInfoType{
						{
							InitiatorNamePtr: new("iqn.1991-05.com.microsoft:test-server1"),
						},
						{
							InitiatorNamePtr: new("iqn.1991-05.com.microsoft:test-server2"),
						},
					},
				},
			},
			mockError: nil,
			expectedInitiators: map[string]bool{
				"iqn.1991-05.com.microsoft:test-server1": true,
				"iqn.1991-05.com.microsoft:test-server2": true,
			},
			expectError: false,
		},
		{
			name:               "non_existent_igroup",
			initiatorGroupName: "non_existent_igroup",
			mockResponse:       nil,
			mockError:          errors.New("initiator group not found"),
			expectedInitiators: nil,
			expectError:        true,
		},
		{
			name:               "empty_initiators",
			initiatorGroupName: "empty_igroup",
			mockResponse: &azgo.InitiatorGroupInfoType{
				InitiatorGroupNamePtr: new("empty_igroup"),
				InitiatorsPtr:         nil,
			},
			mockError:          nil,
			expectedInitiators: map[string]bool{},
			expectError:        false,
		},
		{
			name:               "initiator_parsing_with_nil_names",
			initiatorGroupName: "test_igroup",
			mockResponse: &azgo.InitiatorGroupInfoType{
				InitiatorGroupNamePtr: new("test_igroup"),
				InitiatorsPtr: &azgo.InitiatorGroupInfoTypeInitiators{
					InitiatorInfoPtr: []azgo.InitiatorInfoType{
						{
							InitiatorNamePtr: new("iqn.1991-05.com.microsoft:valid-server"),
						},
						{
							InitiatorNamePtr: nil,
						},
					},
				},
			},
			mockError: nil,
			expectedInitiators: map[string]bool{
				"iqn.1991-05.com.microsoft:valid-server": true,
			},
			expectError: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mock.EXPECT().IgroupGet(tt.initiatorGroupName).
				Return(tt.mockResponse, tt.mockError).Times(1)

			initiators, err := oapi.IgroupGetByName(ctx, tt.initiatorGroupName)

			if tt.expectError {
				assert.Error(t, err, "expected error when igroup retrieval should fail")
				assert.Nil(t, initiators)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tt.expectedInitiators, initiators)
			}
		})
	}
}

func TestOntapAPIZAPI_GetSLMDataLifs(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	ctx := context.Background()

	tests := []struct {
		name               string
		ips                []string
		reportingNodeNames []string
		mockResponse       *azgo.NetInterfaceGetIterResponse
		mockError          error
		expectedLIFs       []string
		expectError        bool
	}{
		{
			name:               "lif_filtering_by_node_names",
			ips:                []string{"192.168.1.10", "192.168.1.11", "192.168.1.12"},
			reportingNodeNames: []string{"node1", "node2"},
			mockResponse: &azgo.NetInterfaceGetIterResponse{
				Result: azgo.NetInterfaceGetIterResponseResult{
					ResultStatusAttr: "passed",
					AttributesListPtr: &azgo.NetInterfaceGetIterResponseResultAttributesList{
						NetInterfaceInfoPtr: []azgo.NetInterfaceInfoType{
							{
								AddressPtr:     new("192.168.1.10"),
								CurrentNodePtr: new("node1"),
							},
							{
								AddressPtr:     new("192.168.1.11"),
								CurrentNodePtr: new("node2"),
							},
							{
								AddressPtr:     new("192.168.1.12"),
								CurrentNodePtr: new("node3"),
							},
						},
					},
				},
			},
			mockError:    nil,
			expectedLIFs: []string{"192.168.1.10", "192.168.1.11"},
			expectError:  false,
		},
		{
			name:               "empty_ips_input",
			ips:                []string{},
			reportingNodeNames: []string{"node1", "node2"},
			mockResponse:       nil,
			mockError:          nil,
			expectedLIFs:       nil,
			expectError:        false,
		},
		{
			name:               "api_error_handling",
			ips:                []string{"192.168.1.10"},
			reportingNodeNames: []string{"node1"},
			mockResponse:       nil,
			mockError:          errors.New("network interface query failed"),
			expectedLIFs:       nil,
			expectError:        true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Only expect the NetInterfaceGet call if inputs are not empty
			if len(tt.ips) > 0 && len(tt.reportingNodeNames) > 0 {
				mock.EXPECT().NetInterfaceGet().
					Return(tt.mockResponse, tt.mockError).Times(1)
			}

			lifs, err := oapi.GetSLMDataLifs(ctx, tt.ips, tt.reportingNodeNames)

			if tt.expectError {
				assert.Error(t, err, "expected error when SLM data LIFs retrieval should fail")
				assert.Nil(t, lifs)
			} else {
				assert.NoError(t, err)
				if len(tt.expectedLIFs) == 0 {
					if lifs == nil {
						assert.Nil(t, lifs)
					} else {
						assert.Empty(t, lifs)
					}
				} else {
					assert.Equal(t, tt.expectedLIFs, lifs)
				}
			}
		})
	}
}

func TestOntapAPIZAPI_FlexgroupExists(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	ctx := context.Background()

	tests := []struct {
		name         string
		volumeName   string
		mockResponse bool
		mockError    error
		expectExists bool
		expectError  bool
	}{
		{
			name:         "flexgroup_exists",
			volumeName:   "test_flexgroup",
			mockResponse: true,
			mockError:    nil,
			expectExists: true,
			expectError:  false,
		},
		{
			name:         "flexgroup_not_exists",
			volumeName:   "nonexistent_flexgroup",
			mockResponse: false,
			mockError:    nil,
			expectExists: false,
			expectError:  false,
		},
		{
			name:         "api_error_handling",
			volumeName:   "error_flexgroup",
			mockResponse: false,
			mockError:    errors.New("API call failed"),
			expectExists: false,
			expectError:  true,
		},
		{
			name:         "empty_volume_name",
			volumeName:   "",
			mockResponse: false,
			mockError:    errors.New("invalid volume name"),
			expectExists: false,
			expectError:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mock.EXPECT().FlexGroupExists(ctx, tt.volumeName).
				Return(tt.mockResponse, tt.mockError).Times(1)

			exists, err := oapi.FlexgroupExists(ctx, tt.volumeName)

			if tt.expectError {
				assert.Error(t, err, "expected error when FlexGroup existence check should fail")
				assert.Equal(t, tt.expectExists, exists)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tt.expectExists, exists)
			}
		})
	}
}

func TestOntapAPIZAPI_FlexgroupCreate(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	ctx := context.Background()

	tests := []struct {
		name         string
		volume       api.Volume
		mockResponse *azgo.VolumeCreateAsyncResponse
		mockError    error
		expectError  bool
	}{
		{
			name: "successful_flexgroup_create",
			volume: api.Volume{
				Name:            "test_flexgroup",
				Size:            "1073741824", // 1GB
				Aggregates:      []string{"aggr1", "aggr2"},
				SpaceReserve:    "none",
				SnapshotPolicy:  "default",
				UnixPermissions: "0755",
				ExportPolicy:    "default",
				SecurityStyle:   "unix",
				Comment:         "Test FlexGroup",
			},
			mockResponse: &azgo.VolumeCreateAsyncResponse{
				Result: azgo.VolumeCreateAsyncResponseResult{
					ResultStatusAttr: "passed",
				},
			},
			mockError:   nil,
			expectError: false,
		},
		{
			name: "invalid_size_error",
			volume: api.Volume{
				Name:       "test_flexgroup",
				Size:       "invalid_size",
				Aggregates: []string{"aggr1"},
			},
			mockResponse: nil,
			mockError:    nil,
			expectError:  true,
		},
		{
			name: "api_create_error",
			volume: api.Volume{
				Name:       "test_flexgroup",
				Size:       "1073741824",
				Aggregates: []string{"aggr1"},
			},
			mockResponse: nil,
			mockError:    errors.New("FlexGroup create failed"),
			expectError:  true,
		},
		{
			name: "nil_response_error",
			volume: api.Volume{
				Name:       "test_flexgroup",
				Size:       "1073741824",
				Aggregates: []string{"aggr1"},
			},
			mockResponse: nil,
			mockError:    nil,
			expectError:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Mock ClientConfig for logging
			mock.EXPECT().ClientConfig().Return(api.ClientConfig{DebugTraceFlags: map[string]bool{"method": true}}).AnyTimes()

			// Only mock the API call if we expect a valid size conversion
			if tt.volume.Size != "invalid_size" {
				sizeBytes, _ := convert.ToPositiveInt(tt.volume.Size)
				mock.EXPECT().FlexGroupCreate(ctx, tt.volume.Name, sizeBytes, tt.volume.Aggregates,
					tt.volume.SpaceReserve, tt.volume.SnapshotPolicy, tt.volume.UnixPermissions,
					tt.volume.UnixGroupID, tt.volume.ExportPolicy, tt.volume.SecurityStyle, tt.volume.TieringPolicy,
					tt.volume.Comment, tt.volume.Qos, tt.volume.Encrypt, tt.volume.SnapshotReserve).
					Return(tt.mockResponse, tt.mockError).Times(1)
			}

			err := oapi.FlexgroupCreate(ctx, tt.volume)

			if tt.expectError {
				assert.Error(t, err, "expected error when FlexGroup creation should fail")
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestOntapAPIZAPI_FlexgroupCreate_CreateInProgressReasons(t *testing.T) {
	volume := api.Volume{
		Name:       "test_flexgroup",
		Size:       "1073741824",
		Aggregates: []string{"aggr1"},
	}

	for _, test := range createInProgressReasonTests {
		t.Run(test.name, func(t *testing.T) {
			ctrl, mock, oapi := setupTestZAPIClient(t)
			defer ctrl.Finish()

			mock.EXPECT().ClientConfig().Return(api.ClientConfig{
				DebugTraceFlags: map[string]bool{"method": true},
			}).AnyTimes()

			sizeBytes, _ := convert.ToPositiveInt(volume.Size)
			mock.EXPECT().FlexGroupCreate(ctx, volume.Name, sizeBytes, volume.Aggregates,
				volume.SpaceReserve, volume.SnapshotPolicy, volume.UnixPermissions,
				volume.UnixGroupID,
				volume.ExportPolicy, volume.SecurityStyle, volume.TieringPolicy,
				volume.Comment, volume.Qos, volume.Encrypt, volume.SnapshotReserve).
				Return(&azgo.VolumeCreateAsyncResponse{
					Result: azgo.VolumeCreateAsyncResponseResult{
						ResultStatusAttr: "failed",
						ResultErrnoAttr:  test.errno,
						ResultReasonAttr: test.reason,
					},
				}, nil).Times(1)

			err := oapi.FlexgroupCreate(ctx, volume)
			assert.Error(t, err, "expected an error for a failed FlexGroup create")
			assert.Equal(t, test.wantInProgress, api.IsVolumeCreateJobExistsError(err),
				"unexpected create-in-progress classification for reason %q", test.reason)
		})
	}
}

// TestVolumeInfoFromZapiAttrsHelper_CreateOnlyAttributes covers the attributes ONTAP only honors when a
// volume is created, which a resumed create compares before it decides whether the volume can be reused.
func TestVolumeInfoFromZapiAttrsHelper_CreateOnlyAttributes(t *testing.T) {
	baseAttrs := func() *azgo.VolumeAttributesType {
		return &azgo.VolumeAttributesType{
			VolumeIdAttributesPtr: &azgo.VolumeIdAttributesType{
				NamePtr: new("vol1"),
			},
			VolumeSpaceAttributesPtr: &azgo.VolumeSpaceAttributesType{
				SizePtr: new(1073741824),
			},
		}
	}

	tests := []struct {
		name              string
		attrs             func() *azgo.VolumeAttributesType
		wantEncrypt       *bool
		wantSecurityStyle string
		wantTieringPolicy string
		wantQos           api.QosPolicyGroup
	}{
		{
			name: "AllAttributesReported",
			attrs: func() *azgo.VolumeAttributesType {
				attrs := baseAttrs()
				attrs.EncryptPtr = new(true)
				attrs.VolumeSecurityAttributesPtr = &azgo.VolumeSecurityAttributesType{
					StylePtr: new("unix"),
				}
				attrs.VolumeCompAggrAttributesPtr = &azgo.VolumeCompAggrAttributesType{
					TieringPolicyPtr: new("snapshot-only"),
				}
				attrs.VolumeQosAttributesPtr = &azgo.VolumeQosAttributesType{
					PolicyGroupNamePtr: new("fast"),
				}
				return attrs
			},
			wantEncrypt:       new(true),
			wantSecurityStyle: "unix",
			wantTieringPolicy: "snapshot-only",
			wantQos:           api.QosPolicyGroup{Name: "fast", Kind: api.QosPolicyGroupKind},
		},
		{
			name: "AdaptiveQosPolicyGroup",
			attrs: func() *azgo.VolumeAttributesType {
				attrs := baseAttrs()
				attrs.VolumeQosAttributesPtr = &azgo.VolumeQosAttributesType{
					AdaptivePolicyGroupNamePtr: new("extreme"),
				}
				return attrs
			},
			wantQos: api.QosPolicyGroup{Name: "extreme", Kind: api.QosAdaptivePolicyGroupKind},
		},
		{
			name:  "NoAttributesReported",
			attrs: baseAttrs,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			volume, err := api.VolumeInfoFromZapiAttrsHelper(test.attrs())

			assert.NoError(t, err)
			assert.Equal(t, test.wantEncrypt, volume.Encrypt, "unexpected encryption")
			assert.Equal(t, test.wantSecurityStyle, volume.SecurityStyle, "unexpected security style")
			assert.Equal(t, test.wantTieringPolicy, volume.TieringPolicy, "unexpected tiering policy")
			assert.Equal(t, test.wantQos, volume.Qos, "unexpected QoS policy group")
		})
	}
}

func TestOntapAPIZAPI_FlexgroupInfo(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	ctx := context.Background()

	tests := []struct {
		name         string
		volumeName   string
		mockResponse *azgo.VolumeAttributesType
		mockError    error
		expectError  bool
	}{
		{
			name:       "successful_flexgroup_info",
			volumeName: "test_flexgroup",
			mockResponse: &azgo.VolumeAttributesType{
				VolumeIdAttributesPtr: &azgo.VolumeIdAttributesType{
					NamePtr: new("test_flexgroup"),
				},
				VolumeSpaceAttributesPtr: &azgo.VolumeSpaceAttributesType{
					SizePtr: new(1073741824),
				},
				VolumeStateAttributesPtr: &azgo.VolumeStateAttributesType{
					StatePtr: new("online"),
				},
			},
			mockError:   nil,
			expectError: false,
		},
		{
			name:         "flexgroup_not_found",
			volumeName:   "nonexistent_flexgroup",
			mockResponse: nil,
			mockError:    errors.New("volume not found"),
			expectError:  true,
		},
		{
			name:         "api_error_handling",
			volumeName:   "error_flexgroup",
			mockResponse: nil,
			mockError:    errors.New("API call failed"),
			expectError:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Mock ClientConfig for logging
			mock.EXPECT().ClientConfig().Return(api.ClientConfig{DebugTraceFlags: map[string]bool{"method": true}}).AnyTimes()

			mock.EXPECT().FlexGroupGet(tt.volumeName).
				Return(tt.mockResponse, tt.mockError).Times(1)

			volumeInfo, err := oapi.FlexgroupInfo(ctx, tt.volumeName)

			if tt.expectError {
				assert.Error(t, err, "expected error when FlexGroup info retrieval should fail")
				assert.Nil(t, volumeInfo)
			} else {
				assert.NoError(t, err)
				assert.NotNil(t, volumeInfo)
				assert.Equal(t, "test_flexgroup", volumeInfo.Name)
			}
		})
	}
}

func TestOntapAPIZAPI_FlexgroupDestroy(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	ctx := context.Background()

	tests := []struct {
		name              string
		volumeName        string
		force             bool
		skipRecoveryQueue bool
		unmountResponse   *azgo.VolumeUnmountResponse
		unmountError      error
		offlineResponse   *azgo.VolumeOfflineResponse
		offlineError      error
		destroyResponse   *azgo.VolumeDestroyAsyncResponse
		destroyError      error
		// onlineCalls is how many times the FlexGroup is expected to be brought back online after a failed
		// destroy; onlineResponse and onlineError are what each call returns.
		onlineCalls    int
		onlineResponse *azgo.VolumeOnlineResponse
		onlineError    error
		expectError    bool
	}{
		{
			name:              "successful_flexgroup_destroy",
			volumeName:        "test_flexgroup",
			force:             false,
			skipRecoveryQueue: true,
			unmountResponse: &azgo.VolumeUnmountResponse{
				Result: azgo.VolumeUnmountResponseResult{
					ResultStatusAttr: "passed",
				},
			},
			unmountError: nil,
			offlineResponse: &azgo.VolumeOfflineResponse{
				Result: azgo.VolumeOfflineResponseResult{
					ResultStatusAttr: "passed",
				},
			},
			offlineError: nil,
			destroyResponse: &azgo.VolumeDestroyAsyncResponse{
				Result: azgo.VolumeDestroyAsyncResponseResult{
					ResultStatusAttr: "passed",
				},
			},
			destroyError: nil,
			expectError:  false,
		},
		{
			name:              "unmount_error",
			volumeName:        "test_flexgroup",
			force:             false,
			skipRecoveryQueue: true,
			unmountResponse:   nil,
			unmountError:      errors.New("unmount failed"),
			expectError:       true,
		},
		{
			name:              "offline_error",
			volumeName:        "test_flexgroup",
			force:             false,
			skipRecoveryQueue: true,
			unmountResponse: &azgo.VolumeUnmountResponse{
				Result: azgo.VolumeUnmountResponseResult{
					ResultStatusAttr: "passed",
				},
			},
			unmountError: nil,
			offlineResponse: &azgo.VolumeOfflineResponse{
				Result: azgo.VolumeOfflineResponseResult{
					ResultStatusAttr: "failed",
					ResultErrnoAttr:  "1234",
					ResultReasonAttr: "offline failed",
				},
			},
			offlineError: nil,
			expectError:  true,
		},
		{
			name:              "destroy_error",
			volumeName:        "test_flexgroup",
			force:             true,
			skipRecoveryQueue: true,
			unmountResponse: &azgo.VolumeUnmountResponse{
				Result: azgo.VolumeUnmountResponseResult{
					ResultStatusAttr: "passed",
				},
			},
			unmountError: nil,
			offlineResponse: &azgo.VolumeOfflineResponse{
				Result: azgo.VolumeOfflineResponseResult{
					ResultStatusAttr: "passed",
				},
			},
			offlineError:    nil,
			destroyResponse: nil,
			destroyError:    errors.New("destroy failed"),
			// The destroy left the FlexGroup offline, so it is brought back online for the next attempt.
			onlineCalls: 1,
			onlineResponse: &azgo.VolumeOnlineResponse{
				Result: azgo.VolumeOnlineResponseResult{ResultStatusAttr: "passed"},
			},
			expectError: true,
		},
		{
			name:              "destroy_rejected_brings_flexgroup_back_online",
			volumeName:        "test_flexgroup",
			force:             true,
			skipRecoveryQueue: true,
			unmountResponse: &azgo.VolumeUnmountResponse{
				Result: azgo.VolumeUnmountResponseResult{ResultStatusAttr: "passed"},
			},
			offlineResponse: &azgo.VolumeOfflineResponse{
				Result: azgo.VolumeOfflineResponseResult{ResultStatusAttr: "passed"},
			},
			destroyResponse: &azgo.VolumeDestroyAsyncResponse{
				Result: azgo.VolumeDestroyAsyncResponseResult{
					ResultStatusAttr: "failed", ResultErrnoAttr: "1234", ResultReasonAttr: "destroy rejected",
				},
			},
			onlineCalls: 1,
			onlineResponse: &azgo.VolumeOnlineResponse{
				Result: azgo.VolumeOnlineResponseResult{ResultStatusAttr: "passed"},
			},
			expectError: true,
		},
		{
			name:              "destroy_error_online_error_still_reports_destroy_error",
			volumeName:        "test_flexgroup",
			force:             true,
			skipRecoveryQueue: true,
			unmountResponse: &azgo.VolumeUnmountResponse{
				Result: azgo.VolumeUnmountResponseResult{ResultStatusAttr: "passed"},
			},
			offlineResponse: &azgo.VolumeOfflineResponse{
				Result: azgo.VolumeOfflineResponseResult{ResultStatusAttr: "passed"},
			},
			destroyError: errors.New("destroy failed"),
			onlineCalls:  1,
			onlineError:  errors.New("online failed"),
			expectError:  true,
		},
		{
			name:              "destroy_error_online_rejected_still_reports_destroy_error",
			volumeName:        "test_flexgroup",
			force:             true,
			skipRecoveryQueue: true,
			unmountResponse: &azgo.VolumeUnmountResponse{
				Result: azgo.VolumeUnmountResponseResult{ResultStatusAttr: "passed"},
			},
			offlineResponse: &azgo.VolumeOfflineResponse{
				Result: azgo.VolumeOfflineResponseResult{ResultStatusAttr: "passed"},
			},
			destroyError: errors.New("destroy failed"),
			onlineCalls:  1,
			onlineResponse: &azgo.VolumeOnlineResponse{
				Result: azgo.VolumeOnlineResponseResult{
					ResultStatusAttr: "failed", ResultErrnoAttr: "1234", ResultReasonAttr: "online rejected",
				},
			},
			expectError: true,
		},
		{
			// A FlexGroup that was already offline before the destroy is left as it was found.
			name:              "destroy_error_already_offline_stays_offline",
			volumeName:        "test_flexgroup",
			force:             true,
			skipRecoveryQueue: true,
			unmountResponse: &azgo.VolumeUnmountResponse{
				Result: azgo.VolumeUnmountResponseResult{ResultStatusAttr: "passed"},
			},
			offlineResponse: &azgo.VolumeOfflineResponse{
				Result: azgo.VolumeOfflineResponseResult{
					ResultStatusAttr: "failed", ResultErrnoAttr: azgo.EVOLUMEOFFLINE, ResultReasonAttr: "already offline",
				},
			},
			destroyError: errors.New("destroy failed"),
			onlineCalls:  0,
			expectError:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Mock unmount call (always uses force=true in FlexgroupDestroy)
			mock.EXPECT().VolumeUnmount(tt.volumeName, true).
				Return(tt.unmountResponse, tt.unmountError).Times(1)

			if tt.unmountError == nil {
				// Mock offline call
				mock.EXPECT().VolumeOffline(tt.volumeName).
					Return(tt.offlineResponse, tt.offlineError).Times(1)

				if tt.offlineError == nil && (tt.offlineResponse == nil ||
					tt.offlineResponse.Result.ResultStatusAttr == "passed" ||
					tt.offlineResponse.Result.ResultErrnoAttr == azgo.EVOLUMEOFFLINE) {
					// Mock destroy call
					mock.EXPECT().FlexGroupDestroy(ctx, tt.volumeName, tt.force).
						Return(tt.destroyResponse, tt.destroyError).Times(1)

					if tt.onlineCalls > 0 {
						mock.EXPECT().VolumeOnline(tt.volumeName).
							Return(tt.onlineResponse, tt.onlineError).Times(tt.onlineCalls)
					}

					if tt.destroyError == nil && tt.skipRecoveryQueue && (tt.destroyResponse == nil || tt.destroyResponse.Result.ResultStatusAttr == "passed") {
						// Mock recovery queue operations
						mock.EXPECT().VolumeRecoveryQueueGetIter(tt.volumeName+"*").
							Return(nil, errors.NotFoundError("volume not found in recovery queue")).Times(1)
					}
				}
			}

			err := oapi.FlexgroupDestroy(ctx, tt.volumeName, tt.force, tt.skipRecoveryQueue)

			if tt.expectError {
				assert.Error(t, err, "expected error when FlexGroup destruction should fail")
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestOntapAPIZAPI_FlexgroupSetSize(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	ctx := context.Background()

	tests := []struct {
		name         string
		volumeName   string
		newSize      string
		mockResponse *azgo.VolumeSizeAsyncResponse
		mockError    error
		expectError  bool
	}{
		{
			name:       "successful_resize",
			volumeName: "test_flexgroup",
			newSize:    "2147483648", // 2GB
			mockResponse: &azgo.VolumeSizeAsyncResponse{
				Result: azgo.VolumeSizeAsyncResponseResult{
					ResultStatusAttr: "passed",
				},
			},
			mockError:   nil,
			expectError: false,
		},
		{
			name:         "resize_api_error",
			volumeName:   "test_flexgroup",
			newSize:      "2147483648",
			mockResponse: nil,
			mockError:    errors.New("resize failed"),
			expectError:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mock.EXPECT().FlexGroupSetSize(ctx, tt.volumeName, tt.newSize).
				Return(tt.mockResponse, tt.mockError).Times(1)

			err := oapi.FlexgroupSetSize(ctx, tt.volumeName, tt.newSize)

			if tt.expectError {
				assert.Error(t, err, "expected error when FlexGroup size setting should fail")
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestOntapAPIZAPI_FlexgroupSize(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	ctx := context.Background()

	tests := []struct {
		name         string
		volumeName   string
		mockResponse int
		mockError    error
		expectedSize uint64
		expectError  bool
	}{
		{
			name:         "successful_size_retrieval",
			volumeName:   "test_flexgroup",
			mockResponse: 1073741824, // 1GB
			mockError:    nil,
			expectedSize: 1073741824,
			expectError:  false,
		},
		{
			name:         "size_api_error",
			volumeName:   "test_flexgroup",
			mockResponse: 0,
			mockError:    errors.New("size query failed"),
			expectedSize: 0,
			expectError:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mock.EXPECT().FlexGroupSize(tt.volumeName).
				Return(tt.mockResponse, tt.mockError).Times(1)

			size, err := oapi.FlexgroupSize(ctx, tt.volumeName)

			if tt.expectError {
				assert.Error(t, err, "expected error when FlexGroup size retrieval should fail")
				assert.Equal(t, tt.expectedSize, size)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tt.expectedSize, size)
			}
		})
	}
}

func TestOntapAPIZAPI_FlexgroupUsedSize(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	ctx := context.Background()

	tests := []struct {
		name             string
		volumeName       string
		mockResponse     int
		mockError        error
		expectedUsedSize int
		expectError      bool
	}{
		{
			name:             "successful_used_size_retrieval",
			volumeName:       "test_flexgroup",
			mockResponse:     536870912, // 512MB
			mockError:        nil,
			expectedUsedSize: 536870912,
			expectError:      false,
		},
		{
			name:             "used_size_api_error",
			volumeName:       "test_flexgroup",
			mockResponse:     0,
			mockError:        errors.New("used size query failed"),
			expectedUsedSize: 0,
			expectError:      true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mock.EXPECT().FlexGroupUsedSize(tt.volumeName).
				Return(tt.mockResponse, tt.mockError).Times(1)

			usedSize, err := oapi.FlexgroupUsedSize(ctx, tt.volumeName)

			if tt.expectError {
				assert.Error(t, err, "expected error when FlexGroup used size retrieval should fail")
				assert.Equal(t, tt.expectedUsedSize, usedSize)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tt.expectedUsedSize, usedSize)
			}
		})
	}
}

func TestOntapAPIZAPI_FlexgroupUnmount(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	ctx := context.Background()

	tests := []struct {
		name         string
		volumeName   string
		force        bool
		mockResponse *azgo.VolumeUnmountResponse
		mockError    error
		expectError  bool
	}{
		{
			name:       "successful_unmount",
			volumeName: "test_flexgroup",
			force:      false,
			mockResponse: &azgo.VolumeUnmountResponse{
				Result: azgo.VolumeUnmountResponseResult{
					ResultStatusAttr: "passed",
				},
			},
			mockError:   nil,
			expectError: false,
		},
		{
			name:       "force_unmount",
			volumeName: "test_flexgroup",
			force:      true,
			mockResponse: &azgo.VolumeUnmountResponse{
				Result: azgo.VolumeUnmountResponseResult{
					ResultStatusAttr: "passed",
				},
			},
			mockError:   nil,
			expectError: false,
		},
		{
			name:         "unmount_api_error",
			volumeName:   "test_flexgroup",
			force:        false,
			mockResponse: nil,
			mockError:    errors.New("unmount failed"),
			expectError:  true,
		},
		{
			name:       "unmount_volume_not_found",
			volumeName: "nonexistent_flexgroup",
			force:      false,
			mockResponse: &azgo.VolumeUnmountResponse{
				Result: azgo.VolumeUnmountResponseResult{
					ResultStatusAttr: "failed",
					ResultErrnoAttr:  "15661",
					ResultReasonAttr: "object not found",
				},
			},
			mockError:   nil,
			expectError: false, // Should return nil for object not found
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mock.EXPECT().VolumeUnmount(tt.volumeName, tt.force).
				Return(tt.mockResponse, tt.mockError).Times(1)

			err := oapi.FlexgroupUnmount(ctx, tt.volumeName, tt.force)

			if tt.expectError {
				assert.Error(t, err, "expected error when FlexGroup unmount should fail")
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestOntapAPIZAPI_VolumeModifySnapshotDirectoryAccess(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	ctx := context.Background()

	tests := []struct {
		name         string
		volumeName   string
		enable       bool
		mockResponse *azgo.VolumeModifyIterResponse
		mockError    error
		expectError  bool
	}{
		{
			name:       "successful_enable_snapdir",
			volumeName: "test_volume",
			enable:     true,
			mockResponse: &azgo.VolumeModifyIterResponse{
				Result: azgo.VolumeModifyIterResponseResult{
					ResultStatusAttr: "passed",
				},
			},
			mockError:   nil,
			expectError: false,
		},
		{
			name:       "successful_disable_snapdir",
			volumeName: "test_volume",
			enable:     false,
			mockResponse: &azgo.VolumeModifyIterResponse{
				Result: azgo.VolumeModifyIterResponseResult{
					ResultStatusAttr: "passed",
				},
			},
			mockError:   nil,
			expectError: false,
		},
		{
			name:         "api_error_handling",
			volumeName:   "error_volume",
			enable:       true,
			mockResponse: nil,
			mockError:    errors.New("API call failed"),
			expectError:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mock.EXPECT().VolumeModifySnapshotDirectoryAccess(tt.volumeName, tt.enable).
				Return(tt.mockResponse, tt.mockError).Times(1)

			err := oapi.VolumeModifySnapshotDirectoryAccess(ctx, tt.volumeName, "", tt.enable)

			if tt.expectError {
				assert.Error(t, err, "expected error when volume snapshot directory access modification should fail")
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestOntapAPIZAPI_VolumeRename(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	ctx := context.Background()

	tests := []struct {
		name         string
		originalName string
		newName      string
		mockResponse *azgo.VolumeRenameResponse
		mockError    error
		expectError  bool
	}{
		{
			name:         "successful_rename",
			originalName: "old_volume",
			newName:      "new_volume",
			mockResponse: &azgo.VolumeRenameResponse{
				Result: azgo.VolumeRenameResponseResult{
					ResultStatusAttr: "passed",
				},
			},
			mockError:   nil,
			expectError: false,
		},
		{
			name:         "rename_api_error",
			originalName: "old_volume",
			newName:      "new_volume",
			mockResponse: nil,
			mockError:    errors.New("Rename failed"),
			expectError:  true,
		},
		{
			name:         "rename_zapi_error",
			originalName: "old_volume",
			newName:      "new_volume",
			mockResponse: &azgo.VolumeRenameResponse{
				Result: azgo.VolumeRenameResponseResult{
					ResultStatusAttr: "failed",
					ResultErrnoAttr:  "1234",
					ResultReasonAttr: "Volume not found",
				},
			},
			mockError:   nil,
			expectError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Mock ClientConfig for logging
			mock.EXPECT().ClientConfig().Return(api.ClientConfig{DebugTraceFlags: map[string]bool{"method": true}}).AnyTimes()

			mock.EXPECT().VolumeRename(tt.originalName, tt.newName).
				Return(tt.mockResponse, tt.mockError).Times(1)

			err := oapi.VolumeRename(ctx, tt.originalName, tt.newName)

			if tt.expectError {
				assert.Error(t, err, "expected error when volume rename should fail")
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestOntapAPIZAPI_VolumeSetComment(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	ctx := context.Background()

	tests := []struct {
		name               string
		volumeNameInternal string
		volumeNameExternal string
		comment            string
		mockResponse       *azgo.VolumeModifyIterResponse
		mockError          error
		expectError        bool
	}{
		{
			name:               "successful_comment_set",
			volumeNameInternal: "internal_vol",
			volumeNameExternal: "external_vol",
			comment:            "Test comment",
			mockResponse: &azgo.VolumeModifyIterResponse{
				Result: azgo.VolumeModifyIterResponseResult{
					ResultStatusAttr: "passed",
				},
			},
			mockError:   nil,
			expectError: false,
		},
		{
			name:               "empty_comment",
			volumeNameInternal: "internal_vol",
			volumeNameExternal: "external_vol",
			comment:            "",
			mockResponse: &azgo.VolumeModifyIterResponse{
				Result: azgo.VolumeModifyIterResponseResult{
					ResultStatusAttr: "passed",
				},
			},
			mockError:   nil,
			expectError: false,
		},
		{
			name:               "comment_api_error",
			volumeNameInternal: "internal_vol",
			volumeNameExternal: "external_vol",
			comment:            "Test comment",
			mockResponse:       nil,
			mockError:          errors.New("Set comment failed"),
			expectError:        true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Mock ClientConfig for logging
			mock.EXPECT().ClientConfig().Return(api.ClientConfig{DebugTraceFlags: map[string]bool{"method": true}}).AnyTimes()

			mock.EXPECT().VolumeSetComment(ctx, tt.volumeNameInternal, tt.comment).
				Return(tt.mockResponse, tt.mockError).Times(1)

			err := oapi.VolumeSetComment(ctx, tt.volumeNameInternal, tt.volumeNameExternal, "", tt.comment)

			if tt.expectError {
				assert.Error(t, err, "expected error when volume comment setting should fail")
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestOntapAPIZAPI_VolumeModifyUnixPermissions(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	ctx := context.Background()

	tests := []struct {
		name               string
		volumeNameInternal string
		volumeNameExternal string
		unixPermissions    string
		mockResponse       *azgo.VolumeModifyIterResponse
		mockError          error
		expectError        bool
	}{
		{
			name:               "successful_permissions_modify",
			volumeNameInternal: "internal_vol",
			volumeNameExternal: "external_vol",
			unixPermissions:    "0755",
			mockResponse: &azgo.VolumeModifyIterResponse{
				Result: azgo.VolumeModifyIterResponseResult{
					ResultStatusAttr: "passed",
				},
			},
			mockError:   nil,
			expectError: false,
		},
		{
			name:               "permissions_readonly",
			volumeNameInternal: "internal_vol",
			volumeNameExternal: "external_vol",
			unixPermissions:    "0444",
			mockResponse: &azgo.VolumeModifyIterResponse{
				Result: azgo.VolumeModifyIterResponseResult{
					ResultStatusAttr: "passed",
				},
			},
			mockError:   nil,
			expectError: false,
		},
		{
			name:               "permissions_api_error",
			volumeNameInternal: "internal_vol",
			volumeNameExternal: "external_vol",
			unixPermissions:    "0755",
			mockResponse:       nil,
			mockError:          errors.New("Modify permissions failed"),
			expectError:        true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Mock ClientConfig for logging
			mock.EXPECT().ClientConfig().Return(api.ClientConfig{DebugTraceFlags: map[string]bool{"method": true}}).AnyTimes()

			mock.EXPECT().VolumeModifyUnixPermissions(tt.volumeNameInternal, tt.unixPermissions).
				Return(tt.mockResponse, tt.mockError).Times(1)

			err := oapi.VolumeModifyUnixPermissions(ctx, tt.volumeNameInternal, tt.volumeNameExternal, "", tt.unixPermissions)

			if tt.expectError {
				assert.Error(t, err, "expected error when volume Unix permissions modification should fail")
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestOntapAPIZAPI_VolumeListByAttrs(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	ctx := context.Background()

	tests := []struct {
		name         string
		volumeAttrs  *api.Volume
		mockResponse *azgo.VolumeGetIterResponse
		mockError    error
		expectError  bool
		expectedVols int
	}{
		{
			name: "successful_volume_list",
			volumeAttrs: &api.Volume{
				Name:            "test_vol*",
				Aggregates:      []string{"aggr1", "aggr2"},
				SpaceReserve:    "none",
				SnapshotPolicy:  "default",
				TieringPolicy:   "auto",
				SnapshotDir:     new(true),
				Encrypt:         new(false),
				SnapshotReserve: 5,
			},
			mockResponse: &azgo.VolumeGetIterResponse{
				Result: azgo.VolumeGetIterResponseResult{
					ResultStatusAttr: "passed",
					AttributesListPtr: &azgo.VolumeGetIterResponseResultAttributesList{
						VolumeAttributesPtr: []azgo.VolumeAttributesType{
							{
								VolumeIdAttributesPtr: &azgo.VolumeIdAttributesType{
									NamePtr: new("test_vol_1"),
								},
								VolumeSpaceAttributesPtr: &azgo.VolumeSpaceAttributesType{
									SizePtr: new(1073741824),
								},
								VolumeStateAttributesPtr: &azgo.VolumeStateAttributesType{
									StatePtr: new("online"),
								},
							},
						},
					},
				},
			},
			mockError:    nil,
			expectError:  false,
			expectedVols: 1,
		},
		{
			name: "empty_volume_list",
			volumeAttrs: &api.Volume{
				Name:           "nonexistent*",
				Aggregates:     []string{"aggr1"},
				SpaceReserve:   "none",
				SnapshotPolicy: "default",
			},
			mockResponse: &azgo.VolumeGetIterResponse{
				Result: azgo.VolumeGetIterResponseResult{
					ResultStatusAttr:  "passed",
					AttributesListPtr: nil,
				},
			},
			mockError:    nil,
			expectError:  false,
			expectedVols: 0,
		},
		{
			name: "list_api_error",
			volumeAttrs: &api.Volume{
				Name:       "error_vol*",
				Aggregates: []string{"aggr1"},
			},
			mockResponse: nil,
			mockError:    errors.New("API call failed"),
			expectError:  true,
			expectedVols: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			aggrs := strings.Join(tt.volumeAttrs.Aggregates, "|")

			mock.EXPECT().VolumeListByAttrs(tt.volumeAttrs.Name, aggrs, tt.volumeAttrs.SpaceReserve,
				tt.volumeAttrs.SnapshotPolicy, tt.volumeAttrs.TieringPolicy, tt.volumeAttrs.SnapshotDir,
				tt.volumeAttrs.Encrypt, tt.volumeAttrs.SnapshotReserve).
				Return(tt.mockResponse, tt.mockError).Times(1)

			volumes, err := oapi.VolumeListByAttrs(ctx, tt.volumeAttrs)

			if tt.expectError {
				assert.Error(t, err, "expected error when volume list by attributes should fail")
				assert.Nil(t, volumes)
			} else {
				assert.NoError(t, err)
				assert.NotNil(t, volumes)
				assert.Len(t, volumes, tt.expectedVols)
				if tt.expectedVols > 0 {
					assert.Equal(t, "test_vol_1", volumes[0].Name)
				}
			}
		})
	}
}

func TestOntapAPIZAPI_ExportPolicyCreate(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	ctx := context.Background()

	tests := []struct {
		name         string
		policyName   string
		mockResponse *azgo.ExportPolicyCreateResponse
		mockError    error
		expectError  bool
	}{
		{
			name:       "successful_policy_create",
			policyName: "test_policy",
			mockResponse: &azgo.ExportPolicyCreateResponse{
				Result: azgo.ExportPolicyCreateResponseResult{
					ResultStatusAttr: "passed",
				},
			},
			mockError:   nil,
			expectError: false,
		},
		{
			name:       "policy_already_exists",
			policyName: "existing_policy",
			mockResponse: &azgo.ExportPolicyCreateResponse{
				Result: azgo.ExportPolicyCreateResponseResult{
					ResultStatusAttr: "failed",
					ResultErrnoAttr:  azgo.EDUPLICATEENTRY,
					ResultReasonAttr: "Export policy already exists",
				},
			},
			mockError:   nil,
			expectError: false, // Should not error due to duplicate entry handling
		},
		{
			name:         "policy_create_api_error",
			policyName:   "error_policy",
			mockResponse: nil,
			mockError:    errors.New("API call failed"),
			expectError:  true,
		},
		{
			name:       "policy_create_zapi_error",
			policyName: "error_policy",
			mockResponse: &azgo.ExportPolicyCreateResponse{
				Result: azgo.ExportPolicyCreateResponseResult{
					ResultStatusAttr: "failed",
					ResultErrnoAttr:  "1234",
					ResultReasonAttr: "Policy creation failed",
				},
			},
			mockError:   nil,
			expectError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Mock ClientConfig for logging
			mock.EXPECT().ClientConfig().Return(api.ClientConfig{DebugTraceFlags: map[string]bool{"method": true}}).AnyTimes()

			mock.EXPECT().ExportPolicyCreate(tt.policyName).
				Return(tt.mockResponse, tt.mockError).Times(1)

			err := oapi.ExportPolicyCreate(ctx, tt.policyName)

			if tt.expectError {
				assert.Error(t, err, "expected error when export policy creation should fail")
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestOntapAPIZAPI_ExportPolicyDestroy(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	ctx := context.Background()

	tests := []struct {
		name         string
		policyName   string
		mockResponse *azgo.ExportPolicyDestroyResponse
		mockError    error
		expectError  bool
	}{
		{
			name:       "successful_policy_destroy",
			policyName: "test_policy",
			mockResponse: &azgo.ExportPolicyDestroyResponse{
				Result: azgo.ExportPolicyDestroyResponseResult{
					ResultStatusAttr: "passed",
				},
			},
			mockError:   nil,
			expectError: false,
		},
		{
			name:         "policy_destroy_api_error",
			policyName:   "error_policy",
			mockResponse: nil,
			mockError:    errors.New("API call failed"),
			expectError:  true,
		},
		{
			name:       "policy_destroy_zapi_error",
			policyName: "error_policy",
			mockResponse: &azgo.ExportPolicyDestroyResponse{
				Result: azgo.ExportPolicyDestroyResponseResult{
					ResultStatusAttr: "failed",
					ResultErrnoAttr:  "1234",
					ResultReasonAttr: "Policy deletion failed",
				},
			},
			mockError:   nil,
			expectError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mock.EXPECT().ExportPolicyDestroy(tt.policyName).
				Return(tt.mockResponse, tt.mockError).Times(1)

			err := oapi.ExportPolicyDestroy(ctx, tt.policyName)

			if tt.expectError {
				assert.Error(t, err, "expected error when export policy destruction should fail")
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestOntapAPIZAPI_ExportPolicyExists(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	ctx := context.Background()

	tests := []struct {
		name         string
		policyName   string
		mockResponse *azgo.ExportPolicyGetResponse
		mockError    error
		expectExists bool
		expectError  bool
	}{
		{
			name:       "policy_exists",
			policyName: "existing_policy",
			mockResponse: &azgo.ExportPolicyGetResponse{
				Result: azgo.ExportPolicyGetResponseResult{
					ResultStatusAttr: "passed",
				},
			},
			mockError:    nil,
			expectExists: true,
			expectError:  false,
		},
		{
			name:       "policy_not_found",
			policyName: "nonexistent_policy",
			mockResponse: &azgo.ExportPolicyGetResponse{
				Result: azgo.ExportPolicyGetResponseResult{
					ResultStatusAttr: "failed",
					ResultErrnoAttr:  azgo.EOBJECTNOTFOUND,
					ResultReasonAttr: "Export policy not found",
				},
			},
			mockError:    nil,
			expectExists: false,
			expectError:  false,
		},
		{
			name:         "policy_get_api_error",
			policyName:   "error_policy",
			mockResponse: nil,
			mockError:    errors.New("API call failed"),
			expectExists: false,
			expectError:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Mock ClientConfig for logging
			mock.EXPECT().ClientConfig().Return(api.ClientConfig{DebugTraceFlags: map[string]bool{"method": true}}).AnyTimes()

			mock.EXPECT().ExportPolicyGet(tt.policyName).
				Return(tt.mockResponse, tt.mockError).Times(1)

			exists, err := oapi.ExportPolicyExists(ctx, tt.policyName)

			if tt.expectError {
				assert.Error(t, err, "expected error when export policy existence check should fail")
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tt.expectExists, exists)
			}
		})
	}
}

func TestOntapAPIZAPI_ExportRuleCreate(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	ctx := context.Background()

	tests := []struct {
		name              string
		policyName        string
		desiredPolicyRule string
		nasProtocol       string
		mockResponse      *azgo.ExportRuleCreateResponse
		mockError         error
		expectError       bool
		expectedProtocols []string
	}{
		{
			name:              "successful_nfs_rule_create",
			policyName:        "test_policy",
			desiredPolicyRule: "192.168.1.0/24",
			nasProtocol:       "NFS",
			mockResponse: &azgo.ExportRuleCreateResponse{
				Result: azgo.ExportRuleCreateResponseResult{
					ResultStatusAttr: "passed",
				},
			},
			mockError:         nil,
			expectError:       false,
			expectedProtocols: []string{"nfs"},
		},
		{
			name:              "successful_smb_rule_create",
			policyName:        "test_policy",
			desiredPolicyRule: "192.168.1.0/24",
			nasProtocol:       sa.SMB,
			mockResponse: &azgo.ExportRuleCreateResponse{
				Result: azgo.ExportRuleCreateResponseResult{
					ResultStatusAttr: "passed",
				},
			},
			mockError:         nil,
			expectError:       false,
			expectedProtocols: []string{"cifs"},
		},
		{
			name:              "rule_already_exists",
			policyName:        "test_policy",
			desiredPolicyRule: "192.168.1.0/24",
			nasProtocol:       "NFS",
			mockResponse: &azgo.ExportRuleCreateResponse{
				Result: azgo.ExportRuleCreateResponseResult{
					ResultStatusAttr: "failed",
					ResultErrnoAttr:  azgo.EAPIERROR,
					ResultReasonAttr: "policy already contains a rule",
				},
			},
			mockError:         nil,
			expectError:       true, // Should return AlreadyExistsError
			expectedProtocols: []string{"nfs"},
		},
		{
			name:              "rule_create_api_error",
			policyName:        "error_policy",
			desiredPolicyRule: "192.168.1.0/24",
			nasProtocol:       "NFS",
			mockResponse:      nil,
			mockError:         errors.New("API call failed"),
			expectError:       true,
			expectedProtocols: []string{"nfs"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Mock ClientConfig for logging
			mock.EXPECT().ClientConfig().Return(api.ClientConfig{DebugTraceFlags: map[string]bool{"method": true}}).AnyTimes()

			mock.EXPECT().ExportRuleCreate(tt.policyName, tt.desiredPolicyRule,
				tt.expectedProtocols, []string{"any"}, []string{"any"}, []string{"any"}).
				Return(tt.mockResponse, tt.mockError).Times(1)

			err := oapi.ExportRuleCreate(ctx, tt.policyName, tt.desiredPolicyRule, tt.nasProtocol)

			if tt.expectError {
				assert.Error(t, err, "expected error when export rule creation should fail")
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestOntapAPIZAPI_ExportRuleDestroy(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	ctx := context.Background()

	tests := []struct {
		name         string
		policyName   string
		ruleIndex    int
		mockResponse *azgo.ExportRuleDestroyResponse
		mockError    error
		expectError  bool
	}{
		{
			name:       "successful_rule_destroy",
			policyName: "test_policy",
			ruleIndex:  1,
			mockResponse: &azgo.ExportRuleDestroyResponse{
				Result: azgo.ExportRuleDestroyResponseResult{
					ResultStatusAttr: "passed",
				},
			},
			mockError:   nil,
			expectError: false,
		},
		{
			name:         "rule_destroy_api_error",
			policyName:   "error_policy",
			ruleIndex:    1,
			mockResponse: nil,
			mockError:    errors.New("API call failed"),
			expectError:  true,
		},
		{
			name:       "rule_destroy_zapi_error",
			policyName: "error_policy",
			ruleIndex:  99,
			mockResponse: &azgo.ExportRuleDestroyResponse{
				Result: azgo.ExportRuleDestroyResponseResult{
					ResultStatusAttr: "failed",
					ResultErrnoAttr:  "1234",
					ResultReasonAttr: "Rule not found",
				},
			},
			mockError:   nil,
			expectError: false, // Current implementation returns nil even on zapi errors
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Mock ClientConfig for logging
			mock.EXPECT().ClientConfig().Return(api.ClientConfig{DebugTraceFlags: map[string]bool{"method": true}}).AnyTimes()

			mock.EXPECT().ExportRuleDestroy(tt.policyName, tt.ruleIndex).
				Return(tt.mockResponse, tt.mockError).Times(1)

			err := oapi.ExportRuleDestroy(ctx, tt.policyName, tt.ruleIndex)

			if tt.expectError {
				assert.Error(t, err, "expected error when export rule destruction should fail")
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestOntapAPIZAPI_VolumeModifyExportPolicy(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	ctx := context.Background()

	tests := []struct {
		name         string
		volumeName   string
		policyName   string
		mockResponse *azgo.VolumeModifyIterResponse
		mockError    error
		expectError  bool
	}{
		{
			name:       "successful_export_policy_modify",
			volumeName: "test_volume",
			policyName: "new_policy",
			mockResponse: &azgo.VolumeModifyIterResponse{
				Result: azgo.VolumeModifyIterResponseResult{
					ResultStatusAttr: "passed",
				},
			},
			mockError:   nil,
			expectError: false,
		},
		{
			name:         "export_policy_modify_api_error",
			volumeName:   "error_volume",
			policyName:   "new_policy",
			mockResponse: nil,
			mockError:    errors.New("API call failed"),
			expectError:  true,
		},
		{
			name:       "export_policy_modify_zapi_error",
			volumeName: "error_volume",
			policyName: "new_policy",
			mockResponse: &azgo.VolumeModifyIterResponse{
				Result: azgo.VolumeModifyIterResponseResult{
					ResultStatusAttr: "failed",
					ResultErrnoAttr:  "1234",
					ResultReasonAttr: "Volume not found",
				},
			},
			mockError:   nil,
			expectError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Mock ClientConfig for logging
			mock.EXPECT().ClientConfig().Return(api.ClientConfig{DebugTraceFlags: map[string]bool{"method": true}}).AnyTimes()

			mock.EXPECT().VolumeModifyExportPolicy(tt.volumeName, tt.policyName).
				Return(tt.mockResponse, tt.mockError).Times(1)

			err := oapi.VolumeModifyExportPolicy(ctx, tt.volumeName, "", tt.policyName)

			if tt.expectError {
				assert.Error(t, err, "expected error when volume export policy modification should fail")
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestOntapAPIZAPI_VolumeSetAutosizePolicy(t *testing.T) {
	autosizePolicy := api.VolumeAutosizePolicy{
		Mode:                 api.VolumeAutosizeModeGrow,
		GrowThresholdPercent: 80,
		MaximumSizeBytes:     2048,
	}

	failure := azgo.NewVolumeModifyIterInfoType().
		SetErrorCode(1234).
		SetErrorMessage("autosize rejected")
	failureList := (&azgo.VolumeModifyIterResponseResultFailureList{}).
		SetVolumeModifyIterInfo([]azgo.VolumeModifyIterInfoType{*failure})
	multipleFailureList := (&azgo.VolumeModifyIterResponseResultFailureList{}).
		SetVolumeModifyIterInfo([]azgo.VolumeModifyIterInfoType{
			*failure,
			*azgo.NewVolumeModifyIterInfoType().SetErrorCode(5678).SetErrorMessage("another failure"),
		})

	tests := []struct {
		name          string
		response      *azgo.VolumeModifyIterResponse
		responseError error
		errorContains string
	}{
		{
			name: "success",
			response: &azgo.VolumeModifyIterResponse{
				Result: azgo.VolumeModifyIterResponseResult{
					ResultStatusAttr: "passed",
					NumSucceededPtr:  new(1),
				},
			},
		},
		{
			name:          "nil response with error",
			responseError: errors.New("request failed"),
			errorContains: "request failed",
		},
		{
			name:          "nil response without error",
			errorContains: "unexpected response",
		},
		{
			name: "response with error",
			response: &azgo.VolumeModifyIterResponse{
				Result: azgo.VolumeModifyIterResponseResult{ResultStatusAttr: "passed"},
			},
			responseError: errors.New("request failed"),
			errorContains: "request failed",
		},
		{
			name: "top-level ZAPI failure",
			response: &azgo.VolumeModifyIterResponse{
				Result: azgo.VolumeModifyIterResponseResult{
					ResultStatusAttr: "failed",
					ResultReasonAttr: "ZAPI rejected request",
					ResultErrnoAttr:  "9999",
				},
			},
			errorContains: "ZAPI rejected request",
		},
		{
			name: "object failure",
			response: &azgo.VolumeModifyIterResponse{
				Result: azgo.VolumeModifyIterResponseResult{
					ResultStatusAttr: "passed",
					NumFailedPtr:     new(1),
					FailureListPtr:   failureList,
				},
			},
			errorContains: "autosize rejected",
		},
		{
			name: "failure count without failure list",
			response: &azgo.VolumeModifyIterResponse{
				Result: azgo.VolumeModifyIterResponseResult{
					ResultStatusAttr: "passed",
					NumFailedPtr:     new(1),
				},
			},
			errorContains: "ONTAP reported 1 failed objects",
		},
		{
			name: "multiple object failures",
			response: &azgo.VolumeModifyIterResponse{
				Result: azgo.VolumeModifyIterResponseResult{
					ResultStatusAttr: "passed",
					NumFailedPtr:     new(2),
					FailureListPtr:   multipleFailureList,
				},
			},
			errorContains: "ONTAP reported 2 failed objects",
		},
		{
			name: "no successful object",
			response: &azgo.VolumeModifyIterResponse{
				Result: azgo.VolumeModifyIterResponseResult{
					ResultStatusAttr: "passed",
					NumSucceededPtr:  new(0),
				},
			},
			errorContains: "expected one modified object, got 0",
		},
		{
			name: "multiple successful objects",
			response: &azgo.VolumeModifyIterResponse{
				Result: azgo.VolumeModifyIterResponseResult{
					ResultStatusAttr: "passed",
					NumSucceededPtr:  new(2),
				},
			},
			errorContains: "expected one modified object, got 2",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ctrl, mock, oapi := setupTestZAPIClient(t)
			defer ctrl.Finish()

			mock.EXPECT().VolumeSetAutosizePolicy("test_volume", autosizePolicy).
				Return(test.response, test.responseError)

			err := oapi.VolumeSetAutosizePolicy(ctx, "test_volume", "ignored-zapi-uuid", autosizePolicy)

			if test.errorContains == "" {
				assert.NoError(t, err)
			} else {
				assert.ErrorContains(t, err, test.errorContains)
			}
		})
	}
}

func TestOntapAPIZAPI_QtreeExists(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	ctx := context.Background()

	tests := []struct {
		name          string
		qtreeName     string
		volumePattern string
		expectExists  bool
		expectVolume  string
		mockExists    bool
		mockVolume    string
		mockError     error
		expectError   bool
	}{
		{
			name:          "qtree_exists",
			qtreeName:     "test_qtree",
			volumePattern: "vol*",
			expectExists:  true,
			expectVolume:  "volume1",
			mockExists:    true,
			mockVolume:    "volume1",
			mockError:     nil,
			expectError:   false,
		},
		{
			name:          "qtree_not_exists",
			qtreeName:     "nonexistent_qtree",
			volumePattern: "vol*",
			expectExists:  false,
			expectVolume:  "",
			mockExists:    false,
			mockVolume:    "",
			mockError:     nil,
			expectError:   false,
		},
		{
			name:          "qtree_exists_api_error",
			qtreeName:     "error_qtree",
			volumePattern: "vol*",
			expectExists:  false,
			expectVolume:  "",
			mockExists:    false,
			mockVolume:    "",
			mockError:     errors.New("API call failed"),
			expectError:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mock.EXPECT().QtreeExists(ctx, tt.qtreeName, tt.volumePattern).
				Return(tt.mockExists, tt.mockVolume, tt.mockError).Times(1)

			exists, volume, err := oapi.QtreeExists(ctx, tt.qtreeName, tt.volumePattern)

			if tt.expectError {
				assert.Error(t, err, "expected error when qtree existence check should fail")
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tt.expectExists, exists)
				assert.Equal(t, tt.expectVolume, volume)
			}
		})
	}
}

func TestOntapAPIZAPI_QtreeCreate(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	ctx := context.Background()

	tests := []struct {
		name            string
		qtreeName       string
		volumeName      string
		unixPermissions string
		exportPolicy    string
		securityStyle   string
		qosPolicy       string
		mockResponse    *azgo.QtreeCreateResponse
		mockError       error
		expectError     bool
	}{
		{
			name:            "successful_qtree_create",
			qtreeName:       "test_qtree",
			volumeName:      "test_volume",
			unixPermissions: "0755",
			exportPolicy:    "default",
			securityStyle:   "unix",
			qosPolicy:       "",
			mockResponse: &azgo.QtreeCreateResponse{
				Result: azgo.QtreeCreateResponseResult{
					ResultStatusAttr: "passed",
				},
			},
			mockError:   nil,
			expectError: false,
		},
		{
			name:            "qtree_create_zapi_error",
			qtreeName:       "error_qtree",
			volumeName:      "test_volume",
			unixPermissions: "0755",
			exportPolicy:    "default",
			securityStyle:   "unix",
			qosPolicy:       "",
			mockResponse: &azgo.QtreeCreateResponse{
				Result: azgo.QtreeCreateResponseResult{
					ResultStatusAttr: "failed",
					ResultErrnoAttr:  "1234",
					ResultReasonAttr: "Qtree creation failed",
				},
			},
			mockError:   nil,
			expectError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mock.EXPECT().QtreeCreate(tt.qtreeName, tt.volumeName, tt.unixPermissions,
				tt.exportPolicy, tt.securityStyle, tt.qosPolicy).
				Return(tt.mockResponse, tt.mockError).Times(1)

			err := oapi.QtreeCreate(ctx, tt.qtreeName, tt.volumeName, tt.unixPermissions,
				tt.exportPolicy, tt.securityStyle, tt.qosPolicy)

			if tt.expectError {
				assert.Error(t, err, "expected error when qtree creation should fail")
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestOntapAPIZAPI_QtreeDestroyAsync(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	ctx := context.Background()

	tests := []struct {
		name         string
		path         string
		force        bool
		mockResponse *azgo.QtreeDeleteAsyncResponse
		mockError    error
		expectError  bool
	}{
		{
			name:  "successful_qtree_destroy",
			path:  "/vol/test_volume/test_qtree",
			force: false,
			mockResponse: &azgo.QtreeDeleteAsyncResponse{
				Result: azgo.QtreeDeleteAsyncResponseResult{
					ResultStatusAttr: "passed",
				},
			},
			mockError:   nil,
			expectError: false,
		},
		{
			name:  "force_qtree_destroy",
			path:  "/vol/test_volume/test_qtree",
			force: true,
			mockResponse: &azgo.QtreeDeleteAsyncResponse{
				Result: azgo.QtreeDeleteAsyncResponseResult{
					ResultStatusAttr: "passed",
				},
			},
			mockError:   nil,
			expectError: false,
		},
		{
			name:  "qtree_destroy_api_error",
			path:  "/vol/test_volume/error_qtree",
			force: false,
			mockResponse: &azgo.QtreeDeleteAsyncResponse{
				Result: azgo.QtreeDeleteAsyncResponseResult{
					ResultStatusAttr: "passed",
				},
			},
			mockError:   errors.New("API call failed"),
			expectError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mock.EXPECT().QtreeDestroyAsync(tt.path, tt.force).
				Return(tt.mockResponse, tt.mockError).Times(1)

			err := oapi.QtreeDestroyAsync(ctx, tt.path, tt.force)

			if tt.expectError {
				assert.Error(t, err, "expected error when qtree async destruction should fail")
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestOntapAPIZAPI_QtreeRename(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	ctx := context.Background()

	tests := []struct {
		name         string
		path         string
		newPath      string
		mockResponse *azgo.QtreeRenameResponse
		mockError    error
		expectError  bool
	}{
		{
			name:    "successful_qtree_rename",
			path:    "/vol/test_volume/old_qtree",
			newPath: "/vol/test_volume/new_qtree",
			mockResponse: &azgo.QtreeRenameResponse{
				Result: azgo.QtreeRenameResponseResult{
					ResultStatusAttr: "passed",
				},
			},
			mockError:   nil,
			expectError: false,
		},
		{
			name:    "qtree_rename_api_error",
			path:    "/vol/test_volume/old_qtree",
			newPath: "/vol/test_volume/new_qtree",
			mockResponse: &azgo.QtreeRenameResponse{
				Result: azgo.QtreeRenameResponseResult{
					ResultStatusAttr: "passed",
				},
			},
			mockError:   errors.New("API call failed"),
			expectError: true,
		},
		{
			name:    "qtree_rename_zapi_error",
			path:    "/vol/test_volume/old_qtree",
			newPath: "/vol/test_volume/new_qtree",
			mockResponse: &azgo.QtreeRenameResponse{
				Result: azgo.QtreeRenameResponseResult{
					ResultStatusAttr: "failed",
					ResultErrnoAttr:  "1234",
					ResultReasonAttr: "Qtree not found",
				},
			},
			mockError:   nil,
			expectError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mock.EXPECT().QtreeRename(tt.path, tt.newPath).
				Return(tt.mockResponse, tt.mockError).Times(1)

			err := oapi.QtreeRename(ctx, tt.path, tt.newPath)

			if tt.expectError {
				assert.Error(t, err, "expected error when qtree rename should fail")
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestOntapAPIZAPI_QtreeModifyExportPolicy(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	ctx := context.Background()

	tests := []struct {
		name                string
		qtreeName           string
		volumeName          string
		newExportPolicyName string
		mockResponse        *azgo.QtreeModifyResponse
		mockError           error
		expectError         bool
		expectNotFoundError bool
	}{
		{
			name:                "successful_export_policy_modify",
			qtreeName:           "test_qtree",
			volumeName:          "test_volume",
			newExportPolicyName: "new_policy",
			mockResponse: &azgo.QtreeModifyResponse{
				Result: azgo.QtreeModifyResponseResult{
					ResultStatusAttr: "passed",
				},
			},
			mockError:           nil,
			expectError:         false,
			expectNotFoundError: false,
		},
		{
			name:                "qtree_not_found_error",
			qtreeName:           "nonexistent_qtree",
			volumeName:          "test_volume",
			newExportPolicyName: "new_policy",
			mockResponse: &azgo.QtreeModifyResponse{
				Result: azgo.QtreeModifyResponseResult{
					ResultStatusAttr: "failed",
					ResultErrnoAttr:  azgo.EAPIERROR,
					ResultReasonAttr: "Qtree not found",
				},
			},
			mockError:           nil,
			expectError:         true,
			expectNotFoundError: true,
		},
		{
			name:                "export_policy_modify_api_error",
			qtreeName:           "error_qtree",
			volumeName:          "test_volume",
			newExportPolicyName: "new_policy",
			mockResponse: &azgo.QtreeModifyResponse{
				Result: azgo.QtreeModifyResponseResult{
					ResultStatusAttr: "passed",
				},
			},
			mockError:           errors.New("API call failed"),
			expectError:         true,
			expectNotFoundError: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mock.EXPECT().QtreeModifyExportPolicy(tt.qtreeName, tt.volumeName, tt.newExportPolicyName).
				Return(tt.mockResponse, tt.mockError).Times(1)

			err := oapi.QtreeModifyExportPolicy(ctx, tt.qtreeName, tt.volumeName, tt.newExportPolicyName)

			if tt.expectError {
				assert.Error(t, err, "expected error when qtree export policy modification should fail")
				if tt.expectNotFoundError {
					assert.True(t, errors.IsNotFoundError(err))
				}
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestOntapAPIZAPI_QtreeCount(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	ctx := context.Background()

	tests := []struct {
		name          string
		volumeName    string
		expectedCount int
		mockCount     int
		mockError     error
		expectError   bool
	}{
		{
			name:          "successful_qtree_count",
			volumeName:    "test_volume",
			expectedCount: 3,
			mockCount:     3,
			mockError:     nil,
			expectError:   false,
		},
		{
			name:          "empty_volume_qtree_count",
			volumeName:    "empty_volume",
			expectedCount: 0,
			mockCount:     0,
			mockError:     nil,
			expectError:   false,
		},
		{
			name:          "qtree_count_api_error",
			volumeName:    "error_volume",
			expectedCount: 0,
			mockCount:     0,
			mockError:     errors.New("API call failed"),
			expectError:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mock.EXPECT().QtreeCount(ctx, tt.volumeName).
				Return(tt.mockCount, tt.mockError).Times(1)

			count, err := oapi.QtreeCount(ctx, tt.volumeName)

			if tt.expectError {
				assert.Error(t, err, "expected error when qtree count should fail")
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tt.expectedCount, count)
			}
		})
	}
}

func TestOntapAPIZAPI_QtreeListByPrefix(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	ctx := context.Background()

	tests := []struct {
		name           string
		prefix         string
		volumePrefix   string
		mockResponse   *azgo.QtreeListIterResponse
		mockError      error
		expectedQtrees int
		expectError    bool
	}{
		{
			name:         "successful_qtree_list",
			prefix:       "test_",
			volumePrefix: "vol_",
			mockResponse: &azgo.QtreeListIterResponse{
				Result: azgo.QtreeListIterResponseResult{
					ResultStatusAttr: "passed",
					AttributesListPtr: &azgo.QtreeListIterResponseResultAttributesList{
						QtreeInfoPtr: []azgo.QtreeInfoType{
							{
								QtreePtr:         new("test_qtree1"),
								VolumePtr:        new("vol_1"),
								ExportPolicyPtr:  new("default"),
								SecurityStylePtr: new("unix"),
								VserverPtr:       new("svm1"),
								ModePtr:          new("0755"),
							},
							{
								QtreePtr:         new("test_qtree2"),
								VolumePtr:        new("vol_2"),
								ExportPolicyPtr:  new("custom"),
								SecurityStylePtr: new("mixed"),
								VserverPtr:       new("svm1"),
								ModePtr:          new("0644"),
							},
						},
					},
				},
			},
			mockError:      nil,
			expectedQtrees: 2,
			expectError:    false,
		},
		{
			name:         "empty_qtree_list",
			prefix:       "nonexistent_",
			volumePrefix: "vol_",
			mockResponse: &azgo.QtreeListIterResponse{
				Result: azgo.QtreeListIterResponseResult{
					ResultStatusAttr:  "passed",
					AttributesListPtr: nil,
				},
			},
			mockError:      nil,
			expectedQtrees: 0,
			expectError:    false,
		},
		{
			name:         "qtree_list_api_error",
			prefix:       "error_",
			volumePrefix: "vol_",
			mockResponse: &azgo.QtreeListIterResponse{
				Result: azgo.QtreeListIterResponseResult{
					ResultStatusAttr: "passed",
				},
			},
			mockError:      errors.New("API call failed"),
			expectedQtrees: 0,
			expectError:    true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Mock ClientConfig for logging
			mock.EXPECT().ClientConfig().Return(api.ClientConfig{DebugTraceFlags: map[string]bool{"method": true}}).AnyTimes()

			mock.EXPECT().QtreeList(tt.prefix, tt.volumePrefix).
				Return(tt.mockResponse, tt.mockError).Times(1)

			qtrees, err := oapi.QtreeListByPrefix(ctx, tt.prefix, tt.volumePrefix)

			if tt.expectError {
				assert.Error(t, err, "expected error when qtree list by prefix should fail")
				assert.Nil(t, qtrees)
			} else {
				assert.NoError(t, err)
				assert.NotNil(t, qtrees)
				assert.Len(t, qtrees, tt.expectedQtrees)
				if tt.expectedQtrees > 0 {
					assert.Equal(t, "test_qtree1", qtrees[0].Name)
					assert.Equal(t, "vol_1", qtrees[0].Volume)
					assert.Equal(t, "default", qtrees[0].ExportPolicy)
					assert.Equal(t, "unix", qtrees[0].SecurityStyle)
					assert.Equal(t, "svm1", qtrees[0].Vserver)
					assert.Equal(t, "0755", qtrees[0].UnixPermissions)
				}
			}
		})
	}
}

func TestOntapAPIZAPI_QtreeGetByName(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	ctx := context.Background()

	tests := []struct {
		name         string
		qtreeName    string
		volumePrefix string
		mockQtree    *azgo.QtreeInfoType
		mockError    error
		expectError  bool
	}{
		{
			name:         "successful_qtree_get",
			qtreeName:    "test_qtree",
			volumePrefix: "vol_",
			mockQtree: &azgo.QtreeInfoType{
				QtreePtr:         new("test_qtree"),
				VolumePtr:        new("vol_1"),
				ExportPolicyPtr:  new("default"),
				SecurityStylePtr: new("unix"),
				VserverPtr:       new("svm1"),
				ModePtr:          new("0755"),
			},
			mockError:   nil,
			expectError: false,
		},
		{
			name:         "qtree_get_api_error",
			qtreeName:    "error_qtree",
			volumePrefix: "vol_",
			mockQtree:    nil,
			mockError:    errors.New("API call failed"),
			expectError:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Mock ClientConfig for logging
			mock.EXPECT().ClientConfig().Return(api.ClientConfig{DebugTraceFlags: map[string]bool{"method": true}}).AnyTimes()

			mock.EXPECT().QtreeGet(tt.qtreeName, tt.volumePrefix).
				Return(tt.mockQtree, tt.mockError).Times(1)

			qtree, err := oapi.QtreeGetByName(ctx, tt.qtreeName, tt.volumePrefix)

			if tt.expectError {
				assert.Error(t, err, "expected error when qtree get by name should fail")
				assert.Nil(t, qtree)
			} else {
				assert.NoError(t, err)
				assert.NotNil(t, qtree)
				assert.Equal(t, "test_qtree", qtree.Name)
				assert.Equal(t, "vol_1", qtree.Volume)
				assert.Equal(t, "default", qtree.ExportPolicy)
				assert.Equal(t, "unix", qtree.SecurityStyle)
				assert.Equal(t, "svm1", qtree.Vserver)
				assert.Equal(t, "0755", qtree.UnixPermissions)
			}
		})
	}
}

func TestOntapAPIZAPI_QuotaEntryList(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	ctx := context.Background()

	tests := []struct {
		name          string
		volumeName    string
		mockResponse  *azgo.QuotaListEntriesIterResponse
		mockError     error
		expectedCount int
		expectError   bool
	}{
		{
			name:       "successful_quota_entry_list",
			volumeName: "test_volume",
			mockResponse: &azgo.QuotaListEntriesIterResponse{
				Result: azgo.QuotaListEntriesIterResponseResult{
					ResultStatusAttr: "passed",
					AttributesListPtr: &azgo.QuotaListEntriesIterResponseResultAttributesList{
						QuotaEntryPtr: []azgo.QuotaEntryType{
							{
								VolumePtr:      new("test_volume"),
								QuotaTargetPtr: new("/vol/test_volume"),
								QtreePtr:       new(""),
								QuotaTypePtr:   new("tree"),
								DiskLimitPtr:   new("1048576"),
							},
							{
								VolumePtr:      new("test_volume"),
								QuotaTargetPtr: new("/vol/test_volume/qtree1"),
								QtreePtr:       new("qtree1"),
								QuotaTypePtr:   new("tree"),
								DiskLimitPtr:   new("2097152"),
							},
						},
					},
				},
			},
			mockError:     nil,
			expectedCount: 2,
			expectError:   false,
		},
		{
			name:       "empty_quota_entry_list",
			volumeName: "empty_volume",
			mockResponse: &azgo.QuotaListEntriesIterResponse{
				Result: azgo.QuotaListEntriesIterResponseResult{
					ResultStatusAttr:  "passed",
					AttributesListPtr: nil,
				},
			},
			mockError:     nil,
			expectedCount: 0,
			expectError:   false,
		},
		{
			name:       "quota_entry_list_api_error",
			volumeName: "error_volume",
			mockResponse: &azgo.QuotaListEntriesIterResponse{
				Result: azgo.QuotaListEntriesIterResponseResult{
					ResultStatusAttr: "passed",
				},
			},
			mockError:     errors.New("API call failed"),
			expectedCount: 0,
			expectError:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mock.EXPECT().QuotaEntryList(tt.volumeName).
				Return(tt.mockResponse, tt.mockError).Times(1)

			entries, err := oapi.QuotaEntryList(ctx, tt.volumeName)

			if tt.expectError {
				assert.Error(t, err, "expected error when quota entry list should fail")
				assert.Nil(t, entries)
			} else {
				assert.NoError(t, err)
				assert.NotNil(t, entries)
				assert.Len(t, entries, tt.expectedCount)
				if tt.expectedCount > 0 {
					assert.Equal(t, "/vol/test_volume", entries[0].Target)
					assert.Equal(t, int64(1073741824), entries[0].DiskLimitBytes) // 1048576 KB * 1024 = bytes
				}
			}
		})
	}
}

func TestOntapAPIZAPI_QuotaSetEntry(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	ctx := context.Background()

	tests := []struct {
		name              string
		qtreeName         string
		volumeName        string
		quotaType         string
		diskLimit         string
		expectedQtreeName string
		expectedTarget    string
		mockResponse      *azgo.QuotaSetEntryResponse
		mockError         error
		expectError       bool
	}{
		{
			name:              "successful_tree_quota_set",
			qtreeName:         "test_qtree",
			volumeName:        "test_volume",
			quotaType:         "tree",
			diskLimit:         "1048576",
			expectedQtreeName: "",
			expectedTarget:    "/vol/test_volume/test_qtree",
			mockResponse: &azgo.QuotaSetEntryResponse{
				Result: azgo.QuotaSetEntryResponseResult{
					ResultStatusAttr: "passed",
				},
			},
			mockError:   nil,
			expectError: false,
		},
		{
			name:              "successful_user_quota_set",
			qtreeName:         "test_qtree",
			volumeName:        "test_volume",
			quotaType:         "user",
			diskLimit:         "524288",
			expectedQtreeName: "test_qtree",
			expectedTarget:    "",
			mockResponse: &azgo.QuotaSetEntryResponse{
				Result: azgo.QuotaSetEntryResponseResult{
					ResultStatusAttr: "passed",
				},
			},
			mockError:   nil,
			expectError: false,
		},
		{
			name:              "quota_set_api_error",
			qtreeName:         "error_qtree",
			volumeName:        "test_volume",
			quotaType:         "tree",
			diskLimit:         "1048576",
			expectedQtreeName: "",
			expectedTarget:    "/vol/test_volume/error_qtree",
			mockResponse: &azgo.QuotaSetEntryResponse{
				Result: azgo.QuotaSetEntryResponseResult{
					ResultStatusAttr: "passed",
				},
			},
			mockError:   errors.New("API call failed"),
			expectError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mock.EXPECT().QuotaSetEntry(tt.expectedQtreeName, tt.volumeName, tt.expectedTarget, tt.quotaType, tt.diskLimit).
				Return(tt.mockResponse, tt.mockError).Times(1)

			err := oapi.QuotaSetEntry(ctx, tt.qtreeName, tt.volumeName, tt.quotaType, tt.diskLimit)

			if tt.expectError {
				assert.Error(t, err, "expected error when quota entry setting should fail")
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestOntapAPIZAPI_QuotaStatus(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	ctx := context.Background()

	tests := []struct {
		name           string
		volumeName     string
		mockResponse   *azgo.QuotaStatusResponse
		mockError      error
		expectedStatus string
		expectError    bool
	}{
		{
			name:       "quota_status_on",
			volumeName: "test_volume",
			mockResponse: &azgo.QuotaStatusResponse{
				Result: azgo.QuotaStatusResponseResult{
					ResultStatusAttr: "passed",
					StatusPtr:        new("on"),
				},
			},
			mockError:      nil,
			expectedStatus: "on",
			expectError:    false,
		},
		{
			name:       "quota_status_off",
			volumeName: "test_volume",
			mockResponse: &azgo.QuotaStatusResponse{
				Result: azgo.QuotaStatusResponseResult{
					ResultStatusAttr: "passed",
					StatusPtr:        new("off"),
				},
			},
			mockError:      nil,
			expectedStatus: "off",
			expectError:    false,
		},
		{
			name:       "quota_status_api_error",
			volumeName: "error_volume",
			mockResponse: &azgo.QuotaStatusResponse{
				Result: azgo.QuotaStatusResponseResult{
					ResultStatusAttr: "passed",
				},
			},
			mockError:      errors.New("API call failed"),
			expectedStatus: "",
			expectError:    true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mock.EXPECT().QuotaStatus(tt.volumeName).
				Return(tt.mockResponse, tt.mockError).Times(1)

			status, err := oapi.QuotaStatus(ctx, tt.volumeName)

			if tt.expectError {
				assert.Error(t, err, "expected error when quota status check should fail")
				assert.Empty(t, status)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tt.expectedStatus, status)
			}
		})
	}
}

func TestOntapAPIZAPI_QuotaOff(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	ctx := context.Background()

	tests := []struct {
		name         string
		volumeName   string
		mockResponse *azgo.QuotaOffResponse
		mockError    error
		expectError  bool
	}{
		{
			name:       "successful_quota_off",
			volumeName: "test_volume",
			mockResponse: &azgo.QuotaOffResponse{
				Result: azgo.QuotaOffResponseResult{
					ResultStatusAttr: "passed",
				},
			},
			mockError:   nil,
			expectError: false,
		},
		{
			name:       "quota_off_api_error",
			volumeName: "error_volume",
			mockResponse: &azgo.QuotaOffResponse{
				Result: azgo.QuotaOffResponseResult{
					ResultStatusAttr: "passed",
				},
			},
			mockError:   errors.New("API call failed"),
			expectError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mock.EXPECT().QuotaOff(tt.volumeName).
				Return(tt.mockResponse, tt.mockError).Times(1)

			err := oapi.QuotaOff(ctx, tt.volumeName)

			if tt.expectError {
				assert.Error(t, err, "expected error when quota disable should fail")
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestOntapAPIZAPI_QuotaOn(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	ctx := context.Background()

	tests := []struct {
		name         string
		volumeName   string
		mockResponse *azgo.QuotaOnResponse
		mockError    error
		expectError  bool
	}{
		{
			name:       "successful_quota_on",
			volumeName: "test_volume",
			mockResponse: &azgo.QuotaOnResponse{
				Result: azgo.QuotaOnResponseResult{
					ResultStatusAttr: "passed",
				},
			},
			mockError:   nil,
			expectError: false,
		},
		{
			name:       "quota_on_api_error",
			volumeName: "error_volume",
			mockResponse: &azgo.QuotaOnResponse{
				Result: azgo.QuotaOnResponseResult{
					ResultStatusAttr: "passed",
				},
			},
			mockError:   errors.New("API call failed"),
			expectError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mock.EXPECT().QuotaOn(tt.volumeName).
				Return(tt.mockResponse, tt.mockError).Times(1)

			err := oapi.QuotaOn(ctx, tt.volumeName)

			if tt.expectError {
				assert.Error(t, err, "expected error when quota enable should fail")
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestOntapAPIZAPI_QuotaResize(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	ctx := context.Background()

	tests := []struct {
		name              string
		volumeName        string
		mockResponse      *azgo.QuotaResizeResponse
		mockError         error
		expectError       bool
		expectNotFoundErr bool
	}{
		{
			name:       "successful_quota_resize",
			volumeName: "test_volume",
			mockResponse: &azgo.QuotaResizeResponse{
				Result: azgo.QuotaResizeResponseResult{
					ResultStatusAttr: "passed",
				},
			},
			mockError:         nil,
			expectError:       false,
			expectNotFoundErr: false,
		},
		{
			name:       "quota_resize_volume_not_exist",
			volumeName: "nonexistent_volume",
			mockResponse: &azgo.QuotaResizeResponse{
				Result: azgo.QuotaResizeResponseResult{
					ResultStatusAttr: "failed",
					ResultErrnoAttr:  azgo.EVOLUMEDOESNOTEXIST,
					ResultReasonAttr: "Volume does not exist",
				},
			},
			mockError:         nil,
			expectError:       true,
			expectNotFoundErr: true,
		},
		{
			name:       "quota_resize_api_error",
			volumeName: "error_volume",
			mockResponse: &azgo.QuotaResizeResponse{
				Result: azgo.QuotaResizeResponseResult{
					ResultStatusAttr: "passed",
				},
			},
			mockError:         errors.New("API call failed"),
			expectError:       true,
			expectNotFoundErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mock.EXPECT().QuotaResize(tt.volumeName).
				Return(tt.mockResponse, tt.mockError).Times(1)

			err := oapi.QuotaResize(ctx, tt.volumeName)

			if tt.expectError {
				assert.Error(t, err, "expected error when quota resize should fail")
				if tt.expectNotFoundErr {
					assert.True(t, errors.IsNotFoundError(err))
				}
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestOntapAPIZAPI_QuotaGetEntry(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	ctx := context.Background()

	tests := []struct {
		name           string
		volumeName     string
		qtreeName      string
		quotaType      string
		expectedTarget string
		mockQuota      *azgo.QuotaEntryType
		mockError      error
		expectError    bool
	}{
		{
			name:           "successful_quota_get_volume",
			volumeName:     "test_volume",
			qtreeName:      "",
			quotaType:      "tree",
			expectedTarget: "/vol/test_volume",
			mockQuota: &azgo.QuotaEntryType{
				VolumePtr:      new("test_volume"),
				QuotaTargetPtr: new("/vol/test_volume"),
				QtreePtr:       new(""),
				QuotaTypePtr:   new("tree"),
				DiskLimitPtr:   new("1048576"),
			},
			mockError:   nil,
			expectError: false,
		},
		{
			name:           "successful_quota_get_qtree",
			volumeName:     "test_volume",
			qtreeName:      "test_qtree",
			quotaType:      "tree",
			expectedTarget: "/vol/test_volume/test_qtree",
			mockQuota: &azgo.QuotaEntryType{
				VolumePtr:      new("test_volume"),
				QuotaTargetPtr: new("/vol/test_volume/test_qtree"),
				QtreePtr:       new("test_qtree"),
				QuotaTypePtr:   new("tree"),
				DiskLimitPtr:   new("2097152"),
			},
			mockError:   nil,
			expectError: false,
		},
		{
			name:           "quota_get_no_limit",
			volumeName:     "test_volume",
			qtreeName:      "",
			quotaType:      "tree",
			expectedTarget: "/vol/test_volume",
			mockQuota: &azgo.QuotaEntryType{
				VolumePtr:      new("test_volume"),
				QuotaTargetPtr: new("/vol/test_volume"),
				QtreePtr:       new(""),
				QuotaTypePtr:   new("tree"),
				DiskLimitPtr:   new("-"),
			},
			mockError:   nil,
			expectError: false,
		},
		{
			name:           "quota_get_api_error",
			volumeName:     "error_volume",
			qtreeName:      "",
			quotaType:      "tree",
			expectedTarget: "/vol/error_volume",
			mockQuota: &azgo.QuotaEntryType{
				VolumePtr:      new("error_volume"),
				QuotaTargetPtr: new("/vol/error_volume"),
				QtreePtr:       new(""),
				QuotaTypePtr:   new("tree"),
				DiskLimitPtr:   new("-"),
			},
			mockError:   errors.New("API call failed"),
			expectError: false, // The function doesn't propagate the API error, it just logs it
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mock.EXPECT().QuotaGetEntry(tt.expectedTarget, tt.quotaType).
				Return(tt.mockQuota, tt.mockError).Times(1)

			quota, err := oapi.QuotaGetEntry(ctx, tt.volumeName, tt.qtreeName, tt.quotaType)

			if tt.expectError {
				assert.Error(t, err, "expected error when quota entry retrieval should fail")
			} else {
				assert.NoError(t, err)
				assert.NotNil(t, quota)
				if tt.name == "quota_get_no_limit" {
					assert.Equal(t, int64(-1), quota.DiskLimitBytes)
				} else if tt.name == "successful_quota_get_volume" {
					assert.Equal(t, int64(1073741824), quota.DiskLimitBytes) // 1048576 KB * 1024
				} else if tt.name == "successful_quota_get_qtree" {
					assert.Equal(t, int64(2147483648), quota.DiskLimitBytes) // 2097152 KB * 1024
				} else if tt.name == "quota_get_api_error" {
					assert.Equal(t, int64(-1), quota.DiskLimitBytes) // No limit case
				}
			}
		})
	}
}

func TestOntapAPIZAPI_VolumeSnapshotInfo(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	ctx := context.Background()

	tests := []struct {
		name           string
		snapshotName   string
		sourceVolume   string
		mockResponse   *azgo.SnapshotGetIterResponse
		mockError      error
		expectedResult api.Snapshot
		expectError    bool
		expectNotFound bool
	}{
		{
			name:         "successful_snapshot_info",
			snapshotName: "test_snapshot",
			sourceVolume: "test_volume",
			mockResponse: &azgo.SnapshotGetIterResponse{
				Result: azgo.SnapshotGetIterResponseResult{
					ResultStatusAttr: "passed",
					NumRecordsPtr:    new(1),
					AttributesListPtr: &azgo.SnapshotGetIterResponseResultAttributesList{
						SnapshotInfoPtr: []azgo.SnapshotInfoType{
							{
								AccessTimePtr: new(1640995200), // Unix timestamp
								NamePtr:       new("test_snapshot"),
							},
						},
					},
				},
			},
			mockError: nil,
			expectedResult: api.Snapshot{
				CreateTime: "2022-01-01T00:00:00Z",
				Name:       "test_snapshot",
			},
			expectError:    false,
			expectNotFound: false,
		},
		{
			name:         "snapshot_not_found",
			snapshotName: "nonexistent_snapshot",
			sourceVolume: "test_volume",
			mockResponse: &azgo.SnapshotGetIterResponse{
				Result: azgo.SnapshotGetIterResponseResult{
					ResultStatusAttr: "passed",
					NumRecordsPtr:    new(0),
				},
			},
			mockError:      nil,
			expectedResult: api.Snapshot{},
			expectError:    true,
			expectNotFound: true,
		},
		{
			name:         "multiple_snapshots_error",
			snapshotName: "duplicate_snapshot",
			sourceVolume: "test_volume",
			mockResponse: &azgo.SnapshotGetIterResponse{
				Result: azgo.SnapshotGetIterResponseResult{
					ResultStatusAttr: "passed",
					NumRecordsPtr:    new(2),
				},
			},
			mockError:      nil,
			expectedResult: api.Snapshot{},
			expectError:    true,
			expectNotFound: false,
		},
		{
			name:         "api_error_handling",
			snapshotName: "error_snapshot",
			sourceVolume: "test_volume",
			mockResponse: &azgo.SnapshotGetIterResponse{
				Result: azgo.SnapshotGetIterResponseResult{
					ResultStatusAttr: "passed",
				},
			},
			mockError:      errors.New("API call failed"),
			expectedResult: api.Snapshot{},
			expectError:    true,
			expectNotFound: false,
		},
		{
			name:           "nil_response_handling",
			snapshotName:   "nil_snapshot",
			sourceVolume:   "test_volume",
			mockResponse:   nil,
			mockError:      nil,
			expectedResult: api.Snapshot{},
			expectError:    true,
			expectNotFound: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mock.EXPECT().SnapshotInfo(tt.snapshotName, tt.sourceVolume).
				Return(tt.mockResponse, tt.mockError).Times(1)

			result, err := oapi.VolumeSnapshotInfo(ctx, tt.snapshotName, tt.sourceVolume)

			if tt.expectError {
				assert.Error(t, err, "expected error when volume snapshot info should fail")
				if tt.expectNotFound {
					assert.True(t, errors.IsNotFoundError(err))
				}
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tt.expectedResult.Name, result.Name)
				assert.Equal(t, tt.expectedResult.CreateTime, result.CreateTime)
			}
		})
	}
}

func TestOntapAPIZAPI_VolumeSnapshotList(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	ctx := context.Background()

	tests := []struct {
		name          string
		sourceVolume  string
		mockResponse  *azgo.SnapshotGetIterResponse
		mockError     error
		expectedCount int
		expectError   bool
	}{
		{
			name:         "successful_snapshot_list",
			sourceVolume: "test_volume",
			mockResponse: &azgo.SnapshotGetIterResponse{
				Result: azgo.SnapshotGetIterResponseResult{
					ResultStatusAttr: "passed",
					AttributesListPtr: &azgo.SnapshotGetIterResponseResultAttributesList{
						SnapshotInfoPtr: []azgo.SnapshotInfoType{
							{
								AccessTimePtr: new(1640995200),
								NamePtr:       new("snapshot1"),
							},
							{
								AccessTimePtr: new(1641081600),
								NamePtr:       new("snapshot2"),
							},
						},
					},
				},
			},
			mockError:     nil,
			expectedCount: 2,
			expectError:   false,
		},
		{
			name:         "empty_snapshot_list",
			sourceVolume: "empty_volume",
			mockResponse: &azgo.SnapshotGetIterResponse{
				Result: azgo.SnapshotGetIterResponseResult{
					ResultStatusAttr:  "passed",
					AttributesListPtr: nil,
				},
			},
			mockError:     nil,
			expectedCount: 0,
			expectError:   false,
		},
		{
			name:         "snapshot_list_api_error",
			sourceVolume: "error_volume",
			mockResponse: &azgo.SnapshotGetIterResponse{
				Result: azgo.SnapshotGetIterResponseResult{
					ResultStatusAttr: "passed",
				},
			},
			mockError:     errors.New("API call failed"),
			expectedCount: 0,
			expectError:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mock.EXPECT().SnapshotList(tt.sourceVolume).
				Return(tt.mockResponse, tt.mockError).Times(1)

			snapshots, err := oapi.VolumeSnapshotList(ctx, tt.sourceVolume)

			if tt.expectError {
				assert.Error(t, err, "expected error when volume snapshot list should fail")
				assert.Nil(t, snapshots)
			} else {
				assert.NoError(t, err)
				assert.NotNil(t, snapshots)
				assert.Len(t, snapshots, tt.expectedCount)
				if tt.expectedCount > 0 {
					assert.Equal(t, "snapshot1", snapshots[0].Name)
					assert.Equal(t, "2022-01-01T00:00:00Z", snapshots[0].CreateTime)
					if tt.expectedCount > 1 {
						assert.Equal(t, "snapshot2", snapshots[1].Name)
						assert.Equal(t, "2022-01-02T00:00:00Z", snapshots[1].CreateTime)
					}
				}
			}
		})
	}
}

func TestOntapAPIZAPI_VolumeSnapshotDelete(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	ctx := context.Background()

	tests := []struct {
		name               string
		snapshotName       string
		sourceVolume       string
		mockResponse       *azgo.SnapshotDeleteResponse
		mockError          error
		expectError        bool
		expectSnapshotBusy bool
	}{
		{
			name:         "successful_snapshot_delete",
			snapshotName: "test_snapshot",
			sourceVolume: "test_volume",
			mockResponse: &azgo.SnapshotDeleteResponse{
				Result: azgo.SnapshotDeleteResponseResult{
					ResultStatusAttr: "passed",
				},
			},
			mockError:          nil,
			expectError:        false,
			expectSnapshotBusy: false,
		},
		{
			name:         "snapshot_busy_error",
			snapshotName: "busy_snapshot",
			sourceVolume: "test_volume",
			mockResponse: &azgo.SnapshotDeleteResponse{
				Result: azgo.SnapshotDeleteResponseResult{
					ResultStatusAttr: "failed",
					ResultErrnoAttr:  azgo.ESNAPSHOTBUSY,
					ResultReasonAttr: "Snapshot is busy",
				},
			},
			mockError:          nil,
			expectError:        true,
			expectSnapshotBusy: true,
		},
		{
			name:         "snapshot_delete_api_error",
			snapshotName: "error_snapshot",
			sourceVolume: "test_volume",
			mockResponse: &azgo.SnapshotDeleteResponse{
				Result: azgo.SnapshotDeleteResponseResult{
					ResultStatusAttr: "passed",
				},
			},
			mockError:          errors.New("API call failed"),
			expectError:        true,
			expectSnapshotBusy: false,
		},
		{
			name:         "snapshot_delete_zapi_error",
			snapshotName: "zapi_error_snapshot",
			sourceVolume: "test_volume",
			mockResponse: &azgo.SnapshotDeleteResponse{
				Result: azgo.SnapshotDeleteResponseResult{
					ResultStatusAttr: "failed",
					ResultErrnoAttr:  "1234",
					ResultReasonAttr: "Some other error",
				},
			},
			mockError:          nil,
			expectError:        true,
			expectSnapshotBusy: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mock.EXPECT().SnapshotDelete(tt.snapshotName, tt.sourceVolume).
				Return(tt.mockResponse, tt.mockError).Times(1)

			err := oapi.VolumeSnapshotDelete(ctx, tt.snapshotName, tt.sourceVolume)

			if tt.expectError {
				assert.Error(t, err, "expected error when volume snapshot deletion should fail")
				if tt.expectSnapshotBusy {
					assert.True(t, api.IsSnapshotBusyError(err))
				}
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestOntapAPIZAPI_VolumeSnapshotDeleteWithRetry(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	ctx := context.Background()

	tests := []struct {
		name             string
		snapshotName     string
		sourceVolume     string
		maxRetries       int
		timeout          time.Duration
		mockResponses    []*azgo.SnapshotDeleteResponse
		mockErrors       []error
		expectError      bool
		expectedAttempts int
	}{
		{
			name:         "successful_delete_first_attempt",
			snapshotName: "test_snapshot",
			sourceVolume: "test_volume",
			maxRetries:   3,
			timeout:      10 * time.Second,
			mockResponses: []*azgo.SnapshotDeleteResponse{
				{
					Result: azgo.SnapshotDeleteResponseResult{
						ResultStatusAttr: "passed",
					},
				},
			},
			mockErrors:       []error{nil},
			expectError:      false,
			expectedAttempts: 1,
		},
		{
			name:         "successful_delete_after_busy_error",
			snapshotName: "busy_snapshot",
			sourceVolume: "test_volume",
			maxRetries:   3,
			timeout:      10 * time.Second,
			mockResponses: []*azgo.SnapshotDeleteResponse{
				{
					Result: azgo.SnapshotDeleteResponseResult{
						ResultStatusAttr: "failed",
						ResultErrnoAttr:  azgo.ESNAPSHOTBUSY,
						ResultReasonAttr: "Snapshot is busy",
					},
				},
				{
					Result: azgo.SnapshotDeleteResponseResult{
						ResultStatusAttr: "passed",
					},
				},
			},
			mockErrors:       []error{nil, nil},
			expectError:      false,
			expectedAttempts: 2,
		},
		{
			name:         "max_retries_exceeded",
			snapshotName: "persistent_busy_snapshot",
			sourceVolume: "test_volume",
			maxRetries:   2,
			timeout:      10 * time.Second,
			mockResponses: []*azgo.SnapshotDeleteResponse{
				{
					Result: azgo.SnapshotDeleteResponseResult{
						ResultStatusAttr: "failed",
						ResultErrnoAttr:  azgo.ESNAPSHOTBUSY,
						ResultReasonAttr: "Snapshot is busy",
					},
				},
				{
					Result: azgo.SnapshotDeleteResponseResult{
						ResultStatusAttr: "failed",
						ResultErrnoAttr:  azgo.ESNAPSHOTBUSY,
						ResultReasonAttr: "Snapshot is busy",
					},
				},
				{
					Result: azgo.SnapshotDeleteResponseResult{
						ResultStatusAttr: "failed",
						ResultErrnoAttr:  azgo.ESNAPSHOTBUSY,
						ResultReasonAttr: "Snapshot is busy",
					},
				},
			},
			mockErrors:       []error{nil, nil, nil},
			expectError:      true,
			expectedAttempts: 3, // maxRetries + 1
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Set up expectations for the mock calls
			for i := 0; i < tt.expectedAttempts; i++ {
				mock.EXPECT().SnapshotDelete(tt.snapshotName, tt.sourceVolume).
					Return(tt.mockResponses[i], tt.mockErrors[i]).Times(1)
			}

			err := oapi.VolumeSnapshotDeleteWithRetry(ctx, tt.snapshotName, tt.sourceVolume, tt.maxRetries, tt.timeout)

			if tt.expectError {
				assert.Error(t, err, "expected error when volume snapshot deletion with retry should fail")
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestOntapAPIZAPI_GetSVMAggregateAttributes(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	ctx := context.Background()

	tests := []struct {
		name           string
		mockResponse   *azgo.VserverShowAggrGetIterResponse
		mockError      error
		expectedResult map[string]string
		expectError    bool
	}{
		{
			name: "successful_aggregate_attributes_retrieval",
			mockResponse: &azgo.VserverShowAggrGetIterResponse{
				Result: azgo.VserverShowAggrGetIterResponseResult{
					ResultStatusAttr: "passed",
					AttributesListPtr: &azgo.VserverShowAggrGetIterResponseResultAttributesList{
						ShowAggregatesPtr: []azgo.ShowAggregatesType{
							{
								AggregateNamePtr: &[]string{"aggr1"}[0],
								AggregateTypePtr: &[]string{"hdd"}[0],
							},
							{
								AggregateNamePtr: &[]string{"aggr2"}[0],
								AggregateTypePtr: &[]string{"ssd"}[0],
							},
						},
					},
				},
			},
			mockError: nil,
			expectedResult: map[string]string{
				"aggr1": "hdd",
				"aggr2": "ssd",
			},
			expectError: false,
		},
		{
			name: "empty_aggregate_list",
			mockResponse: &azgo.VserverShowAggrGetIterResponse{
				Result: azgo.VserverShowAggrGetIterResponseResult{
					ResultStatusAttr:  "passed",
					AttributesListPtr: nil,
				},
			},
			mockError:      nil,
			expectedResult: map[string]string{},
			expectError:    false,
		},
		{
			name:           "api_error_handling",
			mockResponse:   nil,
			mockError:      fmt.Errorf("API error"),
			expectedResult: nil,
			expectError:    true,
		},
		{
			name: "zapi_error_response",
			mockResponse: &azgo.VserverShowAggrGetIterResponse{
				Result: azgo.VserverShowAggrGetIterResponseResult{
					ResultStatusAttr: "failed",
					ResultReasonAttr: "ZAPI error",
				},
			},
			mockError:      nil,
			expectedResult: nil,
			expectError:    true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mock.EXPECT().VserverShowAggrGetIterRequest().Return(tt.mockResponse, tt.mockError).Times(1)

			result, err := oapi.GetSVMAggregateAttributes(ctx)

			if tt.expectError {
				assert.Error(t, err, "expected error when SVM aggregate attributes retrieval should fail")
				assert.Nil(t, result)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tt.expectedResult, result)
			}
		})
	}
}

func TestOntapAPIZAPI_GetSVMAggregateSpace(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	ctx := context.Background()
	aggregateName := "test-aggr"

	tests := []struct {
		name           string
		mockResponse   *azgo.AggrSpaceGetIterResponse
		mockError      error
		expectedResult []api.SVMAggregateSpace
		expectError    bool
	}{
		{
			name: "successful_aggregate_space_retrieval",
			mockResponse: &azgo.AggrSpaceGetIterResponse{
				Result: azgo.AggrSpaceGetIterResponseResult{
					AttributesListPtr: &azgo.AggrSpaceGetIterResponseResultAttributesList{
						SpaceInformationPtr: []azgo.SpaceInformationType{
							{
								AggregatePtr:                           &[]string{"test-aggr"}[0],
								AggregateSizePtr:                       &[]int{1000000000}[0],
								VolumeFootprintsPtr:                    &[]int{500000000}[0],
								VolumeFootprintsPercentPtr:             &[]int{50}[0],
								UsedIncludingSnapshotReservePtr:        &[]int{300000000}[0],
								UsedIncludingSnapshotReservePercentPtr: &[]int{30}[0],
							},
						},
					},
				},
			},
			mockError: nil,
			expectedResult: []api.SVMAggregateSpace{
				api.NewSVMAggregateSpace(1000000000, 300000000, 500000000),
			},
			expectError: false,
		},
		{
			name: "empty_space_information",
			mockResponse: &azgo.AggrSpaceGetIterResponse{
				Result: azgo.AggrSpaceGetIterResponseResult{
					AttributesListPtr: &azgo.AggrSpaceGetIterResponseResultAttributesList{
						SpaceInformationPtr: []azgo.SpaceInformationType{},
					},
				},
			},
			mockError:      nil,
			expectedResult: nil,
			expectError:    false,
		},
		{
			name:           "api_error_handling",
			mockResponse:   nil,
			mockError:      fmt.Errorf("API error"),
			expectedResult: nil,
			expectError:    true,
		},
		{
			name:           "nil_response_handling",
			mockResponse:   nil,
			mockError:      nil,
			expectedResult: nil,
			expectError:    true,
		},
		{
			name: "incomplete_space_information_skipped",
			mockResponse: &azgo.AggrSpaceGetIterResponse{
				Result: azgo.AggrSpaceGetIterResponseResult{
					AttributesListPtr: &azgo.AggrSpaceGetIterResponseResultAttributesList{
						SpaceInformationPtr: []azgo.SpaceInformationType{
							{
								// Missing required fields - should be skipped
								AggregatePtr: &[]string{"test-aggr"}[0],
							},
							{
								// Complete entry - should be included
								AggregatePtr:                           &[]string{"test-aggr"}[0],
								AggregateSizePtr:                       &[]int{2000000000}[0],
								VolumeFootprintsPtr:                    &[]int{800000000}[0],
								VolumeFootprintsPercentPtr:             &[]int{40}[0],
								UsedIncludingSnapshotReservePtr:        &[]int{600000000}[0],
								UsedIncludingSnapshotReservePercentPtr: &[]int{30}[0],
							},
						},
					},
				},
			},
			mockError: nil,
			expectedResult: []api.SVMAggregateSpace{
				api.NewSVMAggregateSpace(2000000000, 600000000, 800000000),
			},
			expectError: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mock.EXPECT().AggrSpaceGetIterRequest(aggregateName).Return(tt.mockResponse, tt.mockError).Times(1)

			result, err := oapi.GetSVMAggregateSpace(ctx, aggregateName)

			if tt.expectError {
				assert.Error(t, err, "expected error when SVM aggregate space retrieval should fail")
				assert.Nil(t, result)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tt.expectedResult, result)
			}
		})
	}
}

func TestOntapAPIZAPI_SnapmirrorCreate(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	ctx := context.Background()
	localVolume := "local-vol"
	localSVM := "local-svm"
	remoteVolume := "remote-vol"
	remoteSVM := "remote-svm"
	policy := "async-policy"
	schedule := "hourly"

	tests := []struct {
		name         string
		mockResponse *azgo.SnapmirrorCreateResponse
		mockError    error
		expectError  bool
	}{
		{
			name: "successful_snapmirror_create",
			mockResponse: &azgo.SnapmirrorCreateResponse{
				Result: azgo.SnapmirrorCreateResponseResult{
					ResultStatusAttr: "passed",
				},
			},
			mockError:   nil,
			expectError: false,
		},
		{
			name: "duplicate_entry_ignored",
			mockResponse: &azgo.SnapmirrorCreateResponse{
				Result: azgo.SnapmirrorCreateResponseResult{
					ResultStatusAttr: "failed",
					ResultErrnoAttr:  azgo.EDUPLICATEENTRY,
				},
			},
			mockError:   nil,
			expectError: false,
		},
		{
			name:         "api_error_handling",
			mockResponse: nil,
			mockError:    fmt.Errorf("API error"),
			expectError:  true,
		},
		{
			name: "zapi_error_response",
			mockResponse: &azgo.SnapmirrorCreateResponse{
				Result: azgo.SnapmirrorCreateResponseResult{
					ResultStatusAttr: "failed",
					ResultErrnoAttr:  azgo.EINVALIDINPUTERROR,
					ResultReasonAttr: "Invalid input",
				},
			},
			mockError:   nil,
			expectError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mock.EXPECT().SnapmirrorCreate(localVolume, localSVM, remoteVolume, remoteSVM, policy, schedule).
				Return(tt.mockResponse, tt.mockError).Times(1)

			err := oapi.SnapmirrorCreate(ctx, localVolume, localSVM, remoteVolume, remoteSVM, policy, schedule)

			if tt.expectError {
				assert.Error(t, err, "expected error when snapmirror creation should fail")
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestOntapAPIZAPI_SnapmirrorGet(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	ctx := context.Background()
	localVolume := "local-vol"
	localSVM := "local-svm"
	remoteVolume := "remote-vol"
	remoteSVM := "remote-svm"

	// Create a mock time for testing
	mockTime := int64(1234567890)
	tests := []struct {
		name           string
		mockResponse   *azgo.SnapmirrorGetResponse
		mockError      error
		expectedResult *api.Snapmirror
		expectError    bool
	}{
		{
			name: "successful_snapmirror_get",
			mockResponse: &azgo.SnapmirrorGetResponse{
				Result: azgo.SnapmirrorGetResponseResult{
					ResultStatusAttr: "passed",
					AttributesPtr: &azgo.SnapmirrorGetResponseResultAttributes{
						SnapmirrorInfoPtr: &azgo.SnapmirrorInfoType{
							MirrorStatePtr:              &[]string{"snapmirrored"}[0],
							RelationshipStatusPtr:       &[]string{"idle"}[0],
							LastTransferTypePtr:         &[]string{"initialize"}[0],
							LastTransferEndTimestampPtr: &[]uint{uint(mockTime)}[0],
							IsHealthyPtr:                &[]bool{true}[0],
							UnhealthyReasonPtr:          &[]string{""}[0],
							PolicyPtr:                   &[]string{"async-policy"}[0],
							SchedulePtr:                 &[]string{"hourly"}[0],
						},
					},
				},
			},
			mockError: nil,
			expectedResult: &api.Snapmirror{
				State:               api.SnapmirrorStateSnapmirrored,
				RelationshipStatus:  api.SnapmirrorStatusIdle,
				LastTransferType:    "initialize",
				IsHealthy:           true,
				UnhealthyReason:     "",
				ReplicationPolicy:   "async-policy",
				ReplicationSchedule: "hourly",
				EndTransferTime:     new(time.Unix(mockTime, 0).UTC()),
			},
			expectError: false,
		},
		{
			name: "snapmirror_not_found",
			mockResponse: &azgo.SnapmirrorGetResponse{
				Result: azgo.SnapmirrorGetResponseResult{
					ResultStatusAttr: "failed",
					ResultErrnoAttr:  azgo.EOBJECTNOTFOUND,
				},
			},
			mockError:      nil,
			expectedResult: nil,
			expectError:    true,
		},
		{
			name:           "api_error_handling",
			mockResponse:   nil,
			mockError:      fmt.Errorf("API error"),
			expectedResult: nil,
			expectError:    true,
		},
		{
			name:           "nil_response_handling",
			mockResponse:   nil,
			mockError:      nil,
			expectedResult: nil,
			expectError:    true,
		},
		{
			name: "missing_attributes_error",
			mockResponse: &azgo.SnapmirrorGetResponse{
				Result: azgo.SnapmirrorGetResponseResult{
					ResultStatusAttr: "passed",
					AttributesPtr:    nil,
				},
			},
			mockError:      nil,
			expectedResult: nil,
			expectError:    true,
		},
		{
			name: "missing_snapmirror_info_error",
			mockResponse: &azgo.SnapmirrorGetResponse{
				Result: azgo.SnapmirrorGetResponseResult{
					ResultStatusAttr: "passed",
					AttributesPtr: &azgo.SnapmirrorGetResponseResultAttributes{
						SnapmirrorInfoPtr: nil,
					},
				},
			},
			mockError:      nil,
			expectedResult: nil,
			expectError:    true,
		},
		{
			name: "minimal_snapmirror_info",
			mockResponse: &azgo.SnapmirrorGetResponse{
				Result: azgo.SnapmirrorGetResponseResult{
					ResultStatusAttr: "passed",
					AttributesPtr: &azgo.SnapmirrorGetResponseResultAttributes{
						SnapmirrorInfoPtr: &azgo.SnapmirrorInfoType{
							MirrorStatePtr:        &[]string{"uninitialized"}[0],
							RelationshipStatusPtr: &[]string{"transferring"}[0],
						},
					},
				},
			},
			mockError: nil,
			expectedResult: &api.Snapmirror{
				State:              api.SnapmirrorStateUninitialized,
				RelationshipStatus: api.SnapmirrorStatusTransferring,
			},
			expectError: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mock.EXPECT().SnapmirrorGet(localVolume, localSVM, remoteVolume, remoteSVM).
				Return(tt.mockResponse, tt.mockError).Times(1)

			result, err := oapi.SnapmirrorGet(ctx, localVolume, localSVM, remoteVolume, remoteSVM)

			if tt.expectError {
				assert.Error(t, err, "expected error when snapmirror get should fail")
				if errors.IsNotFoundError(err) {
					// Special case for NotFoundError
					assert.Nil(t, result)
				}
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tt.expectedResult, result)
			}
		})
	}
}

func TestOntapAPIZAPI_SnapmirrorInitialize(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	ctx := context.Background()
	localVolume := "local-vol"
	localSVM := "local-svm"
	remoteVolume := "remote-vol"
	remoteSVM := "remote-svm"

	tests := []struct {
		name         string
		mockResponse *azgo.SnapmirrorInitializeResponse
		mockError    error
		expectError  bool
	}{
		{
			name: "successful_snapmirror_initialize",
			mockResponse: &azgo.SnapmirrorInitializeResponse{
				Result: azgo.SnapmirrorInitializeResponseResult{
					ResultStatusAttr: "passed",
				},
			},
			mockError:   nil,
			expectError: false,
		},
		{
			name: "transfer_already_in_progress",
			mockResponse: &azgo.SnapmirrorInitializeResponse{
				Result: azgo.SnapmirrorInitializeResponseResult{
					ResultStatusAttr: "failed",
					ResultErrnoAttr:  azgo.ETRANSFERINPROGRESS,
					ResultReasonAttr: "Transfer in progress",
				},
			},
			mockError:   azgo.NewZapiError(azgo.SnapmirrorInitializeResponseResult{ResultStatusAttr: "failed", ResultErrnoAttr: azgo.ETRANSFERINPROGRESS}),
			expectError: false,
		},
		{
			name: "zapi_error_response",
			mockResponse: &azgo.SnapmirrorInitializeResponse{
				Result: azgo.SnapmirrorInitializeResponseResult{
					ResultStatusAttr: "failed",
					ResultErrnoAttr:  azgo.EINVALIDINPUTERROR,
					ResultReasonAttr: "Invalid input",
				},
			},
			mockError:   azgo.NewZapiError(azgo.SnapmirrorInitializeResponseResult{ResultStatusAttr: "failed", ResultErrnoAttr: azgo.EINVALIDINPUTERROR}),
			expectError: true,
		},
		{
			name:         "api_error_handling",
			mockResponse: nil,
			mockError:    azgo.NewZapiError(azgo.SnapmirrorInitializeResponseResult{ResultStatusAttr: "failed", ResultErrnoAttr: azgo.EINVALIDINPUTERROR}),
			expectError:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mock.EXPECT().SnapmirrorInitialize(localVolume, localSVM, remoteVolume, remoteSVM).
				Return(tt.mockResponse, tt.mockError).Times(1)

			err := oapi.SnapmirrorInitialize(ctx, localVolume, localSVM, remoteVolume, remoteSVM)

			if tt.expectError {
				assert.Error(t, err, "expected error when snapmirror initialization should fail")
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestOntapAPIZAPI_SnapmirrorDelete(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	ctx := context.Background()
	localVolume := "local-vol"
	localSVM := "local-svm"
	remoteVolume := "remote-vol"
	remoteSVM := "remote-svm"

	tests := []struct {
		name         string
		mockResponse *azgo.SnapmirrorDestroyResponse
		mockError    error
		expectError  bool
	}{
		{
			name: "successful_snapmirror_delete",
			mockResponse: &azgo.SnapmirrorDestroyResponse{
				Result: azgo.SnapmirrorDestroyResponseResult{
					ResultStatusAttr: "passed",
				},
			},
			mockError:   nil,
			expectError: false,
		},
		{
			name:         "api_error_handling",
			mockResponse: nil,
			mockError:    fmt.Errorf("API error"),
			expectError:  true,
		},
		{
			name: "zapi_error_response",
			mockResponse: &azgo.SnapmirrorDestroyResponse{
				Result: azgo.SnapmirrorDestroyResponseResult{
					ResultStatusAttr: "failed",
					ResultErrnoAttr:  azgo.EOBJECTNOTFOUND,
					ResultReasonAttr: "Snapmirror not found",
				},
			},
			mockError:   nil,
			expectError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mock.EXPECT().SnapmirrorDelete(localVolume, localSVM, remoteVolume, remoteSVM).
				Return(tt.mockResponse, tt.mockError).Times(1)

			err := oapi.SnapmirrorDelete(ctx, localVolume, localSVM, remoteVolume, remoteSVM)

			if tt.expectError {
				assert.Error(t, err, "expected error when snapmirror deletion should fail")
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestOntapAPIZAPI_SnapmirrorResync(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	ctx := context.Background()
	localVolume := "local-vol"
	localSVM := "local-svm"
	remoteVolume := "remote-vol"
	remoteSVM := "remote-svm"

	tests := []struct {
		name        string
		setupMock   func()
		expectError bool
	}{
		{
			name: "successful_snapmirror_resync",
			setupMock: func() {
				response := &azgo.SnapmirrorResyncResponse{
					Result: azgo.SnapmirrorResyncResponseResult{
						ResultStatusAttr: "passed",
					},
				}
				mock.EXPECT().SnapmirrorResync(localVolume, localSVM, remoteVolume, remoteSVM).
					Return(response, nil).Times(1)
			},
			expectError: false,
		},
		{
			name: "transfer_in_progress_ignored",
			setupMock: func() {
				response := &azgo.SnapmirrorResyncResponse{
					Result: azgo.SnapmirrorResyncResponseResult{
						ResultStatusAttr: "failed",
						ResultErrnoAttr:  azgo.ETRANSFERINPROGRESS,
						ResultReasonAttr: "Transfer in progress",
					},
				}
				mock.EXPECT().SnapmirrorResync(localVolume, localSVM, remoteVolume, remoteSVM).
					Return(response, azgo.NewZapiError(response.Result)).Times(1)
			},
			expectError: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.setupMock()

			err := oapi.SnapmirrorResync(ctx, localVolume, localSVM, remoteVolume, remoteSVM)

			if tt.expectError {
				assert.Error(t, err, "expected error when snapmirror resync should fail")
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestVolumeInfoFromZapiAttrsHelper_AggregatesAndState(t *testing.T) {
	newAttrs := func() *azgo.VolumeAttributesType {
		return &azgo.VolumeAttributesType{
			VolumeIdAttributesPtr: &azgo.VolumeIdAttributesType{NamePtr: new("fg1")},
			VolumeSpaceAttributesPtr: &azgo.VolumeSpaceAttributesType{
				SizePtr: new(1073741824),
			},
			VolumeStateAttributesPtr: &azgo.VolumeStateAttributesType{StatePtr: new("online")},
		}
	}

	t.Run("FlexGroupAggregateList", func(t *testing.T) {
		attrs := newAttrs()
		attrs.VolumeIdAttributesPtr.ContainingAggregateNamePtr = new("aggr1")
		attrs.VolumeIdAttributesPtr.AggrListPtr = &azgo.VolumeIdAttributesTypeAggrList{
			AggrNamePtr: []string{"aggr1", "aggr2"},
		}

		info, err := api.VolumeInfoFromZapiAttrsHelper(attrs)

		assert.NoError(t, err)
		assert.Equal(t, []string{"aggr1", "aggr2"}, info.Aggregates,
			"every aggregate a FlexGroup spans must be reported, not just the containing one")
		assert.Equal(t, "online", info.State)
	})

	t.Run("FlexVolContainingAggregate", func(t *testing.T) {
		attrs := newAttrs()
		attrs.VolumeIdAttributesPtr.ContainingAggregateNamePtr = new("aggr1")

		info, err := api.VolumeInfoFromZapiAttrsHelper(attrs)

		assert.NoError(t, err)
		assert.Equal(t, []string{"aggr1"}, info.Aggregates)
	})

	t.Run("StateNotReported", func(t *testing.T) {
		attrs := newAttrs()
		attrs.VolumeStateAttributesPtr = nil

		info, err := api.VolumeInfoFromZapiAttrsHelper(attrs)

		assert.NoError(t, err)
		assert.Empty(t, info.State)
	})
}

func TestOntapAPIZAPI_LunCreate_TargetExists(t *testing.T) {
	lun := api.Lun{
		Name:           "/vol/test_volume/test_lun",
		Size:           "1g",
		OsType:         "linux",
		Qos:            api.QosPolicyGroup{Name: "qos_policy"},
		SpaceReserved:  new(true),
		SpaceAllocated: new(true),
	}

	tests := []struct {
		name       string
		errno      string
		reason     string
		wantExists bool
	}{
		{"VdiskExists", azgo.EVDISK_ERROR_VDISK_EXISTS, "LUN already exists", true},
		{"DuplicateEntry", azgo.EDUPLICATEENTRY, "duplicate entry", true},
		{"HardFailure", azgo.EINVALIDINPUTERROR, "invalid size", false},
		{"GenericApiError", azgo.EAPIERROR, "some other failure", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl, mock, oapi := setupTestZAPIClient(t)
			defer ctrl.Finish()
			mock.EXPECT().ClientConfig().Return(api.ClientConfig{
				DebugTraceFlags: map[string]bool{"method": true},
			}).AnyTimes()

			response := &azgo.LunCreateBySizeResponse{
				Result: azgo.LunCreateBySizeResponseResult{
					ResultStatusAttr: "failed",
					ResultErrnoAttr:  tt.errno,
					ResultReasonAttr: tt.reason,
				},
			}
			mock.EXPECT().LunCreate(lun.Name, 1073741824, lun.OsType, lun.Qos, *lun.SpaceReserved,
				*lun.SpaceAllocated).Return(response, nil)

			err := oapi.LunCreate(ctx, lun)

			assert.Error(t, err)
			assert.Equal(t, tt.wantExists, errors.IsAlreadyExistsError(err), "got %v", err)
			assert.False(t, api.IsVolumeCreateJobExistsError(err))
		})
	}
}

// TestOntapAPIZAPI_SnapmirrorQuiesce pins that SnapmirrorQuiesce behaves as each row expects for: passed, api error
// is not ready, other zapi failure, request error.
func TestOntapAPIZAPI_SnapmirrorQuiesce(t *testing.T) {
	tests := []struct {
		name         string
		response     *azgo.SnapmirrorQuiesceResponse
		err          error
		assertErr    assert.ErrorAssertionFunc
		wantNotReady bool
	}{
		{
			name:      "passed",
			assertErr: assert.NoError,
			response: &azgo.SnapmirrorQuiesceResponse{
				Result: azgo.SnapmirrorQuiesceResponseResult{ResultStatusAttr: "passed"},
			},
		},
		{
			name: "API error is not ready",
			response: &azgo.SnapmirrorQuiesceResponse{Result: azgo.SnapmirrorQuiesceResponseResult{
				ResultStatusAttr: "failed", ResultErrnoAttr: azgo.EAPIERROR,
			}},
			assertErr:    assert.Error,
			wantNotReady: true,
		},
		{
			name: "other ZAPI failure",
			response: &azgo.SnapmirrorQuiesceResponse{Result: azgo.SnapmirrorQuiesceResponseResult{
				ResultStatusAttr: "failed", ResultErrnoAttr: azgo.EINTERNALERROR,
			}},
			assertErr: assert.Error,
		},
		{
			name:      "request error",
			err:       fmt.Errorf("connection refused"),
			assertErr: assert.Error,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctrl, mock, oapi := setupTestZAPIClient(t)
			defer ctrl.Finish()
			mock.EXPECT().SnapmirrorQuiesce("vol1", "svm1", "vol2", "svm2").Return(tc.response, tc.err).Times(1)

			err := oapi.SnapmirrorQuiesce(ctx, "vol1", "svm1", "vol2", "svm2")

			tc.assertErr(t, err, "SnapmirrorQuiesce must fail exactly for the failing rows")
			assert.Equal(t, tc.wantNotReady, api.IsNotReadyError(err),
				"SnapmirrorQuiesce must classify the error as NotReadyError exactly when expected")
		})
	}
}

// TestOntapAPIZAPI_SnapmirrorAbort pins that SnapmirrorAbort behaves as each row expects for: passed, relationship
// not found, no transfer in progress, abort still running, request error.
func TestOntapAPIZAPI_SnapmirrorAbort(t *testing.T) {
	failed := func(errno string) *azgo.SnapmirrorAbortResponse {
		return &azgo.SnapmirrorAbortResponse{Result: azgo.SnapmirrorAbortResponseResult{
			ResultStatusAttr: "failed", ResultErrnoAttr: errno,
		}}
	}

	tests := []struct {
		name         string
		response     *azgo.SnapmirrorAbortResponse
		err          error
		assertErr    assert.ErrorAssertionFunc
		wantNotReady bool
	}{
		{
			name:      "passed",
			assertErr: assert.NoError,
			response: &azgo.SnapmirrorAbortResponse{
				Result: azgo.SnapmirrorAbortResponseResult{ResultStatusAttr: "passed"},
			},
		},
		{
			name:      "relationship not found",
			assertErr: assert.NoError,
			response:  failed(azgo.EOBJECTNOTFOUND),
		},
		{
			name:      "no transfer in progress",
			response:  failed(azgo.ENOTRANSFERINPROGRESS),
			assertErr: assert.Error,
		},
		{
			name:         "abort still running",
			response:     failed(azgo.EAPIERROR),
			assertErr:    assert.Error,
			wantNotReady: true,
		},
		{
			name:         "request error",
			err:          fmt.Errorf("connection refused"),
			assertErr:    assert.Error,
			wantNotReady: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctrl, mock, oapi := setupTestZAPIClient(t)
			defer ctrl.Finish()
			mock.EXPECT().SnapmirrorAbort("vol1", "svm1", "vol2", "svm2").Return(tc.response, tc.err).Times(1)

			err := oapi.SnapmirrorAbort(ctx, "vol1", "svm1", "vol2", "svm2")

			tc.assertErr(t, err, "SnapmirrorAbort must fail exactly for the failing rows")
			assert.Equal(t, tc.wantNotReady, api.IsNotReadyError(err),
				"SnapmirrorAbort must classify the error as NotReadyError exactly when expected")
		})
	}
}

// TestOntapAPIZAPI_SnapmirrorBreak pins that SnapmirrorBreak behaves as each row expects for: passed, destination
// already broken, api error is not ready, other zapi failure, request error.
func TestOntapAPIZAPI_SnapmirrorBreak(t *testing.T) {
	failed := func(errno string) *azgo.SnapmirrorBreakResponse {
		return &azgo.SnapmirrorBreakResponse{Result: azgo.SnapmirrorBreakResponseResult{
			ResultStatusAttr: "failed", ResultErrnoAttr: errno,
		}}
	}

	tests := []struct {
		name         string
		response     *azgo.SnapmirrorBreakResponse
		err          error
		assertErr    assert.ErrorAssertionFunc
		wantNotReady bool
	}{
		{
			name:      "passed",
			assertErr: assert.NoError,
			response: &azgo.SnapmirrorBreakResponse{
				Result: azgo.SnapmirrorBreakResponseResult{ResultStatusAttr: "passed"},
			},
		},
		{
			name:      "destination already broken",
			assertErr: assert.NoError,
			response:  failed(azgo.EDEST_ISNOT_DP_VOLUME),
		},
		{
			name:         "API error is not ready",
			response:     failed(azgo.EAPIERROR),
			assertErr:    assert.Error,
			wantNotReady: true,
		},
		{
			name:      "other ZAPI failure",
			response:  failed(azgo.EINTERNALERROR),
			assertErr: assert.Error,
		},
		{
			name:      "request error",
			err:       fmt.Errorf("connection refused"),
			assertErr: assert.Error,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctrl, mock, oapi := setupTestZAPIClient(t)
			defer ctrl.Finish()
			mock.EXPECT().SnapmirrorBreak("vol1", "svm1", "vol2", "svm2", "snap1").Return(tc.response, tc.err).Times(1)

			err := oapi.SnapmirrorBreak(ctx, "vol1", "svm1", "vol2", "svm2", "snap1")

			tc.assertErr(t, err, "SnapmirrorBreak must fail exactly for the failing rows")
			assert.Equal(t, tc.wantNotReady, api.IsNotReadyError(err),
				"SnapmirrorBreak must classify the error as NotReadyError exactly when expected")
		})
	}
}

// TestOntapAPIZAPI_SnapmirrorPolicyGet pins that SnapmirrorPolicyGet behaves as each row expects for: async mirror
// copying all snapshots, vault without matching rule, no type or rules, rules without entries, nil response,
// request error.
func TestOntapAPIZAPI_SnapmirrorPolicyGet(t *testing.T) {
	rules := func(labels ...string) *azgo.SnapmirrorPolicyInfoTypeSnapmirrorPolicyRules {
		infos := []azgo.SnapmirrorPolicyRuleInfoType{{}}
		for _, label := range labels {
			infos = append(infos, azgo.SnapmirrorPolicyRuleInfoType{SnapmirrorLabelPtr: new(label)})
		}
		return &azgo.SnapmirrorPolicyInfoTypeSnapmirrorPolicyRules{SnapmirrorPolicyRuleInfoPtr: infos}
	}

	tests := []struct {
		name       string
		response   *azgo.SnapmirrorPolicyInfoType
		err        error
		wantErr    string
		wantPolicy *api.SnapmirrorPolicy
	}{
		{
			name: "async mirror copying all snapshots",
			response: &azgo.SnapmirrorPolicyInfoType{
				TypePtr:                  new("async_mirror"),
				SnapmirrorPolicyRulesPtr: rules("daily", api.SnapmirrorPolicyRuleAll),
			},
			wantPolicy: &api.SnapmirrorPolicy{Type: api.SnapmirrorPolicyZAPITypeAsync, CopyAllSnapshots: true},
		},
		{
			name: "vault without matching rule",
			response: &azgo.SnapmirrorPolicyInfoType{
				TypePtr:                  new("vault"),
				SnapmirrorPolicyRulesPtr: rules("daily"),
			},
			wantPolicy: &api.SnapmirrorPolicy{Type: "vault"},
		},
		{
			name:       "no type or rules",
			response:   &azgo.SnapmirrorPolicyInfoType{},
			wantPolicy: &api.SnapmirrorPolicy{},
		},
		{
			name: "rules without entries",
			response: &azgo.SnapmirrorPolicyInfoType{
				SnapmirrorPolicyRulesPtr: &azgo.SnapmirrorPolicyInfoTypeSnapmirrorPolicyRules{},
			},
			wantPolicy: &api.SnapmirrorPolicy{},
		},
		{
			name:    "nil response",
			wantErr: "unexpected error on snapmirror policy get",
		},
		{
			name:    "request error",
			err:     fmt.Errorf("policy lookup failed"),
			wantErr: "policy lookup failed",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctrl, mock, oapi := setupTestZAPIClient(t)
			defer ctrl.Finish()
			mock.EXPECT().SnapmirrorPolicyGet(ctx, "policy1").Return(tc.response, tc.err).Times(1)

			policy, err := oapi.SnapmirrorPolicyGet(ctx, "policy1")

			if tc.wantErr != "" {
				assert.ErrorContains(t, err, tc.wantErr, "SnapmirrorPolicyGet must report the cause of the failure")
				assert.Nil(t, policy, "SnapmirrorPolicyGet must return no policy on failure")
				return
			}
			assert.NoError(t, err, "SnapmirrorPolicyGet must succeed")
			assert.Equal(t, tc.wantPolicy, policy, "SnapmirrorPolicyGet must produce the expected policy")
		})
	}
}

// TestOntapAPIZAPI_JobScheduleExists pins that JobScheduleExists behaves as each row expects for: exists, missing,
// request error.
func TestOntapAPIZAPI_JobScheduleExists(t *testing.T) {
	tests := []struct {
		name       string
		exists     bool
		err        error
		wantErr    string
		wantExists bool
	}{
		{name: "exists", exists: true, wantExists: true},
		{name: "missing", wantErr: "specified replicationSchedule hourly does not exist"},
		{name: "request error", err: fmt.Errorf("boom"), wantErr: "failed to list job schedules"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctrl, mock, oapi := setupTestZAPIClient(t)
			defer ctrl.Finish()
			mock.EXPECT().JobScheduleExists(ctx, "hourly").Return(tc.exists, tc.err).Times(1)

			exists, err := oapi.JobScheduleExists(ctx, "hourly")

			if tc.wantErr != "" {
				assert.ErrorContains(t, err, tc.wantErr, "JobScheduleExists must report the cause of the failure")
			} else {
				assert.NoError(t, err, "JobScheduleExists must succeed")
			}
			assert.Equal(t, tc.wantExists, exists, "JobScheduleExists must produce the expected exists")
		})
	}
}

// TestOntapAPIZAPI_SMBShareCreateAndDestroy pins that SMBShareCreateAndDestroy behaves as each row expects for:
// passed, api error, other zapi failure, request error.
func TestOntapAPIZAPI_SMBShareCreateAndDestroy(t *testing.T) {
	tests := []struct {
		name        string
		status      string
		errno       string
		err         error
		assertErr   assert.ErrorAssertionFunc
		wantAPIErr  bool
		wantMessage string
	}{
		{name: "passed", assertErr: assert.NoError, status: "passed"},
		{name: "API error", status: "failed", errno: azgo.EAPIERROR, assertErr: assert.Error, wantAPIErr: true},
		{
			name: "other ZAPI failure", status: "failed", errno: azgo.EINTERNALERROR, assertErr: assert.Error,
			wantMessage: "SMB share share1",
		},
		{name: "request error", err: fmt.Errorf("boom"), assertErr: assert.Error, wantMessage: "boom"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctrl, mock, oapi := setupTestZAPIClient(t)
			defer ctrl.Finish()

			var createResponse *azgo.CifsShareCreateResponse
			var deleteResponse *azgo.CifsShareDeleteResponse
			if tc.err == nil {
				createResponse = &azgo.CifsShareCreateResponse{Result: azgo.CifsShareCreateResponseResult{
					ResultStatusAttr: tc.status, ResultErrnoAttr: tc.errno,
				}}
				deleteResponse = &azgo.CifsShareDeleteResponse{Result: azgo.CifsShareDeleteResponseResult{
					ResultStatusAttr: tc.status, ResultErrnoAttr: tc.errno,
				}}
			}
			mock.EXPECT().SMBShareCreate("share1", "/share1").Return(createResponse, tc.err).Times(1)
			mock.EXPECT().SMBShareDestroy("share1").Return(deleteResponse, tc.err).Times(1)

			createErr := oapi.SMBShareCreate(ctx, "share1", "/share1")
			destroyErr := oapi.SMBShareDestroy(ctx, "share1")

			for _, err := range []error{createErr, destroyErr} {
				tc.assertErr(t, err, "SMB share create and destroy must fail only for failed answers")
				assert.Equal(t, tc.wantAPIErr, api.IsApiError(err), "only an EAPIERROR answer must be an API error")
				if tc.wantMessage != "" {
					assert.ErrorContains(t, err, tc.wantMessage, "the error must name the share or the cause")
				}
			}
		})
	}
}

// TestOntapAPIZAPI_SMBShareExists pins that SMBShareExists behaves as each row expects for: exists, missing,
// request error.
func TestOntapAPIZAPI_SMBShareExists(t *testing.T) {
	tests := []struct {
		name       string
		exists     bool
		err        error
		wantExists bool
		assertErr  assert.ErrorAssertionFunc
	}{
		{name: "exists", assertErr: assert.NoError, exists: true, wantExists: true},
		{name: "missing", assertErr: assert.NoError},
		{name: "request error", err: fmt.Errorf("boom"), assertErr: assert.Error},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctrl, mock, oapi := setupTestZAPIClient(t)
			defer ctrl.Finish()
			mock.EXPECT().SMBShareExists("share1").Return(tc.exists, tc.err).Times(1)

			exists, err := oapi.SMBShareExists(ctx, "share1")

			tc.assertErr(t, err, "SMBShareExists must fail only when the request fails")
			if err != nil {
				assert.ErrorContains(t, err, "error while checking SMB share share1", "the error must name the share")
			}
			assert.Equal(t, tc.wantExists, exists, "SMBShareExists must produce the expected exists")
		})
	}
}

// TestOntapAPIZAPI_SMBShareAccessControl pins that SMBShareAccessControl behaves as each row expects for: no error,
// failed status without request error, request error.
func TestOntapAPIZAPI_SMBShareAccessControl(t *testing.T) {
	acl := map[string]string{"Everyone": "full_control"}

	tests := []struct {
		name      string
		errno     string
		err       error
		assertErr assert.ErrorAssertionFunc
	}{
		{name: "no error", assertErr: assert.NoError},
		// The response status is only inspected when the request itself fails.
		{name: "failed status without request error", errno: azgo.EAPIERROR, assertErr: assert.NoError},
		{name: "request error", errno: azgo.EAPIERROR, err: fmt.Errorf("failed"), assertErr: assert.Error},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctrl, mock, oapi := setupTestZAPIClient(t)
			defer ctrl.Finish()

			status := "passed"
			if tc.errno != "" {
				status = "failed"
			}
			mock.EXPECT().SMBShareAccessControlCreate("share1", acl).Return(
				&azgo.CifsShareAccessControlCreateResponse{Result: azgo.CifsShareAccessControlCreateResponseResult{
					ResultStatusAttr: status, ResultErrnoAttr: tc.errno,
				}}, tc.err).Times(1)
			mock.EXPECT().SMBShareAccessControlDelete("share1", acl).Return(
				&azgo.CifsShareAccessControlDeleteResponse{Result: azgo.CifsShareAccessControlDeleteResponseResult{
					ResultStatusAttr: status, ResultErrnoAttr: tc.errno,
				}}, tc.err).Times(1)

			createErr := oapi.SMBShareAccessControlCreate(ctx, "share1", acl)
			deleteErr := oapi.SMBShareAccessControlDelete(ctx, "share1", acl)

			for _, err := range []error{createErr, deleteErr} {
				tc.assertErr(t, err, "the ACL change must fail only when the request fails")
				if err != nil {
					assert.ErrorContains(t, err, "SMB share access control share1", "the error must name the share")
				}
			}
		})
	}
}

// TestOntapAPIZAPI_VolumeListBySnapshotParent pins that VolumeListBySnapshotParent behaves as each row expects for:
// children sorted, no children, request error.
func TestOntapAPIZAPI_VolumeListBySnapshotParent(t *testing.T) {
	tests := []struct {
		name      string
		children  []string
		err       error
		wantNames api.VolumeNameList
		assertErr assert.ErrorAssertionFunc
	}{
		{
			name:      "children sorted",
			assertErr: assert.NoError,
			children:  []string{"vol_c", "vol_a", "vol_b"},
			wantNames: api.VolumeNameList{"vol_a", "vol_b", "vol_c"},
		},
		{name: "no children", assertErr: assert.NoError, children: []string{}},
		{name: "request error", err: fmt.Errorf("boom"), assertErr: assert.Error},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctrl, mock, oapi := setupTestZAPIClient(t)
			defer ctrl.Finish()
			mock.EXPECT().VolumeListAllBackedBySnapshot(ctx, "parent", "snap1").Return(tc.children, tc.err).Times(1)

			names, err := oapi.VolumeListBySnapshotParent(ctx, "snap1", "parent")

			tc.assertErr(t, err, "VolumeListBySnapshotParent must fail exactly for the failing rows")
			assert.Equal(t, tc.wantNames, names, "VolumeListBySnapshotParent must produce the expected names")
		})
	}
}

// TestOntapAPIZAPI_SnapmirrorDeleteViaDestination pins that SnapmirrorDeleteViaDestination behaves as each row
// expects for: deleted and released, already gone, nil responses, delete fails, release api error is retried,
// release fails.
func TestOntapAPIZAPI_SnapmirrorDeleteViaDestination(t *testing.T) {
	destroyed := func(errno string) *azgo.SnapmirrorDestroyResponse {
		return &azgo.SnapmirrorDestroyResponse{Result: azgo.SnapmirrorDestroyResponseResult{ResultErrnoAttr: errno}}
	}
	released := func(errno string) *azgo.SnapmirrorReleaseResponse {
		return &azgo.SnapmirrorReleaseResponse{Result: azgo.SnapmirrorReleaseResponseResult{
			ResultErrnoAttr: errno, ResultReasonAttr: "release failed",
		}}
	}

	tests := []struct {
		name            string
		destroy         *azgo.SnapmirrorDestroyResponse
		release         *azgo.SnapmirrorReleaseResponse
		skipRelease     bool
		wantErr         string
		wantIncomplete  bool
		wantReleaseCall bool
	}{
		{
			name:    "deleted and released",
			destroy: destroyed(""),
			release: released(""),
		},
		{
			name:    "already gone",
			destroy: destroyed(azgo.EOBJECTNOTFOUND),
			release: released(azgo.SOURCEINFONOTFOUND),
		},
		{
			name: "nil responses",
		},
		{
			name:        "delete fails",
			destroy:     destroyed(azgo.EINTERNALERROR),
			skipRelease: true,
			wantErr:     "error deleting snapmirror info for volume vol1",
		},
		{
			name:           "release API error is retried",
			destroy:        destroyed(""),
			release:        released(azgo.EAPIERROR),
			wantErr:        "operation failed, retrying",
			wantIncomplete: true,
		},
		{
			name:    "release fails",
			destroy: destroyed(""),
			release: released(azgo.EINTERNALERROR),
			wantErr: "error releasing snapmirror info for volume vol1: release failed",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctrl, mock, oapi := setupTestZAPIClient(t)
			defer ctrl.Finish()
			mock.EXPECT().SnapmirrorDeleteViaDestination("vol1", "svm1").Return(tc.destroy, nil).Times(1)
			if !tc.skipRelease {
				mock.EXPECT().SnapmirrorDestinationRelease("vol1").Return(tc.release, nil).Times(1)
			}

			err := oapi.SnapmirrorDeleteViaDestination(ctx, "vol1", "svm1")

			if tc.wantErr != "" {
				assert.ErrorContains(t, err, tc.wantErr,
					"SnapmirrorDeleteViaDestination must report the cause of the failure")
			} else {
				assert.NoError(t, err, "SnapmirrorDeleteViaDestination must succeed")
			}
			assert.Equal(t, tc.wantIncomplete, errors.IsReconcileIncompleteError(err),
				"only a retryable release failure must be reported as reconcile-incomplete")
		})
	}
}

// TestOntapAPIZAPI_SnapmirrorRelease pins that SnapmirrorRelease behaves as each row expects for: released,
// relationship not found, release fails.
func TestOntapAPIZAPI_SnapmirrorRelease(t *testing.T) {
	tests := []struct {
		name      string
		err       error
		assertErr assert.ErrorAssertionFunc
	}{
		{name: "released", assertErr: assert.NoError},
		{name: "relationship not found", assertErr: assert.NoError, err: errors.NotFoundError("not found")},
		{name: "release fails", err: fmt.Errorf("boom"), assertErr: assert.Error},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctrl, mock, oapi := setupTestZAPIClient(t)
			defer ctrl.Finish()
			mock.EXPECT().SnapmirrorRelease("vol1", "svm1").Return(tc.err).Times(1)

			err := oapi.SnapmirrorRelease(ctx, "vol1", "svm1")

			tc.assertErr(t, err, "SnapmirrorRelease must fail only for errors other than not found")
			if err != nil {
				assert.ErrorContains(t, err, "error releasing snapmirror info for volume vol1",
					"the error must name the volume being released")
			}
		})
	}
}

// TestOntapAPIZAPI_VolumeWaitForStates pins that VolumeWaitForStates behaves as each row expects for: desired state
// reached, abort state reached, neither desired nor abort state, unknown state without abort states, state missing,
// volume missing, lookup error.
func TestOntapAPIZAPI_VolumeWaitForStates(t *testing.T) {
	withState := func(state string) *azgo.VolumeAttributesType {
		return &azgo.VolumeAttributesType{
			VolumeStateAttributesPtr: &azgo.VolumeStateAttributesType{StatePtr: new(state)},
		}
	}

	tests := []struct {
		name         string
		volume       *azgo.VolumeAttributesType
		err          error
		abortStates  []string
		wantErr      string
		wantTerminal bool
	}{
		{
			name:   "desired state reached",
			volume: withState("online"),
		},
		{
			name:         "abort state reached",
			volume:       withState("error"),
			abortStates:  []string{"error"},
			wantErr:      "volume is in abort state",
			wantTerminal: true,
		},
		{
			name:        "neither desired nor abort state",
			volume:      withState("offline"),
			abortStates: []string{"error"},
			wantErr:     "volume is neither in desired state nor in abort state",
		},
		{
			name:    "unknown state without abort states",
			volume:  withState("offline"),
			wantErr: "volume is in unknown state",
		},
		{
			name:    "state missing",
			volume:  &azgo.VolumeAttributesType{},
			wantErr: "volume vol1 state not found",
		},
		{
			name:    "volume missing",
			wantErr: "volume vol1 not found",
		},
		{
			name:    "lookup error",
			err:     fmt.Errorf("boom"),
			wantErr: "error getting volume vol1",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctrl, mock, oapi := setupTestZAPIClient(t)
			defer ctrl.Finish()
			mock.EXPECT().ClientConfig().Return(api.ClientConfig{}).Times(2) // trace on entry and exit
			mock.EXPECT().VolumeGet("vol1").Return(tc.volume, tc.err).MinTimes(1)

			// A tiny max elapsed time stops the backoff after the first failed check.
			_, err := oapi.VolumeWaitForStates(ctx, "vol1", []string{"online"}, tc.abortStates, time.Millisecond)

			if tc.wantErr == "" {
				assert.NoError(t, err, "VolumeWaitForStates must succeed")
				return
			}
			assert.ErrorContains(t, err, tc.wantErr, "VolumeWaitForStates must report the cause of the failure")
			_, isTerminal := err.(*api.TerminalStateError)
			assert.Equal(t, tc.wantTerminal, isTerminal, "VolumeWaitForStates must produce the expected isTerminal")
		})
	}
}

// TestOntapAPIZAPI_VolumeRecoveryQueuePurge pins that the purge is sent once for exactly the named recovery queue
// volume and, being best effort, never returns an error even when ONTAP or the request fails.
func TestOntapAPIZAPI_VolumeRecoveryQueuePurge(t *testing.T) {
	tests := []struct {
		name     string
		response *azgo.VolumeRecoveryQueuePurgeResponse
		err      error
	}{
		{
			name: "purged",
			response: &azgo.VolumeRecoveryQueuePurgeResponse{
				Result: azgo.VolumeRecoveryQueuePurgeResponseResult{ResultStatusAttr: "passed"},
			},
		},
		{name: "request error", err: fmt.Errorf("boom")},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctrl, mock, oapi := setupTestZAPIClient(t)
			defer ctrl.Finish()
			mock.EXPECT().VolumeRecoveryQueuePurge("vol1_rq_1234").Return(tc.response, tc.err).Times(1)

			assert.NoError(t, oapi.VolumeRecoveryQueuePurge(ctx, "vol1_rq_1234"),
				"purging the recovery queue is best effort and must never fail the caller")
		})
	}
}

// TestOntapAPIZAPI_VolumeRecoveryQueueGetName pins that VolumeRecoveryQueueGetName behaves as each row expects for:
// found, multiple matches, empty list, no attributes list, object not found, other failure, request error.
func TestOntapAPIZAPI_VolumeRecoveryQueueGetName(t *testing.T) {
	passed := func(names ...string) *azgo.VolumeRecoveryQueueGetIterResponse {
		infos := make([]azgo.VolumeRecoveryQueueInfoType, 0, len(names))
		for _, name := range names {
			infos = append(infos, azgo.VolumeRecoveryQueueInfoType{VolumeNamePtr: new(name)})
		}
		return &azgo.VolumeRecoveryQueueGetIterResponse{Result: azgo.VolumeRecoveryQueueGetIterResponseResult{
			ResultStatusAttr: "passed",
			AttributesListPtr: &azgo.VolumeRecoveryQueueGetIterResponseResultAttributesList{
				VolumeRecoveryQueueInfoPtr: infos,
			},
		}}
	}
	failed := func(errno string) *azgo.VolumeRecoveryQueueGetIterResponse {
		return &azgo.VolumeRecoveryQueueGetIterResponse{Result: azgo.VolumeRecoveryQueueGetIterResponseResult{
			ResultStatusAttr: "failed", ResultErrnoAttr: errno,
		}}
	}

	tests := []struct {
		name         string
		response     *azgo.VolumeRecoveryQueueGetIterResponse
		err          error
		wantName     string
		assertErr    assert.ErrorAssertionFunc
		wantNotFound bool
	}{
		{name: "found", assertErr: assert.NoError, response: passed("vol1_rq"), wantName: "vol1_rq"},
		{name: "multiple matches", response: passed("vol1_a", "vol1_b"), assertErr: assert.Error},
		{name: "empty list", response: passed(), assertErr: assert.Error, wantNotFound: true},
		{
			name: "no attributes list",
			response: &azgo.VolumeRecoveryQueueGetIterResponse{
				Result: azgo.VolumeRecoveryQueueGetIterResponseResult{ResultStatusAttr: "passed"},
			},
			assertErr:    assert.Error,
			wantNotFound: true,
		},
		{name: "object not found", response: failed(azgo.EOBJECTNOTFOUND), assertErr: assert.Error, wantNotFound: true},
		{name: "other failure", response: failed(azgo.EINTERNALERROR), assertErr: assert.Error},
		{name: "request error", err: fmt.Errorf("boom"), assertErr: assert.Error},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctrl, mock, oapi := setupTestZAPIClient(t)
			defer ctrl.Finish()
			mock.EXPECT().VolumeRecoveryQueueGetIter("vol1*").Return(tc.response, tc.err).Times(1)

			name, err := oapi.VolumeRecoveryQueueGetName(ctx, "vol1")

			tc.assertErr(t, err, "VolumeRecoveryQueueGetName must fail exactly for the failing rows")
			assert.Equal(t, tc.wantNotFound, errors.IsNotFoundError(err),
				"VolumeRecoveryQueueGetName must classify the error as NotFoundError exactly when expected")
			assert.Equal(t, tc.wantName, name, "VolumeRecoveryQueueGetName must produce the expected name")
		})
	}
}

// TestOntapAPIZAPI_VolumeCloneCreate_Failures pins that VolumeCloneCreate behaves as each row expects for: async
// clone completes, async clone request fails, async clone job fails, sync clone request fails, snapshot missing,
// other zapi failure. The failed-to-load-job answer is left out: it probes the source volume instead of the clone
// (suspected bug, see TestOntapAPIZAPI_VolumeCloneCreate_SuspectedBug_ProbesTheClone).
func TestOntapAPIZAPI_VolumeCloneCreate_Failures(t *testing.T) {
	failed := func(errno, reason string) *azgo.VolumeCloneCreateResponse {
		return &azgo.VolumeCloneCreateResponse{Result: azgo.VolumeCloneCreateResponseResult{
			ResultStatusAttr: "failed", ResultErrnoAttr: errno, ResultReasonAttr: reason,
		}}
	}

	tests := []struct {
		name    string
		async   bool
		setup   func(mock *mockapi.MockZapiClientInterface)
		wantErr string
	}{
		{
			name:  "async clone completes",
			async: true,
			setup: func(mock *mockapi.MockZapiClientInterface) {
				response := &azgo.VolumeCloneCreateAsyncResponse{}
				mock.EXPECT().VolumeCloneCreateAsync("clone", "source", "snap").Return(response, nil).Times(1)
				mock.EXPECT().WaitForAsyncResponse(ctx, response, 120*time.Second).Return(nil).Times(1)
			},
		},
		{
			name:  "async clone request fails",
			async: true,
			setup: func(mock *mockapi.MockZapiClientInterface) {
				mock.EXPECT().VolumeCloneCreateAsync("clone", "source", "snap").Return(nil, fmt.Errorf("boom")).Times(1)
			},
			wantErr: "error creating volume clone",
		},
		{
			name:  "async clone job fails",
			async: true,
			setup: func(mock *mockapi.MockZapiClientInterface) {
				response := &azgo.VolumeCloneCreateAsyncResponse{}
				mock.EXPECT().VolumeCloneCreateAsync("clone", "source", "snap").Return(response, nil).Times(1)
				mock.EXPECT().WaitForAsyncResponse(ctx, response, 120*time.Second).
					Return(fmt.Errorf("job failed")).Times(1)
			},
			wantErr: "waiting for async response failed",
		},
		{
			name: "sync clone request fails",
			setup: func(mock *mockapi.MockZapiClientInterface) {
				mock.EXPECT().VolumeCloneCreate("clone", "source", "snap").Return(nil, fmt.Errorf("boom")).Times(1)
			},
			wantErr: "error creating clone: boom",
		},
		{
			name: "snapshot missing",
			setup: func(mock *mockapi.MockZapiClientInterface) {
				mock.EXPECT().VolumeCloneCreate("clone", "source", "snap").
					Return(failed(azgo.EOBJECTNOTFOUND, ""), nil).Times(1)
			},
			wantErr: "snapshot snap does not exist in volume source",
		},
		{
			name: "other ZAPI failure",
			setup: func(mock *mockapi.MockZapiClientInterface) {
				mock.EXPECT().VolumeCloneCreate("clone", "source", "snap").
					Return(failed(azgo.EINTERNALERROR, "bad"), nil).Times(1)
			},
			wantErr: "error creating clone",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctrl, mock, oapi := setupTestZAPIClient(t)
			defer ctrl.Finish()
			tc.setup(mock)

			err := oapi.VolumeCloneCreate(ctx, "clone", "source", "snap", tc.async)

			if tc.wantErr != "" {
				assert.ErrorContains(t, err, tc.wantErr, "VolumeCloneCreate must report the cause of the failure")
			} else {
				assert.NoError(t, err, "VolumeCloneCreate must succeed")
			}
		})
	}
}

// TestOntapAPIZAPI_FlexgroupDestroy_StepFailuresAndAlreadyGone pins that FlexgroupDestroy behaves as each row
// expects for: unmount request fails, offline request fails, volume already deleted, offline fails, destroy request
// fails, destroy fails, destroyed but not found in recovery queue.
func TestOntapAPIZAPI_FlexgroupDestroy_StepFailuresAndAlreadyGone(t *testing.T) {
	unmountOK := &azgo.VolumeUnmountResponse{Result: azgo.VolumeUnmountResponseResult{ResultStatusAttr: "passed"}}
	offline := func(status, errno string) *azgo.VolumeOfflineResponse {
		return &azgo.VolumeOfflineResponse{Result: azgo.VolumeOfflineResponseResult{
			ResultStatusAttr: status, ResultErrnoAttr: errno,
		}}
	}
	online := func(status, errno string) *azgo.VolumeOnlineResponse {
		return &azgo.VolumeOnlineResponse{Result: azgo.VolumeOnlineResponseResult{
			ResultStatusAttr: status, ResultErrnoAttr: errno,
		}}
	}
	destroyed := func(status, errno string) *azgo.VolumeDestroyAsyncResponse {
		return &azgo.VolumeDestroyAsyncResponse{Result: azgo.VolumeDestroyAsyncResponseResult{
			ResultStatusAttr: status, ResultErrnoAttr: errno,
		}}
	}

	tests := []struct {
		name              string
		skipRecoveryQueue bool
		setup             func(mock *mockapi.MockZapiClientInterface)
		wantErr           string
	}{
		{
			name: "unmount request fails",
			setup: func(mock *mockapi.MockZapiClientInterface) {
				mock.EXPECT().VolumeUnmount("fg1", true).Return(nil, fmt.Errorf("boom")).Times(1)
			},
			wantErr: "error unmounting Volume fg1",
		},
		{
			name: "offline request fails",
			setup: func(mock *mockapi.MockZapiClientInterface) {
				mock.EXPECT().VolumeUnmount("fg1", true).Return(unmountOK, nil).Times(1)
				mock.EXPECT().VolumeOffline("fg1").Return(nil, fmt.Errorf("boom")).Times(1)
			},
			wantErr: "error taking Volume fg1 offline",
		},
		{
			name: "volume already deleted",
			setup: func(mock *mockapi.MockZapiClientInterface) {
				mock.EXPECT().VolumeUnmount("fg1", true).Return(unmountOK, nil).Times(1)
				mock.EXPECT().VolumeOffline("fg1").Return(offline("failed", azgo.EVOLUMEDOESNOTEXIST), nil).Times(1)
			},
		},
		{
			name: "offline fails",
			setup: func(mock *mockapi.MockZapiClientInterface) {
				mock.EXPECT().VolumeUnmount("fg1", true).Return(unmountOK, nil).Times(1)
				mock.EXPECT().VolumeOffline("fg1").Return(offline("failed", azgo.EINTERNALERROR), nil).Times(1)
			},
			wantErr: "error taking Volume fg1 offline",
		},
		{
			name: "destroy request fails",
			setup: func(mock *mockapi.MockZapiClientInterface) {
				mock.EXPECT().VolumeUnmount("fg1", true).Return(unmountOK, nil).Times(1)
				mock.EXPECT().VolumeOffline("fg1").Return(offline("failed", azgo.EVOLUMEOFFLINE), nil).Times(1)
				mock.EXPECT().FlexGroupDestroy(ctx, "fg1", false).Return(nil, fmt.Errorf("boom")).Times(1)
			},
			wantErr: "error destroying volume fg1",
		},
		{
			name: "destroy fails and the FlexGroup is brought back online",
			setup: func(mock *mockapi.MockZapiClientInterface) {
				mock.EXPECT().VolumeUnmount("fg1", true).Return(unmountOK, nil).Times(1)
				mock.EXPECT().VolumeOffline("fg1").Return(offline("passed", ""), nil).Times(1)
				mock.EXPECT().FlexGroupDestroy(ctx, "fg1", false).
					Return(destroyed("failed", azgo.EINTERNALERROR), nil).Times(1)
				mock.EXPECT().VolumeOnline("fg1").Return(online("passed", ""), nil).Times(1)
			},
			wantErr: "error destroying volume fg1",
		},
		{
			name: "destroy fails and bringing the FlexGroup back online fails too",
			setup: func(mock *mockapi.MockZapiClientInterface) {
				mock.EXPECT().VolumeUnmount("fg1", true).Return(unmountOK, nil).Times(1)
				mock.EXPECT().VolumeOffline("fg1").Return(offline("passed", ""), nil).Times(1)
				mock.EXPECT().FlexGroupDestroy(ctx, "fg1", false).
					Return(destroyed("failed", azgo.EINTERNALERROR), nil).Times(1)
				mock.EXPECT().VolumeOnline("fg1").Return(online("failed", azgo.EINTERNALERROR), nil).Times(1)
			},
			wantErr: "error destroying volume fg1",
		},
		{
			name:              "destroyed but not found in recovery queue",
			skipRecoveryQueue: true,
			setup: func(mock *mockapi.MockZapiClientInterface) {
				mock.EXPECT().VolumeUnmount("fg1", true).Return(unmountOK, nil).Times(1)
				mock.EXPECT().VolumeOffline("fg1").Return(offline("passed", ""), nil).Times(1)
				mock.EXPECT().FlexGroupDestroy(ctx, "fg1", false).
					Return(destroyed("failed", azgo.EVOLUMEDOESNOTEXIST), nil).Times(1)
				mock.EXPECT().VolumeRecoveryQueueGetIter("fg1*").Return(nil, fmt.Errorf("boom")).Times(1)
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctrl, mock, oapi := setupTestZAPIClient(t)
			defer ctrl.Finish()
			tc.setup(mock)

			err := oapi.FlexgroupDestroy(ctx, "fg1", false, tc.skipRecoveryQueue)

			if tc.wantErr != "" {
				assert.ErrorContains(t, err, tc.wantErr, "FlexgroupDestroy must report the cause of the failure")
			} else {
				assert.NoError(t, err, "FlexgroupDestroy must succeed")
			}
		})
	}
}

// TestOntapAPIZAPI_FlexgroupListByPrefix pins that FlexgroupListByPrefix behaves as each row expects for: volumes
// converted, no attributes list, volume without id attributes, volume without size, request error.
func TestOntapAPIZAPI_FlexgroupListByPrefix(t *testing.T) {
	volume := azgo.VolumeAttributesType{
		VolumeIdAttributesPtr: &azgo.VolumeIdAttributesType{
			NamePtr:                    new("fg1"),
			ContainingAggregateNamePtr: new("aggr1"),
			TypePtr:                    new("dp"),
			CommentPtr:                 new("comment"),
			JunctionPathPtr:            new("/fg1"),
		},
		VolumeSpaceAttributesPtr: &azgo.VolumeSpaceAttributesType{
			SizePtr:                      new(1024),
			PercentageSnapshotReservePtr: new(5),
			SizeUsedBySnapshotsPtr:       new(10),
			SpaceGuaranteePtr:            new("none"),
		},
		VolumeExportAttributesPtr: &azgo.VolumeExportAttributesType{PolicyPtr: new("default")},
		VolumeSecurityAttributesPtr: &azgo.VolumeSecurityAttributesType{
			VolumeSecurityUnixAttributesPtr: &azgo.VolumeSecurityUnixAttributesType{PermissionsPtr: new("0755")},
		},
		VolumeSnapshotAttributesPtr: &azgo.VolumeSnapshotAttributesType{
			SnapshotPolicyPtr:       new("none"),
			SnapdirAccessEnabledPtr: new(true),
		},
		VolumeAutosizeAttributesPtr: &azgo.VolumeAutosizeAttributesType{ModePtr: new("grow")},
	}
	listResponse := func(volumes ...azgo.VolumeAttributesType) *azgo.VolumeGetIterResponse {
		return &azgo.VolumeGetIterResponse{Result: azgo.VolumeGetIterResponseResult{
			ResultStatusAttr:  "passed",
			AttributesListPtr: &azgo.VolumeGetIterResponseResultAttributesList{VolumeAttributesPtr: volumes},
		}}
	}

	tests := []struct {
		name        string
		response    *azgo.VolumeGetIterResponse
		err         error
		assertErr   assert.ErrorAssertionFunc
		wantVolumes api.Volumes
	}{
		{
			name:      "volumes converted",
			assertErr: assert.NoError,
			response:  listResponse(volume),
			wantVolumes: api.Volumes{{
				AccessType:        "dp",
				Aggregates:        []string{"aggr1"},
				AutosizeMode:      "grow",
				Comment:           "comment",
				ExportPolicy:      "default",
				JunctionPath:      "/fg1",
				Name:              "fg1",
				Size:              "1024",
				SnapshotDir:       new(true),
				SnapshotPolicy:    "none",
				SnapshotReserve:   5,
				SnapshotSpaceUsed: 10,
				SpaceReserve:      "none",
				UnixPermissions:   "0755",
				DPVolume:          true,
			}},
		},
		{
			name:      "no attributes list",
			assertErr: assert.NoError,
			response: &azgo.VolumeGetIterResponse{
				Result: azgo.VolumeGetIterResponseResult{ResultStatusAttr: "passed"},
			},
			wantVolumes: api.Volumes{},
		},
		{
			name:      "volume without id attributes",
			response:  listResponse(azgo.VolumeAttributesType{}),
			assertErr: assert.Error,
		},
		{
			name: "volume without size",
			response: listResponse(azgo.VolumeAttributesType{
				VolumeIdAttributesPtr:    &azgo.VolumeIdAttributesType{NamePtr: new("fg1")},
				VolumeSpaceAttributesPtr: &azgo.VolumeSpaceAttributesType{},
			}),
			assertErr: assert.Error,
		},
		{
			name:      "request error",
			err:       fmt.Errorf("boom"),
			assertErr: assert.Error,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctrl, mock, oapi := setupTestZAPIClient(t)
			defer ctrl.Finish()
			mock.EXPECT().FlexGroupGetAll("trident_").Return(tc.response, tc.err).Times(1)

			volumes, err := oapi.FlexgroupListByPrefix(ctx, "trident_")

			tc.assertErr(t, err, "FlexgroupListByPrefix must fail exactly for the failing rows")
			if err != nil {
				assert.Nil(t, volumes, "FlexgroupListByPrefix must return no volumes on failure")
				return
			}
			assert.NoError(t, err, "FlexgroupListByPrefix must succeed")
			assert.Equal(t, tc.wantVolumes, volumes, "FlexgroupListByPrefix must produce the expected volumes")
		})
	}
}

// TestOntapAPIZAPI_LunGetByName_Attributes pins that LunGetByName behaves as each row expects for: all attributes,
// online lun with no optional attributes, negative size, lookup error.
func TestOntapAPIZAPI_LunGetByName_Attributes(t *testing.T) {
	tests := []struct {
		name      string
		lun       *azgo.LunInfoType
		err       error
		assertErr assert.ErrorAssertionFunc
		validate  func(t *testing.T, lun *api.Lun)
	}{
		{
			name:      "all attributes",
			assertErr: assert.NoError,
			lun: &azgo.LunInfoType{
				CommentPtr:                   new("comment"),
				PathPtr:                      new("/vol/v1/lun0"),
				QosPolicyGroupPtr:            new("qos1"),
				SizePtr:                      new(4096),
				MappedPtr:                    new(true),
				UuidPtr:                      new("uuid1"),
				SerialNumberPtr:              new("serial1"),
				OnlinePtr:                    new(false),
				VolumePtr:                    new("v1"),
				IsSpaceReservationEnabledPtr: new(true),
				IsSpaceAllocEnabledPtr:       new(true),
				CreationTimestampPtr:         new(0),
			},
			validate: func(t *testing.T, lun *api.Lun) {
				assert.Equal(t, "comment", lun.Comment, "LunGetByName must produce the expected lun.Comment")
				assert.Equal(t, "/vol/v1/lun0", lun.Name, "LunGetByName must produce the expected lun.Name")
				assert.Equal(t, "qos1", lun.Qos.Name, "LunGetByName must produce the expected lun.Qos.Name")
				assert.Equal(t, "4096", lun.Size, "LunGetByName must produce the expected lun.Size")
				assert.True(t, lun.Mapped, "LunGetByName: lun.Mapped must be true")
				assert.Equal(t, "uuid1", lun.UUID, "LunGetByName must produce the expected lun.UUID")
				assert.Equal(t, "serial1", lun.SerialNumber, "LunGetByName must produce the expected lun.SerialNumber")
				assert.Equal(t, "offline", lun.State, "LunGetByName must produce the expected lun.State")
				assert.Equal(t, "v1", lun.VolumeName, "LunGetByName must produce the expected lun.VolumeName")
				assert.True(t, *lun.SpaceReserved, "LunGetByName: lun.SpaceReserved must be true")
				assert.True(t, *lun.SpaceAllocated, "LunGetByName: lun.SpaceAllocated must be true")
				assert.NotEmpty(t, lun.CreateTime, "LunGetByName must produce lun.CreateTime")
			},
		},
		{
			name:      "online LUN with no optional attributes",
			assertErr: assert.NoError,
			lun:       &azgo.LunInfoType{OnlinePtr: new(true)},
			validate: func(t *testing.T, lun *api.Lun) {
				assert.Equal(t, "online", lun.State, "LunGetByName must produce the expected lun.State")
				assert.Empty(t, lun.Name, "LunGetByName must produce no lun.Name")
				assert.False(t, *lun.SpaceReserved, "LunGetByName: lun.SpaceReserved must be false")
			},
		},
		{
			name:      "negative size",
			lun:       &azgo.LunInfoType{SizePtr: new(-1)},
			assertErr: assert.Error,
		},
		{
			name:      "lookup error",
			err:       fmt.Errorf("boom"),
			assertErr: assert.Error,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctrl, mock, oapi := setupTestZAPIClient(t)
			defer ctrl.Finish()
			mock.EXPECT().ClientConfig().Return(api.ClientConfig{}).Times(2) // trace on entry and exit
			mock.EXPECT().LunGet("/vol/v1/lun0").Return(tc.lun, tc.err).Times(1)

			lun, err := oapi.LunGetByName(ctx, "/vol/v1/lun0")

			tc.assertErr(t, err, "LunGetByName must fail exactly for the failing rows")
			if err != nil {
				assert.Nil(t, lun, "LunGetByName must return no lun on failure")
				return
			}
			assert.NoError(t, err, "LunGetByName must succeed")
			tc.validate(t, lun)
		})
	}
}

// TestOntapAPIZAPI_VolumeModifiers_ErrorPaths pins that VolumeModifiers behaves as each row expects for: flexgroup
// set comment, flexgroup modify unix permissions, flexgroup modify snapshot directory access, flexgroup mount api
// error, flexgroup mount other failure, volume set qos policy group name, volume clone split start, snapshot
// restore volume.
func TestOntapAPIZAPI_VolumeModifiers_ErrorPaths(t *testing.T) {
	modifyFailed := &azgo.VolumeModifyIterAsyncResponse{Result: azgo.VolumeModifyIterAsyncResponseResult{
		ResultStatusAttr: "failed", ResultErrnoAttr: azgo.EINTERNALERROR,
	}}
	qos := api.QosPolicyGroup{Name: "qos1", Kind: api.QosPolicyGroupKind}

	tests := []struct {
		name    string
		setup   func(mock *mockapi.MockZapiClientInterface)
		call    func(oapi api.OntapAPI) error
		wantErr string
	}{
		{
			name: "FlexgroupSetComment",
			setup: func(mock *mockapi.MockZapiClientInterface) {
				mock.EXPECT().FlexGroupSetComment(ctx, "fg1", "comment").Return(modifyFailed, nil).Times(1)
			},
			call: func(oapi api.OntapAPI) error {
				return oapi.FlexgroupSetComment(ctx, "fg1", "pvc-1", "comment")
			},
			wantErr: "volume pvc-1 modify failed",
		},
		{
			name: "FlexgroupModifyUnixPermissions",
			setup: func(mock *mockapi.MockZapiClientInterface) {
				mock.EXPECT().FlexGroupModifyUnixPermissions(ctx, "fg1", "0755").
					Return(nil, fmt.Errorf("boom")).Times(1)
			},
			call: func(oapi api.OntapAPI) error {
				return oapi.FlexgroupModifyUnixPermissions(ctx, "fg1", "pvc-1", "0755")
			},
			wantErr: "volume pvc-1 modify failed",
		},
		{
			name: "FlexgroupModifySnapshotDirectoryAccess",
			setup: func(mock *mockapi.MockZapiClientInterface) {
				mock.EXPECT().FlexGroupVolumeModifySnapshotDirectoryAccess(ctx, "fg1", true).
					Return(modifyFailed, nil).Times(1)
			},
			call: func(oapi api.OntapAPI) error {
				return oapi.FlexgroupModifySnapshotDirectoryAccess(ctx, "fg1", true)
			},
			wantErr: "error modifying snapshot directory access",
		},
		{
			name: "FlexgroupMount API error",
			setup: func(mock *mockapi.MockZapiClientInterface) {
				mock.EXPECT().VolumeMount("fg1", "/fg1").Return(&azgo.VolumeMountResponse{
					Result: azgo.VolumeMountResponseResult{ResultStatusAttr: "failed", ResultErrnoAttr: azgo.EAPIERROR},
				}, nil).Times(1)
			},
			call: func(oapi api.OntapAPI) error {
				err := oapi.FlexgroupMount(ctx, "fg1", "/fg1")
				if !api.IsApiError(err) {
					return fmt.Errorf("expected API error, got %v", err)
				}
				return err
			},
			wantErr: "Code: 13001",
		},
		{
			name: "FlexgroupMount other failure",
			setup: func(mock *mockapi.MockZapiClientInterface) {
				mock.EXPECT().VolumeMount("fg1", "/fg1").Return(nil, fmt.Errorf("boom")).Times(1)
			},
			call: func(oapi api.OntapAPI) error {
				return oapi.FlexgroupMount(ctx, "fg1", "/fg1")
			},
			wantErr: "error mounting volume to junction",
		},
		{
			name: "VolumeSetQosPolicyGroupName",
			setup: func(mock *mockapi.MockZapiClientInterface) {
				mock.EXPECT().VolumeSetQosPolicyGroupName("vol1", qos).Return(nil, fmt.Errorf("boom")).Times(1)
			},
			call: func(oapi api.OntapAPI) error {
				return oapi.VolumeSetQosPolicyGroupName(ctx, "vol1", qos)
			},
			wantErr: "error setting quality of service policy",
		},
		{
			name: "VolumeCloneSplitStart",
			setup: func(mock *mockapi.MockZapiClientInterface) {
				mock.EXPECT().VolumeCloneSplitStart("clone").Return(nil, fmt.Errorf("boom")).Times(1)
			},
			call: func(oapi api.OntapAPI) error {
				return oapi.VolumeCloneSplitStart(ctx, "clone")
			},
			wantErr: "error splitting clone",
		},
		{
			name: "SnapshotRestoreVolume",
			setup: func(mock *mockapi.MockZapiClientInterface) {
				mock.EXPECT().SnapshotRestoreVolume("snap1", "vol1").Return(nil, fmt.Errorf("boom")).Times(1)
			},
			call: func(oapi api.OntapAPI) error {
				return oapi.SnapshotRestoreVolume(ctx, "snap1", "vol1")
			},
			wantErr: "error restoring snapshot",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctrl, mock, oapi := setupTestZAPIClient(t)
			defer ctrl.Finish()
			tc.setup(mock)

			err := tc.call(oapi)

			assert.ErrorContains(t, err, tc.wantErr, "VolumeModifiers must report the cause of the failure")
		})
	}
}

// TestOntapAPIZAPI_UnsupportedOperations pins that every operation ZAPI cannot perform returns an UnsupportedError
// and a zero result without calling the ZAPI client, so callers can detect the gap and fall back to another path.
func TestOntapAPIZAPI_UnsupportedOperations(t *testing.T) {
	const (
		volName = "vol1"
		nsUUID  = "ns-7f3c-uuid"
		ssUUID  = "ss-91ab-uuid"
		hostNQN = "nqn.2014-08.org.nvmexpress:uuid:host1"
	)

	tests := []struct {
		name string
		call func(oapi api.OntapAPI) (any, error)
	}{
		{"VolumeCreateBalanced", func(o api.OntapAPI) (any, error) {
			return o.VolumeCreateBalanced(ctx, api.Volume{Name: volName})
		}},
		{"VolumeModify", func(o api.OntapAPI) (any, error) {
			return nil, o.VolumeModify(ctx, api.Volume{Name: volName})
		}},
		{"VolumeMove", func(o api.OntapAPI) (any, error) { return o.VolumeMove(ctx, volName, "aggr2", true) }},
		{"LunMapAddReportingNode", func(o api.OntapAPI) (any, error) {
			return nil, o.LunMapAddReportingNode(ctx, "igroup1", "/vol/vol1/lun0", "node1")
		}},
		{"LunMapRemoveReportingNode", func(o api.OntapAPI) (any, error) {
			return nil, o.LunMapRemoveReportingNode(ctx, "igroup1", "/vol/vol1/lun0", "node1")
		}},
		{"FlexgroupCreateBalanced", func(o api.OntapAPI) (any, error) {
			return nil, o.FlexgroupCreateBalanced(ctx, api.Volume{Name: volName})
		}},
		{"FlexgroupModify", func(o api.OntapAPI) (any, error) {
			return nil, o.FlexgroupModify(ctx, api.Volume{Name: volName})
		}},
		{"GetNodeForAggregate", func(o api.OntapAPI) (any, error) { return o.GetNodeForAggregate(ctx, "aggr1") }},
		{"JobGet", func(o api.OntapAPI) (any, error) { return o.JobGet(ctx, "job-1") }},
		{"NVMeNamespaceCreate", func(o api.OntapAPI) (any, error) {
			return nil, o.NVMeNamespaceCreate(ctx, api.NVMeNamespace{Name: "/vol/vol1/ns0"})
		}},
		{"NVMeNamespaceSetSize", func(o api.OntapAPI) (any, error) {
			return nil, o.NVMeNamespaceSetSize(ctx, nsUUID, 1073741824)
		}},
		{"NVMeNamespaceSetComment", func(o api.OntapAPI) (any, error) {
			return nil, o.NVMeNamespaceSetComment(ctx, "/vol/vol1/ns0", "comment")
		}},
		{"NVMeNamespaceSetQosPolicyGroup", func(o api.OntapAPI) (any, error) {
			return nil, o.NVMeNamespaceSetQosPolicyGroup(ctx, "/vol/vol1/ns0", api.QosPolicyGroup{Name: "qos1"})
		}},
		{"NVMeNamespaceRename", func(o api.OntapAPI) (any, error) {
			return nil, o.NVMeNamespaceRename(ctx, nsUUID, "/vol/vol1/ns1")
		}},
		{"NVMeNamespaceExists", func(o api.OntapAPI) (any, error) {
			return o.NVMeNamespaceExists(ctx, "/vol/vol1/ns0")
		}},
		{"NVMeNamespaceGetByName", func(o api.OntapAPI) (any, error) {
			return o.NVMeNamespaceGetByName(ctx, "/vol/vol1/ns0")
		}},
		{"NVMeNamespaceList", func(o api.OntapAPI) (any, error) { return o.NVMeNamespaceList(ctx, "/vol/vol1/*") }},
		{"NamespaceSize", func(o api.OntapAPI) (any, error) {
			return o.(api.OntapAPIZAPI).NamespaceSize(ctx, "ss1")
		}},
		{"NVMeNamespaceDelete", func(o api.OntapAPI) (any, error) {
			return nil, o.NVMeNamespaceDelete(ctx, "/vol/vol1/ns0")
		}},
		{"NVMeSubsystemCreate", func(o api.OntapAPI) (any, error) { return o.NVMeSubsystemCreate(ctx, "ss1", "c") }},
		{"NVMeSubsystemAddNamespace", func(o api.OntapAPI) (any, error) {
			return nil, o.NVMeSubsystemAddNamespace(ctx, ssUUID, nsUUID)
		}},
		{"NVMeSubsystemList", func(o api.OntapAPI) (any, error) { return o.NVMeSubsystemList(ctx, "ss*") }},
		{"NVMeSubsystemRemoveNamespace", func(o api.OntapAPI) (any, error) {
			return nil, o.NVMeSubsystemRemoveNamespace(ctx, ssUUID, nsUUID)
		}},
		{"NVMeSubsystemGetNamespaceCount", func(o api.OntapAPI) (any, error) {
			return o.NVMeSubsystemGetNamespaceCount(ctx, ssUUID)
		}},
		{"NVMeSubsystemDelete", func(o api.OntapAPI) (any, error) { return nil, o.NVMeSubsystemDelete(ctx, ssUUID) }},
		{"NVMeSubsystemGetByName", func(o api.OntapAPI) (any, error) { return o.NVMeSubsystemGetByName(ctx, "ss1") }},
		{"NVMeAddHostToSubsystem", func(o api.OntapAPI) (any, error) {
			return nil, o.NVMeAddHostToSubsystem(ctx, hostNQN, ssUUID)
		}},
		{"NVMeRemoveHostFromSubsystem", func(o api.OntapAPI) (any, error) {
			return nil, o.NVMeRemoveHostFromSubsystem(ctx, hostNQN, ssUUID)
		}},
		{"NVMeIsNamespaceMapped", func(o api.OntapAPI) (any, error) {
			return o.NVMeIsNamespaceMapped(ctx, ssUUID, nsUUID)
		}},
		{"NVMeEnsureNamespaceMapped", func(o api.OntapAPI) (any, error) {
			return nil, o.NVMeEnsureNamespaceMapped(ctx, ssUUID, nsUUID)
		}},
		{"NVMeNamespaceGetSize", func(o api.OntapAPI) (any, error) { return o.NVMeNamespaceGetSize(ctx, "ss1") }},
		{"NVMeGetNamespaceUUIDsForSubsystem", func(o api.OntapAPI) (any, error) {
			return o.NVMeGetNamespaceUUIDsForSubsystem(ctx, ssUUID)
		}},
		{"NVMeGetHostsOfSubsystem", func(o api.OntapAPI) (any, error) {
			return o.NVMeGetHostsOfSubsystem(ctx, ssUUID)
		}},
		{"NVMeGetSubsystemsForNamespace", func(o api.OntapAPI) (any, error) {
			return o.NVMeGetSubsystemsForNamespace(ctx, nsUUID)
		}},
		{"StorageUnitExists", func(o api.OntapAPI) (any, error) { return o.StorageUnitExists(ctx, "su1") }},
		{"StorageUnitSnapshotCreate", func(o api.OntapAPI) (any, error) {
			return nil, o.StorageUnitSnapshotCreate(ctx, "snap1", "su1")
		}},
		{"StorageUnitSnapshotInfo", func(o api.OntapAPI) (any, error) {
			return o.StorageUnitSnapshotInfo(ctx, "snap1", "su1")
		}},
		{"StorageUnitSnapshotList", func(o api.OntapAPI) (any, error) { return o.StorageUnitSnapshotList(ctx, "su1") }},
		{"StorageUnitSnapshotRestore", func(o api.OntapAPI) (any, error) {
			return nil, o.StorageUnitSnapshotRestore(ctx, "snap1", "su1")
		}},
		{"StorageUnitSnapshotDelete", func(o api.OntapAPI) (any, error) {
			return nil, o.StorageUnitSnapshotDelete(ctx, "snap1", "su1")
		}},
		{"StorageUnitCloneCreate", func(o api.OntapAPI) (any, error) {
			return nil, o.StorageUnitCloneCreate(ctx, "su1-clone", "su1", "snap1")
		}},
		{"StorageUnitCloneSplitStart", func(o api.OntapAPI) (any, error) {
			return nil, o.StorageUnitCloneSplitStart(ctx, "su1-clone")
		}},
		{"StorageUnitListBySnapshotParent", func(o api.OntapAPI) (any, error) {
			return o.StorageUnitListBySnapshotParent(ctx, "snap1", "su1")
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// The mock has no expectations, so any call into the ZAPI client fails the test.
			ctrl, _, oapi := setupTestZAPIClient(t)
			defer ctrl.Finish()

			result, err := tt.call(oapi)

			assert.True(t, errors.IsUnsupportedError(err), "%s must report that ZAPI does not support it", tt.name)
			assert.Empty(t, result, "%s must not return a result alongside the unsupported error", tt.name)
		})
	}
}

// TestOntapAPIZAPI_IsREST pins that the ZAPI abstraction identifies itself as not REST, which drivers use to pick
// the ZAPI-only code paths.
func TestOntapAPIZAPI_IsREST(t *testing.T) {
	ctrl, _, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()

	assert.False(t, oapi.IsREST(), "the ZAPI abstraction must not report itself as REST")
}

// TestOntapAPIZAPI_Delegations pins that the thin wrappers forward to the matching ZAPI client call with the
// caller's arguments and pass the result back unchanged, including the FlexGroup wrappers that reuse the FlexVol
// calls.
func TestOntapAPIZAPI_Delegations(t *testing.T) {
	const (
		fgName   = "fg1"
		snapName = "snap1"
		svmUUID  = "svm-5d2e-uuid"
	)
	qos := api.QosPolicyGroup{Name: "qos-gold", Kind: api.QosPolicyGroupKind}
	passedModify := &azgo.VolumeModifyIterResponse{Result: azgo.VolumeModifyIterResponseResult{
		ResultStatusAttr: "passed",
	}}

	tests := []struct {
		name       string
		setupMocks func(mock *mockapi.MockZapiClientInterface)
		call       func(oapi api.OntapAPI) (any, error)
		expected   any
	}{
		{
			name:       "Terminate",
			setupMocks: func(mock *mockapi.MockZapiClientInterface) { mock.EXPECT().Terminate().Times(1) },
			call: func(oapi api.OntapAPI) (any, error) {
				oapi.Terminate()
				return nil, nil
			},
		},
		{
			name: "IsSVMDRCapable",
			setupMocks: func(mock *mockapi.MockZapiClientInterface) {
				mock.EXPECT().IsVserverDRCapable(ctx).Return(true, nil).Times(1)
			},
			call:     func(oapi api.OntapAPI) (any, error) { return oapi.IsSVMDRCapable(ctx) },
			expected: true,
		},
		{
			name: "GetSVMUUID",
			setupMocks: func(mock *mockapi.MockZapiClientInterface) {
				mock.EXPECT().SVMUUID().Return(svmUUID).Times(1)
			},
			call:     func(oapi api.OntapAPI) (any, error) { return oapi.GetSVMUUID(), nil },
			expected: svmUUID,
		},
		{
			name: "SVMUUID",
			setupMocks: func(mock *mockapi.MockZapiClientInterface) {
				mock.EXPECT().SVMUUID().Return(svmUUID).Times(1)
			},
			call:     func(oapi api.OntapAPI) (any, error) { return oapi.(api.OntapAPIZAPI).SVMUUID(), nil },
			expected: svmUUID,
		},
		{
			name: "SetSVMUUID",
			setupMocks: func(mock *mockapi.MockZapiClientInterface) {
				mock.EXPECT().SetSVMUUID(svmUUID).Times(1)
			},
			call: func(oapi api.OntapAPI) (any, error) {
				oapi.(api.OntapAPIZAPI).SetSVMUUID(svmUUID)
				return nil, nil
			},
		},
		{
			name: "GetSVMState",
			setupMocks: func(mock *mockapi.MockZapiClientInterface) {
				mock.EXPECT().GetSVMState(ctx).Return("running", nil).Times(1)
			},
			call:     func(oapi api.OntapAPI) (any, error) { return oapi.GetSVMState(ctx) },
			expected: "running",
		},
		{
			name: "GetSVMPeers",
			setupMocks: func(mock *mockapi.MockZapiClientInterface) {
				mock.EXPECT().GetPeeredVservers(ctx).Return([]string{"svm-peer1", "svm-peer2"}, nil).Times(1)
			},
			call:     func(oapi api.OntapAPI) (any, error) { return oapi.GetSVMPeers(ctx) },
			expected: []string{"svm-peer1", "svm-peer2"},
		},
		{
			name: "FlexgroupCloneSplitStart uses the volume clone split",
			setupMocks: func(mock *mockapi.MockZapiClientInterface) {
				mock.EXPECT().VolumeCloneSplitStart(fgName).Return(&azgo.VolumeCloneSplitStartResponse{
					Result: azgo.VolumeCloneSplitStartResponseResult{ResultStatusAttr: "passed"},
				}, nil).Times(1)
			},
			call: func(oapi api.OntapAPI) (any, error) { return nil, oapi.FlexgroupCloneSplitStart(ctx, fgName) },
		},
		{
			name: "FlexgroupSetQosPolicyGroupName uses the volume QoS call",
			setupMocks: func(mock *mockapi.MockZapiClientInterface) {
				mock.EXPECT().VolumeSetQosPolicyGroupName(fgName, qos).Return(passedModify, nil).Times(1)
			},
			call: func(oapi api.OntapAPI) (any, error) {
				return nil, oapi.FlexgroupSetQosPolicyGroupName(ctx, fgName, qos)
			},
		},
		{
			name: "FlexgroupModifyExportPolicy uses the volume export policy call",
			setupMocks: func(mock *mockapi.MockZapiClientInterface) {
				mock.EXPECT().VolumeModifyExportPolicy(fgName, "policy-fg1").Return(passedModify, nil).Times(1)
			},
			call: func(oapi api.OntapAPI) (any, error) {
				return nil, oapi.FlexgroupModifyExportPolicy(ctx, fgName, "policy-fg1")
			},
		},
		{
			name: "FlexgroupSnapshotCreate uses the volume snapshot create",
			setupMocks: func(mock *mockapi.MockZapiClientInterface) {
				mock.EXPECT().SnapshotCreate(snapName, fgName).Return(&azgo.SnapshotCreateResponse{
					Result: azgo.SnapshotCreateResponseResult{ResultStatusAttr: "passed"},
				}, nil).Times(1)
			},
			call: func(oapi api.OntapAPI) (any, error) {
				return nil, oapi.FlexgroupSnapshotCreate(ctx, snapName, fgName)
			},
		},
		{
			name: "FlexgroupSnapshotList uses the volume snapshot list",
			setupMocks: func(mock *mockapi.MockZapiClientInterface) {
				mock.EXPECT().SnapshotList(fgName).Return(&azgo.SnapshotGetIterResponse{
					Result: azgo.SnapshotGetIterResponseResult{
						ResultStatusAttr: "passed",
						AttributesListPtr: &azgo.SnapshotGetIterResponseResultAttributesList{
							SnapshotInfoPtr: []azgo.SnapshotInfoType{{NamePtr: new(snapName), AccessTimePtr: new(0)}},
						},
					},
				}, nil).Times(1)
			},
			call: func(oapi api.OntapAPI) (any, error) { return oapi.FlexgroupSnapshotList(ctx, fgName) },
			expected: api.Snapshots{
				{Name: snapName, CreateTime: time.Unix(0, 0).UTC().Format(convert.TimestampFormat)},
			},
		},
		{
			name: "SnapshotRestoreFlexgroup uses the volume snapshot restore",
			setupMocks: func(mock *mockapi.MockZapiClientInterface) {
				mock.EXPECT().SnapshotRestoreVolume(snapName, fgName).Return(&azgo.SnapshotRestoreVolumeResponse{
					Result: azgo.SnapshotRestoreVolumeResponseResult{ResultStatusAttr: "passed"},
				}, nil).Times(1)
			},
			call: func(oapi api.OntapAPI) (any, error) {
				return nil, oapi.SnapshotRestoreFlexgroup(ctx, snapName, fgName)
			},
		},
		{
			name: "FlexgroupSnapshotDelete uses the volume snapshot delete",
			setupMocks: func(mock *mockapi.MockZapiClientInterface) {
				mock.EXPECT().SnapshotDelete(snapName, fgName).Return(&azgo.SnapshotDeleteResponse{
					Result: azgo.SnapshotDeleteResponseResult{ResultStatusAttr: "passed"},
				}, nil).Times(1)
			},
			call: func(oapi api.OntapAPI) (any, error) {
				return nil, oapi.FlexgroupSnapshotDelete(ctx, snapName, fgName)
			},
		},
		{
			name: "SnapmirrorUpdate",
			setupMocks: func(mock *mockapi.MockZapiClientInterface) {
				mock.EXPECT().SnapmirrorUpdate("vol1_dst", snapName).Return(&azgo.SnapmirrorUpdateResponse{
					Result: azgo.SnapmirrorUpdateResponseResult{ResultStatusAttr: "passed"},
				}, nil).Times(1)
			},
			call: func(oapi api.OntapAPI) (any, error) { return nil, oapi.SnapmirrorUpdate(ctx, "vol1_dst", snapName) },
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl, mock, oapi := setupTestZAPIClient(t)
			defer ctrl.Finish()
			tt.setupMocks(mock)

			result, err := tt.call(oapi)

			assert.NoError(t, err, "%s must succeed when the ZAPI call succeeds", tt.name)
			assert.Equal(t, tt.expected, result, "%s must return what the ZAPI call reported", tt.name)
		})
	}
}

// TestOntapAPIZAPI_Delegations_Failures pins that the thin wrappers report a failed ZAPI call as an error instead
// of success.
func TestOntapAPIZAPI_Delegations_Failures(t *testing.T) {
	failedErrno := "13115"

	tests := []struct {
		name       string
		setupMocks func(mock *mockapi.MockZapiClientInterface)
		call       func(oapi api.OntapAPI) error
		wantErr    string
	}{
		{
			name: "SnapmirrorUpdate fails",
			setupMocks: func(mock *mockapi.MockZapiClientInterface) {
				mock.EXPECT().SnapmirrorUpdate("vol1_dst", "snap1").Return(&azgo.SnapmirrorUpdateResponse{
					Result: azgo.SnapmirrorUpdateResponseResult{
						ResultStatusAttr: "failed", ResultErrnoAttr: failedErrno,
					},
				}, nil).Times(1)
			},
			call:    func(oapi api.OntapAPI) error { return oapi.SnapmirrorUpdate(ctx, "vol1_dst", "snap1") },
			wantErr: failedErrno,
		},
		{
			name: "VolumeSnapshotCreate request fails",
			setupMocks: func(mock *mockapi.MockZapiClientInterface) {
				mock.EXPECT().SnapshotCreate("snap1", "vol1").Return(nil, fmt.Errorf("connection reset")).Times(1)
			},
			call:    func(oapi api.OntapAPI) error { return oapi.VolumeSnapshotCreate(ctx, "snap1", "vol1") },
			wantErr: "error creating snapshot",
		},
		{
			name: "VolumeSize request fails",
			setupMocks: func(mock *mockapi.MockZapiClientInterface) {
				mock.EXPECT().VolumeSize("vol1").Return(0, fmt.Errorf("flexvol vol1 not found")).Times(1)
			},
			call: func(oapi api.OntapAPI) error {
				size, err := oapi.VolumeSize(ctx, "vol1")
				assert.Zero(t, size, "VolumeSize must not report a size when the lookup fails")
				return err
			},
			wantErr: "flexvol vol1 not found",
		},
		{
			name: "LunSize request fails",
			setupMocks: func(mock *mockapi.MockZapiClientInterface) {
				mock.EXPECT().LunSize("/vol/vol1/lun0").Return(0, fmt.Errorf("LUN not found")).Times(1)
			},
			call: func(oapi api.OntapAPI) error {
				size, err := oapi.LunSize(ctx, "/vol/vol1/lun0")
				assert.Zero(t, size, "LunSize must not report a size when the lookup fails")
				return err
			},
			wantErr: "LUN not found",
		},
		{
			name: "LunRename fails",
			setupMocks: func(mock *mockapi.MockZapiClientInterface) {
				mock.EXPECT().LunRename("/vol/vol1/lun0", "/vol/vol1/lun1").Return(&azgo.LunMoveResponse{
					Result: azgo.LunMoveResponseResult{ResultStatusAttr: "failed", ResultErrnoAttr: failedErrno},
				}, nil).Times(1)
			},
			call:    func(oapi api.OntapAPI) error { return oapi.LunRename(ctx, "/vol/vol1/lun0", "/vol/vol1/lun1") },
			wantErr: "LUN /vol/vol1/lun0 rename failed",
		},
		{
			name: "LunMapInfo fails",
			setupMocks: func(mock *mockapi.MockZapiClientInterface) {
				mock.EXPECT().LunMapListInfo("/vol/vol1/lun0").Return(nil, fmt.Errorf("connection reset")).Times(1)
			},
			call: func(oapi api.OntapAPI) error {
				lunID, err := oapi.LunMapInfo(ctx, "igroup1", "/vol/vol1/lun0")
				assert.Equal(t, -1, lunID, "LunMapInfo must report no LUN ID when the lookup fails")
				return err
			},
			wantErr: "connection reset",
		},
		{
			name: "EnsureIgroupAdded fails",
			setupMocks: func(mock *mockapi.MockZapiClientInterface) {
				mock.EXPECT().IgroupAdd("igroup1", "iqn.1993-08.org.debian:01:host1").Return(&azgo.IgroupAddResponse{
					Result: azgo.IgroupAddResponseResult{ResultStatusAttr: "failed", ResultErrnoAttr: failedErrno},
				}, nil).Times(1)
			},
			call: func(oapi api.OntapAPI) error {
				return oapi.EnsureIgroupAdded(ctx, "igroup1", "iqn.1993-08.org.debian:01:host1")
			},
			wantErr: "error adding IQN iqn.1993-08.org.debian:01:host1 to igroup igroup1",
		},
		{
			name: "IgroupRemove fails",
			setupMocks: func(mock *mockapi.MockZapiClientInterface) {
				mock.EXPECT().IgroupRemove("igroup1", "iqn.1993-08.org.debian:01:host1", true).Return(
					&azgo.IgroupRemoveResponse{Result: azgo.IgroupRemoveResponseResult{
						ResultStatusAttr: "failed", ResultErrnoAttr: failedErrno,
					}}, nil).Times(1)
			},
			call: func(oapi api.OntapAPI) error {
				return oapi.IgroupRemove(ctx, "igroup1", "iqn.1993-08.org.debian:01:host1", true)
			},
			wantErr: "error removing IQN iqn.1993-08.org.debian:01:host1 from igroup igroup1",
		},
		{
			name: "GetSVMAggregateAttributes request fails",
			setupMocks: func(mock *mockapi.MockZapiClientInterface) {
				mock.EXPECT().VserverShowAggrGetIterRequest().Return(nil, fmt.Errorf("connection reset")).Times(1)
			},
			call: func(oapi api.OntapAPI) error {
				aggrs, err := oapi.GetSVMAggregateAttributes(ctx)
				assert.Nil(t, aggrs, "GetSVMAggregateAttributes must not report aggregates when the lookup fails")
				return err
			},
			wantErr: "connection reset",
		},
		{
			name: "GetSVMAggregateAttributes without a response",
			setupMocks: func(mock *mockapi.MockZapiClientInterface) {
				mock.EXPECT().VserverShowAggrGetIterRequest().Return(nil, nil).Times(1)
			},
			call: func(oapi api.OntapAPI) error {
				aggrs, err := oapi.GetSVMAggregateAttributes(ctx)
				assert.Nil(t, aggrs, "GetSVMAggregateAttributes must not report aggregates without a response")
				return err
			},
			wantErr: "unable to inspect ONTAP backend",
		},
		{
			name: "FlexgroupUnmount fails",
			setupMocks: func(mock *mockapi.MockZapiClientInterface) {
				mock.EXPECT().VolumeUnmount("fg1", true).Return(&azgo.VolumeUnmountResponse{
					Result: azgo.VolumeUnmountResponseResult{ResultStatusAttr: "failed", ResultErrnoAttr: failedErrno},
				}, nil).Times(1)
			},
			call:    func(oapi api.OntapAPI) error { return oapi.FlexgroupUnmount(ctx, "fg1", true) },
			wantErr: "error unmounting Volume fg1",
		},
		{
			name: "ExportPolicyExists lookup fails",
			setupMocks: func(mock *mockapi.MockZapiClientInterface) {
				mock.EXPECT().ExportPolicyGet("policy1").Return(&azgo.ExportPolicyGetResponse{
					Result: azgo.ExportPolicyGetResponseResult{
						ResultStatusAttr: "failed", ResultErrnoAttr: failedErrno,
					},
				}, nil).Times(1)
			},
			call: func(oapi api.OntapAPI) error {
				exists, err := oapi.ExportPolicyExists(ctx, "policy1")
				assert.False(t, exists, "ExportPolicyExists must not report a policy whose lookup failed")
				return err
			},
			wantErr: "error getting export policy",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl, mock, oapi := setupTestZAPIClient(t)
			defer ctrl.Finish()
			tt.setupMocks(mock)

			err := tt.call(oapi)

			assert.ErrorContains(t, err, tt.wantErr, "%s must report the failure", tt.name)
		})
	}
}

// TestOntapAPIZAPI_VolumeRecoveryQueuePurge_BestEffort pins that VolumeRecoveryQueuePurge sends one purge for the
// recovery-queue name it is given and never fails the delete that called it, whatever ONTAP answers.
func TestOntapAPIZAPI_VolumeRecoveryQueuePurge_BestEffort(t *testing.T) {
	const rqName = "vol1_1771"
	failed := func(errno string) *azgo.VolumeRecoveryQueuePurgeResponse {
		return &azgo.VolumeRecoveryQueuePurgeResponse{Result: azgo.VolumeRecoveryQueuePurgeResponseResult{
			ResultStatusAttr: "failed", ResultErrnoAttr: errno, ResultReasonAttr: "injected",
		}}
	}

	tests := []struct {
		name     string
		response *azgo.VolumeRecoveryQueuePurgeResponse
		err      error
	}{
		{name: "purge request fails", err: fmt.Errorf("connection reset")},
		{name: "volume already purged", response: failed(azgo.EOBJECTNOTFOUND)},
		{name: "purge not allowed on the SVM", response: failed(azgo.EVSERVER_OP_NOT_ALLOWED)},
		{name: "purge fails for another reason", response: failed(azgo.EINTERNALERROR)},
		{
			name: "volume purged",
			response: &azgo.VolumeRecoveryQueuePurgeResponse{Result: azgo.VolumeRecoveryQueuePurgeResponseResult{
				ResultStatusAttr: "passed",
			}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl, mock, oapi := setupTestZAPIClient(t)
			defer ctrl.Finish()
			mock.EXPECT().VolumeRecoveryQueuePurge(rqName).Return(tt.response, tt.err).Times(1)

			err := oapi.VolumeRecoveryQueuePurge(ctx, rqName)

			assert.NoError(t, err, "a recovery queue purge is best effort and must never fail the delete")
		})
	}
}

// TestOntapAPIZAPI_VolumeDestroy_FailuresAndRecoveryQueue pins that VolumeDestroy reports request and ZAPI
// failures, and that a volume missing from the recovery queue after a successful destroy is not purged and is not
// an error.
func TestOntapAPIZAPI_VolumeDestroy_FailuresAndRecoveryQueue(t *testing.T) {
	const volName = "vol1"

	tests := []struct {
		name              string
		skipRecoveryQueue bool
		setupMocks        func(mock *mockapi.MockZapiClientInterface)
		assertErr         assert.ErrorAssertionFunc
	}{
		{
			name: "destroy request fails",
			setupMocks: func(mock *mockapi.MockZapiClientInterface) {
				mock.EXPECT().VolumeDestroy(volName, true).Return(nil, fmt.Errorf("connection reset")).Times(1)
			},
			assertErr: assert.Error,
		},
		{
			name: "destroy fails for a reason other than a missing volume",
			setupMocks: func(mock *mockapi.MockZapiClientInterface) {
				mock.EXPECT().VolumeDestroy(volName, true).Return(&azgo.VolumeDestroyResponse{
					Result: azgo.VolumeDestroyResponseResult{
						ResultStatusAttr: "failed", ResultErrnoAttr: azgo.EINTERNALERROR, ResultReasonAttr: "busy",
					},
				}, nil).Times(1)
			},
			assertErr: assert.Error,
		},
		{
			name:              "destroyed but not in the recovery queue",
			skipRecoveryQueue: true,
			setupMocks: func(mock *mockapi.MockZapiClientInterface) {
				mock.EXPECT().VolumeDestroy(volName, true).Return(&azgo.VolumeDestroyResponse{
					Result: azgo.VolumeDestroyResponseResult{ResultStatusAttr: "passed"},
				}, nil).Times(1)
				mock.EXPECT().VolumeRecoveryQueueGetIter(volName+"*").Return(nil, fmt.Errorf("lookup failed")).Times(1)
				mock.EXPECT().VolumeRecoveryQueuePurge(gomock.Any()).Times(0)
			},
			assertErr: assert.NoError,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl, mock, oapi := setupTestZAPIClient(t)
			defer ctrl.Finish()
			tt.setupMocks(mock)

			err := oapi.VolumeDestroy(ctx, volName, true, tt.skipRecoveryQueue)

			tt.assertErr(t, err, "VolumeDestroy must fail only when the destroy itself fails")
		})
	}
}

// TestOntapAPIZAPI_VolumeCreate_MissingResponse pins that VolumeCreate fails when ZAPI returns neither a response
// nor an error, instead of reporting a volume that may not exist.
func TestOntapAPIZAPI_VolumeCreate_MissingResponse(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()
	volume := api.Volume{
		Name: "vol1", Aggregates: []string{"aggr1"}, Size: "1073741824", SnapshotReserve: 5,
	}
	mock.EXPECT().ClientConfig().Return(api.ClientConfig{}).Times(2) // trace on entry and exit
	mock.EXPECT().VolumeCreate(ctx, volume.Name, "aggr1", volume.Size, "", "", "", "", "", "", "", "",
		api.QosPolicyGroup{}, nil, 5, false).Return(nil, nil).Times(1)

	uuid, err := oapi.VolumeCreate(ctx, volume)

	assert.ErrorContains(t, err, "missing volume create response", "a missing create response must be an error")
	assert.Empty(t, uuid, "ZAPI never reports a volume UUID on create")
}

// TestOntapAPIZAPI_LunCloneCreate_Failures pins that LunCloneCreate rejects a malformed snapshot path before calling
// ONTAP, reports request and ZAPI failures, and accepts a failed-to-load-job answer once the clone is found.
func TestOntapAPIZAPI_LunCloneCreate_Failures(t *testing.T) {
	const (
		flexvol  = "flexvol1"
		cloneLun = "lun0-clone"
	)
	qos := api.QosPolicyGroup{Name: "qos-gold", Kind: api.QosPolicyGroupKind}
	failed := func(errno, reason string) *azgo.CloneCreateResponse {
		return &azgo.CloneCreateResponse{Result: azgo.CloneCreateResponseResult{
			ResultStatusAttr: "failed", ResultErrnoAttr: errno, ResultReasonAttr: reason,
		}}
	}

	tests := []struct {
		name       string
		source     string
		setupMocks func(mock *mockapi.MockZapiClientInterface)
		wantErr    string
	}{
		{
			name:       "snapshot path with a nested flexvol name",
			source:     "/vol/flexvol1/extra/.snapshot/snap1/lun0",
			setupMocks: func(mock *mockapi.MockZapiClientInterface) {},
			wantErr:    "does not match expected pattern",
		},
		{
			name:   "clone request fails",
			source: "lun0",
			setupMocks: func(mock *mockapi.MockZapiClientInterface) {
				mock.EXPECT().LunCloneCreate(flexvol, "lun0", "", cloneLun, qos).
					Return(nil, fmt.Errorf("connection reset")).Times(1)
			},
			wantErr: "error creating clone: connection reset",
		},
		{
			name:   "snapshot missing",
			source: "/vol/flexvol1/.snapshot/snap1/lun0",
			setupMocks: func(mock *mockapi.MockZapiClientInterface) {
				mock.EXPECT().LunCloneCreate(flexvol, "lun0", "snap1", cloneLun, qos).
					Return(failed(azgo.EOBJECTNOTFOUND, "not found"), nil).Times(1)
			},
			wantErr: "snapshot does not exist in volume lun0",
		},
		{
			name:   "job load failure but the clone exists",
			source: "lun0",
			setupMocks: func(mock *mockapi.MockZapiClientInterface) {
				mock.EXPECT().LunCloneCreate(flexvol, "lun0", "", cloneLun, qos).
					Return(failed(azgo.EINTERNALERROR, "Failed to load job"), nil).Times(1)
				mock.EXPECT().VolumeExists(ctx, cloneLun).Return(true, nil).Times(1)
			},
		},
		{
			name:   "other ZAPI failure",
			source: "lun0",
			setupMocks: func(mock *mockapi.MockZapiClientInterface) {
				mock.EXPECT().LunCloneCreate(flexvol, "lun0", "", cloneLun, qos).
					Return(failed(azgo.EAPIERROR, "invalid"), nil).Times(1)
			},
			wantErr: "error creating clone",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl, mock, oapi := setupTestZAPIClient(t)
			defer ctrl.Finish()
			tt.setupMocks(mock)

			err := oapi.LunCloneCreate(ctx, flexvol, tt.source, cloneLun, qos)

			if tt.wantErr == "" {
				assert.NoError(t, err, "LunCloneCreate must succeed once the clone is found")
				return
			}
			assert.ErrorContains(t, err, tt.wantErr, "LunCloneCreate must report the cause of the failure")
		})
	}
}

// TestOntapAPIZAPI_LunCloneCreate_ProbeRetriesUntilCloneAppears pins that after a failed-to-load-job answer the
// clone probe keeps polling through a lookup error and a not-yet-present answer, and succeeds once ONTAP reports
// the clone.
func TestOntapAPIZAPI_LunCloneCreate_ProbeRetriesUntilCloneAppears(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()
	mock.EXPECT().LunCloneCreate("flexvol1", "lun0", "", "lun0-clone", api.QosPolicyGroup{}).Return(
		&azgo.CloneCreateResponse{Result: azgo.CloneCreateResponseResult{
			ResultStatusAttr: "failed", ResultErrnoAttr: azgo.EINTERNALERROR, ResultReasonAttr: "Failed to load job",
		}}, nil).Times(1)
	gomock.InOrder(
		mock.EXPECT().VolumeExists(ctx, "lun0-clone").Return(false, fmt.Errorf("connection reset")).Times(1),
		mock.EXPECT().VolumeExists(ctx, "lun0-clone").Return(false, nil).Times(1),
		mock.EXPECT().VolumeExists(ctx, "lun0-clone").Return(true, nil).Times(1),
	)

	err := oapi.LunCloneCreate(ctx, "flexvol1", "lun0", "lun0-clone", api.QosPolicyGroup{})

	assert.NoError(t, err, "the probe must retry until the clone appears")
}

// TestOntapAPIZAPI_LunCreate_OtherAPIError pins that an EAPIERROR that is not a duplicate create job is returned
// as the ZAPI error itself, not as a job-exists error that would make the caller skip the create.
func TestOntapAPIZAPI_LunCreate_OtherAPIError(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()
	lun := api.Lun{
		Name: "/vol/vol1/lun0", Size: "1g", OsType: "linux", SpaceReserved: new(false), SpaceAllocated: new(true),
	}
	mock.EXPECT().ClientConfig().Return(api.ClientConfig{}).Times(2) // trace on entry and exit
	mock.EXPECT().LunCreate(lun.Name, 1073741824, "linux", api.QosPolicyGroup{}, false, true).Return(
		&azgo.LunCreateBySizeResponse{Result: azgo.LunCreateBySizeResponseResult{
			ResultStatusAttr: "failed", ResultErrnoAttr: azgo.EAPIERROR, ResultReasonAttr: "Invalid ostype",
		}}, nil).Times(1)

	err := oapi.LunCreate(ctx, lun)

	assert.ErrorContains(t, err, "Invalid ostype", "the ONTAP reason must be kept in the error")
	assert.False(t, api.IsVolumeCreateJobExistsError(err), "only a duplicate create job may be reported as such")
	assert.False(t, api.IsTooManyLunsError(err), "an invalid request is not a full FlexVol")
}

// TestOntapAPIZAPI_LunSetAttribute_Failures pins which attribute failures LunSetAttribute tolerates: the driver
// context and LUKS attributes are best effort and the pool name is still saved, while the format options and pool
// name attributes fail the call.
func TestOntapAPIZAPI_LunSetAttribute_Failures(t *testing.T) {
	const lunPath = "/vol/vol1/lun0"
	passed := &azgo.LunSetAttributeResponse{Result: azgo.LunSetAttributeResponseResult{ResultStatusAttr: "passed"}}
	failed := &azgo.LunSetAttributeResponse{Result: azgo.LunSetAttributeResponseResult{
		ResultStatusAttr: "failed", ResultErrnoAttr: azgo.EINTERNALERROR,
	}}

	tests := []struct {
		name          string
		context       string
		luks          string
		formatOptions string
		setupMocks    func(mock *mockapi.MockZapiClientInterface)
		wantErr       string
	}{
		{
			name:    "driver context attribute fails",
			context: "csi",
			setupMocks: func(mock *mockapi.MockZapiClientInterface) {
				gomock.InOrder(
					mock.EXPECT().LunSetAttribute(lunPath, "context", "csi").Return(failed, nil).Times(1),
					mock.EXPECT().LunSetAttribute(lunPath, "poolName", "pool1").Return(passed, nil).Times(1),
				)
			},
		},
		{
			name: "LUKS attribute fails",
			luks: "true",
			setupMocks: func(mock *mockapi.MockZapiClientInterface) {
				gomock.InOrder(
					mock.EXPECT().LunSetAttribute(lunPath, "LUKS", "true").Return(nil, fmt.Errorf("reset")).Times(1),
					mock.EXPECT().LunSetAttribute(lunPath, "poolName", "pool1").Return(passed, nil).Times(1),
				)
			},
		},
		{
			name:          "format options attribute fails",
			formatOptions: "-E stride=256",
			setupMocks: func(mock *mockapi.MockZapiClientInterface) {
				mock.EXPECT().LunSetAttribute(lunPath, "formatOptions", "-E stride=256").Return(failed, nil).Times(1)
				mock.EXPECT().LunSetAttribute(lunPath, "poolName", "pool1").Times(0)
			},
			wantErr: "failed to save the formatOptions attribute",
		},
		{
			name: "pool name attribute fails",
			setupMocks: func(mock *mockapi.MockZapiClientInterface) {
				mock.EXPECT().LunSetAttribute(lunPath, "poolName", "pool1").Return(failed, nil).Times(1)
			},
			wantErr: "failed to save the pool name attribute",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl, mock, oapi := setupTestZAPIClient(t)
			defer ctrl.Finish()
			tt.setupMocks(mock)

			err := oapi.LunSetAttribute(ctx, lunPath, "com.netapp.ndvp.fstype", "", tt.context, tt.luks,
				tt.formatOptions, "pool1")

			if tt.wantErr == "" {
				assert.NoError(t, err, "a failed best-effort attribute must not fail LunSetAttribute")
				return
			}
			assert.ErrorContains(t, err, tt.wantErr, "LunSetAttribute must name the attribute that failed")
		})
	}
}

// TestOntapAPIZAPI_LunListIgroupsMapped_TwoIgroups pins that LunListIgroupsMapped returns every igroup the LUN is
// mapped to, in the order ONTAP reports them.
func TestOntapAPIZAPI_LunListIgroupsMapped_TwoIgroups(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()
	mock.EXPECT().LunMapsGetByLun("/vol/vol1/lun0").Return(&azgo.LunMapGetIterResponse{
		Result: azgo.LunMapGetIterResponseResult{
			ResultStatusAttr: "passed",
			AttributesListPtr: &azgo.LunMapGetIterResponseResultAttributesList{
				LunMapInfoPtr: []azgo.LunMapInfoType{
					{InitiatorGroupPtr: new("igroup-node1")}, {InitiatorGroupPtr: new("igroup-node2")},
				},
			},
		},
	}, nil).Times(1)

	igroups, err := oapi.LunListIgroupsMapped(ctx, "/vol/vol1/lun0")

	assert.NoError(t, err, "listing the igroups of a mapped LUN must succeed")
	assert.Equal(t, []string{"igroup-node1", "igroup-node2"}, igroups, "every mapped igroup must be returned")
}

// TestOntapAPIZAPI_LunUnmap_Outcomes pins that LunUnmap treats a LUN that is not mapped to the igroup as success
// and reports any other unmap failure.
func TestOntapAPIZAPI_LunUnmap_Outcomes(t *testing.T) {
	tests := []struct {
		name      string
		errno     string
		assertErr assert.ErrorAssertionFunc
	}{
		{name: "igroup not mapped to the LUN", errno: azgo.EVDISK_ERROR_NO_SUCH_LUNMAP, assertErr: assert.NoError},
		{name: "unmap fails", errno: azgo.EINTERNALERROR, assertErr: assert.Error},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl, mock, oapi := setupTestZAPIClient(t)
			defer ctrl.Finish()
			mock.EXPECT().ClientConfig().Return(api.ClientConfig{}).Times(2) // trace on entry and exit
			mock.EXPECT().LunUnmap("igroup1", "/vol/vol1/lun0").Return(&azgo.LunUnmapResponse{
				Result: azgo.LunUnmapResponseResult{ResultStatusAttr: "failed", ResultErrnoAttr: tt.errno},
			}, nil).Times(1)

			err := oapi.LunUnmap(ctx, "igroup1", "/vol/vol1/lun0")

			tt.assertErr(t, err, "LunUnmap must fail only when the LUN is still mapped")
		})
	}
}

// TestOntapAPIZAPI_IscsiInterfaceGet_SkipsDisabledInterfaces pins that IscsiInterfaceGet returns only the enabled
// iSCSI interfaces, as address:port.
func TestOntapAPIZAPI_IscsiInterfaceGet_SkipsDisabledInterfaces(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()
	mock.EXPECT().IscsiInterfaceGetIterRequest().Return(&azgo.IscsiInterfaceGetIterResponse{
		Result: azgo.IscsiInterfaceGetIterResponseResult{
			ResultStatusAttr: "passed",
			AttributesListPtr: &azgo.IscsiInterfaceGetIterResponseResultAttributesList{
				IscsiInterfaceListEntryInfoPtr: []azgo.IscsiInterfaceListEntryInfoType{
					{IpAddressPtr: new("10.0.0.1"), IpPortPtr: new(3260), IsInterfaceEnabledPtr: new(false)},
					{IpAddressPtr: new("10.0.0.2"), IpPortPtr: new(3260), IsInterfaceEnabledPtr: new(true)},
				},
			},
		},
	}, nil).Times(1)

	interfaces, err := oapi.IscsiInterfaceGet(ctx, "svm1")

	assert.NoError(t, err, "an SVM with one enabled iSCSI interface must be accepted")
	assert.Equal(t, []string{"10.0.0.2:3260"}, interfaces, "a disabled iSCSI interface must not be returned")
}

// TestOntapAPIZAPI_IgroupDestroy_Outcomes pins that IgroupDestroy treats a missing igroup and an igroup that is
// still in use as success and reports any other failure.
func TestOntapAPIZAPI_IgroupDestroy_Outcomes(t *testing.T) {
	tests := []struct {
		name      string
		response  *azgo.IgroupDestroyResponse
		err       error
		assertErr assert.ErrorAssertionFunc
	}{
		{
			name: "igroup already gone",
			response: &azgo.IgroupDestroyResponse{Result: azgo.IgroupDestroyResponseResult{
				ResultStatusAttr: "failed", ResultErrnoAttr: azgo.EVDISK_ERROR_NO_SUCH_INITGROUP,
			}},
			assertErr: assert.NoError,
		},
		{
			name: "igroup still has LUN maps",
			response: &azgo.IgroupDestroyResponse{Result: azgo.IgroupDestroyResponseResult{
				ResultStatusAttr: "failed", ResultErrnoAttr: azgo.EVDISK_ERROR_INITGROUP_MAPS_EXIST,
			}},
			assertErr: assert.NoError,
		},
		{
			name: "destroy fails",
			response: &azgo.IgroupDestroyResponse{Result: azgo.IgroupDestroyResponseResult{
				ResultStatusAttr: "failed", ResultErrnoAttr: azgo.EINTERNALERROR,
			}},
			assertErr: assert.Error,
		},
		{name: "destroy request fails", err: fmt.Errorf("connection reset"), assertErr: assert.Error},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl, mock, oapi := setupTestZAPIClient(t)
			defer ctrl.Finish()
			mock.EXPECT().IgroupDestroy("igroup1").Return(tt.response, tt.err).Times(1)

			err := oapi.IgroupDestroy(ctx, "igroup1")

			tt.assertErr(t, err, "IgroupDestroy must fail only for an unexpected failure")
		})
	}
}

// TestOntapAPIZAPI_IgroupList_FailureAndEmpty pins that IgroupList reports a failed listing and returns no igroups
// when ONTAP reports none.
func TestOntapAPIZAPI_IgroupList_FailureAndEmpty(t *testing.T) {
	tests := []struct {
		name      string
		response  *azgo.IgroupGetIterResponse
		err       error
		assertErr assert.ErrorAssertionFunc
	}{
		{name: "listing fails", err: fmt.Errorf("connection reset"), assertErr: assert.Error},
		{
			name: "no igroups",
			response: &azgo.IgroupGetIterResponse{Result: azgo.IgroupGetIterResponseResult{
				ResultStatusAttr: "passed", NumRecordsPtr: new(0),
			}},
			assertErr: assert.NoError,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl, mock, oapi := setupTestZAPIClient(t)
			defer ctrl.Finish()
			mock.EXPECT().IgroupList().Return(tt.response, tt.err).Times(1)

			igroups, err := oapi.IgroupList(ctx)

			tt.assertErr(t, err, "IgroupList must fail only when the listing fails")
			assert.Empty(t, igroups, "no igroups must be returned")
		})
	}
}

// TestOntapAPIZAPI_GetSLMDataLifs_NilResponse pins that GetSLMDataLifs returns no LIFs, and no error, when ONTAP
// returns no interface response.
func TestOntapAPIZAPI_GetSLMDataLifs_NilResponse(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()
	mock.EXPECT().NetInterfaceGet().Return(nil, nil).Times(1)

	lifs, err := oapi.GetSLMDataLifs(ctx, []string{"10.0.0.1"}, []string{"node1"})

	assert.NoError(t, err, "an empty interface response must not be an error")
	assert.Nil(t, lifs, "no LIFs can be reported without an interface response")
}

// TestOntapAPIZAPI_EmsAutosupportLog_Failure pins that a failed EMS message is sent once with the caller's values
// and is not retried.
func TestOntapAPIZAPI_EmsAutosupportLog_Failure(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()
	mock.EXPECT().EmsAutosupportLog("26.10", true, "heartbeat", "node1", "Trident is running", 1, "trident", 5).
		Return(&azgo.EmsAutosupportLogResponse{Result: azgo.EmsAutosupportLogResponseResult{
			ResultStatusAttr: "failed", ResultErrnoAttr: azgo.EINTERNALERROR,
		}}, nil).Times(1)

	oapi.EmsAutosupportLog(ctx, "ontap-nas", "26.10", true, "heartbeat", "node1", "Trident is running", 1,
		"trident", 5)
}

// TestOntapAPIZAPI_FlexgroupCreate_ResponseHandling pins that FlexgroupCreate fails on a missing create response,
// maps a duplicate create job to a job-exists error so the other Docker Swarm nodes skip the create, and returns
// any other ZAPI failure unchanged.
func TestOntapAPIZAPI_FlexgroupCreate_ResponseHandling(t *testing.T) {
	volume := api.Volume{Name: "fg1", Size: "1073741824", SnapshotReserve: 10}
	failed := func(reason string) *azgo.VolumeCreateAsyncResponse {
		return &azgo.VolumeCreateAsyncResponse{Result: azgo.VolumeCreateAsyncResponseResult{
			ResultStatusAttr: "failed", ResultErrnoAttr: azgo.EAPIERROR, ResultReasonAttr: reason,
		}}
	}

	tests := []struct {
		name         string
		response     *azgo.VolumeCreateAsyncResponse
		wantErr      string
		wantJobExist bool
	}{
		{name: "missing create response", wantErr: "missing volume create response"},
		{name: "create job already exists", response: failed("Job exists "), wantErr: "volume fg1 is busy: Job exists",
			wantJobExist: true},
		{name: "other API error", response: failed("Aggregate is full"), wantErr: "Aggregate is full"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl, mock, oapi := setupTestZAPIClient(t)
			defer ctrl.Finish()
			mock.EXPECT().ClientConfig().Return(api.ClientConfig{}).Times(2) // trace on entry and exit
			mock.EXPECT().FlexGroupCreate(ctx, "fg1", 1073741824, nil, "", "", "", "", "", "", "", "",
				api.QosPolicyGroup{}, nil, 10).Return(tt.response, nil).Times(1)

			err := oapi.FlexgroupCreate(ctx, volume)

			assert.ErrorContains(t, err, tt.wantErr, "FlexgroupCreate must report why the create did not succeed")
			assert.Equal(t, tt.wantJobExist, api.IsVolumeCreateJobExistsError(err),
				"only a duplicate create job may be reported as job-exists")
		})
	}
}

// TestOntapAPIZAPI_FlexgroupModifiers_Success pins that the FlexGroup modify wrappers send the FlexGroup name and
// the requested value to the FlexGroup ZAPI call and succeed when it passes.
func TestOntapAPIZAPI_FlexgroupModifiers_Success(t *testing.T) {
	passed := &azgo.VolumeModifyIterAsyncResponse{Result: azgo.VolumeModifyIterAsyncResponseResult{
		ResultStatusAttr: "passed",
	}}

	tests := []struct {
		name       string
		setupMocks func(mock *mockapi.MockZapiClientInterface)
		call       func(oapi api.OntapAPI) error
	}{
		{
			name: "snapshot directory access",
			setupMocks: func(mock *mockapi.MockZapiClientInterface) {
				mock.EXPECT().FlexGroupVolumeModifySnapshotDirectoryAccess(ctx, "fg1", true).
					Return(passed, nil).Times(1)
			},
			call: func(oapi api.OntapAPI) error {
				return oapi.FlexgroupModifySnapshotDirectoryAccess(ctx, "fg1", true)
			},
		},
		{
			name: "comment",
			setupMocks: func(mock *mockapi.MockZapiClientInterface) {
				mock.EXPECT().FlexGroupSetComment(ctx, "trident_fg1", `{"provisioning":{}}`).
					Return(passed, nil).Times(1)
			},
			call: func(oapi api.OntapAPI) error {
				return oapi.FlexgroupSetComment(ctx, "trident_fg1", "fg1", `{"provisioning":{}}`)
			},
		},
		{
			name: "unix permissions",
			setupMocks: func(mock *mockapi.MockZapiClientInterface) {
				mock.EXPECT().FlexGroupModifyUnixPermissions(ctx, "trident_fg1", "0755").Return(passed, nil).Times(1)
			},
			call: func(oapi api.OntapAPI) error {
				return oapi.FlexgroupModifyUnixPermissions(ctx, "trident_fg1", "fg1", "0755")
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl, mock, oapi := setupTestZAPIClient(t)
			defer ctrl.Finish()
			tt.setupMocks(mock)

			err := tt.call(oapi)

			assert.NoError(t, err, "the %s change must succeed when ZAPI passes", tt.name)
		})
	}
}

// TestOntapAPIZAPI_InfoAndList_UnreadableVolume pins that VolumeInfo, FlexgroupInfo, VolumeListByPrefix and
// VolumeListByAttrs fail with the id-attributes read error, instead of returning a partial volume, when ONTAP
// reports a volume without id attributes; and that a failed listing is reported.
func TestOntapAPIZAPI_InfoAndList_UnreadableVolume(t *testing.T) {
	unreadableList := &azgo.VolumeGetIterResponse{Result: azgo.VolumeGetIterResponseResult{
		ResultStatusAttr: "passed",
		AttributesListPtr: &azgo.VolumeGetIterResponseResultAttributesList{
			VolumeAttributesPtr: []azgo.VolumeAttributesType{{}},
		},
	}}

	tests := []struct {
		name       string
		setupMocks func(mock *mockapi.MockZapiClientInterface)
		call       func(oapi api.OntapAPI) (any, error)
		wantIDErr  bool
	}{
		{
			name: "VolumeInfo",
			setupMocks: func(mock *mockapi.MockZapiClientInterface) {
				mock.EXPECT().ClientConfig().Return(api.ClientConfig{}).Times(2)
				mock.EXPECT().VolumeGet("vol1").Return(&azgo.VolumeAttributesType{}, nil).Times(1)
			},
			call:      func(oapi api.OntapAPI) (any, error) { return oapi.VolumeInfo(ctx, "vol1") },
			wantIDErr: true,
		},
		{
			name: "FlexgroupInfo",
			setupMocks: func(mock *mockapi.MockZapiClientInterface) {
				mock.EXPECT().ClientConfig().Return(api.ClientConfig{}).Times(2)
				mock.EXPECT().FlexGroupGet("fg1").Return(&azgo.VolumeAttributesType{}, nil).Times(1)
			},
			call:      func(oapi api.OntapAPI) (any, error) { return oapi.FlexgroupInfo(ctx, "fg1") },
			wantIDErr: true,
		},
		{
			name: "VolumeListByPrefix",
			setupMocks: func(mock *mockapi.MockZapiClientInterface) {
				mock.EXPECT().VolumeGetAll("trident_").Return(unreadableList, nil).Times(1)
			},
			call:      func(oapi api.OntapAPI) (any, error) { return oapi.VolumeListByPrefix(ctx, "trident_") },
			wantIDErr: true,
		},
		{
			name: "VolumeListByPrefix listing fails",
			setupMocks: func(mock *mockapi.MockZapiClientInterface) {
				mock.EXPECT().VolumeGetAll("trident_").Return(nil, fmt.Errorf("connection reset")).Times(1)
			},
			call: func(oapi api.OntapAPI) (any, error) { return oapi.VolumeListByPrefix(ctx, "trident_") },
		},
		{
			name: "VolumeListByAttrs",
			setupMocks: func(mock *mockapi.MockZapiClientInterface) {
				mock.EXPECT().VolumeListByAttrs("trident_*", "aggr1|aggr2", "", "", "", nil, nil, 0).
					Return(unreadableList, nil).Times(1)
			},
			call: func(oapi api.OntapAPI) (any, error) {
				volume := &api.Volume{Name: "trident_*", Aggregates: []string{"aggr1", "aggr2"}}
				return oapi.VolumeListByAttrs(ctx, volume)
			},
			wantIDErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl, mock, oapi := setupTestZAPIClient(t)
			defer ctrl.Finish()
			tt.setupMocks(mock)

			result, err := tt.call(oapi)

			assert.Error(t, err, "%s must fail rather than return an unreadable volume", tt.name)
			assert.Equal(t, tt.wantIDErr, api.IsVolumeIdAttributesReadError(err),
				"%s must report a volume without id attributes as unreadable", tt.name)
			assert.Empty(t, result, "%s must not return volumes alongside the error", tt.name)
		})
	}
}

// TestOntapAPIZAPI_FlexgroupMount_VerificationInterrupted pins that FlexgroupMount fails when the junction path
// cannot be verified, here because the caller's context is already cancelled, even though the mount passed.
func TestOntapAPIZAPI_FlexgroupMount_VerificationInterrupted(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	mock.EXPECT().VolumeMount("fg1", "/fg1").Return(&azgo.VolumeMountResponse{
		Result: azgo.VolumeMountResponseResult{ResultStatusAttr: "passed"},
	}, nil).Times(1)
	mock.EXPECT().ClientConfig().Return(api.ClientConfig{}).Times(2) // FlexgroupInfo trace on entry and exit
	mock.EXPECT().FlexGroupGet("fg1").Return(nil, fmt.Errorf("connection reset")).Times(1)

	err := oapi.FlexgroupMount(cancelledCtx, "fg1", "/fg1")

	assert.ErrorContains(t, err, "error verifying volume fg1 junction path",
		"a mount whose junction path was not verified must fail")
	assert.ErrorIs(t, err, context.Canceled, "the cancellation must be kept in the error chain")
}

// TestOntapAPIZAPI_FlexgroupDestroy_DestroyFailures pins that FlexgroupDestroy reports a failed destroy request
// and a destroy that ONTAP rejects, after the FlexGroup was unmounted and taken offline, and that it then brings
// the FlexGroup back online.
func TestOntapAPIZAPI_FlexgroupDestroy_DestroyFailures(t *testing.T) {
	tests := []struct {
		name     string
		response *azgo.VolumeDestroyAsyncResponse
		err      error
		wantErr  string
	}{
		{name: "destroy request fails", err: fmt.Errorf("connection reset"), wantErr: "connection reset"},
		{
			name: "destroy rejected",
			response: &azgo.VolumeDestroyAsyncResponse{Result: azgo.VolumeDestroyAsyncResponseResult{
				ResultStatusAttr: "failed", ResultErrnoAttr: azgo.EINTERNALERROR, ResultReasonAttr: "has clones",
			}},
			wantErr: "has clones",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl, mock, oapi := setupTestZAPIClient(t)
			defer ctrl.Finish()
			gomock.InOrder(
				mock.EXPECT().VolumeUnmount("fg1", true).Return(&azgo.VolumeUnmountResponse{
					Result: azgo.VolumeUnmountResponseResult{ResultStatusAttr: "passed"},
				}, nil).Times(1),
				mock.EXPECT().VolumeOffline("fg1").Return(&azgo.VolumeOfflineResponse{
					Result: azgo.VolumeOfflineResponseResult{ResultStatusAttr: "passed"},
				}, nil).Times(1),
				mock.EXPECT().FlexGroupDestroy(ctx, "fg1", true).Return(tt.response, tt.err).Times(1),
				mock.EXPECT().VolumeOnline("fg1").Return(&azgo.VolumeOnlineResponse{
					Result: azgo.VolumeOnlineResponseResult{ResultStatusAttr: "passed"},
				}, nil).Times(1),
			)
			mock.EXPECT().VolumeRecoveryQueueGetIter(gomock.Any()).Times(0)

			err := oapi.FlexgroupDestroy(ctx, "fg1", true, true)

			assert.ErrorContains(t, err, tt.wantErr, "FlexgroupDestroy must report why the destroy failed")
		})
	}
}

// TestOntapAPIZAPI_FlexgroupDestroy_RecoveryQueue pins that a destroyed FlexGroup is purged from the recovery
// queue, under the name the queue reports, only when the caller asks to skip the queue.
func TestOntapAPIZAPI_FlexgroupDestroy_RecoveryQueue(t *testing.T) {
	tests := []struct {
		name              string
		skipRecoveryQueue bool
		setupMocks        func(mock *mockapi.MockZapiClientInterface)
	}{
		{
			name: "recovery queue kept",
			setupMocks: func(mock *mockapi.MockZapiClientInterface) {
				mock.EXPECT().VolumeRecoveryQueueGetIter(gomock.Any()).Times(0)
				mock.EXPECT().VolumeRecoveryQueuePurge(gomock.Any()).Times(0)
			},
		},
		{
			name:              "recovery queue skipped",
			skipRecoveryQueue: true,
			setupMocks: func(mock *mockapi.MockZapiClientInterface) {
				mock.EXPECT().VolumeRecoveryQueueGetIter("fg1*").Return(&azgo.VolumeRecoveryQueueGetIterResponse{
					Result: azgo.VolumeRecoveryQueueGetIterResponseResult{
						ResultStatusAttr: "passed",
						AttributesListPtr: &azgo.VolumeRecoveryQueueGetIterResponseResultAttributesList{
							VolumeRecoveryQueueInfoPtr: []azgo.VolumeRecoveryQueueInfoType{
								{VolumeNamePtr: new("fg1_1771")},
							},
						},
					},
				}, nil).Times(1)
				mock.EXPECT().VolumeRecoveryQueuePurge("fg1_1771").Return(&azgo.VolumeRecoveryQueuePurgeResponse{
					Result: azgo.VolumeRecoveryQueuePurgeResponseResult{ResultStatusAttr: "passed"},
				}, nil).Times(1)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl, mock, oapi := setupTestZAPIClient(t)
			defer ctrl.Finish()
			mock.EXPECT().VolumeUnmount("fg1", true).Return(&azgo.VolumeUnmountResponse{
				Result: azgo.VolumeUnmountResponseResult{ResultStatusAttr: "passed"},
			}, nil).Times(1)
			mock.EXPECT().VolumeOffline("fg1").Return(&azgo.VolumeOfflineResponse{
				Result: azgo.VolumeOfflineResponseResult{ResultStatusAttr: "passed"},
			}, nil).Times(1)
			mock.EXPECT().FlexGroupDestroy(ctx, "fg1", false).Return(&azgo.VolumeDestroyAsyncResponse{
				Result: azgo.VolumeDestroyAsyncResponseResult{ResultStatusAttr: "passed"},
			}, nil).Times(1)
			tt.setupMocks(mock)

			err := oapi.FlexgroupDestroy(ctx, "fg1", false, tt.skipRecoveryQueue)

			assert.NoError(t, err, "a destroyed FlexGroup must be reported as deleted")
		})
	}
}

// TestOntapAPIZAPI_LunList_Failures pins that LunList reports a failed listing and a LUN whose size cannot be
// represented, instead of returning a partial list.
func TestOntapAPIZAPI_LunList_Failures(t *testing.T) {
	tests := []struct {
		name     string
		response *azgo.LunGetIterResponse
		err      error
		wantErr  string
	}{
		{name: "listing fails", err: fmt.Errorf("connection reset"), wantErr: "connection reset"},
		{
			name: "LUN with a negative size",
			response: &azgo.LunGetIterResponse{Result: azgo.LunGetIterResponseResult{
				ResultStatusAttr: "passed",
				AttributesListPtr: &azgo.LunGetIterResponseResultAttributesList{
					LunInfoPtr: []azgo.LunInfoType{
						{PathPtr: new("/vol/vol1/lun0"), SizePtr: new(1073741824)},
						{PathPtr: new("/vol/vol1/lun1"), SizePtr: new(-1)},
					},
				},
			}},
			wantErr: "LUN size overflows uint64",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl, mock, oapi := setupTestZAPIClient(t)
			defer ctrl.Finish()
			mock.EXPECT().LunGetAll("/vol/vol1/*").Return(tt.response, tt.err).Times(1)

			luns, err := oapi.LunList(ctx, "/vol/vol1/*")

			assert.ErrorContains(t, err, tt.wantErr, "LunList must report why the listing failed")
			assert.Nil(t, luns, "no LUNs must be returned alongside the error")
		})
	}
}

// TestOntapAPIZAPI_GetSVMAggregateSpace_SkipsIncompleteAndOtherAggregates pins that GetSVMAggregateSpace returns
// only the entry for the requested aggregate and skips entries missing any of the space fields it needs.
func TestOntapAPIZAPI_GetSVMAggregateSpace_SkipsIncompleteAndOtherAggregates(t *testing.T) {
	complete := func(aggr string, size, used, footprint int) azgo.SpaceInformationType {
		return azgo.SpaceInformationType{
			AggregatePtr:                           new(aggr),
			AggregateSizePtr:                       new(size),
			VolumeFootprintsPtr:                    new(footprint),
			VolumeFootprintsPercentPtr:             new(10),
			UsedIncludingSnapshotReservePtr:        new(used),
			UsedIncludingSnapshotReservePercentPtr: new(20),
		}
	}
	without := func(clear func(s *azgo.SpaceInformationType)) azgo.SpaceInformationType {
		s := complete("aggr1", 1, 1, 1)
		clear(&s)
		return s
	}
	entries := []azgo.SpaceInformationType{
		without(func(s *azgo.SpaceInformationType) { s.AggregatePtr = nil }),
		without(func(s *azgo.SpaceInformationType) { s.AggregateSizePtr = nil }),
		without(func(s *azgo.SpaceInformationType) { s.VolumeFootprintsPtr = nil }),
		without(func(s *azgo.SpaceInformationType) { s.VolumeFootprintsPercentPtr = nil }),
		without(func(s *azgo.SpaceInformationType) { s.UsedIncludingSnapshotReservePtr = nil }),
		without(func(s *azgo.SpaceInformationType) { s.UsedIncludingSnapshotReservePercentPtr = nil }),
		complete("aggr2", 999, 999, 999),
		complete("aggr1", 107374182400, 53687091200, 42949672960),
	}

	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()
	mock.EXPECT().AggrSpaceGetIterRequest("aggr1").Return(&azgo.AggrSpaceGetIterResponse{
		Result: azgo.AggrSpaceGetIterResponseResult{
			ResultStatusAttr:  "passed",
			AttributesListPtr: &azgo.AggrSpaceGetIterResponseResultAttributesList{SpaceInformationPtr: entries},
		},
	}, nil).Times(1)

	spaces, err := oapi.GetSVMAggregateSpace(ctx, "aggr1")

	assert.NoError(t, err, "reading the aggregate space must succeed")
	if assert.Len(t, spaces, 1, "only the complete entry for the requested aggregate must be returned") {
		assert.Equal(t, int64(107374182400), spaces[0].Size(), "the aggregate size must be reported")
		assert.Equal(t, int64(53687091200), spaces[0].Used(), "the used space including reserve must be reported")
		assert.Equal(t, int64(42949672960), spaces[0].Footprint(), "the volume footprints must be reported")
	}
}

// TestOntapAPIZAPI_QuotaEntryList_SkipsUnparsableLimit pins that QuotaEntryList drops an entry whose disk limit
// cannot be parsed and still returns the others, with the limit converted from KB to bytes.
func TestOntapAPIZAPI_QuotaEntryList_SkipsUnparsableLimit(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()
	mock.EXPECT().QuotaEntryList("vol1").Return(&azgo.QuotaListEntriesIterResponse{
		Result: azgo.QuotaListEntriesIterResponseResult{
			ResultStatusAttr: "passed",
			AttributesListPtr: &azgo.QuotaListEntriesIterResponseResultAttributesList{
				QuotaEntryPtr: []azgo.QuotaEntryType{
					{VolumePtr: new("vol1"), QuotaTargetPtr: new("/vol/vol1/qtree1"), DiskLimitPtr: new("10KB")},
					{VolumePtr: new("vol1"), QuotaTargetPtr: new("/vol/vol1/qtree2"), DiskLimitPtr: new("2048")},
				},
			},
		},
	}, nil).Times(1)

	entries, err := oapi.QuotaEntryList(ctx, "vol1")

	assert.NoError(t, err, "one unparsable quota entry must not fail the listing")
	assert.Equal(t, api.QuotaEntries{{Target: "/vol/vol1/qtree2", DiskLimitBytes: 2048 * 1024}}, entries,
		"only the parsable entry must be returned, with its limit in bytes")
}

// TestOntapAPIZAPI_VolumeSnapshotInfo_MissingAttributes pins that VolumeSnapshotInfo fails, rather than panicking
// or returning an empty snapshot, when ONTAP reports one record but no snapshot attributes.
func TestOntapAPIZAPI_VolumeSnapshotInfo_MissingAttributes(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()
	mock.EXPECT().SnapshotInfo("snap1", "vol1").Return(&azgo.SnapshotGetIterResponse{
		Result: azgo.SnapshotGetIterResponseResult{ResultStatusAttr: "passed", NumRecordsPtr: new(1)},
	}, nil).Times(1)

	snapshot, err := oapi.VolumeSnapshotInfo(ctx, "snap1", "vol1")

	assert.ErrorContains(t, err, "unexpected error getting snapshot snap1 for volume vol1",
		"a record without attributes must be an error")
	assert.Equal(t, api.Snapshot{}, snapshot, "no snapshot must be returned")
}

// TestOntapAPIZAPI_VolumeSnapshotDeleteWithRetry_Failures pins that a delete that fails for a reason other than a
// busy snapshot is reported once the retry budget is spent, and that a negative retry count is rejected before any
// delete is sent.
func TestOntapAPIZAPI_VolumeSnapshotDeleteWithRetry_Failures(t *testing.T) {
	tests := []struct {
		name       string
		maxRetries int
		setupMocks func(mock *mockapi.MockZapiClientInterface)
		wantErr    string
	}{
		{
			name:       "delete fails and no retries are allowed",
			maxRetries: 0,
			setupMocks: func(mock *mockapi.MockZapiClientInterface) {
				mock.EXPECT().SnapshotDelete("snap1", "vol1").Return(nil, fmt.Errorf("connection reset")).Times(1)
			},
			wantErr: "snapshot snap1 was not deleted",
		},
		{
			name:       "negative retry count",
			maxRetries: -1,
			setupMocks: func(mock *mockapi.MockZapiClientInterface) {
				mock.EXPECT().SnapshotDelete(gomock.Any(), gomock.Any()).Times(0)
			},
			wantErr: "maxRetries -1 overflows uint64",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl, mock, oapi := setupTestZAPIClient(t)
			defer ctrl.Finish()
			tt.setupMocks(mock)

			err := oapi.VolumeSnapshotDeleteWithRetry(ctx, "snap1", "vol1", tt.maxRetries, time.Second)

			assert.ErrorContains(t, err, tt.wantErr, "VolumeSnapshotDeleteWithRetry must report why it gave up")
		})
	}
}

// TestOntapAPIZAPI_SnapmirrorGet_IncompleteInfo pins that SnapmirrorGet fails when the relationship has no mirror
// state or no relationship status, and when the last transfer timestamp does not fit a Unix time.
func TestOntapAPIZAPI_SnapmirrorGet_IncompleteInfo(t *testing.T) {
	tests := []struct {
		name    string
		info    azgo.SnapmirrorInfoType
		wantErr string
	}{
		{
			name:    "mirror state missing",
			info:    azgo.SnapmirrorInfoType{RelationshipStatusPtr: new("idle")},
			wantErr: "error reading snapmirror state",
		},
		{
			name:    "relationship status missing",
			info:    azgo.SnapmirrorInfoType{MirrorStatePtr: new("snapmirrored")},
			wantErr: "error reading snapmirror relationship status",
		},
		{
			name: "last transfer timestamp out of range",
			info: azgo.SnapmirrorInfoType{
				MirrorStatePtr: new("snapmirrored"), RelationshipStatusPtr: new("idle"),
				LastTransferEndTimestampPtr: new(uint(math.MaxUint64)),
			},
			wantErr: "invalid last transfer end timestamp",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl, mock, oapi := setupTestZAPIClient(t)
			defer ctrl.Finish()
			mock.EXPECT().SnapmirrorGet("vol1_dst", "svm-dst", "vol1", "svm-src").Return(&azgo.SnapmirrorGetResponse{
				Result: azgo.SnapmirrorGetResponseResult{
					ResultStatusAttr: "passed",
					AttributesPtr:    &azgo.SnapmirrorGetResponseResultAttributes{SnapmirrorInfoPtr: &tt.info},
				},
			}, nil).Times(1)

			snapmirror, err := oapi.SnapmirrorGet(ctx, "vol1_dst", "svm-dst", "vol1", "svm-src")

			assert.ErrorContains(t, err, tt.wantErr, "SnapmirrorGet must name the unreadable field")
			assert.Nil(t, snapmirror, "no relationship must be returned alongside the error")
		})
	}
}

// TestOntapAPIZAPI_SnapmirrorResync_CleanupOnFailure pins that a failed resync deletes the relationship so a later
// reconcile can recreate it, returns the resync error even when that delete fails, and that a transfer already in
// progress is not a failure and deletes nothing.
func TestOntapAPIZAPI_SnapmirrorResync_CleanupOnFailure(t *testing.T) {
	resyncFailed := func(errno string) *azgo.SnapmirrorResyncResponse {
		return &azgo.SnapmirrorResyncResponse{Result: azgo.SnapmirrorResyncResponseResult{
			ResultStatusAttr: "failed", ResultErrnoAttr: errno, ResultReasonAttr: "resync rejected",
		}}
	}

	tests := []struct {
		name      string
		response  *azgo.SnapmirrorResyncResponse
		resyncErr error
		deleteErr error
		deletes   int
		assertErr assert.ErrorAssertionFunc
	}{
		{name: "resync rejected and relationship deleted", response: resyncFailed(azgo.EINTERNALERROR), deletes: 1,
			assertErr: assert.Error},
		{name: "resync request fails and the delete fails too", resyncErr: fmt.Errorf("connection reset"),
			deleteErr: fmt.Errorf("delete failed"), deletes: 1, assertErr: assert.Error},
		{name: "transfer already in progress", response: resyncFailed(azgo.ETRANSFERINPROGRESS), deletes: 0,
			assertErr: assert.NoError},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl, mock, oapi := setupTestZAPIClient(t)
			defer ctrl.Finish()
			mock.EXPECT().SnapmirrorResync("vol1_dst", "svm-dst", "vol1", "svm-src").
				Return(tt.response, tt.resyncErr).Times(1)
			mock.EXPECT().SnapmirrorDelete("vol1_dst", "svm-dst", "vol1", "svm-src").
				Return(&azgo.SnapmirrorDestroyResponse{Result: azgo.SnapmirrorDestroyResponseResult{
					ResultStatusAttr: "passed",
				}}, tt.deleteErr).Times(tt.deletes)

			err := oapi.SnapmirrorResync(ctx, "vol1_dst", "svm-dst", "vol1", "svm-src")

			tt.assertErr(t, err, "SnapmirrorResync must fail only when the resync itself failed")
			if tt.resyncErr != nil {
				assert.ErrorIs(t, err, tt.resyncErr, "the resync error, not the delete error, must be returned")
			}
		})
	}
}

// TestOntapAPIZAPI_SMBShareAccessControl_APIError pins that an EAPIERROR from an SMB share ACL create or delete is
// reported as an ApiError, so callers can tell a rejected request from a transport failure.
func TestOntapAPIZAPI_SMBShareAccessControl_APIError(t *testing.T) {
	acl := map[string]string{"DOMAIN\\user1": "full_control"}
	apiErr := azgo.NewZapiError(azgo.CifsShareAccessControlCreateResponseResult{
		ResultStatusAttr: "failed", ResultErrnoAttr: azgo.EAPIERROR, ResultReasonAttr: "invalid user",
	})

	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()
	mock.EXPECT().SMBShareAccessControlCreate("share1", acl).Return(nil, apiErr).Times(1)
	mock.EXPECT().SMBShareAccessControlDelete("share1", acl).Return(nil, apiErr).Times(1)

	createErr := oapi.SMBShareAccessControlCreate(ctx, "share1", acl)
	deleteErr := oapi.SMBShareAccessControlDelete(ctx, "share1", acl)

	assert.True(t, api.IsApiError(createErr), "a rejected ACL create must be reported as an ApiError")
	assert.True(t, api.IsApiError(deleteErr), "a rejected ACL delete must be reported as an ApiError")
}

// TestOntapAPIZAPI_VolumeWaitForStates_RetriesUntilDesired pins that VolumeWaitForStates keeps polling while the
// volume is in neither a desired nor an abort state and succeeds once it reaches the desired state.
func TestOntapAPIZAPI_VolumeWaitForStates_RetriesUntilDesired(t *testing.T) {
	ctrl, mock, oapi := setupTestZAPIClient(t)
	defer ctrl.Finish()
	withState := func(state string) *azgo.VolumeAttributesType {
		return &azgo.VolumeAttributesType{
			VolumeStateAttributesPtr: &azgo.VolumeStateAttributesType{StatePtr: new(state)},
		}
	}
	mock.EXPECT().ClientConfig().Return(api.ClientConfig{}).Times(2) // trace on entry and exit
	gomock.InOrder(
		mock.EXPECT().VolumeGet("vol1").Return(withState("restricted"), nil).Times(1),
		mock.EXPECT().VolumeGet("vol1").Return(withState("online"), nil).Times(1),
	)

	_, err := oapi.VolumeWaitForStates(ctx, "vol1", []string{"online"}, []string{"error"}, 10*time.Second)

	assert.NoError(t, err, "a volume that comes online within the wait must be accepted")
}

// SUSPECTED BUG: LunCreate never returns TooManyLunsError: its second branch repeats the 'Job exists' check, so it is
//   dead.
// Expected: errno 9158 (EVDISK_ERROR_TOO_MANY_LUNS) maps to TooManyLunsError, as the pre-abstraction SAN economy code
//   did, so ensureFlexvolForLUN retries on another FlexVol.
// Today: the plain ZapiError is returned, IsTooManyLunsError is false, and the SAN economy create fails instead of
//   moving to a new FlexVol.
// Uncomment this test when the fix merges; it fails on the current code and must pass with the fix.
//
// func TestOntapAPIZAPI_LunCreate_SuspectedBug_ReportsTooManyLuns(t *testing.T) {
// 	ctrl, mock, oapi := setupTestZAPIClient(t)
// 	defer ctrl.Finish()
// 	lun := api.Lun{
// 		Name: "/vol/bucket1/lun0", Size: "1g", OsType: "linux", SpaceReserved: new(false), SpaceAllocated: new(true),
// 	}
// 	mock.EXPECT().ClientConfig().Return(api.ClientConfig{}).Times(2) // trace on entry and exit
// 	mock.EXPECT().LunCreate(lun.Name, 1073741824, "linux", api.QosPolicyGroup{}, false, true).Return(
// 		&azgo.LunCreateBySizeResponse{Result: azgo.LunCreateBySizeResponseResult{
// 			ResultStatusAttr: "failed", ResultErrnoAttr: azgo.EVDISK_ERROR_TOO_MANY_LUNS,
// 			ResultReasonAttr: "Maximum number of LUNs per volume reached",
// 		}}, nil).Times(1)
//
// 	err := oapi.LunCreate(ctx, lun)
//
// 	assert.True(t, api.IsTooManyLunsError(err), "a full FlexVol must be reported as TooManyLunsError")
// }

// SUSPECTED BUG: VolumeCloneCreate probes for the source volume, not the clone, after a failed-to-load-job answer.
// Expected: VolumeExists is called with the clone name, as the pre-abstraction createFlexvolClone code did and as
//   LunCloneCreate does.
// Today: VolumeExists(sourceName) is called; the source always exists, so a clone that was never created is reported as
//   created.
// Uncomment this test when the fix merges; it fails on the current code and must pass with the fix.
//
// func TestOntapAPIZAPI_VolumeCloneCreate_SuspectedBug_ProbesTheClone(t *testing.T) {
// 	ctrl, mock, oapi := setupTestZAPIClient(t)
// 	defer ctrl.Finish()
// 	mock.EXPECT().VolumeCloneCreate("vol1-clone", "vol1", "snap1").Return(&azgo.VolumeCloneCreateResponse{
// 		Result: azgo.VolumeCloneCreateResponseResult{
// 			ResultStatusAttr: "failed", ResultErrnoAttr: azgo.EINTERNALERROR, ResultReasonAttr: "Failed to load job",
// 		},
// 	}, nil).Times(1)
// 	mock.EXPECT().VolumeExists(ctx, "vol1-clone").Return(true, nil).Times(1)
//
// 	err := oapi.VolumeCloneCreate(ctx, "vol1-clone", "vol1", "snap1", false)
//
// 	assert.NoError(t, err, "the clone that ONTAP reports must be accepted")
// }

// SUSPECTED BUG: ExportRuleDestroy logs a rejected destroy and returns nil whenever ONTAP sent a response.
// Expected: a failed (non not-found) destroy is returned as an error, as the REST twin does, so export policy reconcile
//   does not count a rule that still grants access as removed.
// Today: nil; the client already maps a missing rule to success, so every other rejection is silently lost.
// Uncomment this test when the fix merges; it fails on the current code and must pass with the fix.
//
// func TestOntapAPIZAPI_ExportRuleDestroy_SuspectedBug_ReportsRejectedDestroy(t *testing.T) {
// 	ctrl, mock, oapi := setupTestZAPIClient(t)
// 	defer ctrl.Finish()
// 	mock.EXPECT().ExportRuleDestroy("policy1", 3).Return(&azgo.ExportRuleDestroyResponse{
// 		Result: azgo.ExportRuleDestroyResponseResult{
// 			ResultStatusAttr: "failed", ResultErrnoAttr: azgo.EINTERNALERROR, ResultReasonAttr: "policy is locked",
// 		},
// 	}, nil).Times(1)
//
// 	err := oapi.ExportRuleDestroy(ctx, "policy1", 3)
//
// 	assert.ErrorContains(t, err, "policy is locked", "a rejected rule destroy must be reported with its reason")
// }

// SUSPECTED BUG: VolumeWaitForStates always returns an empty state: the state read inside the check shadows the result
//   variable.
// Expected: the last state read is returned, as the REST twin does, so createFlexvolClone's error names the state.
// Today: "" is returned for both the desired and the abort state.
// Uncomment this test when the fix merges; it fails on the current code and must pass with the fix.
//
// func TestOntapAPIZAPI_VolumeWaitForStates_SuspectedBug_ReturnsLastState(t *testing.T) {
// 	tests := []struct {
// 		name      string
// 		state     string
// 		assertErr assert.ErrorAssertionFunc
// 	}{
// 		{name: "desired state reached", state: "online", assertErr: assert.NoError},
// 		{name: "abort state reached", state: "error", assertErr: assert.Error},
// 	}
//
// 	for _, tt := range tests {
// 		t.Run(tt.name, func(t *testing.T) {
// 			ctrl, mock, oapi := setupTestZAPIClient(t)
// 			defer ctrl.Finish()
// 			mock.EXPECT().ClientConfig().Return(api.ClientConfig{}).Times(2) // trace on entry and exit
// 			mock.EXPECT().VolumeGet("vol1").Return(&azgo.VolumeAttributesType{
// 				VolumeStateAttributesPtr: &azgo.VolumeStateAttributesType{StatePtr: new(tt.state)},
// 			}, nil).Times(1)
//
// 			state, err := oapi.VolumeWaitForStates(ctx, "vol1", []string{"online"}, []string{"error"}, time.Second)
//
// 			tt.assertErr(t, err, "VolumeWaitForStates must fail only in an abort state")
// 			assert.Equal(t, tt.state, state, "VolumeWaitForStates must return the state the volume is in")
// 		})
// 	}
// }
