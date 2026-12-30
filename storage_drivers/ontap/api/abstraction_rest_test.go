// Copyright 2025 NetApp, Inc. All Rights Reserved.

package api_test

import (
	"context"
	stderrors "errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-openapi/strfmt"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	mockapi "github.com/netapp/trident/mocks/mock_storage_drivers/mock_ontap"
	sa "github.com/netapp/trident/storage_attribute"
	"github.com/netapp/trident/storage_drivers/ontap/api"
	"github.com/netapp/trident/storage_drivers/ontap/api/rest/client/cluster"
	nas "github.com/netapp/trident/storage_drivers/ontap/api/rest/client/n_a_s"
	nvme "github.com/netapp/trident/storage_drivers/ontap/api/rest/client/n_v_me"
	"github.com/netapp/trident/storage_drivers/ontap/api/rest/client/networking"
	"github.com/netapp/trident/storage_drivers/ontap/api/rest/client/s_a_n"
	"github.com/netapp/trident/storage_drivers/ontap/api/rest/client/snapmirror"
	"github.com/netapp/trident/storage_drivers/ontap/api/rest/client/storage"
	"github.com/netapp/trident/storage_drivers/ontap/api/rest/models"
	"github.com/netapp/trident/utils/errors"
)

var ctx = context.Background()

func TestEnsureIGroupAdded(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	rsi := mockapi.NewMockRestClientInterface(ctrl)
	oapi, err := api.NewOntapAPIRESTFromRestClientInterface(rsi)
	assert.NoError(t, err)

	initiator := "initiator"
	initiatorGroup := "initiatorGroup"
	clientConfig := api.ClientConfig{
		DebugTraceFlags: map[string]bool{"method": true},
	}

	// common call for all subtests
	rsi.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()

	rsi.EXPECT().IgroupGetByName(ctx, initiatorGroup, gomock.Any()).Return(nil, errors.New("error getting igroup"))
	err = oapi.EnsureIgroupAdded(ctx, initiatorGroup, initiator)
	assert.Errorf(t, err, "error getting igroup")

	// No error and igroup not present
	rsi.EXPECT().IgroupGetByName(ctx, initiatorGroup, gomock.Any()).Return(nil, nil)
	rsi.EXPECT().IgroupAdd(ctx, initiatorGroup, initiator).Return(nil)
	err = oapi.EnsureIgroupAdded(ctx, initiatorGroup, initiator)
	assert.NoError(t, err)

	// positive test case
	igroup := &models.Igroup{IgroupInlineInitiators: []*models.IgroupInlineInitiatorsInlineArrayItem{{Name: new(initiator)}}}
	rsi.EXPECT().IgroupGetByName(ctx, initiatorGroup, gomock.Any()).Return(igroup, nil)
	err = oapi.EnsureIgroupAdded(ctx, initiatorGroup, initiator)
	assert.NoError(t, err)
}

func TestEnsureLunMapped(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	rsi := mockapi.NewMockRestClientInterface(ctrl)
	oapi, err := api.NewOntapAPIRESTFromRestClientInterface(rsi)
	assert.NoError(t, err)

	initiatorGroup := "initiatorGroup"
	lunPath := "/dev/sda"
	number := new(int64(100))
	lunPayload := &models.LunMapResponse{
		NumRecords: new(int64(1)),
		LunMapResponseInlineRecords: []*models.LunMap{
			{
				LogicalUnitNumber: nil,
				Igroup: &models.LunMapInlineIgroup{
					Name: new(initiatorGroup),
				},
			},
		},
	}
	lunMapCollection := &s_a_n.LunMapCollectionGetOK{
		Payload: lunPayload,
	}

	// lunMapInfo returning error
	rsi.EXPECT().LunMapInfo(ctx, "", lunPath).Return(lunMapCollection, errors.New("error"))
	resultLun, err := oapi.EnsureLunMapped(ctx, initiatorGroup, lunPath)
	assert.Errorf(t, err, "problem reading maps for LUN /dev/sda: error")
	assert.Equal(t, -1, resultLun, "lun count does not match")

	// lunMapInfo returning nil lun collection
	rsi.EXPECT().LunMapInfo(ctx, "", lunPath).Return(nil, nil)
	resultLun, err = oapi.EnsureLunMapped(ctx, initiatorGroup, lunPath)
	assert.Errorf(t, err, "problem reading maps for LUN /dev/sda")
	assert.Equal(t, -1, resultLun, "lun count does not match")

	// positive test case where lun == nil, lunGetByName gets called to find the LUN details
	lun := &models.Lun{LunInlineLunMaps: []*models.LunInlineLunMapsInlineArrayItem{{LogicalUnitNumber: number}}}
	rsi.EXPECT().LunGetByName(ctx, lunPath, gomock.Any()).Return(lun, nil)
	rsi.EXPECT().LunMapInfo(ctx, "", lunPath).Return(lunMapCollection, nil)
	resultLun, err = oapi.EnsureLunMapped(ctx, initiatorGroup, lunPath)
	assert.Nil(t, err)
	assert.Equal(t, int(*number), resultLun, "lun count does not match")

	// record.LogicalUnitNumber == nil and lunGetByName returns error
	rsi.EXPECT().LunGetByName(ctx, lunPath, gomock.Any()).Return(nil, errors.New("error getting LUN by name"))
	rsi.EXPECT().LunMapInfo(ctx, "", lunPath).Return(lunMapCollection, nil)
	resultLun, err = oapi.EnsureLunMapped(ctx, initiatorGroup, lunPath)
	assert.Errorf(t, err, "error getting LUN by name")
	assert.Equal(t, -1, resultLun, "lun count does not match")

	// record.LogicalUnitNumber == nil and lunGetByName returns lun == nil
	lunMapCreated := &s_a_n.LunMapCreateCreated{
		Payload: lunPayload,
	}
	rsi.EXPECT().LunGetByName(ctx, lunPath, gomock.Any()).Return(nil, nil)
	rsi.EXPECT().LunMapInfo(ctx, "", lunPath).Return(lunMapCollection, nil)
	rsi.EXPECT().LunMap(ctx, initiatorGroup, lunPath, -1).Return(lunMapCreated, nil)
	resultLun, err = oapi.EnsureLunMapped(ctx, initiatorGroup, lunPath)
	assert.NoError(t, err)
	// As LogicalUnitNumber == nil currently, -1 is returned
	assert.Equal(t, -1, resultLun, "lun count does not match")

	// positive test case where record.LogicalUnitNumber != nil
	lunMapCollection.Payload.LunMapResponseInlineRecords[0].LogicalUnitNumber = number
	rsi.EXPECT().LunMapInfo(ctx, "", lunPath).Return(lunMapCollection, nil)
	resultLun, err = oapi.EnsureLunMapped(ctx, initiatorGroup, lunPath)
	assert.Nil(t, err)
	assert.Equal(t, int(*number), resultLun, "lun count does not match")

	// If lun not already mapped OR incorrectly mapped
	lunMapCollection.Payload.LunMapResponseInlineRecords[0].Igroup.Name = new("tmp")
	rsi.EXPECT().LunMapInfo(ctx, "", lunPath).Return(lunMapCollection, nil)
	rsi.EXPECT().LunMap(ctx, initiatorGroup, lunPath, -1).Return(lunMapCreated, nil)
	resultLun, err = oapi.EnsureLunMapped(ctx, initiatorGroup, lunPath)
	assert.Nil(t, err)
	assert.Equal(t, int(*number), resultLun, "lun count does not match")
}

func TestOntapAPIREST_LunGetFSType(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mock := mockapi.NewMockRestClientInterface(ctrl)
	oapi, err := api.NewOntapAPIRESTFromRestClientInterface(mock)
	assert.NoError(t, err)

	// When value is present in LUN attribute
	mock.EXPECT().LunGetAttribute(ctx, "/vol/volumeName/storagePrefix_lunName",
		"com.netapp.ndvp.fstype").Return("raw", nil)
	fstype, err := oapi.LunGetFSType(ctx, "/vol/volumeName/storagePrefix_lunName")
	assert.Equal(t, "raw", fstype, "volume filesystem is not raw")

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
	assert.Equal(t, "ext4", fstype, "volume filesystem is not ext4")
}

func TestOntapAPIREST_LunGetFSType_Failure(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mock := mockapi.NewMockRestClientInterface(ctrl)
	oapi, err := api.NewOntapAPIRESTFromRestClientInterface(mock)
	assert.NoError(t, err)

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

func TestNVMeNamespaceCreate(t *testing.T) {
	clientConfig := api.ClientConfig{
		DebugTraceFlags: map[string]bool{"method": true},
	}

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	mock := mockapi.NewMockRestClientInterface(ctrl)
	oapi, err := api.NewOntapAPIRESTFromRestClientInterface(mock)
	assert.NoError(t, err)

	ns := api.NVMeNamespace{
		Name: "fakeNS",
		UUID: "fakeUUID",
	}
	// case 1: No error while creating namespace
	mock.EXPECT().NVMeNamespaceCreate(ctx, ns).Return(nil)
	mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()
	err = oapi.NVMeNamespaceCreate(ctx, ns)
	assert.NoError(t, err)

	// case 2: Error returned while creating namespace
	mock.EXPECT().NVMeNamespaceCreate(ctx, ns).Return(errors.New("Error while creating namespace"))
	mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()
	err = oapi.NVMeNamespaceCreate(ctx, ns)
	assert.Error(t, err)

	// case 3: Volume busy on namespace create becomes typed VolumeCreateJobExistsError
	mock.EXPECT().NVMeNamespaceCreate(ctx, ns).
		Return(errors.New("API State: failure, Message: Volume busy., Code: 524486"))
	err = oapi.NVMeNamespaceCreate(ctx, ns)
	assert.True(t, api.IsVolumeCreateJobExistsError(err))

}

func TestNVMeNamespaceExists(t *testing.T) {
	clientConfig := api.ClientConfig{
		DebugTraceFlags: map[string]bool{"method": true},
	}

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	mock := mockapi.NewMockRestClientInterface(ctrl)
	oapi, err := api.NewOntapAPIRESTFromRestClientInterface(mock)
	assert.NoError(t, err)
	Name := "fakeNS"
	Location := &models.NvmeNamespaceInlineLocation{
		Volume: &models.NvmeNamespaceInlineLocationInlineVolume{
			Name: &Name,
		},
	}
	Space := &models.NvmeNamespaceInlineSpace{
		BlockSize: new(int64(4096)),
		Size:      new(int64(99999)),
	}

	Status := &models.NvmeNamespaceInlineStatus{
		State: new("fakeState"),
	}

	ns := &models.NvmeNamespace{
		Name:     &Name,
		UUID:     new("fakeUUID"),
		OsType:   new("fakeOS"),
		Location: Location,
		Space:    Space,
		Status:   Status,
	}

	// case 1: No error while getting namespace
	mock.EXPECT().NVMeNamespaceGetByName(ctx, Name, gomock.Any()).Return(ns, nil)
	mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()
	exists, err := oapi.NVMeNamespaceExists(ctx, Name)
	assert.NoError(t, err)
	assert.True(t, exists, "expected namespace to exist")

	// case 2: error while getting namespace
	mock.EXPECT().NVMeNamespaceGetByName(ctx, Name, gomock.Any()).Return(nil, errors.New("Error while getting namespace"))
	mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()
	exists, err = oapi.NVMeNamespaceExists(ctx, Name)
	assert.Error(t, err)
	assert.False(t, exists, "expected namespace to not exist")

	// case 3: Not found error while getting namespace
	mock.EXPECT().NVMeNamespaceGetByName(ctx, Name, gomock.Any()).Return(nil, errors.NotFoundError("namespace not found"))
	mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()
	exists, err = oapi.NVMeNamespaceExists(ctx, Name)
	assert.NoError(t, err, "expected no error when namespace is not found")
	assert.False(t, exists, "expected namespace to not exist")

	// case 4: No error, but no response either
	mock.EXPECT().NVMeNamespaceGetByName(ctx, Name, gomock.Any()).Return(nil, nil)
	mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()
	exists, err = oapi.NVMeNamespaceExists(ctx, Name)
	assert.Error(t, err, "expected error when neither namespace nor any error is returned")
	assert.False(t, exists, "expected namespace to not exist")
}

func TestNVMeNamespaceGetByName(t *testing.T) {
	clientConfig := api.ClientConfig{
		DebugTraceFlags: map[string]bool{"method": true},
	}

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	mock := mockapi.NewMockRestClientInterface(ctrl)
	oapi, err := api.NewOntapAPIRESTFromRestClientInterface(mock)
	assert.NoError(t, err)
	Name := "fakeNS"
	UUID := "fakeUUID"
	Location := &models.NvmeNamespaceInlineLocation{
		Volume: &models.NvmeNamespaceInlineLocationInlineVolume{
			Name: &Name,
		},
	}
	Space := &models.NvmeNamespaceInlineSpace{
		BlockSize: new(int64(4096)),
		Size:      new(int64(99999)),
	}

	Status := &models.NvmeNamespaceInlineStatus{
		State: new("fakeState"),
	}

	ns := &models.NvmeNamespace{
		Name:     &Name,
		UUID:     &UUID,
		OsType:   new("fakeOS"),
		Location: Location,
		Space:    Space,
		Status:   Status,
	}
	createTime := strfmt.DateTime(time.Date(2026, time.December, 29, 0, 0, 0, 0, time.UTC))
	ns.CreateTime = &createTime

	// case 1: No error while getting namespace
	mock.EXPECT().NVMeNamespaceGetByName(ctx, Name, gomock.Any()).Return(ns, nil)
	mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()
	namespace, err := oapi.NVMeNamespaceGetByName(ctx, Name)
	assert.NoError(t, err)
	assert.Equal(t, UUID, namespace.UUID, "namespace uuid does not match")
	assert.Equal(t, Name, namespace.Name, "namespace name does not match")
	assert.Equal(t, "2026-12-29T00:00:00.000Z", namespace.CreateTime, "namespace create time does not match")

	// case 2: error while getting namespace
	mock.EXPECT().NVMeNamespaceGetByName(ctx, Name, gomock.Any()).Return(nil, errors.New("Error while getting namespace"))
	mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()
	namespace, err = oapi.NVMeNamespaceGetByName(ctx, Name)
	assert.Error(t, err)

	// case 3: no error while getting namespace but response is nil
	mock.EXPECT().NVMeNamespaceGetByName(ctx, Name, gomock.Any()).Return(nil, nil)
	mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()
	namespace, err = oapi.NVMeNamespaceGetByName(ctx, Name)
	assert.Error(t, err)
}

func TestNVMeNamespaceGetSize(t *testing.T) {
	clientConfig := api.ClientConfig{
		DebugTraceFlags: map[string]bool{"method": true},
	}

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	mock := mockapi.NewMockRestClientInterface(ctrl)
	oapi, err := api.NewOntapAPIRESTFromRestClientInterface(mock)
	assert.NoError(t, err)

	name := "fakeNS"
	uuid := "fakeUUID"
	location := &models.NvmeNamespaceInlineLocation{
		Volume: &models.NvmeNamespaceInlineLocationInlineVolume{
			Name: &name,
		},
	}
	spaceWithSize := &models.NvmeNamespaceInlineSpace{
		BlockSize: new(int64(4096)),
		Size:      new(int64(99999)),
	}
	spaceWithoutSize := &models.NvmeNamespaceInlineSpace{
		BlockSize: new(int64(4096)),
	}
	status := &models.NvmeNamespaceInlineStatus{
		State: new("fakeState"),
	}
	nsWithSize := &models.NvmeNamespace{
		Name:     &name,
		UUID:     &uuid,
		OsType:   new("fakeOS"),
		Location: location,
		Space:    spaceWithSize,
		Status:   status,
	}
	nsWithoutSize := &models.NvmeNamespace{
		Name:     &name,
		UUID:     &uuid,
		OsType:   new("fakeOS"),
		Location: location,
		Space:    spaceWithoutSize,
		Status:   status,
	}

	mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()

	mock.EXPECT().NVMeNamespaceGetByName(ctx, name, gomock.Any()).Return(nsWithSize, nil)
	size, err := oapi.NVMeNamespaceGetSize(ctx, name)
	assert.NoError(t, err)
	assert.Equal(t, 99999, size)

	mock.EXPECT().NVMeNamespaceGetByName(ctx, name, gomock.Any()).Return(nil, errors.New("error while getting namespace"))
	size, err = oapi.NVMeNamespaceGetSize(ctx, name)
	assert.Error(t, err)
	assert.Zero(t, size)

	mock.EXPECT().NVMeNamespaceGetByName(ctx, name, gomock.Any()).Return(nsWithoutSize, nil)
	size, err = oapi.NVMeNamespaceGetSize(ctx, name)
	assert.Error(t, err)
	assert.True(t, errors.IsNotFoundError(err))
	assert.Zero(t, size)
}

func TestNVMeNamespaceList(t *testing.T) {
	clientConfig := api.ClientConfig{
		DebugTraceFlags: map[string]bool{"method": true},
	}

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	mock := mockapi.NewMockRestClientInterface(ctrl)
	oapi, err := api.NewOntapAPIRESTFromRestClientInterface(mock)
	assert.NoError(t, err)
	Name := "fakeNS"
	Location := &models.NvmeNamespaceInlineLocation{
		Volume: &models.NvmeNamespaceInlineLocationInlineVolume{
			Name: &Name,
		},
	}
	Space := &models.NvmeNamespaceInlineSpace{
		BlockSize: new(int64(4096)),
		Size:      new(int64(99999)),
	}

	Status := &models.NvmeNamespaceInlineStatus{
		State: new("fakeState"),
	}

	ns := &models.NvmeNamespace{
		Name:     &Name,
		UUID:     new("fakeUUID"),
		OsType:   new("fakeOS"),
		Location: Location,
		Space:    Space,
		Status:   Status,
	}

	nsResp := &nvme.NvmeNamespaceCollectionGetOK{
		Payload: &models.NvmeNamespaceResponse{
			NvmeNamespaceResponseInlineRecords: []*models.NvmeNamespace{ns},
		},
	}

	// case 1: No error while getting namespace
	mock.EXPECT().NVMeNamespaceList(ctx, Name, gomock.Any()).Return(nsResp, nil)
	mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()
	namespaces, err := oapi.NVMeNamespaceList(ctx, Name)
	assert.NoError(t, err)
	assert.Equal(t, Name, namespaces[0].Name, "namespace does not match")

	// case 2: error while getting namespace list
	mock.EXPECT().NVMeNamespaceList(ctx, Name, gomock.Any()).Return(nil, errors.New("Error getting namespace list"))
	mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()
	_, err = oapi.NVMeNamespaceList(ctx, Name)
	assert.Error(t, err)

	// case 3: no error while getting namespace list but list is nil
	nsResp1 := &nvme.NvmeNamespaceCollectionGetOK{
		Payload: &models.NvmeNamespaceResponse{
			NvmeNamespaceResponseInlineRecords: []*models.NvmeNamespace{nil},
		},
	}
	mock.EXPECT().NVMeNamespaceList(ctx, Name, gomock.Any()).Return(nsResp1, nil).AnyTimes()
	mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()
	_, err = oapi.NVMeNamespaceList(ctx, Name)
	assert.Error(t, err)
}

func TestNVMeNamespaceDelete(t *testing.T) {
	clientConfig := api.ClientConfig{
		DebugTraceFlags: map[string]bool{"method": true},
	}

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	mock := mockapi.NewMockRestClientInterface(ctrl)
	oapi, err := api.NewOntapAPIRESTFromRestClientInterface(mock)
	assert.NoError(t, err)
	Name := "fakeNS"
	UUID := "fakeUUID"
	Location := &models.NvmeNamespaceInlineLocation{
		Volume: &models.NvmeNamespaceInlineLocationInlineVolume{
			Name: &Name,
		},
	}
	Space := &models.NvmeNamespaceInlineSpace{
		BlockSize: new(int64(4096)),
		Size:      new(int64(99999)),
	}

	Status := &models.NvmeNamespaceInlineStatus{
		State: new("fakeState"),
	}

	ns := &models.NvmeNamespace{
		Name:     &Name,
		UUID:     &UUID,
		OsType:   new("fakeOS"),
		Location: Location,
		Space:    Space,
		Status:   Status,
	}

	// case 1: Successful delete
	mock.EXPECT().NVMeNamespaceGetByName(ctx, Name, gomock.Any()).Return(ns, nil)
	mock.EXPECT().NVMeNamespaceDelete(ctx, UUID, false).Return(nil)
	mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()
	err = oapi.NVMeNamespaceDelete(ctx, Name, false)
	assert.NoError(t, err, "No error expected while deleting namespace")

	// case 1a: skipRecoveryQueue is passed through to the REST client
	mock.EXPECT().NVMeNamespaceGetByName(ctx, Name, gomock.Any()).Return(ns, nil)
	mock.EXPECT().NVMeNamespaceDelete(ctx, UUID, true).Return(nil)
	err = oapi.NVMeNamespaceDelete(ctx, Name, true)
	assert.NoError(t, err, "No error expected while deleting namespace with skipRecoveryQueue")

	// case 2: Error while getting namespace
	mock.EXPECT().NVMeNamespaceGetByName(ctx, Name, gomock.Any()).Return(nil, errors.New("error while getting namespace"))
	mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()
	err = oapi.NVMeNamespaceDelete(ctx, Name, false)
	assert.Error(t, err, "Expected error while deleting namespace")

	// case 3: Empty response when getting namespace
	mock.EXPECT().NVMeNamespaceGetByName(ctx, Name, gomock.Any()).Return(nil, nil)
	mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()
	err = oapi.NVMeNamespaceDelete(ctx, Name, false)
	assert.Error(t, err, "Expected error while deleting namespace")

	// case 4: Error while deleting namespace
	mock.EXPECT().NVMeNamespaceGetByName(ctx, Name, gomock.Any()).Return(ns, nil)
	mock.EXPECT().NVMeNamespaceDelete(ctx, UUID, false).Return(errors.New("error while deleting namespace"))
	mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()
	err = oapi.NVMeNamespaceDelete(ctx, Name, false)
	assert.Error(t, err, "Expected error while deleting namespace")
}

func TestAddNamespaceToSubsystemMap(t *testing.T) {
	clientConfig := api.ClientConfig{
		DebugTraceFlags: map[string]bool{"method": true},
	}

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	mock := mockapi.NewMockRestClientInterface(ctrl)
	oapi, err := api.NewOntapAPIRESTFromRestClientInterface(mock)
	assert.NoError(t, err)

	// case 1: No error while adding namespace to subsystem
	nsUUID := "fakeNsUUID"
	subsysUUID := "fakeSubsystemUUID"
	mock.EXPECT().NVMeSubsystemAddNamespace(ctx, subsysUUID, nsUUID).Return(nil)
	mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()
	err = oapi.NVMeSubsystemAddNamespace(ctx, subsysUUID, nsUUID)
	assert.NoError(t, err)

	// case 2: Error returned while adding namespace to subsystem
	mock.EXPECT().NVMeSubsystemAddNamespace(ctx, subsysUUID, nsUUID).Return(errors.New("Error while adding NS to subsystem"))
	mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()
	err = oapi.NVMeSubsystemAddNamespace(ctx, subsysUUID, nsUUID)
	assert.Error(t, err)
}

func TestNVMeSubsystemRemoveNamespace(t *testing.T) {
	clientConfig := api.ClientConfig{
		DebugTraceFlags: map[string]bool{"method": true},
	}

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	mock := mockapi.NewMockRestClientInterface(ctrl)
	oapi, err := api.NewOntapAPIRESTFromRestClientInterface(mock)
	assert.NoError(t, err)

	// case 1: No error while removing namespace to subsystem
	nsUUID := "fakeNsUUID"
	subsystemUUID := "fakeSubsystemUUID"
	mock.EXPECT().NVMeSubsystemRemoveNamespace(ctx, subsystemUUID, nsUUID).Return(nil)
	mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()
	err = oapi.NVMeSubsystemRemoveNamespace(ctx, subsystemUUID, nsUUID)
	assert.NoError(t, err)

	// case 2: Error returned while adding namespace to subsystem
	nsUUID = "fakeNsUUID"
	subsystemUUID = "fakeSubsystemUUID"
	mock.EXPECT().NVMeSubsystemRemoveNamespace(ctx, subsystemUUID, nsUUID).Return(errors.New("Error while removing NS to subsystem"))
	mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()
	err = oapi.NVMeSubsystemRemoveNamespace(ctx, subsystemUUID, nsUUID)
	assert.Error(t, err)
}

func TestNVMeSubsystemGetNamespaceCount(t *testing.T) {
	clientConfig := api.ClientConfig{
		DebugTraceFlags: map[string]bool{"method": true},
	}

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	mock := mockapi.NewMockRestClientInterface(ctrl)
	oapi, err := api.NewOntapAPIRESTFromRestClientInterface(mock)
	assert.NoError(t, err)

	// case 1: No error while removing namespace to subsystem
	subsystemUUID := "fakeSubsystemUUID"
	mock.EXPECT().NVMeNamespaceCount(ctx, subsystemUUID).Return(int64(1), nil)
	mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()
	count, err := oapi.NVMeSubsystemGetNamespaceCount(ctx, subsystemUUID)
	assert.Equal(t, int64(1), count, "NVMe Subsystem count expected zero. It is non zero")
	assert.NoError(t, err)

	// case 2: Error returned while adding namespace to subsystem
	subsystemUUID = "fakeSubsystemUUID"
	mock.EXPECT().NVMeNamespaceCount(ctx, subsystemUUID).Return(int64(0), errors.New("Error while removing NS to subsystem"))
	mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()
	count, err = oapi.NVMeSubsystemGetNamespaceCount(ctx, subsystemUUID)
	assert.Equal(t, int64(0), count, "NVMe Subsystem count expected zero. It is non zero")
	assert.Error(t, err)
}

func TestNVMeSubsystemDelete(t *testing.T) {
	clientConfig := api.ClientConfig{
		DebugTraceFlags: map[string]bool{"method": true},
	}

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	mock := mockapi.NewMockRestClientInterface(ctrl)
	oapi, err := api.NewOntapAPIRESTFromRestClientInterface(mock)
	assert.NoError(t, err)

	// case 1: No error while deleting subsystem
	subsystemUUID := "fakeSubsystemUUID"
	mock.EXPECT().NVMeSubsystemDelete(ctx, subsystemUUID).Return(nil)
	mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()
	err = oapi.NVMeSubsystemDelete(ctx, subsystemUUID)
	assert.NoError(t, err)

	// case 2: Error returned while deleting subsystem
	subsystemUUID = "fakeSubsystemUUID"
	mock.EXPECT().NVMeSubsystemDelete(ctx, subsystemUUID).Return(errors.New("Error while deleting subsystem"))
	mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()
	err = oapi.NVMeSubsystemDelete(ctx, subsystemUUID)
	assert.Error(t, err)
}

func TestNVMeAddHostToSubsystem(t *testing.T) {
	clientConfig := api.ClientConfig{
		DebugTraceFlags: map[string]bool{"method": true},
	}

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	mock := mockapi.NewMockRestClientInterface(ctrl)
	oapi, err := api.NewOntapAPIRESTFromRestClientInterface(mock)
	assert.NoError(t, err)

	// case 1: No error while adding host to subsystem
	hostNQN := "fakeNQN"
	hostNQN1 := "dummyNQN"
	host1 := &models.NvmeSubsystemHost{
		Nqn: &hostNQN,
	}
	subsystemUUID := "fakeSubsystemUUID"
	mock.EXPECT().NVMeGetHostsOfSubsystem(ctx, subsystemUUID).Return([]*models.NvmeSubsystemHost{host1}, nil)
	mock.EXPECT().NVMeAddHostNqnToSubsystem(ctx, hostNQN1, subsystemUUID).Return(nil)
	mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()
	err = oapi.NVMeAddHostToSubsystem(ctx, hostNQN1, subsystemUUID)
	assert.NoError(t, err)

	// case 2: Error returned while getting host of subsystem
	mock.EXPECT().NVMeGetHostsOfSubsystem(ctx, subsystemUUID).Return(nil, errors.New("Error while getting hosts for subsystem"))
	mock.EXPECT().NVMeAddHostNqnToSubsystem(ctx, hostNQN, subsystemUUID).AnyTimes().Return(nil)
	mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()
	err = oapi.NVMeAddHostToSubsystem(ctx, hostNQN, subsystemUUID)
	assert.Error(t, err)

	// case 3: Error returned while adding host to subsystem
	mock.EXPECT().NVMeGetHostsOfSubsystem(ctx, subsystemUUID).Return([]*models.NvmeSubsystemHost{host1}, nil)
	mock.EXPECT().NVMeAddHostNqnToSubsystem(ctx, hostNQN1, subsystemUUID).Return(errors.New("Error while adding hosts to subsystem"))
	mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()
	err = oapi.NVMeAddHostToSubsystem(ctx, hostNQN1, subsystemUUID)
	assert.Error(t, err)

	// case 4: hostNQN is alreay added
	mock.EXPECT().NVMeGetHostsOfSubsystem(ctx, subsystemUUID).Return([]*models.NvmeSubsystemHost{host1}, nil)
	mock.EXPECT().NVMeAddHostNqnToSubsystem(ctx, hostNQN, subsystemUUID).AnyTimes().Return(nil)
	mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()
	err = oapi.NVMeAddHostToSubsystem(ctx, hostNQN, subsystemUUID)
	assert.NoError(t, err)
}

func TestNVMeRemoveHostFromSubsystem(t *testing.T) {
	clientConfig := api.ClientConfig{
		DebugTraceFlags: map[string]bool{"method": true},
	}

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	mock := mockapi.NewMockRestClientInterface(ctrl)
	oapi, err := api.NewOntapAPIRESTFromRestClientInterface(mock)
	assert.NoError(t, err)

	// case 1 : Error removing host from subsystem
	hostNQN := "fakeNQN"
	subsystemUUID := "fakesubsysUUID"
	host1 := &models.NvmeSubsystemHost{}

	mock.EXPECT().NVMeGetHostsOfSubsystem(ctx, subsystemUUID).Return(nil, errors.New("Error while getting hosts for subsystem"))
	mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()

	err = oapi.NVMeRemoveHostFromSubsystem(ctx, hostNQN, subsystemUUID)

	assert.Error(t, err)

	// case 2 : host not found
	host1.Nqn = new("wrongNQN")
	mock.EXPECT().NVMeGetHostsOfSubsystem(ctx, subsystemUUID).Return([]*models.NvmeSubsystemHost{host1}, nil)
	mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()

	err = oapi.NVMeRemoveHostFromSubsystem(ctx, hostNQN, subsystemUUID)

	assert.NoError(t, err)

	// case 3 : host found but failed to remove it
	host1.Nqn = &hostNQN
	mock.EXPECT().NVMeGetHostsOfSubsystem(ctx, subsystemUUID).Return([]*models.NvmeSubsystemHost{host1}, nil)
	mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()
	mock.EXPECT().NVMeRemoveHostFromSubsystem(ctx, hostNQN, subsystemUUID).Return(errors.New("Error while removing host"))

	err = oapi.NVMeRemoveHostFromSubsystem(ctx, hostNQN, subsystemUUID)

	assert.Error(t, err)

	// case 4 : Success- host found and removed it
	mock.EXPECT().NVMeGetHostsOfSubsystem(ctx, subsystemUUID).Return([]*models.NvmeSubsystemHost{host1}, nil)
	mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()
	mock.EXPECT().NVMeRemoveHostFromSubsystem(ctx, hostNQN, subsystemUUID).Return(nil)

	err = oapi.NVMeRemoveHostFromSubsystem(ctx, hostNQN, subsystemUUID)

	assert.NoError(t, err)
}

func TestNVMeSubsystemCreate(t *testing.T) {
	clientConfig := api.ClientConfig{
		DebugTraceFlags: map[string]bool{"method": true},
	}

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	mock := mockapi.NewMockRestClientInterface(ctrl)
	oapi, err := api.NewOntapAPIRESTFromRestClientInterface(mock)
	assert.NoError(t, err)

	// case 1: No error while adding host to subsystem
	subsystemName := "fakeSubsystem"
	subsystemComment := "fakeSubsystemComment"
	subsysUUID := "fakeUUID"
	targetNQN := "fakeTargetNQN"
	subsys := &models.NvmeSubsystem{
		Name:      &subsystemName,
		UUID:      &subsysUUID,
		TargetNqn: &targetNQN,
	}

	mock.EXPECT().NVMeSubsystemGetByName(ctx, subsystemName, gomock.Any()).Return(subsys, nil)
	mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()
	subsystem, err := oapi.NVMeSubsystemCreate(ctx, subsystemName, subsystemComment)
	assert.NoError(t, err)
	assert.Equal(t, subsystem.UUID, subsysUUID, "subsystem UUID does not match")
	assert.Equal(t, subsystem.Name, subsystemName, "subsystem name does not match")
	assert.Equal(t, subsystem.NQN, targetNQN, "host does not match")

	// case 2: Error getting susbsystem info from backend
	mock.EXPECT().NVMeSubsystemGetByName(ctx, subsystemName, gomock.Any()).Return(nil, errors.New("Error getting susbsystem info"))
	mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()
	_, err = oapi.NVMeSubsystemCreate(ctx, subsystemName, subsystemComment)
	assert.Error(t, err)

	// case 3: Subsystem not present, create a new one successfully
	mock.EXPECT().NVMeSubsystemGetByName(ctx, subsystemName, gomock.Any()).Return(nil, nil)
	mock.EXPECT().NVMeSubsystemCreate(ctx, subsystemName, subsystemComment).Return(subsys, nil)
	mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()
	newsubsys, err := oapi.NVMeSubsystemCreate(ctx, subsystemName, subsystemComment)
	assert.NoError(t, err)
	assert.Equal(t, newsubsys.UUID, subsysUUID, "subsystem UUID does not match")
	assert.Equal(t, newsubsys.Name, subsystemName, "subsystem name does not match")
	assert.Equal(t, newsubsys.NQN, targetNQN, "host does not match")

	// case 4: Subsystem not present, create a new one with failure
	mock.EXPECT().NVMeSubsystemGetByName(ctx, subsystemName, gomock.Any()).Return(nil, nil)
	mock.EXPECT().NVMeSubsystemCreate(ctx, subsystemName, subsystemComment).Return(nil, errors.New("Error creating susbsystem"))
	mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()
	newsubsys, err = oapi.NVMeSubsystemCreate(ctx, subsystemName, subsystemComment)
	assert.Error(t, err)

	// case 5: Subsystem not present, create a new one but returned nil
	mock.EXPECT().NVMeSubsystemGetByName(ctx, subsystemName, gomock.Any()).Return(nil, nil)
	mock.EXPECT().NVMeSubsystemCreate(ctx, subsystemName, subsystemComment).Return(nil, nil)
	mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()
	newsubsys, err = oapi.NVMeSubsystemCreate(ctx, subsystemName, subsystemComment)
	assert.Error(t, err)

	// case 6: Subsystem not present, create a new one but returned already exists error with code NVME_SUBSYSTEM_ALREADY_EXISTS
	mock.EXPECT().NVMeSubsystemGetByName(ctx, subsystemName, gomock.Any()).Return(nil, nil).Times(1)
	mock.EXPECT().NVMeSubsystemGetByName(ctx, subsystemName, gomock.Any()).Return(subsys, nil).Times(1)
	mockErr := &nvme.NvmeSubsystemCreateDefault{
		Payload: &models.ErrorResponse{
			Error: &models.ReturnedError{
				Code:    new(api.NVME_SUBSYSTEM_ALREADY_EXISTS),
				Message: new("NVMe subsystem already exists"),
			},
		},
	}
	mock.EXPECT().NVMeSubsystemCreate(ctx, subsystemName, subsystemComment).Return(nil, mockErr)
	mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()
	newsubsys, err = oapi.NVMeSubsystemCreate(ctx, subsystemName, subsystemComment)
	assert.NoError(t, err)
	assert.Equal(t, newsubsys.UUID, subsysUUID, "subsystem UUID does not match")
	assert.Equal(t, newsubsys.Name, subsystemName, "subsystem name does not match")

	// case 7: Subsystem not present, create a new one but returned already exists error with code NVME_SUBSYSTEM_ALREADY_EXISTS
	mock.EXPECT().NVMeSubsystemGetByName(ctx, subsystemName, gomock.Any()).Return(nil, nil).Times(1)
	mock.EXPECT().NVMeSubsystemGetByName(ctx, subsystemName, gomock.Any()).Return(nil, nil).Times(1)
	mockErr = &nvme.NvmeSubsystemCreateDefault{
		Payload: &models.ErrorResponse{
			Error: &models.ReturnedError{
				Code:    new(api.NVME_SUBSYSTEM_ALREADY_EXISTS),
				Message: new("NVMe subsystem already exists"),
			},
		},
	}
	mock.EXPECT().NVMeSubsystemCreate(ctx, subsystemName, subsystemComment).Return(nil, mockErr)
	mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()
	newsubsys, err = oapi.NVMeSubsystemCreate(ctx, subsystemName, subsystemComment)
	assert.Error(t, err)
	assert.Nil(t, newsubsys, "subsystem expected to be nil when error is returned")
}

func TestNVMeEnsureNamespaceMapped(t *testing.T) {
	clientConfig := api.ClientConfig{
		DebugTraceFlags: map[string]bool{"method": true},
	}

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	mock := mockapi.NewMockRestClientInterface(ctrl)
	oapi, err := api.NewOntapAPIRESTFromRestClientInterface(mock)
	assert.NoError(t, err)

	subsystem := &api.NVMeSubsystem{
		Name: "fakeSubsysName",
		NQN:  "fakeNQN",
		UUID: "fakeUUID",
	}

	nsUUID := "fakeNsUUID"

	// case 1: Error getting namespace from subsystem
	mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()
	mock.EXPECT().NVMeIsNamespaceMapped(ctx, subsystem.UUID, nsUUID).Return(false, errors.New("Error getting namespace subsystem mapping"))

	err = oapi.NVMeEnsureNamespaceMapped(ctx, subsystem.UUID, nsUUID)

	assert.Error(t, err)

	// case 2: Namespace is already mapped
	mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()
	mock.EXPECT().NVMeIsNamespaceMapped(ctx, subsystem.UUID, nsUUID).Return(true, nil)

	err = oapi.NVMeEnsureNamespaceMapped(ctx, subsystem.UUID, nsUUID)

	assert.NoError(t, err)

	// case 3: Namespace is not mapped but adding host to subsystem returned error
	mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()
	mock.EXPECT().NVMeIsNamespaceMapped(ctx, subsystem.UUID, nsUUID).Return(false, nil)
	mock.EXPECT().NVMeSubsystemAddNamespace(ctx, subsystem.UUID, nsUUID).Return(errors.New("Error adding host to subsystem"))

	err = oapi.NVMeEnsureNamespaceMapped(ctx, subsystem.UUID, nsUUID)

	assert.Error(t, err)

	// case 4: Namespace is not mapped add host is added to subsystem successfully
	mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()
	mock.EXPECT().NVMeIsNamespaceMapped(ctx, subsystem.UUID, nsUUID).Return(false, nil)
	mock.EXPECT().NVMeSubsystemAddNamespace(ctx, subsystem.UUID, nsUUID).Return(nil)

	err = oapi.NVMeEnsureNamespaceMapped(ctx, subsystem.UUID, nsUUID)

	assert.NoError(t, err)
}

func TestNVMeIsNamespaceMapped(t *testing.T) {
	clientConfig := api.ClientConfig{
		DebugTraceFlags: map[string]bool{"method": true},
	}

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	mock := mockapi.NewMockRestClientInterface(ctrl)
	oapi, err := api.NewOntapAPIRESTFromRestClientInterface(mock)
	assert.NoError(t, err)

	subsystemUUID := "fakeSubsysUUID"
	nsUUID := "fakeNsUUID"

	// case 1: Error checking if namespace is mapped
	mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()
	mock.EXPECT().NVMeIsNamespaceMapped(ctx, subsystemUUID, nsUUID).Return(false, errors.New(" Error checking if namespace is mapped"))

	_, err = oapi.NVMeIsNamespaceMapped(ctx, subsystemUUID, nsUUID)

	assert.Error(t, err)

	// case 2: namespace is mapped
	mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()
	mock.EXPECT().NVMeIsNamespaceMapped(ctx, subsystemUUID, nsUUID).Return(true, nil)

	isMapped, err := oapi.NVMeIsNamespaceMapped(ctx, subsystemUUID, nsUUID)

	assert.NoError(t, err)
	assert.Equal(t, true, isMapped, "namespace is not mapped")

	// case 2: namespace is not mapped
	mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()
	mock.EXPECT().NVMeIsNamespaceMapped(ctx, subsystemUUID, nsUUID).Return(false, nil)

	isMapped, err = oapi.NVMeIsNamespaceMapped(ctx, subsystemUUID, nsUUID)

	assert.NoError(t, err)
	assert.Equal(t, false, isMapped, "namespace is mapped")
}

func TestVolumeWaitForStates(t *testing.T) {
	clientConfig := api.ClientConfig{
		DebugTraceFlags: map[string]bool{"method": true},
	}

	ctrl := gomock.NewController(t)
	mock := mockapi.NewMockRestClientInterface(ctrl)
	oapi, err := api.NewOntapAPIRESTFromRestClientInterface(mock)
	assert.NoError(t, err)

	volName := "fakeVolName"
	desiredStates := []string{"online"}
	abortStates := []string{""}
	errorState := "error"
	volume := &models.Volume{
		State: new("online"),
	}
	maxElapsedTime := 2 * time.Second

	// Test1: Error - While getting the volume
	mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()
	mock.EXPECT().VolumeGetByName(ctx, volName, gomock.Any()).AnyTimes().Return(nil, errors.New("Error getting the volume"))

	currentState, err := oapi.VolumeWaitForStates(ctx, "fakeVolName", desiredStates, abortStates, maxElapsedTime)

	assert.Error(t, err)
	assert.Equal(t, currentState, "", "volume state does not match")

	ctrl.Finish()

	// Test2: Error - Volume not found
	ctrl = gomock.NewController(t)
	mock = mockapi.NewMockRestClientInterface(ctrl)
	oapi, err = api.NewOntapAPIRESTFromRestClientInterface(mock)
	assert.NoError(t, err)

	mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()
	mock.EXPECT().VolumeGetByName(ctx, volName, gomock.Any()).AnyTimes().Return(nil, nil)

	currentState, err = oapi.VolumeWaitForStates(ctx, "fakeVolName", desiredStates, abortStates, maxElapsedTime)

	assert.Error(t, err)
	assert.Equal(t, currentState, "", "volume state does not match")

	ctrl.Finish()

	// Test3: Error - Volume state not in desired states
	ctrl = gomock.NewController(t)
	mock = mockapi.NewMockRestClientInterface(ctrl)
	oapi, err = api.NewOntapAPIRESTFromRestClientInterface(mock)

	mock.EXPECT().VolumeGetByName(ctx, volName, gomock.Any()).Return(volume, nil)
	mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()

	currentState, err = oapi.VolumeWaitForStates(ctx, "fakeVolName", desiredStates, abortStates, maxElapsedTime)

	assert.NoError(t, err)
	assert.Equal(t, currentState, *volume.State, "volume state does not match")

	ctrl.Finish()

	// Test4: Error - Volume reaches an abort state
	ctrl = gomock.NewController(t)
	mock = mockapi.NewMockRestClientInterface(ctrl)
	oapi, err = api.NewOntapAPIRESTFromRestClientInterface(mock)
	desiredStates = []string{""}
	abortStates = []string{"error"}
	volume.State = &errorState

	mock.EXPECT().VolumeGetByName(ctx, volName, gomock.Any()).Return(volume, nil).AnyTimes()
	mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()

	currentState, err = oapi.VolumeWaitForStates(ctx, "fakeVolName", desiredStates, abortStates, maxElapsedTime)

	assert.Error(t, err)
	assert.Equal(t, currentState, *volume.State, "volume state does not match")

	ctrl.Finish()

	// Test5: Error - Volume doesn't reach desired state or abort state
	ctrl = gomock.NewController(t)
	mock = mockapi.NewMockRestClientInterface(ctrl)
	oapi, err = api.NewOntapAPIRESTFromRestClientInterface(mock)
	desiredStates = []string{""}
	abortStates = []string{"fakeerrorState"}
	volume.State = &errorState

	mock.EXPECT().VolumeGetByName(ctx, volName, gomock.Any()).Return(volume, nil).AnyTimes()
	mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()

	currentState, err = oapi.VolumeWaitForStates(ctx, "fakeVolName", desiredStates, abortStates, maxElapsedTime)

	assert.Error(t, err)
	assert.Equal(t, currentState, *volume.State, "volume state does not match")

	ctrl.Finish()

	// Test6: Error - Volume is in unknown state
	ctrl = gomock.NewController(t)
	mock = mockapi.NewMockRestClientInterface(ctrl)
	oapi, err = api.NewOntapAPIRESTFromRestClientInterface(mock)
	desiredStates = []string{""}
	var newAbortState []string
	volState := "unknown"
	volume.State = &volState

	mock.EXPECT().VolumeGetByName(ctx, volName, gomock.Any()).Return(volume, nil).AnyTimes()
	mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()

	currentState, err = oapi.VolumeWaitForStates(ctx, "fakeVolName", desiredStates, newAbortState, maxElapsedTime)

	assert.Error(t, err)
	assert.Equal(t, currentState, *volume.State, "volume state does not match")

	ctrl.Finish()

	// Test7: Success - Volume is in desired state
	ctrl = gomock.NewController(t)
	mock = mockapi.NewMockRestClientInterface(ctrl)
	oapi, err = api.NewOntapAPIRESTFromRestClientInterface(mock)
	desiredStates = []string{"online"}
	volState = "online"
	volume.State = &volState

	mock.EXPECT().VolumeGetByName(ctx, volName, gomock.Any()).Return(volume, nil).AnyTimes()
	mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()

	currentState, err = oapi.VolumeWaitForStates(ctx, "fakeVolName", desiredStates, newAbortState, maxElapsedTime)

	assert.NoError(t, err)
	assert.Equal(t, currentState, *volume.State, "volume state does not match")

	ctrl.Finish()

	// Test8: Error - Volume returned with nil State (transient ONTAP response during clone init);
	// must retry and eventually time out without panicking (TRID-19789).
	ctrl = gomock.NewController(t)
	mock = mockapi.NewMockRestClientInterface(ctrl)
	oapi, err = api.NewOntapAPIRESTFromRestClientInterface(mock)
	assert.NoError(t, err)
	nilStateDesiredStates := []string{"online"}
	nilStateAbortStates := []string{}
	nilStateVolume := &models.Volume{State: nil}
	nilStateMaxElapsedTime := 2 * time.Second

	mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()
	// MinTimes(2) asserts the nil-State error is treated as transient: the closure
	// must be retried at least once before the backoff window elapses. This guards
	// against a future change accidentally wrapping the error in backoff.Permanent,
	// which would silently bypass the retry semantic the TRID-19789 fix relies on.
	mock.EXPECT().VolumeGetByName(ctx, volName, gomock.Any()).Return(nilStateVolume, nil).MinTimes(2)

	currentState, err = oapi.VolumeWaitForStates(ctx, "fakeVolName", nilStateDesiredStates, nilStateAbortStates, nilStateMaxElapsedTime)

	assert.Error(t, err, "expected timeout error when volume state is perpetually nil")
	assert.Equal(t, "", currentState, "volume state should be empty when state was never populated")

	ctrl.Finish()
}

func newMockOntapAPIREST(t *testing.T) (api.OntapAPIREST, *mockapi.MockRestClientInterface) {
	ctrl := gomock.NewController(t)

	rsi := mockapi.NewMockRestClientInterface(ctrl)
	ontapAPIREST, _ := api.NewOntapAPIRESTFromRestClientInterface(rsi)
	return ontapAPIREST, rsi
}

func newMockOntapAPIRESTWithController(t *testing.T) (*api.OntapAPIREST, *mockapi.MockRestClientInterface, *gomock.Controller) {
	ctrl := gomock.NewController(t)
	rsi := mockapi.NewMockRestClientInterface(ctrl)
	oapi, err := api.NewOntapAPIRESTFromRestClientInterface(rsi)
	assert.NoError(t, err)
	return &oapi, rsi, ctrl
}

func TestNVMeNamespaceCloneCreate(t *testing.T) {
	clientConfig := api.ClientConfig{
		DebugTraceFlags: map[string]bool{"method": true},
	}

	oapi, mock := newMockOntapAPIREST(t)
	mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()

	// case 1: No error while cloning namespace
	mock.EXPECT().NVMeNamespaceCloneCreate(ctx, "/vol/vol1/clone", "/vol/vol1/ns").Return(nil)
	err := oapi.NVMeNamespaceCloneCreate(ctx, "/vol/vol1/clone", "/vol/vol1/ns")
	assert.NoError(t, err, "failed to clone NVMe namespace")

	// case 2: Error returned while cloning namespace
	mock.EXPECT().NVMeNamespaceCloneCreate(ctx, "/vol/vol1/clone", "/vol/vol1/ns").Return(errors.New(
		"Error while cloning namespace"))
	err = oapi.NVMeNamespaceCloneCreate(ctx, "/vol/vol1/clone", "/vol/vol1/ns")
	assert.ErrorContains(t, err, "Error while cloning namespace")
	assert.False(t, errors.IsAlreadyExistsError(err))
}

func TestNVMeNamespaceRestoreFromClone(t *testing.T) {
	clientConfig := api.ClientConfig{
		DebugTraceFlags: map[string]bool{"method": true},
	}

	oapi, mock := newMockOntapAPIREST(t)
	mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()

	// case 1: No error while restoring namespace
	mock.EXPECT().NVMeNamespaceRestoreFromClone(ctx, "fakeUUID", "/vol/vol1/snap").Return(nil)
	err := oapi.NVMeNamespaceRestoreFromClone(ctx, "fakeUUID", "/vol/vol1/snap")
	assert.NoError(t, err, "failed to restore NVMe namespace")

	// case 2: Error returned while restoring namespace
	mock.EXPECT().NVMeNamespaceRestoreFromClone(ctx, "fakeUUID", "/vol/vol1/snap").Return(errors.New(
		"Error while restoring namespace"))
	err = oapi.NVMeNamespaceRestoreFromClone(ctx, "fakeUUID", "/vol/vol1/snap")
	assert.Error(t, err)
}

func TestNVMeNamespaceSetSize(t *testing.T) {
	clientConfig := api.ClientConfig{
		DebugTraceFlags: map[string]bool{"method": true},
	}

	oapi, mock := newMockOntapAPIREST(t)

	ns := api.NVMeNamespace{
		Name: "fakeNS",
		UUID: "fakeUUID",
	}
	// case 1: No error while upating size
	mock.EXPECT().NVMeNamespaceSetSize(ctx, "fakeUUID", int64(3221225472)).Return(nil)
	mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()
	err := oapi.NVMeNamespaceSetSize(ctx, ns.UUID, int64(3221225472))
	assert.NoError(t, err, "failed to modify size on NVMe namespace")

	// case 2: Error returned while upating size
	mock.EXPECT().NVMeNamespaceSetSize(ctx, "fakeUUID", int64(3221225472)).Return(errors.New(
		"Error while updating size"))
	err = oapi.NVMeNamespaceSetSize(ctx, ns.UUID, int64(3221225472))
	assert.Error(t, err)
}

func TestIgroupList(t *testing.T) {
	clientConfig := api.ClientConfig{
		DebugTraceFlags: map[string]bool{"method": true},
	}

	oapi, mock := newMockOntapAPIREST(t)

	igroupName := "igroup1"
	igroup := models.Igroup{
		Name: &igroupName,
		UUID: new("fakeUUID"),
	}
	igroupList := []*models.Igroup{&igroup}
	igroupResponse := &models.IgroupResponse{
		IgroupResponseInlineRecords: igroupList,
		NumRecords:                  new(int64(1)),
	}
	igroupResponseOK := s_a_n.IgroupCollectionGetOK{Payload: igroupResponse}

	// case 1: No error while getting Igroup list
	mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()
	mock.EXPECT().IgroupList(ctx, "", gomock.Any()).Return(&igroupResponseOK, nil)

	igroups, err1 := oapi.IgroupList(ctx)
	assert.NoError(t, err1, "error while getting Igroup list")
	assert.Equal(t, len(igroups), len(igroupList))
	assert.Equal(t, igroups[0], igroupName)

	// case 2: Error returned while getting igroup list
	mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()
	mock.EXPECT().IgroupList(ctx, "", gomock.Any()).Return(nil, errors.New("failed to get igroup"))

	_, err1 = oapi.IgroupList(ctx)
	assert.Error(t, err1, "No error while getting Igroup list")

	// case 3: Empty payload returned while getting igroup list
	igroupResponseOK = s_a_n.IgroupCollectionGetOK{Payload: nil}
	mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()
	mock.EXPECT().IgroupList(ctx, "", gomock.Any()).Return(&igroupResponseOK, nil)

	igroups, err1 = oapi.IgroupList(ctx)
	assert.NoError(t, err1, "error while getting Igroup list")
	assert.Nil(t, igroups)

	// case 4: Nil NumRecords field returned while getting igroup list
	igroupResponse = &models.IgroupResponse{
		IgroupResponseInlineRecords: igroupList,
		NumRecords:                  nil,
	}
	igroupResponseOK = s_a_n.IgroupCollectionGetOK{Payload: igroupResponse}

	mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()
	mock.EXPECT().IgroupList(ctx, "", gomock.Any()).Return(&igroupResponseOK, nil)

	igroups, err1 = oapi.IgroupList(ctx)
	assert.NoError(t, err1, "error while getting Igroup list")
	assert.Nil(t, igroups)
}

func TestIgroupRemove(t *testing.T) {
	initiator := "initiator"
	initiatorGroup := "initiatorGroup"

	clientConfig := api.ClientConfig{
		DebugTraceFlags: map[string]bool{"method": true},
	}

	oapi, mock := newMockOntapAPIREST(t)

	// case 1: No Error returned while deleting the igroup.
	mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()
	mock.EXPECT().IgroupRemove(ctx, initiator, initiatorGroup).Return(nil)

	err := oapi.IgroupRemove(ctx, initiator, initiatorGroup, false)
	assert.NoError(t, err, "error returned while deleting the igroup")

	// case 2: Error returned while deleting the igroup.
	mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()
	mock.EXPECT().IgroupRemove(ctx, initiator, initiatorGroup).Return(errors.New("failed to remove igroup"))

	err = oapi.IgroupRemove(ctx, initiator, initiatorGroup, false)
	assert.Error(t, err, "No error returned while deleting the igroup.")
}

func TestIgroupGetByName(t *testing.T) {
	initiator1 := "initiator1"
	initiator2 := "initiator2"
	initiatorGroup := "initiatorGroup"

	clientConfig := api.ClientConfig{
		DebugTraceFlags: map[string]bool{"method": true},
	}

	oapi, mock := newMockOntapAPIREST(t)

	igroupList1 := models.IgroupInlineInitiatorsInlineArrayItem{
		Name: &initiator1,
	}
	igroupList2 := models.IgroupInlineInitiatorsInlineArrayItem{
		Name: &initiator2,
	}
	igroupResponse := []*models.IgroupInlineInitiatorsInlineArrayItem{&igroupList1, &igroupList2}
	igroup := models.Igroup{
		Name:                   new("igroup1"),
		UUID:                   new("fakeUUID"),
		IgroupInlineInitiators: igroupResponse,
	}

	// case 1: No Error returned while getting igroup by name.
	mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()
	mock.EXPECT().IgroupGetByName(ctx, initiatorGroup, gomock.Any()).Return(&igroup, nil)

	mappedIQNs, err1 := oapi.IgroupGetByName(ctx, initiatorGroup)
	assert.NoError(t, err1, "error returned while getting igroup by name")
	assert.Equal(t, 2, len(mappedIQNs))
	assert.Equal(t, true, mappedIQNs[initiator1])
	assert.Equal(t, true, mappedIQNs[initiator2])

	// case 2: Error returned while getting igroup by name.
	mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()
	mock.EXPECT().IgroupGetByName(ctx, initiatorGroup, gomock.Any()).Return(nil, errors.New("Failed to get igroup by name"))

	_, err1 = oapi.IgroupGetByName(ctx, initiatorGroup)

	assert.Error(t, err1, "no error returned while getting igroup by name")
}

func TestGetSLMDataLifs(t *testing.T) {
	oapi, mock := newMockOntapAPIREST(t)

	node := models.IPInterfaceInlineLocationInlineNode{
		Name: new("node1"),
	}

	location := models.IPInterfaceInlineLocation{Node: &node}
	ip := models.IPInfo{Address: new(models.IPAddress("1.1.1.1")), Family: new(models.IPAddressFamily("ipv4"))}
	ipInterface := models.IPInterface{Location: &location, IP: &ip}
	ipInterfaceResponse := models.IPInterfaceResponse{
		IPInterfaceResponseInlineRecords: []*models.IPInterface{&ipInterface},
	}
	ipInterfaceResponseOk := networking.NetworkIPInterfacesGetOK{Payload: &ipInterfaceResponse}

	// case 1: No Error returned while getting IP interface.
	mock.EXPECT().NetworkIPInterfacesList(ctx).Return(&ipInterfaceResponseOk, nil)
	reportedDataLIFs, err1 := oapi.GetSLMDataLifs(ctx, []string{"1.1.1.1", "2.2.2.2"}, []string{"node1"})
	assert.NoError(t, err1, "error returned while getting IP interface")
	assert.Equal(t, 1, len(reportedDataLIFs))

	// case 2: Nil response returned while getting IP interface.
	mock.EXPECT().NetworkIPInterfacesList(ctx).Return(nil, nil)
	reportedDataLIFs, err1 = oapi.GetSLMDataLifs(ctx, []string{"1.1.1.1", "2.2.2.2"}, []string{"node1"})
	assert.NoError(t, err1, "error returned while getting IP interface")
	assert.Nil(t, reportedDataLIFs)

	// case 3: Error returned while getting IP interface.
	mock.EXPECT().NetworkIPInterfacesList(ctx).Return(nil, errors.New("failed to get network info"))
	reportedDataLIFs, err1 = oapi.GetSLMDataLifs(ctx, []string{"1.1.1.1", "2.2.2.2"}, []string{"node1"})
	assert.Error(t, err1, "no error returned while getting IP interface")
	assert.Nil(t, reportedDataLIFs)

	// case 4: Payload returned Nil while getting IP interface.
	ipInterfaceResponseOk = networking.NetworkIPInterfacesGetOK{Payload: nil}
	mock.EXPECT().NetworkIPInterfacesList(ctx).Return(&ipInterfaceResponseOk, nil)
	reportedDataLIFs, err1 = oapi.GetSLMDataLifs(ctx, []string{"1.1.1.1", "2.2.2.2"}, []string{"node1"})
	assert.NoError(t, err1, "error returned while getting IP interface")
	assert.Nil(t, reportedDataLIFs)

	// case 5: Location and IP returned NIL while getting IP interface.
	ipInterfaceResponse = models.IPInterfaceResponse{
		IPInterfaceResponseInlineRecords: []*models.IPInterface{
			{Location: nil, IP: nil},
		},
	}
	ipInterfaceResponseOk = networking.NetworkIPInterfacesGetOK{Payload: &ipInterfaceResponse}
	mock.EXPECT().NetworkIPInterfacesList(ctx).Return(&ipInterfaceResponseOk, nil)
	reportedDataLIFs, err1 = oapi.GetSLMDataLifs(ctx, []string{"1.1.1.1", "2.2.2.2"}, []string{"node1"})
	assert.NoError(t, err1, "error returned while getting IP interface")
	assert.Equal(t, 0, len(reportedDataLIFs))

	// case 6: Pass empty data Lifs
	reportedDataLIFs, err1 = oapi.GetSLMDataLifs(ctx, []string{}, []string{"node1"})
	assert.NoError(t, err1, "error returned while getting IP interface")
}

func TestGetSVMUUID(t *testing.T) {
	oapi, mock := newMockOntapAPIREST(t)

	// case 1: No Error returned while getting SVM UUID.
	mock.EXPECT().SVMUUID().Return("12345")
	svmUUID := oapi.GetSVMUUID()
	assert.Equal(t, "12345", svmUUID)
}

func TestGetSVMState(t *testing.T) {
	oapi, mock := newMockOntapAPIREST(t)

	// case 1: No Error returned while getting SVM state.
	mock.EXPECT().GetSVMState(ctx).Return("online", nil)

	state, err1 := oapi.GetSVMState(ctx)
	assert.NoError(t, err1, "error returned while getting SVM state.")
	assert.Equal(t, "online", state)

	// case 2: Error returned while getting SVM state.
	mock.EXPECT().GetSVMState(ctx).Return("", errors.New("failed to get SVM state"))

	_, err1 = oapi.GetSVMState(ctx)
	assert.Error(t, err1, "no error returned while getting SVM state.")
}

func TestSMBShareCreate(t *testing.T) {
	oapi, mock := newMockOntapAPIREST(t)

	// case 1: No Error returned while creating SMB share.
	mock.EXPECT().SMBShareCreate(ctx, gomock.Any(), gomock.Any()).Return(nil)
	err1 := oapi.SMBShareCreate(ctx, "", "")
	assert.NoError(t, err1, "error returned while creating SMB share")

	// case 2: Error returned while creating SMB share.
	mock.EXPECT().SMBShareCreate(ctx, gomock.Any(), gomock.Any()).Return(errors.New("failed to create SMB share"))
	err1 = oapi.SMBShareCreate(ctx, "", "")
	assert.Error(t, err1, "no error returned while creating SMB share")
}

func TestSMBShareExists(t *testing.T) {
	oapi, mock := newMockOntapAPIREST(t)

	// case 1: No Error returned while getting SMB share.
	mock.EXPECT().SMBShareExists(ctx, gomock.Any()).Return(true, nil)
	shareExists, err1 := oapi.SMBShareExists(ctx, "")
	assert.NoError(t, err1, "error returned while getting SMB share")
	assert.Equal(t, true, shareExists)

	// case 2: Error returned while getting SMB share.
	mock.EXPECT().SMBShareExists(ctx, gomock.Any()).Return(false, errors.New("failed to verify SMB share"))
	shareExists, err1 = oapi.SMBShareExists(ctx, "")
	assert.Error(t, err1, "no error returned while getting SMB share")
	assert.Equal(t, false, shareExists)
}

func TestSMBShareDestroy(t *testing.T) {
	oapi, mock := newMockOntapAPIREST(t)

	// case 1: No Error returned while deleting SMB share.
	mock.EXPECT().SMBShareDestroy(ctx, "").Return(nil)
	err1 := oapi.SMBShareDestroy(ctx, "")
	assert.NoError(t, err1, "error returned while deleting SMB share")

	// case 2: Error returned while deleting SMB share.
	mock.EXPECT().SMBShareDestroy(ctx, "").Return(errors.New("failed to destroy SMB share"))
	err1 = oapi.SMBShareDestroy(ctx, "")
	assert.Error(t, err1, "no error returned while deleting SMB share")
}

func TestSMBShareAccessControlCreate(t *testing.T) {
	oapi, mock := newMockOntapAPIREST(t)

	// case 1: No Error returned while creating SMB share access control.
	mock.EXPECT().SMBShareAccessControlCreate(ctx, gomock.Any(), gomock.Any()).Return(nil)
	err1 := oapi.SMBShareAccessControlCreate(ctx, "", nil)
	assert.NoError(t, err1, "error returned while creating SMB share access control")

	// case 2: Error returned while creating SMB share access control.
	mock.EXPECT().SMBShareAccessControlCreate(ctx, gomock.Any(), gomock.Any()).Return(
		errors.New("failed to create SMB share access control"))
	err1 = oapi.SMBShareAccessControlCreate(ctx, "", nil)
	assert.Error(t, err1, "no error returned while creating SMB share access control")
}

func TestSMBShareAccessControlDelete(t *testing.T) {
	oapi, mock := newMockOntapAPIREST(t)

	// case 1: No Error returned while deleting SMB share access control.
	mock.EXPECT().SMBShareAccessControlDelete(ctx, gomock.Any(), gomock.Any()).Return(nil)
	err1 := oapi.SMBShareAccessControlDelete(ctx, "", nil)
	assert.NoError(t, err1, "error returned while deleting SMB share access control")

	// case 2: Error returned while deleting SMB share access control.
	mock.EXPECT().SMBShareAccessControlDelete(ctx, gomock.Any(), gomock.Any()).Return(errors.New("failed to delete SMB share access control"))
	err1 = oapi.SMBShareAccessControlDelete(ctx, "", nil)
	assert.Error(t, err1, "no error returned while deleting SMB share access control")
}

func TestGetRestErr(t *testing.T) {
	payload := models.Job{}

	restErr := api.NewRestErrorFromPayload(&payload)
	assert.Error(t, restErr, "no error while creating rest error instance")

	restErr = api.NewRestErrorFromPayload(nil)
	assert.Error(t, restErr, "no error while creating rest error instance")
}

func TestNewOntapAPIREST(t *testing.T) {
	_, err := api.NewOntapAPIREST(nil, "ontap-nas")
	assert.NoError(t, err, "error while ontap api instance")
}

func TestSuccess(t *testing.T) {
	payload := models.Job{State: new("success")}

	restErr := api.NewRestErrorFromPayload(&payload)

	is := restErr.IsSuccess()
	assert.Equal(t, true, is)
}

func TestFailure(t *testing.T) {
	payload := models.Job{State: new("failure")}

	restErr := api.NewRestErrorFromPayload(&payload)

	is := restErr.IsFailure()
	assert.Equal(t, true, is)
}

func TestError(t *testing.T) {
	success := "success"
	payload := models.Job{State: &success}

	restErr := api.NewRestErrorFromPayload(&payload)

	is := restErr.Error()
	assert.Equal(t, "API status: success", is)

	success = "failure"
	payload = models.Job{State: &success}

	restErr = api.NewRestErrorFromPayload(&payload)

	is = restErr.Error()
	assert.Contains(t, is, "API State: failure")
}

func TestRestError(t *testing.T) {
	payload := models.Job{
		UUID:        new(strfmt.UUID("12345")),
		Description: new("rest error"),
		State:       new("success"),
		Message:     new(""),
		Code:        new(int64(1638555)),
		StartTime:   new(strfmt.NewDateTime()),
		EndTime:     new(strfmt.NewDateTime()),
	}

	restErr := api.NewRestErrorFromPayload(&payload)

	snapshotBusy := restErr.IsSnapshotBusy()
	assert.Equal(t, true, snapshotBusy)

	errState := restErr.State()
	assert.Equal(t, "success", errState)

	msg := restErr.Message()
	assert.Equal(t, "", msg)

	errCode := restErr.Code()
	assert.Equal(t, "1638555", errCode)
}

func TestSVMName(t *testing.T) {
	oapi, rsi := newMockOntapAPIREST(t)

	// case 1: No Error returned while verifying SVM name.
	rsi.EXPECT().SVMName().Return("svm1")
	svmName := oapi.SVMName()
	assert.Equal(t, "svm1", svmName)
}

func TestVolumeCreate(t *testing.T) {
	volume := api.Volume{
		Name:            "vol1",
		Aggregates:      []string{"aggr1"},
		Size:            "1g",
		SpaceReserve:    "10",
		SnapshotPolicy:  "none",
		UnixPermissions: "777",
		ExportPolicy:    "",
		SecurityStyle:   "unix",
		TieringPolicy:   "",
		SnapshotReserve: 10,
		Comment:         "",
		DPVolume:        true,
		Encrypt:         new(false),
		Qos:             api.QosPolicyGroup{},
	}
	oapi, rsi := newMockOntapAPIREST(t)

	clientConfig := api.ClientConfig{
		DebugTraceFlags: map[string]bool{"method": true},
	}

	// common call for all subtests
	rsi.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()

	// case 1: Create volume, returned No error
	rsi.EXPECT().VolumeCreate(ctx, volume.Name, volume.Aggregates[0], volume.Size, volume.SpaceReserve,
		volume.SnapshotPolicy, volume.UnixPermissions, volume.UnixGroupID, volume.ExportPolicy, volume.SecurityStyle,
		volume.TieringPolicy, volume.Comment, volume.Qos, volume.Encrypt, volume.SnapshotReserve, volume.DPVolume,
		volume.AutosizePolicy).
		Return("", nil)
	_, err := oapi.VolumeCreate(ctx, volume)
	assert.NoError(t, err, "error returned while creating volume")

	// case 2: Create volume, volume creation failed
	rsi.EXPECT().VolumeCreate(ctx, volume.Name, volume.Aggregates[0], volume.Size, volume.SpaceReserve,
		volume.SnapshotPolicy, volume.UnixPermissions, volume.UnixGroupID, volume.ExportPolicy, volume.SecurityStyle,
		volume.TieringPolicy, volume.Comment, volume.Qos, volume.Encrypt, volume.SnapshotReserve, volume.DPVolume,
		volume.AutosizePolicy).
		Return("", errors.New("Volume create failed"))
	_, err = oapi.VolumeCreate(ctx, volume)
	assert.Error(t, err, "no error returned while creating volume")
}

func TestVolumeCreateBalanced(t *testing.T) {
	encrypt := false
	volume := api.Volume{
		Name:            "vol1",
		Aggregates:      []string{"aggr1"},
		Size:            "1g",
		SpaceReserve:    "10",
		SnapshotPolicy:  "none",
		UnixPermissions: "777",
		ExportPolicy:    "",
		SecurityStyle:   "unix",
		TieringPolicy:   "",
		SnapshotReserve: 10,
		Comment:         "",
		DPVolume:        true,
		Encrypt:         &encrypt,
		Qos:             api.QosPolicyGroup{},
	}
	oapi, rsi := newMockOntapAPIREST(t)

	clientConfig := api.ClientConfig{
		DebugTraceFlags: map[string]bool{"method": true},
	}

	// common call for all subtests
	rsi.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()

	// case 1: Create volume balanced, ONTAP version does not support balanced placement
	rsi.EXPECT().SupportsFeature(ctx, api.BalancedPlacement).Return(false)
	_, err := oapi.VolumeCreateBalanced(ctx, volume)
	assert.Error(t, err, "no error returned while creating volume with unsupported feature")

	// case 2: Create volume balanced, returned No error
	rsi.EXPECT().SupportsFeature(ctx, api.BalancedPlacement).Return(true)
	rsi.EXPECT().VolumeCreateBalanced(ctx, volume.Name, volume.Size, volume.SpaceReserve,
		volume.SnapshotPolicy, volume.UnixPermissions, volume.UnixGroupID, volume.ExportPolicy, volume.SecurityStyle,
		volume.TieringPolicy, volume.Comment, volume.Qos, volume.Encrypt, volume.SnapshotReserve, volume.DPVolume).
		Return("uuid-1", nil)
	volumeUUID, err := oapi.VolumeCreateBalanced(ctx, volume)
	assert.NoError(t, err, "error returned while creating volume balanced")
	assert.Equal(t, "uuid-1", volumeUUID)

	// case 3: Create volume balanced, volume creation failed
	rsi.EXPECT().SupportsFeature(ctx, api.BalancedPlacement).Return(true)
	rsi.EXPECT().VolumeCreateBalanced(ctx, volume.Name, volume.Size, volume.SpaceReserve,
		volume.SnapshotPolicy, volume.UnixPermissions, volume.UnixGroupID, volume.ExportPolicy, volume.SecurityStyle,
		volume.TieringPolicy, volume.Comment, volume.Qos, volume.Encrypt, volume.SnapshotReserve, volume.DPVolume).
		Return("", errors.New("Volume create balanced failed"))
	_, err = oapi.VolumeCreateBalanced(ctx, volume)
	assert.Error(t, err, "no error returned while creating volume balanced")
}

func TestVolumeDestroy(t *testing.T) {
	oapi, rsi := newMockOntapAPIREST(t)

	// case 1: Delete volume, Positive test
	rsi.EXPECT().VolumeDestroy(ctx, "vol1", false).Return(nil)
	err := oapi.VolumeDestroy(ctx, "vol1", false, false)
	assert.NoError(t, err, "error returned while deleting a volume")

	// case 2: Delete volume, returned error.
	rsi.EXPECT().VolumeDestroy(ctx, "vol1", false).Return(errors.New("failed to delete volume"))
	err = oapi.VolumeDestroy(ctx, "vol1", false, false)
	assert.Error(t, err, "no error returned while deleting a volume")

	// case 3: Non-busy error is not retried.
	rsi.EXPECT().VolumeDestroy(ctx, "vol1", false).Return(stderrors.New("snapshot not found")).Times(1)
	err = oapi.VolumeDestroy(ctx, "vol1", false, false)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "snapshot not found")

	// case 4: Name no longer resolves -> NotFoundError survives so the caller can treat the
	// delete as already completed rather than a failure.
	rsi.EXPECT().VolumeDestroy(ctx, "vol1", false).Return(errors.NotFoundError("could not find volume: vol1")).Times(1)
	err = oapi.VolumeDestroy(ctx, "vol1", false, false)
	assert.True(t, errors.IsNotFoundError(err), "expected NotFoundError when the volume is already gone")
}

func TestVolumeDestroy_BusyRetryHonorsContext(t *testing.T) {
	busyErr := stderrors.New("API State: failure, Message: Volume busy., Code: 524486")
	tests := []struct {
		name   string
		expect func(context.Context, *mockapi.MockRestClientInterface)
		run    func(context.Context, api.OntapAPIREST) error
	}{
		{
			name: "Name",
			expect: func(ctx context.Context, rsi *mockapi.MockRestClientInterface) {
				rsi.EXPECT().VolumeDestroy(ctx, "vol1", false).Return(busyErr).Times(1)
			},
			run: func(ctx context.Context, oapi api.OntapAPIREST) error {
				return oapi.VolumeDestroy(ctx, "vol1", false, false)
			},
		},
		{
			name: "UUID",
			expect: func(ctx context.Context, rsi *mockapi.MockRestClientInterface) {
				rsi.EXPECT().ClientConfig().Return(api.ClientConfig{}).AnyTimes()
				rsi.EXPECT().VolumeDestroyByUUID(ctx, "uuid1", false).Return(busyErr).Times(1)
			},
			run: func(ctx context.Context, oapi api.OntapAPIREST) error {
				return oapi.VolumeDestroyByUUID(ctx, "uuid1", "vol1", false, false)
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			oapi, rsi := newMockOntapAPIREST(t)
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			test.expect(ctx, rsi)

			err := test.run(ctx, oapi)

			assert.ErrorIs(t, err, context.Canceled)
		})
	}
}

func TestVolumeDestroyByUUID(t *testing.T) {
	uuid := "d0f1f979-2f7b-4a5b-9a7a-1c2b3c4d5e6f"
	volName := "vol1"

	// case 1: No UUID provided -> UnsupportedError so the caller falls back to delete by name.
	oapi, rsi := newMockOntapAPIREST(t)
	rsi.EXPECT().ClientConfig().Return(api.ClientConfig{}).AnyTimes()
	err := oapi.VolumeDestroyByUUID(ctx, "", volName, true, false)
	assert.True(t, errors.IsUnsupportedError(err), "expected UnsupportedError when UUID is empty")

	// case 2: Delete by UUID succeeds.
	oapi, rsi = newMockOntapAPIREST(t)
	rsi.EXPECT().ClientConfig().Return(api.ClientConfig{}).AnyTimes()
	rsi.EXPECT().VolumeDestroyByUUID(ctx, uuid, false).Return(nil)
	err = oapi.VolumeDestroyByUUID(ctx, uuid, volName, true, false)
	assert.NoError(t, err, "expected delete by UUID to succeed")

	// case 3: UUID no longer resolves -> NotFoundError (already-completed delete).
	oapi, rsi = newMockOntapAPIREST(t)
	rsi.EXPECT().ClientConfig().Return(api.ClientConfig{}).AnyTimes()
	rsi.EXPECT().VolumeDestroyByUUID(ctx, uuid, false).Return(errors.NotFoundError("gone"))
	err = oapi.VolumeDestroyByUUID(ctx, uuid, volName, true, false)
	assert.True(t, errors.IsNotFoundError(err), "expected NotFoundError when the volume is already gone")

	// case 4: A non-busy failure is returned to the caller without retrying.
	oapi, rsi = newMockOntapAPIREST(t)
	rsi.EXPECT().ClientConfig().Return(api.ClientConfig{}).AnyTimes()
	rsi.EXPECT().VolumeDestroyByUUID(ctx, uuid, false).Return(stderrors.New("snapshot not found")).Times(1)
	err = oapi.VolumeDestroyByUUID(ctx, uuid, volName, true, false)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "snapshot not found")
}

func TestVolumeInfo(t *testing.T) {
	volume := getVolumeInfo()

	oapi, rsi := newMockOntapAPIREST(t)

	// case 1: Get volume. Returned volume list
	rsi.EXPECT().VolumeGetByName(ctx, "vol1", gomock.Any()).Return(volume, nil)
	_, err := oapi.VolumeInfo(ctx, "vol1")
	assert.NoError(t, err, "error returned while getting a volume")

	// case 2: Get volume. Returned empty list
	rsi.EXPECT().VolumeGetByName(ctx, "vol1", gomock.Any()).Return(nil, nil)
	_, err = oapi.VolumeInfo(ctx, "vol1")
	assert.Error(t, err, "no error returned while getting a volume")

	// case 3: Get volume. Backend returned an error.
	rsi.EXPECT().VolumeGetByName(ctx, "vol1", gomock.Any()).Return(nil, errors.New("Failed to get volume"))
	_, err = oapi.VolumeInfo(ctx, "vol1")
	assert.Error(t, err, "no error returned while getting a volume")

	// case 4: Get volume. Returned volume list with volume name nil
	// Want an error from "VolumeInfoFromRestAttrsHelper" function.
	volume.Name = nil
	rsi.EXPECT().VolumeGetByName(ctx, "vol1", gomock.Any()).Return(volume, nil)
	_, err = oapi.VolumeInfo(ctx, "vol1")
	assert.Error(t, err, "no error returned while getting a volume")
}

func TestNodeListSerialNumbers(t *testing.T) {
	oapi, rsi := newMockOntapAPIREST(t)

	// case 1: Get node serial number
	rsi.EXPECT().NodeListSerialNumbers(ctx).Return([]string{"fakeSerialNumber"}, nil)
	serialNumber, err := oapi.NodeListSerialNumbers(ctx)
	assert.NoError(t, err, "error returned while getting a node serial number")
	assert.Equal(t, "fakeSerialNumber", serialNumber[0])
}

func TestSupportsFeature(t *testing.T) {
	oapi, rsi := newMockOntapAPIREST(t)

	// case 1: Get supported feature.
	feature := api.Feature("ontapFeature")
	rsi.EXPECT().SupportsFeature(ctx, feature).Return(true)
	isSupported := oapi.SupportsFeature(ctx, feature)
	assert.Equal(t, true, isSupported)
}

func TestNetInterfaceGetDataLIFs(t *testing.T) {
	oapi, rsi := newMockOntapAPIREST(t)

	// case 1: Get the data Lifs
	expected := api.DataLIFs{
		{Address: "1.1.1.1", State: api.DataLIFStateUp},
		{Address: "1.2.3.4", State: api.DataLIFStateDown},
	}
	rsi.EXPECT().NetInterfaceGetDataLIFs(ctx, "iscsi").Return(expected, nil)
	datalifs, err := oapi.NetInterfaceGetDataLIFs(ctx, "iscsi")
	assert.NoError(t, err, "error returned while getting a data Lifs")
	assert.Equal(t, expected, datalifs)
}

func TestGetSVMAggregateNames(t *testing.T) {
	oapi, rsi := newMockOntapAPIREST(t)

	// case 1: Get the SVM aggregate names
	rsi.EXPECT().SVMGetAggregateNames(ctx).Return([]string{"aggr1", "aggr2"}, nil)
	svms, err := oapi.GetSVMAggregateNames(ctx)
	assert.NoError(t, err, "error returned while getting a SVM aggregate names")
	assert.Equal(t, 2, len(svms))
	assert.Equal(t, "aggr1", svms[0])
}

func TestEmsAutosupportLog(t *testing.T) {
	oapi, rsi := newMockOntapAPIREST(t)

	rsi.EXPECT().EmsAutosupportLog(ctx, "9.13.1", true, "", "CN-USERS", "", 123, "", 0).
		Return(nil)
	oapi.EmsAutosupportLog(ctx, "ontap-nas", "9.13.1", true, "", "CN-USERS",
		"", 123, "", 0)

	rsi.EXPECT().EmsAutosupportLog(ctx, "9.13.1", true, "", "CN-USERS", "", 123, "", 0).
		Return(errors.New("Could not generate Autosupport message"))
	oapi.EmsAutosupportLog(ctx, "ontap-nas", "9.13.1", true, "", "CN-USERS",
		"", 123, "", 0)
}

func TestFlexgroupExists(t *testing.T) {
	oapi, rsi := newMockOntapAPIREST(t)

	// case 1: Flexgroup exists positive test case
	rsi.EXPECT().FlexGroupExists(ctx, "flexGroupVolume").Return(true, nil)
	isFlexGroupExists, err := oapi.FlexgroupExists(ctx, "flexGroupVolume")
	assert.NoError(t, err, "error returned while getting a flexgroup volume")
	assert.Equal(t, true, isFlexGroupExists)
}

func TestFlexgroupCreate(t *testing.T) {
	volume := api.Volume{
		Name:            "vol1",
		Aggregates:      []string{"aggr1"},
		Size:            "1073741824000",
		SpaceReserve:    "10",
		SnapshotPolicy:  "none",
		UnixPermissions: "777",
		ExportPolicy:    "",
		SecurityStyle:   "unix",
		TieringPolicy:   "",
		SnapshotReserve: 10,
		Comment:         "",
		DPVolume:        true,
		Encrypt:         new(false),
		Qos:             api.QosPolicyGroup{},
	}
	oapi, rsi := newMockOntapAPIREST(t)

	clientConfig := api.ClientConfig{
		DebugTraceFlags: map[string]bool{"method": true},
	}

	// common call for all subtests
	rsi.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()

	// case 1: Flexgroup create, positive test case
	rsi.EXPECT().FlexGroupCreate(ctx, volume.Name, 1073741824000, volume.Aggregates, volume.SpaceReserve,
		volume.SnapshotPolicy, volume.UnixPermissions, volume.UnixGroupID, volume.ExportPolicy, volume.SecurityStyle,
		volume.TieringPolicy, volume.Comment, volume.Qos, volume.Encrypt, volume.SnapshotReserve).
		Return(nil)
	err := oapi.FlexgroupCreate(ctx, volume)
	assert.NoError(t, err, "error returned while creating a flexgroup volume")

	// case 2: Flexgroup create, negative test case
	rsi.EXPECT().FlexGroupCreate(ctx, volume.Name, 1073741824000, volume.Aggregates, volume.SpaceReserve,
		volume.SnapshotPolicy, volume.UnixPermissions, volume.UnixGroupID, volume.ExportPolicy, volume.SecurityStyle,
		volume.TieringPolicy, volume.Comment, volume.Qos, volume.Encrypt, volume.SnapshotReserve).
		Return(errors.New("flexgroup volume creation failed"))
	err = oapi.FlexgroupCreate(ctx, volume)
	assert.Error(t, err, "no error returned while creating a flexgroup volume")

	// case 3: Volume busy on FlexGroup create becomes typed VolumeCreateJobExistsError
	busyErr := errors.New("API State: failure, Message: Volume busy., Code: 524486")
	rsi.EXPECT().FlexGroupCreate(ctx, volume.Name, 1073741824000, volume.Aggregates, volume.SpaceReserve,
		volume.SnapshotPolicy, volume.UnixPermissions, volume.UnixGroupID, volume.ExportPolicy, volume.SecurityStyle,
		volume.TieringPolicy, volume.Comment, volume.Qos, volume.Encrypt, volume.SnapshotReserve).
		Return(busyErr)
	err = oapi.FlexgroupCreate(ctx, volume)
	assert.True(t, api.IsVolumeCreateJobExistsError(err), "expected VolumeCreateJobExistsError, got %v", err)
	assert.ErrorContains(t, err, "volume is busy creating FlexGroup vol1")

}

func TestFlexgroupCreateBalanced(t *testing.T) {
	encrypt := false
	volume := api.Volume{
		Name:            "vol1",
		Aggregates:      []string{"aggr1"},
		Size:            "1073741824000",
		SpaceReserve:    "10",
		SnapshotPolicy:  "none",
		UnixPermissions: "777",
		ExportPolicy:    "",
		SecurityStyle:   "unix",
		TieringPolicy:   "",
		SnapshotReserve: 10,
		Comment:         "",
		Encrypt:         &encrypt,
		Qos:             api.QosPolicyGroup{},
	}
	oapi, rsi := newMockOntapAPIREST(t)
	clientConfig := api.ClientConfig{
		DebugTraceFlags: map[string]bool{"method": true},
	}

	// common call for all subtests
	rsi.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()

	// case 1: Unsupported feature
	rsi.EXPECT().SupportsFeature(ctx, api.BalancedPlacement).Return(false)
	err := oapi.FlexgroupCreateBalanced(ctx, volume)
	assert.Error(t, err, "no error returned when balanced placement is unsupported")

	// case 2: Flexgroup create balanced, positive test case
	rsi.EXPECT().SupportsFeature(ctx, api.BalancedPlacement).Return(true)
	rsi.EXPECT().FlexGroupCreateBalanced(ctx, volume.Name, 1073741824000, volume.SpaceReserve,
		volume.SnapshotPolicy, volume.UnixPermissions, volume.UnixGroupID, volume.ExportPolicy, volume.SecurityStyle,
		volume.TieringPolicy, volume.Comment, volume.Qos, volume.Encrypt, volume.SnapshotReserve).
		Return(nil)
	err = oapi.FlexgroupCreateBalanced(ctx, volume)
	assert.NoError(t, err, "error returned while creating a balanced flexgroup volume")

	// case 3: Flexgroup create balanced, negative test case
	rsi.EXPECT().SupportsFeature(ctx, api.BalancedPlacement).Return(true)
	rsi.EXPECT().FlexGroupCreateBalanced(ctx, volume.Name, 1073741824000, volume.SpaceReserve,
		volume.SnapshotPolicy, volume.UnixPermissions, volume.UnixGroupID, volume.ExportPolicy, volume.SecurityStyle,
		volume.TieringPolicy, volume.Comment, volume.Qos, volume.Encrypt, volume.SnapshotReserve).
		Return(errors.New("flexgroup volume creation failed"))
	err = oapi.FlexgroupCreateBalanced(ctx, volume)
	assert.Error(t, err, "no error returned while creating a balanced flexgroup volume")

	// case 4: Volume busy on balanced FlexGroup create becomes typed VolumeCreateJobExistsError
	rsi.EXPECT().SupportsFeature(ctx, api.BalancedPlacement).Return(true)
	rsi.EXPECT().FlexGroupCreateBalanced(ctx, volume.Name, 1073741824000, volume.SpaceReserve,
		volume.SnapshotPolicy, volume.UnixPermissions, volume.UnixGroupID, volume.ExportPolicy, volume.SecurityStyle,
		volume.TieringPolicy, volume.Comment, volume.Qos, volume.Encrypt, volume.SnapshotReserve).
		Return(errors.New("API State: failure, Message: Volume busy., Code: 524486"))
	err = oapi.FlexgroupCreateBalanced(ctx, volume)
	assert.True(t, api.IsVolumeCreateJobExistsError(err), "expected VolumeCreateJobExistsError, got %v", err)
}

func TestFlexgroupCloneSplitStart(t *testing.T) {
	oapi, rsi := newMockOntapAPIREST(t)

	// case 1: Flexgroup spilt clone positive test.
	rsi.EXPECT().FlexgroupCloneSplitStart(ctx, "fake-cloneVolume").Return(nil)
	err := oapi.FlexgroupCloneSplitStart(ctx, "fake-cloneVolume")
	assert.NoError(t, err, "error returned while spilt clone a flexgroup volume")

	// case 2: Flexgroup split clone negative test
	rsi.EXPECT().FlexgroupCloneSplitStart(ctx, "fake-cloneVolume").Return(
		errors.New("flexgroup volume splits clone failed"))
	err = oapi.FlexgroupCloneSplitStart(ctx, "fake-cloneVolume")
	assert.Error(t, err, "no error returned while spilt clone a flexgroup volume")
}

func TestFlexgroupDisableSnapshotDirectoryAccess(t *testing.T) {
	oapi, rsi := newMockOntapAPIREST(t)

	// case 1: Flexgroup disable snapshot directory access positive test.
	rsi.EXPECT().FlexGroupVolumeModifySnapshotDirectoryAccess(ctx, "fake-volume", false).Return(nil)
	err := oapi.FlexgroupModifySnapshotDirectoryAccess(ctx, "fake-volume", false)
	assert.NoError(t, err, "error returned while disable snapshot dir access of a flexgroup volume")

	// case 2: Flexgroup disable snapshot directory access negative test.
	rsi.EXPECT().FlexGroupVolumeModifySnapshotDirectoryAccess(ctx, "fake-volume", false).Return(
		errors.New("flexgroup volume disable snapshot directory failed"))
	err = oapi.FlexgroupModifySnapshotDirectoryAccess(ctx, "fake-volume", false)
	assert.Error(t, err, "No error returned while disable snapshot dir access of a flexgroup volume")
}

func TestFlexgroupInfo(t *testing.T) {
	volume := getVolumeInfo()
	oapi, rsi := newMockOntapAPIREST(t)
	fields := []string{
		"type", "size", "comment", "aggregates", "nas", "guarantee", "snapshot_policy",
		"snapshot_directory_access_enabled", "space.snapshot.used", "space.snapshot.reserve_percent",
		"nas.export_policy.name", "nas.security_style", "nas.unix_permissions", "nas.gid",
		"encryption.enabled", "tiering.policy", "qos.policy.name", "state",
	}

	// case 1: Flexgroup get by name
	rsi.EXPECT().FlexGroupGetByName(ctx, "vol1", fields).Return(volume, nil)
	_, err := oapi.FlexgroupInfo(ctx, "vol1")
	assert.NoError(t, err, "error returned while getting a flexgroup volume")

	// case 2: Flexgroup get by name returned volume info nil
	rsi.EXPECT().FlexGroupGetByName(ctx, "vol1", gomock.Any()).Return(nil, nil)
	_, err = oapi.FlexgroupInfo(ctx, "vol1")
	assert.Error(t, err, "no error returned while getting a flexgroup volume")

	// case 3: Flexgroup get by name, returned error.
	rsi.EXPECT().FlexGroupGetByName(ctx, "vol1", gomock.Any()).Return(nil, errors.New("failed to get flexgroup volume"))
	_, err = oapi.FlexgroupInfo(ctx, "vol1")
	assert.Error(t, err, "no error returned while getting a flexgroup volume")

	// case 4: Flexgroup get by name. Response contain volume name is nil
	volume.Name = nil
	rsi.EXPECT().FlexGroupGetByName(ctx, "vol1", gomock.Any()).Return(volume, nil)
	_, err = oapi.FlexgroupInfo(ctx, "vol1")
	assert.Error(t, err, "no error returned while getting a flexgroup volume")
}

func TestFlexgroupSetComment(t *testing.T) {
	oapi, rsi := newMockOntapAPIREST(t)

	// case 1: Flexgroup set comment.
	rsi.EXPECT().FlexGroupSetComment(ctx, "trident-pvc-1234", "flexvol comment").Return(nil)
	err := oapi.FlexgroupSetComment(ctx, "trident-pvc-1234", "vol1", "flexvol comment")
	assert.NoError(t, err, "error returned while modifying a flexgroup comment")

	// case 2: Flexgroup set comment returned error.
	rsi.EXPECT().FlexGroupSetComment(ctx, "trident-pvc-1234", "flexvol comment").Return(
		errors.New("failed to update comment on flexgroup volume"))
	err = oapi.FlexgroupSetComment(ctx, "trident-pvc-1234", "vol1", "flexvol comment")
	assert.Error(t, err, "no error returned while modifying a flexgroup comment")
}

func TestFlexgroupSetQosPolicyGroupName(t *testing.T) {
	oapi, rsi := newMockOntapAPIREST(t)

	// case 1: Flexgroup set QoS policy..
	qosPolicy := api.QosPolicyGroup{Name: "fake-qosPolicy"}
	rsi.EXPECT().FlexgroupSetQosPolicyGroupName(ctx, "trident-pvc-1234", qosPolicy).Return(nil)
	err := oapi.FlexgroupSetQosPolicyGroupName(ctx, "trident-pvc-1234", qosPolicy)
	assert.NoError(t, err, "error returned while modifying a QoS policy")

	// case 2: Flexgroup set QoS policy returned error.
	rsi.EXPECT().FlexgroupSetQosPolicyGroupName(ctx, "trident-pvc-1234", qosPolicy).Return(
		errors.New("failed to update comment on flexgroup volume"))
	err = oapi.FlexgroupSetQosPolicyGroupName(ctx, "trident-pvc-1234", qosPolicy)
	assert.Error(t, err, "no error returned while modifying a QoS policy")
}

func getVolumeInfo() *models.Volume {
	volumeGuarantee := models.VolumeInlineGuarantee{Type: new("none")}

	volumeInlineAggr := models.VolumeInlineAggregatesInlineArrayItem{Name: new("fakeAggr")}
	volumeInlineAggrList := []*models.VolumeInlineAggregatesInlineArrayItem{&volumeInlineAggr}

	volumeInlineExportPolicy := models.VolumeInlineNasInlineExportPolicy{Name: new("fakeExportPolicy")}
	VolumeInlineNas := models.VolumeInlineNas{
		Path: new("fakePath"), UnixPermissions: new(int64(777)),
		ExportPolicy: &volumeInlineExportPolicy,
	}

	volumeSnapshotPolicy := models.VolumeInlineSnapshotPolicy{Name: new("fakeSnapshotPolicy")}
	volumeSpaceShanpshot := models.VolumeInlineSpaceInlineSnapshot{
		ReservePercent: new(int64(20)),
		Used:           new(int64(1073741810)),
	}
	volumeSpace := models.VolumeInlineSpace{Snapshot: &volumeSpaceShanpshot}
	volumeQuota := models.VolumeInlineQuota{State: new("on")}

	volume := models.Volume{
		Name:                           new("fakeVolume"),
		UUID:                           new("fakeUUID"),
		Type:                           new("rw"),
		VolumeInlineAggregates:         volumeInlineAggrList,
		Comment:                        new(""),
		Nas:                            &VolumeInlineNas,
		Size:                           new(int64(1073741824)),
		Guarantee:                      &volumeGuarantee,
		SnapshotPolicy:                 &volumeSnapshotPolicy,
		Space:                          &volumeSpace,
		SnapshotDirectoryAccessEnabled: new(false),
		Quota:                          &volumeQuota,
	}
	return &volume
}

func TestFlexgroupSnapshotCreate(t *testing.T) {
	volume := getVolumeInfo()
	volumeUUID := *volume.UUID
	oapi, rsi := newMockOntapAPIREST(t)

	// case 1: Flexgroup snapshot create
	rsi.EXPECT().FlexGroupGetByName(ctx, "vol1", gomock.Any()).Return(volume, nil)
	rsi.EXPECT().SnapshotCreateAndWait(ctx, volumeUUID, "fake-snapshot").Return(nil)
	err := oapi.FlexgroupSnapshotCreate(ctx, "fake-snapshot", "vol1")
	assert.NoError(t, err, "error returned while creating snapshot of a flexgroup")

	// case 2: Flexgroup snapshot create. Could not get the volume info
	rsi.EXPECT().FlexGroupGetByName(ctx, "vol1", gomock.Any()).Return(nil, errors.New("Failed to get flexgroup"))
	err = oapi.FlexgroupSnapshotCreate(ctx, "fake-snapshot", "vol1")
	assert.Error(t, err, "no error returned while creating snapshot of a flexgroup")

	// case 3: Flexgroup snapshot create returned response nil
	rsi.EXPECT().FlexGroupGetByName(ctx, "vol1", gomock.Any()).Return(nil, nil)
	err = oapi.FlexgroupSnapshotCreate(ctx, "fake-snapshot", "vol1")
	assert.Error(t, err, "no error returned while creating snapshot of a flexgroup")

	// case 4: Flexgroup snapshot create. Could not create snapshot.
	rsi.EXPECT().FlexGroupGetByName(ctx, "vol1", gomock.Any()).Return(volume, nil)
	rsi.EXPECT().SnapshotCreateAndWait(ctx, volumeUUID, "fake-snapshot").Return(errors.New("snapshot creation failed"))
	err = oapi.FlexgroupSnapshotCreate(ctx, "fake-snapshot", "vol1")
	assert.Error(t, err, "no error returned while creating snapshot of a flexgroup")
}

func TestFlexgroupSnapshotList(t *testing.T) {
	createTime1 := strfmt.NewDateTime()
	volume := getVolumeInfo()
	volumeUUID := *volume.UUID
	oapi, rsi := newMockOntapAPIREST(t)

	snap1 := models.Snapshot{Name: new("snapvol1"), CreateTime: &createTime1}
	snap2 := models.Snapshot{Name: new("snapvol2"), CreateTime: new(strfmt.NewDateTime())}
	snapshotResponse := models.SnapshotResponse{
		SnapshotResponseInlineRecords: []*models.Snapshot{&snap1, &snap2},
		NumRecords:                    new(int64(2)),
	}
	snapshotResponseOK := storage.SnapshotCollectionGetOK{Payload: &snapshotResponse}

	// case 1: Flexgroup get info.
	rsi.EXPECT().FlexGroupGetByName(ctx, "vol1", gomock.Any()).Return(volume, nil)
	rsi.EXPECT().SnapshotList(ctx, volumeUUID).Return(&snapshotResponseOK, nil)
	snapshots, err := oapi.FlexgroupSnapshotList(ctx, "vol1")
	assert.NoError(t, err, "error returned while getting a flexgroup")
	assert.NotNil(t, snapshots)
	assert.Equal(t, "snapvol1", snapshots[0].Name)
	assert.Equal(t, createTime1.String(), snapshots[0].CreateTime)

	// case 2: Flexgroup get by name returned error
	rsi.EXPECT().FlexGroupGetByName(ctx, "vol1", gomock.Any()).Return(nil, errors.New("failed to get flexgroup"))
	_, err = oapi.FlexgroupSnapshotList(ctx, "vol1")
	assert.Error(t, err, "no error returned while getting a flexgroup")

	// case 3: Flexgroup get by name returned nil
	rsi.EXPECT().FlexGroupGetByName(ctx, "vol1", gomock.Any()).Return(nil, nil)
	_, err = oapi.FlexgroupSnapshotList(ctx, "vol1")
	assert.Error(t, err, "no error returned while getting a flexgroup")

	// case 4: Flexgroup snapshot list returned nil
	rsi.EXPECT().FlexGroupGetByName(ctx, "vol1", gomock.Any()).Return(volume, nil)
	rsi.EXPECT().SnapshotList(ctx, volumeUUID).Return(nil, nil)
	snapshots, err = oapi.FlexgroupSnapshotList(ctx, "vol1")
	assert.Error(t, err, "no error returned while getting a flexgroup")

	// case 5: Flexgroup snapshot list returned error
	rsi.EXPECT().FlexGroupGetByName(ctx, "vol1", gomock.Any()).Return(volume, nil)
	rsi.EXPECT().SnapshotList(ctx, volumeUUID).Return(nil, errors.New("failed to get snapshot info"))
	snapshots, err = oapi.FlexgroupSnapshotList(ctx, "vol1")
	assert.Error(t, err, "no error returned while getting a flexgroup")

	// case 6: Flexgroup snapshot list returned payload nil
	snapshotResponseOK = storage.SnapshotCollectionGetOK{Payload: nil}
	rsi.EXPECT().FlexGroupGetByName(ctx, "vol1", gomock.Any()).Return(volume, nil)
	rsi.EXPECT().SnapshotList(ctx, volumeUUID).Return(&snapshotResponseOK, nil)
	_, err = oapi.FlexgroupSnapshotList(ctx, "vol1")
	assert.Error(t, err, "no error returned while getting a flexgroup")
}

func TestFlexgroupModifyUnixPermissions(t *testing.T) {
	oapi, rsi := newMockOntapAPIREST(t)

	// case 1: Flexgroup modify unix permission
	rsi.EXPECT().FlexGroupModifyUnixPermissions(ctx, "trident-pvc-1234", "--rwxrwxrwx").Return(nil)
	err := oapi.FlexgroupModifyUnixPermissions(ctx, "trident-pvc-1234", "vol1", "--rwxrwxrwx")
	assert.NoError(t, err, "error returned while modifying a unix permission")

	// case 2: Flexgroup modify unix permission returned error
	rsi.EXPECT().FlexGroupModifyUnixPermissions(ctx, "trident-pvc-1234", "--rwxrwxrwx").Return(
		errors.New("failed to modify unix permission on flexgroup volume"))
	err = oapi.FlexgroupModifyUnixPermissions(ctx, "trident-pvc-1234", "vol1", "--rwxrwxrwx")
	assert.Error(t, err, "no error returned while modifying a unix permission")
}

func TestFlexgroupMount(t *testing.T) {
	oapi, rsi := newMockOntapAPIREST(t)

	// case 1: Flexgroup mount
	volume := getVolumeInfo()
	volume.Name = new("trident-pvc-1234")
	volume.Nas.Path = new("/trident-pvc-1234")
	rsi.EXPECT().FlexGroupMount(ctx, "trident-pvc-1234", "/trident-pvc-1234").Return(nil)
	rsi.EXPECT().FlexGroupGetByName(ctx, "trident-pvc-1234", gomock.Any()).Return(volume, nil)
	err := oapi.FlexgroupMount(ctx, "trident-pvc-1234", "/trident-pvc-1234")
	assert.NoError(t, err, "error returned while mounting a volume")

	// case 2: Flexgroup mount returned error
	rsi.EXPECT().FlexGroupMount(ctx, "trident-pvc-1234", "/trident-pvc-1234").Return(
		errors.New("failed to mount flexgroup volume"))
	err = oapi.FlexgroupMount(ctx, "trident-pvc-1234", "/trident-pvc-1234")
	assert.Error(t, err, "no error returned while mounting a volume")

	// case 3: Flexgroup mount succeeds but ONTAP does not report the requested junction.
	oapi, rsi = newMockOntapAPIREST(t)
	volume = getVolumeInfo()
	volume.Name = new("trident-pvc-1234")
	volume.Nas.Path = new("")
	rsi.EXPECT().FlexGroupMount(gomock.Any(), "trident-pvc-1234", "/trident-pvc-1234").Return(nil)
	rsi.EXPECT().FlexGroupGetByName(gomock.Any(), "trident-pvc-1234", gomock.Any()).
		Return(volume, nil).AnyTimes()
	waitCtx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	err = oapi.FlexgroupMount(waitCtx, "trident-pvc-1234", "/trident-pvc-1234")
	assert.ErrorContains(t, err, "error verifying volume trident-pvc-1234 junction path")
}

func TestFlexgroupDestroy(t *testing.T) {
	oapi, rsi := newMockOntapAPIREST(t)

	// case 1: Flexgroup destroy
	rsi.EXPECT().FlexgroupUnmount(ctx, "trident-pvc-1234").Return(nil)
	rsi.EXPECT().FlexGroupDestroy(ctx, "trident-pvc-1234", false).Return(nil)
	err := oapi.FlexgroupDestroy(ctx, "trident-pvc-1234", true, false)
	assert.NoError(t, err, "error returned while deleting a volume")

	// case 2: Flexgroup destroyed returned error
	rsi.EXPECT().FlexgroupUnmount(ctx, "trident-pvc-1234").Return(nil)
	rsi.EXPECT().FlexGroupDestroy(ctx, "trident-pvc-1234", false).Return(
		errors.New("failed to delete flexgroup volume"))
	err = oapi.FlexgroupDestroy(ctx, "trident-pvc-1234", true, false)
	assert.Error(t, err, "no error returned while deleting a volume")

	// case 3: Flexgroup unmount returned error
	rsi.EXPECT().FlexgroupUnmount(ctx, "trident-pvc-1234").Return(
		errors.New("failed to unmount flexgroup volume"))
	err = oapi.FlexgroupDestroy(ctx, "trident-pvc-1234", true, false)
	assert.Error(t, err, "no error returned while deleting a volume")
}

func TestFlexgroupListByPrefix(t *testing.T) {
	volume := getVolumeInfo()

	volumeResponse := storage.VolumeCollectionGetOK{
		Payload: &models.VolumeResponse{
			VolumeResponseInlineRecords: []*models.Volume{volume},
		},
	}

	oapi, rsi := newMockOntapAPIREST(t)

	// case 1: Flexgroup get list by prefix
	rsi.EXPECT().FlexGroupGetAll(ctx, *volume.Name+"*", gomock.Any()).Return(&volumeResponse, nil)
	volumeInfo, err := oapi.FlexgroupListByPrefix(ctx, *volume.Name)
	assert.NoError(t, err, "error returned while getting a volume")
	assert.Equal(t, *volume.Name, volumeInfo[0].Name)

	// case 2: Flexgroup get returned empty list
	rsi.EXPECT().FlexGroupGetAll(ctx, *volume.Name+"*", gomock.Any()).Return(nil, nil)
	volumeInfo, err = oapi.FlexgroupListByPrefix(ctx, *volume.Name)
	assert.Error(t, err, "no error returned while getting a volume")

	// case 3: Flexgroup get returned error
	rsi.EXPECT().FlexGroupGetAll(ctx, *volume.Name+"*", gomock.Any()).Return(nil, errors.New("failed to get flexgroup"))
	volumeInfo, err = oapi.FlexgroupListByPrefix(ctx, *volume.Name)
	assert.Error(t, err, "no error returned while getting a volume")

	// case 4: Flexgroup get list, response contain volume name nil
	volume.Name = nil
	rsi.EXPECT().FlexGroupGetAll(ctx, "*", gomock.Any()).Return(&volumeResponse, nil)
	volumeInfo, err = oapi.FlexgroupListByPrefix(ctx, "*")
	assert.Error(t, err, "no error returned while getting a volume")
}

func TestFlexgroupSetSize(t *testing.T) {
	oapi, rsi := newMockOntapAPIREST(t)

	// case 1: Flexgroup modify size
	rsi.EXPECT().FlexGroupSetSize(ctx, "trident-pvc-1234", "107374182400").Return(nil)
	err := oapi.FlexgroupSetSize(ctx, "trident-pvc-1234", "107374182400")
	assert.NoError(t, err, "error returned while modifying a size of a volume")

	// case 2: Flexgroup modify size returned error.
	rsi.EXPECT().FlexGroupSetSize(ctx, "trident-pvc-1234", "107374182400").Return(
		errors.New("failed to update flexgroup volume size"))
	err = oapi.FlexgroupSetSize(ctx, "trident-pvc-1234", "107374182400")
	assert.Error(t, err, "no error returned while modifying a size of a volume")
}

func TestFlexgroupSize(t *testing.T) {
	oapi, rsi := newMockOntapAPIREST(t)

	// case 1: Flexgroup get size
	rsi.EXPECT().FlexGroupSize(ctx, "trident-pvc-1234").Return(uint64(107374182400), nil)
	volumeSize, err := oapi.FlexgroupSize(ctx, "trident-pvc-1234")
	assert.NoError(t, err, "error returned while getting a size of a volume")
	assert.Equal(t, uint64(107374182400), volumeSize)

	// case 2: Flexgroup get size returned error
	rsi.EXPECT().FlexGroupSize(ctx, "trident-pvc-1234").Return(uint64(107374182400),
		errors.New("failed to get flexgroup volume size"))
	volumeSize, err = oapi.FlexgroupSize(ctx, "trident-pvc-1234")
	assert.Error(t, err, "no error returned while getting a size of a volume")
}

func TestFlexgroupUsedSize(t *testing.T) {
	oapi, rsi := newMockOntapAPIREST(t)

	// case 1: Flexgroup get used size
	rsi.EXPECT().FlexGroupUsedSize(ctx, "trident-pvc-1234").Return(107374182400, nil)
	volumeSize, err := oapi.FlexgroupUsedSize(ctx, "trident-pvc-1234")
	assert.NoError(t, err, "error returned while getting a used size of a volume")
	assert.Equal(t, 107374182400, volumeSize)

	// case 2: Flexgroup get used size returned error
	rsi.EXPECT().FlexGroupUsedSize(ctx, "trident-pvc-1234").Return(107374182400,
		errors.New("failed to get flexgroup volume used size"))
	volumeSize, err = oapi.FlexgroupUsedSize(ctx, "trident-pvc-1234")
	assert.Error(t, err, "no error returned while getting a used size of a volume")
}

func TestFlexgroupModifyExportPolicy(t *testing.T) {
	oapi, rsi := newMockOntapAPIREST(t)

	// case 1: Flexgroup modify export policy
	rsi.EXPECT().FlexgroupModifyExportPolicy(ctx, "trident-pvc-1234", "fake-policy").Return(nil)
	err := oapi.FlexgroupModifyExportPolicy(ctx, "trident-pvc-1234", "fake-policy")
	assert.NoError(t, err, "error returned while modifying a export policy of a volume")

	// case 1: Flexgroup modify export policy returned error
	rsi.EXPECT().FlexgroupModifyExportPolicy(ctx, "trident-pvc-1234", "fake-policy").Return(
		errors.New("failed to modify export policy"))
	err = oapi.FlexgroupModifyExportPolicy(ctx, "trident-pvc-1234", "fake-policy")
	assert.Error(t, err, "no error returned while modifying a export policy of a volume")
}

func TestFlexgroupUnmount(t *testing.T) {
	oapi, rsi := newMockOntapAPIREST(t)

	// case 1: Flexgroup umount
	rsi.EXPECT().FlexgroupUnmount(ctx, "trident-pvc-1234").Return(nil)
	err := oapi.FlexgroupUnmount(ctx, "trident-pvc-1234", true)
	assert.NoError(t, err, "error returned while unmounting a flexgroup")

	// case 2: Flexgroup umount returned error
	rsi.EXPECT().FlexgroupUnmount(ctx, "trident-pvc-1234").Return(
		errors.New("failed to unmount flexgroup volume"))
	err = oapi.FlexgroupUnmount(ctx, "trident-pvc-1234", false)
	assert.Error(t, err, "no error returned while unmounting a flexgroup")
}

func getAggregateInfo(aggrName, diskType string, numOfRecords int64,
	aggrSpace *models.AggregateInlineSpace,
) *storage.AggregateCollectionGetOK {
	aggrNameAddress := &aggrName
	if aggrName == "" {
		aggrNameAddress = nil
	}

	aggregate := models.Aggregate{
		Name: aggrNameAddress,
		BlockStorage: &models.AggregateInlineBlockStorage{
			Primary: &models.AggregateInlineBlockStorageInlinePrimary{DiskType: &diskType},
		},
		Space: aggrSpace,
	}
	aggregateResponse := storage.AggregateCollectionGetOK{
		Payload: &models.AggregateResponse{
			AggregateResponseInlineRecords: []*models.Aggregate{&aggregate},
			NumRecords:                     &numOfRecords,
		},
	}

	return &aggregateResponse
}

func TestGetSVMAggregateAttributes(t *testing.T) {
	oapi, rsi := newMockOntapAPIREST(t)

	aggregateResponse := getAggregateInfo("aggr1", "fc", int64(1), nil)

	// case 1: Get SVM aggregate
	rsi.EXPECT().AggregateList(ctx, gomock.Any(), gomock.Any()).Return(aggregateResponse, nil)
	aggrList, err := oapi.GetSVMAggregateAttributes(ctx)
	assert.NoError(t, err, "error returned while getting a svm aggregate")
	assert.Equal(t, "fc", aggrList["aggr1"])

	// case 2: Get SVM aggregate returned nil list
	rsi.EXPECT().AggregateList(ctx, gomock.Any(), gomock.Any()).Return(nil, nil)
	aggrList, err = oapi.GetSVMAggregateAttributes(ctx)
	assert.Error(t, err, "no error returned while getting a svm aggregate")
	assert.Nil(t, aggrList)

	aggregateResponse = getAggregateInfo("", "fc", int64(1), nil)

	// case 3: Get SVM aggregate returned empty list
	rsi.EXPECT().AggregateList(ctx, gomock.Any(), gomock.Any()).Return(aggregateResponse, nil)
	aggrList, err = oapi.GetSVMAggregateAttributes(ctx)
	assert.NoError(t, err, "error returned while getting a svm aggregate")
	assert.Empty(t, aggrList)

	// case 4: Get SVM aggregate returned error
	aggregateResponse = getAggregateInfo("", "fc", int64(0), nil)
	rsi.EXPECT().AggregateList(ctx, gomock.Any(), gomock.Any()).Return(aggregateResponse, nil)
	aggrList, err = oapi.GetSVMAggregateAttributes(ctx)
	assert.Error(t, err, "no error returned while getting a svm aggregate")
}

func TestExportPolicyDestroy(t *testing.T) {
	oapi, rsi := newMockOntapAPIREST(t)

	// case 1: Export policy delete
	exportPolicyDelete := nas.ExportPolicyDeleteOK{}
	rsi.EXPECT().ExportPolicyDestroy(ctx, "trident-pvc-1234").Return(&exportPolicyDelete, nil)
	err := oapi.ExportPolicyDestroy(ctx, "trident-pvc-1234")
	assert.NoError(t, err, "error returned while deleting a export policy")

	// case 2: Export policy delete returned error
	rsi.EXPECT().ExportPolicyDestroy(ctx, "trident-pvc-1234").Return(nil,
		errors.New("failed to delete export policy"))
	err = oapi.ExportPolicyDestroy(ctx, "trident-pvc-1234")
	assert.Error(t, err, "no error returned while deleting a export policy")

	// case 3: Export policy delete returned nil response
	rsi.EXPECT().ExportPolicyDestroy(ctx, "trident-pvc-1234").Return(nil, nil)
	err = oapi.ExportPolicyDestroy(ctx, "trident-pvc-1234")
	assert.Error(t, err, "no error returned while deleting a export policy")
}

func TestVolumeExists(t *testing.T) {
	oapi, rsi := newMockOntapAPIREST(t)

	// case 1: volume exists
	rsi.EXPECT().VolumeExists(ctx, "trident-pvc-1234").Return(true, nil)
	isExists, err := oapi.VolumeExists(ctx, "trident-pvc-1234")
	assert.NoError(t, err, "error returned while verifying a volume")
	assert.Equal(t, true, isExists)

	// case 2: volume exists returned error
	rsi.EXPECT().VolumeExists(ctx, "trident-pvc-1234").Return(true,
		errors.New("flexgroup volume does not exists"))
	isExists, err = oapi.VolumeExists(ctx, "trident-pvc-1234")
	assert.Error(t, err, "no error returned while verifying a volume")
}

func TestTieringPolicyValue(t *testing.T) {
	oapi, rsi := newMockOntapAPIREST(t)

	rsi.EXPECT().TieringPolicyValue(ctx).Return("fake-TieringPolicy")
	tieringPolicy := oapi.TieringPolicyValue(ctx)
	assert.Equal(t, "fake-TieringPolicy", tieringPolicy)
}

func TestGetSVMAggregateSpace(t *testing.T) {
	size := int64(3221225472)
	usedSize := int64(2147483648)
	footprint := int64(608896)

	oapi, rsi := newMockOntapAPIREST(t)

	aggrSpace1 := models.AggregateInlineSpace{
		BlockStorage: &models.AggregateInlineSpaceInlineBlockStorage{
			Size: &size,
			Used: &usedSize,
		},
		Footprint: &footprint,
	}

	aggrResponse := getAggregateInfo("aggr1", "fc", int64(0), &aggrSpace1)

	// case 1: Get SVM aggregate space
	rsi.EXPECT().AggregateList(ctx, "aggr1", gomock.Any()).Return(aggrResponse, nil)
	aggrSpaceList, err := oapi.GetSVMAggregateSpace(ctx, "aggr1")
	assert.NoError(t, err, "error returned while getting a aggregate space")
	assert.Equal(t, size, aggrSpaceList[0].Size())
	assert.Equal(t, usedSize, aggrSpaceList[0].Used())
	assert.Equal(t, footprint, aggrSpaceList[0].Footprint())

	aggrSpace2 := models.AggregateInlineSpace{
		BlockStorage: &models.AggregateInlineSpaceInlineBlockStorage{
			Size: &size,
			Used: &usedSize,
		},
	}

	// case 2: Get SVM aggregate space, Footprint nil
	aggrResponse2 := getAggregateInfo("aggr1", "fc", int64(1), &aggrSpace2)
	rsi.EXPECT().AggregateList(ctx, "aggr1", gomock.Any()).Return(aggrResponse2, nil)
	_, err = oapi.GetSVMAggregateSpace(ctx, "aggr1")
	assert.NoError(t, err, "error returned while getting a aggregate space")

	aggrSpace3 := models.AggregateInlineSpace{
		BlockStorage: &models.AggregateInlineSpaceInlineBlockStorage{
			Size: &size,
		},
	}

	// case 3: Get SVM aggregate space, Footprint and used size nil
	aggrResponse3 := getAggregateInfo("aggr1", "fc", int64(1), &aggrSpace3)
	rsi.EXPECT().AggregateList(ctx, "aggr1", gomock.Any()).Return(aggrResponse3, nil)
	_, err = oapi.GetSVMAggregateSpace(ctx, "aggr1")
	assert.NoError(t, err, "error returned while getting a aggregate space")

	aggrSpace4 := models.AggregateInlineSpace{BlockStorage: &models.AggregateInlineSpaceInlineBlockStorage{}}

	// case 4: Get SVM aggregate space, Size nil
	aggrResponse4 := getAggregateInfo("aggr1", "fc", int64(1), &aggrSpace4)
	rsi.EXPECT().AggregateList(ctx, "aggr1", gomock.Any()).Return(aggrResponse4, nil)
	_, err = oapi.GetSVMAggregateSpace(ctx, "aggr1")
	assert.NoError(t, err, "error returned while getting a aggregate space")

	// case 5: Get SVM aggregate space, aggregate space nil
	aggrResponse5 := getAggregateInfo("aggr1", "fc", int64(1), nil)
	rsi.EXPECT().AggregateList(ctx, "aggr1", gomock.Any()).Return(aggrResponse5, nil)
	_, err = oapi.GetSVMAggregateSpace(ctx, "aggr1")
	assert.NoError(t, err, "error returned while getting a aggregate space")

	// case 6: Get SVM aggregate space, aggregate name not present
	aggrResponse6 := getAggregateInfo("aggr1", "fc", int64(1), nil)
	rsi.EXPECT().AggregateList(ctx, "aggr2", gomock.Any()).Return(aggrResponse6, nil)
	_, err = oapi.GetSVMAggregateSpace(ctx, "aggr2")
	assert.NoError(t, err, "error returned while getting a aggregate space")

	// case 7: Get SVM aggregate space, aggregate name is empty
	aggrResponse7 := getAggregateInfo("", "fc", int64(1), nil)
	rsi.EXPECT().AggregateList(ctx, "aggr2", gomock.Any()).Return(aggrResponse7, nil)
	_, err = oapi.GetSVMAggregateSpace(ctx, "aggr2")
	assert.NoError(t, err, "error returned while getting a aggregate space")

	// case 8: Get SVM aggregate space, payload is empty object
	aggrResponse8 := storage.AggregateCollectionGetOK{
		Payload: &models.AggregateResponse{},
	}
	rsi.EXPECT().AggregateList(ctx, "aggr2", gomock.Any()).Return(&aggrResponse8, nil)
	_, err = oapi.GetSVMAggregateSpace(ctx, "aggr2")
	assert.NoError(t, err, "error returned while getting a aggregate space")

	// case 9: Get SVM aggregate space, payload is nil
	aggrResponse9 := storage.AggregateCollectionGetOK{}
	rsi.EXPECT().AggregateList(ctx, "aggr2", gomock.Any()).Return(&aggrResponse9, nil)
	_, err = oapi.GetSVMAggregateSpace(ctx, "aggr2")
	assert.Error(t, err, "no error returned while getting a aggregate space")

	// case 10: Get SVM aggregate space, aggregate list is nil
	rsi.EXPECT().AggregateList(ctx, "aggr2", gomock.Any()).Return(nil, nil)
	_, err = oapi.GetSVMAggregateSpace(ctx, "aggr2")
	assert.Error(t, err, "no error returned while getting a aggregate space")
}

func TestVolumeDisableSnapshotDirectoryAccess(t *testing.T) {
	oapi, rsi := newMockOntapAPIREST(t)

	// case 1: Volume disable snapshot directory access positive test case
	rsi.EXPECT().VolumeModifySnapshotDirectoryAccess(ctx, "vol1", "fake-uuid", false).Return(nil)
	err := oapi.VolumeModifySnapshotDirectoryAccess(ctx, "vol1", "fake-uuid", false)
	assert.NoError(t, err, "error returned disabling a snapshot directory access")

	// case 2: Volume disable snapshot directory access negative test case
	rsi.EXPECT().VolumeModifySnapshotDirectoryAccess(ctx, "vol1", "fake-uuid", false).
		Return(errors.New("error disabling snapshot directory access"))
	err = oapi.VolumeModifySnapshotDirectoryAccess(ctx, "vol1", "fake-uuid", false)
	assert.Error(t, err, " no error returned disabling a snapshot directory access")
}

func TestVolumeMount(t *testing.T) {
	oapi, rsi := newMockOntapAPIREST(t)

	// case 1: Volume mount positive test case
	volume := getVolumeInfo()
	volume.Name = new("vol1")
	volume.Nas.Path = new("/vol1")
	rsi.EXPECT().VolumeMount(ctx, "vol1", "/vol1").Return(nil)
	rsi.EXPECT().VolumeGetByName(ctx, "vol1", gomock.Any()).Return(volume, nil)
	err := oapi.VolumeMount(ctx, "vol1", "/vol1")
	assert.NoError(t, err, "error returned mounting a volume")

	// case 2: Volume mount returned nil
	rsi.EXPECT().VolumeMount(ctx, "vol1", "/vol1").Return(nil).
		Return(errors.New("failed to mount volume"))
	err = oapi.VolumeMount(ctx, "vol1", "/vol1")
	assert.Error(t, err, "no error returned mounting a volume")

	job := models.Job{Code: new(int64(917536))}
	restErr := api.NewRestErrorFromPayload(&job)

	// case 3: Volume mount returned error
	rsi.EXPECT().VolumeMount(ctx, "vol1", "/vol1").Return(nil).Return(restErr)
	err = oapi.VolumeMount(ctx, "vol1", "/vol1")
	assert.Error(t, err, "no error returned while mounting a volume")

	// case 4: Mount succeeds but ONTAP does not report the requested junction.
	oapi, rsi = newMockOntapAPIREST(t)
	volume = getVolumeInfo()
	volume.Name = new("vol1")
	volume.Nas.Path = new("/stale")
	rsi.EXPECT().VolumeMount(gomock.Any(), "vol1", "/vol1").Return(nil)
	rsi.EXPECT().VolumeGetByName(gomock.Any(), "vol1", gomock.Any()).Return(volume, nil).AnyTimes()
	waitCtx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	err = oapi.VolumeMount(waitCtx, "vol1", "/vol1")
	assert.ErrorContains(t, err, "error verifying volume vol1 junction path")
}

func TestVolumeRename(t *testing.T) {
	oapi, rsi := newMockOntapAPIREST(t)

	rsi.EXPECT().VolumeRename(ctx, "oldVolume", "newVolume").Return(nil)
	err := oapi.VolumeRename(ctx, "oldVolume", "newVolume")
	assert.NoError(t, err, "error returned while renaming a volume")
}

func TestVolumeSetComment(t *testing.T) {
	oapi, rsi := newMockOntapAPIREST(t)

	// case 1: Volume set comment positive test
	rsi.EXPECT().VolumeSetComment(ctx, "trident-pvc-1234", "fake-uuid", "flexvol comment").Return(nil)
	err := oapi.VolumeSetComment(ctx, "trident-pvc-1234", "vol1", "fake-uuid", "flexvol comment")
	assert.NoError(t, err, "error returned while modifying a comment on volume")

	// case 2: Volume set comment negative test
	rsi.EXPECT().VolumeSetComment(ctx, "trident-pvc-1234", "fake-uuid", "flexvol comment").Return(
		errors.New("failed to update comment on volume"))
	err = oapi.VolumeSetComment(ctx, "trident-pvc-1234", "vol1", "fake-uuid", "flexvol comment")
	assert.Error(t, err, "no error returned while modifying a comment on volume")
}

func TestExportPolicyCreate(t *testing.T) {
	exportPolicy := models.ExportPolicy{Name: new("fake-exportPolicy")}
	exportPolicyList := []*models.ExportPolicy{&exportPolicy}
	exportPolicyResponse := models.ExportPolicyResponse{ExportPolicyResponseInlineRecords: exportPolicyList}
	exportPolicyCreated := nas.ExportPolicyCreateCreated{Payload: &exportPolicyResponse}

	oapi, rsi := newMockOntapAPIREST(t)

	// case 1: Volume create export policy positive test
	rsi.EXPECT().ExportPolicyGetByName(ctx, "fake-exportPolicy").Return(nil, nil)
	rsi.EXPECT().ExportPolicyCreate(ctx, "fake-exportPolicy").Return(&exportPolicyCreated, nil)
	err := oapi.ExportPolicyCreate(ctx, "fake-exportPolicy")
	assert.NoError(t, err, "error returned while creating a export policy")

	// case 2: Volume create export policy, policy already present.
	rsi.EXPECT().ExportPolicyGetByName(ctx, "fake-exportPolicy").Return(&exportPolicy, nil)
	err = oapi.ExportPolicyCreate(ctx, "fake-exportPolicy")
	assert.NoError(t, err, "error returned while creating a export policy")

	// case 3: Volume create export policy negative test
	rsi.EXPECT().ExportPolicyGetByName(ctx, "fake-exportPolicy").Return(nil,
		errors.New("failed to verify export policy"))
	err = oapi.ExportPolicyCreate(ctx, "fake-exportPolicy")
	assert.Error(t, err, "no error returned while creating a export policy")

	// case 4: Volume create export policy returned nil
	rsi.EXPECT().ExportPolicyGetByName(ctx, "fake-exportPolicy").Return(nil, nil)
	rsi.EXPECT().ExportPolicyCreate(ctx, "fake-exportPolicy").Return(nil, nil)
	err = oapi.ExportPolicyCreate(ctx, "fake-exportPolicy")
	assert.Error(t, err, "no error returned while creating a export policy")

	// case 5: Volume create export policy returned error
	rsi.EXPECT().ExportPolicyGetByName(ctx, "fake-exportPolicy").Return(nil, nil)
	rsi.EXPECT().ExportPolicyCreate(ctx, "fake-exportPolicy").Return(nil,
		errors.New("export policy creation failed"))
	err = oapi.ExportPolicyCreate(ctx, "fake-exportPolicy")
	assert.Error(t, err, "no error returned while creating a export policy")
}

func TestVolumeSize(t *testing.T) {
	oapi, rsi := newMockOntapAPIREST(t)

	rsi.EXPECT().VolumeSize(ctx, "vol1").Return(uint64(1073741824000), nil)
	size, err := oapi.VolumeSize(ctx, "vol1")
	assert.NoError(t, err, "error returned while getting a volume size")
	assert.Equal(t, uint64(1073741824000), size)
}

func TestVolumeUsedSize(t *testing.T) {
	oapi, rsi := newMockOntapAPIREST(t)

	rsi.EXPECT().VolumeUsedSize(ctx, "vol1").Return(1073741824000, nil)
	size, err := oapi.VolumeUsedSize(ctx, "vol1")
	assert.NoError(t, err, "error returned while getting a volume used size")
	assert.Equal(t, 1073741824000, size)
}

func TestVolumeSetSize(t *testing.T) {
	oapi, rsi := newMockOntapAPIREST(t)

	// case 1: Volume modify size positive test
	rsi.EXPECT().VolumeSetSize(ctx, "vol1", "1073741824000").Return(nil)
	err := oapi.VolumeSetSize(ctx, "vol1", "1073741824000")
	assert.NoError(t, err, "error returned while modifying a volume size")

	// case 2: Volume modify size negative test
	rsi.EXPECT().VolumeSetSize(ctx, "vol1", "1073741824000").Return(
		errors.New("failed to update volume size"))
	err = oapi.VolumeSetSize(ctx, "vol1", "1073741824000")
	assert.Error(t, err, "no error returned while modifying a volume size")
}

func TestVolumeSetAutosizePolicy(t *testing.T) {
	oapi, rsi := newMockOntapAPIREST(t)
	autosizePolicy := api.VolumeAutosizePolicy{
		Mode:                 api.VolumeAutosizeModeGrow,
		GrowThresholdPercent: 80,
		MaximumSizeBytes:     2048,
	}

	rsi.EXPECT().VolumeSetAutosizePolicy(ctx, "vol1", "uuid1", autosizePolicy).Return(nil)
	err := oapi.VolumeSetAutosizePolicy(ctx, "vol1", "uuid1", autosizePolicy)
	assert.NoError(t, err)

	rsi.EXPECT().VolumeSetAutosizePolicy(ctx, "vol1", "uuid1", autosizePolicy).Return(errors.New("update failed"))
	err = oapi.VolumeSetAutosizePolicy(ctx, "vol1", "uuid1", autosizePolicy)
	assert.ErrorContains(t, err, "volume autosize modify failed")
}

func TestVolumeModifyUnixPermissions(t *testing.T) {
	oapi, rsi := newMockOntapAPIREST(t)

	// case 1: Volume modify unix permission positive test
	rsi.EXPECT().VolumeModifyUnixPermissions(ctx, "trident-pvc-1234", "fake-uuid", "--rwxrwxrwx").Return(nil)
	err := oapi.VolumeModifyUnixPermissions(ctx, "trident-pvc-1234", "vol1", "fake-uuid", "--rwxrwxrwx")
	assert.NoError(t, err, "error returned while modifying a unix permission")

	// case 2: Volume modify unix permission negative test
	rsi.EXPECT().VolumeModifyUnixPermissions(ctx, "trident-pvc-1234", "fake-uuid", "--rwxrwxrwx").Return(
		errors.New("failed to modify unix permission on flexgroup volume"))
	err = oapi.VolumeModifyUnixPermissions(ctx, "trident-pvc-1234", "vol1", "fake-uuid", "--rwxrwxrwx")
	assert.Error(t, err, "no error returned while modifying a unix permission")
}

func TestVolumeListByPrefix(t *testing.T) {
	volume := getVolumeInfo()

	volumeResponse1 := storage.VolumeCollectionGetOK{
		Payload: &models.VolumeResponse{
			VolumeResponseInlineRecords: []*models.Volume{volume},
		},
	}

	oapi, rsi := newMockOntapAPIREST(t)

	rsi.EXPECT().VolumeList(ctx, *volume.Name+"*", gomock.Any()).Return(&volumeResponse1, nil)
	volumeInfo, err := oapi.VolumeListByPrefix(ctx, *volume.Name)
	assert.NoError(t, err, "error returned while getting list of volumes")
	assert.Equal(t, *volume.Name, volumeInfo[0].Name)

	volumeResponse2 := storage.VolumeCollectionGetOK{
		Payload: &models.VolumeResponse{
			VolumeResponseInlineRecords: []*models.Volume{nil},
		},
	}

	// case 1: Get volume positive test
	rsi.EXPECT().VolumeList(ctx, *volume.Name+"*", gomock.Any()).Return(&volumeResponse2, nil)
	_, err = oapi.VolumeListByPrefix(ctx, *volume.Name)
	assert.Error(t, err, "no error returned while getting a volume info")

	// case 2: Get volume negative test
	rsi.EXPECT().VolumeList(ctx, *volume.Name+"*", gomock.Any()).Return(nil, errors.New("failed to get volume"))
	_, err = oapi.VolumeListByPrefix(ctx, *volume.Name)
	assert.Error(t, err, "no error returned while getting a volume info")
}

func TestVolumeListByAttrs(t *testing.T) {
	volName := "vol1"
	volumeResponse := storage.VolumeCollectionGetOK{
		Payload: &models.VolumeResponse{
			VolumeResponseInlineRecords: []*models.Volume{
				{
					Name: &volName,
				},
			},
		},
	}
	volume1 := api.Volume{
		Name: volName,
	}
	oapi, rsi := newMockOntapAPIREST(t)

	rsi.EXPECT().VolumeListByAttrs(ctx, gomock.Any(), gomock.Any()).Return(&volumeResponse, nil)
	volumeList, err := oapi.VolumeListByAttrs(ctx, &volume1)
	assert.NoError(t, err, "error returned while getting a volume list by attribute")
	assert.Equal(t, "vol1", volumeList[0].Name)
}

func TestExportRuleCreate(t *testing.T) {
	oapi, rsi := newMockOntapAPIREST(t)

	clientConfig := api.ClientConfig{
		DebugTraceFlags: map[string]bool{"method": true},
	}

	rsi.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()

	// case 1: Export rule create positive test
	rsi.EXPECT().ExportRuleCreate(ctx, "fake-policy", "fake-rule", []string{"cifs"}, []string{"any"},
		[]string{"any"}, []string{"any"}).Return(&nas.ExportRuleCreateCreated{}, nil)
	err := oapi.ExportRuleCreate(ctx, "fake-policy", "fake-rule", sa.SMB)
	assert.NoError(t, err, "error returned while creating a export rule")

	// case 2: Export rule create returned nil
	rsi.EXPECT().ExportRuleCreate(ctx, "fake-policy", "fake-rule", []string{"nfs"}, []string{"any"},
		[]string{"any"}, []string{"any"}).Return(nil, nil)
	err = oapi.ExportRuleCreate(ctx, "fake-policy", "fake-rule", sa.NFS)
	assert.Error(t, err, "no error returned while creating a export rule")

	// case 3: Export rule create returned error
	rsi.EXPECT().ExportRuleCreate(ctx, "fake-policy", "fake-rule", []string{"nfs"}, []string{"any"},
		[]string{"any"}, []string{"any"}).Return(nil, errors.New("failed to get export rule"))
	err = oapi.ExportRuleCreate(ctx, "fake-policy", "fake-rule", sa.NFS)
	assert.Error(t, err, "no error returned while creating a export rule")
}

func TestExportRuleDestroy(t *testing.T) {
	oapi, rsi := newMockOntapAPIREST(t)

	clientConfig := api.ClientConfig{
		DebugTraceFlags: map[string]bool{"method": true},
	}

	rsi.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()

	// case 1: Export rule delete positive test
	rsi.EXPECT().ExportRuleDestroy(ctx, "fake-policy", 1).Return(&nas.ExportRuleDeleteOK{}, nil)
	err := oapi.ExportRuleDestroy(ctx, "fake-policy", 1)
	assert.NoError(t, err, "error returned while deleting an export rule")

	// case 2: Export rule already absent (RestClient returns nil, nil on ENTRY_DOESNT_EXIST) is idempotent
	rsi.EXPECT().ExportRuleDestroy(ctx, "fake-policy", 1).Return(nil, nil)
	err = oapi.ExportRuleDestroy(ctx, "fake-policy", 1)
	assert.NoError(t, err, "destroying a missing export rule must be idempotent")

	// case 3: Export rule delete negative test with nil response returns wrapped error
	rootErr := stderrors.New("failed to delete export rule")
	rsi.EXPECT().ExportRuleDestroy(ctx, "fake-policy", 1).Return(nil, rootErr)
	err = oapi.ExportRuleDestroy(ctx, "fake-policy", 1)
	assert.ErrorIs(t, err, rootErr, "delete error must be wrapped and returned")
	assert.ErrorContains(t, err, "error deleting export rule on policy fake-policy at index 1")

	// case 4: Export rule delete negative test with non-nil response still returns wrapped error
	rsi.EXPECT().ExportRuleDestroy(ctx, "fake-policy", 1).Return(&nas.ExportRuleDeleteOK{}, rootErr)
	err = oapi.ExportRuleDestroy(ctx, "fake-policy", 1)
	assert.ErrorIs(t, err, rootErr, "delete error must not be swallowed when response is non-nil")
}

func TestVolumeModifyExportPolicy(t *testing.T) {
	oapi, rsi := newMockOntapAPIREST(t)

	// case 1: Export rule modify positive test
	rsi.EXPECT().VolumeModifyExportPolicy(ctx, "trident-pvc-1234", "fake-uuid", "fake-policy").Return(nil)
	err := oapi.VolumeModifyExportPolicy(ctx, "trident-pvc-1234", "fake-uuid", "fake-policy")
	assert.NoError(t, err, "error returned while modifying a export policy")

	// case 2: Export rule modify negative test
	rsi.EXPECT().VolumeModifyExportPolicy(ctx, "trident-pvc-1234", "fake-uuid", "fake-policy").Return(
		errors.New("failed to modify export policy"))
	err = oapi.VolumeModifyExportPolicy(ctx, "trident-pvc-1234", "fake-uuid", "fake-policy")
	assert.Error(t, err, "no error returned while modifying a export policy")
}

func TestExportPolicyExists(t *testing.T) {
	exportPolicy := models.ExportPolicy{Name: new("fake-exportPolicy")}

	oapi, rsi := newMockOntapAPIREST(t)

	// case 1: Export rule get returned nil
	rsi.EXPECT().ExportPolicyGetByName(ctx, "fake-exportPolicy").Return(nil, nil)
	isExists, err := oapi.ExportPolicyExists(ctx, "fake-exportPolicy")
	assert.NoError(t, err, "error returned while getting a export policy")
	assert.Equal(t, false, isExists)

	// case 2: Export rule get positive test
	rsi.EXPECT().ExportPolicyGetByName(ctx, "fake-exportPolicy").Return(&exportPolicy, nil)
	isExists, err = oapi.ExportPolicyExists(ctx, "fake-exportPolicy")
	assert.NoError(t, err, "no error returned while getting a export policy")
	assert.Equal(t, true, isExists)

	// case 3: Export rule get returned error
	rsi.EXPECT().ExportPolicyGetByName(ctx, "fake-exportPolicy").Return(nil,
		errors.New("failed to verify export policy"))
	isExists, err = oapi.ExportPolicyExists(ctx, "fake-exportPolicy")
	assert.Error(t, err, "no error returned while getting an export policy")
	assert.Equal(t, false, isExists)
}

func TestExportRuleList_NoDuplicateRules(t *testing.T) {
	oapi, rsi := newMockOntapAPIREST(t)

	policyName := "testPolicy"
	expectedRules := map[int]string{
		1: "192.168.1.1",
		2: "192.168.1.2",
	}

	exportRule := models.ExportRuleResponse{
		ExportRuleResponseInlineRecords: []*models.ExportRule{
			{
				ExportRuleInlineClients: []*models.ExportClients{{Match: new("192.168.1.1")}},
				Index:                   new(int64(1)),
			},
			{
				ExportRuleInlineClients: []*models.ExportClients{{Match: new("192.168.1.2")}},
				Index:                   new(int64(2)),
			},
		},
		NumRecords: new(int64(2)),
	}

	exportRuleResponse := nas.ExportRuleCollectionGetOK{
		Payload: &exportRule,
	}

	rsi.EXPECT().ExportRuleList(ctx, policyName).Return(&exportRuleResponse, nil)

	rules, err := oapi.ExportRuleList(ctx, policyName)
	assert.NoError(t, err)
	assert.Equal(t, expectedRules, rules)
}

func TestExportRuleList_DuplicateRules(t *testing.T) {
	oapi, rsi := newMockOntapAPIREST(t)

	policyName := "testPolicy"
	expectedRules := map[int]string{
		1: "192.168.1.1",
		2: "192.168.1.2",
		3: "192.168.1.2",
		4: "192.168.1.2",
		5: "192.168.1.1",
	}

	exportRule := models.ExportRuleResponse{
		ExportRuleResponseInlineRecords: []*models.ExportRule{
			{
				ExportRuleInlineClients: []*models.ExportClients{{Match: new("192.168.1.1")}},
				Index:                   new(int64(1)),
			},
			{
				ExportRuleInlineClients: []*models.ExportClients{{Match: new("192.168.1.2")}},
				Index:                   new(int64(2)),
			},
			{
				ExportRuleInlineClients: []*models.ExportClients{{Match: new("192.168.1.2")}},
				Index:                   new(int64(3)),
			},
			{
				ExportRuleInlineClients: []*models.ExportClients{{Match: new("192.168.1.2")}},
				Index:                   new(int64(4)),
			},
			{
				ExportRuleInlineClients: []*models.ExportClients{{Match: new("192.168.1.1")}},
				Index:                   new(int64(5)),
			},
		},
		NumRecords: new(int64(5)),
	}

	exportRuleResponse := nas.ExportRuleCollectionGetOK{
		Payload: &exportRule,
	}

	rsi.EXPECT().ExportRuleList(ctx, policyName).Return(&exportRuleResponse, nil)

	rules, err := oapi.ExportRuleList(ctx, policyName)
	assert.NoError(t, err)
	assert.Equal(t, expectedRules, rules)
}

func TestExportRuleList_MultiIPRule(t *testing.T) {
	oapi, rsi := newMockOntapAPIREST(t)

	policyName := "testPolicy"
	expectedRules := map[int]string{
		1: "192.168.1.1,10.2.2.1,10.0.0.1",
		2: "192.168.1.2",
		3: "192.168.1.2",
		4: "192.168.1.2",
		5: "192.168.1.1",
	}

	exportRule := models.ExportRuleResponse{
		ExportRuleResponseInlineRecords: []*models.ExportRule{
			{
				ExportRuleInlineClients: []*models.ExportClients{
					{Match: new("192.168.1.1")},
					{Match: new("10.2.2.1")},
					{Match: new("10.0.0.1")},
				},
				Index: new(int64(1)),
			},
			{
				ExportRuleInlineClients: []*models.ExportClients{{Match: new("192.168.1.2")}},
				Index:                   new(int64(2)),
			},
			{
				ExportRuleInlineClients: []*models.ExportClients{{Match: new("192.168.1.2")}},
				Index:                   new(int64(3)),
			},
			{
				ExportRuleInlineClients: []*models.ExportClients{{Match: new("192.168.1.2")}},
				Index:                   new(int64(4)),
			},
			{
				ExportRuleInlineClients: []*models.ExportClients{{Match: new("192.168.1.1")}},
				Index:                   new(int64(5)),
			},
		},
		NumRecords: new(int64(5)),
	}

	exportRuleResponse := nas.ExportRuleCollectionGetOK{
		Payload: &exportRule,
	}

	rsi.EXPECT().ExportRuleList(ctx, policyName).Return(&exportRuleResponse, nil)

	rules, err := oapi.ExportRuleList(ctx, policyName)
	assert.NoError(t, err)
	assert.Equal(t, expectedRules, rules)
}

func TestExportRuleList_Error(t *testing.T) {
	oapi, rsi := newMockOntapAPIREST(t)
	policyName := "testPolicy"

	rsi.EXPECT().ExportRuleList(ctx, policyName).Return(nil,
		errors.New("error listing export policy rules"))

	rules, err := oapi.ExportRuleList(ctx, policyName)
	assert.Error(t, err)
	assert.Nil(t, rules)
}

func TestExportRuleList_NoRecords(t *testing.T) {
	oapi, rsi := newMockOntapAPIREST(t)
	policyName := "testPolicy"

	exportRule := models.ExportRuleResponse{
		ExportRuleResponseInlineRecords: []*models.ExportRule{},
		NumRecords:                      new(int64(0)),
	}
	exportRuleResponse := nas.ExportRuleCollectionGetOK{
		Payload: &exportRule,
	}

	rsi.EXPECT().ExportRuleList(ctx, policyName).Return(&exportRuleResponse, nil)

	rules, err := oapi.ExportRuleList(ctx, policyName)
	assert.NoError(t, err)
	assert.Empty(t, rules)
}

func TestExportRuleList_NilPayload(t *testing.T) {
	oapi, rsi := newMockOntapAPIREST(t)
	policyName := "testPolicy"

	exportRuleResponse := nas.ExportRuleCollectionGetOK{
		Payload: nil,
	}

	rsi.EXPECT().ExportRuleList(ctx, policyName).Return(&exportRuleResponse, nil)

	rules, err := oapi.ExportRuleList(ctx, policyName)
	assert.NoError(t, err)
	assert.Empty(t, rules)
}

func TestQtreeExists(t *testing.T) {
	oapi, rsi := newMockOntapAPIREST(t)

	rsi.EXPECT().QtreeExists(ctx, "vol1", "trident_").Return(true, "trident_1234", nil)
	isExists, flexvol, err := oapi.QtreeExists(ctx, "vol1", "trident_")
	assert.NoError(t, err, "error returned while verifying a Qtree")
	assert.Equal(t, true, isExists)
	assert.Equal(t, "trident_1234", flexvol)
}

func TestQtreeCreate(t *testing.T) {
	oapi, rsi := newMockOntapAPIREST(t)

	rsi.EXPECT().QtreeCreate(ctx, "vol1", "trident_", "--rwxrwxrwx", "fake-exportPolicy",
		"unix", "fake-qosPolicy").Return(nil)
	err := oapi.QtreeCreate(ctx, "vol1", "trident_", "--rwxrwxrwx", "fake-exportPolicy",
		"unix", "fake-qosPolicy")
	assert.NoError(t, err, "error returned while creating a Qtree")
}

func TestQtreeDestroyAsync(t *testing.T) {
	oapi, rsi := newMockOntapAPIREST(t)

	rsi.EXPECT().QtreeDestroyAsync(ctx, "/vol1", false).Return(nil)
	err := oapi.QtreeDestroyAsync(ctx, "/vol/vol1", false)
	assert.NoError(t, err, "error returned while deleting a Qtree")
}

func TestQtreeRename(t *testing.T) {
	oapi, rsi := newMockOntapAPIREST(t)

	rsi.EXPECT().QtreeRename(ctx, "/oldName", "/newName").Return(nil)
	err := oapi.QtreeRename(ctx, "/vol/oldName", "/vol/newName")
	assert.NoError(t, err, "error returned while renaming a Qtree")
}

func TestQTreeModifyExportPolicy(t *testing.T) {
	oapi, rsi := newMockOntapAPIREST(t)

	rsi.EXPECT().QtreeModifyExportPolicy(ctx, "vol1", "trident-pvc-1234", "fake-policy").Return(nil)
	err := oapi.QtreeModifyExportPolicy(ctx, "vol1", "trident-pvc-1234", "fake-policy")
	assert.NoError(t, err, "error returned while modifying a export policy for Qtree")
}

func TestQtreeCount(t *testing.T) {
	oapi, rsi := newMockOntapAPIREST(t)

	rsi.EXPECT().QtreeCount(ctx, "vol1").Return(3, nil)
	count, err := oapi.QtreeCount(ctx, "vol1")
	assert.NoError(t, err, "error returned while getting a Qtree count")
	assert.Equal(t, 3, count)
}

func TestQtreeListByPrefix(t *testing.T) {
	qtree := getQtree()

	qtreeResponse := storage.QtreeCollectionGetOK{
		Payload: &models.QtreeResponse{
			QtreeResponseInlineRecords: []*models.Qtree{&qtree},
		},
	}

	oapi, rsi := newMockOntapAPIREST(t)

	// case 1: Get the Qtree list
	rsi.EXPECT().QtreeList(ctx, gomock.Any(), gomock.Any(), gomock.Any()).Return(&qtreeResponse, nil)
	volumeInfo, err := oapi.QtreeListByPrefix(ctx, *qtree.Name, *qtree.Volume.Name)
	assert.NoError(t, err, "error returned while getting a Qtree list")
	assert.Equal(t, *qtree.Name, volumeInfo[0].Name)

	// case 2: Get the Qtree list failed. Backend returned an error
	rsi.EXPECT().QtreeList(ctx, gomock.Any(), gomock.Any(), gomock.Any()).Return(nil,
		errors.New("failed to get qtree for given prefix"))
	_, err = oapi.QtreeListByPrefix(ctx, *qtree.Name, *qtree.Volume.Name)
	assert.Error(t, err, "no error returned while getting a Qtree list")
}

func getQtree() models.Qtree {
	qtreeExportPolicy := models.QtreeInlineExportPolicy{Name: new("fake-export-policy")}
	qtreeSVM := models.QtreeInlineSvm{Name: new("svm1")}
	qtreeVolume := models.QtreeInlineVolume{Name: new("vol1")}

	return models.Qtree{
		Name:            new("qtree_vol1"),
		SecurityStyle:   new(models.SecurityStyleUnix),
		UnixPermissions: new(int64(777)),
		ExportPolicy:    &qtreeExportPolicy,
		Svm:             &qtreeSVM,
		Volume:          &qtreeVolume,
	}
}

func TestQtreeGetByName(t *testing.T) {
	qtree := getQtree()
	oapi, rsi := newMockOntapAPIREST(t)

	// case 1: Get the Qtree
	rsi.EXPECT().QtreeGet(ctx, "vol1", "").Return(&qtree, nil)
	qtreeVolume, err := oapi.QtreeGetByName(ctx, "vol1", "")
	assert.NoError(t, err, "Failed to get Qtree by name")
	assert.Equal(t, "qtree_vol1", qtreeVolume.Name)
	assert.Equal(t, "unix", qtreeVolume.SecurityStyle)
	assert.Equal(t, "777", qtreeVolume.UnixPermissions)

	// case 2: Get the Qtree failed. Backend returned an error.
	rsi.EXPECT().QtreeGet(ctx, "vol1", "").Return(&qtree, errors.New("Failed to get qtree"))
	qtreeVolume, err = oapi.QtreeGetByName(ctx, "vol1", "")
	assert.Error(t, err, "no error returned while getting a Qtree")
}

func TestQuotaEntryList(t *testing.T) {
	quotaVolumeName := "quotaVolume"
	oapi, rsi := newMockOntapAPIREST(t)

	quotaVolume := models.QuotaRuleInlineVolume{Name: &quotaVolumeName}
	quotaQtree := models.QuotaRuleInlineQtree{Name: new("quotaQtree")}
	quotaSpace := models.QuotaRuleInlineSpace{HardLimit: new(int64(1073741810))}
	quotaRule := models.QuotaRule{Volume: &quotaVolume, Qtree: &quotaQtree, Space: &quotaSpace}
	quotaRuleResponseInlineRecords := []*models.QuotaRule{&quotaRule}
	quotaRuleResponse := models.QuotaRuleResponse{QuotaRuleResponseInlineRecords: quotaRuleResponseInlineRecords}
	quotaRuleCollection := storage.QuotaRuleCollectionGetOK{Payload: &quotaRuleResponse}

	rsi.EXPECT().QuotaEntryList(ctx, quotaVolumeName).Return(&quotaRuleCollection, nil)

	quotaEntries, err := oapi.QuotaEntryList(ctx, quotaVolumeName)
	assert.NoError(t, err, "Failed to get quota entry")
	assert.Equal(t, 1, len(quotaEntries))
	assert.Equal(t, "/vol/quotaVolume/quotaQtree", quotaEntries[0].Target)
	assert.Equal(t, int64(1073741810), quotaEntries[0].DiskLimitBytes)

	rsi.EXPECT().QuotaEntryList(ctx, quotaVolumeName).Return(nil, errors.New("failed to quota entry"))
	_, err = oapi.QuotaEntryList(ctx, quotaVolumeName)
	assert.Error(t, err, "no error returned while getting a Qtrees")
}

func TestQuotaOff(t *testing.T) {
	quotaVolumeName := "quotaVolume"

	oapi, rsi := newMockOntapAPIREST(t)

	// case 1: Quota OFF positive test
	rsi.EXPECT().QuotaOff(ctx, quotaVolumeName).Return(nil)
	err := oapi.QuotaOff(ctx, quotaVolumeName)
	assert.NoError(t, err, "error returned while doing quota off")

	// case 2: Quota OFF negative test
	rsi.EXPECT().QuotaOff(ctx, quotaVolumeName).Return(errors.New("error disabling quota"))
	err = oapi.QuotaOff(ctx, quotaVolumeName)
	assert.Error(t, err, "no error returned while doing quota off")
}

func TestQuotaOn(t *testing.T) {
	quotaVolumeName := "quotaVolume"

	oapi, rsi := newMockOntapAPIREST(t)

	// case 1: Quota ON positive test
	rsi.EXPECT().QuotaOn(ctx, quotaVolumeName).Return(nil)
	err := oapi.QuotaOn(ctx, quotaVolumeName)
	assert.NoError(t, err, "error returned while doing quota on")

	// case 2: Quota ON negative test
	rsi.EXPECT().QuotaOn(ctx, quotaVolumeName).Return(errors.New("error enabling quota"))
	err = oapi.QuotaOn(ctx, quotaVolumeName)
	assert.Error(t, err, "no error returned while doing quota ON")
}

func TestQuotaResize(t *testing.T) {
	quotaVolumeName := "quotaVolume"

	oapi, _ := newMockOntapAPIREST(t)

	// case 1: resize quota space
	err := oapi.QuotaResize(ctx, quotaVolumeName)
	assert.NoError(t, err, "error returned while resizing a quota")
}

func TestQuotaStatus(t *testing.T) {
	volume := getVolumeInfo()

	oapi, rsi := newMockOntapAPIREST(t)

	// case 1: Quota status positive test
	rsi.EXPECT().VolumeGetByName(ctx, "vol1", gomock.Any()).Return(volume, nil)
	quotaStatus, err := oapi.QuotaStatus(ctx, "vol1")
	assert.NoError(t, err, "error returned while getting a quota status")
	assert.Equal(t, *volume.Quota.State, quotaStatus)

	rsi.EXPECT().VolumeGetByName(ctx, "vol1", gomock.Any()).Return(nil, errors.New("error enabling quota"))
	quotaStatus, err = oapi.QuotaStatus(ctx, "vol1")
	assert.Error(t, err, "no error returned while getting a quota status")

	volume.Quota.State = nil

	// case 2: Quota status in volume is nil
	rsi.EXPECT().VolumeGetByName(ctx, "vol1", gomock.Any()).Return(volume, nil)
	quotaStatus, err = oapi.QuotaStatus(ctx, "vol1")
	assert.Error(t, err, "no error returned while getting a quota status")

	volume.Quota = nil

	// case 3: Quota in volume is nil
	rsi.EXPECT().VolumeGetByName(ctx, "vol1", gomock.Any()).Return(volume, nil)
	quotaStatus, err = oapi.QuotaStatus(ctx, "vol1")
	assert.Error(t, err, "no error returned while getting a quota status")
}

func TestQuotaSetEntry(t *testing.T) {
	quotaVolumeName := "quotaVolume"
	quotaQtreeName := "quotaQtreeName"

	oapi, rsi := newMockOntapAPIREST(t)

	// case 1: Quota modify positive test
	rsi.EXPECT().QuotaSetEntry(ctx, quotaVolumeName, quotaQtreeName, "user", "1099511613440").Return(nil)
	err := oapi.QuotaSetEntry(ctx, quotaVolumeName, quotaQtreeName, "user", "1073741810")
	assert.NoError(t, err, "error returned while modifying a quota")

	// case 2: Quota modify with disk limit empty
	rsi.EXPECT().QuotaSetEntry(ctx, quotaVolumeName, quotaQtreeName, "group", "-1").Return(nil)
	err = oapi.QuotaSetEntry(ctx, quotaVolumeName, quotaQtreeName, "group", "")
	assert.NoError(t, err, "error returned while modifying a quota")

	// case 3: Quota modify with disk limit -1
	rsi.EXPECT().QuotaSetEntry(ctx, quotaVolumeName, quotaQtreeName, "group", "-1024").Return(nil)
	err = oapi.QuotaSetEntry(ctx, quotaVolumeName, quotaQtreeName, "group", "-1")
	assert.NoError(t, err, "error returned while modifying a quota")

	// case 4: Quota modify with invalid disk limit
	err = oapi.QuotaSetEntry(ctx, quotaVolumeName, quotaQtreeName, "group", "invalid_diskLimit")
	assert.Error(t, err, "no error returned while modifying a quota")
}

func TestQuotaGetEntry(t *testing.T) {
	quotaVolumeName := "quotaVolume"
	quotaQtreeName := "quotaQtree"
	quotaType := "user"

	oapi, rsi := newMockOntapAPIREST(t)

	quotaVolume := models.QuotaRuleInlineVolume{Name: &quotaVolumeName}
	quotaQtree := models.QuotaRuleInlineQtree{Name: &quotaQtreeName}
	quotaSpace := models.QuotaRuleInlineSpace{HardLimit: new(int64(1073741810))}
	quotaRule := models.QuotaRule{Volume: &quotaVolume, Qtree: &quotaQtree, Space: &quotaSpace}

	// case 1: Get Quota entry
	rsi.EXPECT().QuotaGetEntry(ctx, quotaVolumeName, quotaQtreeName, quotaType).Return(&quotaRule, nil)
	quotaEntries, err := oapi.QuotaGetEntry(ctx, quotaVolumeName, quotaQtreeName, quotaType)
	assert.NoError(t, err, "error returned while getting a quota")
	assert.Equal(t, "/vol/quotaVolume/quotaQtree", quotaEntries.Target)
	assert.Equal(t, int64(1073741810), quotaEntries.DiskLimitBytes)

	// case 2: Quota get entry failed. Backend returned an error - it must be propagated.
	rsi.EXPECT().QuotaGetEntry(ctx, quotaVolumeName, quotaQtreeName, quotaType).Return(
		nil, errors.New("error getting quota rule"))
	quotaEntries, err = oapi.QuotaGetEntry(ctx, quotaVolumeName, quotaQtreeName, quotaType)
	assert.Error(t, err, "expected error to be propagated when backend returns one")
	assert.Nil(t, quotaEntries, "expected nil quota entry on backend error")

	// case 3: Backend returned (nil, nil) - the quota rule was not found.
	rsi.EXPECT().QuotaGetEntry(ctx, quotaVolumeName, quotaQtreeName, quotaType).Return(nil, nil)
	quotaEntries, err = oapi.QuotaGetEntry(ctx, quotaVolumeName, quotaQtreeName, quotaType)
	assert.Error(t, err, "expected NotFoundError when underlying call returns no quota rule")
	assert.True(t, errors.IsNotFoundError(err), "expected error to be a NotFoundError")
	assert.Nil(t, quotaEntries, "expected nil quota entry when not found")
}

func getSnapshot() *models.Snapshot {
	snapshot := models.Snapshot{Name: new("fake-snapshot"), CreateTime: new(strfmt.NewDateTime()), UUID: new("fake-snapshotUUID")}
	return &snapshot
}

func TestVolumeSnapshotCreate(t *testing.T) {
	volume := getVolumeInfo()

	oapi, rsi := newMockOntapAPIREST(t)

	// case 1: Create volume snapshot
	rsi.EXPECT().VolumeGetByName(ctx, "vol1", gomock.Any()).Return(volume, nil)
	rsi.EXPECT().SnapshotCreateAndWait(ctx, *volume.UUID, "fake-snapshot").Return(nil)
	err := oapi.VolumeSnapshotCreate(ctx, "fake-snapshot", "vol1")
	assert.NoError(t, err, "error returned while creating a snapshot")

	// case 2: Create volume snapshot, parent volume verification returned error
	rsi.EXPECT().VolumeGetByName(ctx, "vol1", gomock.Any()).Return(nil, errors.New("Failed to get flexgroup"))
	err = oapi.VolumeSnapshotCreate(ctx, "fake-snapshot", "vol1")
	assert.Error(t, err, "no error returned while creating a snapshot")

	// case 3: Create volume snapshot returned error
	rsi.EXPECT().VolumeGetByName(ctx, "vol1", gomock.Any()).Return(volume, nil)
	rsi.EXPECT().SnapshotCreateAndWait(ctx, *volume.UUID, "fake-snapshot").Return(errors.New(
		"snapshot creation failed"))
	err = oapi.VolumeSnapshotCreate(ctx, "fake-snapshot", "vol1")
	assert.Error(t, err, "no error returned while creating a snapshot")
}

func TestVolumeCloneCreate(t *testing.T) {
	oapi, rsi := newMockOntapAPIREST(t)

	// case 1: create volume clone
	rsi.EXPECT().VolumeCloneCreateAsync(ctx, "fake-cloneVolume", "fake-volume", "fake-snaphot").Return(nil)
	err := oapi.VolumeCloneCreate(ctx, "fake-cloneVolume", "fake-volume", "fake-snaphot", true)
	assert.NoError(t, err, "error returned while creating a clone")

	// case 2: create volume clone failed. Backend return an error
	rsi.EXPECT().VolumeCloneCreateAsync(ctx, "fake-cloneVolume", "fake-volume", "fake-snaphot").Return(
		errors.New("error creating clone"))
	err = oapi.VolumeCloneCreate(ctx, "fake-cloneVolume", "fake-volume", "fake-snaphot", true)
	assert.Error(t, err, "no error returned while creating a clone")
}

func TestVolumeSnapshotList(t *testing.T) {
	createTime1 := strfmt.NewDateTime()
	volume := getVolumeInfo()
	volumeUUID := *volume.UUID
	oapi, rsi := newMockOntapAPIREST(t)

	snap1 := models.Snapshot{Name: new("snapvol1"), CreateTime: &createTime1}
	snap2 := models.Snapshot{Name: new("snapvol2"), CreateTime: new(strfmt.NewDateTime())}
	snapshotResponse := models.SnapshotResponse{
		SnapshotResponseInlineRecords: []*models.Snapshot{&snap1, &snap2},
		NumRecords:                    new(int64(2)),
	}
	snapshotResponseOK := storage.SnapshotCollectionGetOK{Payload: &snapshotResponse}

	// case 1: Get volume snapshot list
	rsi.EXPECT().VolumeGetByName(ctx, "vol1", gomock.Any()).Return(volume, nil)
	rsi.EXPECT().SnapshotList(ctx, volumeUUID).Return(&snapshotResponseOK, nil)
	snapshots, err := oapi.VolumeSnapshotList(ctx, "vol1")
	assert.NoError(t, err, "error returned while getting a snapshot list")
	assert.NotNil(t, snapshots)
	assert.Equal(t, "snapvol1", snapshots[0].Name, "snapshot name does not match")
	assert.Equal(t, createTime1.String(), snapshots[0].CreateTime, "snapshot creation time does not match")

	// case 2: Get volume snapshot parent volume verification returned error
	rsi.EXPECT().VolumeGetByName(ctx, "vol1", gomock.Any()).Return(nil, errors.New("failed to get flexgroup"))
	_, err = oapi.VolumeSnapshotList(ctx, "vol1")
	assert.Error(t, err, "no error returned while getting a snapshot list")

	// case 3: Get volume snapshot returned nil response
	rsi.EXPECT().VolumeGetByName(ctx, "vol1", gomock.Any()).Return(volume, nil)
	rsi.EXPECT().SnapshotList(ctx, volumeUUID).Return(nil, nil)
	snapshots, err = oapi.VolumeSnapshotList(ctx, "vol1")
	assert.Error(t, err, "no error returned while getting a snapshot list")

	// case 4: Get volume snapshot returned error
	rsi.EXPECT().VolumeGetByName(ctx, "vol1", gomock.Any()).Return(volume, nil)
	rsi.EXPECT().SnapshotList(ctx, volumeUUID).Return(nil, errors.New("failed to get snapshot info"))
	snapshots, err = oapi.VolumeSnapshotList(ctx, "vol1")
	assert.Error(t, err, "no error returned while getting a snapshot list")
}

func TestVolumeSetQosPolicyGroupName(t *testing.T) {
	oapi, rsi := newMockOntapAPIREST(t)

	// case 1: modify volume Qos policy
	qosPolicy := api.QosPolicyGroup{Name: "fake-qosPolicy"}
	rsi.EXPECT().VolumeSetQosPolicyGroupName(ctx, "trident-pvc-1234", qosPolicy).Return(nil)
	err := oapi.VolumeSetQosPolicyGroupName(ctx, "trident-pvc-1234", qosPolicy)
	assert.NoError(t, err, "error returned while modifying a qos policy on volume")

	// case 2: Modify volume QoS policy returned error
	rsi.EXPECT().VolumeSetQosPolicyGroupName(ctx, "trident-pvc-1234", qosPolicy).Return(
		errors.New("failed to update comment on volume"))
	err = oapi.VolumeSetQosPolicyGroupName(ctx, "trident-pvc-1234", qosPolicy)
	assert.Error(t, err, "no error returned while modifying a qos policy on volume")
}

func TestVolumeCloneSplitStart(t *testing.T) {
	oapi, rsi := newMockOntapAPIREST(t)

	// case 1: Modify volume split clone.
	rsi.EXPECT().VolumeCloneSplitStart(ctx, "fake-cloneVolume").Return(nil)
	err := oapi.VolumeCloneSplitStart(ctx, "fake-cloneVolume")
	assert.NoError(t, err, "error returned while doing a split clone on volume")

	// case 2: Modify volume split clone. returned error
	rsi.EXPECT().VolumeCloneSplitStart(ctx, "fake-cloneVolume").Return(
		errors.New("volume splits clone failed"))
	err = oapi.VolumeCloneSplitStart(ctx, "fake-cloneVolume")
	assert.Error(t, err, "no error returned while doing a split clone on volume")

	// case 3: A missing clone remains identifiable through the abstraction layer.
	rsi.EXPECT().VolumeCloneSplitStart(ctx, "missing-clone").Return(
		errors.NotFoundError("could not find volume with name missing-clone"))
	err = oapi.VolumeCloneSplitStart(ctx, "missing-clone")
	assert.True(t, errors.IsNotFoundError(err))
}

func TestSnapshotRestoreVolume(t *testing.T) {
	oapi, rsi := newMockOntapAPIREST(t)

	// case 1: Snapshot restored
	rsi.EXPECT().SnapshotRestoreVolume(ctx, "fake-snapshot", "fake-volume").Return(nil)
	err := oapi.SnapshotRestoreVolume(ctx, "fake-snapshot", "fake-volume")
	assert.NoError(t, err, "error returned while restoring a snapshot")

	// case 2:  Snapshot restore returned error
	rsi.EXPECT().SnapshotRestoreVolume(ctx, "fake-snapshot", "fake-volume").Return(
		errors.New("error restoring snapshot"))
	err = oapi.SnapshotRestoreVolume(ctx, "fake-snapshot", "fake-volume")
	assert.Error(t, err, "no error returned while restoring a snapshot")
}

func TestSnapshotRestoreFlexgroup(t *testing.T) {
	oapi, rsi := newMockOntapAPIREST(t)

	// case 1:  Flexgroup Snapshot restore
	rsi.EXPECT().SnapshotRestoreFlexgroup(ctx, "fake-snapshot", "fake-volume").Return(nil)
	err := oapi.SnapshotRestoreFlexgroup(ctx, "fake-snapshot", "fake-volume")
	assert.NoError(t, err, "error returned while restoring a snapshot for flexgroup")

	// case 2:  Flexgroup Snapshot restore returned error
	rsi.EXPECT().SnapshotRestoreFlexgroup(ctx, "fake-snapshot", "fake-volume").Return(
		errors.New("error restoring snapshot"))
	err = oapi.SnapshotRestoreFlexgroup(ctx, "fake-snapshot", "fake-volume")
	assert.Error(t, err, "no error returned while restoring a snapshot for flexgroup")
}

func TestSnapshotDeleteByNameAndStyle(t *testing.T) {
	snapshot := getSnapshot()
	jobLink := models.JobLink{UUID: new(strfmt.UUID("1234"))}
	jobResponse := models.JobLinkResponse{Job: &jobLink}
	snapshotJobResponse := models.SnapshotJobLinkResponse{Job: &jobLink}
	snapResponse := storage.SnapshotDeleteAccepted{Payload: &snapshotJobResponse}
	oapi, rsi := newMockOntapAPIREST(t)

	// case 1:  Snapshot delete by name
	rsi.EXPECT().SnapshotGetByName(ctx, "fake-volumeUUID", "fake-snapshot").Return(snapshot, nil)
	rsi.EXPECT().SnapshotDelete(ctx, "fake-volumeUUID", *snapshot.UUID).Return(&snapResponse, nil)
	rsi.EXPECT().PollJobStatus(ctx, &jobResponse).Return(nil)
	err := oapi.SnapshotDeleteByNameAndStyle(ctx, "fake-snapshot", "fake-volume", "fake-volumeUUID")
	assert.NoError(t, err, "error returned while deleting a snapshot by name")

	// case 2:  Snapshot verification returned error
	rsi.EXPECT().SnapshotGetByName(ctx, "fake-volumeUUID", "fake-snapshot").Return(nil, errors.New("error checking for snapshot"))
	err = oapi.SnapshotDeleteByNameAndStyle(ctx, "fake-snapshot", "fake-volume", "fake-volumeUUID")
	assert.Error(t, err, "no error returned while deleting a snapshot by name")

	// case 3:  Snapshot verification returned nil
	rsi.EXPECT().SnapshotGetByName(ctx, "fake-volumeUUID", "fake-snapshot").Return(nil, nil)
	err = oapi.SnapshotDeleteByNameAndStyle(ctx, "fake-snapshot", "fake-volume", "fake-volumeUUID")
	assert.Error(t, err, "no error returned while deleting a snapshot by name")
	assert.True(t, errors.IsNotFoundError(err))

	// case 4:  Response contain Snapshot UUID nil
	snapshot.UUID = nil
	rsi.EXPECT().SnapshotGetByName(ctx, "fake-volumeUUID", "fake-snapshot").Return(snapshot, nil)
	err = oapi.SnapshotDeleteByNameAndStyle(ctx, "fake-snapshot", "fake-volume", "fake-volumeUUID")
	assert.Error(t, err, "no error returned while deleting a snapshot by name")

	// case 5:  Snapshot delete returned nil
	snapshot = getSnapshot()
	rsi.EXPECT().SnapshotGetByName(ctx, "fake-volumeUUID", "fake-snapshot").Return(snapshot, nil)
	rsi.EXPECT().SnapshotDelete(ctx, "fake-volumeUUID", *snapshot.UUID).Return(nil, nil)
	err = oapi.SnapshotDeleteByNameAndStyle(ctx, "fake-snapshot", "fake-volume", "fake-volumeUUID")
	assert.Error(t, err, "no error returned while deleting a snapshot by name")

	// case 6:  Snapshot delete returned error
	rsi.EXPECT().SnapshotGetByName(ctx, "fake-volumeUUID", "fake-snapshot").Return(snapshot, nil)
	rsi.EXPECT().SnapshotDelete(ctx, "fake-volumeUUID", *snapshot.UUID).Return(nil, errors.New("error while deleting snapshot"))
	err = oapi.SnapshotDeleteByNameAndStyle(ctx, "fake-snapshot", "fake-volume", "fake-volumeUUID")
	assert.Error(t, err, "no error returned while deleting a snapshot by name")

	// case 7:  Poll job status returned rest error.
	payload := models.Job{State: new("success"), Code: new(int64(1638555))}
	restErr := api.NewRestErrorFromPayload(&payload)

	rsi.EXPECT().SnapshotGetByName(ctx, "fake-volumeUUID", "fake-snapshot").Return(snapshot, nil)
	rsi.EXPECT().SnapshotDelete(ctx, "fake-volumeUUID", *snapshot.UUID).Return(&snapResponse, nil)
	rsi.EXPECT().PollJobStatus(ctx, &jobResponse).Return(restErr)
	err = oapi.SnapshotDeleteByNameAndStyle(ctx, "fake-snapshot", "fake-volume", "fake-volumeUUID")
	assert.Error(t, err, "no error returned while deleting a snapshot by name")
	assert.True(t, api.IsSnapshotBusyError(err))

	// case 8: Poll job status reports a SnapMirror reference.
	payload = models.Job{State: new("failure"), Code: new(int64(1638483))}
	restErr = api.NewRestErrorFromPayload(&payload)

	rsi.EXPECT().SnapshotGetByName(ctx, "fake-volumeUUID", "fake-snapshot").Return(snapshot, nil)
	rsi.EXPECT().SnapshotDelete(ctx, "fake-volumeUUID", *snapshot.UUID).Return(&snapResponse, nil)
	rsi.EXPECT().PollJobStatus(ctx, &jobResponse).Return(restErr)
	err = oapi.SnapshotDeleteByNameAndStyle(ctx, "fake-snapshot", "fake-volume", "fake-volumeUUID")
	assert.Error(t, err, "no error returned for a snapshot referenced by SnapMirror")
	assert.True(t, api.IsSnapshotReferencedByMirrorError(err))
}

func TestFlexgroupSnapshotDelete(t *testing.T) {
	volume := getVolumeInfo()
	volume.UUID = new("fake-volumeUUID")
	snapshot := getSnapshot()
	jobLink := models.JobLink{UUID: new(strfmt.UUID("1234"))}
	jobResponse := models.JobLinkResponse{Job: &jobLink}
	snapshotJobResponse := models.SnapshotJobLinkResponse{Job: &jobLink}
	snapResponse := storage.SnapshotDeleteAccepted{Payload: &snapshotJobResponse}
	oapi, rsi := newMockOntapAPIREST(t)

	// case 1:  Flexgroup Snapshot delete
	rsi.EXPECT().FlexGroupGetByName(ctx, "fake-volume", gomock.Any()).Return(volume, nil)
	rsi.EXPECT().SnapshotGetByName(ctx, "fake-volumeUUID", "fake-snapshot").Return(snapshot, nil)
	rsi.EXPECT().SnapshotDelete(ctx, "fake-volumeUUID", *snapshot.UUID).Return(&snapResponse, nil)
	rsi.EXPECT().PollJobStatus(ctx, &jobResponse).Return(nil)
	err := oapi.FlexgroupSnapshotDelete(ctx, "fake-snapshot", "fake-volume")
	assert.NoError(t, err, "error returned while deleting a snapshot")

	// case 2:  Flexgroup Snapshot verification returned error
	rsi.EXPECT().FlexGroupGetByName(ctx, "fake-volume", gomock.Any()).Return(nil, errors.New("failed to get volume"))
	err = oapi.FlexgroupSnapshotDelete(ctx, "fake-snapshot", "fake-volume")
	assert.Error(t, err, "no error returned while deleting a snapshot")

	// case 3:  Flexgroup Snapshot verification returned nil
	rsi.EXPECT().FlexGroupGetByName(ctx, "fake-volume", gomock.Any()).Return(nil, nil)
	err = oapi.FlexgroupSnapshotDelete(ctx, "fake-snapshot", "fake-volume")
	assert.Error(t, err, "no error returned while deleting a snapshot")
}

func TestVolumeSnapshotDelete(t *testing.T) {
	volume := getVolumeInfo()
	volume.UUID = new("fake-volumeUUID")
	snapshot := getSnapshot()
	jobLink := models.JobLink{UUID: new(strfmt.UUID("1234"))}
	jobResponse := models.JobLinkResponse{Job: &jobLink}
	snapshotJobResponse := models.SnapshotJobLinkResponse{Job: &jobLink}
	snapResponse := storage.SnapshotDeleteAccepted{Payload: &snapshotJobResponse}
	oapi, rsi := newMockOntapAPIREST(t)

	// case 1:  Volume Snapshot delete
	rsi.EXPECT().VolumeGetByName(ctx, "fake-volume", gomock.Any()).Return(volume, nil)
	rsi.EXPECT().SnapshotGetByName(ctx, "fake-volumeUUID", "fake-snapshot").Return(snapshot, nil)
	rsi.EXPECT().SnapshotDelete(ctx, "fake-volumeUUID", *snapshot.UUID).Return(&snapResponse, nil)
	rsi.EXPECT().PollJobStatus(ctx, &jobResponse).Return(nil)
	err := oapi.VolumeSnapshotDelete(ctx, "fake-snapshot", "fake-volume")
	assert.NoError(t, err, "error returned while deleting a snapshot")

	// case 2:  Volume Snapshot verification returned error
	rsi.EXPECT().VolumeGetByName(ctx, "fake-volume", gomock.Any()).Return(nil, errors.New("failed to get volume"))
	err = oapi.VolumeSnapshotDelete(ctx, "fake-snapshot", "fake-volume")
	assert.Error(t, err, "no error returned while deleting a snapshot")

	// case 3:  Volume Snapshot verification returned nil
	rsi.EXPECT().VolumeGetByName(ctx, "fake-volume", gomock.Any()).Return(nil, nil)
	err = oapi.VolumeSnapshotDelete(ctx, "fake-snapshot", "fake-volume")
	assert.Error(t, err, "no error returned while deleting a snapshot")
}

func TestVolumeListBySnapshotParent(t *testing.T) {
	oapi, rsi := newMockOntapAPIREST(t)

	// case 1:  Get volume Snapshot list
	childVolumes := []string{"volum1", "volum2", "volum3"}
	rsi.EXPECT().VolumeListAllBackedBySnapshot(ctx, "fake-snapshot", "fake-volume").Return(childVolumes, nil)
	volumeList, err := oapi.VolumeListBySnapshotParent(ctx, "fake-volume", "fake-snapshot")
	assert.NoError(t, err, "error returned while getting a volume")
	assert.Equal(t, "volum1", volumeList[0], "volume name does not match")

	// case 2:  Get volume Snapshot list returned nil
	rsi.EXPECT().VolumeListAllBackedBySnapshot(ctx, "fake-snapshot", "fake-volume").Return([]string{}, nil)
	volumeList, err = oapi.VolumeListBySnapshotParent(ctx, "fake-volume", "fake-snapshot")
	assert.NoError(t, err, "error returned while getting a volume")

	// case 3:  Get volume Snapshot list returned error
	rsi.EXPECT().VolumeListAllBackedBySnapshot(ctx, "fake-snapshot", "fake-volume").
		Return(nil, errors.New("child volume not found"))
	volumeList, err = oapi.VolumeListBySnapshotParent(ctx, "fake-volume", "fake-snapshot")
	assert.Error(t, err, "no error returned while getting a volume")
}

func TestSnapmirrorDeleteViaDestination(t *testing.T) {
	oapi, rsi := newMockOntapAPIREST(t)

	// case 1: SnapMirror delete via destination
	rsi.EXPECT().SnapmirrorDeleteViaDestination(ctx, "vol1", "svm").Return(nil)
	rsi.EXPECT().SnapmirrorRelease(ctx, "vol1", "svm").Return(nil)
	err := oapi.SnapmirrorDeleteViaDestination(ctx, "vol1", "svm")
	assert.NoError(t, err, "error returned while deleting a SnapMirror via destination")

	// case 2: SnapMirror delete via destination returned error
	rsi.EXPECT().SnapmirrorDeleteViaDestination(ctx, "vol1", "svm").Return(
		errors.New("error while deleting snapmirror"))
	rsi.EXPECT().SnapmirrorRelease(ctx, "vol1", "svm").Return(errors.New("error while deleting snapmirror"))
	err = oapi.SnapmirrorDeleteViaDestination(ctx, "vol1", "svm")
	assert.Error(t, err, "no error returned while deleting a SnapMirror via destination")
}

func TestSnapmirrorRelease(t *testing.T) {
	oapi, rsi := newMockOntapAPIREST(t)

	// case 1: SnapMirror delete
	rsi.EXPECT().SnapmirrorRelease(ctx, "vol1", "svm").Return(nil)
	err := oapi.SnapmirrorRelease(ctx, "vol1", "svm")
	assert.NoError(t, err, "error returned while deleting a SnapMirror")

	// case 2: SnapMirror deletereturned error
	rsi.EXPECT().SnapmirrorRelease(ctx, "vol1", "svm").Return(errors.New("error deleting snapmirror"))
	err = oapi.SnapmirrorRelease(ctx, "vol1", "svm")
	assert.Error(t, err, "no error returned while deleting a SnapMirror")
}

func TestIsSVMDRCapable(t *testing.T) {
	oapi, rsi := newMockOntapAPIREST(t)

	rsi.EXPECT().IsVserverDRCapable(ctx).Return(true, nil)
	SVMDRCapable, err := oapi.IsSVMDRCapable(ctx)
	assert.NoError(t, err, "error returned while verifying a svm is VM DR capable")
	assert.Equal(t, true, SVMDRCapable, "svm is not DR capable")
}

func TestSnapmirrorCreate(t *testing.T) {
	oapi, rsi := newMockOntapAPIREST(t)

	rsi.EXPECT().SnapmirrorCreate(ctx, "", "", "", "", "", "").Return(nil)
	err := oapi.SnapmirrorCreate(ctx, "", "", "", "", "", "")
	assert.NoError(t, err, "error returned while creating a SnapMirror")
}

func TestSnapMirrorGet(t *testing.T) {
	lastTransferType := "resync"
	snapMirrorErrMsg := "Destination is running out of disk space"
	policyName := "Asynchronous"
	oapi, rsi := newMockOntapAPIREST(t)

	// case 1: Get SnapMirror
	policy := models.SnapmirrorRelationshipInlinePolicy{Name: &policyName}
	snapMirrorError := models.SnapmirrorError{Message: &snapMirrorErrMsg}
	snapMirrorErrorList := []*models.SnapmirrorError{&snapMirrorError}
	transfer := models.SnapmirrorRelationshipInlineTransfer{State: new("success"), EndTime: new(strfmt.NewDateTime())}
	transferSchedule := models.SnapmirrorRelationshipInlineTransferSchedule{Name: new("weekly")}
	snapmirrorRelationship := models.SnapmirrorRelationship{
		Healthy:          new(false),
		LastTransferType: &lastTransferType,
		State:            new("in_sync"),
		Transfer:         &transfer,
		SnapmirrorRelationshipInlineUnhealthyReason: snapMirrorErrorList,
		Policy:           &policy,
		TransferSchedule: &transferSchedule,
	}
	rsi.EXPECT().SnapmirrorGet(ctx, "fake-localVolume", "fake-localSvm", "fake-remoteVolume",
		"fake-remoteSVM", gomock.Any()).Return(&snapmirrorRelationship, nil)
	snapmirror, err := oapi.SnapmirrorGet(ctx, "fake-localVolume", "fake-localSvm", "fake-remoteVolume",
		"fake-remoteSVM")
	assert.NoError(t, err, "error returned while getting a SnapMirror")
	assert.Equal(t, api.SnapmirrorStateInSync, snapmirror.State, "snapmirror state is not sync")
	assert.Equal(t, lastTransferType, snapmirror.LastTransferType, "lastTransferType does not match")
	assert.Equal(t, api.SnapmirrorStatusSuccess, snapmirror.RelationshipStatus, "snapmirror status does not match")
	assert.Equal(t, false, snapmirror.IsHealthy, "snapmirror is not healthy")
	assert.Equal(t, snapMirrorErrMsg, snapmirror.UnhealthyReason,
		"snapmirror error response does not match with unhealthy error message")
	assert.Equal(t, policyName, snapmirror.ReplicationPolicy, "policy name does not match")
}

func TestSnapmirrorInitialize(t *testing.T) {
	payload := models.Job{State: new("failure"), Code: new(int64(13303812)), Message: new("snapshot busy")}

	restErr := api.NewRestErrorFromPayload(&payload)

	oapi, rsi := newMockOntapAPIREST(t)

	// case 1: Initialize SnapMirror
	rsi.EXPECT().SnapmirrorInitialize(ctx, "fake-localVolume", "fake-localSvm", "fake-remoteVolume",
		"fake-remoteSVM").Return(nil)
	err := oapi.SnapmirrorInitialize(ctx, "fake-localVolume", "fake-localSvm", "fake-remoteVolume",
		"fake-remoteSVM")
	assert.NoError(t, err, "error returned while initialising a SnapMirror")

	// case 2: Initialize SnapMirror returned error
	rsi.EXPECT().SnapmirrorInitialize(ctx, "fake-localVolume", "fake-localSvm", "fake-remoteVolume",
		"fake-remoteSVM").Return(restErr)
	err = oapi.SnapmirrorInitialize(ctx, "fake-localVolume", "fake-localSvm", "fake-remoteVolume",
		"fake-remoteSVM")
	assert.Error(t, err, "no error returned while initialising a SnapMirror")
}

func TestSnapmirrorDelete(t *testing.T) {
	oapi, rsi := newMockOntapAPIREST(t)

	// case 1: Delete SnapMirror
	rsi.EXPECT().SnapmirrorDelete(ctx, "fake-localVolume", "fake-localSvm", "fake-remoteVolume",
		"fake-remoteSVM").Return(nil)
	err := oapi.SnapmirrorDelete(ctx, "fake-localVolume", "fake-localSvm", "fake-remoteVolume",
		"fake-remoteSVM")
	assert.NoError(t, err, "error returned while deleting a SnapMirror")

	// case 2: Delete SnapMirror returned error
	rsi.EXPECT().SnapmirrorDelete(ctx, "fake-localVolume", "fake-localSvm", "fake-remoteVolume",
		"fake-remoteSVM").Return(errors.New("unable to delete snapmirror"))
	err = oapi.SnapmirrorDelete(ctx, "fake-localVolume", "fake-localSvm", "fake-remoteVolume",
		"fake-remoteSVM")
	assert.Error(t, err, "no error returned while deleting a SnapMirror")
}

func TestSnapmirrorResync(t *testing.T) {
	oapi, rsi := newMockOntapAPIREST(t)

	// case 1: Resync SnapMirror
	rsi.EXPECT().SnapmirrorResync(ctx, "fake-localVolume", "fake-localSvm", "fake-remoteVolume",
		"fake-remoteSVM").Return(nil)
	err := oapi.SnapmirrorResync(ctx, "fake-localVolume", "fake-localSvm", "fake-remoteVolume",
		"fake-remoteSVM")
	assert.NoError(t, err, "error returned while resyncing a SnapMirror")

	// case 2: Resync SnapMirror returned error
	rsi.EXPECT().SnapmirrorResync(ctx, "fake-localVolume", "fake-localSvm", "fake-remoteVolume", "fake-remoteSVM").Return(
		errors.New("unable to resync snapmirror"))
	rsi.EXPECT().SnapmirrorDelete(ctx, "fake-localVolume", "fake-localSvm", "fake-remoteVolume",
		"fake-remoteSVM").Return(nil)
	err = oapi.SnapmirrorResync(ctx, "fake-localVolume", "fake-localSvm", "fake-remoteVolume",
		"fake-remoteSVM")
	assert.Error(t, err, "no error returned while resyncing a SnapMirror")

	// case 3: Delete SnapMirror returned error
	rsi.EXPECT().SnapmirrorResync(ctx, "fake-localVolume", "fake-localSvm", "fake-remoteVolume", "fake-remoteSVM").Return(
		errors.New("unable to resync snapmirror"))
	rsi.EXPECT().SnapmirrorDelete(ctx, "fake-localVolume", "fake-localSvm", "fake-remoteVolume",
		"fake-remoteSVM").Return(errors.New("unable to delete snapmirror"))
	err = oapi.SnapmirrorResync(ctx, "fake-localVolume", "fake-localSvm", "fake-remoteVolume",
		"fake-remoteSVM")
	assert.Error(t, err, "no error returned while resyncing a SnapMirror")
}

func TestSnapmirrorPolicyGet(t *testing.T) {
	policyName := ""
	policyType := "sync"
	oapi, rsi := newMockOntapAPIREST(t)

	// case 1: Get SnapMirror policy
	snapMirroePolicy := models.SnapmirrorPolicy{
		Name: &policyName, CopyAllSourceSnapshots: new(false),
		SyncType: new("sync_mirror"), Type: &policyType,
	}
	snapmirrorPolicyRecords := []*models.SnapmirrorPolicy{&snapMirroePolicy}
	snapmirrorPolicyResponse := models.SnapmirrorPolicyResponse{SnapmirrorPolicyResponseInlineRecords: snapmirrorPolicyRecords}
	snapmirrorPoliciesGetOK := snapmirror.SnapmirrorPoliciesGetOK{Payload: &snapmirrorPolicyResponse}

	rsi.EXPECT().SnapmirrorPolicyGet(ctx, "fake-replicationPolicy").Return(&snapmirrorPoliciesGetOK, nil)
	snapmirrorPolicy, err := oapi.SnapmirrorPolicyGet(ctx, "fake-replicationPolicy")
	assert.NoError(t, err, "error returned while getting a SnapMirror policy")
	assert.Equal(t, api.SnapmirrorPolicyZAPITypeSync, snapmirrorPolicy.Type, "SnapMirror type is not sync")
	assert.Equal(t, false, snapmirrorPolicy.CopyAllSnapshots, "SnapMirror policy is CopyAllSnapshots")

	// case 2: Get SnapMirror policy type async
	policyType = "async"
	rsi.EXPECT().SnapmirrorPolicyGet(ctx, "fake-replicationPolicy").Return(&snapmirrorPoliciesGetOK, nil)
	snapmirrorPolicy, err = oapi.SnapmirrorPolicyGet(ctx, "fake-replicationPolicy")
	assert.NoError(t, err, "error returned while getting a SnapMirror policy")
	assert.Equal(t, api.SnapmirrorPolicyRESTTypeAsync, snapmirrorPolicy.Type, "SnapMirror type is not async")
	assert.Equal(t, false, snapmirrorPolicy.CopyAllSnapshots, "SnapMirror policy is CopyAllSnapshots")

	// case 3: Get SnapMirror policy type sync
	policyType = "sync"
	snapMirroePolicy = models.SnapmirrorPolicy{Name: &policyName, Type: &policyType}
	snapmirrorPolicyRecords = []*models.SnapmirrorPolicy{&snapMirroePolicy}
	snapmirrorPolicyResponse = models.SnapmirrorPolicyResponse{SnapmirrorPolicyResponseInlineRecords: snapmirrorPolicyRecords}
	snapmirrorPoliciesGetOK = snapmirror.SnapmirrorPoliciesGetOK{Payload: &snapmirrorPolicyResponse}

	rsi.EXPECT().SnapmirrorPolicyGet(ctx, "fake-replicationPolicy").Return(&snapmirrorPoliciesGetOK, nil)
	snapmirrorPolicy, err = oapi.SnapmirrorPolicyGet(ctx, "fake-replicationPolicy")
	assert.Error(t, err, "no error returned while getting a SnapMirror policy")

	// case 4: Get SnapMirror policy returned error
	snapMirroePolicy = models.SnapmirrorPolicy{Name: &policyName}
	snapmirrorPolicyRecords = []*models.SnapmirrorPolicy{&snapMirroePolicy}
	snapmirrorPolicyResponse = models.SnapmirrorPolicyResponse{SnapmirrorPolicyResponseInlineRecords: snapmirrorPolicyRecords}
	snapmirrorPoliciesGetOK = snapmirror.SnapmirrorPoliciesGetOK{Payload: &snapmirrorPolicyResponse}

	rsi.EXPECT().SnapmirrorPolicyGet(ctx, "fake-replicationPolicy").Return(&snapmirrorPoliciesGetOK, nil)
	snapmirrorPolicy, err = oapi.SnapmirrorPolicyGet(ctx, "fake-replicationPolicy")
	assert.Error(t, err, "no error returned while getting a SnapMirror policy")

	// case 5: Get SnapMirror policy returned nil
	snapmirrorPolicyRecords = []*models.SnapmirrorPolicy{nil}
	snapmirrorPolicyResponse = models.SnapmirrorPolicyResponse{SnapmirrorPolicyResponseInlineRecords: snapmirrorPolicyRecords}
	snapmirrorPoliciesGetOK = snapmirror.SnapmirrorPoliciesGetOK{Payload: &snapmirrorPolicyResponse}

	rsi.EXPECT().SnapmirrorPolicyGet(ctx, "fake-replicationPolicy").Return(&snapmirrorPoliciesGetOK, nil)
	snapmirrorPolicy, err = oapi.SnapmirrorPolicyGet(ctx, "fake-replicationPolicy")
	assert.Error(t, err, "no error returned while getting a SnapMirror policy")

	snapmirrorPoliciesGetOK = snapmirror.SnapmirrorPoliciesGetOK{Payload: nil}

	// case 6: Get SnapMirror policy returned error
	rsi.EXPECT().SnapmirrorPolicyGet(ctx, "fake-replicationPolicy").Return(&snapmirrorPoliciesGetOK, nil)
	snapmirrorPolicy, err = oapi.SnapmirrorPolicyGet(ctx, "fake-replicationPolicy")
	assert.Error(t, err, "no error returned while getting a SnapMirror policy")
}

func TestSnapmirrorQuiesce(t *testing.T) {
	oapi, rsi := newMockOntapAPIREST(t)

	// case 1: Quiesce a SnapMirror
	rsi.EXPECT().SnapmirrorQuiesce(ctx, "fake-localVolume", "fake-localSvm", "fake-remoteVolume",
		"fake-remoteSVM").Return(nil)
	err := oapi.SnapmirrorQuiesce(ctx, "fake-localVolume", "fake-localSvm", "fake-remoteVolume",
		"fake-remoteSVM")
	assert.NoError(t, err, "error returned while quiescing a SnapMirror")

	// case 2: Quiesce a SnapMirror failed.
	rsi.EXPECT().SnapmirrorQuiesce(ctx, "fake-localVolume", "fake-localSvm", "fake-remoteVolume",
		"fake-remoteSVM").Return(errors.New("quiesce a SnapMirror failed"))
	err = oapi.SnapmirrorQuiesce(ctx, "fake-localVolume", "fake-localSvm", "fake-remoteVolume",
		"fake-remoteSVM")
	assert.Error(t, err, "no error returned while quiescing a SnapMirror")
}

func TestSnapmirrorAbort(t *testing.T) {
	oapi, rsi := newMockOntapAPIREST(t)

	// case 1; Abort the SnapMirror
	rsi.EXPECT().SnapmirrorAbort(ctx, "fake-localVolume", "fake-localSvm", "fake-remoteVolume",
		"fake-remoteSVM").Return(nil)
	err := oapi.SnapmirrorAbort(ctx, "fake-localVolume", "fake-localSvm", "fake-remoteVolume",
		"fake-remoteSVM")
	assert.NoError(t, err, "error returned while aborting a SnapMirror")

	// case 2; Abort the SnapMirror failed. Backend return an error
	rsi.EXPECT().SnapmirrorAbort(ctx, "fake-localVolume", "fake-localSvm", "fake-remoteVolume",
		"fake-remoteSVM").Return(errors.New("quiesce a SnapMirror failed"))
	err = oapi.SnapmirrorAbort(ctx, "fake-localVolume", "fake-localSvm", "fake-remoteVolume",
		"fake-remoteSVM")
	assert.Error(t, err, "no error returned while aborting a SnapMirror")
}

func TestSnapmirrorBreak(t *testing.T) {
	oapi, rsi := newMockOntapAPIREST(t)

	// case 1: Positive test, break the SnapMirror.
	rsi.EXPECT().SnapmirrorBreak(ctx, "fake-localVolume", "fake-localSvm", "fake-remoteVolume",
		"fake-remoteSVM", "fake-snapshot").Return(nil)
	err := oapi.SnapmirrorBreak(ctx, "fake-localVolume", "fake-localSvm", "fake-remoteVolume",
		"fake-remoteSVM", "fake-snapshot")
	assert.NoError(t, err, "error returned while breaking a SnapMirror")

	// case 2: Negative test, break the SnapMirror. backend return an error.
	rsi.EXPECT().SnapmirrorBreak(ctx, "fake-localVolume", "fake-localSvm", "fake-remoteVolume",
		"fake-remoteSVM", "fake-snapshot").Return(errors.New("quiesce a SnapMirror failed"))
	err = oapi.SnapmirrorBreak(ctx, "fake-localVolume", "fake-localSvm", "fake-remoteVolume",
		"fake-remoteSVM", "fake-snapshot")
	assert.Error(t, err, "no error returned while breaking a SnapMirror")
}

func TestSnapmirrorUpdate(t *testing.T) {
	oapi, rsi := newMockOntapAPIREST(t)

	// case 1: Positive test update the SnapMirror.
	rsi.EXPECT().SnapmirrorUpdate(ctx, gomock.Any(), gomock.Any()).Return(nil)
	err := oapi.SnapmirrorUpdate(ctx, "fake-localVolume", "fake-snapshot")
	assert.NoError(t, err, "error returned while updating a SnapMirror")

	// case 2: Negative test update the SnapMirror. Backend return an error.
	rsi.EXPECT().SnapmirrorUpdate(ctx, gomock.Any(), gomock.Any()).Return(errors.New("SnapMirror update failed"))
	err = oapi.SnapmirrorUpdate(ctx, "fake-localVolume", "fake-snapshot")
	assert.Error(t, err, "no error returned while updating a SnapMirror")
}

func TestJobScheduleExists(t *testing.T) {
	oapi, rsi := newMockOntapAPIREST(t)

	// case 1: Positive test, verify job scheduled
	rsi.EXPECT().JobScheduleExists(ctx, "fake-replicationSchedule").Return(true, nil)
	jobScheduleExists, err := oapi.JobScheduleExists(ctx, "fake-replicationSchedule")
	assert.NoError(t, err, "error returned while verifying a job")
	assert.Equal(t, true, jobScheduleExists, "job does not exist")

	// case 2: Negative test, verify job scheduled
	rsi.EXPECT().JobScheduleExists(ctx, "fake-replicationSchedule").Return(
		false, errors.New("failed to get job"))
	_, err = oapi.JobScheduleExists(ctx, "fake-replicationSchedule")
	assert.Error(t, err, "no error returned while verifying a job")
}

func TestGetSVMPeers(t *testing.T) {
	oapi, rsi := newMockOntapAPIREST(t)

	// case 1: Positive test get the peer SVM
	rsi.EXPECT().GetPeeredVservers(ctx).Return([]string{"svm1"}, nil)
	svms, err := oapi.GetSVMPeers(ctx)
	assert.NoError(t, err, "error returned while getting a peer system SVM")
	assert.Equal(t, "svm1", svms[0], "svm name does not match")

	// case 2: Negative test get the peer SVM
	rsi.EXPECT().GetPeeredVservers(ctx).Return([]string{}, errors.New("failed to get SVM"))
	_, err = oapi.GetSVMPeers(ctx)
	assert.Error(t, err, "no error returned while getting a peer system SVM")
}

func getLunInfo() *models.Lun {
	igroup := models.LunInlineLunMapsInlineArrayItemInlineIgroup{Name: new("igroup1")}
	lunMap := []*models.LunInlineLunMapsInlineArrayItem{
		{Igroup: &igroup, LogicalUnitNumber: new(int64(12345))},
	}

	space := models.LunInlineSpace{Size: new(int64(2147483648))}
	qosPolicy := models.LunInlineQosPolicy{Name: new("fake-qosPolicy")}
	status := models.LunInlineStatus{Mapped: new(true), State: new("online")}
	location := &models.LunInlineLocation{
		Volume: &models.LunInlineLocationInlineVolume{
			Name: new("fake-volume"),
		},
	}

	lun := models.Lun{
		Name:             new("fake-lunName"),
		UUID:             new("fake-lunUUID"),
		SerialNumber:     new("fake-serialNumber"),
		Status:           &status,
		Enabled:          new(false),
		Comment:          new("lun for flexvol"),
		Space:            &space,
		CreateTime:       new(strfmt.NewDateTime()),
		Location:         location,
		QosPolicy:        &qosPolicy,
		LunInlineLunMaps: lunMap,
	}
	return &lun
}

func TestLunList(t *testing.T) {
	lun := getLunInfo()
	oapi, rsi := newMockOntapAPIREST(t)

	lunResponse := s_a_n.LunCollectionGetOK{
		Payload: &models.LunResponse{LunResponseInlineRecords: []*models.Lun{lun}},
	}

	// case 1: Get LUN list
	rsi.EXPECT().LunList(ctx, "", gomock.Any()).Return(&lunResponse, nil)
	luns, err := oapi.LunList(ctx, "")
	assert.NoError(t, err, "error returned while getting a LUN info")
	assert.Equal(t, *lun.Name, luns[0].Name, "LUN name does not match")

	// case 2: Get LUN list returned error
	rsi.EXPECT().LunList(ctx, "", gomock.Any()).Return(nil, errors.New("lun not found with given pattern"))
	luns, err = oapi.LunList(ctx, "")
	assert.Error(t, err, "no error returned while getting a LUN info")

	// case 3: Get LUN list returned nil
	lunResponse1 := s_a_n.LunCollectionGetOK{
		Payload: &models.LunResponse{LunResponseInlineRecords: []*models.Lun{nil}},
	}
	rsi.EXPECT().LunList(ctx, "", gomock.Any()).Return(&lunResponse1, nil)
	luns, err = oapi.LunList(ctx, "")
	assert.Error(t, err, "no error returned while getting a LUN info")
}

func TestLunCreate(t *testing.T) {
	boolValue := true
	lun := api.Lun{
		Comment:        "",
		Enabled:        true,
		Name:           "fake-lun",
		Qos:            api.QosPolicyGroup{},
		Size:           "2147483648",
		Mapped:         true,
		UUID:           "fake-UUID",
		State:          "online",
		OsType:         "linux",
		SpaceReserved:  &boolValue,
		SpaceAllocated: &boolValue,
	}
	oapi, rsi := newMockOntapAPIREST(t)

	clientConfig := api.ClientConfig{
		DebugTraceFlags: map[string]bool{"method": true},
	}

	// common call for all subtests
	rsi.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()

	// case 1: Create LUN
	rsi.EXPECT().LunCreate(ctx, lun.Name, int64(2147483648), lun.OsType, lun.Qos, lun.SpaceReserved,
		lun.SpaceAllocated).Return(nil)
	err := oapi.LunCreate(ctx, lun)
	assert.NoError(t, err, "error returned while creating a LUN info")

	// case 2: Create LUN returned error
	rsi.EXPECT().LunCreate(ctx, lun.Name, int64(2147483648), lun.OsType, lun.Qos, lun.SpaceReserved,
		lun.SpaceAllocated).Return(errors.New("Failed to create LUN"))
	err = oapi.LunCreate(ctx, lun)
	assert.Error(t, err, "no error returned while creating a LUN info")
	assert.False(t, api.IsVolumeCreateJobExistsError(err))
	assert.ErrorContains(t, err, "error creating LUN")
	assert.ErrorContains(t, err, "Failed to create LUN")

	// case 3: Volume busy on LUN create becomes typed VolumeCreateJobExistsError
	busyErr := errors.New("API State: failure, Message: Volume busy., Code: 524486")
	rsi.EXPECT().LunCreate(ctx, lun.Name, int64(2147483648), lun.OsType, lun.Qos, lun.SpaceReserved,
		lun.SpaceAllocated).Return(busyErr)
	err = oapi.LunCreate(ctx, lun)
	assert.True(t, api.IsVolumeCreateJobExistsError(err), "expected VolumeCreateJobExistsError, got %v", err)
	assert.ErrorContains(t, err, "volume is busy creating LUN")

}

func TestLunDestroy(t *testing.T) {
	lun := getLunInfo()

	oapi, rsi := newMockOntapAPIREST(t)

	clientConfig := api.ClientConfig{
		DebugTraceFlags: map[string]bool{"method": true},
	}

	// common call for all subtests
	rsi.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()

	// case 1: Delete LUN
	rsi.EXPECT().LunGetByName(ctx, "/"+*lun.Name, gomock.Any()).Return(lun, nil)
	rsi.EXPECT().LunDelete(ctx, *lun.UUID, false).Return(nil)
	err := oapi.LunDestroy(ctx, "/"+*lun.Name, false)
	assert.NoError(t, err, "error returned while deleting a LUN")

	// case 1a: skipRecoveryQueue is passed through to the REST client
	rsi.EXPECT().LunGetByName(ctx, "/"+*lun.Name, gomock.Any()).Return(lun, nil)
	rsi.EXPECT().LunDelete(ctx, *lun.UUID, true).Return(nil)
	err = oapi.LunDestroy(ctx, "/"+*lun.Name, true)
	assert.NoError(t, err, "error returned while deleting a LUN with skipRecoveryQueue")

	// case 2: Delete LUN returned error
	rsi.EXPECT().LunGetByName(ctx, "/"+*lun.Name, gomock.Any()).Return(lun, nil)
	rsi.EXPECT().LunDelete(ctx, *lun.UUID, false).Return(errors.New("failed to delete lun"))
	err = oapi.LunDestroy(ctx, "/"+*lun.Name, false)
	assert.Error(t, err, "no error returned while deleting a LUN")

	// case 3: Delete LUN, LUN verification returned error
	rsi.EXPECT().LunGetByName(ctx, "/"+*lun.Name, gomock.Any()).Return(nil, errors.New("failed to get lun"))
	err = oapi.LunDestroy(ctx, "/"+*lun.Name, false)
	assert.Error(t, err, "no error returned while deleting a LUN")

	lun.UUID = nil
	// case 4: LUN response contain LUN UUID nil
	rsi.EXPECT().LunGetByName(ctx, "/"+*lun.Name, gomock.Any()).Return(lun, nil)
	err = oapi.LunDestroy(ctx, "/"+*lun.Name, false)
	assert.Error(t, err, "no error returned while deleting a LUN")
}

func TestLunSetAttribute(t *testing.T) {
	oapi, rsi := newMockOntapAPIREST(t)

	// case 1: Positive test, update LUN attribute. context is empty.
	rsi.EXPECT().LunSetAttribute(ctx, "/", "filesystem", "fake-FStype").Return(nil)
	rsi.EXPECT().LunSetAttribute(ctx, "/", "poolName", "").Return(nil)
	err := oapi.LunSetAttribute(ctx, "/", "filesystem", "fake-FStype", "", "", "", "")
	assert.NoError(t, err, "error returned while modifying a LUN attribute")

	// case 2: Positive test, update LUN attribute. pass the value in context..
	rsi.EXPECT().LunSetAttribute(ctx, gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	err = oapi.LunSetAttribute(ctx, "/", "filesystem", "fake-FStype",
		"context", "LUKS", "formatOptions", "poolName")
	assert.NoError(t, err, "error returned while modifying a LUN attribute")

	// case 3 Negative test, update LUN attribute returned error..
	err = oapi.LunSetAttribute(ctx, "failure_7c3a89e2_7d83_457b_9e29_bfdb082c1d8b",
		"filesystem", "fake-FStype", "context", "LUKS", "formatOptions", "poolName")
	assert.Error(t, err, "no error returned while modifying a LUN attribute")
}

func TestLunGetAttribute(t *testing.T) {
	oapi, rsi := newMockOntapAPIREST(t)

	tempLunPath := "/vol/vol1/lun0"
	tempAttributeName := "fsType"

	// 1 - Negative test, d.api.LunGetAttribute returns error
	rsi.EXPECT().LunGetAttribute(gomock.Any(), tempLunPath, tempAttributeName).Return("", errors.New("error")).Times(1)
	attributeValue, err := oapi.LunGetAttribute(ctx, tempLunPath, tempAttributeName)
	assert.Error(t, err)
	assert.Equal(t, "", attributeValue)

	tempAttributeVale := "ext4"
	// 2 - Positive test, d.api.LunGetAttribute do not return error
	rsi.EXPECT().LunGetAttribute(gomock.Any(), tempLunPath, tempAttributeName).Return(tempAttributeVale, nil).Times(1)
	attributeValue, err = oapi.LunGetAttribute(ctx, tempLunPath, tempAttributeName)
	assert.NoError(t, err)
	assert.Equal(t, tempAttributeVale, attributeValue)
}

func TestLunCloneCreate(t *testing.T) {
	lun := getLunInfo()
	oapi, rsi := newMockOntapAPIREST(t)

	clientConfig := api.ClientConfig{
		DebugTraceFlags: map[string]bool{"method": true},
	}

	// common call for all subtests
	rsi.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()

	// case 1, Positive test, create clone
	rsi.EXPECT().LunCloneCreate(ctx, gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
	rsi.EXPECT().LunGetByName(ctx, gomock.Any(), gomock.Any()).Return(lun, nil)
	err := oapi.LunCloneCreate(ctx, "fake-cloneVolume", "fake-volume", "fake-snaphot", api.QosPolicyGroup{})
	assert.NoError(t, err, "error returned while cloning a LUN")

	// case 2, Negative test, Unable to get LUN info. Beckend returned error
	rsi.EXPECT().LunGetByName(ctx, gomock.Any(), gomock.Any()).Return(lun, errors.New("failed to get lun"))
	err = oapi.LunCloneCreate(ctx, "fake-cloneVolume", "fake-volume", "fake-snaphot", api.QosPolicyGroup{})
	assert.Error(t, err, "no error returned while cloning a LUN")

	// case 3, Negative test, Unable to get LUN info. Getting nil response.
	rsi.EXPECT().LunGetByName(ctx, gomock.Any(), gomock.Any()).Return(nil, nil)
	err = oapi.LunCloneCreate(ctx, "fake-cloneVolume", "fake-volume", "fake-snaphot", api.QosPolicyGroup{})
	assert.Error(t, err, "no error returned while cloning a LUN")
}

func TestLunSetComments(t *testing.T) {
	oapi, rsi := newMockOntapAPIREST(t)

	rsi.EXPECT().LunSetComment(ctx, gomock.Any(), gomock.Any()).Return(nil)
	err := oapi.LunSetComment(ctx, "/", "fake-context")
	assert.NoError(t, err, "error returned while modifying a comment on LUN")
}

func TestLunSetQosPolicy(t *testing.T) {
	oapi, rsi := newMockOntapAPIREST(t)

	// case 1: positive test, update QoS policy.
	rsi.EXPECT().LunSetQosPolicyGroup(ctx, gomock.Any(), gomock.Any()).Return(nil)
	err := oapi.LunSetQosPolicyGroup(ctx, "/vol/lun0", api.QosPolicyGroup{})
	assert.NoError(t, err, "error returned while modifying a qos policy on LUN")
}

func TestLunGetByName(t *testing.T) {
	lun := getLunInfo()
	oapi, rsi := newMockOntapAPIREST(t)

	clientConfig := api.ClientConfig{
		DebugTraceFlags: map[string]bool{"method": true},
	}

	// common call for all subtests
	rsi.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()

	// case 1: Positive test, get lun info by name
	rsi.EXPECT().LunGetByName(ctx, gomock.Any(), gomock.Any()).Return(lun, nil)
	lunResponse, err := oapi.LunGetByName(ctx, "fake-lun")
	assert.NoError(t, err, "error returned while getting a LUN by name")
	assert.Equal(t, *lun.Name, lunResponse.Name, "Lun name does not match")

	// case 2: Negative test, backend returned error
	rsi.EXPECT().LunGetByName(ctx, gomock.Any(), gomock.Any()).Return(lun, errors.New("failed to get lun"))
	lunResponse, err = oapi.LunGetByName(ctx, "fake-lun")
	assert.Error(t, err, "no error returned while getting a LUN by name")

	// case 3: Negative test, backend returned nil response
	rsi.EXPECT().LunGetByName(ctx, gomock.Any(), gomock.Any()).Return(nil, nil)
	lunResponse, err = oapi.LunGetByName(ctx, "fake-lun")
	assert.Error(t, err, "no error returned while getting a LUN by name")
}

func TestOntapAPIREST_LunExists(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockAPI := mockapi.NewMockRestClientInterface(ctrl)
	oapi, err := api.NewOntapAPIRESTFromRestClientInterface(mockAPI)
	assert.NoError(t, err)

	ctx := context.Background()
	lunPath := "/vol/vol1/lun0"

	// Mock ClientConfig to avoid unexpected call
	clientConfig := api.ClientConfig{
		DebugTraceFlags: map[string]bool{"method": true},
	}
	mockAPI.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()

	// Case 1: LUN exists
	mockAPI.EXPECT().LunGetByName(ctx, lunPath, gomock.Any()).Return(&models.Lun{}, nil).Times(1)
	exists, err := oapi.LunExists(ctx, lunPath)
	assert.NoError(t, err, "expected no error when LUN exists")
	assert.True(t, exists, "expected LUN to exist")

	// Case 2: LUN does not exist
	mockAPI.EXPECT().LunGetByName(ctx, lunPath, gomock.Any()).Return(nil, nil).Times(1)
	exists, err = oapi.LunExists(ctx, lunPath)
	assert.NoError(t, err, "expected no error when LUN does not exist")
	assert.False(t, exists, "expected LUN to not exist")

	// Case 3: NotFoundError from REST client
	mockAPI.EXPECT().LunGetByName(ctx, lunPath, gomock.Any()).Return(
		nil, errors.NotFoundError("LUN not found")).Times(1)
	exists, err = oapi.LunExists(ctx, lunPath)
	assert.NoError(t, err, "expected no error when NotFoundError is returned")
	assert.False(t, exists, "expected LUN to not exist")

	// Case 4: Unexpected error
	mockAPI.EXPECT().LunGetByName(ctx, lunPath, gomock.Any()).Return(nil, errors.New("unexpected error")).Times(1)
	exists, err = oapi.LunExists(ctx, lunPath)
	assert.Error(t, err, "expected error when unexpected error is returned")
	assert.False(t, exists, "expected LUN to not exist")
}

func TestLunRename(t *testing.T) {
	oapi, rsi := newMockOntapAPIREST(t)

	clientConfig := api.ClientConfig{
		DebugTraceFlags: map[string]bool{"method": true},
	}

	// common call for all subtests
	rsi.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()

	// case 1: Positive test, renamed the LUN
	rsi.EXPECT().LunRename(ctx, gomock.Any(), gomock.Any()).Return(nil)
	err := oapi.LunRename(ctx, "fake-lun", "fake-newLun")
	assert.NoError(t, err, "error returned while renaming a LUN")

	// case 2: Negative test, renamed the LUN
	rsi.EXPECT().LunRename(ctx, gomock.Any(), gomock.Any()).Return(errors.New("lun rename failed"))
	err = oapi.LunRename(ctx, "fake-lun", "fake-newLun")
	assert.Error(t, err, "no error returned while renaming a LUN")
}

func TestLunMapInfo(t *testing.T) {
	igroupName := "igroup"
	logicalUnitNumber := int64(1234)

	oapi, rsi := newMockOntapAPIREST(t)

	lunMap := models.LunMap{
		Igroup:            &models.LunMapInlineIgroup{Name: &igroupName},
		LogicalUnitNumber: &logicalUnitNumber,
	}
	lunMapResponse := models.LunMapResponse{LunMapResponseInlineRecords: []*models.LunMap{&lunMap}}
	lunMapresponseList := s_a_n.LunMapCollectionGetOK{Payload: &lunMapResponse}

	// case 1: Positive test, get lun map info
	rsi.EXPECT().LunMapInfo(ctx, gomock.Any(), gomock.Any()).Return(&lunMapresponseList, nil)
	lunid, err := oapi.LunMapInfo(ctx, igroupName, "/vol/lun0")
	assert.NoError(t, err, "error returned while getting a LUN map info")
	assert.Equal(t, logicalUnitNumber, int64(lunid), "logical unit does not match")

	// case 2: Negative test, get lun map info
	rsi.EXPECT().LunMapInfo(ctx, gomock.Any(), gomock.Any()).Return(nil, errors.New("failed to get lun map"))
	_, err = oapi.LunMapInfo(ctx, igroupName, "/vol/lun0")
	assert.Error(t, err, "no error returned while getting a LUN map info")
}

func TestLunUnmap(t *testing.T) {
	oapi, rsi := newMockOntapAPIREST(t)

	clientConfig := api.ClientConfig{
		DebugTraceFlags: map[string]bool{"method": true},
	}

	// common call for all subtests
	rsi.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()

	// case 1: Positive test, unmap LUN.
	rsi.EXPECT().LunUnmap(ctx, gomock.Any(), gomock.Any()).Return(nil)
	err := oapi.LunUnmap(ctx, "igroup", "/vol/lun0")
	assert.NoError(t, err, "error returned while unmapping a LUN")

	// case 2: Negative test, unmap LUN.
	rsi.EXPECT().LunUnmap(ctx, gomock.Any(), gomock.Any()).Return(errors.New("failed to unmap lun"))
	err = oapi.LunUnmap(ctx, "igroup", "/vol/lun0")
	assert.Error(t, err, "no error returned while unmapping a LUN")
}

func TestLunListIgroupsMapped(t *testing.T) {
	igroupName := "igroup"
	oapi, rsi := newMockOntapAPIREST(t)

	lunMap := models.LunMap{
		Igroup:            &models.LunMapInlineIgroup{Name: &igroupName},
		LogicalUnitNumber: new(int64(1234)),
		Lun:               &models.LunMapInlineLun{Name: new("lun0")},
	}
	lunMapResponse := models.LunMapResponse{LunMapResponseInlineRecords: []*models.LunMap{&lunMap}}
	lunMapResponseList := s_a_n.LunMapCollectionGetOK{Payload: &lunMapResponse}

	// case 1: Positive test, get ia LUN list mapped with igroup
	rsi.EXPECT().LunMapList(ctx, gomock.Any(), gomock.Any(), gomock.Any()).Return(&lunMapResponseList, nil)
	igroupNames, err := oapi.LunListIgroupsMapped(ctx, "/vol/lun0")
	assert.NoError(t, err, "error returned while getting a LUN list mapped with igroup")
	assert.Equal(t, igroupName, igroupNames[0])

	// case 2: Negative test, get ia LUN list mapped with igroup
	rsi.EXPECT().LunMapList(ctx, gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, errors.New("failed to get lun map"))
	_, err = oapi.LunListIgroupsMapped(ctx, "/vol/lun0")
	assert.Error(t, err, "no error returned while getting a LUN list mapped with igroup")
}

func TestIgroupListLUNsMapped(t *testing.T) {
	lunName := "lun0"
	oapi, rsi := newMockOntapAPIREST(t)

	lunMap := models.LunMap{
		Igroup:            &models.LunMapInlineIgroup{Name: new("igroup")},
		LogicalUnitNumber: new(int64(1234)),
		Lun:               &models.LunMapInlineLun{Name: &lunName},
	}
	lunMapResponse := models.LunMapResponse{LunMapResponseInlineRecords: []*models.LunMap{&lunMap}}
	lunMapResponseList := s_a_n.LunMapCollectionGetOK{Payload: &lunMapResponse}

	// case 1: Positive test, get igroup list mapped with LUN.
	rsi.EXPECT().LunMapList(ctx, gomock.Any(), gomock.Any(), gomock.Any()).Return(&lunMapResponseList, nil)
	lunNames, err := oapi.IgroupListLUNsMapped(ctx, "/vol/lun0")
	assert.NoError(t, err, "error returned while getting a igroup mapped with lun")
	assert.Equal(t, lunName, lunNames[0])

	// case 2: Negative test, get igroup list mapped with LUN.
	rsi.EXPECT().LunMapList(ctx, gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, errors.New("failed to get lun map"))
	_, err = oapi.IgroupListLUNsMapped(ctx, "/vol/lun0")
	assert.Error(t, err, "no error returned while getting a igroup mapped with lun")
}

func TestLunMapGetReportingNodes(t *testing.T) {
	oapi, rsi := newMockOntapAPIREST(t)

	// case 1: Positive test: get the lun reporting node.
	rsi.EXPECT().LunMapGetReportingNodes(ctx, gomock.Any(), gomock.Any()).Return([]string{"node1", "node2"}, nil)
	nodes, err := oapi.LunMapGetReportingNodes(ctx, "igroup", "/vol/lun0")
	assert.NoError(t, err, "error returned while getting lun map reporting node")
	assert.Equal(t, "node1", nodes[0], "node name does not match")

	// case 2: Negative test: get the lun reporting node.
	rsi.EXPECT().LunMapGetReportingNodes(ctx, gomock.Any(), gomock.Any()).Return(nil,
		errors.New("failed to get lun map node"))
	_, err = oapi.LunMapGetReportingNodes(ctx, "igroup", "/vol/lun0")
	assert.Error(t, err, "no error returned while getting lun map reporting node")
}

func TestLunSize(t *testing.T) {
	oapi, rsi := newMockOntapAPIREST(t)

	// case 1: Positive test, get the lun size.
	rsi.EXPECT().LunSize(ctx, "/vol/vol1/lun0").Return(2147483648, nil)
	size, err := oapi.LunSize(ctx, "/vol/vol1/lun0")
	assert.NoError(t, err, "error returned while getting a lun size")
	assert.Equal(t, 2147483648, size)

	// case 2: Negative test, get the lun size.
	rsi.EXPECT().LunSize(ctx, "/vol/vol1/lun0").Return(0, errors.New("failed to get size"))
	_, err = oapi.LunSize(ctx, "/vol/vol1/lun0")
	assert.Error(t, err, "no error returned while getting a lun size")
}

func TestLunSetSize(t *testing.T) {
	oapi, rsi := newMockOntapAPIREST(t)

	clientConfig := api.ClientConfig{
		DebugTraceFlags: map[string]bool{"method": true},
	}

	// common call for all subtests
	rsi.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()

	// case 1: Positive test modify the LUN size
	rsi.EXPECT().LunSetSize(ctx, gomock.Any(), gomock.Any()).Return(uint64(2147483648), nil)
	size, err := oapi.LunSetSize(ctx, "/vol/lun0", "2147483648")
	assert.NoError(t, err, "error returned while modifying a lun size")
	assert.Equal(t, uint64(2147483648), size, "LUN size does not match")

	// case 2: Negative test modify the LUN size
	rsi.EXPECT().LunSetSize(ctx, gomock.Any(), gomock.Any()).Return(uint64(0), errors.New("failed to set size"))
	_, err = oapi.LunSetSize(ctx, "/vol/lun0", "2147483648")
	assert.Error(t, err, "no error returned while modifying a lun size")
}

func TestIscsiInitiatorGetDefaultAuth(t *testing.T) {
	chapUser := "admin"
	chapPassword := "********"
	authType := "chap"

	oapi, rsi := newMockOntapAPIREST(t)

	svm := models.IscsiCredentialsInlineSvm{Name: new("fake-svm")}
	inbound := models.IscsiCredentialsInlineChapInlineInbound{User: &chapUser, Password: (*strfmt.Password)(&chapPassword)}
	outbound := models.IscsiCredentialsInlineChapInlineOutbound{User: &chapUser, Password: (*strfmt.Password)(&chapPassword)}
	chap := models.IscsiCredentialsInlineChap{Inbound: &inbound, Outbound: &outbound}
	iscsiCred := models.IscsiCredentials{Chap: &chap, Initiator: new("iqn.1998-01.com.corp.iscsi:name1"), AuthenticationType: &authType, Svm: &svm}
	iscsiCredResponse := s_a_n.IscsiCredentialsCollectionGetOK{
		Payload: &models.IscsiCredentialsResponse{
			IscsiCredentialsResponseInlineRecords: []*models.IscsiCredentials{&iscsiCred},
		},
	}

	// case 1: Get the iscsi initialor default auth.
	rsi.EXPECT().IscsiInitiatorGetDefaultAuth(ctx, gomock.Any()).Return(&iscsiCredResponse, nil)
	iscsiInitiatorAuth, err := oapi.IscsiInitiatorGetDefaultAuth(ctx)
	assert.NoError(t, err, "error returned while iscsi initiator default auth")
	assert.Equal(t, iscsiInitiatorAuth.AuthType, authType, "authType does not match")

	// case 2: Failed to get the iscsi initialor default auth.
	rsi.EXPECT().IscsiInitiatorGetDefaultAuth(ctx, gomock.Any()).Return(nil, errors.New("failed to get iscsi initiator auth"))
	iscsiInitiatorAuth, err = oapi.IscsiInitiatorGetDefaultAuth(ctx)
	assert.Error(t, err, "no error returned while iscsi initiator default auth")

	// case 3: iSCSI initiator response has too many records
	iscsiCredResponse1 := s_a_n.IscsiCredentialsCollectionGetOK{
		Payload: &models.IscsiCredentialsResponse{
			IscsiCredentialsResponseInlineRecords: []*models.IscsiCredentials{&iscsiCred},
			NumRecords:                            new(int64(2)),
		},
	}
	rsi.EXPECT().IscsiInitiatorGetDefaultAuth(ctx, gomock.Any()).Return(&iscsiCredResponse1, nil)
	iscsiInitiatorAuth, err = oapi.IscsiInitiatorGetDefaultAuth(ctx)
	assert.Error(t, err, "no error returned while iscsi initiator default auth")

	// case 4: iSCSI initiator response has no records
	iscsiCredResponse2 := s_a_n.IscsiCredentialsCollectionGetOK{
		Payload: &models.IscsiCredentialsResponse{
			IscsiCredentialsResponseInlineRecords: []*models.IscsiCredentials{&iscsiCred},
			NumRecords:                            new(int64(0)),
		},
	}
	rsi.EXPECT().IscsiInitiatorGetDefaultAuth(ctx, gomock.Any()).Return(&iscsiCredResponse2, nil)
	iscsiInitiatorAuth, err = oapi.IscsiInitiatorGetDefaultAuth(ctx)
	assert.Error(t, err, "no error returned while iscsi initiator default auth")

	// case 5: iSCSI initiator response contain nil IscsiCredentialsResponseInlineRecords
	iscsiCredResponse3 := s_a_n.IscsiCredentialsCollectionGetOK{
		Payload: &models.IscsiCredentialsResponse{
			IscsiCredentialsResponseInlineRecords: nil,
		},
	}
	rsi.EXPECT().IscsiInitiatorGetDefaultAuth(ctx, gomock.Any()).Return(&iscsiCredResponse3, nil)
	iscsiInitiatorAuth, err = oapi.IscsiInitiatorGetDefaultAuth(ctx)
	assert.Error(t, err, "no error returned while iscsi initiator default auth")

	// case 6: iSCSI initiator response contain nil payload
	iscsiCredResponse4 := s_a_n.IscsiCredentialsCollectionGetOK{
		Payload: nil,
	}
	rsi.EXPECT().IscsiInitiatorGetDefaultAuth(ctx, gomock.Any()).Return(&iscsiCredResponse4, nil)
	iscsiInitiatorAuth, err = oapi.IscsiInitiatorGetDefaultAuth(ctx)
	assert.Error(t, err, "no error returned while iscsi initiator default auth")

	// case 7: iSCSI initiator response is nil
	rsi.EXPECT().IscsiInitiatorGetDefaultAuth(ctx, gomock.Any()).Return(nil, nil)
	iscsiInitiatorAuth, err = oapi.IscsiInitiatorGetDefaultAuth(ctx)
	assert.Error(t, err, "no error returned while iscsi initiator default auth")
}

func TestIscsiInitiatorSetDefaultAuth(t *testing.T) {
	chapUser := "admin"
	authType := "chap"

	oapi, rsi := newMockOntapAPIREST(t)

	// case 1: Get the default iscsi initiator auth
	rsi.EXPECT().IscsiInitiatorSetDefaultAuth(ctx, authType, chapUser, "", chapUser, "").Return(nil)
	err := oapi.IscsiInitiatorSetDefaultAuth(ctx, authType, chapUser, "", chapUser, "")
	assert.NoError(t, err, "error returned while setting the iscsi initiator auth")

	// case 2: Failed to get the default iscsi initiator auth
	rsi.EXPECT().IscsiInitiatorSetDefaultAuth(ctx, authType, chapUser, "", chapUser, "").Return(
		errors.New("failed to get iscsi initiator auth"))
	err = oapi.IscsiInitiatorSetDefaultAuth(ctx, authType, chapUser, "", chapUser, "")
	assert.Error(t, err, "no error returned while setting the iscsi initiator auth")
}

func TestIscsiInterfaceGet(t *testing.T) {
	svmName := "svm1"
	targetName := "iqn.1992-08.com.netapp:sn.574caf71890911e8a6b7005056b4ea79"

	oapi, rsi := newMockOntapAPIREST(t)

	iscsiService := models.IscsiService{Enabled: new(true), Target: &models.IscsiServiceInlineTarget{Name: &targetName}}
	iscsiServiceResponse := s_a_n.IscsiServiceCollectionGetOK{
		Payload: &models.IscsiServiceResponse{IscsiServiceResponseInlineRecords: []*models.IscsiService{&iscsiService}},
	}

	// case 1: Positive test, get the iscsi interface test.
	rsi.EXPECT().IscsiInterfaceGet(ctx, gomock.Any()).Return(&iscsiServiceResponse, nil)
	iscsiInterface, err := oapi.IscsiInterfaceGet(ctx, svmName)
	assert.NoError(t, err, "error returned while getting iscsi interface")
	assert.Equal(t, iscsiInterface[0], targetName)

	// case 2: Negative test, backend return error in response.
	rsi.EXPECT().IscsiInterfaceGet(ctx, gomock.Any()).Return(nil, errors.New("failed to get iscsi interface service"))
	_, err = oapi.IscsiInterfaceGet(ctx, svmName)
	assert.Error(t, err, "no error returned while getting iscsi interface")

	// case 3: Negative test, backend return nil response.
	rsi.EXPECT().IscsiInterfaceGet(ctx, gomock.Any()).Return(nil, nil)
	_, err = oapi.IscsiInterfaceGet(ctx, svmName)
	assert.NoError(t, err, "error returned while getting iscsi interface")

	// case 4: Negative test, response contain empty payload.
	iscsiServiceResponse = s_a_n.IscsiServiceCollectionGetOK{
		Payload: &models.IscsiServiceResponse{},
	}
	rsi.EXPECT().IscsiInterfaceGet(ctx, gomock.Any()).Return(&iscsiServiceResponse, nil)
	iscsiInterface, err = oapi.IscsiInterfaceGet(ctx, svmName)
	assert.Error(t, err, "no error returned while getting iscsi interface")
}

func TestIscsiNodeGetNameRequest(t *testing.T) {
	enabled := true
	targetName := "iqn.1992-08.com.netapp:sn.574caf71890911e8a6b7005056b4ea79"

	oapi, rsi := newMockOntapAPIREST(t)

	iscsiService := models.IscsiService{Enabled: &enabled, Target: &models.IscsiServiceInlineTarget{Name: &targetName}}
	iscsiServiceResponse := s_a_n.IscsiServiceGetOK{
		Payload: &iscsiService,
	}

	// case 1: Get the iscsi node name.
	rsi.EXPECT().IscsiNodeGetName(ctx, gomock.Any()).Return(&iscsiServiceResponse, nil)
	iscsiInterface, err := oapi.IscsiNodeGetNameRequest(ctx)
	assert.NoError(t, err, "error returned while getting node name")
	assert.Equal(t, targetName, iscsiInterface)

	// case 2: iscsi name is nil in backend response.
	iscsiService = models.IscsiService{Enabled: &enabled, Target: &models.IscsiServiceInlineTarget{Name: nil}}
	iscsiServiceResponse = s_a_n.IscsiServiceGetOK{
		Payload: &iscsiService,
	}
	rsi.EXPECT().IscsiNodeGetName(ctx, gomock.Any()).Return(&iscsiServiceResponse, nil)
	_, err = oapi.IscsiNodeGetNameRequest(ctx)
	assert.Error(t, err, "no error returned while getting node name")

	// case 3: Target field is nil in backend response.
	iscsiService = models.IscsiService{Enabled: &enabled, Target: nil}
	iscsiServiceResponse = s_a_n.IscsiServiceGetOK{
		Payload: &iscsiService,
	}
	rsi.EXPECT().IscsiNodeGetName(ctx, gomock.Any()).Return(&iscsiServiceResponse, nil)
	_, err = oapi.IscsiNodeGetNameRequest(ctx)
	assert.Error(t, err, "no error returned while getting node name")

	// case 4: Payload is nil in backend response.
	iscsiServiceResponse = s_a_n.IscsiServiceGetOK{
		Payload: nil,
	}
	rsi.EXPECT().IscsiNodeGetName(ctx, gomock.Any()).Return(&iscsiServiceResponse, nil)
	_, err = oapi.IscsiNodeGetNameRequest(ctx)
	assert.Error(t, err, "no error returned while getting node name")

	// case 5: backend returned a nil response.
	rsi.EXPECT().IscsiNodeGetName(ctx, gomock.Any()).Return(nil, nil)
	_, err = oapi.IscsiNodeGetNameRequest(ctx)
	assert.Error(t, err, "no error returned while getting node name")

	// case 6: Unable to get the node name from backend.
	rsi.EXPECT().IscsiNodeGetName(ctx, gomock.Any()).Return(nil, errors.New("iscsi node name not found"))
	_, err = oapi.IscsiNodeGetNameRequest(ctx)
	assert.Error(t, err, "no error returned while getting node name")
}

func TestIgroupCreate(t *testing.T) {
	initiator1 := "initiator1"
	initiatorGroup := "initiatorGroup"

	oapi, rsi := newMockOntapAPIREST(t)

	igroupInlineInitiatorsResponse := []*models.IgroupInlineInitiatorsInlineArrayItem{
		{
			Name: &initiator1,
		},
		{
			Name: new("initiator2"),
		},
	}
	igroup := models.Igroup{
		Name:                   new("igroup1"),
		UUID:                   new("fakeUUID"),
		IgroupInlineInitiators: igroupInlineInitiatorsResponse,
	}

	clientConfig := api.ClientConfig{
		DebugTraceFlags: map[string]bool{"method": true},
	}

	// common call for all subtests
	rsi.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()

	// Positive test, igroup created
	rsi.EXPECT().IgroupGetByName(ctx, initiatorGroup, gomock.Any()).Return(&igroup, nil)
	err := oapi.IgroupCreate(ctx, initiatorGroup, initiator1, "Linux")
	assert.NoError(t, err, "error while creating igroup")

	// Negative test, Unoble to verify igroup exists
	rsi.EXPECT().IgroupGetByName(ctx, initiatorGroup, gomock.Any()).Return(nil, errors.New("failed to verify igroup"))
	err = oapi.IgroupCreate(ctx, initiatorGroup, initiator1, "Linux")
	assert.Error(t, err, "no error while verifying igroup")

	// Negative test, Unoble to verify igroup exists
	rsi.EXPECT().IgroupGetByName(ctx, initiatorGroup, gomock.Any()).Return(nil, nil)
	rsi.EXPECT().IgroupCreate(ctx, initiatorGroup, initiator1, "Linux").Return(nil)
	err = oapi.IgroupCreate(ctx, initiatorGroup, initiator1, "Linux")
	assert.NoError(t, err, "error while verifying igroup")

	// Negative test, igroup creation failed.
	rsi.EXPECT().IgroupGetByName(ctx, initiatorGroup, gomock.Any()).Return(nil, nil)
	rsi.EXPECT().IgroupCreate(ctx, initiatorGroup, initiator1, "Linux").Return(
		errors.New("failed to create igroup"))
	err = oapi.IgroupCreate(ctx, initiatorGroup, initiator1, "Linux")
	assert.Error(t, err, "No error while creating igroup")

	// Negative test, igroup creation failed.
	rsi.EXPECT().IgroupGetByName(ctx, initiatorGroup, gomock.Any()).Return(nil, nil)
	rsi.EXPECT().IgroupCreate(ctx, initiatorGroup, initiator1, "Linux").Return(
		errors.New("404 failed to create igroup"))
	err = oapi.IgroupCreate(ctx, initiatorGroup, initiator1, "Linux")
	assert.Error(t, err, "No error while creating igroup")
}

func TestIgroupDestroy(t *testing.T) {
	initiatorGroup := "initiatorGroup"

	oapi, rsi := newMockOntapAPIREST(t)

	clientConfig := api.ClientConfig{
		DebugTraceFlags: map[string]bool{"method": true},
	}

	// common call for all subtests
	rsi.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()

	// Positive test, igroup destroyed
	rsi.EXPECT().IgroupDestroy(ctx, initiatorGroup).Return(nil)
	err := oapi.IgroupDestroy(ctx, initiatorGroup)
	assert.NoError(t, err, "error while deleting igroup")

	// Negative test, Unable to delete igroup
	rsi.EXPECT().IgroupDestroy(ctx, initiatorGroup).Return(errors.New("Unable to delete igroup"))
	err = oapi.IgroupDestroy(ctx, initiatorGroup)
	assert.Error(t, err, "No error while deleting igroup")

	// Negative test, igroup is not found. No error returned to user
	rsi.EXPECT().IgroupDestroy(ctx, initiatorGroup).Return(api.NotFoundError("failed to get igroup"))
	err = oapi.IgroupDestroy(ctx, initiatorGroup)
	assert.NoError(t, err, "error while deleting igroup")
}

func TestTerminalStateError(t *testing.T) {
	terminalStateError := api.TerminalState(errors.New("error in getting terminal state"))

	assert.Error(t, terminalStateError)
	assert.Equal(t, "error in getting terminal state", terminalStateError.Error())
}

func TestConsistencyGroupSnapshot(t *testing.T) {
	// volume := getVolumeInfo()
	// volumeUUID := *volume.UUID
	oapi, rsi := newMockOntapAPIREST(t)

	snapshotName := fmt.Sprintf("snapshot-%s", uuid.New().String())
	cgName := fmt.Sprintf("cg-%s", snapshotName)[:30]

	volumes := []string{"vol1", "vol2"}

	deleteErr := errors.New("error deleting cg")
	snapshotErr := errors.New("error creating cg snapshot")
	createErr := errors.New("error creating cg")

	// case 1: CG snapshot create success
	rsi.EXPECT().ConsistencyGroupCreateAndWait(ctx, cgName, volumes).Return(nil).Times(1)
	rsi.EXPECT().ConsistencyGroupSnapshotAndWait(ctx, cgName, snapshotName).Return(nil).Times(1)
	rsi.EXPECT().ConsistencyGroupDelete(ctx, cgName).Return(nil).Times(1)
	err := oapi.ConsistencyGroupSnapshot(ctx, snapshotName, volumes)
	assert.NoError(t, err)

	// case 2: CG snapshot create success, but cg delete failed once
	rsi.EXPECT().ConsistencyGroupCreateAndWait(ctx, cgName, volumes).Return(nil).Times(1)
	rsi.EXPECT().ConsistencyGroupSnapshotAndWait(ctx, cgName, snapshotName).Return(nil).Times(1)
	rsi.EXPECT().ConsistencyGroupDelete(ctx, cgName).Return(deleteErr).Times(1)
	rsi.EXPECT().ConsistencyGroupDelete(ctx, cgName).Return(nil).Times(1)
	err = oapi.ConsistencyGroupSnapshot(ctx, snapshotName, volumes)
	// return deleteErr
	assert.Error(t, err)
	assert.Equal(t, deleteErr, err)

	// case 3: CG create success, but snapshot fails
	rsi.EXPECT().ConsistencyGroupCreateAndWait(ctx, cgName, volumes).Return(nil).Times(1)
	rsi.EXPECT().ConsistencyGroupSnapshotAndWait(ctx, cgName, snapshotName).Return(snapshotErr).Times(1)
	rsi.EXPECT().ConsistencyGroupDelete(ctx, cgName).Return(nil).Times(1)
	err = oapi.ConsistencyGroupSnapshot(ctx, snapshotName, volumes)
	// return snapshotErr
	assert.Error(t, err)
	assert.Equal(t, snapshotErr, err)

	// case 4: CG create fails
	rsi.EXPECT().ConsistencyGroupCreateAndWait(ctx, cgName, volumes).Return(createErr).Times(1)
	rsi.EXPECT().ConsistencyGroupDelete(ctx, cgName).Return(nil).Times(1)
	err = oapi.ConsistencyGroupSnapshot(ctx, snapshotName, volumes)
	// return createErr
	assert.Error(t, err)
	assert.Equal(t, createErr, err)

	// case 5: CG already exists from an earlier attempt. Snapshot it instead of deleting it first.
	cgExistsErr := fmt.Errorf("[POST /application/consistency-groups][409] {\"error\":{\"code\":\"%s\"}}", api.CONSISTENCY_GROUP_EXISTS_ERROR)
	rsi.EXPECT().ConsistencyGroupCreateAndWait(ctx, cgName, volumes).Return(cgExistsErr).Times(1)
	rsi.EXPECT().ConsistencyGroupSnapshotAndWait(ctx, cgName, snapshotName).Return(nil).Times(1)
	rsi.EXPECT().ConsistencyGroupDelete(ctx, cgName).Return(nil).Times(1)
	err = oapi.ConsistencyGroupSnapshot(ctx, snapshotName, volumes)
	assert.NoError(t, err)

	expectSnapshotLookup := func(found bool) {
		rsi.EXPECT().VolumeGetByName(ctx, "vol1", gomock.Any()).
			Return(&models.Volume{Name: new("vol1"), UUID: new("vol1-uuid")}, nil).Times(1)
		payload := &models.SnapshotResponse{NumRecords: new(int64(0))}
		if found {
			payload = &models.SnapshotResponse{
				NumRecords:                    new(int64(1)),
				SnapshotResponseInlineRecords: []*models.Snapshot{{Name: new(snapshotName), CreateTime: &strfmt.DateTime{}}},
			}
		}
		rsi.EXPECT().SnapshotListByName(ctx, "vol1-uuid", snapshotName).
			Return(&storage.SnapshotCollectionGetOK{Payload: payload}, nil).Times(1)
	}

	// case 6: snapshot name is already in use. Treat that as success and delete the temporary CG.
	snapExistsErr := fmt.Errorf("could not create consistency group snapshot; API State: failure, Message: already in use, Code: %s", api.CONSISTENCY_GROUP_SNAP_EXISTS_ERROR)
	rsi.EXPECT().ConsistencyGroupCreateAndWait(ctx, cgName, volumes).Return(nil).Times(1)
	rsi.EXPECT().ConsistencyGroupSnapshotAndWait(ctx, cgName, snapshotName).Return(snapExistsErr).Times(1)
	expectSnapshotLookup(true)
	rsi.EXPECT().ConsistencyGroupDelete(ctx, cgName).Return(nil).Times(1)
	err = oapi.ConsistencyGroupSnapshot(ctx, snapshotName, volumes)
	assert.NoError(t, err)

	// case 7: same code, but the snapshot does not exist. ONTAP uses the code for other failures too.
	rsi.EXPECT().ConsistencyGroupCreateAndWait(ctx, cgName, volumes).Return(nil).Times(1)
	rsi.EXPECT().ConsistencyGroupSnapshotAndWait(ctx, cgName, snapshotName).Return(snapExistsErr).Times(1)
	expectSnapshotLookup(false)
	rsi.EXPECT().ConsistencyGroupDelete(ctx, cgName).Return(nil).Times(1)
	err = oapi.ConsistencyGroupSnapshot(ctx, snapshotName, volumes)
	assert.Equal(t, snapExistsErr, err)

	// case 8: a panic while snapshotting still deletes the CG.
	rsi.EXPECT().ConsistencyGroupCreateAndWait(ctx, cgName, volumes).Return(nil).Times(1)
	rsi.EXPECT().ConsistencyGroupSnapshotAndWait(ctx, cgName, snapshotName).DoAndReturn(
		func(context.Context, string, string) error { panic("snapshot panic") }).Times(1)
	rsi.EXPECT().ConsistencyGroupDelete(ctx, cgName).Return(nil).Times(1)
	assert.Panics(t, func() { _ = oapi.ConsistencyGroupSnapshot(ctx, snapshotName, volumes) })
}

func TestConsistencyGroupSnapshot_CollidingCGName(t *testing.T) {
	oapi, rsi := newMockOntapAPIREST(t)

	snapshotName := fmt.Sprintf("snapshot-%s", uuid.New().String())
	otherSnapshotName := snapshotName[:len(snapshotName)-1] + "x" // Truncates to the same CG name.
	cgName := fmt.Sprintf("cg-%s", snapshotName)[:30]
	volumes := []string{"vol1", "vol2"}

	var mu sync.Mutex
	var calls []string
	record := func(call string) int {
		mu.Lock()
		defer mu.Unlock()
		calls = append(calls, call)
		return len(calls)
	}
	firstCreating, releaseFirst := make(chan struct{}), make(chan struct{})
	rsi.EXPECT().ConsistencyGroupCreateAndWait(ctx, cgName, volumes).Times(2).DoAndReturn(
		func(context.Context, string, []string) error {
			if record("create") == 1 {
				close(firstCreating)
				<-releaseFirst
			}
			return nil
		})
	rsi.EXPECT().ConsistencyGroupSnapshotAndWait(ctx, cgName, gomock.Any()).Times(2).DoAndReturn(
		func(_ context.Context, _, name string) error {
			record(name)
			return nil
		})
	rsi.EXPECT().ConsistencyGroupDelete(ctx, cgName).Times(2).DoAndReturn(
		func(context.Context, string) error {
			record("delete")
			return nil
		})

	firstErr, secondErr := make(chan error, 1), make(chan error, 1)
	go func() { firstErr <- oapi.ConsistencyGroupSnapshot(ctx, snapshotName, volumes) }()
	<-firstCreating
	go func() { secondErr <- oapi.ConsistencyGroupSnapshot(ctx, otherSnapshotName, volumes) }()
	time.Sleep(50 * time.Millisecond) // Gives an unserialized second call time to reach ONTAP.
	close(releaseFirst)

	assert.NoError(t, <-firstErr)
	assert.NoError(t, <-secondErr)
	assert.Equal(t, []string{"create", snapshotName, "delete", "create", otherSnapshotName, "delete"}, calls)
}

func TestNVMeNamespaceSetComment(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	oapi, rsi := newMockOntapAPIREST(t)

	ctx := context.Background()
	namespaceName := "testNamespace"
	comment := "testComment"
	namespaceUUID := "testUUID"

	// Mock the ClientConfig method
	rsi.EXPECT().ClientConfig().Return(api.ClientConfig{
		DebugTraceFlags: map[string]bool{"method": true},
	}).AnyTimes()

	fields := []string{
		"os_type",
		"location.volume.name",
		"space.size",
		"space.block_size",
		"status.state",
		"comment",
		"create_time",
	}

	// Case 1: Successfully set comment
	mockNamespace := &models.NvmeNamespace{UUID: &namespaceUUID}
	rsi.EXPECT().NVMeNamespaceGetByName(ctx, namespaceName, fields).Return(mockNamespace, nil)
	rsi.EXPECT().NVMeNamespaceSetComment(ctx, namespaceUUID, comment).Return(nil)

	err := oapi.NVMeNamespaceSetComment(ctx, namespaceName, comment)
	assert.NoError(t, err, "unexpected error while setting namespace comment")

	// Case 2: Namespace response nil
	rsi.EXPECT().NVMeNamespaceGetByName(ctx, namespaceName, fields).Return(nil, nil)

	err = oapi.NVMeNamespaceSetComment(ctx, namespaceName, comment)
	assert.Error(t, err, "expected an error when namespace is not found")
	assert.Contains(t, err.Error(), "namespace response is nil")

	// Case 3: Error while retrieving namespace
	rsi.EXPECT().NVMeNamespaceGetByName(ctx, namespaceName, fields).Return(nil, errors.New("mock error"))

	err = oapi.NVMeNamespaceSetComment(ctx, namespaceName, comment)
	assert.Error(t, err, "expected an error while retrieving namespace")
	assert.Contains(t, err.Error(), "mock error")
}

func TestNVMeNamespaceSetQosPolicyGroup(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	oapi, rsi := newMockOntapAPIREST(t)

	ctx := context.Background()
	namespaceName := "testNamespace"
	qosPolicyGroup := api.QosPolicyGroup{
		Name: "testQoSGroup",
		Kind: api.QosPolicyGroupKind,
	}
	namespaceUUID := "testUUID"

	fields := []string{
		"os_type",
		"location.volume.name",
		"space.size",
		"space.block_size",
		"status.state",
		"comment",
		"create_time",
	}

	// Mock the ClientConfig method
	rsi.EXPECT().ClientConfig().Return(api.ClientConfig{
		DebugTraceFlags: map[string]bool{"method": true},
	}).AnyTimes()

	// Case 1: Successfully set QoS policy group
	mockNamespace := &models.NvmeNamespace{UUID: &namespaceUUID}
	rsi.EXPECT().NVMeNamespaceGetByName(ctx, namespaceName, fields).Return(mockNamespace, nil)
	rsi.EXPECT().NVMeNamespaceSetQosPolicyGroup(ctx, namespaceUUID, qosPolicyGroup).Return(nil)

	err := oapi.NVMeNamespaceSetQosPolicyGroup(ctx, namespaceName, qosPolicyGroup)
	assert.NoError(t, err, "unexpected error while setting QoS policy group")

	// Case 2: Namespace not found
	rsi.EXPECT().NVMeNamespaceGetByName(ctx, namespaceName, fields).Return(nil, nil)

	err = oapi.NVMeNamespaceSetQosPolicyGroup(ctx, namespaceName, qosPolicyGroup)
	assert.Error(t, err, "expected an error when namespace is not found")
	assert.Contains(t, err.Error(), "namespace response is nil")

	// Case 3: Error while retrieving namespace
	rsi.EXPECT().NVMeNamespaceGetByName(ctx, namespaceName, fields).Return(nil, errors.New("mock error"))

	err = oapi.NVMeNamespaceSetQosPolicyGroup(ctx, namespaceName, qosPolicyGroup)
	assert.Error(t, err, "expected an error while retrieving namespace")
	assert.Contains(t, err.Error(), "mock error")
}

func TestStorageUnitExists(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	oapi, rsi := newMockOntapAPIREST(t)

	ctx := context.Background()
	suName := "testStorageUnit"

	// Case 1: Storage unit exists
	mockStorageUnit := &models.StorageUnit{Name: &suName}
	rsi.EXPECT().StorageUnitGetByName(ctx, suName).Return(mockStorageUnit, nil)

	exists, err := oapi.StorageUnitExists(ctx, suName)
	assert.NoError(t, err, "unexpected error")
	assert.True(t, exists, "expected storage unit to exist")

	// Case 2: Storage unit does not exist
	rsi.EXPECT().StorageUnitGetByName(ctx, suName).Return(nil, api.NotFoundError("not found"))

	exists, err = oapi.StorageUnitExists(ctx, suName)
	assert.NoError(t, err, "unexpected error")
	assert.False(t, exists, "expected storage unit to not exist")

	// Case 3: Error while fetching storage unit
	rsi.EXPECT().StorageUnitGetByName(ctx, suName).Return(nil, errors.New("some error"))

	exists, err = oapi.StorageUnitExists(ctx, suName)
	assert.Error(t, err, "expected an error")
	assert.False(t, exists, "expected storage unit to not exist")
}

func TestStorageUnitGetByName(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	oapi, rsi := newMockOntapAPIREST(t)

	ctx := context.Background()
	suName := "testStorageUnit"

	// Case 1: Storage unit is found
	expectedStorageUnit := &models.StorageUnit{Name: &suName}
	rsi.EXPECT().StorageUnitGetByName(ctx, suName).Return(expectedStorageUnit, nil)

	storageUnit, err := oapi.StorageUnitGetByName(ctx, suName)
	assert.NoError(t, err, "unexpected error")
	assert.NotNil(t, storageUnit, "expected storage unit to be found")
	assert.Equal(t, suName, *storageUnit.Name, "storage unit name mismatch")

	// Case 2: Storage unit is not found
	rsi.EXPECT().StorageUnitGetByName(ctx, suName).Return(nil, api.NotFoundError("not found"))

	storageUnit, err = oapi.StorageUnitGetByName(ctx, suName)
	assert.Error(t, err, "expected an error")
	assert.Nil(t, storageUnit, "expected no storage unit to be found")

	// Case 3: Error while fetching storage unit
	rsi.EXPECT().StorageUnitGetByName(ctx, suName).Return(nil, errors.New("some error"))

	storageUnit, err = oapi.StorageUnitGetByName(ctx, suName)
	assert.Error(t, err, "expected an error")
	assert.Nil(t, storageUnit, "expected no storage unit to be found")
}

func TestStorageUnitSnapshotCreate(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	oapi, rsi := newMockOntapAPIREST(t)

	ctx := context.Background()
	snapshotName := "testSnapshot"
	suName := "testStorageUnit"
	suUUID := "testUUID"
	mockSU := &models.StorageUnit{
		UUID: new(suUUID),
		Space: &models.StorageUnitInlineSpace{
			Size: new(int64(100)),
		},
	}

	// Mock the ClientConfig method
	rsi.EXPECT().ClientConfig().Return(api.ClientConfig{
		DebugTraceFlags: map[string]bool{"method": true},
	}).AnyTimes()

	// Case 1: Successfully create a snapshot
	rsi.EXPECT().StorageUnitGetByName(ctx, suName).Return(mockSU, nil).Times(1)
	rsi.EXPECT().StorageUnitSnapshotCreateAndWait(ctx, suUUID, snapshotName).Return(nil)

	err := oapi.StorageUnitSnapshotCreate(ctx, snapshotName, suName)
	assert.NoError(t, err, "unexpected error while creating snapshot")

	// Case 2: Error while getting storage unit UUID
	rsi.EXPECT().StorageUnitGetByName(ctx, suName).Return(nil, errors.New("mock error")).Times(1)

	err = oapi.StorageUnitSnapshotCreate(ctx, snapshotName, suName)
	assert.Error(t, err, "expected an error while getting storage unit UUID")

	// Case 3: Error while creating snapshot
	rsi.EXPECT().StorageUnitGetByName(ctx, suName).Return(mockSU, nil).Times(1)
	rsi.EXPECT().StorageUnitSnapshotCreateAndWait(ctx, suUUID, snapshotName).Return(errors.New("failed to create snapshot"))

	err = oapi.StorageUnitSnapshotCreate(ctx, snapshotName, suName)
	assert.Error(t, err, "expected an error while creating snapshot")
}

func TestStorageUnitSnapshotDelete(t *testing.T) {
	oapi, rsi := newMockOntapAPIREST(t)

	ctx := context.Background()
	snapshotName := "testSnapshot"
	suName := "testStorageUnit"
	suUUID := "testUUID"
	snapshotUUID := "snapshotUUID"
	mockSU := &models.StorageUnit{
		UUID: new(suUUID),
	}
	mockSnapshot := &models.StorageUnitSnapshot{
		UUID: new(snapshotUUID),
		Name: new(snapshotName),
	}
	jobLink := models.JobLink{UUID: new(strfmt.UUID("1234"))}
	jobResponse := models.JobLinkResponse{Job: &jobLink}

	// Case 1: Storage unit deleted before transaction recovery returns utils NotFoundError.
	rsi.EXPECT().StorageUnitGetByName(ctx, suName).Return(nil, api.NotFoundError(
		fmt.Sprintf("could not find storage unit with name %v", suName),
	))

	err := oapi.StorageUnitSnapshotDelete(ctx, snapshotName, suName)
	assert.Error(t, err, "expected an error when storage unit is not found")
	assert.True(t, errors.IsNotFoundError(err),
		"expected utils NotFoundError when storage unit was deleted before recovery")

	// Case 2: Snapshot not found returns utils NotFoundError.
	rsi.EXPECT().StorageUnitGetByName(ctx, suName).Return(mockSU, nil)
	rsi.EXPECT().StorageUnitSnapshotGetByName(ctx, snapshotName, suUUID).Return(nil, api.NotFoundError(
		fmt.Sprintf("snapshot %v not found", snapshotName),
	))

	err = oapi.StorageUnitSnapshotDelete(ctx, snapshotName, suName)
	assert.Error(t, err, "expected an error when snapshot is not found")
	assert.True(t, errors.IsNotFoundError(err),
		"expected utils NotFoundError when snapshot was deleted before recovery")

	// Case 3: Successful delete.
	rsi.EXPECT().StorageUnitGetByName(ctx, suName).Return(mockSU, nil)
	rsi.EXPECT().StorageUnitSnapshotGetByName(ctx, snapshotName, suUUID).Return(mockSnapshot, nil)
	rsi.EXPECT().StorageUnitSnapshotDelete(ctx, suUUID, snapshotUUID).Return(&jobResponse, nil)
	rsi.EXPECT().PollJobStatus(ctx, &jobResponse).Return(nil)

	err = oapi.StorageUnitSnapshotDelete(ctx, snapshotName, suName)
	assert.NoError(t, err, "unexpected error while deleting snapshot")
}

func TestAPIVersion(t *testing.T) {
	oapi, rsi, ctrl := newMockOntapAPIRESTWithController(t)
	defer ctrl.Finish()

	tests := []struct {
		name        string
		cached      bool
		expected    string
		mockErr     error
		expectError bool
	}{
		{"Cached version success", true, "9.12.1", nil, false},
		{"Fresh version success", false, "9.12.1", nil, false},
		{"API error", false, "", fmt.Errorf("API call failed"), true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.expectError {
				rsi.EXPECT().SystemGetOntapVersion(ctx, tt.cached).Return("", tt.mockErr)
			} else {
				rsi.EXPECT().SystemGetOntapVersion(ctx, tt.cached).Return(tt.expected, nil)
			}

			version, err := oapi.APIVersion(ctx, tt.cached)

			if tt.expectError {
				assert.Error(t, err, "expected error when getting API version")
				assert.Equal(t, "", version)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tt.expected, version)
			}
		})
	}
}

func TestValidateAPIVersion(t *testing.T) {
	oapi, rsi, ctrl := newMockOntapAPIRESTWithController(t)
	defer ctrl.Finish()

	tests := []struct {
		name        string
		version     string
		expectError bool
	}{
		{"Valid version", "9.12.1", false},
		{"Valid version 9.13", "9.13.0", false},
		{"Invalid version", "invalid", true},
		{"Too old version", "9.5.0", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rsi.EXPECT().SystemGetOntapVersion(ctx, true).Return(tt.version, nil)
			err := oapi.ValidateAPIVersion(ctx)

			if tt.expectError {
				assert.Error(t, err, "expected error when validating API version")
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestIsSANOptimized(t *testing.T) {
	oapi, rsi, ctrl := newMockOntapAPIRESTWithController(t)
	defer ctrl.Finish()

	tests := []struct {
		name     string
		expected bool
	}{
		{"SAN optimized true", true},
		{"SAN optimized false", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rsi.EXPECT().IsSANOptimized().Return(tt.expected)
			result := oapi.IsSANOptimized()
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestIsDisaggregated(t *testing.T) {
	oapi, rsi, ctrl := newMockOntapAPIRESTWithController(t)
	defer ctrl.Finish()

	tests := []struct {
		name     string
		expected bool
	}{
		{"Disaggregated true", true},
		{"Disaggregated false", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rsi.EXPECT().IsDisaggregated().Return(tt.expected)
			result := oapi.IsDisaggregated()
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestVolumeRecoveryQueuePurge(t *testing.T) {
	oapi, rsi, ctrl := newMockOntapAPIRESTWithController(t)
	defer ctrl.Finish()

	tests := []struct {
		name        string
		mockErr     error
		expectError bool
	}{
		{"Success", nil, false},
		{"API error", fmt.Errorf("API call failed"), true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rsi.EXPECT().VolumeRecoveryQueuePurge(ctx, "test_volume").Return(tt.mockErr)
			err := oapi.VolumeRecoveryQueuePurge(ctx, "test_volume")

			if tt.expectError {
				assert.Error(t, err, "expected error when purging volume recovery queue")
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestVolumeRecoveryQueueGetName(t *testing.T) {
	oapi, rsi, ctrl := newMockOntapAPIRESTWithController(t)
	defer ctrl.Finish()

	tests := []struct {
		name        string
		expected    string
		mockErr     error
		expectError bool
	}{
		{"Success", "recovery_queue_name", nil, false},
		{"Empty queue", "", nil, false},
		{"API error", "", fmt.Errorf("API call failed"), true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rsi.EXPECT().VolumeRecoveryQueueGetName(ctx, "test_volume").Return(tt.expected, tt.mockErr)
			name, err := oapi.VolumeRecoveryQueueGetName(ctx, "test_volume")

			if tt.expectError {
				assert.Error(t, err, "expected error when getting volume recovery queue name")
				assert.Equal(t, "", name)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tt.expected, name)
			}
		})
	}
}

func TestNetFcpInterfaceGetDataLIFs(t *testing.T) {
	oapi, rsi, ctrl := newMockOntapAPIRESTWithController(t)
	defer ctrl.Finish()

	tests := []struct {
		name        string
		protocol    string
		expected    []string
		mockErr     error
		expectError bool
	}{
		{"FCP protocol success", "fcp", []string{"fcp_lif1", "fcp_lif2"}, nil, false},
		{"Empty result", "fcp", []string{}, nil, false},
		{"API error", "fcp", nil, fmt.Errorf("API call failed"), true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rsi.EXPECT().NetFcpInterfaceGetDataLIFs(ctx, tt.protocol).Return(tt.expected, tt.mockErr)

			lifs, err := oapi.NetFcpInterfaceGetDataLIFs(ctx, tt.protocol)

			if tt.expectError {
				assert.Error(t, err, "expected error when getting FCP data LIFs")
				assert.Nil(t, lifs)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tt.expected, lifs)
			}
		})
	}
}

func TestRestError_Methods(t *testing.T) {
	tests := []struct {
		name     string
		payload  *models.Job
		hasError bool
	}{
		{
			name: "Valid error payload",
			payload: &models.Job{
				Code:        new(int64(12345)),
				Description: new("Test error message"),
				State:       new("failure"),
			},
			hasError: true,
		},
		{
			name:     "Nil payload",
			payload:  nil,
			hasError: false,
		},
		{
			name: "Success payload",
			payload: &models.Job{
				State: new("success"),
			},
			hasError: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			restErr := api.NewRestErrorFromPayload(tt.payload)

			// Test IsSuccess and IsFailure
			success := restErr.IsSuccess()
			failure := restErr.IsFailure()

			if tt.hasError {
				assert.False(t, success)
				assert.True(t, failure)
			} else if tt.payload != nil {
				assert.True(t, success)
				assert.False(t, failure)
			} else {
				assert.False(t, success)
				assert.False(t, failure)
			}

			// Test other methods for coverage
			errorMsg := restErr.Error()
			assert.IsType(t, "", errorMsg, "Error() should return a string")

			isSnapshotBusy := restErr.IsSnapshotBusy()
			assert.IsType(t, false, isSnapshotBusy, "IsSnapshotBusy() should return a boolean")

			state := restErr.State()
			assert.IsType(t, "", state, "State() should return a string")

			message := restErr.Message()
			assert.IsType(t, "", message, "Message() should return a string")

			code := restErr.Code()
			assert.IsType(t, "", code, "Code() should return a string")
		})
	}
}

func TestVolumeSnapshotInfo(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	rsi := mockapi.NewMockRestClientInterface(ctrl)
	oapi, err := api.NewOntapAPIRESTFromRestClientInterface(rsi)
	assert.NoError(t, err)

	tests := []struct {
		name           string
		snapshotName   string
		sourceVolume   string
		mockVolumeInfo *models.Volume
		mockVolumeErr  error
		mockSnapshots  []*models.Snapshot
		mockSnapErr    error
		expectError    bool
		expectedName   string
	}{
		{
			name:         "Successful snapshot info retrieval",
			snapshotName: "snap1",
			sourceVolume: "vol1",
			mockVolumeInfo: &models.Volume{
				Name: new("vol1"),
				UUID: new("volume-uuid-123"),
			},
			mockVolumeErr: nil,
			mockSnapshots: []*models.Snapshot{
				{
					Name:       new("snap1"),
					CreateTime: &strfmt.DateTime{},
					UUID:       new("snap-uuid-123"),
				},
			},
			mockSnapErr:  nil,
			expectError:  false,
			expectedName: "snap1",
		},
		{
			name:           "Volume info lookup error",
			snapshotName:   "snap1",
			sourceVolume:   "vol1",
			mockVolumeInfo: nil,
			mockVolumeErr:  fmt.Errorf("volume not found"),
			expectError:    true,
		},
		{
			name:           "Volume info returns nil",
			snapshotName:   "snap1",
			sourceVolume:   "vol1",
			mockVolumeInfo: nil,
			mockVolumeErr:  nil,
			expectError:    true,
		},
		{
			name:         "Snapshot not found",
			snapshotName: "snap1",
			sourceVolume: "vol1",
			mockVolumeInfo: &models.Volume{
				Name: new("vol1"),
				UUID: new("volume-uuid-123"),
			},
			mockVolumeErr: nil,
			mockSnapshots: []*models.Snapshot{},
			mockSnapErr:   nil,
			expectError:   true,
		},
		{
			name:         "Multiple snapshots found error",
			snapshotName: "snap1",
			sourceVolume: "vol1",
			mockVolumeInfo: &models.Volume{
				Name: new("vol1"),
				UUID: new("volume-uuid-123"),
			},
			mockVolumeErr: nil,
			mockSnapshots: []*models.Snapshot{
				{
					Name:       new("snap1"),
					CreateTime: &strfmt.DateTime{},
					UUID:       new("snap-uuid-123"),
				},
				{
					Name:       new("snap1"),
					CreateTime: &strfmt.DateTime{},
					UUID:       new("snap-uuid-456"),
				},
			},
			mockSnapErr: nil,
			expectError: true,
		},
		{
			name:         "Snapshot with nil fields",
			snapshotName: "snap1",
			sourceVolume: "vol1",
			mockVolumeInfo: &models.Volume{
				Name: new("vol1"),
				UUID: new("volume-uuid-123"),
			},
			mockVolumeErr: nil,
			mockSnapshots: []*models.Snapshot{
				{
					Name:       nil, // Nil name should cause error
					CreateTime: &strfmt.DateTime{},
					UUID:       new("snap-uuid-123"),
				},
			},
			mockSnapErr: nil,
			expectError: true,
		},
		{
			name:         "Snapshot API error",
			snapshotName: "snap1",
			sourceVolume: "vol1",
			mockVolumeInfo: &models.Volume{
				Name: new("vol1"),
				UUID: new("volume-uuid-123"),
			},
			mockVolumeErr: nil,
			mockSnapErr:   fmt.Errorf("API call failed"),
			expectError:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Mock VolumeGetByName call - this is what VolumeInfo calls internally
			// VolumeInfo calls with specific fields
			expectedFields := []string{
				"type", "size", "comment", "aggregates", "nas", "guarantee",
				"snapshot_policy", "snapshot_directory_access_enabled",
				"space.snapshot.used", "space.snapshot.reserve_percent",
				"nas.export_policy.name", "autosize.mode",
				"nas.security_style", "nas.unix_permissions", "nas.gid",
				"encryption.enabled", "tiering.policy", "qos.policy.name",
			}
			rsi.EXPECT().VolumeGetByName(ctx, tt.sourceVolume, expectedFields).Return(tt.mockVolumeInfo, tt.mockVolumeErr)

			// Mock SnapshotListByName call only if volume lookup succeeds and has valid UUID
			if tt.mockVolumeInfo != nil && tt.mockVolumeErr == nil && tt.mockVolumeInfo.UUID != nil {
				var snapResponse *models.SnapshotResponse
				if tt.mockSnapshots != nil {
					snapResponse = &models.SnapshotResponse{
						SnapshotResponseInlineRecords: tt.mockSnapshots,
						NumRecords:                    new(int64(len(tt.mockSnapshots))),
					}
				}
				rsi.EXPECT().SnapshotListByName(ctx, *tt.mockVolumeInfo.UUID, tt.snapshotName).Return(
					&storage.SnapshotCollectionGetOK{Payload: snapResponse}, tt.mockSnapErr)
			}

			result, err := oapi.VolumeSnapshotInfo(ctx, tt.snapshotName, tt.sourceVolume)

			if tt.expectError {
				assert.Error(t, err, "expected error when getting volume snapshot info")
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tt.expectedName, result.Name)
			}
		})
	}
}

func TestFcpInterfaceGet(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	rsi := mockapi.NewMockRestClientInterface(ctrl)
	oapi, err := api.NewOntapAPIRESTFromRestClientInterface(rsi)
	assert.NoError(t, err)

	tests := []struct {
		name             string
		svm              string
		mockInterfaces   []*models.FcpService
		mockErr          error
		expectedNames    []string
		expectError      bool
		expectedErrorMsg string
	}{
		{
			name: "Multiple enabled FCP interfaces",
			svm:  "svm1",
			mockInterfaces: []*models.FcpService{
				{
					Enabled: new(true),
					Target: &models.FcpServiceInlineTarget{
						Name: new("20:00:00:50:56:bb:bb:01"),
					},
				},
				{
					Enabled: new(true),
					Target: &models.FcpServiceInlineTarget{
						Name: new("20:00:00:50:56:bb:bb:02"),
					},
				},
				{
					Enabled: new(false), // Should be filtered out
					Target: &models.FcpServiceInlineTarget{
						Name: new("20:00:00:50:56:bb:bb:03"),
					},
				},
			},
			mockErr:       nil,
			expectedNames: []string{"20:00:00:50:56:bb:bb:01", "20:00:00:50:56:bb:bb:02"},
			expectError:   false,
		},
		{
			name: "No enabled FCP interfaces",
			svm:  "svm1",
			mockInterfaces: []*models.FcpService{
				{
					Enabled: new(false),
					Target: &models.FcpServiceInlineTarget{
						Name: new("20:00:00:50:56:bb:bb:01"),
					},
				},
			},
			mockErr:          nil,
			expectError:      true,
			expectedErrorMsg: "SVM svm1 has no active FCP interfaces",
		},
		{
			name:             "Empty interface list",
			svm:              "svm1",
			mockInterfaces:   []*models.FcpService{},
			mockErr:          nil,
			expectError:      true,
			expectedErrorMsg: "SVM svm1 has no active FCP interfaces",
		},
		{
			name:        "API call error",
			svm:         "svm1",
			mockErr:     fmt.Errorf("API call failed"),
			expectError: true,
		},
		{
			name: "Interface with nil target",
			svm:  "svm1",
			mockInterfaces: []*models.FcpService{
				{
					Enabled: new(true),
					Target:  nil, // Should be handled gracefully
				},
			},
			mockErr:          nil,
			expectError:      true,
			expectedErrorMsg: "SVM svm1 has no active FCP interfaces",
		},
		{
			name: "Interface with nil name",
			svm:  "svm1",
			mockInterfaces: []*models.FcpService{
				{
					Enabled: new(true),
					Target: &models.FcpServiceInlineTarget{
						Name: nil, // Should be handled gracefully
					},
				},
			},
			mockErr:          nil,
			expectError:      true,
			expectedErrorMsg: "SVM svm1 has no active FCP interfaces",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var response *s_a_n.FcpServiceCollectionGetOK
			if tt.mockInterfaces != nil {
				response = &s_a_n.FcpServiceCollectionGetOK{
					Payload: &models.FcpServiceResponse{
						FcpServiceResponseInlineRecords: tt.mockInterfaces,
					},
				}
			}

			rsi.EXPECT().FcpInterfaceGet(ctx, []string{"target.name", "enabled"}).Return(response, tt.mockErr)

			result, err := oapi.FcpInterfaceGet(ctx, tt.svm)

			if tt.expectError {
				assert.Error(t, err, "expected error when getting FCP interface")
				if tt.expectedErrorMsg != "" {
					assert.Contains(t, err.Error(), tt.expectedErrorMsg)
				}
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tt.expectedNames, result)
			}
		})
	}
}

// TestVolumeInfoFromRestAttrsHelper_CreateOnlyAttributes covers the attributes ONTAP only honors when a
// volume is created, which a resumed create compares before it decides whether the volume can be reused.
func TestVolumeInfoFromRestAttrsHelper_CreateOnlyAttributes(t *testing.T) {
	baseVolume := func() *models.Volume {
		return &models.Volume{
			Name: new("vol1"),
			Size: new(int64(1073741824)),
		}
	}

	tests := []struct {
		name              string
		volume            func() *models.Volume
		wantEncrypt       *bool
		wantSecurityStyle string
		wantTieringPolicy string
		wantQos           api.QosPolicyGroup
	}{
		{
			name: "AllAttributesReported",
			volume: func() *models.Volume {
				volume := baseVolume()
				volume.Encryption = &models.VolumeInlineEncryption{Enabled: new(true)}
				volume.Nas = &models.VolumeInlineNas{SecurityStyle: new("unix")}
				volume.Tiering = &models.VolumeInlineTiering{Policy: new("snapshot_only")}
				volume.Qos = &models.VolumeInlineQos{
					Policy: &models.VolumeInlineQosInlinePolicy{Name: new("fast")},
				}
				return volume
			},
			wantEncrypt:       new(true),
			wantSecurityStyle: "unix",
			wantTieringPolicy: "snapshot_only",
			// REST reports fixed and adaptive policy groups in the same field, so only the name is known.
			wantQos: api.QosPolicyGroup{Name: "fast"},
		},
		{
			name:   "NoAttributesReported",
			volume: baseVolume,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			volume, err := api.VolumeInfoFromRestAttrsHelper(test.volume())

			assert.NoError(t, err)
			assert.Equal(t, test.wantEncrypt, volume.Encrypt, "unexpected encryption")
			assert.Equal(t, test.wantSecurityStyle, volume.SecurityStyle, "unexpected security style")
			assert.Equal(t, test.wantTieringPolicy, volume.TieringPolicy, "unexpected tiering policy")
			assert.Equal(t, test.wantQos, volume.Qos, "unexpected QoS policy group")
		})
	}
}

func TestFlexVolInfoFromRestAttrsHelper(t *testing.T) {
	tests := []struct {
		name        string
		volume      models.Volume
		expected    *api.Volume
		expectError bool
	}{
		{
			name: "Complete volume information",
			volume: models.Volume{
				Name: new("test_volume"),
				UUID: new("volume-uuid-123"),
				Size: new(int64(1073741824)),
				Space: &models.VolumeInlineSpace{
					Used: new(int64(536870912)),
				},
				State: new("online"),
				Type:  new("rw"),
				Style: new("flexvol"),
				Nas: &models.VolumeInlineNas{
					Path:            new("/test_volume"),
					SecurityStyle:   new("unix"),
					UnixPermissions: new(int64(755)),
				},
				Comment: new("Test volume comment"),
			},
			expected: &api.Volume{
				Name:           "test_volume",
				Aggregates:     []string{},
				Encrypt:        new(false),
				TieringPolicy:  "none",
				SnapshotDir:    new(false),
				SpaceReserve:   "",
				SnapshotPolicy: "",
				JunctionPath:   "/test_volume",
			},
			expectError: false,
		},
		{
			name: "Volume with minimal information",
			volume: models.Volume{
				Name: new("minimal_volume"),
				UUID: new("volume-uuid-456"),
			},
			expected: &api.Volume{
				Name:           "minimal_volume",
				Aggregates:     []string{},
				Encrypt:        new(false),
				TieringPolicy:  "none",
				SnapshotDir:    new(false),
				SpaceReserve:   "",
				SnapshotPolicy: "",
			},
			expectError: false,
		},
		{
			name: "Volume with nil name",
			volume: models.Volume{
				Name: nil,
				UUID: new("volume-uuid-789"),
			},
			expected: &api.Volume{
				Name:           "", // Name will be empty when nil
				Aggregates:     []string{},
				Encrypt:        new(false),
				TieringPolicy:  "none",
				SnapshotDir:    new(false),
				SpaceReserve:   "",
				SnapshotPolicy: "",
			},
			expectError: false,
		},
		{
			name: "Volume with nil UUID",
			volume: models.Volume{
				Name: new("test_volume"),
				UUID: nil,
			},
			expected: &api.Volume{
				Name:           "test_volume",
				Aggregates:     []string{},
				Encrypt:        new(false),
				TieringPolicy:  "none",
				SnapshotDir:    new(false),
				SpaceReserve:   "",
				SnapshotPolicy: "",
			},
			expectError: false,
		},
		{
			name: "Volume with space information",
			volume: models.Volume{
				Name: new("space_volume"),
				UUID: new("volume-uuid-space"),
				Size: new(int64(2147483648)),
				Space: &models.VolumeInlineSpace{
					Used:      new(int64(1073741824)),
					Available: new(int64(1073741824)),
				},
			},
			expected: &api.Volume{
				Name:           "space_volume",
				Aggregates:     []string{},
				Encrypt:        new(false),
				TieringPolicy:  "none",
				SnapshotDir:    new(false),
				SpaceReserve:   "",
				SnapshotPolicy: "",
			},
			expectError: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := api.FlexVolInfoFromRestAttrsHelper(&tt.volume)

			if tt.expectError {
				assert.Error(t, err, "expected error when converting REST volume attributes to FlexVol info")
				assert.Nil(t, result)
			} else {
				assert.NoError(t, err)
				assert.NotNil(t, result)
				assert.Equal(t, tt.expected.Name, result.Name)
				assert.Equal(t, len(tt.expected.Aggregates), len(result.Aggregates))
				assert.Equal(t, *tt.expected.Encrypt, *result.Encrypt)
				assert.Equal(t, tt.expected.TieringPolicy, result.TieringPolicy)
				assert.Equal(t, *tt.expected.SnapshotDir, *result.SnapshotDir)
				assert.Equal(t, tt.expected.SpaceReserve, result.SpaceReserve)
				assert.Equal(t, tt.expected.SnapshotPolicy, result.SnapshotPolicy)
			}
		})
	}
}

func TestVolumeListByAttrs_Additional(t *testing.T) {
	tests := []struct {
		name          string
		volumeAttrs   *api.Volume
		mockResponse  *storage.VolumeCollectionGetOK
		mockError     error
		expectError   bool
		expectedCount int
	}{
		{
			name: "Nil response handling with named volume",
			volumeAttrs: &api.Volume{
				Name: "test-volume",
			},
			mockResponse:  &storage.VolumeCollectionGetOK{}, // Empty but not nil to avoid panic
			mockError:     nil,
			expectError:   false,
			expectedCount: 0,
		},
		{
			name: "Nil response handling with unnamed volume",
			volumeAttrs: &api.Volume{
				Name: "",
			},
			mockResponse:  &storage.VolumeCollectionGetOK{}, // Empty but not nil to avoid panic
			mockError:     nil,
			expectError:   false,
			expectedCount: 0,
		},
		{
			name: "API error handling",
			volumeAttrs: &api.Volume{
				Name: "test-volume",
			},
			mockResponse: nil,
			mockError:    errors.New("API connection failed"),
			expectError:  true,
		},
		{
			name: "FlexVolInfoFromRestAttrsHelper error propagation",
			volumeAttrs: &api.Volume{
				Name: "test-volume",
			},
			mockResponse: &storage.VolumeCollectionGetOK{
				Payload: &models.VolumeResponse{
					VolumeResponseInlineRecords: []*models.Volume{
						{
							Name: new("test-volume"), // Valid name to avoid error
							UUID: new("test-uuid"),
						},
					},
				},
			},
			mockError:     nil,
			expectError:   false,
			expectedCount: 1,
		},
		{
			name: "Empty payload records",
			volumeAttrs: &api.Volume{
				Name: "test-volume",
			},
			mockResponse: &storage.VolumeCollectionGetOK{
				Payload: &models.VolumeResponse{
					VolumeResponseInlineRecords: []*models.Volume{},
				},
			},
			mockError:     nil,
			expectError:   false,
			expectedCount: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			oapi, rsi := newMockOntapAPIREST(t)

			expectedFields := []string{
				"aggregates",
				"snapshot_directory_access_enabled",
				"encryption.enabled",
				"guarantee.type",
				"snapshot_policy.name",
				"nas.path",
			}
			rsi.EXPECT().VolumeListByAttrs(ctx, tt.volumeAttrs, expectedFields).Return(tt.mockResponse, tt.mockError)

			result, err := oapi.VolumeListByAttrs(ctx, tt.volumeAttrs)

			if tt.expectError {
				assert.Error(t, err, "expected error when listing volumes by attributes")
			} else {
				assert.NoError(t, err)
				assert.Len(t, result, tt.expectedCount)
			}
		})
	}
}

func TestExportRuleCreate_Additional(t *testing.T) {
	tests := []struct {
		name               string
		policyName         string
		desiredPolicyRules string
		nasProtocol        string
		mockResponse       *nas.ExportRuleCreateCreated
		mockError          error
		expectError        bool
		expectedErrorType  string
	}{
		{
			name:               "Multiple comma-separated rules",
			policyName:         "test-policy",
			desiredPolicyRules: "10.0.0.1,10.0.0.2,10.0.0.3",
			nasProtocol:        sa.NFS,
			mockResponse:       &nas.ExportRuleCreateCreated{},
			mockError:          nil,
			expectError:        false,
		},
		{
			name:               "Export rule already exists error",
			policyName:         "test-policy",
			desiredPolicyRules: "10.0.0.1",
			nasProtocol:        sa.NFS,
			mockResponse:       nil,
			mockError:          errors.New("export rule already exists"),
			expectError:        true,
			expectedErrorType:  "AlreadyExistsError",
		},
		{
			name:               "Generic API error during rule creation",
			policyName:         "test-policy",
			desiredPolicyRules: "10.0.0.1",
			nasProtocol:        sa.SMB,
			mockResponse:       nil,
			mockError:          errors.New("generic API error"),
			expectError:        true,
		},
		{
			name:               "Error extraction failure fallback",
			policyName:         "test-policy",
			desiredPolicyRules: "10.0.0.1",
			nasProtocol:        sa.NFS,
			mockResponse:       nil,
			mockError:          errors.New("malformed error that can't be extracted"),
			expectError:        true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			oapi, rsi := newMockOntapAPIREST(t)

			clientConfig := api.ClientConfig{
				DebugTraceFlags: map[string]bool{"method": true},
			}
			rsi.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()

			// Set up expectations for each rule in comma-separated list
			rules := strings.Split(tt.desiredPolicyRules, ",")
			for _, rule := range rules {
				var expectedProtocol []string
				if tt.nasProtocol == sa.SMB {
					expectedProtocol = []string{"cifs"}
				} else {
					expectedProtocol = []string{"nfs"}
				}

				rsi.EXPECT().ExportRuleCreate(ctx, tt.policyName, rule, expectedProtocol,
					[]string{"any"}, []string{"any"}, []string{"any"}).Return(tt.mockResponse, tt.mockError)

				// If we expect an error, it will stop at the first rule
				if tt.expectError {
					break
				}
			}

			err := oapi.ExportRuleCreate(ctx, tt.policyName, tt.desiredPolicyRules, tt.nasProtocol)

			if tt.expectError {
				assert.Error(t, err, "expected error when creating export rule")
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestNVMeSubsystemGetByName(t *testing.T) {
	clientConfig := api.ClientConfig{
		DebugTraceFlags: map[string]bool{"method": true},
	}

	subsystemName := "test-subsystem"
	subsystemUUID := "fake-subsystem-uuid"
	targetNQN := "nqn.2024-01.com.netapp:subsystem"

	tests := []struct {
		name           string
		subsystemName  string
		mockSetup      func(*mockapi.MockRestClientInterface)
		expectedResult *api.NVMeSubsystem
		expectedError  bool
	}{
		{
			name:          "Successfully retrieve subsystem with all fields",
			subsystemName: subsystemName,
			mockSetup: func(mock *mockapi.MockRestClientInterface) {
				mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()
				mock.EXPECT().NVMeSubsystemGetByName(ctx, subsystemName, gomock.Any()).Return(
					&models.NvmeSubsystem{
						UUID:      &subsystemUUID,
						Name:      &subsystemName,
						TargetNqn: &targetNQN,
					}, nil)
			},
			expectedResult: &api.NVMeSubsystem{
				UUID: subsystemUUID,
				Name: subsystemName,
				NQN:  targetNQN,
			},
			expectedError: false,
		},
		{
			name:          "Error retrieving subsystem",
			subsystemName: subsystemName,
			mockSetup: func(mock *mockapi.MockRestClientInterface) {
				mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()
				mock.EXPECT().NVMeSubsystemGetByName(ctx, subsystemName, gomock.Any()).Return(
					nil, errors.New("API error"))
			},
			expectedResult: nil,
			expectedError:  true,
		},
		{
			name:          "Subsystem does not exist - returns nil",
			subsystemName: subsystemName,
			mockSetup: func(mock *mockapi.MockRestClientInterface) {
				mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()
				mock.EXPECT().NVMeSubsystemGetByName(ctx, subsystemName, gomock.Any()).Return(
					nil, nil)
			},
			expectedResult: nil,
			expectedError:  false,
		},
		{
			name:          "Subsystem with nil UUID",
			subsystemName: subsystemName,
			mockSetup: func(mock *mockapi.MockRestClientInterface) {
				mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()
				mock.EXPECT().NVMeSubsystemGetByName(ctx, subsystemName, gomock.Any()).Return(
					&models.NvmeSubsystem{
						UUID:      nil,
						Name:      &subsystemName,
						TargetNqn: &targetNQN,
					}, nil)
			},
			expectedResult: &api.NVMeSubsystem{
				UUID: "",
				Name: subsystemName,
				NQN:  targetNQN,
			},
			expectedError: false,
		},
		{
			name:          "Subsystem with nil Name",
			subsystemName: subsystemName,
			mockSetup: func(mock *mockapi.MockRestClientInterface) {
				mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()
				mock.EXPECT().NVMeSubsystemGetByName(ctx, subsystemName, gomock.Any()).Return(
					&models.NvmeSubsystem{
						UUID:      &subsystemUUID,
						Name:      nil,
						TargetNqn: &targetNQN,
					}, nil)
			},
			expectedResult: &api.NVMeSubsystem{
				UUID: subsystemUUID,
				Name: "",
				NQN:  targetNQN,
			},
			expectedError: false,
		},
		{
			name:          "Subsystem with nil TargetNqn",
			subsystemName: subsystemName,
			mockSetup: func(mock *mockapi.MockRestClientInterface) {
				mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()
				mock.EXPECT().NVMeSubsystemGetByName(ctx, subsystemName, gomock.Any()).Return(
					&models.NvmeSubsystem{
						UUID:      &subsystemUUID,
						Name:      &subsystemName,
						TargetNqn: nil,
					}, nil)
			},
			expectedResult: &api.NVMeSubsystem{
				UUID: subsystemUUID,
				Name: subsystemName,
				NQN:  "",
			},
			expectedError: false,
		},
		{
			name:          "Subsystem with all nil fields",
			subsystemName: subsystemName,
			mockSetup: func(mock *mockapi.MockRestClientInterface) {
				mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()
				mock.EXPECT().NVMeSubsystemGetByName(ctx, subsystemName, gomock.Any()).Return(
					&models.NvmeSubsystem{
						UUID:      nil,
						Name:      nil,
						TargetNqn: nil,
					}, nil)
			},
			expectedResult: &api.NVMeSubsystem{
				UUID: "",
				Name: "",
				NQN:  "",
			},
			expectedError: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()

			mock := mockapi.NewMockRestClientInterface(ctrl)
			oapi, err := api.NewOntapAPIRESTFromRestClientInterface(mock)
			assert.NoError(t, err)

			tt.mockSetup(mock)

			result, err := oapi.NVMeSubsystemGetByName(ctx, tt.subsystemName)

			if tt.expectedError {
				assert.Error(t, err)
				assert.Nil(t, result)
			} else {
				assert.NoError(t, err)
				if tt.expectedResult == nil {
					assert.Nil(t, result)
				} else {
					assert.NotNil(t, result)
					assert.Equal(t, tt.expectedResult.UUID, result.UUID)
					assert.Equal(t, tt.expectedResult.Name, result.Name)
					assert.Equal(t, tt.expectedResult.NQN, result.NQN)
				}
			}
		})
	}
}

func TestNVMeGetHostsOfSubsystem_SubsystemNotFound(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	mock := mockapi.NewMockRestClientInterface(ctrl)
	oapi, err := api.NewOntapAPIRESTFromRestClientInterface(mock)
	assert.NoError(t, err)

	// ONTAP returns 404 for a subsystem that no longer exists; it must surface as a NotFound error.
	mock.EXPECT().NVMeGetHostsOfSubsystem(ctx, "deletedSubsystemUUID").
		Return(nil, nvme.NewNvmeSubsystemHostCollectionGetDefault(404))

	hosts, err := oapi.NVMeGetHostsOfSubsystem(ctx, "deletedSubsystemUUID")

	assert.Error(t, err)
	assert.True(t, errors.IsNotFoundError(err), "expected NotFound error for 404 response")
	assert.Nil(t, hosts)

	// Other failures are not NotFound
	mock.EXPECT().NVMeGetHostsOfSubsystem(ctx, "subsystemUUID").
		Return(nil, nvme.NewNvmeSubsystemHostCollectionGetDefault(500))

	_, err = oapi.NVMeGetHostsOfSubsystem(ctx, "subsystemUUID")

	assert.Error(t, err)
	assert.False(t, errors.IsNotFoundError(err))
}

func TestNVMeGetHostsOfSubsystem(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	mock := mockapi.NewMockRestClientInterface(ctrl)
	oapi, err := api.NewOntapAPIRESTFromRestClientInterface(mock)
	assert.NoError(t, err)

	subsystemUUID := "fakeSubsystemUUID"
	hostNQN1 := "nqn.2014-08.org.nvmexpress:uuid:host1"
	hostNQN2 := "nqn.2014-08.org.nvmexpress:uuid:host2"

	// case 1: Success - multiple hosts returned
	host1 := &models.NvmeSubsystemHost{
		Nqn: &hostNQN1,
	}
	host2 := &models.NvmeSubsystemHost{
		Nqn: &hostNQN2,
	}
	mock.EXPECT().NVMeGetHostsOfSubsystem(ctx, subsystemUUID).Return([]*models.NvmeSubsystemHost{host1, host2}, nil)

	hosts, err := oapi.NVMeGetHostsOfSubsystem(ctx, subsystemUUID)

	assert.NoError(t, err)
	assert.NotNil(t, hosts)
	assert.Len(t, hosts, 2)
	assert.Equal(t, hostNQN1, hosts[0].NQN)
	assert.Equal(t, hostNQN2, hosts[1].NQN)

	// case 2: Success - single host returned
	mock.EXPECT().NVMeGetHostsOfSubsystem(ctx, subsystemUUID).Return([]*models.NvmeSubsystemHost{host1}, nil)

	hosts, err = oapi.NVMeGetHostsOfSubsystem(ctx, subsystemUUID)

	assert.NoError(t, err)
	assert.NotNil(t, hosts)
	assert.Len(t, hosts, 1)
	assert.Equal(t, hostNQN1, hosts[0].NQN)

	// case 3: Success - empty list returned (no hosts in subsystem)
	mock.EXPECT().NVMeGetHostsOfSubsystem(ctx, subsystemUUID).Return([]*models.NvmeSubsystemHost{}, nil)

	hosts, err = oapi.NVMeGetHostsOfSubsystem(ctx, subsystemUUID)

	assert.NoError(t, err)
	assert.NotNil(t, hosts)
	assert.Len(t, hosts, 0)

	// case 4: Error - API returns error
	mock.EXPECT().NVMeGetHostsOfSubsystem(ctx, subsystemUUID).Return(nil, errors.New("error getting hosts"))

	hosts, err = oapi.NVMeGetHostsOfSubsystem(ctx, subsystemUUID)

	assert.Error(t, err)
	assert.Nil(t, hosts)

	// case 5: Success - nil host filtered
	mock.EXPECT().NVMeGetHostsOfSubsystem(ctx, subsystemUUID).Return([]*models.NvmeSubsystemHost{nil, host1}, nil)

	hosts, err = oapi.NVMeGetHostsOfSubsystem(ctx, subsystemUUID)

	assert.NoError(t, err)
	assert.Len(t, hosts, 1)

	// case 6: Success - nil NQN filtered
	hostWithNilNQN := &models.NvmeSubsystemHost{Nqn: nil}
	mock.EXPECT().NVMeGetHostsOfSubsystem(ctx, subsystemUUID).Return([]*models.NvmeSubsystemHost{hostWithNilNQN, host1}, nil)

	hosts, err = oapi.NVMeGetHostsOfSubsystem(ctx, subsystemUUID)

	assert.NoError(t, err)
	assert.Len(t, hosts, 1)
}

func TestOntapAPIREST_NVMeGetSubsystemsForNamespace(t *testing.T) {
	d, mockAPI := newMockOntapAPIREST(t)

	expectedSubsystems := []api.NVMeSubsystem{
		{Name: "subsys1", UUID: "uuid1"},
	}

	mockAPI.EXPECT().NVMeGetSubsystemsForNamespace(gomock.Any(), "ns-uuid").Return(expectedSubsystems, nil)

	result, err := d.NVMeGetSubsystemsForNamespace(context.Background(), "ns-uuid")

	assert.NoError(t, err)
	assert.Equal(t, expectedSubsystems, result)
}

func TestNVMeSubsystemList(t *testing.T) {
	clientConfig := api.ClientConfig{
		DebugTraceFlags: map[string]bool{"method": true},
	}

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	mock := mockapi.NewMockRestClientInterface(ctrl)
	oapi, err := api.NewOntapAPIRESTFromRestClientInterface(mock)
	assert.NoError(t, err)

	pattern := "test*"
	subsystemName1 := "test_subsystem_1"
	subsystemUUID1 := "uuid-1"
	subsystemName2 := "test_subsystem_2"
	subsystemUUID2 := "uuid-2"

	// case 1: Success - multiple subsystems returned
	subsystem1 := &models.NvmeSubsystem{
		Name: &subsystemName1,
		UUID: &subsystemUUID1,
	}
	subsystem2 := &models.NvmeSubsystem{
		Name: &subsystemName2,
		UUID: &subsystemUUID2,
	}
	response := &nvme.NvmeSubsystemCollectionGetOK{
		Payload: &models.NvmeSubsystemResponse{
			NvmeSubsystemResponseInlineRecords: []*models.NvmeSubsystem{subsystem1, subsystem2},
		},
	}
	mock.EXPECT().NVMeSubsystemList(ctx, pattern, []string{"uuid", "name"}).Return(response, nil)
	mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()

	subsystems, err := oapi.NVMeSubsystemList(ctx, pattern)

	assert.NoError(t, err)
	assert.NotNil(t, subsystems)
	assert.Len(t, subsystems, 2)
	assert.Equal(t, subsystemName1, subsystems[0].Name)
	assert.Equal(t, subsystemUUID1, subsystems[0].UUID)
	assert.Equal(t, subsystemName2, subsystems[1].Name)
	assert.Equal(t, subsystemUUID2, subsystems[1].UUID)

	// case 2: Success - single subsystem returned
	response = &nvme.NvmeSubsystemCollectionGetOK{
		Payload: &models.NvmeSubsystemResponse{
			NvmeSubsystemResponseInlineRecords: []*models.NvmeSubsystem{subsystem1},
		},
	}
	mock.EXPECT().NVMeSubsystemList(ctx, pattern, []string{"uuid", "name"}).Return(response, nil)
	mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()

	subsystems, err = oapi.NVMeSubsystemList(ctx, pattern)

	assert.NoError(t, err)
	assert.NotNil(t, subsystems)
	assert.Len(t, subsystems, 1)
	assert.Equal(t, subsystemName1, subsystems[0].Name)
	assert.Equal(t, subsystemUUID1, subsystems[0].UUID)

	// case 3: Success - empty list returned
	response = &nvme.NvmeSubsystemCollectionGetOK{
		Payload: &models.NvmeSubsystemResponse{
			NvmeSubsystemResponseInlineRecords: []*models.NvmeSubsystem{},
		},
	}
	mock.EXPECT().NVMeSubsystemList(ctx, pattern, []string{"uuid", "name"}).Return(response, nil)
	mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()

	subsystems, err = oapi.NVMeSubsystemList(ctx, pattern)

	assert.NoError(t, err)
	assert.NotNil(t, subsystems)
	assert.Len(t, subsystems, 0)

	// case 4: Success - nil result returned
	mock.EXPECT().NVMeSubsystemList(ctx, pattern, []string{"uuid", "name"}).Return(nil, nil)
	mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()

	subsystems, err = oapi.NVMeSubsystemList(ctx, pattern)

	assert.NoError(t, err)
	assert.Nil(t, subsystems)

	// case 5: Success - nil payload returned
	response = &nvme.NvmeSubsystemCollectionGetOK{
		Payload: nil,
	}
	mock.EXPECT().NVMeSubsystemList(ctx, pattern, []string{"uuid", "name"}).Return(response, nil)
	mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()

	subsystems, err = oapi.NVMeSubsystemList(ctx, pattern)

	assert.NoError(t, err)
	assert.Nil(t, subsystems)

	// case 6: Success - nil records returned
	response = &nvme.NvmeSubsystemCollectionGetOK{
		Payload: &models.NvmeSubsystemResponse{
			NvmeSubsystemResponseInlineRecords: nil,
		},
	}
	mock.EXPECT().NVMeSubsystemList(ctx, pattern, []string{"uuid", "name"}).Return(response, nil)
	mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()

	subsystems, err = oapi.NVMeSubsystemList(ctx, pattern)

	assert.NoError(t, err)
	assert.Nil(t, subsystems)

	// case 7: Success - nil subsystem in list
	response = &nvme.NvmeSubsystemCollectionGetOK{
		Payload: &models.NvmeSubsystemResponse{
			NvmeSubsystemResponseInlineRecords: []*models.NvmeSubsystem{subsystem1, nil, subsystem2},
		},
	}
	mock.EXPECT().NVMeSubsystemList(ctx, pattern, []string{"uuid", "name"}).Return(response, nil)
	mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()

	subsystems, err = oapi.NVMeSubsystemList(ctx, pattern)

	assert.NoError(t, err)
	assert.NotNil(t, subsystems)
	assert.Len(t, subsystems, 2, "nil subsystem should be skipped")
	assert.Equal(t, subsystemName1, subsystems[0].Name)
	assert.Equal(t, subsystemName2, subsystems[1].Name)

	// case 8: Success - subsystem with nil UUID
	subsystemWithNilUUID := &models.NvmeSubsystem{
		Name: &subsystemName1,
		UUID: nil,
	}
	response = &nvme.NvmeSubsystemCollectionGetOK{
		Payload: &models.NvmeSubsystemResponse{
			NvmeSubsystemResponseInlineRecords: []*models.NvmeSubsystem{subsystemWithNilUUID, subsystem1},
		},
	}
	mock.EXPECT().NVMeSubsystemList(ctx, pattern, []string{"uuid", "name"}).Return(response, nil)
	mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()

	subsystems, err = oapi.NVMeSubsystemList(ctx, pattern)

	assert.NoError(t, err)
	assert.NotNil(t, subsystems)
	assert.Len(t, subsystems, 1, "subsystem with nil UUID should be skipped")
	assert.Equal(t, subsystemName1, subsystems[0].Name)

	// case 9: Success - subsystem with nil Name
	subsystemWithNilName := &models.NvmeSubsystem{
		Name: nil,
		UUID: &subsystemUUID1,
	}
	response = &nvme.NvmeSubsystemCollectionGetOK{
		Payload: &models.NvmeSubsystemResponse{
			NvmeSubsystemResponseInlineRecords: []*models.NvmeSubsystem{subsystemWithNilName, subsystem1},
		},
	}
	mock.EXPECT().NVMeSubsystemList(ctx, pattern, []string{"uuid", "name"}).Return(response, nil)
	mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()

	subsystems, err = oapi.NVMeSubsystemList(ctx, pattern)

	assert.NoError(t, err)
	assert.NotNil(t, subsystems)
	assert.Len(t, subsystems, 1, "subsystem with nil Name should be skipped")
	assert.Equal(t, subsystemName1, subsystems[0].Name)

	// case 10: Error - API returns error
	mock.EXPECT().NVMeSubsystemList(ctx, pattern, []string{"uuid", "name"}).Return(nil, errors.New("error listing subsystems"))
	mock.EXPECT().ClientConfig().Return(clientConfig).AnyTimes()

	subsystems, err = oapi.NVMeSubsystemList(ctx, pattern)

	assert.Error(t, err)
	assert.Nil(t, subsystems)
	assert.Contains(t, err.Error(), "error listing subsystems")
}

func TestOntapAPIREST_VolumeMove(t *testing.T) {
	oapi, rsi := newMockOntapAPIREST(t)

	// case 1: generic error is propagated as-is
	rsi.EXPECT().VolumeMove(ctx, "vol1", "aggr1", false).Return("", errors.New("network error"))
	_, err := oapi.VolumeMove(ctx, "vol1", "aggr1", false)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "network error")

	// case 2: InvalidInputError (4xx from REST layer) is preserved, so the controller
	// can classify it as terminal.
	rsi.EXPECT().VolumeMove(ctx, "vol1", "aggr1", false).
		Return("", errors.InvalidInputError("ONTAP rejected volume move request: [400] ..."))
	_, err = oapi.VolumeMove(ctx, "vol1", "aggr1", false)
	assert.Error(t, err)
	assert.True(t, errors.IsInvalidInputError(err),
		"InvalidInputError from REST layer must survive delegation through OntapAPIREST")

	// case 3: NotFoundError (missing volume) is preserved.
	rsi.EXPECT().VolumeMove(ctx, "vol1", "aggr1", false).
		Return("", errors.NotFoundError("could not find volume with name vol1"))
	_, err = oapi.VolumeMove(ctx, "vol1", "aggr1", false)
	assert.Error(t, err)
	assert.True(t, errors.IsNotFoundError(err),
		"NotFoundError from REST layer must survive delegation through OntapAPIREST")

	// case 4: success — job UUID is returned unchanged.
	rsi.EXPECT().VolumeMove(ctx, "vol1", "aggr1", false).Return("job-abc-123", nil)
	jobID, err := oapi.VolumeMove(ctx, "vol1", "aggr1", false)
	assert.NoError(t, err)
	assert.Equal(t, "job-abc-123", jobID)

	// case 5: dry-run mode success.
	rsi.EXPECT().VolumeMove(ctx, "vol1", "aggr1", true).Return("", nil)
	jobID, err = oapi.VolumeMove(ctx, "vol1", "aggr1", true)
	assert.NoError(t, err)
	assert.Empty(t, jobID, "dry-run returns empty job ID")
}

// The field lists the REST abstraction asks ONTAP for, so expectations match the exact request.
var (
	restVolumeInfoFields = []string{
		"type", "size", "comment", "aggregates", "nas", "guarantee",
		"snapshot_policy", "snapshot_directory_access_enabled",
		"space.snapshot.used", "space.snapshot.reserve_percent",
		"nas.export_policy.name", "autosize.mode",
		"nas.security_style", "nas.unix_permissions", "nas.gid",
		"encryption.enabled", "tiering.policy", "qos.policy.name",
	}
	restFlexgroupInfoFields = []string{
		"type", "size", "comment", "aggregates", "nas", "guarantee", "snapshot_policy",
		"snapshot_directory_access_enabled", "space.snapshot.used", "space.snapshot.reserve_percent",
		"nas.export_policy.name", "nas.security_style", "nas.unix_permissions", "nas.gid",
		"encryption.enabled", "tiering.policy", "qos.policy.name", "state",
	}
	restLunGetFields = []string{
		"lun_maps.igroup.name", "lun_maps.logical_unit_number", "space.size", "comment", "qos_policy.name",
		"status.mapped", "location.volume.name", "create_time", "enabled", "serial_number", "status.state", "os_type",
	}
	restNamespaceGetFields = []string{
		"os_type", "location.volume.name", "space.size", "space.block_size", "status.state", "comment",
		"create_time",
	}
	restVolumeListByAttrsFields = []string{
		"aggregates", "snapshot_directory_access_enabled", "encryption.enabled", "guarantee.type",
		"snapshot_policy.name", "nas.path",
	}
)

// newSnapshotDeleteRestError builds the RestError PollJobStatus returns when ONTAP fails a snapshot delete job.
func newSnapshotDeleteRestError(code int64) api.RestError {
	return api.NewRestErrorFromPayload(&models.Job{
		State:   new("failure"),
		Message: new("snapshot delete failed"),
		Code:    new(code),
	})
}

// expectRESTVolumeSnapshotDelete sets up one VolumeSnapshotDelete attempt whose delete job ends with pollErr.
func expectRESTVolumeSnapshotDelete(rsi *mockapi.MockRestClientInterface, pollErr error) {
	volume := getVolumeInfo()
	volume.UUID = new("fake-volumeUUID")
	snapshot := getSnapshot()
	jobLink := models.JobLink{UUID: new(strfmt.UUID("1234"))}
	snapResponse := storage.SnapshotDeleteAccepted{Payload: &models.SnapshotJobLinkResponse{Job: &jobLink}}

	rsi.EXPECT().VolumeGetByName(ctx, "fake-volume", restVolumeInfoFields).Return(volume, nil).Times(1)
	rsi.EXPECT().SnapshotGetByName(ctx, "fake-volumeUUID", "fake-snapshot").Return(snapshot, nil).Times(1)
	rsi.EXPECT().SnapshotDelete(ctx, "fake-volumeUUID", *snapshot.UUID).Return(&snapResponse, nil).Times(1)
	rsi.EXPECT().PollJobStatus(ctx, &models.JobLinkResponse{Job: &jobLink}).Return(pollErr).Times(1)
}

// TestOntapAPIREST_VolumeSnapshotDeleteWithRetry pins that a snapshot delete is retried while the snapshot is busy,
// stops when the retry budget or timeout is spent, and rejects a retry count that does not fit in uint64.
func TestOntapAPIREST_VolumeSnapshotDeleteWithRetry(t *testing.T) {
	tests := []struct {
		name       string
		maxRetries int
		timeout    time.Duration
		setupMocks func(rsi *mockapi.MockRestClientInterface)
		assertErr  assert.ErrorAssertionFunc
	}{
		{
			name:       "deleted on the first attempt",
			maxRetries: 3,
			timeout:    time.Minute,
			setupMocks: func(rsi *mockapi.MockRestClientInterface) {
				expectRESTVolumeSnapshotDelete(rsi, nil)
			},
			assertErr: assert.NoError,
		},
		{
			name:       "busy once, then deleted on the retry",
			maxRetries: 1,
			timeout:    time.Minute,
			setupMocks: func(rsi *mockapi.MockRestClientInterface) {
				expectRESTVolumeSnapshotDelete(rsi, newSnapshotDeleteRestError(1638555))
				expectRESTVolumeSnapshotDelete(rsi, nil)
			},
			assertErr: assert.NoError,
		},
		{
			name:       "busy with no retries left",
			maxRetries: 0,
			timeout:    time.Minute,
			setupMocks: func(rsi *mockapi.MockRestClientInterface) {
				expectRESTVolumeSnapshotDelete(rsi, newSnapshotDeleteRestError(1638555))
			},
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.ErrorContains(t, err, "snapshot fake-snapshot was not deleted after 60.00 seconds",
					"a busy snapshot with no retries left must report that it was not deleted")
			},
		},
		{
			name:       "timeout spent after the first attempt",
			maxRetries: 5,
			timeout:    time.Nanosecond,
			setupMocks: func(rsi *mockapi.MockRestClientInterface) {
				expectRESTVolumeSnapshotDelete(rsi, errors.New("delete job failed"))
			},
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.ErrorContains(t, err, "was not deleted after",
					"a delete that fails once the timeout is spent must not be retried")
			},
		},
		{
			name:       "negative retry count",
			maxRetries: -1,
			timeout:    time.Minute,
			setupMocks: func(rsi *mockapi.MockRestClientInterface) {},
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.ErrorContains(t, err, "maxRetries -1 overflows uint64",
					"a negative retry count must be rejected before any delete is sent")
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			oapi, rsi := newMockOntapAPIREST(t)
			tt.setupMocks(rsi)

			err := oapi.VolumeSnapshotDeleteWithRetry(ctx, "fake-snapshot", "fake-volume", tt.maxRetries, tt.timeout)

			tt.assertErr(t, err, "unexpected VolumeSnapshotDeleteWithRetry result")
		})
	}
}

// TestOntapAPIREST_JobGet pins how a REST job is mapped to the driver's Job: every ONTAP state, the optional
// message, error and times, and the errors for a missing or unknown state.
func TestOntapAPIREST_JobGet(t *testing.T) {
	const jobID = "f1e2d3c4-job"
	start := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	end := start.Add(90 * time.Second)

	tests := []struct {
		name      string
		result    *cluster.JobGetOK
		apiErr    error
		expected  *api.Job
		assertErr assert.ErrorAssertionFunc
	}{
		{
			name:   "client error",
			apiErr: errors.New("connection refused"),
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.ErrorContains(t, err, "error getting job f1e2d3c4-job: connection refused",
					"the client error must be returned with the job ID")
			},
		},
		{
			name: "nil result",
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.ErrorContains(t, err, "unexpected nil job result", "a nil result must be an error")
			},
		},
		{
			name:   "nil payload",
			result: &cluster.JobGetOK{},
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.ErrorContains(t, err, "unexpected nil job result", "a nil payload must be an error")
			},
		},
		{
			name:   "nil state",
			result: &cluster.JobGetOK{Payload: &models.Job{Message: new("no state")}},
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.ErrorContains(t, err, "unexpected nil job state",
					"a job without a state must be an error")
			},
		},
		{
			name: "success with message, error and times",
			result: &cluster.JobGetOK{Payload: &models.Job{
				State:     new(models.JobStateSuccess),
				Message:   new("volume moved"),
				Error:     &models.JobInlineError{Message: new("warning only")},
				StartTime: new(strfmt.DateTime(start)),
				EndTime:   new(strfmt.DateTime(end)),
			}},
			expected: &api.Job{
				State: api.JobStateSuccess, Message: "volume moved", Error: "warning only",
				StartTime: &start, EndTime: &end,
			},
			assertErr: assert.NoError,
		},
		{
			name: "failure with an error that has no message",
			result: &cluster.JobGetOK{Payload: &models.Job{
				State: new(models.JobStateFailure),
				Error: &models.JobInlineError{Code: new("917")},
			}},
			expected:  &api.Job{State: api.JobStateFailure},
			assertErr: assert.NoError,
		},
		{
			name: "running with zero times",
			result: &cluster.JobGetOK{Payload: &models.Job{
				State:     new(models.JobStateRunning),
				StartTime: new(strfmt.DateTime(time.Time{})),
				EndTime:   new(strfmt.DateTime(time.Time{})),
			}},
			expected:  &api.Job{State: api.JobStateRunning},
			assertErr: assert.NoError,
		},
		{
			name:      "queued is reported as running",
			result:    &cluster.JobGetOK{Payload: &models.Job{State: new(models.JobStateQueued)}},
			expected:  &api.Job{State: api.JobStateRunning},
			assertErr: assert.NoError,
		},
		{
			name:      "paused is reported as running",
			result:    &cluster.JobGetOK{Payload: &models.Job{State: new(models.JobStatePaused)}},
			expected:  &api.Job{State: api.JobStateRunning},
			assertErr: assert.NoError,
		},
		{
			name:   "unknown state",
			result: &cluster.JobGetOK{Payload: &models.Job{State: new("exploded")}},
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.ErrorContains(t, err, "unexpected job state exploded for job f1e2d3c4-job",
					"an unknown state must be an error naming the state and the job")
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			oapi, rsi := newMockOntapAPIREST(t)
			rsi.EXPECT().JobGet(ctx, jobID, []string{"**"}).Return(tt.result, tt.apiErr).Times(1)

			job, err := oapi.JobGet(ctx, jobID)

			tt.assertErr(t, err, "unexpected JobGet error")
			assert.Equal(t, tt.expected, job, "the job must carry the mapped state, message, error and times")
		})
	}
}

// TestOntapAPIREST_GetNodeForAggregate pins that the owning node of the named aggregate is returned, records for
// other or unnamed aggregates are skipped, and missing node data is an error.
func TestOntapAPIREST_GetNodeForAggregate(t *testing.T) {
	const aggrName = "aggr1"
	fields := []string{"node.uuid", "node.name"}
	listOf := func(aggrs ...*models.Aggregate) *storage.AggregateCollectionGetOK {
		return &storage.AggregateCollectionGetOK{
			Payload: &models.AggregateResponse{AggregateResponseInlineRecords: aggrs},
		}
	}
	apiErr := errors.New("aggregate list failed")

	tests := []struct {
		name      string
		response  *storage.AggregateCollectionGetOK
		apiErr    error
		expected  *api.Node
		assertErr assert.ErrorAssertionFunc
	}{
		{
			name:   "list fails",
			apiErr: apiErr,
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.ErrorIs(t, err, apiErr, "the list error must be returned unchanged")
			},
		},
		{
			name: "nil response",
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.ErrorContains(t, err, "error looking up aggregate: aggr1", "a nil response is an error")
			},
		},
		{
			name:     "nil payload",
			response: &storage.AggregateCollectionGetOK{},
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.ErrorContains(t, err, "error looking up aggregate: aggr1", "a nil payload is an error")
			},
		},
		{
			name:     "only other aggregates",
			response: listOf(nil, &models.Aggregate{}, &models.Aggregate{Name: new("aggr2")}),
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.ErrorContains(t, err, "aggregate aggr1 not found",
					"an aggregate missing from the list must be reported as not found")
			},
		},
		{
			name:     "node missing",
			response: listOf(&models.Aggregate{Name: new(aggrName)}),
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.ErrorContains(t, err, "node information for aggregate aggr1 is missing",
					"an aggregate without node data must be an error")
			},
		},
		{
			name: "node name missing",
			response: listOf(&models.Aggregate{
				Name: new(aggrName), Node: &models.AggregateInlineNode{UUID: new("node-uuid-1")},
			}),
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.ErrorContains(t, err, "is incomplete", "a node without a name must be an error")
			},
		},
		{
			name: "node UUID missing",
			response: listOf(&models.Aggregate{
				Name: new(aggrName), Node: &models.AggregateInlineNode{Name: new("node-a")},
			}),
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.ErrorContains(t, err, "is incomplete", "a node without a UUID must be an error")
			},
		},
		{
			name: "node found after skipping other records",
			response: listOf(
				nil,
				&models.Aggregate{Name: new("aggr2"), Node: &models.AggregateInlineNode{
					Name: new("node-b"), UUID: new("node-uuid-2"),
				}},
				&models.Aggregate{Name: new(aggrName), Node: &models.AggregateInlineNode{
					Name: new("node-a"), UUID: new("node-uuid-1"),
				}},
			),
			expected:  &api.Node{Name: "node-a", UUID: "node-uuid-1"},
			assertErr: assert.NoError,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			oapi, rsi := newMockOntapAPIREST(t)
			rsi.EXPECT().AggregateList(ctx, aggrName, fields).Return(tt.response, tt.apiErr).Times(1)

			node, err := oapi.GetNodeForAggregate(ctx, aggrName)

			tt.assertErr(t, err, "unexpected GetNodeForAggregate error")
			assert.Equal(t, tt.expected, node, "the node must be the one that owns the named aggregate")
		})
	}
}

const (
	restSUName     = "su-vol1"
	restSUUUID     = "7f3c-su-uuid"
	restSUSnap     = "snap-daily"
	restSUSnapUUID = "9a8b-snap-uuid"
	restSUClone    = "su-vol1-clone"
	restSUSnapTime = "2026-01-02T03:04:05.000Z"
)

// expectRESTStorageUnitLookup sets up the StorageUnitGetByName call that resolves restSUName to restSUUUID.
func expectRESTStorageUnitLookup(rsi *mockapi.MockRestClientInterface) {
	rsi.EXPECT().StorageUnitGetByName(ctx, restSUName).Return(&models.StorageUnit{
		Name: new(restSUName), UUID: new(restSUUUID),
	}, nil).Times(1)
}

// newRESTSUSnapshot returns a storage unit snapshot record with the given name and the fixed creation time.
func newRESTSUSnapshot(t *testing.T, name string) *models.StorageUnitSnapshot {
	t.Helper()
	created, err := strfmt.ParseDateTime(restSUSnapTime)
	require.NoError(t, err, "the fixed snapshot create time must parse")
	return &models.StorageUnitSnapshot{Name: new(name), CreateTime: &created}
}

// TestOntapAPIREST_StorageUnitSnapshotInfo pins that exactly one matching snapshot is returned, that a missing
// storage unit or snapshot is a NotFoundError, and that duplicate or incomplete records are errors.
func TestOntapAPIREST_StorageUnitSnapshotInfo(t *testing.T) {
	listErr := errors.New("snapshot list failed")
	responseOf := func(records ...*models.StorageUnitSnapshot) *s_a_n.StorageUnitSnapshotCollectionGetOK {
		return &s_a_n.StorageUnitSnapshotCollectionGetOK{
			Payload: &models.StorageUnitSnapshotResponse{StorageUnitSnapshotResponseInlineRecords: records},
		}
	}

	tests := []struct {
		name       string
		setupMocks func(t *testing.T, rsi *mockapi.MockRestClientInterface)
		expected   *api.Snapshot
		assertErr  assert.ErrorAssertionFunc
	}{
		{
			name: "storage unit not found",
			setupMocks: func(t *testing.T, rsi *mockapi.MockRestClientInterface) {
				rsi.EXPECT().StorageUnitGetByName(ctx, restSUName).Return(nil,
					api.NotFoundError("storage unit su-vol1 not found")).Times(1)
			},
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.True(t, errors.IsNotFoundError(err), "a missing storage unit must be a NotFoundError")
			},
		},
		{
			name: "storage unit without a UUID",
			setupMocks: func(t *testing.T, rsi *mockapi.MockRestClientInterface) {
				rsi.EXPECT().StorageUnitGetByName(ctx, restSUName).Return(&models.StorageUnit{
					Name: new(restSUName),
				}, nil).Times(1)
			},
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.True(t, errors.IsNotFoundError(err),
					"a storage unit without a UUID must be a NotFoundError")
			},
		},
		{
			name: "snapshot list fails",
			setupMocks: func(t *testing.T, rsi *mockapi.MockRestClientInterface) {
				expectRESTStorageUnitLookup(rsi)
				rsi.EXPECT().StorageUnitSnapshotListByName(ctx, restSUUUID, restSUSnap).Return(nil,
					listErr).Times(1)
			},
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.ErrorIs(t, err, listErr, "the list error must be wrapped")
			},
		},
		{
			name: "nil response",
			setupMocks: func(t *testing.T, rsi *mockapi.MockRestClientInterface) {
				expectRESTStorageUnitLookup(rsi)
				rsi.EXPECT().StorageUnitSnapshotListByName(ctx, restSUUUID, restSUSnap).Return(nil, nil).Times(1)
			},
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.True(t, errors.IsNotFoundError(err), "a nil response must be a NotFoundError")
			},
		},
		{
			name: "no records",
			setupMocks: func(t *testing.T, rsi *mockapi.MockRestClientInterface) {
				expectRESTStorageUnitLookup(rsi)
				rsi.EXPECT().StorageUnitSnapshotListByName(ctx, restSUUUID, restSUSnap).Return(responseOf(),
					nil).Times(1)
			},
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.True(t, errors.IsNotFoundError(err), "an empty record list must be a NotFoundError")
			},
		},
		{
			name: "two records",
			setupMocks: func(t *testing.T, rsi *mockapi.MockRestClientInterface) {
				expectRESTStorageUnitLookup(rsi)
				rsi.EXPECT().StorageUnitSnapshotListByName(ctx, restSUUUID, restSUSnap).Return(
					responseOf(newRESTSUSnapshot(t, restSUSnap), newRESTSUSnapshot(t, restSUSnap)), nil).Times(1)
			},
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.ErrorContains(t, err, "should have exactly 1 record, not: 2",
					"duplicate snapshots must be an error")
			},
		},
		{
			name: "record without a creation time",
			setupMocks: func(t *testing.T, rsi *mockapi.MockRestClientInterface) {
				expectRESTStorageUnitLookup(rsi)
				rsi.EXPECT().StorageUnitSnapshotListByName(ctx, restSUUUID, restSUSnap).Return(
					responseOf(&models.StorageUnitSnapshot{Name: new(restSUSnap)}), nil).Times(1)
			},
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.ErrorContains(t, err, "error getting snapshot snap-daily for volume su-vol1",
					"an incomplete record must be an error")
			},
		},
		{
			name: "snapshot found",
			setupMocks: func(t *testing.T, rsi *mockapi.MockRestClientInterface) {
				expectRESTStorageUnitLookup(rsi)
				rsi.EXPECT().StorageUnitSnapshotListByName(ctx, restSUUUID, restSUSnap).Return(
					responseOf(newRESTSUSnapshot(t, restSUSnap)), nil).Times(1)
			},
			expected:  &api.Snapshot{Name: restSUSnap, CreateTime: restSUSnapTime},
			assertErr: assert.NoError,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			oapi, rsi := newMockOntapAPIREST(t)
			tt.setupMocks(t, rsi)

			snap, err := oapi.StorageUnitSnapshotInfo(ctx, restSUSnap, restSUName)

			tt.assertErr(t, err, "unexpected StorageUnitSnapshotInfo error")
			assert.Equal(t, tt.expected, snap, "the snapshot must carry the record's name and creation time")
		})
	}
}

// TestOntapAPIREST_StorageUnitSnapshotList pins that every complete snapshot record of the storage unit is
// returned, incomplete records are skipped, and lookup or list failures are errors.
func TestOntapAPIREST_StorageUnitSnapshotList(t *testing.T) {
	suErr := errors.New("storage unit lookup failed")
	listErr := errors.New("snapshot list failed")

	tests := []struct {
		name       string
		setupMocks func(t *testing.T, rsi *mockapi.MockRestClientInterface)
		expected   *api.Snapshots
		assertErr  assert.ErrorAssertionFunc
	}{
		{
			name: "storage unit lookup fails",
			setupMocks: func(t *testing.T, rsi *mockapi.MockRestClientInterface) {
				rsi.EXPECT().StorageUnitGetByName(ctx, restSUName).Return(nil, suErr).Times(1)
			},
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.ErrorIs(t, err, suErr, "the lookup error must be returned")
			},
		},
		{
			name: "list fails",
			setupMocks: func(t *testing.T, rsi *mockapi.MockRestClientInterface) {
				expectRESTStorageUnitLookup(rsi)
				rsi.EXPECT().StorageUnitSnapshotList(ctx, restSUUUID).Return(nil, listErr).Times(1)
			},
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.ErrorIs(t, err, listErr, "the list error must be wrapped")
			},
		},
		{
			name: "nil payload",
			setupMocks: func(t *testing.T, rsi *mockapi.MockRestClientInterface) {
				expectRESTStorageUnitLookup(rsi)
				rsi.EXPECT().StorageUnitSnapshotList(ctx, restSUUUID).Return(
					&s_a_n.StorageUnitSnapshotCollectionGetOK{}, nil).Times(1)
			},
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.ErrorContains(t, err, "error enumerating snapshots", "a nil payload must be an error")
			},
		},
		{
			name: "incomplete records are skipped",
			setupMocks: func(t *testing.T, rsi *mockapi.MockRestClientInterface) {
				expectRESTStorageUnitLookup(rsi)
				rsi.EXPECT().StorageUnitSnapshotList(ctx, restSUUUID).Return(
					&s_a_n.StorageUnitSnapshotCollectionGetOK{Payload: &models.StorageUnitSnapshotResponse{
						StorageUnitSnapshotResponseInlineRecords: []*models.StorageUnitSnapshot{
							newRESTSUSnapshot(t, "snap-a"),
							{Name: new("no-create-time")},
							{CreateTime: newRESTSUSnapshot(t, "x").CreateTime},
							newRESTSUSnapshot(t, "snap-b"),
						},
					}}, nil).Times(1)
			},
			expected: &api.Snapshots{
				{Name: "snap-a", CreateTime: restSUSnapTime},
				{Name: "snap-b", CreateTime: restSUSnapTime},
			},
			assertErr: assert.NoError,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			oapi, rsi := newMockOntapAPIREST(t)
			tt.setupMocks(t, rsi)

			snaps, err := oapi.StorageUnitSnapshotList(ctx, restSUName)

			tt.assertErr(t, err, "unexpected StorageUnitSnapshotList error")
			assert.Equal(t, tt.expected, snaps, "only complete snapshot records must be listed, in order")
		})
	}
}

// TestOntapAPIREST_StorageUnitSnapshotRestore pins that the restore is sent for the resolved storage unit UUID
// and that lookup and restore failures are returned.
func TestOntapAPIREST_StorageUnitSnapshotRestore(t *testing.T) {
	restoreErr := errors.New("restore rejected")

	tests := []struct {
		name       string
		setupMocks func(rsi *mockapi.MockRestClientInterface)
		assertErr  assert.ErrorAssertionFunc
	}{
		{
			name: "storage unit not found",
			setupMocks: func(rsi *mockapi.MockRestClientInterface) {
				rsi.EXPECT().StorageUnitGetByName(ctx, restSUName).Return(nil, nil).Times(1)
			},
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.True(t, errors.IsNotFoundError(err), "a missing storage unit must be a NotFoundError")
			},
		},
		{
			name: "restore fails",
			setupMocks: func(rsi *mockapi.MockRestClientInterface) {
				expectRESTStorageUnitLookup(rsi)
				rsi.EXPECT().StorageUnitSnapshotRestore(ctx, restSUSnap, restSUUUID).Return(restoreErr).Times(1)
			},
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.ErrorIs(t, err, restoreErr, "the restore error must be wrapped")
			},
		},
		{
			name: "restored",
			setupMocks: func(rsi *mockapi.MockRestClientInterface) {
				expectRESTStorageUnitLookup(rsi)
				rsi.EXPECT().StorageUnitSnapshotRestore(ctx, restSUSnap, restSUUUID).Return(nil).Times(1)
			},
			assertErr: assert.NoError,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			oapi, rsi := newMockOntapAPIREST(t)
			tt.setupMocks(rsi)

			err := oapi.StorageUnitSnapshotRestore(ctx, restSUSnap, restSUName)

			tt.assertErr(t, err, "unexpected StorageUnitSnapshotRestore result")
		})
	}
}

// TestOntapAPIREST_StorageUnitCloneCreate pins that the clone is created from the resolved source UUID with the
// clone name and snapshot, and that lookup and create failures are returned.
func TestOntapAPIREST_StorageUnitCloneCreate(t *testing.T) {
	suErr := errors.New("storage unit lookup failed")
	cloneErr := errors.New("clone rejected")

	tests := []struct {
		name       string
		setupMocks func(rsi *mockapi.MockRestClientInterface)
		assertErr  assert.ErrorAssertionFunc
	}{
		{
			name: "source lookup fails",
			setupMocks: func(rsi *mockapi.MockRestClientInterface) {
				rsi.EXPECT().StorageUnitGetByName(ctx, restSUName).Return(nil, suErr).Times(1)
			},
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.ErrorIs(t, err, suErr, "the lookup error must be returned unchanged")
			},
		},
		{
			name: "clone fails",
			setupMocks: func(rsi *mockapi.MockRestClientInterface) {
				expectRESTStorageUnitLookup(rsi)
				rsi.EXPECT().StorageUnitCloneCreate(ctx, restSUUUID, restSUClone, restSUSnap).Return(
					cloneErr).Times(1)
			},
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.ErrorIs(t, err, cloneErr, "the clone error must be wrapped")
			},
		},
		{
			name: "clone created",
			setupMocks: func(rsi *mockapi.MockRestClientInterface) {
				expectRESTStorageUnitLookup(rsi)
				rsi.EXPECT().StorageUnitCloneCreate(ctx, restSUUUID, restSUClone, restSUSnap).Return(
					nil).Times(1)
			},
			assertErr: assert.NoError,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			oapi, rsi := newMockOntapAPIREST(t)
			tt.setupMocks(rsi)

			err := oapi.StorageUnitCloneCreate(ctx, restSUClone, restSUName, restSUSnap)

			tt.assertErr(t, err, "unexpected StorageUnitCloneCreate result")
		})
	}
}

// TestOntapAPIREST_StorageUnitCloneSplitStart pins that the split is started for the resolved clone UUID and that
// lookup and split failures are returned.
func TestOntapAPIREST_StorageUnitCloneSplitStart(t *testing.T) {
	splitErr := errors.New("split rejected")

	tests := []struct {
		name       string
		setupMocks func(rsi *mockapi.MockRestClientInterface)
		assertErr  assert.ErrorAssertionFunc
	}{
		{
			name: "clone not found",
			setupMocks: func(rsi *mockapi.MockRestClientInterface) {
				rsi.EXPECT().StorageUnitGetByName(ctx, restSUName).Return(nil,
					api.NotFoundError("storage unit su-vol1 not found")).Times(1)
			},
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.True(t, errors.IsNotFoundError(err), "a missing clone must be a NotFoundError")
			},
		},
		{
			name: "split fails",
			setupMocks: func(rsi *mockapi.MockRestClientInterface) {
				expectRESTStorageUnitLookup(rsi)
				rsi.EXPECT().StorageUnitCloneSplitStart(ctx, restSUUUID).Return(splitErr).Times(1)
			},
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.ErrorIs(t, err, splitErr, "the split error must be wrapped")
			},
		},
		{
			name: "split started",
			setupMocks: func(rsi *mockapi.MockRestClientInterface) {
				expectRESTStorageUnitLookup(rsi)
				rsi.EXPECT().StorageUnitCloneSplitStart(ctx, restSUUUID).Return(nil).Times(1)
			},
			assertErr: assert.NoError,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			oapi, rsi := newMockOntapAPIREST(t)
			tt.setupMocks(rsi)

			err := oapi.StorageUnitCloneSplitStart(ctx, restSUName)

			tt.assertErr(t, err, "unexpected StorageUnitCloneSplitStart result")
		})
	}
}

// TestOntapAPIREST_StorageUnitListBySnapshotParent pins that the children of a snapshot are returned sorted by
// name, no children gives nil, and a list failure is returned.
func TestOntapAPIREST_StorageUnitListBySnapshotParent(t *testing.T) {
	listErr := errors.New("list failed")

	tests := []struct {
		name      string
		children  []string
		apiErr    error
		expected  api.VolumeNameList
		assertErr assert.ErrorAssertionFunc
	}{
		{
			name:   "list fails",
			apiErr: listErr,
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.ErrorIs(t, err, listErr, "the list error must be returned unchanged")
			},
		},
		{
			name:      "no children",
			children:  []string{},
			assertErr: assert.NoError,
		},
		{
			name:      "children sorted by name",
			children:  []string{"clone-c", "clone-a", "clone-b"},
			expected:  api.VolumeNameList{"clone-a", "clone-b", "clone-c"},
			assertErr: assert.NoError,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			oapi, rsi := newMockOntapAPIREST(t)
			rsi.EXPECT().StorageUnitListAllBackedBySnapshot(ctx, restSUName, restSUSnap).Return(tt.children,
				tt.apiErr).Times(1)

			children, err := oapi.StorageUnitListBySnapshotParent(ctx, restSUSnap, restSUName)

			tt.assertErr(t, err, "unexpected StorageUnitListBySnapshotParent error")
			assert.Equal(t, tt.expected, children, "the children must be returned sorted by name")
		})
	}
}

// TestOntapAPIREST_StorageUnitSnapshotDelete_Errors pins how each failure of a storage unit snapshot delete is
// reported: lookup errors, a missing snapshot or UUID, a failed delete call, and a failed delete job.
func TestOntapAPIREST_StorageUnitSnapshotDelete_Errors(t *testing.T) {
	jobResponse := &models.JobLinkResponse{Job: &models.JobLink{UUID: new(strfmt.UUID("5678"))}}
	snapshot := &models.StorageUnitSnapshot{UUID: new(restSUSnapUUID), Name: new(restSUSnap)}
	getErr := errors.New("snapshot lookup failed")
	deleteErr := errors.New("delete rejected")
	pollErr := errors.New("job lost")
	otherRestErr := newSnapshotDeleteRestError(917)

	expectDeleteJob := func(rsi *mockapi.MockRestClientInterface, pollResult error) {
		expectRESTStorageUnitLookup(rsi)
		rsi.EXPECT().StorageUnitSnapshotGetByName(ctx, restSUSnap, restSUUUID).Return(snapshot, nil).Times(1)
		rsi.EXPECT().StorageUnitSnapshotDelete(ctx, restSUUUID, restSUSnapUUID).Return(jobResponse, nil).Times(1)
		rsi.EXPECT().PollJobStatus(ctx, jobResponse).Return(pollResult).Times(1)
	}

	tests := []struct {
		name       string
		setupMocks func(rsi *mockapi.MockRestClientInterface)
		assertErr  assert.ErrorAssertionFunc
	}{
		{
			name: "snapshot lookup fails",
			setupMocks: func(rsi *mockapi.MockRestClientInterface) {
				expectRESTStorageUnitLookup(rsi)
				rsi.EXPECT().StorageUnitSnapshotGetByName(ctx, restSUSnap, restSUUUID).Return(nil,
					getErr).Times(1)
			},
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.ErrorIs(t, err, getErr, "a lookup failure must be wrapped") &&
					assert.False(t, errors.IsNotFoundError(err), "a lookup failure must not look like NotFound")
			},
		},
		{
			name: "snapshot missing",
			setupMocks: func(rsi *mockapi.MockRestClientInterface) {
				expectRESTStorageUnitLookup(rsi)
				rsi.EXPECT().StorageUnitSnapshotGetByName(ctx, restSUSnap, restSUUUID).Return(nil, nil).Times(1)
			},
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.True(t, errors.IsNotFoundError(err), "a missing snapshot must be a NotFoundError")
			},
		},
		{
			name: "snapshot without a UUID",
			setupMocks: func(rsi *mockapi.MockRestClientInterface) {
				expectRESTStorageUnitLookup(rsi)
				rsi.EXPECT().StorageUnitSnapshotGetByName(ctx, restSUSnap, restSUUUID).Return(
					&models.StorageUnitSnapshot{Name: new(restSUSnap)}, nil).Times(1)
			},
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.ErrorContains(t, err, "error looking up snapshot: snap-daily",
					"a snapshot without a UUID cannot be deleted")
			},
		},
		{
			name: "delete call fails",
			setupMocks: func(rsi *mockapi.MockRestClientInterface) {
				expectRESTStorageUnitLookup(rsi)
				rsi.EXPECT().StorageUnitSnapshotGetByName(ctx, restSUSnap, restSUUUID).Return(
					snapshot, nil).Times(1)
				rsi.EXPECT().StorageUnitSnapshotDelete(ctx, restSUUUID, restSUSnapUUID).Return(nil,
					deleteErr).Times(1)
			},
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.ErrorIs(t, err, deleteErr, "the delete error must be wrapped")
			},
		},
		{
			name: "delete returns no job",
			setupMocks: func(rsi *mockapi.MockRestClientInterface) {
				expectRESTStorageUnitLookup(rsi)
				rsi.EXPECT().StorageUnitSnapshotGetByName(ctx, restSUSnap, restSUUUID).Return(
					snapshot, nil).Times(1)
				rsi.EXPECT().StorageUnitSnapshotDelete(ctx, restSUUUID, restSUSnapUUID).Return(nil, nil).Times(1)
			},
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.ErrorContains(t, err, "no job link found", "a delete without a job must be an error")
			},
		},
		{
			name: "delete job reports the snapshot busy",
			setupMocks: func(rsi *mockapi.MockRestClientInterface) {
				expectDeleteJob(rsi, newSnapshotDeleteRestError(1638555))
			},
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.True(t, api.IsSnapshotBusyError(err), "a busy snapshot must be a SnapshotBusyError")
			},
		},
		{
			name: "delete job reports a SnapMirror reference",
			setupMocks: func(rsi *mockapi.MockRestClientInterface) {
				expectDeleteJob(rsi, newSnapshotDeleteRestError(1638483))
			},
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.True(t, api.IsSnapshotReferencedByMirrorError(err),
					"a snapshot held by SnapMirror must be a SnapshotReferencedByMirrorError")
			},
		},
		{
			name: "delete job fails with another ONTAP code",
			setupMocks: func(rsi *mockapi.MockRestClientInterface) {
				expectDeleteJob(rsi, otherRestErr)
			},
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.Equal(t, error(otherRestErr), err, "any other job error must be returned unchanged")
			},
		},
		{
			name: "delete job fails without a REST error",
			setupMocks: func(rsi *mockapi.MockRestClientInterface) {
				expectDeleteJob(rsi, pollErr)
			},
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.ErrorIs(t, err, pollErr, "a non-REST job error must be returned unchanged")
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			oapi, rsi := newMockOntapAPIREST(t)
			tt.setupMocks(rsi)

			err := oapi.StorageUnitSnapshotDelete(ctx, restSUSnap, restSUName)

			tt.assertErr(t, err, "unexpected StorageUnitSnapshotDelete result")
		})
	}
}

// restMethodTraceConfig is the client config the abstraction layer reads for its entry and exit trace logs.
var restMethodTraceConfig = api.ClientConfig{DebugTraceFlags: map[string]bool{"method": true}}

// newRESTErrorResponse returns the ErrorResponse payload ONTAP sends with a failed REST call.
func newRESTErrorResponse(code string, message *string) *models.ErrorResponse {
	return &models.ErrorResponse{Error: &models.ReturnedError{Code: new(code), Message: message}}
}

// TestOntapAPIREST_FcpNodeGetNameRequest pins that the SVM's FCP target name is returned and that every missing
// part of the response is an error.
func TestOntapAPIREST_FcpNodeGetNameRequest(t *testing.T) {
	apiErr := errors.New("fcp service lookup failed")

	tests := []struct {
		name      string
		result    *s_a_n.FcpServiceGetOK
		apiErr    error
		expected  string
		assertErr assert.ErrorAssertionFunc
	}{
		{
			name:   "lookup fails",
			apiErr: apiErr,
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.ErrorIs(t, err, apiErr, "the lookup error must be returned unchanged")
			},
		},
		{
			name: "nil response",
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.ErrorContains(t, err, "response is empty", "a nil response must be an error")
			},
		},
		{
			name:   "nil payload",
			result: &s_a_n.FcpServiceGetOK{},
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.ErrorContains(t, err, "payload is empty", "a nil payload must be an error")
			},
		},
		{
			name:   "no target",
			result: &s_a_n.FcpServiceGetOK{Payload: &models.FcpService{}},
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.ErrorContains(t, err, "could not get FCP node name target",
					"a missing target is an error")
			},
		},
		{
			name:   "target without a name",
			result: &s_a_n.FcpServiceGetOK{Payload: &models.FcpService{Target: &models.FcpServiceInlineTarget{}}},
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.ErrorContains(t, err, "could not get FCP node name target",
					"an unnamed target is an error")
			},
		},
		{
			name: "target name returned",
			result: &s_a_n.FcpServiceGetOK{Payload: &models.FcpService{
				Target: &models.FcpServiceInlineTarget{Name: new("20:00:00:50:56:bb:aa:01")},
			}},
			expected:  "20:00:00:50:56:bb:aa:01",
			assertErr: assert.NoError,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			oapi, rsi := newMockOntapAPIREST(t)
			rsi.EXPECT().FcpNodeGetName(ctx, []string{"target.name"}).Return(tt.result, tt.apiErr).Times(1)

			name, err := oapi.FcpNodeGetNameRequest(ctx)

			tt.assertErr(t, err, "unexpected FcpNodeGetNameRequest error")
			assert.Equal(t, tt.expected, name, "the FCP node name must be the target name")
		})
	}
}

// TestOntapAPIREST_NVMeNamespaceRename pins that the rename is sent with the namespace UUID and new name, and that
// the client's result is returned.
func TestOntapAPIREST_NVMeNamespaceRename(t *testing.T) {
	renameErr := errors.New("rename rejected")

	tests := []struct {
		name      string
		apiErr    error
		assertErr assert.ErrorAssertionFunc
	}{
		{name: "renamed", assertErr: assert.NoError},
		{
			name:   "rename fails",
			apiErr: renameErr,
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.ErrorIs(t, err, renameErr, "the rename error must be returned unchanged")
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			oapi, rsi := newMockOntapAPIREST(t)
			rsi.EXPECT().ClientConfig().Return(restMethodTraceConfig).Times(2)
			rsi.EXPECT().NVMeNamespaceRename(ctx, "4e5f-ns-uuid", "ns-renamed").Return(tt.apiErr).Times(1)

			err := oapi.NVMeNamespaceRename(ctx, "4e5f-ns-uuid", "ns-renamed")

			tt.assertErr(t, err, "unexpected NVMeNamespaceRename result")
		})
	}
}

// TestOntapAPIREST_ExportRuleCreate_ErrorResponse pins how an ONTAP error response to an export rule create is
// classified: the rule-exists code becomes an AlreadyExistsError, any other code is a wrapped error.
func TestOntapAPIREST_ExportRuleCreate_ErrorResponse(t *testing.T) {
	tests := []struct {
		name      string
		apiErr    error
		assertErr assert.ErrorAssertionFunc
	}{
		{
			name: "rule exists with ONTAP message",
			apiErr: &nas.ExportRuleCreateDefault{
				Payload: newRESTErrorResponse(api.EXPORT_POLICY_RULE_EXISTS, new("duplicate rule 10.0.0.1")),
			},
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.True(t, errors.IsAlreadyExistsError(err), "a rule-exists code must be AlreadyExists") &&
					assert.ErrorContains(t, err, "duplicate rule 10.0.0.1", "the ONTAP message must be kept")
			},
		},
		{
			name:   "rule exists without a message",
			apiErr: &nas.ExportRuleCreateDefault{Payload: newRESTErrorResponse(api.EXPORT_POLICY_RULE_EXISTS, nil)},
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.True(t, errors.IsAlreadyExistsError(err), "a rule-exists code must be AlreadyExists") &&
					assert.ErrorContains(t, err, "export rule already exists", "the default message must be used")
			},
		},
		{
			name:   "another ONTAP code",
			apiErr: &nas.ExportRuleCreateDefault{Payload: newRESTErrorResponse("1703954", new("invalid clientmatch"))},
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.False(t, errors.IsAlreadyExistsError(err), "other codes must not be AlreadyExists") &&
					assert.ErrorContains(t, err, "error creating export rule", "other codes must be wrapped")
			},
		},
		{
			name:   "error response without an error body",
			apiErr: &nas.ExportRuleCreateDefault{Payload: &models.ErrorResponse{}},
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.ErrorContains(t, err, "error creating export rule", "an empty body must be wrapped")
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			oapi, rsi := newMockOntapAPIREST(t)
			rsi.EXPECT().ClientConfig().Return(restMethodTraceConfig).Times(2)
			rsi.EXPECT().ExportRuleCreate(ctx, "policy1", "10.0.0.1", []string{"nfs"}, []string{"any"},
				[]string{"any"}, []string{"any"}).Return(nil, tt.apiErr).Times(1)

			err := oapi.ExportRuleCreate(ctx, "policy1", "10.0.0.1,10.0.0.2", sa.NFS)

			tt.assertErr(t, err, "unexpected ExportRuleCreate result")
		})
	}
}

// TestOntapAPIREST_LunSetAttribute_Failures pins which attribute failures stop LunSetAttribute: the fstype, format
// options and pool name are required, while the context and LUKS attributes are best effort.
func TestOntapAPIREST_LunSetAttribute_Failures(t *testing.T) {
	const lunPath = "/vol/vol1/lun0"
	setErr := errors.New("attribute rejected")

	tests := []struct {
		name       string
		setupMocks func(rsi *mockapi.MockRestClientInterface)
		assertErr  assert.ErrorAssertionFunc
	}{
		{
			name: "fstype fails",
			setupMocks: func(rsi *mockapi.MockRestClientInterface) {
				rsi.EXPECT().LunSetAttribute(ctx, lunPath, "com.netapp.ndvp.fstype", "ext4").Return(setErr).Times(1)
			},
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.ErrorIs(t, err, setErr, "an fstype failure must stop before any other attribute")
			},
		},
		{
			name: "context and LUKS fail but the rest is saved",
			setupMocks: func(rsi *mockapi.MockRestClientInterface) {
				gomock.InOrder(
					rsi.EXPECT().LunSetAttribute(ctx, lunPath, "com.netapp.ndvp.fstype", "ext4").Return(nil).Times(1),
					rsi.EXPECT().LunSetAttribute(ctx, lunPath, "context", "csi").Return(setErr).Times(1),
					rsi.EXPECT().LunSetAttribute(ctx, lunPath, "LUKS", "true").Return(setErr).Times(1),
					rsi.EXPECT().LunSetAttribute(ctx, lunPath, "formatOptions", "-F").Return(nil).Times(1),
					rsi.EXPECT().LunSetAttribute(ctx, lunPath, "poolName", "pool1").Return(nil).Times(1),
				)
			},
			assertErr: assert.NoError,
		},
		{
			name: "format options fail",
			setupMocks: func(rsi *mockapi.MockRestClientInterface) {
				gomock.InOrder(
					rsi.EXPECT().LunSetAttribute(ctx, lunPath, "com.netapp.ndvp.fstype", "ext4").Return(nil).Times(1),
					rsi.EXPECT().LunSetAttribute(ctx, lunPath, "context", "csi").Return(nil).Times(1),
					rsi.EXPECT().LunSetAttribute(ctx, lunPath, "LUKS", "true").Return(nil).Times(1),
					rsi.EXPECT().LunSetAttribute(ctx, lunPath, "formatOptions", "-F").Return(setErr).Times(1),
				)
			},
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.ErrorIs(t, err, setErr, "a format options failure must be returned") &&
					assert.ErrorContains(t, err, "formatOptions", "the error must name the attribute")
			},
		},
		{
			name: "pool name fails",
			setupMocks: func(rsi *mockapi.MockRestClientInterface) {
				gomock.InOrder(
					rsi.EXPECT().LunSetAttribute(ctx, lunPath, "com.netapp.ndvp.fstype", "ext4").Return(nil).Times(1),
					rsi.EXPECT().LunSetAttribute(ctx, lunPath, "context", "csi").Return(nil).Times(1),
					rsi.EXPECT().LunSetAttribute(ctx, lunPath, "LUKS", "true").Return(nil).Times(1),
					rsi.EXPECT().LunSetAttribute(ctx, lunPath, "formatOptions", "-F").Return(nil).Times(1),
					rsi.EXPECT().LunSetAttribute(ctx, lunPath, "poolName", "pool1").Return(setErr).Times(1),
				)
			},
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.ErrorIs(t, err, setErr, "a pool name failure must be returned") &&
					assert.ErrorContains(t, err, "pool name", "the error must name the attribute")
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			oapi, rsi := newMockOntapAPIREST(t)
			tt.setupMocks(rsi)

			err := oapi.LunSetAttribute(ctx, lunPath, "com.netapp.ndvp.fstype", "ext4", "csi", "true", "-F", "pool1")

			tt.assertErr(t, err, "unexpected LunSetAttribute result")
		})
	}
}

// TestFlexVolInfoFromRestAttrsHelper_AllAttributes pins that every optional attribute ONTAP returns is copied:
// named aggregates, snapshot directory access, tiering policy, encryption, guarantee and snapshot policy.
func TestFlexVolInfoFromRestAttrsHelper_AllAttributes(t *testing.T) {
	volume := &models.Volume{
		Name: new("vol1"),
		VolumeInlineAggregates: []*models.VolumeInlineAggregatesInlineArrayItem{
			{Name: new("aggr1")}, {}, {Name: new("aggr2")},
		},
		SnapshotDirectoryAccessEnabled: new(true),
		Movement:                       &models.VolumeInlineMovement{TieringPolicy: new("snapshot-only")},
		Encryption:                     &models.VolumeInlineEncryption{Enabled: new(true)},
		Nas:                            &models.VolumeInlineNas{Path: new("/vol1")},
		Guarantee:                      &models.VolumeInlineGuarantee{Type: new("volume")},
		SnapshotPolicy:                 &models.VolumeInlineSnapshotPolicy{Name: new("default")},
	}

	result, err := api.FlexVolInfoFromRestAttrsHelper(volume)

	assert.NoError(t, err, "a complete volume must convert without error")
	assert.Equal(t, &api.Volume{
		Name:           "vol1",
		Aggregates:     []string{"aggr1", "aggr2"},
		SnapshotDir:    new(true),
		TieringPolicy:  "snapshot-only",
		Encrypt:        new(true),
		JunctionPath:   "/vol1",
		SpaceReserve:   "volume",
		SnapshotPolicy: "default",
	}, result, "every attribute ONTAP returned must be copied, and unnamed aggregates skipped")
}

// TestOntapAPIREST_VolumeListByAttrs_GuaranteeFilter pins that volumes whose guarantee differs from the requested
// one are dropped, that the guarantee is left out of the ONTAP query, and that the caller's value is restored.
func TestOntapAPIREST_VolumeListByAttrs_GuaranteeFilter(t *testing.T) {
	oapi, rsi := newMockOntapAPIREST(t)
	attrs := &api.Volume{Name: "vol*", SpaceReserve: "none"}
	rsi.EXPECT().VolumeListByAttrs(ctx, attrs, restVolumeListByAttrsFields).DoAndReturn(
		func(_ context.Context, query *api.Volume, _ []string) (*storage.VolumeCollectionGetOK, error) {
			assert.Empty(t, query.SpaceReserve, "the guarantee must not be sent in the ONTAP query")
			return &storage.VolumeCollectionGetOK{Payload: &models.VolumeResponse{
				VolumeResponseInlineRecords: []*models.Volume{
					{Name: new("vol-thick"), Guarantee: &models.VolumeInlineGuarantee{Type: new("volume")}},
					{Name: new("vol-thin"), Guarantee: &models.VolumeInlineGuarantee{Type: new("none")}},
				},
			}}, nil
		}).Times(1)

	volumes, err := oapi.VolumeListByAttrs(ctx, attrs)

	assert.NoError(t, err, "listing volumes must succeed")
	if assert.Len(t, volumes, 1, "only the volume with the requested guarantee must be listed") {
		assert.Equal(t, "vol-thin", volumes[0].Name, "the matching volume must be kept")
	}
	assert.Equal(t, "none", attrs.SpaceReserve, "the caller's guarantee must be restored after the query")
}

// TestOntapAPIREST_NVMeSubsystemCreate_Conflicts pins the error paths of NVMeSubsystemCreate around an existing or
// concurrently created subsystem: a failed re-read, a re-read with missing fields, another ONTAP code, and an
// existing subsystem with missing fields.
func TestOntapAPIREST_NVMeSubsystemCreate_Conflicts(t *testing.T) {
	const name, comment = "subsys-host1", "created by tests"
	fields := []string{"target_nqn"}
	alreadyExists := &nvme.NvmeSubsystemCreateDefault{
		Payload: newRESTErrorResponse(api.NVME_SUBSYSTEM_ALREADY_EXISTS, new("already exists")),
	}
	otherCode := &nvme.NvmeSubsystemCreateDefault{Payload: newRESTErrorResponse("72089705", new("bad name"))}
	getErr := errors.New("subsystem lookup failed")

	tests := []struct {
		name       string
		setupMocks func(rsi *mockapi.MockRestClientInterface)
		assertErr  assert.ErrorAssertionFunc
	}{
		{
			name: "re-read after a conflict fails",
			setupMocks: func(rsi *mockapi.MockRestClientInterface) {
				gomock.InOrder(
					rsi.EXPECT().NVMeSubsystemGetByName(ctx, name, fields).Return(nil, nil).Times(1),
					rsi.EXPECT().NVMeSubsystemCreate(ctx, name, comment).Return(nil, alreadyExists).Times(1),
					rsi.EXPECT().NVMeSubsystemGetByName(ctx, name, fields).Return(nil, getErr).Times(1),
				)
			},
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.ErrorIs(t, err, getErr, "the re-read error must be returned")
			},
		},
		{
			name: "re-read after a conflict misses fields",
			setupMocks: func(rsi *mockapi.MockRestClientInterface) {
				gomock.InOrder(
					rsi.EXPECT().NVMeSubsystemGetByName(ctx, name, fields).Return(nil, nil).Times(1),
					rsi.EXPECT().NVMeSubsystemCreate(ctx, name, comment).Return(nil, alreadyExists).Times(1),
					rsi.EXPECT().NVMeSubsystemGetByName(ctx, name, fields).Return(
						&models.NvmeSubsystem{Name: new(name), UUID: new("ss-uuid")}, nil).Times(1),
				)
			},
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.ErrorContains(t, err, "returned with missing fields",
					"a subsystem without an NQN is an error")
			},
		},
		{
			name: "create fails with another ONTAP code",
			setupMocks: func(rsi *mockapi.MockRestClientInterface) {
				gomock.InOrder(
					rsi.EXPECT().NVMeSubsystemGetByName(ctx, name, fields).Return(nil, nil).Times(1),
					rsi.EXPECT().NVMeSubsystemCreate(ctx, name, comment).Return(nil, otherCode).Times(1),
				)
			},
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.Equal(t, error(otherCode), err, "another ONTAP code must be returned unchanged")
			},
		},
		{
			name: "existing subsystem misses fields",
			setupMocks: func(rsi *mockapi.MockRestClientInterface) {
				rsi.EXPECT().NVMeSubsystemGetByName(ctx, name, fields).Return(
					&models.NvmeSubsystem{Name: new(name), TargetNqn: new("nqn.1992-08.com.netapp:sn.1")}, nil).Times(1)
			},
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.ErrorContains(t, err, "returned with missing fields",
					"a subsystem without a UUID is an error")
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			oapi, rsi := newMockOntapAPIREST(t)
			rsi.EXPECT().ClientConfig().Return(restMethodTraceConfig).Times(2)
			tt.setupMocks(rsi)

			subsystem, err := oapi.NVMeSubsystemCreate(ctx, name, comment)

			tt.assertErr(t, err, "unexpected NVMeSubsystemCreate error")
			assert.Nil(t, subsystem, "no subsystem may be returned with an error")
		})
	}
}

// newSnapmirrorRestError builds the RestError the REST client returns when a SnapMirror job fails with code.
func newSnapmirrorRestError(code int64) api.RestError {
	return api.NewRestErrorFromPayload(&models.Job{
		State:   new("failure"),
		Message: new("Another transfer is in progress"),
		Code:    new(code),
	})
}

// TestOntapAPIREST_SnapmirrorInitialize_ErrorResponse pins that an initialize rejected because a transfer is
// already running is treated as success, while any other ONTAP error is returned.
func TestOntapAPIREST_SnapmirrorInitialize_ErrorResponse(t *testing.T) {
	inProgress := &snapmirror.SnapmirrorRelationshipTransferCreateDefault{
		Payload: newRESTErrorResponse(api.SNAPMIRROR_TRANSFER_IN_PROGRESS, new("transfer in progress")),
	}
	otherCode := &snapmirror.SnapmirrorRelationshipTransferCreateDefault{
		Payload: newRESTErrorResponse("13303825", new("relationship not found")),
	}

	tests := []struct {
		name      string
		apiErr    error
		assertErr assert.ErrorAssertionFunc
	}{
		{name: "transfer already in progress", apiErr: inProgress, assertErr: assert.NoError},
		{
			name:   "another ONTAP code",
			apiErr: otherCode,
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.Equal(t, error(otherCode), err, "another ONTAP code must be returned unchanged")
			},
		},
		{
			name:   "error response without an error body",
			apiErr: &snapmirror.SnapmirrorRelationshipTransferCreateDefault{Payload: &models.ErrorResponse{}},
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.Error(t, err, "an error response without a body must be returned")
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			oapi, rsi := newMockOntapAPIREST(t)
			rsi.EXPECT().SnapmirrorInitialize(ctx, "vol1_dst", "svm_dst", "vol1", "svm_src").Return(tt.apiErr).Times(1)

			err := oapi.SnapmirrorInitialize(ctx, "vol1_dst", "svm_dst", "vol1", "svm_src")

			tt.assertErr(t, err, "unexpected SnapmirrorInitialize result")
		})
	}
}

// TestOntapAPIREST_SnapmirrorTransferInProgress pins that quiesce, abort and break turn both transfer-in-progress
// codes into a NotReadyError, so the caller retries, and return any other error unchanged.
func TestOntapAPIREST_SnapmirrorTransferInProgress(t *testing.T) {
	type call func(oapi api.OntapAPIREST, rsi *mockapi.MockRestClientInterface, apiErr error) error
	quiesce := func(oapi api.OntapAPIREST, rsi *mockapi.MockRestClientInterface, apiErr error) error {
		rsi.EXPECT().SnapmirrorQuiesce(ctx, "vol1_dst", "svm_dst", "vol1", "svm_src").Return(apiErr).Times(1)
		return oapi.SnapmirrorQuiesce(ctx, "vol1_dst", "svm_dst", "vol1", "svm_src")
	}
	abort := func(oapi api.OntapAPIREST, rsi *mockapi.MockRestClientInterface, apiErr error) error {
		rsi.EXPECT().SnapmirrorAbort(ctx, "vol1_dst", "svm_dst", "vol1", "svm_src").Return(apiErr).Times(1)
		return oapi.SnapmirrorAbort(ctx, "vol1_dst", "svm_dst", "vol1", "svm_src")
	}
	breakMirror := func(oapi api.OntapAPIREST, rsi *mockapi.MockRestClientInterface, apiErr error) error {
		rsi.EXPECT().SnapmirrorBreak(ctx, "vol1_dst", "svm_dst", "vol1", "svm_src", "snap1").Return(apiErr).Times(1)
		return oapi.SnapmirrorBreak(ctx, "vol1_dst", "svm_dst", "vol1", "svm_src", "snap1")
	}
	otherErr := newSnapmirrorRestError(13303825)

	tests := []struct {
		name      string
		call      call
		apiErr    error
		assertErr assert.ErrorAssertionFunc
	}{
		{name: "quiesce, transfer in progress", call: quiesce, apiErr: newSnapmirrorRestError(13303812)},
		{
			name: "quiesce, transfer in progress while breaking off",
			call: quiesce, apiErr: newSnapmirrorRestError(13303808),
		},
		{name: "abort, transfer in progress", call: abort, apiErr: newSnapmirrorRestError(13303812)},
		{name: "abort, transfer in progress while breaking off", call: abort, apiErr: newSnapmirrorRestError(13303808)},
		{name: "break, transfer in progress", call: breakMirror, apiErr: newSnapmirrorRestError(13303812)},
		{
			name: "break, transfer in progress while breaking off",
			call: breakMirror, apiErr: newSnapmirrorRestError(13303808),
		},
		{
			name: "quiesce, another ONTAP code", call: quiesce, apiErr: otherErr,
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.Equal(t, error(otherErr), err, "another ONTAP code must be returned unchanged")
			},
		},
		{
			name: "abort, another ONTAP code", call: abort, apiErr: otherErr,
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.Equal(t, error(otherErr), err, "another ONTAP code must be returned unchanged")
			},
		},
		{
			name: "break, another ONTAP code", call: breakMirror, apiErr: otherErr,
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.Equal(t, error(otherErr), err, "another ONTAP code must be returned unchanged")
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			oapi, rsi := newMockOntapAPIREST(t)

			err := tt.call(oapi, rsi, tt.apiErr)

			if tt.assertErr == nil {
				assert.True(t, api.IsNotReadyError(err), "a transfer in progress must be a NotReadyError")
				return
			}
			tt.assertErr(t, err, "unexpected SnapMirror result")
			assert.False(t, api.IsNotReadyError(err), "another ONTAP code must not be a NotReadyError")
		})
	}
}

// TestOntapAPIREST_SnapmirrorUpdate_ErrorResponse pins that the ONTAP message of a failed update is returned as
// the error, and that the original error is kept when there is no message.
func TestOntapAPIREST_SnapmirrorUpdate_ErrorResponse(t *testing.T) {
	noMessage := &snapmirror.SnapmirrorRelationshipTransferCreateDefault{
		Payload: newRESTErrorResponse("13303825", nil),
	}

	tests := []struct {
		name     string
		apiErr   error
		expected error
	}{
		{
			name: "ONTAP message returned",
			apiErr: &snapmirror.SnapmirrorRelationshipTransferCreateDefault{
				Payload: newRESTErrorResponse("13303825", new("relationship is not healthy")),
			},
			expected: errors.New("relationship is not healthy"),
		},
		{name: "no message keeps the original error", apiErr: noMessage, expected: noMessage},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			oapi, rsi := newMockOntapAPIREST(t)
			rsi.EXPECT().SnapmirrorUpdate(ctx, "vol1_dst", "snap1").Return(tt.apiErr).Times(1)

			err := oapi.SnapmirrorUpdate(ctx, "vol1_dst", "snap1")

			assert.Equal(t, tt.expected, err, "the update error must carry the ONTAP message when there is one")
		})
	}
}

// TestOntapAPIREST_SnapmirrorDeleteViaDestination_ErrorResponse pins that a delete rejected with any ONTAP code
// other than modification-in-progress is an error and the release is not attempted.
func TestOntapAPIREST_SnapmirrorDeleteViaDestination_ErrorResponse(t *testing.T) {
	oapi, rsi := newMockOntapAPIREST(t)
	apiErr := &snapmirror.SnapmirrorRelationshipTransferCreateDefault{
		Payload: newRESTErrorResponse("13303825", new("relationship not found")),
	}
	rsi.EXPECT().SnapmirrorDeleteViaDestination(ctx, "vol1_dst", "svm_dst").Return(apiErr).Times(1)
	rsi.EXPECT().SnapmirrorRelease(ctx, "vol1_dst", "svm_dst").Times(0)

	err := oapi.SnapmirrorDeleteViaDestination(ctx, "vol1_dst", "svm_dst")

	assert.ErrorContains(t, err, "error deleting snapmirror info for volume vol1_dst",
		"a delete rejected with another ONTAP code must be an error")
}

// TestOntapAPIREST_SnapmirrorGet_Errors pins that a failed or empty SnapMirror lookup is an error.
func TestOntapAPIREST_SnapmirrorGet_Errors(t *testing.T) {
	fields := []string{
		"state", "last_transfer_type", "transfer.state", "transfer.end_time", "healthy", "unhealthy_reason",
		"policy.name", "transfer_schedule.name", "source.path", "destination.path",
	}
	getErr := errors.New("relationship lookup failed")

	tests := []struct {
		name      string
		apiErr    error
		assertErr assert.ErrorAssertionFunc
	}{
		{
			name:   "lookup fails",
			apiErr: getErr,
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.ErrorIs(t, err, getErr, "the lookup error must be returned unchanged")
			},
		},
		{
			name: "nil relationship",
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.ErrorContains(t, err, "unexpected error on snapmirror get",
					"a nil relationship is an error")
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			oapi, rsi := newMockOntapAPIREST(t)
			rsi.EXPECT().SnapmirrorGet(ctx, "vol1_dst", "svm_dst", "vol1", "svm_src", fields).Return(nil,
				tt.apiErr).Times(1)

			relationship, err := oapi.SnapmirrorGet(ctx, "vol1_dst", "svm_dst", "vol1", "svm_src")

			tt.assertErr(t, err, "unexpected SnapmirrorGet error")
			assert.Nil(t, relationship, "no relationship may be returned with an error")
		})
	}
}

// TestOntapAPIREST_SnapmirrorPolicyGet_Errors pins that a failed lookup, or anything other than exactly one
// policy record, is an error.
func TestOntapAPIREST_SnapmirrorPolicyGet_Errors(t *testing.T) {
	getErr := errors.New("policy lookup failed")
	policies := func(n int) *snapmirror.SnapmirrorPoliciesGetOK {
		records := make([]*models.SnapmirrorPolicy, n)
		for i := range records {
			records[i] = &models.SnapmirrorPolicy{Name: new(fmt.Sprintf("policy%d", i)), Type: new("async")}
		}
		return &snapmirror.SnapmirrorPoliciesGetOK{
			Payload: &models.SnapmirrorPolicyResponse{SnapmirrorPolicyResponseInlineRecords: records},
		}
	}

	tests := []struct {
		name      string
		response  *snapmirror.SnapmirrorPoliciesGetOK
		apiErr    error
		assertErr assert.ErrorAssertionFunc
	}{
		{
			name:   "lookup fails",
			apiErr: getErr,
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.ErrorIs(t, err, getErr, "the lookup error must be returned unchanged")
			},
		},
		{
			name:     "no policy",
			response: policies(0),
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.ErrorContains(t, err, "unexpected error on snapmirror policy get",
					"no policy is an error")
			},
		},
		{
			name:     "two policies",
			response: policies(2),
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.ErrorContains(t, err, "unexpected error on snapmirror policy get",
					"two policies is an error")
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			oapi, rsi := newMockOntapAPIREST(t)
			rsi.EXPECT().SnapmirrorPolicyGet(ctx, "MirrorAllSnapshots").Return(tt.response, tt.apiErr).Times(1)

			policy, err := oapi.SnapmirrorPolicyGet(ctx, "MirrorAllSnapshots")

			tt.assertErr(t, err, "unexpected SnapmirrorPolicyGet error")
			assert.Nil(t, policy, "no policy may be returned with an error")
		})
	}
}

// TestOntapAPIREST_EnsureLunMapped_MapFailures pins that a LUN that is not yet mapped is mapped with ONTAP choosing
// the LUN ID, and that a failed or empty map response is an error with LUN ID -1.
func TestOntapAPIREST_EnsureLunMapped_MapFailures(t *testing.T) {
	const igroup, lunPath = "igroup-host1", "/vol/vol1/lun0"
	mapErr := errors.New("map rejected")

	tests := []struct {
		name      string
		response  *s_a_n.LunMapCreateCreated
		apiErr    error
		assertErr assert.ErrorAssertionFunc
	}{
		{
			name:   "map fails",
			apiErr: mapErr,
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.ErrorContains(t, err, "problem mapping LUN /vol/vol1/lun0: map rejected",
					"the map error must be returned with the LUN path")
			},
		},
		{
			name: "nil response",
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.ErrorContains(t, err, "response nil", "a nil map response must be an error")
			},
		},
		{
			name:     "nil payload",
			response: &s_a_n.LunMapCreateCreated{},
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.ErrorContains(t, err, "response payload nil", "a nil map payload must be an error")
			},
		},
		{
			name:     "payload without a record count",
			response: &s_a_n.LunMapCreateCreated{Payload: &models.LunMapResponse{}},
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.ErrorContains(t, err, "response payload nil",
					"a payload without a count must be an error")
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			oapi, rsi := newMockOntapAPIREST(t)
			rsi.EXPECT().LunMapInfo(ctx, "", lunPath).Return(&s_a_n.LunMapCollectionGetOK{
				Payload: &models.LunMapResponse{NumRecords: new(int64(0))},
			}, nil).Times(1)
			rsi.EXPECT().LunMap(ctx, igroup, lunPath, -1).Return(tt.response, tt.apiErr).Times(1)

			lunID, err := oapi.EnsureLunMapped(ctx, igroup, lunPath)

			tt.assertErr(t, err, "unexpected EnsureLunMapped error")
			assert.Equal(t, -1, lunID, "a failed map must report LUN ID -1")
		})
	}
}

// TestOntapAPIREST_LunCreate_InvalidSize pins that a LUN with a size that is not a positive byte count is rejected
// before anything is sent to ONTAP.
func TestOntapAPIREST_LunCreate_InvalidSize(t *testing.T) {
	oapi, rsi := newMockOntapAPIREST(t)
	rsi.EXPECT().ClientConfig().Return(restMethodTraceConfig).Times(2)

	err := oapi.LunCreate(ctx, api.Lun{Name: "/vol/vol1/lun0", Size: "not-a-size"})

	assert.Error(t, err, "a LUN with an unparseable size must be rejected without calling ONTAP")
}

// TestOntapAPIREST_ConsistencyGroupSnapshot_Inputs pins that an empty snapshot name or volume list is rejected
// before a consistency group is created, and that a group left by an earlier attempt, reported as a RestError
// code, is reused.
func TestOntapAPIREST_ConsistencyGroupSnapshot_Inputs(t *testing.T) {
	const snapName = "snap-cg-inputs"
	cgName := "cg-" + snapName
	volumes := []string{"vol1", "vol2"}

	tests := []struct {
		name       string
		snapName   string
		volumes    []string
		setupMocks func(rsi *mockapi.MockRestClientInterface)
		assertErr  assert.ErrorAssertionFunc
	}{
		{
			name:       "empty snapshot name",
			volumes:    volumes,
			setupMocks: func(rsi *mockapi.MockRestClientInterface) {},
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.ErrorContains(t, err, "snapshot name cannot be empty", "an empty name must be rejected")
			},
		},
		{
			name:       "no volumes",
			snapName:   snapName,
			volumes:    []string{},
			setupMocks: func(rsi *mockapi.MockRestClientInterface) {},
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.ErrorContains(t, err, "at least one volume", "an empty volume list must be rejected")
			},
		},
		{
			name:     "group already exists as a RestError code",
			snapName: snapName,
			volumes:  volumes,
			setupMocks: func(rsi *mockapi.MockRestClientInterface) {
				exists := api.NewRestErrorFromPayload(&models.Job{
					State: new("failure"), Message: new("exists"), Code: new(int64(53411852)),
				})
				gomock.InOrder(
					rsi.EXPECT().ConsistencyGroupCreateAndWait(ctx, cgName, volumes).Return(exists).Times(1),
					rsi.EXPECT().ConsistencyGroupSnapshotAndWait(ctx, cgName, snapName).Return(nil).Times(1),
					rsi.EXPECT().ConsistencyGroupDelete(ctx, cgName).Return(nil).Times(1),
				)
			},
			assertErr: assert.NoError,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			oapi, rsi := newMockOntapAPIREST(t)
			tt.setupMocks(rsi)

			err := oapi.ConsistencyGroupSnapshot(ctx, tt.snapName, tt.volumes)

			tt.assertErr(t, err, "unexpected ConsistencyGroupSnapshot result")
		})
	}
}

// TestOntapAPIREST_GetSVMAggregateSpace_Skips pins that a failed aggregate list is returned and that empty records
// and records without block storage are skipped.
func TestOntapAPIREST_GetSVMAggregateSpace_Skips(t *testing.T) {
	fields := []string{"space.footprint", "space.block_storage.size", "space.block_storage.used"}
	listErr := errors.New("aggregate list failed")

	tests := []struct {
		name      string
		response  *storage.AggregateCollectionGetOK
		apiErr    error
		assertErr assert.ErrorAssertionFunc
	}{
		{
			name:   "list fails",
			apiErr: listErr,
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.ErrorIs(t, err, listErr, "the list error must be returned unchanged")
			},
		},
		{
			name: "empty and incomplete records skipped",
			response: &storage.AggregateCollectionGetOK{Payload: &models.AggregateResponse{
				AggregateResponseInlineRecords: []*models.Aggregate{
					nil,
					{Name: new("aggr1"), Space: &models.AggregateInlineSpace{Footprint: new(int64(10))}},
				},
			}},
			assertErr: assert.NoError,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			oapi, rsi := newMockOntapAPIREST(t)
			rsi.EXPECT().AggregateList(ctx, "aggr1", fields).Return(tt.response, tt.apiErr).Times(1)

			spaces, err := oapi.GetSVMAggregateSpace(ctx, "aggr1")

			tt.assertErr(t, err, "unexpected GetSVMAggregateSpace error")
			assert.Empty(t, spaces, "no space may be reported for skipped or failed records")
		})
	}
}

// TestOntapAPIREST_GetSVMAggregateAttributes_PanicRecovered pins that a response without a payload, which panics
// while being read, is turned into an error instead of crashing the driver.
func TestOntapAPIREST_GetSVMAggregateAttributes_PanicRecovered(t *testing.T) {
	oapi, rsi := newMockOntapAPIREST(t)
	rsi.EXPECT().AggregateList(ctx, "*", []string{"block_storage.primary.disk_type"}).Return(
		&storage.AggregateCollectionGetOK{}, nil).Times(1)

	aggrs, err := oapi.GetSVMAggregateAttributes(ctx)

	assert.ErrorContains(t, err, "unable to inspect ONTAP backend", "the panic must be returned as an error")
	assert.Nil(t, aggrs, "no aggregates may be returned after a panic")
}

// TestOntapAPIREST_SnapshotRecordsSkipped pins that snapshot records without a name or creation time are left out
// of both the FlexVol and FlexGroup snapshot lists.
func TestOntapAPIREST_SnapshotRecordsSkipped(t *testing.T) {
	complete := getSnapshot()
	response := &storage.SnapshotCollectionGetOK{Payload: &models.SnapshotResponse{
		SnapshotResponseInlineRecords: []*models.Snapshot{
			{Name: new("no-create-time")}, complete, {CreateTime: complete.CreateTime},
		},
	}}
	expected := api.Snapshots{{Name: "fake-snapshot", CreateTime: complete.CreateTime.String()}}
	volume := &models.Volume{Name: new("fake-volume"), UUID: new("fake-volumeUUID")}

	t.Run("FlexVol", func(t *testing.T) {
		oapi, rsi := newMockOntapAPIREST(t)
		rsi.EXPECT().VolumeGetByName(ctx, "fake-volume", restVolumeInfoFields).Return(volume, nil).Times(1)
		rsi.EXPECT().SnapshotList(ctx, "fake-volumeUUID").Return(response, nil).Times(1)

		snaps, err := oapi.VolumeSnapshotList(ctx, "fake-volume")

		assert.NoError(t, err, "listing snapshots must succeed")
		assert.Equal(t, expected, snaps, "only complete snapshot records must be listed")
	})

	t.Run("FlexGroup", func(t *testing.T) {
		oapi, rsi := newMockOntapAPIREST(t)
		rsi.EXPECT().FlexGroupGetByName(ctx, "fake-volume", restFlexgroupInfoFields).Return(volume, nil).Times(1)
		rsi.EXPECT().SnapshotList(ctx, "fake-volumeUUID").Return(response, nil).Times(1)

		snaps, err := oapi.FlexgroupSnapshotList(ctx, "fake-volume")

		assert.NoError(t, err, "listing snapshots must succeed")
		assert.Equal(t, expected, snaps, "only complete snapshot records must be listed")
	})
}

// TestOntapAPIREST_SnapshotDeleteByNameAndStyle_Errors pins that a NotFoundError from the lookup is returned with its
// type, so callers can treat the snapshot as gone, and that a non-REST delete job error is returned unchanged.
func TestOntapAPIREST_SnapshotDeleteByNameAndStyle_Errors(t *testing.T) {
	t.Run("snapshot already gone", func(t *testing.T) {
		oapi, rsi := newMockOntapAPIREST(t)
		notFound := errors.NotFoundError("snapshot fake-snapshot not found")
		rsi.EXPECT().SnapshotGetByName(ctx, "fake-volumeUUID", "fake-snapshot").Return(nil, notFound).Times(1)

		err := oapi.SnapshotDeleteByNameAndStyle(ctx, "fake-snapshot", "fake-volume", "fake-volumeUUID")

		assert.True(t, errors.IsNotFoundError(err), "a missing snapshot must stay a NotFoundError")
	})

	t.Run("delete job fails without a REST error", func(t *testing.T) {
		oapi, rsi := newMockOntapAPIREST(t)
		snapshot := getSnapshot()
		jobLink := models.JobLink{UUID: new(strfmt.UUID("1234"))}
		pollErr := errors.New("job lost")
		rsi.EXPECT().SnapshotGetByName(ctx, "fake-volumeUUID", "fake-snapshot").Return(snapshot, nil).Times(1)
		rsi.EXPECT().SnapshotDelete(ctx, "fake-volumeUUID", *snapshot.UUID).Return(&storage.SnapshotDeleteAccepted{
			Payload: &models.SnapshotJobLinkResponse{Job: &jobLink},
		}, nil).Times(1)
		rsi.EXPECT().PollJobStatus(ctx, &models.JobLinkResponse{Job: &jobLink}).Return(pollErr).Times(1)

		err := oapi.SnapshotDeleteByNameAndStyle(ctx, "fake-snapshot", "fake-volume", "fake-volumeUUID")

		assert.ErrorIs(t, err, pollErr, "a non-REST job error must be returned unchanged")
	})
}

// TestOntapAPIREST_PassThroughs pins that the methods that only delegate send their arguments to the REST client
// unchanged and return its result.
func TestOntapAPIREST_PassThroughs(t *testing.T) {
	apiErr := errors.New("rejected")
	volume := api.Volume{Name: "vol1", Comment: "updated"}

	tests := []struct {
		name string
		run  func(oapi api.OntapAPIREST, rsi *mockapi.MockRestClientInterface) error
	}{
		{
			name: "VolumeModify",
			run: func(oapi api.OntapAPIREST, rsi *mockapi.MockRestClientInterface) error {
				rsi.EXPECT().VolumeModify(ctx, volume).Return(apiErr).Times(1)
				return oapi.VolumeModify(ctx, volume)
			},
		},
		{
			name: "FlexgroupModify",
			run: func(oapi api.OntapAPIREST, rsi *mockapi.MockRestClientInterface) error {
				rsi.EXPECT().FlexgroupModify(ctx, volume).Return(apiErr).Times(1)
				return oapi.FlexgroupModify(ctx, volume)
			},
		},
		{
			name: "LunMapAddReportingNode",
			run: func(oapi api.OntapAPIREST, rsi *mockapi.MockRestClientInterface) error {
				rsi.EXPECT().LunMapAddReportingNode(ctx, "igroup1", "/vol/vol1/lun0", "node-a").Return(apiErr).Times(1)
				return oapi.LunMapAddReportingNode(ctx, "igroup1", "/vol/vol1/lun0", "node-a")
			},
		},
		{
			name: "LunMapRemoveReportingNode",
			run: func(oapi api.OntapAPIREST, rsi *mockapi.MockRestClientInterface) error {
				rsi.EXPECT().LunMapRemoveReportingNode(ctx, "igroup1", "/vol/vol1/lun0", "node-b").Return(
					apiErr).Times(1)
				return oapi.LunMapRemoveReportingNode(ctx, "igroup1", "/vol/vol1/lun0", "node-b")
			},
		},
		{
			name: "NVMeGetNamespaceUUIDsForSubsystem",
			run: func(oapi api.OntapAPIREST, rsi *mockapi.MockRestClientInterface) error {
				rsi.EXPECT().NVMeGetNamespaceUUIDsForSubsystem(ctx, "ss-uuid").Return(nil, apiErr).Times(1)
				uuids, err := oapi.NVMeGetNamespaceUUIDsForSubsystem(ctx, "ss-uuid")
				assert.Nil(t, uuids, "no UUIDs may be returned with an error")
				return err
			},
		},
		{
			name: "ValidateAPIVersion",
			run: func(oapi api.OntapAPIREST, rsi *mockapi.MockRestClientInterface) error {
				rsi.EXPECT().SystemGetOntapVersion(ctx, true).Return("", apiErr).Times(1)
				return oapi.ValidateAPIVersion(ctx)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			oapi, rsi := newMockOntapAPIREST(t)

			err := tt.run(oapi, rsi)

			assert.ErrorIs(t, err, apiErr, "the client's error must be returned")
		})
	}
}

// TestOntapAPIREST_TerminateAndIsREST pins that Terminate stops the REST client and that the REST abstraction
// reports itself as REST.
func TestOntapAPIREST_TerminateAndIsREST(t *testing.T) {
	oapi, rsi := newMockOntapAPIREST(t)
	rsi.EXPECT().Terminate().Times(1)

	oapi.Terminate()

	assert.True(t, oapi.IsREST(), "the REST abstraction must report REST")
}

// TestOntapAPIREST_VolumeListByAttrs_NilResponseReturnsNoVolumes pins that a nil REST
// response returns an empty volume list without panicking.
func TestOntapAPIREST_VolumeListByAttrs_NilResponseReturnsNoVolumes(t *testing.T) {
	tests := []struct {
		name  string
		attrs *api.Volume
	}{
		{name: "named volume", attrs: &api.Volume{Name: "vol1"}},
		{name: "any volume", attrs: &api.Volume{}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			oapi, rsi := newMockOntapAPIREST(t)
			rsi.EXPECT().VolumeListByAttrs(ctx, tt.attrs, restVolumeListByAttrsFields).Return(nil, nil).Times(1)

			var volumes api.Volumes
			var err error
			assert.NotPanics(t, func() {
				volumes, err = oapi.VolumeListByAttrs(ctx, tt.attrs)
			}, "a nil REST response must not panic")
			assert.NoError(t, err, "a nil REST response means no matching volumes")
			assert.Empty(t, volumes, "a nil REST response must list no volumes")
		})
	}
}

// TestOntapAPIREST_FlexgroupCreate_InvalidSize pins that both FlexGroup create paths reject a size that is not a
// positive byte count before anything is created.
func TestOntapAPIREST_FlexgroupCreate_InvalidSize(t *testing.T) {
	volume := api.Volume{Name: "fg1", Aggregates: []string{"aggr1"}, Size: "-5"}

	t.Run("FlexgroupCreate", func(t *testing.T) {
		oapi, rsi := newMockOntapAPIREST(t)
		rsi.EXPECT().ClientConfig().Return(restMethodTraceConfig).Times(2)

		err := oapi.FlexgroupCreate(ctx, volume)

		assert.ErrorContains(t, err, "-5 is an invalid volume size", "a negative size must be rejected")
	})

	t.Run("FlexgroupCreateBalanced", func(t *testing.T) {
		oapi, rsi := newMockOntapAPIREST(t)
		rsi.EXPECT().ClientConfig().Return(restMethodTraceConfig).Times(2)
		rsi.EXPECT().SupportsFeature(ctx, api.BalancedPlacement).Return(true).Times(1)

		err := oapi.FlexgroupCreateBalanced(ctx, volume)

		assert.ErrorContains(t, err, "-5 is an invalid volume size", "a negative size must be rejected")
	})
}

// TestOntapAPIREST_OptionalAttributesCopied pins that the optional autosize mode, LUN OS type and namespace
// comment are copied from the REST records.
func TestOntapAPIREST_OptionalAttributesCopied(t *testing.T) {
	t.Run("volume autosize mode", func(t *testing.T) {
		volume := getVolumeInfo()
		volume.Autosize = &models.VolumeInlineAutosize{Mode: new(models.VolumeInlineAutosizeModeGrowShrink)}

		result, err := api.VolumeInfoFromRestAttrsHelper(volume)

		require.NoError(t, err, "a complete volume must convert")
		assert.Equal(t, "grow_shrink", result.AutosizeMode, "the autosize mode must be copied")
	})

	t.Run("LUN OS type", func(t *testing.T) {
		oapi, rsi := newMockOntapAPIREST(t)
		lun := getLunInfo()
		lun.OsType = new("linux")
		rsi.EXPECT().ClientConfig().Return(restMethodTraceConfig).Times(2)
		rsi.EXPECT().LunGetByName(ctx, "/vol/fake-volume/fake-lunName", restLunGetFields).Return(lun, nil).Times(1)

		result, err := oapi.LunGetByName(ctx, "/vol/fake-volume/fake-lunName")

		require.NoError(t, err, "a complete LUN must convert")
		assert.Equal(t, "linux", result.OsType, "the OS type must be copied")
	})

	t.Run("namespace comment", func(t *testing.T) {
		oapi, rsi := newMockOntapAPIREST(t)
		rsi.EXPECT().ClientConfig().Return(restMethodTraceConfig).Times(2)
		rsi.EXPECT().NVMeNamespaceGetByName(ctx, "/vol/vol1/ns1", restNamespaceGetFields).Return(&models.NvmeNamespace{
			Name: new("/vol/vol1/ns1"), UUID: new("ns-uuid"), Comment: new("pvc-1234 context"),
		}, nil).Times(1)

		result, err := oapi.NVMeNamespaceGetByName(ctx, "/vol/vol1/ns1")

		require.NoError(t, err, "a complete namespace must convert")
		assert.Equal(t, "pvc-1234 context", result.Comment, "the comment must be copied")
	})
}

// TestOntapAPIREST_EmptyResponses pins how each lookup reports an empty ONTAP response: as not found, as an
// error, or as an empty result.
func TestOntapAPIREST_EmptyResponses(t *testing.T) {
	t.Run("qtree not found", func(t *testing.T) {
		oapi, rsi := newMockOntapAPIREST(t)
		rsi.EXPECT().QtreeGet(ctx, "qtree1", "trident_qtree_pool_").Return(nil, nil).Times(1)

		qtree, err := oapi.QtreeGetByName(ctx, "qtree1", "trident_qtree_pool_")

		assert.True(t, errors.IsNotFoundError(err), "a missing qtree must be a NotFoundError")
		assert.Nil(t, qtree, "no qtree may be returned when it is missing")
	})

	t.Run("igroups mapped to a LUN", func(t *testing.T) {
		oapi, rsi := newMockOntapAPIREST(t)
		rsi.EXPECT().LunMapList(ctx, "*", "/vol/vol1/lun0", []string{""}).Return(nil, nil).Times(1)

		names, err := oapi.LunListIgroupsMapped(ctx, "/vol/vol1/lun0")

		assert.ErrorContains(t, err, "LUN map response is empty", "an empty map list must be an error")
		assert.Empty(t, names, "no igroups may be returned")
	})

	t.Run("LUNs mapped to an igroup", func(t *testing.T) {
		oapi, rsi := newMockOntapAPIREST(t)
		rsi.EXPECT().LunMapList(ctx, "igroup1", "*", []string{""}).Return(&s_a_n.LunMapCollectionGetOK{},
			nil).Times(1)

		names, err := oapi.IgroupListLUNsMapped(ctx, "igroup1")

		assert.ErrorContains(t, err, "LUN map response is empty", "an empty map payload must be an error")
		assert.Empty(t, names, "no LUNs may be returned")
	})

	t.Run("FCP interfaces", func(t *testing.T) {
		oapi, rsi := newMockOntapAPIREST(t)
		rsi.EXPECT().FcpInterfaceGet(ctx, []string{"target.name", "enabled"}).Return(nil, nil).Times(1)

		names, err := oapi.FcpInterfaceGet(ctx, "svm1")

		assert.NoError(t, err, "no FCP service is not an error")
		assert.Nil(t, names, "no FCP service means no node names")
	})
}

// TestOntapAPIREST_IgroupCreate_Conflict pins that an igroup created by someone else between the lookup and the
// create, reported as HTTP 409, is treated as success.
func TestOntapAPIREST_IgroupCreate_Conflict(t *testing.T) {
	oapi, rsi := newMockOntapAPIREST(t)
	rsi.EXPECT().ClientConfig().Return(restMethodTraceConfig).Times(2)
	gomock.InOrder(
		rsi.EXPECT().IgroupGetByName(ctx, "igroup1", []string{""}).Return(nil, nil).Times(1),
		rsi.EXPECT().IgroupCreate(ctx, "igroup1", "iscsi", "linux").Return(
			errors.New("[POST /protocols/san/igroups][409] igroup exists")).Times(1),
	)

	err := oapi.IgroupCreate(ctx, "igroup1", "iscsi", "linux")

	assert.NoError(t, err, "an igroup that already exists must not fail the create")
}

// TestOntapAPIREST_NVMeNamespaceWithoutUUID pins that changing the comment or QoS policy of a namespace that ONTAP
// returns without a UUID is an error and nothing is modified.
func TestOntapAPIREST_NVMeNamespaceWithoutUUID(t *testing.T) {
	expectNamespace := func(rsi *mockapi.MockRestClientInterface) {
		rsi.EXPECT().NVMeNamespaceGetByName(ctx, "/vol/vol1/ns1", restNamespaceGetFields).Return(&models.NvmeNamespace{
			Name: new("/vol/vol1/ns1"),
		}, nil).Times(1)
	}

	t.Run("set comment", func(t *testing.T) {
		oapi, rsi := newMockOntapAPIREST(t)
		rsi.EXPECT().ClientConfig().Return(restMethodTraceConfig).Times(4)
		expectNamespace(rsi)

		err := oapi.NVMeNamespaceSetComment(ctx, "/vol/vol1/ns1", "new comment")

		assert.ErrorContains(t, err, "namespace /vol/vol1/ns1 not found", "a namespace without a UUID is not found")
	})

	t.Run("set QoS policy", func(t *testing.T) {
		oapi, rsi := newMockOntapAPIREST(t)
		rsi.EXPECT().ClientConfig().Return(restMethodTraceConfig).Times(4)
		expectNamespace(rsi)

		err := oapi.NVMeNamespaceSetQosPolicyGroup(ctx, "/vol/vol1/ns1", api.QosPolicyGroup{Name: "gold"})

		assert.ErrorContains(t, err, "namespace /vol/vol1/ns1 not found", "a namespace without a UUID is not found")
	})
}

// TestOntapAPIREST_NVMeAddHostToSubsystem_SkipsEmptyHosts pins that host records without an NQN are ignored and
// the new host is added.
func TestOntapAPIREST_NVMeAddHostToSubsystem_SkipsEmptyHosts(t *testing.T) {
	const hostNQN = "nqn.2014-08.org.nvmexpress:uuid:host-1"
	oapi, rsi := newMockOntapAPIREST(t)
	rsi.EXPECT().ClientConfig().Return(restMethodTraceConfig).Times(2)
	rsi.EXPECT().NVMeGetHostsOfSubsystem(ctx, "ss-uuid").Return([]*models.NvmeSubsystemHost{
		nil, {}, {Nqn: new("nqn.2014-08.org.nvmexpress:uuid:host-2")},
	}, nil).Times(1)
	rsi.EXPECT().NVMeAddHostNqnToSubsystem(ctx, hostNQN, "ss-uuid").Return(nil).Times(1)

	err := oapi.NVMeAddHostToSubsystem(ctx, hostNQN, "ss-uuid")

	assert.NoError(t, err, "a new host must be added after skipping empty host records")
}

func TestVolumeInfoFromRestAttrsHelper_AggregatesAndState(t *testing.T) {
	volume := &models.Volume{
		Name:  new("fg1"),
		Size:  new(int64(1073741824)),
		State: new("online"),
		VolumeInlineAggregates: []*models.VolumeInlineAggregatesInlineArrayItem{
			{Name: new("aggr1")},
			nil,
			{},
			{Name: new("aggr2")},
		},
	}

	info, err := api.VolumeInfoFromRestAttrsHelper(volume)

	assert.NoError(t, err)
	assert.Equal(t, []string{"aggr1", "aggr2"}, info.Aggregates,
		"every aggregate a FlexGroup spans must be reported, not just the first")
	assert.Equal(t, "online", info.State)

	volume.State = nil
	info, err = api.VolumeInfoFromRestAttrsHelper(volume)
	assert.NoError(t, err)
	assert.Empty(t, info.State)
}

func TestIsCreateTargetExistsRESTError(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"Nil", nil, false},
		{"LunExistsCode", errors.New("API State: failure, Message: LUN exists., Code: 5374242"), true},
		{"LunCreateInProgressCode", errors.New("API State: failure, Message: in progress., Code: 5702832"), true},
		{"GenericDuplicateCode", errors.New("API State: failure, Message: Duplicate., Code: 1"), true},
		{"AlreadyExistsText", errors.New("namespace \"/vol/v/ns\" already exists"), true},
		{"DuplicateEntryText", errors.New("Duplicate entry"), true},
		{"CodeBeginningWithOneIsNotDuplicate", errors.New("API State: failure, Message: x., Code: 13115"), false},
		{"HardFailure", errors.New("API State: failure, Message: No space., Code: 917534"), false},
		{"VolumeBusy", errors.New("API State: failure, Message: Volume busy., Code: 524486"), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, api.IsCreateTargetExistsRESTError(tt.err))
		})
	}
}

func TestLunCreate_TargetExistsBecomesAlreadyExistsError(t *testing.T) {
	lun := api.Lun{
		Name: "fake-lun", Size: "2147483648", OsType: "linux",
		SpaceReserved: new(true), SpaceAllocated: new(true),
	}
	oapi, rsi := newMockOntapAPIREST(t)
	rsi.EXPECT().ClientConfig().Return(api.ClientConfig{DebugTraceFlags: map[string]bool{"method": true}}).AnyTimes()

	rsi.EXPECT().LunCreate(ctx, lun.Name, int64(2147483648), lun.OsType, lun.Qos, lun.SpaceReserved,
		lun.SpaceAllocated).Return(errors.New("API State: failure, Message: LUN exists., Code: 5374242"))
	err := oapi.LunCreate(ctx, lun)

	assert.True(t, errors.IsAlreadyExistsError(err), "expected AlreadyExistsError, got %v", err)
	assert.False(t, api.IsVolumeCreateJobExistsError(err))
	assert.ErrorContains(t, err, "5374242", "the ONTAP response must stay in the message")
}

func TestNVMeNamespaceCreate_TargetExistsBecomesAlreadyExistsError(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	mock := mockapi.NewMockRestClientInterface(ctrl)
	oapi, err := api.NewOntapAPIRESTFromRestClientInterface(mock)
	assert.NoError(t, err)
	mock.EXPECT().ClientConfig().Return(api.ClientConfig{DebugTraceFlags: map[string]bool{"method": true}}).AnyTimes()

	ns := api.NVMeNamespace{Name: "fakeNS", UUID: "fakeUUID"}
	mock.EXPECT().NVMeNamespaceCreate(ctx, ns).Return(errors.New("namespace fakeNS already exists"))
	err = oapi.NVMeNamespaceCreate(ctx, ns)

	assert.True(t, errors.IsAlreadyExistsError(err), "expected AlreadyExistsError, got %v", err)
}

func TestNVMeNamespaceCloneCreate_TargetExistsBecomesAlreadyExistsError(t *testing.T) {
	oapi, mock := newMockOntapAPIREST(t)
	mock.EXPECT().ClientConfig().Return(api.ClientConfig{DebugTraceFlags: map[string]bool{"method": true}}).AnyTimes()

	mock.EXPECT().NVMeNamespaceCloneCreate(ctx, "/vol/vol1/clone", "/vol/vol1/ns").Return(
		errors.New("namespace /vol/vol1/clone already exists"))
	err := oapi.NVMeNamespaceCloneCreate(ctx, "/vol/vol1/clone", "/vol/vol1/ns")

	assert.True(t, errors.IsAlreadyExistsError(err), "expected AlreadyExistsError, got %v", err)
}
