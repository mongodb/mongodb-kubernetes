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
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	"k8s.io/apimachinery/pkg/util/uuid"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	mdbv1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/mdb"
	searchv1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/search"
	"github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/status"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/mock"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/workflow"
	"github.com/mongodb/mongodb-kubernetes/pkg/test/certtest"
)

var (
	tlsNow        = time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC)
	validAtTLSNow = certtest.WithValidity(tlsNow.Add(-24*time.Hour), tlsNow.Add(365*24*time.Hour))
	expiredLeaf   = certtest.WithValidity(time.Date(2025, 11, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC))
)

const (
	internalRSMongotHost     = "mdb-search-search-0-0.mdb-search-search-0-svc.ns.svc.cluster.local"
	mongotPrefix             = "TLS: mongot server certificate in Secret ns/mdb-search-search-cert (cluster 0): "
	expiredMongotCertWarning = mongotPrefix + "certificate expired at 2026-11-01T00:00:00Z. Renew the certificate."
	otherCAWarning           = mongotPrefix + "certificate is not signed by any CA in the trusted CA bundle (issuer: CN=other-ca). Issue the certificate from the CA in the source CA bundle, or add its CA to that bundle."
)

func tlsSecret(name string, data map[string][]byte) *corev1.Secret {
	return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ns", UID: uuid.NewUUID()}, Data: data}
}

func caConfigMap(name, key string, bundle []byte) *corev1.ConfigMap {
	return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ns"}, Data: map[string]string{key: string(bundle)}}
}

func computeWarnings(t *testing.T, helper *MongoDBSearchReconcileHelper) (tlsCheckResult, *observer.ObservedLogs) {
	t.Helper()
	plan, err := helper.buildReconcilePlan(zap.S())
	require.NoError(t, err)
	core, logs := observer.New(zap.DebugLevel)
	return helper.computeTLSWarnings(context.Background(), zap.New(core).Sugar(), plan, tlsNow), logs
}

func TestComputeTLSWarnings(t *testing.T) {
	ca := certtest.NewCA(t, validAtTLSNow)
	other := certtest.NewCA(t, validAtTLSNow, certtest.WithCommonName("other-ca"))
	good := ca.Issue(t, certtest.WithDNSNames(internalRSMongotHost), validAtTLSNow)
	inter := ca.NewIntermediate(t, certtest.WithValidity(tlsNow.Add(-24*time.Hour), tlsNow.Add(72*time.Hour)))
	viaInter := inter.Issue(t, certtest.WithDNSNames(internalRSMongotHost), validAtTLSNow)
	viaInter.CertPEM = append(viaInter.CertPEM, inter.CertPEM...)
	unparseableInter := *viaInter
	unparseableInter.CertPEM = append(slices.Clone(viaInter.CertPEM[:len(viaInter.CertPEM)-len(inter.CertPEM)]),
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte("not parseable by Go")})...)
	legacy := ca.IssueRSA(t, certtest.WithDNSNames(internalRSMongotHost), validAtTLSNow)
	legacy.KeyPEM = certtest.EncryptKeyLegacy(t, legacy.KeyPEM, "s3cret")
	expiredCA := certtest.NewCA(t, certtest.WithValidity(tlsNow.Add(-365*24*time.Hour), tlsNow.Add(-24*time.Hour)))

	sourceCA := caConfigMap("my-ca", "ca-pem", ca.CertPEM)
	mongotSecret := func(l *certtest.Cert) client.Object {
		return tlsSecret("mdb-search-search-cert", certtest.SecretData(l))
	}
	password := func(key, value string) client.Object {
		return tlsSecret("mongot-pw", map[string][]byte{key: []byte(value)})
	}
	internalRS := func(objs ...client.Object) *MongoDBSearchReconcileHelper {
		return newTLSHelper(newTestMongoDBSearch("mdb-search", "ns", withSearchTLS), NewEnterpriseResourceSearchSource(tlsEnterpriseMDB(mdbv1.ReplicaSet)), objs...)
	}
	community := func(objs ...client.Object) *MongoDBSearchReconcileHelper {
		return newTLSHelper(newTestMongoDBSearch("mdb-search", "ns", withSearchTLS), NewCommunityResourceSearchSource(tlsCommunityMDBC(true)), objs...)
	}
	managedLB := func(s *searchv1.MongoDBSearch) {
		s.Spec.Clusters[0].LoadBalancer = &searchv1.LoadBalancerConfig{Managed: &searchv1.ManagedLBConfig{}}
	}
	internalManagedLB := func(objs ...client.Object) *MongoDBSearchReconcileHelper {
		return newTLSHelper(newTestMongoDBSearch("mdb-search", "ns", withSearchTLS, managedLB), NewEnterpriseResourceSearchSource(tlsEnterpriseMDB(mdbv1.ReplicaSet)), objs...)
	}
	externalManagedLBWithoutTLS := func(objs ...client.Object) *MongoDBSearchReconcileHelper {
		spec := &searchv1.ExternalMongoDBSource{HostAndPorts: []string{"a.example:27017"}}
		return newTLSHelper(newTestMongoDBSearch("mdb-search", "ns", withSearchTLS, withExternalSource(spec), managedLB), NewExternalSearchSource("ns", spec), objs...)
	}
	envoyServer := ca.Issue(t, certtest.WithDNSNames("mdb-search-search-0-proxy-svc.ns.svc.cluster.local"), validAtTLSNow)
	envoyClient := tlsSecret("mdb-search-search-lb-0-client-cert", certtest.SecretData(ca.Issue(t, validAtTLSNow)))
	const envoyServerPrefix = "TLS: Envoy server certificate in Secret ns/mdb-search-search-lb-0-cert (cluster 0): "
	yearAfter := tlsNow.Add(365 * 24 * time.Hour)

	tests := []struct {
		name     string
		helper   func(...client.Object) *MongoDBSearchReconcileHelper
		objs     []client.Object
		password bool
		want     []status.Warning
		earliest time.Time
		logged   string
	}{
		{name: "issued by the source CA", objs: []client.Object{mongotSecret(good), sourceCA}, earliest: yearAfter},
		{name: "expired", objs: []client.Object{mongotSecret(ca.Issue(t, certtest.WithDNSNames(internalRSMongotHost), expiredLeaf)), sourceCA}, want: []status.Warning{expiredMongotCertWarning}, earliest: yearAfter},
		{name: "intermediate expires first", objs: []client.Object{mongotSecret(viaInter), sourceCA}, earliest: tlsNow.Add(72 * time.Hour)},
		{name: "unparseable intermediate skips the chain check", objs: []client.Object{mongotSecret(&unparseableInter), sourceCA}, logged: mongotPrefix + "certificate could not be parsed"},
		{name: "expired and issued by another CA", objs: []client.Object{mongotSecret(other.Issue(t, certtest.WithDNSNames(internalRSMongotHost), expiredLeaf)), sourceCA}, want: []status.Warning{expiredMongotCertWarning, otherCAWarning}},
		{name: "unparseable private key", objs: []client.Object{tlsSecret("mdb-search-search-cert", map[string][]byte{"tls.crt": good.CertPEM, "tls.key": pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: []byte("x")})}), sourceCA}, want: []status.Warning{
			mongotPrefix + "private key could not be parsed: x509: failed to parse EC private key: asn1: syntax error: truncated tag or length. Use an RSA, ECDSA or Ed25519 private key in PEM format.",
		}},
		{name: "issued by another CA", objs: []client.Object{mongotSecret(other.Issue(t, certtest.WithDNSNames(internalRSMongotHost), validAtTLSNow)), sourceCA}, want: []status.Warning{otherCAWarning}},
		{name: "every certain problem of one certificate", objs: []client.Object{mongotSecret(other.Issue(t, certtest.WithDNSNames("wrong.example.com"), certtest.WithExtKeyUsage(x509.ExtKeyUsageClientAuth), validAtTLSNow)), sourceCA}, want: []status.Warning{
			mongotPrefix + "certificate extended key usage (clientAuth) does not include serverAuth. Reissue the certificate with the required extended key usage.",
			otherCAWarning,
			mongotPrefix + `missing name "` + internalRSMongotHost + `" (certificate has: wrong.example.com). Add this name to the certificate's subject alternative names.`,
		}},
		{name: "unusable source CA skips the chain check", objs: []client.Object{mongotSecret(other.Issue(t, certtest.WithDNSNames(internalRSMongotHost), validAtTLSNow)), caConfigMap("my-ca", "ca-pem", expiredCA.CertPEM)}, want: []status.Warning{"TLS: source CA in ConfigMap ns/my-ca (cluster 0): contains no certificate that is both a CA and currently valid. Provide a PEM bundle containing the CA certificate."}},
		{name: "source CA in a Secret", helper: community, objs: []client.Object{mongotSecret(good), tlsSecret("ca-secret", map[string][]byte{"ca.crt": ca.CertPEM})}},
		{name: "source CA Secret without the CA key", helper: community, objs: []client.Object{mongotSecret(good), tlsSecret("ca-secret", map[string][]byte{"ca.pem": ca.CertPEM})}, want: []status.Warning{`TLS: source CA in Secret ns/ca-secret (cluster 0): has no key "ca.crt". Provide a PEM bundle containing the CA certificate.`}},
		{name: "legacy encrypted key with the wrong password", objs: []client.Object{mongotSecret(legacy), sourceCA, password(KeyFilePasswordSecretKey, "nope")}, password: true, want: []status.Warning{mongotPrefix + "private key could not be decrypted with the configured key password. Check the key password Secret."}},
		{name: "missing password Secret", objs: []client.Object{mongotSecret(legacy), sourceCA}, password: true},
		{name: "Envoy certificates", helper: internalManagedLB, objs: []client.Object{mongotSecret(good), sourceCA, tlsSecret("mdb-search-search-lb-0-cert", certtest.SecretData(envoyServer)), envoyClient}},
		{name: "Envoy server Secret not found", helper: internalManagedLB, objs: []client.Object{mongotSecret(good), sourceCA, envoyClient}, want: []status.Warning{envoyServerPrefix + `was not found. Create the Secret with "tls.crt" and "tls.key".`}},
		{name: "Envoy server Secret with only tls.pem", helper: internalManagedLB, objs: []client.Object{mongotSecret(good), sourceCA, envoyClient, tlsSecret("mdb-search-search-lb-0-cert", map[string][]byte{"tls.pem": append(slices.Clone(envoyServer.CertPEM), envoyServer.KeyPEM...)})}, want: []status.Warning{
			envoyServerPrefix + `is missing "tls.crt" or "tls.key". Create the Secret with "tls.crt" and "tls.key".`,
		}},
		{name: "managed LB without source TLS", helper: externalManagedLBWithoutTLS, objs: []client.Object{mongotSecret(good)}, want: []status.Warning{c10ManagedLBWarning}},
		{name: "password Secret without the password key", objs: []client.Object{mongotSecret(legacy), sourceCA, password("other", "s3cret")}, password: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			newHelper := internalRS
			if tc.helper != nil {
				newHelper = tc.helper
			}
			helper := newHelper(tc.objs...)
			if tc.password {
				helper.mdbSearch.Spec.Security.TLS.KeyFilePasswordSecret = corev1.LocalObjectReference{Name: "mongot-pw"}
			}

			res, logs := computeWarnings(t, helper)

			assert.Equal(t, tc.want, res.Warnings)
			if !tc.earliest.IsZero() {
				assert.True(t, tc.earliest.Equal(res.EarliestNotAfter), "got %s, want %s", res.EarliestNotAfter, tc.earliest)
			}
			if tc.logged != "" {
				found := slices.ContainsFunc(logs.FilterMessage(tlsFindingLogMessage).All(), func(e observer.LoggedEntry) bool {
					return e.Level == zapcore.DebugLevel && strings.HasPrefix(e.ContextMap()["finding"].(string), tc.logged)
				})
				assert.True(t, found, "no debug finding starting with %q in %v", tc.logged, logs.All())
			}
		})
	}
}

func TestComputeTLSWarnings_Cap(t *testing.T) {
	ca := certtest.NewCA(t, validAtTLSNow)
	key := ca.Issue(t, validAtTLSNow).KeyPEM
	mdb := tlsEnterpriseMDB(mdbv1.ShardedCluster)
	mdb.Spec.ShardCount = 25
	search := newTestMongoDBSearch("mdb-search", "ns", withSearchTLS)
	objs := []client.Object{caConfigMap("my-ca", "ca-pem", ca.CertPEM)}
	for i := range 25 {
		objs = append(objs, tlsSecret(fmt.Sprintf("mdb-search-search-0-mdb-%d-cert", i), map[string][]byte{"tls.crt": nil, "tls.key": key}))
	}

	res, logs := computeWarnings(t, newTLSHelper(search, NewShardedInternalSearchSource(mdb, search), objs...))

	require.Len(t, res.Warnings, 21)
	assert.Equal(t, status.Warning("TLS: 5 more TLS problems; see the operator log."), res.Warnings[20])
	assert.True(t, slices.IsSorted(res.Warnings[:20]))
	for _, w := range res.Warnings[:20] {
		assert.True(t, strings.HasSuffix(string(w), `: no PEM CERTIFICATE block found. Create the Secret with "tls.crt" and "tls.key".`), w)
	}
	assert.Equal(t, 5, logs.FilterMessage(tlsFindingLogMessage).FilterLevelExact(zapcore.InfoLevel).Len())
}

func TestReconcileTLSWarnings(t *testing.T) {
	ca := certtest.NewCA(t, validAtTLSNow)
	search := newTestMongoDBSearch("mdb-search", "ns", withSearchTLS, withExternalSource(externalRSSourceSpec()))
	central := newTestFakeClient(search, tlsSecret("mdb-search-search-cert", certtest.SecretData(ca.Issue(t, expiredLeaf))), caConfigMap("ext-ca", "ca.crt", ca.CertPEM))
	reconcile := func() (workflow.Status, *searchv1.MongoDBSearch) {
		search := &searchv1.MongoDBSearch{}
		require.NoError(t, central.Get(t.Context(), nsName("mdb-search"), search))
		helper := NewMongoDBSearchReconcileHelper(central, search, NewExternalSearchSource("ns", search.Spec.Source.ExternalMongoDBSource), newTestOperatorSearchConfig(), nil, "", nil)
		helper.now = func() time.Time { return tlsNow }
		st := helper.Reconcile(t.Context(), zap.S())
		got := &searchv1.MongoDBSearch{}
		require.NoError(t, central.Get(t.Context(), nsName("mdb-search"), got))
		return st, got
	}

	reconcile()
	require.NoError(t, mock.MarkAllStatefulSetsAsReady(t.Context(), "ns", central))
	_, expired := reconcile()
	assert.Equal(t, []status.Warning{expiredMongotCertWarning}, expired.Status.Warnings)
	assert.Equal(t, status.PhaseRunning, expired.Status.Phase)
	_, again := reconcile()
	assert.Equal(t, expired.Status, again.Status)

	secret, err := central.GetSecret(t.Context(), nsName("mdb-search-search-cert"))
	require.NoError(t, err)
	secret.Data = certtest.SecretData(ca.Issue(t, certtest.WithValidity(tlsNow.Add(-time.Hour), tlsNow.Add(2*time.Hour))))
	require.NoError(t, central.Update(t.Context(), &secret))
	st, fixed := reconcile()
	require.True(t, st.IsOK())
	result, err := st.ReconcileResult()
	require.NoError(t, err)
	assert.Equal(t, 2*time.Hour+60*time.Second, result.RequeueAfter)
	assert.Empty(t, fixed.Status.Warnings)
	assert.Equal(t, status.PhaseRunning, fixed.Status.Phase)

	seeded := []status.Warning{"TLS: an earlier warning."}
	fixed.Spec.Clusters = nil
	require.NoError(t, central.Update(t.Context(), fixed))
	fixed.Status.Warnings = seeded
	require.NoError(t, central.Status().Update(t.Context(), fixed))
	st, got := reconcile()
	require.Equal(t, status.PhaseFailed, st.Phase())
	assert.Equal(t, seeded, got.Status.Warnings)
}

func TestOKRequeueSeconds(t *testing.T) {
	for untilExpiry, want := range map[time.Duration]int{0: 86400, 48 * time.Hour: 86400, 2 * time.Hour: 7260, time.Second: 61, -time.Hour: 60} {
		res := &tlsCheckResult{}
		if untilExpiry != 0 {
			res.EarliestNotAfter = tlsNow.Add(untilExpiry)
		}
		helper := &MongoDBSearchReconcileHelper{now: func() time.Time { return tlsNow }, tlsResult: res}
		assert.Equal(t, want, helper.okRequeueSeconds(), "expiry in %s", untilExpiry)
	}
}
