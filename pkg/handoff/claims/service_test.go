package claims

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
)

func TestIndex(t *testing.T) {
	const ip = "192.0.2.38"
	svc := corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name: "rlr-web", Namespace: "customer", UID: "12345abc-1234-1234-1234-0123456789ab",
			Annotations: map[string]string{routerVIP: ip, router: "tenant-a", vpc: "tenant-a"},
		},
		Spec: corev1.ServiceSpec{
			Type: corev1.ServiceTypeClusterIP, ClusterIP: "None", ClusterIPs: []string{"None"},
			Ports: []corev1.ServicePort{{Protocol: "TCP", Port: 80, TargetPort: intstr.FromInt32(8000)}, {Protocol: "TCP", Port: 443, TargetPort: intstr.FromInt32(8443)}},
		},
	}
	items := &corev1.ServiceList{ListMeta: metav1.ListMeta{ResourceVersion: "1"}, Items: []corev1.Service{svc}}
	owner := Index(items)[ip]
	if owner == nil || owner.Router != "tenant-a" || owner.Identity != "customer/rlr-web/"+string(svc.UID) ||
		len(owner.Listeners) != 2 || owner.Listeners["tcp/"+ip+":80"] != 8000 || owner.Listeners["tcp/"+ip+":443"] != 8443 {
		t.Fatal(owner)
	}
	for _, key := range []string{routerVIP, switchVIP, loadBalancerIPs, KubeVIP} {
		competing := corev1.Service{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{key: "192.0.2.12, " + ip}}}
		for _, pair := range [][]corev1.Service{{svc, competing}, {competing, svc}, {svc, competing, svc}} {
			list := items.DeepCopy()
			list.Items = pair
			if Index(list)[ip] != nil {
				t.Errorf("accepted competitor in %s", key)
			}
		}
	}
	for name, change := range map[string]func(*corev1.ServiceList){
		"partial":         func(l *corev1.ServiceList) { l.Continue = "token" },
		"unversioned":     func(l *corev1.ServiceList) { l.ResourceVersion = "" },
		"deleted":         func(l *corev1.ServiceList) { l.Items = nil },
		"terminating":     func(l *corev1.ServiceList) { l.Items[0].DeletionTimestamp = &metav1.Time{} },
		"duplicate":       func(l *corev1.ServiceList) { l.Items = append(l.Items, svc) },
		"named port":      func(l *corev1.ServiceList) { l.Items[0].Spec.Ports[0].TargetPort = intstr.FromString("web") },
		"zero target":     func(l *corev1.ServiceList) { l.Items[0].Spec.Ports[0].TargetPort = intstr.FromInt32(0) },
		"duplicate ports": func(l *corev1.ServiceList) { l.Items[0].Spec.Ports[1].Port = 80 },
		"different VPC":   func(l *corev1.ServiceList) { l.Items[0].Annotations[vpc] = "tenant-b" },
		"other router":    func(l *corev1.ServiceList) { l.Items[0].Annotations[router] = "tenant-b" },
		"extra address":   func(l *corev1.ServiceList) { l.Items[0].Spec.ExternalIPs = []string{ip} },
		"other ingress": func(l *corev1.ServiceList) {
			var other corev1.Service
			other.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{IP: ip}}
			l.Items = append(l.Items, other)
		},
		"other class": func(l *corev1.ServiceList) {
			var other corev1.Service
			other.Spec.LoadBalancerIP = ip
			l.Items = append(l.Items, other)
		},
	} {
		t.Run(name, func(t *testing.T) {
			list := items.DeepCopy()
			change(list)
			if Index(list)[ip] != nil {
				t.Error("accepted invalid Service")
			}
		})
	}
}
