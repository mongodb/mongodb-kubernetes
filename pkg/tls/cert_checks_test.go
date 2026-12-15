package tls

import (
	"bytes"
	"crypto"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/pem"
	"fmt"
	"os"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/youmark/pkcs8"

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
	pk8OpenSSLDefaults := certtest.EncryptKeyPKCS8WithOpts(t, ecLeaf.KeyPEM, "secret", &pkcs8.Opts{
		Cipher:  pkcs8.AES256CBC,
		KDFOpts: pkcs8.PBKDF2Opts{SaltSize: 16, IterationCount: 2048, HMACHash: crypto.SHA256},
	})
	pk8Scrypt := certtest.EncryptKeyPKCS8WithOpts(t, ecLeaf.KeyPEM, "secret", &pkcs8.Opts{
		Cipher:  pkcs8.AES256CBC,
		KDFOpts: pkcs8.ScryptOpts{SaltSize: 16, CostParameter: 16384, BlockSize: 8, ParallelizationParameter: 1},
	})
	pk8DES3 := certtest.EncryptKeyPKCS8WithOpts(t, ecLeaf.KeyPEM, "secret", &pkcs8.Opts{
		Cipher:  pkcs8.TripleDESCBC,
		KDFOpts: pkcs8.PBKDF2Opts{SaltSize: 8, IterationCount: 2048, HMACHash: crypto.SHA1},
	})
	aes256CBC := asn1.ObjectIdentifier{2, 16, 840, 1, 101, 3, 4, 1, 42}
	pbkdf2 := func(iterations int, prf asn1.ObjectIdentifier) pkix.AlgorithmIdentifier {
		return algorithm(t, oidPBKDF2, struct {
			Salt           []byte
			IterationCount int
			PRF            pkix.AlgorithmIdentifier
		}{make([]byte, 16), iterations, pkix.AlgorithmIdentifier{Algorithm: prf, Parameters: asn1.NullRawValue}})
	}
	scrypt := func(n, r, p int) pkix.AlgorithmIdentifier {
		return algorithm(t, oidScrypt, struct {
			Salt    []byte
			N, R, P int
		}{make([]byte, 16), n, r, p})
	}
	pbes1 := encryptedPKCS8(t, algorithm(t, asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 12, 1, 3}, struct {
		Salt       []byte
		Iterations int
	}{make([]byte, 8), 2048}), make([]byte, 64))
	bigIterations := encryptedPKCS8(t, pbes2(t, pbkdf2(1<<40, oidHMACWithSHA256), aes256CBC, make([]byte, 16)), make([]byte, 64))
	bigScrypt := encryptedPKCS8(t, pbes2(t, scrypt(1<<20, 8, 1), aes256CBC, make([]byte, 16)), make([]byte, 64))
	bigScryptP := scryptKey(t, 2, 1, 1<<21)
	bigScryptR := scryptKey(t, 2, 1<<18, 8)
	sha512PRF := encryptedPKCS8(t, pbes2(t, pbkdf2(2048, asn1.ObjectIdentifier{1, 2, 840, 113549, 2, 11}), aes256CBC, make([]byte, 16)), make([]byte, 64))
	shortIV := encryptedPKCS8(t, pbes2(t, pbkdf2(2048, oidHMACWithSHA256), aes256CBC, make([]byte, 8)), make([]byte, 64))
	aes256GCM := encryptedPKCS8(t, pbes2(t, pbkdf2(2048, oidHMACWithSHA256), asn1.ObjectIdentifier{2, 16, 840, 1, 101, 3, 4, 1, 46}, make([]byte, 16)), make([]byte, 64))

	garbageCert := []byte("not a certificate")
	_, garbageCertErr := x509.ParseCertificate(garbageCert)
	require.Error(t, garbageCertErr)
	unparseableLeafThenIntermediate := append(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: garbageCert}), inter.CertPEM...)

	encryptedOpts := func(password string) KeyPairOptions {
		return KeyPairOptions{Password: []byte(password), HasPassword: true, AllowEncryptedKey: true}
	}
	unknownEncryption := func(reason string) []Problem {
		return []Problem{{ProblemUnknownKeyEncryption, "private key uses an encryption format the operator cannot read (" + reason + ")"}}
	}
	trailingNewline := []Problem{{ProblemPasswordTrailingNewline, "private key decrypts only after removing the trailing newline from the key password"}}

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
		{name: "pkcs8 OpenSSL defaults", cert: ecLeaf.CertPEM, key: pk8OpenSSLDefaults, opts: encryptedOpts("secret"), leafCN: "leaf"},
		{name: "pkcs8 scrypt OpenSSL defaults", cert: ecLeaf.CertPEM, key: pk8Scrypt, opts: encryptedOpts("secret"), leafCN: "leaf"},
		{name: "pkcs8 3DES with SHA-1", cert: ecLeaf.CertPEM, key: pk8DES3, opts: encryptedOpts("secret"), leafCN: "leaf"},
		{
			name: "pkcs8 PBES1 is not a wrong password", cert: ecLeaf.CertPEM, key: pbes1, opts: encryptedOpts("secret"),
			problems: unknownEncryption("algorithm 1.2.840.113549.1.12.1.3"),
		},
		{
			name: "pkcs8 unsupported PRF is not a wrong password", cert: ecLeaf.CertPEM, key: sha512PRF, opts: encryptedOpts("secret"),
			problems: unknownEncryption("PBKDF2 hash 1.2.840.113549.2.11"),
		},
		{
			name: "pkcs8 AES-GCM is not a wrong password", cert: ecLeaf.CertPEM, key: aes256GCM, opts: encryptedOpts("secret"),
			problems: unknownEncryption("cipher 2.16.840.1.101.3.4.1.46"),
		},
		{
			name: "pkcs8 IV of the wrong size", cert: ecLeaf.CertPEM, key: shortIV, opts: encryptedOpts("secret"),
			problems: unknownEncryption("malformed cipher parameters"),
		},
		{
			name: "pkcs8 PBKDF2 iterations above the limit", cert: ecLeaf.CertPEM, key: bigIterations, opts: encryptedOpts("secret"),
			problems: unknownEncryption("PBKDF2 iteration count 1099511627776 is above the operator's limit of 10000000"),
		},
		{
			name: "pkcs8 scrypt memory above the limit", cert: ecLeaf.CertPEM, key: bigScrypt, opts: encryptedOpts("secret"),
			problems: unknownEncryption("scrypt parameters N=1048576, r=8, p=1 are above the operator's limits"),
		},
		{
			name: "pkcs8 scrypt parallelism buffer above the limit", cert: ecLeaf.CertPEM, key: bigScryptP, opts: encryptedOpts("secret"),
			problems: unknownEncryption("scrypt parameters N=2, r=1, p=2097152 are above the operator's limits"),
		},
		{
			name: "pkcs8 scrypt block size above the limit", cert: ecLeaf.CertPEM, key: bigScryptR, opts: encryptedOpts("secret"),
			problems: unknownEncryption("scrypt parameters N=2, r=262144, p=8 are above the operator's limits"),
		},
		{
			name: "pkcs8 empty password", cert: ecLeaf.CertPEM, key: pk8, opts: encryptedOpts(""),
			problems: []Problem{{ProblemEmptyKeyPassword, "key password is empty, so the operator cannot decrypt the private key to check it"}},
		},
		{
			name: "pkcs8 password that is only a newline", cert: ecLeaf.CertPEM, key: pk8, opts: encryptedOpts("\n"),
			problems: []Problem{{ProblemEmptyKeyPassword, "key password is empty, so the operator cannot decrypt the private key to check it"}},
		},
		{
			name: "legacy password with trailing newline", cert: rsaLeaf.CertPEM, key: legacy, leafCN: "leaf",
			opts: encryptedOpts("secret\n"), problems: trailingNewline,
		},
		{
			name: "pkcs8 password with trailing CRLF", cert: ecLeaf.CertPEM, key: pk8, leafCN: "leaf",
			opts: encryptedOpts("secret\r\n"), problems: trailingNewline,
		},
		{
			name: "wrong password with trailing newline", cert: ecLeaf.CertPEM, key: pk8, opts: encryptedOpts("nope\n"),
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
			name: "unparseable leaf before an intermediate is not a key mismatch", cert: unparseableLeafThenIntermediate, key: ecLeaf.KeyPEM,
			problems: []Problem{{ProblemCertUnparseable, fmt.Sprintf("certificate could not be parsed: %v", garbageCertErr)}},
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
			if tc.leafCN == "" {
				assert.Nil(t, kp)
				return
			}
			require.NotNil(t, kp)
			assert.Equal(t, tc.leafCN, kp.Leaf.Subject.CommonName)
			assert.Len(t, kp.Intermediates, tc.inters)
		})
	}
}

func algorithm(t *testing.T, oid asn1.ObjectIdentifier, params any) pkix.AlgorithmIdentifier {
	t.Helper()
	der, err := asn1.Marshal(params)
	require.NoError(t, err)
	return pkix.AlgorithmIdentifier{Algorithm: oid, Parameters: asn1.RawValue{FullBytes: der}}
}

func pbes2(t *testing.T, kdf pkix.AlgorithmIdentifier, cipher asn1.ObjectIdentifier, iv []byte) pkix.AlgorithmIdentifier {
	t.Helper()
	ivDER, err := asn1.Marshal(iv)
	require.NoError(t, err)
	return algorithm(t, oidPBES2, struct{ KDF, Cipher pkix.AlgorithmIdentifier }{kdf, pkix.AlgorithmIdentifier{Algorithm: cipher, Parameters: asn1.RawValue{FullBytes: ivDER}}})
}

// encryptedPKCS8 builds an "ENCRYPTED PRIVATE KEY" block with the given algorithm and data,
// for formats youmark/pkcs8 cannot produce.
func encryptedPKCS8(t *testing.T, alg pkix.AlgorithmIdentifier, data []byte) []byte {
	t.Helper()
	der, err := asn1.Marshal(struct {
		Algorithm     pkix.AlgorithmIdentifier
		EncryptedData []byte
	}{alg, data})
	require.NoError(t, err)
	return pem.EncodeToMemory(&pem.Block{Type: encryptedPKCS8BlockType, Bytes: der})
}

func scryptKey(t *testing.T, n, r, p int) []byte {
	t.Helper()
	kdf := algorithm(t, oidScrypt, struct {
		Salt    []byte
		N, R, P int
	}{make([]byte, 16), n, r, p})
	return encryptedPKCS8(t, pbes2(t, kdf, asn1.ObjectIdentifier{2, 16, 840, 1, 101, 3, 4, 1, 42}, make([]byte, 16)), make([]byte, 64))
}

// Keys over the cost limits are rejected before scrypt allocates its buffers, including on the
// trailing-newline retry.
func TestCheckKeyPair_ScryptLimitsCheckedBeforeDecrypting(t *testing.T) {
	leaf := certtest.NewCA(t).Issue(t)
	for _, key := range [][]byte{scryptKey(t, 2, 1, 1<<21), scryptKey(t, 2, 1<<18, 8)} {
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		_, problems := CheckKeyPair(leaf.CertPEM, key, KeyPairOptions{Password: []byte("secret\n"), HasPassword: true, AllowEncryptedKey: true})
		runtime.ReadMemStats(&after)
		require.Len(t, problems, 1)
		assert.Equal(t, ProblemUnknownKeyEncryption, problems[0].Code)
		assert.Less(t, after.TotalAlloc-before.TotalAlloc, uint64(8<<20))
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

func TestCheckKeyPair_LegacyUndecodablePlaintextReportsWrongPassword(t *testing.T) {
	ca := certtest.NewCA(t)
	leaf := ca.IssueRSA(t)
	// Valid padding but a plaintext that is not a key: the same outcome as a
	// wrong password that happens to pass the padding check.
	//nolint:staticcheck // SA1019: legacy OpenSSL PEM encryption is still used by customers and CI
	block, err := x509.EncryptPEMBlock(rand.Reader, "RSA PRIVATE KEY", []byte("not a private key"), []byte("secret"), x509.PEMCipherAES256)
	require.NoError(t, err)
	keyPEM := pem.EncodeToMemory(block)

	opts := KeyPairOptions{Password: []byte("secret"), HasPassword: true, AllowEncryptedKey: true}
	kp, problems := CheckKeyPair(leaf.CertPEM, keyPEM, opts)
	require.Nil(t, kp)
	require.Equal(t, []Problem{wrongPassword()}, problems)
}

var testNow = time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC)

func TestCheckValidity(t *testing.T) {
	ca := certtest.NewCA(t)
	expired := ca.Issue(t, certtest.WithValidity(testNow.Add(-48*time.Hour), testNow.Add(-24*time.Hour)))
	future := ca.Issue(t, certtest.WithValidity(testNow.Add(24*time.Hour), testNow.Add(48*time.Hour)))
	valid := ca.Issue(t, certtest.WithValidity(testNow.Add(-24*time.Hour), testNow.Add(24*time.Hour)))

	assert.Equal(t, []Problem{{ProblemExpired, "certificate expired at 2026-11-28T00:00:00Z"}}, CheckValidity(expired.Cert, testNow))
	assert.Equal(t, []Problem{{ProblemNotYetValid, "certificate is not valid until 2026-11-30T00:00:00Z"}}, CheckValidity(future.Cert, testNow))
	assert.Nil(t, CheckValidity(valid.Cert, testNow))
}

func TestCheckChain(t *testing.T) {
	ca := certtest.NewCA(t)
	otherCA := certtest.NewCA(t)
	inter := ca.NewIntermediate(t, certtest.WithCommonName("test-intermediate"))
	leaf := ca.Issue(t)
	viaInter := inter.Issue(t)

	pool := func(cas ...*certtest.CA) *x509.CertPool {
		p := x509.NewCertPool()
		for _, c := range cas {
			p.AddCert(c.Cert)
		}
		return p
	}

	assert.Nil(t, CheckChain(&KeyPair{Leaf: leaf.Cert}, pool(ca), time.Now()))

	problems := CheckChain(&KeyPair{Leaf: leaf.Cert}, pool(otherCA), time.Now())
	assert.Equal(t, []Problem{{
		ProblemUnknownAuthority,
		"certificate is not signed by any CA in the trusted CA bundle (issuer: CN=test-ca)",
	}}, problems)

	assert.Nil(t, CheckChain(&KeyPair{Leaf: viaInter.Cert, Intermediates: []*x509.Certificate{inter.Cert}}, pool(ca), time.Now()))

	// An expired leaf is reported by CheckValidity only.
	expired := ca.Issue(t, certtest.WithValidity(testNow.Add(-48*time.Hour), testNow.Add(-24*time.Hour)))
	assert.Nil(t, CheckChain(&KeyPair{Leaf: expired.Cert}, pool(ca), testNow))

	rootCA := certtest.NewCA(t, certtest.WithValidity(testNow.Add(-1000*time.Hour), testNow.Add(1000*time.Hour)))
	expiredInter := rootCA.NewIntermediate(t, certtest.WithCommonName("expired-intermediate"),
		certtest.WithValidity(testNow.Add(-100*time.Hour), testNow.Add(-time.Hour)))
	futureInter := rootCA.NewIntermediate(t, certtest.WithCommonName("future-intermediate"),
		certtest.WithValidity(testNow.Add(time.Hour), testNow.Add(100*time.Hour)))
	validAtNow := certtest.WithValidity(testNow.Add(-50*time.Hour), testNow.Add(100*time.Hour))
	viaExpired := expiredInter.Issue(t, validAtNow)
	viaFuture := futureInter.Issue(t, validAtNow)
	assert.Equal(t, []Problem{{ProblemExpired, fmt.Sprintf(`intermediate certificate "CN=expired-intermediate" expired at %s`, formatTime(expiredInter.Cert.NotAfter))}},
		CheckChain(&KeyPair{Leaf: viaExpired.Cert, Intermediates: []*x509.Certificate{expiredInter.Cert}}, pool(rootCA), testNow))
	assert.Equal(t, []Problem{{ProblemNotYetValid, fmt.Sprintf(`intermediate certificate "CN=future-intermediate" is not valid until %s`, formatTime(futureInter.Cert.NotBefore))}},
		CheckChain(&KeyPair{Leaf: viaFuture.Cert, Intermediates: []*x509.Certificate{futureInter.Cert}}, pool(rootCA), testNow))
}

func TestCheckExtKeyUsage(t *testing.T) {
	ca := certtest.NewCA(t)
	none := ca.Issue(t, certtest.WithExtKeyUsage())
	serverOnly := ca.Issue(t, certtest.WithExtKeyUsage(x509.ExtKeyUsageServerAuth))
	both := ca.Issue(t)
	anyEKU := ca.Issue(t, certtest.WithExtKeyUsage(x509.ExtKeyUsageAny))
	other := ca.Issue(t, certtest.WithExtKeyUsage(x509.ExtKeyUsageCodeSigning))

	assert.Nil(t, CheckExtKeyUsage(none.Cert, x509.ExtKeyUsageClientAuth))
	assert.Nil(t, CheckExtKeyUsage(both.Cert, x509.ExtKeyUsageClientAuth))
	assert.Nil(t, CheckExtKeyUsage(anyEKU.Cert, x509.ExtKeyUsageClientAuth))
	assert.Equal(t, []Problem{{ProblemMissingEKU, "certificate extended key usage (serverAuth) does not include clientAuth"}},
		CheckExtKeyUsage(serverOnly.Cert, x509.ExtKeyUsageClientAuth))
	assert.Equal(t, []Problem{{ProblemMissingEKU, fmt.Sprintf("certificate extended key usage (eku(%d)) does not include serverAuth", x509.ExtKeyUsageCodeSigning)}},
		CheckExtKeyUsage(other.Cert, x509.ExtKeyUsageServerAuth))
}

func TestCheckHostname(t *testing.T) {
	ca := certtest.NewCA(t)
	leaf := ca.Issue(t, certtest.WithDNSNames("a.example.com", "b.example.com"))
	noSANs := ca.Issue(t, certtest.WithDNSNames())

	assert.Nil(t, CheckHostname(leaf.Cert, "a.example.com"))
	assert.Equal(t, []Problem{{ProblemMissingName, `missing name "c.example.com" (certificate has: a.example.com, b.example.com)`}},
		CheckHostname(leaf.Cert, "c.example.com"))
	assert.Equal(t, []Problem{{ProblemNoDNSNames, "certificate has no DNS or IP subject alternative names"}},
		CheckHostname(noSANs.Cert, "a.example.com"))
}

func TestCheckHostname_Normalisation(t *testing.T) {
	ca := certtest.NewCA(t)
	wild := ca.Issue(t, certtest.WithDNSNames("*.mdb-search-search-0-svc.ns.svc.cluster.local"))
	assert.Nil(t, CheckHostname(wild.Cert, "mdb-search-search-0-0.mdb-search-search-0-svc.ns.svc.cluster.local:27028"))

	lower := ca.Issue(t, certtest.WithDNSNames("mdb.example.com"))
	assert.Nil(t, CheckHostname(lower.Cert, "MDB.Example.COM"))

	plain := ca.Issue(t, certtest.WithDNSNames("host.example.com"))
	assert.Nil(t, CheckHostname(plain.Cert, "host.example.com."))
}

func TestStripPort(t *testing.T) {
	assert.Equal(t, "a.b", StripPort("a.b:27028"))
	assert.Equal(t, "a.b", StripPort("a.b"))
	assert.Equal(t, "::1", StripPort("[::1]:1"))
}

func TestCheckCABundle(t *testing.T) {
	ca := certtest.NewCA(t)
	now := time.Now()
	expiredCA := certtest.NewCA(t, certtest.WithValidity(now.Add(-48*time.Hour), now.Add(-24*time.Hour)))
	leaf := ca.Issue(t)
	join := func(parts ...[]byte) []byte { return bytes.Join(parts, nil) }

	t.Run("good", func(t *testing.T) {
		b, problems := CheckCABundle(ca.CertPEM, time.Now())
		assert.Nil(t, problems)
		require.NotNil(t, b)
		assert.Len(t, b.Usable, 1)
	})

	t.Run("mixed", func(t *testing.T) {
		b, problems := CheckCABundle(join(ca.CertPEM, expiredCA.CertPEM, leaf.CertPEM), now)
		require.NotNil(t, b)
		assert.Len(t, b.Usable, 1)
		require.Len(t, problems, 2)
		for _, p := range problems {
			assert.Equal(t, ProblemCAIgnoredCert, p.Code)
		}
		assert.Contains(t, problems[0].Detail+problems[1].Detail, "expired at "+formatTime(expiredCA.Cert.NotAfter))
		assert.Contains(t, problems[0].Detail+problems[1].Detail, "not a CA")
	})

	t.Run("self-signed non-CA certificate is its own trust anchor", func(t *testing.T) {
		self := certtest.SelfSigned(t)
		require.False(t, self.Cert.IsCA)
		b, problems := CheckCABundle(self.CertPEM, now)
		assert.Nil(t, problems)
		require.NotNil(t, b)
		assert.Len(t, b.Usable, 1)
		assert.Nil(t, CheckChain(&KeyPair{Leaf: self.Cert}, b.Pool, now))
	})

	t.Run("version 1 self-signed SHA-1 certificate", func(t *testing.T) {
		data, err := os.ReadFile("testdata/v1-self-signed.crt")
		require.NoError(t, err)
		b, problems := CheckCABundle(data, now)
		assert.Nil(t, problems)
		require.NotNil(t, b)
		require.Len(t, b.Usable, 1)
		assert.Equal(t, 1, b.Usable[0].Version)
	})

	t.Run("version 1 certificate issued by another CA", func(t *testing.T) {
		data, err := os.ReadFile("testdata/v1-issued.crt")
		require.NoError(t, err)
		b, problems := CheckCABundle(data, now)
		assert.Nil(t, problems)
		require.NotNil(t, b)
		require.Len(t, b.Usable, 1)
		assert.Equal(t, 1, b.Usable[0].Version)
		assert.False(t, selfSigned(b.Usable[0]))
	})

	t.Run("only expired", func(t *testing.T) {
		_, problems := CheckCABundle(expiredCA.CertPEM, now)
		require.Len(t, problems, 2)
		assert.Equal(t, ProblemCAIgnoredCert, problems[0].Code)
		assert.Equal(t, ProblemCANoUsable, problems[1].Code)
		assert.Equal(t, "contains no certificate that is both a CA and currently valid", problems[1].Detail)
	})

	t.Run("private key", func(t *testing.T) {
		b, problems := CheckCABundle(join(ca.CertPEM, leaf.KeyPEM), time.Now())
		require.NotNil(t, b)
		assert.Equal(t, []Problem{{ProblemCAContainsPrivateKey, "contains a private key; remove it (a CA bundle must only contain certificates)"}}, problems)
	})

	t.Run("garbage", func(t *testing.T) {
		_, problems := CheckCABundle([]byte("garbage"), time.Now())
		assert.Equal(t, []Problem{{ProblemCANoCertificate, "no PEM CERTIFICATE block found"}}, problems)
	})
}

func TestCheckCABundle_E2EFixture(t *testing.T) {
	data, err := os.ReadFile("../../docker/mongodb-kubernetes-tests/tests/opsmanager/fixtures/ca-tls-full-chain.crt")
	require.NoError(t, err)
	block, _ := pem.Decode(data)
	require.NotNil(t, block)
	b, problems := CheckCABundle(data, testNow)
	require.NotNil(t, b)
	assert.NotEmpty(t, b.Usable)
	for _, p := range problems {
		assert.Equal(t, ProblemCAIgnoredCert, p.Code, p.Detail)
	}
}
