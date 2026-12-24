package controller

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
)

func TestIPPoolRecordName(t *testing.T) {
	scheme, err := netapi.NewScheme()
	require.NoError(t, err)
	derived := &netv1.IPPool{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "p"}}
	adopted := &netv1.IPPool{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "a", Annotations: map[string]string{netv1.AnnotationRecordName: "old"}}}
	objects := fake.NewClientBuilder().WithScheme(scheme).WithObjects(derived, adopted)
	c := &Controller{publicAPI: publicAPI{reader: objects.Build()}}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "ns"}}

	require.Equal(t, netv1.RecordName("ns", "p"), c.ipPoolRecordName(pod, "p"))
	require.Equal(t, "old", c.ipPoolRecordName(pod, "a"))
	require.Equal(t, "engine-pool", c.ipPoolRecordName(pod, "engine-pool"))
	require.Equal(t, "10.0.0.1,10.0.0.2", c.ipPoolRecordName(pod, "10.0.0.1,10.0.0.2"))
	require.Equal(t, "10.0.0.1", c.ipPoolRecordName(pod, "10.0.0.1"))

	// A pool that cannot be read must not become the engine pool of the same name.
	c.publicAPI.reader = fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
			return errors.New("no answer")
		},
	}).Build()
	require.Equal(t, netv1.RecordName("ns", "p"), c.ipPoolRecordName(pod, "p"))

	require.Equal(t, "p", (&Controller{}).ipPoolRecordName(pod, "p"))
}
