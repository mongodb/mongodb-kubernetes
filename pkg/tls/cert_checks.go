package tls

import (
	"crypto"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"sort"
	"strings"
	"time"

	"github.com/youmark/pkcs8"
)

// ProblemCode identifies a kind of problem found in a TLS certificate Secret.
type ProblemCode string

const (
	ProblemNoCertificate           ProblemCode = "NoCertificate"
	ProblemCertUnparseable         ProblemCode = "CertUnparseable"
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

// Problem is a single finding with a human-readable detail.
type Problem struct {
	Code   ProblemCode
	Detail string
}

// KeyPairOptions describes how the private key is allowed to be encrypted.
type KeyPairOptions struct {
	Password          []byte
	HasPassword       bool
	AllowEncryptedKey bool
}

// KeyPair is the parsed result of a successful key pair check.
type KeyPair struct {
	Leaf          *x509.Certificate
	Intermediates []*x509.Certificate
}

const encryptedPKCS8BlockType = "ENCRYPTED PRIVATE KEY"

// CheckKeyPair parses the certificates in certPEM and the first private key in
// keyPEM and verifies that the key belongs to one of the certificates. For a
// combined tls.pem the same bytes are passed for both arguments. The returned
// KeyPair is nil whenever the leaf certificate cannot be determined.
func CheckKeyPair(certPEM, keyPEM []byte, opts KeyPairOptions) (*KeyPair, []Problem) {
	certs, problems := parseCertificates(certPEM)
	key, keyProblems := parsePrivateKey(keyPEM, opts)
	problems = append(problems, keyProblems...)

	if len(certs) == 0 || key == nil {
		return nil, problems
	}

	pub := key.Public()
	leafIdx := -1
	for i, c := range certs {
		if publicKeyEqual(c.PublicKey, pub) {
			leafIdx = i
			break
		}
	}
	if leafIdx < 0 {
		return nil, append(problems, Problem{ProblemKeyMismatch, "private key does not match any certificate in the Secret"})
	}

	kp := &KeyPair{Leaf: certs[leafIdx]}
	for i, c := range certs {
		if i != leafIdx {
			kp.Intermediates = append(kp.Intermediates, c)
		}
	}
	return kp, problems
}

func publicKeyEqual(a, b crypto.PublicKey) bool {
	eq, ok := a.(interface{ Equal(crypto.PublicKey) bool })
	return ok && eq.Equal(b)
}

func parseCertificates(data []byte) ([]*x509.Certificate, []Problem) {
	var certs []*x509.Certificate
	var problems []Problem
	sawBlock := false
	for rest := data; ; {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}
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
	for rest := data; ; {
		var b *pem.Block
		b, rest = pem.Decode(rest)
		if b == nil {
			break
		}
		if strings.HasSuffix(b.Type, "PRIVATE KEY") {
			block = b
			break
		}
	}
	if block == nil {
		return nil, []Problem{{ProblemNoPrivateKey, "no PEM private key block found"}}
	}

	der := block.Bytes
	//nolint:staticcheck // SA1019: legacy OpenSSL PEM encryption is still used by customers and CI
	legacyEncrypted := x509.IsEncryptedPEMBlock(block)
	pkcs8Encrypted := block.Type == encryptedPKCS8BlockType
	if legacyEncrypted || pkcs8Encrypted {
		if !opts.AllowEncryptedKey {
			return nil, []Problem{{ProblemEncryptedKeyUnsupported, "private key is encrypted, which is not supported for this certificate"}}
		}
		if !opts.HasPassword {
			return nil, []Problem{{ProblemEncryptedKeyNoPassword, "private key is encrypted but no key password is configured"}}
		}
		var err error
		if legacyEncrypted {
			//nolint:staticcheck // SA1019: legacy OpenSSL PEM encryption is still used by customers and CI
			der, err = x509.DecryptPEMBlock(block, opts.Password)
			if errors.Is(err, x509.IncorrectPasswordError) {
				return nil, []Problem{wrongPassword()}
			}
			if err != nil {
				return nil, []Problem{{ProblemUnknownKeyEncryption, "private key uses an encryption format the operator cannot read"}}
			}
			// The padding check used by DecryptPEMBlock lets about 1 in 256
			// wrong passwords through; the result is garbage that cannot be
			// parsed as a key.
			key, err := parseDERKey(der)
			if err != nil {
				return nil, []Problem{wrongPassword()}
			}
			return asSigner(key)
		} else {
			var key any
			key, err = pkcs8.ParsePKCS8PrivateKey(block.Bytes, opts.Password)
			if err != nil {
				return nil, []Problem{wrongPassword()}
			}
			return asSigner(key)
		}
	} else if strings.Contains(block.Headers["Proc-Type"], "ENCRYPTED") {
		return nil, []Problem{{ProblemUnknownKeyEncryption, "private key uses an encryption format the operator cannot read"}}
	}

	key, err := parseDERKey(der)
	if err != nil {
		return nil, []Problem{{ProblemKeyUnparseable, fmt.Sprintf("private key could not be parsed: %v", err)}}
	}
	return asSigner(key)
}

func wrongPassword() Problem {
	return Problem{ProblemWrongPassword, "private key could not be decrypted with the configured key password"}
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

func sortProblems(problems []Problem) []Problem {
	sort.Slice(problems, func(i, j int) bool {
		if problems[i].Code != problems[j].Code {
			return problems[i].Code < problems[j].Code
		}
		return problems[i].Detail < problems[j].Detail
	})
	return problems
}

func formatTime(t time.Time) string {
	return t.UTC().Format(time.RFC3339)
}

// CheckValidity reports whether cert is expired or not yet valid at now.
func CheckValidity(cert *x509.Certificate, now time.Time) []Problem {
	switch {
	case now.After(cert.NotAfter):
		return []Problem{{ProblemExpired, "certificate expired at " + formatTime(cert.NotAfter)}}
	case now.Before(cert.NotBefore):
		return []Problem{{ProblemNotYetValid, "certificate is not valid until " + formatTime(cert.NotBefore)}}
	}
	return nil
}

// CheckChain verifies that the leaf of kp chains to one of roots, using the
// intermediates carried in kp. Expiry is not reported here; see CheckValidity.
func CheckChain(kp *KeyPair, roots *x509.CertPool, now time.Time) []Problem {
	intermediates := x509.NewCertPool()
	for _, c := range kp.Intermediates {
		intermediates.AddCert(c)
	}
	_, err := kp.Leaf.Verify(x509.VerifyOptions{
		Roots:         roots,
		Intermediates: intermediates,
		CurrentTime:   now,
		KeyUsages:     []x509.ExtKeyUsage{x509.ExtKeyUsageAny},
	})
	if err == nil {
		return nil
	}
	var unknown x509.UnknownAuthorityError
	if errors.As(err, &unknown) {
		return []Problem{{ProblemUnknownAuthority, fmt.Sprintf("certificate is not signed by any CA in the trusted CA bundle (issuer: %s)", kp.Leaf.Issuer.String())}}
	}
	var invalid x509.CertificateInvalidError
	if errors.As(err, &invalid) && invalid.Reason == x509.Expired {
		return nil
	}
	return []Problem{{ProblemChainOther, fmt.Sprintf("certificate chain could not be verified: %v", err)}}
}

func ekuName(u x509.ExtKeyUsage) string {
	switch u {
	case x509.ExtKeyUsageServerAuth:
		return "serverAuth"
	case x509.ExtKeyUsageClientAuth:
		return "clientAuth"
	}
	return fmt.Sprintf("eku(%d)", int(u))
}

// CheckExtKeyUsage reports a problem when cert carries an extended key usage
// extension that contains neither want nor the any-usage value. A certificate
// without the extension is unrestricted and passes.
func CheckExtKeyUsage(cert *x509.Certificate, want x509.ExtKeyUsage) []Problem {
	if len(cert.ExtKeyUsage) == 0 && len(cert.UnknownExtKeyUsage) == 0 {
		return nil
	}
	have := make([]string, 0, len(cert.ExtKeyUsage))
	for _, u := range cert.ExtKeyUsage {
		if u == want || u == x509.ExtKeyUsageAny {
			return nil
		}
		have = append(have, ekuName(u))
	}
	return []Problem{{ProblemMissingEKU, fmt.Sprintf("certificate extended key usage (%s) does not include %s", strings.Join(have, ", "), ekuName(want))}}
}

// CheckHostname verifies that cert covers the host in hostOrHostPort. A port is
// ignored, matching is case-insensitive and a trailing dot is ignored.
func CheckHostname(cert *x509.Certificate, hostOrHostPort string) []Problem {
	if len(cert.DNSNames) == 0 && len(cert.IPAddresses) == 0 {
		return []Problem{{ProblemNoDNSNames, "certificate has no DNS or IP subject alternative names"}}
	}
	host := strings.TrimSuffix(strings.ToLower(StripPort(hostOrHostPort)), ".")
	if err := cert.VerifyHostname(host); err != nil {
		return []Problem{{ProblemMissingName, fmt.Sprintf("missing name %q (certificate has: %s)", host, strings.Join(cert.DNSNames, ", "))}}
	}
	return nil
}

// StripPort removes a trailing port from hostOrHostPort, returning the input
// unchanged when it has none.
func StripPort(hostOrHostPort string) string {
	host, _, err := net.SplitHostPort(hostOrHostPort)
	if err != nil {
		return hostOrHostPort
	}
	return host
}

// CABundle is the parsed form of a CA bundle. Pool holds only the usable
// certificates.
type CABundle struct {
	Pool   *x509.CertPool
	Usable []*x509.Certificate
}

// CheckCABundle parses a PEM CA bundle and keeps the certificates that are CAs
// and valid at now. Ignored individual certificates are reported as
// ProblemCAIgnoredCert, which callers are expected to only log.
func CheckCABundle(pemData []byte, now time.Time) (*CABundle, []Problem) {
	bundle := &CABundle{Pool: x509.NewCertPool()}
	var problems []Problem
	sawCert, sawKey := false, false
	for rest := pemData; ; {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}
		if strings.HasSuffix(block.Type, "PRIVATE KEY") {
			sawKey = true
			continue
		}
		if block.Type != "CERTIFICATE" {
			continue
		}
		sawCert = true
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			problems = append(problems, Problem{ProblemCertUnparseable, fmt.Sprintf("certificate could not be parsed: %v", err)})
			continue
		}
		reason := ""
		switch {
		case now.After(cert.NotAfter):
			reason = "expired at " + formatTime(cert.NotAfter)
		case now.Before(cert.NotBefore):
			reason = "not valid until " + formatTime(cert.NotBefore)
		case !cert.IsCA:
			reason = "not a CA"
		}
		if reason != "" {
			problems = append(problems, Problem{ProblemCAIgnoredCert, fmt.Sprintf("certificate %q is ignored (%s)", cert.Subject.String(), reason)})
			continue
		}
		bundle.Pool.AddCert(cert)
		bundle.Usable = append(bundle.Usable, cert)
	}
	if sawKey {
		problems = append(problems, Problem{ProblemCAContainsPrivateKey, "contains a private key; remove it (a CA bundle must only contain certificates)"})
	}
	switch {
	case !sawCert:
		problems = append(problems, Problem{ProblemCANoCertificate, "no PEM CERTIFICATE block found"})
	case len(bundle.Usable) == 0:
		problems = append(problems, Problem{ProblemCANoUsable, "contains no certificate that is both a CA and currently valid"})
	}
	return bundle, sortProblems(problems)
}
