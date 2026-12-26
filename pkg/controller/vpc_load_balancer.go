package controller

import (
	"net"
	"slices"
	"strings"

	"github.com/ovn-kubernetes/libovsdb/ovsdb"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"
	"k8s.io/utils/set"

	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/ovs"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

func backendSubnetGateway(subnets []*fabricv1.Subnet, backendIPs []string) string {
	if len(backendIPs) == 0 {
		return ""
	}
	for _, subnet := range subnets {
		if subnet.Spec.Gateway == "" {
			continue
		}
		holdsAll := true
		for _, ip := range backendIPs {
			if !util.CIDRContainIP(subnet.Spec.CIDRBlock, ip) {
				holdsAll = false
				break
			}
		}
		if holdsAll {
			return subnet.Spec.Gateway
		}
	}
	return ""
}

func (c *Controller) vpcSubnets(vpc *fabricv1.Vpc) []*fabricv1.Subnet {
	subnets := make([]*fabricv1.Subnet, 0, len(vpc.Status.Subnets))
	for _, name := range vpc.Status.Subnets {
		subnet, err := c.subnetsLister.Get(name)
		if err != nil {
			klog.Warningf("failed to get subnet %s of VPC %s: %v", name, vpc.Name, err)
			continue
		}
		subnets = append(subnets, subnet)
	}
	return subnets
}

func vpcLoadBalancerNames(vpc *fabricv1.Vpc) []string {
	names := make([]string, 0, 6)
	for _, lb := range []string{
		vpc.Status.TCPLoadBalancer, vpc.Status.TCPSessionLoadBalancer,
		vpc.Status.UDPLoadBalancer, vpc.Status.UDPSessionLoadBalancer,
		vpc.Status.SctpLoadBalancer, vpc.Status.SctpSessionLoadBalancer,
	} {
		if lb != "" {
			names = append(names, lb)
		}
	}
	return names
}

func (c *Controller) setVpcLBHairpinSNATIP(vpc *fabricv1.Vpc, lbNames []string) error {
	subnets := c.vpcSubnets(vpc)
	for _, lbName := range lbNames {
		lb, err := c.OVNNbClient.GetLoadBalancer(lbName, true)
		if err != nil {
			klog.Errorf("failed to get LB %s: %v", lbName, err)
			return err
		}
		if lb == nil {
			continue
		}

		backendIPs := set.New[string]()
		for _, backends := range lb.Vips {
			for backend := range strings.SplitSeq(backends, ",") {
				if host, _, e := net.SplitHostPort(strings.TrimSpace(backend)); e == nil {
					backendIPs.Insert(host)
				}
			}
		}

		gateway := backendSubnetGateway(subnets, backendIPs.SortedList())
		if err = c.OVNNbClient.SetLoadBalancerHairpinSNATIP(lbName, gateway); err != nil {
			klog.Errorf("failed to set hairpin snat ip of LB %s: %v", lbName, err)
			return err
		}
	}
	return nil
}

func (c *Controller) attachVpcLBsToRouter(vpcName string) error {
	vpc, err := c.vpcsLister.Get(vpcName)
	if err != nil {
		klog.Errorf("failed to get VPC %s: %v", vpcName, err)
		return err
	}

	nonEmptyVpcLBs := vpcLoadBalancerNames(vpc)
	if len(nonEmptyVpcLBs) > 0 {
		if err = c.OVNNbClient.LogicalRouterUpdateLoadBalancers(vpcName, ovsdb.MutateOperationInsert, nonEmptyVpcLBs...); err != nil {
			klog.Errorf("failed to attach LBs to router %s: %v", vpcName, err)
			return err
		}
		if err = c.setVpcLBHairpinSNATIP(vpc, nonEmptyVpcLBs); err != nil {
			klog.Error(err)
			return err
		}
	}
	return nil
}

// releaseServiceFrontends withdraws one Service from the given frontends. With
// lbNames it looks at those rows only; without, at every row that carries a
// record of this Service for one of the frontends. Nothing is deleted by
// address and port alone: rows of other protocols, other VPCs or other users
// hold no record of this Service and stay as they are.
func (c *Controller) releaseServiceFrontends(lbNames set.Set[string], vips []string, owner string, uid types.UID) error {
	if len(vips) == 0 || owner == "" || uid == "" {
		return nil
	}

	if lbNames == nil {
		lbs, err := c.OVNNbClient.ListLoadBalancers(func(lb *ovnnb.LoadBalancer) bool {
			owners := ovs.LoadBalancerVipOwners(lb)
			return slices.ContainsFunc(vips, func(vip string) bool {
				return slices.ContainsFunc(owners[vip], func(recorded ovs.LoadBalancerVipOwner) bool {
					return recorded.Owner == owner && recorded.UID == string(uid)
				})
			})
		})
		if err != nil && !k8serrors.IsNotFound(err) {
			klog.Errorf("failed to list LBs used by %s: %v", owner, err)
			return err
		}
		lbNames = set.New[string]()
		for _, lb := range lbs {
			lbNames.Insert(lb.Name)
		}
	}

	for _, lbName := range lbNames.SortedList() {
		for _, vip := range vips {
			if _, err := c.OVNNbClient.LoadBalancerReleaseVip(lbName, vip, owner, string(uid)); err != nil && !k8serrors.IsNotFound(err) {
				klog.Errorf("failed to release vip %s on LB %s for %s: %v", vip, lbName, owner, err)
				return err
			}
		}
	}
	return nil
}
