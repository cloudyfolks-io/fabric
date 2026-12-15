package daemon

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/cloudyfolks-io/fabric/pkg/util"
)

func providerLabels(pn, nic string, extra map[string]string) map[string]string {
	labels := map[string]string{
		pn + ".provider-network.cloudyfolks.io/ready":     "true",
		pn + ".provider-network.cloudyfolks.io/interface": nic,
		pn + ".provider-network.cloudyfolks.io/mtu":       "1500",
	}
	for k, v := range extra {
		labels[k] = v
	}
	return labels
}

func carriers(states map[string]carrierState) func(string) carrierState {
	return func(nic string) carrierState { return states[nic] }
}

const uplinkDownKey = "provider.provider-network.cloudyfolks.io/uplink_down"

func TestProviderUplinkLabelFollowsTheCarrier(t *testing.T) {
	tracker := newUplinkTracker(10 * time.Second)
	start := time.Unix(1000, 0)

	labels := providerLabels("provider", "bond1", nil)
	require.Empty(t, providerUplinkPatch(labels, tracker, carriers(map[string]carrierState{"bond1": carrierUp}), start))

	// Both links of the bond lose their carrier: the label goes on at the
	// first sample.
	patch := providerUplinkPatch(labels, tracker, carriers(map[string]carrierState{"bond1": carrierDown}), start.Add(time.Second))
	require.Equal(t, util.KVPatch{uplinkDownKey: "true"}, patch)

	labels[uplinkDownKey] = "true"
	require.Empty(t, providerUplinkPatch(labels, tracker, carriers(map[string]carrierState{"bond1": carrierDown}), start.Add(2*time.Second)))

	// The carrier comes back: the label stays during the hold.
	up := carriers(map[string]carrierState{"bond1": carrierUp})
	require.Empty(t, providerUplinkPatch(labels, tracker, up, start.Add(3*time.Second)))
	require.Empty(t, providerUplinkPatch(labels, tracker, up, start.Add(12*time.Second)))
	// A flap during the hold restarts it.
	require.Empty(t, providerUplinkPatch(labels, tracker, carriers(map[string]carrierState{"bond1": carrierDown}), start.Add(13*time.Second)))
	require.Empty(t, providerUplinkPatch(labels, tracker, up, start.Add(14*time.Second)))
	require.Empty(t, providerUplinkPatch(labels, tracker, up, start.Add(23*time.Second)))
	require.Equal(t, util.KVPatch{uplinkDownKey: nil}, providerUplinkPatch(labels, tracker, up, start.Add(24*time.Second)))
}

func TestProviderUplinkUnknownCarrierKeepsTheLabel(t *testing.T) {
	unknown := carriers(map[string]carrierState{"dpdk0": carrierUnknown})

	require.Empty(t, providerUplinkPatch(providerLabels("provider", "dpdk0", nil), newUplinkTracker(time.Second), unknown, time.Unix(0, 0)))

	labeled := providerLabels("provider", "dpdk0", map[string]string{uplinkDownKey: "true"})
	require.Empty(t, providerUplinkPatch(labeled, newUplinkTracker(time.Second), unknown, time.Unix(0, 0)))
}

func TestProviderUplinkRestartedDaemonKeepsTheHold(t *testing.T) {
	labels := providerLabels("provider", "bond1", map[string]string{uplinkDownKey: "true"})
	tracker := newUplinkTracker(10 * time.Second)
	up := carriers(map[string]carrierState{"bond1": carrierUp})
	start := time.Unix(1000, 0)
	require.Empty(t, providerUplinkPatch(labels, tracker, up, start))
	require.Equal(t, util.KVPatch{uplinkDownKey: nil}, providerUplinkPatch(labels, tracker, up, start.Add(10*time.Second)))
}

func TestProviderUplinkLabelOfAProviderNetworkThatIsNotReady(t *testing.T) {
	labels := map[string]string{
		uplinkDownKey: "true",
		"other.provider-network.cloudyfolks.io/ready":     "true",
		"other.provider-network.cloudyfolks.io/interface": "eth2",
		"gone.provider-network.cloudyfolks.io/interface":  "eth3",
	}
	patch := providerUplinkPatch(labels, newUplinkTracker(time.Second), carriers(map[string]carrierState{"eth2": carrierUp, "eth3": carrierDown}), time.Unix(0, 0))
	require.Equal(t, util.KVPatch{uplinkDownKey: nil}, patch)
}

func TestProviderUplinkTracksEachProviderNetwork(t *testing.T) {
	labels := providerLabels("provider", "bond1", nil)
	for k, v := range providerLabels("storage", "bond2", nil) {
		labels[k] = v
	}
	patch := providerUplinkPatch(labels, newUplinkTracker(time.Second),
		carriers(map[string]carrierState{"bond1": carrierUp, "bond2": carrierDown}), time.Unix(0, 0))
	require.Equal(t, util.KVPatch{"storage.provider-network.cloudyfolks.io/uplink_down": "true"}, patch)
}

func TestReadCarrierOfAMissingInterface(t *testing.T) {
	require.Equal(t, carrierUnknown, readCarrier("fabric-no-such-nic"))
	if _, err := os.Stat(filepath.Join("/sys/class/net", "lo", "carrier")); err == nil {
		require.Equal(t, carrierUp, readCarrier("lo"))
	}
}
