// Copyright 2026 NetApp, Inc. All Rights Reserved.

package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/cloud"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	netapp "github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/netapp/armnetapp/v10"
	resourcegraph "github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resourcegraph/armresourcegraph"
	features "github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resources/armfeatures"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netapp/trident/pkg/collection"
)

const (
	fakeARMEndpoint      = "https://management.azure.test"
	fakeARMSubscription  = "mySubscription"
	fakeARMLocation      = "myLocation"
	fakeARMCorrelationID = "corr-id-1"
	fakeSubnetID         = "/subscriptions/" + fakeARMSubscription + "/resourceGroups/RG1/providers/Microsoft.Network" +
		"/virtualNetworks/VN1/subnets/SN1"
	fakeARMAsyncOperation = "/subscriptions/" + fakeARMSubscription + "/providers/Microsoft.NetApp/locations/" +
		fakeARMLocation + "/operationResults/op-1"
	// fakeStateWaitTime makes a state wait give up after its first check, so no test waits for a backoff interval.
	fakeStateWaitTime = time.Nanosecond
)

// fakeARMResponse is one canned reply from fakeARM.
type fakeARMResponse struct {
	status int
	body   string
	header http.Header
}

// fakeARMRequest records one request that fakeARM received.
type fakeARMRequest struct {
	method string
	path   string
	body   string
}

// fakeARM is an in-process Azure Resource Manager endpoint used as the SDK transport. Each "METHOD path" route
// replies with its queued responses in order, every request is recorded so tests can assert on what the SDK sent,
// and a request with no queued response or a queued response that is never requested fails the test.
type fakeARM struct {
	t        *testing.T
	mu       sync.Mutex
	routes   map[string][]fakeARMResponse
	requests []fakeARMRequest
}

func newFakeARM(t *testing.T) *fakeARM {
	t.Helper()
	server := &fakeARM{t: t, routes: make(map[string][]fakeARMResponse)}
	t.Cleanup(func() {
		server.mu.Lock()
		defer server.mu.Unlock()
		for route, queue := range server.routes {
			assert.Empty(t, queue, "every queued Azure response must be requested; %s was not", route)
		}
	})
	return server
}

// on queues responses for the route "method path".
func (f *fakeARM) on(method, path string, responses ...fakeARMResponse) {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := method + " " + path
	f.routes[key] = append(f.routes[key], responses...)
}

// sent returns the recorded requests for the route "method path".
func (f *fakeARM) sent(method, path string) []fakeARMRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	var matched []fakeARMRequest
	for _, r := range f.requests {
		if r.method == method && r.path == path {
			matched = append(matched, r)
		}
	}
	return matched
}

// requestCount returns how many requests fakeARM received.
func (f *fakeARM) requestCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.requests)
}

// Do implements policy.Transporter.
func (f *fakeARM) Do(req *http.Request) (*http.Response, error) {
	if err := req.Context().Err(); err != nil {
		return nil, err
	}

	var body []byte
	if req.Body != nil {
		var err error
		if body, err = io.ReadAll(req.Body); err != nil {
			return nil, err
		}
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	f.requests = append(f.requests, fakeARMRequest{method: req.Method, path: req.URL.Path, body: string(body)})

	key := req.Method + " " + req.URL.Path
	queue := f.routes[key]
	if len(queue) == 0 {
		f.t.Errorf("unexpected Azure request %s", key)
		return nil, fmt.Errorf("no fake Azure response for %s", key)
	}
	reply := queue[0]
	f.routes[key] = queue[1:]

	header := reply.header.Clone()
	if header == nil {
		header = make(http.Header)
	}
	header.Set("Content-Type", "application/json")
	header.Set(CorrelationIDHeader, fakeARMCorrelationID)

	return &http.Response{
		StatusCode: reply.status,
		Header:     header,
		Body:       io.NopCloser(strings.NewReader(reply.body)),
		Request:    req,
	}, nil
}

// armJSON returns a reply with the given status and JSON body.
func armJSON(status int, body string) fakeARMResponse {
	return fakeARMResponse{status: status, body: body}
}

// armError returns an ARM error reply.
func armError(status int, code, message string) fakeARMResponse {
	return fakeARMResponse{
		status: status,
		body:   fmt.Sprintf(`{"error":{"code":%q,"message":%q}}`, code, message),
	}
}

// armAccepted returns a 202 reply that starts an Azure-AsyncOperation long-running operation.
func armAccepted() fakeARMResponse {
	header := make(http.Header)
	header.Set("Azure-AsyncOperation", fakeARMEndpoint+fakeARMAsyncOperation)
	return fakeARMResponse{status: http.StatusAccepted, header: header}
}

// armModel marshals an SDK model into a 200 reply.
func armModel(t *testing.T, model any) fakeARMResponse {
	t.Helper()
	body, err := json.Marshal(model)
	require.NoError(t, err, "the SDK model must marshal to JSON")
	return armJSON(http.StatusOK, string(body))
}

// fakeTokenCredential satisfies azcore.TokenCredential without contacting Entra ID.
type fakeTokenCredential struct{}

func (fakeTokenCredential) GetToken(context.Context, policy.TokenRequestOptions) (azcore.AccessToken, error) {
	return azcore.AccessToken{Token: "fake-token", ExpiresOn: time.Now().Add(time.Hour)}, nil
}

// newFakeARMClient returns a Client whose SDK clients talk to server, with two discovered capacity pools
// (RG1/NA1/CP1 Premium and RG1/NA1/CP2 Standard) and SDK retries disabled.
func newFakeARMClient(t *testing.T, server *fakeARM) *Client {
	t.Helper()

	options := &arm.ClientOptions{
		ClientOptions: policy.ClientOptions{
			Cloud: cloud.Configuration{
				ActiveDirectoryAuthorityHost: "https://login.azure.test/",
				Services: map[cloud.ServiceName]cloud.ServiceConfiguration{
					cloud.ResourceManager: {Audience: fakeARMEndpoint, Endpoint: fakeARMEndpoint},
				},
			},
			Retry:     policy.RetryOptions{MaxRetries: -1},
			Transport: server,
		},
		DisableRPRegistration: true,
	}
	credential := fakeTokenCredential{}

	featuresClient, err := features.NewClient(fakeARMSubscription, credential, options)
	require.NoError(t, err, "the features client must build")
	graphClient, err := resourcegraph.NewClient(credential, options)
	require.NoError(t, err, "the resource graph client must build")
	volumesClient, err := netapp.NewVolumesClient(fakeARMSubscription, credential, options)
	require.NoError(t, err, "the volumes client must build")
	snapshotsClient, err := netapp.NewSnapshotsClient(fakeARMSubscription, credential, options)
	require.NoError(t, err, "the snapshots client must build")
	resourceClient, err := netapp.NewResourceClient(fakeARMSubscription, credential, options)
	require.NoError(t, err, "the resource client must build")

	resources := newAzureResources()
	cp1 := &CapacityPool{
		ID:            fakePoolPath("RG1", "NA1", "CP1"),
		ResourceGroup: "RG1", NetAppAccount: "NA1", Name: "CP1", FullName: "RG1/NA1/CP1",
		Location: fakeARMLocation, ServiceLevel: ServiceLevelPremium, QosType: QOSAuto,
	}
	cp2 := &CapacityPool{
		ID:            fakePoolPath("RG1", "NA1", "CP2"),
		ResourceGroup: "RG1", NetAppAccount: "NA1", Name: "CP2", FullName: "RG1/NA1/CP2",
		Location: fakeARMLocation, ServiceLevel: ServiceLevelStandard, QosType: QOSManual,
	}
	commitTestDiscovery(resources,
		map[string]*ResourceGroup{"RG1": {Name: "RG1"}},
		map[string]*NetAppAccount{"RG1/NA1": {ResourceGroup: "RG1", Name: "NA1", FullName: "RG1/NA1"}},
		map[string]*CapacityPool{cp1.FullName: cp1, cp2.FullName: cp2},
		map[string]*VirtualNetwork{"RG1/VN1": {ResourceGroup: "RG1", Name: "VN1", FullName: "RG1/VN1"}},
		map[string]*Subnet{"RG1/VN1/SN1": {
			ResourceGroup: "RG1", VirtualNetwork: "VN1", Name: "SN1", FullName: "RG1/VN1/SN1",
		}},
	)

	return &Client{
		config: &ClientConfig{
			SubscriptionID:  fakeARMSubscription,
			Location:        fakeARMLocation,
			DebugTraceFlags: map[string]bool{"method": true, "api": true, "discovery": true},
		},
		sdkClient: &AzureClient{
			Credential:      credential,
			FeaturesClient:  featuresClient,
			GraphClient:     graphClient,
			VolumesClient:   volumesClient,
			SnapshotsClient: snapshotsClient,
			ResourceClient:  resourceClient,
			resources:       resources,
		},
	}
}

func fakePoolPath(resourceGroup, netappAccount, cPool string) string {
	return fmt.Sprintf("/subscriptions/%s/resourceGroups/%s/providers/Microsoft.NetApp/netAppAccounts/%s"+
		"/capacityPools/%s", fakeARMSubscription, resourceGroup, netappAccount, cPool)
}

func fakeVolumePath(cPool, volume string) string {
	return fakePoolPath("RG1", "NA1", cPool) + "/volumes/" + volume
}

func fakeSnapshotPath(volume, snapshot string) string {
	return fakeVolumePath("CP1", volume) + "/snapshots/" + snapshot
}

// keepOnlyCapacityPool trims the client's discovered capacity pools to the one named.
func keepOnlyCapacityPool(client *Client, cPoolFullName string) {
	cPool := client.capacityPool(cPoolFullName)
	client.sdkClient.resources.m.Lock()
	defer client.sdkClient.resources.m.Unlock()
	client.sdkClient.resources.capacityPoolMap = collection.NewImmutableMap(
		map[string]*CapacityPool{cPoolFullName: cPool})
}

// isolateVolumePollerCache gives the test an empty VolumePollerCache and restores the package cache afterwards.
func isolateVolumePollerCache(t *testing.T) {
	t.Helper()
	prev := VolumePollerCache
	t.Cleanup(func() { VolumePollerCache = prev })
	VolumePollerCache = AzurePollerResponseCache{pollerResponseMap: make(map[PollerKey]PollerResponse)}
}

// fakeANFVolume returns a fully populated SDK volume in RG1/NA1/<cPool>.
func fakeANFVolume(cPool, name, creationToken string) *netapp.Volume {
	return &netapp.Volume{
		ID:       new(fakeVolumePath(cPool, name)),
		Name:     new("NA1/" + cPool + "/" + name),
		Type:     new("Microsoft.NetApp/netAppAccounts/capacityPools/volumes"),
		Location: new(fakeARMLocation),
		Tags:     map[string]*string{"custom": new("keep-me")},
		Zones:    []*string{new("2")},
		Properties: &netapp.VolumeProperties{
			CreationToken:                     new(creationToken),
			SubnetID:                          new(fakeSubnetID),
			UsageThreshold:                    new(int64(107374182400)),
			FileSystemID:                      new("fs-uuid-" + name),
			ProvisioningState:                 new(StateAvailable),
			ProtocolTypes:                     []*string{new("NFSv4.1")},
			ServiceLevel:                      new(netapp.ServiceLevelPremium),
			KerberosEnabled:                   new(false),
			UnixPermissions:                   new("0755"),
			NetworkFeatures:                   new(netapp.NetworkFeaturesStandard),
			ThroughputMibps:                   new(float32(64)),
			BaremetalTenantID:                 new("tenant-1"),
			SnapshotDirectoryVisible:          new(true),
			KeyVaultPrivateEndpointResourceID: new("kv-endpoint-1"),
			ExportPolicy: &netapp.VolumePropertiesExportPolicy{
				Rules: []*netapp.ExportPolicyRule{{
					RuleIndex: new(int32(1)), AllowedClients: new("10.0.0.0/24"), Nfsv41: new(true),
					UnixReadWrite: new(true),
				}},
			},
			MountTargets: []*netapp.MountTargetProperties{{
				MountTargetID: new("mt-1"), FileSystemID: new("fs-uuid-" + name), IPAddress: new("10.0.0.4"),
				SmbServerFqdn: new("smb.example.test"),
			}},
		},
	}
}

// fakeANFSnapshot returns a fully populated SDK snapshot of RG1/NA1/CP1/<volume>.
func fakeANFSnapshot(volume, name string, created time.Time) *netapp.Snapshot {
	return &netapp.Snapshot{
		ID:       new(fakeSnapshotPath(volume, name)),
		Name:     new("NA1/CP1/" + volume + "/" + name),
		Type:     new("Microsoft.NetApp/netAppAccounts/capacityPools/volumes/snapshots"),
		Location: new(fakeARMLocation),
		Properties: &netapp.SnapshotProperties{
			Created:           new(created),
			ProvisioningState: new(StateAvailable),
			SnapshotID:        new("snap-uuid-" + name),
		},
	}
}

// fakeFileSystem returns the FileSystem the driver would hold for RG1/NA1/CP1/<name>.
func fakeFileSystem(name, creationToken string) *FileSystem {
	return &FileSystem{
		ID:            fakeVolumePath("CP1", name),
		ResourceGroup: "RG1",
		NetAppAccount: "NA1",
		CapacityPool:  "CP1",
		Name:          name,
		FullName:      "RG1/NA1/CP1/" + name,
		Location:      fakeARMLocation,
		CreationToken: creationToken,
	}
}

// fakePollerResponse is a PollerResponse that returns a fixed error and counts its calls.
type fakePollerResponse struct {
	err   error
	calls int
}

func (f *fakePollerResponse) Result(context.Context) error {
	f.calls++
	return f.err
}
