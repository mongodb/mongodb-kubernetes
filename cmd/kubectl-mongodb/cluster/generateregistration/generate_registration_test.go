package generateregistration

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/util/validation"

	cryptorand "crypto/rand"

	"github.com/mongodb/mongodb-kubernetes/pkg/resourcenames"
)

func TestParseFlags(t *testing.T) {
	tests := []struct {
		name            string
		cluster         string
		context         string
		operatorNs      string
		wantClusterName string
		wantLogicalName string
		wantError       string
	}{
		{name: "missing member cluster rejected", context: "east-ctx", operatorNs: "mongodb", wantError: "[member-cluster, member-cluster-context, operator-namespace]"},
		{name: "missing member cluster context rejected", cluster: "cluster-east", operatorNs: "mongodb", wantError: "[member-cluster, member-cluster-context, operator-namespace]"},
		{name: "missing operator namespace rejected", cluster: "cluster-east", context: "east-ctx", wantError: "[member-cluster, member-cluster-context, operator-namespace]"},
		{name: "whitespace-only member cluster rejected", cluster: "  ", context: "east-ctx", operatorNs: "mongodb", wantError: "[member-cluster, member-cluster-context, operator-namespace]"},
		{name: "RFC 1123 member cluster passes through unchanged", cluster: "cluster-east", context: "east-ctx", operatorNs: "mongodb", wantClusterName: "cluster-east", wantLogicalName: "cluster-east"},
		{name: "non RFC 1123 member cluster used unchanged as logical name", cluster: "gke_east_us", context: "east-ctx", operatorNs: "mongodb", wantLogicalName: "gke_east_us"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			saved := flags
			defer func() { flags = saved }()
			flags.memberCluster = tc.cluster
			flags.memberClusterContext = tc.context
			flags.operatorNamespace = tc.operatorNs

			opts, err := parseFlags()
			if tc.wantError != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantError)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.wantLogicalName, opts.MemberClusterLogicalName)
			if tc.wantClusterName != "" {
				assert.Equal(t, tc.wantClusterName, opts.MemberClusterName)
			} else {
				assert.Regexp(t, regexp.MustCompile("^gke-east-us-[0-9a-f]{8}$"), opts.MemberClusterName)
				assert.LessOrEqual(t, len(resourcenames.MemberClusterCredentialSecretName(opts.MemberClusterName)), validation.DNS1123SubdomainMaxLength)
			}
		})
	}
}

func TestStrayPositionalArgsRejectedBeforeClientIO(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		http.NotFound(w, nil)
	}))
	defer server.Close()

	kubeconfig := writeTestFile(t, t.TempDir(), "kubeconfig", fmt.Appendf(nil, `apiVersion: v1
kind: Config
current-context: east-ctx
clusters:
- name: east
  cluster:
    server: %s
contexts:
- name: east-ctx
  context:
    cluster: east
    user: east
users:
- name: east
  user:
    token: test
`, server.URL))
	t.Setenv("KUBECONFIG", kubeconfig)

	reset := func() {
		GenerateRegistrationCmd.Flags().VisitAll(func(f *pflag.Flag) {
			require.NoError(t, f.Value.Set(f.DefValue))
			f.Changed = false
		})
	}
	reset()
	t.Cleanup(reset)

	var stdout bytes.Buffer
	GenerateRegistrationCmd.SilenceUsage = true
	t.Cleanup(func() { GenerateRegistrationCmd.SilenceUsage = false })
	GenerateRegistrationCmd.SetOut(&stdout)
	GenerateRegistrationCmd.SetErr(io.Discard)
	GenerateRegistrationCmd.SetArgs([]string{"--member-cluster=cluster-east", "--member-cluster-context=east-ctx", "--operator-namespace=mongodb", "extra"})

	err := GenerateRegistrationCmd.Execute()

	require.Error(t, err)
	assert.Contains(t, err.Error(), `unexpected arguments ["extra"]`)
	assert.Empty(t, stdout.String(), "no YAML must be written")
	assert.Zero(t, requests.Load(), "the member cluster must not be contacted")
}

func TestLoadMemberClusterApiServerCA(t *testing.T) {
	caPEM := generateTestCAPEM(t, "member-cluster-ca")

	tests := []struct {
		name      string
		flagValue string
		setup     func(t *testing.T) (path string, want []byte)
		wantError string
	}{
		{
			name:      "blank value means no override",
			flagValue: "",
		},
		{
			name: "valid single CA cert file",
			setup: func(t *testing.T) (string, []byte) {
				return writeTestFile(t, t.TempDir(), "ca.pem", caPEM), caPEM
			},
		},
		{
			name: "valid multi-cert bundle",
			setup: func(t *testing.T) (string, []byte) {
				bundle := concatPEMs(caPEM, generateTestCAPEM(t, "member-cluster-ca-2"))
				return writeTestFile(t, t.TempDir(), "ca-bundle.pem", bundle), bundle
			},
		},
		{
			name: "bundle containing a private key is rejected",
			setup: func(t *testing.T) (string, []byte) {
				bundle := concatPEMs(caPEM, generateTestPrivateKeyPEM(t))
				return writeTestFile(t, t.TempDir(), "tls-bundle.pem", bundle), nil
			},
			wantError: "found a private key",
		},
		{
			name: "non-PEM garbage is rejected",
			setup: func(t *testing.T) (string, []byte) {
				return writeTestFile(t, t.TempDir(), "garbage.pem", []byte("not a pem bundle")), nil
			},
			wantError: "no PEM encoded certificate found",
		},
		{
			name:      "missing file is rejected",
			flagValue: filepath.Join(t.TempDir(), "does-not-exist.pem"),
			wantError: "failed reading CA file",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			path := tc.flagValue
			var want []byte
			if tc.setup != nil {
				path, want = tc.setup(t)
			}

			got, err := loadMemberClusterApiServerCA(path)
			if tc.wantError != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantError)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, want, got)
		})
	}
}

// generateTestCAPEM returns a self signed, PEM encoded CA certificate. It is generated rather than
// hardcoded so the fixture is always accepted by x509.CertPool.AppendCertsFromPEM, which is what
// validateCAPEM relies on.
func generateTestCAPEM(t *testing.T, commonName string) []byte {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), cryptorand.Reader)
	require.NoError(t, err)

	template := x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: commonName},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour * 24),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
	}

	der, err := x509.CreateCertificate(cryptorand.Reader, &template, &template, &key.PublicKey, key)
	require.NoError(t, err)

	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

// generateTestPrivateKeyPEM returns a PEM encoded EC private key, standing in for the server key a
// TLS terminator keeps alongside its certificate in a single bundle file.
func generateTestPrivateKeyPEM(t *testing.T) []byte {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), cryptorand.Reader)
	require.NoError(t, err)

	der, err := x509.MarshalECPrivateKey(key)
	require.NoError(t, err)

	return pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der})
}

// concatPEMs joins PEM blocks into the single bundle file a user would pass on the command line.
func concatPEMs(pems ...[]byte) []byte {
	var bundle []byte
	for _, p := range pems {
		bundle = append(bundle, p...)
	}
	return bundle
}

func writeTestFile(t *testing.T, dir, name string, contents []byte) string {
	t.Helper()

	path := filepath.Join(dir, name)
	require.NoError(t, os.WriteFile(path, contents, 0o600))
	return path
}
