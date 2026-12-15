package searchcontroller

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/uuid"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	mdbv1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/mdb"
	searchv1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/search"
	"github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/status"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/watch"
	kubernetesClient "github.com/mongodb/mongodb-kubernetes/pkg/kube/client"
	"github.com/mongodb/mongodb-kubernetes/pkg/test/certtest"
)

var tlsNow = time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC)

const internalRSMongotHost = "mdb-search-search-0-0.mdb-search-search-0-svc.ns.svc.cluster.local"

func validAtTLSNow() certtest.CertOption {
	return certtest.WithValidity(tlsNow.Add(-24*time.Hour), tlsNow.Add(365*24*time.Hour))
}

func newTLSNowCA(t *testing.T, opts ...certtest.CertOption) *certtest.CA {
	return certtest.NewCA(t, append([]certtest.CertOption{validAtTLSNow()}, opts...)...)
}

func tlsSecret(name string, data map[string][]byte) *corev1.Secret {
	return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ns", UID: uuid.NewUUID()}, Data: data}
}

func caConfigMap(name, key string, ca ...*certtest.CA) *corev1.ConfigMap {
	var bundle []byte
	for _, c := range ca {
		bundle = append(bundle, c.CertPEM...)
	}
	return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ns"}, Data: map[string]string{key: string(bundle)}}
}

func internalRSHelper(objs ...client.Object) *MongoDBSearchReconcileHelper {
	search := newTestMongoDBSearch("mdb-search", "ns", withSearchTLS)
	return NewMongoDBSearchReconcileHelper(newTestFakeClient(objs...), search, NewEnterpriseResourceSearchSource(tlsEnterpriseMDB(mdbv1.ReplicaSet)), newTestOperatorSearchConfig(), nil, "", nil)
}

func externalRSHelper(objs ...client.Object) *MongoDBSearchReconcileHelper {
	spec := externalRSSourceSpec()
	search := newTestMongoDBSearch("mdb-search", "ns", withSearchTLS, func(s *searchv1.MongoDBSearch) {
		s.Spec.Source = &searchv1.MongoDBSource{ExternalMongoDBSource: spec}
	})
	return NewMongoDBSearchReconcileHelper(newTestFakeClient(objs...), search, NewExternalSearchSource("ns", spec), newTestOperatorSearchConfig(), nil, "", nil)
}

func computeWarningsWith(t *testing.T, helper *MongoDBSearchReconcileHelper, log *zap.SugaredLogger) tlsCheckResult {
	t.Helper()
	plan, err := helper.buildReconcilePlan(zap.S())
	require.NoError(t, err)
	return helper.computeTLSWarnings(context.Background(), log, plan, tlsNow)
}

func computeWarnings(t *testing.T, helper *MongoDBSearchReconcileHelper) tlsCheckResult {
	t.Helper()
	return computeWarningsWith(t, helper, zap.S())
}

func TestComputeTLSWarnings_ExpiredMongotCert(t *testing.T) {
	ca := newTLSNowCA(t)
	leaf := ca.Issue(t, certtest.WithDNSNames(internalRSMongotHost),
		certtest.WithValidity(time.Date(2025, 11, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)))
	helper := internalRSHelper(tlsSecret("mdb-search-search-cert", certtest.SecretData(leaf)), caConfigMap("my-ca", "ca-pem", ca))

	res := computeWarnings(t, helper)

	assert.Equal(t, []status.Warning{
		"TLS: mongot server certificate in Secret ns/mdb-search-search-cert (cluster 0): certificate expired at 2026-11-01T00:00:00Z. Renew the certificate.",
	}, res.Warnings)
}

func TestComputeTLSWarnings_GoodCertsNoWarnings(t *testing.T) {
	ca := newTLSNowCA(t)
	selfSigned := certtest.SelfSigned(t, certtest.WithDNSNames(internalRSMongotHost), validAtTLSNow())
	tests := []struct {
		name     string
		leaf     certtest.Leaf
		sourceCA *certtest.CA
	}{
		{"issued by the source CA", ca.Issue(t, certtest.WithDNSNames(internalRSMongotHost), validAtTLSNow()), ca},
		{"self-signed non-CA certificate as its own CA", selfSigned, &certtest.CA{CertPEM: selfSigned.CertPEM}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			helper := internalRSHelper(tlsSecret("mdb-search-search-cert", certtest.SecretData(tc.leaf)), caConfigMap("my-ca", "ca-pem", tc.sourceCA))

			res := computeWarnings(t, helper)

			assert.Empty(t, res.Warnings)
		})
	}
}

func TestComputeTLSWarnings_WrongCAInternalWarnsExternalLogs(t *testing.T) {
	ca := newTLSNowCA(t)
	other := newTLSNowCA(t, certtest.WithCommonName("other-ca"))
	leaf := other.Issue(t, certtest.WithDNSNames(internalRSMongotHost), validAtTLSNow())
	const unknownAuthority = "TLS: mongot server certificate in Secret ns/mdb-search-search-cert (cluster 0): certificate is not signed by any CA in the trusted CA bundle (issuer: CN=other-ca). Issue the certificate from the CA in the source CA bundle, or add its CA to that bundle."

	t.Run("internal", func(t *testing.T) {
		helper := internalRSHelper(tlsSecret("mdb-search-search-cert", certtest.SecretData(leaf)), caConfigMap("my-ca", "ca-pem", ca))

		res := computeWarnings(t, helper)

		assert.Equal(t, []status.Warning{unknownAuthority}, res.Warnings)
	})

	t.Run("external no LB", func(t *testing.T) {
		helper := externalRSHelper(tlsSecret("mdb-search-search-cert", certtest.SecretData(leaf)), caConfigMap("ext-ca", "ca.crt", ca))
		core, logs := observer.New(zap.InfoLevel)

		res := computeWarningsWith(t, helper, zap.New(core).Sugar())

		assert.Empty(t, res.Warnings)
		assert.Equal(t, 1, logs.FilterMessage("TLS check finding not reported in status").FilterField(zap.String("finding", unknownAuthority)).Len())
	})
}

func TestComputeTLSWarnings_UnparseableIntermediateChainIsLogOnly(t *testing.T) {
	ca := newTLSNowCA(t)
	inter := ca.NewIntermediate(t, certtest.WithCommonName("test-intermediate"), validAtTLSNow())
	leaf := inter.Issue(t, certtest.WithDNSNames(internalRSMongotHost), validAtTLSNow())
	leaf.CertPEM = append(leaf.CertPEM, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte("not parseable by Go")})...)
	helper := internalRSHelper(tlsSecret("mdb-search-search-cert", certtest.SecretData(leaf)), caConfigMap("my-ca", "ca-pem", ca))
	core, logs := observer.New(zap.InfoLevel)

	res := computeWarningsWith(t, helper, zap.New(core).Sugar())

	assert.Empty(t, res.Warnings)
	unknownAuthority := "TLS: mongot server certificate in Secret ns/mdb-search-search-cert (cluster 0): certificate is not signed by any CA in the trusted CA bundle (issuer: CN=test-intermediate). Issue the certificate from the CA in the source CA bundle, or add its CA to that bundle."
	assert.Equal(t, 1, logs.FilterMessage(tlsFindingLogMessage).FilterField(zap.String("finding", unknownAuthority)).Len())
}

func TestComputeTLSWarnings_PerClusterCopies(t *testing.T) {
	ca := newTLSNowCA(t)
	leaf := ca.Issue(t, certtest.WithValidity(time.Date(2025, 11, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)))
	member := func(index int) kubernetesClient.Client {
		envoyServer := ca.Issue(t, certtest.WithDNSNames(fmt.Sprintf("mdb-search-search-%d-proxy-svc.ns.svc.cluster.local", index)), validAtTLSNow())
		return newTestFakeClient(
			tlsSecret("mdb-search-search-cert", certtest.SecretData(leaf)),
			tlsSecret(fmt.Sprintf("mdb-search-search-lb-%d-cert", index), certtest.SecretData(envoyServer)),
			tlsSecret(fmt.Sprintf("mdb-search-search-lb-%d-client-cert", index), certtest.SecretData(ca.Issue(t, validAtTLSNow()))),
			caConfigMap("ext-ca", "ca.crt", ca),
		)
	}
	helper := newMCReplicaSetHelper(map[string]kubernetesClient.Client{"cluster-a": member(0), "cluster-b": member(1)}, newTestFakeClient())
	withSearchTLS(helper.mdbSearch)
	spec := externalRSSourceSpec()
	helper.mdbSearch.Spec.Source.ExternalMongoDBSource = spec
	helper.db = NewExternalSearchSource("ns", spec)

	res := computeWarnings(t, helper)

	assert.Equal(t, []status.Warning{
		"TLS: mongot server certificate in Secret ns/mdb-search-search-cert (cluster cluster-a): certificate expired at 2026-11-01T00:00:00Z. Renew the certificate.",
		"TLS: mongot server certificate in Secret ns/mdb-search-search-cert (cluster cluster-b): certificate expired at 2026-11-01T00:00:00Z. Renew the certificate.",
	}, res.Warnings)
}

func TestComputeTLSWarnings_BadCASkipsChain(t *testing.T) {
	expiredCA := certtest.NewCA(t, certtest.WithValidity(tlsNow.Add(-365*24*time.Hour), tlsNow.Add(-24*time.Hour)))
	wrongCA := newTLSNowCA(t, certtest.WithCommonName("other-ca"))
	leaf := wrongCA.Issue(t, certtest.WithDNSNames(internalRSMongotHost), validAtTLSNow())
	helper := internalRSHelper(tlsSecret("mdb-search-search-cert", certtest.SecretData(leaf)), caConfigMap("my-ca", "ca-pem", expiredCA))

	res := computeWarnings(t, helper)

	assert.Equal(t, []status.Warning{
		"TLS: source CA in ConfigMap ns/my-ca (cluster 0): contains no certificate that is both a CA and currently valid. Provide a PEM bundle containing the CA certificate.",
	}, res.Warnings)
}

func TestComputeTLSWarnings_C10ManagedLB(t *testing.T) {
	helper := newMCReplicaSetHelper(map[string]kubernetesClient.Client{"cluster-a": newTestFakeClient(), "cluster-b": newTestFakeClient()}, newTestFakeClient())
	withSearchTLS(helper.mdbSearch)

	res := computeWarnings(t, helper)

	assert.Equal(t, []status.Warning{
		`TLS: Envoy client certificate in Secret ns/mdb-search-search-lb-0-client-cert (cluster cluster-a): was not found. Create the Secret with "tls.crt" and "tls.key".`,
		`TLS: Envoy client certificate in Secret ns/mdb-search-search-lb-1-client-cert (cluster cluster-b): was not found. Create the Secret with "tls.crt" and "tls.key".`,
		`TLS: Envoy server certificate in Secret ns/mdb-search-search-lb-0-cert (cluster cluster-a): was not found. Create the Secret with "tls.crt" and "tls.key".`,
		`TLS: Envoy server certificate in Secret ns/mdb-search-search-lb-1-cert (cluster cluster-b): was not found. Create the Secret with "tls.crt" and "tls.key".`,
		"TLS: spec.security.tls is enabled but the source MongoDB does not use TLS; the managed load balancer cannot start. Enable TLS on the source or remove spec.security.tls.",
	}, res.Warnings)
}

func TestComputeTLSWarnings_Cap(t *testing.T) {
	ca := newTLSNowCA(t)
	key := ca.Issue(t, validAtTLSNow()).KeyPEM
	mdb := tlsEnterpriseMDB(mdbv1.ShardedCluster)
	mdb.Spec.ShardCount = 25
	search := newTestMongoDBSearch("mdb-search", "ns", withSearchTLS)
	objs := []client.Object{caConfigMap("my-ca", "ca-pem", ca)}
	for i := range 25 {
		objs = append(objs, tlsSecret(fmt.Sprintf("mdb-search-search-0-mdb-%d-cert", i), map[string][]byte{"tls.crt": nil, "tls.key": key}))
	}
	helper := NewMongoDBSearchReconcileHelper(newTestFakeClient(objs...), search, NewShardedInternalSearchSource(mdb, search), newTestOperatorSearchConfig(), nil, "", nil)

	res := computeWarnings(t, helper)

	require.Len(t, res.Warnings, 21)
	assert.Equal(t, status.Warning("TLS: 5 more TLS problems; see the operator log."), res.Warnings[20])
	assert.True(t, slices.IsSorted(res.Warnings[:20]))
	for _, w := range res.Warnings[:20] {
		assert.True(t, strings.HasSuffix(string(w), `: no PEM CERTIFICATE block found. Create the Secret with "tls.crt" and "tls.key".`), w)
	}
}

func TestComputeTLSWarnings_Deterministic(t *testing.T) {
	ca := newTLSNowCA(t)
	other := newTLSNowCA(t, certtest.WithCommonName("other-ca"))
	leaf := other.Issue(t, certtest.WithDNSNames("wrong.example.com"), certtest.WithExtKeyUsage(x509.ExtKeyUsageClientAuth), validAtTLSNow())
	helper := internalRSHelper(tlsSecret("mdb-search-search-cert", certtest.SecretData(leaf)), caConfigMap("my-ca", "ca-pem", ca))

	first := computeWarnings(t, helper)
	second := computeWarnings(t, helper)

	require.Len(t, first.Warnings, 3)
	require.Equal(t, first, second)
}

func TestComputeTLSWarnings_LegacyEncryptedKeyFromCI(t *testing.T) {
	ca := newTLSNowCA(t)
	leaf := ca.IssueRSA(t, certtest.WithDNSNames(internalRSMongotHost), validAtTLSNow())
	leaf.KeyPEM = certtest.EncryptKeyLegacy(t, leaf.KeyPEM, "s3cret")
	tests := []struct {
		name     string
		password string
		want     []status.Warning
	}{
		{"right password", "s3cret", nil},
		{"password with a trailing newline", "s3cret\n", nil},
		{"wrong password", "nope", []status.Warning{
			"TLS: mongot server certificate in Secret ns/mdb-search-search-cert (cluster 0): private key could not be decrypted with the configured key password. Check the key password Secret.",
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			helper := internalRSHelper(
				tlsSecret("mdb-search-search-cert", certtest.SecretData(leaf)),
				tlsSecret("mongot-pw", map[string][]byte{KeyFilePasswordSecretKey: []byte(tc.password)}),
				caConfigMap("my-ca", "ca-pem", ca),
			)
			helper.mdbSearch.Spec.Security.TLS.KeyFilePasswordSecret = corev1.LocalObjectReference{Name: "mongot-pw"}

			res := computeWarnings(t, helper)

			assert.Equal(t, tc.want, res.Warnings)
		})
	}
}

func TestComputeTLSWarnings_KeyPairCacheDropsUnreferencedSecret(t *testing.T) {
	ca := newTLSNowCA(t)
	leaf := ca.Issue(t, certtest.WithDNSNames(internalRSMongotHost), validAtTLSNow())
	helper := internalRSHelper(
		tlsSecret("mdb-search-search-cert", certtest.SecretData(leaf)),
		tlsSecret("renamed-cert", certtest.SecretData(leaf)),
		caConfigMap("my-ca", "ca-pem", ca),
	)
	helper.mdbSearch.UID = uuid.NewUUID()
	cachedSecrets := func() []string {
		keyPairCache.Lock()
		defer keyPairCache.Unlock()
		var names []string
		for key := range keyPairCache.byOwner[helper.mdbSearch.UID] {
			names = append(names, key.secret.Name)
		}
		return names
	}

	computeWarnings(t, helper)
	require.Equal(t, []string{"mdb-search-search-cert"}, cachedSecrets())

	helper.mdbSearch.Spec.Security.TLS.CertificateKeySecret.Name = "renamed-cert"
	computeWarnings(t, helper)

	assert.Equal(t, []string{"renamed-cert"}, cachedSecrets())
}

func TestComputeTLSWarnings_EarliestNotAfter(t *testing.T) {
	caNotAfter := tlsNow.Add(365 * 24 * time.Hour)
	tests := []struct {
		name          string
		leafNotBefore time.Time
		leafNotAfter  time.Time
		want          time.Time
	}{
		{"leaf expires before the CA", tlsNow.Add(-24 * time.Hour), tlsNow.Add(48 * time.Hour), tlsNow.Add(48 * time.Hour)},
		{"expired leaf is ignored", tlsNow.Add(-48 * time.Hour), tlsNow.Add(-24 * time.Hour), caNotAfter},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ca := newTLSNowCA(t)
			leaf := ca.Issue(t, certtest.WithDNSNames(internalRSMongotHost), certtest.WithValidity(tc.leafNotBefore, tc.leafNotAfter))
			helper := internalRSHelper(tlsSecret("mdb-search-search-cert", certtest.SecretData(leaf)), caConfigMap("my-ca", "ca-pem", ca))

			res := computeWarnings(t, helper)

			assert.True(t, tc.want.Equal(res.EarliestNotAfter), "got %s, want %s", res.EarliestNotAfter, tc.want)
		})
	}

	t.Run("no certificates", func(t *testing.T) {
		res := computeWarnings(t, internalRSHelper())

		assert.True(t, res.EarliestNotAfter.IsZero())
	})
}

const envoyServerCertA = "certs-mdb-search-search-lb-0-cert"

const envoyClientCertA = "certs-mdb-search-search-lb-0-client-cert"

// envoyFixture is the MC sharded fixture with source TLS on and sourceCA as the source CA on both
// clusters, client as cluster-a's Envoy client cert and server, if set, as its Envoy server cert.
func envoyFixture(t *testing.T, sourceCA *certtest.CA, client certtest.Leaf, server *certtest.Leaf) *mcShardedFixture {
	t.Helper()
	f := newMCShardedFixture(t)
	f.source.tlsConfig = &TLSSourceConfig{CAFileName: "ca.crt", ResourcesToWatch: map[watch.Type][]types.NamespacedName{watch.ConfigMap: {nsName("ext-ca")}}}
	for _, m := range f.members {
		require.NoError(t, m.Create(t.Context(), caConfigMap("ext-ca", "ca.crt", sourceCA)))
	}
	a := f.members["cluster-a"]
	require.NoError(t, a.Create(t.Context(), tlsSecret(envoyClientCertA, certtest.SecretData(client))))
	if server != nil {
		require.NoError(t, a.Create(t.Context(), tlsSecret(envoyServerCertA, certtest.SecretData(*server))))
	}
	return f
}

func warningsWithPrefix(warnings []status.Warning, prefix string) []status.Warning {
	var out []status.Warning
	for _, w := range warnings {
		if strings.HasPrefix(string(w), prefix) {
			out = append(out, w)
		}
	}
	return out
}

func TestComputeTLSWarnings_EnvoyMissingSAN(t *testing.T) {
	ca := newTLSNowCA(t)
	leaf := ca.Issue(t, certtest.WithDNSNames("wrong.example.com"), validAtTLSNow())
	f := envoyFixture(t, ca, ca.Issue(t, validAtTLSNow()), &leaf)

	res := computeWarnings(t, f.newHelper())

	var want []status.Warning
	for _, shard := range []string{"sh-0", "sh-1", "sh-2"} {
		want = append(want, status.Warning(fmt.Sprintf(`TLS: Envoy server certificate in Secret ns/%s (cluster cluster-a): missing name "%s.mdb-search-search-0-proxy-svc.ns.svc.cluster.local" (certificate has: wrong.example.com). Add this name to the certificate's subject alternative names.`, envoyServerCertA, shard)))
	}
	assert.Equal(t, want, warningsWithPrefix(res.Warnings, "TLS: Envoy server certificate in Secret ns/"+envoyServerCertA+" "))
	assert.Empty(t, warningsWithPrefix(res.Warnings, "TLS: Envoy client certificate in Secret ns/"+envoyClientCertA+" "))
}

func TestComputeTLSWarnings_EnvoyClientCertChain(t *testing.T) {
	ca := newTLSNowCA(t)
	other := newTLSNowCA(t, certtest.WithCommonName("other-ca"))
	tests := []struct {
		name   string
		issuer *certtest.CA
		want   []status.Warning
	}{
		{"issued by the source CA", ca, nil},
		{"issued by another CA", other, []status.Warning{
			"TLS: Envoy client certificate in Secret ns/" + envoyClientCertA + " (cluster cluster-a): certificate is not signed by any CA in the trusted CA bundle (issuer: CN=other-ca). Issue the certificate from the CA in the source CA bundle, or add its CA to that bundle.",
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := envoyFixture(t, ca, tc.issuer.Issue(t, validAtTLSNow()), nil)

			res := computeWarnings(t, f.newHelper())

			assert.Equal(t, tc.want, warningsWithPrefix(res.Warnings, "TLS: Envoy client certificate in Secret ns/"+envoyClientCertA+" "))
		})
	}
}

func TestComputeTLSWarnings_EnvoyCertMissing(t *testing.T) {
	ca := newTLSNowCA(t)
	f := envoyFixture(t, ca, ca.Issue(t, validAtTLSNow()), nil)

	res := computeWarnings(t, f.newHelper())

	assert.Equal(t, []status.Warning{
		`TLS: Envoy server certificate in Secret ns/certs-mdb-search-search-lb-0-cert (cluster cluster-a): was not found. Create the Secret with "tls.crt" and "tls.key".`,
	}, warningsWithPrefix(res.Warnings, "TLS: Envoy server certificate in Secret ns/"+envoyServerCertA+" "))
	assert.Equal(t, []status.Warning{
		`TLS: Envoy client certificate in Secret ns/certs-mdb-search-search-lb-1-client-cert (cluster cluster-b): was not found. Create the Secret with "tls.crt" and "tls.key".`,
	}, warningsWithPrefix(res.Warnings, "TLS: Envoy client certificate in Secret ns/certs-mdb-search-search-lb-1-client-cert "))
}

func TestComputeTLSWarnings_ExternalRouterNameMissingIsLogOnly(t *testing.T) {
	ca := newTLSNowCA(t)
	leaf := ca.Issue(t, certtest.WithDNSNames("*.mdb-search-search-0-proxy-svc.ns.svc.cluster.local"), validAtTLSNow())
	f := envoyFixture(t, ca, ca.Issue(t, validAtTLSNow()), &leaf)
	core, logs := observer.New(zap.InfoLevel)

	res := computeWarningsWith(t, f.newHelper(), zap.New(core).Sugar())

	assert.Empty(t, warningsWithPrefix(res.Warnings, "TLS: Envoy server certificate in Secret ns/"+envoyServerCertA+" "))
	routerMissing := `TLS: Envoy server certificate in Secret ns/certs-mdb-search-search-lb-0-cert (cluster cluster-a): missing name "mdb-search-search-0-proxy-svc.ns.svc.cluster.local" (certificate has: *.mdb-search-search-0-proxy-svc.ns.svc.cluster.local). Add this name to the certificate's subject alternative names.`
	assert.Equal(t, 1, logs.FilterMessage(tlsFindingLogMessage).FilterField(zap.String("finding", routerMissing)).Len())
}
