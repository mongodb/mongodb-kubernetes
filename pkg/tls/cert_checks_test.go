package tls

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mongodb/mongodb-kubernetes/pkg/test/certtest"
)

func TestCheckKeyPair(t *testing.T) {
	ca := certtest.NewCA(t)
	inter := ca.NewIntermediate(t)
	ecLeaf := ca.Issue(t)
	rsaLeaf := ca.IssueRSA(t)
	other := ca.Issue(t)
	legacy := certtest.EncryptKeyLegacy(t, rsaLeaf.KeyPEM, "secret")
	pk8 := certtest.EncryptKeyPKCS8(t, ecLeaf.KeyPEM, "secret")

	tests := []struct {
		name     string
		cert     []byte
		key      []byte
		opts     KeyPairOptions
		problems []Problem
		leafCN   string
		inters   int
	}{
		{name: "valid ECDSA", cert: ecLeaf.CertPEM, key: ecLeaf.KeyPEM, leafCN: "leaf"},
		{name: "valid RSA PKCS#1", cert: rsaLeaf.CertPEM, key: rsaLeaf.KeyPEM, leafCN: "leaf"},
		{
			name: "tls.pem", leafCN: "leaf",
			cert: append(append([]byte{}, ecLeaf.CertPEM...), ecLeaf.KeyPEM...),
			key:  append(append([]byte{}, ecLeaf.CertPEM...), ecLeaf.KeyPEM...),
		},
		{
			name: "chain", leafCN: "leaf", inters: 1,
			cert: append(append([]byte{}, ecLeaf.CertPEM...), inter.CertPEM...), key: ecLeaf.KeyPEM,
		},
		{
			name: "legacy right password", cert: rsaLeaf.CertPEM, key: legacy, leafCN: "leaf",
			opts: KeyPairOptions{Password: []byte("secret"), HasPassword: true, AllowEncryptedKey: true},
		},
		{
			name: "legacy wrong password", cert: rsaLeaf.CertPEM, key: legacy,
			opts:     KeyPairOptions{Password: []byte("nope"), HasPassword: true, AllowEncryptedKey: true},
			problems: []Problem{{ProblemWrongPassword, "private key could not be decrypted with the configured key password"}},
		},
		{
			name: "pkcs8 right password", cert: ecLeaf.CertPEM, key: pk8, leafCN: "leaf",
			opts: KeyPairOptions{Password: []byte("secret"), HasPassword: true, AllowEncryptedKey: true},
		},
		{
			name: "pkcs8 wrong password", cert: ecLeaf.CertPEM, key: pk8,
			opts:     KeyPairOptions{Password: []byte("nope"), HasPassword: true, AllowEncryptedKey: true},
			problems: []Problem{{ProblemWrongPassword, "private key could not be decrypted with the configured key password"}},
		},
		{
			name: "encrypted no password", cert: ecLeaf.CertPEM, key: pk8,
			opts:     KeyPairOptions{AllowEncryptedKey: true},
			problems: []Problem{{ProblemEncryptedKeyNoPassword, "private key is encrypted but no key password is configured"}},
		},
		{
			name: "encrypted not allowed", cert: ecLeaf.CertPEM, key: pk8,
			opts:     KeyPairOptions{Password: []byte("secret"), HasPassword: true},
			problems: []Problem{{ProblemEncryptedKeyUnsupported, "private key is encrypted, which is not supported for this certificate"}},
		},
		{
			name: "encrypted not allowed and no password", cert: ecLeaf.CertPEM, key: pk8,
			problems: []Problem{{ProblemEncryptedKeyUnsupported, "private key is encrypted, which is not supported for this certificate"}},
		},
		{
			name: "key mismatch", cert: ecLeaf.CertPEM, key: other.KeyPEM,
			problems: []Problem{{ProblemKeyMismatch, "private key does not match any certificate in the Secret"}},
		},
		{
			name: "garbage cert", cert: []byte("garbage"), key: ecLeaf.KeyPEM,
			problems: []Problem{{ProblemNoCertificate, "no PEM CERTIFICATE block found"}},
		},
		{
			name: "no key", cert: ecLeaf.CertPEM, key: []byte("garbage"),
			problems: []Problem{{ProblemNoPrivateKey, "no PEM private key block found"}},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			kp, problems := CheckKeyPair(tc.cert, tc.key, tc.opts)
			require.Equal(t, tc.problems, problems)
			if tc.problems != nil {
				assert.Nil(t, kp)
				return
			}
			require.NotNil(t, kp)
			assert.Equal(t, tc.leafCN, kp.Leaf.Subject.CommonName)
			assert.Len(t, kp.Intermediates, tc.inters)
		})
	}
}

func TestCheckKeyPair_CRLF(t *testing.T) {
	ca := certtest.NewCA(t)
	leaf := ca.Issue(t)
	crlf := func(b []byte) []byte { return bytes.ReplaceAll(b, []byte("\n"), []byte("\r\n")) }
	kp, problems := CheckKeyPair(crlf(leaf.CertPEM), crlf(leaf.KeyPEM), KeyPairOptions{})
	require.Nil(t, problems)
	require.NotNil(t, kp)
}

func TestCheckKeyPair_LeafNotFirst(t *testing.T) {
	ca := certtest.NewCA(t)
	inter := ca.NewIntermediate(t)
	leaf := ca.Issue(t)
	certPEM := append(append([]byte{}, inter.CertPEM...), leaf.CertPEM...)
	kp, problems := CheckKeyPair(certPEM, leaf.KeyPEM, KeyPairOptions{})
	require.Nil(t, problems)
	require.NotNil(t, kp)
	assert.Equal(t, "leaf", kp.Leaf.Subject.CommonName)
	require.Len(t, kp.Intermediates, 1)

	tlsPEM := append(append(append([]byte{}, leaf.KeyPEM...), inter.CertPEM...), leaf.CertPEM...)
	kp, problems = CheckKeyPair(tlsPEM, tlsPEM, KeyPairOptions{})
	require.Nil(t, problems)
	require.NotNil(t, kp)
	assert.Equal(t, "leaf", kp.Leaf.Subject.CommonName)
}

func TestCheckKeyPair_EmptyValues(t *testing.T) {
	for _, v := range []string{"", "  \n"} {
		kp, problems := CheckKeyPair([]byte(v), []byte(v), KeyPairOptions{})
		assert.Nil(t, kp)
		assert.Equal(t, []Problem{
			{ProblemNoCertificate, "no PEM CERTIFICATE block found"},
			{ProblemNoPrivateKey, "no PEM private key block found"},
		}, problems)
	}
}
