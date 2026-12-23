package ovs

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

func TestOVNDBSSLProtocols(t *testing.T) {
	bash := requireBash(t)

	cases := []struct {
		name, minVersion, maxVersion, protocols string
		failed                                  bool
	}{
		{name: "no limit"},
		{name: "maximum only", maxVersion: "TLS13", protocols: "TLSv1.2,TLSv1.3"},
		{name: "old minimum", minVersion: "TLS10", protocols: "TLSv1.2,TLSv1.3"},
		{name: "1.2 only", minVersion: "1.2", maxVersion: "1.2", protocols: "TLSv1.2"},
		{name: "1.3 minimum", minVersion: "TLS 1.3", protocols: "TLSv1.3"},
		{name: "old maximum", maxVersion: "TLS11", failed: true},
		{name: "minimum above maximum", minVersion: "TLS13", maxVersion: "TLS12", failed: true},
		{name: "unknown version", minVersion: "TLS14", failed: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command(bash, "-c", ". ../../dist/images/ovn-db-ssl-options.sh; ovn_db_ssl_protocols") // #nosec G204
			cmd.Env = append(os.Environ(), "TLS_MIN_VERSION="+tc.minVersion, "TLS_MAX_VERSION="+tc.maxVersion)
			output, err := cmd.Output()
			if (err != nil) != tc.failed {
				t.Fatalf("unexpected result %v\n%s", err, output)
			}
			if got := strings.TrimSpace(string(output)); got != tc.protocols {
				t.Fatalf("expected %q, got %q", tc.protocols, got)
			}
		})
	}
}
