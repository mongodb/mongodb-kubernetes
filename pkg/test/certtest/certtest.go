// Package certtest generates throwaway certificate chains for tests.
package certtest

import (
	"cmp"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type CertOption func(*x509.Certificate)

func WithDNSNames(names ...string) CertOption {
	return func(c *x509.Certificate) { c.DNSNames = names }
}

// WithExtKeyUsage with no arguments leaves out the EKU extension.
func WithExtKeyUsage(u ...x509.ExtKeyUsage) CertOption {
	return func(c *x509.Certificate) { c.ExtKeyUsage = u }
}

func WithValidity(notBefore, notAfter time.Time) CertOption {
	return func(c *x509.Certificate) { c.NotBefore, c.NotAfter = notBefore, notAfter }
}

func WithCommonName(cn string) CertOption {
	return func(c *x509.Certificate) { c.Subject.CommonName = cn }
}

type Cert struct {
	Cert    *x509.Certificate
	Key     crypto.Signer
	CertPEM []byte
	KeyPEM  []byte
}

func asCA(c *x509.Certificate) {
	c.Subject.CommonName, c.NotAfter, c.DNSNames, c.ExtKeyUsage = "test-ca", c.NotBefore.Add(10*365*24*time.Hour), nil, nil
	c.IsCA, c.BasicConstraintsValid, c.KeyUsage = true, true, x509.KeyUsageCertSign|x509.KeyUsageCRLSign
}

// NewCA returns a self-signed CA. Options apply last, so they can also make it a non-CA.
func NewCA(t testing.TB, opts ...CertOption) *Cert {
	return issue(t, nil, ecKey(t), append([]CertOption{asCA}, opts...))
}

func (ca *Cert) NewIntermediate(t testing.TB, opts ...CertOption) *Cert {
	return issue(t, ca, ecKey(t), append([]CertOption{asCA}, opts...))
}

// Issue signs a leaf with an ECDSA key in an "EC PRIVATE KEY" block.
func (ca *Cert) Issue(t testing.TB, opts ...CertOption) *Cert {
	return issue(t, ca, ecKey(t), opts)
}

// IssueRSA signs a leaf with an RSA key in a PKCS#1 "RSA PRIVATE KEY" block.
func (ca *Cert) IssueRSA(t testing.TB, opts ...CertOption) *Cert {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	return issue(t, ca, key, opts)
}

func issue(t testing.TB, parent *Cert, key crypto.Signer, opts []CertOption) *Cert {
	t.Helper()
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	require.NoError(t, err)
	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber: serial, Subject: pkix.Name{CommonName: "leaf"}, DNSNames: []string{"leaf.example.com"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(365 * 24 * time.Hour), KeyUsage: x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
	}
	for _, o := range opts {
		o(tmpl)
	}
	parent = cmp.Or(parent, &Cert{Cert: tmpl, Key: key})
	der, err := x509.CreateCertificate(rand.Reader, tmpl, parent.Cert, key.Public(), parent.Key)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	keyBlock := &pem.Block{Type: "RSA PRIVATE KEY"}
	if ec, ok := key.(*ecdsa.PrivateKey); ok {
		keyBlock.Type = "EC PRIVATE KEY"
		keyBlock.Bytes, err = x509.MarshalECPrivateKey(ec)
		require.NoError(t, err)
	} else {
		keyBlock.Bytes = x509.MarshalPKCS1PrivateKey(key.(*rsa.PrivateKey))
	}
	return &Cert{Cert: cert, Key: key, CertPEM: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), KeyPEM: pem.EncodeToMemory(keyBlock)}
}

func ecKey(t testing.TB) crypto.Signer {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	return key
}

// EncryptKeyLegacy encrypts a PEM key with the legacy OpenSSL scheme (AES-256-CBC).
func EncryptKeyLegacy(t testing.TB, keyPEM []byte, password string) []byte {
	block, _ := pem.Decode(keyPEM)
	require.NotNil(t, block, "invalid key PEM")
	enc, err := x509.EncryptPEMBlock(rand.Reader, block.Type, block.Bytes, []byte(password), x509.PEMCipherAES256) //nolint:staticcheck // SA1019: legacy OpenSSL PEM encryption is still used by customers and CI
	require.NoError(t, err)
	return pem.EncodeToMemory(enc)
}

func SecretData(c *Cert) map[string][]byte {
	return map[string][]byte{"tls.crt": c.CertPEM, "tls.key": c.KeyPEM}
}
