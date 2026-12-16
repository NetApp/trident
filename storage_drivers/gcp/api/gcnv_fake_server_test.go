// Copyright 2026 NetApp, Inc. All Rights Reserved.

package api

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path"
	"slices"
	"sync"
	"testing"

	compute "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	netapp "cloud.google.com/go/netapp/apiv1"
	"cloud.google.com/go/netapp/apiv1/netapppb"
	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/testing/protocmp"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/netapp/trident/storage"
	tridenterrors "github.com/netapp/trident/utils/errors"
)

const (
	fakeOperationName        = "projects/" + ProjectNumber + "/locations/" + Location + "/operations/op-1"
	testNetworkFullName      = "projects/" + ProjectNumber + "/global/networks/" + NetworkName
	testCapacityPoolFullName = "projects/" + ProjectNumber + "/locations/" + Location + "/storagePools/CP1"
	testHostGroupBase        = "projects/" + ProjectNumber + "/locations/" + Location + "/hostGroups/"
	testZonesPath            = "/compute/v1/projects/" + ProjectNumber + "/regions/" + Location + "/zones"
)

// gcnvCall is one RPC received by fakeNetAppServer.
type gcnvCall struct {
	method string
	req    proto.Message
}

// fakeNetAppServer is an in-process GCNV NetApp gRPC server. Each RPC the tests drive is a func field; an RPC whose
// field is nil returns codes.Unimplemented, so a call the test did not expect fails it. Every call is recorded in
// order, so tests can pin which RPCs ran and with which request.
type fakeNetAppServer struct {
	netapppb.UnimplementedNetAppServer

	mu       sync.Mutex
	received []gcnvCall

	getVolume        func(*netapppb.GetVolumeRequest) (*netapppb.Volume, error)
	listVolumes      func(*netapppb.ListVolumesRequest) (*netapppb.ListVolumesResponse, error)
	createVolume     func(*netapppb.CreateVolumeRequest) (*longrunningpb.Operation, error)
	updateVolume     func(*netapppb.UpdateVolumeRequest) (*longrunningpb.Operation, error)
	deleteVolume     func(*netapppb.DeleteVolumeRequest) (*longrunningpb.Operation, error)
	revertVolume     func(*netapppb.RevertVolumeRequest) (*longrunningpb.Operation, error)
	listSnapshots    func(*netapppb.ListSnapshotsRequest) (*netapppb.ListSnapshotsResponse, error)
	getSnapshot      func(*netapppb.GetSnapshotRequest) (*netapppb.Snapshot, error)
	createSnapshot   func(*netapppb.CreateSnapshotRequest) (*longrunningpb.Operation, error)
	deleteSnapshot   func(*netapppb.DeleteSnapshotRequest) (*longrunningpb.Operation, error)
	listHostGroups   func(*netapppb.ListHostGroupsRequest) (*netapppb.ListHostGroupsResponse, error)
	getHostGroup     func(*netapppb.GetHostGroupRequest) (*netapppb.HostGroup, error)
	createHostGroup  func(*netapppb.CreateHostGroupRequest) (*longrunningpb.Operation, error)
	updateHostGroup  func(*netapppb.UpdateHostGroupRequest) (*longrunningpb.Operation, error)
	deleteHostGroup  func(*netapppb.DeleteHostGroupRequest) (*longrunningpb.Operation, error)
	listStoragePools func(*netapppb.ListStoragePoolsRequest) (*netapppb.ListStoragePoolsResponse, error)
}

func serveFake[Req, Resp any](handler func(Req) (Resp, error), req Req) (Resp, error) {
	if handler == nil {
		var zero Resp
		return zero, status.Error(codes.Unimplemented, "unexpected GCNV call")
	}
	return handler(req)
}

func (f *fakeNetAppServer) record(
	ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler,
) (any, error) {
	msg, ok := req.(proto.Message)
	if !ok {
		return nil, status.Errorf(codes.Internal, "request %T is not a proto message", req)
	}
	f.mu.Lock()
	f.received = append(f.received, gcnvCall{method: path.Base(info.FullMethod), req: msg})
	f.mu.Unlock()
	return handler(ctx, req)
}

// methods returns the names of the RPCs received so far, in order.
func (f *fakeNetAppServer) methods() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	names := make([]string, 0, len(f.received))
	for _, call := range f.received {
		names = append(names, call.method)
	}
	return names
}

// requests returns the requests received so far for one RPC, in order.
func (f *fakeNetAppServer) requests(method string) []proto.Message {
	f.mu.Lock()
	defer f.mu.Unlock()
	var reqs []proto.Message
	for _, call := range f.received {
		if call.method == method {
			reqs = append(reqs, call.req)
		}
	}
	return slices.Clip(reqs)
}

func (f *fakeNetAppServer) GetVolume(_ context.Context, r *netapppb.GetVolumeRequest) (*netapppb.Volume, error) {
	return serveFake(f.getVolume, r)
}

func (f *fakeNetAppServer) ListVolumes(
	_ context.Context, r *netapppb.ListVolumesRequest,
) (*netapppb.ListVolumesResponse, error) {
	return serveFake(f.listVolumes, r)
}

func (f *fakeNetAppServer) CreateVolume(
	_ context.Context, r *netapppb.CreateVolumeRequest,
) (*longrunningpb.Operation, error) {
	return serveFake(f.createVolume, r)
}

func (f *fakeNetAppServer) UpdateVolume(
	_ context.Context, r *netapppb.UpdateVolumeRequest,
) (*longrunningpb.Operation, error) {
	return serveFake(f.updateVolume, r)
}

func (f *fakeNetAppServer) DeleteVolume(
	_ context.Context, r *netapppb.DeleteVolumeRequest,
) (*longrunningpb.Operation, error) {
	return serveFake(f.deleteVolume, r)
}

func (f *fakeNetAppServer) RevertVolume(
	_ context.Context, r *netapppb.RevertVolumeRequest,
) (*longrunningpb.Operation, error) {
	return serveFake(f.revertVolume, r)
}

func (f *fakeNetAppServer) ListSnapshots(
	_ context.Context, r *netapppb.ListSnapshotsRequest,
) (*netapppb.ListSnapshotsResponse, error) {
	return serveFake(f.listSnapshots, r)
}

func (f *fakeNetAppServer) GetSnapshot(_ context.Context, r *netapppb.GetSnapshotRequest) (*netapppb.Snapshot, error) {
	return serveFake(f.getSnapshot, r)
}

func (f *fakeNetAppServer) CreateSnapshot(
	_ context.Context, r *netapppb.CreateSnapshotRequest,
) (*longrunningpb.Operation, error) {
	return serveFake(f.createSnapshot, r)
}

func (f *fakeNetAppServer) DeleteSnapshot(
	_ context.Context, r *netapppb.DeleteSnapshotRequest,
) (*longrunningpb.Operation, error) {
	return serveFake(f.deleteSnapshot, r)
}

func (f *fakeNetAppServer) ListHostGroups(
	_ context.Context, r *netapppb.ListHostGroupsRequest,
) (*netapppb.ListHostGroupsResponse, error) {
	return serveFake(f.listHostGroups, r)
}

func (f *fakeNetAppServer) GetHostGroup(
	_ context.Context, r *netapppb.GetHostGroupRequest,
) (*netapppb.HostGroup, error) {
	return serveFake(f.getHostGroup, r)
}

func (f *fakeNetAppServer) CreateHostGroup(
	_ context.Context, r *netapppb.CreateHostGroupRequest,
) (*longrunningpb.Operation, error) {
	return serveFake(f.createHostGroup, r)
}

func (f *fakeNetAppServer) UpdateHostGroup(
	_ context.Context, r *netapppb.UpdateHostGroupRequest,
) (*longrunningpb.Operation, error) {
	return serveFake(f.updateHostGroup, r)
}

func (f *fakeNetAppServer) DeleteHostGroup(
	_ context.Context, r *netapppb.DeleteHostGroupRequest,
) (*longrunningpb.Operation, error) {
	return serveFake(f.deleteHostGroup, r)
}

func (f *fakeNetAppServer) ListStoragePools(
	_ context.Context, r *netapppb.ListStoragePoolsRequest,
) (*netapppb.ListStoragePoolsResponse, error) {
	return serveFake(f.listStoragePools, r)
}

// newFakeGCNVClient returns the getFakeSDK client wired to a real GCNV SDK client that talks to fake over an
// in-memory connection. The server and the SDK client are stopped when the test ends.
func newFakeGCNVClient(t *testing.T, fake *fakeNetAppServer) *Client {
	t.Helper()

	lis := bufconn.Listen(1 << 20)
	srv := grpc.NewServer(grpc.UnaryInterceptor(fake.record))
	netapppb.RegisterNetAppServer(srv, fake)
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(lis) }()
	t.Cleanup(func() {
		srv.Stop()
		// Serve returns grpc.ErrServerStopped when Stop runs before Serve starts, which a test that makes no RPC
		// can hit.
		if err := <-serveErr; !errors.Is(err, grpc.ErrServerStopped) {
			assert.NoError(t, err, "the fake GCNV server must stop cleanly")
		}
	})

	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err, "the in-memory gRPC connection must be created")

	gcnvClient, err := netapp.NewClient(ctx, option.WithGRPCConn(conn))
	if !assert.NoError(t, err, "the GCNV SDK client must accept the in-memory connection") {
		assert.NoError(t, conn.Close(), "the in-memory gRPC connection must close cleanly")
		t.FailNow()
	}
	t.Cleanup(func() { assert.NoError(t, gcnvClient.Close(), "the GCNV SDK client must close cleanly") })

	client := getFakeSDK()
	client.sdkClient.gcnv = gcnvClient
	return client
}

// fakeComputeEndpoint is a placeholder host under the reserved .invalid domain. handlerTransport answers every request,
// so the host is never resolved or dialed.
const fakeComputeEndpoint = "https://fake-compute.invalid"

// newFakeComputeClient returns a compute zones REST client that sends every request to handler. The requests are
// served in-process, so no socket is opened.
func newFakeComputeClient(t *testing.T, handler http.HandlerFunc) *compute.RegionZonesClient {
	t.Helper()

	httpClient := &http.Client{Transport: handlerTransport{handler: handler}}
	client, err := compute.NewRegionZonesRESTClient(ctx,
		option.WithEndpoint(fakeComputeEndpoint), option.WithHTTPClient(httpClient))
	require.NoError(t, err, "the compute zones client must accept the fake endpoint")
	t.Cleanup(func() { assert.NoError(t, client.Close(), "the compute zones client must close cleanly") })

	return client
}

// handlerTransport is an http.RoundTripper that answers each request by calling handler in-process.
type handlerTransport struct {
	handler http.HandlerFunc
}

func (h handlerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	h.handler(rec, req)
	resp := rec.Result()
	resp.Request = req
	return resp, nil
}

// fakeZones serves compute zone list pages, keyed by page token, and records the path and page token of every
// request and any page it could not write. A token with no page gets an empty body, which the client fails to decode.
type fakeZones struct {
	pages map[string]string

	mu        sync.Mutex
	received  []string
	writeErrs []error
}

func (f *fakeZones) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	token := r.URL.Query().Get("pageToken")
	f.mu.Lock()
	f.received = append(f.received, r.URL.Path+"?pageToken="+token)
	f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	if _, err := io.WriteString(w, f.pages[token]); err != nil {
		f.mu.Lock()
		f.writeErrs = append(f.writeErrs, err)
		f.mu.Unlock()
	}
}

// requests returns the path and page token of every request received, in order, and fails t if a page could not be
// written.
func (f *fakeZones) requests(t *testing.T) []string {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	assert.Empty(t, f.writeErrs, "every zones page must be written")
	return slices.Clone(f.received)
}

// storagePoolPage keys one ListStoragePools response by the parent and page token it answers.
type storagePoolPage struct {
	parent, token string
}

// listStoragePoolsFrom returns a ListStoragePools handler that serves pages and answers any other request with no
// pools.
func listStoragePoolsFrom(
	pages map[storagePoolPage]*netapppb.ListStoragePoolsResponse,
) func(*netapppb.ListStoragePoolsRequest) (*netapppb.ListStoragePoolsResponse, error) {
	return func(req *netapppb.ListStoragePoolsRequest) (*netapppb.ListStoragePoolsResponse, error) {
		if page, ok := pages[storagePoolPage{req.GetParent(), req.GetPageToken()}]; ok {
			return page, nil
		}
		return &netapppb.ListStoragePoolsResponse{}, nil
	}
}

// storagePoolsIn returns a single-page ListStoragePools handler that serves pools to the parent for location.
func storagePoolsIn(
	location string, pools ...*netapppb.StoragePool,
) func(*netapppb.ListStoragePoolsRequest) (*netapppb.ListStoragePoolsResponse, error) {
	return listStoragePoolsFrom(map[storagePoolPage]*netapppb.ListStoragePoolsResponse{
		{parent: testBaseID(location)}: {StoragePools: pools},
	})
}

// listStoragePoolsRequest returns the ListStoragePools request discovery sends for one page of location.
func listStoragePoolsRequest(location, token string) *netapppb.ListStoragePoolsRequest {
	return &netapppb.ListStoragePoolsRequest{Parent: testBaseID(location), PageSize: PaginationLimit, PageToken: token}
}

// testGCNVStoragePool returns a READY storage pool in location on the test network.
func testGCNVStoragePool(location, name string, level netapppb.ServiceLevel) *netapppb.StoragePool {
	return &netapppb.StoragePool{
		Name:         testBaseID(location) + "/storagePools/" + name,
		ServiceLevel: level,
		State:        netapppb.StoragePool_READY,
		Network:      testNetworkFullName,
	}
}

// testDiscoveredPool returns the capacity pool discovery builds from testGCNVStoragePool.
func testDiscoveredPool(location, name, level string) *CapacityPool {
	return &CapacityPool{
		Name:            name,
		FullName:        testBaseID(location) + "/storagePools/" + name,
		Location:        location,
		ServiceLevel:    level,
		State:           StoragePoolStateReady,
		NetworkName:     NetworkName,
		NetworkFullName: testNetworkFullName,
		PoolType:        netapppb.StoragePoolType_STORAGE_POOL_TYPE_UNSPECIFIED.String(),
		Mode:            netapppb.Mode_MODE_UNSPECIFIED.String(),
	}
}

// cachedPoolNames returns the full names of the capacity pools in the sdk cache, sorted.
func cachedPoolNames(sdk *Client) []string {
	var names []string
	sdk.sdkClient.resources.GetCapacityPools().Range(func(fullName string, _ *CapacityPool) bool {
		names = append(names, fullName)
		return true
	})
	slices.Sort(names)
	return names
}

// doneOperation returns a finished long-running operation carrying resp, so poller.Wait returns it without polling.
func doneOperation(t *testing.T, resp proto.Message) *longrunningpb.Operation {
	t.Helper()
	packed, err := anypb.New(resp)
	require.NoError(t, err, "the operation response must pack into an Any")
	return &longrunningpb.Operation{
		Name:   fakeOperationName,
		Done:   true,
		Result: &longrunningpb.Operation_Response{Response: packed},
	}
}

// doneEmptyOperation returns a finished long-running operation for an RPC whose result is empty, such as a delete.
func doneEmptyOperation(t *testing.T) *longrunningpb.Operation {
	t.Helper()
	return doneOperation(t, &emptypb.Empty{})
}

// failedOperation returns a finished long-running operation that failed with code.
func failedOperation(code codes.Code, msg string) *longrunningpb.Operation {
	return &longrunningpb.Operation{
		Name:   fakeOperationName,
		Done:   true,
		Result: &longrunningpb.Operation_Error{Error: status.New(code, msg).Proto()},
	}
}

// assertProtoEqual asserts that got is the same proto message as want.
func assertProtoEqual(t *testing.T, want, got proto.Message, msg string) {
	t.Helper()
	assert.Empty(t, cmp.Diff(want, got, protocmp.Transform()), msg)
}

// requestsOf returns every request received for method, in order.
func requestsOf[T proto.Message](t *testing.T, fake *fakeNetAppServer, method string) []T {
	t.Helper()
	var typed []T
	for _, req := range fake.requests(method) {
		r, ok := req.(T)
		require.True(t, ok, "the %s request must have type %T, got %T", method, r, req)
		typed = append(typed, r)
	}
	return typed
}

// onlyRequest returns the single request received for method, failing the test if there was not exactly one.
func onlyRequest[T proto.Message](t *testing.T, fake *fakeNetAppServer, method string) T {
	t.Helper()
	reqs := requestsOf[T](t, fake, method)
	require.Len(t, reqs, 1, "exactly one %s request must be sent", method)
	return reqs[0]
}

// isGRPCCode returns an assertion that err carries the gRPC status code.
func isGRPCCode(code codes.Code) assert.ErrorAssertionFunc {
	return func(t assert.TestingT, err error, msgAndArgs ...any) bool {
		return assert.Equal(t, code, status.Code(err), msgAndArgs...)
	}
}

// isNotFound asserts that err is a Trident not-found error.
func isNotFound(t assert.TestingT, err error, msgAndArgs ...any) bool {
	return assert.True(t, tridenterrors.IsNotFoundError(err), msgAndArgs...)
}

// testBaseID returns the GCNV parent resource name for location in the test project.
func testBaseID(location string) string {
	return "projects/" + ProjectNumber + "/locations/" + location
}

// getVolumesFrom returns a GetVolume handler that serves vols by full name and reports any other name as not found.
func getVolumesFrom(vols ...*netapppb.Volume) func(*netapppb.GetVolumeRequest) (*netapppb.Volume, error) {
	byName := make(map[string]*netapppb.Volume, len(vols))
	for _, vol := range vols {
		byName[vol.GetName()] = vol
	}
	return func(req *netapppb.GetVolumeRequest) (*netapppb.Volume, error) {
		if vol, ok := byName[req.GetName()]; ok {
			return vol, nil
		}
		return nil, status.Errorf(codes.NotFound, "volume %s not found", req.GetName())
	}
}

// useFlexLocations registers a Flex storage pool and one Flex capacity pool in each location, so lookups that fan
// out over Flex zones query every location.
func useFlexLocations(sdk *Client, locations ...string) {
	sPool := storage.NewStoragePool(nil, "flex-pool")
	sPool.InternalAttributes()[serviceLevel] = ServiceLevelFlex
	sdk.sdkClient.resources.SetStoragePools(map[string]storage.Pool{sPool.Name(): sPool})

	cPools := make(map[string]*CapacityPool, len(locations))
	for _, location := range locations {
		fullName := testBaseID(location) + "/storagePools/flex-" + location
		cPools[fullName] = &CapacityPool{
			Name:         "flex-" + location,
			FullName:     fullName,
			Location:     location,
			ServiceLevel: ServiceLevelFlex,
			State:        StateReady,
		}
	}
	setCapacityPools(sdk, cPools)
}

// lookedUpVolumes returns the volume names sent in GetVolume requests, in order.
func lookedUpVolumes(t *testing.T, fake *fakeNetAppServer) []string {
	t.Helper()
	var names []string
	for _, req := range requestsOf[*netapppb.GetVolumeRequest](t, fake, "GetVolume") {
		names = append(names, req.GetName())
	}
	return names
}

// testGCNVVolumeAt returns testGCNVVolume(name) placed in location.
func testGCNVVolumeAt(location, name string) *netapppb.Volume {
	vol := testGCNVVolume(name)
	vol.Name = testBaseID(location) + "/volumes/" + name
	return vol
}

// testGCNVSnapshot returns a READY snapshot of volume in location.
func testGCNVSnapshot(location, volume, name string) *netapppb.Snapshot {
	return &netapppb.Snapshot{
		Name:  testBaseID(location) + "/volumes/" + volume + "/snapshots/" + name,
		State: netapppb.Snapshot_READY,
	}
}

// testGCNVHostGroup returns a READY Linux iSCSI host group in the test location holding hosts.
func testGCNVHostGroup(name string, hosts ...string) *netapppb.HostGroup {
	return &netapppb.HostGroup{
		Name:   testHostGroupBase + name,
		Type:   netapppb.HostGroup_ISCSI_INITIATOR,
		State:  netapppb.HostGroup_READY,
		Hosts:  hosts,
		OsType: netapppb.OsType_LINUX,
	}
}

// volumeNames returns the short names of vols, in order.
func volumeNames(vols []*Volume) []string {
	names := make([]string, 0, len(vols))
	for _, vol := range vols {
		names = append(names, vol.Name)
	}
	return names
}

// testGCNVVolume returns a READY NFSv3 volume in the test location, the shape GetVolume returns for a NAS volume.
func testGCNVVolume(name string) *netapppb.Volume {
	return &netapppb.Volume{
		Name:        FullVolumeName + name,
		ShareName:   name + "-share",
		StoragePool: testCapacityPoolFullName,
		Network:     testNetworkFullName,
		State:       netapppb.Volume_READY,
		CapacityGib: 100,
		Protocols:   []netapppb.Protocols{netapppb.Protocols_NFSV3},
	}
}

// testGCNVBlockVolume returns a READY iSCSI volume whose first block device is mapped to hostGroups.
func testGCNVBlockVolume(name string, hostGroups ...string) *netapppb.Volume {
	vol := testGCNVVolume(name)
	vol.ShareName = ""
	vol.Protocols = []netapppb.Protocols{netapppb.Protocols_ISCSI}
	vol.BlockDevices = []*netapppb.BlockDevice{{
		Name:       new(name + "-lun"),
		Identifier: name + "-serial",
		OsType:     netapppb.OsType_LINUX,
		HostGroups: hostGroups,
	}}
	return vol
}
