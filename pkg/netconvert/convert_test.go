package netconvert

import (
	"encoding/json"
	"flag"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/feature/secgroup"
)

var update = flag.Bool("update", false, "write testdata/golden.yaml")

// groups stands for secgroup.ConvertLegacy: one group per old group, which allows all
// traffic that leaves.
func groups(in []secgroup.LegacyGroup) (map[string]netv1.SecurityGroupSpec, []secgroup.LegacyProblem, error) {
	out := map[string]netv1.SecurityGroupSpec{}
	for _, g := range in {
		out[g.Name] = netv1.SecurityGroupSpec{Egress: []netv1.EgressRule{{To: netv1.Peer{CIDR: "0.0.0.0/0"}}}}
	}
	return out, nil, nil
}

// plan converts testdata and writes the plan into a new directory.
func plan(t *testing.T, overrides Overrides) (*Plan, string) {
	t.Helper()
	dump, err := ReadDump("testdata/dump")
	require.NoError(t, err)
	p, err := Convert(dump, Options{Overrides: overrides, ConvertGroups: groups})
	require.NoError(t, err)
	dir := filepath.Join(t.TempDir(), "plan")
	require.NoError(t, p.Write(dir))
	return p, dir
}

// rendered is the objects of a plan in one text, in the order of their files.
func rendered(t *testing.T, dir string) string {
	t.Helper()
	var b strings.Builder
	root := os.DirFS(filepath.Join(dir, objectsDir))
	require.NoError(t, fs.WalkDir(root, ".", func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		data, err := fs.ReadFile(root, path)
		b.WriteString("--- # " + path + "\n")
		b.Write(data)
		return err
	}))
	return b.String()
}

func TestConvert(t *testing.T) {
	_, dir := plan(t, Overrides{})
	got := rendered(t, dir)
	data, err := os.ReadFile(filepath.Join(dir, ReportFile))
	require.NoError(t, err)
	got += "--- # " + ReportFile + "\n" + string(data)

	if *update {
		require.NoError(t, os.WriteFile("testdata/golden.yaml", []byte(got), 0o600))
	}
	want, err := os.ReadFile("testdata/golden.yaml")
	require.NoError(t, err)
	require.Equal(t, string(want), got)
}

func TestBlockedFindingIsAccepted(t *testing.T) {
	p, _ := plan(t, Overrides{})
	require.NotEmpty(t, p.Report.Blocked)
	var accept []string
	for _, f := range p.Report.Blocked {
		accept = append(accept, f.Object)
	}
	p, _ = plan(t, Overrides{Accept: accept})
	require.Empty(t, p.Report.Blocked)
}

func TestNamespaceOverride(t *testing.T) {
	p, _ := plan(t, Overrides{Namespaces: map[string]string{"OvnEip/hold-ip": "t-bbbbbbbbbb"}})
	for _, f := range p.Report.Blocked {
		require.NotContains(t, f.Object, "hold-ip")
	}
	require.Contains(t, names(t, p), "ElasticIP t-bbbbbbbbbb/hold-ip")
}

func names(t *testing.T, p *Plan) []string {
	t.Helper()
	var out []string
	for _, o := range p.Objects {
		out = append(out, o.GetObjectKind().GroupVersionKind().Kind+" "+o.GetNamespace()+"/"+o.GetName())
	}
	return out
}

// Every object has a file of its own: two of one name would leave one out.
func TestNamesAreUnique(t *testing.T) {
	p, dir := plan(t, Overrides{})
	seen := map[string]bool{}
	for _, name := range names(t, p) {
		require.False(t, seen[name], name)
		seen[name] = true
	}
	read, err := ReadPlan(dir)
	require.NoError(t, err)
	require.Len(t, read.Objects, len(p.Objects))
}

func TestReadPlanRefusesOtherObjects(t *testing.T) {
	_, dir := plan(t, Overrides{})
	require.NoError(t, os.WriteFile(filepath.Join(dir, objectsDir, "secret.json"),
		[]byte(`{"apiVersion":"v1","kind":"Secret","metadata":{"name":"x"}}`), 0o600))
	_, err := ReadPlan(dir)
	require.ErrorContains(t, err, "Secret")
}

func TestWriteRefusesADirectoryInUse(t *testing.T) {
	p, dir := plan(t, Overrides{})
	require.ErrorContains(t, p.Write(dir), "not empty")
}

func TestReadDumpReadsALayoutWithObjectsAndLists(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, objectsDir, "core", "namespaces", "_"), 0o700))
	list, err := json.Marshal(map[string]any{"apiVersion": "v1", "kind": "List", "items": []any{
		map[string]any{"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]any{"name": "a"}},
	}})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, objectsDir, "core", "namespaces", "_", "a.json"), list, 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "manifest.json"), []byte(`{"version":1}`), 0o600))
	dump, err := ReadDump(dir)
	require.NoError(t, err)
	require.Len(t, dump.list("", "Namespace"), 1)
}

func TestSharedRangesRefusesOtherRules(t *testing.T) {
	for _, match := range []string{
		"ip4.src == 10.254.0.0/15",
		"ip4.src == 10.254.0.0/15 && ip4.dst == 10.254.0.0/15 && ip4.src != 10.254.1.0/24",
		"ip4.src == 10.254.0.0/15 && ip4.dst == 10.254.0.0/15 && tcp",
	} {
		_, ok := sharedRanges(record("10.254.0.0/15", match))
		require.False(t, ok, match)
	}
}

func TestDHCP(t *testing.T) {
	s := record("10.0.0.0/24", "")
	s.Spec.Gateway, s.Spec.EnableDHCP = "10.0.0.1", true
	for options, want := range map[string]string{
		"router=10.0.0.9": "the DHCP router is not the gateway",
		"domain_name=a":   "the DHCP option domain_name cannot be expressed",
		"dns_server=a":    "a DHCP DNS server is not an address",
		"mtu=100000":      "the MTU is out of range",
		"lease_time=60":   "",
		"dns_server={1.1.1.1;8.8.8.8},router=10.0.0.1": "",
	} {
		s.Spec.DHCPv4Options = options
		out, problem := dhcp(s)
		require.Equal(t, want, problem, options)
		require.Equal(t, want == "", out != nil, options)
	}
}

func record(cidr, match string) *fabricv1.Subnet {
	s := &fabricv1.Subnet{Spec: fabricv1.SubnetSpec{CIDRBlock: cidr}}
	if match != "" {
		s.Spec.Acls = []fabricv1.ACL{{Direction: "to-lport", Action: "drop", Match: match}}
	}
	return s
}

func TestAnObjectThatIsBeingDeletedIsNotConverted(t *testing.T) {
	p, _ := plan(t, Overrides{})
	require.NotContains(t, names(t, p), "Subnet t-aaaaaaaaaa/t-aaaaaaaaaa-gone")
	for _, f := range p.Report.Blocked {
		require.NotContains(t, f.Object, "-gone")
	}
}

// A Network has at least one range. The private ranges that the router translates are
// those of a Vpc without a Subnet.
func TestAVpcWithoutASubnet(t *testing.T) {
	p, _ := plan(t, Overrides{})
	require.Contains(t, names(t, p), "Network t-bbbbbbbbbb/t-bbbbbbbbbb-empty")
}

// The Network controller refuses a reference to a transit network. It keeps the ports
// that the router has and finds the transit through the ExternalNetworks that are in use.
func TestANetworkNamesNoTransitOrSharedServicesNetwork(t *testing.T) {
	p, _ := plan(t, Overrides{})
	for _, o := range p.Objects {
		if network, ok := o.(*netv1.Network); ok {
			require.Empty(t, network.Spec.ExternalNetworkRefs, network.Name)
		}
	}
}

// Every Network gets an identity on a shared services network, also one that has none today.
func TestANetworkThatGetsAnIdentityIsListed(t *testing.T) {
	p, _ := plan(t, Overrides{})
	require.Contains(t, p.Report.Skipped, Finding{
		Object: "fabric.cloudyfolks.io/Vpc tools",
		Reason: "it has no identity on the shared services network services today and gets one",
	})
}
