package controller

import (
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/cache"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	fabriclister "github.com/cloudyfolks-io/fabric/pkg/client/listers/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

// The annotations of a pod of a class: eth0 on a management Subnet of the platform with
// routes to the platform, net1 on the Subnet of the project.
const (
	eth0Prefix = "fabric.cloudyfolks.io/"
	net1Prefix = "vpc.kube-system.fabric.cloudyfolks.io/"

	net1Provider = "vpc.kube-system.fabric"
)

func classPodAnnotations() map[string]string {
	return map[string]string{
		"k8s.v1.cni.cncf.io/networks":  "kube-system/vpc",
		eth0Prefix + "logical_switch":  "bedrock-system/tenant-workload",
		eth0Prefix + "security_groups": "bedrock-system/tenant-workload",
		eth0Prefix + "port_security":   "true",
		eth0Prefix + "default_route":   "false",
		eth0Prefix + "routes":          `[{"dst":"10.96.0.0/12","gw":"100.72.0.1"},{"dst":"10.16.0.0/16","gw":"100.72.0.1"}]`,
		net1Prefix + "logical_switch":  "a/default",
		net1Prefix + "security_groups": "a/default",
		net1Prefix + "port_security":   "true",
		net1Prefix + "default_route":   "true",
	}
}

type classPodFixture struct {
	*admissionFixture
	management, own *fabricv1.Subnet
}

func newClassPodFixture(t *testing.T) *classPodFixture {
	t.Helper()
	f := &classPodFixture{admissionFixture: newAdmissionFixture(t)}
	c := f.fakeController.fakeController
	config := netapi.DefaultConfig()
	config.PlatformNamespaces = []string{"bedrock-system", "kube-system"}

	f.management = subnetRecord("bedrock-system.tenant-workload.hash", ownerLabels("Subnet", "bedrock-system", "tenant-workload"))
	f.management.Spec.Gateway = "100.72.0.1,fd00:72::1"
	f.own = subnetRecord("a.default.hash", ownerLabels("Subnet", "a", "default"))

	sgs := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	var objects []*netv1.SecurityGroup
	for _, ref := range [][2]string{{"bedrock-system", "tenant-workload"}, {"kube-system", "g"}, {"a", "default"}} {
		namespace, name := ref[0], ref[1]
		require.NoError(t, sgs.Add(&fabricv1.SecurityGroup{ObjectMeta: metav1.ObjectMeta{
			Name: netv1.SecurityGroupRecordName(namespace, name), Labels: ownerLabels("SecurityGroup", namespace, name),
		}}))
		objects = append(objects, &netv1.SecurityGroup{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}})
	}
	c.sgsLister = fabriclister.NewSecurityGroupLister(sgs)

	scheme, err := netapi.NewScheme()
	require.NoError(t, err)
	builder := ctrlfake.NewClientBuilder().WithScheme(scheme).WithObjects(
		&netv1.Network{ObjectMeta: metav1.ObjectMeta{Namespace: "a", Name: "default"}},
		&netv1.Subnet{
			ObjectMeta: metav1.ObjectMeta{Namespace: "bedrock-system", Name: "tenant-workload"},
			Spec:       netv1.SubnetSpec{AllowedNamespaces: netv1.AllowedNamespaces{From: netv1.NamespacesFromAll}},
		},
		&netv1.Subnet{ObjectMeta: metav1.ObjectMeta{Namespace: "a", Name: "default"}},
	)
	for _, group := range objects {
		builder.WithObjects(group)
	}
	c.publicAPI = publicAPI{reader: builder.Build(), config: func() netapi.Config { return config }}
	return f
}

func (f *classPodFixture) admitInterface(record *fabricv1.Subnet, provider string, annotations map[string]string) (map[string]any, error) {
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "a", Name: "p", Annotations: annotations}}
	podNet := &fabricNet{ProviderName: provider, Subnet: record, Type: providerTypeOriginal}
	return f.fakeController.fakeController.admitPodNet(pod, podNet)
}

func TestAdmitClassPod(t *testing.T) {
	f := newClassPodFixture(t)

	patch, err := f.admitInterface(f.management, util.OvnProvider, classPodAnnotations())
	require.NoError(t, err)
	require.Equal(t, "true", patch[eth0Prefix+"port_security"])
	_, err = f.admitInterface(f.own, net1Provider, classPodAnnotations())
	require.NoError(t, err)

	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "a", Name: "p", Annotations: classPodAnnotations()}}
	groups, err := f.fakeController.fakeController.securityGroupRecords(pod, util.OvnProvider, f.management)
	require.NoError(t, err)
	require.Equal(t, netv1.SecurityGroupRecordName("bedrock-system", "tenant-workload"), groups)
}

func TestAdmitClassPodRefusals(t *testing.T) {
	platformRecord := netv1.SecurityGroupRecordName("bedrock-system", "tenant-workload")
	for _, tc := range []struct {
		name, key, value string
		own              bool
		reason           string
	}{
		{name: "platform group on its own Subnet", own: true, key: net1Prefix + "security_groups", value: "bedrock-system/tenant-workload", reason: netv1.ReasonNotPermitted},
		{name: "platform group record on its own Subnet", own: true, key: net1Prefix + "security_groups", value: platformRecord, reason: netv1.ReasonNotPermitted},
		{name: "group of another platform namespace", key: eth0Prefix + "security_groups", value: "kube-system/g", reason: netv1.ReasonNotPermitted},
		{name: "platform group by record", key: eth0Prefix + "security_groups", value: platformRecord},
		{name: "IPv6 gateway", key: eth0Prefix + "routes", value: `[{"dst":"fd00::/8","gw":"fd00:72:0:0::1"}]`},
		{name: "no routes", key: eth0Prefix + "routes", value: `[]`},
		{name: "another gateway", key: eth0Prefix + "routes", value: `[{"dst":"10.96.0.0/12","gw":"100.72.0.1"},{"dst":"10.16.0.0/16","gw":"100.72.0.9"}]`, reason: netv1.ReasonNotPermitted},
		{name: "no gateway", key: eth0Prefix + "routes", value: `[{"dst":"10.96.0.0/12"}]`, reason: netv1.ReasonNotPermitted},
		{name: "not a list", key: eth0Prefix + "routes", value: `{"gw":"100.72.0.1"}`, reason: netv1.ReasonNotPermitted},
		{name: "routes on its own Subnet", own: true, key: net1Prefix + "routes", value: `[{"dst":"10.96.0.0/12","gw":"100.72.0.1"}]`, reason: netv1.ReasonNotPermitted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newClassPodFixture(t)
			annotations := classPodAnnotations()
			annotations[tc.key] = tc.value
			record, provider := f.management, util.OvnProvider
			if tc.own {
				record, provider = f.own, net1Provider
			}
			_, err := f.admitInterface(record, provider, annotations)
			if tc.reason != "" {
				requireRefusal(t, err, tc.reason)
				return
			}
			require.NoError(t, err)
		})
	}
}
