package controller

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kubevirtv1 "kubevirt.io/api/core/v1"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/ovs"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

func endpointAllocation(pod *corev1.Pod, provider, subnet, addresses string) *fabricv1.IP {
	return &fabricv1.IP{
		ObjectMeta: metav1.ObjectMeta{Name: ovs.PodNameToPortName(pod.Name, pod.Namespace, provider)},
		Spec:       fabricv1.IPSpec{PodName: pod.Name, Namespace: pod.Namespace, Subnet: subnet, IPAddress: addresses},
	}
}

// An ordinary ClusterIP Service has no router annotation to check on its first
// reconcile. Only the allocated interface may choose where the VIP is claimed.
func TestServiceInfersRouterFromPodAllocation(t *testing.T) {
	const address = "10.1.0.7"
	pod := healthCheckBackendPod("default", "backend", address)
	pod.Annotations[util.AllocatedAnnotation] = "true"
	pod.Annotations[util.LogicalRouterAnnotation] = "other-router"
	pod.Labels = map[string]string{"app": "db"}
	subnet := subnetRecord("tenant-subnet", ownerLabels("Subnet", pod.Namespace, "s"))
	svc := twoInterfaceService(nil, pod.Labels)
	svc.UID, svc.ResourceVersion = "service-uid", "1"
	svc.Spec.Type, svc.Spec.ClusterIP = corev1.ServiceTypeClusterIP, "10.96.0.10"
	svc.Spec.Ports = []corev1.ServicePort{{Name: "http", Protocol: corev1.ProtocolTCP, Port: 80}}
	slice := sharedParentSlice(svc, map[string]int32{"http": 8080}, address)
	slice.Endpoints[0].TargetRef = &corev1.ObjectReference{Kind: util.KindPod, Namespace: pod.Namespace, Name: pod.Name}
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Services: []*corev1.Service{svc}, Pods: []*corev1.Pod{pod}, Subnets: []*fabricv1.Subnet{subnet},
		IPs: []*fabricv1.IP{endpointAllocation(pod, util.OvnProvider, subnet.Name, address)},
		Vpcs: []*fabricv1.Vpc{
			{ObjectMeta: metav1.ObjectMeta{Name: subnet.Spec.Vpc, Labels: ownerLabels("Network", pod.Namespace, "n")}, Status: fabricv1.VpcStatus{TCPLoadBalancer: "own-tcp"}},
			{ObjectMeta: metav1.ObjectMeta{Name: "other-router", Labels: ownerLabels("Network", "other", "n")}, Status: fabricv1.VpcStatus{TCPLoadBalancer: "other-tcp"}},
		},
	})
	require.NoError(t, err)
	c := fc.fakeController
	startTenants(t, c, pod.Namespace)
	require.NoError(t, c.publicAPI.reader.Create(t.Context(), &netv1.Subnet{ObjectMeta: metav1.ObjectMeta{Namespace: pod.Namespace, Name: "s"}}))
	useSharedParentSlices(t, c, slice)
	fc.mockOvnClient.EXPECT().LoadBalancerClaimVip("own-tcp", "10.96.0.10:80", ovs.LoadBalancerVipClaim{
		Owner: "default/svc", UID: string(svc.UID), Backends: []string{address + ":8080"},
	}).Return(nil)

	require.NoError(t, c.handleUpdateEndpointSlice("default/svc"))
	current, err := c.config.KubeClient.CoreV1().Services(svc.Namespace).Get(t.Context(), svc.Name, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, subnet.Spec.Vpc, current.Annotations[util.VpcAnnotation])
	cached, err := c.podsLister.Pods(pod.Namespace).Get(pod.Name)
	require.NoError(t, err)
	require.Equal(t, "other-router", cached.Annotations[util.LogicalRouterAnnotation])
}

func TestServiceEndpointAllocationRequired(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*FakeControllerOptions, *discoveryv1.EndpointSlice)
	}{
		{"no allocation", func(opts *FakeControllerOptions, _ *discoveryv1.EndpointSlice) { opts.IPs = nil }},
		{"another port owner", func(opts *FakeControllerOptions, _ *discoveryv1.EndpointSlice) { opts.IPs[0].Spec.PodName = "another" }},
		{"another namespace", func(opts *FakeControllerOptions, _ *discoveryv1.EndpointSlice) { opts.IPs[0].Spec.Namespace = "other" }},
		{"unallocated address", func(opts *FakeControllerOptions, _ *discoveryv1.EndpointSlice) {
			opts.IPs[0].Spec.IPAddress = "10.244.0.6"
		}},
		{"second address", func(_ *FakeControllerOptions, slice *discoveryv1.EndpointSlice) {
			slice.Endpoints[0].Addresses = append(slice.Endpoints[0].Addresses, "10.244.0.6")
		}},
		{"second endpoint", func(_ *FakeControllerOptions, slice *discoveryv1.EndpointSlice) {
			slice.Endpoints = append(slice.Endpoints, discoveryv1.Endpoint{TargetRef: slice.Endpoints[0].TargetRef, Addresses: []string{"10.244.0.6"}})
		}},
		{"foreign target", func(_ *FakeControllerOptions, slice *discoveryv1.EndpointSlice) {
			slice.Endpoints[0].TargetRef.Namespace = "other"
		}},
		{"replaced target", func(_ *FakeControllerOptions, slice *discoveryv1.EndpointSlice) {
			slice.Endpoints[0].TargetRef.UID = "previous-pod"
		}},
		{"different routers", func(opts *FakeControllerOptions, slice *discoveryv1.EndpointSlice) {
			opts.IPs = append(opts.IPs, endpointAllocation(opts.Pods[0], twoInterfaceProvider, "customer", "192.168.1.10"))
			slice.Endpoints = append(slice.Endpoints, discoveryv1.Endpoint{TargetRef: slice.Endpoints[0].TargetRef, Addresses: []string{"192.168.1.10"}})
		}},
		{"foreign router", func(opts *FakeControllerOptions, _ *discoveryv1.EndpointSlice) {
			opts.Subnets[0].Spec.Vpc = "other-router"
			opts.Vpcs = []*fabricv1.Vpc{{ObjectMeta: metav1.ObjectMeta{Name: "other-router", Labels: ownerLabels("Network", "other", "n")}}}
		}},
		{"foreign switch", func(opts *FakeControllerOptions, _ *discoveryv1.EndpointSlice) {
			opts.Subnets[0].Labels = ownerLabels("Subnet", "other", "private")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pod := twoInterfacePod("192.168.1.10")
			pod.Annotations[util.AllocatedAnnotation] = "true"
			opts := twoInterfaceTestOptions(pod)
			opts.IPs = []*fabricv1.IP{endpointAllocation(pod, util.OvnProvider, util.DefaultSubnet, pod.Status.PodIP)}
			slice := twoInterfaceSlice(discoveryv1.AddressTypeIPv4, pod.Status.PodIP)
			tc.change(opts, slice)
			fc, err := newFakeControllerWithOptions(t, opts)
			require.NoError(t, err)
			c := fc.fakeController
			startTenants(t, c, pod.Namespace)
			svc := twoInterfaceService(nil, map[string]string{"app": "db"})
			vpc, subnet, err := c.getVpcAndSubnetForEndpoints([]*discoveryv1.EndpointSlice{slice}, svc)
			requireRefusal(t, err, netv1.ReasonNotPermitted)
			require.Empty(t, vpc)
			require.Empty(t, subnet)
			assertPodEvent(t, c, "Warning ServiceNotPermitted")
		})
	}
}

func TestServiceEndpointSharedSubnet(t *testing.T) {
	const secondary = "192.168.1.10"
	pod := twoInterfacePod("192.168.1.99")
	pod.Labels = map[string]string{"app": "db"}
	pod.Status.PodIPs = []corev1.PodIP{{IP: pod.Status.PodIP}, {IP: "fd00:244::5"}}
	pod.Annotations[fmt.Sprintf(util.LogicalRouterAnnotationTemplate, twoInterfaceProvider)] = "other-router"
	pod.Annotations[fmt.Sprintf(util.LogicalSwitchAnnotationTemplate, twoInterfaceProvider)] = "missing"
	opts := twoInterfaceTestOptions(pod)
	opts.Subnets[1].Labels = ownerLabels("Subnet", "owner", "shared")
	opts.Vpcs = []*fabricv1.Vpc{{ObjectMeta: metav1.ObjectMeta{Name: "tenant-vpc", Labels: ownerLabels("Network", "owner", "n")}}}
	opts.IPs = []*fabricv1.IP{
		endpointAllocation(pod, util.OvnProvider, util.DefaultSubnet, pod.Status.PodIP),
		endpointAllocation(pod, twoInterfaceProvider, "customer", secondary+",fd00:1::10"),
	}
	fc, err := newFakeControllerWithOptions(t, opts)
	require.NoError(t, err)
	c := fc.fakeController
	startTenants(t, c, pod.Namespace)
	shared := &netv1.Subnet{ObjectMeta: metav1.ObjectMeta{Namespace: "owner", Name: "shared"}}
	shared.Spec.AllowedNamespaces.From = netv1.NamespacesFromAll
	require.NoError(t, c.publicAPI.reader.Create(t.Context(), shared))
	port := opts.IPs[1].Name
	for _, tc := range []struct {
		annotations map[string]string
		nonPrimary  bool
	}{
		{annotations: map[string]string{util.LogicalRouterAnnotation: "tenant-vpc"}},
		{annotations: map[string]string{util.LogicalSwitchAnnotation: "customer"}},
		{annotations: map[string]string{util.LogicalRouterAnnotation: "tenant-vpc", util.LogicalSwitchAnnotation: "customer"}},
		{nonPrimary: true},
	} {
		c.config.EnableNonPrimaryCNI = tc.nonPrimary
		svc := twoInterfaceService(tc.annotations, pod.Labels)
		slices := []*discoveryv1.EndpointSlice{
			twoInterfaceSlice(discoveryv1.AddressTypeIPv4, pod.Status.PodIP),
			twoInterfaceSlice(discoveryv1.AddressTypeIPv6, "fd00:244::5"),
		}
		require.NoError(t, c.replaceEndpointAddressesWithVpcIPs(svc, slices))
		require.Equal(t, []string{secondary}, slices[0].Endpoints[0].Addresses)
		require.Equal(t, []string{"fd00:1::10"}, slices[1].Endpoints[0].Addresses)
		vpc, subnet, err := c.getVpcAndSubnetForEndpoints(slices, svc)
		require.NoError(t, err)
		require.Equal(t, "tenant-vpc", vpc)
		require.Equal(t, "customer", subnet)
		ports, err := c.getIPPortMapping(slices, svc, vpc)
		require.NoError(t, err)
		require.Equal(t, map[string]string{
			secondary:      port + ":192.168.1.1",
			"[fd00:1::10]": port + ":192.168.1.1",
		}, ports.withSource("192.168.1.1"))
	}
	c.config.EnableNonPrimaryCNI = false

	// The allocator needs the router even before a backend becomes ready.
	slice := twoInterfaceSlice(discoveryv1.AddressTypeIPv4, secondary)
	slice.Endpoints[0].Conditions.Ready = new(false)
	vpc, subnet, err := c.getVpcAndSubnetForEndpoints([]*discoveryv1.EndpointSlice{slice}, twoInterfaceService(nil, pod.Labels))
	require.NoError(t, err)
	require.Equal(t, "tenant-vpc", vpc)
	require.Equal(t, "customer", subnet)

	// Static entries may have no Pod, but a matching allocation still needs permission.
	slice = twoInterfaceSlice(discoveryv1.AddressTypeIPv4, secondary)
	slice.Endpoints[0].TargetRef = nil
	static := twoInterfaceService(nil, nil)
	vpc, subnet, err = c.getVpcAndSubnetForEndpoints([]*discoveryv1.EndpointSlice{slice}, static)
	require.NoError(t, err)
	require.Equal(t, "tenant-vpc", vpc)
	require.Equal(t, "customer", subnet)
	slice.Endpoints[0].Addresses = append(slice.Endpoints[0].Addresses, "192.0.2.10")
	ports, err := c.getIPPortMapping([]*discoveryv1.EndpointSlice{slice}, static, vpc)
	require.NoError(t, err)
	require.Equal(t, IPPortMapping{secondary: port}, ports)
	shared.Spec.AllowedNamespaces.From = netv1.NamespacesFromSame
	require.NoError(t, c.publicAPI.reader.Update(t.Context(), shared))
	_, _, err = c.getVpcAndSubnetForEndpoints([]*discoveryv1.EndpointSlice{slice}, static)
	requireRefusal(t, err, netv1.ReasonNotPermitted)
	slice.Endpoints[0].Addresses = []string{"192.0.2.10"}
	vpc, _, err = c.getVpcAndSubnetForEndpoints([]*discoveryv1.EndpointSlice{slice}, static)
	require.NoError(t, err)
	require.Equal(t, util.DefaultVpc, vpc)
}

func TestServiceEndpointChecksEverySwitchOnTheRouter(t *testing.T) {
	pod := twoInterfacePod("192.168.1.10")
	opts := twoInterfaceTestOptions(pod)
	opts.Subnets[1].Spec.Vpc = util.DefaultVpc
	opts.Subnets[1].Labels = ownerLabels("Subnet", pod.Namespace, "second")
	opts.IPs = []*fabricv1.IP{
		endpointAllocation(pod, util.OvnProvider, util.DefaultSubnet, pod.Status.PodIP),
		endpointAllocation(pod, twoInterfaceProvider, "customer", "192.168.1.10"),
	}
	fc, err := newFakeControllerWithOptions(t, opts)
	require.NoError(t, err)
	c := fc.fakeController
	startTenants(t, c, pod.Namespace)
	svc := twoInterfaceService(nil, map[string]string{"app": "db"})
	slices := []*discoveryv1.EndpointSlice{
		twoInterfaceSlice(discoveryv1.AddressTypeIPv4, pod.Status.PodIP),
		twoInterfaceSlice(discoveryv1.AddressTypeIPv4, "192.168.1.10"),
	}
	_, _, err = c.getVpcAndSubnetForEndpoints(slices, svc)
	requireRefusal(t, err, netv1.ReasonNotPermitted)
	require.NoError(t, c.publicAPI.reader.Create(t.Context(), &netv1.Subnet{ObjectMeta: metav1.ObjectMeta{Namespace: pod.Namespace, Name: "second"}}))
	vpc, subnet, err := c.getVpcAndSubnetForEndpoints(slices, svc)
	require.NoError(t, err)
	require.Equal(t, util.DefaultVpc, vpc)
	require.Equal(t, util.DefaultSubnet, subnet)
}

func TestServiceEndpointOverlappingAllocations(t *testing.T) {
	pod := twoInterfacePod("10.244.0.5")
	opts := twoInterfaceTestOptions(pod)
	opts.Subnets[1].Spec.CIDRBlock = opts.Subnets[0].Spec.CIDRBlock
	opts.Subnets[1].Labels = ownerLabels("Subnet", pod.Namespace, "second")
	opts.Vpcs = []*fabricv1.Vpc{{ObjectMeta: metav1.ObjectMeta{Name: "tenant-vpc", Labels: ownerLabels("Network", pod.Namespace, "n")}}}
	opts.IPs = []*fabricv1.IP{
		endpointAllocation(pod, util.OvnProvider, util.DefaultSubnet, pod.Status.PodIP),
		endpointAllocation(pod, twoInterfaceProvider, "customer", pod.Status.PodIP),
	}
	fc, err := newFakeControllerWithOptions(t, opts)
	require.NoError(t, err)
	c := fc.fakeController
	startTenants(t, c, pod.Namespace)
	require.NoError(t, c.publicAPI.reader.Create(t.Context(), &netv1.Subnet{ObjectMeta: metav1.ObjectMeta{Namespace: pod.Namespace, Name: "second"}}))
	slices := []*discoveryv1.EndpointSlice{twoInterfaceSlice(discoveryv1.AddressTypeIPv4, pod.Status.PodIP)}
	svc := twoInterfaceService(nil, map[string]string{"app": "db"})
	vpc, subnet, err := c.getVpcAndSubnetForEndpoints(slices, svc)
	require.NoError(t, err)
	require.Equal(t, util.DefaultVpc, vpc)
	require.Equal(t, util.DefaultSubnet, subnet)
	ports, err := c.getIPPortMapping(slices, svc, vpc)
	require.NoError(t, err)
	require.Equal(t, IPPortMapping{pod.Status.PodIP: opts.IPs[0].Name}, ports)
	svc.Annotations = map[string]string{util.LogicalRouterAnnotation: "tenant-vpc"}
	vpc, subnet, err = c.getVpcAndSubnetForEndpoints(slices, svc)
	require.NoError(t, err)
	require.Equal(t, "tenant-vpc", vpc)
	require.Equal(t, "customer", subnet)
	ports, err = c.getIPPortMapping(slices, svc, vpc)
	require.NoError(t, err)
	require.Equal(t, IPPortMapping{pod.Status.PodIP: opts.IPs[1].Name}, ports)

	// A static Service has no target to distinguish the two ports.
	slices[0].Endpoints[0].TargetRef = nil
	static := twoInterfaceService(map[string]string{util.LogicalRouterAnnotation: util.DefaultVpc, util.LogicalSwitchAnnotation: util.DefaultSubnet}, nil)
	ports, err = c.getIPPortMapping(slices, static, util.DefaultVpc)
	require.NoError(t, err)
	require.Equal(t, IPPortMapping{pod.Status.PodIP: opts.IPs[0].Name}, ports)
}

func TestServiceHealthCheckUsesRetainedVMPort(t *testing.T) {
	const address = "192.168.1.10"
	pod := twoInterfacePod(address)
	pod.OwnerReferences = []metav1.OwnerReference{{APIVersion: kubevirtv1.SchemeGroupVersion.String(), Kind: util.KindVirtualMachineInstance, Name: "retained"}}
	pod.Annotations[fmt.Sprintf(util.VMAnnotationTemplate, twoInterfaceProvider)] = "wrong-owner"
	ip := endpointAllocation(pod, twoInterfaceProvider, "customer", "")
	ip.Name = ovs.PodNameToPortName("retained", pod.Namespace, twoInterfaceProvider)
	ip.Spec.PodName, ip.Spec.V4IPAddress = "retained", address
	svc := twoInterfaceService(map[string]string{
		util.LogicalRouterAnnotation:    "tenant-vpc",
		util.LogicalSwitchAnnotation:    "customer",
		util.RouterLBRuleVipsAnnotation: "192.0.2.15",
	}, map[string]string{"app": "db"})
	svc.UID, svc.ResourceVersion = "service-uid", "1"
	svc.Spec.Type, svc.Spec.LoadBalancerClass = corev1.ServiceTypeLoadBalancer, new(util.LoadBalancerClass)
	svc.Spec.Ports = []corev1.ServicePort{{Name: "http", Protocol: corev1.ProtocolTCP, Port: 80}}
	svc.Status.Conditions = []metav1.Condition{{
		Type: ovnLbSvcReadyCondition, Status: metav1.ConditionTrue, Reason: reasonOvnLbSvcAllocated,
		Message: "assigned 192.0.2.15 from external network public",
	}}
	svc.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{IP: "192.0.2.15"}}
	opts := twoInterfaceTestOptions(pod)
	opts.IPs = []*fabricv1.IP{ip}
	opts.Services = []*corev1.Service{svc}
	opts.Subnets[1].Labels = ownerLabels("Subnet", pod.Namespace, "second")
	opts.Subnets[1].Annotations = map[string]string{util.HealthCheckSourceAnnotation: "192.168.1.2"}
	opts.Vpcs = []*fabricv1.Vpc{{
		ObjectMeta: metav1.ObjectMeta{Name: "tenant-vpc", Labels: ownerLabels("Network", pod.Namespace, "n")},
		Status:     fabricv1.VpcStatus{TCPLoadBalancer: "tenant-tcp"},
	}}
	fc, err := newFakeControllerWithOptions(t, opts)
	require.NoError(t, err)
	c := fc.fakeController
	c.config.EnableKeepVMIP, c.config.EnableLb, c.config.EnableOvnLbSvc = true, true, true
	startTenants(t, c, pod.Namespace)
	require.NoError(t, c.publicAPI.reader.Create(t.Context(), &netv1.Subnet{ObjectMeta: metav1.ObjectMeta{Namespace: pod.Namespace, Name: "second"}}))
	require.NoError(t, c.ipam.AddOrUpdateSubnet("customer", "192.168.1.0/24", "192.168.1.1", nil))
	slice := sharedParentSlice(svc, map[string]int32{"http": 8080}, pod.Status.PodIP)
	slice.Endpoints[0].TargetRef = &corev1.ObjectReference{Kind: util.KindPod, Name: pod.Name}
	useSharedParentSlices(t, c, slice)

	fc.mockOvnClient.EXPECT().GetLogicalSwitchPort(ip.Name, true).Return(&ovnnb.LogicalSwitchPort{Name: ip.Name}, nil)
	fc.mockOvnClient.EXPECT().LoadBalancerClaimVip("tenant-tcp", "192.0.2.15:80", ovs.LoadBalancerVipClaim{
		Owner: "default/svc", UID: string(svc.UID), Backends: []string{address + ":8080"}, HealthCheck: true,
		IPPortMappings:         map[string]string{address: ip.Name + ":192.168.1.2"},
		HealthCheckExternalIDs: map[string]string{util.SwitchLBRuleSubnet: "customer"},
	}).Return(nil)
	require.NoError(t, c.handleUpdateEndpointSlice("default/svc"))
}

func TestServiceHealthCheckRequiresAllocatedAddresses(t *testing.T) {
	pod := twoInterfacePod("192.168.1.10")
	opts := twoInterfaceTestOptions(pod)
	opts.IPs = []*fabricv1.IP{endpointAllocation(pod, util.OvnProvider, util.DefaultSubnet, pod.Status.PodIP)}
	fc, err := newFakeControllerWithOptions(t, opts)
	require.NoError(t, err)
	c := fc.fakeController
	startTenants(t, c, pod.Namespace)
	svc := twoInterfaceService(nil, map[string]string{"app": "db"})
	slice := twoInterfaceSlice(discoveryv1.AddressTypeIPv4, "192.168.1.10")
	for _, addresses := range [][]string{{"192.168.1.10"}, {pod.Status.PodIP, "192.168.1.10"}} {
		slice.Endpoints[0].Addresses = addresses
		mapping, err := c.getIPPortMapping([]*discoveryv1.EndpointSlice{slice}, svc, util.DefaultVpc)
		require.NoError(t, err)
		require.Empty(t, mapping)
	}
}

func TestStaticServiceHealthCheckSkipsAmbiguousPort(t *testing.T) {
	const address = "192.168.1.10"
	pod := twoInterfacePod(address)
	other := pod.DeepCopy()
	other.Name = "another"
	opts := twoInterfaceTestOptions(pod)
	opts.Pods = append(opts.Pods, other)
	opts.IPs = []*fabricv1.IP{
		endpointAllocation(pod, twoInterfaceProvider, "customer", address),
		endpointAllocation(other, twoInterfaceProvider, "customer", address),
	}
	fc, err := newFakeControllerWithOptions(t, opts)
	require.NoError(t, err)
	c := fc.fakeController
	startTenants(t, c, pod.Namespace)
	slice := twoInterfaceSlice(discoveryv1.AddressTypeIPv4, address)
	slice.Endpoints[0].TargetRef = nil
	ports, err := c.getIPPortMapping([]*discoveryv1.EndpointSlice{slice}, twoInterfaceService(nil, nil), "tenant-vpc")
	require.NoError(t, err)
	require.Empty(t, ports)
}

func TestPlatformServiceEndpointKeepsItsRouter(t *testing.T) {
	pod := twoInterfacePod("192.168.1.10")
	pod.Annotations[util.LogicalRouterAnnotation] = "platform-router"
	pod.Annotations[fmt.Sprintf(util.VMAnnotationTemplate, util.OvnProvider)] = "platform-vm"
	fc, err := newFakeControllerWithOptions(t, twoInterfaceTestOptions(pod))
	require.NoError(t, err)
	c := fc.fakeController
	startTenants(t, c, pod.Namespace)
	c.publicAPI.config = func() netapi.Config { return netapi.Config{PlatformNamespaces: []string{pod.Namespace}} }
	svc := twoInterfaceService(nil, map[string]string{"app": "db"})
	slice := twoInterfaceSlice(discoveryv1.AddressTypeIPv4, pod.Status.PodIP)
	vpc, subnet, err := c.getVpcAndSubnetForEndpoints([]*discoveryv1.EndpointSlice{slice}, svc)
	require.NoError(t, err)
	require.Equal(t, "platform-router", vpc)
	require.Equal(t, util.DefaultSubnet, subnet)
	mapping, err := c.getIPPortMapping([]*discoveryv1.EndpointSlice{slice}, svc, vpc)
	require.NoError(t, err)
	require.Equal(t, IPPortMapping{pod.Status.PodIP: "platform-vm.default"}, mapping)
}
