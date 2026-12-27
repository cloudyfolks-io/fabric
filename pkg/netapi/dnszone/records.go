package dnszone

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/util/validation"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
)

const (
	apexName   = "@"
	maxNameLen = 253
)

// engineRecords qualifies the names of the records with the zone and merges those of one name.
func engineRecords(zone string, records []netv1.DNSRecord) ([]fabricv1.DNSZoneRecord, error) {
	merged := map[string][]string{}
	for _, record := range records {
		name, err := qualifiedName(zone, record.Name)
		if err != nil {
			return nil, err
		}
		merged[name] = append(merged[name], record.IPs...)
	}
	var out []fabricv1.DNSZoneRecord
	for _, name := range slices.Sorted(maps.Keys(merged)) {
		ips := merged[name]
		slices.Sort(ips)
		out = append(out, fabricv1.DNSZoneRecord{Name: name, IPs: slices.Compact(ips)})
	}
	return out, nil
}

// qualifiedName takes a single label, @ for the zone itself or a full name in the zone.
func qualifiedName(zone, name string) (string, error) {
	full := strings.ToLower(strings.TrimSuffix(name, "."))
	switch {
	case full == apexName:
		return zone, nil
	case full == zone || strings.HasSuffix(full, "."+zone):
	case full != "" && !strings.Contains(full, "."):
		full += "." + zone
	default:
		return "", fmt.Errorf("the record name %q is not inside the zone %q; use a single label, @ or a full name in the zone", name, zone)
	}
	if len(full) > maxNameLen {
		return "", fmt.Errorf("the record name %q is too long", name)
	}
	for label := range strings.SplitSeq(full, ".") {
		if len(validation.IsDNS1123Label(label)) > 0 {
			return "", fmt.Errorf("the record name %q has an invalid label %q", name, label)
		}
	}
	return full, nil
}
