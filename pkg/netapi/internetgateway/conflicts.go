package internetgateway

import (
	"fmt"
	"slices"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
)

// arbitrate decides between the gateways of one namespace, the older one first. A Network
// has one gateway for the whole of it and one for each Subnet that overrides that one, and
// an ElasticIP serves one gateway. It returns those that win, and why gateway does not.
func arbitrate(all []netv1.InternetGateway, gateway *netv1.InternetGateway) ([]netv1.InternetGateway, *netapi.Refusal) {
	sorted := slices.Clone(all)
	slices.SortFunc(sorted, func(a, b netv1.InternetGateway) int {
		if netapi.Older(&a, &b) {
			return -1
		}
		return 1
	})
	var winners []netv1.InternetGateway
	var refusal *netapi.Refusal
	for _, g := range sorted {
		lost := conflictWith(winners, &g)
		if lost == nil {
			winners = append(winners, g)
		}
		if g.Name == gateway.Name {
			refusal = lost
		}
	}
	return winners, refusal
}

func conflictWith(winners []netv1.InternetGateway, g *netv1.InternetGateway) *netapi.Refusal {
	conflict := func(format string, args ...any) *netapi.Refusal {
		return &netapi.Refusal{Reason: netv1.ReasonConflict, Message: fmt.Sprintf(format, args...)}
	}
	for _, w := range winners {
		if w.Spec.ElasticIPRef == g.Spec.ElasticIPRef {
			return conflict("the ElasticIP %s serves the InternetGateway %s", g.Spec.ElasticIPRef.Name, w.Name)
		}
		if w.Spec.NetworkRef != g.Spec.NetworkRef {
			continue
		}
		if len(w.Spec.SubnetRefs) == 0 && len(g.Spec.SubnetRefs) == 0 {
			return conflict("the Network %s has the InternetGateway %s", g.Spec.NetworkRef.Name, w.Name)
		}
		for _, ref := range g.Spec.SubnetRefs {
			if slices.Contains(w.Spec.SubnetRefs, ref) {
				return conflict("the Subnet %s has the InternetGateway %s", ref.Name, w.Name)
			}
		}
	}
	return nil
}
