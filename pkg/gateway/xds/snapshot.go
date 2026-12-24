// Package xds turns the configuration into what Envoy reads.
package xds

import (
	cachev3 "github.com/envoyproxy/go-control-plane/pkg/cache/v3"

	"github.com/cloudyfolks-io/fabric/pkg/gateway/ir"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
)

// Snapshot is pure.
func Snapshot(ir.Config, string) (*cachev3.Snapshot, error) {
	return nil, netapi.NotBuilt("gateway/xds")
}
