package externalnetwork

import (
	"net/netip"
	"slices"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
)

// ranges are the addresses of an ExternalNetwork, in the form of a Subnet record.
type ranges struct {
	cidr     string
	gateway  string
	excluded []string
	prefixes []netip.Prefix
}

func rangesOf(spec *netv1.ExternalNetworkSpec) (ranges, error) {
	var out ranges
	for _, c := range spec.CIDRs {
		prefix, err := netip.ParsePrefix(c)
		if err != nil {
			return out, refuse(netv1.ReasonInvalid, "invalid range %s", c)
		}
		out.prefixes = append(out.prefixes, prefix)
	}
	// A Subnet record has IPv4 first.
	slices.SortFunc(out.prefixes, func(a, b netip.Prefix) int { return a.Addr().BitLen() - b.Addr().BitLen() })

	var cidrs, gateways []string
	for i, prefix := range out.prefixes {
		if i > 0 && out.prefixes[i-1].Addr().BitLen() == prefix.Addr().BitLen() {
			return out, refuse(netv1.ReasonUnsupported, "cidrs takes one range per address family")
		}
		gateway := prefix.Masked().Addr().Next()
		for _, g := range spec.Gateways {
			if addr, err := netip.ParseAddr(g); err == nil && prefix.Contains(addr) {
				gateway = addr
			}
		}
		cidrs = append(cidrs, prefix.String())
		gateways = append(gateways, gateway.String())
	}
	out.cidr, out.gateway = strings.Join(cidrs, ","), strings.Join(gateways, ",")
	excluded, err := excludeList(append(slices.Clone(gateways), spec.ExcludeIPs...))
	out.excluded = excluded
	return out, err
}

type addressRange struct{ first, last netip.Addr }

// excludeList writes addresses and ranges a..b as the engine does: overlapping ones
// merged and the list sorted as text. Else the engine would rewrite the record.
func excludeList(entries []string) ([]string, error) {
	parsed := make([]addressRange, len(entries))
	for i, entry := range entries {
		low, high, isRange := strings.Cut(entry, "..")
		if !isRange {
			high = low
		}
		first, errFirst := netip.ParseAddr(low)
		last, errLast := netip.ParseAddr(high)
		if errFirst != nil || errLast != nil || first.BitLen() != last.BitLen() || last.Less(first) {
			return nil, refuse(netv1.ReasonInvalid, "invalid excludeIPs entry %s", entry)
		}
		parsed[i] = addressRange{first, last}
	}
	slices.SortFunc(parsed, func(a, b addressRange) int { return a.first.Compare(b.first) })
	var merged []addressRange
	for _, r := range parsed {
		if n := len(merged); n != 0 && !merged[n-1].last.Less(r.first) {
			if merged[n-1].last.Less(r.last) {
				merged[n-1].last = r.last
			}
			continue
		}
		merged = append(merged, r)
	}
	out := make([]string, len(merged))
	for i, r := range merged {
		out[i] = r.first.String()
		if r.first != r.last {
			out[i] += ".." + r.last.String()
		}
	}
	slices.Sort(out)
	return out, nil
}

func (r ranges) overlaps(cidrs []string) bool {
	return slices.ContainsFunc(cidrs, func(c string) bool {
		other, err := netip.ParsePrefix(c)
		return err == nil && slices.ContainsFunc(r.prefixes, other.Overlaps)
	})
}

// subnet is the record. Without a Vlan it is a pool of the overlay, announced by BGP.
// Rules between the members of a shared services network are not written here: their
// controller has them.
func (r ranges) subnet(name string, vlan *fabricv1.Vlan) *fabricv1.Subnet {
	spec := fabricv1.SubnetSpec{
		CIDRBlock:           r.cidr,
		Gateway:             r.gateway,
		ExcludeIps:          r.excluded,
		GatewayType:         fabricv1.GWDistributedType,
		DisableGatewayCheck: true,
	}
	if vlan != nil {
		spec.Vlan = vlan.Name
	}
	return &fabricv1.Subnet{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: spec}
}
