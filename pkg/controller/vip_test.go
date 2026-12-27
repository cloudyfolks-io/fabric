package controller

import (
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"

	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
)

// testVip is what a cluster of an earlier release holds of a Vip.
type testVip struct {
	metav1.ObjectMeta `json:"metadata"`
	Spec              testVipSpec   `json:"spec"`
	Status            testVipStatus `json:"status"`
}

type testVipSpec struct {
	Namespace string `json:"namespace,omitempty"`
	Subnet    string `json:"subnet,omitempty"`
	Type      string `json:"type,omitempty"`
}

type testVipStatus struct {
	V4ip string `json:"v4ip,omitempty"`
	V6ip string `json:"v6ip,omitempty"`
	Mac  string `json:"mac,omitempty"`
}

func vipObject(t *testing.T, vip *testVip) *unstructured.Unstructured {
	t.Helper()
	content, err := runtime.DefaultUnstructuredConverter.ToUnstructured(vip)
	require.NoError(t, err)
	u := &unstructured.Unstructured{Object: content}
	u.SetAPIVersion(fabricv1.SchemeGroupVersion.String())
	u.SetKind("Vip")
	return u
}
