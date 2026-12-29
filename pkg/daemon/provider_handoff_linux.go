package daemon

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/vishvananda/netlink"
	"k8s.io/apimachinery/pkg/util/validation"

	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/ovs"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

// The same persisted marker is consumed by start-ovs.sh before vswitchd starts.
// It permits the gateway agent to request the VLAN, never to skip its fence.
const handoffDCKey = "fabric-handoff-dc"

type providerHandoff struct {
	provider string
	transit  string
	control  string
	dc       string
	gateway  bool
}

func validHandoffVLAN(value string) bool {
	id, err := strconv.Atoi(value)
	return err == nil && id > 0 && id < 4095 && strconv.Itoa(id) == value
}

func readProviderHandoff(node string) (*providerHandoff, error) {
	h := &providerHandoff{
		provider: os.Getenv("FABRIC_HANDOFF_PROVIDER"),
		transit:  os.Getenv("FABRIC_HANDOFF_TRANSIT_VLAN"),
		control:  os.Getenv("FABRIC_HANDOFF_CONTROL_VLAN"),
		dc:       os.Getenv("FABRIC_HANDOFF_DC_VLAN"),
	}
	gateways := os.Getenv("FABRIC_HANDOFF_GATEWAYS")
	if h.provider == "" && h.transit == "" && h.dc == "" && h.control == "" && gateways == "" {
		return nil, nil
	}
	if len(validation.IsDNS1123Subdomain(h.provider)) > 0 || !validHandoffVLAN(h.transit) || !validHandoffVLAN(h.dc) ||
		!validHandoffVLAN(h.control) || h.transit == h.dc || h.control == h.dc || h.control == h.transit {
		return nil, errors.New("gateway handoff requires a provider and three distinct VLANs in 1..4094")
	}
	for name := range strings.SplitSeq(gateways, ",") {
		if len(validation.IsDNS1123Subdomain(name)) > 0 {
			return nil, fmt.Errorf("invalid gateway handoff node %q", name)
		}
		if name == node {
			h.gateway = true
		}
	}
	return h, nil
}

func (h *providerHandoff) matches(provider string) bool {
	return h != nil && h.provider == provider
}

func (h *providerHandoff) reserved(id int) bool {
	tag := strconv.Itoa(id)
	return tag == h.transit || tag == h.dc
}

func (h *providerHandoff) checkBridgePort(port string) error {
	localnet, err := ovs.Get("Port", port, "external_ids", "ovn-localnet-port", true)
	if err != nil || localnet != "" {
		return err
	}
	tag, err := ovs.Get("Port", port, "tag", "", false)
	if err != nil {
		return err
	}
	mode, err := ovs.Get("Port", port, "vlan_mode", "", false)
	if err != nil {
		return err
	}
	if !validHandoffVLAN(tag) || tag == h.dc || tag == h.transit || tag == h.control || (mode != "[]" && mode != "access") {
		return fmt.Errorf("unmanaged port %s could receive reserved handoff VLANs", port)
	}
	return nil
}

func (h *providerHandoff) checkProvider(pn *fabricv1.ProviderNetwork, nic string, dcClaimed bool) error {
	if dcClaimed {
		return fmt.Errorf("VLAN %s of provider %s is reserved for the DC handoff", h.dc, pn.Name)
	}
	if pn.Spec.ExchangeLinkName || (pn.Spec.AutoCreateVlanSubinterfaces && strings.Contains(nic, ".")) {
		return errors.New("gateway handoff requires a stable, untagged parent interface")
	}
	for _, name := range pn.Spec.VlanInterfaces {
		id, err := util.ExtractVlanIDFromInterface(name)
		if err != nil || h.reserved(id) {
			return fmt.Errorf("invalid or reserved host VLAN interface %q on handoff provider %s", name, pn.Name)
		}
	}

	bridge := util.ExternalBridgeName(h.provider)
	datapath, err := ovs.Get("bridge", bridge, "datapath_type", "", true)
	if err != nil {
		return err
	}
	offload, err := ovs.Get("open", ".", "other_config", "hw-offload", true)
	if err != nil {
		return err
	}
	if (datapath != "" && datapath != "system") || (offload != "" && offload != "false") {
		return errors.New("gateway handoff requires a kernel OVS datapath without hardware offload")
	}
	links, err := netlink.LinkList()
	if err != nil {
		return fmt.Errorf("checking host VLAN interfaces on %s: %w", nic, err)
	}
	return h.checkLinks(links, nic, bridge)
}

// VLAN devices may have arbitrary names and need not be listed in
// spec.vlanInterfaces. On the physical NIC they receive before OVS.
func (h *providerHandoff) checkLinks(links []netlink.Link, nic, bridge string) error {
	parents := make(map[int]bool)
	for _, link := range links {
		if name := link.Attrs().Name; name == nic || name == bridge {
			if _, isVLAN := link.(*netlink.Vlan); isVLAN {
				return fmt.Errorf("gateway handoff cannot use VLAN device %q", name)
			}
			parents[link.Attrs().Index] = true
		}
	}
	for _, link := range links {
		if vlan, ok := link.(*netlink.Vlan); ok && parents[vlan.ParentIndex] && h.reserved(vlan.VlanId) {
			return fmt.Errorf("host VLAN interface %s uses reserved handoff VLAN %d", vlan.Name, vlan.VlanId)
		}
	}
	return nil
}

// Revoke admission on all previously marked uplinks before reconciling the
// single handoff, even on a failed update or a change of NIC. Removing the
// marker and closing the port in one transaction excludes a racing opener.
func closeHandoffUplinks() error {
	ports, err := ovs.Exec("--data=bare", "--no-heading", "--columns=_uuid", "find", "Port", "external_ids:"+handoffDCKey+`!=""`)
	if err != nil {
		return err
	}
	for _, port := range strings.Fields(ports) {
		dc, err := ovs.Get("Port", port, "external_ids", handoffDCKey, false)
		if err != nil {
			return err
		}
		if !validHandoffVLAN(dc) {
			return fmt.Errorf("invalid gateway handoff VLAN %q on port %s", dc, port)
		}
		if _, err := ovs.Exec("wait-until", "Port", port, "external_ids:"+handoffDCKey+"="+dc,
			"--", "add", "Port", port, "trunks", "0",
			"--", "remove", "Port", port, "trunks", dc,
			"--", "remove", "Port", port, "external_ids", handoffDCKey); err != nil {
			return err
		}
	}
	return nil
}

type providerTrunks struct {
	physical, local []string
	flood, dc       string
}

func (h *providerHandoff) trunks(generic []string) providerTrunks {
	// OVS treats an empty trunks set as all VLANs.
	local := []string{"0"}
	for _, tag := range generic {
		if tag != "0" && tag != h.transit && tag != h.dc && tag != h.control {
			local = append(local, tag)
		}
	}
	// Control is a host-only network, with no workload Vlan or localnet.
	if h.gateway {
		local = append(local, h.control)
	}
	ports := providerTrunks{physical: local, local: local, flood: "[]"}
	if h.gateway {
		ports.physical = append(slices.Clone(local), h.transit)
		ports.flood, ports.dc = h.transit, h.dc
	}
	return ports
}

// Constrain LOCAL in the same OVSDB transaction as bridge creation, and
// again in the transaction admitting the physical NIC after any recreation.
func (p providerTrunks) restrictLocal(cmd []string, bridge string) []string {
	if p.local == nil {
		return cmd
	}
	return append(cmd, "--", "set", "Port", bridge, "vlan_mode=trunk", "tag=[]", "trunks="+strings.Join(p.local, ","),
		"--", "set", "Bridge", bridge, "flood_vlans="+p.flood)
}

func (p providerTrunks) addPort(bridge, nic string) []string {
	cmd := []string{
		ovs.MayExist, "add-port", bridge, nic,
		"--", "set", "port", nic, "trunks=" + strings.Join(p.physical, ","), "external_ids:vendor=" + util.VendorTag,
	}
	if p.local == nil {
		return cmd
	}
	cmd = append(cmd, "vlan_mode=trunk", "tag=[]")
	if p.dc != "" {
		cmd = append(cmd, "external_ids:"+handoffDCKey+"="+p.dc)
	} else {
		cmd = append(cmd, "--", "remove", "Port", nic, "external_ids", handoffDCKey)
	}
	return p.restrictLocal(cmd, bridge)
}
