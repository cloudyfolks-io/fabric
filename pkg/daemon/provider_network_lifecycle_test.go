package daemon

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
)

type blockingVlanLister struct {
	errorVlanLister
	entered, release chan struct{}
}

func (l blockingVlanLister) Get(name string) (*fabricv1.Vlan, error) {
	close(l.entered)
	<-l.release
	return l.errorVlanLister.Get(name)
}

// stubFailingVsctl puts an ovs-vsctl on PATH that only marks that it ran.
func stubFailingVsctl(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	marker := filepath.Join(dir, "called")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "ovs-vsctl"), []byte("#!/bin/sh\n: >'"+marker+"'\nexit 1\n"), 0o755))
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	return marker
}

func lifecycleProviderNetwork() *fabricv1.ProviderNetwork {
	return &fabricv1.ProviderNetwork{
		ObjectMeta: metav1.ObjectMeta{Name: "provider-network-1", UID: "original"},
		Spec:       fabricv1.ProviderNetworkSpec{DefaultInterface: "eth1"},
		Status:     fabricv1.ProviderNetworkStatus{Vlans: []string{"vlan-1"}},
	}
}

func TestHandleDeleteProviderNetworkSkipsRecreatedObject(t *testing.T) {
	marker := stubFailingVsctl(t)
	replacement := lifecycleProviderNetwork()
	replacement.UID = "replacement"
	c, _ := newProviderNetworkEventController(t, replacement, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}})

	require.NoError(t, c.handleDeleteProviderNetwork(lifecycleProviderNetwork()))
	require.NoFileExists(t, marker)
}

func TestHandleDeleteProviderNetworkWaitsForRunningUpdate(t *testing.T) {
	marker := stubFailingVsctl(t)
	pn := lifecycleProviderNetwork()
	c, _ := newProviderNetworkEventController(t, pn, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}})
	lister := blockingVlanLister{
		errorVlanLister: errorVlanLister{err: errors.New("stop the update")},
		entered:         make(chan struct{}),
		release:         make(chan struct{}),
	}
	c.vlansLister = lister

	updated, deleted := make(chan error, 1), make(chan error, 1)
	go func() { updated <- c.handleAddOrUpdateProviderNetwork(pn.Name) }()
	<-lister.entered
	go func() { deleted <- c.handleDeleteProviderNetwork(pn) }()

	select {
	case <-deleted:
		t.Error("delete ran while the update was in progress")
	case <-time.After(200 * time.Millisecond):
		require.NoFileExists(t, marker)
	}
	close(lister.release)
	require.Error(t, <-updated)
	if !t.Failed() {
		require.Error(t, <-deleted)
		require.FileExists(t, marker)
	}
}
