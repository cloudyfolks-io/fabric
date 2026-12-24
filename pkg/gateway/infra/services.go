// Package infra is what the gateway controller writes beside Envoy: one Service for each
// Gateway, and what that Service says about the Gateway.
package infra

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/validation"
	corev1apply "k8s.io/client-go/applyconfigurations/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gwv1 "sigs.k8s.io/gateway-api/apis/v1"

	gatewayapi "github.com/cloudyfolks-io/fabric/pkg/gateway"
	"github.com/cloudyfolks-io/fabric/pkg/gateway/ir"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

// fieldOwner is the field manager of the Services. What others write into them stays, except
// a port that no listener has.
const fieldOwner = "fabric-gateway"

// Apply makes the Services of the Gateways and adds their addresses to the statuses. The
// statuses name the Gateways that Fabric serves, so both lists are complete: a Service of a
// Gateway without a status is deleted. A Gateway without a listener keeps its Service as it
// is, so that a broken listener does not give the address away.
func Apply(ctx context.Context, c client.Client, gateways []gwv1.Gateway, listeners []ir.Listener, statuses map[types.NamespacedName]gwv1.GatewayStatus) error {
	list := &corev1.ServiceList{}
	if err := c.List(ctx, list, client.InNamespace(gatewayapi.Namespace), client.HasLabels{gatewayapi.ManagedByLabel}); err != nil {
		return fmt.Errorf("list the Services of the gateway: %w", err)
	}
	// The oldest first: translate reads the ports of Envoy from the same Services.
	slices.SortFunc(list.Items, func(a, b corev1.Service) int {
		return cmp.Or(a.CreationTimestamp.Compare(b.CreationTimestamp.Time), cmp.Compare(a.Name, b.Name))
	})
	existing := map[string]*corev1.Service{}
	var surplus []*corev1.Service
	for i := range list.Items {
		s := &list.Items[i]
		if owner := s.Labels[gatewayapi.ManagedByLabel]; existing[owner] == nil {
			existing[owner] = s
		} else {
			surplus = append(surplus, s)
		}
	}

	ports := map[types.NamespacedName][]ir.Listener{}
	for _, l := range listeners {
		ports[l.Gateway] = append(ports[l.Gateway], l)
	}

	var errs []error
	for i := range gateways {
		gw := &gateways[i]
		name := types.NamespacedName{Namespace: gw.Namespace, Name: gw.Name}
		status, ours := statuses[name]
		if !ours {
			continue
		}
		label := gatewayapi.ServiceLabelValue(gw.Namespace, gw.Name)
		service := existing[label]
		delete(existing, label)
		if len(ports[name]) != 0 {
			applied, err := applyService(ctx, c, gw, ports[name], service)
			if err != nil {
				errs = append(errs, fmt.Errorf("apply the Service of Gateway %s: %w", name, err))
				continue
			}
			service = applied
		}
		setStatus(&status, gw, service)
		statuses[name] = status
	}
	for _, s := range existing {
		surplus = append(surplus, s)
	}
	for _, s := range surplus {
		if err := client.IgnoreNotFound(c.Delete(ctx, s)); err != nil {
			errs = append(errs, fmt.Errorf("delete Service %s: %w", s.Name, err))
		}
	}
	return errors.Join(errs...)
}

// serviceName is the name of a new Service. The hash tells apart what the cut and the
// joining dash would make equal.
func serviceName(gw *gwv1.Gateway) string {
	sum := sha256.Sum256([]byte(gw.Namespace + "/" + gw.Name))
	suffix := "-" + hex.EncodeToString(sum[:4])
	name := "gw-" + strings.ReplaceAll(gw.Namespace+"-"+gw.Name, ".", "-")
	if limit := validation.DNS1035LabelMaxLength - len(suffix); len(name) > limit {
		name = name[:limit]
	}
	return name + suffix
}

func requestedAddresses(gw *gwv1.Gateway) []string {
	var out []string
	for _, a := range gw.Spec.Addresses {
		if (a.Type == nil || *a.Type == gwv1.IPAddressType) && a.Value != "" {
			out = append(out, a.Value)
		}
	}
	return out
}

// applyService writes the Service of a Gateway. existing is nil when there is none.
func applyService(ctx context.Context, c client.Client, gw *gwv1.Gateway, listeners []ir.Listener, existing *corev1.Service) (*corev1.Service, error) {
	labels, annotations := map[string]string{}, map[string]string{}
	if infrastructure := gw.Spec.Infrastructure; infrastructure != nil {
		for k, v := range infrastructure.Labels {
			labels[string(k)] = string(v)
		}
		for k, v := range infrastructure.Annotations {
			annotations[string(k)] = string(v)
		}
	}
	labels[gatewayapi.ManagedByLabel] = gatewayapi.ServiceLabelValue(gw.Namespace, gw.Name)

	spec := corev1apply.ServiceSpec().
		WithType(corev1.ServiceTypeLoadBalancer).
		WithExternalTrafficPolicy(corev1.ServiceExternalTrafficPolicyLocal).
		WithIPFamilyPolicy(corev1.IPFamilyPolicyPreferDualStack).
		WithSelector(map[string]string{"app.kubernetes.io/name": gatewayapi.EnvoyAppLabel})
	slices.SortFunc(listeners, func(a, b ir.Listener) int { return cmp.Compare(a.Port, b.Port) })
	for _, l := range listeners {
		spec.WithPorts(corev1apply.ServicePort().
			WithName(portName(l)).
			WithProtocol(corev1.ProtocolTCP).
			WithPort(l.Port).
			WithTargetPort(intstr.FromInt32(l.Bind)))
	}
	class := annotations[gatewayapi.LBClassAnnotation]
	if class != "" {
		spec.WithLoadBalancerClass(class)
	}
	if requested := requestedAddresses(gw); len(requested) != 0 {
		// The load balancer of Fabric reads the annotation, the others the field.
		if annotations[util.LoadBalancerIPsAnnotation] == "" {
			annotations[util.LoadBalancerIPsAnnotation] = strings.Join(requested, ",")
		}
		spec.WithLoadBalancerIP(requested[0])
	}

	name := serviceName(gw)
	if existing != nil {
		name = existing.Name
		had := ""
		if existing.Spec.LoadBalancerClass != nil {
			had = *existing.Spec.LoadBalancerClass
		}
		// A class cannot change. A class that no Gateway named is that of the cluster.
		if had != class && (class != "" || existing.Annotations[gatewayapi.LBClassAnnotation] != "") {
			if err := client.IgnoreNotFound(c.Delete(ctx, existing)); err != nil {
				return nil, err
			}
		} else if err := dropPorts(ctx, c, existing, listeners); err != nil {
			return nil, fmt.Errorf("remove the ports without a listener: %w", err)
		}
	}

	config := corev1apply.Service(name, gatewayapi.Namespace).WithLabels(labels).WithAnnotations(annotations).WithSpec(spec)
	if err := c.Apply(ctx, config, client.FieldOwner(fieldOwner), client.ForceOwnership); err != nil {
		return nil, err
	}
	applied := &corev1.Service{}
	if config.Status != nil {
		for _, i := range config.Status.LoadBalancer.Ingress {
			ingress := corev1.LoadBalancerIngress{}
			if i.IP != nil {
				ingress.IP = *i.IP
			}
			if i.Hostname != nil {
				ingress.Hostname = *i.Hostname
			}
			applied.Status.LoadBalancer.Ingress = append(applied.Status.LoadBalancer.Ingress, ingress)
		}
	}
	return applied, nil
}

// dropPorts leaves a Service that has a port without a listener with the ports of the
// listeners only. An apply keeps the ports that others wrote, and it fails when one of them
// has no name or the name of a port of ours, so this comes first.
func dropPorts(ctx context.Context, c client.Client, service *corev1.Service, listeners []ir.Listener) error {
	served := func(p corev1.ServicePort) bool {
		return p.Protocol == corev1.ProtocolTCP && slices.ContainsFunc(listeners, func(l ir.Listener) bool { return l.Port == p.Port })
	}
	if !slices.ContainsFunc(service.Spec.Ports, func(p corev1.ServicePort) bool { return !served(p) }) {
		return nil
	}
	next := service.DeepCopy()
	next.Spec.Ports = nil
	for _, l := range listeners {
		port := corev1.ServicePort{Name: portName(l), Protocol: corev1.ProtocolTCP, Port: l.Port, TargetPort: intstr.FromInt32(l.Bind)}
		if i := slices.IndexFunc(service.Spec.Ports, func(p corev1.ServicePort) bool { return served(p) && p.Port == l.Port }); i >= 0 {
			port.NodePort = service.Spec.Ports[i].NodePort
		}
		next.Spec.Ports = append(next.Spec.Ports, port)
	}
	return c.Patch(ctx, next, client.MergeFrom(service), client.FieldOwner(fieldOwner))
}

func portName(l ir.Listener) string { return fmt.Sprintf("p%d", l.Port) }

// setStatus adds the addresses of the Service to the status. A Gateway without an address,
// or without the one that it asks for, is not programmed.
func setStatus(status *gwv1.GatewayStatus, gw *gwv1.Gateway, service *corev1.Service) {
	// Empty and not nil: the Gateway has no address, also when it had one.
	status.Addresses = []gwv1.GatewayStatusAddress{}
	if service != nil {
		for _, i := range service.Status.LoadBalancer.Ingress {
			kind, value := gwv1.IPAddressType, i.IP
			if value == "" {
				kind, value = gwv1.HostnameAddressType, i.Hostname
			}
			status.Addresses = append(status.Addresses, gwv1.GatewayStatusAddress{Type: &kind, Value: value})
		}
	}

	var reason gwv1.GatewayConditionReason
	message := ""
	requested := requestedAddresses(gw)
	switch {
	case len(status.Addresses) == 0:
		reason, message = gwv1.GatewayReasonAddressNotAssigned, "the Service of the Gateway has no address"
	case len(requested) != 0 && !slices.ContainsFunc(status.Addresses, func(a gwv1.GatewayStatusAddress) bool { return slices.Contains(requested, a.Value) }):
		reason, message = gwv1.GatewayReasonAddressNotUsable, "the Service of the Gateway did not get "+strings.Join(requested, ", ")
	default:
		return
	}
	for i := range status.Conditions {
		c := &status.Conditions[i]
		if c.Type == string(gwv1.GatewayConditionProgrammed) && c.Status == metav1.ConditionTrue {
			c.Status, c.Reason, c.Message = metav1.ConditionFalse, string(reason), message
		}
	}
}
