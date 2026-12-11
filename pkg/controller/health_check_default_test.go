package controller

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

// healthCheckSettings walks every transition of the service_health_check
// setting, starting and ending with an omitted one. "" means omitted.
var healthCheckSettings = []string{"", "false", "true", "false", "", "true", ""}

func withHealthCheck(annotations map[string]string, setting string) map[string]string {
	if annotations == nil {
		annotations = map[string]string{}
	}
	if setting == "" {
		delete(annotations, util.ServiceHealthCheck)
	} else {
		annotations[util.ServiceHealthCheck] = setting
	}
	return annotations
}

// requireHealthCheckContract checks the contract that Bedrock relies on: an
// omitted setting and "true" are checked, "false" is not, and the generated
// Service carries exactly the setting of its source, never a stale one.
func requireHealthCheckContract(t *testing.T, step int, setting string, svc *corev1.Service) {
	t.Helper()
	if setting == "" {
		require.NotContains(t, svc.Annotations, util.ServiceHealthCheck, "step %d: an omitted setting must stay omitted", step)
	} else {
		require.Equal(t, setting, svc.Annotations[util.ServiceHealthCheck], "step %d", step)
	}
	require.Equal(t, setting == "false", serviceHealthChecksDisabled(svc), "step %d: setting %q", step, setting)
}

func TestHealthCheckSettingContractOnEveryPath(t *testing.T) {
	t.Run("SwitchLBRule", func(t *testing.T) {
		slr := &fabricv1.SwitchLBRule{
			ObjectMeta: metav1.ObjectMeta{Name: "slr1"},
			Spec:       fabricv1.SwitchLBRuleSpec{Vip: "100.69.0.10", Namespace: "default"},
		}
		var svc *corev1.Service
		for step, setting := range healthCheckSettings {
			slr.Annotations = withHealthCheck(slr.Annotations, setting)
			svc = generateHeadlessService(slr, svc)
			requireHealthCheckContract(t, step, setting, svc)
		}
	})

	t.Run("RouterLBRule", func(t *testing.T) {
		rlr := &fabricv1.RouterLBRule{ObjectMeta: metav1.ObjectMeta{Name: "rlr1"}}
		var svc *corev1.Service
		for step, setting := range healthCheckSettings {
			rlr.Annotations = withHealthCheck(rlr.Annotations, setting)
			svc = generateRlrHeadlessService(rlr, svc, generateRlrSvcName(rlr.Name), "default", "192.0.2.9")
			requireHealthCheckContract(t, step, setting, svc)
		}
	})

	t.Run("LoadBalancer with a VIP frontend", func(t *testing.T) {
		lb := makeUnifiedLB("lb-vip-contract", fabricv1.LoadBalancerFrontend{Vip: "100.69.0.10"})
		fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{LoadBalancers: []*fabricv1.LoadBalancer{lb}})
		require.NoError(t, err)
		ctrl := fc.fakeController
		parents := ctrl.config.FabricClient.FabricV1().LoadBalancers()
		children := ctrl.config.FabricClient.FabricV1().SwitchLBRules()

		var svc *corev1.Service
		for step, setting := range healthCheckSettings {
			parent, err := parents.Get(context.Background(), lb.Name, metav1.GetOptions{})
			require.NoError(t, err)
			parent.Annotations = withHealthCheck(parent.Annotations, setting)
			_, err = parents.Update(context.Background(), parent, metav1.UpdateOptions{})
			require.NoError(t, err)
			require.NoError(t, ctrl.handleAddOrUpdateLoadBalancer(lb.Name))

			child, err := children.Get(context.Background(), lbChildName(lb.Name), metav1.GetOptions{})
			require.NoError(t, err)
			svc = generateHeadlessService(child, svc)
			requireHealthCheckContract(t, step, setting, svc)
		}
	})

	t.Run("LoadBalancer with an EIP frontend", func(t *testing.T) {
		lb := makeUnifiedLB("lb-eip-contract", fabricv1.LoadBalancerFrontend{OvnEip: "eip1"})
		fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
			LoadBalancers: []*fabricv1.LoadBalancer{lb},
			OvnEips:       []*fabricv1.OvnEip{makeUnifiedLBEip("eip1", "192.0.2.9", util.OvnEipTypeNAT, "pubnet")},
		})
		require.NoError(t, err)
		ctrl := fc.fakeController
		parents := ctrl.config.FabricClient.FabricV1().LoadBalancers()
		children := ctrl.config.FabricClient.FabricV1().RouterLBRules()

		var svc *corev1.Service
		for step, setting := range healthCheckSettings {
			parent, err := parents.Get(context.Background(), lb.Name, metav1.GetOptions{})
			require.NoError(t, err)
			parent.Annotations = withHealthCheck(parent.Annotations, setting)
			_, err = parents.Update(context.Background(), parent, metav1.UpdateOptions{})
			require.NoError(t, err)
			require.NoError(t, ctrl.handleAddOrUpdateLoadBalancer(lb.Name))

			child, err := children.Get(context.Background(), lbChildName(lb.Name), metav1.GetOptions{})
			require.NoError(t, err)
			svc = generateRlrHeadlessService(child, svc, generateRlrSvcName(child.Name), "default", "192.0.2.9")
			requireHealthCheckContract(t, step, setting, svc)
		}
	})

	t.Run("Service annotation set directly", func(t *testing.T) {
		svc := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "svc1", Namespace: "default"}}
		for step, setting := range healthCheckSettings {
			svc.Annotations = withHealthCheck(svc.Annotations, setting)
			requireHealthCheckContract(t, step, setting, svc)
		}
	})
}
