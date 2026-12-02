// Copyright 2025 NetApp, Inc. All Rights Reserved.

package cmd

import (
	"archive/zip"
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	mathrand "math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"

	"github.com/netapp/trident/config"
	mockK8sClient "github.com/netapp/trident/mocks/mock_cli/mock_k8s_client"
	tridentv1 "github.com/netapp/trident/persistent_store/crd/apis/netapp/v1"
	fakeTridentClient "github.com/netapp/trident/persistent_store/crd/client/clientset/versioned/fake"
)

const (
	testLogContent = "test log content"
	testNodeName   = "test-node"
	testPodName    = "test-pod"
)

var logTestMutex sync.RWMutex

func mockExecKubernetesCLI() func() {
	original := execKubernetesCLI
	execKubernetesCLI = func(args ...string) ([]byte, error) {
		return []byte("mock output"), nil
	}
	return func() { execKubernetesCLI = original }
}

func withLogTestMode(t *testing.T, fn func()) {
	t.Helper()

	logTestMutex.Lock()
	defer logTestMutex.Unlock()

	// Save original state
	originalLogType := logType
	originalArchive := archive
	originalNode := node
	originalSidecars := sidecars
	originalOperatingMode := OperatingMode
	originalZipWriter := zipWriter
	originalLogErrors := logErrors
	originalGetLogs := getLogs
	originalTridentPodName := TridentPodName
	originalTridentPodNamespace := TridentPodNamespace
	originalTridentOperatorPodName := tridentOperatorPodName
	originalTridentOperatorPodNamespace := tridentOperatorPodNamespace
	originalPrevious := previous
	originalZipFileName := zipFileName
	originalDebug := Debug
	originalExecKubernetesCLI := execKubernetesCLI
	originalCRDClientset := crdClientset
	originalK8sClient := k8sClient

	defer func() {
		previous = originalPrevious
		zipFileName = originalZipFileName
		Debug = originalDebug
		execKubernetesCLI = originalExecKubernetesCLI
		crdClientset = originalCRDClientset
		k8sClient = originalK8sClient
		logType = originalLogType
		archive = originalArchive
		node = originalNode
		sidecars = originalSidecars
		OperatingMode = originalOperatingMode
		zipWriter = originalZipWriter
		logErrors = originalLogErrors
		getLogs = originalGetLogs
		TridentPodName = originalTridentPodName
		TridentPodNamespace = originalTridentPodNamespace
		tridentOperatorPodName = originalTridentOperatorPodName
		tridentOperatorPodNamespace = originalTridentOperatorPodNamespace
	}()

	fn()
}

func TestCheckValidLog(t *testing.T) {
	tests := []struct {
		logType     string
		expectError bool
	}{
		{logTypeTrident, false},
		{logTypeTridentACP, false},
		{logTypeAuto, false},
		{logTypeAll, false},
		{logTypeTridentOperator, false},
		{"invalid", true},
		{"", true},
	}

	for _, tt := range tests {
		t.Run(tt.logType+"_log", func(t *testing.T) {
			withLogTestMode(t, func() {
				logType = tt.logType
				err := checkValidLog()

				if tt.expectError {
					assert.Error(t, err)
					assert.Contains(t, err.Error(), "is not a valid Trident log")
				} else {
					assert.NoError(t, err)
				}
			})
		})
	}
}

func TestWriteLogs(t *testing.T) {
	tests := []struct {
		archive bool
	}{
		{false},
		{true},
	}

	for _, tt := range tests {
		mode := "console"
		if tt.archive {
			mode = "archive"
		}
		t.Run(mode, func(t *testing.T) {
			withLogTestMode(t, func() {
				archive = tt.archive
				logEntry := []byte(testLogContent)

				if tt.archive {
					var buf bytes.Buffer
					zipFileName = "test-archive.zip"
					zipWriter = zip.NewWriter(&buf)
					defer zipWriter.Close()
				}

				oldStdout := os.Stdout
				r, w, _ := os.Pipe()
				os.Stdout = w

				err := writeLogs("test-log", logEntry)
				w.Close()
				os.Stdout = oldStdout

				var outputBuf bytes.Buffer
				io.Copy(&outputBuf, r)
				output := outputBuf.String()

				assert.NoError(t, err)
				if tt.archive {
					assert.Contains(t, output, "Wrote")
					assert.Contains(t, output, "archive file")
				} else {
					assert.Contains(t, output, "test-log log:")
					assert.Contains(t, output, testLogContent)
				}
			})
		})
	}
}

func TestArchiveLogs(t *testing.T) {
	tests := []struct {
		name        string
		logType     string
		expectError bool
		setupMocks  func() func()
	}{
		{"auto_converts_to_all", logTypeAuto, false, nil},
		{"trident_type", logTypeTrident, false, nil},
		{"all_type", logTypeAll, false, nil},
		{"error_writing_errors", logTypeAuto, true, func() func() {
			getLogs = func() error {
				logErrors = []byte("test error")
				return errors.New("test error")
			}
			return func() { getLogs = nil }
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			withLogTestMode(t, func() {
				var mockCleanup func()
				if tt.setupMocks != nil {
					mockCleanup = tt.setupMocks()
					defer mockCleanup()
				} else {
					getLogs = func() error { return nil }
				}

				logType = tt.logType
				archive = true

				tmpDir, err := os.MkdirTemp("", "logs-test-")
				require.NoError(t, err)
				defer os.RemoveAll(tmpDir)

				oldDir, _ := os.Getwd()
				os.Chdir(tmpDir)
				defer os.Chdir(oldDir)

				err = archiveLogs()

				if tt.expectError && tt.name == "error_writing_errors" {
					assert.NoError(t, err)
					files, _ := filepath.Glob("support-*.zip")
					assert.NotEmpty(t, files, "Archive file should be created even with errors")
				} else if tt.expectError {
					assert.Error(t, err)
				} else {
					assert.NoError(t, err)
					files, _ := filepath.Glob("support-*.zip")
					assert.NotEmpty(t, files, "Archive file should be created")

					if tt.logType == logTypeAuto {
						assert.Equal(t, logTypeAll, logType)
						assert.True(t, previous)
						assert.True(t, sidecars)
					}
				}
			})
		})
	}
}

func TestConsoleLogs(t *testing.T) {
	tests := []struct {
		name          string
		getLogsError  error
		logErrors     []byte
		expectError   bool
		expectMessage string
	}{
		{"success", nil, nil, false, ""},
		{"error_only", errors.New("test error"), nil, true, "test error"},
		{"error_with_logs", errors.New("test error"), []byte("log error"), true, "test error. log error"},
		{"logs_only", nil, []byte("log error"), false, ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			withLogTestMode(t, func() {
				getLogs = func() error {
					logErrors = tt.logErrors
					return tt.getLogsError
				}

				err := consoleLogs()

				if tt.expectError {
					assert.Error(t, err)
					if tt.expectMessage != "" {
						assert.Contains(t, err.Error(), tt.expectMessage)
					}
				} else {
					assert.NoError(t, err)
				}
			})
		})
	}
}

func TestLogRetrieval(t *testing.T) {
	tests := []struct {
		testType    string
		logName     string
		sidecars    bool
		nodeName    string
		expectError bool
		setupFunc   func()
	}{
		{"trident_current", logNameTrident, false, "", false, nil},
		{"trident_previous", logNameTridentPrevious, false, "", false, nil},
		{"acp_current", logNameTridentACP, false, "", false, nil},
		{"acp_previous", logNameTridentACPPrevious, false, "", false, nil},
		{"trident_with_sidecars", logNameTrident, true, "", false, func() {
			originalListTridentSidecars := listTridentSidecars
			listTridentSidecars = func(podName, namespace string) ([]string, error) {
				return []string{"sidecar1", "sidecar2"}, nil
			}
			t.Cleanup(func() { listTridentSidecars = originalListTridentSidecars })
		}},
		{"trident_sidecar_list_error", logNameTrident, true, "", true, func() {
			originalListTridentSidecars := listTridentSidecars
			listTridentSidecars = func(podName, namespace string) ([]string, error) {
				return nil, errors.New("sidecar list error")
			}
			t.Cleanup(func() { listTridentSidecars = originalListTridentSidecars })
		}},

		// Node logs with errors
		{"node_get_error", logNameNode, false, testNodeName, true, func() {
			originalGetTridentNode := getTridentNode
			getTridentNode = func(nodeName, namespace string) (string, error) {
				return "", errors.New("node get error")
			}
			t.Cleanup(func() { getTridentNode = originalGetTridentNode })
		}},
		{"trident_debug_mode", logNameTrident, false, "", false, func() {
			originalDebug := Debug
			Debug = true
			t.Cleanup(func() { Debug = originalDebug })
		}},

		// Node logs
		{"node_current", logNameNode, false, testNodeName, false, func() {
			originalGetTridentNode := getTridentNode
			getTridentNode = func(nodeName, namespace string) (string, error) {
				return testPodName, nil
			}
			t.Cleanup(func() { getTridentNode = originalGetTridentNode })
		}},
		{"node_previous", logNameNodePrevious, false, testNodeName, false, func() {
			originalGetTridentNode := getTridentNode
			getTridentNode = func(nodeName, namespace string) (string, error) {
				return testPodName, nil
			}
			t.Cleanup(func() { getTridentNode = originalGetTridentNode })
		}},
		{"node_invalid", "invalid", false, testNodeName, true, func() {
			originalGetTridentNode := getTridentNode
			getTridentNode = func(nodeName, namespace string) (string, error) {
				return testPodName, nil
			}
			t.Cleanup(func() { getTridentNode = originalGetTridentNode })
		}},

		// All node logs
		{"all_nodes_current", logNameNode, false, "", false, func() {
			originalListTridentNodes := listTridentNodes
			listTridentNodes = func(namespace string) (map[string]string, error) {
				return map[string]string{"node1": "pod1", "node2": "pod2"}, nil
			}
			t.Cleanup(func() { listTridentNodes = originalListTridentNodes })
		}},
		{"all_nodes_previous", logNameNodePrevious, false, "", false, func() {
			originalListTridentNodes := listTridentNodes
			listTridentNodes = func(namespace string) (map[string]string, error) {
				return map[string]string{"node1": "pod1", "node2": "pod2"}, nil
			}
			t.Cleanup(func() { listTridentNodes = originalListTridentNodes })
		}},
		{"all_nodes_invalid", "invalid", false, "", true, func() {
			originalListTridentNodes := listTridentNodes
			listTridentNodes = func(namespace string) (map[string]string, error) {
				return map[string]string{"node1": "pod1", "node2": "pod2"}, nil
			}
			t.Cleanup(func() { listTridentNodes = originalListTridentNodes })
		}},

		// Operator logs
		{"operator_current", logNameTridentOperator, false, "", false, nil},
		{"operator_previous", logNameTridentOperatorPrevious, false, "", false, nil},
		{"operator_invalid", "invalid", false, "", true, nil},
	}

	for _, tt := range tests {
		t.Run(tt.testType, func(t *testing.T) {
			withLogTestMode(t, func() {
				archive = false
				sidecars = tt.sidecars

				// Setup globals
				TridentPodName = testPodName
				TridentPodNamespace = "test-namespace"
				tridentOperatorPodName = testPodName
				tridentOperatorPodNamespace = "test-namespace"

				if tt.setupFunc != nil {
					tt.setupFunc()
				}

				if !strings.Contains(tt.testType, "invalid") && tt.testType != "trident_exec_error" {
					restoreMock := mockExecKubernetesCLI()
					defer restoreMock()
				}

				// Capture stdout
				oldStdout := os.Stdout
				_, w, _ := os.Pipe()
				os.Stdout = w

				var err error
				switch {
				case strings.Contains(tt.testType, "trident"):
					err = getTridentLogs(tt.logName)
				case strings.Contains(tt.testType, "node") && tt.nodeName != "":
					err = getNodeLogs(tt.logName, tt.nodeName)
				case strings.Contains(tt.testType, "all_nodes"):
					err = getAllNodeLogs(tt.logName)
				case strings.Contains(tt.testType, "operator"):
					err = getTridentOperatorLogs(tt.logName)
				}

				w.Close()
				os.Stdout = oldStdout

				if tt.expectError {
					assert.Error(t, err)
				} else {
					assert.NoError(t, err)
				}
			})
		})
	}
}

func TestAppendError(t *testing.T) {
	tests := []struct {
		oldErrors []byte
		newError  []byte
		expected  string
	}{
		{[]byte{}, []byte("new error"), "new error"},
		{[]byte("old error"), []byte("new error"), "old error. new error"},
		{[]byte("old error."), []byte("new error"), "old error. new error"},
		{[]byte("old error  "), []byte("new error"), "old error. new error"},
		{[]byte("  old error.  "), []byte("  new error  "), "old error.   new error  "},
		{[]byte("existing"), []byte(""), "existing. "},
	}

	for i, tt := range tests {
		t.Run(fmt.Sprintf("case_%d", i), func(t *testing.T) {
			result := appendError(tt.oldErrors, tt.newError)
			assert.Equal(t, tt.expected, string(result))
		})
	}
}

func TestAppendErrorf(t *testing.T) {
	tests := []struct {
		oldErrors    []byte
		formatString string
		args         []interface{}
		expected     string
	}{
		{[]byte{}, "error: %s", []interface{}{"test"}, "error: test"},
		{[]byte("old error"), "new error: %d", []interface{}{123}, "old error. new error: 123"},
		{[]byte{}, "error %s: %d", []interface{}{"test", 456}, "error test: 456"},
		{[]byte("existing"), "%s %s", []interface{}{"new", "format"}, "existing. new format"},
		{[]byte("test"), "%v", []interface{}{nil}, "test. <nil>"},
	}

	for i, tt := range tests {
		t.Run(fmt.Sprintf("case_%d", i), func(t *testing.T) {
			result := appendErrorf(tt.oldErrors, tt.formatString, tt.args...)
			assert.Equal(t, tt.expected, string(result))
		})
	}
}

func TestLogsCommandRunE(t *testing.T) {
	tests := []struct {
		logType     string
		archive     bool
		expectError bool
	}{
		{logTypeAuto, false, false},
		{logTypeAuto, true, false},
		{logTypeTrident, false, false},
		{logTypeTrident, true, false},
		{"invalid", false, true},
		{"invalid", true, true},
	}

	for _, tt := range tests {
		mode := "console"
		if tt.archive {
			mode = "archive"
		}
		t.Run(tt.logType+"_"+mode, func(t *testing.T) {
			withLogTestMode(t, func() {
				logType = tt.logType
				archive = tt.archive

				getLogs = func() error {
					return nil
				}

				if tt.archive {
					tmpDir, err := os.MkdirTemp("", "logs-test-")
					require.NoError(t, err)
					defer os.RemoveAll(tmpDir)

					oldDir, _ := os.Getwd()
					os.Chdir(tmpDir)
					defer os.Chdir(oldDir)
				}

				err := logsCmd.RunE(logsCmd, []string{})

				if tt.expectError {
					assert.Error(t, err)
				} else {
					assert.NoError(t, err)
				}
			})
		})
	}
}

// failingLogWriter is an io.Writer whose every write fails.
type failingLogWriter struct{}

func (failingLogWriter) Write([]byte) (int, error) { return 0, errors.New("disk full") }

// newFailingZipWriter returns a zip writer whose buffered output has already hit a write error,
// so every later Create fails as well.
func newFailingZipWriter(t *testing.T) *zip.Writer {
	t.Helper()
	zw := zip.NewWriter(failingLogWriter{})
	_, err := zw.Create("prime")
	require.NoError(t, err, "the first zip entry must be buffered without touching the writer")
	require.Error(t, zw.Flush(), "flushing into a failing writer must fail")
	return zw
}

// captureLogStdout returns what fn prints to os.Stdout.
func captureLogStdout(t *testing.T, fn func()) string {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "stdout")
	require.NoError(t, err, "the stdout capture file must be created")

	originalStdout := os.Stdout
	t.Cleanup(func() { os.Stdout = originalStdout })
	os.Stdout = f

	fn()

	os.Stdout = originalStdout
	require.NoError(t, f.Close(), "the stdout capture file must close")
	out, err := os.ReadFile(f.Name())
	require.NoError(t, err, "the captured stdout must be readable")
	return string(out)
}

// zipEntryContent returns every entry of the closed zip archive in buf, keyed by entry name.
func zipEntryContent(t *testing.T, buf *bytes.Buffer) map[string]string {
	t.Helper()
	reader, err := zip.NewReader(bytes.NewReader(buf.Bytes()), int64(buf.Len()))
	require.NoError(t, err, "the archive must be a readable zip file")
	entries := make(map[string]string, len(reader.File))
	for _, f := range reader.File {
		rc, err := f.Open()
		require.NoError(t, err, "zip entry %s must open", f.Name)
		content, err := io.ReadAll(rc)
		require.NoError(t, err, "zip entry %s must be readable", f.Name)
		require.NoError(t, rc.Close(), "zip entry %s must close", f.Name)
		entries[f.Name] = string(content)
	}
	return entries
}

// errorContainsFn returns an assert.ErrorAssertionFunc that requires an error whose text
// contains the given fragment of the product's message.
func errorContainsFn(fragment string) assert.ErrorAssertionFunc {
	return func(t assert.TestingT, err error, msgAndArgs ...interface{}) bool {
		return assert.ErrorContains(t, err, fragment, msgAndArgs...)
	}
}

// stubExecKubernetesCLI makes the Kubernetes CLI echo its arguments, or fail with them.
func stubExecKubernetesCLI(fail bool) {
	execKubernetesCLI = func(args ...string) ([]byte, error) {
		if fail {
			return []byte("exec failed: " + strings.Join(args, " ")), errors.New("exec failed")
		}
		return []byte(strings.Join(args, " ")), nil
	}
}

// logResourceScenarios are shared by the CR and core resource collectors, which all list,
// then run get/describe for each item and write the output to the archive.
var logResourceScenarios = []struct {
	name            string
	present         bool
	listErr         bool
	execErr         bool
	writeErr        bool
	assertErr       assert.ErrorAssertionFunc
	expectEntries   bool
	expectOutput    string
	expectLogErrors string
}{
	{name: "ResourcesPresent", present: true, assertErr: assert.NoError, expectEntries: true},
	{name: "NoResources", assertErr: assert.NoError, expectOutput: "not present"},
	{name: "ListError", listErr: true, assertErr: errorContainsFn("error listing")},
	{name: "ExecError", present: true, execErr: true, assertErr: assert.NoError, expectLogErrors: "exec failed"},
	{
		name:            "WriteLogsError",
		present:         true,
		writeErr:        true,
		assertErr:       assert.NoError,
		expectLogErrors: "could not write log",
	},
}

// runLogResourceScenario runs one resource collector into a fresh archive and returns what it
// printed, the archive entries it wrote, and its error.
func runLogResourceScenario(
	t *testing.T, getAll func(string) error, logName string, execErr, writeErr bool,
) (output string, entries map[string]string, err error) {
	t.Helper()

	archive = true
	logErrors = nil
	stubExecKubernetesCLI(execErr)

	var buf bytes.Buffer
	if writeErr {
		zipWriter = newFailingZipWriter(t)
	} else {
		zipWriter = zip.NewWriter(&buf)
	}

	output = captureLogStdout(t, func() { err = getAll(logName) })

	if !writeErr {
		require.NoError(t, zipWriter.Close(), "the archive must close cleanly")
		entries = zipEntryContent(t, &buf)
	}
	return output, entries, err
}

// TestGetAllTridentCRLogs pins that each Trident CR collector writes the get and describe
// output of every CR, in its own namespace, to the archive, and records exec and write failures.
func TestGetAllTridentCRLogs(t *testing.T) {
	resources := []struct {
		name   string
		kind   string
		newObj func(metav1.ObjectMeta) runtime.Object
		getAll func(string) error
	}{
		{
			name:   logNameTridentBackendConfig,
			newObj: func(m metav1.ObjectMeta) runtime.Object { return &tridentv1.TridentBackendConfig{ObjectMeta: m} },
			getAll: getAllTridentBackendConfigs,
			kind:   "tridentbackendconfig",
		},
		{
			name: logNameTridentActionMirrorUpdate,
			newObj: func(m metav1.ObjectMeta) runtime.Object {
				return &tridentv1.TridentActionMirrorUpdate{ObjectMeta: m}
			},
			getAll: getAllTridentActionMirrorUpdates,
			kind:   "tridentactionmirrorupdate",
		},
		{
			name: logNameTridentActionSnapshotRestore,
			newObj: func(m metav1.ObjectMeta) runtime.Object {
				return &tridentv1.TridentActionSnapshotRestore{ObjectMeta: m}
			},
			getAll: getAllTridentActionSnapshotRestores,
			kind:   "tridentactionsnapshotrestore",
		},
		{
			name:   logNameTridentVolumeMove,
			newObj: func(m metav1.ObjectMeta) runtime.Object { return &tridentv1.TridentVolumeMove{ObjectMeta: m} },
			getAll: getAllTridentVolumeMoves,
			kind:   "tridentvolumemoves",
		},
		{
			name:   logNameTridentBackend,
			newObj: func(m metav1.ObjectMeta) runtime.Object { return &tridentv1.TridentBackend{ObjectMeta: m} },
			getAll: getAllTridentBackends,
			kind:   "tridentbackend",
		},
		{
			name: logNameTridentMirrorRelationship,
			newObj: func(m metav1.ObjectMeta) runtime.Object {
				return &tridentv1.TridentMirrorRelationship{ObjectMeta: m}
			},
			getAll: getAllTridentMirrorRelationships,
			kind:   "tridentmirrorrelationship",
		},
		{
			name:   logNameTridentNode,
			newObj: func(m metav1.ObjectMeta) runtime.Object { return &tridentv1.TridentNode{ObjectMeta: m} },
			getAll: getAllTridentNodes,
			kind:   "tridentnode",
		},
		{
			name:   logNameTridentSnapshotInfo,
			newObj: func(m metav1.ObjectMeta) runtime.Object { return &tridentv1.TridentSnapshotInfo{ObjectMeta: m} },
			getAll: getAllTridentSnapshotInfos,
			kind:   "tridentsnapshotinfo",
		},
		{
			name:   logNameTridentSnapshot,
			newObj: func(m metav1.ObjectMeta) runtime.Object { return &tridentv1.TridentSnapshot{ObjectMeta: m} },
			getAll: getAllTridentSnapshots,
			kind:   "tridentsnapshot",
		},
		{
			name:   logNameTridentStorageClass,
			newObj: func(m metav1.ObjectMeta) runtime.Object { return &tridentv1.TridentStorageClass{ObjectMeta: m} },
			getAll: getAllTridentStorageClasses,
			kind:   "tridentstorageclass",
		},
		{
			name:   logNameTridentTransaction,
			newObj: func(m metav1.ObjectMeta) runtime.Object { return &tridentv1.TridentTransaction{ObjectMeta: m} },
			getAll: getAllTridentTransactions,
			kind:   "tridenttransaction",
		},
		{
			name:   logNameTridentVersion,
			newObj: func(m metav1.ObjectMeta) runtime.Object { return &tridentv1.TridentVersion{ObjectMeta: m} },
			getAll: getAllTridentVersions,
			kind:   "tridentversion",
		},
		{
			name: logNameTridentVolumePublication,
			newObj: func(m metav1.ObjectMeta) runtime.Object {
				return &tridentv1.TridentVolumePublication{ObjectMeta: m}
			},
			getAll: getAllTridentVolumePublications,
			kind:   "tridentvolumepublication",
		},
		{
			name: logNameTridentVolumeReference,
			newObj: func(m metav1.ObjectMeta) runtime.Object {
				return &tridentv1.TridentVolumeReference{ObjectMeta: m}
			},
			getAll: getAllTridentVolumeReferences,
			kind:   "tridentvolumereference",
		},
		{
			name:   logNameTridentVolume,
			newObj: func(m metav1.ObjectMeta) runtime.Object { return &tridentv1.TridentVolume{ObjectMeta: m} },
			getAll: getAllTridentVolumes,
			kind:   "tridentvolume",
		},
	}

	const objName = "cr-1"

	for _, res := range resources {
		for _, tt := range logResourceScenarios {
			t.Run(res.name+"/"+tt.name, func(t *testing.T) {
				withLogTestMode(t, func() {
					var objects []runtime.Object
					if tt.present {
						objects = append(objects, res.newObj(metav1.ObjectMeta{Name: objName, Namespace: "trident"}))
					}
					clientset := fakeTridentClient.NewSimpleClientset(objects...)
					if tt.listErr {
						clientset.PrependReactor("list", "*",
							func(k8stesting.Action) (bool, runtime.Object, error) {
								return true, nil, errors.New("list error")
							})
					}
					crdClientset = clientset

					output, entries, err := runLogResourceScenario(t, res.getAll, res.name, tt.execErr, tt.writeErr)

					tt.assertErr(t, err, "only a failed list is returned as an error")
					if tt.expectEntries {
						getName, describeName := res.name+"/get-"+objName, res.name+"/describe-"+objName
						assert.Equal(t, map[string]string{
							getName:      "get " + res.kind + " " + objName + " -o yaml -n trident",
							describeName: "describe " + res.kind + " " + objName + " -n trident",
						}, entries, "the archive must hold the get and describe output of the CR in its namespace")
					} else if !tt.writeErr {
						assert.Empty(t, entries, "nothing is archived when no CR was collected")
					}
					if tt.expectOutput != "" {
						assert.Contains(t, output, tt.expectOutput, "a missing resource type must be reported")
					}
					if tt.expectLogErrors != "" {
						assert.Contains(t, string(logErrors), tt.expectLogErrors, "the failure must be recorded")
					} else {
						assert.Empty(t, logErrors, "no failure may be recorded")
					}
				})
			})
		}
	}
}

// TestGetAllKubernetesResourceLogs pins that each Kubernetes resource collector writes the get
// and describe output of every resource to the archive, with -n only for namespaced kinds, and
// records exec and write failures.
func TestGetAllKubernetesResourceLogs(t *testing.T) {
	meta := metav1.ObjectMeta{Name: "res-1", Namespace: "default"}

	resources := []struct {
		name       string
		kind       string
		namespaced bool
		expect     func(m *mockK8sClient.MockKubernetesClient, present bool, err error)
		getAll     func(string) error
	}{
		{
			name: logNamePersistentVolume,
			expect: func(m *mockK8sClient.MockKubernetesClient, present bool, err error) {
				var items []v1.PersistentVolume
				if present {
					items = []v1.PersistentVolume{{ObjectMeta: meta}}
				}
				m.EXPECT().GetPersistentVolumes().Return(items, err).Times(1)
			},
			getAll: getAllPersistentVolumes,
			kind:   "pv",
		},
		{
			name: logNamePersistentVolumeClaim,
			expect: func(m *mockK8sClient.MockKubernetesClient, present bool, err error) {
				var items []v1.PersistentVolumeClaim
				if present {
					items = []v1.PersistentVolumeClaim{{ObjectMeta: meta}}
				}
				m.EXPECT().GetPersistentVolumeClaims(true).Return(items, err).Times(1)
			},
			getAll:     getAllPersistentVolumeClaims,
			kind:       "pvc",
			namespaced: true,
		},
		{
			name: logNameVolumeSnapshotClass,
			expect: func(m *mockK8sClient.MockKubernetesClient, present bool, err error) {
				var items []snapshotv1.VolumeSnapshotClass
				if present {
					items = []snapshotv1.VolumeSnapshotClass{{ObjectMeta: meta}}
				}
				m.EXPECT().GetVolumeSnapshotClasses().Return(items, err).Times(1)
			},
			getAll: getAllVolumeSnapshotClasses,
			kind:   "volumesnapshotclass",
		},
		{
			name: logNameVolumeSnapshotContent,
			expect: func(m *mockK8sClient.MockKubernetesClient, present bool, err error) {
				var items []snapshotv1.VolumeSnapshotContent
				if present {
					items = []snapshotv1.VolumeSnapshotContent{{ObjectMeta: meta}}
				}
				m.EXPECT().GetVolumeSnapshotContents().Return(items, err).Times(1)
			},
			getAll: getAllVolumeSnapshotContents,
			kind:   "volumesnapshotcontent",
		},
		{
			name: logNameVolumeSnapshot,
			expect: func(m *mockK8sClient.MockKubernetesClient, present bool, err error) {
				var items []snapshotv1.VolumeSnapshot
				if present {
					items = []snapshotv1.VolumeSnapshot{{ObjectMeta: meta}}
				}
				m.EXPECT().GetVolumeSnapshots(true).Return(items, err).Times(1)
			},
			getAll:     getAllVolumeSnapshots,
			kind:       "volumesnapshot",
			namespaced: true,
		},
	}

	for _, res := range resources {
		for _, tt := range logResourceScenarios {
			t.Run(res.name+"/"+tt.name, func(t *testing.T) {
				withLogTestMode(t, func() {
					ctrl := gomock.NewController(t)
					defer ctrl.Finish()

					mockK8s := mockK8sClient.NewMockKubernetesClient(ctrl)
					var listErr error
					if tt.listErr {
						listErr = errors.New("list error")
					}
					res.expect(mockK8s, tt.present, listErr)
					k8sClient = mockK8s

					output, entries, err := runLogResourceScenario(t, res.getAll, res.name, tt.execErr, tt.writeErr)

					tt.assertErr(t, err, "only a failed list is returned as an error")
					if tt.expectEntries {
						nsArg := ""
						if res.namespaced {
							nsArg = " -n " + meta.Namespace
						}
						getName, describeName := res.name+"/get-"+meta.Name, res.name+"/describe-"+meta.Name
						assert.Equal(t, map[string]string{
							getName:      "get " + res.kind + " " + meta.Name + " -o yaml" + nsArg,
							describeName: "describe " + res.kind + " " + meta.Name + nsArg,
						}, entries, "the archive must hold the get and describe output of the resource")
					} else if !tt.writeErr {
						assert.Empty(t, entries, "nothing is archived when no resource was collected")
					}
					if tt.expectOutput != "" {
						assert.Contains(t, output, tt.expectOutput, "a missing resource type must be reported")
					}
					if tt.expectLogErrors != "" {
						assert.Contains(t, string(logErrors), tt.expectLogErrors, "the failure must be recorded")
					} else {
						assert.Empty(t, logErrors, "no failure may be recorded")
					}
				})
			})
		}
	}
}

// TestGetAllTridentResourcesAndOtherResources pins that the CR and Kubernetes resource sweeps
// run every collector and record each collector's list failure instead of stopping.
func TestGetAllTridentResourcesAndOtherResources(t *testing.T) {
	tests := []struct {
		name            string
		listErr         bool
		expectLogErrors []string
	}{
		{
			name: "NothingPresent",
		},
		{
			name:    "ListErrorsCollected",
			listErr: true,
			expectLogErrors: []string{
				"error retrieving TridentBackendConfig logs",
				"error retrieving TridentActionMirrorUpdate logs",
				"error retrieving TridentActionSnapshotRestore logs",
				"error retrieving TridentVolumeMove logs",
				"error retrieving TridentBackend logs",
				"error retrieving TridentMirrorRelationship logs",
				"error retrieving TridentNode logs",
				"error retrieving TridentSnapshotInfo logs",
				"error retrieving TridentSnapshot logs",
				"error retrieving TridentStorageClass logs",
				"error retrieving TridentTransaction logs",
				"error retrieving TridentVersion logs",
				"error retrieving TridentVolumePublication logs",
				"error retrieving TridentVolumeReference logs",
				"error retrieving TridentVolume logs",
				"error retrieving PersistentVolume logs",
				"error retrieving PersistentVolumeClaim logs",
				"error retrieving VolumeSnapshotClass logs",
				"error retrieving VolumeSnapshotContent logs",
				"error retrieving VolumeSnapshot logs",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			withLogTestMode(t, func() {
				ctrl := gomock.NewController(t)
				defer ctrl.Finish()

				var listErr error
				if tt.listErr {
					listErr = errors.New("list error")
				}

				clientset := fakeTridentClient.NewSimpleClientset()
				clientset.PrependReactor("list", "*", func(k8stesting.Action) (bool, runtime.Object, error) {
					return listErr != nil, nil, listErr
				})
				crdClientset = clientset

				mockK8s := mockK8sClient.NewMockKubernetesClient(ctrl)
				mockK8s.EXPECT().GetPersistentVolumes().Return(nil, listErr).Times(1)
				mockK8s.EXPECT().GetPersistentVolumeClaims(true).Return(nil, listErr).Times(1)
				mockK8s.EXPECT().GetVolumeSnapshotClasses().Return(nil, listErr).Times(1)
				mockK8s.EXPECT().GetVolumeSnapshotContents().Return(nil, listErr).Times(1)
				mockK8s.EXPECT().GetVolumeSnapshots(true).Return(nil, listErr).Times(1)
				k8sClient = mockK8s

				archive = true
				logErrors = nil
				zipWriter = zip.NewWriter(io.Discard)
				stubExecKubernetesCLI(false)

				output := captureLogStdout(t, func() {
					getAllTridentResources()
					getOtherResources()
				})

				if len(tt.expectLogErrors) == 0 {
					assert.Empty(t, logErrors, "an empty cluster must not record any failure")
					assert.Contains(t, output, "resources of type 'TridentVolume' not present",
						"the CR sweep must report the missing TridentVolumes")
					assert.Contains(t, output, "resources of type 'PersistentVolume' not present",
						"the Kubernetes sweep must report the missing PersistentVolumes")
				}
				for _, expected := range tt.expectLogErrors {
					assert.Contains(t, string(logErrors), expected, "every collector's list failure must be recorded")
				}
			})
		})
	}
}

// TestLogRetrievalCollectsErrors pins that the controller, node and operator log collectors
// record exec and archive write failures of the main and sidecar containers, and return the
// errors the product does not swallow.
func TestLogRetrievalCollectsErrors(t *testing.T) {
	tests := []struct {
		name            string
		run             func() error
		execErr         bool
		writeErr        bool
		sidecarErr      error
		nodeErr         error
		assertErr       assert.ErrorAssertionFunc
		expectLogErrors string
	}{
		{
			name:            "TridentExecError",
			run:             func() error { return getTridentLogs(logNameTrident) },
			execErr:         true,
			assertErr:       errorContainsFn("exec failed"),
			expectLogErrors: "exec failed: logs test-pod -n test-namespace -c sidecar1",
		},
		{
			name:            "TridentWriteError",
			run:             func() error { return getTridentLogs(logNameTridentPrevious) },
			writeErr:        true,
			assertErr:       errorContainsFn("disk full"),
			expectLogErrors: "could not write log trident-controller-previous-sidecar-sidecar1",
		},
		{
			name:            "NodeExecError",
			run:             func() error { return getNodeLogs(logNameNode, testNodeName) },
			execErr:         true,
			assertErr:       assert.NoError,
			expectLogErrors: "exec failed: logs node-pod -n test-namespace -c sidecar1",
		},
		{
			name:            "NodeWriteError",
			run:             func() error { return getNodeLogs(logNameNodePrevious, testNodeName) },
			writeErr:        true,
			assertErr:       assert.NoError,
			expectLogErrors: "could not write log trident-node-test-node-previous-sidecar-sidecar1",
		},
		{
			name:       "NodeSidecarListError",
			run:        func() error { return getNodeLogs(logNameNode, testNodeName) },
			sidecarErr: errors.New("sidecar list error"),
			assertErr:  errorContainsFn("error listing trident sidecar containers"),
		},
		{
			name:            "AllNodesExecError",
			run:             func() error { return getAllNodeLogs(logNameNode) },
			execErr:         true,
			assertErr:       assert.NoError,
			expectLogErrors: "exec failed: logs node-pod -n test-namespace -c sidecar1",
		},
		{
			name:            "AllNodesWriteError",
			run:             func() error { return getAllNodeLogs(logNameNodePrevious) },
			writeErr:        true,
			assertErr:       assert.NoError,
			expectLogErrors: "could not write log trident-node-test-node-previous-sidecar-sidecar1",
		},
		{
			name:      "AllNodesListError",
			run:       func() error { return getAllNodeLogs(logNameNode) },
			nodeErr:   errors.New("node list error"),
			assertErr: errorContainsFn("error listing trident node pods"),
		},
		{
			name:       "AllNodesSidecarListError",
			run:        func() error { return getAllNodeLogs(logNameNode) },
			sidecarErr: errors.New("sidecar list error"),
			assertErr:  errorContainsFn("error listing trident sidecar containers"),
		},
		{
			name:      "InvalidTridentLog",
			run:       func() error { return getTridentLogs("invalid") },
			assertErr: errorContainsFn("is not a valid Trident log"),
		},
		{
			name:            "OperatorExecError",
			run:             func() error { return getTridentOperatorLogs(logNameTridentOperator) },
			execErr:         true,
			assertErr:       errorContainsFn("exec failed"),
			expectLogErrors: "exec failed: logs test-pod -n test-namespace -c trident-operator",
		},
		{
			name:            "OperatorWriteError",
			run:             func() error { return getTridentOperatorLogs(logNameTridentOperatorPrevious) },
			writeErr:        true,
			assertErr:       errorContainsFn("disk full"),
			expectLogErrors: "could not write log trident-operator-previous",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			withLogTestMode(t, func() {
				originalListTridentSidecars := listTridentSidecars
				originalGetTridentNode := getTridentNode
				originalListTridentNodes := listTridentNodes
				t.Cleanup(func() {
					listTridentSidecars = originalListTridentSidecars
					getTridentNode = originalGetTridentNode
					listTridentNodes = originalListTridentNodes
				})

				listTridentSidecars = func(podName, namespace string) ([]string, error) {
					return []string{"sidecar1"}, tt.sidecarErr
				}
				getTridentNode = func(nodeName, namespace string) (string, error) {
					return "node-pod", nil
				}
				listTridentNodes = func(namespace string) (map[string]string, error) {
					return map[string]string{testNodeName: "node-pod"}, tt.nodeErr
				}

				TridentPodName = testPodName
				TridentPodNamespace = "test-namespace"
				tridentOperatorPodName = testPodName
				tridentOperatorPodNamespace = "test-namespace"
				sidecars = true
				Debug = true
				archive = true
				logErrors = nil
				stubExecKubernetesCLI(tt.execErr)
				if tt.writeErr {
					zipWriter = newFailingZipWriter(t)
				} else {
					zipWriter = zip.NewWriter(io.Discard)
				}

				var err error
				captureLogStdout(t, func() { err = tt.run() })

				tt.assertErr(t, err, "the collector must return only the errors it does not record")
				if tt.expectLogErrors != "" {
					assert.Contains(t, string(logErrors), tt.expectLogErrors,
						"the exec or write failure must be recorded with the failing container")
				}
			})
		})
	}
}

// TestWriteLogsArchiveError pins that writeLogs returns the error of an archive entry it cannot
// create.
func TestWriteLogsArchiveError(t *testing.T) {
	withLogTestMode(t, func() {
		archive = true
		zipWriter = newFailingZipWriter(t)

		assert.ErrorContains(t, writeLogs("test-log", []byte(testLogContent)), "disk full",
			"the archive writer's failure must be returned")
	})
}

// TestArchiveLogsFailsWhenArchiveCannotBeCreated pins that archiveLogs returns the error of
// creating its archive file and collects no logs when that file cannot be created.
func TestArchiveLogsFailsWhenArchiveCannotBeCreated(t *testing.T) {
	withLogTestMode(t, func() {
		getLogsCalled := false
		getLogs = func() error {
			getLogsCalled = true
			return nil
		}
		logType = logTypeTrident

		t.Chdir(t.TempDir())
		// archiveLogs names the archive after the current second. A directory on every name it can
		// pick while the test runs makes the create fail on any platform and for any user.
		start := time.Now()
		for i := 0; i < 5; i++ {
			name := start.Add(time.Duration(i) * time.Second).Format(archiveFilenameFormat)
			require.NoError(t, os.Mkdir(name, 0o755), "the directory squatting on %s must be created", name)
		}

		err := archiveLogs()

		var pathErr *fs.PathError
		require.ErrorAs(t, err, &pathErr, "the archive file create error must be returned")
		assert.Equal(t, zipFileName, pathErr.Path, "the error must be about the archive file archiveLogs named")
		assert.False(t, getLogsCalled, "no logs may be collected without an archive file")
	})
}

// incompressibleLog returns a log too large and too random to fit in a zip writer's buffers, so writing it reaches
// the underlying writer.
func incompressibleLog() []byte {
	data := make([]byte, 1<<18)
	rng := mathrand.New(mathrand.NewPCG(1, 2))
	for i := range data {
		data[i] = byte(rng.Uint32())
	}
	return data
}

// TestWriteLogsArchiveEntryWriteError pins that writeLogs returns the error of writing a log into its archive entry
// and does not report the log as written.
func TestWriteLogsArchiveEntryWriteError(t *testing.T) {
	withLogTestMode(t, func() {
		archive = true
		zipWriter = zip.NewWriter(failingLogWriter{})

		var err error
		output := captureLogStdout(t, func() { err = writeLogs("trident-main", incompressibleLog()) })
		assert.ErrorContains(t, err, "disk full", "the archive entry's write failure must be returned")
		assert.NotContains(t, output, "Wrote trident-main log", "a failed write must not be reported as written")
	})
}

// TestArchiveLogsErrorsEntryFailures pins that archiveLogs returns the error when the collected log errors cannot
// be added to the archive, whether the errors entry cannot be created or cannot be written.
func TestArchiveLogsErrorsEntryFailures(t *testing.T) {
	tests := []struct {
		name      string
		logErrs   []byte
		newWriter func(t *testing.T) *zip.Writer
	}{
		{
			name:    "errors entry cannot be created",
			logErrs: []byte("could not get logs for trident-main"),
			newWriter: func(t *testing.T) *zip.Writer {
				return newFailingZipWriter(t)
			},
		},
		{
			name:    "errors entry cannot be written",
			logErrs: incompressibleLog(),
			newWriter: func(*testing.T) *zip.Writer {
				return zip.NewWriter(failingLogWriter{})
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			withLogTestMode(t, func() {
				t.Chdir(t.TempDir())
				logType = logTypeTrident
				getLogs = func() error {
					// The archive writer fails from here on, as on a full disk during collection.
					zipWriter = tc.newWriter(t)
					logErrors = tc.logErrs
					return nil
				}

				var err error
				output := captureLogStdout(t, func() { err = archiveLogs() })
				assert.ErrorContains(t, err, "disk full", "the errors entry failure must be returned")
				assert.NotContains(t, output, "Wrote errors log", "a failed errors entry must not be reported")
			})
		})
	}
}

// TestGetLogs pins that getLogs collects the current and, with previous, the previous logs of
// the containers each log type selects, collects the resources only for "all", and records the
// failures it does not return.
func TestGetLogs(t *testing.T) {
	const (
		namespace         = "test-namespace"
		nodePod           = "node-pod"
		operatorPod       = "operator-pod"
		operatorNamespace = "operator-ns"
	)
	controllerLog := func(prev bool) string {
		return fmt.Sprintf("logs %s -n %s -c %s --previous=%v", testPodName, namespace, config.ContainerTrident, prev)
	}
	nodeLog := func(prev bool) string {
		return fmt.Sprintf("logs %s -n %s -c %s --previous=%v", nodePod, namespace, config.ContainerTrident, prev)
	}
	operatorLog := func(prev bool) string {
		return fmt.Sprintf("logs %s -n %s -c %s --previous=%v",
			operatorPod, operatorNamespace, config.OperatorContainerName, prev)
	}
	nodeEntry := "trident-node-" + testNodeName

	tests := []struct {
		name            string
		operatingMode   string
		logType         string
		node            string
		previous        bool
		execErr         bool
		nodeListErr     error
		assertErr       assert.ErrorAssertionFunc
		expectEntries   map[string]string
		expectLogErrors []string
		expectResources bool
	}{
		{
			name:          "NotTunnelMode",
			operatingMode: ModeDirect,
			logType:       logTypeTrident,
			assertErr:     errorContainsFn("only supports Trident running in a Kubernetes pod"),
		},
		{
			name:      "TridentCurrentAndPrevious",
			logType:   logTypeTrident,
			previous:  true,
			assertErr: assert.NoError,
			expectEntries: map[string]string{
				logNameTrident:         controllerLog(false),
				logNameTridentPrevious: controllerLog(true),
			},
		},
		{
			name:      "TridentNodeCurrentAndPrevious",
			logType:   logTypeAuto,
			node:      testNodeName,
			previous:  true,
			assertErr: assert.NoError,
			expectEntries: map[string]string{
				nodeEntry:               nodeLog(false),
				nodeEntry + "-previous": nodeLog(true),
			},
		},
		{
			name:      "ACPExecErrors",
			logType:   logTypeTridentACP,
			previous:  true,
			execErr:   true,
			assertErr: assert.NoError,
			expectLogErrors: []string{
				"error retrieving ACP logs from running container",
				"error retrieving ACP logs from previously running container",
			},
		},
		{
			name:      "AllNodes",
			logType:   logTypeAll,
			previous:  true,
			assertErr: assert.NoError,
			expectEntries: map[string]string{
				logNameTrident:          controllerLog(false),
				logNameTridentPrevious:  controllerLog(true),
				nodeEntry:               nodeLog(false),
				nodeEntry + "-previous": nodeLog(true),
			},
			expectResources: true,
		},
		{
			name:      "AllSingleNode",
			logType:   logTypeAll,
			node:      testNodeName,
			previous:  true,
			assertErr: assert.NoError,
			expectEntries: map[string]string{
				logNameTrident:          controllerLog(false),
				logNameTridentPrevious:  controllerLog(true),
				nodeEntry:               nodeLog(false),
				nodeEntry + "-previous": nodeLog(true),
			},
			expectResources: true,
		},
		{
			name:        "AllErrors",
			logType:     logTypeAll,
			previous:    true,
			execErr:     true,
			nodeListErr: errors.New("node list error"),
			assertErr:   assert.NoError,
			expectLogErrors: []string{
				"error retrieving trident logs from running container",
				"error retrieving auxiliary logs",
				"error retrieving trident logs from previously running container",
				"error retrieving previous trident container logs",
			},
			expectResources: true,
		},
		{
			name:      "OperatorCurrentAndPrevious",
			logType:   logTypeTridentOperator,
			previous:  true,
			assertErr: assert.NoError,
			expectEntries: map[string]string{
				logNameTridentOperator:         operatorLog(false),
				logNameTridentOperatorPrevious: operatorLog(true),
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			withLogTestMode(t, func() {
				originalGetTridentNode := getTridentNode
				originalListTridentNodes := listTridentNodes
				originalGetAllTridentResources := getAllTridentResources
				originalGetOtherResources := getOtherResources
				t.Cleanup(func() {
					getTridentNode = originalGetTridentNode
					listTridentNodes = originalListTridentNodes
					getAllTridentResources = originalGetAllTridentResources
					getOtherResources = originalGetOtherResources
				})

				getTridentNode = func(nodeName, namespace string) (string, error) { return nodePod, nil }
				listTridentNodes = func(namespace string) (map[string]string, error) {
					return map[string]string{testNodeName: nodePod}, tt.nodeListErr
				}
				resourcesCollected := false
				getAllTridentResources = func() { resourcesCollected = true }
				getOtherResources = func() {}

				OperatingMode = ModeTunnel
				if tt.operatingMode != "" {
					OperatingMode = tt.operatingMode
				}
				TridentPodName = testPodName
				TridentPodNamespace = namespace
				tridentOperatorPodName = operatorPod
				tridentOperatorPodNamespace = operatorNamespace
				logType = tt.logType
				node = tt.node
				previous = tt.previous
				sidecars = false
				archive = true
				logErrors = nil
				stubExecKubernetesCLI(tt.execErr)

				var buf bytes.Buffer
				zipWriter = zip.NewWriter(&buf)

				var err error
				captureLogStdout(t, func() { err = getLogs() })

				tt.assertErr(t, err, "getLogs must fail only outside tunnel mode")
				if err != nil {
					return
				}
				assert.Equal(t, tt.expectResources, resourcesCollected, "resources are collected only for \"all\"")

				require.NoError(t, zipWriter.Close(), "the archive must close cleanly")
				entries := zipEntryContent(t, &buf)
				if tt.expectEntries != nil {
					assert.Equal(t, tt.expectEntries, entries,
						"each selected container's current and previous logs must be archived")
				} else {
					assert.Empty(t, entries, "nothing may be archived when every exec fails")
				}
				for _, expected := range tt.expectLogErrors {
					assert.Contains(t, string(logErrors), expected, "every failed collection must be recorded")
				}
			})
		})
	}
}

// logsHelperProcessEnv carries the stdout the fake Kubernetes CLI process prints.
const logsHelperProcessEnv = "TRIDENT_LOGS_TEST_HELPER_STDOUT"

// TestLogsHelperProcess is not a test: it is the fake Kubernetes CLI process that
// withLogsHelperProcessCLI starts. It prints logsHelperProcessEnv and exits.
func TestLogsHelperProcess(t *testing.T) {
	stdout, ok := os.LookupEnv(logsHelperProcessEnv)
	if !ok {
		return
	}
	fmt.Fprint(os.Stdout, stdout)
	os.Exit(0)
}

// withLogsHelperProcessCLI makes execKubernetesCLIRaw run this test binary as a fake Kubernetes
// CLI that prints stdout, and returns the arguments of every call. getTridentOperatorPod calls
// Run on the *exec.Cmd the seam returns and is not itself replaceable, so the only way to feed
// it output is a child process; re-running this binary keeps that portable and off the network.
func withLogsHelperProcessCLI(t *testing.T, stdout string) *[][]string {
	t.Helper()
	var calls [][]string
	prev := execKubernetesCLIRaw
	execKubernetesCLIRaw = func(args ...string) *exec.Cmd {
		calls = append(calls, args)
		cmd := exec.Command(os.Args[0], "-test.run=^TestLogsHelperProcess$")
		cmd.Env = append(os.Environ(), logsHelperProcessEnv+"="+stdout)
		return cmd
	}
	t.Cleanup(func() { execKubernetesCLIRaw = prev })
	return &calls
}

// TestLogsCmdPersistentPreRunE pins that the logs command's pre-run returns client and discovery
// errors, looks up the operator pod for "all" and "trident-operator", ignores a missing operator
// only for "all", and leaves no stale operator pod behind.
func TestLogsCmdPersistentPreRunE(t *testing.T) {
	const (
		noOperatorPods = `{"items":[]}`
		oneOperatorPod = `{"items":[{"metadata":{"name":"operator-pod","namespace":"operator-ns"}}]}`
	)

	tests := []struct {
		name               string
		server             string
		logType            string
		initErr            error
		cliLookups         int
		operatorPods       string
		assertErr          assert.ErrorAssertionFunc
		wantOperatorLookup bool
		wantOperatorPod    string
		wantOperatorNS     string
	}{
		{
			name:      "InitClientsError",
			server:    "http://localhost:8000",
			logType:   logTypeTrident,
			initErr:   errors.New("init failed"),
			assertErr: errorContainsFn("init failed"),
		},
		{
			name:      "DirectModeTrident",
			server:    "http://localhost:8000",
			logType:   logTypeTrident,
			assertErr: assert.NoError,
		},
		{
			name:               "DirectModeAllIgnoresMissingOperator",
			server:             "http://localhost:8000",
			logType:            logTypeAll,
			operatorPods:       noOperatorPods,
			assertErr:          assert.NoError,
			wantOperatorLookup: true,
		},
		{
			name:               "DirectModeAllFindsOperator",
			server:             "http://localhost:8000",
			logType:            logTypeAll,
			operatorPods:       oneOperatorPod,
			assertErr:          assert.NoError,
			wantOperatorLookup: true,
			wantOperatorPod:    "operator-pod",
			wantOperatorNS:     "operator-ns",
		},
		{
			name:               "DirectModeOperatorPodMissing",
			server:             "http://localhost:8000",
			logType:            logTypeTridentOperator,
			operatorPods:       noOperatorPods,
			assertErr:          errorContainsFn("could not find a Trident operator pod"),
			wantOperatorLookup: true,
		},
		{
			name:               "DirectModeOperatorFound",
			server:             "http://localhost:8000",
			logType:            logTypeTridentOperator,
			operatorPods:       oneOperatorPod,
			assertErr:          assert.NoError,
			wantOperatorLookup: true,
			wantOperatorPod:    "operator-pod",
			wantOperatorNS:     "operator-ns",
		},
		{
			name:       "OperatorModeDiscoveryFails",
			logType:    logTypeTridentOperator,
			cliLookups: 2,
			assertErr:  errorContainsFn("unable to discover operating mode for the operator"),
		},
		{
			name:       "TridentDiscoveryFails",
			logType:    logTypeTrident,
			cliLookups: 1,
			assertErr:  errorContainsFn("could not find the Kubernetes CLI"),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			withLogTestMode(t, func() {
				originalServer := Server
				originalInitClients := initClientsFunc
				originalAutosupportCollector := AutosupportCollector
				t.Cleanup(func() {
					Server = originalServer
					initClientsFunc = originalInitClients
					AutosupportCollector = originalAutosupportCollector
				})

				t.Setenv("TRIDENT_SERVER", "")
				calls := withLogsHelperProcessCLI(t, tt.operatorPods)
				mockCmd := withMockCommand(t)
				for i := 0; i < tt.cliLookups; i++ {
					expectKubernetesCLIUnavailable(mockCmd)
				}

				Server = tt.server
				logType = tt.logType
				initClientsFunc = func() error { return tt.initErr }
				tridentOperatorPodName = "stale-pod"
				tridentOperatorPodNamespace = "stale-ns"

				err := logsCmd.PersistentPreRunE(logsCmd, []string{})

				tt.assertErr(t, err, "the pre-run must return the client, discovery or operator lookup error")
				var wantCalls [][]string
				if tt.wantOperatorLookup {
					wantCalls = [][]string{{
						"get", "pod", "--all-namespaces", "-l", TridentOperatorLabel, "-o=json",
						"--field-selector=status.phase=Running",
					}}
				}
				assert.Equal(t, wantCalls, *calls, "only \"all\" and \"trident-operator\" look up the operator pod")
				assert.Equal(t, tt.wantOperatorPod, tridentOperatorPodName,
					"the operator pod name must be the one found, or empty")
				assert.Equal(t, tt.wantOperatorNS, tridentOperatorPodNamespace,
					"the operator pod namespace must be the one found, or empty")
			})
		})
	}
}
