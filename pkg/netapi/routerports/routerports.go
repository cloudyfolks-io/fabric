// Package routerports attaches routers to external networks without objects of their own.
package routerports

import (
	"net/netip"

	"github.com/cloudyfolks-io/fabric/pkg/ipam"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/ovs"
)

type routerPorts struct{}

// New returns the RouterPorts over the northbound database and the IPAM.
func New(ovs.NbClient, *ipam.IPAM) netapi.RouterPorts {
	return routerPorts{}
}

func (routerPorts) EnsureRouter(string, netapi.Owner) error {
	return netapi.NotBuilt("netapi/routerports")
}

func (routerPorts) DeleteRouter(string, netapi.Owner) error {
	return netapi.NotBuilt("netapi/routerports")
}

func (routerPorts) AttachExternal(string, string) (string, []netip.Addr, error) {
	return "", nil, netapi.NotBuilt("netapi/routerports")
}

func (routerPorts) DetachExternal(string, string) error {
	return netapi.NotBuilt("netapi/routerports")
}

func (routerPorts) Announce(string, string, netip.Addr) error {
	return netapi.NotBuilt("netapi/routerports")
}
