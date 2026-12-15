package tls

import (
	"bytes"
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
	ProblemPasswordTrailingNewline ProblemCode = "PasswordTrailingNewline"
	ProblemEmptyKeyPassword        ProblemCode = "EmptyKeyPassword"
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
		// A certificate Go could not parse may be the one the key belongs to.
		if slices.ContainsFunc(problems, func(p Problem) bool { return p.Code == ProblemCertUnparseable }) {
			return nil, problems
		}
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

// pemBlocks yields the PEM blocks in data, in order.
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
	legacyEncrypted := x509.IsEncryptedPEMBlock(block)
	pkcs8Encrypted := block.Type == encryptedPKCS8BlockType
	if !legacyEncrypted && !pkcs8Encrypted {
		if strings.Contains(block.Headers["Proc-Type"], "ENCRYPTED") {
			return nil, []Problem{unknownKeyEncryption("")}
		}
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
	if pkcs8Encrypted {
		if problems := checkPKCS8Encryption(block.Bytes); problems != nil {
			return nil, problems
		}
	}

	key, problems := decryptKey(block, legacyEncrypted, opts.Password)
	if len(problems) == 1 && problems[0].Code == ProblemWrongPassword {
		// Whether mongot strips a trailing newline from the password file is unknown, so a key
		// that decrypts only without it is not a certain failure.
		if trimmed := bytes.TrimRight(opts.Password, "\r\n"); len(trimmed) < len(opts.Password) {
			trimmedKey, trimmedProblems := decryptKey(block, legacyEncrypted, trimmed)
			switch {
			case trimmedProblems == nil:
				signer, signerProblems := asSigner(trimmedKey)
				return signer, append(signerProblems, Problem{ProblemPasswordTrailingNewline, "private key decrypts only after removing the trailing newline from the key password"})
			case trimmedProblems[0].Code == ProblemEmptyKeyPassword:
				return nil, trimmedProblems
			}
		}
	}
	if problems != nil {
		return nil, problems
	}
	return asSigner(key)
}

// decryptKey decrypts a legacy OpenSSL or PKCS#8 encrypted key block. Only failures that mean
// the password is wrong are reported as ProblemWrongPassword.
func decryptKey(block *pem.Block, legacy bool, password []byte) (any, []Problem) {
	if !legacy {
		// youmark/pkcs8 treats an empty password as "not encrypted", so whether an empty password
		// is right cannot be checked.
		if len(password) == 0 {
			return nil, []Problem{{ProblemEmptyKeyPassword, "key password is empty, so the operator cannot decrypt the private key to check it"}}
		}
		key, err := pkcs8.ParsePKCS8PrivateKey(block.Bytes, password)
		switch {
		case err == nil:
			return key, nil
		// youmark/pkcs8 reports a decryption that does not yield a key this way; its other errors are
		// about the encryption format.
		case err.Error() == "pkcs8: incorrect password":
			return nil, []Problem{wrongPassword()}
		}
		return nil, []Problem{unknownKeyEncryption("")}
	}

	//nolint:staticcheck // SA1019: legacy OpenSSL PEM encryption is still used by customers and CI
	der, err := x509.DecryptPEMBlock(block, password)
	if errors.Is(err, x509.IncorrectPasswordError) {
		return nil, []Problem{wrongPassword()}
	}
	if err != nil {
		return nil, []Problem{unknownKeyEncryption("")}
	}
	// The padding check used by DecryptPEMBlock lets about 1 in 256 wrong passwords through; the
	// result is garbage that cannot be parsed as a key.
	key, err := parseDERKey(der)
	if err != nil {
		return nil, []Problem{wrongPassword()}
	}
	return key, nil
}

func unknownKeyEncryption(reason string) Problem {
	detail := "private key uses an encryption format the operator cannot read"
	if reason != "" {
		detail += " (" + reason + ")"
	}
	return Problem{ProblemUnknownKeyEncryption, detail}
}

// Bounds on the key-derivation cost of an encrypted PKCS#8 key; the parameters come from the
// Secret, so an unbounded value could stall or exhaust the operator. OpenSSL's defaults are
// PBKDF2 with 2048 iterations and scrypt with N=16384, r=8, p=1.
const (
	maxPBKDF2Iterations = 10_000_000
	maxScryptMemory     = 64 << 20 // scrypt allocates 128*N*r + 128*r*p + 256*r bytes
	maxScryptWork       = 1 << 22  // N*r*p
)

var (
	oidPBES2          = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 5, 13}
	oidPBKDF2         = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 5, 12}
	oidScrypt         = asn1.ObjectIdentifier{1, 3, 6, 1, 4, 1, 11591, 4, 11}
	oidHMACWithSHA1   = asn1.ObjectIdentifier{1, 2, 840, 113549, 2, 7}
	oidHMACWithSHA256 = asn1.ObjectIdentifier{1, 2, 840, 113549, 2, 9}
)

// pkcs8Ciphers are the CBC ciphers youmark/pkcs8 decrypts correctly, keyed by OID, with their
// block and key sizes. youmark registers AES-GCM too but decrypts it as CBC.
var pkcs8Ciphers = map[string]struct{ blockSize, keySize int }{
	"2.16.840.1.101.3.4.1.2":  {16, 16}, // aes128-CBC
	"2.16.840.1.101.3.4.1.22": {16, 24}, // aes192-CBC
	"2.16.840.1.101.3.4.1.42": {16, 32}, // aes256-CBC
	"1.2.840.113549.3.7":      {8, 24},  // des-ede3-cbc
}

// checkPKCS8Encryption inspects an EncryptedPrivateKeyInfo before decrypting it. It returns a
// ProblemUnknownKeyEncryption when youmark/pkcs8 cannot decrypt the format correctly, when the
// parameters would make it panic, or when the key-derivation cost is above the bounds.
func checkPKCS8Encryption(der []byte) []Problem {
	unknown := func(reason string) []Problem { return []Problem{unknownKeyEncryption(reason)} }
	var info struct {
		Algorithm     pkix.AlgorithmIdentifier
		EncryptedData []byte
	}
	if _, err := asn1.Unmarshal(der, &info); err != nil {
		return unknown("malformed encrypted key")
	}
	if !info.Algorithm.Algorithm.Equal(oidPBES2) {
		return unknown("algorithm " + info.Algorithm.Algorithm.String())
	}
	var params struct {
		KDF    pkix.AlgorithmIdentifier
		Cipher pkix.AlgorithmIdentifier
	}
	if _, err := asn1.Unmarshal(info.Algorithm.Parameters.FullBytes, &params); err != nil {
		return unknown("malformed PBES2 parameters")
	}
	cipher, ok := pkcs8Ciphers[params.Cipher.Algorithm.String()]
	if !ok {
		return unknown("cipher " + params.Cipher.Algorithm.String())
	}
	var iv []byte
	if _, err := asn1.Unmarshal(params.Cipher.Parameters.FullBytes, &iv); err != nil || len(iv) != cipher.blockSize ||
		len(info.EncryptedData) == 0 || len(info.EncryptedData)%cipher.blockSize != 0 {
		return unknown("malformed cipher parameters")
	}

	switch {
	case params.KDF.Algorithm.Equal(oidPBKDF2):
		var kdf struct {
			Salt           []byte
			IterationCount int
			KeyLength      int                      `asn1:"optional"`
			PRF            pkix.AlgorithmIdentifier `asn1:"optional"`
		}
		if _, err := asn1.Unmarshal(params.KDF.Parameters.FullBytes, &kdf); err != nil || kdf.IterationCount < 1 {
			return unknown("malformed PBKDF2 parameters")
		}
		prf := kdf.PRF.Algorithm
		switch {
		case len(prf) != 0 && !prf.Equal(oidHMACWithSHA1) && !prf.Equal(oidHMACWithSHA256):
			return unknown("PBKDF2 hash " + prf.String())
		// youmark/pkcs8 does not read keyLength and then misses a PRF that follows it.
		case kdf.KeyLength != 0 && (kdf.KeyLength != cipher.keySize || prf.Equal(oidHMACWithSHA256)):
			return unknown("PBKDF2 key length")
		case kdf.IterationCount > maxPBKDF2Iterations:
			return unknown(fmt.Sprintf("PBKDF2 iteration count %d is above the operator's limit of %d", kdf.IterationCount, maxPBKDF2Iterations))
		}
	case params.KDF.Algorithm.Equal(oidScrypt):
		var kdf struct {
			Salt      []byte
			N, R, P   int
			KeyLength int `asn1:"optional"`
		}
		if _, err := asn1.Unmarshal(params.KDF.Parameters.FullBytes, &kdf); err != nil ||
			kdf.N < 2 || kdf.N&(kdf.N-1) != 0 || kdf.R < 1 || kdf.P < 1 || (kdf.KeyLength != 0 && kdf.KeyLength != cipher.keySize) {
			return unknown("malformed scrypt parameters")
		}
		if !scryptWithinLimits(kdf.N, kdf.R, kdf.P) {
			return unknown(fmt.Sprintf("scrypt parameters N=%d, r=%d, p=%d are above the operator's limits", kdf.N, kdf.R, kdf.P))
		}
	default:
		return unknown("key derivation " + params.KDF.Algorithm.String())
	}
	return nil
}

// scryptWithinLimits reports whether scrypt's buffers (V: 128*N*r, B: 128*r*p, XY: 256*r bytes)
// fit in maxScryptMemory and N*r*p fits in maxScryptWork. Every bound divides before it
// multiplies, so no product overflows.
func scryptWithinLimits(n, r, p int) bool {
	left := maxScryptMemory
	if r > left/256 {
		return false
	}
	left -= 256 * r
	if n > left/128/r {
		return false
	}
	left -= 128 * n * r
	if p > left/128/r {
		return false
	}
	return n*r <= maxScryptWork/p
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

// validityProblem returns ProblemExpired with cert's NotAfter, or ProblemNotYetValid with its
// NotBefore, when now is outside cert's validity window, and "" otherwise.
func validityProblem(cert *x509.Certificate, now time.Time) (ProblemCode, string) {
	switch {
	case now.After(cert.NotAfter):
		return ProblemExpired, cert.NotAfter.UTC().Format(time.RFC3339)
	case now.Before(cert.NotBefore):
		return ProblemNotYetValid, cert.NotBefore.UTC().Format(time.RFC3339)
	}
	return "", ""
}

// CheckValidity reports whether cert is expired or not yet valid at now.
func CheckValidity(cert *x509.Certificate, now time.Time) []Problem {
	return checkValidity("certificate", cert, now)
}

func checkValidity(what string, cert *x509.Certificate, now time.Time) []Problem {
	switch code, bound := validityProblem(cert, now); code {
	case ProblemExpired:
		return []Problem{{code, what + " expired at " + bound}}
	case ProblemNotYetValid:
		return []Problem{{code, what + " is not valid until " + bound}}
	}
	return nil
}

// CheckChain verifies that the leaf of kp chains to one of roots, using the
// intermediates carried in kp. The leaf's own expiry is not reported here; see
// CheckValidity. An intermediate outside its validity window is reported when no
// valid chain exists without it.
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
		if invalid.Cert.Equal(kp.Leaf) {
			return nil
		}
		if slices.ContainsFunc(kp.Intermediates, invalid.Cert.Equal) {
			return checkValidity(fmt.Sprintf("intermediate certificate %q", invalid.Cert.Subject.String()), invalid.Cert, now)
		}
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

// selfSigned reports whether cert is signed by its own key. Verifiers accept such a
// certificate as a trust anchor for itself even when it is not CA:TRUE. An MD5 signature,
// which CheckSignature rejects as insecure, does not disqualify it.
func selfSigned(cert *x509.Certificate) bool {
	if !bytes.Equal(cert.RawIssuer, cert.RawSubject) {
		return false
	}
	err := cert.CheckSignature(cert.SignatureAlgorithm, cert.RawTBSCertificate, cert.Signature)
	var insecure x509.InsecureAlgorithmError
	return err == nil || errors.As(err, &insecure)
}

// CheckCABundle parses a PEM CA bundle and keeps the certificates that are valid
// at now and can be trust anchors: CAs, version 1 certificates and self-signed
// certificates. Ignored individual certificates are reported as
// ProblemCAIgnoredCert, which callers are expected to only log.
func CheckCABundle(pemData []byte, now time.Time) (*CABundle, []Problem) {
	bundle := &CABundle{Pool: x509.NewCertPool()}
	var problems []Problem
	sawCert, sawKey := false, false
	for block := range pemBlocks(pemData) {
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
		code, bound := validityProblem(cert, now)
		switch {
		case code == ProblemExpired:
			reason = "expired at " + bound
		case code == ProblemNotYetValid:
			reason = "not valid until " + bound
		case !cert.IsCA && cert.Version != 1 && !selfSigned(cert):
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
