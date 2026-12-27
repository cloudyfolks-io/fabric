package dnszone

import (
	"testing"

	"github.com/stretchr/testify/require"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
)

func TestEngineRecords(t *testing.T) {
	got, err := engineRecords("z.test", []netv1.DNSRecord{
		{Name: "DB", IPs: []string{"10.0.0.9", "10.0.0.2"}},
		{Name: "db.z.test.", IPs: []string{"10.0.0.5", "10.0.0.2"}},
		{Name: "@", IPs: []string{"10.0.0.6"}},
		{Name: "Web.Z.Test", IPs: []string{"fd00::5", "10.0.0.7"}},
	})
	require.NoError(t, err)
	require.Equal(t, []fabricv1.DNSZoneRecord{
		{Name: "db.z.test", IPs: []string{"10.0.0.2", "10.0.0.5", "10.0.0.9"}},
		{Name: "web.z.test", IPs: []string{"10.0.0.7", "fd00::5"}},
		{Name: "z.test", IPs: []string{"10.0.0.6"}},
	}, got)

	for _, name := range []string{"db.other.test", "a.b", "*", "bad_name", "."} {
		_, err := engineRecords("z.test", []netv1.DNSRecord{{Name: name, IPs: []string{"10.0.0.5"}}})
		require.Error(t, err, "name %q", name)
	}
}
