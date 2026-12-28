// Package route selects the VPCs included in an operator's handoff.
// Neither a tenant annotation nor a destination address can opt in.
package route

import (
	"os"
	"strings"
)

type Target struct {
	Transit, Previous, NextHop string
}

// For returns the configured target only for explicitly named OVN routers.
// The list is rendered from the same bindings as the gateway configuration.
func For(router string) (Target, bool) {
	if router == "" {
		return Target{}, false
	}
	for name := range strings.SplitSeq(os.Getenv("FABRIC_HANDOFF_ROUTERS"), ",") {
		if name == router {
			return Target{Transit: os.Getenv("FABRIC_HANDOFF_TRANSIT_SWITCH"), Previous: os.Getenv("FABRIC_HANDOFF_PREVIOUS_SWITCH"), NextHop: os.Getenv("FABRIC_HANDOFF_NEXT_HOP")}, true
		}
	}
	return Target{}, false
}

// Reserved identifies operator-only logical switches in the local network.
func Reserved(name string) bool {
	return name != "" && (name == os.Getenv("FABRIC_HANDOFF_TRANSIT_SWITCH") || name == os.Getenv("FABRIC_HANDOFF_DC_SWITCH"))
}
