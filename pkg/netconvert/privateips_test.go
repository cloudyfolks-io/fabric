package netconvert

import (
	"maps"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
)

func blockedVips(p *Plan) []Finding {
	return slices.DeleteFunc(slices.Clone(p.Report.Blocked), func(f Finding) bool { return !strings.Contains(f.Object, "/Vip ") })
}

func skipped(p *Plan, object string) string {
	for _, f := range p.Report.Skipped {
		if f.Object == object {
			return f.Reason
		}
	}
	return ""
}

func vip(name string, spec obj) obj {
	full := obj{"namespace": tenantA, "subnet": web, "type": "", "v4ip": "10.1.0.50", "macAddress": "02:00:00:00:05:01"}
	maps.Copy(full, spec)
	return engine("Vip", name, full)
}

// launcher is a virt-launcher pod of vm that names the vips.
func launcher(name, vm, vips, phase string) obj {
	out := object("v1", "Pod", tenantA, name, nil, obj{
		"fabric.cloudyfolks.io/logical_switch": web, "fabric.cloudyfolks.io/aaps": vips,
	})
	out["metadata"].(obj)["ownerReferences"] = []any{obj{"apiVersion": "kubevirt.io/v1", "kind": "VirtualMachineInstance", "name": vm, "uid": "u-" + vm, "controller": true}}
	out["status"] = obj{"phase": phase}
	return out
}

func bare(name, vips string) obj {
	out := object("v1", "Pod", tenantA, name, nil, obj{"fabric.cloudyfolks.io/logical_switch": web, "fabric.cloudyfolks.io/aaps": vips})
	out["status"] = obj{"phase": "Running"}
	return out
}

func holderNames(pip *netv1.PrivateIP) []string {
	var out []string
	for _, h := range pip.Spec.Holders {
		out = append(out, h.Kind+"/"+h.Name)
	}
	return out
}

// A virtual machine that was migrated has several virt-launcher pods, and a finished one
// stays until somebody removes it.
func TestAVipWithAllowedAddressPairsBecomesAPrivateIP(t *testing.T) {
	p := convert(t, Options{},
		vip("lb-10", nil), vip("lb-25", obj{"v4ip": "10.1.0.51", "macAddress": "02:00:00:00:05:02"}),
		launcher("virt-launcher-a-1", "a", "lb-10, lb-25", "Succeeded"),
		launcher("virt-launcher-a-2", "a", "lb-10,lb-25", "Running"),
		launcher("virt-launcher-a-3", "a", "lb-10,lb-25", "Running"),
		launcher("virt-launcher-b-1", "b", "lb-10", "Running"),
		launcher("virt-launcher-gone", "gone", "lb-10", "Failed"),
		bare("plain", "lb-25"),
	)
	require.Empty(t, blockedVips(p))

	pip := find[*netv1.PrivateIP](t, p, "lb-10")
	require.Equal(t, tenantA, pip.Namespace)
	require.Equal(t, web, pip.Spec.SubnetRef.Name)
	require.Equal(t, "10.1.0.50", pip.Spec.Address)
	require.Equal(t, []string{"VirtualMachine/a", "VirtualMachine/b"}, holderNames(pip))
	require.Equal(t, []string{"10.1.0.50"}, pip.Status.Addresses)
	require.Equal(t, "02:00:00:00:05:01", pip.Status.MAC)
	require.Equal(t, []string{"Pod/plain", "VirtualMachine/a"}, holderNames(find[*netv1.PrivateIP](t, p, "lb-25")))
}

func TestAVipWithoutHolders(t *testing.T) {
	p := convert(t, Options{},
		vip("reserved", nil),
		vip("stopped", obj{"v4ip": "10.1.0.52"}),
		object("kubevirt.io/v1", "VirtualMachine", tenantA, "off", obj{"template": obj{"metadata": obj{"annotations": obj{"fabric.cloudyfolks.io/aaps": "stopped"}}}}, nil),
	)
	require.Empty(t, blockedVips(p))
	require.Empty(t, find[*netv1.PrivateIP](t, p, "reserved").Spec.Holders)
	require.Empty(t, find[*netv1.PrivateIP](t, p, "stopped").Spec.Holders)
	require.Contains(t, skipped(p, "fabric.cloudyfolks.io/Vip stopped"), tenantA+"/off")
}

// Pods that name such a Vip were no virtual parents in 1.2.x, so they are no holders, and
// the operator learns which they are: port security of one of them may hold the address.
func TestPodsThatNameAVipAndAreNoHolder(t *testing.T) {
	left := launcher("virt-launcher-a-1", "a", "selected", "Running")
	web := bare("web", "selected")
	web["metadata"].(obj)["labels"] = obj{"app": "web"}
	p := convert(t, Options{},
		vip("selected", obj{"selector": []any{"app:web"}}), left, web,
		object("kubevirt.io/v1", "VirtualMachine", tenantA, "a", obj{"template": obj{"metadata": obj{"annotations": obj{"fabric.cloudyfolks.io/aaps": "selected"}}}}, nil),
		vip("loose", obj{"v4ip": "10.1.0.51", "namespace": ""}), bare("plain", "loose"),
	)
	require.Empty(t, blockedVips(p))

	require.Equal(t, []string{"Pod/web"}, holderNames(find[*netv1.PrivateIP](t, p, "selected")))
	require.Empty(t, find[*netv1.PrivateIP](t, p, "loose").Spec.Holders)
	var reasons []string
	for _, f := range p.Report.Skipped {
		if strings.Contains(f.Object, "/Vip ") {
			reasons = append(reasons, f.Object+": "+f.Reason)
		}
	}
	require.Len(t, reasons, 2)
	require.Contains(t, reasons[0], "Vip loose: the pod "+tenantA+"/plain")
	require.Contains(t, reasons[0], "no spec.namespace")
	require.Contains(t, reasons[1], "Vip selected: the pod "+tenantA+"/virt-launcher-a-1")
	require.Contains(t, reasons[1], "selector")
}

func TestTheHealthCheckSourceIsLeftToTheController(t *testing.T) {
	p := convert(t, Options{}, vip(web, obj{"namespace": ""}))
	require.Empty(t, blockedVips(p))
	require.Contains(t, skipped(p, "fabric.cloudyfolks.io/Vip "+web), "taken over by the controller")
	for _, o := range p.Objects {
		require.NotEqual(t, "PrivateIP", o.GetObjectKind().GroupVersionKind().Kind)
	}
}

func TestVipsThatNoPrivateIPCanHold(t *testing.T) {
	many := []obj{vip("lb", nil)}
	for i := range 9 {
		many = append(many, bare("p"+strconv.Itoa(i), "lb"))
	}
	replaced := bare("web-7d9f-x", "lb")
	replaced["metadata"].(obj)["ownerReferences"] = []any{obj{"apiVersion": "apps/v1", "kind": "ReplicaSet", "name": "web-7d9f", "uid": "u", "controller": true}}
	own := bare("pinned", "")
	own["metadata"].(obj)["annotations"].(obj)["fabric.cloudyfolks.io/vip"] = "lb"

	for name, c := range map[string]struct {
		objects []obj
		reason  string
	}{
		"more holders than fit":   {many, "9 holders"},
		"a name that changes":     {[]obj{vip("lb", nil), replaced}, "ReplicaSet"},
		"the address of a pod":    {[]obj{vip("lb", nil), own}, "as its own"},
		"holders elsewhere":       {[]obj{vip("lb", obj{"namespace": "platform"})}, "namespace platform"},
		"no converted Subnet":     {[]obj{vip("lb", obj{"subnet": "ovn-default", "v4ip": "10.16.0.9"})}, "is not converted"},
		"an internal kind of Vip": {[]obj{vip("lb", obj{"type": "switch_lb_vip", "subnet": tenantA + "-main-lb", "v4ip": "100.69.0.99"})}, "switch_lb_vip"},
	} {
		t.Run(name, func(t *testing.T) {
			reason := blocked(convert(t, Options{}, c.objects...), "fabric.cloudyfolks.io/Vip lb")
			require.Contains(t, reason, c.reason)
		})
	}
}
