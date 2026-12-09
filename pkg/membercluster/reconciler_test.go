package membercluster

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"

	operatorv1 "github.com/mongodb/mongodb-kubernetes/api/operator/v1"
	"github.com/mongodb/mongodb-kubernetes/pkg/multicluster"
	"github.com/mongodb/mongodb-kubernetes/pkg/util"
)

func createdAt(mc *operatorv1.MemberCluster, ts time.Time) *operatorv1.MemberCluster {
	mc.CreationTimestamp = metav1.NewTime(ts)
	return mc
}

// centralClientBuilder serves the MemberCluster status subresource like a real API server,
// so the Reconciler's status patches succeed.
func centralClientBuilder() *fake.ClientBuilder {
	return fake.NewClientBuilder().WithScheme(testScheme()).WithStatusSubresource(&operatorv1.MemberCluster{})
}

func reconcileOnce(t *testing.T, r *Reconciler, name string) ctrl.Result {
	t.Helper()
	result, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: types.NamespacedName{Name: name, Namespace: testNamespace}})
	require.NoError(t, err)
	return result
}

// registeredCondition returns the Registered condition of the named MemberCluster CR.
func registeredCondition(t *testing.T, c client.Client, name string) metav1.Condition {
	t.Helper()
	mc := &operatorv1.MemberCluster{}
	require.NoError(t, c.Get(t.Context(), types.NamespacedName{Name: name, Namespace: testNamespace}, mc))
	condition := meta.FindStatusCondition(mc.Status.Conditions, operatorv1.MemberClusterConditionTypeRegistered)
	require.NotNil(t, condition)
	return *condition
}

// Transient failures are returned so controller-runtime requeues the CR, unlike expected
// outcomes (conflict, invalid credentials) which are not.
func TestReconcileTransientErrorRequeues(t *testing.T) {
	ctx := t.Context()
	central := centralClientBuilder().
		WithObjects(memberClusterCR("cluster-a", "cluster-a", "mck-credential-cluster-a")).
		WithInterceptorFuncs(interceptor.Funcs{
			List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
				return errors.New("connection refused")
			},
		}).Build()
	r := NewReconciler(ctx, central, testNamespace, testClientTimeout, multicluster.NewProvider(), newTestCluster)

	_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: "cluster-a", Namespace: testNamespace}})
	require.ErrorContains(t, err, "connection refused")
	mc := &operatorv1.MemberCluster{}
	require.NoError(t, central.Get(ctx, types.NamespacedName{Name: "cluster-a", Namespace: testNamespace}, mc))
	assert.Empty(t, mc.Status.Conditions, "a transient failure must not touch status")
}

func TestReconcileSetsRegisteredCondition(t *testing.T) {
	ctx := t.Context()
	var statusPatches int
	central := centralClientBuilder().
		WithObjects(withGeneration(memberClusterCR("cluster-a", "cluster-a", "mck-credential-cluster-a"), 3), credentialSecret("mck-credential-cluster-a", "https://a.example.com:6443")).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourcePatch: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
				statusPatches++
				return c.SubResource(subResourceName).Patch(ctx, obj, patch, opts...)
			},
		}).Build()
	r := NewReconciler(ctx, central, testNamespace, testClientTimeout, multicluster.NewProvider(), newTestCluster)

	reconcileOnce(t, r, "cluster-a")

	condition := registeredCondition(t, central, "cluster-a")
	assert.Equal(t, metav1.ConditionTrue, condition.Status)
	assert.Equal(t, operatorv1.MemberClusterConditionReasonRegistered, condition.Reason)
	assert.Equal(t, `Member cluster "cluster-a" is registered`, condition.Message)
	assert.Equal(t, int64(3), condition.ObservedGeneration)
	assert.Equal(t, 1, statusPatches)

	// An unchanged condition is not patched again.
	reconcileOnce(t, r, "cluster-a")
	assert.Equal(t, 1, statusPatches)
}

func TestReconcileCredentialSecretMissing(t *testing.T) {
	ctx := t.Context()
	central := centralClientBuilder().
		WithObjects(memberClusterCR("cluster-a", "cluster-a", "mck-credential-cluster-a")).Build()
	provider := multicluster.NewProvider()
	r := NewReconciler(ctx, central, testNamespace, testClientTimeout, provider, newTestCluster)

	result := reconcileOnce(t, r, "cluster-a")

	assert.Equal(t, ctrl.Result{}, result)
	assert.Empty(t, provider.Entries())
	condition := registeredCondition(t, central, "cluster-a")
	assert.Equal(t, metav1.ConditionFalse, condition.Status)
	assert.Equal(t, operatorv1.MemberClusterConditionReasonInvalidCredentials, condition.Reason)
	assert.Equal(t, `invalid credentials: credential secret "mck-credential-cluster-a" not found`, condition.Message)

	// Once the Secret appears, the reconcile registers the cluster.
	require.NoError(t, central.Create(ctx, credentialSecret("mck-credential-cluster-a", "https://a.example.com:6443")))
	reconcileOnce(t, r, "cluster-a")

	assert.Contains(t, provider.Entries(), "cluster-a")
	assert.Equal(t, metav1.ConditionTrue, registeredCondition(t, central, "cluster-a").Status)
}

func TestReconcileUnparsableCredentialSecretKeepsEntry(t *testing.T) {
	ctx := t.Context()
	central := centralClientBuilder().
		WithObjects(memberClusterCR("cluster-a", "cluster-a", "mck-credential-cluster-a"), credentialSecret("mck-credential-cluster-a", "https://a.example.com:6443")).Build()
	provider := multicluster.NewProvider()
	r := NewReconciler(ctx, central, testNamespace, testClientTimeout, provider, newTestCluster)

	reconcileOnce(t, r, "cluster-a")
	require.Contains(t, provider.Entries(), "cluster-a")

	secret := &corev1.Secret{}
	require.NoError(t, central.Get(ctx, types.NamespacedName{Name: "mck-credential-cluster-a", Namespace: testNamespace}, secret))
	secret.Data[util.MemberClusterCredentialSecretKubeconfigKey] = []byte("not: [valid")
	require.NoError(t, central.Update(ctx, secret))

	reconcileOnce(t, r, "cluster-a")

	assert.Contains(t, provider.Entries(), "cluster-a")
	condition := registeredCondition(t, central, "cluster-a")
	assert.Equal(t, metav1.ConditionFalse, condition.Status)
	assert.Equal(t, operatorv1.MemberClusterConditionReasonInvalidCredentials, condition.Reason)
	assert.Contains(t, condition.Message, `building REST config from credential secret "mck-credential-cluster-a"`)
}

func TestReconcileCredentialSecretDeletedKeepsEntry(t *testing.T) {
	ctx := t.Context()
	central := centralClientBuilder().
		WithObjects(memberClusterCR("cluster-a", "cluster-a", "mck-credential-cluster-a"), credentialSecret("mck-credential-cluster-a", "https://a.example.com:6443")).Build()
	provider := multicluster.NewProvider()
	r := NewReconciler(ctx, central, testNamespace, testClientTimeout, provider, newTestCluster)

	result := reconcileOnce(t, r, "cluster-a")

	assert.Equal(t, ctrl.Result{}, result)
	require.Contains(t, provider.Entries(), "cluster-a")
	assert.Equal(t, "https://a.example.com:6443", provider.Entries()["cluster-a"].Cluster.GetConfig().Host)

	// Deleting the credential Secret does not deregister the running entry: the cluster
	// may still be reachable with the credentials loaded earlier.
	secret := &corev1.Secret{}
	require.NoError(t, central.Get(ctx, types.NamespacedName{Name: "mck-credential-cluster-a", Namespace: testNamespace}, secret))
	require.NoError(t, central.Delete(ctx, secret))

	result = reconcileOnce(t, r, "cluster-a")

	assert.Equal(t, ctrl.Result{}, result)
	assert.Contains(t, provider.Entries(), "cluster-a")
}

func TestReconcileCredentialRotationRebuildsEntry(t *testing.T) {
	ctx := t.Context()
	central := centralClientBuilder().
		WithObjects(memberClusterCR("cluster-a", "cluster-a", "mck-credential-cluster-a"), credentialSecret("mck-credential-cluster-a", "https://a.example.com:6443")).Build()
	provider := multicluster.NewProvider()
	r := NewReconciler(ctx, central, testNamespace, testClientTimeout, provider, newTestCluster)

	reconcileOnce(t, r, "cluster-a")
	require.Contains(t, provider.Entries(), "cluster-a")
	first := provider.Entries()["cluster-a"].Cluster

	// Rotating the credential Secret without touching the CR bumps no generation, but
	// the changed kubeconfig hash must still rebuild the entry.
	secret := &corev1.Secret{}
	require.NoError(t, central.Get(ctx, types.NamespacedName{Name: "mck-credential-cluster-a", Namespace: testNamespace}, secret))
	secret.Data[util.MemberClusterCredentialSecretKubeconfigKey] = []byte(kubeconfig("https://a2.example.com:6443"))
	require.NoError(t, central.Update(ctx, secret))

	result := reconcileOnce(t, r, "cluster-a")

	assert.Equal(t, ctrl.Result{}, result)
	entry := provider.Entries()["cluster-a"]
	assert.NotSame(t, first, entry.Cluster)
	assert.Equal(t, "https://a2.example.com:6443", entry.Cluster.GetConfig().Host)
}

func TestReconcileDeletedCRRemovesEntry(t *testing.T) {
	ctx := t.Context()
	central := centralClientBuilder().
		WithObjects(memberClusterCR("cluster-a", "cluster-a", "mck-credential-cluster-a"), credentialSecret("mck-credential-cluster-a", "https://a.example.com:6443")).Build()
	provider := multicluster.NewProvider()
	r := NewReconciler(ctx, central, testNamespace, testClientTimeout, provider, newTestCluster)

	reconcileOnce(t, r, "cluster-a")
	require.Contains(t, provider.Entries(), "cluster-a")

	mc := &operatorv1.MemberCluster{}
	require.NoError(t, central.Get(ctx, types.NamespacedName{Name: "cluster-a", Namespace: testNamespace}, mc))
	require.NoError(t, central.Delete(ctx, mc))
	result := reconcileOnce(t, r, "cluster-a")
	assert.Equal(t, ctrl.Result{}, result)
	assert.Empty(t, provider.Entries())
}

func TestMapCredentialSecretToMemberClusters(t *testing.T) {
	central := centralClientBuilder().
		WithObjects(
			memberClusterCR("cluster-a", "cluster-a", "mck-credential-cluster-a"),
			memberClusterCR("cluster-b", "cluster-b", "mck-credential-cluster-b"),
			memberClusterCR("cluster-a2", "cluster-a2", "mck-credential-cluster-a"),
		).Build()
	r := NewReconciler(t.Context(), central, testNamespace, testClientTimeout, multicluster.NewProvider(), newTestCluster)

	requests := func(secretName, secretNamespace string) []types.NamespacedName {
		t.Helper()
		secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: secretName, Namespace: secretNamespace}}
		mapped := r.mapCredentialSecretToMemberClusters(t.Context(), secret)
		names := make([]types.NamespacedName, 0, len(mapped))
		for _, req := range mapped {
			names = append(names, req.NamespacedName)
		}
		return names
	}

	// cluster-a and cluster-a2 share mck-credential-cluster-a; both are enqueued.
	assert.ElementsMatch(t, []types.NamespacedName{
		{Name: "cluster-a", Namespace: testNamespace},
		{Name: "cluster-a2", Namespace: testNamespace},
	}, requests("mck-credential-cluster-a", testNamespace))
	assert.ElementsMatch(t, []types.NamespacedName{
		{Name: "cluster-b", Namespace: testNamespace},
	}, requests("mck-credential-cluster-b", testNamespace))

	// A Secret no CR references enqueues nothing.
	assert.Empty(t, requests("mck-credential-unreferenced", testNamespace))

	// A same-named Secret outside the operator namespace enqueues nothing: credential
	// Secrets are read from the referencing CR's namespace, and CRs are only listed
	// from the operator namespace.
	assert.Empty(t, requests("mck-credential-cluster-a", "other-namespace"))
}

func TestReconcileDuplicateClusterNamePicksClaimant(t *testing.T) {
	older := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	newer := older.Add(time.Hour)
	tests := []struct {
		name           string
		createdA       time.Time
		createdB       time.Time
		reconcileOrder []string
		wantClaimant   string
	}{
		{name: "older wins when reconciled last", createdA: newer, createdB: older, reconcileOrder: []string{"cr-a", "cr-b"}, wantClaimant: "cr-b"},
		{name: "older wins when reconciled first", createdA: newer, createdB: older, reconcileOrder: []string{"cr-b", "cr-a"}, wantClaimant: "cr-b"},
		{name: "same timestamp, smaller name wins", createdA: older, createdB: older, reconcileOrder: []string{"cr-b", "cr-a"}, wantClaimant: "cr-a"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			central := centralClientBuilder().WithObjects(
				createdAt(memberClusterCR("cr-a", "shared-name", "mck-credential-a"), tt.createdA),
				createdAt(memberClusterCR("cr-b", "shared-name", "mck-credential-b"), tt.createdB),
				credentialSecret("mck-credential-a", "https://a.example.com:6443"),
				credentialSecret("mck-credential-b", "https://b.example.com:6443"),
			).Build()
			provider := multicluster.NewProvider()
			r := NewReconciler(ctx, central, testNamespace, testClientTimeout, provider, newTestCluster)

			for _, name := range tt.reconcileOrder {
				assert.Equal(t, ctrl.Result{}, reconcileOnce(t, r, name))
			}

			assert.Equal(t, tt.wantClaimant, provider.Entries()["shared-name"].ResourceName)
			assert.Len(t, r.providerMgr.entries, 1)
			assert.Contains(t, r.providerMgr.entries, tt.wantClaimant)
		})
	}
}

func TestReconcileDuplicateClusterNameLoserReleasesEntry(t *testing.T) {
	ctx := t.Context()
	newer := time.Date(2026, 1, 1, 1, 0, 0, 0, time.UTC)
	central := centralClientBuilder().WithObjects(
		createdAt(memberClusterCR("cr-b", "shared-name", "mck-credential-b"), newer),
		credentialSecret("mck-credential-a", "https://a.example.com:6443"),
		credentialSecret("mck-credential-b", "https://b.example.com:6443"),
	).Build()
	provider := multicluster.NewProvider()
	r := NewReconciler(ctx, central, testNamespace, testClientTimeout, provider, newTestCluster)

	reconcileOnce(t, r, "cr-b")
	require.Equal(t, "cr-b", provider.Entries()["shared-name"].ResourceName)

	// An older CR claiming the same clusterName appears: cr-b loses and releases its entry.
	require.NoError(t, central.Create(ctx, createdAt(memberClusterCR("cr-a", "shared-name", "mck-credential-a"), newer.Add(-time.Hour))))
	assert.Equal(t, ctrl.Result{}, reconcileOnce(t, r, "cr-b"))
	assert.Empty(t, provider.Entries())
	assert.Empty(t, r.providerMgr.entries)
	condition := registeredCondition(t, central, "cr-b")
	assert.Equal(t, metav1.ConditionFalse, condition.Status)
	assert.Equal(t, operatorv1.MemberClusterConditionReasonClusterNameConflict, condition.Reason)
	assert.Equal(t, `cluster name conflict: spec.clusterName "shared-name" is already claimed by MemberCluster "cr-a"`, condition.Message)

	reconcileOnce(t, r, "cr-a")
	assert.Equal(t, "cr-a", provider.Entries()["shared-name"].ResourceName)
	assert.Equal(t, metav1.ConditionTrue, registeredCondition(t, central, "cr-a").Status)
}

func TestMapMemberClusterToSameClusterNameClaimants(t *testing.T) {
	central := centralClientBuilder().
		WithObjects(
			memberClusterCR("cr-a", "shared-name", "mck-credential-a"),
			memberClusterCR("cr-b", "shared-name", "mck-credential-b"),
			memberClusterCR("cr-c", "other-name", "mck-credential-c"),
		).Build()
	r := NewReconciler(t.Context(), central, testNamespace, testClientTimeout, multicluster.NewProvider(), newTestCluster)

	requests := func(obj *operatorv1.MemberCluster) []types.NamespacedName {
		t.Helper()
		mapped := r.mapMemberClusterToSameClusterNameClaimants(t.Context(), obj)
		names := make([]types.NamespacedName, 0, len(mapped))
		for _, req := range mapped {
			names = append(names, req.NamespacedName)
		}
		return names
	}

	assert.Equal(t, []types.NamespacedName{{Name: "cr-b", Namespace: testNamespace}}, requests(memberClusterCR("cr-a", "shared-name", "")))
	// A CR with a clusterName nobody else claims enqueues nothing.
	assert.Empty(t, requests(memberClusterCR("cr-c", "other-name", "")))

	outside := memberClusterCR("cr-a", "shared-name", "")
	outside.Namespace = "other-namespace"
	assert.Empty(t, requests(outside))
}
