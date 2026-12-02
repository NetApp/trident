// Copyright 2026 NetApp, Inc. All Rights Reserved.

package v1

import (
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// TestTridentNodeRemediationTemplate_Finalizers pins the finalizer helpers of a node remediation template.
func TestTridentNodeRemediationTemplate_Finalizers(t *testing.T) {
	assertTridentFinalizers(t, func(finalizers []string) tridentFinalizerObject {
		return &TridentNodeRemediationTemplate{ObjectMeta: metav1.ObjectMeta{Finalizers: finalizers}}
	})
}
