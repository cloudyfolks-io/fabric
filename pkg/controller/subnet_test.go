package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/ovn-kubernetes/libovsdb/ovsdb"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/internal"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

func Test_enqueueUpdateSubnet_defaultBinding(t *testing.T) {
	record := func(owner, marker string) *fabricv1.Subnet {
		s := &fabricv1.Subnet{
			ObjectMeta: metav1.ObjectMeta{Name: "net", Labels: map[string]string{netv1.LabelOwnerNamespace: owner}},
			Spec:       fabricv1.SubnetSpec{Namespaces: []string{"project", "shared"}},
		}
		if marker != "" {
			s.Annotations = map[string]string{netapi.AnnotationDefaultBinding: marker}
		}
		return s
	}
	for _, tt := range []struct {
		name          string
		before, after *fabricv1.Subnet
		want          []string
	}{
		{"adopt an existing binding", record("", ""), record("project", "true"), []string{"project"}},
		{"add marker only", record("project", ""), record("project", "true"), []string{"project"}},
		{"clear marker", record("project", "true"), record("project", "false"), []string{"project"}},
		{"drop marker", record("project", "true"), record("project", ""), []string{"project"}},
		{"move owner", record("project", "true"), record("shared", "true"), []string{"project", "shared"}},
		{"unchanged binding", record("project", "true"), record("project", "true"), nil},
		{"unmarked owner", record("", ""), record("project", "false"), nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := &Controller{
				addNamespaceQueue:      newTypedRateLimitingQueue[string]("AddNamespace", nil),
				addOrUpdateSubnetQueue: newTypedRateLimitingQueue[string]("AddOrUpdateSubnet", nil),
			}
			t.Cleanup(c.addNamespaceQueue.ShutDown)
			t.Cleanup(c.addOrUpdateSubnetQueue.ShutDown)
			tt.after.ResourceVersion = "2"
			c.enqueueUpdateSubnet(tt.before, tt.after)
			var got []string
			for c.addNamespaceQueue.Len() != 0 {
				ns, _ := c.addNamespaceQueue.Get()
				got = append(got, ns)
				c.addNamespaceQueue.Done(ns)
			}
			require.ElementsMatch(t, tt.want, got)
		})
	}
}

func Test_reconcileNamespaces_defaultBinding(t *testing.T) {
	subnet := &fabricv1.Subnet{
		ObjectMeta: metav1.ObjectMeta{
			Name: "public", Labels: map[string]string{netv1.LabelOwnerNamespace: "project"},
			Annotations: map[string]string{netapi.AnnotationDefaultBinding: "true"},
		},
		Spec: fabricv1.SubnetSpec{Namespaces: []string{"project", "shared"}, CIDRBlock: "10.0.2.0/24", ExcludeIps: []string{"10.0.2.1"}},
	}
	for _, tt := range []struct {
		name, switches, cidrs, excludes string
		wantQueued                      bool
	}{
		{"default is second", "other,public", "10.0.1.0/24;10.0.2.0/24", "10.0.1.1;10.0.2.1", true},
		{"misaligned CIDR", "public,other", "10.0.1.0/24;10.0.2.0/24", "10.0.2.1;10.0.1.1", true},
		{"stale exclusions", "public,other", "10.0.2.0/24;10.0.1.0/24", "10.0.2.5;10.0.1.1", true},
		{"already first", "public,other", "10.0.2.0/24;10.0.1.0/24", "10.0.2.1;10.0.1.1", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ns := func(name, switches, cidrs, excludes string) *corev1.Namespace {
				return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, Annotations: map[string]string{
					util.LogicalSwitchAnnotation: switches, util.CidrAnnotation: cidrs, util.ExcludeIpsAnnotation: excludes,
				}}}
			}
			fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Namespaces: []*corev1.Namespace{
				ns("project", tt.switches, tt.cidrs, tt.excludes),
				ns("shared", "other,public", "10.0.1.0/24;10.0.2.0/24", "10.0.1.1;10.0.2.1"),
			}})
			require.NoError(t, err)
			c := fc.fakeController
			c.addNamespaceQueue = newTypedRateLimitingQueue[string]("AddNamespace", nil)
			t.Cleanup(c.addNamespaceQueue.ShutDown)
			require.NoError(t, c.reconcileNamespaces(subnet))
			if !tt.wantQueued {
				require.Zero(t, c.addNamespaceQueue.Len())
				return
			}
			require.Equal(t, 1, c.addNamespaceQueue.Len())
			key, _ := c.addNamespaceQueue.Get()
			c.addNamespaceQueue.Done(key)
			require.Equal(t, "project", key)
		})
	}
}

func Test_handleDeleteLogicalSwitch_alreadyGone(t *testing.T) {
	ns := func(name, switches string) *corev1.Namespace {
		return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
			Name: name, Annotations: map[string]string{util.LogicalSwitchAnnotation: switches},
		}}
	}
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Namespaces: []*corev1.Namespace{ns("project", "public,legacy"), ns("other", "public-other")},
		Subnets: []*fabricv1.Subnet{{
			ObjectMeta: metav1.ObjectMeta{Name: "legacy"},
			Spec:       fabricv1.SubnetSpec{Namespaces: []string{"project"}, CIDRBlock: "10.0.1.0/24"},
		}},
	})
	require.NoError(t, err)
	c := fc.fakeController
	c.addNamespaceQueue = newTypedRateLimitingQueue[string]("AddNamespace", nil)
	t.Cleanup(c.addNamespaceQueue.ShutDown)
	fc.mockOvnClient.EXPECT().LogicalSwitchExists("public").Return(false, nil)

	require.NoError(t, c.handleDeleteLogicalSwitch("public"))
	require.Equal(t, 1, c.addNamespaceQueue.Len())
	key, _ := c.addNamespaceQueue.Get()
	defer c.addNamespaceQueue.Done(key)
	require.Equal(t, "project", key)
	require.NoError(t, c.handleAddNamespace(key))
	got, err := c.config.KubeClient.CoreV1().Namespaces().Get(t.Context(), key, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, "legacy", got.Annotations[util.LogicalSwitchAnnotation])
	require.Equal(t, "10.0.1.0/24", got.Annotations[util.CidrAnnotation])
}

func Test_readyToRemoveFinalizer(t *testing.T) {
	t.Parallel()

	now := metav1.NewTime(time.Now())

	tests := []struct {
		name   string
		subnet *fabricv1.Subnet
		want   bool
	}{
		{
			name:   "not deleted",
			subnet: &fabricv1.Subnet{},
			want:   false,
		},
		{
			name: "deleted with no IPs in use",
			subnet: &fabricv1.Subnet{
				ObjectMeta: metav1.ObjectMeta{DeletionTimestamp: &now},
				Status:     fabricv1.SubnetStatus{},
			},
			want: true,
		},
		{
			name: "deleted with V4 IPs in use",
			subnet: &fabricv1.Subnet{
				ObjectMeta: metav1.ObjectMeta{DeletionTimestamp: &now},
				Status:     fabricv1.SubnetStatus{V4UsingIPs: internal.NewBigInt(2), V6UsingIPs: internal.BigInt{}},
			},
			want: false,
		},
		{
			name: "deleted dual-stack with only V6 IPs in use",
			subnet: &fabricv1.Subnet{
				ObjectMeta: metav1.ObjectMeta{DeletionTimestamp: &now},
				Status:     fabricv1.SubnetStatus{V4UsingIPs: internal.BigInt{}, V6UsingIPs: internal.NewBigInt(3)},
			},
			want: false,
		},
		{
			name: "deleted dual-stack with both V4 and V6 IPs in use",
			subnet: &fabricv1.Subnet{
				ObjectMeta: metav1.ObjectMeta{DeletionTimestamp: &now},
				Status:     fabricv1.SubnetStatus{V4UsingIPs: internal.NewBigInt(1), V6UsingIPs: internal.NewBigInt(1)},
			},
			want: false,
		},
		{
			name: "deleted with only U2O interconnection IPv4 IP remaining",
			subnet: &fabricv1.Subnet{
				ObjectMeta: metav1.ObjectMeta{DeletionTimestamp: &now},
				Status: fabricv1.SubnetStatus{
					V4UsingIPs: internal.NewBigInt(1), V6UsingIPs: internal.BigInt{},
					U2OInterconnectionIP: "10.0.0.1",
				},
			},
			want: true,
		},
		{
			name: "deleted dual-stack with only U2O interconnection IPs remaining",
			subnet: &fabricv1.Subnet{
				ObjectMeta: metav1.ObjectMeta{DeletionTimestamp: &now},
				Status: fabricv1.SubnetStatus{
					V4UsingIPs: internal.NewBigInt(1), V6UsingIPs: internal.NewBigInt(1),
					U2OInterconnectionIP: "10.0.0.1,fd00::1",
				},
			},
			want: true,
		},
		{
			name: "deleted with U2O IP but extra IPs still in use",
			subnet: &fabricv1.Subnet{
				ObjectMeta: metav1.ObjectMeta{DeletionTimestamp: &now},
				Status: fabricv1.SubnetStatus{
					V4UsingIPs: internal.NewBigInt(2), V6UsingIPs: internal.NewBigInt(1),
					U2OInterconnectionIP: "10.0.0.1,fd00::1",
				},
			},
			want: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, readyToRemoveFinalizer(tc.subnet))
		})
	}
}

func TestDefaultVpcExternalSwitchPreservesVpcOwnedPorts(t *testing.T) {
	for _, tc := range []struct {
		name       string
		vpcName    string
		enabled    bool
		external   []string
		needRouter bool
		wantBare   bool
		wantError  bool
	}{
		{name: "explicit physical-gateway external leg", vpcName: util.DefaultVpc, enabled: true, external: []string{"services"}, wantBare: true},
		{name: "missing external leg is not resurrected", vpcName: util.DefaultVpc, enabled: true, external: []string{"services"}, wantBare: true},
		{name: "ordinary VLAN cleanup", vpcName: util.DefaultVpc},
		{name: "disabled desired external connection", vpcName: util.DefaultVpc, external: []string{"services"}},
		{name: "different desired external subnet", vpcName: util.DefaultVpc, enabled: true, external: []string{"transit"}},
		{name: "custom VPC behavior is unchanged", vpcName: "tenant-vpc", enabled: true, external: []string{"services"}},
		{name: "logical gateway behavior is unchanged", vpcName: util.DefaultVpc, enabled: true, external: []string{"services"}, needRouter: true},
		{name: "bare switch errors propagate", vpcName: util.DefaultVpc, enabled: true, external: []string{"services"}, wantBare: true, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fc, err := newFakeControllerWithOptions(t, nil)
			require.NoError(t, err)
			subnet := &fabricv1.Subnet{
				ObjectMeta: metav1.ObjectMeta{Name: "services"},
				Spec:       fabricv1.SubnetSpec{Vpc: tc.vpcName, Vlan: "services-vlan", CIDRBlock: "100.66.0.0/15"},
			}
			vpc := &fabricv1.Vpc{
				ObjectMeta: metav1.ObjectMeta{Name: tc.vpcName},
				Spec:       fabricv1.VpcSpec{EnableExternal: tc.enabled, ExtraExternalSubnets: tc.external},
				Status:     fabricv1.VpcStatus{Router: tc.vpcName, EnableExternal: true, ExtraExternalSubnets: []string{"services"}},
			}
			var response error
			if tc.wantError {
				response = errors.New("database unavailable")
			}
			if tc.wantBare {
				// No router-port create/update/delete call is allowed. In
				// particular the external .1 gateway must not replace the
				// VPC allocation .1.3, nor recreate an absent external leg.
				fc.mockOvnClient.EXPECT().CreateBareLogicalSwitch("services").Return(response)
			} else {
				fc.mockOvnClient.EXPECT().CreateLogicalSwitch(
					"services", tc.vpcName, "100.66.0.0/15", "100.66.0.1", "", tc.needRouter, false,
				).Return(nil)
			}
			err = fc.fakeController.reconcileSubnetLogicalSwitch(subnet, vpc, "100.66.0.1", "", tc.needRouter, false)
			if tc.wantError {
				require.ErrorIs(t, err, response)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestDefaultVpcVlanRoutePreservesExplicitExternalConnection(t *testing.T) {
	for _, tc := range []struct {
		name       string
		vpc        *fabricv1.Vpc
		wantDelete bool
		wantError  bool
		wantAllow  bool
	}{
		{
			// The leg also gets the allow policy of its CIDR: without it the
			// replies of a load balancer VIP on the leg follow the node
			// reroute of the backend and never reach the client (S1-B S1-24).
			name: "enabled explicit external subnet retains both ports",
			vpc: &fabricv1.Vpc{Spec: fabricv1.VpcSpec{
				EnableExternal: true, ExtraExternalSubnets: []string{"services"},
			}},
			wantAllow: true,
		},
		{
			name: "disabled external connection retains ordinary VLAN cleanup",
			vpc: &fabricv1.Vpc{Spec: fabricv1.VpcSpec{
				ExtraExternalSubnets: []string{"services"},
			}},
			wantDelete: true,
		},
		{
			name: "another external subnet does not protect this VLAN port",
			vpc: &fabricv1.Vpc{Spec: fabricv1.VpcSpec{
				EnableExternal: true, ExtraExternalSubnets: []string{"transit"},
			}},
			wantDelete: true,
		},
		{
			name: "stale observed status cannot retain a removed connection",
			vpc: &fabricv1.Vpc{
				Spec: fabricv1.VpcSpec{EnableExternal: true},
				Status: fabricv1.VpcStatus{
					EnableExternal: true, ExtraExternalSubnets: []string{"services"},
				},
			},
			wantDelete: true,
		},
		{
			name:      "unknown default VPC fails before deleting either port",
			wantError: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			options := &FakeControllerOptions{}
			if tc.vpc != nil {
				tc.vpc.Name = util.DefaultVpc
				options.Vpcs = []*fabricv1.Vpc{tc.vpc}
			}
			fc, err := newFakeControllerWithOptions(t, options)
			require.NoError(t, err)
			fc.fakeController.config.ExternalGatewaySwitch = "external"
			subnet := &fabricv1.Subnet{
				ObjectMeta: metav1.ObjectMeta{Name: "services"},
				Spec: fabricv1.SubnetSpec{
					Vpc: util.DefaultVpc, Vlan: "services-vlan", CIDRBlock: "100.66.0.0/15", Gateway: "100.66.0.1",
				},
			}
			if tc.wantAllow {
				fc.mockOvnClient.EXPECT().AddLogicalRouterPolicy(
					util.DefaultVpc, util.SubnetRouterPolicyPriority, "ip4.dst == 100.66.0.0/15",
					string(fabricv1.PolicyRouteActionAllow), gomock.Nil(), gomock.Nil(), gomock.Any(),
				).Return(nil)
			}
			if tc.wantDelete {
				fc.mockOvnClient.EXPECT().DeleteLogicalSwitchPort("services-" + util.DefaultVpc).Return(nil)
				fc.mockOvnClient.EXPECT().DeleteLogicalRouterPort(util.DefaultVpc + "-services").Return(nil)
			}
			if !tc.wantError {
				// U2O cleanup still runs, but no router exists in this fixture.
				fc.mockOvnClient.EXPECT().GetLogicalRouter(util.DefaultVpc, true).Return(nil, nil).Times(2)
			}
			err = fc.fakeController.reconcileOvnDefaultVpcRoute(subnet)
			if tc.wantError {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestAddPolicyRouteForU2OInterconn_OverlayOnlyRouting(t *testing.T) {
	t.Parallel()

	const (
		subnetName  = "subnet-a"
		overlayName = "overlay-a"
		vlanName    = "vlan1"
		cidr        = "10.16.1.0/24"
		overlayCIDR = "10.244.0.0/16"
		gateway     = "10.16.1.1"
	)

	subnet := &fabricv1.Subnet{
		ObjectMeta: metav1.ObjectMeta{Name: subnetName},
		Spec: fabricv1.SubnetSpec{
			Vpc:                util.DefaultVpc,
			Vlan:               vlanName,
			CIDRBlock:          cidr,
			Gateway:            gateway,
			U2OInterconnection: true,
			U2OFeatures: fabricv1.U2OFeatures{
				OverlayOnlyRouting: true,
			},
		},
		Status: fabricv1.SubnetStatus{
			U2OInterconnectionVPC: util.DefaultVpc,
		},
	}
	overlaySubnet := &fabricv1.Subnet{
		ObjectMeta: metav1.ObjectMeta{Name: overlayName},
		Spec: fabricv1.SubnetSpec{
			Vpc:       util.DefaultVpc,
			CIDRBlock: overlayCIDR,
		},
	}

	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Subnets: []*fabricv1.Subnet{subnet, overlaySubnet},
	})
	require.NoError(t, err)

	ctrl := fc.fakeController
	mockOvnClient := fc.mockOvnClient
	u2oExcludeIP4Ag := strings.ReplaceAll(fmt.Sprintf(util.U2OExcludeIPAg, subnet.Name, "ip4"), "-", ".")
	u2oExcludeIP6Ag := strings.ReplaceAll(fmt.Sprintf(util.U2OExcludeIPAg, subnet.Name, "ip6"), "-", ".")
	overlayCIDRs4Ag, overlayCIDRs6Ag := u2oOverlayCIDRsAddressSetNames(subnet.Spec.Vpc)
	overlayExternalIDs := u2oOverlayCIDRsAddressSetExternalIDs(subnet.Spec.Vpc)
	overlayPolicyExternalIDs := buildPolicyRouteExternalIDs(subnet.Name, map[string]string{
		"isU2ORoutePolicy":            "true",
		"isU2OOverlayOnlyRoutePolicy": "true",
	})
	routeExternalIDs := buildPolicyRouteExternalIDs(subnet.Name, map[string]string{"isU2ORoutePolicy": "true"})

	mockOvnClient.EXPECT().CreateAddressSet(u2oExcludeIP4Ag, routeExternalIDs).Return(nil)
	mockOvnClient.EXPECT().CreateAddressSet(u2oExcludeIP6Ag, routeExternalIDs).Return(nil)
	mockOvnClient.EXPECT().CreateAddressSet(overlayCIDRs4Ag, overlayExternalIDs).Return(nil)
	mockOvnClient.EXPECT().CreateAddressSet(overlayCIDRs6Ag, overlayExternalIDs).Return(nil)
	mockOvnClient.EXPECT().AddressSetUpdateAddress(overlayCIDRs4Ag, overlayCIDR).Return(nil)
	mockOvnClient.EXPECT().AddressSetUpdateAddress(overlayCIDRs6Ag).Return(nil)
	mockOvnClient.EXPECT().AddLogicalRouterPolicy(util.DefaultVpc, util.U2OSubnetPolicyPriority, fmt.Sprintf("ip4.src == $%s && ip4.dst == %s", overlayCIDRs4Ag, cidr), string(fabricv1.PolicyRouteActionAllow), ([]string)(nil), ([]string)(nil), overlayPolicyExternalIDs).Return(nil)
	mockOvnClient.EXPECT().AddLogicalRouterPolicy(util.DefaultVpc, util.SubnetRouterPolicyPriority, fmt.Sprintf("ip4.dst == $%s && ip4.src == %s", u2oExcludeIP4Ag, cidr), string(fabricv1.PolicyRouteActionReroute), []string{gateway}, ([]string)(nil), overlayPolicyExternalIDs).Return(nil)
	mockOvnClient.EXPECT().AddLogicalRouterPolicy(util.DefaultVpc, util.U2OSameSubnetPolicyPriority, fmt.Sprintf("ip4.src == %s && ip4.dst == %s", cidr, cidr), string(fabricv1.PolicyRouteActionAllow), ([]string)(nil), ([]string)(nil), overlayPolicyExternalIDs).Return(nil)
	mockOvnClient.EXPECT().AddLogicalRouterPolicy(util.DefaultVpc, util.U2OPhysicalGatewayPolicyPriority, fmt.Sprintf("ip4.src == %s", cidr), string(fabricv1.PolicyRouteActionReroute), []string{gateway}, ([]string)(nil), routeExternalIDs).Return(nil)
	mockOvnClient.EXPECT().GetLogicalRouter(util.DefaultVpc, true).Return(&ovnnb.LogicalRouter{Name: util.DefaultVpc}, nil)
	mockOvnClient.EXPECT().ListLogicalRouterPolicies(util.DefaultVpc, -1, map[string]string{
		"isU2ORoutePolicy": "true",
		"vendor":           util.VendorTag,
		"subnet":           subnet.Name,
	}, true).Return(nil, nil)

	err = ctrl.addPolicyRouteForU2OInterconn(subnet)
	require.NoError(t, err)
}

func TestAddPolicyRouteForU2OInterconn_OverlayOnlyRoutingDeletesLegacyPolicies(t *testing.T) {
	t.Parallel()

	const (
		subnetName  = "subnet-a"
		overlayName = "overlay-a"
		vlanName    = "vlan1"
		cidr        = "10.16.1.0/24"
		overlayCIDR = "10.244.0.0/16"
		gateway     = "10.16.1.1"
	)

	subnet := &fabricv1.Subnet{
		ObjectMeta: metav1.ObjectMeta{Name: subnetName},
		Spec: fabricv1.SubnetSpec{
			Vpc:                util.DefaultVpc,
			Vlan:               vlanName,
			CIDRBlock:          cidr,
			Gateway:            gateway,
			U2OInterconnection: true,
			U2OFeatures: fabricv1.U2OFeatures{
				OverlayOnlyRouting: true,
			},
		},
		Status: fabricv1.SubnetStatus{
			U2OInterconnectionVPC: util.DefaultVpc,
		},
	}
	overlaySubnet := &fabricv1.Subnet{
		ObjectMeta: metav1.ObjectMeta{Name: overlayName},
		Spec: fabricv1.SubnetSpec{
			Vpc:       util.DefaultVpc,
			CIDRBlock: overlayCIDR,
		},
	}

	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Subnets: []*fabricv1.Subnet{subnet, overlaySubnet},
	})
	require.NoError(t, err)

	ctrl := fc.fakeController
	mockOvnClient := fc.mockOvnClient
	u2oExcludeIP4Ag := strings.ReplaceAll(fmt.Sprintf(util.U2OExcludeIPAg, subnet.Name, "ip4"), "-", ".")
	u2oExcludeIP6Ag := strings.ReplaceAll(fmt.Sprintf(util.U2OExcludeIPAg, subnet.Name, "ip6"), "-", ".")
	overlayCIDRs4Ag, overlayCIDRs6Ag := u2oOverlayCIDRsAddressSetNames(subnet.Spec.Vpc)
	overlayExternalIDs := u2oOverlayCIDRsAddressSetExternalIDs(subnet.Spec.Vpc)
	overlayPolicyExternalIDs := buildPolicyRouteExternalIDs(subnet.Name, map[string]string{
		"isU2ORoutePolicy":            "true",
		"isU2OOverlayOnlyRoutePolicy": "true",
	})
	routeExternalIDs := buildPolicyRouteExternalIDs(subnet.Name, map[string]string{"isU2ORoutePolicy": "true"})

	legacyAllowMatch := fmt.Sprintf("ip4.dst == %s", cidr)
	legacyNodeMatch := fmt.Sprintf("ip4.dst == $%s && ip4.src == %s", u2oExcludeIP4Ag, cidr)
	overlayToUnderlayMatch := fmt.Sprintf("ip4.src == $%s && ip4.dst == %s", overlayCIDRs4Ag, cidr)
	underlayToOverlayMatch := fmt.Sprintf("ip4.src == %s && ip4.dst == $%s", cidr, overlayCIDRs4Ag)
	sameSubnetMatch := fmt.Sprintf("ip4.src == %s && ip4.dst == %s", cidr, cidr)
	physicalGwMatch := fmt.Sprintf("ip4.src == %s", cidr)

	mockOvnClient.EXPECT().CreateAddressSet(u2oExcludeIP4Ag, routeExternalIDs).Return(nil)
	mockOvnClient.EXPECT().CreateAddressSet(u2oExcludeIP6Ag, routeExternalIDs).Return(nil)
	mockOvnClient.EXPECT().CreateAddressSet(overlayCIDRs4Ag, overlayExternalIDs).Return(nil)
	mockOvnClient.EXPECT().CreateAddressSet(overlayCIDRs6Ag, overlayExternalIDs).Return(nil)
	mockOvnClient.EXPECT().AddressSetUpdateAddress(overlayCIDRs4Ag, overlayCIDR).Return(nil)
	mockOvnClient.EXPECT().AddressSetUpdateAddress(overlayCIDRs6Ag).Return(nil)
	mockOvnClient.EXPECT().AddLogicalRouterPolicy(util.DefaultVpc, util.U2OSubnetPolicyPriority, overlayToUnderlayMatch, string(fabricv1.PolicyRouteActionAllow), ([]string)(nil), ([]string)(nil), overlayPolicyExternalIDs).Return(nil)
	mockOvnClient.EXPECT().AddLogicalRouterPolicy(util.DefaultVpc, util.SubnetRouterPolicyPriority, legacyNodeMatch, string(fabricv1.PolicyRouteActionReroute), []string{gateway}, ([]string)(nil), overlayPolicyExternalIDs).Return(nil)
	mockOvnClient.EXPECT().AddLogicalRouterPolicy(util.DefaultVpc, util.U2OSameSubnetPolicyPriority, sameSubnetMatch, string(fabricv1.PolicyRouteActionAllow), ([]string)(nil), ([]string)(nil), overlayPolicyExternalIDs).Return(nil)
	mockOvnClient.EXPECT().AddLogicalRouterPolicy(util.DefaultVpc, util.U2OPhysicalGatewayPolicyPriority, physicalGwMatch, string(fabricv1.PolicyRouteActionReroute), []string{gateway}, ([]string)(nil), routeExternalIDs).Return(nil)
	mockOvnClient.EXPECT().GetLogicalRouter(util.DefaultVpc, true).Return(&ovnnb.LogicalRouter{Name: util.DefaultVpc}, nil)
	mockOvnClient.EXPECT().ListLogicalRouterPolicies(util.DefaultVpc, -1, map[string]string{
		"isU2ORoutePolicy": "true",
		"vendor":           util.VendorTag,
		"subnet":           subnet.Name,
	}, true).Return([]*ovnnb.LogicalRouterPolicy{
		{
			UUID:     "legacy-allow",
			Priority: util.U2OSubnetPolicyPriority,
			Match:    legacyAllowMatch,
		},
		{
			UUID:     "legacy-node",
			Priority: util.SubnetRouterPolicyPriority,
			Match:    legacyNodeMatch,
		},
		{
			UUID:     "overlay-to-underlay",
			Priority: util.U2OSubnetPolicyPriority,
			Match:    overlayToUnderlayMatch,
		},
		{
			UUID:     "underlay-to-overlay",
			Priority: util.U2OSubnetPolicyPriority,
			Match:    underlayToOverlayMatch,
		},
		{
			UUID:     "old-physical-gw",
			Priority: util.GatewayRouterPolicyPriority,
			Match:    physicalGwMatch,
		},
		{
			UUID:     "physical-gw",
			Priority: util.U2OPhysicalGatewayPolicyPriority,
			Match:    physicalGwMatch,
		},
		{
			UUID:     "same-subnet",
			Priority: util.U2OSameSubnetPolicyPriority,
			Match:    sameSubnetMatch,
		},
	}, nil)
	mockOvnClient.EXPECT().DeleteLogicalRouterPolicyByUUID(util.DefaultVpc, "legacy-allow").Return(nil)
	mockOvnClient.EXPECT().DeleteLogicalRouterPolicyByUUID(util.DefaultVpc, "underlay-to-overlay").Return(nil)
	mockOvnClient.EXPECT().DeleteLogicalRouterPolicyByUUID(util.DefaultVpc, "old-physical-gw").Return(nil)

	err = ctrl.addPolicyRouteForU2OInterconn(subnet)
	require.NoError(t, err)
}

func TestAddPolicyRouteForU2OInterconn_LegacyRoutingDeletesOverlayOnlyPolicies(t *testing.T) {
	t.Parallel()

	const (
		subnetName = "subnet-a"
		vlanName   = "vlan1"
		cidr       = "10.16.1.0/24"
		gateway    = "10.16.1.1"
	)

	subnet := &fabricv1.Subnet{
		ObjectMeta: metav1.ObjectMeta{Name: subnetName},
		Spec: fabricv1.SubnetSpec{
			Vpc:                util.DefaultVpc,
			Vlan:               vlanName,
			CIDRBlock:          cidr,
			Gateway:            gateway,
			U2OInterconnection: true,
		},
		Status: fabricv1.SubnetStatus{
			U2OInterconnectionVPC: util.DefaultVpc,
		},
	}

	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Subnets: []*fabricv1.Subnet{subnet},
	})
	require.NoError(t, err)

	ctrl := fc.fakeController
	mockOvnClient := fc.mockOvnClient
	u2oExcludeIP4Ag := strings.ReplaceAll(fmt.Sprintf(util.U2OExcludeIPAg, subnet.Name, "ip4"), "-", ".")
	u2oExcludeIP6Ag := strings.ReplaceAll(fmt.Sprintf(util.U2OExcludeIPAg, subnet.Name, "ip6"), "-", ".")
	overlayCIDRs4Ag, _ := u2oOverlayCIDRsAddressSetNames(subnet.Spec.Vpc)
	routeExternalIDs := buildPolicyRouteExternalIDs(subnet.Name, map[string]string{"isU2ORoutePolicy": "true"})

	legacyAllowMatch := fmt.Sprintf("ip4.dst == %s", cidr)
	legacyNodeMatch := fmt.Sprintf("ip4.dst == $%s && ip4.src == %s", u2oExcludeIP4Ag, cidr)
	physicalGwMatch := fmt.Sprintf("ip4.src == %s", cidr)
	overlayToUnderlayMatch := fmt.Sprintf("ip4.src == $%s && ip4.dst == %s", overlayCIDRs4Ag, cidr)
	underlayToOverlayMatch := fmt.Sprintf("ip4.src == %s && ip4.dst == $%s", cidr, overlayCIDRs4Ag)
	sameSubnetMatch := fmt.Sprintf("ip4.src == %s && ip4.dst == %s", cidr, cidr)

	mockOvnClient.EXPECT().CreateAddressSet(u2oExcludeIP4Ag, routeExternalIDs).Return(nil)
	mockOvnClient.EXPECT().CreateAddressSet(u2oExcludeIP6Ag, routeExternalIDs).Return(nil)
	mockOvnClient.EXPECT().AddLogicalRouterPolicy(util.DefaultVpc, util.U2OSubnetPolicyPriority, legacyAllowMatch, string(fabricv1.PolicyRouteActionAllow), ([]string)(nil), ([]string)(nil), routeExternalIDs).Return(nil)
	mockOvnClient.EXPECT().AddLogicalRouterPolicy(util.DefaultVpc, util.SubnetRouterPolicyPriority, legacyNodeMatch, string(fabricv1.PolicyRouteActionReroute), []string{gateway}, ([]string)(nil), routeExternalIDs).Return(nil)
	mockOvnClient.EXPECT().AddLogicalRouterPolicy(util.DefaultVpc, util.GatewayRouterPolicyPriority, physicalGwMatch, string(fabricv1.PolicyRouteActionReroute), []string{gateway}, ([]string)(nil), routeExternalIDs).Return(nil)
	mockOvnClient.EXPECT().GetLogicalRouter(util.DefaultVpc, true).Return(&ovnnb.LogicalRouter{Name: util.DefaultVpc}, nil)
	mockOvnClient.EXPECT().ListLogicalRouterPolicies(util.DefaultVpc, -1, map[string]string{
		"isU2ORoutePolicy": "true",
		"vendor":           util.VendorTag,
		"subnet":           subnet.Name,
	}, true).Return([]*ovnnb.LogicalRouterPolicy{
		{
			UUID:     "legacy-allow",
			Priority: util.U2OSubnetPolicyPriority,
			Match:    legacyAllowMatch,
		},
		{
			UUID:     "legacy-node",
			Priority: util.SubnetRouterPolicyPriority,
			Match:    legacyNodeMatch,
		},
		{
			UUID:     "physical-gw",
			Priority: util.GatewayRouterPolicyPriority,
			Match:    physicalGwMatch,
		},
		{
			UUID:     "overlay-to-underlay",
			Priority: util.U2OSubnetPolicyPriority,
			Match:    overlayToUnderlayMatch,
		},
		{
			UUID:     "underlay-to-overlay",
			Priority: util.U2OSubnetPolicyPriority,
			Match:    underlayToOverlayMatch,
		},
		{
			UUID:     "overlay-only-physical-gw",
			Priority: util.U2OPhysicalGatewayPolicyPriority,
			Match:    physicalGwMatch,
		},
		{
			UUID:     "overlay-only-same-subnet",
			Priority: util.U2OSameSubnetPolicyPriority,
			Match:    sameSubnetMatch,
		},
	}, nil)
	mockOvnClient.EXPECT().DeleteLogicalRouterPolicyByUUID(util.DefaultVpc, "overlay-to-underlay").Return(nil)
	mockOvnClient.EXPECT().DeleteLogicalRouterPolicyByUUID(util.DefaultVpc, "underlay-to-overlay").Return(nil)
	mockOvnClient.EXPECT().DeleteLogicalRouterPolicyByUUID(util.DefaultVpc, "overlay-only-physical-gw").Return(nil)
	mockOvnClient.EXPECT().DeleteLogicalRouterPolicyByUUID(util.DefaultVpc, "overlay-only-same-subnet").Return(nil)

	err = ctrl.addPolicyRouteForU2OInterconn(subnet)
	require.NoError(t, err)
}

func TestSyncU2OOverlayCIDRsAddressSet_UpdatesAfterOverlaySubnetDeletion(t *testing.T) {
	t.Parallel()

	const (
		vpcName      = util.DefaultVpc
		overlayAName = "overlay-a"
		overlayBName = "overlay-b"
		underlayName = "underlay-a"
		overlayAV4   = "10.244.0.0/16"
		overlayAV6   = "fd00:244::/64"
		overlayBV4   = "10.245.0.0/16"
		overlayBV6   = "fd00:245::/64"
		underlayCIDR = "10.16.1.0/24"
		underlayVlan = "vlan1"
	)

	overlayA := &fabricv1.Subnet{
		ObjectMeta: metav1.ObjectMeta{Name: overlayAName},
		Spec: fabricv1.SubnetSpec{
			Vpc:       vpcName,
			CIDRBlock: overlayAV4 + "," + overlayAV6,
		},
	}
	overlayB := &fabricv1.Subnet{
		ObjectMeta: metav1.ObjectMeta{Name: overlayBName},
		Spec: fabricv1.SubnetSpec{
			Vpc:       vpcName,
			CIDRBlock: overlayBV4 + "," + overlayBV6,
		},
	}
	underlay := &fabricv1.Subnet{
		ObjectMeta: metav1.ObjectMeta{Name: underlayName},
		Spec: fabricv1.SubnetSpec{
			Vpc:       vpcName,
			Vlan:      underlayVlan,
			CIDRBlock: underlayCIDR,
		},
	}

	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Subnets: []*fabricv1.Subnet{overlayA, overlayB, underlay},
	})
	require.NoError(t, err)

	ctrl := fc.fakeController
	mockOvnClient := fc.mockOvnClient
	overlayCIDRs4Ag, overlayCIDRs6Ag := u2oOverlayCIDRsAddressSetNames(vpcName)
	overlayExternalIDs := u2oOverlayCIDRsAddressSetExternalIDs(vpcName)

	mockOvnClient.EXPECT().CreateAddressSet(overlayCIDRs4Ag, overlayExternalIDs).Return(nil).Times(2)
	mockOvnClient.EXPECT().CreateAddressSet(overlayCIDRs6Ag, overlayExternalIDs).Return(nil).Times(2)
	mockOvnClient.EXPECT().
		AddressSetUpdateAddress(overlayCIDRs4Ag, gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ string, addresses ...string) error {
			require.ElementsMatch(t, []string{overlayAV4, overlayBV4}, addresses)
			return nil
		})
	mockOvnClient.EXPECT().
		AddressSetUpdateAddress(overlayCIDRs6Ag, gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ string, addresses ...string) error {
			require.ElementsMatch(t, []string{overlayAV6, overlayBV6}, addresses)
			return nil
		})
	mockOvnClient.EXPECT().
		AddressSetUpdateAddress(overlayCIDRs4Ag, overlayAV4).
		Return(nil)
	mockOvnClient.EXPECT().
		AddressSetUpdateAddress(overlayCIDRs6Ag, overlayAV6).
		Return(nil)

	v4CIDRs, v6CIDRs, err := ctrl.syncU2OOverlayCIDRsAddressSet(vpcName, "")
	require.NoError(t, err)
	require.ElementsMatch(t, []string{overlayAV4, overlayBV4}, v4CIDRs)
	require.ElementsMatch(t, []string{overlayAV6, overlayBV6}, v6CIDRs)

	err = fc.fakeInformers.subnetInformer.Informer().GetStore().Delete(overlayB)
	require.NoError(t, err)

	v4CIDRs, v6CIDRs, err = ctrl.syncU2OOverlayCIDRsAddressSet(vpcName, "")
	require.NoError(t, err)
	require.Equal(t, []string{overlayAV4}, v4CIDRs)
	require.Equal(t, []string{overlayAV6}, v6CIDRs)
}

func Test_reconcileVips(t *testing.T) {
	t.Parallel()

	fakeController := newFakeController(t)
	ctrl := fakeController.fakeController
	mockOvnClient := fakeController.mockOvnClient

	subnet := &fabricv1.Subnet{
		ObjectMeta: metav1.ObjectMeta{
			Name: "ovn-test",
		},
		Spec: fabricv1.SubnetSpec{
			Vips: []string{"192.168.123.10", "192.168.123.11", "192.168.123.12", "192.168.123.13"},
		},
	}

	mockLsp := func(lsName, lspName, vip string) ovnnb.LogicalSwitchPort {
		return ovnnb.LogicalSwitchPort{
			Name: lspName,
			ExternalIDs: map[string]string{
				"ls": lsName,
			},
			Options: map[string]string{
				"virtual-ip": vip,
			},
		}
	}

	lsps := []ovnnb.LogicalSwitchPort{
		mockLsp("", "ovn-test-vip-192.168.123.8", "192.168.123.8"),
		mockLsp("", "ovn-test-vip-192.168.123.9", "192.168.123.9"),
		mockLsp("", "ovn-test-vip-192.168.123.10", "192.168.123.10"),
	}

	t.Run("existent vips and new vips has intersection", func(t *testing.T) {
		mockOvnClient.EXPECT().ListLogicalSwitchPorts(true, gomock.Any(), gomock.Any()).Return(lsps, nil)
		mockOvnClient.EXPECT().DeleteLogicalSwitchPort("ovn-test-vip-192.168.123.8").Return(nil)
		mockOvnClient.EXPECT().DeleteLogicalSwitchPort("ovn-test-vip-192.168.123.9").Return(nil)
		mockOvnClient.EXPECT().CreateVirtualLogicalSwitchPorts(subnet.Name, "192.168.123.11", "192.168.123.12", "192.168.123.13").Return(nil)

		err := ctrl.reconcileVips(subnet)
		require.NoError(t, err)
	})

	t.Run("existent vips is empty", func(t *testing.T) {
		mockOvnClient.EXPECT().ListLogicalSwitchPorts(true, gomock.Any(), gomock.Any()).Return(nil, nil)
		mockOvnClient.EXPECT().CreateVirtualLogicalSwitchPorts(subnet.Name, "192.168.123.10", "192.168.123.11", "192.168.123.12", "192.168.123.13").Return(nil)

		err := ctrl.reconcileVips(subnet)
		require.NoError(t, err)
	})

	t.Run("new vips is empty", func(t *testing.T) {
		subnet := &fabricv1.Subnet{
			ObjectMeta: metav1.ObjectMeta{
				Name: "ovn-test",
			},
		}

		mockOvnClient.EXPECT().ListLogicalSwitchPorts(true, gomock.Any(), gomock.Any()).Return(lsps, nil)
		mockOvnClient.EXPECT().DeleteLogicalSwitchPort("ovn-test-vip-192.168.123.8").Return(nil)
		mockOvnClient.EXPECT().DeleteLogicalSwitchPort("ovn-test-vip-192.168.123.9").Return(nil)
		mockOvnClient.EXPECT().DeleteLogicalSwitchPort("ovn-test-vip-192.168.123.10").Return(nil)
		mockOvnClient.EXPECT().CreateVirtualLogicalSwitchPorts(subnet.Name).Return(nil)

		err := ctrl.reconcileVips(subnet)
		require.NoError(t, err)
	})

	t.Run("ports of Vip objects are left alone", func(t *testing.T) {
		vipPorts := []ovnnb.LogicalSwitchPort{
			mockLsp("", "vip-web", "192.168.123.200"),
			mockLsp("", "vip-listed", "192.168.123.10"),
		}
		mockOvnClient.EXPECT().ListLogicalSwitchPorts(true, gomock.Any(), gomock.Any()).Return(vipPorts, nil)
		mockOvnClient.EXPECT().CreateVirtualLogicalSwitchPorts(subnet.Name, "192.168.123.11", "192.168.123.12", "192.168.123.13").Return(nil)

		require.NoError(t, ctrl.reconcileVips(subnet))
	})
}

func Test_syncVirtualPort(t *testing.T) {
	t.Parallel()

	fakeController := newFakeController(t)
	ctrl := fakeController.fakeController
	fakeinformers := fakeController.fakeInformers
	mockOvnClient := fakeController.mockOvnClient

	lspNamePrefix := "sync-virt-lsp"

	subnet := &fabricv1.Subnet{
		ObjectMeta: metav1.ObjectMeta{
			Name: "ovn-test",
		},
		Spec: fabricv1.SubnetSpec{
			CIDRBlock: "192.168.123.0/24",
			Vips:      []string{"192.168.123.10", "192.168.123.11", "192.168.123.12", "192.168.123.13"},
		},
	}

	err := fakeinformers.subnetInformer.Informer().GetStore().Add(subnet)
	require.NoError(t, err)

	mockLsp := func(lsName, lspName, vips string) ovnnb.LogicalSwitchPort {
		return ovnnb.LogicalSwitchPort{
			Name: lspName,
			ExternalIDs: map[string]string{
				"ls":   lsName,
				"vips": vips,
			},
		}
	}

	lsps := []ovnnb.LogicalSwitchPort{
		mockLsp("", lspNamePrefix+"-0", "192.168.123.10,192.168.123.11"),
		mockLsp("", lspNamePrefix+"-1", "192.168.123.10,192.168.123.11"),
	}

	mockOvnClient.EXPECT().ListNormalLogicalSwitchPorts(true, gomock.Any()).Return(lsps, nil)
	virtualParents := fmt.Sprintf("%s,%s", lspNamePrefix+"-0", lspNamePrefix+"-1")
	mockOvnClient.EXPECT().SetLogicalSwitchPortVirtualParents(subnet.Name, virtualParents, "192.168.123.10").Return(nil)
	mockOvnClient.EXPECT().SetLogicalSwitchPortVirtualParents(subnet.Name, virtualParents, "192.168.123.11").Return(nil)

	err = ctrl.syncVirtualPort(subnet.Name)
	require.NoError(t, err)
}

func Test_syncVirtualPort_noSubstringMatch(t *testing.T) {
	t.Parallel()

	fakeController := newFakeController(t)
	ctrl := fakeController.fakeController
	fakeinformers := fakeController.fakeInformers
	mockOvnClient := fakeController.mockOvnClient

	subnet := &fabricv1.Subnet{
		ObjectMeta: metav1.ObjectMeta{
			Name: "ovn-test",
		},
		Spec: fabricv1.SubnetSpec{
			CIDRBlock: "10.0.0.0/24",
			Vips:      []string{"10.0.0.1"},
		},
	}

	err := fakeinformers.subnetInformer.Informer().GetStore().Add(subnet)
	require.NoError(t, err)

	lsps := []ovnnb.LogicalSwitchPort{
		{
			Name: "lsp-no-match",
			ExternalIDs: map[string]string{
				"ls":   "",
				"vips": "10.0.0.10,10.0.0.2",
			},
		},
		{
			Name: "lsp-match",
			ExternalIDs: map[string]string{
				"ls":   "",
				"vips": "10.0.0.1,10.0.0.3",
			},
		},
	}

	mockOvnClient.EXPECT().ListNormalLogicalSwitchPorts(true, gomock.Any()).Return(lsps, nil)

	mockOvnClient.EXPECT().SetLogicalSwitchPortVirtualParents(subnet.Name, "lsp-match", "10.0.0.1").Return(nil)

	err = ctrl.syncVirtualPort(subnet.Name)
	require.NoError(t, err)
}

func Test_formatSubnet(t *testing.T) {
	t.Parallel()

	fakeController := newFakeController(t)
	ctrl := fakeController.fakeController

	tests := map[string]struct {
		input  *fabricv1.Subnet
		output *fabricv1.Subnet
	}{
		"simple subnet with cidr block only": {
			input: &fabricv1.Subnet{
				ObjectMeta: metav1.ObjectMeta{
					Name: "simple",
				},
				Spec: fabricv1.SubnetSpec{
					CIDRBlock: "192.168.0.1/24",
				},
			},
			output: &fabricv1.Subnet{
				ObjectMeta: metav1.ObjectMeta{
					Name: "simple",
				},
				Spec: fabricv1.SubnetSpec{
					CIDRBlock:   "192.168.0.0/24",
					Protocol:    fabricv1.ProtocolIPv4,
					Gateway:     "192.168.0.1",
					Vpc:         ctrl.config.ClusterRouter,
					ExcludeIps:  []string{"192.168.0.1"},
					Provider:    util.OvnProvider,
					GatewayType: fabricv1.GWDistributedType,
					EnableLb:    new(ctrl.config.EnableLb),
				},
			},
		},
		"complete subnet that do not need to be formatted": {
			input: &fabricv1.Subnet{
				ObjectMeta: metav1.ObjectMeta{
					Name: "complete",
				},
				Spec: fabricv1.SubnetSpec{
					CIDRBlock:   "192.168.0.0/24",
					Protocol:    fabricv1.ProtocolIPv4,
					Gateway:     "192.168.0.255",
					Vpc:         "test-vpc",
					ExcludeIps:  []string{"192.168.0.1", "192.168.0.255"},
					Provider:    "ovn.test-provider",
					GatewayType: fabricv1.GWCentralizedType,
					EnableLb:    new(false),
				},
			},
			output: &fabricv1.Subnet{
				ObjectMeta: metav1.ObjectMeta{
					Name: "complete",
				},
				Spec: fabricv1.SubnetSpec{
					CIDRBlock:   "192.168.0.0/24",
					Protocol:    fabricv1.ProtocolIPv4,
					Gateway:     "192.168.0.255",
					Vpc:         "test-vpc",
					ExcludeIps:  []string{"192.168.0.1", "192.168.0.255"},
					Provider:    "ovn.test-provider",
					GatewayType: fabricv1.GWCentralizedType,
					EnableLb:    new(false),
				},
			},
		},
		"do not format gatewayType for custom VPC subnet": {
			input: &fabricv1.Subnet{
				ObjectMeta: metav1.ObjectMeta{
					Name: "custom-vpc",
				},
				Spec: fabricv1.SubnetSpec{
					CIDRBlock:  "192.168.0.0/24",
					Protocol:   fabricv1.ProtocolIPv4,
					Gateway:    "192.168.0.255",
					Vpc:        "test-vpc",
					ExcludeIps: []string{"192.168.0.1", "192.168.0.255"},
					Provider:   "ovn.test-provider",
					EnableLb:   new(false),
				},
			},
			output: &fabricv1.Subnet{
				ObjectMeta: metav1.ObjectMeta{
					Name: "custom-vpc",
				},
				Spec: fabricv1.SubnetSpec{
					CIDRBlock:  "192.168.0.0/24",
					Protocol:   fabricv1.ProtocolIPv4,
					Gateway:    "192.168.0.255",
					Vpc:        "test-vpc",
					ExcludeIps: []string{"192.168.0.1", "192.168.0.255"},
					Provider:   "ovn.test-provider",
					EnableLb:   new(false),
				},
			},
		},
		"do not format gatewayType for non ovn subnet": {
			input: &fabricv1.Subnet{
				ObjectMeta: metav1.ObjectMeta{
					Name: "external",
				},
				Spec: fabricv1.SubnetSpec{
					CIDRBlock:  "192.168.0.0/24",
					Protocol:   fabricv1.ProtocolIPv4,
					Gateway:    "192.168.0.255",
					ExcludeIps: []string{"192.168.0.1", "192.168.0.255"},
					Provider:   "test-provider",
					EnableLb:   new(false),
				},
			},
			output: &fabricv1.Subnet{
				ObjectMeta: metav1.ObjectMeta{
					Name: "external",
				},
				Spec: fabricv1.SubnetSpec{
					CIDRBlock:  "192.168.0.0/24",
					Protocol:   fabricv1.ProtocolIPv4,
					Gateway:    "192.168.0.255",
					ExcludeIps: []string{"192.168.0.1", "192.168.0.255"},
					Provider:   "test-provider",
					EnableLb:   new(false),
				},
			},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			_, err := ctrl.config.FabricClient.FabricV1().Subnets().Create(context.Background(), tc.input, metav1.CreateOptions{})
			require.NoError(t, err)
			formattedSubnet, err := ctrl.formatSubnet(tc.input)
			require.NoError(t, err)
			formattedSubnet.SetManagedFields(nil)
			require.Equal(t, tc.output, formattedSubnet)
			err = ctrl.config.FabricClient.FabricV1().Subnets().Delete(context.Background(), tc.input.Name, metav1.DeleteOptions{})
			require.NoError(t, err)
		})
	}
}

func Test_handleAddOrUpdateSubnet_vlanValidationError(t *testing.T) {
	t.Parallel()

	subnet := &fabricv1.Subnet{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-underlay",
		},
		Spec: fabricv1.SubnetSpec{
			CIDRBlock: "10.0.0.0/24",
			Gateway:   "10.0.0.1",
			Vlan:      "non-existent-vlan",
		},
	}

	fakeController, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Subnets: []*fabricv1.Subnet{subnet},
	})
	require.NoError(t, err)
	ctrl := fakeController.fakeController

	err = ctrl.handleAddOrUpdateSubnet("test-underlay")
	require.Error(t, err)
	require.Contains(t, err.Error(), "failed to validate vlan")
}

func Test_isOvnSubnet(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		subnet *fabricv1.Subnet
		want   bool
	}{
		{
			name:   "nil subnet returns false",
			subnet: nil,
			want:   false,
		},
		{
			name: "empty provider defaults to OVN",
			subnet: &fabricv1.Subnet{
				Spec: fabricv1.SubnetSpec{Provider: ""},
			},
			want: true,
		},
		{
			name: "explicit OVN provider",
			subnet: &fabricv1.Subnet{
				Spec: fabricv1.SubnetSpec{Provider: util.OvnProvider},
			},
			want: true,
		},
		{
			name: "non-OVN provider",
			subnet: &fabricv1.Subnet{
				Spec: fabricv1.SubnetSpec{Provider: "external.provider"},
			},
			want: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, isOvnSubnet(tc.subnet))
		})
	}
}

func Test_checkSubnetConflict(t *testing.T) {
	t.Parallel()

	existingSubnet := &fabricv1.Subnet{
		ObjectMeta: metav1.ObjectMeta{
			Name: "existing-subnet",
		},
		Spec: fabricv1.SubnetSpec{
			CIDRBlock: "10.0.0.0/24",
			Vpc:       util.DefaultVpc,
		},
	}

	t.Run("CIDR overlap should return error", func(t *testing.T) {
		newSubnet := &fabricv1.Subnet{
			ObjectMeta: metav1.ObjectMeta{
				Name: "new-subnet",
			},
			Spec: fabricv1.SubnetSpec{
				CIDRBlock: "10.0.0.0/16",
				Vpc:       util.DefaultVpc,
			},
		}

		fakeCtrl, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
			Subnets: []*fabricv1.Subnet{existingSubnet, newSubnet},
		})
		require.NoError(t, err)

		err = fakeCtrl.fakeController.checkSubnetConflict(newSubnet)
		require.Error(t, err, "checkSubnetConflict should return error for overlapping CIDRs")
		require.Contains(t, err.Error(), "conflict")
	})

	t.Run("PolicyRoutingTableID conflict should return error", func(t *testing.T) {
		existingWithEgress := &fabricv1.Subnet{
			ObjectMeta: metav1.ObjectMeta{
				Name: "existing-egress",
			},
			Spec: fabricv1.SubnetSpec{
				CIDRBlock:             "10.1.0.0/24",
				Vpc:                   util.DefaultVpc,
				ExternalEgressGateway: "1.2.3.4",
				PolicyRoutingTableID:  100,
			},
		}
		newWithEgress := &fabricv1.Subnet{
			ObjectMeta: metav1.ObjectMeta{
				Name: "new-egress",
			},
			Spec: fabricv1.SubnetSpec{
				CIDRBlock:             "10.2.0.0/24",
				Vpc:                   util.DefaultVpc,
				ExternalEgressGateway: "5.6.7.8",
				PolicyRoutingTableID:  100,
			},
		}

		fakeCtrl, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
			Subnets: []*fabricv1.Subnet{existingWithEgress, newWithEgress},
		})
		require.NoError(t, err)

		err = fakeCtrl.fakeController.checkSubnetConflict(newWithEgress)
		require.Error(t, err, "checkSubnetConflict should return error for conflicting PolicyRoutingTableID")
		require.Contains(t, err.Error(), "conflict")
	})

	t.Run("node address conflict should return error", func(t *testing.T) {
		nodeSubnet := &fabricv1.Subnet{
			ObjectMeta: metav1.ObjectMeta{
				Name: "node-conflict-subnet",
			},
			Spec: fabricv1.SubnetSpec{
				CIDRBlock: "192.168.1.0/24",
				Vpc:       util.DefaultVpc,
			},
		}

		fakeCtrl, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
			Subnets: []*fabricv1.Subnet{nodeSubnet},
			Nodes: []*corev1.Node{{
				ObjectMeta: metav1.ObjectMeta{Name: "test-node"},
				Status: corev1.NodeStatus{
					Addresses: []corev1.NodeAddress{{
						Type:    corev1.NodeInternalIP,
						Address: "192.168.1.10",
					}},
				},
			}},
		})
		require.NoError(t, err)

		err = fakeCtrl.fakeController.checkSubnetConflict(nodeSubnet)
		require.Error(t, err, "checkSubnetConflict should return error for node address conflict")
		require.Contains(t, err.Error(), "conflict")
	})

	t.Run("no conflict should return nil", func(t *testing.T) {
		noConflictSubnet := &fabricv1.Subnet{
			ObjectMeta: metav1.ObjectMeta{
				Name: "no-conflict",
			},
			Spec: fabricv1.SubnetSpec{
				CIDRBlock: "172.16.0.0/24",
				Vpc:       util.DefaultVpc,
			},
		}

		fakeCtrl, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
			Subnets: []*fabricv1.Subnet{existingSubnet, noConflictSubnet},
		})
		require.NoError(t, err)

		err = fakeCtrl.fakeController.checkSubnetConflict(noConflictSubnet)
		require.NoError(t, err)
	})
}

func Test_validateSubnetVlan(t *testing.T) {
	t.Parallel()

	pn := &fabricv1.ProviderNetwork{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pn"},
		Status: fabricv1.ProviderNetworkStatus{
			Vlans: []string{"ready-vlan"},
		},
	}
	conflictVlan := &fabricv1.Vlan{
		ObjectMeta: metav1.ObjectMeta{Name: "conflict-vlan"},
		Spec:       fabricv1.VlanSpec{ID: 100, Provider: "test-pn"},
		Status:     fabricv1.VlanStatus{Conflict: true},
	}
	readyVlan := &fabricv1.Vlan{
		ObjectMeta: metav1.ObjectMeta{Name: "ready-vlan"},
		Spec:       fabricv1.VlanSpec{ID: 200, Provider: "test-pn"},
		Status:     fabricv1.VlanStatus{Conflict: false},
	}
	unprocessedVlan := &fabricv1.Vlan{
		ObjectMeta: metav1.ObjectMeta{Name: "unprocessed-vlan"},
		Spec:       fabricv1.VlanSpec{ID: 300, Provider: "test-pn"},
		Status:     fabricv1.VlanStatus{Conflict: false},
	}
	emptyProviderVlan := &fabricv1.Vlan{
		ObjectMeta: metav1.ObjectMeta{Name: "empty-provider-vlan"},
		Spec:       fabricv1.VlanSpec{ID: 400, Provider: ""},
	}

	fakeCtrl, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Vlans:            []*fabricv1.Vlan{conflictVlan, readyVlan, unprocessedVlan, emptyProviderVlan},
		ProviderNetworks: []*fabricv1.ProviderNetwork{pn},
	})
	require.NoError(t, err)
	ctrl := fakeCtrl.fakeController

	t.Run("conflict vlan is rejected", func(t *testing.T) {
		subnet := &fabricv1.Subnet{
			ObjectMeta: metav1.ObjectMeta{Name: "test-subnet"},
			Spec:       fabricv1.SubnetSpec{Vlan: "conflict-vlan"},
		}
		err := ctrl.validateSubnetVlan(subnet)
		require.Error(t, err)
		require.Contains(t, err.Error(), "conflict")
	})

	t.Run("ready vlan passes validation", func(t *testing.T) {
		subnet := &fabricv1.Subnet{
			ObjectMeta: metav1.ObjectMeta{Name: "test-subnet"},
			Spec:       fabricv1.SubnetSpec{Vlan: "ready-vlan"},
		}
		err := ctrl.validateSubnetVlan(subnet)
		require.NoError(t, err)
	})

	t.Run("unprocessed vlan defers subnet processing", func(t *testing.T) {
		subnet := &fabricv1.Subnet{
			ObjectMeta: metav1.ObjectMeta{Name: "test-subnet"},
			Spec:       fabricv1.SubnetSpec{Vlan: "unprocessed-vlan"},
		}
		err := ctrl.validateSubnetVlan(subnet)
		require.Error(t, err)
		require.ErrorIs(t, err, errVlanNotReady)
	})

	t.Run("empty provider vlan is not ready", func(t *testing.T) {
		subnet := &fabricv1.Subnet{
			ObjectMeta: metav1.ObjectMeta{Name: "test-subnet"},
			Spec:       fabricv1.SubnetSpec{Vlan: "empty-provider-vlan"},
		}
		err := ctrl.validateSubnetVlan(subnet)
		require.Error(t, err)
		require.ErrorIs(t, err, errVlanNotReady)
	})

	t.Run("missing vlan returns error", func(t *testing.T) {
		subnet := &fabricv1.Subnet{
			ObjectMeta: metav1.ObjectMeta{Name: "test-subnet"},
			Spec:       fabricv1.SubnetSpec{Vlan: "nonexistent-vlan"},
		}
		err := ctrl.validateSubnetVlan(subnet)
		require.Error(t, err)
	})

	t.Run("empty vlan passes validation", func(t *testing.T) {
		subnet := &fabricv1.Subnet{
			ObjectMeta: metav1.ObjectMeta{Name: "test-subnet"},
			Spec:       fabricv1.SubnetSpec{Vlan: ""},
		}
		err := ctrl.validateSubnetVlan(subnet)
		require.NoError(t, err)
	})
}

func Test_handleMcastQuerierChange(t *testing.T) {
	t.Parallel()

	subnetName := "test-mcast-subnet"
	lspName := fmt.Sprintf(util.McastQuerierName, subnetName)
	querierIP := "10.16.0.100"
	querierMAC := "00:00:00:ab:cd:ef"

	t.Run("enable multicast snoop successfully", func(t *testing.T) {
		fakeController := newFakeController(t)
		ctrl := fakeController.fakeController
		mockOvnClient := fakeController.mockOvnClient

		subnet := &fabricv1.Subnet{
			ObjectMeta: metav1.ObjectMeta{Name: subnetName},
			Spec:       fabricv1.SubnetSpec{EnableMulticastSnoop: true},
			Status:     fabricv1.SubnetStatus{McastQuerierIP: querierIP, McastQuerierMAC: querierMAC},
		}

		mockOvnClient.EXPECT().CreateLogicalSwitchPort(subnetName, lspName, querierIP, querierMAC, lspName, metav1.NamespaceDefault, false, "", "", false, nil, "").Return(nil)
		mockOvnClient.EXPECT().LogicalSwitchUpdateOtherConfig(subnetName, ovsdb.MutateOperationInsert, gomock.Any()).Return(nil)

		err := ctrl.handleMcastQuerierChange(subnet)
		require.NoError(t, err)
	})

	t.Run("enable multicast snoop create lsp fails", func(t *testing.T) {
		fakeController := newFakeController(t)
		ctrl := fakeController.fakeController
		mockOvnClient := fakeController.mockOvnClient

		subnet := &fabricv1.Subnet{
			ObjectMeta: metav1.ObjectMeta{Name: subnetName},
			Spec:       fabricv1.SubnetSpec{EnableMulticastSnoop: true},
			Status:     fabricv1.SubnetStatus{McastQuerierIP: querierIP, McastQuerierMAC: querierMAC},
		}

		mockOvnClient.EXPECT().CreateLogicalSwitchPort(subnetName, lspName, querierIP, querierMAC, lspName, metav1.NamespaceDefault, false, "", "", false, nil, "").Return(errors.New("create lsp failed"))

		err := ctrl.handleMcastQuerierChange(subnet)
		require.Error(t, err)
		require.Contains(t, err.Error(), "create lsp failed")
	})

	t.Run("enable multicast snoop update other config fails", func(t *testing.T) {
		fakeController := newFakeController(t)
		ctrl := fakeController.fakeController
		mockOvnClient := fakeController.mockOvnClient

		subnet := &fabricv1.Subnet{
			ObjectMeta: metav1.ObjectMeta{Name: subnetName},
			Spec:       fabricv1.SubnetSpec{EnableMulticastSnoop: true},
			Status:     fabricv1.SubnetStatus{McastQuerierIP: querierIP, McastQuerierMAC: querierMAC},
		}

		mockOvnClient.EXPECT().CreateLogicalSwitchPort(subnetName, lspName, querierIP, querierMAC, lspName, metav1.NamespaceDefault, false, "", "", false, nil, "").Return(nil)
		mockOvnClient.EXPECT().LogicalSwitchUpdateOtherConfig(subnetName, ovsdb.MutateOperationInsert, gomock.Any()).Return(errors.New("update config failed"))

		err := ctrl.handleMcastQuerierChange(subnet)
		require.Error(t, err)
		require.Contains(t, err.Error(), "update config failed")
	})

	t.Run("disable multicast snoop successfully", func(t *testing.T) {
		fakeController := newFakeController(t)
		ctrl := fakeController.fakeController
		mockOvnClient := fakeController.mockOvnClient

		subnet := &fabricv1.Subnet{
			ObjectMeta: metav1.ObjectMeta{Name: subnetName},
			Spec:       fabricv1.SubnetSpec{EnableMulticastSnoop: false},
		}

		lss := []ovnnb.LogicalSwitch{{
			Name: subnetName,
			OtherConfig: map[string]string{
				"mcast_snoop":   "true",
				"mcast_querier": "true",
				"mcast_ip4_src": querierIP,
				"mcast_eth_src": querierMAC,
			},
		}}

		mockOvnClient.EXPECT().ListLogicalSwitch(false, gomock.Any()).Return(lss, nil)
		mockOvnClient.EXPECT().LogicalSwitchUpdateOtherConfig(subnetName, ovsdb.MutateOperationDelete, gomock.Any()).Return(nil)
		mockOvnClient.EXPECT().DeleteLogicalSwitchPort(lspName).Return(nil)

		err := ctrl.handleMcastQuerierChange(subnet)
		require.NoError(t, err)
	})

	t.Run("disable multicast snoop list logical switch fails", func(t *testing.T) {
		fakeController := newFakeController(t)
		ctrl := fakeController.fakeController
		mockOvnClient := fakeController.mockOvnClient

		subnet := &fabricv1.Subnet{
			ObjectMeta: metav1.ObjectMeta{Name: subnetName},
			Spec:       fabricv1.SubnetSpec{EnableMulticastSnoop: false},
		}

		mockOvnClient.EXPECT().ListLogicalSwitch(false, gomock.Any()).Return(nil, errors.New("list failed"))

		err := ctrl.handleMcastQuerierChange(subnet)
		require.Error(t, err)
		require.Contains(t, err.Error(), "list failed")
	})

	t.Run("disable multicast snoop logical switch not found skips cleanup", func(t *testing.T) {
		fakeController := newFakeController(t)
		ctrl := fakeController.fakeController
		mockOvnClient := fakeController.mockOvnClient

		subnet := &fabricv1.Subnet{
			ObjectMeta: metav1.ObjectMeta{Name: subnetName},
			Spec:       fabricv1.SubnetSpec{EnableMulticastSnoop: false},
		}

		mockOvnClient.EXPECT().ListLogicalSwitch(false, gomock.Any()).Return([]ovnnb.LogicalSwitch{}, nil)

		err := ctrl.handleMcastQuerierChange(subnet)
		require.NoError(t, err)
	})

	t.Run("disable multicast snoop delete other config fails", func(t *testing.T) {
		fakeController := newFakeController(t)
		ctrl := fakeController.fakeController
		mockOvnClient := fakeController.mockOvnClient

		subnet := &fabricv1.Subnet{
			ObjectMeta: metav1.ObjectMeta{Name: subnetName},
			Spec:       fabricv1.SubnetSpec{EnableMulticastSnoop: false},
		}

		lss := []ovnnb.LogicalSwitch{{
			Name:        subnetName,
			OtherConfig: map[string]string{},
		}}

		mockOvnClient.EXPECT().ListLogicalSwitch(false, gomock.Any()).Return(lss, nil)
		mockOvnClient.EXPECT().LogicalSwitchUpdateOtherConfig(subnetName, ovsdb.MutateOperationDelete, gomock.Any()).Return(errors.New("delete config failed"))

		err := ctrl.handleMcastQuerierChange(subnet)
		require.Error(t, err)
		require.Contains(t, err.Error(), "delete config failed")
	})

	t.Run("disable multicast snoop delete lsp fails", func(t *testing.T) {
		fakeController := newFakeController(t)
		ctrl := fakeController.fakeController
		mockOvnClient := fakeController.mockOvnClient

		subnet := &fabricv1.Subnet{
			ObjectMeta: metav1.ObjectMeta{Name: subnetName},
			Spec:       fabricv1.SubnetSpec{EnableMulticastSnoop: false},
		}

		lss := []ovnnb.LogicalSwitch{{
			Name:        subnetName,
			OtherConfig: map[string]string{},
		}}

		mockOvnClient.EXPECT().ListLogicalSwitch(false, gomock.Any()).Return(lss, nil)
		mockOvnClient.EXPECT().LogicalSwitchUpdateOtherConfig(subnetName, ovsdb.MutateOperationDelete, gomock.Any()).Return(nil)
		mockOvnClient.EXPECT().DeleteLogicalSwitchPort(lspName).Return(errors.New("delete lsp failed"))

		err := ctrl.handleMcastQuerierChange(subnet)
		require.Error(t, err)
		require.Contains(t, err.Error(), "delete lsp failed")
	})
}
