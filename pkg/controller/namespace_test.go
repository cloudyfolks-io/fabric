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

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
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

// spec.default of a public Subnet binds its namespace on a Network that nothing converted,
// whose Vpc record lists no namespace. The engine takes that binding, first.
func Test_defaultBindingOfAPublicSubnet(t *testing.T) {
	const ns, router = "project", "project.net"
	record := func(name, cidr string, marked bool) *fabricv1.Subnet {
		s := &fabricv1.Subnet{
			ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{netv1.LabelOwnerNamespace: ns}},
			Spec:       fabricv1.SubnetSpec{Vpc: router, CIDRBlock: cidr, Namespaces: []string{ns}},
		}
		if marked {
			s.Annotations = map[string]string{netapi.AnnotationDefaultBinding: "true"}
		}
		return s
	}
	vpc := &fabricv1.Vpc{ObjectMeta: metav1.ObjectMeta{Name: router}, Status: fabricv1.VpcStatus{Standby: true}}
	controller, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Vpcs:       []*fabricv1.Vpc{vpc},
		Subnets:    []*fabricv1.Subnet{record("first", "10.0.1.0/24", false), record("second", "10.0.2.0/24", true)},
		Namespaces: []*corev1.Namespace{{ObjectMeta: metav1.ObjectMeta{Name: ns}}},
	})
	require.NoError(t, err)
	ctrl := controller.fakeController

	_, err = ctrl.validateVpcBySubnet(record("second", "10.0.2.0/24", true))
	require.NoError(t, err)
	_, err = ctrl.validateVpcBySubnet(record("first", "10.0.1.0/24", false))
	require.ErrorContains(t, err, "out of range", "a binding that no default made needs the Vpc to list it")
	other := record("second", "10.0.2.0/24", true)
	other.Spec.Namespaces = append(other.Spec.Namespaces, "else")
	_, err = ctrl.validateVpcBySubnet(other)
	require.ErrorContains(t, err, "'else' is out of range")

	require.NoError(t, ctrl.handleAddNamespace(ns))
	got, err := ctrl.config.KubeClient.CoreV1().Namespaces().Get(context.Background(), ns, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, "second,first", got.Annotations[util.LogicalSwitchAnnotation])
	require.Equal(t, "10.0.2.0/24;10.0.1.0/24", got.Annotations[util.CidrAnnotation])
}

func Test_handleAddNamespace_subnetPriority(t *testing.T) {
	const ns = "project"
	for _, tt := range []struct {
		name       string
		bindLegacy bool
		markPublic bool
		switches   string
		cidrs      string
		excludeIPs string
	}{
		{
			name: "VPC default also bound by name and selector", bindLegacy: true,
			switches: "legacy,public", cidrs: "10.0.1.0/24;10.0.2.0/24", excludeIPs: "10.0.1.1,10.0.1.2;10.0.2.1",
		},
		{
			name: "public default precedes VPC-only binding", markPublic: true,
			switches: "public,legacy", cidrs: "10.0.2.0/24;10.0.1.0/24", excludeIPs: "10.0.2.1;10.0.1.1,10.0.1.2",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			vpc := &fabricv1.Vpc{
				ObjectMeta: metav1.ObjectMeta{Name: "router"},
				Spec:       fabricv1.VpcSpec{Namespaces: []string{ns}, DefaultSubnet: "legacy"},
			}
			legacy := &fabricv1.Subnet{
				ObjectMeta: metav1.ObjectMeta{Name: "legacy"},
				Spec:       fabricv1.SubnetSpec{Vpc: vpc.Name, CIDRBlock: "10.0.1.0/24", ExcludeIps: []string{"10.0.1.1", "10.0.1.2"}},
			}
			if tt.bindLegacy {
				legacy.Spec.Namespaces = []string{ns}
				legacy.Spec.NamespaceSelectors = []metav1.LabelSelector{{}}
			}
			public := &fabricv1.Subnet{
				ObjectMeta: metav1.ObjectMeta{Name: "public", Labels: map[string]string{netv1.LabelOwnerNamespace: ns}},
				Spec: fabricv1.SubnetSpec{
					Vpc: vpc.Name, Namespaces: []string{ns}, CIDRBlock: "10.0.2.0/24", ExcludeIps: []string{"10.0.2.1"},
				},
			}
			if tt.markPublic {
				public.Annotations = map[string]string{netapi.AnnotationDefaultBinding: "true"}
			}
			fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
				Namespaces: []*corev1.Namespace{{ObjectMeta: metav1.ObjectMeta{Name: ns}}},
				Vpcs:       []*fabricv1.Vpc{vpc},
				Subnets:    []*fabricv1.Subnet{public, legacy},
			})
			require.NoError(t, err)
			ctrl := fc.fakeController
			require.NoError(t, ctrl.handleAddNamespace(ns))
			got, err := ctrl.config.KubeClient.CoreV1().Namespaces().Get(t.Context(), ns, metav1.GetOptions{})
			require.NoError(t, err)
			require.Equal(t, tt.switches, got.Annotations[util.LogicalSwitchAnnotation])
			require.Equal(t, tt.cidrs, got.Annotations[util.CidrAnnotation])
			require.Equal(t, tt.excludeIPs, got.Annotations[util.ExcludeIpsAnnotation])
		})
	}
}
