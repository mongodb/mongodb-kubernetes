package tls

import (
	"bytes"
	"cmp"
	"crypto"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/pem"
	"errors"
	"fmt"
	"iter"
	"net"
	"slices"
	"strings"
	"time"

	"github.com/youmark/pkcs8"
)

type ProblemCode string

const (
	ProblemNoCertificate           ProblemCode = "NoCertificate"
	ProblemCertUnparseable         ProblemCode = "CertUnparseable"
	ProblemLeafUnparseable         ProblemCode = "LeafUnparseable"
	ProblemNoPrivateKey            ProblemCode = "NoPrivateKey"
	ProblemEncryptedKeyNoPassword  ProblemCode = "EncryptedKeyNoPassword"
	ProblemEncryptedKeyUnsupported ProblemCode = "EncryptedKeyUnsupported"
	ProblemWrongPassword           ProblemCode = "WrongPassword"
	ProblemUnknownKeyEncryption    ProblemCode = "UnknownKeyEncryption"
	ProblemKeyUnparseable          ProblemCode = "KeyUnparseable"
	ProblemKeyMismatch             ProblemCode = "KeyMismatch"
	ProblemExpired                 ProblemCode = "Expired"
	ProblemNotYetValid             ProblemCode = "NotYetValid"
	ProblemUnknownAuthority        ProblemCode = "UnknownAuthority"
	ProblemChainOther              ProblemCode = "ChainOther"
	ProblemMissingEKU              ProblemCode = "MissingEKU"
	ProblemNoDNSNames              ProblemCode = "NoDNSNames"
	ProblemMissingName             ProblemCode = "MissingName"
	ProblemCANoCertificate         ProblemCode = "CANoCertificate"
	ProblemCANoUsable              ProblemCode = "CANoUsable"
	ProblemCAContainsPrivateKey    ProblemCode = "CAContainsPrivateKey"
	ProblemCAIgnoredCert           ProblemCode = "CAIgnoredCert"
)

type Problem struct {
	Code   ProblemCode
	Detail string
}

type KeyPairOptions struct {
	Password          []byte
	HasPassword       bool
	AllowEncryptedKey bool
}

type KeyPair struct {
	Leaf          *x509.Certificate
	Intermediates []*x509.Certificate
}

// CheckKeyPair finds the certificate in certPEM that the first private key in keyPEM belongs to. A
// combined tls.pem passes the same bytes twice. KeyPair is nil when no leaf is found.
func CheckKeyPair(certPEM, keyPEM []byte, opts KeyPairOptions) (*KeyPair, []Problem) {
	certs, problems := parseCertificates(certPEM)
	key, keyProblems := parsePrivateKey(keyPEM, opts)
	problems = append(problems, keyProblems...)
	if key == nil {
		return nil, problems
	}

	leafIdx := slices.IndexFunc(certs, func(c *x509.Certificate) bool {
		eq, ok := c.PublicKey.(interface{ Equal(crypto.PublicKey) bool })
		return ok && eq.Equal(key.Public())
	})
	if leafIdx < 0 {
		// No parsed certificate matches the key, so its certificate is one Go could not parse.
		if i := slices.IndexFunc(problems, func(p Problem) bool { return p.Code == ProblemCertUnparseable }); i >= 0 {
			problems[i].Code = ProblemLeafUnparseable
			return nil, problems
		}
		if len(certs) == 0 {
			return nil, problems
		}
		return nil, append(problems, Problem{ProblemKeyMismatch, "private key does not match any certificate in the Secret"})
	}
	leaf := certs[leafIdx]
	return &KeyPair{Leaf: leaf, Intermediates: slices.Delete(certs, leafIdx, leafIdx+1)}, problems
}

func hasProblem(problems []Problem, code ProblemCode) bool {
	return slices.ContainsFunc(problems, func(p Problem) bool { return p.Code == code })
}

func pemBlocks(data []byte) iter.Seq[*pem.Block] {
	return func(yield func(*pem.Block) bool) {
		for rest := data; ; {
			var block *pem.Block
			block, rest = pem.Decode(rest)
			if block == nil || !yield(block) {
				return
			}
		}
	}
}

func parseCertificates(data []byte) ([]*x509.Certificate, []Problem) {
	var certs []*x509.Certificate
	var problems []Problem
	sawBlock := false
	for block := range pemBlocks(data) {
		if block.Type != "CERTIFICATE" {
			continue
		}
		sawBlock = true
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			problems = append(problems, Problem{ProblemCertUnparseable, fmt.Sprintf("certificate could not be parsed: %v", err)})
			continue
		}
		certs = append(certs, cert)
	}
	if !sawBlock {
		problems = append(problems, Problem{ProblemNoCertificate, "no PEM CERTIFICATE block found"})
	}
	return certs, problems
}

func parsePrivateKey(data []byte, opts KeyPairOptions) (crypto.Signer, []Problem) {
	var block *pem.Block
	for b := range pemBlocks(data) {
		if strings.HasSuffix(b.Type, "PRIVATE KEY") {
			block = b
			break
		}
	}
	if block == nil {
		return nil, []Problem{{ProblemNoPrivateKey, "no PEM private key block found"}}
	}

	//nolint:staticcheck // SA1019: legacy OpenSSL PEM encryption is still used by customers and CI
	legacy := x509.IsEncryptedPEMBlock(block)
	if !legacy && block.Type != "ENCRYPTED PRIVATE KEY" {
		key, err := parseDERKey(block.Bytes)
		if err != nil {
			return nil, []Problem{{ProblemKeyUnparseable, fmt.Sprintf("private key could not be parsed: %v", err)}}
		}
		return asSigner(key)
	}

	if !opts.AllowEncryptedKey {
		return nil, []Problem{{ProblemEncryptedKeyUnsupported, "private key is encrypted, which is not supported for this certificate"}}
	}
	if !opts.HasPassword {
		return nil, []Problem{{ProblemEncryptedKeyNoPassword, "private key is encrypted but no key password is configured"}}
	}
	if reason := pbes2Unreadable(block.Bytes); !legacy && reason != "" {
		return nil, []Problem{unknownKeyEncryption(reason)}
	}

	key, problems := decryptKey(block, legacy, opts.Password)
	// Whether mongot strips a trailing newline from the password file is unknown, so a key that
	// decrypts without it is not a certain failure.
	if trimmed := bytes.TrimRight(opts.Password, "\r\n"); hasProblem(problems, ProblemWrongPassword) && len(trimmed) < len(opts.Password) {
		if trimmedKey, trimmedProblems := decryptKey(block, legacy, trimmed); !hasProblem(trimmedProblems, ProblemWrongPassword) {
			key, problems = trimmedKey, trimmedProblems
		}
	}
	if problems != nil {
		return nil, problems
	}
	return asSigner(key)
}

// decryptKey reports ProblemWrongPassword only for failures that mean the password is wrong.
func decryptKey(block *pem.Block, legacy bool, password []byte) (key any, problems []Problem) {
	if legacy {
		//nolint:staticcheck // SA1019: legacy OpenSSL PEM encryption is still used by customers and CI
		der, err := x509.DecryptPEMBlock(block, password)
		if err != nil && !errors.Is(err, x509.IncorrectPasswordError) {
			return nil, []Problem{unknownKeyEncryption(err.Error())}
		}
		// The padding check lets about 1 in 256 wrong passwords through, yielding garbage.
		if key, err = parseDERKey(der); err != nil {
			return nil, []Problem{wrongPassword}
		}
		return key, nil
	}

	// youmark/pkcs8 treats an empty password as an unencrypted key.
	if len(password) == 0 {
		return nil, []Problem{wrongPassword}
	}
	// youmark/pkcs8 panics on IVs and ciphertexts that are not a whole number of blocks.
	defer func() {
		if r := recover(); r != nil {
			key, problems = nil, []Problem{unknownKeyEncryption(fmt.Sprint(r))}
		}
	}()
	key, err := pkcs8.ParsePKCS8PrivateKey(block.Bytes, password)
	switch {
	case err == nil:
		return key, nil
	case err.Error() == "pkcs8: incorrect password":
		return nil, []Problem{wrongPassword}
	}
	return nil, []Problem{unknownKeyEncryption(err.Error())}
}

var wrongPassword = Problem{ProblemWrongPassword, "private key could not be decrypted with the configured key password"}

func unknownKeyEncryption(reason string) Problem {
	return Problem{ProblemUnknownKeyEncryption, "private key uses an encryption format the operator cannot read (" + reason + ")"}
}

// The key-derivation parameters come from the Secret, so unbounded values could stall or exhaust the
// operator. OpenSSL defaults to PBKDF2 with 2048 iterations and scrypt with N=16384, r=8, p=1.
const (
	maxPBKDF2Iterations = 10_000_000
	maxScryptMemory     = 64 << 20
	maxScryptWork       = 1 << 22
)

var (
	oidPBES2  = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 5, 13}
	oidPBKDF2 = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 5, 12}
	oidScrypt = asn1.ObjectIdentifier{1, 3, 6, 1, 4, 1, 11591, 4, 11}
	// cbcCiphers are the PBES2 ciphers youmark/pkcs8 decrypts correctly. It decrypts AES-GCM as CBC.
	cbcCiphers = []asn1.ObjectIdentifier{{2, 16, 840, 1, 101, 3, 4, 1, 2}, {2, 16, 840, 1, 101, 3, 4, 1, 22}, {2, 16, 840, 1, 101, 3, 4, 1, 42}, {1, 2, 840, 113549, 3, 7}}
)

// pbes2Unreadable returns why youmark/pkcs8 cannot be trusted to decrypt a PBES2 key, or "". It reads
// only the cipher and the key-derivation parameters; youmark/pkcs8 rejects the rest.
func pbes2Unreadable(der []byte) string {
	var info struct {
		Algorithm struct {
			OID    asn1.ObjectIdentifier
			Params struct{ KDF, Cipher pkix.AlgorithmIdentifier }
		}
	}
	if _, err := asn1.Unmarshal(der, &info); err != nil || !info.Algorithm.OID.Equal(oidPBES2) {
		return ""
	}
	if cipher := info.Algorithm.Params.Cipher.Algorithm; !slices.ContainsFunc(cbcCiphers, cipher.Equal) {
		return "unsupported cipher " + cipher.String()
	}
	// PBKDF2 parameters are salt, iterations and optional fields; scrypt's are salt, N, r, p.
	kdf := info.Algorithm.Params.KDF
	var p struct {
		Salt    []byte
		N, R, P int `asn1:"optional"`
	}
	_, err := asn1.Unmarshal(kdf.Parameters.FullBytes, &p)
	switch {
	case kdf.Algorithm.Equal(oidPBKDF2) && (err != nil || p.N < 1 || p.N > maxPBKDF2Iterations),
		kdf.Algorithm.Equal(oidScrypt) && (err != nil || !scryptWithinLimits(p.N, p.R, p.P)):
		return "key derivation cost is above the operator's limits"
	}
	return ""
}

// scryptWithinLimits bounds N*r*p and scrypt's buffers (V: 128*N*r, B: 128*r*p, XY: 256*r bytes).
// Bounding each factor by maxScryptWork first keeps every product far from overflowing.
func scryptWithinLimits(n, r, p int) bool {
	if n < 1 || r < 1 || p < 1 || n > maxScryptWork || r > maxScryptWork || p > maxScryptWork {
		return false
	}
	return n*r <= maxScryptWork/p && 128*n*r+128*r*p+256*r <= maxScryptMemory
}

func asSigner(key any) (crypto.Signer, []Problem) {
	signer, ok := key.(crypto.Signer)
	if !ok {
		return nil, []Problem{{ProblemKeyUnparseable, fmt.Sprintf("private key could not be parsed: unsupported key type %T", key)}}
	}
	return signer, nil
}

func parseDERKey(der []byte) (any, error) {
	if key, err := x509.ParsePKCS8PrivateKey(der); err == nil {
		return key, nil
	}
	if key, err := x509.ParsePKCS1PrivateKey(der); err == nil {
		return key, nil
	}
	return x509.ParseECPrivateKey(der)
}

func CheckValidity(cert *x509.Certificate, now time.Time) []Problem {
	return checkValidity("certificate ", cert, now)
}

func checkValidity(what string, cert *x509.Certificate, now time.Time) []Problem {
	switch {
	case now.After(cert.NotAfter):
		return []Problem{{ProblemExpired, what + "expired at " + cert.NotAfter.UTC().Format(time.RFC3339)}}
	case now.Before(cert.NotBefore):
		return []Problem{{ProblemNotYetValid, what + "is not valid until " + cert.NotBefore.UTC().Format(time.RFC3339)}}
	}
	return nil
}

// CheckChain verifies that kp's leaf chains to roots through kp's intermediates. The leaf's own
// validity is left to CheckValidity, so the chain of an invalid leaf is verified at the nearest time
// the leaf is valid, ignoring validity errors then. An intermediate's expiry is reported when no
// valid chain avoids it.
func CheckChain(kp *KeyPair, roots *x509.CertPool, now time.Time) []Problem {
	intermediates := x509.NewCertPool()
	for _, c := range kp.Intermediates {
		intermediates.AddCert(c)
	}
	verify := func(at time.Time) error {
		_, err := kp.Leaf.Verify(x509.VerifyOptions{Roots: roots, Intermediates: intermediates, CurrentTime: at, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny}})
		return err
	}
	err := verify(now)
	var invalid x509.CertificateInvalidError
	if errors.As(err, &invalid) && invalid.Reason == x509.Expired && invalid.Cert.Equal(kp.Leaf) && !kp.Leaf.NotBefore.After(kp.Leaf.NotAfter) {
		at := kp.Leaf.NotAfter
		if now.Before(kp.Leaf.NotBefore) {
			at = kp.Leaf.NotBefore
		}
		if err = verify(at); errors.As(err, &invalid) && invalid.Reason == x509.Expired {
			return nil
		}
	}
	if err == nil {
		return nil
	}
	var unknown x509.UnknownAuthorityError
	if errors.As(err, &unknown) {
		return []Problem{{ProblemUnknownAuthority, fmt.Sprintf("certificate is not signed by any CA in the trusted CA bundle (issuer: %s)", kp.Leaf.Issuer.String())}}
	}
	if errors.As(err, &invalid) && invalid.Reason == x509.Expired && slices.ContainsFunc(kp.Intermediates, invalid.Cert.Equal) {
		return checkValidity(fmt.Sprintf("intermediate certificate %q ", invalid.Cert.Subject.String()), invalid.Cert, now)
	}
	return []Problem{{ProblemChainOther, fmt.Sprintf("certificate chain could not be verified: %v", err)}}
}

func ekuName(u x509.ExtKeyUsage) string {
	names := map[x509.ExtKeyUsage]string{x509.ExtKeyUsageServerAuth: "serverAuth", x509.ExtKeyUsageClientAuth: "clientAuth"}
	return cmp.Or(names[u], fmt.Sprintf("eku(%d)", int(u)))
}

// CheckExtKeyUsage reports a missing want; a certificate without the extension is unrestricted.
func CheckExtKeyUsage(cert *x509.Certificate, want x509.ExtKeyUsage) []Problem {
	if len(cert.ExtKeyUsage) == 0 && len(cert.UnknownExtKeyUsage) == 0 {
		return nil
	}
	var have []string
	for _, u := range cert.ExtKeyUsage {
		if u == want || u == x509.ExtKeyUsageAny {
			return nil
		}
		have = append(have, ekuName(u))
	}
	for _, oid := range cert.UnknownExtKeyUsage {
		have = append(have, oid.String())
	}
	return []Problem{{ProblemMissingEKU, fmt.Sprintf("certificate extended key usage (%s) does not include %s", strings.Join(have, ", "), ekuName(want))}}
}

// CheckHostname verifies that cert covers the host, ignoring a port, case and a trailing dot. A
// certificate without SANs whose CN matches is only ProblemNoDNSNames, as mongod may fall back to CN.
func CheckHostname(cert *x509.Certificate, hostOrHostPort string) []Problem {
	host := hostOrHostPort
	if h, _, err := net.SplitHostPort(hostOrHostPort); err == nil {
		host = h
	}
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	if cn := cert.Subject.CommonName; len(cert.DNSNames) == 0 && len(cert.IPAddresses) == 0 {
		if strings.EqualFold(cn, host) || (&x509.Certificate{DNSNames: []string{cn}}).VerifyHostname(host) == nil {
			return []Problem{{ProblemNoDNSNames, "certificate has no DNS or IP subject alternative names"}}
		}
		return []Problem{{ProblemMissingName, fmt.Sprintf("missing name %q (certificate has no subject alternative names, CN: %s)", host, cn)}}
	}
	if err := cert.VerifyHostname(host); err != nil {
		names := slices.Clone(cert.DNSNames)
		for _, ip := range cert.IPAddresses {
			names = append(names, ip.String())
		}
		return []Problem{{ProblemMissingName, fmt.Sprintf("missing name %q (certificate has: %s)", host, strings.Join(names, ", "))}}
	}
	return nil
}

// selfSigned reports whether cert is signed by its own key, which verifiers accept as a trust anchor
// even when it is not CA:TRUE. CheckSignature rejects MD5 as insecure, but that still counts.
func selfSigned(cert *x509.Certificate) bool {
	if !bytes.Equal(cert.RawIssuer, cert.RawSubject) {
		return false
	}
	err := cert.CheckSignature(cert.SignatureAlgorithm, cert.RawTBSCertificate, cert.Signature)
	var insecure x509.InsecureAlgorithmError
	return err == nil || errors.As(err, &insecure)
}

// CheckCABundle returns the certificates valid at now that can be trust anchors: CAs, version 1 and
// self-signed certificates. Each ignored certificate is a log-only ProblemCAIgnoredCert.
func CheckCABundle(pemData []byte, now time.Time) (usable []*x509.Certificate, problems []Problem) {
	certs, problems := parseCertificates(pemData)
	for i := range problems {
		if problems[i].Code == ProblemNoCertificate {
			problems[i].Code = ProblemCANoCertificate
		}
	}
	for _, cert := range certs {
		reason := ""
		if invalid := checkValidity("", cert, now); invalid != nil {
			reason = invalid[0].Detail
		} else if !cert.IsCA && cert.Version != 1 && !selfSigned(cert) {
			reason = "not a CA"
		}
		if reason != "" {
			problems = append(problems, Problem{ProblemCAIgnoredCert, fmt.Sprintf("certificate %q is ignored (%s)", cert.Subject.String(), reason)})
			continue
		}
		usable = append(usable, cert)
	}
	if _, key := parsePrivateKey(pemData, KeyPairOptions{}); !hasProblem(key, ProblemNoPrivateKey) {
		problems = append(problems, Problem{ProblemCAContainsPrivateKey, "contains a private key; remove it (a CA bundle must only contain certificates)"})
	}
	if !hasProblem(problems, ProblemCANoCertificate) && len(usable) == 0 {
		problems = append(problems, Problem{ProblemCANoUsable, "contains no certificate that is both a CA and currently valid"})
	}
	return usable, problems
}
