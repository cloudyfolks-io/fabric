package controller

import (
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
)

func TestReconcileVpcExternalGarp(t *testing.T) {
	tests := []struct {
		name string
		spec fabricv1.VpcSpec
		// want maps each expected switch port to the announce argument.
		want map[string]bool
	}{
		{
			name: "l2 mode announces on the default and every extra external subnet",
			spec: fabricv1.VpcSpec{EnableExternal: true, ExtraExternalSubnets: []string{"provider-public", "provider-services"}},
			want: map[string]bool{
				"external-vpc1":          true,
				"provider-public-vpc1":   true,
				"provider-services-vpc1": true,
			},
		},
		{
			name: "dynamic routing leaves the announcement to BGP",
			spec: fabricv1.VpcSpec{
				EnableExternal:       true,
				EnableBfd:            true,
				ExtraExternalSubnets: []string{"provider-transit"},
				DynamicRouting:       &fabricv1.VpcDynamicRouting{Enabled: true, VrfID: 10},
			},
			want: map[string]bool{
				"external-vpc1":         false,
				"provider-transit-vpc1": false,
			},
		},
		{
			name: "disabled dynamic routing is l2 mode",
			spec: fabricv1.VpcSpec{
				EnableExternal:       true,
				ExtraExternalSubnets: []string{"provider-public"},
				DynamicRouting:       &fabricv1.VpcDynamicRouting{Enabled: false},
			},
			want: map[string]bool{
				"external-vpc1":        true,
				"provider-public-vpc1": true,
			},
		},
		{
			name: "a VPC without external access is not touched",
			spec: fabricv1.VpcSpec{EnableExternal: false},
			want: map[string]bool{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fc := newFakeController(t)
			ctrl := fc.fakeController
			ctrl.config.ExternalGatewaySwitch = "external"
			for lsp, announce := range tt.want {
				fc.mockOvnClient.EXPECT().SetGatewayLogicalSwitchPortGarp(lsp, announce).Return(nil)
			}

			vpc := &fabricv1.Vpc{ObjectMeta: metav1.ObjectMeta{Name: "vpc1"}, Spec: tt.spec}
			require.NoError(t, ctrl.reconcileVpcExternalGarp(vpc))
		})
	}
}
