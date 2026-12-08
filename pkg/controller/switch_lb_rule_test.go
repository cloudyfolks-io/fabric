package controller

import (
	"context"
	"reflect"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/ovs"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

func Test_getIPFamilies(t *testing.T) {
	tests := []struct {
		name                 string
		vip                  string
		expectedFamilies     []corev1.IPFamily
		expectedFamilyPolicy corev1.IPFamilyPolicy
	}{
		{
			name:                 "IPv4 VIP",
			vip:                  "10.0.0.0",
			expectedFamilies:     []corev1.IPFamily{corev1.IPv4Protocol},
			expectedFamilyPolicy: corev1.IPFamilyPolicySingleStack,
		},
		{
			name:                 "IPv6 VIP",
			vip:                  "fd00::1",
			expectedFamilies:     []corev1.IPFamily{corev1.IPv6Protocol},
			expectedFamilyPolicy: corev1.IPFamilyPolicySingleStack,
		},
		{
			name:                 "IPv6/v4 VIP",
			vip:                  "fd00::1,10.0.0.0",
			expectedFamilies:     []corev1.IPFamily{corev1.IPv4Protocol, corev1.IPv6Protocol},
			expectedFamilyPolicy: corev1.IPFamilyPolicyPreferDualStack,
		},
		{
			name:                 "IPv4/v6 VIP",
			vip:                  "10.0.0.0,fd00::1",
			expectedFamilies:     []corev1.IPFamily{corev1.IPv4Protocol, corev1.IPv6Protocol},
			expectedFamilyPolicy: corev1.IPFamilyPolicyPreferDualStack,
		},
		{
			name:                 "Many v4 VIP",
			vip:                  "10.0.0.0,10.0.0.1,10.0.0.2",
			expectedFamilies:     []corev1.IPFamily{corev1.IPv4Protocol},
			expectedFamilyPolicy: corev1.IPFamilyPolicySingleStack,
		},
		{
			name:                 "Many v6 VIP",
			vip:                  "fd00::1,fd00::2,fd00::3",
			expectedFamilies:     []corev1.IPFamily{corev1.IPv6Protocol},
			expectedFamilyPolicy: corev1.IPFamilyPolicySingleStack,
		},
		{
			name:                 "Many v6/v4 VIP",
			vip:                  "fd00::1,fd00::2,fd00::3,10.0.0.0,10.0.0.1,10.0.0.2",
			expectedFamilies:     []corev1.IPFamily{corev1.IPv4Protocol, corev1.IPv6Protocol},
			expectedFamilyPolicy: corev1.IPFamilyPolicyPreferDualStack,
		},
		{
			name:                 "Invalid",
			vip:                  "invalid",
			expectedFamilies:     []corev1.IPFamily{},
			expectedFamilyPolicy: corev1.IPFamilyPolicySingleStack,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			families, policy := getIPFamilies(tt.vip)

			if !reflect.DeepEqual(families, tt.expectedFamilies) {
				t.Errorf("Expected families %v, but got %v", tt.expectedFamilies, families)
			}

			if policy != tt.expectedFamilyPolicy {
				t.Errorf("Expected familyPolicy %s, but got %s", tt.expectedFamilyPolicy, policy)
			}
		})
	}
}

func Test_setUserDefinedNetwork(t *testing.T) {
	tests := []struct {
		name    string
		service *corev1.Service
		slr     *fabricv1.SwitchLBRule
		result  *corev1.Service
	}{
		{
			name:    "Propagate VPC",
			service: &corev1.Service{},
			slr: &fabricv1.SwitchLBRule{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						util.LogicalRouterAnnotation: "test",
					},
				},
			},
			result: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						util.LogicalRouterAnnotation: "test",
					},
				},
			},
		},
		{
			name:    "Propagate Subnet",
			service: &corev1.Service{},
			slr: &fabricv1.SwitchLBRule{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						util.LogicalSwitchAnnotation: "test",
					},
				},
			},
			result: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						util.LogicalSwitchAnnotation: "test",
					},
				},
			},
		},
		{
			name:    "Propagate VPC/Subnet",
			service: &corev1.Service{},
			slr: &fabricv1.SwitchLBRule{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						util.LogicalRouterAnnotation: "test1",
						util.LogicalSwitchAnnotation: "test2",
					},
				},
			},
			result: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						util.LogicalRouterAnnotation: "test1",
						util.LogicalSwitchAnnotation: "test2",
					},
				},
			},
		},
		{
			name:    "Propagate nothing",
			service: &corev1.Service{},
			slr:     &fabricv1.SwitchLBRule{},
			result:  &corev1.Service{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setUserDefinedNetwork(tt.service, tt.slr)

			if !reflect.DeepEqual(*tt.service, *tt.result) {
				t.Errorf("Expected service %v, but got %v", *tt.service, *tt.result)
			}
		})
	}
}

func setupHandleDelSLRTest(t *testing.T, vpcName, subnetName, slrName, namespace, tcpLBName string) *fakeController {
	t.Helper()
	fc := newFakeController(t)
	ctrl := fc.fakeController

	vpc := &fabricv1.Vpc{
		ObjectMeta: metav1.ObjectMeta{Name: vpcName},
		Status: fabricv1.VpcStatus{
			TCPLoadBalancer: tcpLBName,
		},
	}
	_, err := ctrl.config.FabricClient.FabricV1().Vpcs().Create(context.Background(), vpc, metav1.CreateOptions{})
	require.NoError(t, err)
	require.NoError(t, fc.fakeInformers.vpcInformer.Informer().GetStore().Add(vpc))

	svcName := generateSvcName(slrName)
	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      svcName,
			Namespace: namespace,
			UID:       "slr-service-uid",
			OwnerReferences: []metav1.OwnerReference{
				generatedFrontendOwner(&fabricv1.SwitchLBRule{ObjectMeta: metav1.ObjectMeta{Name: slrName}}, "SwitchLBRule"),
			},
			Annotations: map[string]string{
				util.LogicalSwitchAnnotation: subnetName,
				util.VpcAnnotation:           vpcName,
			},
		},
	}
	_, err = ctrl.config.KubeClient.CoreV1().Services(namespace).Create(context.Background(), svc, metav1.CreateOptions{})
	require.NoError(t, err)
	require.NoError(t, fc.fakeInformers.serviceInformer.Informer().GetStore().Add(svc))

	vip := &fabricv1.Vip{
		ObjectMeta: metav1.ObjectMeta{Name: subnetName},
		Spec:       fabricv1.VipSpec{Subnet: subnetName},
	}
	_, err = ctrl.config.FabricClient.FabricV1().Vips().Create(context.Background(), vip, metav1.CreateOptions{})
	require.NoError(t, err)

	return fc
}

func Test_handleDelSwitchLBRule(t *testing.T) {
	t.Parallel()

	const (
		vpcName    = "test-vpc"
		subnetName = "test-subnet"
		slrName    = "test-slr"
		namespace  = "default"
		vip1       = "10.0.0.1:8080"
		vip2       = "10.0.0.2:8082"
		tcpLBName  = "vpc-test-tcp-load"
		owner      = "default/slr-test-slr"
		ownerUID   = "slr-service-uid"
	)
	requireProbeVIP := func(t *testing.T, fc *fakeController) {
		t.Helper()
		_, err := fc.fakeController.config.FabricClient.FabricV1().Vips().Get(context.Background(), subnetName, metav1.GetOptions{})
		require.NoError(t, err, "cleanup must leave an unowned probe VIP alone")
	}
	dropService := func(t *testing.T, fc *fakeController) {
		t.Helper()
		svcName := generateSvcName(slrName)
		svc, err := fc.fakeController.config.KubeClient.CoreV1().Services(namespace).Get(context.Background(), svcName, metav1.GetOptions{})
		require.NoError(t, err)
		require.NoError(t, fc.fakeInformers.serviceInformer.Informer().GetStore().Delete(svc))
		require.NoError(t, fc.fakeController.config.KubeClient.CoreV1().Services(namespace).Delete(context.Background(), svcName, metav1.DeleteOptions{}))
	}

	// The mock rejects every call that is not expected below: listing or
	// deleting health checks by address and port would fail these tests.
	t.Run("only the record of the generated Service is released on the VPC rows", func(t *testing.T) {
		fc := setupHandleDelSLRTest(t, vpcName, subnetName, slrName, namespace, tcpLBName)
		fc.mockOvnClient.EXPECT().LoadBalancerReleaseVip(tcpLBName, vip1, owner, ownerUID).Return(true, nil)
		fc.mockOvnClient.EXPECT().LoadBalancerReleaseVip(tcpLBName, vip2, owner, ownerUID).Return(false, nil)

		info := &SwitchLBRuleInfo{Name: slrName, Namespace: namespace, Vips: []string{vip1, vip2}}
		require.NoError(t, fc.fakeController.handleDelSwitchLBRule(info))
		requireProbeVIP(t, fc)
	})

	t.Run("without the generated Service nothing in OVN is touched", func(t *testing.T) {
		fc := setupHandleDelSLRTest(t, vpcName, subnetName, slrName, namespace, tcpLBName)
		dropService(t, fc)

		info := &SwitchLBRuleInfo{Name: slrName, Namespace: namespace, Subnet: subnetName, VPC: vpcName, Vips: []string{vip1}}
		require.NoError(t, fc.fakeController.handleDelSwitchLBRule(info))
		requireProbeVIP(t, fc)
	})

	t.Run("without a VPC only rows that record the Service are released", func(t *testing.T) {
		fc := setupHandleDelSLRTest(t, vpcName, subnetName, slrName, namespace, tcpLBName)
		services := fc.fakeController.config.KubeClient.CoreV1().Services(namespace)
		svc, err := services.Get(context.Background(), generateSvcName(slrName), metav1.GetOptions{})
		require.NoError(t, err)
		delete(svc.Annotations, util.VpcAnnotation)
		_, err = services.Update(context.Background(), svc, metav1.UpdateOptions{})
		require.NoError(t, err)

		record := ovs.LoadBalancerVipOwnerKeyPrefix + vip1 + "/"
		rows := []ovnnb.LoadBalancer{
			{Name: "recorded", Vips: map[string]string{vip1: "10.1.0.1:80"}, ExternalIDs: map[string]string{record + owner: ownerUID + "||10.1.0.1:80"}},
			{Name: "same-socket-unrecorded", Vips: map[string]string{vip1: "10.2.0.1:80"}},
			{Name: "same-socket-other-user", Vips: map[string]string{vip1: "10.3.0.1:80"}, ExternalIDs: map[string]string{record + "other/slr-x": "other-uid||10.3.0.1:80"}},
			{Name: "same-name-other-uid", Vips: map[string]string{vip1: "10.4.0.1:80"}, ExternalIDs: map[string]string{record + owner: "previous-uid||10.4.0.1:80"}},
		}
		fc.mockOvnClient.EXPECT().ListLoadBalancers(gomock.Any()).DoAndReturn(
			func(filter func(lb *ovnnb.LoadBalancer) bool) ([]ovnnb.LoadBalancer, error) {
				var matched []ovnnb.LoadBalancer
				for i := range rows {
					if filter(&rows[i]) {
						matched = append(matched, rows[i])
					}
				}
				return matched, nil
			},
		)
		fc.mockOvnClient.EXPECT().LoadBalancerReleaseVip("recorded", vip1, owner, ownerUID).Return(true, nil)

		info := &SwitchLBRuleInfo{Name: slrName, Namespace: namespace, Vips: []string{vip1}}
		require.NoError(t, fc.fakeController.handleDelSwitchLBRule(info))
		requireProbeVIP(t, fc)
	})
}
