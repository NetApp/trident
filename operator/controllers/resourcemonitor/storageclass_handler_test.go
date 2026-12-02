// Copyright 2025 NetApp, Inc. All Rights Reserved.

package resourcemonitor

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"

	"github.com/netapp/trident/config"
	"github.com/netapp/trident/operator/clients"
	netappv1 "github.com/netapp/trident/operator/crd/apis/netapp/v1"
	"github.com/netapp/trident/operator/crd/client/clientset/versioned"
)

func TestShouldManageStorageClass(t *testing.T) {
	handler := &StorageClassHandler{
		driverHandler: NewFsxStorageDriverHandler(),
	}

	tests := []struct {
		name     string
		sc       *storagev1.StorageClass
		expected bool
	}{
		{
			name: "valid FSxN StorageClass",
			sc: &storagev1.StorageClass{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-sc",
				},
				Provisioner: TridentCSIProvisioner,
				Parameters: map[string]string{
					FSxFilesystemIDParam:   "fs-123456789",
					StorageDriverNameParam: config.OntapNASStorageDriverName,
					CredentialsNameParam:   "arn:aws:secretsmanager:us-west-2:123:secret:test",
				},
			},
			expected: true,
		},
		{
			name: "missing fsxFilesystemID",
			sc: &storagev1.StorageClass{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-sc",
				},
				Provisioner: TridentCSIProvisioner,
				Parameters: map[string]string{
					StorageDriverNameParam: config.OntapNASStorageDriverName,
					CredentialsNameParam:   "arn:aws:secretsmanager:us-west-2:123:secret:test",
				},
			},
			expected: false,
		},
		{
			name: "missing storageDriverName",
			sc: &storagev1.StorageClass{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-sc",
				},
				Provisioner: TridentCSIProvisioner,
				Parameters: map[string]string{
					FSxFilesystemIDParam: "fs-123456789",
					CredentialsNameParam: "arn:aws:secretsmanager:us-west-2:123:secret:test",
				},
			},
			expected: false,
		},
		{
			name: "missing credentialsName",
			sc: &storagev1.StorageClass{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-sc",
				},
				Provisioner: TridentCSIProvisioner,
				Parameters: map[string]string{
					FSxFilesystemIDParam:   "fs-123456789",
					StorageDriverNameParam: config.OntapNASStorageDriverName,
				},
			},
			expected: false,
		},
		{
			name: "wrong provisioner",
			sc: &storagev1.StorageClass{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-sc",
				},
				Provisioner: "kubernetes.io/aws-ebs",
				Parameters: map[string]string{
					FSxFilesystemIDParam:   "fs-123456789",
					StorageDriverNameParam: config.OntapNASStorageDriverName,
					CredentialsNameParam:   "arn:aws:secretsmanager:us-west-2:123:secret:test",
				},
			},
			expected: false,
		},
		{
			name: "nil parameters",
			sc: &storagev1.StorageClass{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-sc",
				},
				Provisioner: TridentCSIProvisioner,
				Parameters:  nil,
			},
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := handler.shouldManageStorageClass(tt.sc)
			if result != tt.expected {
				t.Errorf("shouldManageStorageClass() = %v, want %v", result, tt.expected)
			}
		})
	}
}

func TestHasRelevantChanges(t *testing.T) {
	handler := &StorageClassHandler{
		driverHandler: NewFsxStorageDriverHandler(),
	}

	tests := []struct {
		name     string
		oldSC    *storagev1.StorageClass
		newSC    *storagev1.StorageClass
		expected bool
	}{
		{
			name: "no changes",
			oldSC: &storagev1.StorageClass{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-sc",
				},
				Parameters: map[string]string{
					"key1": "value1",
				},
			},
			newSC: &storagev1.StorageClass{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-sc",
				},
				Parameters: map[string]string{
					"key1": "value1",
				},
			},
			expected: false,
		},
		{
			name: "parameter changed",
			oldSC: &storagev1.StorageClass{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-sc",
				},
				Parameters: map[string]string{
					"useREST":   "false",
					"aggregate": "aggr1",
				},
			},
			newSC: &storagev1.StorageClass{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-sc",
				},
				Parameters: map[string]string{
					"useREST":   "true",
					"aggregate": "aggr1",
				},
			},
			expected: false,
		},
		{
			name: "additionalFsxNFileSystemID annotation changed",
			oldSC: &storagev1.StorageClass{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-sc",
					Annotations: map[string]string{
						AdditionalFsxNFileSystemIDAnnotation: `["fs-111"]`,
					},
				},
				Parameters: map[string]string{
					"key1": "value1",
				},
			},
			newSC: &storagev1.StorageClass{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-sc",
					Annotations: map[string]string{
						AdditionalFsxNFileSystemIDAnnotation: `["fs-111", "fs-222"]`,
					},
				},
				Parameters: map[string]string{
					"key1": "value1",
				},
			},
			expected: true,
		},
		{
			name: "unrelated annotation changed",
			oldSC: &storagev1.StorageClass{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-sc",
					Annotations: map[string]string{
						"unrelated": "old-value",
					},
				},
				Parameters: map[string]string{
					"useREST": "true",
				},
			},
			newSC: &storagev1.StorageClass{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-sc",
					Annotations: map[string]string{
						"unrelated": "new-value",
					},
				},
				Parameters: map[string]string{
					"useREST": "true",
				},
			},
			expected: false,
		},
		{
			name: "unrelated parameter changed",
			oldSC: &storagev1.StorageClass{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-sc",
				},
				Parameters: map[string]string{
					"useREST":      "true",
					"unrelatedKey": "value1",
				},
			},
			newSC: &storagev1.StorageClass{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-sc",
				},
				Parameters: map[string]string{
					"useREST":      "true",
					"unrelatedKey": "value2",
				},
			},
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := handler.hasRelevantChanges(tt.oldSC, tt.newSC)
			if result != tt.expected {
				t.Errorf("hasRelevantChanges() = %v, want %v", result, tt.expected)
			}
		})
	}
}

func TestGetTridentConfiguratorName(t *testing.T) {
	handler := &StorageClassHandler{
		driverHandler: NewFsxStorageDriverHandler(),
	}

	tests := []struct {
		name     string
		sc       *storagev1.StorageClass
		expected string
	}{
		{
			name: "with annotation",
			sc: &storagev1.StorageClass{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-sc",
					Annotations: map[string]string{
						TridentConfiguratorNameAnnotation: "custom-tconf-name",
					},
				},
			},
			expected: "custom-tconf-name",
		},
		{
			name: "without annotation",
			sc: &storagev1.StorageClass{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-sc",
				},
			},
			expected: "tconf-test-sc",
		},
		{
			name: "empty annotation",
			sc: &storagev1.StorageClass{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-sc",
					Annotations: map[string]string{
						TridentConfiguratorNameAnnotation: "",
					},
				},
			},
			expected: "tconf-test-sc",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := handler.getTridentConfiguratorName(tt.sc)
			if result != tt.expected {
				t.Errorf("getTridentConfiguratorName() = %v, want %v", result, tt.expected)
			}
		})
	}
}

func TestValidateStorageClass(t *testing.T) {
	handler := &StorageClassHandler{
		driverHandler: NewFsxStorageDriverHandler(),
	}

	tests := []struct {
		name      string
		sc        *storagev1.StorageClass
		expectErr bool
	}{
		{
			name: "valid StorageClass",
			sc: &storagev1.StorageClass{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-sc",
				},
				Parameters: map[string]string{
					FSxFilesystemIDParam:   "fs-123456789",
					StorageDriverNameParam: config.OntapNASStorageDriverName,
					CredentialsNameParam:   "arn:aws:secretsmanager:us-west-2:123:secret:test",
				},
			},
			expectErr: false,
		},
		{
			name: "nil parameters",
			sc: &storagev1.StorageClass{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-sc",
				},
				Parameters: nil,
			},
			expectErr: true,
		},
		{
			name: "missing fsxFilesystemID",
			sc: &storagev1.StorageClass{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-sc",
				},
				Parameters: map[string]string{
					StorageDriverNameParam: config.OntapNASStorageDriverName,
					CredentialsNameParam:   "arn:aws:secretsmanager:us-west-2:123:secret:test",
				},
			},
			expectErr: true,
		},
		{
			name: "empty fsxFilesystemID",
			sc: &storagev1.StorageClass{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-sc",
				},
				Parameters: map[string]string{
					FSxFilesystemIDParam:   "",
					StorageDriverNameParam: config.OntapNASStorageDriverName,
					CredentialsNameParam:   "arn:aws:secretsmanager:us-west-2:123:secret:test",
				},
			},
			expectErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := handler.validateStorageClass(tt.sc)
			if (err != nil) != tt.expectErr {
				t.Errorf("validateStorageClass() error = %v, expectErr %v", err, tt.expectErr)
			}
		})
	}
}

func TestMapsEqual(t *testing.T) {
	tests := []struct {
		name     string
		a        map[string]string
		b        map[string]string
		expected bool
	}{
		{
			name:     "both nil",
			a:        nil,
			b:        nil,
			expected: true,
		},
		{
			name:     "both empty",
			a:        map[string]string{},
			b:        map[string]string{},
			expected: true,
		},
		{
			name: "equal maps",
			a: map[string]string{
				"key1": "value1",
				"key2": "value2",
			},
			b: map[string]string{
				"key1": "value1",
				"key2": "value2",
			},
			expected: true,
		},
		{
			name: "different values",
			a: map[string]string{
				"key1": "value1",
			},
			b: map[string]string{
				"key1": "value2",
			},
			expected: false,
		},
		{
			name: "different keys",
			a: map[string]string{
				"key1": "value1",
			},
			b: map[string]string{
				"key2": "value1",
			},
			expected: false,
		},
		{
			name: "different lengths",
			a: map[string]string{
				"key1": "value1",
			},
			b: map[string]string{
				"key1": "value1",
				"key2": "value2",
			},
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := mapsEqual(tt.a, tt.b)
			if result != tt.expected {
				t.Errorf("mapsEqual() = %v, want %v", result, tt.expected)
			}
		})
	}
}

func TestAllSupportedDrivers(t *testing.T) {
	handler := &StorageClassHandler{
		driverHandler: NewFsxStorageDriverHandler(),
	}

	// Test all 5 supported ONTAP drivers
	supportedDrivers := []string{
		config.OntapNASStorageDriverName,
		config.OntapNASQtreeStorageDriverName,
		config.OntapNASFlexGroupStorageDriverName,
		config.OntapSANStorageDriverName,
		config.OntapSANEconomyStorageDriverName,
	}

	for _, driver := range supportedDrivers {
		t.Run(driver, func(t *testing.T) {
			sc := &storagev1.StorageClass{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-" + driver,
				},
				Provisioner: TridentCSIProvisioner,
				Parameters: map[string]string{
					FSxFilesystemIDParam:   "fs-123456789",
					StorageDriverNameParam: driver,
					CredentialsNameParam:   "arn:aws:secretsmanager:us-west-2:123:secret:test",
				},
			}

			// Test shouldManageStorageClass
			if !handler.shouldManageStorageClass(sc) {
				t.Errorf("shouldManageStorageClass() returned false for supported driver %s", driver)
			}

			// Test validateStorageClass
			if err := handler.validateStorageClass(sc); err != nil {
				t.Errorf("validateStorageClass() returned error for supported driver %s: %v", driver, err)
			}

			// Test buildAdditionalStoragePoolsValue
			if _, err := handler.buildAdditionalStoragePoolsValue(sc); err != nil {
				t.Errorf("buildAdditionalStoragePoolsValue() returned error for supported driver %s: %v", driver, err)
			}
		})
	}
}

func TestUnsupportedDrivers(t *testing.T) {
	handler := &StorageClassHandler{
		driverHandler: NewFsxStorageDriverHandler(),
	}

	// Test unsupported drivers
	unsupportedDrivers := []string{
		"ontap-nas-filesystem",
		config.SolidfireSANStorageDriverName,
		"eseries-iscsi",
		config.AzureNASStorageDriverName,
		config.GCNVNASStorageDriverName,
		"unknown-driver",
	}

	for _, driver := range unsupportedDrivers {
		t.Run(driver, func(t *testing.T) {
			sc := &storagev1.StorageClass{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-" + driver,
				},
				Provisioner: TridentCSIProvisioner,
				Parameters: map[string]string{
					FSxFilesystemIDParam:   "fs-123456789",
					StorageDriverNameParam: driver,
					CredentialsNameParam:   "arn:aws:secretsmanager:us-west-2:123:secret:test",
				},
			}

			// FSxN handler should still accept these (it doesn't validate driver type)
			// The validation only checks for required parameters, not driver compatibility
			// These would be accepted by shouldManageStorageClass() but may fail later
			// when TridentConfigurator tries to use an unsupported driver
			if !handler.shouldManageStorageClass(sc) {
				t.Errorf("shouldManageStorageClass() returned false for driver %s with all required params", driver)
			}

			// Validation should pass since all required parameters are present
			if err := handler.validateStorageClass(sc); err != nil {
				t.Errorf("validateStorageClass() returned error for driver %s: %v", driver, err)
			}

			// The handler will accept it, but the actual failure would occur when
			// Trident tries to create a backend with an unsupported driver
			t.Logf("Handler accepted unsupported driver %s (will fail in backend creation)", driver)
		})
	}
}

func TestDriverProtocolMapping(t *testing.T) {
	handler := &StorageClassHandler{
		driverHandler: NewFsxStorageDriverHandler(),
	}

	tests := []struct {
		driver           string
		expectedProtocol string // "nas" or "san"
	}{
		{config.OntapNASStorageDriverName, "nas"},
		{config.OntapNASQtreeStorageDriverName, "nas"},
		{config.OntapNASFlexGroupStorageDriverName, "nas"},
		{config.OntapSANStorageDriverName, "san"},
		{config.OntapSANEconomyStorageDriverName, "san"},
	}

	for _, tt := range tests {
		t.Run(tt.driver, func(t *testing.T) {
			sc := &storagev1.StorageClass{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-" + tt.driver,
				},
				Provisioner: TridentCSIProvisioner,
				Parameters: map[string]string{
					FSxFilesystemIDParam:   "fs-123456789",
					StorageDriverNameParam: tt.driver,
					CredentialsNameParam:   "arn:aws:secretsmanager:us-west-2:123:secret:test",
					"svmName":              "testSvm",
				},
			}

			// Build storage pools value which includes protocol
			poolsValue, err := handler.buildAdditionalStoragePoolsValue(sc)
			if err != nil {
				t.Errorf("buildAdditionalStoragePoolsValue() error for %s: %v", tt.driver, err)
				return
			}

			// Verify the pools value is not empty
			if poolsValue == "" {
				t.Errorf("buildAdditionalStoragePoolsValue() returned empty value for %s", tt.driver)
			}

			t.Logf("Driver %s generated pools value: %s", tt.driver, poolsValue)
		})
	}
}

const (
	scCollection    = "/apis/storage.k8s.io/v1/storageclasses"
	tconfCollection = "/apis/trident.netapp.io/v1/tridentconfigurators"
	testFsxID       = "fs-123456789"
	testCredentials = "arn:aws:secretsmanager:us-west-2:123:secret:test"
)

// fakeAPIServer is a minimal in-memory Kubernetes API server. The controller
// holds concrete clientsets, so tests point real clientsets at this server
// instead of using the generated fakes. Objects are stored as JSON keyed by
// their item path.
type fakeAPIServer struct {
	t           *testing.T
	mu          sync.Mutex
	objects     map[string][]byte
	collections map[string][2]string // path -> apiVersion, list kind
	failures    map[string]int       // "METHOD path" -> HTTP status
	calls       map[string]int
	server      *httptest.Server
}

func newFakeAPIServer(t *testing.T) *fakeAPIServer {
	t.Helper()
	s := &fakeAPIServer{
		t:       t,
		objects: map[string][]byte{},
		collections: map[string][2]string{
			scCollection:    {"storage.k8s.io/v1", "StorageClassList"},
			tconfCollection: {"trident.netapp.io/v1", "TridentConfiguratorList"},
		},
		failures: map[string]int{},
		calls:    map[string]int{},
	}
	s.server = httptest.NewServer(http.HandlerFunc(s.route))
	t.Cleanup(s.server.Close)
	return s
}

func (s *fakeAPIServer) restConfig() *rest.Config {
	return &rest.Config{
		Host:          s.server.URL,
		ContentConfig: rest.ContentConfig{ContentType: "application/json"},
		QPS:           -1,
	}
}

func (s *fakeAPIServer) put(path string, obj any) {
	s.t.Helper()
	raw, err := json.Marshal(obj)
	require.NoError(s.t, err, "a fixture object must marshal")
	s.mu.Lock()
	defer s.mu.Unlock()
	s.objects[path] = raw
}

func (s *fakeAPIServer) get(path string, into any) bool {
	s.t.Helper()
	s.mu.Lock()
	raw, ok := s.objects[path]
	s.mu.Unlock()
	if ok {
		require.NoError(s.t, json.Unmarshal(raw, into), "a stored object must unmarshal")
	}
	return ok
}

func (s *fakeAPIServer) fail(method, path string, code int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failures[method+" "+path] = code
}

func (s *fakeAPIServer) callCount(method, path string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls[method+" "+path]
}

func (s *fakeAPIServer) writeStatus(w http.ResponseWriter, code int, reason metav1.StatusReason) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	assert.NoError(s.t, json.NewEncoder(w).Encode(metav1.Status{
		TypeMeta: metav1.TypeMeta{Kind: "Status", APIVersion: "v1"},
		Status:   metav1.StatusFailure, Reason: reason, Code: int32(code), Message: string(reason),
	}), "the fake API server must encode its error status")
}

func (s *fakeAPIServer) writeJSON(w http.ResponseWriter, code int, raw []byte) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_, err := w.Write(raw)
	assert.NoError(s.t, err, "the fake API server must write its response")
}

// marshalAndWrite writes obj as a JSON response, or a 500 when it cannot be marshaled.
func (s *fakeAPIServer) marshalAndWrite(w http.ResponseWriter, code int, obj any) {
	raw, err := json.Marshal(obj)
	if !assert.NoError(s.t, err, "the fake API server must marshal its response") {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.writeJSON(w, code, raw)
}

// readBody reads the request body, answering 400 and returning false when it cannot.
func (s *fakeAPIServer) readBody(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	raw, err := io.ReadAll(r.Body)
	if !assert.NoError(s.t, err, "the fake API server must read the request body") {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return nil, false
	}
	return raw, true
}

func (s *fakeAPIServer) route(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimSuffix(r.URL.Path, "/status")
	key := r.Method + " " + r.URL.Path

	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls[key]++

	if code, ok := s.failures[key]; ok {
		s.writeStatus(w, code, metav1.StatusReasonInternalError)
		return
	}
	if r.URL.Query().Get("watch") == "true" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		return
	}

	switch r.Method {
	case http.MethodGet:
		if raw, ok := s.objects[path]; ok {
			s.writeJSON(w, http.StatusOK, raw)
			return
		}
		if meta, ok := s.collections[path]; ok {
			items := []json.RawMessage{}
			for p, raw := range s.objects {
				if strings.HasPrefix(p, path+"/") {
					items = append(items, raw)
				}
			}
			s.marshalAndWrite(w, http.StatusOK, map[string]any{
				"apiVersion": meta[0], "kind": meta[1], "metadata": map[string]any{}, "items": items,
			})
			return
		}
		s.writeStatus(w, http.StatusNotFound, metav1.StatusReasonNotFound)
	case http.MethodPost:
		raw, ok := s.readBody(w, r)
		if !ok {
			return
		}
		var obj metav1.PartialObjectMetadata
		if err := json.Unmarshal(raw, &obj); !assert.NoError(s.t, err, "a create body must be a Kubernetes object") {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		s.objects[path+"/"+obj.Name] = raw
		s.writeJSON(w, http.StatusCreated, raw)
	case http.MethodPut:
		if _, ok := s.objects[path]; !ok {
			s.writeStatus(w, http.StatusNotFound, metav1.StatusReasonNotFound)
			return
		}
		raw, ok := s.readBody(w, r)
		if !ok {
			return
		}
		s.objects[path] = raw
		s.writeJSON(w, http.StatusOK, raw)
	case http.MethodDelete:
		if _, ok := s.objects[path]; !ok {
			s.writeStatus(w, http.StatusNotFound, metav1.StatusReasonNotFound)
			return
		}
		delete(s.objects, path)
		s.marshalAndWrite(w, http.StatusOK, metav1.Status{
			TypeMeta: metav1.TypeMeta{Kind: "Status", APIVersion: "v1"}, Status: metav1.StatusSuccess,
		})
	default:
		s.writeStatus(w, http.StatusMethodNotAllowed, metav1.StatusReasonMethodNotAllowed)
	}
}

func newTestStorageClassHandler(t *testing.T) (*StorageClassHandler, *fakeAPIServer) {
	t.Helper()
	srv := newFakeAPIServer(t)
	kubeClient, err := kubernetes.NewForConfig(srv.restConfig())
	require.NoError(t, err, "a kube clientset must build from the fake server config")
	crdClient, err := versioned.NewForConfig(srv.restConfig())
	require.NoError(t, err, "a CRD clientset must build from the fake server config")

	c := &Controller{
		Clients:          &clients.Clients{KubeClient: kubeClient, CRDClient: crdClient},
		resourceHandlers: map[ResourceType]ResourceHandler{},
		workqueue:        workqueue.NewRateLimitingQueue(workqueue.DefaultControllerRateLimiter()),
	}
	t.Cleanup(c.workqueue.ShutDown)

	h, err := NewStorageClassHandler(c)
	require.NoError(t, err, "the handler must build against real clientsets")
	return h, srv
}

func fsxStorageClass(name string) *storagev1.StorageClass {
	return &storagev1.StorageClass{
		TypeMeta:    metav1.TypeMeta{Kind: "StorageClass", APIVersion: "storage.k8s.io/v1"},
		ObjectMeta:  metav1.ObjectMeta{Name: name},
		Provisioner: TridentCSIProvisioner,
		Parameters: map[string]string{
			FSxFilesystemIDParam:   testFsxID,
			StorageDriverNameParam: config.OntapNASStorageDriverName,
			CredentialsNameParam:   testCredentials,
		},
	}
}

func tconfFor(t *testing.T, h *StorageClassHandler, sc *storagev1.StorageClass) *netappv1.TridentConfigurator {
	t.Helper()
	spec, err := h.buildTridentConfiguratorSpec(sc)
	require.NoError(t, err, "the fixture class must build a configurator spec")
	return &netappv1.TridentConfigurator{
		TypeMeta:   metav1.TypeMeta{Kind: "TridentConfigurator", APIVersion: "trident.netapp.io/v1"},
		ObjectMeta: metav1.ObjectMeta{Name: "tconf-" + sc.Name, Labels: map[string]string{ScNameLabel: sc.Name}},
		Spec:       *spec,
	}
}

// errFragment returns an assertErr that requires an error carrying the product's own message fragment.
func errFragment(fragment string) assert.ErrorAssertionFunc {
	return func(t assert.TestingT, err error, msgAndArgs ...any) bool {
		return assert.ErrorContains(t, err, fragment, msgAndArgs...)
	}
}

// TestStorageClassHandler_Reconcile pins how a StorageClass work item is reconciled: the TridentConfigurator is
// created, updated or deleted to match the class, its status is mirrored onto the class annotations, and every
// API failure is reported.
func TestStorageClassHandler_Reconcile(t *testing.T) {
	const scName = "fsx-sc"
	scPath := scCollection + "/" + scName
	tconfPath := tconfCollection + "/tconf-" + scName

	storedSC := func(t *testing.T, srv *fakeAPIServer) *storagev1.StorageClass {
		t.Helper()
		sc := &storagev1.StorageClass{}
		require.True(t, srv.get(scPath, sc), "StorageClass must still exist")
		return sc
	}
	assertStatus := func(t *testing.T, srv *fakeAPIServer, status, message string) {
		t.Helper()
		annotations := storedSC(t, srv).Annotations
		assert.Equal(t, status, annotations[TridentConfiguratorStatusAnnotation], "the class must carry the status")
		assert.Contains(t, annotations[TridentConfiguratorMessageAnnotation], message,
			"the class must carry the status message")
		assert.Equal(t, "tconf-"+scName, annotations[TridentConfiguratorNameAnnotation],
			"the class must name its TridentConfigurator")
		assert.Equal(t, "true", annotations[TridentManagedAnnotation], "the class must be marked Trident-managed")
	}
	withTconf := func(mutate func(tconf *netappv1.TridentConfigurator)) func(
		t *testing.T, h *StorageClassHandler, srv *fakeAPIServer, sc *storagev1.StorageClass,
	) {
		return func(t *testing.T, h *StorageClassHandler, srv *fakeAPIServer, sc *storagev1.StorageClass) {
			tconf := tconfFor(t, h, sc)
			if mutate != nil {
				mutate(tconf)
			}
			srv.put(tconfPath, tconf)
		}
	}

	tests := []struct {
		name      string
		operation OperationType
		modify    func(sc *storagev1.StorageClass)
		setup     func(t *testing.T, h *StorageClassHandler, srv *fakeAPIServer, sc *storagev1.StorageClass)
		noSC      bool
		// object overrides the StorageClass the work item carries.
		object    runtime.Object
		assertErr assert.ErrorAssertionFunc
		check     func(t *testing.T, srv *fakeAPIServer)
	}{
		{
			name:      "creates a TridentConfigurator for a new StorageClass",
			operation: OperationAdd,
			modify: func(sc *storagev1.StorageClass) {
				sc.Annotations = map[string]string{AdditionalFsxNFileSystemIDAnnotation: `["fs-222"]`}
				sc.Parameters["svmName"] = "svm1"
				sc.Parameters["useREST"] = "true"
			},
			assertErr: assert.NoError,
			check: func(t *testing.T, srv *fakeAPIServer) {
				tconf := &netappv1.TridentConfigurator{}
				require.True(t, srv.get(tconfPath, tconf), "the TridentConfigurator must be created")
				assert.Equal(t, scName, tconf.Labels[ScNameLabel], "the configurator must be labeled with the class")
				assert.Equal(t, "resource-monitor", tconf.Labels[CreatedByLabel],
					"the configurator must be labeled as created by the resource monitor")
				assert.Contains(t, tconf.Finalizers, "trident.netapp.io/configuratorFinalizer",
					"the configurator must carry the finalizer")

				var spec map[string]any
				require.NoError(t, json.Unmarshal(tconf.Spec.Raw, &spec), "the configurator spec must be JSON")
				assert.Equal(t, testCredentials, spec["credentialsName"], "the spec must carry the credentials")
				assert.Equal(t, "true", spec["useREST"], "backend parameters must be passed through")
				assert.Len(t, spec["svms"], 2, "the spec must list the primary and the additional filesystem")

				assertStatus(t, srv, StatusPending, "Processing")
				assert.Equal(t,
					"trident-fsx-sc-fs-123456789-nfs:.*;trident-fsx-sc-fs-222-nfs:.*",
					storedSC(t, srv).Annotations[AdditionalStoragePoolsAnnotation],
					"the class must list one pool per filesystem")
			},
		},
		{
			name:      "propagates a successful TridentConfigurator status",
			operation: OperationUpdate,
			setup: withTconf(func(tconf *netappv1.TridentConfigurator) {
				tconf.Status.LastOperationStatus = string(netappv1.Success)
				tconf.Status.Message = "backends created"
			}),
			assertErr: assert.NoError,
			check: func(t *testing.T, srv *fakeAPIServer) {
				assertStatus(t, srv, StatusSuccess, "backends created")
				assert.Zero(t, srv.callCount(http.MethodPut, tconfPath), "an unchanged spec must not be rewritten")
			},
		},
		{
			name:      "propagates a failed TridentConfigurator status",
			operation: OperationUpdate,
			setup: withTconf(func(tconf *netappv1.TridentConfigurator) {
				tconf.Status.LastOperationStatus = string(netappv1.Failed)
				tconf.Status.Message = "bad credentials"
			}),
			assertErr: assert.NoError,
			check: func(t *testing.T, srv *fakeAPIServer) {
				assertStatus(t, srv, StatusFailed, "bad credentials")
			},
		},
		{
			name:      "propagates a processing TridentConfigurator status",
			operation: OperationUpdate,
			setup: withTconf(func(tconf *netappv1.TridentConfigurator) {
				tconf.Status.LastOperationStatus = string(netappv1.Processing)
				tconf.Status.Message = "working"
			}),
			assertErr: assert.NoError,
			check: func(t *testing.T, srv *fakeAPIServer) {
				assertStatus(t, srv, StatusPending, "working")
			},
		},
		{
			name:      "changed spec updates the TridentConfigurator and marks the class pending",
			operation: OperationUpdate,
			setup: withTconf(func(tconf *netappv1.TridentConfigurator) {
				tconf.Spec.Raw = []byte(`{"storageDriverName":"ontap-san"}`)
				tconf.Status.LastOperationStatus = string(netappv1.Success)
			}),
			assertErr: assert.NoError,
			check: func(t *testing.T, srv *fakeAPIServer) {
				assertStatus(t, srv, StatusPending, "Updating backend configuration")
				tconf := &netappv1.TridentConfigurator{}
				require.True(t, srv.get(tconfPath, tconf), "the TridentConfigurator must still exist")
				assert.Contains(t, string(tconf.Spec.Raw), config.OntapNASStorageDriverName,
					"the configurator spec must be rebuilt from the class")
			},
		},
		{
			name:      "validation failure is recorded on the class",
			operation: OperationAdd,
			modify:    func(sc *storagev1.StorageClass) { delete(sc.Parameters, CredentialsNameParam) },
			assertErr: assert.NoError,
			check: func(t *testing.T, srv *fakeAPIServer) {
				assertStatus(t, srv, StatusFailed, "Validation failed")
				assert.Zero(t, srv.callCount(http.MethodPost, tconfCollection),
					"an invalid class must not create a configurator")
			},
		},
		{
			name:      "stale pools annotation is removed when no filesystem is configured",
			operation: OperationAdd,
			modify: func(sc *storagev1.StorageClass) {
				delete(sc.Parameters, FSxFilesystemIDParam)
				sc.Annotations = map[string]string{AdditionalStoragePoolsAnnotation: "old:.*"}
			},
			assertErr: assert.NoError,
			check: func(t *testing.T, srv *fakeAPIServer) {
				assert.NotContains(t, storedSC(t, srv).Annotations, AdditionalStoragePoolsAnnotation,
					"a class without filesystems must lose its stale pools annotation")
				assertStatus(t, srv, StatusFailed, "Validation failed")
			},
		},
		{
			name:      "missing driver name fails pools and validation",
			operation: OperationAdd,
			modify:    func(sc *storagev1.StorageClass) { delete(sc.Parameters, StorageDriverNameParam) },
			assertErr: assert.NoError,
			check: func(t *testing.T, srv *fakeAPIServer) {
				assertStatus(t, srv, StatusFailed, "Validation failed")
			},
		},
		{
			name:      "unsupported driver cannot build a spec",
			operation: OperationAdd,
			modify:    func(sc *storagev1.StorageClass) { sc.Parameters[StorageDriverNameParam] = "solidfire-san" },
			assertErr: assert.NoError,
			check: func(t *testing.T, srv *fakeAPIServer) {
				assertStatus(t, srv, StatusFailed, "unsupported storage driver")
			},
		},
		{
			name:      "TridentConfigurator lookup fails",
			operation: OperationAdd,
			setup: func(_ *testing.T, _ *StorageClassHandler, srv *fakeAPIServer, _ *storagev1.StorageClass) {
				srv.fail(http.MethodGet, tconfPath, http.StatusInternalServerError)
			},
			assertErr: errFragment("failed to get TridentConfigurator"),
		},
		{
			name:      "TridentConfigurator create fails",
			operation: OperationAdd,
			setup: func(_ *testing.T, _ *StorageClassHandler, srv *fakeAPIServer, _ *storagev1.StorageClass) {
				srv.fail(http.MethodPost, tconfCollection, http.StatusInternalServerError)
			},
			assertErr: errFragment("failed to create TridentConfigurator"),
		},
		{
			name:      "TridentConfigurator update fails",
			operation: OperationUpdate,
			setup: func(t *testing.T, h *StorageClassHandler, srv *fakeAPIServer, sc *storagev1.StorageClass) {
				withTconf(func(tconf *netappv1.TridentConfigurator) { tconf.Spec.Raw = []byte(`{}`) })(t, h, srv, sc)
				srv.fail(http.MethodPut, tconfPath, http.StatusInternalServerError)
			},
			assertErr: errFragment("failed to update TridentConfigurator"),
		},
		{
			name:      "StorageClass read fails while syncing status",
			operation: OperationUpdate,
			setup: func(t *testing.T, h *StorageClassHandler, srv *fakeAPIServer, sc *storagev1.StorageClass) {
				withTconf(nil)(t, h, srv, sc)
				srv.fail(http.MethodGet, scPath, http.StatusInternalServerError)
			},
			assertErr: errFragment("failed to get StorageClass"),
		},
		{
			name:      "StorageClass write fails while syncing status",
			operation: OperationUpdate,
			setup: func(t *testing.T, h *StorageClassHandler, srv *fakeAPIServer, sc *storagev1.StorageClass) {
				withTconf(nil)(t, h, srv, sc)
				srv.fail(http.MethodPut, scPath, http.StatusInternalServerError)
			},
			assertErr: errFragment("failed to update StorageClass annotations"),
		},
		{
			name:      "StorageClass deleted before reconcile",
			operation: OperationAdd,
			noSC:      true,
			assertErr: assert.NoError,
			check: func(t *testing.T, srv *fakeAPIServer) {
				assert.True(t, srv.get(tconfPath, &netappv1.TridentConfigurator{}),
					"the add is still applied from the work item's object")
			},
		},
		{
			name:      "deletion removes the TridentConfigurator",
			operation: OperationDelete,
			setup:     withTconf(nil),
			assertErr: assert.NoError,
			check: func(t *testing.T, srv *fakeAPIServer) {
				assert.False(t, srv.get(tconfPath, &netappv1.TridentConfigurator{}),
					"deleting the class must delete its configurator")
			},
		},
		{
			name:      "deletion without a TridentConfigurator",
			operation: OperationDelete,
			assertErr: assert.NoError,
			check: func(t *testing.T, srv *fakeAPIServer) {
				assert.Zero(t, srv.callCount(http.MethodDelete, tconfPath),
					"a missing configurator must not be deleted")
			},
		},
		{
			name:      "deletion lookup fails",
			operation: OperationDelete,
			setup: func(_ *testing.T, _ *StorageClassHandler, srv *fakeAPIServer, _ *storagev1.StorageClass) {
				srv.fail(http.MethodGet, tconfPath, http.StatusInternalServerError)
			},
			assertErr: errFragment("failed to get TridentConfigurator"),
		},
		{
			name:      "deletion fails",
			operation: OperationDelete,
			setup: func(t *testing.T, h *StorageClassHandler, srv *fakeAPIServer, sc *storagev1.StorageClass) {
				withTconf(nil)(t, h, srv, sc)
				srv.fail(http.MethodDelete, tconfPath, http.StatusInternalServerError)
			},
			assertErr: errFragment("failed to delete TridentConfigurator"),
		},
		{
			name:      "unknown operation",
			operation: OperationType("Resync"),
			assertErr: errFragment("unknown operation"),
		},
		{
			name:      "work item without a StorageClass is rejected",
			operation: OperationAdd,
			object:    &netappv1.TridentConfigurator{},
			assertErr: errFragment("expected StorageClass"),
			check: func(t *testing.T, srv *fakeAPIServer) {
				assert.Zero(t, srv.callCount(http.MethodPost, tconfCollection),
					"a rejected work item must not create a configurator")
			},
		},
		{
			name:      "configurator is created even when the class status cannot be written",
			operation: OperationAdd,
			setup: func(_ *testing.T, _ *StorageClassHandler, srv *fakeAPIServer, _ *storagev1.StorageClass) {
				srv.fail(http.MethodPut, scPath, http.StatusInternalServerError)
			},
			assertErr: assert.NoError,
			check: func(t *testing.T, srv *fakeAPIServer) {
				assert.Equal(t, 1, srv.callCount(http.MethodPost, tconfCollection),
					"a class status write failure must not stop the configurator create")
			},
		},
		{
			name:      "changed spec is applied even when the Pending status cannot be written",
			operation: OperationUpdate,
			setup: func(t *testing.T, h *StorageClassHandler, srv *fakeAPIServer, sc *storagev1.StorageClass) {
				withTconf(func(tconf *netappv1.TridentConfigurator) {
					tconf.Spec.Raw = []byte(`{"credentialsName":"old-secret"}`)
				})(t, h, srv, sc)
				srv.fail(http.MethodPut, scPath, http.StatusInternalServerError)
			},
			assertErr: assert.NoError,
			check: func(t *testing.T, srv *fakeAPIServer) {
				assert.Equal(t, 1, srv.callCount(http.MethodPut, tconfPath),
					"a class status write failure must not stop the configurator update")
				tconf := &netappv1.TridentConfigurator{}
				require.True(t, srv.get(tconfPath, tconf), "the TridentConfigurator must still exist")
				assert.Contains(t, string(tconf.Spec.Raw), testCredentials, "the configurator must get the new spec")
			},
		},
		{
			name:      "user annotations on the class survive the status update",
			operation: OperationUpdate,
			modify: func(sc *storagev1.StorageClass) {
				sc.Annotations = map[string]string{"example.com/owner": "storage-team"}
			},
			setup: withTconf(func(tconf *netappv1.TridentConfigurator) {
				tconf.Status.LastOperationStatus = string(netappv1.Success)
				tconf.Status.Message = "backends created"
			}),
			assertErr: assert.NoError,
			check: func(t *testing.T, srv *fakeAPIServer) {
				assertStatus(t, srv, StatusSuccess, "backends created")
				assert.Equal(t, "storage-team", storedSC(t, srv).Annotations["example.com/owner"],
					"a user annotation on the class must survive the status update")
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h, srv := newTestStorageClassHandler(t)
			sc := fsxStorageClass(scName)
			if tc.modify != nil {
				tc.modify(sc)
			}
			if !tc.noSC {
				srv.put(scPath, sc)
			}
			if tc.setup != nil {
				tc.setup(t, h, srv, sc)
			}

			var obj runtime.Object = sc
			if tc.object != nil {
				obj = tc.object
			}
			err := h.Reconcile(&WorkItem{
				ResourceType: ResourceTypeStorageClass, Key: scName, Operation: tc.operation, Object: obj,
			})
			tc.assertErr(t, err, "the API responses must decide the reconcile outcome")
			if tc.check != nil {
				tc.check(t, srv)
			}
		})
	}
}

// TestUpdateAdditionalStoragePoolsAnnotation_Errors pins that a missing class is skipped and that read and write
// failures on the class are reported.
func TestUpdateAdditionalStoragePoolsAnnotation_Errors(t *testing.T) {
	tests := []struct {
		name      string
		inAPI     bool
		failVerb  string
		assertErr assert.ErrorAssertionFunc
	}{
		{name: "missing class is skipped", assertErr: assert.NoError},
		{
			name:      "class write fails",
			inAPI:     true,
			failVerb:  http.MethodPut,
			assertErr: errFragment("failed to update StorageClass annotations"),
		},
		{
			name:      "class read fails",
			inAPI:     true,
			failVerb:  http.MethodGet,
			assertErr: errFragment("failed to get StorageClass"),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h, srv := newTestStorageClassHandler(t)
			sc := fsxStorageClass("fsx-sc")
			scPath := scCollection + "/" + sc.Name
			if tc.inAPI {
				srv.put(scPath, sc)
			}
			if tc.failVerb != "" {
				srv.fail(tc.failVerb, scPath, http.StatusInternalServerError)
			}

			tc.assertErr(t, h.updateAdditionalStoragePoolsAnnotation(sc),
				"only a failed class read or write may be reported")
		})
	}
}

// TestStorageClassHandler_EventHandlers pins that only managed StorageClass events with relevant changes are
// queued, with the right operation and key, and that objects of the wrong type are ignored.
func TestStorageClassHandler_EventHandlers(t *testing.T) {
	managed := fsxStorageClass("managed")
	unmanaged := fsxStorageClass("unmanaged")
	unmanaged.Provisioner = "ebs.csi.aws.com"
	changed := managed.DeepCopy()
	changed.Annotations = map[string]string{AdditionalFsxNFileSystemIDAnnotation: "fs-222"}

	tests := []struct {
		name    string
		fire    func(h *StorageClassHandler)
		wantOp  OperationType
		wantKey string
	}{
		{
			name:   "add managed",
			fire:   func(h *StorageClassHandler) { h.addStorageClass(managed) },
			wantOp: OperationAdd, wantKey: "managed",
		},
		{name: "add unmanaged", fire: func(h *StorageClassHandler) { h.addStorageClass(unmanaged) }},
		{name: "add wrong type", fire: func(h *StorageClassHandler) { h.addStorageClass("not a class") }},
		{
			name:   "update with relevant change",
			fire:   func(h *StorageClassHandler) { h.updateStorageClass(managed, changed) },
			wantOp: OperationUpdate, wantKey: "managed",
		},
		{
			name: "update without relevant change",
			fire: func(h *StorageClassHandler) { h.updateStorageClass(managed, managed) },
		},
		{name: "update unmanaged", fire: func(h *StorageClassHandler) { h.updateStorageClass(unmanaged, unmanaged) }},
		{name: "update wrong old type", fire: func(h *StorageClassHandler) { h.updateStorageClass(1, managed) }},
		{name: "update wrong new type", fire: func(h *StorageClassHandler) { h.updateStorageClass(managed, 1) }},
		{
			name:   "delete managed",
			fire:   func(h *StorageClassHandler) { h.deleteStorageClass(managed) },
			wantOp: OperationDelete, wantKey: "managed",
		},
		{
			name: "delete via tombstone",
			fire: func(h *StorageClassHandler) {
				h.deleteStorageClass(cache.DeletedFinalStateUnknown{Key: "managed", Obj: managed})
			},
			wantOp: OperationDelete, wantKey: "managed",
		},
		{
			name: "delete tombstone with wrong type",
			fire: func(h *StorageClassHandler) {
				h.deleteStorageClass(cache.DeletedFinalStateUnknown{Key: "x", Obj: &netappv1.TridentConfigurator{}})
			},
		},
		{name: "delete wrong type", fire: func(h *StorageClassHandler) { h.deleteStorageClass("not a class") }},
		{name: "delete unmanaged", fire: func(h *StorageClassHandler) { h.deleteStorageClass(unmanaged) }},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h, _ := newTestStorageClassHandler(t)
			queue := h.controller.workqueue

			tc.fire(h)
			if tc.wantOp == "" {
				assert.Zero(t, queue.Len(), "an ignored event must not be queued")
				return
			}
			require.Equal(t, 1, queue.Len(), "a relevant event must queue exactly one item")
			item, shutdown := queue.Get()
			require.False(t, shutdown, "the queue must not be shut down while the test runs")
			workItem, ok := item.(*WorkItem)
			require.True(t, ok, "the queued item must be a WorkItem")
			assert.Equal(t, tc.wantOp, workItem.Operation, "the work item must carry the event's operation")
			assert.Equal(t, tc.wantKey, workItem.Key, "the work item must be keyed by the class name")
			assert.Equal(t, ResourceTypeStorageClass, workItem.ResourceType,
				"the work item must be a StorageClass item")
		})
	}
}

// TestStorageClassHandler_UpdateTridentConfigurator pins that a TridentConfigurator status change is mirrored
// onto its labeled StorageClass, and that wrong types, unchanged status, a missing label or a missing class end
// the handler before any class write.
func TestStorageClassHandler_UpdateTridentConfigurator(t *testing.T) {
	const scName = "fsx-sc"
	scPath := scCollection + "/" + scName

	base := &netappv1.TridentConfigurator{
		ObjectMeta: metav1.ObjectMeta{Name: "tconf-" + scName, Labels: map[string]string{ScNameLabel: scName}},
		Status:     netappv1.TridentConfiguratorStatus{LastOperationStatus: string(netappv1.Processing)},
	}
	succeeded := base.DeepCopy()
	succeeded.Status = netappv1.TridentConfiguratorStatus{
		LastOperationStatus: string(netappv1.Success), Message: "done",
	}
	unlabeled := succeeded.DeepCopy()
	unlabeled.Labels = nil

	tests := []struct {
		name       string
		oldObj     any
		newObj     any
		scExists   bool
		scGetFails bool
		scPutFails bool
		wantGets   int
		wantPuts   int
		wantStatus string
	}{
		{name: "wrong old type", oldObj: "x", newObj: succeeded, scExists: true},
		{name: "wrong new type", oldObj: base, newObj: "x", scExists: true},
		{name: "status unchanged", oldObj: base, newObj: base.DeepCopy(), scExists: true},
		{name: "no StorageClass label", oldObj: base, newObj: unlabeled, scExists: true},
		{name: "StorageClass not found", oldObj: base, newObj: succeeded, wantGets: 1},
		{
			name: "StorageClass read fails", oldObj: base, newObj: succeeded, scExists: true, scGetFails: true,
			wantGets: 1,
		},
		{
			name: "StorageClass write fails", oldObj: base, newObj: succeeded, scExists: true, scPutFails: true,
			wantGets: 2, wantPuts: 1,
		},
		{
			name: "status synced", oldObj: base, newObj: succeeded, scExists: true,
			wantGets: 2, wantPuts: 1, wantStatus: StatusSuccess,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h, srv := newTestStorageClassHandler(t)
			if tc.scExists {
				srv.put(scPath, fsxStorageClass(scName))
			}
			if tc.scGetFails {
				srv.fail(http.MethodGet, scPath, http.StatusInternalServerError)
			}
			if tc.scPutFails {
				srv.fail(http.MethodPut, scPath, http.StatusInternalServerError)
			}

			h.updateTridentConfigurator(tc.oldObj, tc.newObj)

			assert.Equal(t, tc.wantGets, srv.callCount(http.MethodGet, scPath),
				"the class must be read only once the event names a class")
			assert.Equal(t, tc.wantPuts, srv.callCount(http.MethodPut, scPath),
				"the class must be written only for a status change on an existing class")
			if tc.scExists && !tc.scGetFails {
				sc := &storagev1.StorageClass{}
				require.True(t, srv.get(scPath, sc), "the StorageClass must still exist")
				assert.Equal(t, tc.wantStatus, sc.Annotations[TridentConfiguratorStatusAnnotation],
					"only a synced status may reach the class")
			}
		})
	}
}

// stopAwareInformer closes done when Run returns, so a test can await the informer goroutine.
type stopAwareInformer struct {
	cache.SharedIndexInformer
	done chan struct{}
}

func (i *stopAwareInformer) Run(stopCh <-chan struct{}) {
	defer close(i.done)
	i.SharedIndexInformer.Run(stopCh)
}

// wrapInformers makes both handler informers awaitable and returns their done channels.
func wrapInformers(h *StorageClassHandler) []chan struct{} {
	sc := &stopAwareInformer{SharedIndexInformer: h.storageClassInformer, done: make(chan struct{})}
	tconf := &stopAwareInformer{SharedIndexInformer: h.tconfInformer, done: make(chan struct{})}
	h.storageClassInformer, h.tconfInformer = sc, tconf
	return []chan struct{}{sc.done, tconf.done}
}

// stopAndAwait closes stopChan and waits for every informer to return; the timeout only turns a hang into a
// failure.
func stopAndAwait(t *testing.T, stopChan chan struct{}, done []chan struct{}) {
	t.Helper()
	close(stopChan)
	for _, ch := range done {
		select {
		case <-ch:
		case <-time.After(30 * time.Second):
			require.FailNow(t, "an informer must stop once its stop channel closes")
		}
	}
}

// TestStorageClassHandler_StartAndWatchers pins that Start runs both informers until their caches hold the
// listed StorageClass and TridentConfigurators.
func TestStorageClassHandler_StartAndWatchers(t *testing.T) {
	h, srv := newTestStorageClassHandler(t)
	srv.put(scCollection+"/fsx-sc", fsxStorageClass("fsx-sc"))
	assert.Equal(t, ResourceTypeStorageClass, h.GetResourceType(), "the handler must serve StorageClasses")
	done := wrapInformers(h)

	stopChan := make(chan struct{})
	startErr := h.Start(stopChan)
	_, exists, err := h.storageClassIndexer.GetByKey("fsx-sc")
	stopAndAwait(t, stopChan, done)

	require.NoError(t, startErr, "Start must sync both caches")
	assert.NoError(t, err, "the informer cache lookup must succeed")
	assert.True(t, exists, "the informer cache must hold the listed StorageClass")
	assert.Positive(t, srv.callCount(http.MethodGet, tconfCollection),
		"the TridentConfigurator informer must list configurators")
}

// TestStorageClassHandler_StartFailsWhenStopped pins that Start reports a cache sync failure when it is stopped
// before the caches sync.
func TestStorageClassHandler_StartFailsWhenStopped(t *testing.T) {
	h, srv := newTestStorageClassHandler(t)
	srv.fail(http.MethodGet, scCollection, http.StatusInternalServerError)
	done := wrapInformers(h)

	stopChan := make(chan struct{})
	close(stopChan)
	assert.ErrorContains(t, h.Start(stopChan), "failed to sync caches", "a stopped Start must report the sync failure")
	for _, ch := range done {
		select {
		case <-ch:
		case <-time.After(30 * time.Second):
			require.FailNow(t, "an informer must stop once its stop channel is closed")
		}
	}
}
