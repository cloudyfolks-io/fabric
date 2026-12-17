package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/keymutex"

	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

func Test_handleAddNamespace_orphanedSubnet(t *testing.T) {
	const nsName = "test-ns"
	ns := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{Name: nsName},
	}

	orphanSubnet := &fabricv1.Subnet{
		ObjectMeta: metav1.ObjectMeta{Name: "orphan-subnet"},
		Spec: fabricv1.SubnetSpec{
			Vpc:       "ghost-vpc",
			CIDRBlock: "10.16.0.0/16",
		},
	}

	validSubnet := &fabricv1.Subnet{
		ObjectMeta: metav1.ObjectMeta{Name: "valid-subnet"},
		Spec: fabricv1.SubnetSpec{
			Namespaces: []string{nsName},
			CIDRBlock:  "10.17.0.0/16",
		},
	}

	fakeCtrl, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Namespaces: []*corev1.Namespace{ns},
		Subnets:    []*fabricv1.Subnet{orphanSubnet, validSubnet},
	})
	require.NoError(t, err)
	ctrl := fakeCtrl.fakeController

	require.NoError(t, ctrl.handleAddNamespace(nsName))

	got, err := ctrl.config.KubeClient.CoreV1().Namespaces().Get(context.Background(), nsName, metav1.GetOptions{})
	require.NoError(t, err)

	lss := strings.Split(got.Annotations[util.LogicalSwitchAnnotation], ",")
	require.Contains(t, lss, validSubnet.Name, "valid subnet must be bound even when an orphaned subnet is present")
	require.NotContains(t, lss, orphanSubnet.Name, "broken subnet must not be bound to the namespace")
}

func Test_deletedIPPoolLeavesNamespace(t *testing.T) {
	const nsName = "tenant"
	for _, tt := range []struct{ annotation, want string }{
		{"pool-a", ""},
		{"pool-a,pool-b", "pool-b"},
		{"pool-b,pool-a", "pool-b"},
		{"pool-ab", "pool-ab"},
	} {
		t.Run(tt.annotation, func(t *testing.T) {
			pool := func(name string) *fabricv1.IPPool {
				return &fabricv1.IPPool{
					ObjectMeta: metav1.ObjectMeta{Name: name},
					Spec:       fabricv1.IPPoolSpec{Subnet: "net", Namespaces: []string{nsName}},
				}
			}
			deleting := pool("pool-a")
			deleting.DeletionTimestamp = &metav1.Time{Time: time.Now()}
			deleting.Finalizers = []string{util.FabricControllerFinalizer}
			pools := []*fabricv1.IPPool{deleting}
			if tt.want != "" {
				pools = append(pools, pool(tt.want))
			}
			fakeCtrl, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
				Namespaces: []*corev1.Namespace{{ObjectMeta: metav1.ObjectMeta{
					Name: nsName, Annotations: map[string]string{util.IPPoolAnnotation: tt.annotation},
				}}},
				Subnets: []*fabricv1.Subnet{{
					ObjectMeta: metav1.ObjectMeta{Name: "net"},
					Spec:       fabricv1.SubnetSpec{Namespaces: []string{nsName}, CIDRBlock: "10.17.0.0/16"},
				}},
				IPPools: pools,
			})
			require.NoError(t, err)
			ctrl := fakeCtrl.fakeController
			ctrl.ippoolKeyMutex = keymutex.NewHashed(1)
			ctrl.addNamespaceQueue = newTypedRateLimitingQueue[string]("AddNamespace", nil)
			fakeCtrl.mockOvnClient.EXPECT().DeleteAddressSet(gomock.Any()).Return(nil)

			// The finalizer is still set when the namespace is recomputed.
			require.NoError(t, ctrl.handleDeleteIPPool(deleting))
			if tt.annotation == tt.want {
				require.Zero(t, ctrl.addNamespaceQueue.Len())
				return
			}
			require.Equal(t, 1, ctrl.addNamespaceQueue.Len())
			require.NoError(t, ctrl.handleAddNamespace(nsName))
			got, err := ctrl.config.KubeClient.CoreV1().Namespaces().Get(context.Background(), nsName, metav1.GetOptions{})
			require.NoError(t, err)
			require.Equal(t, tt.want, got.Annotations[util.IPPoolAnnotation])
		})
	}
}
