// Package pki makes the certificates of the connection between Envoy and the gateway
// controller: an authority in a Secret, the certificate of Envoy in another, and the
// certificate of the server in memory.
package pki

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// CASecret holds the authority. Only the controller reads it.
	CASecret = "fabric-gateway-ca"
	// EnvoySecret holds what Envoy connects with: ca.crt, tls.crt and tls.key.
	EnvoySecret = "fabric-envoy-xds" // #nosec G101 -- the name of a Secret
	// EnvoyName is the common name of the certificate of Envoy.
	EnvoyName = "fabric-envoy"

	caKey         = "ca.crt"
	previousCAKey = "previous.crt"

	caLifetime   = 10 * 365 * 24 * time.Hour
	leafLifetime = 365 * 24 * time.Hour
)

// Authority issues and renews the certificates. Its Secrets are not of the type
// kubernetes.io/tls, so that no listener can name them.
type Authority struct {
	Client    client.Client
	Namespace string
	// ServerName is the DNS name that Envoy connects to.
	ServerName string
	Now        func() time.Time

	mu     sync.Mutex
	server *tls.Certificate
}

type keyPair struct {
	cert    *x509.Certificate
	key     *ecdsa.PrivateKey
	certPEM []byte
	keyPEM  []byte
}

// Ensure creates or renews what is missing or old and returns the TLS configuration of
// the server.
func (a *Authority) Ensure(ctx context.Context) (*tls.Config, error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	ca, previous, err := a.ensureCA(ctx)
	if err != nil {
		return nil, fmt.Errorf("gateway authority: %w", err)
	}
	trust := append(bytes.Clone(ca.certPEM), previous...)
	if err := a.ensureEnvoy(ctx, ca, trust); err != nil {
		return nil, fmt.Errorf("certificate of Envoy: %w", err)
	}
	if a.server == nil || !a.fresh(a.server.Leaf, ca.cert) {
		pair, err := a.issue(ca, a.ServerName, x509.ExtKeyUsageServerAuth)
		if err != nil {
			return nil, fmt.Errorf("certificate of the server: %w", err)
		}
		a.server = &tls.Certificate{Certificate: [][]byte{pair.cert.Raw}, PrivateKey: pair.key, Leaf: pair.cert}
	}
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(trust)
	return &tls.Config{
		// Envoy connects with TLS 1.2 unless it is told otherwise.
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{*a.server},
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs:    roots,
		NextProtos:   []string{"h2"},
	}, nil
}

// fresh says whether a leaf of this authority has more than a third of its life left.
func (a *Authority) fresh(leaf, ca *x509.Certificate) bool {
	return leaf.CheckSignatureFrom(ca) == nil && leaf.NotAfter.Sub(a.Now()) > leafLifetime/3
}

func (a *Authority) ensureCA(ctx context.Context) (*keyPair, []byte, error) {
	secret, err := a.secret(ctx, CASecret)
	if err != nil {
		return nil, nil, err
	}
	old, parseErr := parse(secret)
	// A new authority comes while the old one can still sign for a full leaf lifetime.
	if parseErr == nil && old.cert.NotAfter.Sub(a.Now()) > leafLifetime {
		return old, secret.Data[previousCAKey], nil
	}
	ca, err := a.issue(nil, "fabric-gateway", 0)
	if err != nil {
		return nil, nil, err
	}
	var previous []byte
	if parseErr == nil {
		previous = old.certPEM
	}
	return ca, previous, a.write(ctx, secret, map[string][]byte{
		corev1.TLSCertKey: ca.certPEM, corev1.TLSPrivateKeyKey: ca.keyPEM, previousCAKey: previous,
	})
}

func (a *Authority) ensureEnvoy(ctx context.Context, ca *keyPair, trust []byte) error {
	secret, err := a.secret(ctx, EnvoySecret)
	if err != nil {
		return err
	}
	if pair, err := parse(secret); err == nil && a.fresh(pair.cert, ca.cert) && bytes.Equal(secret.Data[caKey], trust) {
		return nil
	}
	pair, err := a.issue(ca, EnvoyName, x509.ExtKeyUsageClientAuth)
	if err != nil {
		return err
	}
	return a.write(ctx, secret, map[string][]byte{
		caKey: trust, corev1.TLSCertKey: pair.certPEM, corev1.TLSPrivateKeyKey: pair.keyPEM,
	})
}

// secret returns the Secret, or an empty one that is not created yet.
func (a *Authority) secret(ctx context.Context, name string) (*corev1.Secret, error) {
	s := &corev1.Secret{}
	err := a.Client.Get(ctx, types.NamespacedName{Namespace: a.Namespace, Name: name}, s)
	if k8serrors.IsNotFound(err) {
		return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: a.Namespace, Name: name}, Type: corev1.SecretTypeOpaque}, nil
	}
	return s, err
}

func (a *Authority) write(ctx context.Context, s *corev1.Secret, data map[string][]byte) error {
	s.Data = data
	if s.ResourceVersion == "" {
		return a.Client.Create(ctx, s)
	}
	return a.Client.Update(ctx, s)
}

func parse(s *corev1.Secret) (*keyPair, error) {
	pair, err := tls.X509KeyPair(s.Data[corev1.TLSCertKey], s.Data[corev1.TLSPrivateKeyKey])
	if err != nil {
		return nil, err
	}
	key, ok := pair.PrivateKey.(*ecdsa.PrivateKey)
	if !ok {
		return nil, errors.New("not an ECDSA key")
	}
	return &keyPair{cert: pair.Leaf, key: key, certPEM: s.Data[corev1.TLSCertKey], keyPEM: s.Data[corev1.TLSPrivateKeyKey]}, nil
}

// issue signs a certificate with ca, or makes a new authority without one.
func (a *Authority) issue(ca *keyPair, name string, usage x509.ExtKeyUsage) (*keyPair, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		return nil, err
	}
	now := a.Now()
	template := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: name},
		// Clocks of nodes differ.
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(caLifetime),
		BasicConstraintsValid: true,
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	parent, signer := template, key
	if ca != nil {
		template.IsCA = false
		template.NotAfter = now.Add(leafLifetime)
		template.KeyUsage = x509.KeyUsageDigitalSignature
		template.ExtKeyUsage = []x509.ExtKeyUsage{usage}
		template.DNSNames = []string{name}
		parent, signer = ca.cert, ca.key
	}
	der, err := x509.CreateCertificate(rand.Reader, template, parent, &key.PublicKey, signer)
	if err != nil {
		return nil, err
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, err
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, err
	}
	return &keyPair{
		cert: cert, key: key,
		certPEM: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		keyPEM:  pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}),
	}, nil
}
