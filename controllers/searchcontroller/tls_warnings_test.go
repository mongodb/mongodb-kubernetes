package searchcontroller

import (
	"context"
	"crypto/x509"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	"k8s.io/apimachinery/pkg/util/uuid"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	mdbv1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/mdb"
	searchv1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/search"
	"github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/status"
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
	leaf := ca.Issue(t, certtest.WithDNSNames(internalRSMongotHost), validAtTLSNow())
	helper := internalRSHelper(tlsSecret("mdb-search-search-cert", certtest.SecretData(leaf)), caConfigMap("my-ca", "ca-pem", ca))

	res := computeWarnings(t, helper)

	assert.Empty(t, res.Warnings)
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

func TestComputeTLSWarnings_PerClusterCopies(t *testing.T) {
	ca := newTLSNowCA(t)
	leaf := ca.Issue(t, certtest.WithValidity(time.Date(2025, 11, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)))
	member := func() kubernetesClient.Client {
		return newTestFakeClient(tlsSecret("mdb-search-search-cert", certtest.SecretData(leaf)), caConfigMap("ext-ca", "ca.crt", ca))
	}
	helper := newMCReplicaSetHelper(map[string]kubernetesClient.Client{"cluster-a": member(), "cluster-b": member()}, newTestFakeClient())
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
	helper := internalRSHelper(
		tlsSecret("mdb-search-search-cert", certtest.SecretData(leaf)),
		tlsSecret("mongot-pw", map[string][]byte{KeyFilePasswordSecretKey: []byte("s3cret")}),
		caConfigMap("my-ca", "ca-pem", ca),
	)
	helper.mdbSearch.Spec.Security.TLS.KeyFilePasswordSecret = corev1.LocalObjectReference{Name: "mongot-pw"}

	res := computeWarnings(t, helper)

	assert.Empty(t, res.Warnings)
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
