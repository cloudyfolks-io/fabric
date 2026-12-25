package controller

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	gwv1 "sigs.k8s.io/gateway-api/apis/v1"

	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	gatewayv1 "github.com/cloudyfolks-io/fabric/pkg/apis/gateway/v1"
	"github.com/cloudyfolks-io/fabric/pkg/gateway/infra"
	"github.com/cloudyfolks-io/fabric/pkg/gateway/ir"
	"github.com/cloudyfolks-io/fabric/pkg/gateway/translate"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

const (
	// debounce collects the changes that come together into one build.
	debounce = 200 * time.Millisecond
	resync   = 5 * time.Minute
)

// reconciler builds the whole configuration from all objects: there is one request.
type reconciler struct {
	client client.Client
	// reader reads the ConfigMaps, which are not cached.
	reader    client.Reader
	translate func(translate.Input) (ir.Config, translate.Statuses, error)
	resolver  translate.BackendResolver
	publisher *publisher
}

func (r *reconciler) setup(mgr ctrl.Manager) error {
	enqueue := func(q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
		q.AddAfter(reconcile.Request{}, debounce)
	}
	changed := handler.Funcs{
		CreateFunc: func(_ context.Context, _ event.CreateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			enqueue(q)
		},
		UpdateFunc: func(_ context.Context, _ event.UpdateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			enqueue(q)
		},
		DeleteFunc: func(_ context.Context, _ event.DeleteEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			enqueue(q)
		},
	}
	b := ctrl.NewControllerManagedBy(mgr).Named("gateway")
	for _, obj := range []client.Object{
		&gwv1.GatewayClass{}, &gwv1.Gateway{}, &gwv1.ListenerSet{}, &gwv1.HTTPRoute{}, &gwv1.ReferenceGrant{},
		&gwv1.BackendTLSPolicy{}, &gatewayv1.RoutePolicy{}, &corev1.Namespace{}, &corev1.Service{}, &corev1.Secret{},
		&discoveryv1.EndpointSlice{}, &fabricv1.IP{},
	} {
		b = b.Watches(obj, changed)
	}
	b = b.Watches(&corev1.Pod{}, changed, builder.WithPredicates(podChanged))
	return b.WatchesMetadata(&corev1.ConfigMap{}, changed).Complete(r)
}

// Of a pod only its addresses matter, and whether it still holds them.
var podChanged = predicate.Funcs{UpdateFunc: func(e event.UpdateEvent) bool {
	old, current := e.ObjectOld.(*corev1.Pod), e.ObjectNew.(*corev1.Pod)
	return !slices.Equal(old.Status.PodIPs, current.Status.PodIPs) ||
		old.Status.Phase != current.Status.Phase ||
		old.DeletionTimestamp.IsZero() != current.DeletionTimestamp.IsZero() ||
		old.Annotations[util.AllocatedAnnotation] != current.Annotations[util.AllocatedAnnotation]
}}

// Reconcile runs only after the caches are synced, so it never publishes a configuration
// that lacks objects, which would stop traffic.
func (r *reconciler) Reconcile(ctx context.Context, _ reconcile.Request) (reconcile.Result, error) {
	in, err := r.read(ctx)
	if err != nil {
		return reconcile.Result{}, err
	}
	in.Endpoints = r.resolver.Endpoints

	// The first run names the backends, the second has their endpoints.
	_, statuses, err := r.translate(in)
	if err == nil {
		if err := r.resolver.Sync(ctx, statuses.Backends); err != nil {
			return reconcile.Result{}, fmt.Errorf("resolve the backends: %w", err)
		}
	}
	var cfg ir.Config
	if err == nil {
		cfg, statuses, err = r.translate(in)
	}
	if err != nil {
		configRejected.WithLabelValues("translate").Inc()
		return reconcile.Result{}, fmt.Errorf("translate: %w", err)
	}
	// It adds the addresses to the statuses, so it runs before they are written.
	served := infra.Apply(ctx, r.client, in.Gateways, cfg.Listeners, statuses.Gateways)
	// The objects report also when Envoy keeps its old configuration.
	return reconcile.Result{RequeueAfter: resync}, errors.Join(
		served,
		r.publisher.publish(ctx, cfg),
		writeStatuses(ctx, r.client, in, statuses),
	)
}

func (r *reconciler) read(ctx context.Context) (translate.Input, error) {
	var (
		classes      gwv1.GatewayClassList
		gateways     gwv1.GatewayList
		listenerSets gwv1.ListenerSetList
		routes       gwv1.HTTPRouteList
		grants       gwv1.ReferenceGrantList
		tlsPolicies  gwv1.BackendTLSPolicyList
		policies     gatewayv1.RoutePolicyList
		namespaces   corev1.NamespaceList
		services     corev1.ServiceList
		secrets      corev1.SecretList
	)
	for _, list := range []client.ObjectList{
		&classes, &gateways, &listenerSets, &routes, &grants, &tlsPolicies, &policies, &namespaces, &services, &secrets,
	} {
		if err := r.client.List(ctx, list); err != nil {
			return translate.Input{}, fmt.Errorf("list %T: %w", list, err)
		}
	}
	// A cache lists in any order. In one order the same objects give the same
	// configuration, which Envoy then does not get again.
	byName(classes.Items)
	byName(gateways.Items)
	byName(listenerSets.Items)
	byName(routes.Items)
	byName(grants.Items)
	byName(tlsPolicies.Items)
	byName(policies.Items)
	byName(namespaces.Items)
	byName(services.Items)
	byName(secrets.Items)
	configMaps, err := r.authorities(ctx, tlsPolicies.Items)
	if err != nil {
		return translate.Input{}, err
	}
	return translate.Input{
		GatewayClasses:     classes.Items,
		Gateways:           gateways.Items,
		ListenerSets:       listenerSets.Items,
		HTTPRoutes:         routes.Items,
		ReferenceGrants:    grants.Items,
		BackendTLSPolicies: tlsPolicies.Items,
		RoutePolicies:      policies.Items,
		Namespaces:         namespaces.Items,
		Services:           services.Items,
		Secrets:            secrets.Items,
		ConfigMaps:         configMaps,
	}, nil
}

func byName[T any, P interface {
	*T
	client.Object
}](items []T) {
	slices.SortFunc(items, func(a, b T) int {
		x, y := P(&a), P(&b)
		return cmp.Or(cmp.Compare(x.GetNamespace(), y.GetNamespace()), cmp.Compare(x.GetName(), y.GetName()))
	})
}

// authorities are the ConfigMaps that BackendTLSPolicies name.
func (r *reconciler) authorities(ctx context.Context, policies []gwv1.BackendTLSPolicy) ([]corev1.ConfigMap, error) {
	var out []corev1.ConfigMap
	seen := map[types.NamespacedName]bool{}
	for _, policy := range policies {
		for _, ref := range policy.Spec.Validation.CACertificateRefs {
			name := types.NamespacedName{Namespace: policy.Namespace, Name: string(ref.Name)}
			if ref.Group != "" && ref.Group != "core" || ref.Kind != "ConfigMap" || seen[name] {
				continue
			}
			seen[name] = true
			cm := corev1.ConfigMap{}
			if err := r.reader.Get(ctx, name, &cm); err != nil {
				if client.IgnoreNotFound(err) != nil {
					return nil, fmt.Errorf("get ConfigMap %s: %w", name, err)
				}
				continue
			}
			out = append(out, cm)
		}
	}
	return out, nil
}
