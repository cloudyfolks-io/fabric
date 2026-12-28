package controller

import (
	"fmt"
	"os"
	"strconv"

	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/handoff/route"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

// The operator reserves both logical names as well as (provider, VLAN)
// pairs. A second Subnet can refer to the same Vlan, and the same numeric
// tag on an unrelated provider is still an ordinary tenant network.
type handoffAdmission struct {
	provider, edge, transit, dc string
	transitTag, dcTag           string
}

func handoffPolicy() handoffAdmission {
	h := handoffAdmission{provider: os.Getenv("FABRIC_HANDOFF_PROVIDER")}
	if h.provider != "" {
		h.edge = os.Getenv("FABRIC_HANDOFF_EDGE_ROUTER")
		h.transit = os.Getenv("FABRIC_HANDOFF_TRANSIT_SWITCH")
		h.dc = os.Getenv("FABRIC_HANDOFF_DC_SWITCH")
		if h.dc == "" && h.edge != "" {
			h.dc = h.edge + "-dc"
		}
		h.transitTag = os.Getenv("FABRIC_HANDOFF_TRANSIT_VLAN")
		h.dcTag = os.Getenv("FABRIC_HANDOFF_DC_VLAN")
	}
	return h
}

func (h handoffAdmission) switchReserved(name string) bool {
	return name != "" && (name == h.dc || name == h.transit)
}

func (h handoffAdmission) tagReserved(id int) bool {
	tag := strconv.Itoa(id)
	return tag == h.transitTag || tag == h.dcTag
}

func (h handoffAdmission) ownsRouter(name string) bool {
	return name != "" && name == h.edge
}

func (h handoffAdmission) checkVpc(vpc *fabricv1.Vpc) error {
	if h.provider == "" {
		return nil
	}
	if h.ownsRouter(vpc.Name) || h.ownsRouter(vpc.Status.Router) {
		return fmt.Errorf("router %s is reserved for the gateway handoff", h.edge)
	}
	for _, peer := range vpc.Spec.VpcPeerings {
		if peer != nil && h.ownsRouter(peer.RemoteVpc) {
			return fmt.Errorf("peering to handoff router %s is forbidden", peer.RemoteVpc)
		}
	}
	for _, name := range vpc.Spec.ExtraExternalSubnets {
		if h.switchReserved(name) {
			if _, allowed := route.For(vpc.Name); !allowed || name != h.transit {
				return fmt.Errorf("VPC %s cannot attach to handoff switch %s", vpc.Name, name)
			}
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
	if s.Name == h.dc || h.ownsRouter(s.Spec.Vpc) {
		return fmt.Errorf("subnet %s conflicts with the isolated handoff edge", s.Name)
	}
	transit := false
	if vlan != nil && vlan.Spec.Provider == h.provider {
		tag := strconv.Itoa(vlan.Spec.ID)
		if tag == h.dcTag {
			return fmt.Errorf("DC VLAN %d of provider %s is reserved", vlan.Spec.ID, h.provider)
		}
		transit = tag == h.transitTag
	}
	if transit != (s.Name == h.transit) {
		return fmt.Errorf("only subnet %s can use handoff VLAN %s on provider %s, and it must use this VLAN", h.transit, h.transitTag, h.provider)
	}
	if transit {
		spec := s.Spec
		if spec.Provider != util.OvnProvider || spec.Vpc != clusterRouter || spec.CIDRBlock == "" ||
			spec.Default || spec.LogicalGateway || spec.U2OInterconnection || spec.EnableDHCP || spec.EnableIPv6RA ||
			spec.EnableMulticastSnoop || spec.NatOutgoing || spec.Private || len(spec.Acls) != 0 ||
			len(spec.Namespaces)+len(spec.NamespaceSelectors)+len(spec.Vips) != 0 || (spec.EnableLb != nil && *spec.EnableLb) {
			return fmt.Errorf("subnet %s must be a dedicated physical-gateway transit switch", s.Name)
		}
	}
	return nil
}

// Pods (including Multus and IPAM-only delegates) have no router identity.
// The only attachments to the transit are operator-listed VPC router ports.
func (c *Controller) checkHandoffAttachment(s *fabricv1.Subnet, router string) error {
	h := handoffPolicy()
	if h.provider == "" {
		return nil
	}
	if h.switchReserved(s.Name) {
		if _, ok := route.For(router); !ok || s.Name != h.transit {
			return fmt.Errorf("handoff switch %s is reserved for approved gateway ports", s.Name)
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
