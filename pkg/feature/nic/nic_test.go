package nic

import (
	"testing"

	"github.com/stretchr/testify/require"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

func TestCheck(t *testing.T) {
	rates := func(ingress, egress int32) netv1.Rates { return netv1.Rates{Ingress: ingress, Egress: egress} }
	subnet := func(def, limit netv1.Rates) *netv1.Bandwidth { return &netv1.Bandwidth{Default: def, Max: limit} }
	for _, tc := range []struct {
		name      string
		bandwidth *netv1.Bandwidth
		requested netv1.Rates
		want      netv1.Rates
		reason    string
	}{
		{name: "nothing asked and nothing set"},
		{name: "the request without a Subnet rule", requested: rates(100, 200), want: rates(100, 200)},
		{name: "the default without a request", bandwidth: subnet(rates(50, 60), rates(0, 0)), want: rates(50, 60)},
		{name: "the request over the default", bandwidth: subnet(rates(50, 60), rates(0, 0)), requested: rates(70, 0), want: rates(70, 60)},
		{name: "the maximum without a request or a default", bandwidth: subnet(rates(0, 0), rates(80, 0)), want: rates(80, 0)},
		{name: "the default is cut to the maximum", bandwidth: subnet(rates(90, 0), rates(80, 0)), want: rates(80, 0)},
		{name: "a request at the maximum", bandwidth: subnet(rates(0, 0), rates(80, 80)), requested: rates(80, 10), want: rates(80, 10)},
		{name: "a request above the maximum", bandwidth: subnet(rates(0, 0), rates(80, 0)), requested: rates(81, 0), reason: netv1.ReasonBandwidthExceeded},
		{name: "an egress request above the maximum", bandwidth: subnet(rates(0, 0), rates(0, 80)), requested: rates(0, 81), reason: netv1.ReasonBandwidthExceeded},
		{name: "no maximum for the other direction", bandwidth: subnet(rates(0, 0), rates(80, 0)), requested: rates(0, 500), want: rates(80, 500)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, refusal := Check(Input{Bandwidth: tc.bandwidth, Requested: tc.requested})
			if tc.reason != "" {
				require.NotNil(t, refusal)
				require.Equal(t, tc.reason, refusal.Reason, refusal.Message)
				return
			}
			require.Nil(t, refusal)
			require.Equal(t, tc.want, got.Effective)
		})
	}
}

func TestCheckPublicIPv6NeedsSecurityGroup(t *testing.T) {
	_, refusal := Check(Input{PublicIPv6: true})
	require.NotNil(t, refusal)
	require.Equal(t, netv1.ReasonSecurityGroupRequired, refusal.Reason)
	_, refusal = Check(Input{PublicIPv6: true, HasSecurityGroup: true})
	require.Nil(t, refusal)
	_, refusal = Check(Input{})
	require.Nil(t, refusal)
}

func TestAnnotationsRemoveWhatDoesNotApply(t *testing.T) {
	got := Annotations(util.OvnProvider, Result{Effective: netv1.Rates{Ingress: 10}})
	require.Equal(t, map[string]any{
		"fabric.cloudyfolks.io/effective_ingress_rate": "10",
		"fabric.cloudyfolks.io/effective_egress_rate":  nil,
	}, got)
}
