package tls

import (
	"encoding/pem"
	"errors"
	"strings"
)

// FirstCertificateBlock returns the first "CERTIFICATE" block in certPEM. If there is none, the error
// says whether no certificate was given or one is present but can't be decoded.
func FirstCertificateBlock(certPEM string) (*pem.Block, error) {
	block, rest := pem.Decode([]byte(certPEM))
	for block != nil && block.Type != "CERTIFICATE" {
		block, rest = pem.Decode(rest)
	}
	if block != nil {
		return block, nil
	}
	if !strings.Contains(certPEM, "-----BEGIN CERTIFICATE-----") {
		return nil, errors.New("no PEM-encoded certificate found")
	}
	// LF and CRLF line endings both decode, so they are not listed as causes.
	return nil, errors.New("found a PEM certificate header but could not decode the certificate. Common causes are CR-only line endings, a byte order mark, escaped \\n sequences instead of real line breaks, indented BEGIN or END lines, extra characters on the BEGIN or END line, or invalid base64")
}
