package translate

import (
	"cmp"
	"maps"
	"slices"
	"strings"
	"unicode/utf8"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"

	gatewayapi "github.com/cloudyfolks-io/fabric/pkg/gateway"
	"github.com/cloudyfolks-io/fabric/pkg/gateway/ir"
)

// firstBind is the lowest port that Envoy listens on.
const firstBind = 10000

type gatewayPort struct {
	gateway types.NamespacedName
	port    int32
}

func (t *translation) config() ir.Config {
	cfg := ir.Config{}
	ports := map[gatewayPort][]*listener{}
	for _, g := range t.served {
		for _, l := range g.listeners {
			if l.programmed() {
				key := gatewayPort{g.name, l.Port}
				ports[key] = append(ports[key], l)
			}
		}
	}
	keys := slices.SortedFunc(maps.Keys(ports), func(a, b gatewayPort) int {
		return cmp.Or(cmp.Compare(a.gateway.String(), b.gateway.String()), cmp.Compare(a.port, b.port))
	})
	binds := t.binds(keys)
	for _, key := range keys {
		cfg.Listeners = append(cfg.Listeners, ir.Listener{
			Gateway: key.gateway,
			Port:    key.port,
			Bind:    binds[key],
			TLS:     string(ports[key][0].Protocol) == "HTTPS",
			Hosts:   virtualHosts(ports[key]),
		})
	}
	secrets, clusters := map[string]bool{}, map[string]bool{}
	for _, l := range cfg.Listeners {
		for _, h := range l.Hosts {
			for _, s := range h.SecretNames {
				secrets[s] = true
			}
			for _, r := range h.Routes {
				for _, b := range r.Backends {
					clusters[b.Cluster] = true
				}
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(clusters)) {
		cfg.Clusters = append(cfg.Clusters, t.clusters[name])
	}
	for _, name := range slices.Sorted(maps.Keys(secrets)) {
		cfg.Secrets = append(cfg.Secrets, t.usedCerts[name])
	}
	t.status.Backends = slices.SortedFunc(maps.Keys(t.backends), func(a, b BackendKey) int {
		return cmp.Or(cmp.Compare(a.Namespace, b.Namespace), cmp.Compare(a.Service, b.Service), cmp.Compare(a.Port, b.Port))
	})
	return cfg
}

// binds keeps the port of Envoy that the Service of a Gateway already sends a port to, so that
// a restart moves nothing. Only Services beside Envoy count.
func (t *translation) binds(keys []gatewayPort) map[gatewayPort]int32 {
	current := map[string]map[int32]int32{}
	taken := map[int32]bool{}
	for _, s := range byAge(t.in.Services) {
		owner := s.Labels[gatewayapi.ManagedByLabel]
		if s.Namespace != gatewayapi.Namespace || owner == "" {
			continue
		}
		if current[owner] == nil {
			current[owner] = map[int32]int32{}
		}
		for _, p := range s.Spec.Ports {
			current[owner][p.Port] = targetPort(p)
			taken[targetPort(p)] = true
		}
	}
	out := map[gatewayPort]int32{}
	used := map[int32]bool{}
	for _, k := range keys {
		bind := current[gatewayapi.ServiceLabelValue(k.gateway.Namespace, k.gateway.Name)][k.port]
		if bind >= firstBind && !used[bind] {
			out[k], used[bind] = bind, true
		}
	}
	next := int32(firstBind)
	for _, k := range keys {
		if _, ok := out[k]; ok {
			continue
		}
		for taken[next] || used[next] {
			next++
		}
		out[k], used[next] = next, true
	}
	return out
}

func targetPort(p corev1.ServicePort) int32 { return p.TargetPort.IntVal }

// hostRank orders hostnames from the most specific to the least: an exact name before a
// wildcard, a longer one before a shorter one.
func hostRank(host string) (int, int) {
	exact := 0
	if host != "" && !strings.HasPrefix(host, "*") {
		exact = utf8.RuneCountInString(host)
	}
	return exact, utf8.RuneCountInString(host)
}

func compareHosts(a, b string) int {
	aExact, aAll := hostRank(a)
	bExact, bAll := hostRank(b)
	return cmp.Or(cmp.Compare(bExact, aExact), cmp.Compare(bAll, aAll))
}

// virtualHosts builds the hosts of one port. A name belongs to the most specific listener that
// covers it, and only the routes of that listener serve it.
func virtualHosts(listeners []*listener) []ir.VirtualHost {
	owner := func(host string) *listener {
		var best *listener
		for _, l := range listeners {
			if covers(l.host, host) && (best == nil || compareHosts(l.host, best.host) < 0) {
				best = l
			}
		}
		return best
	}
	hosts := map[string]*listener{}
	for _, l := range listeners {
		hosts[l.host] = l
		for _, a := range l.routes {
			for _, h := range a.hosts {
				if owner(h.served) == l {
					hosts[h.served] = l
				}
			}
		}
	}
	out := make([]ir.VirtualHost, 0, len(hosts))
	for _, host := range slices.Sorted(maps.Keys(hosts)) {
		l := hosts[host]
		out = append(out, ir.VirtualHost{Hostname: host, SecretNames: l.secrets, Routes: hostRoutes(l, host)})
	}
	return out
}

type placed struct {
	written string // the hostname of the HTTPRoute that brought the rule here
	route   *compiled
	index   int
}

func hostRoutes(l *listener, host string) []ir.Route {
	var all []placed
	for _, a := range l.routes {
		var written []string
		for _, h := range a.hosts {
			if covers(h.served, host) {
				written = append(written, h.written)
			}
		}
		if len(written) == 0 {
			continue
		}
		best := slices.MinFunc(written, compareHosts)
		for i := range a.route.routes {
			all = append(all, placed{written: best, route: a.route, index: i})
		}
	}
	slices.SortFunc(all, comparePlaced)
	var out []ir.Route
	for _, p := range all {
		out = append(out, atListener(p.route.routes[p.index], l))
	}
	return out
}

// comparePlaced is the precedence of the specification.
func comparePlaced(a, b placed) int {
	x, y := a.route.routes[a.index].Match, b.route.routes[b.index].Match
	return cmp.Or(
		compareHosts(a.written, b.written),
		cmp.Compare(pathRank(y), pathRank(x)),
		cmp.Compare(len(y.PathPrefix), len(x.PathPrefix)),
		cmp.Compare(min(len(y.Method), 1), min(len(x.Method), 1)),
		cmp.Compare(len(y.Headers), len(x.Headers)),
		cmp.Compare(len(y.QueryParams), len(x.QueryParams)),
		compareAge(a.route.object, b.route.object),
		cmp.Compare(a.index, b.index),
	)
}

func pathRank(m ir.Match) int {
	switch {
	case m.PathExact != "":
		return 2
	case m.PathRegex != "":
		return 1
	}
	return 0
}
