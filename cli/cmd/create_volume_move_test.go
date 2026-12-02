// Copyright 2026 NetApp, Inc. All Rights Reserved.

package cmd

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"

	k8sclient "github.com/netapp/trident/cli/k8s_client"
	mockK8sClient "github.com/netapp/trident/mocks/mock_cli/mock_k8s_client"
	netappv1 "github.com/netapp/trident/persistent_store/crd/apis/netapp/v1"
	tridentclientset "github.com/netapp/trident/persistent_store/crd/client/clientset/versioned"
	fakeTridentClient "github.com/netapp/trident/persistent_store/crd/client/clientset/versioned/fake"
	"github.com/netapp/trident/utils/models"
)

var createVolumeMoveTestMutex sync.RWMutex

type savedCreateVolumeMoveGlobals struct {
	volume                       string
	volumeMoveTargetPool         string
	volumeMoveTargetNode         string
	volumeMoveSrcNode            string
	volumeMoveSrcPool            string
	volumeMoveDeleteAfterSuccess string
}

func saveCreateVolumeMoveGlobals() savedCreateVolumeMoveGlobals {
	return savedCreateVolumeMoveGlobals{
		volume:                       volume,
		volumeMoveTargetPool:         volumeMoveTargetPool,
		volumeMoveTargetNode:         volumeMoveTargetNode,
		volumeMoveSrcNode:            volumeMoveSrcNode,
		volumeMoveSrcPool:            volumeMoveSrcPool,
		volumeMoveDeleteAfterSuccess: volumeMoveDeleteAfterSuccess,
	}
}

func restoreCreateVolumeMoveGlobals(s savedCreateVolumeMoveGlobals) {
	volume = s.volume
	volumeMoveTargetPool = s.volumeMoveTargetPool
	volumeMoveTargetNode = s.volumeMoveTargetNode
	volumeMoveSrcNode = s.volumeMoveSrcNode
	volumeMoveSrcPool = s.volumeMoveSrcPool
	volumeMoveDeleteAfterSuccess = s.volumeMoveDeleteAfterSuccess
}

func withCreateVolumeMoveTestMode(t *testing.T, operatingMode string, mockCommand func() *exec.Cmd, fn func()) {
	t.Helper()
	createVolumeMoveTestMutex.Lock()
	defer createVolumeMoveTestMutex.Unlock()

	prevMove := saveCreateVolumeMoveGlobals()
	prevOperatingMode := OperatingMode
	prevTridentPodName := TridentPodName
	prevTridentPodNamespace := TridentPodNamespace
	prevExecKubernetesCLIRaw := execKubernetesCLIRaw

	defer func() {
		restoreCreateVolumeMoveGlobals(prevMove)
		OperatingMode = prevOperatingMode
		TridentPodName = prevTridentPodName
		TridentPodNamespace = prevTridentPodNamespace
		execKubernetesCLIRaw = prevExecKubernetesCLIRaw
	}()

	OperatingMode = operatingMode
	if operatingMode == ModeTunnel {
		TridentPodName = "trident-controller-test"
		TridentPodNamespace = "trident"
		if mockCommand != nil {
			execKubernetesCLIRaw = func(args ...string) *exec.Cmd {
				return mockCommand()
			}
		} else {
			execKubernetesCLIRaw = func(args ...string) *exec.Cmd {
				return exec.Command("echo", "Created TridentVolumeMove trident/tvm-1")
			}
		}
	}

	fn()
}

func TestBuildTridentVolumeMove(t *testing.T) {
	createVolumeMoveTestMutex.Lock()
	defer createVolumeMoveTestMutex.Unlock()

	prev := saveCreateVolumeMoveGlobals()
	defer restoreCreateVolumeMoveGlobals(prev)

	volume = "pv-1"
	volumeMoveTargetPool = "pool-dst"
	volumeMoveSrcPool = "pool-src"
	volumeMoveTargetNode = "node-dst"
	volumeMoveSrcNode = "node-src"

	t.Run("cr_name_from_volume", func(t *testing.T) {
		tvm := buildTridentVolumeMove(nil)
		assert.Equal(t, "pv-1", tvm.Name)
		assert.Empty(t, tvm.GenerateName)
		assert.Equal(t, netappv1.SchemeGroupVersion.String(), tvm.APIVersion)
		assert.Equal(t, "TridentVolumeMove", tvm.Kind)
		assert.Equal(t, "pool-dst", tvm.Spec.TargetPool)
		assert.Equal(t, "pool-src", tvm.Spec.SourcePool)
		assert.Equal(t, "node-dst", tvm.Spec.TargetNode)
		assert.Equal(t, "node-src", tvm.Spec.SourceNode)
		assert.Nil(t, tvm.Spec.DeleteAfterSuccess)
	})

	t.Run("delete_after_success", func(t *testing.T) {
		d, err := parseVolumeMoveDeleteAfterSuccess("10m")
		require.NoError(t, err)
		tvm := buildTridentVolumeMove(d)
		require.NotNil(t, tvm.Spec.DeleteAfterSuccess)
		assert.Equal(t, 10*time.Minute, tvm.Spec.DeleteAfterSuccess.Duration)
	})
}

func TestParseVolumeMoveDeleteAfterSuccess(t *testing.T) {
	t.Run("empty", func(t *testing.T) {
		d, err := parseVolumeMoveDeleteAfterSuccess("")
		assert.NoError(t, err)
		assert.Nil(t, d)
	})

	t.Run("valid", func(t *testing.T) {
		d, err := parseVolumeMoveDeleteAfterSuccess("30s")
		assert.NoError(t, err)
		require.NotNil(t, d)
		assert.Equal(t, 30*time.Second, d.Duration)
	})

	t.Run("zero", func(t *testing.T) {
		d, err := parseVolumeMoveDeleteAfterSuccess("0")
		assert.NoError(t, err)
		require.NotNil(t, d)
		assert.Equal(t, time.Duration(0), d.Duration)
	})

	t.Run("invalid_syntax", func(t *testing.T) {
		_, err := parseVolumeMoveDeleteAfterSuccess("not-a-duration")
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "invalid --delete-after-success")
	})

	t.Run("negative", func(t *testing.T) {
		_, err := parseVolumeMoveDeleteAfterSuccess("-1m")
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "must not be negative")
	})
}

func TestCreateVolumeMoveCmd_InvalidDeleteAfterSuccess(t *testing.T) {
	createVolumeMoveTestMutex.Lock()
	defer createVolumeMoveTestMutex.Unlock()

	prev := saveCreateVolumeMoveGlobals()
	defer restoreCreateVolumeMoveGlobals(prev)

	volume = "pv1"
	volumeMoveTargetPool = "tp"
	volumeMoveSrcPool = "sp"
	volumeMoveTargetNode = "tn"
	volumeMoveSrcNode = "sn"
	volumeMoveDeleteAfterSuccess = "bogus"

	cmd := &cobra.Command{}
	cmd.SetContext(context.Background())
	err := createVolumeMoveCmd.RunE(cmd, nil)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "invalid --delete-after-success")
}

func TestCreateVolumeMoveCmd_ValidateArgs(t *testing.T) {
	assert.NoError(t, createVolumeMoveCmd.ValidateArgs(nil))
	assert.Error(t, createVolumeMoveCmd.ValidateArgs([]string{"my-volume"}))
}

func TestCreateVolumeMoveCmd_Aliases(t *testing.T) {
	assert.Contains(t, createVolumeMoveCmd.Aliases, "tvm")
}

func TestCreateVolumeMoveCmd_RunE(t *testing.T) {
	volumeName := "pv1"
	testCases := []struct {
		name          string
		operatingMode string
		mockCommand   func() *exec.Cmd
		wantErr       bool
	}{
		{
			name:          "tunnel mode success",
			operatingMode: ModeTunnel,
			wantErr:       false,
		},
		{
			name:          "tunnel mode error",
			operatingMode: ModeTunnel,
			wantErr:       true,
			mockCommand: func() *exec.Cmd {
				return exec.Command("false")
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			withCreateVolumeMoveTestMode(t, tc.operatingMode, tc.mockCommand, func() {
				innerPrev := saveCreateVolumeMoveGlobals()
				defer restoreCreateVolumeMoveGlobals(innerPrev)

				volume = volumeName
				volumeMoveTargetPool = "tp"
				volumeMoveSrcPool = "sp"
				volumeMoveTargetNode = "tn"
				volumeMoveSrcNode = "sn"
				cmd := &cobra.Command{}
				err := createVolumeMoveCmd.RunE(cmd, nil)

				if tc.wantErr {
					assert.Error(t, err)
				} else {
					assert.NoError(t, err)
				}
			})
		})
	}
}

func TestCreateTridentVolumeMove_K8SClientError(t *testing.T) {
	createVolumeMoveTestMutex.Lock()
	defer createVolumeMoveTestMutex.Unlock()

	prev := saveCreateVolumeMoveGlobals()
	prevHook := createVolumeMoveCreateK8SClients
	defer func() {
		restoreCreateVolumeMoveGlobals(prev)
		createVolumeMoveCreateK8SClients = prevHook
	}()

	volume = "pv1"
	volumeMoveTargetPool = "tp"
	volumeMoveSrcPool = "sp"
	volumeMoveTargetNode = "tn"
	volumeMoveSrcNode = "sn"
	createVolumeMoveCreateK8SClients = func(_, _, _ string) (*k8sclient.Clients, error) {
		return nil, assert.AnError
	}

	err := createTridentVolumeMove(context.Background(), nil)
	assert.ErrorIs(t, err, assert.AnError)
}

func TestCreateTridentVolumeMove_NamespaceRequired(t *testing.T) {
	createVolumeMoveTestMutex.Lock()
	defer createVolumeMoveTestMutex.Unlock()

	prev := saveCreateVolumeMoveGlobals()
	prevHook := createVolumeMoveCreateK8SClients
	defer func() {
		restoreCreateVolumeMoveGlobals(prev)
		createVolumeMoveCreateK8SClients = prevHook
	}()

	ctrl := gomock.NewController(t)
	mockK8s := mockK8sClient.NewMockKubernetesClient(ctrl)
	mockK8s.EXPECT().SetTimeout(gomock.Any()).Times(1)

	createVolumeMoveCreateK8SClients = func(_, _, _ string) (*k8sclient.Clients, error) {
		return &k8sclient.Clients{
			Namespace: "",
			K8SClient: mockK8s,
		}, nil
	}

	err := createTridentVolumeMove(context.Background(), nil)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "namespace is required")
}

func TestCreateTridentVolumeMove_Success(t *testing.T) {
	createVolumeMoveTestMutex.Lock()
	defer createVolumeMoveTestMutex.Unlock()

	prev := saveCreateVolumeMoveGlobals()
	prevHook := createVolumeMoveCreateK8SClients
	prevTridentOverride := createVolumeMoveTridentClientOverride
	defer func() {
		restoreCreateVolumeMoveGlobals(prev)
		createVolumeMoveCreateK8SClients = prevHook
		createVolumeMoveTridentClientOverride = prevTridentOverride
	}()

	volume = "pv1"
	volumeMoveTargetPool = "tp"
	volumeMoveSrcPool = "sp"
	volumeMoveTargetNode = "tn"
	volumeMoveSrcNode = "sn"
	ctrl := gomock.NewController(t)
	mockK8s := mockK8sClient.NewMockKubernetesClient(ctrl)
	mockK8s.EXPECT().SetTimeout(gomock.Any()).Times(1)

	fakeTrident := fakeTridentClient.NewSimpleClientset()
	createVolumeMoveTridentClientOverride = fakeTrident

	createVolumeMoveCreateK8SClients = func(_, _, _ string) (*k8sclient.Clients, error) {
		return &k8sclient.Clients{
			Namespace: "trident",
			K8SClient: mockK8s,
		}, nil
	}

	_, finish := captureStdout(t)
	err := createTridentVolumeMove(context.Background(), nil)
	output := finish()

	assert.NoError(t, err)
	assert.Contains(t, output, "pv1")
	assert.Contains(t, output, "tp")
	assert.Contains(t, output, "tn")
}

func TestCreateTridentVolumeMove_AlreadyExists(t *testing.T) {
	createVolumeMoveTestMutex.Lock()
	defer createVolumeMoveTestMutex.Unlock()

	prev := saveCreateVolumeMoveGlobals()
	prevHook := createVolumeMoveCreateK8SClients
	prevTridentOverride := createVolumeMoveTridentClientOverride
	defer func() {
		restoreCreateVolumeMoveGlobals(prev)
		createVolumeMoveCreateK8SClients = prevHook
		createVolumeMoveTridentClientOverride = prevTridentOverride
	}()

	ns := "trident"
	existing := &netappv1.TridentVolumeMove{
		TypeMeta: metav1.TypeMeta{
			APIVersion: netappv1.SchemeGroupVersion.String(),
			Kind:       "TridentVolumeMove",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      "dup-move",
			Namespace: ns,
		},
		Spec: netappv1.TridentVolumeMoveSpec{},
	}

	volume = "dup-move"
	volumeMoveTargetPool = "tp"
	volumeMoveSrcPool = "sp"
	volumeMoveTargetNode = "tn"
	volumeMoveSrcNode = "sn"

	ctrl := gomock.NewController(t)
	mockK8s := mockK8sClient.NewMockKubernetesClient(ctrl)
	mockK8s.EXPECT().SetTimeout(gomock.Any()).Times(1)

	fakeTrident := fakeTridentClient.NewSimpleClientset(existing)
	createVolumeMoveTridentClientOverride = fakeTrident

	createVolumeMoveCreateK8SClients = func(_, _, _ string) (*k8sclient.Clients, error) {
		return &k8sclient.Clients{
			Namespace: ns,
			K8SClient: mockK8s,
		}, nil
	}

	err := createTridentVolumeMove(context.Background(), nil)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), `TridentVolumeMove "dup-move" already exists`)
}

// TestCreateTridentVolumeMove_CreateError pins that, without a test override, the move is created through the
// Trident clientset that client creation returned, and that a create failure other than AlreadyExists is returned
// as an API error and nothing is written.
func TestCreateTridentVolumeMove_CreateError(t *testing.T) {
	createVolumeMoveTestMutex.Lock()
	defer createVolumeMoveTestMutex.Unlock()

	prev := saveCreateVolumeMoveGlobals()
	prevHook := createVolumeMoveCreateK8SClients
	prevTridentOverride := createVolumeMoveTridentClientOverride
	t.Cleanup(func() {
		restoreCreateVolumeMoveGlobals(prev)
		createVolumeMoveCreateK8SClients = prevHook
		createVolumeMoveTridentClientOverride = prevTridentOverride
	})

	var (
		mu    sync.Mutex
		posts []string
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		posts = append(posts, r.Method+" "+r.URL.Path)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, writeErr := w.Write([]byte(`{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"Forbidden",` +
			`"message":"admission webhook denied the request","code":403}`))
		assert.NoError(t, writeErr, "the test server must write its response")
	}))
	t.Cleanup(server.Close)
	tridentClient, err := tridentclientset.NewForConfig(&rest.Config{Host: server.URL})
	require.NoError(t, err, "a Trident clientset must build for the test server")

	volume, volumeMoveTargetPool, volumeMoveTargetNode = "pv-err", "tp", "tn"
	createVolumeMoveTridentClientOverride = nil
	mockK8s := mockK8sClient.NewMockKubernetesClient(gomock.NewController(t))
	mockK8s.EXPECT().SetTimeout(k8sTimeout).Times(1)
	createVolumeMoveCreateK8SClients = func(_, _, _ string) (*k8sclient.Clients, error) {
		return &k8sclient.Clients{Namespace: "trident", K8SClient: mockK8s, TridentClient: tridentClient}, nil
	}

	_, finish := captureStdout(t)
	err = createTridentVolumeMove(context.Background(), nil)
	output := finish()

	assert.True(t, apierrors.IsForbidden(err), "a create failure must be returned as the API error")
	assert.Empty(t, output, "nothing may be written when the create fails")
	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, []string{"POST /apis/trident.netapp.io/v1/namespaces/trident/tridentvolumemoves"}, posts,
		"the create must go through the clientset from client creation, in the client's namespace")
}

func TestCreateVolumeMoveCmd_InvalidDeleteAfterSuccess_TunnelMode(t *testing.T) {
	var execCalled bool
	withCreateVolumeMoveTestMode(t, ModeTunnel, func() *exec.Cmd {
		execCalled = true
		return exec.Command("false")
	}, func() {
		volume = "pv1"
		volumeMoveTargetPool = "tp"
		volumeMoveSrcPool = "sp"
		volumeMoveTargetNode = "tn"
		volumeMoveSrcNode = "sn"
		volumeMoveDeleteAfterSuccess = "bogus"

		err := createVolumeMoveCmd.RunE(&cobra.Command{}, nil)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "invalid --delete-after-success")
		assert.False(t, execCalled, "TunnelCommand should not run for invalid duration")
	})
}

func testTridentVolumeMove() *netappv1.TridentVolumeMove {
	return &netappv1.TridentVolumeMove{
		TypeMeta: metav1.TypeMeta{
			APIVersion: netappv1.SchemeGroupVersion.String(),
			Kind:       "TridentVolumeMove",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pv-1",
			Namespace: "trident",
		},
		Spec: netappv1.TridentVolumeMoveSpec{
			SourcePool: "pool-src",
			TargetPool: "pool-dst",
			SourceNode: "node-src",
			TargetNode: "node-dst",
		},
		Status: netappv1.TridentVolumeMoveStatus{
			State: models.VolumeMoveStatePending,
		},
	}
}

func TestWriteVolumeMoves(t *testing.T) {
	tvm := testTridentVolumeMove()

	testCases := []struct {
		name         string
		outputFormat string
		contains     []string
		notContains  []string
	}{
		{
			name:         "default table",
			outputFormat: "",
			contains:     []string{"NAME", "TARGET POOL", "TARGET NODE", "pv-1", "pool-dst", "node-dst"},
			notContains:  []string{"kind: TridentVolumeMove", "VOLUME"},
		},
		{
			name:         "yaml format",
			outputFormat: FormatYAML,
			contains:     []string{"kind: TridentVolumeMove", "name: pv-1"},
			notContains:  []string{"managedFields", "f:spec"},
		},
		{
			name:         "json format",
			outputFormat: FormatJSON,
			contains:     []string{`"kind": "TridentVolumeMove"`, `"name": "pv-1"`},
			notContains:  []string{"managedFields", "f:spec"},
		},
		{
			name:         "name format",
			outputFormat: FormatName,
			contains:     []string{"pv-1\n"},
			notContains:  []string{"pool-dst"},
		},
		{
			name:         "wide format",
			outputFormat: FormatWide,
			contains: []string{
				"NAME", "SOURCE POOL", "SOURCE NODE",
				"pv-1", "pool-src", "pool-dst", "node-src", "node-dst",
			},
			notContains: []string{"VOLUME"},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			origFormat := OutputFormat
			OutputFormat = tc.outputFormat
			defer func() { OutputFormat = origFormat }()

			_, finish := captureStdout(t)
			WriteVolumeMoves([]*netappv1.TridentVolumeMove{tvm})
			output := finish()

			for _, want := range tc.contains {
				assert.Contains(t, output, want)
			}
			for _, omit := range tc.notContains {
				assert.NotContains(t, output, omit)
			}
		})
	}
}

func TestVolumeMovesForDisplay_OmitsManagedFields(t *testing.T) {
	tvm := testTridentVolumeMove()
	tvm.ManagedFields = []metav1.ManagedFieldsEntry{
		{
			Manager:    "tridentctl",
			Operation:  metav1.ManagedFieldsOperationUpdate,
			FieldsType: "FieldsV1",
			FieldsV1:   &metav1.FieldsV1{Raw: []byte(`{"f:spec":{"f:targetPool":{}}}`)},
		},
	}

	display := volumeMovesForDisplay([]*netappv1.TridentVolumeMove{tvm})
	assert.Len(t, display, 1)
	assert.Nil(t, display[0].ManagedFields)
	assert.NotSame(t, tvm, display[0])

	origFormat := OutputFormat
	OutputFormat = FormatYAML
	defer func() { OutputFormat = origFormat }()

	_, finish := captureStdout(t)
	WriteVolumeMoves([]*netappv1.TridentVolumeMove{tvm})
	output := finish()
	assert.NotContains(t, output, "managedFields")
	assert.NotContains(t, output, "f:spec")
}

// TestWriteVolumeMoves_ManyEmptyAndNil pins that several moves are written as a JSON list or YAML documents
// separated by "---", that nil entries are skipped in every format, and that no moves writes nothing.
func TestWriteVolumeMoves_ManyEmptyAndNil(t *testing.T) {
	first := testTridentVolumeMove()
	second := testTridentVolumeMove()
	second.Name = "pv-2"
	moves := []*netappv1.TridentVolumeMove{first, nil, second}

	tests := []struct {
		name   string
		format string
		moves  []*netappv1.TridentVolumeMove
		check  func(t *testing.T, output string)
	}{
		{
			name:   "json list",
			format: FormatJSON,
			moves:  moves,
			check: func(t *testing.T, output string) {
				var got []netappv1.TridentVolumeMove
				require.NoError(t, json.Unmarshal([]byte(output), &got), "several moves must be a JSON list")
				require.Len(t, got, 2, "the nil move must be skipped")
				assert.Equal(t, []string{"pv-1", "pv-2"}, []string{got[0].Name, got[1].Name},
					"the moves must keep their order")
			},
		},
		{
			name:   "yaml documents",
			format: FormatYAML,
			moves:  moves,
			check: func(t *testing.T, output string) {
				assert.Equal(t, 1, strings.Count(output, "---\n"), "two moves must be separated by one ---")
				assert.Less(t, strings.Index(output, "name: pv-1"), strings.Index(output, "name: pv-2"),
					"the moves must keep their order")
			},
		},
		{
			name:   "names",
			format: FormatName,
			moves:  moves,
			check: func(t *testing.T, output string) {
				assert.Equal(t, "pv-1\npv-2\n", output, "only the non-nil moves must be named")
			},
		},
		{
			name:   "table",
			format: "",
			moves:  moves,
			check: func(t *testing.T, output string) {
				assert.Contains(t, output, "pv-1", "the first move must be listed")
				assert.Contains(t, output, "pv-2", "the second move must be listed")
			},
		},
		{
			name:   "wide table",
			format: FormatWide,
			moves:  moves,
			check: func(t *testing.T, output string) {
				assert.Contains(t, output, "pv-1", "the first move must be listed")
				assert.Contains(t, output, "pv-2", "the second move must be listed")
			},
		},
		{
			name:   "no moves",
			format: FormatJSON,
			check: func(t *testing.T, output string) {
				assert.Empty(t, output, "no moves must write nothing")
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			origFormat := OutputFormat
			t.Cleanup(func() { OutputFormat = origFormat })
			OutputFormat = tc.format

			_, finish := captureStdout(t)
			WriteVolumeMoves(tc.moves)
			tc.check(t, finish())
		})
	}
}
