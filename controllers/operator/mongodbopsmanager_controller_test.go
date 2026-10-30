package operator

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"path"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/cache/informertest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	certmanagerv1 "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"
	cmmeta "github.com/cert-manager/cert-manager/pkg/apis/meta/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiErrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1"
	mdbv1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/mdb"
	"github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/mdbmulti"
	omv1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/om"
	"github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/status"
	userv1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/user"
	"github.com/mongodb/mongodb-kubernetes/controllers/om"
	"github.com/mongodb/mongodb-kubernetes/controllers/om/api"
	"github.com/mongodb/mongodb-kubernetes/controllers/om/apierror"
	"github.com/mongodb/mongodb-kubernetes/controllers/om/backup"
	"github.com/mongodb/mongodb-kubernetes/controllers/om/replicaset"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/agents"
	certspkg "github.com/mongodb/mongodb-kubernetes/controllers/operator/certs"
	operatorConstruct "github.com/mongodb/mongodb-kubernetes/controllers/operator/construct"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/construct/scalers"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/mock"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/project"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/secrets"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/watch"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/workflow"
	"github.com/mongodb/mongodb-kubernetes/pkg/automationconfig"
	"github.com/mongodb/mongodb-kubernetes/pkg/images"
	"github.com/mongodb/mongodb-kubernetes/pkg/kube"
	kubernetesClient "github.com/mongodb/mongodb-kubernetes/pkg/kube/client"
	"github.com/mongodb/mongodb-kubernetes/pkg/kube/configmap"
	"github.com/mongodb/mongodb-kubernetes/pkg/kube/secret"
	"github.com/mongodb/mongodb-kubernetes/pkg/multicluster"
	"github.com/mongodb/mongodb-kubernetes/pkg/statefulset"
	tlspkg "github.com/mongodb/mongodb-kubernetes/pkg/tls"
	"github.com/mongodb/mongodb-kubernetes/pkg/util"
	"github.com/mongodb/mongodb-kubernetes/pkg/util/architectures"
	"github.com/mongodb/mongodb-kubernetes/pkg/util/env"
)

func TestOpsManagerReconciler_watchedResources(t *testing.T) {
	ctx := context.Background()
	testOm := DefaultOpsManagerBuilder().Build()
	otherTestOm := DefaultOpsManagerBuilder().Build()
	otherTestOm.Name = "otherOM"

	otherTestOm.Spec.Backup.Enabled = true
	testOm.Spec.Backup.Enabled = true
	otherTestOm.Spec.Backup.OplogStoreConfigs = []omv1.DataStoreConfig{{MongoDBResourceRef: userv1.MongoDBResourceRef{Name: "oplog1"}}}
	testOm.Spec.Backup.OplogStoreConfigs = []omv1.DataStoreConfig{{MongoDBResourceRef: userv1.MongoDBResourceRef{Name: "oplog1"}}}

	omConnectionFactory := om.NewDefaultCachedOMConnectionFactory()
	reconciler, _, _ := defaultTestOmReconciler(ctx, t, nil, "", "", testOm, nil, omConnectionFactory, architectures.NonStatic)
	reconciler.watchMongoDBResourcesReferencedByBackup(ctx, testOm, zap.S())
	reconciler.watchMongoDBResourcesReferencedByBackup(ctx, otherTestOm, zap.S())

	key := watch.Object{
		ResourceType: watch.MongoDB,
		Resource: types.NamespacedName{
			Name:      "oplog1",
			Namespace: testOm.Namespace,
		},
	}

	// om watches oplog MDB resource
	assert.Contains(t, reconciler.resourceWatcher.GetWatchedResources(), key)
	assert.Contains(t, reconciler.resourceWatcher.GetWatchedResources()[key], mock.ObjectKeyFromApiObject(testOm))
	assert.Contains(t, reconciler.resourceWatcher.GetWatchedResources()[key], mock.ObjectKeyFromApiObject(otherTestOm))
}

func TestOpsManagerReconciler_ExternalAppDBRefMongoDBMultiClusterWatchesReferencedResource(t *testing.T) {
	ctx := context.Background()
	testOm := withExternalAppDBRef(DefaultOpsManagerBuilder().Build(), &omv1.ExternalAppDBRef{
		Name: "external-appdb",
		Kind: omv1.ExternalAppDBRefKindMongoDBMultiCluster,
	})

	omConnectionFactory := om.NewDefaultCachedOMConnectionFactory()
	reconciler, _, _ := defaultTestOmReconciler(ctx, t, nil, "", "", testOm, nil, omConnectionFactory, architectures.NonStatic)
	reconciler.configureWatchersForDynamicResources(ctx, testOm, zap.S())

	key := watch.Object{
		ResourceType: watch.MongoDBMultiCluster,
		Resource: types.NamespacedName{
			Name:      testOm.Spec.ExternalAppDBRef.Name,
			Namespace: testOm.Namespace,
		},
	}

	assert.Contains(t, reconciler.resourceWatcher.GetWatchedResources(), key)
	assert.Contains(t, reconciler.resourceWatcher.GetWatchedResources()[key], mock.ObjectKeyFromApiObject(testOm))
}

func TestOpsManagerReconciler_ExternalAppDBRefMongoDBMultiClusterEventHandlerRoutesOnlyWatchedObjects(t *testing.T) {
	ctx := context.Background()
	testOm := withExternalAppDBRef(DefaultOpsManagerBuilder().Build(), &omv1.ExternalAppDBRef{
		Name: "external-appdb",
		Kind: omv1.ExternalAppDBRefKindMongoDBMultiCluster,
	})

	omConnectionFactory := om.NewDefaultCachedOMConnectionFactory()
	reconciler, _, _ := defaultTestOmReconciler(ctx, t, nil, "", "", testOm, nil, omConnectionFactory, architectures.NonStatic)
	reconciler.configureWatchersForDynamicResources(ctx, testOm, zap.S())
	handler := watch.ResourcesHandler{ResourceType: watch.MongoDBMultiCluster, ResourceWatcher: reconciler.resourceWatcher}

	tests := []struct {
		name      string
		objectOld *mdbmulti.MongoDBMultiCluster
		objectNew *mdbmulti.MongoDBMultiCluster
		watched   bool
	}{
		{
			name: "referenced MongoDBMultiCluster spec change enqueues OM",
			objectOld: &mdbmulti.MongoDBMultiCluster{ObjectMeta: metav1.ObjectMeta{
				Name:      testOm.Spec.ExternalAppDBRef.Name,
				Namespace: testOm.Namespace,
			}},
			objectNew: &mdbmulti.MongoDBMultiCluster{ObjectMeta: metav1.ObjectMeta{
				Name:      testOm.Spec.ExternalAppDBRef.Name,
				Namespace: testOm.Namespace,
			}, Spec: mdbmulti.MongoDBMultiSpec{DbCommonSpec: mdbv1.DbCommonSpec{Version: "6.0.1"}}},
			watched: true,
		},
		{
			name: "unrelated MongoDBMultiCluster does not enqueue OM",
			objectOld: &mdbmulti.MongoDBMultiCluster{ObjectMeta: metav1.ObjectMeta{
				Name:      "other",
				Namespace: testOm.Namespace,
			}},
			objectNew: &mdbmulti.MongoDBMultiCluster{ObjectMeta: metav1.ObjectMeta{
				Name:      "other",
				Namespace: testOm.Namespace,
			}, Spec: mdbmulti.MongoDBMultiSpec{DbCommonSpec: mdbv1.DbCommonSpec{Version: "6.0.1"}}},
			watched: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			queue := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[reconcile.Request]())
			defer queue.ShutDown()

			handler.Update(ctx, event.TypedUpdateEvent[client.Object]{ObjectOld: tt.objectOld, ObjectNew: tt.objectNew}, queue)
			if !tt.watched {
				assert.Zero(t, queue.Len())
				return
			}

			req, shutdown := queue.Get()
			require.False(t, shutdown)
			assert.Equal(t, mock.ObjectKeyFromApiObject(testOm), req.NamespacedName)
			queue.Done(req)
			assert.Zero(t, queue.Len())
		})
	}
}

// TestOMTLSResourcesAreWatchedAndUnwatched verifies that TLS config map and secret are added to the internal
// map that allows to watch them for changes
func TestOMTLSResourcesAreWatchedAndUnwatched(t *testing.T) {
	ctx := context.Background()
	testOm := DefaultOpsManagerBuilder().SetBackup(omv1.MongoDBOpsManagerBackup{
		Enabled: true,
	}).SetAppDBTLSConfig(mdbv1.TLSConfig{
		Enabled: true,
		CA:      "custom-ca-appdb",
	}).SetTLSConfig(omv1.MongoDBOpsManagerTLS{
		SecretRef: omv1.TLSSecretRef{
			Name: "om-tls-secret",
		},
		CA: "custom-ca",
	}).
		AddOplogStoreConfig("oplog-store-2", "my-user", types.NamespacedName{Name: "config-0-mdb", Namespace: mock.TestNamespace}).
		AddBlockStoreConfig("block-store-config-0", "my-user", types.NamespacedName{Name: "config-0-mdb", Namespace: mock.TestNamespace}).
		Build()

	testOm.Spec.Backup.Encryption = &omv1.Encryption{
		Kmip: &omv1.KmipConfig{
			Server: v1.KmipServerConfig{
				CA:  "custom-kmip-ca",
				URL: "kmip:8080",
			},
		},
	}

	omConnectionFactory := om.NewDefaultCachedOMConnectionFactory()
	reconciler, client, _ := defaultTestOmReconciler(ctx, t, nil, "", "", testOm, nil, omConnectionFactory, architectures.NonStatic)
	addOMTLSResources(ctx, client, "om-tls-secret")
	addAppDBTLSResources(ctx, client, testOm.Spec.AppDB.GetTlsCertificatesSecretName())
	addKMIPTestResources(ctx, client, testOm, "test-mdb", "test-prefix")
	addOmCACm(ctx, t, testOm, reconciler)

	configureBackupResources(ctx, client, testOm)

	checkOMReconciliationSuccessful(ctx, t, reconciler, testOm, reconciler.client)

	ns := testOm.Namespace
	KmipCaKey := getWatch(ns, "custom-kmip-ca", watch.ConfigMap)
	omCAKey := getWatch(ns, "custom-ca", watch.ConfigMap)
	appDBCAKey := getWatch(ns, "custom-ca-appdb", watch.ConfigMap)
	KmipMongoDBKey := getWatch(ns, "test-prefix-test-mdb-kmip-client", watch.Secret)
	KmipMongoDBPasswordKey := getWatch(ns, "test-prefix-test-mdb-kmip-client-password", watch.Secret)
	omTLSSecretKey := getWatch(ns, "om-tls-secret", watch.Secret)
	appdbTLSecretCert := getWatch(ns, "test-om-db-cert", watch.Secret)

	expectedWatchedResources := []watch.Object{
		getWatch("testNS", "test-mdb", watch.MongoDB),
		getWatch(ns, "config-0-mdb", watch.MongoDB),
		KmipCaKey,
		omCAKey,
		appDBCAKey,
		KmipMongoDBKey,
		KmipMongoDBPasswordKey,
		omTLSSecretKey,
		appdbTLSecretCert,
	}

	var actual []watch.Object
	for obj := range reconciler.resourceWatcher.GetWatchedResources() {
		actual = append(actual, obj)
	}

	assert.ElementsMatch(t, expectedWatchedResources, actual)
	testOm.Spec.Security.TLS.SecretRef.Name = ""
	testOm.Spec.Backup.Enabled = false

	err := client.Update(ctx, testOm)
	assert.NoError(t, err)

	res, err := reconciler.Reconcile(ctx, requestFromObject(testOm))
	assert.Equal(t, reconcile.Result{RequeueAfter: util.TWENTY_FOUR_HOURS}, res)
	assert.NoError(t, err)
	require.NoError(t, client.Get(ctx, kube.ObjectKeyFromApiObject(testOm), testOm))

	assert.NotContains(t, reconciler.resourceWatcher.GetWatchedResources(), omTLSSecretKey)
	assert.NotContains(t, reconciler.resourceWatcher.GetWatchedResources(), omCAKey)
	assert.NotContains(t, reconciler.resourceWatcher.GetWatchedResources(), KmipMongoDBKey)
	assert.NotContains(t, reconciler.resourceWatcher.GetWatchedResources(), KmipMongoDBPasswordKey)
	assert.NotContains(t, reconciler.resourceWatcher.GetWatchedResources(), KmipCaKey)

	testOm.Spec.AppDB.Security.TLSConfig.Enabled = false
	testOm.Spec.Backup.Enabled = true
	testOm.Spec.Backup.Encryption.Kmip = nil
	err = client.Update(ctx, testOm)
	require.NoError(t, err)

	res, err = reconciler.Reconcile(ctx, requestFromObject(testOm))
	assert.Equal(t, reconcile.Result{RequeueAfter: util.TWENTY_FOUR_HOURS}, res)
	assert.NoError(t, err)
	require.NoError(t, client.Get(ctx, kube.ObjectKeyFromApiObject(testOm), testOm))

	assert.NotContains(t, reconciler.resourceWatcher.GetWatchedResources(), appDBCAKey)
	assert.NotContains(t, reconciler.resourceWatcher.GetWatchedResources(), appdbTLSecretCert)
	assert.NotContains(t, reconciler.resourceWatcher.GetWatchedResources(), KmipMongoDBKey)
	assert.NotContains(t, reconciler.resourceWatcher.GetWatchedResources(), KmipMongoDBPasswordKey)
	assert.NotContains(t, reconciler.resourceWatcher.GetWatchedResources(), KmipCaKey)
}

func TestOpsManagerManagedCAInputsAreWatchedAndUnwatched(t *testing.T) {
	tests := []struct {
		name         string
		kind         string
		resourceType watch.Type
		primary      bool
	}{
		{name: "primary ConfigMap", kind: "ConfigMap", resourceType: watch.ConfigMap, primary: true},
		{name: "primary Secret", kind: "Secret", resourceType: watch.Secret, primary: true},
		{name: "additional ConfigMap", kind: "ConfigMap", resourceType: watch.ConfigMap},
		{name: "additional Secret", kind: "Secret", resourceType: watch.Secret},
	}
	for _, tt := range tests {
		for _, externalAppDB := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/externalAppDB=%t", tt.name, externalAppDB), func(t *testing.T) {
				ctx := context.Background()
				testOm := DefaultOpsManagerBuilder().Build()
				if externalAppDB {
					testOm = withExternalAppDBRef(testOm, &omv1.ExternalAppDBRef{Name: "external-appdb", Kind: omv1.ExternalAppDBRefKindMongoDB})
				}
				ref := mdbv1.CARef{Name: "input-ca", Kind: tt.kind, Key: "ca.crt"}
				cfg := &omv1.ManagedCertificate{}
				if tt.primary {
					cfg.CA = &ref
				} else {
					cfg.AdditionalTrustedCAs = []mdbv1.CARef{ref, ref}
				}
				testOm.Spec.Security = &omv1.MongoDBOpsManagerSecurity{ManagedCertificate: cfg}
				reconciler, _, _ := defaultTestOmReconciler(ctx, t, nil, "", "", testOm, nil, om.NewDefaultCachedOMConnectionFactory(), architectures.NonStatic)
				reconciler.configureWatchersForDynamicResources(ctx, testOm, zap.S())
				reconciler.configureWatchersForDynamicResources(ctx, testOm, zap.S())

				key := getWatch(testOm.Namespace, "input-ca", tt.resourceType)
				require.Equal(t, []types.NamespacedName{testOm.ObjectKey()}, reconciler.resourceWatcher.GetWatchedResources()[key])
				assert.Contains(t, reconciler.resourceWatcher.GetWatchedResources(), getWatch(testOm.Namespace, testOm.TLSCertificateSecretName(), watch.Secret))
				assert.Contains(t, reconciler.resourceWatcher.GetWatchedResources(), getWatch(testOm.Namespace, testOm.GetOpsManagerCA(), watch.ConfigMap))

				var oldObject, newObject client.Object
				metadata := metav1.ObjectMeta{Name: "input-ca", Namespace: testOm.Namespace}
				if tt.resourceType == watch.Secret {
					oldObject = &corev1.Secret{ObjectMeta: metadata, Data: map[string][]byte{"ca.crt": []byte("old-ca")}}
					newObject = &corev1.Secret{ObjectMeta: metadata, Data: map[string][]byte{"ca.crt": []byte("new-ca")}}
				} else {
					oldObject = &corev1.ConfigMap{ObjectMeta: metadata, Data: map[string]string{"ca.crt": "old-ca"}}
					newObject = &corev1.ConfigMap{ObjectMeta: metadata, Data: map[string]string{"ca.crt": "new-ca"}}
				}
				handler := watch.ResourcesHandler{ResourceType: tt.resourceType, ResourceWatcher: reconciler.resourceWatcher}
				queue := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[reconcile.Request]())
				defer queue.ShutDown()
				handler.Update(ctx, event.TypedUpdateEvent[client.Object]{ObjectOld: oldObject, ObjectNew: newObject}, queue)
				require.Equal(t, 1, queue.Len())
				request, shutdown := queue.Get()
				require.False(t, shutdown)
				assert.Equal(t, testOm.ObjectKey(), request.NamespacedName)
				queue.Done(request)

				testOm.Spec.Security.ManagedCertificate = &omv1.ManagedCertificate{CertificateConfig: mdbv1.CertificateConfig{
					AdditionalTrustedCAs: []mdbv1.CARef{{Name: "replacement-ca", Kind: tt.kind, Key: "ca.crt"}},
				}}
				reconciler.configureWatchersForDynamicResources(ctx, testOm, zap.S())
				assert.NotContains(t, reconciler.resourceWatcher.GetWatchedResources(), key)
				replacementKey := getWatch(testOm.Namespace, "replacement-ca", tt.resourceType)
				require.Equal(t, []types.NamespacedName{testOm.ObjectKey()}, reconciler.resourceWatcher.GetWatchedResources()[replacementKey])
				handler.Update(ctx, event.TypedUpdateEvent[client.Object]{ObjectOld: oldObject, ObjectNew: newObject}, queue)
				assert.Zero(t, queue.Len())

				testOm.Spec.Security.ManagedCertificate = nil
				reconciler.configureWatchersForDynamicResources(ctx, testOm, zap.S())
				assert.NotContains(t, reconciler.resourceWatcher.GetWatchedResources(), replacementKey)
			})
		}
	}
}

func TestOpsManagerPrefixForTLSSecret(t *testing.T) {
	testOm := DefaultOpsManagerBuilder().SetBackup(omv1.MongoDBOpsManagerBackup{
		Enabled: false,
	}).SetTLSConfig(omv1.MongoDBOpsManagerTLS{
		CA: "custom-ca",
	}).Build()

	testOm.Spec.Security.CertificatesSecretsPrefix = "prefix"
	assert.Equal(t, fmt.Sprintf("prefix-%s-cert", testOm.Name), testOm.TLSCertificateSecretName())

	testOm.Spec.Security.TLS.SecretRef.Name = "om-tls-secret"
	assert.Equal(t, "om-tls-secret", testOm.TLSCertificateSecretName())
}

func TestOpsManagerReconciler_removeWatchedResources(t *testing.T) {
	ctx := context.Background()
	resourceName := "oplog1"
	testOm := DefaultOpsManagerBuilder().Build()
	testOm.Spec.Backup.Enabled = true
	testOm.Spec.Backup.OplogStoreConfigs = []omv1.DataStoreConfig{{MongoDBResourceRef: userv1.MongoDBResourceRef{Name: resourceName}}}

	omConnectionFactory := om.NewDefaultCachedOMConnectionFactory()
	reconciler, _, _ := defaultTestOmReconciler(ctx, t, nil, "", "", testOm, nil, omConnectionFactory, architectures.NonStatic)
	reconciler.watchMongoDBResourcesReferencedByBackup(ctx, testOm, zap.S())

	key := watch.Object{
		ResourceType: watch.MongoDB,
		Resource:     types.NamespacedName{Name: resourceName, Namespace: testOm.Namespace},
	}

	// om watches oplog MDB resource
	assert.Contains(t, reconciler.resourceWatcher.GetWatchedResources(), key)
	assert.Contains(t, reconciler.resourceWatcher.GetWatchedResources()[key], mock.ObjectKeyFromApiObject(testOm))

	// watched resources list is cleared when CR is deleted
	reconciler.OnDelete(ctx, testOm, zap.S())
	assert.Zero(t, len(reconciler.resourceWatcher.GetWatchedResources()))
}

// TestOpsManagerReconciler_OnDeleteClusterResourceCleanup verifies the DeleteAllOf behavior:
// - In single-cluster mode: DeleteAllOf should NOT be called (OwnerReferences handle cleanup)
// - In multi-cluster mode: DeleteAllOf SHOULD be called (can't use OwnerReferences cross-cluster)
func TestOpsManagerOnDelete_RemovesManagedCertificateObjects(t *testing.T) {
	ctx := context.Background()

	seed := func(t *testing.T, c client.Client, namespace, prefix string, deletedLabels, recreatedLabels, nameLabels map[string]string) {
		t.Helper()
		require.NoError(t, c.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: prefix + "-leaf", Namespace: namespace, Labels: deletedLabels}}))
		require.NoError(t, c.Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: prefix + "-ca", Namespace: namespace, Labels: deletedLabels}}))
		require.NoError(t, c.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: prefix + "-recreated", Namespace: namespace, Labels: recreatedLabels}}))
		require.NoError(t, c.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: prefix + "-named", Namespace: namespace, Labels: nameLabels}}))
		require.NoError(t, c.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: prefix + "-user", Namespace: namespace}}))
	}
	gone := func(t *testing.T, c client.Client, obj client.Object) {
		t.Helper()
		err := c.Get(ctx, client.ObjectKeyFromObject(obj), obj.DeepCopyObject().(client.Object))
		assert.True(t, apiErrors.IsNotFound(err), "%s/%s", obj.GetNamespace(), obj.GetName())
	}
	stays := func(t *testing.T, c client.Client, obj client.Object) {
		t.Helper()
		assert.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(obj), obj.DeepCopyObject().(client.Object)))
	}

	for _, tc := range []struct {
		name        string
		multi       bool
		managed     bool
		disabled    bool
		missingWest bool
	}{
		{name: "single-cluster managed app"},
		{name: "multi-cluster managed app", multi: true},
		{name: "multi-cluster skips an unreachable member", multi: true, missingWest: true},
		{name: "nothing managed", managed: false},
		{name: "reconciliation disabled", managed: true, multi: true, disabled: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "single-cluster managed app" || tc.name == "multi-cluster managed app" || tc.name == "multi-cluster skips an unreachable member" {
				tc.managed = true
			}
			omBuilder := DefaultOpsManagerBuilder().SetName("cleanup-om").SetNamespace(mock.TestNamespace)
			if tc.managed {
				omBuilder.SetTLSConfig(omv1.MongoDBOpsManagerTLS{})
			}
			var memberClustersMap map[string]client.Client
			if tc.multi {
				omBuilder.SetOpsManagerTopology(omv1.ClusterTopologyMultiCluster).
					SetOpsManagerClusterSpecList([]omv1.ClusterSpecOMItem{{ClusterName: "east", Members: 1}, {ClusterName: "west", Members: 1}})
				memberClustersMap = map[string]client.Client{}
			}
			opsManager := omBuilder.Build()
			if tc.managed {
				opsManager.Spec.Security = &omv1.MongoDBOpsManagerSecurity{ManagedCertificate: &omv1.ManagedCertificate{}}
			}
			opsManager.SetUID("deleted-uid")
			if tc.disabled {
				opsManager.Annotations = map[string]string{util.DisableReconciliationAnnotation: "true"}
			}

			deletedLabels := certspkg.ManagedCertificateOwnerLabels(opsManager)
			recreatedLabels := certspkg.ManagedCertificateOwnerLabels(&metav1.ObjectMeta{UID: "recreated-uid"})
			nameLabels := opsManager.GetOwnerLabels()

			centralBuilder := mock.NewEmptyFakeClientBuilder().WithObjects(opsManager.DeepCopy())
			central := centralBuilder.Build()
			seed(t, central, opsManager.Namespace, "central", deletedLabels, recreatedLabels, nameLabels)

			var east client.Client
			if tc.multi {
				east = mock.NewEmptyFakeClientBuilder().Build()
				seed(t, east, opsManager.Namespace, "east", deletedLabels, recreatedLabels, nameLabels)
				memberClustersMap["east"] = east
				if !tc.missingWest {
					memberClustersMap["west"] = mock.NewEmptyFakeClientBuilder().Build()
					seed(t, memberClustersMap["west"], opsManager.Namespace, "west", deletedLabels, recreatedLabels, nameLabels)
				}
			}

			reconciler := NewOpsManagerReconciler(ctx, kubernetesClient.NewClient(central), memberClustersMap, images.ImageUrls{}, "", "", architectures.NonStatic, "", "", corev1.PullNever, om.NewOpsManagerConnection, nil, nil)
			reconciler.OnDelete(ctx, opsManager, zap.S())

			centralLeaf := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "central-leaf", Namespace: opsManager.Namespace}}
			centralCA := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "central-ca", Namespace: opsManager.Namespace}}
			centralRecreated := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "central-recreated", Namespace: opsManager.Namespace}}
			centralNamed := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "central-named", Namespace: opsManager.Namespace}}
			centralUser := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "central-user", Namespace: opsManager.Namespace}}
			if tc.managed && !tc.disabled {
				gone(t, central, centralLeaf)
				gone(t, central, centralCA)
			} else {
				stays(t, central, centralLeaf)
				stays(t, central, centralCA)
			}
			stays(t, central, centralRecreated)
			stays(t, central, centralNamed)
			stays(t, central, centralUser)

			if !tc.multi {
				return
			}
			for clusterName, member := range memberClustersMap {
				leaf := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: clusterName + "-leaf", Namespace: opsManager.Namespace}}
				ca := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: clusterName + "-ca", Namespace: opsManager.Namespace}}
				if tc.managed && !tc.disabled {
					gone(t, member, leaf)
					gone(t, member, ca)
				} else {
					stays(t, member, leaf)
					stays(t, member, ca)
				}
				stays(t, member, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: clusterName + "-recreated", Namespace: opsManager.Namespace}})
			}
		})
	}
}

func TestOpsManagerOnDelete_AppDB(t *testing.T) {
	ctx := context.Background()

	t.Run("internal multi-cluster AppDB member copies are removed", func(t *testing.T) {
		opsManager := DefaultOpsManagerBuilder().
			SetName("cleanup-om").
			SetNamespace(mock.TestNamespace).
			SetOpsManagerTopology(omv1.ClusterTopologyMultiCluster).
			SetOpsManagerClusterSpecList([]omv1.ClusterSpecOMItem{{ClusterName: "east", Members: 1}}).
			Build()
		opsManager.Spec.AppDB.Topology = omv1.ClusterTopologyMultiCluster
		opsManager.Spec.AppDB.ClusterSpecList = mdbv1.ClusterSpecList{{ClusterName: "east", Members: 1}}
		opsManager.Spec.AppDB.Security = &mdbv1.Security{ManagedCertificate: &mdbv1.ManagedCertificate{}}
		opsManager.SetUID("deleted-uid")

		labels := certspkg.ManagedCertificateOwnerLabels(opsManager)
		pemName := opsManager.Spec.AppDB.Name() + "-managed-cert-pem"
		bundleName := opsManager.Spec.AppDB.Name() + "-managed-server-ca-bundle"
		east := mock.NewEmptyFakeClientBuilder().Build()
		require.NoError(t, east.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: pemName, Namespace: opsManager.Namespace, Labels: labels}}))
		require.NoError(t, east.Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: bundleName, Namespace: opsManager.Namespace, Labels: labels}}))
		require.NoError(t, east.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "recreated-pem", Namespace: opsManager.Namespace, Labels: certspkg.ManagedCertificateOwnerLabels(&metav1.ObjectMeta{UID: "recreated-uid"})}}))

		central := mock.NewEmptyFakeClientBuilder().WithObjects(opsManager.DeepCopy()).Build()
		reconciler := NewOpsManagerReconciler(ctx, kubernetesClient.NewClient(central), map[string]client.Client{"east": east}, images.ImageUrls{}, "", "", architectures.NonStatic, "", "", corev1.PullNever, om.NewOpsManagerConnection, nil, nil)
		reconciler.OnDelete(ctx, opsManager, zap.S())

		assert.True(t, apiErrors.IsNotFound(east.Get(ctx, kube.ObjectKey(opsManager.Namespace, pemName), &corev1.Secret{})))
		assert.True(t, apiErrors.IsNotFound(east.Get(ctx, kube.ObjectKey(opsManager.Namespace, bundleName), &corev1.ConfigMap{})))
		assert.NoError(t, east.Get(ctx, kube.ObjectKey(opsManager.Namespace, "recreated-pem"), &corev1.Secret{}))
	})

	t.Run("AppDB-only member cluster is swept", func(t *testing.T) {
		opsManager := DefaultOpsManagerBuilder().
			SetName("cleanup-om").
			SetNamespace(mock.TestNamespace).
			Build()
		opsManager.Spec.AppDB.Topology = omv1.ClusterTopologyMultiCluster
		opsManager.Spec.AppDB.ClusterSpecList = mdbv1.ClusterSpecList{{ClusterName: "appdb-east", Members: 1}}
		opsManager.Spec.AppDB.Security = &mdbv1.Security{ManagedCertificate: &mdbv1.ManagedCertificate{}}
		opsManager.SetUID("deleted-uid")

		labels := certspkg.ManagedCertificateOwnerLabels(opsManager)
		east := mock.NewEmptyFakeClientBuilder().Build()
		require.NoError(t, east.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "appdb-pem", Namespace: opsManager.Namespace, Labels: labels}}))
		central := mock.NewEmptyFakeClientBuilder().WithObjects(opsManager.DeepCopy()).Build()
		reconciler := NewOpsManagerReconciler(ctx, kubernetesClient.NewClient(central), map[string]client.Client{"appdb-east": east}, images.ImageUrls{}, "", "", architectures.NonStatic, "", "", corev1.PullNever, om.NewOpsManagerConnection, nil, nil)
		reconciler.OnDelete(ctx, opsManager, zap.S())

		assert.True(t, apiErrors.IsNotFound(east.Get(ctx, kube.ObjectKey(opsManager.Namespace, "appdb-pem"), &corev1.Secret{})))
	})

	t.Run("external AppDB certificates stay", func(t *testing.T) {
		opsManager := DefaultOpsManagerBuilder().SetName("cleanup-om").SetNamespace(mock.TestNamespace).Build()
		withExternalAppDBRef(opsManager, &omv1.ExternalAppDBRef{Name: "external-appdb", Kind: omv1.ExternalAppDBRefKindMongoDB})
		opsManager.Spec.Security = nil
		opsManager.SetUID("deleted-uid")

		databaseLabels := certspkg.ManagedCertificateOwnerLabels(&metav1.ObjectMeta{UID: "database-uid"})
		opsManagerLabels := certspkg.ManagedCertificateOwnerLabels(opsManager)
		central := mock.NewEmptyFakeClientBuilder().WithObjects(
			opsManager.DeepCopy(),
			&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "external-appdb-cert", Namespace: opsManager.Namespace, Labels: databaseLabels}},
			&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "om-uid-secret", Namespace: opsManager.Namespace, Labels: opsManagerLabels}},
		).Build()
		reconciler := NewOpsManagerReconciler(ctx, kubernetesClient.NewClient(central), nil, images.ImageUrls{}, "", "", architectures.NonStatic, "", "", corev1.PullNever, om.NewOpsManagerConnection, nil, nil)
		reconciler.OnDelete(ctx, opsManager, zap.S())

		assert.NoError(t, central.Get(ctx, kube.ObjectKey(opsManager.Namespace, "external-appdb-cert"), &corev1.Secret{}))
		assert.NoError(t, central.Get(ctx, kube.ObjectKey(opsManager.Namespace, "om-uid-secret"), &corev1.Secret{}),
			"neither the app nor backup is managed, so an Ops Manager UID label is not swept")
	})
}

func TestOpsManagerReconciler_OnDeleteClusterResourceCleanup(t *testing.T) {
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

			// Create fake client with interceptor that tracks DeleteAllOf calls
			deleteAllOfInterceptor := func(ctx context.Context, client client.WithWatch, obj client.Object, opts ...client.DeleteAllOfOption) error {
				deleteAllOfCallCount++
				return nil
			}

			if tc.isMultiCluster {
				omBuilder.SetOpsManagerTopology(omv1.ClusterTopologyMultiCluster).
					SetOpsManagerClusterSpecList(tc.clusterSpecItems)
				memberClustersMap = make(map[string]client.Client)
				for _, clusterSpec := range tc.clusterSpecItems {
					memberFakeClientBuilder := mock.NewEmptyFakeClientBuilder()
					memberFakeClientBuilder.WithInterceptorFuncs(interceptor.Funcs{
						Get:         mock.GetFakeClientInterceptorGetFunc(omConnectionFactory, true, true),
						DeleteAllOf: deleteAllOfInterceptor,
					})
					memberClustersMap[clusterSpec.ClusterName] = memberFakeClientBuilder.Build()
				}
			}

			testOm := omBuilder.Build()
			assert.Equal(t, tc.isMultiCluster, testOm.Spec.IsMultiCluster(), "topology mismatch")

			fakeClientBuilder := mock.NewEmptyFakeClientBuilder()
			fakeClientBuilder.WithObjects(testOm.DeepCopy())
			fakeClientBuilder.WithInterceptorFuncs(interceptor.Funcs{
				Get:         mock.GetFakeClientInterceptorGetFunc(omConnectionFactory, true, true),
				DeleteAllOf: deleteAllOfInterceptor,
			})
			kubeClient := kubernetesClient.NewClient(fakeClientBuilder.Build())

			reconciler := NewOpsManagerReconciler(ctx, kubeClient, memberClustersMap, images.ImageUrls{}, "", "", architectures.NonStatic, "", "", corev1.PullNever, omConnectionFactory.GetConnectionFunc, &MockedInitializer{expectedOmURL: testOm.CentralURL(), t: t}, func(baseUrl string, user string, publicApiKey string, ca *string) api.OpsManagerAdmin {
				return api.NewMockedAdminProvider(baseUrl, user, publicApiKey, true).(*api.MockedOmAdmin)
			})

			reconciler.OnDelete(ctx, testOm, zap.S())

			if tc.isMultiCluster {
				assert.Greater(t, deleteAllOfCallCount, 0, "DeleteAllOf should be called in multi-cluster mode")
			} else {
				assert.Equal(t, 0, deleteAllOfCallCount, "DeleteAllOf should not be called in single-cluster mode; cleanup relies on OwnerReferences")
			}
		})
	}
}

func resetCurrMockedAdmin(t *testing.T) {
	t.Helper()
	previousAdmin := api.CurrMockedAdmin
	api.CurrMockedAdmin = nil
	t.Cleanup(func() { api.CurrMockedAdmin = previousAdmin })
}

func TestOpsManagerReconciler_prepareOpsManager(t *testing.T) {
	ctx := context.Background()
	resetCurrMockedAdmin(t)
	testOm := DefaultOpsManagerBuilder().Build()
	omConnectionFactory := om.NewDefaultCachedOMConnectionFactory()
	reconciler, client, initializer := defaultTestOmReconciler(ctx, t, nil, "", "", testOm, nil, omConnectionFactory, architectures.NonStatic)

	reconcileStatus, _ := reconciler.prepareOpsManager(ctx, testOm, testOm.CentralURL(), zap.S())

	assert.Equal(t, workflow.OK(), reconcileStatus)
	assert.Equal(t, "jane.doe@g.com", api.CurrMockedAdmin.PublicKey)

	// the user "created" in Ops Manager
	assert.Len(t, initializer.currentUsers, 1)
	assert.Equal(t, "Jane", initializer.currentUsers[0].FirstName)
	assert.Equal(t, "Doe", initializer.currentUsers[0].LastName)
	assert.Equal(t, "pwd", initializer.currentUsers[0].Password)
	assert.Equal(t, "jane.doe@g.com", initializer.currentUsers[0].Username)

	// One secret was created by the user, another one - by the Operator for the user public key
	assert.Len(t, mock.GetMapForObject(client, &corev1.Secret{}), 2)
	expectedSecretData := map[string]string{"publicKey": "jane.doe@g.com", "privateKey": "jane.doe@g.com-key"}

	APIKeySecretName, err := testOm.APIKeySecretName(ctx, secrets.SecretClient{KubeClient: client}, "")
	assert.NoError(t, err)

	existingSecretData, _ := secret.ReadStringData(ctx, client, kube.ObjectKey(OperatorNamespace, APIKeySecretName))
	assert.Equal(t, expectedSecretData, existingSecretData)
}

func TestOpsManagerReconcilerPrepareOpsManagerWithTLS(t *testing.T) {
	ctx := context.Background()
	testOm := DefaultOpsManagerBuilder().SetTLSConfig(omv1.MongoDBOpsManagerTLS{
		SecretRef: omv1.TLSSecretRef{
			Name: "om-tls-secret",
		},
		CA: "custom-ca",
	}).Build()

	omConnectionFactory := om.NewDefaultCachedOMConnectionFactory()
	reconciler, _, initializer := defaultTestOmReconciler(ctx, t, nil, "", "", testOm, nil, omConnectionFactory, architectures.NonStatic)
	initializer.expectedCaContent = new("abc")

	addOmCACm(ctx, t, testOm, reconciler)

	reconcileStatus, _ := reconciler.prepareOpsManager(ctx, testOm, testOm.CentralURL(), zap.S())

	assert.Equal(t, workflow.OK(), reconcileStatus)
}

func TestOpsManagerReconcilePrepareOpsManagerWithTLSHostCA(t *testing.T) {
	ctx := context.Background()
	testOm := DefaultOpsManagerBuilder().SetTLSConfig(omv1.MongoDBOpsManagerTLS{
		SecretRef: omv1.TLSSecretRef{
			Name: "om-tls-secret",
		},
	}).Build()

	omConnectionFactory := om.NewDefaultCachedOMConnectionFactory()
	reconciler, _, _ := defaultTestOmReconciler(ctx, t, nil, "", "", testOm, nil, omConnectionFactory, architectures.NonStatic)
	reconcileStatus, _ := reconciler.prepareOpsManager(ctx, testOm, testOm.CentralURL(), zap.S())

	assert.Equal(t, workflow.OK(), reconcileStatus)
}

func addOmCACm(ctx context.Context, t *testing.T, testOm *omv1.MongoDBOpsManager, reconciler *OpsManagerReconciler) {
	cm := configmap.Builder().
		SetName(testOm.GetOpsManagerCA()).
		SetNamespace(testOm.Namespace).
		SetData(map[string]string{"mms-ca.crt": "abc"}).
		SetOwnerReferences(kube.BaseOwnerReference(testOm)).
		Build()
	assert.NoError(t, reconciler.client.CreateConfigMap(ctx, cm))
}

// TestOpsManagerReconciler_prepareOpsManagerTwoCalls checks that second call to 'prepareOpsManager' doesn't call
// OM api to create a user as the API secret already exists
func TestOpsManagerReconciler_prepareOpsManagerTwoCalls(t *testing.T) {
	ctx := context.Background()
	resetCurrMockedAdmin(t)
	testOm := DefaultOpsManagerBuilder().Build()
	omConnectionFactory := om.NewDefaultCachedOMConnectionFactory()
	reconciler, client, initializer := defaultTestOmReconciler(ctx, t, nil, "", "", testOm, nil, omConnectionFactory, architectures.NonStatic)

	reconciler.prepareOpsManager(ctx, testOm, testOm.CentralURL(), zap.S())

	APIKeySecretName, err := testOm.APIKeySecretName(ctx, secrets.SecretClient{KubeClient: client}, "")
	assert.NoError(t, err)

	// let's "update" the user admin secret - this must not affect anything
	s, _ := client.GetSecret(ctx, kube.ObjectKey(OperatorNamespace, APIKeySecretName))
	s.Data["Username"] = []byte("this-is-not-expected@g.com")
	err = client.UpdateSecret(ctx, s)
	assert.NoError(t, err)

	// second call is ok - we just don't create the admin user in OM and don't add new secrets
	reconcileStatus, _ := reconciler.prepareOpsManager(ctx, testOm, testOm.CentralURL(), zap.S())
	assert.Equal(t, workflow.OK(), reconcileStatus)
	assert.Equal(t, "jane.doe@g.com-key", api.CurrMockedAdmin.PrivateKey)

	// the call to the api didn't happen
	assert.Equal(t, 1, initializer.numberOfCalls)
	assert.Len(t, initializer.currentUsers, 1)
	assert.Equal(t, "jane.doe@g.com", initializer.currentUsers[0].Username)

	assert.Len(t, mock.GetMapForObject(client, &corev1.Secret{}), 2)

	data, _ := secret.ReadStringData(ctx, client, kube.ObjectKey(OperatorNamespace, APIKeySecretName))
	assert.Equal(t, "jane.doe@g.com", data["publicKey"])
}

// TestOpsManagerReconciler_prepareOpsManagerDuplicatedUser checks that if the public API key secret is removed by the
// user - the Operator will try to create a user again and this will result in UserAlreadyExists error
func TestOpsManagerReconciler_prepareOpsManagerDuplicatedUser(t *testing.T) {
	ctx := context.Background()
	resetCurrMockedAdmin(t)
	testOm := DefaultOpsManagerBuilder().Build()
	omConnectionFactory := om.NewDefaultCachedOMConnectionFactory()
	reconciler, client, initializer := defaultTestOmReconciler(ctx, t, nil, "", "", testOm, nil, omConnectionFactory, architectures.NonStatic)

	reconciler.prepareOpsManager(ctx, testOm, testOm.CentralURL(), zap.S())

	APIKeySecretName, err := testOm.APIKeySecretName(ctx, secrets.SecretClient{KubeClient: client}, "")
	assert.NoError(t, err)

	// for some reason the admin removed the public Api key secret so the call will be done to OM to create a user -
	// it will fail as the user already exists
	_ = client.Delete(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: OperatorNamespace, Name: APIKeySecretName},
	})

	reconcileStatus, admin := reconciler.prepareOpsManager(ctx, testOm, testOm.CentralURL(), zap.S())
	assert.Equal(t, status.PhaseFailed, reconcileStatus.Phase())

	option, exists := status.GetOption(reconcileStatus.StatusOptions(), status.MessageOption{})
	assert.True(t, exists)
	assert.Contains(t, option.(status.MessageOption).Message, "USER_ALREADY_EXISTS")
	reconcileStatus.StatusOptions()
	assert.Nil(t, admin)

	// the call to the api happened, but the user wasn't added
	assert.Equal(t, 2, initializer.numberOfCalls)
	assert.Len(t, initializer.currentUsers, 1)
	assert.Equal(t, "jane.doe@g.com", initializer.currentUsers[0].Username)

	// api secret wasn't created
	assert.Len(t, mock.GetMapForObject(client, &corev1.Secret{}), 1)

	assert.NotContains(t, mock.GetMapForObject(client, &corev1.Secret{}), kube.ObjectKey(OperatorNamespace, APIKeySecretName))
}

func TestOpsManagerGeneratesAppDBPassword_IfNotProvided(t *testing.T) {
	ctx := context.Background()

	testOm := DefaultOpsManagerBuilder().Build()
	kubeManager, omConnectionFactory := mock.NewDefaultFakeClient(testOm)
	appDBReconciler, err := newAppDbReconciler(ctx, kubeManager, testOm, omConnectionFactory.GetConnectionFunc, zap.S())
	require.NoError(t, err)

	password, err := appDBReconciler.ensureAppDbPassword(ctx, testOm, zap.S())
	assert.NoError(t, err)
	assert.Len(t, password, 12, "auto generated password should have a size of 12")
}

func TestEnsureAppDbPassword_ErrorWhenPasswordSecretKeyRefNotFound(t *testing.T) {
	ctx := context.Background()
	testOm := DefaultOpsManagerBuilder().SetAppDBPassword("my-secret", "password").Build()
	kubeManager, omConnectionFactory := mock.NewDefaultFakeClient(testOm)
	appDBReconciler, err := newAppDbReconciler(ctx, kubeManager, testOm, omConnectionFactory.GetConnectionFunc, zap.S())
	require.NoError(t, err)

	password, err := appDBReconciler.ensureAppDbPassword(ctx, testOm, zap.S())

	assert.Error(t, err)
	assert.Empty(t, password)
	assert.Contains(t, err.Error(), "my-secret")
	assert.Contains(t, err.Error(), "does not exist")
}

func TestOpsManagerUsersPassword_SpecifiedInSpec(t *testing.T) {
	ctx := context.Background()
	testOm := DefaultOpsManagerBuilder().SetAppDBPassword("my-secret", "password").Build()
	omConnectionFactory := om.NewDefaultCachedOMConnectionFactory()
	_, client, _ := defaultTestOmReconciler(ctx, t, nil, "", "", testOm, nil, omConnectionFactory, architectures.NonStatic)

	s := corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: testOm.Spec.AppDB.PasswordSecretKeyRef.Name, Namespace: testOm.Namespace},
		Data: map[string][]byte{
			testOm.Spec.AppDB.PasswordSecretKeyRef.Key: []byte("my-password"), // create the secret with the password
		},
	}
	err := client.CreateSecret(ctx, s)

	require.NoError(t, err)
	err = client.UpdateSecret(ctx, s)

	require.NoError(t, err)

	appDBReconciler, err := newAppDbReconciler(ctx, client, testOm, omConnectionFactory.GetConnectionFunc, zap.S())
	require.NoError(t, err)
	password, err := appDBReconciler.ensureAppDbPassword(ctx, testOm, zap.S())

	assert.NoError(t, err)
	assert.Equal(t, password, "my-password", "the password specified by the SecretRef should have been returned when specified")
}

func TestBackupStatefulSetIsNotRemoved_WhenDisabled(t *testing.T) {
	ctx := context.Background()
	testOm := DefaultOpsManagerBuilder().SetBackup(omv1.MongoDBOpsManagerBackup{
		Enabled: true,
	}).Build()
	omConnectionFactory := om.NewDefaultCachedOMConnectionFactory()
	reconciler, client, _ := defaultTestOmReconciler(ctx, t, nil, "", "", testOm, nil, omConnectionFactory, architectures.NonStatic)

	checkOMReconciliationInvalid(ctx, t, reconciler, testOm, client)

	backupSts := appsv1.StatefulSet{}
	err := client.Get(ctx, kube.ObjectKey(testOm.Namespace, testOm.BackupDaemonStatefulSetName()), &backupSts)
	assert.NoError(t, err, "Backup StatefulSet should have been created when backup is enabled")

	testOm.Spec.Backup.Enabled = false
	err = client.Update(ctx, testOm)
	assert.NoError(t, err)

	res, err := reconciler.Reconcile(ctx, requestFromObject(testOm))
	assert.Equal(t, reconcile.Result{RequeueAfter: util.TWENTY_FOUR_HOURS}, res)
	assert.NoError(t, err)
	require.NoError(t, client.Get(ctx, kube.ObjectKeyFromApiObject(testOm), testOm))

	backupSts = appsv1.StatefulSet{}
	err = client.Get(ctx, kube.ObjectKey(testOm.Namespace, testOm.BackupDaemonStatefulSetName()), &backupSts)
	assert.NoError(t, err, "Backup StatefulSet should not be removed when backup is disabled")
}

func TestOpsManagerLicenseFailureDoesNotBlockBackupDaemon(t *testing.T) {
	ctx := context.Background()
	testOm := DefaultOpsManagerBuilder().SetBackup(omv1.MongoDBOpsManagerBackup{
		Enabled: true,
	}).
		AddOplogStoreConfig("oplog-store", "my-user", types.NamespacedName{Name: "config-0-mdb", Namespace: mock.TestNamespace}).
		AddBlockStoreConfig("block-store", "my-user", types.NamespacedName{Name: "config-0-mdb", Namespace: mock.TestNamespace}).
		Build()
	testOm.Spec.License = &omv1.MongoDBOpsManagerLicense{
		SecretRef: &omv1.SecretRef{Name: "om-license"},
	}
	licenseSecret := licenseSecretFor(testOm, "om-license", "license", licenseArtifactJSON("art-1"))

	api.CurrMockedAdmin = api.NewMockedAdminProvider(testOm.CentralURL(), "jane.doe@g.com", "jane.doe@g.com-key", true).(*api.MockedOmAdmin)
	api.CurrMockedAdmin.LicenseInstallErr = assert.AnError
	t.Cleanup(func() { api.CurrMockedAdmin = nil })

	omConnectionFactory := om.NewDefaultCachedOMConnectionFactory()
	reconciler, client, _ := defaultTestOmReconciler(ctx, t, nil, "", "", testOm, nil, omConnectionFactory, architectures.NonStatic)
	require.NoError(t, client.Create(ctx, &licenseSecret))
	configureBackupResources(ctx, client, testOm)

	var result reconcile.Result
	for range 5 {
		var err error
		result, err = reconciler.Reconcile(ctx, requestFromObject(testOm))
		require.NoError(t, err)
		if result.RequeueAfter == 10*time.Second {
			break
		}
	}
	assert.Equal(t, 10*time.Second, result.RequeueAfter)

	backupStatefulSet := &appsv1.StatefulSet{}
	require.NoError(t, client.Get(ctx, kube.ObjectKey(testOm.Namespace, testOm.BackupDaemonStatefulSetName()), backupStatefulSet))

	require.NoError(t, client.Get(ctx, kube.ObjectKeyFromApiObject(testOm), testOm))
	licenseCondition := meta.FindStatusCondition(testOm.Status.OpsManagerStatus.Conditions, status.ConditionOperatorManagedLicense)
	require.NotNil(t, licenseCondition)
	assert.Equal(t, metav1.ConditionFalse, licenseCondition.Status)
	assert.Equal(t, status.ReasonLicenseFailed, licenseCondition.Reason)
}

func TestOpsManagerReleaseWithoutTheLicenseSecretIsReportedOnce(t *testing.T) {
	ctx := context.Background()
	testOm, reconciler, kubeClient := newLicensedOpsManager(ctx, t)

	require.NoError(t, kubeClient.Delete(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: testOm.Namespace, Name: "om-license"}}))
	testOm.Spec.License.SecretRef = nil
	require.NoError(t, kubeClient.Update(ctx, testOm))

	// The operator can't identify the license it installed, so it reports that and stops tracking it.
	result, err := reconciler.Reconcile(ctx, requestFromObject(testOm))
	require.NoError(t, err)
	assert.Equal(t, 10*time.Second, result.RequeueAfter)
	require.NoError(t, kubeClient.Get(ctx, kube.ObjectKeyFromApiObject(testOm), testOm))
	assertOperatorManagedLicense(t, testOm, status.ReasonLicenseFailed)
	lastInstallSecretRef, err := reconciler.readLicenseSecretRef(ctx, testOm)
	require.NoError(t, err)
	assert.Empty(t, lastInstallSecretRef)

	// The requeued reconcile succeeds without releasing anything, and Ops Manager keeps the license.
	result, err = reconciler.Reconcile(ctx, requestFromObject(testOm))
	require.NoError(t, err)
	assert.Equal(t, util.TWENTY_FOUR_HOURS, result.RequeueAfter)
	require.NoError(t, kubeClient.Get(ctx, kube.ObjectKeyFromApiObject(testOm), testOm))
	assertOperatorManagedLicense(t, testOm, status.ReasonLicenseNotProvided)
	assert.NotContains(t, testOm.Finalizers, util.OpsManagerLicenseFinalizer)
	assert.Empty(t, api.CurrMockedAdmin.ReleasedIDs)
}

func TestOpsManagerDeletionWithoutTheLicenseSecretWaitsForIt(t *testing.T) {
	ctx := context.Background()
	testOm, reconciler, kubeClient := newLicensedOpsManager(ctx, t)

	licenseSecret := licenseSecretFor(testOm, "om-license", util.DefaultOpsManagerLicenseKey, licenseArtifactJSON("art-1"))
	require.NoError(t, kubeClient.Delete(ctx, &licenseSecret))
	require.NoError(t, kubeClient.Delete(ctx, testOm))

	// Without the Secret the operator can't identify the license, so the finalizer holds the deletion.
	for range 2 {
		_, err := reconciler.Reconcile(ctx, requestFromObject(testOm))
		require.NoError(t, err)
		require.NoError(t, kubeClient.Get(ctx, kube.ObjectKeyFromApiObject(testOm), testOm))
		assert.Contains(t, testOm.Finalizers, util.OpsManagerLicenseFinalizer)
		assertOperatorManagedLicense(t, testOm, status.ReasonLicenseFailed)
	}
	assert.Empty(t, api.CurrMockedAdmin.ReleasedIDs)

	// Restoring the Secret lets the operator release the license and finish the deletion.
	licenseSecret.ResourceVersion = ""
	require.NoError(t, kubeClient.Create(ctx, &licenseSecret))
	_, err := reconciler.Reconcile(ctx, requestFromObject(testOm))
	require.NoError(t, err)
	assert.Equal(t, []string{"art-1"}, api.CurrMockedAdmin.ReleasedIDs)
	err = kubeClient.Get(ctx, kube.ObjectKeyFromApiObject(testOm), testOm)
	assert.True(t, apiErrors.IsNotFound(err))
}

// newLicensedOpsManager reconciles an Ops Manager until it holds the license from the om-license Secret.
func newLicensedOpsManager(ctx context.Context, t *testing.T) (*omv1.MongoDBOpsManager, *OpsManagerReconciler, kubernetesClient.Client) {
	t.Helper()
	testOm := DefaultOpsManagerBuilder().SetBackup(omv1.MongoDBOpsManagerBackup{Enabled: false}).Build()
	testOm.Spec.License = &omv1.MongoDBOpsManagerLicense{
		SecretRef: &omv1.SecretRef{Name: "om-license"},
	}
	licenseSecret := licenseSecretFor(testOm, "om-license", util.DefaultOpsManagerLicenseKey, licenseArtifactJSON("art-1"))

	api.CurrMockedAdmin = api.NewMockedAdminProvider(testOm.CentralURL(), "jane.doe@g.com", "jane.doe@g.com-key", true).(*api.MockedOmAdmin)
	api.CurrMockedAdmin.LicenseState = licensedView("LICENSED")
	t.Cleanup(func() { api.CurrMockedAdmin = nil })

	omConnectionFactory := om.NewDefaultCachedOMConnectionFactory()
	reconciler, kubeClient, _ := defaultTestOmReconciler(ctx, t, nil, "", "", testOm, nil, omConnectionFactory, architectures.NonStatic)
	require.NoError(t, kubeClient.Create(ctx, &licenseSecret))

	checkOMReconciliationSuccessful(ctx, t, reconciler, testOm, kubeClient)
	assertOperatorManagedLicense(t, testOm, status.ReasonLicenseManaged)
	require.Contains(t, testOm.Finalizers, util.OpsManagerLicenseFinalizer)
	lastInstallSecretRef, err := reconciler.readLicenseSecretRef(ctx, testOm)
	require.NoError(t, err)
	require.Equal(t, "om-license", lastInstallSecretRef)
	return testOm, reconciler, kubeClient
}

func assertOperatorManagedLicense(t *testing.T, opsManager *omv1.MongoDBOpsManager, reason string) {
	t.Helper()
	condition := meta.FindStatusCondition(opsManager.Status.OpsManagerStatus.Conditions, status.ConditionOperatorManagedLicense)
	require.NotNil(t, condition)
	assert.Equal(t, reason, condition.Reason)
}

func TestOpsManagerPodTemplateSpec_IsAnnotatedWithHash(t *testing.T) {
	ctx := context.Background()
	testOm := DefaultOpsManagerBuilder().SetBackup(omv1.MongoDBOpsManagerBackup{
		Enabled: false,
	}).Build()
	omConnectionFactory := om.NewDefaultCachedOMConnectionFactory()
	reconciler, client, _ := defaultTestOmReconciler(ctx, t, nil, "", "", testOm, nil, omConnectionFactory, architectures.NonStatic)

	s := secret.Builder().
		SetName(testOm.Spec.AppDB.GetOpsManagerUserPasswordSecretName()).
		SetNamespace(testOm.Namespace).
		SetOwnerReferences(kube.BaseOwnerReference(testOm)).
		SetByteData(map[string][]byte{
			"password": []byte("password"),
		}).Build()

	err := reconciler.client.CreateSecret(ctx, s)
	assert.NoError(t, err)

	checkOMReconciliationSuccessful(ctx, t, reconciler, testOm, reconciler.client)

	connectionString, err := secret.ReadKey(ctx, reconciler.client, util.AppDbConnectionStringKey, kube.ObjectKey(testOm.Namespace, testOm.AppDBMongoConnectionStringSecretName()))
	assert.NoError(t, err)
	assert.NotEmpty(t, connectionString)

	sts := appsv1.StatefulSet{}
	err = client.Get(ctx, kube.ObjectKey(testOm.Namespace, testOm.Name), &sts)
	assert.NoError(t, err)

	podTemplate := sts.Spec.Template

	assert.Contains(t, podTemplate.Annotations, "connectionStringHash")
	assert.NotContains(t, podTemplate.Annotations, operatorConstruct.AppDBCABundleHashAnnotation,
		"without operator-managed AppDB certificates the pod template must not carry the AppDB CA bundle hash")
	assert.Equal(t, podTemplate.Annotations["connectionStringHash"], hashConnectionString(buildMongoConnectionUrl(testOm, "password", nil)))
	testOm.Spec.AppDB.Members = 5
	assert.NotEqual(t, podTemplate.Annotations["connectionStringHash"], hashConnectionString(buildMongoConnectionUrl(testOm, "password", nil)),
		"Changing the number of members should result in a different Connection String and different hash")
	testOm.Spec.AppDB.Members = 3
	testOm.Spec.AppDB.Version = "4.2.0"
	assert.Equal(t, podTemplate.Annotations["connectionStringHash"], hashConnectionString(buildMongoConnectionUrl(testOm, "password", nil)),
		"Changing version should not change connection string and so the hash should stay the same")
}

func TestOpsManagerReconcileContainerImages(t *testing.T) {
	initOpsManagerRelatedImageEnv := fmt.Sprintf("RELATED_IMAGE_%s_1_2_3", util.InitOpsManagerImageUrl)
	opsManagerRelatedImageEnv := fmt.Sprintf("RELATED_IMAGE_%s_8_0_0", util.OpsManagerImageUrl)
	mongodbRelatedImageEnv := fmt.Sprintf("RELATED_IMAGE_%s_8_0_0", util.MongodbImageEnv)
	initDatabaseRelatedImageEnv := fmt.Sprintf("RELATED_IMAGE_%s_3_4_5", util.InitDatabaseImageUrlEnv)

	imageUrlsMock := images.ImageUrls{
		// Ops manager & backup daemon images
		initOpsManagerRelatedImageEnv: "quay.io/mongodb/mongodb-kubernetes-init-ops-manager:@sha256:MONGODB_INIT_OPS_MANAGER",
		opsManagerRelatedImageEnv:     "quay.io/mongodb/mongodb-enterprise-ops-manager:@sha256:MONGODB_OPS_MANAGER",

		// AppDB images
		util.AgentImageEnv:          "quay.io/mongodb/mongodb-agent@sha256:AGENT_SHA",
		mongodbRelatedImageEnv:      "quay.io/mongodb/mongodb-enterprise-appdb-database-ubi@sha256:MONGODB_SHA",
		initDatabaseRelatedImageEnv: "quay.io/mongodb/mongodb-kubernetes-init-database@sha256:INIT_DATABASE_SHA",
	}

	ctx := context.Background()
	testOm := DefaultOpsManagerBuilder().
		SetVersion("8.0.0").
		SetAppDbVersion("8.0.0").
		AddOplogStoreConfig("oplog-store-2", "my-user", types.NamespacedName{Name: "config-0-mdb", Namespace: mock.TestNamespace}).
		AddBlockStoreConfig("block-store-config-0", "my-user", types.NamespacedName{Name: "config-0-mdb", Namespace: mock.TestNamespace}).
		Build()

	omConnectionFactory := om.NewDefaultCachedOMConnectionFactory()
	reconciler, client, _ := defaultTestOmReconciler(ctx, t, imageUrlsMock, "3.4.5", "1.2.3", testOm, nil, omConnectionFactory, architectures.NonStatic)
	configureBackupResources(ctx, client, testOm)

	checkOMReconciliationSuccessful(ctx, t, reconciler, testOm, reconciler.client)

	for stsAlias, stsName := range map[string]string{
		"opsManagerSts": testOm.Name,
		"backupSts":     testOm.BackupDaemonStatefulSetName(),
	} {
		t.Run(stsAlias, func(t *testing.T) {
			sts := appsv1.StatefulSet{}
			err := client.Get(ctx, kube.ObjectKey(testOm.Namespace, stsName), &sts)
			require.NoError(t, err)

			require.Len(t, sts.Spec.Template.Spec.InitContainers, 1)
			require.Len(t, sts.Spec.Template.Spec.Containers, 1)

			assert.Equal(t, "quay.io/mongodb/mongodb-kubernetes-init-ops-manager:@sha256:MONGODB_INIT_OPS_MANAGER", sts.Spec.Template.Spec.InitContainers[0].Image)
			assert.Equal(t, "quay.io/mongodb/mongodb-enterprise-ops-manager:@sha256:MONGODB_OPS_MANAGER", sts.Spec.Template.Spec.Containers[0].Image)
		})
	}

	appDBSts := appsv1.StatefulSet{}
	err := client.Get(ctx, kube.ObjectKey(testOm.Namespace, testOm.Spec.AppDB.Name()), &appDBSts)
	require.NoError(t, err)

	require.Len(t, appDBSts.Spec.Template.Spec.InitContainers, 1)
	require.Len(t, appDBSts.Spec.Template.Spec.Containers, 2)

	assert.Equal(t, "quay.io/mongodb/mongodb-kubernetes-init-database@sha256:INIT_DATABASE_SHA", appDBSts.Spec.Template.Spec.InitContainers[0].Image)
	assert.Equal(t, "quay.io/mongodb/mongodb-agent@sha256:AGENT_SHA", appDBSts.Spec.Template.Spec.Containers[0].Image)
	assert.Equal(t, "quay.io/mongodb/mongodb-enterprise-appdb-database-ubi@sha256:MONGODB_SHA", appDBSts.Spec.Template.Spec.Containers[1].Image)
}

func TestOpsManagerReconcileContainerImagesWithStaticArchitecture(t *testing.T) {
	opsManagerRelatedImageEnv := fmt.Sprintf("RELATED_IMAGE_%s_8_0_0", util.OpsManagerImageUrl)
	mongodbRelatedImageEnv := fmt.Sprintf("RELATED_IMAGE_%s_8_0_0", util.MongodbImageEnv)

	imageUrlsMock := images.ImageUrls{
		// Ops manager & backup daemon images
		opsManagerRelatedImageEnv: "quay.io/mongodb/mongodb-enterprise-ops-manager:@sha256:MONGODB_OPS_MANAGER",

		// AppDB images
		mongodbRelatedImageEnv: "quay.io/mongodb/mongodb-enterprise-appdb-database-ubi@sha256:MONGODB_SHA",
		util.AgentImageUrlEnv:  "quay.io/mongodb/mongodb-agent",
	}

	ctx := context.Background()
	testOm := DefaultOpsManagerBuilder().
		SetVersion("8.0.0").
		SetAppDbVersion("8.0.0").
		AddOplogStoreConfig("oplog-store-2", "my-user", types.NamespacedName{Name: "config-0-mdb", Namespace: mock.TestNamespace}).
		AddBlockStoreConfig("block-store-config-0", "my-user", types.NamespacedName{Name: "config-0-mdb", Namespace: mock.TestNamespace}).
		Build()

	omConnectionFactory := om.NewDefaultCachedOMConnectionFactory()
	reconciler, client, _ := defaultTestOmReconciler(ctx, t, imageUrlsMock, "", "", testOm, nil, omConnectionFactory, architectures.Static)
	configureBackupResources(ctx, client, testOm)

	checkOMReconciliationSuccessful(ctx, t, reconciler, testOm, reconciler.client)

	for stsAlias, stsName := range map[string]string{
		"opsManagerSts": testOm.Name,
		"backupSts":     testOm.BackupDaemonStatefulSetName(),
	} {
		t.Run(stsAlias, func(t *testing.T) {
			sts := appsv1.StatefulSet{}
			err := client.Get(ctx, kube.ObjectKey(testOm.Namespace, stsName), &sts)
			require.NoError(t, err)

			assert.Len(t, sts.Spec.Template.Spec.InitContainers, 0)
			require.Len(t, sts.Spec.Template.Spec.Containers, 1)

			assert.Equal(t, "quay.io/mongodb/mongodb-enterprise-ops-manager:@sha256:MONGODB_OPS_MANAGER", sts.Spec.Template.Spec.Containers[0].Image)
		})
	}

	appDBSts := appsv1.StatefulSet{}
	err := client.Get(ctx, kube.ObjectKey(testOm.Namespace, testOm.Spec.AppDB.Name()), &appDBSts)
	require.NoError(t, err)

	require.Len(t, appDBSts.Spec.Template.Spec.InitContainers, 0)
	require.Len(t, appDBSts.Spec.Template.Spec.Containers, 2)
	assert.Equal(t, "quay.io/mongodb/mongodb-enterprise-appdb-database-ubi@sha256:MONGODB_SHA", appDBSts.Spec.Template.Spec.Containers[1].Image)
}

func TestOpsManagerReconcileAppDBContainerImageType(t *testing.T) {
	tests := []struct {
		name                string
		defaultArchitecture architectures.DefaultArchitecture
		defaultImageType    architectures.ImageType
		annotations         map[string]string
		wantImageType       architectures.ImageType
	}{
		{
			name:                "static without configuration uses ubi9",
			defaultArchitecture: architectures.Static,
			wantImageType:       architectures.ImageTypeUBI9,
		},
		{
			name:                "static uses global image type",
			defaultArchitecture: architectures.Static,
			defaultImageType:    architectures.ImageTypeUBI9Slim,
			wantImageType:       architectures.ImageTypeUBI9Slim,
		},
		{
			name:                "static annotation overrides global image type",
			defaultArchitecture: architectures.Static,
			defaultImageType:    architectures.ImageTypeUBI9,
			annotations: map[string]string{
				architectures.ContainerImageTypeAnnotation: string(architectures.ImageTypeUBI9Slim),
			},
			wantImageType: architectures.ImageTypeUBI9Slim,
		},
		{
			name:                "non-static without configuration uses ubi8",
			defaultArchitecture: architectures.NonStatic,
			wantImageType:       architectures.ImageTypeUBI8,
		},
		{
			name:                "non-static uses global image type",
			defaultArchitecture: architectures.NonStatic,
			defaultImageType:    architectures.ImageTypeUBI9Slim,
			wantImageType:       architectures.ImageTypeUBI9Slim,
		},
		{
			name:                "non-static annotation overrides global image type",
			defaultArchitecture: architectures.NonStatic,
			defaultImageType:    architectures.ImageTypeUBI9,
			annotations: map[string]string{
				architectures.ContainerImageTypeAnnotation: string(architectures.ImageTypeUBI9Slim),
			},
			wantImageType: architectures.ImageTypeUBI9Slim,
		},
		{
			name:                "non-static architecture annotation honors image type annotation",
			defaultArchitecture: architectures.Static,
			annotations: map[string]string{
				architectures.ArchitectureAnnotation:       string(architectures.NonStatic),
				architectures.ContainerImageTypeAnnotation: string(architectures.ImageTypeUBI9Slim),
			},
			wantImageType: architectures.ImageTypeUBI9Slim,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			imageUrlsMock := images.ImageUrls{
				fmt.Sprintf("RELATED_IMAGE_%s_8_0_0", util.OpsManagerImageUrl): "quay.io/mongodb/mongodb-enterprise-ops-manager:@sha256:MONGODB_OPS_MANAGER",
				util.AgentImageUrlEnv: "quay.io/mongodb/mongodb-agent",
				util.MongodbImageEnv:  "quay.io/mongodb/mongodb-enterprise-server",
			}

			ctx := context.Background()
			testOm := DefaultOpsManagerBuilder().
				SetVersion("8.0.0").
				SetAppDbVersion("8.0.23").
				SetBackup(omv1.MongoDBOpsManagerBackup{Enabled: false}).
				Build()
			testOm.SetAnnotations(test.annotations)

			omConnectionFactory := om.NewDefaultCachedOMConnectionFactory()
			reconciler, client, _ := defaultTestOmReconciler(ctx, t, imageUrlsMock, "", "", testOm, nil, omConnectionFactory, test.defaultArchitecture)
			reconciler.defaultImageType = test.defaultImageType

			checkOMReconciliationSuccessful(ctx, t, reconciler, testOm, reconciler.client)

			appDBSts := appsv1.StatefulSet{}
			err := client.Get(ctx, kube.ObjectKey(testOm.Namespace, testOm.Spec.AppDB.Name()), &appDBSts)
			require.NoError(t, err)
			wantImage := fmt.Sprintf("quay.io/mongodb/mongodb-enterprise-server:8.0.23-%s", test.wantImageType)
			assert.Equal(t, wantImage, findContainerImage(appDBSts.Spec.Template.Spec.Containers, util.MongodbContainerName))
			assert.False(t, hasContainerImageTypeWarning(testOm.Status.AppDbStatus.Warnings), "AppDB status warnings: %v", testOm.Status.AppDbStatus.Warnings)
		})
	}
}

func TestOpsManagerAppDBContainerImageTypeAnnotationWarning(t *testing.T) {
	tests := []struct {
		name                string
		defaultArchitecture architectures.DefaultArchitecture
		imageType           string
		wantWarning         bool
	}{
		{
			name:                "supported annotation on static has no warning",
			defaultArchitecture: architectures.Static,
			imageType:           string(architectures.ImageTypeUBI9Slim),
		},
		{
			name:                "unsupported annotation on static warns",
			defaultArchitecture: architectures.Static,
			imageType:           "ubi9slim",
			wantWarning:         true,
		},
		{
			name:                "supported annotation on non-static has no warning",
			defaultArchitecture: architectures.NonStatic,
			imageType:           string(architectures.ImageTypeUBI9Slim),
		},
		{
			name:                "unsupported annotation on non-static warns",
			defaultArchitecture: architectures.NonStatic,
			imageType:           "ubi9slim",
			wantWarning:         true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			testOm := DefaultOpsManagerBuilder().SetBackup(omv1.MongoDBOpsManagerBackup{Enabled: false}).Build()
			testOm.SetAnnotations(map[string]string{architectures.ContainerImageTypeAnnotation: test.imageType})

			omConnectionFactory := om.NewDefaultCachedOMConnectionFactory()
			reconciler, _, _ := defaultTestOmReconciler(ctx, t, nil, "", "", testOm, nil, omConnectionFactory, test.defaultArchitecture)

			checkOMReconciliationSuccessful(ctx, t, reconciler, testOm, reconciler.client)

			assert.Equal(t, test.wantWarning, hasContainerImageTypeWarning(testOm.Status.AppDbStatus.Warnings), "AppDB status warnings: %v", testOm.Status.AppDbStatus.Warnings)
		})
	}
}

func TestOpsManagerConnectionString_IsPassedAsSecretRef(t *testing.T) {
	ctx := context.Background()
	testOm := DefaultOpsManagerBuilder().SetBackup(omv1.MongoDBOpsManagerBackup{
		Enabled: false,
	}).Build()
	omConnectionFactory := om.NewDefaultCachedOMConnectionFactory()
	reconciler, client, _ := defaultTestOmReconciler(ctx, t, nil, "", "", testOm, nil, omConnectionFactory, architectures.NonStatic)

	checkOMReconciliationSuccessful(ctx, t, reconciler, testOm, reconciler.client)

	sts := appsv1.StatefulSet{}
	err := client.Get(ctx, kube.ObjectKey(testOm.Namespace, testOm.Name), &sts)
	assert.NoError(t, err)

	var uriVol corev1.Volume
	for _, v := range sts.Spec.Template.Spec.Volumes {
		if v.Name == operatorConstruct.AppDBConnectionStringVolume {
			uriVol = v
			break
		}
	}
	assert.NotEmpty(t, uriVol.Name, "MmsMongoUri volume should have been present!")
	assert.NotNil(t, uriVol.VolumeSource)
	assert.NotNil(t, uriVol.Secret)
	assert.Equal(t, uriVol.Secret.SecretName, testOm.AppDBMongoConnectionStringSecretName())
}

func TestOpsManagerWithKMIP(t *testing.T) {
	ctx := context.Background()
	// given
	kmipURL := "kmip.mongodb.com:5696"
	kmipCAConfigMapName := "kmip-ca"
	mdbName := "test-mdb"

	clientCertificatePrefix := "test-prefix"
	expectedClientCertificateSecretName := clientCertificatePrefix + "-" + mdbName + "-kmip-client"

	testOm := DefaultOpsManagerBuilder().
		AddOplogStoreConfig("oplog-store-2", "my-user", types.NamespacedName{Name: "config-0-mdb", Namespace: mock.TestNamespace}).
		AddBlockStoreConfig("block-store-config-0", "my-user", types.NamespacedName{Name: "config-0-mdb", Namespace: mock.TestNamespace}).
		Build()

	testOm.Spec.Backup.Encryption = &omv1.Encryption{
		Kmip: &omv1.KmipConfig{
			Server: v1.KmipServerConfig{
				CA:  kmipCAConfigMapName,
				URL: kmipURL,
			},
		},
	}

	omConnectionFactory := om.NewDefaultCachedOMConnectionFactory()
	reconciler, client, _ := defaultTestOmReconciler(ctx, t, nil, "", "", testOm, nil, omConnectionFactory, architectures.NonStatic)
	addKMIPTestResources(ctx, client, testOm, mdbName, clientCertificatePrefix)
	configureBackupResources(ctx, client, testOm)

	// when
	checkOMReconciliationSuccessful(ctx, t, reconciler, testOm, reconciler.client)
	sts := appsv1.StatefulSet{}
	err := client.Get(ctx, kube.ObjectKey(testOm.Namespace, testOm.Name), &sts)
	envs := sts.Spec.Template.Spec.Containers[0].Env
	volumes := sts.Spec.Template.Spec.Volumes
	volumeMounts := sts.Spec.Template.Spec.Containers[0].VolumeMounts

	// then
	assert.NoError(t, err)
	host, port, _ := net.SplitHostPort(kmipURL)

	expectedVars := []corev1.EnvVar{
		{Name: "OM_PROP_backup_kmip_server_host", Value: host},
		{Name: "OM_PROP_backup_kmip_server_port", Value: port},
		{Name: "OM_PROP_backup_kmip_server_ca_file", Value: util.KMIPCAFileInContainer},
	}
	assert.Subset(t, envs, expectedVars)

	expectedCAMount := corev1.VolumeMount{
		Name:      util.KMIPServerCAName,
		MountPath: util.KMIPServerCAHome,
		ReadOnly:  true,
	}
	assert.Contains(t, volumeMounts, expectedCAMount)
	expectedClientCertMount := corev1.VolumeMount{
		Name:      util.KMIPClientSecretNamePrefix + expectedClientCertificateSecretName,
		MountPath: util.KMIPClientSecretsHome + "/" + expectedClientCertificateSecretName,
		ReadOnly:  true,
	}
	assert.Contains(t, volumeMounts, expectedClientCertMount)

	expectedCAVolume := statefulset.CreateVolumeFromConfigMap(util.KMIPServerCAName, kmipCAConfigMapName)
	assert.Contains(t, volumes, expectedCAVolume)
	expectedClientCertVolume := statefulset.CreateVolumeFromSecret(util.KMIPClientSecretNamePrefix+expectedClientCertificateSecretName, expectedClientCertificateSecretName)
	assert.Contains(t, volumes, expectedClientCertVolume)
}

// TODO move this test to 'opsmanager_types_test.go' when the builder is moved to 'apis' package
func TestOpsManagerCentralUrl(t *testing.T) {
	assert.Equal(t, "http://test-om-svc.my-namespace.svc.cluster.local:8080",
		DefaultOpsManagerBuilder().Build().CentralURL())
	assert.Equal(t, "http://test-om-svc.my-namespace.svc.some.domain:8080",
		DefaultOpsManagerBuilder().SetClusterDomain("some.domain").Build().CentralURL())
}

// TODO move this test to 'opsmanager_types_test.go' when the builder is moved to 'apis' package
func TestOpsManagerBackupDaemonHostName(t *testing.T) {
	assert.Equal(t, []string{"test-om-backup-daemon-0.test-om-backup-daemon-svc.my-namespace.svc.cluster.local"},
		DefaultOpsManagerBuilder().Build().BackupDaemonFQDNs())
	// The host name doesn't depend on cluster domain
	assert.Equal(t, []string{"test-om-backup-daemon-0.test-om-backup-daemon-svc.my-namespace.svc.some.domain"},
		DefaultOpsManagerBuilder().SetClusterDomain("some.domain").Build().BackupDaemonFQDNs())

	assert.Equal(t, []string{"test-om-backup-daemon-0.test-om-backup-daemon-svc.my-namespace.svc.cluster.local", "test-om-backup-daemon-1.test-om-backup-daemon-svc.my-namespace.svc.cluster.local", "test-om-backup-daemon-2.test-om-backup-daemon-svc.my-namespace.svc.cluster.local"},
		DefaultOpsManagerBuilder().SetBackupMembers(3).Build().BackupDaemonFQDNs())
}

func TestOpsManagerBackupAssignmentLabels(t *testing.T) {
	ctx := context.Background()
	// given
	assignmentLabels := []string{"test"}

	testOm := DefaultOpsManagerBuilder().
		AddOplogStoreConfig("oplog-store-2", "my-user", types.NamespacedName{Name: "config-0-mdb", Namespace: mock.TestNamespace}).
		AddBlockStoreConfig("block-store-config-0", "my-user", types.NamespacedName{Name: "config-0-mdb", Namespace: mock.TestNamespace}).
		AddS3Config("s3-config", "s3-secret").
		Build()

	testOm.Spec.Backup.AssignmentLabels = assignmentLabels
	testOm.Spec.Backup.OplogStoreConfigs[0].AssignmentLabels = assignmentLabels
	testOm.Spec.Backup.BlockStoreConfigs[0].AssignmentLabels = assignmentLabels
	testOm.Spec.Backup.S3Configs[0].AssignmentLabels = assignmentLabels

	omConnectionFactory := om.NewDefaultCachedOMConnectionFactory()
	reconciler, client, _ := defaultTestOmReconciler(ctx, t, nil, "", "", testOm, nil, omConnectionFactory, architectures.NonStatic)
	configureBackupResources(ctx, client, testOm)

	mockedAdmin := api.NewMockedAdminProvider("testUrl", "publicApiKey", "privateApiKey", true)
	defer mockedAdmin.(*api.MockedOmAdmin).Reset()

	reconcilerHelper, err := NewOpsManagerReconcilerHelper(ctx, reconciler, testOm, nil, zap.S())
	require.NoError(t, err)

	// when
	reconciler.prepareBackupInOpsManager(ctx, reconcilerHelper, testOm, mockedAdmin, &AppDBConfig{}, zap.S())
	blockStoreConfigs, _ := mockedAdmin.ReadBlockStoreConfigs(ctx)
	oplogConfigs, _ := mockedAdmin.ReadOplogStoreConfigs(ctx)
	s3Configs, _ := mockedAdmin.ReadS3Configs(ctx)
	daemonConfigs, _ := mockedAdmin.(*api.MockedOmAdmin).ReadDaemonConfigs()

	// then
	assert.Equal(t, assignmentLabels, blockStoreConfigs[0].Labels)
	assert.Equal(t, assignmentLabels, oplogConfigs[0].Labels)
	assert.Equal(t, assignmentLabels, s3Configs[0].Labels)
	assert.Equal(t, assignmentLabels, daemonConfigs[0].Labels)
}

func TestOpsManagerBackupObjectLock(t *testing.T) {
	ctx := context.Background()

	testOm := DefaultOpsManagerBuilder().
		SetVersion("8.0.19").
		AddOplogStoreConfig("oplog-store-2", "my-user", types.NamespacedName{Name: "config-0-mdb", Namespace: mock.TestNamespace}).
		AddS3SnapshotStore(omv1.S3Config{Name: "s3-config", S3SecretRef: &omv1.SecretRef{Name: "s3-secret"}, ObjectLockEnabled: new(true)}).
		Build()

	omConnectionFactory := om.NewDefaultCachedOMConnectionFactory()
	reconciler, client, _ := defaultTestOmReconciler(ctx, t, nil, "", "", testOm, nil, omConnectionFactory, architectures.NonStatic)
	configureBackupResources(ctx, client, testOm)

	mockedAdmin := api.NewMockedAdminProvider("testUrl", "publicApiKey", "privateApiKey", true)
	defer mockedAdmin.(*api.MockedOmAdmin).Reset()

	reconcilerHelper, err := NewOpsManagerReconcilerHelper(ctx, reconciler, testOm, nil, zap.S())
	require.NoError(t, err)

	// when
	reconciler.prepareBackupInOpsManager(ctx, reconcilerHelper, testOm, mockedAdmin, &AppDBConfig{}, zap.S())
	s3Configs, _ := mockedAdmin.ReadS3Configs(ctx)
	// then
	assert.Equal(t, true, *s3Configs[0].ObjectLockEnabled)
}

func TestOpsManagerBackupObjectLockNotSentWhenUnset(t *testing.T) {
	ctx := context.Background()

	testOm := DefaultOpsManagerBuilder().
		SetVersion("8.0.19").
		AddOplogStoreConfig("oplog-store-2", "my-user", types.NamespacedName{Name: "config-0-mdb", Namespace: mock.TestNamespace}).
		AddS3SnapshotStore(omv1.S3Config{Name: "s3-config", S3SecretRef: &omv1.SecretRef{Name: "s3-secret"}}).
		Build()

	omConnectionFactory := om.NewDefaultCachedOMConnectionFactory()
	reconciler, client, _ := defaultTestOmReconciler(ctx, t, nil, "", "", testOm, nil, omConnectionFactory, architectures.NonStatic)
	configureBackupResources(ctx, client, testOm)

	mockedAdmin := api.NewMockedAdminProvider("testUrl", "publicApiKey", "privateApiKey", true)
	defer mockedAdmin.(*api.MockedOmAdmin).Reset()

	reconcilerHelper, err := NewOpsManagerReconcilerHelper(ctx, reconciler, testOm, nil, zap.S())
	require.NoError(t, err)

	// when
	reconciler.prepareBackupInOpsManager(ctx, reconcilerHelper, testOm, mockedAdmin, &AppDBConfig{}, zap.S())
	s3Configs, _ := mockedAdmin.ReadS3Configs(ctx)
	// then
	assert.Nil(t, s3Configs[0].ObjectLockEnabled)
}

func TestOpsManagerBackupObjectLockRetentionFields(t *testing.T) {
	ctx := context.Background()

	testOm := DefaultOpsManagerBuilder().
		SetVersion("8.0.27").
		AddOplogStoreConfig("oplog-store-2", "my-user", types.NamespacedName{Name: "config-0-mdb", Namespace: mock.TestNamespace}).
		AddS3SnapshotStore(omv1.S3Config{Name: "s3-config", S3SecretRef: &omv1.SecretRef{Name: "s3-secret"}, ObjectLockEnabled: new(true), ObjectRetentionDays: new(30), ObjectRetentionMode: new("COMPLIANCE")}).
		Build()

	omConnectionFactory := om.NewDefaultCachedOMConnectionFactory()
	reconciler, client, _ := defaultTestOmReconciler(ctx, t, nil, "", "", testOm, nil, omConnectionFactory, architectures.NonStatic)
	configureBackupResources(ctx, client, testOm)

	mockedAdmin := api.NewMockedAdminProvider("testUrl", "publicApiKey", "privateApiKey", true)
	defer mockedAdmin.(*api.MockedOmAdmin).Reset()

	reconcilerHelper, err := NewOpsManagerReconcilerHelper(ctx, reconciler, testOm, nil, zap.S())
	require.NoError(t, err)

	// when
	reconciler.prepareBackupInOpsManager(ctx, reconcilerHelper, testOm, mockedAdmin, &AppDBConfig{}, zap.S())
	s3Configs, _ := mockedAdmin.ReadS3Configs(ctx)
	// then
	require.Len(t, s3Configs, 1)
	assert.Equal(t, true, *s3Configs[0].ObjectLockEnabled)
	assert.Equal(t, 30, *s3Configs[0].ObjectRetentionDays)
	assert.Equal(t, "COMPLIANCE", *s3Configs[0].ObjectRetentionMode)
}

func TestOpsManagerBackupBucketDerivedObjectLockFields(t *testing.T) {
	ctx := context.Background()

	testOm := DefaultOpsManagerBuilder().
		SetVersion("8.0.28").
		AddOplogStoreConfig("oplog-store-2", "my-user", types.NamespacedName{Name: "config-0-mdb", Namespace: mock.TestNamespace}).
		AddS3SnapshotStore(omv1.S3Config{
			Name:                  "snapshot",
			S3SecretRef:           &omv1.SecretRef{Name: "s3-secret"},
			ObjectLockEnabled:     new(true),
			ObjectRetentionDays:   new(30),
			ObjectRetentionMode:   new("GOVERNANCE"),
			PortableBackupEnabled: new(true),
		}).
		Build()
	testOm.Spec.Backup.S3OplogStoreConfigs = []omv1.S3Config{{
		Name:                  "oplog",
		S3SecretRef:           &omv1.SecretRef{Name: "s3-secret"},
		ObjectLockEnabled:     new(true),
		ObjectRetentionDays:   new(30),
		ObjectRetentionMode:   new("GOVERNANCE"),
		PortableBackupEnabled: new(true),
	}}

	reconciler, client, _ := defaultTestOmReconciler(ctx, t, nil, "", "", testOm, nil, om.NewDefaultCachedOMConnectionFactory(), architectures.NonStatic)
	configureBackupResources(ctx, client, testOm)
	mockedAdmin := api.NewMockedAdminProvider("testUrl", "publicApiKey", "privateApiKey", true)
	defer mockedAdmin.(*api.MockedOmAdmin).Reset()

	reconcilerHelper, err := NewOpsManagerReconcilerHelper(ctx, reconciler, testOm, nil, zap.S())
	require.NoError(t, err)
	status := reconciler.prepareBackupInOpsManager(ctx, reconcilerHelper, testOm, mockedAdmin, &AppDBConfig{}, zap.S())
	require.True(t, status.IsOK())

	snapshotConfigs, err := mockedAdmin.ReadS3Configs(ctx)
	require.NoError(t, err)
	require.Len(t, snapshotConfigs, 1)
	assert.Nil(t, snapshotConfigs[0].ObjectLockEnabled)
	assert.Nil(t, snapshotConfigs[0].ObjectRetentionDays)
	assert.Nil(t, snapshotConfigs[0].ObjectRetentionMode)
	assert.Equal(t, new(true), snapshotConfigs[0].PortableBackupEnabled)

	oplogConfigs, err := mockedAdmin.ReadS3OplogStoreConfigs(ctx)
	require.NoError(t, err)
	require.Len(t, oplogConfigs, 1)
	assert.Nil(t, oplogConfigs[0].ObjectLockEnabled)
	assert.Nil(t, oplogConfigs[0].ObjectRetentionDays)
	assert.Nil(t, oplogConfigs[0].ObjectRetentionMode)
	assert.Equal(t, new(true), oplogConfigs[0].PortableBackupEnabled)
}

func TestOpsManagerBackupDeprecatedObjectLockWarningIsPersisted(t *testing.T) {
	ctx := context.Background()
	testOm := DefaultOpsManagerBuilder().
		SetVersion("8.0.28").
		AddOplogStoreConfig("oplog-store", "my-user", types.NamespacedName{Name: "config-0-mdb", Namespace: mock.TestNamespace}).
		AddS3SnapshotStore(omv1.S3Config{Name: "s3-config", S3SecretRef: &omv1.SecretRef{Name: "s3-secret"}, ObjectLockEnabled: new(true)}).
		Build()

	reconciler, mockedClient, _ := defaultTestOmReconciler(ctx, t, nil, "", "", testOm, nil, om.NewDefaultCachedOMConnectionFactory(), architectures.NonStatic)
	configureBackupResources(ctx, mockedClient, testOm)

	// the first reconcile is requeued to configure AppDB monitoring
	_, err := reconciler.Reconcile(ctx, requestFromObject(testOm))
	require.NoError(t, err)
	_, err = reconciler.Reconcile(ctx, requestFromObject(testOm))
	require.NoError(t, err)

	require.NoError(t, mockedClient.Get(ctx, kube.ObjectKeyFromApiObject(testOm), testOm))
	assert.Equal(t, status.PhaseRunning, testOm.Status.BackupStatus.Phase)
	require.Len(t, testOm.Status.BackupStatus.Warnings, 1)
	assert.Contains(t, string(testOm.Status.BackupStatus.Warnings[0]), "s3Stores/s3-config")
}

func TestValidatePortableBackupUpdate(t *testing.T) {
	tests := []struct {
		name    string
		current *bool
		desired *bool
		wantErr bool
	}{
		{name: "disable enabled portable backups", current: new(true), desired: new(false), wantErr: true},
		{name: "omitted desired value preserves enabled setting", current: new(true)},
		{name: "no transition from false", current: new(false), desired: new(false)},
		{name: "no current portable setting", desired: new(false)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validatePortableBackupUpdate(
				backup.S3Config{Id: "store", PortableBackupEnabled: tt.current},
				backup.S3Config{Id: "store", PortableBackupEnabled: tt.desired},
			)
			if tt.wantErr {
				require.Error(t, err)
				assert.Contains(t, err.Error(), "cannot be set to false")
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestTriggerOmChangedEventIfNeeded(t *testing.T) {
	ctx := context.Background()
	t.Run("Om changed event got triggered, major version update", func(t *testing.T) {
		nextScheduledTime := agents.NextScheduledUpgradeTime()
		assert.NoError(t, triggerOmChangedEventIfNeeded(ctx, omv1.NewOpsManagerBuilder().SetVersion("5.2.13").SetOMStatusVersion("4.2.13").Build(), nil, architectures.NonStatic, zap.S()))
		assert.NotEqual(t, nextScheduledTime, agents.NextScheduledUpgradeTime())
	})
	t.Run("Om changed event got triggered, minor version update", func(t *testing.T) {
		nextScheduledTime := agents.NextScheduledUpgradeTime()
		assert.NoError(t, triggerOmChangedEventIfNeeded(ctx, omv1.NewOpsManagerBuilder().SetVersion("4.4.0").SetOMStatusVersion("4.2.13").Build(), nil, architectures.NonStatic, zap.S()))
		assert.NotEqual(t, nextScheduledTime, agents.NextScheduledUpgradeTime())
	})
	t.Run("Om changed event got triggered, minor version update, candidate version", func(t *testing.T) {
		nextScheduledTime := agents.NextScheduledUpgradeTime()
		assert.NoError(t, triggerOmChangedEventIfNeeded(ctx, omv1.NewOpsManagerBuilder().SetVersion("4.4.0-rc2").SetOMStatusVersion("4.2.13").Build(), nil, architectures.NonStatic, zap.S()))
		assert.NotEqual(t, nextScheduledTime, agents.NextScheduledUpgradeTime())
	})
	t.Run("Om changed event not triggered, patch version update", func(t *testing.T) {
		nextScheduledTime := agents.NextScheduledUpgradeTime()
		assert.NoError(t, triggerOmChangedEventIfNeeded(ctx, omv1.NewOpsManagerBuilder().SetVersion("4.4.10").SetOMStatusVersion("4.4.0").Build(), nil, architectures.NonStatic, zap.S()))
		assert.Equal(t, nextScheduledTime, agents.NextScheduledUpgradeTime())
	})
}

const stuckTerminatingFinalizer = "test.mongodb.com/keep-terminating"

func backupDaemonPod(om *omv1.MongoDBOpsManager, finalizers ...string) *corev1.Pod {
	return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name:       om.BackupDaemonStatefulSetName() + "-0",
		Namespace:  om.Namespace,
		Labels:     map[string]string{"app": om.BackupDaemonServiceName()},
		Finalizers: finalizers,
	}}
}

func TestStopBackupDaemonIfNeeded(t *testing.T) {
	tests := []struct {
		name                  string
		statusVersion         string
		podFinalizers         []string
		expectedStopped       bool
		expectedReplicas      int32
		expectedPodsRemaining int
	}{
		{
			name:                  "version did not change",
			statusVersion:         "7.0.0",
			expectedStopped:       true,
			expectedReplicas:      1,
			expectedPodsRemaining: 1,
		},
		{
			name:                  "first deployment",
			statusVersion:         "",
			expectedStopped:       true,
			expectedReplicas:      1,
			expectedPodsRemaining: 1,
		},
		{
			name:             "upgrade stops the daemon",
			statusVersion:    "6.0.0",
			expectedStopped:  true,
			expectedReplicas: 0,
		},
		{
			name:                  "upgrade waits for a terminating daemon pod",
			statusVersion:         "6.0.0",
			podFinalizers:         []string{stuckTerminatingFinalizer},
			expectedStopped:       false,
			expectedReplicas:      0,
			expectedPodsRemaining: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			testOm := DefaultOpsManagerBuilder().SetOMStatusVersion(tt.statusVersion).Build()
			reconciler, kubeClient, _ := defaultTestOmReconciler(ctx, t, nil, "", "", testOm, nil, om.NewDefaultCachedOMConnectionFactory(), architectures.NonStatic)

			require.NoError(t, kubeClient.Create(ctx, &appsv1.StatefulSet{
				ObjectMeta: metav1.ObjectMeta{Name: testOm.BackupDaemonStatefulSetName(), Namespace: testOm.Namespace},
				Spec:       appsv1.StatefulSetSpec{Replicas: new(int32(1))},
			}))
			require.NoError(t, kubeClient.Create(ctx, backupDaemonPod(testOm, tt.podFinalizers...)))

			helper, err := NewOpsManagerReconcilerHelper(ctx, reconciler, testOm, nil, zap.S())
			require.NoError(t, err)

			stopped, err := reconciler.stopBackupDaemonIfNeeded(ctx, helper)
			require.NoError(t, err)

			assert.Equal(t, tt.expectedStopped, stopped)

			sts := appsv1.StatefulSet{}
			require.NoError(t, kubeClient.Get(ctx, kube.ObjectKey(testOm.Namespace, testOm.BackupDaemonStatefulSetName()), &sts))
			assert.Equal(t, tt.expectedReplicas, *sts.Spec.Replicas)

			pods := corev1.PodList{}
			require.NoError(t, kubeClient.List(ctx, &pods))
			assert.Len(t, pods.Items, tt.expectedPodsRemaining)
		})
	}
}

// TestStopBackupDaemonIfNeeded_MultiCluster verifies that a Backup Daemon pod stuck terminating in one member cluster
// does not prevent the Backup Daemon from being stopped in the others.
func TestStopBackupDaemonIfNeeded_MultiCluster(t *testing.T) {
	ctx := context.Background()
	clusterNames := []string{"cluster-a", "cluster-b"}
	testOm := DefaultOpsManagerBuilder().
		SetOpsManagerTopology(omv1.ClusterTopologyMultiCluster).
		SetOpsManagerClusterSpecList([]omv1.ClusterSpecOMItem{
			{ClusterName: clusterNames[0], Members: 1},
			{ClusterName: clusterNames[1], Members: 1},
		}).
		SetOMStatusVersion("6.0.0").
		Build()

	omConnectionFactory := om.NewDefaultCachedOMConnectionFactory()
	memberClients := map[string]client.Client{}
	for _, name := range clusterNames {
		memberClients[name] = mock.NewEmptyFakeClientBuilder().
			WithInterceptorFuncs(interceptor.Funcs{Get: mock.GetFakeClientInterceptorGetFunc(omConnectionFactory, true, true)}).
			Build()
	}

	centralClient := kubernetesClient.NewClient(mock.NewEmptyFakeClientBuilder().
		WithObjects(testOm.DeepCopy()).
		WithInterceptorFuncs(interceptor.Funcs{Get: mock.GetFakeClientInterceptorGetFunc(omConnectionFactory, true, true)}).
		Build())
	reconciler := NewOpsManagerReconciler(ctx, centralClient, memberClients, images.ImageUrls{}, "", "", architectures.NonStatic, "", "", corev1.PullNever, omConnectionFactory.GetConnectionFunc, &MockedInitializer{expectedOmURL: testOm.CentralURL(), t: t}, func(baseUrl string, user string, publicApiKey string, ca *string) api.OpsManagerAdmin {
		return api.NewMockedAdminProvider(baseUrl, user, publicApiKey, true).(*api.MockedOmAdmin)
	})

	helper, err := NewOpsManagerReconcilerHelper(ctx, reconciler, testOm, memberClients, zap.S())
	require.NoError(t, err)
	require.Len(t, helper.getHealthyMemberClusters(), len(clusterNames))

	// the first cluster is stuck terminating, the second one stops right away
	for i, memberCluster := range helper.getHealthyMemberClusters() {
		require.NoError(t, memberCluster.Client.Create(ctx, &appsv1.StatefulSet{
			ObjectMeta: metav1.ObjectMeta{Name: helper.BackupDaemonStatefulSetNameForMemberCluster(memberCluster), Namespace: testOm.Namespace},
			Spec:       appsv1.StatefulSetSpec{Replicas: new(int32(1))},
		}))

		pod := backupDaemonPod(testOm)
		pod.Name = helper.BackupDaemonStatefulSetNameForMemberCluster(memberCluster) + "-0"
		pod.Labels = map[string]string{"app": helper.BackupDaemonHeadlessServiceNameForMemberCluster(memberCluster)}
		if i == 0 {
			pod.Finalizers = []string{stuckTerminatingFinalizer}
		}
		require.NoError(t, memberCluster.Client.Create(ctx, pod))
	}

	stopped, err := reconciler.stopBackupDaemonIfNeeded(ctx, helper)
	require.NoError(t, err)
	assert.False(t, stopped)

	for i, memberCluster := range helper.getHealthyMemberClusters() {
		sts := appsv1.StatefulSet{}
		require.NoError(t, memberCluster.Client.Get(ctx, kube.ObjectKey(testOm.Namespace, helper.BackupDaemonStatefulSetNameForMemberCluster(memberCluster)), &sts))
		assert.Zero(t, *sts.Spec.Replicas, "Backup Daemon must be scaled down in %s", memberCluster.Name)

		pods := corev1.PodList{}
		require.NoError(t, memberCluster.Client.List(ctx, &pods, client.InNamespace(testOm.Namespace)))
		if i == 0 {
			assert.Len(t, pods.Items, 1, "the pod with a finalizer stays terminating in %s", memberCluster.Name)
		} else {
			assert.Empty(t, pods.Items, "Backup Daemon pods must be deleted in %s", memberCluster.Name)
		}
	}
}

func TestStopBackupDaemonIfNeeded_NoBackupDaemon(t *testing.T) {
	ctx := context.Background()
	testOm := DefaultOpsManagerBuilder().SetOMStatusVersion("6.0.0").Build()
	reconciler, _, _ := defaultTestOmReconciler(ctx, t, nil, "", "", testOm, nil, om.NewDefaultCachedOMConnectionFactory(), architectures.NonStatic)
	helper, err := NewOpsManagerReconcilerHelper(ctx, reconciler, testOm, nil, zap.S())
	require.NoError(t, err)

	stopped, err := reconciler.stopBackupDaemonIfNeeded(ctx, helper)
	require.NoError(t, err)
	assert.True(t, stopped)
}

func TestOpsManagerUpgrade_StopsBackupDaemonBeforeRollingOpsManager(t *testing.T) {
	ctx := context.Background()
	testOm := DefaultOpsManagerBuilder().AddS3Config("s3-config", "s3-secret").
		AddOplogStoreConfig("oplog-store-0", "my-user", types.NamespacedName{Name: "config-0-mdb", Namespace: mock.TestNamespace}).
		Build()
	reconciler, kubeClient, _ := defaultTestOmReconciler(ctx, t, nil, "", "", testOm, nil, om.NewDefaultCachedOMConnectionFactory(), architectures.NonStatic)
	configureBackupResources(ctx, kubeClient, testOm)

	// the first reconcile requeues to configure the AppDB monitoring, the second one completes the deployment
	for range 2 {
		_, err := reconciler.Reconcile(ctx, requestFromObject(testOm))
		require.NoError(t, err)
	}
	require.NoError(t, kubeClient.Get(ctx, kube.ObjectKeyFromApiObject(testOm), testOm))
	require.Equal(t, "7.0.0", testOm.Status.OpsManagerStatus.Version)

	// the finalizer keeps the pod around after it is deleted, as a daemon that is still draining would be
	require.NoError(t, kubeClient.Create(ctx, backupDaemonPod(testOm, stuckTerminatingFinalizer)))
	testOm.Spec.Version = "7.0.1"
	require.NoError(t, kubeClient.Update(ctx, testOm))

	omImage := func() string {
		sts := appsv1.StatefulSet{}
		require.NoError(t, kubeClient.Get(ctx, kube.ObjectKey(testOm.Namespace, testOm.OpsManagerStatefulSetName()), &sts))
		return sts.Spec.Template.Spec.Containers[0].Image
	}
	backupDaemonImage := func() string {
		sts := appsv1.StatefulSet{}
		require.NoError(t, kubeClient.Get(ctx, kube.ObjectKey(testOm.Namespace, testOm.BackupDaemonStatefulSetName()), &sts))
		return sts.Spec.Template.Spec.Containers[0].Image
	}

	res, err := reconciler.Reconcile(ctx, requestFromObject(testOm))
	require.NoError(t, err)
	assert.Positive(t, res.RequeueAfter)
	assert.Contains(t, omImage(), "7.0.0", "Ops Manager must not be rolled while the Backup Daemon is still stopping")

	daemonPod := &corev1.Pod{}
	require.NoError(t, kubeClient.Get(ctx, kube.ObjectKeyFromApiObject(backupDaemonPod(testOm)), daemonPod))
	assert.NotNil(t, daemonPod.DeletionTimestamp)

	daemonPod.Finalizers = nil
	require.NoError(t, kubeClient.Update(ctx, daemonPod))

	_, err = reconciler.Reconcile(ctx, requestFromObject(testOm))
	require.NoError(t, err)
	assert.Contains(t, omImage(), "7.0.1")
	assert.Contains(t, backupDaemonImage(), "7.0.1")
}

func TestBackupIsStillConfigured_WhenAppDBIsConfigured_WithTls(t *testing.T) {
	ctx := context.Background()
	testOm := DefaultOpsManagerBuilder().AddS3Config("s3-config", "s3-secret").
		AddOplogStoreConfig("oplog-store-0", "my-user", types.NamespacedName{Name: "config-0-mdb", Namespace: mock.TestNamespace}).
		SetAppDBTLSConfig(mdbv1.TLSConfig{Enabled: true}).
		Build()

	omConnectionFactory := om.NewDefaultCachedOMConnectionFactory()
	reconciler, mockedClient, _ := defaultTestOmReconciler(ctx, t, nil, "", "", testOm, nil, omConnectionFactory, architectures.NonStatic)

	addAppDBTLSResources(ctx, mockedClient, fmt.Sprintf("%s-cert", testOm.Spec.AppDB.Name()))
	configureBackupResources(ctx, mockedClient, testOm)

	// initially requeued as monitoring needs to be configured
	res, err := reconciler.Reconcile(ctx, requestFromObject(testOm))
	assert.NoError(t, err)
	assert.True(t, res.RequeueAfter > 0)

	// monitoring is configured successfully
	res, err = reconciler.Reconcile(ctx, requestFromObject(testOm))

	assert.NoError(t, err)
	ok, _ := workflow.OK().ReconcileResult()
	assert.Equal(t, ok, res)
}

func TestBackupConfig_ChangingName_ResultsIn_DeleteAndAdd(t *testing.T) {
	ctx := context.Background()
	testOm := DefaultOpsManagerBuilder().
		AddOplogStoreConfig("oplog-store", "my-user", types.NamespacedName{Name: "config-0-mdb", Namespace: mock.TestNamespace}).
		AddS3Config("s3-config-0", "s3-secret").
		AddS3Config("s3-config-1", "s3-secret").
		AddS3Config("s3-config-2", "s3-secret").
		Build()

	omConnectionFactory := om.NewDefaultCachedOMConnectionFactory()
	reconciler, mockedClient, _ := defaultTestOmReconciler(ctx, t, nil, "", "", testOm, nil, omConnectionFactory, architectures.NonStatic)

	configureBackupResources(ctx, mockedClient, testOm)

	// initially requeued as monitoring needs to be configured
	res, err := reconciler.Reconcile(ctx, requestFromObject(testOm))
	assert.NoError(t, err)
	assert.True(t, res.RequeueAfter > 0)

	// monitoring is configured successfully
	res, err = reconciler.Reconcile(ctx, requestFromObject(testOm))
	assert.NoError(t, err)

	t.Run("Configs are created successfully", func(t *testing.T) {
		s3Configs, err := api.CurrMockedAdmin.ReadS3Configs(ctx)
		assert.NoError(t, err)
		assert.Len(t, s3Configs, 3)
	})

	require.NoError(t, mockedClient.Get(ctx, kube.ObjectKeyFromApiObject(testOm), testOm))
	testOm.Spec.Backup.S3Configs[0].Name = "new-name"
	err = mockedClient.Update(ctx, testOm)
	assert.NoError(t, err)

	res, err = reconciler.Reconcile(ctx, requestFromObject(testOm))
	assert.NoError(t, err)

	t.Run("Name change resulted in a different config being created", func(t *testing.T) {
		s3Configs, err := api.CurrMockedAdmin.ReadS3Configs(ctx)
		assert.NoError(t, err)
		assert.Len(t, s3Configs, 3)

		assert.Equal(t, "new-name", s3Configs[0].Id)
		assert.Equal(t, "s3-config-1", s3Configs[1].Id)
		assert.Equal(t, "s3-config-2", s3Configs[2].Id)
	})
}

func TestOpsManagerRace(t *testing.T) {
	ctx := context.Background()
	opsManager1 := DefaultOpsManagerBuilder().SetName("om1").
		AddOplogStoreConfig("oplog-store-1", "my-user", types.NamespacedName{Name: "config-1-mdb", Namespace: mock.TestNamespace}).
		AddBlockStoreConfig("block-store-config-1", "my-user", types.NamespacedName{Name: "config-1-mdb", Namespace: mock.TestNamespace}).Build()
	opsManager2 := DefaultOpsManagerBuilder().SetName("om2").
		AddOplogStoreConfig("oplog-store-2", "my-user", types.NamespacedName{Name: "config-2-mdb", Namespace: mock.TestNamespace}).
		AddBlockStoreConfig("block-store-config-2", "my-user", types.NamespacedName{Name: "config-2-mdb", Namespace: mock.TestNamespace}).Build()
	opsManager3 := DefaultOpsManagerBuilder().SetName("om3").
		AddOplogStoreConfig("oplog-store-3", "my-user", types.NamespacedName{Name: "config-3-mdb", Namespace: mock.TestNamespace}).
		AddBlockStoreConfig("block-store-config-3", "my-user", types.NamespacedName{Name: "config-3-mdb", Namespace: mock.TestNamespace}).Build()

	resourceToProjectMapping := map[string]string{
		"om1": opsManager1.Spec.AppDB.GetName(),
		"om2": opsManager2.Spec.AppDB.GetName(),
		"om3": opsManager3.Spec.AppDB.GetName(),
	}

	omConnectionFactory := om.NewDefaultCachedOMConnectionFactory().WithResourceToProjectMapping(resourceToProjectMapping)
	fakeClient := mock.NewEmptyFakeClientBuilder().
		WithObjects(opsManager1, opsManager2, opsManager3).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: mock.GetFakeClientInterceptorGetFunc(omConnectionFactory, true, true),
		}).Build()

	kubeClient := kubernetesClient.NewClient(fakeClient)
	// create an admin user secret
	data := map[string]string{"Username": "jane.doe@g.com", "Password": "pwd", "FirstName": "Jane", "LastName": "Doe"}

	// All instances can use the same secret
	s := secret.Builder().
		SetName(opsManager1.Spec.AdminSecret).
		SetNamespace(opsManager1.Namespace).
		SetStringMapToData(data).
		SetLabels(map[string]string{}).
		SetOwnerReferences(kube.BaseOwnerReference(opsManager1)).
		Build()

	configureBackupResources(ctx, kubeClient, opsManager1)
	configureBackupResources(ctx, kubeClient, opsManager2)
	configureBackupResources(ctx, kubeClient, opsManager3)

	initializer := &MockedInitializer{expectedOmURL: opsManager1.CentralURL(), t: t, skipChecks: true}

	reconciler := NewOpsManagerReconciler(ctx, kubeClient, nil, nil, "fake-initDatabaseVersion", "fake-initOpsManagerImageVersion", architectures.NonStatic, "", "", corev1.PullNever, omConnectionFactory.GetConnectionFunc, initializer, func(baseUrl string, user string, publicApiKey string, ca *string) api.OpsManagerAdmin {
		return api.NewMockedAdminProvider(baseUrl, user, publicApiKey, false).(*api.MockedOmAdmin)
	})

	assert.NoError(t, reconciler.client.CreateSecret(ctx, s))

	testConcurrentReconciles(ctx, t, kubeClient, reconciler, opsManager1, opsManager2, opsManager3)
}

func TestBackupConfigs_AreRemoved_WhenRemovedFromCR(t *testing.T) {
	ctx := context.Background()
	testOm := DefaultOpsManagerBuilder().
		AddS3Config("s3-config-0", "s3-secret").
		AddS3Config("s3-config-1", "s3-secret").
		AddS3Config("s3-config-2", "s3-secret").
		AddOplogStoreConfig("oplog-store-0", "my-user", types.NamespacedName{Name: "config-0-mdb", Namespace: mock.TestNamespace}).
		AddOplogStoreConfig("oplog-store-1", "my-user", types.NamespacedName{Name: "config-0-mdb", Namespace: mock.TestNamespace}).
		AddOplogStoreConfig("oplog-store-2", "my-user", types.NamespacedName{Name: "config-0-mdb", Namespace: mock.TestNamespace}).
		AddBlockStoreConfig("block-store-config-0", "my-user", types.NamespacedName{Name: "config-0-mdb", Namespace: mock.TestNamespace}).
		AddBlockStoreConfig("block-store-config-1", "my-user", types.NamespacedName{Name: "config-0-mdb", Namespace: mock.TestNamespace}).
		AddBlockStoreConfig("block-store-config-2", "my-user", types.NamespacedName{Name: "config-0-mdb", Namespace: mock.TestNamespace}).
		Build()

	omConnectionFactory := om.NewDefaultCachedOMConnectionFactory()
	reconciler, mockedClient, _ := defaultTestOmReconciler(ctx, t, nil, "", "", testOm, nil, omConnectionFactory, architectures.NonStatic)

	configureBackupResources(ctx, mockedClient, testOm)

	// initially requeued as monitoring needs to be configured
	res, err := reconciler.Reconcile(ctx, requestFromObject(testOm))
	assert.NoError(t, err)
	assert.True(t, res.RequeueAfter > 0)

	// monitoring is configured successfully
	res, err = reconciler.Reconcile(ctx, requestFromObject(testOm))

	assert.NoError(t, err)
	ok, _ := workflow.OK().ReconcileResult()
	assert.Equal(t, ok, res)

	t.Run("Configs are created successfully", func(t *testing.T) {
		configs, err := api.CurrMockedAdmin.ReadOplogStoreConfigs(ctx)
		assert.NoError(t, err)
		assert.Len(t, configs, 3)

		s3Configs, err := api.CurrMockedAdmin.ReadS3Configs(ctx)
		assert.NoError(t, err)
		assert.Len(t, s3Configs, 3)

		blockstores, err := api.CurrMockedAdmin.ReadBlockStoreConfigs(ctx)
		assert.NoError(t, err)
		assert.Len(t, blockstores, 3)
	})

	require.NoError(t, mockedClient.Get(ctx, kube.ObjectKeyFromApiObject(testOm), testOm))

	// remove the first entry
	testOm.Spec.Backup.OplogStoreConfigs = testOm.Spec.Backup.OplogStoreConfigs[1:]

	// remove middle element
	testOm.Spec.Backup.S3Configs = []omv1.S3Config{testOm.Spec.Backup.S3Configs[0], testOm.Spec.Backup.S3Configs[2]}

	// remove first and last
	testOm.Spec.Backup.BlockStoreConfigs = []omv1.DataStoreConfig{testOm.Spec.Backup.BlockStoreConfigs[1]}

	err = mockedClient.Update(ctx, testOm)
	assert.NoError(t, err)

	res, err = reconciler.Reconcile(ctx, requestFromObject(testOm))
	assert.NoError(t, err)

	t.Run("Configs are removed successfully", func(t *testing.T) {
		configs, err := api.CurrMockedAdmin.ReadOplogStoreConfigs(ctx)
		assert.NoError(t, err)
		assert.Len(t, configs, 2)

		assert.Equal(t, "oplog-store-1", configs[0].Id)
		assert.Equal(t, "oplog-store-2", configs[1].Id)

		s3Configs, err := api.CurrMockedAdmin.ReadS3Configs(ctx)
		assert.NoError(t, err)
		assert.Len(t, s3Configs, 2)

		assert.Equal(t, "s3-config-0", s3Configs[0].Id)
		assert.Equal(t, "s3-config-2", s3Configs[1].Id)

		blockstores, err := api.CurrMockedAdmin.ReadBlockStoreConfigs(ctx)
		assert.NoError(t, err)
		assert.Len(t, blockstores, 1)
		assert.Equal(t, "block-store-config-1", blockstores[0].Id)
	})
}

func TestDependentResources_AreRemoved_WhenBackupIsDisabled(t *testing.T) {
	ctx := context.Background()
	testOm := DefaultOpsManagerBuilder().
		AddS3Config("s3-config-0", "s3-secret").
		AddS3Config("s3-config-1", "s3-secret").
		AddS3Config("s3-config-2", "s3-secret").
		AddOplogStoreConfig("oplog-store-0", "my-user", types.NamespacedName{Name: "config-0-mdb", Namespace: mock.TestNamespace}).
		AddOplogStoreConfig("oplog-store-1", "my-user", types.NamespacedName{Name: "config-1-mdb", Namespace: mock.TestNamespace}).
		AddOplogStoreConfig("oplog-store-2", "my-user", types.NamespacedName{Name: "config-2-mdb", Namespace: mock.TestNamespace}).
		AddBlockStoreConfig("block-store-config-0", "my-user", types.NamespacedName{Name: "block-store-config-0-mdb", Namespace: mock.TestNamespace}).
		AddBlockStoreConfig("block-store-config-1", "my-user", types.NamespacedName{Name: "block-store-config-1-mdb", Namespace: mock.TestNamespace}).
		AddBlockStoreConfig("block-store-config-2", "my-user", types.NamespacedName{Name: "block-store-config-2-mdb", Namespace: mock.TestNamespace}).
		Build()

	omConnectionFactory := om.NewDefaultCachedOMConnectionFactory()
	reconciler, mockedClient, _ := defaultTestOmReconciler(ctx, t, nil, "", "", testOm, nil, omConnectionFactory, architectures.NonStatic)

	configureBackupResources(ctx, mockedClient, testOm)

	// initially requeued as monitoring needs to be configured
	res, err := reconciler.Reconcile(ctx, requestFromObject(testOm))
	assert.NoError(t, err)
	assert.True(t, res.RequeueAfter > 0)

	// monitoring is configured successfully
	res, err = reconciler.Reconcile(ctx, requestFromObject(testOm))
	assert.NoError(t, err)

	t.Run("All MongoDB resource should be watched.", func(t *testing.T) {
		assert.Len(t, reconciler.resourceWatcher.GetWatchedResourcesOfType(watch.MongoDB, testOm.Namespace), 6, "All non S3 configs should have a corresponding MongoDB resource and should be watched.")
	})

	t.Run("Removing backup configs causes the resource no longer be watched", func(t *testing.T) {
		// remove last
		require.NoError(t, mockedClient.Get(ctx, kube.ObjectKeyFromApiObject(testOm), testOm))
		testOm.Spec.Backup.BlockStoreConfigs = testOm.Spec.Backup.BlockStoreConfigs[0:2]
		// remove first
		testOm.Spec.Backup.OplogStoreConfigs = testOm.Spec.Backup.OplogStoreConfigs[1:3]
		err = mockedClient.Update(ctx, testOm)
		assert.NoError(t, err)

		res, err = reconciler.Reconcile(ctx, requestFromObject(testOm))
		assert.NoError(t, err)

		watchedResources := reconciler.resourceWatcher.GetWatchedResourcesOfType(watch.MongoDB, testOm.Namespace)
		assert.Len(t, watchedResources, 4, "The two configs that were removed should no longer be watched.")

		assert.True(t, containsName("block-store-config-0-mdb", watchedResources))
		assert.True(t, containsName("block-store-config-1-mdb", watchedResources))
		assert.True(t, containsName("config-1-mdb", watchedResources))
		assert.True(t, containsName("config-2-mdb", watchedResources))
	})

	t.Run("Disabling backup should cause all resources to no longer be watched.", func(t *testing.T) {
		require.NoError(t, mockedClient.Get(ctx, kube.ObjectKeyFromApiObject(testOm), testOm))
		testOm.Spec.Backup.Enabled = false
		err = mockedClient.Update(ctx, testOm)
		assert.NoError(t, err)

		res, err = reconciler.Reconcile(ctx, requestFromObject(testOm))
		assert.NoError(t, err)
		assert.Len(t, reconciler.resourceWatcher.GetWatchedResourcesOfType(watch.MongoDB, testOm.Namespace), 0, "Backup has been disabled, none of the resources should be watched anymore.")
	})
}

func TestUniqueClusterNames(t *testing.T) {
	ctx := context.Background()
	testOm := DefaultOpsManagerBuilder().Build()
	testOm.Spec.AppDB.Topology = "MultiCluster"
	testOm.Spec.AppDB.ClusterSpecList = mdbv1.ClusterSpecList{
		{
			ClusterName: "abc",
			Members:     2,
		},
		{
			ClusterName: "def",
			Members:     1,
		},
		{
			ClusterName: "abc",
			Members:     1,
		},
	}

	validator := &omv1.MongoDBOpsManagerValidator{}
	_, err := validator.ValidateCreate(ctx, testOm)
	require.Error(t, err)
	assert.Equal(t, "Multiple clusters with the same name (abc) are not allowed", err.Error())
}

func containsName(name string, nsNames []types.NamespacedName) bool {
	for _, nsName := range nsNames {
		if nsName.Name == name {
			return true
		}
	}
	return false
}

// configureBackupResources ensures all the dependent resources for the Backup configuration
// are created in the mocked client. This includes MongoDB resources for OplogStores, S3 credentials secrets
// MongodbUsers and their credentials secrets.
func configureBackupResources(ctx context.Context, m kubernetesClient.Client, testOm *omv1.MongoDBOpsManager) {
	// configure S3 Secret
	for _, s3Config := range testOm.Spec.Backup.S3Configs {
		// skip if no secret ref is provided (valid for IRSA enabled deployments)
		if s3Config.S3SecretRef == nil {
			continue
		}

		s3Creds := secret.Builder().
			SetName(s3Config.S3SecretRef.Name).
			SetNamespace(testOm.Namespace).
			SetField(util.S3AccessKey, "s3AccessKey").
			SetField(util.S3SecretKey, "s3SecretKey").
			Build()
		_ = m.CreateSecret(ctx, s3Creds)
	}

	// create MDB resource for oplog configs
	for _, oplogConfig := range append(testOm.Spec.Backup.OplogStoreConfigs, testOm.Spec.Backup.BlockStoreConfigs...) {
		oplogStoreResource := mdbv1.NewReplicaSetBuilder().
			SetName(oplogConfig.MongoDBResourceRef.Name).
			SetNamespace(testOm.Namespace).
			SetVersion("3.6.9").
			SetMembers(3).
			EnableAuth([]mdbv1.AuthMode{util.SCRAM}).
			Build()

		_ = m.Create(ctx, oplogStoreResource)

		// create user for mdb resource
		oplogStoreUser := DefaultMongoDBUserBuilder().
			SetResourceName(oplogConfig.MongoDBUserRef.Name).
			SetNamespace(testOm.Namespace).
			Build()

		_ = m.Create(ctx, oplogStoreUser)

		// create secret for user
		userPasswordSecret := secret.Builder().
			SetNamespace(testOm.Namespace).
			SetName(oplogStoreUser.Spec.PasswordSecretKeyRef.Name).
			SetField(oplogStoreUser.Spec.PasswordSecretKeyRef.Key, "KeJfV1ucQ_vZl").
			Build()

		_ = m.CreateSecret(ctx, userPasswordSecret)
	}
}

func defaultTestOmReconciler(ctx context.Context, t *testing.T, imageUrls images.ImageUrls, initDatabaseVersion, initOpsManagerImageVersion string, opsManager *omv1.MongoDBOpsManager, globalMemberClustersMap map[string]client.Client, omConnectionFactory *om.CachedOMConnectionFactory, arch architectures.DefaultArchitecture) (*OpsManagerReconciler, kubernetesClient.Client, *MockedInitializer) {
	kubeClient := mock.NewEmptyFakeClientWithInterceptor(omConnectionFactory, opsManager.DeepCopy())

	// create an admin user secret
	data := map[string]string{"Username": "jane.doe@g.com", "Password": "pwd", "FirstName": "Jane", "LastName": "Doe"}

	s := secret.Builder().
		SetName(opsManager.Spec.AdminSecret).
		SetNamespace(opsManager.Namespace).
		SetStringMapToData(data).
		SetLabels(map[string]string{}).
		SetOwnerReferences(kube.BaseOwnerReference(opsManager)).
		Build()

	initializer := &MockedInitializer{expectedOmURL: opsManager.CentralURL(), t: t}

	reconciler := NewOpsManagerReconciler(ctx, kubeClient, globalMemberClustersMap, imageUrls, initDatabaseVersion, initOpsManagerImageVersion, arch, "", "", corev1.PullNever, omConnectionFactory.GetConnectionFunc, initializer, func(baseUrl string, user string, publicApiKey string, ca *string) api.OpsManagerAdmin {
		if api.CurrMockedAdmin == nil {
			api.CurrMockedAdmin = api.NewMockedAdminProvider(baseUrl, user, publicApiKey, true).(*api.MockedOmAdmin)
		}
		return api.CurrMockedAdmin
	})

	assert.NoError(t, reconciler.client.CreateSecret(ctx, s))
	return reconciler, kubeClient, initializer
}

func DefaultOpsManagerBuilder() *omv1.OpsManagerBuilder {
	spec := omv1.MongoDBOpsManagerSpec{
		Version:     "7.0.0",
		AppDB:       omv1.DefaultAppDbBuilder().Build(),
		AdminSecret: "om-admin",
	}
	resource := omv1.MongoDBOpsManager{Spec: spec, ObjectMeta: metav1.ObjectMeta{Name: "test-om", Namespace: mock.TestNamespace}}
	return omv1.NewOpsManagerBuilderFromResource(resource)
}

type MockedInitializer struct {
	mu                sync.RWMutex
	currentUsers      []api.User
	expectedAPIError  *apierror.Error
	expectedOmURL     string
	expectedCaContent *string
	t                 *testing.T
	numberOfCalls     int
	skipChecks        bool
}

func (o *MockedInitializer) TryCreateUser(_ context.Context, omUrl string, _ string, user api.User, ca *string) (api.OpsManagerKeyPair, error) {
	o.mu.Lock()
	defer o.mu.Unlock()

	o.numberOfCalls++
	if !o.skipChecks {
		assert.Equal(o.t, o.expectedOmURL, omUrl)
	}

	if o.expectedCaContent != nil {
		assert.Equal(o.t, *o.expectedCaContent, *ca)
	}
	if o.expectedAPIError != nil {
		return api.OpsManagerKeyPair{}, o.expectedAPIError
	}
	// OM logic: any number of users is created. But we cannot of course create the user with the same name
	if !o.skipChecks {
		for _, v := range o.currentUsers {
			if v.Username == user.Username {
				return api.OpsManagerKeyPair{}, apierror.NewErrorWithCode(apierror.UserAlreadyExists)
			}
		}
	}
	o.currentUsers = append(o.currentUsers, user)

	return api.OpsManagerKeyPair{
		PublicKey:  user.Username,
		PrivateKey: user.Username + "-key",
	}, nil
}

func addKMIPTestResources(ctx context.Context, client client.Client, om *omv1.MongoDBOpsManager, mdbName, clientCertificatePrefixName string) {
	mdb := mdbv1.NewReplicaSetBuilder().SetBackup(mdbv1.Backup{
		Mode: "enabled",
		Encryption: &mdbv1.Encryption{
			Kmip: &mdbv1.KmipConfig{
				Client: v1.KmipClientConfig{
					ClientCertificatePrefix: clientCertificatePrefixName,
				},
			},
		},
	}).SetName(mdbName).Build()
	_ = client.Create(ctx, mdb)

	mockCert, mockKey := createMockCertAndKeyBytes()

	ca := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      om.Spec.Backup.Encryption.Kmip.Server.CA,
			Namespace: om.Namespace,
		},
	}
	ca.Data = map[string]string{}
	ca.Data["ca.pem"] = string(mockCert)
	_ = client.Create(ctx, ca)

	clientCertificate := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      mdb.GetBackupSpec().Encryption.Kmip.Client.ClientCertificateSecretName(mdb.GetName()),
			Namespace: om.Namespace,
		},
	}
	clientCertificate.Data = map[string][]byte{}
	clientCertificate.Data["tls.key"] = mockKey
	clientCertificate.Data["tls.crt"] = mockCert
	_ = client.Create(ctx, clientCertificate)

	clientCertificatePassword := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      mdb.GetBackupSpec().Encryption.Kmip.Client.ClientCertificatePasswordSecretName(mdb.GetName()),
			Namespace: om.Namespace,
		},
	}
	clientCertificatePassword.Data = map[string]string{
		mdb.GetBackupSpec().Encryption.Kmip.Client.ClientCertificatePasswordKeyName(): "test",
	}
	_ = client.Create(ctx, clientCertificatePassword)
}

func addAppDBTLSResources(ctx context.Context, client client.Client, secretName string) {
	// Let's create a secret with Certificates and private keys!
	certSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      secretName,
			Namespace: mock.TestNamespace,
		},
	}

	certs := map[string][]byte{}
	certs["tls.crt"], certs["tls.key"] = createMockCertAndKeyBytes()

	certSecret.Data = certs
	_ = client.Create(ctx, certSecret)
}

func withExternalAppDBRef(om *omv1.MongoDBOpsManager, ref *omv1.ExternalAppDBRef) *omv1.MongoDBOpsManager {
	if ref.Namespace == "" {
		ref.Namespace = om.Namespace
	}
	om.Spec.ExternalAppDBRef = ref
	return om
}

func TestOpsManagerReconcile_ExternalAppDBRef_SkipsInternalAppDBReconciliation(t *testing.T) {
	ctx := context.Background()

	externalAppDB := mdbv1.NewReplicaSetBuilder().
		SetName("test-om-db").
		SetNamespace(mock.TestNamespace).
		SetVersion("6.0.0").
		Build()
	externalAppDB.Spec.Role = mdbv1.RoleAppDB

	testOm := withExternalAppDBRef(DefaultOpsManagerBuilder().Build(), &omv1.ExternalAppDBRef{
		Name: "test-om-db",
		Kind: "MongoDB",
	})

	omConnectionFactory := om.NewDefaultCachedOMConnectionFactory()
	reconciler, kubeClient, _ := defaultTestOmReconciler(ctx, t, nil, "", "", testOm, nil, omConnectionFactory, architectures.NonStatic)
	require.NoError(t, reconciler.client.Create(ctx, externalAppDB))

	_, err := reconciler.Reconcile(ctx, requestFromObject(testOm))
	require.NoError(t, err)

	appDBSts := appsv1.StatefulSet{}
	err = kubeClient.Get(ctx, kube.ObjectKey(testOm.Namespace, testOm.Spec.AppDB.Name()), &appDBSts)
	assert.True(t, apiErrors.IsNotFound(err), "expected internal AppDB StatefulSet to not be created, got err=%v", err)
}

func TestOpsManagerReconcile_NoExternalAppDBRef_StillReconcilesInternalAppDB(t *testing.T) {
	ctx := context.Background()
	testOm := DefaultOpsManagerBuilder().
		AddOplogStoreConfig("oplog-store-1", "my-user", types.NamespacedName{Name: "config-1-mdb", Namespace: mock.TestNamespace}).
		AddBlockStoreConfig("block-store-config-1", "my-user", types.NamespacedName{Name: "config-1-mdb", Namespace: mock.TestNamespace}).
		Build()
	require.Nil(t, testOm.Spec.ExternalAppDBRef)

	omConnectionFactory := om.NewDefaultCachedOMConnectionFactory()
	reconciler, client, _ := defaultTestOmReconciler(ctx, t, nil, "", "", testOm, nil, omConnectionFactory, architectures.NonStatic)
	configureBackupResources(ctx, client, testOm)

	checkOMReconciliationSuccessful(ctx, t, reconciler, testOm, reconciler.client)

	appDBSts := appsv1.StatefulSet{}
	err := client.Get(ctx, kube.ObjectKey(testOm.Namespace, testOm.Spec.AppDB.Name()), &appDBSts)
	require.NoError(t, err, "internal AppDB StatefulSet should still be created when externalApplicationDatabaseRef is not set")
}

func TestOpsManagerReconcile_InvalidExternalAppDBRef_FailsReconcile(t *testing.T) {
	ctx := context.Background()

	testOm := withExternalAppDBRef(DefaultOpsManagerBuilder().Build(), &omv1.ExternalAppDBRef{
		Name: "wrong-name",
		Kind: "MongoDB",
	})

	omConnectionFactory := om.NewDefaultCachedOMConnectionFactory()
	reconciler, kubeClient, _ := defaultTestOmReconciler(ctx, t, nil, "", "", testOm, nil, omConnectionFactory, architectures.NonStatic)

	res, err := reconciler.Reconcile(ctx, requestFromObject(testOm))
	require.NoError(t, err)
	assert.Equal(t, reconcile.Result{}, res)

	require.NoError(t, kubeClient.Get(ctx, kube.ObjectKeyFromApiObject(testOm), testOm))
	assert.Equal(t, status.PhaseFailed, testOm.GetPhase())

	appDBSts := appsv1.StatefulSet{}
	err = kubeClient.Get(ctx, kube.ObjectKey(testOm.Namespace, testOm.Spec.AppDB.Name()), &appDBSts)
	assert.True(t, apiErrors.IsNotFound(err), "expected internal AppDB StatefulSet to not be created when validation fails")
}

func TestReconcile_ExternalAppDBRef_NeverCreatesInternalPasswordSecret(t *testing.T) {
	ctx := context.Background()

	externalAppDB := mdbv1.NewReplicaSetBuilder().
		SetName("test-om-db").
		SetNamespace(mock.TestNamespace).
		SetVersion("6.0.0").
		SetMembers(3).
		Build()
	externalAppDB.Spec.Role = mdbv1.RoleAppDB

	testOm := withExternalAppDBRef(DefaultOpsManagerBuilder().Build(), &omv1.ExternalAppDBRef{
		Name: "test-om-db",
		Kind: "MongoDB",
	})

	omConnectionFactory := om.NewDefaultCachedOMConnectionFactory()
	reconciler, kubeClient, _ := defaultTestOmReconciler(ctx, t, nil, "", "", testOm, nil, omConnectionFactory, architectures.NonStatic)
	require.NoError(t, reconciler.client.Create(ctx, externalAppDB))
	require.NoError(t, reconciler.client.CreateSecret(ctx, secret.Builder().
		SetName(omv1.OpsManagerUserPasswordSecretName("test-om-db")).
		SetNamespace(testOm.Namespace).
		SetField(util.OpsManagerPasswordKey, "test-password").
		Build()))

	_, _ = reconciler.Reconcile(ctx, requestFromObject(testOm))

	// the shared password secret ("test-om-db-om-password") is the same secret
	// GetOpsManagerUserPasswordSecretName() would compute for internal AppDB, since
	// externalApplicationDatabaseRef.Name is required to equal AppDBSpec.Name(). If
	// ensureAppDbPassword had run unconditionally, it would either overwrite this
	// value or fail to find automation-config resources it expects — asserting the
	// pre-seeded password is unchanged proves that internal path never ran.
	assert.Equal(t, testOm.Spec.AppDB.GetOpsManagerUserPasswordSecretName(), omv1.OpsManagerUserPasswordSecretName("test-om-db"),
		"test assumption: internal and shared password secret names must coincide")

	result := corev1.Secret{}
	require.NoError(t, kubeClient.Get(ctx, kube.ObjectKey(testOm.Namespace, omv1.OpsManagerUserPasswordSecretName("test-om-db")), &result))
	assert.Equal(t, "test-password", string(result.Data[util.OpsManagerPasswordKey]))
}

func TestOpsManagerReconcile_ExternalAppDBRef_TLS_MountsAppDBCAVolume(t *testing.T) {
	ctx := context.Background()

	externalAppDB := mdbv1.NewReplicaSetBuilder().
		SetName("test-om-db").
		SetNamespace(mock.TestNamespace).
		SetVersion("6.0.0").
		SetMembers(3).
		SetSecurityTLSEnabled().
		Build()
	externalAppDB.Spec.Role = mdbv1.RoleAppDB
	externalAppDB.Spec.Security.TLSConfig.CA = "app-db-issuer-ca"

	testOm := withExternalAppDBRef(DefaultOpsManagerBuilder().Build(), &omv1.ExternalAppDBRef{
		Name: "test-om-db",
		Kind: "MongoDB",
	})

	omConnectionFactory := om.NewDefaultCachedOMConnectionFactory()
	reconciler, kubeClient, _ := defaultTestOmReconciler(ctx, t, nil, "", "", testOm, nil, omConnectionFactory, architectures.NonStatic)
	require.NoError(t, reconciler.client.Create(ctx, externalAppDB))
	// the ownership gate waits for the external AppDB StatefulSet to exist before the OM deploys
	externalAppDBSts := DefaultStatefulSetBuilder().SetName("test-om-db").SetLabels(map[string]string{util.MongoDBResourceOwnerLabel: "test-om-db"}).Build()
	require.NoError(t, reconciler.client.Create(ctx, &externalAppDBSts))
	require.NoError(t, reconciler.client.CreateSecret(ctx, secret.Builder().
		SetName(omv1.OpsManagerUserPasswordSecretName("test-om-db")).
		SetNamespace(testOm.Namespace).
		SetField(util.OpsManagerPasswordKey, "test-password").
		Build()))

	_, err := reconciler.Reconcile(ctx, requestFromObject(testOm))
	require.NoError(t, err)

	omSts := appsv1.StatefulSet{}
	require.NoError(t, kubeClient.Get(ctx, kube.ObjectKey(testOm.Namespace, testOm.Name), &omSts))

	var caVolume *corev1.Volume
	for i := range omSts.Spec.Template.Spec.Volumes {
		if omSts.Spec.Template.Spec.Volumes[i].Name == "appdb-ca-certificate" {
			caVolume = &omSts.Spec.Template.Spec.Volumes[i]
		}
	}
	require.NotNil(t, caVolume, "expected appdb-ca-certificate volume on OM StatefulSet when external AppDB has TLS enabled")
	require.NotNil(t, caVolume.ConfigMap)
	assert.Equal(t, "app-db-issuer-ca", caVolume.ConfigMap.Name)
}

func addOMTLSResources(ctx context.Context, client client.Client, secretName string) {
	// Let's create a secret with Certificates and private keys!
	certSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      secretName,
			Namespace: mock.TestNamespace,
		},
	}

	certs := map[string][]byte{}
	certs["tls.crt"], certs["tls.key"] = createMockCertAndKeyBytes()

	certSecret.Data = certs
	_ = client.Create(ctx, certSecret)
}

func newManagedCertificateKubeClient(t *testing.T, objects ...client.Object) kubernetesClient.Client {
	t.Helper()
	return newManagedCertificateKubeClientWithInterceptor(t, interceptor.Funcs{}, objects...)
}

func newManagedCertificateKubeClientWithInterceptor(t *testing.T, funcs interceptor.Funcs, objects ...client.Object) kubernetesClient.Client {
	t.Helper()
	scheme, err := v1.SchemeBuilder.Build()
	require.NoError(t, err)
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, appsv1.AddToScheme(scheme))
	require.NoError(t, certmanagerv1.AddToScheme(scheme))

	return kubernetesClient.NewClient(fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&omv1.MongoDBOpsManager{}).
		WithObjects(objects...).
		WithInterceptorFuncs(funcs).
		Build())
}

func newManagedCertificateTestReconciler(ctx context.Context, c kubernetesClient.Client) *OpsManagerReconciler {
	return NewOpsManagerReconciler(ctx, c, nil, images.ImageUrls{}, "", "", architectures.NonStatic, "", "", corev1.PullNever, om.NewOpsManagerConnection, nil, nil)
}

func newManagedCertificateTestHelper(t *testing.T, r *OpsManagerReconciler, opsManager *omv1.MongoDBOpsManager) *OpsManagerReconcilerHelper {
	t.Helper()
	helper, err := NewOpsManagerReconcilerHelper(t.Context(), r, opsManager, r.memberClustersMap, zap.S())
	require.NoError(t, err)
	return helper
}

func newManagedCertificateTestOM() *omv1.MongoDBOpsManager {
	opsManager := DefaultOpsManagerBuilder().
		SetName("managed-om").
		SetNamespace(mock.TestNamespace).
		SetAppDbMembers(1).
		SetBackup(omv1.MongoDBOpsManagerBackup{Enabled: true, Members: 1}).
		Build()
	opsManager.UID = types.UID("managed-om-uid")
	opsManager.Generation = 1
	opsManager.Spec.Security = &omv1.MongoDBOpsManagerSecurity{ManagedCertificate: &omv1.ManagedCertificate{}}
	return opsManager
}

// TestOpsManagerManagedBackupCertificateWithExternalAppDB verifies that an independently
// configured managed queryable-backup certificate is still prepared when the AppDB is external
// and Ops Manager HTTPS is not operator-managed.
func TestOpsManagerManagedBackupCertificateWithExternalAppDB(t *testing.T) {
	ctx := t.Context()
	om := newManagedCertificateTestOM()
	om.Spec.Security = nil
	om.Spec.Backup.ManagedCertificate = &omv1.ManagedCertificate{}
	withExternalAppDBRef(om, &omv1.ExternalAppDBRef{Name: "external-appdb", Kind: omv1.ExternalAppDBRefKindMongoDB})
	c := newManagedCertificateKubeClient(t, om)
	r := newManagedCertificateTestReconciler(ctx, c)
	r.certManagerReadiness = certspkg.CertManagerReadiness{Ready: true}

	result, blocked, err := r.prepareManagedCertificates(ctx, om, newManagedCertificateTestHelper(t, r, om), zap.S())
	require.NoError(t, err)
	assert.True(t, blocked, "queryable-backup issuance must gate subsequent reconciliation")
	assert.NotZero(t, result.RequeueAfter)
	certificate := getManagedCertificateObject(t, ctx, c, om.QueryableBackupCertificateSecretName())
	assert.Contains(t, certificate.Spec.DNSNames, "managed-om-backup-daemon-0.managed-om-backup-daemon-svc.my-namespace.svc.cluster.local")
	assert.False(t, om.IsTLSEnabled(), "queryable-backup TLS must not imply Ops Manager HTTPS")
}

func TestOpsManagerManagedQueryablePreparation(t *testing.T) {
	ctx := t.Context()
	for _, tc := range []struct {
		name    string
		enabled bool
		managed bool
		ready   bool
	}{
		{name: "managed backup", enabled: true, managed: true, ready: true},
		{name: "disabled backup without cert-manager", managed: true},
		{name: "disabled backup with cert-manager", managed: true, ready: true},
		{name: "BYO without cert-manager", enabled: true},
		{name: "managed backup without cert-manager", enabled: true, managed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			om := newManagedCertificateTestOM()
			om.Spec.Security = nil
			om.Spec.Backup.Enabled = tc.enabled
			if tc.managed {
				om.Spec.Backup.ManagedCertificate = &omv1.ManagedCertificate{}
			}
			c := newManagedCertificateKubeClient(t, om)
			r := newManagedCertificateTestReconciler(ctx, c)
			r.certManagerReadiness = certspkg.CertManagerReadiness{Ready: tc.ready}
			helper, err := NewOpsManagerReconcilerHelper(ctx, r, om, nil, zap.S())
			require.NoError(t, err)
			_, blocked, err := r.prepareManagedCertificates(ctx, om, helper, zap.S())
			require.NoError(t, err)
			assert.Equal(t, tc.enabled && tc.managed, blocked)
			if !tc.enabled || !tc.managed || !tc.ready {
				assert.Empty(t, listManagedCertificateObjects(t, ctx, c))
				return
			}
			certificate := getManagedCertificateObject(t, ctx, c, "managed-om-managed-backup-cert")
			assert.Equal(t, []certmanagerv1.KeyUsage{certmanagerv1.UsageDigitalSignature, certmanagerv1.UsageKeyEncipherment, certmanagerv1.UsageServerAuth}, certificate.Spec.Usages)
			assert.Contains(t, certificate.Spec.DNSNames, "managed-om-svc.my-namespace.svc.cluster.local")
			assert.Contains(t, certificate.Spec.DNSNames, "managed-om-backup-daemon-0.managed-om-backup-daemon-svc.my-namespace.svc.cluster.local")
			assert.False(t, om.IsTLSEnabled(), "queryable TLS must not enable OM HTTPS")
		})
	}
}

func TestOpsManagerManagedQueryableSigningSubject(t *testing.T) {
	for _, tc := range []struct {
		name    string
		subject *mdbv1.X509Subject
		wantCN  string
		wantOrg []string
	}{
		{name: "default", wantCN: "MongoDB Queryable Backup"},
		{name: "empty override", subject: &mdbv1.X509Subject{}, wantCN: "MongoDB Queryable Backup"},
		{name: "empty slices", subject: &mdbv1.X509Subject{Organizations: []string{}}, wantCN: "MongoDB Queryable Backup"},
		{name: "user common name", subject: &mdbv1.X509Subject{CommonName: "customer-queryable"}, wantCN: "customer-queryable"},
		{name: "user organization only", subject: &mdbv1.X509Subject{Organizations: []string{"Customer"}}, wantOrg: []string{"Customer"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			om := newManagedCertificateTestOM()
			om.Spec.Security = nil
			om.Spec.Backup.ManagedCertificate = &omv1.ManagedCertificate{Subject: tc.subject}
			before := om.Spec.Backup.ManagedCertificate.DeepCopy()
			c := newManagedCertificateKubeClient(t, om)
			r := newManagedCertificateTestReconciler(ctx, c)
			r.certManagerReadiness = certspkg.CertManagerReadiness{Ready: true}
			helper, err := NewOpsManagerReconcilerHelper(ctx, r, om, nil, zap.S())
			require.NoError(t, err)
			r.ensureBackupCertAndCA(ctx, om, helper, zap.S())
			cert := getManagedCertificateObject(t, ctx, c, om.QueryableBackupCertificateSecretName())
			assert.Equal(t, tc.wantCN, cert.Spec.CommonName)
			if tc.wantOrg != nil {
				require.NotNil(t, cert.Spec.Subject)
				assert.Equal(t, tc.wantOrg, cert.Spec.Subject.Organizations)
			}
			assert.Equal(t, before, om.Spec.Backup.ManagedCertificate, "preparation must not mutate the user configuration")
			assert.False(t, cert.Spec.IsCA)
			assert.NotContains(t, cert.Spec.Usages, certmanagerv1.UsageClientAuth)
			assert.NotContains(t, cert.Spec.Usages, certmanagerv1.UsageCertSign)
		})
	}
}

func TestOpsManagerManagedQueryablePEM(t *testing.T) {
	ca, issue := managedTestCAWithDNSNames(t, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, "managed-om-svc.my-namespace.svc.cluster.local")
	crt, key := issue()
	_, otherKey := issue()
	for _, tc := range []struct {
		name string
		crt  []byte
		key  []byte
		ok   bool
	}{
		{name: "valid", crt: crt, key: key, ok: true},
		{name: "missing certificate", key: key},
		{name: "missing key", crt: crt},
		{name: "malformed certificate", crt: []byte("not a certificate"), key: key},
		{name: "mismatched key", crt: crt, key: otherKey},
		{name: "encrypted key", crt: crt, key: pem.EncodeToMemory(&pem.Block{Type: "ENCRYPTED PRIVATE KEY", Bytes: []byte("encrypted")})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			om := newManagedCertificateTestOM()
			om.Spec.Security = nil
			om.Spec.Backup.ManagedCertificate = &omv1.ManagedCertificate{}
			c := newManagedCertificateKubeClient(t, om)
			r := newManagedCertificateTestReconciler(ctx, c)
			r.certManagerReadiness = certspkg.CertManagerReadiness{Ready: true}
			helper, err := NewOpsManagerReconcilerHelper(ctx, r, om, nil, zap.S())
			require.NoError(t, err)
			require.False(t, r.ensureBackupCertAndCA(ctx, om, helper, zap.S()).status.IsOK())
			markAllManagedCertificatesReady(t, ctx, c)
			createSecretsForManagedCertificates(t, ctx, c, ca)
			source := &corev1.Secret{}
			require.NoError(t, c.Get(ctx, kube.ObjectKey(om.Namespace, om.QueryableBackupCertificateSecretName()), source))
			source.Type = corev1.SecretTypeTLS
			source.Data = map[string][]byte{"tls.crt": tc.crt, "tls.key": tc.key, "ca.crt": ca}
			require.NoError(t, c.Update(ctx, source))
			sourceBefore := source.DeepCopy()
			result := r.ensureBackupCertAndCA(ctx, om, helper, zap.S())
			derived := &corev1.Secret{}
			err = c.Get(ctx, kube.ObjectKey(om.Namespace, "managed-om-managed-backup-pem"), derived)
			if !tc.ok {
				assert.Equal(t, status.PhaseFailed, result.status.Phase())
				require.NotNil(t, result.condition)
				assert.Equal(t, "IssuanceFailed", result.condition.Reason)
				assert.True(t, apiErrors.IsNotFound(err))
				return
			}
			require.True(t, result.status.IsOK(), "%v", result.status)
			require.NoError(t, err)
			expected := string(crt) + string(key) + string(ca)
			assert.Equal(t, expected, string(derived.Data["queryable.pem"]))
			require.Len(t, derived.OwnerReferences, 1)
			assert.Equal(t, om.UID, derived.OwnerReferences[0].UID)
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(source), source))
			// The operator gives the secret an owner so it is deleted with the deployment, and leaves
			// the certificate in it alone.
			assert.Equal(t, sourceBefore.Data, source.Data, "cert-manager source must not be modified")
			assert.Equal(t, sourceBefore.Type, source.Type, "cert-manager source must not be modified")

			before := derived.DeepCopy()
			require.True(t, r.ensureBackupCertAndCA(ctx, om, helper, zap.S()).status.IsOK())
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(derived), derived))
			assert.Equal(t, before, derived, "unchanged material must not rewrite the Secret")

			renewedCRT, renewedKey := issue()
			source.Data["tls.crt"], source.Data["tls.key"] = renewedCRT, renewedKey
			require.NoError(t, c.Update(ctx, source))
			require.True(t, r.ensureBackupCertAndCA(ctx, om, helper, zap.S()).status.IsOK())
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(derived), derived))
			assert.NotEqual(t, before.Data, derived.Data)
			assert.Equal(t, string(renewedCRT)+string(renewedKey)+string(ca), string(derived.Data["queryable.pem"]))
		})
	}
}

func TestOpsManagerManagedQueryableConsumers(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		t.Run(fmt.Sprintf("enabled=%v", enabled), func(t *testing.T) {
			ctx := t.Context()
			om := newManagedCertificateTestOM()
			om.Spec.Security = nil
			om.Spec.Backup.Enabled = enabled
			om.Spec.Backup.ManagedCertificate = &omv1.ManagedCertificate{}
			om.Spec.Topology = mdbv1.ClusterTopologyMultiCluster
			data := map[string][]byte{"queryable.pem": []byte("managed PEM")}
			c := newManagedCertificateKubeClient(t, om, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "managed-om-managed-backup-pem", Namespace: om.Namespace}, Data: data})
			member := newManagedCertificateKubeClient(t)
			r := newManagedCertificateTestReconciler(ctx, c)
			helper := &OpsManagerReconcilerHelper{opsManager: om, memberClusters: []multicluster.MemberCluster{{Name: "member-a", Index: 3, Healthy: true, Active: true, Client: member, SecretClient: secrets.SecretClient{KubeClient: member}}}}
			r.ensureConfiguration(helper, &AppDBConfig{}, zap.S())
			assert.Equal(t, enabled, om.Spec.Configuration[util.BrsQueryablePem] == "/certs/queryable.pem")
			require.NoError(t, r.replicateQueryableBackupTLSSecretInMemberClusters(ctx, helper))
			copied := &corev1.Secret{}
			err := member.Get(ctx, kube.ObjectKey(om.Namespace, "managed-om-managed-backup-pem"), copied)
			if !enabled {
				assert.True(t, apiErrors.IsNotFound(err))
				return
			}
			require.NoError(t, err)
			assert.Equal(t, data, copied.Data)
			assert.Equal(t, certspkg.ManagedCertificateOwnerLabels(om), copied.Labels)
		})
	}
}

func TestOpsManagerManagedQueryableCopyLabelsAnExistingSecret(t *testing.T) {
	ctx := t.Context()
	om := newManagedCertificateTestOM()
	om.Spec.Security = nil
	om.Spec.Backup.Enabled = true
	om.Spec.Backup.ManagedCertificate = &omv1.ManagedCertificate{}
	om.Spec.Topology = mdbv1.ClusterTopologyMultiCluster
	data := map[string][]byte{"queryable.pem": []byte("managed PEM")}
	c := newManagedCertificateKubeClient(t, om, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "managed-om-managed-backup-pem", Namespace: om.Namespace}, Data: data})
	member := newManagedCertificateKubeClient(t, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "managed-om-managed-backup-pem", Namespace: om.Namespace}, Data: data})
	r := newManagedCertificateTestReconciler(ctx, c)
	helper := &OpsManagerReconcilerHelper{opsManager: om, memberClusters: []multicluster.MemberCluster{{Name: "member-a", Healthy: true, Client: member, SecretClient: secrets.SecretClient{KubeClient: member}}}}

	require.NoError(t, r.replicateQueryableBackupTLSSecretInMemberClusters(ctx, helper))

	copied := &corev1.Secret{}
	require.NoError(t, member.Get(ctx, kube.ObjectKey(om.Namespace, "managed-om-managed-backup-pem"), copied))
	assert.Equal(t, certspkg.ManagedCertificateOwnerLabels(om), copied.Labels)
	assert.Equal(t, data, copied.Data)
}

func TestOpsManagerUserSuppliedCertificateCopiesHaveNoOwnerUIDLabel(t *testing.T) {
	ctx := t.Context()
	om := newManagedCertificateTestOM()
	om.Spec.Security = &omv1.MongoDBOpsManagerSecurity{TLS: omv1.MongoDBOpsManagerTLS{CA: "user-om-ca"}}
	om.Spec.Backup.Enabled = true
	om.Spec.Backup.QueryableBackupSecretRef = omv1.SecretRef{Name: "user-queryable"}
	om.Spec.Topology = mdbv1.ClusterTopologyMultiCluster
	om.SetUID("user-supplied-uid")

	ca := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "user-om-ca", Namespace: om.Namespace, UID: "user-ca"}, Data: map[string]string{"mms-ca.crt": "user ca"}}
	pem := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "user-queryable", Namespace: om.Namespace, UID: "user-pem"}, Data: map[string][]byte{"queryable.pem": []byte("user pem")}}
	c := newManagedCertificateKubeClient(t, om, ca, pem)
	member := newManagedCertificateKubeClient(t)
	r := newManagedCertificateTestReconciler(ctx, c)
	helper := &OpsManagerReconcilerHelper{opsManager: om, memberClusters: []multicluster.MemberCluster{{Name: "member-a", Healthy: true, Client: member, SecretClient: secrets.SecretClient{KubeClient: member}}}}

	require.NoError(t, r.replicateTLSCAInMemberClusters(ctx, helper))
	require.NoError(t, r.replicateQueryableBackupTLSSecretInMemberClusters(ctx, helper))

	copiedCA := &corev1.ConfigMap{}
	require.NoError(t, member.Get(ctx, kube.ObjectKey(om.Namespace, "user-om-ca"), copiedCA))
	assert.NotContains(t, copiedCA.Labels, util.ManagedCertificateOwnerUIDLabel)

	copiedPEM := &corev1.Secret{}
	require.NoError(t, member.Get(ctx, kube.ObjectKey(om.Namespace, "user-queryable"), copiedPEM))
	assert.NotContains(t, copiedPEM.Labels, util.ManagedCertificateOwnerUIDLabel)
}

func TestOpsManagerQueryableReplicationPreservesSourceAndRolloutHash(t *testing.T) {
	for _, tt := range []struct {
		name    string
		managed bool
		pem     string
	}{
		{name: "managed", managed: true, pem: "leaf\nkey\nCA\n"},
		{name: "managed without final newline", managed: true, pem: "leaf\nkey\nCA"},
		{name: "BYO", pem: "leaf\nkey\nCA\n"},
		{name: "BYO without final newline", pem: "leaf\nkey\nCA"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			manager := newManagedCertificateTestOM()
			manager.Spec.Security = nil
			manager.Spec.Topology = mdbv1.ClusterTopologyMultiCluster
			if tt.managed {
				manager.Spec.Backup.ManagedCertificate = &omv1.ManagedCertificate{}
			} else {
				manager.Spec.Backup.QueryableBackupSecretRef = omv1.SecretRef{Name: "byo-queryable"}
			}
			source := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name: manager.QueryableBackupTLSSecretName(), Namespace: manager.Namespace,
					UID: types.UID("source-pem"), OwnerReferences: kube.BaseOwnerReference(manager),
					Labels: map[string]string{"retain": "source-label"}, Annotations: map[string]string{"retain": "source-annotation"},
				},
				Type: corev1.SecretTypeOpaque,
				Data: map[string][]byte{"queryable.pem": []byte(tt.pem)},
			}
			central := newManagedCertificateKubeClient(t, manager, source)
			remote := newManagedCertificateKubeClient(t)
			centralMember := multicluster.MemberCluster{Name: "shared-central", Index: 0, Healthy: true, Active: true, Client: central, SecretClient: secrets.SecretClient{KubeClient: central}}
			helper := &OpsManagerReconcilerHelper{
				opsManager: manager,
				memberClusters: []multicluster.MemberCluster{
					centralMember,
					{Name: "remote", Index: 1, Healthy: true, Active: true, Client: remote, SecretClient: secrets.SecretClient{KubeClient: remote}},
				},
			}
			r := newManagedCertificateTestReconciler(ctx, central)
			key := kube.ObjectKey(manager.Namespace, source.Name)
			var previousCopy corev1.Secret
			var previousHash string
			for _, material := range []string{tt.pem, "renewed\nkey\nCA\n"} {
				source.Data["queryable.pem"] = []byte(material)
				if previousCopy.Name != "" {
					require.NoError(t, central.UpdateSecret(ctx, *source))
				}
				persistedSource, err := central.GetSecret(ctx, key)
				require.NoError(t, err)
				before, err := operatorConstruct.OpsManagerStatefulSet(ctx, r.SecretClient, manager, centralMember, zap.S())
				require.NoError(t, err)
				if tt.managed && previousHash != "" {
					assert.NotEqual(t, previousHash, before.Spec.Template.Annotations["queryableBackupPemHash"], "renewal must change the rollout hash")
				}
				for attempt := range 2 {
					require.NoError(t, r.replicateQueryableBackupTLSSecretInMemberClusters(ctx, helper))
					afterSource, err := central.GetSecret(ctx, key)
					require.NoError(t, err)
					assert.Equal(t, persistedSource, afterSource, "replication must leave source bytes, metadata and resource version untouched")
					copied, err := remote.GetSecret(ctx, key)
					require.NoError(t, err)
					assert.Equal(t, source.Data, copied.Data, "members must receive the exact PEM bytes")
					assert.Empty(t, copied.OwnerReferences, "a member copy must not reference a central owner")
					if attempt > 0 {
						assert.Equal(t, previousCopy, copied, "unchanged replication must not rewrite the member Secret")
					}
					after, err := operatorConstruct.OpsManagerStatefulSet(ctx, r.SecretClient, manager, centralMember, zap.S())
					require.NoError(t, err)
					assert.Equal(t, before.Spec.Template.Annotations, after.Spec.Template.Annotations, "replication must not trigger a rollout")
					previousCopy = copied
				}
				previousHash = before.Spec.Template.Annotations["queryableBackupPemHash"]
				*source = persistedSource
			}
		})
	}
}

func TestOpsManagerQueryableReplicationDoesNotRevertConcurrentRenewal(t *testing.T) {
	ctx := t.Context()
	manager := newManagedCertificateTestOM()
	manager.Spec.Topology = mdbv1.ClusterTopologyMultiCluster
	manager.Spec.Backup.ManagedCertificate = &omv1.ManagedCertificate{}
	key := kube.ObjectKey(manager.Namespace, manager.QueryableBackupTLSSecretName())
	source := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace, UID: types.UID("source-pem"), OwnerReferences: kube.BaseOwnerReference(manager)},
		Data:       map[string][]byte{"queryable.pem": []byte("original\n")},
	}
	rotated := false
	var renewedSource *corev1.Secret
	central := newManagedCertificateKubeClientWithInterceptor(t, interceptor.Funcs{
		Get: func(ctx context.Context, inner client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if err := inner.Get(ctx, key, obj, opts...); err != nil {
				return err
			}
			if s, ok := obj.(*corev1.Secret); ok && s.Name == source.Name && !rotated {
				rotated = true
				renewedSource = s.DeepCopy()
				renewedSource.Data["queryable.pem"] = []byte("renewed\n")
				require.NoError(t, inner.Update(ctx, renewedSource))
			}
			return nil
		},
	}, source)
	remote := newManagedCertificateKubeClient(t)
	r := newManagedCertificateTestReconciler(ctx, central)
	helper := &OpsManagerReconcilerHelper{
		opsManager: manager,
		memberClusters: []multicluster.MemberCluster{
			{Name: "shared-central", Client: central, SecretClient: secrets.SecretClient{KubeClient: central}, Healthy: true},
			{Name: "remote", Client: remote, SecretClient: secrets.SecretClient{KubeClient: remote}, Healthy: true},
		},
	}
	for _, want := range []string{"original\n", "renewed\n"} {
		require.NoError(t, r.replicateQueryableBackupTLSSecretInMemberClusters(ctx, helper))
		persistedSource, err := central.GetSecret(ctx, key)
		require.NoError(t, err)
		assert.Equal(t, *renewedSource, persistedSource, "replication must never revert a concurrently renewed source")
		copied, err := remote.GetSecret(ctx, key)
		require.NoError(t, err)
		assert.Equal(t, []byte(want), copied.Data["queryable.pem"])
	}
}

func TestOpsManagerQueryableBYODisabledCompatibility(t *testing.T) {
	ctx := t.Context()
	om := newManagedCertificateTestOM()
	om.Spec.Security = nil
	om.Spec.Backup.Enabled = false
	om.Spec.Backup.QueryableBackupSecretRef.Name = "byo-queryable"
	om.Spec.Topology = mdbv1.ClusterTopologyMultiCluster
	data := map[string][]byte{"queryable.pem": []byte("BYO PEM")}
	c := newManagedCertificateKubeClient(t, om, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "byo-queryable", Namespace: om.Namespace}, Data: data})
	member := newManagedCertificateKubeClient(t)
	r := newManagedCertificateTestReconciler(ctx, c)
	helper := &OpsManagerReconcilerHelper{opsManager: om, memberClusters: []multicluster.MemberCluster{{Name: "member-a", Index: 3, Healthy: true, Active: true, Client: member, SecretClient: secrets.SecretClient{KubeClient: member}}}}
	r.ensureConfiguration(helper, &AppDBConfig{}, zap.S())
	assert.Equal(t, "/certs/queryable.pem", om.Spec.Configuration[util.BrsQueryablePem])
	require.NoError(t, r.replicateQueryableBackupTLSSecretInMemberClusters(ctx, helper))
	copied := &corev1.Secret{}
	require.NoError(t, member.Get(ctx, kube.ObjectKey(om.Namespace, "byo-queryable"), copied))
	assert.Equal(t, data, copied.Data)
}

func TestOpsManagerManagedQueryableCAValidation(t *testing.T) {
	ca, issue := managedTestCAWithDNSNames(t, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, "proxy.example.com")
	crt, key := issue()
	wrongCA, _ := createMockCertAndKeyBytes()
	for _, tc := range []struct {
		name        string
		ca          []byte
		phase       status.Phase
		wantMessage string
	}{
		{name: "valid", ca: ca, phase: status.PhaseRunning},
		{name: "missing bundle", phase: status.PhasePending, wantMessage: "Waiting for the queryable-backup CA bundle"},
		{name: "malformed bundle", ca: []byte("not a CA"), phase: status.PhaseFailed, wantMessage: "queryable-backup CA bundle contains invalid PEM"},
		{name: "partially malformed bundle", ca: append(append([]byte{}, ca...), []byte("not a CA")...), phase: status.PhaseFailed, wantMessage: "queryable-backup CA bundle contains invalid PEM"},
		{name: "unrelated CA", ca: wrongCA, phase: status.PhaseFailed, wantMessage: "queryable-backup certificate is not trusted by its CA bundle: x509: certificate signed by unknown authority"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			om := newManagedCertificateTestOM()
			om.Spec.Backup.ManagedCertificate = &omv1.ManagedCertificate{}
			objects := []client.Object{om, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: om.QueryableBackupCertificateSecretName(), Namespace: om.Namespace}, Data: map[string][]byte{"tls.crt": crt, "tls.key": key}}}
			if tc.ca != nil {
				objects = append(objects, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: om.ManagedBackupCABundleConfigMapName(), Namespace: om.Namespace}, Data: map[string]string{util.CaCertMMS: string(tc.ca)}})
			}
			c := newManagedCertificateKubeClient(t, objects...)
			r := newManagedCertificateTestReconciler(ctx, c)
			result := r.ensureManagedQueryablePEM(ctx, om, zap.S())
			assert.Equal(t, tc.phase, result.Phase())
			if tc.phase != status.PhaseRunning {
				assert.Contains(t, result.Message(), tc.wantMessage)
				derived := &corev1.Secret{}
				assert.True(t, apiErrors.IsNotFound(c.Get(ctx, kube.ObjectKey(om.Namespace, om.QueryableBackupTLSSecretName()), derived)))
			} else {
				assert.Empty(t, result.Message())
			}
		})
	}
}

// TestOpsManagerManagedQueryablePEMUpdateRollsPodTemplates: Ops Manager loads queryable.pem into
// its query proxy only at startup but signs the query client certificates with the key of the
// mounted file, so a renewed or re-bundled queryable.pem must roll the pods.
func TestOpsManagerManagedQueryablePEMUpdateRollsPodTemplates(t *testing.T) {
	ctx := t.Context()
	om := newManagedCertificateTestOM()
	om.Spec.Security = nil
	om.Spec.Backup.ManagedCertificate = &omv1.ManagedCertificate{}
	derived := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "managed-om-managed-backup-pem", Namespace: om.Namespace}, Data: map[string][]byte{"queryable.pem": []byte("first PEM")}}
	c := newManagedCertificateKubeClient(t, om, derived)
	r := newManagedCertificateTestReconciler(ctx, c)
	helper, err := NewOpsManagerReconcilerHelper(ctx, r, om, nil, zap.S())
	require.NoError(t, err)
	mc := helper.GetMemberClusters()[0]
	appdb := &AppDBConfig{ConnectionString: "mongodb://appdb:27017"}
	for name, build := range map[string]func() (*appsv1.StatefulSet, error){
		"OM proxy": func() (*appsv1.StatefulSet, error) {
			return r.createOpsManagerStatefulsetInMemberCluster(ctx, helper, appdb, mc, "init-image", "om-image", zap.S())
		},
		"backup daemon": func() (*appsv1.StatefulSet, error) {
			return r.createBackupDaemonStatefulset(ctx, helper, appdb, mc, "init-image", "om-image", zap.S())
		},
	} {
		t.Run(name, func(t *testing.T) {
			first, err := build()
			require.NoError(t, err)
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(first), first))
			same, err := build()
			require.NoError(t, err)
			assert.Equal(t, first.Spec.Template, same.Spec.Template)
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(derived), derived))
			derived.Data["queryable.pem"] = append(derived.Data["queryable.pem"], []byte(" renewed")...)
			require.NoError(t, c.Update(ctx, derived))
			renewed, err := build()
			require.NoError(t, err)
			assert.NotEqual(t, first.Spec.Template, renewed.Spec.Template, "PEM updates must roll the pods")
			renewed.Spec.Template.Annotations = first.Spec.Template.Annotations
			assert.Equal(t, first.Spec.Template, renewed.Spec.Template, "PEM updates must only change the pod template annotations")
		})
	}
}

func TestOpsManagerManagedQueryableWatches(t *testing.T) {
	ctx := t.Context()
	om := newManagedCertificateTestOM()
	om.Spec.Backup.ManagedCertificate = &omv1.ManagedCertificate{}
	c := newManagedCertificateKubeClient(t, om)
	r := newManagedCertificateTestReconciler(ctx, c)
	for range 2 {
		r.configureWatchersForDynamicResources(ctx, om, zap.S())
		for _, name := range []string{"managed-om-managed-backup-cert", "managed-om-managed-backup-pem"} {
			assert.Contains(t, r.resourceWatcher.GetWatchedResources()[watch.Object{ResourceType: watch.Secret, Resource: kube.ObjectKey(om.Namespace, name)}], om.ObjectKey())
		}
	}
}

func TestOpsManagerManagedCertificateComponentWatches(t *testing.T) {
	ctx := t.Context()
	om := newManagedCertificateTestOM()
	om.Spec.AppDB.Security = &mdbv1.Security{ManagedCertificate: &mdbv1.ManagedCertificate{Server: &mdbv1.CertificateConfig{
		CA:                   &mdbv1.CARef{Name: "appdb-ca", Kind: "Secret", Key: "ca.crt"},
		AdditionalTrustedCAs: []mdbv1.CARef{{Name: "appdb-extra", Kind: "ConfigMap", Key: "ca.crt"}},
	}}}
	om.Spec.Backup.ManagedCertificate = &omv1.ManagedCertificate{CertificateConfig: mdbv1.CertificateConfig{
		CA:                   &mdbv1.CARef{Name: "backup-ca", Kind: "ConfigMap", Key: "ca.crt"},
		AdditionalTrustedCAs: []mdbv1.CARef{{Name: "backup-extra", Kind: "Secret", Key: "ca.crt"}},
	}}
	c := newManagedCertificateKubeClient(t, om)
	r := newManagedCertificateTestReconciler(ctx, c)

	r.configureWatchersForDynamicResources(ctx, om, zap.S())

	for _, expected := range []watch.Object{
		{ResourceType: watch.Secret, Resource: kube.ObjectKey(om.Namespace, "appdb-ca")},
		{ResourceType: watch.ConfigMap, Resource: kube.ObjectKey(om.Namespace, "appdb-extra")},
		{ResourceType: watch.ConfigMap, Resource: kube.ObjectKey(om.Namespace, "backup-ca")},
		{ResourceType: watch.Secret, Resource: kube.ObjectKey(om.Namespace, "backup-extra")},
	} {
		assert.Contains(t, r.resourceWatcher.GetWatchedResources()[expected], om.ObjectKey(), expected)
	}
}

func TestOpsManagerManagedCertificatePruneAnnotation(t *testing.T) {
	applied := func(pruneTarget string, pruneApplied, managed bool) componentCertificateResult {
		return componentCertificateResult{part: status.OpsManager, pruneTarget: pruneTarget, status: workflow.OK(), managed: managed, pruneApplied: pruneApplied}
	}

	for _, tc := range []struct {
		name        string
		annotation  string
		results     []componentCertificateResult
		wantRemoved bool
	}{
		{
			name:       "every requested managed component applied",
			annotation: "om, backup",
			results: []componentCertificateResult{
				applied(certspkg.OpsManagerPruneTargetOM, true, true),
				applied(certspkg.OpsManagerPruneTargetAppDB, false, false),
				applied(certspkg.OpsManagerPruneTargetBackup, true, true),
			},
			wantRemoved: true,
		},
		{
			name:       "one requested component refused the prune",
			annotation: "om, backup",
			results: []componentCertificateResult{
				applied(certspkg.OpsManagerPruneTargetOM, true, true),
				applied(certspkg.OpsManagerPruneTargetBackup, false, true),
			},
			wantRemoved: false,
		},
		{
			name:       "requested components are not enabled",
			annotation: "backup",
			results: []componentCertificateResult{
				applied(certspkg.OpsManagerPruneTargetOM, true, true),
				applied(certspkg.OpsManagerPruneTargetBackup, false, false),
			},
			wantRemoved: true,
		},
		{
			name:       "true covers the enabled components",
			annotation: "true",
			results: []componentCertificateResult{
				applied(certspkg.OpsManagerPruneTargetOM, true, true),
				applied(certspkg.OpsManagerPruneTargetAppDB, false, false),
				applied(certspkg.OpsManagerPruneTargetBackup, true, true),
			},
			wantRemoved: true,
		},
		{
			name:        "unknown tokens are left in place",
			annotation:  "yes",
			results:     []componentCertificateResult{applied(certspkg.OpsManagerPruneTargetOM, true, true)},
			wantRemoved: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			opsManager := newManagedCertificateTestOM()
			opsManager.Annotations = map[string]string{util.PrunePreviousCAAnnotation: tc.annotation}
			c := newManagedCertificateKubeClient(t, opsManager)
			reconciler := newManagedCertificateTestReconciler(ctx, c)

			_, blocked, err := reconciler.applyManagedCertificateResults(ctx, opsManager, tc.results, zap.S())
			require.NoError(t, err)
			assert.False(t, blocked)

			persisted := getPersistedManagedCertificateOM(t, ctx, c, opsManager)
			if tc.wantRemoved {
				assert.NotContains(t, persisted.Annotations, util.PrunePreviousCAAnnotation)
				return
			}
			assert.Equal(t, tc.annotation, persisted.Annotations[util.PrunePreviousCAAnnotation])
		})
	}
}

func readyManagementCertificateForOpsManager(t *testing.T, ctx context.Context, c kubernetesClient.Client, reconciler *OpsManagerReconciler, opsManager *omv1.MongoDBOpsManager, renewalTime *metav1.Time) {
	t.Helper()
	_, blocked, err := reconciler.prepareManagedCertificates(ctx, opsManager, newManagedCertificateTestHelper(t, reconciler, opsManager), zap.S())
	require.NoError(t, err)
	require.True(t, blocked)

	markAllManagedCertificatesReady(t, ctx, c)
	if renewalTime != nil {
		for _, certificate := range listManagedCertificateObjects(t, ctx, c) {
			if certificate.Name != opsManager.TLSCertificateSecretName() {
				continue
			}
			certificate.Status.RenewalTime = renewalTime
			require.NoError(t, c.Update(ctx, &certificate))
		}
	}
	ca, issue := managedOMTestCA(t)
	createSecretsForManagedCertificates(t, ctx, c, ca)
	issued := &corev1.Secret{}
	require.NoError(t, c.Get(ctx, kube.ObjectKey(opsManager.Namespace, opsManager.TLSCertificateSecretName()), issued))
	issued.Type = corev1.SecretTypeTLS
	issued.Data[corev1.TLSCertKey], issued.Data[corev1.TLSPrivateKeyKey] = issue()
	require.NoError(t, c.Update(ctx, issued))
}

func TestOpsManagerManagedCertificatePruneAnnotationFulfilled(t *testing.T) {
	ctx := t.Context()
	opsManager := newManagedCertificateTestOM()
	opsManager.Annotations = map[string]string{util.PrunePreviousCAAnnotation: "om"}
	c := newManagedCertificateKubeClient(t, opsManager)
	reconciler := newManagedCertificateTestReconciler(ctx, c)
	reconciler.certManagerReadiness = certspkg.CertManagerReadiness{Ready: true}

	readyManagementCertificateForOpsManager(t, ctx, c, reconciler, opsManager, nil)

	_, blocked, err := reconciler.prepareManagedCertificates(ctx, opsManager, newManagedCertificateTestHelper(t, reconciler, opsManager), zap.S())
	require.NoError(t, err)
	require.False(t, blocked)

	persisted := getPersistedManagedCertificateOM(t, ctx, c, opsManager)
	assert.NotContains(t, persisted.Annotations, util.PrunePreviousCAAnnotation)
	require.NotNil(t, managedCertificateCondition(t, ctx, c, opsManager))
}

func TestOpsManagerManagedCertificateRenewalStatus(t *testing.T) {
	ctx := t.Context()
	opsManager := newManagedCertificateTestOM()
	c := newManagedCertificateKubeClient(t, opsManager)
	reconciler := newManagedCertificateTestReconciler(ctx, c)
	reconciler.certManagerReadiness = certspkg.CertManagerReadiness{Ready: true}

	renewalTime := metav1.NewTime(time.Now().Add(30 * 24 * time.Hour).Truncate(time.Second))
	readyManagementCertificateForOpsManager(t, ctx, c, reconciler, opsManager, &renewalTime)

	result := reconciler.ensureOpsManagerCertificateAndCA(ctx, opsManager, zap.S())
	require.True(t, result.status.IsOK(), result.status.Message())
	require.NotNil(t, opsManager.Status.OpsManagerStatus.CertificateRenewals)
	require.NotNil(t, opsManager.Status.OpsManagerStatus.CertificateRenewals.Server)
	assert.Equal(t, opsManager.TLSCertificateSecretName(), opsManager.Status.OpsManagerStatus.CertificateRenewals.Server.Name)
	assert.Nil(t, opsManager.Status.OpsManagerStatus.CertificateRenewals.Client)

	_, err := reconciler.updateStatus(ctx, opsManager, workflow.OK(), zap.S(), status.NewOMPartOption(status.OpsManager))
	require.NoError(t, err)
	persisted := getPersistedManagedCertificateOM(t, ctx, c, opsManager)
	require.NotNil(t, persisted.Status.OpsManagerStatus.CertificateRenewals)
	require.NotNil(t, persisted.Status.OpsManagerStatus.CertificateRenewals.Server)
	assert.Equal(t, opsManager.TLSCertificateSecretName(), persisted.Status.OpsManagerStatus.CertificateRenewals.Server.Name)
}

// Every status patch replaces the in-memory resource with the stored one. The renewal status must
// therefore be persisted with the CertificatesReady condition, not left for the component's own
// status update, which the AppDB status update precedes.
func TestOpsManagerManagedCertificateRenewalStatusSurvivesOtherComponentUpdates(t *testing.T) {
	ctx := t.Context()
	opsManager := newManagedCertificateTestOM()
	opsManager.Spec.AppDB.Security.ManagedCertificate = nil
	opsManager.Spec.Backup.ManagedCertificate = nil
	opsManager.Status.OpsManagerStatus.Phase = status.PhasePending
	opsManager.Status.AppDbStatus.Phase = status.PhasePending
	c := newManagedCertificateKubeClient(t, opsManager)
	reconciler := newManagedCertificateTestReconciler(ctx, c)
	reconciler.certManagerReadiness = certspkg.CertManagerReadiness{Ready: true}

	renewalTime := metav1.NewTime(time.Now().Add(30 * 24 * time.Hour).Truncate(time.Second))
	readyManagementCertificateForOpsManager(t, ctx, c, reconciler, opsManager, &renewalTime)

	results := []componentCertificateResult{reconciler.ensureOpsManagerCertificateAndCA(ctx, opsManager, zap.S())}
	_, blocked, err := reconciler.applyManagedCertificateResults(ctx, opsManager, results, zap.S())
	require.NoError(t, err)
	require.False(t, blocked)

	_, err = reconciler.updateStatus(ctx, opsManager, workflow.OK(), zap.S(), status.NewOMPartOption(status.AppDb))
	require.NoError(t, err)
	_, err = reconciler.updateStatus(ctx, opsManager, workflow.OK(), zap.S(), status.NewOMPartOption(status.OpsManager))
	require.NoError(t, err)

	persisted := getPersistedManagedCertificateOM(t, ctx, c, opsManager)
	require.NotNil(t, persisted.Status.OpsManagerStatus.CertificateRenewals)
	require.NotNil(t, persisted.Status.OpsManagerStatus.CertificateRenewals.Server)
	assert.Equal(t, opsManager.TLSCertificateSecretName(), persisted.Status.OpsManagerStatus.CertificateRenewals.Server.Name)
	require.NotNil(t, persisted.Status.OpsManagerStatus.CertificateRenewals.Server.RenewalTime)
	assert.True(t, renewalTime.Equal(persisted.Status.OpsManagerStatus.CertificateRenewals.Server.RenewalTime))
}

func TestOpsManagerManagedQueryableMultiClusterSANs(t *testing.T) {
	ctx := t.Context()
	om := newManagedCertificateTestOM()
	om.Spec.Backup.ManagedCertificate = &omv1.ManagedCertificate{}
	om.Spec.Topology = mdbv1.ClusterTopologyMultiCluster
	om.Spec.ClusterSpecList = []omv1.ClusterSpecOMItem{
		{ClusterName: "second", Members: 1, Backup: &omv1.MongoDBOpsManagerBackupClusterSpecItem{Members: 2}},
		{ClusterName: "first", Members: 1, Backup: &omv1.MongoDBOpsManagerBackupClusterSpecItem{Members: 1}},
	}
	c := newManagedCertificateKubeClient(t, om)
	r := newManagedCertificateTestReconciler(ctx, c)
	r.certManagerReadiness = certspkg.CertManagerReadiness{Ready: true}
	helper := &OpsManagerReconcilerHelper{opsManager: om, memberClusters: []multicluster.MemberCluster{{Name: "second", Index: 3}, {Name: "first", Index: 1}}}
	result := r.ensureBackupCertAndCA(ctx, om, helper, zap.S())
	assert.False(t, result.status.IsOK())
	cert := getManagedCertificateObject(t, ctx, c, "managed-om-managed-backup-cert")
	assert.Contains(t, cert.Spec.DNSNames, "managed-om-3-backup-daemon-1.managed-om-3-backup-daemon-svc.my-namespace.svc.cluster.local")
	assert.Contains(t, cert.Spec.DNSNames, "managed-om-1-backup-daemon-0.managed-om-1-backup-daemon-svc.my-namespace.svc.cluster.local")
}

func listManagedCertificateObjects(t *testing.T, ctx context.Context, c kubernetesClient.Client) []certmanagerv1.Certificate {
	t.Helper()
	certificates := &certmanagerv1.CertificateList{}
	require.NoError(t, c.List(ctx, certificates, client.InNamespace(mock.TestNamespace)))
	return certificates.Items
}

func getManagedCertificateObject(t *testing.T, ctx context.Context, c kubernetesClient.Client, name string) *certmanagerv1.Certificate {
	t.Helper()
	certificate := &certmanagerv1.Certificate{}
	require.NoError(t, c.Get(ctx, types.NamespacedName{Name: name, Namespace: mock.TestNamespace}, certificate))
	return certificate
}

func managedCertificateNames(certificates []certmanagerv1.Certificate) []string {
	names := make([]string, 0, len(certificates))
	for _, certificate := range certificates {
		names = append(names, certificate.Name)
	}
	return names
}

func markAllManagedCertificatesReady(t *testing.T, ctx context.Context, c kubernetesClient.Client) {
	t.Helper()
	certificates := listManagedCertificateObjects(t, ctx, c)
	require.NotEmpty(t, certificates)
	for i := range certificates {
		certificate := certificates[i]
		certificate.Status.Conditions = []certmanagerv1.CertificateCondition{{
			Type:               certmanagerv1.CertificateConditionReady,
			Status:             cmmeta.ConditionTrue,
			ObservedGeneration: certificate.Generation,
		}}
		require.NoError(t, c.Update(ctx, &certificate))
	}
}

func createSecretsForManagedCertificates(t *testing.T, ctx context.Context, c kubernetesClient.Client, caPEM ...[]byte) {
	t.Helper()
	for _, certificate := range listManagedCertificateObjects(t, ctx, c) {
		secretName := certificate.Spec.SecretName
		if secretName == "" {
			secretName = certificate.Name
		}
		issued := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: secretName, Namespace: certificate.Namespace},
			Data:       map[string][]byte{corev1.ServiceAccountRootCAKey: []byte("CA-" + certificate.Name)},
		}
		if len(caPEM) > 0 {
			issued.Data["ca.crt"] = caPEM[0]
			issued.Data["tls.crt"] = caPEM[0]
		}
		err := c.Create(ctx, issued)
		if apiErrors.IsAlreadyExists(err) {
			continue
		}
		require.NoError(t, err)
	}
}

func getPersistedManagedCertificateOM(t *testing.T, ctx context.Context, c kubernetesClient.Client, opsManager *omv1.MongoDBOpsManager) *omv1.MongoDBOpsManager {
	t.Helper()
	persisted := &omv1.MongoDBOpsManager{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(opsManager), persisted))
	return persisted
}

func managedCertificateCondition(t *testing.T, ctx context.Context, c kubernetesClient.Client, opsManager *omv1.MongoDBOpsManager) *metav1.Condition {
	t.Helper()
	persisted := getPersistedManagedCertificateOM(t, ctx, c, opsManager)
	return meta.FindStatusCondition(persisted.Status.Conditions, certspkg.ConditionCertificatesReady)
}

func managedCertificateResult(part status.Part, workflowStatus workflow.Status, conditionStatus metav1.ConditionStatus, reason, message string) componentCertificateResult {
	return componentCertificateResult{
		part:   part,
		status: workflowStatus,
		condition: &metav1.Condition{
			Type:    certspkg.ConditionCertificatesReady,
			Status:  conditionStatus,
			Reason:  reason,
			Message: message,
		},
	}
}

func TestOpsManagerManagedCertificateBootstrap(t *testing.T) {
	ctx := context.Background()
	log := zap.S()
	opsManager := newManagedCertificateTestOM()
	c := newManagedCertificateKubeClient(t, opsManager)
	reconciler := newManagedCertificateTestReconciler(ctx, c)
	reconciler.certManagerReadiness = certspkg.CertManagerReadiness{Ready: true}
	result, blocked, err := reconciler.prepareManagedCertificates(ctx, opsManager, newManagedCertificateTestHelper(t, reconciler, opsManager), log)
	require.NoError(t, err)
	require.True(t, blocked)
	require.NotZero(t, result.RequeueAfter)

	certificateNames := managedCertificateNames(listManagedCertificateObjects(t, ctx, c))
	assert.Contains(t, certificateNames, opsManager.TLSCertificateSecretName(), "Ops Manager certificate preparation must run")
	assert.NotContains(t, certificateNames, opsManager.Spec.AppDB.GetSecurity().MemberCertificateSecretName(opsManager.Spec.AppDB.Name()))
	assert.NotContains(t, certificateNames, opsManager.QueryableBackupCertificateSecretName())

	caConfigMap := &corev1.ConfigMap{}
	err = c.Get(ctx, kube.ObjectKey(opsManager.Namespace, opsManager.GetOpsManagerCA()), caConfigMap)
	require.True(t, apiErrors.IsNotFound(err), "the OM CA bundle must not exist before its certificate is ready")
	condition := managedCertificateCondition(t, ctx, c, opsManager)
	require.NotNil(t, condition)
	assert.Equal(t, metav1.ConditionFalse, condition.Status)
	assert.Equal(t, "Issuing", condition.Reason)

	markAllManagedCertificatesReady(t, ctx, c)
	ca, issue := managedOMTestCA(t)
	createSecretsForManagedCertificates(t, ctx, c, ca)
	issued := &corev1.Secret{}
	require.NoError(t, c.Get(ctx, kube.ObjectKey(opsManager.Namespace, opsManager.TLSCertificateSecretName()), issued))
	issued.Type = corev1.SecretTypeTLS
	issued.Data[corev1.TLSCertKey], issued.Data[corev1.TLSPrivateKeyKey] = issue()
	require.NoError(t, c.Update(ctx, issued))

	_, blocked, err = reconciler.prepareManagedCertificates(ctx, opsManager, newManagedCertificateTestHelper(t, reconciler, opsManager), log)
	require.NoError(t, err)
	require.False(t, blocked)
	require.NoError(t, c.Get(ctx, kube.ObjectKey(opsManager.Namespace, opsManager.GetOpsManagerCA()), caConfigMap))
	assert.NotEmpty(t, caConfigMap.Data["mms-ca.crt"])

	projectConfig, err := opsManager.GetAppDBProjectConfig(ctx, c)
	require.NoError(t, err)
	assert.Equal(t, opsManager.GetOpsManagerCA(), projectConfig.SSLMMSCAConfigMap)
	assert.Equal(t, caConfigMap.Data["mms-ca.crt"], projectConfig.SSLMMSCAConfigMapContents,
		"the OM CA bundle must be populated before AppDB project configuration consumes it")

	_, err = reconciler.updateStatus(ctx, opsManager, workflow.OK(), log, status.NewOMPartOption(status.OpsManager))
	require.NoError(t, err)

	lastFailure := metav1.NewTime(time.Now().Add(-time.Hour))
	for _, certificate := range listManagedCertificateObjects(t, ctx, c) {
		if certificate.Name != opsManager.TLSCertificateSecretName() {
			continue
		}
		certificate.Status.LastFailureTime = &lastFailure
		require.NoError(t, c.Update(ctx, &certificate))
	}

	_, blocked, err = reconciler.prepareManagedCertificates(ctx, opsManager, newManagedCertificateTestHelper(t, reconciler, opsManager), log)
	require.NoError(t, err)
	require.False(t, blocked, "a renewal failure must not block workload reconciliation")
	condition = managedCertificateCondition(t, ctx, c, opsManager)
	require.NotNil(t, condition)
	assert.Equal(t, metav1.ConditionFalse, condition.Status)
	assert.Equal(t, "RenewalFailed", condition.Reason)
	persisted := getPersistedManagedCertificateOM(t, ctx, c, opsManager)
	assert.Equal(t, status.PhaseRunning, persisted.Status.OpsManagerStatus.Phase)
}

func TestOpsManagerManagedCertificateAggregation(t *testing.T) {
	ready := func(part status.Part, message string) componentCertificateResult {
		return managedCertificateResult(part, workflow.OK(), metav1.ConditionTrue, "AllCertificatesReady", message)
	}
	issuing := func(part status.Part, message string) componentCertificateResult {
		return managedCertificateResult(part, workflow.Pending("issuing"), metav1.ConditionFalse, "Issuing", message)
	}
	failed := func(part status.Part, message string) componentCertificateResult {
		return managedCertificateResult(part, workflow.Failed(errors.New(message)), metav1.ConditionFalse, "IssuanceFailed", message)
	}
	renewalFailed := func(part status.Part, message string) componentCertificateResult {
		return managedCertificateResult(part, workflow.OK(), metav1.ConditionFalse, "RenewalFailed", message)
	}

	t.Run("no managed components yields no condition", func(t *testing.T) {
		assert.Nil(t, aggregateCertificateConditions([]componentCertificateResult{
			{part: status.OpsManager, status: workflow.OK()},
			{part: status.AppDb, status: workflow.OK()},
			{part: status.Backup, status: workflow.OK()},
		}))
	})

	t.Run("issuance failure outranks every other state in fixed component order", func(t *testing.T) {
		condition := aggregateCertificateConditions([]componentCertificateResult{
			ready(status.Backup, "backup ready"),
			issuing(status.AppDb, "appdb issuing"),
			failed(status.OpsManager, "om failed"),
			renewalFailed(status.AppDb, "appdb renewal"),
		})
		require.NotNil(t, condition)
		assert.Equal(t, metav1.ConditionFalse, condition.Status)
		assert.Equal(t, "IssuanceFailed", condition.Reason)
		assert.Contains(t, condition.Message, "OpsManager: om failed")
		assert.Contains(t, condition.Message, "AppDB: appdb issuing")
		assert.Contains(t, condition.Message, "Backup: backup ready")
		require.Less(t, strings.Index(condition.Message, "OpsManager:"), strings.Index(condition.Message, "AppDB:"))
		require.Less(t, strings.Index(condition.Message, "AppDB:"), strings.Index(condition.Message, "Backup:"))
	})

	t.Run("issuing outranks renewal failure", func(t *testing.T) {
		condition := aggregateCertificateConditions([]componentCertificateResult{
			renewalFailed(status.OpsManager, "om renewal"),
			issuing(status.AppDb, "appdb issuing"),
			ready(status.Backup, "backup ready"),
		})
		require.NotNil(t, condition)
		assert.Equal(t, "Issuing", condition.Reason)
	})

	t.Run("renewal failure outranks ready", func(t *testing.T) {
		condition := aggregateCertificateConditions([]componentCertificateResult{
			ready(status.OpsManager, "om ready"),
			renewalFailed(status.AppDb, "appdb renewal"),
			ready(status.Backup, "backup ready"),
		})
		require.NotNil(t, condition)
		assert.Equal(t, "RenewalFailed", condition.Reason)
		assert.Equal(t, metav1.ConditionFalse, condition.Status)
	})

	t.Run("all ready is true", func(t *testing.T) {
		condition := aggregateCertificateConditions([]componentCertificateResult{
			ready(status.OpsManager, "om ready"),
			ready(status.AppDb, "appdb ready"),
			ready(status.Backup, "backup ready"),
		})
		require.NotNil(t, condition)
		assert.Equal(t, metav1.ConditionTrue, condition.Status)
		assert.Equal(t, "AllCertificatesReady", condition.Reason)
	})

	t.Run("a later success cannot overwrite an earlier failure", func(t *testing.T) {
		condition := aggregateCertificateConditions([]componentCertificateResult{
			failed(status.OpsManager, "om failed"),
			ready(status.AppDb, "appdb ready"),
			ready(status.Backup, "backup ready"),
		})
		require.NotNil(t, condition)
		assert.Equal(t, "IssuanceFailed", condition.Reason)
		assert.Equal(t, metav1.ConditionFalse, condition.Status)
	})
}

func TestOpsManagerManagedCertificateStatusPersistence(t *testing.T) {
	ctx := context.Background()
	log := zap.S()

	t.Run("root condition survives component patches and leaves other status intact", func(t *testing.T) {
		opsManager := newManagedCertificateTestOM()
		opsManager.Generation = 7
		opsManager.Status.OpsManagerStatus.Phase = status.PhaseRunning
		opsManager.Status.AppDbStatus.Phase = status.PhaseRunning
		opsManager.Status.BackupStatus.Phase = status.PhaseRunning
		opsManager.Status.Conditions = []metav1.Condition{{
			Type:               "Unrelated",
			Status:             metav1.ConditionTrue,
			Reason:             "Kept",
			Message:            "keep me",
			LastTransitionTime: metav1.Now(),
		}}
		c := newManagedCertificateKubeClient(t, opsManager)
		reconciler := newManagedCertificateTestReconciler(ctx, c)

		results := []componentCertificateResult{
			managedCertificateResult(status.OpsManager, workflow.Pending("om issuing"), metav1.ConditionFalse, "Issuing", "om issuing"),
			managedCertificateResult(status.AppDb, workflow.Failed(errors.New("appdb certificate failure")), metav1.ConditionFalse, "IssuanceFailed", "appdb certificate failure"),
			managedCertificateResult(status.Backup, workflow.OK(), metav1.ConditionTrue, "AllCertificatesReady", "backup ready"),
		}

		_, blocked, err := reconciler.applyManagedCertificateResults(ctx, opsManager, results, log)
		require.NoError(t, err)
		require.True(t, blocked)

		persisted := getPersistedManagedCertificateOM(t, ctx, c, opsManager)
		condition := meta.FindStatusCondition(persisted.Status.Conditions, certspkg.ConditionCertificatesReady)
		require.NotNil(t, condition)
		assert.Equal(t, "IssuanceFailed", condition.Reason)
		assert.Equal(t, int64(7), condition.ObservedGeneration)
		require.NotNil(t, meta.FindStatusCondition(persisted.Status.Conditions, "Unrelated"))
		assert.Equal(t, status.PhasePending, persisted.Status.OpsManagerStatus.Phase)
		assert.Equal(t, status.PhaseFailed, persisted.Status.AppDbStatus.Phase)
		assert.Equal(t, status.PhaseRunning, persisted.Status.BackupStatus.Phase, "an OK component must not mark another component Running")

		require.NoError(t, reconciler.patchCertificateReadyCondition(ctx, persisted, nil))
		persisted = getPersistedManagedCertificateOM(t, ctx, c, opsManager)
		assert.Nil(t, meta.FindStatusCondition(persisted.Status.Conditions, certspkg.ConditionCertificatesReady))
		require.NotNil(t, meta.FindStatusCondition(persisted.Status.Conditions, "Unrelated"))
		assert.Equal(t, status.PhasePending, persisted.Status.OpsManagerStatus.Phase)
		assert.Equal(t, status.PhaseFailed, persisted.Status.AppDbStatus.Phase)
		assert.Equal(t, status.PhaseRunning, persisted.Status.BackupStatus.Phase)
	})

	t.Run("nil condition does not write when already absent", func(t *testing.T) {
		opsManager := newManagedCertificateTestOM()
		opsManager.Status.Conditions = []metav1.Condition{{
			Type:               "Unrelated",
			Status:             metav1.ConditionTrue,
			Reason:             "Kept",
			LastTransitionTime: metav1.Now(),
		}}
		statusPatchCount := 0
		c := newManagedCertificateKubeClientWithInterceptor(t, interceptor.Funcs{
			SubResourcePatch: func(ctx context.Context, inner client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
				statusPatchCount++
				return inner.SubResource(subResourceName).Patch(ctx, obj, patch, opts...)
			},
		}, opsManager)
		reconciler := newManagedCertificateTestReconciler(ctx, c)

		require.NoError(t, reconciler.patchCertificateReadyCondition(ctx, opsManager, nil))
		assert.Zero(t, statusPatchCount, "removing an absent condition must not write")

		condition := &metav1.Condition{
			Type:    certspkg.ConditionCertificatesReady,
			Status:  metav1.ConditionFalse,
			Reason:  "Issuing",
			Message: "issuing",
		}
		require.NoError(t, reconciler.patchCertificateReadyCondition(ctx, opsManager, condition))
		require.Equal(t, 1, statusPatchCount)

		statusPatchCount = 0
		require.NoError(t, reconciler.patchCertificateReadyCondition(ctx, opsManager, nil))
		require.Equal(t, 1, statusPatchCount)
		persisted := getPersistedManagedCertificateOM(t, ctx, c, opsManager)
		assert.Nil(t, meta.FindStatusCondition(persisted.Status.Conditions, certspkg.ConditionCertificatesReady))
		require.NotNil(t, meta.FindStatusCondition(persisted.Status.Conditions, "Unrelated"))
	})

	t.Run("root status patch errors propagate", func(t *testing.T) {
		opsManager := newManagedCertificateTestOM()
		c := newManagedCertificateKubeClientWithInterceptor(t, interceptor.Funcs{
			SubResourcePatch: func(context.Context, client.Client, string, client.Object, client.Patch, ...client.SubResourcePatchOption) error {
				return errors.New("status patch denied")
			},
		}, opsManager)
		reconciler := newManagedCertificateTestReconciler(ctx, c)

		err := reconciler.patchCertificateReadyCondition(ctx, opsManager, &metav1.Condition{
			Type:    certspkg.ConditionCertificatesReady,
			Status:  metav1.ConditionTrue,
			Reason:  "AllCertificatesReady",
			Message: "ready",
		})
		require.ErrorContains(t, err, "status patch denied")
	})

	t.Run("a result computed for an older generation is rejected instead of stamped as current", func(t *testing.T) {
		opsManager := newManagedCertificateTestOM()
		opsManager.Generation = 2
		c := newManagedCertificateKubeClient(t, opsManager)
		reconciler := newManagedCertificateTestReconciler(ctx, c)

		staleReconcile := opsManager.DeepCopy()
		staleReconcile.Generation = 1
		err := reconciler.patchCertificateReadyCondition(ctx, staleReconcile, &metav1.Condition{
			Type:    certspkg.ConditionCertificatesReady,
			Status:  metav1.ConditionTrue,
			Reason:  "AllCertificatesReady",
			Message: "ready for generation 1",
		})
		require.Error(t, err)
		assert.True(t, apiErrors.IsConflict(err), "a changed generation must surface as a conflict so reconciliation requeues: %v", err)

		persisted := getPersistedManagedCertificateOM(t, ctx, c, opsManager)
		assert.Nil(t, meta.FindStatusCondition(persisted.Status.Conditions, certspkg.ConditionCertificatesReady),
			"a stale reconcile result must not be published as observing the current generation")
	})

	t.Run("a concurrent condition writer is not clobbered", func(t *testing.T) {
		opsManager := newManagedCertificateTestOM()
		inserted := false
		c := newManagedCertificateKubeClientWithInterceptor(t, interceptor.Funcs{
			SubResourcePatch: func(ctx context.Context, inner client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
				if subResourceName == "status" && !inserted {
					inserted = true
					concurrent := &omv1.MongoDBOpsManager{}
					require.NoError(t, inner.Get(ctx, client.ObjectKeyFromObject(obj), concurrent))
					concurrent.SetStatusCondition(metav1.Condition{
						Type:    "OtherWriter",
						Status:  metav1.ConditionTrue,
						Reason:  "Kept",
						Message: "concurrent condition",
					})
					require.NoError(t, inner.Status().Update(ctx, concurrent))
				}
				return inner.Status().Patch(ctx, obj, patch, opts...)
			},
		}, opsManager)
		reconciler := newManagedCertificateTestReconciler(ctx, c)

		err := reconciler.patchCertificateReadyCondition(ctx, opsManager, &metav1.Condition{
			Type:    certspkg.ConditionCertificatesReady,
			Status:  metav1.ConditionTrue,
			Reason:  "AllCertificatesReady",
			Message: "ready",
		})
		require.Error(t, err)
		assert.True(t, apiErrors.IsConflict(err), "the optimistic-lock patch must be rejected after a concurrent status write: %v", err)

		persisted := getPersistedManagedCertificateOM(t, ctx, c, opsManager)
		require.NotNil(t, meta.FindStatusCondition(persisted.Status.Conditions, "OtherWriter"),
			"the concurrent condition must survive the rejected patch")
		assert.Nil(t, meta.FindStatusCondition(persisted.Status.Conditions, certspkg.ConditionCertificatesReady),
			"the rejected patch must not be persisted")
	})
}

func TestOpsManagerManagedCertificateReadinessReason(t *testing.T) {
	for _, tc := range []struct {
		name       string
		readiness  certspkg.CertManagerReadiness
		legacy     bool
		wantReason string
		wantCause  string
	}{
		{name: "missing CRDs", readiness: certspkg.CertManagerReadiness{NotReadyReason: "cert-manager CRDs are not installed"}, wantReason: "IssuanceFailed", wantCause: "cert-manager CRDs are not installed"},
		{name: "RBAC denied", readiness: certspkg.CertManagerReadiness{NotReadyReason: "not allowed to create certificates in namespace my-namespace"}, wantReason: "IssuanceFailed", wantCause: "not allowed to create certificates in namespace my-namespace"},
		{name: "access check failed", readiness: certspkg.CertManagerReadiness{NotReadyReason: "access review failed: API server unavailable"}, wantReason: "IssuanceFailed", wantCause: "access review failed: API server unavailable"},
		{name: "zero value", wantReason: "IssuanceFailed", wantCause: "cert-manager is not installed in the cluster, or the operator is not allowed"},
		{name: "ready", readiness: certspkg.CertManagerReadiness{Ready: true}, wantReason: "Issuing"},
		{name: "legacy without cert-manager", legacy: true, readiness: certspkg.CertManagerReadiness{NotReadyReason: "cert-manager CRDs are not installed"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			opsManager := newManagedCertificateTestOM()
			if tc.legacy {
				opsManager.Spec.Security.ManagedCertificate = nil
			}
			c := newManagedCertificateKubeClient(t, opsManager)
			r := newManagedCertificateTestReconciler(ctx, c)
			r.certManagerReadiness = tc.readiness
			result := r.ensureOpsManagerCertificateAndCA(ctx, opsManager, zap.S())
			_, blocked, err := r.applyManagedCertificateResults(ctx, opsManager, []componentCertificateResult{result}, zap.S())
			require.NoError(t, err)
			condition := managedCertificateCondition(t, ctx, c, opsManager)
			if tc.legacy {
				assert.False(t, blocked)
				assert.True(t, result.status.IsOK())
				assert.Nil(t, condition)
				assert.Empty(t, listManagedCertificateObjects(t, ctx, c))
				return
			}
			require.True(t, blocked)
			require.NotNil(t, condition)
			assert.Equal(t, tc.wantReason, condition.Reason)
			if tc.readiness.Ready {
				assert.Contains(t, managedCertificateNames(listManagedCertificateObjects(t, ctx, c)), opsManager.TLSCertificateSecretName())
				return
			}
			assert.Contains(t, condition.Message, tc.wantCause)
			assert.Contains(t, result.status.Message(), tc.wantCause)
			persisted := getPersistedManagedCertificateOM(t, ctx, c, opsManager)
			assert.Equal(t, status.PhaseFailed, persisted.Status.OpsManagerStatus.Phase)
			assert.Contains(t, persisted.Status.OpsManagerStatus.Message, tc.wantCause)
			assert.Empty(t, listManagedCertificateObjects(t, ctx, c))
		})
	}
}

func TestOpsManagerManagedCertificateSANs(t *testing.T) {
	for _, tc := range []struct {
		name       string
		centralURL string
		domain     string
		external   bool
		clusters   []omv1.ClusterSpecOMItem
		wantDNS    []string
		wantIPs    []string
		wantError  bool
	}{
		{name: "default", wantDNS: []string{"example-svc.test.svc.cluster.local"}},
		{name: "custom domain and URL", domain: "custom.test", centralURL: "https://om.example.test:8443/path", wantDNS: []string{"example-svc.test.svc.custom.test", "om.example.test"}},
		{name: "IPv4", centralURL: "https://192.0.2.1:8443", wantDNS: []string{"example-svc.test.svc.cluster.local"}, wantIPs: []string{"192.0.2.1"}},
		{name: "IPv6", centralURL: "https://[2001:db8::1]:8443/path", wantDNS: []string{"example-svc.test.svc.cluster.local"}, wantIPs: []string{"2001:db8::1"}},
		{name: "deduplicated", centralURL: "https://example-svc.test.svc.cluster.local:8443", wantDNS: []string{"example-svc.test.svc.cluster.local"}},
		{name: "external service", external: true, wantDNS: []string{"example-svc-ext.test.svc.cluster.local", "example-svc.test.svc.cluster.local"}},
		{name: "multicluster external override", clusters: []omv1.ClusterSpecOMItem{
			{ClusterName: "member-b", Members: 1},
			{ClusterName: "member-a", Members: 1, MongoDBOpsManagerExternalConnectivity: &omv1.MongoDBOpsManagerServiceDefinition{}},
		}, wantDNS: []string{"example-svc-ext.test.svc.cluster.local", "example-svc.test.svc.cluster.local"}},
		{name: "invalid URL", centralURL: "https://%broken", wantError: true},
		{name: "hostless", centralURL: "https:///path", wantError: true},
		{name: "relative", centralURL: "om.example.test/path", wantError: true},
		{name: "unsupported scheme", centralURL: "ftp://om.example.test", wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opsManager := DefaultOpsManagerBuilder().SetName("example").SetNamespace("test").Build()
			opsManager.Spec.ClusterDomain = tc.domain
			opsManager.Spec.OpsManagerURL = tc.centralURL
			opsManager.Spec.ClusterSpecList = tc.clusters
			if tc.external {
				opsManager.Spec.MongoDBOpsManagerExternalConnectivity = &omv1.MongoDBOpsManagerServiceDefinition{}
			}
			dnsNames, ipAddresses, err := opsManagerCertificateSANs(opsManager)
			if tc.wantError {
				require.Error(t, err)
				opsManager.Spec.Security = &omv1.MongoDBOpsManagerSecurity{ManagedCertificate: &omv1.ManagedCertificate{}}
				c := newManagedCertificateKubeClient(t, opsManager)
				r := newManagedCertificateTestReconciler(t.Context(), c)
				r.certManagerReadiness = certspkg.CertManagerReadiness{Ready: true}
				result := r.ensureOpsManagerCertificateAndCA(t.Context(), opsManager, zap.S())
				require.False(t, result.status.IsOK())
				require.NotNil(t, result.condition)
				assert.Equal(t, "IssuanceFailed", result.condition.Reason)
				assert.Empty(t, listManagedCertificateObjects(t, t.Context(), c))
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.wantDNS, dnsNames)
			assert.Equal(t, tc.wantIPs, ipAddresses)
			slices.Reverse(opsManager.Spec.ClusterSpecList)
			reorderedDNS, reorderedIPs, err := opsManagerCertificateSANs(opsManager)
			require.NoError(t, err)
			assert.Equal(t, dnsNames, reorderedDNS)
			assert.Equal(t, ipAddresses, reorderedIPs)
		})
	}
}

func managedTestCAWithDNSNames(t *testing.T, usages []x509.ExtKeyUsage, dnsNames ...string) ([]byte, func() ([]byte, []byte)) {
	t.Helper()
	caPEM, caKeyPEM := createMockCertAndKeyBytes()
	caPair, err := tls.X509KeyPair(caPEM, caKeyPEM)
	require.NoError(t, err)
	ca, err := x509.ParseCertificate(caPair.Certificate[0])
	require.NoError(t, err)
	serial := int64(1)
	return caPEM, func() ([]byte, []byte) {
		_, keyPEM := createMockCertAndKeyBytes()
		block, _ := pem.Decode(keyPEM)
		key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
		require.NoError(t, err)
		serial++
		leaf := &x509.Certificate{
			SerialNumber: big.NewInt(serial),
			NotBefore:    time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
			DNSNames:    dnsNames,
			ExtKeyUsage: usages,
		}
		der, err := x509.CreateCertificate(rand.Reader, leaf, ca, key.(crypto.Signer).Public(), caPair.PrivateKey)
		require.NoError(t, err)
		return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), keyPEM
	}
}

func managedOMTestCA(t *testing.T) ([]byte, func() ([]byte, []byte)) {
	t.Helper()
	return managedTestCAWithDNSNames(t, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, "managed-om-svc.testNS.svc.cluster.local")
}

func TestOpsManagerManagedHTTPSRenewal(t *testing.T) {
	ctx := t.Context()
	opsManager := newManagedCertificateTestOM()
	opsManager.Spec.AppDB.Security.ManagedCertificate = nil
	opsManager.Spec.Backup.ManagedCertificate = nil
	ca, issue := managedOMTestCA(t)
	c := newManagedCertificateKubeClient(t, opsManager)
	r := newManagedCertificateTestReconciler(ctx, c)
	r.certManagerReadiness = certspkg.CertManagerReadiness{Ready: true}
	assert.False(t, r.ensureOpsManagerCertificateAndCA(ctx, opsManager, zap.S()).status.IsOK())
	markAllManagedCertificatesReady(t, ctx, c)
	createSecretsForManagedCertificates(t, ctx, c, ca)
	crt, key := issue()
	issued := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "managed-om-managed-om-cert", Namespace: opsManager.Namespace},
		Type:       corev1.SecretTypeTLS,
		Data:       map[string][]byte{"tls.crt": crt, "tls.key": key, "ca.crt": ca},
	}
	existing := &corev1.Secret{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(issued), existing))
	issued.ResourceVersion = existing.ResourceVersion
	require.NoError(t, c.Update(ctx, issued))
	secretClient := secrets.SecretClient{KubeClient: c}
	member := multicluster.GetLegacyCentralMemberCluster(1, 0, c, secretClient)
	build := func() (appsv1.StatefulSet, corev1.Secret, string) {
		prepared := r.ensureOpsManagerCertificateAndCA(ctx, opsManager, zap.S())
		require.True(t, prepared.status.IsOK(), "%+v", prepared.condition)
		sts, err := operatorConstruct.OpsManagerStatefulSet(ctx, secretClient, opsManager, member, zap.S())
		require.NoError(t, err)
		derived := corev1.Secret{}
		require.NoError(t, c.Get(ctx, kube.ObjectKey(opsManager.Namespace, "managed-om-managed-om-cert-pem"), &derived))
		hash := string(derived.Data[util.LatestHashSecretKey])
		require.NotEmpty(t, hash)
		assert.Equal(t, append(append([]byte{}, issued.Data["tls.crt"]...), issued.Data["tls.key"]...), derived.Data[hash])
		assert.True(t, slices.ContainsFunc(sts.Spec.Template.Spec.Volumes, func(v corev1.Volume) bool {
			return v.Name == "om-https-certificate" && v.Secret != nil && v.Secret.SecretName == "managed-om-managed-om-cert-pem"
		}))
		assert.Contains(t, sts.Spec.Template.Spec.Containers[0].Env, corev1.EnvVar{Name: "OM_PROP_mms_https_PEMKeyFile", Value: util.MmsPemKeyFileDirInContainer + "/" + hash})
		bundle := &corev1.ConfigMap{}
		require.NoError(t, c.Get(ctx, kube.ObjectKey(opsManager.Namespace, "managed-om-managed-om-ca-bundle"), bundle))
		assert.Equal(t, string(ca), bundle.Data["mms-ca.crt"])
		return sts, derived, hash
	}
	firstSTS, firstPEM, firstHash := build()
	// Read the secret again: the operator gave it an owner since it was written.
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(issued), issued))
	issued.Data["tls.crt"], issued.Data["tls.key"] = issue()
	require.NoError(t, c.Update(ctx, issued))
	secondSTS, secondPEM, secondHash := build()
	assert.NotEqual(t, firstHash, secondHash)
	assert.NotEqual(t, firstSTS.Spec.Template, secondSTS.Spec.Template, "renewed PEM path must trigger the existing rollout and launcher PKCS12 conversion")
	assert.Equal(t, firstHash, string(secondPEM.Data[util.PreviousHashSecretKey]))
	assert.Equal(t, firstPEM.Data[firstHash], secondPEM.Data[firstHash], "the previous PEM leaf must be retained byte-for-byte")
}

func TestOpsManagerManagedCAConsumableByMongoDBProjectConfig(t *testing.T) {
	ctx := t.Context()
	for _, sameCA := range []bool{false, true} {
		for _, verification := range []string{"", "true"} {
			t.Run(fmt.Sprintf("sameCA=%t/verification=%q", sameCA, verification), func(t *testing.T) {
				opsManager := newManagedCertificateTestOM()
				omCA, _ := managedOMTestCA(t)
				mdbCA, _ := managedOMTestCA(t)
				if sameCA {
					mdbCA = omCA
				}
				c := newManagedCertificateKubeClient(t, opsManager)
				r := newManagedCertificateTestReconciler(ctx, c)
				r.certManagerReadiness = certspkg.CertManagerReadiness{Ready: true}
				r.ensureOpsManagerCertificateAndCA(ctx, opsManager, zap.S())
				markAllManagedCertificatesReady(t, ctx, c)
				createSecretsForManagedCertificates(t, ctx, c, omCA)
				leafSecret := &corev1.Secret{}
				require.NoError(t, c.Get(ctx, kube.ObjectKey(opsManager.Namespace, opsManager.TLSCertificateSecretName()), leafSecret))
				leafSecret.Data["ca.crt"] = omCA
				require.NoError(t, c.Update(ctx, leafSecret))
				prepared := r.ensureOpsManagerCertificateAndCA(ctx, opsManager, zap.S())
				require.True(t, prepared.status.IsOK(), "%+v", prepared.condition)
				rs := DefaultReplicaSetBuilder().SetName("workload").SetMembers(1).Build()
				rs.Namespace = opsManager.Namespace
				rs.Spec.Security.ManagedCertificate = &mdbv1.ManagedCertificate{}
				rs.Spec.OpsManagerConfig.ConfigMapRef.Name = "managed-project"
				projectCM := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "managed-project", Namespace: rs.Namespace}, Data: map[string]string{
					"baseUrl": opsManager.CentralURL(), "orgId": "", "projectName": "workload-project", "sslMMSCAConfigMap": "managed-om-managed-om-ca-bundle",
				}}
				if verification != "" {
					projectCM.Data["sslRequireValidMMSServerCertificates"] = verification
				}
				require.NoError(t, c.Create(ctx, projectCM))
				require.NoError(t, c.Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "workload-managed-server-ca-bundle", Namespace: rs.Namespace}, Data: map[string]string{"ca-pem": string(mdbCA)}}))
				cfg, err := project.ReadProjectConfig(ctx, c, kube.ObjectKey(rs.Namespace, rs.Spec.OpsManagerConfig.ConfigMapRef.Name), rs.Name)
				require.NoError(t, err)
				assert.True(t, cfg.SSLRequireValidMMSServerCertificates)
				assert.Equal(t, "managed-om-managed-om-ca-bundle", cfg.SSLMMSCAConfigMap)
				assert.Equal(t, string(omCA), cfg.SSLMMSCAConfigMapContents)
				stsOptions := operatorConstruct.ReplicaSetOptions(func(opts *operatorConstruct.DatabaseStatefulSetOptions) {
					opts.PodVars = &env.PodEnvVars{BaseURL: cfg.BaseURL, SSLProjectConfig: cfg.SSLProjectConfig}
				})
				sts := operatorConstruct.DatabaseStatefulSet(*rs, stsOptions, zap.S())
				volumes := map[string]string{}
				for _, volume := range sts.Spec.Template.Spec.Volumes {
					if volume.ConfigMap != nil {
						volumes[volume.Name] = volume.ConfigMap.Name
					}
				}
				assert.Contains(t, volumes, operatorConstruct.CaCertName)
				assert.Equal(t, "managed-om-managed-om-ca-bundle", volumes[operatorConstruct.CaCertName])
				assert.Equal(t, "workload-managed-server-ca-bundle", volumes["secret-ca"])
				agent := sts.Spec.Template.Spec.Containers[0]
				assert.Contains(t, agent.Env, corev1.EnvVar{Name: "SSL_TRUSTED_MMS_SERVER_CERTIFICATE", Value: "/mongodb-automation/certs/mms-ca.crt"})
				// SSL_REQUIRE_VALID_MMS_CERTIFICATES reaches the agent through the settings file.
				settings, err := operatorConstruct.DatabaseAgentSettingsConfigMap(sts, *operatorConstruct.AgentContainer(sts), stsOptions(*rs))
				require.NoError(t, err)
				assert.Contains(t, settings.Data[util.AgentSettingsFileName], "tlsRequireValidMMSServerCertificates=true\n")
				deployment := om.NewDeployment()
				deployment.ConfigureTLS(rs.GetSecurity(), rs.GetSecurity().GetTLSCAFilePath(util.TLSCaMountPath+"/ca-pem"), "")
				assert.Equal(t, util.TLSCaMountPath+"/ca-pem", deployment["tls"].(map[string]any)["CAFilePath"])
				processes := replicaset.BuildFromMongoDBWithReplicas("mongodb", false, rs, 1, rs.CalculateFeatureCompatibilityVersion(), util.TLSCertMountPath+"/leaf", architectures.NonStatic, nil)
				assert.Equal(t, "requireTLS", processes.Processes[0].TLSConfig()["mode"])
				foreignProject := projectCM.DeepCopy()
				foreignProject.Namespace, foreignProject.ResourceVersion = "another-namespace", ""
				require.NoError(t, c.Create(ctx, foreignProject))
				_, err = project.ReadProjectConfig(ctx, c, client.ObjectKeyFromObject(foreignProject), rs.Name)
				require.ErrorContains(t, err, "another-namespace/managed-om-managed-om-ca-bundle")
			})
		}
	}
}

type omCertificateWatchManager struct {
	manager.Manager
	cache  cache.Cache
	client client.Client
	mapper meta.RESTMapper
}

func (m omCertificateWatchManager) GetCache() cache.Cache          { return m.cache }
func (m omCertificateWatchManager) GetScheme() *runtime.Scheme     { return m.client.Scheme() }
func (m omCertificateWatchManager) GetRESTMapper() meta.RESTMapper { return m.mapper }

type omCertificateWatchController struct {
	controller.Controller
	sources []source.Source
}

func (c *omCertificateWatchController) Watch(src source.Source) error {
	c.sources = append(c.sources, src)
	return nil
}

func TestOpsManagerManagedCertificateEvents(t *testing.T) {
	for _, ready := range []bool{false, true} {
		t.Run(fmt.Sprintf("certManagerReady=%t", ready), func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			opsManager := newManagedCertificateTestOM()
			c := newManagedCertificateKubeClient(t, opsManager)
			r := newManagedCertificateTestReconciler(ctx, c)
			r.certManagerReadiness = certspkg.CertManagerReadiness{Ready: ready}
			r.configureWatchersForDynamicResources(ctx, opsManager, zap.S())
			cache := &informertest.FakeInformers{Scheme: c.Scheme()}
			mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{v1.SchemeGroupVersion})
			mapper.Add(v1.SchemeGroupVersion.WithKind("MongoDBOpsManager"), meta.RESTScopeNamespace)
			mgr := omCertificateWatchManager{cache: cache, client: c, mapper: mapper}
			watched := &omCertificateWatchController{}
			require.NoError(t, r.watchManagedCertificates(watched, mgr))
			q := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[reconcile.Request]())
			defer q.ShutDown()
			for _, src := range watched.sources {
				require.NoError(t, src.Start(ctx, q))
				require.NoError(t, src.(source.SyncingSource).WaitForSync(ctx))
			}
			checkEvent := func(obj client.Object, want bool) {
				t.Helper()
				informer, err := cache.FakeInformerFor(ctx, obj)
				require.NoError(t, err)
				informer.Add(obj)
				if !want {
					assert.Zero(t, q.Len())
					return
				}
				require.Equal(t, 1, q.Len(), "%T event must enqueue its Ops Manager", obj)
				request, _ := q.Get()
				assert.Equal(t, opsManager.ObjectKey(), request.NamespacedName)
				q.Done(request)
			}
			checkEvent(&certmanagerv1.Certificate{ObjectMeta: metav1.ObjectMeta{Name: opsManager.TLSCertificateSecretName(), Namespace: opsManager.Namespace, OwnerReferences: kube.BaseOwnerReference(opsManager)}}, ready)
		})
	}
}

func TestOpsManagerManagedCertificateFullReconcile(t *testing.T) {
	for _, ready := range []bool{false, true} {
		t.Run(fmt.Sprintf("certManagerReady=%t", ready), func(t *testing.T) {
			opsManager := newManagedCertificateTestOM()
			opsManager.Spec.AppDB.Security.ManagedCertificate = nil
			opsManager.Spec.Backup.Enabled = false
			opsManager.Spec.Backup.ManagedCertificate = nil
			c := newManagedCertificateKubeClient(t, opsManager)
			r := newManagedCertificateTestReconciler(t.Context(), c)
			r.certManagerReadiness = certspkg.CertManagerReadiness{Ready: ready}
			result, err := r.Reconcile(t.Context(), requestFromObject(opsManager))
			require.NoError(t, err)
			assert.NotZero(t, result.RequeueAfter)
			condition := managedCertificateCondition(t, t.Context(), c, opsManager)
			require.NotNil(t, condition)
			assert.Equal(t, metav1.ConditionFalse, condition.Status)
			if ready {
				assert.Equal(t, "Issuing", condition.Reason)
				assert.Contains(t, managedCertificateNames(listManagedCertificateObjects(t, t.Context(), c)), opsManager.TLSCertificateSecretName())
			} else {
				assert.Equal(t, "IssuanceFailed", condition.Reason)
				assert.Empty(t, listManagedCertificateObjects(t, t.Context(), c))
			}
			statefulSets := &appsv1.StatefulSetList{}
			require.NoError(t, c.List(t.Context(), statefulSets))
			assert.Empty(t, statefulSets.Items, "AppDB and OM consumers must wait for the OM CA")
		})
	}
}

func TestOpsManagerManagedCertificateLegacyStartup(t *testing.T) {
	opsManager := DefaultOpsManagerBuilder().Build()
	c := newManagedCertificateKubeClient(t, opsManager)
	r := newManagedCertificateTestReconciler(t.Context(), c)
	_, blocked, err := r.prepareManagedCertificates(t.Context(), opsManager, newManagedCertificateTestHelper(t, r, opsManager), zap.S())
	require.NoError(t, err)
	assert.False(t, blocked)
	assert.Empty(t, listManagedCertificateObjects(t, t.Context(), c))
	assert.Nil(t, managedCertificateCondition(t, t.Context(), c, opsManager))
}

func newAppDBManagedCertificateTestOM() *omv1.MongoDBOpsManager {
	om := newManagedCertificateTestOM()
	om.Spec.Security.ManagedCertificate = nil
	om.Spec.Backup.Enabled = false
	om.Spec.Backup.ManagedCertificate = nil
	om.Spec.AppDB.Security.ManagedCertificate = &mdbv1.ManagedCertificate{}
	om.Spec.AppDB.Members = 3
	om.Status.AppDbStatus.Members = 3
	return om
}

// TestOpsManagerManagedCertificate_DisallowedIssuerFailsEveryComponent checks that every Ops
// Manager component whose issuerRef points at an issuer the operator is not configured to allow
// fails with a message that names the component's field path, and that nothing is issued for it.
func TestOpsManagerManagedCertificate_DisallowedIssuerFailsEveryComponent(t *testing.T) {
	ctx := t.Context()
	disallowedIssuer := &mdbv1.IssuerRef{Name: "prod-ca", Kind: "ClusterIssuer"}
	readiness := certspkg.CertManagerReadiness{Ready: true, AllowedIssuers: certspkg.ParseAllowedIssuers("Issuer/mdb-certs")}

	t.Run("Ops Manager app server", func(t *testing.T) {
		om := newManagedCertificateTestOM()
		om.Spec.Security.ManagedCertificate.IssuerRef = disallowedIssuer
		c := newManagedCertificateKubeClient(t, om)
		r := newManagedCertificateTestReconciler(ctx, c)
		r.certManagerReadiness = readiness

		result := r.ensureOpsManagerCertificateAndCA(ctx, om, zap.S())
		assert.Equal(t, status.PhaseFailed, result.status.Phase())
		assert.Contains(t, result.status.Message(), "issuerRef spec.security.managedCertificate.issuerRef points at ClusterIssuer/prod-ca")
		require.NotNil(t, result.condition)
		assert.Contains(t, result.condition.Message, "points at ClusterIssuer/prod-ca")
		assert.Empty(t, listManagedCertificateObjects(t, ctx, c))
	})

	t.Run("queryable backup", func(t *testing.T) {
		om := newManagedCertificateTestOM()
		om.Spec.Security = nil
		om.Spec.Backup.ManagedCertificate = &omv1.ManagedCertificate{CertificateConfig: mdbv1.CertificateConfig{IssuerRef: disallowedIssuer}}
		c := newManagedCertificateKubeClient(t, om)
		r := newManagedCertificateTestReconciler(ctx, c)
		r.certManagerReadiness = readiness
		helper, err := NewOpsManagerReconcilerHelper(ctx, r, om, nil, zap.S())
		require.NoError(t, err)

		result := r.ensureBackupCertAndCA(ctx, om, helper, zap.S())
		assert.Equal(t, status.PhaseFailed, result.status.Phase())
		assert.Contains(t, result.status.Message(), "issuerRef spec.backup.managedCertificate.issuerRef points at ClusterIssuer/prod-ca")
		assert.Empty(t, listManagedCertificateObjects(t, ctx, c))
	})

	t.Run("internal AppDB", func(t *testing.T) {
		om := newAppDBManagedCertificateTestOM()
		om.Spec.AppDB.Security.ManagedCertificate.Server = &mdbv1.CertificateConfig{IssuerRef: disallowedIssuer}
		c := newManagedCertificateKubeClient(t, om)
		r := newManagedCertificateTestReconciler(ctx, c)
		r.certManagerReadiness = readiness

		result := r.ensureAppDBCertAndCA(ctx, om, zap.S())
		assert.Equal(t, status.PhaseFailed, result.status.Phase())
		assert.Contains(t, result.status.Message(), "issuerRef spec.applicationDatabase.security.managedCertificate.server.issuerRef points at ClusterIssuer/prod-ca")
		assert.Empty(t, listManagedCertificateObjects(t, ctx, c))
	})
}

func TestAppDBManagedCertificatePreparationOwnership(t *testing.T) {
	otherOwner := metav1.OwnerReference{APIVersion: "mongodb.com/v1", Kind: "MongoDB", Name: "other", UID: types.UID("other-uid")}

	for _, tc := range []struct {
		name        string
		statefulSet *appsv1.StatefulSet
		wantIssued  bool
	}{
		{name: "absent StatefulSet permits issuance", wantIssued: true},
		{
			name: "Ops Manager owner label permits issuance",
			statefulSet: &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{
				Name:      "managed-om-db",
				Namespace: mock.TestNamespace,
				Labels:    map[string]string{util.MongoDBOpsManagerResourceOwnerLabel: "managed-om"},
			}},
			wantIssued: true,
		},
		{
			name: "legacy owner reference permits issuance",
			statefulSet: &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{
				Name:            "managed-om-db",
				Namespace:       mock.TestNamespace,
				OwnerReferences: []metav1.OwnerReference{{APIVersion: "mongodb.com/v1", Kind: "MongoDBOpsManager", Name: "managed-om", UID: types.UID("managed-om-uid")}},
			}},
			wantIssued: true,
		},
		{
			name: "foreign owner label defers issuance",
			statefulSet: &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{
				Name:      "managed-om-db",
				Namespace: mock.TestNamespace,
				Labels:    map[string]string{util.MongoDBResourceOwnerLabel: "other-mdb"},
			}},
		},
		{
			name: "ownerless StatefulSet defers issuance",
			statefulSet: &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{
				Name:      "managed-om-db",
				Namespace: mock.TestNamespace,
			}},
		},
		{
			name: "foreign owner reference defers issuance",
			statefulSet: &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{
				Name:            "managed-om-db",
				Namespace:       mock.TestNamespace,
				OwnerReferences: []metav1.OwnerReference{otherOwner},
			}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			om := newAppDBManagedCertificateTestOM()
			objects := []client.Object{om}
			if tc.statefulSet != nil {
				objects = append(objects, tc.statefulSet)
			}
			c := newManagedCertificateKubeClient(t, objects...)
			r := newManagedCertificateTestReconciler(ctx, c)
			r.certManagerReadiness = certspkg.CertManagerReadiness{Ready: true}

			_, blocked, err := r.prepareManagedCertificates(ctx, om, newManagedCertificateTestHelper(t, r, om), zap.S())
			require.NoError(t, err)

			names := managedCertificateNames(listManagedCertificateObjects(t, ctx, c))
			if tc.wantIssued {
				assert.True(t, blocked, "issuance is pending until cert-manager reports the certificate ready")
				assert.Contains(t, names, om.Spec.AppDB.GetSecurity().MemberCertificateSecretName(om.Spec.AppDB.Name()))
				return
			}

			assert.False(t, blocked)
			assert.Empty(t, names, "deferral must not create the AppDB leaf or its server CA")
			configMaps := &corev1.ConfigMapList{}
			require.NoError(t, c.List(ctx, configMaps, client.InNamespace(mock.TestNamespace)))
			assert.Empty(t, configMaps.Items, "deferral must not publish an AppDB CA bundle")
			if tc.statefulSet == nil {
				return
			}
			persisted := &appsv1.StatefulSet{}
			require.NoError(t, c.Get(ctx, kube.ObjectKey(mock.TestNamespace, "managed-om-db"), persisted))
			assert.Equal(t, tc.statefulSet.Labels, persisted.Labels, "preparation must not claim or relabel the StatefulSet")
			assert.Equal(t, tc.statefulSet.Annotations, persisted.Annotations)
			assert.Equal(t, tc.statefulSet.OwnerReferences, persisted.OwnerReferences)
		})
	}
}

func TestAppDBManagedCertificatePreparationReadError(t *testing.T) {
	ctx := t.Context()
	om := newAppDBManagedCertificateTestOM()
	c := newManagedCertificateKubeClientWithInterceptor(t, interceptor.Funcs{
		Get: func(ctx context.Context, inner client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*appsv1.StatefulSet); ok {
				return errors.New("appdb statefulset read failed")
			}
			return inner.Get(ctx, key, obj, opts...)
		},
	}, om)
	r := newManagedCertificateTestReconciler(ctx, c)
	r.certManagerReadiness = certspkg.CertManagerReadiness{Ready: true}

	_, blocked, err := r.prepareManagedCertificates(ctx, om, newManagedCertificateTestHelper(t, r, om), zap.S())
	require.NoError(t, err)
	require.True(t, blocked)
	condition := managedCertificateCondition(t, ctx, c, om)
	require.NotNil(t, condition)
	assert.Equal(t, "IssuanceFailed", condition.Reason)
	assert.Contains(t, condition.Message, "appdb statefulset read failed")
	persisted := getPersistedManagedCertificateOM(t, ctx, c, om)
	assert.Equal(t, status.PhaseFailed, persisted.Status.AppDbStatus.Phase)
	assert.Contains(t, persisted.Status.AppDbStatus.Message, "appdb statefulset read failed")
	assert.Empty(t, listManagedCertificateObjects(t, ctx, c))
}

func TestAppDBManagedCertificatePreparationScopes(t *testing.T) {
	t.Run("missing cert-manager or RBAC keeps the diagnostic for an enabled AppDB", func(t *testing.T) {
		for _, cause := range []string{
			"cert-manager CRDs are not installed",
			"not allowed to create certificates in namespace my-namespace",
		} {
			t.Run(cause, func(t *testing.T) {
				om := newAppDBManagedCertificateTestOM()
				c := newManagedCertificateKubeClient(t, om)
				r := newManagedCertificateTestReconciler(t.Context(), c)
				r.certManagerReadiness = certspkg.CertManagerReadiness{NotReadyReason: cause}

				_, blocked, err := r.prepareManagedCertificates(t.Context(), om, newManagedCertificateTestHelper(t, r, om), zap.S())
				require.NoError(t, err)
				require.True(t, blocked)
				condition := managedCertificateCondition(t, t.Context(), c, om)
				require.NotNil(t, condition)
				assert.Equal(t, "IssuanceFailed", condition.Reason)
				assert.Contains(t, condition.Message, cause)
				persisted := getPersistedManagedCertificateOM(t, t.Context(), c, om)
				assert.Equal(t, status.PhaseFailed, persisted.Status.AppDbStatus.Phase)
				assert.Contains(t, persisted.Status.AppDbStatus.Message, cause)
				assert.Empty(t, listManagedCertificateObjects(t, t.Context(), c))
			})
		}
	})

	t.Run("external AppDB is skipped", func(t *testing.T) {
		om := newAppDBManagedCertificateTestOM()
		om.Spec.ExternalAppDBRef = &omv1.ExternalAppDBRef{Name: "external-db", Kind: "MongoDB"}
		c := newManagedCertificateKubeClient(t, om)
		r := newManagedCertificateTestReconciler(t.Context(), c)
		r.certManagerReadiness = certspkg.CertManagerReadiness{NotReadyReason: "cert-manager CRDs are not installed"}

		_, blocked, err := r.prepareManagedCertificates(t.Context(), om, newManagedCertificateTestHelper(t, r, om), zap.S())
		require.NoError(t, err)
		assert.False(t, blocked, "a deferred external AppDB must not turn a missing cert-manager into a rejection")
		assert.Empty(t, listManagedCertificateObjects(t, t.Context(), c))
	})

	t.Run("multi-cluster AppDB requires cert-manager", func(t *testing.T) {
		om := newAppDBManagedCertificateTestOM()
		om.Spec.AppDB.Topology = omv1.ClusterTopologyMultiCluster
		c := newManagedCertificateKubeClient(t, om)
		r := newManagedCertificateTestReconciler(t.Context(), c)
		r.certManagerReadiness = certspkg.CertManagerReadiness{NotReadyReason: "cert-manager CRDs are not installed"}

		_, blocked, err := r.prepareManagedCertificates(t.Context(), om, newManagedCertificateTestHelper(t, r, om), zap.S())
		require.NoError(t, err)
		assert.True(t, blocked)
		condition := managedCertificateCondition(t, t.Context(), c, om)
		require.NotNil(t, condition)
		assert.Contains(t, condition.Message, "cert-manager CRDs are not installed")
		assert.Empty(t, listManagedCertificateObjects(t, t.Context(), c))
	})

	t.Run("unmanaged AppDB is skipped", func(t *testing.T) {
		om := newAppDBManagedCertificateTestOM()
		om.Spec.AppDB.Security.ManagedCertificate = nil
		om.Spec.AppDB.Security.TLSConfig = &mdbv1.TLSConfig{Enabled: true, CA: "appdb-ca"}
		c := newManagedCertificateKubeClient(t, om)
		r := newManagedCertificateTestReconciler(t.Context(), c)
		r.certManagerReadiness = certspkg.CertManagerReadiness{Ready: true}

		_, blocked, err := r.prepareManagedCertificates(t.Context(), om, newManagedCertificateTestHelper(t, r, om), zap.S())
		require.NoError(t, err)
		assert.False(t, blocked)
		assert.Empty(t, listManagedCertificateObjects(t, t.Context(), c))
	})
}

func TestAppDBManagedCertificateIssuanceWithOMPending(t *testing.T) {
	ctx := t.Context()
	om := newManagedCertificateTestOM()
	om.Spec.AppDB.Security.ManagedCertificate = &mdbv1.ManagedCertificate{}
	c := newManagedCertificateKubeClient(t, om)
	r := newManagedCertificateTestReconciler(ctx, c)
	r.certManagerReadiness = certspkg.CertManagerReadiness{Ready: true}

	result, blocked, err := r.prepareManagedCertificates(ctx, om, newManagedCertificateTestHelper(t, r, om), zap.S())
	require.NoError(t, err)
	require.True(t, blocked)
	require.NotZero(t, result.RequeueAfter)

	names := managedCertificateNames(listManagedCertificateObjects(t, ctx, c))
	assert.Contains(t, names, om.TLSCertificateSecretName(), "Ops Manager issuance must be attempted")
	assert.Contains(t, names, om.Spec.AppDB.GetSecurity().MemberCertificateSecretName(om.Spec.AppDB.Name()),
		"AppDB issuance must be attempted even while the Ops Manager certificate is pending")
	assert.NotContains(t, names, om.QueryableBackupCertificateSecretName(), "Backup preparation remains inactive")

	condition := managedCertificateCondition(t, ctx, c, om)
	require.NotNil(t, condition)
	assert.Equal(t, metav1.ConditionFalse, condition.Status)
	assert.Equal(t, "Issuing", condition.Reason)
	assert.Contains(t, condition.Message, "OpsManager:")
	assert.Contains(t, condition.Message, "AppDB:")

	markAllManagedCertificatesReady(t, ctx, c)
	omCA, issue := managedOMTestCA(t)
	createSecretsForManagedCertificates(t, ctx, c, omCA)
	omLeaf := &corev1.Secret{}
	require.NoError(t, c.Get(ctx, kube.ObjectKey(om.Namespace, om.TLSCertificateSecretName()), omLeaf))
	omLeaf.Type = corev1.SecretTypeTLS
	omLeaf.Data[corev1.TLSCertKey], omLeaf.Data[corev1.TLSPrivateKeyKey] = issue()
	require.NoError(t, c.Update(ctx, omLeaf))
	issueAppDBManagedCertificate(t, ctx, c, om)

	_, blocked, err = r.prepareManagedCertificates(ctx, om, newManagedCertificateTestHelper(t, r, om), zap.S())
	require.NoError(t, err)
	require.False(t, blocked)
	condition = managedCertificateCondition(t, ctx, c, om)
	require.NotNil(t, condition)
	assert.Equal(t, metav1.ConditionTrue, condition.Status)
	assert.Equal(t, "AllCertificatesReady", condition.Reason)
	assert.NotContains(t, managedCertificateNames(listManagedCertificateObjects(t, ctx, c)), om.QueryableBackupCertificateSecretName(),
		"Backup preparation remains inactive even when Backup is configured")

	omBundle := &corev1.ConfigMap{}
	require.NoError(t, c.Get(ctx, kube.ObjectKey(om.Namespace, om.GetOpsManagerCA()), omBundle))
	assert.NotEmpty(t, omBundle.Data["mms-ca.crt"])
	appDBBundle := &corev1.ConfigMap{}
	require.NoError(t, c.Get(ctx, kube.ObjectKey(om.Namespace, "managed-om-db-managed-server-ca-bundle"), appDBBundle))
	assert.NotEmpty(t, appDBBundle.Data["ca-pem"])
	assert.Equal(t, "managed-om-db-managed-server-ca-bundle", om.Spec.AppDB.GetCAConfigMapName())
	assert.NotEqual(t, omBundle.Data["mms-ca.crt"], appDBBundle.Data["ca-pem"], "Ops Manager and AppDB keep separate trust chains")
}

func TestAppDBManagedCertificateCustomerConfiguration(t *testing.T) {
	ctx := t.Context()
	externalDomain := "external.example.com"
	om := newAppDBManagedCertificateTestOM()
	om.Spec.AppDB.ExternalAccessConfiguration = &mdbv1.ExternalAccessConfiguration{ExternalDomain: &externalDomain}
	om.Spec.AppDB.Security.TLSConfig = &mdbv1.TLSConfig{AdditionalCertificateDomains: []string{"alt.example.com"}}
	om.Spec.AppDB.Security.ManagedCertificate = &mdbv1.ManagedCertificate{
		Server: &mdbv1.CertificateConfig{
			IssuerRef: &mdbv1.IssuerRef{Name: "appdb-issuer", Kind: "ClusterIssuer"},
			AdditionalTrustedCAs: []mdbv1.CARef{{
				Name: "extra-ca",
				Kind: "ConfigMap",
				Key:  "ca-pem",
			}},
		},
		Subjects: &mdbv1.CertSubjects{Membership: &mdbv1.X509Subject{Organizations: []string{"AppDB Org"}, CommonName: "appdb.example.com"}},
	}
	extraCAPEM, _ := createMockCertAndKeyBytes()
	extraCA := string(extraCAPEM)
	c := newManagedCertificateKubeClient(t, om, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "extra-ca", Namespace: om.Namespace}, Data: map[string]string{"ca-pem": extraCA}})
	r := newManagedCertificateTestReconciler(ctx, c)
	r.certManagerReadiness = certspkg.CertManagerReadiness{Ready: true}

	_, blocked, err := r.prepareManagedCertificates(ctx, om, newManagedCertificateTestHelper(t, r, om), zap.S())
	require.NoError(t, err)
	require.True(t, blocked)

	leaf := getManagedCertificateObject(t, ctx, c, om.Spec.AppDB.GetSecurity().MemberCertificateSecretName(om.Spec.AppDB.Name()))
	require.NotNil(t, leaf.Spec.IssuerRef)
	assert.Equal(t, "appdb-issuer", leaf.Spec.IssuerRef.Name)
	assert.Equal(t, "ClusterIssuer", leaf.Spec.IssuerRef.Kind)
	require.NotNil(t, leaf.Spec.Subject)
	assert.Equal(t, []string{"AppDB Org"}, leaf.Spec.Subject.Organizations)
	assert.Equal(t, "appdb.example.com", leaf.Spec.CommonName)
	assert.Contains(t, leaf.Spec.DNSNames, "managed-om-db-0.managed-om-db-svc.my-namespace.svc.cluster.local")
	assert.Contains(t, leaf.Spec.DNSNames, "managed-om-db-0.external.example.com")
	assert.Contains(t, leaf.Spec.DNSNames, "managed-om-db-0.alt.example.com")

	for _, name := range []string{"managed-om-db-managed-clusterfile", "managed-om-db-managed-agent-certs", "managed-om-db-client-ca"} {
		err := c.Get(ctx, types.NamespacedName{Name: name, Namespace: om.Namespace}, &certmanagerv1.Certificate{})
		assert.True(t, apiErrors.IsNotFound(err), "SCRAM AppDB must not issue client/server-auth resources: %s", name)
	}

	markAllManagedCertificatesReady(t, ctx, c)
	createSecretsForManagedCertificates(t, ctx, c)
	appDBLeaf, _ := issueAppDBManagedCertificate(t, ctx, c, om)
	_, blocked, err = r.prepareManagedCertificates(ctx, om, newManagedCertificateTestHelper(t, r, om), zap.S())
	require.NoError(t, err)
	require.False(t, blocked)
	bundle := &corev1.ConfigMap{}
	require.NoError(t, c.Get(ctx, kube.ObjectKey(om.Namespace, "managed-om-db-managed-server-ca-bundle"), bundle))
	assert.Contains(t, bundle.Data["ca-pem"], string(appDBLeaf.Data["ca.crt"]))
	assert.Contains(t, bundle.Data["ca-pem"], extraCA, "additional trusted CAs must reach the shared issuance engine")
	assert.Equal(t, 2, strings.Count(bundle.Data["ca-pem"], "-----BEGIN CERTIFICATE-----"), "the bundle holds exactly the AppDB CA and the additional trusted CA")
	latestHash := bundle.Data[util.LatestHashSecretKey]
	require.NotEmpty(t, latestHash)
	assert.Equal(t, bundle.Data["ca-pem"], bundle.Data[latestHash])
}

func TestAppDBManagedCertificateUnusedClientWarning(t *testing.T) {
	ctx := t.Context()
	om := newAppDBManagedCertificateTestOM()
	om.Spec.AppDB.Security.ManagedCertificate.Client = &mdbv1.CertificateConfig{
		IssuerRef: &mdbv1.IssuerRef{Name: "unused-client-issuer"},
	}
	const unrelated = "an unrelated AppDB warning"
	om.Status.AppDbStatus.Warnings = []status.Warning{unrelated}
	c := newManagedCertificateKubeClient(t, om)
	r := newManagedCertificateTestReconciler(ctx, c)
	r.certManagerReadiness = certspkg.CertManagerReadiness{Ready: true}

	_, blocked, err := r.prepareManagedCertificates(ctx, om, newManagedCertificateTestHelper(t, r, om), zap.S())
	require.NoError(t, err)
	require.True(t, blocked)

	persisted := getPersistedManagedCertificateOM(t, ctx, c, om)
	warningText := make([]string, 0, len(persisted.Status.AppDbStatus.Warnings))
	for _, warning := range persisted.Status.AppDbStatus.Warnings {
		warningText = append(warningText, string(warning))
	}
	assert.Contains(t, strings.Join(warningText, "|"), unrelated, "unrelated warnings must not be cleared")
	require.Len(t, persisted.Status.AppDbStatus.Warnings, 2)
	assert.Contains(t, strings.Join(warningText, "|"), "spec.managedCertificate.client is set even though the deployment doesn't use x509")

	assert.NotContains(t, managedCertificateNames(listManagedCertificateObjects(t, ctx, c)), "managed-om-db-managed-clusterfile")
	err = c.Get(ctx, types.NamespacedName{Name: "managed-om-db-managed-client-ca-bundle", Namespace: om.Namespace}, &corev1.ConfigMap{})
	assert.True(t, apiErrors.IsNotFound(err), "SCRAM AppDB must not publish a client CA bundle")

	markAllManagedCertificatesReady(t, ctx, c)
	createSecretsForManagedCertificates(t, ctx, c)
	issueAppDBManagedCertificate(t, ctx, c, om)
	_, blocked, err = r.prepareManagedCertificates(ctx, om, newManagedCertificateTestHelper(t, r, om), zap.S())
	require.NoError(t, err)
	require.False(t, blocked)
	_, err = r.updateStatus(ctx, om, workflow.OK(), zap.S(), status.NewOMPartOption(status.AppDb))
	require.NoError(t, err)

	persisted = getPersistedManagedCertificateOM(t, ctx, c, om)
	warningText = warningText[:0]
	for _, warning := range persisted.Status.AppDbStatus.Warnings {
		warningText = append(warningText, string(warning))
	}
	joinedWarnings := strings.Join(warningText, "|")
	assert.Contains(t, joinedWarnings, unrelated, "unrelated warnings must survive a successful AppDB status update")
	assert.Contains(t, joinedWarnings, "spec.managedCertificate.client is set even though the deployment doesn't use x509")
	require.Len(t, persisted.Status.AppDbStatus.Warnings, 2, "the unused-client warning must be persisted exactly once")
}

func appDBManagedHostnames(om *omv1.MongoDBOpsManager) []string {
	opts := certspkg.AppDBManagedCertConfig(om)
	opts.Replicas = opts.MembersToCover
	hostnames, _ := certspkg.GetDNSNames(opts)
	return hostnames
}

func issueAppDBManagedCertificate(t *testing.T, ctx context.Context, c kubernetesClient.Client, om *omv1.MongoDBOpsManager) (*corev1.Secret, func() ([]byte, []byte)) {
	t.Helper()
	source := &corev1.Secret{}
	require.NoError(t, c.Get(ctx, kube.ObjectKey(om.Namespace, om.Spec.AppDB.GetSecurity().MemberCertificateSecretName(om.Spec.AppDB.Name())), source))
	ca, issue := managedTestCAWithDNSNames(t, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth}, appDBManagedHostnames(om)...)
	crt, key := issue()
	source.Type = corev1.SecretTypeTLS
	source.Data = map[string][]byte{"tls.crt": crt, "tls.key": key, "ca.crt": ca}
	require.NoError(t, c.Update(ctx, source))
	serverConfig := om.Spec.AppDB.GetSecurity().ManagedCertificate.Server
	if serverConfig == nil || serverConfig.IssuerRef == nil {
		caSecret := &corev1.Secret{}
		require.NoError(t, c.Get(ctx, kube.ObjectKey(om.Namespace, om.AppDBName()+"-server-ca"), caSecret))
		caSecret.Data = map[string][]byte{"tls.crt": ca, "ca.crt": ca}
		require.NoError(t, c.Update(ctx, caSecret))
	}
	return source, issue
}

func setupAppDBManagedDelivery(t *testing.T) (context.Context, *omv1.MongoDBOpsManager, kubernetesClient.Client, *ReconcileAppDbReplicaSet, *corev1.Secret, func() ([]byte, []byte)) {
	t.Helper()
	ctx := t.Context()
	om := newAppDBManagedCertificateTestOM()
	c := newManagedCertificateKubeClient(t, om)
	r := newManagedCertificateTestReconciler(ctx, c)
	r.certManagerReadiness = certspkg.CertManagerReadiness{Ready: true}

	_, blocked, err := r.prepareManagedCertificates(ctx, om, newManagedCertificateTestHelper(t, r, om), zap.S())
	require.NoError(t, err)
	require.True(t, blocked)
	require.Contains(t, managedCertificateNames(listManagedCertificateObjects(t, ctx, c)),
		om.Spec.AppDB.GetSecurity().MemberCertificateSecretName(om.Spec.AppDB.Name()),
		"the AppDB certificate must be issued before its TLS material can be delivered")

	markAllManagedCertificatesReady(t, ctx, c)
	createSecretsForManagedCertificates(t, ctx, c)

	source, issue := issueAppDBManagedCertificate(t, ctx, c, om)

	_, blocked, err = r.prepareManagedCertificates(ctx, om, newManagedCertificateTestHelper(t, r, om), zap.S())
	require.NoError(t, err)
	require.False(t, blocked)

	appDBReconciler, err := newAppDbReconciler(ctx, c, om, nil, zap.S())
	require.NoError(t, err)
	return ctx, om, c, appDBReconciler, source, issue
}

func deliverAppDBManagedPEM(t *testing.T, ctx context.Context, c kubernetesClient.Client, r *ReconcileAppDbReplicaSet, om *omv1.MongoDBOpsManager) (*corev1.Secret, string) {
	t.Helper()
	require.True(t, r.ensureTLSSecretAndCreatePEMIfNeeded(ctx, om, zap.S()).IsOK())
	pemSecret := &corev1.Secret{}
	require.NoError(t, c.Get(ctx, kube.ObjectKey(om.Namespace, om.Spec.AppDB.GetSecurity().MemberCertificateSecretName(om.Spec.AppDB.Name())+certspkg.OperatorGeneratedCertSuffix), pemSecret))
	hash := string(pemSecret.Data[util.LatestHashSecretKey])
	require.NotEmpty(t, hash)
	return pemSecret, hash
}

func buildAppDBManagedAutomationConfig(t *testing.T, ctx context.Context, c kubernetesClient.Client, om *omv1.MongoDBOpsManager) automationconfig.AutomationConfig {
	t.Helper()
	if err := createOpsManagerUserPasswordSecret(ctx, c, om, "my-password"); err != nil && !apiErrors.IsAlreadyExists(err) {
		require.NoError(t, err)
	}
	r, err := newAppDbReconciler(ctx, c, om, nil, zap.S())
	require.NoError(t, err)
	ac, err := r.buildAppDbAutomationConfig(ctx, om, nil, "", multicluster.LegacyCentralClusterName, zap.S())
	require.NoError(t, err)
	return ac
}

func TestAppDBManagedCertificatesDelivery(t *testing.T) {
	ctx, om, c, r, source, _ := setupAppDBManagedDelivery(t)
	sourceBefore := source.DeepCopy()

	pemSecret, hash := deliverAppDBManagedPEM(t, ctx, c, r, om)
	assert.Equal(t, certspkg.ManagedCertificateOwnerLabels(certspkg.AppDBManagedCertificateOwner(om)), pemSecret.Labels,
		"the AppDB -pem secret has to carry the UID label the delete sweep matches")
	assert.Equal(t, om.AppDBOwnerReferenceForMemberCluster(), pemSecret.OwnerReferences,
		"a single-cluster AppDB -pem secret is in the cluster that holds the Ops Manager, so garbage collection can remove it")
	expectedPEM := append(append([]byte{}, source.Data["tls.crt"]...), source.Data["tls.key"]...)
	assert.Equal(t, expectedPEM, pemSecret.Data[hash], "the delivered PEM is the exact tls.crt + tls.key concatenation")
	assert.Equal(t, hash, string(pemSecret.Data[util.LatestHashSecretKey]))
	assert.NotEqual(t, source.Name, pemSecret.Name)

	persistedSource := &corev1.Secret{}
	require.NoError(t, c.Get(ctx, kube.ObjectKey(source.Namespace, source.Name), persistedSource))
	assert.Equal(t, sourceBefore.Data, persistedSource.Data, "delivery must never rewrite cert-manager's source Secret")
	assert.Equal(t, sourceBefore.Type, persistedSource.Type)

	ac := buildAppDBManagedAutomationConfig(t, ctx, c, om)
	require.NotEmpty(t, ac.Processes)
	assert.Equal(t, "requireTLS", ac.Processes[0].Args26.Get("net.tls.mode").String())
	assert.Equal(t, fmt.Sprintf("%s/certs/%s", util.SecretVolumeMountPath, hash), ac.Processes[0].Args26.Get("net.tls.certificateKeyFile").String())
	require.NotNil(t, ac.TLSConfig)
	// With operator-managed certs the CA file path points at the hash-keyed bundle file so that a
	// widened or rotated bundle changes the automation config and triggers a mongod restart.
	bundleCM := &corev1.ConfigMap{}
	require.NoError(t, c.Get(ctx, kube.ObjectKey(om.Namespace, certspkg.ManagedServerCABundleConfigMapName(om.Spec.AppDB.Name())), bundleCM))
	assert.Equal(t, path.Join(util.ConfigMapVolumeCAMountPath, bundleCM.Data[util.LatestHashSecretKey]), ac.TLSConfig.CAFilePath)
	assert.Contains(t, ac.Auth.DeploymentAuthMechanisms, "SCRAM-SHA-256")

	scaler := scalers.GetAppDBScaler(om, multicluster.LegacyCentralClusterName, 0, nil)
	sts, err := operatorConstruct.AppDbStatefulSet(*om, nil, operatorConstruct.AppDBStatefulSetOptions{CertHash: hash}, scaler, appsv1.OnDeleteStatefulSetStrategyType, architectures.NonStatic, zap.S())
	require.NoError(t, err)

	volumes := map[string]corev1.Volume{}
	for _, volume := range sts.Spec.Template.Spec.Volumes {
		volumes[volume.Name] = volume
	}
	require.Contains(t, volumes, util.SecretVolumeName)
	require.NotNil(t, volumes[util.SecretVolumeName].Secret)
	assert.Equal(t, "managed-om-db-managed-cert-pem", volumes[util.SecretVolumeName].Secret.SecretName)
	require.Contains(t, volumes, "secret-ca")
	require.NotNil(t, volumes["secret-ca"].ConfigMap)
	assert.Equal(t, "managed-om-db-managed-server-ca-bundle", volumes["secret-ca"].ConfigMap.Name)
	for _, container := range sts.Spec.Template.Spec.Containers {
		assert.Contains(t, container.VolumeMounts, corev1.VolumeMount{Name: util.SecretVolumeName, MountPath: util.SecretVolumeMountPath + "/certs", ReadOnly: true})
		assert.Contains(t, container.VolumeMounts, corev1.VolumeMount{Name: "secret-ca", MountPath: util.ConfigMapVolumeCAMountPath, ReadOnly: true})
	}
}

func TestAppDBManagedHTTPSRenewal(t *testing.T) {
	ctx, om, c, r, source, issue := setupAppDBManagedDelivery(t)
	firstPEM, firstHash := deliverAppDBManagedPEM(t, ctx, c, r, om)
	firstResourceVersion := firstPEM.ResourceVersion

	samePEM, sameHash := deliverAppDBManagedPEM(t, ctx, c, r, om)
	assert.Equal(t, firstHash, sameHash)
	assert.Equal(t, firstPEM.Data, samePEM.Data)
	assert.Equal(t, firstResourceVersion, samePEM.ResourceVersion, "identical inputs must not rewrite the PEM Secret")

	crt, key := issue()
	// Read the secret again: the operator gave it an owner since it was written.
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(source), source))
	source.Type = corev1.SecretTypeTLS
	source.Data = map[string][]byte{"tls.crt": crt, "tls.key": key, "ca.crt": source.Data["ca.crt"]}
	require.NoError(t, c.Update(ctx, source))
	renewedSource := source.DeepCopy()

	renewedPEM, renewedHash := deliverAppDBManagedPEM(t, ctx, c, r, om)
	assert.NotEqual(t, firstHash, renewedHash)
	expectedRenewedPEM := append(append([]byte{}, renewedSource.Data["tls.crt"]...), renewedSource.Data["tls.key"]...)
	assert.Equal(t, expectedRenewedPEM, renewedPEM.Data[renewedHash])
	assert.Equal(t, firstHash, string(renewedPEM.Data[util.PreviousHashSecretKey]))
	assert.Equal(t, firstPEM.Data[firstHash], renewedPEM.Data[firstHash], "the previous leaf must be retained during renewal")

	persistedSource := &corev1.Secret{}
	require.NoError(t, c.Get(ctx, kube.ObjectKey(source.Namespace, source.Name), persistedSource))
	assert.Equal(t, renewedSource.Data, persistedSource.Data, "renewal delivery must never rewrite cert-manager's source Secret")

	ac := buildAppDBManagedAutomationConfig(t, ctx, c, om)
	require.NotEmpty(t, ac.Processes)
	assert.Equal(t, fmt.Sprintf("%s/certs/%s", util.SecretVolumeMountPath, renewedHash), ac.Processes[0].Args26.Get("net.tls.certificateKeyFile").String(),
		"the mounted automation config must point at the renewed leaf")
	assert.NotEqual(t, firstHash, renewedHash)

	scaler := scalers.GetAppDBScaler(om, multicluster.LegacyCentralClusterName, 0, nil)
	stsBeforeRenewal, err := operatorConstruct.AppDbStatefulSet(*om, nil, operatorConstruct.AppDBStatefulSetOptions{CertHash: firstHash}, scaler, appsv1.OnDeleteStatefulSetStrategyType, architectures.NonStatic, zap.S())
	require.NoError(t, err)
	stsAfterRenewal, err := operatorConstruct.AppDbStatefulSet(*om, nil, operatorConstruct.AppDBStatefulSetOptions{CertHash: renewedHash}, scaler, appsv1.OnDeleteStatefulSetStrategyType, architectures.NonStatic, zap.S())
	require.NoError(t, err)
	assert.Equal(t, stsBeforeRenewal.Spec.Template, stsAfterRenewal.Spec.Template,
		"the non-Vault delivery path picks up the leaf through automation config, so renewal must not change the AppDB pod template or its volumes")

	lastFailure := metav1.NewTime(time.Now().Add(-time.Hour))
	leaf := getManagedCertificateObject(t, ctx, c, om.Spec.AppDB.GetSecurity().MemberCertificateSecretName(om.Spec.AppDB.Name()))
	leaf.Status.LastFailureTime = &lastFailure
	require.NoError(t, c.Update(ctx, leaf))
	opsManagerReconciler := newManagedCertificateTestReconciler(ctx, c)
	opsManagerReconciler.certManagerReadiness = certspkg.CertManagerReadiness{Ready: true}
	_, blocked, err := opsManagerReconciler.prepareManagedCertificates(ctx, om, newManagedCertificateTestHelper(t, opsManagerReconciler, om), zap.S())
	require.NoError(t, err)
	assert.False(t, blocked, "a renewal failure must not block workload reconciliation")
	condition := managedCertificateCondition(t, ctx, c, om)
	require.NotNil(t, condition)
	assert.Equal(t, "RenewalFailed", condition.Reason)
}

func TestOpsManagerManagedCrossTrust(t *testing.T) {
	ctx := t.Context()
	opsManager := newManagedCertificateTestOM()
	opsManager.Spec.AppDB.Security.ManagedCertificate = nil
	opsManager.Spec.AppDB.Security.TLSConfig = &mdbv1.TLSConfig{Enabled: true, CA: "appdb-ca"}
	opsManager.Spec.Backup.ManagedCertificate = nil
	omCA, issue := managedOMTestCA(t)
	appDBCA, _ := managedOMTestCA(t)
	c := newManagedCertificateKubeClient(t, opsManager, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "appdb-ca", Namespace: opsManager.Namespace}, Data: map[string]string{"ca-pem": string(appDBCA)}})
	r := newManagedCertificateTestReconciler(ctx, c)
	r.certManagerReadiness = certspkg.CertManagerReadiness{Ready: true}
	r.ensureOpsManagerCertificateAndCA(ctx, opsManager, zap.S())
	markAllManagedCertificatesReady(t, ctx, c)
	createSecretsForManagedCertificates(t, ctx, c, omCA)
	leaf := &corev1.Secret{}
	require.NoError(t, c.Get(ctx, kube.ObjectKey(opsManager.Namespace, opsManager.TLSCertificateSecretName()), leaf))
	leaf.Type = corev1.SecretTypeTLS
	leaf.Data["tls.crt"], leaf.Data["tls.key"] = issue()
	require.NoError(t, c.Update(ctx, leaf))
	require.True(t, r.ensureOpsManagerCertificateAndCA(ctx, opsManager, zap.S()).status.IsOK())
	projectConfig, err := opsManager.GetAppDBProjectConfig(ctx, c)
	require.NoError(t, err)
	assert.Equal(t, "managed-om-managed-om-ca-bundle", projectConfig.SSLMMSCAConfigMap)
	assert.Equal(t, string(omCA), projectConfig.SSLMMSCAConfigMapContents)
	secretClient := secrets.SecretClient{KubeClient: c}
	member := multicluster.GetLegacyCentralMemberCluster(1, 0, c, secretClient)
	helper, err := NewOpsManagerReconcilerHelper(ctx, r, opsManager, nil, zap.S())
	require.NoError(t, err)
	appDBConfig := &AppDBConfig{IsTLSEnabled: true, CAConfigMapName: "appdb-ca"}
	r.ensureConfiguration(helper, appDBConfig, zap.S())
	assert.Equal(t, omv1.GetAppDBCaPemPath(), opsManager.Spec.Configuration[util.MmsMongoCA])
	sts, err := operatorConstruct.OpsManagerStatefulSet(ctx, secretClient, opsManager, member, zap.S(), operatorConstruct.WithAppDBTLSCAConfigMapName(appDBConfig.CAConfigMapName))
	require.NoError(t, err)
	assert.True(t, slices.ContainsFunc(sts.Spec.Template.Spec.Volumes, func(v corev1.Volume) bool {
		return v.Name == "appdb-ca-certificate" && v.ConfigMap != nil && v.ConfigMap.Name == "appdb-ca"
	}))
	bundle := &corev1.ConfigMap{}
	require.NoError(t, c.Get(ctx, kube.ObjectKey(opsManager.Namespace, opsManager.GetOpsManagerCA()), bundle))
	assert.Equal(t, string(omCA), bundle.Data["mms-ca.crt"])
	assert.NotContains(t, bundle.Data["mms-ca.crt"], string(appDBCA))
}

func TestOpsManagerReplicateConfigMapPreservesSourceAndUpdatesMembers(t *testing.T) {
	for _, tt := range []struct{ name, key string }{
		{name: "test-om-db-managed-server-ca-bundle", key: "ca-pem"},
		{name: "legacy-appdb-ca", key: "ca-pem"},
		{name: "kmip-ca", key: "ca.pem"},
		{name: "logback-config", key: "logback.xml"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			testOm := DefaultOpsManagerBuilder().SetOpsManagerTopology(mdbv1.ClusterTopologyMultiCluster).Build()
			source := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name: tt.name, Namespace: testOm.Namespace, UID: types.UID("source-uid"),
					Labels:          map[string]string{util.MongoDBResourceOwnerLabel: "test-om-db"},
					OwnerReferences: []metav1.OwnerReference{{APIVersion: "mongodb.com/v1", Kind: "MongoDB", Name: "test-om-db", UID: types.UID("database-uid")}},
				},
				Data: map[string]string{tt.key: "before-rotation"},
			}
			rotated := false
			var rotatedResourceVersion string
			central := newManagedCertificateKubeClientWithInterceptor(t, interceptor.Funcs{
				Get: func(ctx context.Context, inner client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if err := inner.Get(ctx, key, obj, opts...); err != nil {
						return err
					}
					if key == kube.ObjectKey(testOm.Namespace, tt.name) && !rotated {
						rotated = true
						updated := obj.(*corev1.ConfigMap).DeepCopy()
						updated.Data = map[string]string{tt.key: "after-rotation"}
						require.NoError(t, inner.Update(ctx, updated))
						rotatedResourceVersion = updated.ResourceVersion
					}
					return nil
				},
			}, source)
			memberCopy := source.DeepCopy()
			memberCopy.UID = types.UID("member-copy-uid")
			memberCopy.OwnerReferences = nil
			memberCopy.Labels = map[string]string{"another-controller": "database"}
			memberCopy.Annotations = map[string]string{"retain": "annotation"}
			memberCopy.Data = map[string]string{tt.key: "stale", "obsolete-key": "remove"}
			member := newManagedCertificateKubeClient(t, memberCopy)
			r := newManagedCertificateTestReconciler(ctx, central)
			helper := &OpsManagerReconcilerHelper{
				opsManager: testOm,
				memberClusters: []multicluster.MemberCluster{
					{Name: "shared-central", Client: central, Healthy: true},
					{Name: "remote", Client: member, Healthy: true},
				},
			}

			for _, wantMemberData := range []string{"before-rotation", "after-rotation"} {
				require.NoError(t, r.replicateConfigMapInMemberClusters(ctx, helper, testOm.Namespace, tt.name, testOm.GetOwnerLabels()))
				persistedSource, err := central.GetConfigMap(ctx, kube.ObjectKey(testOm.Namespace, tt.name))
				require.NoError(t, err)
				assert.Equal(t, map[string]string{tt.key: "after-rotation"}, persistedSource.Data, "copying must not revert a concurrently updated source")
				assert.Equal(t, rotatedResourceVersion, persistedSource.ResourceVersion, "OM must never write the source onto itself")
				assert.Equal(t, source.Labels, persistedSource.Labels)
				assert.Equal(t, source.OwnerReferences, persistedSource.OwnerReferences)
				persistedCopy, err := member.GetConfigMap(ctx, kube.ObjectKey(testOm.Namespace, tt.name))
				require.NoError(t, err)
				assert.Equal(t, map[string]string{tt.key: wantMemberData}, persistedCopy.Data)
				assert.Equal(t, testOm.GetOwnerLabels(), persistedCopy.Labels)
				assert.Empty(t, persistedCopy.OwnerReferences)
			}
		})
	}
}

// TestOpsManagerReplicateConfigMapLeavesExternalManagedBundleToTheDatabase covers a multi-cluster OM
// whose external AppDB also publishes its managed CA bundle into the member clusters. The database owns
// those copies, so the Ops Manager must leave them untouched instead of replacing their labels and
// making the two controllers fight over the same object.
func TestOpsManagerReplicateConfigMapLeavesExternalManagedBundleToTheDatabase(t *testing.T) {
	ctx := t.Context()
	testOm := DefaultOpsManagerBuilder().SetOpsManagerTopology(mdbv1.ClusterTopologyMultiCluster).Build()
	source := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "test-om-db-managed-server-ca-bundle", Namespace: testOm.Namespace, UID: types.UID("source-uid")},
		Data:       map[string]string{"ca-pem": "current"},
	}
	central := newManagedCertificateKubeClient(t, source)
	databaseLabels := certspkg.ManagedCertificateOwnerLabels(&metav1.ObjectMeta{UID: types.UID("database-uid")})
	shared := newManagedCertificateKubeClient(t, &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: source.Name, Namespace: testOm.Namespace, UID: types.UID("member-copy-uid"), Labels: databaseLabels},
		Data:       map[string]string{"ca-pem": "stale"},
	})
	omOnly := newManagedCertificateKubeClient(t)
	r := newManagedCertificateTestReconciler(ctx, central)
	helper := &OpsManagerReconcilerHelper{
		opsManager: testOm,
		memberClusters: []multicluster.MemberCluster{
			{Name: "shared", Client: shared, Healthy: true},
			{Name: "om-only", Client: omOnly, Healthy: true},
		},
	}

	require.NoError(t, r.replicateConfigMapInMemberClusters(ctx, helper, testOm.Namespace, source.Name, testOm.GetOwnerLabels()))

	persisted, err := shared.GetConfigMap(ctx, kube.ObjectKey(testOm.Namespace, source.Name))
	require.NoError(t, err)
	assert.Equal(t, databaseLabels, persisted.Labels, "the database owns its copy and the labels that clean it up")
	assert.Equal(t, map[string]string{"ca-pem": "stale"}, persisted.Data, "the Ops Manager must not write the database-owned copy")

	copied, err := omOnly.GetConfigMap(ctx, kube.ObjectKey(testOm.Namespace, source.Name))
	require.NoError(t, err)
	assert.Equal(t, testOm.GetOwnerLabels(), copied.Labels)
	assert.Equal(t, source.Data, copied.Data, "clusters the database does not publish to still get the bundle")
}

// TestOpsManagerStatefulSetsRollOnAppDBCABundleChange checks that the Ops Manager and backup daemon
// StatefulSets the reconciler writes carry the managed AppDB CA bundle hash. Both hold the AppDB CA
// in their client setup, so the operator must restart them on the widened bundle before it re-issues
// the AppDB leaf on the new CA, otherwise they lose the AppDB until their liveness probe fails.
func TestOpsManagerStatefulSetsRollOnAppDBCABundleChange(t *testing.T) {
	ctx := t.Context()
	opsManager := newAppDBManagedCertificateTestOM()
	opsManager.Spec.Backup.Enabled = true
	opsManager.Spec.Backup.Members = 1
	c := newManagedCertificateKubeClient(t, opsManager)
	r := newManagedCertificateTestReconciler(ctx, c)
	helper := newManagedCertificateTestHelper(t, r, opsManager)
	member := helper.GetMemberClusters()[0]

	for _, hash := range []string{"hash-one", "hash-two"} {
		appDBConfig := &AppDBConfig{IsTLSEnabled: true, CAConfigMapName: opsManager.Spec.AppDB.GetCAConfigMapName(), CABundleHash: hash}

		omSts, err := r.createOpsManagerStatefulsetInMemberCluster(ctx, helper, appDBConfig, member, "init-om", "om", zap.S())
		require.NoError(t, err)
		assert.Equal(t, hash, omSts.Spec.Template.Annotations[operatorConstruct.AppDBCABundleHashAnnotation])

		backupSts, err := r.createBackupDaemonStatefulset(ctx, helper, appDBConfig, member, "init-om", "om", zap.S())
		require.NoError(t, err)
		assert.Equal(t, hash, backupSts.Spec.Template.Annotations[operatorConstruct.AppDBCABundleHashAnnotation])
	}
}

// TestOpsManagerManagedCertificateMigrationCheckpoint pins when the last-successful-spec annotation
// is written during a legacy-to-managed migration: pending certificate work must leave it alone, and
// a successful reconciliation must store both operator-managed security blocks.
func TestOpsManagerManagedCertificateMigrationCheckpoint(t *testing.T) {
	ctx := t.Context()
	opsManager := newManagedCertificateTestOM()
	opsManager.Spec.Backup.Enabled = false
	opsManager.Spec.Backup.ManagedCertificate = nil
	opsManager.Spec.AppDB.Security.ManagedCertificate = &mdbv1.ManagedCertificate{}
	opsManager.Spec.AppDB.Members = 3
	opsManager.Status.AppDbStatus.Members = 3

	// A successful legacy reconciliation left a baseline behind; a TLS-off baseline keeps this test
	// focused on the checkpoint rather than on the AppDB certificate seeding.
	legacyBaseline, err := json.Marshal(omv1.MongoDBOpsManagerSpec{
		Version:  opsManager.Spec.Version,
		Replicas: 1,
		AppDB: &omv1.AppDBSpec{
			Version:  opsManager.Spec.AppDB.Version,
			Members:  3,
			Security: &mdbv1.Security{Authentication: opsManager.Spec.AppDB.Security.Authentication},
		},
	})
	require.NoError(t, err)
	opsManager.Annotations = map[string]string{util.LastAchievedSpec: string(legacyBaseline)}

	omConnectionFactory := om.NewDefaultCachedOMConnectionFactory()
	kubeClient := mock.NewEmptyFakeClientWithInterceptor(omConnectionFactory, opsManager.DeepCopy())

	adminSecret := secret.Builder().
		SetName(opsManager.Spec.AdminSecret).
		SetNamespace(opsManager.Namespace).
		SetStringMapToData(map[string]string{"Username": "jane.doe@g.com", "Password": "pwd", "FirstName": "Jane", "LastName": "Doe"}).
		SetLabels(map[string]string{}).
		SetOwnerReferences(kube.BaseOwnerReference(opsManager)).
		Build()
	initializer := &MockedInitializer{expectedOmURL: opsManager.CentralURL(), t: t, skipChecks: true}
	reconciler := NewOpsManagerReconciler(ctx, kubeClient, nil, images.ImageUrls{}, "", "", architectures.NonStatic, "", "", corev1.PullNever,
		omConnectionFactory.GetConnectionFunc, initializer, func(baseUrl string, user string, publicApiKey string, ca *string) api.OpsManagerAdmin {
			return api.NewMockedAdminProvider(baseUrl, user, publicApiKey, false).(*api.MockedOmAdmin)
		})
	reconciler.certManagerReadiness = certspkg.CertManagerReadiness{Ready: true}
	require.NoError(t, reconciler.client.CreateSecret(ctx, adminSecret))

	// Pending: the certificates are not issued yet, so the reconciliation stops before the
	// success-only checkpoint and the resource has no baseline.
	_, err = reconciler.Reconcile(ctx, requestFromObject(opsManager))
	require.NoError(t, err)
	pending := getPersistedManagedCertificateOM(t, ctx, kubeClient, opsManager)
	assert.Equal(t, string(legacyBaseline), pending.Annotations[util.LastAchievedSpec],
		"a pending reconciliation must leave the last successful baseline unchanged")

	// Issue every certificate and let the consumers mount the managed material.
	markManagedCertificatesReadyForMigration(t, ctx, kubeClient)
	createSecretsForManagedCertificates(t, ctx, kubeClient)
	issueAppDBManagedCertificate(t, ctx, kubeClient, opsManager)

	omCA, issueOM := managedTestCAWithDNSNames(t, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth})
	omCRT, omKey := issueOM()
	omTLS := &corev1.Secret{}
	require.NoError(t, kubeClient.Get(ctx, kube.ObjectKey(opsManager.Namespace, opsManager.TLSCertificateSecretName()), omTLS))
	omTLS.Type = corev1.SecretTypeTLS
	omTLS.Data = map[string][]byte{"tls.crt": omCRT, "tls.key": omKey}
	require.NoError(t, kubeClient.Update(ctx, omTLS))

	// The placeholder secrets have to carry real PEM material before the CA bundles are published.
	omCASecret := &corev1.Secret{}
	require.NoError(t, kubeClient.Get(ctx, kube.ObjectKey(opsManager.Namespace, opsManager.Name+"-managed-om-server-ca"), omCASecret))
	omCASecret.Data = map[string][]byte{"tls.crt": omCA, "ca.crt": omCA}
	require.NoError(t, kubeClient.Update(ctx, omCASecret))

	helper, err := NewOpsManagerReconcilerHelper(ctx, reconciler, opsManager, nil, zap.S())
	require.NoError(t, err)
	_, blocked, err := reconciler.prepareManagedCertificates(ctx, opsManager, helper, zap.S())
	require.NoError(t, err)
	require.False(t, blocked)

	// The first pass creates the workloads and may requeue for monitoring; the second reaches the
	// success checkpoint.
	_, err = reconciler.Reconcile(ctx, requestFromObject(opsManager))
	require.NoError(t, err)
	_, err = reconciler.Reconcile(ctx, requestFromObject(opsManager))
	require.NoError(t, err)

	succeeded := getPersistedManagedCertificateOM(t, ctx, kubeClient, opsManager)
	require.Contains(t, succeeded.Annotations, util.LastAchievedSpec,
		"a successful reconciliation must checkpoint the applied spec")
	last, err := succeeded.GetLastSpec()
	require.NoError(t, err)
	require.NotNil(t, last)
	require.NotNil(t, last.Security)
	require.NotNil(t, last.Security.ManagedCertificate, "the checkpoint must store the managed Ops Manager security block")
	require.NotNil(t, last.AppDB)
	require.NotNil(t, last.AppDB.Security)
	require.NotNil(t, last.AppDB.Security.ManagedCertificate, "the checkpoint must store the managed AppDB security block")
}

const (
	migrationTrustLegacyOMCertificate = "managed-om-legacy-cert"
	migrationTrustLegacyOMCA          = "managed-om-legacy-ca"
	migrationTrustLegacyAppDBCert     = "appdb-managed-om-db-cert"
	migrationTrustLegacyAppDBCA       = "managed-om-legacy-appdb-ca"
)

// managedOMTrustMigrationSecurity is an Ops Manager security block that uses operator-managed
// certificates through a user issuer, so tests control the managed CA from the issued Secret.
func managedOMTrustMigrationSecurity(additional []mdbv1.CARef) *omv1.MongoDBOpsManagerSecurity {
	return &omv1.MongoDBOpsManagerSecurity{
		ManagedCertificate: &omv1.ManagedCertificate{
			CertificateConfig: mdbv1.CertificateConfig{
				IssuerRef:            &mdbv1.IssuerRef{Name: "om-managed-issuer", Kind: "Issuer"},
				AdditionalTrustedCAs: additional,
			},
		},
	}
}

// newOMTrustMigrationFixture starts an OM HTTPS migration with a successful legacy spec
// checkpoint. It leaves the resource after the issuance pass, so the caller can provide the
// managed leaf and the legacy material before the preparation runs again and the trust check is
// reached. A nil lastSecurity keeps the resource out of a migration.
func newOMTrustMigrationFixture(t *testing.T, lastSecurity *omv1.MongoDBOpsManagerSecurity, managedSecurity *omv1.MongoDBOpsManagerSecurity) (context.Context, *omv1.MongoDBOpsManager, kubernetesClient.Client, *OpsManagerReconciler, string) {
	t.Helper()
	ctx := t.Context()
	om := newManagedCertificateTestOM()
	om.Spec.Backup.Enabled = false
	om.Spec.Backup.ManagedCertificate = nil
	om.Spec.AppDB.Security.ManagedCertificate = nil
	if managedSecurity == nil {
		managedSecurity = managedOMTrustMigrationSecurity(nil)
	}
	om.Spec.Security = managedSecurity
	if lastSecurity != nil {
		lastSpec, err := json.Marshal(omv1.MongoDBOpsManagerSpec{
			Version:  om.Spec.Version,
			Replicas: om.Spec.Replicas,
			Security: lastSecurity,
		})
		require.NoError(t, err)
		om.Annotations = map[string]string{util.LastAchievedSpec: string(lastSpec)}
	}

	c := newManagedCertificateKubeClient(t, om)
	r := newManagedCertificateTestReconciler(ctx, c)
	r.certManagerReadiness = certspkg.CertManagerReadiness{Ready: true}
	_, blocked, err := r.prepareManagedCertificates(ctx, om, newManagedCertificateTestHelper(t, r, om), zap.S())
	require.NoError(t, err)
	require.True(t, blocked, "the first pass has to wait for cert-manager issuance")
	markAllManagedCertificatesReady(t, ctx, c)
	createSecretsForManagedCertificates(t, ctx, c)
	return ctx, om, c, r, om.Annotations[util.LastAchievedSpec]
}

// writeMigrationManagedLeaf replaces the issued Secret with a real leaf so preparation can
// inspect the certificate and its CA.
func writeMigrationManagedLeaf(t *testing.T, ctx context.Context, c kubernetesClient.Client, secretName string, caPEM, crt, key []byte) {
	t.Helper()
	s := &corev1.Secret{}
	require.NoError(t, c.Get(ctx, kube.ObjectKey(mock.TestNamespace, secretName), s))
	s.Type = corev1.SecretTypeTLS
	s.Data = map[string][]byte{corev1.TLSCertKey: crt, corev1.TLSPrivateKeyKey: key, corev1.ServiceAccountRootCAKey: caPEM}
	require.NoError(t, c.Update(ctx, s))
}

func writeMigrationSecret(t *testing.T, ctx context.Context, c kubernetesClient.Client, name string, data map[string][]byte) {
	t.Helper()
	require.NoError(t, c.Create(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: mock.TestNamespace},
		Data:       data,
	}))
}

// writeMigrationTLSCertificate writes the kubernetes.io/tls form the construction reads through
// tls.crt.
func writeMigrationTLSCertificate(t *testing.T, ctx context.Context, c kubernetesClient.Client, name string, cert []byte) {
	t.Helper()
	require.NoError(t, c.Create(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: mock.TestNamespace},
		Type:       corev1.SecretTypeTLS,
		Data:       map[string][]byte{corev1.TLSCertKey: cert},
	}))
}

// writeMigrationLegacyPEM writes the derived -pem Secret a legacy deployment uses. Its active
// certificate file is the material the workload actually serves and the seeder retains.
func writeMigrationLegacyPEM(t *testing.T, ctx context.Context, c kubernetesClient.Client, baseName string, cert []byte) {
	t.Helper()
	const hash = "legacy-hash"
	writeMigrationSecret(t, ctx, c, baseName+certspkg.OperatorGeneratedCertSuffix, map[string][]byte{
		util.LatestHashSecretKey: []byte(hash),
		hash:                     cert,
	})
}

func writeMigrationCAConfigMap(t *testing.T, ctx context.Context, c kubernetesClient.Client, name, key string, caPEM []byte) {
	t.Helper()
	require.NoError(t, c.Create(ctx, &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: mock.TestNamespace},
		Data:       map[string]string{key: string(caPEM)},
	}))
}

func migrationServerCertificate(t *testing.T, issue func() ([]byte, []byte)) []byte {
	t.Helper()
	crt, _ := issue()
	require.NotEmpty(t, crt)
	return crt
}

func writeMigrationManagedLeafFromIssue(t *testing.T, ctx context.Context, c kubernetesClient.Client, secretName string, caPEM []byte, issue func() ([]byte, []byte)) {
	t.Helper()
	crt, key := issue()
	require.NotEmpty(t, caPEM)
	require.NotEmpty(t, crt)
	writeMigrationManagedLeaf(t, ctx, c, secretName, caPEM, crt, key)
}

// TestOpsManagerManagedCertificateMigrationTrustOM covers the Ops Manager HTTPS preflight.
// The guard runs in the managed preparation path after issuance and before any workload is
// reconciled, so the tests stop at prepareManagedCertificates.
func TestOpsManagerManagedCertificateMigrationTrustOM(t *testing.T) {
	legacySecurity := func() *omv1.MongoDBOpsManagerSecurity {
		return &omv1.MongoDBOpsManagerSecurity{
			TLS: omv1.MongoDBOpsManagerTLS{
				SecretRef: omv1.TLSSecretRef{Name: migrationTrustLegacyOMCertificate},
				CA:        migrationTrustLegacyOMCA,
			},
		}
	}
	managedBundle := "managed-om-managed-om-ca-bundle"

	t.Run("the same CA passes", func(t *testing.T) {
		ctx, om, c, r, baseline := newOMTrustMigrationFixture(t, legacySecurity(), nil)
		ca, issue := managedTestCAWithDNSNames(t, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, "managed-om-svc.my-namespace.svc.cluster.local")
		writeMigrationManagedLeafFromIssue(t, ctx, c, om.TLSCertificateSecretName(), ca, issue)
		writeMigrationTLSCertificate(t, ctx, c, migrationTrustLegacyOMCertificate, migrationServerCertificate(t, issue))
		writeMigrationCAConfigMap(t, ctx, c, migrationTrustLegacyOMCA, util.CaCertMMS, ca)

		_, blocked, err := r.prepareManagedCertificates(ctx, om, newManagedCertificateTestHelper(t, r, om), zap.S())
		require.NoError(t, err)
		assert.False(t, blocked, "a migration that keeps the CA must pass")
		assert.Equal(t, baseline, getPersistedManagedCertificateOM(t, ctx, c, om).Annotations[util.LastAchievedSpec])
	})

	t.Run("a managed bundle missing the legacy signer blocks Ops Manager", func(t *testing.T) {
		ctx, om, c, r, baseline := newOMTrustMigrationFixture(t, legacySecurity(), nil)
		managedCA, issueManaged := managedTestCAWithDNSNames(t, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth})
		legacyCA, issueLegacy := managedTestCAWithDNSNames(t, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth})
		writeMigrationManagedLeafFromIssue(t, ctx, c, om.TLSCertificateSecretName(), managedCA, issueManaged)
		writeMigrationTLSCertificate(t, ctx, c, migrationTrustLegacyOMCertificate, migrationServerCertificate(t, issueLegacy))
		// The old trust bundle already recognises the managed signer, isolating the managed bundle.
		writeMigrationCAConfigMap(t, ctx, c, migrationTrustLegacyOMCA, util.CaCertMMS, append(append([]byte{}, managedCA...), legacyCA...))

		_, blocked, err := r.prepareManagedCertificates(ctx, om, newManagedCertificateTestHelper(t, r, om), zap.S())
		require.NoError(t, err)
		require.True(t, blocked, "a managed bundle that only trusts the new CA has to block the migration")
		persisted := getPersistedManagedCertificateOM(t, ctx, c, om)
		assert.Equal(t, status.PhaseFailed, persisted.Status.OpsManagerStatus.Phase)
		assert.Equal(t, baseline, persisted.Annotations[util.LastAchievedSpec], "the failed preflight must keep the successful-spec checkpoint")
		condition := managedCertificateCondition(t, ctx, c, om)
		require.NotNil(t, condition)
		assert.Contains(t, condition.Message, "Ops Manager")
		assert.Contains(t, condition.Message, managedBundle)
		assert.Contains(t, condition.Message, migrationTrustLegacyOMCertificate)
		assert.Contains(t, condition.Message, `"key": "mms-ca.crt"`, "the example has to use the Ops Manager CA file name")
	})

	t.Run("an older bundle entry that the active hash does not reference does not count as configured trust", func(t *testing.T) {
		ctx, om, c, r, _ := newOMTrustMigrationFixture(t, legacySecurity(), nil)
		managedCA, issueManaged := managedTestCAWithDNSNames(t, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth})
		legacyCA, issueLegacy := managedTestCAWithDNSNames(t, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth})
		writeMigrationManagedLeafFromIssue(t, ctx, c, om.TLSCertificateSecretName(), managedCA, issueManaged)
		writeMigrationTLSCertificate(t, ctx, c, migrationTrustLegacyOMCertificate, migrationServerCertificate(t, issueLegacy))
		// An old entry is still in the ConfigMap, but neither the active hash nor the previous
		// hash that the workload selects references it.
		writeMigrationCAConfigMap(t, ctx, c, migrationTrustLegacyOMCA, util.CaCertMMS, append(append([]byte{}, managedCA...), legacyCA...))
		require.NoError(t, c.Create(ctx, &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: managedBundle, Namespace: mock.TestNamespace},
			Data: map[string]string{
				util.LatestHashSecretKey: "active",
				"active":                 string(managedCA),
				"stale":                  string(legacyCA),
			},
		}))

		_, blocked, err := r.prepareManagedCertificates(ctx, om, newManagedCertificateTestHelper(t, r, om), zap.S())
		require.NoError(t, err)
		require.True(t, blocked, "an unreferenced older bundle entry must not satisfy the active trust check")
		condition := managedCertificateCondition(t, ctx, c, om)
		require.NotNil(t, condition)
		assert.Contains(t, condition.Message, managedBundle)
	})

	t.Run("a different CA passes when additionalTrustedCAs keeps the legacy signer", func(t *testing.T) {
		ctx, om, c, r, baseline := newOMTrustMigrationFixture(t, legacySecurity(), nil)
		managedCA, issueManaged := managedTestCAWithDNSNames(t, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth})
		legacyCA, issueLegacy := managedTestCAWithDNSNames(t, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth})
		om.Spec.Security = managedOMTrustMigrationSecurity([]mdbv1.CARef{{Name: "legacy-signer-ca", Kind: "ConfigMap", Key: util.CaCertMMS}})
		writeMigrationManagedLeafFromIssue(t, ctx, c, om.TLSCertificateSecretName(), managedCA, issueManaged)
		writeMigrationTLSCertificate(t, ctx, c, migrationTrustLegacyOMCertificate, migrationServerCertificate(t, issueLegacy))
		// The legacy ConfigMap trusts only the old signer. additionalTrustedCAs puts that signer
		// in the managed bundle; the legacy CA does not have to trust the new issuer.
		writeMigrationCAConfigMap(t, ctx, c, migrationTrustLegacyOMCA, util.CaCertMMS, legacyCA)
		writeMigrationCAConfigMap(t, ctx, c, "legacy-signer-ca", util.CaCertMMS, legacyCA)

		_, blocked, err := r.prepareManagedCertificates(ctx, om, newManagedCertificateTestHelper(t, r, om), zap.S())
		require.NoError(t, err)
		assert.False(t, blocked, "a different CA passes when the managed bundle keeps the legacy signer")
		assert.Equal(t, baseline, getPersistedManagedCertificateOM(t, ctx, c, om).Annotations[util.LastAchievedSpec])
	})

	t.Run("overlapping configured trust passes", func(t *testing.T) {
		prepareOverlappingOMTrustFixture(t)
	})

	t.Run("a raw server.pem legacy Secret is parsed", func(t *testing.T) {
		ctx, om, c, r, _ := newOMTrustMigrationFixture(t, legacySecurity(), nil)
		ca, issue := managedTestCAWithDNSNames(t, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth})
		managedCRT, managedKey := issue()
		writeMigrationManagedLeaf(t, ctx, c, om.TLSCertificateSecretName(), ca, managedCRT, managedKey)
		legacyCRT, legacyKey := issue()
		writeMigrationSecret(t, ctx, c, migrationTrustLegacyOMCertificate, map[string][]byte{"server.pem": append(append([]byte{}, legacyCRT...), legacyKey...)})
		writeMigrationCAConfigMap(t, ctx, c, migrationTrustLegacyOMCA, util.CaCertMMS, ca)

		_, blocked, err := r.prepareManagedCertificates(ctx, om, newManagedCertificateTestHelper(t, r, om), zap.S())
		require.NoError(t, err)
		assert.False(t, blocked, "the raw OM server.pem form has to be read like tls.crt")
	})

	t.Run("a raw Opaque OM Secret uses server.pem even when tls.crt is present", func(t *testing.T) {
		ctx, om, c, r, _ := newOMTrustMigrationFixture(t, legacySecurity(), nil)
		managedCA, issueManaged := managedTestCAWithDNSNames(t, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth})
		legacyCA, issueLegacy := managedTestCAWithDNSNames(t, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth})
		writeMigrationManagedLeafFromIssue(t, ctx, c, om.TLSCertificateSecretName(), managedCA, issueManaged)
		writeMigrationCAConfigMap(t, ctx, c, migrationTrustLegacyOMCA, util.CaCertMMS, append(append([]byte{}, managedCA...), legacyCA...))
		// The Opaque form is mounted as server.pem. tls.crt is not used by the pod, so a
		// conflicting trusted tls.crt must not hide an untrusted server.pem.
		writeMigrationSecret(t, ctx, c, migrationTrustLegacyOMCertificate, map[string][]byte{
			corev1.TLSCertKey: migrationServerCertificate(t, issueManaged),
			"server.pem":      migrationServerCertificate(t, issueLegacy),
		})

		_, blocked, err := r.prepareManagedCertificates(ctx, om, newManagedCertificateTestHelper(t, r, om), zap.S())
		require.NoError(t, err)
		require.True(t, blocked, "an Opaque legacy Secret has to be checked through server.pem")
		condition := managedCertificateCondition(t, ctx, c, om)
		require.NotNil(t, condition)
		assert.Contains(t, condition.Message, migrationTrustLegacyOMCertificate)
	})

	t.Run("missing legacy certificate material blocks Ops Manager", func(t *testing.T) {
		ctx, om, c, r, _ := newOMTrustMigrationFixture(t, legacySecurity(), nil)
		ca, issue := managedTestCAWithDNSNames(t, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth})
		writeMigrationManagedLeafFromIssue(t, ctx, c, om.TLSCertificateSecretName(), ca, issue)
		writeMigrationCAConfigMap(t, ctx, c, migrationTrustLegacyOMCA, util.CaCertMMS, ca)

		_, blocked, err := r.prepareManagedCertificates(ctx, om, newManagedCertificateTestHelper(t, r, om), zap.S())
		require.NoError(t, err)
		require.True(t, blocked, "a detected migration without the legacy certificate cannot pass")
		condition := managedCertificateCondition(t, ctx, c, om)
		require.NotNil(t, condition)
		assert.Contains(t, condition.Message, migrationTrustLegacyOMCertificate)
	})

	t.Run("missing legacy CA material blocks Ops Manager", func(t *testing.T) {
		ctx, om, c, r, _ := newOMTrustMigrationFixture(t, legacySecurity(), nil)
		ca, issue := managedTestCAWithDNSNames(t, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth})
		writeMigrationManagedLeafFromIssue(t, ctx, c, om.TLSCertificateSecretName(), ca, issue)
		writeMigrationTLSCertificate(t, ctx, c, migrationTrustLegacyOMCertificate, migrationServerCertificate(t, issue))
		writeMigrationCAConfigMap(t, ctx, c, migrationTrustLegacyOMCA, "wrong-key", ca)

		_, blocked, err := r.prepareManagedCertificates(ctx, om, newManagedCertificateTestHelper(t, r, om), zap.S())
		require.NoError(t, err)
		require.True(t, blocked, "a detected migration without the legacy CA cannot pass")
		condition := managedCertificateCondition(t, ctx, c, om)
		require.NotNil(t, condition)
		assert.Contains(t, condition.Message, migrationTrustLegacyOMCA)
	})
}

// prepareOverlappingOMTrustFixture builds the passing case of two CAs that are each trusted by
// both bundles: the managed bundle trusts the legacy signer through additionalTrustedCAs, and the
// legacy bundle already trusts the managed signer.
func prepareOverlappingOMTrustFixture(t *testing.T) (context.Context, *omv1.MongoDBOpsManager, kubernetesClient.Client, *OpsManagerReconciler) {
	t.Helper()
	ctx := t.Context()
	managedCA, issueManaged := managedTestCAWithDNSNames(t, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth})
	legacyCA, issueLegacy := managedTestCAWithDNSNames(t, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth})
	legacySecurity := &omv1.MongoDBOpsManagerSecurity{TLS: omv1.MongoDBOpsManagerTLS{SecretRef: omv1.TLSSecretRef{Name: migrationTrustLegacyOMCertificate}, CA: migrationTrustLegacyOMCA}}
	om := newManagedCertificateTestOM()
	om.Spec.Backup.Enabled = false
	om.Spec.Backup.ManagedCertificate = nil
	om.Spec.AppDB.Security.ManagedCertificate = nil
	om.Spec.Security = managedOMTrustMigrationSecurity([]mdbv1.CARef{{Name: "legacy-signer-ca", Kind: "ConfigMap", Key: util.CaCertMMS}})
	lastSpec, err := json.Marshal(omv1.MongoDBOpsManagerSpec{Version: om.Spec.Version, Replicas: om.Spec.Replicas, Security: legacySecurity})
	require.NoError(t, err)
	om.Annotations = map[string]string{util.LastAchievedSpec: string(lastSpec)}
	c := newManagedCertificateKubeClient(t, om)
	r := newManagedCertificateTestReconciler(ctx, c)
	r.certManagerReadiness = certspkg.CertManagerReadiness{Ready: true}
	_, blocked, err := r.prepareManagedCertificates(ctx, om, newManagedCertificateTestHelper(t, r, om), zap.S())
	require.NoError(t, err)
	require.True(t, blocked)
	markAllManagedCertificatesReady(t, ctx, c)
	createSecretsForManagedCertificates(t, ctx, c)
	writeMigrationManagedLeafFromIssue(t, ctx, c, om.TLSCertificateSecretName(), managedCA, issueManaged)
	writeMigrationTLSCertificate(t, ctx, c, migrationTrustLegacyOMCertificate, migrationServerCertificate(t, issueLegacy))
	writeMigrationCAConfigMap(t, ctx, c, migrationTrustLegacyOMCA, util.CaCertMMS, append(append([]byte{}, managedCA...), legacyCA...))
	writeMigrationCAConfigMap(t, ctx, c, "legacy-signer-ca", util.CaCertMMS, legacyCA)

	_, blocked, err = r.prepareManagedCertificates(ctx, om, newManagedCertificateTestHelper(t, r, om), zap.S())
	require.NoError(t, err)
	require.False(t, blocked, "each bundle trusting the other signer has to pass")
	return ctx, om, c, r
}

// TestOpsManagerManagedCertificateMigrationTrustAppDB covers the internal single-cluster AppDB
// preflight and the component it reports on failure.
func TestOpsManagerManagedCertificateMigrationTrustAppDB(t *testing.T) {
	managedBundle := "managed-om-db-managed-server-ca-bundle"
	lastAppDBSecurity := func(om *omv1.MongoDBOpsManager) *mdbv1.Security {
		return &mdbv1.Security{
			Authentication:            om.Spec.AppDB.GetSecurity().Authentication,
			CertificatesSecretsPrefix: "appdb",
			TLSConfig:                 &mdbv1.TLSConfig{Enabled: true, CA: migrationTrustLegacyAppDBCA},
		}
	}

	t.Run("the same CA passes", func(t *testing.T) {
		ctx, om, c, r, _ := newAppDBTrustMigrationFixture(t, lastAppDBSecurity)
		ca, issue := managedTestCAWithDNSNames(t, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth})
		writeMigrationManagedLeafFromIssue(t, ctx, c, om.Spec.AppDB.GetSecurity().MemberCertificateSecretName(om.Spec.AppDB.Name()), ca, issue)
		legacyLeaf := migrationServerCertificate(t, issue)
		writeMigrationSecret(t, ctx, c, migrationTrustLegacyAppDBCert, map[string][]byte{corev1.TLSCertKey: legacyLeaf})
		writeMigrationLegacyPEM(t, ctx, c, migrationTrustLegacyAppDBCert, legacyLeaf)
		writeMigrationCAConfigMap(t, ctx, c, migrationTrustLegacyAppDBCA, "ca-pem", ca)

		_, blocked, err := r.prepareManagedCertificates(ctx, om, newManagedCertificateTestHelper(t, r, om), zap.S())
		require.NoError(t, err)
		assert.False(t, blocked)
	})

	t.Run("a managed bundle missing the legacy signer blocks AppDB", func(t *testing.T) {
		ctx, om, c, r, baseline := newAppDBTrustMigrationFixture(t, lastAppDBSecurity)
		managedCA, issueManaged := managedTestCAWithDNSNames(t, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth})
		legacyCA, issueLegacy := managedTestCAWithDNSNames(t, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth})
		writeMigrationManagedLeafFromIssue(t, ctx, c, om.Spec.AppDB.GetSecurity().MemberCertificateSecretName(om.Spec.AppDB.Name()), managedCA, issueManaged)
		legacyLeaf := migrationServerCertificate(t, issueLegacy)
		writeMigrationSecret(t, ctx, c, migrationTrustLegacyAppDBCert, map[string][]byte{corev1.TLSCertKey: legacyLeaf})
		writeMigrationLegacyPEM(t, ctx, c, migrationTrustLegacyAppDBCert, legacyLeaf)
		writeMigrationCAConfigMap(t, ctx, c, migrationTrustLegacyAppDBCA, "ca-pem", append(append([]byte{}, managedCA...), legacyCA...))

		_, blocked, err := r.prepareManagedCertificates(ctx, om, newManagedCertificateTestHelper(t, r, om), zap.S())
		require.NoError(t, err)
		require.True(t, blocked)
		persisted := getPersistedManagedCertificateOM(t, ctx, c, om)
		assert.Equal(t, status.PhaseFailed, persisted.Status.AppDbStatus.Phase)
		assert.Equal(t, baseline, persisted.Annotations[util.LastAchievedSpec])
		condition := managedCertificateCondition(t, ctx, c, om)
		require.NotNil(t, condition)
		assert.Contains(t, condition.Message, "AppDB")
		assert.Contains(t, condition.Message, managedBundle)
	})

	t.Run("a different CA passes when additionalTrustedCAs keeps the legacy signer", func(t *testing.T) {
		ctx, om, c, r, baseline := newAppDBTrustMigrationFixture(t, lastAppDBSecurity)
		managedCA, issueManaged := managedTestCAWithDNSNames(t, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth})
		legacyCA, issueLegacy := managedTestCAWithDNSNames(t, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth})
		om.Spec.AppDB.Security.ManagedCertificate.Server.AdditionalTrustedCAs = []mdbv1.CARef{{Name: "appdb-legacy-signer-ca", Kind: "ConfigMap", Key: "ca-pem"}}
		writeMigrationManagedLeafFromIssue(t, ctx, c, om.Spec.AppDB.GetSecurity().MemberCertificateSecretName(om.Spec.AppDB.Name()), managedCA, issueManaged)
		legacyLeaf := migrationServerCertificate(t, issueLegacy)
		writeMigrationSecret(t, ctx, c, migrationTrustLegacyAppDBCert, map[string][]byte{corev1.TLSCertKey: legacyLeaf})
		writeMigrationLegacyPEM(t, ctx, c, migrationTrustLegacyAppDBCert, legacyLeaf)
		// The legacy ConfigMap trusts only the old signer. additionalTrustedCAs puts that signer
		// in the managed bundle; the legacy CA does not have to trust the new issuer.
		writeMigrationCAConfigMap(t, ctx, c, migrationTrustLegacyAppDBCA, "ca-pem", legacyCA)
		writeMigrationCAConfigMap(t, ctx, c, "appdb-legacy-signer-ca", "ca-pem", legacyCA)

		_, blocked, err := r.prepareManagedCertificates(ctx, om, newManagedCertificateTestHelper(t, r, om), zap.S())
		require.NoError(t, err)
		assert.False(t, blocked, "a different CA passes when the managed bundle keeps the legacy signer")
		assert.Equal(t, baseline, getPersistedManagedCertificateOM(t, ctx, c, om).Annotations[util.LastAchievedSpec])
	})

	t.Run("the legacy -pem entry decides the AppDB legacy signer", func(t *testing.T) {
		ctx, om, c, r, _ := newAppDBTrustMigrationFixture(t, lastAppDBSecurity)
		managedCA, issueManaged := managedTestCAWithDNSNames(t, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth})
		legacyCA, issueLegacy := managedTestCAWithDNSNames(t, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth})
		writeMigrationManagedLeafFromIssue(t, ctx, c, om.Spec.AppDB.GetSecurity().MemberCertificateSecretName(om.Spec.AppDB.Name()), managedCA, issueManaged)
		// The original TLS Secret would pass, but the pod reads the derived -pem file.
		writeMigrationSecret(t, ctx, c, migrationTrustLegacyAppDBCert, map[string][]byte{corev1.TLSCertKey: migrationServerCertificate(t, issueManaged)})
		writeMigrationLegacyPEM(t, ctx, c, migrationTrustLegacyAppDBCert, migrationServerCertificate(t, issueLegacy))
		writeMigrationCAConfigMap(t, ctx, c, migrationTrustLegacyAppDBCA, "ca-pem", append(append([]byte{}, managedCA...), legacyCA...))

		_, blocked, err := r.prepareManagedCertificates(ctx, om, newManagedCertificateTestHelper(t, r, om), zap.S())
		require.NoError(t, err)
		require.True(t, blocked, "the derived legacy -pem entry has to decide the AppDB certificate")
		condition := managedCertificateCondition(t, ctx, c, om)
		require.NotNil(t, condition)
		assert.Contains(t, condition.Message, migrationTrustLegacyAppDBCert+certspkg.OperatorGeneratedCertSuffix)
	})
}

func TestAppDBManagedCertificatePreflightUsesLatestHash(t *testing.T) {
	ctx := t.Context()
	managedCA, issueManaged := managedTestCAWithDNSNames(t, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth})
	_, issueLegacy := managedTestCAWithDNSNames(t, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth})
	trustedLeaf := migrationServerCertificate(t, issueManaged)
	newerUntrusted := migrationServerCertificate(t, issueLegacy)

	setup := func(t *testing.T, publishedHash string) (kubernetesClient.Client, *omv1.MongoDBOpsManager, *omv1.MongoDBOpsManagerSpec) {
		t.Helper()
		om, lastSecurity, currentSecurity := newAppDBMigrationSeedTestOM(t)
		lastSpec := &omv1.MongoDBOpsManagerSpec{AppDB: &omv1.AppDBSpec{
			OpsManagerName: om.Name,
			Namespace:      om.Namespace,
			Security:       lastSecurity,
		}}
		legacyBase := lastSecurity.MemberCertificateSecretName(om.Spec.AppDB.Name())
		c := newManagedCertificateKubeClient(t, om)
		writeMigrationSecret(t, ctx, c, legacyBase+certspkg.OperatorGeneratedCertSuffix, map[string][]byte{
			util.LatestHashSecretKey: []byte("newer"),
			"newer":                  newerUntrusted,
			"published":              trustedLeaf,
		})
		writeAppDBPublishedCertificateFile(t, ctx, c, om, publishedHash)
		writeMigrationTLSCertificate(t, ctx, c, currentSecurity.MemberCertificateSecretName(om.Spec.AppDB.Name()), trustedLeaf)
		writeMigrationCAConfigMap(t, ctx, c, lastSecurity.TLSConfig.CA, tlspkg.CAConfigMapKey, append(append([]byte{}, managedCA...), newerUntrusted...))
		require.NoError(t, c.Create(ctx, &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: om.Spec.AppDB.GetCAConfigMapName(), Namespace: om.Namespace},
			Data:       map[string]string{util.LatestHashSecretKey: "active", "active": string(managedCA)},
		}))
		return c, om, lastSpec
	}

	t.Run("an untrusted latest-hash is rejected even when the published file is trusted", func(t *testing.T) {
		c, om, lastSpec := setup(t, "published")
		status := appDBMigrationTrustStatus(ctx, c, om, lastSpec)
		require.False(t, status.IsOK())
		assert.Contains(t, status.Message(), "not trusted")
	})

	t.Run("a missing published file does not change the latest-hash trust check", func(t *testing.T) {
		c, om, lastSpec := setup(t, "missing")
		status := appDBMigrationTrustStatus(ctx, c, om, lastSpec)
		require.False(t, status.IsOK())
		assert.Contains(t, status.Message(), "not trusted")
	})
}

func newAppDBTrustMigrationFixture(t *testing.T, lastAppDBSecurity func(*omv1.MongoDBOpsManager) *mdbv1.Security) (context.Context, *omv1.MongoDBOpsManager, kubernetesClient.Client, *OpsManagerReconciler, string) {
	t.Helper()
	ctx := t.Context()
	om := newAppDBManagedCertificateTestOM()
	om.Spec.AppDB.Security.ManagedCertificate = &mdbv1.ManagedCertificate{
		Server: &mdbv1.CertificateConfig{IssuerRef: &mdbv1.IssuerRef{Name: "appdb-managed-issuer", Kind: "Issuer"}},
	}
	lastSpec, err := json.Marshal(omv1.MongoDBOpsManagerSpec{
		Version:  om.Spec.Version,
		Replicas: om.Spec.Replicas,
		AppDB: &omv1.AppDBSpec{
			Version:  om.Spec.AppDB.Version,
			Members:  om.Spec.AppDB.Members,
			Security: lastAppDBSecurity(om),
		},
	})
	require.NoError(t, err)
	om.Annotations = map[string]string{util.LastAchievedSpec: string(lastSpec)}
	c := newManagedCertificateKubeClient(t, om)
	r := newManagedCertificateTestReconciler(ctx, c)
	r.certManagerReadiness = certspkg.CertManagerReadiness{Ready: true}
	_, blocked, err := r.prepareManagedCertificates(ctx, om, newManagedCertificateTestHelper(t, r, om), zap.S())
	require.NoError(t, err)
	require.True(t, blocked)
	markAllManagedCertificatesReady(t, ctx, c)
	createSecretsForManagedCertificates(t, ctx, c)
	return ctx, om, c, r, om.Annotations[util.LastAchievedSpec]
}

func TestAppDBCAChangeNeedsOpsManagerRestart(t *testing.T) {
	lastSecurity := func(om *omv1.MongoDBOpsManager) *mdbv1.Security {
		return &mdbv1.Security{
			Authentication:            om.Spec.AppDB.GetSecurity().Authentication,
			CertificatesSecretsPrefix: "appdb",
			TLSConfig:                 &mdbv1.TLSConfig{Enabled: true, CA: migrationTrustLegacyAppDBCA},
		}
	}
	issuedName := func(om *omv1.MongoDBOpsManager) string {
		return om.Spec.AppDB.GetSecurity().MemberCertificateSecretName(om.Spec.AppDB.Name())
	}
	readyOM := func(t *testing.T, ctx context.Context, c kubernetesClient.Client, om *omv1.MongoDBOpsManager, caConfigMap string, ready bool) {
		t.Helper()
		phase := corev1.PodRunning
		conditions := []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
		if !ready {
			conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionFalse}}
		}
		require.NoError(t, c.Create(ctx, &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: om.Name + "-0", Namespace: om.Namespace, Labels: map[string]string{"app": om.SvcName()}},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "mongodb-ops-manager", Image: "om"}}, Volumes: []corev1.Volume{{
				Name: "appdb-ca", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: caConfigMap}}},
			}}},
			Status: corev1.PodStatus{Phase: phase, Conditions: conditions},
		}))
	}

	t.Run("the same CA does not restart Ops Manager", func(t *testing.T) {
		ctx, om, c, _, _ := newAppDBTrustMigrationFixture(t, lastSecurity)
		ca, issue := managedTestCAWithDNSNames(t, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth})
		writeMigrationManagedLeafFromIssue(t, ctx, c, issuedName(om), ca, issue)
		writeMigrationCAConfigMap(t, ctx, c, migrationTrustLegacyAppDBCA, "ca-pem", ca)
		readyOM(t, ctx, c, om, migrationTrustLegacyAppDBCA, true)

		needs, status := appDBCAChangeNeedsOpsManagerRestart(ctx, c, om)
		require.True(t, status.IsOK(), status.Message())
		assert.False(t, needs)
	})

	t.Run("a different CA restarts Ops Manager that still mounts the legacy bundle", func(t *testing.T) {
		ctx, om, c, _, _ := newAppDBTrustMigrationFixture(t, lastSecurity)
		managedCA, issueManaged := managedTestCAWithDNSNames(t, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth})
		legacyCA, _ := managedTestCAWithDNSNames(t, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth})
		writeMigrationManagedLeafFromIssue(t, ctx, c, issuedName(om), managedCA, issueManaged)
		writeMigrationCAConfigMap(t, ctx, c, migrationTrustLegacyAppDBCA, "ca-pem", legacyCA)
		readyOM(t, ctx, c, om, migrationTrustLegacyAppDBCA, true)

		needs, status := appDBCAChangeNeedsOpsManagerRestart(ctx, c, om)
		require.True(t, status.IsOK(), status.Message())
		assert.True(t, needs)
	})

	t.Run("a ready Ops Manager mounted on the managed bundle does not restart again", func(t *testing.T) {
		ctx, om, c, _, _ := newAppDBTrustMigrationFixture(t, lastSecurity)
		managedCA, issueManaged := managedTestCAWithDNSNames(t, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth})
		legacyCA, _ := managedTestCAWithDNSNames(t, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth})
		writeMigrationManagedLeafFromIssue(t, ctx, c, issuedName(om), managedCA, issueManaged)
		writeMigrationCAConfigMap(t, ctx, c, migrationTrustLegacyAppDBCA, "ca-pem", legacyCA)
		readyOM(t, ctx, c, om, om.Spec.AppDB.GetCAConfigMapName(), true)

		needs, status := appDBCAChangeNeedsOpsManagerRestart(ctx, c, om)
		require.True(t, status.IsOK(), status.Message())
		assert.False(t, needs)
	})

	t.Run("an unready Ops Manager mounted on the managed bundle still waits", func(t *testing.T) {
		ctx, om, c, _, _ := newAppDBTrustMigrationFixture(t, lastSecurity)
		managedCA, issueManaged := managedTestCAWithDNSNames(t, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth})
		legacyCA, _ := managedTestCAWithDNSNames(t, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth})
		writeMigrationManagedLeafFromIssue(t, ctx, c, issuedName(om), managedCA, issueManaged)
		writeMigrationCAConfigMap(t, ctx, c, migrationTrustLegacyAppDBCA, "ca-pem", legacyCA)
		readyOM(t, ctx, c, om, om.Spec.AppDB.GetCAConfigMapName(), false)

		needs, status := appDBCAChangeNeedsOpsManagerRestart(ctx, c, om)
		require.True(t, status.IsOK(), status.Message())
		assert.True(t, needs)
	})

	t.Run("a missing issued leaf fails instead of restarting", func(t *testing.T) {
		ctx, om, c, _, _ := newAppDBTrustMigrationFixture(t, lastSecurity)
		legacyCA, _ := managedTestCAWithDNSNames(t, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth})
		writeMigrationCAConfigMap(t, ctx, c, migrationTrustLegacyAppDBCA, "ca-pem", legacyCA)
		require.NoError(t, c.Delete(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: issuedName(om), Namespace: om.Namespace}}))

		needs, status := appDBCAChangeNeedsOpsManagerRestart(ctx, c, om)
		assert.False(t, needs)
		assert.False(t, status.IsOK())
	})
}

// TestOpsManagerManagedCertificateTrustNonMigrationCases verifies that fresh managed resources
// and unchanged legacy or TLS-off deployments never enter the trust preflight.
func TestOpsManagerManagedCertificateTrustNonMigrationCases(t *testing.T) {
	t.Run("fresh managed resource with no successful spec", func(t *testing.T) {
		ctx, om, c, r, baseline := newOMTrustMigrationFixture(t, nil, nil)
		ca, issue := managedTestCAWithDNSNames(t, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth})
		writeMigrationManagedLeafFromIssue(t, ctx, c, om.TLSCertificateSecretName(), ca, issue)

		_, blocked, err := r.prepareManagedCertificates(ctx, om, newManagedCertificateTestHelper(t, r, om), zap.S())
		require.NoError(t, err)
		assert.False(t, blocked)
		assert.Empty(t, baseline)
		assert.NotContains(t, getPersistedManagedCertificateOM(t, ctx, c, om).Annotations, util.LastAchievedSpec)
	})

	t.Run("already managed in the last successful spec", func(t *testing.T) {
		managedSecurity := managedOMTrustMigrationSecurity(nil)
		ctx, om, c, r, baseline := newOMTrustMigrationFixture(t, managedSecurity, managedSecurity)
		ca, issue := managedTestCAWithDNSNames(t, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth})
		writeMigrationManagedLeafFromIssue(t, ctx, c, om.TLSCertificateSecretName(), ca, issue)

		_, blocked, err := r.prepareManagedCertificates(ctx, om, newManagedCertificateTestHelper(t, r, om), zap.S())
		require.NoError(t, err)
		assert.False(t, blocked)
		assert.Equal(t, baseline, getPersistedManagedCertificateOM(t, ctx, c, om).Annotations[util.LastAchievedSpec])
	})

	t.Run("TLS was off in the last successful spec", func(t *testing.T) {
		ctx, om, c, r, baseline := newOMTrustMigrationFixture(t, &omv1.MongoDBOpsManagerSecurity{}, nil)
		ca, issue := managedTestCAWithDNSNames(t, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth})
		writeMigrationManagedLeafFromIssue(t, ctx, c, om.TLSCertificateSecretName(), ca, issue)

		_, blocked, err := r.prepareManagedCertificates(ctx, om, newManagedCertificateTestHelper(t, r, om), zap.S())
		require.NoError(t, err)
		assert.False(t, blocked)
		assert.Equal(t, baseline, getPersistedManagedCertificateOM(t, ctx, c, om).Annotations[util.LastAchievedSpec])
	})

	t.Run("unchanged legacy deployment", func(t *testing.T) {
		ctx := t.Context()
		om := newManagedCertificateTestOM()
		om.Spec.Backup.Enabled = false
		om.Spec.Backup.ManagedCertificate = nil
		om.Spec.AppDB.Security.ManagedCertificate = nil
		om.Spec.Security = &omv1.MongoDBOpsManagerSecurity{TLS: omv1.MongoDBOpsManagerTLS{
			SecretRef: omv1.TLSSecretRef{Name: migrationTrustLegacyOMCertificate},
			CA:        migrationTrustLegacyOMCA,
		}}
		lastSpec, err := json.Marshal(omv1.MongoDBOpsManagerSpec{Version: om.Spec.Version, Replicas: om.Spec.Replicas, Security: om.Spec.Security})
		require.NoError(t, err)
		om.Annotations = map[string]string{util.LastAchievedSpec: string(lastSpec)}
		c := newManagedCertificateKubeClient(t, om)
		r := newManagedCertificateTestReconciler(ctx, c)
		r.certManagerReadiness = certspkg.CertManagerReadiness{Ready: true}
		_, blocked, err := r.prepareManagedCertificates(ctx, om, newManagedCertificateTestHelper(t, r, om), zap.S())
		require.NoError(t, err)
		assert.False(t, blocked)
		assert.Empty(t, listManagedCertificateObjects(t, ctx, c))
	})
}

func TestOpsManagerManagedCertificateTrustCheckpointDecoding(t *testing.T) {
	t.Run("a pending result does not decode the checkpoint", func(t *testing.T) {
		ctx := t.Context()
		om := newManagedCertificateTestOM()
		om.Spec.Backup.Enabled = false
		om.Spec.Backup.ManagedCertificate = nil
		om.Spec.AppDB.Security.ManagedCertificate = nil
		om.Annotations = map[string]string{util.LastAchievedSpec: "{"}
		c := newManagedCertificateKubeClient(t, om)
		r := newManagedCertificateTestReconciler(ctx, c)
		r.certManagerReadiness = certspkg.CertManagerReadiness{Ready: true}

		_, blocked, err := r.prepareManagedCertificates(ctx, om, newManagedCertificateTestHelper(t, r, om), zap.S())
		require.NoError(t, err)
		require.True(t, blocked)
		condition := managedCertificateCondition(t, ctx, c, om)
		require.NotNil(t, condition)
		assert.Equal(t, certspkg.ReasonCertificatesIssuing, condition.Reason, "issuance must stay pending before the checkpoint is read")
	})

	t.Run("a malformed checkpoint fails the prepared component", func(t *testing.T) {
		ctx, om, c, r, _ := newOMTrustMigrationFixture(t, nil, nil)
		ca, issue := managedTestCAWithDNSNames(t, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth})
		writeMigrationManagedLeafFromIssue(t, ctx, c, om.TLSCertificateSecretName(), ca, issue)
		om.Annotations = map[string]string{util.LastAchievedSpec: "{"}

		_, blocked, err := r.prepareManagedCertificates(ctx, om, newManagedCertificateTestHelper(t, r, om), zap.S())
		require.NoError(t, err)
		require.True(t, blocked)
		persisted := getPersistedManagedCertificateOM(t, ctx, c, om)
		assert.Equal(t, status.PhaseFailed, persisted.Status.OpsManagerStatus.Phase)
		condition := managedCertificateCondition(t, ctx, c, om)
		require.NotNil(t, condition)
		assert.Contains(t, condition.Message, "OpsManager")
		assert.Contains(t, condition.Message, util.LastAchievedSpec)
	})
}

func TestManagedCertificateMigrationPreflightEligibility(t *testing.T) {
	okResult := func(part status.Part) componentCertificateResult {
		return componentCertificateResult{part: part, status: workflow.OK(), managed: true}
	}

	t.Run("picks a prepared managed component", func(t *testing.T) {
		om := newManagedCertificateTestOM()
		om.Spec.AppDB.Security.ManagedCertificate = nil
		parts := managedCertificateMigrationPreflightParts(om, []componentCertificateResult{okResult(status.OpsManager)})
		assert.Equal(t, []status.Part{status.OpsManager}, parts)
	})

	t.Run("ignores pending and unmanaged results", func(t *testing.T) {
		om := newManagedCertificateTestOM()
		om.Spec.AppDB.Security.ManagedCertificate = nil
		results := []componentCertificateResult{
			{part: status.OpsManager, status: workflow.Pending("issuing"), managed: true},
			{part: status.AppDb, status: workflow.OK()},
		}
		assert.Empty(t, managedCertificateMigrationPreflightParts(om, results))
	})

	t.Run("includes a multi-cluster AppDB", func(t *testing.T) {
		om := newAppDBManagedCertificateTestOM()
		om.Spec.AppDB.Topology = mdbv1.ClusterTopologyMultiCluster
		parts := managedCertificateMigrationPreflightParts(om, []componentCertificateResult{okResult(status.AppDb)})
		assert.Equal(t, []status.Part{status.AppDb}, parts)
	})

	t.Run("skips an external AppDB", func(t *testing.T) {
		om := newAppDBManagedCertificateTestOM()
		withExternalAppDBRef(om, &omv1.ExternalAppDBRef{Name: "external", Kind: omv1.ExternalAppDBRefKindMongoDB})
		parts := managedCertificateMigrationPreflightParts(om, []componentCertificateResult{okResult(status.AppDb)})
		assert.Empty(t, parts)
	})
}

func TestGetCAs_SecretAndConfigMapRefs(t *testing.T) {
	ctx := context.Background()
	caSecret := secret.Builder().SetName("s3-ca-secret").SetNamespace(mock.TestNamespace).SetField("ca.crt", "secret-ca").Build()
	caConfigMap := configmap.Builder().SetName("s3-ca-configmap").SetNamespace(mock.TestNamespace).SetDataField("ca-pem", "configmap-ca").Build()
	kubeClient := kubernetesClient.NewClient(mock.NewEmptyFakeClientBuilder().WithObjects(&caSecret, &caConfigMap).Build())

	s3Configs := []omv1.S3Config{{
		Name: "s3-store",
		CustomCertificateSecretRefs: []corev1.SecretKeySelector{{
			LocalObjectReference: corev1.LocalObjectReference{Name: "s3-ca-secret"},
			Key:                  "ca.crt",
		}},
		CustomCertificateConfigMapRefs: []corev1.ConfigMapKeySelector{{
			LocalObjectReference: corev1.LocalObjectReference{Name: "s3-ca-configmap"},
			Key:                  "ca-pem",
		}},
	}}

	certificates, err := getCAs(ctx, s3Configs, mock.TestNamespace, kubeClient)
	require.NoError(t, err)
	assert.Equal(t, []backup.S3CustomCertificate{
		{Filename: "s3-ca-secret/ca.crt", CertString: "secret-ca"},
		{Filename: "configmap/s3-ca-configmap/ca-pem", CertString: "configmap-ca"},
	}, certificates)
}

func TestGetCAs_MissingConfigMapKeyFails(t *testing.T) {
	ctx := context.Background()
	caConfigMap := configmap.Builder().SetName("s3-ca-configmap").SetNamespace(mock.TestNamespace).SetDataField("ca-pem", "configmap-ca").Build()
	kubeClient := kubernetesClient.NewClient(mock.NewEmptyFakeClientBuilder().WithObjects(&caConfigMap).Build())

	s3Configs := []omv1.S3Config{{
		Name: "s3-store",
		CustomCertificateConfigMapRefs: []corev1.ConfigMapKeySelector{{
			LocalObjectReference: corev1.LocalObjectReference{Name: "s3-ca-configmap"},
			Key:                  "missing",
		}},
	}}

	_, err := getCAs(ctx, s3Configs, mock.TestNamespace, kubeClient)
	require.Error(t, err)
	assert.Contains(t, err.Error(), `key "missing" not present in ConfigMap`)
}

func TestOpsManagerReconciler_WatchesS3StoreCASecretsAndConfigMaps(t *testing.T) {
	ctx := context.Background()
	testOm := DefaultOpsManagerBuilder().Build()
	testOm.Spec.Backup.Enabled = true
	testOm.Spec.Backup.S3Configs = []omv1.S3Config{{
		Name: "s3-store",
		CustomCertificateSecretRefs: []corev1.SecretKeySelector{{
			LocalObjectReference: corev1.LocalObjectReference{Name: "s3-store-ca-secret"},
			Key:                  "ca.crt",
		}},
		CustomCertificateConfigMapRefs: []corev1.ConfigMapKeySelector{{
			LocalObjectReference: corev1.LocalObjectReference{Name: "s3-store-ca"},
			Key:                  "ca-pem",
		}},
	}}
	testOm.Spec.Backup.S3OplogStoreConfigs = []omv1.S3Config{{
		Name: "s3-oplog",
		CustomCertificateSecretRefs: []corev1.SecretKeySelector{{
			LocalObjectReference: corev1.LocalObjectReference{Name: "s3-oplog-ca-secret"},
			Key:                  "ca.crt",
		}},
		CustomCertificateConfigMapRefs: []corev1.ConfigMapKeySelector{{
			LocalObjectReference: corev1.LocalObjectReference{Name: "s3-oplog-ca"},
			Key:                  "ca-pem",
		}},
	}}

	omConnectionFactory := om.NewDefaultCachedOMConnectionFactory()
	reconciler, _, _ := defaultTestOmReconciler(ctx, t, nil, "", "", testOm, nil, omConnectionFactory, architectures.NonStatic)
	reconciler.watchMongoDBResourcesReferencedByBackup(ctx, testOm, zap.S())

	expected := []watch.Object{
		{ResourceType: watch.Secret, Resource: types.NamespacedName{Name: "s3-store-ca-secret", Namespace: testOm.Namespace}},
		{ResourceType: watch.Secret, Resource: types.NamespacedName{Name: "s3-oplog-ca-secret", Namespace: testOm.Namespace}},
		{ResourceType: watch.ConfigMap, Resource: types.NamespacedName{Name: "s3-store-ca", Namespace: testOm.Namespace}},
		{ResourceType: watch.ConfigMap, Resource: types.NamespacedName{Name: "s3-oplog-ca", Namespace: testOm.Namespace}},
	}
	for _, key := range expected {
		assert.Contains(t, reconciler.resourceWatcher.GetWatchedResources(), key)
		assert.Contains(t, reconciler.resourceWatcher.GetWatchedResources()[key], mock.ObjectKeyFromApiObject(testOm))
	}
}

func TestOpsManagerBackupS3StoreCustomCertificatesFromSecretAndConfigMap(t *testing.T) {
	ctx := context.Background()

	testOm := DefaultOpsManagerBuilder().
		SetVersion("8.0.19").
		AddOplogStoreConfig("oplog-store-2", "my-user", types.NamespacedName{Name: "config-0-mdb", Namespace: mock.TestNamespace}).
		AddS3SnapshotStore(omv1.S3Config{
			Name:        "s3-config",
			S3SecretRef: &omv1.SecretRef{Name: "s3-secret"},
			CustomCertificateSecretRefs: []corev1.SecretKeySelector{{
				LocalObjectReference: corev1.LocalObjectReference{Name: "s3-ca-secret"},
				Key:                  "ca.crt",
			}},
			CustomCertificateConfigMapRefs: []corev1.ConfigMapKeySelector{{
				LocalObjectReference: corev1.LocalObjectReference{Name: "s3-ca-configmap"},
				Key:                  "ca-pem",
			}},
		}).
		Build()

	omConnectionFactory := om.NewDefaultCachedOMConnectionFactory()
	reconciler, client, _ := defaultTestOmReconciler(ctx, t, nil, "", "", testOm, nil, omConnectionFactory, architectures.NonStatic)
	configureBackupResources(ctx, client, testOm)

	caSecret := secret.Builder().SetName("s3-ca-secret").SetNamespace(mock.TestNamespace).SetField("ca.crt", "secret-ca").Build()
	caConfigMap := configmap.Builder().SetName("s3-ca-configmap").SetNamespace(mock.TestNamespace).SetDataField("ca-pem", "configmap-ca").Build()
	require.NoError(t, client.Create(ctx, &caSecret))
	require.NoError(t, client.Create(ctx, &caConfigMap))

	mockedAdmin := api.NewMockedAdminProvider("testUrl", "publicApiKey", "privateApiKey", true)
	defer mockedAdmin.(*api.MockedOmAdmin).Reset()

	reconcilerHelper, err := NewOpsManagerReconcilerHelper(ctx, reconciler, testOm, nil, zap.S())
	require.NoError(t, err)

	// when
	reconciler.prepareBackupInOpsManager(ctx, reconcilerHelper, testOm, mockedAdmin, &AppDBConfig{}, zap.S())
	s3Configs, _ := mockedAdmin.ReadS3Configs(ctx)
	// then
	require.Len(t, s3Configs, 1)
	assert.Equal(t, []backup.S3CustomCertificate{
		{Filename: "s3-ca-secret/ca.crt", CertString: "secret-ca"},
		{Filename: "configmap/s3-ca-configmap/ca-pem", CertString: "configmap-ca"},
	}, s3Configs[0].CustomCertificates)
}
