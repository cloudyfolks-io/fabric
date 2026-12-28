package elasticip

import (
	"context"
	"maps"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	"github.com/cloudyfolks-io/fabric/pkg/feature/portforward"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
)

// forwarding is what the port forwards of an ElasticIP become.
type forwarding struct {
	router  string
	transit string
	rules   map[netip.Addr][]portforward.Rule // by external address
}

// forwards resolves every forward. One that cannot be resolved is left out and returned as
// the problem; the others work.
func (r *reconciler) forwards(ctx context.Context, eip *netv1.ElasticIP, external []netip.Addr) (forwarding, error, error) {
	out := forwarding{rules: map[netip.Addr][]portforward.Rule{}}
	var problem error
	for _, forward := range eip.Spec.PortForwards {
		endpoints, err := r.resolve(ctx, eip.Namespace, forward.Target)
		if err != nil {
			if !isProblem(err) {
				return out, nil, err
			}
			problem = err
			continue
		}
		if out.router != "" && out.router != endpoints[0].router {
			return out, nil, refusal(netv1.ReasonInvalid, "the targets of the port forwards are in different Networks")
		}
		out.router = endpoints[0].router
		for _, address := range external {
			if target, ok := sameFamily(endpoints, address); ok {
				out.rules[address] = append(out.rules[address], portforward.Rule{
					Protocol: forward.Protocol, Port: forward.Port, TargetPort: forward.TargetPort, Backend: target.ip,
				})
			}
		}
	}
	return out, problem, nil
}

// serving says whether the router of the forwards has load balancers that carry them: our
// own, or those of the engine that they take over.
func (r *reconciler) serving(owner netapi.Owner, f forwarding) (bool, error) {
	replaces, err := r.engineRules(f)
	if err != nil || len(replaces) != 0 {
		return len(replaces) != 0, err
	}
	router, err := r.deps.NB.GetLogicalRouter(f.router, true)
	if err != nil || router == nil {
		return false, err
	}
	own, err := r.deps.NB.ListLoadBalancers(func(lb *ovnnb.LoadBalancer) bool {
		writer, o, err := netapi.ParseOwner(lb.ExternalIDs[netapi.OwnerKey])
		return err == nil && writer == netapi.WriterPortForward && o.Kind == owner.Kind &&
			o.Namespace == owner.Namespace && o.Name == owner.Name && slices.Contains(router.LoadBalancer, lb.UUID)
	})
	return len(own) != 0, err
}

// engineRules are the load balancers of the engine that already do what the forwards want:
// an OvnDnatRule was one. The library replaces them without cutting a connection.
func (r *reconciler) engineRules(f forwarding) ([]string, error) {
	wanted := map[string]string{}
	for external, rules := range f.rules {
		for _, rule := range rules {
			protocol := strings.ToLower(string(rule.Protocol))
			target := rule.TargetPort
			if target == 0 {
				target = rule.Port
			}
			wanted[protocol+" "+net.JoinHostPort(external.String(), strconv.Itoa(int(rule.Port)))] = net.JoinHostPort(rule.Backend.String(), strconv.Itoa(int(target)))
		}
	}
	router, err := r.deps.NB.GetLogicalRouter(f.router, true)
	if err != nil || router == nil {
		return nil, err
	}
	switches, err := r.deps.NB.ListLogicalSwitch(false, nil)
	if err != nil {
		return nil, err
	}
	lbs, err := r.deps.NB.ListLoadBalancers(func(lb *ovnnb.LoadBalancer) bool {
		if netapi.Owned(lb.ExternalIDs) || len(lb.Vips) == 0 || !slices.Contains(router.LoadBalancer, lb.UUID) {
			return false
		}
		// The load balancers of Services are on switches too.
		if slices.ContainsFunc(switches, func(ls ovnnb.LogicalSwitch) bool { return slices.Contains(ls.LoadBalancer, lb.UUID) }) {
			return false
		}
		protocol := ovnnb.LoadBalancerProtocolTCP
		if lb.Protocol != nil {
			protocol = *lb.Protocol
		}
		return !slices.ContainsFunc(slices.Collect(maps.Keys(lb.Vips)), func(vip string) bool {
			backend, ok := wanted[protocol+" "+vip]
			return !ok || backend != lb.Vips[vip]
		})
	})
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(lbs))
	for _, lb := range lbs {
		names = append(names, lb.Name)
	}
	slices.Sort(names)
	return names, nil
}

func (r *reconciler) applyForwards(owner netapi.Owner, f forwarding, external []netip.Addr) error {
	if len(f.rules) == 0 {
		return r.removeForwards(r.deps.NB, owner)
	}
	replaces, err := r.engineRules(f)
	if err != nil {
		return err
	}
	sync := r.syncForwards
	if f.transit != "" {
		sync = portforward.SyncRouted
	}
	for _, address := range external {
		if err := sync(r.deps.NB, owner, f.router, address, f.rules[address], replaces); err != nil {
			return err
		}
	}
	return nil
}
