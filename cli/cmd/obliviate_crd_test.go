package cmd

import (
	"bytes"
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	log "github.com/sirupsen/logrus"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	fakedynamic "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"

	k8sclient "github.com/netapp/trident/cli/k8s_client"
	cosicrd "github.com/netapp/trident/cosi/crd"
	"github.com/netapp/trident/logging"
	mockK8sClient "github.com/netapp/trident/mocks/mock_cli/mock_k8s_client"
	operatorv1 "github.com/netapp/trident/operator/crd/apis/netapp/v1"
	fakeOperatorClient "github.com/netapp/trident/operator/crd/client/clientset/versioned/fake"
	tridentv1 "github.com/netapp/trident/persistent_store/crd/apis/netapp/v1"
	fakeTridentClient "github.com/netapp/trident/persistent_store/crd/client/clientset/versioned/fake"
)

var (
	testCtx               = context.Background()
	obliviateCRDTestMutex sync.RWMutex
)

// Constants for test timeout values
const (
	shortTimeout  = 50 * time.Millisecond
	normalTimeout = 2 * time.Second
)

// Test helper functions
func withObliviateCRDTestMode(t *testing.T, fn func()) {
	t.Helper()

	obliviateCRDTestMutex.Lock()
	defer obliviateCRDTestMutex.Unlock()

	// Save original state
	originalK8sClient := k8sClient
	originalCRDClientset := crdClientset
	originalOperatorCRDClientSet := operatorCrdClientSet
	originalDynamicClient := dynamicClient
	originalK8sTimeout := k8sTimeout
	originalOperatingMode := OperatingMode
	originalForceObliviate := forceObliviate
	originalSkipCRDs := skipCRDs

	defer func() {
		// Restore original state
		k8sClient = originalK8sClient
		crdClientset = originalCRDClientset
		operatorCrdClientSet = originalOperatorCRDClientSet
		dynamicClient = originalDynamicClient
		k8sTimeout = originalK8sTimeout
		OperatingMode = originalOperatingMode
		forceObliviate = originalForceObliviate
		skipCRDs = originalSkipCRDs
	}()

	fn()
}

// Mock setup helpers
func setupCRDWithFinalizers(mockK8s *mockK8sClient.MockKubernetesClient, crdName string) {
	crd := createTestCRD(crdName, true, false)
	mockK8s.EXPECT().CheckCRDExists(crdName).Return(true, nil)
	mockK8s.EXPECT().GetCRD(crdName).Return(crd, nil)
	mockK8s.EXPECT().RemoveFinalizerFromCRD(crdName).Return(nil)
	mockK8s.EXPECT().DeleteCRD(crdName).Return(nil)
	mockK8s.EXPECT().CheckCRDExists(crdName).Return(false, nil)
}

func setupCRDWithoutFinalizers(mockK8s *mockK8sClient.MockKubernetesClient, crdName string) {
	crd := createTestCRD(crdName, false, false)
	mockK8s.EXPECT().CheckCRDExists(crdName).Return(true, nil)
	mockK8s.EXPECT().GetCRD(crdName).Return(crd, nil)
	mockK8s.EXPECT().DeleteCRD(crdName).Return(nil)
	mockK8s.EXPECT().CheckCRDExists(crdName).Return(false, nil)
}

func setupCRDNotExists(mockK8s *mockK8sClient.MockKubernetesClient, crdName string) {
	mockK8s.EXPECT().CheckCRDExists(crdName).Return(false, nil)
}

// expectCOSIOwnershipPrePass sets up the ownership lookup obliviateCRDs runs over the COSI CRDs
// before either delete phase. Every CRD comes back Trident-managed, so all of them stay in the
// list and the rest of a test's expectations are unaffected.
func expectCOSIOwnershipPrePass(mockK8s *mockK8sClient.MockKubernetesClient) {
	for _, crdName := range k8sclient.COSICRDNames() {
		mockK8s.EXPECT().GetCRD(crdName).Return(tridentManagedCOSICRD(crdName), nil)
	}
}

func tridentManagedCOSICRD(name string) *apiextensionsv1.CustomResourceDefinition {
	crd := createTestCRD(name, false, false)
	crd.Labels = map[string]string{cosicrd.ManagedByLabel: cosicrd.ManagedByValue}
	return crd
}

// getAllTridentCRDs returns the complete list of Trident CRDs from the implementation
func getAllTridentCRDs() []string {
	return []string{
		"tridentversions.trident.netapp.io",
		"tridentbackendconfigs.trident.netapp.io",
		"tridentbackends.trident.netapp.io",
		"tridentbucketaccesses.trident.netapp.io",
		"tridentbuckets.trident.netapp.io",
		"tridentobjectstores.trident.netapp.io",
		"tridentstorageclasses.trident.netapp.io",
		"tridentmirrorrelationships.trident.netapp.io",
		"tridentactionmirrorupdates.trident.netapp.io",
		"tridentsnapshotinfos.trident.netapp.io",
		"tridentvolumes.trident.netapp.io",
		"tridentnodes.trident.netapp.io",
		"tridenttransactions.trident.netapp.io",
		"tridentsnapshots.trident.netapp.io",
		"tridentgroupsnapshots.trident.netapp.io",
		"tridentvolumepublications.trident.netapp.io",
		"tridentvolumereferences.trident.netapp.io",
		"tridentactionsnapshotrestores.trident.netapp.io",
		"tridentvolumemoves.trident.netapp.io",
		"tridentnoderemediations.trident.netapp.io",
		"tridentnoderemediationtemplates.trident.netapp.io",
		"tridentconfigurators.trident.netapp.io",
		"tridentorchestrators.trident.netapp.io",
		"tridentautogrowpolicies.trident.netapp.io",
		"tridentautogrowrequestinternals.trident.netapp.io",

		// COSI CRDs are obliviated alongside Trident's own, but only the ones Trident
		// installed: tridentManagedCOSICRDNames drops the rest before either delete phase.
		"buckets.objectstorage.k8s.io",
		"bucketclaims.objectstorage.k8s.io",
		"bucketclasses.objectstorage.k8s.io",
		"bucketaccesses.objectstorage.k8s.io",
		"bucketaccessclasses.objectstorage.k8s.io",
	}
}

// filterCRDs returns CRDs from getAllTridentCRDs that are not in the skip list
func filterCRDs(skipCRDs []string) []string {
	allTridentCRDs := getAllTridentCRDs()
	skipMap := make(map[string]bool)
	for _, skip := range skipCRDs {
		skipMap[skip] = true
	}

	var filtered []string
	for _, crd := range allTridentCRDs {
		if !skipMap[crd] {
			filtered = append(filtered, crd)
		}
	}
	return filtered
}

func createTestCRD(name string, withFinalizers bool,
	withDeletionTimestamp bool,
) *apiextensionsv1.CustomResourceDefinition {
	crd := &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{
			Name: name,
		},
	}
	if withFinalizers {
		crd.Finalizers = []string{"test-finalizer"}
	}
	if withDeletionTimestamp {
		crd.DeletionTimestamp = new(metav1.NewTime(time.Now()))
	}
	return crd
}

func TestObliviateCRDs(t *testing.T) {
	tests := []struct {
		name     string
		skipCRDs []string
		err      bool
		mockFunc func(*mockK8sClient.MockKubernetesClient)
	}{
		{
			name:     "SuccessNoSkipCRDs",
			skipCRDs: []string{},
			err:      false,
			mockFunc: func(mockK8s *mockK8sClient.MockKubernetesClient) {
				allTridentCRDs := getAllTridentCRDs()
				for _, crdName := range allTridentCRDs {
					mockK8s.EXPECT().CheckCRDExists(crdName).Return(false, nil).Times(2)
				}
			},
		},
		{
			name:     "SuccessWithSkipCRDs",
			skipCRDs: []string{"tridentversions.trident.netapp.io", "tridentbackends.trident.netapp.io"},
			err:      false,
			mockFunc: func(mockK8s *mockK8sClient.MockKubernetesClient) {
				nonSkippedCRDs := filterCRDs([]string{"tridentversions.trident.netapp.io", "tridentbackends.trident.netapp.io"})

				for _, crdName := range nonSkippedCRDs {
					mockK8s.EXPECT().CheckCRDExists(crdName).Return(false, nil).Times(2)
				}
			},
		},
		{
			name:     "ErrorInDeleteCRs",
			skipCRDs: []string{},
			err:      true,
			mockFunc: func(mockK8s *mockK8sClient.MockKubernetesClient) {
				mockK8s.EXPECT().CheckCRDExists("tridentversions.trident.netapp.io").Return(false, fmt.Errorf("api error"))
			},
		},
		{
			name:     "ErrorInDeleteCRDs",
			skipCRDs: []string{},
			err:      true,
			mockFunc: func(mockK8s *mockK8sClient.MockKubernetesClient) {
				// deleteCRs succeeds (all CRDs don't exist)
				allTridentCRDs := getAllTridentCRDs()
				for _, crdName := range allTridentCRDs {
					mockK8s.EXPECT().CheckCRDExists(crdName).Return(false, nil).Times(1)
				}

				// deleteCRDs fails on first CRD
				mockK8s.EXPECT().CheckCRDExists("tridentversions.trident.netapp.io").Return(false, fmt.Errorf("delete crd error"))
			},
		},
		{
			name:     "SkipAllCRDs",
			skipCRDs: getAllTridentCRDs(),
			err:      false,
			mockFunc: func(mockK8s *mockK8sClient.MockKubernetesClient) {
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			withObliviateCRDTestMode(t, func() {
				ctrl := gomock.NewController(t)
				defer ctrl.Finish()

				mockK8s := mockK8sClient.NewMockKubernetesClient(ctrl)
				k8sClient = mockK8s

				expectCOSIOwnershipPrePass(mockK8s)
				tt.mockFunc(mockK8s)

				err := obliviateCRDs(tt.skipCRDs)

				if tt.err {
					assert.Error(t, err)
				} else {
					assert.NoError(t, err)
				}
			})
		})
	}
}

func TestDeleteObjectStores(t *testing.T) {
	tests := []struct {
		name           string
		objectStores   []*tridentv1.TridentObjectStore
		expectedOutput string
	}{
		{
			name:           "NoResourcesPresent",
			expectedOutput: "Resources not present.",
		},
		{
			name: "ResourcesDeleted",
			objectStores: []*tridentv1.TridentObjectStore{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "object-store",
						Namespace: "trident",
					},
				},
			},
			expectedOutput: "Resources deleted.",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			withObliviateCRDTestMode(t, func() {
				ctrl := gomock.NewController(t)
				mockK8s := mockK8sClient.NewMockKubernetesClient(ctrl)
				mockK8s.EXPECT().CheckCRDExists("tridentobjectstores.trident.netapp.io").Return(true, nil)
				k8sClient = mockK8s

				objects := make([]runtime.Object, 0, len(tt.objectStores))
				for _, objectStore := range tt.objectStores {
					objects = append(objects, objectStore)
				}
				crdClientset = fakeTridentClient.NewSimpleClientset(objects...)

				var output bytes.Buffer
				originalOutput := log.StandardLogger().Out
				originalLevel := log.GetLevel()
				originalDefaultLevel := logging.GetDefaultLogLevel()
				log.SetOutput(&output)
				log.SetLevel(log.InfoLevel)
				assert.NoError(t, logging.SetDefaultLogLevel("info"))
				defer func() {
					log.SetOutput(originalOutput)
					log.SetLevel(originalLevel)
					_ = logging.SetDefaultLogLevel(originalDefaultLevel)
				}()

				assert.NoError(t, deleteObjectStores())
				assert.Contains(t, output.String(), tt.expectedOutput)
			})
		})
	}
}

func TestDeleteCRDs(t *testing.T) {
	tests := []struct {
		name     string
		crdNames []string
		err      bool
		mockFunc func(*mockK8sClient.MockKubernetesClient)
	}{
		{
			name:     "SuccessNoCRDsExist",
			crdNames: []string{"test1.example.com", "test2.example.com"},
			err:      false,
			mockFunc: func(mockK8s *mockK8sClient.MockKubernetesClient) {
				mockK8s.EXPECT().CheckCRDExists("test1.example.com").Return(false, nil)
				mockK8s.EXPECT().CheckCRDExists("test2.example.com").Return(false, nil)
			},
		},
		{
			name:     "SuccessCRDWithFinalizers",
			crdNames: []string{"test.example.com"},
			err:      false,
			mockFunc: func(mockK8s *mockK8sClient.MockKubernetesClient) {
				crd := createTestCRD("test.example.com", true, false)

				mockK8s.EXPECT().CheckCRDExists("test.example.com").Return(true, nil)
				mockK8s.EXPECT().GetCRD("test.example.com").Return(crd, nil)
				mockK8s.EXPECT().RemoveFinalizerFromCRD("test.example.com").Return(nil)
				mockK8s.EXPECT().DeleteCRD("test.example.com").Return(nil)
				mockK8s.EXPECT().CheckCRDExists("test.example.com").Return(false, nil)
			},
		},
		{
			name:     "SuccessCRDWithoutFinalizers",
			crdNames: []string{"test.example.com"},
			err:      false,
			mockFunc: func(mockK8s *mockK8sClient.MockKubernetesClient) {
				crd := createTestCRD("test.example.com", false, false)

				mockK8s.EXPECT().CheckCRDExists("test.example.com").Return(true, nil)
				mockK8s.EXPECT().GetCRD("test.example.com").Return(crd, nil)
				mockK8s.EXPECT().DeleteCRD("test.example.com").Return(nil)
				mockK8s.EXPECT().CheckCRDExists("test.example.com").Return(false, nil)
			},
		},
		{
			name:     "SuccessCRDWithDeletionTimestamp",
			crdNames: []string{"test.example.com"},
			err:      false,
			mockFunc: func(mockK8s *mockK8sClient.MockKubernetesClient) {
				crd := createTestCRD("test.example.com", false, true)

				mockK8s.EXPECT().CheckCRDExists("test.example.com").Return(true, nil)
				mockK8s.EXPECT().GetCRD("test.example.com").Return(crd, nil)
				mockK8s.EXPECT().CheckCRDExists("test.example.com").Return(false, nil)
			},
		},
		{
			name:     "CRDNotFoundDuringGet",
			crdNames: []string{"test.example.com"},
			err:      false,
			mockFunc: func(mockK8s *mockK8sClient.MockKubernetesClient) {
				notFoundErr := &apierrors.StatusError{
					ErrStatus: metav1.Status{
						Reason: metav1.StatusReasonNotFound,
					},
				}

				mockK8s.EXPECT().CheckCRDExists("test.example.com").Return(true, nil)
				mockK8s.EXPECT().GetCRD("test.example.com").Return(nil, notFoundErr)
			},
		},
		{
			name:     "ErrorCheckingCRDExists",
			crdNames: []string{"test.example.com"},
			err:      true,
			mockFunc: func(mockK8s *mockK8sClient.MockKubernetesClient) {
				mockK8s.EXPECT().CheckCRDExists("test.example.com").Return(false, fmt.Errorf("api error"))
			},
		},
		{
			name:     "ErrorRemovingFinalizers",
			crdNames: []string{"test.example.com"},
			err:      true,
			mockFunc: func(mockK8s *mockK8sClient.MockKubernetesClient) {
				crd := createTestCRD("test.example.com", true, false)

				mockK8s.EXPECT().CheckCRDExists("test.example.com").Return(true, nil)
				mockK8s.EXPECT().GetCRD("test.example.com").Return(crd, nil)
				mockK8s.EXPECT().RemoveFinalizerFromCRD("test.example.com").Return(fmt.Errorf("finalizer error"))
			},
		},
		{
			name:     "ErrorDeletingCRD",
			crdNames: []string{"test.example.com"},
			err:      true,
			mockFunc: func(mockK8s *mockK8sClient.MockKubernetesClient) {
				crd := createTestCRD("test.example.com", false, false)

				mockK8s.EXPECT().CheckCRDExists("test.example.com").Return(true, nil)
				mockK8s.EXPECT().GetCRD("test.example.com").Return(crd, nil)
				mockK8s.EXPECT().DeleteCRD("test.example.com").Return(fmt.Errorf("delete error"))
			},
		},
		{
			name:     "CRDNotFoundDuringDeletion",
			crdNames: []string{"test.example.com"},
			err:      false,
			mockFunc: func(mockK8s *mockK8sClient.MockKubernetesClient) {
				crd := createTestCRD("test.example.com", false, false)
				notFoundErr := &apierrors.StatusError{
					ErrStatus: metav1.Status{
						Reason: metav1.StatusReasonNotFound,
					},
				}

				mockK8s.EXPECT().CheckCRDExists("test.example.com").Return(true, nil)
				mockK8s.EXPECT().GetCRD("test.example.com").Return(crd, nil)
				mockK8s.EXPECT().DeleteCRD("test.example.com").Return(notFoundErr)
			},
		},
		{
			name:     "WaitForDeletionTimeout",
			crdNames: []string{"test.example.com"},
			err:      true,
			mockFunc: func(mockK8s *mockK8sClient.MockKubernetesClient) {
				crd := createTestCRD("test.example.com", false, false)

				mockK8s.EXPECT().CheckCRDExists("test.example.com").Return(true, nil)
				mockK8s.EXPECT().GetCRD("test.example.com").Return(crd, nil)
				mockK8s.EXPECT().DeleteCRD("test.example.com").Return(nil)
				mockK8s.EXPECT().CheckCRDExists("test.example.com").Return(true, nil).AnyTimes()
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			withObliviateCRDTestMode(t, func() {
				ctrl := gomock.NewController(t)
				defer ctrl.Finish()

				mockK8s := mockK8sClient.NewMockKubernetesClient(ctrl)
				k8sClient = mockK8s
				k8sTimeout = shortTimeout

				tt.mockFunc(mockK8s)

				err := deleteCRDs(tt.crdNames)

				if tt.err {
					assert.Error(t, err)
				} else {
					assert.NoError(t, err)
				}
			})
		})
	}
}

func TestWaitForCRDDeletion(t *testing.T) {
	tests := []struct {
		name     string
		crdName  string
		timeout  time.Duration
		err      bool
		mockFunc func(*mockK8sClient.MockKubernetesClient)
	}{
		{
			name:    "SuccessCRDDeletedImmediately",
			crdName: "test.example.com",
			timeout: 1 * time.Second,
			err:     false,
			mockFunc: func(mockK8s *mockK8sClient.MockKubernetesClient) {
				mockK8s.EXPECT().CheckCRDExists("test.example.com").Return(false, nil)
			},
		},
		{
			name:    "SuccessCRDNotFoundError",
			crdName: "test.example.com",
			timeout: 1 * time.Second,
			err:     false,
			mockFunc: func(mockK8s *mockK8sClient.MockKubernetesClient) {
				notFoundErr := &apierrors.StatusError{
					ErrStatus: metav1.Status{
						Reason: metav1.StatusReasonNotFound,
					},
				}
				mockK8s.EXPECT().CheckCRDExists("test.example.com").Return(false, notFoundErr)
			},
		},
		{
			name:    "SuccessAfterRetry",
			crdName: "test.example.com",
			timeout: 2 * time.Second,
			err:     false,
			mockFunc: func(mockK8s *mockK8sClient.MockKubernetesClient) {
				// Use AnyTimes to handle the unpredictable nature of exponential backoff
				mockK8s.EXPECT().CheckCRDExists("test.example.com").Return(true, nil).Times(1)
				mockK8s.EXPECT().CheckCRDExists("test.example.com").Return(false, nil).MinTimes(1)
			},
		},
		{
			name:    "TimeoutCRDStillExists",
			crdName: "test.example.com",
			timeout: 50 * time.Millisecond, // Very short timeout
			err:     true,
			mockFunc: func(mockK8s *mockK8sClient.MockKubernetesClient) {
				// Use AnyTimes to handle multiple retry calls
				mockK8s.EXPECT().CheckCRDExists("test.example.com").Return(true, nil).AnyTimes()
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			withObliviateCRDTestMode(t, func() {
				ctrl := gomock.NewController(t)
				defer ctrl.Finish()

				mockK8s := mockK8sClient.NewMockKubernetesClient(ctrl)
				k8sClient = mockK8s

				tt.mockFunc(mockK8s)

				err := waitForCRDDeletion(tt.crdName, tt.timeout)

				if tt.err {
					assert.Error(t, err)
				} else {
					assert.NoError(t, err)
				}
			})
		})
	}
}

func TestIsNotFoundError(t *testing.T) {
	tests := []struct {
		name     string
		err      error
		expected bool
	}{
		{
			name:     "NilError",
			err:      nil,
			expected: false,
		},
		{
			name:     "NotStatusError",
			err:      fmt.Errorf("regular error"),
			expected: false,
		},
		{
			name: "StatusErrorNotFound",
			err: &apierrors.StatusError{
				ErrStatus: metav1.Status{
					Reason: metav1.StatusReasonNotFound,
				},
			},
			expected: true,
		},
		{
			name: "StatusErrorOtherReason",
			err: &apierrors.StatusError{
				ErrStatus: metav1.Status{
					Reason: metav1.StatusReasonForbidden,
				},
			},
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := isNotFoundError(tt.err)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestDeleteWithRetry(t *testing.T) {
	tests := []struct {
		name     string
		err      bool
		mockFunc func() crDeleter
	}{
		{
			name: "SuccessImmediate",
			err:  false,
			mockFunc: func() crDeleter {
				return func(ctx context.Context, name string, opts metav1.DeleteOptions) error {
					return nil
				}
			},
		},
		{
			name: "SuccessNotFoundError",
			err:  false,
			mockFunc: func() crDeleter {
				return func(ctx context.Context, name string, opts metav1.DeleteOptions) error {
					return &apierrors.StatusError{
						ErrStatus: metav1.Status{
							Reason: metav1.StatusReasonNotFound,
						},
					}
				}
			},
		},
		{
			name: "SuccessAfterRetry",
			err:  false,
			mockFunc: func() crDeleter {
				callCount := 0
				return func(ctx context.Context, name string, opts metav1.DeleteOptions) error {
					callCount++
					if callCount == 1 {
						return fmt.Errorf("temporary error")
					}
					return nil
				}
			},
		},
		{
			name: "TimeoutPersistentError",
			err:  true,
			mockFunc: func() crDeleter {
				return func(ctx context.Context, name string, opts metav1.DeleteOptions) error {
					return fmt.Errorf("persistent error")
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			deleteFunc := tt.mockFunc()

			err := deleteWithRetry(deleteFunc, testCtx, "test-resource", nil)

			if tt.err {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestObliviateCRDCommand(t *testing.T) {
	tests := []struct {
		name           string
		operatingMode  string
		forceObliviate bool
		skipCRDs       []string
		err            bool
	}{
		{
			name:           "TunnelModeForceTrue",
			operatingMode:  ModeTunnel,
			forceObliviate: true,
			skipCRDs:       []string{},
			err:            true,
		},
		{
			name:           "TunnelModeWithSkipCRDs",
			operatingMode:  ModeTunnel,
			forceObliviate: true,
			skipCRDs:       []string{"tridentversions.trident.netapp.io"},
			err:            true,
		},
		{
			name:          "DirectModeSuccess",
			operatingMode: "direct",
			skipCRDs:      []string{},
			err:           true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.operatingMode == ModeTunnel {
				withMockExecKubernetesCLIRaw(t)
			} else {
				originalInitClients := initClientsFunc
				defer func() {
					initClientsFunc = originalInitClients
				}()
				initClientsFunc = func() error {
					return fmt.Errorf("could not initialize Kubernetes client; simulated failure")
				}
			}

			withObliviateCRDTestMode(t, func() {
				OperatingMode = tt.operatingMode
				forceObliviate = tt.forceObliviate
				skipCRDs = tt.skipCRDs

				cmd := &cobra.Command{}

				err := obliviateCRDCmd.RunE(cmd, []string{})
				if tt.err {
					assert.Error(t, err)
				} else {
					assert.NoError(t, err)
				}
			})
		})
	}
}

func TestDeleteCRs(t *testing.T) {
	tests := []struct {
		name         string
		filteredCRDs []string
		err          bool
		mockFunc     func(*mockK8sClient.MockKubernetesClient)
	}{
		{
			name:         "SuccessNoCRDs",
			filteredCRDs: []string{},
			err:          false,
			mockFunc: func(mockK8s *mockK8sClient.MockKubernetesClient) {
			},
		},
		{
			name:         "SuccessUnknownCRD",
			filteredCRDs: []string{"unknown.example.com"},
			err:          false,
			mockFunc: func(mockK8s *mockK8sClient.MockKubernetesClient) {
			},
		},
		{
			name:         "SuccessTridentVersionsNotPresent",
			filteredCRDs: []string{"tridentversions.trident.netapp.io"},
			err:          false,
			mockFunc: func(mockK8s *mockK8sClient.MockKubernetesClient) {
				mockK8s.EXPECT().CheckCRDExists("tridentversions.trident.netapp.io").Return(false, nil)
			},
		},
		{
			name:         "ErrorInDeleteVersions",
			filteredCRDs: []string{"tridentversions.trident.netapp.io"},
			err:          true,
			mockFunc: func(mockK8s *mockK8sClient.MockKubernetesClient) {
				mockK8s.EXPECT().CheckCRDExists("tridentversions.trident.netapp.io").Return(false, fmt.Errorf("check error"))
			},
		},
		{
			name:         "SuccessMultipleCRDs",
			filteredCRDs: []string{"tridentversions.trident.netapp.io", "tridentbackends.trident.netapp.io"},
			err:          false,
			mockFunc: func(mockK8s *mockK8sClient.MockKubernetesClient) {
				mockK8s.EXPECT().CheckCRDExists("tridentversions.trident.netapp.io").Return(false, nil)
				mockK8s.EXPECT().CheckCRDExists("tridentbackends.trident.netapp.io").Return(false, nil)
			},
		},
		{
			name:         "SuccessAllCRDTypes",
			filteredCRDs: getAllTridentCRDs(),
			err:          false,
			mockFunc: func(mockK8s *mockK8sClient.MockKubernetesClient) {
				// All CRDs don't exist
				allTridentCRDs := getAllTridentCRDs()
				for _, crdName := range allTridentCRDs {
					mockK8s.EXPECT().CheckCRDExists(crdName).Return(false, nil)
				}
			},
		},
	}
	// Every known CRD's delete function must hand its CRD check error back through deleteCRs.
	for _, crdName := range getAllTridentCRDs() {
		tests = append(tests, struct {
			name         string
			filteredCRDs []string
			err          bool
			mockFunc     func(*mockK8sClient.MockKubernetesClient)
		}{
			name:         "CheckErrorPropagated/" + crdName,
			filteredCRDs: []string{crdName},
			err:          true,
			mockFunc: func(mockK8s *mockK8sClient.MockKubernetesClient) {
				mockK8s.EXPECT().CheckCRDExists(crdName).Return(false, fmt.Errorf("check error")).Times(1)
			},
		})
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			withObliviateCRDTestMode(t, func() {
				ctrl := gomock.NewController(t)
				mockK8s := mockK8sClient.NewMockKubernetesClient(ctrl)
				k8sClient = mockK8s

				tt.mockFunc(mockK8s)

				err := deleteCRs(tt.filteredCRDs)

				if tt.err {
					assert.Error(t, err)
				} else {
					assert.NoError(t, err)
				}
			})
		})
	}
}

func TestFilterCRDs(t *testing.T) {
	allTridentCRDs := getAllTridentCRDs()
	tests := []struct {
		name     string
		skipCRDs []string
		expected int // expected number of CRDs after filtering
	}{
		{
			name:     "NoSkipCRDs",
			skipCRDs: []string{},
			expected: len(allTridentCRDs),
		},
		{
			name:     "SkipSome",
			skipCRDs: []string{"tridentversions.trident.netapp.io", "tridentbackends.trident.netapp.io"},
			expected: len(allTridentCRDs) - 2,
		},
		{
			name:     "SkipAll",
			skipCRDs: allTridentCRDs,
			expected: 0,
		},
		{
			name:     "SkipNonExistent",
			skipCRDs: []string{"nonexistent.example.com"},
			expected: len(allTridentCRDs),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := filterCRDs(tt.skipCRDs)
			assert.Len(t, result, tt.expected)

			// Verify that skipped CRDs are not in the result
			skipMap := make(map[string]bool)
			for _, skip := range tt.skipCRDs {
				skipMap[skip] = true
			}

			for _, crd := range result {
				assert.False(t, skipMap[crd], "CRD %s should have been filtered out", crd)
			}
		})
	}
}

// TestObliviateCRDsLeavesForeignCOSICRDsAlone covers the case where another COSI provider owns one
// of the CRDs. Obliviate must not delete it, and must not delete the objects under it, while still
// clearing Trident's own CRDs and succeeding.
//
// Deleting a foreign CRD is unrecoverable: it takes that provider's objects with it, and a CRD
// deletionTimestamp cannot be revoked. Guarding only the custom-resource phase is not enough,
// which is what this test pins down.
func TestObliviateCRDsLeavesForeignCOSICRDsAlone(t *testing.T) {
	const foreignCRD = "buckets.objectstorage.k8s.io"

	withObliviateCRDTestMode(t, func() {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		mockK8s := mockK8sClient.NewMockKubernetesClient(ctrl)
		k8sClient = mockK8s

		// The foreign CRD carries another provider's managed-by value.
		foreign := createTestCRD(foreignCRD, false, false)
		foreign.Labels = map[string]string{cosicrd.ManagedByLabel: "cosi-driver.example.com"}
		mockK8s.EXPECT().GetCRD(foreignCRD).Return(foreign, nil)

		for _, crdName := range k8sclient.COSICRDNames() {
			if crdName != foreignCRD {
				mockK8s.EXPECT().GetCRD(crdName).Return(tridentManagedCOSICRD(crdName), nil)
			}
		}

		// Every CRD that survives the ownership filter is looked up once per delete phase.
		// The foreign CRD is absent from that set, so any call naming it fails the test.
		for _, crdName := range getAllTridentCRDs() {
			if crdName != foreignCRD {
				mockK8s.EXPECT().CheckCRDExists(crdName).Return(false, nil).Times(2)
			}
		}

		assert.NoError(t, obliviateCRDs([]string{}))
	})
}

func TestObliviateCRDsPublicFunction(t *testing.T) {
	tests := []struct {
		name     string
		skipCRDs []string
		err      bool
		mockFunc func(*mockK8sClient.MockKubernetesClient)
	}{
		{
			name:     "PublicFunctionSuccess",
			skipCRDs: []string{},
			err:      false,
			mockFunc: func(mockK8s *mockK8sClient.MockKubernetesClient) {
				allTridentCRDs := getAllTridentCRDs()
				for _, crdName := range allTridentCRDs {
					mockK8s.EXPECT().CheckCRDExists(crdName).Return(false, nil).Times(2)
				}
			},
		},
		{
			name:     "PublicFunctionWithTimeout",
			skipCRDs: []string{"tridentversions.trident.netapp.io"},
			err:      false,
			mockFunc: func(mockK8s *mockK8sClient.MockKubernetesClient) {
				nonSkippedCRDs := filterCRDs([]string{"tridentversions.trident.netapp.io"})
				for _, crdName := range nonSkippedCRDs {
					mockK8s.EXPECT().CheckCRDExists(crdName).Return(false, nil).Times(2)
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			withObliviateCRDTestMode(t, func() {
				ctrl := gomock.NewController(t)
				defer ctrl.Finish()

				mockK8s := mockK8sClient.NewMockKubernetesClient(ctrl)
				k8sClient = mockK8s

				expectCOSIOwnershipPrePass(mockK8s)
				tt.mockFunc(mockK8s)

				err := ObliviateCRDs(mockK8s, nil, nil, nil, normalTimeout, tt.skipCRDs)

				if tt.err {
					assert.Error(t, err)
				} else {
					assert.NoError(t, err)
				}
			})
		})
	}
}

// The operator reaches obliviate only through ObliviateCRDs, so the dynamic client it passes is
// the only one deleteCOSICRs can use when a Trident-installed COSI CRD is present.
func TestObliviateCRDsClearsCOSICRsWithGivenDynamicClient(t *testing.T) {
	const cosiCRD = cosicrd.BucketClaimCRDName
	gvr := schema.GroupVersionResource{Group: cosicrd.Group, Version: cosicrd.Version, Resource: "bucketclaims"}

	withObliviateCRDTestMode(t, func() {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		mockK8s := mockK8sClient.NewMockKubernetesClient(ctrl)
		dynamicClient = nil

		claim := &unstructured.Unstructured{}
		claim.SetAPIVersion(cosicrd.Group + "/" + cosicrd.Version)
		claim.SetKind("BucketClaim")
		claim.SetNamespace("default")
		claim.SetName("claim-1")
		claim.SetFinalizers([]string{"objectstorage.k8s.io/protection"})
		fakeDynamic := fakedynamic.NewSimpleDynamicClientWithCustomListKinds(
			runtime.NewScheme(), map[schema.GroupVersionResource]string{gvr: "BucketClaimList"}, claim)

		managed := tridentManagedCOSICRD(cosiCRD)
		managed.Spec.Group = cosicrd.Group
		managed.Spec.Names.Plural = "bucketclaims"

		expectCOSIOwnershipPrePass(mockK8s)
		for _, crdName := range getAllTridentCRDs() {
			if crdName != cosiCRD {
				mockK8s.EXPECT().CheckCRDExists(crdName).Return(false, nil).Times(2)
			}
		}
		mockK8s.EXPECT().CheckCRDExists(cosiCRD).Return(true, nil)
		mockK8s.EXPECT().GetCRD(cosiCRD).Return(managed, nil)
		mockK8s.EXPECT().CheckCRDExists(cosiCRD).Return(true, nil)
		mockK8s.EXPECT().GetCRD(cosiCRD).Return(managed, nil)
		mockK8s.EXPECT().DeleteCRD(cosiCRD).Return(nil)
		mockK8s.EXPECT().CheckCRDExists(cosiCRD).Return(false, nil)

		assert.NoError(t, ObliviateCRDs(mockK8s, nil, nil, fakeDynamic, normalTimeout, []string{}))

		got, err := fakeDynamic.Resource(gvr).Namespace("default").Get(testCtx, "claim-1", metav1.GetOptions{})
		assert.NoError(t, err)
		assert.Empty(t, got.GetFinalizers())
	})
}

func TestTridentManagedCOSICRDNames(t *testing.T) {
	const foreignCRD = "buckets.objectstorage.k8s.io"

	notFound := &apierrors.StatusError{ErrStatus: metav1.Status{Reason: metav1.StatusReasonNotFound}}

	foreignOwned := createTestCRD(foreignCRD, false, false)
	foreignOwned.Labels = map[string]string{cosicrd.ManagedByLabel: "cosi-driver.example.com"}

	unlabelled := createTestCRD(foreignCRD, false, false)

	tests := []struct {
		name     string
		mockFunc func(*mockK8sClient.MockKubernetesClient)
		want     []string
		wantErr  bool
	}{
		{
			name: "AllTridentManaged",
			mockFunc: func(mockK8s *mockK8sClient.MockKubernetesClient) {
				expectCOSIOwnershipPrePass(mockK8s)
			},
			want: k8sclient.COSICRDNames(),
		},
		{
			name: "AbsentCRDsStayInTheList",
			mockFunc: func(mockK8s *mockK8sClient.MockKubernetesClient) {
				for _, crdName := range k8sclient.COSICRDNames() {
					mockK8s.EXPECT().GetCRD(crdName).Return(nil, notFound)
				}
			},
			want: k8sclient.COSICRDNames(),
		},
		{
			name: "ForeignProviderCRDIsDropped",
			mockFunc: func(mockK8s *mockK8sClient.MockKubernetesClient) {
				for _, crdName := range k8sclient.COSICRDNames() {
					if crdName == foreignCRD {
						mockK8s.EXPECT().GetCRD(crdName).Return(foreignOwned, nil)
						continue
					}
					mockK8s.EXPECT().GetCRD(crdName).Return(tridentManagedCOSICRD(crdName), nil)
				}
			},
			want: withoutCRD(k8sclient.COSICRDNames(), foreignCRD),
		},
		{
			name: "UnlabelledCRDIsDropped",
			mockFunc: func(mockK8s *mockK8sClient.MockKubernetesClient) {
				for _, crdName := range k8sclient.COSICRDNames() {
					if crdName == foreignCRD {
						mockK8s.EXPECT().GetCRD(crdName).Return(unlabelled, nil)
						continue
					}
					mockK8s.EXPECT().GetCRD(crdName).Return(tridentManagedCOSICRD(crdName), nil)
				}
			},
			want: withoutCRD(k8sclient.COSICRDNames(), foreignCRD),
		},
		{
			name: "APIErrorIsReturned",
			mockFunc: func(mockK8s *mockK8sClient.MockKubernetesClient) {
				mockK8s.EXPECT().GetCRD(gomock.Any()).Return(nil, fmt.Errorf("api error"))
			},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			withObliviateCRDTestMode(t, func() {
				ctrl := gomock.NewController(t)
				defer ctrl.Finish()

				mockK8s := mockK8sClient.NewMockKubernetesClient(ctrl)
				k8sClient = mockK8s

				tt.mockFunc(mockK8s)

				got, err := tridentManagedCOSICRDNames()

				if tt.wantErr {
					assert.Error(t, err)
					return
				}
				assert.NoError(t, err)
				assert.Equal(t, tt.want, got)
			})
		})
	}
}

func withoutCRD(crdNames []string, exclude string) []string {
	kept := make([]string, 0, len(crdNames))
	for _, crdName := range crdNames {
		if crdName != exclude {
			kept = append(kept, crdName)
		}
	}
	return kept
}

// typedCRCleanup describes one typed Trident or operator CR delete function under test.
type typedCRCleanup struct {
	name          string
	crd           string
	clusterScoped bool
	operator      bool
	newObj        func(metav1.ObjectMeta) runtime.Object
	deleteFn      func() error
}

func typedCRCleanups() []typedCRCleanup {
	return []typedCRCleanup{
		{
			name:     "Versions",
			crd:      "tridentversions.trident.netapp.io",
			deleteFn: deleteVersions,
			newObj:   func(m metav1.ObjectMeta) runtime.Object { return &tridentv1.TridentVersion{ObjectMeta: m} },
		},
		{
			name:     "BackendConfigs",
			crd:      "tridentbackendconfigs.trident.netapp.io",
			deleteFn: deleteBackendConfigs,
			newObj: func(m metav1.ObjectMeta) runtime.Object {
				return &tridentv1.TridentBackendConfig{ObjectMeta: m}
			},
		},
		{
			name:     "Backends",
			crd:      "tridentbackends.trident.netapp.io",
			deleteFn: deleteBackends,
			newObj:   func(m metav1.ObjectMeta) runtime.Object { return &tridentv1.TridentBackend{ObjectMeta: m} },
		},
		{
			name:     "ObjectStores",
			crd:      "tridentobjectstores.trident.netapp.io",
			deleteFn: deleteObjectStores,
			newObj:   func(m metav1.ObjectMeta) runtime.Object { return &tridentv1.TridentObjectStore{ObjectMeta: m} },
		},
		{
			name:     "StorageClasses",
			crd:      "tridentstorageclasses.trident.netapp.io",
			deleteFn: deleteStorageClasses,
			newObj:   func(m metav1.ObjectMeta) runtime.Object { return &tridentv1.TridentStorageClass{ObjectMeta: m} },
		},
		{
			name:     "MirrorRelationships",
			crd:      "tridentmirrorrelationships.trident.netapp.io",
			deleteFn: deleteTridentMirrorRelationships,
			newObj: func(m metav1.ObjectMeta) runtime.Object {
				return &tridentv1.TridentMirrorRelationship{ObjectMeta: m}
			},
		},
		{
			name:     "ActionMirrorUpdates",
			crd:      "tridentactionmirrorupdates.trident.netapp.io",
			deleteFn: deleteTridentActionMirrorUpdates,
			newObj: func(m metav1.ObjectMeta) runtime.Object {
				return &tridentv1.TridentActionMirrorUpdate{ObjectMeta: m}
			},
		},
		{
			name:     "SnapshotInfos",
			crd:      "tridentsnapshotinfos.trident.netapp.io",
			deleteFn: deleteTridentSnapshotInfos,
			newObj:   func(m metav1.ObjectMeta) runtime.Object { return &tridentv1.TridentSnapshotInfo{ObjectMeta: m} },
		},
		{
			name:     "Volumes",
			crd:      "tridentvolumes.trident.netapp.io",
			deleteFn: deleteVolumes,
			newObj:   func(m metav1.ObjectMeta) runtime.Object { return &tridentv1.TridentVolume{ObjectMeta: m} },
		},
		{
			name:     "Nodes",
			crd:      "tridentnodes.trident.netapp.io",
			deleteFn: deleteNodes,
			newObj:   func(m metav1.ObjectMeta) runtime.Object { return &tridentv1.TridentNode{ObjectMeta: m} },
		},
		{
			name:     "Transactions",
			crd:      "tridenttransactions.trident.netapp.io",
			deleteFn: deleteTransactions,
			newObj:   func(m metav1.ObjectMeta) runtime.Object { return &tridentv1.TridentTransaction{ObjectMeta: m} },
		},
		{
			name:     "Snapshots",
			crd:      "tridentsnapshots.trident.netapp.io",
			deleteFn: deleteSnapshots,
			newObj:   func(m metav1.ObjectMeta) runtime.Object { return &tridentv1.TridentSnapshot{ObjectMeta: m} },
		},
		{
			name:     "GroupSnapshots",
			crd:      "tridentgroupsnapshots.trident.netapp.io",
			deleteFn: deleteGroupSnapshots,
			newObj: func(m metav1.ObjectMeta) runtime.Object {
				return &tridentv1.TridentGroupSnapshot{ObjectMeta: m}
			},
		},
		{
			name:     "VolumePublications",
			crd:      "tridentvolumepublications.trident.netapp.io",
			deleteFn: deleteVolumePublications,
			newObj: func(m metav1.ObjectMeta) runtime.Object {
				return &tridentv1.TridentVolumePublication{ObjectMeta: m}
			},
		},
		{
			name:     "VolumeReferences",
			crd:      "tridentvolumereferences.trident.netapp.io",
			deleteFn: deleteVolumeReferences,
			newObj: func(m metav1.ObjectMeta) runtime.Object {
				return &tridentv1.TridentVolumeReference{ObjectMeta: m}
			},
		},
		{
			name:     "ActionSnapshotRestores",
			crd:      "tridentactionsnapshotrestores.trident.netapp.io",
			deleteFn: deleteActionSnapshotRestores,
			newObj: func(m metav1.ObjectMeta) runtime.Object {
				return &tridentv1.TridentActionSnapshotRestore{ObjectMeta: m}
			},
		},
		{
			name:     "VolumeMoves",
			crd:      "tridentvolumemoves.trident.netapp.io",
			deleteFn: deleteVolumeMoves,
			newObj:   func(m metav1.ObjectMeta) runtime.Object { return &tridentv1.TridentVolumeMove{ObjectMeta: m} },
		},
		{
			name:     "NodeRemediations",
			crd:      "tridentnoderemediations.trident.netapp.io",
			deleteFn: deleteNodeRemediations,
			newObj: func(m metav1.ObjectMeta) runtime.Object {
				return &tridentv1.TridentNodeRemediation{ObjectMeta: m}
			},
		},
		{
			name:     "NodeRemediationTemplates",
			crd:      "tridentnoderemediationtemplates.trident.netapp.io",
			deleteFn: deleteNodeRemediationTemplates,
			newObj: func(m metav1.ObjectMeta) runtime.Object {
				return &tridentv1.TridentNodeRemediationTemplate{ObjectMeta: m}
			},
		},
		{
			name:          "AutogrowPolicies",
			crd:           "tridentautogrowpolicies.trident.netapp.io",
			clusterScoped: true,
			deleteFn:      deleteTridentAutogrowPolicies,
			newObj: func(m metav1.ObjectMeta) runtime.Object {
				return &tridentv1.TridentAutogrowPolicy{ObjectMeta: m}
			},
		},
		{
			name:     "AutogrowRequestInternals",
			crd:      "tridentautogrowrequestinternals.trident.netapp.io",
			deleteFn: deleteTridentAutogrowRequestInternals,
			newObj: func(m metav1.ObjectMeta) runtime.Object {
				return &tridentv1.TridentAutogrowRequestInternal{ObjectMeta: m}
			},
		},
		{
			name:          "Configurators",
			crd:           "tridentconfigurators.trident.netapp.io",
			clusterScoped: true,
			operator:      true,
			deleteFn:      deleteTridentConfigurators,
			newObj: func(m metav1.ObjectMeta) runtime.Object {
				return &operatorv1.TridentConfigurator{ObjectMeta: m}
			},
		},
		{
			name:          "Orchestrators",
			crd:           "tridentorchestrators.trident.netapp.io",
			clusterScoped: true,
			operator:      true,
			deleteFn:      deleteTridentOrchestrators,
			newObj: func(m metav1.ObjectMeta) runtime.Object {
				return &operatorv1.TridentOrchestrator{ObjectMeta: m}
			},
		},
	}
}

// failNthReactor fails every call of the given verb from the nth one on, letting earlier calls
// fall through to the object tracker.
func failNthReactor(f *k8stesting.Fake, verb string, n int, err error) {
	calls := 0
	f.PrependReactor(verb, "*", func(action k8stesting.Action) (bool, runtime.Object, error) {
		calls++
		if calls < n {
			return false, nil, nil
		}
		return true, nil, err
	})
}

// uniqueNames returns names with repeats removed, keeping the first occurrence of each.
func uniqueNames(names []string) []string {
	seen := make(map[string]bool, len(names))
	var unique []string
	for _, name := range names {
		if !seen[name] {
			seen[name] = true
			unique = append(unique, name)
		}
	}
	return unique
}

// TestDeleteTypedCRs pins that every typed CR delete function deletes the CRs that are not yet
// terminating, then strips the Trident finalizer from what is left and deletes it, and that each
// failing API call is returned.
func TestDeleteTypedCRs(t *testing.T) {
	const (
		active      = "active"
		terminating = "terminating"
	)
	notFound := &apierrors.StatusError{ErrStatus: metav1.Status{Reason: metav1.StatusReasonNotFound}}

	tests := []struct {
		name        string
		crdExists   bool
		crdErr      error
		objects     []string
		reactors    func(f *k8stesting.Fake)
		assertErr   assert.ErrorAssertionFunc
		wantDeleted []string
		wantUpdated []string
	}{
		{
			name:      "CRDCheckError",
			crdErr:    fmt.Errorf("api error"),
			assertErr: errorContainsFn("api error"),
		},
		{
			name:      "CRDNotPresent",
			assertErr: assert.NoError,
		},
		{
			name:      "ListError",
			crdExists: true,
			reactors:  func(f *k8stesting.Fake) { failNthReactor(f, "list", 1, fmt.Errorf("list error")) },
			assertErr: errorContainsFn("list error"),
		},
		{
			name:      "NoResources",
			crdExists: true,
			assertErr: assert.NoError,
		},
		{
			name:        "ResourcesDeleted",
			crdExists:   true,
			objects:     []string{active, terminating},
			assertErr:   assert.NoError,
			wantDeleted: []string{active, terminating},
			wantUpdated: []string{terminating},
		},
		{
			name:      "SecondListError",
			crdExists: true,
			objects:   []string{terminating},
			reactors:  func(f *k8stesting.Fake) { failNthReactor(f, "list", 2, fmt.Errorf("list error")) },
			assertErr: errorContainsFn("list error"),
		},
		{
			name:        "FinalizerUpdateError",
			crdExists:   true,
			objects:     []string{terminating},
			reactors:    func(f *k8stesting.Fake) { failNthReactor(f, "update", 1, fmt.Errorf("update error")) },
			assertErr:   errorContainsFn("update error"),
			wantUpdated: []string{terminating},
		},
		{
			name:        "FinalizerUpdateNotFound",
			crdExists:   true,
			objects:     []string{terminating},
			reactors:    func(f *k8stesting.Fake) { failNthReactor(f, "update", 1, notFound) },
			assertErr:   assert.NoError,
			wantUpdated: []string{terminating},
		},
		{
			name:        "DeleteError",
			crdExists:   true,
			objects:     []string{terminating},
			reactors:    func(f *k8stesting.Fake) { failNthReactor(f, "delete", 1, fmt.Errorf("delete error")) },
			assertErr:   errorContainsFn("object terminating was not deleted after"),
			wantDeleted: []string{terminating},
			wantUpdated: []string{terminating},
		},
	}

	for _, res := range typedCRCleanups() {
		for _, tt := range tests {
			t.Run(res.name+"/"+tt.name, func(t *testing.T) {
				withObliviateCRDTestMode(t, func() {
					ctrl := gomock.NewController(t)
					defer ctrl.Finish()

					mockK8s := mockK8sClient.NewMockKubernetesClient(ctrl)
					mockK8s.EXPECT().CheckCRDExists(res.crd).Return(tt.crdExists, tt.crdErr).Times(1)
					k8sClient = mockK8s

					namespace := "trident"
					if res.clusterScoped {
						namespace = ""
					}
					objects := make([]runtime.Object, 0, len(tt.objects))
					for _, name := range tt.objects {
						meta := metav1.ObjectMeta{
							Name:       name,
							Namespace:  namespace,
							Finalizers: []string{tridentv1.TridentFinalizerName},
						}
						if name == terminating {
							meta.DeletionTimestamp = new(metav1.NewTime(time.Now()))
						}
						objects = append(objects, res.newObj(meta))
					}

					var fake *k8stesting.Fake
					if res.operator {
						clientset := fakeOperatorClient.NewSimpleClientset(objects...)
						operatorCrdClientSet = clientset
						fake = &clientset.Fake
					} else {
						clientset := fakeTridentClient.NewSimpleClientset(objects...)
						crdClientset = clientset
						fake = &clientset.Fake
					}
					if tt.reactors != nil {
						tt.reactors(fake)
					}

					err := res.deleteFn()

					tt.assertErr(t, err, "the delete function must return the failing API call's error, or none")

					var deleted, updated []string
					for _, action := range fake.Actions() {
						switch a := action.(type) {
						case k8stesting.DeleteAction:
							deleted = append(deleted, a.GetName())
						case k8stesting.UpdateAction:
							obj := a.GetObject().(metav1.Object)
							updated = append(updated, obj.GetName())
							assert.Empty(t, obj.GetFinalizers(),
								"the finalizer update must send %s without its Trident finalizer", obj.GetName())
						}
					}
					// deleteWithRetry repeats a failing delete, so only the set of deleted names is stable.
					assert.ElementsMatch(t, tt.wantDeleted, uniqueNames(deleted),
						"only the CRs not yet terminating, then the ones left after the finalizer update, are deleted")
					assert.ElementsMatch(t, tt.wantUpdated, updated,
						"only the CRs still present after the first delete pass get their finalizers removed")
				})
			})
		}
	}
}

// TestDeleteBucketsAndAccesses pins that the bucket and bucket access delete functions delete
// every listed CR, ignore a CR that is already gone, and return any other API error.
func TestDeleteBucketsAndAccesses(t *testing.T) {
	resources := []struct {
		name     string
		crd      string
		resource string
		newObj   func(metav1.ObjectMeta) runtime.Object
		deleteFn func() error
	}{
		{
			name:     "Buckets",
			crd:      "tridentbuckets.trident.netapp.io",
			resource: "tridentbuckets",
			deleteFn: deleteBuckets,
			newObj:   func(m metav1.ObjectMeta) runtime.Object { return &tridentv1.TridentBucket{ObjectMeta: m} },
		},
		{
			name:     "BucketAccesses",
			crd:      "tridentbucketaccesses.trident.netapp.io",
			resource: "tridentbucketaccesses",
			deleteFn: deleteBucketAccesses,
			newObj:   func(m metav1.ObjectMeta) runtime.Object { return &tridentv1.TridentBucketAccess{ObjectMeta: m} },
		},
	}

	notFound := &apierrors.StatusError{ErrStatus: metav1.Status{Reason: metav1.StatusReasonNotFound}}

	tests := []struct {
		name       string
		crdExists  bool
		crdErr     error
		withObject bool
		reactors   func(f *k8stesting.Fake)
		assertErr  assert.ErrorAssertionFunc
		wantGone   bool
	}{
		{
			name:      "CRDCheckError",
			crdErr:    fmt.Errorf("api error"),
			assertErr: errorContainsFn("api error"),
		},
		{name: "CRDNotPresent", assertErr: assert.NoError},
		{
			name:      "ListError",
			crdExists: true,
			reactors:  func(f *k8stesting.Fake) { failNthReactor(f, "list", 1, fmt.Errorf("list error")) },
			assertErr: errorContainsFn("list error"),
		},
		{name: "ResourcesDeleted", crdExists: true, withObject: true, assertErr: assert.NoError, wantGone: true},
		{
			name:       "DeleteNotFound",
			crdExists:  true,
			withObject: true,
			reactors:   func(f *k8stesting.Fake) { failNthReactor(f, "delete", 1, notFound) },
			assertErr:  assert.NoError,
		},
		{
			name:       "DeleteError",
			crdExists:  true,
			withObject: true,
			reactors:   func(f *k8stesting.Fake) { failNthReactor(f, "delete", 1, fmt.Errorf("delete error")) },
			assertErr:  errorContainsFn("delete error"),
		},
	}

	for _, res := range resources {
		for _, tt := range tests {
			t.Run(res.name+"/"+tt.name, func(t *testing.T) {
				withObliviateCRDTestMode(t, func() {
					ctrl := gomock.NewController(t)
					defer ctrl.Finish()

					mockK8s := mockK8sClient.NewMockKubernetesClient(ctrl)
					mockK8s.EXPECT().CheckCRDExists(res.crd).Return(tt.crdExists, tt.crdErr).Times(1)
					k8sClient = mockK8s

					var objects []runtime.Object
					if tt.withObject {
						objects = append(objects, res.newObj(metav1.ObjectMeta{Name: "bucket", Namespace: "trident"}))
					}
					clientset := fakeTridentClient.NewSimpleClientset(objects...)
					if tt.reactors != nil {
						tt.reactors(&clientset.Fake)
					}
					crdClientset = clientset

					err := res.deleteFn()

					tt.assertErr(t, err, "the delete function must return a failing API call's error, or none")
					if tt.wantGone {
						_, err = clientset.Tracker().Get(schema.GroupVersionResource{
							Group: "trident.netapp.io", Version: "v1", Resource: res.resource,
						}, "trident", "bucket")
						assert.True(t, apierrors.IsNotFound(err), "the listed CR must be deleted")
					}
				})
			})
		}
	}
}

func newCOSIObject(kind, namespace, name string, finalizers []string) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{}
	obj.SetAPIVersion(cosicrd.Group + "/" + cosicrd.Version)
	obj.SetKind(kind)
	obj.SetNamespace(namespace)
	obj.SetName(name)
	obj.SetFinalizers(finalizers)
	return obj
}

func newCOSISecret(name string, finalizers []string) *unstructured.Unstructured {
	secret := &unstructured.Unstructured{}
	secret.SetAPIVersion("v1")
	secret.SetKind("Secret")
	secret.SetNamespace("default")
	secret.SetName(name)
	secret.SetFinalizers(finalizers)
	return secret
}

// TestDeleteCOSICRs pins that deleteCOSICRs strips the finalizers from every CR of a
// Trident-managed COSI CRD and from the credentials Secrets a BucketAccess names, leaves a
// foreign COSI CRD's CRs alone, and wraps each failing API call in its own message.
func TestDeleteCOSICRs(t *testing.T) {
	const protection = "objectstorage.k8s.io/protection"

	claimGVR := schema.GroupVersionResource{Group: cosicrd.Group, Version: cosicrd.Version, Resource: "bucketclaims"}
	accessGVR := schema.GroupVersionResource{Group: cosicrd.Group, Version: cosicrd.Version, Resource: "bucketaccesses"}
	gvrByKind := map[string]schema.GroupVersionResource{
		"BucketClaim":  claimGVR,
		"BucketAccess": accessGVR,
		"Secret":       secretGVR,
	}

	managedCRD := func(name, plural string) *apiextensionsv1.CustomResourceDefinition {
		crd := tridentManagedCOSICRD(name)
		crd.Spec.Group = cosicrd.Group
		crd.Spec.Names.Plural = plural
		return crd
	}
	accessWithClaims := func(finalizers []string, claims ...interface{}) *unstructured.Unstructured {
		access := newCOSIObject("BucketAccess", "default", "access-1", finalizers)
		if claims != nil {
			require.NoError(t, unstructured.SetNestedSlice(access.Object, claims, "spec", "bucketClaims"),
				"the test BucketAccess must accept its bucketClaims")
		}
		return access
	}
	secretClaim := map[string]interface{}{"accessSecretName": "secret-1"}

	tests := []struct {
		name               string
		crdName            string
		mockFunc           func(*mockK8sClient.MockKubernetesClient)
		objects            []runtime.Object
		reactors           func(f *k8stesting.Fake)
		assertErr          assert.ErrorAssertionFunc
		wantCleared        []schema.GroupVersionResource
		wantFinalizersKept bool
	}{
		{
			name:    "CRDCheckError",
			crdName: cosicrd.BucketClaimCRDName,
			mockFunc: func(m *mockK8sClient.MockKubernetesClient) {
				m.EXPECT().CheckCRDExists(cosicrd.BucketClaimCRDName).Return(false, fmt.Errorf("api error")).Times(1)
			},
			assertErr: errorContainsFn("api error"),
		},
		{
			name:    "CRDNotPresent",
			crdName: cosicrd.BucketClaimCRDName,
			mockFunc: func(m *mockK8sClient.MockKubernetesClient) {
				m.EXPECT().CheckCRDExists(cosicrd.BucketClaimCRDName).Return(false, nil).Times(1)
			},
			assertErr: assert.NoError,
		},
		{
			name:    "GetCRDError",
			crdName: cosicrd.BucketClaimCRDName,
			mockFunc: func(m *mockK8sClient.MockKubernetesClient) {
				m.EXPECT().CheckCRDExists(cosicrd.BucketClaimCRDName).Return(true, nil).Times(1)
				m.EXPECT().GetCRD(cosicrd.BucketClaimCRDName).Return(nil, fmt.Errorf("get error")).Times(1)
			},
			assertErr: errorContainsFn("get error"),
		},
		{
			name:    "ForeignCRDLeftAlone",
			crdName: cosicrd.BucketClaimCRDName,
			mockFunc: func(m *mockK8sClient.MockKubernetesClient) {
				m.EXPECT().CheckCRDExists(cosicrd.BucketClaimCRDName).Return(true, nil).Times(1)
				m.EXPECT().GetCRD(cosicrd.BucketClaimCRDName).
					Return(createTestCRD(cosicrd.BucketClaimCRDName, false, false), nil).Times(1)
			},
			objects: []runtime.Object{
				newCOSIObject("BucketClaim", "default", "claim-1", []string{protection}),
			},
			assertErr:          assert.NoError,
			wantFinalizersKept: true,
		},
		{
			name:    "ListError",
			crdName: cosicrd.BucketClaimCRDName,
			mockFunc: func(m *mockK8sClient.MockKubernetesClient) {
				m.EXPECT().CheckCRDExists(cosicrd.BucketClaimCRDName).Return(true, nil).Times(1)
				m.EXPECT().GetCRD(cosicrd.BucketClaimCRDName).
					Return(managedCRD(cosicrd.BucketClaimCRDName, "bucketclaims"), nil).Times(1)
			},
			reactors:  func(f *k8stesting.Fake) { failNthReactor(f, "list", 1, fmt.Errorf("list error")) },
			assertErr: errorContainsFn("could not list " + cosicrd.BucketClaimCRDName),
		},
		{
			name:    "ClaimsCleared",
			crdName: cosicrd.BucketClaimCRDName,
			mockFunc: func(m *mockK8sClient.MockKubernetesClient) {
				m.EXPECT().CheckCRDExists(cosicrd.BucketClaimCRDName).Return(true, nil).Times(1)
				m.EXPECT().GetCRD(cosicrd.BucketClaimCRDName).
					Return(managedCRD(cosicrd.BucketClaimCRDName, "bucketclaims"), nil).Times(1)
			},
			objects: []runtime.Object{
				newCOSIObject("BucketClaim", "default", "claim-1", []string{protection}),
				newCOSIObject("BucketClaim", "default", "claim-2", nil),
			},
			assertErr:   assert.NoError,
			wantCleared: []schema.GroupVersionResource{claimGVR},
		},
		{
			name:    "ClaimUpdateError",
			crdName: cosicrd.BucketClaimCRDName,
			mockFunc: func(m *mockK8sClient.MockKubernetesClient) {
				m.EXPECT().CheckCRDExists(cosicrd.BucketClaimCRDName).Return(true, nil).Times(1)
				m.EXPECT().GetCRD(cosicrd.BucketClaimCRDName).
					Return(managedCRD(cosicrd.BucketClaimCRDName, "bucketclaims"), nil).Times(1)
			},
			objects:   []runtime.Object{newCOSIObject("BucketClaim", "default", "claim-1", []string{protection})},
			reactors:  func(f *k8stesting.Fake) { failNthReactor(f, "update", 1, fmt.Errorf("update error")) },
			assertErr: errorContainsFn("could not remove finalizers from " + cosicrd.BucketClaimCRDName + " claim-1"),
		},
		{
			name:    "AccessWithoutClaims",
			crdName: cosicrd.BucketAccessCRDName,
			mockFunc: func(m *mockK8sClient.MockKubernetesClient) {
				m.EXPECT().CheckCRDExists(cosicrd.BucketAccessCRDName).Return(true, nil).Times(1)
				m.EXPECT().GetCRD(cosicrd.BucketAccessCRDName).
					Return(managedCRD(cosicrd.BucketAccessCRDName, "bucketaccesses"), nil).Times(1)
			},
			objects:     []runtime.Object{accessWithClaims([]string{protection})},
			assertErr:   assert.NoError,
			wantCleared: []schema.GroupVersionResource{accessGVR},
		},
		{
			name:    "AccessSecretCleared",
			crdName: cosicrd.BucketAccessCRDName,
			mockFunc: func(m *mockK8sClient.MockKubernetesClient) {
				m.EXPECT().CheckCRDExists(cosicrd.BucketAccessCRDName).Return(true, nil).Times(1)
				m.EXPECT().GetCRD(cosicrd.BucketAccessCRDName).
					Return(managedCRD(cosicrd.BucketAccessCRDName, "bucketaccesses"), nil).Times(1)
			},
			objects: []runtime.Object{
				accessWithClaims([]string{protection}, "not-a-map", map[string]interface{}{}, secretClaim),
				newCOSISecret("secret-1", []string{protection}),
			},
			assertErr:   assert.NoError,
			wantCleared: []schema.GroupVersionResource{accessGVR, secretGVR},
		},
		{
			name:    "AccessSecretWithoutFinalizers",
			crdName: cosicrd.BucketAccessCRDName,
			mockFunc: func(m *mockK8sClient.MockKubernetesClient) {
				m.EXPECT().CheckCRDExists(cosicrd.BucketAccessCRDName).Return(true, nil).Times(1)
				m.EXPECT().GetCRD(cosicrd.BucketAccessCRDName).
					Return(managedCRD(cosicrd.BucketAccessCRDName, "bucketaccesses"), nil).Times(1)
			},
			objects: []runtime.Object{
				accessWithClaims(nil, secretClaim),
				newCOSISecret("secret-1", nil),
			},
			assertErr: assert.NoError,
		},
		{
			name:    "AccessSecretNotFound",
			crdName: cosicrd.BucketAccessCRDName,
			mockFunc: func(m *mockK8sClient.MockKubernetesClient) {
				m.EXPECT().CheckCRDExists(cosicrd.BucketAccessCRDName).Return(true, nil).Times(1)
				m.EXPECT().GetCRD(cosicrd.BucketAccessCRDName).
					Return(managedCRD(cosicrd.BucketAccessCRDName, "bucketaccesses"), nil).Times(1)
			},
			objects:     []runtime.Object{accessWithClaims([]string{protection}, secretClaim)},
			assertErr:   assert.NoError,
			wantCleared: []schema.GroupVersionResource{accessGVR},
		},
		{
			name:    "AccessSecretGetError",
			crdName: cosicrd.BucketAccessCRDName,
			mockFunc: func(m *mockK8sClient.MockKubernetesClient) {
				m.EXPECT().CheckCRDExists(cosicrd.BucketAccessCRDName).Return(true, nil).Times(1)
				m.EXPECT().GetCRD(cosicrd.BucketAccessCRDName).
					Return(managedCRD(cosicrd.BucketAccessCRDName, "bucketaccesses"), nil).Times(1)
			},
			objects:   []runtime.Object{accessWithClaims([]string{protection}, secretClaim)},
			reactors:  func(f *k8stesting.Fake) { failNthReactor(f, "get", 1, fmt.Errorf("get error")) },
			assertErr: errorContainsFn("could not retrieve COSI credentials secret secret-1"),
		},
		{
			name:    "AccessSecretUpdateError",
			crdName: cosicrd.BucketAccessCRDName,
			mockFunc: func(m *mockK8sClient.MockKubernetesClient) {
				m.EXPECT().CheckCRDExists(cosicrd.BucketAccessCRDName).Return(true, nil).Times(1)
				m.EXPECT().GetCRD(cosicrd.BucketAccessCRDName).
					Return(managedCRD(cosicrd.BucketAccessCRDName, "bucketaccesses"), nil).Times(1)
			},
			objects: []runtime.Object{
				accessWithClaims([]string{protection}, secretClaim),
				newCOSISecret("secret-1", []string{protection}),
			},
			reactors:  func(f *k8stesting.Fake) { failNthReactor(f, "update", 1, fmt.Errorf("update error")) },
			assertErr: errorContainsFn("could not remove finalizers from COSI credentials secret secret-1"),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			withObliviateCRDTestMode(t, func() {
				ctrl := gomock.NewController(t)
				defer ctrl.Finish()

				mockK8s := mockK8sClient.NewMockKubernetesClient(ctrl)
				tt.mockFunc(mockK8s)
				k8sClient = mockK8s

				fakeDynamic := fakedynamic.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
					map[schema.GroupVersionResource]string{
						claimGVR:  "BucketClaimList",
						accessGVR: "BucketAccessList",
						secretGVR: "SecretList",
					}, tt.objects...)
				if tt.reactors != nil {
					tt.reactors(&fakeDynamic.Fake)
				}
				dynamicClient = fakeDynamic

				err := deleteCOSICRs(tt.crdName)

				tt.assertErr(t, err, "deleteCOSICRs must return the failing API call's error, or none")
				if err != nil {
					return
				}

				var updated []schema.GroupVersionResource
				for _, action := range fakeDynamic.Actions() {
					if action.GetVerb() == "update" {
						updated = append(updated, action.GetResource())
					}
				}
				assert.ElementsMatch(t, tt.wantCleared, updated,
					"only objects that carry finalizers are updated")

				for _, obj := range tt.objects {
					want := obj.(*unstructured.Unstructured)
					got, err := fakeDynamic.Resource(gvrByKind[want.GetKind()]).Namespace(want.GetNamespace()).
						Get(testCtx, want.GetName(), metav1.GetOptions{})
					require.NoError(t, err, "%s %s must still exist", want.GetKind(), want.GetName())
					if tt.wantFinalizersKept {
						assert.Equal(t, want.GetFinalizers(), got.GetFinalizers(),
							"a foreign COSI CRD's %s %s must keep its finalizers", want.GetKind(), want.GetName())
					} else {
						assert.Empty(t, got.GetFinalizers(),
							"%s %s must be left without finalizers", want.GetKind(), want.GetName())
					}
				}
			})
		})
	}
}

// TestObliviateCRDCommandDirectModeWithClients pins that the obliviate crd command in direct mode
// runs the COSI ownership lookup with working clients and returns its error.
func TestObliviateCRDCommandDirectModeWithClients(t *testing.T) {
	firstCOSICRD := k8sclient.COSICRDNames()[0]

	tests := []struct {
		name      string
		mockFunc  func(*mockK8sClient.MockKubernetesClient)
		assertErr assert.ErrorAssertionFunc
	}{
		{
			name: "AllCRDsSkipped",
			mockFunc: func(mockK8s *mockK8sClient.MockKubernetesClient) {
				expectCOSIOwnershipPrePass(mockK8s)
			},
			assertErr: assert.NoError,
		},
		{
			name: "OwnershipLookupFails",
			mockFunc: func(mockK8s *mockK8sClient.MockKubernetesClient) {
				mockK8s.EXPECT().GetCRD(firstCOSICRD).Return(nil, fmt.Errorf("api error")).Times(1)
			},
			assertErr: errorContainsFn("could not retrieve COSI CRD " + firstCOSICRD),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// initLogging points the standard logger at stdout and resets its level and formatter.
			logger := log.StandardLogger()
			originalOut, originalFormatter, originalLevel := logger.Out, logger.Formatter, logger.GetLevel()
			originalDebug := Debug
			t.Cleanup(func() {
				logger.SetOutput(originalOut)
				logger.SetFormatter(originalFormatter)
				logger.SetLevel(originalLevel)
				Debug = originalDebug
			})

			originalInitClients := initClientsFunc
			t.Cleanup(func() { initClientsFunc = originalInitClients })
			initClientsFunc = func() error { return nil }

			withObliviateCRDTestMode(t, func() {
				ctrl := gomock.NewController(t)
				defer ctrl.Finish()

				mockK8s := mockK8sClient.NewMockKubernetesClient(ctrl)
				tt.mockFunc(mockK8s)
				k8sClient = mockK8s

				OperatingMode = ModeDirect
				forceObliviate = true
				skipCRDs = getAllTridentCRDs()

				err := obliviateCRDCmd.RunE(&cobra.Command{}, []string{})

				tt.assertErr(t, err, "the command must return the COSI ownership lookup error, or none")
			})
		})
	}
}
