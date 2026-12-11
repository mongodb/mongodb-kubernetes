package membercluster

import (
	"context"
	"encoding/base64"
	"fmt"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	restclient "k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	runtime_cluster "sigs.k8s.io/controller-runtime/pkg/cluster"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	operatorv1 "github.com/mongodb/mongodb-kubernetes/api/operator/v1"
	"github.com/mongodb/mongodb-kubernetes/pkg/multicluster"
	"github.com/mongodb/mongodb-kubernetes/pkg/util"
	"github.com/mongodb/mongodb-kubernetes/test/envtest/env"
)

// TestMain boots one envtest control plane shared by all tests in this package
// (see test/envtest/env), with only the MemberCluster CRD installed. Future
// envtest-based tests in this package should use env.Shared(t) instead of
// starting their own environment.
func TestMain(m *testing.M) {
	os.Exit(env.RunShared(m, env.WithCRDs("operator.mongodb.com_memberclusters.yaml")))
}

// Verifies the hot-reload path end to end against a real API server: a MemberCluster CR
// registers a live cluster entry whose cache serves watches added after the manager has
// started (Watch-after-start), rotating the credential Secret rebuilds the entry purely
// via the Secret watch (no manual reconcile, no periodic requeue), and deleting the CR
// removes the entry and stops the cluster's informers quietly.
func TestReconcilerHotReload(t *testing.T) {
	cfg := env.Shared(t).Config

	scheme := testScheme()
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{Scheme: scheme, Metrics: metricsserver.Options{BindAddress: "0"}})
	require.NoError(t, err)

	provider := multicluster.NewProvider()

	var reconciled atomic.Int32
	c, err := controller.New("membercluster-envtest", mgr, controller.Options{
		Reconciler: reconcile.Func(func(_ context.Context, _ reconcile.Request) (reconcile.Result, error) {
			reconciled.Add(1)
			return reconcile.Result{}, nil
		}),
	})
	require.NoError(t, err)

	var added, removed atomic.Int32
	provider.RegisterHooks(t.Context(), multicluster.Hooks{
		OnAdd: func(_ context.Context, _ string, entry multicluster.Entry) {
			added.Add(1)
			err := c.Watch(source.Kind[client.Object](entry.Cluster.GetCache(), &corev1.ConfigMap{}, &handler.EnqueueRequestForObject{}))
			assert.NoError(t, err)
		},
		OnRemove: func(_ context.Context, _ string, _ multicluster.Entry) { removed.Add(1) },
	})

	r := NewReconciler(t.Context(), mgr.GetClient(), testNamespace, 10*time.Second, provider, func(restConfig *restclient.Config) (runtime_cluster.Cluster, error) {
		return runtime_cluster.New(restConfig, func(o *runtime_cluster.Options) { o.Scheme = scheme })
	})
	require.NoError(t, r.SetupWithManager(mgr))

	// Derived from t.Context() but cancelled explicitly: the manager must stop before
	// TestMain tears the shared control plane down after m.Run().
	mgrCtx, mgrCancel := context.WithCancel(t.Context())
	defer mgrCancel()
	go startManager(mgrCtx, t, mgr)
	mgr.GetCache().WaitForCacheSync(mgrCtx)

	centralClient := mgr.GetClient()
	require.NoError(t, centralClient.Create(context.Background(), &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{Name: testNamespace},
	}))
	require.NoError(t, centralClient.Create(context.Background(), &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "mck-credential-cluster-a", Namespace: testNamespace},
		Data:       map[string][]byte{util.MemberClusterCredentialSecretKubeconfigKey: []byte(envtestKubeconfig(cfg, "admin"))},
	}))
	require.NoError(t, centralClient.Create(context.Background(), memberClusterCR("cluster-a", "cluster-a", "mck-credential-cluster-a")))

	require.Eventually(t, func() bool {
		_, ok := provider.Entries()["cluster-a"]
		return ok
	}, 10*time.Second, 50*time.Millisecond)

	// The engage hook's watch (added after the manager started) must deliver events.
	require.NoError(t, centralClient.Create(context.Background(), &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "probe", Namespace: "default"},
	}))
	require.Eventually(t, func() bool { return reconciled.Load() > 0 }, 10*time.Second, 50*time.Millisecond)

	// Rotate the credential Secret in place: the changed kubeconfig hash must tear the
	// entry down and rebuild it via the Secret watch alone — no manual reconcile.
	secret := &corev1.Secret{}
	require.NoError(t, centralClient.Get(context.Background(), types.NamespacedName{Name: "mck-credential-cluster-a", Namespace: testNamespace}, secret))
	secret.Data[util.MemberClusterCredentialSecretKubeconfigKey] = []byte(envtestKubeconfig(cfg, "admin-rotated"))
	require.NoError(t, centralClient.Update(context.Background(), secret))
	require.Eventually(t, func() bool {
		return removed.Load() == 1 && added.Load() == 2
	}, 10*time.Second, 50*time.Millisecond)
	require.Contains(t, provider.Entries(), "cluster-a")

	// The rebuilt cluster's informer delivers the probe ConfigMap's initial-list add.
	require.Eventually(t, func() bool { return reconciled.Load() >= 2 }, 10*time.Second, 50*time.Millisecond)

	// Delete the CR: the entry goes away and the cluster's informers stop.
	require.NoError(t, centralClient.Delete(context.Background(), memberClusterCR("cluster-a", "", "")))
	require.Eventually(t, func() bool { return len(provider.Entries()) == 0 }, 10*time.Second, 50*time.Millisecond)
	assert.Equal(t, int32(2), removed.Load())

	before := reconciled.Load()
	cm := &corev1.ConfigMap{}
	require.NoError(t, centralClient.Get(context.Background(), types.NamespacedName{Name: "probe", Namespace: "default"}, cm))
	cm.Data = map[string]string{"k": "v"}
	require.NoError(t, centralClient.Update(context.Background(), cm))
	time.Sleep(2 * time.Second)
	assert.Equal(t, before, reconciled.Load(), "no reconcile expected after the member cluster was removed")
}

// Verifies that the oldest of two MemberCluster CRs claiming the same clusterName owns
// the entry, and that deleting it hands the clusterName over to the other CR purely via
// the MemberCluster watch, with the Registered condition of both CRs following along.
func TestReconcilerDuplicateClusterNameHandover(t *testing.T) {
	cfg := env.Shared(t).Config

	scheme := testScheme()
	// The "membercluster" controller name is already registered by other tests in this process.
	// Metrics are disabled: the default :8080 listener may still be held by the previous
	// test's manager, which shuts down asynchronously, and then Start would fail.
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{Scheme: scheme, Metrics: metricsserver.Options{BindAddress: "0"}, Controller: config.Controller{SkipNameValidation: new(true)}})
	require.NoError(t, err)

	provider := multicluster.NewProvider()
	r := NewReconciler(t.Context(), mgr.GetClient(), testNamespace, 10*time.Second, provider, func(restConfig *restclient.Config) (runtime_cluster.Cluster, error) {
		return runtime_cluster.New(restConfig, func(o *runtime_cluster.Options) { o.Scheme = scheme })
	})
	require.NoError(t, r.SetupWithManager(mgr))

	mgrCtx, mgrCancel := context.WithCancel(t.Context())
	defer mgrCancel()
	go startManager(mgrCtx, t, mgr)
	mgr.GetCache().WaitForCacheSync(mgrCtx)

	centralClient := mgr.GetClient()
	err = centralClient.Create(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: testNamespace}})
	if !apierrors.IsAlreadyExists(err) {
		require.NoError(t, err)
	}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "mck-credential-dup", Namespace: testNamespace},
		Data:       map[string][]byte{util.MemberClusterCredentialSecretKubeconfigKey: []byte(envtestKubeconfig(cfg, "admin"))},
	}
	require.NoError(t, centralClient.Create(context.Background(), secret))
	defer func() { _ = centralClient.Delete(context.Background(), secret) }()
	// creationTimestamp has 1s granularity: creating dup-a first makes it the claimant
	// whether it ends up older or ties and wins on name.
	require.NoError(t, centralClient.Create(context.Background(), memberClusterCR("dup-a", "cluster-dup", "mck-credential-dup")))
	require.NoError(t, centralClient.Create(context.Background(), memberClusterCR("dup-b", "cluster-dup", "mck-credential-dup")))

	owner := func() string { return provider.Entries()["cluster-dup"].ResourceName }
	registered := func(name string) metav1.Condition {
		mc := &operatorv1.MemberCluster{}
		if err := centralClient.Get(context.Background(), types.NamespacedName{Name: name, Namespace: testNamespace}, mc); err != nil {
			return metav1.Condition{}
		}
		if condition := meta.FindStatusCondition(mc.Status.Conditions, operatorv1.MemberClusterConditionTypeRegistered); condition != nil {
			return *condition
		}
		return metav1.Condition{}
	}
	require.Eventually(t, func() bool { return owner() == "dup-a" }, 10*time.Second, 50*time.Millisecond)
	assert.Never(t, func() bool { return owner() != "dup-a" }, time.Second, 50*time.Millisecond)
	require.Eventually(t, func() bool {
		return registered("dup-a").Status == metav1.ConditionTrue &&
			registered("dup-b").Reason == operatorv1.MemberClusterConditionReasonClusterNameConflict
	}, 10*time.Second, 50*time.Millisecond)
	assert.Equal(t, metav1.ConditionFalse, registered("dup-b").Status)
	assert.Contains(t, registered("dup-b").Message, `already claimed by MemberCluster "dup-a"`)

	// The handover flips the loser's condition via the MemberCluster watch alone.
	require.NoError(t, centralClient.Delete(context.Background(), memberClusterCR("dup-a", "", "")))
	require.Eventually(t, func() bool { return owner() == "dup-b" }, 10*time.Second, 50*time.Millisecond)
	require.Eventually(t, func() bool {
		condition := registered("dup-b")
		return condition.Status == metav1.ConditionTrue && condition.Reason == operatorv1.MemberClusterConditionReasonRegistered
	}, 10*time.Second, 50*time.Millisecond)

	require.NoError(t, centralClient.Delete(context.Background(), memberClusterCR("dup-b", "", "")))
	require.Eventually(t, func() bool { return len(provider.Entries()) == 0 }, 10*time.Second, 50*time.Millisecond)
}

// startManager runs mgr until ctx is cancelled and fails the test if it cannot start,
// instead of leaving the test to time out waiting on a manager that never ran.
func startManager(ctx context.Context, t *testing.T, mgr ctrl.Manager) {
	if err := mgr.Start(ctx); err != nil && ctx.Err() == nil {
		t.Errorf("manager failed: %v", err)
	}
}

// envtestKubeconfig builds a kubeconfig pointing at the envtest API server. The user
// name is a parameter so tests can rotate the credential (changing the hash) while
// keeping the kubeconfig parseable and connectable.
func envtestKubeconfig(cfg *restclient.Config, user string) string {
	return fmt.Sprintf(`apiVersion: v1
kind: Config
clusters:
- cluster:
    server: %s
    certificate-authority-data: %s
  name: member
contexts:
- context:
    cluster: member
    user: %s
  name: member
current-context: member
users:
- name: %s
  user:
    client-certificate-data: %s
    client-key-data: %s
`, cfg.Host,
		base64.StdEncoding.EncodeToString(cfg.CAData),
		user, user,
		base64.StdEncoding.EncodeToString(cfg.CertData),
		base64.StdEncoding.EncodeToString(cfg.KeyData))
}
