package controller

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"go.uber.org/mock/gomock"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	ktesting "k8s.io/client-go/testing"

	"github.com/netapp/trident/frontend/crd/controller/indexers"
	k8shelper "github.com/netapp/trident/frontend/csi/controller_helpers/kubernetes"
	mockcore "github.com/netapp/trident/mocks/mock_core"
	mock_controller_crd "github.com/netapp/trident/mocks/mock_frontend/crd/controller"
	mockindexers "github.com/netapp/trident/mocks/mock_frontend/crd/controller/indexers"
	mockindexer "github.com/netapp/trident/mocks/mock_frontend/crd/controller/indexers/indexer"
	"github.com/netapp/trident/storage"
	"github.com/netapp/trident/utils/models"
)

func TestGetNodePods(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()

	orchestrator := mockcore.NewMockOrchestrator(mockCtrl)

	// Create a fake clientset with two pods on the desired node
	pod1, _, _ := getPodPvcAndVolExt("test1", "ns-1", nodeName)
	pod2, _, _ := getPodPvcAndVolExt("test2", "ns-2", nodeName)
	pod3, _, _ := getPodPvcAndVolExt("test3", "ns-3", "otherNode")
	kubeClient := GetTestKubernetesClientset(pod1, pod2, pod3)

	mockPvcGetter := mock_controller_crd.NewMockPVCGetter(mockCtrl)
	remediationUtils := NewNodeRemediationUtils(kubeClient, orchestrator, nil, mockPvcGetter)

	podList, err := remediationUtils.GetNodePods(ctx(), nodeName)
	assert.NoError(t, err)
	assert.Len(t, podList, 2)
	assert.Equal(t, pod1.Name, "test1-pod")
	assert.Equal(t, pod2.Name, "test2-pod")
}

func TestGetTridentVolumesOnNode(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()

	kubeClient := GetTestKubernetesClientset()

	orchestrator := mockcore.NewMockOrchestrator(mockCtrl)
	orchestrator.EXPECT().ListVolumePublicationsForNode(ctx(), nodeName).
		Return([]*models.VolumePublicationExternal{
			{
				VolumeName: "vol1",
				NodeName:   nodeName,
			},
		}, nil)
	mockPvcGetter := mock_controller_crd.NewMockPVCGetter(mockCtrl)
	remediationUtils := NewNodeRemediationUtils(kubeClient, orchestrator, nil, mockPvcGetter)

	tVols, err := remediationUtils.GetTridentVolumesOnNode(ctx(), nodeName)
	assert.NoError(t, err)
	assert.Len(t, tVols, 1)
	assert.Equal(t, tVols[0], "vol1")
}

func TestGetPVCtoTvolMap(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()

	orchestrator := mockcore.NewMockOrchestrator(mockCtrl)

	// Create PVCs with associated PV names
	pvc1 := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pvc1",
			Namespace: "ns1",
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			VolumeName: "pv-vol1",
		},
	}
	pvc2 := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pvc2",
			Namespace: "ns2",
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			VolumeName: "pv-vol2",
		},
	}

	// Mock orchestrator to return volumes for the PV names
	orchestrator.EXPECT().GetVolume(ctx(), "pv-vol1").
		Return(&storage.VolumeExternal{
			Config: &storage.VolumeConfig{
				Name:        "pv-vol1",
				RequestName: "prime-pvc1",
				Namespace:   "ns1",
			},
		}, nil)
	orchestrator.EXPECT().GetVolume(ctx(), "pv-vol2").
		Return(&storage.VolumeExternal{
			Config: &storage.VolumeConfig{
				Name:        "pv-vol2",
				RequestName: "prime-pvc2",
				Namespace:   "ns2",
			},
		}, nil)

	kubeClient := GetTestKubernetesClientset()
	mockPvcGetter := mock_controller_crd.NewMockPVCGetter(mockCtrl)
	remediationUtils := NewNodeRemediationUtils(kubeClient, orchestrator, nil, mockPvcGetter)

	pvcs := []*corev1.PersistentVolumeClaim{pvc1, pvc2}
	tvolMap := remediationUtils.GetPvcToTvolMap(ctx(), pvcs)

	assert.Len(t, tvolMap, 2)
	assert.Equal(t, "prime-pvc1", tvolMap["ns1/pvc1"].Config.RequestName)
	assert.Equal(t, "prime-pvc2", tvolMap["ns2/pvc2"].Config.RequestName)
	assert.Equal(t, "ns1", tvolMap["ns1/pvc1"].Config.Namespace)
	assert.Equal(t, "ns2", tvolMap["ns2/pvc2"].Config.Namespace)
	assert.Equal(t, "pv-vol1", tvolMap["ns1/pvc1"].Config.Name)
	assert.Equal(t, "pv-vol2", tvolMap["ns2/pvc2"].Config.Name)
}

func TestGetPVCtoTvolMap_EmptyPVCList(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()

	orchestrator := mockcore.NewMockOrchestrator(mockCtrl)
	kubeClient := GetTestKubernetesClientset()
	mockPvcGetter := mock_controller_crd.NewMockPVCGetter(mockCtrl)
	remediationUtils := NewNodeRemediationUtils(kubeClient, orchestrator, nil, mockPvcGetter)

	pvcs := []*corev1.PersistentVolumeClaim{}
	tvolMap := remediationUtils.GetPvcToTvolMap(ctx(), pvcs)

	assert.Len(t, tvolMap, 0)
}

func TestGetPVCtoTvolMap_PVCWithNoVolumeName(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()

	orchestrator := mockcore.NewMockOrchestrator(mockCtrl)

	// Create PVC without a volume name (unbound PVC)
	pvc1 := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pvc1",
			Namespace: "ns1",
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			VolumeName: "", // No volume name
		},
	}
	pvc2 := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pvc2",
			Namespace: "ns2",
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			VolumeName: "pv-vol2",
		},
	}

	// Only expect GetVolume to be called for pvc2
	orchestrator.EXPECT().GetVolume(ctx(), "pv-vol2").
		Return(&storage.VolumeExternal{
			Config: &storage.VolumeConfig{
				Name:        "pv-vol2",
				RequestName: "pvc2",
				Namespace:   "ns2",
			},
		}, nil)

	kubeClient := GetTestKubernetesClientset()
	mockPvcGetter := mock_controller_crd.NewMockPVCGetter(mockCtrl)
	remediationUtils := NewNodeRemediationUtils(kubeClient, orchestrator, nil, mockPvcGetter)

	pvcs := []*corev1.PersistentVolumeClaim{pvc1, pvc2}
	tvolMap := remediationUtils.GetPvcToTvolMap(ctx(), pvcs)

	// Only pvc2 should be in the map since pvc1 has no volume name
	assert.Len(t, tvolMap, 1)
	assert.NotNil(t, tvolMap["ns2/pvc2"])
	assert.Nil(t, tvolMap["ns1/pvc1"])
}

func TestGetPVCtoTvolMap_GetVolumeError(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()

	orchestrator := mockcore.NewMockOrchestrator(mockCtrl)

	pvc1 := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pvc1",
			Namespace: "ns1",
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			VolumeName: "pv-vol1",
		},
	}
	pvc2 := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pvc2",
			Namespace: "ns2",
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			VolumeName: "pv-vol2",
		},
	}

	// Mock GetVolume to fail for pvc1 but succeed for pvc2
	orchestrator.EXPECT().GetVolume(ctx(), "pv-vol1").
		Return(nil, fmt.Errorf("volume not found"))
	orchestrator.EXPECT().GetVolume(ctx(), "pv-vol2").
		Return(&storage.VolumeExternal{
			Config: &storage.VolumeConfig{
				Name:        "pv-vol2",
				RequestName: "pvc2",
				Namespace:   "ns2",
			},
		}, nil)

	kubeClient := GetTestKubernetesClientset()
	mockPvcGetter := mock_controller_crd.NewMockPVCGetter(mockCtrl)
	remediationUtils := NewNodeRemediationUtils(kubeClient, orchestrator, nil, mockPvcGetter)

	pvcs := []*corev1.PersistentVolumeClaim{pvc1, pvc2}
	tvolMap := remediationUtils.GetPvcToTvolMap(ctx(), pvcs)

	// Only pvc2 should be in the map since GetVolume failed for pvc1
	assert.Len(t, tvolMap, 1)
	assert.NotNil(t, tvolMap["ns2/pvc2"])
	assert.Nil(t, tvolMap["ns1/pvc1"])
}

// TestIsForceDetachSupported_AllVolumesSupported tests that the function returns true
// when all volumes used by the pod support force detach. This validates the success
// condition for force detach operations during node remediation.
func TestIsForceDetachSupported_AllVolumesSupported(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()
	orchestrator := mockcore.NewMockOrchestrator(mockCtrl)

	kubeClient := GetTestKubernetesClientset()
	mockPvcGetter := mock_controller_crd.NewMockPVCGetter(mockCtrl)
	remediationUtils := NewNodeRemediationUtils(kubeClient, orchestrator, nil, mockPvcGetter)

	pod, pvc, volExternal := getPodPvcAndVolExt("test", "test-namespace", nodeName)
	volExternal.Config.AccessInfo.PublishEnforcement = true

	pvcToTvolMap := map[string]*storage.VolumeExternal{
		fmt.Sprintf("%s/%s", pvc.Namespace, pvc.Name): volExternal,
	}

	supported := remediationUtils.isForceDetachSupported(ctx(), pod, pvcToTvolMap)
	assert.True(t, supported)
}

// TestIsForceDetachSupported_VolumeNotSupported tests that the function returns false
// when at least one volume doesn't support force detach. This validates that the
// function correctly identifies when force detach operations are not safe.
func TestIsForceDetachSupported_VolumeNotSupported(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()
	orchestrator := mockcore.NewMockOrchestrator(mockCtrl)

	kubeClient := GetTestKubernetesClientset()
	mockPvcGetter := mock_controller_crd.NewMockPVCGetter(mockCtrl)
	remediationUtils := NewNodeRemediationUtils(kubeClient, orchestrator, nil, mockPvcGetter)

	pod, pvc, volExternal := getPodPvcAndVolExt("test", "test-namespace", nodeName)
	volExternal.Config.AccessInfo.PublishEnforcement = false

	pvcToTvolMap := map[string]*storage.VolumeExternal{
		fmt.Sprintf("%s/%s", pvc.Namespace, pvc.Name): volExternal,
	}

	supported := remediationUtils.isForceDetachSupported(ctx(), pod, pvcToTvolMap)
	assert.False(t, supported)
}

func TestIsForceDetachSupported_NonTridentVol(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()
	orchestrator := mockcore.NewMockOrchestrator(mockCtrl)

	kubeClient := GetTestKubernetesClientset()
	mockPvcGetter := mock_controller_crd.NewMockPVCGetter(mockCtrl)
	remediationUtils := NewNodeRemediationUtils(kubeClient, orchestrator, nil, mockPvcGetter)

	pod, _, volExternal := getPodPvcAndVolExt("test", "test-namespace", nodeName)
	volExternal.Config.AccessInfo.PublishEnforcement = false

	pvcToTvolMap := map[string]*storage.VolumeExternal{}

	supported := remediationUtils.isForceDetachSupported(ctx(), pod, pvcToTvolMap)
	assert.False(t, supported)
}

// TestIsForceDetachSupported_PodNoPVCs tests that the function returns false
// when the pod has no PVCs. This validates handling of stateless pods that
// don't require volume operations during force detach.
func TestIsForceDetachSupported_PodNoPVCs(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()
	orchestrator := mockcore.NewMockOrchestrator(mockCtrl)

	kubeClient := GetTestKubernetesClientset()
	mockPvcGetter := mock_controller_crd.NewMockPVCGetter(mockCtrl)
	remediationUtils := NewNodeRemediationUtils(kubeClient, orchestrator, nil, mockPvcGetter)

	pod := getPodNoPVC("test", "test-namespace", nodeName)

	pvcToTvolMap := map[string]*storage.VolumeExternal{}
	supported := remediationUtils.isForceDetachSupported(ctx(), pod, pvcToTvolMap)
	assert.False(t, supported)
}

// TestIsForceDetachSupported_MultipleVolumes tests the function with multiple PVCs
// where some support force detach and others don't. This validates that all volumes
// must support force detach for the function to return true.
func TestIsForceDetachSupported_MultipleVolumesMixed(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()
	orchestrator := mockcore.NewMockOrchestrator(mockCtrl)

	kubeClient := GetTestKubernetesClientset()
	mockPvcGetter := mock_controller_crd.NewMockPVCGetter(mockCtrl)
	remediationUtils := NewNodeRemediationUtils(kubeClient, orchestrator, nil, mockPvcGetter)

	// Create pod with multiple PVCs
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-pod",
			Namespace: "test-namespace",
		},
		Spec: corev1.PodSpec{
			NodeName: nodeName,
			Volumes: []corev1.Volume{
				{
					Name: "vol1",
					VolumeSource: corev1.VolumeSource{
						PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
							ClaimName: "pvc1",
						},
					},
				},
				{
					Name: "vol2",
					VolumeSource: corev1.VolumeSource{
						PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
							ClaimName: "pvc2",
						},
					},
				},
			},
		},
	}

	pvc1 := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pvc1",
			Namespace: "test-namespace",
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			VolumeName: "vol1",
		},
	}

	pvc2 := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pvc2",
			Namespace: "test-namespace",
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			VolumeName: "vol2",
		},
	}

	volExternal1 := &storage.VolumeExternal{
		Config: &storage.VolumeConfig{
			Name: "vol1",
			AccessInfo: models.VolumeAccessInfo{
				PublishEnforcement: true,
			},
		},
	}

	volExternal2 := &storage.VolumeExternal{
		Config: &storage.VolumeConfig{
			Name: "vol2",
			AccessInfo: models.VolumeAccessInfo{
				PublishEnforcement: false,
			},
		},
	}

	pvcToTvolMap := map[string]*storage.VolumeExternal{
		fmt.Sprintf("%s/%s", pvc1.Namespace, pvc1.Name): volExternal1,
		fmt.Sprintf("%s/%s", pvc2.Namespace, pvc2.Name): volExternal2,
	}

	supported := remediationUtils.isForceDetachSupported(ctx(), pod, pvcToTvolMap)
	assert.False(t, supported)
}

// TestGetPodsToDelete tests the getPodsToDelete function with various scenarios
// using table-driven tests to validate pod deletion logic based on annotations
// and force detach support capabilities.
func TestGetPodsToDelete(t *testing.T) {
	testCases := map[string]struct {
		setupPods            func() []*corev1.Pod
		setupPvcToTvolMap    func() map[string]*storage.VolumeExternal
		expectedPodsToDelete []string
		description          string
	}{
		"RetainAnnotation": {
			setupPods: func() []*corev1.Pod {
				pod, _, _ := getPodPvcAndVolExt("retain", "test-namespace", nodeName)
				pod.Annotations = map[string]string{
					k8shelper.AnnPodRemediationPolicyAnnotation: k8shelper.PodRemediationPolicyRetain,
				}
				return []*corev1.Pod{pod}
			},
			setupPvcToTvolMap: func() map[string]*storage.VolumeExternal {
				_, _, volExternal := getPodPvcAndVolExt("retain", "test-namespace", nodeName)
				volExternal.Config.AccessInfo.PublishEnforcement = true
				return map[string]*storage.VolumeExternal{
					"test-namespace/test-pvc": volExternal,
				}
			},
			expectedPodsToDelete: []string{},
			description:          "pods with retain annotation should be skipped",
		},
		"DeleteAnnotation": {
			setupPods: func() []*corev1.Pod {
				pod, _, _ := getPodPvcAndVolExt("delete", "test-namespace", nodeName)
				pod.Annotations = map[string]string{
					k8shelper.AnnPodRemediationPolicyAnnotation: k8shelper.PodRemediationPolicyDelete,
				}
				return []*corev1.Pod{pod}
			},
			setupPvcToTvolMap: func() map[string]*storage.VolumeExternal {
				_, _, volExternal := getPodPvcAndVolExt("delete", "test-namespace", nodeName)
				volExternal.Config.AccessInfo.PublishEnforcement = false
				return map[string]*storage.VolumeExternal{
					"test-namespace/test-pvc": volExternal,
				}
			},
			expectedPodsToDelete: []string{"delete-pod"},
			description:          "pods with delete annotation should always be deleted",
		},
		"NoAnnotationForceDetachSupported": {
			setupPods: func() []*corev1.Pod {
				pod, _, _ := getPodPvcAndVolExt("supported", "test-namespace", nodeName)
				return []*corev1.Pod{pod}
			},
			setupPvcToTvolMap: func() map[string]*storage.VolumeExternal {
				_, _, volExternal := getPodPvcAndVolExt("supported", "test-namespace", nodeName)
				volExternal.Config.AccessInfo.PublishEnforcement = true
				return map[string]*storage.VolumeExternal{
					"test-namespace/test-pvc": volExternal,
				}
			},
			expectedPodsToDelete: []string{"supported-pod"},
			description:          "pods without annotation but with force detach support should be deleted",
		},
		"NoAnnotationForceDetachNotSupported": {
			setupPods: func() []*corev1.Pod {
				pod, _, _ := getPodPvcAndVolExt("unsupported-pod", "test-namespace", nodeName)
				return []*corev1.Pod{pod}
			},
			setupPvcToTvolMap: func() map[string]*storage.VolumeExternal {
				_, _, volExternal := getPodPvcAndVolExt("unsupported-pod", "test-namespace", nodeName)
				volExternal.Config.AccessInfo.PublishEnforcement = false
				return map[string]*storage.VolumeExternal{
					"test-namespace/test-pvc": volExternal,
				}
			},
			expectedPodsToDelete: []string{},
			description:          "pods without annotation and no force detach support should be skipped",
		},
		"StatelessPodNoPVCs": {
			setupPods: func() []*corev1.Pod {
				pod := getPodNoPVC("stateless", "test-namespace", nodeName)
				return []*corev1.Pod{pod}
			},
			setupPvcToTvolMap: func() map[string]*storage.VolumeExternal {
				return map[string]*storage.VolumeExternal{}
			},
			expectedPodsToDelete: []string{},
			description:          "stateless pods without PVCs should be skipped",
		},
		"MixedPods": {
			setupPods: func() []*corev1.Pod {
				podRetain, _, _ := getPodPvcAndVolExt("retain", "ns1", nodeName)
				podRetain.Annotations = map[string]string{
					k8shelper.AnnPodRemediationPolicyAnnotation: k8shelper.PodRemediationPolicyRetain,
				}

				podDelete, _, _ := getPodPvcAndVolExt("delete", "ns2", nodeName)
				podDelete.Annotations = map[string]string{
					k8shelper.AnnPodRemediationPolicyAnnotation: k8shelper.PodRemediationPolicyDelete,
				}

				podSupported, _, _ := getPodPvcAndVolExt("supported", "ns3", nodeName)

				podUnsupported, _, _ := getPodPvcAndVolExt("unsupported", "ns4", nodeName)

				podStateless := getPodNoPVC("stateless", "ns5", nodeName)

				return []*corev1.Pod{podRetain, podDelete, podSupported, podUnsupported, podStateless}
			},
			setupPvcToTvolMap: func() map[string]*storage.VolumeExternal {
				_, _, volExternal1 := getPodPvcAndVolExt("retain", "ns1", nodeName)
				volExternal1.Config.AccessInfo.PublishEnforcement = true

				_, _, volExternal2 := getPodPvcAndVolExt("delete", "ns2", nodeName)
				volExternal2.Config.AccessInfo.PublishEnforcement = false

				_, _, volExternal3 := getPodPvcAndVolExt("supported", "ns3", nodeName)
				volExternal3.Config.AccessInfo.PublishEnforcement = true

				_, _, volExternal4 := getPodPvcAndVolExt("unsupported", "ns4", nodeName)
				volExternal4.Config.AccessInfo.PublishEnforcement = false

				return map[string]*storage.VolumeExternal{
					"ns1/test-pvc": volExternal1,
					"ns2/test-pvc": volExternal2,
					"ns3/test-pvc": volExternal3,
					"ns4/test-pvc": volExternal4,
				}
			},
			expectedPodsToDelete: []string{"delete-pod", "supported-pod"},
			description:          "mixed scenario should only delete pods with delete annotation or force detach support",
		},
		"EmptyPodList": {
			setupPods: func() []*corev1.Pod {
				return []*corev1.Pod{}
			},
			setupPvcToTvolMap: func() map[string]*storage.VolumeExternal {
				return map[string]*storage.VolumeExternal{}
			},
			expectedPodsToDelete: []string{},
			description:          "empty pod list should return no pods to delete",
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			mockCtrl := gomock.NewController(t)
			defer mockCtrl.Finish()
			orchestrator := mockcore.NewMockOrchestrator(mockCtrl)

			kubeClient := GetTestKubernetesClientset()
			mockPvcGetter := mock_controller_crd.NewMockPVCGetter(mockCtrl)
			remediationUtils := NewNodeRemediationUtils(kubeClient, orchestrator, nil, mockPvcGetter)

			podList := tc.setupPods()
			pvcToTvolMap := tc.setupPvcToTvolMap()

			podsToDelete := remediationUtils.GetPodsToDelete(ctx(), podList, pvcToTvolMap)

			assert.Len(t, podsToDelete, len(tc.expectedPodsToDelete), tc.description)

			if len(tc.expectedPodsToDelete) > 0 {
				podNames := make([]string, len(podsToDelete))
				for i, pod := range podsToDelete {
					podNames[i] = pod.Name
				}

				for _, expectedName := range tc.expectedPodsToDelete {
					assert.Contains(t, podNames, expectedName, tc.description)
				}
			}
		})
	}
}

// TestForceDeletePod tests the forceDeletePod function with various scenarios
// using table-driven tests to validate pod deletion behavior including success
// cases, error handling, and edge cases.
func TestForceDeletePod(t *testing.T) {
	testCases := map[string]struct {
		description     string
		setupPod        func() *corev1.Pod
		setupKubeClient func(*corev1.Pod) kubernetes.Interface
		expectedError   bool
		errorContains   string
	}{
		"SuccessfulPodDeletion": {
			description: "Pod is successfully force deleted with zero grace period",
			setupPod: func() *corev1.Pod {
				return &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-pod",
						Namespace: "test-namespace",
					},
				}
			},
			setupKubeClient: func(pod *corev1.Pod) kubernetes.Interface {
				return GetTestKubernetesClientset(pod)
			},
			expectedError: false,
		},
		"PodNotFound": {
			description: "Pod deletion handles not found error gracefully",
			setupPod: func() *corev1.Pod {
				return &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "non-existent-pod",
						Namespace: "test-namespace",
					},
				}
			},
			setupKubeClient: func(pod *corev1.Pod) kubernetes.Interface {
				return GetTestKubernetesClientset()
			},
			expectedError: false,
		},
		"PodDeletionError": {
			description: "Pod deletion fails with API server error",
			setupPod: func() *corev1.Pod {
				return &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-pod",
						Namespace: "test-namespace",
					},
				}
			},
			setupKubeClient: func(pod *corev1.Pod) kubernetes.Interface {
				// Create a clientset that will return an error on delete
				kubeClient := GetTestKubernetesClientset(pod)
				kubeClient.PrependReactor("delete", "pods", func(action ktesting.Action) (handled bool,
					ret runtime.Object, err error,
				) {
					return true, nil, fmt.Errorf("API server error")
				})
				return kubeClient
			},
			expectedError: true,
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			mockCtrl := gomock.NewController(t)
			defer mockCtrl.Finish()
			orchestrator := mockcore.NewMockOrchestrator(mockCtrl)

			pod := tc.setupPod()
			kubeClient := tc.setupKubeClient(pod)
			mockPvcGetter := mock_controller_crd.NewMockPVCGetter(mockCtrl)
			remediationUtils := NewNodeRemediationUtils(kubeClient, orchestrator, nil, mockPvcGetter)

			err := remediationUtils.ForceDeletePod(ctx(), pod)

			if tc.expectedError {
				assert.Error(t, err, tc.description)
				if tc.errorContains != "" {
					assert.Contains(t, err.Error(), tc.errorContains, tc.description)
				}
			} else {
				assert.NoError(t, err, tc.description)
			}
		})
	}
}

func getPodNoPVC(name, namespace, nodeName string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Spec: corev1.PodSpec{
			NodeName: nodeName,
			Containers: []corev1.Container{
				{
					Name:  "mock-container",
					Image: "mock-image",
				},
			},
		},
	}
}

func getPodPvcAndVolExt(namePrefix, namespace, node string) (
	*corev1.Pod, *corev1.PersistentVolumeClaim, *storage.VolumeExternal,
) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      namePrefix + "-pod",
			Namespace: namespace,
		},
		Spec: corev1.PodSpec{
			NodeName: node,
			Containers: []corev1.Container{
				{
					Name:  "mock-container",
					Image: "mock-image",
					VolumeMounts: []corev1.VolumeMount{
						{
							Name:      "mock-mount",
							MountPath: "/test",
						},
					},
				},
			},
			Volumes: []corev1.Volume{
				{
					Name: namePrefix + "-pvc",
					VolumeSource: corev1.VolumeSource{
						PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
							ClaimName: "test-pvc",
						},
					},
				},
			},
		},
	}

	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-pvc",
			Namespace: namespace,
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			VolumeName: namePrefix + "-volume",
		},
	}

	volExternal := &storage.VolumeExternal{
		Config: &storage.VolumeConfig{
			Name:       namePrefix + "-volume",
			AccessInfo: models.VolumeAccessInfo{},
		},
	}
	return pod, pvc, volExternal
}

func getVolAttachment(name, pvName, nodeName string) *storagev1.VolumeAttachment {
	return &storagev1.VolumeAttachment{
		ObjectMeta: metav1.ObjectMeta{
			Name: name,
		},
		Spec: storagev1.VolumeAttachmentSpec{
			Attacher: "csi-driver",
			Source: storagev1.VolumeAttachmentSource{
				PersistentVolumeName: &pvName,
			},
			NodeName: nodeName,
		},
	}
}

func TestDeleteVolumeAttachment(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()

	va := getVolAttachment("test-volume", "test-pv", "test-node")

	type parameters struct {
		expectErr  bool
		kubeClient func() kubernetes.Interface
	}

	tests := map[string]parameters{
		"Delete VA": {
			expectErr: false,
			kubeClient: func() kubernetes.Interface {
				kubeClient := GetTestKubernetesClientset(va)
				return kubeClient
			},
		},
		"VA not found": {
			expectErr: false,
			kubeClient: func() kubernetes.Interface {
				kubeClient := GetTestKubernetesClientset()
				return kubeClient
			},
		},
		"Delete API error": {
			expectErr: true,
			kubeClient: func() kubernetes.Interface {
				kubeClient := GetTestKubernetesClientset()
				kubeClient.PrependReactor("delete", "volumeattachments",
					func(action ktesting.Action) (handled bool, ret runtime.Object, err error) {
						return true, nil, apierrors.NewBadRequest("mock error")
					})
				return kubeClient
			},
		},
	}

	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			orchestrator := mockcore.NewMockOrchestrator(mockCtrl)
			kubeClient := params.kubeClient()
			mockPvcGetter := mock_controller_crd.NewMockPVCGetter(mockCtrl)
			remediationUtils := NewNodeRemediationUtils(kubeClient, orchestrator, nil, mockPvcGetter)
			err := remediationUtils.DeleteVolumeAttachment(ctx(), va.Name)
			assert.Equal(t, params.expectErr, err != nil)
		})
	}
}

// TestGetVolumeAttachmentsToDelete tests the GetVolumeAttachmentsToDelete function
// with various scenarios to validate VolumeAttachment identification logic.
func TestGetVolumeAttachmentsToDelete(t *testing.T) {
	testCases := map[string]struct {
		description       string
		setupPodsToDelete func() []*corev1.Pod
		setupPvcToTvolMap func() map[string]*storage.VolumeExternal
		setupIndexers     func(*gomock.Controller) indexers.Indexers
		setupPvcGetter    func(*gomock.Controller) *mock_controller_crd.MockPVCGetter
		expectedVAMap     map[string]string
		expectedError     bool
		errorContains     string
	}{
		"TridentBackedPVC": {
			description: "Pod with Trident-backed PVC should return correct VolumeAttachment",
			setupPodsToDelete: func() []*corev1.Pod {
				pod, _, _ := getPodPvcAndVolExt("test", "test-namespace", nodeName)
				return []*corev1.Pod{pod}
			},
			setupPvcToTvolMap: func() map[string]*storage.VolumeExternal {
				_, _, volExternal := getPodPvcAndVolExt("test", "test-namespace", nodeName)
				return map[string]*storage.VolumeExternal{
					"test-namespace/test-pvc": volExternal,
				}
			},
			setupIndexers: func(mockCtrl *gomock.Controller) indexers.Indexers {
				mockIndexers := mockindexers.NewMockIndexers(mockCtrl)
				va := getVolAttachment("test-va", "test-volume", nodeName)
				mockVaIndexer := mockindexer.NewMockVolumeAttachmentIndexer(mockCtrl)
				mockVaIndexer.EXPECT().GetCachedVolumeAttachmentsByNode(gomock.Any(),
					nodeName).Return([]*storagev1.VolumeAttachment{va}, nil)
				mockIndexers.EXPECT().VolumeAttachmentIndexer().Return(mockVaIndexer)
				return mockIndexers
			},
			expectedVAMap: map[string]string{
				"test-va": "test-volume",
			},
			expectedError: false,
		},
		"NonTridentBackedPVC": {
			description: "Pod with non-Trident PVC should lookup PV name from PVC",
			setupPodsToDelete: func() []*corev1.Pod {
				pod, _, _ := getPodPvcAndVolExt("test", "test-namespace", nodeName)
				return []*corev1.Pod{pod}
			},
			setupPvcToTvolMap: func() map[string]*storage.VolumeExternal {
				return map[string]*storage.VolumeExternal{}
			},
			setupIndexers: func(mockCtrl *gomock.Controller) indexers.Indexers {
				mockIndexers := mockindexers.NewMockIndexers(mockCtrl)
				va := getVolAttachment("non-trident-va", "non-trident-pv", nodeName)
				mockVaIndexer := mockindexer.NewMockVolumeAttachmentIndexer(mockCtrl)
				mockVaIndexer.EXPECT().GetCachedVolumeAttachmentsByNode(gomock.Any(),
					nodeName).Return([]*storagev1.VolumeAttachment{va}, nil)
				mockIndexers.EXPECT().VolumeAttachmentIndexer().Return(mockVaIndexer)
				return mockIndexers
			},
			setupPvcGetter: func(mockCtrl *gomock.Controller) *mock_controller_crd.MockPVCGetter {
				mockPvcGetter := mock_controller_crd.NewMockPVCGetter(mockCtrl)
				mockPvcGetter.EXPECT().GetPVC(gomock.Any(), "test-namespace", "test-pvc").Return(&corev1.PersistentVolumeClaim{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-pvc",
						Namespace: "test-namespace",
					},
					Spec: corev1.PersistentVolumeClaimSpec{
						VolumeName: "non-trident-pv",
					},
				}, nil)
				return mockPvcGetter
			},
			expectedVAMap: map[string]string{
				"non-trident-va": "non-trident-pv",
			},
			expectedError: false,
		},
		"VANotFound": {
			description: "PV with no VA should skip gracefully",
			setupPodsToDelete: func() []*corev1.Pod {
				pod := &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-pod",
						Namespace: "test-namespace",
					},
					Spec: corev1.PodSpec{
						NodeName: nodeName,
						Volumes: []corev1.Volume{
							{
								Name: "test-vol",
								VolumeSource: corev1.VolumeSource{
									PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
										ClaimName: "test-pvc",
									},
								},
							},
						},
					},
				}
				return []*corev1.Pod{pod}
			},
			setupPvcGetter: func(mockCtrl *gomock.Controller) *mock_controller_crd.MockPVCGetter {
				mockPvcGetter := mock_controller_crd.NewMockPVCGetter(mockCtrl)
				mockPvcGetter.EXPECT().GetPVC(gomock.Any(), "test-namespace", "test-pvc").Return(&corev1.PersistentVolumeClaim{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-pvc",
						Namespace: "test-namespace",
					},
					Spec: corev1.PersistentVolumeClaimSpec{
						VolumeName: "test-pv",
					},
				}, nil)
				return mockPvcGetter
			},
			setupPvcToTvolMap: func() map[string]*storage.VolumeExternal {
				return map[string]*storage.VolumeExternal{}
			},
			setupIndexers: func(mockCtrl *gomock.Controller) indexers.Indexers {
				mockVaIndexer := mockindexer.NewMockVolumeAttachmentIndexer(mockCtrl)
				mockVaIndexer.EXPECT().GetCachedVolumeAttachmentsByNode(gomock.Any(),
					nodeName).Return([]*storagev1.VolumeAttachment{}, nil)
				mockIndexers := mockindexers.NewMockIndexers(mockCtrl)
				mockIndexers.EXPECT().VolumeAttachmentIndexer().Return(mockVaIndexer)
				return mockIndexers
			},
			expectedVAMap: map[string]string{},
			expectedError: false,
		},
		"PodWithNoPVCs": {
			description: "Pod without PVCs should return empty map",
			setupPodsToDelete: func() []*corev1.Pod {
				pod := getPodNoPVC("stateless", "test-namespace", nodeName)
				return []*corev1.Pod{pod}
			},
			setupPvcToTvolMap: func() map[string]*storage.VolumeExternal {
				return map[string]*storage.VolumeExternal{}
			},
			setupIndexers: func(mockCtrl *gomock.Controller) indexers.Indexers {
				mockVaIndexer := mockindexer.NewMockVolumeAttachmentIndexer(mockCtrl)
				mockVaIndexer.EXPECT().GetCachedVolumeAttachmentsByNode(gomock.Any(),
					nodeName).Return([]*storagev1.VolumeAttachment{}, nil)
				mockIndexers := mockindexers.NewMockIndexers(mockCtrl)
				mockIndexers.EXPECT().VolumeAttachmentIndexer().Return(mockVaIndexer)
				return mockIndexers
			},
			expectedVAMap: map[string]string{},
			expectedError: false,
		},
		"IndexerError": {
			description: "Indexer error should return error",
			setupPodsToDelete: func() []*corev1.Pod {
				pod, _, _ := getPodPvcAndVolExt("test", "test-namespace", nodeName)
				return []*corev1.Pod{pod}
			},
			setupPvcToTvolMap: func() map[string]*storage.VolumeExternal {
				return map[string]*storage.VolumeExternal{}
			},
			setupIndexers: func(mockCtrl *gomock.Controller) indexers.Indexers {
				mockVaIndexer := mockindexer.NewMockVolumeAttachmentIndexer(mockCtrl)
				mockVaIndexer.EXPECT().GetCachedVolumeAttachmentsByNode(gomock.Any(),
					nodeName).Return(nil, fmt.Errorf("mock error"))
				mockIndexers := mockindexers.NewMockIndexers(mockCtrl)
				mockIndexers.EXPECT().VolumeAttachmentIndexer().Return(mockVaIndexer)
				return mockIndexers
			},
			expectedVAMap: nil,
			expectedError: true,
			errorContains: "mock error",
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			mockCtrl := gomock.NewController(t)
			defer mockCtrl.Finish()
			orchestrator := mockcore.NewMockOrchestrator(mockCtrl)

			// Setup test data
			podsToDelete := tc.setupPodsToDelete()
			pvcToTvolMap := tc.setupPvcToTvolMap()
			indexers := tc.setupIndexers(mockCtrl)
			var mockPvcGetter *mock_controller_crd.MockPVCGetter
			if tc.setupPvcGetter != nil {
				mockPvcGetter = tc.setupPvcGetter(mockCtrl)
			}

			// Create PVCs in the clientset for non-Trident backed volumes
			var kubeObjects []runtime.Object
			for _, pod := range podsToDelete {
				pvcNames := getPodPvcNames(pod)
				for _, pvcName := range pvcNames {
					key := fmt.Sprintf("%s/%s", pod.Namespace, pvcName)
					if _, exists := pvcToTvolMap[key]; !exists {
						// Create PVC for non-Trident volumes
						pvc := &corev1.PersistentVolumeClaim{
							ObjectMeta: metav1.ObjectMeta{
								Name:      pvcName,
								Namespace: pod.Namespace,
							},
							Spec: corev1.PersistentVolumeClaimSpec{
								VolumeName: "non-trident-pv",
							},
						}
						kubeObjects = append(kubeObjects, pvc)
					}
				}
			}

			kubeClient := GetTestKubernetesClientset(kubeObjects...)
			remediationUtils := NewNodeRemediationUtils(kubeClient, orchestrator, indexers, mockPvcGetter)

			// Execute the function
			vaMap, err := remediationUtils.GetVolumeAttachmentsToDelete(ctx(), podsToDelete, pvcToTvolMap, nodeName)

			// Validate results
			if tc.expectedError {
				assert.Error(t, err, tc.description)
				if tc.errorContains != "" {
					assert.Contains(t, err.Error(), tc.errorContains, tc.description)
				}
			} else {
				assert.NoError(t, err, tc.description)
				assert.Equal(t, tc.expectedVAMap, vaMap, tc.description)
			}
		})
	}
}

// TestGetNodePods_PagingAndListFailure pins that GetNodePods follows the continue token across pages, keeps only
// pods on the node, and returns a list failure.
func TestGetNodePods_PagingAndListFailure(t *testing.T) {
	pageOne, _, _ := getPodPvcAndVolExt("page-one", "ns-1", nodeName)
	pageTwo, _, _ := getPodPvcAndVolExt("page-two", "ns-2", nodeName)
	elsewhere, _, _ := getPodPvcAndVolExt("elsewhere", "ns-3", "node-9")
	listFailed := fmt.Errorf("apiserver unavailable")

	tests := []struct {
		name      string
		pages     []*corev1.PodList
		listErr   error
		wantPods  []string
		wantLists []string
		assertErr assert.ErrorAssertionFunc
	}{
		{
			name: "pods across two pages are collected",
			pages: []*corev1.PodList{
				{ListMeta: metav1.ListMeta{Continue: "page-2"}, Items: []corev1.Pod{*pageOne, *elsewhere}},
				{Items: []corev1.Pod{*pageTwo}},
			},
			wantPods: []string{"page-one-pod", "page-two-pod"}, wantLists: []string{"", "page-2"},
			assertErr: assert.NoError,
		},
		{
			name: "list failure is returned", listErr: listFailed, wantLists: []string{""},
			assertErr: func(t assert.TestingT, err error, msgAndArgs ...any) bool {
				return assert.ErrorIs(t, err, listFailed, msgAndArgs...)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockCtrl := gomock.NewController(t)
			kubeClient := GetTestKubernetesClientset()
			var continueTokens []string
			kubeClient.PrependReactor("list", "pods", func(action ktesting.Action) (bool, runtime.Object, error) {
				restrictions := action.(ktesting.ListAction).GetListRestrictions()
				assert.Equal(t, "spec.nodeName="+nodeName, restrictions.Fields.String(),
					"the pods must be listed by node")
				continueTokens = append(continueTokens, action.(ktesting.ListActionImpl).ListOptions.Continue)
				if tt.listErr != nil {
					return true, nil, tt.listErr
				}
				page := tt.pages[0]
				tt.pages = tt.pages[1:]
				return true, page, nil
			})
			remediationUtils := NewNodeRemediationUtils(kubeClient, mockcore.NewMockOrchestrator(mockCtrl), nil,
				mock_controller_crd.NewMockPVCGetter(mockCtrl))

			pods, err := remediationUtils.GetNodePods(ctx(), nodeName)

			tt.assertErr(t, err, "GetNodePods must report the list outcome")
			assert.Equal(t, tt.wantLists, continueTokens, "each page must be requested with the previous continue token")
			var names []string
			for _, pod := range pods {
				names = append(names, pod.Name)
			}
			assert.Equal(t, tt.wantPods, names, "only pods on the node, from every page, must be returned")
		})
	}
}

// TestGetTridentVolumesOnNode_PublicationListFailure pins that GetTridentVolumesOnNode returns the core's
// publication list failure and no volumes.
func TestGetTridentVolumesOnNode_PublicationListFailure(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	orchestrator := mockcore.NewMockOrchestrator(mockCtrl)
	listFailed := fmt.Errorf("core not ready")
	orchestrator.EXPECT().ListVolumePublicationsForNode(ctx(), nodeName).Return(nil, listFailed).Times(1)
	remediationUtils := NewNodeRemediationUtils(GetTestKubernetesClientset(), orchestrator, nil,
		mock_controller_crd.NewMockPVCGetter(mockCtrl))

	volumes, err := remediationUtils.GetTridentVolumesOnNode(ctx(), nodeName)

	assert.ErrorIs(t, err, listFailed, "the publication list failure must be returned")
	assert.Nil(t, volumes, "no volumes may be returned with an error")
}

// TestGetPvcsForPods pins that GetPvcsForPods returns each claimed PVC once, in pod order, skips volumes that are
// not PVCs and PVCs that cannot be read so failover is not blocked, and returns nothing without a PVC getter.
func TestGetPvcsForPods(t *testing.T) {
	pvc := func(namespace, name string) *corev1.PersistentVolumeClaim {
		return &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace}}
	}
	podWithClaims := func(name, namespace string, claims ...string) *corev1.Pod {
		pod := getPodNoPVC(name, namespace, nodeName)
		pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{
			Name: "scratch", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}},
		})
		for _, claim := range claims {
			pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{
				Name: claim, VolumeSource: corev1.VolumeSource{
					PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: claim},
				},
			})
		}
		return pod
	}

	tests := []struct {
		name       string
		pods       []*corev1.Pod
		nilGetter  bool
		setupMocks func(getter *mock_controller_crd.MockPVCGetter)
		wantPVCs   []string
	}{
		{
			name: "each PVC is returned once",
			pods: []*corev1.Pod{
				podWithClaims("web-0", "shop", "data-web", "logs-web"),
				podWithClaims("web-1", "shop", "data-web"),
			},
			setupMocks: func(getter *mock_controller_crd.MockPVCGetter) {
				getter.EXPECT().GetPVC(ctx(), "shop", "data-web").Return(pvc("shop", "data-web"), nil).Times(2)
				getter.EXPECT().GetPVC(ctx(), "shop", "logs-web").Return(pvc("shop", "logs-web"), nil).Times(1)
			},
			wantPVCs: []string{"shop/data-web", "shop/logs-web"},
		},
		{
			name: "unreadable PVC is skipped",
			pods: []*corev1.Pod{podWithClaims("db-0", "shop", "data-db", "wal-db")},
			setupMocks: func(getter *mock_controller_crd.MockPVCGetter) {
				getter.EXPECT().GetPVC(ctx(), "shop", "data-db").Return(nil, fmt.Errorf("not in cache")).Times(1)
				getter.EXPECT().GetPVC(ctx(), "shop", "wal-db").Return(pvc("shop", "wal-db"), nil).Times(1)
			},
			wantPVCs: []string{"shop/wal-db"},
		},
		{
			name:      "no PVC getter returns nothing",
			pods:      []*corev1.Pod{podWithClaims("db-0", "shop", "data-db")},
			nilGetter: true,
		},
		{name: "pods without PVCs return nothing", pods: []*corev1.Pod{podWithClaims("cache-0", "shop")}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockCtrl := gomock.NewController(t)
			getter := mock_controller_crd.NewMockPVCGetter(mockCtrl)
			if tt.setupMocks != nil {
				tt.setupMocks(getter)
			}
			var remediationUtils NodeRemediationUtils
			if tt.nilGetter {
				remediationUtils = NewNodeRemediationUtils(GetTestKubernetesClientset(),
					mockcore.NewMockOrchestrator(mockCtrl), nil, nil)
			} else {
				remediationUtils = NewNodeRemediationUtils(GetTestKubernetesClientset(),
					mockcore.NewMockOrchestrator(mockCtrl), nil, getter)
			}

			pvcs := remediationUtils.GetPvcsForPods(ctx(), tt.pods)

			var got []string
			for _, claim := range pvcs {
				got = append(got, claim.Namespace+"/"+claim.Name)
			}
			assert.Equal(t, tt.wantPVCs, got, "each readable claimed PVC must be returned exactly once")
		})
	}
}

// TestGetPodsToDelete_TridentControllerPod pins that GetPodsToDelete never selects the Trident controller pod,
// even when it carries the delete remediation annotation.
func TestGetPodsToDelete_TridentControllerPod(t *testing.T) {
	testCases := map[string]struct {
		setupPods            func() []*corev1.Pod
		setupPvcToTvolMap    func() map[string]*storage.VolumeExternal
		expectedPodsToDelete []string
		description          string
	}{
		"TridentControllerPodWithDeleteAnnotation": {
			setupPods: func() []*corev1.Pod {
				pod, _, _ := getPodPvcAndVolExt("trident-controller-7d9f", "trident", nodeName)
				pod.Name = "trident-controller-7d9f-x2kq"
				pod.Annotations = map[string]string{
					k8shelper.AnnPodRemediationPolicyAnnotation: k8shelper.PodRemediationPolicyDelete,
				}
				return []*corev1.Pod{pod}
			},
			setupPvcToTvolMap: func() map[string]*storage.VolumeExternal {
				return map[string]*storage.VolumeExternal{}
			},
			expectedPodsToDelete: []string{},
			description:          "the Trident controller pod must never be deleted, even with the delete annotation",
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			mockCtrl := gomock.NewController(t)
			defer mockCtrl.Finish()
			orchestrator := mockcore.NewMockOrchestrator(mockCtrl)

			kubeClient := GetTestKubernetesClientset()
			mockPvcGetter := mock_controller_crd.NewMockPVCGetter(mockCtrl)
			remediationUtils := NewNodeRemediationUtils(kubeClient, orchestrator, nil, mockPvcGetter)

			podList := tc.setupPods()
			pvcToTvolMap := tc.setupPvcToTvolMap()

			podsToDelete := remediationUtils.GetPodsToDelete(ctx(), podList, pvcToTvolMap)

			assert.Len(t, podsToDelete, len(tc.expectedPodsToDelete), tc.description)

			if len(tc.expectedPodsToDelete) > 0 {
				podNames := make([]string, len(podsToDelete))
				for i, pod := range podsToDelete {
					podNames[i] = pod.Name
				}

				for _, expectedName := range tc.expectedPodsToDelete {
					assert.Contains(t, podNames, expectedName, tc.description)
				}
			}
		})
	}
}

// TestGetVolumeAttachmentsToDelete_NonTridentPVCLookups pins that GetVolumeAttachmentsToDelete skips a non-Trident
// PVC that is gone or unbound, and returns a PVC lookup failure other than not found.
func TestGetVolumeAttachmentsToDelete_NonTridentPVCLookups(t *testing.T) {
	testCases := map[string]struct {
		description       string
		setupPodsToDelete func() []*corev1.Pod
		setupPvcToTvolMap func() map[string]*storage.VolumeExternal
		setupIndexers     func(*gomock.Controller) indexers.Indexers
		setupPvcGetter    func(*gomock.Controller) *mock_controller_crd.MockPVCGetter
		expectedVAMap     map[string]string
		expectedError     bool
		errorContains     string
	}{
		"PVCNotFoundIsSkipped": {
			description: "A non-Trident PVC that is gone must be skipped",
			setupPodsToDelete: func() []*corev1.Pod {
				pod, _, _ := getPodPvcAndVolExt("gone", "test-namespace", nodeName)
				return []*corev1.Pod{pod}
			},
			setupPvcToTvolMap: func() map[string]*storage.VolumeExternal {
				return map[string]*storage.VolumeExternal{}
			},
			setupIndexers: func(mockCtrl *gomock.Controller) indexers.Indexers {
				mockVaIndexer := mockindexer.NewMockVolumeAttachmentIndexer(mockCtrl)
				mockVaIndexer.EXPECT().GetCachedVolumeAttachmentsByNode(ctx(), nodeName).
					Return([]*storagev1.VolumeAttachment{getVolAttachment("gone-va", "gone-volume", nodeName)}, nil).Times(1)
				mockIndexers := mockindexers.NewMockIndexers(mockCtrl)
				mockIndexers.EXPECT().VolumeAttachmentIndexer().Return(mockVaIndexer).Times(1)
				return mockIndexers
			},
			setupPvcGetter: func(mockCtrl *gomock.Controller) *mock_controller_crd.MockPVCGetter {
				mockPvcGetter := mock_controller_crd.NewMockPVCGetter(mockCtrl)
				mockPvcGetter.EXPECT().GetPVC(ctx(), "test-namespace", "test-pvc").Return(nil,
					apierrors.NewNotFound(corev1.Resource("persistentvolumeclaims"), "test-pvc")).Times(1)
				return mockPvcGetter
			},
			expectedVAMap: map[string]string{},
		},
		"PVCLookupErrorIsReturned": {
			description: "A PVC lookup failure other than not found must be returned",
			setupPodsToDelete: func() []*corev1.Pod {
				pod, _, _ := getPodPvcAndVolExt("lookup", "test-namespace", nodeName)
				return []*corev1.Pod{pod}
			},
			setupPvcToTvolMap: func() map[string]*storage.VolumeExternal {
				return map[string]*storage.VolumeExternal{}
			},
			setupIndexers: func(mockCtrl *gomock.Controller) indexers.Indexers {
				mockVaIndexer := mockindexer.NewMockVolumeAttachmentIndexer(mockCtrl)
				mockVaIndexer.EXPECT().GetCachedVolumeAttachmentsByNode(ctx(), nodeName).
					Return([]*storagev1.VolumeAttachment{}, nil).Times(1)
				mockIndexers := mockindexers.NewMockIndexers(mockCtrl)
				mockIndexers.EXPECT().VolumeAttachmentIndexer().Return(mockVaIndexer).Times(1)
				return mockIndexers
			},
			setupPvcGetter: func(mockCtrl *gomock.Controller) *mock_controller_crd.MockPVCGetter {
				mockPvcGetter := mock_controller_crd.NewMockPVCGetter(mockCtrl)
				mockPvcGetter.EXPECT().GetPVC(ctx(), "test-namespace", "test-pvc").
					Return(nil, fmt.Errorf("pvc cache unavailable")).Times(1)
				return mockPvcGetter
			},
			expectedError: true,
			errorContains: "pvc cache unavailable",
		},
		"PVCWithoutVolumeIsSkipped": {
			description: "An unbound non-Trident PVC must be skipped",
			setupPodsToDelete: func() []*corev1.Pod {
				pod, _, _ := getPodPvcAndVolExt("unbound", "test-namespace", nodeName)
				return []*corev1.Pod{pod}
			},
			setupPvcToTvolMap: func() map[string]*storage.VolumeExternal {
				return map[string]*storage.VolumeExternal{}
			},
			setupIndexers: func(mockCtrl *gomock.Controller) indexers.Indexers {
				mockVaIndexer := mockindexer.NewMockVolumeAttachmentIndexer(mockCtrl)
				mockVaIndexer.EXPECT().GetCachedVolumeAttachmentsByNode(ctx(), nodeName).
					Return([]*storagev1.VolumeAttachment{getVolAttachment("unbound-va", "", nodeName)}, nil).Times(1)
				mockIndexers := mockindexers.NewMockIndexers(mockCtrl)
				mockIndexers.EXPECT().VolumeAttachmentIndexer().Return(mockVaIndexer).Times(1)
				return mockIndexers
			},
			setupPvcGetter: func(mockCtrl *gomock.Controller) *mock_controller_crd.MockPVCGetter {
				mockPvcGetter := mock_controller_crd.NewMockPVCGetter(mockCtrl)
				mockPvcGetter.EXPECT().GetPVC(ctx(), "test-namespace", "test-pvc").Return(&corev1.PersistentVolumeClaim{
					ObjectMeta: metav1.ObjectMeta{Name: "test-pvc", Namespace: "test-namespace"},
				}, nil).Times(1)
				return mockPvcGetter
			},
			expectedVAMap: map[string]string{},
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			mockCtrl := gomock.NewController(t)
			defer mockCtrl.Finish()
			orchestrator := mockcore.NewMockOrchestrator(mockCtrl)

			// Setup test data
			podsToDelete := tc.setupPodsToDelete()
			pvcToTvolMap := tc.setupPvcToTvolMap()
			indexers := tc.setupIndexers(mockCtrl)
			var mockPvcGetter *mock_controller_crd.MockPVCGetter
			if tc.setupPvcGetter != nil {
				mockPvcGetter = tc.setupPvcGetter(mockCtrl)
			}

			// Create PVCs in the clientset for non-Trident backed volumes
			var kubeObjects []runtime.Object
			for _, pod := range podsToDelete {
				pvcNames := getPodPvcNames(pod)
				for _, pvcName := range pvcNames {
					key := fmt.Sprintf("%s/%s", pod.Namespace, pvcName)
					if _, exists := pvcToTvolMap[key]; !exists {
						// Create PVC for non-Trident volumes
						pvc := &corev1.PersistentVolumeClaim{
							ObjectMeta: metav1.ObjectMeta{
								Name:      pvcName,
								Namespace: pod.Namespace,
							},
							Spec: corev1.PersistentVolumeClaimSpec{
								VolumeName: "non-trident-pv",
							},
						}
						kubeObjects = append(kubeObjects, pvc)
					}
				}
			}

			kubeClient := GetTestKubernetesClientset(kubeObjects...)
			remediationUtils := NewNodeRemediationUtils(kubeClient, orchestrator, indexers, mockPvcGetter)

			// Execute the function
			vaMap, err := remediationUtils.GetVolumeAttachmentsToDelete(ctx(), podsToDelete, pvcToTvolMap, nodeName)

			// Validate results
			if tc.expectedError {
				assert.Error(t, err, tc.description)
				if tc.errorContains != "" {
					assert.Contains(t, err.Error(), tc.errorContains, tc.description)
				}
			} else {
				assert.NoError(t, err, tc.description)
				assert.Equal(t, tc.expectedVAMap, vaMap, tc.description)
			}
		})
	}
}
