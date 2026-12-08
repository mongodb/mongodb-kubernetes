package operator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiErrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1"
	mdbv1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/mdb"
	mdbmultiv1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/mdbmulti"
	omv1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/om"
	searchv1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/search"
	"github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/status"
	"github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/status/pvc"
	userv1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/user"
	"github.com/mongodb/mongodb-kubernetes/controllers/om"
	"github.com/mongodb/mongodb-kubernetes/controllers/om/apierror"
	"github.com/mongodb/mongodb-kubernetes/controllers/om/backup"
	"github.com/mongodb/mongodb-kubernetes/controllers/om/deployment"
	"github.com/mongodb/mongodb-kubernetes/controllers/om/replicaset"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/authentication"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/certs"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/connection"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/connectionstringsecret"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/construct"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/controlledfeature"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/create"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/mock"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/pem"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/project"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/secrets"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/watch"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/workflow"
	"github.com/mongodb/mongodb-kubernetes/pkg/images"
	"github.com/mongodb/mongodb-kubernetes/pkg/kube"
	kubernetesClient "github.com/mongodb/mongodb-kubernetes/pkg/kube/client"
	"github.com/mongodb/mongodb-kubernetes/pkg/kube/secret"
	"github.com/mongodb/mongodb-kubernetes/pkg/tls"
	"github.com/mongodb/mongodb-kubernetes/pkg/util"
	"github.com/mongodb/mongodb-kubernetes/pkg/util/architectures"
	"github.com/mongodb/mongodb-kubernetes/pkg/util/constants"
	"github.com/mongodb/mongodb-kubernetes/pkg/util/env"
	"github.com/mongodb/mongodb-kubernetes/pkg/util/maputil"
	"github.com/mongodb/mongodb-kubernetes/pkg/vault"
)

type ReplicaSetBuilder struct {
	*mdbv1.MongoDB
}

func TestCreateReplicaSet(t *testing.T) {
	ctx := context.Background()
	rs := DefaultReplicaSetBuilder().Build()

	reconciler, client, omConnectionFactory := defaultReplicaSetReconciler(ctx, nil, "", "", rs, architectures.NonStatic)

	checkReconcileSuccessful(ctx, t, reconciler, rs, client)

	assert.Len(t, mock.GetMapForObject(client, &corev1.Service{}), 1)
	assert.Len(t, mock.GetMapForObject(client, &appsv1.StatefulSet{}), 1)
	assert.Len(t, mock.GetMapForObject(client, &corev1.Secret{}), 4)

	sts, err := client.GetStatefulSet(ctx, rs.ObjectKey())
	assert.NoError(t, err)
	assert.Equal(t, *sts.Spec.Replicas, int32(3))

	connection := omConnectionFactory.GetConnection()
	connection.(*om.MockedOmConnection).CheckDeployment(t, deployment.CreateFromReplicaSet("fake-mongoDBImage", false, rs), "auth", "ssl")
	connection.(*om.MockedOmConnection).CheckNumberOfUpdateRequests(t, 1)
}

func TestReplicaSetReconcileRegistersDeploymentTelemetryMapping(t *testing.T) {
	ctx := context.Background()
	rs := DefaultReplicaSetBuilder().Build()
	rs.SetUID(types.UID("replica-set-uid"))
	reconciler, kubeClient, _ := defaultReplicaSetReconcilerWithConnectionFactory(ctx, nil, "", "", rs, architectures.NonStatic, monitoringMappingConnectionFactory())

	runReconcileAndRequireMonitoringMapping(ctx, t, reconciler, reconciler.ReconcileCommonController, kubeClient, rs, rs.GetReplicaSetName())
}

func TestReplicaSetRace(t *testing.T) {
	ctx := context.Background()
	rs, cfgMap, projectName := buildReplicaSetWithCustomProjectName("my-rs")
	rs2, cfgMap2, projectName2 := buildReplicaSetWithCustomProjectName("my-rs2")
	rs3, cfgMap3, projectName3 := buildReplicaSetWithCustomProjectName("my-rs3")

	resourceToProjectMapping := map[string]string{
		"my-rs":  projectName,
		"my-rs2": projectName2,
		"my-rs3": projectName3,
	}

	omConnectionFactory := om.NewDefaultCachedOMConnectionFactory().WithResourceToProjectMapping(resourceToProjectMapping)
	fakeClient := mock.NewEmptyFakeClientBuilder().
		WithObjects(rs, rs2, rs3).
		WithObjects(cfgMap, cfgMap2, cfgMap3).
		WithObjects(mock.GetCredentialsSecret(om.TestUser, om.TestApiKey)).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: mock.GetFakeClientInterceptorGetFunc(omConnectionFactory, true, true),
		}).Build()

	reconciler := newReplicaSetReconciler(ctx, fakeClient, nil, "fake-initDatabaseNonStaticImageVersion", "fake-databaseNonStaticImageVersion", false, false, false, "", "", corev1.PullNever, architectures.NonStatic, architectures.ImageTypeUBI9, omConnectionFactory.GetConnectionFunc, nil, certs.CertManagerReadiness{})

	testConcurrentReconciles(ctx, t, fakeClient, reconciler, rs, rs2, rs3)
}

// The credential hash is computed before the options are built, so rotating the key must reach the
// applied pod template through the WithAgentCredentialHash option.
func TestReplicaSetAgentCredentialHashTracksKeySecret(t *testing.T) {
	ctx := context.Background()
	rs := DefaultReplicaSetBuilder().Build()
	reconciler, kubeClient, _ := defaultReplicaSetReconciler(ctx, nil, "", "", rs, architectures.NonStatic)

	appliedHash := func() string {
		sts := &appsv1.StatefulSet{}
		require.NoError(t, kubeClient.Get(ctx, rs.ObjectKey(), sts))
		hash := sts.Spec.Template.Annotations[util.AgentSettingsHash]
		require.NotEmpty(t, hash)
		return hash
	}

	checkReconcileSuccessful(ctx, t, reconciler, rs, kubeClient)
	original := appliedHash()

	keySecret, err := kubeClient.GetSecret(ctx, kube.ObjectKey(rs.Namespace, mdbv1.AgentAPIKeySecretName(om.TestGroupID)))
	require.NoError(t, err)
	keySecret.Data[util.OmAgentApiKey] = []byte("rotated-key")
	require.NoError(t, kubeClient.UpdateSecret(ctx, keySecret))

	checkReconcileSuccessful(ctx, t, reconciler, rs, kubeClient)
	assert.NotEqual(t, original, appliedHash())
}

func TestReplicaSetClusterReconcileContainerImages(t *testing.T) {
	databaseRelatedImageEnv := fmt.Sprintf("RELATED_IMAGE_%s_1_0_0", util.NonStaticDatabaseEnterpriseImage)
	initDatabaseRelatedImageEnv := fmt.Sprintf("RELATED_IMAGE_%s_2_0_0", util.InitDatabaseImageUrlEnv)

	imageUrlsMock := images.ImageUrls{
		databaseRelatedImageEnv:     "quay.io/mongodb/mongodb-kubernetes-database:@sha256:MONGODB_DATABASE",
		initDatabaseRelatedImageEnv: "quay.io/mongodb/mongodb-kubernetes-init-database:@sha256:MONGODB_INIT_DATABASE",
	}

	ctx := context.Background()
	rs := DefaultReplicaSetBuilder().SetVersion("8.0.0").Build()
	reconciler, kubeClient, _ := defaultReplicaSetReconciler(ctx, imageUrlsMock, "2.0.0", "1.0.0", rs, architectures.NonStatic)

	checkReconcileSuccessful(ctx, t, reconciler, rs, kubeClient)

	sts := &appsv1.StatefulSet{}
	err := kubeClient.Get(ctx, kube.ObjectKey(rs.Namespace, rs.Name), sts)
	assert.NoError(t, err)

	require.Len(t, sts.Spec.Template.Spec.InitContainers, 1)
	require.Len(t, sts.Spec.Template.Spec.Containers, 1)

	assert.Equal(t, "quay.io/mongodb/mongodb-kubernetes-init-database:@sha256:MONGODB_INIT_DATABASE", sts.Spec.Template.Spec.InitContainers[0].Image)
	assert.Equal(t, "quay.io/mongodb/mongodb-kubernetes-database:@sha256:MONGODB_DATABASE", sts.Spec.Template.Spec.Containers[0].Image)
}

func TestReplicaSetClusterReconcileContainerImagesWithStaticArchitecture(t *testing.T) {
	databaseRelatedImageEnv := fmt.Sprintf("RELATED_IMAGE_%s_8_0_0_ubi9", util.MongodbImageEnv)

	imageUrlsMock := images.ImageUrls{
		util.AgentImageUrlEnv:   "quay.io/mongodb/mongodb-agent",
		util.MongodbImageEnv:    "quay.io/mongodb/mongodb-enterprise-server",
		databaseRelatedImageEnv: "quay.io/mongodb/mongodb-enterprise-server:@sha256:MONGODB_DATABASE",
	}

	ctx := context.Background()
	rs := DefaultReplicaSetBuilder().SetVersion("8.0.0").Build()
	reconciler, kubeClient, omConnectionFactory := defaultReplicaSetReconciler(ctx, imageUrlsMock, "", "", rs, architectures.Static)
	omConnectionFactory.SetPostCreateHook(func(connection om.Connection) {
		connection.(*om.MockedOmConnection).SetAgentVersion("12.0.30.7791-1", "")
	})

	checkReconcileSuccessful(ctx, t, reconciler, rs, kubeClient)

	sts := &appsv1.StatefulSet{}
	err := kubeClient.Get(ctx, kube.ObjectKey(rs.Namespace, rs.Name), sts)
	assert.NoError(t, err)

	assert.Len(t, sts.Spec.Template.Spec.InitContainers, 0)
	require.Len(t, sts.Spec.Template.Spec.Containers, 2)

	// Version from OM
	VerifyStaticContainers(t, sts.Spec.Template.Spec.Containers)
}

func TestReplicaSetClusterReconcileContainerImageType(t *testing.T) {
	tests := []struct {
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

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			relatedImageEnv := fmt.Sprintf("RELATED_IMAGE_%s_8_0_23_ubi9_slim", util.MongodbImageEnv)
			imageUrlsMock := images.ImageUrls{
				util.AgentImageUrlEnv: "quay.io/mongodb/mongodb-agent",
				util.MongodbImageEnv:  "quay.io/mongodb/mongodb-enterprise-server",
				relatedImageEnv:       "quay.io/mongodb/mongodb-enterprise-server:@sha256:MONGODB_DATABASE_SLIM",
			}

			ctx := context.Background()
			rs := DefaultReplicaSetBuilder().SetVersion("8.0.23").Build()
			rs.SetAnnotations(test.annotations)
			reconciler, kubeClient, omConnectionFactory := defaultReplicaSetReconciler(ctx, imageUrlsMock, "", "", rs, architectures.Static)
			reconciler.defaultImageType = test.defaultImageType
			omConnectionFactory.SetPostCreateHook(func(connection om.Connection) {
				connection.(*om.MockedOmConnection).SetAgentVersion("12.0.30.7791-1", "")
			})

			checkReconcileSuccessful(ctx, t, reconciler, rs, kubeClient)

			sts := &appsv1.StatefulSet{}
			err := kubeClient.Get(ctx, kube.ObjectKey(rs.Namespace, rs.Name), sts)
			require.NoError(t, err)
			assert.Equal(t, imageUrlsMock[relatedImageEnv], findContainerImage(sts.Spec.Template.Spec.Containers, util.DatabaseContainerName))
		})
	}
}

func TestReplicaSetContainerImageTypeRejection(t *testing.T) {
	ctx := context.Background()
	imageURLs := images.ImageUrls{
		util.AgentImageUrlEnv: "quay.io/mongodb/mongodb-agent",
		util.MongodbImageEnv:  "quay.io/mongodb/mongodb-enterprise-server",
	}
	for _, inherited := range []bool{false, true} {
		t.Run(fmt.Sprintf("inherited=%t", inherited), func(t *testing.T) {
			rs := DefaultReplicaSetBuilder().SetVersion("8.0.23").Build()
			reconciler, cl, factory := defaultReplicaSetReconciler(ctx, imageURLs, "", "", rs, architectures.Static)
			reconciler.defaultImageType = architectures.ImageTypeUBI9
			if inherited {
				reconciler.defaultImageType = architectures.ImageTypeUBI8
			}
			if !inherited {
				rs.SetAnnotations(map[string]string{architectures.ContainerImageTypeAnnotation: "ubi8"})
				require.NoError(t, cl.Update(ctx, rs))
			}
			connections := 0
			factory.SetPostCreateHook(func(connection om.Connection) {
				connections++
				connection.(*om.MockedOmConnection).SetAgentVersion("12.0.30.7791-1", "")
			})
			checkReconcileFailed(ctx, t, reconciler, rs, false, "not supported with static architecture", cl)
			assert.Zero(t, connections, "validation must run before connecting to Ops Manager")
			statefulSets := &appsv1.StatefulSetList{}
			require.NoError(t, cl.List(ctx, statefulSets))
			require.Empty(t, statefulSets.Items)

			rs.SetAnnotations(map[string]string{architectures.ContainerImageTypeAnnotation: "ubi9-slim"})
			require.NoError(t, cl.Update(ctx, rs))
			checkReconcileSuccessful(ctx, t, reconciler, rs, cl)
			require.NoError(t, cl.List(ctx, statefulSets))
			require.NotEmpty(t, statefulSets.Items)
			before := statefulSets.DeepCopy()
			deployment, err := factory.GetConnection().ReadDeployment(ctx)
			require.NoError(t, err)
			beforeDeployment, err := json.Marshal(deployment)
			require.NoError(t, err)

			rs.SetAnnotations(map[string]string{architectures.ContainerImageTypeAnnotation: "ubi8"})
			require.NoError(t, cl.Update(ctx, rs))
			checkReconcileFailed(ctx, t, reconciler, rs, false, "not supported with static architecture", cl)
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

func TestReplicaSetContainerImageTypeAnnotationWarning(t *testing.T) {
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
			name:                "annotation on non-static warns",
			defaultArchitecture: architectures.NonStatic,
			imageType:           string(architectures.ImageTypeUBI9Slim),
			wantWarning:         true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			imageUrlsMock := images.ImageUrls{
				util.AgentImageUrlEnv: "quay.io/mongodb/mongodb-agent",
				util.MongodbImageEnv:  "quay.io/mongodb/mongodb-enterprise-server",
			}
			rs := DefaultReplicaSetBuilder().Build()
			rs.SetAnnotations(map[string]string{architectures.ContainerImageTypeAnnotation: test.imageType})
			reconciler, kubeClient, omConnectionFactory := defaultReplicaSetReconciler(ctx, imageUrlsMock, "", "", rs, test.defaultArchitecture)
			omConnectionFactory.SetPostCreateHook(func(connection om.Connection) {
				connection.(*om.MockedOmConnection).SetAgentVersion("12.0.30.7791-1", "")
			})

			checkReconcileSuccessful(ctx, t, reconciler, rs, kubeClient)

			assert.Equal(t, test.wantWarning, hasContainerImageTypeWarning(rs.Status.Warnings), "status warnings: %v", rs.Status.Warnings)
		})
	}
}

func hasContainerImageTypeWarning[W ~string](warnings []W) bool {
	for _, warning := range warnings {
		if strings.Contains(string(warning), architectures.ContainerImageTypeAnnotation) {
			return true
		}
	}
	return false
}

func VerifyStaticContainers(t *testing.T, containers []corev1.Container) {
	agentContainerImage := findContainerImage(containers, util.AgentContainerName)
	require.NotNil(t, agentContainerImage, "Agent container not found")
	assert.Equal(t, "quay.io/mongodb/mongodb-agent:12.0.30.7791-1", agentContainerImage)

	mongoContainerImage := findContainerImage(containers, util.DatabaseContainerName)
	require.NotNil(t, mongoContainerImage, "MongoDB container not found")
	assert.Equal(t, "quay.io/mongodb/mongodb-enterprise-server:@sha256:MONGODB_DATABASE", mongoContainerImage)
}

func findContainerImage(containers []corev1.Container, containerName string) string {
	for _, container := range containers {
		if container.Name == containerName {
			return container.Image
		}
	}
	return ""
}

func buildReplicaSetWithCustomProjectName(rsName string) (*mdbv1.MongoDB, *corev1.ConfigMap, string) {
	configMapName := mock.TestProjectConfigMapName + "-" + rsName
	projectName := om.TestGroupName + "-" + rsName
	return DefaultReplicaSetBuilder().SetName(rsName).SetOpsManagerConfigMapName(configMapName).Build(),
		mock.GetProjectConfigMap(configMapName, projectName, ""), projectName
}

func TestReplicaSetServiceName(t *testing.T) {
	ctx := context.Background()
	rs := DefaultReplicaSetBuilder().SetService("rs-svc").Build()
	rs.Spec.StatefulSetConfiguration = &v1.StatefulSetConfiguration{}
	rs.Spec.StatefulSetConfiguration.SpecWrapper.Spec.ServiceName = "foo"

	reconciler, client, _ := defaultReplicaSetReconciler(ctx, nil, "", "", rs, architectures.NonStatic)

	checkReconcileSuccessful(ctx, t, reconciler, rs, client)
	assert.Equal(t, "foo", rs.ServiceName())
	_, err := client.GetService(ctx, kube.ObjectKey(rs.Namespace, rs.ServiceName()))
	assert.NoError(t, err)
}

func TestReplicaSetCustomServiceAccount(t *testing.T) {
	for _, arch := range []architectures.DefaultArchitecture{architectures.NonStatic, architectures.Static} {
		t.Run(string(arch), func(t *testing.T) {
			ctx := context.Background()
			podSpec := corev1.PodSpec{ServiceAccountName: "test-sa"}
			rs := DefaultReplicaSetBuilder().SetPodSpecTemplate(corev1.PodTemplateSpec{Spec: podSpec}).Build()
			reconciler, client, omConnectionFactory := defaultReplicaSetReconciler(ctx, nil, "", "", rs, arch)
			omConnectionFactory.SetPostCreateHook(func(connection om.Connection) {
				connection.(*om.MockedOmConnection).SetAgentVersion("12.0.30.7791-1", "")
			})

			checkReconcileSuccessful(ctx, t, reconciler, rs, client)

			sts, err := client.GetStatefulSet(ctx, kube.ObjectKey(rs.Namespace, rs.Name))
			require.NoError(t, err)
			assert.Equal(t, podSpec.ServiceAccountName, sts.Spec.Template.Spec.ServiceAccountName)
		})
	}
}

func TestReplicaSetStatefulSetStatus(t *testing.T) {
	for _, arch := range []architectures.DefaultArchitecture{architectures.NonStatic, architectures.Static} {
		t.Run(string(arch), func(t *testing.T) {
			ctx := context.Background()
			rs := DefaultReplicaSetBuilder().SetMembers(2).Build()

			markStsAsReady := false
			omConnectionFactory := om.NewDefaultCachedOMConnectionFactory()
			omConnectionFactory.SetPostCreateHook(func(connection om.Connection) {
				connection.(*om.MockedOmConnection).SetAgentVersion("12.0.30.7791-1", "")
			})
			kubeClient := interceptor.NewClient(
				mock.NewEmptyFakeClientBuilder().WithObjects(rs).WithObjects(mock.GetDefaultResources()...).Build(),
				interceptor.Funcs{
					Get: func(ctx context.Context, client client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						return mock.GetFakeClientInterceptorGetFunc(omConnectionFactory, markStsAsReady, markStsAsReady)(ctx, client, key, obj, opts...)
					},
				})
			reconciler := newReplicaSetReconciler(ctx, kubeClient, nil, "", "", false, false, false, "", "", corev1.PullNever, arch, architectures.ImageTypeUBI9, omConnectionFactory.GetConnectionFunc, nil, certs.CertManagerReadiness{})

			checkReconcilePending(ctx, t, reconciler, rs, "StatefulSet not ready", kubeClient, 3)
			assert.Equal(t, "StatefulSet not ready", rs.Status.Message)
			assert.Equal(t, []status.ResourceNotReady{{
				Kind:    status.StatefulsetKind,
				Name:    rs.Name,
				Message: "Not all the Pods are ready (wanted: 2, updated: 0, ready: 0, current: 0)",
			}}, rs.Status.ResourcesNotReady)

			markStsAsReady = true
			checkReconcileSuccessful(ctx, t, reconciler, rs, kubeClient)
			assert.Empty(t, rs.Status.ResourcesNotReady)
			assert.Empty(t, rs.Status.Message)
		})
	}
}

func TestReplicaSetRecoversFromMissingCredentials(t *testing.T) {
	ctx := context.Background()
	const missingCredentials = "missing-credentials"
	rs := DefaultReplicaSetBuilder().Build()
	rs.Spec.Credentials = missingCredentials
	reconciler, client, _ := defaultReplicaSetReconciler(ctx, nil, "", "", rs, architectures.NonStatic)

	checkReconcileFailed(ctx, t, reconciler, rs, true, fmt.Sprintf(`Error reading Credentials secret: secrets %q not found`, missingCredentials), client)

	rs.Spec.Credentials = mock.TestCredentialsSecretName
	checkReconcileSuccessful(ctx, t, reconciler, rs, client)
}

func TestReplicaSetMembersNotSpecified(t *testing.T) {
	ctx := context.Background()
	rs := DefaultReplicaSetBuilder().SetMembers(0).Build()

	reconciler, client, _ := defaultReplicaSetReconciler(ctx, nil, "", "", rs, architectures.NonStatic)

	msg := "'spec.members' must be specified if type of MongoDB is ReplicaSet"
	checkReconcileFailed(ctx, t, reconciler, rs, false, msg, client)
}

func TestHorizonVerificationTLS(t *testing.T) {
	ctx := context.Background()
	replicaSetHorizons := []mdbv1.MongoDBHorizonConfig{
		{"my-horizon": "my-db.com:12345"},
		{"my-horizon": "my-db.com:12346"},
		{"my-horizon": "my-db.com:12347"},
	}
	rs := DefaultReplicaSetBuilder().SetReplicaSetHorizons(replicaSetHorizons).Build()

	reconciler, client, _ := defaultReplicaSetReconciler(ctx, nil, "", "", rs, architectures.NonStatic)

	msg := "TLS must be enabled in order to use replica set horizons"
	checkReconcileFailed(ctx, t, reconciler, rs, false, msg, client)
}

func TestHorizonVerificationCount(t *testing.T) {
	ctx := context.Background()
	replicaSetHorizons := []mdbv1.MongoDBHorizonConfig{
		{"my-horizon": "my-db.com:12345"},
		{"my-horizon": "my-db.com:12346"},
	}
	rs := DefaultReplicaSetBuilder().
		EnableTLS().
		SetReplicaSetHorizons(replicaSetHorizons).
		Build()

	reconciler, client, _ := defaultReplicaSetReconciler(ctx, nil, "", "", rs, architectures.NonStatic)

	msg := "Number of horizons must be equal to number of members in replica set"
	checkReconcileFailed(ctx, t, reconciler, rs, false, msg, client)
}

// This test is broken as it recreates the object entirely which doesn't keep last members and scales immediately up to 5
// We already have unit tests that checks scaling one member at a time: TestScalingScalesOneMemberAtATime*
// TestScaleUpReplicaSet verifies scaling up for replica set. Statefulset and OM Deployment must be changed accordingly
//func TestScaleUpReplicaSet(t *testing.T) {
//	ctx := context.Background()
//	rs := DefaultReplicaSetBuilder().SetMembers(3).Build()
//
//	reconciler, client, omConnectionFactory := defaultReplicaSetReconciler(ctx, nil, "", "", rs, architectures.NonStatic)
//
//	checkReconcileSuccessful(ctx, t, reconciler, rs, client)
//	set := &appsv1.StatefulSet{}
//	_ = client.Get(ctx, mock.ObjectKeyFromApiObject(rs), set)
//
//	// Now scale up to 5 nodes
//	rs = DefaultReplicaSetBuilder().SetMembers(5).Build()
//	_ = client.Update(ctx, rs)
//
//	checkReconcileSuccessful(ctx, t, reconciler, rs, client)
//
//	updatedSet := &appsv1.StatefulSet{}
//	_ = client.Get(ctx, mock.ObjectKeyFromApiObject(rs), updatedSet)
//
//	// Statefulset is expected to be the same - only number of replicas changed
//	set.Spec.Replicas = util.Int32Ref(int32(5))
//	assert.Equal(t, set.Spec, updatedSet.Spec)
//
//	connection := omConnectionFactory.GetConnection()
//	connection.(*om.MockedOmConnection).CheckDeployment(t, deployment.CreateFromReplicaSet(imageUrlsMock, false, rs), "auth", "tls")
//	connection.(*om.MockedOmConnection).CheckNumberOfUpdateRequests(t, 4)
//}

func TestExposedExternallyReplicaSet(t *testing.T) {
	ctx := context.Background()
	// given
	rs := DefaultReplicaSetBuilder().SetMembers(3).ExposedExternally(nil, nil, nil).Build()

	reconciler, client, omConnectionFactory := defaultReplicaSetReconciler(ctx, nil, "", "", rs, architectures.NonStatic)

	// when
	checkReconcileSuccessful(ctx, t, reconciler, rs, client)

	// then
	// We removed support for single external service named <replicaset-name>-svc-external (round-robin to all pods).
	externalService := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{},
	}
	err := client.Get(ctx, types.NamespacedName{Name: rs.Name + "-svc-external", Namespace: rs.Namespace}, externalService)
	assert.Error(t, err)

	for podNum := range 3 {
		err := client.Get(ctx, types.NamespacedName{Name: fmt.Sprintf("%s-%d-svc-external", rs.Name, podNum), Namespace: rs.Namespace}, externalService)
		assert.NoError(t, err)

		assert.NoError(t, err)
		assert.Equal(t, corev1.ServiceTypeLoadBalancer, externalService.Spec.Type)
		assert.Len(t, externalService.Spec.Ports, 1)
		assert.Equal(t, "mongodb", externalService.Spec.Ports[0].Name)
		assert.Equal(t, 27017, externalService.Spec.Ports[0].TargetPort.IntValue())
	}

	processes := omConnectionFactory.GetConnection().(*om.MockedOmConnection).GetProcesses()
	require.Len(t, processes, 3)
	// check hostnames are pod's headless service FQDNs
	for i, process := range processes {
		assert.Equal(t, fmt.Sprintf("%s-%d.%s-svc.%s.svc.cluster.local", rs.Name, i, rs.Name, rs.Namespace), process.HostName())
	}
}

func TestExposedExternallyReplicaSetExternalDomainInHostnames(t *testing.T) {
	ctx := context.Background()
	externalDomain := "example.com"
	memberCount := 3
	replicaSetName := "rs"
	var expectedHostnames []string
	for i := range memberCount {
		expectedHostnames = append(expectedHostnames, fmt.Sprintf("%s-%d.%s", replicaSetName, i, externalDomain))
	}

	testExposedExternallyReplicaSetExternalDomainInHostnames(ctx, t, replicaSetName, memberCount, externalDomain, expectedHostnames)
}

func testExposedExternallyReplicaSetExternalDomainInHostnames(ctx context.Context, t *testing.T, replicaSetName string, memberCount int, externalDomain string, expectedHostnames []string) {
	rs := DefaultReplicaSetBuilder().SetName(replicaSetName).SetMembers(memberCount).ExposedExternally(nil, nil, &externalDomain).Build()
	reconciler, client, omConnectionFactory := defaultReplicaSetReconciler(ctx, nil, "", "", rs, architectures.NonStatic)
	omConnectionFactory.SetPostCreateHook(func(connection om.Connection) {
		// We set this to mock processes that agents are registering in OM, otherwise reconcile will hang on agent.WaitForRsAgentsToRegister.
		// hostnames are already mocked in markStatefulSetsReady,
		// but we don't have externalDomain information in statefulset alone there, hence we're setting them here
		connection.(*om.MockedOmConnection).Hostnames = expectedHostnames
	})

	checkReconcileSuccessful(ctx, t, reconciler, rs, client)

	processes := omConnectionFactory.GetConnection().(*om.MockedOmConnection).GetProcesses()
	require.Len(t, processes, memberCount)
	// check hostnames are external domain
	for i, process := range processes {
		// process.HostName is created when building automation config using resource spec
		assert.Equal(t, expectedHostnames[i], process.HostName())
	}
}

func TestExposedExternallyReplicaSetWithNodePort(t *testing.T) {
	ctx := context.Background()
	// given
	rs := DefaultReplicaSetBuilder().
		SetMembers(3).
		ExposedExternally(
			&corev1.ServiceSpec{
				Type: corev1.ServiceTypeNodePort,
			},
			map[string]string{"test": "test"},
			nil).
		Build()

	reconciler, client, _ := defaultReplicaSetReconciler(ctx, nil, "", "", rs, architectures.NonStatic)

	// when
	checkReconcileSuccessful(ctx, t, reconciler, rs, client)
	externalService := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{},
	}

	// then
	for podNum := range 3 {
		err := client.Get(ctx, types.NamespacedName{Name: fmt.Sprintf("%s-%d-svc-external", rs.Name, podNum), Namespace: rs.Namespace}, externalService)
		assert.NoError(t, err)

		assert.NoError(t, err)
		assert.Equal(t, corev1.ServiceTypeNodePort, externalService.Spec.Type)
		assert.Len(t, externalService.Spec.Ports, 1)
		assert.Equal(t, "mongodb", externalService.Spec.Ports[0].Name)
		assert.Equal(t, 27017, externalService.Spec.Ports[0].TargetPort.IntValue())
	}
}

func TestCreateReplicaSet_TLS(t *testing.T) {
	ctx := context.Background()
	rs := DefaultReplicaSetBuilder().SetMembers(3).EnableTLS().SetTLSCA("custom-ca").Build()

	reconciler, client, omConnectionFactory := defaultReplicaSetReconciler(ctx, nil, "", "", rs, architectures.NonStatic)
	addKubernetesTlsResources(ctx, client, rs)
	mock.ApproveAllCSRs(ctx, client)
	checkReconcileSuccessful(ctx, t, reconciler, rs, client)

	processes := omConnectionFactory.GetConnection().(*om.MockedOmConnection).GetProcesses()
	assert.Len(t, processes, 3)
	for _, v := range processes {
		assert.NotNil(t, v.TLSConfig())
		assert.Len(t, v.TLSConfig(), 2)
		assert.Equal(t, fmt.Sprintf("%s/%s", util.TLSCertMountPath, pem.ReadHashFromSecret(ctx, reconciler.SecretClient, rs.Namespace, fmt.Sprintf("%s-cert", rs.Name), "", zap.S())), v.TLSConfig()["certificateKeyFile"])
		assert.Equal(t, "requireTLS", v.TLSConfig()["mode"])
	}

	sslConfig := omConnectionFactory.GetConnection().(*om.MockedOmConnection).GetTLS()
	assert.Equal(t, fmt.Sprintf("%s/%s", util.TLSCaMountPath, "ca-pem"), sslConfig["CAFilePath"])
	assert.Equal(t, "OPTIONAL", sslConfig["clientCertificateMode"])
}

// TestCreateDeleteReplicaSet checks that no state is left in OpsManager on removal of the replicaset
func TestCreateDeleteReplicaSet(t *testing.T) {
	testCases := []struct {
		name  string
		build func() *mdbv1.MongoDB
	}{
		{
			name: "WithoutExternalDomain",
			build: func() *mdbv1.MongoDB {
				return DefaultReplicaSetBuilder().Build()
			},
		},
		{
			name: "WithExternalDomain",
			build: func() *mdbv1.MongoDB {
				domain := "cluster.testing"
				return DefaultReplicaSetBuilder().ExposedExternally(nil, nil, &domain).Build()
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			rs := tc.build()

			reconciler, fakeClient, omConnectionFactory := defaultReplicaSetReconciler(ctx, nil, "", "", rs, architectures.NonStatic)

			checkReconcileSuccessful(ctx, t, reconciler, rs, fakeClient)
			omConn := omConnectionFactory.GetConnection()
			mockedOmConn := omConn.(*om.MockedOmConnection)
			mockedOmConn.CleanHistory()

			// Now delete it
			assert.NoError(t, reconciler.OnDelete(ctx, rs, zap.S()))

			// Operator doesn't mutate K8s state, so we don't check its changes, only OM
			mockedOmConn.CheckResourcesDeleted(t)

			mockedOmConn.CheckOrderOfOperations(t,
				reflect.ValueOf(mockedOmConn.ReadUpdateDeployment), reflect.ValueOf(mockedOmConn.ReadAutomationStatus),
				reflect.ValueOf(mockedOmConn.GetHosts), reflect.ValueOf(mockedOmConn.RemoveHost))
		})
	}
}

// TestDeleteReplicaSetWithExternalMembers verifies that deleting a hybrid (mid-migration)
// replica set leaves the Ops Manager automation config and monitored hosts intact, so the
// still-running VM deployment survives. Only feature controls are cleared.
func TestDeleteReplicaSetWithExternalMembers(t *testing.T) {
	ctx := context.Background()
	rs := DefaultReplicaSetBuilder().Build()

	reconciler, fakeClient, omConnectionFactory := defaultReplicaSetReconciler(ctx, nil, "", "", rs, architectures.NonStatic)

	// Reconcile first without external members so that Ops Manager ends up holding a real replica
	// set with monitored hosts, then mark the resource hybrid. Reconciling with external members
	// already set would require seeding the mocked automation config with matching external
	// processes and TLS settings (see checkExternalMembersDrift / validateACForMigration), none of
	// which the deletion path reads: OnDelete only looks at spec.externalMembers.
	checkReconcileSuccessful(ctx, t, reconciler, rs, fakeClient)
	rs.Spec.ExternalMembers = fourExternalMembers()

	mockedOmConn := omConnectionFactory.GetConnection().(*om.MockedOmConnection)

	hostsBefore, err := mockedOmConn.GetHosts(ctx)
	require.NoError(t, err)
	require.NotEmpty(t, hostsBefore.Results, "precondition: the replica set is monitored in OM")

	mockedOmConn.CleanHistory()

	require.NoError(t, reconciler.OnDelete(ctx, rs, zap.S()))

	// The replica set and its processes must still be in the automation config.
	d, err := mockedOmConn.ReadDeployment(ctx)
	require.NoError(t, err)
	assert.NotEmpty(t, d.GetReplicaSets(), "replica set must stay in the automation config")
	assert.NotEmpty(t, d.GetProcessNames(om.ReplicaSet{}, rs.Name), "processes must stay in the automation config")

	// Monitoring must be untouched.
	hostsAfter, err := mockedOmConn.GetHosts(ctx)
	require.NoError(t, err)
	assert.Equal(t, hostsBefore.Results, hostsAfter.Results, "monitored hosts must not be deregistered")

	// None of the destructive cleanup operations may have happened.
	mockedOmConn.CheckOperationsDidntHappen(t,
		reflect.ValueOf(mockedOmConn.ReadUpdateDeployment),
		reflect.ValueOf(mockedOmConn.RemoveHost))

	// Feature controls must have been cleared.
	cf, err := mockedOmConn.GetControlledFeature(ctx)
	require.NoError(t, err)
	assert.Equal(t, util.OperatorName, cf.ManagementSystem.Name)
	assert.NotNil(t, cf.Policies)
	assert.Empty(t, cf.Policies)
}

func TestReplicaSetScramUpgradeDowngrade(t *testing.T) {
	ctx := context.Background()
	rs := DefaultReplicaSetBuilder().SetVersion("4.0.0").EnableAuth().SetAuthModes([]mdbv1.AuthMode{"SCRAM"}).Build()

	reconciler, client, omConnectionFactory := defaultReplicaSetReconciler(ctx, nil, "", "", rs, architectures.NonStatic)

	checkReconcileSuccessful(ctx, t, reconciler, rs, client)

	ac, _ := omConnectionFactory.GetConnection().ReadAutomationConfig(ctx)
	assert.Contains(t, ac.Auth.AutoAuthMechanisms, string(authentication.ScramSha256))

	// downgrade to version that will not use SCRAM-SHA-256
	rs.Spec.Version = "3.6.9"

	_ = client.Update(ctx, rs)

	checkReconcileFailed(ctx, t, reconciler, rs, false, "Unable to downgrade to SCRAM-SHA-1 when SCRAM-SHA-256 has been enabled", client)
}

func TestChangingFCVReplicaSet(t *testing.T) {
	ctx := context.Background()
	rs := DefaultReplicaSetBuilder().SetVersion("4.0.0").Build()
	reconciler, cl, _ := defaultReplicaSetReconciler(ctx, nil, "", "", rs, architectures.NonStatic)

	// Helper function to update and verify FCV
	verifyFCV := func(version, expectedFCV string, fcvOverride *string, t *testing.T) {
		if fcvOverride != nil {
			rs.Spec.FeatureCompatibilityVersion = fcvOverride
		}

		rs.Spec.Version = version
		_ = cl.Update(ctx, rs)
		checkReconcileSuccessful(ctx, t, reconciler, rs, cl)
		assert.Equal(t, expectedFCV, rs.Status.FeatureCompatibilityVersion)
	}

	testFCVsCases(t, verifyFCV)
}

func TestReplicaSetCustomPodSpecTemplate(t *testing.T) {
	ctx := context.Background()
	podSpec := corev1.PodSpec{
		NodeName: "some-node-name",
		Hostname: "some-host-name",
		Containers: []corev1.Container{{
			Name:  "my-custom-container",
			Image: "my-custom-image",
			VolumeMounts: []corev1.VolumeMount{{
				Name: "my-volume-mount",
			}},
		}},
		RestartPolicy: corev1.RestartPolicyAlways,
	}

	rs := DefaultReplicaSetBuilder().EnableTLS().SetTLSCA("custom-ca").SetPodSpecTemplate(corev1.PodTemplateSpec{
		Spec: podSpec,
	}).Build()

	reconciler, client, _ := defaultReplicaSetReconciler(ctx, nil, "", "", rs, architectures.NonStatic)

	addKubernetesTlsResources(ctx, client, rs)

	checkReconcileSuccessful(ctx, t, reconciler, rs, client)

	// read the stateful set that was created by the operator
	statefulSet, err := client.GetStatefulSet(ctx, mock.ObjectKeyFromApiObject(rs))
	assert.NoError(t, err)

	assertPodSpecSts(t, &statefulSet, podSpec.NodeName, podSpec.Hostname, podSpec.RestartPolicy, architectures.NonStatic)

	podSpecTemplate := statefulSet.Spec.Template.Spec
	assert.Len(t, podSpecTemplate.Containers, 2, "Should have 2 containers now")
	assert.Equal(t, util.DatabaseContainerName, podSpecTemplate.Containers[0].Name, "Database container should always be first")
	assert.Equal(t, "my-custom-container", podSpecTemplate.Containers[1].Name, "Custom container should be second")
}

func TestReplicaSetCustomPodSpecTemplateStatic(t *testing.T) {
	ctx := context.Background()

	podSpec := corev1.PodSpec{
		NodeName: "some-node-name",
		Hostname: "some-host-name",
		Containers: []corev1.Container{{
			Name:  "my-custom-container",
			Image: "my-custom-image",
			VolumeMounts: []corev1.VolumeMount{{
				Name: "my-volume-mount",
			}},
		}},
		RestartPolicy: corev1.RestartPolicyAlways,
	}

	rs := DefaultReplicaSetBuilder().EnableTLS().SetTLSCA("custom-ca").SetPodSpecTemplate(corev1.PodTemplateSpec{
		Spec: podSpec,
	}).Build()

	reconciler, client, _ := defaultReplicaSetReconciler(ctx, nil, "", "", rs, architectures.Static)

	addKubernetesTlsResources(ctx, client, rs)

	checkReconcileSuccessful(ctx, t, reconciler, rs, client)

	// read the stateful set that was created by the operator
	statefulSet, err := client.GetStatefulSet(ctx, mock.ObjectKeyFromApiObject(rs))
	assert.NoError(t, err)

	assertPodSpecSts(t, &statefulSet, podSpec.NodeName, podSpec.Hostname, podSpec.RestartPolicy, architectures.Static)

	podSpecTemplate := statefulSet.Spec.Template.Spec
	assert.Len(t, podSpecTemplate.Containers, 3, "Should have 3 containers now")
	assert.Equal(t, util.AgentContainerName, podSpecTemplate.Containers[0].Name, "Agent container should be first alphabetically")
	assert.Equal(t, "my-custom-container", podSpecTemplate.Containers[len(podSpecTemplate.Containers)-1].Name, "Custom container should be last")
}

func TestFeatureControlPolicyAndTagAddedWithNewerOpsManager(t *testing.T) {
	ctx := context.Background()
	rs := DefaultReplicaSetBuilder().Build()

	omConnectionFactory := om.NewCachedOMConnectionFactory(omConnectionFactoryFuncSettingVersion())
	fakeClient := mock.NewDefaultFakeClientWithOMConnectionFactory(omConnectionFactory, rs)
	reconciler := newReplicaSetReconciler(ctx, fakeClient, nil, "fake-initDatabaseNonStaticImageVersion", "fake-databaseNonStaticImageVersion", false, false, false, "", "", corev1.PullNever, architectures.NonStatic, architectures.ImageTypeUBI9, omConnectionFactory.GetConnectionFunc, nil, certs.CertManagerReadiness{})

	checkReconcileSuccessful(ctx, t, reconciler, rs, fakeClient)

	mockedConn := omConnectionFactory.GetConnection()
	cf, _ := mockedConn.GetControlledFeature(ctx)

	assert.Len(t, cf.Policies, 3)
	assert.Equal(t, cf.ManagementSystem.Version, util.OperatorVersion)
	assert.Equal(t, cf.ManagementSystem.Name, util.OperatorName)

	project := mockedConn.(*om.MockedOmConnection).FindGroup("my-project")
	assert.Contains(t, project.Tags, util.OmGroupExternallyManagedTag)
}

func TestFeatureControlPolicyNoAuthNewerOpsManager(t *testing.T) {
	ctx := context.Background()
	rsBuilder := DefaultReplicaSetBuilder()
	rsBuilder.Spec.Security = nil

	rs := rsBuilder.Build()

	omConnectionFactory := om.NewCachedOMConnectionFactory(omConnectionFactoryFuncSettingVersion())
	fakeClient := mock.NewDefaultFakeClientWithOMConnectionFactory(omConnectionFactory, rs)
	reconciler := newReplicaSetReconciler(ctx, fakeClient, nil, "fake-initDatabaseNonStaticImageVersion", "fake-databaseNonStaticImageVersion", false, false, false, "", "", corev1.PullNever, architectures.NonStatic, architectures.ImageTypeUBI9, omConnectionFactory.GetConnectionFunc, nil, certs.CertManagerReadiness{})

	checkReconcileSuccessful(ctx, t, reconciler, rs, fakeClient)

	mockedConn := omConnectionFactory.GetConnection()
	cf, _ := mockedConn.GetControlledFeature(ctx)

	assert.Len(t, cf.Policies, 2)
	assert.Equal(t, cf.ManagementSystem.Version, util.OperatorVersion)
	assert.Equal(t, cf.ManagementSystem.Name, util.OperatorName)
	assert.Equal(t, cf.Policies[0].PolicyType, controlledfeature.ExternallyManaged)
	assert.Equal(t, cf.Policies[1].PolicyType, controlledfeature.DisableMongodVersion)
	assert.Len(t, cf.Policies[0].DisabledParams, 0)
}

func TestScalingScalesOneMemberAtATime_WhenScalingDown(t *testing.T) {
	ctx := context.Background()
	rs := DefaultReplicaSetBuilder().SetMembers(5).Build()
	reconciler, client, omConnectionFactory := defaultReplicaSetReconciler(ctx, nil, "", "", rs, architectures.NonStatic)
	// perform initial reconciliation so we are not creating a new resource
	checkReconcileSuccessful(ctx, t, reconciler, rs, client)

	// scale down from 5 to 3 members
	rs.Spec.Members = 3

	err := client.Update(ctx, rs)
	assert.NoError(t, err)

	res, err := reconciler.Reconcile(ctx, requestFromObject(rs))

	assert.NoError(t, err)
	assert.Equal(t, time.Duration(10000000000), res.RequeueAfter, "Scaling from 5 -> 4 should enqueue another reconciliation")

	assertCorrectNumberOfMembersAndProcesses(ctx, t, 4, rs, client, omConnectionFactory.GetConnection(), "We should have updated the status with the intermediate value of 4")

	res, err = reconciler.Reconcile(ctx, requestFromObject(rs))
	assert.NoError(t, err)
	assert.Equal(t, util.TWENTY_FOUR_HOURS, res.RequeueAfter, "Once we reach the target value, we should not scale anymore")

	assertCorrectNumberOfMembersAndProcesses(ctx, t, 3, rs, client, omConnectionFactory.GetConnection(), "The members should now be set to the final desired value")
}

func TestScalingScalesOneMemberAtATime_WhenScalingUp(t *testing.T) {
	ctx := context.Background()
	rs := DefaultReplicaSetBuilder().SetMembers(1).Build()
	reconciler, client, omConnectionFactory := defaultReplicaSetReconciler(ctx, nil, "", "", rs, architectures.NonStatic)
	// perform initial reconciliation so we are not creating a new resource
	checkReconcileSuccessful(ctx, t, reconciler, rs, client)

	// scale up from 1 to 3 members
	rs.Spec.Members = 3

	err := client.Update(ctx, rs)
	assert.NoError(t, err)

	res, err := reconciler.Reconcile(ctx, requestFromObject(rs))
	assert.NoError(t, err)

	assert.Equal(t, time.Duration(10000000000), res.RequeueAfter, "Scaling from 1 -> 3 should enqueue another reconciliation")

	assertCorrectNumberOfMembersAndProcesses(ctx, t, 2, rs, client, omConnectionFactory.GetConnection(), "We should have updated the status with the intermediate value of 2")

	res, err = reconciler.Reconcile(ctx, requestFromObject(rs))
	assert.NoError(t, err)

	assertCorrectNumberOfMembersAndProcesses(ctx, t, 3, rs, client, omConnectionFactory.GetConnection(), "Once we reach the target value, we should not scale anymore")
}

func TestReplicaSetPortIsConfigurable_WithAdditionalMongoConfig(t *testing.T) {
	ctx := context.Background()
	config := mdbv1.NewAdditionalMongodConfig("net.port", 30000)
	rs := mdbv1.NewReplicaSetBuilder().
		SetNamespace(mock.TestNamespace).
		SetAdditionalConfig(config).
		SetConnectionSpec(testConnectionSpec()).
		Build()

	reconciler, client, _ := defaultReplicaSetReconciler(ctx, nil, "", "", rs, architectures.NonStatic)

	checkReconcileSuccessful(ctx, t, reconciler, rs, client)

	svc, err := client.GetService(ctx, kube.ObjectKey(rs.Namespace, rs.ServiceName()))
	assert.NoError(t, err)
	assert.Equal(t, int32(30000), svc.Spec.Ports[0].Port)
}

// TestReplicaSet_ConfigMapAndSecretWatched verifies that config map and secret are added to the internal
// map that allows to watch them for changes
func TestReplicaSet_ConfigMapAndSecretWatched(t *testing.T) {
	ctx := context.Background()
	rs := DefaultReplicaSetBuilder().Build()

	reconciler, client, _ := defaultReplicaSetReconciler(ctx, nil, "", "", rs, architectures.NonStatic)

	checkReconcileSuccessful(ctx, t, reconciler, rs, client)
	require.NoError(t, client.Get(ctx, rs.ObjectKey(), rs))
	require.NotEmpty(t, rs.Status.ProjectId)

	expected := map[watch.Object][]types.NamespacedName{
		{ResourceType: watch.ConfigMap, Resource: kube.ObjectKey(mock.TestNamespace, mock.TestProjectConfigMapName)}:    {kube.ObjectKey(mock.TestNamespace, rs.Name)},
		{ResourceType: watch.Secret, Resource: kube.ObjectKey(mock.TestNamespace, rs.Spec.Credentials)}:                 {kube.ObjectKey(mock.TestNamespace, rs.Name)},
		{ResourceType: watch.Secret, Resource: kube.ObjectKey(mock.TestNamespace, rs.Status.ProjectId+"-group-secret")}: {rs.ObjectKey()},
	}

	assert.Equal(t, reconciler.resourceWatcher.GetWatchedResources(), expected)
}

// TestTLSResourcesAreWatchedAndUnwatched verifies that TLS config map and secret are added to the internal
// map that allows to watch them for changes
func TestTLSResourcesAreWatchedAndUnwatched(t *testing.T) {
	ctx := context.Background()
	rs := DefaultReplicaSetBuilder().EnableTLS().SetTLSCA("custom-ca").Build()

	reconciler, client, _ := defaultReplicaSetReconciler(ctx, nil, "", "", rs, architectures.NonStatic)

	addKubernetesTlsResources(ctx, client, rs)
	checkReconcileSuccessful(ctx, t, reconciler, rs, client)
	require.NoError(t, client.Get(ctx, rs.ObjectKey(), rs))

	expected := map[watch.Object][]types.NamespacedName{
		{ResourceType: watch.ConfigMap, Resource: kube.ObjectKey(mock.TestNamespace, mock.TestProjectConfigMapName)}:    {kube.ObjectKey(mock.TestNamespace, rs.Name)},
		{ResourceType: watch.Secret, Resource: kube.ObjectKey(mock.TestNamespace, rs.Spec.Credentials)}:                 {kube.ObjectKey(mock.TestNamespace, rs.Name)},
		{ResourceType: watch.ConfigMap, Resource: kube.ObjectKey(mock.TestNamespace, "custom-ca")}:                      {kube.ObjectKey(mock.TestNamespace, rs.Name)},
		{ResourceType: watch.Secret, Resource: kube.ObjectKey(mock.TestNamespace, rs.GetName()+"-cert")}:                {kube.ObjectKey(mock.TestNamespace, rs.Name)},
		{ResourceType: watch.Secret, Resource: kube.ObjectKey(mock.TestNamespace, rs.Status.ProjectId+"-group-secret")}: {rs.ObjectKey()},
	}

	assert.Equal(t, reconciler.resourceWatcher.GetWatchedResources(), expected)

	rs.Spec.Security.TLSConfig.Enabled = false
	checkReconcileSuccessful(ctx, t, reconciler, rs, client)

	expected = map[watch.Object][]types.NamespacedName{
		{ResourceType: watch.ConfigMap, Resource: kube.ObjectKey(mock.TestNamespace, mock.TestProjectConfigMapName)}:    {kube.ObjectKey(mock.TestNamespace, rs.Name)},
		{ResourceType: watch.Secret, Resource: kube.ObjectKey(mock.TestNamespace, rs.Spec.Credentials)}:                 {kube.ObjectKey(mock.TestNamespace, rs.Name)},
		{ResourceType: watch.Secret, Resource: kube.ObjectKey(mock.TestNamespace, rs.Status.ProjectId+"-group-secret")}: {rs.ObjectKey()},
	}

	assert.Equal(t, reconciler.resourceWatcher.GetWatchedResources(), expected)
}

func TestBackupConfiguration_ReplicaSet(t *testing.T) {
	ctx := context.Background()
	rs := mdbv1.NewReplicaSetBuilder().
		SetNamespace(mock.TestNamespace).
		SetConnectionSpec(testConnectionSpec()).
		SetBackup(mdbv1.Backup{
			Mode: "enabled",
		}).
		Build()

	reconciler, client, omConnectionFactory := defaultReplicaSetReconciler(ctx, nil, "", "", rs, architectures.NonStatic)
	uuidStr := uuid.New().String()
	// configure backup for this project in Ops Manager in the mocked connection
	omConnectionFactory.SetPostCreateHook(func(connection om.Connection) {
		_, err := connection.UpdateBackupConfig(ctx, &backup.Config{
			ClusterId: uuidStr,
			Status:    backup.Inactive,
		})

		assert.NoError(t, err)

		// add corresponding host cluster.
		connection.(*om.MockedOmConnection).BackupHostClusters[uuidStr] = &backup.HostCluster{
			ReplicaSetName: rs.Name,
			ClusterName:    rs.Name,
			TypeName:       "REPLICA_SET",
		}
	})

	t.Run("Backup can be started", func(t *testing.T) {
		checkReconcileSuccessful(ctx, t, reconciler, rs, client)

		configResponse, _ := omConnectionFactory.GetConnection().ReadBackupConfigs(ctx)
		assert.Len(t, configResponse.Configs, 1)

		config := configResponse.Configs[0]

		assert.Equal(t, backup.Started, config.Status)
		assert.Equal(t, uuidStr, config.ClusterId)
		assert.Equal(t, "PRIMARY", config.SyncSource)
	})

	t.Run("Backup snapshot schedule tests", backupSnapshotScheduleTests(rs, client, reconciler, omConnectionFactory, uuidStr))

	t.Run("Backup can be stopped", func(t *testing.T) {
		rs.Spec.Backup.Mode = "disabled"
		err := client.Update(ctx, rs)
		assert.NoError(t, err)

		checkReconcileSuccessful(ctx, t, reconciler, rs, client)

		configResponse, _ := omConnectionFactory.GetConnection().ReadBackupConfigs(ctx)
		assert.Len(t, configResponse.Configs, 1)

		config := configResponse.Configs[0]

		assert.Equal(t, backup.Stopped, config.Status)
		assert.Equal(t, uuidStr, config.ClusterId)
		assert.Equal(t, "PRIMARY", config.SyncSource)
	})

	t.Run("Backup can be terminated", func(t *testing.T) {
		rs.Spec.Backup.Mode = "terminated"
		err := client.Update(ctx, rs)
		assert.NoError(t, err)

		checkReconcileSuccessful(ctx, t, reconciler, rs, client)

		configResponse, _ := omConnectionFactory.GetConnection().ReadBackupConfigs(ctx)
		assert.Len(t, configResponse.Configs, 1)

		config := configResponse.Configs[0]

		assert.Equal(t, backup.Terminating, config.Status)
		assert.Equal(t, uuidStr, config.ClusterId)
		assert.Equal(t, "PRIMARY", config.SyncSource)
	})
}

func TestReplicaSetAgentVersionMapping(t *testing.T) {
	ctx := context.Background()
	defaultResource := DefaultReplicaSetBuilder().Build()
	// Go couldn't infer correctly that *ReconcileMongoDbReplicaSet implemented *reconciler.Reconciler interface
	// without this anonymous function
	reconcilerFactory := func(rs *mdbv1.MongoDB, arch architectures.DefaultArchitecture) (reconcile.Reconciler, kubernetesClient.Client) {
		r, client, _ := defaultReplicaSetReconciler(ctx, nil, "", "", rs, arch)
		return r, client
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

	overridenResource := DefaultReplicaSetBuilder().SetPodSpecTemplate(podTemplate).Build()
	overridenResources := testReconciliationResources{
		Resource:          overridenResource,
		ReconcilerFactory: reconcilerFactory,
	}

	agentVersionMappingTest(ctx, t, defaultResources, overridenResources)
}

func TestHandlePVCResize(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		statefulSet := &appsv1.StatefulSet{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "example-sts",
				Namespace: "default",
			},
			Spec: appsv1.StatefulSetSpec{
				Replicas: new(int32(3)),
				VolumeClaimTemplates: []corev1.PersistentVolumeClaim{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "data-pvc",
						},
						Spec: corev1.PersistentVolumeClaimSpec{
							Resources: corev1.VolumeResourceRequirements{
								Requests: corev1.ResourceList{
									corev1.ResourceStorage: resource.MustParse("1Gi"),
								},
							},
						},
					},
				},
			},
		}

		p := &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "data-pvc-example-sts-0",
				Namespace: "default",
			},
			Spec: corev1.PersistentVolumeClaimSpec{Resources: corev1.VolumeResourceRequirements{Requests: map[corev1.ResourceName]resource.Quantity{corev1.ResourceStorage: resource.MustParse("1Gi")}}},
			Status: corev1.PersistentVolumeClaimStatus{
				Capacity: corev1.ResourceList{
					corev1.ResourceStorage: resource.MustParse("1Gi"),
				},
			},
		}

		ctx := context.TODO()
		logger := zap.NewExample().Sugar()
		reconciledResource := DefaultReplicaSetBuilder().SetName("temple").Build()

		memberClient, _ := setupClients(t, ctx, p, statefulSet, reconciledResource)

		// *** "PVC Phase: No Action" ***
		testPhaseNoActionRequired(t, ctx, memberClient, statefulSet, logger)

		// *** "PVC Phase: No Action, Storage Increase Detected" ***
		testPVCResizeStarted(t, ctx, memberClient, reconciledResource, statefulSet, logger)

		// *** "PVC Phase: PVCResize, Still Resizing" ***
		testPVCStillResizing(t, ctx, memberClient, reconciledResource, statefulSet, logger)

		// *** "PVC Phase: PVCResize, Finished Resizing ***
		testPVCFinishedResizing(t, ctx, memberClient, p, reconciledResource, statefulSet, logger)
	})
}

// TestReplicaSetReconciler_PVCStatusClearedAfterSuccessfulResize verifies that after a full PVC
// resize cycle the reconciler clears the stale PVC status entry from the CRD status.
// This complements TestHandlePVCResize (which only unit-tests HandlePVCResize) by going through
// the full Reconcile path and asserting the final updateStatus call clears the field.
func TestReplicaSetReconciler_PVCStatusClearedAfterSuccessfulResize(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		podSpec := newDefaultPodSpec()
		podSpec.Persistence = &v1.Persistence{SingleConfig: &v1.PersistenceConfig{Storage: "1Gi"}}
		rs := DefaultReplicaSetBuilder().
			SetPersistent(new(true)).
			SetPodSpec(&podSpec).
			Build()

		reconciler, kubeClient, _ := defaultReplicaSetReconciler(ctx, nil, "", "", rs, architectures.NonStatic)
		checkReconcileSuccessful(ctx, t, reconciler, rs, kubeClient)

		// Read the STS the reconciler created and manufacture the matching PVCs
		// (in a real cluster the StatefulSet controller would do this automatically).
		sts, err := kubeClient.GetStatefulSet(ctx, kube.ObjectKey(rs.Namespace, rs.Name))
		require.NoError(t, err)
		pvcs := createPVCs(t, sts, kubeClient)

		// Trigger a resize by increasing the storage in the spec.
		rs.Spec.PodSpec.Persistence = &v1.Persistence{SingleConfig: &v1.PersistenceConfig{Storage: "2Gi"}}
		err = kubeClient.Update(ctx, rs)
		require.NoError(t, err)

		// Reconcile 1: resize detected; PVCs are patched but Capacity not yet updated.
		_, err = reconciler.Reconcile(ctx, requestFromObject(rs))
		require.NoError(t, err)
		require.NoError(t, kubeClient.Get(ctx, kube.ObjectKey(rs.Namespace, rs.Name), rs))
		require.Equal(t, pvc.PhasePVCResize, rs.Status.PVCs[0].Phase)

		// Simulate Kubernetes completing the PVC resize.
		for i := range pvcs {
			setPVCWithUpdatedResource(ctx, t, kubeClient, &pvcs[i])
		}

		// Reconcile 2: PVCs done; STS orphaned and recreated; reconcile completes successfully.
		// The final updateStatus must clear the stale PVC status entry.
		_, err = reconciler.Reconcile(ctx, requestFromObject(rs))
		require.NoError(t, err)
		require.NoError(t, kubeClient.Get(ctx, kube.ObjectKey(rs.Namespace, rs.Name), rs))

		assert.Nil(t, rs.Status.PVCs, "PVC status must be cleared after a successful resize")
	})
}

// ===== Test for state and vault annotations handling in replicaset controller =====

// TestReplicaSetAnnotations_WrittenOnSuccess verifies that lastAchievedSpec annotation is written after successful
// reconciliation.
func TestReplicaSetAnnotations_WrittenOnSuccess(t *testing.T) {
	ctx := context.Background()
	rs := DefaultReplicaSetBuilder().Build()

	reconciler, client, _ := defaultReplicaSetReconciler(ctx, nil, "", "", rs, architectures.NonStatic)

	checkReconcileSuccessful(ctx, t, reconciler, rs, client)

	err := client.Get(ctx, rs.ObjectKey(), rs)
	require.NoError(t, err)

	require.Contains(t, rs.Annotations, util.LastAchievedSpec,
		"lastAchievedSpec annotation should be written on successful reconciliation")

	var lastSpec mdbv1.MongoDbSpec
	err = json.Unmarshal([]byte(rs.Annotations[util.LastAchievedSpec]), &lastSpec)
	require.NoError(t, err)
	assert.Equal(t, 3, lastSpec.Members)
	assert.Equal(t, "4.0.0", lastSpec.Version)
}

// TestReplicaSetAnnotations_NotWrittenOnFailure verifies that lastAchievedSpec annotation
// is NOT written when reconciliation fails.
func TestReplicaSetAnnotations_NotWrittenOnFailure(t *testing.T) {
	ctx := context.Background()
	rs := DefaultReplicaSetBuilder().Build()

	// Setup without credentials secret to cause failure
	kubeClient := mock.NewEmptyFakeClientBuilder().
		WithObjects(rs).
		WithObjects(mock.GetProjectConfigMap(mock.TestProjectConfigMapName, "testProject", "testOrg")).
		Build()

	reconciler := newReplicaSetReconciler(ctx, kubeClient, nil, "", "", false, false, false, "", "", corev1.PullNever, architectures.NonStatic, architectures.ImageTypeUBI9, nil, nil, certs.CertManagerReadiness{})

	_, err := reconciler.Reconcile(ctx, requestFromObject(rs))
	require.NoError(t, err, "Reconcile should not return error (error captured in status)")

	err = kubeClient.Get(ctx, rs.ObjectKey(), rs)
	require.NoError(t, err)

	assert.NotEqual(t, status.PhaseRunning, rs.Status.Phase)

	assert.NotContains(t, rs.Annotations, util.LastAchievedSpec,
		"lastAchievedSpec should NOT be written when reconciliation fails")
}

// TestReplicaSetAnnotations_PreservedOnSubsequentFailure verifies that annotations from a previous successful
// reconciliation are preserved when a later reconciliation fails.
func TestReplicaSetAnnotations_PreservedOnSubsequentFailure(t *testing.T) {
	ctx := context.Background()
	rs := DefaultReplicaSetBuilder().Build()

	reconciler, kubeClient, _ := defaultReplicaSetReconciler(ctx, nil, "", "", rs, architectures.NonStatic)

	_, err := reconciler.Reconcile(ctx, requestFromObject(rs))
	require.NoError(t, err)

	err = kubeClient.Get(ctx, rs.ObjectKey(), rs)
	require.NoError(t, err)
	require.Contains(t, rs.Annotations, util.LastAchievedSpec)

	originalLastAchievedSpec := rs.Annotations[util.LastAchievedSpec]

	// Delete credentials to cause failure
	credentialsSecret := mock.GetCredentialsSecret("testUser", "testApiKey")
	err = kubeClient.Delete(ctx, credentialsSecret)
	require.NoError(t, err)

	rs.Spec.Members = 5
	err = kubeClient.Update(ctx, rs)
	require.NoError(t, err)

	_, err = reconciler.Reconcile(ctx, requestFromObject(rs))
	require.NoError(t, err)

	err = kubeClient.Get(ctx, rs.ObjectKey(), rs)
	require.NoError(t, err)

	assert.Contains(t, rs.Annotations, util.LastAchievedSpec)
	assert.NotEqual(t, status.PhaseRunning, rs.Status.Phase)
	assert.Equal(t, originalLastAchievedSpec, rs.Annotations[util.LastAchievedSpec],
		"lastAchievedSpec should remain unchanged when reconciliation fails")

	var lastSpec mdbv1.MongoDbSpec
	err = json.Unmarshal([]byte(rs.Annotations[util.LastAchievedSpec]), &lastSpec)
	require.NoError(t, err)
	assert.Equal(t, 3, lastSpec.Members,
		"Should still reflect previous successful state (3 members, not 5)")
}

func TestVaultAnnotationsIncludeResolvedAgentProject(t *testing.T) {
	t.Setenv("SECRET_BACKEND", vault.VaultBackend)
	for _, oldProjectID := range []string{"", "old-project"} {
		t.Run("status project="+oldProjectID, func(t *testing.T) {
			rs := DefaultReplicaSetBuilder().Build()
			rs.Status.ProjectId = oldProjectID
			keyPath := "/v1/secret/metadata/custom-database/" + rs.Namespace + "/resolved-project-group-secret"
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if req.URL.Path != keyPath {
					http.NotFound(w, req)
					return
				}
				_, _ = w.Write([]byte(`{"data":{"current_version":7}}`))
			}))
			t.Cleanup(server.Close)
			vaultClient, err := vault.NewVaultClientForTesting(server.URL, "test-token", vault.VaultConfiguration{DatabaseSecretPath: "custom-database"})
			require.NoError(t, err)
			helper := ReplicaSetReconcilerHelper{
				resource:   rs,
				reconciler: &ReconcileMongoDbReplicaSet{ReconcileCommonController: &ReconcileCommonController{SecretClient: secrets.SecretClient{VaultClient: vaultClient}}},
			}
			assert.Equal(t, map[string]string{"resolved-project-group-secret": "7"}, helper.getVaultAnnotations("resolved-project"))
		})
	}
}

// TestVaultAnnotations_NotWrittenWhenDisabled verifies that vault annotations are NOT
// written when vault backend is disabled.
func TestVaultAnnotations_NotWrittenWhenDisabled(t *testing.T) {
	ctx := context.Background()
	rs := DefaultReplicaSetBuilder().Build()

	t.Setenv("SECRET_BACKEND", "K8S_SECRET_BACKEND")

	reconciler, client, _ := defaultReplicaSetReconciler(ctx, nil, "", "", rs, architectures.NonStatic)

	checkReconcileSuccessful(ctx, t, reconciler, rs, client)

	err := client.Get(ctx, rs.ObjectKey(), rs)
	require.NoError(t, err)

	require.Contains(t, rs.Annotations, util.LastAchievedSpec,
		"lastAchievedSpec should be written even when vault is disabled")

	// Vault annotations would be simple secret names like "my-secret": "5"
	for key := range rs.Annotations {
		if key == util.LastAchievedSpec {
			continue
		}
		assert.NotRegexp(t, "^[a-z0-9-]+$", key,
			"Should not have simple secret name annotations when vault disabled - found: %s", key)
	}
}

func TestReplicasetRoleAnnotationIsSet(t *testing.T) {
	ctx := context.Background()

	role := mdbv1.MongoDBRole{
		Role: "embedded-role",
		Db:   "admin",
		Roles: []mdbv1.InheritedRole{{
			Db:   "admin",
			Role: "read",
		}},
	}

	rs := DefaultReplicaSetBuilder().SetRoles([]mdbv1.MongoDBRole{role}).Build()
	reconciler, client, omConnectionFactory := defaultReplicaSetReconciler(ctx, nil, "", "", rs, architectures.NonStatic)

	checkReconcileSuccessful(ctx, t, reconciler, rs, client)

	roleString, _ := json.Marshal([]string{"embedded-role@admin"})

	// Assert that the member ids are saved in the annotation
	assert.Equal(t, rs.GetAnnotations()[util.LastConfiguredRoles], string(roleString))

	roles := omConnectionFactory.GetConnection().(*om.MockedOmConnection).GetRoles()
	assert.Len(t, roles, 1)

	rs.GetSecurity().Roles = []mdbv1.MongoDBRole{}
	err := client.Update(ctx, rs)
	assert.NoError(t, err)

	checkReconcileSuccessful(ctx, t, reconciler, rs, client)

	// Assert that the roles annotation is updated and role is removed
	assert.Equal(t, rs.GetAnnotations()[util.LastConfiguredRoles], "[]")

	roles = omConnectionFactory.GetConnection().(*om.MockedOmConnection).GetRoles()
	assert.Len(t, roles, 0)
}

func testPVCFinishedResizing(t *testing.T, ctx context.Context, memberClient kubernetesClient.Client, p *corev1.PersistentVolumeClaim, reconciledResource *mdbv1.MongoDB, statefulSet *appsv1.StatefulSet, logger *zap.SugaredLogger) {
	// Simulate that the PVC has finished resizing
	setPVCWithUpdatedResource(ctx, t, memberClient, p)

	st := create.HandlePVCResize(ctx, memberClient, statefulSet, logger)

	assert.Equal(t, status.PhaseRunning, st.Phase())
	assert.Equal(t, &status.PVC{Phase: pvc.PhaseSTSOrphaned, StatefulsetName: "example-sts"}, getPVCOption(st))
	// mirror reconciler.updateStatus() action, a new reconcile starts and the next step runs
	reconciledResource.UpdateStatus(status.PhaseRunning, st.StatusOptions()...)

	// *** "No Storage Change, No Action Required" ***
	statefulSet.Spec.VolumeClaimTemplates[0].Spec.Resources.Requests[corev1.ResourceStorage] = resource.MustParse("1Gi")
	st = create.HandlePVCResize(ctx, memberClient, statefulSet, logger)

	assert.Equal(t, status.PhaseRunning, st.Phase())

	// Make sure the statefulset does not exist
	stsToRetrieve := appsv1.StatefulSet{}
	err := memberClient.Get(ctx, kube.ObjectKey(statefulSet.Namespace, statefulSet.Name), &stsToRetrieve)
	if !apiErrors.IsNotFound(err) {
		t.Fatal("STS should not be around anymore!")
	}
}

func testPVCStillResizing(t *testing.T, ctx context.Context, memberClient kubernetesClient.Client, reconciledResource *mdbv1.MongoDB, statefulSet *appsv1.StatefulSet, logger *zap.SugaredLogger) {
	// Simulate that the PVC is still resizing by not updating the Capacity in the PVC status

	// Call the HandlePVCResize function
	st := create.HandlePVCResize(ctx, memberClient, statefulSet, logger)

	// Verify the function returns Pending
	assert.Equal(t, status.PhasePending, st.Phase())
	// Verify that the PVC resize is still ongoing
	assert.Equal(t, &status.PVC{Phase: pvc.PhasePVCResize, StatefulsetName: "example-sts"}, getPVCOption(st))

	// mirror reconciler.updateStatus() action, a new reconcile starts and the next step runs
	reconciledResource.UpdateStatus(status.PhasePending, status.NewPVCsStatusOption(getPVCOption(st)))
}

func testPVCResizeStarted(t *testing.T, ctx context.Context, memberClient kubernetesClient.Client, reconciledResource *mdbv1.MongoDB, statefulSet *appsv1.StatefulSet, logger *zap.SugaredLogger) {
	// Update the StatefulSet to request more storage
	statefulSet.Spec.VolumeClaimTemplates[0].Spec.Resources.Requests[corev1.ResourceStorage] = resource.MustParse("2Gi")

	// Call the HandlePVCResize function
	st := create.HandlePVCResize(ctx, memberClient, statefulSet, logger)

	// Verify the function returns Pending
	assert.Equal(t, status.PhasePending, st.Phase())
	assert.Equal(t, &status.PVC{Phase: pvc.PhasePVCResize, StatefulsetName: "example-sts"}, getPVCOption(st))

	// mirror reconciler.updateStatus() action, a new reconcile starts and the next step runs
	reconciledResource.UpdateStatus(status.PhasePending, st.StatusOptions()...)
}

func testPhaseNoActionRequired(t *testing.T, ctx context.Context, memberClient kubernetesClient.Client, statefulSet *appsv1.StatefulSet, logger *zap.SugaredLogger) {
	st := create.HandlePVCResize(ctx, memberClient, statefulSet, logger)
	// Verify the function returns Pending
	assert.Equal(t, status.PhaseRunning, st.Phase())
	require.Nil(t, getPVCOption(st))
}

func setPVCWithUpdatedResource(ctx context.Context, t *testing.T, c client.Client, p *corev1.PersistentVolumeClaim) {
	var updatedPVC corev1.PersistentVolumeClaim
	err := c.Get(ctx, client.ObjectKey{Name: p.Name, Namespace: p.Namespace}, &updatedPVC)
	assert.NoError(t, err)
	updatedPVC.Status.Capacity = map[corev1.ResourceName]resource.Quantity{}
	updatedPVC.Status.Capacity[corev1.ResourceStorage] = resource.MustParse("2Gi")
	updatedPVC.Spec.Resources.Requests[corev1.ResourceStorage] = resource.MustParse("2Gi")

	// This is required, otherwise the status subResource is reset to the initial field
	err = c.SubResource("status").Update(ctx, &updatedPVC)
	assert.NoError(t, err)
}

func setupClients(t *testing.T, ctx context.Context, p *corev1.PersistentVolumeClaim, statefulSet *appsv1.StatefulSet, reconciledResource *mdbv1.MongoDB) (kubernetesClient.Client, *kubernetesClient.Client) {
	memberClient, _ := mock.NewDefaultFakeClient(reconciledResource)

	err := memberClient.Create(ctx, p)
	assert.NoError(t, err)
	err = memberClient.Create(ctx, statefulSet)
	assert.NoError(t, err)

	return memberClient, nil
}

func getPVCOption(st workflow.Status) *status.PVC {
	s, exists := status.GetOption(st.StatusOptions(), status.PVCStatusOption{})
	if !exists {
		return nil
	}

	return s.(status.PVCStatusOption).PVC
}

// assertCorrectNumberOfMembersAndProcesses ensures that both the mongodb resource and the Ops Manager deployment
// have the correct number of processes/replicas at each stage of the scaling operation
func assertCorrectNumberOfMembersAndProcesses(ctx context.Context, t *testing.T, expected int, mdb *mdbv1.MongoDB, client client.Client, omConnection om.Connection, msg string) {
	err := client.Get(ctx, mdb.ObjectKey(), mdb)
	assert.NoError(t, err)
	assert.Equal(t, expected, mdb.Status.Members, msg)
	dep, err := omConnection.ReadDeployment(ctx)
	assert.NoError(t, err)
	assert.Len(t, dep.ProcessesCopy(), expected)
}

// testMongodbProxyImage is what static-ga requires the operator to know; the other architectures ignore it.
const testMongodbProxyImage = "proxy.example.com/mongodb-proxy:test"

func defaultReplicaSetReconcilerWithConnectionFactory(ctx context.Context, imageUrls images.ImageUrls, initDatabaseNonStaticImageVersion, databaseNonStaticImageVersion string, rs *mdbv1.MongoDB, arch architectures.DefaultArchitecture, omConnectionFactory *om.CachedOMConnectionFactory) (*ReconcileMongoDbReplicaSet, kubernetesClient.Client, *om.CachedOMConnectionFactory) {
	kubeClient := mock.NewDefaultFakeClientWithOMConnectionFactory(omConnectionFactory, rs)
	omConnectionFactory.SetPostCreateHook(func(connection om.Connection) {
		connection.(*om.MockedOmConnection).Hostnames = calculateReplicaSetExternalHostnames(rs)
	})
	return newReplicaSetReconciler(ctx, kubeClient, imageUrls, initDatabaseNonStaticImageVersion, databaseNonStaticImageVersion, false, false, false, "", testMongodbProxyImage, corev1.PullNever, arch, architectures.ImageTypeUBI9, omConnectionFactory.GetConnectionFunc, nil, certs.CertManagerReadiness{}), kubeClient, omConnectionFactory
}

func defaultReplicaSetReconciler(ctx context.Context, imageUrls images.ImageUrls, initDatabaseNonStaticImageVersion, databaseNonStaticImageVersion string, rs *mdbv1.MongoDB, arch architectures.DefaultArchitecture) (*ReconcileMongoDbReplicaSet, kubernetesClient.Client, *om.CachedOMConnectionFactory) {
	return defaultReplicaSetReconcilerWithConnectionFactory(ctx, imageUrls, initDatabaseNonStaticImageVersion, databaseNonStaticImageVersion, rs, arch, om.NewCachedOMConnectionFactory(om.NewEmptyMockedOmConnection))
}

func calculateReplicaSetExternalHostnames(rs *mdbv1.MongoDB) []string {
	domain := rs.Spec.GetExternalDomain()
	if domain == nil {
		return nil
	}

	hostnames := make([]string, rs.Spec.Members)
	for i := 0; i < rs.Spec.Members; i++ {
		hostnames[i] = fmt.Sprintf("%s-%d.%s", rs.Name, i, *domain)
	}
	return hostnames
}

// newDefaultPodSpec creates pod spec with default values,sets only the topology key and persistence sizes,
// seems we shouldn't set CPU and Memory if they are not provided by user
func newDefaultPodSpec() mdbv1.MongoDbPodSpec {
	podSpecWrapper := mdbv1.NewEmptyPodSpecWrapperBuilder().
		SetSinglePersistence(mdbv1.NewPersistenceBuilder(util.DefaultMongodStorageSize)).
		SetMultiplePersistence(mdbv1.NewPersistenceBuilder(util.DefaultMongodStorageSize),
			mdbv1.NewPersistenceBuilder(util.DefaultJournalStorageSize),
			mdbv1.NewPersistenceBuilder(util.DefaultLogsStorageSize)).
		Build()

	return podSpecWrapper.MongoDbPodSpec
}

// TODO remove in favor of '/api/mongodbbuilder.go'
func DefaultReplicaSetBuilder() *ReplicaSetBuilder {
	podSpec := newDefaultPodSpec()
	spec := mdbv1.MongoDbSpec{
		DbCommonSpec: mdbv1.DbCommonSpec{
			Version:    "4.0.0",
			Persistent: new(false),
			ConnectionSpec: mdbv1.ConnectionSpec{
				SharedConnectionSpec: mdbv1.SharedConnectionSpec{
					OpsManagerConfig: &mdbv1.PrivateCloudConfig{
						ConfigMapRef: mdbv1.ConfigMapRef{
							Name: mock.TestProjectConfigMapName,
						},
					},
				},
				Credentials: mock.TestCredentialsSecretName,
			},
			ResourceType: mdbv1.ReplicaSet,
			Security: &mdbv1.Security{
				TLSConfig:      &mdbv1.TLSConfig{},
				Authentication: &mdbv1.Authentication{},
				Roles:          []mdbv1.MongoDBRole{},
			},
		},
		Members: 3,
		PodSpec: &podSpec,
	}
	rs := &mdbv1.MongoDB{Spec: spec, ObjectMeta: metav1.ObjectMeta{Name: "temple", Namespace: mock.TestNamespace}}
	return &ReplicaSetBuilder{rs}
}

func (b *ReplicaSetBuilder) SetName(name string) *ReplicaSetBuilder {
	b.Name = name
	return b
}

func (b *ReplicaSetBuilder) SetVersion(version string) *ReplicaSetBuilder {
	b.Spec.Version = version
	return b
}

func (b *ReplicaSetBuilder) SetPersistent(p *bool) *ReplicaSetBuilder {
	b.Spec.Persistent = p
	return b
}

func (b *ReplicaSetBuilder) SetPodSpec(podSpec *mdbv1.MongoDbPodSpec) *ReplicaSetBuilder {
	b.Spec.PodSpec = podSpec
	return b
}

func (b *ReplicaSetBuilder) SetMembers(m int) *ReplicaSetBuilder {
	b.Spec.Members = m
	return b
}

func (b *ReplicaSetBuilder) SetSecurity(security mdbv1.Security) *ReplicaSetBuilder {
	b.Spec.Security = &security
	return b
}

func (b *ReplicaSetBuilder) SetService(name string) *ReplicaSetBuilder {
	b.Spec.Service = name
	return b
}

func (b *ReplicaSetBuilder) SetAuthentication(auth *mdbv1.Authentication) *ReplicaSetBuilder {
	if b.Spec.Security == nil {
		b.Spec.Security = &mdbv1.Security{}
	}
	b.Spec.Security.Authentication = auth
	return b
}

func (b *ReplicaSetBuilder) SetRole(role string) *ReplicaSetBuilder {
	b.Spec.Role = role
	return b
}

func (b *ReplicaSetBuilder) SetRoles(roles []mdbv1.MongoDBRole) *ReplicaSetBuilder {
	if b.Spec.Security == nil {
		b.Spec.Security = &mdbv1.Security{}
	}
	b.Spec.Security.Roles = roles
	return b
}

func (b *ReplicaSetBuilder) EnableAuth() *ReplicaSetBuilder {
	b.Spec.Security.Authentication.Enabled = true
	return b
}

func (b *ReplicaSetBuilder) AgentAuthMode(agentMode string) *ReplicaSetBuilder {
	if b.Spec.Security == nil {
		b.Spec.Security = &mdbv1.Security{}
	}

	if b.Spec.Security.Authentication == nil {
		b.Spec.Security.Authentication = &mdbv1.Authentication{}
	}
	b.Spec.Security.Authentication.Agents = mdbv1.AgentAuthentication{Mode: agentMode}
	return b
}

func (b *ReplicaSetBuilder) LDAP(ldap mdbv1.Ldap) *ReplicaSetBuilder {
	b.Spec.Security.Authentication.Ldap = &ldap
	return b
}

func (b *ReplicaSetBuilder) SetAuthModes(modes []mdbv1.AuthMode) *ReplicaSetBuilder {
	b.Spec.Security.Authentication.Modes = modes
	return b
}

func (b *ReplicaSetBuilder) EnableX509InternalClusterAuth() *ReplicaSetBuilder {
	b.Spec.Security.Authentication.InternalCluster = util.X509
	return b
}

func (b *ReplicaSetBuilder) SetReplicaSetHorizons(replicaSetHorizons []mdbv1.MongoDBHorizonConfig) *ReplicaSetBuilder {
	if b.Spec.Connectivity == nil {
		b.Spec.Connectivity = &mdbv1.MongoDBConnectivity{}
	}
	b.Spec.Connectivity.ReplicaSetHorizons = replicaSetHorizons
	return b
}

func (b *ReplicaSetBuilder) EnableTLS() *ReplicaSetBuilder {
	if b.Spec.Security == nil || b.Spec.Security.TLSConfig == nil {
		b.SetSecurity(mdbv1.Security{TLSConfig: &mdbv1.TLSConfig{}})
	}
	b.Spec.Security.TLSConfig.Enabled = true
	return b
}

func (b *ReplicaSetBuilder) SetTLSCA(ca string) *ReplicaSetBuilder {
	if b.Spec.Security == nil || b.Spec.Security.TLSConfig == nil {
		b.SetSecurity(mdbv1.Security{TLSConfig: &mdbv1.TLSConfig{}})
	}
	b.Spec.Security.TLSConfig.CA = ca
	return b
}

func (b *ReplicaSetBuilder) EnableX509() *ReplicaSetBuilder {
	b.Spec.Security.Authentication.Enabled = true
	b.Spec.Security.Authentication.Modes = append(b.Spec.Security.Authentication.Modes, util.X509)
	return b
}

func (b *ReplicaSetBuilder) EnableSCRAM() *ReplicaSetBuilder {
	b.Spec.Security.Authentication.Enabled = true
	b.Spec.Security.Authentication.Modes = append(b.Spec.Security.Authentication.Modes, util.SCRAM)
	return b
}

func (b *ReplicaSetBuilder) EnableLDAP() *ReplicaSetBuilder {
	b.Spec.Security.Authentication.Enabled = true
	b.Spec.Security.Authentication.Modes = append(b.Spec.Security.Authentication.Modes, util.LDAP)
	return b
}

func (b *ReplicaSetBuilder) SetPodSpecTemplate(spec corev1.PodTemplateSpec) *ReplicaSetBuilder {
	if b.Spec.PodSpec == nil {
		b.Spec.PodSpec = &mdbv1.MongoDbPodSpec{}
	}
	b.Spec.PodSpec.PodTemplateWrapper.PodTemplate = &spec
	return b
}

func (b *ReplicaSetBuilder) SetOpsManagerConfigMapName(opsManagerConfigMapName string) *ReplicaSetBuilder {
	b.Spec.OpsManagerConfig.ConfigMapRef.Name = opsManagerConfigMapName
	return b
}

func (b *ReplicaSetBuilder) ExposedExternally(specOverride *corev1.ServiceSpec, annotationsOverride map[string]string, externalDomain *string) *ReplicaSetBuilder {
	b.Spec.ExternalAccessConfiguration = &mdbv1.ExternalAccessConfiguration{}
	b.Spec.ExternalAccessConfiguration.ExternalDomain = externalDomain
	if specOverride != nil {
		b.Spec.ExternalAccessConfiguration.ExternalService.SpecWrapper = &v1.ServiceSpecWrapper{Spec: *specOverride}
	}
	if len(annotationsOverride) > 0 {
		b.Spec.ExternalAccessConfiguration.ExternalService.Annotations = annotationsOverride
	}
	return b
}

func (b *ReplicaSetBuilder) Build() *mdbv1.MongoDB {
	b.InitDefaults()
	return b.DeepCopy()
}

// Helper functions for TestPublishAutomationConfigFirstRS

func baseTestStatefulSet(name string, replicas int32) *appsv1.StatefulSet {
	return &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: mock.TestNamespace,
		},
		Spec: appsv1.StatefulSetSpec{
			Replicas: new(replicas),
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{Name: util.DatabaseContainerName},
					},
				},
			},
		},
	}
}

func baseTestMongoDB(name string, members int) mdbv1.MongoDB {
	return mdbv1.MongoDB{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: mock.TestNamespace,
		},
		Spec: mdbv1.MongoDbSpec{
			DbCommonSpec: mdbv1.DbCommonSpec{
				Security: &mdbv1.Security{
					TLSConfig:      &mdbv1.TLSConfig{},
					Authentication: &mdbv1.Authentication{},
				},
			},
			Members: members,
		},
	}
}

// TestPublishAutomationConfigFirst tests the publishAutomationConfigFirst function which determines
// whether the OM automation config should be updated before the StatefulSet in certain scenarios
// (e.g., TLS disabled, CA removed, scaling down, agent auth changes, version changes).
func TestPublishAutomationConfigFirst(t *testing.T) {
	ctx := context.Background()

	testCases := []struct {
		name                   string
		existingSts            *appsv1.StatefulSet
		mdb                    mdbv1.MongoDB
		lastSpec               *mdbv1.MongoDbSpec
		currentAgentAuthMode   string
		sslMMSCAConfigMap      string
		extraObjects           []client.Object
		expectedPublishACFirst bool
	}{
		{
			name:        "New StatefulSet",
			existingSts: nil,
			mdb: func() mdbv1.MongoDB {
				m := baseTestMongoDB("test-rs", 3)
				m.Spec.Security = nil // Simple case without security
				return m
			}(),
			expectedPublishACFirst: false,
		},
		{
			name:                   "Scaling down",
			existingSts:            baseTestStatefulSet("test-rs", 5),
			mdb:                    baseTestMongoDB("test-rs", 3),
			expectedPublishACFirst: true,
		},
		{
			name: "TLS disabled with mounted cert",
			existingSts: func() *appsv1.StatefulSet {
				sts := baseTestStatefulSet("test-rs", 3)
				sts.Spec.Template.Spec.Volumes = []corev1.Volume{
					{
						Name: util.SecretVolumeName,
						VolumeSource: corev1.VolumeSource{
							Secret: &corev1.SecretVolumeSource{SecretName: "test-rs-cert"},
						},
					},
				}
				sts.Spec.Template.Spec.Containers[0].VolumeMounts = []corev1.VolumeMount{
					{Name: util.SecretVolumeName, MountPath: "/tls"},
				}
				return sts
			}(),
			mdb: func() mdbv1.MongoDB {
				m := baseTestMongoDB("test-rs", 3)
				m.Spec.Security.TLSConfig.Enabled = false
				return m
			}(),
			extraObjects: []client.Object{
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: "test-rs-cert", Namespace: mock.TestNamespace},
				},
			},
			expectedPublishACFirst: true,
		},
		{
			name: "CA configmap removed",
			existingSts: func() *appsv1.StatefulSet {
				sts := baseTestStatefulSet("test-rs", 3)
				sts.Spec.Template.Spec.Volumes = []corev1.Volume{
					{
						Name: util.ConfigMapVolumeCAMountPath,
						VolumeSource: corev1.VolumeSource{
							ConfigMap: &corev1.ConfigMapVolumeSource{
								LocalObjectReference: corev1.LocalObjectReference{Name: "custom-ca-configmap"},
							},
						},
					},
				}
				sts.Spec.Template.Spec.Containers[0].VolumeMounts = []corev1.VolumeMount{
					{Name: util.ConfigMapVolumeCAMountPath, MountPath: "/ca"},
				}
				return sts
			}(),
			mdb: func() mdbv1.MongoDB {
				m := baseTestMongoDB("test-rs", 3)
				m.Spec.Security.TLSConfig.Enabled = true
				m.Spec.Security.TLSConfig.CA = ""
				return m
			}(),
			extraObjects: []client.Object{
				&corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{Name: "custom-ca-configmap", Namespace: mock.TestNamespace},
				},
			},
			expectedPublishACFirst: true,
		},
		{
			name: "SSL MMS CA removed",
			existingSts: func() *appsv1.StatefulSet {
				sts := baseTestStatefulSet("test-rs", 3)
				sts.Spec.Template.Spec.Containers[0].VolumeMounts = []corev1.VolumeMount{
					{Name: construct.CaCertName, MountPath: "/mms-ca"},
				}
				return sts
			}(),
			mdb:                    baseTestMongoDB("test-rs", 3),
			sslMMSCAConfigMap:      "",
			expectedPublishACFirst: true,
		},
		{
			name: "Agent X509 disabled",
			existingSts: func() *appsv1.StatefulSet {
				sts := baseTestStatefulSet("test-rs", 3)
				sts.Spec.Template.Spec.Containers[0].VolumeMounts = []corev1.VolumeMount{
					{Name: util.AgentSecretName, MountPath: "/agent-certs"},
				}
				return sts
			}(),
			mdb: func() mdbv1.MongoDB {
				m := baseTestMongoDB("test-rs", 3)
				m.Spec.Security.Authentication.Agents = mdbv1.AgentAuthentication{Mode: "SCRAM"}
				return m
			}(),
			currentAgentAuthMode:   "X509",
			expectedPublishACFirst: true,
		},
		{
			name:        "Version change in static architecture",
			existingSts: baseTestStatefulSet("test-rs", 3),
			mdb: func() mdbv1.MongoDB {
				m := baseTestMongoDB("test-rs", 3)
				m.Annotations = map[string]string{
					architectures.ArchitectureAnnotation: string(architectures.Static),
				}
				m.Spec.Version = "8.0.0"
				return m
			}(),
			lastSpec: &mdbv1.MongoDbSpec{
				DbCommonSpec: mdbv1.DbCommonSpec{Version: "7.0.0"},
			},
			expectedPublishACFirst: true,
		},
		{
			name:        "Version change in static-ga architecture",
			existingSts: baseTestStatefulSet("test-rs", 3),
			mdb: func() mdbv1.MongoDB {
				m := baseTestMongoDB("test-rs", 3)
				m.Annotations = map[string]string{
					architectures.ArchitectureAnnotation: string(architectures.StaticGA),
				}
				m.Spec.Version = "8.0.0"
				return m
			}(),
			lastSpec: &mdbv1.MongoDbSpec{
				DbCommonSpec: mdbv1.DbCommonSpec{Version: "7.0.0"},
			},
			expectedPublishACFirst: true,
		},
		{
			name:        "AppDB-role with existing STS",
			existingSts: baseTestStatefulSet("test-appdb", 3),
			mdb: func() mdbv1.MongoDB {
				m := baseTestMongoDB("test-appdb", 3)
				m.Spec.Role = mdbv1.RoleAppDB
				return m
			}(),
			expectedPublishACFirst: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			objects := []client.Object{}
			if tc.existingSts != nil {
				objects = append(objects, tc.existingSts)
			}
			objects = append(objects, tc.extraObjects...)

			fakeClient := mock.NewEmptyFakeClientBuilder().
				WithObjects(objects...).
				WithObjects(mock.GetDefaultResources()...).
				Build()
			kubeClient := kubernetesClient.NewClient(fakeClient)

			result := publishAutomationConfigFirst(ctx, kubeClient, tc.mdb, tc.lastSpec, func(mdb mdbv1.MongoDB) construct.DatabaseStatefulSetOptions {
				return construct.DatabaseStatefulSetOptions{
					Name:                 mdb.Name,
					Replicas:             mdb.Spec.Members,
					CurrentAgentAuthMode: tc.currentAgentAuthMode,
					PodVars: &env.PodEnvVars{
						SSLProjectConfig: env.SSLProjectConfig{
							SSLMMSCAConfigMap: tc.sslMMSCAConfigMap,
						},
					},
				}
			}(tc.mdb), architectures.NonStatic, zap.S())

			assert.Equal(t, tc.expectedPublishACFirst, result)
		})
	}
}

// applySearchOverrides must wire mongotHost at the pinned ClusterIndex the search
// reconciler writes per-cluster resources at — never literal 0 for a pinned
// single-entry MongoDBSearch.
func TestApplySearchOverrides_ResolvesPinnedClusterIndex(t *testing.T) {
	ctx := context.Background()

	newPinnedSearch := func() *searchv1.MongoDBSearch {
		return &searchv1.MongoDBSearch{
			ObjectMeta: metav1.ObjectMeta{Name: "rs-search", Namespace: mock.TestNamespace},
			Spec: searchv1.MongoDBSearchSpec{
				Clusters: []searchv1.ClusterSpec{{Name: "cluster-a", Index: new(int32(7))}},
				Source:   &searchv1.MongoDBSource{MongoDBResourceRef: &userv1.MongoDBResourceRef{Name: "temple"}},
			},
		}
	}
	applyOverrides := func(t *testing.T, c client.Client) string {
		rs := DefaultReplicaSetBuilder().SetVersion("8.2.0").
			SetAuthentication(&mdbv1.Authentication{Enabled: true, Modes: []mdbv1.AuthMode{mdbv1.AuthMode("SCRAM")}}).
			Build()
		reconciler := &ReconcileMongoDbReplicaSet{ReconcileCommonController: NewReconcileCommonController(ctx, c, nil)}
		helper := &ReplicaSetReconcilerHelper{resource: rs, reconciler: reconciler, log: zap.S()}
		applied, err := helper.applySearchOverrides(ctx)
		require.NoError(t, err)
		require.True(t, applied, "search overrides must be applied")
		return maputil.ReadMapValueAsString(rs.Spec.AdditionalMongodConfig.ToMap(), "setParameter", "mongotHost")
	}

	c := mock.NewEmptyFakeClientBuilder().WithObjects(newPinnedSearch()).Build()
	assert.Contains(t, applyOverrides(t, c), "rs-search-search-7-")
}

// A search's own auth mode must be paired with a matching auth mode on the source: mongod
// disables the mechanism without it, so the deployment would only fail at runtime.
func TestApplySearchOverrides_GatesOnSourceAuthMode(t *testing.T) {
	x509Source := &searchv1.MongoDBSource{
		MongoDBResourceRef: &userv1.MongoDBResourceRef{Name: "temple"},
		X509:               &searchv1.X509Auth{ClientCertificateSecret: corev1.LocalObjectReference{Name: "x509-cert"}},
	}
	scramSource := &searchv1.MongoDBSource{
		MongoDBResourceRef: &userv1.MongoDBResourceRef{Name: "temple"},
		Username:           new("search-user"),
		PasswordSecretRef:  &userv1.SecretKeyRef{Name: "source-user-password", Key: "password"},
	}

	testCases := []struct {
		name        string
		source      *searchv1.MongoDBSource
		authModes   []mdbv1.AuthMode
		wantApplied bool
	}{
		{
			name:        "X509 search with SCRAM modes",
			source:      x509Source,
			authModes:   []mdbv1.AuthMode{"SCRAM"},
			wantApplied: false,
		},
		{
			name:        "X509 search with X509 mode",
			source:      x509Source,
			authModes:   []mdbv1.AuthMode{"X509"},
			wantApplied: true,
		},
		{
			name:        "SCRAM search with X509 mode",
			source:      scramSource,
			authModes:   []mdbv1.AuthMode{"X509"},
			wantApplied: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()

			search := &searchv1.MongoDBSearch{
				ObjectMeta: metav1.ObjectMeta{Name: "rs-search", Namespace: mock.TestNamespace},
				Spec: searchv1.MongoDBSearchSpec{
					Clusters: []searchv1.ClusterSpec{{}},
					Source:   tc.source,
				},
			}
			c := mock.NewEmptyFakeClientBuilder().WithObjects(search).Build()

			rs := DefaultReplicaSetBuilder().SetVersion("8.2.0").
				SetAuthentication(&mdbv1.Authentication{Enabled: true, Modes: tc.authModes}).Build()
			reconciler := &ReconcileMongoDbReplicaSet{ReconcileCommonController: NewReconcileCommonController(ctx, c, nil)}
			helper := &ReplicaSetReconcilerHelper{resource: rs, reconciler: reconciler, log: zap.S()}

			applied, err := helper.applySearchOverrides(ctx)
			require.NoError(t, err)
			assert.Equal(t, tc.wantApplied, applied)
			mongotHost := maputil.ReadMapValueAsString(rs.Spec.AdditionalMongodConfig.ToMap(), "setParameter", "mongotHost")
			if tc.wantApplied {
				assert.NotEmpty(t, mongotHost, "search overrides must set setParameter.mongotHost")
			} else {
				assert.Empty(t, mongotHost, "search overrides must leave setParameter.mongotHost unset")
			}
		})
	}
}

func TestReplicaSetReconcile_PublishesConnectionStringSecret(t *testing.T) {
	ctx := context.Background()
	rs := mdbv1.NewDefaultReplicaSetBuilder().
		SetName("rs").
		SetNamespace(mock.TestNamespace).
		SetMembers(1).
		SetReplicaSetNameOverride("conn-str-rs").
		SetConnectionSpec(testConnectionSpec()).
		Build()
	rs.Spec.ExternalMembers = []mdbv1.ExternalMember{
		{ProcessName: "vm-0", Hostname: "vm-0.example.com:27017", Type: "mongod", ReplicaSetName: "conn-str-rs"},
	}

	reconciler, kubeClient, omConnectionFactory := defaultReplicaSetReconciler(ctx, nil, "", "", rs, architectures.NonStatic)
	omConnectionFactory.SetPostCreateHook(func(conn om.Connection) {
		mocked := conn.(*om.MockedOmConnection)
		spec := &mdbv1.MongoDbSpec{DbCommonSpec: mdbv1.DbCommonSpec{Version: "6.0.0"}}
		vmProcess := om.NewMongodProcess(
			"vm-0", "vm-0.example.com", "fake-image", false,
			&mdbv1.AdditionalMongodConfig{}, spec, "", nil, "", architectures.NonStatic,
		)
		d := om.NewDeployment()
		d.MergeReplicaSet(buildRsByProcessesHelper("conn-str-rs", []om.Process{vmProcess}), nil, nil, nil, zap.S())
		_, _ = mocked.UpdateDeployment(ctx, d)
	})
	checkReconcileSuccessful(ctx, t, reconciler, rs, kubeClient)

	secret := &corev1.Secret{}
	require.NoError(t, kubeClient.Get(ctx,
		kube.ObjectKey(rs.Namespace, "rs"+connectionstringsecret.SecretNameSuffix),
		secret))

	std := string(secret.Data["connectionString.standard"])
	assert.Contains(t, std, "rs-0.rs-svc.")
	assert.Contains(t, std, "vm-0.example.com:27017")
	assert.Contains(t, std, "replicaSet=conn-str-rs")
	// Credential-less secret.
	assert.NotContains(t, std, "@")
	_, hasUsername := secret.Data["username"]
	assert.False(t, hasUsername)

	srv := string(secret.Data["connectionString.standardSrv"])
	assert.NotEmpty(t, srv)

	require.Len(t, secret.OwnerReferences, 1)
}

// vmProcessWithSearchSetParameters returns a deployment containing a single external VM
// process carrying the mongod setParameters the operator writes when search is attached.
func vmProcessWithSearchSetParameters(t *testing.T, withSearch bool) om.Deployment {
	t.Helper()
	spec := &mdbv1.MongoDbSpec{DbCommonSpec: mdbv1.DbCommonSpec{Version: "8.2.0"}}
	additional := &mdbv1.AdditionalMongodConfig{}
	if withSearch {
		additional = mdbv1.NewAdditionalMongodConfig("setParameter", map[string]any{
			"mongotHost":                       "mdb-search-0.mdb-search-svc.my-namespace.svc.cluster.local:27028",
			"searchIndexManagementHostAndPort": "mdb-search-0.mdb-search-svc.my-namespace.svc.cluster.local:27028",
		})
	}
	vmProcess := om.NewMongodProcess(
		"vm-0", "vm-0.example.com", "fake-image", false,
		additional, spec, "", nil, "", architectures.NonStatic,
	)
	d := om.NewDeployment()
	d.MergeReplicaSet(buildRsByProcessesHelper("search-rs", []om.Process{vmProcess}), nil, nil, nil, zap.S())
	return d
}

func newReplicaSetWithExternalMember(name string) *mdbv1.MongoDB {
	rs := mdbv1.NewDefaultReplicaSetBuilder().
		SetName(name).
		SetNamespace(mock.TestNamespace).
		SetMembers(1).
		SetVersion("8.2.0").
		SetReplicaSetNameOverride("search-rs").
		SetConnectionSpec(testConnectionSpec()).
		Build()
	rs.Spec.ExternalMembers = []mdbv1.ExternalMember{
		{ProcessName: "vm-0", Hostname: "vm-0.example.com:27017", Type: "mongod", ReplicaSetName: "search-rs"},
	}
	return rs
}

func TestReplicaSetMigration_ProceedsWhenVMProcessHasSearchConfig(t *testing.T) {
	ctx := context.Background()
	rs := newReplicaSetWithExternalMember("search-on-vm-rs")

	reconciler, kubeClient, omConnectionFactory := defaultReplicaSetReconciler(ctx, nil, "", "", rs, architectures.NonStatic)
	omConnectionFactory.SetPostCreateHook(func(conn om.Connection) {
		_, _ = conn.(*om.MockedOmConnection).UpdateDeployment(ctx, vmProcessWithSearchSetParameters(t, true))
	})

	// Search setParameters on the external (VM) process do not hold the migration back: the
	// MongoDBSearch keeps its external source and its host seeds are maintained by the user.
	checkReconcileSuccessful(ctx, t, reconciler, rs, kubeClient)
}

func TestEnsureAppDBRoleKeyfile(t *testing.T) {
	const sharedKey = "shared-keyfile-contents"
	const projectGeneratedKey = "project-generated-key"

	tests := []struct {
		name        string
		existingKey string // pre-seeded "<name>-keyfile" secret contents; "" = secret absent
		projectKey  string // pre-existing project automation-config key; "" = none
	}{
		{name: "existing secret overrides a differing project key", existingKey: sharedKey, projectKey: projectGeneratedKey},
		{name: "existing secret with matching project key stays in place", existingKey: sharedKey, projectKey: sharedKey},
		{name: "absent secret is seeded from the project key", projectKey: projectGeneratedKey},
		{name: "absent secret and no project key: key generated and persisted"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			mdb := DefaultReplicaSetBuilder().SetName("my-om-db").SetRole(mdbv1.RoleAppDB).Build()
			reconciler, kubeClient, omConnectionFactory := defaultReplicaSetReconciler(ctx, nil, "", "", mdb, architectures.NonStatic)
			helper := &ReplicaSetReconcilerHelper{resource: mdb, reconciler: reconciler, log: zap.S()}
			conn := omConnectionFactory.GetConnectionFunc(&om.OMContext{GroupName: om.TestGroupName})

			if tt.projectKey != "" {
				require.NoError(t, conn.ReadUpdateAutomationConfig(ctx, func(ac *om.AutomationConfig) error {
					ac.Auth.Key = tt.projectKey
					return nil
				}, zap.S()))
			}
			keyfileSecretName := fmt.Sprintf("%s-keyfile", mdb.Name)
			if tt.existingKey != "" {
				existing := secret.Builder().
					SetName(keyfileSecretName).
					SetNamespace(mdb.Namespace).
					SetField(constants.AgentKeyfileKey, tt.existingKey).
					Build()
				require.NoError(t, kubeClient.CreateSecret(ctx, existing))
			}

			require.NoError(t, helper.ensureAppDBRoleKeyfile(ctx, mdb, conn))
			// second call must be stable: same key in the AC and the secret (determinism)
			require.NoError(t, helper.ensureAppDBRoleKeyfile(ctx, mdb, conn))

			ac, err := conn.ReadAutomationConfig(ctx)
			require.NoError(t, err)
			sec := corev1.Secret{}
			require.NoError(t, kubeClient.Get(ctx, kube.ObjectKey(mdb.Namespace, keyfileSecretName), &sec))
			persistedKey := string(sec.Data[constants.AgentKeyfileKey])
			if tt.existingKey != "" {
				assert.Equal(t, tt.existingKey, ac.Auth.Key, "the shared secret's key must win over the project key")
				assert.Equal(t, tt.existingKey, persistedKey)
			} else {
				require.NotEmpty(t, ac.Auth.Key)
				if tt.projectKey != "" {
					assert.Equal(t, tt.projectKey, ac.Auth.Key, "an existing project key must be reused, not regenerated")
				}
				assert.Equal(t, ac.Auth.Key, persistedKey, "the project key must be persisted into the shared secret")
			}
		})
	}
}

func TestEnsureAppDBRoleUser_CreatesSharedPasswordSecret(t *testing.T) {
	ctx := context.Background()
	mdb := DefaultReplicaSetBuilder().SetName("my-om-db").SetRole(mdbv1.RoleAppDB).Build()
	reconciler, kubeClient, omConnectionFactory := defaultReplicaSetReconciler(ctx, nil, "", "", mdb, architectures.NonStatic)
	helper := &ReplicaSetReconcilerHelper{resource: mdb, reconciler: reconciler, log: zap.S()}
	conn := omConnectionFactory.GetConnectionFunc(&om.OMContext{GroupName: om.TestGroupName})

	err := helper.ensureAppDBRoleUser(ctx, mdb, conn)
	assert.NoError(t, err)

	sec := corev1.Secret{}
	err = kubeClient.Get(ctx, kube.ObjectKey(mdb.Namespace, omv1.OpsManagerUserPasswordSecretName(mdb.Name)), &sec)
	assert.NoError(t, err)
	assert.NotEmpty(t, sec.Data[util.OpsManagerPasswordKey])

	ac, err := conn.ReadAutomationConfig(ctx)
	require.NoError(t, err)
	_, createdUser := ac.Auth.GetUser(util.OpsManagerMongoDBUserName, util.DefaultUserDatabase)
	require.NotNil(t, createdUser)
	assert.Equal(t, util.OpsManagerMongoDBUserName, createdUser.Username)
	assertAppDBRoleUserRolesAndCreds(t, createdUser)
}

func TestEnsureAppDBRoleUser_ReusesExistingPassword(t *testing.T) {
	ctx := context.Background()
	mdb := DefaultReplicaSetBuilder().SetName("my-om-db").SetRole(mdbv1.RoleAppDB).Build()
	reconciler, kubeClient, omConnectionFactory := defaultReplicaSetReconciler(ctx, nil, "", "", mdb, architectures.NonStatic)
	helper := &ReplicaSetReconcilerHelper{resource: mdb, reconciler: reconciler, log: zap.S()}
	conn := omConnectionFactory.GetConnectionFunc(&om.OMContext{GroupName: om.TestGroupName})

	existing := secret.Builder().
		SetName(omv1.OpsManagerUserPasswordSecretName("my-om-db")).
		SetNamespace(mdb.Namespace).
		SetField(util.OpsManagerPasswordKey, "pre-existing-password").
		Build()
	require.NoError(t, kubeClient.CreateSecret(ctx, existing))

	err := helper.ensureAppDBRoleUser(ctx, mdb, conn)
	assert.NoError(t, err)

	result := corev1.Secret{}
	require.NoError(t, kubeClient.Get(ctx, kube.ObjectKey(mdb.Namespace, omv1.OpsManagerUserPasswordSecretName("my-om-db")), &result))
	assert.Equal(t, "pre-existing-password", string(result.Data[util.OpsManagerPasswordKey]))

	ac, err := conn.ReadAutomationConfig(ctx)
	require.NoError(t, err)
	_, createdUser := ac.Auth.GetUser(util.OpsManagerMongoDBUserName, util.DefaultUserDatabase)
	require.NotNil(t, createdUser)
	assertAppDBRoleUserRolesAndCreds(t, createdUser)
}

func assertAppDBRoleUserRolesAndCreds(t *testing.T, createdUser *om.MongoDBUser) {
	assert.ElementsMatch(t, expectedAppDBRoleUserRoles, createdUser.Roles)
	require.NotNil(t, createdUser.ScramSha256Creds)
	require.NotNil(t, createdUser.ScramSha1Creds)
}

func TestOnDelete_AppDBRoleSkipsOpsManagerCleanup(t *testing.T) {
	ctx := context.Background()
	rs := DefaultReplicaSetBuilder().SetName("my-om-db").SetRole(mdbv1.RoleAppDB).
		EnableAuth().SetAuthModes([]mdbv1.AuthMode{"SCRAM"}).Build()
	rs.Spec.Security.Authentication.IgnoreUnknownUsers = true
	reconciler, fakeClient, omConnectionFactory := defaultReplicaSetReconciler(ctx, nil, "", "", rs, architectures.NonStatic)
	checkReconcileSuccessful(ctx, t, reconciler, rs, fakeClient)
	mockedOmConn := omConnectionFactory.GetConnection().(*om.MockedOmConnection)
	mockedOmConn.CleanHistory()

	require.NoError(t, reconciler.OnDelete(ctx, rs, zap.S()))

	// deletion of an AppDB-role CR is a handover to internal AppDB management, not a deprovision:
	// removing the replica set from the project would make the agents shut down every mongod at
	// once, taking the AppDB (and the Ops Manager depending on it) down mid-migration
	mockedOmConn.CheckOperationsDidntHappen(t, reflect.ValueOf(mockedOmConn.ReadUpdateDeployment))
}

// expectedAppDBRoleUserRoles mirrors the roles granted to the AppDB Ops Manager user in
// AppDBSpec.GetAuthUsers (api/mongodb/v1/om/appdb_types.go).
var expectedAppDBRoleUserRoles = []*om.Role{
	{Role: "readWriteAnyDatabase", Database: "admin"},
	{Role: "dbAdminAnyDatabase", Database: "admin"},
	{Role: "clusterMonitor", Database: "admin"},
	{Role: "backup", Database: "admin"},
	{Role: "restore", Database: "admin"},
	{Role: "hostManager", Database: "admin"},
}

// someOtherOwnerReference builds an OwnerReference belonging to a different object than the
// one under test (e.g. the MongoDBOpsManager CR that used to own the internal AppDB StatefulSet),
// used to simulate a "foreign" StatefulSet that has not yet been detached.
func someOtherOwnerReference() []metav1.OwnerReference {
	return []metav1.OwnerReference{
		{
			APIVersion: "mongodb.com/v1",
			Kind:       "MongoDBOpsManager",
			Name:       "some-other-owner",
			UID:        types.UID(uuid.New().String()),
			Controller: new(true),
		},
	}
}

// StatefulSetBuilder builds appsv1.StatefulSet fixtures for adoption-gate tests.
type StatefulSetBuilder struct {
	sts appsv1.StatefulSet
}

func DefaultStatefulSetBuilder() *StatefulSetBuilder {
	return &StatefulSetBuilder{sts: appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Namespace: mock.TestNamespace},
		// Spec.Replicas must be non-nil: the fake client's Get interceptor
		// (mock.markStatefulSetsReady) unconditionally dereferences it.
		Spec: appsv1.StatefulSetSpec{Replicas: new(int32(3))},
	}}
}

// TestOnDelete_KeptBackupKeepsLastHost checks that a kept backup still removes
// all hosts that Ops Manager allows, and that the rejection of a host, which
// anchors the backup, does not block deletion.
func TestOnDelete_KeptBackupKeepsLastHost(t *testing.T) {
	ctx := context.Background()
	rs := mdbv1.NewReplicaSetBuilder().
		SetNamespace(mock.TestNamespace).
		SetConnectionSpec(testConnectionSpec()).
		SetBackup(mdbv1.Backup{Mode: "enabled", AutoTerminateOnDeletion: false}).
		Build()
	reconciler, fakeClient, omConnectionFactory := defaultReplicaSetReconciler(ctx, nil, "", "", rs, architectures.NonStatic)
	uuidStr := uuid.New().String()
	omConnectionFactory.SetPostCreateHook(func(connection om.Connection) {
		mocked := connection.(*om.MockedOmConnection)
		mocked.EnableBackup(rs.Name, backup.ReplicaSetType, uuidStr)
		mocked.BackupConfigs[uuidStr].Status = backup.Inactive
	})
	checkReconcileSuccessful(ctx, t, reconciler, rs, fakeClient)
	mockedOmConn := omConnectionFactory.GetConnection().(*om.MockedOmConnection)
	mockedOmConn.CleanHistory()
	mockedOmConn.RemoveHostFunc = func(_ string, remainingHosts int) error {
		if remainingHosts == 1 {
			return apierror.NewErrorWithCode(apierror.CannotDeleteHostBackupEnabled)
		}
		return nil
	}

	require.NoError(t, reconciler.OnDelete(ctx, rs, zap.S()))

	mockedOmConn.CheckOperationsDidntHappen(t, reflect.ValueOf(mockedOmConn.UpdateBackupStatus))
	hosts, err := mockedOmConn.GetHosts(ctx)
	require.NoError(t, err)
	assert.Len(t, hosts.Results, 1)
}

func TestReplicaSetFinalizerLifecycle(t *testing.T) {
	ctx := context.Background()
	rs := DefaultReplicaSetBuilder().SetName("my-replica-set-scram").EnableAuth().
		SetAuthModes([]mdbv1.AuthMode{"SCRAM"}).Build()
	reconciler, fakeClient, omConnectionFactory := defaultReplicaSetReconciler(ctx, nil, "", "", rs, architectures.NonStatic)
	checkReconcileSuccessful(ctx, t, reconciler, rs, fakeClient)
	mockedOmConn := omConnectionFactory.GetConnection().(*om.MockedOmConnection)

	fetched := &mdbv1.MongoDB{}
	require.NoError(t, fakeClient.Get(ctx, rs.ObjectKey(), fetched))
	require.Contains(t, fetched.Finalizers, util.MongoDBFinalizer)

	require.NoError(t, fakeClient.Delete(ctx, fetched))

	deleting := &mdbv1.MongoDB{}
	require.NoError(t, fakeClient.Get(ctx, rs.ObjectKey(), deleting))
	require.False(t, deleting.DeletionTimestamp.IsZero(), "the finalizer must keep the resource until cleanup finishes")

	_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: rs.ObjectKey()})
	require.NoError(t, err)

	err = fakeClient.Get(ctx, rs.ObjectKey(), &mdbv1.MongoDB{})
	require.True(t, apiErrors.IsNotFound(err), "the resource must be gone after cleanup")

	ac, err := mockedOmConn.ReadAutomationConfig(ctx)
	require.NoError(t, err)
	assert.False(t, ac.Auth.IsEnabled())
	assert.Empty(t, ac.Auth.DeploymentAuthMechanisms)
	assert.Empty(t, ac.Auth.AutoAuthMechanisms)
	assert.Empty(t, ac.Deployment.GetProcessNames(om.ReplicaSet{}, rs.Name))
}

func TestReplicaSetFinalizerRemovedWhenNeverDeployed(t *testing.T) {
	ctx := context.Background()
	rs := DefaultReplicaSetBuilder().SetName("my-replica-set-never-deployed").Build()
	rs.Spec.Security.Authentication = nil
	rs.Status.Members = 0
	rs.Status.Phase = status.PhaseFailed
	rs.Finalizers = []string{util.MongoDBFinalizer}

	reconciler, fakeClient, omConnectionFactory := defaultReplicaSetReconciler(ctx, nil, "", "", rs, architectures.NonStatic)

	require.NoError(t, fakeClient.Delete(ctx, rs))

	deleting := &mdbv1.MongoDB{}
	require.NoError(t, fakeClient.Get(ctx, rs.ObjectKey(), deleting))
	require.False(t, deleting.DeletionTimestamp.IsZero())

	_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: rs.ObjectKey()})
	require.NoError(t, err)

	err = fakeClient.Get(ctx, rs.ObjectKey(), &mdbv1.MongoDB{})
	require.True(t, apiErrors.IsNotFound(err), "the resource must be gone after cleanup")

	require.NotNil(t, omConnectionFactory.GetConnection(), "cleanup may use a read-only Ops Manager connection")
	mockedOmConn := omConnectionFactory.GetConnection().(*om.MockedOmConnection)
	mockedOmConn.CheckOperationsDidntHappen(t, reflect.ValueOf(mockedOmConn.CreateProject))
}

func TestReplicaSetFinalizerCleansUpWhenAuthEnabledAndNoMembers(t *testing.T) {
	ctx := context.Background()
	rs := DefaultReplicaSetBuilder().SetName("my-replica-set-auth-no-members").EnableAuth().
		SetAuthModes([]mdbv1.AuthMode{"SCRAM"}).Build()
	rs.Status.Members = 0
	rs.Status.Phase = status.PhaseFailed
	rs.Finalizers = []string{util.MongoDBFinalizer}

	reconciler, fakeClient, omConnectionFactory := defaultReplicaSetReconciler(ctx, nil, "", "", rs, architectures.NonStatic)
	require.NoError(t, fakeClient.Delete(ctx, rs))

	_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: rs.ObjectKey()})
	require.NoError(t, err)
	require.NotNil(t, omConnectionFactory.GetConnection(), "authentication cleanup must prepare an Ops Manager connection")

	err = fakeClient.Get(ctx, rs.ObjectKey(), &mdbv1.MongoDB{})
	require.True(t, apiErrors.IsNotFound(err), "the resource must be gone after cleanup")
}

func TestReplicaSetFinalizerKeptWhenCleanupFails(t *testing.T) {
	ctx := context.Background()
	rs := DefaultReplicaSetBuilder().SetName("my-replica-set-scram").EnableAuth().
		SetAuthModes([]mdbv1.AuthMode{"SCRAM"}).Build()
	reconciler, fakeClient, omConnectionFactory := defaultReplicaSetReconciler(ctx, nil, "", "", rs, architectures.NonStatic)
	checkReconcileSuccessful(ctx, t, reconciler, rs, fakeClient)
	mockedOmConn := omConnectionFactory.GetConnection().(*om.MockedOmConnection)

	fetched := &mdbv1.MongoDB{}
	require.NoError(t, fakeClient.Get(ctx, rs.ObjectKey(), fetched))
	require.NoError(t, fakeClient.Delete(ctx, fetched))

	mockedOmConn.ReadUpdateDeploymentError = fmt.Errorf("injected deployment update failure")

	_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: rs.ObjectKey()})
	require.Error(t, err)

	stuck := &mdbv1.MongoDB{}
	require.NoError(t, fakeClient.Get(ctx, rs.ObjectKey(), stuck))
	assert.Contains(t, stuck.Finalizers, util.MongoDBFinalizer, "the finalizer must stay until cleanup succeeds")
	assert.False(t, stuck.DeletionTimestamp.IsZero())
}

func TestEnsureFinalizerPatchesOnlyMetadata(t *testing.T) {
	ctx := context.Background()
	rs := DefaultReplicaSetBuilder().SetName("my-replica-set-zero-members").Build()
	rs.Spec.Members = 0
	rs.Finalizers = []string{"other.example.com/finalizer"}

	fakeClient := mock.NewEmptyFakeClientBuilder().WithObjects(rs).Build()
	var patchData []byte
	intercepted := kubernetesClient.NewClient(interceptor.NewClient(fakeClient, interceptor.Funcs{
		Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			data, err := patch.Data(obj)
			if err != nil {
				return err
			}
			patchData = data
			return cl.Patch(ctx, obj, patch, opts...)
		},
	}))
	reconciler := &ReconcileCommonController{client: intercepted}

	rs.AddWarningIfNotExists(status.Warning("reconcile warning"))
	require.NoError(t, reconciler.ensureFinalizer(ctx, rs, util.MongoDBFinalizer, zap.S()))
	assert.Contains(t, rs.Status.Warnings, status.Warning("reconcile warning"))

	var patch map[string]any
	require.NoError(t, json.Unmarshal(patchData, &patch))
	assert.Contains(t, patch, "metadata")
	assert.NotContains(t, patch, "spec", "the finalizer write must not replace the spec")
	assert.NotContains(t, patch, "status", "the finalizer write must not persist in-memory warnings")
	metadata, ok := patch["metadata"].(map[string]any)
	require.True(t, ok)
	assert.Contains(t, metadata, "resourceVersion", "the finalizer patch must use an optimistic lock")

	fetched := &mdbv1.MongoDB{}
	require.NoError(t, fakeClient.Get(ctx, rs.ObjectKey(), fetched))
	assert.Equal(t, fetched.ResourceVersion, rs.ResourceVersion)
	assert.Contains(t, fetched.Finalizers, util.MongoDBFinalizer)
	assert.Contains(t, fetched.Finalizers, "other.example.com/finalizer", "the patch must not drop another finalizer")
}

type noOpDeleter struct{}

func (noOpDeleter) OnDelete(context.Context, runtime.Object, *zap.SugaredLogger) error {
	return nil
}

func TestFinalizeKeepsFinalizerWhenPatchFails(t *testing.T) {
	ctx := context.Background()
	rs := DefaultReplicaSetBuilder().SetName("my-replica-set").Build()
	rs.Finalizers = []string{util.MongoDBFinalizer}

	fakeClient := mock.NewEmptyFakeClientBuilder().WithObjects(rs).Build()
	require.NoError(t, fakeClient.Delete(ctx, rs))

	patchAttempts := 0
	intercepted := kubernetesClient.NewClient(interceptor.NewClient(fakeClient, interceptor.Funcs{
		Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			patchAttempts++
			return fmt.Errorf("injected finalizer removal failure")
		},
	}))
	reconciler := &ReconcileCommonController{client: intercepted}

	_, err := reconciler.finalize(ctx, rs, util.MongoDBFinalizer, noOpDeleter{}, zap.S())
	require.Error(t, err)
	require.Equal(t, 1, patchAttempts)

	stuck := &mdbv1.MongoDB{}
	require.NoError(t, fakeClient.Get(ctx, rs.ObjectKey(), stuck))
	assert.Contains(t, stuck.Finalizers, util.MongoDBFinalizer, "the finalizer must survive a failed removal update")
	assert.False(t, stuck.DeletionTimestamp.IsZero())

	plain := &ReconcileCommonController{client: kubernetesClient.NewClient(fakeClient)}
	_, err = plain.finalize(ctx, stuck, util.MongoDBFinalizer, noOpDeleter{}, zap.S())
	require.NoError(t, err)

	err = fakeClient.Get(ctx, rs.ObjectKey(), &mdbv1.MongoDB{})
	require.True(t, apiErrors.IsNotFound(err), "the retry must remove the finalizer and delete the resource")
}

func (b *StatefulSetBuilder) SetName(name string) *StatefulSetBuilder {
	b.sts.Name = name
	return b
}

func (b *StatefulSetBuilder) SetOwnerReferences(refs []metav1.OwnerReference) *StatefulSetBuilder {
	b.sts.OwnerReferences = refs
	return b
}

func (b *StatefulSetBuilder) SetLabels(labels map[string]string) *StatefulSetBuilder {
	b.sts.Labels = labels
	return b
}

func (b *StatefulSetBuilder) SetAnnotations(annotations map[string]string) *StatefulSetBuilder {
	b.sts.Annotations = annotations
	return b
}

func (b *StatefulSetBuilder) SetReplicas(replicas int32) *StatefulSetBuilder {
	b.sts.Spec.Replicas = new(replicas)
	return b
}

func (b *StatefulSetBuilder) SetVolumes(volumes []corev1.Volume) *StatefulSetBuilder {
	b.sts.Spec.Template.Spec.Volumes = volumes
	return b
}

func (b *StatefulSetBuilder) Build() appsv1.StatefulSet {
	return b.sts
}

func statusMessage(s workflow.Status) string {
	if opt, exists := status.GetOption(s.StatusOptions(), status.MessageOption{}); exists {
		return opt.(status.MessageOption).Message
	}
	return ""
}

func TestEnsureMongoDBStatefulSetOwnershipGate(t *testing.T) {
	ctx := context.Background()
	mdb := DefaultReplicaSetBuilder().SetName("my-om-db").SetRole(mdbv1.RoleAppDB).Build()
	mdb.UID = types.UID("my-mdb-uid")
	ownerLabels := mdb.GetOwnerLabels()
	expectedOwnRef := kube.BaseOwnerReference(mdb)
	expectedMemberClusterOwnerRef := mdb.OwnerReferenceForMemberCluster()
	foreignOwnerRef := someOtherOwnerReference()[0]

	tests := []struct {
		name                string
		labels              map[string]string
		annotations         map[string]string
		ownerReferences     []metav1.OwnerReference
		expectedOK          bool
		expectedPhase       status.Phase
		expectedError       string
		expectedLabels      map[string]string
		expectedOwnerRefs   []metav1.OwnerReference
		expectedAnnotations map[string]string
	}{
		{
			name:           "owned label stays unchanged",
			labels:         map[string]string{"app": "demo", util.MongoDBResourceOwnerLabel: ownerLabels[util.MongoDBResourceOwnerLabel]},
			expectedOK:     true,
			expectedLabels: map[string]string{"app": "demo", util.MongoDBResourceOwnerLabel: ownerLabels[util.MongoDBResourceOwnerLabel]},
		},
		{
			name:           "own key with a different value blocks ownership",
			labels:         map[string]string{"app": "demo", util.MongoDBResourceOwnerLabel: "wrong"},
			expectedOK:     false,
			expectedError:  "Cannot take ownership of the AppDB Statefulset: Configure spec.externalApplicationDatabaseRef under Ops Manager CR or delete this resource",
			expectedLabels: map[string]string{"app": "demo", util.MongoDBResourceOwnerLabel: "wrong"},
		},
		{
			name:                "forward annotation adopts and merges CR owner labels",
			labels:              map[string]string{"app": "demo"},
			annotations:         map[string]string{util.AppDBMigrationReadyAnnotation: "true", util.AppDBReverseMigrationReadyAnnotation: "true"},
			expectedOK:          true,
			expectedLabels:      map[string]string{"app": "demo", util.MongoDBResourceOwnerLabel: ownerLabels[util.MongoDBResourceOwnerLabel], "controller": ownerLabels["controller"]},
			expectedOwnerRefs:   expectedMemberClusterOwnerRef,
			expectedAnnotations: map[string]string{util.AppDBMigrationReadyAnnotation: "true"},
		},
		{
			name:                "reverse annotation releases owned StatefulSet",
			labels:              map[string]string{"app": "demo", util.MongoDBResourceOwnerLabel: ownerLabels[util.MongoDBResourceOwnerLabel]},
			annotations:         map[string]string{util.AppDBReverseMigrationReadyAnnotation: "true"},
			ownerReferences:     []metav1.OwnerReference{foreignOwnerRef, expectedOwnRef[0]},
			expectedOK:          false,
			expectedError:       "This AppDB resource is under Reverse Migration to Ops Manager CR",
			expectedLabels:      map[string]string{"app": "demo"},
			expectedOwnerRefs:   nil,
			expectedAnnotations: map[string]string{util.AppDBReverseMigrationReadyAnnotation: "true"},
		},
		{
			name:           "foreign participant label without annotations blocks external-ref reconciliation",
			labels:         map[string]string{"app": "demo", util.MongoDBOpsManagerResourceOwnerLabel: "foreign-om"},
			expectedOK:     false,
			expectedError:  "Cannot take ownership of the AppDB Statefulset: Configure spec.externalApplicationDatabaseRef under Ops Manager CR or delete this resource",
			expectedLabels: map[string]string{"app": "demo", util.MongoDBOpsManagerResourceOwnerLabel: "foreign-om"},
		},
		{
			name:                "foreign participant label with forward annotation blocks ownership",
			labels:              map[string]string{"app": "demo", util.MongoDBOpsManagerResourceOwnerLabel: "foreign-om"},
			annotations:         map[string]string{util.AppDBMigrationReadyAnnotation: "true"},
			expectedOK:          false,
			expectedPhase:       status.PhasePending,
			expectedError:       "Cannot take ownership of the AppDB Statefulset: it has other owner",
			expectedLabels:      map[string]string{"app": "demo", util.MongoDBOpsManagerResourceOwnerLabel: "foreign-om"},
			expectedAnnotations: map[string]string{util.AppDBMigrationReadyAnnotation: "true"},
		},
		{
			name:              "bootstrap backfills the label from same-cluster ownerReference",
			labels:            map[string]string{"app": "demo"},
			ownerReferences:   expectedOwnRef,
			expectedOK:        true,
			expectedLabels:    map[string]string{"app": "demo"},
			expectedOwnerRefs: expectedOwnRef,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reconciler, kubeClient, _ := defaultReplicaSetReconciler(ctx, nil, "", "", mdb, architectures.NonStatic)
			sts := DefaultStatefulSetBuilder().SetName(mdb.Name).SetLabels(tt.labels).SetAnnotations(tt.annotations).SetOwnerReferences(tt.ownerReferences).Build()
			require.NoError(t, kubeClient.Create(ctx, &sts))
			helper := &ReplicaSetReconcilerHelper{resource: mdb, reconciler: reconciler, log: zap.S()}

			ownershipStatus := helper.ensureAppDBStatefulSetOwnership(ctx, mdb)
			assert.Equal(t, tt.expectedOK, ownershipStatus.IsOK())
			if tt.expectedPhase != "" {
				assert.Equal(t, tt.expectedPhase, ownershipStatus.Phase())
			}
			if tt.expectedError != "" {
				assert.Equal(t, tt.expectedError, statusMessage(ownershipStatus))
			}

			result := appsv1.StatefulSet{}
			require.NoError(t, kubeClient.Get(ctx, kube.ObjectKey(mdb.Namespace, mdb.Name), &result))

			if tt.expectedLabels != nil {
				assert.Equal(t, tt.expectedLabels, result.Labels)
			}
			if tt.expectedOwnerRefs != nil {
				assert.Equal(t, tt.expectedOwnerRefs, result.OwnerReferences)
			}
			if tt.expectedAnnotations != nil {
				assert.Equal(t, tt.expectedAnnotations, result.Annotations)
			}
		})
	}
}

func TestReplicaSetStatefulSetOwnerLabelsNotInSelector(t *testing.T) {
	mdb := DefaultReplicaSetBuilder().Build()

	// This mirrors the controller's option set: ReplicaSetOptions with owner labels applied via WithStsLabels.
	sts := construct.DatabaseStatefulSet(*mdb, construct.ReplicaSetOptions(construct.GetPodEnvOptions(), WithStsLabels(mdb.GetOwnerLabels())), zap.S())

	ownerLabels := mdb.GetOwnerLabels()
	require.NotEmpty(t, ownerLabels)
	for k, v := range ownerLabels {
		assert.Equal(t, v, sts.Labels[k], "owner label %s must be present in StatefulSet metadata labels", k)
	}

	require.NotNil(t, sts.Spec.Selector)
	require.NotNil(t, sts.Spec.Template)
	for _, key := range []string{util.MongoDBResourceOwnerLabel, util.MongoDBOpsManagerResourceOwnerLabel, util.MongoDBMultiClusterResourceOwnerLabel} {
		assert.NotContains(t, sts.Spec.Selector.MatchLabels, key, "owner label %s must not appear in selector.matchLabels", key)
		assert.NotContains(t, sts.Spec.Template.Labels, key, "owner label %s must not appear in pod template labels", key)
	}
}

func TestReplicaSetBuildStatefulSetOptionsCarriesOwnerLabels(t *testing.T) {
	ctx := context.Background()
	mdb := DefaultReplicaSetBuilder().Build()
	reconciler, _, omConnectionFactory := defaultReplicaSetReconciler(ctx, nil, "", "", mdb, architectures.NonStatic)

	projectConfig, credsConfig, err := project.ReadConfigAndCredentials(ctx, reconciler.client, reconciler.SecretClient, mdb, zap.S())
	require.NoError(t, err)
	conn, _, err := connection.PrepareOpsManagerConnection(ctx, reconciler.SecretClient, projectConfig, credsConfig, omConnectionFactory.GetConnectionFunc, mdb.Namespace, true, zap.S())
	require.NoError(t, err)

	helper := &ReplicaSetReconcilerHelper{resource: mdb, reconciler: reconciler, log: zap.S()}
	opts := helper.buildStatefulSetOptions(conn, projectConfig, deploymentOptionsRS{})(*mdb)

	assert.Equal(t, mdb.GetOwnerLabels(), opts.StsLabels, "buildStatefulSetOptions must carry the CR's owner labels in StsLabels")
}

func TestReplicaSetDesiredInfraRevision(t *testing.T) {
	tests := []struct {
		name                  string
		annotations           map[string]string
		defaultArchitecture   architectures.DefaultArchitecture
		wantRevisionPublished bool
	}{
		{
			name:                  "static-ga annotation",
			annotations:           map[string]string{architectures.ArchitectureAnnotation: string(architectures.StaticGA)},
			defaultArchitecture:   architectures.NonStatic,
			wantRevisionPublished: true,
		},
		{
			name:                  "static-ga operator default",
			defaultArchitecture:   architectures.StaticGA,
			wantRevisionPublished: true,
		},
		{
			name:                "static annotation",
			annotations:         map[string]string{architectures.ArchitectureAnnotation: string(architectures.Static)},
			defaultArchitecture: architectures.NonStatic,
		},
		{
			name:                "non-static",
			defaultArchitecture: architectures.NonStatic,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			rs := DefaultReplicaSetBuilder().Build()
			rs.Annotations = tt.annotations

			reconciler, kubeClient, omConnectionFactory := defaultReplicaSetReconciler(ctx, nil, "", "", rs, tt.defaultArchitecture)
			if tt.wantRevisionPublished {
				omConnectionFactory.SetPostCreateHook(func(connection om.Connection) {
					restartTestReportConverged(connection.(*om.MockedOmConnection), rs)
				})
				createMemberPodsForOnDeleteStatefulSet(ctx, t, reconciler, kubeClient, rs)
			}
			checkReconcileSuccessful(ctx, t, reconciler, rs, kubeClient)

			sts, err := kubeClient.GetStatefulSet(ctx, rs.ObjectKey())
			require.NoError(t, err)

			processes := omConnectionFactory.GetConnection().(*om.MockedOmConnection).GetProcesses()
			require.Len(t, processes, rs.Spec.Members)
			for _, p := range processes {
				if tt.wantRevisionPublished {
					assert.Equal(t, sts.Status.UpdateRevision, p[om.DesiredInfraRevisionField], p.Name())
				} else {
					assert.NotContains(t, p, om.DesiredInfraRevisionField, p.Name())
				}
			}
		})
	}
}

// createMemberPodsForOnDeleteStatefulSet runs the reconcile that creates the static-ga StatefulSet and then creates
// its member pods as Kubernetes would, because the reconcile blocks until they exist.
func createMemberPodsForOnDeleteStatefulSet(ctx context.Context, t *testing.T, reconciler *ReconcileMongoDbReplicaSet, kubeClient kubernetesClient.Client, rs *mdbv1.MongoDB) {
	t.Helper()

	result, err := reconciler.Reconcile(ctx, requestFromObject(rs))
	require.NoError(t, err)
	require.NotEqual(t, reconcile.Result{}, result)

	require.NoError(t, kubeClient.Get(ctx, rs.ObjectKey(), rs))
	require.Equal(t, status.PhasePending, rs.Status.Phase)
	assert.Contains(t, rs.Status.Message, "not all pods are ready")

	sts, err := kubeClient.GetStatefulSet(ctx, rs.ObjectKey())
	require.NoError(t, err)
	for i := range rs.Spec.Members {
		pod := restartTestMemberPod(&sts, i, sts.Status.UpdateRevision, true)
		require.NoError(t, kubeClient.Create(ctx, &pod))
	}
}

func TestPublishDesiredInfraRevision(t *testing.T) {
	stsDeployment := func(rs *mdbv1.MongoDB) om.Deployment {
		return deployment.CreateFromReplicaSet("fake-mongoDBImage", false, rs)
	}
	legacyDeployment := func(rs *mdbv1.MongoDB) om.Deployment {
		existingIds := make(map[string]int, rs.Spec.Members)
		for i := range rs.Spec.Members {
			existingIds[fmt.Sprintf("%s-%d", rs.Name, i)] = i
		}
		rsWithProcesses := replicaset.BuildFromMongoDBWithReplicas("fake-mongoDBImage", false, rs, rs.Spec.Members, "", "", architectures.StaticGA, existingIds)
		d := om.NewDeployment()
		d.MergeReplicaSet(rsWithProcesses, map[string]any{}, map[string]any{}, nil, zap.S())
		return d
	}

	tests := []struct {
		name                  string
		deployment            func(rs *mdbv1.MongoDB) om.Deployment
		expectedGeneration    int64
		connectionError       error
		wantPhase             status.Phase
		wantProcesses         int
		wantRevisionPublished bool
	}{
		{
			name:                  "processes use the k8s/<namespace>/<pod> names",
			deployment:            stsDeployment,
			wantPhase:             status.PhaseRunning,
			wantProcesses:         3,
			wantRevisionPublished: true,
		},
		{
			name:                  "processes use the legacy bare pod names",
			deployment:            legacyDeployment,
			wantPhase:             status.PhaseRunning,
			wantProcesses:         3,
			wantRevisionPublished: true,
		},
		{
			name:          "no processes in the automation config yet",
			deployment:    func(*mdbv1.MongoDB) om.Deployment { return om.NewDeployment() },
			wantPhase:     status.PhaseRunning,
			wantProcesses: 0,
		},
		{
			name:               "StatefulSet generation not observed yet",
			deployment:         stsDeployment,
			expectedGeneration: 1,
			wantPhase:          status.PhasePending,
			wantProcesses:      3,
		},
		{
			name:            "reading the deployment fails",
			deployment:      stsDeployment,
			connectionError: errors.New("boom"),
			wantPhase:       status.PhaseFailed,
			wantProcesses:   3,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			rs := DefaultReplicaSetBuilder().Build()

			sts := &appsv1.StatefulSet{
				ObjectMeta: metav1.ObjectMeta{Name: rs.Name, Namespace: rs.Namespace},
				Spec:       appsv1.StatefulSetSpec{Replicas: new(int32(rs.Spec.Members))},
			}
			kubeClient, _ := mock.NewDefaultFakeClient(sts)
			reconciler := newReplicaSetReconciler(ctx, kubeClient, nil, "", "", false, false, false, "", "", corev1.PullNever, architectures.StaticGA, architectures.ImageTypeUBI9, nil, nil, certs.CertManagerReadiness{})
			helper := &ReplicaSetReconcilerHelper{resource: rs, reconciler: reconciler, log: zap.S()}

			mockedConn := om.NewMockedOmConnection(tt.deployment(rs))
			var conn om.Connection = mockedConn
			if tt.connectionError != nil {
				conn = failingReadUpdateDeploymentConnection{Connection: conn, err: tt.connectionError}
			}

			st := helper.publishDesiredInfraRevision(ctx, conn, tt.expectedGeneration)
			assert.Equal(t, tt.wantPhase, st.Phase())

			storedSts, err := kubeClient.GetStatefulSet(ctx, rs.ObjectKey())
			require.NoError(t, err)
			processes := mockedConn.GetProcesses()
			require.Len(t, processes, tt.wantProcesses)
			for _, p := range processes {
				if tt.wantRevisionPublished {
					assert.Equal(t, storedSts.Status.UpdateRevision, p[om.DesiredInfraRevisionField], p.Name())
				} else {
					assert.NotContains(t, p, om.DesiredInfraRevisionField, p.Name())
				}
			}
		})
	}
}

func TestCoordinateRestarts(t *testing.T) {
	ctx := context.Background()

	convergedProcesses := func(rs *mdbv1.MongoDB) []om.ProcessStatus {
		return restartTestMemberProcesses(rs, -1)
	}
	preparedProcesses := func(rs *mdbv1.MongoDB) []om.ProcessStatus {
		return restartTestMemberProcesses(rs, 1)
	}

	tests := []struct {
		name                  string
		pods                  func(sts *appsv1.StatefulSet) []corev1.Pod
		processes             func(rs *mdbv1.MongoDB) []om.ProcessStatus
		conflictOnDelete      bool
		expectedPhase         status.Phase
		expectedDeletedPod    string
		expectedKeptPods      []string
		expectedMessage       string
		expectedRolloutStatus string
	}{
		{
			name:               "a prepared pod is deleted and the rollout is reported",
			pods:               restartTestRolloutPods,
			processes:          preparedProcesses,
			expectedPhase:      status.PhaseRunning,
			expectedDeletedPod: "temple-1",
			expectedKeptPods:   []string{"temple-0", "temple-2"},
			// Stored for the reconcile to report: deleting the pod is not the end of the rollout.
			expectedRolloutStatus: "StatefulSet temple is rolling out revision temple-5d9f8b7c6d: 2/3 pods updated",
		},
		{
			name:                  "a pod replaced before the deletion is not deleted again",
			pods:                  restartTestRolloutPods,
			processes:             preparedProcesses,
			conflictOnDelete:      true,
			expectedPhase:         status.PhasePending,
			expectedKeptPods:      []string{"temple-0", "temple-1", "temple-2"},
			expectedMessage:       "Pod temple-1 was replaced while it was being restarted",
			expectedRolloutStatus: "StatefulSet temple is rolling out revision temple-5d9f8b7c6d: 2/3 pods updated",
		},
		{
			name: "not rolling with a pod that is not ready blocks",
			pods: func(sts *appsv1.StatefulSet) []corev1.Pod {
				pods := restartTestConvergedPods(sts)
				pods[1].Status.Conditions[0].Status = corev1.ConditionFalse
				return pods
			},
			processes:        convergedProcesses,
			expectedPhase:    status.PhasePending,
			expectedKeptPods: []string{"temple-0", "temple-1", "temple-2"},
			expectedMessage:  "StatefulSet temple: not all pods are ready (wanted: 3, ready: 2)",
		},
		{
			name:             "not rolling with every pod ready proceeds",
			pods:             restartTestConvergedPods,
			processes:        convergedProcesses,
			expectedPhase:    status.PhaseRunning,
			expectedKeptPods: []string{"temple-0", "temple-1", "temple-2"},
		},
		{
			name:                  "rolling without a prepared pod deletes nothing",
			pods:                  restartTestRolloutPods,
			processes:             convergedProcesses,
			expectedPhase:         status.PhaseRunning,
			expectedKeptPods:      []string{"temple-0", "temple-1", "temple-2"},
			expectedRolloutStatus: "StatefulSet temple is rolling out revision temple-5d9f8b7c6d: 2/3 pods updated",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rs := DefaultReplicaSetBuilder().SetName(restartTestReplicaSetName).Build()
			sts := restartTestStatefulSet(rs)
			pods := tt.pods(&sts)
			objects := make([]client.Object, 0, len(pods)+1)
			objects = append(objects, &sts)
			for i := range pods {
				objects = append(objects, &pods[i])
			}

			helper, kubeClient := restartTestReconcilerHelper(t, rs, objects...)
			if tt.conflictOnDelete {
				helper.reconciler.client = restartTestConflictDeleteClient{Client: kubeClient}
			}

			st := helper.coordinateRestarts(ctx, restartTestOMConnection(tt.processes(rs)...), 0)

			assert.Equal(t, tt.expectedPhase, st.Phase())
			if tt.expectedMessage != "" {
				assert.Equal(t, tt.expectedMessage, statusMessage(st))
			}
			for _, name := range tt.expectedKeptPods {
				assert.NoError(t, kubeClient.Get(ctx, kube.ObjectKey(rs.Namespace, name), &corev1.Pod{}), name)
			}
			if tt.expectedDeletedPod != "" {
				err := kubeClient.Get(ctx, kube.ObjectKey(rs.Namespace, tt.expectedDeletedPod), &corev1.Pod{})
				assert.True(t, apiErrors.IsNotFound(err), "expected pod %s to be deleted, got %v", tt.expectedDeletedPod, err)
			}
			if tt.expectedRolloutStatus == "" {
				assert.Nil(t, helper.rolloutStatus)
			} else {
				require.NotNil(t, helper.rolloutStatus)
				assert.Equal(t, status.PhasePending, helper.rolloutStatus.Phase())
				assert.Equal(t, tt.expectedRolloutStatus, statusMessage(helper.rolloutStatus))
			}
		})
	}
}

// TestReplicaSetRolloutReportsProgress checks that a static-ga rollout in progress is reported on the resource and
// requeued, instead of finishing the reconcile while the members still run the previous revision.
func TestReplicaSetRolloutReportsProgress(t *testing.T) {
	ctx := context.Background()
	rs := DefaultReplicaSetBuilder().SetName(restartTestReplicaSetName).Build()
	reconciler, kubeClient, omConnectionFactory := defaultReplicaSetReconciler(ctx, nil, "", "", rs, architectures.StaticGA)
	omConnectionFactory.SetPostCreateHook(func(connection om.Connection) {
		restartTestReportConverged(connection.(*om.MockedOmConnection), rs)
	})
	createMemberPodsForOnDeleteStatefulSet(ctx, t, reconciler, kubeClient, rs)
	checkReconcileSuccessful(ctx, t, reconciler, rs, kubeClient)

	// A template change produces a new revision: keep the member pods on the previous one.
	sts, err := kubeClient.GetStatefulSet(ctx, rs.ObjectKey())
	require.NoError(t, err)
	for i := range rs.Spec.Members {
		pod := &corev1.Pod{}
		require.NoError(t, kubeClient.Get(ctx, kube.ObjectKey(rs.Namespace, fmt.Sprintf("%s-%d", rs.Name, i)), pod))
		pod.Labels[controllerRevisionHashLabel] = restartTestOldRevision
		require.NoError(t, kubeClient.Update(ctx, pod))
	}

	result, err := reconciler.Reconcile(ctx, requestFromObject(rs))
	require.NoError(t, err)
	assert.Equal(t, 10*time.Second, result.RequeueAfter)

	require.NoError(t, kubeClient.Get(ctx, rs.ObjectKey(), rs))
	assert.Equal(t, status.PhasePending, rs.Status.Phase)
	assert.Contains(t, rs.Status.Message, "is rolling out revision "+sts.Status.UpdateRevision)
	for i := range rs.Spec.Members {
		assert.NoError(t, kubeClient.Get(ctx, kube.ObjectKey(rs.Namespace, fmt.Sprintf("%s-%d", rs.Name, i)), &corev1.Pod{}))
	}
}

// TestReplicaSetScaleDownWaitsForRollout checks that a static-ga scale-down waits until every member pod is replaced,
// so a member is never removed while another one may be stopped for its replacement.
func TestReplicaSetScaleDownWaitsForRollout(t *testing.T) {
	tests := []struct {
		name            string
		outdatedPods    bool
		expectedMembers int
		expectedMessage string
	}{
		{name: "outdated pods hold the scale-down", outdatedPods: true, expectedMembers: 3, expectedMessage: "Holding the scale-down of replica set temple until every pod is replaced (0/3 updated)"},
		{name: "updated pods let the scale-down run", expectedMembers: 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			rs := DefaultReplicaSetBuilder().SetName(restartTestReplicaSetName).Build()
			reconciler, kubeClient, omConnectionFactory := defaultReplicaSetReconciler(ctx, nil, "", "", rs, architectures.StaticGA)
			omConnectionFactory.SetPostCreateHook(func(connection om.Connection) {
				restartTestReportConverged(connection.(*om.MockedOmConnection), rs)
			})
			createMemberPodsForOnDeleteStatefulSet(ctx, t, reconciler, kubeClient, rs)
			checkReconcileSuccessful(ctx, t, reconciler, rs, kubeClient)

			if tt.outdatedPods {
				for i := range rs.Spec.Members {
					pod := &corev1.Pod{}
					require.NoError(t, kubeClient.Get(ctx, kube.ObjectKey(rs.Namespace, fmt.Sprintf("%s-%d", rs.Name, i)), pod))
					pod.Labels[controllerRevisionHashLabel] = restartTestOldRevision
					require.NoError(t, kubeClient.Update(ctx, pod))
				}
			}
			require.NoError(t, kubeClient.Get(ctx, rs.ObjectKey(), rs))
			rs.Spec.Members = 2
			require.NoError(t, kubeClient.Update(ctx, rs))

			_, err := reconciler.Reconcile(ctx, requestFromObject(rs))
			require.NoError(t, err)

			dep, err := omConnectionFactory.GetConnection().ReadDeployment(ctx)
			require.NoError(t, err)
			assert.Len(t, dep.ProcessesCopy(), tt.expectedMembers)
			sts, err := kubeClient.GetStatefulSet(ctx, rs.ObjectKey())
			require.NoError(t, err)
			assert.Equal(t, int32(tt.expectedMembers), *sts.Spec.Replicas)
			if tt.expectedMessage != "" {
				require.NoError(t, kubeClient.Get(ctx, rs.ObjectKey(), rs))
				assert.Equal(t, status.PhasePending, rs.Status.Phase)
				assert.Equal(t, tt.expectedMessage, rs.Status.Message)
			}
		})
	}
}

// TestCoordinateRestarts_OnlyForStaticGA checks that a prepared member is left alone unless the resource runs static-ga.
func TestCoordinateRestarts_OnlyForStaticGA(t *testing.T) {
	ctx := context.Background()
	rs := DefaultReplicaSetBuilder().SetName(restartTestReplicaSetName).Build()
	reconciler, kubeClient, omConnectionFactory := defaultReplicaSetReconciler(ctx, nil, "", "", rs, architectures.Static)
	checkReconcileSuccessful(ctx, t, reconciler, rs, kubeClient)

	// Members are one revision behind and the second one is prepared for its replacement. Nothing may delete it.
	sts, err := kubeClient.GetStatefulSet(ctx, rs.ObjectKey())
	require.NoError(t, err)
	for i := range rs.Spec.Members {
		pod := restartTestMemberPod(&sts, i, restartTestOldRevision, true)
		require.NoError(t, kubeClient.Create(ctx, &pod))
	}
	conn := omConnectionFactory.GetConnection().(*om.MockedOmConnection)
	conn.ReadAutomationStatusFunc = restartTestOMConnection(restartTestMemberProcesses(rs, 1)...).ReadAutomationStatusFunc

	checkReconcileSuccessful(ctx, t, reconciler, rs, kubeClient)

	for i := range rs.Spec.Members {
		pod := &corev1.Pod{}
		require.NoError(t, kubeClient.Get(ctx, kube.ObjectKey(rs.Namespace, fmt.Sprintf("%s-%d", rs.Name, i)), pod))
	}
}

func TestCoordinateRestarts_SkipsAppDBRole(t *testing.T) {
	tests := []struct {
		name                         string
		role                         string
		expectedOnDelete             bool
		expectedDesiredInfraRevision bool
		expectedPreparedPodDeleted   bool
	}{
		{
			name:                         "replica set",
			expectedOnDelete:             true,
			expectedDesiredInfraRevision: true,
			expectedPreparedPodDeleted:   true,
		},
		{
			name: "AppDB role",
			role: mdbv1.RoleAppDB,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			rs := DefaultReplicaSetBuilder().SetName(restartTestReplicaSetName).SetRole(tt.role).Build()
			reconciler, kubeClient, omConnectionFactory := defaultReplicaSetReconciler(ctx, nil, "", "", rs, architectures.StaticGA)
			omConnectionFactory.SetPostCreateHook(func(connection om.Connection) {
				restartTestReportConverged(connection.(*om.MockedOmConnection), rs)
			})
			_, err := reconciler.Reconcile(ctx, requestFromObject(rs))
			require.NoError(t, err)
			require.NoError(t, kubeClient.Get(ctx, rs.ObjectKey(), rs))

			// Members are one revision behind and the second one is prepared for its replacement.
			sts, err := kubeClient.GetStatefulSet(ctx, rs.ObjectKey())
			require.NoError(t, err)
			for i := range rs.Spec.Members {
				pod := restartTestMemberPod(&sts, i, restartTestOldRevision, true)
				require.NoError(t, kubeClient.Create(ctx, &pod))
			}
			conn := omConnectionFactory.GetConnection().(*om.MockedOmConnection)
			omConn := restartTestOMConnection(restartTestMemberProcesses(rs, 1)...)
			conn.ReadAutomationStatusFunc = omConn.ReadAutomationStatusFunc
			conn.ReadAutomationAgentsFunc = omConn.ReadAutomationAgentsFunc

			_, err = reconciler.Reconcile(ctx, requestFromObject(rs))
			require.NoError(t, err)

			sts, err = kubeClient.GetStatefulSet(ctx, rs.ObjectKey())
			require.NoError(t, err)
			assert.Equal(t, tt.expectedOnDelete, sts.Spec.UpdateStrategy.Type == appsv1.OnDeleteStatefulSetStrategyType)

			for _, p := range conn.GetProcesses() {
				if tt.expectedDesiredInfraRevision {
					assert.Equal(t, sts.Status.UpdateRevision, p[om.DesiredInfraRevisionField], p.Name())
				} else {
					assert.NotContains(t, p, om.DesiredInfraRevisionField, p.Name())
				}
			}

			for i := range rs.Spec.Members {
				name := fmt.Sprintf("%s-%d", rs.Name, i)
				err := kubeClient.Get(ctx, kube.ObjectKey(rs.Namespace, name), &corev1.Pod{})
				if i == 1 && tt.expectedPreparedPodDeleted {
					assert.True(t, apiErrors.IsNotFound(err), name)
					continue
				}
				assert.NoError(t, err, name)
			}
		})
	}
}

// restartTestReconcilerHelper builds a helper around a fake client and the static-ga architecture.
func restartTestReconcilerHelper(t *testing.T, rs *mdbv1.MongoDB, objects ...client.Object) (*ReplicaSetReconcilerHelper, kubernetesClient.Client) {
	t.Helper()
	kubeClient, _ := mock.NewDefaultFakeClient(objects...)
	reconciler := newReplicaSetReconciler(context.Background(), kubeClient, nil, "", "", false, false, false, "", testMongodbProxyImage, corev1.PullNever, architectures.StaticGA, architectures.ImageTypeUBI9, nil, nil, certs.CertManagerReadiness{})

	return &ReplicaSetReconcilerHelper{resource: rs, reconciler: reconciler, log: zap.S()}, kubeClient
}

// restartTestConflictDeleteClient fails pod deletion with the conflict the API server returns for a changed UID.
type restartTestConflictDeleteClient struct {
	kubernetesClient.Client
}

func (c restartTestConflictDeleteClient) Delete(_ context.Context, obj client.Object, _ ...client.DeleteOption) error {
	return apiErrors.NewConflict(schema.GroupResource{Resource: "pods"}, obj.GetName(), errors.New("the object has been modified"))
}

// failingReadUpdateDeploymentConnection overrides only ReadUpdateDeployment to simulate an Ops Manager read failure.
type failingReadUpdateDeploymentConnection struct {
	om.Connection
	err error
}

func (c failingReadUpdateDeploymentConnection) ReadUpdateDeployment(context.Context, func(om.Deployment) error, *zap.SugaredLogger) error {
	return c.err
}

func TestValidateAppDBForwardMigration(t *testing.T) {
	const certSecretName = "my-om-db-cert-pem"
	const appDBCAConfigMap = "my-om-db-ca"

	tests := []struct {
		name             string
		tlsEnabled       bool
		tlsCA            string
		members          int
		stsReplicas      int32
		annotated        bool
		certSecretExists bool
		expectedError    string // exact Invalid message; empty = expect OK
	}{
		{
			name:             "disabling TLS is blocked",
			members:          3,
			stsReplicas:      3,
			annotated:        true,
			certSecretExists: true,
			expectedError:    "cannot change AppDB configuration during forward migration: spec.security.tls.enabled must remain true",
		},
		{
			name:        "TLS-off spec against a non-TLS AppDB passes",
			members:     3,
			stsReplicas: 3,
			annotated:   true,
		},
		{
			name:             "changing the CA is blocked",
			tlsEnabled:       true,
			tlsCA:            "other-ca",
			members:          3,
			stsReplicas:      3,
			annotated:        true,
			certSecretExists: true,
			expectedError:    `cannot change AppDB configuration during forward migration: spec.security.tls.ca must reference ConfigMap "my-om-db-ca"`,
		},
		{
			name:             "scaling down is blocked",
			tlsEnabled:       true,
			tlsCA:            appDBCAConfigMap,
			members:          3,
			stsReplicas:      5,
			annotated:        true,
			certSecretExists: true,
			expectedError:    "cannot change AppDB configuration during forward migration: spec.members must remain 5",
		},
		{
			name:             "scaling up is blocked",
			tlsEnabled:       true,
			tlsCA:            appDBCAConfigMap,
			members:          5,
			stsReplicas:      3,
			annotated:        true,
			certSecretExists: true,
			expectedError:    "cannot change AppDB configuration during forward migration: spec.members must remain 3",
		},
		{
			name:             "first violation wins when several settings diverge",
			members:          5,
			stsReplicas:      3,
			annotated:        true,
			certSecretExists: true,
			expectedError:    "cannot change AppDB configuration during forward migration: spec.security.tls.enabled must remain true",
		},
		{
			name:             "matching spec passes",
			tlsEnabled:       true,
			tlsCA:            appDBCAConfigMap,
			members:          3,
			stsReplicas:      3,
			annotated:        true,
			certSecretExists: true,
		},
		{
			name:             "missing migration annotation closes the window",
			members:          5,
			stsReplicas:      3,
			certSecretExists: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()

			builder := DefaultReplicaSetBuilder().SetName("my-om-db").SetRole(mdbv1.RoleAppDB).SetMembers(tt.members)
			if tt.tlsEnabled {
				builder.EnableTLS()
			}
			if tt.tlsCA != "" {
				builder.SetTLSCA(tt.tlsCA)
			}
			mdb := builder.Build()

			annotations := map[string]string{}
			if tt.annotated {
				annotations[util.AppDBMigrationReadyAnnotation] = "true"
			}
			// the AppDB pod template mounts the TLS volumes unconditionally (Optional=true),
			// so the fixture always carries them regardless of whether TLS is enabled
			sts := DefaultStatefulSetBuilder().SetName("my-om-db").
				SetAnnotations(annotations).
				SetReplicas(tt.stsReplicas).
				SetVolumes([]corev1.Volume{
					{Name: util.SecretVolumeName, VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: certSecretName}}},
					{Name: tls.ConfigMapVolumeCAName, VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: appDBCAConfigMap}}}},
				}).Build()

			reconciler, kubeClient, _ := defaultReplicaSetReconciler(ctx, nil, "", "", mdb, architectures.NonStatic)
			if tt.certSecretExists {
				certSecret := secret.Builder().SetName(certSecretName).SetNamespace(mdb.Namespace).SetField("tls.crt", "cert").Build()
				require.NoError(t, kubeClient.CreateSecret(ctx, certSecret))
			}
			helper := &ReplicaSetReconcilerHelper{resource: mdb, reconciler: reconciler, log: zap.S()}

			validationStatus := helper.validateAppDBForwardMigration(ctx, mdb, sts)

			if tt.expectedError == "" {
				assert.True(t, validationStatus.IsOK())
				return
			}
			require.False(t, validationStatus.IsOK())
			assert.Equal(t, status.PhaseFailed, validationStatus.Phase())
			assert.Equal(t, tt.expectedError, statusMessage(validationStatus))
		})
	}
}

func TestAppDBManagedForwardMigrationValidation(t *testing.T) {
	testManagedAppDBForwardMigrationValidation(t, false)
}

func TestAppDBManagedForwardMigrationValidationMultiCluster(t *testing.T) {
	testManagedAppDBForwardMigrationValidation(t, true)
}

func testManagedAppDBForwardMigrationValidation(t *testing.T, multi bool) {
	t.Helper()
	for _, tt := range []struct {
		name, mountedCA string
		members         int
		managed, wantOK bool
	}{
		{name: "matching managed configuration", mountedCA: "example-db-managed-server-ca-bundle", members: 3, managed: true, wantOK: true},
		{name: "different CA", mountedCA: "different-ca", members: 3, managed: true},
		{name: "member change", mountedCA: "example-db-managed-server-ca-bundle", members: 5, managed: true},
		{name: "TLS disabled", mountedCA: "example-db-managed-server-ca-bundle", members: 3},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			mdb := DefaultReplicaSetBuilder().SetName("example-db").SetRole(mdbv1.RoleAppDB).SetMembers(tt.members).Build()
			mdb.Spec.Security = &mdbv1.Security{}
			if tt.managed {
				mdb.Spec.Security.ManagedCertificate = &mdbv1.ManagedCertificate{}
			}
			sts := DefaultStatefulSetBuilder().SetName("example-db").SetReplicas(3).
				SetAnnotations(map[string]string{util.AppDBMigrationReadyAnnotation: "true"}).
				SetVolumes([]corev1.Volume{
					{Name: util.SecretVolumeName, VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: "example-db-managed-cert-pem"}}},
					{Name: tls.ConfigMapVolumeCAName, VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: tt.mountedCA}}}},
				}).Build()
			before := sts.DeepCopy()
			reconciler, c, _ := defaultReplicaSetReconciler(ctx, nil, "", "", mdb, architectures.NonStatic)
			require.NoError(t, c.CreateSecret(ctx, secret.Builder().SetName("example-db-managed-cert-pem").SetNamespace(mdb.Namespace).SetField("active", "pem").Build()))
			var result workflow.Status
			if multi {
				mrs := &mdbmultiv1.MongoDBMultiCluster{ObjectMeta: mdb.ObjectMeta}
				mrs.Spec.DbCommonSpec = mdb.Spec.DbCommonSpec
				result = (&ReconcileMongoDbMultiReplicaSet{}).validateAppDBForwardMigration(ctx, mrs, mdbv1.ClusterSpecItem{Members: tt.members}, sts, reconciler.SecretClient, zap.S())
			} else {
				helper := &ReplicaSetReconcilerHelper{resource: mdb, reconciler: reconciler, log: zap.S()}
				result = helper.validateAppDBForwardMigration(ctx, mdb, sts)
			}
			assert.Equal(t, tt.wantOK, result.IsOK(), statusMessage(result))
			assert.Equal(t, before, &sts, "validation must not mutate the StatefulSet")
		})
	}
}

func TestEnsureAppDBRoleSecrets_ClaimedByCR(t *testing.T) {
	// forward migration: the secrets pre-exist (created by internal AppDB, ownerRefs stripped by
	// detach); the CR must claim them so its eventual deletion (fallback path) GCs them together
	// with the StatefulSet
	ctx := context.Background()
	mdb := DefaultReplicaSetBuilder().SetName("my-om-db").SetRole(mdbv1.RoleAppDB).Build()
	mdb.UID = types.UID("cr-uid-2222")
	reconciler, kubeClient, omConnectionFactory := defaultReplicaSetReconciler(ctx, nil, "", "", mdb, architectures.NonStatic)
	helper := &ReplicaSetReconcilerHelper{resource: mdb, reconciler: reconciler, log: zap.S()}
	conn := omConnectionFactory.GetConnectionFunc(&om.OMContext{GroupName: om.TestGroupName})

	passwordName := omv1.OpsManagerUserPasswordSecretName(mdb.Name)
	keyfileName := fmt.Sprintf("%s-keyfile", mdb.Name)
	for name, field := range map[string]string{passwordName: util.OpsManagerPasswordKey, keyfileName: constants.AgentKeyfileKey} {
		s := secret.Builder().SetName(name).SetNamespace(mdb.Namespace).SetField(field, "pre-existing").Build()
		require.NoError(t, kubeClient.CreateSecret(ctx, s))
	}

	require.NoError(t, helper.claimAppDBRoleSecrets(ctx, mdb))
	require.NoError(t, helper.ensureAppDBRoleUser(ctx, mdb, conn))
	require.NoError(t, helper.ensureAppDBRoleKeyfile(ctx, mdb, conn))

	for _, name := range []string{passwordName, keyfileName} {
		s := corev1.Secret{}
		require.NoError(t, kubeClient.Get(ctx, kube.ObjectKey(mdb.Namespace, name), &s))
		require.Len(t, s.OwnerReferences, 1, name)
		assert.Equal(t, mdb.UID, s.OwnerReferences[0].UID, "secret %s must be claimed by the CR", name)
	}
}

func TestReconcile_ReleasedAppDBRoleCRDoesNotReclaimSecrets(t *testing.T) {
	// regression: the release check must run before the ensureAppDBRole* claim steps - a released
	// CR re-claiming the OM-owned handover secrets would garbage-collect them on its deletion,
	// rotating the keyfile under a running internal AppDB
	ctx := context.Background()
	rs := DefaultReplicaSetBuilder().SetName("my-om-db").SetRole(mdbv1.RoleAppDB).
		EnableAuth().SetAuthModes([]mdbv1.AuthMode{"SCRAM"}).Build()
	rs.Spec.Security.Authentication.IgnoreUnknownUsers = true
	rs.UID = types.UID("cr-uid-2222")
	reconciler, kubeClient, _ := defaultReplicaSetReconciler(ctx, nil, "", "", rs, architectures.NonStatic)

	omOwnerRef := []metav1.OwnerReference{{
		APIVersion: "mongodb.com/v1", Kind: "MongoDBOpsManager", Name: "my-om", UID: "om-uid-1111",
	}}
	sts := DefaultStatefulSetBuilder().SetName(rs.Name).
		SetOwnerReferences(kube.BaseOwnerReference(rs)).
		SetAnnotations(map[string]string{util.AppDBReverseMigrationReadyAnnotation: "true"}).Build()
	require.NoError(t, kubeClient.Create(ctx, &sts))

	passwordName := omv1.OpsManagerUserPasswordSecretName(rs.Name)
	keyfileName := fmt.Sprintf("%s-keyfile", rs.Name)
	for name, field := range map[string]string{passwordName: util.OpsManagerPasswordKey, keyfileName: constants.AgentKeyfileKey} {
		s := secret.Builder().SetName(name).SetNamespace(rs.Namespace).SetField(field, "om-owned").SetOwnerReferences(omOwnerRef).Build()
		require.NoError(t, kubeClient.CreateSecret(ctx, s))
	}

	res, err := reconciler.Reconcile(ctx, requestFromObject(rs))
	require.NoError(t, err)
	assert.NotEqual(t, reconcile.Result{}, res)

	require.NoError(t, kubeClient.Get(ctx, kube.ObjectKeyFromApiObject(rs), rs))
	assert.Equal(t, status.PhasePending, rs.Status.Phase)
	assert.Contains(t, rs.Status.Message, "under Reverse Migration")

	for _, name := range []string{passwordName, keyfileName} {
		s := corev1.Secret{}
		require.NoError(t, kubeClient.Get(ctx, kube.ObjectKey(rs.Namespace, name), &s))
		require.Len(t, s.OwnerReferences, 1, name)
		assert.Equal(t, types.UID("om-uid-1111"), s.OwnerReferences[0].UID,
			"secret %s must stay OM-owned while the CR is released", name)
	}
}

func TestReplicaSetMissingInputsDoesNotAddFinalizer(t *testing.T) {
	ctx := context.Background()
	rs := DefaultReplicaSetBuilder().SetName("missing-inputs").Build()
	fakeClient := mock.NewEmptyFakeClientBuilder().WithObjects(rs).Build()
	omFactory := om.NewCachedOMConnectionFactory(om.NewEmptyMockedOmConnection)
	reconciler := newReplicaSetReconciler(ctx, fakeClient, nil, "", "", false, false, false, "", "", corev1.PullNever, architectures.NonStatic, architectures.ImageTypeUBI9, omFactory.GetConnectionFunc, nil, certs.CertManagerReadiness{})

	_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: rs.ObjectKey()})
	require.NoError(t, err)

	fetched := &mdbv1.MongoDB{}
	require.NoError(t, fakeClient.Get(ctx, rs.ObjectKey(), fetched))
	require.NotContains(t, fetched.Finalizers, util.MongoDBFinalizer)
}

func TestReplicaSetFinalizerCleansUpPartialDeployment(t *testing.T) {
	ctx := context.Background()
	rs := DefaultReplicaSetBuilder().SetName("partial-deployment").Build()
	reconciler, fakeClient, omConnectionFactory := defaultReplicaSetReconciler(ctx, nil, "", "", rs, architectures.NonStatic)
	checkReconcileSuccessful(ctx, t, reconciler, rs, fakeClient)
	mockedOmConn := omConnectionFactory.GetConnection().(*om.MockedOmConnection)
	mockedOmConn.CleanHistory()

	fetched := &mdbv1.MongoDB{}
	require.NoError(t, fakeClient.Get(ctx, rs.ObjectKey(), fetched))
	fetched.Status.Members = 0
	fetched.Status.Phase = status.PhaseFailed
	fetched.Spec.Security.Authentication = nil
	require.NoError(t, fakeClient.Update(ctx, fetched))
	require.NoError(t, fakeClient.Delete(ctx, fetched))

	_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: rs.ObjectKey()})
	require.NoError(t, err)

	err = fakeClient.Get(ctx, rs.ObjectKey(), &mdbv1.MongoDB{})
	require.True(t, apiErrors.IsNotFound(err), "the resource must be gone after cleanup")

	deployment, err := mockedOmConn.ReadDeployment(ctx)
	require.NoError(t, err)
	assert.Empty(t, deployment.GetProcessNames(om.ReplicaSet{}, rs.Name), "the partial deployment must be removed")
}

func TestReplicaSetFinalizerReleasesFinalizerWhenInputsMissing(t *testing.T) {
	ctx := context.Background()
	rs := DefaultReplicaSetBuilder().SetName("missing-inputs").Build()
	rs.Finalizers = []string{util.MongoDBFinalizer}
	fakeClient := mock.NewEmptyFakeClientBuilder().WithObjects(rs).Build()
	omFactory := om.NewCachedOMConnectionFactory(om.NewEmptyMockedOmConnection)
	reconciler := newReplicaSetReconciler(ctx, fakeClient, nil, "", "", false, false, false, "", "", corev1.PullNever, architectures.NonStatic, architectures.ImageTypeUBI9, omFactory.GetConnectionFunc, nil, certs.CertManagerReadiness{})

	require.NoError(t, fakeClient.Delete(ctx, rs))
	_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: rs.ObjectKey()})
	require.NoError(t, err)

	err = fakeClient.Get(ctx, rs.ObjectKey(), &mdbv1.MongoDB{})
	require.True(t, apiErrors.IsNotFound(err), "the resource must be gone when cleanup inputs are missing")
}

func TestFinalizerExistsBeforeOpsManagerConnection(t *testing.T) {
	ctx := context.Background()
	rs := DefaultReplicaSetBuilder().SetName("finalizer-before-om").Build()
	reconciler, fakeClient, omConnectionFactory := defaultReplicaSetReconciler(ctx, nil, "", "", rs, architectures.NonStatic)

	var sawFinalizer bool
	omConnectionFactory.SetPostCreateHook(func(connection om.Connection) {
		fetched := &mdbv1.MongoDB{}
		if err := fakeClient.Get(ctx, rs.ObjectKey(), fetched); err != nil {
			return
		}
		sawFinalizer = sawFinalizer || slices.Contains(fetched.Finalizers, util.MongoDBFinalizer)
	})

	checkReconcileSuccessful(ctx, t, reconciler, rs, fakeClient)
	assert.True(t, sawFinalizer, "the finalizer must be stored before the first Ops Manager connection")
}

// TestLookupCorrespondingSearchResource_AuthGate pins the database-controller gate: a search
// resource whose sync-source auth is incompatible with the source MongoDB (e.g. a default
// SCRAM search on an x509-only source) must not wire the search endpoints into the automation
// config — the search deployment fails its own reconcile for the same reason.
func TestLookupCorrespondingSearchResource_AuthGate(t *testing.T) {
	ctx := context.Background()
	newSource := func(modes ...mdbv1.AuthMode) *mdbv1.MongoDB {
		return DefaultReplicaSetBuilder().
			SetName("my-om-db").
			SetVersion("8.2.0").
			SetAuthentication(&mdbv1.Authentication{Enabled: true, Modes: modes}).
			Build()
	}
	newSearch := func(x509 bool) *searchv1.MongoDBSearch {
		s := &searchv1.MongoDBSearch{
			ObjectMeta: metav1.ObjectMeta{Name: "search", Namespace: mock.TestNamespace},
			Spec: searchv1.MongoDBSearchSpec{
				Source: &searchv1.MongoDBSource{
					MongoDBResourceRef: &userv1.MongoDBResourceRef{Name: "my-om-db"},
				},
			},
		}
		if x509 {
			s.Spec.Source.X509 = &searchv1.X509Auth{ClientCertificateSecret: corev1.LocalObjectReference{Name: "x509-cert"}}
		}
		return s
	}
	lookup := func(t *testing.T, mdb *mdbv1.MongoDB, search *searchv1.MongoDBSearch) *searchv1.MongoDBSearch {
		t.Helper()
		reconciler, kubeClient, _ := defaultReplicaSetReconciler(ctx, nil, "", "", mdb, architectures.NonStatic)
		require.NoError(t, kubeClient.Create(ctx, search))
		helper := &ReplicaSetReconcilerHelper{resource: mdb, reconciler: reconciler, log: zap.S()}
		found, err := helper.lookupCorrespondingSearchResource(ctx)
		require.NoError(t, err)
		return found
	}

	t.Run("x509-only source with a default SCRAM search is not wired", func(t *testing.T) {
		assert.Nil(t, lookup(t, newSource(mdbv1.AuthMode("X509")), newSearch(false)),
			"the auth-incompatible combination must not wire the search endpoints")
	})
	t.Run("x509-only source with an x509 search is wired", func(t *testing.T) {
		assert.NotNil(t, lookup(t, newSource(mdbv1.AuthMode("X509")), newSearch(true)))
	})
	t.Run("SCRAM source with a default SCRAM search is wired", func(t *testing.T) {
		assert.NotNil(t, lookup(t, newSource(mdbv1.AuthMode("SCRAM-SHA-256")), newSearch(false)))
	})
}

func TestValidateStaticGAStatefulSet(t *testing.T) {
	newStatefulSet := func(strategy appsv1.StatefulSetUpdateStrategyType, env []corev1.EnvVar) appsv1.StatefulSet {
		return appsv1.StatefulSet{Spec: appsv1.StatefulSetSpec{
			UpdateStrategy: appsv1.StatefulSetUpdateStrategy{Type: strategy},
			Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{
				{Name: util.AgentContainerName, Env: env},
			}}},
		}}
	}

	expectedError := fmt.Sprintf("static-ga replica set requires update strategy OnDelete and the agent env %s",
		util.InfraRevisionEnv)
	infraRevisionEnv := []corev1.EnvVar{{
		Name: util.InfraRevisionEnv,
		ValueFrom: &corev1.EnvVarSource{
			FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.labels['controller-revision-hash']"},
		},
	}}

	tests := []struct {
		name          string
		sts           appsv1.StatefulSet
		expectedError string
	}{
		{
			name: "OnDelete with the infra revision fieldRef env",
			sts:  newStatefulSet(appsv1.OnDeleteStatefulSetStrategyType, infraRevisionEnv),
		},
		{
			name:          "OnDelete without the env",
			sts:           newStatefulSet(appsv1.OnDeleteStatefulSetStrategyType, nil),
			expectedError: expectedError,
		},
		{
			name:          "RollingUpdate with the env",
			sts:           newStatefulSet(appsv1.RollingUpdateStatefulSetStrategyType, infraRevisionEnv),
			expectedError: expectedError,
		},
		{
			name: "OnDelete with a literal revision env",
			sts: newStatefulSet(appsv1.OnDeleteStatefulSetStrategyType, []corev1.EnvVar{
				{Name: util.InfraRevisionEnv, Value: "rev"},
			}),
			expectedError: expectedError,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateStaticGAStatefulSet(tt.sts)
			if tt.expectedError == "" {
				require.NoError(t, err)
				return
			}
			require.EqualError(t, err, tt.expectedError)
		})
	}
}
