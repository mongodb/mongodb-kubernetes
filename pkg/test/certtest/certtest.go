// Package certtest generates throwaway certificate chains for tests.
// It deliberately imports only the standard library and youmark/pkcs8 so that
// any test package can use it without creating an import cycle.
package certtest

import (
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
	"github.com/youmark/pkcs8"
)

// CertOption mutates a certificate template before signing.
type CertOption func(*x509.Certificate)

func WithDNSNames(names ...string) CertOption {
	return func(c *x509.Certificate) { c.DNSNames = names }
}

// WithExtKeyUsage sets the extended key usages. Called with no arguments the
// certificate carries no EKU extension.
func WithExtKeyUsage(u ...x509.ExtKeyUsage) CertOption {
	return func(c *x509.Certificate) { c.ExtKeyUsage = u }
}

func WithValidity(notBefore, notAfter time.Time) CertOption {
	return func(c *x509.Certificate) {
		c.NotBefore = notBefore
		c.NotAfter = notAfter
	}
}

func WithCommonName(cn string) CertOption {
	return func(c *x509.Certificate) { c.Subject.CommonName = cn }
}

// CA is a certificate authority (root or intermediate).
type CA struct {
	Cert    *x509.Certificate
	Key     crypto.Signer
	CertPEM []byte
}

// Leaf is an issued end-entity certificate and its private key.
type Leaf struct {
	Cert    *x509.Certificate
	CertPEM []byte
	KeyPEM  []byte
}

func newTemplate(t testing.TB, cn string, notBefore, notAfter time.Time, opts []CertOption) *x509.Certificate {
	t.Helper()
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: cn},
		NotBefore:    notBefore,
		NotAfter:     notAfter,
	}
	for _, o := range opts {
		o(tmpl)
	}
	return tmpl
}

func newCA(t testing.TB, parent *CA, opts []CertOption) *CA {
	t.Helper()
	now := time.Now()
	tmpl := newTemplate(t, "test-ca", now.Add(-time.Hour), now.Add(10*365*24*time.Hour), opts)
	tmpl.IsCA = true
	tmpl.BasicConstraintsValid = true
	tmpl.KeyUsage = x509.KeyUsageCertSign | x509.KeyUsageCRLSign

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	signerCert, signerKey := tmpl, crypto.Signer(key)
	if parent != nil {
		signerCert, signerKey = parent.Cert, parent.Key
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, signerCert, &key.PublicKey, signerKey)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return &CA{Cert: cert, Key: key, CertPEM: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})}
}

func NewCA(t testing.TB, opts ...CertOption) *CA {
	t.Helper()
	return newCA(t, nil, opts)
}

func (ca *CA) NewIntermediate(t testing.TB, opts ...CertOption) *CA {
	t.Helper()
	return newCA(t, ca, opts)
}

func (ca *CA) issue(t testing.TB, pub crypto.PublicKey, keyPEM []byte, opts []CertOption) Leaf {
	t.Helper()
	return signLeaf(t, pub, keyPEM, opts, func(*x509.Certificate) (*x509.Certificate, crypto.Signer) { return ca.Cert, ca.Key })
}

// SelfSigned returns an ECDSA P-256 leaf that is signed by its own key and is not a CA.
func SelfSigned(t testing.TB, opts ...CertOption) Leaf {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	der, err := x509.MarshalECPrivateKey(key)
	require.NoError(t, err)
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der})
	return signLeaf(t, &key.PublicKey, keyPEM, opts, func(tmpl *x509.Certificate) (*x509.Certificate, crypto.Signer) {
		tmpl.BasicConstraintsValid = true
		return tmpl, key
	})
}

// signLeaf builds a leaf template, applies opts and signs it with the parent that signer
// returns for the final template.
func signLeaf(t testing.TB, pub crypto.PublicKey, keyPEM []byte, opts []CertOption, signer func(*x509.Certificate) (*x509.Certificate, crypto.Signer)) Leaf {
	t.Helper()
	now := time.Now()
	tmpl := newTemplate(t, "leaf", now.Add(-time.Hour), now.Add(365*24*time.Hour), nil)
	tmpl.DNSNames = []string{"leaf.example.com"}
	tmpl.KeyUsage = x509.KeyUsageDigitalSignature
	tmpl.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth}
	for _, o := range opts {
		o(tmpl)
	}
	parent, parentKey := signer(tmpl)
	der, err := x509.CreateCertificate(rand.Reader, tmpl, parent, pub, parentKey)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return Leaf{
		Cert:    cert,
		CertPEM: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		KeyPEM:  keyPEM,
	}
}

// Issue signs an ECDSA P-256 leaf with an "EC PRIVATE KEY" key.
func (ca *CA) Issue(t testing.TB, opts ...CertOption) Leaf {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	der, err := x509.MarshalECPrivateKey(key)
	require.NoError(t, err)
	return ca.issue(t, &key.PublicKey, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der}), opts)
}

// IssueRSA signs an RSA 2048 leaf with a PKCS#1 "RSA PRIVATE KEY" key.
func (ca *CA) IssueRSA(t testing.TB, opts ...CertOption) Leaf {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	return ca.issue(t, &key.PublicKey, pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}), opts)
}

// EncryptKeyLegacy encrypts a PEM key with the legacy OpenSSL scheme (AES-256-CBC).
func EncryptKeyLegacy(t testing.TB, keyPEM []byte, password string) []byte {
	t.Helper()
	block, _ := pem.Decode(keyPEM)
	require.NotNil(t, block, "invalid key PEM")
	enc, err := x509.EncryptPEMBlock(rand.Reader, block.Type, block.Bytes, []byte(password), x509.PEMCipherAES256) //nolint:staticcheck // SA1019: legacy OpenSSL PEM encryption is still used by customers and CI
	require.NoError(t, err)
	return pem.EncodeToMemory(enc)
}

// EncryptKeyPKCS8 re-encodes a PEM key as an "ENCRYPTED PRIVATE KEY" PKCS#8 block.
func EncryptKeyPKCS8(t testing.TB, keyPEM []byte, password string) []byte {
	t.Helper()
	return EncryptKeyPKCS8WithOpts(t, keyPEM, password, nil)
}

// EncryptKeyPKCS8WithOpts is EncryptKeyPKCS8 with explicit cipher and key-derivation options;
// nil uses the youmark/pkcs8 defaults.
func EncryptKeyPKCS8WithOpts(t testing.TB, keyPEM []byte, password string, opts *pkcs8.Opts) []byte {
	t.Helper()
	block, _ := pem.Decode(keyPEM)
	require.NotNil(t, block, "invalid key PEM")
	var key any
	var err error
	switch block.Type {
	case "EC PRIVATE KEY":
		key, err = x509.ParseECPrivateKey(block.Bytes)
	case "RSA PRIVATE KEY":
		key, err = x509.ParsePKCS1PrivateKey(block.Bytes)
	default:
		t.Fatalf("unsupported key PEM type %q", block.Type)
	}
	require.NoError(t, err)
	der, err := pkcs8.MarshalPrivateKey(key, []byte(password), opts)
	require.NoError(t, err)
	return pem.EncodeToMemory(&pem.Block{Type: "ENCRYPTED PRIVATE KEY", Bytes: der})
}

// SecretData returns the Secret data map for a TLS secret holding the leaf.
func SecretData(l Leaf) map[string][]byte {
	return map[string][]byte{"tls.crt": l.CertPEM, "tls.key": l.KeyPEM}
}
