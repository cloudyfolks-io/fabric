package translate

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"slices"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	gwv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/cloudyfolks-io/fabric/pkg/gateway/ir"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
)

type listener struct {
	gwv1.Listener
	gateway *gateway
	set     *listenerSet // nil: of the Gateway itself
	host    string

	supported    []gwv1.RouteGroupKind
	invalidKinds bool
	refusal      *netapi.Refusal // not accepted
	conflict     *netapi.Refusal
	unresolved   *netapi.Refusal // of the certificates
	secrets      []string
	routes       map[types.NamespacedName]*attachment
}

func newListener(g *gateway, set *listenerSet, spec gwv1.Listener) *listener {
	l := &listener{
		Listener:  spec,
		gateway:   g,
		set:       set,
		host:      string(deref(spec.Hostname, "")),
		supported: []gwv1.RouteGroupKind{},
		routes:    map[types.NamespacedName]*attachment{},
	}
	if spec.Protocol != gwv1.HTTPProtocolType && spec.Protocol != gwv1.HTTPSProtocolType {
		l.refusal = refuse(gwv1.ListenerReasonUnsupportedProtocol, "the protocols are HTTP and HTTPS")
		return l
	}
	group := gwv1.Group(gwv1.GroupName)
	httpRoute := gwv1.RouteGroupKind{Group: &group, Kind: kindHTTPRoute}
	if spec.AllowedRoutes == nil || len(spec.AllowedRoutes.Kinds) == 0 {
		l.supported = []gwv1.RouteGroupKind{httpRoute}
		return l
	}
	for _, k := range spec.AllowedRoutes.Kinds {
		if deref(k.Group, group) != group || k.Kind != kindHTTPRoute {
			l.invalidKinds = true
		} else if len(l.supported) == 0 {
			l.supported = []gwv1.RouteGroupKind{httpRoute}
		}
	}
	return l
}

func (l *listener) programmed() bool {
	return l.gateway.refusal == nil && l.refusal == nil && l.conflict == nil && l.unresolved == nil
}

func (l *listener) acceptedRoutes() int32 {
	var n int32
	for _, a := range l.routes {
		if !a.route.allRefused {
			n++
		}
	}
	return n
}

func (l *listener) namespace() string {
	if l.set != nil {
		return l.set.object.Namespace
	}
	return l.gateway.object.Namespace
}

type portName struct {
	port int32
	host string
}

// conflicts gives each port one protocol and each name on it one listener. The Gateway comes
// before its ListenerSets and an older ListenerSet before a newer one, so that a later object
// never takes a name that is served. Listeners of one object that cannot live together are all refused.
func (t *translation) conflicts() {
	for _, g := range t.served {
		protocols := map[int32]gwv1.ProtocolType{}
		names := map[portName]bool{}
		for start := 0; start < len(g.listeners); {
			end := start + 1
			for end < len(g.listeners) && g.listeners[end].set == g.listeners[start].set {
				end++
			}
			own := slices.DeleteFunc(slices.Clone(g.listeners[start:end]), func(l *listener) bool { return l.refusal != nil })
			start = end

			var open []*listener
			for _, l := range own {
				switch protocol, taken := protocols[l.Port]; {
				case taken && protocol != l.Protocol:
					l.conflict = refuse(gwv1.ListenerReasonProtocolConflict, "an older listener uses the port with another protocol")
				case names[portName{l.Port, l.host}]:
					l.conflict = refuse(gwv1.ListenerReasonHostnameConflict, "an older listener has this hostname on the port")
				default:
					open = append(open, l)
				}
			}
			for _, a := range open {
				for _, b := range open {
					switch {
					case a == b || a.Port != b.Port:
					case a.Protocol != b.Protocol:
						a.conflict = refuse(gwv1.ListenerReasonProtocolConflict, "listeners use the port with different protocols")
					case a.host == b.host:
						a.conflict = refuse(gwv1.ListenerReasonHostnameConflict, "listeners have the same hostname on the port")
					}
				}
			}
			for _, l := range own {
				if l.conflict == nil {
					names[portName{l.Port, l.host}] = true
					protocols[l.Port] = l.Protocol
				}
			}
		}
	}
}

func (t *translation) certificates() {
	for _, g := range t.served {
		for _, l := range g.listeners {
			if l.Protocol != gwv1.HTTPSProtocolType || l.refusal != nil {
				continue
			}
			// Ignoring a wanted check of client certificates would let everybody in.
			if validatesClients(g.object, l.Port) {
				l.refusal = refuse(gwv1.ListenerReasonUnsupportedValue, "client certificates are not supported")
				continue
			}
			t.certificate(l)
		}
	}
}

func validatesClients(g *gwv1.Gateway, port int32) bool {
	if g.Spec.TLS == nil || g.Spec.TLS.Frontend == nil {
		return false
	}
	frontend := g.Spec.TLS.Frontend
	for _, p := range frontend.PerPort {
		if p.Port == port {
			return p.TLS.Validation != nil
		}
	}
	return frontend.Default.Validation != nil
}

func (t *translation) certificate(l *listener) {
	invalid := func(message string) {
		l.unresolved = refuse(gwv1.ListenerReasonInvalidCertificateRef, message)
	}
	if l.TLS == nil || len(l.TLS.CertificateRefs) == 0 {
		invalid("an HTTPS listener needs a certificateRef")
		return
	}
	if deref(l.TLS.Mode, gwv1.TLSModeTerminate) != gwv1.TLSModeTerminate {
		invalid("the TLS mode of an HTTPS listener is Terminate")
		return
	}
	kind := kindGateway
	if l.set != nil {
		kind = kindListenerSet
	}
	var found []ir.Secret
	for _, ref := range l.TLS.CertificateRefs {
		if deref(ref.Group, "") != "" || deref(ref.Kind, "Secret") != "Secret" {
			invalid("a certificateRef names a Secret")
			return
		}
		name := types.NamespacedName{Namespace: string(deref(ref.Namespace, gwv1.Namespace(l.namespace()))), Name: string(ref.Name)}
		// Before the lookup: without a grant nobody learns whether the Secret exists.
		if name.Namespace != l.namespace() && !t.granted(kind, l.namespace(), "Secret", name) {
			l.unresolved = refuse(gwv1.ListenerReasonRefNotPermitted, "no ReferenceGrant allows the Secret "+name.String())
			return
		}
		i, ok := t.secrets[name]
		if !ok {
			invalid("no Secret " + name.String())
			return
		}
		secret := &t.in.Secrets[i]
		if err := checkKeyPair(secret); err != nil {
			invalid("Secret " + name.String() + ": " + err.Error())
			return
		}
		found = append(found, ir.Secret{Name: name.String(), Cert: secret.Data[corev1.TLSCertKey], Key: secret.Data[corev1.TLSPrivateKeyKey]})
	}
	for _, s := range found {
		l.secrets = append(l.secrets, s.Name)
		t.usedCerts[s.Name] = s
	}
}

// checkKeyPair refuses what Envoy would refuse: one bad certificate would reject the whole
// configuration.
func checkKeyPair(secret *corev1.Secret) error {
	if secret.Type != corev1.SecretTypeTLS {
		return errors.New("the type is not kubernetes.io/tls")
	}
	pair, err := tls.X509KeyPair(secret.Data[corev1.TLSCertKey], secret.Data[corev1.TLSPrivateKeyKey])
	if err != nil {
		return err
	}
	blocks := 0
	for rest := secret.Data[corev1.TLSCertKey]; ; {
		var block *pem.Block
		if block, rest = pem.Decode(rest); block == nil {
			break
		}
		blocks++
		if block.Type != "CERTIFICATE" {
			continue
		}
		if _, err := x509.ParseCertificate(block.Bytes); err != nil {
			return err
		}
	}
	// pem.Decode passes over a block that is broken or cut off. Envoy does not.
	if bytes.Count(secret.Data[corev1.TLSCertKey], []byte("-----BEGIN")) != blocks {
		return errors.New("tls.crt holds a broken PEM block")
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		return err
	}
	switch key := leaf.PublicKey.(type) {
	case *rsa.PublicKey:
		if key.N.BitLen() < 2048 {
			return errors.New("an RSA key needs 2048 bits")
		}
	case *ecdsa.PublicKey:
		if key.Curve != elliptic.P256() && key.Curve != elliptic.P384() && key.Curve != elliptic.P521() {
			return errors.New("an ECDSA key uses P-256, P-384 or P-521")
		}
	default:
		return errors.New("the key is RSA or ECDSA")
	}
	return nil
}

func (l *listener) status() gwv1.ListenerStatus {
	generation := l.gateway.object.Generation
	if l.set != nil {
		generation = l.set.object.Generation
	}
	accepted := condition(gwv1.ListenerConditionAccepted, true, gwv1.ListenerReasonAccepted, "", generation)
	conflicted := condition(gwv1.ListenerConditionConflicted, false, gwv1.ListenerReasonNoConflicts, "", generation)
	resolved := condition(gwv1.ListenerConditionResolvedRefs, true, gwv1.ListenerReasonResolvedRefs, "", generation)
	programmed := condition(gwv1.ListenerConditionProgrammed, true, gwv1.ListenerReasonProgrammed, "", generation)
	if l.invalidKinds {
		resolved = condition(gwv1.ListenerConditionResolvedRefs, false, gwv1.ListenerReasonInvalidRouteKinds, "the only kind of route is HTTPRoute", generation)
	}
	if r := l.unresolved; r != nil {
		resolved = condition(gwv1.ListenerConditionResolvedRefs, false, r.Reason, r.Message, generation)
	}
	if r := l.refusal; r != nil {
		accepted = condition(gwv1.ListenerConditionAccepted, false, r.Reason, r.Message, generation)
	}
	if r := l.conflict; r != nil {
		accepted = condition(gwv1.ListenerConditionAccepted, false, r.Reason, r.Message, generation)
		conflicted = condition(gwv1.ListenerConditionConflicted, true, r.Reason, r.Message, generation)
	}
	if !l.programmed() {
		programmed = condition(gwv1.ListenerConditionProgrammed, false, gwv1.ListenerReasonInvalid, "", generation)
	}
	return gwv1.ListenerStatus{
		Name:           l.Name,
		SupportedKinds: l.supported,
		AttachedRoutes: l.acceptedRoutes(),
		Conditions:     []metav1.Condition{accepted, conflicted, resolved, programmed},
	}
}

func (t *translation) listenerStatuses() {
	for _, g := range t.served {
		status := gwv1.GatewayStatus{}
		// Listeners of ListenerSets can make the Gateway programmed, but not invalid.
		programmed, own := 0, 0
		for _, l := range g.listeners {
			if l.programmed() {
				programmed++
			}
			if l.set == nil {
				status.Listeners = append(status.Listeners, l.status())
				if l.programmed() {
					own++
				}
			}
		}
		generation := g.object.Generation
		accepted := condition(gwv1.GatewayConditionAccepted, true, gwv1.GatewayReasonAccepted, "", generation)
		ready := condition(gwv1.GatewayConditionProgrammed, programmed > 0, gwv1.GatewayReasonProgrammed, "", generation)
		if own < len(status.Listeners) {
			accepted = condition(gwv1.GatewayConditionAccepted, programmed > 0, gwv1.GatewayReasonListenersNotValid, "not every listener is programmed", generation)
		}
		if programmed == 0 {
			ready = condition(gwv1.GatewayConditionProgrammed, false, gwv1.GatewayReasonInvalid, "", generation)
		}
		if r := g.refusal; r != nil {
			accepted = condition(gwv1.GatewayConditionAccepted, false, r.Reason, r.Message, generation)
		}
		status.Conditions = []metav1.Condition{accepted, ready}
		attached := g.attached
		status.AttachedListenerSets = &attached
		t.status.Gateways[g.name] = status
	}
}

// listenerSetStatuses also counts the accepted ListenerSets of each Gateway.
func (t *translation) listenerSetStatuses() {
	for name, set := range t.sets {
		generation := set.object.Generation
		status := gwv1.ListenerSetStatus{}
		programmed := 0
		for _, l := range set.listeners {
			if l.programmed() {
				programmed++
			}
			status.Listeners = append(status.Listeners, gwv1.ListenerEntryStatus(l.status()))
		}
		refusal := set.refusal
		if refusal == nil && programmed == 0 {
			refusal = refuse(gwv1.ListenerSetReasonListenersNotValid, "no listener is valid")
		}
		if refusal == nil {
			set.gateway.attached++
			status.Conditions = []metav1.Condition{
				condition(gwv1.ListenerSetConditionAccepted, true, gwv1.ListenerSetReasonAccepted, "", generation),
				condition(gwv1.ListenerSetConditionProgrammed, true, gwv1.ListenerSetReasonProgrammed, "", generation),
			}
		} else {
			status.Conditions = []metav1.Condition{
				condition(gwv1.ListenerSetConditionAccepted, false, refusal.Reason, refusal.Message, generation),
				condition(gwv1.ListenerSetConditionProgrammed, false, refusal.Reason, refusal.Message, generation),
			}
		}
		t.status.ListenerSets[name] = status
	}
}
