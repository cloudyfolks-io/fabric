// Package access_test proves who the chart lets write what: the admission policies and
// the roles of charts/fabric/templates, on a test API server.
package access_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"text/template"
	"time"

	"github.com/stretchr/testify/require"
	authorizationv1 "k8s.io/api/authorization/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi/netapitest"
)

const (
	root      = "../../.."
	namespace = "kube-system"

	tenant = "tenant"
	editor = "editor"
	viewer = "viewer"
)

var (
	fabricAccounts = []string{
		"system:serviceaccount:kube-system:ovn",
		"system:serviceaccount:kube-system:fabric-cni",
		"system:serviceaccount:kube-system:fabric-frr",
		"system:serviceaccount:kube-system:fabric-post-delete-hook",
	}
	garbageCollectors = []string{
		"system:kube-controller-manager",
		"system:serviceaccount:kube-system:generic-garbage-collector",
	}
	namespaceController = "system:serviceaccount:kube-system:namespace-controller"
	otherAccounts       = []string{
		tenant,
		"system:serviceaccount:default:ovn",
		"system:serviceaccount:kube-system:fabric-app",
		"system:serviceaccount:kube-system:ovn-ovs",
	}
)

func TestMain(m *testing.M) { netapitest.Main(m) }

// render fills in the values that the access templates use.
func render(t *testing.T, file string, lockRecords bool) string {
	t.Helper()
	text, err := os.ReadFile(filepath.Join(root, "charts/fabric/templates", file))
	require.NoError(t, err)
	tmpl, err := template.New(file).Option("missingkey=error").
		Funcs(template.FuncMap{"include": func(string, any) string { return "true" }}).
		Parse(string(text))
	require.NoError(t, err)
	var out bytes.Buffer
	require.NoError(t, tmpl.Execute(&out, map[string]any{"Values": map[string]any{
		"namespace": namespace,
		"api":       map[string]any{"lockRecords": lockRecords},
	}}))
	return out.String()
}

// Helm writes the Subnet of apiNad as whoever runs it, so the render stops before
// the lock refuses that write and leaves the release failed.
func TestAPINadNeedsUnlockedRecords(t *testing.T) {
	text, err := os.ReadFile(filepath.Join(root, "charts/fabric/templates/api-nad/apiSubnet.yaml"))
	require.NoError(t, err)
	tmpl, err := template.New("apiSubnet.yaml").Option("missingkey=error").Funcs(template.FuncMap{
		"include": func(string, any) string { return "true" },
		"tpl":     func(s string, _ any) string { return s },
		"fail":    func(msg string) (string, error) { return "", errors.New(msg) },
	}).Parse(string(text))
	require.NoError(t, err)
	values := func(enabled, lockRecords bool) map[string]any {
		return map[string]any{"Values": map[string]any{
			"namespace": namespace,
			"api":       map[string]any{"lockRecords": lockRecords},
			"apiNad": map[string]any{
				"enabled":  enabled,
				"provider": "nad.kube-system.fabric",
				"subnet":   map[string]any{"name": "api", "protocol": "IPv4", "cidrBlock": "100.100.0.0/16"},
			},
		}}
	}

	require.ErrorContains(t, tmpl.Execute(io.Discard, values(true, true)), "set api.lockRecords=false")
	require.NoError(t, tmpl.Execute(io.Discard, values(false, true)))
	var out bytes.Buffer
	require.NoError(t, tmpl.Execute(&out, values(true, false)))
	require.Len(t, decode(t, out.String()), 1)
}

// cleanup.sh stops at the first command that fails, and kubectl fails on a type that
// the server does not serve.
func TestCleanupOfThePolicies(t *testing.T) {
	script, err := os.ReadFile(filepath.Join(root, "dist/images/cleanup.sh"))
	require.NoError(t, err)
	head, _, found := strings.Cut(string(script), "kubectl delete --ignore-not-found -n kube-system ds fabric-pinger")
	require.True(t, found)

	dir := t.TempDir()
	kubectl := `#!/bin/sh
if [ "$1" = api-resources ]; then
  [ -z "$SERVED" ] || echo validatingadmissionpolicies.admissionregistration.k8s.io
  exit 0
fi
[ -n "$SERVED" ] || { echo "error: the server doesn't have a resource type" >&2; exit 1; }
echo "$@" >>"$LOG"
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "kubectl"), []byte(kubectl), 0o700))

	for _, served := range []string{"", "true"} {
		log := filepath.Join(dir, "log"+served)
		cmd := exec.Command("bash", "-c", head)
		cmd.Env = append(os.Environ(), "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"), "SERVED="+served, "LOG="+log)
		output, err := cmd.CombinedOutput()
		require.NoError(t, err, string(output))
		if served == "" {
			require.NoFileExists(t, log)
			continue
		}
		deleted, err := os.ReadFile(log)
		require.NoError(t, err)
		require.Contains(t, string(deleted), "validatingadmissionpolicybinding fabric-records fabric-record-name")
		require.Contains(t, string(deleted), "validatingadmissionpolicy fabric-records fabric-record-name")
	}
}

func decode(t *testing.T, manifest string) []*unstructured.Unstructured {
	t.Helper()
	var objs []*unstructured.Unstructured
	decoder := yaml.NewYAMLOrJSONDecoder(strings.NewReader(manifest), 4096)
	for {
		obj := &unstructured.Unstructured{}
		err := decoder.Decode(&obj.Object)
		if errors.Is(err, io.EOF) {
			return objs
		}
		require.NoError(t, err)
		if len(obj.Object) != 0 {
			objs = append(objs, obj)
		}
	}
}

// as returns a client that acts as user.
func as(t *testing.T, a *netapitest.API, user string) client.Client {
	t.Helper()
	cfg := rest.CopyConfig(a.Config)
	cfg.Impersonate = rest.ImpersonationConfig{UserName: user}
	c, err := client.New(cfg, client.Options{Scheme: a.Scheme})
	require.NoError(t, err)
	return c
}

func ignoreExists(t *testing.T, err error) {
	t.Helper()
	if !k8serrors.IsAlreadyExists(err) {
		require.NoError(t, err)
	}
}

// start installs the access templates of the chart, and gives everyone but editor and
// viewer every RBAC right on both groups, so that only the policies can refuse them.
func start(t *testing.T) *netapitest.API {
	t.Helper()
	a := netapitest.Start(t)
	ctx := context.Background()
	for _, file := range []string{"record-policy.yaml", "network-roles.yaml"} {
		for _, obj := range decode(t, render(t, file, true)) {
			ignoreExists(t, a.Client.Create(ctx, obj))
		}
	}
	all := &rbacv1.ClusterRole{
		ObjectMeta: metav1.ObjectMeta{Name: "access-test-all"},
		Rules: []rbacv1.PolicyRule{{
			APIGroups: []string{netv1.GroupVersion.Group, fabricv1.SchemeGroupVersion.Group},
			Resources: []string{"*"},
			Verbs:     []string{"*"},
		}},
	}
	ignoreExists(t, a.Client.Create(ctx, all))
	binding := &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "access-test-all"},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: all.Name},
	}
	for _, user := range slices.Concat(otherAccounts, fabricAccounts, garbageCollectors, []string{namespaceController}) {
		binding.Subjects = append(binding.Subjects, rbacv1.Subject{APIGroup: rbacv1.GroupName, Kind: "User", Name: user})
	}
	ignoreExists(t, a.Client.Create(ctx, binding))

	// The API server takes a moment until new policies and bindings count.
	c := as(t, a, tenant)
	require.Eventually(t, func() bool {
		record := c.Create(ctx, &fabricv1.Vpc{ObjectMeta: metav1.ObjectMeta{Name: "access-probe"}}, client.DryRunAll)
		probe := netapitest.Network("default", "access-probe", "10.0.0.0/24")
		probe.Annotations = map[string]string{netv1.AnnotationRecordName: "x"}
		annotation := c.Create(ctx, probe, client.DryRunAll)
		return refused(record) && refused(annotation)
	}, 30*time.Second, 200*time.Millisecond, "the policies do not count")
	return a
}

// refused says that a policy, not RBAC or validation, refused the request.
func refused(err error) bool {
	return err != nil && strings.Contains(err.Error(), "ValidatingAdmissionPolicy")
}

func requireRefused(t *testing.T, err error, msg ...any) {
	t.Helper()
	require.Truef(t, refused(err), "a policy should refuse %v, got %v", msg, err)
}

func vpc(name string) *fabricv1.Vpc {
	return &fabricv1.Vpc{ObjectMeta: metav1.ObjectMeta{Name: name}}
}

func TestRecordsAreLocked(t *testing.T) {
	a := start(t)
	ctx := context.Background()
	ns := a.Namespace(t)

	// Records that exist, written by system:masters.
	record := vpc("locked-" + ns)
	record.Labels = map[string]string{"access-test": "locked"}
	allocation := netapitest.IPAllocation(ns, "locked", "net", "10.0.0.2")
	a.Create(t, record, allocation)

	for _, user := range otherAccounts {
		t.Run(user, func(t *testing.T) {
			c := as(t, a, user)
			requireRefused(t, c.Create(ctx, vpc("new")), "create")
			requireRefused(t, c.Create(ctx, netapitest.IPAllocation(ns, "new", "net", "10.0.0.3")), "create ipallocation")
			for _, obj := range []client.Object{record.DeepCopy(), allocation.DeepCopy()} {
				require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(obj), obj))
				changed := obj.DeepCopyObject().(client.Object)
				changed.SetFinalizers([]string{"example.com/mine"})
				requireRefused(t, c.Update(ctx, changed), "update")
				requireRefused(t, c.Patch(ctx, changed, client.MergeFrom(obj)), "patch")
				requireRefused(t, c.Delete(ctx, obj), "delete")
			}
			requireRefused(t, c.DeleteAllOf(ctx, &fabricv1.Vpc{}, client.MatchingLabels{"access-test": "locked"}), "delete collection")
			requireRefused(t, c.DeleteAllOf(ctx, &netv1.IPAllocation{}, client.InNamespace(ns)), "delete collection of ipallocations")
			status := &fabricv1.Vpc{}
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(record), status))
			status.Status.Standby = true
			requireRefused(t, c.Status().Update(ctx, status), "status")
		})
	}
	require.NoError(t, a.Client.Get(ctx, client.ObjectKeyFromObject(record), record))
	require.Empty(t, record.Finalizers)
	require.NoError(t, a.Client.Get(ctx, client.ObjectKeyFromObject(allocation), allocation))
}

func TestFabricWritesRecords(t *testing.T) {
	a := start(t)
	ctx := context.Background()
	ns := a.Namespace(t)

	for i, user := range fabricAccounts {
		t.Run(user, func(t *testing.T) {
			c := as(t, a, user)
			name := "fabric-" + string(rune('a'+i)) + "-" + ns
			record := vpc(name)
			record.Labels = map[string]string{"access-test": name}
			require.NoError(t, c.Create(ctx, record))
			record.Finalizers = []string{"fabric.cloudyfolks.io/test"}
			require.NoError(t, c.Update(ctx, record))
			record.Status.Standby = true
			require.NoError(t, c.Status().Update(ctx, record))
			before := record.DeepCopy()
			record.Finalizers = nil
			require.NoError(t, c.Patch(ctx, record, client.MergeFrom(before)))
			require.NoError(t, c.DeleteAllOf(ctx, &fabricv1.Vpc{}, client.MatchingLabels{"access-test": name}))

			allocation := netapitest.IPAllocation(ns, name, "net", "10.0.0.2")
			require.NoError(t, c.Create(ctx, allocation))
			allocation.Spec.NodeName = "node1"
			require.NoError(t, c.Update(ctx, allocation))
			require.NoError(t, c.Delete(ctx, allocation))
		})
	}
}

// The garbage collector and the namespace controller delete what has lost its owner or
// its namespace. Without that a namespace with workloads never goes.
func TestKubernetesCleansUpRecords(t *testing.T) {
	a := start(t)
	ctx := context.Background()
	ns := a.Namespace(t)

	for i, user := range garbageCollectors {
		c := as(t, a, user)
		allocation := netapitest.IPAllocation(ns, "gc-"+string(rune('a'+i)), "net", "10.0.0.2")
		a.Create(t, allocation)
		requireRefused(t, c.Create(ctx, netapitest.IPAllocation(ns, "made", "net", "10.0.0.3")), user, "create")
		allocation.Finalizers = nil
		allocation.Labels = map[string]string{"orphaned": "true"}
		require.NoError(t, c.Update(ctx, allocation), user)
		require.NoError(t, c.Delete(ctx, allocation), user)
	}
	c := as(t, a, namespaceController)
	a.Create(t, netapitest.IPAllocation(ns, "ns-a", "net", "10.0.0.2"), netapitest.IPAllocation(ns, "ns-b", "net", "10.0.0.3"))
	requireRefused(t, c.Create(ctx, netapitest.IPAllocation(ns, "made", "net", "10.0.0.4")), "create")
	require.NoError(t, c.DeleteAllOf(ctx, &netv1.IPAllocation{}, client.InNamespace(ns)))
}

func TestRecordNameAnnotation(t *testing.T) {
	a := start(t)
	ctx := context.Background()
	ns := a.Namespace(t)
	c := as(t, a, tenant)
	adopt := func(obj client.Object, name string) client.Object {
		changed := obj.DeepCopyObject().(client.Object)
		annotations := map[string]string{}
		if name != "" {
			annotations[netv1.AnnotationRecordName] = name
		}
		changed.SetAnnotations(annotations)
		return changed
	}

	for _, obj := range []client.Object{
		netapitest.Network(ns, "new", "10.0.0.0/24"),
		netapitest.Subnet(ns, "new", "new", "10.0.0.0/24"),
		netapitest.SecurityGroup(ns, "new"),
		netapitest.ProviderNetwork(ns),
	} {
		requireRefused(t, c.Create(ctx, adopt(obj, "vpc-of-another")), "create", obj)
	}

	plain := netapitest.Network(ns, "plain", "10.0.0.0/24")
	require.NoError(t, c.Create(ctx, plain))
	requireRefused(t, c.Update(ctx, adopt(plain, "vpc-of-another")), "update that adds it")
	requireRefused(t, c.Patch(ctx, adopt(plain, "vpc-of-another"), client.MergeFrom(plain)), "patch that adds it")

	adopted := adopt(netapitest.Network(ns, "adopted", "10.0.1.0/24"), "vpc-old").(*netv1.Network)
	a.Create(t, adopted)
	requireRefused(t, c.Update(ctx, adopt(adopted, "vpc-of-another")), "update that changes it")
	requireRefused(t, c.Update(ctx, adopt(adopted, "")), "update that removes it")
	for _, user := range fabricAccounts {
		requireRefused(t, as(t, a, user).Update(ctx, adopt(adopted, "vpc-of-another")), user)
	}

	// Writes that leave the annotation as it is.
	for _, user := range []string{tenant, fabricAccounts[0]} {
		w := as(t, a, user)
		require.NoError(t, w.Get(ctx, client.ObjectKeyFromObject(adopted), adopted))
		adopted.Finalizers = []string{netv1.Finalizer}
		require.NoError(t, w.Update(ctx, adopted), user)
		adopted.Status.OVNName = "vpc-old"
		require.NoError(t, w.Status().Update(ctx, adopted), user)
		before := adopted.DeepCopy()
		adopted.Finalizers = nil
		require.NoError(t, w.Patch(ctx, adopted, client.MergeFrom(before)), user)
	}

	// The status subresource does not write metadata.
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(plain), plain))
	sneaky := adopt(plain, "vpc-of-another").(*netv1.Network)
	if err := c.Status().Update(ctx, sneaky); err != nil {
		requireRefused(t, err, "status")
	}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(plain), plain))
	require.NotContains(t, plain.Annotations, netv1.AnnotationRecordName)

	require.NoError(t, c.DeleteAllOf(ctx, &netv1.Network{}, client.InNamespace(ns)))
}

func can(t *testing.T, a *netapitest.API, user, ns, verb, group, resource, subresource string) bool {
	t.Helper()
	review := &authorizationv1.SubjectAccessReview{Spec: authorizationv1.SubjectAccessReviewSpec{
		User: user,
		ResourceAttributes: &authorizationv1.ResourceAttributes{
			Namespace: ns, Verb: verb, Group: group, Resource: resource, Subresource: subresource,
		},
	}}
	require.NoError(t, a.Client.Create(context.Background(), review))
	return review.Status.Allowed
}

func TestRoles(t *testing.T) {
	a := start(t)
	ctx := context.Background()
	require.NoError(t, authorizationv1.AddToScheme(a.Scheme))
	require.NoError(t, apiextensionsv1.AddToScheme(a.Scheme))
	ns := a.Namespace(t)
	for user, role := range map[string]string{editor: "fabric-network-edit", viewer: "fabric-network-view"} {
		a.Create(t, &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: role},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: role},
			Subjects:   []rbacv1.Subject{{APIGroup: rbacv1.GroupName, Kind: "User", Name: user}},
		})
	}
	require.Eventually(t, func() bool {
		return can(t, a, editor, ns, "create", netv1.GroupVersion.Group, "networks", "") &&
			can(t, a, viewer, ns, "get", netv1.GroupVersion.Group, "networks", "")
	}, 30*time.Second, 200*time.Millisecond)

	// Every kind of the API has a place: a new one is a tenant kind or an admin kind.
	crds := &apiextensionsv1.CustomResourceDefinitionList{}
	require.NoError(t, a.Client.List(ctx, crds))
	seen := 0
	for _, crd := range crds.Items {
		group, resource := crd.Spec.Group, crd.Spec.Names.Plural
		if group != netv1.GroupVersion.Group && group != fabricv1.SchemeGroupVersion.Group {
			continue
		}
		seen++
		tenantKind := group == netv1.GroupVersion.Group && crd.Spec.Scope == apiextensionsv1.NamespaceScoped
		writable := tenantKind && resource != "ipallocations"
		for _, verb := range []string{"get", "list", "watch"} {
			require.Equal(t, tenantKind, can(t, a, viewer, ns, verb, group, resource, ""), "viewer %s %s", verb, resource)
			require.Equal(t, tenantKind, can(t, a, editor, ns, verb, group, resource, ""), "editor %s %s", verb, resource)
		}
		for _, verb := range []string{"create", "update", "patch", "delete", "deletecollection"} {
			require.False(t, can(t, a, viewer, ns, verb, group, resource, ""), "viewer %s %s", verb, resource)
			require.Equal(t, writable, can(t, a, editor, ns, verb, group, resource, ""), "editor %s %s", verb, resource)
		}
		for _, user := range []string{editor, viewer} {
			require.False(t, can(t, a, user, ns, "update", group, resource, "status"), "%s writes the status of %s", user, resource)
		}
	}
	require.Greater(t, seen, 20)

	require.NoError(t, as(t, a, editor).Create(ctx, netapitest.Network(ns, "mine", "10.0.0.0/24")))
	require.True(t, k8serrors.IsForbidden(as(t, a, editor).Create(ctx, netapitest.ProviderNetwork(ns))))
	require.True(t, k8serrors.IsForbidden(as(t, a, viewer).Create(ctx, netapitest.Network(ns, "other", "10.0.0.0/24"))))

	roles := decode(t, render(t, "network-roles.yaml", true))
	labels := map[string]map[string]string{}
	for _, role := range roles {
		labels[role.GetName()] = role.GetLabels()
	}
	require.Equal(t, map[string]map[string]string{
		"fabric-network-edit": {"rbac.authorization.k8s.io/aggregate-to-admin": "true", "rbac.authorization.k8s.io/aggregate-to-edit": "true"},
		"fabric-network-view": {"rbac.authorization.k8s.io/aggregate-to-view": "true"},
	}, labels)
}

// Only the record lock can be left out: the annotation is guarded in every install.
func TestLockRecordsValue(t *testing.T) {
	names := func(lock bool) []string {
		var out []string
		for _, obj := range decode(t, render(t, "record-policy.yaml", lock)) {
			out = append(out, obj.GetKind()+"/"+obj.GetName())
		}
		return out
	}
	always := []string{"ValidatingAdmissionPolicy/fabric-record-name", "ValidatingAdmissionPolicyBinding/fabric-record-name"}
	require.Equal(t, always, names(false))
	require.Equal(t, append(slices.Clone(always), "ValidatingAdmissionPolicy/fabric-records", "ValidatingAdmissionPolicyBinding/fabric-records"), names(true))
}

// install.sh carries the same objects as the chart.
func TestInstallScript(t *testing.T) {
	script, err := os.ReadFile(filepath.Join(root, "dist/images/install.sh"))
	require.NoError(t, err)
	section := func(file string) []*unstructured.Unstructured {
		_, rest, found := strings.Cut(string(script), "cat <<'EOF' > "+file+"\n")
		require.True(t, found, "install.sh writes no %s", file)
		manifest, _, found := strings.Cut(rest, "\nEOF\n")
		require.True(t, found)
		return decode(t, manifest)
	}
	require.Equal(t, decode(t, render(t, "network-roles.yaml", true)), section("fabric-network-roles.yaml"))
	policy := decode(t, render(t, "record-policy.yaml", true))
	require.Equal(t, policy, append(section("fabric-record-name-policy.yaml"), section("fabric-record-lock-policy.yaml")...))
}
