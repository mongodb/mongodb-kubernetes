package operator

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1"
	mdbv1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/mdb"
	searchv1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/search"
	"github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/status"
	"github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/status/pvc"
	userv1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/user"
	"github.com/mongodb/mongodb-kubernetes/controllers/om"
	"github.com/mongodb/mongodb-kubernetes/controllers/om/backup"
	"github.com/mongodb/mongodb-kubernetes/controllers/om/process"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/certs"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/connectionstringsecret"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/construct"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/construct/scalers/interfaces"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/controlledfeature"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/mock"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/secrets"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/watch"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/workflow"
	"github.com/mongodb/mongodb-kubernetes/pkg/automationconfig"
	"github.com/mongodb/mongodb-kubernetes/pkg/dns"
	"github.com/mongodb/mongodb-kubernetes/pkg/images"
	"github.com/mongodb/mongodb-kubernetes/pkg/kube"
	kubernetesClient "github.com/mongodb/mongodb-kubernetes/pkg/kube/client"
	"github.com/mongodb/mongodb-kubernetes/pkg/kube/secret"
	"github.com/mongodb/mongodb-kubernetes/pkg/multicluster"
	"github.com/mongodb/mongodb-kubernetes/pkg/statefulset"
	"github.com/mongodb/mongodb-kubernetes/pkg/test"
	"github.com/mongodb/mongodb-kubernetes/pkg/util"
	"github.com/mongodb/mongodb-kubernetes/pkg/util/architectures"
	"github.com/mongodb/mongodb-kubernetes/pkg/util/env"
)

const (
	testBackupEnableDelay   = time.Duration(util.DefaultBackupStartDelaySeconds) * time.Second
	testNoBackupEnableDelay = -1 * time.Second
)

func TestChangingFCVShardedCluster(t *testing.T) {
	ctx := context.Background()
	sc := test.DefaultClusterBuilder().Build()
	reconciler, _, cl, _, err := defaultShardedClusterReconciler(ctx, nil, "", "", sc, nil, testBackupEnableDelay, architectures.NonStatic)
	require.NoError(t, err)

	// Helper function to update and verify FCV
	verifyFCV := func(version, expectedFCV string, fcvOverride *string, t *testing.T) {
		if fcvOverride != nil {
			sc.Spec.FeatureCompatibilityVersion = fcvOverride
		}

		sc.Spec.Version = version
		_ = cl.Update(ctx, sc)
		checkReconcileSuccessful(ctx, t, reconciler, sc, cl)
		assert.Equal(t, expectedFCV, sc.Status.FeatureCompatibilityVersion)
	}

	testFCVsCases(t, verifyFCV)
}

func TestReconcileCreateShardedCluster(t *testing.T) {
	ctx := context.Background()
	sc := test.DefaultClusterBuilder().Build()

	reconciler, _, kubeClient, omConnectionFactory, err := defaultShardedClusterReconciler(ctx, nil, "", "", sc, nil, testBackupEnableDelay, architectures.NonStatic)
	c := kubeClient
	require.NoError(t, err)

	checkReconcileSuccessful(ctx, t, reconciler, sc, c)
	assert.Len(t, mock.GetMapForObject(c, &corev1.Secret{}), 4)
	assert.Len(t, mock.GetMapForObject(c, &corev1.Service{}), 3)
	assert.Len(t, mock.GetMapForObject(c, &appsv1.StatefulSet{}), 4)
	assert.Equal(t, getStsReplicas(ctx, c, kube.ObjectKey(sc.Namespace, sc.ConfigRsName()), t), int32(sc.Spec.ConfigServerCount))
	assert.Equal(t, getStsReplicas(ctx, c, kube.ObjectKey(sc.Namespace, sc.MongosRsName()), t), int32(sc.Spec.MongosCount))
	assert.Equal(t, getStsReplicas(ctx, c, kube.ObjectKey(sc.Namespace, sc.ShardName(0)), t), int32(sc.Spec.MongodsPerShardCount))
	assert.Equal(t, getStsReplicas(ctx, c, kube.ObjectKey(sc.Namespace, sc.ShardName(1)), t), int32(sc.Spec.MongodsPerShardCount))

	mockedConn := omConnectionFactory.GetConnection().(*om.MockedOmConnection)
	expectedDeployment := createDeploymentFromShardedCluster(t, sc)
	if !mockedConn.CheckDeployment(t, expectedDeployment, "auth", "tls") {
		// this is to diagnose problems using visual diff as the automation config is large
		// it is very difficult to spot what's wrong using assert's Equal dump
		// NOTE: this sometimes get mangled in IntelliJ's console. If it's not showing correctly, put a time.Sleep here.
		fmt.Printf("deployment diff:\n%s", visualJsonDiffOfAnyObjects(t, expectedDeployment, mockedConn.GetDeployment()))
	}
	mockedConn.CheckNumberOfUpdateRequests(t, 2)
	// we don't remove hosts from monitoring if there is no scale down
	mockedConn.CheckOperationsDidntHappen(t, reflect.ValueOf(mockedConn.GetHosts), reflect.ValueOf(mockedConn.RemoveHost))
}

// The credential hash is computed per tier before its options are built, so rotating the key must
// reach the config server, mongos and shard pod templates through the WithAgentCredentialHash option.
func TestShardedClusterAgentCredentialHashTracksKeySecret(t *testing.T) {
	ctx := context.Background()
	sc := test.DefaultClusterBuilder().Build()
	reconciler, _, kubeClient, _, err := defaultShardedClusterReconciler(ctx, nil, "", "", sc, nil, testBackupEnableDelay, architectures.NonStatic)
	require.NoError(t, err)
	statefulSets := []string{sc.ConfigRsName(), sc.MongosRsName(), sc.ShardName(0)}

	appliedHashes := func() map[string]string {
		hashes := map[string]string{}
		for _, name := range statefulSets {
			sts := &appsv1.StatefulSet{}
			require.NoError(t, kubeClient.Get(ctx, kube.ObjectKey(sc.Namespace, name), sts))
			hash := sts.Spec.Template.Annotations[util.AgentSettingsHash]
			require.NotEmpty(t, hash, name)
			hashes[name] = hash
		}
		return hashes
	}

	checkReconcileSuccessful(ctx, t, reconciler, sc, kubeClient)
	before := appliedHashes()

	keySecret := &corev1.Secret{}
	require.NoError(t, kubeClient.Get(ctx, kube.ObjectKey(sc.Namespace, mdbv1.AgentAPIKeySecretName(om.TestGroupID)), keySecret))
	keySecret.Data[util.OmAgentApiKey] = []byte("rotated-key")
	require.NoError(t, kubeClient.UpdateSecret(ctx, *keySecret))

	checkReconcileSuccessful(ctx, t, reconciler, sc, kubeClient)
	after := appliedHashes()

	for _, name := range statefulSets {
		assert.NotEqual(t, before[name], after[name], name)
	}
}

func TestShardedClusterReconcileRegistersDeploymentTelemetryMapping(t *testing.T) {
	ctx := context.Background()
	sc := test.DefaultClusterBuilder().Build()
	sc.SetUID(types.UID("sharded-cluster-uid"))
	reconciler, _, kubeClient, _, err := defaultShardedClusterReconcilerWithConnectionFactory(ctx, nil, "", "", sc, nil, testBackupEnableDelay, architectures.NonStatic, monitoringMappingConnectionFactory())
	require.NoError(t, err)

	runReconcileAndRequireMonitoringMapping(ctx, t, reconciler, reconciler.ReconcileCommonController, kubeClient, sc, sc.GetShardedClusterName())
}

// TestReconcileCreateSingleClusterShardedClusterWithNoServiceMeshSimplest assumes only Services for Mongos
// will be created.
func TestReconcileCreateSingleClusterShardedClusterWithExternalDomainSimplest(t *testing.T) {
	// given
	ctx := context.Background()
	omConnectionFactory := om.NewDefaultCachedOMConnectionFactory()

	sc := test.DefaultClusterBuilder().
		SetExternalAccessDomain(test.ExampleExternalClusterDomains).
		SetExternalAccessDomainAnnotations(test.SingleClusterAnnotationsWithPlaceholders).
		Build()
	fakeClient := mock.NewEmptyFakeClientBuilder().
		WithObjects(sc).
		WithObjects(mock.GetDefaultResources()...).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: mock.GetFakeClientInterceptorGetFunc(omConnectionFactory, true, true),
		}).
		Build()

	kubeClient := kubernetesClient.NewClient(fakeClient)
	reconciler, _, _ := newShardedClusterReconcilerFromResource(ctx, nil, "", "", sc, nil, kubeClient, omConnectionFactory, testBackupEnableDelay, architectures.NonStatic)

	omConnectionFactory.SetPostCreateHook(func(connection om.Connection) {
		var allHostnames []string
		// Note that only Mongos uses external domains. The other components use domains internal to the cluster.
		mongosHostNames, _ := dns.GetDNSNames(sc.MongosRsName(), sc.ServiceName(), sc.Namespace, "", sc.Spec.MongosCount, &test.ExampleExternalClusterDomains.SingleClusterDomain)
		allHostnames = append(allHostnames, mongosHostNames...)
		configServersHostNames, _ := dns.GetDNSNames(sc.ConfigRsName(), sc.ConfigSrvServiceName(), sc.Namespace, "", sc.Spec.ConfigServerCount, &test.NoneExternalClusterDomains.ConfigServerExternalDomain)
		allHostnames = append(allHostnames, configServersHostNames...)
		for shardIdx := range sc.Spec.ShardCount {
			shardHostNames, _ := dns.GetDNSNames(sc.ShardName(shardIdx), sc.ShardServiceName(), sc.Namespace, "", sc.Spec.MongodsPerShardCount, &test.NoneExternalClusterDomains.ShardsExternalDomain)
			allHostnames = append(allHostnames, shardHostNames...)
		}

		connection.(*om.MockedOmConnection).AddHosts(allHostnames)
	})

	// when
	checkReconcileSuccessful(ctx, t, reconciler, sc, kubeClient)

	// then
	memberClusterChecks := newClusterChecks(t, multicluster.LegacyCentralClusterName, 0, sc.Namespace, kubeClient)

	mongosStatefulSetName := fmt.Sprintf("%s-mongos", sc.Name)
	memberClusterChecks.checkExternalServices(ctx, mongosStatefulSetName, sc.Spec.MongosCount)
	memberClusterChecks.checkPerPodServicesDontExist(ctx, mongosStatefulSetName, sc.Spec.MongosCount)
	memberClusterChecks.checkServiceAnnotations(ctx, mongosStatefulSetName, sc.Spec.MongosCount, sc, multicluster.LegacyCentralClusterName, 0, test.ExampleExternalClusterDomains.SingleClusterDomain)

	configServerStatefulSetName := fmt.Sprintf("%s-config", sc.Name)
	memberClusterChecks.checkExternalServicesDontExist(ctx, configServerStatefulSetName, sc.Spec.ConfigServerCount)
	memberClusterChecks.checkPerPodServicesDontExist(ctx, configServerStatefulSetName, sc.Spec.ConfigServerCount)
	// This is something to be unified - why MC and SC Services are called differently?
	configServerInternalServiceName := fmt.Sprintf("%s-cs", sc.Name)
	memberClusterChecks.checkServiceExists(ctx, configServerInternalServiceName)

	memberClusterChecks.checkExternalServicesDontExist(ctx, fmt.Sprintf("%s-config", sc.Name), sc.Spec.ConfigServerCount)
	for shardIdx := 0; shardIdx < sc.Spec.ShardCount; shardIdx++ {
		shardStatefulSetName := fmt.Sprintf("%s-%d", sc.Name, shardIdx)
		memberClusterChecks.checkExternalServicesDontExist(ctx, shardStatefulSetName, sc.Spec.ShardCount)
		memberClusterChecks.checkPerPodServicesDontExist(ctx, shardStatefulSetName, sc.Spec.ShardCount)
		// This is something to be unified - why MC and SC Services are called differently?
		shardInternalServiceName := fmt.Sprintf("%s-sh", sc.Name)
		memberClusterChecks.checkServiceExists(ctx, shardInternalServiceName)
	}
}

func getStsReplicas(ctx context.Context, client kubernetesClient.Client, key client.ObjectKey, t *testing.T) int32 {
	sts, err := client.GetStatefulSet(ctx, key)
	require.NoError(t, err)

	return *sts.Spec.Replicas
}

func TestShardedClusterRace(t *testing.T) {
	ctx := context.Background()
	sc1, cfgMap1, projectName1 := buildShardedClusterWithCustomProject("my-sh1")
	sc2, cfgMap2, projectName2 := buildShardedClusterWithCustomProject("my-sh2")
	sc3, cfgMap3, projectName3 := buildShardedClusterWithCustomProject("my-sh3")

	resourceToProjectMapping := map[string]string{
		"my-sh1": projectName1,
		"my-sh2": projectName2,
		"my-sh3": projectName3,
	}

	omConnectionFactory := om.NewDefaultCachedOMConnectionFactory().WithResourceToProjectMapping(resourceToProjectMapping)
	fakeClient := mock.NewEmptyFakeClientBuilder().
		WithObjects(sc1, sc2, sc3).
		WithObjects(cfgMap1, cfgMap2, cfgMap3).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: mock.GetFakeClientInterceptorGetFunc(omConnectionFactory, true, true),
		}).
		WithObjects(mock.GetDefaultResources()...).
		Build()

	reconciler := newShardedClusterReconciler(ctx, fakeClient, nil, "fake-initDatabaseNonStaticImageVersion", "fake-databaseNonStaticImageVersion", false, false, false, "", architectures.NonStatic, architectures.ImageTypeUBI9, nil, omConnectionFactory.GetConnectionFunc, testBackupEnableDelay, nil, certs.CertManagerReadiness{})

	testConcurrentReconciles(ctx, t, fakeClient, reconciler, sc1, sc2, sc3)
}

func buildShardedClusterWithCustomProject(scName string) (*mdbv1.MongoDB, *corev1.ConfigMap, string) {
	configMapName := mock.TestProjectConfigMapName + "-" + scName
	projectName := om.TestGroupName + "-" + scName

	return test.DefaultClusterBuilder().
		SetName(scName).
		SetOpsManagerConfigMapName(configMapName).
		SetShardCountSpec(4).
		SetShardCountStatus(4).
		Build(), mock.GetProjectConfigMap(configMapName, projectName, ""), projectName
}

// TODO this is to be removed as it's testing whether we scale down entire shards one by one, but it's actually testing only scale by one; and we actually don't scale one by one but prune all the shards to be removed immediately"
func TestReconcileCreateShardedCluster_ScaleDown(t *testing.T) {
	t.Skip("this test should probably be deleted")
	ctx := context.Background()
	// First creation
	sc := test.DefaultClusterBuilder().SetShardCountSpec(4).SetShardCountStatus(4).Build()
	reconciler, _, clusterClient, omConnectionFactory, err := defaultShardedClusterReconciler(ctx, nil, "", "", sc, nil, testBackupEnableDelay, architectures.NonStatic)
	require.NoError(t, err)

	checkReconcileSuccessful(ctx, t, reconciler, sc, clusterClient)

	mockedConn := omConnectionFactory.GetConnection().(*om.MockedOmConnection)
	mockedConn.CleanHistory()

	// Scale down then
	sc.Spec.ShardCount = 3

	_ = clusterClient.Update(ctx, sc)

	checkReconcileSuccessful(ctx, t, reconciler, sc, clusterClient)

	// Two deployment modifications are expected
	mockedConn.CheckOrderOfOperations(t, reflect.ValueOf(mockedConn.ReadUpdateDeployment), reflect.ValueOf(mockedConn.ReadUpdateDeployment))

	// todo ideally we need to check the "transitive" deployment that was created on first step, but let's check the
	// final version at least

	// the updated deployment should reflect that of a ShardedCluster with one fewer member
	scWith3Members := test.DefaultClusterBuilder().SetShardCountStatus(3).SetShardCountSpec(3).Build()
	mockedConn.CheckDeployment(t, createDeploymentFromShardedCluster(t, scWith3Members), "auth", "tls")

	// No matter how many members we scale down by, we will only have one fewer each reconciliation
	assert.Len(t, mock.GetMapForObject(clusterClient, &appsv1.StatefulSet{}), 5)
}

func TestShardedClusterReconcileContainerImages(t *testing.T) {
	databaseRelatedImageEnv := fmt.Sprintf("RELATED_IMAGE_%s_1_0_0", util.NonStaticDatabaseEnterpriseImage)
	initDatabaseRelatedImageEnv := fmt.Sprintf("RELATED_IMAGE_%s_2_0_0", util.InitDatabaseImageUrlEnv)

	imageUrlsMock := images.ImageUrls{
		databaseRelatedImageEnv:     "quay.io/mongodb/mongodb-kubernetes-database:@sha256:MONGODB_DATABASE",
		initDatabaseRelatedImageEnv: "quay.io/mongodb/mongodb-kubernetes-init-database:@sha256:MONGODB_INIT_DATABASE",
	}

	ctx := context.Background()
	sc := test.DefaultClusterBuilder().SetVersion("8.0.0").SetShardCountSpec(1).Build()

	reconciler, _, kubeClient, _, err := defaultShardedClusterReconciler(ctx, imageUrlsMock, "2.0.0", "1.0.0", sc, nil, testBackupEnableDelay, architectures.NonStatic)
	require.NoError(t, err)

	checkReconcileSuccessful(ctx, t, reconciler, sc, kubeClient)

	for stsAlias, stsName := range map[string]string{
		"config":  sc.ConfigRsName(),
		"mongos":  sc.MongosRsName(),
		"shard-0": sc.ShardName(0),
	} {
		t.Run(stsAlias, func(t *testing.T) {
			sts := &appsv1.StatefulSet{}
			err = kubeClient.Get(ctx, kube.ObjectKey(sc.Namespace, stsName), sts)
			assert.NoError(t, err)

			require.Len(t, sts.Spec.Template.Spec.InitContainers, 1)
			require.Len(t, sts.Spec.Template.Spec.Containers, 1)

			assert.Equal(t, "quay.io/mongodb/mongodb-kubernetes-init-database:@sha256:MONGODB_INIT_DATABASE", sts.Spec.Template.Spec.InitContainers[0].Image)
			assert.Equal(t, "quay.io/mongodb/mongodb-kubernetes-database:@sha256:MONGODB_DATABASE", sts.Spec.Template.Spec.Containers[0].Image)
		})
	}
}

func TestShardedClusterReconcileContainerImagesWithStaticArchitecture(t *testing.T) {
	databaseRelatedImageEnv := fmt.Sprintf("RELATED_IMAGE_%s_8_0_0_ubi9", util.MongodbImageEnv)

	ctx := context.Background()
	sc := test.DefaultClusterBuilder().SetVersion("8.0.0").SetShardCountSpec(1).Build()

	imageUrlsMock := images.ImageUrls{
		util.AgentImageUrlEnv:   "quay.io/mongodb/mongodb-agent",
		util.MongodbImageEnv:    "quay.io/mongodb/mongodb-enterprise-server",
		databaseRelatedImageEnv: "quay.io/mongodb/mongodb-enterprise-server:@sha256:MONGODB_DATABASE",
	}

	reconciler, _, kubeClient, omConnectionFactory, err := defaultShardedClusterReconciler(ctx, imageUrlsMock, "", "", sc, nil, testBackupEnableDelay, architectures.Static)
	require.NoError(t, err)

	omConnectionFactory.SetPostCreateHook(func(connection om.Connection) {
		connection.(*om.MockedOmConnection).SetAgentVersion("12.0.30.7791-1", "")
	})

	checkReconcileSuccessful(ctx, t, reconciler, sc, kubeClient)

	for stsAlias, stsName := range map[string]string{
		"config":  sc.ConfigRsName(),
		"mongos":  sc.MongosRsName(),
		"shard-0": sc.ShardName(0),
	} {
		t.Run(stsAlias, func(t *testing.T) {
			sts := &appsv1.StatefulSet{}
			err = kubeClient.Get(ctx, kube.ObjectKey(sc.Namespace, stsName), sts)
			assert.NoError(t, err)

			assert.Len(t, sts.Spec.Template.Spec.InitContainers, 0)
			require.Len(t, sts.Spec.Template.Spec.Containers, 2)

			// Version from OM
			VerifyStaticContainers(t, sts.Spec.Template.Spec.Containers)
		})
	}
}

func TestShardedClusterReconcileContainerImageType(t *testing.T) {
	testCases := []struct {
		name             string
		defaultImageType architectures.ImageType
		annotations      map[string]string
	}{
		{
			name:             "global slim image type",
			defaultImageType: architectures.ImageTypeUBI9Slim,
		},
		{
			name:             "annotation overrides global image type",
			defaultImageType: architectures.ImageTypeUBI9,
			annotations: map[string]string{
				architectures.ContainerImageTypeAnnotation: string(architectures.ImageTypeUBI9Slim),
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			relatedImageEnv := fmt.Sprintf("RELATED_IMAGE_%s_8_0_23_ubi9_slim", util.MongodbImageEnv)
			imageUrlsMock := images.ImageUrls{
				util.AgentImageUrlEnv: "quay.io/mongodb/mongodb-agent",
				util.MongodbImageEnv:  "quay.io/mongodb/mongodb-enterprise-server",
				relatedImageEnv:       "quay.io/mongodb/mongodb-enterprise-server:@sha256:MONGODB_DATABASE_SLIM",
			}

			ctx := context.Background()
			sc := test.DefaultClusterBuilder().SetVersion("8.0.23").SetShardCountSpec(1).Build()
			sc.SetAnnotations(tc.annotations)
			reconciler, _, kubeClient, omConnectionFactory, err := defaultShardedClusterReconciler(ctx, imageUrlsMock, "", "", sc, nil, testBackupEnableDelay, architectures.Static)
			require.NoError(t, err)
			reconciler.defaultImageType = tc.defaultImageType
			omConnectionFactory.SetPostCreateHook(func(connection om.Connection) {
				connection.(*om.MockedOmConnection).SetAgentVersion("12.0.30.7791-1", "")
			})

			checkReconcileSuccessful(ctx, t, reconciler, sc, kubeClient)

			for _, stsName := range []string{sc.ConfigRsName(), sc.MongosRsName(), sc.ShardName(0)} {
				sts := &appsv1.StatefulSet{}
				err := kubeClient.Get(ctx, kube.ObjectKey(sc.Namespace, stsName), sts)
				require.NoError(t, err)
				assert.Equal(t, imageUrlsMock[relatedImageEnv], findContainerImage(sts.Spec.Template.Spec.Containers, util.DatabaseContainerName), stsName)
			}
		})
	}
}

func TestShardedClusterContainerImageTypeRejection(t *testing.T) {
	ctx := context.Background()
	imageURLs := images.ImageUrls{
		util.AgentImageUrlEnv: "quay.io/mongodb/mongodb-agent",
		util.MongodbImageEnv:  "quay.io/mongodb/mongodb-enterprise-server",
	}
	for _, inherited := range []bool{false, true} {
		t.Run(fmt.Sprintf("inherited=%t", inherited), func(t *testing.T) {
			sc := test.DefaultClusterBuilder().SetVersion("8.0.23").SetShardCountSpec(1).Build()
			reconciler, _, cl, factory, err := defaultShardedClusterReconciler(ctx, imageURLs, "", "", sc, nil, testBackupEnableDelay, architectures.Static)
			require.NoError(t, err)
			reconciler.defaultImageType = architectures.ImageTypeUBI9
			if inherited {
				reconciler.defaultImageType = architectures.ImageTypeUBI8
			}
			if !inherited {
				sc.SetAnnotations(map[string]string{architectures.ContainerImageTypeAnnotation: "ubi8"})
				require.NoError(t, cl.Update(ctx, sc))
			}
			connections := 0
			factory.SetPostCreateHook(func(connection om.Connection) {
				connections++
				connection.(*om.MockedOmConnection).SetAgentVersion("12.0.30.7791-1", "")
			})
			checkReconcileFailed(ctx, t, reconciler, sc, false, "not supported with static architecture", cl)
			assert.Zero(t, connections, "validation must run before connecting to Ops Manager")
			statefulSets := &appsv1.StatefulSetList{}
			require.NoError(t, cl.List(ctx, statefulSets))
			require.Empty(t, statefulSets.Items)

			sc.SetAnnotations(map[string]string{architectures.ContainerImageTypeAnnotation: "ubi9-slim"})
			require.NoError(t, cl.Update(ctx, sc))
			checkReconcileSuccessful(ctx, t, reconciler, sc, cl)
			require.NoError(t, cl.List(ctx, statefulSets))
			require.NotEmpty(t, statefulSets.Items)
			before := statefulSets.DeepCopy()
			deployment, err := factory.GetConnection().ReadDeployment(ctx)
			require.NoError(t, err)
			beforeDeployment, err := json.Marshal(deployment)
			require.NoError(t, err)

			sc.SetAnnotations(map[string]string{architectures.ContainerImageTypeAnnotation: "ubi8"})
			require.NoError(t, cl.Update(ctx, sc))
			checkReconcileFailed(ctx, t, reconciler, sc, false, "not supported with static architecture", cl)
			for _, previous := range before.Items {
				current := &appsv1.StatefulSet{}
				require.NoError(t, cl.Get(ctx, client.ObjectKeyFromObject(&previous), current))
				assert.Equal(t, previous.Spec, current.Spec, previous.Name)
			}
			deployment, err = factory.GetConnection().ReadDeployment(ctx)
			require.NoError(t, err)
			afterDeployment, err := json.Marshal(deployment)
			require.NoError(t, err)
			assert.JSONEq(t, string(beforeDeployment), string(afterDeployment))
		})
	}
}

func TestShardedClusterContainerImageTypeAnnotationWarning(t *testing.T) {
	testCases := []struct {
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
			name:                "annotation on non-static warns",
			defaultArchitecture: architectures.NonStatic,
			imageType:           string(architectures.ImageTypeUBI9Slim),
			wantWarning:         true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			imageUrlsMock := images.ImageUrls{
				util.AgentImageUrlEnv: "quay.io/mongodb/mongodb-agent",
				util.MongodbImageEnv:  "quay.io/mongodb/mongodb-enterprise-server",
			}
			sc := test.DefaultClusterBuilder().SetShardCountSpec(1).Build()
			sc.SetAnnotations(map[string]string{architectures.ContainerImageTypeAnnotation: tc.imageType})
			reconciler, _, kubeClient, omConnectionFactory, err := defaultShardedClusterReconciler(ctx, imageUrlsMock, "", "", sc, nil, testBackupEnableDelay, tc.defaultArchitecture)
			require.NoError(t, err)
			omConnectionFactory.SetPostCreateHook(func(connection om.Connection) {
				connection.(*om.MockedOmConnection).SetAgentVersion("12.0.30.7791-1", "")
			})

			checkReconcileSuccessful(ctx, t, reconciler, sc, kubeClient)

			assert.Equal(t, tc.wantWarning, hasContainerImageTypeWarning(sc.Status.Warnings), "status warnings: %v", sc.Status.Warnings)
		})
	}
}

func TestReconcilePVCResizeShardedCluster(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		// First creation
		sc := test.DefaultClusterBuilder().SetShardCountSpec(2).SetShardCountStatus(2).Build()
		persistence := v1.Persistence{
			SingleConfig: &v1.PersistenceConfig{
				Storage: "1Gi",
			},
		}
		sc.Spec.Persistent = new(true)
		sc.Spec.ConfigSrvPodSpec.Persistence = &persistence
		sc.Spec.ShardPodSpec.Persistence = &persistence
		reconciler, _, c, _, err := defaultShardedClusterReconciler(ctx, nil, "", "", sc, nil, testBackupEnableDelay, architectures.NonStatic)
		assert.NoError(t, err)

		// first, we create the shardedCluster with sts and pvc,
		// no resize happening, even after running reconcile multiple times
		checkReconcileSuccessful(ctx, t, reconciler, sc, c)
		testNoResize(t, c, ctx, sc)

		checkReconcileSuccessful(ctx, t, reconciler, sc, c)
		testNoResize(t, c, ctx, sc)

		createdConfigPVCs, createdSharded0PVCs, createdSharded1PVCs := getPVCs(t, c, ctx, sc)

		newSize := "2Gi"
		// increasing the storage now and start a new reconciliation
		persistence.SingleConfig.Storage = newSize

		sc.Spec.ConfigSrvPodSpec.Persistence = &persistence
		sc.Spec.ShardPodSpec.Persistence = &persistence
		err = c.Update(ctx, sc)
		assert.NoError(t, err)

		_, e := reconciler.Reconcile(ctx, requestFromObject(sc))
		assert.NoError(t, e)

		// its only one sts in the pvc status, since we haven't started the next one yet
		testMDBStatus(t, c, ctx, sc, status.PhasePending, status.PVCS{{Phase: pvc.PhasePVCResize, StatefulsetName: test.SCBuilderDefaultName + "-config"}})

		testPVCSizeHasIncreased(t, c, ctx, newSize, test.SCBuilderDefaultName+"-config")

		// Running the same resize makes no difference, we are still resizing
		_, e = reconciler.Reconcile(ctx, requestFromObject(sc))
		assert.NoError(t, e)

		testMDBStatus(t, c, ctx, sc, status.PhasePending, status.PVCS{{Phase: pvc.PhasePVCResize, StatefulsetName: test.SCBuilderDefaultName + "-config"}})

		for _, claim := range createdConfigPVCs {
			setPVCWithUpdatedResource(ctx, t, c, &claim)
		}

		// Running reconcile again should go into orphan
		_, e = reconciler.Reconcile(ctx, requestFromObject(sc))
		assert.NoError(t, e)

		// the second pvc is now getting resized
		testMDBStatus(t, c, ctx, sc, status.PhasePending, status.PVCS{
			{Phase: pvc.PhaseSTSOrphaned, StatefulsetName: sc.Name + "-config"},
			{Phase: pvc.PhasePVCResize, StatefulsetName: sc.Name + "-0"},
		})
		testPVCSizeHasIncreased(t, c, ctx, newSize, sc.Name+"-0")
		testStatefulsetHasAnnotationAndCorrectSize(t, c, ctx, sc.Namespace, sc.Name+"-config")

		for _, claim := range createdSharded0PVCs {
			setPVCWithUpdatedResource(ctx, t, c, &claim)
		}

		// Running reconcile again second pvcState should go into orphan, third one should start
		_, e = reconciler.Reconcile(ctx, requestFromObject(sc))
		assert.NoError(t, e)

		testMDBStatus(t, c, ctx, sc, status.PhasePending, status.PVCS{
			{Phase: pvc.PhaseSTSOrphaned, StatefulsetName: sc.Name + "-config"},
			{Phase: pvc.PhaseSTSOrphaned, StatefulsetName: sc.Name + "-0"},
			{Phase: pvc.PhasePVCResize, StatefulsetName: sc.Name + "-1"},
		})
		testPVCSizeHasIncreased(t, c, ctx, newSize, sc.Name+"-1")
		testStatefulsetHasAnnotationAndCorrectSize(t, c, ctx, sc.Namespace, sc.Name+"-0")

		for _, claim := range createdSharded1PVCs {
			setPVCWithUpdatedResource(ctx, t, c, &claim)
		}

		// We move from resize → orphaned and in the final call in the reconciling to running and
		// remove the PVCs.
		_, err = reconciler.Reconcile(ctx, requestFromObject(sc))
		assert.NoError(t, err)

		// We are now in the running phase, since all statefulsets have finished resizing; therefore,
		// no pvc phase is shown anymore
		testMDBStatus(t, c, ctx, sc, status.PhaseRunning, nil)
		testStatefulsetHasAnnotationAndCorrectSize(t, c, ctx, sc.Namespace, sc.Name+"-1")
	})
}

func testStatefulsetHasAnnotationAndCorrectSize(t *testing.T, c client.Client, ctx context.Context, namespace, stsName string) {
	// verify config-sts has been re-created with new annotation
	sts := &appsv1.StatefulSet{}
	err := c.Get(ctx, kube.ObjectKey(namespace, stsName), sts)
	assert.NoError(t, err)
	assert.Equal(t, "[{\"Name\":\"data\",\"Size\":\"2Gi\"}]", sts.Spec.Template.Annotations["mongodb.com/storageSize"])
	assert.Equal(t, "2Gi", sts.Spec.VolumeClaimTemplates[0].Spec.Resources.Requests.Storage().String())
	assert.Len(t, sts.Spec.VolumeClaimTemplates, 1)
}

func testMDBStatus(t *testing.T, c kubernetesClient.Client, ctx context.Context, sc *mdbv1.MongoDB, expectedMDBPhase status.Phase, expectedPVCS status.PVCS) {
	mdb := mdbv1.MongoDB{}
	err := c.Get(ctx, kube.ObjectKey(sc.Namespace, sc.Name), &mdb)
	assert.NoError(t, err)
	require.Equal(t, expectedMDBPhase, mdb.Status.Phase)
	require.Equal(t, expectedPVCS, mdb.Status.PVCs)
}

func getPVCs(t *testing.T, c kubernetesClient.Client, ctx context.Context, sc *mdbv1.MongoDB) ([]corev1.PersistentVolumeClaim, []corev1.PersistentVolumeClaim, []corev1.PersistentVolumeClaim) {
	sts, err := c.GetStatefulSet(ctx, kube.ObjectKey(sc.Namespace, sc.Name+"-config"))
	assert.NoError(t, err)
	createdConfigPVCs := createPVCs(t, sts, c)

	sts, err = c.GetStatefulSet(ctx, kube.ObjectKey(sc.Namespace, sc.Name+"-0"))
	assert.NoError(t, err)
	createdSharded0PVCs := createPVCs(t, sts, c)

	sts, err = c.GetStatefulSet(ctx, kube.ObjectKey(sc.Namespace, sc.Name+"-1"))
	assert.NoError(t, err)
	createdSharded1PVCs := createPVCs(t, sts, c)
	return createdConfigPVCs, createdSharded0PVCs, createdSharded1PVCs
}

func testNoResize(t *testing.T, c kubernetesClient.Client, ctx context.Context, sc *mdbv1.MongoDB) {
	mdb := mdbv1.MongoDB{}
	err := c.Get(ctx, kube.ObjectKey(sc.Namespace, sc.Name), &mdb)
	assert.NoError(t, err)
	assert.Nil(t, mdb.Status.PVCs)
}

func testPVCSizeHasIncreased(t *testing.T, c client.Client, ctx context.Context, newSize string, pvcName string) {
	list := corev1.PersistentVolumeClaimList{}
	err := c.List(ctx, &list)
	require.NoError(t, err)
	for _, item := range list.Items {
		if strings.Contains(item.Name, pvcName) {
			assert.Equal(t, item.Spec.Resources.Requests.Storage().String(), newSize)
		}
	}
	require.NoError(t, err)
}

func createPVCs(t *testing.T, sts appsv1.StatefulSet, c client.Writer) []corev1.PersistentVolumeClaim {
	var createdPVCs []corev1.PersistentVolumeClaim
	// Manually create the PVCs that would be generated by the StatefulSet controller
	for i := 0; i < int(*sts.Spec.Replicas); i++ {
		pvcName := fmt.Sprintf("%s-%s-%d", sts.Spec.VolumeClaimTemplates[0].Name, sts.Name, i)
		p := &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{
				Name:      pvcName,
				Namespace: sts.Namespace,
				Labels:    sts.Spec.Template.Labels,
			},
			Spec: sts.Spec.VolumeClaimTemplates[0].Spec,
		}
		err := c.Create(context.TODO(), p)
		require.NoError(t, err)
		createdPVCs = append(createdPVCs, *p)
	}
	return createdPVCs
}

// TestAddDeleteShardedCluster checks that no state is left in OpsManager on removal of the sharded cluster
func TestAddDeleteShardedCluster(t *testing.T) {
	ctx := context.Background()
	// First we need to create a sharded cluster
	sc := test.DefaultClusterBuilder().Build()

	reconciler, _, clusterClient, omConnectionFactory, err := defaultShardedClusterReconciler(ctx, nil, "", "", sc, nil, testBackupEnableDelay, architectures.NonStatic)
	omConnectionFactory.SetPostCreateHook(func(connection om.Connection) {
		connection.(*om.MockedOmConnection).AgentsDelayCount = 1
	})
	require.NoError(t, err)

	checkReconcileSuccessful(ctx, t, reconciler, sc, clusterClient)
	// Now delete it
	assert.NoError(t, reconciler.OnDelete(ctx, sc, zap.S()))

	// Operator doesn't mutate K8s state, so we don't check its changes, only OM
	mockedOmConnection := omConnectionFactory.GetConnection().(*om.MockedOmConnection)
	mockedOmConnection.CheckResourcesDeleted(t)

	mockedOmConnection.CheckOrderOfOperations(t,
		reflect.ValueOf(mockedOmConnection.ReadUpdateDeployment), reflect.ValueOf(mockedOmConnection.ReadAutomationStatus),
		reflect.ValueOf(mockedOmConnection.GetHosts), reflect.ValueOf(mockedOmConnection.RemoveHost))
}

// TestDeleteShardedClusterDoesNotRecreateTheStateConfigMap verifies that the
// deletion path reads the deployment state without writing it. A write would
// recreate the state ConfigMap, and Kubernetes rejects that create in a
// terminating namespace, which would keep the finalizer.
func TestDeleteShardedClusterDoesNotRecreateTheStateConfigMap(t *testing.T) {
	ctx := context.Background()
	sc := test.DefaultClusterBuilder().Build()

	reconciler, _, clusterClient, _, err := defaultShardedClusterReconciler(ctx, nil, "", "", sc, nil, testBackupEnableDelay, architectures.NonStatic)
	require.NoError(t, err)

	checkReconcileSuccessful(ctx, t, reconciler, sc, clusterClient)

	stateConfigMapKey := kube.ObjectKey(sc.Namespace, sc.Name+"-state")
	require.NoError(t, clusterClient.Get(ctx, stateConfigMapKey, &corev1.ConfigMap{}))
	require.NoError(t, clusterClient.Delete(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: stateConfigMapKey.Name, Namespace: stateConfigMapKey.Namespace}}))

	require.NoError(t, reconciler.OnDelete(ctx, sc, zap.S()))

	err = clusterClient.Get(ctx, stateConfigMapKey, &corev1.ConfigMap{})
	require.True(t, errors.IsNotFound(err), "the deletion path must not recreate the state config map")
}

// TestDeleteShardedClusterWithExternalMembers verifies that deleting a hybrid (mid-migration)
// sharded cluster leaves the Ops Manager automation config and monitored hosts intact, so the
// still-running VM deployment survives. Only feature controls are cleared.
func TestDeleteShardedClusterWithExternalMembers(t *testing.T) {
	ctx := context.Background()
	sc := test.DefaultClusterBuilder().Build()

	reconciler, _, clusterClient, omConnectionFactory, err := defaultShardedClusterReconciler(ctx, nil, "", "", sc, nil, testBackupEnableDelay, architectures.NonStatic)
	require.NoError(t, err)

	// Reconcile first without external members so that Ops Manager ends up holding a real sharded
	// cluster with monitored hosts, then mark the resource hybrid. Reconciling with external members
	// already set would require seeding the mocked automation config with matching external
	// processes and TLS settings (see checkExternalMembersDrift / validateACForMigration), none of
	// which the deletion path reads: OnDelete only looks at spec.externalMembers.
	checkReconcileSuccessful(ctx, t, reconciler, sc, clusterClient)
	sc.Spec.ExternalMembers = []mdbv1.ExternalMember{
		{ProcessName: "ext-cfg-0", Hostname: "ext-cfg-0:27017", Type: "mongod", ReplicaSetName: test.SCBuilderDefaultName + "-config"},
		{ProcessName: "ext-mongos-0", Hostname: "ext-mongos-0:27017", Type: "mongos"},
	}

	mockedOmConnection := omConnectionFactory.GetConnection().(*om.MockedOmConnection)

	hostsBefore, err := mockedOmConnection.GetHosts(ctx)
	require.NoError(t, err)
	require.NotEmpty(t, hostsBefore.Results, "precondition: the sharded cluster is monitored in OM")

	mockedOmConnection.CleanHistory()

	require.NoError(t, reconciler.OnDelete(ctx, sc, zap.S()))

	// The sharded cluster and its processes must still be in the automation config.
	d, err := mockedOmConnection.ReadDeployment(ctx)
	require.NoError(t, err)
	assert.NotEmpty(t, d.GetProcessNames(om.ShardedCluster{}, sc.GetShardedClusterName()),
		"sharded cluster processes must stay in the automation config")

	// Monitoring must be untouched.
	hostsAfter, err := mockedOmConnection.GetHosts(ctx)
	require.NoError(t, err)
	assert.Equal(t, hostsBefore.Results, hostsAfter.Results, "monitored hosts must not be deregistered")

	// None of the destructive cleanup operations may have happened.
	mockedOmConnection.CheckOperationsDidntHappen(t,
		reflect.ValueOf(mockedOmConnection.ReadUpdateDeployment),
		reflect.ValueOf(mockedOmConnection.RemoveHost))

	// Feature controls must have been cleared.
	cf, err := mockedOmConnection.GetControlledFeature(ctx)
	require.NoError(t, err)
	assert.Equal(t, util.OperatorName, cf.ManagementSystem.Name)
	assert.NotNil(t, cf.Policies)
	assert.Empty(t, cf.Policies)
}

func getEmptyDeploymentOptions() deploymentOptions {
	return deploymentOptions{
		podEnvVars:         &env.PodEnvVars{},
		prometheusCertHash: "",
	}
}

func TestGetShardNameToShardIdxMap(t *testing.T) {
	tests := []struct {
		name             string
		shardCount       int
		statusShardCount int
		overrides        []mdbv1.ShardNameOverride
		expectedMapping  map[string]int
	}{
		{
			name:             "no overrides maps only k8s names",
			shardCount:       2,
			statusShardCount: 2,
			overrides:        nil,
			expectedMapping:  map[string]int{"slaney-0": 0, "slaney-1": 1},
		},
		{
			name:             "overrides do not affect the map keys, only K8s names are present",
			shardCount:       2,
			statusShardCount: 2,
			overrides: []mdbv1.ShardNameOverride{
				{ShardName: "slaney-0", ShardId: "vm-shard-0", ReplicaSetName: "vm-shard-0"},
				{ShardName: "slaney-1", ShardId: "vm-shard-1", ReplicaSetName: "vm-shard-1"},
			},
			expectedMapping: map[string]int{"slaney-0": 0, "slaney-1": 1},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sc := test.DefaultClusterBuilder().
				SetShardCountSpec(tt.shardCount).
				SetShardCountStatus(tt.statusShardCount).
				SetShardNameOverrides(tt.overrides).
				Build()

			helper := &ShardedClusterReconcileHelper{
				sc: sc,
				deploymentState: &ShardedClusterDeploymentState{
					Status: &mdbv1.MongoDbStatus{
						MongodbShardedClusterSizeConfig: status.MongodbShardedClusterSizeConfig{
							ShardCount: tt.statusShardCount,
						},
					},
				},
			}

			assert.Equal(t, tt.expectedMapping, helper.shardK8sNameToIndex())
		})
	}
}

func TestConstructConfigSrv(t *testing.T) {
	sc := test.DefaultClusterBuilder().Build()
	configSrvSpec := createConfigSrvSpec(sc)
	assert.NotPanics(t, func() {
		construct.DatabaseStatefulSet(*sc, construct.ConfigServerOptions(configSrvSpec, multicluster.LegacyCentralClusterName, construct.GetPodEnvOptions()), zap.S())
	})
}

// TestUpdateOmDeploymentShardedCluster_HostsRemovedFromMonitoring verifies that if scale down operation was performed -
// hosts are removed
func TestUpdateOmDeploymentShardedCluster_HostsRemovedFromMonitoring(t *testing.T) {
	ctx := context.Background()

	initialState := MultiClusterShardedScalingStep{
		mongosDistribution: map[string]int{
			multicluster.LegacyCentralClusterName: 2,
		},
		configServerDistribution: map[string]int{
			multicluster.LegacyCentralClusterName: 4,
		},
	}

	sc := test.DefaultClusterBuilder().
		SetMongosCountSpec(2).
		SetConfigServerCountSpec(4).
		Build()

	// we need to create a different sharded cluster that is currently in the process of scaling down
	scScaledDown := test.DefaultClusterBuilder().
		SetMongosCountSpec(1).
		SetConfigServerCountSpec(3).
		Build()

	omConnectionFactory := om.NewCachedOMConnectionFactoryWithInitializedConnection(om.NewMockedOmConnection(createDeploymentFromShardedCluster(t, sc)))
	kubeClient, _ := mock.NewDefaultFakeClient(sc)
	assert.NoError(t, createMockStateConfigMap(kubeClient, mock.TestNamespace, sc.Name, initialState))
	_, reconcileHelper, err := newShardedClusterReconcilerFromResource(ctx, nil, "", "", scScaledDown, nil, kubeClient, omConnectionFactory, testBackupEnableDelay, architectures.NonStatic)
	assert.NoError(t, err)

	omConnectionFactory.SetPostCreateHook(func(connection om.Connection) {
		// the initial deployment we create should have all processes
		deployment := createDeploymentFromShardedCluster(t, sc)
		if _, err := connection.UpdateDeployment(ctx, deployment); err != nil {
			panic(err)
		}
		connection.(*om.MockedOmConnection).AddHosts(deployment.GetAllHostnames())
		connection.(*om.MockedOmConnection).CleanHistory()
	})

	// updateOmDeploymentShardedCluster checks an element from ac.Auth.DeploymentAuthMechanisms
	// so we need to ensure it has a non-nil value. An empty list implies no authentication
	_ = omConnectionFactory.GetConnection().ReadUpdateAutomationConfig(ctx, func(ac *om.AutomationConfig) error {
		ac.Auth.DeploymentAuthMechanisms = []string{}
		return nil
	}, nil)

	mockOm := omConnectionFactory.GetConnection().(*om.MockedOmConnection)
	assert.Equal(t, workflow.OK(), reconcileHelper.updateOmDeploymentShardedCluster(ctx, mockOm, scScaledDown, deploymentOptions{podEnvVars: &env.PodEnvVars{ProjectID: "abcd"}}, false, true, zap.S()))

	mockOm.CheckOrderOfOperations(t, reflect.ValueOf(mockOm.ReadUpdateDeployment), reflect.ValueOf(mockOm.RemoveHost))

	// expected change of state: no unvoting - just monitoring deleted
	firstConfig := sc.ConfigRsName() + "-3"
	firstMongos := sc.MongosRsName() + "-1"

	mockOm.CheckMonitoredHostsRemoved(t, []string{
		firstConfig + fmt.Sprintf(".%s-cs.mongodb.svc.cluster.local", scScaledDown.Name),
		firstMongos + fmt.Sprintf(".%s-svc.mongodb.svc.cluster.local", scScaledDown.Name),
	})
}

func TestUpdateOmDeploymentShardedCluster_HostsRemovedFromMonitoringOnShardRemoval(t *testing.T) {
	ctx := context.Background()

	initialState := MultiClusterShardedScalingStep{
		shardCount: 3,
		shardDistribution: map[string]int{
			multicluster.LegacyCentralClusterName: 3,
		},
		mongosDistribution: map[string]int{
			multicluster.LegacyCentralClusterName: 1,
		},
		configServerDistribution: map[string]int{
			multicluster.LegacyCentralClusterName: 3,
		},
	}

	sc := test.DefaultClusterBuilder().
		SetShardCountSpec(3).
		SetMongodsPerShardCountSpec(3).
		SetConfigServerCountSpec(3).
		SetMongosCountSpec(1).
		Build()

	scScaledDown := test.DefaultClusterBuilder().
		SetShardCountSpec(2).
		SetMongodsPerShardCountSpec(3).
		SetConfigServerCountSpec(3).
		SetMongosCountSpec(1).
		Build()

	omConnectionFactory := om.NewCachedOMConnectionFactoryWithInitializedConnection(om.NewMockedOmConnection(createDeploymentFromShardedCluster(t, sc)))
	kubeClient, _ := mock.NewDefaultFakeClient(scScaledDown)
	assert.NoError(t, createMockStateConfigMap(kubeClient, mock.TestNamespace, scScaledDown.Name, initialState))
	_, reconcileHelper, err := newShardedClusterReconcilerFromResource(ctx, nil, "", "", scScaledDown, nil, kubeClient, omConnectionFactory, testBackupEnableDelay, architectures.NonStatic)
	assert.NoError(t, err)

	omConnectionFactory.SetPostCreateHook(func(connection om.Connection) {
		deployment := createDeploymentFromShardedCluster(t, sc)
		if _, err := connection.UpdateDeployment(ctx, deployment); err != nil {
			panic(err)
		}
		connection.(*om.MockedOmConnection).AddHosts(deployment.GetAllHostnames())
		connection.(*om.MockedOmConnection).CleanHistory()
	})

	_ = omConnectionFactory.GetConnection().ReadUpdateAutomationConfig(ctx, func(ac *om.AutomationConfig) error {
		ac.Auth.DeploymentAuthMechanisms = []string{}
		return nil
	}, nil)

	mockOm := omConnectionFactory.GetConnection().(*om.MockedOmConnection)
	assert.Equal(t, workflow.OK(), reconcileHelper.updateOmDeploymentShardedCluster(ctx, mockOm, scScaledDown, deploymentOptions{podEnvVars: &env.PodEnvVars{ProjectID: "abcd"}}, false, true, zap.S()))

	mockOm.CheckOrderOfOperations(t, reflect.ValueOf(mockOm.ReadUpdateDeployment), reflect.ValueOf(mockOm.RemoveHost))

	removedShardStsName := sc.ShardName(2)
	removedShardHostnames := make([]string, 3)
	for i := range 3 {
		removedShardHostnames[i] = fmt.Sprintf("%s-%d.%s-sh.%s.svc.cluster.local", removedShardStsName, i, scScaledDown.ShardServiceName(), mock.TestNamespace)
	}

	mockOm.CheckMonitoredHostsRemoved(t, removedShardHostnames)
}

// CLOUDP-32765: checks that pod anti affinity rule spreads mongods inside one shard, not inside all shards
func TestPodAntiaffinity_MongodsInsideShardAreSpread(t *testing.T) {
	sc := test.DefaultClusterBuilder().Build()

	kubeClient, _ := mock.NewDefaultFakeClient(sc)
	shardSpec, memberCluster := createShardSpecAndDefaultCluster(kubeClient, sc)
	firstShardSet := construct.DatabaseStatefulSet(*sc, construct.ShardOptions(0, shardSpec, memberCluster.Name, construct.GetPodEnvOptions()), zap.S())
	secondShardSet := construct.DatabaseStatefulSet(*sc, construct.ShardOptions(1, shardSpec, memberCluster.Name, construct.GetPodEnvOptions()), zap.S())

	assert.Equal(t, sc.ShardName(0), firstShardSet.Spec.Selector.MatchLabels[construct.PodAntiAffinityLabelKey])
	assert.Equal(t, sc.ShardName(1), secondShardSet.Spec.Selector.MatchLabels[construct.PodAntiAffinityLabelKey])

	firstShartPodAffinityTerm := firstShardSet.Spec.Template.Spec.Affinity.PodAntiAffinity.PreferredDuringSchedulingIgnoredDuringExecution[0].PodAffinityTerm
	assert.Equal(t, firstShartPodAffinityTerm.LabelSelector.MatchLabels[construct.PodAntiAffinityLabelKey], sc.ShardName(0))

	secondShartPodAffinityTerm := secondShardSet.Spec.Template.Spec.Affinity.PodAntiAffinity.PreferredDuringSchedulingIgnoredDuringExecution[0].PodAffinityTerm
	assert.Equal(t, secondShartPodAffinityTerm.LabelSelector.MatchLabels[construct.PodAntiAffinityLabelKey], sc.ShardName(1))
}

func createShardSpecAndDefaultCluster(client kubernetesClient.Client, sc *mdbv1.MongoDB) (*mdbv1.ShardedClusterComponentSpec, multicluster.MemberCluster) {
	shardSpec := sc.Spec.ShardSpec.DeepCopy()
	shardSpec.ClusterSpecList = mdbv1.ClusterSpecList{
		{
			ClusterName: multicluster.LegacyCentralClusterName,
			Members:     sc.Spec.MongodsPerShardCount,
		},
	}

	return shardSpec, multicluster.GetLegacyCentralMemberCluster(sc.Spec.MongodsPerShardCount, 0, client, secrets.SecretClient{KubeClient: client})
}

func createConfigSrvSpec(sc *mdbv1.MongoDB) *mdbv1.ShardedClusterComponentSpec {
	shardSpec := sc.Spec.ConfigSrvSpec.DeepCopy()
	shardSpec.ClusterSpecList = mdbv1.ClusterSpecList{
		{
			ClusterName: multicluster.LegacyCentralClusterName,
			Members:     sc.Spec.MongodsPerShardCount,
		},
	}

	return shardSpec
}

func createMongosSpec(sc *mdbv1.MongoDB) *mdbv1.ShardedClusterComponentSpec {
	shardSpec := sc.Spec.ConfigSrvSpec.DeepCopy()
	shardSpec.ClusterSpecList = mdbv1.ClusterSpecList{
		{
			ClusterName: multicluster.LegacyCentralClusterName,
			Members:     sc.Spec.MongodsPerShardCount,
		},
	}

	return shardSpec
}

func TestShardedCluster_WithTLSEnabled_AndX509Enabled_Succeeds(t *testing.T) {
	ctx := context.Background()
	sc := test.DefaultClusterBuilder().
		EnableTLS().
		EnableX509().
		SetTLSCA("custom-ca").
		Build()

	reconciler, _, clusterClient, _, err := defaultShardedClusterReconciler(ctx, nil, "", "", sc, nil, testBackupEnableDelay, architectures.NonStatic)
	require.NoError(t, err)
	addKubernetesTlsResources(ctx, clusterClient, sc)

	actualResult, err := reconciler.Reconcile(ctx, requestFromObject(sc))
	expectedResult := reconcile.Result{RequeueAfter: util.TWENTY_FOUR_HOURS}

	assert.Equal(t, expectedResult, actualResult)
	assert.Nil(t, err)
}

// TestShardedCluster_InternalClusterAuthPathHasNoDoubleSlash guards against building the
// clusterFile path as InternalClusterAuthMountPath + "/" + <hash>. The mount path constant
// already ends with a slash, so that produced "/mongodb-automation/cluster-auth//<hash>".
func TestShardedCluster_InternalClusterAuthPathHasNoDoubleSlash(t *testing.T) {
	ctx := context.Background()
	sc := test.DefaultClusterBuilder().SetShardCountSpec(1).EnableTLS().EnableX509InternalClusterAuth().SetTLSCA("custom-ca").Build()

	reconciler, _, clusterClient, omConnectionFactory, err := defaultShardedClusterReconciler(ctx, nil, "", "", sc, nil, testBackupEnableDelay, architectures.NonStatic)
	require.NoError(t, err)
	addKubernetesTlsResources(ctx, clusterClient, sc)
	checkReconcileSuccessful(ctx, t, reconciler, sc, clusterClient)

	deployment, err := omConnectionFactory.GetConnection().ReadDeployment(ctx)
	require.NoError(t, err)

	checked := 0
	for _, p := range deployment.ProcessesCopy() {
		clusterFile, ok := p.TLSConfig()["clusterFile"]
		if !ok {
			continue
		}
		checked++
		path, _ := clusterFile.(string)
		assert.NotContains(t, path, "//", "process %q has a double slash in its clusterFile path", p.Name())
		assert.True(t, strings.HasPrefix(path, util.InternalClusterAuthMountPath), "process %q clusterFile %q is not under %s", p.Name(), path, util.InternalClusterAuthMountPath)
	}
	assert.Greater(t, checked, 0, "expected at least one process to have an internal cluster auth clusterFile")
}

func TestShardedCluster_NeedToPublishState(t *testing.T) {
	ctx := context.Background()
	sc := test.DefaultClusterBuilder().
		EnableTLS().
		SetTLSCA("custom-ca").
		Build()

	// perform successful reconciliation to populate all the stateful sets in the mocked client
	reconciler, reconcilerHelper, clusterClient, _, err := defaultShardedClusterReconciler(ctx, nil, "", "", sc, nil, testBackupEnableDelay, architectures.NonStatic)
	require.NoError(t, err)
	addKubernetesTlsResources(ctx, clusterClient, sc)
	actualResult, err := reconciler.Reconcile(ctx, requestFromObject(sc))
	expectedResult := reconcile.Result{RequeueAfter: util.TWENTY_FOUR_HOURS}

	assert.Equal(t, expectedResult, actualResult)
	assert.Nil(t, err)

	allConfigs := reconcilerHelper.getAllConfigs(ctx, *sc, getEmptyDeploymentOptions(), zap.S())

	order, err := anyStatefulSetNeedsToPublishStateToOM(ctx, *sc, reconcilerHelper.deploymentState.LastAchievedSpec, allConfigs, architectures.NonStatic, zap.S())
	require.NoError(t, err)
	assert.False(t, order.publishFirst)

	// attempting to set tls to false
	require.NoError(t, clusterClient.Get(ctx, kube.ObjectKeyFromApiObject(sc), sc))

	sc.Spec.Security.TLSConfig.Enabled = false

	err = clusterClient.Update(ctx, sc)
	assert.NoError(t, err)

	// Ops Manager state needs to be published first as we want to reach goal state before unmounting certificates
	allConfigs = reconcilerHelper.getAllConfigs(ctx, *sc, getEmptyDeploymentOptions(), zap.S())
	order, err = anyStatefulSetNeedsToPublishStateToOM(ctx, *sc, reconcilerHelper.deploymentState.LastAchievedSpec, allConfigs, architectures.NonStatic, zap.S())
	require.NoError(t, err)
	assert.True(t, order.publishFirst)
}

func TestShardedCustomPodSpecTemplate(t *testing.T) {
	ctx := context.Background()
	shardPodSpec := corev1.PodSpec{
		NodeName: "some-node-name",
		Hostname: "some-host-name",
		Containers: []corev1.Container{{
			Name:  "my-custom-container-sc",
			Image: "my-custom-image",
			VolumeMounts: []corev1.VolumeMount{{
				Name: "my-volume-mount",
			}},
		}},
		RestartPolicy: corev1.RestartPolicyAlways,
	}

	mongosPodSpec := corev1.PodSpec{
		NodeName: "some-node-name-mongos",
		Hostname: "some-host-name-mongos",
		Containers: []corev1.Container{{
			Name:  "my-custom-container-mongos",
			Image: "my-custom-image",
			VolumeMounts: []corev1.VolumeMount{{
				Name: "my-volume-mount",
			}},
		}},
		RestartPolicy: corev1.RestartPolicyNever,
	}

	configSrvPodSpec := corev1.PodSpec{
		NodeName: "some-node-name-config",
		Hostname: "some-host-name-config",
		Containers: []corev1.Container{{
			Name:  "my-custom-container-config",
			Image: "my-custom-image",
			VolumeMounts: []corev1.VolumeMount{{
				Name: "my-volume-mount",
			}},
		}},
		RestartPolicy: corev1.RestartPolicyOnFailure,
	}

	sc := test.DefaultClusterBuilder().SetName("pod-spec-sc").EnableTLS().SetTLSCA("custom-ca").
		SetShardPodSpec(corev1.PodTemplateSpec{
			Spec: shardPodSpec,
		}).SetMongosPodSpecTemplate(corev1.PodTemplateSpec{
		Spec: mongosPodSpec,
	}).SetPodConfigSvrSpecTemplate(corev1.PodTemplateSpec{
		Spec: configSrvPodSpec,
	}).Build()

	reconciler, _, kubeClient, _, err := defaultShardedClusterReconciler(ctx, nil, "", "", sc, nil, testBackupEnableDelay, architectures.NonStatic)
	require.NoError(t, err)

	addKubernetesTlsResources(ctx, kubeClient, sc)

	checkReconcileSuccessful(ctx, t, reconciler, sc, kubeClient)

	// read the stateful sets that were created by the operator
	statefulSetSc0, err := kubeClient.GetStatefulSet(ctx, kube.ObjectKey(mock.TestNamespace, "pod-spec-sc-0"))
	assert.NoError(t, err)
	statefulSetSc1, err := kubeClient.GetStatefulSet(ctx, kube.ObjectKey(mock.TestNamespace, "pod-spec-sc-1"))
	assert.NoError(t, err)
	statefulSetScConfig, err := kubeClient.GetStatefulSet(ctx, kube.ObjectKey(mock.TestNamespace, "pod-spec-sc-config"))
	assert.NoError(t, err)
	statefulSetMongoS, err := kubeClient.GetStatefulSet(ctx, kube.ObjectKey(mock.TestNamespace, "pod-spec-sc-mongos"))
	assert.NoError(t, err)

	// assert Pod Spec for Sharded cluster
	assertPodSpecSts(t, &statefulSetSc0, shardPodSpec.NodeName, shardPodSpec.Hostname, shardPodSpec.RestartPolicy, architectures.NonStatic)
	assertPodSpecSts(t, &statefulSetSc1, shardPodSpec.NodeName, shardPodSpec.Hostname, shardPodSpec.RestartPolicy, architectures.NonStatic)

	// assert Pod Spec for Mongos
	assertPodSpecSts(t, &statefulSetMongoS, mongosPodSpec.NodeName, mongosPodSpec.Hostname, mongosPodSpec.RestartPolicy, architectures.NonStatic)

	// assert Pod Spec for ConfigServer
	assertPodSpecSts(t, &statefulSetScConfig, configSrvPodSpec.NodeName, configSrvPodSpec.Hostname, configSrvPodSpec.RestartPolicy, architectures.NonStatic)

	podSpecTemplateSc0 := statefulSetSc0.Spec.Template.Spec
	assert.Len(t, podSpecTemplateSc0.Containers, 2, "Should have 3 containers now")
	assert.Equal(t, util.DatabaseContainerName, podSpecTemplateSc0.Containers[0].Name, "Database container should always be first")
	assert.Equal(t, "my-custom-container-sc", podSpecTemplateSc0.Containers[1].Name, "Custom container should be second")

	podSpecTemplateSc1 := statefulSetSc1.Spec.Template.Spec
	assert.Len(t, podSpecTemplateSc1.Containers, 2, "Should have 3 containers now")
	assert.Equal(t, util.DatabaseContainerName, podSpecTemplateSc1.Containers[0].Name, "Database container should always be first")
	assert.Equal(t, "my-custom-container-sc", podSpecTemplateSc1.Containers[1].Name, "Custom container should be second")

	podSpecTemplateMongoS := statefulSetMongoS.Spec.Template.Spec
	assert.Len(t, podSpecTemplateMongoS.Containers, 2, "Should have 3 containers now")
	assert.Equal(t, util.DatabaseContainerName, podSpecTemplateMongoS.Containers[0].Name, "Database container should always be first")
	assert.Equal(t, "my-custom-container-mongos", podSpecTemplateMongoS.Containers[1].Name, "Custom container should be second")

	podSpecTemplateScConfig := statefulSetScConfig.Spec.Template.Spec
	assert.Len(t, podSpecTemplateScConfig.Containers, 2, "Should have 3 containers now")
	assert.Equal(t, util.DatabaseContainerName, podSpecTemplateScConfig.Containers[0].Name, "Database container should always be first")
	assert.Equal(t, "my-custom-container-config", podSpecTemplateScConfig.Containers[1].Name, "Custom container should be second")
}

func TestShardedCustomPodStaticSpecTemplate(t *testing.T) {
	ctx := context.Background()
	shardPodSpec := corev1.PodSpec{
		NodeName: "some-node-name",
		Hostname: "some-host-name",
		Containers: []corev1.Container{{
			Name:  "my-custom-container-sc",
			Image: "my-custom-image",
			VolumeMounts: []corev1.VolumeMount{{
				Name: "my-volume-mount",
			}},
		}},
		RestartPolicy: corev1.RestartPolicyAlways,
	}

	mongosPodSpec := corev1.PodSpec{
		NodeName: "some-node-name-mongos",
		Hostname: "some-host-name-mongos",
		Containers: []corev1.Container{{
			Name:  "my-custom-container-mongos",
			Image: "my-custom-image",
			VolumeMounts: []corev1.VolumeMount{{
				Name: "my-volume-mount",
			}},
		}},
		RestartPolicy: corev1.RestartPolicyNever,
	}

	configSrvPodSpec := corev1.PodSpec{
		NodeName: "some-node-name-config",
		Hostname: "some-host-name-config",
		Containers: []corev1.Container{{
			Name:  "my-custom-container-config",
			Image: "my-custom-image",
			VolumeMounts: []corev1.VolumeMount{{
				Name: "my-volume-mount",
			}},
		}},
		RestartPolicy: corev1.RestartPolicyOnFailure,
	}

	sc := test.DefaultClusterBuilder().SetName("pod-spec-sc").EnableTLS().SetTLSCA("custom-ca").
		SetShardPodSpec(corev1.PodTemplateSpec{
			Spec: shardPodSpec,
		}).SetMongosPodSpecTemplate(corev1.PodTemplateSpec{
		Spec: mongosPodSpec,
	}).SetPodConfigSvrSpecTemplate(corev1.PodTemplateSpec{
		Spec: configSrvPodSpec,
	}).Build()

	reconciler, _, kubeClient, _, err := defaultShardedClusterReconciler(ctx, nil, "", "", sc, nil, testBackupEnableDelay, architectures.Static)
	require.NoError(t, err)

	addKubernetesTlsResources(ctx, kubeClient, sc)

	checkReconcileSuccessful(ctx, t, reconciler, sc, kubeClient)

	// read the stateful sets that were created by the operator
	statefulSetSc0, err := kubeClient.GetStatefulSet(ctx, kube.ObjectKey(mock.TestNamespace, "pod-spec-sc-0"))
	assert.NoError(t, err)
	statefulSetSc1, err := kubeClient.GetStatefulSet(ctx, kube.ObjectKey(mock.TestNamespace, "pod-spec-sc-1"))
	assert.NoError(t, err)
	statefulSetScConfig, err := kubeClient.GetStatefulSet(ctx, kube.ObjectKey(mock.TestNamespace, "pod-spec-sc-config"))
	assert.NoError(t, err)
	statefulSetMongoS, err := kubeClient.GetStatefulSet(ctx, kube.ObjectKey(mock.TestNamespace, "pod-spec-sc-mongos"))
	assert.NoError(t, err)

	// assert Pod Spec for Sharded cluster
	assertPodSpecSts(t, &statefulSetSc0, shardPodSpec.NodeName, shardPodSpec.Hostname, shardPodSpec.RestartPolicy, architectures.Static)
	assertPodSpecSts(t, &statefulSetSc1, shardPodSpec.NodeName, shardPodSpec.Hostname, shardPodSpec.RestartPolicy, architectures.Static)

	// assert Pod Spec for Mongos
	assertPodSpecSts(t, &statefulSetMongoS, mongosPodSpec.NodeName, mongosPodSpec.Hostname, mongosPodSpec.RestartPolicy, architectures.Static)

	// assert Pod Spec for ConfigServer
	assertPodSpecSts(t, &statefulSetScConfig, configSrvPodSpec.NodeName, configSrvPodSpec.Hostname, configSrvPodSpec.RestartPolicy, architectures.Static)

	podSpecTemplateSc0 := statefulSetSc0.Spec.Template.Spec
	assert.Len(t, podSpecTemplateSc0.Containers, 3, "Should have 3 containers (2 base + 1 custom)")
	assert.Equal(t, util.AgentContainerName, podSpecTemplateSc0.Containers[0].Name, "Agent container should be first alphabetically")
	assert.Equal(t, "my-custom-container-sc", podSpecTemplateSc0.Containers[len(podSpecTemplateSc0.Containers)-1].Name, "Custom container should be last")

	podSpecTemplateSc1 := statefulSetSc1.Spec.Template.Spec
	assert.Len(t, podSpecTemplateSc1.Containers, 3, "Should have 3 containers (2 base + 1 custom)")
	assert.Equal(t, util.AgentContainerName, podSpecTemplateSc1.Containers[0].Name, "Agent container should be first alphabetically")
	assert.Equal(t, "my-custom-container-sc", podSpecTemplateSc1.Containers[len(podSpecTemplateSc1.Containers)-1].Name, "Custom container should be last")

	podSpecTemplateMongoS := statefulSetMongoS.Spec.Template.Spec
	assert.Len(t, podSpecTemplateMongoS.Containers, 3, "Should have 3 containers (2 base + 1 custom)")
	assert.Equal(t, util.AgentContainerName, podSpecTemplateMongoS.Containers[0].Name, "Agent container should be first alphabetically")
	assert.Equal(t, "my-custom-container-mongos", podSpecTemplateMongoS.Containers[len(podSpecTemplateMongoS.Containers)-1].Name, "Custom container should be last")

	podSpecTemplateScConfig := statefulSetScConfig.Spec.Template.Spec
	assert.Len(t, podSpecTemplateScConfig.Containers, 3, "Should have 3 containers (2 base + 1 custom)")
	assert.Equal(t, util.AgentContainerName, podSpecTemplateScConfig.Containers[0].Name, "Agent container should be first alphabetically")
	assert.Equal(t, "my-custom-container-config", podSpecTemplateScConfig.Containers[len(podSpecTemplateScConfig.Containers)-1].Name, "Custom container should be last")
}

func TestFeatureControlsNoAuth(t *testing.T) {
	ctx := context.Background()
	sc := test.DefaultClusterBuilder().RemoveAuth().Build()
	omConnectionFactory := om.NewCachedOMConnectionFactory(omConnectionFactoryFuncSettingVersion())
	fakeClient := mock.NewDefaultFakeClientWithOMConnectionFactory(omConnectionFactory, sc)
	reconciler := newShardedClusterReconciler(ctx, fakeClient, nil, "fake-initDatabaseNonStaticImageVersion", "fake-databaseNonStaticImageVersion", false, false, false, "", architectures.NonStatic, architectures.ImageTypeUBI9, nil, omConnectionFactory.GetConnectionFunc, testBackupEnableDelay, nil, certs.CertManagerReadiness{})

	checkReconcileSuccessful(ctx, t, reconciler, sc, fakeClient)

	cf, _ := omConnectionFactory.GetConnection().GetControlledFeature(ctx)

	assert.Len(t, cf.Policies, 2)

	assert.Equal(t, cf.ManagementSystem.Version, util.OperatorVersion)
	assert.Equal(t, cf.ManagementSystem.Name, util.OperatorName)
	assert.Equal(t, cf.Policies[0].PolicyType, controlledfeature.ExternallyManaged)
	assert.Equal(t, cf.Policies[1].PolicyType, controlledfeature.DisableMongodVersion)
	assert.Len(t, cf.Policies[0].DisabledParams, 0)
}

func TestScalingShardedCluster_ScalesOneMemberAtATime_WhenScalingUp(t *testing.T) {
	ctx := context.Background()
	sc := test.DefaultClusterBuilder().
		SetMongodsPerShardCountSpec(3).
		SetMongodsPerShardCountStatus(0).
		SetConfigServerCountSpec(1).
		SetConfigServerCountStatus(0).
		SetMongosCountSpec(1).
		SetMongosCountStatus(0).
		SetShardCountSpec(1).
		SetShardCountStatus(0).
		Build()

	clusterClient, omConnectionFactory := mock.NewDefaultFakeClient(sc)
	reconciler, _, err := newShardedClusterReconcilerFromResource(ctx, nil, "", "", sc, nil, clusterClient, omConnectionFactory, testBackupEnableDelay, architectures.NonStatic)
	require.NoError(t, err)

	// perform initial reconciliation, so we are not creating a new resource
	checkReconcileSuccessful(ctx, t, reconciler, sc, clusterClient)

	getShard := func(i int) appsv1.StatefulSet {
		sts := appsv1.StatefulSet{}
		err := clusterClient.Get(ctx, types.NamespacedName{Name: sc.ShardName(i), Namespace: sc.Namespace}, &sts)
		assert.NoError(t, err)
		return sts
	}

	assert.Equal(t, 1, sc.Status.MongosCount)
	assert.Equal(t, 1, sc.Status.ConfigServerCount)
	require.Equal(t, 1, sc.Status.ShardCount)
	assert.Equal(t, int32(3), *getShard(0).Spec.Replicas)

	// Scale up the Sharded Cluster
	sc.Spec.MongodsPerShardCount = 6
	sc.Spec.MongosCount = 3
	sc.Spec.ShardCount = 2
	sc.Spec.ConfigServerCount = 2

	err = clusterClient.Update(ctx, sc)
	assert.NoError(t, err)

	var deployment om.Deployment
	performReconciliation := func(shouldRetry bool) {
		res, err := reconciler.Reconcile(ctx, requestFromObject(sc))
		assert.NoError(t, err)
		if shouldRetry {
			assert.Equal(t, time.Duration(10000000000), res.RequeueAfter)
		} else {
			ok, _ := workflow.OK().ReconcileResult()
			assert.Equal(t, ok, res)
		}
		err = clusterClient.Get(ctx, sc.ObjectKey(), sc)
		assert.NoError(t, err)

		deployment, err = omConnectionFactory.GetConnection().ReadDeployment(ctx)
		assert.NoError(t, err)
	}

	t.Run("1st reconciliation", func(t *testing.T) {
		performReconciliation(true)

		assert.Equal(t, 2, sc.Status.MongosCount)
		assert.Equal(t, 2, sc.Status.ConfigServerCount)
		// Shard 0 is scaling one replica at a time
		assert.Equal(t, int32(4), *getShard(0).Spec.Replicas)
		// Shard 1 is scaling for the first time (new shard), we create it directly with the target number of replicas
		assert.Equal(t, int32(6), *getShard(1).Spec.Replicas)
		assert.Len(t, deployment.GetAllProcessNames(), 14)
	})

	t.Run("2nd reconciliation", func(t *testing.T) {
		performReconciliation(true)
		assert.Equal(t, 3, sc.Status.MongosCount)
		assert.Equal(t, 2, sc.Status.ConfigServerCount)
		// Shard 0 is scaling one replica at a time
		assert.Equal(t, int32(5), *getShard(0).Spec.Replicas)
		assert.Equal(t, int32(6), *getShard(1).Spec.Replicas)
		assert.Len(t, deployment.GetAllProcessNames(), 16)
	})

	t.Run("3rd reconciliation", func(t *testing.T) {
		performReconciliation(false)
		assert.Equal(t, 3, sc.Status.MongosCount)
		assert.Equal(t, 2, sc.Status.ConfigServerCount)
		assert.Equal(t, int32(6), *getShard(0).Spec.Replicas)
		assert.Equal(t, int32(6), *getShard(1).Spec.Replicas)
		assert.Len(t, deployment.GetAllProcessNames(), 17)
	})
}

func TestScalingShardedCluster_ScalesOneMemberAtATime_WhenScalingDown(t *testing.T) {
	ctx := context.Background()
	sc := test.DefaultClusterBuilder().
		SetMongodsPerShardCountSpec(6).
		SetMongodsPerShardCountStatus(6).
		SetConfigServerCountSpec(3).
		SetConfigServerCountStatus(3).
		SetMongosCountSpec(3).
		SetMongosCountStatus(3).
		SetShardCountSpec(3).
		SetShardCountStatus(3).
		Build()

	reconciler, _, clusterClient, _, err := defaultShardedClusterReconciler(ctx, nil, "", "", sc, nil, testBackupEnableDelay, architectures.NonStatic)
	require.NoError(t, err)
	// perform initial reconciliation so we are not creating a new resource
	checkReconcileSuccessful(ctx, t, reconciler, sc, clusterClient)

	err = clusterClient.Get(ctx, sc.ObjectKey(), sc)
	assert.NoError(t, err)

	assert.Equal(t, 3, sc.Status.ShardCount)
	assert.Equal(t, 3, sc.Status.ConfigServerCount)
	assert.Equal(t, 3, sc.Status.MongosCount)
	assert.Equal(t, 6, sc.Status.MongodsPerShardCount)

	// Scale up the Sharded Cluster
	sc.Spec.MongodsPerShardCount = 3 // from 6
	sc.Spec.MongosCount = 1          // from 3
	sc.Spec.ShardCount = 1           // from 2
	sc.Spec.ConfigServerCount = 1    // from 3

	err = clusterClient.Update(ctx, sc)
	assert.NoError(t, err)

	performReconciliation := func(shouldRetry bool) {
		res, err := reconciler.Reconcile(ctx, requestFromObject(sc))
		assert.NoError(t, err)
		if shouldRetry {
			assert.Equal(t, time.Duration(10000000000), res.RequeueAfter)
		} else {
			ok, _ := workflow.OK().ReconcileResult()
			assert.Equal(t, ok, res)
		}
		err = clusterClient.Get(ctx, sc.ObjectKey(), sc)
		assert.NoError(t, err)
	}

	getShard := func(i int) *appsv1.StatefulSet {
		sts := appsv1.StatefulSet{}
		err := clusterClient.Get(ctx, types.NamespacedName{Name: sc.ShardName(i), Namespace: sc.Namespace}, &sts)
		if errors.IsNotFound(err) {
			return nil
		}
		return &sts
	}

	t.Run("1st reconciliation", func(t *testing.T) {
		performReconciliation(true)
		assert.Equal(t, 3, sc.Status.ShardCount)
		assert.Equal(t, 2, sc.Status.MongosCount)
		assert.Equal(t, 2, sc.Status.ConfigServerCount)
		assert.Equal(t, int32(5), *getShard(0).Spec.Replicas)
		// shards to be deleted are not updated anymore
		assert.Equal(t, int32(6), *getShard(1).Spec.Replicas)
		assert.Equal(t, int32(6), *getShard(2).Spec.Replicas)
		assert.NotNil(t, getShard(1), "Shard 1 should not be removed until the scaling operation is complete")
		assert.NotNil(t, getShard(2), "Shard 2 should not be removed until the scaling operation is complete")
	})
	t.Run("2nd reconciliation", func(t *testing.T) {
		performReconciliation(true)
		assert.Equal(t, 3, sc.Status.ShardCount)
		assert.Equal(t, 1, sc.Status.MongosCount)
		assert.Equal(t, 1, sc.Status.ConfigServerCount)
		assert.Equal(t, int32(4), *getShard(0).Spec.Replicas)
		assert.Equal(t, int32(6), *getShard(1).Spec.Replicas)
		assert.Equal(t, int32(6), *getShard(2).Spec.Replicas)
		assert.NotNil(t, getShard(1), "Shard 1 should not be removed until the scaling operation is complete")
		assert.NotNil(t, getShard(2), "Shard 2 should not be removed until the scaling operation is complete")
	})
	t.Run("Final reconciliation", func(t *testing.T) {
		performReconciliation(false)
		assert.Equal(t, 1, sc.Status.ShardCount, "Upon finishing reconciliation, the original shard count should be set to the current value")
		assert.Equal(t, 1, sc.Status.MongosCount)
		assert.Equal(t, 1, sc.Status.ConfigServerCount)
		assert.Equal(t, int32(3), *getShard(0).Spec.Replicas)
		assert.Nil(t, getShard(1), "Shard 1 should be removed as we have reached have finished scaling")
		assert.Nil(t, getShard(2), "Shard 2 should be removed as we have reached have finished scaling")
	})
}

func TestFeatureControlsAuthEnabled(t *testing.T) {
	ctx := context.Background()
	sc := test.DefaultClusterBuilder().Build()
	omConnectionFactory := om.NewCachedOMConnectionFactory(omConnectionFactoryFuncSettingVersion())
	fakeClient := mock.NewDefaultFakeClientWithOMConnectionFactory(omConnectionFactory, sc)
	reconciler := newShardedClusterReconciler(ctx, fakeClient, nil, "fake-initDatabaseNonStaticImageVersion", "fake-databaseNonStaticImageVersion", false, false, false, "", architectures.NonStatic, architectures.ImageTypeUBI9, nil, omConnectionFactory.GetConnectionFunc, testBackupEnableDelay, nil, certs.CertManagerReadiness{})

	checkReconcileSuccessful(ctx, t, reconciler, sc, fakeClient)

	cf, _ := omConnectionFactory.GetConnection().GetControlledFeature(ctx)

	assert.Len(t, cf.Policies, 3)

	assert.Equal(t, cf.ManagementSystem.Version, util.OperatorVersion)
	assert.Equal(t, cf.ManagementSystem.Name, util.OperatorName)

	var policies []controlledfeature.PolicyType
	for _, p := range cf.Policies {
		policies = append(policies, p.PolicyType)
	}

	assert.Contains(t, policies, controlledfeature.ExternallyManaged)
	assert.Contains(t, policies, controlledfeature.DisableAuthenticationMechanisms)
	assert.Contains(t, policies, controlledfeature.DisableMongodVersion)
}

func TestShardedClusterPortsAreConfigurable_WithAdditionalMongoConfig(t *testing.T) {
	ctx := context.Background()
	configSrvConfig := mdbv1.NewAdditionalMongodConfig("net.port", 30000)
	mongosConfig := mdbv1.NewAdditionalMongodConfig("net.port", 30001)
	shardConfig := mdbv1.NewAdditionalMongodConfig("net.port", 30002)

	sc := mdbv1.NewClusterBuilder().
		SetNamespace(mock.TestNamespace).
		SetConnectionSpec(testConnectionSpec()).
		SetConfigSrvAdditionalConfig(configSrvConfig).
		SetMongosAdditionalConfig(mongosConfig).
		SetShardAdditionalConfig(shardConfig).
		Build()

	reconciler, _, clusterClient, _, err := defaultShardedClusterReconciler(ctx, nil, "", "", sc, nil, testBackupEnableDelay, architectures.NonStatic)
	require.NoError(t, err)

	checkReconcileSuccessful(ctx, t, reconciler, sc, clusterClient)

	t.Run("Config Server Port is configured", func(t *testing.T) {
		configSrvSvc, err := clusterClient.GetService(ctx, kube.ObjectKey(sc.Namespace, sc.ConfigSrvServiceName()))
		assert.NoError(t, err)
		assert.Equal(t, int32(30000), configSrvSvc.Spec.Ports[0].Port)
	})

	t.Run("Mongos Port is configured", func(t *testing.T) {
		mongosSvc, err := clusterClient.GetService(ctx, kube.ObjectKey(sc.Namespace, sc.ServiceName()))
		assert.NoError(t, err)
		assert.Equal(t, int32(30001), mongosSvc.Spec.Ports[0].Port)
	})

	t.Run("Shard Port is configured", func(t *testing.T) {
		shardSvc, err := clusterClient.GetService(ctx, kube.ObjectKey(sc.Namespace, sc.ShardServiceName()))
		assert.NoError(t, err)
		assert.Equal(t, int32(30002), shardSvc.Spec.Ports[0].Port)
	})
}

// TestShardedCluster_ConfigMapAndSecretWatched verifies that config map and secret are added to the internal
// map that allows to watch them for changes
func TestShardedCluster_ConfigMapAndSecretWatched(t *testing.T) {
	ctx := context.Background()
	sc := test.DefaultClusterBuilder().Build()

	reconciler, _, clusterClient, _, err := defaultShardedClusterReconciler(ctx, nil, "", "", sc, nil, testBackupEnableDelay, architectures.NonStatic)
	require.NoError(t, err)

	checkReconcileSuccessful(ctx, t, reconciler, sc, clusterClient)
	require.NoError(t, clusterClient.Get(ctx, sc.ObjectKey(), sc))
	require.NotEmpty(t, sc.Status.ProjectId)

	expected := map[watch.Object][]types.NamespacedName{
		{ResourceType: watch.ConfigMap, Resource: kube.ObjectKey(mock.TestNamespace, mock.TestProjectConfigMapName)}:    {kube.ObjectKey(mock.TestNamespace, sc.Name)},
		{ResourceType: watch.Secret, Resource: kube.ObjectKey(mock.TestNamespace, sc.Spec.Credentials)}:                 {kube.ObjectKey(mock.TestNamespace, sc.Name)},
		{ResourceType: watch.Secret, Resource: kube.ObjectKey(mock.TestNamespace, sc.Status.ProjectId+"-group-secret")}: {sc.ObjectKey()},
	}

	assert.Equal(t, reconciler.resourceWatcher.GetWatchedResources(), expected)
}

// TestShardedClusterTLSResourcesWatched verifies that TLS config map and secret are added to the internal
// map that allows to watch them for changes
func TestShardedClusterTLSAndInternalAuthResourcesWatched(t *testing.T) {
	ctx := context.Background()
	sc := test.DefaultClusterBuilder().SetShardCountSpec(1).EnableTLS().SetTLSCA("custom-ca").Build()
	sc.Spec.Security.Authentication.InternalCluster = "x509"
	reconciler, _, clusterClient, _, err := defaultShardedClusterReconciler(ctx, nil, "", "", sc, nil, testBackupEnableDelay, architectures.NonStatic)
	require.NoError(t, err)

	addKubernetesTlsResources(ctx, clusterClient, sc)
	checkReconcileSuccessful(ctx, t, reconciler, sc, clusterClient)
	require.NoError(t, clusterClient.Get(ctx, sc.ObjectKey(), sc))

	expectedWatchedResources := []watch.Object{
		getWatch(sc.Namespace, sc.Name+"-config-cert", watch.Secret),
		getWatch(sc.Namespace, sc.Name+"-config-clusterfile", watch.Secret),
		getWatch(sc.Namespace, sc.Name+"-mongos-cert", watch.Secret),
		getWatch(sc.Namespace, sc.Name+"-mongos-clusterfile", watch.Secret),
		getWatch(sc.Namespace, sc.Name+"-0-cert", watch.Secret),
		getWatch(sc.Namespace, sc.Name+"-0-clusterfile", watch.Secret),
		getWatch(sc.Namespace, "custom-ca", watch.ConfigMap),
		getWatch(sc.Namespace, "my-credentials", watch.Secret),
		getWatch(sc.Namespace, "my-project", watch.ConfigMap),
		getWatch(sc.Namespace, sc.Status.ProjectId+"-group-secret", watch.Secret),
	}

	var actual []watch.Object
	for obj := range reconciler.resourceWatcher.GetWatchedResources() {
		actual = append(actual, obj)
	}

	assert.ElementsMatch(t, expectedWatchedResources, actual)

	// ReconcileMongoDbShardedCluster.publishDeployment - once internal cluster authentication is enabled,
	// it is impossible to turn it off.
	sc.Spec.Security.TLSConfig.Enabled = false
	sc.Spec.Security.Authentication.InternalCluster = ""
	err = clusterClient.Update(ctx, sc)
	assert.NoError(t, err)

	res, err := reconciler.Reconcile(ctx, requestFromObject(sc))
	assert.Equal(t, reconcile.Result{RequeueAfter: 10 * time.Second}, res)
	assert.NoError(t, err)
	assert.Equal(t, map[watch.Object][]types.NamespacedName{
		getWatch(sc.Namespace, "my-credentials", watch.Secret):                    {sc.ObjectKey()},
		getWatch(sc.Namespace, "my-project", watch.ConfigMap):                     {sc.ObjectKey()},
		getWatch(sc.Namespace, sc.Status.ProjectId+"-group-secret", watch.Secret): {sc.ObjectKey()},
	}, reconciler.resourceWatcher.GetWatchedResources())
}

func TestBackupConfiguration_ShardedCluster(t *testing.T) {
	ctx := context.Background()
	sc := mdbv1.NewClusterBuilder().
		SetNamespace(mock.TestNamespace).
		SetConnectionSpec(testConnectionSpec()).
		SetBackup(mdbv1.Backup{
			Mode: "enabled",
		}).
		Build()

	reconciler, _, clusterClient, omConnectionFactory, err := defaultShardedClusterReconciler(ctx, nil, "", "", sc, nil, testBackupEnableDelay, architectures.NonStatic)
	require.NoError(t, err)
	omConnectionFactory.SetPostCreateHook(func(c om.Connection) {
		// 4 because config server + num shards + 1 for entity to represent the sharded cluster itself
		clusterIds := []string{"1", "2", "3", "4"}
		typeNames := []string{"SHARDED_REPLICA_SET", "REPLICA_SET", "REPLICA_SET", "CONFIG_SERVER_REPLICA_SET"}
		for i, clusterId := range clusterIds {
			_, err := c.UpdateBackupConfig(ctx, &backup.Config{
				ClusterId: clusterId,
				Status:    backup.Inactive,
			})

			require.NoError(t, err)

			c.(*om.MockedOmConnection).BackupHostClusters[clusterId] = &backup.HostCluster{
				ClusterName: sc.Name,
				ShardName:   "ShardedCluster",
				TypeName:    typeNames[i],
			}
			c.(*om.MockedOmConnection).CleanHistory()
		}
	})

	assertAllOtherBackupConfigsRemainUntouched := func(t *testing.T) {
		for _, configId := range []string{"2", "3", "4"} {
			config, err := omConnectionFactory.GetConnection().ReadBackupConfig(ctx, configId)
			assert.NoError(t, err)
			// backup status should remain INACTIVE for all non "SHARDED_REPLICA_SET" configs.
			assert.Equal(t, backup.Inactive, config.Status)
		}
	}

	t.Run("Backup can be started", func(t *testing.T) {
		// First reconcile: delay timestamp is set in status, reconcile is requeued
		require.NoError(t, clusterClient.Update(ctx, sc))
		result, err := reconciler.Reconcile(ctx, requestFromObject(sc))
		require.NoError(t, err)
		assert.True(t, result.RequeueAfter > 0, "expected requeue on first reconcile while waiting for backup start delay")

		// Re-fetch sc so its ResourceVersion is current after the status patch
		require.NoError(t, clusterClient.Get(ctx, mock.ObjectKeyFromApiObject(sc), sc))
		assert.Equal(t, status.PhasePending, sc.Status.Phase, "expected CR to be in Pending phase during backup enable delay")
		assert.True(t, strings.Contains(sc.Status.Message, backup.BackupEnableDelayPendingMessage), "expected CR message to contain backup enable delay message")

		// Simulate that the backup start delay (60s, the default) has elapsed.
		// The reconciler overwrites sc.Status from the deployment state configmap before calling
		// applyShardedClusterBackupEnableDelay, so backdating LastTransition in the configmap is sufficient.
		backdatedTime := time.Now().Add(-testBackupEnableDelay - time.Second).Format(time.RFC3339)
		var stateCM corev1.ConfigMap
		require.NoError(t, clusterClient.Get(ctx, kube.ObjectKey(sc.Namespace, sc.Name+"-state"), &stateCM))
		var deploymentState ShardedClusterDeploymentState
		require.NoError(t, json.Unmarshal([]byte(stateCM.Data[stateKey]), &deploymentState))
		deploymentState.Status.LastTransition = backdatedTime
		stateData, err := json.Marshal(deploymentState)
		require.NoError(t, err)
		stateCM.Data[stateKey] = string(stateData)
		require.NoError(t, clusterClient.Update(ctx, &stateCM))

		// Second reconcile: delay has elapsed, backup is configured
		checkReconcileSuccessful(ctx, t, reconciler, sc, clusterClient)

		require.NoError(t, clusterClient.Get(ctx, mock.ObjectKeyFromApiObject(sc), sc))
		require.NotNil(t, sc.Status.BackupStatus, "expected backup status to be set after backup is configured")

		config, err := omConnectionFactory.GetConnection().ReadBackupConfig(ctx, "1")
		assert.NoError(t, err)
		assert.Equal(t, backup.Started, config.Status)
		assert.Equal(t, "1", config.ClusterId)
		assert.Equal(t, "PRIMARY", config.SyncSource)
		assertAllOtherBackupConfigsRemainUntouched(t)
	})

	t.Run("Backup snapshot schedule tests", backupSnapshotScheduleTests(sc, clusterClient, reconciler, omConnectionFactory, "1"))

	t.Run("Backup can be stopped", func(t *testing.T) {
		sc.Spec.Backup.Mode = "disabled"
		err := clusterClient.Update(ctx, sc)
		assert.NoError(t, err)

		checkReconcileSuccessful(ctx, t, reconciler, sc, clusterClient)

		config, err := omConnectionFactory.GetConnection().ReadBackupConfig(ctx, "1")
		assert.NoError(t, err)
		assert.Equal(t, backup.Stopped, config.Status)
		assert.Equal(t, "1", config.ClusterId)
		assert.Equal(t, "PRIMARY", config.SyncSource)
		assertAllOtherBackupConfigsRemainUntouched(t)
	})

	t.Run("Backup can be terminated", func(t *testing.T) {
		sc.Spec.Backup.Mode = "terminated"
		err := clusterClient.Update(ctx, sc)
		assert.NoError(t, err)

		checkReconcileSuccessful(ctx, t, reconciler, sc, clusterClient)

		config, err := omConnectionFactory.GetConnection().ReadBackupConfig(ctx, "1")
		assert.NoError(t, err)
		assert.Equal(t, backup.Terminating, config.Status)
		assert.Equal(t, "1", config.ClusterId)
		assert.Equal(t, "PRIMARY", config.SyncSource)
		assertAllOtherBackupConfigsRemainUntouched(t)
	})
}

func TestBackupConfiguration_ShardedCluster_DelayStateResetWhenBackupDisabledDuringDelay(t *testing.T) {
	ctx := context.Background()
	sc := mdbv1.NewClusterBuilder().
		SetNamespace(mock.TestNamespace).
		SetConnectionSpec(testConnectionSpec()).
		SetBackup(mdbv1.Backup{
			Mode: "enabled",
		}).
		Build()

	reconciler, _, clusterClient, omConnectionFactory, err := defaultShardedClusterReconciler(ctx, nil, "", "", sc, nil, testBackupEnableDelay, architectures.NonStatic)
	require.NoError(t, err)
	omConnectionFactory.SetPostCreateHook(func(c om.Connection) {
		clusterIds := []string{"1", "2", "3", "4"}
		typeNames := []string{"SHARDED_REPLICA_SET", "REPLICA_SET", "REPLICA_SET", "CONFIG_SERVER_REPLICA_SET"}
		for i, clusterId := range clusterIds {
			_, err := c.UpdateBackupConfig(ctx, &backup.Config{
				ClusterId: clusterId,
				Status:    backup.Inactive,
			})

			require.NoError(t, err)
			c.(*om.MockedOmConnection).BackupHostClusters[clusterId] = &backup.HostCluster{
				ClusterName: sc.Name,
				ShardName:   "ShardedCluster",
				TypeName:    typeNames[i],
			}
			c.(*om.MockedOmConnection).CleanHistory()
		}
	})

	// First reconcile: delay is pending, CR enters Pending phase with delay message.
	require.NoError(t, clusterClient.Update(ctx, sc))
	result, err := reconciler.Reconcile(ctx, requestFromObject(sc))
	require.NoError(t, err)
	assert.True(t, result.RequeueAfter > 0, "expected requeue while waiting for backup start delay")

	require.NoError(t, clusterClient.Get(ctx, mock.ObjectKeyFromApiObject(sc), sc))
	assert.Equal(t, status.PhasePending, sc.Status.Phase, "expected CR to be Pending during delay")
	assert.True(t, strings.Contains(sc.Status.Message, backup.BackupEnableDelayPendingMessage), "expected delay message to be set")

	// User disables backup while delay is still pending.
	sc.Spec.Backup.Mode = "disabled"
	checkReconcileSuccessful(ctx, t, reconciler, sc, clusterClient)

	require.NoError(t, clusterClient.Get(ctx, mock.ObjectKeyFromApiObject(sc), sc))
	assert.NotEqual(t, backup.BackupEnableDelayPendingMessage, sc.Status.Message, "expected delay message to be cleared when backup is disabled during delay")
}

func TestBackupConfiguration_ShardedCluster_NegativeDelay(t *testing.T) {
	ctx := context.Background()
	sc := mdbv1.NewClusterBuilder().
		SetNamespace(mock.TestNamespace).
		SetConnectionSpec(testConnectionSpec()).
		SetBackup(mdbv1.Backup{
			Mode: "enabled",
		}).
		Build()

	reconciler, _, kubeClient, omConnectionFactory, err := defaultShardedClusterReconciler(ctx, nil, "", "", sc, nil, testNoBackupEnableDelay, architectures.NonStatic)
	require.NoError(t, err)

	omConnectionFactory.SetPostCreateHook(func(c om.Connection) {
		clusterIds := []string{"1", "2", "3", "4"}
		typeNames := []string{"SHARDED_REPLICA_SET", "REPLICA_SET", "REPLICA_SET", "CONFIG_SERVER_REPLICA_SET"}
		for i, clusterId := range clusterIds {
			_, err := c.UpdateBackupConfig(ctx, &backup.Config{
				ClusterId: clusterId,
				Status:    backup.Inactive,
			})

			require.NoError(t, err)
			c.(*om.MockedOmConnection).BackupHostClusters[clusterId] = &backup.HostCluster{
				ClusterName: sc.Name,
				ShardName:   "ShardedCluster",
				TypeName:    typeNames[i],
			}
			c.(*om.MockedOmConnection).CleanHistory()
		}
	})

	// With a negative delay, backup should be enabled immediately on the first reconcile with no requeue.
	checkReconcileSuccessful(ctx, t, reconciler, sc, kubeClient)

	config, err := omConnectionFactory.GetConnection().ReadBackupConfig(ctx, "1")
	require.NoError(t, err)
	assert.Equal(t, backup.Started, config.Status)
}

// createShardedClusterTLSSecretsFromCustomCerts creates and populates all the required
// secrets required to enabled TLS with custom certs for all sharded cluster components.
func createShardedClusterTLSSecretsFromCustomCerts(ctx context.Context, sc *mdbv1.MongoDB, prefix string, client kubernetesClient.Client) {
	mongosSecret := secret.Builder().
		SetName(fmt.Sprintf("%s-%s-cert", prefix, sc.MongosRsName())).
		SetNamespace(sc.Namespace).SetDataType(corev1.SecretTypeTLS).
		Build()

	mongosSecret.Data["tls.crt"], mongosSecret.Data["tls.key"] = createMockCertAndKeyBytes()

	err := client.CreateSecret(ctx, mongosSecret)
	if err != nil {
		panic(err)
	}

	configSrvSecret := secret.Builder().
		SetName(fmt.Sprintf("%s-%s-cert", prefix, sc.ConfigRsName())).
		SetNamespace(sc.Namespace).SetDataType(corev1.SecretTypeTLS).
		Build()

	configSrvSecret.Data["tls.crt"], configSrvSecret.Data["tls.key"] = createMockCertAndKeyBytes()

	err = client.CreateSecret(ctx, configSrvSecret)
	if err != nil {
		panic(err)
	}

	for i := 0; i < sc.Spec.ShardCount; i++ {
		shardSecret := secret.Builder().
			SetName(fmt.Sprintf("%s-%s-cert", prefix, sc.ShardName(i))).
			SetNamespace(sc.Namespace).SetDataType(corev1.SecretTypeTLS).
			Build()

		shardSecret.Data["tls.crt"], shardSecret.Data["tls.key"] = createMockCertAndKeyBytes()

		err = client.CreateSecret(ctx, shardSecret)
		if err != nil {
			panic(err)
		}
	}
}

func TestTlsConfigPrefix_ForShardedCluster(t *testing.T) {
	ctx := context.Background()
	sc := test.DefaultClusterBuilder().
		SetTLSConfig(mdbv1.TLSConfig{
			Enabled: false,
		}).
		Build()

	reconciler, _, clusterClient, _, err := defaultShardedClusterReconciler(ctx, nil, "", "", sc, nil, testBackupEnableDelay, architectures.NonStatic)
	require.NoError(t, err)

	createShardedClusterTLSSecretsFromCustomCerts(ctx, sc, "my-prefix", clusterClient)

	checkReconcileSuccessful(ctx, t, reconciler, sc, clusterClient)
}

func TestShardSpecificPodSpec(t *testing.T) {
	ctx := context.Background()
	shardPodSpec := corev1.PodSpec{
		NodeName: "some-node-name",
		Hostname: "some-host-name",
		Containers: []corev1.Container{{
			Name:  "my-custom-container-sc",
			Image: "my-custom-image",
			VolumeMounts: []corev1.VolumeMount{{
				Name: "my-volume-mount",
			}},
		}},
		RestartPolicy: corev1.RestartPolicyAlways,
	}

	shard0PodSpec := corev1.PodSpec{
		NodeName: "shard0-node-name",
		Containers: []corev1.Container{{
			Name:  "shard0-container",
			Image: "shard0-custom-image",
			VolumeMounts: []corev1.VolumeMount{{
				Name: "shard0-volume-mount",
			}},
		}},
		RestartPolicy: corev1.RestartPolicyAlways,
	}

	sc := test.DefaultClusterBuilder().SetName("shard-specific-pod-spec").EnableTLS().SetTLSCA("custom-ca").
		SetShardPodSpec(corev1.PodTemplateSpec{
			Spec: shardPodSpec,
		}).SetShardSpecificPodSpecTemplate([]corev1.PodTemplateSpec{
		{
			Spec: shard0PodSpec,
		},
	}).Build()

	reconciler, _, clusterClient, _, err := defaultShardedClusterReconciler(ctx, nil, "", "", sc, nil, testBackupEnableDelay, architectures.NonStatic)
	require.NoError(t, err)
	addKubernetesTlsResources(ctx, clusterClient, sc)
	checkReconcileSuccessful(ctx, t, reconciler, sc, clusterClient)

	// read the statefulsets from the cluster
	statefulSetSc0, err := clusterClient.GetStatefulSet(ctx, kube.ObjectKey(mock.TestNamespace, "shard-specific-pod-spec-0"))
	assert.NoError(t, err)
	statefulSetSc1, err := clusterClient.GetStatefulSet(ctx, kube.ObjectKey(mock.TestNamespace, "shard-specific-pod-spec-1"))
	assert.NoError(t, err)

	// shard0 should have the override
	assertPodSpecSts(t, &statefulSetSc0, shard0PodSpec.NodeName, shard0PodSpec.Hostname, shard0PodSpec.RestartPolicy, architectures.NonStatic)

	// shard1 should have the common one
	assertPodSpecSts(t, &statefulSetSc1, shardPodSpec.NodeName, shardPodSpec.Hostname, shardPodSpec.RestartPolicy, architectures.NonStatic)
}

// TestShardedClusterStatefulSetStatus checks that on first deployment the pending StatefulSets are reported component
// by component, in the order config servers, shards, mongos.
func TestShardedClusterStatefulSetStatus(t *testing.T) {
	ctx := context.Background()
	sc := test.DefaultClusterBuilder().Build()
	// the default builder seeds the sizes of an existing deployment, which skips the first deployment path
	sc.Status = mdbv1.MongoDbStatus{}

	omConnectionFactory := om.NewDefaultCachedOMConnectionFactory()
	ready := map[string]bool{}
	kubeClient := newStatefulSetReadinessClient(omConnectionFactory, ready, append(mock.GetDefaultResources(), sc)...)
	reconciler, _, err := newShardedClusterReconcilerFromResource(ctx, nil, "", "", sc, nil, kubeClient, omConnectionFactory, testBackupEnableDelay, architectures.NonStatic)
	require.NoError(t, err)

	steps := [][]status.ResourceNotReady{
		{statefulSetNotReady(sc.Name+"-config", sc.Spec.ConfigServerCount)},
		{statefulSetNotReady(sc.Name+"-0", sc.Spec.MongodsPerShardCount)},
		{statefulSetNotReady(sc.Name+"-1", sc.Spec.MongodsPerShardCount)},
		{statefulSetNotReady(sc.Name+"-mongos", sc.Spec.MongosCount)},
	}
	checkStatefulSetStatusInSteps(ctx, t, reconciler, sc, kubeClient, ready, steps)
}

// newStatefulSetReadinessClient returns a fake client on which a StatefulSet reports ready only once its name is in ready.
func newStatefulSetReadinessClient(omConnectionFactory *om.CachedOMConnectionFactory, ready map[string]bool, objects ...client.Object) kubernetesClient.Client {
	return kubernetesClient.NewClient(mock.NewEmptyFakeClientBuilder().WithObjects(objects...).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			return mock.GetFakeClientInterceptorGetFunc(omConnectionFactory, ready[key.Name], true)(ctx, c, key, obj, opts...)
		},
	}).Build())
}

func statefulSetNotReady(name string, members int) status.ResourceNotReady {
	return status.ResourceNotReady{
		Kind:    status.StatefulsetKind,
		Name:    name,
		Message: fmt.Sprintf("Not all the Pods are ready (wanted: %d, updated: 0, ready: 0, current: 0)", members),
	}
}

// checkStatefulSetStatusInSteps reconciles once per step, expecting exactly the StatefulSets of the step to be reported
// not ready, and marks them ready afterwards. Once all steps are done the resource must reach Running.
func checkStatefulSetStatusInSteps(ctx context.Context, t *testing.T, reconciler *ReconcileMongoDbShardedCluster, sc *mdbv1.MongoDB, kubeClient kubernetesClient.Client, ready map[string]bool, steps [][]status.ResourceNotReady) {
	for _, expected := range steps {
		result, err := reconciler.Reconcile(ctx, requestFromObject(sc))
		require.NoError(t, err)
		assert.Positive(t, result.RequeueAfter)
		require.NoError(t, kubeClient.Get(ctx, kube.ObjectKeyFromApiObject(sc), sc))
		assert.Equal(t, status.PhasePending, sc.Status.Phase)
		assert.ElementsMatch(t, expected, sc.Status.ResourcesNotReady)
		for _, resource := range expected {
			ready[resource.Name] = true
		}
	}

	checkReconcileSuccessful(ctx, t, reconciler, sc, kubeClient)
	assert.Empty(t, sc.Status.ResourcesNotReady)
}

func TestShardedClusterAgentVersionMapping(t *testing.T) {
	ctx := context.Background()
	defaultResource := test.DefaultClusterBuilder().Build()
	// Go couldn't infer correctly that *ReconcileMongoDbShardedCluster implemented *reconciler.Reconciler interface
	// without this anonymous function
	reconcilerFactory := func(sc *mdbv1.MongoDB, arch architectures.DefaultArchitecture) (reconcile.Reconciler, kubernetesClient.Client) {
		reconciler, _, mockClient, _, err := defaultShardedClusterReconciler(ctx, nil, "", "", sc, nil, testBackupEnableDelay, arch)
		require.NoError(t, err)
		return reconciler, mockClient
	}

	defaultResources := testReconciliationResources{
		Resource:          defaultResource,
		ReconcilerFactory: reconcilerFactory,
	}

	containers := []corev1.Container{{Name: util.AgentContainerName, Image: "foo"}}
	podTemplate := corev1.PodTemplateSpec{
		Spec: corev1.PodSpec{
			Containers: containers,
		},
	}

	// Override each sts of the sharded cluster
	overridenResource := test.DefaultClusterBuilder().SetMongosPodSpecTemplate(podTemplate).SetPodConfigSvrSpecTemplate(podTemplate).SetShardPodSpec(podTemplate).Build()
	overridenResources := testReconciliationResources{
		Resource:          overridenResource,
		ReconcilerFactory: reconcilerFactory,
	}

	agentVersionMappingTest(ctx, t, defaultResources, overridenResources)
}

func assertPodSpecSts(t *testing.T, sts *appsv1.StatefulSet, nodeName, hostName string, restartPolicy corev1.RestartPolicy, defaultArchitecture architectures.DefaultArchitecture) {
	podSpecTemplate := sts.Spec.Template.Spec
	// ensure values were passed to the stateful set
	assert.Equal(t, nodeName, podSpecTemplate.NodeName)
	assert.Equal(t, hostName, podSpecTemplate.Hostname)
	assert.Equal(t, restartPolicy, podSpecTemplate.RestartPolicy)

	if architectures.IsRunningStaticArchitecture(nil, defaultArchitecture) {
		assert.Equal(t, util.AgentContainerName, podSpecTemplate.Containers[0].Name, "Agent container should be first alphabetically")
	} else {
		assert.Equal(t, util.DatabaseContainerName, podSpecTemplate.Containers[0].Name, "Database container should always be first")
		assert.True(t, statefulset.VolumeMountWithNameExists(podSpecTemplate.Containers[0].VolumeMounts, construct.PvcNameDatabaseScripts))
	}
}

// createLegacyDeploymentFromShardedCluster builds a deployment with bare process names (no k8s/ prefix)
// to simulate a pre-migration legacy OM deployment for use in legacy-naming tests.
func createLegacyDeploymentFromShardedCluster(t *testing.T, updatable v1.CustomResourceReadWriter) om.Deployment {
	sh := updatable.(*mdbv1.MongoDB)
	kubeClient, _ := mock.NewDefaultFakeClient(sh)
	shardSpec, memberCluster := createShardSpecAndDefaultCluster(kubeClient, sh)

	shards := make([]om.ReplicaSetWithProcesses, sh.Spec.ShardCount)
	for i := 0; i < sh.Spec.ShardCount; i++ {
		shardOptions := construct.ShardOptions(i, shardSpec, memberCluster.Name,
			Replicas(sh.Spec.MongodsPerShardCount),
			construct.GetPodEnvOptions(),
		)
		shardSts := construct.DatabaseStatefulSet(*sh, shardOptions, zap.S())
		hostnames, names := dns.GetDnsForStatefulSet(shardSts, sh.Spec.GetClusterDomain(), nil)
		processes := make([]om.Process, len(hostnames))
		for idx, hostname := range hostnames {
			processes[idx] = om.NewMongodProcess(names[idx], hostname, "fake-mongoDBImage", false, sh.Spec.ShardSpec.GetAdditionalMongodConfig(), &sh.Spec, "", sh.Annotations, sh.CalculateFeatureCompatibilityVersion(), architectures.NonStatic)
		}
		shards[i], _ = buildReplicaSetFromProcesses(shardSts.Name, processes, sh, sh.Spec.GetMemberOptions(), om.NewDeployment())
	}

	desiredMongosConfig := createMongosSpec(sh)
	mongosOptions := construct.MongosOptions(desiredMongosConfig, memberCluster.Name, Replicas(sh.Spec.MongosCount), construct.GetPodEnvOptions())
	mongosSts := construct.DatabaseStatefulSet(*sh, mongosOptions, zap.S())
	hostnames, names := dns.GetDnsForStatefulSet(mongosSts, sh.Spec.GetClusterDomain(), nil)
	mongosProcesses := make([]om.Process, len(hostnames))
	for idx, hostname := range hostnames {
		mongosProcesses[idx] = om.NewMongosProcess(names[idx], hostname, "fake-mongoDBImage", false, sh.Spec.MongosSpec.GetAdditionalMongodConfig(), sh.GetSpec(), util.PEMKeyFilePathInContainer, sh.Annotations, sh.CalculateFeatureCompatibilityVersion(), architectures.NonStatic)
	}

	desiredConfigSrvConfig := createConfigSrvSpec(sh)
	configServerOptions := construct.ConfigServerOptions(desiredConfigSrvConfig, memberCluster.Name, Replicas(sh.Spec.ConfigServerCount), construct.GetPodEnvOptions())
	configSvrSts := construct.DatabaseStatefulSet(*sh, configServerOptions, zap.S())
	hostnames, names = dns.GetDnsForStatefulSet(configSvrSts, sh.Spec.GetClusterDomain(), nil)
	configProcesses := make([]om.Process, len(hostnames))
	for idx, hostname := range hostnames {
		configProcesses[idx] = om.NewMongodProcess(names[idx], hostname, "fake-mongoDBImage", false, sh.Spec.ConfigSrvSpec.GetAdditionalMongodConfig(), &sh.Spec, "", sh.Annotations, sh.CalculateFeatureCompatibilityVersion(), architectures.NonStatic)
	}
	configRs, _ := buildReplicaSetFromProcesses(configSvrSts.Name, configProcesses, sh, sh.Spec.GetMemberOptions(), om.NewDeployment())

	d := om.NewDeployment()
	_, err := d.MergeShardedCluster(om.DeploymentShardedClusterMergeOptions{
		Name:            sh.Name,
		MongosProcesses: mongosProcesses,
		ConfigServerRs:  configRs,
		Shards:          shards,
		Finalizing:      false,
	})
	assert.NoError(t, err)
	d.ConfigureMonitoringAndBackup(zap.S(), sh.Spec.GetSecurity().IsTLSEnabled(), util.CAFilePathInContainer)
	return d
}

func createMongosProcesses(mongoDBImage string, forceEnterprise bool, set appsv1.StatefulSet, mdb *mdbv1.MongoDB, certificateFilePath string) []om.Process {
	hostnames, names := dns.GetDnsForStatefulSet(set, mdb.Spec.GetClusterDomain(), nil)
	processes := make([]om.Process, len(hostnames))

	for idx, hostname := range hostnames {
		processes[idx] = om.NewMongosProcess(process.PodNameToProcessName(names[idx], mdb.Namespace), hostname, mongoDBImage, forceEnterprise, mdb.Spec.MongosSpec.GetAdditionalMongodConfig(), mdb.GetSpec(), certificateFilePath, mdb.Annotations, mdb.CalculateFeatureCompatibilityVersion(), architectures.NonStatic)
	}

	return processes
}

func createDeploymentFromShardedCluster(t *testing.T, updatable v1.CustomResourceReadWriter) om.Deployment {
	sh := updatable.(*mdbv1.MongoDB)

	shards := make([]om.ReplicaSetWithProcesses, sh.Spec.ShardCount)
	kubeClient, _ := mock.NewDefaultFakeClient(sh)
	shardSpec, memberCluster := createShardSpecAndDefaultCluster(kubeClient, sh)

	for i := 0; i < sh.Spec.ShardCount; i++ {
		shardOptions := construct.ShardOptions(i, shardSpec, memberCluster.Name,
			Replicas(sh.Spec.MongodsPerShardCount),
			construct.GetPodEnvOptions(),
		)
		shardSts := construct.DatabaseStatefulSet(*sh, shardOptions, zap.S())
		shards[i], _ = buildReplicaSetFromProcesses(shardSts.Name, createShardProcesses("fake-mongoDBImage", false, shardSts, sh, "", architectures.NonStatic), sh, sh.Spec.GetMemberOptions(), om.NewDeployment())
	}

	desiredMongosConfig := createMongosSpec(sh)
	mongosOptions := construct.MongosOptions(
		desiredMongosConfig,
		memberCluster.Name,
		Replicas(sh.Spec.MongosCount),
		construct.GetPodEnvOptions(),
	)
	mongosSts := construct.DatabaseStatefulSet(*sh, mongosOptions, zap.S())
	mongosProcesses := createMongosProcesses("fake-mongoDBImage", false, mongosSts, sh, util.PEMKeyFilePathInContainer)

	desiredConfigSrvConfig := createConfigSrvSpec(sh)
	configServerOptions := construct.ConfigServerOptions(
		desiredConfigSrvConfig,
		memberCluster.Name,
		Replicas(sh.Spec.ConfigServerCount),
		construct.GetPodEnvOptions(),
	)
	configSvrSts := construct.DatabaseStatefulSet(*sh, configServerOptions, zap.S())
	configRs, _ := buildReplicaSetFromProcesses(configSvrSts.Name, createConfigSrvProcesses("fake-mongoDBImage", false, configSvrSts, sh, "", architectures.NonStatic), sh, sh.Spec.GetMemberOptions(), om.NewDeployment())

	d := om.NewDeployment()
	_, err := d.MergeShardedCluster(om.DeploymentShardedClusterMergeOptions{
		Name:            sh.Name,
		MongosProcesses: mongosProcesses,
		ConfigServerRs:  configRs,
		Shards:          shards,
		Finalizing:      false,
	})
	assert.NoError(t, err)
	d.ConfigureMonitoringAndBackup(zap.S(), sh.Spec.GetSecurity().IsTLSEnabled(), util.CAFilePathInContainer)
	return d
}

func defaultShardedClusterReconcilerWithConnectionFactory(ctx context.Context, imageUrls images.ImageUrls, initDatabaseNonStaticImageVersion, databaseNonStaticImageVersion string, sc *mdbv1.MongoDB, globalMemberClustersMap map[string]client.Client, backupEnableDelay time.Duration, arch architectures.DefaultArchitecture, omConnectionFactory *om.CachedOMConnectionFactory) (*ReconcileMongoDbShardedCluster, *ShardedClusterReconcileHelper, kubernetesClient.Client, *om.CachedOMConnectionFactory, error) {
	kubeClient := mock.NewDefaultFakeClientWithOMConnectionFactory(omConnectionFactory, sc)
	r, reconcileHelper, err := newShardedClusterReconcilerFromResource(ctx, imageUrls, initDatabaseNonStaticImageVersion, databaseNonStaticImageVersion, sc, globalMemberClustersMap, kubeClient, omConnectionFactory, backupEnableDelay, arch)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	return r, reconcileHelper, kubeClient, omConnectionFactory, nil
}

func defaultShardedClusterReconciler(ctx context.Context, imageUrls images.ImageUrls, initDatabaseNonStaticImageVersion, databaseNonStaticImageVersion string, sc *mdbv1.MongoDB, globalMemberClustersMap map[string]client.Client, backupEnableDelay time.Duration, arch architectures.DefaultArchitecture) (*ReconcileMongoDbShardedCluster, *ShardedClusterReconcileHelper, kubernetesClient.Client, *om.CachedOMConnectionFactory, error) {
	return defaultShardedClusterReconcilerWithConnectionFactory(ctx, imageUrls, initDatabaseNonStaticImageVersion, databaseNonStaticImageVersion, sc, globalMemberClustersMap, backupEnableDelay, arch, om.NewCachedOMConnectionFactory(om.NewEmptyMockedOmConnection))
}

func newShardedClusterReconcilerFromResource(ctx context.Context, imageUrls images.ImageUrls, initDatabaseNonStaticImageVersion, databaseNonStaticImageVersion string, sc *mdbv1.MongoDB, globalMemberClustersMap map[string]client.Client, kubeClient kubernetesClient.Client, omConnectionFactory *om.CachedOMConnectionFactory, backupEnableDelay time.Duration, arch architectures.DefaultArchitecture) (*ReconcileMongoDbShardedCluster, *ShardedClusterReconcileHelper, error) {
	r := newShardedClusterReconciler(ctx, kubeClient, imageUrls, initDatabaseNonStaticImageVersion, databaseNonStaticImageVersion, false, false, false, "", arch, architectures.ImageTypeUBI9, globalMemberClustersMap, omConnectionFactory.GetConnectionFunc, backupEnableDelay, nil, certs.CertManagerReadiness{})
	reconcileHelper, err := NewShardedClusterReconcilerHelper(ctx, r.ReconcileCommonController, imageUrls, initDatabaseNonStaticImageVersion, databaseNonStaticImageVersion, false, false, false, "", arch, r.defaultImageType, sc, globalMemberClustersMap, omConnectionFactory.GetConnectionFunc, zap.S(), backupEnableDelay, certs.CertManagerReadiness{})
	if err != nil {
		return nil, nil, err
	}
	if err := kubeClient.Get(ctx, kube.ObjectKeyFromApiObject(sc), sc); err != nil {
		return nil, nil, err
	}
	return r, reconcileHelper, nil
}

// vmShardReplicaSet builds the single-shard replica set shared by the migration fixtures: one
// external VM process named "vm-shard-0", optionally carrying additional mongod config (e.g. the
// search setParameters the operator writes when search is attached).
func vmShardReplicaSet(t *testing.T, sc *mdbv1.MongoDB, additional *mdbv1.AdditionalMongodConfig) om.ReplicaSetWithProcesses {
	t.Helper()
	spec := &mdbv1.MongoDbSpec{DbCommonSpec: mdbv1.DbCommonSpec{Version: sc.Spec.Version}}
	vmProcess := om.NewMongodProcess(
		"vm-shard-0", "vm-shard-0.example.com", "fake-image", false,
		additional, spec, "", nil, "", architectures.NonStatic,
	)
	shardRs, err := buildReplicaSetFromProcesses(sc.ShardACRsName(0), []om.Process{vmProcess}, sc, nil, om.NewDeployment())
	require.NoError(t, err)
	return shardRs
}

// mergeShardedDeployment assembles the deployment parts the way the migration fixtures seed the
// mock OM, keeping MergeShardedCluster options and monitoring/backup configuration in one place.
func mergeShardedDeployment(t *testing.T, sc *mdbv1.MongoDB, mongosProcesses []om.Process, configRs om.ReplicaSetWithProcesses, shardRs om.ReplicaSetWithProcesses) om.Deployment {
	t.Helper()
	d := om.NewDeployment()
	_, err := d.MergeShardedCluster(om.DeploymentShardedClusterMergeOptions{
		Name:            sc.Name,
		MongosProcesses: mongosProcesses,
		ConfigServerRs:  configRs,
		Shards:          []om.ReplicaSetWithProcesses{shardRs},
		Finalizing:      false,
	})
	require.NoError(t, err)
	d.ConfigureMonitoringAndBackup(zap.S(), sc.Spec.GetSecurity().IsTLSEnabled(), util.CAFilePathInContainer)
	return d
}

// vmShardProcessWithSearchSetParameters returns a full sharded-cluster deployment (mongos, config
// server and a single shard) whose only shard member is an external VM process, optionally
// carrying the mongod setParameters the operator writes when search is attached.
func vmShardProcessWithSearchSetParameters(t *testing.T, sc *mdbv1.MongoDB, withSearch bool) om.Deployment {
	t.Helper()
	additional := &mdbv1.AdditionalMongodConfig{}
	if withSearch {
		additional = mdbv1.NewAdditionalMongodConfig("setParameter", map[string]any{
			"mongotHost":                       "sc-search-0-sc-0-0.sc-search-0-sc-0-svc.my-namespace.svc.cluster.local:27028",
			"searchIndexManagementHostAndPort": "sc-search-0-sc-0-0.sc-search-0-sc-0-svc.my-namespace.svc.cluster.local:27028",
		})
	}
	shardRs := vmShardReplicaSet(t, sc, additional)

	desiredMongosConfig := createMongosSpec(sc)
	mongosOptions := construct.MongosOptions(desiredMongosConfig, multicluster.LegacyCentralClusterName, Replicas(sc.Spec.MongosCount), construct.GetPodEnvOptions())
	mongosSts := construct.DatabaseStatefulSet(*sc, mongosOptions, zap.S())
	hostnames, names := dns.GetDnsForStatefulSet(mongosSts, sc.Spec.GetClusterDomain(), nil)
	mongosProcesses := make([]om.Process, len(hostnames))
	for idx, hostname := range hostnames {
		mongosProcesses[idx] = om.NewMongosProcess(names[idx], hostname, "fake-mongoDBImage", false, sc.Spec.MongosSpec.GetAdditionalMongodConfig(), sc.GetSpec(), util.PEMKeyFilePathInContainer, sc.Annotations, sc.CalculateFeatureCompatibilityVersion(), architectures.NonStatic)
	}

	desiredConfigSrvConfig := createConfigSrvSpec(sc)
	configServerOptions := construct.ConfigServerOptions(desiredConfigSrvConfig, multicluster.LegacyCentralClusterName, Replicas(sc.Spec.ConfigServerCount), construct.GetPodEnvOptions())
	configSvrSts := construct.DatabaseStatefulSet(*sc, configServerOptions, zap.S())
	hostnames, names = dns.GetDnsForStatefulSet(configSvrSts, sc.Spec.GetClusterDomain(), nil)
	configProcesses := make([]om.Process, len(hostnames))
	for idx, hostname := range hostnames {
		configProcesses[idx] = om.NewMongodProcess(names[idx], hostname, "fake-mongoDBImage", false, sc.Spec.ConfigSrvSpec.GetAdditionalMongodConfig(), &sc.Spec, "", sc.Annotations, sc.CalculateFeatureCompatibilityVersion(), architectures.NonStatic)
	}
	configRs, err := buildReplicaSetFromProcesses(configSvrSts.Name, configProcesses, sc, sc.Spec.GetMemberOptions(), om.NewDeployment())
	require.NoError(t, err)

	return mergeShardedDeployment(t, sc, mongosProcesses, configRs, shardRs)
}

// newShardedClusterWithExternalMember builds a sharded MongoDB with a single shard whose AC
// replica set name ("vm-shard-0") differs from its K8s shard name ("<name>-0"), mirroring what
// migrate-to-mck emits via shardNameOverrides, plus the corresponding external mongod member.
func newShardedClusterWithExternalMember(name string) *mdbv1.MongoDB {
	sc := test.DefaultClusterBuilder().
		SetName(name).
		SetVersion("8.2.0").
		SetShardCountSpec(1).
		SetShardCountStatus(1).
		SetMongodsPerShardCountSpec(0).
		SetMongodsPerShardCountStatus(0).
		Build()
	sc.Spec.ShardNameOverrides = []mdbv1.ShardNameOverride{
		{ShardName: sc.ShardName(0), ShardId: "vm-shard-0", ReplicaSetName: "vm-shard-0"},
	}
	sc.Spec.ExternalMembers = []mdbv1.ExternalMember{
		{ProcessName: "vm-shard-0", Hostname: "vm-shard-0.example.com:27017", Type: "mongod", ReplicaSetName: "vm-shard-0"},
	}
	return sc
}

func TestShardedMigration_ProceedsWhenVMProcessHasSearchConfig(t *testing.T) {
	ctx := context.Background()
	sc := newShardedClusterWithExternalMember("search-on-vm-sc")

	reconciler, _, kubeClient, omConnectionFactory, err := defaultShardedClusterReconciler(ctx, nil, "", "", sc, nil, testBackupEnableDelay, architectures.NonStatic)
	require.NoError(t, err)
	omConnectionFactory.SetPostCreateHook(func(conn om.Connection) {
		_, _ = conn.(*om.MockedOmConnection).UpdateDeployment(ctx, vmShardProcessWithSearchSetParameters(t, sc, true))
	})

	// Search setParameters on the external (VM) shard process do not hold the migration back: the
	// MongoDBSearch keeps its external source and its host seeds are maintained by the user.
	checkReconcileSuccessful(ctx, t, reconciler, sc, kubeClient)
}

// vmDeploymentWithExternalConfigAndShard seeds the mock OM with a sharded cluster whose config
// server and single shard consist of one external (VM) member each, plus one VM mongos.
func vmDeploymentWithExternalConfigAndShard(t *testing.T, sc *mdbv1.MongoDB) om.Deployment {
	t.Helper()
	spec := &mdbv1.MongoDbSpec{DbCommonSpec: mdbv1.DbCommonSpec{Version: sc.Spec.Version}}
	additional := &mdbv1.AdditionalMongodConfig{}

	vmConfigProcess := om.NewMongodProcess("vm-config-0", "vm-config-0.example.com", "fake-image", false, additional, spec, "", nil, "", architectures.NonStatic)
	configRs, err := buildReplicaSetFromProcesses(sc.ConfigACRsName(), []om.Process{vmConfigProcess}, sc, nil, om.NewDeployment())
	require.NoError(t, err)

	vmMongosProcess := om.NewMongosProcess("vm-mongos-0", "vm-mongos-0.example.com", "fake-image", false, additional, spec, "", sc.Annotations, sc.CalculateFeatureCompatibilityVersion(), architectures.NonStatic)

	return mergeShardedDeployment(t, sc, []om.Process{vmMongosProcess}, configRs, vmShardReplicaSet(t, sc, additional))
}

// TestShardedMigration_ScalesUpOneMemberAtATime_FromZero verifies that scaling a component from
// zero Kubernetes members while external members are present grows the replica set by one member
// per reconciliation instead of jumping straight to the target count. Adding all members at once
// makes Ops Manager reject the automation config with "Cannot add/remove multiple voting members
// of a replica set at once" (HELP-100454), because the replica set already exists on the external
// members and is not being created.
func TestShardedMigration_ScalesUpOneMemberAtATime_FromZero(t *testing.T) {
	ctx := context.Background()
	sc := test.DefaultClusterBuilder().
		SetName("sc-migration").
		SetVersion("8.2.0").
		SetShardCountSpec(1).
		SetShardCountStatus(1).
		SetMongodsPerShardCountSpec(0).
		SetMongodsPerShardCountStatus(0).
		SetConfigServerCountSpec(0).
		SetConfigServerCountStatus(0).
		SetMongosCountSpec(1).
		SetMongosCountStatus(1).
		Build()
	sc.Spec.ExternalMembers = []mdbv1.ExternalMember{
		{ProcessName: "vm-config-0", Hostname: "vm-config-0.example.com:27017", Type: "mongod", ReplicaSetName: sc.ConfigACRsName()},
		{ProcessName: "vm-shard-0", Hostname: "vm-shard-0.example.com:27017", Type: "mongod", ReplicaSetName: sc.ShardACRsName(0)},
	}

	reconciler, _, kubeClient, omConnectionFactory, err := defaultShardedClusterReconciler(ctx, nil, "", "", sc, nil, testBackupEnableDelay, architectures.NonStatic)
	require.NoError(t, err)
	omConnectionFactory.SetPostCreateHook(func(conn om.Connection) {
		_, err := conn.(*om.MockedOmConnection).UpdateDeployment(ctx, vmDeploymentWithExternalConfigAndShard(t, sc))
		require.NoError(t, err)
	})

	// The VM-only import (all Kubernetes counts at 0) reconciles to Running.
	checkReconcileSuccessful(ctx, t, reconciler, sc, kubeClient)

	// The customer edit from HELP-100454: configServerCount 0 -> 3 with all members voting.
	votes, priority := 1, "1"
	sc.Spec.ConfigServerCount = 3
	sc.Spec.MemberConfig = []automationconfig.MemberOptions{
		{Votes: &votes, Priority: &priority},
		{Votes: &votes, Priority: &priority},
		{Votes: &votes, Priority: &priority},
	}
	require.NoError(t, kubeClient.Update(ctx, sc))

	configRsName := sc.ConfigACRsName()
	for expectedK8sMembers := 1; expectedK8sMembers <= 3; expectedK8sMembers++ {
		res, err := reconciler.Reconcile(ctx, requestFromObject(sc))
		require.NoError(t, err)
		if expectedK8sMembers < 3 {
			assert.Equal(t, time.Duration(10000000000), res.RequeueAfter, "expected requeue while scaling to member %d", expectedK8sMembers)
		} else {
			ok, _ := workflow.OK().ReconcileResult()
			assert.Equal(t, ok, res)
		}

		// The config server replica set must gain exactly one member per reconciliation: the single
		// external VM member plus expectedK8sMembers Kubernetes ones, never more.
		deployment, err := omConnectionFactory.GetConnection().ReadDeployment(ctx)
		require.NoError(t, err)
		assert.Len(t, deployment.GetReplicaSetByName(configRsName).Members(), 1+expectedK8sMembers)

		require.NoError(t, kubeClient.Get(ctx, sc.ObjectKey(), sc))
	}
}

func computeSingleClusterShardOverridesFromDistribution(shardOverridesDistribution map[string]int) []mdbv1.ShardOverride {
	var shardOverrides []mdbv1.ShardOverride

	// This will create shard overrides for shards references by shardNames, shardCount can be greater than the length
	// of the map
	for shardName, memberCount := range shardOverridesDistribution {
		// Construct the ShardOverride for that shard
		shardOverride := mdbv1.ShardOverride{
			ShardNames: []string{shardName},
			Members:    new(memberCount),
		}

		// Append the constructed ShardOverride to the shardOverrides slice
		shardOverrides = append(shardOverrides, shardOverride)
	}
	return shardOverrides
}

type SingleClusterShardedScalingTestCase struct {
	name         string
	scalingSteps []SingleClusterShardedScalingStep
}

type SingleClusterShardedScalingStep struct {
	name                      string
	shardCount                int
	mongodsPerShardCount      int
	shardOverrides            map[string]int
	expectedShardDistribution []int
}

// This scaling test simulates multiple reconciliation loops until the reconciliation succeeds.
// We add hostnames to the OM mock so that the operator sees them as ready, and we mark the sts ready in the kube client
// as well. Because we mark all hostnames in OM ready at the beginning of the test, there are edge cases where we don't
// catch errors.
func SingleClusterShardedScalingWithOverridesTestCase(t *testing.T, tc SingleClusterShardedScalingTestCase) {
	ctx := context.Background()

	mongosCount := 1
	configSrvCount := 1

	sc := test.DefaultClusterBuilder().
		SetTopology(mdbv1.ClusterTopologySingleCluster).
		SetShardCountSpec(tc.scalingSteps[0].shardCount).
		SetMongodsPerShardCountSpec(tc.scalingSteps[0].mongodsPerShardCount).
		SetConfigServerCountSpec(configSrvCount).
		SetMongosCountSpec(mongosCount).
		SetShardOverrides(computeSingleClusterShardOverridesFromDistribution(tc.scalingSteps[0].shardOverrides)).
		Build()

	sc.Status = mdbv1.MongoDbStatus{} // The default builder fill scaling status with incorrect values by default, TODO change the builder

	// We add these hosts so that they are available in the mocked OM connection
	addAllHostsWithDistribution := func(connection om.Connection, mongosCount int, configSrvCount int, shardDistribution []map[string]int) {
		var shardMemberCounts []int
		for _, distribution := range shardDistribution {
			memberCount := distribution[multicluster.LegacyCentralClusterName]
			shardMemberCounts = append(shardMemberCounts, memberCount)
		}
		allHostnames, _ := generateAllHostsSingleCluster(sc, mongosCount, configSrvCount, shardMemberCounts, test.ClusterLocalDomains, test.NoneExternalClusterDomains)
		connection.(*om.MockedOmConnection).AddHosts(allHostnames)
	}

	for _, scalingStep := range tc.scalingSteps {
		t.Run(scalingStep.name, func(t *testing.T) {
			reconciler, reconcilerHelper, kubeClient, omConnectionFactory, err := defaultShardedClusterReconciler(ctx, nil, "", "", sc, nil, testBackupEnableDelay, architectures.NonStatic)
			_ = omConnectionFactory.GetConnectionFunc(&om.OMContext{GroupName: om.TestGroupName})
			require.NoError(t, err)
			clusterMapping := reconcilerHelper.deploymentState.ClusterMapping

			var expectedShardDistribution []map[string]int
			for _, memberCount := range scalingStep.expectedShardDistribution {
				expectedShardDistribution = append(expectedShardDistribution, map[string]int{multicluster.LegacyCentralClusterName: memberCount})
			}

			addAllHostsWithDistribution(omConnectionFactory.GetConnection(), mongosCount, configSrvCount, expectedShardDistribution)

			err = kubeClient.Get(ctx, mock.ObjectKeyFromApiObject(sc), sc)
			require.NoError(t, err)
			sc.Spec.MongodsPerShardCount = scalingStep.mongodsPerShardCount
			sc.Spec.ShardCount = scalingStep.shardCount
			sc.Spec.ShardOverrides = computeSingleClusterShardOverridesFromDistribution(scalingStep.shardOverrides)
			err = kubeClient.Update(ctx, sc)
			require.NoError(t, err)
			reconcileUntilSuccessful(ctx, t, reconciler, sc, kubeClient, []client.Client{kubeClient}, nil, false)

			// Verify scaled deployment
			checkCorrectShardDistributionInStatefulSets(t, ctx, sc, clusterMapping, map[string]client.Client{multicluster.LegacyCentralClusterName: kubeClient}, expectedShardDistribution)
		})
	}
}

func TestSingleClusterShardedScalingWithOverrides(t *testing.T) {
	scDefaultName := test.SCBuilderDefaultName + "-"
	testCases := []SingleClusterShardedScalingTestCase{
		{
			name: "Basic sample test",
			scalingSteps: []SingleClusterShardedScalingStep{
				{
					name:                 "Initial scaling",
					shardCount:           3,
					mongodsPerShardCount: 3,
					shardOverrides: map[string]int{
						scDefaultName + "0": 5,
					},
					expectedShardDistribution: []int{
						5,
						3,
						3,
					},
				},
				{
					name:                 "Scale up mongodsPerShard",
					shardCount:           3,
					mongodsPerShardCount: 5,
					shardOverrides: map[string]int{
						scDefaultName + "0": 5,
					},
					expectedShardDistribution: []int{
						5,
						5,
						5,
					},
				},
			},
		},
		{
			// This operation works in unit test only
			// In e2e tests, the operator is waiting for uncreated hostnames to be ready
			name: "Scale overrides up and down",
			scalingSteps: []SingleClusterShardedScalingStep{
				{
					name:                 "Initial deployment",
					shardCount:           4,
					mongodsPerShardCount: 2,
					shardOverrides: map[string]int{
						scDefaultName + "0": 3,
						scDefaultName + "1": 3,
						scDefaultName + "3": 2,
					},
					expectedShardDistribution: []int{
						3,
						3,
						2, // Not overridden
						2,
					},
				},
				{
					name:                 "Scale overrides",
					shardCount:           4,
					mongodsPerShardCount: 2,
					shardOverrides: map[string]int{
						scDefaultName + "0": 2, // Scaled down
						scDefaultName + "1": 2, // Scaled down
						scDefaultName + "3": 3, // Scaled up
					},
					expectedShardDistribution: []int{
						2, // Scaled down
						2, // Scaled down
						2, // Not overridden
						3, // Scaled up
					},
				},
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			SingleClusterShardedScalingWithOverridesTestCase(t, tc)
		})
	}
}

func TestSharderClusterRoleAnnotationIsSet(t *testing.T) {
	ctx := context.Background()

	role := mdbv1.MongoDBRole{
		Role: "embedded-role",
		Db:   "admin",
		Roles: []mdbv1.InheritedRole{{
			Db:   "admin",
			Role: "read",
		}},
	}

	sc := test.DefaultClusterBuilder().SetRoles([]mdbv1.MongoDBRole{role}).Build()
	reconciler, _, cl, omConnectionFactory, err := defaultShardedClusterReconciler(ctx, nil, "", "", sc, nil, testBackupEnableDelay, architectures.NonStatic)
	require.NoError(t, err)
	checkReconcileSuccessful(ctx, t, reconciler, sc, cl)

	// Assert that the roles are saved in the state configmap
	configMapName := fmt.Sprintf("%s-state", sc.Name)
	stateConfigMap := &corev1.ConfigMap{}
	err = cl.Get(ctx, types.NamespacedName{Name: configMapName, Namespace: sc.Namespace}, stateConfigMap)
	require.NoError(t, err)

	deploymentState := ShardedClusterDeploymentState{}
	err = json.Unmarshal([]byte(stateConfigMap.Data[stateKey]), &deploymentState)
	require.NoError(t, err)
	assert.Equal(t, []string{"embedded-role@admin"}, deploymentState.LastConfiguredRoles)

	roles := omConnectionFactory.GetConnection().(*om.MockedOmConnection).GetRoles()
	assert.Len(t, roles, 1)

	sc.GetSecurity().Roles = []mdbv1.MongoDBRole{}
	err = cl.Update(ctx, sc)
	assert.NoError(t, err)

	checkReconcileSuccessful(ctx, t, reconciler, sc, cl)

	// Assert that the state configmap is updated and role is removed
	stateConfigMap = &corev1.ConfigMap{}
	err = cl.Get(ctx, types.NamespacedName{Name: configMapName, Namespace: sc.Namespace}, stateConfigMap)
	require.NoError(t, err)

	deploymentState = ShardedClusterDeploymentState{}
	err = json.Unmarshal([]byte(stateConfigMap.Data[stateKey]), &deploymentState)
	require.NoError(t, err)
	assert.Equal(t, []string{}, deploymentState.LastConfiguredRoles)

	roles = omConnectionFactory.GetConnection().(*om.MockedOmConnection).GetRoles()
	assert.Len(t, roles, 0)
}

func generateHostsWithDistributionSingleCluster(stsName string, namespace string, memberCount int, clusterDomain string, externalClusterDomain string) ([]string, []string) {
	var hosts []string
	var podNames []string
	for podIdx := range memberCount {
		hosts = append(hosts, getSingleClusterFQDN(stsName, namespace, podIdx, clusterDomain, externalClusterDomain))
		podNames = append(podNames, getPodNameSingleCluster(stsName, podIdx))
	}

	return podNames, hosts
}

func getPodNameSingleCluster(stsName string, podIdx int) string {
	return fmt.Sprintf("%s-%d", stsName, podIdx)
}

func getSingleClusterFQDN(stsName string, namespace string, podIdx int, clusterDomain string, externalClusterDomain string) string {
	if len(externalClusterDomain) != 0 {
		return fmt.Sprintf("%s.%s", getPodNameSingleCluster(stsName, podIdx), externalClusterDomain)
	}
	return fmt.Sprintf("%s-svc.%s.svc.%s", getPodNameSingleCluster(stsName, podIdx), namespace, clusterDomain)
}

func generateAllHostsSingleCluster(sc *mdbv1.MongoDB, mongosCount int, configSrvCount int, shardsMemberCounts []int, clusterDomain test.ClusterDomains, externalClusterDomain test.ClusterDomains) ([]string, []string) {
	var allHosts []string
	var allPodNames []string
	podNames, hosts := generateHostsWithDistributionSingleCluster(sc.MongosRsName(), sc.Namespace, mongosCount, clusterDomain.MongosExternalDomain, externalClusterDomain.MongosExternalDomain)
	allHosts = append(allHosts, hosts...)
	allPodNames = append(allPodNames, podNames...)

	podNames, hosts = generateHostsWithDistributionSingleCluster(sc.ConfigRsName(), sc.Namespace, configSrvCount, clusterDomain.ConfigServerExternalDomain, externalClusterDomain.ConfigServerExternalDomain)
	allHosts = append(allHosts, hosts...)
	allPodNames = append(allPodNames, podNames...)

	for shardIdx := 0; shardIdx < sc.Spec.ShardCount; shardIdx++ {
		podNames, hosts = generateHostsWithDistributionSingleCluster(sc.ShardName(shardIdx), sc.Namespace, shardsMemberCounts[shardIdx], clusterDomain.ShardsExternalDomain, externalClusterDomain.ShardsExternalDomain)
		allHosts = append(allHosts, hosts...)
		allPodNames = append(allPodNames, podNames...)
	}
	return allHosts, allPodNames
}

func TestShardedClusterReconcile_PublishesConnectionStringSecret(t *testing.T) {
	ctx := context.Background()
	sc := test.DefaultClusterBuilder().SetName("conn-str-sc").Build()
	sc.Spec.ExternalMembers = []mdbv1.ExternalMember{
		{ProcessName: "vm-mongod", Hostname: "vm-mongod.example.com:27018", Type: "mongod", ReplicaSetName: sc.ShardACRsName(0)},
		{ProcessName: "vm-mongos", Hostname: "vm-mongos.example.com:27017", Type: "mongos"},
	}

	reconciler, _, kubeClient, omConnectionFactory, err := defaultShardedClusterReconciler(ctx, nil, "", "", sc, nil, testBackupEnableDelay, architectures.NonStatic)
	require.NoError(t, err)

	omConnectionFactory.SetPostCreateHook(func(conn om.Connection) {
		d := om.NewDeployment()
		netWithTLS := func(port int) map[string]any {
			return map[string]any{"port": port, "tls": map[string]any{"mode": "disabled"}}
		}
		d["processes"] = []om.Process{
			{
				"name":        "vm-mongod",
				"hostname":    "vm-mongod.example.com",
				"processType": om.ProcessTypeMongod,
				"version":     sc.Spec.Version,
				"args2_6":     map[string]any{"net": netWithTLS(27018)},
			},
			{
				"name":        "vm-mongos",
				"hostname":    "vm-mongos.example.com",
				"processType": om.ProcessTypeMongos,
				"version":     sc.Spec.Version,
				"cluster":     sc.GetShardedClusterName(),
				"args2_6":     map[string]any{"net": netWithTLS(27017)},
			},
		}
		shard0Rs := om.NewReplicaSet(sc.ShardACRsName(0), sc.Spec.Version)
		shard0Rs["members"] = []om.ReplicaSetMember{{"_id": 0, "host": "vm-mongod", "votes": 1, "priority": 1.0}}
		d["replicaSets"] = []om.ReplicaSet{shard0Rs}
		// validateShardedACIdentity requires the sharding section under the resolved AC cluster name.
		d["sharding"] = []om.ShardedCluster{{
			"name":                sc.GetShardedClusterName(),
			"configServerReplica": sc.ConfigACRsName(),
			"shards":              []om.Shard{{"_id": sc.ShardACShardId(0), "rs": sc.ShardACRsName(0)}},
		}}
		if _, err := conn.UpdateDeployment(ctx, d); err != nil {
			panic(err)
		}
	})

	checkReconcileSuccessful(ctx, t, reconciler, sc, kubeClient)

	secret := &corev1.Secret{}
	require.NoError(t, kubeClient.Get(ctx,
		kube.ObjectKey(sc.Namespace, "conn-str-sc"+connectionstringsecret.SecretNameSuffix),
		secret))

	std := string(secret.Data["connectionString.standard"])
	// k8s mongos hostnames present.
	assert.Contains(t, std, "conn-str-sc-mongos-0.")
	// External mongos appended; external mongod filtered out.
	assert.Contains(t, std, "vm-mongos.example.com:27017")
	assert.NotContains(t, std, "vm-mongod.example.com")
	// Credential-less.
	assert.NotContains(t, std, "@")

	require.Len(t, secret.OwnerReferences, 1)
	assert.Equal(t, "MongoDB", secret.OwnerReferences[0].Kind)
	assert.Equal(t, v1.SchemeGroupVersion.String(), secret.OwnerReferences[0].APIVersion)
}

// TestCreateDesiredProcesses_NewNaming verifies that with no existing processes in the deployment
// (new cluster), all process names get the k8s/<namespace>/<podName> prefix.
// Mirrors TestBuildFromMongoDBWithReplicas in the replicaset package.
func TestCreateDesiredProcesses_NewNaming(t *testing.T) {
	ctx := context.Background()
	sc := test.DefaultClusterBuilder().Build()
	_, reconcileHelper, _, _, err := defaultShardedClusterReconciler(ctx, nil, "", "", sc, nil, testBackupEnableDelay, architectures.NonStatic)
	require.NoError(t, err)

	existingDeployment := om.NewDeployment()
	ns := sc.Namespace

	configProcesses, _ := reconcileHelper.createDesiredConfigSrvProcessesAndMemberOptions("", existingDeployment)
	require.Len(t, configProcesses, sc.Spec.ConfigServerCount)
	for i, p := range configProcesses {
		assert.Equal(t, fmt.Sprintf("k8s/%s/%s-%d", ns, sc.ConfigRsName(), i), p.Name(),
			"config server process %d name", i)
		assert.Equal(t, fmt.Sprintf("%s-%d.%s.%s.svc.cluster.local", sc.ConfigRsName(), i, sc.ConfigSrvServiceName(), ns), p.HostName(),
			"config server process %d hostname", i)
	}

	for _, shardIdx := range []int{0, 1} {
		shardProcesses, _ := reconcileHelper.createDesiredShardProcessesAndMemberOptions(shardIdx, "", existingDeployment)
		require.Len(t, shardProcesses, sc.Spec.MongodsPerShardCount)
		for i, p := range shardProcesses {
			assert.Equal(t, fmt.Sprintf("k8s/%s/%s-%d", ns, sc.ShardName(shardIdx), i), p.Name(),
				"shard %d process %d name", shardIdx, i)
			assert.Equal(t, fmt.Sprintf("%s-%d.%s.%s.svc.cluster.local", sc.ShardName(shardIdx), i, sc.ShardServiceName(), ns), p.HostName(),
				"shard %d process %d hostname", shardIdx, i)
		}
	}

	mongosProcesses := reconcileHelper.createDesiredMongosProcesses("", existingDeployment)
	require.Len(t, mongosProcesses, sc.Spec.MongosCount)
	for i, p := range mongosProcesses {
		assert.Equal(t, fmt.Sprintf("k8s/%s/%s-%d", ns, sc.MongosRsName(), i), p.Name(),
			"mongos process %d name", i)
		assert.Equal(t, fmt.Sprintf("%s-%d.%s.%s.svc.cluster.local", sc.MongosRsName(), i, sc.ServiceName(), ns), p.HostName(),
			"mongos process %d hostname", i)
	}
}

// TestCreateDesiredProcesses_LegacyNaming verifies that when existing processes have bare names
// (legacy deployment, no k8s/ prefix), process names keep the bare pod name format.
// Mirrors TestBuildFromMongoDBWithReplicas_LegacyNaming in the replicaset package.
func TestCreateDesiredProcesses_LegacyNaming(t *testing.T) {
	ctx := context.Background()
	sc := test.DefaultClusterBuilder().Build()
	_, reconcileHelper, _, _, err := defaultShardedClusterReconciler(ctx, nil, "", "", sc, nil, testBackupEnableDelay, architectures.NonStatic)
	require.NoError(t, err)

	existingDeployment := createLegacyDeploymentFromShardedCluster(t, sc)
	ns := sc.Namespace

	configProcesses, _ := reconcileHelper.createDesiredConfigSrvProcessesAndMemberOptions("", existingDeployment)
	require.Len(t, configProcesses, sc.Spec.ConfigServerCount)
	for i, p := range configProcesses {
		assert.Equal(t, fmt.Sprintf("%s-%d", sc.ConfigRsName(), i), p.Name(),
			"config server process %d name", i)
		assert.Equal(t, fmt.Sprintf("%s-%d.%s.%s.svc.cluster.local", sc.ConfigRsName(), i, sc.ConfigSrvServiceName(), ns), p.HostName(),
			"config server process %d hostname", i)
	}

	for _, shardIdx := range []int{0, 1} {
		shardProcesses, _ := reconcileHelper.createDesiredShardProcessesAndMemberOptions(shardIdx, "", existingDeployment)
		require.Len(t, shardProcesses, sc.Spec.MongodsPerShardCount)
		for i, p := range shardProcesses {
			assert.Equal(t, fmt.Sprintf("%s-%d", sc.ShardName(shardIdx), i), p.Name(),
				"shard %d process %d name", shardIdx, i)
			assert.Equal(t, fmt.Sprintf("%s-%d.%s.%s.svc.cluster.local", sc.ShardName(shardIdx), i, sc.ShardServiceName(), ns), p.HostName(),
				"shard %d process %d hostname", shardIdx, i)
		}
	}

	mongosProcesses := reconcileHelper.createDesiredMongosProcesses("", existingDeployment)
	require.Len(t, mongosProcesses, sc.Spec.MongosCount)
	for i, p := range mongosProcesses {
		assert.Equal(t, fmt.Sprintf("%s-%d", sc.MongosRsName(), i), p.Name(),
			"mongos process %d name", i)
		assert.Equal(t, fmt.Sprintf("%s-%d.%s.%s.svc.cluster.local", sc.MongosRsName(), i, sc.ServiceName(), ns), p.HostName(),
			"mongos process %d hostname", i)
	}
}

// TestCreateDesiredProcesses_ExternalMembersForceNewNaming verifies that external members
// (VM-to-K8s migration) force the k8s/<namespace>/<podName> naming scheme, even when the
// existing K8s processes in the deployment still have bare names.
func TestCreateDesiredProcesses_ExternalMembersForceNewNaming(t *testing.T) {
	ctx := context.Background()
	sc := test.DefaultClusterBuilder().Build()
	sc.Spec.ExternalMembers = []mdbv1.ExternalMember{
		{ProcessName: "vm-mongos-0", Hostname: "vm-mongos-0.example.com:27017", Type: "mongos"},
		{ProcessName: "vm-config-0", Hostname: "vm-config-0.example.com:27018", Type: "mongod", ReplicaSetName: sc.ConfigACRsName()},
		{ProcessName: "vm-shard0-0", Hostname: "vm-shard0-0.example.com:27018", Type: "mongod", ReplicaSetName: sc.ShardACRsName(0)},
		{ProcessName: "vm-shard1-0", Hostname: "vm-shard1-0.example.com:27018", Type: "mongod", ReplicaSetName: sc.ShardACRsName(1)},
	}
	_, reconcileHelper, _, _, err := defaultShardedClusterReconciler(ctx, nil, "", "", sc, nil, testBackupEnableDelay, architectures.NonStatic)
	require.NoError(t, err)

	existingDeployment := createLegacyDeploymentFromShardedCluster(t, sc)
	ns := sc.Namespace

	configProcesses, _ := reconcileHelper.createDesiredConfigSrvProcessesAndMemberOptions("", existingDeployment)
	require.NotEmpty(t, configProcesses)
	for i, p := range configProcesses {
		assert.True(t, strings.HasPrefix(p.Name(), "k8s/"+ns+"/"),
			"config server process %d should use new naming when external members exist, got %q", i, p.Name())
	}

	for _, shardIdx := range []int{0, 1} {
		shardProcesses, _ := reconcileHelper.createDesiredShardProcessesAndMemberOptions(shardIdx, "", existingDeployment)
		require.NotEmpty(t, shardProcesses)
		for i, p := range shardProcesses {
			assert.True(t, strings.HasPrefix(p.Name(), "k8s/"+ns+"/"),
				"shard %d process %d should use new naming when external members exist, got %q", shardIdx, i, p.Name())
		}
	}

	mongosProcesses := reconcileHelper.createDesiredMongosProcesses("", existingDeployment)
	require.NotEmpty(t, mongosProcesses)
	for i, p := range mongosProcesses {
		assert.True(t, strings.HasPrefix(p.Name(), "k8s/"+ns+"/"),
			"mongos process %d should use new naming when external members exist, got %q", i, p.Name())
	}
}

// A shard override replaces the shard's mongod configuration, so a shard whose override does not set
// the withhold parameter must not be treated as if it did: the operator would request a member
// certificate without the client usage and the members of that shard would reject each other.
func TestShardWithholdFollowsTheShardOverride(t *testing.T) {
	sc := test.DefaultClusterBuilder().Build()
	withholding := &mdbv1.AdditionalMongodConfig{}
	require.NoError(t, withholding.UnmarshalJSON([]byte(`{"setParameter": {"tlsWithholdClientCertificate": true}}`)))
	sc.Spec.ShardSpec.AdditionalMongodConfig = withholding
	// Shard 0 runs with its own configuration, which does not withhold the certificate.
	sc.Spec.ShardOverrides = []mdbv1.ShardOverride{{
		ShardNames: []string{sc.ShardName(0)},
		ShardedClusterComponentOverrideSpec: mdbv1.ShardedClusterComponentOverrideSpec{
			AdditionalMongodConfig: &mdbv1.AdditionalMongodConfig{},
		},
	}}

	helper := &ShardedClusterReconcileHelper{
		sc:              sc,
		deploymentState: &ShardedClusterDeploymentState{Status: &mdbv1.MongoDbStatus{}},
	}
	shards := helper.prepareDesiredShardsConfiguration()
	scaler := stubScaler{current: 3, target: 3}

	withheld := certs.ShardConfig(*sc, 1, nil, scaler, shards[1].GetAdditionalMongodConfig())
	assert.True(t, withheld.WithholdsClientCertificate, "shard 1 uses the configuration of the shard spec, which withholds")

	overridden := certs.ShardConfig(*sc, 0, nil, scaler, shards[0].GetAdditionalMongodConfig())
	assert.False(t, overridden.WithholdsClientCertificate, "shard 0 is overridden, and its own configuration does not withhold")
}

// TestShardedRSK8sConfigMatchesDesiredConfiguration pins shardedRSK8sConfig to the reconcile side
// resolution in prepareDesiredShardsConfiguration so the two cannot drift apart.
func TestShardedRSK8sConfigMatchesDesiredConfiguration(t *testing.T) {
	ctx := context.Background()
	votes0 := 0
	votes1 := 1
	prio := "0"

	sc := test.DefaultClusterBuilder().Build()
	sc.Spec.MemberConfig = make([]automationconfig.MemberOptions, sc.Spec.MongodsPerShardCount)
	for i := range sc.Spec.MemberConfig {
		sc.Spec.MemberConfig[i] = automationconfig.MemberOptions{Votes: &votes0, Priority: &prio}
	}
	overrideConfig := make([]automationconfig.MemberOptions, sc.Spec.MongodsPerShardCount)
	for i := range overrideConfig {
		overrideConfig[i] = automationconfig.MemberOptions{Votes: &votes1, Priority: &prio}
	}
	overrideMembers := sc.Spec.MongodsPerShardCount + 1
	sc.Spec.ShardOverrides = []mdbv1.ShardOverride{{
		ShardNames:   []string{sc.ShardName(1)},
		Members:      &overrideMembers,
		MemberConfig: overrideConfig,
	}}

	_, reconcileHelper, _, _, err := defaultShardedClusterReconciler(ctx, nil, "", "", sc, nil, testBackupEnableDelay, architectures.NonStatic)
	require.NoError(t, err)

	for shardIdx := 0; shardIdx < sc.Spec.ShardCount; shardIdx++ {
		members, memberConfig := shardedRSK8sConfig(sc, sc.ShardACRsName(shardIdx))
		desired := reconcileHelper.desiredShardsConfiguration[shardIdx].ClusterSpecList[0]
		assert.Equal(t, desired.Members, members, "shard %d members", shardIdx)
		assert.Equal(t, desired.MemberConfig, memberConfig, "shard %d memberConfig", shardIdx)
	}
}

func TestReconcileShardedCluster_SetsDownloadBase(t *testing.T) {
	ctx := context.Background()
	sc := test.DefaultClusterBuilder().Build()
	sc.Spec.DownloadBase = "/custom/download/base"

	reconciler, _, kubeClient, omConnectionFactory, err := defaultShardedClusterReconciler(ctx, nil, "", "", sc, nil, testBackupEnableDelay, architectures.NonStatic)
	require.NoError(t, err)

	checkReconcileSuccessful(ctx, t, reconciler, sc, kubeClient)

	mockedConn := omConnectionFactory.GetConnection().(*om.MockedOmConnection)
	assert.Equal(t, "/custom/download/base", mockedConn.GetDeployment().DownloadBase())
}

func TestSingleClusterShardedHostnamesUsePerTierExternalDomains(t *testing.T) {
	ctx := context.Background()
	omConnectionFactory := om.NewDefaultCachedOMConnectionFactory()

	sc := test.DefaultClusterBuilder().
		SetPerTierExternalAccessDomains(test.ExampleExternalClusterDomains).
		Build()

	fakeClient := mock.NewEmptyFakeClientBuilder().
		WithObjects(sc).
		WithObjects(mock.GetDefaultResources()...).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: mock.GetFakeClientInterceptorGetFunc(omConnectionFactory, true, true),
		}).
		Build()

	kubeClient := kubernetesClient.NewClient(fakeClient)
	_, reconcileHelper, err := newShardedClusterReconcilerFromResource(ctx, nil, "", "", sc, nil, kubeClient, omConnectionFactory, testBackupEnableDelay, architectures.NonStatic)
	require.NoError(t, err)

	legacyCluster := multicluster.MemberCluster{Name: multicluster.LegacyCentralClusterName, Legacy: true}

	configHostnames, _ := reconcileHelper.getConfigSrvHostnames(legacyCluster, sc.Spec.ConfigServerCount)
	for _, hostname := range configHostnames {
		assert.Contains(t, hostname, test.ExampleExternalClusterDomains.ConfigServerExternalDomain)
		assert.NotContains(t, hostname, "svc.cluster.local")
	}

	shardHostnames, _ := reconcileHelper.getShardHostnames(0, legacyCluster, sc.Spec.MongodsPerShardCount)
	for _, hostname := range shardHostnames {
		assert.Contains(t, hostname, test.ExampleExternalClusterDomains.ShardsExternalDomain)
		assert.NotContains(t, hostname, "svc.cluster.local")
	}

	mongosHostnames, _ := reconcileHelper.getMongosHostnames(legacyCluster, sc.Spec.MongosCount)
	for _, hostname := range mongosHostnames {
		assert.Contains(t, hostname, test.ExampleExternalClusterDomains.MongosExternalDomain)
		assert.NotContains(t, hostname, "svc.cluster.local")
	}
}

func TestSingleClusterShardedMongosPerTierDomainBeatsTopLevel(t *testing.T) {
	ctx := context.Background()
	omConnectionFactory := om.NewDefaultCachedOMConnectionFactory()

	// Top-level says single.mongodb.com; spec.mongos.externalAccess says mongos.mongodb.com.
	sc := test.DefaultClusterBuilder().
		SetExternalAccessDomain(test.ExampleExternalClusterDomains).
		SetPerTierExternalAccessDomains(test.ClusterDomains{MongosExternalDomain: test.ExampleExternalClusterDomains.MongosExternalDomain}).
		Build()

	fakeClient := mock.NewEmptyFakeClientBuilder().
		WithObjects(sc).
		WithObjects(mock.GetDefaultResources()...).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: mock.GetFakeClientInterceptorGetFunc(omConnectionFactory, true, true),
		}).
		Build()

	kubeClient := kubernetesClient.NewClient(fakeClient)
	_, reconcileHelper, err := newShardedClusterReconcilerFromResource(ctx, nil, "", "", sc, nil, kubeClient, omConnectionFactory, testBackupEnableDelay, architectures.NonStatic)
	require.NoError(t, err)

	legacyCluster := multicluster.MemberCluster{Name: multicluster.LegacyCentralClusterName, Legacy: true}
	mongosHostnames, _ := reconcileHelper.getMongosHostnames(legacyCluster, sc.Spec.MongosCount)

	for _, hostname := range mongosHostnames {
		assert.Contains(t, hostname, test.ExampleExternalClusterDomains.MongosExternalDomain)
		assert.NotContains(t, hostname, test.ExampleExternalClusterDomains.SingleClusterDomain)
	}
}

func TestReconcileCreateSingleClusterShardedClusterWithPerTierExternalDomains(t *testing.T) {
	ctx := context.Background()
	omConnectionFactory := om.NewDefaultCachedOMConnectionFactory()

	// Distinct counts per tier so the external-service loop bound is exercised: before the fix the
	// loop used Spec.Replicas(), which is MongosCount for a sharded cluster, and config servers would
	// have got MongosCount services instead of ConfigServerCount.
	sc := test.DefaultClusterBuilder().
		SetConfigServerCountSpec(3).
		SetMongodsPerShardCountSpec(2).
		SetMongosCountSpec(4).
		SetShardCountSpec(1).
		SetPerTierExternalAccessDomains(test.ExampleExternalClusterDomains).
		Build()

	fakeClient := mock.NewEmptyFakeClientBuilder().
		WithObjects(sc).
		WithObjects(mock.GetDefaultResources()...).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: mock.GetFakeClientInterceptorGetFunc(omConnectionFactory, true, true),
		}).
		Build()

	kubeClient := kubernetesClient.NewClient(fakeClient)
	reconciler, _, err := newShardedClusterReconcilerFromResource(ctx, nil, "", "", sc, nil, kubeClient, omConnectionFactory, testBackupEnableDelay, architectures.NonStatic)
	require.NoError(t, err)

	omConnectionFactory.SetPostCreateHook(func(connection om.Connection) {
		var allHostnames []string
		mongosHostNames, _ := dns.GetDNSNames(sc.MongosRsName(), sc.ServiceName(), sc.Namespace, "", sc.Spec.MongosCount, &test.ExampleExternalClusterDomains.MongosExternalDomain)
		allHostnames = append(allHostnames, mongosHostNames...)
		configHostNames, _ := dns.GetDNSNames(sc.ConfigRsName(), sc.ConfigSrvServiceName(), sc.Namespace, "", sc.Spec.ConfigServerCount, &test.ExampleExternalClusterDomains.ConfigServerExternalDomain)
		allHostnames = append(allHostnames, configHostNames...)
		for shardIdx := range sc.Spec.ShardCount {
			shardHostNames, _ := dns.GetDNSNames(sc.ShardName(shardIdx), sc.ShardServiceName(), sc.Namespace, "", sc.Spec.MongodsPerShardCount, &test.ExampleExternalClusterDomains.ShardsExternalDomain)
			allHostnames = append(allHostnames, shardHostNames...)
		}
		connection.(*om.MockedOmConnection).AddHosts(allHostnames)
	})

	checkReconcileSuccessful(ctx, t, reconciler, sc, kubeClient)

	memberClusterChecks := newClusterChecks(t, multicluster.LegacyCentralClusterName, 0, sc.Namespace, kubeClient)

	// Every tier gets one external service per member, and no internal per-pod services.
	mongosStatefulSetName := fmt.Sprintf("%s-mongos", sc.Name)
	memberClusterChecks.checkExternalServices(ctx, mongosStatefulSetName, sc.Spec.MongosCount)
	memberClusterChecks.checkPerPodServicesDontExist(ctx, mongosStatefulSetName, sc.Spec.MongosCount)

	configServerStatefulSetName := fmt.Sprintf("%s-config", sc.Name)
	memberClusterChecks.checkExternalServices(ctx, configServerStatefulSetName, sc.Spec.ConfigServerCount)
	memberClusterChecks.checkPerPodServicesDontExist(ctx, configServerStatefulSetName, sc.Spec.ConfigServerCount)

	for shardIdx := 0; shardIdx < sc.Spec.ShardCount; shardIdx++ {
		shardStatefulSetName := fmt.Sprintf("%s-%d", sc.Name, shardIdx)
		memberClusterChecks.checkExternalServices(ctx, shardStatefulSetName, sc.Spec.MongodsPerShardCount)
		memberClusterChecks.checkPerPodServicesDontExist(ctx, shardStatefulSetName, sc.Spec.MongodsPerShardCount)
	}

	// The loop-bound fix: config servers get ConfigServerCount external services, not MongosCount.
	// With ConfigServerCount=3 and MongosCount=4, index 3 must not exist. Asserted with a direct Get
	// rather than checkExternalServicesDontExist, because that helper builds names as
	// <statefulSetName>-<podIdx>-svc-external and would look for the wrong name here.
	extraConfigService := corev1.Service{}
	err = kubeClient.Get(ctx, kube.ObjectKey(sc.Namespace, fmt.Sprintf("%s-config-%d-svc-external", sc.Name, sc.Spec.ConfigServerCount)), &extraConfigService)
	assert.True(t, errors.IsNotFound(err),
		"config servers must get exactly ConfigServerCount (%d) external services, not MongosCount (%d)",
		sc.Spec.ConfigServerCount, sc.Spec.MongosCount)

	// Headless services are still there for all tiers.
	memberClusterChecks.checkServiceExists(ctx, fmt.Sprintf("%s-cs", sc.Name))
	memberClusterChecks.checkServiceExists(ctx, fmt.Sprintf("%s-sh", sc.Name))
	memberClusterChecks.checkServiceExists(ctx, fmt.Sprintf("%s-svc", sc.Name))

	// An external domain implies a non-ephemeral backup port on every tier's external service, not
	// just mongos. Without it the backup agent cannot connect through the external hostname.
	for _, tier := range []struct {
		stsName string
		members int
	}{
		{fmt.Sprintf("%s-config", sc.Name), sc.Spec.ConfigServerCount},
		{fmt.Sprintf("%s-0", sc.Name), sc.Spec.MongodsPerShardCount},
		{fmt.Sprintf("%s-mongos", sc.Name), sc.Spec.MongosCount},
	} {
		for podIdx := 0; podIdx < tier.members; podIdx++ {
			svc := corev1.Service{}
			serviceName := fmt.Sprintf("%s-%d-svc-external", tier.stsName, podIdx)
			require.NoError(t, kubeClient.Get(ctx, kube.ObjectKey(sc.Namespace, serviceName), &svc))

			portNames := make([]string, 0, len(svc.Spec.Ports))
			for _, port := range svc.Spec.Ports {
				portNames = append(portNames, port.Name)
			}
			assert.Contains(t, portNames, "backup", "external service %s must expose the backup port", serviceName)
		}
	}
}

// TestShardedClusterHostnameOverrideConfigMap_SingleClusterPerTierExternalDomain guards against pods
// mounting a ConfigMap that was never created: the StatefulSets mount it whenever a tier resolves to
// an external domain, so creation must not be gated on the top-level spec.externalAccess alone.
func TestShardedClusterHostnameOverrideConfigMap_SingleClusterPerTierExternalDomain(t *testing.T) {
	ctx := context.Background()

	testCases := map[string]struct {
		sc             *mdbv1.MongoDB
		expectedExists bool
	}{
		"no external domain": {
			sc:             test.DefaultClusterBuilder().Build(),
			expectedExists: false,
		},
		"per-tier external domains only": {
			sc: test.DefaultClusterBuilder().
				SetPerTierExternalAccessDomains(test.ExampleExternalClusterDomains).
				Build(),
			expectedExists: true,
		},
		"top-level external domain only": {
			sc: test.DefaultClusterBuilder().
				SetExternalAccessDomain(test.SingleExternalClusterDomains).
				Build(),
			expectedExists: true,
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			omConnectionFactory := om.NewCachedOMConnectionFactoryWithInitializedConnection(om.NewMockedOmConnection(createDeploymentFromShardedCluster(t, tc.sc)))
			kubeClient, _ := mock.NewDefaultFakeClient(tc.sc)
			_, reconcileHelper, err := newShardedClusterReconcilerFromResource(ctx, nil, "", "", tc.sc, nil, kubeClient, omConnectionFactory, testBackupEnableDelay, architectures.NonStatic)
			require.NoError(t, err)

			require.NoError(t, reconcileHelper.reconcileHostnameOverrideConfigMap(ctx, zap.S()))

			cm := corev1.ConfigMap{}
			err = kubeClient.Get(ctx, types.NamespacedName{Name: tc.sc.GetHostNameOverrideConfigmapName(), Namespace: tc.sc.Namespace}, &cm)
			if !tc.expectedExists {
				assert.True(t, errors.IsNotFound(err), "expected no hostname override ConfigMap, got err: %v", err)
				return
			}
			require.NoError(t, err)
			assert.NotEmpty(t, cm.Data)
		})
	}
}

func TestShardedClusterDeploymentState_ShardsInRemovalBackwardCompatibility(t *testing.T) {
	var legacy ShardedClusterDeploymentState
	require.NoError(t, json.Unmarshal([]byte(`{"lastAchievedSpec":null,"lastConfiguredRoles":[],"status":{}}`), &legacy))
	assert.Empty(t, legacy.ShardsInRemoval)

	raw, err := json.Marshal(NewShardedClusterDeploymentState())
	require.NoError(t, err)
	assert.NotContains(t, string(raw), "shardsInRemoval")
}

func TestShardedClusterReconcileHelper_TrackShardsInRemoval(t *testing.T) {
	ctx := context.Background()
	sc := test.DefaultClusterBuilder().SetShardCountSpec(2).SetShardCountStatus(2).Build()
	_, helper, _, _, err := defaultShardedClusterReconciler(ctx, nil, "", "", sc, nil, testBackupEnableDelay, architectures.NonStatic)
	require.NoError(t, err)
	log := zap.S()

	persisted := func() []string {
		state, err := helper.stateStore.ReadState(ctx)
		require.NoError(t, err)
		return state.ShardsInRemoval
	}

	require.NoError(t, helper.trackShardsInRemoval(ctx, false, []string{"sc-2", "sc-1"}, log))
	assert.Equal(t, []string{"sc-1", "sc-2"}, helper.deploymentState.ShardsInRemoval)
	assert.Equal(t, []string{"sc-1", "sc-2"}, persisted(), "the record must be persisted right away")

	require.NoError(t, helper.trackShardsInRemoval(ctx, false, []string{"sc-1"}, log))
	assert.Equal(t, []string{"sc-1", "sc-2"}, persisted(), "a later pass must not drop shards that are still being removed")

	require.NoError(t, helper.trackShardsInRemoval(ctx, false, nil, log))
	assert.Equal(t, []string{"sc-1", "sc-2"}, persisted(), "an empty draining array must not clear the record")

	require.NoError(t, helper.trackShardsInRemoval(ctx, true, nil, log))
	assert.Empty(t, helper.deploymentState.ShardsInRemoval)
	assert.Empty(t, persisted(), "the finalizing pass clears the record")
}

func TestShardedClusterReconcile_ShardRemovalCleansUpOpsManagerAndClearsRecord(t *testing.T) {
	ctx := context.Background()
	sc := test.DefaultClusterBuilder().SetShardCountSpec(2).SetShardCountStatus(2).Build()
	reconciler, helper, kubeClient, omConnectionFactory, err := defaultShardedClusterReconciler(ctx, nil, "", "", sc, nil, testBackupEnableDelay, architectures.NonStatic)
	require.NoError(t, err)
	checkReconcileSuccessful(ctx, t, reconciler, sc, kubeClient)

	removedShardRs := sc.ShardACRsName(1)
	mockedConn := omConnectionFactory.GetConnection().(*om.MockedOmConnection)
	require.NotNil(t, mockedConn.GetDeployment().GetReplicaSetByName(removedShardRs))

	sc.Spec.ShardCount = 1
	require.NoError(t, kubeClient.Update(ctx, sc))
	for range 5 {
		_, err = reconciler.Reconcile(ctx, requestFromObject(sc))
		require.NoError(t, err)
		require.NoError(t, kubeClient.Get(ctx, sc.ObjectKey(), sc))
		if sc.Status.Phase == status.PhaseRunning && sc.Status.ShardCount == 1 {
			break
		}
	}
	require.Equal(t, status.PhaseRunning, sc.Status.Phase, sc.Status.Message)

	assert.Nil(t, mockedConn.GetDeployment().GetReplicaSetByName(removedShardRs))
	assert.Equal(t, 0, mockedConn.GetDeployment().GetNumberOfExcessProcesses(sc.GetShardedClusterName(), nil))
	state, err := helper.stateStore.ReadState(ctx)
	require.NoError(t, err)
	assert.Empty(t, state.ShardsInRemoval)
}

func TestCheckIfHasExcessProcesses_ShardInRemovalIsNotExcess(t *testing.T) {
	ctx := context.Background()
	sc := test.DefaultClusterBuilder().SetShardCountSpec(2).SetShardCountStatus(2).Build()
	reconciler, _, kubeClient, omConnectionFactory, err := defaultShardedClusterReconciler(ctx, nil, "", "", sc, nil, testBackupEnableDelay, architectures.NonStatic)
	require.NoError(t, err)
	checkReconcileSuccessful(ctx, t, reconciler, sc, kubeClient)
	conn := omConnectionFactory.GetConnection().(*om.MockedOmConnection)
	removedShardRs := sc.ShardACRsName(1)

	dep := conn.GetDeployment()
	dropLastShardFromShardingSection(t, dep)
	require.NotNil(t, dep.GetReplicaSetByName(removedShardRs))

	name := sc.GetShardedClusterName()
	assert.False(t, checkIfHasExcessProcesses(ctx, conn, name, nil, zap.S()).IsOK())
	assert.True(t, checkIfHasExcessProcessesWithShardsInRemoval(ctx, conn, name, nil, []string{removedShardRs}, zap.S()).IsOK())
}

func TestShardedClusterReconcile_FinishesShardRemovalWhenOpsManagerClearedDraining(t *testing.T) {
	for name, tc := range map[string]struct {
		recordShardInRemoval bool
		expectedPhase        status.Phase
	}{
		"removal recorded in state": {recordShardInRemoval: true, expectedPhase: status.PhaseRunning},
		"removal not recorded":      {recordShardInRemoval: false, expectedPhase: status.PhasePending},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			sc := test.DefaultClusterBuilder().SetShardCountSpec(2).SetShardCountStatus(2).Build()
			reconciler, helper, kubeClient, omConnectionFactory, err := defaultShardedClusterReconciler(ctx, nil, "", "", sc, nil, testBackupEnableDelay, architectures.NonStatic)
			require.NoError(t, err)
			checkReconcileSuccessful(ctx, t, reconciler, sc, kubeClient)
			conn := omConnectionFactory.GetConnection().(*om.MockedOmConnection)
			removedShardRs := sc.ShardACRsName(1)

			dep := conn.GetDeployment()
			dropLastShardFromShardingSection(t, dep)

			if tc.recordShardInRemoval {
				state, err := helper.stateStore.ReadState(ctx)
				require.NoError(t, err)
				state.ShardsInRemoval = []string{removedShardRs}
				require.NoError(t, helper.stateStore.WriteState(ctx, state, zap.S()))
			}

			sc.Spec.ShardCount = 1
			require.NoError(t, kubeClient.Update(ctx, sc))
			for range 5 {
				_, err = reconciler.Reconcile(ctx, requestFromObject(sc))
				require.NoError(t, err)
				require.NoError(t, kubeClient.Get(ctx, sc.ObjectKey(), sc))
				if sc.Status.Phase == status.PhaseRunning {
					break
				}
			}

			assert.Equal(t, tc.expectedPhase, sc.Status.Phase, sc.Status.Message)
			if tc.recordShardInRemoval {
				assert.Nil(t, dep.GetReplicaSetByName(removedShardRs))
				assert.Equal(t, 0, dep.GetNumberOfExcessProcesses(sc.GetShardedClusterName(), nil))
			} else {
				assert.NotNil(t, dep.GetReplicaSetByName(removedShardRs))
			}
		})
	}
}

// dropLastShardFromShardingSection reproduces the state the Operator sees mid scale-down: the second shard is already
// out of sharding.shards (phase 1 removed it) and Ops Manager has already cleared draining on its own. The shard's
// replica set and processes are still in the Automation Config because the finalizing pass that deletes them has not run.
func dropLastShardFromShardingSection(t *testing.T, dep om.Deployment) {
	raw, err := json.Marshal(dep["sharding"])
	require.NoError(t, err)
	var sharding []map[string]any
	require.NoError(t, json.Unmarshal(raw, &sharding))
	result := make([]any, 0, len(sharding))
	for _, s := range sharding {
		s["shards"] = s["shards"].([]any)[:1]
		delete(s, "draining")
		result = append(result, s)
	}
	dep["sharding"] = result
}

// stubScaler is a multi-cluster scaler with fixed member counts, so a test can check what the
// certificate covers without setting up a whole reconcile.
type stubScaler struct {
	current int
	target  int
}

func (s stubScaler) DesiredReplicas() int          { return s.target }
func (s stubScaler) CurrentReplicas() int          { return s.current }
func (s stubScaler) ForcedIndividualScaling() bool { return false }
func (s stubScaler) ScalingFirstTime() bool        { return false }
func (s stubScaler) TargetReplicas() int           { return s.target }
func (s stubScaler) MemberClusterName() string     { return "cluster-0" }
func (s stubScaler) MemberClusterNum() int         { return 0 }
func (s stubScaler) ScalerDescription() string     { return "test" }

// TestManagedMemberClusters covers the list of member clusters one sharded component's certificate
// is built from: every cluster that runs the component, with the members the certificate has to
// cover and that cluster's own external domain.
func TestManagedMemberClusters(t *testing.T) {
	sc := test.DefaultClusterBuilder().
		WithMultiClusterSetup(test.MemberClusters{
			ClusterNames:             []string{"cluster-0", "cluster-1"},
			ShardDistribution:        []map[string]int{{"cluster-0": 2, "cluster-1": 2}},
			ConfigServerDistribution: map[string]int{"cluster-0": 1, "cluster-1": 1},
			MongosDistribution:       map[string]int{"cluster-0": 1, "cluster-1": 1},
		}).
		Build()

	// cluster-0 exposes its mongos under its own domain, cluster-1 is not exposed.
	ext := "cluster-0.example.com"
	sc.Spec.MongosSpec.ClusterSpecList[0].ExternalAccessConfiguration = &mdbv1.ExternalAccessConfiguration{ExternalDomain: &ext}

	helper := &ShardedClusterReconcileHelper{sc: sc}
	clusters := []multicluster.MemberCluster{
		{Name: "cluster-0", Index: 0, Healthy: true},
		// cluster-1 is unreachable, and stays in the list: dropping it would remove its names from
		// the certificate and issue the certificate again when the cluster comes back.
		{Name: "cluster-1", Index: 1, Healthy: false},
	}

	t.Run("every cluster that runs the component, with its own external domain", func(t *testing.T) {
		got := helper.managedMemberClusters(sc.Spec.MongosSpec, mdbv1.TierMongos, clusters,
			func(multicluster.MemberCluster) interfaces.MultiClusterReplicaSetScaler {
				// the spec asks for 5 members and 2 are there now
				return stubScaler{current: 2, target: 5}
			})

		require.Len(t, got, 2, "the unreachable cluster is still covered")
		assert.Equal(t, "cluster-0", got[0].ClusterName)
		assert.Equal(t, 0, got[0].ClusterNum)
		assert.Equal(t, 5, got[0].Members, "covers the target, so a scale up issues the certificate once")
		require.NotNil(t, got[0].ExternalDomain)
		assert.Equal(t, "cluster-0.example.com", *got[0].ExternalDomain)

		assert.Equal(t, "cluster-1", got[1].ClusterName)
		assert.Equal(t, 1, got[1].ClusterNum)
		assert.Equal(t, 5, got[1].Members)
		assert.Nil(t, got[1].ExternalDomain, "cluster-1 is not exposed")
	})

	t.Run("a scale down holds the members that are there, so the names do not shrink", func(t *testing.T) {
		got := helper.managedMemberClusters(sc.Spec.MongosSpec, mdbv1.TierMongos, clusters,
			func(multicluster.MemberCluster) interfaces.MultiClusterReplicaSetScaler {
				// the spec asks for 4 members and 7 are there now
				return stubScaler{current: 7, target: 4}
			})

		require.Len(t, got, 2)
		assert.Equal(t, 7, got[0].Members)
		assert.Equal(t, 7, got[1].Members)
	})
}

// TestApplySearchParametersForShards_AuthGateAllRoutingModes pins the auth gate for every
// internal sharded routing mode: an OIDC search referencing a sharded source without OIDC
// enabled must write no search parameters, in no-LB, unmanaged-LB, and managed-LB mode.
func TestApplySearchParametersForShards_AuthGateAllRoutingModes(t *testing.T) {
	ctx := context.Background()

	newSearch := func(lb *searchv1.LoadBalancerConfig, oidc bool) *searchv1.MongoDBSearch {
		search := &searchv1.MongoDBSearch{
			ObjectMeta: metav1.ObjectMeta{Name: "search", Namespace: mock.TestNamespace},
			Spec: searchv1.MongoDBSearchSpec{
				Clusters: []searchv1.ClusterSpec{{LoadBalancer: lb}},
				Source: &searchv1.MongoDBSource{
					MongoDBResourceRef: &userv1.MongoDBResourceRef{Name: test.SCBuilderDefaultName},
				},
			},
		}
		if oidc {
			search.Spec.Source.OIDC = &searchv1.OIDCAuth{
				TokenEndpoint:     "https://idp.example.com/token",
				ClientID:          "mongot-client",
				ClientSecretRef:   userv1.SecretKeyRef{Name: "oidc-client-secret", Key: "clientSecret"},
				IdPCAConfigMapRef: corev1.LocalObjectReference{Name: "oidc-idp-ca"},
			}
		}
		return search
	}

	run := func(t *testing.T, sc *mdbv1.MongoDB, search *searchv1.MongoDBSearch) *ShardedClusterReconcileHelper {
		t.Helper()
		kubeClient, _ := mock.NewDefaultFakeClient(sc)
		require.NoError(t, kubeClient.Create(ctx, search))
		shards := make(map[int]*mdbv1.ShardedClusterComponentSpec)
		for i := 0; i < sc.Spec.ShardCount; i++ {
			shards[i] = &mdbv1.ShardedClusterComponentSpec{}
		}
		helper := &ShardedClusterReconcileHelper{
			sc:                         sc,
			commonController:           NewReconcileCommonController(ctx, kubeClient, nil),
			desiredShardsConfiguration: shards,
			desiredMongosConfiguration: &mdbv1.ShardedClusterComponentSpec{},
		}
		require.NoError(t, helper.applySearchParametersForShards(ctx, zap.S()))
		return helper
	}

	wired := func(h *ShardedClusterReconcileHelper) bool {
		for _, cfg := range h.desiredShardsConfiguration {
			if cfg.AdditionalMongodConfig != nil {
				return true
			}
		}
		return false
	}

	sc := test.DefaultClusterBuilder().Build()
	// The source must have authentication enabled for a SCRAM search to be wired: a
	// disabled source configures none of the modes it lists.
	sc.Spec.Security.Authentication.Enabled = true
	sc.Spec.Security.Authentication.Modes = []mdbv1.AuthMode{mdbv1.AuthMode("SCRAM")}
	oidcModes := []struct {
		name string
		lb   *searchv1.LoadBalancerConfig
	}{
		{name: "no load balancer"},
		{name: "unmanaged load balancer", lb: &searchv1.LoadBalancerConfig{Unmanaged: &searchv1.UnmanagedLBConfig{Endpoint: "lb-{shardName}.example.com:27028"}}},
		{name: "managed load balancer", lb: &searchv1.LoadBalancerConfig{Managed: &searchv1.ManagedLBConfig{}}},
	}
	for _, mode := range oidcModes {
		t.Run("OIDC search on a source without OIDC writes no search parameters ("+mode.name+")", func(t *testing.T) {
			assert.False(t, wired(run(t, sc, newSearch(mode.lb, true))))
		})
	}

	t.Run("SCRAM search on the same source is wired", func(t *testing.T) {
		assert.True(t, wired(run(t, sc, newSearch(nil, false))))
	})
}
