package cmd

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	appsv1 "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"

	k8sclient "github.com/netapp/trident/cli/k8s_client"
	tridentconfig "github.com/netapp/trident/config"
	mockK8sClient "github.com/netapp/trident/mocks/mock_cli/mock_k8s_client"
	"github.com/netapp/trident/utils/errors"
)

func TestUninstallTridentFunctions(t *testing.T) {
	originalClient := client
	originalTridentPodNamespace := TridentPodNamespace
	originalAppLabel := appLabel
	originalAppLabelKey := appLabelKey
	originalAppLabelValue := appLabelValue

	defer func() {
		client = originalClient
		TridentPodNamespace = originalTridentPodNamespace
		appLabel = originalAppLabel
		appLabelKey = originalAppLabelKey
		appLabelValue = originalAppLabelValue
	}()

	tests := []struct {
		name                        string
		functionToTest              string
		tridentPodNamespace         string
		setupClient                 bool
		mockClientConfig            mockUninstallClientConfig
		expectedError               string
		expectedAppLabelSet         bool
		expectedTridentInstalled    bool
		expectedNamespaceValidation bool
	}{
		// discoverTrident tests
		{
			name:                "discoverTrident_success_installed",
			functionToTest:      "discoverTrident",
			tridentPodNamespace: "trident",
			setupClient:         true,
			mockClientConfig: mockUninstallClientConfig{
				tridentInstalled:  true,
				tridentNamespace:  "trident",
				checkInstallError: nil,
			},
			expectedError:            "",
			expectedTridentInstalled: true,
		},
		{
			name:                "discoverTrident_success_not_installed",
			functionToTest:      "discoverTrident",
			tridentPodNamespace: "trident",
			setupClient:         true,
			mockClientConfig: mockUninstallClientConfig{
				tridentInstalled:  false,
				tridentNamespace:  "",
				checkInstallError: nil,
			},
			expectedError:            "",
			expectedTridentInstalled: false,
		},
		{
			name:                "discoverTrident_check_installation_fails",
			functionToTest:      "discoverTrident",
			tridentPodNamespace: "trident",
			setupClient:         true,
			mockClientConfig: mockUninstallClientConfig{
				tridentInstalled:  false,
				tridentNamespace:  "",
				checkInstallError: errors.New("failed to check installation"),
			},
			expectedError:            "could not check if CSI Trident is installed",
			expectedTridentInstalled: false,
		},

		// validateUninstallationArguments tests
		{
			name:                        "validateUninstallationArguments_valid_namespace",
			functionToTest:              "validateUninstallationArguments",
			tridentPodNamespace:         "trident",
			setupClient:                 false,
			expectedError:               "",
			expectedNamespaceValidation: true,
		},
		{
			name:                        "validateUninstallationArguments_invalid_namespace_uppercase",
			functionToTest:              "validateUninstallationArguments",
			tridentPodNamespace:         "Trident",
			setupClient:                 false,
			expectedError:               "Trident is not a valid namespace name",
			expectedNamespaceValidation: false,
		},
		{
			name:                        "validateUninstallationArguments_invalid_namespace_underscore",
			functionToTest:              "validateUninstallationArguments",
			tridentPodNamespace:         "trident_namespace",
			setupClient:                 false,
			expectedError:               "trident_namespace is not a valid namespace name",
			expectedNamespaceValidation: false,
		},
		{
			name:                        "validateUninstallationArguments_invalid_namespace_hyphen_start",
			functionToTest:              "validateUninstallationArguments",
			tridentPodNamespace:         "-trident",
			setupClient:                 false,
			expectedError:               "-trident is not a valid namespace name",
			expectedNamespaceValidation: false,
		},

		// uninstallTrident tests
		{
			name:                "uninstallTrident_client_nil",
			functionToTest:      "uninstallTrident",
			tridentPodNamespace: "trident",
			setupClient:         false,
			expectedError:       "not able to connect to Kubernetes API server",
		},
		{
			name:                "uninstallTrident_discover_fails",
			functionToTest:      "uninstallTrident",
			tridentPodNamespace: "trident",
			setupClient:         true,
			mockClientConfig: mockUninstallClientConfig{
				checkInstallError: errors.New("discovery failed"),
			},
			expectedError: "could not check if CSI Trident is installed",
		},
		{
			name:                "uninstallTrident_deployment_namespace_mismatch",
			functionToTest:      "uninstallTrident",
			tridentPodNamespace: "trident",
			setupClient:         true,
			mockClientConfig: mockUninstallClientConfig{
				tridentInstalled:    true,
				tridentNamespace:    "trident",
				checkInstallError:   nil,
				deploymentExists:    true,
				deploymentNamespace: "different-namespace",
				deploymentName:      "trident-controller",
			},
			expectedError: "a Trident deployment was found in namespace 'different-namespace', not in specified namespace 'trident'",
		},
		{
			name:                "uninstallTrident_daemonset_namespace_mismatch",
			functionToTest:      "uninstallTrident",
			tridentPodNamespace: "trident",
			setupClient:         true,
			mockClientConfig: mockUninstallClientConfig{
				tridentInstalled:   true,
				tridentNamespace:   "trident",
				checkInstallError:  nil,
				deploymentExists:   false,
				daemonsetExists:    true,
				daemonsetNamespace: "different-namespace",
				daemonsetName:      "trident-csi",
			},
			expectedError: "a Trident DaemonSet was found in namespace 'different-namespace', not in specified namespace 'trident'",
		},
		{
			name:                "uninstallTrident_service_namespace_mismatch",
			functionToTest:      "uninstallTrident",
			tridentPodNamespace: "trident",
			setupClient:         true,
			mockClientConfig: mockUninstallClientConfig{
				tridentInstalled:  true,
				tridentNamespace:  "trident",
				checkInstallError: nil,
				deploymentExists:  false,
				daemonsetExists:   false,
				serviceExists:     true,
				serviceNamespace:  "different-namespace",
				serviceName:       "trident-csi",
			},
			expectedError: "a Trident service was found in namespace 'different-namespace', not in specified namespace 'trident'",
		},
		{
			name:                "uninstallTrident_resource_quota_namespace_mismatch",
			functionToTest:      "uninstallTrident",
			tridentPodNamespace: "trident",
			setupClient:         true,
			mockClientConfig: mockUninstallClientConfig{
				tridentInstalled:       true,
				tridentNamespace:       "trident",
				checkInstallError:      nil,
				deploymentExists:       false,
				daemonsetExists:        false,
				serviceExists:          false,
				resourceQuotaExists:    true,
				resourceQuotaNamespace: "different-namespace",
				resourceQuotaName:      "trident-csi",
			},
			expectedError: "a Trident resource quota was found in namespace 'different-namespace', not in specified namespace 'trident'",
		},
		{
			name:                "uninstallTrident_successful_complete_uninstall",
			functionToTest:      "uninstallTrident",
			tridentPodNamespace: "trident",
			setupClient:         true,
			mockClientConfig: mockUninstallClientConfig{
				tridentInstalled:       true,
				tridentNamespace:       "trident",
				checkInstallError:      nil,
				deploymentExists:       true,
				deploymentNamespace:    "trident",
				deploymentName:         "trident-controller",
				daemonsetExists:        true,
				daemonsetNamespace:     "trident",
				daemonsetName:          "trident-csi",
				serviceExists:          true,
				serviceNamespace:       "trident",
				serviceName:            "trident-csi",
				resourceQuotaExists:    true,
				resourceQuotaNamespace: "trident",
				resourceQuotaName:      "trident-csi",
				secretsExist:           true,
				secretsNamespace:       "trident",
			},
			expectedError:       "",
			expectedAppLabelSet: true,
		},
		{
			name:                "uninstallTrident_with_persistent_secrets",
			functionToTest:      "uninstallTrident",
			tridentPodNamespace: "trident",
			setupClient:         true,
			mockClientConfig: mockUninstallClientConfig{
				tridentInstalled:                 true,
				tridentNamespace:                 "trident",
				checkInstallError:                nil,
				deploymentExists:                 false,
				daemonsetExists:                  false,
				serviceExists:                    false,
				resourceQuotaExists:              false,
				secretsExist:                     true,
				secretsNamespace:                 "trident",
				secretsHavePersistentObjectLabel: true,
			},
			expectedError:       "",
			expectedAppLabelSet: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			TridentPodNamespace = tt.tridentPodNamespace

			if tt.setupClient {
				ctrl := gomock.NewController(t)
				mockClient := setupMockUninstallClient(t, ctrl, tt.mockClientConfig)
				client = mockClient
			} else {
				client = nil
			}

			// Execute the appropriate function based on test case
			switch tt.functionToTest {
			case "discoverTrident":
				installed, err := discoverTrident()

				if tt.expectedError != "" {
					assert.Error(t, err)
					assert.Contains(t, err.Error(), tt.expectedError)
				} else {
					assert.NoError(t, err)
					assert.Equal(t, tt.expectedTridentInstalled, installed)
				}

			case "validateUninstallationArguments":
				err := validateUninstallationArguments()

				if tt.expectedError != "" {
					assert.Error(t, err)
					assert.Contains(t, err.Error(), tt.expectedError)
				} else {
					assert.NoError(t, err)
				}

			case "uninstallTrident":
				err := uninstallTrident()

				if tt.expectedError != "" {
					assert.Error(t, err)
					assert.Contains(t, err.Error(), tt.expectedError)
				} else {
					assert.NoError(t, err)

					// Verify app labels were set for successful uninstall
					if tt.expectedAppLabelSet {
						assert.Equal(t, TridentCSILabel, appLabel)
						assert.Equal(t, TridentCSILabelKey, appLabelKey)
						assert.Equal(t, TridentCSILabelValue, appLabelValue)
					}
				}
			}
		})
	}
}

// Mock configuration for uninstall client
type mockUninstallClientConfig struct {
	tridentInstalled                 bool
	tridentNamespace                 string
	checkInstallError                error
	deploymentExists                 bool
	deploymentNamespace              string
	deploymentName                   string
	daemonsetExists                  bool
	daemonsetNamespace               string
	daemonsetName                    string
	serviceExists                    bool
	serviceNamespace                 string
	serviceName                      string
	resourceQuotaExists              bool
	resourceQuotaNamespace           string
	resourceQuotaName                string
	secretsExist                     bool
	secretsNamespace                 string
	secretsHavePersistentObjectLabel bool
	deleteErrors                     bool
}

// Helper function to setup mock client for uninstall tests
func setupMockUninstallClient(t *testing.T, ctrl *gomock.Controller, config mockUninstallClientConfig) *mockK8sClient.MockKubernetesClient {
	mockClient := mockK8sClient.NewMockKubernetesClient(ctrl)

	// Mock isCSITridentInstalled call (through discoverTrident)
	if config.checkInstallError != nil {
		// Mock the methods that isCSITridentInstalled would call
		mockClient.EXPECT().CheckDeploymentExistsByLabel(gomock.Any(), gomock.Any()).Return(false, "", config.checkInstallError).AnyTimes()
	} else {
		mockClient.EXPECT().CheckDeploymentExistsByLabel(gomock.Any(), gomock.Any()).Return(config.tridentInstalled, config.tridentNamespace, nil).AnyTimes()
		mockClient.EXPECT().CheckDaemonSetExistsByLabel(gomock.Any(), gomock.Any()).Return(config.tridentInstalled, config.tridentNamespace, nil).AnyTimes()
	}
	mockClient.EXPECT().Flavor().Return(k8sclient.OrchestratorFlavor("kubernetes")).AnyTimes()
	// Mock deployment operations
	if config.deploymentExists {
		deployment := &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Name:      config.deploymentName,
				Namespace: config.deploymentNamespace,
			},
		}
		mockClient.EXPECT().GetDeploymentByLabel(gomock.Any(), gomock.Any()).Return(deployment, nil).AnyTimes()

		if config.deploymentNamespace == TridentPodNamespace {
			if config.deleteErrors {
				mockClient.EXPECT().DeleteDeploymentByLabel(gomock.Any()).Return(errors.New("delete failed")).AnyTimes()
			} else {
				mockClient.EXPECT().DeleteDeploymentByLabel(gomock.Any()).Return(nil).AnyTimes()
			}
		}
	} else {
		mockClient.EXPECT().GetDeploymentByLabel(gomock.Any(), gomock.Any()).Return(nil, errors.New("not found")).AnyTimes()
	}

	// Mock daemonset operations
	if config.daemonsetExists {
		daemonsets := []appsv1.DaemonSet{{
			ObjectMeta: metav1.ObjectMeta{
				Name:      config.daemonsetName,
				Namespace: config.daemonsetNamespace,
			},
		}}
		mockClient.EXPECT().GetDaemonSetsByLabel(gomock.Any(), gomock.Any()).Return(daemonsets, nil).AnyTimes()

		if config.daemonsetNamespace == TridentPodNamespace {
			if config.deleteErrors {
				mockClient.EXPECT().DeleteDaemonSetByLabelAndName(gomock.Any(), gomock.Any()).Return(errors.New("delete failed")).AnyTimes()
			} else {
				mockClient.EXPECT().DeleteDaemonSetByLabelAndName(gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
			}
		}
	} else {
		mockClient.EXPECT().GetDaemonSetsByLabel(gomock.Any(), gomock.Any()).Return(nil, errors.New("not found")).AnyTimes()
	}

	// Mock service operations
	if config.serviceExists {
		service := &v1.Service{
			ObjectMeta: metav1.ObjectMeta{
				Name:      config.serviceName,
				Namespace: config.serviceNamespace,
			},
		}
		mockClient.EXPECT().GetServiceByLabel(gomock.Any(), gomock.Any()).Return(service, nil).AnyTimes()

		if config.serviceNamespace == TridentPodNamespace {
			if config.deleteErrors {
				mockClient.EXPECT().DeleteServiceByLabel(gomock.Any()).Return(errors.New("delete failed")).AnyTimes()
			} else {
				mockClient.EXPECT().DeleteServiceByLabel(gomock.Any()).Return(nil).AnyTimes()
			}
		}
	} else {
		mockClient.EXPECT().GetServiceByLabel(gomock.Any(), gomock.Any()).Return(nil, errors.New("not found")).AnyTimes()
	}

	// Mock resource quota operations
	if config.resourceQuotaExists {
		resourceQuota := &v1.ResourceQuota{
			ObjectMeta: metav1.ObjectMeta{
				Name:      config.resourceQuotaName,
				Namespace: config.resourceQuotaNamespace,
			},
		}
		mockClient.EXPECT().GetResourceQuotaByLabel(gomock.Any()).Return(resourceQuota, nil).AnyTimes()

		if config.resourceQuotaNamespace == TridentPodNamespace {
			if config.deleteErrors {
				mockClient.EXPECT().DeleteResourceQuotaByLabel(gomock.Any()).Return(errors.New("delete failed")).AnyTimes()
			} else {
				mockClient.EXPECT().DeleteResourceQuotaByLabel(gomock.Any()).Return(nil).AnyTimes()
			}
		}
	} else {
		mockClient.EXPECT().GetResourceQuotaByLabel(gomock.Any()).Return(nil, errors.New("not found")).AnyTimes()
	}

	// Mock secrets operations
	if config.secretsExist {
		var secrets []v1.Secret
		if config.secretsHavePersistentObjectLabel {
			secrets = []v1.Secret{{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "persistent-secret",
					Namespace: config.secretsNamespace,
					Labels: map[string]string{
						TridentPersistentObjectLabelKey: TridentPersistentObjectLabelValue,
					},
				},
			}}
		} else {
			secrets = []v1.Secret{{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "regular-secret",
					Namespace: config.secretsNamespace,
				},
			}}
			if !config.deleteErrors {
				mockClient.EXPECT().DeleteSecret(gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
			} else {
				mockClient.EXPECT().DeleteSecret(gomock.Any(), gomock.Any()).Return(errors.New("delete failed")).AnyTimes()
			}
		}
		mockClient.EXPECT().GetSecretsByLabel(gomock.Any(), gomock.Any()).Return(secrets, nil).AnyTimes()
	} else {
		mockClient.EXPECT().GetSecretsByLabel(gomock.Any(), gomock.Any()).Return(nil, errors.New("not found")).AnyTimes()
	}

	mockClient.EXPECT().DeleteObjectByYAML(gomock.Any(), gomock.Any()).Return(nil).AnyTimes()

	return mockClient
}

// TestDiscoverUninstallationEnvironment_ClientFailure pins that the uninstaller switches to install mode, defaults
// the Trident image, and reports a Kubernetes client that cannot be built instead of going on without one.
func TestDiscoverUninstallationEnvironment_ClientFailure(t *testing.T) {
	prevMode, prevServer, prevImage, prevKubeConfig, prevClient := OperatingMode, Server, tridentImage,
		KubeConfigPath, client
	t.Cleanup(func() {
		OperatingMode, Server, tridentImage, KubeConfigPath, client = prevMode, prevServer, prevImage,
			prevKubeConfig, prevClient
	})
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	t.Setenv("KUBERNETES_SERVICE_PORT", "")
	OperatingMode, Server, tridentImage = ModeDirect, "10.0.0.1:8000", ""
	KubeConfigPath = filepath.Join(t.TempDir(), "missing-kubeconfig")
	client = nil

	err := discoverUninstallationEnvironment()
	assert.ErrorContains(t, err, "could not initialize Kubernetes client",
		"a client that cannot be built must stop the uninstaller")
	assert.Equal(t, ModeInstall, OperatingMode, "the uninstaller must run in install mode")
	assert.Empty(t, Server, "the uninstaller must not talk to a Trident server")
	assert.Equal(t, tridentconfig.BuildImage, tridentImage, "the image must default to the build image")
	assert.Nil(t, client, "no client may be set when it cannot be built")
}

// expectUninstallWithFailingDeletes sets up a cluster where every Trident object exists in ns and every delete
// fails. It returns the YAML documents passed to DeleteObjectByYAML, in call order.
func expectUninstallWithFailingDeletes(m *mockK8sClient.MockKubernetesClient, ns string) *[]string {
	deleteErr := errors.New("delete failed")
	m.EXPECT().CheckDeploymentExistsByLabel(TridentCSILabel, true).Return(true, ns, nil).Times(1)
	m.EXPECT().GetDeploymentByLabel(TridentCSILabel, true).Return(&appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "trident-controller", Namespace: ns},
	}, nil).Times(1)
	m.EXPECT().DeleteDeploymentByLabel(TridentCSILabel).Return(deleteErr).Times(1)
	m.EXPECT().GetDaemonSetsByLabel(TridentNodeLabel, true).Return([]appsv1.DaemonSet{
		{ObjectMeta: metav1.ObjectMeta{Name: "trident-node-linux", Namespace: ns}},
		{ObjectMeta: metav1.ObjectMeta{Name: "trident-node-windows", Namespace: ns}},
	}, nil).Times(1)
	m.EXPECT().DeleteDaemonSetByLabelAndName(TridentNodeLabel, "trident-node-linux").Return(deleteErr).Times(1)
	m.EXPECT().DeleteDaemonSetByLabelAndName(TridentNodeLabel, "trident-node-windows").Return(deleteErr).Times(1)
	m.EXPECT().GetServiceByLabel(TridentCSILabel, true).Return(&v1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "trident-csi", Namespace: ns},
	}, nil).Times(1)
	m.EXPECT().DeleteServiceByLabel(TridentCSILabel).Return(deleteErr).Times(1)
	m.EXPECT().GetResourceQuotaByLabel(TridentNodeLabel).Return(&v1.ResourceQuota{
		ObjectMeta: metav1.ObjectMeta{Name: "trident-csi", Namespace: ns},
	}, nil).Times(1)
	m.EXPECT().DeleteResourceQuotaByLabel(TridentNodeLabel).Return(deleteErr).Times(1)
	m.EXPECT().GetSecretsByLabel(TridentCSILabel, false).Return([]v1.Secret{
		{ObjectMeta: metav1.ObjectMeta{Name: "trident-protocol-secret", Namespace: ns}},
		{ObjectMeta: metav1.ObjectMeta{
			Name: "trident-encryption-keys", Namespace: ns,
			Labels: map[string]string{TridentPersistentObjectLabelKey: TridentPersistentObjectLabelValue},
		}},
	}, nil).Times(1)
	m.EXPECT().DeleteSecret("trident-protocol-secret", ns).Return(deleteErr).Times(1)
	m.EXPECT().Flavor().Return(k8sclient.FlavorKubernetes).MinTimes(1)
	deletedYAML := &[]string{}
	m.EXPECT().DeleteObjectByYAML(gomock.Any(), true).DoAndReturn(func(yaml string, _ bool) error {
		*deletedYAML = append(*deletedYAML, yaml)
		return deleteErr
	}).MinTimes(1)
	return deletedYAML
}

// TestUninstallTrident_ContinuesAfterDeleteFailures pins that a failed delete does not stop the uninstaller: every
// remaining Trident object is still deleted, the persistent encryption secret is kept, and the node remediation
// and CSI driver objects are still removed.
func TestUninstallTrident_ContinuesAfterDeleteFailures(t *testing.T) {
	const ns = "trident"
	prevClient, prevNS := client, TridentPodNamespace
	prevLabel, prevKey, prevValue := appLabel, appLabelKey, appLabelValue
	t.Cleanup(func() {
		client, TridentPodNamespace = prevClient, prevNS
		appLabel, appLabelKey, appLabelValue = prevLabel, prevKey, prevValue
	})
	TridentPodNamespace = ns
	m := mockK8sClient.NewMockKubernetesClient(gomock.NewController(t))
	client = m
	deletedYAML := expectUninstallWithFailingDeletes(m, ns)

	err := uninstallTrident()
	// The error from a partial uninstall is never a namespace clash.
	if err != nil {
		assert.NotContains(t, err.Error(), "not in specified namespace", "no object was in another namespace")
	}
	require.GreaterOrEqual(t, len(*deletedYAML), 3, "the remediation and CSI driver objects must be deleted")
	assert.Equal(t, k8sclient.GetNodeRemediationClusterRoleYAML(), (*deletedYAML)[0],
		"the node remediation cluster role must be deleted after the secrets")
	assert.Equal(t, k8sclient.GetNodeRemediationTemplateYAML(ns), (*deletedYAML)[1],
		"the node remediation template must be deleted after its cluster role")
	assert.Equal(t, k8sclient.GetCSIDriverYAML(getCSIDriverName(), fsGroupPolicy, nil, nil),
		(*deletedYAML)[len(*deletedYAML)-1], "the CSI driver must be deleted last")
}

// TestUninstallTrident_DeleteFailuresAreReported pins that an uninstall that left objects behind
// returns an error.
func TestUninstallTrident_DeleteFailuresAreReported(t *testing.T) {
	const ns = "trident"
	prevClient, prevNS := client, TridentPodNamespace
	prevLabel, prevKey, prevValue := appLabel, appLabelKey, appLabelValue
	t.Cleanup(func() {
		client, TridentPodNamespace = prevClient, prevNS
		appLabel, appLabelKey, appLabelValue = prevLabel, prevKey, prevValue
	})
	TridentPodNamespace = ns
	m := mockK8sClient.NewMockKubernetesClient(gomock.NewController(t))
	client = m
	expectUninstallWithFailingDeletes(m, ns)

	assert.Error(t, uninstallTrident(), "an uninstall that left Trident objects behind must fail")
}

// TestUninstallTrident_IdempotentWhenRemediationTemplateNotServed pins that uninstallTrident stays
// idempotent and returns nil when TridentNodeRemediationTemplate is not served by the API server
// (e.g., after obliviate crd, on an empty cluster, or against an older Trident without that CRD).
func TestUninstallTrident_IdempotentWhenRemediationTemplateNotServed(t *testing.T) {
	const notFound = `{"kind":"Status","apiVersion":"v1","status":"Failure","message":"not found",` +
		`"reason":"NotFound","code":404}`
	tests := []struct {
		name              string
		tridentGroupCode  int
		tridentGroupReply string
	}{
		{"trident.netapp.io/v1 group not served", http.StatusNotFound, notFound},
		{
			"TridentNodeRemediationTemplate kind absent from trident.netapp.io/v1", http.StatusOK,
			`{"kind":"APIResourceList","apiVersion":"v1","groupVersion":"trident.netapp.io/v1",` +
				`"resources":[{"name":"tridentbackends","namespaced":true,"kind":"TridentBackend","verbs":["delete"]}]}`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			const ns = "trident"
			prevClient, prevNS := client, TridentPodNamespace
			prevLabel, prevKey, prevValue := appLabel, appLabelKey, appLabelValue
			t.Cleanup(func() {
				client, TridentPodNamespace = prevClient, prevNS
				appLabel, appLabelKey, appLabelValue = prevLabel, prevKey, prevValue
			})

			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.URL.Path == "/version":
					w.Write([]byte(`{"major":"1","minor":"30","gitVersion":"v1.30.0"}`))
				case r.URL.Path == "/apis":
					w.Write([]byte(`{"kind":"APIGroupList","apiVersion":"v1","groups":[]}`))
				case r.URL.Path == "/api/v1":
					w.Write([]byte(`{"kind":"APIResourceList","apiVersion":"v1","groupVersion":"v1","resources":[{"name":"serviceaccounts","namespaced":true,"kind":"ServiceAccount","verbs":["get","list","delete"]}]}`))
				case r.URL.Path == "/apis/rbac.authorization.k8s.io/v1":
					w.Write([]byte(`{"kind":"APIResourceList","apiVersion":"v1","groupVersion":"rbac.authorization.k8s.io/v1","resources":[{"name":"clusterroles","namespaced":false,"kind":"ClusterRole","verbs":["get","list","delete"]},{"name":"clusterrolebindings","namespaced":false,"kind":"ClusterRoleBinding","verbs":["get","list","delete"]},{"name":"roles","namespaced":true,"kind":"Role","verbs":["get","list","delete"]},{"name":"rolebindings","namespaced":true,"kind":"RoleBinding","verbs":["get","list","delete"]}]}`))
				case r.URL.Path == "/apis/storage.k8s.io/v1":
					w.Write([]byte(`{"kind":"APIResourceList","apiVersion":"v1","groupVersion":"storage.k8s.io/v1","resources":[{"name":"csidrivers","namespaced":false,"kind":"CSIDriver","verbs":["get","list","delete"]}]}`))
				case r.URL.Path == "/apis/trident.netapp.io/v1":
					w.WriteHeader(tc.tridentGroupCode)
					w.Write([]byte(tc.tridentGroupReply))
				case r.Method == http.MethodGet:
					w.Write([]byte(`{"kind":"List","apiVersion":"v1","items":[]}`))
				case r.Method == http.MethodDelete:
					w.WriteHeader(http.StatusNotFound)
					w.Write([]byte(notFound))
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer server.Close()

			cfg := &rest.Config{
				Host: server.URL,
				ContentConfig: rest.ContentConfig{
					GroupVersion:         &schema.GroupVersion{Group: "", Version: "v1"},
					NegotiatedSerializer: scheme.Codecs.WithoutConversion(),
				},
			}
			realClient, err := k8sclient.NewKubeClient(cfg, ns, 5*time.Second)
			require.NoError(t, err)

			client = realClient
			TridentPodNamespace = ns

			assert.NoError(t, uninstallTrident(),
				"uninstall must succeed when TridentNodeRemediationTemplate is not served")
		})
	}
}
