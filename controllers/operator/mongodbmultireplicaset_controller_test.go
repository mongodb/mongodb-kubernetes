package operator

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiErrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1"
	"github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/mdb"
	"github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/mdbmulti"
	omv1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/om"
	"github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/status"
	"github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/status/pvc"
	"github.com/mongodb/mongodb-kubernetes/controllers/om"
	"github.com/mongodb/mongodb-kubernetes/controllers/om/backup"
	"github.com/mongodb/mongodb-kubernetes/controllers/om/deployment"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/certs"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/connection"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/connectionstring"
	operatorConstruct "github.com/mongodb/mongodb-kubernetes/controllers/operator/construct"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/create"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/mock"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/project"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/watch"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/workflow"
	"github.com/mongodb/mongodb-kubernetes/pkg/agentVersionManagement"
	"github.com/mongodb/mongodb-kubernetes/pkg/images"
	"github.com/mongodb/mongodb-kubernetes/pkg/kube"
	kubernetesClient "github.com/mongodb/mongodb-kubernetes/pkg/kube/client"
	"github.com/mongodb/mongodb-kubernetes/pkg/kube/configmap"
	"github.com/mongodb/mongodb-kubernetes/pkg/kube/secret"
	"github.com/mongodb/mongodb-kubernetes/pkg/multicluster"
	"github.com/mongodb/mongodb-kubernetes/pkg/multicluster/failedcluster"
	"github.com/mongodb/mongodb-kubernetes/pkg/multicluster/memberwatch"
	"github.com/mongodb/mongodb-kubernetes/pkg/tls"
	"github.com/mongodb/mongodb-kubernetes/pkg/util"
	"github.com/mongodb/mongodb-kubernetes/pkg/util/architectures"
	"github.com/mongodb/mongodb-kubernetes/pkg/util/constants"
)

func init() {
	logger, _ := zap.NewDevelopment()
	zap.ReplaceGlobals(logger)
}

var clusters = []string{"api1.kube.com", "api2.kube.com", "api3.kube.com"}

func TestMultiReplicaSetContainerImageTypeRejection(t *testing.T) {
	ctx := context.Background()
	for _, inherited := range []bool{false, true} {
		t.Run(fmt.Sprintf("inherited=%t", inherited), func(t *testing.T) {
			mrs := mdbmulti.DefaultMultiReplicaSetBuilder().SetClusterSpecList(clusters).Build()
			if !inherited {
				mrs.SetAnnotations(map[string]string{architectures.ContainerImageTypeAnnotation: "ubi8"})
			}
			r, cl, members, factory := defaultMultiReplicaSetReconciler(ctx, nil, "", "", mrs, architectures.Static)
			if inherited {
				r.defaultImageType = architectures.ImageTypeUBI8
			}
			factory.SetPostCreateHook(func(om.Connection) {
				t.Error("invalid image type must be rejected before connecting to Ops Manager")
			})
			result, err := r.Reconcile(ctx, requestFromObject(mrs))
			require.NoError(t, err)
			assert.Equal(t, reconcile.Result{}, result)
			require.NoError(t, cl.Get(ctx, kube.ObjectKeyFromApiObject(mrs), mrs))
			assert.Equal(t, status.PhaseFailed, mrs.Status.Phase)
			assert.Contains(t, mrs.Status.Message, "not supported with static architecture")
			for name, member := range members {
				statefulSets := &appsv1.StatefulSetList{}
				require.NoError(t, member.List(ctx, statefulSets))
				assert.Empty(t, statefulSets.Items, name)
			}
		})
	}
}

func TestMultiReplicaSetHostnameConfigMapUsesStableClusterIndexes(t *testing.T) {
	ctx := context.Background()
	mrs := mdbmulti.DefaultMultiReplicaSetBuilder().SetClusterSpecList(clusters).Build()
	mrs.Spec.Mapping = map[string]int{clusters[0]: 5, clusters[1]: 3, clusters[2]: 8}
	mrs.Spec.ClusterSpecList[0], mrs.Spec.ClusterSpecList[2] = mrs.Spec.ClusterSpecList[2], mrs.Spec.ClusterSpecList[0]
	reconciler, _, members, _ := defaultMultiReplicaSetReconciler(ctx, nil, "", "", mrs, architectures.NonStatic)
	require.NoError(t, reconciler.reconcileHostnameOverrideConfigMap(ctx, zap.S(), *mrs, lastAchievedFromAnnotation(t, mrs)))
	for _, item := range mrs.Spec.ClusterSpecList {
		cm := corev1.ConfigMap{}
		require.NoError(t, members[item.ClusterName].Get(ctx, kube.ObjectKey(mrs.Namespace, mrs.Name+"-hostname-override"), &cm))
		for pod := range item.Members {
			name := fmt.Sprintf("%s-%d-%d", mrs.Name, mrs.Spec.Mapping[item.ClusterName], pod)
			assert.Equal(t, name+"-svc."+mrs.Namespace+".svc.cluster.local", cm.Data[name])
		}
	}
}

func TestMultiReplicaSetHostnameConfigMapUsesClusterIndexesFromState(t *testing.T) {
	ctx := context.Background()
	mapping := map[string]int{clusters[0]: 5, clusters[1]: 3, clusters[2]: 8}
	mrs := mdbmulti.DefaultMultiReplicaSetBuilder().SetClusterSpecList(clusters).Build()
	setMembers(mrs, 2, 2, 2)
	reconciler, c, members, _ := defaultMultiReplicaSetReconciler(ctx, nil, "", "", mrs, architectures.NonStatic)
	writeMultiReplicaSetDeploymentState(ctx, t, c, mrs, &MultiReplicaSetDeploymentState{CommonDeploymentState: CommonDeploymentState{ClusterMapping: mapping}})

	checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, c, false)

	assert.Equal(t, mapping, readMultiReplicaSetDeploymentState(ctx, t, c, mrs).ClusterMapping)
	for _, item := range mrs.Spec.ClusterSpecList {
		cm := corev1.ConfigMap{}
		require.NoError(t, members[item.ClusterName].Get(ctx, kube.ObjectKey(mrs.Namespace, mrs.Name+"-hostname-override"), &cm))
		for pod := range item.Members {
			name := fmt.Sprintf("%s-%d-%d", mrs.Name, mapping[item.ClusterName], pod)
			assert.Equal(t, name+"-svc."+mrs.Namespace+".svc.cluster.local", cm.Data[name])
		}
	}
}

func checkMultiReconcileSuccessful(ctx context.Context, t *testing.T, reconciler reconcile.Reconciler, m *mdbmulti.MongoDBMultiCluster, client client.Client, shouldRequeue bool) {
	err := client.Update(ctx, m)
	assert.NoError(t, err)

	result, e := reconciler.Reconcile(ctx, requestFromObject(m))
	assert.NoError(t, e)
	if shouldRequeue {
		assert.True(t, result.RequeueAfter > 0)
	} else {
		assert.Equal(t, reconcile.Result{RequeueAfter: util.TWENTY_FOUR_HOURS}, result)
	}

	// fetch the last updates as the reconciliation loop can update the mdb resource.
	err = client.Get(ctx, kube.ObjectKey(m.Namespace, m.Name), m)
	assert.NoError(t, err)
}

func TestMultiReplicaSetManagedCABundleOrderingAndRolloutGate(t *testing.T) {
	ctx := t.Context()
	mrs := mdbmulti.DefaultMultiReplicaSetBuilder().
		SetClusterSpecList(clusters).
		SetSecurity(&mdb.Security{ManagedCertificate: &mdb.ManagedCertificate{}}).
		Build()
	reconciler, central, members, _ := defaultMultiReplicaSetReconciler(ctx, nil, "", "", mrs, architectures.NonStatic)

	require.NoError(t, central.Create(ctx, &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: certs.ManagedServerCABundleConfigMapName(mrs.Name), Namespace: mrs.Namespace},
		Data:       map[string]string{util.LatestHashSecretKey: "new-server"},
	}))

	replicas := int32(1)
	for _, clusterName := range clusters {
		sts := &appsv1.StatefulSet{
			ObjectMeta: metav1.ObjectMeta{Name: mrs.MultiStatefulsetName(mrs.ClusterNum(clusterName)), Namespace: mrs.Namespace},
			Spec: appsv1.StatefulSetSpec{
				Replicas:       &replicas,
				UpdateStrategy: appsv1.StatefulSetUpdateStrategy{Type: appsv1.OnDeleteStatefulSetStrategyType},
				Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
					operatorConstruct.ManagedServerCABundleHashAnnotation: "old-server",
				}}},
			},
		}
		require.NoError(t, members[clusterName].Create(ctx, sts))
		require.NoError(t, members[clusterName].Create(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
			Name:        fmt.Sprintf("%s-0", sts.Name),
			Namespace:   mrs.Namespace,
			Annotations: map[string]string{operatorConstruct.ManagedServerCABundleHashAnnotation: "old-server"},
		}, Status: corev1.PodStatus{Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}}))
	}

	changed, err := reconciler.managedCABundleHashChangedInMemberClusters(ctx, mrs, lastAchievedFromAnnotation(t, mrs), "new-server", "")
	require.NoError(t, err)
	assert.True(t, changed, "a member-cluster StatefulSet with the previous bundle must force the automation config first")

	rolled, err := reconciler.managedCABundleRolloutComplete(ctx, mrs, lastAchievedFromAnnotation(t, mrs))
	require.NoError(t, err)
	assert.False(t, rolled, "every declared member cluster must have rolled before the leaf re-issue")

	for _, clusterName := range clusters {
		stsName := mrs.MultiStatefulsetName(mrs.ClusterNum(clusterName))
		sts := &appsv1.StatefulSet{}
		require.NoError(t, members[clusterName].Get(ctx, kube.ObjectKey(mrs.Namespace, stsName), sts))
		sts.Spec.Template.Annotations[operatorConstruct.ManagedServerCABundleHashAnnotation] = "new-server"
		require.NoError(t, members[clusterName].Update(ctx, sts))
		pod := &corev1.Pod{}
		require.NoError(t, members[clusterName].Get(ctx, kube.ObjectKey(mrs.Namespace, fmt.Sprintf("%s-0", stsName)), pod))
		pod.Annotations[operatorConstruct.ManagedServerCABundleHashAnnotation] = "new-server"
		require.NoError(t, members[clusterName].Update(ctx, pod))
	}

	rolled, err = reconciler.managedCABundleRolloutComplete(ctx, mrs, lastAchievedFromAnnotation(t, mrs))
	require.NoError(t, err)
	assert.True(t, rolled)
}

func TestMultiReplicaSetManagedCABundleAdoptionKeepsAutomationConfigAfterStatefulSet(t *testing.T) {
	ctx := t.Context()
	mrs := mdbmulti.DefaultMultiReplicaSetBuilder().
		SetClusterSpecList(clusters).
		SetSecurity(&mdb.Security{ManagedCertificate: &mdb.ManagedCertificate{}}).
		Build()
	reconciler, _, members, _ := defaultMultiReplicaSetReconciler(ctx, nil, "", "", mrs, architectures.NonStatic)

	replicas := int32(1)
	for _, clusterName := range clusters {
		stsName := mrs.MultiStatefulsetName(mrs.ClusterNum(clusterName))
		sts := &appsv1.StatefulSet{
			ObjectMeta: metav1.ObjectMeta{Name: stsName, Namespace: mrs.Namespace},
			Spec: appsv1.StatefulSetSpec{
				Replicas: &replicas,
				Template: corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{{Name: util.DatabaseContainerName}},
						Volumes: []corev1.Volume{{
							Name:         util.SecretVolumeName,
							VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: stsName + "-cert-pem"}},
						}},
					},
				},
			},
		}
		require.NoError(t, members[clusterName].Create(ctx, sts))
	}

	changed, err := reconciler.managedCABundleHashChangedInMemberClusters(ctx, mrs, lastAchievedFromAnnotation(t, mrs), "new-server", "")
	require.NoError(t, err)
	assert.False(t, changed, "the pods still mount the legacy Secret, so the StatefulSets go first")

	for _, clusterName := range clusters {
		stsName := mrs.MultiStatefulsetName(mrs.ClusterNum(clusterName))
		sts := &appsv1.StatefulSet{}
		require.NoError(t, members[clusterName].Get(ctx, kube.ObjectKey(mrs.Namespace, stsName), sts))
		sts.Spec.Template.Spec.Volumes[0].Secret.SecretName = stsName + "-managed-cert-pem"
		require.NoError(t, members[clusterName].Update(ctx, sts))
	}

	changed, err = reconciler.managedCABundleHashChangedInMemberClusters(ctx, mrs, lastAchievedFromAnnotation(t, mrs), "new-server", "")
	require.NoError(t, err)
	assert.True(t, changed, "a StatefulSet that mounts managed certificates is already managed, even without the annotation")

	for _, clusterName := range clusters {
		sts := &appsv1.StatefulSet{}
		require.NoError(t, members[clusterName].Get(ctx, kube.ObjectKey(mrs.Namespace, mrs.MultiStatefulsetName(mrs.ClusterNum(clusterName))), sts))
		sts.Annotations = map[string]string{util.AppDBMigrationReadyAnnotation: trueString}
		require.NoError(t, members[clusterName].Update(ctx, sts))
	}
	changed, err = reconciler.managedCABundleHashChangedInMemberClusters(ctx, mrs, lastAchievedFromAnnotation(t, mrs), "new-server", "")
	require.NoError(t, err)
	assert.False(t, changed, "released AppDB pods still run headless agents even when their certs are already managed")
}

func TestChangingFCVMultiCluster(t *testing.T) {
	ctx := context.Background()
	mrs := mdbmulti.DefaultMultiReplicaSetBuilder().SetClusterSpecList(clusters).Build()
	reconciler, cl, _, _ := defaultMultiReplicaSetReconciler(ctx, nil, "", "", mrs, architectures.NonStatic)
	checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, cl, false)

	// Helper function to update and verify FCV
	verifyFCV := func(version, expectedFCV string, fcvOverride *string, t *testing.T) {
		if fcvOverride != nil {
			mrs.Spec.FeatureCompatibilityVersion = fcvOverride
		}

		mrs.Spec.Version = version
		_ = cl.Update(ctx, mrs)
		checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, cl, false)
		assert.Equal(t, expectedFCV, mrs.Status.FeatureCompatibilityVersion)
	}

	testFCVsCases(t, verifyFCV)
}

func TestLinkToOpsManagerIsReportedInStatus(t *testing.T) {
	ctx := context.Background()
	mrs := mdbmulti.DefaultMultiReplicaSetBuilder().SetClusterSpecList(clusters).Build()
	reconciler, client, _, _ := defaultMultiReplicaSetReconciler(ctx, nil, "", "", mrs, architectures.NonStatic)
	checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, client, false)

	require.NoError(t, client.Get(ctx, kube.ObjectKey(mrs.Namespace, mrs.Name), mrs))
	assert.Equal(t, deployment.Link(om.TestURL, om.TestGroupID), mrs.Status.Link)
}

func TestCreateMultiReplicaSet(t *testing.T) {
	ctx := context.Background()
	mrs := mdbmulti.DefaultMultiReplicaSetBuilder().SetClusterSpecList(clusters).Build()

	reconciler, client, _, _ := defaultMultiReplicaSetReconciler(ctx, nil, "", "", mrs, architectures.NonStatic)
	checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, client, false)
}

func TestMultiReplicaSetReconcileRegistersDeploymentTelemetryMapping(t *testing.T) {
	ctx := context.Background()
	mrs := mdbmulti.DefaultMultiReplicaSetBuilder().SetClusterSpecList(clusters).Build()
	mrs.SetUID(types.UID("multi-replica-set-uid"))
	reconciler, kubeClient, _, _ := defaultMultiReplicaSetReconcilerWithConnectionFactory(ctx, nil, "", "", mrs, architectures.NonStatic, monitoringMappingConnectionFactory())

	runMultiReconcileAndRequireMonitoringMapping(ctx, t, reconciler, reconciler.ReconcileCommonController, kubeClient, mrs, mrs.GetResourceName())
}

func TestMultiReplicaSetHostnameConfigMaps(t *testing.T) {
	for _, architecture := range []architectures.DefaultArchitecture{architectures.Static, architectures.NonStatic} {
		for _, external := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/external=%t", architecture, external), func(t *testing.T) {
				ctx := context.Background()
				builder := mdbmulti.DefaultMultiReplicaSetBuilder().SetClusterSpecList(clusters)
				if external {
					builder.SetExternalAccess(mdb.ExternalAccessConfiguration{ExternalDomain: new("cluster-%d.testing")}, new("cluster-%d.testing"))
				}
				mrs := builder.Build()
				reconciler, centralClient, memberClients, factory := defaultMultiReplicaSetReconciler(ctx, nil, "", "", mrs, architecture)
				factory.SetPostCreateHook(func(connection om.Connection) {
					connection.(*om.MockedOmConnection).SetAgentVersion("12.0.30.7791-1", "")
					connection.(*om.MockedOmConnection).Hostnames = calculateHostNamesForExternalDomains(mrs)
				})
				checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, centralClient, false)
				for _, item := range mrs.Spec.ClusterSpecList {
					member := memberClients[item.ClusterName]
					cm := corev1.ConfigMap{}
					require.NoError(t, member.Get(ctx, kube.ObjectKey(mrs.Namespace, mrs.Name+"-hostname-override"), &cm))
					assert.Equal(t, mrs.GetOwnerLabels(), cm.Labels)
					assert.Empty(t, cm.OwnerReferences)
					require.Len(t, cm.Data, item.Members)
					for pod := range item.Members {
						name := fmt.Sprintf("%s-%d-%d", mrs.Name, mrs.ClusterNum(item.ClusterName), pod)
						hostname := name + "-svc." + mrs.Namespace + ".svc." + mrs.Spec.GetClusterDomain()
						if domain := mrs.Spec.GetExternalDomainForMemberCluster(item.ClusterName); domain != nil {
							hostname = name + "." + *domain
						}
						assert.Equal(t, hostname, cm.Data[name])
					}
					sts := appsv1.StatefulSet{}
					require.NoError(t, member.Get(ctx, kube.ObjectKey(mrs.Namespace, mrs.MultiStatefulsetName(mrs.ClusterNum(item.ClusterName))), &sts))
					for _, c := range sts.Spec.Template.Spec.Containers {
						assert.Contains(t, c.VolumeMounts, corev1.VolumeMount{Name: cm.Name, MountPath: "/opt/scripts/config"})
					}
					if architecture == architectures.NonStatic {
						require.NotEmpty(t, sts.Spec.Template.Spec.InitContainers)
						for _, c := range sts.Spec.Template.Spec.InitContainers {
							assert.Contains(t, c.VolumeMounts, corev1.VolumeMount{Name: cm.Name, MountPath: "/opt/scripts/config"})
						}
					}
					assert.Empty(t, sts.Spec.Template.Spec.Containers[0].Args)
				}
			})
		}
	}
}

func TestMultiReplicaSetClusterReconcileContainerImages(t *testing.T) {
	databaseRelatedImageEnv := fmt.Sprintf("RELATED_IMAGE_%s_1_0_0", util.NonStaticDatabaseEnterpriseImage)
	initDatabaseRelatedImageEnv := fmt.Sprintf("RELATED_IMAGE_%s_2_0_0", util.InitDatabaseImageUrlEnv)

	imageUrlsMock := images.ImageUrls{
		databaseRelatedImageEnv:     "quay.io/mongodb/mongodb-kubernetes-database:@sha256:MONGODB_DATABASE",
		initDatabaseRelatedImageEnv: "quay.io/mongodb/mongodb-kubernetes-init-database:@sha256:MONGODB_INIT_DATABASE",
	}

	ctx := context.Background()
	mrs := mdbmulti.DefaultMultiReplicaSetBuilder().SetClusterSpecList(clusters).SetVersion("8.0.0").Build()
	reconciler, kubeClient, memberClients, _ := defaultMultiReplicaSetReconciler(ctx, imageUrlsMock, "2.0.0", "1.0.0", mrs, architectures.NonStatic)

	checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, kubeClient, false)

	clusterSpecs, err := clusterSpecItemsFromAnnotation(mrs)
	require.NoError(t, err)
	for _, item := range clusterSpecs {
		c := memberClients[item.ClusterName]

		t.Run(item.ClusterName, func(t *testing.T) {
			sts := appsv1.StatefulSet{}
			err := c.Get(ctx, kube.ObjectKey(mrs.Namespace, mrs.MultiStatefulsetName(mrs.ClusterNum(item.ClusterName))), &sts)
			require.NoError(t, err)

			require.Len(t, sts.Spec.Template.Spec.InitContainers, 1)
			require.Len(t, sts.Spec.Template.Spec.Containers, 1)

			assert.Equal(t, "quay.io/mongodb/mongodb-kubernetes-init-database:@sha256:MONGODB_INIT_DATABASE", sts.Spec.Template.Spec.InitContainers[0].Image)
			assert.Equal(t, "quay.io/mongodb/mongodb-kubernetes-database:@sha256:MONGODB_DATABASE", sts.Spec.Template.Spec.Containers[0].Image)
		})
	}
}

func TestMultiReplicaSetClusterReconcileContainerImagesWithStaticArchitecture(t *testing.T) {
	databaseRelatedImageEnv := fmt.Sprintf("RELATED_IMAGE_%s_8_0_0_ubi9", util.MongodbImageEnv)

	imageUrlsMock := images.ImageUrls{
		util.AgentImageUrlEnv:   "quay.io/mongodb/mongodb-agent",
		util.MongodbImageEnv:    "quay.io/mongodb/mongodb-enterprise-server",
		databaseRelatedImageEnv: "quay.io/mongodb/mongodb-enterprise-server:@sha256:MONGODB_DATABASE",
	}

	ctx := context.Background()
	mrs := mdbmulti.DefaultMultiReplicaSetBuilder().SetClusterSpecList(clusters).SetVersion("8.0.0").Build()
	reconciler, kubeClient, memberClients, omConnectionFactory := defaultMultiReplicaSetReconciler(ctx, imageUrlsMock, "", "", mrs, architectures.Static)
	omConnectionFactory.SetPostCreateHook(func(connection om.Connection) {
		connection.(*om.MockedOmConnection).SetAgentVersion("12.0.30.7791-1", "")
	})

	checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, kubeClient, false)

	clusterSpecs, err := clusterSpecItemsFromAnnotation(mrs)
	require.NoError(t, err)
	for _, item := range clusterSpecs {
		c := memberClients[item.ClusterName]

		t.Run(item.ClusterName, func(t *testing.T) {
			sts := appsv1.StatefulSet{}
			err := c.Get(ctx, kube.ObjectKey(mrs.Namespace, mrs.MultiStatefulsetName(mrs.ClusterNum(item.ClusterName))), &sts)
			require.NoError(t, err)

			assert.Len(t, sts.Spec.Template.Spec.InitContainers, 0)
			require.Len(t, sts.Spec.Template.Spec.Containers, 2)

			// Version from OM
			VerifyStaticContainers(t, sts.Spec.Template.Spec.Containers)
		})
	}
}

func TestMultiReplicaSetClusterReconcileContainerImageType(t *testing.T) {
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
			mrs := mdbmulti.DefaultMultiReplicaSetBuilder().SetClusterSpecList(clusters).SetVersion("8.0.23").Build()
			mrs.SetAnnotations(test.annotations)
			reconciler, kubeClient, memberClients, omConnectionFactory := defaultMultiReplicaSetReconciler(ctx, imageUrlsMock, "", "", mrs, architectures.Static)
			reconciler.defaultImageType = test.defaultImageType
			omConnectionFactory.SetPostCreateHook(func(connection om.Connection) {
				connection.(*om.MockedOmConnection).SetAgentVersion("12.0.30.7791-1", "")
			})

			checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, kubeClient, false)

			clusterSpecs, err := clusterSpecItemsFromAnnotation(mrs)
			require.NoError(t, err)
			for _, item := range clusterSpecs {
				sts := appsv1.StatefulSet{}
				err := memberClients[item.ClusterName].Get(ctx, kube.ObjectKey(mrs.Namespace, mrs.MultiStatefulsetName(mrs.ClusterNum(item.ClusterName))), &sts)
				require.NoError(t, err)
				assert.Equal(t, imageUrlsMock[relatedImageEnv], findContainerImage(sts.Spec.Template.Spec.Containers, util.DatabaseContainerName), item.ClusterName)
			}
		})
	}
}

func TestMultiReplicaSetContainerImageTypeAnnotationWarning(t *testing.T) {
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
			mrs := mdbmulti.DefaultMultiReplicaSetBuilder().SetClusterSpecList(clusters).Build()
			mrs.SetAnnotations(map[string]string{architectures.ContainerImageTypeAnnotation: test.imageType})
			reconciler, kubeClient, _, omConnectionFactory := defaultMultiReplicaSetReconciler(ctx, imageUrlsMock, "", "", mrs, test.defaultArchitecture)
			omConnectionFactory.SetPostCreateHook(func(connection om.Connection) {
				connection.(*om.MockedOmConnection).SetAgentVersion("12.0.30.7791-1", "")
			})

			checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, kubeClient, false)

			assert.Equal(t, test.wantWarning, hasContainerImageTypeWarning(mrs.Status.Warnings), "status warnings: %v", mrs.Status.Warnings)
		})
	}
}

func TestReconcilePVCResizeMultiCluster(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()

		configuration := v1.StatefulSetConfiguration{
			SpecWrapper: v1.StatefulSetSpecWrapper{
				Spec: appsv1.StatefulSetSpec{
					VolumeClaimTemplates: []corev1.PersistentVolumeClaim{
						{
							ObjectMeta: metav1.ObjectMeta{
								Name: "data",
							},
							Spec: corev1.PersistentVolumeClaimSpec{
								StorageClassName: new("test"),
								Resources: corev1.VolumeResourceRequirements{
									Requests: map[corev1.ResourceName]resource.Quantity{corev1.ResourceStorage: resource.MustParse("1Gi")},
								},
							},
						},
					},
				},
			},
		}
		mrs := mdbmulti.DefaultMultiReplicaSetBuilder().SetClusterSpecList(clusters).Build()
		mrs.Spec.StatefulSetConfiguration = &configuration

		reconciler, c, clusterMap, _ := defaultMultiReplicaSetReconciler(ctx, nil, "", "", mrs, architectures.NonStatic)

		// first, we create the shardedCluster with sts and pvc,
		// no resize happening, even after running reconcile multiple times
		checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, c, false)
		testNoResizeMulti(t, c, ctx, mrs)

		checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, c, false)
		testNoResizeMulti(t, c, ctx, mrs)

		createdConfigPVCs := getPVCsMulti(t, ctx, mrs, clusterMap)

		newSize := "2Gi"
		configuration.SpecWrapper.Spec.VolumeClaimTemplates[0].Spec.Resources.Requests = map[corev1.ResourceName]resource.Quantity{corev1.ResourceStorage: resource.MustParse(newSize)}
		mrs.Spec.StatefulSetConfiguration = &configuration
		err := c.Update(ctx, mrs)
		assert.NoError(t, err)

		_, e := reconciler.Reconcile(ctx, requestFromObject(mrs))
		assert.NoError(t, e)

		// its only one sts in the pvc status, since we haven't started the next one yet
		testMDBStatusMulti(t, c, ctx, mrs, status.PhasePending, status.PVCS{{Phase: pvc.PhasePVCResize, StatefulsetName: "temple-0"}})

		testPVCSizeHasIncreased(t, createdConfigPVCs[0].client, ctx, newSize, "temple-0")

		// Running the same resize makes no difference, we are still resizing
		_, e = reconciler.Reconcile(ctx, requestFromObject(mrs))
		assert.NoError(t, e)

		testMDBStatusMulti(t, c, ctx, mrs, status.PhasePending, status.PVCS{{Phase: pvc.PhasePVCResize, StatefulsetName: "temple-0"}})

		// update the first stses pvc to be ready
		for _, claim := range createdConfigPVCs[0].persistentVolumeClaims {
			setPVCWithUpdatedResource(ctx, t, createdConfigPVCs[0].client, &claim)
		}

		// Running reconcile again should go into orphan
		_, e = reconciler.Reconcile(ctx, requestFromObject(mrs))
		assert.NoError(t, e)

		// the second pvc is now getting resized
		testMDBStatusMulti(t, c, ctx, mrs, status.PhasePending, status.PVCS{
			{Phase: pvc.PhaseSTSOrphaned, StatefulsetName: "temple-0"},
			{Phase: pvc.PhasePVCResize, StatefulsetName: "temple-1"},
		})
		// Running reconcile again second pvcState should go into orphan, third one should start

		// update the first stse pvc to be ready
		for _, claim := range createdConfigPVCs[1].persistentVolumeClaims {
			setPVCWithUpdatedResource(ctx, t, createdConfigPVCs[1].client, &claim)
		}

		_, e = reconciler.Reconcile(ctx, requestFromObject(mrs))
		assert.NoError(t, e)

		testMDBStatusMulti(t, c, ctx, mrs, status.PhasePending, status.PVCS{
			{Phase: pvc.PhaseSTSOrphaned, StatefulsetName: "temple-0"},
			{Phase: pvc.PhaseSTSOrphaned, StatefulsetName: "temple-1"},
			{Phase: pvc.PhasePVCResize, StatefulsetName: "temple-2"},
		})

		// pvc aren't resized. therefore same status expected
		_, e = reconciler.Reconcile(ctx, requestFromObject(mrs))
		assert.NoError(t, e)

		testMDBStatusMulti(t, c, ctx, mrs, status.PhasePending, status.PVCS{
			{Phase: pvc.PhaseSTSOrphaned, StatefulsetName: "temple-0"},
			{Phase: pvc.PhaseSTSOrphaned, StatefulsetName: "temple-1"},
			{Phase: pvc.PhasePVCResize, StatefulsetName: "temple-2"},
		})

		// update the first stse pvc to be ready
		for _, claim := range createdConfigPVCs[2].persistentVolumeClaims {
			setPVCWithUpdatedResource(ctx, t, createdConfigPVCs[2].client, &claim)
		}

		// We move from resize → orphaned and in the final call in the reconciling to running and
		// remove the PVCs.
		_, err = reconciler.Reconcile(ctx, requestFromObject(mrs))
		assert.NoError(t, err)

		// We are now in the running phase, since all statefulsets have finished resizing; therefore,
		// no pvc phase is shown anymore
		testMDBStatusMulti(t, c, ctx, mrs, status.PhaseRunning, nil)

		for _, item := range mrs.Spec.ClusterSpecList {
			c := clusterMap[item.ClusterName]
			stsName := mrs.MultiStatefulsetName(mrs.ClusterNum(item.ClusterName))
			testStatefulsetHasAnnotationAndCorrectSize(t, c, ctx, mrs.Namespace, stsName)
		}

		_, e = reconciler.Reconcile(ctx, requestFromObject(mrs))
		require.NoError(t, e)

		// We are now in the running phase, since all statefulsets have finished resizing; therefore,
		// no pvc phase is shown anymore
		testMDBStatusMulti(t, c, ctx, mrs, status.PhaseRunning, nil)
	})
}

type pvcClient struct {
	persistentVolumeClaims []corev1.PersistentVolumeClaim
	client                 client.Client
}

func getPVCsMulti(t *testing.T, ctx context.Context, mrs *mdbmulti.MongoDBMultiCluster, memberClusterMap map[string]client.Client) []pvcClient {
	var createdConfigPVCs []pvcClient
	for _, item := range mrs.Spec.ClusterSpecList {
		c := memberClusterMap[item.ClusterName]
		statefulSetName := mrs.MultiStatefulsetName(mrs.ClusterNum(item.ClusterName))
		sts := appsv1.StatefulSet{}
		err := c.Get(ctx, kube.ObjectKey(mrs.Namespace, statefulSetName), &sts)
		require.NoError(t, err)
		createdConfigPVCs = append(createdConfigPVCs, pvcClient{persistentVolumeClaims: createPVCs(t, sts, c), client: c})
	}
	return createdConfigPVCs
}

func testNoResizeMulti(t *testing.T, c kubernetesClient.Client, ctx context.Context, mrs *mdbmulti.MongoDBMultiCluster) {
	m := mdbmulti.MongoDBMultiCluster{}
	err := c.Get(ctx, kube.ObjectKey(mrs.Namespace, mrs.Name), &m)
	assert.NoError(t, err)
	assert.Nil(t, m.Status.PVCs)
}

func testMDBStatusMulti(t *testing.T, c kubernetesClient.Client, ctx context.Context, mrs *mdbmulti.MongoDBMultiCluster, expectedMDBPhase status.Phase, expectedPVCS status.PVCS) {
	m := mdbmulti.MongoDBMultiCluster{}
	err := c.Get(ctx, kube.ObjectKey(mrs.Namespace, mrs.Name), &m)
	require.NoError(t, err)
	require.Equal(t, expectedMDBPhase, m.Status.Phase)
	require.Equal(t, expectedPVCS, m.Status.PVCs)
}

func TestReconcileFails_WhenProjectConfig_IsNotFound(t *testing.T) {
	ctx := context.Background()
	mrs := mdbmulti.DefaultMultiReplicaSetBuilder().SetClusterSpecList(clusters).Build()

	reconciler, _, _, _ := defaultMultiReplicaSetReconciler(ctx, nil, "", "", mrs, architectures.NonStatic)

	result, err := reconciler.Reconcile(ctx, requestFromObject(mrs))
	assert.Nil(t, err)
	assert.True(t, result.RequeueAfter > 0)
}

func TestMultiClusterConfigMapAndSecretWatched(t *testing.T) {
	ctx := context.Background()
	mrs := mdbmulti.DefaultMultiReplicaSetBuilder().SetClusterSpecList(clusters).Build()

	reconciler, client, _, _ := defaultMultiReplicaSetReconciler(ctx, nil, "", "", mrs, architectures.NonStatic)
	checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, client, false)

	expected := map[watch.Object][]types.NamespacedName{
		{ResourceType: watch.ConfigMap, Resource: kube.ObjectKey(mock.TestNamespace, mock.TestProjectConfigMapName)}: {kube.ObjectKey(mock.TestNamespace, mrs.Name)},
		{ResourceType: watch.Secret, Resource: kube.ObjectKey(mock.TestNamespace, mrs.Spec.Credentials)}:             {kube.ObjectKey(mock.TestNamespace, mrs.Name)},
		{ResourceType: watch.Secret, Resource: kube.ObjectKey(mock.TestNamespace, "abcd1234-group-secret")}:          {kube.ObjectKey(mock.TestNamespace, mrs.Name)},
	}
	for clusterNum := range 3 {
		key := watch.Object{
			ResourceType: watch.ConfigMap,
			Resource:     kube.ObjectKey(mock.TestNamespace, fmt.Sprintf("%s-%d-agent-settings", mrs.Name, clusterNum)),
		}
		expected[key] = []types.NamespacedName{kube.ObjectKey(mock.TestNamespace, mrs.Name)}
	}

	assert.Equal(t, expected, reconciler.resourceWatcher.GetWatchedResources())
}

func TestSyncAgentAPIKeySecret(t *testing.T) {
	ctx := context.Background()
	central, _ := mock.NewDefaultFakeClient()
	member, _ := mock.NewDefaultFakeClient()
	target := corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "agent-key-sync-test", Namespace: mock.TestNamespace},
	}
	centralSecret := target.DeepCopy()
	centralSecret.Data = map[string][]byte{util.OmAgentApiKey: []byte("central-key")}
	require.NoError(t, central.CreateSecret(ctx, *centralSecret))

	memberSecret := target.DeepCopy()
	memberSecret.Data = map[string][]byte{util.OmAgentApiKey: []byte("central-key")}
	require.NoError(t, member.CreateSecret(ctx, *memberSecret))

	require.NoError(t, syncAgentAPIKeySecret(ctx, central, member, target))

	memberSecret.Data = map[string][]byte{util.OmAgentApiKey: []byte("member-key")}
	require.NoError(t, member.UpdateSecret(ctx, *memberSecret))

	require.NoError(t, syncAgentAPIKeySecret(ctx, central, member, target))
	stored, err := member.GetSecret(ctx, kube.ObjectKey(mock.TestNamespace, target.Name))
	require.NoError(t, err)
	assert.Equal(t, []byte("central-key"), stored.Data[util.OmAgentApiKey])

	missingMember, _ := mock.NewDefaultFakeClient()
	require.NoError(t, syncAgentAPIKeySecret(ctx, central, missingMember, target))
	created, err := missingMember.GetSecret(ctx, kube.ObjectKey(mock.TestNamespace, target.Name))
	require.NoError(t, err)
	assert.Equal(t, []byte("central-key"), created.Data[util.OmAgentApiKey])
}

// TestMultiClusterManagedCertificateCARefsWatched checks that the CA inputs of the operator-managed
// certificates are registered with the multi-cluster resource as their dependent, for both ConfigMap
// and Secret sources, so that editing one re-triggers reconciliation.
func TestMultiClusterManagedCertificateCARefsWatched(t *testing.T) {
	ctx := context.Background()
	mrs := mdbmulti.DefaultMultiReplicaSetBuilder().
		SetClusterSpecList(clusters).
		SetSecurity(&mdb.Security{ManagedCertificate: &mdb.ManagedCertificate{
			Server: &mdb.CertificateConfig{
				AdditionalTrustedCAs: []mdb.CARef{
					{Name: "extra-ca", Kind: "ConfigMap", Key: "ca.crt"},
					{Name: "extra-ca-secret", Kind: "Secret", Key: "ca.crt"},
				},
			},
		}}).
		Build()

	reconciler, kubeClient, _, _ := defaultMultiReplicaSetReconciler(ctx, nil, "", "", mrs, architectures.NonStatic)

	// the first reconcile creates the Certificates, then cert-manager issues them
	_, err := reconciler.Reconcile(ctx, requestFromObject(mrs))
	require.NoError(t, err)
	issueManagedCertificates(ctx, t, kubeClient, mrs.Namespace)
	_, err = reconciler.Reconcile(ctx, requestFromObject(mrs))
	require.NoError(t, err)

	dependent := kube.ObjectKey(mrs.Namespace, mrs.Name)
	watched := reconciler.resourceWatcher.GetWatchedResources()
	assert.Contains(t, watched[watch.Object{ResourceType: watch.ConfigMap, Resource: kube.ObjectKey(mrs.Namespace, "extra-ca")}], dependent)
	assert.Contains(t, watched[watch.Object{ResourceType: watch.Secret, Resource: kube.ObjectKey(mrs.Namespace, "extra-ca-secret")}], dependent)
	// a Secret source is not watched as a ConfigMap, and the other way around
	assert.NotContains(t, watched, watch.Object{ResourceType: watch.Secret, Resource: kube.ObjectKey(mrs.Namespace, "extra-ca")})
	assert.NotContains(t, watched, watch.Object{ResourceType: watch.ConfigMap, Resource: kube.ObjectKey(mrs.Namespace, "extra-ca-secret")})
}

func TestServiceCreation_WithExternalName(t *testing.T) {
	ctx := context.Background()
	mrs := mdbmulti.DefaultMultiReplicaSetBuilder().
		SetClusterSpecList(clusters).
		SetExternalAccess(
			mdb.ExternalAccessConfiguration{
				ExternalDomain: new("cluster-%d.testing"),
			}, new("cluster-%d.testing")).
		Build()
	reconciler, client, memberClusterMap, _ := defaultMultiReplicaSetReconciler(ctx, nil, "", "", mrs, architectures.NonStatic)
	checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, client, false)

	clusterSpecList, err := clusterSpecItemsFromAnnotation(mrs)
	if err != nil {
		assert.NoError(t, err)
	}
	clusterSpecs := clusterSpecList
	for _, item := range clusterSpecs {
		c := memberClusterMap[item.ClusterName]
		for podNum := 0; podNum < item.Members; podNum++ {
			externalService := getExternalService(mrs, item.ClusterName, podNum)

			err = c.Get(ctx, kube.ObjectKey(externalService.Namespace, externalService.Name), &corev1.Service{})
			assert.NoError(t, err)

			// ensure that all other clusters do not have this service
			for _, otherItem := range clusterSpecs {
				if item.ClusterName == otherItem.ClusterName {
					continue
				}
				otherCluster := memberClusterMap[otherItem.ClusterName]
				err = otherCluster.Get(ctx, kube.ObjectKey(externalService.Namespace, externalService.Name), &corev1.Service{})
				assert.Error(t, err)
			}
		}
	}
}

func TestServiceCreation_WithPlaceholders(t *testing.T) {
	ctx := context.Background()
	annotationsWithPlaceholders := map[string]string{
		create.PlaceholderPodIndex:            "{podIndex}",
		create.PlaceholderNamespace:           "{namespace}",
		create.PlaceholderResourceName:        "{resourceName}",
		create.PlaceholderPodName:             "{podName}",
		create.PlaceholderStatefulSetName:     "{statefulSetName}",
		create.PlaceholderExternalServiceName: "{externalServiceName}",
		create.PlaceholderMongodProcessDomain: "{mongodProcessDomain}",
		create.PlaceholderMongodProcessFQDN:   "{mongodProcessFQDN}",
		create.PlaceholderClusterName:         "{clusterName}",
		create.PlaceholderClusterIndex:        "{clusterIndex}",
	}
	mrs := mdbmulti.DefaultMultiReplicaSetBuilder().
		SetClusterSpecList(clusters).
		SetExternalAccess(
			mdb.ExternalAccessConfiguration{
				ExternalService: mdb.ExternalServiceConfiguration{
					Annotations: annotationsWithPlaceholders,
				},
			}, nil).
		Build()
	mrs.Spec.DuplicateServiceObjects = new(false)
	reconciler, client, memberClusterMap, _ := defaultMultiReplicaSetReconciler(ctx, nil, "", "", mrs, architectures.NonStatic)
	checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, client, false)

	clusterSpecList, err := clusterSpecItemsFromAnnotation(mrs)
	if err != nil {
		assert.NoError(t, err)
	}
	clusterSpecs := clusterSpecList
	for _, item := range clusterSpecs {
		c := memberClusterMap[item.ClusterName]
		for podNum := 0; podNum < item.Members; podNum++ {
			externalServiceName := fmt.Sprintf("%s-%d-%d-svc-external", mrs.Name, mrs.ClusterNum(item.ClusterName), podNum)

			svc := corev1.Service{}
			err = c.Get(ctx, kube.ObjectKey(mrs.Namespace, externalServiceName), &svc)
			assert.NoError(t, err)

			statefulSetName := fmt.Sprintf("%s-%d", mrs.Name, mrs.ClusterNum(item.ClusterName))
			podName := fmt.Sprintf("%s-%d", statefulSetName, podNum)
			mongodProcessDomain := fmt.Sprintf("%s.svc.cluster.local", mrs.Namespace)
			expectedAnnotations := map[string]string{
				create.PlaceholderPodIndex:            fmt.Sprintf("%d", podNum),
				create.PlaceholderNamespace:           mrs.Namespace,
				create.PlaceholderResourceName:        mrs.Name,
				create.PlaceholderStatefulSetName:     statefulSetName,
				create.PlaceholderPodName:             podName,
				create.PlaceholderExternalServiceName: fmt.Sprintf("%s-svc-external", podName),
				create.PlaceholderMongodProcessDomain: mongodProcessDomain,
				create.PlaceholderMongodProcessFQDN:   fmt.Sprintf("%s-svc.%s", podName, mongodProcessDomain),
				create.PlaceholderClusterName:         item.ClusterName,
				create.PlaceholderClusterIndex:        fmt.Sprintf("%d", mrs.ClusterNum(item.ClusterName)),
			}
			assert.Equal(t, expectedAnnotations, svc.Annotations)
		}
	}
}

func TestServiceCreation_WithoutDuplicates(t *testing.T) {
	ctx := context.Background()
	mrs := mdbmulti.DefaultMultiReplicaSetBuilder().
		SetClusterSpecList(clusters).
		Build()
	reconciler, client, memberClusterMap, _ := defaultMultiReplicaSetReconciler(ctx, nil, "", "", mrs, architectures.NonStatic)
	checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, client, false)

	clusterSpecList, err := clusterSpecItemsFromAnnotation(mrs)
	if err != nil {
		assert.NoError(t, err)
	}
	clusterSpecs := clusterSpecList
	for _, item := range clusterSpecs {
		c := memberClusterMap[item.ClusterName]
		for podNum := 0; podNum < item.Members; podNum++ {
			svc := getService(mrs, item.ClusterName, podNum)

			testSvc := corev1.Service{}
			err := c.Get(ctx, kube.ObjectKey(svc.Namespace, svc.Name), &testSvc)
			assert.NoError(t, err)

			// ensure that all other clusters do not have this service
			for _, otherItem := range clusterSpecs {
				if item.ClusterName == otherItem.ClusterName {
					continue
				}
				otherCluster := memberClusterMap[otherItem.ClusterName]
				err = otherCluster.Get(ctx, kube.ObjectKey(svc.Namespace, svc.Name), &corev1.Service{})
				assert.Error(t, err)
			}
		}
	}
}

func TestServiceCreation_WithDuplicates(t *testing.T) {
	ctx := context.Background()
	mrs := mdbmulti.DefaultMultiReplicaSetBuilder().
		SetClusterSpecList(clusters).
		Build()
	mrs.Spec.DuplicateServiceObjects = new(true)

	reconciler, client, memberClusterMap, _ := defaultMultiReplicaSetReconciler(ctx, nil, "", "", mrs, architectures.NonStatic)
	checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, client, false)

	clusterSpecs, err := clusterSpecItemsFromAnnotation(mrs)
	if err != nil {
		assert.NoError(t, err)
	}
	for _, item := range clusterSpecs {
		for podNum := 0; podNum < item.Members; podNum++ {
			svc := getService(mrs, item.ClusterName, podNum)

			// ensure that all clusters have all services
			for _, otherItem := range clusterSpecs {
				otherCluster := memberClusterMap[otherItem.ClusterName]
				err := otherCluster.Get(ctx, kube.ObjectKey(svc.Namespace, svc.Name), &corev1.Service{})
				assert.NoError(t, err)
			}
		}
	}
}

func TestHeadlessServiceCreation(t *testing.T) {
	ctx := context.Background()
	mrs := mdbmulti.DefaultMultiReplicaSetBuilder().
		SetClusterSpecList(clusters).
		Build()

	reconciler, client, memberClusterMap, _ := defaultMultiReplicaSetReconciler(ctx, nil, "", "", mrs, architectures.NonStatic)
	checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, client, false)

	clusterSpecs, err := clusterSpecItemsFromAnnotation(mrs)
	if err != nil {
		assert.NoError(t, err)
	}

	for _, item := range clusterSpecs {
		c := memberClusterMap[item.ClusterName]
		svcName := mrs.MultiHeadlessServiceName(mrs.ClusterNum(item.ClusterName))

		svc := &corev1.Service{}
		err := c.Get(ctx, kube.ObjectKey(mrs.Namespace, svcName), svc)
		assert.NoError(t, err)

		expectedMap := map[string]string{
			"app":                  mrs.MultiHeadlessServiceName(mrs.ClusterNum(item.ClusterName)),
			util.OperatorLabelName: util.OperatorLabelValue,
		}
		assert.Equal(t, expectedMap, svc.Spec.Selector)
	}
}

func TestResourceDeletion(t *testing.T) {
	testCases := []struct {
		name   string
		create func() *mdbmulti.MongoDBMultiCluster
	}{
		{
			name: "WithoutExternalDomain",
			create: func() *mdbmulti.MongoDBMultiCluster {
				return mdbmulti.DefaultMultiReplicaSetBuilder().SetClusterSpecList(clusters).Build()
			},
		},
		{
			name: "WithExternalDomain",
			create: func() *mdbmulti.MongoDBMultiCluster {
				return mdbmulti.DefaultMultiReplicaSetBuilder().
					SetClusterSpecList(clusters).
					SetExternalAccess(
						mdb.ExternalAccessConfiguration{ExternalDomain: new("cluster-%d.testing")},
						new("cluster-%d.testing"),
					).
					Build()
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			mrs := tc.create()
			reconciler, client, memberClients, omConnectionFactory := defaultMultiReplicaSetReconciler(ctx, nil, "", "", mrs, architectures.NonStatic)
			checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, client, false)

			t.Run("Resources are created", func(t *testing.T) {
				clusterSpecs, err := clusterSpecItemsFromAnnotation(mrs)
				if err != nil {
					assert.NoError(t, err)
				}
				for _, item := range clusterSpecs {
					c := memberClients[item.ClusterName]
					t.Run("Stateful Set in each member cluster has been created", func(t *testing.T) {
						ctx := context.Background()
						sts := appsv1.StatefulSet{}
						err := c.Get(ctx, kube.ObjectKey(mrs.Namespace, mrs.MultiStatefulsetName(mrs.ClusterNum(item.ClusterName))), &sts)
						assert.NoError(t, err)
					})

					t.Run("Services in each member cluster have been created", func(t *testing.T) {
						ctx := context.Background()
						svcList := corev1.ServiceList{}
						err := c.List(ctx, &svcList)
						assert.NoError(t, err)
						assert.Len(t, svcList.Items, item.Members+2)
					})

					t.Run("Configmaps in each member cluster have been created", func(t *testing.T) {
						ctx := context.Background()
						configMapList := corev1.ConfigMapList{}
						err := c.List(ctx, &configMapList)
						assert.NoError(t, err)
						assert.Len(t, configMapList.Items, 2)
					})
					t.Run("Secrets in each member cluster have been created", func(t *testing.T) {
						ctx := context.Background()
						secretList := corev1.SecretList{}
						err := c.List(ctx, &secretList)
						assert.NoError(t, err)
						assert.Len(t, secretList.Items, 1)
					})
				}
			})

			err := reconciler.deleteManagedResources(ctx, *mrs, zap.S())
			assert.NoError(t, err)

			clusterSpecs, err := clusterSpecItemsFromAnnotation(mrs)
			if err != nil {
				assert.NoError(t, err)
			}
			for _, item := range clusterSpecs {
				c := memberClients[item.ClusterName]
				t.Run("Stateful Set in each member cluster has been removed", func(t *testing.T) {
					ctx := context.Background()
					sts := appsv1.StatefulSet{}
					err := c.Get(ctx, kube.ObjectKey(mrs.Namespace, mrs.MultiStatefulsetName(mrs.ClusterNum(item.ClusterName))), &sts)
					assert.Error(t, err)
				})

				t.Run("Services in each member cluster have been removed", func(t *testing.T) {
					ctx := context.Background()
					svcList := corev1.ServiceList{}
					err := c.List(ctx, &svcList)
					assert.NoError(t, err)
					assert.Empty(t, svcList.Items)
				})

				t.Run("Configmaps in each member cluster have been removed", func(t *testing.T) {
					ctx := context.Background()
					configMapList := corev1.ConfigMapList{}
					err := c.List(ctx, &configMapList)
					assert.NoError(t, err)
					assert.Len(t, configMapList.Items, 0)
				})

				t.Run("Secrets in each member cluster have been removed", func(t *testing.T) {
					ctx := context.Background()
					secretList := corev1.SecretList{}
					err := c.List(ctx, &secretList)
					assert.NoError(t, err)
					assert.Len(t, secretList.Items, 0)
				})
			}

			t.Run("Ops Manager state has been cleaned", func(t *testing.T) {
				processes := omConnectionFactory.GetConnection().(*om.MockedOmConnection).GetProcesses()
				assert.Len(t, processes, 0)

				hosts, err := omConnectionFactory.GetConnection().(*om.MockedOmConnection).GetHosts(ctx)
				assert.NoError(t, err)
				assert.NotNil(t, hosts)
				assert.Len(t, hosts.Results, 0)

				ac, err := omConnectionFactory.GetConnection().ReadAutomationConfig(ctx)
				assert.NoError(t, err)

				assert.Empty(t, ac.Auth.AutoAuthMechanisms)
				assert.Empty(t, ac.Auth.DeploymentAuthMechanisms)
				assert.False(t, ac.Auth.IsEnabled())
			})
		})
	}
}

func TestOnDelete_AppDBRole_SkipsOMCleanup(t *testing.T) {
	ctx := context.Background()
	testCases := []struct {
		name          string
		role          string
		expectCleanup bool
	}{
		{
			name: "AppDB role keeps Ops Manager state",
			role: mdb.RoleAppDB,
		},
		{
			name:          "non-AppDB role cleans Ops Manager state",
			role:          "",
			expectCleanup: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			mrs, reconciler, memberClients, omConnectionFactory := newMultiClusterGateFixture(tc.role)
			checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, reconciler.client, false)

			mockedConn := omConnectionFactory.GetConnection().(*om.MockedOmConnection)
			beforeProcesses := mockedConn.GetProcesses()
			require.NotEmpty(t, beforeProcesses)

			beforeHosts, err := mockedConn.GetHosts(ctx)
			require.NoError(t, err)
			require.NotNil(t, beforeHosts)
			require.NotEmpty(t, beforeHosts.Results)

			beforeAC, err := mockedConn.ReadAutomationConfig(ctx)
			require.NoError(t, err)
			require.NotNil(t, beforeAC.Auth)

			beforeAuthEnabled := beforeAC.Auth.IsEnabled()
			beforeAutoAuthMechanisms := append([]string(nil), beforeAC.Auth.AutoAuthMechanisms...)
			beforeDeploymentAuthMechanisms := append([]string(nil), beforeAC.Auth.DeploymentAuthMechanisms...)

			err = reconciler.deleteManagedResources(ctx, *mrs, zap.S())
			require.NoError(t, err)

			clusterSpecs, err := clusterSpecItemsFromAnnotation(mrs)
			require.NoError(t, err)
			for _, item := range clusterSpecs {
				memberClient := memberClients[item.ClusterName]

				statefulSet := appsv1.StatefulSet{}
				err := memberClient.Get(ctx, kube.ObjectKey(mrs.Namespace, mrs.MultiStatefulsetName(mrs.ClusterNum(item.ClusterName))), &statefulSet)
				if tc.expectCleanup {
					assert.Error(t, err)
				} else {
					require.NoError(t, err)
				}

				serviceList := corev1.ServiceList{}
				require.NoError(t, memberClient.List(ctx, &serviceList))
				configMapList := corev1.ConfigMapList{}
				require.NoError(t, memberClient.List(ctx, &configMapList))
				secretList := corev1.SecretList{}
				require.NoError(t, memberClient.List(ctx, &secretList))
				if tc.expectCleanup {
					assert.Empty(t, serviceList.Items)
					assert.Empty(t, configMapList.Items)
					assert.Empty(t, secretList.Items)
				} else {
					assert.Len(t, serviceList.Items, item.Members+2)
					assert.Len(t, configMapList.Items, 2)
					assert.Len(t, secretList.Items, 1)
				}
			}

			afterProcesses := mockedConn.GetProcesses()
			afterHosts, err := mockedConn.GetHosts(ctx)
			require.NoError(t, err)
			require.NotNil(t, afterHosts)
			afterAC, err := mockedConn.ReadAutomationConfig(ctx)
			require.NoError(t, err)
			require.NotNil(t, afterAC.Auth)

			if tc.expectCleanup {
				assert.Empty(t, afterProcesses)
				assert.Empty(t, afterHosts.Results)
				assert.Empty(t, afterAC.Auth.AutoAuthMechanisms)
				assert.Empty(t, afterAC.Auth.DeploymentAuthMechanisms)
				assert.False(t, afterAC.Auth.IsEnabled())
			} else {
				assert.Len(t, afterProcesses, len(beforeProcesses))
				assert.Len(t, afterHosts.Results, len(beforeHosts.Results))
				assert.Equal(t, beforeAuthEnabled, afterAC.Auth.IsEnabled())
				assert.Equal(t, beforeAutoAuthMechanisms, afterAC.Auth.AutoAuthMechanisms)
				assert.Equal(t, beforeDeploymentAuthMechanisms, afterAC.Auth.DeploymentAuthMechanisms)
			}
		})
	}
}

func TestGroupSecret_IsCopied_ToEveryMemberCluster(t *testing.T) {
	ctx := context.Background()
	mrs := mdbmulti.DefaultMultiReplicaSetBuilder().SetClusterSpecList(clusters).Build()
	reconciler, client, memberClusterMap, _ := defaultMultiReplicaSetReconciler(ctx, nil, "", "", mrs, architectures.NonStatic)
	checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, client, false)

	for _, clusterName := range clusters {
		t.Run(fmt.Sprintf("Secret exists in cluster %s", clusterName), func(t *testing.T) {
			ctx := context.Background()
			c, ok := memberClusterMap[clusterName]
			assert.True(t, ok)

			s := corev1.Secret{}
			err := c.Get(ctx, kube.ObjectKey(mrs.Namespace, fmt.Sprintf("%s-group-secret", om.TestGroupID)), &s)
			assert.NoError(t, err)
			assert.Equal(t, mrs.GetOwnerLabels(), s.Labels)
		})
	}
}

// The credential hash is computed per member cluster before the options are built, so rotating the
// key must reach the applied pod templates through the WithAgentCredentialHash option.
func TestMultiReplicaSetAgentCredentialHashTracksKeySecret(t *testing.T) {
	ctx := context.Background()
	mrs := mdbmulti.DefaultMultiReplicaSetBuilder().SetClusterSpecList(clusters).Build()
	reconciler, kubeClient, memberClusterMap, _ := defaultMultiReplicaSetReconciler(ctx, nil, "", "", mrs, architectures.NonStatic)

	appliedHashes := func() map[string][]string {
		hashes := map[string][]string{}
		for clusterName, memberClient := range memberClusterMap {
			sets := &appsv1.StatefulSetList{}
			require.NoError(t, memberClient.List(ctx, sets))
			require.NotEmpty(t, sets.Items)
			for _, set := range sets.Items {
				hash := set.Spec.Template.Annotations[util.AgentSettingsHash]
				require.NotEmpty(t, hash)
				hashes[clusterName] = append(hashes[clusterName], hash)
			}
		}
		return hashes
	}

	checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, kubeClient, false)
	before := appliedHashes()

	// The operator syncs the central key Secret into every member cluster, so rotating it there
	// reaches the credential each member cluster's hash covers.
	keySecret := &corev1.Secret{}
	require.NoError(t, kubeClient.Get(ctx, kube.ObjectKey(mrs.Namespace, mdb.AgentAPIKeySecretName(om.TestGroupID)), keySecret))
	keySecret.Data[util.OmAgentApiKey] = []byte("rotated-key")
	require.NoError(t, kubeClient.UpdateSecret(ctx, *keySecret))

	checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, kubeClient, false)
	after := appliedHashes()

	for _, clusterName := range clusters {
		assert.NotEqual(t, before[clusterName], after[clusterName], clusterName)
	}
}

// Removing a member cluster only deletes its StatefulSet, so it must not wait for a key Secret that
// the agent would have read there, such as a customer Secret that is already gone.
func TestMultiReplicaSetRemovedClusterIsDeletedWithoutItsKeySecret(t *testing.T) {
	ctx := context.Background()
	customerKeyVolume := corev1.Volume{
		Name: operatorConstruct.AgentAPIKeyVolumeName,
		VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
			SecretName: "customer-credential",
			Items:      []corev1.KeyToPath{{Key: "custom-key", Path: util.OmAgentApiKey}},
		}},
	}
	mrs := mdbmulti.DefaultMultiReplicaSetBuilder().SetClusterSpecList(clusters).Build()
	for i := range mrs.Spec.ClusterSpecList {
		mrs.Spec.ClusterSpecList[i].Members = 1
	}
	removed := len(clusters) - 1
	mrs.Spec.ClusterSpecList[removed].StatefulSetConfiguration = &v1.StatefulSetConfiguration{SpecWrapper: v1.StatefulSetSpecWrapper{
		Spec: appsv1.StatefulSetSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Volumes: []corev1.Volume{customerKeyVolume}}}},
	}}
	reconciler, kubeClient, memberClusterMap, _ := defaultMultiReplicaSetReconciler(ctx, nil, "", "", mrs, architectures.NonStatic)
	removedClient := memberClusterMap[clusters[removed]]
	customerSecret := corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "customer-credential", Namespace: mrs.Namespace}, Data: map[string][]byte{"custom-key": []byte("customer-key")}}
	require.NoError(t, removedClient.Create(ctx, &customerSecret))
	checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, kubeClient, false)

	mrs.Spec.ClusterSpecList[removed].Members = 0
	checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, kubeClient, false)
	mrs.Spec.ClusterSpecList = mrs.Spec.ClusterSpecList[:removed]
	require.NoError(t, removedClient.Delete(ctx, &customerSecret))
	checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, kubeClient, false)

	sets := &appsv1.StatefulSetList{}
	require.NoError(t, removedClient.List(ctx, sets))
	assert.Empty(t, sets.Items)
}

func TestAuthentication_IsEnabledInOM_WhenConfiguredInCR(t *testing.T) {
	ctx := context.Background()
	mrs := mdbmulti.DefaultMultiReplicaSetBuilder().SetSecurity(&mdb.Security{
		Authentication: &mdb.Authentication{Enabled: true, Modes: []mdb.AuthMode{"SCRAM"}},
	}).SetClusterSpecList(clusters).Build()

	reconciler, client, _, omConnectionFactory := defaultMultiReplicaSetReconciler(ctx, nil, "", "", mrs, architectures.NonStatic)

	t.Run("Reconciliation is successful when configuring scram", func(t *testing.T) {
		checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, client, false)
	})

	t.Run("Automation Config has been updated correctly", func(t *testing.T) {
		ac, err := omConnectionFactory.GetConnection().ReadAutomationConfig(ctx)
		assert.NoError(t, err)

		assert.Contains(t, ac.Auth.AutoAuthMechanism, "SCRAM-SHA-256")
		assert.Contains(t, ac.Auth.DeploymentAuthMechanisms, "SCRAM-SHA-256")
		assert.True(t, ac.Auth.IsEnabled())
		assert.NotEmpty(t, ac.Auth.AutoPwd)
		assert.NotEmpty(t, ac.Auth.Key)
		assert.NotEmpty(t, ac.Auth.KeyFile)
		assert.NotEmpty(t, ac.Auth.KeyFileWindows)
		assert.NotEmpty(t, ac.Auth.AutoUser)
	})
}

func TestTls_IsEnabledInOM_WhenConfiguredInCR(t *testing.T) {
	ctx := context.Background()
	mrs := mdbmulti.DefaultMultiReplicaSetBuilder().SetClusterSpecList(clusters).SetSecurity(&mdb.Security{
		TLSConfig:                 &mdb.TLSConfig{Enabled: true, CA: "some-ca"},
		CertificatesSecretsPrefix: "some-prefix",
	}).Build()

	reconciler, client, _, omConnectionFactory := defaultMultiReplicaSetReconciler(ctx, nil, "", "", mrs, architectures.NonStatic)
	createMultiClusterReplicaSetTLSData(t, ctx, client, mrs, "some-ca")

	t.Run("Reconciliation is successful when configuring tls", func(t *testing.T) {
		checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, client, false)
	})

	t.Run("Automation Config has been updated correctly", func(t *testing.T) {
		processes := omConnectionFactory.GetConnection().(*om.MockedOmConnection).GetProcesses()
		for _, p := range processes {
			assert.True(t, p.IsTLSEnabled())
			assert.Equal(t, "requireTLS", p.TLSConfig()["mode"])
		}
	})
}

func TestSpecIsSavedAsAnnotation_WhenReconciliationIsSuccessful(t *testing.T) {
	ctx := context.Background()
	mrs := mdbmulti.DefaultMultiReplicaSetBuilder().SetClusterSpecList(clusters).Build()
	reconciler, client, _, _ := defaultMultiReplicaSetReconciler(ctx, nil, "", "", mrs, architectures.NonStatic)
	checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, client, false)

	// fetch the resource after reconciliation
	err := client.Get(ctx, kube.ObjectKey(mrs.Namespace, mrs.Name), mrs)
	assert.NoError(t, err)

	expected := mrs.Spec
	actual, err := mrs.ReadLastAchievedSpec()
	assert.NoError(t, err)
	assert.NotNil(t, actual)

	areEqual, err := specsAreEqual(expected, *actual)

	assert.NoError(t, err)
	assert.True(t, areEqual)

	state := readMultiReplicaSetDeploymentState(ctx, t, client, mrs)
	require.NotNil(t, state.LastAchievedSpec)
	areEqual, err = specsAreEqual(expected, *state.LastAchievedSpec)
	assert.NoError(t, err)
	assert.True(t, areEqual)
}

func TestMultiReplicaSetRace(t *testing.T) {
	ctx := context.Background()
	rs1, cfgMap1, projectName1 := buildMultiReplicaSetWithCustomProject("my-rs1")
	rs2, cfgMap2, projectName2 := buildMultiReplicaSetWithCustomProject("my-rs2")
	rs3, cfgMap3, projectName3 := buildMultiReplicaSetWithCustomProject("my-rs3")

	resourceToProjectMapping := map[string]string{
		"my-rs1": projectName1,
		"my-rs2": projectName2,
		"my-rs3": projectName3,
	}

	fakeClient := mock.NewEmptyFakeClientBuilder().
		WithObjects(rs1, rs2, rs3).
		WithObjects(cfgMap1, cfgMap2, cfgMap3).
		WithObjects(mock.GetCredentialsSecret(om.TestUser, om.TestApiKey)).
		Build()

	omConnectionFactory := om.NewDefaultCachedOMConnectionFactory().WithResourceToProjectMapping(resourceToProjectMapping)
	memberClusterMap := getFakeMultiClusterMapWithConfiguredInterceptor(clusters, omConnectionFactory, true, true)
	reconciler := newMultiClusterReplicaSetReconciler(ctx, fakeClient, nil, "fake-initDatabaseNonStaticImageVersion", "fake-databaseNonStaticImageVersion", false, false, false, "", architectures.NonStatic, architectures.ImageTypeUBI9, omConnectionFactory.GetConnectionFunc, memberClusterMap, nil, certs.CertManagerReadiness{})

	testConcurrentReconciles(ctx, t, fakeClient, reconciler, rs1, rs2, rs3)
}

func buildMultiReplicaSetWithCustomProject(mcReplicaSetName string) (*mdbmulti.MongoDBMultiCluster, *corev1.ConfigMap, string) {
	configMapName := mock.TestProjectConfigMapName + "-" + mcReplicaSetName
	projectName := om.TestGroupName + "-" + mcReplicaSetName

	return mdbmulti.DefaultMultiReplicaSetBuilder().
		SetName(mcReplicaSetName).
		SetOpsManagerConfigMapName(configMapName).
		SetClusterSpecList(clusters).
		Build(), mock.GetProjectConfigMap(configMapName, projectName, ""), projectName
}

func TestScaling(t *testing.T) {
	ctx := context.Background()

	t.Run("Can scale to max amount when creating the resource", func(t *testing.T) {
		mrs := mdbmulti.DefaultMultiReplicaSetBuilder().SetClusterSpecList(clusters).Build()
		reconciler, client, memberClusters, _ := defaultMultiReplicaSetReconciler(ctx, nil, "", "", mrs, architectures.NonStatic)
		checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, client, false)

		statefulSets := readStatefulSets(ctx, mrs, memberClusters)
		assert.Len(t, statefulSets, 3)

		clusterSpecs, err := clusterSpecItemsFromAnnotation(mrs)
		if err != nil {
			assert.NoError(t, err)
		}
		for _, item := range clusterSpecs {
			sts := statefulSets[item.ClusterName]
			assert.Equal(t, item.Members, int(*sts.Spec.Replicas))
		}
	})

	t.Run("Scale one at a time when scaling up", func(t *testing.T) {
		stsWrapper := &v1.StatefulSetConfiguration{
			SpecWrapper: v1.StatefulSetSpecWrapper{
				Spec: appsv1.StatefulSetSpec{
					Selector: &metav1.LabelSelector{
						MatchLabels: map[string]string{"a": "b"},
					},
				},
			},
		}
		mrs := mdbmulti.DefaultMultiReplicaSetBuilder().SetClusterSpecList(clusters).Build()
		mrs.Spec.ClusterSpecList[0].Members = 1
		mrs.Spec.ClusterSpecList[0].StatefulSetConfiguration = stsWrapper
		mrs.Spec.ClusterSpecList[1].Members = 1
		mrs.Spec.ClusterSpecList[2].Members = 1
		reconciler, client, memberClusters, omConnectionFactory := defaultMultiReplicaSetReconciler(ctx, nil, "", "", mrs, architectures.NonStatic)

		checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, client, false)
		statefulSets := readStatefulSets(ctx, mrs, memberClusters)
		clusterSpecs, err := clusterSpecItemsFromAnnotation(mrs)
		if err != nil {
			assert.NoError(t, err)
		}
		for _, item := range clusterSpecs {
			sts := statefulSets[item.ClusterName]
			assert.Equal(t, 1, int(*sts.Spec.Replicas))
		}

		// make sure we return internal object modifications
		assert.Equal(t, clusterSpecs[0].StatefulSetConfiguration, stsWrapper)

		// scale up in two different clusters at once.
		mrs.Spec.ClusterSpecList[0].Members = 3
		mrs.Spec.ClusterSpecList[2].Members = 3

		checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, client, true)
		assertStatefulSetReplicas(ctx, t, mrs, memberClusters, 2, 1, 1)
		assert.Len(t, omConnectionFactory.GetConnection().(*om.MockedOmConnection).GetProcesses(), 4)

		checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, client, true)
		assertStatefulSetReplicas(ctx, t, mrs, memberClusters, 3, 1, 1)
		assert.Len(t, omConnectionFactory.GetConnection().(*om.MockedOmConnection).GetProcesses(), 5)

		checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, client, true)
		assertStatefulSetReplicas(ctx, t, mrs, memberClusters, 3, 1, 2)
		assert.Len(t, omConnectionFactory.GetConnection().(*om.MockedOmConnection).GetProcesses(), 6)

		checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, client, false)
		assertStatefulSetReplicas(ctx, t, mrs, memberClusters, 3, 1, 3)
		assert.Len(t, omConnectionFactory.GetConnection().(*om.MockedOmConnection).GetProcesses(), 7)

		clusterSpecs, _ = clusterSpecItemsFromAnnotation(mrs)
		// make sure we return internal object modifications
		assert.Equal(t, clusterSpecs[0].StatefulSetConfiguration, stsWrapper)
	})

	t.Run("Scale one at a time when scaling down", func(t *testing.T) {
		mrs := mdbmulti.DefaultMultiReplicaSetBuilder().SetClusterSpecList(clusters).Build()
		mrs.Spec.ClusterSpecList[0].Members = 3
		mrs.Spec.ClusterSpecList[1].Members = 2
		mrs.Spec.ClusterSpecList[2].Members = 3
		reconciler, client, memberClusters, omConnectionFactory := defaultMultiReplicaSetReconciler(ctx, nil, "", "", mrs, architectures.NonStatic)

		checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, client, false)
		statefulSets := readStatefulSets(ctx, mrs, memberClusters)
		clusterSpecList, err := clusterSpecItemsFromAnnotation(mrs)
		if err != nil {
			assert.NoError(t, err)
		}

		for _, item := range clusterSpecList {
			sts := statefulSets[item.ClusterName]
			assert.Equal(t, item.Members, int(*sts.Spec.Replicas))
		}

		mockedOmConnection := omConnectionFactory.GetConnection().(*om.MockedOmConnection)
		assert.Len(t, mockedOmConnection.GetProcesses(), 8)

		// scale down in all clusters.
		mrs.Spec.ClusterSpecList[0].Members = 1
		mrs.Spec.ClusterSpecList[1].Members = 1
		mrs.Spec.ClusterSpecList[2].Members = 1

		checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, client, true)
		assertStatefulSetReplicas(ctx, t, mrs, memberClusters, 2, 2, 3)
		assert.Len(t, mockedOmConnection.GetProcesses(), 7)

		checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, client, true)
		assertStatefulSetReplicas(ctx, t, mrs, memberClusters, 1, 2, 3)
		assert.Len(t, mockedOmConnection.GetProcesses(), 6)

		checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, client, true)
		assertStatefulSetReplicas(ctx, t, mrs, memberClusters, 1, 1, 3)
		assert.Len(t, mockedOmConnection.GetProcesses(), 5)

		checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, client, true)
		assertStatefulSetReplicas(ctx, t, mrs, memberClusters, 1, 1, 2)
		assert.Len(t, mockedOmConnection.GetProcesses(), 4)

		checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, client, false)
		assertStatefulSetReplicas(ctx, t, mrs, memberClusters, 1, 1, 1)
		assert.Len(t, mockedOmConnection.GetProcesses(), 3)
	})

	t.Run("Added members don't have overlapping replica set member Ids", func(t *testing.T) {
		mrs := mdbmulti.DefaultMultiReplicaSetBuilder().SetClusterSpecList(clusters).Build()
		mrs.Spec.ClusterSpecList[0].Members = 1
		mrs.Spec.ClusterSpecList[1].Members = 1
		mrs.Spec.ClusterSpecList[2].Members = 1
		reconciler, client, _, omConnectionFactory := defaultMultiReplicaSetReconciler(ctx, nil, "", "", mrs, architectures.NonStatic)
		checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, client, false)

		assert.Len(t, omConnectionFactory.GetConnection().(*om.MockedOmConnection).GetProcesses(), 3)

		dep, err := omConnectionFactory.GetConnection().ReadDeployment(ctx)
		assert.NoError(t, err)

		replicaSets := dep.GetReplicaSets()

		assert.Len(t, replicaSets, 1)
		members := replicaSets[0].Members()
		assert.Len(t, members, 3)

		assertMemberNameAndId(t, members, fmt.Sprintf("%s-0-0", mrs.Name), 0)
		assertMemberNameAndId(t, members, fmt.Sprintf("%s-1-0", mrs.Name), 1)
		assertMemberNameAndId(t, members, fmt.Sprintf("%s-2-0", mrs.Name), 2)

		assert.Equal(t, members[0].Id(), 0)
		assert.Equal(t, members[1].Id(), 1)
		assert.Equal(t, members[2].Id(), 2)

		mrs.Spec.ClusterSpecList[0].Members = 2

		checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, client, false)

		dep, err = omConnectionFactory.GetConnection().ReadDeployment(ctx)
		assert.NoError(t, err)

		replicaSets = dep.GetReplicaSets()

		assert.Len(t, replicaSets, 1)
		members = replicaSets[0].Members()
		assert.Len(t, members, 4)

		assertMemberNameAndId(t, members, fmt.Sprintf("%s-0-0", mrs.Name), 0)
		assertMemberNameAndId(t, members, fmt.Sprintf("%s-0-1", mrs.Name), 3)
		assertMemberNameAndId(t, members, fmt.Sprintf("%s-1-0", mrs.Name), 1)
		assertMemberNameAndId(t, members, fmt.Sprintf("%s-2-0", mrs.Name), 2)
	})

	t.Run("Added members reuse member Ids when annotation is set", func(t *testing.T) {
		mrs := mdbmulti.DefaultMultiReplicaSetBuilder().
			SetClusterSpecList(clusters).
			Build()

		mrs.Spec.ClusterSpecList[0].Members = 1
		mrs.Spec.ClusterSpecList[1].Members = 1
		mrs.Spec.ClusterSpecList[2].Members = 1
		reconciler, client, _, omConnectionFactory := defaultMultiReplicaSetReconciler(ctx, nil, "", "", mrs, architectures.NonStatic)
		checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, client, false)

		assert.Len(t, omConnectionFactory.GetConnection().(*om.MockedOmConnection).GetProcesses(), 3)

		dep, err := omConnectionFactory.GetConnection().ReadDeployment(ctx)
		assert.NoError(t, err)

		replicaSets := dep.GetReplicaSets()

		assert.Len(t, replicaSets, 1)
		members := replicaSets[0].Members()
		assert.Len(t, members, 3)

		assertMemberNameAndId(t, members, fmt.Sprintf("%s-0-0", mrs.Name), 0)
		assertMemberNameAndId(t, members, fmt.Sprintf("%s-1-0", mrs.Name), 1)
		assertMemberNameAndId(t, members, fmt.Sprintf("%s-2-0", mrs.Name), 2)

		assert.Equal(t, members[0].Id(), 0)
		assert.Equal(t, members[1].Id(), 1)
		assert.Equal(t, members[2].Id(), 2)

		rsMemberIds := map[string]map[string]int{
			mrs.GetName(): {
				fmt.Sprintf("%s-0-0", mrs.Name): 0,
				fmt.Sprintf("%s-1-0", mrs.Name): 1,
				fmt.Sprintf("%s-2-0", mrs.Name): 2,
			},
		}

		rsMemberIdsBytes, _ := json.Marshal(rsMemberIds)

		// Assert that the member ids are saved in the annotation and in the state
		assert.Equal(t, mrs.GetAnnotations()[util.LastAchievedRsMemberIds], string(rsMemberIdsBytes))
		assert.Equal(t, rsMemberIds[mrs.GetName()], readMultiReplicaSetDeploymentState(ctx, t, client, mrs).LastAchievedRsMemberIds)

		// Scaling up this cluster means we get non-sequential member Ids
		mrs.Spec.ClusterSpecList[0].Members = 2

		checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, client, false)

		dep, err = omConnectionFactory.GetConnection().ReadDeployment(ctx)
		assert.NoError(t, err)

		replicaSets = dep.GetReplicaSets()

		assert.Len(t, replicaSets, 1)
		members = replicaSets[0].Members()
		assert.Len(t, members, 4)

		assertMemberNameAndId(t, members, fmt.Sprintf("%s-0-0", mrs.Name), 0)
		assertMemberNameAndId(t, members, fmt.Sprintf("%s-0-1", mrs.Name), 3)
		assertMemberNameAndId(t, members, fmt.Sprintf("%s-1-0", mrs.Name), 1)
		assertMemberNameAndId(t, members, fmt.Sprintf("%s-2-0", mrs.Name), 2)

		// Assert that the member ids are updated in the annotation
		rsMemberIds[mrs.GetName()][fmt.Sprintf("%s-0-1", mrs.Name)] = 3
		rsMemberIdsBytes, _ = json.Marshal(rsMemberIds)
		assert.Equal(t, mrs.GetAnnotations()[util.LastAchievedRsMemberIds], string(rsMemberIdsBytes))
		assert.Equal(t, rsMemberIds[mrs.GetName()], readMultiReplicaSetDeploymentState(ctx, t, client, mrs).LastAchievedRsMemberIds)

		// We simulate a changing the project by recreating the omConnection. The resource will keep the annotation.
		// This part would have failed before 1.2.0.
		reconciler, client, _, omConnectionFactory = defaultMultiReplicaSetReconciler(ctx, nil, "", "", mrs, architectures.NonStatic)
		checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, client, false)

		dep, err = omConnectionFactory.GetConnection().ReadDeployment(ctx)
		assert.NoError(t, err)

		replicaSets = dep.GetReplicaSets()
		members = replicaSets[0].Members()

		assertMemberNameAndId(t, members, fmt.Sprintf("%s-0-0", mrs.Name), 0)
		assertMemberNameAndId(t, members, fmt.Sprintf("%s-0-1", mrs.Name), 3)
		assertMemberNameAndId(t, members, fmt.Sprintf("%s-1-0", mrs.Name), 1)
		assertMemberNameAndId(t, members, fmt.Sprintf("%s-2-0", mrs.Name), 2)
	})

	t.Run("Cluster can be added", func(t *testing.T) {
		mrs := mdbmulti.DefaultMultiReplicaSetBuilder().SetClusterSpecList(clusters).Build()
		mrs.Spec.ClusterSpecList = mrs.Spec.ClusterSpecList[:len(mrs.Spec.ClusterSpecList)-1]

		mrs.Spec.ClusterSpecList[0].Members = 1
		mrs.Spec.ClusterSpecList[1].Members = 1

		reconciler, client, memberClusters, _ := defaultMultiReplicaSetReconciler(ctx, nil, "", "", mrs, architectures.NonStatic)
		checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, client, false)

		assertStatefulSetReplicas(ctx, t, mrs, memberClusters, 1, 1)

		// scale one member and add a new cluster
		mrs.Spec.ClusterSpecList[0].Members = 3
		mrs.Spec.ClusterSpecList = append(mrs.Spec.ClusterSpecList, mdb.ClusterSpecItem{
			ClusterName: clusters[2],
			Members:     3,
		})

		err := client.Update(ctx, mrs)
		assert.NoError(t, err)

		checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, client, true)
		assertStatefulSetReplicas(ctx, t, mrs, memberClusters, 2, 1, 0)

		checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, client, true)
		assertStatefulSetReplicas(ctx, t, mrs, memberClusters, 3, 1, 0)

		checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, client, true)
		assertStatefulSetReplicas(ctx, t, mrs, memberClusters, 3, 1, 1)

		checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, client, true)
		assertStatefulSetReplicas(ctx, t, mrs, memberClusters, 3, 1, 2)

		checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, client, false)
		assertStatefulSetReplicas(ctx, t, mrs, memberClusters, 3, 1, 3)
	})

	t.Run("Cluster can be removed", func(t *testing.T) {
		mrs := mdbmulti.DefaultMultiReplicaSetBuilder().SetClusterSpecList(clusters).Build()

		mrs.Spec.ClusterSpecList[0].Members = 3
		mrs.Spec.ClusterSpecList[1].Members = 2
		mrs.Spec.ClusterSpecList[2].Members = 3

		reconciler, client, memberClusters, _ := defaultMultiReplicaSetReconciler(ctx, nil, "", "", mrs, architectures.NonStatic)
		checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, client, false)

		assertStatefulSetReplicas(ctx, t, mrs, memberClusters, 3, 2, 3)

		mrs.Spec.ClusterSpecList[0].Members = 1
		mrs.Spec.ClusterSpecList = mrs.Spec.ClusterSpecList[:len(mrs.Spec.ClusterSpecList)-1]

		err := client.Update(ctx, mrs)
		assert.NoError(t, err)

		checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, client, true)
		assertStatefulSetReplicas(ctx, t, mrs, memberClusters, 2, 2, 3)

		checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, client, true)
		assertStatefulSetReplicas(ctx, t, mrs, memberClusters, 1, 2, 3)

		checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, client, true)
		assertStatefulSetReplicas(ctx, t, mrs, memberClusters, 1, 2, 2)

		checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, client, true)
		assertStatefulSetReplicas(ctx, t, mrs, memberClusters, 1, 2, 1)

		checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, client, false)
		assertStatefulSetReplicas(ctx, t, mrs, memberClusters, 1, 2)

		// can reconcile again and it succeeds.
		checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, client, false)
		assertStatefulSetReplicas(ctx, t, mrs, memberClusters, 1, 2)
	})

	t.Run("Multiple clusters can be removed", func(t *testing.T) {
		mrs := mdbmulti.DefaultMultiReplicaSetBuilder().SetClusterSpecList(clusters).Build()

		mrs.Spec.ClusterSpecList[0].Members = 2
		mrs.Spec.ClusterSpecList[1].Members = 1
		mrs.Spec.ClusterSpecList[2].Members = 2

		reconciler, client, memberClusters, _ := defaultMultiReplicaSetReconciler(ctx, nil, "", "", mrs, architectures.NonStatic)
		checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, client, false)

		assertStatefulSetReplicas(ctx, t, mrs, memberClusters, 2, 1, 2)

		// remove first and last
		mrs.Spec.ClusterSpecList = mdb.ClusterSpecList{mrs.Spec.ClusterSpecList[1]}

		err := client.Update(ctx, mrs)
		assert.NoError(t, err)

		checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, client, true)
		assertStatefulSetReplicas(ctx, t, mrs, memberClusters, 1, 1, 2)

		checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, client, true)
		assertStatefulSetReplicas(ctx, t, mrs, memberClusters, 0, 1, 2)

		checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, client, true)
		assertStatefulSetReplicas(ctx, t, mrs, memberClusters, 0, 1, 1)

		checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, client, false)
		assertStatefulSetReplicas(ctx, t, mrs, memberClusters, 0, 1, 0)
	})
}

func TestClusterNumbering(t *testing.T) {
	ctx := context.Background()

	t.Run("Create MDB CR first time", func(t *testing.T) {
		mrs := mdbmulti.DefaultMultiReplicaSetBuilder().SetClusterSpecList(clusters).Build()
		reconciler, client, _, _ := defaultMultiReplicaSetReconciler(ctx, nil, "", "", mrs, architectures.NonStatic)
		checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, client, false)

		clusterNumMap := getClusterNumMapping(ctx, t, client, mrs)
		assertClusterpresent(t, clusterNumMap, mrs.Spec.ClusterSpecList, []int{0, 1, 2})
	})

	t.Run("Add Cluster", func(t *testing.T) {
		mrs := mdbmulti.DefaultMultiReplicaSetBuilder().SetClusterSpecList(clusters).Build()
		mrs.Spec.ClusterSpecList = mrs.Spec.ClusterSpecList[:len(mrs.Spec.ClusterSpecList)-1]

		reconciler, client, _, _ := defaultMultiReplicaSetReconciler(ctx, nil, "", "", mrs, architectures.NonStatic)
		checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, client, false)

		clusterNumMap := getClusterNumMapping(ctx, t, client, mrs)
		assertClusterpresent(t, clusterNumMap, mrs.Spec.ClusterSpecList, []int{0, 1})

		// add cluster
		mrs.Spec.ClusterSpecList = append(mrs.Spec.ClusterSpecList, mdb.ClusterSpecItem{
			ClusterName: clusters[2],
			Members:     1,
		})

		err := client.Update(ctx, mrs)
		assert.NoError(t, err)

		checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, client, false)
		clusterNumMap = getClusterNumMapping(ctx, t, client, mrs)

		assert.Equal(t, 2, clusterNumMap[clusters[2]])
	})

	t.Run("Remove and Add back cluster", func(t *testing.T) {
		mrs := mdbmulti.DefaultMultiReplicaSetBuilder().SetClusterSpecList(clusters).Build()

		mrs.Spec.ClusterSpecList[0].Members = 1
		mrs.Spec.ClusterSpecList[1].Members = 1
		mrs.Spec.ClusterSpecList[2].Members = 1

		reconciler, client, _, _ := defaultMultiReplicaSetReconciler(ctx, nil, "", "", mrs, architectures.NonStatic)
		checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, client, false)

		clusterNumMap := getClusterNumMapping(ctx, t, client, mrs)
		assertClusterpresent(t, clusterNumMap, mrs.Spec.ClusterSpecList, []int{0, 1, 2})
		clusterOneIndex := clusterNumMap[clusters[1]]

		// Remove cluster index 1 from the specs
		mrs.Spec.ClusterSpecList = mdb.ClusterSpecList{
			{
				ClusterName: clusters[0],
				Members:     1,
			},
			{
				ClusterName: clusters[2],
				Members:     1,
			},
		}
		err := client.Update(ctx, mrs)
		assert.NoError(t, err)

		checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, client, false)

		// Add cluster index 1 back to the specs
		mrs.Spec.ClusterSpecList = append(mrs.Spec.ClusterSpecList, mdb.ClusterSpecItem{
			ClusterName: clusters[1],
			Members:     1,
		})

		err = client.Update(ctx, mrs)
		assert.NoError(t, err)

		checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, client, false)
		// assert the index corresponsing to cluster 1 is still 1
		clusterNumMap = getClusterNumMapping(ctx, t, client, mrs)
		assert.Equal(t, clusterOneIndex, clusterNumMap[clusters[1]])
	})
}

// getClusterNumMapping returns the cluster mapping after checking that the state ConfigMap and the legacy annotation agree.
func getClusterNumMapping(ctx context.Context, t *testing.T, c client.Client, m *mdbmulti.MongoDBMultiCluster) map[string]int {
	clusterMapping := make(map[string]int)
	bytes := m.Annotations[mdbmulti.LastClusterNumMapping]
	err := json.Unmarshal([]byte(bytes), &clusterMapping)
	assert.NoError(t, err)

	assert.Equal(t, clusterMapping, readMultiReplicaSetDeploymentState(ctx, t, c, m).ClusterMapping)
	return clusterMapping
}

// assertMemberNameAndId makes sure that the member with the given name has the given id.
// the processes are sorted and the order in the automation config is not necessarily the order
// in which they appear in the CR.
func assertMemberNameAndId(t *testing.T, members []om.ReplicaSetMember, name string, id int) {
	for _, m := range members {
		if m.Name() == name {
			assert.Equal(t, id, m.Id())
			return
		}
	}
	t.Fatalf("Member with name %s not found in replica set members", name)
}

func TestBackupConfigurationReplicaSet(t *testing.T) {
	ctx := context.Background()
	mrs := mdbmulti.DefaultMultiReplicaSetBuilder().SetClusterSpecList(clusters).
		SetConnectionSpec(testConnectionSpec()).
		SetBackup(mdb.Backup{
			Mode: "enabled",
		}).Build()

	reconciler, client, _, omConnectionFactory := defaultMultiReplicaSetReconciler(ctx, nil, "", "", mrs, architectures.NonStatic)
	uuidStr := uuid.New().String()
	omConnectionFactory.SetPostCreateHook(func(connection om.Connection) {
		_, err := connection.UpdateBackupConfig(ctx, &backup.Config{
			ClusterId: uuidStr,
			Status:    backup.Inactive,
		})
		if err != nil {
			panic(err)
		}

		// add the Replicaset cluster to OM
		connection.(*om.MockedOmConnection).BackupHostClusters[uuidStr] = &backup.HostCluster{
			ReplicaSetName: mrs.Name,
			ClusterName:    mrs.Name,
			TypeName:       "REPLICA_SET",
		}
	})

	t.Run("Backup can be started", func(t *testing.T) {
		checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, client, false)
		configResponse, _ := omConnectionFactory.GetConnection().ReadBackupConfigs(ctx)

		assert.Len(t, configResponse.Configs, 1)
		config := configResponse.Configs[0]

		assert.Equal(t, backup.Started, config.Status)
		assert.Equal(t, uuidStr, config.ClusterId)
		assert.Equal(t, "PRIMARY", config.SyncSource)
	})

	t.Run("Backup snapshot schedule tests", backupSnapshotScheduleTests(mrs, client, reconciler, omConnectionFactory, uuidStr))

	t.Run("Backup can be stopped", func(t *testing.T) {
		mrs.Spec.Backup.Mode = "disabled"
		err := client.Update(ctx, mrs)
		assert.NoError(t, err)

		checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, client, false)

		configResponse, _ := omConnectionFactory.GetConnection().ReadBackupConfigs(ctx)
		assert.Len(t, configResponse.Configs, 1)

		config := configResponse.Configs[0]

		assert.Equal(t, backup.Stopped, config.Status)
		assert.Equal(t, uuidStr, config.ClusterId)
		assert.Equal(t, "PRIMARY", config.SyncSource)
	})

	t.Run("Backup can be terminated", func(t *testing.T) {
		mrs.Spec.Backup.Mode = "terminated"
		err := client.Update(ctx, mrs)
		assert.NoError(t, err)

		checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, client, false)

		configResponse, _ := omConnectionFactory.GetConnection().ReadBackupConfigs(ctx)
		assert.Len(t, configResponse.Configs, 1)

		config := configResponse.Configs[0]

		assert.Equal(t, backup.Terminating, config.Status)
		assert.Equal(t, uuidStr, config.ClusterId)
		assert.Equal(t, "PRIMARY", config.SyncSource)
	})
}

func TestOnDeleteMultiClusterAutoTerminateStopsBackupBeforeHostRemoval(t *testing.T) {
	ctx := context.Background()
	mrs := mdbmulti.DefaultMultiReplicaSetBuilder().
		SetClusterSpecList(clusters).
		SetConnectionSpec(testConnectionSpec()).
		Build()
	reconciler, client, _, omConnectionFactory := defaultMultiReplicaSetReconciler(ctx, nil, "", "", mrs, architectures.NonStatic)
	checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, client, false)

	mockedOmConn := omConnectionFactory.GetConnection().(*om.MockedOmConnection)
	uuidStr := uuid.New().String()
	mockedOmConn.EnableBackup(mrs.Name, backup.ReplicaSetType, uuidStr)
	mrs.Spec.Backup = &mdb.Backup{Mode: "enabled", AutoTerminateOnDeletion: true}
	mockedOmConn.CleanHistory()

	require.NoError(t, reconciler.OnDelete(ctx, mrs, zap.S()))

	mockedOmConn.CheckOrderOfOperations(t,
		reflect.ValueOf(mockedOmConn.ReadBackupConfigs),
		reflect.ValueOf(mockedOmConn.ReadHostCluster),
		reflect.ValueOf(mockedOmConn.UpdateBackupStatus),
		reflect.ValueOf(mockedOmConn.GetHosts),
		reflect.ValueOf(mockedOmConn.RemoveHost),
	)
	require.NotNil(t, mockedOmConn.BackupConfigs[uuidStr])
	assert.Equal(t, backup.Inactive, mockedOmConn.BackupConfigs[uuidStr].Status)

	hosts, err := mockedOmConn.GetHosts(ctx)
	require.NoError(t, err)
	assert.Empty(t, hosts.Results)
}

func TestOnDeleteMultiClusterBackupStopFailureStillDisablesAuth(t *testing.T) {
	ctx := context.Background()
	mrs := mdbmulti.DefaultMultiReplicaSetBuilder().
		SetClusterSpecList(clusters).
		SetConnectionSpec(testConnectionSpec()).
		SetSecurity(&mdb.Security{
			Authentication: &mdb.Authentication{Enabled: true, Modes: []mdb.AuthMode{"SCRAM"}},
		}).
		Build()
	reconciler, client, _, omConnectionFactory := defaultMultiReplicaSetReconciler(ctx, nil, "", "", mrs, architectures.NonStatic)
	checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, client, false)

	mockedOmConn := omConnectionFactory.GetConnection().(*om.MockedOmConnection)
	uuidStr := uuid.New().String()
	mockedOmConn.EnableBackup(mrs.Name, backup.ReplicaSetType, uuidStr)
	mrs.Spec.Backup = &mdb.Backup{Mode: "enabled", AutoTerminateOnDeletion: true}
	mockedOmConn.UpdateBackupStatusFunc = func(string, backup.Status) error {
		return fmt.Errorf("cannot stop backup")
	}
	mockedOmConn.CleanHistory()

	err := reconciler.OnDelete(ctx, mrs, zap.S())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to stop backup")

	ac, err := mockedOmConn.ReadAutomationConfig(ctx)
	require.NoError(t, err)
	assert.False(t, ac.Auth.IsEnabled())
}

func TestMultiClusterFailover(t *testing.T) {
	ctx := context.Background()
	mrs := mdbmulti.DefaultMultiReplicaSetBuilder().SetClusterSpecList(clusters).Build()

	reconciler, client, memberClusters, _ := defaultMultiReplicaSetReconciler(ctx, nil, "", "", mrs, architectures.NonStatic)
	checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, client, false)

	// trigger failover by adding an annotation to the CR
	// read the first cluster from the clusterSpec list and fail it over.
	expectedNodeCount := 0
	for _, e := range mrs.Spec.ClusterSpecList {
		expectedNodeCount += e.Members
	}

	cluster := mrs.Spec.ClusterSpecList[0]
	failedClusters := []failedcluster.FailedCluster{{ClusterName: cluster.ClusterName, Members: cluster.Members}}

	clusterSpecBytes, err := json.Marshal(failedClusters)
	assert.NoError(t, err)

	// Replacing the annotations drops the legacy state, so the state ConfigMap is dropped too and the failover starts from scratch.
	mrs.SetAnnotations(map[string]string{failedcluster.FailedClusterAnnotation: string(clusterSpecBytes)})
	require.NoError(t, client.Delete(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: mrs.Name + "-mdbmc-state", Namespace: mrs.Namespace}}))

	err = client.Update(ctx, mrs)
	assert.NoError(t, err)

	t.Setenv("PERFORM_FAILOVER", "true")

	err = memberwatch.AddFailoverAnnotation(ctx, *mrs, cluster.ClusterName, client)
	assert.NoError(t, err)
	require.NoError(t, client.Get(ctx, kube.ObjectKeyFromApiObject(mrs), mrs))

	checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, client, false)

	// assert the statefulset member count in the healthy cluster is same as the initial count
	statefulSets := readStatefulSets(ctx, mrs, memberClusters)
	currentNodeCount := 0

	// only 2 clusters' statefulsets should be fetched since the first cluster has been failed-over
	assert.Equal(t, 2, len(statefulSets))

	for _, s := range statefulSets {
		currentNodeCount += int(*s.Spec.Replicas)
	}

	assert.Equal(t, expectedNodeCount, currentNodeCount)
}

func TestMultiReplicaSet_AgentVersionMapping(t *testing.T) {
	ctx := context.Background()
	defaultResource := mdbmulti.DefaultMultiReplicaSetBuilder().SetClusterSpecList(clusters).Build()
	containers := []corev1.Container{{Name: util.AgentContainerName, Image: "foo"}}
	podTemplate := corev1.PodTemplateSpec{
		Spec: corev1.PodSpec{
			Containers: containers,
		},
	}
	overridenResource := mdbmulti.DefaultMultiReplicaSetBuilder().SetClusterSpecList(clusters).SetPodSpecTemplate(podTemplate).Build()
	nonExistingPath := "/foo/bar/foo"

	t.Run("Static architecture, version retrieving fails, image is overriden, reconciliation should succeeds", func(t *testing.T) {
		t.Setenv(agentVersionManagement.MappingFilePathEnv, nonExistingPath)
		overridenReconciler, overridenClient, _, _ := defaultMultiReplicaSetReconciler(ctx, nil, "", "", overridenResource, architectures.Static)
		checkMultiReconcileSuccessful(ctx, t, overridenReconciler, overridenResource, overridenClient, false)
	})

	t.Run("Static architecture, version retrieving fails, image is not overriden, reconciliation should fail", func(t *testing.T) {
		t.Setenv(agentVersionManagement.MappingFilePathEnv, nonExistingPath)
		reconciler, client, _, _ := defaultMultiReplicaSetReconciler(ctx, nil, "", "", defaultResource, architectures.Static)
		checkMultiReconcileSuccessful(ctx, t, reconciler, defaultResource, client, true)
	})

	t.Run("Static architecture, version retrieving succeeds, image is not overriden, reconciliation should succeed", func(t *testing.T) {
		reconciler, client, _, _ := defaultMultiReplicaSetReconciler(ctx, nil, "", "", defaultResource, architectures.Static)
		checkMultiReconcileSuccessful(ctx, t, reconciler, defaultResource, client, false)
	})

	t.Run("Non-Static architecture, version retrieving fails, image is not overriden, reconciliation should succeed", func(t *testing.T) {
		t.Setenv(agentVersionManagement.MappingFilePathEnv, nonExistingPath)
		reconciler, client, _, _ := defaultMultiReplicaSetReconciler(ctx, nil, "", "", defaultResource, architectures.NonStatic)
		checkMultiReconcileSuccessful(ctx, t, reconciler, defaultResource, client, false)
	})
}

func TestValidationsRunOnReconcile(t *testing.T) {
	ctx := context.Background()
	duplicateName := "duplicate"
	clustersWithDuplicate := []string{duplicateName, duplicateName, "cluster-3"}
	mrs := mdbmulti.DefaultMultiReplicaSetBuilder().SetClusterSpecList(clustersWithDuplicate).Build()
	reconciler, client, _, _ := defaultMultiReplicaSetReconciler(ctx, nil, "", "", mrs, architectures.NonStatic)

	// copied
	err := client.Update(ctx, mrs)
	assert.NoError(t, err)

	_, err = reconciler.Reconcile(ctx, requestFromObject(mrs))
	assert.NoError(t, err)

	// fetch the last updates as the reconciliation loop can update the mdb resource.
	err = client.Get(ctx, kube.ObjectKey(mrs.Namespace, mrs.Name), mrs)
	assert.NoError(t, err)
	assert.Equal(t, status.PhaseFailed, mrs.Status.Phase)
	assert.Equal(t, fmt.Sprintf("Multiple clusters with the same name (%s) are not allowed", duplicateName), mrs.Status.Message)
}

func TestRoleAnnotationIsSet(t *testing.T) {
	ctx := context.Background()

	role := mdb.MongoDBRole{
		Role: "embedded-role",
		Db:   "admin",
		Roles: []mdb.InheritedRole{{
			Db:   "admin",
			Role: "read",
		}},
	}

	mrs := mdbmulti.DefaultMultiReplicaSetBuilder().SetClusterSpecList(clusters).SetRoles([]mdb.MongoDBRole{role}).Build()
	reconciler, client, _, omConnectionFactory := defaultMultiReplicaSetReconciler(ctx, nil, "", "", mrs, architectures.NonStatic)
	checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, client, false)

	roleString, _ := json.Marshal([]string{"embedded-role@admin"})

	// Assert that the roles are saved in the annotation and in the state
	assert.Equal(t, mrs.GetAnnotations()[util.LastConfiguredRoles], string(roleString))
	assert.Equal(t, []string{"embedded-role@admin"}, readMultiReplicaSetDeploymentState(ctx, t, client, mrs).LastConfiguredRoles)

	roles := omConnectionFactory.GetConnection().(*om.MockedOmConnection).GetRoles()
	assert.Len(t, roles, 1)

	mrs.GetSecurity().Roles = []mdb.MongoDBRole{}
	err := client.Update(ctx, mrs)
	assert.NoError(t, err)

	checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, client, false)

	// Assert that the roles annotation is updated and role is removed
	assert.Equal(t, mrs.GetAnnotations()[util.LastConfiguredRoles], "[]")
	assert.Empty(t, readMultiReplicaSetDeploymentState(ctx, t, client, mrs).LastConfiguredRoles)

	roles = omConnectionFactory.GetConnection().(*om.MockedOmConnection).GetRoles()
	assert.Len(t, roles, 0)
}

func assertClusterpresent(t *testing.T, m map[string]int, specs mdb.ClusterSpecList, arr []int) {
	tmp := make([]int, 0)
	for _, s := range specs {
		tmp = append(tmp, m[s.ClusterName])
	}

	sort.Ints(tmp)
	assert.Equal(t, arr, tmp)
}

func assertStatefulSetReplicas(ctx context.Context, t *testing.T, mrs *mdbmulti.MongoDBMultiCluster, memberClusters map[string]client.Client, expectedReplicas ...int) {
	statefulSets := readStatefulSets(ctx, mrs, memberClusters)

	for i := range expectedReplicas {
		if val, ok := statefulSets[clusters[i]]; ok {
			require.Equal(t, expectedReplicas[i], int(*val.Spec.Replicas))
		}
	}
}

func lastAchievedFromAnnotation(t *testing.T, mrs *mdbmulti.MongoDBMultiCluster) *mdbmulti.MongoDBMultiSpec {
	lastAchieved, err := mrs.ReadLastAchievedSpec()
	require.NoError(t, err)
	return lastAchieved
}

// hydrateMappingFromAnnotation sets the cluster mapping the way a reconcile does, from the legacy annotation kept in sync with the state ConfigMap.
func hydrateMappingFromAnnotation(mrs *mdbmulti.MongoDBMultiCluster) {
	if mappingStr, ok := mrs.Annotations[mdbmulti.LastClusterNumMapping]; ok {
		mapping := map[string]int{}
		if err := json.Unmarshal([]byte(mappingStr), &mapping); err != nil {
			panic(err)
		}
		mrs.Spec.Mapping = mapping
	}
}

func clusterSpecItemsFromAnnotation(mrs *mdbmulti.MongoDBMultiCluster) (mdb.ClusterSpecList, error) {
	hydrateMappingFromAnnotation(mrs)
	lastAchieved, err := mrs.ReadLastAchievedSpec()
	if err != nil {
		return nil, err
	}
	return mrs.GetClusterSpecItems(lastAchieved)
}

func readStatefulSets(ctx context.Context, mrs *mdbmulti.MongoDBMultiCluster, memberClusters map[string]client.Client) map[string]appsv1.StatefulSet {
	allStatefulSets := map[string]appsv1.StatefulSet{}
	clusterSpecList, err := clusterSpecItemsFromAnnotation(mrs)
	if err != nil {
		panic(err)
	}

	for _, item := range clusterSpecList {
		memberClient := memberClusters[item.ClusterName]
		sts := appsv1.StatefulSet{}
		err := memberClient.Get(ctx, kube.ObjectKey(mrs.Namespace, mrs.MultiStatefulsetName(mrs.ClusterNum(item.ClusterName))), &sts)
		if err == nil {
			allStatefulSets[item.ClusterName] = sts
		}
	}
	return allStatefulSets
}

func appDBGateStatefulSet(name string, ownerRefs []metav1.OwnerReference, annotations map[string]string, replicas int32, volumes ...corev1.Volume) appsv1.StatefulSet {
	builder := DefaultStatefulSetBuilder().SetName(name).SetOwnerReferences(ownerRefs).SetAnnotations(annotations).SetReplicas(replicas)
	if len(volumes) > 0 {
		builder.SetVolumes(volumes)
	}
	return builder.Build()
}

func newMultiClusterGateFixture(role string) (*mdbmulti.MongoDBMultiCluster, *ReconcileMongoDbMultiReplicaSet, map[string]client.Client, *om.CachedOMConnectionFactory) {
	mrs := mdbmulti.DefaultMultiReplicaSetBuilder().SetName("temple").SetRole(role).Build()
	mrs.Spec.ClusterSpecList = mdb.ClusterSpecList{
		{ClusterName: clusters[0], Members: 3},
		{ClusterName: clusters[1], Members: 3},
		{ClusterName: clusters[2], Members: 3},
	}
	mrs.Spec.Mapping = map[string]int{clusters[0]: 0, clusters[1]: 1, clusters[2]: 2}
	mrs.UID = types.UID("mrs-uid-1111")

	reconciler, _, clusterMap, omConnectionFactory := defaultMultiReplicaSetReconciler(context.Background(), nil, "", "", mrs, architectures.NonStatic)
	return mrs, reconciler, clusterMap, omConnectionFactory
}

func TestMDBMultiAppDBRoleSecrets_ClaimedByCR(t *testing.T) {
	ctx := context.Background()
	mrs, reconciler, _, omConnectionFactory := newMultiClusterGateFixture(mdb.RoleAppDB)
	conn := omConnectionFactory.GetConnectionFunc(&om.OMContext{GroupName: om.TestGroupName})

	passwordName := omv1.OpsManagerUserPasswordSecretName(mrs.Name)
	keyfileName := fmt.Sprintf("%s-keyfile", mrs.Name)
	for name, field := range map[string]string{passwordName: util.OpsManagerPasswordKey, keyfileName: constants.AgentKeyfileKey} {
		s := secret.Builder().SetName(name).SetNamespace(mrs.Namespace).SetField(field, "pre-existing").Build()
		require.NoError(t, reconciler.CreateSecret(ctx, s))
	}

	require.NoError(t, reconciler.claimAppDBRoleSecrets(ctx, mrs))
	require.NoError(t, reconciler.ensureAppDBRoleUser(ctx, mrs, conn))
	require.NoError(t, reconciler.ensureAppDBRoleKeyfile(ctx, mrs, conn))

	for _, name := range []string{passwordName, keyfileName} {
		s, err := reconciler.GetSecret(ctx, kube.ObjectKey(mrs.Namespace, name))
		require.NoError(t, err)
		require.Len(t, s.OwnerReferences, 1, name)
		assert.Equal(t, mrs.UID, s.OwnerReferences[0].UID, "secret %s must be claimed by the CR", name)
	}
}

func TestMDBMultiReconcile_ReleasedAppDBRoleDoesNotReclaimSecrets(t *testing.T) {
	ctx := context.Background()
	mrs, reconciler, clusterMap, _ := newMultiClusterGateFixture(mdb.RoleAppDB)

	omOwnerRef := []metav1.OwnerReference{{APIVersion: "mongodb.com/v1", Kind: "MongoDBOpsManager", Name: "my-om", UID: types.UID("om-uid-1111")}}
	passwordName := omv1.OpsManagerUserPasswordSecretName(mrs.Name)
	keyfileName := fmt.Sprintf("%s-keyfile", mrs.Name)
	for name, field := range map[string]string{passwordName: util.OpsManagerPasswordKey, keyfileName: constants.AgentKeyfileKey} {
		s := secret.Builder().SetName(name).SetNamespace(mrs.Namespace).SetField(field, "om-owned").SetOwnerReferences(omOwnerRef).Build()
		require.NoError(t, reconciler.CreateSecret(ctx, s))
	}

	cluster0 := appDBGateStatefulSet(mrs.StatefulSetNameForCluster(clusters[0]), nil, map[string]string{util.AppDBReverseMigrationReadyAnnotation: trueString}, 3)
	require.NoError(t, clusterMap[clusters[0]].Create(ctx, &cluster0))
	cluster1 := appDBGateStatefulSet(mrs.StatefulSetNameForCluster(clusters[1]), nil, map[string]string{util.AppDBReverseMigrationReadyAnnotation: trueString}, 3)
	cluster1.Labels = mrs.GetOwnerLabels()
	require.NoError(t, clusterMap[clusters[1]].Create(ctx, &cluster1))

	gateStatus := reconciler.ensureAppDBStatefulSetOwnershipAll(ctx, mrs, lastAchievedFromAnnotation(t, mrs), zap.S())
	assert.Equal(t, status.PhasePending, gateStatus.Phase())
	reversePending := workflow.Pending("This AppDB resource is under Reverse Migration to Ops Manager CR")
	assert.Equal(t, statusMessage(reversePending.Merge(reversePending)), statusMessage(gateStatus))
	result, err := gateStatus.ReconcileResult()
	require.NoError(t, err)
	assert.Equal(t, 10*time.Second, result.RequeueAfter)

	for _, clusterName := range []string{clusters[0], clusters[1]} {
		resultSts := appsv1.StatefulSet{}
		require.NoError(t, clusterMap[clusterName].Get(ctx, kube.ObjectKey(mrs.Namespace, mrs.StatefulSetNameForCluster(clusterName)), &resultSts))
		assert.NotContains(t, resultSts.Labels, util.MongoDBMultiClusterResourceOwnerLabel)
		assert.Empty(t, resultSts.OwnerReferences)
	}

	for _, name := range []string{passwordName, keyfileName} {
		s, err := reconciler.GetSecret(ctx, kube.ObjectKey(mrs.Namespace, name))
		require.NoError(t, err)
		require.Len(t, s.OwnerReferences, 1, name)
		assert.Equal(t, types.UID("om-uid-1111"), s.OwnerReferences[0].UID,
			"secret %s must stay OM-owned while the CR is released", name)
	}
}

func TestMDBMultiAppDBAdoptionGate(t *testing.T) {
	ctx := context.Background()
	cluster1, cluster2, cluster3 := clusters[0], clusters[1], clusters[2]
	ownerLabels := func(mrs *mdbmulti.MongoDBMultiCluster) map[string]string { return mrs.GetOwnerLabels() }
	assertPending := func(t *testing.T, gateStatus workflow.Status, expectedMessage string) {
		t.Helper()
		assert.Equal(t, status.PhasePending, gateStatus.Phase())
		assert.Equal(t, expectedMessage, statusMessage(gateStatus))
		result, err := gateStatus.ReconcileResult()
		require.NoError(t, err)
		assert.Equal(t, 10*time.Second, result.RequeueAfter)
	}

	tests := []struct {
		name   string
		role   string
		setup  func(t *testing.T, mrs *mdbmulti.MongoDBMultiCluster, reconciler *ReconcileMongoDbMultiReplicaSet, clusterMap map[string]client.Client)
		verify func(t *testing.T, mrs *mdbmulti.MongoDBMultiCluster, reconciler *ReconcileMongoDbMultiReplicaSet, clusterMap map[string]client.Client)
	}{
		{
			name: "fresh start",
			role: mdb.RoleAppDB,
			verify: func(t *testing.T, mrs *mdbmulti.MongoDBMultiCluster, reconciler *ReconcileMongoDbMultiReplicaSet, clusterMap map[string]client.Client) {
				for _, clusterName := range []string{cluster1, cluster2, cluster3} {
					item := mdb.ClusterSpecItem{ClusterName: clusterName, Members: 3}
					gateStatus := reconciler.ensureAppDBStatefulSetOwnership(ctx, mrs, item, clusterMap[clusterName], reconciler.memberClusterSecretClientsMap[clusterName], zap.S())
					assert.True(t, gateStatus.IsOK())
				}
			},
		},
		{
			name: "keeps owner-labeled annotated clusters unchanged",
			role: mdb.RoleAppDB,
			setup: func(t *testing.T, mrs *mdbmulti.MongoDBMultiCluster, reconciler *ReconcileMongoDbMultiReplicaSet, clusterMap map[string]client.Client) {
				for _, clusterName := range []string{cluster1, cluster2} {
					sts := appDBGateStatefulSet(mrs.StatefulSetNameForCluster(clusterName), nil, map[string]string{util.AppDBMigrationReadyAnnotation: trueString}, 3)
					sts.Labels = ownerLabels(mrs)
					require.NoError(t, clusterMap[clusterName].Create(ctx, &sts))
				}
			},
			verify: func(t *testing.T, mrs *mdbmulti.MongoDBMultiCluster, reconciler *ReconcileMongoDbMultiReplicaSet, clusterMap map[string]client.Client) {
				for _, clusterName := range []string{cluster1, cluster2} {
					before := appsv1.StatefulSet{}
					require.NoError(t, clusterMap[clusterName].Get(ctx, kube.ObjectKey(mrs.Namespace, mrs.StatefulSetNameForCluster(clusterName)), &before))
					item := mdb.ClusterSpecItem{ClusterName: clusterName, Members: 3}
					gateStatus := reconciler.ensureAppDBStatefulSetOwnership(ctx, mrs, item, clusterMap[clusterName], reconciler.memberClusterSecretClientsMap[clusterName], zap.S())
					assert.True(t, gateStatus.IsOK())

					result := appsv1.StatefulSet{}
					err := clusterMap[clusterName].Get(ctx, kube.ObjectKey(mrs.Namespace, mrs.StatefulSetNameForCluster(clusterName)), &result)
					require.NoError(t, err)
					assert.Equal(t, before, result)
				}

				result := appsv1.StatefulSet{}
				err := clusterMap[cluster3].Get(ctx, kube.ObjectKey(mrs.Namespace, mrs.StatefulSetNameForCluster(cluster3)), &result)
				assert.Error(t, err)
			},
		},
		{
			name: "foreign ref plus own label is ok",
			role: mdb.RoleAppDB,
			setup: func(t *testing.T, mrs *mdbmulti.MongoDBMultiCluster, reconciler *ReconcileMongoDbMultiReplicaSet, clusterMap map[string]client.Client) {
				sts := appDBGateStatefulSet(mrs.StatefulSetNameForCluster(cluster1), someOtherOwnerReference(), nil, 3)
				sts.Labels = ownerLabels(mrs)
				require.NoError(t, clusterMap[cluster1].Create(ctx, &sts))
			},
			verify: func(t *testing.T, mrs *mdbmulti.MongoDBMultiCluster, reconciler *ReconcileMongoDbMultiReplicaSet, clusterMap map[string]client.Client) {
				item := mdb.ClusterSpecItem{ClusterName: cluster1, Members: 3}
				gateStatus := reconciler.ensureAppDBStatefulSetOwnership(ctx, mrs, item, clusterMap[cluster1], reconciler.memberClusterSecretClientsMap[cluster1], zap.S())
				assert.True(t, gateStatus.IsOK())
			},
		},
		{
			name: "own ownerReference without label is not adopted",
			role: mdb.RoleAppDB,
			setup: func(t *testing.T, mrs *mdbmulti.MongoDBMultiCluster, reconciler *ReconcileMongoDbMultiReplicaSet, clusterMap map[string]client.Client) {
				sts := appDBGateStatefulSet(mrs.StatefulSetNameForCluster(cluster1), kube.BaseOwnerReference(mrs), nil, 3)
				require.NoError(t, clusterMap[cluster1].Create(ctx, &sts))
			},
			verify: func(t *testing.T, mrs *mdbmulti.MongoDBMultiCluster, reconciler *ReconcileMongoDbMultiReplicaSet, clusterMap map[string]client.Client) {
				item := mdb.ClusterSpecItem{ClusterName: cluster1, Members: 3}
				gateStatus := reconciler.ensureAppDBStatefulSetOwnership(ctx, mrs, item, clusterMap[cluster1], reconciler.memberClusterSecretClientsMap[cluster1], zap.S())
				assertPending(t, gateStatus, "Cannot take ownership of the AppDB Statefulset: Configure spec.externalApplicationDatabaseRef under Ops Manager CR or delete this resource")
			},
		},
		{
			name: "missing controller label is still owned",
			role: mdb.RoleAppDB,
			setup: func(t *testing.T, mrs *mdbmulti.MongoDBMultiCluster, reconciler *ReconcileMongoDbMultiReplicaSet, clusterMap map[string]client.Client) {
				sts := appDBGateStatefulSet(mrs.StatefulSetNameForCluster(cluster1), nil, nil, 3)
				sts.Labels = map[string]string{util.MongoDBMultiClusterResourceOwnerLabel: mrs.GetOwnerLabels()[util.MongoDBMultiClusterResourceOwnerLabel]}
				require.NoError(t, clusterMap[cluster1].Create(ctx, &sts))
			},
			verify: func(t *testing.T, mrs *mdbmulti.MongoDBMultiCluster, reconciler *ReconcileMongoDbMultiReplicaSet, clusterMap map[string]client.Client) {
				item := mdb.ClusterSpecItem{ClusterName: cluster1, Members: 3}
				gateStatus := reconciler.ensureAppDBStatefulSetOwnership(ctx, mrs, item, clusterMap[cluster1], reconciler.memberClusterSecretClientsMap[cluster1], zap.S())
				assert.True(t, gateStatus.IsOK())
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mrs, reconciler, clusterMap, _ := newMultiClusterGateFixture(tt.role)
			if tt.setup != nil {
				tt.setup(t, mrs, reconciler, clusterMap)
			}
			tt.verify(t, mrs, reconciler, clusterMap)
		})
	}
}

func TestMDBMultiValidateAppDBForwardMigration(t *testing.T) {
	ctx := context.Background()
	const certSecretName = "my-om-db-cert-pem"
	const appDBCAConfigMap = "my-om-db-ca"

	tests := []struct {
		name          string
		tlsEnabled    bool
		tlsCA         string
		members       int
		stsReplicas   int32
		annotated     bool
		certSecret    bool
		expectedOK    bool
		expectedError string
	}{
		{
			name:        "missing migration annotation closes the window",
			members:     5,
			stsReplicas: 3,
			certSecret:  true,
			expectedOK:  true,
		},
		{
			name:          "forward annotation with TLS disabled is blocked",
			tlsEnabled:    false,
			members:       3,
			stsReplicas:   3,
			annotated:     true,
			certSecret:    true,
			expectedError: "cannot change AppDB configuration during forward migration: spec.security.tls.enabled must remain true",
		},
		{
			name:          "forward annotation with CA mismatch is blocked",
			tlsEnabled:    true,
			tlsCA:         "other-ca",
			members:       3,
			stsReplicas:   3,
			annotated:     true,
			certSecret:    true,
			expectedError: `cannot change AppDB configuration during forward migration: spec.security.tls.ca must reference ConfigMap "my-om-db-ca"`,
		},
		{
			name:          "forward annotation with members mismatch is blocked",
			tlsEnabled:    true,
			tlsCA:         appDBCAConfigMap,
			members:       5,
			stsReplicas:   3,
			annotated:     true,
			certSecret:    true,
			expectedError: "cannot change AppDB configuration during forward migration: spec.members must remain 3",
		},
		{
			name:        "matching forward migration spec passes",
			tlsEnabled:  true,
			tlsCA:       appDBCAConfigMap,
			members:     3,
			stsReplicas: 3,
			annotated:   true,
			certSecret:  true,
			expectedOK:  true,
		},
		{
			name:          "tls violation wins over members mismatch",
			tlsEnabled:    false,
			members:       5,
			stsReplicas:   3,
			annotated:     true,
			certSecret:    true,
			expectedError: "cannot change AppDB configuration during forward migration: spec.security.tls.enabled must remain true",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mrs, reconciler, clusterMap, _ := newMultiClusterGateFixture(mdb.RoleAppDB)
			clusterName := clusters[0]
			item := mdb.ClusterSpecItem{ClusterName: clusterName, Members: tt.members}

			if tt.tlsEnabled || tt.tlsCA != "" {
				mrs.Spec.Security = &mdb.Security{TLSConfig: &mdb.TLSConfig{Enabled: tt.tlsEnabled, CA: tt.tlsCA}}
			}

			annotations := map[string]string{}
			if tt.annotated {
				annotations[util.AppDBMigrationReadyAnnotation] = trueString
			}

			volumes := []corev1.Volume{}
			if tt.certSecret {
				volumes = append(volumes,
					corev1.Volume{Name: util.SecretVolumeName, VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: certSecretName}}},
					corev1.Volume{Name: tls.ConfigMapVolumeCAName, VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: appDBCAConfigMap}}}},
				)
				require.NoError(t, reconciler.memberClusterSecretClientsMap[clusterName].CreateSecret(ctx, corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: certSecretName, Namespace: mrs.Namespace},
					Data:       map[string][]byte{"tls.crt": []byte("cert")},
				}))
			}

			sts := appDBGateStatefulSet(mrs.StatefulSetNameForCluster(clusterName), nil, annotations, tt.stsReplicas, volumes...)
			require.NoError(t, clusterMap[clusterName].Create(ctx, &sts))

			gateStatus := reconciler.validateAppDBForwardMigration(ctx, mrs, item, sts, reconciler.memberClusterSecretClientsMap[clusterName], zap.S())
			assert.Equal(t, tt.expectedOK, gateStatus.IsOK())
			if tt.expectedError != "" {
				assert.Equal(t, status.PhaseFailed, gateStatus.Phase())
				assert.Equal(t, tt.expectedError, statusMessage(gateStatus))
			}
		})
	}
}

func TestMDBMultiAppDBOwnershipGate_MemberClusterClients(t *testing.T) {
	ctx := context.Background()

	tests := []struct {
		name          string
		deleteClient  bool
		nilClient     bool
		expectedOK    bool
		expectedError string
	}{
		{
			name:          "cluster absent from the client map fails arbitration",
			deleteClient:  true,
			expectedError: fmt.Sprintf("failed to arbitrate AppDB ownership: cluster %s missing from client map", clusters[0]),
		},
		{
			name:          "cluster with a nil client fails arbitration",
			nilClient:     true,
			expectedOK:    false,
			expectedError: fmt.Sprintf("member cluster %s client is not available", clusters[0]),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mrs, reconciler, _, _ := newMultiClusterGateFixture(mdb.RoleAppDB)
			switch {
			case tt.deleteClient:
				delete(reconciler.memberClusterClientsMap, clusters[0])
			case tt.nilClient:
				reconciler.memberClusterClientsMap[clusters[0]] = nil
			}

			gateStatus := reconciler.ensureAppDBStatefulSetOwnershipAll(ctx, mrs, lastAchievedFromAnnotation(t, mrs), zap.S())
			assert.Equal(t, tt.expectedOK, gateStatus.IsOK())
			if tt.expectedError != "" {
				assert.Equal(t, tt.expectedError, statusMessage(gateStatus))
			}
		})
	}
}

func TestMDBMultiAppDBAdoptionGate_WiredIntoReconcileStatefulSets(t *testing.T) {
	ctx := context.Background()
	clusterName := clusters[0]
	mrs, reconciler, clusterMap, omConnectionFactory := newMultiClusterGateFixture(mdb.RoleAppDB)
	mrs.Spec.ClusterSpecList = mdb.ClusterSpecList{{ClusterName: clusterName, Members: 3}}
	mrs.Spec.Mapping = map[string]int{clusterName: 0}

	sts := appDBGateStatefulSet(mrs.StatefulSetNameForCluster(clusterName), nil, map[string]string{util.AppDBMigrationReadyAnnotation: trueString}, 3)
	require.NoError(t, clusterMap[clusterName].Create(ctx, &sts))

	projectConfig, credsConfig, err := project.ReadConfigAndCredentials(ctx, reconciler.client, reconciler.SecretClient, mrs, zap.S())
	require.NoError(t, err)
	conn, _, err := connection.PrepareOpsManagerConnection(ctx, reconciler.SecretClient, projectConfig, credsConfig, omConnectionFactory.GetConnectionFunc, mrs.Namespace, true, zap.S())
	require.NoError(t, err)

	ownershipStatus := reconciler.ensureAppDBStatefulSetOwnershipAll(ctx, mrs, lastAchievedFromAnnotation(t, mrs), zap.S())
	require.True(t, ownershipStatus.IsOK())

	_ = reconciler.reconcileStatefulSets(ctx, mrs, lastAchievedFromAnnotation(t, mrs), zap.S(), conn, projectConfig, "", "")

	result := appsv1.StatefulSet{}
	require.NoError(t, clusterMap[clusterName].Get(ctx, kube.ObjectKey(mrs.Namespace, mrs.StatefulSetNameForCluster(clusterName)), &result))
	assert.Equal(t, mrs.GetOwnerLabels(), result.Labels)
	assert.Empty(t, result.OwnerReferences)
}

func TestMDBMultiAppDBSharedSecrets_WiredIntoReconcileStatefulSets(t *testing.T) {
	ctx := context.Background()
	passwordSecretName := func(mrs *mdbmulti.MongoDBMultiCluster) string { return omv1.OpsManagerUserPasswordSecretName(mrs.Name) }
	keyfileSecretName := func(mrs *mdbmulti.MongoDBMultiCluster) string { return fmt.Sprintf("%s-keyfile", mrs.Name) }

	tests := []struct {
		name  string
		role  string
		setup func(*testing.T, *mdbmulti.MongoDBMultiCluster, map[string]client.Client)
	}{
		{
			name: "appdb fresh start removes stale member copies and claims central secrets",
			role: mdb.RoleAppDB,
		},
		{
			name: "appdb pending cluster still leaves member copies absent",
			role: mdb.RoleAppDB,
			setup: func(t *testing.T, mrs *mdbmulti.MongoDBMultiCluster, clusterMap map[string]client.Client) {
				sts := appDBGateStatefulSet(mrs.StatefulSetNameForCluster(clusters[0]), nil, map[string]string{util.AppDBReverseMigrationReadyAnnotation: trueString}, 3)
				sts.Labels = mrs.GetOwnerLabels()
				require.NoError(t, clusterMap[clusters[0]].Create(ctx, &sts))
			},
		},
		{
			name: "non-appdb does not create or copy appdb shared secrets",
			role: "",
			setup: func(t *testing.T, mrs *mdbmulti.MongoDBMultiCluster, clusterMap map[string]client.Client) {
				sts := appDBGateStatefulSet(mrs.StatefulSetNameForCluster(clusters[0]), someOtherOwnerReference(), nil, 3)
				require.NoError(t, clusterMap[clusters[0]].Create(ctx, &sts))
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mrs, reconciler, clusterMap, omConnectionFactory := newMultiClusterGateFixture(tt.role)
			if tt.setup != nil {
				tt.setup(t, mrs, clusterMap)
			}

			projectConfig, credsConfig, err := project.ReadConfigAndCredentials(ctx, reconciler.client, reconciler.SecretClient, mrs, zap.S())
			require.NoError(t, err)
			conn, _, err := connection.PrepareOpsManagerConnection(ctx, reconciler.SecretClient, projectConfig, credsConfig, omConnectionFactory.GetConnectionFunc, mrs.Namespace, true, zap.S())
			require.NoError(t, err)

			var ownershipStatus workflow.Status = workflow.OK()
			if tt.role == mdb.RoleAppDB {
				ownershipStatus = reconciler.ensureAppDBStatefulSetOwnershipAll(ctx, mrs, lastAchievedFromAnnotation(t, mrs), zap.S())
				if ownershipStatus.IsOK() {
					require.NoError(t, reconciler.ensureAppDBRoleUser(ctx, mrs, conn))
					require.NoError(t, reconciler.ensureAppDBRoleKeyfile(ctx, mrs, conn))
					require.NoError(t, reconciler.claimAppDBRoleSecrets(ctx, mrs))
				}
			}

			ac, err := omConnectionFactory.GetConnectionFunc(&om.OMContext{GroupName: om.TestGroupName}).ReadAutomationConfig(ctx)
			require.NoError(t, err)

			if tt.role == mdb.RoleAppDB && ownershipStatus.IsOK() {
				_, createdUser := ac.Auth.GetUser(util.OpsManagerMongoDBUserName, util.DefaultUserDatabase)
				require.NotNil(t, createdUser)
				assertAppDBRoleUserRolesAndCreds(t, createdUser)

				passwordSecret, err := reconciler.GetSecret(ctx, kube.ObjectKey(mrs.Namespace, passwordSecretName(mrs)))
				require.NoError(t, err)
				keyfileSecret, err := reconciler.GetSecret(ctx, kube.ObjectKey(mrs.Namespace, keyfileSecretName(mrs)))
				require.NoError(t, err)
				assert.NotEmpty(t, passwordSecret.Data[util.OpsManagerPasswordKey])
				assert.NotEmpty(t, keyfileSecret.Data[constants.AgentKeyfileKey])
				assert.Equal(t, kube.BaseOwnerReference(mrs), passwordSecret.OwnerReferences)
				assert.Equal(t, kube.BaseOwnerReference(mrs), keyfileSecret.OwnerReferences)
			} else {
				_, createdUser := ac.Auth.GetUser(util.OpsManagerMongoDBUserName, util.DefaultUserDatabase)
				assert.Nil(t, createdUser)
			}

			for _, clusterName := range clusters {
				memberSecretClient := reconciler.memberClusterSecretClientsMap[clusterName]
				_, err := memberSecretClient.GetSecret(ctx, kube.ObjectKey(mrs.Namespace, passwordSecretName(mrs)))
				assert.Error(t, err)
				_, err = memberSecretClient.GetSecret(ctx, kube.ObjectKey(mrs.Namespace, keyfileSecretName(mrs)))
				assert.Error(t, err)
			}
		})
	}
}

func TestEnsureAppDBRoleUser_Multi(t *testing.T) {
	ctx := context.Background()
	secretName := func(mrs *mdbmulti.MongoDBMultiCluster) string {
		return fmt.Sprintf("%s-om-password", mrs.Name)
	}

	tests := []struct {
		name             string
		role             string
		setup            func(t *testing.T, mrs *mdbmulti.MongoDBMultiCluster, reconciler *ReconcileMongoDbMultiReplicaSet)
		expectedSecret   bool
		expectedPassword string
	}{
		{
			name:           "fresh start creates password secret and user",
			role:           mdb.RoleAppDB,
			expectedSecret: true,
		},
		{
			name: "forward migration reuses existing password verbatim",
			role: mdb.RoleAppDB,
			setup: func(t *testing.T, mrs *mdbmulti.MongoDBMultiCluster, reconciler *ReconcileMongoDbMultiReplicaSet) {
				require.NoError(t, reconciler.CreateSecret(ctx, corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: secretName(mrs), Namespace: mrs.Namespace},
					Data:       map[string][]byte{util.OpsManagerPasswordKey: []byte("pre-existing-password")},
				}))
			},
			expectedSecret:   true,
			expectedPassword: "pre-existing-password",
		},
		{
			name:           "non-AppDB is a no-op",
			role:           "",
			expectedSecret: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mrs, reconciler, _, omConnectionFactory := newMultiClusterGateFixture(tt.role)
			conn := omConnectionFactory.GetConnectionFunc(&om.OMContext{GroupName: om.TestGroupName})
			if tt.setup != nil {
				tt.setup(t, mrs, reconciler)
			}

			err := reconciler.ensureAppDBRoleUser(ctx, mrs, conn)
			require.NoError(t, err)

			passwordSecret, err := reconciler.GetSecret(ctx, kube.ObjectKey(mrs.Namespace, secretName(mrs)))
			if tt.expectedSecret {
				require.NoError(t, err)
				if tt.expectedPassword != "" {
					assert.Equal(t, tt.expectedPassword, string(passwordSecret.Data[util.OpsManagerPasswordKey]))
				} else {
					assert.NotEmpty(t, passwordSecret.Data[util.OpsManagerPasswordKey])
				}
			} else {
				assert.Error(t, err)
			}

			ac, err := conn.ReadAutomationConfig(ctx)
			require.NoError(t, err)
			if tt.role == mdb.RoleAppDB {
				_, createdUser := ac.Auth.GetUser(util.OpsManagerMongoDBUserName, util.DefaultUserDatabase)
				require.NotNil(t, createdUser)
				assert.Equal(t, util.OpsManagerMongoDBUserName, createdUser.Username)
				assertAppDBRoleUserRolesAndCreds(t, createdUser)
			} else {
				assert.Len(t, ac.Auth.Users, 0)
			}
		})
	}
}

// specsAreEqual compares two different MongoDBMultiSpec instances and returns true if they are equal.
// the specs need to be marshaled and bytes compared as this ensures that empty slices are converted to nil
// ones and gives an accurate comparison.
// We are unable to use reflect.DeepEqual for this comparision as when deserialization happens,
// some fields on spec2 are nil, while spec1 are empty collections. By converting both to bytes
// we can ensure they are equivalent for our purposes.
func newMultiReplicaSetStateStoreForTest(c client.Client, mrs *mdbmulti.MongoDBMultiCluster) *StateStore[MultiReplicaSetDeploymentState] {
	return NewStateStoreWithNameSuffix[MultiReplicaSetDeploymentState](mrs, nil, kubernetesClient.NewClient(c), multiReplicaSetStateNameSuffix)
}

func readMultiReplicaSetDeploymentState(ctx context.Context, t *testing.T, c client.Client, mrs *mdbmulti.MongoDBMultiCluster) *MultiReplicaSetDeploymentState {
	state, err := newMultiReplicaSetStateStoreForTest(c, mrs).ReadState(ctx)
	require.NoError(t, err)
	return state
}

func writeMultiReplicaSetDeploymentState(ctx context.Context, t *testing.T, c client.Client, mrs *mdbmulti.MongoDBMultiCluster, state *MultiReplicaSetDeploymentState) {
	require.NoError(t, newMultiReplicaSetStateStoreForTest(c, mrs).WriteState(ctx, state, zap.S()))
}

func setMembers(mrs *mdbmulti.MongoDBMultiCluster, members ...int) {
	for i, m := range members {
		mrs.Spec.ClusterSpecList[i].Members = m
	}
}

func membersOf(spec *mdbmulti.MongoDBMultiSpec) []int {
	members := make([]int, 0)
	for _, item := range spec.ClusterSpecList {
		members = append(members, item.Members)
	}
	return members
}

// legacyStateAnnotations returns the annotations an operator without the state ConfigMap leaves on the resource.
func legacyStateAnnotations(t *testing.T, mrs *mdbmulti.MongoDBMultiCluster, achievedMembers []int, mapping map[string]int, memberIds map[string]int, roles []string) map[string]string {
	achieved := mrs.Spec
	achieved.ClusterSpecList = slices.Clone(mrs.Spec.ClusterSpecList)
	for i, m := range achievedMembers {
		achieved.ClusterSpecList[i].Members = m
	}
	specBytes, err := json.Marshal(achieved)
	require.NoError(t, err)
	mappingBytes, err := json.Marshal(mapping)
	require.NoError(t, err)
	idsBytes, err := json.Marshal(map[string]map[string]int{mrs.Name: memberIds})
	require.NoError(t, err)
	rolesBytes, err := json.Marshal(roles)
	require.NoError(t, err)
	return map[string]string{
		util.LastAchievedSpec:          string(specBytes),
		mdbmulti.LastClusterNumMapping: string(mappingBytes),
		util.LastAchievedRsMemberIds:   string(idsBytes),
		util.LastConfiguredRoles:       string(rolesBytes),
	}
}

func stateConfigMapExists(ctx context.Context, c client.Client, mrs *mdbmulti.MongoDBMultiCluster) bool {
	cm := corev1.ConfigMap{}
	err := c.Get(ctx, kube.ObjectKey(mrs.Namespace, mrs.Name + "-mdbmc-state"), &cm)
	return !apiErrors.IsNotFound(err)
}

func assertStateConfigMapOwnedBy(t *testing.T, cm corev1.ConfigMap, mrs *mdbmulti.MongoDBMultiCluster) {
	require.NotEmpty(t, mrs.UID)
	require.Len(t, cm.OwnerReferences, 1)
	ref := cm.OwnerReferences[0]
	assert.Equal(t, "MongoDBMultiCluster", ref.Kind)
	assert.Equal(t, mrs.Name, ref.Name)
	assert.Equal(t, mrs.UID, ref.UID)
	require.NotNil(t, ref.Controller)
	assert.True(t, *ref.Controller)
	require.NotNil(t, ref.BlockOwnerDeletion)
	assert.True(t, *ref.BlockOwnerDeletion)
}

func reconcileOnce(ctx context.Context, t *testing.T, reconciler reconcile.Reconciler, c client.Client, mrs *mdbmulti.MongoDBMultiCluster) reconcile.Result {
	require.NoError(t, c.Update(ctx, mrs))
	result, err := reconciler.Reconcile(ctx, requestFromObject(mrs))
	require.NoError(t, err)
	require.NoError(t, c.Get(ctx, kube.ObjectKeyFromApiObject(mrs), mrs))
	return result
}

func TestMultiReplicaSetMigrateToNewDeploymentState(t *testing.T) {
	mrs := mdbmulti.DefaultMultiReplicaSetBuilder().SetClusterSpecList(clusters).Build()
	setMembers(mrs, 1, 2, 3)
	mapping := map[string]int{clusters[0]: 2, clusters[1]: 0, clusters[2]: 1}
	ids := map[string]int{"temple-0-0": 4, "temple-1-0": 5}
	mrs.Annotations = legacyStateAnnotations(t, mrs, []int{1, 2, 3}, mapping, ids, []string{"a@admin"})
	mrs.Annotations["unrelated"] = "kept"
	mrs.Status.FeatureCompatibilityVersion = "6.0"

	state, err := migrateToNewDeploymentState(mrs)
	require.NoError(t, err)

	assert.Equal(t, mapping, state.ClusterMapping)
	assert.Equal(t, ids, state.LastAchievedRsMemberIds)
	assert.Equal(t, []string{"a@admin"}, state.LastConfiguredRoles)
	assert.Equal(t, "6.0", state.LastAppliedFCV)
	assert.Equal(t, []int{1, 2, 3}, membersOf(state.LastAchievedSpec))
}

func TestMultiReplicaSetMigrateToNewDeploymentState_FreshDeploymentIsEmpty(t *testing.T) {
	mrs := mdbmulti.DefaultMultiReplicaSetBuilder().SetClusterSpecList(clusters).Build()

	state, err := migrateToNewDeploymentState(mrs)
	require.NoError(t, err)

	assert.Nil(t, state.LastAchievedSpec)
	assert.Empty(t, state.ClusterMapping)
	assert.Empty(t, state.LastAchievedRsMemberIds)
	assert.Empty(t, state.LastConfiguredRoles)
	assert.Empty(t, state.LastAppliedFCV)
}

func TestMultiReplicaSetStateIsMigratedFromAnnotations(t *testing.T) {
	ctx := context.Background()
	role := mdb.MongoDBRole{Role: "embedded-role", Db: "admin", Roles: []mdb.InheritedRole{{Db: "admin", Role: "read"}}}
	mrs := mdbmulti.DefaultMultiReplicaSetBuilder().SetClusterSpecList(clusters).SetRoles([]mdb.MongoDBRole{role}).Build()
	mrs.UID = types.UID(uuid.NewString())
	setMembers(mrs, 1, 1, 1)
	mapping := map[string]int{clusters[0]: 2, clusters[1]: 0, clusters[2]: 1}
	ids := map[string]int{"temple-2-0": 7, "temple-0-0": 8, "temple-1-0": 9}
	mrs.Annotations = legacyStateAnnotations(t, mrs, []int{1, 1, 1}, mapping, ids, []string{"embedded-role@admin"})
	mrs.Annotations["unrelated"] = "kept"
	reconciler, c, _, omConnectionFactory := defaultMultiReplicaSetReconciler(ctx, nil, "", "", mrs, architectures.NonStatic)

	checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, c, false)

	state := readMultiReplicaSetDeploymentState(ctx, t, c, mrs)
	assert.Equal(t, mapping, state.ClusterMapping)
	assert.Equal(t, ids, state.LastAchievedRsMemberIds)
	assert.Equal(t, []string{"embedded-role@admin"}, state.LastConfiguredRoles)
	assert.Equal(t, []int{1, 1, 1}, membersOf(state.LastAchievedSpec))
	cm := corev1.ConfigMap{}
	require.NoError(t, c.Get(ctx, kube.ObjectKey(mrs.Namespace, mrs.Name+"-mdbmc-state"), &cm))
	assertStateConfigMapOwnedBy(t, cm, mrs)
	dep, err := omConnectionFactory.GetConnection().ReadDeployment(ctx)
	require.NoError(t, err)
	assertMemberNameAndId(t, dep.GetReplicaSets()[0].Members(), "temple-2-0", 7)

	assert.Equal(t, "kept", mrs.Annotations["unrelated"])
	annotationSpec, err := mrs.ReadLastAchievedSpec()
	require.NoError(t, err)
	areEqual, err := specsAreEqual(*annotationSpec, *state.LastAchievedSpec)
	require.NoError(t, err)
	assert.True(t, areEqual)
	assert.Equal(t, mapping, getClusterNumMapping(ctx, t, c, mrs))
	annotationIds := map[string]map[string]int{}
	require.NoError(t, json.Unmarshal([]byte(mrs.Annotations[util.LastAchievedRsMemberIds]), &annotationIds))
	assert.Equal(t, state.LastAchievedRsMemberIds, annotationIds[mrs.Name])
	assert.JSONEq(t, `["embedded-role@admin"]`, mrs.Annotations[util.LastConfiguredRoles])
}

func TestMultiReplicaSetStateMigrationKeepsSteppingWhenScaleIsInProgress(t *testing.T) {
	ctx := context.Background()
	mrs := mdbmulti.DefaultMultiReplicaSetBuilder().SetClusterSpecList(clusters).Build()
	setMembers(mrs, 3, 3, 3)
	mrs.Annotations = legacyStateAnnotations(t, mrs, []int{1, 1, 1}, map[string]int{clusters[0]: 0, clusters[1]: 1, clusters[2]: 2}, nil, nil)
	reconciler, c, _, _ := defaultMultiReplicaSetReconciler(ctx, nil, "", "", mrs, architectures.NonStatic)

	checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, c, true)
	assert.Equal(t, []int{2, 1, 1}, membersOf(readMultiReplicaSetDeploymentState(ctx, t, c, mrs).LastAchievedSpec))

	checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, c, true)
	assert.Equal(t, []int{3, 1, 1}, membersOf(readMultiReplicaSetDeploymentState(ctx, t, c, mrs).LastAchievedSpec))
}

func TestMultiReplicaSetFreshDeploymentCreatesStateInDesiredOrder(t *testing.T) {
	ctx := context.Background()
	mrs := mdbmulti.DefaultMultiReplicaSetBuilder().SetClusterSpecList(clusters).Build()
	mrs.UID = types.UID(uuid.NewString())
	mrs.Spec.ClusterSpecList[0], mrs.Spec.ClusterSpecList[2] = mrs.Spec.ClusterSpecList[2], mrs.Spec.ClusterSpecList[0]
	reconciler, c, _, _ := defaultMultiReplicaSetReconciler(ctx, nil, "", "", mrs, architectures.NonStatic)
	require.False(t, stateConfigMapExists(ctx, c, mrs))

	checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, c, false)

	state := readMultiReplicaSetDeploymentState(ctx, t, c, mrs)
	assert.Equal(t, map[string]int{clusters[2]: 0, clusters[1]: 1, clusters[0]: 2}, state.ClusterMapping)
	cm := corev1.ConfigMap{}
	require.NoError(t, c.Get(ctx, kube.ObjectKey(mrs.Namespace, mrs.Name + "-mdbmc-state"), &cm))
	assert.Equal(t, mrs.GetOwnerLabels(), cm.Labels)
	assertStateConfigMapOwnedBy(t, cm, mrs)
}

func TestMultiReplicaSetStateConfigMapIsRecreatedWithoutChangesOnRunningDeployment(t *testing.T) {
	ctx := context.Background()
	mrs := mdbmulti.DefaultMultiReplicaSetBuilder().SetClusterSpecList(clusters).Build()
	mrs.UID = types.UID(uuid.NewString())
	setMembers(mrs, 1, 1, 1)
	// Cluster indexes end up as {clusters[2]: 0, clusters[0]: 1, clusters[1]: 2}: neither spec order nor 0/1/2 by name.
	mrs.Spec.ClusterSpecList = mdb.ClusterSpecList{mrs.Spec.ClusterSpecList[2], mrs.Spec.ClusterSpecList[0]}
	reconciler, c, memberClusters, omConnectionFactory := defaultMultiReplicaSetReconciler(ctx, nil, "", "", mrs, architectures.NonStatic)
	checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, c, false)
	mrs.Spec.ClusterSpecList = append(mrs.Spec.ClusterSpecList, mdb.ClusterSpecItem{ClusterName: clusters[1], Members: 1})
	checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, c, false)
	require.Equal(t, map[string]int{clusters[2]: 0, clusters[0]: 1, clusters[1]: 2}, readMultiReplicaSetDeploymentState(ctx, t, c, mrs).ClusterMapping)
	// The spec order differs from the index order, so indexes can't be rebuilt from the spec.
	mrs.Spec.ClusterSpecList = mdb.ClusterSpecList{{ClusterName: clusters[0], Members: 1}, {ClusterName: clusters[1], Members: 1}, {ClusterName: clusters[2], Members: 1}}
	checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, c, false)
	require.Equal(t, status.PhaseRunning, mrs.Status.Phase)

	stateKey := kube.ObjectKey(mrs.Namespace, mrs.Name+"-mdbmc-state")
	stateBefore := corev1.ConfigMap{}
	require.NoError(t, c.Get(ctx, stateKey, &stateBefore))
	stsBefore := readStatefulSets(ctx, mrs, memberClusters)
	require.Len(t, stsBefore, 3)
	mockedOm := omConnectionFactory.GetConnection().(*om.MockedOmConnection)
	deploymentBefore, err := mockedOm.ReadDeployment(ctx)
	require.NoError(t, err)
	deploymentBeforeBytes, err := json.Marshal(deploymentBefore)
	require.NoError(t, err)

	// An operator without the state ConfigMap only writes the legacy annotations, which are still on the resource.
	require.NoError(t, c.Delete(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: stateKey.Name, Namespace: stateKey.Namespace}}))
	mockedOm.CleanHistory()

	checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, c, false)

	stateAfter := corev1.ConfigMap{}
	require.NoError(t, c.Get(ctx, stateKey, &stateAfter))
	assert.Equal(t, stateBefore.Data, stateAfter.Data)
	assert.Equal(t, stateBefore.Labels, stateAfter.Labels)
	assertStateConfigMapOwnedBy(t, stateAfter, mrs)

	stsAfter := readStatefulSets(ctx, mrs, memberClusters)
	require.Len(t, stsAfter, len(stsBefore))
	for clusterName, before := range stsBefore {
		assert.Equal(t, before.Spec, stsAfter[clusterName].Spec, "StatefulSet spec changed in %s", clusterName)
	}

	deploymentAfter, err := mockedOm.ReadDeployment(ctx)
	require.NoError(t, err)
	deploymentAfterBytes, err := json.Marshal(deploymentAfter)
	require.NoError(t, err)
	// The mocked ReadUpdateDeployment mutates in place and counts every call as a request, unlike the HTTP client that skips an unchanged PUT, so deployment equality is the proof that nothing new was pushed.
	assert.JSONEq(t, string(deploymentBeforeBytes), string(deploymentAfterBytes))
	mockedOm.CheckOperationsDidntHappen(t, reflect.ValueOf(mockedOm.UpdateDeployment), reflect.ValueOf(mockedOm.UpdateAutomationConfig))
}

func TestMultiReplicaSetStateIsUsedWhenAnnotationsAreStripped(t *testing.T) {
	ctx := context.Background()
	mrs := mdbmulti.DefaultMultiReplicaSetBuilder().SetClusterSpecList(clusters).Build()
	setMembers(mrs, 1, 1, 1)
	mrs.Spec.ClusterSpecList[0], mrs.Spec.ClusterSpecList[2] = mrs.Spec.ClusterSpecList[2], mrs.Spec.ClusterSpecList[0]
	reconciler, c, members, _ := defaultMultiReplicaSetReconciler(ctx, nil, "", "", mrs, architectures.NonStatic)
	checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, c, false)
	mapping := map[string]int{clusters[2]: 0, clusters[1]: 1, clusters[0]: 2}
	require.Equal(t, mapping, readMultiReplicaSetDeploymentState(ctx, t, c, mrs).ClusterMapping)

	mrs.SetAnnotations(nil)
	mrs.Spec.ClusterSpecList[0], mrs.Spec.ClusterSpecList[2] = mrs.Spec.ClusterSpecList[2], mrs.Spec.ClusterSpecList[0]
	checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, c, false)

	assert.Equal(t, mapping, readMultiReplicaSetDeploymentState(ctx, t, c, mrs).ClusterMapping)
	for clusterName, index := range mapping {
		stsList := appsv1.StatefulSetList{}
		require.NoError(t, members[clusterName].List(ctx, &stsList))
		require.Len(t, stsList.Items, 1)
		assert.Equal(t, fmt.Sprintf("%s-%d", mrs.Name, index), stsList.Items[0].Name)
	}
	assert.Equal(t, mapping, getClusterNumMapping(ctx, t, c, mrs))
}

func TestMultiReplicaSetCorruptStateFailsWithoutResettingIt(t *testing.T) {
	ctx := context.Background()
	mrs := mdbmulti.DefaultMultiReplicaSetBuilder().SetClusterSpecList(clusters).Build()
	reconciler, c, _, _ := defaultMultiReplicaSetReconciler(ctx, nil, "", "", mrs, architectures.NonStatic)
	corrupt := "{not json"
	require.NoError(t, configmap.CreateOrUpdate(ctx, c, configmap.Builder().
		SetName(mrs.Name + "-mdbmc-state").
		SetNamespace(mrs.Namespace).
		SetLabels(mrs.GetOwnerLabels()).
		SetData(map[string]string{"state": corrupt}).
		Build()))

	reconcileOnce(ctx, t, reconciler, c, mrs)

	assert.Equal(t, status.PhaseFailed, mrs.Status.Phase)
	assert.Contains(t, mrs.Status.Message, "cannot unmarshal deployment state")
	cm := corev1.ConfigMap{}
	require.NoError(t, c.Get(ctx, kube.ObjectKey(mrs.Namespace, mrs.Name + "-mdbmc-state"), &cm))
	assert.Equal(t, corrupt, cm.Data["state"])
}

func TestMultiReplicaSetStateConfigMapOfAnotherOwnerIsRejected(t *testing.T) {
	ctx := context.Background()
	mrs := mdbmulti.DefaultMultiReplicaSetBuilder().SetClusterSpecList(clusters).Build()
	reconciler, c, _, _ := defaultMultiReplicaSetReconciler(ctx, nil, "", "", mrs, architectures.NonStatic)
	require.NoError(t, configmap.CreateOrUpdate(ctx, c, configmap.Builder().
		SetName(mrs.Name + "-mdbmc-state").
		SetNamespace(mrs.Namespace).
		SetLabels(map[string]string{util.MongoDBResourceOwnerLabel: mrs.Name}).
		SetData(map[string]string{"state": "{}"}).
		Build()))

	reconcileOnce(ctx, t, reconciler, c, mrs)

	assert.Equal(t, status.PhaseFailed, mrs.Status.Phase)
	assert.Contains(t, mrs.Status.Message, "is not owned by the MongoDBMultiCluster")
	_, err := ReadMultiReplicaSetClusterMapping(ctx, kubernetesClient.NewClient(c), mrs)
	assert.ErrorContains(t, err, "is not owned by the MongoDBMultiCluster")
}

func TestMultiReplicaSetStaysPendingWhenNextScalingStepIsTheDesiredOne(t *testing.T) {
	ctx := context.Background()
	mrs := mdbmulti.DefaultMultiReplicaSetBuilder().SetClusterSpecList(clusters).Build()
	setMembers(mrs, 1, 1, 1)
	reconciler, c, _, _ := defaultMultiReplicaSetReconciler(ctx, nil, "", "", mrs, architectures.NonStatic)
	checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, c, false)

	mrs.Spec.ClusterSpecList[0].Members = 3

	// This reconcile achieves 2-1-1. The next step, 3-1-1, is the desired one, but it has not been achieved yet.
	checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, c, true)
	assert.Equal(t, status.PhasePending, mrs.Status.Phase)
	assert.Equal(t, []int{2, 1, 1}, membersOf(readMultiReplicaSetDeploymentState(ctx, t, c, mrs).LastAchievedSpec))

	checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, c, false)
	assert.Equal(t, status.PhaseRunning, mrs.Status.Phase)
	assert.Equal(t, []int{3, 1, 1}, membersOf(readMultiReplicaSetDeploymentState(ctx, t, c, mrs).LastAchievedSpec))
}

func TestMultiReplicaSetClusterIndexIsPersistedOnFailureAndNotReused(t *testing.T) {
	ctx := context.Background()
	mrs := mdbmulti.DefaultMultiReplicaSetBuilder().SetClusterSpecList(clusters).Build()
	setMembers(mrs, 1, 1, 1)
	mrs.Spec.ClusterSpecList = mrs.Spec.ClusterSpecList[:2]
	reconciler, c, _, omConnectionFactory := defaultMultiReplicaSetReconciler(ctx, nil, "", "", mrs, architectures.NonStatic)
	checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, c, false)

	mrs.Spec.ClusterSpecList = append(mrs.Spec.ClusterSpecList, mdb.ClusterSpecItem{ClusterName: clusters[2], Members: 1})
	omConnectionFactory.GetConnection().(*om.MockedOmConnection).ReadUpdateDeploymentError = fmt.Errorf("Ops Manager is down")
	reconcileOnce(ctx, t, reconciler, c, mrs)

	assert.Equal(t, status.PhaseFailed, mrs.Status.Phase)
	state := readMultiReplicaSetDeploymentState(ctx, t, c, mrs)
	assert.Equal(t, 2, state.ClusterMapping[clusters[2]])
	assert.Len(t, state.LastAchievedSpec.ClusterSpecList, 2, "the achieved spec advances only on success")

	omConnectionFactory.GetConnection().(*om.MockedOmConnection).ReadUpdateDeploymentError = nil
	checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, c, false)
	mrs.Spec.ClusterSpecList = slices.DeleteFunc(slices.Clone(mrs.Spec.ClusterSpecList), func(item mdb.ClusterSpecItem) bool { return item.ClusterName == clusters[1] })
	checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, c, false)

	// the index of the removed cluster is kept, so a new cluster does not take it
	newCluster := "api4.kube.com"
	withNewCluster := mrs.DeepCopy()
	withNewCluster.Spec.ClusterSpecList = append(withNewCluster.Spec.ClusterSpecList, mdb.ClusterSpecItem{ClusterName: newCluster, Members: 1})
	reconcileState, err := initializeMultiReplicaSetStateStore(ctx, kubernetesClient.NewClient(c), withNewCluster, false, zap.S())
	require.NoError(t, err)
	assert.Equal(t, map[string]int{clusters[0]: 0, clusters[1]: 1, clusters[2]: 2, newCluster: 3}, reconcileState.deployment.ClusterMapping)
	assert.Equal(t, 3, readMultiReplicaSetDeploymentState(ctx, t, c, mrs).ClusterMapping[newCluster])
}

func TestMultiReplicaSetMemberIdsComeFromState(t *testing.T) {
	ctx := context.Background()
	mrs := mdbmulti.DefaultMultiReplicaSetBuilder().SetClusterSpecList(clusters).Build()
	setMembers(mrs, 1, 1, 1)
	reconciler, c, _, omConnectionFactory := defaultMultiReplicaSetReconciler(ctx, nil, "", "", mrs, architectures.NonStatic)
	ids := map[string]int{"temple-0-0": 7, "temple-1-0": 8, "temple-2-0": 9}
	state := NewMultiReplicaSetDeploymentState()
	state.LastAchievedRsMemberIds = ids
	writeMultiReplicaSetDeploymentState(ctx, t, c, mrs, state)

	checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, c, false)

	dep, err := omConnectionFactory.GetConnection().ReadDeployment(ctx)
	require.NoError(t, err)
	members := dep.GetReplicaSets()[0].Members()
	assertMemberNameAndId(t, members, "temple-0-0", 7)
	assertMemberNameAndId(t, members, "temple-1-0", 8)
	assertMemberNameAndId(t, members, "temple-2-0", 9)
	assert.Equal(t, ids, readMultiReplicaSetDeploymentState(ctx, t, c, mrs).LastAchievedRsMemberIds)
}

func TestMultiReplicaSetRemovedRoleIsRemovedBasedOnState(t *testing.T) {
	ctx := context.Background()
	role := mdb.MongoDBRole{Role: "embedded-role", Db: "admin", Roles: []mdb.InheritedRole{{Db: "admin", Role: "read"}}}
	mrs := mdbmulti.DefaultMultiReplicaSetBuilder().SetClusterSpecList(clusters).SetRoles([]mdb.MongoDBRole{role}).Build()
	setMembers(mrs, 1, 1, 1)
	reconciler, c, _, omConnectionFactory := defaultMultiReplicaSetReconciler(ctx, nil, "", "", mrs, architectures.NonStatic)
	checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, c, false)
	require.Len(t, omConnectionFactory.GetConnection().(*om.MockedOmConnection).GetRoles(), 1)

	delete(mrs.Annotations, util.LastConfiguredRoles)
	mrs.GetSecurity().Roles = []mdb.MongoDBRole{}
	checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, c, false)

	assert.Empty(t, omConnectionFactory.GetConnection().(*om.MockedOmConnection).GetRoles())
	assert.Empty(t, readMultiReplicaSetDeploymentState(ctx, t, c, mrs).LastConfiguredRoles)
}

func TestMultiReplicaSetDeletionDoesNotCreateState(t *testing.T) {
	ctx := context.Background()
	mrs := mdbmulti.DefaultMultiReplicaSetBuilder().SetClusterSpecList(clusters).Build()
	reconciler, c, _, _ := defaultMultiReplicaSetReconciler(ctx, nil, "", "", mrs, architectures.NonStatic)

	_ = reconciler.OnDelete(ctx, mrs, zap.S())

	assert.False(t, stateConfigMapExists(ctx, c, mrs))
}

func TestMultiReplicaSetDeletionUsesClustersFromState(t *testing.T) {
	ctx := context.Background()
	mrs := mdbmulti.DefaultMultiReplicaSetBuilder().SetClusterSpecList(clusters).Build()
	setMembers(mrs, 1, 1, 1)
	reconciler, c, members, _ := defaultMultiReplicaSetReconciler(ctx, nil, "", "", mrs, architectures.NonStatic)
	checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, c, false)
	removedStsName := kube.ObjectKey(mrs.Namespace, fmt.Sprintf("%s-%d", mrs.Name, 2))
	require.NoError(t, members[clusters[2]].Get(ctx, removedStsName, &appsv1.StatefulSet{}))

	// the cluster is removed from the spec but not yet reconciled, and the legacy annotations are gone
	mrs.Spec.ClusterSpecList = mrs.Spec.ClusterSpecList[:2]
	mrs.SetAnnotations(nil)
	require.NoError(t, c.Update(ctx, mrs))
	stateBefore := readMultiReplicaSetDeploymentState(ctx, t, c, mrs)

	require.NoError(t, reconciler.OnDelete(ctx, mrs, zap.S()))

	err := members[clusters[2]].Get(ctx, removedStsName, &appsv1.StatefulSet{})
	assert.True(t, apiErrors.IsNotFound(err), "the StatefulSet of the removed cluster must be deleted, got: %v", err)
	assert.Equal(t, stateBefore, readMultiReplicaSetDeploymentState(ctx, t, c, mrs))
}

func TestMultiReplicaSetStateAdoptsNewerAnnotations(t *testing.T) {
	ctx := context.Background()
	mrs := mdbmulti.DefaultMultiReplicaSetBuilder().SetClusterSpecList(clusters).Build()
	setMembers(mrs, 1, 1, 1)
	reconciler, c, _, _ := defaultMultiReplicaSetReconciler(ctx, nil, "", "", mrs, architectures.NonStatic)
	checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, c, false)

	// an older operator scaled the deployment and only updated the annotations
	setMembers(mrs, 2, 2, 2)
	newer := legacyStateAnnotations(t, mrs, []int{2, 2, 2}, map[string]int{clusters[0]: 0, clusters[1]: 1, clusters[2]: 2}, nil, nil)
	mrs.Annotations[util.LastAchievedSpec] = newer[util.LastAchievedSpec]

	// the annotation says 2-2-2 was achieved, so nothing is left to do. Following the ConfigMap, the resource would still be at 1-1-1.
	checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, c, false)

	assert.Equal(t, []int{2, 2, 2}, membersOf(readMultiReplicaSetDeploymentState(ctx, t, c, mrs).LastAchievedSpec))
}

func TestAdoptAnnotationStateIfNewer(t *testing.T) {
	newMrs := func() *mdbmulti.MongoDBMultiCluster {
		mrs := mdbmulti.DefaultMultiReplicaSetBuilder().SetClusterSpecList(clusters).Build()
		setMembers(mrs, 1, 1, 1)
		return mrs
	}
	newState := func(mrs *mdbmulti.MongoDBMultiCluster) *MultiReplicaSetDeploymentState {
		state := NewMultiReplicaSetDeploymentState()
		// like the state read from the ConfigMap, the spec went through JSON
		specBytes, err := json.Marshal(mrs.Spec)
		require.NoError(t, err)
		state.LastAchievedSpec = &mdbmulti.MongoDBMultiSpec{}
		require.NoError(t, json.Unmarshal(specBytes, state.LastAchievedSpec))
		state.ClusterMapping = map[string]int{clusters[0]: 0, clusters[1]: 1, clusters[2]: 2}
		return state
	}

	t.Run("annotation absent trusts the state", func(t *testing.T) {
		mrs := newMrs()
		state := newState(mrs)

		adopted, err := adoptAnnotationStateIfNewer(mrs, state)

		require.NoError(t, err)
		assert.False(t, adopted)
		assert.Equal(t, []int{1, 1, 1}, membersOf(state.LastAchievedSpec))
	})

	t.Run("annotation equal up to serialization is not adopted", func(t *testing.T) {
		mrs := newMrs()
		state := newState(mrs)
		specBytes, err := json.Marshal(mrs.Spec)
		require.NoError(t, err)
		asMap := map[string]any{}
		require.NoError(t, json.Unmarshal(specBytes, &asMap))
		indented, err := json.MarshalIndent(asMap, "", "  ")
		require.NoError(t, err)
		mrs.Annotations = map[string]string{util.LastAchievedSpec: string(indented), mdbmulti.LastClusterNumMapping: `{"other":9}`}

		adopted, err := adoptAnnotationStateIfNewer(mrs, state)

		require.NoError(t, err)
		assert.False(t, adopted)
		assert.Equal(t, 2, state.ClusterMapping[clusters[2]])
		assert.NotContains(t, state.ClusterMapping, "other")
	})

	t.Run("a different annotation is adopted and the mapping merged", func(t *testing.T) {
		mrs := newMrs()
		state := newState(mrs)
		state.ClusterMapping["reserved-free-index"] = 4
		state.ClusterMapping["reserved-colliding-index"] = 3
		state.LastAppliedFCV = "7.0"
		mrs.Annotations = legacyStateAnnotations(t, mrs, []int{2, 2, 2},
			map[string]int{clusters[0]: 0, clusters[1]: 1, clusters[2]: 2, "added-by-old-operator": 3},
			map[string]int{"temple-0-0": 1}, []string{"r@admin"})

		adopted, err := adoptAnnotationStateIfNewer(mrs, state)

		require.NoError(t, err)
		assert.True(t, adopted)
		assert.Equal(t, []int{2, 2, 2}, membersOf(state.LastAchievedSpec))
		assert.Equal(t, map[string]int{clusters[0]: 0, clusters[1]: 1, clusters[2]: 2, "added-by-old-operator": 3, "reserved-free-index": 4}, state.ClusterMapping)
		assert.Equal(t, map[string]int{"temple-0-0": 1}, state.LastAchievedRsMemberIds)
		assert.Equal(t, []string{"r@admin"}, state.LastConfiguredRoles)
		assert.Equal(t, "7.0", state.LastAppliedFCV)
	})

	t.Run("the status FCV wins over the state FCV on adoption", func(t *testing.T) {
		mrs := newMrs()
		state := newState(mrs)
		state.LastAppliedFCV = "7.0"
		mrs.Status.FeatureCompatibilityVersion = "8.0"
		mrs.Annotations = legacyStateAnnotations(t, mrs, []int{2, 2, 2}, map[string]int{clusters[0]: 0, clusters[1]: 1, clusters[2]: 2}, nil, nil)

		adopted, err := adoptAnnotationStateIfNewer(mrs, state)

		require.NoError(t, err)
		assert.True(t, adopted)
		assert.Equal(t, "8.0", state.LastAppliedFCV)
	})
}

func TestMultiReplicaSetFCVFromStatusAfterDowngradeAdoption(t *testing.T) {
	ctx := context.Background()
	mrs := mdbmulti.DefaultMultiReplicaSetBuilder().SetClusterSpecList(clusters).SetVersion("8.0.0").Build()
	setMembers(mrs, 1, 1, 1)
	reconciler, c, _, omConnectionFactory := defaultMultiReplicaSetReconciler(ctx, nil, "", "", mrs, architectures.NonStatic)
	checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, c, false)

	// an older operator raised the FCV and advanced the annotations only
	state := readMultiReplicaSetDeploymentState(ctx, t, c, mrs)
	state.LastAppliedFCV = "7.0"
	require.NoError(t, newMultiReplicaSetStateStoreForTest(c, mrs).WriteState(ctx, state, zap.S()))
	setMembers(mrs, 2, 2, 2)
	newer := legacyStateAnnotations(t, mrs, []int{2, 2, 2}, state.ClusterMapping, nil, nil)
	mrs.Annotations[util.LastAchievedSpec] = newer[util.LastAchievedSpec]
	mrs.Status.FeatureCompatibilityVersion = "8.0"
	require.NoError(t, c.Update(ctx, mrs))
	require.NoError(t, c.Status().Update(ctx, mrs))

	_, err := initializeMultiReplicaSetStateStore(ctx, kubernetesClient.NewClient(c), mrs, false, zap.S())
	require.NoError(t, err)
	assert.Equal(t, "8.0", readMultiReplicaSetDeploymentState(ctx, t, c, mrs).LastAppliedFCV)

	checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, c, false)
	assertProcessesFCV(ctx, t, omConnectionFactory, "8.0")
}

func TestMultiReplicaSetAppDBStateConfigMapDoesNotCollide(t *testing.T) {
	ctx := context.Background()
	mrs := mdbmulti.DefaultMultiReplicaSetBuilder().SetName("test-om-db").SetClusterSpecList(clusters).Build()
	reconciler, c, _, _ := defaultMultiReplicaSetReconciler(ctx, nil, "", "", mrs, architectures.NonStatic)
	appDBState := configmap.Builder().
		SetName(mrs.Name + "-state").
		SetNamespace(mrs.Namespace).
		SetLabels(map[string]string{util.MongoDBResourceOwnerLabel: "test-om"}).
		SetData(map[string]string{"state": `{"clusterMapping":{"appdb-cluster":0}}`}).
		Build()
	require.NoError(t, configmap.CreateOrUpdate(ctx, c, appDBState))

	checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, c, false)
	mapping, err := ReadMultiReplicaSetClusterMapping(ctx, kubernetesClient.NewClient(c), mrs)

	require.NoError(t, err)
	assert.Len(t, mapping, len(clusters))
	got := corev1.ConfigMap{}
	require.NoError(t, c.Get(ctx, kube.ObjectKey(mrs.Namespace, mrs.Name+"-state"), &got))
	assert.Equal(t, appDBState.Labels, got.Labels)
	assert.Equal(t, appDBState.Data, got.Data)
}

func TestMultiReplicaSetDeletionWithUnreadableStateFallsBackToAnnotations(t *testing.T) {
	foreignOwner := map[string]string{util.MongoDBResourceOwnerLabel: "other"}
	for name, tc := range map[string]struct {
		labels func(mrs *mdbmulti.MongoDBMultiCluster) map[string]string
		data   string
	}{
		"corrupt state":       {labels: func(mrs *mdbmulti.MongoDBMultiCluster) map[string]string { return mrs.GetOwnerLabels() }, data: "{not json"},
		"foreign owner label": {labels: func(*mdbmulti.MongoDBMultiCluster) map[string]string { return foreignOwner }, data: "{}"},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			mrs := mdbmulti.DefaultMultiReplicaSetBuilder().SetClusterSpecList(clusters).Build()
			setMembers(mrs, 1, 1, 1)
			reconciler, c, members, _ := defaultMultiReplicaSetReconciler(ctx, nil, "", "", mrs, architectures.NonStatic)
			checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, c, false)
			stsName := kube.ObjectKey(mrs.Namespace, fmt.Sprintf("%s-%d", mrs.Name, 2))
			require.NoError(t, members[clusters[2]].Get(ctx, stsName, &appsv1.StatefulSet{}))
			require.NoError(t, configmap.CreateOrUpdate(ctx, c, configmap.Builder().
				SetName(mrs.Name+"-mdbmc-state").
				SetNamespace(mrs.Namespace).
				SetLabels(tc.labels(mrs)).
				SetData(map[string]string{"state": tc.data}).
				Build()))

			require.NoError(t, reconciler.OnDelete(ctx, mrs, zap.S()), "an unreadable state must not keep the finalizer")

			err := members[clusters[2]].Get(ctx, stsName, &appsv1.StatefulSet{})
			assert.True(t, apiErrors.IsNotFound(err), "cleanup must run against the clusters of the annotations, got: %v", err)
		})
	}
}

func TestMultiReplicaSetFCVComesFromState(t *testing.T) {
	ctx := context.Background()
	mrs := mdbmulti.DefaultMultiReplicaSetBuilder().SetClusterSpecList(clusters).SetVersion("8.0.0").Build()
	setMembers(mrs, 1, 1, 1)
	reconciler, c, _, omConnectionFactory := defaultMultiReplicaSetReconciler(ctx, nil, "", "", mrs, architectures.NonStatic)
	mrs.Status.FeatureCompatibilityVersion = "7.0"
	require.NoError(t, c.Status().Update(ctx, mrs))

	checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, c, false)

	assert.Equal(t, "7.0", readMultiReplicaSetDeploymentState(ctx, t, c, mrs).LastAppliedFCV)
	assertProcessesFCV(ctx, t, omConnectionFactory, "7.0")

	mrs.Status.FeatureCompatibilityVersion = ""
	require.NoError(t, c.Status().Update(ctx, mrs))
	checkMultiReconcileSuccessful(ctx, t, reconciler, mrs, c, false)

	assert.Equal(t, "7.0", readMultiReplicaSetDeploymentState(ctx, t, c, mrs).LastAppliedFCV)
	assertProcessesFCV(ctx, t, omConnectionFactory, "7.0")
}

func assertProcessesFCV(ctx context.Context, t *testing.T, omConnectionFactory *om.CachedOMConnectionFactory, expected string) {
	dep, err := omConnectionFactory.GetConnection().ReadDeployment(ctx)
	require.NoError(t, err)
	require.NotEmpty(t, dep.GetProcesses())
	for _, p := range dep.GetProcesses() {
		assert.Equal(t, expected, p.FeatureCompatibilityVersion())
	}
}

func TestReadMultiReplicaSetClusterMapping(t *testing.T) {
	ctx := context.Background()
	mapping := map[string]int{clusters[0]: 5, clusters[1]: 3, clusters[2]: 8}
	newFixture := func() (*mdbmulti.MongoDBMultiCluster, kubernetesClient.Client) {
		mrs := mdbmulti.DefaultMultiReplicaSetBuilder().SetClusterSpecList(clusters).Build()
		return mrs, kubernetesClient.NewClient(mock.NewEmptyFakeClientBuilder().Build())
	}

	t.Run("reads the ConfigMap", func(t *testing.T) {
		mrs, c := newFixture()
		state := NewMultiReplicaSetDeploymentState()
		state.ClusterMapping = mapping
		writeMultiReplicaSetDeploymentState(ctx, t, c, mrs, state)

		got, err := ReadMultiReplicaSetClusterMapping(ctx, c, mrs)

		require.NoError(t, err)
		assert.Equal(t, mapping, got)
	})

	t.Run("falls back to the annotation without writing", func(t *testing.T) {
		mrs, c := newFixture()
		mrs.Annotations = legacyStateAnnotations(t, mrs, []int{1, 1, 1}, mapping, nil, nil)

		got, err := ReadMultiReplicaSetClusterMapping(ctx, c, mrs)

		require.NoError(t, err)
		assert.Equal(t, mapping, got)
		assert.False(t, stateConfigMapExists(ctx, c, mrs))
	})

	t.Run("returns an empty mapping without any state", func(t *testing.T) {
		mrs, c := newFixture()

		got, err := ReadMultiReplicaSetClusterMapping(ctx, c, mrs)

		require.NoError(t, err)
		assert.Empty(t, got)
		assert.False(t, stateConfigMapExists(ctx, c, mrs))
	})
}

func TestMongoDBUserConnectionStringUsesClusterMappingFromState(t *testing.T) {
	ctx := context.Background()
	mapping := map[string]int{clusters[0]: 5, clusters[1]: 3, clusters[2]: 8}
	mrs := mdbmulti.DefaultMultiReplicaSetBuilder().SetName("my-mrs").SetClusterSpecList(clusters).Build()
	setMembers(mrs, 1, 1, 1)
	user := DefaultMongoDBUserBuilder().SetMongoDBResourceName(mrs.Name).Build()
	reconciler, c, _ := defaultUserReconciler(ctx, user)
	require.NoError(t, c.Create(ctx, mrs))
	state := NewMultiReplicaSetDeploymentState()
	state.ClusterMapping = mapping
	writeMultiReplicaSetDeploymentState(ctx, t, c, mrs, state)

	builder, err := reconciler.getMongoDBConnectionBuilder(ctx, *user)
	require.NoError(t, err)
	connectionString := builder.BuildConnectionString("user", "password", "admin", connectionstring.SchemeMongoDB, nil)

	for _, index := range mapping {
		assert.Contains(t, connectionString, fmt.Sprintf("my-mrs-%d-0-svc", index))
	}
}

func TestExternalAppDBConnectionStringUsesClusterMappingFromState(t *testing.T) {
	ctx := context.Background()
	mapping := map[string]int{"cluster-1": 5, "cluster-2": 3, "cluster-3": 8}
	mdbm := validExternalAppDBMongoDBMultiCluster()
	setMembers(mdbm, 1, 1, 1)
	testOm := withExternalAppDBRef(DefaultOpsManagerBuilder().SetName("test-om").Build(), &omv1.ExternalAppDBRef{
		Name:      mdbm.Name,
		Kind:      omv1.ExternalAppDBRefKindMongoDBMultiCluster,
		Namespace: mock.TestNamespace,
	})
	reconciler, c, _ := defaultTestOmReconciler(ctx, t, nil, "", "", testOm, nil, om.NewDefaultCachedOMConnectionFactory(), architectures.NonStatic)
	require.NoError(t, c.Create(ctx, mdbm))
	require.NoError(t, c.Create(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: omv1.OpsManagerUserPasswordSecretName(mdbm.Name), Namespace: mock.TestNamespace},
		Data:       map[string][]byte{util.OpsManagerPasswordKey: []byte("password")},
	}))
	state := NewMultiReplicaSetDeploymentState()
	state.ClusterMapping = mapping
	writeMultiReplicaSetDeploymentState(ctx, t, c, mdbm, state)

	config, err := reconciler.createNewExternalAppDBReconciler(zap.S()).GetAppDBConfig(ctx, testOm, zap.S())
	require.NoError(t, err)

	for _, index := range mapping {
		assert.Contains(t, config.ConnectionString, fmt.Sprintf("test-om-db-%d-0-svc", index))
	}
}

func specsAreEqual(spec1, spec2 mdbmulti.MongoDBMultiSpec) (bool, error) {
	spec1Bytes, err := json.Marshal(spec1)
	if err != nil {
		return false, err
	}
	spec2Bytes, err := json.Marshal(spec2)
	if err != nil {
		return false, err
	}
	return bytes.Equal(spec1Bytes, spec2Bytes), nil
}

func defaultMultiReplicaSetReconcilerWithConnectionFactory(ctx context.Context, imageUrls images.ImageUrls, initDatabaseNonStaticImageVersion, databaseNonStaticImageVersion string, m *mdbmulti.MongoDBMultiCluster, arch architectures.DefaultArchitecture, omConnectionFactory *om.CachedOMConnectionFactory) (*ReconcileMongoDbMultiReplicaSet, kubernetesClient.Client, map[string]client.Client, *om.CachedOMConnectionFactory) {
	kubeClient := mock.NewDefaultFakeClientWithOMConnectionFactory(omConnectionFactory, m)
	memberClusterMap := getFakeMultiClusterMap(omConnectionFactory)
	multiReplicaSetController := newMultiClusterReplicaSetReconciler(ctx, kubeClient, imageUrls, initDatabaseNonStaticImageVersion, databaseNonStaticImageVersion, false, false, false, "", arch, architectures.ImageTypeUBI9, omConnectionFactory.GetConnectionFunc, memberClusterMap, nil, certs.CertManagerReadiness{Ready: true})
	omConnectionFactory.SetPostCreateHook(func(connection om.Connection) {
		connection.(*om.MockedOmConnection).Hostnames = calculateHostNamesForExternalDomains(m)
	})

	return multiReplicaSetController, kubeClient, memberClusterMap, omConnectionFactory
}

func defaultMultiReplicaSetReconciler(ctx context.Context, imageUrls images.ImageUrls, initDatabaseNonStaticImageVersion, databaseNonStaticImageVersion string, m *mdbmulti.MongoDBMultiCluster, arch architectures.DefaultArchitecture) (*ReconcileMongoDbMultiReplicaSet, kubernetesClient.Client, map[string]client.Client, *om.CachedOMConnectionFactory) {
	return defaultMultiReplicaSetReconcilerWithConnectionFactory(ctx, imageUrls, initDatabaseNonStaticImageVersion, databaseNonStaticImageVersion, m, arch, om.NewCachedOMConnectionFactory(om.NewEmptyMockedOmConnection))
}

func calculateHostNamesForExternalDomains(m *mdbmulti.MongoDBMultiCluster) []string {
	if m.Spec.GetExternalDomain() == nil {
		return nil
	}

	var expectedHostnames []string
	for i, cl := range m.Spec.ClusterSpecList {
		for j := 0; j < cl.Members; j++ {
			externalDomain := m.Spec.GetExternalDomainForMemberCluster(cl.ClusterName)
			if externalDomain == nil {
				// we don't have all externalDomains set, so we don't calculate them here at all
				// validation should capture invalid external domains configuration, so it must be all or nothing
				return nil
			}
			expectedHostnames = append(expectedHostnames, fmt.Sprintf("%s-%d-%d.%s", m.Name, i, j, *externalDomain))
		}
	}
	return expectedHostnames
}

func getFakeMultiClusterMap(omConnectionFactory *om.CachedOMConnectionFactory) map[string]client.Client {
	return getFakeMultiClusterMapWithClusters(clusters, omConnectionFactory)
}

func getFakeMultiClusterMapWithClusters(clusters []string, omConnectionFactory *om.CachedOMConnectionFactory) map[string]client.Client {
	return getFakeMultiClusterMapWithConfiguredInterceptor(clusters, omConnectionFactory, true, true)
}

// getAppDBFakeMultiClusterMapWithClusters is used for appdb multi cluster tests
// In AppDB we manually add the hosts in OM by calling the /hosts endpoint.
// Here we set `addOMHosts` to false so that we can test what hostnames the operator adds.
func getAppDBFakeMultiClusterMapWithClusters(clusters []string, omConnectionFactory *om.CachedOMConnectionFactory) map[string]client.Client {
	return getFakeMultiClusterMapWithConfiguredInterceptor(clusters, omConnectionFactory, true, false)
}

func getFakeMultiClusterMapWithConfiguredInterceptor(clusters []string, omConnectionFactory *om.CachedOMConnectionFactory, markStsAsReady bool, addOMHosts bool) map[string]client.Client {
	clientMap := make(map[string]client.Client)

	for _, e := range clusters {
		fakeClientBuilder := mock.NewEmptyFakeClientBuilder()
		fakeClientBuilder.WithInterceptorFuncs(interceptor.Funcs{
			Get: mock.GetFakeClientInterceptorGetFunc(omConnectionFactory, markStsAsReady, addOMHosts),
		})

		clientMap[e] = kubernetesClient.NewClient(fakeClientBuilder.Build())
	}
	return clientMap
}

func getFakeMultiClusterMapWithoutInterceptor(clusters []string) map[string]client.Client {
	clientMap := make(map[string]client.Client)

	for _, e := range clusters {
		memberCluster := multicluster.New(kubernetesClient.NewClient(mock.NewEmptyFakeClientBuilder().Build()))
		clientMap[e] = memberCluster.GetClient()
	}
	return clientMap
}

// TestManagedMemberSANs covers how many members the shared member certificate covers per cluster.
func TestManagedMemberSANs(t *testing.T) {
	spec := func(items ...mdb.ClusterSpecItem) mdb.ClusterSpecList { return mdb.ClusterSpecList(items) }

	tests := []struct {
		name      string
		effective mdb.ClusterSpecList
		desired   mdb.ClusterSpecList
		expected  []int
	}{
		{
			name:      "scale-up covers the target number so the cert is issued once",
			effective: spec(mdb.ClusterSpecItem{ClusterName: "c1", Members: 3}, mdb.ClusterSpecItem{ClusterName: "c2", Members: 2}, mdb.ClusterSpecItem{ClusterName: "c3", Members: 3}),
			desired:   spec(mdb.ClusterSpecItem{ClusterName: "c1", Members: 5}, mdb.ClusterSpecItem{ClusterName: "c2", Members: 6}, mdb.ClusterSpecItem{ClusterName: "c3", Members: 3}),
			expected:  []int{5, 6, 3},
		},
		{
			name:      "steady state is unchanged",
			effective: spec(mdb.ClusterSpecItem{ClusterName: "c1", Members: 3}, mdb.ClusterSpecItem{ClusterName: "c2", Members: 3}),
			desired:   spec(mdb.ClusterSpecItem{ClusterName: "c1", Members: 3}, mdb.ClusterSpecItem{ClusterName: "c2", Members: 3}),
			expected:  []int{3, 3},
		},
		{
			name:      "scale-down keeps the members that exist",
			effective: spec(mdb.ClusterSpecItem{ClusterName: "c1", Members: 3}, mdb.ClusterSpecItem{ClusterName: "c2", Members: 1}),
			desired:   spec(mdb.ClusterSpecItem{ClusterName: "c1", Members: 1}, mdb.ClusterSpecItem{ClusterName: "c2", Members: 1}),
			expected:  []int{3, 1},
		},
		{
			name:      "cluster being removed keeps its effective members",
			effective: spec(mdb.ClusterSpecItem{ClusterName: "c1", Members: 2}, mdb.ClusterSpecItem{ClusterName: "gone", Members: 0}),
			desired:   spec(mdb.ClusterSpecItem{ClusterName: "c1", Members: 2}),
			expected:  []int{2, 0},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mrs := mdbmulti.DefaultMultiReplicaSetBuilder().SetClusterSpecList(clusters).Build()
			mrs.Spec.ClusterSpecList = tc.desired

			sans := memberClustersForManagedCert(mrs, tc.effective)
			got := make([]int, 0, len(sans))
			for _, s := range sans {
				got = append(got, s.Members)
			}
			assert.Equal(t, tc.expected, got)
		})
	}

	t.Run("the external domain is taken per member cluster", func(t *testing.T) {
		extA, extC := "ext-cluster-a.example.com", "ext-cluster-c.example.com"
		mrs := mdbmulti.DefaultMultiReplicaSetBuilder().SetClusterSpecList(clusters).Build()
		mrs.Spec.ClusterSpecList = mdb.ClusterSpecList{
			{ClusterName: "c1", Members: 2, ExternalAccessConfiguration: &mdb.ExternalAccessConfiguration{ExternalDomain: &extA}},
			{ClusterName: "c2", Members: 2},
			{ClusterName: "c3", Members: 2, ExternalAccessConfiguration: &mdb.ExternalAccessConfiguration{ExternalDomain: &extC}},
		}

		sans := memberClustersForManagedCert(mrs, mrs.Spec.ClusterSpecList)
		require.Len(t, sans, 3)
		assert.Equal(t, &extA, sans[0].ExternalDomain)
		assert.Nil(t, sans[1].ExternalDomain)
		assert.Equal(t, &extC, sans[2].ExternalDomain)
	})
}
