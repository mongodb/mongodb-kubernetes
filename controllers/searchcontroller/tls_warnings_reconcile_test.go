package searchcontroller

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	searchv1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/search"
	"github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/status"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/mock"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/workflow"
	kubernetesClient "github.com/mongodb/mongodb-kubernetes/pkg/kube/client"
	"github.com/mongodb/mongodb-kubernetes/pkg/test/certtest"
)

const expiredMongotCertWarning = "TLS: mongot server certificate in Secret ns/mdb-search-search-cert (cluster 0): certificate expired at 2026-11-01T00:00:00Z. Renew the certificate."

type tlsReconcileFixture struct {
	central kubernetesClient.Client
	search  *searchv1.MongoDBSearch
	ca      *certtest.CA
}

func newTLSReconcileFixture(t *testing.T, leafOpts ...certtest.CertOption) *tlsReconcileFixture {
	t.Helper()
	spec := externalRSSourceSpec()
	search := newTestMongoDBSearch("mdb-search", "ns", withSearchTLS, func(s *searchv1.MongoDBSearch) {
		s.Spec.Source = &searchv1.MongoDBSource{ExternalMongoDBSource: spec}
	})
	ca := newTLSNowCA(t)
	leaf := ca.Issue(t, append([]certtest.CertOption{certtest.WithDNSNames(internalRSMongotHost)}, leafOpts...)...)
	central := newTestFakeClient(search, tlsSecret("mdb-search-search-cert", certtest.SecretData(leaf)), caConfigMap("ext-ca", "ca.crt", ca))
	return &tlsReconcileFixture{central: central, search: search, ca: ca}
}

func expiredLeaf() certtest.CertOption {
	return certtest.WithValidity(time.Date(2025, 11, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC))
}

// reconcile runs one full reconcile against the persisted CR and returns it read back after the status write.
func (fx *tlsReconcileFixture) reconcile(t *testing.T) (workflow.Status, *searchv1.MongoDBSearch) {
	t.Helper()
	current := &searchv1.MongoDBSearch{}
	require.NoError(t, fx.central.Get(t.Context(), fx.search.NamespacedName(), current))
	spec := current.Spec.Source.ExternalMongoDBSource
	helper := NewMongoDBSearchReconcileHelper(fx.central, current, NewExternalSearchSource("ns", spec), newTestOperatorSearchConfig(), nil, "", nil)
	helper.now = func() time.Time { return tlsNow }
	st := helper.Reconcile(t.Context(), zap.S())
	got := &searchv1.MongoDBSearch{}
	require.NoError(t, fx.central.Get(t.Context(), fx.search.NamespacedName(), got))
	return st, got
}

// reconcileToSteadyState reconciles, marks the StatefulSets ready and reconciles again.
func (fx *tlsReconcileFixture) reconcileToSteadyState(t *testing.T) (workflow.Status, *searchv1.MongoDBSearch) {
	t.Helper()
	fx.reconcile(t)
	require.NoError(t, mock.MarkAllStatefulSetsAsReady(t.Context(), "ns", fx.central))
	return fx.reconcile(t)
}

func TestReconcileTLSWarnings_WrittenToStatus(t *testing.T) {
	_, valid := newTLSReconcileFixture(t, validAtTLSNow()).reconcileToSteadyState(t)
	_, expired := newTLSReconcileFixture(t, expiredLeaf()).reconcileToSteadyState(t)

	assert.Equal(t, []status.Warning{expiredMongotCertWarning}, expired.Status.Warnings)
	assert.Empty(t, valid.Status.Warnings)
	assert.Equal(t, status.PhaseRunning, valid.Status.Phase)
	assert.Equal(t, valid.Status.Phase, expired.Status.Phase)
}

func TestReconcileTLSWarnings_ClearAfterFix(t *testing.T) {
	fx := newTLSReconcileFixture(t, expiredLeaf())
	_, got := fx.reconcileToSteadyState(t)
	require.Equal(t, []status.Warning{expiredMongotCertWarning}, got.Status.Warnings)

	secret, err := fx.central.GetSecret(t.Context(), nsName("mdb-search-search-cert"))
	require.NoError(t, err)
	secret.Data = certtest.SecretData(fx.ca.Issue(t, certtest.WithDNSNames(internalRSMongotHost), validAtTLSNow()))
	require.NoError(t, fx.central.Update(t.Context(), &secret))

	_, got = fx.reconcile(t)

	assert.Empty(t, got.Status.Warnings)
}

func TestReconcileTLSWarnings_SecondReconcileIdenticalStatus(t *testing.T) {
	fx := newTLSReconcileFixture(t, expiredLeaf())
	_, first := fx.reconcileToSteadyState(t)
	_, second := fx.reconcile(t)

	firstJSON, err := json.Marshal(first.Status)
	require.NoError(t, err)
	secondJSON, err := json.Marshal(second.Status)
	require.NoError(t, err)
	assert.Equal(t, string(firstJSON), string(secondJSON))
	assert.NotEmpty(t, second.Status.Warnings)
}

func TestReconcileTLSWarnings_EarlyExitKeepsPriorWarnings(t *testing.T) {
	fx := newTLSReconcileFixture(t, expiredLeaf())
	seeded := []status.Warning{"TLS: an earlier warning."}
	current := &searchv1.MongoDBSearch{}
	require.NoError(t, fx.central.Get(t.Context(), fx.search.NamespacedName(), current))
	current.Spec.Clusters = nil
	require.NoError(t, fx.central.Update(t.Context(), current))
	current.Status.Warnings = seeded
	require.NoError(t, fx.central.Status().Update(t.Context(), current))

	st, got := fx.reconcile(t)

	require.Equal(t, status.PhaseFailed, st.Phase())
	assert.Equal(t, seeded, got.Status.Warnings)
}

func TestReconcileTLSWarnings_RequeueBeforeExpiry(t *testing.T) {
	st, _ := newTLSReconcileFixture(t, certtest.WithValidity(tlsNow.Add(-time.Hour), tlsNow.Add(2*time.Hour))).reconcileToSteadyState(t)

	require.True(t, st.IsOK())
	res, err := st.ReconcileResult()
	require.NoError(t, err)
	assert.Equal(t, 2*time.Hour+60*time.Second, res.RequeueAfter)
}

func TestOKRequeueSeconds(t *testing.T) {
	tests := []struct {
		name             string
		earliestNotAfter time.Time
		want             int
	}{
		{name: "no certificates", want: 86400},
		{name: "expiry beyond a day", earliestNotAfter: tlsNow.Add(48 * time.Hour), want: 86400},
		{name: "expiry within a day", earliestNotAfter: tlsNow.Add(2 * time.Hour), want: 7260},
		{name: "expiry within a minute", earliestNotAfter: tlsNow.Add(time.Second), want: 61},
		{name: "expiry already passed", earliestNotAfter: tlsNow.Add(-time.Hour), want: 60},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			helper := &MongoDBSearchReconcileHelper{now: func() time.Time { return tlsNow }, tlsResult: &tlsCheckResult{EarliestNotAfter: tc.earliestNotAfter}}
			assert.Equal(t, tc.want, helper.okRequeueSeconds())
		})
	}
}
