package tls

import (
	"crypto"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"strings"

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
