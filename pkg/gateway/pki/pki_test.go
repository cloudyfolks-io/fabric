package pki

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func envoySecret(t *testing.T, c client.Client) *corev1.Secret {
	t.Helper()
	s := &corev1.Secret{}
	require.NoError(t, c.Get(context.Background(), types.NamespacedName{Namespace: "gw", Name: EnvoySecret}, s))
	return s
}

func verifies(t *testing.T, cert, roots []byte, usage x509.ExtKeyUsage, at time.Time) error {
	t.Helper()
	block, _ := pem.Decode(cert)
	require.NotNil(t, block)
	leaf, err := x509.ParseCertificate(block.Bytes)
	require.NoError(t, err)
	pool := x509.NewCertPool()
	require.True(t, pool.AppendCertsFromPEM(roots))
	_, err = leaf.Verify(x509.VerifyOptions{Roots: pool, KeyUsages: []x509.ExtKeyUsage{usage}, CurrentTime: at})
	return err
}

func TestEnsure(t *testing.T) {
	ctx := context.Background()
	c := fake.NewClientBuilder().WithScheme(scheme.Scheme).Build()
	now := time.Now()
	a := &Authority{Client: c, Namespace: "gw", ServerName: "xds.gw.svc", Now: func() time.Time { return now }}

	first, err := a.Ensure(ctx)
	require.NoError(t, err)
	secret := envoySecret(t, c)
	require.NoError(t, verifies(t, secret.Data[corev1.TLSCertKey], secret.Data["ca.crt"], x509.ExtKeyUsageClientAuth, now))
	require.NotEqual(t, corev1.SecretTypeTLS, secret.Type, "the gateway reads TLS secrets for listeners")
	_, err = tls.X509KeyPair(secret.Data[corev1.TLSCertKey], secret.Data[corev1.TLSPrivateKeyKey])
	require.NoError(t, err)
	server := first.Certificates[0].Leaf
	require.NoError(t, server.VerifyHostname("xds.gw.svc"))
	_, err = server.Verify(x509.VerifyOptions{Roots: first.ClientCAs, CurrentTime: now})
	require.NoError(t, err)
	require.Equal(t, tls.RequireAndVerifyClientCert, first.ClientAuth)

	t.Run("nothing changes while the certificates are fresh", func(t *testing.T) {
		again, err := a.Ensure(ctx)
		require.NoError(t, err)
		require.Equal(t, server.SerialNumber, again.Certificates[0].Leaf.SerialNumber)
		require.Equal(t, secret.Data, envoySecret(t, c).Data)
	})

	t.Run("another replica takes the same authority", func(t *testing.T) {
		other := &Authority{Client: c, Namespace: "gw", ServerName: "xds.gw.svc", Now: a.Now}
		got, err := other.Ensure(ctx)
		require.NoError(t, err)
		require.True(t, got.ClientCAs.Equal(first.ClientCAs))
		require.Equal(t, secret.Data, envoySecret(t, c).Data)
	})

	t.Run("leaves are renewed before they end", func(t *testing.T) {
		now = now.Add(leafLifetime - leafLifetime/4)
		again, err := a.Ensure(ctx)
		require.NoError(t, err)
		require.NotEqual(t, server.SerialNumber, again.Certificates[0].Leaf.SerialNumber)
		renewed := envoySecret(t, c)
		require.NotEqual(t, secret.Data[corev1.TLSCertKey], renewed.Data[corev1.TLSCertKey])
		require.Equal(t, secret.Data["ca.crt"], renewed.Data["ca.crt"], "the authority stays")
	})

	t.Run("a new authority keeps the old one in the trust of Envoy", func(t *testing.T) {
		old := envoySecret(t, c)
		now = now.Add(caLifetime - leafLifetime)
		again, err := a.Ensure(ctx)
		require.NoError(t, err)
		renewed := envoySecret(t, c)
		require.NotEqual(t, old.Data["ca.crt"], renewed.Data["ca.crt"])
		require.Contains(t, string(renewed.Data["ca.crt"]), string(old.Data["ca.crt"]))
		require.NoError(t, verifies(t, renewed.Data[corev1.TLSCertKey], renewed.Data["ca.crt"], x509.ExtKeyUsageClientAuth, now))
		_, err = again.Certificates[0].Leaf.Verify(x509.VerifyOptions{Roots: again.ClientCAs, CurrentTime: now})
		require.NoError(t, err)
	})
}
