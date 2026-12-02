// Copyright 2026 NetApp, Inc. All Rights Reserved.

package crd

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/watch"
	clientfeatures "k8s.io/client-go/features"
	clientfeaturestesting "k8s.io/client-go/features/testing"
	k8stesting "k8s.io/client-go/testing"

	"github.com/netapp/trident/config"
	tridentv1 "github.com/netapp/trident/persistent_store/crd/apis/netapp/v1"
	tridentfake "github.com/netapp/trident/persistent_store/crd/client/clientset/versioned/fake"
	tridentv1client "github.com/netapp/trident/persistent_store/crd/client/clientset/versioned/typed/netapp/v1"
	"github.com/netapp/trident/pkg/convert"
	"github.com/netapp/trident/utils/models"
)

// testPublicationCR builds a TridentVolumePublication the way the controller persists it. When
// labeled is false the node-name label is removed, as on publications that predate the label.
func testPublicationCR(t *testing.T, namespace, volume, node string, labeled bool) *tridentv1.TridentVolumePublication {
	t.Helper()

	cr, err := tridentv1.NewTridentVolumePublication(&models.VolumePublication{
		Name:       models.GenerateVolumePublishName(volume, node),
		VolumeName: volume,
		NodeName:   node,
	})
	require.NoError(t, err)
	cr.Namespace = namespace
	if !labeled {
		delete(cr.Labels, config.TridentNodeNameLabel)
	}
	return cr
}

func TestClient_GetDesiredPublications(t *testing.T) {
	const (
		ns   = "trident"
		node = "node-a"
	)

	type publication struct {
		volume  string
		node    string
		labeled bool
	}

	tests := []struct {
		name            string
		queryNode       string // defaults to node
		publications    []publication
		wantVolumeNames []string
	}{
		{
			name:            "no publications",
			publications:    nil,
			wantVolumeNames: []string{},
		},
		{
			name:            "this node, labeled",
			publications:    []publication{{"vol1", node, true}},
			wantVolumeNames: []string{"vol1"},
		},
		{
			name:            "this node, unlabeled",
			publications:    []publication{{"vol1", node, false}},
			wantVolumeNames: []string{"vol1"},
		},
		{
			name:            "other node, labeled",
			publications:    []publication{{"vol1", "node-b", true}},
			wantVolumeNames: []string{},
		},
		{
			name:            "other node, unlabeled",
			publications:    []publication{{"vol1", "node-b", false}},
			wantVolumeNames: []string{},
		},
		{
			name: "mix of labeled and unlabeled across nodes",
			publications: []publication{
				{"vol1", node, true},
				{"vol2", node, false},
				{"vol3", "node-b", true},
				{"vol4", "node-b", false},
				{"vol5", node, false},
			},
			wantVolumeNames: []string{"vol1", "vol2", "vol5"},
		},
		{
			name: "same volume published to this node and another node",
			publications: []publication{
				{"vol1", node, false},
				{"vol1", "node-b", false},
			},
			wantVolumeNames: []string{"vol1"},
		},
		{
			name:      "node name that is a dotted suffix of another node name",
			queryNode: "b",
			publications: []publication{
				{"vol1", "b", false},
				{"vol2", "a.b", false},
			},
			wantVolumeNames: []string{"vol1"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			objects := make([]k8sruntime.Object, 0, len(tc.publications))
			for _, p := range tc.publications {
				objects = append(objects, testPublicationCR(t, ns, p.volume, p.node, p.labeled))
			}
			c := &Client{tridentClient: tridentfake.NewSimpleClientset(objects...), tridentNamespace: ns}

			queryNode := node
			if tc.queryNode != "" {
				queryNode = tc.queryNode
			}
			desired, err := c.GetDesiredPublications(context.Background(), queryNode)
			require.NoError(t, err)

			gotVolumeNames := make([]string, 0, len(desired))
			for volumeName, pub := range desired {
				assert.Equal(t, volumeName, pub.VolumeName)
				assert.Equal(t, queryNode, pub.NodeName)
				gotVolumeNames = append(gotVolumeNames, volumeName)
			}
			sort.Strings(gotVolumeNames)
			assert.Equal(t, tc.wantVolumeNames, gotVolumeNames)
		})
	}
}

func TestClient_GetDesiredPublications_ListError(t *testing.T) {
	const ns = "trident"

	tridentClient := tridentfake.NewSimpleClientset()
	tridentClient.PrependReactor("list", "tridentvolumepublications",
		func(k8stesting.Action) (bool, k8sruntime.Object, error) {
			return true, nil, fmt.Errorf("apiserver unavailable")
		})
	c := &Client{tridentClient: tridentClient, tridentNamespace: ns}

	desired, err := c.GetDesiredPublications(context.Background(), "node-a")

	assert.Error(t, err)
	assert.ErrorContains(t, err, "list volume publications")
	assert.ErrorContains(t, err, "apiserver unavailable")
	assert.Nil(t, desired)
}

// publicationList builds a list result holding the given publications and an optional continue token.
func publicationList(continueToken string, items ...*tridentv1.TridentVolumePublication) *tridentv1.TridentVolumePublicationList {
	return &tridentv1.TridentVolumePublicationList{
		ListMeta: metav1.ListMeta{Continue: continueToken},
		Items:    items,
	}
}

// publicationListReactor replaces the fake clientset's publication list. handle receives the 1-based call number and
// the field selector of each request and returns the list or error to serve.
func publicationListReactor(
	handle func(call int, fieldSelector string) (*tridentv1.TridentVolumePublicationList, error),
) k8stesting.ReactionFunc {
	calls := 0
	return func(action k8stesting.Action) (bool, k8sruntime.Object, error) {
		calls++
		fieldSelector := action.(k8stesting.ListAction).GetListRestrictions().Fields.String()
		list, err := handle(calls, fieldSelector)
		if err != nil {
			return true, nil, err
		}
		return true, list, nil
	}
}

func newPublicationListClient(t *testing.T, handle func(call int, fieldSelector string) (
	*tridentv1.TridentVolumePublicationList, error,
)) *Client {
	t.Helper()

	c, _ := newRecordingPublicationListClient(t, handle)
	return c
}

// The generated fake clientset drops ListOptions.Limit and ListOptions.Continue before its reactors run, so these
// wrappers record the options each publication List call is made with, then delegate to the fake.
type listOptionsRecorder struct {
	sent []metav1.ListOptions
}

type recordingClientset struct {
	*tridentfake.Clientset
	recorder *listOptionsRecorder
}

func (c recordingClientset) TridentV1() tridentv1client.TridentV1Interface {
	return recordingTridentV1{TridentV1Interface: c.Clientset.TridentV1(), recorder: c.recorder}
}

type recordingTridentV1 struct {
	tridentv1client.TridentV1Interface
	recorder *listOptionsRecorder
}

func (c recordingTridentV1) TridentVolumePublications(namespace string) tridentv1client.TridentVolumePublicationInterface {
	return recordingPublications{
		TridentVolumePublicationInterface: c.TridentV1Interface.TridentVolumePublications(namespace),
		recorder:                          c.recorder,
	}
}

type recordingPublications struct {
	tridentv1client.TridentVolumePublicationInterface
	recorder *listOptionsRecorder
}

func (p recordingPublications) List(
	ctx context.Context, opts metav1.ListOptions,
) (*tridentv1.TridentVolumePublicationList, error) {
	p.recorder.sent = append(p.recorder.sent, opts)
	return p.TridentVolumePublicationInterface.List(ctx, opts)
}

// newRecordingPublicationListClient is newPublicationListClient that also returns every ListOptions the client
// sent, in order, so tests can assert on the page limit and continue tokens of the outgoing requests.
func newRecordingPublicationListClient(t *testing.T, handle func(call int, fieldSelector string) (
	*tridentv1.TridentVolumePublicationList, error,
)) (*Client, *listOptionsRecorder) {
	t.Helper()

	fake := tridentfake.NewSimpleClientset()
	fake.PrependReactor("list", "tridentvolumepublications", publicationListReactor(handle))
	recorder := &listOptionsRecorder{}
	return &Client{
		tridentClient:    recordingClientset{Clientset: fake, recorder: recorder},
		tridentNamespace: "trident",
	}, recorder
}

// listContinueTokens returns the Continue token of each recorded list request.
func listContinueTokens(sent []metav1.ListOptions) []string {
	tokens := make([]string, 0, len(sent))
	for _, opts := range sent {
		tokens = append(tokens, opts.Continue)
	}
	return tokens
}

// requireListLimit asserts that every recorded list request asked for pages of publicationListPageSize.
func requireListLimit(t *testing.T, sent []metav1.ListOptions) {
	t.Helper()

	require.NotEmpty(t, sent)
	for i, opts := range sent {
		require.Equal(t, publicationListPageSize, opts.Limit, "list request %d has the wrong page limit", i+1)
	}
}

// setPublicationListRetryInterval overrides the initial wait between publication list attempts for one test.
func setPublicationListRetryInterval(t *testing.T, interval time.Duration) {
	t.Helper()

	origInterval := publicationListRetryInterval
	publicationListRetryInterval = interval
	t.Cleanup(func() { publicationListRetryInterval = origInterval })
}

func volumeNames(desired map[string]*models.VolumePublicationExternal) []string {
	names := make([]string, 0, len(desired))
	for name := range desired {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func TestClient_GetDesiredPublications_SelectorStrategy(t *testing.T) {
	const node = "node-a"

	var selectors []string
	c, sent := newRecordingPublicationListClient(t, func(_ int, fieldSelector string) (*tridentv1.TridentVolumePublicationList, error) {
		selectors = append(selectors, fieldSelector)
		// The API server returns only matching publications; the stray entry proves the client re-checks the node.
		return publicationList("",
			testPublicationCR(t, "trident", "vol1", node, false),
			testPublicationCR(t, "trident", "vol2", "node-b", false),
		), nil
	})

	desired, err := c.GetDesiredPublications(context.Background(), node)
	require.NoError(t, err)
	assert.Equal(t, []string{"vol1"}, volumeNames(desired))
	assert.Equal(t, []string{"nodeID=node-a"}, selectors)
	assert.Equal(t, publicationListSelector, c.publicationListStrategy.Load())
	requireListLimit(t, sent.sent)

	_, err = c.GetDesiredPublications(context.Background(), node)
	require.NoError(t, err)
	assert.Equal(t, []string{"nodeID=node-a", "nodeID=node-a"}, selectors)
}

func TestClient_GetDesiredPublications_UnsupportedSelectorFallsBackToPaging(t *testing.T) {
	const node = "node-a"

	var selectors []string
	c := newPublicationListClient(t, func(_ int, fieldSelector string) (*tridentv1.TridentVolumePublicationList, error) {
		selectors = append(selectors, fieldSelector)
		if fieldSelector != "" {
			return nil, apierrors.NewBadRequest("field label not supported: nodeID")
		}
		return publicationList("",
			testPublicationCR(t, "trident", "vol1", node, false),
			testPublicationCR(t, "trident", "vol2", "node-b", true),
		), nil
	})

	desired, err := c.GetDesiredPublications(context.Background(), node)
	require.NoError(t, err)
	assert.Equal(t, []string{"vol1"}, volumeNames(desired))
	assert.Equal(t, []string{"nodeID=node-a", ""}, selectors)
	assert.Equal(t, publicationListPaged, c.publicationListStrategy.Load())

	// The strategy is fixed: later calls do not retry the selector.
	desired, err = c.GetDesiredPublications(context.Background(), node)
	require.NoError(t, err)
	assert.Equal(t, []string{"vol1"}, volumeNames(desired))
	assert.Equal(t, []string{"nodeID=node-a", "", ""}, selectors)
}

func TestClient_GetDesiredPublications_OtherErrorsKeepStrategy(t *testing.T) {
	tests := []struct {
		name string
		err  error
	}{
		{name: "internal error", err: apierrors.NewInternalError(fmt.Errorf("etcd unavailable"))},
		{name: "forbidden", err: apierrors.NewForbidden(tridentv1.Resource("tridentvolumepublications"), "", fmt.Errorf("no"))},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := newPublicationListClient(t, func(int, string) (*tridentv1.TridentVolumePublicationList, error) {
				return nil, tc.err
			})

			desired, err := c.GetDesiredPublications(context.Background(), "node-a")

			require.Error(t, err)
			assert.ErrorContains(t, err, "list volume publications")
			assert.Nil(t, desired)
			assert.Equal(t, publicationListUnresolved, c.publicationListStrategy.Load())
		})
	}
}

func TestClient_GetDesiredPublications_PagedListFollowsContinueTokens(t *testing.T) {
	const node = "node-a"

	c, sent := newRecordingPublicationListClient(t, func(call int, _ string) (*tridentv1.TridentVolumePublicationList, error) {
		switch call {
		case 1:
			return publicationList("page-2",
				testPublicationCR(t, "trident", "vol1", node, false),
				testPublicationCR(t, "trident", "vol2", "node-b", false),
			), nil
		case 2:
			return publicationList("page-3",
				testPublicationCR(t, "trident", "vol3", "node-b", true),
			), nil
		default:
			return publicationList("",
				testPublicationCR(t, "trident", "vol4", node, true),
			), nil
		}
	})
	c.publicationListStrategy.Store(publicationListPaged)

	desired, err := c.GetDesiredPublications(context.Background(), node)

	require.NoError(t, err)
	assert.Equal(t, []string{"vol1", "vol4"}, volumeNames(desired))
	// Each request resumes from the previous page's token, and every request is size-limited.
	assert.Equal(t, []string{"", "page-2", "page-3"}, listContinueTokens(sent.sent))
	requireListLimit(t, sent.sent)
}

func TestClient_GetDesiredPublications_TransientErrorRetried(t *testing.T) {
	setPublicationListRetryInterval(t, time.Millisecond)

	calls := 0
	c := newPublicationListClient(t, func(call int, _ string) (*tridentv1.TridentVolumePublicationList, error) {
		calls = call
		if call == 1 {
			return nil, apierrors.NewTooManyRequests("storage is (re)initializing", 1)
		}
		return publicationList("", testPublicationCR(t, "trident", "vol1", "node-a", false)), nil
	})

	desired, err := c.GetDesiredPublications(context.Background(), "node-a")

	require.NoError(t, err)
	assert.Equal(t, []string{"vol1"}, volumeNames(desired))
	assert.Equal(t, 2, calls)
	assert.Equal(t, publicationListSelector, c.publicationListStrategy.Load())
}

func TestClient_GetDesiredPublications_TransientErrorGivesUp(t *testing.T) {
	setPublicationListRetryInterval(t, time.Millisecond)

	calls := 0
	c := newPublicationListClient(t, func(call int, _ string) (*tridentv1.TridentVolumePublicationList, error) {
		calls = call
		return nil, apierrors.NewTooManyRequests("storage is (re)initializing", 1)
	})

	desired, err := c.GetDesiredPublications(context.Background(), "node-a")

	require.Error(t, err)
	assert.True(t, apierrors.IsTooManyRequests(err))
	assert.Nil(t, desired)
	assert.Equal(t, maxPublicationListAttempts, calls)
	assert.Equal(t, publicationListUnresolved, c.publicationListStrategy.Load())
}

func TestClient_GetDesiredPublications_ExpiredContinueTokenRestartsList(t *testing.T) {
	setPublicationListRetryInterval(t, time.Millisecond)

	const node = "node-a"

	c, sent := newRecordingPublicationListClient(t, func(call int, _ string) (*tridentv1.TridentVolumePublicationList, error) {
		switch call {
		case 1:
			return publicationList("page-2", testPublicationCR(t, "trident", "vol1", node, false)), nil
		case 2:
			return nil, apierrors.NewResourceExpired("continue token expired")
		case 3:
			return publicationList("page-2", testPublicationCR(t, "trident", "vol1", node, false)), nil
		default:
			return publicationList("", testPublicationCR(t, "trident", "vol2", node, false)), nil
		}
	})
	c.publicationListStrategy.Store(publicationListPaged)

	desired, err := c.GetDesiredPublications(context.Background(), node)

	require.NoError(t, err)
	// The restarted list does not keep entries from the abandoned one.
	assert.Equal(t, []string{"vol1", "vol2"}, volumeNames(desired))
	// The restart begins a fresh list: the expired token is not reused.
	assert.Equal(t, []string{"", "page-2", "", "page-2"}, listContinueTokens(sent.sent))
	requireListLimit(t, sent.sent)
}

func TestClient_GetDesiredPublications_ContextCanceledDuringRetry(t *testing.T) {
	setPublicationListRetryInterval(t, time.Hour)

	ctx, cancel := context.WithCancel(context.Background())
	c := newPublicationListClient(t, func(int, string) (*tridentv1.TridentVolumePublicationList, error) {
		cancel()
		return nil, apierrors.NewTooManyRequests("storage is (re)initializing", 1)
	})

	desired, err := c.GetDesiredPublications(ctx, "node-a")

	require.Error(t, err)
	assert.ErrorIs(t, err, context.Canceled)
	assert.Nil(t, desired)
}

func TestClient_GetDesiredPublications_AnyBadRequestOnSelectorFallsBackToPaging(t *testing.T) {
	const node = "node-a"

	c := newPublicationListClient(t, func(_ int, fieldSelector string) (*tridentv1.TridentVolumePublicationList, error) {
		if fieldSelector != "" {
			return nil, apierrors.NewBadRequest("some other wording")
		}
		return publicationList("", testPublicationCR(t, "trident", "vol1", node, false)), nil
	})

	desired, err := c.GetDesiredPublications(context.Background(), node)

	require.NoError(t, err)
	assert.Equal(t, []string{"vol1"}, volumeNames(desired))
	assert.Equal(t, publicationListPaged, c.publicationListStrategy.Load())
}

func TestClient_GetDesiredPublications_BadRequestOnPagedListIsReturned(t *testing.T) {
	c := newPublicationListClient(t, func(int, string) (*tridentv1.TridentVolumePublicationList, error) {
		return nil, apierrors.NewBadRequest("invalid continue token")
	})

	desired, err := c.GetDesiredPublications(context.Background(), "node-a")

	require.Error(t, err)
	assert.True(t, apierrors.IsBadRequest(err))
	assert.Nil(t, desired)
}

// errContains returns an ErrorAssertionFunc that requires the error to contain fragment.
func errContains(fragment string) assert.ErrorAssertionFunc {
	return func(t assert.TestingT, err error, msgAndArgs ...any) bool {
		return assert.ErrorContains(t, err, fragment, msgAndArgs...)
	}
}

// serveWatchFromTracker makes client serve watches on resource straight from its object tracker and
// returns a channel that is closed once the first such watch is registered. Writes issued after the
// channel closes are guaranteed to reach the informer's watch.
func serveWatchFromTracker(client *tridentfake.Clientset, resource string) <-chan struct{} {
	started := make(chan struct{})
	var once sync.Once
	client.PrependWatchReactor(resource, func(action k8stesting.Action) (bool, watch.Interface, error) {
		w, err := client.Tracker().Watch(action.GetResource(), action.GetNamespace())
		once.Do(func() { close(started) })
		return true, w, err
	})
	return started
}

// TestNewClient pins that NewClient records the kubeconfig path and defers building the clientset.
func TestNewClient(t *testing.T) {
	c := NewClient("/path/to/kubeconfig")

	require.NotNil(t, c, "NewClient must return a client")
	assert.Equal(t, "/path/to/kubeconfig", c.kubeConfigPath, "the kubeconfig path must be kept for later use")
	assert.Nil(t, c.tridentClient, "the Trident clientset must not be built until first use")
}

// newUnbuildableClient returns a Client whose Kubernetes clients cannot be built: its kubeconfig does not exist and
// the in-cluster service environment is cleared, so client creation fails the same way in and out of a pod.
func newUnbuildableClient(t *testing.T) *Client {
	t.Helper()
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	t.Setenv("KUBERNETES_SERVICE_PORT", "")
	return NewClient(filepath.Join(t.TempDir(), "missing-kubeconfig"))
}

// TestClient_KubeClientCreationFails pins that every Client method returns the client-creation error and leaves the
// client unbuilt so the next call tries again.
func TestClient_KubeClientCreationFails(t *testing.T) {
	ctx := context.Background()

	tests := []struct {
		name string
		call func(t *testing.T, c *Client) error
	}{
		{
			name: "RegisterNode",
			call: func(t *testing.T, c *Client) error {
				info, err := c.RegisterNode(ctx, &models.Node{Name: "worker-1"}, time.Second)
				assert.Nil(t, info, "no registration info may be returned without a client")
				return err
			},
		},
		{
			name: "GetDesiredPublications",
			call: func(t *testing.T, c *Client) error {
				pubs, err := c.GetDesiredPublications(ctx, "worker-1")
				assert.Nil(t, pubs, "no publications may be returned without a client")
				return err
			},
		},
		{
			name: "GetNodeCleanupStatus",
			call: func(t *testing.T, c *Client) error {
				state, err := c.GetNodeCleanupStatus(ctx, "worker-1")
				assert.Empty(t, state, "no cleanup state may be returned without a client")
				return err
			},
		},
		{
			name: "MarkNodeCleanupComplete",
			call: func(t *testing.T, c *Client) error {
				return c.MarkNodeCleanupComplete(ctx, "worker-1")
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := newUnbuildableClient(t)

			assert.Error(t, tc.call(t, c), "a client that cannot be built must fail the call")
			assert.Nil(t, c.tridentClient, "a failed build must not leave a Trident clientset behind")
			assert.Empty(t, c.tridentNamespace, "a failed build must not record a namespace")
			assert.Error(t, tc.call(t, c), "the next call must try to build the client again and fail again")
		})
	}
}

// TestRandomOffsetUpTo pins that randomOffsetUpTo stays within [0, max), returns 0 for a
// non-positive max, and spreads its draws over the range when the range allows it.
func TestRandomOffsetUpTo(t *testing.T) {
	const draws = 100

	tests := []struct {
		name       string
		max        time.Duration
		wantVaried bool
	}{
		{name: "negative", max: -time.Second},
		{name: "zero", max: 0},
		{name: "one nanosecond", max: time.Nanosecond},
		{name: "one second", max: time.Second, wantVaried: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			seen := make(map[time.Duration]struct{}, draws)
			for i := 0; i < draws; i++ {
				offset := randomOffsetUpTo(tc.max)
				assert.GreaterOrEqual(t, offset, time.Duration(0), "the offset must never be negative")
				if tc.max > 0 {
					assert.Less(t, offset, tc.max, "the offset must stay below max")
				} else {
					assert.Equal(t, time.Duration(0), offset, "a non-positive max must yield no offset")
				}
				seen[offset] = struct{}{}
			}
			if tc.wantVaried {
				assert.Greater(t, len(seen), 1, "repeated draws over a wide range must not all return the same offset")
			} else {
				assert.Len(t, seen, 1, "a range with a single possible value must always return it")
			}
		})
	}
}

// TestRandomOffsetUpTo_RandFailure pins that randomOffsetUpTo falls back to no offset when crypto/rand fails,
// which keeps the backup poll interval at its minimum instead of failing registration.
func TestRandomOffsetUpTo_RandFailure(t *testing.T) {
	prev := rand.Reader
	t.Cleanup(func() { rand.Reader = prev })
	rand.Reader = failingRandReader{}

	assert.Equal(t, time.Duration(0), randomOffsetUpTo(time.Second), "a crypto/rand failure must yield no offset")

	origBase, origJitter := backupAckPollBase, backupAckPollJitter
	t.Cleanup(func() { backupAckPollBase, backupAckPollJitter = origBase, origJitter })
	backupAckPollBase, backupAckPollJitter = time.Minute, 10*time.Second
	assert.Equal(t, 50*time.Second, (&Client{}).nextBackupAckPollInterval(),
		"without jitter the poll interval must be the base minus the jitter")
}

// failingRandReader is a crypto/rand source that always fails.
type failingRandReader struct{}

func (failingRandReader) Read([]byte) (int, error) {
	return 0, errors.New("simulated crypto/rand failure")
}

// TestClient_RegisterNode pins that RegisterNode creates or updates the TridentNode, waits for the
// controller's acknowledgement and returns its registration info, and surfaces API and timeout errors.
func TestClient_RegisterNode(t *testing.T) {
	const (
		ns       = "trident"
		nodeName = "worker-1"
	)

	ackedNode := func() *tridentv1.TridentNode {
		n := testRegistrationTridentNode(nodeName, ns, 0, true)
		n.Status.TopologyLabels = map[string]string{"topology.kubernetes.io/zone": "us-east-1a"}
		n.Status.LogLevel = "debug"
		n.Status.LogWorkflows = "core=all"
		n.Status.LogLayers = "csi_frontend"
		return n
	}

	tests := []struct {
		name        string
		existing    *tridentv1.TridentNode
		reactors    map[string]k8stesting.ReactionFunc
		timeout     time.Duration
		assertErr   assert.ErrorAssertionFunc
		verifyStore func(t *testing.T, stored *tridentv1.TridentNode)
	}{
		{
			name: "create acknowledged by backup poll",
			reactors: map[string]k8stesting.ReactionFunc{
				"get": func(k8stesting.Action) (bool, k8sruntime.Object, error) {
					return true, ackedNode(), nil
				},
			},
			assertErr: assert.NoError,
			verifyStore: func(t *testing.T, stored *tridentv1.TridentNode) {
				require.NotNil(t, stored.Spec.ProvisionerReady, "a new node must record ProvisionerReady")
				assert.False(t, *stored.Spec.ProvisionerReady, "a new node must not be provisioner-ready yet")
				assert.Equal(t, "iqn.new", stored.Spec.IQN, "the created node must carry the local IQN")
				assert.False(t, stored.Status.Registered, "the node must not mark itself registered")
			},
		},
		{
			name: "existing node is updated and acknowledged",
			existing: func() *tridentv1.TridentNode {
				n := ackedNode()
				n.Spec.IQN = "iqn.old"
				n.Spec.ProvisionerReady = convert.ToPtr(true)
				return n
			}(),
			assertErr: assert.NoError,
			verifyStore: func(t *testing.T, stored *tridentv1.TridentNode) {
				assert.Equal(t, "iqn.new", stored.Spec.IQN, "the update must replace the stale spec IQN")
				assert.Equal(t, "iqn.new", stored.IQN, "the root IQN must be synced from the spec")
				require.NotNil(t, stored.Spec.ProvisionerReady, "the update must keep ProvisionerReady")
				assert.True(t, *stored.Spec.ProvisionerReady, "the update must not reset ProvisionerReady")
			},
		},
		{
			name: "create fails",
			reactors: map[string]k8stesting.ReactionFunc{
				"create": func(k8stesting.Action) (bool, k8sruntime.Object, error) {
					return true, nil, fmt.Errorf("create failed")
				},
			},
			assertErr: errContains("create failed"),
		},
		{
			name:     "get of existing node fails",
			existing: testRegistrationTridentNode(nodeName, ns, 0, false),
			reactors: map[string]k8stesting.ReactionFunc{
				"get": func(k8stesting.Action) (bool, k8sruntime.Object, error) {
					return true, nil, fmt.Errorf("get failed")
				},
			},
			assertErr: errContains("get failed"),
		},
		{
			name:     "update of existing node fails",
			existing: testRegistrationTridentNode(nodeName, ns, 0, false),
			reactors: map[string]k8stesting.ReactionFunc{
				"update": func(k8stesting.Action) (bool, k8sruntime.Object, error) {
					return true, nil, fmt.Errorf("update failed")
				},
			},
			assertErr: errContains("update failed"),
		},
		{
			name:    "acknowledgement times out",
			timeout: 50 * time.Millisecond,
			assertErr: func(t assert.TestingT, err error, msgAndArgs ...any) bool {
				return assert.ErrorIs(t, err, context.DeadlineExceeded, msgAndArgs...)
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			withFastRegistrationInfoPoll(t)

			objects := []k8sruntime.Object{}
			if tc.existing != nil {
				objects = append(objects, tc.existing)
			}
			tridentClient := tridentfake.NewSimpleClientset(objects...)
			for verb, reactor := range tc.reactors {
				tridentClient.PrependReactor(verb, "tridentnodes", reactor)
			}
			c := &Client{tridentClient: tridentClient, tridentNamespace: ns}

			info, err := c.RegisterNode(context.Background(), &models.Node{Name: nodeName, IQN: "iqn.new"}, tc.timeout)
			tc.assertErr(t, err, "RegisterNode must return the expected outcome")
			if err != nil {
				assert.Nil(t, info, "a failed registration must not return registration info")
				return
			}
			require.NotNil(t, info, "a successful registration must return registration info")
			assert.Equal(t, map[string]string{"topology.kubernetes.io/zone": "us-east-1a"}, info.TopologyLabels,
				"the topology labels must come from the acknowledged node")
			assert.Equal(t, "debug", info.LogLevel, "the log level must come from the acknowledged node")
			assert.Equal(t, "core=all", info.LogWorkflows, "the log workflows must come from the acknowledged node")
			assert.Equal(t, "csi_frontend", info.LogLayers, "the log layers must come from the acknowledged node")

			if tc.verifyStore != nil {
				obj, err := tridentClient.Tracker().Get(
					tridentv1.SchemeGroupVersion.WithResource("tridentnodes"), ns, nodeName)
				require.NoError(t, err, "the TridentNode must be stored")
				tc.verifyStore(t, obj.(*tridentv1.TridentNode))
			}
		})
	}
}

// TestClient_GetNodeCleanupStatus pins that the status publication state wins over the root field
// and that API errors are returned with an empty state.
func TestClient_GetNodeCleanupStatus(t *testing.T) {
	const (
		ns       = "trident"
		nodeName = "worker-1"
	)

	tests := []struct {
		name      string
		node      *tridentv1.TridentNode
		getErr    error
		wantState models.NodePublicationState
		assertErr assert.ErrorAssertionFunc
	}{
		{
			name: "status publication state",
			node: func() *tridentv1.TridentNode {
				n := testRegistrationTridentNode(nodeName, ns, 1, true)
				n.Status.PublicationState = string(models.NodeCleanable)
				n.PublicationState = string(models.NodeDirty)
				return n
			}(),
			wantState: models.NodeCleanable,
			assertErr: assert.NoError,
		},
		{
			name: "falls back to root publication state",
			node: func() *tridentv1.TridentNode {
				n := testRegistrationTridentNode(nodeName, ns, 1, true)
				n.PublicationState = string(models.NodeDirty)
				return n
			}(),
			wantState: models.NodeDirty,
			assertErr: assert.NoError,
		},
		{
			name:      "no publication state",
			node:      testRegistrationTridentNode(nodeName, ns, 1, true),
			wantState: "",
			assertErr: assert.NoError,
		},
		{
			name:      "get fails",
			node:      testRegistrationTridentNode(nodeName, ns, 1, true),
			getErr:    fmt.Errorf("apiserver unavailable"),
			assertErr: errContains("apiserver unavailable"),
		},
		{
			name: "node not found",
			assertErr: func(t assert.TestingT, err error, msgAndArgs ...any) bool {
				return assert.True(t, apierrors.IsNotFound(err), "expected NotFound, got: %v", err)
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			objects := []k8sruntime.Object{}
			if tc.node != nil {
				objects = append(objects, tc.node)
			}
			tridentClient := tridentfake.NewSimpleClientset(objects...)
			if tc.getErr != nil {
				tridentClient.PrependReactor("get", "tridentnodes",
					func(k8stesting.Action) (bool, k8sruntime.Object, error) {
						return true, nil, tc.getErr
					})
			}
			c := &Client{tridentClient: tridentClient, tridentNamespace: ns}

			state, err := c.GetNodeCleanupStatus(context.Background(), nodeName)
			tc.assertErr(t, err, "GetNodeCleanupStatus must return the expected error")
			assert.Equal(t, tc.wantState, state, "the cleanup state must come from the TridentNode")
		})
	}
}

// TestClient_MarkNodeCleanupComplete pins that MarkNodeCleanupComplete sets ProvisionerReady and
// surfaces get and update failures.
func TestClient_MarkNodeCleanupComplete(t *testing.T) {
	const (
		ns       = "trident"
		nodeName = "worker-1"
	)

	tests := []struct {
		name      string
		node      *tridentv1.TridentNode
		reactors  map[string]k8stesting.ReactionFunc
		assertErr assert.ErrorAssertionFunc
	}{
		{
			name: "marks provisioner ready",
			node: func() *tridentv1.TridentNode {
				n := testRegistrationTridentNode(nodeName, ns, 1, true)
				n.Spec.ProvisionerReady = convert.ToPtr(false)
				return n
			}(),
			assertErr: assert.NoError,
		},
		{
			name: "node not found",
			assertErr: func(t assert.TestingT, err error, msgAndArgs ...any) bool {
				return assert.True(t, apierrors.IsNotFound(err), "expected NotFound, got: %v", err)
			},
		},
		{
			name: "get fails",
			node: testRegistrationTridentNode(nodeName, ns, 1, true),
			reactors: map[string]k8stesting.ReactionFunc{
				"get": func(k8stesting.Action) (bool, k8sruntime.Object, error) {
					return true, nil, fmt.Errorf("get failed")
				},
			},
			assertErr: errContains("get failed"),
		},
		{
			name: "update fails",
			node: testRegistrationTridentNode(nodeName, ns, 1, true),
			reactors: map[string]k8stesting.ReactionFunc{
				"update": func(k8stesting.Action) (bool, k8sruntime.Object, error) {
					return true, nil, fmt.Errorf("update failed")
				},
			},
			assertErr: errContains("update failed"),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			objects := []k8sruntime.Object{}
			if tc.node != nil {
				objects = append(objects, tc.node)
			}
			tridentClient := tridentfake.NewSimpleClientset(objects...)
			for verb, reactor := range tc.reactors {
				tridentClient.PrependReactor(verb, "tridentnodes", reactor)
			}
			c := &Client{tridentClient: tridentClient, tridentNamespace: ns}

			err := c.MarkNodeCleanupComplete(context.Background(), nodeName)
			tc.assertErr(t, err, "MarkNodeCleanupComplete must return the expected outcome")
			if err != nil {
				return
			}
			stored, err := tridentClient.TridentV1().TridentNodes(ns).Get(context.Background(), nodeName,
				metav1.GetOptions{})
			require.NoError(t, err, "the TridentNode must still be stored")
			require.NotNil(t, stored.Spec.ProvisionerReady, "ProvisionerReady must be set")
			assert.True(t, *stored.Spec.ProvisionerReady, "cleanup completion must mark the provisioner ready")
		})
	}
}

// TestWaitForRegistrationInfo_InformerEvents pins that waitForRegistrationInfo returns the
// acknowledged node from the informer, both when it is already acknowledged at list time (add) and
// when the acknowledgement arrives on the watch (update).
func TestWaitForRegistrationInfo_InformerEvents(t *testing.T) {
	const ns = "trident"

	tests := []struct {
		name      string
		seedAcked bool
		ackLater  bool
	}{
		{name: "acknowledged on informer add", seedAcked: true},
		{name: "acknowledged on informer update", ackLater: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			clientfeaturestesting.SetFeatureDuringTest(t, clientfeatures.WatchListClient, false)
			withSlowBackupAckPoll(t)

			pending := testRegistrationTridentNode("worker-1", ns, 1, tc.seedAcked)
			tridentClient := tridentfake.NewSimpleClientset(pending.DeepCopy())
			watchStarted := serveWatchFromTracker(tridentClient, "tridentnodes")
			c := &Client{tridentClient: tridentClient, tridentNamespace: ns}

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			var updateErr chan error
			if tc.ackLater {
				// Acknowledge only once the informer watches, so the ack must arrive as an update event.
				updateErr = make(chan error, 1)
				acked := testRegistrationTridentNode("worker-1", ns, 1, true)
				go func() {
					select {
					case <-watchStarted:
					case <-ctx.Done():
						updateErr <- ctx.Err()
						return
					}
					_, err := tridentClient.TridentV1().TridentNodes(ns).
						UpdateStatus(ctx, acked, metav1.UpdateOptions{})
					updateErr <- err
				}()
			}

			ack, err := c.waitForRegistrationInfo(ctx, pending, 0)
			require.NoError(t, err, "the acknowledgement must be observed through the informer")
			require.NotNil(t, ack, "the acknowledged node must be returned")
			assert.True(t, isRegistrationComplete(ack), "the returned node must be acknowledged")

			if updateErr != nil {
				require.NoError(t, <-updateErr, "the acknowledging status update must succeed")
			}
		})
	}
}
