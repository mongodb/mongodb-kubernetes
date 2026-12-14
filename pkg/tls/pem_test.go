package tls

import (
	"encoding/pem"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFirstCertificateBlock(t *testing.T) {
	cert := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte("cert")}))
	key := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: []byte("key")}))
	csr := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: []byte("csr")}))
	missing := "no PEM-encoded certificate found"
	malformed := "found a PEM certificate header but could not decode the certificate"

	tests := []struct {
		name          string
		certPEM       string
		expectedError string
	}{
		{name: "LF", certPEM: cert},
		{name: "CRLF", certPEM: strings.ReplaceAll(cert, "\n", "\r\n")},
		{name: "key then certificate", certPEM: key + cert},
		{name: "empty", certPEM: "", expectedError: missing},
		{name: "not PEM", certPEM: "not a certificate", expectedError: missing},
		{name: "key only", certPEM: key, expectedError: missing},
		{name: "certificate request only", certPEM: csr, expectedError: missing},
		{name: "CR only", certPEM: strings.ReplaceAll(cert, "\n", "\r"), expectedError: malformed},
		{name: "malformed certificate then key", certPEM: strings.Replace(cert, "-----END CERTIFICATE-----", "-----END CERTIFICATE-----x", 1) + key, expectedError: malformed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			block, err := FirstCertificateBlock(tt.certPEM)
			if tt.expectedError == "" {
				require.NoError(t, err)
				assert.Equal(t, []byte("cert"), block.Bytes)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.expectedError)
		})
	}
}
