package netconvert

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/yaml"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
)

// resources are the kinds that a plan holds, in the order in which Apply creates them.
var resources = []struct{ Kind, Resource string }{
	{"ProviderNetwork", "providernetworks"},
	{"BGPConfiguration", "bgpconfigurations"},
	{"ExternalNetwork", "externalnetworks"},
	{"Network", "networks"},
	{"Subnet", "subnets"},
	{"IPPool", "ippools"},
	{"PrivateIP", "privateips"},
	{"SecurityGroup", "securitygroups"},
	{"ElasticIP", "elasticips"},
	{"InternetGateway", "internetgateways"},
	{"LoadBalancer", "loadbalancers"},
	{"NetworkPeering", "networkpeerings"},
}

// Write writes the plan into dir, which must be empty or not exist: the objects, the
// report and the runbook.
func (p *Plan) Write(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if len(entries) != 0 {
		return fmt.Errorf("%s is not empty", dir)
	}
	// The objects name namespaces and addresses of customers.
	write := func(name string, data []byte) error {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return err
		}
		return os.WriteFile(path, data, 0o600)
	}
	for _, obj := range p.Objects {
		u, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
		if err != nil {
			return err
		}
		prune(u)
		data, err := yaml.Marshal(u)
		if err != nil {
			return err
		}
		kind := obj.GetObjectKind().GroupVersionKind().Kind
		i := slices.IndexFunc(resources, func(r struct{ Kind, Resource string }) bool { return r.Kind == kind })
		if i < 0 {
			return fmt.Errorf("a plan cannot hold a %q", kind)
		}
		namespace := obj.GetNamespace()
		if namespace == "" {
			namespace = "_"
		}
		if err := write(filepath.Join(objectsDir, netv1.GroupVersion.Group, resources[i].Resource, namespace, obj.GetName()+".yaml"), data); err != nil {
			return err
		}
	}
	report, err := json.MarshalIndent(p.Report, "", "  ")
	if err != nil {
		return err
	}
	if err := write(ReportFile, append(report, '\n')); err != nil {
		return err
	}
	return write(RunbookFile, []byte(Runbook(p.Report)))
}

// prune removes what a Go object writes for a value that is not set.
func prune(m map[string]any) {
	for key, value := range m {
		if child, ok := value.(map[string]any); ok {
			prune(child)
			if len(child) == 0 {
				delete(m, key)
			}
		} else if value == nil {
			delete(m, key)
		}
	}
}

// PlanFiles is a plan that Write wrote.
type PlanFiles struct {
	Objects []*unstructured.Unstructured // in the order of creation
	Report  Report
}

// ReadPlan reads the plan of a directory.
func ReadPlan(dir string) (*PlanFiles, error) {
	data, err := os.ReadFile(filepath.Join(dir, ReportFile)) // #nosec G304 -- a directory that the operator names
	if err != nil {
		return nil, err
	}
	p := &PlanFiles{}
	if err := json.Unmarshal(data, &p.Report); err != nil {
		return nil, fmt.Errorf("%s: %w", ReportFile, err)
	}
	objects, err := readObjects(filepath.Join(dir, objectsDir))
	if err != nil {
		return nil, err
	}
	order := func(o *unstructured.Unstructured) int {
		return slices.IndexFunc(resources, func(r struct{ Kind, Resource string }) bool { return r.Kind == o.GetKind() })
	}
	for _, o := range objects {
		if o.GroupVersionKind().Group != netv1.GroupVersion.Group || order(o) < 0 {
			return nil, fmt.Errorf("the plan holds a %s, which is not an object of a conversion", o.GroupVersionKind())
		}
	}
	slices.SortFunc(objects, func(a, b *unstructured.Unstructured) int {
		if n := order(a) - order(b); n != 0 {
			return n
		}
		return strings.Compare(a.GetNamespace()+"/"+a.GetName(), b.GetNamespace()+"/"+b.GetName())
	})
	p.Objects = objects
	return p, nil
}
