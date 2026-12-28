// Package route identifies the operator's gateway networks. The transit is
// the existing BGP carrier, shared by dynamically provisioned VPC routers.
package route

import (
	"os"
	"strconv"
	"strings"
)

// A service /24 contains the router link and up to 63 listener /30s.
const MaxListeners = 63

func ServiceRouter(edge string) string { return edge + "-ingress" }

// ServiceSwitch uses the edge's chassis order. Index -1 joins the routers.
func ServiceSwitch(edge string, index int) string {
	if index < 0 {
		return edge + "-vip-link"
	}
	return edge + "-vip-" + strconv.Itoa(index+1)
}

func Enabled() bool {
	return os.Getenv("FABRIC_HANDOFF_TRANSIT_SWITCH") != ""
}

func IsTransit(name string) bool {
	return name != "" && name == os.Getenv("FABRIC_HANDOFF_TRANSIT_SWITCH")
}

// EdgeName identifies both routers and the internal service switches.
// Reserve the entire listener range before expanding the chassis set.
func EdgeName(edge, name string) bool {
	if edge == "" {
		return false
	}
	if name == edge || name == ServiceRouter(edge) || name == ServiceSwitch(edge, -1) {
		return true
	}
	suffix, ok := strings.CutPrefix(name, edge+"-vip-")
	if !ok {
		return false
	}
	n, err := strconv.Atoi(suffix)
	return err == nil && n > 0 && n <= MaxListeners && name == ServiceSwitch(edge, n-1)
}

// Isolated names belong exclusively to the handoff.
func Isolated(name string) bool {
	edge, dc := os.Getenv("FABRIC_HANDOFF_EDGE_ROUTER"), os.Getenv("FABRIC_HANDOFF_DC_SWITCH")
	if dc == "" && edge != "" {
		dc = edge + "-dc"
	}
	return name != "" && (name == dc || EdgeName(edge, name))
}

// Reserved router and switch names are unavailable for ordinary workloads.
// Only the transit allows a dynamic VPC attachment.
func Reserved(name string) bool {
	return IsTransit(name) || Isolated(name)
}

func TransitTag(id int) bool {
	return strconv.Itoa(id) == os.Getenv("FABRIC_HANDOFF_TRANSIT_VLAN")
}

func TransitVLAN(provider string, id int) bool {
	return provider != "" && provider == os.Getenv("FABRIC_HANDOFF_PROVIDER") && TransitTag(id)
}

// EdgeVLAN covers both the DC handoff and the dedicated BGP/BFD control link.
func EdgeVLAN(provider string, id int) bool {
	if provider == "" || provider != os.Getenv("FABRIC_HANDOFF_PROVIDER") {
		return false
	}
	tag := strconv.Itoa(id)
	return tag == os.Getenv("FABRIC_HANDOFF_DC_VLAN") || tag == os.Getenv("FABRIC_HANDOFF_CONTROL_VLAN")
}
