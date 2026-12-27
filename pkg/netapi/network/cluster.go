package network

import (
	"context"
	"fmt"
	"slices"
	"strings"

	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

// The ranges that the cluster Network starts with: those of the management Subnets of
// the platform. More can be added to it.
var clusterRanges = []string{"100.72.0.0/13", "100.80.0.0/13"}

// createClusterNetwork makes the cluster Network when it is not there.
func (r *reconciler) createClusterNetwork(ctx context.Context) (ctrl.Result, error) {
	if r.deps.Config().DryRun {
		return ctrl.Result{RequeueAfter: dryRunRequeue}, nil
	}
	err := r.client.Create(ctx, &netv1.Network{
		ObjectMeta: metav1.ObjectMeta{Namespace: netapi.ClusterNetwork.Namespace, Name: netapi.ClusterNetwork.Name},
		Spec: netv1.NetworkSpec{
			CIDRs: clusterRanges,
			// The shared egress never takes the router of the cluster.
			InternetAccess: netv1.InternetAccessPrivate,
		},
	})
	if k8serrors.IsAlreadyExists(err) {
		err = nil
	}
	return ctrl.Result{}, err
}

// unapplied are the fields of the spec that nothing writes to the router of the cluster.
// Private is what it is made with.
func unapplied(spec netv1.NetworkSpec) []string {
	var fields []string
	if len(spec.ExternalNetworkRefs) != 0 {
		fields = append(fields, "externalNetworkRefs")
	}
	if spec.InternetAccess != netv1.InternetAccessPrivate {
		fields = append(fields, "internetAccess "+spec.InternetAccess)
	}
	if len(spec.StaticRoutes) != 0 {
		fields = append(fields, "staticRoutes")
	}
	return fields
}

// clusterNetwork reports the router of the cluster, which the engine owns: nothing is
// written to its Vpc record.
func (r *reconciler) clusterNetwork(ctx context.Context, network *netv1.Network) (ctrl.Result, error) {
	before := network.DeepCopy()
	status, generation := &network.Status.Status, network.Generation
	network.Status.OVNName = util.DefaultVpc
	network.Status.Egress = netv1.EgressNone
	var err error
	if network.Status.Subnets, err = r.subnets(ctx, network); err != nil {
		return ctrl.Result{}, err
	}
	// Accepted says that nothing of the spec is left unread. The Subnets need the name alone.
	if refused := unapplied(network.Spec); len(refused) != 0 {
		netapi.Refuse(status, generation, netv1.ReasonInvalid, fmt.Sprintf(
			"the router of the cluster takes cidrs and allowedNamespaces only, not %s", strings.Join(refused, ", "),
		))
		return ctrl.Result{}, netapi.Publish(ctx, r.client, network, before)
	}
	netapi.Accept(status, generation)
	network.Status.AcceptedCIDRs = slices.Clone(network.Spec.CIDRs)
	record := &fabricv1.Vpc{}
	result := ctrl.Result{}
	switch err := r.client.Get(ctx, types.NamespacedName{Name: util.DefaultVpc}, record); {
	case client.IgnoreNotFound(err) != nil:
		return ctrl.Result{}, err
	case err == nil && record.Status.Standby:
		netapi.Ready(status, generation)
	default:
		result.RequeueAfter = pendingRequeue
		netapi.NotReady(status, generation, netv1.ReasonPending, "the router of the cluster is not ready")
	}
	return result, netapi.Publish(ctx, r.client, network, before)
}
