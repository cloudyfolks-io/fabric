package controller

import (
	"fmt"
	"net"
	"strings"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"

	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/ipam"
	"github.com/cloudyfolks-io/fabric/pkg/ovs"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

// maxAddressOwnerRetries bounds how many addresses one pod network tries when
// the addresses the IPAM offers are held by other ports.
const maxAddressOwnerRetries = 8

// addressOwner is a port that holds an address according to an IP object or
// a logical switch port, written by this or by another controller process.
type addressOwner struct {
	address string
	kind    string
	name    string
	key     string
	nic     string
	mac     string
}

func (o *addressOwner) String() string {
	return fmt.Sprintf("%s %s (%s)", o.kind, o.name, o.key)
}

func canonicalIP(address string) string {
	if ip := net.ParseIP(strings.TrimSpace(address)); ip != nil {
		return ip.String()
	}
	return ""
}

// ipamKeyOfIP returns the IPAM key that InitIPAM uses for the port of an IP
// object.
func ipamKeyOfIP(ip *fabricv1.IP) string {
	if ip.Spec.Namespace != "" {
		return cache.NewObjectName(ip.Spec.Namespace, ip.Spec.PodName).String()
	}
	return util.NodeLspName(ip.Spec.PodName)
}

// findAddressOwner returns the first port other than portName, and owned by
// another IPAM key than key, that holds one of the addresses in the subnet
// according to the IP objects or, when checkPorts is set, the logical switch
// ports of the subnet.
//
// The in-memory IPAM only knows the allocations of this process and what it
// read when it became leader. The IP objects and the OVN northbound database
// are shared by every controller process, so an address that another process
// handed out (for example while two processes both acted as leader) is found
// here before it is given to a second pod.
func (c *Controller) findAddressOwner(subnet *fabricv1.Subnet, key, portName string, checkPorts bool, addresses ...string) (*addressOwner, error) {
	wanted := make(map[string]struct{}, len(addresses))
	for _, address := range addresses {
		if ip := canonicalIP(address); ip != "" {
			wanted[ip] = struct{}{}
		}
	}
	if len(wanted) == 0 {
		return nil, nil
	}
	held := func(address string) bool {
		_, ok := wanted[canonicalIP(address)]
		return ok
	}

	ips, err := c.ipsLister.List(labels.Everything())
	if err != nil {
		return nil, fmt.Errorf("failed to list IPs: %w", err)
	}
	for _, ip := range ips {
		if ip.Name == portName || ip.Spec.Subnet != subnet.Name || !ip.DeletionTimestamp.IsZero() {
			continue
		}
		ownerKey := ipamKeyOfIP(ip)
		if ownerKey == key {
			continue
		}
		v4IP, v6IP := ip.Spec.V4IPAddress, ip.Spec.V6IPAddress
		if v4IP == "" && v6IP == "" {
			v4IP, v6IP = util.SplitStringIP(ip.Spec.IPAddress)
		}
		for _, address := range []string{v4IP, v6IP} {
			if address != "" && held(address) {
				return &addressOwner{
					address: canonicalIP(address),
					kind:    "IP",
					name:    ip.Name,
					key:     ownerKey,
					nic:     ip.Name,
					mac:     ip.Spec.MacAddress,
				}, nil
			}
		}
	}

	if !checkPorts {
		return nil, nil
	}
	lsps, err := c.OVNNbClient.ListLogicalSwitchPorts(true, map[string]string{ovs.LogicalSwitchKey: subnet.Name}, func(lsp *ovnnb.LogicalSwitchPort) bool {
		return lsp.Type == "" && lsp.Name != portName
	})
	if err != nil {
		return nil, fmt.Errorf("failed to list logical switch ports of %s: %w", subnet.Name, err)
	}
	for _, lsp := range lsps {
		ownerKey := lsp.ExternalIDs["pod"]
		if ownerKey == "" {
			ownerKey = lsp.Name
		}
		if ownerKey == key {
			continue
		}
		for _, entry := range lsp.Addresses {
			fields := strings.Fields(entry)
			var mac string
			if len(fields) != 0 {
				if _, err := net.ParseMAC(fields[0]); err == nil {
					mac = fields[0]
				}
			}
			for _, field := range fields {
				if held(field) {
					return &addressOwner{
						address: canonicalIP(field),
						kind:    "LogicalSwitchPort",
						name:    lsp.Name,
						key:     ownerKey,
						nic:     lsp.Name,
						mac:     mac,
					}, nil
				}
			}
		}
	}
	return nil, nil
}

// claimAddressForOwner records the address of owner in the in-memory IPAM, so
// that the IPAM stops offering it.
func (c *Controller) claimAddressForOwner(subnetName string, owner *addressOwner) {
	var mac *string
	if owner.mac != "" {
		mac = &owner.mac
	}
	if _, _, _, err := c.ipam.GetStaticAddressWithFamily(owner.key, owner.nic, owner.address, mac, subnetName, util.CheckProtocol(owner.address), false); err != nil {
		klog.Warningf("failed to record address %s of %s in subnet %s: %v", owner.address, owner, subnetName, err)
	}
}

// acquireUnownedAddress acquires an address for a pod network like
// acquireAddress and refuses an address that an IP object or a logical switch
// port of another pod already holds. The refused address is recorded for its
// owner and the IPAM is asked again.
func (c *Controller) acquireUnownedAddress(pod *v1.Pod, podNet *fabricNet) (string, string, string, *fabricv1.Subnet, error) {
	podName := c.getNameByPod(pod)
	key := cache.NewObjectName(pod.Namespace, podName).String()
	portName := ovs.PodNameToPortName(podName, pod.Namespace, podNet.ProviderName)

	for attempt := 1; ; attempt++ {
		v4IP, v6IP, mac, subnet, err := c.acquireAddress(pod, podNet)
		if err != nil || pod.Annotations[util.VipAnnotation] != "" {
			// A pod with a VIP uses the address of the VIP, which the VIP holds.
			return v4IP, v6IP, mac, subnet, err
		}

		owner, err := c.findAddressOwner(subnet, key, portName, isOvnSubnet(subnet) && podNet.Type != providerTypeIPAM, v4IP, v6IP)
		if err != nil {
			klog.Error(err)
			return "", "", "", subnet, err
		}
		if owner == nil {
			return v4IP, v6IP, mac, subnet, nil
		}

		klog.Errorf("address %s of subnet %s offered to %s is held by %s, allocating another", owner.address, subnet.Name, key, owner)
		c.recorder.Eventf(pod, v1.EventTypeWarning, "AddressHeldByOtherPort",
			"address %s of subnet %s is held by %s, allocating another", owner.address, subnet.Name, owner)
		c.ipam.ReleaseAddressByNic(key, portName, subnet.Name)
		c.claimAddressForOwner(subnet.Name, owner)
		if attempt >= maxAddressOwnerRetries {
			return "", "", "", subnet, fmt.Errorf("%w: address %s of subnet %s is held by %s", ipam.ErrConflict, owner.address, subnet.Name, owner)
		}
	}
}
