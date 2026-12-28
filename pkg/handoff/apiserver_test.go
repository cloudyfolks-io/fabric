package handoff

import (
	"os"
	"sync"
	"testing"
	"time"

	coordination "k8s.io/api/coordination/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	client "k8s.io/client-go/kubernetes/typed/coordination/v1"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

// Exercise resourceVersion races and recreation against local etcd + apiserver.
// Never read the user's kubeconfig or allow envtest to select a live cluster.
func TestLeaseAPIServer(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("set KUBEBUILDER_ASSETS to local envtest binaries")
	}
	env := &envtest.Environment{UseExistingCluster: new(false)}
	cfg, err := env.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := env.Stop(); err != nil {
			t.Error(err)
		}
	})
	api, err := client.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	leases := api.Leases("default")
	ctx := t.Context()
	create := func() {
		_, err := leases.Create(ctx, &coordination.Lease{ObjectMeta: metav1.ObjectMeta{Name: leaseName, Annotations: map[string]string{generationKey: "active"}}}, metav1.CreateOptions{})
		if err != nil {
			t.Fatal(err)
		}
	}
	create()
	now := time.Second
	peers := make([]*elector, 0, 3)
	for _, name := range []string{"a", "b", "c"} {
		peer := &elector{identity: name, client: leases, generation: "active", now: func() (time.Duration, error) { return now, nil }}
		peers = append(peers, peer)
		expect(t, peer, 0)
	}
	now += reservation
	got := make(chan *elector, len(peers))
	var wg sync.WaitGroup
	for _, p := range peers {
		wg.Go(func() {
			if deadline, err := p.acquire(ctx); err == nil && deadline == now+permit {
				got <- p
			}
		})
	}
	wg.Wait()
	if len(got) != 1 {
		t.Fatalf("expected one successful concurrent writer, got %d", len(got))
	}
	owner := <-got
	now += time.Second
	expect(t, owner, now+permit)
	var standby *elector
	for _, p := range peers {
		if p != owner {
			expect(t, p, 0)
			standby = p
		}
	}
	now += reservation
	expect(t, standby, now+permit)
	expect(t, owner, 0)
	if err := leases.Delete(ctx, leaseName, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	expect(t, standby, 0)
	create()
	expect(t, standby, 0)
	now += reservation - 1
	expect(t, standby, 0)
	now++
	expect(t, standby, now+permit)

	l, err := leases.Get(ctx, leaseName, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	l.Annotations[generationKey] = "remove"
	if _, err = leases.Update(ctx, l, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err = maintain(ctx, leases, "remove", 0, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	err = maintain(ctx, leases, "remove", 0, func() error {
		return leases.Delete(ctx, leaseName, metav1.DeleteOptions{})
	})
	if err == nil {
		t.Fatal("released lock on a deleting Lease")
	}
	l, err = leases.Get(ctx, leaseName, metav1.GetOptions{})
	if err != nil || l.DeletionTimestamp == nil || !locked(l) {
		t.Fatalf("maintenance lock lost on delete: %v, %v", l, err)
	}
}
