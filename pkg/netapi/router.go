package netapi

import (
	"context"
	"net/netip"
	"slices"
	"strings"
	"sync"

	"sigs.k8s.io/controller-runtime/pkg/client"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
)

// RouterParts is what a controller adds to the Vpc record of a Network. Only the Network
// controller writes that record.
type RouterParts struct {
	StaticRoutes    []fabricv1.StaticRoute
	PolicyRoutes    []fabricv1.PolicyRoute
	Peerings        []fabricv1.VpcPeering
	ExternalSubnets []string
	DynamicRouting  *fabricv1.VpcDynamicRouting
	// Egress is a value of NetworkStatus.Egress, or empty.
	Egress string
}

// Contributor returns the parts for one Network.
type Contributor func(context.Context, client.Reader, *netv1.Network) (RouterParts, error)

// Contribution is a registered Contributor. A change of an object of a trigger kind makes
// the Network controller look again.
type Contribution struct {
	Name     string
	Parts    Contributor
	Triggers []client.Object
}

var (
	contributionsMu sync.Mutex
	contributions   = map[string]Contribution{}
)

// RegisterContributor adds or replaces the contributor of this name.
func RegisterContributor(name string, f Contributor, triggers ...client.Object) {
	contributionsMu.Lock()
	defer contributionsMu.Unlock()
	contributions[name] = Contribution{Name: name, Parts: f, Triggers: triggers}
}

// Contributions returns the contributors by name, so that they merge in a stable order.
func Contributions() []Contribution {
	contributionsMu.Lock()
	defer contributionsMu.Unlock()
	out := make([]Contribution, 0, len(contributions))
	for _, c := range contributions {
		out = append(out, c)
	}
	slices.SortFunc(out, func(a, b Contribution) int { return strings.Compare(a.Name, b.Name) })
	return out
}

// RouterPorts attaches routers to external networks.
type RouterPorts interface {
	EnsureRouter(router string, owner Owner) error
	DeleteRouter(router string, owner Owner) error
	// AttachExternal returns the port "<router>-<switch>" and its addresses, and elects
	// the gateway chassis.
	AttachExternal(router, externalNetwork string) (port string, addrs []netip.Addr, err error)
	DetachExternal(router, externalNetwork string) error
	// Announce makes a NAT address of the router reachable from outside, by L2 or BGP as
	// the ExternalNetwork says.
	Announce(router, externalNetwork string, address netip.Addr) error
}

// DefaultRouteThroughPeering says whether the router leaves through one of its peerings.
func DefaultRouteThroughPeering(vpc *fabricv1.Vpc) bool {
	return slices.ContainsFunc(vpc.Spec.StaticRoutes, func(r *fabricv1.StaticRoute) bool {
		if r == nil || r.RouteTable != "" || (r.CIDR != "0.0.0.0/0" && r.CIDR != "::/0") {
			return false
		}
		hop, err := netip.ParseAddr(r.NextHopIP)
		return err == nil && slices.ContainsFunc(vpc.Spec.VpcPeerings, func(p *fabricv1.VpcPeering) bool {
			if p == nil {
				return false
			}
			link, err := netip.ParsePrefix(p.LocalConnectIP)
			return err == nil && link.Masked().Contains(hop)
		})
	})
}

// AnnotationDefaultBinding says on a Subnet record that the binding of the namespace of its
// Subnet is that of spec.default, so that it goes with the field. A binding that somebody
// else made stays.
const AnnotationDefaultBinding = "network.cloudyfolks.io/default-binding"

// DefaultBinding says whether the record binds the namespace by spec.default of its Subnet.
// Such a binding needs no entry in spec.namespaces of the Vpc record: the Subnet may be on
// the Network already, and it binds only its own namespace.
func DefaultBinding(record *fabricv1.Subnet, namespace string) bool {
	return record.Annotations[AnnotationDefaultBinding] == "true" && record.Labels[netv1.LabelOwnerNamespace] == namespace
}
