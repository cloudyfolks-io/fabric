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
		NetworkRecordName("ns", "name"),
		NetworkRecordName(long, long),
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
	// The engine refuses a router with the name of a switch.
	if NetworkRecordName("ns", "name") == RecordName("ns", "name") {
		t.Error("a Network and a Subnet of one name share a record name")
	}
	// A Subnet record has a dot, so the record of a Network is never one of another Subnet.
	if strings.Contains(NetworkRecordName("a.b", "c"), ".") {
		t.Error("the record of a Network could be that of a Subnet")
	}
	if NetworkRecordName("a", "b.c") == NetworkRecordName("a.b", "c") {
		t.Error("two Networks share a record name")
	}
	if SecurityGroupRecordName("a", "b") == SecurityGroupRecordName("b", "a") {
		t.Error("two groups share a record name")
	}
}
