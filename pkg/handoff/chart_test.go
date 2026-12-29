package handoff

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

// Validate rendered Jobs and DaemonSets against a disposable Kubernetes API.
// Helm lint alone does not catch invalid node field selector terms.
func TestHandoffChart(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("requires local Kubernetes binaries")
	}
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("requires Helm")
	}
	env := &envtest.Environment{UseExistingCluster: new(false)}
	cfg, err := env.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := env.Stop(); err != nil {
			t.Error(err)
		}
	})
	api, err := client.New(cfg, client.Options{})
	if err != nil {
		t.Fatal(err)
	}
	const chart = "../../charts/fabric"
	for _, phase := range []string{"prepare", "active", "closed", "remove", "active-service"} {
		t.Run(phase, func(t *testing.T) {
			service := phase == "active-service"
			args := []string{"template", "fabric", chart, "-f", chart + "/tests/values/handoff.yaml"}
			if service {
				phase = "active"
				args = append(args, "-f", chart+"/tests/values/handoff-service.yaml", "--set", "handoff.edge.service.namespace=default")
			}
			args = append(args, "--set", "namespace=default", "--set", "handoff.phase="+phase, "--set", "global.registry.imagePullSecrets[0]=example", "--show-only", "templates/handoff/handoff.yaml", "--show-only", "templates/handoff/collector.yaml")
			raw, err := exec.CommandContext(t.Context(), "helm", args...).Output()
			if err != nil {
				t.Fatal(err)
			}
			reader := yaml.NewYAMLOrJSONDecoder(bytes.NewReader(raw), 4096)
			var config, generation string
			receivers, observers := 0, 0
			for {
				obj := &unstructured.Unstructured{}
				if err := reader.Decode(obj); errors.Is(err, io.EOF) {
					break
				} else if err != nil {
					t.Fatal(err)
				}
				if obj.GetKind() == "" {
					continue
				}
				if err := api.Create(t.Context(), obj, client.DryRunAll); err != nil {
					t.Fatalf("%s: %v", obj.GetKind(), err)
				}
				switch obj.GetKind() {
				case "ConfigMap":
					if strings.HasPrefix(obj.GetName(), "fabric-handoff-collector-") {
						continue
					}
					config, _, err = unstructured.NestedString(obj.Object, "data", "config.json")
				case "Deployment":
					receivers++
					token, ok, _ := unstructured.NestedBool(obj.Object, "spec", "template", "spec", "automountServiceAccountToken")
					if host, _, _ := unstructured.NestedBool(obj.Object, "spec", "template", "spec", "hostNetwork"); host || token || !ok {
						t.Fatal("collector must be isolated from the host network and API")
					}
					containers, _, err := unstructured.NestedSlice(obj.Object, "spec", "template", "spec", "containers")
					if err != nil || len(containers) != 1 {
						t.Fatal("expected a single collector")
					}
					mounts, _, _ := unstructured.NestedSlice(containers[0].(map[string]any), "volumeMounts")
					receiver := ""
					for _, mount := range mounts {
						m := mount.(map[string]any)
						if m["mountPath"] == "/run/frr" {
							receiver, _ = m["subPath"].(string)
						}
					}
					if receiver != fmt.Sprintf("100.65.0.2%d", receivers) {
						t.Fatalf("unexpected receiver socket path %q", receiver)
					}
				case "Lease":
					if obj.GetName() != leaseName {
						observers++
					}
					if generation != "" && generation != obj.GetAnnotations()[generationKey] {
						t.Fatal("generation mismatch between Lease objects")
					}
					generation = obj.GetAnnotations()[generationKey]
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			plan, err := readConfig([]byte(config))
			if err != nil {
				t.Fatal(err)
			}
			if service != (plan.Edge.Service != nil) || service && observers != 3 || !service && observers != 0 {
				t.Fatal("wrong Service observation plan")
			}
			if service {
				reserved := strings.Replace(config, "svc-edge", "fhvAAAAAAAAAAAA", 1)
				if _, err := readConfig([]byte(reserved)); err == nil {
					t.Fatal("admitted a reserved listener interface")
				}
			}
			if plan.Northbound != "ssl:192.0.2.90:6641" || plan.Southbound != "ssl:192.0.2.90:6642" ||
				!slices.Equal(plan.Gateways, []string{"worker-a", "worker-b", "worker-c"}) {
				t.Fatal("endpoints and selected nodes must be in the immutable configuration")
			}
			if receivers != 3 || plan.Edge.ControlVLAN != 31 || plan.Edge.TransitVLAN != 30 || plan.Edge.TransitSwitch != "public-transit" ||
				!slices.Equal(plan.Collector.Receivers, []string{"100.65.0.21", "100.65.0.22", "100.65.0.23"}) {
				t.Fatal("BGP control and CGNAT transit must remain separate")
			}
			for _, bad := range []string{
				config + "{}",
				strings.Replace(config, `"controlVLAN":31`, `"controlVLAN":30`, 1),
				strings.Replace(config, "100.65.0.22", "100.65.0.11", 1),
				strings.Replace(config, `"edge":{`, `"edge":{"bindings":[],`, 1),
				strings.Replace(config, "worker-b", "worker-a", 1),
				strings.Replace(config, "northbound", "unknown", 1),
			} {
				if _, err := readConfig([]byte(bad)); err == nil {
					t.Fatal("accepted invalid handoff configuration")
				}
			}
			path := t.TempDir() + "/config.json"
			if err := os.WriteFile(path, []byte(config), 0o600); err != nil {
				t.Fatal(err)
			}
			for _, test := range []struct{ node, nb, sb string }{
				{"worker-a", "old", plan.Southbound},
				{"worker-a", plan.Northbound, "old"},
				{"removed", plan.Northbound, plan.Southbound},
			} {
				t.Setenv("NODE_NAME", test.node)
				if err := Run(t.Context(), "run", path, "default", test.nb, test.sb); err == nil || !strings.Contains(err.Error(), "approved plan") {
					t.Fatalf("unexpected result for stale pod %v: %v", test, err)
				}
			}
			if generation != fmt.Sprintf("%s-%s", phase, digest([]byte(config))) {
				t.Fatalf("generation mismatch %s", generation)
			}
		})
	}
}
