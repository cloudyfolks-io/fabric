package route

import "testing"

func TestHandoffNames(t *testing.T) {
	const edge = "public-edge"
	t.Setenv("FABRIC_HANDOFF_EDGE_ROUTER", "")
	t.Setenv("FABRIC_HANDOFF_DC_SWITCH", "")
	t.Setenv("FABRIC_HANDOFF_TRANSIT_SWITCH", "")
	for _, name := range []string{"", edge, edge + "-dc", edge + "-ingress", edge + "-vip-link", edge + "-vip-1", "-vip-1", "-ingress"} {
		if Reserved(name) {
			t.Errorf("disabled handoff reserved %q", name)
		}
	}
	t.Setenv("FABRIC_HANDOFF_EDGE_ROUTER", edge)
	t.Setenv("FABRIC_HANDOFF_TRANSIT_SWITCH", "transit")
	for _, name := range []string{edge, edge + "-dc", edge + "-ingress", edge + "-vip-link", edge + "-vip-1", edge + "-vip-63"} {
		if !Isolated(name) || !Reserved(name) {
			t.Errorf("unprotected name %q", name)
		}
	}
	for i := -1; i < MaxListeners; i++ {
		if name := ServiceSwitch(edge, i); !Reserved(name) {
			t.Errorf("unprotected generated switch %q", name)
		}
	}
	if !Reserved("transit") || Isolated("transit") {
		t.Fatal("transit must allow authorized dynamic attachments only")
	}
	t.Setenv("FABRIC_HANDOFF_DC_SWITCH", "carrier")
	if !Isolated("carrier") {
		t.Fatal("custom DC switch was not protected")
	}
	for _, name := range []string{
		"", "tenant", "private-edge-vip-1", edge + "-dc", edge + "-vip-01", edge + "-vip-0",
		edge + "-vip-64", edge + "-vip-1-other", edge + "-ingress-1", edge + "-vip-marketing",
	} {
		if Reserved(name) {
			t.Errorf("ordinary name %q reserved", name)
		}
	}
}
