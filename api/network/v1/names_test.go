package v1

import (
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/util/validation"
)

func TestRecordNames(t *testing.T) {
	long := strings.Repeat("a", 45) + "-b"
	for _, name := range []string{
		RecordName("ns", "name"),
		RecordName(long, long),
		RecordName(strings.Repeat("n", 44), "x"),
		SecurityGroupRecordName("ns", "name"),
	} {
		if errs := validation.IsDNS1123Subdomain(name); len(errs) != 0 || len(name) > 63 {
			t.Errorf("%q is no record name: %v", name, errs)
		}
	}
	if got := RecordName("ns", "name"); !strings.HasPrefix(got, "ns.name.") {
		t.Errorf("record name %q", got)
	}
	if RecordName("a", "b.c") == RecordName("a.b", "c") {
		t.Error("two objects share a record name")
	}
	if SecurityGroupRecordName("a", "b") == SecurityGroupRecordName("b", "a") {
		t.Error("two groups share a record name")
	}
}
