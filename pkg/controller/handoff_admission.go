package controller

import (
	"fmt"
	"os"
	"slices"

	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/handoff/route"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

// The operator reserves both logical names as well as (provider, VLAN)
// pairs. A second Subnet can refer to the same Vlan, and the same numeric
// tag on an unrelated provider is still an ordinary tenant network.
type handoffAdmission struct {
	provider, edge, transit string
	nextHop                 string
}

func handoffPolicy() handoffAdmission {
	h := handoffAdmission{provider: os.Getenv("FABRIC_HANDOFF_PROVIDER")}
	if h.provider != "" {
		h.edge = os.Getenv("FABRIC_HANDOFF_EDGE_ROUTER")
		h.transit = os.Getenv("FABRIC_HANDOFF_TRANSIT_SWITCH")
		h.nextHop = os.Getenv("FABRIC_HANDOFF_NEXT_HOP")
	}
	return h
}

func (h handoffAdmission) switchReserved(name string) bool {
	return h.provider != "" && route.Reserved(name)
}

func (h handoffAdmission) tagReserved(id int) bool {
	return route.TransitVLAN(h.provider, id) || route.EdgeVLAN(h.provider, id)
}

func (h handoffAdmission) ownsRouter(name string) bool {
	// Fabric switches and routers share a name reservation.
	return h.switchReserved(name)
}

func (h handoffAdmission) checkVpc(vpc *fabricv1.Vpc) error {
	if h.provider == "" {
		return nil
	}
	for _, name := range []string{vpc.Name, vpc.Status.Router} {
		if h.ownsRouter(name) {
			return fmt.Errorf("router %s is reserved for the gateway handoff", name)
		}
	}
	for _, peer := range vpc.Spec.VpcPeerings {
		if peer != nil && h.ownsRouter(peer.RemoteVpc) {
			return fmt.Errorf("peering to handoff router %s is forbidden", peer.RemoteVpc)
		}
	}
	for _, name := range vpc.Spec.ExtraExternalSubnets {
		if route.Isolated(name) {
			return fmt.Errorf("VPC %s cannot attach to handoff switch %s", vpc.Name, name)
		}
	}
	d := vpc.Spec.DynamicRouting
	if d.IsEnabled() && route.Isolated(d.ExternalSubnet) {
		return fmt.Errorf("VPC %s cannot route through handoff switch %s", vpc.Name, d.ExternalSubnet)
	}
	if slices.Contains(vpc.Spec.ExtraExternalSubnets, h.transit) || d.IsEnabled() && d.ExternalSubnet == h.transit {
		// FRR exports this table directly. Connected or static routes would
		// expose internal destinations to the public edge.
		unsafeExport := func(kind fabricv1.RedistributeType) bool {
			return kind != fabricv1.RedistributeNAT && kind != fabricv1.RedistributeLB
		}
		if !vpc.Spec.EnableExternal || !slices.Contains(vpc.Spec.ExtraExternalSubnets, h.transit) ||
			!d.IsEnabled() || d.ExternalSubnet != h.transit || !d.LocalOnly || d.MaintainVrf || d.VrfID == 0 ||
			len(d.Redistribute) == 0 || slices.ContainsFunc(d.Redistribute, unsafeExport) {
			return fmt.Errorf("VPC %s requires local dynamic NAT/LB routing on handoff transit %s", vpc.Name, h.transit)
		}
	}
	return nil
}

func (c *Controller) checkHandoffSubnet(s *fabricv1.Subnet, vlan *fabricv1.Vlan) error {
	h := handoffPolicy()
	if h.provider == "" {
		return nil
	}
	return h.checkSubnet(s, vlan, c.config.ClusterRouter)
}

// Validate both when accepting a Subnet and on the final Vlan informer
// read before changing the localnet. Never provision the DC switch here.
func (h handoffAdmission) checkSubnet(s *fabricv1.Subnet, vlan *fabricv1.Vlan, clusterRouter string) error {
	if h.provider == "" {
		return nil
	}
	if route.Isolated(s.Name) || h.ownsRouter(s.Spec.Vpc) {
		return fmt.Errorf("subnet %s conflicts with the isolated handoff edge", s.Name)
	}
	transit := false
	if vlan != nil {
		if route.EdgeVLAN(vlan.Spec.Provider, vlan.Spec.ID) {
			return fmt.Errorf("edge VLAN %d of provider %s is reserved", vlan.Spec.ID, h.provider)
		}
		transit = route.TransitVLAN(vlan.Spec.Provider, vlan.Spec.ID)
	}
	if transit != (s.Name == h.transit) {
		return fmt.Errorf("only subnet %s can use the handoff transit VLAN on provider %s, and it must use this VLAN", h.transit, h.provider)
	}
	if transit {
		spec := s.Spec
		if (spec.Provider != util.OvnProvider && spec.Provider != h.transit+".kube-system."+util.OvnProvider) ||
			spec.Vpc != clusterRouter || spec.CIDRBlock == "" || spec.Gateway == "" || spec.Gateway != h.nextHop ||
			spec.Default || spec.LogicalGateway || spec.U2OInterconnection || spec.EnableDHCP || spec.EnableIPv6RA ||
			spec.EnableMulticastSnoop || spec.NatOutgoing || spec.Private || len(spec.Acls) != 0 ||
			len(spec.Namespaces)+len(spec.NamespaceSelectors)+len(spec.Vips) != 0 || (spec.EnableLb != nil && *spec.EnableLb) {
			return fmt.Errorf("subnet %s must be a dedicated physical-gateway transit switch", s.Name)
		}
	}
	return nil
}

// Pods (including Multus and IPAM-only delegates) have no router identity.
// The only attachments to the transit are dynamic VPC gateway ports.
func (c *Controller) checkHandoffAttachment(s *fabricv1.Subnet, router string) error {
	h := handoffPolicy()
	if h.provider == "" {
		return nil
	}
	if h.switchReserved(s.Name) {
		if router == "" || router == c.config.ClusterRouter || s.Name != h.transit {
			return fmt.Errorf("handoff switch %s is reserved for dynamic gateway ports", s.Name)
		}
		vpc, err := c.vpcsLister.Get(router)
		if err != nil {
			return err
		}
		if !slices.Contains(vpc.Spec.ExtraExternalSubnets, s.Name) {
			return fmt.Errorf("VPC %s has no configured attachment to %s", router, s.Name)
		}
		if err := h.checkVpc(vpc); err != nil {
			return err
		}
	}
	var vlan *fabricv1.Vlan
	if s.Spec.Vlan != "" {
		var err error
		vlan, err = c.vlansLister.Get(s.Spec.Vlan)
		if err != nil {
			return err
		}
		if vlan.Spec.Provider == "" {
			return fmt.Errorf("provider of VLAN %s is not ready", vlan.Name)
		}
	}
	return h.checkSubnet(s, vlan, c.config.ClusterRouter)
}
