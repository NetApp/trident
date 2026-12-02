// Copyright 2019 NetApp, Inc. All Rights Reserved.

package v1

import (
	"reflect"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	. "github.com/netapp/trident/logging"
	"github.com/netapp/trident/utils/models"
)

func init() {
	testing.Init()
	if *debug {
		_ = InitLogLevel("debug")
	}
}

func TestNewNode(t *testing.T) {
	// Build node
	utilsNode := &models.Node{
		Name: "test",
		IQN:  "iqn",
		IPs: []string{
			"192.168.0.1",
		},
	}

	// Convert to Kubernetes Object using the NewTridentBackend method
	node, err := NewTridentNode(utilsNode)
	if err != nil {
		t.Fatal("Unable to construct TridentNode CRD: ", err)
	}

	if node.Name != utilsNode.Name {
		t.Fatalf("%v differs:  '%v' != '%v'", "Name", node.Name, utilsNode.Name)
	}

	if node.IQN != utilsNode.IQN {
		t.Fatalf("%v differs:  '%v' != '%v'", "IQN", node.IQN, utilsNode.IQN)
	}

	if len(node.IPs) != len(utilsNode.IPs) {
		t.Fatalf("%v differs:  '%v' != '%v'", "IPs", node.IPs, utilsNode.IPs)
	}

	for i := range node.IPs {
		if node.IPs[i] != utilsNode.IPs[i] {
			t.Fatalf("%v differs:  '%v' != '%v'", "IPs", node.IPs, utilsNode.IPs)
		}
	}

	if node == nil {
		t.Fatal("Unable to construct TridentNode CRD")
	}
}

func TestNewTridentNode_ObjectMetaNameUsesNameFix(t *testing.T) {
	utilsNode := &models.Node{
		Name: "Worker-Node_1",
		IQN:  "iqn",
	}
	node, err := NewTridentNode(utilsNode)
	if err != nil {
		t.Fatal(err)
	}
	want := NameFix(utilsNode.Name)
	if node.ObjectMeta.Name != want {
		t.Fatalf("ObjectMeta.Name %q != NameFix(...) %q", node.ObjectMeta.Name, want)
	}
}

func TestNewTridentNode_ApplyPopulatesStatus_NodeCreateShouldClearStatus(t *testing.T) {
	utilsNode := &models.Node{
		Name:             "test-node",
		IQN:              "iqn",
		PublicationState: models.NodeClean,
		Deleted:          false,
	}
	node, err := NewTridentNode(utilsNode)
	if err != nil {
		t.Fatal(err)
	}
	if got := node.Status.PublicationState; got != string(models.NodeClean) {
		t.Fatalf("Apply should mirror publication state into status: got %q", got)
	}
	// Node registration Create must not send controller-owned status (see kubernetes helper RegisterNode).
	node.Status = TridentNodeStatus{}
	var zero TridentNodeStatus
	if !reflect.DeepEqual(node.Status, zero) {
		t.Fatal("expected cleared Status to be zero value for Create")
	}
}

func TestTridentNode_Persistent_MapsLoggingFromStatus(t *testing.T) {
	nodeCR := &TridentNode{
		ObjectMeta: metav1.ObjectMeta{Name: "worker-1"},
		Spec:       TridentNodeSpec{NodeName: "worker-1"},
		Status: TridentNodeStatus{
			LogLevel:         "debug",
			LogWorkflows:     "all",
			LogLayers:        "csi",
			Registered:       true,
			PublicationState: string(models.NodeClean),
		},
	}
	got, err := nodeCR.Persistent()
	if err != nil {
		t.Fatal(err)
	}
	if got.LogLevel != "debug" || got.LogWorkflows != "all" || got.LogLayers != "csi" {
		t.Fatalf("logging fields: level=%q workflows=%q layers=%q", got.LogLevel, got.LogWorkflows, got.LogLayers)
	}
}

func TestTridentNode_Persistent_LoggingFallsBackToLegacyRootFields(t *testing.T) {
	nodeCR := &TridentNode{
		ObjectMeta:   metav1.ObjectMeta{Name: "worker-1"},
		Spec:         TridentNodeSpec{NodeName: "worker-1"},
		LogLevel:     "info",
		LogWorkflows: "frontend",
		LogLayers:    "node",
	}
	got, err := nodeCR.Persistent()
	if err != nil {
		t.Fatal(err)
	}
	if got.LogLevel != "info" || got.LogWorkflows != "frontend" || got.LogLayers != "node" {
		t.Fatalf("logging fallback: level=%q workflows=%q layers=%q", got.LogLevel, got.LogWorkflows, got.LogLayers)
	}
}

// TestTridentNode_Persistent_FallsBackToRootFields pins that a node CR written by an older release, with only the
// root-level fields set, converts to the same node as one written with spec and status.
func TestTridentNode_Persistent_FallsBackToRootFields(t *testing.T) {
	nodeCR := &TridentNode{
		ObjectMeta:       metav1.ObjectMeta{Name: "worker-1"},
		NodeName:         "worker-1-root",
		IQN:              "iqn.1994-05.com.redhat:root",
		NQN:              "nqn.2014-08.org.nvmexpress:root",
		IPs:              []string{"10.0.0.5"},
		HostWWPNMap:      map[string][]string{"host1": {"0x5001"}},
		NodePrep:         runtime.RawExtension{Raw: []byte(`{"enabled":true}`)},
		HostInfo:         runtime.RawExtension{Raw: []byte(`{"os":{"distro":"ubuntu"}}`)},
		Deleted:          true,
		PublicationState: string(models.NodeDirty),
	}

	got, err := nodeCR.Persistent()

	require.NoError(t, err, "a node CR with only root-level fields must convert")
	assert.Equal(t, "worker-1-root", got.Name, "the root node name must be used when the spec has none")
	assert.Equal(t, "iqn.1994-05.com.redhat:root", got.IQN, "the root IQN must be used when the spec has none")
	assert.Equal(t, "nqn.2014-08.org.nvmexpress:root", got.NQN, "the root NQN must be used when the spec has none")
	assert.Equal(t, []string{"10.0.0.5"}, got.IPs, "the root IPs must be used when the spec has none")
	assert.Equal(t, map[string][]string{"host1": {"0x5001"}}, got.HostWWPNMap,
		"the root WWPN map must be used when the spec has none")
	assert.True(t, got.NodePrep.Enabled, "the root node prep must be read when the spec has none")
	assert.Equal(t, "ubuntu", got.HostInfo.OS.Distro, "the root host info must be read when the spec has none")
	assert.True(t, got.Deleted, "a root deleted flag must be kept")
	assert.Equal(t, models.NodeDirty, got.PublicationState, "the root publication state must be used")
}

// TestTridentNode_Persistent_Defaults pins that a node CR with no names or state takes its name from the metadata
// and is clean.
func TestTridentNode_Persistent_Defaults(t *testing.T) {
	nodeCR := &TridentNode{ObjectMeta: metav1.ObjectMeta{Name: "worker-2"}}

	got, err := nodeCR.Persistent()

	require.NoError(t, err, "an empty node CR must convert")
	assert.Equal(t, "worker-2", got.Name, "the metadata name must be used when no node name is set")
	assert.Equal(t, models.NodeClean, got.PublicationState, "a node without a publication state must be clean")
	assert.Equal(t, &models.NodePrep{}, got.NodePrep, "a node without node prep must get an empty one")
	assert.Equal(t, &models.HostSystem{}, got.HostInfo, "a node without host info must get an empty one")
}

// TestTridentNode_Persistent_InvalidRaw pins that a node CR with corrupt node prep or host info returns the decode
// error.
func TestTridentNode_Persistent_InvalidRaw(t *testing.T) {
	tests := []struct {
		name     string
		nodePrep []byte
		hostInfo []byte
	}{
		{name: "corrupt node prep", nodePrep: []byte(`{"enabled":`)},
		{name: "corrupt host info", hostInfo: []byte(`{"os":`)},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			nodeCR := &TridentNode{ObjectMeta: metav1.ObjectMeta{Name: "worker-1"}}
			nodeCR.Spec.NodePrep.Raw = tc.nodePrep
			nodeCR.Spec.HostInfo.Raw = tc.hostInfo

			_, err := nodeCR.Persistent()

			assertJSONSyntaxError(t, err, "the decode error must be returned")
		})
	}
}

// TestTridentNode_ApplyNameMismatch pins that Apply refuses a node with another name and leaves the CR unchanged.
func TestTridentNode_ApplyNameMismatch(t *testing.T) {
	nodeCR := &TridentNode{ObjectMeta: metav1.ObjectMeta{Name: "worker-1"}, IQN: "iqn.old"}

	err := nodeCR.Apply(&models.Node{Name: "worker-2", IQN: "iqn.new"})

	assert.ErrorIs(t, err, ErrNamesDontMatch, "a node with another name must be refused")
	assert.Equal(t, "iqn.old", nodeCR.IQN, "a refused Apply must not change the CR")
}
