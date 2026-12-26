package netconvert

import (
	"testing"

	"github.com/stretchr/testify/require"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
)

func TestTransitGatewayChecksTheSpokesSNATCoveragePerAddress(t *testing.T) {
	const object = "fabric.cloudyfolks.io/OvnEip hub-ip snat"
	rule := func(name, eip, cidr string) obj {
		return engine("OvnSnatRule", name, obj{"ovnEip": eip, "vpc": "hub", "v4IpCidr": cidr})
	}
	first := rule("hub-spoke-c", "hub-ip", "10.53.0.0/25")
	for _, tt := range []struct {
		name    string
		rules   []obj
		missing string
	}{
		{"lower half", []obj{first}, "10.53.0.128/25"},
		{"overlap leaves a gap", []obj{first, rule("overlap", "hub-ip", "10.53.0.64/26")}, "10.53.0.128/25"},
		{"two halves", []obj{first, rule("upper", "hub-ip", "10.53.0.128/25")}, ""},
		{"different addresses", []obj{
			first, rule("upper", "other-ip", "10.53.0.128/25"),
			engine("OvnEip", "other-ip", obj{"externalSubnet": "public", "v4Ip": "203.0.113.49", "type": "nat"}),
		}, "10.53.0.128/25"},
		{"containing source", []obj{rule("hub-spoke-c", "hub-ip", "10.53.0.0/16")}, ""},
		{"all IPv4 sources", []obj{rule("hub-spoke-c", "hub-ip", "0.0.0.0/0")}, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p := convert(t, Options{}, hubAndSpokes(tt.rules...)...)
			if tt.missing != "" {
				require.Contains(t, blocked(p, object), tt.missing)
				require.NotContains(t, names(t, p), "InternetGateway platform/hub-ip")
				return
			}
			require.Empty(t, blocked(p, object))
			require.Empty(t, find[*netv1.InternetGateway](t, p, "hub-ip").Spec.SubnetRefs)
			for _, finding := range p.Report.Skipped {
				if finding.Object == object {
					require.NotContains(t, finding.Reason, "10.53.0.0/24")
				}
			}
		})
	}
}

func TestSubnetGatewayDoesNotTranslateSpokes(t *testing.T) {
	local := engine("OvnSnatRule", "hub-spoke-c", obj{"ovnEip": "hub-ip", "vpc": "hub", "vpcSubnet": "hub-subnet"})
	p := convert(t, Options{}, hubAndSpokes(local)...)
	require.Empty(t, blocked(p, "fabric.cloudyfolks.io/OvnEip hub-ip snat"))
	require.Equal(t, []netv1.LocalRef{{Name: "hub-subnet"}}, find[*netv1.InternetGateway](t, p, "hub-ip").Spec.SubnetRefs)
}

func TestConversionBlocksLegacySwitchPortEIP(t *testing.T) {
	eip := engine("OvnEip", "bfd-port", obj{"externalSubnet": "public", "v4Ip": "203.0.113.41", "type": "lsp"})
	p := convert(t, Options{}, eip)
	require.Contains(t, blocked(p, "fabric.cloudyfolks.io/OvnEip bfd-port"), "lsp")
}
