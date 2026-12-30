// Copyright 2025 NetApp, Inc. All Rights Reserved.

package api

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-openapi/runtime"
	"github.com/go-openapi/strfmt"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	drivers "github.com/netapp/trident/storage_drivers"
	"github.com/netapp/trident/storage_drivers/ontap/api/azgo"
	"github.com/netapp/trident/storage_drivers/ontap/api/rest/client/n_a_s"
	"github.com/netapp/trident/storage_drivers/ontap/api/rest/client/s_a_n"
	"github.com/netapp/trident/storage_drivers/ontap/api/rest/client/storage"
	"github.com/netapp/trident/storage_drivers/ontap/api/rest/client/svm"
	"github.com/netapp/trident/storage_drivers/ontap/api/rest/models"
	"github.com/netapp/trident/utils/errors"
	versionutils "github.com/netapp/trident/utils/version"
)

var ctx = context.Background()

func newRestClient(ip string, httpClient *http.Client) *RestClient {
	clientConfig := ClientConfig{
		DebugTraceFlags:                map[string]bool{"method": true},
		ManagementLIF:                  ip,
		Username:                       "username",
		Password:                       "password",
		unitTestTransportConfigSchemes: "http",
	}
	rs, _ := NewRestClient(context.Background(), clientConfig, "svm0", "ontap-nas")

	if rs != nil {
		rs.OntapVersion = "9.12.1"
		rs.svmUUID = "1234"
	}

	return rs
}

func TestNewRestClientStorageAPITimeout(t *testing.T) {
	t.Parallel()

	defaultClient, err := NewRestClient(context.Background(), ClientConfig{
		ManagementLIF:   "127.0.0.1",
		DebugTraceFlags: map[string]bool{},
	}, "svm0", "ontap-nas")
	require.NoError(t, err)
	require.NotNil(t, defaultClient)
	assert.Equal(t, time.Duration(0), defaultClient.httpClient.Timeout)

	overrideClient, err := NewRestClient(context.Background(), ClientConfig{
		ManagementLIF:     "127.0.0.1",
		DebugTraceFlags:   map[string]bool{},
		StorageAPITimeout: 180 * time.Second,
	}, "svm0", "ontap-nas")
	require.NoError(t, err)
	require.NotNil(t, overrideClient)
	assert.Equal(t, 180*time.Second, overrideClient.httpClient.Timeout)
}

func TestPayload(t *testing.T) {
	// //////////////////
	// negative tests //
	// //////////////////

	// pass a nil
	err := ValidatePayloadExists(ctx, nil)
	assert.Equal(t, "result was nil", err.Error(), "Strings not equal")

	// pass an invalid object type (no Payload field on struct)
	err = ValidatePayloadExists(ctx, azgo.ZapiError{})
	assert.Equal(t, "no payload field exists for type 'ZapiError'", err.Error(), "Strings not equal")

	// pass an invalid pointer object type (no Payload field on struct)
	err = ValidatePayloadExists(ctx, &azgo.ZapiError{})
	assert.Equal(t, "no payload field exists for type '*ZapiError'", err.Error(), "Strings not equal")

	// pass a nil pointer
	var svmCollectionGetOK *svm.SvmCollectionGetOK
	err = ValidatePayloadExists(ctx, svmCollectionGetOK)
	assert.Equal(t, "result was nil", err.Error(), "Strings not equal")

	// pass a valid pointer, with a nil Payload field
	svmCollectionGetOK = &svm.SvmCollectionGetOK{}
	err = ValidatePayloadExists(ctx, svmCollectionGetOK)
	assert.Equal(t, "result payload was nil", err.Error(), "Strings not equal")

	// pass a valid instance, with a nil Payload field
	err = ValidatePayloadExists(ctx, svm.SvmCollectionGetOK{})
	assert.Equal(t, "result payload was nil", err.Error(), "Strings not equal")

	// //////////////////
	// positive tests //
	// //////////////////

	// pass a valid pointer, with a minimal Payload
	svmCollectionGetOK = &svm.SvmCollectionGetOK{Payload: &models.SvmResponse{}}
	err = ValidatePayloadExists(ctx, svmCollectionGetOK)
	assert.Nil(t, err)

	// pass an instance, with a minimal Payload
	err = ValidatePayloadExists(ctx, svm.SvmCollectionGetOK{Payload: &models.SvmResponse{}})
	assert.Nil(t, err)
}

func TestMinimumONTAPVersionForREST(t *testing.T) {
	expectedMinimumONTAPVersion := versionutils.MustParseSemantic("9.12.1")
	assert.Equal(t, MinimumONTAPVersion, expectedMinimumONTAPVersion, "Unexpected minimum ONTAP version")
}

func TestExtractErrorResponse(t *testing.T) {
	// //////////////////
	// negative tests //
	// //////////////////

	var eeResponse *models.ErrorResponse

	// pass a nil
	eeResponse, err := ExtractErrorResponse(ctx, nil)
	assert.Nil(t, eeResponse)
	assert.Equal(t, "rest error was nil", err.Error(), "Strings not equal")

	// pass an invalid object type (no Payload field on struct)
	eeResponse, err = ExtractErrorResponse(ctx, azgo.ZapiError{})
	assert.Nil(t, eeResponse)
	assert.Equal(t, "no error payload field exists for type 'ZapiError'", err.Error(), "Strings not equal")

	// pass an invalid pointer object type (no Payload field on struct)
	eeResponse, err = ExtractErrorResponse(ctx, &azgo.ZapiError{})
	assert.Nil(t, eeResponse)
	assert.Equal(t, "no error payload field exists for type '*ZapiError'", err.Error(), "Strings not equal")

	// pass a nil pointer
	var lunMapReportingNodeCollectionGetOK *s_a_n.LunMapReportingNodeCollectionGetOK
	eeResponse, err = ExtractErrorResponse(ctx, lunMapReportingNodeCollectionGetOK)
	assert.Nil(t, eeResponse)
	assert.Equal(t, "rest error was nil", err.Error(), "Strings not equal")

	// pass a valid pointer, with a nil Payload field
	lunMapReportingNodeCollectionGetOK = &s_a_n.LunMapReportingNodeCollectionGetOK{}
	eeResponse, err = ExtractErrorResponse(ctx, lunMapReportingNodeCollectionGetOK)
	assert.Nil(t, eeResponse)
	assert.Equal(t, "no error payload field exists for type '*LunMapReportingNodeResponse'", err.Error(), "Strings not equal")

	// pass a valid instance, with a nil Payload field
	eeResponse, err = ExtractErrorResponse(ctx, s_a_n.LunMapReportingNodeCollectionGetOK{})
	assert.Nil(t, eeResponse)
	assert.Equal(t, "no error payload field exists for type '*LunMapReportingNodeResponse'", err.Error(), "Strings not equal")

	// //////////////////
	// positive tests //
	// //////////////////

	// pass a LunModifyDefault instance, with no error response (this is the success case usually from a REST call)
	lunModifyDefaultResponse := s_a_n.LunModifyDefault{}
	eeResponse, err = ExtractErrorResponse(ctx, lunModifyDefaultResponse)
	assert.Nil(t, err)
	assert.Nil(t, eeResponse)

	// pass a LunModifyDefault instance, with a populated error response
	lunModifyDefaultResponse = s_a_n.LunModifyDefault{
		Payload: &models.ErrorResponse{
			Error: &models.ReturnedError{
				Code:    new("42"),
				Message: new("error 42"),
			},
		},
	}
	eeResponse, err = ExtractErrorResponse(ctx, lunModifyDefaultResponse)
	assert.Nil(t, err)
	assert.NotNil(t, eeResponse)
	assert.Equal(t, *eeResponse.Error.Code, "42", "Unexpected code")
	assert.Equal(t, *eeResponse.Error.Message, "error 42", "Unexpected message")
}

func TestGCNVSemaphoreKey_ReturnsProxyWhenNil(t *testing.T) {
	key := GCNVSemaphoreKey(nil)
	assert.Equal(t, "proxy", key)
}

func TestGCNVSemaphoreKey_ReturnsProxyWhenIncomplete(t *testing.T) {
	tests := []struct {
		name string
		g    *drivers.GCNVConfig
	}{
		{"empty struct", &drivers.GCNVConfig{}},
		{"missing ProjectNumber", &drivers.GCNVConfig{Location: "us-c1", PoolID: "pool-1"}},
		{"missing Location", &drivers.GCNVConfig{ProjectNumber: "123", PoolID: "pool-1"}},
		{"missing PoolID", &drivers.GCNVConfig{ProjectNumber: "123", Location: "us-c1"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			key := GCNVSemaphoreKey(tt.g)
			assert.Equal(t, "proxy", key)
		})
	}
}

func TestGCNVSemaphoreKey_ReturnsUniqueKeyWhenComplete(t *testing.T) {
	g := &drivers.GCNVConfig{
		ProjectNumber: "123456",
		Location:      "us-central1-a",
		PoolID:        "pool-abc",
	}
	key := GCNVSemaphoreKey(g)
	assert.Equal(t, "gcnv:123456/us-central1-a/pool-abc", key)
}

func TestGCNVSemaphoreKey_DifferentBackendsGetDifferentKeys(t *testing.T) {
	g1 := &drivers.GCNVConfig{ProjectNumber: "1", Location: "us-c1", PoolID: "pool-1"}
	g2 := &drivers.GCNVConfig{ProjectNumber: "2", Location: "us-c1", PoolID: "pool-1"}
	g3 := &drivers.GCNVConfig{ProjectNumber: "1", Location: "us-e4", PoolID: "pool-1"}
	g4 := &drivers.GCNVConfig{ProjectNumber: "1", Location: "us-c1", PoolID: "pool-2"}
	k1 := GCNVSemaphoreKey(g1)
	k2 := GCNVSemaphoreKey(g2)
	k3 := GCNVSemaphoreKey(g3)
	k4 := GCNVSemaphoreKey(g4)
	assert.NotEqual(t, k1, k2)
	assert.NotEqual(t, k1, k3)
	assert.NotEqual(t, k1, k4)
	assert.Equal(t, "gcnv:1/us-c1/pool-1", k1)
	assert.Equal(t, "gcnv:2/us-c1/pool-1", k2)
	assert.Equal(t, "gcnv:1/us-e4/pool-1", k3)
	assert.Equal(t, "gcnv:1/us-c1/pool-2", k4)
}

func TestNewGcnvRestClient_UsesProvidedSemaphoreKey(t *testing.T) {
	// Use a no-op transport so we don't hit the network.
	transport := &http.Transport{}
	config := ClientConfig{DebugTraceFlags: map[string]bool{}}
	client, err := NewGcnvRestClient(ctx, config, "svm0", "ontap-nas", transport, "gcnv:999/us-west2/pool-xyz")
	assert.NoError(t, err)
	assert.NotNil(t, client)
	// Terminate must free the semaphore key we passed; should not panic.
	client.Terminate()
}

func TestNewGcnvRestClient_EmptySemaphoreKeyFallsBackToProxy(t *testing.T) {
	transport := &http.Transport{}
	config := ClientConfig{DebugTraceFlags: map[string]bool{}}
	client, err := NewGcnvRestClient(ctx, config, "svm0", "ontap-nas", transport, "")
	assert.NoError(t, err)
	assert.NotNil(t, client)
	client.Terminate()
}

func TestVolumeEncryption(t *testing.T) {
	// negative case:  if nil, should not be set
	veMarshall := models.VolumeInlineEncryption{}
	bytes, _ := json.MarshalIndent(veMarshall, "", "  ")
	assert.Equal(t, `{}`, string(bytes))
	volumeEncrytion := models.VolumeInlineEncryption{}
	json.Unmarshal(bytes, &volumeEncrytion)
	assert.Nil(t, volumeEncrytion.Enabled)

	// positive case:  if set to false, should be sent as false (not omitted)
	veMarshall = models.VolumeInlineEncryption{Enabled: new(false)}
	bytes, _ = json.MarshalIndent(veMarshall, "", "  ")
	assert.Equal(t,
		`{
  "enabled": false
}`,
		string(bytes))
	volumeEncrytion = models.VolumeInlineEncryption{}
	json.Unmarshal(bytes, &volumeEncrytion)
	assert.False(t, *volumeEncrytion.Enabled)

	// positive case:  if set to true, should be sent as true
	veMarshall = models.VolumeInlineEncryption{Enabled: new(true)}
	bytes, _ = json.MarshalIndent(veMarshall, "", "  ")
	assert.Equal(t,
		`{
  "enabled": true
}`,
		string(bytes))
	volumeEncrytion = models.VolumeInlineEncryption{}
	json.Unmarshal(bytes, &volumeEncrytion)
	assert.True(t, *volumeEncrytion.Enabled)
}

func TestSnapmirrorErrorCode(t *testing.T) {
	// ensure the error code remains a *string in the swagger definition (it was incorrectly a number)
	messageCode := new("42")
	smErr := &models.SnapmirrorError{
		Code:    messageCode,
		Message: messageCode,
	}
	assert.Equal(t, messageCode, smErr.Code)
	assert.Equal(t, messageCode, smErr.Message)
}

func setHTTPResponseHeader(w http.ResponseWriter, statusCode int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(statusCode)
}

func mockResourceNotFound(w http.ResponseWriter, r *http.Request) {
	setHTTPResponseHeader(w, http.StatusNotFound)
	json.NewEncoder(w).Encode("")
}

func getIscsiCredentials() *models.IscsiCredentialsResponse {
	chapUser := "admin"
	chapPassword := "********"
	svm := models.IscsiCredentialsInlineSvm{Name: new("fake-svm")}
	inbound := models.IscsiCredentialsInlineChapInlineInbound{User: &chapUser, Password: (*strfmt.Password)(&chapPassword)}
	outbound := models.IscsiCredentialsInlineChapInlineOutbound{User: &chapUser, Password: (*strfmt.Password)(&chapPassword)}
	chap := models.IscsiCredentialsInlineChap{Inbound: &inbound, Outbound: &outbound}
	iscsiCred := models.IscsiCredentials{Chap: &chap, Initiator: new("iqn.1998-01.com.corp.iscsi:name1"), AuthenticationType: new("chap"), Svm: &svm}

	return &models.IscsiCredentialsResponse{
		IscsiCredentialsResponseInlineRecords: []*models.
			IscsiCredentials{&iscsiCred},
		NumRecords: new(int64(1)),
	}
}

func mockIscsiCredentials(w http.ResponseWriter, r *http.Request) {
	iscsiCred := getIscsiCredentials()
	setHTTPResponseHeader(w, http.StatusOK)
	json.NewEncoder(w).Encode(*iscsiCred)
}

func TestOntapREST_IscsiInitiatorGetDefaultAuth(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(mockIscsiCredentials))
	rs := newRestClient(server.Listener.Addr().String(), server.Client())
	assert.NotNil(t, rs)

	_, err := rs.IscsiInitiatorGetDefaultAuth(ctx, []string{""})
	assert.NoError(t, err, "could not get the iscsi initiator default auth")

	server.Close()
}

func mockIscsiServiceResponse(w http.ResponseWriter, r *http.Request) {
	svm := models.IscsiServiceInlineSvm{Name: new("fake-svm")}
	iscsiService := models.IscsiService{
		Enabled: new(true), Target: &models.IscsiServiceInlineTarget{Name: new("iqn.1992-08.com.netapp:sn.574caf71890911e8a6b7005056b4ea79")},
		Svm: &svm,
	}
	iscsiServiceResponse := models.IscsiServiceResponse{
		IscsiServiceResponseInlineRecords: []*models.
			IscsiService{&iscsiService},
	}

	setHTTPResponseHeader(w, http.StatusOK)
	json.NewEncoder(w).Encode(iscsiServiceResponse)
}

func TestOntapREST_IscsiInterfaceGet(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockIscsiServiceResponse, false},
		{"BackendReturnError", mockResourceNotFound, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			iscsi, err := rs.IscsiInterfaceGet(ctx, []string{""})
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not get the iscsi interface")
				assert.Equal(t, "fake-svm",
					*iscsi.Payload.IscsiServiceResponseInlineRecords[0].Svm.Name,
					"svm name does not match")
			} else {
				assert.Error(t, err, "get the iscsi interface")
			}
			server.Close()
		})
	}
}

func mockIscsiCredentialsNumRecordsNil(w http.ResponseWriter, r *http.Request) {
	iscsiCred := getIscsiCredentials()
	iscsiCred.NumRecords = nil
	setHTTPResponseHeader(w, http.StatusOK)
	json.NewEncoder(w).Encode(iscsiCred)
}

func mockIscsiCredentialsFailure(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/api/svm/svms/1234" {
		mockSVM(w, r)
	} else {
		setHTTPResponseHeader(w, http.StatusOK)
		json.NewEncoder(w).Encode("invalidResponse")
	}
}

func mockIscsiCredentialsNumRecordsMoreThanTwo(w http.ResponseWriter, r *http.Request) {
	iscsiCred := getIscsiCredentials()
	iscsiCred.NumRecords = new(int64(3))
	setHTTPResponseHeader(w, http.StatusOK)
	json.NewEncoder(w).Encode(iscsiCred)
}

func TestOntapREST_IscsiInitiatorSetDefaultAuth(t *testing.T) {
	chapUser := "admin"
	chapPassword := "********"
	authType := "chap"

	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"ModifyIscsiCredentials", mockIscsiCredentials, false},
		{"ModifyFail", mockIscsiCredentialsFailure, true},
		{"NumRecordsNilInResponse", mockIscsiCredentialsNumRecordsNil, true},
		{"NumRecordsMoreThanTwoInResponse", mockIscsiCredentialsNumRecordsMoreThanTwo, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			err := rs.IscsiInitiatorSetDefaultAuth(ctx, authType, chapUser, chapPassword, chapUser, chapPassword)
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not update the default auth")
			} else {
				assert.Error(t, err, "updated the default auth")
			}
			server.Close()
		})
	}
}

func mockSVMUUIDNil(w http.ResponseWriter, r *http.Request) {
	svm := models.Svm{
		Name:  new("svm0"),
		State: new("running"),
		SvmInlineAggregates: []*models.SvmInlineAggregatesInlineArrayItem{
			{
				Name: new("aggr1"),
				UUID: nil,
			},
		},
	}

	if r.URL.Path == "/api/svm/svms/1234" {
		setHTTPResponseHeader(w, http.StatusOK)
		json.NewEncoder(w).Encode(svm)
	}

	if r.URL.Path == "/api/svm/svms" {
		svmResponse := models.SvmResponse{
			SvmResponseInlineRecords: []*models.Svm{&svm},
			NumRecords:               new(int64(1)),
		}
		setHTTPResponseHeader(w, http.StatusOK)
		json.NewEncoder(w).Encode(svmResponse)
	}
}

func mockIscsiService(w http.ResponseWriter, r *http.Request) {
	svm := models.IscsiServiceInlineSvm{Name: new("fake-svm")}
	iscsiService := models.IscsiService{
		Enabled: new(true), Target: &models.IscsiServiceInlineTarget{Name: new("iqn.1992-08.com.netapp:sn.574caf71890911e8a6b7005056b4ea79")},
		Svm: &svm,
	}

	setHTTPResponseHeader(w, http.StatusOK)
	json.NewEncoder(w).Encode(iscsiService)
}

func mockIscsiNodeGetName(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/api/svm/svms/1234" {
		mockSVM(w, r)
	}

	if r.URL.Path == "/api/protocols/san/iscsi/services/1234" {
		mockIscsiService(w, r)
	}
}

func TestOntapREST_IscsiNodeGetName(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"successTest", mockIscsiNodeGetName, false},
		{"getSVM_fail", mockResourceNotFound, true},
		{"SVMUUID_fail", mockSVMUUIDNil, true},
		{"getIscsiNode_fail", mockIscsiCredentialsFailure, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			iscsi, err := rs.IscsiNodeGetName(ctx, []string{""})

			if !test.isErrorExpected {
				assert.NoError(t, err, "could not get the iscsi name")
				assert.Equal(t, "fake-svm", *iscsi.Payload.Svm.Name, "svm name does not match")
			} else {
				assert.Error(t, err, "get the iscsi name")
			}
			server.Close()
		})
	}
}

func getIgroup() *models.IgroupResponse {
	igroup := models.Igroup{
		Name: new("igroup1"),
		UUID: new("fakeUUID"),
	}
	IgroupList := []*models.Igroup{&igroup}
	return &models.IgroupResponse{
		IgroupResponseInlineRecords: IgroupList,
		NumRecords:                  new(int64(1)),
	}
}

func mockIgroup(w http.ResponseWriter, r *http.Request) {
	igroupResponse := getIgroup()

	switch r.Method {
	case "GET":
		setHTTPResponseHeader(w, http.StatusOK)
		if r.URL.Path == "/api/protocols/san/igroups/igroup" {
			json.NewEncoder(w).Encode(igroupResponse.IgroupResponseInlineRecords[0])
		} else if r.URL.Path == "/api/protocols/san/igroups" {
			json.NewEncoder(w).Encode(igroupResponse)
		}
	case "POST":
		setHTTPResponseHeader(w, http.StatusCreated)
		json.NewEncoder(w).Encode(igroupResponse)
	case "DELETE":
		setHTTPResponseHeader(w, http.StatusOK)
		json.NewEncoder(w).Encode(nil)
	}
}

func mockIgroupNumRecordsNil(w http.ResponseWriter, r *http.Request) {
	igroupResponse := getIgroup()
	igroupResponse.IgroupResponseInlineRecords[0].UUID = nil
	igroupResponse.NumRecords = nil

	if r.Method == "GET" {
		setHTTPResponseHeader(w, http.StatusOK)
	} else {
		setHTTPResponseHeader(w, http.StatusCreated)
	}
	json.NewEncoder(w).Encode(igroupResponse)
}

func mockIgroupNumRecordsMoreThanOne(w http.ResponseWriter, r *http.Request) {
	igroupResponse := getIgroup()
	igroupResponse.IgroupResponseInlineRecords[0].UUID = nil
	igroupResponse.NumRecords = new(int64(2))
	setHTTPResponseHeader(w, http.StatusCreated)
	json.NewEncoder(w).Encode(igroupResponse)
}

func TestOntapREST_IgroupCreate(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"IgroupCreate", mockIgroup, false},
		{"BackendReturnError", mockResourceNotFound, true},
		{"NumRecordsNilInResponse", mockIgroupNumRecordsNil, true},
		{"NumRecordsMorethanOneInResponse", mockIgroupNumRecordsMoreThanOne, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			err := rs.IgroupCreate(ctx, "igroup1", "fake_igroupType", "linux")
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not create igroup")
			} else {
				assert.Error(t, err, "igroup created")
			}
			server.Close()
		})
	}
}

func TestOntapREST_IgroupList(t *testing.T) {
	tests := []struct {
		name            string
		pattern         string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"InputPatternHasValue", "igroup", mockIgroup, false},
		{"InputPatternEmpty", "", mockIgroup, false},
		{"BackendReturnError", "igroup", mockResourceNotFound, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			igroup, err := rs.IgroupList(ctx, test.pattern, []string{""})

			if !test.isErrorExpected {
				assert.NoError(t, err, "could not get igroup")
				assert.Equal(t, "igroup1",
					*igroup.Payload.IgroupResponseInlineRecords[0].Name,
					"igroup name does not match")
			} else {
				assert.Error(t, err, "get the igroup")
			}
			server.Close()
		})
	}
}

func getHttpServer(
	isNegativeTest bool, mockFunction func(
		hasNextLink bool, w http.ResponseWriter,
		r *http.Request,
	),
) *httptest.Server {
	hasNextLink := true
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !hasNextLink && isNegativeTest {
			mockResourceNotFound(w, r)
		} else {
			mockFunction(hasNextLink, w, r)
			hasNextLink = false
		}
	}))
}

func mockIgroupHrefLinkInternalError(hasNextLink bool, w http.ResponseWriter, r *http.Request) {
	igroup := models.Igroup{
		Name: new("igroup1"),
		UUID: new("fakeUUID"),
	}
	IgroupList := []*models.Igroup{&igroup}
	var hrefLink *models.IgroupResponseInlineLinks
	sc := http.StatusInternalServerError
	if hasNextLink {
		hrefLink = &models.IgroupResponseInlineLinks{
			Next: &models.Href{Href: new("/api/protocols/san/igroups/igroup")},
		}
		sc = http.StatusOK
	}

	igroupResponse := &models.IgroupResponse{
		IgroupResponseInlineRecords: IgroupList,
		NumRecords:                  new(int64(1)),
		Links:                       hrefLink,
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(sc)
	json.NewEncoder(w).Encode(igroupResponse)
}

func mockInternalServerError(hasNextLink bool, w http.ResponseWriter, r *http.Request) {
	setHTTPResponseHeader(w, http.StatusInternalServerError)
	json.NewEncoder(w).Encode(nil)
}

func mockIgroupHrefLink(hasNextLink bool, w http.ResponseWriter, r *http.Request) {
	igroup := models.Igroup{
		Name: new("igroup1"),
		UUID: new("fakeUUID"),
	}
	IgroupList := []*models.Igroup{&igroup}
	var hrefLink *models.IgroupResponseInlineLinks
	if hasNextLink {
		hrefLink = &models.IgroupResponseInlineLinks{
			Next: &models.Href{Href: new("/api/protocols/san/igroups/igroup")},
		}
		hasNextLink = false
	}

	igroupResponse := &models.IgroupResponse{
		IgroupResponseInlineRecords: IgroupList,
		NumRecords:                  new(int64(1)),
		Links:                       hrefLink,
	}

	if r.Method == "GET" {
		setHTTPResponseHeader(w, http.StatusOK)
		if r.URL.Path == "/api/protocols/san/igroups/igroup" {
			json.NewEncoder(w).Encode(igroup)
		} else if r.URL.Path == "/api/protocols/san/igroups" {
			json.NewEncoder(w).Encode(igroupResponse)
		}
	}
}

func mockIgroupHrefLinkNumRecordsNil(hasNextLink bool, w http.ResponseWriter, r *http.Request) {
	igroup := models.Igroup{
		Name: new("igroup1"),
		UUID: new("fakeUUID"),
	}
	IgroupList := []*models.Igroup{&igroup}

	var hrefLink *models.IgroupResponseInlineLinks
	if hasNextLink {
		hrefLink = &models.IgroupResponseInlineLinks{
			Next: &models.Href{Href: new("/api/protocols/san/igroups/igroup")},
		}
	}

	igroupResponse := &models.IgroupResponse{
		IgroupResponseInlineRecords: IgroupList,
		Links:                       hrefLink,
	}

	if r.Method == "GET" {
		setHTTPResponseHeader(w, http.StatusOK)
		if r.URL.Path == "/api/protocols/san/igroups/igroup" {
			json.NewEncoder(w).Encode(igroup)
		} else if r.URL.Path == "/api/protocols/san/igroups" {
			json.NewEncoder(w).Encode(igroupResponse)
		}
	}
}

func TestOntapREST_IgroupListHref(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(hasNextLink bool, w http.ResponseWriter, r *http.Request)
		isNegativeTest  bool
		isErrorExpected bool
	}{
		{"PositiveTestCase", mockIgroupHrefLink, false, false},
		{"NumRecordsNilInResponse", mockIgroupHrefLinkNumRecordsNil, false, false},
		{"SecondGetRequestFailed", mockIgroupHrefLinkInternalError, false, true},
		{"BackendReturnError", mockInternalServerError, true, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := getHttpServer(test.isNegativeTest, test.mockFunction)
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			igroup, err := rs.IgroupList(ctx, "igroup", []string{""})
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not get igroup")
				assert.Equal(t, "igroup1",
					*igroup.Payload.IgroupResponseInlineRecords[0].Name,
					"igroup name does not match")
			} else {
				assert.Error(t, err, "get the igroup")
			}
			server.Close()
		})
	}
}

func TestOntapREST_IgroupGet(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockIgroup, false},
		{"BackendReturnError", mockResourceNotFound, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			igroup, err := rs.IgroupGet(ctx, "igroup")
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not get igroup")
				assert.Equal(t, "igroup1", *igroup.Payload.Name, "igroup name does not match")
			} else {
				assert.Error(t, err, "get the igroup")
			}
			server.Close()
		})
	}
}

func TestOntapREST_IgroupGetByName(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockIgroup, false},
		{"BackendReturnError", mockResourceNotFound, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			igroup, err := rs.IgroupGetByName(ctx, "igroup", []string{""})
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not get igroup")
				assert.Equal(t, "igroup1", *igroup.Name, "igroup name does not match")
			} else {
				assert.Error(t, err, "get the igroup")
			}
			server.Close()
		})
	}
}

func mockIgroupUUIDNil(w http.ResponseWriter, r *http.Request) {
	igroupResponse := getIgroup()
	igroupResponse.IgroupResponseInlineRecords[0].UUID = nil
	setHTTPResponseHeader(w, http.StatusOK)
	json.NewEncoder(w).Encode(igroupResponse)
}

func mockIgroupCreateFail(w http.ResponseWriter, r *http.Request) {
	igroupResponse := getIgroup()

	if r.Method == "GET" {
		setHTTPResponseHeader(w, http.StatusOK)
	} else {
		setHTTPResponseHeader(w, http.StatusInternalServerError)
	}
	json.NewEncoder(w).Encode(igroupResponse)
}

func TestOntapREST_IgroupAdd(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockIgroup, false},
		{"BackendReturnError", mockResourceNotFound, true},
		{"UUIDNil", mockIgroupUUIDNil, true},
		{"IgroupCreateFail", mockIgroupCreateFail, true},
		{"NumRecordsNilInResponse", mockIgroupNumRecordsNil, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			err := rs.IgroupAdd(ctx, "igroup", "iqn.1993-08.org.debian:01:9031309bbebd")
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not add igroup")
			} else {
				assert.Error(t, err, "igroup added")
			}
			server.Close()
		})
	}
}

func TestOntapREST_IgroupRemove(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockIgroup, false},
		{"BackendReturnError", mockResourceNotFound, true},
		{"UUIDNil", mockIgroupUUIDNil, true},
		{"IgroupCreateFail", mockIgroupCreateFail, true},
		{"NumRecordsNilInResponse", mockIgroupNumRecordsNil, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			err := rs.IgroupRemove(ctx, "igroup", "iqn.1993-08.org.debian:01:9031309bbebd")
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not remove igroup")
			} else {
				assert.Error(t, err, "igroup removed")
			}
			server.Close()
		})
	}
}

func TestOntapREST_IgroupDestroy(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockIgroup, false},
		{"BackendReturnError", mockResourceNotFound, true},
		{"UUIDNil", mockIgroupUUIDNil, false},
		{"IgroupCreateFail", mockIgroupCreateFail, true},
		{"NumRecordsNilInResponse", mockIgroupNumRecordsNil, false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			err := rs.IgroupDestroy(ctx, "igroup")
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not delete igroup")
			} else {
				assert.Error(t, err, "igroup deleted")
			}
			server.Close()
		})
	}
}

func mockLunListResponse(hasNextLink bool, w http.ResponseWriter, r *http.Request) {
	lunInfo := getLunInfo(new("lunAttr"))
	var hrefLink *models.LunResponseInlineLinks
	if hasNextLink {
		hrefLink = &models.LunResponseInlineLinks{
			Next: &models.Href{Href: new("/api/storage/luns")},
		}
		hasNextLink = false
	}

	lunResponse := models.LunResponse{
		LunResponseInlineRecords: []*models.Lun{lunInfo},
		NumRecords:               new(int64(1)),
		Links:                    hrefLink,
	}

	setHTTPResponseHeader(w, http.StatusOK)
	if r.URL.Path == "/api/storage/luns/fake-lunName" {
		json.NewEncoder(w).Encode(lunInfo)
	} else {
		json.NewEncoder(w).Encode(lunResponse)
	}
}

func mockLunListResponseInternalError(hasNextLink bool, w http.ResponseWriter, r *http.Request) {
	lunInfo := getLunInfo(new("lunAttr"))
	var hrefLink *models.LunResponseInlineLinks
	sc := http.StatusInternalServerError
	if hasNextLink {
		hrefLink = &models.LunResponseInlineLinks{
			Next: &models.Href{Href: new("/api/storage/luns")},
		}
		sc = http.StatusOK
	}

	lunResponse := models.LunResponse{
		LunResponseInlineRecords: []*models.Lun{lunInfo},
		NumRecords:               new(int64(1)),
		Links:                    hrefLink,
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(sc)
	json.NewEncoder(w).Encode(lunResponse)
}

func mockLunListResponseNumRecordsNil(hasNextLink bool, w http.ResponseWriter, r *http.Request) {
	lunInfo := getLunInfo(new("lunAttr"))

	var hrefLink *models.LunResponseInlineLinks
	if hasNextLink {
		hrefLink = &models.LunResponseInlineLinks{
			Next: &models.Href{Href: new("/api/storage/luns")},
		}
	}

	lunResponse := models.LunResponse{
		LunResponseInlineRecords: []*models.Lun{lunInfo},
		Links:                    hrefLink,
	}

	setHTTPResponseHeader(w, http.StatusOK)
	if r.URL.Path == "/api/storage/luns/fake-lunName" {
		json.NewEncoder(w).Encode(lunInfo)
	} else {
		json.NewEncoder(w).Encode(lunResponse)
	}
}

func TestOntapREST_LunListByPattern(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(hasNextLink bool, w http.ResponseWriter, r *http.Request)
		isNegativeTest  bool
		isErrorExpected bool
	}{
		{"PositiveTest", mockLunListResponse, false, false},
		{"NumRecordsNilInResponse", mockLunListResponseNumRecordsNil, false, false},
		{"SecondGetRequestFail", mockLunListResponseInternalError, false, true},
		{"BackendReturnError", mockInternalServerError, false, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := getHttpServer(test.isNegativeTest, test.mockFunction)
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			lunResponse, err := rs.LunList(ctx, "*", []string{""})
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not get LUN")
				assert.Equal(t, "fake-lunName",
					*lunResponse.Payload.LunResponseInlineRecords[0].Name, "lun name does not match")
			} else {
				assert.Error(t, err, "get the LUN by name")
			}
			server.Close()
		})
	}
}

func getLunInfo(lunAttr *string) *models.Lun {
	igroup := models.LunInlineLunMapsInlineArrayItemInlineIgroup{Name: new("igroup1")}
	lunMap := []*models.LunInlineLunMapsInlineArrayItem{
		{Igroup: &igroup, LogicalUnitNumber: new(int64(12345))},
	}

	lunAttrList := []*models.LunInlineAttributesInlineArrayItem{
		{Name: lunAttr},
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
		Name:                new("fake-lunName"),
		UUID:                new("fake-lunUUID"),
		SerialNumber:        new("fake-serialNumber"),
		Status:              &status,
		Enabled:             new(false),
		Comment:             new("LUN for flexvol"),
		Space:               &space,
		CreateTime:          new(strfmt.NewDateTime()),
		Location:            location,
		QosPolicy:           &qosPolicy,
		LunInlineLunMaps:    lunMap,
		LunInlineAttributes: lunAttrList,
	}
	return &lun
}

func mockLunMapResponse(w http.ResponseWriter, r *http.Request) {
	initiatorGroup := "initiatorGroup"

	lunMapResponse := &models.LunMapResponse{
		NumRecords: new(int64(1)),
		LunMapResponseInlineRecords: []*models.LunMap{
			{
				LogicalUnitNumber: nil,
				Igroup: &models.LunMapInlineIgroup{
					Name: new(initiatorGroup),
					UUID: new("fake-igroupUUID"),
				},
			},
		},
	}

	if r.Method == "POST" {
		setHTTPResponseHeader(w, http.StatusCreated)
		json.NewEncoder(w).Encode(lunMapResponse)
	} else {
		setHTTPResponseHeader(w, http.StatusOK)
		json.NewEncoder(w).Encode(lunMapResponse)
	}
}

func mockLunResponse(w http.ResponseWriter, r *http.Request) {
	lunInfo := getLunInfo(new("lunAttr"))
	lunResponse := models.LunResponse{LunResponseInlineRecords: []*models.Lun{lunInfo}, NumRecords: new(int64(1))}
	switch r.Method {
	case "GET":
		if r.URL.Path == "/api/protocols/san/lun-maps" {
			mockLunMapResponse(w, r)
		} else {
			setHTTPResponseHeader(w, http.StatusOK)
			if r.URL.Path == "/api/storage/luns/fake-lunName" {
				json.NewEncoder(w).Encode(lunInfo)
			} else {
				json.NewEncoder(w).Encode(lunResponse)
			}
		}
	case "POST":
		if r.URL.Path == "/api/protocols/san/lun-maps" {
			mockLunMapResponse(w, r)
		} else {
			setHTTPResponseHeader(w, http.StatusCreated)
			json.NewEncoder(w).Encode(lunResponse)
		}
	case "DELETE", "PATCH":
		setHTTPResponseHeader(w, http.StatusOK)
		json.NewEncoder(w).Encode(nil)
	}
}

func mockLunResponseNumRecordsNil(w http.ResponseWriter, r *http.Request) {
	lunInfo := getLunInfo(new("lunAttr"))
	lunResponse := models.LunResponse{LunResponseInlineRecords: []*models.Lun{lunInfo}}
	if r.Method == "GET" {
		if r.URL.Path == "/api/protocols/san/lun-maps" {
			mockLunMapResponse(w, r)
		} else {
			setHTTPResponseHeader(w, http.StatusOK)
			if r.URL.Path == "/api/storage/luns/fake-lunName" {
				json.NewEncoder(w).Encode(lunInfo)
			} else {
				json.NewEncoder(w).Encode(lunResponse)
			}
		}
	}
}

func mockLunResponseNumRecordsZero(w http.ResponseWriter, r *http.Request) {
	lunResponse := models.LunResponse{
		LunResponseInlineRecords: []*models.Lun{},
		NumRecords:               new(int64(0)),
	}
	if r.Method == "GET" {
		if r.URL.Path == "/api/protocols/san/lun-maps" {
			mockLunMapResponse(w, r)
		} else {
			setHTTPResponseHeader(w, http.StatusOK)
			if r.URL.Path == "/api/storage/luns/fake-lunName" {
				// LunGetByName calls LunList
				json.NewEncoder(w).Encode(lunResponse)
			} else {
				json.NewEncoder(w).Encode(lunResponse)
			}
		}
	}
}

func TestOntapREST_LunGetByName(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isResponseNil   bool
		isErrorExpected bool
	}{
		{"PositiveTest", mockLunResponse, false, false},
		{"NumRecordsNilInResponse", mockLunResponseNumRecordsNil, true, true},
		{"NumRecordsZeroInResponse", mockLunResponseNumRecordsZero, false, true},
		{"BackendReturnError", mockResourceNotFound, true, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			lunResponse, err := rs.LunGetByName(ctx, "fake-lunName", []string{""})
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not get LUN by name")
				if !test.isResponseNil {
					assert.Equal(t, "fake-lunName", *lunResponse.Name, "lun name does not match")
				}
			} else {
				assert.Error(t, err, "get the LUN by name")
			}
			server.Close()
		})
	}
}

func TestOntapREST_LunGet(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockLunResponse, false},
		{"BackendReturnError", mockResourceNotFound, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			lunResponse, err := rs.LunGet(ctx, "fake-lunName")
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not get LUN")
				assert.Equal(t, "fake-lunName", *lunResponse.Payload.Name, "lun name does not match")
			} else {
				assert.Error(t, err, "get the LUN")
			}
			server.Close()
		})
	}
}

func TestOntapREST_LunCloneCreate(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		lunPath         string
		isErrorExpected bool
	}{
		{"PositiveTest", mockLunResponse, "/fake-lunName", false},
		{"BackendReturnError", mockResourceNotFound, "/fake-lunName", true},
		{"BackendReturnInvalidLunIQN", mockResourceNotFound, "failure_65dc2f4b_adbe_4ed3_8b73_6c61d5eac054", true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			err := rs.LunCloneCreate(ctx, test.lunPath, "/fake-lunName", int64(2147483648), "linux",
				QosPolicyGroup{Name: "qosPolicy", Kind: QosPolicyGroupKind})
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not create clone of the LUN")
			} else {
				assert.Error(t, err, "clone created")
			}
			server.Close()
		})
	}
}

func TestOntapREST_LunCreate(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		lunPath         string
		isErrorExpected bool
	}{
		{"PositiveTest", mockLunResponse, "/fake-lunName", false},
		{"BackendReturnError", mockResourceNotFound, "/fake-lunName", true},
		{"BackendReturnInvalidLunIQN", mockResourceNotFound, "failure_65dc2f4b_adbe_4ed3_8b73_6c61d5eac054", true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			err := rs.LunCreate(ctx, test.lunPath, int64(2147483648), "linux",
				QosPolicyGroup{Name: "qosPolicy", Kind: QosPolicyGroupKind}, new(false), new(false))
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not create LUN")
			} else {
				assert.Error(t, err, "LUN created")
			}
			server.Close()
		})
	}
}

func TestOntapREST_LunDelete(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockLunResponse, false},
		{"BackendReturnError", mockResourceNotFound, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			err := rs.LunDelete(ctx, "fake-lunName", false)
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not delete LUN")
			} else {
				assert.Error(t, err, "LUN deleted")
			}
			server.Close()
		})
	}
}

func TestOntapREST_LunGetComment(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockLunResponse, false},
		{"BackendReturnError", mockResourceNotFound, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			comment, err := rs.LunGetComment(ctx, "fake-lunName")
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not get LUN comment")
				assert.Equal(t, "LUN for flexvol", comment, "lun comment does not match")
			} else {
				assert.Error(t, err, "get LUN comment")
			}
			server.Close()
		})
	}
}

func mockLunMapResponseCreateFailure(w http.ResponseWriter, r *http.Request) {
	setHTTPResponseHeader(w, http.StatusInternalServerError)
	json.NewEncoder(w).Encode(nil)
}

func mockLunResponseFailure(w http.ResponseWriter, r *http.Request) {
	lunInfo := getLunInfo(new("lunAttr"))
	lunResponse := models.LunResponse{LunResponseInlineRecords: []*models.Lun{lunInfo}, NumRecords: new(int64(1))}
	switch r.Method {
	case "GET":
		if r.URL.Path == "/api/protocols/san/lun-maps" {
			mockLunMapResponse(w, r)
		} else {
			setHTTPResponseHeader(w, http.StatusOK)
			if r.URL.Path == "/api/storage/luns/fake-lunName" {
				json.NewEncoder(w).Encode(lunInfo)
			} else {
				json.NewEncoder(w).Encode(lunResponse)
			}
		}
	case "POST":
		if r.URL.Path == "/api/protocols/san/lun-maps" {
			mockLunMapResponseCreateFailure(w, r)
		} else {
			setHTTPResponseHeader(w, http.StatusCreated)
			json.NewEncoder(w).Encode(lunResponse)
		}
	case "DELETE", "PATCH":
		mockLunMapResponseCreateFailure(w, r)
	}
}

func mockLunResponseUUIDNil(w http.ResponseWriter, r *http.Request) {
	lunInfo := getLunInfo(new("lunAttr"))
	lunInfo.UUID = nil
	lunInfo.Name = nil
	lunResponse := models.LunResponse{LunResponseInlineRecords: []*models.Lun{lunInfo}, NumRecords: new(int64(1))}
	if r.Method == "GET" {
		if r.URL.Path == "/api/protocols/san/lun-maps" {
			mockLunMapResponse(w, r)
		} else {
			setHTTPResponseHeader(w, http.StatusOK)
			if r.URL.Path == "/api/storage/luns/fake-lunName" {
				json.NewEncoder(w).Encode(lunInfo)
			} else {
				json.NewEncoder(w).Encode(lunResponse)
			}
		}
	}
}

func TestOntapREST_LunSetComment(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockLunResponse, false},
		{"NumRecordsNilInResponse", mockLunResponseNumRecordsNil, true},
		{"UUIDNilInResponse", mockLunResponseUUIDNil, true},
		{"BackendReturnError", mockResourceNotFound, true},
		{"modifyFailed", mockLunResponseFailure, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			err := rs.LunSetComment(ctx, "/fake-lunName", "new_comment")
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not update the LUN comment")
			} else {
				assert.Error(t, err, "update the LUN comment")
			}
			server.Close()
		})
	}
}

func mockLunResponseLunInlineAttributesNil(w http.ResponseWriter, r *http.Request) {
	lunInfo := getLunInfo(new("lunAttr"))
	lunInfo.UUID = nil
	lunInfo.Name = nil
	lunInfo.LunInlineAttributes = nil
	lunResponse := models.LunResponse{LunResponseInlineRecords: []*models.Lun{lunInfo}, NumRecords: new(int64(1))}
	if r.Method == "GET" {
		if r.URL.Path == "/api/protocols/san/lun-maps" {
			mockLunMapResponse(w, r)
		} else {
			setHTTPResponseHeader(w, http.StatusOK)
			if r.URL.Path == "/api/storage/luns/fake-lunName" {
				json.NewEncoder(w).Encode(lunInfo)
			} else {
				json.NewEncoder(w).Encode(lunResponse)
			}
		}
	}
}

func TestOntapREST_LunGetAttribute(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockLunResponse, false},
		{"BackendReturnError", mockResourceNotFound, true},
		{"NumRecordsNilInResponse", mockLunResponseNumRecordsNil, true},
		{"UUIDNilInResponse", mockLunResponseUUIDNil, false},
		{"InlineAttributesNil", mockLunResponseLunInlineAttributesNil, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			attr, err := rs.LunGetAttribute(ctx, "/fake-lunName", "comment")
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not get LUN attribute")
				assert.Equal(t, "", attr, "lun attribute name is not empty")
			} else {
				assert.Error(t, err, "get LUN attribute")
			}
			server.Close()
		})
	}
}

func mockLunAttrNotExistsResponse(w http.ResponseWriter, r *http.Request) {
	lunInfo := getLunInfo(nil)
	lunResponse := models.LunResponse{LunResponseInlineRecords: []*models.Lun{lunInfo}, NumRecords: new(int64(1))}
	switch r.Method {
	case "GET":
		setHTTPResponseHeader(w, http.StatusOK)
		if r.URL.Path == "/api/storage/luns/fake-lunName" {
			json.NewEncoder(w).Encode(lunInfo)
		} else {
			json.NewEncoder(w).Encode(lunResponse)
		}
	case "POST":
		setHTTPResponseHeader(w, http.StatusCreated)
		json.NewEncoder(w).Encode(nil)
	}
}

func TestOntapREST_LunAttributeModify(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockLunResponse, false},
		{"LunAttrNotFound", mockLunAttrNotExistsResponse, false},
		{"BackendReturnError", mockResourceNotFound, true},
		{"UUIDNilInResponse", mockLunResponseUUIDNil, true},
		{"NumRecordsNilInResponse", mockLunResponseNumRecordsNil, true},
		{"modifyFailed", mockLunResponseFailure, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			err := rs.LunSetAttribute(ctx, "/fake-lunName", "lunAttr", "lunAttr1")
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not update LUN attribute")
			} else {
				assert.Error(t, err, "updated LUN attribute")
			}
			server.Close()
		})
	}
}

func TestOntapREST_LunSetQosPolicyGroup(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockLunResponse, false},
		{"BackendReturnError", mockResourceNotFound, true},
		{"UUIDNilInResponse", mockLunResponseUUIDNil, true},
		{"NumRecordsNilInResponse", mockLunResponseNumRecordsNil, true},
		{"modifyFailed", mockLunResponseFailure, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			err := rs.LunSetQosPolicyGroup(ctx, "/fake-lunName", "fake-qosPolicy")
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not update the qos policy on LUN")
			} else {
				assert.Error(t, err, "qos policy updated on LUN")
			}
			server.Close()
		})
	}
}

func TestOntapREST_LunRename(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockLunResponse, false},
		{"BackendReturnError", mockResourceNotFound, true},
		{"UUIDNilInResponse", mockLunResponseUUIDNil, true},
		{"NumRecordsNilInResponse", mockLunResponseNumRecordsNil, true},
		{"modifyFailed", mockLunResponseFailure, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			err := rs.LunRename(ctx, "/fake-lunName", "/fake-NewlunName")
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not rename the LUN")
			} else {
				assert.Error(t, err, "LUN renamed")
			}
			server.Close()
		})
	}
}

func TestOntapREST_LunRename_UsesJSONContentType(t *testing.T) {
	var patchContentType string

	handler := func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "PATCH" {
			patchContentType = r.Header.Get("Content-Type")
		}
		mockLunResponse(w, r)
	}

	server := httptest.NewServer(http.HandlerFunc(handler))
	defer server.Close()

	rs := newRestClient(server.Listener.Addr().String(), server.Client())
	assert.NotNil(t, rs)

	err := rs.LunRename(ctx, "/fake-lunName", "/fake-NewlunName")
	assert.NoError(t, err)
	assert.Contains(t, patchContentType, "application/json")
	assert.NotContains(t, strings.ToLower(patchContentType), "multipart/form-data")
}

func mockLunResponseSuccessAsync(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/api/cluster/jobs/1234" {
		mockJobResponse(w, r)
	} else if r.Method == "PATCH" {
		mockRequestAccepted(w, r)
	} else {
		lunInfo := getLunInfo(new("lunAttr"))
		lunResponse := models.LunResponse{
			LunResponseInlineRecords: []*models.Lun{lunInfo},
			NumRecords:               new(int64(1)),
		}

		r.Host = "127.0.0.1"
		setHTTPResponseHeader(w, http.StatusOK)
		json.NewEncoder(w).Encode(lunResponse)
	}
}

func mockJobResponseBadRequest(w http.ResponseWriter, r *http.Request) {
	jobLink := models.Job{
		UUID:  new(strfmt.UUID("1234")),
		State: new(models.JobStateSuccess),
		Error: &models.JobInlineError{
			Code:    new("5376461"),
			Message: new("mock error which resulted in job failure"),
		},
	}
	setHTTPResponseHeader(w, http.StatusBadRequest)
	json.NewEncoder(w).Encode(jobLink)
}

func TestOntapREST_LunRename_Async(t *testing.T) {
	tests := []struct {
		name            string
		newName         string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", "fake_valid_new_name", mockLunResponseSuccessAsync, false},
		{"NegativeTest", "fake-%invalid-new-name", mockJobResponseBadRequest, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			err := rs.LunRename(ctx, "fake-oldLunName", test.newName)
			if !test.isErrorExpected {
				assert.NoError(t, err, "expected no error in LUN rename, but got one.")
			} else {
				assert.Error(t, err, "expected error in LUN rename, but got none.")
			}
			server.Close()
		})
	}
}

func TestOntapREST_LunMapInfo(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockLunResponse, false},
		{"BackendReturnError", mockResourceNotFound, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			lunMapInfo, err := rs.LunMapInfo(ctx, "fake-initiatorGroupName", "/fake-lunName")
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not get the LUN map")
				assert.Equal(t, "initiatorGroup",
					*lunMapInfo.Payload.LunMapResponseInlineRecords[0].Igroup.Name,
					"initiator group name does not match")
			} else {
				assert.Error(t, err, "get the LUN map info")
			}
			server.Close()
		})
	}
}

func mockLunResponseInternalError(w http.ResponseWriter, r *http.Request) {
	lunInfo := getLunInfo(new("lunAttr"))
	lunResponse := models.LunResponse{LunResponseInlineRecords: []*models.Lun{lunInfo}}
	if r.Method == "GET" {
		if r.URL.Path == "/api/protocols/san/lun-maps" {
			mockLunMapResponse(w, r)
		} else {
			setHTTPResponseHeader(w, http.StatusInternalServerError)
			if r.URL.Path == "/api/storage/luns/fake-lunName" {
				json.NewEncoder(w).Encode(lunInfo)
			} else {
				json.NewEncoder(w).Encode(lunResponse)
			}
		}
	}
}

func mockLunMapResponseNumRecordsNil(w http.ResponseWriter, r *http.Request) {
	initiatorGroup := "initiatorGroup"

	lunMapResponse := &models.LunMapResponse{
		LunMapResponseInlineRecords: []*models.LunMap{
			{
				LogicalUnitNumber: nil,
				Igroup: &models.LunMapInlineIgroup{
					Name: new(initiatorGroup),
					UUID: new("fake-igroupUUID"),
				},
			},
		},
	}

	setHTTPResponseHeader(w, http.StatusOK)
	json.NewEncoder(w).Encode(lunMapResponse)
}

func mockLunMapResponseNumRecordsZero(w http.ResponseWriter, r *http.Request) {
	initiatorGroup := "initiatorGroup"

	lunMapResponse := &models.LunMapResponse{
		LunMapResponseInlineRecords: []*models.LunMap{
			{
				LogicalUnitNumber: nil,
				Igroup: &models.LunMapInlineIgroup{
					Name: new(initiatorGroup),
					UUID: new("fake-igroupUUID"),
				},
			},
		},
		NumRecords: new(int64(0)),
	}

	setHTTPResponseHeader(w, http.StatusOK)
	json.NewEncoder(w).Encode(lunMapResponse)
}

func mockLunMapResponseIgroupUUIDNil(w http.ResponseWriter, r *http.Request) {
	initiatorGroup := "initiatorGroup"

	lunMapResponse := &models.LunMapResponse{
		LunMapResponseInlineRecords: []*models.LunMap{
			{
				LogicalUnitNumber: nil,
				Igroup: &models.LunMapInlineIgroup{
					Name: new(initiatorGroup),
					UUID: nil,
				},
			},
		},
		NumRecords: new(int64(1)),
	}

	setHTTPResponseHeader(w, http.StatusOK)
	json.NewEncoder(w).Encode(lunMapResponse)
}

func TestOntapREST_LunUnmap(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockLunResponse, false},
		{"BackendReturnError", mockResourceNotFound, true},
		{"LunMapNumRecordsNilInResponse", mockLunMapResponseNumRecordsNil, true},
		{"LunMapNumRecordsZero", mockLunMapResponseNumRecordsZero, false},
		{"IgroupUUIDNil", mockLunMapResponseIgroupUUIDNil, true},
		{"LunNumRecordsNilInResponse", mockLunResponseNumRecordsNil, true},
		{"UUIDNilInResponse", mockLunResponseUUIDNil, true},
		{"UnmapFailed", mockLunResponseFailure, true},
		{"BackendCouldNotUnmapLun", mockLunResponseInternalError, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			err := rs.LunUnmap(ctx, "fake-initiatorGroupName", "/fake-lunName")
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not unmap LUN")
			} else {
				assert.Error(t, err, "unmap the LUN")
			}
			server.Close()
		})
	}
}

func TestOntapREST_LunMap(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockLunResponse, false},
		{"BackendReturnError", mockResourceNotFound, true},
		{"NumRecordsNilInResponse", mockLunResponseNumRecordsNil, true},
		{"LunMapFailed", mockLunResponseFailure, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			lumMapResponse, err := rs.LunMap(ctx, "fake-initiatorGroupName", "/fake-lunName", 0)
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not get the LUN map")
				assert.Equal(t, "initiatorGroup",
					*lumMapResponse.Payload.LunMapResponseInlineRecords[0].Igroup.Name,
					"initiator group name does not match")
			} else {
				assert.Error(t, err, "get the LUN map")
			}
			server.Close()
		})
	}
}

func TestOntapREST_LunMapList(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockLunResponse, false},
		{"BackendReturnError", mockResourceNotFound, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			lumMapResponse, err := rs.LunMapList(ctx, "fake-initiatorGroupName", "/dev/sda", []string{""})
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not get the LUN map")
				assert.Equal(t, "initiatorGroup",
					*lumMapResponse.Payload.LunMapResponseInlineRecords[0].Igroup.Name,
					"initiator group name does not match")
			} else {
				assert.Error(t, err, "get the LUN map list")
			}
			server.Close()
		})
	}
}

func mockLunMapReportingNode(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/api/storage/luns" {
		mockLunResponse(w, r)
	} else if r.URL.Path == "/api/protocols/san/lun-maps/fake-lunUUID/fakeUUID/reporting-nodes" {
		lunMapResp := models.LunMapReportingNodeResponse{
			LunMapReportingNodeResponseInlineRecords: []*models.LunMapReportingNode{
				{Name: new("fake-lunMap")},
			},
		}
		setHTTPResponseHeader(w, http.StatusOK)
		json.NewEncoder(w).Encode(lunMapResp)
	} else {
		mockIgroup(w, r)
	}
}

func mockLunMapReportingNodeFailure(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/api/storage/luns" {
		mockLunResponse(w, r)
	} else if r.URL.Path == "/api/protocols/san/lun-maps/fake-lunUUID/fakeUUID/reporting-nodes" {
		lunMapResp := models.LunMapReportingNodeResponse{
			LunMapReportingNodeResponseInlineRecords: []*models.LunMapReportingNode{
				{Name: new("fake-lunMap")},
			},
		}
		setHTTPResponseHeader(w, http.StatusInternalServerError)
		json.NewEncoder(w).Encode(lunMapResp)
	} else {
		mockIgroup(w, r)
	}
}

func mockIgroupInternalError(w http.ResponseWriter, r *http.Request) {
	igroupResponse := getIgroup()
	igroupResponse.IgroupResponseInlineRecords[0].UUID = nil
	setHTTPResponseHeader(w, http.StatusInternalServerError)
	json.NewEncoder(w).Encode(igroupResponse)
}

func mockLunMapReportingNodeIgroupFailure(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/api/storage/luns" {
		mockLunResponse(w, r)
	} else {
		mockIgroupInternalError(w, r)
	}
}

func mockLunMapReportingNodeIgroupUUIDNil(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/api/storage/luns" {
		mockLunResponse(w, r)
	} else {
		mockIgroupUUIDNil(w, r)
	}
}

func mockLunMapReportingNodeIgroupNumRecordsNil(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/api/storage/luns" {
		mockLunResponse(w, r)
	} else {
		mockIgroupNumRecordsNil(w, r)
	}
}

func TestOntapREST_GetLunMapReportingNodes(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockLunMapReportingNode, false},
		{"BackendReturnError", mockResourceNotFound, true},
		{"LunNumRecordsNilInResponse", mockLunResponseNumRecordsNil, true},
		{"UUIDNilInResponse", mockLunResponseUUIDNil, true},
		{"LunMapReportingNodeFailure", mockLunMapReportingNodeFailure, true},
		{"LunMapReportingNodeIgroupFailure", mockLunMapReportingNodeIgroupFailure, true},
		{"LunMapReportingNodeIgroupNumRecordsNil", mockLunMapReportingNodeIgroupNumRecordsNil, true},
		{"LunMapReportingNodeIgroupUUIDNil", mockLunMapReportingNodeIgroupUUIDNil, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			lumMapResponse, err := rs.LunMapGetReportingNodes(ctx, "fake-initiatorGroupName", "/dev/sda")
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not get the reporting node")
				assert.Equal(t, 1, len(lumMapResponse), "mapped lun count is not equal to one")
			} else {
				assert.Error(t, err, "get the reporting node")
			}
			server.Close()
		})
	}
}

func mockLunResponseSizeNil(w http.ResponseWriter, r *http.Request) {
	lunInfo := getLunInfo(new("lunAttr"))
	lunInfo.Space.Size = nil
	lunResponse := models.LunResponse{LunResponseInlineRecords: []*models.Lun{lunInfo}, NumRecords: new(int64(1))}

	setHTTPResponseHeader(w, http.StatusOK)
	json.NewEncoder(w).Encode(lunResponse)
}

func mockLunResponseSpaceNil(w http.ResponseWriter, r *http.Request) {
	lunInfo := getLunInfo(new("lunAttr"))
	lunInfo.Space = nil
	lunResponse := models.LunResponse{LunResponseInlineRecords: []*models.Lun{lunInfo}, NumRecords: new(int64(1))}

	setHTTPResponseHeader(w, http.StatusOK)
	json.NewEncoder(w).Encode(lunResponse)
}

func TestOntapREST_GetLunSize(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockLunResponse, false},
		{"BackendReturnError", mockResourceNotFound, true},
		{"NumRecordsNilInResponse", mockLunResponseNumRecordsNil, true},
		{"LunResponseSpaceNil", mockLunResponseSpaceNil, true},
		{"LunResponseSizeNil", mockLunResponseSizeNil, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			lunSize, err := rs.LunSize(ctx, "fake-lunName")
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not get the LUN size")
				assert.Equal(t, 2147483648, lunSize, "lun size does not match")
			} else {
				assert.Error(t, err, "get the LUN size")
			}
			server.Close()
		})
	}
}

func TestOntapREST_SetLunSize(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockLunResponse, false},
		{"BackendReturnError", mockResourceNotFound, true},
		{"NumRecordsNilInResponse", mockLunResponseNumRecordsNil, true},
		{"UUIDNilInResponse", mockLunResponseUUIDNil, true},
		{"SetLunSizeFailed", mockLunResponseFailure, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			lunSize, err := rs.LunSetSize(ctx, "fake-lunName", "3147483648")
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not update LUN size")
				assert.Equal(t, uint64(3147483648), lunSize, "lun size does not match")
			} else {
				assert.Error(t, err, "update the LUN size")
			}
			server.Close()
		})
	}
}

func TestOntapREST_SetLunSize_UsesJSONContentType(t *testing.T) {
	var patchContentType string

	handler := func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "PATCH" {
			patchContentType = r.Header.Get("Content-Type")
		}
		mockLunResponse(w, r)
	}

	server := httptest.NewServer(http.HandlerFunc(handler))
	defer server.Close()

	rs := newRestClient(server.Listener.Addr().String(), server.Client())
	assert.NotNil(t, rs)

	_, err := rs.LunSetSize(ctx, "fake-lunName", "3147483648")
	assert.NoError(t, err)
	assert.Contains(t, patchContentType, "application/json")
	assert.NotContains(t, strings.ToLower(patchContentType), "multipart/form-data")
}

func getNetworkIpInterface(hasNextLink bool) *models.IPInterfaceResponse {
	node := models.IPInterfaceInlineLocationInlineNode{
		Name: new("node1"),
	}

	var hrefLink *models.IPInterfaceResponseInlineLinks
	if hasNextLink {
		hrefLink = &models.IPInterfaceResponseInlineLinks{
			Next: &models.Href{Href: new("")},
		}
		hasNextLink = false
	}

	return &models.IPInterfaceResponse{
		IPInterfaceResponseInlineRecords: []*models.IPInterface{
			{
				Location: &models.IPInterfaceInlineLocation{Node: &node},
				IP:       &models.IPInfo{Address: new(models.IPAddress("1.1.1.1")), Family: new(models.IPAddressFamily("ipv4"))},
				State:    new("up"),
			},
		},
		Links: hrefLink,
	}
}

func mockNetworkIpInterfaceList(hasNextLink bool, w http.ResponseWriter, r *http.Request) {
	NwIpInterface := getNetworkIpInterface(hasNextLink)
	setHTTPResponseHeader(w, http.StatusOK)
	json.NewEncoder(w).Encode(NwIpInterface)
}

func mockNetworkIpInterfaceListInternalError(hasNextLink bool, w http.ResponseWriter, r *http.Request) {
	NwIpInterface := getNetworkIpInterface(hasNextLink)
	sc := http.StatusInternalServerError

	if hasNextLink {
		sc = http.StatusOK
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(sc)
	json.NewEncoder(w).Encode(NwIpInterface)
}

func mockNetworkIpInterfaceListNumRecordsNil(hasNextLink bool, w http.ResponseWriter, r *http.Request) {
	nwIpInterface := getNetworkIpInterface(hasNextLink)
	nwIpInterface.NumRecords = nil
	setHTTPResponseHeader(w, http.StatusOK)
	json.NewEncoder(w).Encode(nwIpInterface)
}

func TestOntapREST_NetworkIPInterfacesList(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(hasNextLink bool, w http.ResponseWriter, r *http.Request)
		isNegativeTest  bool
		isErrorExpected bool
	}{
		{"PositiveTest", mockNetworkIpInterfaceList, false, false},
		{"NumRecordsNilInResponse", mockNetworkIpInterfaceListNumRecordsNil, false, false},
		{"SecondGetRequestFail", mockNetworkIpInterfaceListInternalError, false, true},
		{"BackendReturnError", mockInternalServerError, false, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := getHttpServer(test.isNegativeTest, test.mockFunction)
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			networkIPInterfaces, err := rs.NetworkIPInterfacesList(ctx)
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not get ip interface list")
				assert.Equal(t, "node1",
					*networkIPInterfaces.Payload.IPInterfaceResponseInlineRecords[0].Location.Node.Name,
					"node name does not match")
			} else {
				assert.Error(t, err, "get the ip interface list")
			}
			server.Close()
		})
	}
}

func mockNetworkIpInterface(w http.ResponseWriter, r *http.Request) {
	NwIpInterface := getNetworkIpInterface(false)
	setHTTPResponseHeader(w, http.StatusOK)
	json.NewEncoder(w).Encode(NwIpInterface)
}

func TestOntapREST_NetworkInterfaceGetDataLIFs(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		protocol        string
		isErrorExpected bool
	}{
		{"ProtocolTCP", mockNetworkIpInterface, "tcp", false},
		{"ProtocolEmpty", mockNetworkIpInterface, "", true},
		{"BackendReturnError", mockResourceNotFound, "tcp", true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			dataLifs, err := rs.NetInterfaceGetDataLIFs(ctx, test.protocol)
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not get data lifs")
				assert.Equal(t, "1.1.1.1", dataLifs[0].Address, "data lifs does not match")
				assert.Equal(t, DataLIFStateUp, dataLifs[0].State, "data lif state does not match")
			} else {
				assert.Error(t, err, "get the data lifs")
			}
			server.Close()
		})
	}
}

func mockJobResponse(w http.ResponseWriter, r *http.Request) {
	jobLink := models.Job{UUID: new(strfmt.UUID("1234")), State: new(models.JobStateSuccess)}
	setHTTPResponseHeader(w, http.StatusOK)
	json.NewEncoder(w).Encode(jobLink)
}

func mockSvmPeerResponse(w http.ResponseWriter, r *http.Request) {
	svmPeerResponse := models.SvmPeerResponse{
		SvmPeerResponseInlineRecords: []*models.SvmPeer{
			{
				Peer: &models.SvmPeerInlinePeer{
					Svm: &models.SvmPeerInlinePeerInlineSvm{Name: new("svm1")},
				},
			},
		},
	}
	if r.URL.Path == "/api/cluster/jobs/1234" {
		mockJobResponse(w, r)
	} else {
		setHTTPResponseHeader(w, http.StatusOK)
		json.NewEncoder(w).Encode(svmPeerResponse)
	}
}

func TestOntapRest_GetPeeredVservers(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"GetPeerVserver_Success", mockSvmPeerResponse, false},
		{"GetPeerVserver_Fail", mockGetSVMError, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			svmPeerName, err := rs.GetPeeredVservers(ctx)
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not get peer vserver")
				assert.Equal(t, "svm1", svmPeerName[0])
			} else {
				assert.Error(t, err, "get the peer vserver")
			}
			server.Close()
		})
	}
}

func mockIsVserverInSVMDR(w http.ResponseWriter, r *http.Request) {
	snapMirrorRelationshipResponse := &models.SnapmirrorRelationshipResponse{
		SnapmirrorRelationshipResponseInlineRecords: []*models.SnapmirrorRelationship{
			{
				Destination: &models.SnapmirrorEndpoint{
					Path: new("svm0:"),
					Svm: &models.SnapmirrorEndpointInlineSvm{
						Name: new("svm0"),
					},
				},
				Source: &models.SnapmirrorSourceEndpoint{
					Path: new("svm1:"),
					Svm: &models.SnapmirrorSourceEndpointInlineSvm{
						Name: new("svm1"),
					},
				},
				UUID: new(strfmt.UUID("1")),
			},
			{
				Source: &models.
					SnapmirrorSourceEndpoint{Svm: &models.SnapmirrorSourceEndpointInlineSvm{}},
			},
			{
				Source: &models.
					SnapmirrorSourceEndpoint{Path: new("svm0:")},
			},
			{},
		},
	}

	setHTTPResponseHeader(w, http.StatusOK)
	json.NewEncoder(w).Encode(snapMirrorRelationshipResponse)
}

func TestOntapRest_IsVserverDRDestination(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"CheckVserverDestination_Success", mockIsVserverInSVMDR, false},
		{"CheckVserverDestination_Fail", mockGetSVMError, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			isVserverDRDestination, err := rs.IsVserverDRDestination(ctx)
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not verify svm on DR destination")
				assert.Equal(t, true, isVserverDRDestination)
			} else {
				assert.Error(t, err, "verified svm on DR destination")
			}
			server.Close()
		})
	}
}

func TestOntapRest_IsVserverDRSource(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"CheckVserverInSource_Success", mockIsVserverInSVMDR, false},
		{"CheckVserverInSource_Fail", mockGetSVMError, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			isVserverDRSource, err := rs.IsVserverDRSource(ctx)
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not verify svm on DR destination")
				assert.Equal(t, true, isVserverDRSource)
			} else {
				assert.Error(t, err, "verified svm on DR destination")
			}
			server.Close()
		})
	}
}

func TestOntapRest_IsVserverInSVMDR(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"IsInSVMDR_Success", mockIsVserverInSVMDR, false},
		{"IsInSVMDR_Fail", mockGetSVMError, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			isVserverInSVMDR := rs.IsVserverInSVMDR(ctx)
			if !test.isErrorExpected {
				assert.Equal(t, true, isVserverInSVMDR)
			} else {
				assert.Equal(t, false, isVserverInSVMDR)
			}
			server.Close()
		})
	}
}

func mockSVMListNumRecordsNil(hasNextLink bool, w http.ResponseWriter, r *http.Request) {
	svm := models.Svm{
		UUID:  new("1234"),
		Name:  new("svm0"),
		State: new("running"),
		SvmInlineAggregates: []*models.SvmInlineAggregatesInlineArrayItem{
			{Name: new("aggr1")},
		},
	}

	var hrefLink *models.SvmResponseInlineLinks
	if hasNextLink {
		hrefLink = &models.SvmResponseInlineLinks{
			Next: &models.Href{Href: new("/api/svm/svms")},
		}
	}

	svmResponse := models.SvmResponse{
		SvmResponseInlineRecords: []*models.Svm{&svm},
		Links:                    hrefLink,
	}
	setHTTPResponseHeader(w, http.StatusOK)
	json.NewEncoder(w).Encode(svmResponse)
}

func mockSvmPeerResponseNumRecordsNil(w http.ResponseWriter, r *http.Request) {
	svmPeerResponse := models.SvmPeerResponse{}

	setHTTPResponseHeader(w, http.StatusOK)
	json.NewEncoder(w).Encode(svmPeerResponse)
}

func TestOntapRest_IsVserverDRCapable(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		response        bool
		isErrorExpected bool
	}{
		{"IsVserverDRCapable_Success", mockSvmPeerResponse, true, false},
		{"NumberOfRecordsFieldNil", mockSvmPeerResponseNumRecordsNil, false, false},
		{"GettingErrorFromBackend", mockGetSVMError, false, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			isVserverDRCapable, err := rs.IsVserverDRCapable(ctx)
			if !test.isErrorExpected {
				assert.NoError(t, err, "vserver is not DR capable")
				assert.Equal(t, test.response, isVserverDRCapable)
			} else {
				assert.Error(t, err, "vserver is DR capable")
			}
			server.Close()
		})
	}
}

func mockRequestAccepted(w http.ResponseWriter, r *http.Request) {
	jobLink := models.JobLink{UUID: new(strfmt.UUID("1234"))}
	jobResponse := models.JobLinkResponse{Job: &jobLink}
	setHTTPResponseHeader(w, http.StatusAccepted)
	json.NewEncoder(w).Encode(jobResponse)
}

func mockSnapshotCreate(w http.ResponseWriter, r *http.Request) {
	if r.Method == "POST" {
		mockRequestAccepted(w, r)
	} else if r.URL.Path == "/api/cluster/jobs/1234" {
		mockJobResponse(w, r)
	}
}

func mockSnapshotResourceNotFound(w http.ResponseWriter, r *http.Request) {
	setHTTPResponseHeader(w, http.StatusNotFound)
	json.NewEncoder(w).Encode("")
}

func TestSnapshotCreateAndWait(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockSnapshotCreate, false},
		{"CreationFailedOnBackend", mockSnapshotResourceNotFound, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			err := rs.SnapshotCreateAndWait(ctx, "fakeUUID", "fakeSnapshot")
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not create the snapshot")
			} else {
				assert.Error(t, err, "snapshot created")
			}
			server.Close()
		})
	}
}

func getSnapshot() *models.Snapshot {
	snapshot := models.Snapshot{Name: new("fake-snapshot"), CreateTime: new(strfmt.NewDateTime()), UUID: new("fake-snapshotUUID")}
	return &snapshot
}

func mockSnapshot(hasNextLink bool, w http.ResponseWriter, r *http.Request) {
	var hrefLink *models.SnapshotResponseInlineLinks
	if hasNextLink {
		hrefLink = &models.SnapshotResponseInlineLinks{
			Next: &models.Href{Href: new("/api/storage/volume")},
		}
		hasNextLink = false
	}

	snapShot := getSnapshot()
	volumeResponse := models.SnapshotResponse{
		SnapshotResponseInlineRecords: []*models.Snapshot{snapShot},
		NumRecords:                    new(int64(1)),
		Links:                         hrefLink,
	}

	setHTTPResponseHeader(w, http.StatusOK)
	json.NewEncoder(w).Encode(volumeResponse)
}

func mockSnapshotNumRecordsNil(hasNextLink bool, w http.ResponseWriter, r *http.Request) {
	var hrefLink *models.SnapshotResponseInlineLinks
	if hasNextLink {
		hrefLink = &models.SnapshotResponseInlineLinks{
			Next: &models.Href{Href: new("/api/storage/volume")},
		}
		hasNextLink = false
	}

	snapShot := getSnapshot()
	volumeResponse := models.SnapshotResponse{
		SnapshotResponseInlineRecords: []*models.Snapshot{snapShot},
		Links:                         hrefLink,
	}

	setHTTPResponseHeader(w, http.StatusOK)
	json.NewEncoder(w).Encode(volumeResponse)
}

func mockSnapshotInternalError(hasNextLink bool, w http.ResponseWriter, r *http.Request) {
	var hrefLink *models.SnapshotResponseInlineLinks
	sc := http.StatusInternalServerError
	if hasNextLink {
		hrefLink = &models.SnapshotResponseInlineLinks{
			Next: &models.Href{Href: new("/api/storage/volume")},
		}
		sc = http.StatusOK
	}

	snapShot := getSnapshot()
	volumeResponse := models.SnapshotResponse{
		SnapshotResponseInlineRecords: []*models.Snapshot{snapShot},
		NumRecords:                    new(int64(1)),
		Links:                         hrefLink,
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(sc)
	json.NewEncoder(w).Encode(volumeResponse)
}

func TestOntapREST_ConsistencyGroupGet(t *testing.T) {
	cgName := "cg-snapshot-1234"
	cgRecord := &models.ConsistencyGroupResponseInlineRecordsInlineArrayItem{Name: new(cgName), UUID: new("cg-uuid")}

	tests := []struct {
		name            string
		response        models.ConsistencyGroupResponse
		isErrorExpected bool
	}{
		{
			name: "OneRecord",
			response: models.ConsistencyGroupResponse{
				NumRecords:                            new(int64(1)),
				ConsistencyGroupResponseInlineRecords: []*models.ConsistencyGroupResponseInlineRecordsInlineArrayItem{cgRecord},
			},
		},
		{
			name:            "NumRecordsZero",
			response:        models.ConsistencyGroupResponse{NumRecords: new(int64(0))},
			isErrorExpected: true,
		},
		{
			name:            "NumRecordsNil",
			response:        models.ConsistencyGroupResponse{},
			isErrorExpected: true,
		},
		{
			name: "NilRecord",
			response: models.ConsistencyGroupResponse{
				NumRecords:                            new(int64(1)),
				ConsistencyGroupResponseInlineRecords: []*models.ConsistencyGroupResponseInlineRecordsInlineArrayItem{nil},
			},
			isErrorExpected: true,
		},
		{
			name: "MultipleRecords",
			response: models.ConsistencyGroupResponse{
				NumRecords:                            new(int64(2)),
				ConsistencyGroupResponseInlineRecords: []*models.ConsistencyGroupResponseInlineRecordsInlineArrayItem{cgRecord, cgRecord},
			},
			isErrorExpected: true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				setHTTPResponseHeader(w, http.StatusOK)
				json.NewEncoder(w).Encode(test.response)
			}))
			defer server.Close()
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			require.NotNil(t, rs)

			cg, err := rs.ConsistencyGroupGet(ctx, cgName)
			if !test.isErrorExpected {
				require.NoError(t, err)
				assert.Equal(t, "cg-uuid", *cg.UUID)
				return
			}
			assert.Error(t, err)
			assert.Nil(t, cg)
		})
	}
}

func TestOntapREST_ConsistencyGroupNotFound(t *testing.T) {
	cgName := "cg-snapshot-1234"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("unexpected %s %s after an empty consistency group lookup", r.Method, r.URL.Path)
		}
		setHTTPResponseHeader(w, http.StatusOK)
		json.NewEncoder(w).Encode(models.ConsistencyGroupResponse{NumRecords: new(int64(0))})
	}))
	defer server.Close()
	rs := newRestClient(server.Listener.Addr().String(), server.Client())
	require.NotNil(t, rs)

	var err error
	assert.NotPanics(t, func() { err = rs.ConsistencyGroupSnapshotAndWait(ctx, cgName, "snapshot-1234") })
	assert.ErrorContains(t, err, "not found")

	err = rs.ConsistencyGroupDelete(ctx, cgName)
	assert.ErrorContains(t, err, "not found")
}

func TestOntapREST_SnapshotList(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(hasNextLink bool, w http.ResponseWriter, r *http.Request)
		isNegativeTest  bool
		isErrorExpected bool
	}{
		{"PositiveTest", mockSnapshot, false, false},
		{"ErrorInFetchingHrefLink", mockSnapshotInternalError, false, true},
		{"NumRecordsFieldInResponseIsNil", mockSnapshotNumRecordsNil, false, false},
		{"backendReturnError", mockInternalServerError, true, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := getHttpServer(test.isNegativeTest, test.mockFunction)
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			snapshot, err := rs.SnapshotList(ctx, "fakeUUID")
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not get the snapshot")
				assert.Equal(t, "fake-snapshot", *snapshot.Payload.SnapshotResponseInlineRecords[0].Name)
			} else {
				assert.Error(t, err, "get the snapshot")
			}
			server.Close()
		})
	}
}

func mockSnapshotList(w http.ResponseWriter, r *http.Request) {
	snapShot := getSnapshot()
	snapshotResponse := models.SnapshotResponse{
		SnapshotResponseInlineRecords: []*models.Snapshot{snapShot},
		NumRecords:                    new(int64(1)),
	}

	setHTTPResponseHeader(w, http.StatusOK)
	json.NewEncoder(w).Encode(snapshotResponse)
}

func TestOntapREST_SnapshotListByName(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockSnapshotList, false},
		{"backendReturnError", mockSnapshotResourceNotFound, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			snapshot, err := rs.SnapshotListByName(ctx, "fakeUUID", "fake-snapshot")
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not get the snapshot")
				assert.Equal(t, "fake-snapshot", *snapshot.Payload.SnapshotResponseInlineRecords[0].Name)
			} else {
				assert.Error(t, err, "get the snapshot")
			}
			server.Close()
		})
	}
}

func mockSnapshotGet(w http.ResponseWriter, r *http.Request) {
	snapShot := getSnapshot()

	setHTTPResponseHeader(w, http.StatusOK)
	json.NewEncoder(w).Encode(snapShot)
}

func mockGetVolumeResponseDeleteOK(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/api/cluster/jobs/1234" {
		mockJobResponse(w, r)
	} else {
		switch r.Method {
		case "DELETE":
			setHTTPResponseHeader(w, http.StatusOK)
			json.NewEncoder(w).Encode(map[string]interface{}{})
		default:
			volume := &models.Volume{
				UUID: new("fakeUUID"),
				Name: new("fakeName"),
			}
			volumeResponse := models.VolumeResponse{
				VolumeResponseInlineRecords: []*models.Volume{volume},
				NumRecords:                  new(int64(1)),
			}

			setHTTPResponseHeader(w, http.StatusOK)
			json.NewEncoder(w).Encode(volumeResponse)
		}
	}
}

func mockGetVolumeResponseAccepted(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/api/cluster/jobs/1234" {
		mockJobResponse(w, r)
	} else {
		switch r.Method {
		case "PATCH", "DELETE":
			mockRequestAccepted(w, r)
		default:
			volume := &models.Volume{
				UUID: new("fakeUUID"),
				Name: new("fakeName"),
			}
			volumeResponse := models.VolumeResponse{
				VolumeResponseInlineRecords: []*models.Volume{volume},
				NumRecords:                  new(int64(1)),
			}

			setHTTPResponseHeader(w, http.StatusOK)
			json.NewEncoder(w).Encode(volumeResponse)
		}
	}
}

func TestOntapREST_SnapshotGet(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockSnapshotGet, false},
		{"BackendReturnError", mockSnapshotResourceNotFound, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			snapshot, err := rs.SnapshotGet(ctx, "fakeUUID", "fake-snapshotUUID")
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not get the snapshot")
				assert.Equal(t, "fake-snapshot", *snapshot.Payload.Name)
			} else {
				assert.Error(t, err, "get the snapshot")
			}
			server.Close()
		})
	}
}

func mockSnapshotListInvalidNumRecords(w http.ResponseWriter, r *http.Request) {
	snapShot := getSnapshot()
	snapshotResponse := models.SnapshotResponse{
		SnapshotResponseInlineRecords: []*models.Snapshot{snapShot},
	}

	setHTTPResponseHeader(w, http.StatusOK)
	json.NewEncoder(w).Encode(snapshotResponse)
}

func TestOntapREST_SnapshotGetByName(t *testing.T) {
	tests := []struct {
		name          string
		mockFunction  func(w http.ResponseWriter, r *http.Request)
		isResponseNil bool
	}{
		{"PositiveTest", mockSnapshotList, false},
		{"BackendReturnError", mockSnapshotListInvalidNumRecords, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			snapshot, err := rs.SnapshotGetByName(ctx, "fakeUUID", "fake-snapshot")
			assert.NoError(t, err, "could not get the snapshot by name")
			if !test.isResponseNil {
				assert.Equal(t, "fake-snapshot", *snapshot.Name)
			}
			server.Close()
		})
	}
}

func TestOntapREST_SnapshotDelete(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockGetVolumeResponseAccepted, false},
		{"BackendReturnError", mockSnapshotResourceNotFound, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			snapshot, err := rs.SnapshotDelete(ctx, "fakeUUID", "fake-snapshot")
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not delete snapshot")
				assert.Equal(t, strfmt.UUID("1234"), *snapshot.Payload.Job.UUID)
			} else {
				assert.Error(t, err, "snapshot deleted")
			}
			server.Close()
		})
	}
}

func TestOntapREST_SnapshotRestoreVolume(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockGetVolumeResponseAccepted, false},
		{"BackendReturnError", mockSnapshotResourceNotFound, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			err := rs.SnapshotRestoreVolume(ctx, "fakeSnapshot", "fakeVolume")
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not restore snapshot")
			} else {
				assert.Error(t, err, "snapshot restored")
			}
			server.Close()
		})
	}
}

func TestOntapREST_SnapshotRestoreFlexgroup(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockGetVolumeResponseAccepted, false},
		{"BackendReturnError", mockSnapshotResourceNotFound, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			err := rs.SnapshotRestoreFlexgroup(ctx, "fakeSnapshot", "fakeVolume")
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not restore snapshot")
			} else {
				assert.Error(t, err, "snapshot restored")
			}
			server.Close()
		})
	}
}

func TestOntapREST_VolumeListAllBackedBySnapshot(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockGetVolumeResponseAccepted, false},
		{"BackendReturnError", mockResourceNotFound, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			_, err := rs.VolumeListAllBackedBySnapshot(ctx, "fakeVolume", "fakeSnapshot")
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not get volume backend by snapshot")
			} else {
				assert.Error(t, err, "get the volume backend by snapshot")
			}
			server.Close()
		})
	}
}

func TestOntapREST_VolumeCloneCreate(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockRequestAccepted, false},
		{"BackendReturnError", mockResourceNotFound, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			volume, err := rs.VolumeCloneCreate(ctx, "fakeClone", "fakeVolume", "fakeSnapshot")
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not create clone of a volume")
				assert.Equal(t, strfmt.UUID("1234"), *volume.Payload.Job.UUID)
			} else {
				assert.Error(t, err, "clone created")
			}
			server.Close()
		})
	}
}

func mockRequestAcceptedJobFailed(w http.ResponseWriter, r *http.Request) {
	jobResponse := models.JobLinkResponse{}
	setHTTPResponseHeader(w, http.StatusAccepted)
	json.NewEncoder(w).Encode(jobResponse)
}

func TestOntapREST_VolumeCloneCreateAsync(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockRequestAcceptedJobFailed, true},
		{"BackendReturnError", mockResourceNotFound, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			err := rs.VolumeCloneCreateAsync(ctx, "fakeClone", "fakeVolume", "fakeSnapshot")
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not create clone of a volume")
			} else {
				assert.Error(t, err, "clone created")
			}
			server.Close()
		})
	}
}

func mockJobResponseStateNil(w http.ResponseWriter, r *http.Request) {
	jobLink := models.Job{UUID: new(strfmt.UUID("1234"))}
	setHTTPResponseHeader(w, http.StatusOK)
	json.NewEncoder(w).Encode(jobLink)
}

func mockJobResponseInternalError(w http.ResponseWriter, r *http.Request) {
	jobLink := models.Job{UUID: new(strfmt.UUID("1234"))}
	setHTTPResponseHeader(w, http.StatusInternalServerError)
	json.NewEncoder(w).Encode(jobLink)
}

func mockJobResponseJobStateFailure(w http.ResponseWriter, r *http.Request) {
	jobLink := models.Job{UUID: new(strfmt.UUID("1234")), State: new(models.JobStateFailure)}
	setHTTPResponseHeader(w, http.StatusOK)
	json.NewEncoder(w).Encode(jobLink)
}

func mockJobResponseJobStatePaused(w http.ResponseWriter, r *http.Request) {
	jobLink := models.Job{UUID: new(strfmt.UUID("1234")), State: new(models.JobStatePaused)}
	setHTTPResponseHeader(w, http.StatusOK)
	json.NewEncoder(w).Encode(jobLink)
}

func mockJobResponseJobStateRunning(w http.ResponseWriter, r *http.Request) {
	jobLink := models.Job{UUID: new(strfmt.UUID("1234")), State: new(models.JobStateRunning)}
	setHTTPResponseHeader(w, http.StatusOK)
	json.NewEncoder(w).Encode(jobLink)
}

func mockJobResponseJobStateQueued(w http.ResponseWriter, r *http.Request) {
	jobLink := models.Job{UUID: new(strfmt.UUID("1234")), State: new(models.JobStateQueued)}
	setHTTPResponseHeader(w, http.StatusOK)
	json.NewEncoder(w).Encode(jobLink)
}

func mockJobResponseInvalidState(w http.ResponseWriter, r *http.Request) {
	jobLink := models.Job{UUID: new(strfmt.UUID("1234")), State: new("InvalidState")}
	sc := http.StatusOK
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(sc)
	json.NewEncoder(w).Encode(jobLink)
}

func TestOntapREST_IsJobFinished(t *testing.T) {
	payload1 := &models.JobLinkResponse{}
	payload2 := &models.JobLinkResponse{Job: &models.JobLink{}}

	jobLink := models.JobLink{UUID: new(strfmt.UUID("1234"))}
	jobResponse := models.JobLinkResponse{Job: &jobLink}

	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		payload         *models.JobLinkResponse
		isErrorExpected bool
		response        bool
	}{
		{"ResponsePayloadNil", mockJobResponse, nil, true, false},
		{"ResponsePayloadEmpty", mockJobResponse, payload1, true, false},
		{"ResponsePayloadJobLinkEmpty", mockJobResponse, payload2, true, false},
		{"ResponseStatusNil", mockJobResponseStateNil, &jobResponse, true, false},
		{"PositiveTest", mockJobResponse, &jobResponse, false, true},
		{"ResponseStatusFailure", mockJobResponseJobStateFailure, &jobResponse, false, true},
		{"ResponseStatusQueued", mockJobResponseJobStateQueued, &jobResponse, false, false},
		{"ResponseStatusPaused", mockJobResponseJobStatePaused, &jobResponse, false, false},
		{"ResponseStatusRunning", mockJobResponseJobStateRunning, &jobResponse, false, false},
		{"ResponseStatusInternalError", mockJobResponseInternalError, &jobResponse, true, false},
		{"ResponseStatusInvalidState", mockJobResponseInvalidState, &jobResponse, true, false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			isJobFinish, err := rs.IsJobFinished(ctx, test.payload)
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not get job status")
				assert.Equal(t, test.response, isJobFinish)
			} else {
				assert.Error(t, err, "get the job status")
			}
			server.Close()
		})
	}
}

func TestOntapREST_PollJobStatus(t *testing.T) {
	payload1 := &models.JobLinkResponse{}
	payload2 := &models.JobLinkResponse{Job: &models.JobLink{}}

	jobLink := models.JobLink{UUID: new(strfmt.UUID("1234"))}
	jobResponse := models.JobLinkResponse{Job: &jobLink}

	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		payload         *models.JobLinkResponse
		isErrorExpected bool
	}{
		{"PositiveTest", mockJobResponse, &jobResponse, false},
		{"PayloadEmpty", mockJobResponse, payload1, true},
		{"JobObjectEmptyInPayload", mockJobResponse, payload2, true},
		{"JabResponseFailure", mockJobResponseJobStateFailure, &jobResponse, true},
		{"FinalLookupFailed", mockJobSequence(mockJobResponse, mockJobResponseInternalError), &jobResponse, true},
		{"FinalStateNil", mockJobSequence(mockJobResponse, mockJobResponseStateNil), &jobResponse, true},
		{"FinalStateUnexpected", mockJobSequence(mockJobResponse, mockJobResponseInvalidState), &jobResponse, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			err := rs.PollJobStatus(ctx, test.payload)
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not get job status")
			} else {
				assert.Error(t, err, "get the job status")
			}
			server.Close()
		})
	}
}

func TestOntapREST_PollJobStatus_ContextCanceled(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(mockJobResponseJobStateRunning))
	defer server.Close()

	rs := newRestClient(server.Listener.Addr().String(), server.Client())
	jobLink := models.JobLink{UUID: new(strfmt.UUID("1234"))}
	jobResponse := models.JobLinkResponse{Job: &jobLink}
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	err := rs.PollJobStatus(canceledCtx, &jobResponse)

	assert.ErrorIs(t, err, context.Canceled)
}

func mockAggregateListResponse(hasNextLink bool, w http.ResponseWriter, r *http.Request) {
	aggrResponse := getAggregateResponse(hasNextLink)
	setHTTPResponseHeader(w, http.StatusOK)
	json.NewEncoder(w).Encode(aggrResponse)
}

func mockAggregateListResponseInternalError(hasNextLink bool, w http.ResponseWriter, r *http.Request) {
	aggrResponse := getAggregateResponse(hasNextLink)
	sc := http.StatusInternalServerError
	if hasNextLink {
		sc = http.StatusOK
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(sc)
	json.NewEncoder(w).Encode(aggrResponse)
}

func getAggregateResponse(hasNextLink bool) *models.AggregateResponse {
	aggrSpace := models.AggregateInlineSpace{
		BlockStorage: &models.AggregateInlineSpaceInlineBlockStorage{
			Size: new(int64(3221225472)),
			Used: new(int64(2147483648)),
		},
	}
	aggregate := models.Aggregate{
		Name: new("aggr1"),
		BlockStorage: &models.AggregateInlineBlockStorage{
			Primary: &models.AggregateInlineBlockStorageInlinePrimary{DiskType: new("fc")},
		},
		Space: &aggrSpace,
	}
	var hrefLink *models.AggregateResponseInlineLinks
	if hasNextLink {
		hrefLink = &models.AggregateResponseInlineLinks{
			Next: &models.Href{Href: new("")},
		}
		hasNextLink = false
	}

	return &models.AggregateResponse{
		AggregateResponseInlineRecords: []*models.Aggregate{&aggregate},
		NumRecords:                     new(int64(1)),
		Links:                          hrefLink,
	}
}

func mockAggregateListResponseNumRecordsNil(hasNextLink bool, w http.ResponseWriter, r *http.Request) {
	aggrResponse := getAggregateResponse(hasNextLink)
	aggrResponse.NumRecords = nil
	setHTTPResponseHeader(w, http.StatusOK)
	json.NewEncoder(w).Encode(aggrResponse)
}

func TestOntapREST_AggregateList(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(hasNextLink bool, w http.ResponseWriter, r *http.Request)
		isNegativeTest  bool
		isErrorExpected bool
	}{
		{"PositiveTest", mockAggregateListResponse, false, false},
		{"NumOfRecordsFieldIsNil", mockAggregateListResponseNumRecordsNil, false, false},
		{"BackendReturnErrorForSecondHrefLink", mockAggregateListResponseInternalError, false, true},
		{"BackendReturnError", mockInternalServerError, true, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := getHttpServer(test.isNegativeTest, test.mockFunction)
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			aggrList, err := rs.AggregateList(ctx, "aggr1", []string{""})

			if !test.isErrorExpected {
				assert.NoError(t, err, "could not get the aggregate list")
				assert.Equal(t, "aggr1", *aggrList.Payload.AggregateResponseInlineRecords[0].Name)
			} else {
				assert.Error(t, err, "get the svm")
			}
			server.Close()
		})
	}
}

func mockSVMList(hasNextLink bool, w http.ResponseWriter, r *http.Request) {
	newSvm := models.Svm{
		UUID:  new("1234"),
		Name:  new("svm0"),
		State: new("running"),
		SvmInlineAggregates: []*models.SvmInlineAggregatesInlineArrayItem{
			{Name: new("aggr1")},
		},
	}

	var hrefLink *models.SvmResponseInlineLinks
	if hasNextLink {
		hrefLink = &models.SvmResponseInlineLinks{
			Next: &models.Href{Href: new("/api/svm/svms")},
		}
	}

	svmResponse := models.SvmResponse{
		SvmResponseInlineRecords: []*models.Svm{&newSvm},
		NumRecords:               new(int64(1)),
		Links:                    hrefLink,
	}
	setHTTPResponseHeader(w, http.StatusOK)
	json.NewEncoder(w).Encode(svmResponse)
}

func mockSVMListInternalError(hasNextLink bool, w http.ResponseWriter, r *http.Request) {
	newsvm := models.Svm{
		UUID:  new("1234"),
		Name:  new("svm0"),
		State: new("running"),
		SvmInlineAggregates: []*models.SvmInlineAggregatesInlineArrayItem{
			{Name: new("aggr1")},
		},
	}

	var hrefLink *models.SvmResponseInlineLinks
	sc := http.StatusInternalServerError
	if hasNextLink {
		hrefLink = &models.SvmResponseInlineLinks{
			Next: &models.Href{Href: new("/api/svm/svms")},
		}
		sc = http.StatusOK
	}

	svmResponse := models.SvmResponse{
		SvmResponseInlineRecords: []*models.Svm{&newsvm},
		NumRecords:               new(int64(1)),
		Links:                    hrefLink,
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(sc)
	json.NewEncoder(w).Encode(svmResponse)
}

func TestOntapREST_SvmList(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(hasNextLink bool, w http.ResponseWriter, r *http.Request)
		isNegativeTest  bool
		isErrorExpected bool
	}{
		{"PositiveTest", mockSVMList, false, false},
		{"NumOfRecordsFieldIsNil", mockSVMListNumRecordsNil, false, false},
		{"BackendReturnErrorForSecondHrefLink", mockSVMListInternalError, false, true},
		{"BackendReturnError", mockInternalServerError, true, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := getHttpServer(test.isNegativeTest, test.mockFunction)
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			svmres, err := rs.SvmList(ctx, "svm0")
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not get svm")
				assert.Equal(t, "svm0", *svmres.Payload.SvmResponseInlineRecords[0].Name)
			} else {
				assert.Error(t, err, "get the svm")
			}
			server.Close()
		})
	}
}

func TestOntapREST_SvmGetByName(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockSVM, false},
		{"BackendReturnError", mockGetSVMError, true},
		{"NumOfRecordsFieldIsNil", mockSVMNumRecordsNil, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			svmname, err := rs.SvmGetByName(ctx, "svm0")
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not get svm by name")
				assert.Equal(t, "svm0", *svmname.Name)
			} else {
				assert.Error(t, err, "get the svm by name")
			}
			server.Close()
		})
	}
}

func mockSVMSvmStateNil(w http.ResponseWriter, r *http.Request) {
	newsvm := models.Svm{
		UUID: new("1234"),
		Name: new("svm0"),
		SvmInlineAggregates: []*models.SvmInlineAggregatesInlineArrayItem{
			{Name: new("aggr1")},
		},
	}

	setHTTPResponseHeader(w, http.StatusOK)
	json.NewEncoder(w).Encode(newsvm)
}

func TestOntapREST_GetSVMState(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockSVM, false},
		{"NumOfRecordsFieldIsNil", mockSVMNumRecordsNil, true},
		{"SvmUUIDFieldIsNil", mockSVMUUIDNil, true},
		{"SvmStateFieldIsNil", mockSVMSvmStateNil, true},
		{"BackendReturnError", mockGetSVMError, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			svmState, err := rs.GetSVMState(ctx)
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not get svm state")
				assert.Equal(t, "running", svmState)
			} else {
				assert.Error(t, err, "get the svm state")
			}
			server.Close()
		})
	}
}

func TestOntapREST_SVMGetAggregateNames(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockSVM, false},
		{"BackendReturnError", mockGetSVMError, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			aggr, err := rs.SVMGetAggregateNames(ctx)
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not get the system aggregates name")
				assert.Equal(t, "aggr1", aggr[0])
			} else {
				assert.Error(t, err, "get the system aggregates name")
			}
			server.Close()
		})
	}
}

func mockNodeListResponse(hasNextLink bool, w http.ResponseWriter, r *http.Request) {
	var hrefLink *models.NodeResponseInlineLinks
	if hasNextLink {
		hrefLink = &models.NodeResponseInlineLinks{
			Next: &models.Href{Href: new("/api/cluster/nodes")},
		}
	}

	nodeResponse := models.NodeResponse{
		NodeResponseInlineRecords: []*models.NodeResponseInlineRecordsInlineArrayItem{
			{SerialNumber: new("4048820-60-9")},
		},
		NumRecords: new(int64(1)),
		Links:      hrefLink,
	}
	setHTTPResponseHeader(w, http.StatusOK)
	json.NewEncoder(w).Encode(nodeResponse)
}

func mockNodeListResponseInternalError(hasNextLink bool, w http.ResponseWriter, r *http.Request) {
	var hrefLink *models.NodeResponseInlineLinks
	sc := http.StatusInternalServerError
	if hasNextLink {
		hrefLink = &models.NodeResponseInlineLinks{
			Next: &models.Href{Href: new("/api/cluster/nodes")},
		}
		sc = http.StatusOK
	}
	nodeResponse := models.NodeResponse{
		NodeResponseInlineRecords: []*models.NodeResponseInlineRecordsInlineArrayItem{
			{SerialNumber: new("4048820-60-9")},
		},
		NumRecords: new(int64(1)),
		Links:      hrefLink,
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(sc)
	json.NewEncoder(w).Encode(nodeResponse)
}

func mockNodeListResponseNumRecordsNil(hasNextLink bool, w http.ResponseWriter, r *http.Request) {
	var hrefLink *models.NodeResponseInlineLinks
	if hasNextLink {
		hrefLink = &models.NodeResponseInlineLinks{
			Next: &models.Href{Href: new("/api/cluster/nodes")},
		}
		hasNextLink = false
	}
	nodeResponse := models.NodeResponse{
		NodeResponseInlineRecords: []*models.NodeResponseInlineRecordsInlineArrayItem{
			{SerialNumber: new("4048820-60-9")},
		},
		Links: hrefLink,
	}
	setHTTPResponseHeader(w, http.StatusOK)
	json.NewEncoder(w).Encode(nodeResponse)
}

func TestOntapREST_NodeList(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(hasNextLink bool, w http.ResponseWriter, r *http.Request)
		isNegativeTest  bool
		isErrorExpected bool
	}{
		{"PositiveTest", mockNodeListResponse, false, false},
		{"ResponseNumOfRecordsFieldIsNil", mockNodeListResponseNumRecordsNil, false, false},
		{"BackendReturnErrorForSecondHrefLink", mockNodeListResponseInternalError, false, true},
		{"BackendReturnError", mockInternalServerError, true, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := getHttpServer(test.isNegativeTest, test.mockFunction)
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			nodeResponses, err := rs.NodeList(ctx, "node1")
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not get the node serial number")
				assert.Equal(t, "4048820-60-9", *nodeResponses.Payload.NodeResponseInlineRecords[0].SerialNumber)
			} else {
				assert.Error(t, err, "get the node serial number")
			}
			server.Close()
		})
	}
}

func mockNodeResponse(w http.ResponseWriter, r *http.Request) {
	nodeResponse := models.NodeResponse{
		NodeResponseInlineRecords: []*models.NodeResponseInlineRecordsInlineArrayItem{
			{SerialNumber: new("4048820-60-9")},
		},
		NumRecords: new(int64(1)),
	}
	setHTTPResponseHeader(w, http.StatusOK)
	json.NewEncoder(w).Encode(nodeResponse)
}

func mockNodeResponseSerialNumberNil(w http.ResponseWriter, r *http.Request) {
	nodeResponse := models.NodeResponse{
		NodeResponseInlineRecords: []*models.NodeResponseInlineRecordsInlineArrayItem{
			{},
		},
		NumRecords: new(int64(1)),
	}
	setHTTPResponseHeader(w, http.StatusOK)
	json.NewEncoder(w).Encode(nodeResponse)
}

func mockNodeResponseNumRecordsNil(w http.ResponseWriter, r *http.Request) {
	nodeResponse := models.NodeResponse{
		NodeResponseInlineRecords: []*models.NodeResponseInlineRecordsInlineArrayItem{
			{SerialNumber: new("4048820-60-9")},
		},
	}
	setHTTPResponseHeader(w, http.StatusOK)
	json.NewEncoder(w).Encode(nodeResponse)
}

func mockNodeResponseNumRecordsZero(w http.ResponseWriter, r *http.Request) {
	nodeResponse := models.NodeResponse{
		NodeResponseInlineRecords: []*models.NodeResponseInlineRecordsInlineArrayItem{
			{SerialNumber: new("4048820-60-9")},
		},
		NumRecords: new(int64(0)),
	}
	setHTTPResponseHeader(w, http.StatusOK)
	json.NewEncoder(w).Encode(nodeResponse)
}

func TestOntapREST_GetNodeSerialNumbers(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockNodeResponse, false},
		{"BackendReturnError", mockResourceNotFound, true},
		{"ResponseNumOfRecordsFieldIsNil", mockNodeResponseNumRecordsNil, true},
		{"ResponseNumOfRecordsZero", mockNodeResponseNumRecordsZero, true},
		{"ResponseSerialNumberFieldNil", mockNodeResponseSerialNumberNil, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			serialNumber, err := rs.NodeListSerialNumbers(ctx)
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not the node serial number")
				assert.Equal(t, "4048820-60-9", serialNumber[0])
			} else {
				assert.Error(t, err, "get the node serial number")
			}
			server.Close()
		})
	}
}

func TestOntapREST_EmsAutosupportLog(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockNodeResponse, false},
		{"BackendReturnError", mockResourceNotFound, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			err := rs.EmsAutosupportLog(ctx, "", true, "", "", "", 0, "", 0)
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not generate a log message")
			} else {
				assert.Error(t, err, "log message generated")
			}
			server.Close()
		})
	}
}

func TestOntapREST_TieringPolicy(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(mockResourceNotFound))
	rs := newRestClient(server.Listener.Addr().String(), server.Client())
	assert.NotNil(t, rs)
	tieringPolicy := rs.TieringPolicyValue(ctx)
	assert.Equal(t, "none", tieringPolicy)
	server.Close()
}

func TestOntapREST_TieringPolicy_Disaggregated_916(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(mockResourceNotFound))
	rs := newRestClient(server.Listener.Addr().String(), server.Client())
	rs.disaggregated = true
	rs.OntapVersion = "9.16.1"
	assert.NotNil(t, rs)
	tieringPolicy := rs.TieringPolicyValue(ctx)
	assert.Equal(t, "none", tieringPolicy)
	server.Close()
}

func TestOntapREST_TieringPolicy_Disaggregated_917(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(mockResourceNotFound))
	rs := newRestClient(server.Listener.Addr().String(), server.Client())
	rs.disaggregated = true
	rs.OntapVersion = "9.17.0"
	assert.NotNil(t, rs)
	tieringPolicy := rs.TieringPolicyValue(ctx)
	assert.Equal(t, "", tieringPolicy)
	server.Close()
}

func TestOntapREST_TieringPolicy_InvalidVersion(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(mockResourceNotFound))
	rs := newRestClient(server.Listener.Addr().String(), server.Client())
	rs.OntapVersion = "invalid"
	assert.NotNil(t, rs)
	tieringPolicy := rs.TieringPolicyValue(ctx)
	assert.Equal(t, "none", tieringPolicy)
	server.Close()
}

func mockNvmeNamespaceListResponse(hasNextLink bool, w http.ResponseWriter, r *http.Request) {
	var hrefLink *models.NvmeNamespaceResponseInlineLinks
	if hasNextLink {
		hrefLink = &models.NvmeNamespaceResponseInlineLinks{
			Next: &models.Href{Href: new("/api/storage/qtrees")},
		}
		hasNextLink = false
	}

	nvmeNamespaceResponse := models.NvmeNamespaceResponse{
		NvmeNamespaceResponseInlineRecords: []*models.NvmeNamespace{
			{
				Name:  new("namespace1"),
				UUID:  new("1cd8a442-86d1-11e0-ae1c-123478563412"),
				Space: &models.NvmeNamespaceInlineSpace{Size: new(int64(1073741824))},
			},
		},
		NumRecords: new(int64(1)),
		Links:      hrefLink,
	}

	setHTTPResponseHeader(w, http.StatusOK)
	json.NewEncoder(w).Encode(nvmeNamespaceResponse)
}

func mockNvmeNamespaceListResponseInternalError(hasNextLink bool, w http.ResponseWriter, r *http.Request) {
	var hrefLink *models.NvmeNamespaceResponseInlineLinks
	sc := http.StatusInternalServerError
	if hasNextLink {
		hrefLink = &models.NvmeNamespaceResponseInlineLinks{
			Next: &models.Href{Href: new("/api/storage/qtrees")},
		}
		sc = http.StatusOK
	}

	nvmeNamespaceResponse := models.NvmeNamespaceResponse{
		NvmeNamespaceResponseInlineRecords: []*models.NvmeNamespace{
			{
				Name:  new("namespace1"),
				UUID:  new("1cd8a442-86d1-11e0-ae1c-123478563412"),
				Space: &models.NvmeNamespaceInlineSpace{Size: new(int64(1073741824))},
			},
		},
		NumRecords: new(int64(1)),
		Links:      hrefLink,
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(sc)
	json.NewEncoder(w).Encode(nvmeNamespaceResponse)
}

func mockNvmeNamespaceListResponseNumRecordsNil(hasNextLink bool, w http.ResponseWriter, r *http.Request) {
	var hrefLink *models.NvmeNamespaceResponseInlineLinks
	if hasNextLink {
		hrefLink = &models.NvmeNamespaceResponseInlineLinks{
			Next: &models.Href{Href: new("/api/storage/qtrees")},
		}
	}

	nvmeNamespaceResponse := models.NvmeNamespaceResponse{
		NvmeNamespaceResponseInlineRecords: []*models.NvmeNamespace{
			{
				Name:  new("namespace1"),
				UUID:  new("1cd8a442-86d1-11e0-ae1c-123478563412"),
				Space: &models.NvmeNamespaceInlineSpace{Size: new(int64(1073741824))},
			},
		},
		Links: hrefLink,
	}

	setHTTPResponseHeader(w, http.StatusOK)
	json.NewEncoder(w).Encode(nvmeNamespaceResponse)
}

func mockNvmeSubsystemListResponse(hasNextLink bool, w http.ResponseWriter, r *http.Request) {
	var hrefLink *models.NvmeSubsystemResponseInlineLinks
	if hasNextLink {
		hrefLink = &models.NvmeSubsystemResponseInlineLinks{
			Next: &models.Href{Href: new("/api/fake")},
		}
		hasNextLink = false
	}

	nvmeSubsystemResponse := models.NvmeSubsystemResponse{
		NvmeSubsystemResponseInlineRecords: []*models.NvmeSubsystem{
			{
				Name: new("subsystemName"),
			},
		},
		NumRecords: new(int64(1)),
		Links:      hrefLink,
	}

	setHTTPResponseHeader(w, http.StatusOK)
	json.NewEncoder(w).Encode(nvmeSubsystemResponse)
}

func mockNvmeSubsystemListResponseInternalError(hasNextLink bool, w http.ResponseWriter, r *http.Request) {
	var hrefLink *models.NvmeSubsystemResponseInlineLinks
	sc := http.StatusInternalServerError
	if hasNextLink {
		hrefLink = &models.NvmeSubsystemResponseInlineLinks{
			Next: &models.Href{Href: new("/api/fake")},
		}
		sc = http.StatusOK
	}

	nvmeSubsystemResponse := models.NvmeSubsystemResponse{
		NvmeSubsystemResponseInlineRecords: []*models.NvmeSubsystem{
			{
				Name: new("subsystemName"),
			},
		},
		NumRecords: new(int64(1)),
		Links:      hrefLink,
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(sc)
	json.NewEncoder(w).Encode(nvmeSubsystemResponse)
}

func mockNvmeNamespaceResponse(w http.ResponseWriter, r *http.Request) {
	nvmeNamespaceResponse := models.NvmeNamespaceResponse{
		NvmeNamespaceResponseInlineRecords: []*models.NvmeNamespace{
			{
				Name:  new("namespace1"),
				UUID:  new("1cd8a442-86d1-11e0-ae1c-123478563412"),
				Space: &models.NvmeNamespaceInlineSpace{Size: new(int64(1073741824))},
			},
		},
		NumRecords: new(int64(1)),
	}

	switch r.Method {
	case "POST":
		setHTTPResponseHeader(w, http.StatusCreated)
		json.NewEncoder(w).Encode(nvmeNamespaceResponse)
	case "DELETE":
		setHTTPResponseHeader(w, http.StatusOK)
	default:
		setHTTPResponseHeader(w, http.StatusOK)
		json.NewEncoder(w).Encode(nvmeNamespaceResponse)
	}
}

func mockNvmeNamespaceResponseNumRecordsNil(w http.ResponseWriter, r *http.Request) {
	nvmeNamespaceResponse := models.NvmeNamespaceResponse{
		NvmeNamespaceResponseInlineRecords: []*models.NvmeNamespace{
			{
				Name:  new("namespace1"),
				UUID:  new("1cd8a442-86d1-11e0-ae1c-123478563412"),
				Space: &models.NvmeNamespaceInlineSpace{Size: new(int64(1073741824))},
			},
		},
	}

	switch r.Method {
	case "POST":
		setHTTPResponseHeader(w, http.StatusCreated)
		json.NewEncoder(w).Encode(nvmeNamespaceResponse)
	default:
		setHTTPResponseHeader(w, http.StatusOK)
		json.NewEncoder(w).Encode(nvmeNamespaceResponse)
	}
}

func mockNvmeNamespaceResponseNil(w http.ResponseWriter, r *http.Request) {
	nvmeNamespaceResponse := models.NvmeNamespaceResponse{
		NvmeNamespaceResponseInlineRecords: []*models.NvmeNamespace{
			nil,
		},
		NumRecords: new(int64(1)),
	}

	setHTTPResponseHeader(w, http.StatusOK)
	json.NewEncoder(w).Encode(nvmeNamespaceResponse)
}

func mockNvmeSubsystemMapResponse(w http.ResponseWriter, r *http.Request) {
	numRecords := int64(1)

	nvmeSubsystemMapResponse := models.NvmeSubsystemMapResponse{
		NvmeSubsystemMapResponseInlineRecords: []*models.NvmeSubsystemMap{
			{
				Namespace: &models.NvmeSubsystemMapInlineNamespace{
					UUID: new("1cd8a442-86d1-11e0-ae1c-123478563412"),
				},
			},
		},
		NumRecords: &numRecords,
	}

	nvmeSubsystemResponse := models.NvmeSubsystemResponse{
		NvmeSubsystemResponseInlineRecords: []*models.NvmeSubsystem{
			{
				Name: new("subsystemName"),
			},
		},
		NumRecords: &numRecords,
	}

	nvmeSubsystemHostResponse := models.NvmeSubsystemHostResponse{
		NvmeSubsystemHostResponseInlineRecords: []*models.NvmeSubsystemHost{
			{
				Subsystem: &models.NvmeSubsystemHostInlineSubsystem{
					Name: new("nvmeSubsystemName"),
				},
			},
		},
	}

	switch r.Method {
	case "POST":
		switch r.URL.Path {
		case "/api/protocols/nvme/subsystems":
			setHTTPResponseHeader(w, http.StatusCreated)
			json.NewEncoder(w).Encode(nvmeSubsystemResponse)
		case "/api/protocols/nvme/subsystems/subsystemName/hosts":
			setHTTPResponseHeader(w, http.StatusCreated)
			json.NewEncoder(w).Encode(nvmeSubsystemHostResponse)
		default:
			setHTTPResponseHeader(w, http.StatusCreated)
			json.NewEncoder(w).Encode(nvmeSubsystemMapResponse)
		}
	case "DELETE":
		setHTTPResponseHeader(w, http.StatusOK)
		json.NewEncoder(w).Encode(nil)
	case "GET":
		switch r.URL.Path {
		case "/api/protocols/nvme/subsystems/subsystemName/hosts":
			setHTTPResponseHeader(w, http.StatusOK)
			json.NewEncoder(w).Encode(nvmeSubsystemHostResponse)
		case "/api/protocols/nvme/subsystem-maps":
			setHTTPResponseHeader(w, http.StatusOK)
			json.NewEncoder(w).Encode(nvmeSubsystemMapResponse)
		default:
			setHTTPResponseHeader(w, http.StatusOK)
			json.NewEncoder(w).Encode(nvmeSubsystemResponse)
		}
	}
}

func mockNvmeResourceNotFound(w http.ResponseWriter, r *http.Request) {
	setHTTPResponseHeader(w, http.StatusNotFound)
	json.NewEncoder(w).Encode("")
}

func TestOntapRestNVMeNamespaceCreate(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockNvmeNamespaceResponse, false},
		{"NumRecordsNilInResponse", mockNvmeNamespaceResponseNumRecordsNil, true},
		{"BackendReturnError", mockNvmeResourceNotFound, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			ns := NVMeNamespace{
				Name:      "namespace1",
				UUID:      "1cd8a442-86d1-11e0-ae1c-123478563412",
				OsType:    "linux",
				Size:      "99999",
				BlockSize: 4096,
				State:     "online",
			}
			err := rs.NVMeNamespaceCreate(ctx, ns)
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not create the NVMe namespace")
			} else {
				assert.Error(t, err, "NVMe namespace list created")
			}
			server.Close()
		})
	}
}

func TestOntapRestNVMeNamespaceSetSize(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockNvmeNamespaceResponse, false},
		{"BackendReturnError", mockNvmeResourceNotFound, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			ns := NVMeNamespace{
				Name:      "namespace1",
				UUID:      "1cd8a442-86d1-11e0-ae1c-123478563412",
				OsType:    "linux",
				Size:      "99999",
				BlockSize: 4096,
				State:     "online",
			}
			err := rs.NVMeNamespaceSetSize(ctx, ns.UUID, int64(100000000))
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not get the NVMe namespace size")
			} else {
				assert.Error(t, err, "get the NVMe namespace size")
			}
			server.Close()
		})
	}
}

func TestOntapRest_NVMeNamespaceList(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(hasNextLink bool, w http.ResponseWriter, r *http.Request)
		isNegativeTest  bool
		isErrorExpected bool
	}{
		{"PositiveTest", mockNvmeNamespaceListResponse, false, false},
		{"ResponseNumOfRecordsFieldIsNil", mockNvmeNamespaceListResponseNumRecordsNil, false, false},
		{"BackendReturnErrorForSecondHrefLink", mockNvmeNamespaceListResponseInternalError, false, true},
		{"BackendReturnError", mockNvmeNamespaceListResponse, true, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := getHttpServer(test.isNegativeTest, test.mockFunction)
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			nvmeResponse, err := rs.NVMeNamespaceList(ctx, "namespace1", []string{""})
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not get the NVMe namespace list")
				assert.Equal(t, "namespace1", *nvmeResponse.Payload.NvmeNamespaceResponseInlineRecords[0].Name)
			} else {
				assert.Error(t, err, "get the NVMe namespace list")
			}
			server.Close()
		})
	}
}

func TestOntapRest_NVMeNamespaceGetByName(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockNvmeNamespaceResponse, false},
		{"ResponseNumOfRecordsFieldIsNil", mockNvmeNamespaceResponseNumRecordsNil, true},
		{"BackendReturnError", mockNvmeResourceNotFound, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			defer server.Close()
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			nvmeResponse, err := rs.NVMeNamespaceGetByName(ctx, "namespace1", []string{""})
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not get the NVMe namespace by name")
				assert.Equal(t, "namespace1", *nvmeResponse.Name)
			} else {
				assert.Error(t, err, "get the NVMe namespace by name")
			}
			server.Close()
		})
	}
}

func mockNvmeNamespaceDeleteAsync(w http.ResponseWriter, r *http.Request) {
	if r.Method == "DELETE" {
		mockRequestAccepted(w, r)
	} else if r.URL.Path == "/api/cluster/jobs/1234" {
		mockJobResponse(w, r)
	}
}

func TestOntapREST_DeleteBypassRecoveryQueue(t *testing.T) {
	deleters := map[string]func(rs *RestClient, skip bool) error{
		"LUN":       func(rs *RestClient, skip bool) error { return rs.LunDelete(ctx, "fake-uuid", skip) },
		"Namespace": func(rs *RestClient, skip bool) error { return rs.NVMeNamespaceDelete(ctx, "fake-uuid", skip) },
	}
	tests := []struct {
		name        string
		version     string
		skip        bool
		expectParam bool
	}{
		{"supported version", "9.17.1", true, true},
		{"newer version", "9.18.1", true, true},
		{"unsupported version ignores flag", "9.16.1", true, false},
		{"flag not requested", "9.17.1", false, false},
	}

	for kind, deleteFn := range deleters {
		for _, test := range tests {
			t.Run(kind+" "+test.name, func(t *testing.T) {
				var gotQuery string
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					gotQuery = r.URL.Query().Get("bypass_recovery_queue")
					setHTTPResponseHeader(w, http.StatusOK)
					json.NewEncoder(w).Encode(nil)
				}))
				defer server.Close()
				rs := newRestClient(server.Listener.Addr().String(), server.Client())
				rs.SetOntapVersion(test.version)

				assert.NoError(t, deleteFn(rs, test.skip))
				if test.expectParam {
					assert.Equal(t, "true", gotQuery)
				} else {
					assert.Empty(t, gotQuery)
				}
			})
		}
	}
}

func mockNvmeNamespaceDeleteSync(w http.ResponseWriter, r *http.Request) {
	if r.Method == "DELETE" {
		setHTTPResponseHeader(w, http.StatusOK)
		json.NewEncoder(w).Encode(nil)
	}
}

func TestOntapRest_NVMeNamespaceDelete(t *testing.T) {
	uuid := "1cd8a442-86d1-11e0-ae1c-123478563412"
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		uuid            string
		isErrorExpected bool
	}{
		{"PositiveTest with jobID", mockNvmeNamespaceDeleteAsync, uuid, false},
		{"PositiveTest with no jobID", mockNvmeNamespaceDeleteSync, uuid, false},
		{"NegativeTest Namespace UUID not provided", nil, "", true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			defer server.Close()
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			err := rs.NVMeNamespaceDelete(ctx, test.uuid, false)
			if !test.isErrorExpected {
				assert.NoError(t, err, "expected no error when deleting thenamespace")
			} else {
				assert.Error(t, err, "expected error when deleting namespace")
			}
			server.Close()
		})
	}
}

func TestOntapRest_NVMeSubsystemAddNamespace(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockNvmeSubsystemMapResponse, false},
		{"BackendReturnError", mockNvmeResourceNotFound, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			defer server.Close()
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			err := rs.NVMeSubsystemAddNamespace(ctx, "subsystemUUID", "nsUUID")
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not add subsystem in NVMe namespace")
			} else {
				assert.Error(t, err, "subsystem is added in NVMe namespace")
			}
			server.Close()
		})
	}
}

func TestOntapRest_NVMeSubsystemRemoveNamespace(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockNvmeSubsystemMapResponse, false},
		{"BackendReturnError", mockNvmeResourceNotFound, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			err := rs.NVMeSubsystemRemoveNamespace(ctx, "subsystemUUID", "nsUUID")
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not delete NVMe namespace")
			} else {
				assert.Error(t, err, "NVMe namespace deleted")
			}
			server.Close()
		})
	}
}

func TestOntapRest_NVMeIsNamespaceMapped(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockNvmeSubsystemMapResponse, false},
		{"BackendReturnError", mockNvmeResourceNotFound, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			isMapped, err := rs.NVMeIsNamespaceMapped(ctx, "subsystemUUID", "1cd8a442-86d1-11e0-ae1c-123478563412")
			if !test.isErrorExpected {
				assert.NoError(t, err, "NVMe namespace is not mapped")
				assert.Equal(t, true, isMapped)
			} else {
				assert.Error(t, err, "NVMe namespace is mapped")
			}
			server.Close()
		})
	}
}

func TestOntapRest_NVMeNamespaceCount(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockNvmeSubsystemMapResponse, false},
		{"BackendReturnError", mockNvmeResourceNotFound, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			count, err := rs.NVMeNamespaceCount(ctx, "subsystemUUID")
			if !test.isErrorExpected {
				assert.NoError(t, err)
				assert.Equal(t, int64(1), count, "could not nvme subsystem count")
			} else {
				assert.Error(t, err, "get the nvme subsystem count")
			}
			server.Close()
		})
	}
}

func TestOntapRest_NVMeSubsystemList(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(hasNextLink bool, w http.ResponseWriter, r *http.Request)
		pattern         string
		isNegativeTest  bool
		isErrorExpected bool
	}{
		{"PositiveTest", mockNvmeSubsystemListResponse, "subsystemUUID", false, false},
		{"BackendReturnErrorForSecondHrefLink", mockNvmeSubsystemListResponseInternalError, "subsystemUUID", false, true},
		{"BackendReturnError", mockInternalServerError, "", true, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := getHttpServer(test.isNegativeTest, test.mockFunction)
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			_, err := rs.NVMeSubsystemList(ctx, test.pattern, []string{""})
			if !test.isErrorExpected {
				assert.NoError(t, err, "failed to get NVMe subsystem list")
			} else {
				assert.Error(t, err, "get the NVMe subsystem")
			}
			server.Close()
		})
	}
}

func TestOntapRest_NVMeSubsystemGetByName(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockNvmeSubsystemMapResponse, false},
		{"BackendReturnError", mockNvmeResourceNotFound, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			nvmeSubsystemList, err := rs.NVMeSubsystemGetByName(ctx, "subsystemUUID", []string{""})
			if !test.isErrorExpected {
				assert.NoError(t, err, "failed to get NVMe subsystem by name")
				assert.Equal(t, "subsystemName", *nvmeSubsystemList.Name)
			} else {
				assert.Error(t, err, "get the NVMe subsystem")
			}
			server.Close()
		})
	}

	t.Run("MissingNumRecords", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			setHTTPResponseHeader(w, http.StatusOK)
			json.NewEncoder(w).Encode(models.NvmeSubsystemResponse{
				NvmeSubsystemResponseInlineRecords: []*models.NvmeSubsystem{{Name: new("subsystemName")}},
			})
		}))
		defer server.Close()
		rs := newRestClient(server.Listener.Addr().String(), server.Client())

		subsystem, err := rs.NVMeSubsystemGetByName(ctx, "subsystemName", []string{""})
		assert.NoError(t, err)
		assert.Nil(t, subsystem)
	})
}

func TestOntapRest_NVMeSubsystemCreate(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockNvmeSubsystemMapResponse, false},
		{"BackendReturnError", mockNvmeResourceNotFound, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			nvmeSubsystem, err := rs.NVMeSubsystemCreate(ctx, "subsystemName", "comment to be set on subsystem")
			if !test.isErrorExpected {
				assert.NoError(t, err, "issue while creating subsystem")
				assert.Equal(t, "subsystemName", *nvmeSubsystem.Name)
			} else {
				assert.Error(t, err, "subsystem is created")
			}
			server.Close()
		})
	}
}

func TestOntapRestNVMeSubsystemDelete(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockNvmeSubsystemMapResponse, false},
		{"BackendReturnError", mockNvmeResourceNotFound, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			err := rs.NVMeSubsystemDelete(ctx, "subsystemName")
			if !test.isErrorExpected {
				assert.NoError(t, err, "issue while deleting subsystem")
			} else {
				assert.Error(t, err, "subsystem is deleted")
			}
			server.Close()
		})
	}
}

func TestOntapRestNVMeAddHostNqnToSubsystem(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockNvmeSubsystemMapResponse, false},
		{"BackendReturnError", mockNvmeResourceNotFound, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			err := rs.NVMeAddHostNqnToSubsystem(ctx, "hostiqn", "subsystemName")
			if !test.isErrorExpected {
				assert.NoError(t, err, "issue while adding host to subsystem")
			} else {
				assert.Error(t, err, "host added to subsystem")
			}
			server.Close()
		})
	}
}

// TestOntapRestNVMeSubsystemCallsRejectEmptyUUID verifies that no subsystem REST request is sent with an empty
// subsystem UUID, which would otherwise produce malformed URLs such as /protocols/nvme/subsystems//hosts.
func TestOntapRestNVMeSubsystemCallsRejectEmptyUUID(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()
	rs := newRestClient(server.Listener.Addr().String(), server.Client())
	assert.NotNil(t, rs)

	_, err := rs.NVMeGetHostsOfSubsystem(ctx, "")
	assert.Error(t, err)
	assert.Error(t, rs.NVMeRemoveHostFromSubsystem(ctx, "hostNQN", ""))
	assert.Error(t, rs.NVMeAddHostNqnToSubsystem(ctx, "hostNQN", ""))
	assert.Error(t, rs.NVMeSubsystemDelete(ctx, ""))
	assert.Error(t, rs.NVMeSubsystemAddNamespace(ctx, "", "nsUUID"))
	assert.Error(t, rs.NVMeSubsystemRemoveNamespace(ctx, "", "nsUUID"))
	_, err = rs.NVMeIsNamespaceMapped(ctx, "", "nsUUID")
	assert.Error(t, err)
	_, err = rs.NVMeNamespaceCount(ctx, "")
	assert.Error(t, err)
	_, err = rs.NVMeGetNamespaceUUIDsForSubsystem(ctx, "")
	assert.Error(t, err)

	assert.Zero(t, requests, "no request should reach ONTAP with an empty subsystem UUID")
}

// TestOntapRestNVMeGetHostsOfSubsystem_RealONTAP404 sends ONTAP's real 404 responses through the generated REST
// client and OntapAPIREST, so the NotFound mapping is checked against the real error type rather than a mock. The
// response bodies were captured from ONTAP 9.19.1.
func TestOntapRestNVMeGetHostsOfSubsystem_RealONTAP404(t *testing.T) {
	tests := []struct {
		name           string
		status         int
		body           string
		expectNotFound bool
	}{
		{
			name:   "SubsystemNotFound",
			status: http.StatusNotFound,
			body: `{"error":{"message":"NVMe subsystem \"11111111-2222-3333-4444-555555555555\" was not found.",` +
				`"code":"72090001","target":"subsystem.uuid"}}`,
			expectNotFound: true,
		},
		{
			name:           "ServerError",
			status:         http.StatusInternalServerError,
			body:           `{"error":{"message":"internal error","code":"1"}}`,
			expectNotFound: false,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			path := ""
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				path = r.URL.Path
				setHTTPResponseHeader(w, test.status)
				_, _ = w.Write([]byte(test.body))
			}))
			defer server.Close()
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)
			oapi, err := NewOntapAPIRESTFromRestClientInterface(rs)
			assert.NoError(t, err)

			hosts, err := oapi.NVMeGetHostsOfSubsystem(ctx, "11111111-2222-3333-4444-555555555555")

			assert.Error(t, err)
			assert.Nil(t, hosts)
			assert.Equal(t, test.expectNotFound, errors.IsNotFoundError(err))
			assert.Equal(t, "/api/protocols/nvme/subsystems/11111111-2222-3333-4444-555555555555/hosts", path)
		})
	}
}

func TestOntapRestNVMeGetHostsOfSubsystem(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockNvmeSubsystemMapResponse, false},
		{"BackendReturnError", mockNvmeResourceNotFound, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			nvmeGetHostsOfSubsystem, err := rs.NVMeGetHostsOfSubsystem(ctx, "subsystemName")
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not get the host of NVMe subsystem")
				assert.Equal(t, "nvmeSubsystemName", *nvmeGetHostsOfSubsystem[0].Subsystem.Name)
			} else {
				assert.Error(t, err, "get the host of NVMe subsystem")
			}

			server.Close()
		})
	}
}

func mockSVM(w http.ResponseWriter, r *http.Request) {
	mocksvm := models.Svm{
		UUID:  new("1234"),
		Name:  new("svm0"),
		State: new("running"),
		SvmInlineAggregates: []*models.SvmInlineAggregatesInlineArrayItem{
			{Name: new("aggr1")},
		},
	}
	if r.URL.Path == "/api/svm/svms/1234" {
		setHTTPResponseHeader(w, http.StatusOK)
		json.NewEncoder(w).Encode(mocksvm)
	}

	if r.URL.Path == "/api/svm/svms" {
		svmResponse := models.SvmResponse{
			SvmResponseInlineRecords: []*models.Svm{&mocksvm},
			NumRecords:               new(int64(1)),
		}
		setHTTPResponseHeader(w, http.StatusOK)
		json.NewEncoder(w).Encode(svmResponse)
	}
}

func mockSVMNameNil(w http.ResponseWriter, r *http.Request) {
	mocksvm := models.Svm{
		UUID:  new("fake-uuid"),
		State: new("running"),
		SvmInlineAggregates: []*models.SvmInlineAggregatesInlineArrayItem{
			{UUID: new("fake-uuid")},
		},
	}

	svmResponse := models.SvmResponse{
		SvmResponseInlineRecords: []*models.Svm{&mocksvm},
		NumRecords:               new(int64(1)),
	}
	setHTTPResponseHeader(w, http.StatusOK)
	json.NewEncoder(w).Encode(svmResponse)
}

func mockSVMNumRecordsNil(w http.ResponseWriter, r *http.Request) {
	mocksvm := models.Svm{
		Name: new("svm0"),
		SvmInlineAggregates: []*models.SvmInlineAggregatesInlineArrayItem{
			{Name: new("aggr1")},
		},
	}
	svmResponse := models.SvmResponse{
		SvmResponseInlineRecords: []*models.Svm{&mocksvm},
	}

	setHTTPResponseHeader(w, http.StatusOK)
	json.NewEncoder(w).Encode(svmResponse)
}

func mockGetSVMError(w http.ResponseWriter, r *http.Request) {
	setHTTPResponseHeader(w, http.StatusNotFound)
	json.NewEncoder(w).Encode("")
}

// mockSVMOnlyKnownByName returns an SVM collection handler that matches only the given SVM name,
// as the partner cluster does after a MetroCluster switchover renames the SVM.
func mockSVMOnlyKnownByName(knownName string) func(w http.ResponseWriter, r *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		svmResponse := models.SvmResponse{
			SvmResponseInlineRecords: []*models.Svm{},
			NumRecords:               new(int64(0)),
		}
		if r.URL.Query().Get("name") == knownName {
			svmResponse.SvmResponseInlineRecords = []*models.Svm{{UUID: new("1234"), Name: new(knownName)}}
			svmResponse.NumRecords = new(int64(1))
		}
		setHTTPResponseHeader(w, http.StatusOK)
		json.NewEncoder(w).Encode(svmResponse)
	}
}

func TestOntapRest_EnsureSVMWithRest_MetroClusterAlternateName(t *testing.T) {
	tests := []struct {
		name            string
		configuredSVM   string
		knownSVM        string
		expectedSVM     string
		isErrorExpected bool
	}{
		{"SwitchoverRenamesSVM", "svm0", "svm0-mc", "svm0-mc", false},
		{"SwitchbackRestoresSVMName", "svm0-mc", "svm0", "svm0", false},
		{"NeitherNameExists", "svm0", "other", "svm0", true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			storageDriverConfig := drivers.OntapStorageDriverConfig{SVM: test.configuredSVM}
			server := httptest.NewServer(http.HandlerFunc(mockSVMOnlyKnownByName(test.knownSVM)))
			defer server.Close()
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			err := EnsureSVMWithRest(ctx, &storageDriverConfig, rs)
			assert.Equal(t, test.expectedSVM, storageDriverConfig.SVM)
			if test.isErrorExpected {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, test.expectedSVM, rs.SVMName())
				assert.Equal(t, "1234", rs.SVMUUID())
			}
		})
	}
}

func TestOntapREST_SvmGetByName_NotFound(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(mockSVMOnlyKnownByName("other")))
	defer server.Close()
	rs := newRestClient(server.Listener.Addr().String(), server.Client())

	_, err := rs.SvmGetByName(ctx, "svm0")
	assert.True(t, errors.IsNotFoundError(err), "expected not found error, got %v", err)
}

func TestOntapRest_EnsureSVMWithRest(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		svm             string
		isErrorExpected bool
	}{
		{"PositiveTest", mockSVM, "svm0", false},
		{"PositiveTest_SVMNameEmptyInOntapConfig", mockSVM, "", false},
		{"SVMNameEmptyInOntapConfig_NumRecordsFieldNilInResponse", mockSVMNumRecordsNil, "", true},
		{"SVMNameEmptyInOntapConfig_UUIDNilInResponse", mockSVMUUIDNil, "", true},
		{"SVMNameEmptyInOntapConfig_SVMNameNilInResponse", mockSVMNameNil, "", true},
		{"SVMNameEmptyInOntapConfig_BackendReturnError", mockGetSVMError, "", true},
		{"BackendReturnError", mockGetSVMError, "svm0", true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			storageDriverConfig := drivers.OntapStorageDriverConfig{SVM: test.svm}
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			err := EnsureSVMWithRest(ctx, &storageDriverConfig, rs)
			if !test.isErrorExpected {
				assert.NoError(t, err, "failed to get svm")
			} else {
				assert.Error(t, err, "get the svm")
			}
			server.Close()
		})
	}
}

func mockJobScheduleResponse(w http.ResponseWriter, r *http.Request) {
	scheduleResponse := &models.ScheduleResponse{
		ScheduleResponseInlineRecords: []*models.Schedule{{}},
		NumRecords:                    new(int64(1)),
	}

	setHTTPResponseHeader(w, http.StatusOK)
	json.NewEncoder(w).Encode(scheduleResponse)
}

func mockJobScheduleResponseRecordNil(w http.ResponseWriter, r *http.Request) {
	scheduleResponse := &models.ScheduleResponse{}

	setHTTPResponseHeader(w, http.StatusOK)
	json.NewEncoder(w).Encode(scheduleResponse)
}

func mockJobScheduleResponseNumRecordsNil(w http.ResponseWriter, r *http.Request) {
	scheduleResponse := &models.ScheduleResponse{
		ScheduleResponseInlineRecords: []*models.Schedule{{}},
	}

	setHTTPResponseHeader(w, http.StatusOK)
	json.NewEncoder(w).Encode(scheduleResponse)
}

func mockJobScheduleResponseNumRecordsZero(w http.ResponseWriter, r *http.Request) {
	scheduleResponse := &models.ScheduleResponse{
		ScheduleResponseInlineRecords: []*models.Schedule{{}},
		NumRecords:                    new(int64(0)),
	}

	setHTTPResponseHeader(w, http.StatusOK)
	json.NewEncoder(w).Encode(scheduleResponse)
}

func mockJobScheduleResponseNumRecordsGrt1(w http.ResponseWriter, r *http.Request) {
	scheduleResponse := &models.ScheduleResponse{
		ScheduleResponseInlineRecords: []*models.Schedule{{}},
		NumRecords:                    new(int64(2)),
	}

	setHTTPResponseHeader(w, http.StatusOK)
	json.NewEncoder(w).Encode(scheduleResponse)
}

func TestOntapRest_JobScheduleExists(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockJobScheduleResponse, false},
		{"JobIsNilInResponse", mockJobScheduleResponseRecordNil, true},
		{"NumRecordFieldNil", mockJobScheduleResponseNumRecordsNil, true},
		{"NumRecordFieldZero", mockJobScheduleResponseNumRecordsZero, true},
		{"NumRecordMoreThanOne", mockJobScheduleResponseNumRecordsGrt1, true},
		{"BackendReturnError", mockResourceNotFound, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			jobExists, err := rs.JobScheduleExists(ctx, "fake-job")
			if !test.isErrorExpected {
				assert.Equal(t, true, jobExists)
				assert.NoError(t, err, "schedule job does not exists")
			} else {
				assert.Error(t, err, "schedule job exists")
			}
			server.Close()
		})
	}
}

func TestOntapRest_VolumeExists(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(mockResourceNotFound))
	defer server.Close()

	rs := newRestClient(server.Listener.Addr().String(), server.Client())
	assert.NotNil(t, rs)

	volumeExists, err := rs.VolumeExists(ctx, "")
	assert.NoError(t, err, "could not check if the volume exists")
	assert.False(t, volumeExists)
}

func getVolumeInfo() *models.Volume {
	volumeName := "fakeVolume"
	size := int64(1073741824)
	volumeGuarantee := models.VolumeInlineGuarantee{Type: new("none")}

	volumeInlineAggr := models.VolumeInlineAggregatesInlineArrayItem{Name: new("fakeAggr")}
	volumeInlineAggrList := []*models.VolumeInlineAggregatesInlineArrayItem{&volumeInlineAggr}

	volumeInlineExportPolicy := models.VolumeInlineNasInlineExportPolicy{Name: new("fakeExportPolicy")}
	VolumeInlineNas := models.VolumeInlineNas{
		Path: new("/fakeVolume"), UnixPermissions: new(int64(777)),
		ExportPolicy: &volumeInlineExportPolicy,
	}

	volumeSnapshotPolicy := models.VolumeInlineSnapshotPolicy{Name: new("fakeSnapshotPolicy")}
	volumeSpaceSnapshot := models.VolumeInlineSpaceInlineSnapshot{
		ReservePercent: new(int64(20)),
		Used:           new(int64(1073741810)),
	}
	volumeSpace := models.VolumeInlineSpace{Snapshot: &volumeSpaceSnapshot, LogicalSpace: &models.VolumeInlineSpaceInlineLogicalSpace{Used: &size}}
	volumeQuota := models.VolumeInlineQuota{State: new("on"), Enabled: new(true)}

	clone := models.VolumeInlineClone{
		ParentSnapshot: &models.SnapshotReference{Name: new("fakeSnapshot")},
		ParentVolume:   &models.VolumeInlineCloneInlineParentVolume{Name: &volumeName},
	}

	encryption := models.VolumeInlineEncryption{Enabled: new(true)}
	movement := models.VolumeInlineMovement{TieringPolicy: new("tieringPolicy")}
	volume := models.Volume{
		Name:                           &volumeName,
		UUID:                           new("fakeUUID"),
		Type:                           new("rw"),
		VolumeInlineAggregates:         volumeInlineAggrList,
		Comment:                        new(""),
		Nas:                            &VolumeInlineNas,
		Size:                           &size,
		Guarantee:                      &volumeGuarantee,
		SnapshotPolicy:                 &volumeSnapshotPolicy,
		Space:                          &volumeSpace,
		SnapshotDirectoryAccessEnabled: new(false),
		Quota:                          &volumeQuota,
		Clone:                          &clone,
		Encryption:                     &encryption,
		Movement:                       &movement,
	}
	return &volume
}

func mockGetVolumeResponseNumRecordsMoreThanTwo(w http.ResponseWriter, r *http.Request) {
	volume := getVolumeInfo()
	volume.Size = nil
	volumeResponse := models.VolumeResponse{
		VolumeResponseInlineRecords: []*models.Volume{volume, nil},
		NumRecords:                  new(int64(2)),
	}

	setHTTPResponseHeader(w, http.StatusOK)
	json.NewEncoder(w).Encode(volumeResponse)
}

func mockGetVolumeResponseSizeNil(w http.ResponseWriter, r *http.Request) {
	volume := getVolumeInfo()
	volume.Size = nil
	volumeResponse := models.VolumeResponse{
		VolumeResponseInlineRecords: []*models.Volume{volume, nil},
		NumRecords:                  new(int64(1)),
	}

	setHTTPResponseHeader(w, http.StatusOK)
	json.NewEncoder(w).Encode(volumeResponse)
}

func mockGetVolumeResponseUUIDNil(w http.ResponseWriter, r *http.Request) {
	volume := getVolumeInfo()
	// Test case: Volume name and UUId is Nil
	volume.UUID = nil
	volume.Name = nil
	volumeResponse := models.VolumeResponse{
		VolumeResponseInlineRecords: []*models.Volume{volume, nil},
		NumRecords:                  new(int64(1)),
	}

	setHTTPResponseHeader(w, http.StatusOK)
	json.NewEncoder(w).Encode(volumeResponse)
}

func mockGetVolumeResponseNasPathNil(w http.ResponseWriter, r *http.Request) {
	volume := getVolumeInfo()
	volume.Nas.Path = new("")
	volumeResponse := models.VolumeResponse{
		VolumeResponseInlineRecords: []*models.Volume{volume, nil},
		NumRecords:                  new(int64(1)),
	}

	setHTTPResponseHeader(w, http.StatusOK)
	json.NewEncoder(w).Encode(volumeResponse)
}

func mockVolume(hasNextLink bool, w http.ResponseWriter, r *http.Request) {
	var hrefLink *models.VolumeResponseInlineLinks
	if hasNextLink {
		hrefLink = &models.VolumeResponseInlineLinks{
			Next: &models.Href{Href: new("/api/storage/volumes")},
		}
		hasNextLink = false
	}

	volume := getVolumeInfo()
	volumeResponse := models.VolumeResponse{
		VolumeResponseInlineRecords: []*models.Volume{volume},
		NumRecords:                  new(int64(1)),
		Links:                       hrefLink,
	}

	setHTTPResponseHeader(w, http.StatusOK)
	json.NewEncoder(w).Encode(volumeResponse)
}

func TestGetAllVolumePayloadRecords(t *testing.T) {
	server := getHttpServer(false, mockVolume)
	rs := newRestClient(server.Listener.Addr().String(), server.Client())
	assert.NotNil(t, rs)

	volumeResponse := models.VolumeResponse{
		Links: &models.VolumeResponseInlineLinks{
			Next: &models.Href{Href: new("/api/storage/volumes")},
		},
	}

	volumeParam := &storage.VolumeCollectionGetParams{}
	volumeParam.Context = ctx
	volume, err := rs.getAllVolumePayloadRecords(&volumeResponse, volumeParam)
	assert.NoError(t, err)
	assert.Equal(t, "fakeVolume", *volume.VolumeResponseInlineRecords[0].Name)
	assert.Equal(t, "fakeUUID", *volume.VolumeResponseInlineRecords[0].UUID)
	assert.Equal(t, int64(1073741824), *volume.VolumeResponseInlineRecords[0].Size)
	assert.Equal(t, "rw", *volume.VolumeResponseInlineRecords[0].Type)
	assert.Equal(t, int64(777), *volume.VolumeResponseInlineRecords[0].Nas.UnixPermissions)
	assert.Equal(t, "fakeAggr", *volume.VolumeResponseInlineRecords[0].VolumeInlineAggregates[0].Name)
	server.Close()
}

func mockGetVolumeResponseNumRecordsNil(w http.ResponseWriter, r *http.Request) {
	volume := getVolumeInfo()
	volumeResponse := models.VolumeResponse{
		VolumeResponseInlineRecords: []*models.Volume{volume, nil},
		Links: &models.VolumeResponseInlineLinks{
			Next: &models.Href{Href: new("/api/storage/volumes")},
		},
	}

	setHTTPResponseHeader(w, http.StatusOK)
	json.NewEncoder(w).Encode(volumeResponse)
}

func TestGetAllVolumePayloadRecordsFail(t *testing.T) {
	volumeResponse := models.VolumeResponse{
		Links: &models.VolumeResponseInlineLinks{
			Next: &models.Href{Href: new("/api/storage/volumes")},
		},
	}

	volumeParam := &storage.VolumeCollectionGetParams{}
	volumeParam.Context = ctx

	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		IsErrorExpected bool
	}{
		{mockFunction: mockResourceNotFound, IsErrorExpected: true, name: "BackendReturnError"},
		{
			mockFunction: mockGetVolumeResponseNumRecordsNil, IsErrorExpected: false,
			name: "GetVolumeResponseNumRecordsNil",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			_, err := rs.getAllVolumePayloadRecords(&volumeResponse, volumeParam)
			if !test.IsErrorExpected {
				assert.NoError(t, err)
			} else {
				assert.Error(t, err)
			}
			server.Close()
		})
	}
}

func mockGetVolumeResponse(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/api/cluster/jobs/1234" {
		mockJobResponse(w, r)
	} else if r.Method == "PATCH" {
		mockRequestAccepted(w, r)
	} else {
		volume := getVolumeInfo()
		volumeResponse := models.VolumeResponse{
			VolumeResponseInlineRecords: []*models.Volume{volume},
			NumRecords:                  new(int64(1)),
		}

		r.Host = "127.0.0.1"
		setHTTPResponseHeader(w, http.StatusOK)
		json.NewEncoder(w).Encode(volumeResponse)
	}
}

func TestGetAllVolumesByPatternStyleAndState_failure(t *testing.T) {
	tests := []struct {
		style           string
		state           string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"InvalidStyle", "InvalidState", mockGetVolumeResponse, true},
		{models.VolumeStyleFlexvol, "InvalidState", mockGetVolumeResponse, true},
		{models.VolumeStyleFlexvol, models.VolumeStateOnline, mockGetVolumeResponseNumRecordsNil, false},
		{models.VolumeStyleFlexvol, "", mockGetVolumeResponse, false},
		{models.VolumeStyleFlexvol, "", mockGetVolumeResponseNumRecordsNil, false},
	}

	for _, test := range tests {
		t.Run(test.style, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))

			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			volumeParam := &storage.VolumeCollectionGetParams{}
			volumeParam.Context = ctx

			fields := []string{"size", "type", "nas.unix_permissions", "aggregates"}
			volume, err := rs.getAllVolumesByPatternStyleAndState(ctx, "trident", test.style, test.state, fields)

			if !test.isErrorExpected {
				assert.NoError(t, err, "could not get the volume info")
				assert.Equal(t, "fakeVolume", *volume.Payload.VolumeResponseInlineRecords[0].Name)
				assert.Equal(t, "fakeUUID", *volume.Payload.VolumeResponseInlineRecords[0].UUID)
				assert.Equal(t, int64(1073741824), *volume.Payload.VolumeResponseInlineRecords[0].Size)
				assert.Equal(t, "rw", *volume.Payload.VolumeResponseInlineRecords[0].Type)
				assert.Equal(t, int64(777), *volume.Payload.VolumeResponseInlineRecords[0].Nas.UnixPermissions)
				assert.Equal(t, "fakeAggr", *volume.Payload.VolumeResponseInlineRecords[0].
					VolumeInlineAggregates[0].Name)
			} else {
				assert.Error(t, err, "get the volume info")
			}
			server.Close()
		})
	}
}

func TestOntapRestGetVolumeByNameAndStyle(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"GetVolume", mockGetVolumeResponse, false},
		{"GetVolumeNumRecordMoreThanOne", mockGetVolumeResponseNumRecordsMoreThanTwo, true},
		{"GetVolumeNumRecordsNil", mockGetVolumeResponseNumRecordsNil, false},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))

			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			volumeParam := &storage.VolumeCollectionGetParams{}
			volumeParam.Context = ctx
			_, err := rs.getVolumeByNameAndStyle(ctx, "trident", models.VolumeStyleFlexgroup, []string{""})
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not get the volume info")
			} else {
				assert.Error(t, err, "get the volume info")
			}
			server.Close()
		})
	}
}

func TestOntapRestGetVolumeSizeByNameAndStyleFailure(t *testing.T) {
	tests := []struct {
		name         string
		mockFunction func(w http.ResponseWriter, r *http.Request)
	}{
		{"GetVolumeNumRecordMoreThanOne", mockGetVolumeResponseNumRecordsMoreThanTwo},
		{"GetVolumeNumRecordsNil", mockGetVolumeResponseNumRecordsNil},
		{"GetVolumeSizeNil", mockGetVolumeResponseSizeNil},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))

			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			volumeParam := &storage.VolumeCollectionGetParams{}
			volumeParam.Context = ctx
			_, err := rs.getVolumeSizeByNameAndStyle(ctx, "fakeVolume", models.VolumeStyleFlexvol)
			assert.Error(t, err, "could not get volume info")
			server.Close()
		})
	}
}

func mockGetVolumeResponseSpaceNil(w http.ResponseWriter, r *http.Request) {
	volume := getVolumeInfo()
	volume.Space = nil
	volumeResponse := models.VolumeResponse{
		VolumeResponseInlineRecords: []*models.Volume{volume, nil},
		NumRecords:                  new(int64(1)),
	}

	setHTTPResponseHeader(w, http.StatusOK)
	json.NewEncoder(w).Encode(volumeResponse)
}

func mockGetVolumeResponseLogicalSpaceNil(w http.ResponseWriter, r *http.Request) {
	volume := getVolumeInfo()
	volume.Space.LogicalSpace = nil
	volumeResponse := models.VolumeResponse{
		VolumeResponseInlineRecords: []*models.Volume{volume, nil},
		NumRecords:                  new(int64(1)),
	}

	setHTTPResponseHeader(w, http.StatusOK)
	json.NewEncoder(w).Encode(volumeResponse)
}

func mockGetVolumeResponseLogicalSpaceUsedNil(w http.ResponseWriter, r *http.Request) {
	volume := getVolumeInfo()
	volume.Space.LogicalSpace.Used = nil
	volumeResponse := models.VolumeResponse{
		VolumeResponseInlineRecords: []*models.Volume{volume, nil},
		NumRecords:                  new(int64(1)),
	}
	setHTTPResponseHeader(w, http.StatusOK)
	json.NewEncoder(w).Encode(volumeResponse)
}

func TestOntapRestGetVolumeUsedSizeByNameAndStyle_failure(t *testing.T) {
	tests := []struct {
		name         string
		mockFunction func(w http.ResponseWriter, r *http.Request)
	}{
		{"GetVolumeSpaceNil", mockGetVolumeResponseSpaceNil},
		{"GetVolumeLogicalSpaceNil", mockGetVolumeResponseLogicalSpaceNil},
		{"GetVolumeLogicalSpaceUsedNil", mockGetVolumeResponseLogicalSpaceUsedNil},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))

			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			_, err := rs.getVolumeUsedSizeByNameAndStyle(ctx, "fakeVolume", models.VolumeStyleFlexvol)
			assert.Error(t, err, "could not get the volume info")
			server.Close()
		})
	}
}

func mockModifyFailed(w http.ResponseWriter, r *http.Request) {
	if r.Method == "PATCH" || r.Method == "DELETE" {
		mockResourceNotFound(w, r)
	} else if r.URL.Path == "/api/cluster/jobs/1234" {
		mockJobResponse(w, r)
	} else {
		volume := getVolumeInfo()
		volumeResponse := models.VolumeResponse{
			VolumeResponseInlineRecords: []*models.Volume{volume},
			NumRecords:                  new(int64(1)),
		}

		setHTTPResponseHeader(w, http.StatusOK)
		json.NewEncoder(w).Encode(volumeResponse)
	}
}

func TestOntapRestSetVolumeSizeByNameAndStyle_failure(t *testing.T) {
	tests := []struct {
		name         string
		mockFunction func(w http.ResponseWriter, r *http.Request)
	}{
		{"GetVolumeNumRecordMoreThanOne", mockGetVolumeResponseNumRecordsMoreThanTwo},
		{"GetVolumeNumRecordsNil", mockGetVolumeResponseNumRecordsNil},
		{"GetVolumeUUIDNil", mockGetVolumeResponseUUIDNil},
		{"ModifySizeFail", mockModifyFailed},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))

			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			volumeParam := &storage.VolumeCollectionGetParams{}
			volumeParam.Context = ctx
			err := rs.setVolumeSizeByNameAndStyle(ctx, "fakeVolume", "1073741824", models.VolumeStyleFlexvol)
			assert.Error(t, err, "could not set the volume info")
			server.Close()
		})
	}
}

func TestOntapRestMountVolumeByNameAndStyle(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"GetVolume", mockGetVolumeResponseAccepted, false},
		{"MountFail", mockModifyFailed, true},
		{"GetVolumeNumRecordMoreThanOne", mockGetVolumeResponseNumRecordsMoreThanTwo, true},
		{"GetVolumeNumRecordsNil", mockGetVolumeResponseNumRecordsNil, true},
		{"GetVolumeUUIDNil", mockGetVolumeResponseUUIDNil, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			err := rs.mountVolumeByNameAndStyle(ctx, "fakeVolume", "/fakeVolume_junctionPath", models.VolumeStyleFlexvol)
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not get a volume")
			} else {
				assert.Error(t, err, "get the volume")
			}
			server.Close()
		})
	}
}

func TestOntapRestUnmountVolumeByNameAndStyle(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"GetVolume", mockGetVolumeResponseAccepted, false},
		{"UnMountFail", mockModifyFailed, true},
		{"GetVolumeNumRecordMoreThanOne", mockGetVolumeResponseNumRecordsMoreThanTwo, true},
		{"GetVolumeNumRecordsNil", mockGetVolumeResponseNumRecordsNil, false},
		{"GetVolumeUUIDNil", mockGetVolumeResponseUUIDNil, false},
		{"GetVolumeNasPathNil", mockGetVolumeResponseNasPathNil, false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			err := rs.unmountVolumeByNameAndStyle(ctx, "fakeVolume", models.VolumeStyleFlexvol)
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not get a volume")
			} else {
				assert.Error(t, err, "get the volume")
			}
			server.Close()
		})
	}
}

func TestOntapRestRenameVolumeByNameAndStyle(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"GetVolume", mockGetVolumeResponseAccepted, false},
		{"VolumeRenameFailed", mockModifyFailed, true},
		{"GetVolumeNumRecordsNil", mockGetVolumeResponseNumRecordsNil, true},
		{"GetVolumeNumRecordMoreThanOne", mockGetVolumeResponseNumRecordsMoreThanTwo, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			err := rs.renameVolumeByNameAndStyle(ctx, "fakeVolume", "newVolumeName", models.VolumeStyleFlexvol)
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not get a volume")
			} else {
				assert.Error(t, err, "get the volume")
			}
			server.Close()
		})
	}
}

func TestOntapRestDestroyVolumeByNameAndStyle(t *testing.T) {
	tests := []struct {
		name               string
		mockFunction       func(w http.ResponseWriter, r *http.Request)
		isErrorExpected    bool
		isNotFoundExpected bool
	}{
		{"GetVolume", mockGetVolumeResponseAccepted, false, false},
		{"VolumeDeleteOK", mockGetVolumeResponseDeleteOK, false, false},
		{"VolumeDeleteFail", mockModifyFailed, true, false},
		{"GetVolumeNumRecordsNil", mockGetVolumeResponseNumRecordsNil, true, true},
		{"GetVolumeNumRecordMoreThanOne", mockGetVolumeResponseNumRecordsMoreThanTwo, true, false},
		{"GetVolumeUUIDNil", mockGetVolumeResponseUUIDNil, true, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			err := rs.destroyVolumeByNameAndStyle(ctx, "fakeVolume", models.VolumeStyleFlexvol, false)
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not delete a volume")
			} else {
				assert.Error(t, err, "volume deleted")
			}
			// A volume that no longer resolves by name must be reported as a NotFoundError so
			// callers can treat the delete as already completed.
			assert.Equal(t, test.isNotFoundExpected, errors.IsNotFoundError(err))
			server.Close()
		})
	}
}

func TestOntapRestModifyVolumeExportPolicyByNameAndStyle(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"VolumeExportFail", mockModifyFailed, true},
		{"GetVolumeNumRecordsNil", mockGetVolumeResponseNumRecordsNil, true},
		{"GetVolumeUUIDNil", mockGetVolumeResponseUUIDNil, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			err := rs.modifyVolumeExportPolicyByNameAndStyle(ctx, "fakeVolume",
				"fake-exportPolicy", models.VolumeStyleFlexvol)
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not modify export policy on volume")
			} else {
				assert.Error(t, err, "export policy modified on volume")
			}
			server.Close()
		})
	}
}

func TestOntapREST_ModifyVolumeUnixPermissionsByNameAndStyle(t *testing.T) {
	tests := []struct {
		name         string
		mockFunction func(w http.ResponseWriter, r *http.Request)
	}{
		{"modified_fail", mockModifyFailed},
		{"getVolume_fail", mockGetVolumeResponseNumRecordsNil},
		{"UUID_nil", mockGetVolumeResponseUUIDNil},
		{"invalidUnixPermission", mockModifyFailed},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			if test.name != "invalidUnixPermission" {
				err := rs.modifyVolumeUnixPermissionsByNameAndStyle(ctx, "fakeVolume",
					"---rwxrwxrwx", models.VolumeStyleFlexvol)
				assert.Error(t, err, "unix permission modified on volume")
			} else {
				err := rs.modifyVolumeUnixPermissionsByNameAndStyle(ctx, "fakeVolume",
					"invalidUnixPermission", models.VolumeStyleFlexvol)
				assert.Error(t, err, "unix permission modified on volume")
			}
			server.Close()
		})
	}
}

func TestOntapREST_SetVolumeCommentByNameAndStyle(t *testing.T) {
	tests := []struct {
		name         string
		mockFunction func(w http.ResponseWriter, r *http.Request)
	}{
		{"modified_fail", mockModifyFailed},
		{"getVolume_fail", mockGetVolumeResponseNumRecordsNil},
		{"UUID_nil", mockGetVolumeResponseUUIDNil},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			err := rs.setVolumeCommentByNameAndStyle(ctx, "fakeVolume", "newVolumeComment", models.VolumeStyleFlexvol)
			assert.Error(t, err, "comment is updated on volume")

			server.Close()
		})
	}
}

func TestOntapREST_convertUnixPermissions(t *testing.T) {
	tests := []struct {
		permission string
		expected   string
	}{
		{"---rwxrwxrwx", "777"},
		{"---rwxrwxrw", "rwxrwxrw"},
		{"---xwrxwrxwr", "xwrxwrxwr"},
		{"---rwrxwrxwr", "rwrxwrxwr"},
		{"---rrrxwrxwr", "rrrxwrxwr"},
	}
	for i, test := range tests {
		t.Run(fmt.Sprintf("convertUnixPermissions %d", i), func(t *testing.T) {
			s := convertUnixPermissions(test.permission)
			assert.Equal(t, test.expected, s)
		})
	}
}

func TestOntapRestSetVolumeQosPolicyGroupNameByNameAndStyle_failure(t *testing.T) {
	tests := []struct {
		name          string
		mockFunction  func(w http.ResponseWriter, r *http.Request)
		qosPolicyName string
		qosPolicyKind QosPolicyGroupKindType
	}{
		{"ModifyQoSFailed", mockModifyFailed, "qosPolicy", QosPolicyGroupKind},
		{"GetVolumeNumRecordsNil", mockGetVolumeResponseNumRecordsNil, "qosPolicy", QosPolicyGroupKind},
		{"qosPolicyNameEmpty", mockModifyFailed, "", QosPolicyGroupKind},
		{"InvalidQosPolicy", mockModifyFailed, "qosPolicy", InvalidQosPolicyGroupKind},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			err := rs.setVolumeQosPolicyGroupNameByNameAndStyle(ctx, "fakeVolume", QosPolicyGroup{
				Name: test.qosPolicyName,
				Kind: test.qosPolicyKind,
			}, models.VolumeStyleFlexvol)
			assert.Error(t, err, "qos policy is updated on volume")

			server.Close()
		})
	}
}

func TestOntapRestStartCloneSplitByNameAndStyle(t *testing.T) {
	tests := []struct {
		name         string
		mockFunction func(w http.ResponseWriter, r *http.Request)
		notFound     bool
	}{
		{"SplitCloneFail", mockModifyFailed, false},
		{"GetVolumeNumRecordsNil", mockGetVolumeResponseNumRecordsNil, true},
		{"GetVolumeUUIDNil", mockGetVolumeResponseUUIDNil, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			err := rs.startCloneSplitByNameAndStyle(ctx, "fakeVolume", models.VolumeStyleFlexvol)
			assert.Error(t, err, "split clone updated on volume")
			assert.Equal(t, test.notFound, errors.IsNotFoundError(err))

			server.Close()
		})
	}
}

func TestOntapREST_RestoreSnapshotByNameAndStyle(t *testing.T) {
	tests := []struct {
		name         string
		mockFunction func(w http.ResponseWriter, r *http.Request)
	}{
		{"RestoreSnapshot", mockModifyFailed},
		{"NumRecordsFieldNilInResponse", mockGetVolumeResponseNumRecordsNil},
		{"UUIDNilInResponse", mockGetVolumeResponseUUIDNil},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			err := rs.restoreSnapshotByNameAndStyle(ctx, "fakeSnapshot", "fakeVolume", models.VolumeStyleFlexvol)
			assert.Error(t, err, "split clone updated on volume")

			server.Close()
		})
	}
}

func TestOntapREST_VolumeDisableSnapshotDirectoryAccess(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTestCase", mockGetVolumeResponseAccepted, false},
		{"NumRecordsMoreThanTwo", mockGetVolumeResponseNumRecordsMoreThanTwo, true},
		{"NumRecordsFieldsNil", mockGetVolumeResponseNumRecordsNil, true},
		{"UUIDNil", mockGetVolumeResponseUUIDNil, true},
		{"VolumeDisableSnapshotDirectoryAccess_Fail", mockModifyFailed, true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			err := rs.VolumeModifySnapshotDirectoryAccess(ctx, "fakeVolume", "", false)
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not get the volume info")
			} else {
				assert.Error(t, err, "get the volume info")
			}
			server.Close()
		})
	}
}

func TestOntapRestListAllVolumeNamesBackedBySnapshot(t *testing.T) {
	tests := []struct {
		name         string
		mockFunction func(w http.ResponseWriter, r *http.Request)
	}{
		{"GetVolumeNumRecordsNil", mockGetVolumeResponseNumRecordsNil},
		{"GetVolumeUUIDNil", mockGetVolumeResponseUUIDNil},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			_, err := rs.listAllVolumeNamesBackedBySnapshot(ctx, "fakeVolume", "fakeSnapshot")
			assert.NoError(t, err, "could not get the volumes")

			server.Close()
		})
	}
}

func TestOntapREST_VolumeCreate_AutosizeMaximumOverflow(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("overflow should fail before volume create: %s %s", r.Method, r.URL.RequestURI())
	}))
	defer server.Close()
	rs := newRestClient(server.Listener.Addr().String(), server.Client())
	require.NotNil(t, rs)

	_, err := rs.VolumeCreate(ctx, "fakeVolume", "aggr1", "1g", "none",
		"fakeSnapshotPolicy", "---rwxr-xr-x", "", "fake-exportpolicy", "unix", "fake-tier",
		"comment", QosPolicyGroup{}, nil, 0, false, &VolumeAutosizePolicy{
			Mode:                 VolumeAutosizeModeGrow,
			GrowThresholdPercent: 80,
			MaximumSizeBytes:     math.MaxUint64,
		})

	assert.ErrorContains(t, err, "convert autosize maximum to int64")
}

func TestOntapRestCreateVolumeByStyleInvalidUnixPermission(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(mockRequestAccepted))
	rs := newRestClient(server.Listener.Addr().String(), server.Client())
	assert.NotNil(t, rs)

	_, err := rs.createVolumeByStyle(ctx, "fakeVolume", 1073741824, []string{"aggr1"}, "spaceReserve",
		"fakeSnapshotPolicy", "invalidUnixPermission", "", "fake-exportpolicy", "unix", "fake-tier",
		"comment", QosPolicyGroup{Name: "qosPolicy", Kind: QosPolicyGroupKind}, new(true), 0, models.VolumeStyleFlexvol,
		false, nil)
	assert.Error(t, err, "volume created")
	server.Close()
}

func TestOntapREST_VolumeCreate(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockRequestAccepted, false},
		{"BackendReturnError", mockResourceNotFound, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			encrypt := true
			server := getHttpServerPollCreateVolumeJob(test.mockFunction, mockGetVolumeResponse)
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			_, err := rs.VolumeCreate(ctx, "fakeVolume", "aggr1", "1g", "spaceReserve",
				"fakeSnapshotPolicy", "---rwxr-xr-x", "", "fake-exportpolicy", "unix", "fake-tier",
				"comment", QosPolicyGroup{Name: "qosPolicy", Kind: QosPolicyGroupKind}, &encrypt, 0, false, nil)
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not create a volume")
			} else {
				assert.Error(t, err, "volume created")
			}
			server.Close()
		})
	}
}

func TestToVolumeInlineAutosizePolicy(t *testing.T) {
	tests := []struct {
		name                  string
		autosizePolicy        *VolumeAutosizePolicy
		expectedMode          string
		expectedThreshold     int64
		expectedMaximum       int64
		expectThresholdAndMax bool
	}{
		{name: "omitted"},
		{
			name:           "off sends mode only",
			autosizePolicy: &VolumeAutosizePolicy{Mode: VolumeAutosizeModeOff},
			expectedMode:   VolumeAutosizeModeOff,
		},
		{
			name: "grow sends all writable fields",
			autosizePolicy: &VolumeAutosizePolicy{
				Mode:                 VolumeAutosizeModeGrow,
				GrowThresholdPercent: 80,
				MaximumSizeBytes:     2048,
			},
			expectedMode:          VolumeAutosizeModeGrow,
			expectedThreshold:     80,
			expectedMaximum:       2048,
			expectThresholdAndMax: true,
		},
		{
			name: "grow threshold below ONTAP default shrink threshold",
			autosizePolicy: &VolumeAutosizePolicy{
				Mode:                 VolumeAutosizeModeGrow,
				GrowThresholdPercent: 1,
				MaximumSizeBytes:     2048,
			},
			expectedMode:          VolumeAutosizeModeGrow,
			expectedThreshold:     1,
			expectedMaximum:       2048,
			expectThresholdAndMax: true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			actual, err := toVolumeInlineAutosizePolicy(test.autosizePolicy)

			assert.NoError(t, err)
			if test.autosizePolicy == nil {
				assert.Nil(t, actual)
				return
			}
			require.NotNil(t, actual)
			assert.Equal(t, test.expectedMode, *actual.Mode)
			if test.expectThresholdAndMax {
				assert.Equal(t, test.expectedThreshold, *actual.GrowThreshold)
				require.NotNil(t, actual.ShrinkThreshold)
				assert.Equal(t, int64(1), *actual.ShrinkThreshold)
				assert.Equal(t, test.expectedMaximum, *actual.Maximum)
			} else {
				assert.Nil(t, actual.GrowThreshold)
				assert.Nil(t, actual.ShrinkThreshold)
				assert.Nil(t, actual.Maximum)
			}
		})
	}
}

// volumeModifyClient stubs Storage.VolumeModify. The generated client never
// returns a nil success, so the unexpected-response branch needs a stub.
type volumeModifyClient struct {
	storage.ClientService
	modify func(
		params *storage.VolumeModifyParams,
		authInfo runtime.ClientAuthInfoWriter,
		opts ...storage.ClientOption,
	) (*storage.VolumeModifyOK, *storage.VolumeModifyAccepted, error)
}

func (c volumeModifyClient) VolumeModify(
	params *storage.VolumeModifyParams,
	authInfo runtime.ClientAuthInfoWriter,
	opts ...storage.ClientOption,
) (*storage.VolumeModifyOK, *storage.VolumeModifyAccepted, error) {
	return c.modify(params, authInfo, opts...)
}

func TestOntapREST_VolumeSetAutosizePolicy(t *testing.T) {
	const (
		volumeName   = "vol1"
		suppliedUUID = "supplied-uuid"
		lookedUpUUID = "looked-up-uuid"
	)
	grow := VolumeAutosizePolicy{
		Mode:                 VolumeAutosizeModeGrow,
		GrowThresholdPercent: 85,
		MaximumSizeBytes:     4096,
	}

	t.Run("uuid lookup", func(t *testing.T) {
		patched := false
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/api/storage/volumes":
				volume := &models.Volume{UUID: new(lookedUpUUID), Name: new(volumeName)}
				response := models.VolumeResponse{
					VolumeResponseInlineRecords: []*models.Volume{volume},
					NumRecords:                  new(int64(1)),
				}
				setHTTPResponseHeader(w, http.StatusOK)
				assert.NoError(t, json.NewEncoder(w).Encode(response))
			case r.Method == http.MethodPatch && r.URL.Path == "/api/storage/volumes/"+lookedUpUUID:
				patched = true
				setHTTPResponseHeader(w, http.StatusOK)
				assert.NoError(t, json.NewEncoder(w).Encode(&models.VolumeJobLinkResponse{}))
			default:
				t.Errorf("unexpected request %s %s", r.Method, r.URL.RequestURI())
				mockResourceNotFound(w, r)
			}
		}))
		defer server.Close()

		rs := newRestClient(server.Listener.Addr().String(), server.Client())
		require.NotNil(t, rs)

		err := rs.VolumeSetAutosizePolicy(ctx, volumeName, "", grow)
		assert.NoError(t, err)
		assert.True(t, patched, "modify should use the uuid returned by name lookup")
	})

	t.Run("missing volume", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet || r.URL.Path != "/api/storage/volumes" {
				t.Errorf("unexpected request %s %s", r.Method, r.URL.RequestURI())
			}
			response := models.VolumeResponse{NumRecords: new(int64(0))}
			setHTTPResponseHeader(w, http.StatusOK)
			assert.NoError(t, json.NewEncoder(w).Encode(response))
		}))
		defer server.Close()

		rs := newRestClient(server.Listener.Addr().String(), server.Client())
		require.NotNil(t, rs)

		err := rs.VolumeSetAutosizePolicy(ctx, volumeName, "", grow)
		assert.EqualError(t, err, "could not find volume uuid with name vol1")
	})

	t.Run("missing uuid", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			volume := &models.Volume{Name: new(volumeName)}
			response := models.VolumeResponse{
				VolumeResponseInlineRecords: []*models.Volume{volume},
				NumRecords:                  new(int64(1)),
			}
			setHTTPResponseHeader(w, http.StatusOK)
			assert.NoError(t, json.NewEncoder(w).Encode(response))
		}))
		defer server.Close()

		rs := newRestClient(server.Listener.Addr().String(), server.Client())
		require.NotNil(t, rs)

		err := rs.VolumeSetAutosizePolicy(ctx, volumeName, "", grow)
		assert.EqualError(t, err, "could not find volume uuid with name vol1")
	})

	t.Run("uuid lookup failure", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet || r.URL.Path != "/api/storage/volumes" {
				t.Errorf("lookup failure should stop before volume modify: %s %s", r.Method, r.URL.RequestURI())
			}
			setHTTPResponseHeader(w, http.StatusInternalServerError)
			assert.NoError(t, json.NewEncoder(w).Encode(models.ErrorResponse{
				Error: &models.ReturnedError{Message: new("volume lookup failed")},
			}))
		}))
		defer server.Close()

		rs := newRestClient(server.Listener.Addr().String(), server.Client())
		require.NotNil(t, rs)

		err := rs.VolumeSetAutosizePolicy(ctx, volumeName, "", grow)
		assert.ErrorContains(t, err, "volume lookup failed")
	})

	t.Run("conversion overflow", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			t.Errorf("overflow should fail before volume modify: %s %s", r.Method, r.URL.RequestURI())
		}))
		defer server.Close()

		rs := newRestClient(server.Listener.Addr().String(), server.Client())
		require.NotNil(t, rs)

		err := rs.VolumeSetAutosizePolicy(ctx, volumeName, suppliedUUID, VolumeAutosizePolicy{
			Mode:             VolumeAutosizeModeGrow,
			MaximumSizeBytes: math.MaxUint64,
		})
		assert.ErrorContains(t, err, "convert autosize maximum to int64")
	})

	t.Run("volume modify failure", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(mockResourceNotFound))
		defer server.Close()

		rs := newRestClient(server.Listener.Addr().String(), server.Client())
		require.NotNil(t, rs)

		err := rs.VolumeSetAutosizePolicy(ctx, volumeName, suppliedUUID, grow)
		assert.Error(t, err)
	})

	t.Run("synchronous success", func(t *testing.T) {
		var body models.Volume
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPatch || r.URL.Path != "/api/storage/volumes/"+suppliedUUID {
				t.Errorf("unexpected request %s %s", r.Method, r.URL.RequestURI())
				mockResourceNotFound(w, r)
				return
			}
			assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			setHTTPResponseHeader(w, http.StatusOK)
			assert.NoError(t, json.NewEncoder(w).Encode(&models.VolumeJobLinkResponse{}))
		}))
		defer server.Close()

		rs := newRestClient(server.Listener.Addr().String(), server.Client())
		require.NotNil(t, rs)

		err := rs.VolumeSetAutosizePolicy(ctx, volumeName, suppliedUUID, grow)
		assert.NoError(t, err)
		require.NotNil(t, body.Autosize)
		assert.Equal(t, VolumeAutosizeModeGrow, *body.Autosize.Mode)
		assert.Equal(t, int64(85), *body.Autosize.GrowThreshold)
		assert.Equal(t, int64(4096), *body.Autosize.Maximum)
	})

	t.Run("accepted job polling", func(t *testing.T) {
		jobGets := 0
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodPatch && r.URL.Path == "/api/storage/volumes/"+suppliedUUID:
				mockRequestAccepted(w, r)
			case r.Method == http.MethodGet && r.URL.Path == "/api/cluster/jobs/1234":
				jobGets++
				mockJobResponse(w, r)
			default:
				t.Errorf("unexpected request %s %s", r.Method, r.URL.RequestURI())
				mockResourceNotFound(w, r)
			}
		}))
		defer server.Close()

		rs := newRestClient(server.Listener.Addr().String(), server.Client())
		require.NotNil(t, rs)

		err := rs.VolumeSetAutosizePolicy(ctx, volumeName, suppliedUUID, grow)
		assert.NoError(t, err)
		assert.Positive(t, jobGets, "accepted modify should poll the job")
	})

	t.Run("unexpected response", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			t.Errorf("volume modify is stubbed: %s %s", r.Method, r.URL.RequestURI())
		}))
		defer server.Close()

		rs := newRestClient(server.Listener.Addr().String(), server.Client())
		require.NotNil(t, rs)
		rs.api.Storage = volumeModifyClient{
			modify: func(
				params *storage.VolumeModifyParams,
				_ runtime.ClientAuthInfoWriter,
				_ ...storage.ClientOption,
			) (*storage.VolumeModifyOK, *storage.VolumeModifyAccepted, error) {
				assert.Equal(t, suppliedUUID, params.UUID)
				require.NotNil(t, params.Info)
				require.NotNil(t, params.Info.Autosize)
				assert.Equal(t, VolumeAutosizeModeGrow, *params.Info.Autosize.Mode)
				return nil, nil, nil
			},
		}

		err := rs.VolumeSetAutosizePolicy(ctx, volumeName, suppliedUUID, grow)
		assert.EqualError(t, err, "unexpected response from volume modify")
	})
}

func getHttpServerPollCreateContainerJob(
	mockPostRequest func(w http.ResponseWriter, r *http.Request),
	mockGetRequest func(w http.ResponseWriter, r *http.Request),
) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" && r.URL.Path == "/api/application/containers" {
			mockPostRequest(w, r)
		} else if r.Method == "GET" && r.URL.Path == "/api/cluster/jobs/1234" {
			mockJobResponse(w, r)
		} else if r.Method == "GET" && r.URL.Path == "/api/storage/volumes" {
			mockGetRequest(w, r)
		} else {
			mockResourceNotFound(w, r)
		}
	}))
}

func TestOntapREST_VolumeCreateBalanced(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockRequestAccepted, false},
		{"BackendReturnError", mockResourceNotFound, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			encrypt := true
			server := getHttpServerPollCreateContainerJob(test.mockFunction, mockGetVolumeResponse)
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			volumeUUID, err := rs.VolumeCreateBalanced(ctx, "fakeVolume", "1g", "spaceReserve",
				"fakeSnapshotPolicy", "---rwxr-xr-x", "", "fake-exportpolicy", "unix", "fake-tier",
				"comment", QosPolicyGroup{Name: "qosPolicy", Kind: QosPolicyGroupKind}, &encrypt, 0, false)
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not create a balanced volume")
				assert.NotEmpty(t, volumeUUID, "balanced volume create should return the UUID from its visibility GET")
			} else {
				assert.Error(t, err, "balanced volume created")
			}
			server.Close()
		})
	}
}

func TestCreateApplicationContainerByStyle_Success(t *testing.T) {
	encrypt := true
	server := getHttpServerPollCreateContainerJob(mockRequestAccepted, mockGetVolumeResponse)
	rs := newRestClient(server.Listener.Addr().String(), server.Client())
	assert.NotNil(t, rs)
	defer server.Close()

	err := rs.createApplicationContainerByStyle(ctx, "fakeVolume", 1073741824, "none",
		"fakeSnapshotPolicy", "---rwxr-xr-x", "", "fake-exportpolicy", "unix", "fake-tier",
		"comment", QosPolicyGroup{Name: "qosPolicy", Kind: QosPolicyGroupKind}, &encrypt, 10, false,
		models.VolumeStyleFlexvol)
	assert.NoError(t, err, "expected container create to succeed")
}

func TestCreateApplicationContainerByStyle_FlexgroupStyle(t *testing.T) {
	encrypt := true
	server := getHttpServerPollCreateContainerJob(mockRequestAccepted, mockGetVolumeResponse)
	rs := newRestClient(server.Listener.Addr().String(), server.Client())
	assert.NotNil(t, rs)
	defer server.Close()

	err := rs.createApplicationContainerByStyle(ctx, "fakeVolume", 1073741824, "none",
		"fakeSnapshotPolicy", "---rwxr-xr-x", "", "fake-exportpolicy", "unix", "fake-tier",
		"comment", QosPolicyGroup{Name: "qosPolicy", Kind: QosPolicyGroupKind}, &encrypt, 10, false,
		models.VolumeStyleFlexgroup)
	assert.NoError(t, err, "expected container create with flexgroup style to succeed")
}

func TestCreateApplicationContainerByStyle_DPVolume(t *testing.T) {
	encrypt := false
	server := getHttpServerPollCreateContainerJob(mockRequestAccepted, mockGetVolumeResponse)
	rs := newRestClient(server.Listener.Addr().String(), server.Client())
	assert.NotNil(t, rs)
	defer server.Close()

	err := rs.createApplicationContainerByStyle(ctx, "fakeVolume", 1073741824, "none",
		"fakeSnapshotPolicy", "", "", "", "", "",
		"", QosPolicyGroup{Kind: InvalidQosPolicyGroupKind}, &encrypt, NumericalValueNotSet, true,
		models.VolumeStyleFlexvol)
	assert.NoError(t, err, "expected container create for DP volume to succeed")
}

func TestCreateApplicationContainerByStyle_InvalidUnixPermissions(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(mockRequestAccepted))
	rs := newRestClient(server.Listener.Addr().String(), server.Client())
	assert.NotNil(t, rs)
	defer server.Close()

	err := rs.createApplicationContainerByStyle(ctx, "fakeVolume", 1073741824, "none",
		"fakeSnapshotPolicy", "invalidUnixPermission", "", "fake-exportpolicy", "unix", "",
		"", QosPolicyGroup{Kind: InvalidQosPolicyGroupKind}, nil, NumericalValueNotSet, false,
		models.VolumeStyleFlexvol)
	assert.Error(t, err, "expected error for invalid unix permissions")
	assert.Contains(t, err.Error(), "cannot process unix permissions")
}

func TestCreateApplicationContainerByStyle_EncryptNil(t *testing.T) {
	server := getHttpServerPollCreateContainerJob(mockRequestAccepted, mockGetVolumeResponse)
	rs := newRestClient(server.Listener.Addr().String(), server.Client())
	assert.NotNil(t, rs)
	defer server.Close()

	err := rs.createApplicationContainerByStyle(ctx, "fakeVolume", 1073741824, "none",
		"fakeSnapshotPolicy", "", "", "", "", "",
		"", QosPolicyGroup{Kind: InvalidQosPolicyGroupKind}, nil, NumericalValueNotSet, false,
		models.VolumeStyleFlexvol)
	assert.NoError(t, err, "expected container create with nil encrypt to succeed")
}

func TestCreateApplicationContainerByStyle_NoNASOptions(t *testing.T) {
	server := getHttpServerPollCreateContainerJob(mockRequestAccepted, mockGetVolumeResponse)
	rs := newRestClient(server.Listener.Addr().String(), server.Client())
	assert.NotNil(t, rs)
	defer server.Close()

	err := rs.createApplicationContainerByStyle(ctx, "fakeVolume", 1073741824, "none",
		"", "", "", "", "", "",
		"", QosPolicyGroup{Kind: InvalidQosPolicyGroupKind}, nil, NumericalValueNotSet, false,
		models.VolumeStyleFlexvol)
	assert.NoError(t, err, "expected container create with no NAS options to succeed")
}

func TestCreateApplicationContainerByStyle_WithTieringPolicy(t *testing.T) {
	server := getHttpServerPollCreateContainerJob(mockRequestAccepted, mockGetVolumeResponse)
	rs := newRestClient(server.Listener.Addr().String(), server.Client())
	assert.NotNil(t, rs)
	defer server.Close()

	err := rs.createApplicationContainerByStyle(ctx, "fakeVolume", 1073741824, "none",
		"", "", "", "", "", "auto",
		"", QosPolicyGroup{Kind: InvalidQosPolicyGroupKind}, nil, NumericalValueNotSet, false,
		models.VolumeStyleFlexvol)
	assert.NoError(t, err, "expected container create with tiering policy to succeed")
}

func TestCreateApplicationContainerByStyle_BackendError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(mockResourceNotFound))
	rs := newRestClient(server.Listener.Addr().String(), server.Client())
	assert.NotNil(t, rs)
	defer server.Close()

	err := rs.createApplicationContainerByStyle(ctx, "fakeVolume", 1073741824, "none",
		"fakeSnapshotPolicy", "", "", "", "", "",
		"", QosPolicyGroup{Kind: InvalidQosPolicyGroupKind}, nil, NumericalValueNotSet, false,
		models.VolumeStyleFlexvol)
	assert.Error(t, err, "expected error from backend")
}

func TestCreateApplicationContainerByStyle_NilAcceptedResponse(t *testing.T) {
	// Return 200 OK (not 202 Accepted) so the client gets nil for the accepted response
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		setHTTPResponseHeader(w, http.StatusOK)
		json.NewEncoder(w).Encode("")
	}))
	rs := newRestClient(server.Listener.Addr().String(), server.Client())
	assert.NotNil(t, rs)
	defer server.Close()

	err := rs.createApplicationContainerByStyle(ctx, "fakeVolume", 1073741824, "none",
		"", "", "", "", "", "",
		"", QosPolicyGroup{Kind: InvalidQosPolicyGroupKind}, nil, NumericalValueNotSet, false,
		models.VolumeStyleFlexvol)
	assert.Error(t, err, "expected error for nil accepted response")
}

func TestCreateApplicationContainerByStyle_WithQoSPolicy(t *testing.T) {
	server := getHttpServerPollCreateContainerJob(mockRequestAccepted, mockGetVolumeResponse)
	rs := newRestClient(server.Listener.Addr().String(), server.Client())
	assert.NotNil(t, rs)
	defer server.Close()

	err := rs.createApplicationContainerByStyle(ctx, "fakeVolume", 1073741824, "none",
		"", "---rwxr-xr-x", "", "default", "unix", "",
		"test comment", QosPolicyGroup{Name: "myQos", Kind: QosPolicyGroupKind}, nil, 5, false,
		models.VolumeStyleFlexvol)
	assert.NoError(t, err, "expected container create with QoS policy to succeed")
}

func TestCreateApplicationContainerByStyle_WithSnapshotReserve(t *testing.T) {
	server := getHttpServerPollCreateContainerJob(mockRequestAccepted, mockGetVolumeResponse)
	rs := newRestClient(server.Listener.Addr().String(), server.Client())
	assert.NotNil(t, rs)
	defer server.Close()

	err := rs.createApplicationContainerByStyle(ctx, "fakeVolume", 1073741824, "none",
		"daily", "", "", "", "", "",
		"", QosPolicyGroup{Kind: InvalidQosPolicyGroupKind}, nil, 20, false,
		models.VolumeStyleFlexvol)
	assert.NoError(t, err, "expected container create with snapshot reserve to succeed")
}

func TestOntapRESTVolumeList(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockGetVolumeResponse, false},
		{"BackendReturnError", mockResourceNotFound, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			fields := []string{
				"type", "size", "comment", "aggregates", "nas", "guarantee",
				"snapshot_policy", "snapshot_directory_access_enabled",
				"space.snapshot.used", "space.snapshot.reserve_percent",
			}
			volume, err := rs.VolumeList(ctx, "fakeVolume", fields)
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not get a volume")
				assert.Equal(t, "fakeVolume", *volume.Payload.VolumeResponseInlineRecords[0].Name)
				assert.Equal(t, "fakeUUID", *volume.Payload.VolumeResponseInlineRecords[0].UUID)
				assert.Equal(t, int64(1073741824), *volume.Payload.VolumeResponseInlineRecords[0].Size)
				assert.Equal(t, "rw", *volume.Payload.VolumeResponseInlineRecords[0].Type)
				assert.Equal(t, int64(777), *volume.Payload.VolumeResponseInlineRecords[0].Nas.UnixPermissions)
				assert.Equal(t, "fakeAggr", *volume.Payload.VolumeResponseInlineRecords[0].
					VolumeInlineAggregates[0].Name)

			} else {
				assert.Error(t, err, "get the volume")
			}
			server.Close()
		})
	}
}

func TestOntapREST_VolumeExists(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockGetVolumeResponse, false},
		{"BackendReturnError", mockResourceNotFound, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			volumePresent, err := rs.VolumeExists(ctx, "fakeVolume")
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not get a volume")
				assert.Equal(t, true, volumePresent)
			} else {
				assert.Error(t, err, "get the volume")
			}
			server.Close()
		})
	}
}

func TestOntapREST_VolumeGetByName(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockGetVolumeResponse, false},
		{"BackendReturnError", mockResourceNotFound, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			fields := []string{"size", "type", "nas.unix_permissions", "aggregates"}
			volume, err := rs.VolumeGetByName(ctx, "fakeVolume", fields)

			if !test.isErrorExpected {
				assert.NoError(t, err, "could not get a volume")
				assert.Equal(t, "fakeVolume", *volume.Name)
				assert.Equal(t, "fakeUUID", *volume.UUID)
				assert.Equal(t, int64(1073741824), *volume.Size)
				assert.Equal(t, "rw", *volume.Type)
				assert.Equal(t, int64(777), *volume.Nas.UnixPermissions)
				assert.Equal(t, "fakeAggr", *volume.VolumeInlineAggregates[0].Name)
			} else {
				assert.Error(t, err, "get the volume")
			}
			server.Close()
		})
	}
}

func TestOntapREST_VolumeMount(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockGetVolumeResponseAccepted, false},
		{"BackendReturnError", mockResourceNotFound, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			err := rs.VolumeMount(ctx, "fakeVolume", "/fakeVolume")
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not mount a volume")
			} else {
				assert.Error(t, err, "volume mounted")
			}
			server.Close()
		})
	}
}

func TestOntapREST_VolumeRename(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockGetVolumeResponseAccepted, false},
		{"BackendReturnError", mockResourceNotFound, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			err := rs.VolumeRename(ctx, "fakeVolume", "fake-policy")
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not rename a volume")
			} else {
				assert.Error(t, err, "volume renamed")
			}
			server.Close()
		})
	}
}

func TestOntapREST_VolumeModifyExportPolicy(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockGetVolumeResponseAccepted, false},
		{"BackendReturnError", mockResourceNotFound, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			err := rs.VolumeModifyExportPolicy(ctx, "fakeVolume", "", "fake-policy")
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not update export policy on volume")
			} else {
				assert.Error(t, err, "the the volume volume export policy")
			}
			server.Close()
		})
	}
}

func TestOntapREST_VolumeSize(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockGetVolumeResponse, false},
		{"BackendReturnError", mockResourceNotFound, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			size, err := rs.VolumeSize(ctx, "fakeVolume")
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not get size on volume")
				assert.Equal(t, uint64(1073741824), size)
			} else {
				assert.Error(t, err, "get the volume size")
			}
			server.Close()
		})
	}
}

func TestOntapRestVolumeUsedSize(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"GetVolume", mockGetVolumeResponse, false},
		{"GetVolumeBackendReturnError", mockResourceNotFound, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			size, err := rs.VolumeUsedSize(ctx, "fakeVolume")
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not get used size on volume")
				assert.Equal(t, 1073741824, size)
			} else {
				assert.Error(t, err, "get the volume used size")
			}
			server.Close()
		})
	}
}

func TestOntapREST_VolumeSetSize(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockGetVolumeResponseAccepted, false},
		{"BackendReturnError", mockResourceNotFound, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			err := rs.VolumeSetSize(ctx, "fakeVolume", "1073741824")
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not modify size on volume")
			} else {
				assert.Error(t, err, "size updated on volume")
			}
			server.Close()
		})
	}
}

func TestOntapREST_VolumeModifyUnixPermissions(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockGetVolumeResponseAccepted, false},
		{"BackendReturnError", mockResourceNotFound, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			err := rs.VolumeModifyUnixPermissions(ctx, "fakeVolume", "", "---rwxr-xrwx")
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not modify unix permission on volume")
			} else {
				assert.Error(t, err, "unix permission updated on volume")
			}
			server.Close()
		})
	}
}

func TestOntapREST_VolumeSetComment(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockGetVolumeResponseAccepted, false},
		{"BackendReturnError", mockResourceNotFound, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			err := rs.VolumeSetComment(ctx, "fakeVolume", "", "newVolumeComment")
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not modify comment on volume")
			} else {
				assert.Error(t, err, "comment updated on volume")
			}
			server.Close()
		})
	}
}

// TestOntapREST_VolumeModifyByUUIDSkipsNameLookup checks that UUID-addressed modifies never look the volume
// up by name, so a lagging name index cannot target the wrong volume.
func TestOntapREST_VolumeModifyByUUIDSkipsNameLookup(t *testing.T) {
	const volumeUUID = "11111111-1111-1111-1111-111111111111"

	tests := []struct {
		name       string
		modify     func(rs *RestClient) error
		assertBody func(t *testing.T, body models.Volume)
	}{
		{
			name: "export policy",
			modify: func(rs *RestClient) error {
				return rs.VolumeModifyExportPolicy(ctx, "fakeVolume", volumeUUID, "empty-policy")
			},
			assertBody: func(t *testing.T, body models.Volume) {
				require.NotNil(t, body.Nas)
				require.NotNil(t, body.Nas.ExportPolicy)
				require.NotNil(t, body.Nas.ExportPolicy.Name)
				assert.Equal(t, "empty-policy", *body.Nas.ExportPolicy.Name)
			},
		},
		{
			name: "unix permissions",
			modify: func(rs *RestClient) error {
				return rs.VolumeModifyUnixPermissions(ctx, "fakeVolume", volumeUUID, "755")
			},
			assertBody: func(t *testing.T, body models.Volume) {
				require.NotNil(t, body.Nas)
				require.NotNil(t, body.Nas.UnixPermissions)
				assert.Equal(t, int64(755), *body.Nas.UnixPermissions)
			},
		},
		{
			name: "comment",
			modify: func(rs *RestClient) error {
				return rs.VolumeSetComment(ctx, "fakeVolume", volumeUUID, "clone-comment")
			},
			assertBody: func(t *testing.T, body models.Volume) {
				require.NotNil(t, body.Comment)
				assert.Equal(t, "clone-comment", *body.Comment)
			},
		},
		{
			name: "snapshot directory access",
			modify: func(rs *RestClient) error {
				return rs.VolumeModifySnapshotDirectoryAccess(ctx, "fakeVolume", volumeUUID, false)
			},
			assertBody: func(t *testing.T, body models.Volume) {
				require.NotNil(t, body.SnapshotDirectoryAccessEnabled)
				assert.False(t, *body.SnapshotDirectoryAccessEnabled)
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var body models.Volume
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodPatch && r.URL.Path == "/api/storage/volumes/"+volumeUUID:
					assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
					mockRequestAccepted(w, r)
				case r.Method == http.MethodGet && r.URL.Path == "/api/cluster/jobs/1234":
					mockJobResponse(w, r)
				default:
					t.Errorf("uuid modify must not look the volume up by name: %s %s", r.Method, r.URL.RequestURI())
					mockResourceNotFound(w, r)
				}
			}))
			defer server.Close()

			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			require.NotNil(t, rs)

			assert.NoError(t, test.modify(rs))
			test.assertBody(t, body)
		})
	}

	t.Run("stale uuid returns the REST error", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPatch || r.URL.Path != "/api/storage/volumes/"+volumeUUID {
				t.Errorf("unexpected request %s %s", r.Method, r.URL.RequestURI())
			}
			mockResourceNotFound(w, r)
		}))
		defer server.Close()

		rs := newRestClient(server.Listener.Addr().String(), server.Client())
		require.NotNil(t, rs)

		err := rs.VolumeModifyExportPolicy(ctx, "fakeVolume", volumeUUID, "empty-policy")
		require.Error(t, err)
		assert.NotContains(t, err.Error(), "could not find volume uuid with name")
	})
}

func TestOntapREST_VolumeSetQosPolicyGroupName(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockGetVolumeResponseAccepted, false},
		{"BackendReturnError", mockResourceNotFound, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			err := rs.VolumeSetQosPolicyGroupName(ctx, "fakeVolume", QosPolicyGroup{Name: "qosPolicy", Kind: QosPolicyGroupKind})
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not modify qos policy on volume")
			} else {
				assert.Error(t, err, "qos policy updated")
			}
			server.Close()
		})
	}
}

func TestOntapREST_VolumeCloneSplitStart(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockGetVolumeResponseAccepted, false},
		{"BackendReturnError", mockResourceNotFound, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			err := rs.VolumeCloneSplitStart(ctx, "fakeVolume")
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not clone the volume")
			} else {
				assert.Error(t, err, "volume cloned")
			}
			server.Close()
		})
	}
}

func TestOntapREST_VolumeDestroy(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockGetVolumeResponseAccepted, false},
		{"BackendReturnError", mockResourceNotFound, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			err := rs.VolumeDestroy(ctx, "fakeVolume", false)
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not delete the volume")
			} else {
				assert.Error(t, err, "volume deleted")
			}
			server.Close()
		})
	}
}

func getHttpServerPollCreateVolumeJob(
	mockPostRequest func(w http.ResponseWriter, r *http.Request),
	mockGetRequest func(w http.ResponseWriter, r *http.Request),
) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" && r.URL.Path == "/api/storage/volumes" {
			mockPostRequest(w, r)
		} else if r.Method == "GET" && r.URL.Path == "/api/cluster/jobs/1234" {
			mockJobResponse(w, r)
		} else if r.Method == "GET" && r.URL.Path == "/api/storage/volumes" {
			mockGetRequest(w, r)
		} else {
			mockResourceNotFound(w, r)
		}
	}))
}

func TestOntapREST_FlexGroupCreate(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockRequestAccepted, false},
		{"BackendReturnError", mockResourceNotFound, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := getHttpServerPollCreateVolumeJob(test.mockFunction, mockGetVolumeResponse)
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			volumeParam := &storage.VolumeCollectionGetParams{}
			volumeParam.Context = ctx

			err := rs.FlexGroupCreate(ctx, "fakeVolume", 1073741824, []string{"aggr1"}, "spaceReserve",
				"fakeSnapshotPolicy", "---rwxr-xr-x", "", "fake-exportpolicy", "unix", "fake-tier",
				"comment", QosPolicyGroup{Name: "qosPolicy", Kind: QosPolicyGroupKind}, new(true), 0)
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not create a flexgroup volume")
			} else {
				assert.Error(t, err, "flexgroup volume created")
			}
			server.Close()
		})
	}
}

func TestOntapREST_FlexGroupCreateBalanced(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockRequestAccepted, false},
		{"BackendReturnError", mockResourceNotFound, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			encrypt := true
			server := getHttpServerPollCreateContainerJob(test.mockFunction, mockGetVolumeResponse)
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			err := rs.FlexGroupCreateBalanced(ctx, "fakeVolume", 1073741824, "spaceReserve",
				"fakeSnapshotPolicy", "---rwxr-xr-x", "", "fake-exportpolicy", "unix", "fake-tier",
				"comment", QosPolicyGroup{Name: "qosPolicy", Kind: QosPolicyGroupKind}, &encrypt, 0)
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not create a balanced flexgroup volume")
			} else {
				assert.Error(t, err, "balanced flexgroup volume created")
			}
			server.Close()
		})
	}
}

func TestOntapREST_PollJobSuccess(t *testing.T) {
	server := getHttpServerPollCreateVolumeJob(mockRequestAccepted, mockGetVolumeResponse)
	rs := newRestClient(server.Listener.Addr().String(), server.Client())
	assert.NotNil(t, rs)

	jobLink := models.JobLink{UUID: new(strfmt.UUID("1234"))}
	jobResponse := models.JobLinkResponse{Job: &jobLink}

	err := rs.PollJobStatus(ctx, &jobResponse)
	assert.NoError(t, err, "Poll job failed")
	server.Close()
}

func TestOntapREST_PollJobFailed(t *testing.T) {
	tests := []struct {
		name            string
		isErrorExpected bool
	}{
		{"JobIsEmpty", true},
		{"JobUUIDEmpty", true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(mockJobResponse))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			jobResponse := models.JobLinkResponse{}
			if test.name == "JobUUIDEmpty" {
				jobResponse = models.JobLinkResponse{Job: &models.JobLink{}}
			}

			err := rs.PollJobStatus(ctx, &jobResponse)
			assert.Error(t, err, "job or job uuid is not empty")
			server.Close()
		})
	}
}

func TestOntapREST_FlexgroupCloneSplitStart(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockGetVolumeResponseAccepted, false},
		{"BackendReturnError", mockResourceNotFound, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			err := rs.FlexgroupCloneSplitStart(ctx, "fakeVolume")
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not split clone a flexgroup volume")
			} else {
				assert.Error(t, err, "split clone a flexgroup volume")
			}
			server.Close()
		})
	}
}

func TestOntapREST_FlexGroupDestroy(t *testing.T) {
	type parameters struct {
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}
	tests := map[string]parameters{
		"happy path": {
			mockFunction:    mockGetVolumeResponseAccepted,
			isErrorExpected: false,
		},
		"backend returns error": {
			mockFunction:    mockResourceNotFound,
			isErrorExpected: true,
		},
		"numRecords Field is nil": {
			mockFunction:    mockGetVolumeResponseNumRecordsNil,
			isErrorExpected: false,
		},
		"error deleting flexgroup": {
			mockFunction:    mockModifyFailed,
			isErrorExpected: true,
		},
	}
	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(params.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			err := rs.FlexGroupDestroy(ctx, "fakeVolume", false)
			if !params.isErrorExpected {
				assert.NoError(t, err, "could not delete a flexgroup volume")
			} else {
				assert.Error(t, err, "delete a flexgroup volume")
			}
			server.Close()
		})
	}
}

func TestOntapREST_FlexGroupExists(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockGetVolumeResponse, false},
		{"BackendReturnError", mockResourceNotFound, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			volumePresent, err := rs.FlexGroupExists(ctx, "fakeVolume")
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not get a flexgroup volume")
				assert.Equal(t, true, volumePresent)
			} else {
				assert.Error(t, err, "get a flexgroup volume")
			}
			server.Close()
		})
	}
}

func TestOntapREST_FlexGroupSize(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockGetVolumeResponse, false},
		{"BackendReturnError", mockResourceNotFound, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			size, err := rs.FlexGroupSize(ctx, "fakeVolume")
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not get size on flexgroup volume")
				assert.Equal(t, uint64(1073741824), size)
			} else {
				assert.Error(t, err, "get the size  on the flexgroup volume")
			}
			server.Close()
		})
	}
}

func TestOntapREST_FlexGroupUsedSize(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockGetVolumeResponse, false},
		{"BackendReturnError", mockResourceNotFound, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			size, err := rs.FlexGroupUsedSize(ctx, "fakeVolume")
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not get used size on flexgroup volume")
				assert.Equal(t, 1073741824, size)
			} else {
				assert.Error(t, err, "get the used size  on the flexgroup volume")
			}
			server.Close()
		})
	}
}

func TestOntapREST_FlexGroupSetSize(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockGetVolumeResponseAccepted, false},
		{"BackendReturnError", mockResourceNotFound, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			err := rs.FlexGroupSetSize(ctx, "fakeVolume", "1073741824")
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not update size on flexgroup volume")
			} else {
				assert.Error(t, err, "update the size on the flexgroup volume")
			}
			server.Close()
		})
	}
}

func TestOntapREST_FlexGroupQosPolicyGroupName(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockGetVolumeResponseAccepted, false},
		{"BackendReturnError", mockResourceNotFound, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			err := rs.FlexgroupSetQosPolicyGroupName(ctx, "fakeVolume", QosPolicyGroup{Name: "qosPolicy", Kind: QosPolicyGroupKind})
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not update a qos policy on flexgroup volume")
			} else {
				assert.Error(t, err, "update a qos policy  on the flexgroup volume")
			}
			server.Close()
		})
	}
}

func TestOntapREST_FlexGroupVolumeDisableSnapshotDirectoryAccess(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockGetVolumeResponseAccepted, false},
		{"BackendReturnError", mockResourceNotFound, true},
		{"NumRecordsFieldNil", mockGetVolumeResponseNumRecordsNil, true},
		{"UUIDNil", mockGetVolumeResponseUUIDNil, true},
		{"VolumeDisableSnapshotDirectoryAccess_Fail", mockModifyFailed, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			err := rs.FlexGroupVolumeModifySnapshotDirectoryAccess(ctx, "fakeVolume", false)
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not disable snapshot dir access on flexgroup volume")
			} else {
				assert.Error(t, err, "disable the snapshot dir access on the flexgroup volume")
			}
			server.Close()
		})
	}
}

func TestOntapREST_FlexGroupModifyUnixPermissions(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockGetVolumeResponseAccepted, false},
		{"BackendReturnError", mockResourceNotFound, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			err := rs.FlexGroupModifyUnixPermissions(ctx, "fakeVolume", "---rwxr-xrwx")
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not update the unix permission on flexgroup volume")
			} else {
				assert.Error(t, err, "update the unix permission on the flexgroup volume")
			}
			server.Close()
		})
	}
}

func TestOntapREST_FlexGroupSetComment(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockGetVolumeResponseAccepted, false},
		{"BackendReturnError", mockResourceNotFound, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			err := rs.FlexGroupSetComment(ctx, "fakeVolume", "newVolumeComment")
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not update the comment on flexgroup volume")
			} else {
				assert.Error(t, err, "update the comment on the flexgroup volume")
			}
			server.Close()
		})
	}
}

func TestOntapREST_FlexGroupGetByName(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockGetVolumeResponse, false},
		{"BackendReturnError", mockResourceNotFound, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			fields := []string{
				"type", "size", "comment", "aggregates", "nas", "guarantee", "snapshot_policy",
				"snapshot_directory_access_enabled", "space.snapshot.used", "space.snapshot.reserve_percent",
			}
			volume, err := rs.FlexGroupGetByName(ctx, "fakeVolume", fields)
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not get the flexgroup volume")
				assert.Equal(t, "fakeVolume", *volume.Name)
				assert.Equal(t, "fakeUUID", *volume.UUID)
				assert.Equal(t, int64(1073741824), *volume.Size)
				assert.Equal(t, "rw", *volume.Type)
				assert.Equal(t, int64(777), *volume.Nas.UnixPermissions)
				assert.Equal(t, "fakeAggr", *volume.VolumeInlineAggregates[0].Name)
			} else {
				assert.Error(t, err, "get the flexgroup volume")
			}
			server.Close()
		})
	}
}

func TestOntapREST_FlexGroupGetAll(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockGetVolumeResponse, false},
		{"BackendReturnError", mockResourceNotFound, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			fields := []string{
				"type", "size", "comment", "aggregates", "nas", "guarantee",
				"snapshot_policy", "snapshot_directory_access_enabled",
				"space.snapshot.used", "space.snapshot.reserve_percent",
			}
			volume, err := rs.FlexGroupGetAll(ctx, "fakeVolume", fields)
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not get the flexgroup volume")
				assert.Equal(t, "fakeVolume", *volume.Payload.VolumeResponseInlineRecords[0].Name)
				assert.Equal(t, "fakeUUID", *volume.Payload.VolumeResponseInlineRecords[0].UUID)
				assert.Equal(t, int64(1073741824), *volume.Payload.VolumeResponseInlineRecords[0].Size)
				assert.Equal(t, "rw", *volume.Payload.VolumeResponseInlineRecords[0].Type)
				assert.Equal(t, int64(777), *volume.Payload.VolumeResponseInlineRecords[0].Nas.UnixPermissions)
				assert.Equal(t, "fakeAggr", *volume.Payload.VolumeResponseInlineRecords[0].
					VolumeInlineAggregates[0].Name)
			} else {
				assert.Error(t, err, "get the flexgroup volume")
			}
			server.Close()
		})
	}
}

func TestOntapREST_FlexGroupMount(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockGetVolumeResponseAccepted, false},
		{"BackendReturnError", mockResourceNotFound, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			err := rs.FlexGroupMount(ctx, "fakeVolume", "/fakeVolume")
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not mount the flexgroup")
			} else {
				assert.Error(t, err, "mount the flexgroup")
			}
			server.Close()
		})
	}
}

func TestOntapREST_FlexGroupUnmount(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockGetVolumeResponseAccepted, false},
		{"BackendReturnError", mockResourceNotFound, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			err := rs.FlexgroupUnmount(ctx, "fakeVolume")
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not unmount the flexgroup")
			} else {
				assert.Error(t, err, "unmount the flexgroup")
			}
			server.Close()
		})
	}
}

func TestOntapREST_FlexGroupModifyExportPolicy(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockGetVolumeResponseAccepted, false},
		{"BackendReturnError", mockResourceNotFound, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			err := rs.FlexgroupModifyExportPolicy(ctx, "fakeVolume", "fake-policy")
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not modify flexgroup")
			} else {
				assert.Error(t, err, "modified flexgroup")
			}
			server.Close()
		})
	}
}

func TestOntapREST_VolumeListByAttrs(t *testing.T) {
	volumeName := "fakeVolume"
	volumeUUID := "fakeUUID"
	volumeType := "rw"
	aggregates := "fakeAggr"
	comment := ""
	path := "/fakeVolume"
	unixPermission := "---rwxr-xr--"
	exportPolicy := "fakeExportPolicy"
	size := "1073741824"
	snapshotPolicy := "fakeSnapshotPolicy"
	snapshotDir := false
	server := httptest.NewServer(http.HandlerFunc(mockGetVolumeResponse))
	rs := newRestClient(server.Listener.Addr().String(), server.Client())
	assert.NotNil(t, rs)

	volume := Volume{
		AccessType:        volumeType,
		Aggregates:        []string{aggregates},
		Comment:           comment,
		Encrypt:           new(false),
		ExportPolicy:      exportPolicy,
		JunctionPath:      path,
		Name:              volumeName,
		Qos:               QosPolicyGroup{Name: "qosPolicy", Kind: QosPolicyGroupKind},
		SecurityStyle:     "unix",
		Size:              size,
		SnapshotDir:       new(snapshotDir),
		SnapshotPolicy:    snapshotPolicy,
		SnapshotReserve:   0,
		SnapshotSpaceUsed: 1073741810,
		SpaceReserve:      "spaceReserve",
		TieringPolicy:     "fakeTieringPolicy",
		UnixPermissions:   unixPermission,
		UUID:              volumeUUID,
		DPVolume:          true,
	}

	volumeParam := &storage.VolumeCollectionGetParams{}
	volumeParam.Context = ctx
	volumes, err := rs.VolumeListByAttrs(ctx, &volume, []string{""})
	assert.NoError(t, err)
	assert.Equal(t, volumeName, *volumes.Payload.VolumeResponseInlineRecords[0].Name)

	volumes, err = rs.VolumeListByAttrs(ctx, &Volume{}, []string{""})
	assert.NoError(t, err)
	server.Close()
}

func TestOntapREST_VolumeListByAttrs_PolicyFilters(t *testing.T) {
	tests := []struct {
		name         string
		volume       Volume
		wantSnapshot string
	}{
		{
			name: "snapshot policy expanded in query",
			volume: Volume{
				SnapshotPolicy: "default",
			},
			wantSnapshot: "default|default-DR",
		},
		{
			name: "DR suffix snapshot policy expanded in query",
			volume: Volume{
				SnapshotPolicy: "default-DR",
			},
			wantSnapshot: "default-DR|default",
		},
		{
			name:         "empty snapshot policy uses wildcard filter",
			volume:       Volume{},
			wantSnapshot: "*",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var gotSnapshot string

			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet && r.URL.Path == "/api/storage/volumes" {
					gotSnapshot = r.URL.Query().Get("snapshot_policy.name")

					setHTTPResponseHeader(w, http.StatusOK)
					_ = json.NewEncoder(w).Encode(models.VolumeResponse{
						NumRecords:                  new(int64(0)),
						VolumeResponseInlineRecords: []*models.Volume{},
					})
					return
				}
				mockGetVolumeResponse(w, r)
			}))
			defer server.Close()

			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			_, err := rs.VolumeListByAttrs(ctx, &tt.volume, []string{""})
			assert.NoError(t, err)
			assert.Equal(t, tt.wantSnapshot, gotSnapshot)
		})
	}
}

func getQtree() models.Qtree {
	qtreeExportPolicy := models.QtreeInlineExportPolicy{Name: new("fake-export-policy")}
	qtreeSVM := models.QtreeInlineSvm{Name: new("svm1")}
	qtreeVolume := models.QtreeInlineVolume{Name: new("vol1"), UUID: new("vol1UUID")}

	return models.Qtree{
		ID:              new(int64(1)),
		Name:            new("qtree_vol1"),
		SecurityStyle:   new(models.SecurityStyleUnix),
		UnixPermissions: new(int64(777)),
		ExportPolicy:    &qtreeExportPolicy,
		Svm:             &qtreeSVM,
		Volume:          &qtreeVolume,
	}
}

func mockQtreeJobResponse(w http.ResponseWriter, r *http.Request) {
	jobLink := models.Job{UUID: new(strfmt.UUID("1234")), State: new(models.JobStateSuccess)}
	setHTTPResponseHeader(w, http.StatusOK)
	json.NewEncoder(w).Encode(jobLink)
}

func mockQtreeResourceNotFound(w http.ResponseWriter, r *http.Request) {
	setHTTPResponseHeader(w, http.StatusNotFound)
	json.NewEncoder(w).Encode("")
}

func mockQtreeResponse(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case "POST", "DELETE", "PATCH":
		jobLink := models.JobLink{UUID: new(strfmt.UUID("1234"))}
		jobResponse := models.JobLinkResponse{Job: &jobLink}
		setHTTPResponseHeader(w, http.StatusAccepted)
		json.NewEncoder(w).Encode(jobResponse)
	case "GET":
		if r.URL.Path == "/api/cluster/jobs/1234" {
			mockQtreeJobResponse(w, r)
		} else {
			qtreeResponse := &models.QtreeResponse{
				QtreeResponseInlineRecords: []*models.Qtree{new(getQtree())},
				NumRecords:                 new(int64(1)),
			}
			setHTTPResponseHeader(w, http.StatusOK)
			json.NewEncoder(w).Encode(qtreeResponse)
		}
	}
}

func mockQtreeOKResponse(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case "POST", "DELETE", "PATCH":
		setHTTPResponseHeader(w, http.StatusOK)
	case "GET":
		if r.URL.Path == "/api/cluster/jobs/1234" {
			mockQtreeJobResponse(w, r)
		} else {
			qtreeResponse := &models.QtreeResponse{
				QtreeResponseInlineRecords: []*models.Qtree{new(getQtree())},
				NumRecords:                 new(int64(1)),
			}
			setHTTPResponseHeader(w, http.StatusOK)
			json.NewEncoder(w).Encode(qtreeResponse)
		}
	}
}

func mockQtreeCreatedResponse(w http.ResponseWriter, r *http.Request) {
	setHTTPResponseHeader(w, http.StatusCreated)
}

func mockJobResponseFailure(w http.ResponseWriter, r *http.Request) {
	jobLink := models.JobLink{UUID: new(strfmt.UUID("1234"))}
	jobResponse := models.JobLinkResponse{Job: &jobLink}
	setHTTPResponseHeader(w, http.StatusInternalServerError)
	json.NewEncoder(w).Encode(jobResponse)
}

func mockQtreeResponseFailure(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case "PATCH", "POST", "DELETE":
		mockJobResponseFailure(w, r)
	case "GET":
		qtreeResponse := &models.QtreeResponse{
			QtreeResponseInlineRecords: []*models.Qtree{new(getQtree())},
			NumRecords:                 new(int64(1)),
		}
		setHTTPResponseHeader(w, http.StatusOK)
		json.NewEncoder(w).Encode(qtreeResponse)
	}
}

func mockQtreeResponseNumRecordsMoreThanOne(w http.ResponseWriter, r *http.Request) {
	qtreeResponse := &models.QtreeResponse{
		QtreeResponseInlineRecords: []*models.Qtree{new(getQtree()), nil},
	}
	setHTTPResponseHeader(w, http.StatusOK)
	json.NewEncoder(w).Encode(qtreeResponse)
}

func mockQtreeResponseNumRecordsNil(w http.ResponseWriter, r *http.Request) {
	qtreeResponse := &models.QtreeResponse{}
	setHTTPResponseHeader(w, http.StatusOK)
	json.NewEncoder(w).Encode(qtreeResponse)
}

func mockQtreeResponseUUIDNil(w http.ResponseWriter, r *http.Request) {
	qtree := getQtree()
	qtree.ID = nil
	qtreeResponse := &models.QtreeResponse{
		QtreeResponseInlineRecords: []*models.Qtree{&qtree},
	}
	setHTTPResponseHeader(w, http.StatusOK)
	json.NewEncoder(w).Encode(qtreeResponse)
}

func mockQtreeResponseVolumeUUIdNil(w http.ResponseWriter, r *http.Request) {
	qtree := getQtree()
	qtree.Volume.UUID = nil
	qtreeResponse := &models.QtreeResponse{
		QtreeResponseInlineRecords: []*models.Qtree{&qtree},
	}
	setHTTPResponseHeader(w, http.StatusOK)
	json.NewEncoder(w).Encode(qtreeResponse)
}

func getQuotaRule() *models.QuotaRuleResponse {
	quotaVolume := models.QuotaRuleInlineVolume{Name: new("quotaVolumeName")}
	quotaQtree := models.QuotaRuleInlineQtree{Name: new("quotaQtree")}
	quotaSpace := models.QuotaRuleInlineSpace{HardLimit: new(int64(1073741810))}
	quotaRule := models.QuotaRule{
		Volume: &quotaVolume, Qtree: &quotaQtree, Space: &quotaSpace,
		UUID: new("QuotaUUID"),
	}
	quotaRuleResponseInlineRecords := []*models.QuotaRule{&quotaRule}
	return &models.QuotaRuleResponse{
		QuotaRuleResponseInlineRecords: quotaRuleResponseInlineRecords,
		NumRecords:                     new(int64(1)),
	}
}

func mockQuotaRuleResponse(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/api/cluster/jobs/1234" {
		mockQtreeJobResponse(w, r)
	} else if r.Method == "PATCH" || r.Method == "POST" {
		jobLink := models.JobLink{UUID: new(strfmt.UUID("1234"))}
		jobResponse := models.JobLinkResponse{Job: &jobLink}
		setHTTPResponseHeader(w, http.StatusAccepted)
		json.NewEncoder(w).Encode(jobResponse)
	} else {
		quotaRuleResponse := getQuotaRule()
		setHTTPResponseHeader(w, http.StatusOK)
		json.NewEncoder(w).Encode(quotaRuleResponse)
	}
}

func mockQuotaRuleOKResponse(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/api/cluster/jobs/1234" {
		mockQtreeJobResponse(w, r)
	} else if r.Method == "PATCH" || r.Method == "POST" {
		setHTTPResponseHeader(w, http.StatusOK)
	} else {
		quotaRuleResponse := getQuotaRule()
		setHTTPResponseHeader(w, http.StatusOK)
		json.NewEncoder(w).Encode(quotaRuleResponse)
	}
}

func mockQuotaRuleCreatedResponse(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/api/cluster/jobs/1234" {
		mockQtreeJobResponse(w, r)
	} else if r.Method == "PATCH" || r.Method == "POST" {
		setHTTPResponseHeader(w, http.StatusCreated)
	} else {
		quotaRuleResponse := getQuotaRule()
		setHTTPResponseHeader(w, http.StatusOK)
		json.NewEncoder(w).Encode(quotaRuleResponse)
	}
}

func mockQuotaRuleResponseFailure(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/api/cluster/jobs/1234" {
		mockQtreeJobResponse(w, r)
	} else {
		switch r.Method {
		case "PATCH", "POST":
			mockJobResponseFailure(w, r)
		default:
			quotaRuleResponse := getQuotaRule()
			setHTTPResponseHeader(w, http.StatusOK)
			json.NewEncoder(w).Encode(quotaRuleResponse)
		}
	}
}

func mockQuotaRuleResponseUUIDNil(w http.ResponseWriter, r *http.Request) {
	quotaRuleResponse := getQuotaRule()
	// Backend return UUID Nil in response.
	quotaRuleResponse.QuotaRuleResponseInlineRecords[0].UUID = nil
	setHTTPResponseHeader(w, http.StatusOK)
	json.NewEncoder(w).Encode(quotaRuleResponse)
}

func mockQtreeListResponse(hasNextLink bool, w http.ResponseWriter, r *http.Request) {
	var hrefLink *models.QtreeResponseInlineLinks
	if hasNextLink {
		hrefLink = &models.QtreeResponseInlineLinks{
			Next: &models.Href{Href: new("/api/storage/qtrees")},
		}
	}

	qtreeResponse := &models.QtreeResponse{
		QtreeResponseInlineRecords: []*models.Qtree{new(getQtree())},
		NumRecords:                 new(int64(1)),
		Links:                      hrefLink,
	}

	setHTTPResponseHeader(w, http.StatusOK)
	json.NewEncoder(w).Encode(qtreeResponse)
}

func mockQtreeListResponseQtreeExists(hasNextLink bool, w http.ResponseWriter, r *http.Request) {
	var hrefLink *models.QtreeResponseInlineLinks
	if hasNextLink {
		hrefLink = &models.QtreeResponseInlineLinks{
			Next: &models.Href{Href: new("/api/storage/qtrees")},
		}
	}

	qtreeResponse := &models.QtreeResponse{
		QtreeResponseInlineRecords: []*models.Qtree{new(getQtree())},
		NumRecords:                 new(int64(1)),
		Links:                      hrefLink,
	}

	if !hasNextLink {
		// Terminal page of a paged response: no further records.
		qtreeResponse.NumRecords = new(int64(0))
		qtreeResponse.QtreeResponseInlineRecords = nil
	}
	setHTTPResponseHeader(w, http.StatusOK)
	json.NewEncoder(w).Encode(qtreeResponse)
}

func mockQtreeListResponseVolumeNil(hasNextLink bool, w http.ResponseWriter, r *http.Request) {
	qtree := getQtree()
	qtree.Volume = nil
	var hrefLink *models.QtreeResponseInlineLinks
	if hasNextLink {
		hrefLink = &models.QtreeResponseInlineLinks{
			Next: &models.Href{Href: new("/api/storage/qtrees")},
		}
	}

	qtreeResponse := &models.QtreeResponse{
		QtreeResponseInlineRecords: []*models.Qtree{&qtree},
		NumRecords:                 new(int64(1)),
		Links:                      hrefLink,
	}

	if !hasNextLink {
		qtreeResponse.NumRecords = new(int64(0))
	}
	setHTTPResponseHeader(w, http.StatusOK)
	json.NewEncoder(w).Encode(qtreeResponse)
}

func mockQtreeListResponseInternalError(hasNextLink bool, w http.ResponseWriter, r *http.Request) {
	var hrefLink *models.QtreeResponseInlineLinks
	sc := http.StatusInternalServerError
	if hasNextLink {
		hrefLink = &models.QtreeResponseInlineLinks{
			Next: &models.Href{Href: new("/api/storage/qtrees")},
		}
		sc = http.StatusOK
	}

	qtreeResponse := &models.QtreeResponse{
		QtreeResponseInlineRecords: []*models.Qtree{new(getQtree())},
		NumRecords:                 new(int64(1)),
		Links:                      hrefLink,
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(sc)
	json.NewEncoder(w).Encode(qtreeResponse)
}

func mockQtreeListResponseNumRecordsNil(hasNextLink bool, w http.ResponseWriter, r *http.Request) {
	var hrefLink *models.QtreeResponseInlineLinks
	if hasNextLink {
		hrefLink = &models.QtreeResponseInlineLinks{
			Next: &models.Href{Href: new("/api/storage/qtrees")},
		}
	}

	qtreeResponse := &models.QtreeResponse{
		QtreeResponseInlineRecords: []*models.Qtree{new(getQtree())},
		Links:                      hrefLink,
	}

	setHTTPResponseHeader(w, http.StatusOK)
	json.NewEncoder(w).Encode(qtreeResponse)
}

func TestOntapREST_QtreeCreate(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		unixPermission  string
		isErrorExpected bool
	}{
		{"PositiveTest", mockQtreeResponse, "---rwxr--rwx", false},
		{"PositiveTestSync", mockQtreeCreatedResponse, "---rwxr--rwx", false},
		{"UnixPermissionValueInvalid", mockQtreeResponse, "invalidValue", true},
		{"NegativeTest_BackendReturnError", mockQtreeResourceNotFound, "---rwxr--rwx", true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			err := rs.QtreeCreate(ctx, "qtree_vol1", "vol1", test.unixPermission, "fake-export-policy", "unix",
				"qosPolicy")
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not create qtree by name")
			} else {
				assert.Error(t, err, "Qtree created")
			}
			server.Close()
		})
	}
}

func TestOntapREST_QtreeGetByPath(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockQtreeResponse, false},
		{"NegativeTest_BackendReturnError", mockQtreeResourceNotFound, true},
		{"ResponseContainMoreThanOneRecord", mockQtreeResponseNumRecordsMoreThanOne, true},
		{"NumRecordsFieldNilInResponse", mockQtreeResponseNumRecordsNil, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			qtree, err := rs.QtreeGetByPath(ctx, "/vol1/qtree_vol1", []string{""})
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not get qtree by name")
				assert.Equal(t, "qtree_vol1", *qtree.Name)
			} else {
				assert.Error(t, err, "Get qtree by name")
			}
			server.Close()
		})
	}
}

func TestOntapREST_QtreeRename(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockQtreeResponse, false},
		{"PositiveTestSync", mockQtreeOKResponse, false},
		{"ResposeContainUUIDNil", mockQtreeResponseUUIDNil, true},
		{"ResposeContainVolumeIdNil", mockQtreeResponseVolumeUUIdNil, true},
		{"NegativeTest_BackendReturnError", mockQtreeResourceNotFound, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			err := rs.QtreeRename(ctx, "/vol1/qtree_vol1", "/vol2/qtree_vol2")
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not delete the rename")
			} else {
				assert.Error(t, err, "qtree renamed")
			}
			server.Close()
		})
	}
}

func TestOntapQtree_DestroyAsync(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockQtreeResponse, false},
		{"PositiveTestSync", mockQtreeOKResponse, false},
		{"NegativeTest_BackendReturnError", mockQtreeResourceNotFound, true},
		{"ResposeContainUUIDNil", mockQtreeResponseUUIDNil, true},
		{"ResposeContainVolumeIdNil", mockQtreeResponseVolumeUUIdNil, true},
		{"DeleteFail", mockQtreeResponseFailure, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var requests []struct {
				Method string
				Path   string
			}
			var mu sync.Mutex
			handler := func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				requests = append(requests, struct {
					Method string
					Path   string
				}{Method: r.Method, Path: r.URL.Path})
				mu.Unlock()
				test.mockFunction(w, r)
			}

			server := httptest.NewServer(http.HandlerFunc(handler))

			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			err := rs.QtreeDestroyAsync(ctx, "/vol1/qtree_vol1", false)
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not delete the qtree")
				mu.Lock()
				assert.Len(t, requests, 2, "expected exactly 2 requests (qtree lookup + delete); job poll would add GET to cluster/jobs")
				for _, req := range requests {
					assert.NotRegexp(t, `.*/cluster/jobs/.*`, req.Path,
						"must not poll job endpoint when qtree delete returns 202 Accepted; got %s %s", req.Method, req.Path)
				}
				mu.Unlock()
			} else {
				assert.Error(t, err, "qtree deleted")
			}

			server.Close()
		})
	}
}

func TestOntapREST_QtreeList(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(hasNextLink bool, w http.ResponseWriter, r *http.Request)
		isNegativeTest  bool
		isErrorExpected bool
	}{
		{"PositiveTest", mockQtreeListResponse, false, false},
		{"NumRecordsFieldNil", mockQtreeListResponseNumRecordsNil, false, false},
		{"HrefSecondGetCallFail", mockQtreeListResponseInternalError, false, true},
		{"NegativeTest_BackendReturnError", mockInternalServerError, true, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := getHttpServer(test.isNegativeTest, test.mockFunction)
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			fields := []string{"name", "volume"}
			qtree, err := rs.QtreeList(ctx, "qtree_", "volume_", fields)
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not get the qtree list")
				assert.Equal(t, "qtree_vol1", *qtree.Payload.QtreeResponseInlineRecords[0].Name)
			} else {
				assert.Error(t, err, "get the qtree list")
			}
			server.Close()
		})
	}
}

func TestOntapREST_QtreeGetByName(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockQtreeResponse, false},
		{"NegativeTest_BackendReturnError", mockQtreeResourceNotFound, true},
		{"NumRecordsFieldNil", mockQtreeResponseNumRecordsNil, true},
		{"NumRecordsMoreThanOne", mockQtreeResponseNumRecordsMoreThanOne, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			qtree, err := rs.QtreeGetByName(ctx, "qtree_", "volume_")
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not get the qtree by name")
				assert.Equal(t, "qtree_vol1", *qtree.Name)
			} else {
				assert.Error(t, err, "get the qtree by name")
			}
			server.Close()
		})
	}
}

func TestOntapREST_QtreeCount(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(hasNextLink bool, w http.ResponseWriter, r *http.Request)
		isNegativeTest  bool
		isErrorExpected bool
		expectedCount   int
	}{
		{"PositiveTest", mockQtreeListResponse, false, false, 1},
		{"CheckQtreeExists", mockQtreeListResponseQtreeExists, false, false, 0},
		{"NumRecordsFieldNilInResponse", mockQtreeListResponseNumRecordsNil, false, false, 0},
		{"HrefSecondGetCallFail", mockQtreeListResponseInternalError, false, true, 0},
		{"NegativeTest_BackendReturnError", mockInternalServerError, true, true, 0},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := getHttpServer(test.isNegativeTest, test.mockFunction)
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			qtreeCount, err := rs.QtreeCount(ctx, "qtree_")
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not get the count of qtree")
				assert.Equal(t, test.expectedCount, qtreeCount)
			} else {
				assert.Error(t, err, "get the count of qtree")
			}
			server.Close()
		})
	}
}

func TestOntapREST_QtreeExists(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(hasNextLink bool, w http.ResponseWriter, r *http.Request)
		isNegativeTest  bool
		qtreeExists     bool
		isErrorExpected bool
	}{
		{"PositiveTest", mockQtreeListResponseQtreeExists, false, true, false},
		{"NumRecordsFieldNilInResponse", mockQtreeListResponseNumRecordsNil, false, false, false},
		{"HrefSecondGetCallFail", mockQtreeListResponseInternalError, false, false, true},
		{"ParentVolumeNil", mockQtreeListResponseVolumeNil, false, false, false},
		{"NegativeTest_BackendReturnError", mockInternalServerError, true, false, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := getHttpServer(test.isNegativeTest, test.mockFunction)
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			qtreeExist, _, err := rs.QtreeExists(ctx, "qtree_", "vol1")
			if !test.isErrorExpected {
				assert.NoError(t, err, "qtree does not exists")
				assert.Equal(t, test.qtreeExists, qtreeExist)
			} else {
				assert.Error(t, err, "qtree exists")
			}
			server.Close()
		})
	}
}

func TestOntapREST_QtreeExists_WildcardPrefixMatch(t *testing.T) {
	// When the caller passes a wildcard volume pattern, QtreeExists must NOT send a
	// server-side volume.name filter (which triggers the slow RDB epoch-lock scan) and
	// must instead match the Flexvol prefix in memory.

	t.Run("unique qtree in matching flexvol", func(t *testing.T) {
		handler := func(w http.ResponseWriter, r *http.Request) {
			assert.Empty(t, r.URL.Query().Get("volume.name"),
				"wildcard pattern must not send a server-side volume.name filter")

			matching := getQtree() // volume "vol1"
			resp := &models.QtreeResponse{
				QtreeResponseInlineRecords: []*models.Qtree{&matching},
				NumRecords:                 new(int64(1)),
			}
			setHTTPResponseHeader(w, http.StatusOK)
			json.NewEncoder(w).Encode(resp)
		}
		server := httptest.NewServer(http.HandlerFunc(handler))
		defer server.Close()
		rs := newRestClient(server.Listener.Addr().String(), server.Client())
		assert.NotNil(t, rs)

		exists, flexvol, err := rs.QtreeExists(ctx, "qtree_vol1", "vol*")
		assert.NoError(t, err)
		assert.True(t, exists, "qtree with matching Flexvol prefix should be found")
		assert.Equal(t, "vol1", flexvol)
	})

	t.Run("qtree in unmanaged volume is ignored", func(t *testing.T) {
		// If the same qtree name also exists in a FlexVol outside the managed prefix,
		// it is ignored — the driver only cares about its own volumes.
		handler := func(w http.ResponseWriter, r *http.Request) {
			assert.Empty(t, r.URL.Query().Get("volume.name"))

			matching := getQtree() // volume "vol1"
			otherName := "other_vol"
			otherUUID := "otherUUID"
			nonMatching := getQtree()
			nonMatching.Volume = &models.QtreeInlineVolume{Name: &otherName, UUID: &otherUUID}

			resp := &models.QtreeResponse{
				QtreeResponseInlineRecords: []*models.Qtree{&matching, &nonMatching},
				NumRecords:                 new(int64(2)),
			}
			setHTTPResponseHeader(w, http.StatusOK)
			json.NewEncoder(w).Encode(resp)
		}
		server := httptest.NewServer(http.HandlerFunc(handler))
		defer server.Close()
		rs := newRestClient(server.Listener.Addr().String(), server.Client())
		assert.NotNil(t, rs)

		exists, flexvol, err := rs.QtreeExists(ctx, "qtree_vol1", "vol*")
		assert.NoError(t, err)
		assert.True(t, exists, "qtree in managed Flexvol should be found")
		assert.Equal(t, "vol1", flexvol)
	})
}

func TestOntapREST_QtreeGet(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockQtreeResponse, false},
		{"NegativeTest_BackendReturnError", mockQtreeResourceNotFound, true},
		{"NumRecordsFieldNilInResponse", mockQtreeResponseNumRecordsNil, true},
		{"NumRecordsMoreThanOne", mockQtreeResponseNumRecordsMoreThanOne, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			qtree, err := rs.QtreeGet(ctx, "qtree_", "vol1")
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not get the qtree")
				assert.Equal(t, "qtree_vol1", *qtree.Name)
			} else {
				assert.Error(t, err, "get the qtree")
			}
			server.Close()
		})
	}
}

func TestOntapREST_QtreeGetAll(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(hasNextLink bool, w http.ResponseWriter, r *http.Request)
		isNegativeTest  bool
		isErrorExpected bool
	}{
		{"PositiveTest", mockQtreeListResponse, false, false},
		{"NumRecordsFieldNilInResponse", mockQtreeListResponseNumRecordsNil, false, false},
		{"HrefSecondGetCallFail", mockQtreeListResponseInternalError, false, true},
		{"NegativeTest_BackendReturnError", mockInternalServerError, true, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := getHttpServer(test.isNegativeTest, test.mockFunction)
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			qtree, err := rs.QtreeGetAll(ctx, "volume_")
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not get all qtree")
				assert.Equal(t, "qtree_vol1", *qtree.Payload.QtreeResponseInlineRecords[0].Name)
			} else {
				assert.Error(t, err, "get all the qtree")
			}
			server.Close()
		})
	}
}

func TestOntapREST_QtreeModifyExportPolicy(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockQtreeResponse, false},
		{"PositiveTestSync", mockQtreeOKResponse, false},
		{"NegativeTest_BackendReturnError", mockQtreeResourceNotFound, true},
		{"UUIDNilInResponse", mockQtreeResponseUUIDNil, true},
		{"ParentVolumeIdNil", mockQtreeResponseVolumeUUIdNil, true},
		{"ModifyOperationFail", mockQtreeResponseFailure, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			err := rs.QtreeModifyExportPolicy(ctx, "qtree_vol1", "volume_", "fake-exportpolicy")
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not modify export policy")
			} else {
				assert.Error(t, err, "modified export policy")
			}
			server.Close()
		})
	}
}

func mockQuotaResourceNotFound(w http.ResponseWriter, r *http.Request) {
	setHTTPResponseHeader(w, http.StatusNotFound)
	json.NewEncoder(w).Encode("")
}

func TestOntapRest_QuotaOn(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockQuotaRuleResponse, false},
		{"NegativeTest_BackendReturnError", mockQuotaResourceNotFound, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			err := rs.QuotaOn(ctx, "fakeVolume")
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not enable quota")
			} else {
				assert.Error(t, err, "quota enabled")
			}
			server.Close()
		})
	}
}

func TestOntapRest_QuotaOff(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockQuotaRuleResponse, false},
		{"NegativeTest_BackendReturnError", mockQuotaResourceNotFound, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			err := rs.QuotaOff(ctx, "fakeVolume")
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not disable quota")
			} else {
				assert.Error(t, err, "quota enabled")
			}
			server.Close()
		})
	}
}

func TestOntapREST_QuotaModify(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockQuotaRuleResponse, false},
		{"PositiveTestSync", mockQuotaRuleOKResponse, false},
		{"NegativeTest_BackendReturnError", mockQuotaResourceNotFound, true},
		{"QuotaModifyFailed", mockQuotaRuleResponseFailure, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			err := rs.quotaModify(ctx, "qtree_vol1", true)
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not modify Quota")
			} else {
				assert.Error(t, err, "modified Quota")
			}
			server.Close()
		})
	}
}

func TestOntapRest_QuotaSetEntry(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		diskLimit       string
		isErrorExpected bool
	}{
		{"PositiveTest", mockQuotaRuleResponse, "1073741810", false},
		{"PositiveTestSync", mockQuotaRuleOKResponse, "1073741810", false},
		{"NegativeTest_BackendReturnError", mockQuotaResourceNotFound, "1073741810", true},
		{"UUIDNilInResponse", mockQuotaRuleResponseUUIDNil, "1073741810", true},
		{"ModifyQuotaRuleFail_DiskLimitNotEmpty", mockQuotaRuleResponseFailure, "1073741810", true},
		{"ModifyQuotaRuleFail_DiskLimitEmpty", mockQuotaRuleResponseFailure, "", true},
		{"ModifyQuotaRuleFail_InvalidDiskLimit", mockQuotaRuleResponseFailure, "invalid_disk_limit", true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			err := rs.QuotaSetEntry(ctx, "qtree_vol1", "fakeVolume", "user", test.diskLimit)
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not set the quota entry list")
			} else {
				assert.Error(t, err, "set the quota entry list")
			}
			server.Close()
		})
	}
}

func TestOntapRest_QuotaAddEntry(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		diskLimit       string
		isErrorExpected bool
	}{
		{"PositiveTest", mockQuotaRuleResponse, "1073741810", false},
		{"PositiveTestSync", mockQuotaRuleCreatedResponse, "1073741810", false},
		{"InvalidDiskLimit", mockQuotaRuleResponse, "invalidValue", true},
		{"NegativeTest_BackendReturnError", mockQuotaResourceNotFound, "1073741810", true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			err := rs.QuotaAddEntry(ctx, "qtree_vol1", "fakeVolume", "user", test.diskLimit)
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not add the quota entry list")
			} else {
				assert.Error(t, err, "add the quota entry list")
			}
			server.Close()
		})
	}
}

func mockQuotaRuleListResponse(hasNextLink bool, w http.ResponseWriter, r *http.Request) {
	var hrefLink *models.QuotaRuleResponseInlineLinks
	if hasNextLink {
		hrefLink = &models.QuotaRuleResponseInlineLinks{
			Next: &models.Href{Href: new("/api/storage/quota/rules")},
		}
	}

	quotaRuleResponse := getQuotaRule()
	quotaRuleResponse.Links = hrefLink

	setHTTPResponseHeader(w, http.StatusOK)
	json.NewEncoder(w).Encode(quotaRuleResponse)
}

func mockQuotaRuleListResponseInternalError(hasNextLink bool, w http.ResponseWriter, r *http.Request) {
	var hrefLink *models.QuotaRuleResponseInlineLinks
	sc := http.StatusInternalServerError
	if hasNextLink {
		hrefLink = &models.QuotaRuleResponseInlineLinks{
			Next: &models.Href{Href: new("/api/storage/quota/rules")},
		}
		sc = http.StatusOK
	}

	quotaRuleResponse := getQuotaRule()
	quotaRuleResponse.Links = hrefLink

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(sc)
	json.NewEncoder(w).Encode(quotaRuleResponse)
}

func mockQuotaRuleListResponseNumRecordsNil(hasNextLink bool, w http.ResponseWriter, r *http.Request) {
	var hrefLink *models.QuotaRuleResponseInlineLinks
	if hasNextLink {
		hrefLink = &models.QuotaRuleResponseInlineLinks{
			Next: &models.Href{Href: new("/api/storage/quota/rules")},
		}
	}

	quotaRuleResponse := getQuotaRule()
	quotaRuleResponse.NumRecords = nil
	quotaRuleResponse.Links = hrefLink

	setHTTPResponseHeader(w, http.StatusOK)
	json.NewEncoder(w).Encode(quotaRuleResponse)
}

func TestOntapRest_QuotaEntryList(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(hasNextLink bool, w http.ResponseWriter, r *http.Request)
		isNegativeTest  bool
		isErrorExpected bool
	}{
		{"PositiveTest", mockQuotaRuleListResponse, false, false},
		{"NumRecordsFieldNilInResponse", mockQuotaRuleListResponseNumRecordsNil, false, false},
		{"HrefSecondGetCallFail", mockQuotaRuleListResponseInternalError, false, true},
		{"NegativeTest_BackendReturnError", mockInternalServerError, true, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := getHttpServer(test.isNegativeTest, test.mockFunction)
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			quotaRule, err := rs.QuotaEntryList(ctx, "qtree_vol1")
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not get the quota entry list")
				assert.Equal(t, "quotaVolumeName", *quotaRule.Payload.QuotaRuleResponseInlineRecords[0].Volume.Name)
			} else {
				assert.Error(t, err, "get the quota entry list")
			}
			server.Close()
		})
	}
}

func TestOntapRest_QuotaGetEntry(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(hasNextLink bool, w http.ResponseWriter, r *http.Request)
		isNegativeTest  bool
		isErrorExpected bool
	}{
		{"PositiveTest", mockQuotaRuleListResponse, false, true},
		{"NumRecordsFieldNilInResponse", mockQuotaRuleListResponseNumRecordsNil, false, false},
		{"HrefSecondCallFail", mockQuotaRuleListResponseInternalError, false, true},
		{"NegativeTest_BackendReturnError", mockInternalServerError, true, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := getHttpServer(test.isNegativeTest, test.mockFunction)
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			quotaRule, err := rs.QuotaGetEntry(ctx, "quotaVolumeName", "qtree_vol1", "user")
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not get the quota entry list")
				assert.Equal(t, "quotaVolumeName", *quotaRule.Volume.Name)
			} else {
				assert.Error(t, err, "get the quota entry list")
			}
			server.Close()
		})
	}
}

func mockSnapMirrorRelationshipResponse(w http.ResponseWriter, r *http.Request) {
	snapMirrorRelationshipResponse := &models.SnapmirrorRelationshipResponse{
		SnapmirrorRelationshipResponseInlineRecords: []*models.SnapmirrorRelationship{
			{
				Destination: &models.SnapmirrorEndpoint{
					Path: new("svm0:vol1"),
					Svm: &models.SnapmirrorEndpointInlineSvm{
						Name: new("svm0"),
					},
				},
				Source: &models.SnapmirrorSourceEndpoint{
					Path: new("svm1:vol1"),
					Svm: &models.SnapmirrorSourceEndpointInlineSvm{
						Name: new("svm0"),
					},
				},
				UUID: new(strfmt.UUID("1")),
			},
			{},
			{
				Destination: &models.SnapmirrorEndpoint{},
				Source:      &models.SnapmirrorSourceEndpoint{},
			},
			{
				Destination: &models.SnapmirrorEndpoint{Path: new("svm0")},
				Source:      &models.SnapmirrorSourceEndpoint{Path: new("svm1:vol1")},
			},
		},
	}

	if r.URL.Path == "/api/cluster/jobs/1234" {
		mockQtreeJobResponse(w, r)
	} else {
		switch r.Method {
		case "PATCH", "DELETE":
			jobLink := models.JobLink{UUID: new(strfmt.UUID("1234"))}
			jobResponse := models.JobLinkResponse{Job: &jobLink}
			setHTTPResponseHeader(w, http.StatusAccepted)
			json.NewEncoder(w).Encode(jobResponse)
		case "POST":
			if r.URL.Path == "/api/snapmirror/relationships" {
				jobLink := models.JobLink{UUID: new(strfmt.UUID("1234"))}
				jobResponse := models.JobLinkResponse{Job: &jobLink}
				setHTTPResponseHeader(w, http.StatusAccepted)
				json.NewEncoder(w).Encode(jobResponse)
			} else {
				setHTTPResponseHeader(w, http.StatusCreated)
				json.NewEncoder(w).Encode(snapMirrorRelationshipResponse)
			}
		default:
			setHTTPResponseHeader(w, http.StatusOK)
			json.NewEncoder(w).Encode(snapMirrorRelationshipResponse)
		}
	}
}

func mockSnapMirrorRelationshipResponseFailure(w http.ResponseWriter, r *http.Request) {
	snapMirrorRelationshipResponse := &models.SnapmirrorRelationshipResponse{
		SnapmirrorRelationshipResponseInlineRecords: []*models.SnapmirrorRelationship{
			{
				Destination: &models.SnapmirrorEndpoint{
					Path: new("svm0:vol1"),
					Svm: &models.SnapmirrorEndpointInlineSvm{
						Name: new("svm0"),
					},
				},
				Source: &models.SnapmirrorSourceEndpoint{
					Path: new("svm1:vol1"),
					Svm: &models.SnapmirrorSourceEndpointInlineSvm{
						Name: new("svm0"),
					},
				},
				UUID: new(strfmt.UUID("1")),
			},
			{},
			{
				Destination: &models.SnapmirrorEndpoint{},
				Source:      &models.SnapmirrorSourceEndpoint{},
			},
			{
				Destination: &models.SnapmirrorEndpoint{Path: new("svm0")},
				Source:      &models.SnapmirrorSourceEndpoint{Path: new("svm1:vol1")},
			},
		},
	}

	if r.URL.Path == "/api/cluster/jobs/1234" {
		mockQtreeJobResponse(w, r)
	} else {
		switch r.Method {
		case "PATCH", "DELETE":
			jobLink := models.JobLink{UUID: new(strfmt.UUID("1234"))}
			jobResponse := models.JobLinkResponse{Job: &jobLink}
			setHTTPResponseHeader(w, http.StatusInternalServerError)
			json.NewEncoder(w).Encode(jobResponse)
		case "POST":
			if r.URL.Path == "/api/snapmirror/relationships" {
				jobLink := models.JobLink{UUID: new(strfmt.UUID("1234"))}
				jobResponse := models.JobLinkResponse{Job: &jobLink}
				setHTTPResponseHeader(w, http.StatusInternalServerError)
				json.NewEncoder(w).Encode(jobResponse)
			} else {
				setHTTPResponseHeader(w, http.StatusInternalServerError)
				json.NewEncoder(w).Encode(snapMirrorRelationshipResponse)
			}
		default:
			setHTTPResponseHeader(w, http.StatusOK)
			json.NewEncoder(w).Encode(snapMirrorRelationshipResponse)
		}
	}
}

func mockSnapMirrorRelationshipTransferResponseFailure(w http.ResponseWriter, r *http.Request) {
	snapmirrorTransferResponse := &models.SnapmirrorTransferResponse{
		SnapmirrorTransferResponseInlineRecords: []*models.SnapmirrorTransfer{
			{
				UUID: new(strfmt.UUID("1234567899")),
			},
		},
	}

	if r.URL.Path == "/api/cluster/jobs/1234" {
		mockQtreeJobResponse(w, r)
	} else {
		switch r.Method {
		case "PATCH", "DELETE":
			jobLink := models.JobLink{UUID: new(strfmt.UUID("1234"))}
			jobResponse := models.JobLinkResponse{Job: &jobLink}
			setHTTPResponseHeader(w, http.StatusInternalServerError)
			json.NewEncoder(w).Encode(jobResponse)
		case "POST":
			if r.URL.Path == "/api/snapmirror/relationships/1234/transfer" {
				jobLink := models.JobLink{UUID: new(strfmt.UUID("1234"))}
				jobResponse := models.JobLinkResponse{Job: &jobLink}
				setHTTPResponseHeader(w, http.StatusInternalServerError)
				json.NewEncoder(w).Encode(jobResponse)
			} else {
				setHTTPResponseHeader(w, http.StatusInternalServerError)
				json.NewEncoder(w).Encode(snapmirrorTransferResponse)
			}
		default:
			setHTTPResponseHeader(w, http.StatusOK)
			json.NewEncoder(w).Encode(snapmirrorTransferResponse)
		}
	}
}

func mockSnapMirrorRelationshipResponseEmptyValue(w http.ResponseWriter, r *http.Request) {
	snapMirrorRelationshipResponse := &models.SnapmirrorRelationshipResponse{
		SnapmirrorRelationshipResponseInlineRecords: []*models.SnapmirrorRelationship{
			{},
			{
				Destination: &models.SnapmirrorEndpoint{},
				Source:      &models.SnapmirrorSourceEndpoint{},
			},
			{
				Destination: &models.SnapmirrorEndpoint{Path: new("svm0")},
				Source:      &models.SnapmirrorSourceEndpoint{Path: new("svm1")},
			},
		},
	}
	setHTTPResponseHeader(w, http.StatusOK)
	json.NewEncoder(w).Encode(snapMirrorRelationshipResponse)
}

func mockSnapMirrorRelationshipResponseUUIDNil(w http.ResponseWriter, r *http.Request) {
	snapMirrorRelationshipResponse := &models.SnapmirrorRelationshipResponse{
		SnapmirrorRelationshipResponseInlineRecords: []*models.SnapmirrorRelationship{
			{
				Destination: &models.SnapmirrorEndpoint{
					Path: new("svm0:vol1"),
					Svm: &models.SnapmirrorEndpointInlineSvm{
						Name: new("svm0"),
					},
				},
				Source: &models.SnapmirrorSourceEndpoint{
					Path: new("svm1:vol1"),
					Svm: &models.SnapmirrorSourceEndpointInlineSvm{
						Name: new("svm0"),
					},
				},
				UUID: nil, // Test the use case where backend return UUID nil.
			},
		},
	}
	setHTTPResponseHeader(w, http.StatusOK)
	json.NewEncoder(w).Encode(snapMirrorRelationshipResponse)
}

func mockSnapMirrorRelationshipResponseSync(w http.ResponseWriter, r *http.Request) {
	snapMirrorRelationshipResponse := &models.SnapmirrorRelationshipResponse{
		SnapmirrorRelationshipResponseInlineRecords: []*models.SnapmirrorRelationship{
			{
				Destination: &models.SnapmirrorEndpoint{
					Path: new("svm0:vol1"),
					Svm: &models.SnapmirrorEndpointInlineSvm{
						Name: new("svm0"),
					},
				},
				Source: &models.SnapmirrorSourceEndpoint{
					Path: new("svm1:vol1"),
					Svm: &models.SnapmirrorSourceEndpointInlineSvm{
						Name: new("svm0"),
					},
				},
				Policy: &models.SnapmirrorRelationshipInlinePolicy{Type: new("sync")},
				UUID:   new(strfmt.UUID("1")),
			},
		},
	}
	setHTTPResponseHeader(w, http.StatusOK)
	json.NewEncoder(w).Encode(snapMirrorRelationshipResponse)
}

func TestOntapRestSnapmirrorCreate(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockSnapMirrorRelationshipResponse, false},
		{"NegativeTest_BackendReturnError", mockResourceNotFound, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			err := rs.SnapmirrorCreate(ctx, "vol1", "svm0", "vol1", "svm1", "fake-repPolicy", "fake-repSchedule")
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not create snap mirror")
			} else {
				assert.Error(t, err, "snap mirror created")
			}
			server.Close()
		})
	}
}

func TestOntapRest_SnapmirrorInitialize(t *testing.T) {
	tests := []struct {
		name             string
		mockFunction     func(w http.ResponseWriter, r *http.Request)
		localFlexVolName string
		isErrorExpected  bool
	}{
		{"PositiveTest", mockSnapMirrorRelationshipResponse, "vol1", false},
		{"EmptyResponse_volumeNamePassInInput", mockSnapMirrorRelationshipResponseEmptyValue, "vol1", true},
		{"EmptyResponse_volumeNameEmptyInInput", mockSnapMirrorRelationshipResponseEmptyValue, "", true},
		{"SnapmirrorInitializeFailed", mockSnapMirrorRelationshipResponseFailure, "vol1", true},
		{"UUIDNilInResponse", mockSnapMirrorRelationshipResponseUUIDNil, "vol1", true},
		{"NegativeTest_BackendReturnError", mockResourceNotFound, "vol1", true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			err := rs.SnapmirrorInitialize(ctx, test.localFlexVolName, "svm0", "vol1", "svm1")
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not initialize snap mirror")
			} else {
				assert.Error(t, err, "snap mirror initialized")
			}
			server.Close()
		})
	}
}

func TestOntapRest_SnapmirrorResync(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockSnapMirrorRelationshipResponse, false},
		{"UUIDNilInResponse", mockSnapMirrorRelationshipResponseUUIDNil, true},
		{"SnapMirrorRelationshipFailed", mockSnapMirrorRelationshipResponseFailure, true},
		{"SnapMirrorRelationshipSyncFailed", mockSnapMirrorRelationshipResponseSync, true},
		{"NegativeTest_BackendReturnError", mockResourceNotFound, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			err := rs.SnapmirrorResync(ctx, "vol1", "svm0", "vol1", "svm1")
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not resync snap mirror")
			} else {
				assert.Error(t, err, "snap mirror resynced")
			}
			server.Close()
		})
	}
}

func TestOntapRest_SnapmirrorBreak(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockSnapMirrorRelationshipResponse, false},
		{"UUIDNilInResponse", mockSnapMirrorRelationshipResponseUUIDNil, true},
		{"SnapMirrorRelationshipFailed", mockSnapMirrorRelationshipResponseFailure, true},
		{"NegativeTest_BackendReturnError", mockResourceNotFound, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			err := rs.SnapmirrorBreak(ctx, "vol1", "svm0", "vol1", "svm1", "snapshot0")
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not break snap mirror")
			} else {
				assert.Error(t, err, "snap mirror broke successfully")
			}
			server.Close()
		})
	}
}

func TestOntapRest_SnapmirrorQuiesce(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockSnapMirrorRelationshipResponse, false},
		{"UUIDNilInResponse", mockSnapMirrorRelationshipResponseUUIDNil, true},
		{"SnapMirrorRelationshipFailed", mockSnapMirrorRelationshipResponseFailure, true},
		{"NegativeTest_BackendReturnError", mockResourceNotFound, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			err := rs.SnapmirrorQuiesce(ctx, "vol1", "svm0", "vol1", "svm1")
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not quiesce snap mirror")
			} else {
				assert.Error(t, err, "snap mirror quiesced")
			}
			server.Close()
		})
	}
}

func TestOntapRest_SnapmirrorAbort(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockSnapMirrorRelationshipResponse, false},
		{"UUIDNilInResponse", mockSnapMirrorRelationshipResponseUUIDNil, true},
		{"SnapMirrorRelationshipTransferFailed", mockSnapMirrorRelationshipTransferResponseFailure, true},
		{"NegativeTest_BackendReturnError", mockResourceNotFound, true},
		{
			"NoActiveTransfer",
			mockJSONResponse(http.StatusOK, getSnapmirrorRelationshipResponse(new("svm1:vol1"), nil)),
			false,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			err := rs.SnapmirrorAbort(ctx, "vol1", "svm0", "vol1", "svm1")
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not abort snap mirror")
			} else {
				assert.Error(t, err, "snap mirror aborted")
			}
			server.Close()
		})
	}
}

func TestOntapRest_SnapmirrorRelease(t *testing.T) {
	tests := []struct {
		name              string
		mockFunction      func(w http.ResponseWriter, r *http.Request)
		sourceFlexVolName string
		isErrorExpected   bool
	}{
		{"PositiveTest", mockSnapMirrorRelationshipResponse, "vol1", false},
		{"ResponseIsEmpty_VolumeNameisNotEmpty", mockSnapMirrorRelationshipResponseEmptyValue, "vol1", true},
		{"ResponseIsEmpty_VolumeNameisEmpty", mockSnapMirrorRelationshipResponseEmptyValue, "", true},
		{"SnapMirrorRelationshipFailed", mockSnapMirrorRelationshipResponseFailure, "vol1", true},
		{"UUIDNilInResponse", mockSnapMirrorRelationshipResponseUUIDNil, "vol1", true},
		{"NegativeTest_BackendReturnError", mockResourceNotFound, "vol1", true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			err := rs.SnapmirrorRelease(ctx, test.sourceFlexVolName, "svm1")
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not release snap mirror")
			} else {
				assert.Error(t, err, "snap mirror released")
			}
			server.Close()
		})
	}
}

func TestOntapRest_SnapmirrorDeleteViaDestination(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockSnapMirrorRelationshipResponse, false},
		{"UUIDNilInResponse", mockSnapMirrorRelationshipResponseUUIDNil, true},
		{"SnapMirrorRelationshipFailed", mockSnapMirrorRelationshipResponseFailure, true},
		{"NegativeTest_BackendReturnError", mockResourceNotFound, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			err := rs.SnapmirrorDeleteViaDestination(ctx, "vol1", "svm1")
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not delete snap mirror via destination")
			} else {
				assert.Error(t, err, "snap mirror deleted")
			}
			server.Close()
		})
	}
}

func TestOntapRest_SnapmirrorDelete(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockSnapMirrorRelationshipResponse, false},
		{"UUIDNilInResponse", mockSnapMirrorRelationshipResponseUUIDNil, true},
		{"SnapMirrorRelationshipFailed", mockSnapMirrorRelationshipResponseFailure, true},
		{"NegativeTest_BackendReturnError", mockResourceNotFound, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			err := rs.SnapmirrorDelete(ctx, "vol1", "svm0", "vol1", "svm1")
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not delete snap mirror")
			} else {
				assert.Error(t, err, "snap mirror deleted")
			}
			server.Close()
		})
	}
}

func mockSnapMirrorPolicyResponse(w http.ResponseWriter, r *http.Request) {
	snapMirroePolicy := models.SnapmirrorPolicy{
		Name:                   new("snapPolicy"),
		CopyAllSourceSnapshots: new(false),
		SyncType:               new("sync_mirror"), Type: new("sync"),
	}
	snapmirrorPolicyRecords := []*models.SnapmirrorPolicy{&snapMirroePolicy}
	snapmirrorPolicyResponse := models.SnapmirrorPolicyResponse{SnapmirrorPolicyResponseInlineRecords: snapmirrorPolicyRecords}

	setHTTPResponseHeader(w, http.StatusOK)
	json.NewEncoder(w).Encode(snapmirrorPolicyResponse)
}

func TestOntapRest_SnapmirrorPolicyExists(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockSnapMirrorPolicyResponse, false},
		{"NegativeTest_BackendReturnError", mockResourceNotFound, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			policyExists, err := rs.SnapmirrorPolicyExists(ctx, "snapPolicy")
			if !test.isErrorExpected {
				assert.Equal(t, true, policyExists)
				assert.NoError(t, err, "snapmirror policy does not exists")
			} else {
				assert.Error(t, err, "snapmirror policy exists")
			}
			server.Close()
		})
	}
}

func TestOntapRest_SnapmirrorUpdate(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockSnapMirrorRelationshipResponse, false},
		{"UUIDNilInResponse", mockSnapMirrorRelationshipResponseUUIDNil, true},
		{"SnapMirrorRelationshipFailed", mockSnapMirrorRelationshipResponseFailure, true},
		{"NegativeTest_BackendReturnError", mockResourceNotFound, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			err := rs.SnapmirrorUpdate(ctx, "vol1", "svm0")
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not delete snap mirror")
			} else {
				assert.Error(t, err, "snap mirror deleted")
			}
			server.Close()
		})
	}
}

func mockSMBShareResponse(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case "POST":
		smShareCreateResponse := n_a_s.CifsShareCreateCreated{Location: "/"}
		setHTTPResponseHeader(w, http.StatusCreated)
		json.NewEncoder(w).Encode(smShareCreateResponse)
	case "DELETE":
		setHTTPResponseHeader(w, http.StatusOK)
		json.NewEncoder(w).Encode(nil)
	default:
		smbShareResponse := models.CifsShareResponse{
			CifsShareResponseInlineRecords: []*models.CifsShare{
				{
					Name: new("share"), Path: new("/"),
				},
			},
			NumRecords: new(int64(1)),
		}
		setHTTPResponseHeader(w, http.StatusOK)
		json.NewEncoder(w).Encode(smbShareResponse)
	}
}

func mockSMBShareResponseNumRecordsNil(w http.ResponseWriter, r *http.Request) {
	smbShareResponse := models.CifsShareResponse{
		CifsShareResponseInlineRecords: []*models.CifsShare{
			{
				Name: new("share"), Path: new("/"),
			},
		},
	}
	setHTTPResponseHeader(w, http.StatusOK)
	json.NewEncoder(w).Encode(smbShareResponse)
}

func mockSMBShareResourceNotFound(w http.ResponseWriter, r *http.Request) {
	setHTTPResponseHeader(w, http.StatusNotFound)
	json.NewEncoder(w).Encode("")
}

func mockSMBShareAccessControlResponse(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case "POST":
		// Mock response for creating SMB Share Access Control
		accessControlCreateResponse := n_a_s.CifsShareACLCreateCreated{Location: "/"}
		setHTTPResponseHeader(w, http.StatusCreated)
		json.NewEncoder(w).Encode(accessControlCreateResponse)
	case "DELETE":
		// Mock response for deleting SMB Share Access Control
		setHTTPResponseHeader(w, http.StatusOK)
		json.NewEncoder(w).Encode(nil)
	default:
		// Mock response for listing SMB Share Access Control
		smbShareACLResponse := models.CifsShareACLResponse{
			CifsShareACLResponseInlineRecords: []*models.CifsShareACL{
				{
					UserOrGroup: new("user1"),
					Permission:  new("full_control"),
				},
			},
			NumRecords: new(int64(1)),
		}
		setHTTPResponseHeader(w, http.StatusOK)
		json.NewEncoder(w).Encode(smbShareACLResponse)
	}
}

func mockSMBShareAccessControlResourceNotFound(w http.ResponseWriter, r *http.Request) {
	setHTTPResponseHeader(w, http.StatusNotFound)
	json.NewEncoder(w).Encode("")
}

func TestOntapRest_SMBShareCreate(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"SMBShareCreate_success", mockSMBShareResponse, false},
		{"SMBShareCreate_failed", mockSMBShareResourceNotFound, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			err := rs.SMBShareCreate(ctx, "share", "/")
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not create an SMB share")
			} else {
				assert.Error(t, err, "SMB share created")
			}
			server.Close()
		})
	}
}

func TestOntapRest_SMBShareExists(t *testing.T) {
	tests := []struct {
		name             string
		mockFunction     func(w http.ResponseWriter, r *http.Request)
		isSMBShareExists bool
		isErrorExpected  bool
	}{
		{"GetSMBShare_success", mockSMBShareResponse, true, false},
		{"NumRecordsFeildsNil", mockSMBShareResponseNumRecordsNil, false, false},
		{"GetSMBShare_failed", mockSMBShareResourceNotFound, false, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			smbShareExists, err := rs.SMBShareExists(ctx, "share")
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not found an SMB share")
				assert.Equal(t, test.isSMBShareExists, smbShareExists)
			} else {
				assert.Error(t, err, "SMB share exists")
			}
			server.Close()
		})
	}
}

func TestOntapRest_SMBShareDestroy(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"DeleteSMBShare_success", mockSMBShareResponse, false},
		{"DeleteSMBShare_failed", mockSMBShareResourceNotFound, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			err := rs.SMBShareDestroy(ctx, "share")
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not delete an SMB share")
			} else {
				assert.Error(t, err, "SMB share deleted")
			}
			server.Close()
		})
	}
}

func TestOntapRest_SMBShareAccessControlCreate(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"AccessControlCreate_success", mockSMBShareAccessControlResponse, false},
		{"AccessControlCreate_failed", mockSMBShareAccessControlResourceNotFound, true},
		{"DuplicateEntryIgnored", mockRestErrorWithCode(http.StatusConflict, new(DUPLICATE_ENTRY), new("dup")), false},
		{"InvalidEntryIgnored", mockRestErrorWithCode(http.StatusBadRequest, new(INVALID_ENTRY), new("bad")), false},
		{"OtherCodeWithMessage", mockRestErrorWithCode(http.StatusBadRequest, new("13001"), new("refused")), true},
		{"OtherCodeWithoutMessage", mockRestErrorWithCode(http.StatusBadRequest, new("13001"), nil), true},
		{"MessageWithoutCode", mockRestErrorWithCode(http.StatusBadRequest, nil, new("refused")), true},
		{"NoCodeOrMessage", mockRestErrorWithCode(http.StatusBadRequest, nil, nil), true},
		{"MalformedError", mockNilPayloadResponse, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			smbShareAccessControl := make(map[string]string)
			smbShareAccessControl["user"] = "full_control"
			err := rs.SMBShareAccessControlCreate(ctx, "share", smbShareAccessControl)
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not create SMB share access control")
			} else {
				assert.Error(t, err, "SMB share access control created")
			}
			server.Close()
		})
	}
}

func TestOntapRest_SMBShareAccessControlDelete(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"AccessControlDelete_success", mockSMBShareAccessControlResponse, false},
		{"AccessControlDelete_failed", mockSMBShareAccessControlResourceNotFound, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			smbShareAccessControl := make(map[string]string)
			smbShareAccessControl["Everyone"] = "windows"
			err := rs.SMBShareAccessControlDelete(ctx, "share", smbShareAccessControl)
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not delete SMB share access control")
			} else {
				assert.Error(t, err, "SMB share access control deleted")
			}
			server.Close()
		})
	}
}

func mockExportPolicyListResponse(hasNextLink bool, w http.ResponseWriter, r *http.Request) {
	exportPolicy := models.ExportPolicy{
		Name: new("fake-exportPolicy"), ID: new(int64(1)),
	}

	var hrefLink *models.ExportPolicyResponseInlineLinks
	if hasNextLink {
		hrefLink = &models.ExportPolicyResponseInlineLinks{
			Next: &models.Href{Href: new("/api/protocols/nfs/export-policies")},
		}
		hasNextLink = false
	}

	exportPolicyResponse := models.ExportPolicyResponse{
		ExportPolicyResponseInlineRecords: []*models.ExportPolicy{&exportPolicy},
		NumRecords:                        new(int64(1)),
		Links:                             hrefLink,
	}

	setHTTPResponseHeader(w, http.StatusOK)
	json.NewEncoder(w).Encode(exportPolicyResponse)
}

func mockExportPolicyListResponseInternalError(hasNextLink bool, w http.ResponseWriter, r *http.Request) {
	exportPolicy := models.ExportPolicy{
		Name: new("fake-exportPolicy"), ID: new(int64(1)),
	}

	var hrefLink *models.ExportPolicyResponseInlineLinks
	sc := http.StatusInternalServerError
	if hasNextLink {
		hrefLink = &models.ExportPolicyResponseInlineLinks{
			Next: &models.Href{Href: new("/api/protocols/nfs/export-policies")},
		}
		sc = http.StatusOK
	}

	exportPolicyResponse := models.ExportPolicyResponse{
		ExportPolicyResponseInlineRecords: []*models.ExportPolicy{&exportPolicy},
		NumRecords:                        new(int64(1)),
		Links:                             hrefLink,
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(sc)
	json.NewEncoder(w).Encode(exportPolicyResponse)
}

func mockExportPolicyListResponseNumRecordsNil(hasNextLink bool, w http.ResponseWriter, r *http.Request) {
	exportPolicy := models.ExportPolicy{
		Name: new("fake-exportPolicy"), ID: new(int64(1)),
	}

	var hrefLink *models.ExportPolicyResponseInlineLinks
	if hasNextLink {
		hrefLink = &models.ExportPolicyResponseInlineLinks{
			Next: &models.Href{Href: new("/api/protocols/nfs/export-policies")},
		}
	}

	exportPolicyResponse := models.ExportPolicyResponse{
		ExportPolicyResponseInlineRecords: []*models.ExportPolicy{&exportPolicy},
		Links:                             hrefLink,
	}

	setHTTPResponseHeader(w, http.StatusOK)
	json.NewEncoder(w).Encode(exportPolicyResponse)
}

func mockExportPolicyResponse(w http.ResponseWriter, r *http.Request) {
	exportPolicy := models.ExportPolicy{
		Name: new("fake-exportPolicy"), ID: new(int64(1)),
	}
	exportPolicyResponse := models.ExportPolicyResponse{
		ExportPolicyResponseInlineRecords: []*models.ExportPolicy{&exportPolicy},
		NumRecords:                        new(int64(1)),
	}

	switch r.Method {
	case "POST":
		switch r.URL.Path {
		case "/api/protocols/nfs/export-policies/1/rules":
			mockExportPolicyRule(w, r)
		default:
			setHTTPResponseHeader(w, http.StatusCreated)
			json.NewEncoder(w).Encode(exportPolicyResponse)
		}
	case "GET":
		switch r.URL.Path {
		case "/api/protocols/nfs/export-policies":
			setHTTPResponseHeader(w, http.StatusOK)
			json.NewEncoder(w).Encode(exportPolicyResponse)
		case "/api/protocols/nfs/export-policies/1/rules":
			mockExportPolicyRule(w, r)
		default:
			setHTTPResponseHeader(w, http.StatusOK)
			json.NewEncoder(w).Encode(exportPolicy)
		}
	case "DELETE":
		switch r.URL.Path {
		case "/api/protocols/nfs/export-policies/1/rules":
			mockExportPolicyRule(w, r)
		default:
			setHTTPResponseHeader(w, http.StatusOK)
			json.NewEncoder(w).Encode(exportPolicy)
		}
	}
}

func mockExportPolicyResponseNumRecordsNil(w http.ResponseWriter, r *http.Request) {
	exportPolicy := models.ExportPolicy{
		Name: new("fake-exportPolicy"), ID: new(int64(1)),
	}
	exportPolicyResponse := models.ExportPolicyResponse{
		ExportPolicyResponseInlineRecords: []*models.ExportPolicy{&exportPolicy},
	}

	setHTTPResponseHeader(w, http.StatusOK)
	json.NewEncoder(w).Encode(exportPolicyResponse)
}

func mockExportPolicyResponseUUIDNil(w http.ResponseWriter, r *http.Request) {
	exportPolicy := models.ExportPolicy{
		Name: new("fake-exportPolicy"),
	}
	exportPolicyResponse := models.ExportPolicyResponse{
		ExportPolicyResponseInlineRecords: []*models.ExportPolicy{&exportPolicy},
		NumRecords:                        new(int64(1)),
	}

	setHTTPResponseHeader(w, http.StatusOK)
	json.NewEncoder(w).Encode(exportPolicyResponse)
}

func mockExportPolicyRule(w http.ResponseWriter, r *http.Request) {
	exportRule := models.ExportRuleResponse{
		ExportRuleResponseInlineRecords: []*models.ExportRule{
			{
				ExportRuleInlineClients: []*models.ExportClients{{Match: new(".example.com")}},
				Index:                   new(int64(1)),
			},
		},
		NumRecords: new(int64(1)),
	}

	switch r.Method {
	case "POST":
		setHTTPResponseHeader(w, http.StatusCreated)
		json.NewEncoder(w).Encode(exportRule)
	case "GET":
		setHTTPResponseHeader(w, http.StatusOK)
		json.NewEncoder(w).Encode(exportRule)
	case "DELETE":
		setHTTPResponseHeader(w, http.StatusOK)
		json.NewEncoder(w).Encode("")
	}
}

func mockExportPolicyResourceNotFound(w http.ResponseWriter, r *http.Request) {
	setHTTPResponseHeader(w, http.StatusNotFound)
	json.NewEncoder(w).Encode("")
}

func TestOntapREST_CreateExportPolicy(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"ExportPolicy_success", mockExportPolicyResponse, false},
		{"ExportPolicy_failed", mockExportPolicyResourceNotFound, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			exportPolicy, err := rs.ExportPolicyCreate(ctx, "fake-exportPolicy")
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not create the export policy")
				assert.Equal(t, "fake-exportPolicy", *exportPolicy.Payload.ExportPolicyResponseInlineRecords[0].Name)
			} else {
				assert.Error(t, err, "export policy created")
			}
			server.Close()
		})
	}
}

func TestOntapREST_GetExportPolicy(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"ExportPolicy_success", mockExportPolicyResponse, false},
		{"ExportPolicy_failed", mockExportPolicyResourceNotFound, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			exportPolicy, err := rs.ExportPolicyGet(ctx, 0)
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not get the export policy")
				assert.Equal(t, "fake-exportPolicy", *exportPolicy.Payload.Name)
			} else {
				assert.Error(t, err, "get the export policy")
			}
			server.Close()
		})
	}
}

func TestOntapREST_ExportPolicyList(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(hasNextLink bool, w http.ResponseWriter, r *http.Request)
		isNegativeTest  bool
		isErrorExpected bool
	}{
		{"ExportPolicy_success", mockExportPolicyListResponse, false, false},
		{"NumRecordsFieldNilInResponse", mockExportPolicyListResponseNumRecordsNil, false, false},
		{"HrefLinkSecondGetCallFailed", mockExportPolicyListResponseInternalError, false, true},
		{"ExportPolicy_failed", mockInternalServerError, true, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := getHttpServer(test.isNegativeTest, test.mockFunction)
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			exportPolicy, err := rs.ExportPolicyList(ctx, "fake-exportPolicy")
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not get the export policy")
				assert.Equal(t, "fake-exportPolicy", *exportPolicy.Payload.ExportPolicyResponseInlineRecords[0].Name)
			} else {
				assert.Error(t, err, "get the export policy")
			}
			server.Close()
		})
	}
}

func TestOntapREST_ExportPolicyGetByName(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"ExportPolicy_success", mockExportPolicyResponse, false},
		{"ExportPolicy_failed", mockExportPolicyResourceNotFound, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			exportPolicy, err := rs.ExportPolicyGetByName(ctx, "fake-exportPolicy")
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not get the export policy")
				assert.Equal(t, "fake-exportPolicy", *exportPolicy.Name)
			} else {
				assert.Error(t, err, "get the export policy")
			}
			server.Close()
		})
	}
}

func TestOntapREST_DestroyExportPolicy(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"ExportPolicy_success", mockExportPolicyResponse, false},
		{"ExportPolicy_Failure", mockExportPolicyResourceNotFound, true},
		{"ExportPolicy_NumRecordsNil", mockExportPolicyResponseNumRecordsNil, true},
		{"ExportPolicy_UUIDNilInResponse", mockExportPolicyResponseUUIDNil, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			exportPolicy, err := rs.ExportPolicyDestroy(ctx, "fake-exportPolicy")
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not delete the export policy")
				assert.Equal(t, true, exportPolicy.IsSuccess())
			} else {
				assert.Error(t, err, "delete the export policy")
			}
			server.Close()
		})
	}
}

func TestOntapREST_GetExportRules(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"ExportPolicy_success", mockExportPolicyResponse, false},
		{"ExportPolicy_failed", mockExportPolicyResourceNotFound, true},
		{
			"PolicyNotFound",
			mockJSONResponse(http.StatusOK, models.ExportPolicyResponse{NumRecords: new(int64(0))}),
			true,
		},
		{"PolicyIDNil", mockExportPolicyResponseUUIDNil, true},
		{
			"RuleListFailed",
			func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/protocols/nfs/export-policies" {
					mockExportPolicyResponse(w, r)
					return
				}
				mockRestError(http.StatusInternalServerError)(w, r)
			},
			true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			exportPolicyRule, err := rs.ExportRuleList(ctx, "fake-exportPolicy")
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not get the export rule")
				assert.Equal(t, ".example.com",
					*exportPolicyRule.Payload.ExportRuleResponseInlineRecords[0].ExportRuleInlineClients[0].Match)
			} else {
				assert.Error(t, err, "get the export rule")
			}
			server.Close()
		})
	}
}

func TestOntapREST_CreateExportRule(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"ExportPolicy_success", mockExportPolicyResponse, false},
		{"ExportPolicy_failure", mockExportPolicyResourceNotFound, true},
		{"ExportPolicy_NumRecordsNil", mockExportPolicyResponseNumRecordsNil, true},
		{"ExportPolicy_UUIDNilInResponse", mockExportPolicyResponseUUIDNil, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			exportPolicyRule, err := rs.ExportRuleCreate(ctx, "fake-exportPolicy", ".example.com", []string{"any"},
				[]string{"krb5"}, []string{"krb5p"}, []string{"krb5i"})
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not create export rule")
				assert.Equal(t, ".example.com",
					*exportPolicyRule.Payload.ExportRuleResponseInlineRecords[0].ExportRuleInlineClients[0].Match)
			} else {
				assert.Error(t, err, "export rule created")
			}
			server.Close()
		})
	}
}

func TestOntapREST_ToExportAuthenticationFlavorSlice(t *testing.T) {
	tests := []struct {
		authFlavor                 string
		exportAuthenticationFlavor models.ExportAuthenticationFlavor
	}{
		{"any", models.ExportAuthenticationFlavorAny},
		{"none", models.ExportAuthenticationFlavorNone},
		{"never", models.ExportAuthenticationFlavorNever},
		{"krb5", models.ExportAuthenticationFlavorKrb5},
		{"krb5i", models.ExportAuthenticationFlavorKrb5i},
		{"krb5p", models.ExportAuthenticationFlavorKrb5p},
		{"ntlm", models.ExportAuthenticationFlavorNtlm},
		{"sys", models.ExportAuthenticationFlavorSys},
	}
	for _, test := range tests {
		t.Run(test.authFlavor, func(t *testing.T) {
			exportAuthenticationFlavor := []string{test.authFlavor}
			result := ToExportAuthenticationFlavorSlice(exportAuthenticationFlavor)
			assert.Equal(t, test.exportAuthenticationFlavor, *result[0])
		})
	}
}

func TestOntapREST_DeleteExportRule(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"ExportPolicy_success", mockExportPolicyResponse, false},
		{"ExportPolicy_Failure", mockExportPolicyResourceNotFound, true},
		{"ExportPolicy_NumRecordsNil", mockExportPolicyResponseNumRecordsNil, true},
		{"ExportPolicy_UUIDNilInResponse", mockExportPolicyResponseUUIDNil, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			exportPolicyRule, err := rs.ExportRuleDestroy(ctx, "fake-exportPolicy", 1)
			if !test.isErrorExpected {
				assert.NoError(t, err, "could not destroyed export rule")
				assert.Equal(t, true, exportPolicyRule.IsSuccess())
			} else {
				assert.Error(t, err, "export rule destroyed")
			}
			server.Close()
		})
	}
}

func TestExtractError(t *testing.T) {
	tests := []struct {
		Name  string
		Value error
		Valid bool
	}{
		// Valid errors
		{
			"Valid",
			errors.New("API status: failed, Reason: Size \\\"1GB\\\" (\\\"1073741824B\\\") is too small.Minimum size is \\\"400GB\\\" (\\\"429496729600B\\\").,Code: 13115"),
			true,
		},
		{
			"Valid",
			errors.New("API State: failure, Message: Size \\\"1GB\\\" (\\\"1073741824B\\\") is too small.Minimum size is \\\"400GB\\\" (\\\"429496729600B\\\").,Code: 917534"),
			true,
		},

		// Invalid errors
		{"Invalid", errors.New("test-error, 113455"), false},
		{"Invalid", errors.New("test-error"), false},
		{"Invalid", errors.New(""), false},
	}
	for _, test := range tests {
		t.Run(test.Name, func(t *testing.T) {
			field1, field2, field3 := ExtractError(test.Value)
			if test.Valid {
				assert.NotEmpty(t, field1, "should be valid")
				assert.NotEmpty(t, field2, "should be valid")
				assert.NotEmpty(t, field3, "should be valid")
			} else {
				assert.Empty(t, field1, "should be invalid")
				assert.Empty(t, field2, "should be invalid")
				assert.Empty(t, field3, "should be invalid")
			}
		})
	}
}

func TestIsRESTSupported(t *testing.T) {
	// Define test cases
	tests := []struct {
		name              string
		version           string
		isSupported       bool
		isSupportedErrMsg string
		wantErr           bool
		wantErrMsg        string
	}{
		{
			name:              "Supported version",
			version:           "9.12.1",
			isSupported:       true,
			isSupportedErrMsg: "positive test, version 9.12.1 is supported, expected true but got false",
			wantErr:           false,
			wantErrMsg:        "9.12.1 is a correct semantics, error was not expected",
		},
		{
			name:              "Unsupported version",
			version:           "9.10.1",
			isSupported:       false,
			isSupportedErrMsg: "negative test, version 9.10.1 is not supported, expected false but got true",
			wantErr:           false,
			wantErrMsg:        "9.10.1 is a correct semantics, error was not expected",
		},
		{
			name:              "Invalid version",
			version:           "invalid",
			isSupported:       false,
			isSupportedErrMsg: "invalid version provided, expected false but got true",
			wantErr:           true,
			wantErrMsg:        "incorrect semantics, error was expected",
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			isSupported, err := IsRESTSupported(tt.version)
			assert.Equal(t, tt.isSupported, isSupported, tt.isSupportedErrMsg)
			if tt.wantErr {
				assert.Errorf(t, err, tt.wantErrMsg)
			} else {
				assert.NoError(t, err, tt.wantErrMsg)
			}
		})
	}
}

func TestIsRESTSupportedDefault(t *testing.T) {
	// Define test cases
	tests := []struct {
		name              string
		version           string
		isSupported       bool
		isSupportedErrMsg string
		wantErr           bool
		wantErrMsg        string
	}{
		{
			name:              "Supported version",
			version:           "9.15.1",
			isSupported:       true,
			isSupportedErrMsg: "positive test, version 9.15.1 is supported, expected true but got false",
			wantErr:           false,
			wantErrMsg:        "9.15.1 is a correct semantics, error was not expected",
		},
		{
			name:              "Unsupported version",
			version:           "9.13.1",
			isSupported:       false,
			isSupportedErrMsg: "negative test, version 9.13.1 is not supported, expected false but got true",
			wantErr:           false,
			wantErrMsg:        "9.13.1 is a correct semantics, error was not expected",
		},
		{
			name:              "Invalid version",
			version:           "invalid",
			isSupported:       false,
			isSupportedErrMsg: "invalid version provided, expected false but got true",
			wantErr:           true,
			wantErrMsg:        "incorrect semantics, error was expected",
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			isSupported, err := IsRESTSupportedDefault(tt.version)
			assert.Equal(t, tt.isSupported, isSupported, tt.isSupportedErrMsg)
			if tt.wantErr {
				assert.Errorf(t, err, tt.wantErrMsg)
			} else {
				assert.NoError(t, err, tt.wantErrMsg)
			}
		})
	}
}

func TestNVMeNamespaceSetComment(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockNvmeNamespaceResponse, false},
		{"BackendReturnError", mockNvmeResourceNotFound, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			ns := NVMeNamespace{
				Name:      "namespace1",
				UUID:      "1cd8a442-86d1-11e0-ae1c-123478563412",
				OsType:    "linux",
				Size:      "99999",
				BlockSize: 4096,
				State:     "online",
			}
			err := rs.NVMeNamespaceSetComment(ctx, ns.UUID, "test comment")
			if !test.isErrorExpected {
				assert.NoError(t, err, "expected no error while setting namespace comment")
			} else {
				assert.Error(t, err, "expected error while setting namespace comment")
			}
			server.Close()
		})
	}
}

func TestNVMeNamespaceSetQosPolicyGroup(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		isErrorExpected bool
	}{
		{"PositiveTest", mockNvmeNamespaceResponse, false},
		{"BackendReturnError", mockNvmeResourceNotFound, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			qos := QosPolicyGroup{
				Name: "mock-qospolicy",
				Kind: QosPolicyGroupKind,
			}

			ns := NVMeNamespace{
				Name:      "namespace1",
				UUID:      "1cd8a442-86d1-11e0-ae1c-123478563412",
				OsType:    "linux",
				Size:      "99999",
				BlockSize: 4096,
				State:     "online",
				QosPolicy: qos,
			}

			err := rs.NVMeNamespaceSetQosPolicyGroup(ctx, ns.UUID, qos)
			if !test.isErrorExpected {
				assert.NoError(t, err, "expected no error while setting namespace Qos")
			} else {
				assert.Error(t, err, "expected error while setting namespace QoS")
			}
			server.Close()
		})
	}
}

func TestSetOntapVersion(t *testing.T) {
	ontapVersion := "9.8"
	client := RestClient{
		m: &sync.RWMutex{},
	}
	// Set a new ONTAP version
	client.SetOntapVersion(ontapVersion)
	assert.Equal(t, ontapVersion, client.OntapVersion, "SetOntapVersion should update the ONTAP version correctly")
}

func TestGetOntapVersion(t *testing.T) {
	ontapVersion := "9.8"
	client := RestClient{
		m:            &sync.RWMutex{},
		OntapVersion: ontapVersion,
	}
	assert.Equal(t, ontapVersion, client.GetOntapVersion(), "SetOntapVersion should update the ONTAP version correctly")
}

func mockNvmeSubsystemMapResponseMultipleNamespaces(w http.ResponseWriter, r *http.Request) {
	nvmeSubsystemMapResponse := models.NvmeSubsystemMapResponse{
		NvmeSubsystemMapResponseInlineRecords: []*models.NvmeSubsystemMap{
			{
				Namespace: &models.NvmeSubsystemMapInlineNamespace{
					UUID: new("ns-uuid-1"),
				},
			},
			{
				Namespace: &models.NvmeSubsystemMapInlineNamespace{
					UUID: new("ns-uuid-2"),
				},
			},
			{
				Namespace: &models.NvmeSubsystemMapInlineNamespace{
					UUID: new("ns-uuid-3"),
				},
			},
		},
		NumRecords: new(int64(3)),
	}

	setHTTPResponseHeader(w, http.StatusOK)
	json.NewEncoder(w).Encode(nvmeSubsystemMapResponse)
}

func mockNvmeSubsystemMapResponseEmpty(w http.ResponseWriter, r *http.Request) {
	nvmeSubsystemMapResponse := models.NvmeSubsystemMapResponse{
		NvmeSubsystemMapResponseInlineRecords: []*models.NvmeSubsystemMap{},
		NumRecords:                            new(int64(0)),
	}

	setHTTPResponseHeader(w, http.StatusOK)
	json.NewEncoder(w).Encode(nvmeSubsystemMapResponse)
}

func mockNvmeSubsystemMapResponseWithNilRecords(w http.ResponseWriter, r *http.Request) {
	nvmeSubsystemMapResponse := models.NvmeSubsystemMapResponse{
		NvmeSubsystemMapResponseInlineRecords: []*models.NvmeSubsystemMap{
			nil, // nil record - should be skipped
			{
				Namespace: nil, // nil namespace - should be skipped
			},
			{
				Namespace: &models.NvmeSubsystemMapInlineNamespace{
					UUID: nil, // nil UUID - should be skipped
				},
			},
			{
				Namespace: &models.NvmeSubsystemMapInlineNamespace{
					UUID: new("valid-ns-uuid"),
				},
			},
		},
		NumRecords: new(int64(3)),
	}

	setHTTPResponseHeader(w, http.StatusOK)
	json.NewEncoder(w).Encode(nvmeSubsystemMapResponse)
}

func TestOntapRest_NVMeGetSubsystemsForNamespace(t *testing.T) {
	tests := []struct {
		name            string
		mockFunction    func(w http.ResponseWriter, r *http.Request)
		namespaceUUID   string
		expectedLen     int
		expectedFirst   *NVMeSubsystem
		isErrorExpected bool
		errorContains   string
	}{
		{
			name:          "Success_SingleSubsystem",
			mockFunction:  mockNvmeGetSubsystemsForNamespaceSingle,
			namespaceUUID: "ns-uuid-1",
			expectedLen:   1,
			expectedFirst: &NVMeSubsystem{
				Name: "trident_subsystem_4321_1",
				UUID: "subsystem-uuid-1",
			},
			isErrorExpected: false,
		},
		{
			name:          "Success_MultipleSubsystems",
			mockFunction:  mockNvmeGetSubsystemsForNamespaceMultiple,
			namespaceUUID: "ns-uuid-1",
			expectedLen:   3,
			expectedFirst: &NVMeSubsystem{
				Name: "trident_subsystem_4321_1",
				UUID: "subsystem-uuid-1",
			},
			isErrorExpected: false,
		},
		{
			name:            "Success_EmptyResult",
			mockFunction:    mockNvmeSubsystemMapResponseEmpty,
			namespaceUUID:   "ns-uuid-unmapped",
			expectedLen:     0,
			isErrorExpected: false,
		},
		{
			name:          "Success_SkipNilRecords",
			mockFunction:  mockNvmeGetSubsystemsForNamespaceWithNils,
			namespaceUUID: "ns-uuid-1",
			expectedLen:   1,
			expectedFirst: &NVMeSubsystem{
				Name: "valid_subsystem",
				UUID: "valid-uuid",
			},
			isErrorExpected: false,
		},
		{
			name:            "Error_APIError",
			mockFunction:    mockNvmeResourceNotFound,
			namespaceUUID:   "ns-uuid-error",
			isErrorExpected: true,
			errorContains:   "error getting subsystems for namespace",
		},
		{
			name:            "Error_NilResponse",
			mockFunction:    mockNilResponse,
			namespaceUUID:   "ns-uuid-1",
			isErrorExpected: true,
			errorContains:   "error getting subsystems for namespace",
		},
		{
			name:            "Error_NilPayload",
			mockFunction:    mockNilPayloadResponse,
			namespaceUUID:   "ns-uuid-1",
			isErrorExpected: true,
			errorContains:   "error getting subsystems for namespace",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			defer server.Close()

			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			subsystems, err := rs.NVMeGetSubsystemsForNamespace(ctx, test.namespaceUUID)

			if test.isErrorExpected {
				assert.Error(t, err)
				assert.Contains(t, err.Error(), test.errorContains)
				assert.Nil(t, subsystems)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, test.expectedLen, len(subsystems))
				if test.expectedFirst != nil {
					assert.Equal(t, test.expectedFirst.Name, subsystems[0].Name)
					assert.Equal(t, test.expectedFirst.UUID, subsystems[0].UUID)
				}
			}
		})
	}
}

// Mock functions
func mockNvmeGetSubsystemsForNamespaceSingle(w http.ResponseWriter, r *http.Request) {
	response := models.NvmeSubsystemMapResponse{
		NvmeSubsystemMapResponseInlineRecords: []*models.NvmeSubsystemMap{
			{
				Subsystem: &models.NvmeSubsystemMapInlineSubsystem{
					Name: new("trident_subsystem_4321_1"),
					UUID: new("subsystem-uuid-1"),
				},
			},
		},
		NumRecords: new(int64(1)),
	}
	setHTTPResponseHeader(w, http.StatusOK)
	json.NewEncoder(w).Encode(response)
}

func mockNvmeGetSubsystemsForNamespaceMultiple(w http.ResponseWriter, r *http.Request) {
	response := models.NvmeSubsystemMapResponse{
		NvmeSubsystemMapResponseInlineRecords: []*models.NvmeSubsystemMap{
			{
				Subsystem: &models.NvmeSubsystemMapInlineSubsystem{
					Name: new("trident_subsystem_4321_1"),
					UUID: new("subsystem-uuid-1"),
				},
			},
			{
				Subsystem: &models.NvmeSubsystemMapInlineSubsystem{
					Name: new("trident_subsystem_4321_2"),
					UUID: new("subsystem-uuid-2"),
				},
			},
			{
				Subsystem: &models.NvmeSubsystemMapInlineSubsystem{
					Name: new("trident_subsystem_4321_3"),
					UUID: new("subsystem-uuid-3"),
				},
			},
		},
		NumRecords: new(int64(3)),
	}
	setHTTPResponseHeader(w, http.StatusOK)
	json.NewEncoder(w).Encode(response)
}

func mockNvmeGetSubsystemsForNamespaceWithNils(w http.ResponseWriter, r *http.Request) {
	response := models.NvmeSubsystemMapResponse{
		NvmeSubsystemMapResponseInlineRecords: []*models.NvmeSubsystemMap{
			nil, // nil record
			{
				Subsystem: nil, // nil subsystem
			},
			{
				Subsystem: &models.NvmeSubsystemMapInlineSubsystem{
					Name: new("valid_subsystem"),
					UUID: new("valid-uuid"),
				},
			},
		},
		NumRecords: new(int64(3)),
	}
	setHTTPResponseHeader(w, http.StatusOK)
	json.NewEncoder(w).Encode(response)
}

func mockNilResponse(w http.ResponseWriter, r *http.Request) {
	setHTTPResponseHeader(w, http.StatusInternalServerError)
	errorResponse := models.ErrorResponse{
		Error: &models.ReturnedError{
			Code:    new("500"),
			Message: new("Internal server error"),
		},
	}
	json.NewEncoder(w).Encode(errorResponse)
}

func mockNilPayloadResponse(w http.ResponseWriter, r *http.Request) {
	setHTTPResponseHeader(w, http.StatusOK)
	// Return invalid/malformed JSON that cannot be properly deserialized
	w.Write([]byte("invalid json"))
}

func TestOntapRest_NVMeGetNamespaceUUIDsForSubsystem(t *testing.T) {
	tests := []struct {
		name             string
		mockFunction     func(w http.ResponseWriter, r *http.Request)
		subsystemUUID    string
		expectedUUIDs    []string
		expectedUUIDsLen int
		isErrorExpected  bool
	}{
		{
			name:             "PositiveTest_SingleNamespace",
			mockFunction:     mockNvmeSubsystemMapResponse,
			subsystemUUID:    "subsystemUUID",
			expectedUUIDs:    []string{"1cd8a442-86d1-11e0-ae1c-123478563412"},
			expectedUUIDsLen: 1,
			isErrorExpected:  false,
		},
		{
			name:             "PositiveTest_MultipleNamespaces",
			mockFunction:     mockNvmeSubsystemMapResponseMultipleNamespaces,
			subsystemUUID:    "subsystemUUID",
			expectedUUIDs:    []string{"ns-uuid-1", "ns-uuid-2", "ns-uuid-3"},
			expectedUUIDsLen: 3,
			isErrorExpected:  false,
		},
		{
			name:             "PositiveTest_EmptyResult",
			mockFunction:     mockNvmeSubsystemMapResponseEmpty,
			subsystemUUID:    "subsystemUUID",
			expectedUUIDs:    []string{},
			expectedUUIDsLen: 0,
			isErrorExpected:  false,
		},
		{
			name:             "PositiveTest_WithNilRecords_SkipsInvalid",
			mockFunction:     mockNvmeSubsystemMapResponseWithNilRecords,
			subsystemUUID:    "subsystemUUID",
			expectedUUIDs:    []string{"valid-ns-uuid"},
			expectedUUIDsLen: 1,
			isErrorExpected:  false,
		},
		{
			name:             "BackendReturnError",
			mockFunction:     mockNvmeResourceNotFound,
			subsystemUUID:    "subsystemUUID",
			expectedUUIDs:    nil,
			expectedUUIDsLen: 0,
			isErrorExpected:  true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			uuids, err := rs.NVMeGetNamespaceUUIDsForSubsystem(ctx, test.subsystemUUID)

			if !test.isErrorExpected {
				assert.NoError(t, err, "unexpected error")
				assert.Equal(t, test.expectedUUIDsLen, len(uuids), "unexpected number of UUIDs")
				if test.expectedUUIDsLen > 0 {
					assert.Equal(t, test.expectedUUIDs, uuids, "UUIDs don't match")
				}
			} else {
				assert.Error(t, err, "expected error but got none")
				assert.Nil(t, uuids, "expected nil result on error")
			}

			server.Close()
		})
	}
}

func TestOntapRest_NVMeGetNamespaceUUIDsForSubsystem_NilResponse(t *testing.T) {
	mockNilResponse := func(w http.ResponseWriter, r *http.Request) {
		setHTTPResponseHeader(w, http.StatusInternalServerError)
	}

	server := httptest.NewServer(http.HandlerFunc(mockNilResponse))
	rs := newRestClient(server.Listener.Addr().String(), server.Client())
	assert.NotNil(t, rs)

	uuids, err := rs.NVMeGetNamespaceUUIDsForSubsystem(ctx, "subsystemUUID")

	assert.Error(t, err, "expected error for nil response")
	assert.Nil(t, uuids, "expected nil result")

	server.Close()
}

// //////////////////////////////////////////////////////////////////////////////////////////////////////////////////////
// VolumeMove tests
// //////////////////////////////////////////////////////////////////////////////////////////////////////////////////////

// mockVolumeMoveVolumeNotFound returns an empty volume list so the lookup returns 0 records.
func mockVolumeMoveVolumeNotFound(w http.ResponseWriter, r *http.Request) {
	volumeResponse := models.VolumeResponse{
		VolumeResponseInlineRecords: []*models.Volume{},
		NumRecords:                  new(int64(0)),
	}
	setHTTPResponseHeader(w, http.StatusOK)
	json.NewEncoder(w).Encode(volumeResponse)
}

// mockVolumeMovePatchClientError returns a valid volume on GET but a 400 Bad Request on PATCH.
func mockVolumeMovePatchClientError(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPatch {
		errResp := models.ErrorResponse{
			Error: &models.ReturnedError{
				Code:    new("42"),
				Message: new("destination aggregate does not exist"),
			},
		}
		setHTTPResponseHeader(w, http.StatusBadRequest)
		json.NewEncoder(w).Encode(errResp)
		return
	}
	volume := getVolumeInfo()
	volumeResponse := models.VolumeResponse{
		VolumeResponseInlineRecords: []*models.Volume{volume},
		NumRecords:                  new(int64(1)),
	}
	setHTTPResponseHeader(w, http.StatusOK)
	json.NewEncoder(w).Encode(volumeResponse)
}

// mockVolumeMovePatchServerError returns a valid volume on GET but a 500 on PATCH.
func mockVolumeMovePatchServerError(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPatch {
		setHTTPResponseHeader(w, http.StatusInternalServerError)
		json.NewEncoder(w).Encode("")
		return
	}
	volume := getVolumeInfo()
	volumeResponse := models.VolumeResponse{
		VolumeResponseInlineRecords: []*models.Volume{volume},
		NumRecords:                  new(int64(1)),
	}
	setHTTPResponseHeader(w, http.StatusOK)
	json.NewEncoder(w).Encode(volumeResponse)
}

// mockVolumeMoveAccepted returns a valid volume on GET and a 202 Accepted with job UUID on PATCH.
func mockVolumeMoveAccepted(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPatch {
		jobLink := models.JobLink{UUID: new(strfmt.UUID("job-uuid-abc"))}
		resp := models.VolumeJobLinkResponse{Job: &jobLink}
		setHTTPResponseHeader(w, http.StatusAccepted)
		json.NewEncoder(w).Encode(resp)
		return
	}
	volume := getVolumeInfo()
	volumeResponse := models.VolumeResponse{
		VolumeResponseInlineRecords: []*models.Volume{volume},
		NumRecords:                  new(int64(1)),
	}
	setHTTPResponseHeader(w, http.StatusOK)
	json.NewEncoder(w).Encode(volumeResponse)
}

func TestRestClientVolumeMove(t *testing.T) {
	tests := []struct {
		name         string
		mockFn       func(http.ResponseWriter, *http.Request)
		dryRun       bool
		wantErr      bool
		wantNotFound bool
		wantInvalid  bool
		wantJobID    string
	}{
		{
			name:         "VolumeNotFound_ReturnsNotFoundError",
			mockFn:       mockVolumeMoveVolumeNotFound,
			wantErr:      true,
			wantNotFound: true,
		},
		{
			name:        "PatchClientError_ReturnsInvalidInputError",
			mockFn:      mockVolumeMovePatchClientError,
			wantErr:     true,
			wantInvalid: true,
		},
		{
			name:    "PatchServerError_ReturnsRawError_NotInvalidInput",
			mockFn:  mockVolumeMovePatchServerError,
			wantErr: true,
		},
		{
			name:      "PatchAccepted_ReturnsJobUUID",
			mockFn:    mockVolumeMoveAccepted,
			wantJobID: "job-uuid-abc",
		},
		{
			name:   "DryRun_PatchAccepted_NoJobUUID",
			mockFn: mockVolumeMoveAccepted,
			dryRun: true,
		},
		{
			name: "PatchOKWithJob",
			mockFn: mockVolumeModify([]*models.Volume{getVolumeInfo()},
				mockJSONResponse(http.StatusOK, models.VolumeJobLinkResponse{
					Job: &models.JobLink{UUID: new(strfmt.UUID("job-uuid-ok"))},
				})),
			wantJobID: "job-uuid-ok",
		},
		{
			name: "PatchOKWithoutJob",
			mockFn: mockVolumeModify([]*models.Volume{getVolumeInfo()},
				mockJSONResponse(http.StatusOK, models.VolumeJobLinkResponse{})),
			wantErr: true,
		},
		{
			name:    "PatchAcceptedWithoutJob",
			mockFn:  mockVolumeModify([]*models.Volume{getVolumeInfo()}, mockRequestAcceptedJobFailed),
			wantErr: true,
		},
		{
			name:         "VolumeUUIDNil",
			mockFn:       mockVolumeModify([]*models.Volume{{Name: new("fakeVolume")}}, mockRequestAccepted),
			wantErr:      true,
			wantNotFound: true,
		},
		{
			name:    "VolumeLookupFailed",
			mockFn:  mockRestError(http.StatusInternalServerError),
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(tt.mockFn))
			defer server.Close()

			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			assert.NotNil(t, rs)

			jobID, err := rs.VolumeMove(ctx, "fakeVolume", "fakeAggregate", tt.dryRun)

			if tt.wantErr {
				assert.Error(t, err)
				assert.True(t, tt.wantNotFound == errors.IsNotFoundError(err),
					"IsNotFoundError mismatch: got %v", errors.IsNotFoundError(err))
				assert.True(t, tt.wantInvalid == errors.IsInvalidInputError(err),
					"IsInvalidInputError mismatch: got %v", errors.IsInvalidInputError(err))
				// 5xx server errors must NOT be wrapped as InvalidInput or NotFound
				// (they should be retried by the controller).
				if !tt.wantNotFound && !tt.wantInvalid {
					assert.False(t, errors.IsInvalidInputError(err),
						"5xx server error must not be classified as InvalidInputError")
					assert.False(t, errors.IsNotFoundError(err),
						"5xx server error must not be classified as NotFoundError")
				}
			} else {
				if tt.dryRun {
					assert.NoError(t, err)
					assert.Equal(t, "", jobID)
				} else {
					assert.NoError(t, err)
					assert.Equal(t, tt.wantJobID, jobID)
				}
			}
		})
	}
}

// TestOntapREST_VolumeCreate_UnixGroupID verifies that a valid unixGroupID is placed into the
// nas.gid field of the ONTAP volume create request.
func TestOntapREST_VolumeCreate_UnixGroupID(t *testing.T) {
	var capturedGID *int64
	postHandler := func(w http.ResponseWriter, r *http.Request) {
		var vol models.Volume
		if err := json.NewDecoder(r.Body).Decode(&vol); err == nil && vol.Nas != nil {
			capturedGID = vol.Nas.Gid
		}
		mockRequestAccepted(w, r)
	}
	server := getHttpServerPollCreateVolumeJob(postHandler, mockGetVolumeResponse)
	rs := newRestClient(server.Listener.Addr().String(), server.Client())
	assert.NotNil(t, rs)
	defer server.Close()

	_, err := rs.VolumeCreate(ctx, "fakeVolume", "aggr1", "1g", "none",
		"fakeSnapshotPolicy", "---rwxr-xr-x", "1234", "fake-exportpolicy", "unix", "fake-tier",
		"comment", QosPolicyGroup{Name: "qosPolicy", Kind: QosPolicyGroupKind}, nil, 0, false, nil)
	assert.NoError(t, err, "could not create a volume with a group ID")
	if assert.NotNil(t, capturedGID, "expected nas.gid to be set in the create request") {
		assert.Equal(t, int64(1234), *capturedGID, "unexpected group ID sent to ONTAP")
	}
}

// TestOntapREST_VolumeCreate_InvalidUnixGroupID verifies that a malformed unixGroupID fails fast
// with a clear error.
func TestOntapREST_VolumeCreate_InvalidUnixGroupID(t *testing.T) {
	server := getHttpServerPollCreateVolumeJob(mockRequestAccepted, mockGetVolumeResponse)
	rs := newRestClient(server.Listener.Addr().String(), server.Client())
	assert.NotNil(t, rs)
	defer server.Close()

	_, err := rs.VolumeCreate(ctx, "fakeVolume", "aggr1", "1g", "none",
		"fakeSnapshotPolicy", "---rwxr-xr-x", "not-a-number", "fake-exportpolicy", "unix", "fake-tier",
		"comment", QosPolicyGroup{Name: "qosPolicy", Kind: QosPolicyGroupKind}, nil, 0, false, nil)
	assert.Error(t, err, "expected an error for an invalid unixGroupID")
	assert.Contains(t, err.Error(), "unixGroupID")
}

// TestOntapREST_VolumeCreate_UnixGroupID_DPVolumeSkipped verifies that the group ID is not applied
// to a DP (mirror destination) volume, which inherits ownership from its source.
func TestOntapREST_VolumeCreate_UnixGroupID_DPVolumeSkipped(t *testing.T) {
	var capturedNas *models.VolumeInlineNas
	postHandler := func(w http.ResponseWriter, r *http.Request) {
		var vol models.Volume
		if err := json.NewDecoder(r.Body).Decode(&vol); err == nil {
			capturedNas = vol.Nas
		}
		mockRequestAccepted(w, r)
	}
	server := getHttpServerPollCreateVolumeJob(postHandler, mockGetVolumeResponse)
	rs := newRestClient(server.Listener.Addr().String(), server.Client())
	assert.NotNil(t, rs)
	defer server.Close()

	_, err := rs.VolumeCreate(ctx, "fakeVolume", "aggr1", "1g", "none",
		"fakeSnapshotPolicy", "", "1234", "fake-exportpolicy", "unix", "fake-tier",
		"comment", QosPolicyGroup{Name: "qosPolicy", Kind: QosPolicyGroupKind}, nil, 0, true, nil)
	assert.NoError(t, err, "could not create a DP volume")
	if capturedNas != nil {
		assert.Nil(t, capturedNas.Gid, "group ID must not be set on a DP volume")
	}
}

func mockNetworkIpInterfaceMixedStates(w http.ResponseWriter, r *http.Request) {
	response := &models.IPInterfaceResponse{
		IPInterfaceResponseInlineRecords: []*models.IPInterface{
			{IP: &models.IPInfo{Address: new(models.IPAddress("1.1.1.1"))}, State: new(models.IPInterfaceStateUp)},
			{IP: &models.IPInfo{Address: new(models.IPAddress("2.2.2.2"))}, State: new(models.IPInterfaceStateDown)},
			{IP: &models.IPInfo{Address: new(models.IPAddress("3.3.3.3"))}},
			{State: new(models.IPInterfaceStateUp)},
		},
	}
	setHTTPResponseHeader(w, http.StatusOK)
	json.NewEncoder(w).Encode(response)
}

func TestOntapREST_NetworkInterfaceGetDataLIFs_ReportsAllStates(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(mockNetworkIpInterfaceMixedStates))
	defer server.Close()
	rs := newRestClient(server.Listener.Addr().String(), server.Client())
	assert.NotNil(t, rs)

	dataLifs, err := rs.NetInterfaceGetDataLIFs(ctx, "iscsi")

	assert.NoError(t, err)
	assert.Equal(t, DataLIFs{
		{Address: "1.1.1.1", State: DataLIFStateUp},
		{Address: "2.2.2.2", State: DataLIFStateDown},
		{Address: "3.3.3.3", State: DataLIFStateDown},
	}, dataLifs)
}

// A job that was accepted must not be reported as failed because the last status read errored as the time ran out.
func TestOntapREST_PollJobStatus_ErrorAtExpiryKeepsTheJob(t *testing.T) {
	previous := jobStatusPollTimeout
	jobStatusPollTimeout = 50 * time.Millisecond
	defer func() { jobStatusPollTimeout = previous }()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()
	rs := newRestClient(server.Listener.Addr().String(), server.Client())
	jobID := strfmt.UUID("1234")

	err := rs.PollJobStatus(ctx, &models.JobLinkResponse{Job: &models.JobLink{UUID: &jobID}})

	jobErr, ok := AsJobNotDoneError(err)
	assert.True(t, ok, "got %v", err)
	assert.Equal(t, "1234", jobErr.JobUUID)
	assert.Error(t, jobErr.Cause, "the status-read error is kept as the cause")
}

// A job that finished must keep its UUID when the read of its detail fails, because whether it succeeded is unknown.
func TestOntapREST_PollJobStatus_DetailReadErrorKeepsTheJob(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("fields") == "state" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"uuid":"1234","state":"success"}`))
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()
	rs := newRestClient(server.Listener.Addr().String(), server.Client())
	jobID := strfmt.UUID("1234")

	err := rs.PollJobStatus(ctx, &models.JobLinkResponse{Job: &models.JobLink{UUID: &jobID}})

	jobErr, ok := AsJobNotDoneError(err)
	assert.True(t, ok, "got %v", err)
	assert.Equal(t, "1234", jobErr.JobUUID)
	assert.Error(t, jobErr.Cause)
}

// A job state ONTAP does not define is not an unknown outcome to keep waiting on, so it is not reported as a
// job still in progress.
func TestOntapREST_PollJobStatus_UnexpectedStateIsNotJobNotDone(t *testing.T) {
	previous := jobStatusPollTimeout
	jobStatusPollTimeout = 50 * time.Millisecond
	defer func() { jobStatusPollTimeout = previous }()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"uuid":"1234","state":"bogus"}`))
	}))
	defer server.Close()
	rs := newRestClient(server.Listener.Addr().String(), server.Client())
	jobID := strfmt.UUID("1234")

	err := rs.PollJobStatus(ctx, &models.JobLinkResponse{Job: &models.JobLink{UUID: &jobID}})

	assert.Error(t, err)
	_, ok := AsJobNotDoneError(err)
	assert.False(t, ok, "got %v", err)
}

// A finished job whose detail comes back without a state has an unknown outcome, so its UUID is kept.
func TestOntapREST_PollJobStatus_DetailWithoutStateKeepsTheJob(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("fields") == "state" {
			_, _ = w.Write([]byte(`{"uuid":"1234","state":"success"}`))
			return
		}
		_, _ = w.Write([]byte(`{"uuid":"1234"}`))
	}))
	defer server.Close()
	rs := newRestClient(server.Listener.Addr().String(), server.Client())
	jobID := strfmt.UUID("1234")

	err := rs.PollJobStatus(ctx, &models.JobLinkResponse{Job: &models.JobLink{UUID: &jobID}})

	jobErr, ok := AsJobNotDoneError(err)
	assert.True(t, ok, "got %v", err)
	assert.Equal(t, "1234", jobErr.JobUUID)
}

// A status response with no state is an incomplete read, so the job is kept as still in progress rather than
// reported as an error that would clean up the clone.
func TestOntapREST_PollJobStatus_MissingStateKeepsTheJob(t *testing.T) {
	previous := jobStatusPollTimeout
	jobStatusPollTimeout = 50 * time.Millisecond
	defer func() { jobStatusPollTimeout = previous }()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"uuid":"1234"}`))
	}))
	defer server.Close()
	rs := newRestClient(server.Listener.Addr().String(), server.Client())
	jobID := strfmt.UUID("1234")

	err := rs.PollJobStatus(ctx, &models.JobLinkResponse{Job: &models.JobLink{UUID: &jobID}})

	jobErr, ok := AsJobNotDoneError(err)
	assert.True(t, ok, "got %v", err)
	assert.Equal(t, "1234", jobErr.JobUUID)
}

// A caller that gives up on the poll has not seen the job fail, so the accepted job's UUID is kept and the
// cancellation is still visible in the error.
func TestOntapREST_PollJobStatus_CanceledContextKeepsTheJob(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"uuid":"1234","state":"running"}`))
	}))
	defer server.Close()
	rs := newRestClient(server.Listener.Addr().String(), server.Client())
	jobID := strfmt.UUID("1234")
	canceled, cancel := context.WithCancel(ctx)
	cancel()

	err := rs.PollJobStatus(canceled, &models.JobLinkResponse{Job: &models.JobLink{UUID: &jobID}})

	jobErr, ok := AsJobNotDoneError(err)
	assert.True(t, ok, "got %v", err)
	assert.Equal(t, "1234", jobErr.JobUUID)
	assert.ErrorIs(t, err, context.Canceled)
}

// /////////////////////////////////////////////////////////////////////////////////////////////////////////////////////
// S3 tests
// /////////////////////////////////////////////////////////////////////////////////////////////////////////////////////

const s3ServicePath = "/api/protocols/s3/services/1234"

func mockRestError(statusCode int) func(w http.ResponseWriter, r *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		setHTTPResponseHeader(w, statusCode)
		json.NewEncoder(w).Encode(models.ErrorResponse{
			Error: &models.ReturnedError{Code: new("42"), Message: new("rest error")},
		})
	}
}

func mockJSONResponse(statusCode int, body any) func(w http.ResponseWriter, r *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		setHTTPResponseHeader(w, statusCode)
		json.NewEncoder(w).Encode(body)
	}
}

func getS3BucketResponse() *models.S3BucketSvmResponse {
	bucketUUID := strfmt.UUID("bucket-uuid-1")
	return &models.S3BucketSvmResponse{
		S3BucketSvmResponseInlineRecords: []*models.S3BucketSvm{
			{
				Name: new("bucket1"),
				UUID: &bucketUUID,
				Policy: &models.S3BucketSvmInlinePolicy{
					Statements: []*models.S3BucketPolicyStatement{
						nil,
						{
							Effect:                                  new("allow"),
							Sid:                                     new("sid1"),
							S3BucketPolicyStatementInlinePrincipals: []*string{new("user1"), nil},
							S3BucketPolicyStatementInlineActions:    []*string{new("GetObject"), nil},
							S3BucketPolicyStatementInlineResources:  []*string{new("bucket1/*"), nil},
						},
					},
				},
			},
		},
		NumRecords: new(int64(1)),
	}
}

// mockS3BucketCreate answers the bucket POST with postFn and the follow-up GETs with a job success and bucket lookup.
func mockS3BucketCreate(
	postFn, getBucketFn func(w http.ResponseWriter, r *http.Request),
) func(w http.ResponseWriter, r *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost:
			postFn(w, r)
		case r.URL.Path == "/api/cluster/jobs/1234":
			mockJobResponse(w, r)
		default:
			getBucketFn(w, r)
		}
	}
}

func mockS3JobAccepted(
	jobFn func(w http.ResponseWriter, r *http.Request),
) func(w http.ResponseWriter, r *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/cluster/jobs/1234" {
			jobFn(w, r)
			return
		}
		mockRequestAccepted(w, r)
	}
}

// TestOntapREST_S3ServiceGet pins that S3ServiceGet behaves as each row expects for: enabled, optional fields
// absent, not found, backend return error, malformed response, svmuuidnot resolved.
func TestOntapREST_S3ServiceGet(t *testing.T) {
	tests := []struct {
		name          string
		mockFunction  func(w http.ResponseWriter, r *http.Request)
		svmUUID       string
		expected      *Service
		errorContains string
	}{
		{
			name: "Enabled",
			mockFunction: mockJSONResponse(http.StatusOK,
				models.S3Service{Name: new("s3.example.com"), Enabled: new(true)}),
			svmUUID:  "1234",
			expected: &Service{SVMUUID: "1234", Name: "s3.example.com", Enabled: true},
		},
		{
			name:         "OptionalFieldsAbsent",
			mockFunction: mockJSONResponse(http.StatusOK, models.S3Service{}),
			svmUUID:      "1234",
			expected:     &Service{SVMUUID: "1234"},
		},
		{
			name:          "NotFound",
			mockFunction:  mockRestError(http.StatusNotFound),
			svmUUID:       "1234",
			errorContains: "no S3 service configured",
		},
		{
			name:          "BackendReturnError",
			mockFunction:  mockRestError(http.StatusInternalServerError),
			svmUUID:       "1234",
			errorContains: "rest error",
		},
		{
			name:          "MalformedResponse",
			mockFunction:  mockNilPayloadResponse,
			svmUUID:       "1234",
			errorContains: "invalid",
		},
		{
			name:          "SVMUUIDNotResolved",
			mockFunction:  mockJSONResponse(http.StatusOK, models.S3Service{}),
			errorContains: "is not resolved",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			defer server.Close()
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			require.NotNil(t, rs, "the test REST client must be created")
			rs.SetSVMUUID(test.svmUUID)

			svc, err := rs.S3ServiceGet(ctx, "svm0")
			if test.errorContains != "" {
				assert.ErrorContains(t, err, test.errorContains, "S3ServiceGet must report the cause of the failure")
				assert.Nil(t, svc, "S3ServiceGet must return no svc on failure")
			} else {
				assert.NoError(t, err, "S3ServiceGet must succeed")
				assert.Equal(t, test.expected, svc, "S3ServiceGet must produce the expected svc")
			}
		})
	}
}

// TestOntapREST_S3BucketGet pins that S3BucketGet behaves as each row expects for: found, found without optional
// fields, no records, not found, backend return error, malformed response.
func TestOntapREST_S3BucketGet(t *testing.T) {
	expectedBucket := &Bucket{
		Name: "bucket1",
		UUID: "bucket-uuid-1",
		Policy: &BucketPolicy{Statements: []PolicyStatement{{
			Sid:        "sid1",
			Effect:     "allow",
			Principals: []string{"user1"},
			Actions:    []string{"GetObject"},
			Resources:  []string{"bucket1/*"},
		}}},
	}

	tests := []struct {
		name         string
		mockFunction func(w http.ResponseWriter, r *http.Request)
		expected     *Bucket
		assertErr    assert.ErrorAssertionFunc
	}{
		{"Found", mockJSONResponse(http.StatusOK, getS3BucketResponse()), expectedBucket, assert.NoError},
		{
			"FoundWithoutOptionalFields",
			mockJSONResponse(http.StatusOK, models.S3BucketSvmResponse{
				S3BucketSvmResponseInlineRecords: []*models.S3BucketSvm{{}},
			}),
			&Bucket{},
			assert.NoError,
		},
		{"NoRecords", mockJSONResponse(http.StatusOK, models.S3BucketSvmResponse{}), nil, assert.NoError},
		{"NotFound", mockRestError(http.StatusNotFound), nil, assert.NoError},
		{"BackendReturnError", mockRestError(http.StatusInternalServerError), nil, assert.Error},
		{"MalformedResponse", mockNilPayloadResponse, nil, assert.Error},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var query string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				query = r.URL.RawQuery
				test.mockFunction(w, r)
			}))
			defer server.Close()
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			require.NotNil(t, rs, "the test REST client must be created")

			bucket, err := rs.S3BucketGet(ctx, "bucket1")
			test.assertErr(t, err, "S3BucketGet must fail exactly for the failing rows")
			assert.Equal(t, test.expected, bucket, "S3BucketGet must produce the expected bucket")
			assert.Contains(t, query, "name=bucket1", "query must contain name=bucket1")
		})
	}
}

// TestOntapREST_S3BucketCreate pins that S3BucketCreate behaves as each row expects for: created synchronously,
// accepted job succeeded, accepted job missing, accepted job failed, create failed, bucket missing after create,
// bucket get failed after create.
func TestOntapREST_S3BucketCreate(t *testing.T) {
	bucketFound := mockJSONResponse(http.StatusOK, getS3BucketResponse())
	created := mockJSONResponse(http.StatusCreated, models.S3BucketSvmJobLinkResponse{})

	tests := []struct {
		name         string
		mockFunction func(w http.ResponseWriter, r *http.Request)
		assertErr    assert.ErrorAssertionFunc
	}{
		{"CreatedSynchronously", mockS3BucketCreate(created, bucketFound), assert.NoError},
		{"AcceptedJobSucceeded", mockS3BucketCreate(mockRequestAccepted, bucketFound), assert.NoError},
		{"AcceptedJobMissing", mockS3BucketCreate(mockRequestAcceptedJobFailed, bucketFound), assert.Error},
		{"AcceptedJobFailed", mockS3JobAccepted(mockJobResponseJobStateFailure), assert.Error},
		{"CreateFailed", mockRestError(http.StatusBadRequest), assert.Error},
		{
			"BucketMissingAfterCreate",
			mockS3BucketCreate(created, mockJSONResponse(http.StatusOK, models.S3BucketSvmResponse{})),
			assert.Error,
		},
		{
			"BucketGetFailedAfterCreate",
			mockS3BucketCreate(created, mockRestError(http.StatusInternalServerError)),
			assert.Error,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var posted models.S3BucketSvm
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost {
					assert.Equal(t, s3ServicePath+"/buckets", r.URL.Path,
						"S3BucketCreate must call the expected endpoint")
					assert.NoError(t, json.NewDecoder(r.Body).Decode(&posted), "the request body must be valid JSON")
				}
				test.mockFunction(w, r)
			}))
			defer server.Close()
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			require.NotNil(t, rs, "the test REST client must be created")

			bucket, err := rs.S3BucketCreate(ctx, BucketCreateConfig{
				Name:            "bucket1",
				Size:            1 << 30,
				VersioningState: "enabled",
				QoSPolicy:       "qos1",
			})
			test.assertErr(t, err, "S3BucketCreate must fail exactly for the failing rows")
			if err != nil {
				assert.Nil(t, bucket, "S3BucketCreate must return no bucket on failure")
			} else {
				assert.NoError(t, err, "S3BucketCreate must succeed")
				require.NotNil(t, bucket, "S3BucketCreate must produce bucket")
				assert.Equal(t, "bucket-uuid-1", bucket.UUID, "S3BucketCreate must produce the expected bucket.UUID")
			}
			if assert.NotNil(t, posted.Name, "S3BucketCreate must produce posted.Name") {
				assert.Equal(t, "bucket1", *posted.Name, "S3BucketCreate must produce the expected posted.Name")
				assert.Equal(t, int64(1<<30), *posted.Size, "S3BucketCreate must produce the expected posted.Size")
				assert.Equal(t, "enabled", *posted.VersioningState,
					"S3BucketCreate must produce the expected posted.VersioningState")
				assert.Equal(t, "qos1", *posted.QosPolicy.Name,
					"S3BucketCreate must produce the expected posted.QosPolicy.Name")
			}
		})
	}
}

// TestOntapREST_S3BucketCreate_OptionalFields pins that S3BucketCreate always sends the bucket name and sends
// size, versioning state and QoS policy only when each is set, so ONTAP applies its own default for the rest.
// It stays separate from TestOntapREST_S3BucketCreate because that table posts one fixed fully populated config.
func TestOntapREST_S3BucketCreate_OptionalFields(t *testing.T) {
	optionalFields := []string{"size", "versioning_state", "qos_policy"}

	tests := []struct {
		name       string
		config     BucketCreateConfig
		wantFields []string
	}{
		{"NameOnly", BucketCreateConfig{Name: "bucket1"}, nil},
		{"NegativeSizeOmitted", BucketCreateConfig{Name: "bucket1", Size: -1}, nil},
		{"SizeOnly", BucketCreateConfig{Name: "bucket1", Size: 1 << 30}, []string{"size"}},
		{
			"VersioningStateOnly",
			BucketCreateConfig{Name: "bucket1", VersioningState: "suspended"},
			[]string{"versioning_state"},
		},
		{"QoSPolicyOnly", BucketCreateConfig{Name: "bucket1", QoSPolicy: "qos1"}, []string{"qos_policy"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var posted map[string]any
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost {
					assert.NoError(t, json.NewDecoder(r.Body).Decode(&posted), "the request body must be valid JSON")
					mockJSONResponse(http.StatusCreated, models.S3BucketSvmJobLinkResponse{})(w, r)
					return
				}
				mockJSONResponse(http.StatusOK, getS3BucketResponse())(w, r)
			}))
			defer server.Close()
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			require.NotNil(t, rs, "the test REST client must be created")

			_, err := rs.S3BucketCreate(ctx, test.config)
			require.NoError(t, err, "S3BucketCreate must succeed against a server that creates the bucket")
			assert.Equal(t, "bucket1", posted["name"], "the bucket name must always be sent")
			for _, field := range optionalFields {
				if slices.Contains(test.wantFields, field) {
					assert.Contains(t, posted, field, "a set optional field must be sent")
				} else {
					assert.NotContains(t, posted, field, "an unset optional field must be omitted from the request")
				}
			}
		})
	}
}

// TestOntapREST_S3BucketDelete pins that S3BucketDelete behaves as each row expects for: deleted synchronously,
// accepted job succeeded, accepted job failed, accepted job missing, not found is idempotent, backend return error.
func TestOntapREST_S3BucketDelete(t *testing.T) {
	tests := []struct {
		name         string
		mockFunction func(w http.ResponseWriter, r *http.Request)
		assertErr    assert.ErrorAssertionFunc
	}{
		{"DeletedSynchronously", mockJSONResponse(http.StatusOK, models.S3BucketSvmJobLinkResponse{}), assert.NoError},
		{"AcceptedJobSucceeded", mockS3JobAccepted(mockJobResponse), assert.NoError},
		{"AcceptedJobFailed", mockS3JobAccepted(mockJobResponseJobStateFailure), assert.Error},
		{"AcceptedJobMissing", mockRequestAcceptedJobFailed, assert.Error},
		{"NotFoundIsIdempotent", mockRestError(http.StatusNotFound), assert.NoError},
		{"BackendReturnError", mockRestError(http.StatusInternalServerError), assert.Error},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodDelete {
					assert.Equal(t, s3ServicePath+"/buckets/bucket-uuid-1", r.URL.Path,
						"S3BucketDelete must call the expected endpoint")
				}
				test.mockFunction(w, r)
			}))
			defer server.Close()
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			require.NotNil(t, rs, "the test REST client must be created")

			err := rs.S3BucketDelete(ctx, "bucket-uuid-1")
			test.assertErr(t, err, "S3BucketDelete must fail exactly for the failing rows")
		})
	}
}

// TestOntapREST_S3BucketPolicySet pins that S3BucketPolicySet behaves as each row expects for: modified
// synchronously, accepted job succeeded, accepted job failed, backend return error, not found is an error.
func TestOntapREST_S3BucketPolicySet(t *testing.T) {
	policy := BucketPolicy{Statements: []PolicyStatement{
		{
			Sid:        "sid1",
			Effect:     "allow",
			Principals: []string{"user1", "user2"},
			Actions:    []string{"GetObject", "PutObject"},
			Resources:  []string{"bucket1", "bucket1/*"},
		},
		{Effect: "deny", Principals: []string{"*"}, Actions: []string{"DeleteObject"}},
	}}

	tests := []struct {
		name         string
		mockFunction func(w http.ResponseWriter, r *http.Request)
		assertErr    assert.ErrorAssertionFunc
	}{
		{"ModifiedSynchronously", mockJSONResponse(http.StatusOK, models.S3BucketSvmJobLinkResponse{}), assert.NoError},
		{"AcceptedJobSucceeded", mockS3JobAccepted(mockJobResponse), assert.NoError},
		{"AcceptedJobFailed", mockS3JobAccepted(mockJobResponseJobStateFailure), assert.Error},
		{"BackendReturnError", mockRestError(http.StatusBadRequest), assert.Error},
		{"NotFoundIsAnError", mockRestError(http.StatusNotFound), assert.Error},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var patched models.S3BucketSvm
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPatch {
					assert.Equal(t, s3ServicePath+"/buckets/bucket-uuid-1", r.URL.Path,
						"S3BucketPolicySet must call the expected endpoint")
					assert.NoError(t, json.NewDecoder(r.Body).Decode(&patched), "the request body must be valid JSON")
				}
				test.mockFunction(w, r)
			}))
			defer server.Close()
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			require.NotNil(t, rs, "the test REST client must be created")

			err := rs.S3BucketPolicySet(ctx, "bucket-uuid-1", policy)
			test.assertErr(t, err, "S3BucketPolicySet must fail exactly for the failing rows")

			require.NotNil(t, patched.Policy, "S3BucketPolicySet must produce patched.Policy")
			assert.Equal(t, &policy, bucketPolicyFromModel(patched.Policy),
				"S3BucketPolicySet must produce the expected bucketPolicyFromModel(patched.Policy)")
		})
	}
}

// TestOntapREST_S3UserGet pins that S3UserGet behaves as each row expects for: found, found without optional
// fields, not found, backend return error.
func TestOntapREST_S3UserGet(t *testing.T) {
	tests := []struct {
		name         string
		mockFunction func(w http.ResponseWriter, r *http.Request)
		expected     *User
		assertErr    assert.ErrorAssertionFunc
	}{
		{
			"Found",
			mockJSONResponse(http.StatusOK, models.S3User{
				Name: new("user1"), KeyID: new(int64(2)), AccessKey: new("AK"), SecretKey: new("SK"),
			}),
			&User{Name: "user1", KeyID: 2, AccessKey: "AK", SecretKey: "SK"},
			assert.NoError,
		},
		{"FoundWithoutOptionalFields", mockJSONResponse(http.StatusOK, models.S3User{}), &User{}, assert.NoError},
		{"NotFound", mockRestError(http.StatusNotFound), nil, assert.NoError},
		{"BackendReturnError", mockRestError(http.StatusInternalServerError), nil, assert.Error},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, s3ServicePath+"/users/user1", r.URL.Path, "S3UserGet must call the expected endpoint")
				test.mockFunction(w, r)
			}))
			defer server.Close()
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			require.NotNil(t, rs, "the test REST client must be created")

			user, err := rs.S3UserGet(ctx, "user1")
			test.assertErr(t, err, "S3UserGet must fail exactly for the failing rows")
			assert.Equal(t, test.expected, user, "S3UserGet must produce the expected user")
		})
	}
}

// TestOntapREST_S3UserCreate pins that S3UserCreate behaves as each row expects for: created, no records, nil
// record, missing secret key, missing access key, backend return error.
func TestOntapREST_S3UserCreate(t *testing.T) {
	userCreated := func(records ...*models.S3ServiceUserPostResponse) func(w http.ResponseWriter, r *http.Request) {
		return func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Location", s3ServicePath+"/users/user1")
			mockJSONResponse(http.StatusCreated, models.S3UserPostPatchResponse{
				S3UserPostPatchResponseInlineRecords: records,
			})(w, r)
		}
	}

	tests := []struct {
		name          string
		mockFunction  func(w http.ResponseWriter, r *http.Request)
		expected      *User
		errorContains string
	}{
		{
			name:         "Created",
			mockFunction: userCreated(&models.S3ServiceUserPostResponse{AccessKey: new("AK"), SecretKey: new("SK")}),
			expected: &User{
				Name: "user1", Location: s3ServicePath + "/users/user1", AccessKey: "AK", SecretKey: "SK",
			},
		},
		{
			name:          "NoRecords",
			mockFunction:  userCreated(),
			errorContains: "no credential record",
		},
		{
			name:          "NilRecord",
			mockFunction:  userCreated(nil),
			errorContains: "no credential record",
		},
		{
			name:          "MissingSecretKey",
			mockFunction:  userCreated(&models.S3ServiceUserPostResponse{AccessKey: new("AK")}),
			errorContains: "empty credentials",
		},
		{
			name:          "MissingAccessKey",
			mockFunction:  userCreated(&models.S3ServiceUserPostResponse{SecretKey: new("SK")}),
			errorContains: "empty credentials",
		},
		{
			name:          "BackendReturnError",
			mockFunction:  mockRestError(http.StatusConflict),
			errorContains: "rest error",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var posted models.S3User
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, http.MethodPost, r.Method, "S3UserCreate must send a POST request")
				assert.Equal(t, s3ServicePath+"/users", r.URL.Path, "S3UserCreate must call the expected endpoint")
				assert.NoError(t, json.NewDecoder(r.Body).Decode(&posted), "the request body must be valid JSON")
				test.mockFunction(w, r)
			}))
			defer server.Close()
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			require.NotNil(t, rs, "the test REST client must be created")

			user, err := rs.S3UserCreate(ctx, "user1")
			if test.errorContains != "" {
				assert.ErrorContains(t, err, test.errorContains, "S3UserCreate must report the cause of the failure")
				assert.Nil(t, user, "S3UserCreate must return no user on failure")
			} else {
				assert.NoError(t, err, "S3UserCreate must succeed")
				assert.Equal(t, test.expected, user, "S3UserCreate must produce the expected user")
			}
			if assert.NotNil(t, posted.Name, "S3UserCreate must produce posted.Name") {
				assert.Equal(t, "user1", *posted.Name, "S3UserCreate must produce the expected posted.Name")
			}
		})
	}
}

// TestOntapREST_S3IdempotentDeletes pins that S3IdempotentDeletes behaves as each row expects for: s3 user delete,
// s3 policy delete, s3 group delete, deleted, not found is idempotent, backend return error.
func TestOntapREST_S3IdempotentDeletes(t *testing.T) {
	deleters := []struct {
		name          string
		expectedPath  string
		expectedQuery string // the "name" filter; a collection DELETE without it would remove every group
		deleteFn      func(rs *RestClient) error
	}{
		{"S3UserDelete", s3ServicePath + "/users/name1", "", func(rs *RestClient) error {
			return rs.S3UserDelete(ctx, "name1")
		}},
		{"S3PolicyDelete", s3ServicePath + "/policies/name1", "", func(rs *RestClient) error {
			return rs.S3PolicyDelete(ctx, "name1")
		}},
		{"S3GroupDelete", s3ServicePath + "/groups", "name1", func(rs *RestClient) error {
			return rs.S3GroupDelete(ctx, "name1")
		}},
	}
	tests := []struct {
		name         string
		mockFunction func(w http.ResponseWriter, r *http.Request)
		assertErr    assert.ErrorAssertionFunc
	}{
		{"Deleted", mockJSONResponse(http.StatusOK, nil), assert.NoError},
		{"NotFoundIsIdempotent", mockRestError(http.StatusNotFound), assert.NoError},
		{"BackendReturnError", mockRestError(http.StatusInternalServerError), assert.Error},
	}
	for _, deleter := range deleters {
		for _, test := range tests {
			t.Run(deleter.name+"_"+test.name, func(t *testing.T) {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					assert.Equal(t, http.MethodDelete, r.Method, "S3IdempotentDeletes must send a DELETE request")
					assert.Equal(t, deleter.expectedPath, r.URL.Path,
						"S3IdempotentDeletes must call the expected endpoint")
					assert.Equal(t, deleter.expectedQuery, r.URL.Query().Get("name"),
						"the delete must be filtered to exactly the named object")
					test.mockFunction(w, r)
				}))
				defer server.Close()
				rs := newRestClient(server.Listener.Addr().String(), server.Client())
				require.NotNil(t, rs, "the test REST client must be created")

				err := deleter.deleteFn(rs)
				test.assertErr(t, err, "S3IdempotentDeletes must fail exactly for the failing rows")
			})
		}
	}
}

// TestOntapREST_S3PolicyCreate pins that S3PolicyCreate behaves as each row expects for: created, backend return
// error.
func TestOntapREST_S3PolicyCreate(t *testing.T) {
	statements := []SVMPolicyStatement{
		{Sid: "sid1", Effect: "allow", Actions: []string{"GetObject", "PutObject"}, Resources: []string{"b", "b/*"}},
		{Effect: "deny", Actions: []string{"*"}},
	}

	tests := []struct {
		name         string
		mockFunction func(w http.ResponseWriter, r *http.Request)
		assertErr    assert.ErrorAssertionFunc
	}{
		{"Created", mockJSONResponse(http.StatusCreated, models.S3PolicyResponse{}), assert.NoError},
		{"BackendReturnError", mockRestError(http.StatusConflict), assert.Error},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var posted models.S3Policy
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, http.MethodPost, r.Method, "S3PolicyCreate must send a POST request")
				assert.Equal(t, s3ServicePath+"/policies", r.URL.Path, "S3PolicyCreate must call the expected endpoint")
				assert.NoError(t, json.NewDecoder(r.Body).Decode(&posted), "the request body must be valid JSON")
				test.mockFunction(w, r)
			}))
			defer server.Close()
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			require.NotNil(t, rs, "the test REST client must be created")

			err := rs.S3PolicyCreate(ctx, "policy1", statements)
			test.assertErr(t, err, "S3PolicyCreate must fail exactly for the failing rows")

			require.NotNil(t, posted.Name, "S3PolicyCreate must produce posted.Name")
			assert.Equal(t, "policy1", *posted.Name, "S3PolicyCreate must produce the expected posted.Name")
			require.Len(t, posted.S3PolicyInlineStatements, 2,
				"S3PolicyCreate must produce 2 posted.S3PolicyInlineStatements")
			first := posted.S3PolicyInlineStatements[0]
			assert.Equal(t, "sid1", *first.Sid, "S3PolicyCreate must produce the expected first.Sid")
			assert.Equal(t, "allow", *first.Effect, "S3PolicyCreate must produce the expected first.Effect")
			assert.Len(t, first.S3PolicyStatementInlineActions, 2,
				"S3PolicyCreate must produce 2 first.S3PolicyStatementInlineActions")
			assert.Len(t, first.S3PolicyStatementInlineResources, 2,
				"S3PolicyCreate must produce 2 first.S3PolicyStatementInlineResources")
			assert.Nil(t, posted.S3PolicyInlineStatements[1].Sid,
				"S3PolicyCreate must return no posted.S3PolicyInlineStatements[1].Sid on failure")
		})
	}
}

// TestOntapREST_S3PolicyGet pins that S3PolicyGet behaves as each row expects for: found, name missing, not found,
// backend return error.
func TestOntapREST_S3PolicyGet(t *testing.T) {
	tests := []struct {
		name         string
		mockFunction func(w http.ResponseWriter, r *http.Request)
		expected     *SVMPolicy
		assertErr    assert.ErrorAssertionFunc
	}{
		{
			"Found",
			mockJSONResponse(http.StatusOK, models.S3Policy{Name: new("policy1")}),
			&SVMPolicy{Name: "policy1"},
			assert.NoError,
		},
		{"NameMissing", mockJSONResponse(http.StatusOK, models.S3Policy{}), nil, assert.NoError},
		{"NotFound", mockRestError(http.StatusNotFound), nil, assert.NoError},
		{"BackendReturnError", mockRestError(http.StatusInternalServerError), nil, assert.Error},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, s3ServicePath+"/policies/policy1", r.URL.Path,
					"S3PolicyGet must call the expected endpoint")
				test.mockFunction(w, r)
			}))
			defer server.Close()
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			require.NotNil(t, rs, "the test REST client must be created")

			policy, err := rs.S3PolicyGet(ctx, "policy1")
			test.assertErr(t, err, "S3PolicyGet must fail exactly for the failing rows")
			assert.Equal(t, test.expected, policy, "S3PolicyGet must produce the expected policy")
		})
	}
}

// TestOntapREST_S3GroupCreate pins that S3GroupCreate behaves as each row expects for: created, backend return
// error.
func TestOntapREST_S3GroupCreate(t *testing.T) {
	tests := []struct {
		name         string
		mockFunction func(w http.ResponseWriter, r *http.Request)
		assertErr    assert.ErrorAssertionFunc
	}{
		{"Created", mockJSONResponse(http.StatusCreated, models.S3GroupResponse{}), assert.NoError},
		{"BackendReturnError", mockRestError(http.StatusBadRequest), assert.Error},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var posted models.S3Group
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, http.MethodPost, r.Method, "S3GroupCreate must send a POST request")
				assert.Equal(t, s3ServicePath+"/groups", r.URL.Path, "S3GroupCreate must call the expected endpoint")
				assert.NoError(t, json.NewDecoder(r.Body).Decode(&posted), "the request body must be valid JSON")
				test.mockFunction(w, r)
			}))
			defer server.Close()
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			require.NotNil(t, rs, "the test REST client must be created")

			err := rs.S3GroupCreate(ctx, "group1", []string{"user1", "user2"}, []string{"policy1"})
			test.assertErr(t, err, "S3GroupCreate must fail exactly for the failing rows")

			require.NotNil(t, posted.Name, "S3GroupCreate must produce posted.Name")
			assert.Equal(t, "group1", *posted.Name, "S3GroupCreate must produce the expected posted.Name")
			require.Len(t, posted.S3GroupInlineUsers, 2, "S3GroupCreate must produce 2 posted.S3GroupInlineUsers")
			assert.Equal(t, "user2", *posted.S3GroupInlineUsers[1].Name,
				"S3GroupCreate must produce the expected posted.S3GroupInlineUsers[1].Name")
			require.Len(t, posted.S3GroupInlinePolicies, 1, "S3GroupCreate must produce 1 posted.S3GroupInlinePolicies")
			assert.Equal(t, "policy1", *posted.S3GroupInlinePolicies[0].Name,
				"S3GroupCreate must produce the expected posted.S3GroupInlinePolicies[0].Name")
		})
	}
}

// TestOntapREST_S3GroupGet pins that S3GroupGet behaves as each row expects for: found, name missing, no records,
// not found, backend return error.
func TestOntapREST_S3GroupGet(t *testing.T) {
	tests := []struct {
		name         string
		mockFunction func(w http.ResponseWriter, r *http.Request)
		expected     *Group
		assertErr    assert.ErrorAssertionFunc
	}{
		{
			"Found",
			mockJSONResponse(http.StatusOK, models.S3GroupResponse{
				S3GroupResponseInlineRecords: []*models.S3Group{{Name: new("group1")}},
			}),
			&Group{Name: "group1"},
			assert.NoError,
		},
		{
			"NameMissing",
			mockJSONResponse(http.StatusOK, models.S3GroupResponse{
				S3GroupResponseInlineRecords: []*models.S3Group{{}},
			}),
			nil,
			assert.NoError,
		},
		{"NoRecords", mockJSONResponse(http.StatusOK, models.S3GroupResponse{}), nil, assert.NoError},
		{"NotFound", mockRestError(http.StatusNotFound), nil, assert.NoError},
		{"BackendReturnError", mockRestError(http.StatusInternalServerError), nil, assert.Error},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, s3ServicePath+"/groups", r.URL.Path, "S3GroupGet must call the expected endpoint")
				assert.Equal(t, "group1", r.URL.Query().Get("name"),
					"S3GroupGet must send the expected name query parameter")
				test.mockFunction(w, r)
			}))
			defer server.Close()
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			require.NotNil(t, rs, "the test REST client must be created")

			group, err := rs.S3GroupGet(ctx, "group1")
			test.assertErr(t, err, "S3GroupGet must fail exactly for the failing rows")
			assert.Equal(t, test.expected, group, "S3GroupGet must produce the expected group")
		})
	}
}

// TestBucketFromModel pins that bucketFromModel maps a nil model to nil, leaves absent fields empty, and copies
// the name, UUID and converted policy of a populated model.
func TestBucketFromModel(t *testing.T) {
	bucketUUID := strfmt.UUID("bucket-uuid-1")
	policy := &models.S3BucketSvmInlinePolicy{Statements: []*models.S3BucketPolicyStatement{{Sid: new("sid1")}}}

	tests := []struct {
		name     string
		model    *models.S3BucketSvm
		expected *Bucket
	}{
		{"Nil", nil, nil},
		{"FieldsAbsent", &models.S3BucketSvm{}, &Bucket{}},
		{
			"NameAndUUIDWithoutPolicy",
			&models.S3BucketSvm{Name: new("bucket1"), UUID: &bucketUUID},
			&Bucket{Name: "bucket1", UUID: "bucket-uuid-1"},
		},
		{
			"WithPolicy",
			&models.S3BucketSvm{Name: new("bucket1"), UUID: &bucketUUID, Policy: policy},
			&Bucket{
				Name:   "bucket1",
				UUID:   "bucket-uuid-1",
				Policy: &BucketPolicy{Statements: []PolicyStatement{{Sid: "sid1"}}},
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			assert.Equal(t, test.expected, bucketFromModel(test.model),
				"bucketFromModel must copy exactly the fields present on the model")
		})
	}
}

// TestBucketPolicyFromModel pins that bucketPolicyFromModel maps a nil model to nil, skips nil statements and nil
// list entries, and copies every present statement field.
func TestBucketPolicyFromModel(t *testing.T) {
	tests := []struct {
		name     string
		model    *models.S3BucketSvmInlinePolicy
		expected *BucketPolicy
	}{
		{"Nil", nil, nil},
		{"NoStatements", &models.S3BucketSvmInlinePolicy{}, &BucketPolicy{}},
		{
			"StatementFieldsAbsent",
			&models.S3BucketSvmInlinePolicy{Statements: []*models.S3BucketPolicyStatement{{}}},
			&BucketPolicy{Statements: []PolicyStatement{{}}},
		},
		{
			"NilEntriesSkipped",
			&models.S3BucketSvmInlinePolicy{Statements: []*models.S3BucketPolicyStatement{
				nil,
				{
					Effect:                                  new("allow"),
					Sid:                                     new("sid1"),
					S3BucketPolicyStatementInlinePrincipals: []*string{new("user1"), nil, new("user2")},
					S3BucketPolicyStatementInlineActions:    []*string{nil, new("GetObject")},
					S3BucketPolicyStatementInlineResources:  []*string{new("bucket1/*"), nil},
				},
				{Effect: new("deny"), Sid: new("sid2")},
			}},
			&BucketPolicy{Statements: []PolicyStatement{
				{
					Sid:        "sid1",
					Effect:     "allow",
					Principals: []string{"user1", "user2"},
					Actions:    []string{"GetObject"},
					Resources:  []string{"bucket1/*"},
				},
				{Sid: "sid2", Effect: "deny"},
			}},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			assert.Equal(t, test.expected, bucketPolicyFromModel(test.model),
				"bucketPolicyFromModel must keep every non-nil statement and entry in order")
		})
	}
}

// TestGetGenericJobLinkFromS3BucketSvmJobLinkResponse pins that the S3 bucket job link helper yields an empty job
// link for a nil response and carries the job of a populated response through unchanged.
func TestGetGenericJobLinkFromS3BucketSvmJobLinkResponse(t *testing.T) {
	job := &models.JobLink{UUID: new(strfmt.UUID("s3-job-uuid"))}

	tests := []struct {
		name     string
		response *models.S3BucketSvmJobLinkResponse
		expected *models.JobLinkResponse
	}{
		{"Nil", nil, &models.JobLinkResponse{}},
		{"NoJob", &models.S3BucketSvmJobLinkResponse{}, &models.JobLinkResponse{}},
		{"WithJob", &models.S3BucketSvmJobLinkResponse{Job: job}, &models.JobLinkResponse{Job: job}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			assert.Equal(t, test.expected, getGenericJobLinkFromS3BucketSvmJobLinkResponse(test.response),
				"the generic job link must carry exactly the job of the S3 bucket response")
		})
	}
}

// TestIsRestNotFoundError pins that IsRestNotFoundError behaves as each row expects for: nil, plain error, apierror
// not found, apierror server error, wrapped apierror not found, coded not found, coded server error.
func TestIsRestNotFoundError(t *testing.T) {
	tests := []struct {
		name     string
		err      error
		expected bool
	}{
		{"Nil", nil, false},
		{"PlainError", fmt.Errorf("boom"), false},
		{"APIErrorNotFound", runtime.NewAPIError("op", nil, http.StatusNotFound), true},
		{"APIErrorServerError", runtime.NewAPIError("op", nil, http.StatusInternalServerError), false},
		{
			"WrappedAPIErrorNotFound",
			fmt.Errorf("wrapped: %w", runtime.NewAPIError("op", nil, http.StatusNotFound)),
			true,
		},
		{"CodedNotFound", storage.NewVolumeGetDefault(http.StatusNotFound), true},
		{"CodedServerError", storage.NewVolumeGetDefault(http.StatusInternalServerError), false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			assert.Equal(t, test.expected, isRestNotFoundError(test.err),
				"IsRestNotFoundError must produce the expected isRestNotFoundError(test.err)")
		})
	}
}

// TestGetGenericJobLinkFromStorageUnitJobLink pins that the storage unit job link helper yields an empty job link
// for a nil response and carries the job of a populated response through unchanged.
func TestGetGenericJobLinkFromStorageUnitJobLink(t *testing.T) {
	job := &models.JobLink{UUID: new(strfmt.UUID("su-job-uuid"))}

	tests := []struct {
		name     string
		response *models.StorageUnitJobLinkResponse
		expected *models.JobLinkResponse
	}{
		{"Nil", nil, &models.JobLinkResponse{}},
		{"NoJob", &models.StorageUnitJobLinkResponse{}, &models.JobLinkResponse{}},
		{"WithJob", &models.StorageUnitJobLinkResponse{Job: job}, &models.JobLinkResponse{Job: job}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			assert.Equal(t, test.expected, getGenericJobLinkFromStorageUnitJobLink(test.response),
				"the generic job link must carry exactly the job of the storage unit response")
		})
	}
}

// TestGetGenericJobLinkFromStorageUnitSnapshotJobLink pins that the storage unit snapshot job link helper yields an
// empty job link for a nil response and carries the job of a populated response through unchanged.
func TestGetGenericJobLinkFromStorageUnitSnapshotJobLink(t *testing.T) {
	job := &models.JobLink{UUID: new(strfmt.UUID("su-snapshot-job-uuid"))}

	tests := []struct {
		name     string
		response *models.StorageUnitSnapshotJobLinkResponse
		expected *models.JobLinkResponse
	}{
		{"Nil", nil, &models.JobLinkResponse{}},
		{"NoJob", &models.StorageUnitSnapshotJobLinkResponse{}, &models.JobLinkResponse{}},
		{"WithJob", &models.StorageUnitSnapshotJobLinkResponse{Job: job}, &models.JobLinkResponse{Job: job}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			assert.Equal(t, test.expected, getGenericJobLinkFromStorageUnitSnapshotJobLink(test.response),
				"the generic job link must carry exactly the job of the storage unit snapshot response")
		})
	}
}

// TestGetGenericJobLinkFromCGJobLink pins that the consistency group job link helper yields an empty job link for
// a nil response and carries the job of a populated response through unchanged.
func TestGetGenericJobLinkFromCGJobLink(t *testing.T) {
	job := &models.JobLink{UUID: new(strfmt.UUID("cg-job-uuid"))}

	tests := []struct {
		name     string
		response *models.ConsistencyGroupJobLinkResponse
		expected *models.JobLinkResponse
	}{
		{"Nil", nil, &models.JobLinkResponse{}},
		{"NoJob", &models.ConsistencyGroupJobLinkResponse{}, &models.JobLinkResponse{}},
		{"WithJob", &models.ConsistencyGroupJobLinkResponse{Job: job}, &models.JobLinkResponse{Job: job}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			assert.Equal(t, test.expected, getGenericJobLinkFromCGJobLink(test.response),
				"the generic job link must carry exactly the job of the consistency group response")
		})
	}
}

// TestGetGenericJobLinkFromCGSnapshotJobLink pins that the consistency group snapshot job link helper yields an
// empty job link for a nil response and carries the job of a populated response through unchanged.
func TestGetGenericJobLinkFromCGSnapshotJobLink(t *testing.T) {
	job := &models.JobLink{UUID: new(strfmt.UUID("cg-snapshot-job-uuid"))}

	tests := []struct {
		name     string
		response *models.ConsistencyGroupSnapshotJobLinkResponse
		expected *models.JobLinkResponse
	}{
		{"Nil", nil, &models.JobLinkResponse{}},
		{"NoJob", &models.ConsistencyGroupSnapshotJobLinkResponse{}, &models.JobLinkResponse{}},
		{"WithJob", &models.ConsistencyGroupSnapshotJobLinkResponse{Job: job}, &models.JobLinkResponse{Job: job}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			assert.Equal(t, test.expected, getGenericJobLinkFromCGSnapshotJobLink(test.response),
				"the generic job link must carry exactly the job of the consistency group snapshot response")
		})
	}
}

// TestOntapREST_VolumeDestroyByUUID pins that VolumeDestroyByUUID behaves as each row expects for: deleted
// synchronously, accepted job succeeded, accepted job failed, not found, backend return error.
func TestOntapREST_VolumeDestroyByUUID(t *testing.T) {
	tests := []struct {
		name             string
		mockFunction     func(w http.ResponseWriter, r *http.Request)
		assertErr        assert.ErrorAssertionFunc
		isNotFoundExpect bool
	}{
		{
			"DeletedSynchronously",
			mockJSONResponse(http.StatusOK, models.VolumeJobLinkResponse{}),
			assert.NoError,
			false,
		},
		{"AcceptedJobSucceeded", mockS3JobAccepted(mockJobResponse), assert.NoError, false},
		{"AcceptedJobFailed", mockS3JobAccepted(mockJobResponseJobStateFailure), assert.Error, false},
		{"NotFound", mockRestError(http.StatusNotFound), assert.Error, true},
		{"BackendReturnError", mockRestError(http.StatusInternalServerError), assert.Error, false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodDelete {
					assert.Equal(t, "/api/storage/volumes/vol-uuid", r.URL.Path,
						"VolumeDestroyByUUID must call the expected endpoint")
					assert.Equal(t, "true", r.URL.Query().Get("force"),
						"VolumeDestroyByUUID must send the expected force query parameter")
				}
				test.mockFunction(w, r)
			}))
			defer server.Close()
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			require.NotNil(t, rs, "the test REST client must be created")

			err := rs.VolumeDestroyByUUID(ctx, "vol-uuid", true)
			test.assertErr(t, err, "VolumeDestroyByUUID must fail exactly for the failing rows")
			assert.Equal(t, test.isNotFoundExpect, errors.IsNotFoundError(err),
				"VolumeDestroyByUUID must classify the error as NotFoundError exactly when expected")
		})
	}
}

// mockVolumeModify serves volume lookups from the supplied records and delegates PATCH to patchFn.
func mockVolumeModify(
	volumes []*models.Volume, patchFn func(w http.ResponseWriter, r *http.Request),
) func(w http.ResponseWriter, r *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/cluster/jobs/1234":
			mockJobResponse(w, r)
		case r.Method == http.MethodPatch:
			patchFn(w, r)
		default:
			setHTTPResponseHeader(w, http.StatusOK)
			json.NewEncoder(w).Encode(models.VolumeResponse{
				VolumeResponseInlineRecords: volumes,
				NumRecords:                  new(int64(len(volumes))),
			})
		}
	}
}

// TestOntapREST_VolumeModify pins that VolumeModify behaves as each row expects for: all fields changed, extant
// fields absent, patch job failed, patch failed, volume not found, volume uuidnil, volume lookup failed.
func TestOntapREST_VolumeModify(t *testing.T) {
	unencryptedVolume := getVolumeInfo()
	unencryptedVolume.Encryption.Enabled = new(false)
	bareVolume := &models.Volume{Name: new("fakeVolume"), UUID: new("fakeUUID")}
	volumeUUIDNil := &models.Volume{Name: new("fakeVolume")}

	tests := []struct {
		name         string
		mockFunction func(w http.ResponseWriter, r *http.Request)
		assertErr    assert.ErrorAssertionFunc
	}{
		{
			"AllFieldsChanged",
			mockVolumeModify([]*models.Volume{unencryptedVolume}, mockRequestAccepted),
			assert.NoError,
		},
		{"ExtantFieldsAbsent", mockVolumeModify([]*models.Volume{bareVolume}, mockRequestAccepted), assert.NoError},
		{"PatchJobFailed", mockVolumeModify([]*models.Volume{bareVolume}, mockRequestAcceptedJobFailed), assert.Error},
		{
			"PatchFailed",
			mockVolumeModify([]*models.Volume{bareVolume}, mockRestError(http.StatusInternalServerError)),
			assert.Error,
		},
		{"VolumeNotFound", mockVolumeModify([]*models.Volume{}, mockRequestAccepted), assert.Error},
		{"VolumeUUIDNil", mockVolumeModify([]*models.Volume{volumeUUIDNil}, mockRequestAccepted), assert.Error},
		{"VolumeLookupFailed", mockRestError(http.StatusInternalServerError), assert.Error},
	}

	volume := Volume{
		Name:            "fakeVolume",
		Comment:         "new comment",
		Encrypt:         new(true),
		SnapshotReserve: 10,
		SpaceReserve:    "volume",
	}
	modifyFns := map[string]func(rs *RestClient) error{
		models.VolumeStyleFlexvol:   func(rs *RestClient) error { return rs.VolumeModify(ctx, volume) },
		models.VolumeStyleFlexgroup: func(rs *RestClient) error { return rs.FlexgroupModify(ctx, volume) },
	}
	for style, modifyFn := range modifyFns {
		for _, test := range tests {
			t.Run(style+"_"+test.name, func(t *testing.T) {
				var patched *models.Volume
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch {
					case r.Method == http.MethodGet && r.URL.Path == "/api/storage/volumes":
						assert.Equal(t, style, r.URL.Query().Get("style"),
							"the volume lookup must be filtered by the volume style of the caller")
						assert.Equal(t, "fakeVolume", r.URL.Query().Get("name"),
							"the volume lookup must be filtered by the volume name")
						assert.Equal(t, "1234", r.URL.Query().Get("svm.uuid"),
							"the volume lookup must be scoped to the client SVM")
					case r.Method == http.MethodPatch:
						assert.Equal(t, "/api/storage/volumes/fakeUUID", r.URL.Path,
							"the PATCH must target the UUID of the volume that was looked up")
						patched = &models.Volume{}
						if !assert.NoError(t, json.NewDecoder(r.Body).Decode(patched), "the PATCH body must be JSON") {
							http.Error(w, "bad body", http.StatusBadRequest)
							return
						}
					}
					test.mockFunction(w, r)
				}))
				defer server.Close()
				rs := newRestClient(server.Listener.Addr().String(), server.Client())
				require.NotNil(t, rs, "the test REST client must be created")

				err := modifyFn(rs)
				test.assertErr(t, err, "VolumeModify must fail exactly for the failing rows")
				if err == nil {
					require.NotNil(t, patched, "VolumeModify must produce patched")
					assert.Equal(t, "new comment", *patched.Comment,
						"VolumeModify must produce the expected patched.Comment")
					assert.True(t, *patched.Encryption.Enabled, "VolumeModify: patched.Encryption.Enabled must be true")
					assert.Equal(t, int64(10), *patched.Space.Snapshot.ReservePercent,
						"VolumeModify must produce the expected patched.Space.Snapshot.ReservePercent")
					assert.Equal(t, "volume", *patched.Guarantee.Type,
						"VolumeModify must produce the expected patched.Guarantee.Type")
				}
			})
		}
	}
}

// TestOntapREST_VolumeModify_NoChanges pins that a FlexVol or FlexGroup modify whose values all match the
// existing volume sends an empty PATCH body. It stays separate from TestOntapREST_VolumeModify because that
// table modifies one fixed volume and asserts every field is patched.
func TestOntapREST_VolumeModify_NoChanges(t *testing.T) {
	unchanged := Volume{
		Name:            "fakeVolume",
		Encrypt:         new(true),
		SnapshotReserve: 20,
		SpaceReserve:    "none",
	}

	tests := []struct {
		name     string
		modifyFn func(rs *RestClient) error
	}{
		{models.VolumeStyleFlexvol, func(rs *RestClient) error { return rs.VolumeModify(ctx, unchanged) }},
		{models.VolumeStyleFlexgroup, func(rs *RestClient) error { return rs.FlexgroupModify(ctx, unchanged) }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var patched map[string]any
			server := httptest.NewServer(http.HandlerFunc(mockVolumeModify([]*models.Volume{getVolumeInfo()},
				func(w http.ResponseWriter, r *http.Request) {
					assert.NoError(t, json.NewDecoder(r.Body).Decode(&patched), "the request body must be valid JSON")
					mockRequestAccepted(w, r)
				})))
			defer server.Close()
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			require.NotNil(t, rs, "the test REST client must be created")

			require.NoError(t, test.modifyFn(rs), "a modify with no changes must succeed")
			require.NotNil(t, patched, "the PATCH must still be sent when nothing changed")
			assert.Empty(t, patched, "no unchanged field may be sent")
		})
	}
}

// TestOntapREST_VolumeRecoveryQueuePurge pins that VolumeRecoveryQueuePurge behaves as each row expects for:
// accepted, unexpected status, server error.
func TestOntapREST_VolumeRecoveryQueuePurge(t *testing.T) {
	tests := []struct {
		name       string
		statusCode int
		assertErr  assert.ErrorAssertionFunc
	}{
		{"Accepted", http.StatusAccepted, assert.NoError},
		{"UnexpectedStatus", http.StatusOK, assert.Error},
		{"ServerError", http.StatusInternalServerError, assert.Error},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var body map[string]string
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, http.MethodPost, r.Method, "VolumeRecoveryQueuePurge must send a POST request")
				assert.Equal(t, "/api/private/cli/volume/recovery-queue/purge", r.URL.Path,
					"VolumeRecoveryQueuePurge must call the expected endpoint")
				user, pass, ok := r.BasicAuth()
				assert.True(t, ok, "VolumeRecoveryQueuePurge: ok must be true")
				assert.Equal(t, "username", user, "VolumeRecoveryQueuePurge must produce the expected user")
				assert.Equal(t, "password", pass, "VolumeRecoveryQueuePurge must produce the expected pass")
				assert.NoError(t, json.NewDecoder(r.Body).Decode(&body), "the request body must be valid JSON")
				setHTTPResponseHeader(w, test.statusCode)
				w.Write([]byte(`{}`))
			}))
			defer server.Close()
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			require.NotNil(t, rs, "the test REST client must be created")

			err := rs.VolumeRecoveryQueuePurge(ctx, "vol1_1234")
			test.assertErr(t, err, "VolumeRecoveryQueuePurge must fail exactly for the failing rows")
			assert.Equal(t, map[string]string{"vserver": "svm0", "volume": "vol1_1234"}, body,
				"VolumeRecoveryQueuePurge must produce the expected body")
		})
	}
}

// TestOntapREST_VolumeRecoveryQueue_ConnectionError pins that the recovery queue purge and name lookup return the
// transport failure instead of treating it as success. It stays separate from the purge and name lookup tables
// because their loops always serve the request from a live server.
func TestOntapREST_VolumeRecoveryQueue_ConnectionError(t *testing.T) {
	tests := []struct {
		name string
		call func(t *testing.T, rs *RestClient) error
	}{
		{"Purge", func(_ *testing.T, rs *RestClient) error { return rs.VolumeRecoveryQueuePurge(ctx, "vol1") }},
		{
			"GetName",
			func(t *testing.T, rs *RestClient) error {
				name, err := rs.VolumeRecoveryQueueGetName(ctx, "vol1")
				assert.Empty(t, name, "a name lookup that cannot reach ONTAP must return no name")
				return err
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
			addr := server.Listener.Addr().String()
			server.Close()
			rs := newRestClient(addr, nil)
			require.NotNil(t, rs, "the test REST client must be created")

			var urlErr *url.Error
			assert.ErrorAs(t, test.call(t, rs), &urlErr,
				"a request that cannot reach ONTAP must return the transport error")
		})
	}
}

// TestOntapREST_VolumeRecoveryQueueGetName pins that VolumeRecoveryQueueGetName behaves as each row expects for:
// found, not found, multiple matches, malformed body, unexpected status.
func TestOntapREST_VolumeRecoveryQueueGetName(t *testing.T) {
	tests := []struct {
		name             string
		statusCode       int
		body             string
		expected         string
		assertErr        assert.ErrorAssertionFunc
		isNotFoundExpect bool
	}{
		{"Found", http.StatusOK, `{"records":[{"volume":"vol1_1234"}]}`, "vol1_1234", assert.NoError, false},
		{"NotFound", http.StatusOK, `{"records":[]}`, "", assert.Error, true},
		{"MultipleMatches", http.StatusOK, `{"records":[{"volume":"a"},{"volume":"b"}]}`, "", assert.Error, false},
		{"MalformedBody", http.StatusOK, `not json`, "", assert.Error, false},
		{"UnexpectedStatus", http.StatusInternalServerError, `{}`, "", assert.Error, false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, http.MethodGet, r.Method, "VolumeRecoveryQueueGetName must send a GET request")
				assert.Equal(t, "/api/private/cli/volume/recovery-queue", r.URL.Path,
					"VolumeRecoveryQueueGetName must call the expected endpoint")
				assert.Equal(t, "svm0", r.URL.Query().Get("vserver"),
					"VolumeRecoveryQueueGetName must send the expected vserver query parameter")
				assert.Equal(t, "vol1*", r.URL.Query().Get("volume"),
					"VolumeRecoveryQueueGetName must send the expected volume query parameter")
				setHTTPResponseHeader(w, test.statusCode)
				w.Write([]byte(test.body))
			}))
			defer server.Close()
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			require.NotNil(t, rs, "the test REST client must be created")

			name, err := rs.VolumeRecoveryQueueGetName(ctx, "vol1")
			test.assertErr(t, err, "VolumeRecoveryQueueGetName must fail exactly for the failing rows")
			assert.Equal(t, test.expected, name, "VolumeRecoveryQueueGetName must produce the expected name")
			assert.Equal(t, test.isNotFoundExpect, errors.IsNotFoundError(err),
				"VolumeRecoveryQueueGetName must classify the error as NotFoundError exactly when expected")
		})
	}
}

func mockConsistencyGroup(
	cgUUID *string, writeFn func(w http.ResponseWriter, r *http.Request),
) func(w http.ResponseWriter, r *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/cluster/jobs/1234":
			mockJobResponse(w, r)
		case r.Method == http.MethodGet && r.URL.Path == "/api/application/consistency-groups":
			setHTTPResponseHeader(w, http.StatusOK)
			json.NewEncoder(w).Encode(models.ConsistencyGroupResponse{
				NumRecords: new(int64(1)),
				ConsistencyGroupResponseInlineRecords: []*models.ConsistencyGroupResponseInlineRecordsInlineArrayItem{
					{Name: new("cg1"), UUID: cgUUID},
				},
			})
		default:
			writeFn(w, r)
		}
	}
}

// TestOntapREST_ConsistencyGroupCreateAndWait pins that ConsistencyGroupCreateAndWait behaves as each row expects
// for: accepted job succeeded, accepted job failed, backend return error.
func TestOntapREST_ConsistencyGroupCreateAndWait(t *testing.T) {
	tests := []struct {
		name         string
		mockFunction func(w http.ResponseWriter, r *http.Request)
		assertErr    assert.ErrorAssertionFunc
	}{
		{"AcceptedJobSucceeded", mockS3JobAccepted(mockJobResponse), assert.NoError},
		{"AcceptedJobFailed", mockS3JobAccepted(mockJobResponseJobStateFailure), assert.Error},
		{"BackendReturnError", mockRestError(http.StatusBadRequest), assert.Error},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var posted models.ConsistencyGroup
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost {
					assert.Equal(t, "/api/application/consistency-groups", r.URL.Path,
						"ConsistencyGroupCreateAndWait must call the expected endpoint")
					assert.NoError(t, json.NewDecoder(r.Body).Decode(&posted), "the request body must be valid JSON")
				}
				test.mockFunction(w, r)
			}))
			defer server.Close()
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			require.NotNil(t, rs, "the test REST client must be created")

			err := rs.ConsistencyGroupCreateAndWait(ctx, "cg1", []string{"vol1", "vol2"})
			test.assertErr(t, err, "ConsistencyGroupCreateAndWait must fail exactly for the failing rows")
			require.NotNil(t, posted.Name, "ConsistencyGroupCreateAndWait must produce posted.Name")
			assert.Equal(t, "cg1", *posted.Name, "ConsistencyGroupCreateAndWait must produce the expected posted.Name")
			assert.Equal(t, "1234", *posted.Svm.UUID,
				"ConsistencyGroupCreateAndWait must produce the expected posted.Svm.UUID")
			require.Len(t, posted.ConsistencyGroupInlineVolumes, 2,
				"ConsistencyGroupCreateAndWait must produce 2 posted.ConsistencyGroupInlineVolumes")
			assert.Equal(t, "vol2", *posted.ConsistencyGroupInlineVolumes[1].Name,
				"ConsistencyGroupCreateAndWait must produce the expected posted.ConsistencyGroupInlineVolumes[1]")
			assert.Equal(t, models.ConsistencyGroupInlineVolumesInlineArrayItemInlineProvisioningOptionsActionAdd,
				*posted.ConsistencyGroupInlineVolumes[1].ProvisioningOptions.Action,
				"ConsistencyGroupCreateAndWait must produce the expected posted.ConsistencyGroupInlineVolumes[1]")
		})
	}
}

// TestOntapREST_ConsistencyGroupDelete pins that ConsistencyGroupDelete behaves as each row expects for: deleted
// synchronously, accepted job succeeded, accepted job missing, delete failed, uuidmissing, lookup failed.
func TestOntapREST_ConsistencyGroupDelete(t *testing.T) {
	tests := []struct {
		name         string
		mockFunction func(w http.ResponseWriter, r *http.Request)
		assertErr    assert.ErrorAssertionFunc
	}{
		{
			"DeletedSynchronously",
			mockConsistencyGroup(new("cg-uuid"),
				mockJSONResponse(http.StatusOK, models.ConsistencyGroupJobLinkResponse{})),
			assert.NoError,
		},
		{"AcceptedJobSucceeded", mockConsistencyGroup(new("cg-uuid"), mockRequestAccepted), assert.NoError},
		{"AcceptedJobMissing", mockConsistencyGroup(new("cg-uuid"), mockRequestAcceptedJobFailed), assert.Error},
		{
			"DeleteFailed",
			mockConsistencyGroup(new("cg-uuid"), mockRestError(http.StatusInternalServerError)),
			assert.Error,
		},
		{"UUIDMissing", mockConsistencyGroup(nil, mockRequestAccepted), assert.Error},
		{"LookupFailed", mockRestError(http.StatusInternalServerError), assert.Error},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet && r.URL.Path == "/api/application/consistency-groups" {
					assert.Equal(t, "cg1", r.URL.Query().Get("name"), "the group lookup must be filtered by name")
					assert.Equal(t, "1234", r.URL.Query().Get("svm.uuid"),
						"the group lookup must be scoped to the client SVM")
				}
				if r.Method == http.MethodDelete {
					assert.Equal(t, "/api/application/consistency-groups/cg-uuid", r.URL.Path,
						"ConsistencyGroupDelete must call the expected endpoint")
				}
				test.mockFunction(w, r)
			}))
			defer server.Close()
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			require.NotNil(t, rs, "the test REST client must be created")

			err := rs.ConsistencyGroupDelete(ctx, "cg1")
			test.assertErr(t, err, "ConsistencyGroupDelete must fail exactly for the failing rows")
		})
	}
}

// TestOntapREST_ConsistencyGroupSnapshotAndWait pins that ConsistencyGroupSnapshotAndWait behaves as each row
// expects for: created synchronously, accepted job succeeded, accepted job missing, create failed, uuidmissing.
func TestOntapREST_ConsistencyGroupSnapshotAndWait(t *testing.T) {
	tests := []struct {
		name         string
		mockFunction func(w http.ResponseWriter, r *http.Request)
		assertErr    assert.ErrorAssertionFunc
	}{
		{
			"CreatedSynchronously",
			mockConsistencyGroup(new("cg-uuid"),
				mockJSONResponse(http.StatusCreated, models.ConsistencyGroupSnapshotJobLinkResponse{})),
			assert.NoError,
		},
		{"AcceptedJobSucceeded", mockConsistencyGroup(new("cg-uuid"), mockRequestAccepted), assert.NoError},
		{"AcceptedJobMissing", mockConsistencyGroup(new("cg-uuid"), mockRequestAcceptedJobFailed), assert.Error},
		{"CreateFailed", mockConsistencyGroup(new("cg-uuid"), mockRestError(http.StatusBadRequest)), assert.Error},
		{"UUIDMissing", mockConsistencyGroup(nil, mockRequestAccepted), assert.Error},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var posted models.ConsistencyGroupSnapshot
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet && r.URL.Path == "/api/application/consistency-groups" {
					assert.Equal(t, "cg1", r.URL.Query().Get("name"), "the group lookup must be filtered by name")
					assert.Equal(t, "1234", r.URL.Query().Get("svm.uuid"),
						"the group lookup must be scoped to the client SVM")
				}
				if r.Method == http.MethodPost {
					assert.Equal(t, "/api/application/consistency-groups/cg-uuid/snapshots", r.URL.Path,
						"ConsistencyGroupSnapshotAndWait must call the expected endpoint")
					assert.NoError(t, json.NewDecoder(r.Body).Decode(&posted), "the request body must be valid JSON")
				}
				test.mockFunction(w, r)
			}))
			defer server.Close()
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			require.NotNil(t, rs, "the test REST client must be created")

			err := rs.ConsistencyGroupSnapshotAndWait(ctx, "cg1", "snap1")
			test.assertErr(t, err, "ConsistencyGroupSnapshotAndWait must fail exactly for the failing rows")
			if err == nil {
				assert.Equal(t, "snap1", *posted.Name,
					"ConsistencyGroupSnapshotAndWait must produce the expected posted.Name")
			}
		})
	}
}

func mockFcpService(w http.ResponseWriter, r *http.Request) {
	fcpService := models.FcpService{
		Enabled: new(true),
		Target:  &models.FcpServiceInlineTarget{Name: new("20:00:00:50:56:bb:b2:4b")},
		Svm:     &models.FcpServiceInlineSvm{Name: new("svm0")},
	}
	setHTTPResponseHeader(w, http.StatusOK)
	switch r.URL.Path {
	case "/api/svm/svms/1234":
		mockSVM(w, r)
	case "/api/protocols/san/fcp/services/1234":
		json.NewEncoder(w).Encode(fcpService)
	default:
		json.NewEncoder(w).Encode(models.FcpServiceResponse{
			FcpServiceResponseInlineRecords: []*models.FcpService{&fcpService},
			NumRecords:                      new(int64(1)),
		})
	}
}

// TestOntapREST_FcpNodeGetName pins that FcpNodeGetName behaves as each row expects for: positive test, svmlookup
// failed, svmuuidnil, fcp service failed.
func TestOntapREST_FcpNodeGetName(t *testing.T) {
	tests := []struct {
		name         string
		mockFunction func(w http.ResponseWriter, r *http.Request)
		assertErr    assert.ErrorAssertionFunc
	}{
		{"PositiveTest", mockFcpService, assert.NoError},
		{"SVMLookupFailed", mockRestError(http.StatusInternalServerError), assert.Error},
		{"SVMUUIDNil", mockSVMUUIDNil, assert.Error},
		{
			"FcpServiceFailed",
			func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/svm/svms/1234" {
					mockSVM(w, r)
					return
				}
				mockRestError(http.StatusNotFound)(w, r)
			},
			assert.Error,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			defer server.Close()
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			require.NotNil(t, rs, "the test REST client must be created")

			result, err := rs.FcpNodeGetName(ctx, []string{"target.name"})
			test.assertErr(t, err, "FcpNodeGetName must fail exactly for the failing rows")
			if err != nil {
				assert.Nil(t, result, "FcpNodeGetName must return no result on failure")
			} else {
				assert.NoError(t, err, "FcpNodeGetName must succeed")
				assert.Equal(t, "20:00:00:50:56:bb:b2:4b", *result.Payload.Target.Name,
					"FcpNodeGetName must produce the expected result.Payload.Target.Name")
			}
		})
	}
}

// TestOntapREST_FcpInterfaceGet pins that FcpInterfaceGet behaves as each row expects for: positive test, backend
// return error.
func TestOntapREST_FcpInterfaceGet(t *testing.T) {
	tests := []struct {
		name         string
		mockFunction func(w http.ResponseWriter, r *http.Request)
		assertErr    assert.ErrorAssertionFunc
	}{
		{"PositiveTest", mockFcpService, assert.NoError},
		{"BackendReturnError", mockRestError(http.StatusInternalServerError), assert.Error},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "/api/protocols/san/fcp/services", r.URL.Path,
					"FcpInterfaceGet must call the expected endpoint")
				assert.Equal(t, "1234", r.URL.Query().Get("svm.uuid"),
					"FcpInterfaceGet must send the expected svm.uuid query parameter")
				test.mockFunction(w, r)
			}))
			defer server.Close()
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			require.NotNil(t, rs, "the test REST client must be created")

			result, err := rs.FcpInterfaceGet(ctx, []string{"target.name"})
			test.assertErr(t, err, "FcpInterfaceGet must fail exactly for the failing rows")
			if err != nil {
				assert.Nil(t, result, "FcpInterfaceGet must return no result on failure")
			} else {
				assert.NoError(t, err, "FcpInterfaceGet must succeed")
				assert.Equal(t, "svm0", *result.Payload.FcpServiceResponseInlineRecords[0].Svm.Name,
					"FcpInterfaceGet must produce the expected result.Payload")
			}
		})
	}
}

// TestOntapREST_NetFcpInterfaceGetDataLIFs pins that NetFcpInterfaceGetDataLIFs behaves as each row expects for:
// positive test, no records, missing protocol, backend return error.
func TestOntapREST_NetFcpInterfaceGetDataLIFs(t *testing.T) {
	fcResponse := models.FcInterfaceResponse{
		FcInterfaceResponseInlineRecords: []*models.FcInterface{
			{Wwpn: new("20:00:00:50:56:bb:b2:4b"), State: new(models.IPInterfaceStateUp)},
			{Wwpn: new("20:00:00:50:56:bb:b2:4c"), State: new(models.IPInterfaceStateDown)},
			{Wwpn: new("20:00:00:50:56:bb:b2:4d")},
			{State: new(models.IPInterfaceStateUp)},
		},
	}

	tests := []struct {
		name         string
		protocol     string
		mockFunction func(w http.ResponseWriter, r *http.Request)
		expected     []string
		assertErr    assert.ErrorAssertionFunc
	}{
		{
			"PositiveTest",
			"fcp",
			mockJSONResponse(http.StatusOK, fcResponse),
			[]string{"20:00:00:50:56:bb:b2:4b"},
			assert.NoError,
		},
		{"NoRecords", "fcp", mockJSONResponse(http.StatusOK, models.FcInterfaceResponse{}), []string{}, assert.NoError},
		{"MissingProtocol", "", mockJSONResponse(http.StatusOK, fcResponse), nil, assert.Error},
		{"BackendReturnError", "fcp", mockRestError(http.StatusInternalServerError), nil, assert.Error},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "/api/network/fc/interfaces", r.URL.Path, "the LIFs must be read from FC interfaces")
				assert.Equal(t, "1234", r.URL.Query().Get("svm.uuid"), "the LIF lookup must be scoped to the SVM")
				test.mockFunction(w, r)
			}))
			defer server.Close()
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			require.NotNil(t, rs, "the test REST client must be created")

			lifs, err := rs.NetFcpInterfaceGetDataLIFs(ctx, test.protocol)
			test.assertErr(t, err, "NetFcpInterfaceGetDataLIFs must fail exactly for the failing rows")
			assert.Equal(t, test.expected, lifs, "NetFcpInterfaceGetDataLIFs must produce the expected lifs")
		})
	}
}

const reportingNodesPath = "/api/protocols/san/lun-maps/fake-lunUUID/fakeUUID/reporting-nodes"

// mockLunMapReportingNodeChange serves LUN and igroup lookups and delegates reporting node calls to nodeFn.
func mockLunMapReportingNodeChange(
	lunFn, igroupFn, nodeFn func(w http.ResponseWriter, r *http.Request),
) func(w http.ResponseWriter, r *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/storage/luns":
			lunFn(w, r)
		case r.URL.Path == "/api/protocols/san/igroups":
			igroupFn(w, r)
		case strings.HasPrefix(r.URL.Path, reportingNodesPath):
			nodeFn(w, r)
		default:
			mockRestError(http.StatusNotFound)(w, r)
		}
	}
}

func mockReportingNodes(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		setHTTPResponseHeader(w, http.StatusOK)
		json.NewEncoder(w).Encode(models.LunMapReportingNodeResponse{
			LunMapReportingNodeResponseInlineRecords: []*models.LunMapReportingNode{
				{Name: new("node0")},
				{Name: new("node1"), UUID: new("node1-uuid")},
			},
		})
	case http.MethodPost:
		setHTTPResponseHeader(w, http.StatusCreated)
		json.NewEncoder(w).Encode(models.LunMapReportingNodeResponse{})
	case http.MethodDelete:
		if r.URL.Path != reportingNodesPath+"/node1-uuid" {
			mockRestError(http.StatusNotFound)(w, r)
			return
		}
		setHTTPResponseHeader(w, http.StatusOK)
		json.NewEncoder(w).Encode(nil)
	}
}

// TestOntapREST_LunMapAddReportingNode pins that LunMapAddReportingNode behaves as each row expects for: positive
// test, add failed, lun lookup failed, lun not found, lun uuidnil, igroup lookup failed, igroup not found, igroup
// uuidnil.
func TestOntapREST_LunMapAddReportingNode(t *testing.T) {
	tests := []struct {
		name         string
		mockFunction func(w http.ResponseWriter, r *http.Request)
		assertErr    assert.ErrorAssertionFunc
	}{
		{
			"PositiveTest",
			mockLunMapReportingNodeChange(mockLunResponse, mockIgroup, mockReportingNodes),
			assert.NoError,
		},
		{
			"AddFailed",
			mockLunMapReportingNodeChange(mockLunResponse, mockIgroup, mockRestError(http.StatusBadRequest)),
			assert.Error,
		},
		{"LunLookupFailed", mockRestError(http.StatusInternalServerError), assert.Error},
		{
			"LunNotFound",
			mockLunMapReportingNodeChange(mockLunResponseNumRecordsZero, mockIgroup, mockReportingNodes),
			assert.Error,
		},
		{
			"LunUUIDNil",
			mockLunMapReportingNodeChange(mockLunResponseUUIDNil, mockIgroup, mockReportingNodes),
			assert.Error,
		},
		{
			"IgroupLookupFailed",
			mockLunMapReportingNodeChange(mockLunResponse, mockIgroupInternalError, mockReportingNodes),
			assert.Error,
		},
		{
			"IgroupNotFound",
			mockLunMapReportingNodeChange(mockLunResponse,
				mockJSONResponse(http.StatusOK, models.IgroupResponse{NumRecords: new(int64(0))}), mockReportingNodes),
			assert.Error,
		},
		{
			"IgroupUUIDNil",
			mockLunMapReportingNodeChange(mockLunResponse, mockIgroupUUIDNil, mockReportingNodes),
			assert.Error,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var posted models.LunMapReportingNode
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost {
					assert.NoError(t, json.NewDecoder(r.Body).Decode(&posted), "the request body must be valid JSON")
				}
				test.mockFunction(w, r)
			}))
			defer server.Close()
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			require.NotNil(t, rs, "the test REST client must be created")

			err := rs.LunMapAddReportingNode(ctx, "igroup1", "/vol/vol1/lun0", "node1")
			test.assertErr(t, err, "LunMapAddReportingNode must fail exactly for the failing rows")
			if err == nil {
				assert.Equal(t, "node1", *posted.Name, "LunMapAddReportingNode must produce the expected posted.Name")
			}
		})
	}
}

// TestOntapREST_LunMapRemoveReportingNode pins that LunMapRemoveReportingNode behaves as each row expects for:
// positive test, node not in lun map, delete failed, reporting node lookup failed, lun lookup failed, lun not
// found, lun uuidnil, igroup lookup failed, igroup not found, igroup uuidnil.
func TestOntapREST_LunMapRemoveReportingNode(t *testing.T) {
	tests := []struct {
		name             string
		mockFunction     func(w http.ResponseWriter, r *http.Request)
		nodeName         string
		assertErr        assert.ErrorAssertionFunc
		isNotFoundExpect bool
	}{
		{
			name:         "PositiveTest",
			assertErr:    assert.NoError,
			mockFunction: mockLunMapReportingNodeChange(mockLunResponse, mockIgroup, mockReportingNodes),
			nodeName:     "node1",
		},
		{
			name:             "NodeNotInLunMap",
			mockFunction:     mockLunMapReportingNodeChange(mockLunResponse, mockIgroup, mockReportingNodes),
			nodeName:         "node0",
			assertErr:        assert.Error,
			isNotFoundExpect: true,
		},
		{
			name: "DeleteFailed",
			mockFunction: mockLunMapReportingNodeChange(mockLunResponse, mockIgroup,
				func(w http.ResponseWriter, r *http.Request) {
					if r.Method == http.MethodDelete {
						mockRestError(http.StatusInternalServerError)(w, r)
						return
					}
					mockReportingNodes(w, r)
				}),
			nodeName:  "node1",
			assertErr: assert.Error,
		},
		{
			name: "ReportingNodeLookupFailed",
			mockFunction: mockLunMapReportingNodeChange(mockLunResponse, mockIgroup,
				mockRestError(http.StatusInternalServerError)),
			nodeName:  "node1",
			assertErr: assert.Error,
		},
		{
			name:         "LunLookupFailed",
			mockFunction: mockRestError(http.StatusInternalServerError),
			nodeName:     "node1",
			assertErr:    assert.Error,
		},
		{
			name: "LunNotFound",
			mockFunction: mockLunMapReportingNodeChange(
				mockLunResponseNumRecordsZero, mockIgroup, mockReportingNodes),
			nodeName:         "node1",
			assertErr:        assert.Error,
			isNotFoundExpect: true,
		},
		{
			name:             "LunUUIDNil",
			mockFunction:     mockLunMapReportingNodeChange(mockLunResponseUUIDNil, mockIgroup, mockReportingNodes),
			nodeName:         "node1",
			assertErr:        assert.Error,
			isNotFoundExpect: true,
		},
		{
			name:         "IgroupLookupFailed",
			mockFunction: mockLunMapReportingNodeChange(mockLunResponse, mockIgroupInternalError, mockReportingNodes),
			nodeName:     "node1",
			assertErr:    assert.Error,
		},
		{
			name: "IgroupNotFound",
			mockFunction: mockLunMapReportingNodeChange(mockLunResponse,
				mockJSONResponse(http.StatusOK, models.IgroupResponse{NumRecords: new(int64(0))}), mockReportingNodes),
			nodeName:         "node1",
			assertErr:        assert.Error,
			isNotFoundExpect: true,
		},
		{
			name:             "IgroupUUIDNil",
			mockFunction:     mockLunMapReportingNodeChange(mockLunResponse, mockIgroupUUIDNil, mockReportingNodes),
			nodeName:         "node1",
			assertErr:        assert.Error,
			isNotFoundExpect: true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			defer server.Close()
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			require.NotNil(t, rs, "the test REST client must be created")

			err := rs.LunMapRemoveReportingNode(ctx, "igroup1", "/vol/vol1/lun0", test.nodeName)
			test.assertErr(t, err, "LunMapRemoveReportingNode must fail exactly for the failing rows")
			assert.Equal(t, test.isNotFoundExpect, errors.IsNotFoundError(err),
				"LunMapRemoveReportingNode must classify the error as NotFoundError exactly when expected")
		})
	}
}

func mockClusterInfo(
	version *models.ClusterInlineVersion, personalityFn func(w http.ResponseWriter, r *http.Request),
) func(w http.ResponseWriter, r *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("ignore_unknown_fields") == "true" {
			personalityFn(w, r)
			return
		}
		setHTTPResponseHeader(w, http.StatusOK)
		json.NewEncoder(w).Encode(models.Cluster{Version: version})
	}
}

func getClusterVersion(generation, major, minor int64) *models.ClusterInlineVersion {
	return &models.ClusterInlineVersion{Generation: new(generation), Major: new(major), Minor: new(minor)}
}

// TestOntapREST_SystemGetOntapVersion pins that SystemGetOntapVersion behaves as each row expects for: pre asar2
// version, asar2 personality, personality fields absent, personality lookup failed, version missing, version
// incomplete, backend return error.
func TestOntapREST_SystemGetOntapVersion(t *testing.T) {
	personality := mockJSONResponse(http.StatusOK, models.Cluster{SanOptimized: new(true), Disaggregated: new(true)})

	tests := []struct {
		name                  string
		mockFunction          func(w http.ResponseWriter, r *http.Request)
		expectedVersion       string
		expectedSANOptimized  bool
		expectedDisaggregated bool
		assertErr             assert.ErrorAssertionFunc
	}{
		{
			name:            "PreASAr2Version",
			assertErr:       assert.NoError,
			mockFunction:    mockClusterInfo(getClusterVersion(9, 15, 1), personality),
			expectedVersion: "9.15.1",
		},
		{
			name:                  "ASAr2Personality",
			assertErr:             assert.NoError,
			mockFunction:          mockClusterInfo(getClusterVersion(9, 16, 1), personality),
			expectedVersion:       "9.16.1",
			expectedSANOptimized:  true,
			expectedDisaggregated: true,
		},
		{
			name:      "PersonalityFieldsAbsent",
			assertErr: assert.NoError,
			mockFunction: mockClusterInfo(getClusterVersion(9, 17, 1),
				mockJSONResponse(http.StatusOK, models.Cluster{})),
			expectedVersion: "9.17.1",
		},
		{
			name: "PersonalityLookupFailed",
			mockFunction: mockClusterInfo(getClusterVersion(9, 16, 1),
				mockRestError(http.StatusInternalServerError)),
			expectedVersion: "unknown",
			assertErr:       assert.Error,
		},
		{
			name:            "VersionMissing",
			mockFunction:    mockClusterInfo(nil, personality),
			expectedVersion: "unknown",
			assertErr:       assert.Error,
		},
		{
			name:            "VersionIncomplete",
			mockFunction:    mockClusterInfo(&models.ClusterInlineVersion{Generation: new(int64(9))}, personality),
			expectedVersion: "unknown",
			assertErr:       assert.Error,
		},
		{
			name:            "BackendReturnError",
			mockFunction:    mockRestError(http.StatusUnauthorized),
			expectedVersion: "unknown",
			assertErr:       assert.Error,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "/api/cluster", r.URL.Path, "SystemGetOntapVersion must call the expected endpoint")
				test.mockFunction(w, r)
			}))
			defer server.Close()
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			require.NotNil(t, rs, "the test REST client must be created")

			version, err := rs.SystemGetOntapVersion(ctx, false)
			test.assertErr(t, err, "SystemGetOntapVersion must fail exactly for the failing rows")
			if err == nil {
				assert.Equal(t, test.expectedVersion, rs.GetOntapVersion(),
					"SystemGetOntapVersion must produce the expected rs.GetOntapVersion()")
			}
			assert.Equal(t, test.expectedVersion, version, "SystemGetOntapVersion must produce the expected version")
			assert.Equal(t, test.expectedSANOptimized, rs.IsSANOptimized(),
				"SystemGetOntapVersion must produce the expected rs.IsSANOptimized()")
			assert.Equal(t, test.expectedDisaggregated, rs.IsDisaggregated(),
				"SystemGetOntapVersion must produce the expected rs.IsDisaggregated()")
		})
	}
}

// TestOntapREST_SystemGetOntapVersion_Cached pins that a cached lookup returns the cached version without
// contacting ONTAP, and falls back to a cluster lookup that refreshes the cache when nothing is cached. It stays
// separate from TestOntapREST_SystemGetOntapVersion because that table always looks the version up uncached.
func TestOntapREST_SystemGetOntapVersion_Cached(t *testing.T) {
	tests := []struct {
		name          string
		cachedVersion string
		wantVersion   string
		wantRequest   bool
	}{
		{"CachedVersionReturned", "9.12.1", "9.12.1", false},
		{"NothingCachedLooksUp", "", "9.15.1", true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			requested := false
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requested = true
				mockClusterInfo(getClusterVersion(9, 15, 1), mockRestError(http.StatusInternalServerError))(w, r)
			}))
			defer server.Close()
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			require.NotNil(t, rs, "the test REST client must be created")
			rs.SetOntapVersion(test.cachedVersion)

			version, err := rs.SystemGetOntapVersion(ctx, true)
			require.NoError(t, err, "SystemGetOntapVersion must succeed")
			assert.Equal(t, test.wantVersion, version, "SystemGetOntapVersion must return the expected version")
			assert.Equal(t, test.wantVersion, rs.GetOntapVersion(), "the returned version must be cached")
			assert.Equal(t, test.wantRequest, requested, "ONTAP must be contacted only when nothing is cached")
		})
	}
}

// TestOntapREST_SupportsFeature pins that SupportsFeature behaves as each row expects for: supported, not
// supported, unknown feature, unparsable version, version lookup failed, version looked up.
func TestOntapREST_SupportsFeature(t *testing.T) {
	tests := []struct {
		name         string
		ontapVersion string
		mockFunction func(w http.ResponseWriter, r *http.Request)
		feature      Feature
		expected     bool
	}{
		{"Supported", "9.12.1", mockRestError(http.StatusInternalServerError), NVMeProtocol, true},
		{"NotSupported", "9.12.1", mockRestError(http.StatusInternalServerError), BalancedPlacement, false},
		{"UnknownFeature", "9.12.1", mockRestError(http.StatusInternalServerError), Feature("unknown"), false},
		{"UnparsableVersion", "not-a-version", mockRestError(http.StatusInternalServerError), NVMeProtocol, false},
		{"VersionLookupFailed", "", mockRestError(http.StatusInternalServerError), NVMeProtocol, false},
		{
			"VersionLookedUp",
			"",
			mockClusterInfo(getClusterVersion(9, 10, 1), mockRestError(http.StatusInternalServerError)),
			NVMeProtocol,
			true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			defer server.Close()
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			require.NotNil(t, rs, "the test REST client must be created")
			rs.SetOntapVersion(test.ontapVersion)

			assert.Equal(t, test.expected, rs.SupportsFeature(ctx, test.feature),
				"SupportsFeature must produce the expected rs.SupportsFeature(ctx, test.feature)")
		})
	}
}

// mockOntapConfigBackend answers the cluster version and SVM lookups made while constructing a client.
func mockOntapConfigBackend(
	svmFn func(w http.ResponseWriter, r *http.Request),
) func(w http.ResponseWriter, r *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/cluster" {
			mockClusterInfo(getClusterVersion(9, 15, 1), mockRestError(http.StatusInternalServerError))(w, r)
			return
		}
		svmFn(w, r)
	}
}

func getOntapConfigForTest(managementLIF string) *drivers.OntapStorageDriverConfig {
	return &drivers.OntapStorageDriverConfig{
		CommonStorageDriverConfig: &drivers.CommonStorageDriverConfig{
			StorageDriverName: "ontap-nas",
			DebugTraceFlags:   map[string]bool{},
		},
		ManagementLIF: managementLIF,
		SVM:           "svm0",
		Username:      "username",
		Password:      "password",
	}
}

// TestNewRestClientFromOntapConfig pins that NewRestClientFromOntapConfig behaves as each row expects for: positive
// test, svmlookup failed, version lookup failed.
func TestNewRestClientFromOntapConfig(t *testing.T) {
	tests := []struct {
		name         string
		mockFunction func(w http.ResponseWriter, r *http.Request)
		assertErr    assert.ErrorAssertionFunc
	}{
		{"PositiveTest", mockOntapConfigBackend(mockSVM), assert.NoError},
		{"SVMLookupFailed", mockOntapConfigBackend(mockRestError(http.StatusNotFound)), assert.Error},
		{"VersionLookupFailed", mockRestError(http.StatusUnauthorized), assert.Error},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewTLSServer(http.HandlerFunc(test.mockFunction))
			defer server.Close()

			ontapAPI, err := NewRestClientFromOntapConfig(ctx, getOntapConfigForTest(server.Listener.Addr().String()))
			test.assertErr(t, err, "NewRestClientFromOntapConfig must fail exactly for the failing rows")
			if err != nil {
				assert.Nil(t, ontapAPI, "NewRestClientFromOntapConfig must return no ontapAPI on failure")
			} else {
				require.NoError(t, err, "NewRestClientFromOntapConfig must succeed")
				require.NotNil(t, ontapAPI, "NewRestClientFromOntapConfig must produce ontapAPI")
				assert.Equal(t, "svm0", ontapAPI.SVMName(),
					"NewRestClientFromOntapConfig must produce the expected ontapAPI.SVMName()")
				ontapAPI.(OntapAPIREST).api.(*RestClient).Terminate()
			}
		})
	}
}

// TestNewRestClientFromOntapConfig_InvalidConfig pins that an unparsable or non-positive API timeout, or an
// undecodable client certificate, fails client creation before ONTAP is contacted. It stays separate from
// TestNewRestClientFromOntapConfig because that table builds one fixed valid config per server.
func TestNewRestClientFromOntapConfig_InvalidConfig(t *testing.T) {
	tests := []struct {
		name    string
		modify  func(ontapConfig *drivers.OntapStorageDriverConfig)
		wantErr string
	}{
		{
			"TimeoutNotANumber",
			func(ontapConfig *drivers.OntapStorageDriverConfig) { ontapConfig.StorageAPITimeout = "not-a-duration" },
			"invalid value for storageAPITimeout",
		},
		{
			"TimeoutZero",
			func(ontapConfig *drivers.OntapStorageDriverConfig) { ontapConfig.StorageAPITimeout = "0" },
			"invalid value for storageAPITimeout",
		},
		{
			"ClientCertificateNotBase64",
			func(ontapConfig *drivers.OntapStorageDriverConfig) {
				ontapConfig.ClientCertificate = "not-base64!"
				ontapConfig.ClientPrivateKey = "not-base64!"
			},
			"failed to decode client certificate from base64",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ontapConfig := getOntapConfigForTest("127.0.0.1")
			test.modify(ontapConfig)

			ontapAPI, err := NewRestClientFromOntapConfig(ctx, ontapConfig)
			assert.ErrorContains(t, err, test.wantErr, "NewRestClientFromOntapConfig must report the invalid setting")
			assert.Nil(t, ontapAPI, "NewRestClientFromOntapConfig must return no client for an invalid config")
		})
	}
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

// TestNewGcnvRestClientFromOntapConfig pins that NewGcnvRestClientFromOntapConfig behaves as each row expects for:
// positive test, svmlookup failed, version lookup failed.
func TestNewGcnvRestClientFromOntapConfig(t *testing.T) {
	tests := []struct {
		name         string
		mockFunction func(w http.ResponseWriter, r *http.Request)
		assertErr    assert.ErrorAssertionFunc
	}{
		{"PositiveTest", mockOntapConfigBackend(mockSVM), assert.NoError},
		{"SVMLookupFailed", mockOntapConfigBackend(mockRestError(http.StatusNotFound)), assert.Error},
		{"VersionLookupFailed", mockRestError(http.StatusUnauthorized), assert.Error},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(test.mockFunction))
			defer server.Close()
			transport := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
				r.URL.Scheme = "http"
				r.URL.Host = server.Listener.Addr().String()
				return http.DefaultTransport.RoundTrip(r)
			})

			ontapConfig := getOntapConfigForTest("")
			ontapConfig.GCNVConfig = &drivers.GCNVConfig{ProjectNumber: "1", Location: "us-c1", PoolID: test.name}
			ontapAPI, err := NewGcnvRestClientFromOntapConfig(ctx, ontapConfig, transport)
			test.assertErr(t, err, "NewGcnvRestClientFromOntapConfig must fail exactly for the failing rows")
			if err != nil {
				assert.Nil(t, ontapAPI, "NewGcnvRestClientFromOntapConfig must return no ontapAPI on failure")
			} else {
				require.NoError(t, err, "NewGcnvRestClientFromOntapConfig must succeed")
				require.NotNil(t, ontapAPI, "NewGcnvRestClientFromOntapConfig must produce ontapAPI")
				assert.Equal(t, "svm0", ontapAPI.SVMName(),
					"NewGcnvRestClientFromOntapConfig must produce the expected ontapAPI.SVMName()")
				ontapAPI.(OntapAPIREST).api.(*RestClient).Terminate()
			}
		})
	}
}

// TestNewGcnvRestClientFromOntapConfig_InvalidConfig pins that an unparsable API timeout or a nil transport fails
// GCNV client creation. It stays separate from TestNewGcnvRestClientFromOntapConfig because that table always
// passes a valid config and a working transport.
func TestNewGcnvRestClientFromOntapConfig_InvalidConfig(t *testing.T) {
	tests := []struct {
		name      string
		timeout   string
		transport http.RoundTripper
		wantErr   string
	}{
		{"TimeoutNotANumber", "not-a-duration", http.DefaultTransport, "invalid value for storageAPITimeout"},
		{"NilTransport", "", nil, "gcnv transport cannot be nil"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ontapConfig := getOntapConfigForTest("")
			ontapConfig.StorageAPITimeout = test.timeout

			ontapAPI, err := NewGcnvRestClientFromOntapConfig(ctx, ontapConfig, test.transport)
			assert.ErrorContains(t, err, test.wantErr,
				"NewGcnvRestClientFromOntapConfig must report the invalid setting")
			assert.Nil(t, ontapAPI, "NewGcnvRestClientFromOntapConfig must return no client for an invalid config")
		})
	}
}

// TestNewRestClient_InvalidCertificates pins that NewRestClient behaves as each row expects for: client certificate
// not base64, client private key not base64, client key pair invalid, trusted cacertificate not base64.
func TestNewRestClient_InvalidCertificates(t *testing.T) {
	tests := []struct {
		name    string
		config  ClientConfig
		wantErr string
	}{
		{
			"ClientCertificateNotBase64",
			ClientConfig{ClientCertificate: "!!", ClientPrivateKey: "a2V5"},
			"failed to decode client certificate from base64",
		},
		{
			"ClientPrivateKeyNotBase64",
			ClientConfig{ClientCertificate: "Y2VydA==", ClientPrivateKey: "!!"},
			"failed to decode private key from base64",
		},
		{
			"ClientKeyPairInvalid",
			ClientConfig{ClientCertificate: "Y2VydA==", ClientPrivateKey: "a2V5"},
			"cannot load certificate and key",
		},
		{
			"TrustedCACertificateNotBase64",
			ClientConfig{TrustedCACertificate: "!!"},
			"failed to decode trusted CA certificate from base64",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			test.config.DebugTraceFlags = map[string]bool{}
			rs, err := NewRestClient(ctx, test.config, "svm0", "ontap-nas")
			assert.ErrorContains(t, err, test.wantErr, "NewRestClient must report which certificate is invalid")
			assert.Nil(t, rs, "NewRestClient must return no client for an invalid certificate")
		})
	}
}

// TestNewRestClient_TrustedCACertificate pins that a base64 PEM trusted CA is loaded into the TLS root pool, so an
// HTTPS request to a server signed by that CA completes its handshake.
func TestNewRestClient_TrustedCACertificate(t *testing.T) {
	reached := false
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached = true
		mockJSONResponse(http.StatusOK, models.FcInterfaceResponse{})(w, r)
	}))
	defer server.Close()
	caPEM := "-----BEGIN CERTIFICATE-----\n" + strfmt.Base64(server.Certificate().Raw).String() +
		"\n-----END CERTIFICATE-----\n"

	config := ClientConfig{
		ManagementLIF:        server.Listener.Addr().String(),
		TrustedCACertificate: strfmt.Base64(caPEM).String(),
		SQLBypass:            true,
		DebugTraceFlags:      map[string]bool{},
	}
	rs, err := NewRestClient(ctx, config, "svm0", "ontap-nas")
	require.NoError(t, err, "a valid base64 PEM trusted CA must be accepted")
	require.NotNil(t, rs, "the client must be created with a trusted CA")

	_, err = rs.NetFcpInterfaceGetDataLIFs(ctx, "fcp")
	assert.NoError(t, err, "the TLS handshake must succeed against a server signed by the trusted CA")
	assert.True(t, reached, "the request must reach the server, so the trusted CA was used for verification")
}

const storageUnitsPath = "/api/storage/storage-units"

func getStorageUnitSnapshotResponse(names ...string) *models.StorageUnitSnapshotResponse {
	records := make([]*models.StorageUnitSnapshot, 0, len(names))
	for _, name := range names {
		records = append(records, &models.StorageUnitSnapshot{Name: new(name), UUID: new(name + "-uuid")})
	}
	return &models.StorageUnitSnapshotResponse{
		StorageUnitSnapshotResponseInlineRecords: records,
		NumRecords:                               new(int64(len(records))),
	}
}

// TestOntapREST_StorageUnitGetByName pins that StorageUnitGetByName behaves as each row expects for: found, name
// mismatch, multiple records, no records, backend return error.
func TestOntapREST_StorageUnitGetByName(t *testing.T) {
	su := &models.StorageUnit{Name: new("su1"), UUID: new("su1-uuid")}

	tests := []struct {
		name         string
		mockFunction func(w http.ResponseWriter, r *http.Request)
		assertErr    assert.ErrorAssertionFunc
	}{
		{
			"Found",
			mockJSONResponse(http.StatusOK, models.StorageUnitResponse{
				StorageUnitResponseInlineRecords: []*models.StorageUnit{su}, NumRecords: new(int64(1)),
			}),
			assert.NoError,
		},
		{
			"NameMismatch",
			mockJSONResponse(http.StatusOK, models.StorageUnitResponse{
				StorageUnitResponseInlineRecords: []*models.StorageUnit{{Name: new("other")}},
				NumRecords:                       new(int64(1)),
			}),
			assert.Error,
		},
		{
			"MultipleRecords",
			mockJSONResponse(http.StatusOK, models.StorageUnitResponse{
				StorageUnitResponseInlineRecords: []*models.StorageUnit{su, su}, NumRecords: new(int64(2)),
			}),
			assert.Error,
		},
		{"NoRecords", mockJSONResponse(http.StatusOK, models.StorageUnitResponse{}), assert.Error},
		{"BackendReturnError", mockRestError(http.StatusInternalServerError), assert.Error},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, storageUnitsPath, r.URL.Path, "the lookup must query the storage units collection")
				assert.Equal(t, "su1", r.URL.Query().Get("name"), "the lookup must be filtered by name")
				assert.Equal(t, "1234", r.URL.Query().Get("svm.uuid"), "the lookup must be scoped to the client SVM")
				test.mockFunction(w, r)
			}))
			defer server.Close()
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			require.NotNil(t, rs, "the test REST client must be created")

			result, err := rs.StorageUnitGetByName(ctx, "su1")
			test.assertErr(t, err, "StorageUnitGetByName must fail exactly for the failing rows")
			if err != nil {
				assert.Nil(t, result, "StorageUnitGetByName must return no result on failure")
			} else {
				assert.NoError(t, err, "StorageUnitGetByName must succeed")
				assert.Equal(t, su, result, "StorageUnitGetByName must produce the expected result")
			}
		})
	}
}

// TestOntapREST_StorageUnitSnapshotCreateAndWait pins that StorageUnitSnapshotCreateAndWait behaves as each row
// expects for: created with job, created synchronously, accepted job failed, accepted job missing, backend return
// error.
func TestOntapREST_StorageUnitSnapshotCreateAndWait(t *testing.T) {
	tests := []struct {
		name         string
		mockFunction func(w http.ResponseWriter, r *http.Request)
		assertErr    assert.ErrorAssertionFunc
	}{
		{
			"CreatedWithJob",
			mockS3JobAccepted(mockJobResponse),
			assert.NoError,
		},
		{
			"CreatedSynchronously",
			func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/cluster/jobs/1234" {
					mockJobResponse(w, r)
					return
				}
				mockJSONResponse(http.StatusCreated, models.StorageUnitSnapshotJobLinkResponse{
					Job: &models.JobLink{UUID: new(strfmt.UUID("1234"))},
				})(w, r)
			},
			assert.NoError,
		},
		{"AcceptedJobFailed", mockS3JobAccepted(mockJobResponseJobStateFailure), assert.Error},
		{"AcceptedJobMissing", mockRequestAcceptedJobFailed, assert.Error},
		{"BackendReturnError", mockRestError(http.StatusBadRequest), assert.Error},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var posted models.StorageUnitSnapshot
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost {
					assert.Equal(t, storageUnitsPath+"/su1-uuid/snapshots", r.URL.Path,
						"StorageUnitSnapshotCreateAndWait must call the expected endpoint")
					assert.NoError(t, json.NewDecoder(r.Body).Decode(&posted), "the request body must be valid JSON")
				}
				test.mockFunction(w, r)
			}))
			defer server.Close()
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			require.NotNil(t, rs, "the test REST client must be created")

			err := rs.StorageUnitSnapshotCreateAndWait(ctx, "su1-uuid", "snap1")
			test.assertErr(t, err, "StorageUnitSnapshotCreateAndWait must fail exactly for the failing rows")
			assert.Equal(t, "snap1", *posted.Name,
				"StorageUnitSnapshotCreateAndWait must produce the expected posted.Name")
			assert.Equal(t, "1234", *posted.Svm.UUID,
				"StorageUnitSnapshotCreateAndWait must produce the expected posted.Svm.UUID")
		})
	}
}

// TestOntapREST_StorageUnitSnapshotGetByName pins that StorageUnitSnapshotGetByName behaves as each row expects
// for: found, name mismatch, multiple records, no records, backend return error.
func TestOntapREST_StorageUnitSnapshotGetByName(t *testing.T) {
	tests := []struct {
		name         string
		mockFunction func(w http.ResponseWriter, r *http.Request)
		assertErr    assert.ErrorAssertionFunc
	}{
		{"Found", mockJSONResponse(http.StatusOK, getStorageUnitSnapshotResponse("snap1")), assert.NoError},
		{"NameMismatch", mockJSONResponse(http.StatusOK, getStorageUnitSnapshotResponse("snap2")), assert.Error},
		{
			"MultipleRecords",
			mockJSONResponse(http.StatusOK, getStorageUnitSnapshotResponse("snap1", "snap1")),
			assert.Error,
		},
		{"NoRecords", mockJSONResponse(http.StatusOK, getStorageUnitSnapshotResponse()), assert.Error},
		{"BackendReturnError", mockRestError(http.StatusInternalServerError), assert.Error},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, storageUnitsPath+"/su1-uuid/snapshots", r.URL.Path,
					"StorageUnitSnapshotGetByName must call the expected endpoint")
				assert.Equal(t, "snap1", r.URL.Query().Get("name"),
					"StorageUnitSnapshotGetByName must send the expected name query parameter")
				test.mockFunction(w, r)
			}))
			defer server.Close()
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			require.NotNil(t, rs, "the test REST client must be created")

			snapshot, err := rs.StorageUnitSnapshotGetByName(ctx, "snap1", "su1-uuid")
			test.assertErr(t, err, "StorageUnitSnapshotGetByName must fail exactly for the failing rows")
			if err != nil {
				assert.Nil(t, snapshot, "StorageUnitSnapshotGetByName must return no snapshot on failure")
			} else {
				assert.NoError(t, err, "StorageUnitSnapshotGetByName must succeed")
				assert.Equal(t, "snap1-uuid", *snapshot.UUID,
					"StorageUnitSnapshotGetByName must produce the expected snapshot.UUID")
			}
		})
	}
}

// mockPaginatedResponse returns firstPage with a next link on the first call and nextFn on subsequent calls.
func mockPaginatedResponse(
	firstPage func(next *models.Href) any, nextFn func(w http.ResponseWriter, r *http.Request),
) func(w http.ResponseWriter, r *http.Request) {
	var mu sync.Mutex
	called := false
	return func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		first := !called
		called = true
		mu.Unlock()
		if first {
			setHTTPResponseHeader(w, http.StatusOK)
			json.NewEncoder(w).Encode(firstPage(&models.Href{Href: new(r.URL.Path + "?start.uuid=next")}))
			return
		}
		nextFn(w, r)
	}
}

// TestOntapREST_StorageUnitSnapshotList pins that StorageUnitSnapshotList behaves as each row expects for: single
// page, multiple pages, next page without count, first page without count, next page failed, backend return error.
func TestOntapREST_StorageUnitSnapshotList(t *testing.T) {
	firstPage := func(next *models.Href) any {
		page := getStorageUnitSnapshotResponse("snap1")
		page.Links = &models.CollectionLinks{Next: next}
		return page
	}
	firstPageNoCount := func(next *models.Href) any {
		page := getStorageUnitSnapshotResponse("snap1")
		page.NumRecords = nil
		page.Links = &models.CollectionLinks{Next: next}
		return page
	}
	secondPageWithNext := func() func(w http.ResponseWriter, r *http.Request) {
		calls := 0
		return func(w http.ResponseWriter, r *http.Request) {
			calls++
			page := getStorageUnitSnapshotResponse("snap" + fmt.Sprint(calls+1))
			if calls == 1 {
				page.Links = &models.CollectionLinks{Next: &models.Href{Href: new(r.URL.Path + "?start.uuid=last")}}
			}
			mockJSONResponse(http.StatusOK, page)(w, r)
		}
	}

	tests := []struct {
		name          string
		mockFunction  func(w http.ResponseWriter, r *http.Request)
		expectedCount int64
		expectedNames []string
		assertErr     assert.ErrorAssertionFunc
	}{
		{
			name:          "SinglePage",
			assertErr:     assert.NoError,
			mockFunction:  mockJSONResponse(http.StatusOK, getStorageUnitSnapshotResponse("snap1", "snap2")),
			expectedCount: 2,
			expectedNames: []string{"snap1", "snap2"},
		},
		{
			name:          "MultiplePages",
			assertErr:     assert.NoError,
			mockFunction:  mockPaginatedResponse(firstPage, secondPageWithNext()),
			expectedCount: 3,
			expectedNames: []string{"snap1", "snap2", "snap3"},
		},
		{
			name:      "NextPageWithoutCount",
			assertErr: assert.NoError,
			mockFunction: mockPaginatedResponse(firstPage,
				mockJSONResponse(http.StatusOK, models.StorageUnitSnapshotResponse{})),
			expectedCount: 1,
			expectedNames: []string{"snap1"},
		},
		{
			name:      "FirstPageWithoutCount",
			assertErr: assert.NoError,
			mockFunction: mockPaginatedResponse(firstPageNoCount,
				mockJSONResponse(http.StatusOK, getStorageUnitSnapshotResponse("snap2"))),
			expectedNames: []string{"snap1", "snap2"},
		},
		{
			name:         "NextPageFailed",
			mockFunction: mockPaginatedResponse(firstPage, mockRestError(http.StatusInternalServerError)),
			assertErr:    assert.Error,
		},
		{
			name:         "BackendReturnError",
			mockFunction: mockRestError(http.StatusInternalServerError),
			assertErr:    assert.Error,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, storageUnitsPath+"/su1-uuid/snapshots", r.URL.Path,
					"the snapshots must be listed under the storage unit UUID")
				if r.URL.Query().Get("start.uuid") == "" { // next-page hrefs come from the server and carry no filter
					assert.Equal(t, "1234", r.URL.Query().Get("svm.uuid"), "the listing must be scoped to the SVM")
				}
				test.mockFunction(w, r)
			}))
			defer server.Close()
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			require.NotNil(t, rs, "the test REST client must be created")

			result, err := rs.StorageUnitSnapshotList(ctx, "su1-uuid")
			test.assertErr(t, err, "StorageUnitSnapshotList must fail exactly for the failing rows")
			if err != nil {
				assert.Nil(t, result, "StorageUnitSnapshotList must return no result on failure")
				return
			}
			require.NoError(t, err, "StorageUnitSnapshotList must succeed")
			if test.expectedCount != 0 {
				assert.Equal(t, test.expectedCount, *result.Payload.NumRecords, "NumRecords must total every page")
			}
			names := make([]string, 0)
			for _, snap := range result.Payload.StorageUnitSnapshotResponseInlineRecords {
				names = append(names, *snap.Name)
			}
			assert.Equal(t, test.expectedNames, names, "StorageUnitSnapshotList must produce the expected names")
		})
	}
}

// TestOntapREST_StorageUnitSnapshotRestore pins that StorageUnitSnapshotRestore behaves as each row expects for:
// accepted job succeeded, okjob succeeded, accepted job failed, backend return error.
func TestOntapREST_StorageUnitSnapshotRestore(t *testing.T) {
	tests := []struct {
		name         string
		mockFunction func(w http.ResponseWriter, r *http.Request)
		assertErr    assert.ErrorAssertionFunc
	}{
		{"AcceptedJobSucceeded", mockS3JobAccepted(mockJobResponse), assert.NoError},
		{
			"OKJobSucceeded",
			func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/cluster/jobs/1234" {
					mockJobResponse(w, r)
					return
				}
				mockJSONResponse(http.StatusOK, models.StorageUnitJobLinkResponse{
					Job: &models.JobLink{UUID: new(strfmt.UUID("1234"))},
				})(w, r)
			},
			assert.NoError,
		},
		{"AcceptedJobFailed", mockS3JobAccepted(mockJobResponseJobStateFailure), assert.Error},
		{"BackendReturnError", mockRestError(http.StatusBadRequest), assert.Error},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPatch {
					assert.Equal(t, storageUnitsPath+"/su1-uuid", r.URL.Path,
						"StorageUnitSnapshotRestore must call the expected endpoint")
					assert.Equal(t, "snap1", r.URL.Query().Get("restore_to.snapshot.name"),
						"StorageUnitSnapshotRestore must send the expected restore_to.snapshot.name query parameter")
				}
				test.mockFunction(w, r)
			}))
			defer server.Close()
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			require.NotNil(t, rs, "the test REST client must be created")

			err := rs.StorageUnitSnapshotRestore(ctx, "snap1", "su1-uuid")
			test.assertErr(t, err, "StorageUnitSnapshotRestore must fail exactly for the failing rows")
		})
	}
}

// TestOntapREST_StorageUnitSnapshotDelete pins that StorageUnitSnapshotDelete behaves as each row expects for:
// deleted synchronously, accepted, backend return error.
func TestOntapREST_StorageUnitSnapshotDelete(t *testing.T) {
	job := &models.JobLink{UUID: new(strfmt.UUID("1234"))}

	tests := []struct {
		name         string
		mockFunction func(w http.ResponseWriter, r *http.Request)
		expected     *models.JobLinkResponse
		assertErr    assert.ErrorAssertionFunc
	}{
		{
			"DeletedSynchronously",
			mockJSONResponse(http.StatusOK, models.StorageUnitSnapshotJobLinkResponse{Job: job}),
			&models.JobLinkResponse{Job: job},
			assert.NoError,
		},
		{"Accepted", mockRequestAccepted, &models.JobLinkResponse{Job: job}, assert.NoError},
		{"BackendReturnError", mockRestError(http.StatusInternalServerError), nil, assert.Error},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, http.MethodDelete, r.Method, "StorageUnitSnapshotDelete must send a DELETE request")
				assert.Equal(t, storageUnitsPath+"/su1-uuid/snapshots/snap1-uuid", r.URL.Path,
					"StorageUnitSnapshotDelete must call the expected endpoint")
				test.mockFunction(w, r)
			}))
			defer server.Close()
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			require.NotNil(t, rs, "the test REST client must be created")

			jobLink, err := rs.StorageUnitSnapshotDelete(ctx, "su1-uuid", "snap1-uuid")
			test.assertErr(t, err, "StorageUnitSnapshotDelete must fail exactly for the failing rows")
			assert.Equal(t, test.expected, jobLink, "StorageUnitSnapshotDelete must produce the expected jobLink")
		})
	}
}

// TestOntapREST_StorageUnitCloneCreate pins that StorageUnitCloneCreate behaves as each row expects for: accepted
// from snapshot, accepted without snapshot, created synchronously, accepted job failed, backend return error.
func TestOntapREST_StorageUnitCloneCreate(t *testing.T) {
	tests := []struct {
		name         string
		snapshot     string
		mockFunction func(w http.ResponseWriter, r *http.Request)
		assertErr    assert.ErrorAssertionFunc
	}{
		{"AcceptedFromSnapshot", "snap1", mockS3JobAccepted(mockJobResponse), assert.NoError},
		{"AcceptedWithoutSnapshot", "", mockS3JobAccepted(mockJobResponse), assert.NoError},
		{
			"CreatedSynchronously",
			"snap1",
			func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/cluster/jobs/1234" {
					mockJobResponse(w, r)
					return
				}
				mockJSONResponse(http.StatusCreated, models.StorageUnitJobLinkResponse{
					Job: &models.JobLink{UUID: new(strfmt.UUID("1234"))},
				})(w, r)
			},
			assert.NoError,
		},
		{"AcceptedJobFailed", "snap1", mockS3JobAccepted(mockJobResponseJobStateFailure), assert.Error},
		{"BackendReturnError", "snap1", mockRestError(http.StatusBadRequest), assert.Error},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var posted models.StorageUnit
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost {
					assert.Equal(t, storageUnitsPath, r.URL.Path,
						"StorageUnitCloneCreate must call the expected endpoint")
					assert.NoError(t, json.NewDecoder(r.Body).Decode(&posted), "the request body must be valid JSON")
				}
				test.mockFunction(w, r)
			}))
			defer server.Close()
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			require.NotNil(t, rs, "the test REST client must be created")

			err := rs.StorageUnitCloneCreate(ctx, "su1-uuid", "clone1", test.snapshot)
			test.assertErr(t, err, "StorageUnitCloneCreate must fail exactly for the failing rows")
			assert.Equal(t, "clone1", *posted.Name, "StorageUnitCloneCreate must produce the expected posted.Name")
			require.NotNil(t, posted.Clone, "StorageUnitCloneCreate must produce posted.Clone")
			assert.Equal(t, "su1-uuid", *posted.Clone.Source.StorageUnit.UUID,
				"StorageUnitCloneCreate must produce the expected posted.Clone.Source.StorageUnit.UUID")
			if test.snapshot == "" {
				assert.Nil(t, posted.Clone.Source.Snapshot,
					"StorageUnitCloneCreate must return no posted.Clone.Source.Snapshot on failure")
			} else {
				assert.Equal(t, test.snapshot, *posted.Clone.Source.Snapshot.Name,
					"StorageUnitCloneCreate must produce the expected posted.Clone.Source.Snapshot.Name")
			}
		})
	}
}

// TestOntapREST_StorageUnitCloneSplitStart pins that StorageUnitCloneSplitStart behaves as each row expects for:
// ok, accepted, backend return error.
func TestOntapREST_StorageUnitCloneSplitStart(t *testing.T) {
	tests := []struct {
		name         string
		mockFunction func(w http.ResponseWriter, r *http.Request)
		assertErr    assert.ErrorAssertionFunc
	}{
		{"OK", mockJSONResponse(http.StatusOK, models.StorageUnitJobLinkResponse{}), assert.NoError},
		{"Accepted", mockRequestAccepted, assert.NoError},
		{"BackendReturnError", mockRestError(http.StatusBadRequest), assert.Error},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var patched models.StorageUnit
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, http.MethodPatch, r.Method, "StorageUnitCloneSplitStart must send a PATCH request")
				assert.Equal(t, storageUnitsPath+"/su1-uuid", r.URL.Path,
					"StorageUnitCloneSplitStart must call the expected endpoint")
				assert.NoError(t, json.NewDecoder(r.Body).Decode(&patched), "the request body must be valid JSON")
				test.mockFunction(w, r)
			}))
			defer server.Close()
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			require.NotNil(t, rs, "the test REST client must be created")

			err := rs.StorageUnitCloneSplitStart(ctx, "su1-uuid")
			test.assertErr(t, err, "StorageUnitCloneSplitStart must fail exactly for the failing rows")
			assert.True(t, *patched.Clone.SplitInitiated,
				"StorageUnitCloneSplitStart: patched.Clone.SplitInitiated must be true")
		})
	}
}

func getStorageUnitClone(name, sourceSU, sourceSnapshot string) *models.StorageUnit {
	return &models.StorageUnit{
		Name: new(name),
		Clone: &models.StorageUnitClone{
			Source: &models.StorageUnitCloneInlineSource{
				StorageUnit: &models.StorageUnitCloneInlineSourceInlineStorageUnit{Name: new(sourceSU)},
				Snapshot:    &models.StorageUnitCloneInlineSourceInlineSnapshot{Name: new(sourceSnapshot)},
			},
		},
	}
}

// TestOntapREST_StorageUnitListAllBackedBySnapshot pins that StorageUnitListAllBackedBySnapshot behaves as each row
// expects for: multiple pages, first page without count, next page without count, no records, next page failed,
// backend return error.
func TestOntapREST_StorageUnitListAllBackedBySnapshot(t *testing.T) {
	firstPage := func(next *models.Href) any {
		return models.StorageUnitResponse{
			StorageUnitResponseInlineRecords: []*models.StorageUnit{
				getStorageUnitClone("clone1", "su1", "snap1"),
				getStorageUnitClone("clone2", "su1", "snap2"),
				getStorageUnitClone("clone3", "su2", "snap1"),
				{Name: new("notAClone")},
				{},
			},
			NumRecords: new(int64(5)),
			Links:      &models.CollectionLinks{Next: next},
		}
	}
	firstPageNoCount := func(next *models.Href) any {
		return models.StorageUnitResponse{
			StorageUnitResponseInlineRecords: []*models.StorageUnit{getStorageUnitClone("clone1", "su1", "snap1")},
			Links:                            &models.CollectionLinks{Next: next},
		}
	}
	lastPage := mockJSONResponse(http.StatusOK, models.StorageUnitResponse{
		StorageUnitResponseInlineRecords: []*models.StorageUnit{getStorageUnitClone("clone4", "su1", "snap1")},
		NumRecords:                       new(int64(1)),
	})
	middlePage := func() func(w http.ResponseWriter, r *http.Request) {
		calls := 0
		return func(w http.ResponseWriter, r *http.Request) {
			calls++
			if calls > 1 {
				lastPage(w, r)
				return
			}
			mockJSONResponse(http.StatusOK, models.StorageUnitResponse{
				StorageUnitResponseInlineRecords: []*models.StorageUnit{getStorageUnitClone("clone5", "su1", "snap1")},
				NumRecords:                       new(int64(1)),
				Links: &models.CollectionLinks{
					Next: &models.Href{Href: new(storageUnitsPath + "?start.uuid=last")},
				},
			})(w, r)
		}
	}

	tests := []struct {
		name         string
		mockFunction func(w http.ResponseWriter, r *http.Request)
		expected     []string
		assertErr    assert.ErrorAssertionFunc
	}{
		{
			"MultiplePages",
			mockPaginatedResponse(firstPage, middlePage()),
			[]string{"clone1", "clone5", "clone4"},
			assert.NoError,
		},
		{
			"FirstPageWithoutCount",
			mockPaginatedResponse(firstPageNoCount, lastPage),
			[]string{"clone1", "clone4"},
			assert.NoError,
		},
		{
			"NextPageWithoutCount",
			mockPaginatedResponse(firstPage, mockJSONResponse(http.StatusOK, models.StorageUnitResponse{})),
			[]string{"clone1"},
			assert.NoError,
		},
		{"NoRecords", mockJSONResponse(http.StatusOK, models.StorageUnitResponse{}), []string{}, assert.NoError},
		{
			"NextPageFailed",
			mockPaginatedResponse(firstPage, mockRestError(http.StatusInternalServerError)),
			nil,
			assert.Error,
		},
		{"BackendReturnError", mockRestError(http.StatusInternalServerError), nil, assert.Error},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, storageUnitsPath, r.URL.Path,
					"StorageUnitListAllBackedBySnapshot must call the expected endpoint")
				assert.Equal(t, "su1", r.URL.Query().Get("clone.source.storage_unit.name"),
					"the clones must be filtered by their source storage unit")
				assert.Equal(t, "snap1", r.URL.Query().Get("clone.source.snapshot.name"),
					"the clones must be filtered by their source snapshot")
				test.mockFunction(w, r)
			}))
			defer server.Close()
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			require.NotNil(t, rs, "the test REST client must be created")

			names, err := rs.StorageUnitListAllBackedBySnapshot(ctx, "su1", "snap1")
			test.assertErr(t, err, "StorageUnitListAllBackedBySnapshot must fail exactly for the failing rows")
			assert.Equal(t, test.expected, names, "StorageUnitListAllBackedBySnapshot must produce the expected names")
		})
	}
}

// TestOntapREST_NVMeRemoveHostFromSubsystem pins that NVMeRemoveHostFromSubsystem behaves as each row expects for:
// removed, backend return error.
func TestOntapREST_NVMeRemoveHostFromSubsystem(t *testing.T) {
	tests := []struct {
		name         string
		mockFunction func(w http.ResponseWriter, r *http.Request)
		assertErr    assert.ErrorAssertionFunc
	}{
		{"Removed", mockJSONResponse(http.StatusOK, nil), assert.NoError},
		{"BackendReturnError", mockRestError(http.StatusInternalServerError), assert.Error},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, http.MethodDelete, r.Method, "NVMeRemoveHostFromSubsystem must send a DELETE request")
				assert.Equal(t, "/api/protocols/nvme/subsystems/subsys-uuid/hosts/nqn.host1", r.URL.Path,
					"NVMeRemoveHostFromSubsystem must call the expected endpoint")
				test.mockFunction(w, r)
			}))
			defer server.Close()
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			require.NotNil(t, rs, "the test REST client must be created")

			err := rs.NVMeRemoveHostFromSubsystem(ctx, "nqn.host1", "subsys-uuid")
			test.assertErr(t, err, "NVMeRemoveHostFromSubsystem must fail exactly for the failing rows")
		})
	}
}

// TestOntapREST_NVMeNamespaceRename pins that NVMeNamespaceRename behaves as each row expects for: renamed
// synchronously, accepted job succeeded, accepted job failed, backend return error.
func TestOntapREST_NVMeNamespaceRename(t *testing.T) {
	tests := []struct {
		name         string
		mockFunction func(w http.ResponseWriter, r *http.Request)
		assertErr    assert.ErrorAssertionFunc
	}{
		{
			"RenamedSynchronously",
			mockJSONResponse(http.StatusOK, models.NvmeNamespaceJobLinkResponse{}),
			assert.NoError,
		},
		{"AcceptedJobSucceeded", mockS3JobAccepted(mockJobResponse), assert.NoError},
		{"AcceptedJobFailed", mockS3JobAccepted(mockJobResponseJobStateFailure), assert.Error},
		{"BackendReturnError", mockRestError(http.StatusBadRequest), assert.Error},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var patched models.NvmeNamespace
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPatch {
					assert.Equal(t, "/api/storage/namespaces/ns-uuid", r.URL.Path,
						"NVMeNamespaceRename must call the expected endpoint")
					assert.NoError(t, json.NewDecoder(r.Body).Decode(&patched), "the request body must be valid JSON")
				}
				test.mockFunction(w, r)
			}))
			defer server.Close()
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			require.NotNil(t, rs, "the test REST client must be created")

			err := rs.NVMeNamespaceRename(ctx, "ns-uuid", "ns-new")
			test.assertErr(t, err, "NVMeNamespaceRename must fail exactly for the failing rows")
			assert.Equal(t, "ns-new", *patched.Name, "NVMeNamespaceRename must produce the expected patched.Name")
		})
	}
}

// TestOntapREST_ExportRuleList_Pagination pins that ExportRuleList behaves as each row expects for: multiple pages,
// first page without count, next page without count, next page failed.
func TestOntapREST_ExportRuleList_Pagination(t *testing.T) {
	rulesPath := "/api/protocols/nfs/export-policies/1/rules"
	rulePage := func(match string, next *models.Href, numRecords *int64) models.ExportRuleResponse {
		page := models.ExportRuleResponse{
			ExportRuleResponseInlineRecords: []*models.ExportRule{
				{ExportRuleInlineClients: []*models.ExportClients{{Match: new(match)}}},
			},
			NumRecords: numRecords,
		}
		if next != nil {
			page.Links = &models.ExportRuleResponseInlineLinks{Next: next}
		}
		return page
	}
	nextLink := &models.Href{Href: new(rulesPath + "?start.index=2")}
	lastLink := &models.Href{Href: new(rulesPath + "?start.index=3")}

	tests := []struct {
		name            string
		pages           []any
		expectedMatches []string
		expectedCount   int64
		assertErr       assert.ErrorAssertionFunc
	}{
		{
			name:      "MultiplePages",
			assertErr: assert.NoError,
			pages: []any{
				rulePage("a", nextLink, new(int64(1))),
				rulePage("b", lastLink, new(int64(1))),
				rulePage("c", nil, new(int64(1))),
			},
			expectedMatches: []string{"a", "b", "c"},
			expectedCount:   3,
		},
		{
			name:            "FirstPageWithoutCount",
			assertErr:       assert.NoError,
			pages:           []any{rulePage("a", nextLink, nil), rulePage("b", nil, new(int64(1)))},
			expectedMatches: []string{"a", "b"},
		},
		{
			name:            "NextPageWithoutCount",
			assertErr:       assert.NoError,
			pages:           []any{rulePage("a", nextLink, new(int64(1))), models.ExportRuleResponse{}},
			expectedMatches: []string{"a"},
			expectedCount:   1,
		},
		{
			name:      "NextPageFailed",
			pages:     []any{rulePage("a", nextLink, new(int64(1)))},
			assertErr: assert.Error,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var mu sync.Mutex
			page := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != rulesPath {
					mockExportPolicyResponse(w, r)
					return
				}
				mu.Lock()
				current := page
				page++
				mu.Unlock()
				if current >= len(test.pages) {
					mockRestError(http.StatusInternalServerError)(w, r)
					return
				}
				mockJSONResponse(http.StatusOK, test.pages[current])(w, r)
			}))
			defer server.Close()
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			require.NotNil(t, rs, "the test REST client must be created")

			result, err := rs.ExportRuleList(ctx, "fake-exportPolicy")
			test.assertErr(t, err, "ExportRuleList must fail exactly for the failing rows")
			if err != nil {
				assert.Nil(t, result, "ExportRuleList must return no result on failure")
				return
			}
			require.NoError(t, err, "ExportRuleList must succeed")
			matches := make([]string, 0)
			for _, rule := range result.Payload.ExportRuleResponseInlineRecords {
				matches = append(matches, *rule.ExportRuleInlineClients[0].Match)
			}
			assert.Equal(t, test.expectedMatches, matches, "ExportRuleList must produce the expected matches")
			if test.expectedCount != 0 {
				assert.Equal(t, test.expectedCount, *result.Payload.NumRecords, "NumRecords must total every page")
			}
		})
	}
}

func mockRestErrorWithCode(statusCode int, code, message *string) func(w http.ResponseWriter, r *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		setHTTPResponseHeader(w, statusCode)
		json.NewEncoder(w).Encode(models.ErrorResponse{Error: &models.ReturnedError{Code: code, Message: message}})
	}
}

// mockJobSequence answers job GETs with the supplied handlers in order, repeating the last one.
func mockJobSequence(
	handlers ...func(w http.ResponseWriter, r *http.Request),
) func(w http.ResponseWriter, r *http.Request) {
	var mu sync.Mutex
	calls := 0
	return func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		i := min(calls, len(handlers)-1)
		calls++
		mu.Unlock()
		handlers[i](w, r)
	}
}

func getSnapmirrorRelationshipResponse(
	sourcePath *string, transfer *models.SnapmirrorRelationshipInlineTransfer,
) models.SnapmirrorRelationshipResponse {
	return models.SnapmirrorRelationshipResponse{
		SnapmirrorRelationshipResponseInlineRecords: []*models.SnapmirrorRelationship{
			{
				UUID:        new(strfmt.UUID("rel-uuid")),
				Destination: &models.SnapmirrorEndpoint{Path: new("svm0:vol1")},
				Source:      &models.SnapmirrorSourceEndpoint{Path: sourcePath},
				Transfer:    transfer,
			},
		},
		NumRecords: new(int64(1)),
	}
}

// TestOntapREST_SnapmirrorAbort_ActiveTransfer pins that SnapmirrorAbort behaves as each row expects for: aborted,
// abort failed.
func TestOntapREST_SnapmirrorAbort_ActiveTransfer(t *testing.T) {
	transfer := &models.SnapmirrorRelationshipInlineTransfer{UUID: new(strfmt.UUID("transfer-uuid"))}
	relationships := mockJSONResponse(http.StatusOK, getSnapmirrorRelationshipResponse(new("svm1:vol1"), transfer))

	tests := []struct {
		name      string
		patchFn   func(w http.ResponseWriter, r *http.Request)
		assertErr assert.ErrorAssertionFunc
	}{
		{"Aborted", mockJSONResponse(http.StatusOK, models.SnapmirrorTransfer{}), assert.NoError},
		{"AbortFailed", mockRestError(http.StatusInternalServerError), assert.Error},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var patched models.SnapmirrorTransfer
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPatch {
					assert.Equal(t, "/api/snapmirror/relationships/rel-uuid/transfers/transfer-uuid", r.URL.Path,
						"SnapmirrorAbort must call the expected endpoint")
					assert.NoError(t, json.NewDecoder(r.Body).Decode(&patched), "the request body must be valid JSON")
					test.patchFn(w, r)
					return
				}
				relationships(w, r)
			}))
			defer server.Close()
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			require.NotNil(t, rs, "the test REST client must be created")

			err := rs.SnapmirrorAbort(ctx, "vol1", "svm0", "vol1", "svm1")
			test.assertErr(t, err, "SnapmirrorAbort must fail exactly for the failing rows")
			require.NotNil(t, patched.State, "SnapmirrorAbort must produce patched.State")
			assert.Equal(t, models.SnapmirrorRelationshipInlineTransferStateAborted, *patched.State,
				"SnapmirrorAbort must produce the expected patched.State")
		})
	}
}

// TestOntapREST_SnapmirrorDeleteViaDestination_ErrorPaths pins that SnapmirrorDeleteViaDestination behaves as each
// row expects for: falls back to relationship get, destination delete entry missing is ignored, destination delete
// failed with message, destination delete failed without message, destination delete malformed error, source info
// delete entry missing is ignored, source info delete failed with other code, source info delete malformed error,
// relationship get failed.
func TestOntapREST_SnapmirrorDeleteViaDestination_ErrorPaths(t *testing.T) {
	tests := []struct {
		name               string
		sourcePath         *string
		destinationOnlyFn  func(w http.ResponseWriter, r *http.Request)
		sourceInfoOnlyFn   func(w http.ResponseWriter, r *http.Request)
		listFn             func(w http.ResponseWriter, r *http.Request)
		assertErr          assert.ErrorAssertionFunc
		expectedErrMessage string
	}{
		{
			name:              "FallsBackToRelationshipGet",
			assertErr:         assert.NoError,
			destinationOnlyFn: mockRequestAccepted,
			sourceInfoOnlyFn:  mockRequestAccepted,
		},
		{
			name:              "DestinationDeleteEntryMissingIsIgnored",
			assertErr:         assert.NoError,
			sourcePath:        new("svm1:vol1"),
			destinationOnlyFn: mockRestErrorWithCode(http.StatusNotFound, new(ENTRY_DOESNT_EXIST), new("gone")),
			sourceInfoOnlyFn:  mockRequestAccepted,
		},
		{
			name:               "DestinationDeleteFailedWithMessage",
			sourcePath:         new("svm1:vol1"),
			destinationOnlyFn:  mockRestErrorWithCode(http.StatusBadRequest, new("13001"), new("delete refused")),
			assertErr:          assert.Error,
			expectedErrMessage: "delete refused",
		},
		{
			name:               "DestinationDeleteFailedWithoutMessage",
			sourcePath:         new("svm1:vol1"),
			destinationOnlyFn:  mockRestErrorWithCode(http.StatusBadRequest, new("13001"), nil),
			assertErr:          assert.Error,
			expectedErrMessage: "13001",
		},
		{
			name:              "DestinationDeleteMalformedError",
			sourcePath:        new("svm1:vol1"),
			destinationOnlyFn: mockNilPayloadResponse,
			assertErr:         assert.Error,
		},
		{
			name:              "SourceInfoDeleteEntryMissingIsIgnored",
			assertErr:         assert.NoError,
			sourcePath:        new("svm1:vol1"),
			destinationOnlyFn: mockRequestAccepted,
			sourceInfoOnlyFn:  mockRestErrorWithCode(http.StatusNotFound, new(ENTRY_DOESNT_EXIST), new("gone")),
		},
		{
			name:              "SourceInfoDeleteFailedWithOtherCode",
			sourcePath:        new("svm1:vol1"),
			destinationOnlyFn: mockRequestAccepted,
			sourceInfoOnlyFn:  mockRestErrorWithCode(http.StatusBadRequest, new("13001"), new("refused")),
			assertErr:         assert.Error,
		},
		{
			name:              "SourceInfoDeleteMalformedError",
			sourcePath:        new("svm1:vol1"),
			destinationOnlyFn: mockRequestAccepted,
			sourceInfoOnlyFn:  mockNilPayloadResponse,
			assertErr:         assert.Error,
		},
		{
			name:      "RelationshipGetFailed",
			listFn:    mockJSONResponse(http.StatusOK, models.SnapmirrorRelationshipResponse{}),
			assertErr: assert.Error,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			listFn := test.listFn
			if listFn == nil {
				listFn = mockJSONResponse(http.StatusOK, getSnapmirrorRelationshipResponse(test.sourcePath, nil))
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/api/cluster/jobs/1234":
					mockJobResponse(w, r)
				case r.Method == http.MethodDelete && r.URL.Query().Get("destination_only") == "true":
					test.destinationOnlyFn(w, r)
				case r.Method == http.MethodDelete && r.URL.Query().Get("source_info_only") == "true":
					test.sourceInfoOnlyFn(w, r)
				default:
					listFn(w, r)
				}
			}))
			defer server.Close()
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			require.NotNil(t, rs, "the test REST client must be created")

			err := rs.SnapmirrorDeleteViaDestination(ctx, "vol1", "svm0")
			test.assertErr(t, err, "SnapmirrorDeleteViaDestination must fail exactly for the failing rows")
			if err != nil {
				if test.expectedErrMessage != "" {
					assert.ErrorContains(t, err, test.expectedErrMessage,
						"SnapmirrorDeleteViaDestination must report the cause of the failure")
				}
			} else {
				assert.NoError(t, err, "SnapmirrorDeleteViaDestination must succeed")
			}
		})
	}
}

// TestOntapREST_NVMeNamespaceCreate_RequestBodyAndJob pins that NVMeNamespaceCreate behaves as each row expects
// for: created synchronously, created name mismatch, accepted job succeeded, accepted job failed, invalid size.
func TestOntapREST_NVMeNamespaceCreate_RequestBodyAndJob(t *testing.T) {
	createdNamespace := func(name string) func(w http.ResponseWriter, r *http.Request) {
		return mockJSONResponse(http.StatusCreated, models.NvmeNamespaceResponse{
			NvmeNamespaceResponseInlineRecords: []*models.NvmeNamespace{{Name: new(name)}},
			NumRecords:                         new(int64(1)),
		})
	}

	tests := []struct {
		name         string
		size         string
		mockFunction func(w http.ResponseWriter, r *http.Request)
		assertErr    assert.ErrorAssertionFunc
	}{
		{"CreatedSynchronously", "1g", createdNamespace("ns1"), assert.NoError},
		{"CreatedNameMismatch", "1g", createdNamespace("other"), assert.Error},
		{"AcceptedJobSucceeded", "1g", mockS3JobAccepted(mockJobResponse), assert.NoError},
		{"AcceptedJobFailed", "1g", mockS3JobAccepted(mockJobResponseJobStateFailure), assert.Error},
		{"InvalidSize", "-1", createdNamespace("ns1"), assert.Error},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var posted *models.NvmeNamespace
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost {
					assert.Equal(t, "/api/storage/namespaces", r.URL.Path,
						"NVMeNamespaceCreate must call the expected endpoint")
					posted = &models.NvmeNamespace{}
					assert.NoError(t, json.NewDecoder(r.Body).Decode(posted), "the request body must be valid JSON")
				}
				test.mockFunction(w, r)
			}))
			defer server.Close()
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			require.NotNil(t, rs, "the test REST client must be created")

			err := rs.NVMeNamespaceCreate(ctx, NVMeNamespace{
				Name:      "ns1",
				Size:      test.size,
				OsType:    "linux",
				BlockSize: 4096,
				QosPolicy: QosPolicyGroup{Name: "qos1"},
			})
			test.assertErr(t, err, "NVMeNamespaceCreate must fail exactly for the failing rows")
			if err == nil {
				require.NotNil(t, posted, "NVMeNamespaceCreate must produce posted")
				assert.Equal(t, "qos1", *posted.QosPolicy.Name,
					"NVMeNamespaceCreate must produce the expected posted.QosPolicy.Name")
				assert.Equal(t, int64(1<<30), *posted.Space.Size,
					"NVMeNamespaceCreate must produce the expected posted.Space.Size")
			}
		})
	}
}

// TestOntapREST_NVMeNamespaceCloneCreate pins that NVMeNamespaceCloneCreate behaves as each row expects for: cloned
// synchronously, cloned name mismatch, accepted job succeeded, accepted job failed, backend return error.
func TestOntapREST_NVMeNamespaceCloneCreate(t *testing.T) {
	clonedNamespace := func(name string) func(w http.ResponseWriter, r *http.Request) {
		return mockJSONResponse(http.StatusCreated, models.NvmeNamespaceResponse{
			NvmeNamespaceResponseInlineRecords: []*models.NvmeNamespace{{Name: new(name)}},
			NumRecords:                         new(int64(1)),
		})
	}

	tests := []struct {
		name         string
		mockFunction func(w http.ResponseWriter, r *http.Request)
		assertErr    assert.ErrorAssertionFunc
	}{
		{"ClonedSynchronously", clonedNamespace("/vol/vol1/clone"), assert.NoError},
		{"ClonedNameMismatch", clonedNamespace("other"), assert.Error},
		{"AcceptedJobSucceeded", mockS3JobAccepted(mockJobResponse), assert.NoError},
		{"AcceptedJobFailed", mockS3JobAccepted(mockJobResponseJobStateFailure), assert.Error},
		{"BackendReturnError", mockRestError(http.StatusBadRequest), assert.Error},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var posted map[string]any
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost {
					assert.Equal(t, "/api/storage/namespaces", r.URL.Path,
						"NVMeNamespaceCloneCreate must call the expected endpoint")
					assert.NoError(t, json.NewDecoder(r.Body).Decode(&posted), "the request body must be valid JSON")
				}
				test.mockFunction(w, r)
			}))
			defer server.Close()
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			require.NotNil(t, rs, "the test REST client must be created")

			err := rs.NVMeNamespaceCloneCreate(ctx, "/vol/vol1/clone", "/vol/vol1/.snapshot/snap1/ns1")
			test.assertErr(t, err, "NVMeNamespaceCloneCreate must fail exactly for the failing rows")
			assert.Equal(t, "/vol/vol1/clone", posted["name"])
			assert.Equal(t, map[string]any{"source": map[string]any{"name": "/vol/vol1/.snapshot/snap1/ns1"}},
				posted["clone"], "the source must be given by name only")
			assert.NotContains(t, posted, "space", "ONTAP rejects a size for a clone")
			assert.NotContains(t, posted, "os_type", "ONTAP rejects an OS type for a clone")
		})
	}
}

// TestOntapREST_NVMeNamespaceRestoreFromClone pins that NVMeNamespaceRestoreFromClone behaves as each row expects
// for: restored synchronously, accepted job succeeded, accepted job failed, backend return error.
func TestOntapREST_NVMeNamespaceRestoreFromClone(t *testing.T) {
	tests := []struct {
		name         string
		mockFunction func(w http.ResponseWriter, r *http.Request)
		assertErr    assert.ErrorAssertionFunc
	}{
		{
			"RestoredSynchronously",
			mockJSONResponse(http.StatusOK, models.NvmeNamespaceJobLinkResponse{}),
			assert.NoError,
		},
		{"AcceptedJobSucceeded", mockS3JobAccepted(mockJobResponse), assert.NoError},
		{"AcceptedJobFailed", mockS3JobAccepted(mockJobResponseJobStateFailure), assert.Error},
		{"BackendReturnError", mockRestError(http.StatusBadRequest), assert.Error},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var patched map[string]any
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPatch {
					assert.Equal(t, "/api/storage/namespaces/ns-uuid", r.URL.Path,
						"NVMeNamespaceRestoreFromClone must call the expected endpoint")
					assert.NoError(t, json.NewDecoder(r.Body).Decode(&patched), "the request body must be valid JSON")
				}
				test.mockFunction(w, r)
			}))
			defer server.Close()
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			require.NotNil(t, rs, "the test REST client must be created")

			err := rs.NVMeNamespaceRestoreFromClone(ctx, "ns-uuid", "/vol/vol1/snap")
			test.assertErr(t, err, "NVMeNamespaceRestoreFromClone must fail exactly for the failing rows")
			assert.Equal(t, map[string]any{
				"clone": map[string]any{"source": map[string]any{"name": "/vol/vol1/snap"}},
			}, patched, "only the clone source may be sent")
		})
	}

	t.Run("NoUUID", func(t *testing.T) {
		rs := newRestClient("127.0.0.1:0", http.DefaultClient)
		assert.Error(t, rs.NVMeNamespaceRestoreFromClone(ctx, "", "/vol/vol1/snap"))
	})
}

// TestOntapREST_NetworkIPInterfacesList_FollowsNextLinks pins that NetworkIPInterfacesList behaves as each row
// expects for: multiple pages, next page without count, next page failed, backend return error.
func TestOntapREST_NetworkIPInterfacesList_FollowsNextLinks(t *testing.T) {
	ipInterface := func(address string) *models.IPInterface {
		return &models.IPInterface{IP: &models.IPInfo{Address: new(models.IPAddress(address))}}
	}
	firstPage := func(next *models.Href) any {
		return models.IPInterfaceResponse{
			IPInterfaceResponseInlineRecords: []*models.IPInterface{ipInterface("1.1.1.1")},
			Links:                            &models.IPInterfaceResponseInlineLinks{Next: next},
		}
	}
	middlePage := func() func(w http.ResponseWriter, r *http.Request) {
		calls := 0
		return func(w http.ResponseWriter, r *http.Request) {
			calls++
			page := models.IPInterfaceResponse{
				IPInterfaceResponseInlineRecords: []*models.IPInterface{ipInterface(fmt.Sprintf("2.2.2.%d", calls))},
				NumRecords:                       new(int64(1)),
			}
			if calls == 1 {
				page.Links = &models.IPInterfaceResponseInlineLinks{
					Next: &models.Href{Href: new("/api/network/ip/interfaces?start.uuid=last")},
				}
			}
			mockJSONResponse(http.StatusOK, page)(w, r)
		}
	}

	tests := []struct {
		name              string
		mockFunction      func(w http.ResponseWriter, r *http.Request)
		expectedAddresses []string
		assertErr         assert.ErrorAssertionFunc
	}{
		{
			"MultiplePages",
			mockPaginatedResponse(firstPage, middlePage()),
			[]string{"1.1.1.1", "2.2.2.1", "2.2.2.2"},
			assert.NoError,
		},
		{
			"NextPageWithoutCount",
			mockPaginatedResponse(firstPage, mockJSONResponse(http.StatusOK, models.IPInterfaceResponse{})),
			[]string{"1.1.1.1"},
			assert.NoError,
		},
		{
			"NextPageFailed",
			mockPaginatedResponse(firstPage, mockRestError(http.StatusInternalServerError)),
			nil,
			assert.Error,
		},
		{"BackendReturnError", mockRestError(http.StatusInternalServerError), nil, assert.Error},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "/api/network/ip/interfaces", r.URL.Path,
					"NetworkIPInterfacesList must call the expected endpoint")
				test.mockFunction(w, r)
			}))
			defer server.Close()
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			require.NotNil(t, rs, "the test REST client must be created")

			result, err := rs.NetworkIPInterfacesList(ctx)
			test.assertErr(t, err, "NetworkIPInterfacesList must fail exactly for the failing rows")
			if err != nil {
				assert.Nil(t, result, "NetworkIPInterfacesList must return no result on failure")
				return
			}
			require.NoError(t, err, "NetworkIPInterfacesList must succeed")
			addresses := make([]string, 0)
			for _, record := range result.Payload.IPInterfaceResponseInlineRecords {
				addresses = append(addresses, string(*record.IP.Address))
			}
			assert.Equal(t, test.expectedAddresses, addresses,
				"NetworkIPInterfacesList must produce the expected addresses")
		})
	}
}

// TestOntapREST_QuotaGetEntry_CountsEntriesAcrossPages pins that QuotaGetEntry behaves as each row expects for:
// single entry across pages, multiple entries across pages, next page without count, unfinished pagination, next
// page failed, no entries.
func TestOntapREST_QuotaGetEntry_CountsEntriesAcrossPages(t *testing.T) {
	quotaRule := func(uuid string) *models.QuotaRule {
		return &models.QuotaRule{UUID: new(uuid)}
	}
	firstPage := func(records ...*models.QuotaRule) func(next *models.Href) any {
		return func(next *models.Href) any {
			return models.QuotaRuleResponse{
				QuotaRuleResponseInlineRecords: records,
				Links:                          &models.QuotaRuleResponseInlineLinks{Next: next},
			}
		}
	}
	nextPage := func(records ...*models.QuotaRule) func(w http.ResponseWriter, r *http.Request) {
		return mockJSONResponse(http.StatusOK, models.QuotaRuleResponse{
			QuotaRuleResponseInlineRecords: records,
			NumRecords:                     new(int64(len(records))),
		})
	}

	tests := []struct {
		name             string
		mockFunction     func(w http.ResponseWriter, r *http.Request)
		expectedUUID     string
		assertErr        assert.ErrorAssertionFunc
		isNotFoundExpect bool
	}{
		{
			name:         "SingleEntryAcrossPages",
			assertErr:    assert.NoError,
			mockFunction: mockPaginatedResponse(firstPage(), nextPage(quotaRule("rule-1"))),
			expectedUUID: "rule-1",
		},
		{
			name:         "MultipleEntriesAcrossPages",
			mockFunction: mockPaginatedResponse(firstPage(quotaRule("rule-1")), nextPage(quotaRule("rule-2"))),
			assertErr:    assert.Error,
		},
		{
			name:      "NextPageWithoutCount",
			assertErr: assert.NoError,
			mockFunction: mockPaginatedResponse(firstPage(quotaRule("rule-1")),
				mockJSONResponse(http.StatusOK, models.QuotaRuleResponse{})),
			expectedUUID: "rule-1",
		},
		{
			name: "UnfinishedPagination",
			mockFunction: mockPaginatedResponse(firstPage(),
				mockJSONResponse(http.StatusOK, models.QuotaRuleResponse{})),
			assertErr: assert.Error,
		},
		{
			name:         "NextPageFailed",
			mockFunction: mockPaginatedResponse(firstPage(), mockRestError(http.StatusInternalServerError)),
			assertErr:    assert.Error,
		},
		{
			name:             "NoEntries",
			mockFunction:     mockJSONResponse(http.StatusOK, models.QuotaRuleResponse{NumRecords: new(int64(0))}),
			assertErr:        assert.Error,
			isNotFoundExpect: true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "/api/storage/quota/rules", r.URL.Path, "QuotaGetEntry must call the expected endpoint")
				assert.Equal(t, "qtree1", r.URL.Query().Get("qtree.name"),
					"QuotaGetEntry must send the expected qtree.name query parameter")
				test.mockFunction(w, r)
			}))
			defer server.Close()
			rs := newRestClient(server.Listener.Addr().String(), server.Client())
			require.NotNil(t, rs, "the test REST client must be created")

			rule, err := rs.QuotaGetEntry(ctx, "vol1", "qtree1", "tree")
			test.assertErr(t, err, "QuotaGetEntry must fail exactly for the failing rows")
			if err != nil {
				assert.Nil(t, rule, "QuotaGetEntry must return no rule on failure")
			} else {
				assert.NoError(t, err, "QuotaGetEntry must succeed")
				assert.Equal(t, test.expectedUUID, *rule.UUID, "QuotaGetEntry must produce the expected rule.UUID")
			}
			assert.Equal(t, test.isNotFoundExpect, errors.IsNotFoundError(err),
				"QuotaGetEntry must classify the error as NotFoundError exactly when expected")
		})
	}
}

// restRoute is one canned ONTAP REST reply, matched on the request method and exact URL path.
type restRoute struct {
	method string
	path   string
	status int
	body   any
}

// newRESTRouteServer starts an httptest server that answers only the given routes; any other request fails the
// test, so a row also pins which calls are made. It returns a RestClient pointed at the server.
func newRESTRouteServer(t *testing.T, routes []restRoute) *RestClient {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, route := range routes {
			if route.method == r.Method && route.path == r.URL.Path {
				setHTTPResponseHeader(w, route.status)
				if err := json.NewEncoder(w).Encode(route.body); err != nil {
					t.Errorf("encode reply for %s %s: %v", r.Method, r.URL.Path, err)
				}
				return
			}
		}
		t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		setHTTPResponseHeader(w, http.StatusNotFound)
	}))
	t.Cleanup(server.Close)
	rs := newRestClient(server.Listener.Addr().String(), server.Client())
	require.NotNil(t, rs, "the REST client must be created")
	return rs
}

// restVolumeRecords returns a volume collection reply with one record, as ONTAP sends it for a lookup by name.
func restVolumeRecords(record map[string]any) map[string]any {
	return map[string]any{"records": []any{record}, "num_records": 1}
}

const restVolumeUUID = "6c1f-vol-uuid"

var (
	restVolumeLookup = restRoute{
		http.MethodGet, "/api/storage/volumes", http.StatusOK,
		restVolumeRecords(map[string]any{
			"name": "vol1", "uuid": restVolumeUUID, "nas": map[string]any{"path": "/vol1"},
		}),
	}
	restVolumePatchOK = restRoute{
		http.MethodPatch, "/api/storage/volumes/" + restVolumeUUID, http.StatusOK, map[string]any{},
	}
	restVolumeDeleteOK = restRoute{
		http.MethodDelete, "/api/storage/volumes/" + restVolumeUUID, http.StatusOK, map[string]any{},
	}
)

// TestRestClient_VolumeOperations_UnexpectedResponse pins that every volume change that ONTAP must run as a job
// reports an error when ONTAP answers 200 without a job, instead of reporting success, and that the steady-state
// and synchronous cases do not send or wait for a job.
func TestRestClient_VolumeOperations_UnexpectedResponse(t *testing.T) {
	flexvol := models.VolumeStyleFlexvol

	tests := []struct {
		name      string
		routes    []restRoute
		call      func(rs *RestClient) error
		assertErr assert.ErrorAssertionFunc
	}{
		{
			name:   "mount to the current junction path is a no-op",
			routes: []restRoute{restVolumeLookup},
			call: func(rs *RestClient) error {
				return rs.mountVolumeByNameAndStyle(ctx, "vol1", "/vol1", flexvol)
			},
			assertErr: assert.NoError,
		},
		{
			name:   "mount answered without a job",
			routes: []restRoute{restVolumeLookup, restVolumePatchOK},
			call: func(rs *RestClient) error {
				return rs.mountVolumeByNameAndStyle(ctx, "vol1", "/new-path", flexvol)
			},
		},
		{
			name:   "unmount answered without a job",
			routes: []restRoute{restVolumeLookup, restVolumePatchOK},
			call: func(rs *RestClient) error {
				return rs.unmountVolumeByNameAndStyle(ctx, "vol1", flexvol)
			},
		},
		{
			name:   "destroy by name completed synchronously",
			routes: []restRoute{restVolumeLookup, restVolumeDeleteOK},
			call: func(rs *RestClient) error {
				return rs.destroyVolumeByNameAndStyle(ctx, "vol1", flexvol, false)
			},
			assertErr: assert.NoError,
		},
		{
			name:   "destroy by UUID completed synchronously",
			routes: []restRoute{restVolumeDeleteOK},
			call: func(rs *RestClient) error {
				return rs.destroyVolumeByUUID(ctx, restVolumeUUID, true)
			},
			assertErr: assert.NoError,
		},
		{
			name:   "modify answered without a job",
			routes: []restRoute{restVolumeLookup, restVolumePatchOK},
			call: func(rs *RestClient) error {
				return rs.modifyVolumeByNameAndStyle(ctx, Volume{Name: "vol1", Comment: "new comment"}, flexvol)
			},
		},
		{
			name:   "export policy change answered without a job",
			routes: []restRoute{restVolumeLookup, restVolumePatchOK},
			call: func(rs *RestClient) error {
				return rs.modifyVolumeExportPolicyByNameAndStyle(ctx, "vol1", "policy2", flexvol)
			},
		},
		{
			name:   "unix permissions change answered without a job",
			routes: []restRoute{restVolumeLookup, restVolumePatchOK},
			call: func(rs *RestClient) error {
				return rs.modifyVolumeUnixPermissionsByNameAndStyle(ctx, "vol1", "0755", flexvol)
			},
		},
		{
			name:   "comment change answered without a job",
			routes: []restRoute{restVolumeLookup, restVolumePatchOK},
			call: func(rs *RestClient) error {
				return rs.setVolumeCommentByNameAndStyle(ctx, "vol1", "new comment", flexvol)
			},
		},
		{
			name:   "rename answered without a job",
			routes: []restRoute{restVolumeLookup, restVolumePatchOK},
			call: func(rs *RestClient) error {
				return rs.renameVolumeByNameAndStyle(ctx, "vol1", "vol1-renamed", flexvol)
			},
		},
		{
			name:   "QoS policy change answered without a job",
			routes: []restRoute{restVolumeLookup, restVolumePatchOK},
			call: func(rs *RestClient) error {
				return rs.setVolumeQosPolicyGroupNameByNameAndStyle(ctx, "vol1", QosPolicyGroup{
					Name: "gold", Kind: QosPolicyGroupKind,
				}, flexvol)
			},
		},
		{
			name:   "snapshot restore answered without a job",
			routes: []restRoute{restVolumeLookup, restVolumePatchOK},
			call: func(rs *RestClient) error {
				return rs.restoreSnapshotByNameAndStyle(ctx, "snap1", "vol1", flexvol)
			},
		},
		{
			name:   "clone split started synchronously",
			routes: []restRoute{restVolumeLookup, restVolumePatchOK},
			call: func(rs *RestClient) error {
				return rs.startCloneSplitByNameAndStyle(ctx, "vol1", flexvol)
			},
			assertErr: assert.NoError,
		},
		{
			name:   "snapshot directory change answered without a job",
			routes: []restRoute{restVolumeLookup, restVolumePatchOK},
			call: func(rs *RestClient) error {
				return rs.VolumeModifySnapshotDirectoryAccess(ctx, "vol1", "", true)
			},
		},
		{
			name:   "FlexGroup snapshot directory change answered without a job",
			routes: []restRoute{restVolumeLookup, restVolumePatchOK},
			call: func(rs *RestClient) error {
				return rs.FlexGroupVolumeModifySnapshotDirectoryAccess(ctx, "vol1", false)
			},
		},
		{
			name:   "FlexGroup destroy answered without a job",
			routes: []restRoute{restVolumeLookup, restVolumeDeleteOK},
			call: func(rs *RestClient) error {
				return rs.FlexGroupDestroy(ctx, "vol1", false)
			},
		},
		{
			name:   "resize with an invalid size",
			routes: []restRoute{restVolumeLookup},
			call: func(rs *RestClient) error {
				return rs.setVolumeSizeByNameAndStyle(ctx, "vol1", "-1", flexvol)
			},
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.ErrorContains(t, err, "invalid volume size", "a negative size must be rejected")
			},
		},
		{
			name:   "resize completed synchronously",
			routes: []restRoute{restVolumeLookup, restVolumePatchOK},
			call: func(rs *RestClient) error {
				return rs.setVolumeSizeByNameAndStyle(ctx, "vol1", "2GiB", flexvol)
			},
			assertErr: assert.NoError,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rs := newRESTRouteServer(t, tt.routes)

			err := tt.call(rs)

			if tt.assertErr == nil {
				assert.ErrorContains(t, err, "unexpected response from volume",
					"a 200 reply without a job must not be reported as success")
				return
			}
			tt.assertErr(t, err, "unexpected result")
		})
	}
}

// TestRestClient_RenameVolume_MissingUUIDIsAnError pins that renaming a volume
// whose REST record omits its UUID returns an error without panicking.
func TestRestClient_RenameVolume_MissingUUIDIsAnError(t *testing.T) {
	rs := newRESTRouteServer(t, []restRoute{{
		http.MethodGet, "/api/storage/volumes", http.StatusOK, restVolumeRecords(map[string]any{"name": "vol1"}),
	}})

	var err error
	assert.NotPanics(t, func() {
		err = rs.renameVolumeByNameAndStyle(ctx, "vol1", "vol1-renamed", models.VolumeStyleFlexvol)
	}, "a volume without a UUID must not panic")
	assert.ErrorContains(t, err, "could not find volume uuid with name vol1", "a missing UUID must be an error")
}

// TestRestClient_SetVolumeQosPolicyGroupName_MissingUUIDIsAnError pins that setting
// a QoS policy group on a volume whose REST record omits its UUID returns an error without panicking.
func TestRestClient_SetVolumeQosPolicyGroupName_MissingUUIDIsAnError(t *testing.T) {
	rs := newRESTRouteServer(t, []restRoute{{
		http.MethodGet, "/api/storage/volumes", http.StatusOK, restVolumeRecords(map[string]any{"name": "vol1"}),
	}})

	var err error
	assert.NotPanics(t, func() {
		err = rs.setVolumeQosPolicyGroupNameByNameAndStyle(ctx, "vol1", QosPolicyGroup{
			Name: "gold", Kind: QosPolicyGroupKind,
		}, models.VolumeStyleFlexvol)
	}, "a volume without a UUID must not panic")
	assert.ErrorContains(t, err, "could not find volume uuid with name vol1", "a missing UUID must be an error")
}

// newRESTPagedServer starts an httptest server that answers every collection GET with three pages of one record
// each, following the next links ONTAP sends. The first page omits num_records unless firstPageCounted is set, and
// failPage, when not empty, makes that page fail with HTTP 500. Requests for lookupPath get lookupBody instead.
func newRESTPagedServer(
	t *testing.T, firstPageCounted bool, failPage, lookupPath string, lookupBody any,
) *RestClient {
	t.Helper()
	record := func(n int) map[string]any {
		return map[string]any{
			"name": fmt.Sprintf("rec%d", n), "uuid": fmt.Sprintf("uuid-%d", n),
			"volume": map[string]any{"name": "vol1"},
		}
	}
	page := func(n int, next string) map[string]any {
		body := map[string]any{"records": []any{record(n)}}
		if n > 1 || firstPageCounted {
			body["num_records"] = 1
		}
		if next != "" {
			body["_links"] = map[string]any{"next": map[string]any{"href": "/api/next?start.uuid=" + next}}
		}
		return body
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body any
		current := r.URL.Query().Get("start.uuid")
		switch {
		case lookupPath != "" && r.URL.Path == lookupPath:
			body = lookupBody
		case current != "" && current == failPage:
			setHTTPResponseHeader(w, http.StatusInternalServerError)
			failure := map[string]any{"error": map[string]any{"message": "page failed"}}
			if err := json.NewEncoder(w).Encode(failure); err != nil {
				t.Errorf("encode error reply: %v", err)
			}
			return
		case current == "page2":
			body = page(2, "page3")
		case current == "page3":
			body = page(3, "")
		default:
			body = page(1, "page2")
		}
		setHTTPResponseHeader(w, http.StatusOK)
		if err := json.NewEncoder(w).Encode(body); err != nil {
			t.Errorf("encode page reply: %v", err)
		}
	}))
	t.Cleanup(server.Close)
	rs := newRestClient(server.Listener.Addr().String(), server.Client())
	require.NotNil(t, rs, "the REST client must be created")
	return rs
}

// restPagedCall runs one paginated RestClient call and returns how many records and how many counted records it
// collected over all pages.
type restPagedCall func(rs *RestClient) (records int, counted int64, err error)

// restPagedCalls are the paginated collection calls of the REST client, each reduced to what it collected.
var restPagedCalls = map[string]restPagedCall{
	"SnapshotList": func(rs *RestClient) (int, int64, error) {
		r, err := rs.SnapshotList(ctx, restVolumeUUID)
		if err != nil {
			return 0, 0, err
		}
		return len(r.Payload.SnapshotResponseInlineRecords), *r.Payload.NumRecords, nil
	},
	"IgroupList": func(rs *RestClient) (int, int64, error) {
		r, err := rs.IgroupList(ctx, "*", []string{"name"})
		if err != nil {
			return 0, 0, err
		}
		return len(r.Payload.IgroupResponseInlineRecords), *r.Payload.NumRecords, nil
	},
	"LunList": func(rs *RestClient) (int, int64, error) {
		r, err := rs.LunList(ctx, "*", []string{"name"})
		if err != nil {
			return 0, 0, err
		}
		return len(r.Payload.LunResponseInlineRecords), *r.Payload.NumRecords, nil
	},
	"NetworkIPInterfacesList": func(rs *RestClient) (int, int64, error) {
		r, err := rs.NetworkIPInterfacesList(ctx)
		if err != nil {
			return 0, 0, err
		}
		return len(r.Payload.IPInterfaceResponseInlineRecords), *r.Payload.NumRecords, nil
	},
	"AggregateList": func(rs *RestClient) (int, int64, error) {
		r, err := rs.AggregateList(ctx, "*", []string{"name"})
		if err != nil {
			return 0, 0, err
		}
		return len(r.Payload.AggregateResponseInlineRecords), *r.Payload.NumRecords, nil
	},
	"SvmList": func(rs *RestClient) (int, int64, error) {
		r, err := rs.SvmList(ctx, "*")
		if err != nil {
			return 0, 0, err
		}
		return len(r.Payload.SvmResponseInlineRecords), *r.Payload.NumRecords, nil
	},
	"NodeList": func(rs *RestClient) (int, int64, error) {
		r, err := rs.NodeList(ctx, "*")
		if err != nil {
			return 0, 0, err
		}
		return len(r.Payload.NodeResponseInlineRecords), *r.Payload.NumRecords, nil
	},
	"ExportPolicyList": func(rs *RestClient) (int, int64, error) {
		r, err := rs.ExportPolicyList(ctx, "*")
		if err != nil {
			return 0, 0, err
		}
		return len(r.Payload.ExportPolicyResponseInlineRecords), *r.Payload.NumRecords, nil
	},
	"QtreeList": func(rs *RestClient) (int, int64, error) {
		r, err := rs.QtreeList(ctx, "qtree", "vol", []string{"name"})
		if err != nil {
			return 0, 0, err
		}
		return len(r.Payload.QtreeResponseInlineRecords), *r.Payload.NumRecords, nil
	},
	"QtreeGetAll": func(rs *RestClient) (int, int64, error) {
		r, err := rs.QtreeGetAll(ctx, "vol")
		if err != nil {
			return 0, 0, err
		}
		return len(r.Payload.QtreeResponseInlineRecords), *r.Payload.NumRecords, nil
	},
	"QuotaEntryList": func(rs *RestClient) (int, int64, error) {
		r, err := rs.QuotaEntryList(ctx, "vol1")
		if err != nil {
			return 0, 0, err
		}
		return len(r.Payload.QuotaRuleResponseInlineRecords), *r.Payload.NumRecords, nil
	},
	"NVMeNamespaceList": func(rs *RestClient) (int, int64, error) {
		r, err := rs.NVMeNamespaceList(ctx, "*", []string{"name"})
		if err != nil {
			return 0, 0, err
		}
		return len(r.Payload.NvmeNamespaceResponseInlineRecords), *r.Payload.NumRecords, nil
	},
	"StorageUnitSnapshotList": func(rs *RestClient) (int, int64, error) {
		r, err := rs.StorageUnitSnapshotList(ctx, "su-uuid")
		if err != nil {
			return 0, 0, err
		}
		return len(r.Payload.StorageUnitSnapshotResponseInlineRecords), *r.Payload.NumRecords, nil
	},
}

// TestRestClient_PaginatedLists pins that every paginated list follows next links over three pages, keeps every
// record, sums num_records over the pages, and returns the error of a failed later page.
func TestRestClient_PaginatedLists(t *testing.T) {
	for name, call := range restPagedCalls {
		t.Run(name+" collects all pages", func(t *testing.T) {
			rs := newRESTPagedServer(t, true, "", "", nil)

			records, counted, err := call(rs)

			require.NoError(t, err, "a three-page list must succeed")
			assert.Equal(t, 3, records, "every record of every page must be kept")
			assert.Equal(t, int64(3), counted, "num_records must be summed over the pages")
		})

		t.Run(name+" later page fails", func(t *testing.T) {
			rs := newRESTPagedServer(t, false, "page3", "", nil)

			_, _, err := call(rs)

			assert.Error(t, err, "a failed later page must fail the list")
		})
	}
}

// TestRestClient_PaginatedLookups pins the paginated calls that reduce the pages to one answer: an export rule list
// after the policy lookup, a qtree count, a quota entry that matches more than once, qtree existence over several
// matches, and an NVMe subsystem list.
func TestRestClient_PaginatedLookups(t *testing.T) {
	t.Run("export rules of a policy", func(t *testing.T) {
		rs := newRESTPagedServer(t, true, "", "/api/protocols/nfs/export-policies",
			map[string]any{"records": []any{map[string]any{"name": "policy1", "id": 7}}, "num_records": 1})

		rules, err := rs.ExportRuleList(ctx, "policy1")

		require.NoError(t, err, "listing the rules must succeed")
		assert.Len(t, rules.Payload.ExportRuleResponseInlineRecords, 3, "every rule of every page must be kept")
		assert.Equal(t, int64(3), *rules.Payload.NumRecords, "num_records must be summed over the pages")
	})

	t.Run("qtree count over three pages", func(t *testing.T) {
		rs := newRESTPagedServer(t, true, "", "", nil)

		count, err := rs.QtreeCount(ctx, "vol1")

		assert.NoError(t, err, "counting qtrees must succeed")
		assert.Equal(t, 2, count, "the count must sum num_records over the pages and leave out the volume's own qtree")
	})

	t.Run("qtree count later page fails", func(t *testing.T) {
		rs := newRESTPagedServer(t, false, "page2", "", nil)

		count, err := rs.QtreeCount(ctx, "vol1")

		assert.Error(t, err, "a failed later page must fail the count")
		assert.Zero(t, count, "no count may be returned with an error")
	})

	t.Run("quota entry found on several pages", func(t *testing.T) {
		rs := newRESTPagedServer(t, false, "", "", nil)

		rule, err := rs.QuotaGetEntry(ctx, "vol1", "qtree1", "tree")

		assert.ErrorContains(t, err, "more than one quota rule entry for vol1/qtree1 found",
			"a quota entry matched on several pages must be ambiguous")
		assert.Nil(t, rule, "no rule may be returned when the match is ambiguous")
	})

	t.Run("qtree matched in several volumes", func(t *testing.T) {
		rs := newRESTPagedServer(t, false, "", "", nil)

		exists, flexvol, err := rs.QtreeExists(ctx, "qtree1", "vol*")

		assert.NoError(t, err, "an ambiguous qtree is not an error")
		assert.False(t, exists, "a qtree matched more than once must not be reported as existing")
		assert.Empty(t, flexvol, "no FlexVol may be named for an ambiguous qtree")
	})

	t.Run("qtree later page fails", func(t *testing.T) {
		rs := newRESTPagedServer(t, false, "page2", "", nil)

		_, _, err := rs.QtreeExists(ctx, "qtree1", "vol1")

		assert.Error(t, err, "a failed later page must fail the lookup")
	})

	t.Run("NVMe subsystems over three pages", func(t *testing.T) {
		rs := newRESTPagedServer(t, true, "", "", nil)

		subsystems, err := rs.NVMeSubsystemList(ctx, "", []string{"name"})

		require.NoError(t, err, "a three-page list must succeed")
		assert.Len(t, subsystems.Payload.NvmeSubsystemResponseInlineRecords, 3, "every subsystem must be kept")
		assert.Equal(t, int64(3), *subsystems.Payload.NumRecords, "num_records must be summed over the pages")
	})
}

// restFakeRequest is a runtime.ClientRequest that records query parameters and can be told to reject them.
type restFakeRequest struct {
	runtime.ClientRequest
	setErr error
	query  url.Values
}

func (r *restFakeRequest) SetQueryParam(name string, values ...string) error {
	if r.setErr != nil {
		return r.setErr
	}
	if r.query == nil {
		r.query = url.Values{}
	}
	r.query[name] = values
	return nil
}

// TestRequestWrappers_WriteToRequest pins how the query and pagination wrappers build a request: the wrapped
// parameters are written first and their error stops the request, then the extra or next-link query parameters
// are applied, and any parse or set failure is returned.
func TestRequestWrappers_WriteToRequest(t *testing.T) {
	writeErr := errors.New("wrapped parameters rejected")
	setErr := errors.New("query parameter rejected")
	okParams := runtime.ClientRequestWriterFunc(func(runtime.ClientRequest, strfmt.Registry) error { return nil })
	failParams := runtime.ClientRequestWriterFunc(func(runtime.ClientRequest, strfmt.Registry) error {
		return writeErr
	})

	tests := []struct {
		name      string
		writer    runtime.ClientRequestWriter
		setErr    error
		expected  url.Values
		assertErr assert.ErrorAssertionFunc
	}{
		{
			name:   "query wrapper, wrapped parameters fail",
			writer: &QueryWrapper{originalParams: failParams, queryParams: map[string]string{"a": "1"}},
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.ErrorIs(t, err, writeErr, "the wrapped parameters' error must be returned")
			},
		},
		{
			name:   "query wrapper, query parameter rejected",
			writer: &QueryWrapper{originalParams: okParams, queryParams: map[string]string{"a": "1"}},
			setErr: setErr,
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.ErrorIs(t, err, setErr, "a rejected query parameter must be returned")
			},
		},
		{
			name:      "query wrapper without wrapped parameters",
			writer:    &QueryWrapper{queryParams: map[string]string{"return_timeout": "120"}},
			expected:  url.Values{"return_timeout": {"120"}},
			assertErr: assert.NoError,
		},
		{
			name:   "next link, wrapped parameters fail",
			writer: NewParamWrapper(failParams, &models.Href{Href: new("/api/x?start.uuid=2")}),
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.ErrorIs(t, err, writeErr, "the wrapped parameters' error must be returned")
			},
		},
		{
			name:   "next link that is not a URL",
			writer: NewParamWrapper(okParams, &models.Href{Href: new("%zz")}),
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.ErrorContains(t, err, "invalid URL escape", "a bad next link must be an error")
			},
		},
		{
			name:   "next link with a bad query",
			writer: NewParamWrapper(okParams, &models.Href{Href: new("/api/x?start.uuid=%zz")}),
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.ErrorContains(t, err, "invalid URL escape", "a bad next-link query must be an error")
			},
		},
		{
			name:   "next link query parameter rejected",
			writer: NewParamWrapper(okParams, &models.Href{Href: new("/api/x?start.uuid=2")}),
			setErr: setErr,
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.ErrorIs(t, err, setErr, "a rejected next-link parameter must be returned")
			},
		},
		{
			name:      "next link parameters applied",
			writer:    NewParamWrapper(okParams, &models.Href{Href: new("/api/x?start.uuid=2&max_records=5")}),
			expected:  url.Values{"start.uuid": {"2"}, "max_records": {"5"}},
			assertErr: assert.NoError,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := &restFakeRequest{setErr: tt.setErr}

			err := tt.writer.WriteToRequest(req, strfmt.Default)

			tt.assertErr(t, err, "unexpected WriteToRequest result")
			assert.Equal(t, tt.expected, req.query, "only the expected query parameters may be set")
		})
	}
}

// TestWithNextLink_NilLink pins that a missing next link leaves the client operation unchanged.
func TestWithNextLink_NilLink(t *testing.T) {
	params := runtime.ClientRequestWriterFunc(func(runtime.ClientRequest, strfmt.Registry) error { return nil })
	op := &runtime.ClientOperation{Params: params}

	WithNextLink(nil)(op)

	_, wrapped := op.Params.(*ParamWrapper)
	assert.False(t, wrapped, "a nil next link must not wrap the operation's parameters")
}

// TestHasNextLink_Shapes pins that HasNextLink is false for results whose links have no next entry or whose next
// entry has no href, rather than panicking on an unexpected shape.
func TestHasNextLink_Shapes(t *testing.T) {
	type noNext struct{ Links *struct{ Self string } }
	type noHref struct {
		Links struct{ Next struct{ Target string } }
	}

	assert.False(t, HasNextLink(&noNext{Links: &struct{ Self string }{Self: "/api/x"}}),
		"links without a next entry must not paginate")
	assert.False(t, HasNextLink(noHref{}), "a next entry without an href must not paginate")
}

// TestReflectionHelpers_RecoverFromPanics pins that ValidatePayloadExists and ExtractErrorResponse turn a value
// that panics under reflection into an error.
func TestReflectionHelpers_RecoverFromPanics(t *testing.T) {
	notAStruct := new(42)

	assert.ErrorContains(t, ValidatePayloadExists(ctx, notAStruct), "recovered from panic",
		"a pointer to a non-struct must be reported, not panic")

	errorResponse, err := ExtractErrorResponse(ctx, notAStruct)
	assert.ErrorContains(t, err, "recovered from panic", "a pointer to a non-struct must be reported, not panic")
	assert.Nil(t, errorResponse, "no error response may be returned after a panic")
}

// restLunRecords returns a LUN collection reply holding the given records.
func restLunRecords(records ...map[string]any) map[string]any {
	items := make([]any, len(records))
	for i, record := range records {
		items[i] = record
	}
	return map[string]any{"records": items, "num_records": len(records)}
}

// restAmbiguousLunLookup answers a LUN lookup by name with two matching LUNs.
var restAmbiguousLunLookup = restRoute{
	http.MethodGet, "/api/storage/luns", http.StatusOK, restLunRecords(
		map[string]any{"name": "/vol/vol1/lun0", "uuid": "lun-uuid-a"},
		map[string]any{"name": "/vol/vol1/lun0", "uuid": "lun-uuid-b"},
	),
}

// TestRestClient_LunOperations_AmbiguousName pins that every LUN operation that looks the LUN up by name fails,
// without changing anything, when the name matches more than one LUN.
func TestRestClient_LunOperations_AmbiguousName(t *testing.T) {
	const lunPath = "/vol/vol1/lun0"

	tests := []struct {
		name string
		call func(rs *RestClient) error
	}{
		{"LunGetAttribute", func(rs *RestClient) error {
			_, err := rs.LunGetAttribute(ctx, lunPath, "fstype")
			return err
		}},
		{"LunSetAttribute", func(rs *RestClient) error { return rs.LunSetAttribute(ctx, lunPath, "fstype", "xfs") }},
		{"LunGetComment", func(rs *RestClient) error {
			_, err := rs.LunGetComment(ctx, lunPath)
			return err
		}},
		{"LunSetComment", func(rs *RestClient) error { return rs.LunSetComment(ctx, lunPath, "comment") }},
		{"LunSetQosPolicyGroup", func(rs *RestClient) error { return rs.LunSetQosPolicyGroup(ctx, lunPath, "gold") }},
		{"LunRename", func(rs *RestClient) error { return rs.LunRename(ctx, lunPath, "/vol/vol1/lun1") }},
		{"LunMap", func(rs *RestClient) error {
			_, err := rs.LunMap(ctx, "igroup1", lunPath, 3)
			return err
		}},
		{"LunMapAddReportingNode", func(rs *RestClient) error {
			return rs.LunMapAddReportingNode(ctx, "igroup1", lunPath, "node-a")
		}},
		{"LunMapRemoveReportingNode", func(rs *RestClient) error {
			return rs.LunMapRemoveReportingNode(ctx, "igroup1", lunPath, "node-a")
		}},
		{"LunSize", func(rs *RestClient) error {
			_, err := rs.LunSize(ctx, lunPath)
			return err
		}},
		{"LunSetSize", func(rs *RestClient) error {
			_, err := rs.LunSetSize(ctx, lunPath, "2GiB")
			return err
		}},
		{"LunMapGetReportingNodes", func(rs *RestClient) error {
			_, err := rs.LunMapGetReportingNodes(ctx, "igroup1", lunPath)
			return err
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rs := newRESTRouteServer(t, []restRoute{restAmbiguousLunLookup})

			err := tt.call(rs)

			assert.Error(t, err, "a LUN name that matches more than one LUN must fail the operation")
		})
	}

	t.Run("LunUnmap", func(t *testing.T) {
		rs := newRESTRouteServer(t, []restRoute{restAmbiguousLunLookup, {
			http.MethodGet, "/api/protocols/san/lun-maps", http.StatusOK, map[string]any{
				"records":     []any{map[string]any{"igroup": map[string]any{"name": "igroup1", "uuid": "ig-uuid"}}},
				"num_records": 1,
			},
		}})

		err := rs.LunUnmap(ctx, "igroup1", lunPath)

		assert.Error(t, err, "a LUN name that matches more than one LUN must fail the unmap")
	})
}

// TestRestClient_LunGetByName_AmbiguousNameIsAnError pins that LunGetByName returns
// an ambiguity error rather than (nil, nil) when multiple LUNs match the name.
func TestRestClient_LunGetByName_AmbiguousNameIsAnError(t *testing.T) {
	rs := newRESTRouteServer(t, []restRoute{restAmbiguousLunLookup})

	lun, err := rs.LunGetByName(ctx, "/vol/vol1/lun0", []string{"name"})

	assert.Error(t, err, "an ambiguous LUN name must be an error")
	assert.False(t, errors.IsNotFoundError(err), "an ambiguous LUN name must not look like a missing LUN")
	assert.Nil(t, lun, "no LUN may be returned for an ambiguous name")
}

// TestRestClient_LunGetByName_SingleRecordCountWithEmptyRecords pins that a malformed response
// reporting num_records == 1 with an empty records slice returns a distinct error rather than
// claiming multiple matching LUNs were found.
func TestRestClient_LunGetByName_SingleRecordCountWithEmptyRecords(t *testing.T) {
	rs := newRESTRouteServer(t, []restRoute{{
		http.MethodGet, "/api/storage/luns", http.StatusOK,
		map[string]any{"num_records": 1, "records": []any{}},
	}})

	lun, err := rs.LunGetByName(ctx, "/vol/vol1/lun0", []string{"name"})

	assert.ErrorContains(t, err, "response reported 1 record but returned none")
	assert.False(t, errors.IsNotFoundError(err))
	assert.Nil(t, lun)
}

// TestRestClient_ExportRuleDestroy_NotFoundAndErrors pins that ExportRuleDestroy treats
// ENTRY_DOESNT_EXIST as idempotent success and returns real or malformed ONTAP REST errors.
func TestRestClient_ExportRuleDestroy_NotFoundAndErrors(t *testing.T) {
	policyRoute := restRoute{
		http.MethodGet, "/api/protocols/nfs/export-policies", http.StatusOK,
		map[string]any{
			"num_records": 1,
			"records":     []any{map[string]any{"id": 1, "name": "policy1"}},
		},
	}

	tests := []struct {
		name      string
		deleteRsp restRoute
		wantErr   string
	}{
		{
			name: "entry does not exist is idempotent",
			deleteRsp: restRoute{
				http.MethodDelete, "/api/protocols/nfs/export-policies/1/rules/3", http.StatusNotFound,
				map[string]any{"error": map[string]any{"code": ENTRY_DOESNT_EXIST, "message": "entry doesn't exist"}},
			},
		},
		{
			name: "other REST error returns message",
			deleteRsp: restRoute{
				http.MethodDelete, "/api/protocols/nfs/export-policies/1/rules/3", http.StatusInternalServerError,
				map[string]any{"error": map[string]any{"code": "999999", "message": "policy is locked"}},
			},
			wantErr: "policy is locked",
		},
		{
			name: "malformed REST error without code is not swallowed",
			deleteRsp: restRoute{
				http.MethodDelete, "/api/protocols/nfs/export-policies/1/rules/3", http.StatusInternalServerError,
				map[string]any{"error": map[string]any{}},
			},
			wantErr: "500",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rs := newRESTRouteServer(t, []restRoute{policyRoute, tt.deleteRsp})

			ok, err := rs.ExportRuleDestroy(ctx, "policy1", 3)

			if tt.wantErr == "" {
				assert.NoError(t, err)
				assert.Nil(t, ok)
			} else {
				assert.ErrorContains(t, err, tt.wantErr)
			}
		})
	}
}

// TestRestClient_LunAttributesAndComment pins that a LUN without a comment is an error and that an attribute
// recorded without a value reads as empty.
func TestRestClient_LunAttributesAndComment(t *testing.T) {
	t.Run("no comment", func(t *testing.T) {
		rs := newRESTRouteServer(t, []restRoute{{
			http.MethodGet, "/api/storage/luns", http.StatusOK,
			restLunRecords(map[string]any{"name": "/vol/vol1/lun0", "uuid": "lun-uuid-a"}),
		}})

		comment, err := rs.LunGetComment(ctx, "/vol/vol1/lun0")

		assert.ErrorContains(t, err, "LUN did not have a comment", "a LUN without a comment must be an error")
		assert.Empty(t, comment, "no comment may be returned")
	})

	t.Run("attribute without a value", func(t *testing.T) {
		rs := newRESTRouteServer(t, []restRoute{{
			http.MethodGet, "/api/storage/luns", http.StatusOK, restLunRecords(map[string]any{
				"name": "/vol/vol1/lun0", "uuid": "lun-uuid-a",
				"attributes": []any{map[string]any{"name": "fstype"}},
			}),
		}})

		value, err := rs.LunGetAttribute(ctx, "/vol/vol1/lun0", "fstype")

		assert.NoError(t, err, "an attribute without a value is not an error")
		assert.Empty(t, value, "an attribute without a value must read as empty")
	})
}

// restQtreeRecords returns a qtree collection reply holding n copies of the qtree qt1 in vol1.
func restQtreeRecords(n int, next bool) map[string]any {
	records := make([]any, n)
	for i := range records {
		records[i] = map[string]any{
			"id": 5, "name": "qt1", "volume": map[string]any{"uuid": "qt-vol-uuid", "name": "vol1"},
		}
	}
	body := map[string]any{"records": records, "num_records": n}
	if next {
		body["_links"] = map[string]any{"next": map[string]any{"href": "/api/storage/qtrees?start.uuid=2"}}
	}
	return body
}

// restQtreeJobFailure returns the routes for a qtree modify accepted as job j1 that then fails with code.
func restQtreeJobFailure(code int) []restRoute {
	job := map[string]any{"uuid": "j1", "state": "failure", "code": code, "message": "export policy missing"}
	return []restRoute{
		{http.MethodGet, "/api/storage/qtrees", http.StatusOK, restQtreeRecords(1, false)},
		{http.MethodPatch, "/api/storage/qtrees/qt-vol-uuid/5", http.StatusAccepted, map[string]any{
			"job": map[string]any{"uuid": "j1"},
		}},
		{http.MethodGet, "/api/cluster/jobs/j1", http.StatusOK, job},
	}
}

// TestRestClient_QtreeOperations_Errors pins the error paths of the qtree calls: malformed paths are rejected before
// any request, lookups that match nothing or more than one qtree fail, a failed modify or a delete job without an ID
// is an error, and a missing export policy in a modify job is a NotFoundError.
func TestRestClient_QtreeOperations_Errors(t *testing.T) {
	qtreeLookup := restRoute{http.MethodGet, "/api/storage/qtrees", http.StatusOK, restQtreeRecords(1, false)}
	noQtrees := restRoute{http.MethodGet, "/api/storage/qtrees", http.StatusOK, restQtreeRecords(0, false)}
	twoQtrees := restRoute{http.MethodGet, "/api/storage/qtrees", http.StatusOK, restQtreeRecords(2, false)}
	containsErr := func(fragment string) assert.ErrorAssertionFunc {
		return func(t assert.TestingT, err error, _ ...interface{}) bool {
			return assert.ErrorContains(t, err, fragment, "the error must say what went wrong")
		}
	}

	tests := []struct {
		name      string
		routes    []restRoute
		call      func(rs *RestClient) error
		assertErr assert.ErrorAssertionFunc
	}{
		{
			name:      "rename from a malformed path",
			call:      func(rs *RestClient) error { return rs.QtreeRename(ctx, "vol1", "/vol1/qt2") },
			assertErr: containsErr("vol1 is not a valid path"),
		},
		{
			name:      "rename to a malformed path",
			routes:    []restRoute{qtreeLookup},
			call:      func(rs *RestClient) error { return rs.QtreeRename(ctx, "/vol1/qt1", "qt2") },
			assertErr: containsErr("qt2 is not a valid path"),
		},
		{
			name: "rename rejected by ONTAP",
			routes: []restRoute{qtreeLookup, {
				http.MethodPatch, "/api/storage/qtrees/qt-vol-uuid/5", http.StatusInternalServerError,
				map[string]any{"error": map[string]any{"message": "rename failed"}},
			}},
			call: func(rs *RestClient) error { return rs.QtreeRename(ctx, "/vol1/qt1", "/vol1/qt2") },
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.Error(t, err, "a rejected rename must be an error")
			},
		},
		{
			name:      "destroy a malformed path",
			call:      func(rs *RestClient) error { return rs.QtreeDestroyAsync(ctx, "qt1", false) },
			assertErr: containsErr("qt1 is not a valid path"),
		},
		{
			name: "destroy accepted without a job",
			routes: []restRoute{qtreeLookup, {
				http.MethodDelete, "/api/storage/qtrees/qt-vol-uuid/5", http.StatusAccepted, map[string]any{},
			}},
			call:      func(rs *RestClient) error { return rs.QtreeDestroyAsync(ctx, "/vol1/qt1", true) },
			assertErr: containsErr("missing job result"),
		},
		{
			name: "destroy accepted with a job without an ID",
			routes: []restRoute{qtreeLookup, {
				http.MethodDelete, "/api/storage/qtrees/qt-vol-uuid/5", http.StatusAccepted,
				map[string]any{"job": map[string]any{}},
			}},
			call:      func(rs *RestClient) error { return rs.QtreeDestroyAsync(ctx, "/vol1/qt1", true) },
			assertErr: containsErr("missing job uuid for result"),
		},
		{
			name:   "lookup by name matches nothing",
			routes: []restRoute{noQtrees},
			call: func(rs *RestClient) error {
				_, err := rs.QtreeGetByName(ctx, "qt1", "vol1")
				return err
			},
			assertErr: containsErr("qtree qt1 not found"),
		},
		{
			name:   "lookup by name matches twice",
			routes: []restRoute{twoQtrees},
			call: func(rs *RestClient) error {
				_, err := rs.QtreeGetByName(ctx, "qt1", "vol1")
				return err
			},
			assertErr: containsErr("more than one qtree qt1 found"),
		},
		{
			name:   "lookup by path matches nothing",
			routes: []restRoute{noQtrees},
			call: func(rs *RestClient) error {
				_, err := rs.QtreeGetByPath(ctx, "/vol1/qt1", []string{"id"})
				return err
			},
			assertErr: containsErr("qtree path /vol1/qt1 not found"),
		},
		{
			name:   "lookup by path matches twice",
			routes: []restRoute{twoQtrees},
			call: func(rs *RestClient) error {
				_, err := rs.QtreeGetByPath(ctx, "/vol1/qt1", []string{"id"})
				return err
			},
			assertErr: containsErr("more than one qtree at path /vol1/qt1 found"),
		},
		{
			name:   "get matches nothing",
			routes: []restRoute{noQtrees},
			call: func(rs *RestClient) error {
				_, err := rs.QtreeGet(ctx, "qt1", "vol")
				return err
			},
			assertErr: containsErr("qtree qt1 not found"),
		},
		{
			name: "get with no records on the first of several pages",
			routes: []restRoute{{
				http.MethodGet, "/api/storage/qtrees", http.StatusOK, restQtreeRecords(0, true),
			}},
			call: func(rs *RestClient) error {
				_, err := rs.QtreeGet(ctx, "qt1", "vol")
				return err
			},
			assertErr: containsErr("more than one qtree qt1 found"),
		},
		{
			name:   "export policy change fails because the policy is missing",
			routes: restQtreeJobFailure(1703954),
			call: func(rs *RestClient) error {
				return rs.QtreeModifyExportPolicy(ctx, "qt1", "vol1", "missing-policy")
			},
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.True(t, errors.IsNotFoundError(err), "a missing export policy must be a NotFoundError")
			},
		},
		{
			name:   "export policy change job fails for another reason",
			routes: restQtreeJobFailure(917),
			call: func(rs *RestClient) error {
				return rs.QtreeModifyExportPolicy(ctx, "qt1", "vol1", "policy2")
			},
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.Error(t, err, "a failed job must be an error") &&
					assert.False(t, errors.IsNotFoundError(err), "another job failure must not be NotFound")
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rs := newRESTRouteServer(t, tt.routes)

			err := tt.call(rs)

			tt.assertErr(t, err, "unexpected qtree result")
		})
	}
}

// TestRestClient_VolumeMove_ServerError pins that a volume move ONTAP rejects with a 5xx is a terminal error, so
// the controller stops retrying it, and that it is not mistaken for invalid input.
func TestRestClient_VolumeMove_ServerError(t *testing.T) {
	rs := newRESTRouteServer(t, []restRoute{restVolumeLookup, {
		http.MethodPatch, "/api/storage/volumes/" + restVolumeUUID, http.StatusInternalServerError,
		map[string]any{"error": map[string]any{"message": "move engine unavailable", "code": "917927"}},
	}})

	jobID, err := rs.VolumeMove(ctx, "vol1", "aggr2", false)

	assert.True(t, errors.IsTerminalReconciliationError(err), "a 5xx volume move must be a terminal error")
	assert.False(t, errors.IsInvalidInputError(err), "a 5xx volume move must not be reported as invalid input")
	assert.Empty(t, jobID, "no job may be returned for a rejected move")
}
