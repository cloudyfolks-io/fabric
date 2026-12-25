package controller

import (
	"context"

	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/labels"
	"sigs.k8s.io/controller-runtime/pkg/client"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

// checkServiceScope refuses a router or switch that the annotations of a Service name and
// that its namespace may not use. Whoever may write a Service writes these, and they say
// where its addresses are served and which private addresses can be its backends.
func (c *Controller) checkServiceScope(svc *corev1.Service) error {
	if c.publicAPI.reader == nil || c.isPlatformNamespace(svc.Namespace) {
		return nil
	}
	if name := svc.Annotations[util.LogicalSwitchAnnotation]; name != "" {
		record, err := c.subnetsLister.Get(name)
		switch {
		case k8serrors.IsNotFound(err):
		case err != nil:
			return err
		default:
			permitted, err := c.mayUseRecord(svc.Namespace, ownerKindSubnet, record.Labels, name == c.config.DefaultLogicalSwitch)
			if err != nil {
				return err
			}
			if !permitted {
				return refuse(netv1.ReasonNotPermitted, "namespace %s may not use the switch %s", svc.Namespace, name)
			}
		}
	}
	for _, key := range []string{util.LogicalRouterAnnotation, util.VpcAnnotation} {
		name := svc.Annotations[key]
		if name == "" {
			continue
		}
		record, err := c.vpcsLister.Get(name)
		if k8serrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return err
		}
		permitted, err := c.mayUseRecord(svc.Namespace, ownerKindNetwork, record.Labels, name == c.config.ClusterRouter)
		if err != nil {
			return err
		}
		// Pods on a shared Subnet are in its router, and the controller writes that router
		// back into the vpc annotation of their Service.
		if !permitted {
			if permitted, err = c.maySomeSwitch(svc.Namespace, name); err != nil {
				return err
			}
		}
		if !permitted {
			return refuse(netv1.ReasonNotPermitted, "namespace %s may not use the router %s", svc.Namespace, name)
		}
	}
	return nil
}

// maySomeSwitch says whether the namespace may use the Subnet of a switch of the router.
func (c *Controller) maySomeSwitch(namespace, router string) (bool, error) {
	records, err := c.subnetsLister.List(labels.Everything())
	if err != nil {
		return false, err
	}
	for _, record := range records {
		if record.Spec.Vpc != router || record.Labels[netv1.LabelOwnerUID] == "" {
			continue
		}
		if permitted, err := c.mayUseRecord(namespace, ownerKindSubnet, record.Labels, false); err != nil || permitted {
			return permitted, err
		}
	}
	return false, nil
}

// mayUseRecord says whether the namespace may use the record of a Network or a Subnet. A
// record without an owner is not for a tenant, but for the default router and switch.
func (c *Controller) mayUseRecord(namespace, kind string, labels map[string]string, isDefault bool) (bool, error) {
	if labels[netv1.LabelOwnerUID] == "" {
		if isDefault {
			return true, nil
		}
		tenant, err := c.isTenantNamespace(namespace)
		return !tenant, err
	}
	if labels[netv1.LabelOwnerKind] != kind {
		return false, nil
	}
	owner, name := labels[netv1.LabelOwnerNamespace], labels[netv1.LabelOwnerName]
	var (
		object  client.Object
		network = &netv1.Network{}
		subnet  = &netv1.Subnet{}
	)
	if object = network; kind == ownerKindSubnet {
		object = subnet
	}
	if err := c.publicObject(kind, owner, name, object); k8serrors.IsNotFound(err) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	if kind == ownerKindSubnet {
		return netapi.MayAttach(context.TODO(), c.publicAPI.reader, c.publicAPI.config(), namespace, subnet)
	}
	return netapi.Permitted(context.TODO(), c.publicAPI.reader, network.Namespace, network.Spec.AllowedNamespaces, namespace)
}
