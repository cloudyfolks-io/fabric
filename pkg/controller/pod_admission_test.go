package controller

import (
	"context"
	"maps"
	"testing"

	"github.com/puzpuzpuz/xsync/v4"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	fabriclister "github.com/cloudyfolks-io/fabric/pkg/client/listers/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/feature/nic"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

func ownerLabels(kind, namespace, name string) map[string]string {
	return map[string]string{
		netv1.LabelOwnerKind:      kind,
		netv1.LabelOwnerNamespace: namespace,
		netv1.LabelOwnerName:      name,
		netv1.LabelOwnerUID:       name + "-uid",
	}
}

func subnetRecord(name string, labels map[string]string) *fabricv1.Subnet {
	return &fabricv1.Subnet{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels},
		Spec:       fabricv1.SubnetSpec{Vpc: "router-a", CIDRBlock: "10.1.0.0/24", Gateway: "10.1.0.1", Protocol: fabricv1.ProtocolIPv4, Provider: util.OvnProvider},
	}
}

func ipPool(name, subnet string, labels map[string]string) *fabricv1.IPPool {
	return &fabricv1.IPPool{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels}, Spec: fabricv1.IPPoolSpec{Subnet: subnet}}
}

func podVip(name, namespace, subnet string) *fabricv1.Vip {
	return &fabricv1.Vip{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec:       fabricv1.VipSpec{Namespace: namespace, Subnet: subnet},
		Status:     fabricv1.VipStatus{V4ip: "10.2.0.50", Mac: "00:00:00:bb:bb:bb"},
	}
}

type admissionFixture struct {
	*fakeController
	// record is the Subnet record of the public Subnet a/s.
	record *fabricv1.Subnet
	input  nic.Input
}

// newAdmissionFixture has the tenants a and b, each with a Network, the platform
// namespace kube-system and the namespace plain without a Network.
func newAdmissionFixture(t *testing.T) *admissionFixture {
	t.Helper()

	record := subnetRecord("a.s.hash", ownerLabels("Subnet", "a", "s"))
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Subnets: []*fabricv1.Subnet{record},
		IPPools: []*fabricv1.IPPool{
			ipPool("mine", "a.s.hash", ownerLabels("IPPool", "a", "mine")),
			ipPool("mine-elsewhere", "join", ownerLabels("IPPool", "a", "mine-elsewhere")),
			ipPool("theirs", "b.s.hash", ownerLabels("IPPool", "b", "theirs")),
			ipPool("legacy-elsewhere", "join", nil),
		},
	})
	require.NoError(t, err)

	vips := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	for _, vip := range []*fabricv1.Vip{
		podVip("my-vip", "a", "a.s.hash"),
		podVip("my-vip-elsewhere", "a", "join"),
		podVip("their-vip", "b", "b.s.hash"),
		podVip("platform-vip", "", "a.s.hash"),
	} {
		require.NoError(t, vips.Add(vip))
		_, err = fc.fakeController.config.FabricClient.FabricV1().Vips().Create(t.Context(), vip, metav1.CreateOptions{})
		require.NoError(t, err)
	}
	fc.fakeController.virtualIpsLister = fabriclister.NewVipLister(vips)

	sgs := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	for name, labels := range map[string]map[string]string{
		netv1.SecurityGroupRecordName("a", "web"):         ownerLabels("SecurityGroup", "a", "web"),
		netv1.SecurityGroupRecordName("b", "web"):         ownerLabels("SecurityGroup", "b", "web"),
		netv1.SecurityGroupRecordName("kube-system", "g"): ownerLabels("SecurityGroup", "kube-system", "g"),
		"legacy": nil,
	} {
		require.NoError(t, sgs.Add(&fabricv1.SecurityGroup{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels}}))
	}
	fc.fakeController.sgsLister = fabriclister.NewSecurityGroupLister(sgs)

	scheme, err := netapi.NewScheme()
	require.NoError(t, err)
	reader := ctrlfake.NewClientBuilder().WithScheme(scheme).WithObjects(
		&netv1.Network{ObjectMeta: metav1.ObjectMeta{Namespace: "a", Name: "n"}},
		&netv1.Network{ObjectMeta: metav1.ObjectMeta{Namespace: "b", Name: "n"}},
		&netv1.Subnet{ObjectMeta: metav1.ObjectMeta{Namespace: "a", Name: "s"}, Status: netv1.SubnetStatus{OVNName: record.Name}},
		&netv1.Subnet{ObjectMeta: metav1.ObjectMeta{Namespace: "a", Name: "new"}},
		&netv1.SecurityGroup{ObjectMeta: metav1.ObjectMeta{Namespace: "a", Name: "web"}},
		&netv1.SecurityGroup{ObjectMeta: metav1.ObjectMeta{Namespace: "a", Name: "pending"}},
		&netv1.SecurityGroup{ObjectMeta: metav1.ObjectMeta{Namespace: "b", Name: "web"}},
		&netv1.SecurityGroup{ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: "g"}},
	).Build()
	fc.fakeController.publicAPI = publicAPI{reader: reader, config: netapi.DefaultConfig}

	f := &admissionFixture{fakeController: fc, record: record}
	original := checkNIC
	t.Cleanup(func() { checkNIC = original })
	checkNIC = func(in nic.Input) (nic.Result, *netapi.Refusal) {
		f.input = in
		return nic.Result{Effective: in.Requested}, nil
	}
	return f
}

func (f *admissionFixture) subnet(t *testing.T, change func(*netv1.Subnet)) {
	t.Helper()
	reader := f.fakeController.fakeController.publicAPI.reader
	s := &netv1.Subnet{}
	require.NoError(t, reader.Get(t.Context(), types.NamespacedName{Namespace: "a", Name: "s"}, s))
	change(s)
	require.NoError(t, reader.Update(t.Context(), s))
}

func (f *admissionFixture) admit(namespace string, record *fabricv1.Subnet, annotations map[string]string) (map[string]any, error) {
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "p", Annotations: annotations}}
	c := f.fakeController.fakeController
	podNet := &fabricNet{ProviderName: util.OvnProvider, Subnet: record, Type: providerTypeOriginal}
	if err := c.checkPodRequest(pod, podNet); err != nil {
		return nil, err
	}
	return c.admitPodNet(pod, podNet)
}

func requireRefusal(t *testing.T, err error, reason string) {
	t.Helper()
	var refusal *netapi.Refusal
	require.ErrorAs(t, err, &refusal)
	require.Equal(t, reason, refusal.Reason, refusal.Message)
}

func TestPodReferences(t *testing.T) {
	f := newAdmissionFixture(t)
	c := f.fakeController.fakeController
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "a", Name: "p"}}

	name, err := c.subnetRecordName(pod, "a/s")
	require.NoError(t, err)
	require.Equal(t, "a.s.hash", name)
	name, err = c.subnetRecordName(pod, "a/new")
	require.NoError(t, err)
	require.Equal(t, netv1.RecordName("a", "new"), name)
	name, err = c.subnetRecordName(pod, "a/missing")
	require.Error(t, err)
	require.Equal(t, "a/missing", name)
}

func TestPodSecurityGroups(t *testing.T) {
	webA, webB := netv1.SecurityGroupRecordName("a", "web"), netv1.SecurityGroupRecordName("b", "web")
	platform := netv1.SecurityGroupRecordName("kube-system", "g")
	for _, tc := range []struct {
		name, namespace, groups, want, reason string
	}{
		{name: "own by reference", namespace: "a", groups: "a/web", want: webA},
		{name: "own by record", namespace: "a", groups: webA + ", legacy", want: webA + ",legacy"},
		{name: "foreign by reference", namespace: "a", groups: "b/web", reason: netv1.ReasonNotPermitted},
		{name: "foreign by record", namespace: "a", groups: webB, reason: netv1.ReasonNotPermitted},
		{name: "platform group from a tenant", namespace: "a", groups: "kube-system/g", reason: netv1.ReasonNotPermitted},
		{name: "platform by platform", namespace: "kube-system", groups: "kube-system/g", want: platform},
		{name: "tenant group from the platform", namespace: "kube-system", groups: "a/web", reason: netv1.ReasonNotPermitted},
		{name: "group without a record", namespace: "a", groups: "a/pending", reason: netv1.ReasonRefNotFound},
		{name: "unknown name of a tenant", namespace: "a", groups: "later", reason: netv1.ReasonRefNotFound},
		{name: "unknown name without a Network", namespace: "plain", groups: "later", want: "later"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAdmissionFixture(t)
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
				Namespace: tc.namespace, Name: "p",
				Annotations: map[string]string{"fabric.cloudyfolks.io/security_groups": tc.groups},
			}}
			groups, err := f.fakeController.fakeController.securityGroupRecords(pod, util.OvnProvider)
			if tc.reason != "" {
				requireRefusal(t, err, tc.reason)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, groups)
		})
	}
}

func TestAdmitPodNet(t *testing.T) {
	webB := netv1.SecurityGroupRecordName("b", "web")
	for _, tc := range []struct {
		name, namespace string
		annotations     map[string]string
		reason          string
	}{
		{name: "own namespace", namespace: "a"},
		{name: "other namespace", namespace: "b", reason: netv1.ReasonNotPermitted},
		{name: "platform namespace", namespace: "kube-system", annotations: map[string]string{
			"fabric.cloudyfolks.io/port_security":  "false",
			"fabric.cloudyfolks.io/routes":         `[{"dst":"0.0.0.0/0"}]`,
			"fabric.cloudyfolks.io/logical_router": "other",
			"fabric.cloudyfolks.io/vlan_id":        "5",
		}},
		{name: "port security on", namespace: "a", annotations: map[string]string{"fabric.cloudyfolks.io/port_security": "true"}},
		{name: "port security off", namespace: "a", annotations: map[string]string{"fabric.cloudyfolks.io/port_security": "false"}, reason: netv1.ReasonNotPermitted},
		{name: "routes", namespace: "a", annotations: map[string]string{"fabric.cloudyfolks.io/routes": `[{"dst":"0.0.0.0/0"}]`}, reason: netv1.ReasonNotPermitted},
		{name: "own router", namespace: "a", annotations: map[string]string{"fabric.cloudyfolks.io/logical_router": "router-a"}},
		{name: "other router", namespace: "a", annotations: map[string]string{"fabric.cloudyfolks.io/logical_router": "router-b"}, reason: netv1.ReasonNotPermitted},
		{name: "port vips", namespace: "a", annotations: map[string]string{"fabric.cloudyfolks.io/port_vips": "10.1.0.1"}, reason: netv1.ReasonNotPermitted},
		{name: "layer2 forward", namespace: "a", annotations: map[string]string{"fabric.cloudyfolks.io/layer2_forward": "true"}, reason: netv1.ReasonNotPermitted},
		{name: "no layer2 forward", namespace: "a", annotations: map[string]string{"fabric.cloudyfolks.io/layer2_forward": "false"}},
		{name: "vlan", namespace: "a", annotations: map[string]string{"fabric.cloudyfolks.io/vlan_id": "5"}, reason: netv1.ReasonNotPermitted},
		{name: "provider network", namespace: "a", annotations: map[string]string{"fabric.cloudyfolks.io/provider_network": "ext"}, reason: netv1.ReasonNotPermitted},
		{name: "own pool", namespace: "a", annotations: map[string]string{"fabric.cloudyfolks.io/ip_pool": "mine"}},
		{name: "addresses as pool", namespace: "a", annotations: map[string]string{"fabric.cloudyfolks.io/ip_pool": "10.1.0.5,10.1.0.6"}},
		{name: "pool of another namespace", namespace: "a", annotations: map[string]string{"fabric.cloudyfolks.io/ip_pool": "theirs"}, reason: netv1.ReasonNotPermitted},
		{name: "pool of another namespace with a space behind", namespace: "a", annotations: map[string]string{"fabric.cloudyfolks.io/ip_pool": "theirs "}, reason: netv1.ReasonNotPermitted},
		{name: "pool of another namespace with a space before", namespace: "a", annotations: map[string]string{"fabric.cloudyfolks.io/ip_pool": "\ttheirs"}, reason: netv1.ReasonNotPermitted},
		{name: "own pool on another subnet", namespace: "a", annotations: map[string]string{"fabric.cloudyfolks.io/ip_pool": "mine-elsewhere"}, reason: netv1.ReasonNotPermitted},
		{name: "unowned pool on another subnet", namespace: "a", annotations: map[string]string{"fabric.cloudyfolks.io/ip_pool": "legacy-elsewhere"}, reason: netv1.ReasonNotPermitted},
		{name: "own VIP", namespace: "a", annotations: map[string]string{"fabric.cloudyfolks.io/vip": "my-vip"}},
		{name: "own VIP on another subnet", namespace: "a", annotations: map[string]string{"fabric.cloudyfolks.io/vip": "my-vip-elsewhere"}, reason: netv1.ReasonNotPermitted},
		{name: "VIP of another namespace", namespace: "a", annotations: map[string]string{"fabric.cloudyfolks.io/vip": "their-vip"}, reason: netv1.ReasonNotPermitted},
		{name: "VIP without a namespace", namespace: "a", annotations: map[string]string{"fabric.cloudyfolks.io/vip": "platform-vip"}, reason: netv1.ReasonNotPermitted},
		{name: "foreign group", namespace: "a", annotations: map[string]string{"fabric.cloudyfolks.io/security_groups": webB}, reason: netv1.ReasonNotPermitted},
		{name: "rate that is no number", namespace: "a", annotations: map[string]string{"fabric.cloudyfolks.io/ingress_rate": "1.5"}, reason: netv1.ReasonInvalid},
		{name: "negative rate", namespace: "a", annotations: map[string]string{"fabric.cloudyfolks.io/egress_rate": "-1"}, reason: netv1.ReasonInvalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAdmissionFixture(t)
			_, err := f.admit(tc.namespace, f.record, tc.annotations)
			if tc.reason != "" {
				requireRefusal(t, err, tc.reason)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestAdmitPodNetAllowedNamespaces(t *testing.T) {
	f := newAdmissionFixture(t)
	f.subnet(t, func(s *netv1.Subnet) { s.Spec.AllowedNamespaces.From = netv1.NamespacesFromAll })
	_, err := f.admit("b", f.record, nil)
	require.NoError(t, err)
}

func TestAdmitPodNetMAC(t *testing.T) {
	const mac = "00:00:00:aa:bb:cc"
	annotations := map[string]string{"fabric.cloudyfolks.io/mac_address": "00:00:00:AA:BB:CC"}
	for _, tc := range []struct {
		name, port, router string
		refused            bool
	}{
		{name: "free", port: "p2.b", router: "00:00:00:00:00:01"},
		{name: "own port", port: "p.a", router: "00:00:00:00:00:01"},
		{name: "other port", port: "p2.b", router: "00:00:00:00:00:01", refused: true},
		{name: "router port", router: mac, refused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAdmissionFixture(t)
			var ports []ovnnb.LogicalSwitchPort
			if tc.port != "" {
				address := mac + " 10.1.0.9"
				if tc.name == "free" {
					address = "00:00:00:11:22:33 10.1.0.9"
				}
				ports = []ovnnb.LogicalSwitchPort{{Name: tc.port, Addresses: []string{address}}}
			}
			f.mockOvnClient.EXPECT().ListNormalLogicalSwitchPorts(false, map[string]string{"ls": f.record.Name}).Return(ports, nil)
			f.mockOvnClient.EXPECT().GetLogicalRouterPort("router-a-"+f.record.Name, true).Return(&ovnnb.LogicalRouterPort{MAC: tc.router}, nil).MaxTimes(1)
			_, err := f.admit("a", f.record, annotations)
			if tc.refused {
				requireRefusal(t, err, netv1.ReasonAddressInUse)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestAdmitPodNetRecordsWithoutSubnet(t *testing.T) {
	join := subnetRecord("join", nil)
	external := subnetRecord("ext", ownerLabels("ExternalNetwork", "", "ext"))
	for _, tc := range []struct {
		name, namespace string
		record          *fabricv1.Subnet
		annotations     map[string]string
		reason          string
	}{
		{name: "foreign group on the default subnet", namespace: "a", record: subnetRecord(util.DefaultSubnet, nil), annotations: map[string]string{
			"fabric.cloudyfolks.io/security_groups": netv1.SecurityGroupRecordName("b", "web"),
		}, reason: netv1.ReasonNotPermitted},
		{name: "missing group on the default subnet", namespace: "a", record: subnetRecord(util.DefaultSubnet, nil), annotations: map[string]string{
			"fabric.cloudyfolks.io/security_groups": "later",
		}, reason: netv1.ReasonRefNotFound},
		{name: "pool of another namespace on the default subnet", namespace: "a", record: subnetRecord(util.DefaultSubnet, nil), annotations: map[string]string{
			"fabric.cloudyfolks.io/ip_pool": "theirs",
		}, reason: netv1.ReasonNotPermitted},
		{name: "unowned pool without a Network", namespace: "plain", record: subnetRecord(util.DefaultSubnet, nil), annotations: map[string]string{
			"fabric.cloudyfolks.io/ip_pool": "legacy-elsewhere",
		}},
		{name: "VIP of another namespace without a Network", namespace: "plain", record: subnetRecord(util.DefaultSubnet, nil), annotations: map[string]string{
			"fabric.cloudyfolks.io/vip": "their-vip",
		}, reason: netv1.ReasonNotPermitted},
		{name: "platform VIP without a Network", namespace: "plain", record: subnetRecord(util.DefaultSubnet, nil), annotations: map[string]string{
			"fabric.cloudyfolks.io/vip": "platform-vip",
		}},
		{name: "default", namespace: "a", record: subnetRecord(util.DefaultSubnet, nil)},
		{name: "join from a tenant", namespace: "a", record: join, reason: netv1.ReasonNotPermitted},
		{name: "join without a Network", namespace: "plain", record: join},
		{name: "join from the platform", namespace: "kube-system", record: join},
		{name: "external network", namespace: "a", record: external, reason: netv1.ReasonNotPermitted},
		{name: "external network from the platform", namespace: "kube-system", record: external},
		{name: "deleted Subnet", namespace: "a", record: subnetRecord("gone", ownerLabels("Subnet", "a", "gone")), reason: netv1.ReasonRefNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAdmissionFixture(t)
			_, err := f.admit(tc.namespace, tc.record, tc.annotations)
			if tc.reason != "" {
				requireRefusal(t, err, tc.reason)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestAdmitPodNetBandwidth(t *testing.T) {
	f := newAdmissionFixture(t)
	bandwidth := &netv1.Bandwidth{Max: netv1.Rates{Ingress: 100}}
	f.subnet(t, func(s *netv1.Subnet) { s.Spec.Bandwidth, s.Spec.PublicIPv6 = bandwidth, true })

	patch, err := f.admit("a", f.record, map[string]string{
		"fabric.cloudyfolks.io/ingress_rate":    "50",
		"fabric.cloudyfolks.io/security_groups": "a/web",
	})
	require.NoError(t, err)
	require.Equal(t, nic.Input{Bandwidth: bandwidth, Requested: netv1.Rates{Ingress: 50}, PublicIPv6: true, HasSecurityGroup: true}, f.input)
	require.Equal(t, map[string]any{
		"fabric.cloudyfolks.io/effective_ingress_rate": "50",
		"fabric.cloudyfolks.io/effective_egress_rate":  nil,
		"fabric.cloudyfolks.io/port_security":          "true",
	}, patch)

	checkNIC = func(nic.Input) (nic.Result, *netapi.Refusal) {
		return nic.Result{}, &netapi.Refusal{Reason: netv1.ReasonBandwidthExceeded, Message: "above the maximum"}
	}
	_, err = f.admit("a", f.record, nil)
	requireRefusal(t, err, netv1.ReasonBandwidthExceeded)
}

func TestAdmitPodNetRefusalReleasesTheAddress(t *testing.T) {
	f := newAdmissionFixture(t)
	c := f.fakeController.fakeController
	require.NoError(t, c.ipam.AddOrUpdateSubnet(f.record.Name, "10.1.0.0/24", "10.1.0.1", nil))
	_, _, _, err := c.ipam.GetRandomAddress("b/p", "p.b", nil, f.record.Name, "", nil, true)
	require.NoError(t, err)

	_, err = f.admit("b", f.record, nil)
	requireRefusal(t, err, netv1.ReasonNotPermitted)
	require.Empty(t, c.ipam.GetPodAddress("b/p"))
}

// An address that an IP record holds was given out before and stays.
func TestAdmitPodNetRefusalKeepsRecordedAddress(t *testing.T) {
	record := subnetRecord("a.s.hash", ownerLabels("Subnet", "a", "s"))
	f := newAdmissionFixture(t)
	c := f.fakeController.fakeController
	ips := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	require.NoError(t, ips.Add(&fabricv1.IP{ObjectMeta: metav1.ObjectMeta{Name: "p.b"}}))
	c.ipsLister = fabriclister.NewIPLister(ips)
	require.NoError(t, c.ipam.AddOrUpdateSubnet(record.Name, "10.1.0.0/24", "10.1.0.1", nil))
	_, _, _, err := c.ipam.GetRandomAddress("b/p", "p.b", nil, record.Name, "", nil, true)
	require.NoError(t, err)

	_, err = f.admit("b", record, nil)
	requireRefusal(t, err, netv1.ReasonNotPermitted)
	require.NotEmpty(t, c.ipam.GetPodAddress("b/p"))
}

func TestReconcilePodRates(t *testing.T) {
	f := newAdmissionFixture(t)
	c := f.fakeController.fakeController
	f.subnet(t, func(s *netv1.Subnet) { s.Spec.Bandwidth = &netv1.Bandwidth{Max: netv1.Rates{Ingress: 100}} })

	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "a", Name: "p", Annotations: map[string]string{
		"fabric.cloudyfolks.io/allocated":              "true",
		"fabric.cloudyfolks.io/ingress_rate":           "500",
		"fabric.cloudyfolks.io/effective_ingress_rate": "100000",
		"fabric.cloudyfolks.io/effective_egress_rate":  "7",
	}}}
	_, err := c.config.KubeClient.CoreV1().Pods("a").Create(context.Background(), pod, metav1.CreateOptions{})
	require.NoError(t, err)

	require.NoError(t, c.reconcilePodRates(pod, []*fabricNet{{ProviderName: util.OvnProvider, Subnet: f.record}}))
	got, err := c.config.KubeClient.CoreV1().Pods("a").Get(context.Background(), "p", metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, "100", got.Annotations["fabric.cloudyfolks.io/effective_ingress_rate"])
	require.NotContains(t, got.Annotations, "fabric.cloudyfolks.io/effective_egress_rate")
	require.Equal(t, "500", got.Annotations["fabric.cloudyfolks.io/ingress_rate"])
}

func TestRefusedPodGetsNoPort(t *testing.T) {
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: metav1.NamespaceDefault, Name: "p", Annotations: map[string]string{
		util.LogicalSwitchAnnotation: "a/s",
	}}}
	f := newAdmissionFixture(t)
	c := f.fakeController.fakeController
	require.NoError(t, f.fakeInformers.podInformer.Informer().GetStore().Add(pod))
	require.NoError(t, c.ipam.AddOrUpdateSubnet(f.record.Name, "10.1.0.0/24", "10.1.0.1", nil))
	// Any call that would make or change a port fails the test.
	f.mockOvnClient.EXPECT().ListNormalLogicalSwitchPorts(gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
	f.mockOvnClient.EXPECT().ListLogicalSwitchPorts(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()

	requireRefusal(t, c.handleAddOrUpdatePod("default/p"), netv1.ReasonNotPermitted)
	require.Empty(t, c.ipam.GetPodAddress("default/p"))
}

// tenantPod is a pod of namespace a on the public Subnet a/s, known to the informers.
func (f *admissionFixture) tenantPod(t *testing.T, annotations map[string]string) *corev1.Pod {
	t.Helper()
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "a", Name: "p", Annotations: map[string]string{
		util.LogicalSwitchAnnotation: f.record.Name,
	}}}
	maps.Copy(pod.Annotations, annotations)
	require.NoError(t, f.fakeInformers.podInformer.Informer().GetStore().Add(pod))
	return pod
}

// theirAddresses gives namespace b the subnet b.s.hash with the pool theirs.
func (f *admissionFixture) theirAddresses(t *testing.T) {
	t.Helper()
	c := f.fakeController.fakeController
	require.NoError(t, c.ipam.AddOrUpdateSubnet(f.record.Name, "10.1.0.0/24", "10.1.0.1", nil))
	require.NoError(t, c.ipam.AddOrUpdateSubnet("b.s.hash", "10.2.0.0/24", "10.2.0.1", nil))
	require.NoError(t, c.ipam.AddOrUpdateIPPool("b.s.hash", "theirs", []string{"10.2.0.10..10.2.0.20"}))
}

func TestForeignPoolGivesNoAddress(t *testing.T) {
	for _, value := range []string{"theirs", "theirs ", " theirs"} {
		t.Run(value, func(t *testing.T) {
			f := newAdmissionFixture(t)
			c := f.fakeController.fakeController
			f.theirAddresses(t)
			f.tenantPod(t, map[string]string{"fabric.cloudyfolks.io/ip_pool": value})
			f.mockOvnClient.EXPECT().ListNormalLogicalSwitchPorts(gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
			f.mockOvnClient.EXPECT().ListLogicalSwitchPorts(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()

			requireRefusal(t, c.handleAddOrUpdatePod("a/p"), netv1.ReasonNotPermitted)
			require.Empty(t, c.ipam.GetPodAddress("a/p"))
		})
	}
}

func TestAdmitPodNetRefusalReleasesEverySubnet(t *testing.T) {
	f := newAdmissionFixture(t)
	c := f.fakeController.fakeController
	f.theirAddresses(t)
	_, _, _, err := c.ipam.GetRandomAddress("a/p", "p.a", nil, "b.s.hash", "theirs", nil, true)
	require.NoError(t, err)

	_, err = f.admit("a", f.record, map[string]string{"fabric.cloudyfolks.io/port_security": "false"})
	requireRefusal(t, err, netv1.ReasonNotPermitted)
	require.Empty(t, c.ipam.GetPodAddress("a/p"))
}

func TestForeignVipStaysWithItsOwner(t *testing.T) {
	f := newAdmissionFixture(t)
	c := f.fakeController.fakeController
	f.theirAddresses(t)
	f.tenantPod(t, map[string]string{util.VipAnnotation: "their-vip"})
	f.mockOvnClient.EXPECT().ListNormalLogicalSwitchPorts(gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
	f.mockOvnClient.EXPECT().ListLogicalSwitchPorts(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()

	requireRefusal(t, c.handleAddOrUpdatePod("a/p"), netv1.ReasonNotPermitted)
	vip, err := c.config.FabricClient.FabricV1().Vips().Get(t.Context(), "their-vip", metav1.GetOptions{})
	require.NoError(t, err)
	require.Empty(t, vip.Labels[util.IPReservedLabel])
}

// The engine writes no Vip, so the pod that goes cannot free the reservation of another one.
func TestDeletedPodKeepsTheVipOfAnother(t *testing.T) {
	for _, holder := range []string{"other.b", "p.a", "p.a.net1.a.fabric"} {
		t.Run(holder, func(t *testing.T) {
			f := newAdmissionFixture(t)
			c := f.fakeController.fakeController
			f.theirAddresses(t)
			pod := f.tenantPod(t, map[string]string{util.VipAnnotation: "their-vip"})
			held := podVip("their-vip", "b", "b.s.hash")
			held.Labels = map[string]string{util.IPReservedLabel: holder}
			vips := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
			require.NoError(t, vips.Add(held))
			c.virtualIpsLister = fabriclister.NewVipLister(vips)
			_, err := c.config.FabricClient.FabricV1().Vips().Update(t.Context(), held, metav1.UpdateOptions{})
			require.NoError(t, err)
			f.mockOvnClient.EXPECT().ListNormalLogicalSwitchPorts(true, map[string]string{"pod": "a/p"}).Return(nil, nil)
			c.deletingPodObjMap = xsync.NewMap[string, *corev1.Pod]()
			c.deletingPodObjMap.Store("a/p", pod)

			require.NoError(t, c.handleDeletePod("a/p"))
			vip, err := c.config.FabricClient.FabricV1().Vips().Get(t.Context(), "their-vip", metav1.GetOptions{})
			require.NoError(t, err)
			require.Equal(t, holder, vip.Labels[util.IPReservedLabel])
		})
	}
}

func TestPortSecurityStaysOn(t *testing.T) {
	for _, tc := range []struct {
		name, value string
		port        []string
		want        bool
	}{
		{name: "switched off", value: "false", port: []string{"00:00:00:00:00:01 10.1.0.2"}, want: true},
		{name: "removed", port: []string{"00:00:00:00:00:01 10.1.0.2"}, want: true},
		{name: "never on"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAdmissionFixture(t)
			c := f.fakeController.fakeController
			annotations := map[string]string{
				util.AllocatedAnnotation:  "true",
				util.IPAddressAnnotation:  "10.1.0.2",
				util.MacAddressAnnotation: "00:00:00:00:00:01",
			}
			if tc.value != "" {
				annotations["fabric.cloudyfolks.io/port_security"] = tc.value
			}
			f.tenantPod(t, annotations)
			f.mockOvnClient.EXPECT().GetLogicalSwitchPort("p.a", true).Return(&ovnnb.LogicalSwitchPort{Name: "p.a", PortSecurity: tc.port}, nil)
			f.mockOvnClient.EXPECT().SetLogicalSwitchPortSecurity(tc.want, "p.a", "00:00:00:00:00:01", "10.1.0.2", "").Return(nil)
			f.mockOvnClient.EXPECT().GetLogicalSwitchPort("p.a", false).Return(&ovnnb.LogicalSwitchPort{Name: "p.a", ExternalIDs: map[string]string{}}, nil)
			f.mockOvnClient.EXPECT().SetLogicalSwitchPortExternalIDs("p.a", map[string]string{"security_groups": ""}).Return(nil)

			require.NoError(t, c.handleUpdatePodSecurity("a/p"))
		})
	}
}

func TestUpdateAppliesThePermittedGroups(t *testing.T) {
	web := netv1.SecurityGroupRecordName("a", "web")
	for _, tc := range []struct{ name, groups, applied string }{
		{name: "with a deleted group", groups: "a/deleted,a/web", applied: web},
		{name: "with a foreign group", groups: "b/web,a/web", applied: web},
		{name: "only refused groups", groups: "a/deleted"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAdmissionFixture(t)
			c := f.fakeController.fakeController
			c.syncSgPortsQueue = newTypedRateLimitingQueue[string]("test-sync-sg-ports", nil)
			c.addOrUpdateSgQueue = newTypedRateLimitingQueue[string]("test-sg", nil)
			f.tenantPod(t, map[string]string{
				util.AllocatedAnnotation:                "true",
				util.IPAddressAnnotation:                "10.1.0.2",
				util.MacAddressAnnotation:               "00:00:00:00:00:01",
				"fabric.cloudyfolks.io/port_security":   "true",
				"fabric.cloudyfolks.io/security_groups": tc.groups,
			})
			f.mockOvnClient.EXPECT().SetLogicalSwitchPortSecurity(true, "p.a", "00:00:00:00:00:01", "10.1.0.2", "").Return(nil)
			// Without a permitted group the port is not touched.
			if tc.applied != "" {
				f.mockOvnClient.EXPECT().GetLogicalSwitchPort("p.a", false).Return(&ovnnb.LogicalSwitchPort{Name: "p.a", ExternalIDs: map[string]string{}}, nil)
				f.mockOvnClient.EXPECT().SetLogicalSwitchPortExternalIDs("p.a", map[string]string{"associated_sg_" + tc.applied: "true"}).Return(nil)
				f.mockOvnClient.EXPECT().SetLogicalSwitchPortExternalIDs("p.a", map[string]string{"security_groups": tc.applied}).Return(nil)
			}

			require.Error(t, c.handleUpdatePodSecurity("a/p"))
		})
	}
}

// An adopted pool that lists a namespace goes on serving it.
func TestSharedPoolServesTheNamespacesItLists(t *testing.T) {
	f := newAdmissionFixture(t)
	c := f.fakeController.fakeController
	shared := ipPool("shared", "b.s.hash", ownerLabels("IPPool", "b", "shared"))
	shared.Spec.Namespaces = []string{"a"}
	pools := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	require.NoError(t, pools.Add(shared))
	c.ippoolLister = fabriclister.NewIPPoolLister(pools)
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "a", Name: "p"}}

	require.NoError(t, c.checkPodPool(pod, "b.s.hash", "shared", false))
	pod.Namespace = "c"
	requireRefusal(t, c.checkPodPool(pod, "b.s.hash", "shared", false), netv1.ReasonNotPermitted)
}

// A tenant pod on a Subnet that is not the default one gets port security without asking.
func TestAdmissionRequiresPortSecurity(t *testing.T) {
	const key = "fabric.cloudyfolks.io/port_security"
	f := newAdmissionFixture(t)
	c := f.fakeController.fakeController

	patch, err := f.admit("a", f.record, nil)
	require.NoError(t, err)
	require.Equal(t, "true", patch[key])

	patch, err = f.admit("kube-system", f.record, nil)
	if err == nil {
		require.NotContains(t, patch, key)
	}

	c.config.DefaultLogicalSwitch = f.record.Name
	patch, err = f.admit("a", f.record, nil)
	require.NoError(t, err)
	require.NotContains(t, patch, key)
}

// Whoever may patch a pod writes its annotations: after the allocation a restricted pod
// takes its address, MAC and subnet from its IP record.
func TestPortTakesTheRecordedAddress(t *testing.T) {
	f := newAdmissionFixture(t)
	c := f.fakeController.fakeController
	c.syncSgPortsQueue = newTypedRateLimitingQueue[string]("test-sync-sg-ports", nil)
	ips := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	require.NoError(t, ips.Add(&fabricv1.IP{
		ObjectMeta: metav1.ObjectMeta{Name: "p.a"},
		Spec: fabricv1.IPSpec{
			Namespace: "a", PodName: "p", Subnet: f.record.Name,
			IPAddress: "10.1.0.2", MacAddress: "00:00:00:00:00:01",
		},
	}))
	c.ipsLister = fabriclister.NewIPLister(ips)
	require.NoError(t, f.fakeInformers.subnetInformer.Informer().GetStore().Add(subnetRecord("b.s.hash", ownerLabels("Subnet", "b", "s"))))
	f.tenantPod(t, map[string]string{
		util.AllocatedAnnotation:              "true",
		util.LogicalSwitchAnnotation:          "b.s.hash",
		util.IPAddressAnnotation:              "10.1.0.9",
		util.MacAddressAnnotation:             "00:00:00:00:00:09",
		"fabric.cloudyfolks.io/port_security": "true",
	})
	f.mockOvnClient.EXPECT().SetLogicalSwitchPortSecurity(true, "p.a", "00:00:00:00:00:01", "10.1.0.2", "").Return(nil)
	f.mockOvnClient.EXPECT().GetLogicalSwitchPort("p.a", false).Return(&ovnnb.LogicalSwitchPort{Name: "p.a", ExternalIDs: map[string]string{}}, nil)
	f.mockOvnClient.EXPECT().SetLogicalSwitchPortExternalIDs("p.a", map[string]string{"security_groups": ""}).Return(nil)

	require.NoError(t, c.handleUpdatePodSecurity("a/p"))

	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "a", Name: "p", Annotations: map[string]string{
		util.LogicalSwitchAnnotation: "b.s.hash", util.IPAddressAnnotation: "10.1.0.9",
	}}}
	// The network API is not started when the addresses are restored at start-up.
	c.publicAPI = publicAPI{}
	podNet := &fabricNet{ProviderName: util.OvnProvider, Subnet: subnetRecord("b.s.hash", nil), Type: providerTypeOriginal}
	recorded, err := c.recordedPod(pod, []*fabricNet{podNet})
	require.NoError(t, err)
	require.Equal(t, "10.1.0.2", recorded.Annotations[util.IPAddressAnnotation])
	require.Equal(t, "00:00:00:00:00:01", recorded.Annotations[util.MacAddressAnnotation])
	require.Equal(t, f.record.Name, recorded.Annotations[util.LogicalSwitchAnnotation])
	require.Equal(t, f.record.Name, podNet.Subnet.Name)
	require.Equal(t, "10.1.0.9", pod.Annotations[util.IPAddressAnnotation], "the object of the cache stays")
}

// Pointing the switch annotation elsewhere does not get a forged rate past the maximum,
// with or without the allocated annotation.
func TestPatchedSwitchKeepsTheRatesOfTheRecord(t *testing.T) {
	for _, logicalSwitch := range []string{"nothing", util.DefaultSubnet, ""} {
		t.Run(logicalSwitch, func(t *testing.T) {
			f := newAdmissionFixture(t)
			c := f.fakeController.fakeController
			checkNIC = nic.Check
			c.syncSgPortsQueue = newTypedRateLimitingQueue[string]("test-sync-sg-ports", nil)
			f.subnet(t, func(s *netv1.Subnet) { s.Spec.Bandwidth = &netv1.Bandwidth{Max: netv1.Rates{Egress: 20}} })
			require.NoError(t, f.fakeInformers.subnetInformer.Informer().GetStore().Add(subnetRecord(util.DefaultSubnet, nil)))
			ips := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
			require.NoError(t, ips.Add(&fabricv1.IP{
				ObjectMeta: metav1.ObjectMeta{Name: "p.a"},
				Spec: fabricv1.IPSpec{
					Namespace: "a", PodName: "p", Subnet: f.record.Name,
					IPAddress: "10.1.0.2", MacAddress: "00:00:00:00:00:01",
				},
			}))
			c.ipsLister = fabriclister.NewIPLister(ips)
			pod := f.tenantPod(t, map[string]string{
				util.LogicalSwitchAnnotation:                  logicalSwitch,
				util.IPAddressAnnotation:                      "10.1.0.2",
				util.MacAddressAnnotation:                     "00:00:00:00:00:01",
				"fabric.cloudyfolks.io/port_security":         "true",
				"fabric.cloudyfolks.io/effective_egress_rate": "100000",
			})
			_, err := c.config.KubeClient.CoreV1().Pods("a").Create(t.Context(), pod, metav1.CreateOptions{})
			require.NoError(t, err)
			f.mockOvnClient.EXPECT().SetLogicalSwitchPortSecurity(true, "p.a", "00:00:00:00:00:01", "10.1.0.2", "").Return(nil)
			f.mockOvnClient.EXPECT().GetLogicalSwitchPort("p.a", false).Return(&ovnnb.LogicalSwitchPort{Name: "p.a", ExternalIDs: map[string]string{}}, nil)
			f.mockOvnClient.EXPECT().SetLogicalSwitchPortExternalIDs("p.a", map[string]string{"security_groups": ""}).Return(nil)

			require.NoError(t, c.handleUpdatePodSecurity("a/p"))

			got, err := c.config.KubeClient.CoreV1().Pods("a").Get(t.Context(), "p", metav1.GetOptions{})
			require.NoError(t, err)
			require.Equal(t, "20", got.Annotations["fabric.cloudyfolks.io/effective_egress_rate"])
		})
	}
}

// At start-up the address of a restricted pod stays taken, whatever its annotations say.
func TestStartUpRestoresTheRecordedAddressOfAPatchedPod(t *testing.T) {
	for name, annotations := range map[string]map[string]string{
		"switch nowhere":      {util.AllocatedAnnotation: "true", util.LogicalSwitchAnnotation: "nothing"},
		"no annotations left": nil,
	} {
		t.Run(name, func(t *testing.T) {
			fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
				Subnets: []*fabricv1.Subnet{subnetRecord("a.s.hash", ownerLabels("Subnet", "a", "s"))},
				Pods:    []*corev1.Pod{{ObjectMeta: metav1.ObjectMeta{Namespace: "a", Name: "p", Annotations: annotations}}},
				IPs: []*fabricv1.IP{{
					ObjectMeta: metav1.ObjectMeta{Name: "p.a"},
					Spec: fabricv1.IPSpec{
						Namespace: "a", PodName: "p", Subnet: "a.s.hash",
						IPAddress: "10.1.0.2", MacAddress: "00:00:00:00:00:01",
					},
				}},
			})
			require.NoError(t, err)
			c := fc.fakeController
			fc.mockOvnClient.EXPECT().ListLogicalRouterPorts(gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()

			require.NoError(t, c.InitIPAM())
			require.Equal(t, []string{"10.1.0.2"}, heldAddresses(c, "a/p"))
		})
	}
}

// The router of the cluster takes no routes from its Network, so no port forwards for one.
func TestNoPortForwardsForTheClusterNetwork(t *testing.T) {
	f := newAdmissionFixture(t)
	c := f.fakeController.fakeController
	writer := c.publicAPI.reader.(client.Client)
	require.NoError(t, writer.Create(t.Context(), &netv1.Network{
		ObjectMeta: metav1.ObjectMeta{Namespace: netapi.ClusterNetwork.Namespace, Name: netapi.ClusterNetwork.Name},
		Spec:       netv1.NetworkSpec{StaticRoutes: []netv1.StaticRoute{{CIDR: "192.168.0.0/24", NextHop: "100.72.0.2"}}},
	}))
	require.NoError(t, writer.Create(t.Context(), &netv1.Subnet{
		ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: "m"},
		Spec:       netv1.SubnetSpec{NetworkRef: netv1.ObjectRef{Name: netapi.ClusterNetwork.Name}},
	}))

	forwarding, err := c.forwards("kube-system", subnetRecord("kube-system.m.hash", ownerLabels("Subnet", "kube-system", "m")), "100.72.0.2")
	require.NoError(t, err)
	require.False(t, forwarding)
}

// A VPN or firewall VM that a static route of its own Network names sends from addresses
// that are not its own.
func TestForwardingPortIsHeldToItsMACOnly(t *testing.T) {
	for _, tc := range []struct {
		name, nextHop string
		shared        bool
		addresses     string
	}{
		{name: "next hop", nextHop: "10.1.0.2"},
		{name: "another next hop", nextHop: "10.1.0.3", addresses: "10.1.0.2"},
		{name: "shared Subnet", nextHop: "10.1.0.2", shared: true, addresses: "10.1.0.2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAdmissionFixture(t)
			c := f.fakeController.fakeController
			c.syncSgPortsQueue = newTypedRateLimitingQueue[string]("test-sync-sg-ports", nil)
			network := &netv1.Network{}
			require.NoError(t, c.publicAPI.reader.(client.Client).Get(t.Context(), types.NamespacedName{Namespace: "a", Name: "n"}, network))
			network.Spec.StaticRoutes = []netv1.StaticRoute{{CIDR: "192.168.0.0/24", NextHop: tc.nextHop}}
			require.NoError(t, c.publicAPI.reader.(client.Client).Update(t.Context(), network))
			f.subnet(t, func(s *netv1.Subnet) {
				s.Spec.NetworkRef.Name = "n"
				if tc.shared {
					s.Spec.AllowedNamespaces.From = netv1.NamespacesFromAll
				}
			})
			f.tenantPod(t, map[string]string{
				util.AllocatedAnnotation:              "true",
				util.IPAddressAnnotation:              "10.1.0.2",
				util.MacAddressAnnotation:             "00:00:00:00:00:01",
				"fabric.cloudyfolks.io/port_security": "true",
			})
			f.mockOvnClient.EXPECT().SetLogicalSwitchPortSecurity(true, "p.a", "00:00:00:00:00:01", tc.addresses, "").Return(nil)
			f.mockOvnClient.EXPECT().GetLogicalSwitchPort("p.a", false).Return(&ovnnb.LogicalSwitchPort{Name: "p.a", ExternalIDs: map[string]string{}}, nil)
			f.mockOvnClient.EXPECT().SetLogicalSwitchPortExternalIDs("p.a", map[string]string{"security_groups": ""}).Return(nil)

			require.NoError(t, c.handleUpdatePodSecurity("a/p"))
		})
	}
}

// A finished virt-launcher pod has the name of the port of the running one.
func TestUpdateOfAFinishedPodLeavesThePort(t *testing.T) {
	f := newAdmissionFixture(t)
	c := f.fakeController.fakeController
	pod := f.tenantPod(t, map[string]string{
		util.AllocatedAnnotation:              "true",
		util.IPAddressAnnotation:              "10.1.0.2",
		util.MacAddressAnnotation:             "00:00:00:00:00:01",
		"fabric.cloudyfolks.io/port_security": "true",
	})
	pod.Spec.RestartPolicy = corev1.RestartPolicyNever
	pod.Status.Phase = corev1.PodSucceeded

	// The mock of the northbound database expects no call.
	require.NoError(t, c.handleUpdatePodSecurity("a/p"))
}
