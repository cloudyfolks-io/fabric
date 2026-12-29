package daemon

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/vishvananda/netlink"

	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/ovs"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

func testProviderHandoff(t *testing.T, node string) *providerHandoff {
	t.Helper()
	t.Setenv("FABRIC_HANDOFF_PROVIDER", "public")
	t.Setenv("FABRIC_HANDOFF_DC_VLAN", "101")
	t.Setenv("FABRIC_HANDOFF_TRANSIT_VLAN", "31")
	t.Setenv("FABRIC_HANDOFF_CONTROL_VLAN", "30")
	t.Setenv("FABRIC_HANDOFF_GATEWAYS", "gw1,gw2")
	h, err := readProviderHandoff(node)
	require.NoError(t, err)
	require.True(t, h.matches("public"))
	require.False(t, h.matches("private"))
	return h
}

func TestProviderHandoffDisabled(t *testing.T) {
	for _, key := range []string{"PROVIDER", "DC_VLAN", "TRANSIT_VLAN", "CONTROL_VLAN", "GATEWAYS"} {
		t.Setenv("FABRIC_HANDOFF_"+key, "")
	}
	h, err := readProviderHandoff("gw1")
	require.NoError(t, err)
	require.False(t, h.matches("public"))
	p := providerTrunks{physical: []string{"0", "31", "101"}}
	require.Equal(t, []string{"add-br", "br-public"}, p.restrictLocal([]string{"add-br", "br-public"}, "br-public"))
	require.Equal(t, []string{
		ovs.MayExist, "add-port", "br-public", "bond0",
		"--", "set", "port", "bond0", "trunks=0,31,101", "external_ids:vendor=" + util.VendorTag,
	}, p.addPort("br-public", "bond0"))
}

func TestProviderHandoffRejectsIncompleteSettings(t *testing.T) {
	testProviderHandoff(t, "gw1")
	for _, tc := range [][2]string{
		{"CONTROL_VLAN", "31"},
		{"CONTROL_VLAN", "101"},
		{"CONTROL_VLAN", ""},
		{"PROVIDER", ""},
		{"GATEWAYS", ""},
		{"GATEWAYS", "gw1,,gw2"},
		{"TRANSIT_VLAN", "101"},
		{"TRANSIT_VLAN", "0"},
		{"DC_VLAN", "4095"},
		{"DC_VLAN", "12,31"},
		{"DC_VLAN", "031"},
		{"DC_VLAN", "-3"},
	} {
		t.Run(tc[0]+tc[1], func(t *testing.T) {
			t.Setenv("FABRIC_HANDOFF_"+tc[0], tc[1])
			_, err := readProviderHandoff("gw1")
			require.Error(t, err)
		})
	}
}

func TestProviderHandoffTrunks(t *testing.T) {
	h := testProviderHandoff(t, "gw2")
	for _, tags := range [][]string{{"0", "20"}, {"0", "20", "30"}, {"0", "20", "30", "31", "101"}} {
		p := h.trunks(tags)
		guard := []string{
			"--", "set", "Port", "br-public", "vlan_mode=trunk", "tag=[]", "trunks=0,20,30",
			"--", "set", "Bridge", "br-public", "flood_vlans=31",
		}
		require.Equal(t, guard, p.restrictLocal(nil, "br-public"))
		require.Equal(t, append([]string{
			ovs.MayExist, "add-port", "br-public", "bond0",
			"--", "set", "port", "bond0", "trunks=0,20,30,31", "external_ids:vendor=" + util.VendorTag,
			"vlan_mode=trunk", "tag=[]", "external_ids:fabric-handoff-dc=101",
		}, guard...), p.addPort("br-public", "bond0"))
	}
	compute := testProviderHandoff(t, "gw22")
	p := compute.trunks([]string{"30", "31", "101"})
	require.Equal(t, []string{"0"}, p.local)
	require.Equal(t, []string{"0"}, p.physical)
	cmd := strings.Join(p.addPort("br-public", "bond0"), " ")
	require.NotContains(t, cmd, "101")
	require.NotContains(t, cmd, "31")
	require.Contains(t, cmd, "remove Port bond0 external_ids fabric-handoff-dc")
	require.Contains(t, cmd, "flood_vlans=[]")
}

func TestProviderHandoffRejectsConflicts(t *testing.T) {
	h := testProviderHandoff(t, "gw1")
	pn := &fabricv1.ProviderNetwork{}
	require.ErrorContains(t, h.checkProvider(pn, "bond0", true), "reserved")
	pn.Spec.VlanInterfaces = []string{"bond0.10", "bond0.31"}
	require.ErrorContains(t, h.checkProvider(pn, "bond0", false), "reserved")
	pn.Spec.VlanInterfaces = []string{"bond0.101"}
	require.ErrorContains(t, h.checkProvider(pn, "bond0", false), "reserved")
	pn.Spec.ExchangeLinkName = true
	require.ErrorContains(t, h.checkProvider(pn, "bond0", false), "stable")

	links := []netlink.Link{
		&netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: "bond0", Index: 42}},
		&netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: "br-public", Index: 43}},
		&netlink.Vlan{LinkAttrs: netlink.LinkAttrs{Name: "mgmt", ParentIndex: 42}, VlanId: 10},
		&netlink.Vlan{LinkAttrs: netlink.LinkAttrs{Name: "other", ParentIndex: 44}, VlanId: 101},
	}
	require.NoError(t, h.checkLinks(links, "bond0", "br-public"))
	for _, parent := range []int{42, 43} {
		for _, id := range []int{31, 101} {
			vlan := &netlink.Vlan{LinkAttrs: netlink.LinkAttrs{Name: "alias", ParentIndex: parent}, VlanId: id}
			require.ErrorContains(t, h.checkLinks(append(links, vlan), "bond0", "br-public"), "reserved")
		}
	}
}

func TestCloseHandoffUplinks(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	log := filepath.Join(dir, "calls")
	t.Setenv("CALLS", log)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "ovs-vsctl"), []byte(`#!/bin/sh
echo "$*" >>"$CALLS"
case "$*" in
*"find Port"*) echo previous ;;
*"get Port"*) echo '"101"' ;;
*"wait-until"*) exit 0 ;;
*) exit 1 ;;
esac
`), 0o755))
	require.NoError(t, closeHandoffUplinks())
	calls, err := os.ReadFile(log)
	require.NoError(t, err)
	require.Contains(t, string(calls), "wait-until Port previous external_ids:fabric-handoff-dc=101 -- add Port previous trunks 0 -- remove Port previous trunks 101 -- remove Port previous external_ids fabric-handoff-dc")
}

func TestProviderHandoffForeignPorts(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "ovs-vsctl"), []byte(`#!/bin/sh
case "$*" in
*"get Port patch external_ids:ovn-localnet-port") echo wire ;;
*"get Port "*"external_ids:ovn-localnet-port") ;;
*"get Port host20 tag") echo 20 ;;
*"get Port host101 tag") echo 101 ;;
*"get Port trunk tag") echo '[]' ;;
*"get Port native tag") echo 20 ;;
*"get Port native vlan_mode") echo native-untagged ;;
*"get Port "*"vlan_mode") echo '[]' ;;
*) exit 1 ;;
esac
`), 0o755))
	h := testProviderHandoff(t, "gw2")
	require.NoError(t, h.checkBridgePort("patch"))
	require.NoError(t, h.checkBridgePort("host20"))
	for _, port := range []string{"host101", "trunk", "native"} {
		require.ErrorContains(t, h.checkBridgePort(port), "reserved")
	}
	c := Controller{handoff: h}
	require.ErrorContains(t, c.removeProviderVlanInterface("host101", providerVlanRestoreContext{provider: "public"}, 101), "reserved")
}
