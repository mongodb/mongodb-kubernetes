package tls

import (
	"bytes"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/pem"
	"fmt"
	"net"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/youmark/pkcs8"

	"github.com/mongodb/mongodb-kubernetes/pkg/test/certtest"
)

var testNow = time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC)

func encryptPKCS8(t *testing.T, keyPEM []byte, opts *pkcs8.Opts) []byte {
	block, _ := pem.Decode(keyPEM)
	key, err := x509.ParseECPrivateKey(block.Bytes)
	require.NoError(t, err)
	der, err := pkcs8.MarshalPrivateKey(key, []byte("secret"), opts)
	require.NoError(t, err)
	return pem.EncodeToMemory(&pem.Block{Type: "ENCRYPTED PRIVATE KEY", Bytes: der})
}

// pbes2Key builds an AES-256-CBC PBES2 key with the given key derivation and ciphertext, for
// parameters youmark/pkcs8 cannot or should not produce.
func pbes2Key(t *testing.T, kdf asn1.ObjectIdentifier, kdfParams any, ciphertext []byte) []byte {
	raw := func(v any) asn1.RawValue {
		der, err := asn1.Marshal(v)
		require.NoError(t, err)
		return asn1.RawValue{FullBytes: der}
	}
	cipher := pkix.AlgorithmIdentifier{Algorithm: asn1.ObjectIdentifier{2, 16, 840, 1, 101, 3, 4, 1, 42}, Parameters: raw(make([]byte, 16))}
	params := struct{ KDF, Cipher pkix.AlgorithmIdentifier }{pkix.AlgorithmIdentifier{Algorithm: kdf, Parameters: raw(kdfParams)}, cipher}
	info := struct {
		Algorithm pkix.AlgorithmIdentifier
		Data      []byte
	}{pkix.AlgorithmIdentifier{Algorithm: asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 5, 13}, Parameters: raw(params)}, ciphertext}
	return pem.EncodeToMemory(&pem.Block{Type: "ENCRYPTED PRIVATE KEY", Bytes: raw(info).FullBytes})
}

func TestCheckKeyPair(t *testing.T) {
	ca := certtest.NewCA(t)
	inter := ca.NewIntermediate(t)
	ec := ca.Issue(t)
	rsa := ca.IssueRSA(t)
	legacy := certtest.EncryptKeyLegacy(t, rsa.KeyPEM, "secret")
	pk8 := encryptPKCS8(t, ec.KeyPEM, nil)
	gcmBlock, _ := pem.Decode(pk8)
	gcmBlock.Bytes = bytes.Replace(gcmBlock.Bytes, []byte{0x65, 0x03, 0x04, 0x01, 0x2a}, []byte{0x65, 0x03, 0x04, 0x01, 0x2e}, 1) // AES-256-CBC to AES-256-GCM
	//nolint:staticcheck // SA1019: legacy OpenSSL PEM encryption is still used by customers and CI
	notAKey, err := x509.EncryptPEMBlock(rand.Reader, "RSA PRIVATE KEY", []byte("not a private key"), []byte("secret"), x509.PEMCipherAES256)
	require.NoError(t, err)
	join := func(parts ...[]byte) []byte { return bytes.Join(parts, nil) }
	crlf := func(b []byte) []byte { return bytes.ReplaceAll(b, []byte("\n"), []byte("\r\n")) }
	unparseable := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte("not a certificate")})
	salt := make([]byte, 16)
	type pbkdf2Params struct {
		Salt       []byte
		Iterations int
	}
	type scryptParams struct {
		Salt    []byte
		N, R, P int
	}
	encrypted := func(password string) KeyPairOptions {
		return KeyPairOptions{Password: []byte(password), HasPassword: true, AllowEncryptedKey: true}
	}

	tests := []struct {
		name   string
		cert   []byte
		key    []byte
		opts   KeyPairOptions
		codes  []ProblemCode
		inters int
	}{
		{name: "ECDSA", cert: ec.CertPEM, key: ec.KeyPEM},
		{name: "RSA PKCS#1", cert: rsa.CertPEM, key: rsa.KeyPEM},
		{name: "tls.pem", cert: join(ec.CertPEM, ec.KeyPEM), key: join(ec.CertPEM, ec.KeyPEM)},
		{name: "tls.pem with key and intermediate first", cert: join(ec.KeyPEM, inter.CertPEM, ec.CertPEM), key: join(ec.KeyPEM, inter.CertPEM, ec.CertPEM), inters: 1},
		{name: "chain", cert: join(ec.CertPEM, inter.CertPEM), key: ec.KeyPEM, inters: 1},
		{name: "CRLF", cert: crlf(ec.CertPEM), key: crlf(ec.KeyPEM)},
		{name: "legacy right password", cert: rsa.CertPEM, key: legacy, opts: encrypted("secret")},
		{name: "legacy wrong password", cert: rsa.CertPEM, key: legacy, opts: encrypted("nope"), codes: []ProblemCode{ProblemWrongPassword}},
		{name: "legacy plaintext that is not a key", cert: rsa.CertPEM, key: pem.EncodeToMemory(notAKey), opts: encrypted("secret"), codes: []ProblemCode{ProblemWrongPassword}},
		{name: "legacy password with trailing newline", cert: rsa.CertPEM, key: legacy, opts: encrypted("secret\n")},
		{name: "pkcs8 right password", cert: ec.CertPEM, key: pk8, opts: encrypted("secret")},
		{name: "pkcs8 wrong password", cert: ec.CertPEM, key: pk8, opts: encrypted("nope"), codes: []ProblemCode{ProblemWrongPassword}},
		{name: "pkcs8 password with trailing CRLF", cert: ec.CertPEM, key: pk8, opts: encrypted("secret\r\n")},
		{name: "pkcs8 wrong password with trailing newline", cert: ec.CertPEM, key: pk8, opts: encrypted("nope\n"), codes: []ProblemCode{ProblemWrongPassword}},
		{name: "pkcs8 empty password", cert: ec.CertPEM, key: pk8, opts: encrypted(""), codes: []ProblemCode{ProblemWrongPassword}},
		{name: "pkcs8 password that is only a newline", cert: ec.CertPEM, key: pk8, opts: encrypted("\n"), codes: []ProblemCode{ProblemWrongPassword}},
		{name: "pkcs8 AES-GCM, which youmark/pkcs8 decrypts as CBC", cert: ec.CertPEM, key: pem.EncodeToMemory(gcmBlock), opts: encrypted("secret"), codes: []ProblemCode{ProblemUnknownKeyEncryption}},
		{
			name: "pkcs8 scrypt OpenSSL defaults", cert: ec.CertPEM, opts: encrypted("secret"),
			key: encryptPKCS8(t, ec.KeyPEM, &pkcs8.Opts{Cipher: pkcs8.AES256CBC, KDFOpts: pkcs8.ScryptOpts{SaltSize: 16, CostParameter: 16384, BlockSize: 8, ParallelizationParameter: 1}}),
		},
		{name: "pkcs8 PBKDF2 iterations above the limit", cert: ec.CertPEM, key: pbes2Key(t, oidPBKDF2, pbkdf2Params{salt, 1 << 40}, make([]byte, 64)), opts: encrypted("secret"), codes: []ProblemCode{ProblemUnknownKeyEncryption}},
		{name: "pkcs8 scrypt N above the limit", cert: ec.CertPEM, key: pbes2Key(t, oidScrypt, scryptParams{salt, 1 << 20, 8, 1}, make([]byte, 64)), opts: encrypted("secret\n"), codes: []ProblemCode{ProblemUnknownKeyEncryption}},
		{name: "pkcs8 scrypt p above the limit", cert: ec.CertPEM, key: pbes2Key(t, oidScrypt, scryptParams{salt, 2, 1, 1 << 21}, make([]byte, 64)), opts: encrypted("secret"), codes: []ProblemCode{ProblemUnknownKeyEncryption}},
		{name: "pkcs8 scrypt r above the limit", cert: ec.CertPEM, key: pbes2Key(t, oidScrypt, scryptParams{salt, 2, 1 << 18, 8}, make([]byte, 64)), opts: encrypted("secret"), codes: []ProblemCode{ProblemUnknownKeyEncryption}},
		{name: "pkcs8 ciphertext that is not whole blocks", cert: ec.CertPEM, key: pbes2Key(t, oidPBKDF2, pbkdf2Params{salt, 2048}, make([]byte, 63)), opts: encrypted("secret"), codes: []ProblemCode{ProblemUnknownKeyEncryption}},
		{name: "encrypted without password", cert: ec.CertPEM, key: pk8, opts: KeyPairOptions{AllowEncryptedKey: true}, codes: []ProblemCode{ProblemEncryptedKeyNoPassword}},
		{name: "encrypted not allowed", cert: ec.CertPEM, key: pk8, opts: KeyPairOptions{Password: []byte("secret"), HasPassword: true}, codes: []ProblemCode{ProblemEncryptedKeyUnsupported}},
		{name: "key mismatch", cert: ec.CertPEM, key: ca.Issue(t).KeyPEM, codes: []ProblemCode{ProblemKeyMismatch}},
		{name: "unparseable leaf before an intermediate", cert: join(unparseable, inter.CertPEM), key: ec.KeyPEM, codes: []ProblemCode{ProblemLeafUnparseable}},
		{name: "unparseable certificate with an unparseable key", cert: unparseable, key: []byte("garbage"), codes: []ProblemCode{ProblemCertUnparseable, ProblemNoPrivateKey}},
		{name: "garbage", cert: []byte("garbage"), key: []byte("garbage"), codes: []ProblemCode{ProblemNoCertificate, ProblemNoPrivateKey}},
		{name: "empty", codes: []ProblemCode{ProblemNoCertificate, ProblemNoPrivateKey}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			kp, problems := CheckKeyPair(tc.cert, tc.key, tc.opts)
			var codes []ProblemCode
			for _, p := range problems {
				codes = append(codes, p.Code)
			}
			require.Equal(t, tc.codes, codes, "%v", problems)
			if tc.codes != nil {
				assert.Nil(t, kp)
				return
			}
			require.NotNil(t, kp)
			assert.Equal(t, "leaf", kp.Leaf.Subject.CommonName)
			assert.Len(t, kp.Intermediates, tc.inters)
		})
	}
}

func TestLeafChecks(t *testing.T) {
	ca := certtest.NewCA(t, certtest.WithValidity(testNow.Add(-1000*time.Hour), testNow.Add(1000*time.Hour)))
	validAtNow := certtest.WithValidity(testNow.Add(-50*time.Hour), testNow.Add(100*time.Hour))
	inter := ca.NewIntermediate(t, validAtNow)
	expiredInter := ca.NewIntermediate(t, certtest.WithCommonName("expired-intermediate"), certtest.WithValidity(testNow.Add(-100*time.Hour), testNow.Add(-time.Hour)))
	issue := func(opts ...certtest.CertOption) *x509.Certificate {
		return ca.Issue(t, append(opts, validAtNow)...).Cert
	}
	selfSigned := certtest.NewCA(t, validAtNow, func(c *x509.Certificate) { c.IsCA = false })
	expired := ca.Issue(t, certtest.WithValidity(testNow.Add(-48*time.Hour), testNow.Add(-24*time.Hour))).Cert
	future := ca.Issue(t, certtest.WithValidity(testNow.Add(24*time.Hour), testNow.Add(48*time.Hour))).Cert
	chain := func(root *certtest.Cert, inters ...*x509.Certificate) func(*x509.Certificate) []Problem {
		return func(leaf *x509.Certificate) []Problem {
			pool := x509.NewCertPool()
			pool.AddCert(root.Cert)
			return CheckChain(&KeyPair{Leaf: leaf, Intermediates: inters}, pool, testNow)
		}
	}
	validity := func(cert *x509.Certificate) []Problem { return CheckValidity(cert, testNow) }
	eku := func(cert *x509.Certificate) []Problem { return CheckExtKeyUsage(cert, x509.ExtKeyUsageServerAuth) }
	host := func(name string) func(*x509.Certificate) []Problem {
		return func(cert *x509.Certificate) []Problem { return CheckHostname(cert, name) }
	}
	ip := func(ip string) certtest.CertOption {
		return func(c *x509.Certificate) { c.DNSNames, c.IPAddresses = nil, []net.IP{net.ParseIP(ip)} }
	}
	unknownEKU := func(c *x509.Certificate) {
		c.ExtKeyUsage, c.UnknownExtKeyUsage = nil, []asn1.ObjectIdentifier{{1, 2, 3, 4}}
	}
	missingEKU := func(have string) []Problem {
		return []Problem{{ProblemMissingEKU, "certificate extended key usage (" + have + ") does not include serverAuth"}}
	}
	ab := certtest.WithDNSNames("a.example.com", "b.example.com")

	tests := []struct {
		name  string
		cert  *x509.Certificate
		check func(*x509.Certificate) []Problem
		want  []Problem
	}{
		{"valid", issue(), validity, nil},
		{"expired", expired, validity, []Problem{{ProblemExpired, "certificate expired at 2026-11-28T00:00:00Z"}}},
		{"not yet valid", future, validity, []Problem{{ProblemNotYetValid, "certificate is not valid until 2026-11-30T00:00:00Z"}}},
		{"chain to root", issue(), chain(ca), nil},
		{"chain via intermediate", inter.Issue(t, validAtNow).Cert, chain(ca, inter.Cert), nil},
		{"chain of an expired leaf is left to CheckValidity", expired, chain(ca), nil},
		{"chain of a self-signed non-CA certificate to itself", selfSigned.Cert, chain(selfSigned), nil},
		{"unknown authority", issue(), chain(certtest.NewCA(t)), []Problem{{ProblemUnknownAuthority, "certificate is not signed by any CA in the trusted CA bundle (issuer: CN=test-ca)"}}},
		{"expired intermediate", expiredInter.Issue(t, validAtNow).Cert, chain(ca, expiredInter.Cert), []Problem{{ProblemExpired, `intermediate certificate "CN=expired-intermediate" expired at ` + expiredInter.Cert.NotAfter.UTC().Format(time.RFC3339)}}},
		{"no EKU extension", issue(certtest.WithExtKeyUsage()), eku, nil},
		{"EKU any", issue(certtest.WithExtKeyUsage(x509.ExtKeyUsageAny)), eku, nil},
		{"EKU server and client", issue(), eku, nil},
		{"EKU client only", issue(certtest.WithExtKeyUsage(x509.ExtKeyUsageClientAuth)), eku, missingEKU("clientAuth")},
		{"EKU other", issue(certtest.WithExtKeyUsage(x509.ExtKeyUsageCodeSigning)), eku, missingEKU(fmt.Sprintf("eku(%d)", x509.ExtKeyUsageCodeSigning))},
		{"EKU unknown only", issue(unknownEKU), eku, missingEKU("1.2.3.4")},
		{"hostname", issue(ab), host("a.example.com"), nil},
		{"hostname wildcard and port", issue(certtest.WithDNSNames("*.svc.ns.svc.cluster.local")), host("pod-0.svc.ns.svc.cluster.local:27028"), nil},
		{"hostname case and trailing dot", issue(certtest.WithDNSNames("mdb.example.com")), host("MDB.Example.COM."), nil},
		{"hostname IPv6 with port", issue(ip("::1")), host("[::1]:27028"), nil},
		{"hostname missing", issue(ab), host("c.example.com"), []Problem{{ProblemMissingName, `missing name "c.example.com" (certificate has: a.example.com, b.example.com)`}}},
		{"hostname missing with IP SANs only", issue(ip("10.0.0.1")), host("a.example.com"), []Problem{{ProblemMissingName, `missing name "a.example.com" (certificate has: 10.0.0.1)`}}},
		{"hostname without SANs and another CN", issue(certtest.WithDNSNames()), host("a.example.com"), []Problem{{ProblemMissingName, `missing name "a.example.com" (certificate has no subject alternative names, CN: leaf)`}}},
		{"hostname without SANs and a matching wildcard CN", issue(certtest.WithDNSNames(), certtest.WithCommonName("*.Example.com")), host("a.example.com:443"), []Problem{{ProblemNoDNSNames, "certificate has no DNS or IP subject alternative names"}}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, tc.check(tc.cert))
		})
	}
}

func TestCheckCABundle(t *testing.T) {
	ca := certtest.NewCA(t)
	now := time.Now()
	expiredCA := certtest.NewCA(t, certtest.WithCommonName("expired-ca"), certtest.WithValidity(now.Add(-48*time.Hour), now.Add(-24*time.Hour)))
	leaf := ca.Issue(t)
	selfSigned := certtest.NewCA(t, func(c *x509.Certificate) { c.IsCA = false })
	read := func(path string) []byte {
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		return data
	}
	expiredIgnored := Problem{ProblemCAIgnoredCert, fmt.Sprintf(`certificate "CN=expired-ca" is ignored (expired at %s)`, expiredCA.Cert.NotAfter.UTC().Format(time.RFC3339))}

	tests := []struct {
		name   string
		data   []byte
		usable int
		want   []Problem
	}{
		{"CA", ca.CertPEM, 1, nil},
		{"mixed", bytes.Join([][]byte{ca.CertPEM, expiredCA.CertPEM, leaf.CertPEM}, nil), 1, []Problem{expiredIgnored, {ProblemCAIgnoredCert, `certificate "CN=leaf" is ignored (not a CA)`}}},
		{"self-signed non-CA certificate", selfSigned.CertPEM, 1, nil},
		{"version 1 self-signed SHA-1 certificate", read("testdata/v1-self-signed.crt"), 1, nil},
		{"version 1 certificate issued by another CA", read("testdata/v1-issued.crt"), 1, nil},
		{"only expired", expiredCA.CertPEM, 0, []Problem{expiredIgnored, {ProblemCANoUsable, "contains no certificate that is both a CA and currently valid"}}},
		{"private key", bytes.Join([][]byte{ca.CertPEM, leaf.KeyPEM}, nil), 1, []Problem{{ProblemCAContainsPrivateKey, "contains a private key; remove it (a CA bundle must only contain certificates)"}}},
		{"garbage", []byte("garbage"), 0, []Problem{{ProblemCANoCertificate, "no PEM CERTIFICATE block found"}}},
		{"only unparseable certificates", pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte("x")}), 0, []Problem{{ProblemCertUnparseable, "certificate could not be parsed: x509: malformed certificate"}, {ProblemCANoUsable, "contains no certificate that is both a CA and currently valid"}}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			usable, problems := CheckCABundle(tc.data, now)
			assert.Equal(t, tc.want, problems)
			assert.Len(t, usable, tc.usable)
		})
	}
}
