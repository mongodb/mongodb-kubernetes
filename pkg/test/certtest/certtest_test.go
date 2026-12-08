package certtest

import (
	"crypto/x509"
	"encoding/pem"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/youmark/pkcs8"
)

func TestIssue_ChainVerifies(t *testing.T) {
	ca := NewCA(t)
	leaf := ca.Issue(t)

	pool := x509.NewCertPool()
	pool.AddCert(ca.Cert)
	_, err := leaf.Cert.Verify(x509.VerifyOptions{Roots: pool, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}})
	require.NoError(t, err)

	inter := ca.NewIntermediate(t)
	rsaLeaf := inter.IssueRSA(t, WithExtKeyUsage())
	assert.Empty(t, rsaLeaf.Cert.ExtKeyUsage)
	interPool := x509.NewCertPool()
	interPool.AddCert(inter.Cert)
	_, err = rsaLeaf.Cert.Verify(x509.VerifyOptions{Roots: pool, Intermediates: interPool, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny}})
	require.NoError(t, err)

	data := SecretData(leaf)
	assert.Equal(t, leaf.CertPEM, data["tls.crt"])
	assert.Equal(t, leaf.KeyPEM, data["tls.key"])
}

func TestEncryptKey_RoundTrips(t *testing.T) {
	leaf := NewCA(t).Issue(t)

	legacy, _ := pem.Decode(EncryptKeyLegacy(t, leaf.KeyPEM, "pw"))
	require.NotNil(t, legacy)
	assert.True(t, x509.IsEncryptedPEMBlock(legacy)) //nolint:staticcheck // SA1019: legacy OpenSSL PEM encryption is still used by customers and CI

	block, _ := pem.Decode(EncryptKeyPKCS8(t, leaf.KeyPEM, "pw"))
	require.NotNil(t, block)
	assert.Equal(t, "ENCRYPTED PRIVATE KEY", block.Type)
	_, err := pkcs8.ParsePKCS8PrivateKey(block.Bytes, []byte("pw"))
	require.NoError(t, err)
}
