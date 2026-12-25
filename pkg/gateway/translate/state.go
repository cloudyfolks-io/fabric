package translate

import (
	"cmp"
	"slices"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	gwv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/cloudyfolks-io/fabric/pkg/gateway/ir"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
)

const (
	kindGateway     = "Gateway"
	kindListenerSet = "ListenerSet"
	kindHTTPRoute   = "HTTPRoute"
)

type translation struct {
	in     Input
	status Statuses

	namespaces map[string]map[string]string
	services   map[types.NamespacedName]int // index into in.Services
	secrets    map[types.NamespacedName]int

	served    []*gateway
	byName    map[types.NamespacedName]*gateway
	sets      map[types.NamespacedName]*listenerSet
	usedCerts map[string]ir.Secret
	clusters  map[string]ir.Cluster
	backends  map[BackendKey]bool
}

type gateway struct {
	object *gwv1.Gateway
	name   types.NamespacedName
	// refusal says why nothing of the Gateway is programmed.
	refusal *netapi.Refusal
	// listeners has those of the Gateway and then those of its ListenerSets, in the order of precedence.
	listeners []*listener
	attached  int32
}

type listenerSet struct {
	object    *gwv1.ListenerSet
	gateway   *gateway
	refusal   *netapi.Refusal
	listeners []*listener
}

func newTranslation(in Input) *translation {
	t := &translation{
		in: in,
		status: Statuses{
			GatewayClasses:     map[string]gwv1.GatewayClassStatus{},
			Gateways:           map[types.NamespacedName]gwv1.GatewayStatus{},
			ListenerSets:       map[types.NamespacedName]gwv1.ListenerSetStatus{},
			HTTPRoutes:         map[types.NamespacedName]gwv1.HTTPRouteStatus{},
			BackendTLSPolicies: map[types.NamespacedName]gwv1.PolicyStatus{},
			RoutePolicies:      map[types.NamespacedName]gwv1.PolicyStatus{},
		},
		namespaces: map[string]map[string]string{},
		services:   map[types.NamespacedName]int{},
		secrets:    map[types.NamespacedName]int{},
		byName:     map[types.NamespacedName]*gateway{},
		sets:       map[types.NamespacedName]*listenerSet{},
		usedCerts:  map[string]ir.Secret{},
		clusters:   map[string]ir.Cluster{},
		backends:   map[BackendKey]bool{},
	}
	for _, n := range in.Namespaces {
		t.namespaces[n.Name] = n.Labels
	}
	for i := range in.Services {
		t.services[nameOf(&in.Services[i])] = i
	}
	for i := range in.Secrets {
		t.secrets[nameOf(&in.Secrets[i])] = i
	}
	return t
}

func nameOf(o metav1.Object) types.NamespacedName {
	return types.NamespacedName{Namespace: o.GetNamespace(), Name: o.GetName()}
}

// byAge sorts by the precedence of the specification: the oldest first, then by namespace and name.
func byAge[T any, P interface {
	*T
	metav1.Object
}](objects []T) []P {
	out := make([]P, len(objects))
	for i := range objects {
		out[i] = P(&objects[i])
	}
	slices.SortFunc(out, func(a, b P) int { return compareAge(a, b) })
	return out
}

func compareAge(a, b metav1.Object) int {
	at, bt := a.GetCreationTimestamp(), b.GetCreationTimestamp()
	return cmp.Or(
		at.Time.Compare(bt.Time),
		cmp.Compare(a.GetNamespace()+"/"+a.GetName(), b.GetNamespace()+"/"+b.GetName()),
	)
}

func condition[T, R ~string](conditionType T, ok bool, reason R, message string, generation int64) metav1.Condition {
	status := metav1.ConditionFalse
	if ok {
		status = metav1.ConditionTrue
	}
	return metav1.Condition{
		Type:               string(conditionType),
		Status:             status,
		ObservedGeneration: generation,
		Reason:             string(reason),
		Message:            message,
	}
}

func refuse[R ~string](reason R, message string) *netapi.Refusal {
	return &netapi.Refusal{Reason: string(reason), Message: message}
}
