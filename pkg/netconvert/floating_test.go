package netconvert

import (
	"maps"
	"testing"

	"github.com/stretchr/testify/require"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

func TestConvertedNetworkSeedsOnlyAcceptedRanges(t *testing.T) {
	p := convert(t, Options{})
	n := find[*netv1.Network](t, p, mainVpc)
	require.NotEmpty(t, n.Spec.CIDRs)
	require.Equal(t, n.Spec.CIDRs, n.Status.AcceptedCIDRs)
	p = convert(t, Options{Config: map[string]string{"reserved-cidrs": "10.1.0.0/24"}})
	require.NotEmpty(t, blocked(p, ref("Vpc", mainVpc)))
	require.Empty(t, find[*netv1.Network](t, p, mainVpc).Status.AcceptedCIDRs)
}

func TestFloatingIPConversionProtectsTheOriginalRow(t *testing.T) {
	vip := engine("Vip", "internal", obj{"subnet": web})
	vip["status"] = obj{"v4ip": "10.1.0.22"}
	ip := engine("IP", "nic", obj{"subnet": web, "v4IpAddress": "10.1.0.21", "podName": "web-1", "namespace": tenantA})
	for _, tc := range []struct {
		name, logical string
		spec, record  obj
	}{
		{"explicit", "10.1.0.20", obj{"vpc": mainVpc, "v4Ip": "10.1.0.20"}, nil},
		{"status", "10.1.0.20", obj{}, nil},
		{"IP overrides explicit", "10.1.0.21", obj{"ipName": "nic", "vpc": "other", "v4Ip": "10.2.0.4"}, ip},
		{"Vip overrides explicit", "10.1.0.22", obj{"ipType": util.Vip, "ipName": "internal", "vpc": "other", "v4Ip": "10.2.0.4"}, vip},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.spec["ovnEip"] = "web-ip"
			fip := engine("OvnFip", "web-fip", tc.spec)
			fip["status"] = obj{"ready": true, "vpc": mainVpc, "v4Ip": tc.logical, "v4Eip": "203.0.113.20"}
			objects := []obj{fip}
			if tc.record != nil {
				objects = append(objects, tc.record)
			}
			p := convert(t, Options{}, objects...)
			require.Empty(t, blocked(p, ref("OvnFip", "web-fip")))
			e := find[*netv1.ElasticIP](t, p, "web-ip")
			require.Contains(t, e.Finalizers, netv1.Finalizer)
			require.Equal(t, &netv1.LegacyFIP{Router: mainVpc, LogicalIP: tc.logical, ExternalIP: "203.0.113.20"}, e.Status.LegacyFIP)
			require.NotNil(t, e.Spec.Target)
			require.Equal(t, tc.logical, e.Spec.Target.Address)
			require.Nil(t, find[*netv1.ElasticIP](t, p, "out-ip").Status.LegacyFIP)
		})
	}
}

func TestFloatingIPRejectsAWorkloadFromAnotherNamespaceOnASharedSubnet(t *testing.T) {
	for _, ns := range []string{"t-bbbbbbbbbb", ""} {
		record := engine("IP", "nic", obj{"subnet": web, "v4IpAddress": "10.1.0.21", "podName": "web-1", "namespace": ns})
		fip := engine("OvnFip", "web-fip", obj{"ovnEip": "web-ip", "ipName": "nic"})
		// The dump already contains a Pod named web-1 in the owner namespace.
		vpc := engine("Vpc", mainVpc, obj{"namespaces": []string{tenantA}})
		p := convert(t, Options{}, record, fip, vpc)
		require.Contains(t, blocked(p, ref("OvnFip", "web-fip")), "must belong to namespace "+tenantA)
		e := find[*netv1.ElasticIP](t, p, "web-ip")
		require.Nil(t, e.Spec.Target)
		require.Nil(t, e.Status.LegacyFIP)
	}
}

func TestFloatingIPRefusesUnprovenTranslations(t *testing.T) {
	for _, tc := range []struct {
		name         string
		status, more obj
	}{
		{"wrong router", obj{"vpc": "other"}, nil},
		{"wrong external", obj{"v4Eip": "203.0.113.77"}, nil},
		{"wrong logical", obj{"v4Ip": "10.1.0.55"}, nil},
		{"incomplete", obj{"ready": true, "v4Eip": "203.0.113.20"}, nil},
		{"IPv6", obj{"v6Ip": "fd00::7", "v6Eip": "2001:db8::4"}, nil},
		{"missing record", nil, obj{"ipName": "gone"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec := obj{"ovnEip": "web-ip", "vpc": mainVpc, "v4Ip": "10.1.0.20"}
			maps.Copy(spec, tc.more)
			fip := engine("OvnFip", "web-fip", spec)
			fip["status"] = tc.status
			p := convert(t, Options{Overrides: Overrides{Namespaces: map[string]string{"OvnEip/web-ip": tenantA}}}, fip)
			require.NotEmpty(t, blocked(p, ref("OvnFip", "web-fip")))
			e := find[*netv1.ElasticIP](t, p, "web-ip")
			require.Contains(t, e.Finalizers, netv1.Finalizer)
			require.Nil(t, e.Status.LegacyFIP)
			require.Nil(t, e.Spec.Target)
		})
	}
}
