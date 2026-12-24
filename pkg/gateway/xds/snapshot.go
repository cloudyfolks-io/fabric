// Package xds turns the configuration into what Envoy reads.
package xds

import (
	"net/netip"

	cachev3 "github.com/envoyproxy/go-control-plane/pkg/cache/v3"

	"github.com/cloudyfolks-io/fabric/pkg/gateway/ir"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
)

// Snapshot is pure. It is what one Envoy pod reads: sources is its address for each VPC,
// which the clusters of that VPC bind to. A cluster of a VPC without a source gets no
// endpoints.
func Snapshot(_ ir.Config, version string, sources map[string]netip.Addr) (*cachev3.Snapshot, error) {
	return nil, netapi.NotBuilt("gateway/xds")
}
