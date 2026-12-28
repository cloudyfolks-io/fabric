// Package route identifies the operator's gateway networks. The transit is
// the existing BGP carrier, shared by dynamically provisioned VPC routers.
package route

import (
	"os"
	"strconv"
)

func Enabled() bool {
	return os.Getenv("FABRIC_HANDOFF_TRANSIT_SWITCH") != ""
}

func IsTransit(name string) bool {
	return name != "" && name == os.Getenv("FABRIC_HANDOFF_TRANSIT_SWITCH")
}

// Reserved switches are unavailable for ordinary workload attachments.
func Reserved(name string) bool {
	return IsTransit(name) || name != "" && name == os.Getenv("FABRIC_HANDOFF_DC_SWITCH")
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
