package daemon

import (
	"time"

	openvswitch "github.com/digitalocean/go-openvswitch/ovs"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/klog/v2"

	"github.com/cloudyfolks-io/fabric/pkg/ovs"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

const flowSyncPeriod = 15 * time.Second

var managedFlowCookieSet = sets.New[uint64](
	util.UnderlaySvcLocalOpenFlowCookieV4,
	util.UnderlaySvcLocalOpenFlowCookieV6,
)

func (c *Controller) requestFlowSync() {
	if c.flowChan == nil {
		util.LogFatalAndExit(nil, "flowChan is not initialized")
	}

	select {
	case c.flowChan <- struct{}{}:
		klog.V(5).Info("OpenFlow sync requested")
	default:
		klog.V(5).Info("OpenFlow sync already requested")
	}
}

func (c *Controller) syncFlows() {
	if c.ovsClient == nil {
		util.LogFatalAndExit(nil, "ovsClient is not initialized")
	}

	flowCacheByBridge := c.storeFlowCache()

	bridges, err := ovs.Bridges()
	if err != nil {
		klog.Errorf("failed to list bridges: %v", err)
		return
	}

	for _, bridgeName := range bridges {
		existing, err := ovs.DumpFlows(c.ovsClient, bridgeName)
		if err != nil {
			klog.Errorf("failed to dump flows for bridge %s: %v", bridgeName, err)
			continue
		}

		preserved := filterUnmanagedFlows(existing)
		cachedFlows := flowCacheByBridge[bridgeName]
		// Do not write when nothing is managed here: a replace would remove flows
		// added since the dump, such as the NORMAL flow restored by start-ovs.sh.
		if len(cachedFlows) == 0 && len(preserved) == len(existing) {
			continue
		}
		finalFlows := append(preserved, cachedFlows...)

		if err := ovs.ReplaceFlows(bridgeName, finalFlows); err != nil {
			klog.Errorf("failed to replace flows for bridge %s: %v", bridgeName, err)
			continue
		}
		klog.V(3).Infof("synced %d cached flows on bridge %s", len(cachedFlows), bridgeName)
	}
}

func (c *Controller) storeFlowCache() map[string][]string {
	rulesByBridge := make(map[string][]LbServiceRules)

	c.flowCacheMutex.RLock()
	for bridgeName, entries := range c.flowCache {
		for _, rule := range entries {
			rulesByBridge[bridgeName] = append(rulesByBridge[bridgeName], rule)
		}
	}
	c.flowCacheMutex.RUnlock()

	type lookup struct {
		id  int
		err error
	}
	lookups := make(map[string]lookup)
	getPortID := func(name string) (int, error) {
		result, ok := lookups[name]
		if !ok {
			result.id, result.err = c.getPortID(name)
			lookups[name] = result
		}
		return result.id, result.err
	}

	snapshot := make(map[string][]string, len(rulesByBridge))
	for bridgeName, rules := range rulesByBridge {
		for _, rule := range rules {
			flow, err := rule.flow(getPortID)
			if err != nil {
				klog.Warningf("skip underlay service flow: %v", err)
				continue
			}
			snapshot[bridgeName] = append(snapshot[bridgeName], flow)
		}
	}

	return snapshot
}

func filterUnmanagedFlows(flows []string) []string {
	filtered := make([]string, 0, len(flows))
	for _, flow := range flows {
		if isManagedFlow(flow) {
			continue
		}
		filtered = append(filtered, flow)
	}
	return filtered
}

func isManagedFlow(flow string) bool {
	var f openvswitch.Flow
	if err := f.UnmarshalText([]byte(flow)); err != nil {
		return false
	}
	return managedFlowCookieSet.Has(f.Cookie)
}

func (c *Controller) runFlowSync(stopCh <-chan struct{}) {
	klog.Info("Starting OpenFlow sync loop")

	ticker := time.NewTicker(flowSyncPeriod)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			c.syncFlows()
		case <-c.flowChan:
			klog.V(5).Info("Immediate OpenFlow sync triggered")
			c.syncFlows()
			ticker.Reset(flowSyncPeriod)
		case <-stopCh:
			klog.Info("Stopping OpenFlow sync loop")
			return
		}
	}
}

func (c *Controller) setFlowCache(cache map[string]map[string]LbServiceRules, bridgeName, key string, rule LbServiceRules) {
	c.flowCacheMutex.Lock()
	defer c.flowCacheMutex.Unlock()

	if cache[bridgeName] == nil {
		cache[bridgeName] = make(map[string]LbServiceRules)
	}
	cache[bridgeName][key] = rule
}

func (c *Controller) deleteFlowCache(cache map[string]map[string]LbServiceRules, bridgeName, key string) {
	c.flowCacheMutex.Lock()
	defer c.flowCacheMutex.Unlock()
	delete(cache[bridgeName], key)
}
