package controller

import (
	"maps"
	"slices"
	"strings"

	"github.com/scylladb/go-set/strset"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"

	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

func (c *Controller) enqueueAddNamespace(obj any) {
	if c.config.EnableNP {
		for _, np := range c.namespaceMatchNetworkPolicies(obj.(*v1.Namespace)) {
			c.updateNpQueue.Add(np)
		}
	}

	key := cache.MetaObjectToName(obj.(*v1.Namespace)).String()
	c.addNamespaceQueue.Add(key)
}

func (c *Controller) enqueueDeleteNamespace(obj any) {
	var ns *v1.Namespace
	switch t := obj.(type) {
	case *v1.Namespace:
		ns = t
	case cache.DeletedFinalStateUnknown:
		n, ok := t.Obj.(*v1.Namespace)
		if !ok {
			klog.Warningf("unexpected object type: %T", t.Obj)
			return
		}
		ns = n
	default:
		klog.Warningf("unexpected type: %T", obj)
		return
	}

	if c.config.EnableNP {
		for _, np := range c.namespaceMatchNetworkPolicies(ns) {
			c.updateNpQueue.Add(np)
		}
	}
	if c.config.EnableANP {
		c.updateAnpsByLabelsMatch(ns.Labels, nil)
		c.updateCnpsByLabelsMatch(ns.Labels, nil)
	}
}

func (c *Controller) enqueueUpdateNamespace(oldObj, newObj any) {
	oldNs := oldObj.(*v1.Namespace)
	newNs := newObj.(*v1.Namespace)
	if oldNs.ResourceVersion == newNs.ResourceVersion {
		return
	}

	if !maps.Equal(oldNs.Labels, newNs.Labels) {
		if c.config.EnableNP {
			oldNp := c.namespaceMatchNetworkPolicies(oldNs)
			newNp := c.namespaceMatchNetworkPolicies(newNs)
			for _, np := range util.UnionStringSlice(oldNp, newNp) {
				c.updateNpQueue.Add(np)
			}
		}

		if c.config.EnableANP {
			c.updateAnpsByLabelsMatch(newObj.(*v1.Namespace).Labels, nil)
			c.updateCnpsByLabelsMatch(newObj.(*v1.Namespace).Labels, nil)
		}

		expectSubnets, err := c.getNsExpectSubnets(newNs)
		if err != nil {
			klog.Errorf("failed to list expected subnets for namespace %s, %v", newNs.Name, err)
			return
		}

		expectSubnetsSet := strset.New(expectSubnets...)
		existSubnetsSet := strset.New(strings.Split(newNs.Annotations[util.LogicalSwitchAnnotation], ",")...)
		if !expectSubnetsSet.IsEqual(existSubnetsSet) {
			c.addNamespaceQueue.Add(newNs.Name)
		}
	}

	if newNs.Annotations == nil || newNs.Annotations[util.LogicalSwitchAnnotation] == "" {
		klog.Warningf("no logical switch annotation for ns %s", newNs.Name)
		c.addNamespaceQueue.Add(newNs.Name)
	}
}

func (c *Controller) handleAddNamespace(key string) error {
	c.nsKeyMutex.LockKey(key)
	defer func() { _ = c.nsKeyMutex.UnlockKey(key) }()
	klog.Infof("handle add/update namespace %s", key)

	cachedNs, err := c.namespacesLister.Get(key)
	if err != nil {
		if errors.IsNotFound(err) {
			return nil
		}
		klog.Error(err)
		return err
	}
	namespace := cachedNs.DeepCopy()

	subnets, err := c.subnetsLister.List(labels.Everything())
	if err != nil {
		klog.Errorf("failed to list subnets %v", err)
		return err
	}
	ipPoolList, err := c.ippoolLister.List(labels.Everything())
	if err != nil {
		klog.Errorf("failed to list ippools: %v", err)
		return err
	}

	// Each record contributes once, even when both the VPC and the Subnet bind it.
	var bound []*fabricv1.Subnet
	for _, s := range subnets {
		matches, err := subnetMatchesNamespace(s, namespace)
		if err != nil {
			return err
		}

		if s.Spec.Vpc != "" && s.Spec.Vpc != c.config.ClusterRouter {
			vpc, err := c.vpcsLister.Get(s.Spec.Vpc)
			switch {
			case errors.IsNotFound(err):
				klog.Errorf("vpc %q is not found for subnet %q: %v", s.Spec.Vpc, s.Name, err)
			case err != nil:
				klog.Errorf("failed to get vpc %q: %v", s.Spec.Vpc, err)
				return err
			case s.Name == vpc.Spec.DefaultSubnet && key != metav1.NamespaceSystem && slices.Contains(vpc.Spec.Namespaces, key):
				bound = slices.Insert(bound, 0, s)
				continue
			}
		}
		if matches {
			bound = append(bound, s)
		}
	}

	// The namespace's public default takes precedence over the VPC default.
	for i, s := range bound {
		if i > 0 && netapi.DefaultBinding(s, key) {
			bound = slices.Insert(slices.Delete(bound, i, i+1), 0, s)
		}
	}

	var ipPoolsAnnotation []string
	for _, ipPool := range ipPoolList {
		// A pool on its way out stays listed until its finalizer is removed.
		if ipPool.DeletionTimestamp.IsZero() && slices.Contains(ipPool.Spec.Namespaces, key) {
			ipPoolsAnnotation = append(ipPoolsAnnotation, ipPool.Name)
		}
	}

	if len(bound) == 0 {
		vpc, err := c.vpcsLister.Get(c.config.ClusterRouter)
		if err != nil {
			klog.Errorf("failed to get default vpc %v", err)
			return err
		}
		vpcs, err := c.vpcsLister.List(labels.Everything())
		if err != nil {
			klog.Errorf("failed to list vpc %v", err)
			return err
		}
		for _, v := range vpcs {
			if slices.Contains(v.Spec.Namespaces, key) {
				vpc = v
				break
			}
		}

		ls := vpc.Status.DefaultLogicalSwitch
		if ls == "" {
			ls = c.config.DefaultLogicalSwitch
		}
		subnet, err := c.subnetsLister.Get(ls)
		if err != nil {
			klog.Errorf("failed to get default subnet %v", err)
			return err
		}
		bound = append(bound, subnet)
	}

	lss := make([]string, len(bound))
	cidrs := make([]string, len(bound))
	excludeIps := make([]string, len(bound))
	for i, subnet := range bound {
		lss[i] = subnet.Name
		cidrs[i] = subnet.Spec.CIDRBlock
		excludeIps[i] = strings.Join(subnet.Spec.ExcludeIps, ",")
	}

	if namespace.Annotations[util.LogicalSwitchAnnotation] == strings.Join(lss, ",") &&
		namespace.Annotations[util.CidrAnnotation] == strings.Join(cidrs, ";") &&
		namespace.Annotations[util.ExcludeIpsAnnotation] == strings.Join(excludeIps, ";") &&
		namespace.Annotations[util.IPPoolAnnotation] == strings.Join(ipPoolsAnnotation, ",") {
		return nil
	}

	patch := util.KVPatch{
		util.LogicalSwitchAnnotation: strings.Join(lss, ","),
		util.CidrAnnotation:          strings.Join(cidrs, ";"),
		util.ExcludeIpsAnnotation:    strings.Join(excludeIps, ";"),
	}

	if len(ipPoolsAnnotation) == 0 {
		patch[util.IPPoolAnnotation] = nil
	} else {
		patch[util.IPPoolAnnotation] = strings.Join(ipPoolsAnnotation, ",")
	}

	if err = util.PatchAnnotations(c.config.KubeClient.CoreV1().Namespaces(), key, patch); err != nil {
		klog.Errorf("patch namespace %s failed %v", key, err)
	}
	return err
}

func subnetMatchesNamespace(subnet *fabricv1.Subnet, ns *v1.Namespace) (bool, error) {
	for _, selector := range subnet.Spec.NamespaceSelectors {
		match, err := metav1.LabelSelectorAsSelector(&selector)
		if err != nil {
			klog.Errorf("failed to convert label selector, %v", err)
			return false, err
		}
		if match.Matches(labels.Set(ns.Labels)) {
			return true, nil
		}
	}
	return slices.Contains(subnet.Spec.Namespaces, ns.Name), nil
}

func (c *Controller) getNsExpectSubnets(newNs *v1.Namespace) ([]string, error) {
	var expectSubnets []string

	subnets, err := c.subnetsLister.List(labels.Everything())
	if err != nil {
		klog.Errorf("failed to list subnets %v", err)
		return expectSubnets, err
	}
	for _, subnet := range subnets {
		matches, err := subnetMatchesNamespace(subnet, newNs)
		if err != nil {
			return expectSubnets, err
		}
		if matches {
			expectSubnets = append(expectSubnets, subnet.Name)
		}
	}

	return expectSubnets, nil
}
