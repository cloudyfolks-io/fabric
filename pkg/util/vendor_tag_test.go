package util

import (
	"os"
	"regexp"
	"testing"

	"github.com/stretchr/testify/require"
)

// The start script removes the bridges whose device is gone after a reboot. It
// finds them by the tag that the daemon puts on each provider bridge.
func TestStartScriptFindsBridgesByTheVendorTag(t *testing.T) {
	script, err := os.ReadFile("../../dist/images/start-ovs.sh")
	require.NoError(t, err)
	tags := regexp.MustCompile(`find bridge external-ids:vendor=(\S+?)[\s)]`).FindAllSubmatch(script, -1)
	require.Len(t, tags, 2)
	for _, tag := range tags {
		require.Equal(t, VendorTag, string(tag[1]))
	}
}
