package operator

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	apiErrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	corev1 "k8s.io/api/core/v1"

	mdbv1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/mdb"
	omv1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/om"
	"github.com/mongodb/mongodb-kubernetes/controllers/om"
	"github.com/mongodb/mongodb-kubernetes/controllers/om/api"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/mock"
	"github.com/mongodb/mongodb-kubernetes/pkg/images"
	"github.com/mongodb/mongodb-kubernetes/pkg/kube"
	kubernetesClient "github.com/mongodb/mongodb-kubernetes/pkg/kube/client"
	"github.com/mongodb/mongodb-kubernetes/pkg/kube/configmap"
	"github.com/mongodb/mongodb-kubernetes/pkg/multicluster"
	"github.com/mongodb/mongodb-kubernetes/pkg/util"
	"github.com/mongodb/mongodb-kubernetes/pkg/util/architectures"
)

// finalizeOpsManagerDeletion deletes the stored OpsManager the way a user does and runs the reconcile
// that follows. The stored copy has to carry the removal finalizer, otherwise the delete removes it
// at once and there is nothing to finalize.
func finalizeOpsManagerDeletion(ctx context.Context, t *testing.T, reconciler *OpsManagerReconciler, c client.Client, opsManager *omv1.MongoDBOpsManager) (reconcile.Result, error) {
	t.Helper()
	persisted := &omv1.MongoDBOpsManager{}
	require.NoError(t, c.Get(ctx, opsManager.ObjectKey(), persisted))
	require.NoError(t, c.Delete(ctx, persisted))
	return reconciler.Reconcile(ctx, requestFromObject(persisted))
}

func newOpsManagerReconcilerForDeletion(kubeClient kubernetesClient.Client, memberClustersMap map[string]client.Client, omConnectionFactory *om.CachedOMConnectionFactory, t *testing.T) *OpsManagerReconciler {
	return NewOpsManagerReconciler(context.Background(), kubeClient, memberClustersMap, images.ImageUrls{}, "", "", architectures.NonStatic, "",
		omConnectionFactory.GetConnectionFunc, &MockedInitializer{t: t}, func(baseUrl string, user string, publicApiKey string, ca *string) api.OpsManagerAdmin {
			return api.NewMockedAdminProvider(baseUrl, user, publicApiKey, true).(*api.MockedOmAdmin)
		})
}

func TestOpsManagerReconciler_FinalizationClusterResourceCleanup(t *testing.T) {
	multiClusterSpecItems := []omv1.ClusterSpecOMItem{
		{ClusterName: "cluster-a", Members: 1},
		{ClusterName: "cluster-b", Members: 1},
	}

	testCases := []struct {
		name             string
		isMultiCluster   bool
		clusterSpecItems []omv1.ClusterSpecOMItem
	}{
		{
			name:             "SingleCluster_SkipsDeleteAllOf",
			isMultiCluster:   false,
			clusterSpecItems: nil,
		},
		{
			name:             "MultiCluster_CallsDeleteAllOf",
			isMultiCluster:   true,
			clusterSpecItems: multiClusterSpecItems,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			deleteAllOfCallCount := 0
			omConnectionFactory := om.NewDefaultCachedOMConnectionFactory()

			omBuilder := DefaultOpsManagerBuilder()
			var memberClustersMap map[string]client.Client

			deleteAllOfInterceptor := func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteAllOfOption) error {
				deleteAllOfCallCount++
				return c.DeleteAllOf(ctx, obj, opts...)
			}

			if tc.isMultiCluster {
				omBuilder.SetOpsManagerTopology(omv1.ClusterTopologyMultiCluster).
					SetOpsManagerClusterSpecList(tc.clusterSpecItems)
				memberClustersMap = make(map[string]client.Client)
			}

			testOm := omBuilder.Build()
			testOm.UID = types.UID(uuid.NewString())
			testOm.Finalizers = []string{util.OpsManagerFinalizer}
			assert.Equal(t, tc.isMultiCluster, testOm.Spec.IsMultiCluster(), "topology mismatch")

			fakeClientBuilder := mock.NewEmptyFakeClientBuilder()
			fakeClientBuilder.WithObjects(testOm.DeepCopy())
			fakeClientBuilder.WithInterceptorFuncs(interceptor.Funcs{
				DeleteAllOf: deleteAllOfInterceptor,
			})
			kubeClient := kubernetesClient.NewClient(fakeClientBuilder.Build())

			if tc.isMultiCluster {
				for _, clusterSpec := range tc.clusterSpecItems {
					memberClient := mock.NewEmptyFakeClientBuilder().
						WithInterceptorFuncs(interceptor.Funcs{DeleteAllOf: deleteAllOfInterceptor}).
						Build()
					memberClustersMap[clusterSpec.ClusterName] = memberClient
					ownedService := &corev1.Service{ObjectMeta: metav1.ObjectMeta{
						Name: "owned-service", Namespace: testOm.Namespace, Labels: testOm.GetOwnerLabels(),
					}}
					require.NoError(t, memberClient.Create(ctx, ownedService))
				}
			}

			reconciler := NewOpsManagerReconciler(ctx, kubeClient, memberClustersMap, images.ImageUrls{}, "", "", architectures.NonStatic, "", omConnectionFactory.GetConnectionFunc, &MockedInitializer{expectedOmURL: testOm.CentralURL(), t: t}, func(baseUrl string, user string, publicApiKey string, ca *string) api.OpsManagerAdmin {
				return api.NewMockedAdminProvider(baseUrl, user, publicApiKey, true).(*api.MockedOmAdmin)
			})

			persisted := &omv1.MongoDBOpsManager{}
			require.NoError(t, kubeClient.Get(ctx, testOm.ObjectKey(), persisted))
			require.NoError(t, kubeClient.Delete(ctx, persisted))
			result, err := reconciler.Reconcile(ctx, requestFromObject(persisted))
			require.NoError(t, err)
			assert.Equal(t, reconcile.Result{}, result)
			assert.True(t, apiErrors.IsNotFound(kubeClient.Get(ctx, testOm.ObjectKey(), &omv1.MongoDBOpsManager{})))

			if tc.isMultiCluster {
				assert.Greater(t, deleteAllOfCallCount, 0, "DeleteAllOf should be called in multi-cluster mode")
				for _, clusterSpec := range tc.clusterSpecItems {
					serviceList := &corev1.ServiceList{}
					require.NoError(t, memberClustersMap[clusterSpec.ClusterName].List(ctx, serviceList))
					assert.Empty(t, serviceList.Items)
				}
			} else {
				assert.Equal(t, 0, deleteAllOfCallCount, "DeleteAllOf should not be called in single-cluster mode; cleanup relies on OwnerReferences")
			}
		})
	}
}

func TestOpsManagerFinalizerRegisteredOnInvalidLiveResources(t *testing.T) {
	ctx := context.Background()
	opsManager := DefaultOpsManagerBuilder().SetName("finalizer-invalid").Build()
	opsManager.UID = types.UID(uuid.NewString())
	opsManager.Spec.Version = "not-a-version"

	kubeClient, omConnectionFactory := mock.NewDefaultFakeClient(opsManager)
	reconciler := newOpsManagerReconcilerForDeletion(kubeClient, nil, omConnectionFactory, t)
	_, _ = reconciler.Reconcile(ctx, requestFromObject(opsManager))

	persisted := &omv1.MongoDBOpsManager{}
	require.NoError(t, kubeClient.Get(ctx, opsManager.ObjectKey(), persisted))
	assert.Contains(t, persisted.Finalizers, util.OpsManagerFinalizer,
		"an invalid live OpsManager must get the removal finalizer so its deletion is finalized")
}

func TestOpsManagerFinalizerNotRegisteredWhilePaused(t *testing.T) {
	ctx := context.Background()
	opsManager := DefaultOpsManagerBuilder().SetName("finalizer-paused").Build()
	opsManager.UID = types.UID(uuid.NewString())
	opsManager.Annotations = map[string]string{util.DisableReconciliationAnnotation: "true"}

	kubeClient, omConnectionFactory := mock.NewDefaultFakeClient(opsManager)
	reconciler := newOpsManagerReconcilerForDeletion(kubeClient, nil, omConnectionFactory, t)
	_, err := reconciler.Reconcile(ctx, requestFromObject(opsManager))
	require.NoError(t, err)

	persisted := &omv1.MongoDBOpsManager{}
	require.NoError(t, kubeClient.Get(ctx, opsManager.ObjectKey(), persisted))
	assert.NotContains(t, persisted.Finalizers, util.OpsManagerFinalizer)
}

func TestOpsManagerFinalizerAddFailureRetries(t *testing.T) {
	ctx := context.Background()
	opsManager := DefaultOpsManagerBuilder().SetName("finalizer-add-failure").Build()
	opsManager.UID = types.UID(uuid.NewString())
	opsManager.Spec.Version = "not-a-version"

	failPatches := true
	omConnectionFactory := om.NewDefaultCachedOMConnectionFactory()
	kubeClient := kubernetesClient.NewClient(mock.NewEmptyFakeClientBuilder().
		WithObjects(opsManager).
		WithInterceptorFuncs(interceptor.Funcs{
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				if failPatches {
					return fmt.Errorf("forced metadata patch failure")
				}
				return c.Patch(ctx, obj, patch, opts...)
			},
		}).
		Build())
	reconciler := newOpsManagerReconcilerForDeletion(kubeClient, nil, omConnectionFactory, t)

	_, err := reconciler.Reconcile(ctx, requestFromObject(opsManager))
	require.ErrorContains(t, err, "forced metadata patch failure")

	persisted := &omv1.MongoDBOpsManager{}
	require.NoError(t, kubeClient.Get(ctx, opsManager.ObjectKey(), persisted))
	assert.NotContains(t, persisted.Finalizers, util.OpsManagerFinalizer)

	failPatches = false
	_, err = reconciler.Reconcile(ctx, requestFromObject(opsManager))
	require.NoError(t, err)
	require.NoError(t, kubeClient.Get(ctx, opsManager.ObjectKey(), persisted))
	assert.Contains(t, persisted.Finalizers, util.OpsManagerFinalizer)
}

func TestOpsManagerDeletionWithoutFinalizerOrWhilePausedSkipsCleanup(t *testing.T) {
	now := metav1.Now()
	testCases := []struct {
		name           string
		finalizers     []string
		annotations    map[string]string
		wantFinalizers []string
		wantGone       bool
	}{
		{
			name:           "already deleting without our removal finalizer",
			finalizers:     []string{"example.com/keep"},
			wantFinalizers: []string{"example.com/keep"},
		},
		{
			// Deletion runs while paused, otherwise the finalizer would hold the resource forever. As
			// before the finalizer, the paused deletion skips the cleanup.
			name:        "already deleting while reconciliation is paused",
			finalizers:  []string{util.OpsManagerFinalizer},
			annotations: map[string]string{util.DisableReconciliationAnnotation: "true"},
			wantGone:    true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			opsManager := DefaultOpsManagerBuilder().
				SetName("deleting").
				SetOpsManagerTopology(omv1.ClusterTopologyMultiCluster).
				SetOpsManagerClusterSpecList([]omv1.ClusterSpecOMItem{{ClusterName: "cluster-a", Members: 1}}).
				Build()
			opsManager.UID = types.UID(uuid.NewString())
			opsManager.DeletionTimestamp = &now
			opsManager.Finalizers = tc.finalizers
			opsManager.Annotations = tc.annotations

			kubeClient, omConnectionFactory := mock.NewDefaultFakeClient(opsManager)
			memberClient := mock.NewEmptyFakeClientBuilder().Build()
			ownedService := &corev1.Service{ObjectMeta: metav1.ObjectMeta{
				Name: "owned-service", Namespace: opsManager.Namespace, Labels: opsManager.GetOwnerLabels(),
			}}
			require.NoError(t, memberClient.Create(ctx, ownedService))

			reconciler := newOpsManagerReconcilerForDeletion(kubeClient, map[string]client.Client{"cluster-a": memberClient}, omConnectionFactory, t)
			result, err := reconciler.Reconcile(ctx, requestFromObject(opsManager))
			require.NoError(t, err)
			assert.Equal(t, reconcile.Result{}, result)

			require.NoError(t, memberClient.Get(ctx, kube.ObjectKey(ownedService.Namespace, ownedService.Name), &corev1.Service{}),
				"a deletion without our finalizer or a paused deletion must not clean up member-cluster resources")

			persisted := &omv1.MongoDBOpsManager{}
			err = kubeClient.Get(ctx, opsManager.ObjectKey(), persisted)
			if tc.wantGone {
				assert.True(t, apiErrors.IsNotFound(err))
				return
			}
			require.NoError(t, err)
			assert.ElementsMatch(t, tc.wantFinalizers, persisted.Finalizers)
		})
	}
}

// The license release needs the running Ops Manager, so the owned resources are removed only after
// the license finalizer is gone.
func TestOpsManagerDeletionReleasesLicenseBeforeSweepingOwnedResources(t *testing.T) {
	ctx := context.Background()
	opsManager := DefaultOpsManagerBuilder().
		SetName("license-first").
		SetOpsManagerTopology(omv1.ClusterTopologyMultiCluster).
		SetOpsManagerClusterSpecList([]omv1.ClusterSpecOMItem{{ClusterName: "cluster-a", Members: 1}}).
		Build()
	opsManager.UID = types.UID(uuid.NewString())
	opsManager.Finalizers = []string{util.OpsManagerLicenseFinalizer, util.OpsManagerFinalizer}

	failLicenseRelease := true
	omConnectionFactory := om.NewDefaultCachedOMConnectionFactory()
	kubeClient := kubernetesClient.NewClient(mock.NewEmptyFakeClientBuilder().
		WithObjects(opsManager).
		WithObjects(mock.GetDefaultResources()...).
		WithInterceptorFuncs(interceptor.Funcs{
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				if om, ok := obj.(*omv1.MongoDBOpsManager); ok && failLicenseRelease && !controllerutil.ContainsFinalizer(om, util.OpsManagerLicenseFinalizer) {
					return fmt.Errorf("forced license finalizer failure")
				}
				return c.Patch(ctx, obj, patch, opts...)
			},
		}).
		Build())
	memberClient := mock.NewEmptyFakeClientBuilder().Build()
	ownedService := &corev1.Service{ObjectMeta: metav1.ObjectMeta{
		Name: "owned-service", Namespace: opsManager.Namespace, Labels: opsManager.GetOwnerLabels(),
	}}
	require.NoError(t, memberClient.Create(ctx, ownedService))
	reconciler := newOpsManagerReconcilerForDeletion(kubeClient, map[string]client.Client{"cluster-a": memberClient}, omConnectionFactory, t)
	// The release talks to Ops Manager with the API key the operator created.
	createOMAPIKeySecret(ctx, t, reconciler.SecretClient, opsManager)

	persisted := &omv1.MongoDBOpsManager{}
	require.NoError(t, kubeClient.Get(ctx, opsManager.ObjectKey(), persisted))
	require.NoError(t, kubeClient.Delete(ctx, persisted))

	_, _ = reconciler.Reconcile(ctx, requestFromObject(persisted))
	require.NoError(t, kubeClient.Get(ctx, opsManager.ObjectKey(), persisted))
	assert.Contains(t, persisted.Finalizers, util.OpsManagerLicenseFinalizer)
	assert.Contains(t, persisted.Finalizers, util.OpsManagerFinalizer)
	require.NoError(t, memberClient.Get(ctx, kube.ObjectKey(ownedService.Namespace, ownedService.Name), &corev1.Service{}),
		"owned resources must stay while the license is still held")

	failLicenseRelease = false
	_, err := reconciler.Reconcile(ctx, requestFromObject(persisted))
	require.NoError(t, err)
	assert.True(t, apiErrors.IsNotFound(memberClient.Get(ctx, kube.ObjectKey(ownedService.Namespace, ownedService.Name), &corev1.Service{})))
	assert.True(t, apiErrors.IsNotFound(kubeClient.Get(ctx, opsManager.ObjectKey(), &omv1.MongoDBOpsManager{})))
}

func TestOpsManagerFinalizerRemoveFailureRetries(t *testing.T) {
	ctx := context.Background()
	opsManager := DefaultOpsManagerBuilder().
		SetName("finalizer-remove-failure").
		SetOpsManagerTopology(omv1.ClusterTopologyMultiCluster).
		SetOpsManagerClusterSpecList([]omv1.ClusterSpecOMItem{{ClusterName: "cluster-a", Members: 1}}).
		Build()
	opsManager.UID = types.UID(uuid.NewString())
	opsManager.Finalizers = []string{util.OpsManagerFinalizer}

	failRemoval := false
	omConnectionFactory := om.NewDefaultCachedOMConnectionFactory()
	kubeClient := kubernetesClient.NewClient(mock.NewEmptyFakeClientBuilder().
		WithObjects(opsManager).
		WithInterceptorFuncs(interceptor.Funcs{
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				if failRemoval {
					if om, ok := obj.(*omv1.MongoDBOpsManager); ok && !controllerutil.ContainsFinalizer(om, util.OpsManagerFinalizer) {
						return apiErrors.NewConflict(schema.GroupResource{Group: "mongodb.com", Resource: "opsmanagers"}, om.Name, fmt.Errorf("forced finalizer removal conflict"))
					}
				}
				return c.Patch(ctx, obj, patch, opts...)
			},
		}).
		Build())
	memberClustersMap := map[string]client.Client{"cluster-a": mock.NewEmptyFakeClientBuilder().Build()}
	reconciler := newOpsManagerReconcilerForDeletion(kubeClient, memberClustersMap, omConnectionFactory, t)

	persisted := &omv1.MongoDBOpsManager{}
	require.NoError(t, kubeClient.Get(ctx, opsManager.ObjectKey(), persisted))
	require.NoError(t, kubeClient.Delete(ctx, persisted))

	failRemoval = true
	_, err := reconciler.Reconcile(ctx, requestFromObject(persisted))
	require.ErrorContains(t, err, "forced finalizer removal conflict")
	require.NoError(t, kubeClient.Get(ctx, opsManager.ObjectKey(), persisted))
	assert.Contains(t, persisted.Finalizers, util.OpsManagerFinalizer)

	failRemoval = false
	result, err := reconciler.Reconcile(ctx, requestFromObject(persisted))
	require.NoError(t, err)
	assert.Equal(t, reconcile.Result{}, result)
	assert.True(t, apiErrors.IsNotFound(kubeClient.Get(ctx, opsManager.ObjectKey(), &omv1.MongoDBOpsManager{})))
}

func TestOpsManagerDeletionSweepsCentralAsMemberAndProtectsState(t *testing.T) {
	ctx := context.Background()
	centralClusterName := multicluster.LegacyCentralClusterName
	opsManager := DefaultOpsManagerBuilder().
		SetName("central-as-member").
		SetOpsManagerTopology(omv1.ClusterTopologyMultiCluster).
		SetOpsManagerClusterSpecList([]omv1.ClusterSpecOMItem{{ClusterName: centralClusterName, Members: 1}}).
		Build()
	opsManager.UID = types.UID(uuid.NewString())
	opsManager.Finalizers = []string{util.OpsManagerFinalizer}

	stateConfigMap := configmap.Builder().
		SetName(opsManager.Name + "-state").
		SetNamespace(opsManager.Namespace).
		SetLabels(opsManager.GetOwnerLabels()).
		SetData(map[string]string{stateKey: fmt.Sprintf(`{"clusterMapping":{%q:0}}`, centralClusterName)}).
		Build()
	ownedService := &corev1.Service{ObjectMeta: metav1.ObjectMeta{
		Name: "owned-service", Namespace: opsManager.Namespace, Labels: opsManager.GetOwnerLabels(),
	}}
	ownedConfigMap := configmap.Builder().
		SetName("owned-config").
		SetNamespace(opsManager.Namespace).
		SetLabels(opsManager.GetOwnerLabels()).
		Build()

	kubeClient := kubernetesClient.NewClient(mock.NewEmptyFakeClientBuilder().
		WithObjects(opsManager, &stateConfigMap, ownedService, &ownedConfigMap).
		WithObjects(mock.GetDefaultResources()...).
		Build())
	omConnectionFactory := om.NewDefaultCachedOMConnectionFactory()
	reconciler := newOpsManagerReconcilerForDeletion(kubeClient, map[string]client.Client{centralClusterName: kubeClient}, omConnectionFactory, t)

	persisted := &omv1.MongoDBOpsManager{}
	require.NoError(t, kubeClient.Get(ctx, opsManager.ObjectKey(), persisted))
	require.NoError(t, kubeClient.Delete(ctx, persisted))
	result, err := reconciler.Reconcile(ctx, requestFromObject(persisted))
	require.NoError(t, err)
	assert.Equal(t, reconcile.Result{}, result)

	require.NoError(t, kubeClient.Get(ctx, kube.ObjectKey(opsManager.Namespace, opsManager.Name+"-state"), &corev1.ConfigMap{}),
		"the StateStore ConfigMap must survive a sweep of the central cluster")
	assert.True(t, apiErrors.IsNotFound(kubeClient.Get(ctx, kube.ObjectKey(opsManager.Namespace, ownedConfigMap.Name), &corev1.ConfigMap{})))
	assert.True(t, apiErrors.IsNotFound(kubeClient.Get(ctx, kube.ObjectKey(opsManager.Namespace, ownedService.Name), &corev1.Service{})))
	assert.True(t, apiErrors.IsNotFound(kubeClient.Get(ctx, opsManager.ObjectKey(), &omv1.MongoDBOpsManager{})))
}

func TestOpsManagerDeletionKeepsFinalizerWhenInternalAppDBClusterClientIsMissing(t *testing.T) {
	ctx := context.Background()
	opsManager := DefaultOpsManagerBuilder().
		SetName("internal-appdb-missing-client").
		SetAppDBTopology(omv1.ClusterTopologyMultiCluster).
		SetAppDbMembers(0).
		SetAppDBClusterSpecList([]mdbv1.ClusterSpecItem{
			{ClusterName: "cluster-a", Members: 1},
			{ClusterName: "cluster-b", Members: 1},
		}).
		Build()
	opsManager.UID = types.UID(uuid.NewString())
	opsManager.Finalizers = []string{util.OpsManagerFinalizer}

	omConnectionFactory := om.NewDefaultCachedOMConnectionFactory()
	kubeClient, _ := mock.NewDefaultFakeClient(opsManager)
	memberA := mock.NewEmptyFakeClientBuilder().Build()
	ownedService := &corev1.Service{ObjectMeta: metav1.ObjectMeta{
		Name: "owned-service", Namespace: opsManager.Namespace, Labels: opsManager.GetOwnerLabels(),
	}}
	require.NoError(t, memberA.Create(ctx, ownedService))

	reconciler := newOpsManagerReconcilerForDeletion(kubeClient, map[string]client.Client{"cluster-a": memberA}, omConnectionFactory, t)

	persisted := &omv1.MongoDBOpsManager{}
	require.NoError(t, kubeClient.Get(ctx, opsManager.ObjectKey(), persisted))
	require.NoError(t, kubeClient.Delete(ctx, persisted))

	_, err := reconciler.Reconcile(ctx, requestFromObject(persisted))
	require.ErrorContains(t, err, "cluster-b")

	persisted = &omv1.MongoDBOpsManager{}
	require.NoError(t, kubeClient.Get(ctx, opsManager.ObjectKey(), persisted))
	assert.Contains(t, persisted.Finalizers, util.OpsManagerFinalizer)

	// The reachable AppDB cluster is swept even though the other one is unavailable.
	assert.True(t, apiErrors.IsNotFound(memberA.Get(ctx, kube.ObjectKey(ownedService.Namespace, ownedService.Name), &corev1.Service{})))

	memberB := mock.NewEmptyFakeClientBuilder().Build()
	retryReconciler := newOpsManagerReconcilerForDeletion(kubeClient, map[string]client.Client{"cluster-a": memberA, "cluster-b": memberB}, omConnectionFactory, t)
	result, err := retryReconciler.Reconcile(ctx, requestFromObject(persisted))
	require.NoError(t, err)
	assert.Equal(t, reconcile.Result{}, result)
	assert.True(t, apiErrors.IsNotFound(kubeClient.Get(ctx, opsManager.ObjectKey(), &omv1.MongoDBOpsManager{})))
}

func TestOpsManagerDeletionReplaysHistoricalAppDBSnapshotAfterCentralStateSweep(t *testing.T) {
	ctx := context.Background()
	opsManager := DefaultOpsManagerBuilder().
		SetName("historical-appdb-snapshot").
		SetAppDBTopology(omv1.ClusterTopologyMultiCluster).
		SetAppDbMembers(0).
		Build()
	opsManager.UID = types.UID(uuid.NewString())
	opsManager.Finalizers = []string{util.OpsManagerFinalizer}

	omConnectionFactory := om.NewDefaultCachedOMConnectionFactory()
	kubeClient, _ := mock.NewDefaultFakeClient(opsManager)
	appDBSpec := *opsManager.Spec.AppDB

	appDBState := configmap.Builder().
		SetName(appDBSpec.Name() + "-state").
		SetNamespace(opsManager.Namespace).
		SetLabels(opsManager.GetOwnerLabels()).
		SetData(map[string]string{stateKey: `{"clusterMapping":{"__default":0,"remote":1},"lastAppliedMemberSpec":{"__default":1,"remote":1}}`}).
		Build()
	require.NoError(t, kubeClient.Create(ctx, &appDBState))

	ownedService := &corev1.Service{ObjectMeta: metav1.ObjectMeta{
		Name: "central-owned-service", Namespace: opsManager.Namespace, Labels: opsManager.GetOwnerLabels(),
	}}
	require.NoError(t, kubeClient.Create(ctx, ownedService))

	// The first attempt snapshots the historical AppDB clusters, sweeps the reachable central
	// member (including the AppDB state ConfigMap) and fails on the unavailable remote member.
	firstReconciler := newOpsManagerReconcilerForDeletion(kubeClient,
		map[string]client.Client{multicluster.LegacyCentralClusterName: kubeClient}, omConnectionFactory, t)
	persisted := &omv1.MongoDBOpsManager{}
	require.NoError(t, kubeClient.Get(ctx, opsManager.ObjectKey(), persisted))
	require.NoError(t, kubeClient.Delete(ctx, persisted))

	_, err := firstReconciler.Reconcile(ctx, requestFromObject(persisted))
	require.ErrorContains(t, err, "remote")

	persisted = &omv1.MongoDBOpsManager{}
	require.NoError(t, kubeClient.Get(ctx, opsManager.ObjectKey(), persisted))
	require.Contains(t, persisted.Finalizers, util.OpsManagerFinalizer)
	assert.True(t, apiErrors.IsNotFound(kubeClient.Get(ctx, kube.ObjectKey(ownedService.Namespace, ownedService.Name), &corev1.Service{})))
	assert.True(t, apiErrors.IsNotFound(kubeClient.Get(ctx, kube.ObjectKey(appDBState.Namespace, appDBState.Name), &corev1.ConfigMap{})),
		"the historical AppDB state is swept together with the central member")
	require.NoError(t, kubeClient.Get(ctx, kube.ObjectKey(opsManager.Namespace, opsManager.Name+"-state"), &corev1.ConfigMap{}))

	// A reconstructed retry cannot rebuild the AppDB topology from its swept state. The OM
	// deletion snapshot must remain authoritative and keep the unavailable remote target.
	retryReconciler := newOpsManagerReconcilerForDeletion(kubeClient,
		map[string]client.Client{multicluster.LegacyCentralClusterName: kubeClient}, omConnectionFactory, t)
	_, err = retryReconciler.Reconcile(ctx, requestFromObject(persisted))
	require.ErrorContains(t, err, "remote")

	persisted = &omv1.MongoDBOpsManager{}
	require.NoError(t, kubeClient.Get(ctx, opsManager.ObjectKey(), persisted))
	require.Contains(t, persisted.Finalizers, util.OpsManagerFinalizer,
		"an outstanding snapshotted remote cluster must not be orphaned")

	remoteClient := mock.NewEmptyFakeClientBuilder().Build()
	finalReconciler := newOpsManagerReconcilerForDeletion(kubeClient,
		map[string]client.Client{multicluster.LegacyCentralClusterName: kubeClient, "remote": remoteClient}, omConnectionFactory, t)
	result, err := finalReconciler.Reconcile(ctx, requestFromObject(persisted))
	require.NoError(t, err)
	assert.Equal(t, reconcile.Result{}, result)
	assert.True(t, apiErrors.IsNotFound(kubeClient.Get(ctx, opsManager.ObjectKey(), &omv1.MongoDBOpsManager{})))
}

func TestOpsManagerDeletionLeavesExternalAppDBClustersUntouched(t *testing.T) {
	ctx := context.Background()
	opsManager := DefaultOpsManagerBuilder().
		SetName("external-appdb").
		SetOpsManagerTopology(omv1.ClusterTopologyMultiCluster).
		SetOpsManagerClusterSpecList([]omv1.ClusterSpecOMItem{{ClusterName: "cluster-a", Members: 1}}).
		SetExternalAppDBRef(omv1.ExternalAppDBRef{Name: "external-appdb-db", Kind: "MongoDB"}).
		Build()
	opsManager.UID = types.UID(uuid.NewString())
	opsManager.Finalizers = []string{util.OpsManagerFinalizer}

	omConnectionFactory := om.NewDefaultCachedOMConnectionFactory()
	kubeClient, _ := mock.NewDefaultFakeClient(opsManager)
	memberA := mock.NewEmptyFakeClientBuilder().Build()
	externalAppDBCluster := mock.NewEmptyFakeClientBuilder().Build()
	externalAppDBService := &corev1.Service{ObjectMeta: metav1.ObjectMeta{
		Name: "external-appdb-service", Namespace: opsManager.Namespace, Labels: opsManager.GetOwnerLabels(),
	}}
	require.NoError(t, externalAppDBCluster.Create(ctx, externalAppDBService))

	reconciler := newOpsManagerReconcilerForDeletion(kubeClient, map[string]client.Client{
		"cluster-a":              memberA,
		"external-appdb-cluster": externalAppDBCluster,
	}, omConnectionFactory, t)

	persisted := &omv1.MongoDBOpsManager{}
	require.NoError(t, kubeClient.Get(ctx, opsManager.ObjectKey(), persisted))
	require.NoError(t, kubeClient.Delete(ctx, persisted))
	result, err := reconciler.Reconcile(ctx, requestFromObject(persisted))
	require.NoError(t, err)
	assert.Equal(t, reconcile.Result{}, result)

	require.NoError(t, externalAppDBCluster.Get(ctx, kube.ObjectKey(externalAppDBService.Namespace, externalAppDBService.Name), &corev1.Service{}),
		"an external AppDB is outside the OpsManager owner scope and must not be swept")
}

func TestReadOnlyOpsManagerHelperDoesNotCreateMissingState(t *testing.T) {
	ctx := context.Background()
	opsManager := DefaultOpsManagerBuilder().
		SetName("read-only-no-state").
		SetOpsManagerTopology(omv1.ClusterTopologyMultiCluster).
		SetOpsManagerClusterSpecList([]omv1.ClusterSpecOMItem{
			{ClusterName: "cluster-a", Members: 1},
			{ClusterName: "cluster-b", Members: 1},
		}).
		Build()
	opsManager.UID = types.UID(uuid.NewString())

	kubeClient, omConnectionFactory := mock.NewDefaultFakeClient(opsManager)
	reconciler := newOpsManagerReconcilerForDeletion(kubeClient, map[string]client.Client{
		"cluster-a": mock.NewEmptyFakeClientBuilder().Build(),
		"cluster-b": mock.NewEmptyFakeClientBuilder().Build(),
	}, omConnectionFactory, t)

	helper, err := NewReadOnlyOpsManagerReconcilerHelper(ctx, reconciler, opsManager, reconciler.memberClustersMap, zap.S())
	require.NoError(t, err)
	require.NotNil(t, helper)

	assert.True(t, apiErrors.IsNotFound(kubeClient.Get(ctx, kube.ObjectKey(opsManager.Namespace, opsManager.Name+"-state"), &corev1.ConfigMap{})),
		"read-only initialization must migrate in memory without creating the state ConfigMap")
	assert.True(t, apiErrors.IsNotFound(kubeClient.Get(ctx, kube.ObjectKey(opsManager.Namespace, opsManager.ClusterMappingConfigMapName()), &corev1.ConfigMap{})),
		"read-only initialization must not write the legacy cluster mapping ConfigMap")
}

func TestOpsManagerDeletionPendingMemberObjectRequeues(t *testing.T) {
	ctx := context.Background()
	opsManager := DefaultOpsManagerBuilder().
		SetName("pending-member-object").
		SetOpsManagerTopology(omv1.ClusterTopologyMultiCluster).
		SetOpsManagerClusterSpecList([]omv1.ClusterSpecOMItem{{ClusterName: "cluster-a", Members: 1}}).
		Build()
	opsManager.UID = types.UID(uuid.NewString())
	opsManager.Finalizers = []string{util.OpsManagerFinalizer}

	omConnectionFactory := om.NewDefaultCachedOMConnectionFactory()
	kubeClient, _ := mock.NewDefaultFakeClient(opsManager)
	memberClient := mock.NewEmptyFakeClientBuilder().Build()
	pendingService := &corev1.Service{ObjectMeta: metav1.ObjectMeta{
		Name: "pending-service", Namespace: opsManager.Namespace, Labels: opsManager.GetOwnerLabels(), Finalizers: []string{"example.com/hold"},
	}}
	require.NoError(t, memberClient.Create(ctx, pendingService))

	reconciler := newOpsManagerReconcilerForDeletion(kubeClient, map[string]client.Client{"cluster-a": memberClient}, omConnectionFactory, t)

	persisted := &omv1.MongoDBOpsManager{}
	require.NoError(t, kubeClient.Get(ctx, opsManager.ObjectKey(), persisted))
	require.NoError(t, kubeClient.Delete(ctx, persisted))

	result, err := reconciler.Reconcile(ctx, requestFromObject(persisted))
	require.NoError(t, err)
	assert.Greater(t, result.RequeueAfter, time.Duration(0), "pending member-cluster objects must requeue explicitly")

	persisted = &omv1.MongoDBOpsManager{}
	require.NoError(t, kubeClient.Get(ctx, opsManager.ObjectKey(), persisted))
	assert.Contains(t, persisted.Finalizers, util.OpsManagerFinalizer)
}
