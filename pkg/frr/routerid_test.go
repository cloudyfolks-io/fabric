package frr

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

func gatewayNode(name string, annotations map[string]string, addresses ...corev1.NodeAddress) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name, Annotations: annotations},
		Status:     corev1.NodeStatus{Addresses: addresses},
	}
}

func internalIP(ip string) corev1.NodeAddress {
	return corev1.NodeAddress{Type: corev1.NodeInternalIP, Address: ip}
}

func TestRouterIDOfABgpConfIsNotSharedByTheGatewayNodes(t *testing.T) {
	conf := &fabricv1.BgpConf{
		ObjectMeta: metav1.ObjectMeta{Name: "tor"},
		Spec:       fabricv1.BgpConfSpec{RouterID: "10.0.0.11"},
	}
	nodes := []*corev1.Node{
		gatewayNode("gw-0", nil, internalIP("10.0.0.11")),
		gatewayNode("gw-1", nil, internalIP("10.0.0.12")),
		gatewayNode("gw-2", nil, internalIP("10.0.0.13")),
	}

	seen := map[string]string{}
	for _, node := range nodes {
		id, notice, err := nodeRouterID(node, conf)
		if err != nil {
			t.Fatalf("%s: %v", node.Name, err)
		}
		if other, ok := seen[id]; ok {
			t.Fatalf("router id %s is used by %s and %s", id, other, node.Name)
		}
		seen[id] = node.Name
		if node.Name == "gw-0" {
			if id != "10.0.0.11" || notice != "" {
				t.Fatalf("the node that owns spec.routerId must use it without a notice, got %q %q", id, notice)
			}
			continue
		}
		if notice == "" {
			t.Fatalf("%s ignored spec.routerId without a notice", node.Name)
		}
	}
}

func TestNodeRouterID(t *testing.T) {
	tests := []struct {
		name       string
		node       *corev1.Node
		specID     string
		want       string
		wantNotice bool
		wantErr    bool
	}{
		{
			name: "the node address by default",
			node: gatewayNode("gw", nil, internalIP("10.0.0.12")),
			want: "10.0.0.12",
		},
		{
			name: "the IPv4 address of a dual-stack node",
			node: gatewayNode("gw", nil, internalIP("fd00::12"), internalIP("10.0.0.12")),
			want: "10.0.0.12",
		},
		{
			name:   "the annotation wins over spec.routerId and the node address",
			node:   gatewayNode("gw", map[string]string{util.BgpRouterIDAnnotation: " 192.0.2.12 "}, internalIP("10.0.0.12")),
			specID: "10.0.0.12",
			want:   "192.0.2.12",
		},
		{
			name:   "spec.routerId that is another address of the node",
			node:   gatewayNode("gw", nil, internalIP("10.0.0.12"), corev1.NodeAddress{Type: corev1.NodeExternalIP, Address: "198.51.100.12"}),
			specID: "198.51.100.12",
			want:   "198.51.100.12",
		},
		{
			name:       "spec.routerId of another node falls back to the node address",
			node:       gatewayNode("gw", nil, internalIP("10.0.0.12")),
			specID:     "10.255.0.1",
			want:       "10.0.0.12",
			wantNotice: true,
		},
		{
			name:    "spec.routerId of another node on a node without an IPv4 address",
			node:    gatewayNode("gw", nil, internalIP("fd00::12")),
			specID:  "10.255.0.1",
			wantErr: true,
		},
		{
			name:    "no IPv4 address and no annotation",
			node:    gatewayNode("gw", nil, internalIP("fd00::12")),
			wantErr: true,
		},
		{
			name: "the annotation on a node without an IPv4 address",
			node: gatewayNode("gw", map[string]string{util.BgpRouterIDAnnotation: "192.0.2.12"}, internalIP("fd00::12")),
			want: "192.0.2.12",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			conf := &fabricv1.BgpConf{ObjectMeta: metav1.ObjectMeta{Name: "tor"}, Spec: fabricv1.BgpConfSpec{RouterID: tt.specID}}
			id, notice, err := nodeRouterID(tt.node, conf)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("expected an error, got %q", id)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if id != tt.want {
				t.Fatalf("router id %q, want %q", id, tt.want)
			}
			if (notice != "") != tt.wantNotice {
				t.Fatalf("notice %q, want one: %v", notice, tt.wantNotice)
			}
		})
	}
}

func TestWithNotice(t *testing.T) {
	cases := []struct {
		state, message, notice, want string
	}{
		{fabricv1.BgpNodeStateApplied, "", "", ""},
		{fabricv1.BgpNodeStateApplied, "", "n", "n"},
		{fabricv1.BgpNodeStatePending, "waiting", "n", "waiting; n"},
		{fabricv1.BgpNodeStateFailed, "reload failed", "n", "reload failed"},
	}
	for _, c := range cases {
		if got := withNotice(c.state, c.message, c.notice); got != c.want {
			t.Errorf("withNotice(%q, %q, %q) = %q, want %q", c.state, c.message, c.notice, got, c.want)
		}
	}
}
