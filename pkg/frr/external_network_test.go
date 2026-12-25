package frr

import (
	"context"
	"slices"
	"testing"

	"k8s.io/client-go/tools/cache"
	"sigs.k8s.io/controller-runtime/pkg/cache/informertest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	fabriclister "github.com/cloudyfolks-io/fabric/pkg/client/listers/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

type listedNetworks struct {
	informertest.FakeInformers
	items []netv1.ExternalNetwork
}

func (l *listedNetworks) List(_ context.Context, list client.ObjectList, _ ...client.ListOption) error {
	list.(*netv1.ExternalNetworkList).Items = l.items
	return nil
}

// An ElasticIP on a BGP ExternalNetwork is announced as the addresses of a NAT OvnEip are.
func TestAdvertiseFilterHasTheHostRoutesOfBgpExternalNetworks(t *testing.T) {
	eips := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	subnets := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	eip := &fabricv1.OvnEip{Spec: fabricv1.OvnEipSpec{Type: util.OvnEipTypeNAT, ExternalSubnet: "old"}}
	eip.Name = "eip"
	old := &fabricv1.Subnet{Spec: fabricv1.SubnetSpec{CIDRBlock: "192.0.2.0/24"}}
	old.Name = "old"
	for indexer, object := range map[cache.Indexer]any{eips: eip, subnets: old} {
		if err := indexer.Add(object); err != nil {
			t.Fatal(err)
		}
	}
	c := &Controller{
		ovnEipLister: fabriclister.NewOvnEipLister(eips),
		subnetLister: fabriclister.NewSubnetLister(subnets),
		externalNetworks: &listedNetworks{items: []netv1.ExternalNetwork{
			{Spec: netv1.ExternalNetworkSpec{Announce: netv1.AnnounceBGP, CIDRs: []string{"198.51.100.0/24"}}},
		}},
	}

	got, err := c.collectHostRouteEntries()
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"192.0.2.0/24 ge 32 le 32", "198.51.100.0/24 ge 32 le 32"}
	if !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}
