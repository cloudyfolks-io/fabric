package frr

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	listerv1 "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"

	"sigs.k8s.io/controller-runtime/pkg/cache/informertest"

	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	fabriclister "github.com/cloudyfolks-io/fabric/pkg/client/listers/fabric/v1"
)

// secretController is an agent of node gw1 that conf selects.
func secretController(t *testing.T, conf *fabricv1.BgpConf, objects ...runtime.Object) *Controller {
	t.Helper()
	indexer := func(obj ...any) cache.Indexer {
		i := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
		for _, o := range obj {
			if err := i.Add(o); err != nil {
				t.Fatal(err)
			}
		}
		return i
	}
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "gw1", Labels: map[string]string{"gw": "true"}},
		Status:     corev1.NodeStatus{Addresses: []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "10.0.0.2"}}},
	}
	conf.Spec.NodeSelector = map[string]string{"gw": "true"}
	return &Controller{
		config:        &Configuration{NodeName: "gw1", KubeClient: fake.NewClientset(objects...)},
		nodeLister:    listerv1.NewNodeLister(indexer(node)),
		bgpConfLister: fabriclister.NewBgpConfLister(indexer(conf)),
		vpcLister:     fabriclister.NewVpcLister(indexer()),
		ovnEipLister:  fabriclister.NewOvnEipLister(indexer()),
		subnetLister:  fabriclister.NewSubnetLister(indexer()),
		// no ExternalNetwork announces anything here
		externalNetworks: &informertest.FakeInformers{},
	}
}

func TestPasswordComesFromTheSecret(t *testing.T) {
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: "bgp"},
		Data:       map[string][]byte{"password": []byte("from-secret"), "other": []byte("other-key"), "bad": []byte("two words")},
	}
	ref := func(key string) *fabricv1.BgpSecretKeyRef {
		return &fabricv1.BgpSecretKeyRef{Namespace: "kube-system", Name: "bgp", Key: key}
	}
	for name, tc := range map[string]struct {
		spec fabricv1.BgpConfSpec
		want string
		err  string
	}{
		"default key":          {spec: fabricv1.BgpConfSpec{PasswordSecretRef: ref("")}, want: "from-secret"},
		"named key":            {spec: fabricv1.BgpConfSpec{PasswordSecretRef: ref("other")}, want: "other-key"},
		"ref wins":             {spec: fabricv1.BgpConfSpec{PasswordSecretRef: ref(""), Password: "inline"}, want: "from-secret"},
		"inline without ref":   {spec: fabricv1.BgpConfSpec{Password: "inline"}, want: "inline"},
		"missing key":          {spec: fabricv1.BgpConfSpec{PasswordSecretRef: ref("none")}, err: "no key none"},
		"missing secret":       {spec: fabricv1.BgpConfSpec{PasswordSecretRef: &fabricv1.BgpSecretKeyRef{Namespace: "kube-system", Name: "none"}}, err: "not found"},
		"password with spaces": {spec: fabricv1.BgpConfSpec{PasswordSecretRef: ref("bad")}, err: "white space"},
	} {
		t.Run(name, func(t *testing.T) {
			tc.spec.LocalASN = 64512
			tc.spec.Peers = []fabricv1.BgpPeer{{Address: "10.0.0.1", ASN: 64513}}
			conf := &fabricv1.BgpConf{ObjectMeta: metav1.ObjectMeta{Name: "tor"}, Spec: tc.spec}
			input, _, err := secretController(t, conf, secret).desiredInput()
			if tc.err != "" {
				if err == nil || !strings.Contains(err.Error(), tc.err) {
					t.Fatalf("got error %v, want %q", err, tc.err)
				}
				if strings.Contains(err.Error(), "two words") {
					t.Fatalf("the error carries the password: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := input.Neighbors[0].Password; got != tc.want {
				t.Fatalf("got password %q, want %q", got, tc.want)
			}
			if conf.Spec.Password != tc.spec.Password {
				t.Fatalf("the password was written into the configuration")
			}
		})
	}
}
