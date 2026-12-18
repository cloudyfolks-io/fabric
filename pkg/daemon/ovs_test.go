package daemon

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/cloudyfolks-io/fabric/pkg/util"
)

// TestClassifyProviderVlanPortForBridgeRemovesHostVlanTakeover (F-1bond): an
// OVS internal port that took the addresses of a host VLAN interface (the
// one-bond layout, bond0.10) gets no frame while the kernel VLAN device
// exists, so Fabric must not keep such a port, also for an interface that is
// still in spec.vlanInterfaces.
func TestClassifyProviderVlanPortForBridgeRemovesHostVlanTakeover(t *testing.T) {
	t.Parallel()

	hostVlanInterfaces := map[string]int{"bond0.10": 10}

	kind, vlanID, vlanInterface := classifyProviderVlanPortForBridge(util.VlanInternalPortName("br-public", 10), "br-public", hostVlanInterfaces, true)
	require.Equal(t, providerVlanPortStale, kind)
	require.Equal(t, 10, vlanID)
	require.Equal(t, "bond0.10", vlanInterface)

	kind, vlanID, vlanInterface = classifyProviderVlanPortForBridge("br-e-vlan10", "br-e", hostVlanInterfaces, true)
	require.Equal(t, providerVlanPortStale, kind)
	require.Equal(t, 10, vlanID)
	require.Equal(t, "bond0.10", vlanInterface)

	kind, vlanID, vlanInterface = classifyProviderVlanPortForBridge(util.VlanInternalPortName("br-public", 30), "br-public", hostVlanInterfaces, true)
	require.Equal(t, providerVlanPortStale, kind)
	require.Equal(t, 30, vlanID)
	require.Empty(t, vlanInterface)

	kind, vlanID, _ = classifyProviderVlanPortForBridge("br-underlay-vlan20", "br-underlay", hostVlanInterfaces, false)
	require.Equal(t, providerVlanPortForeign, kind)
	require.Equal(t, 20, vlanID)

	kind, _, _ = classifyProviderVlanPortForBridge("bond0", "br-public", hostVlanInterfaces, true)
	require.Equal(t, providerVlanPortUnrelated, kind)
}

func TestProviderBridgePortCleanupAction(t *testing.T) {
	t.Parallel()

	const bridge = "br-underlay"
	require.Equal(t, providerBridgePortReject, providerBridgePortCleanupAction("br-underlay-vlan20", bridge, false))
	require.Equal(t, providerBridgePortRemoveVlan, providerBridgePortCleanupAction("br-underlay-vlan20", bridge, true))
	require.Equal(t, providerBridgePortRemoveNic, providerBridgePortCleanupAction("eth0", bridge, false))
}

func TestProviderBridgePorts(t *testing.T) {
	t.Parallel()

	require.Empty(t, providerBridgePorts(""))
	require.Equal(t, []string{"eth0", "br-underlay-vlan20"}, providerBridgePorts("eth0\nbr-underlay-vlan20"))
}
