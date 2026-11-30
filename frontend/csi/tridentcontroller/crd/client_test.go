// Copyright 2026 NetApp, Inc. All Rights Reserved.

package crd

import (
	"context"
	"fmt"
	"sort"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"

	"github.com/netapp/trident/config"
	tridentv1 "github.com/netapp/trident/persistent_store/crd/apis/netapp/v1"
	tridentfake "github.com/netapp/trident/persistent_store/crd/client/clientset/versioned/fake"
	tridentv1client "github.com/netapp/trident/persistent_store/crd/client/clientset/versioned/typed/netapp/v1"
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
