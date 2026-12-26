package frr

import (
	"context"
	"slices"
	"testing"

	"sigs.k8s.io/controller-runtime/pkg/cache/informertest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
)

type listedNetworks struct {
	informertest.FakeInformers
	items []netv1.ExternalNetwork
}

func (l *listedNetworks) List(_ context.Context, list client.ObjectList, _ ...client.ListOption) error {
	list.(*netv1.ExternalNetworkList).Items = l.items
	return nil
}

// An ElasticIP on a BGP ExternalNetwork is announced as a host route.
func TestAdvertiseFilterHasTheHostRoutesOfBgpExternalNetworks(t *testing.T) {
	c := &Controller{
		externalNetworks: &listedNetworks{items: []netv1.ExternalNetwork{
			{Spec: netv1.ExternalNetworkSpec{Announce: netv1.AnnounceBGP, CIDRs: []string{"198.51.100.0/24"}}},
		}},
	}

	got, err := c.collectHostRouteEntries()
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"198.51.100.0/24 ge 32 le 32"}
	if !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}
