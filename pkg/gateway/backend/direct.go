// Package backend makes the backends of routes reachable for Envoy.
package backend

import (
	"context"
	"net/netip"
	"slices"
	"sync"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gwv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/cloudyfolks-io/fabric/pkg/gateway/translate"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
)

// Direct resolves backends of the default VPC, whose pod addresses Envoy reaches itself.
type Direct struct {
	Reader client.Reader
	// Router is the router of the default VPC.
	Router string
	// PlatformNamespaces are the namespaces whose Services may have hostNetwork endpoints
	// and endpoints without a pod.
	PlatformNamespaces func() []string

	mu       sync.RWMutex
	resolved map[translate.BackendKey]result
}

var _ translate.BackendResolver = (*Direct)(nil)

type result struct {
	endpoints []netip.AddrPort
	refusal   *netapi.Refusal
}

// Sync resolves the wanted backends.
func (d *Direct) Sync(ctx context.Context, want []translate.BackendKey) error {
	resolved := make(map[translate.BackendKey]result, len(want))
	for _, key := range want {
		r, err := d.resolve(ctx, key)
		if err != nil {
			return err
		}
		resolved[key] = r
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.resolved = resolved
	return nil
}

// Endpoints returns what Sync found.
func (d *Direct) Endpoints(key translate.BackendKey) (translate.Backends, *netapi.Refusal) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	r, ok := d.resolved[key]
	if !ok {
		return translate.Backends{}, refuse(gwv1.RouteReasonBackendNotFound, "the backend is not resolved").refusal
	}
	return translate.Backends{Addresses: r.endpoints}, r.refusal
}

// Sources is empty: Envoy reaches the default VPC from the address of its pod.
func (d *Direct) Sources(string) map[string]netip.Addr {
	return nil
}

func refuse(reason gwv1.RouteConditionReason, message string) result {
	return result{refusal: &netapi.Refusal{Reason: string(reason), Message: message}}
}

func (d *Direct) resolve(ctx context.Context, key translate.BackendKey) (result, error) {
	name := types.NamespacedName{Namespace: key.Namespace, Name: key.Service}
	svc := &corev1.Service{}
	if err := d.Reader.Get(ctx, name, svc); err != nil {
		if k8serrors.IsNotFound(err) {
			return refuse(gwv1.RouteReasonBackendNotFound, "Service "+name.String()+" does not exist"), nil
		}
		return result{}, err
	}
	if svc.Spec.Type == corev1.ServiceTypeExternalName {
		return refuse(gwv1.RouteReasonUnsupportedValue, "Service "+name.String()+" is of type ExternalName"), nil
	}
	port := slices.IndexFunc(svc.Spec.Ports, func(p corev1.ServicePort) bool {
		return p.Port == key.Port && (p.Protocol == corev1.ProtocolTCP || p.Protocol == "")
	})
	if port < 0 {
		return refuse(gwv1.RouteReasonBackendNotFound, "Service "+name.String()+" has no such TCP port"), nil
	}

	list := &discoveryv1.EndpointSliceList{}
	if err := d.Reader.List(ctx, list, client.InNamespace(key.Namespace), client.MatchingLabels{discoveryv1.LabelServiceName: key.Service}); err != nil {
		return result{}, err
	}
	platform := slices.Contains(d.PlatformNamespaces(), key.Namespace)
	var endpoints []netip.AddrPort
	rejected := ""
	for _, s := range list.Items {
		target := slices.IndexFunc(s.Ports, func(p discoveryv1.EndpointPort) bool {
			return p.Port != nil && (p.Name == nil && svc.Spec.Ports[port].Name == "" || p.Name != nil && *p.Name == svc.Spec.Ports[port].Name)
		})
		if target < 0 {
			continue
		}
		for _, e := range s.Endpoints {
			if e.Conditions.Ready != nil && !*e.Conditions.Ready || len(e.Addresses) == 0 {
				continue
			}
			// The first address is the one to use.
			address, err := netip.ParseAddr(e.Addresses[0])
			if err != nil {
				continue
			}
			ok, why, err := d.permitted(ctx, key.Namespace, address, e.TargetRef, platform)
			if err != nil {
				return result{}, err
			}
			if why != "" {
				rejected = why
			}
			if ok {
				endpoints = append(endpoints, netip.AddrPortFrom(address, uint16(*s.Ports[target].Port))) // #nosec G115 -- a port number
			}
		}
	}
	// Forged entries beside real pods are left out; a backend with nothing else says why.
	if len(endpoints) == 0 && rejected != "" {
		return refuse(gwv1.RouteReasonUnsupportedValue, "Service "+name.String()+": "+rejected), nil
	}
	slices.SortFunc(endpoints, netip.AddrPort.Compare)
	return result{endpoints: slices.Compact(endpoints)}, nil
}

// permitted says whether Envoy may connect to an address of an EndpointSlice. A tenant
// writes the slices of its namespace, so the address must be one of a pod there.
func (d *Direct) permitted(ctx context.Context, namespace string, address netip.Addr, ref *corev1.ObjectReference, platform bool) (bool, string, error) {
	if ref == nil {
		if platform {
			return true, "", nil
		}
		return false, "an endpoint names no pod", nil
	}
	if ref.Kind != "Pod" || ref.Namespace != "" && ref.Namespace != namespace {
		return false, "an endpoint is not a pod of the namespace", nil
	}
	pod := &corev1.Pod{}
	if err := d.Reader.Get(ctx, types.NamespacedName{Namespace: namespace, Name: ref.Name}, pod); err != nil {
		// The slice of a deleted pod is behind.
		return false, "", client.IgnoreNotFound(err)
	}
	// Fabric releases the address of a pod that is finished or past its deletion grace and may
	// give it to a pod of another namespace, while the status of the pod keeps it. A deleting
	// pod counts as gone at once: nothing tells us when its grace ends.
	if pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed || !pod.DeletionTimestamp.IsZero() {
		return false, "", nil
	}
	if !slices.ContainsFunc(pod.Status.PodIPs, func(ip corev1.PodIP) bool {
		got, err := netip.ParseAddr(ip.IP)
		return err == nil && got == address
	}) {
		return false, "an endpoint address is not of its pod", nil
	}
	if pod.Spec.HostNetwork {
		if platform {
			return true, "", nil
		}
		return false, "a pod uses the host network", nil
	}
	if router, _, _, ok := netapi.Attachment(pod); !ok || router != d.Router {
		return false, "a pod is not in the default VPC", nil
	}
	return true, "", nil
}
