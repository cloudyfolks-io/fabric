package controller

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/utils/keymutex"
	"sigs.k8s.io/network-policy-api/apis/v1alpha1"
	"sigs.k8s.io/network-policy-api/apis/v1alpha2"
	anplister "sigs.k8s.io/network-policy-api/pkg/client/listers/apis/v1alpha1"
	cnplister "sigs.k8s.io/network-policy-api/pkg/client/listers/apis/v1alpha2"
)

// A deny whose peers match nothing yet must still have its ACLs: later label
// changes only fill the address sets.
func TestAdminPoliciesWithoutPeersKeepTheirACLs(t *testing.T) {
	nobody := &metav1.LabelSelector{MatchLabels: map[string]string{"none": "yet"}}
	everyone := &metav1.LabelSelector{}
	indexerWith := func(t *testing.T, obj any) cache.Indexer {
		indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
		require.NoError(t, indexer.Add(obj))
		return indexer
	}

	for _, tc := range []struct {
		name      string
		reconcile func(t *testing.T, c *Controller) error
		cnp       bool
	}{
		{name: "anp", reconcile: func(t *testing.T, c *Controller) error {
			c.anpsLister = anplister.NewAdminNetworkPolicyLister(indexerWith(t, &v1alpha1.AdminNetworkPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "deny"},
				Spec: v1alpha1.AdminNetworkPolicySpec{
					Subject: v1alpha1.AdminNetworkPolicySubject{Namespaces: everyone},
					Ingress: []v1alpha1.AdminNetworkPolicyIngressRule{{Name: "in", Action: v1alpha1.AdminNetworkPolicyRuleActionDeny, From: []v1alpha1.AdminNetworkPolicyIngressPeer{{Namespaces: nobody}}}},
					Egress:  []v1alpha1.AdminNetworkPolicyEgressRule{{Name: "out", Action: v1alpha1.AdminNetworkPolicyRuleActionDeny, To: []v1alpha1.AdminNetworkPolicyEgressPeer{{Namespaces: nobody}}}},
				},
			}))
			return c.handleAddAnp("deny")
		}},
		{name: "banp", reconcile: func(t *testing.T, c *Controller) error {
			c.banpsLister = anplister.NewBaselineAdminNetworkPolicyLister(indexerWith(t, &v1alpha1.BaselineAdminNetworkPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "default"},
				Spec: v1alpha1.BaselineAdminNetworkPolicySpec{
					Subject: v1alpha1.AdminNetworkPolicySubject{Namespaces: everyone},
					Ingress: []v1alpha1.BaselineAdminNetworkPolicyIngressRule{{Name: "in", Action: v1alpha1.BaselineAdminNetworkPolicyRuleActionDeny, From: []v1alpha1.AdminNetworkPolicyIngressPeer{{Namespaces: nobody}}}},
					Egress:  []v1alpha1.BaselineAdminNetworkPolicyEgressRule{{Name: "out", Action: v1alpha1.BaselineAdminNetworkPolicyRuleActionDeny, To: []v1alpha1.BaselineAdminNetworkPolicyEgressPeer{{Namespaces: nobody}}}},
				},
			}))
			return c.handleAddBanp("default")
		}},
		{name: "cnp", cnp: true, reconcile: func(t *testing.T, c *Controller) error {
			c.cnpsLister = cnplister.NewClusterNetworkPolicyLister(indexerWith(t, &v1alpha2.ClusterNetworkPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "deny"},
				Spec: v1alpha2.ClusterNetworkPolicySpec{
					Tier:    v1alpha2.AdminTier,
					Subject: v1alpha2.ClusterNetworkPolicySubject{Namespaces: everyone},
					Ingress: []v1alpha2.ClusterNetworkPolicyIngressRule{{Name: "in", Action: v1alpha2.ClusterNetworkPolicyRuleActionDeny, From: []v1alpha2.ClusterNetworkPolicyIngressPeer{{Namespaces: nobody}}}},
					Egress:  []v1alpha2.ClusterNetworkPolicyEgressRule{{Name: "out", Action: v1alpha2.ClusterNetworkPolicyRuleActionDeny, To: []v1alpha2.ClusterNetworkPolicyEgressPeer{{Namespaces: nobody}}}},
				},
			}))
			return c.handleAddCnp("deny")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fc := newFakeController(t)
			c := fc.fakeController
			c.anpKeyMutex, c.banpKeyMutex, c.cnpKeyMutex = keymutex.NewHashed(0), keymutex.NewHashed(0), keymutex.NewHashed(0)
			c.anpPrioNameMap, c.anpNamePrioMap = map[int32]string{}, map[string]int32{}
			c.bnpPrioNameMap, c.bnpNamePrioMap = map[int32]string{}, map[string]int32{}
			c.domainResolver = newDomainResolver(func() string { return "" }, func(string) {})

			ovn := fc.mockOvnClient
			ovn.EXPECT().CreatePortGroup(gomock.Any(), gomock.Any()).Return(nil)
			ovn.EXPECT().PortGroupSetPorts(gomock.Any(), gomock.Any()).Return(nil)
			ovn.EXPECT().ListAddressSets(gomock.Any()).Return(nil, nil).AnyTimes()
			ovn.EXPECT().DeleteAclsOps(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
			ovn.EXPECT().CreateAddressSet(gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
			ovn.EXPECT().AddressSetUpdateAddress(gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
			ovn.EXPECT().Transact(gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
			// ingress and egress, IPv4 and IPv6
			if tc.cnp {
				ovn.EXPECT().UpdateCnpRuleACLOps(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil).Times(4)
			} else {
				ovn.EXPECT().UpdateAnpRuleACLOps(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil).Times(4)
			}

			require.NoError(t, tc.reconcile(t, c))
		})
	}
}
