package controller

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/netip"
	"sync"
	"time"

	corev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	discoveryv3 "github.com/envoyproxy/go-control-plane/envoy/service/discovery/v3"
	cachev3 "github.com/envoyproxy/go-control-plane/pkg/cache/v3"
	serverv3 "github.com/envoyproxy/go-control-plane/pkg/server/v3"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/keepalive"
	"k8s.io/klog/v2"

	"github.com/cloudyfolks-io/fabric/pkg/gateway/ir"
)

// fleet is the one configuration that every Envoy gets.
const fleet = "fabric-envoy"

type oneFleet struct{}

func (oneFleet) ID(*corev3.Node) string { return fleet }

// publisher turns configurations into snapshots. A configuration that cannot be built leaves
// the one before. One that Envoy refuses replaces it all the same: a running Envoy keeps what it
// had, but one that starts then has nothing of that type until the objects change. The alert
// FabricGatewayConfigRejected reports it.
type publisher struct {
	snapshot func(ir.Config, string, map[string]netip.Addr) (*cachev3.Snapshot, error)
	cache    cachev3.SnapshotCache

	mu      sync.Mutex
	version string
}

func newPublisher(snapshot func(ir.Config, string, map[string]netip.Addr) (*cachev3.Snapshot, error)) *publisher {
	return &publisher{snapshot: snapshot, cache: cachev3.NewSnapshotCache(true, oneFleet{}, nil)}
}

// publish gives Envoy a configuration that differs from the one it has.
func (p *publisher) publish(ctx context.Context, cfg ir.Config) error {
	content, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(content)
	version := hex.EncodeToString(sum[:8])

	p.mu.Lock()
	defer p.mu.Unlock()
	if version != p.version {
		snapshot, err := p.snapshot(cfg, version, nil)
		if err == nil {
			err = snapshot.Consistent()
		}
		if err != nil {
			configRejected.WithLabelValues("snapshot").Inc()
			return fmt.Errorf("build the configuration of Envoy: %w", err)
		}
		if err := p.cache.SetSnapshot(ctx, fleet, snapshot); err != nil {
			return fmt.Errorf("publish the configuration of Envoy: %w", err)
		}
		p.version = version
		klog.Infof("published the gateway configuration %s", version)
	}
	configBuilt.SetToCurrentTime()
	return nil
}

// rejections remembers what was sent on each stream, so that a rejected version is not
// sent again. Without it the server answers every NACK with what Envoy just refused.
type rejections struct {
	mu   sync.Mutex
	sent map[int64]map[string]string
}

func (r *rejections) callbacks() serverv3.CallbackFuncs {
	return serverv3.CallbackFuncs{
		StreamResponseFunc: func(_ context.Context, id int64, _ *discoveryv3.DiscoveryRequest, resp *discoveryv3.DiscoveryResponse) {
			r.mu.Lock()
			defer r.mu.Unlock()
			if r.sent[id] == nil {
				r.sent[id] = map[string]string{}
			}
			r.sent[id][resp.GetTypeUrl()] = resp.GetVersionInfo()
		},
		StreamRequestFunc: func(id int64, req *discoveryv3.DiscoveryRequest) error {
			if req.GetErrorDetail() == nil {
				return nil
			}
			r.mu.Lock()
			defer r.mu.Unlock()
			rejected := r.sent[id][req.GetTypeUrl()]
			nacked(req.GetNode(), req.GetTypeUrl(), rejected, req.GetErrorDetail().GetMessage())
			req.VersionInfo = rejected
			return nil
		},
		StreamClosedFunc: func(id int64, _ *corev3.Node) {
			r.mu.Lock()
			defer r.mu.Unlock()
			delete(r.sent, id)
		},
		StreamDeltaRequestFunc: func(_ int64, req *discoveryv3.DeltaDiscoveryRequest) error {
			if req.GetErrorDetail() != nil {
				nacked(req.GetNode(), req.GetTypeUrl(), "", req.GetErrorDetail().GetMessage())
			}
			return nil
		},
	}
}

func nacked(node *corev3.Node, typeURL, version, message string) {
	configRejected.WithLabelValues("nack").Inc()
	klog.Errorf("Envoy %s rejected %s %s: %s", node.GetId(), typeURL, version, message)
}

// serve runs the aggregated discovery service until the context ends.
func serve(ctx context.Context, listeners []net.Listener, tlsConfig func(context.Context) (*tls.Config, error), cache cachev3.SnapshotCache) error {
	server := grpc.NewServer(
		grpc.Creds(credentials.NewTLS(&tls.Config{
			MinVersion: tls.VersionTLS12,
			GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
				return tlsConfig(hello.Context())
			},
		})),
		// A node that goes away without closing its connection is noticed.
		grpc.KeepaliveParams(keepalive.ServerParameters{Time: 30 * time.Second, Timeout: 10 * time.Second}),
		grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{MinTime: 10 * time.Second, PermitWithoutStream: true}),
	)
	callbacks := (&rejections{sent: map[int64]map[string]string{}}).callbacks()
	discoveryv3.RegisterAggregatedDiscoveryServiceServer(server, serverv3.NewServer(ctx, cache, callbacks))

	failed := make(chan error, len(listeners))
	for _, listener := range listeners {
		go func() { failed <- server.Serve(listener) }()
	}
	// The streams of Envoy never end, so there is nothing to wait for.
	defer server.Stop()
	select {
	case <-ctx.Done():
		return nil
	case err := <-failed:
		return err
	}
}
