package multicluster

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1"
	"github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/mdb"
	"github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/mdbmulti"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/construct"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/mock"
	"github.com/mongodb/mongodb-kubernetes/pkg/util"
	"github.com/mongodb/mongodb-kubernetes/pkg/util/architectures"
)

func init() {
	mock.InitDefaultEnvVariables()
}

func getMultiClusterMongoDB() mdbmulti.MongoDBMultiCluster {
	spec := mdbmulti.MongoDBMultiSpec{
		DbCommonSpec: mdb.DbCommonSpec{
			Version: "5.0.0",
			ConnectionSpec: mdb.ConnectionSpec{
				SharedConnectionSpec: mdb.SharedConnectionSpec{
					OpsManagerConfig: &mdb.PrivateCloudConfig{
						ConfigMapRef: mdb.ConfigMapRef{
							Name: mock.TestProjectConfigMapName,
						},
					},
				}, Credentials: mock.TestCredentialsSecretName,
			},
			ResourceType: mdb.ReplicaSet,
			Security: &mdb.Security{
				TLSConfig: &mdb.TLSConfig{},
				Authentication: &mdb.Authentication{
					Modes: []mdb.AuthMode{},
				},
				Roles: []mdb.MongoDBRole{},
			},
		},
		ClusterSpecList: mdb.ClusterSpecList{
			{
				ClusterName: "foo",
				Members:     3,
			},
		},
	}

	return mdbmulti.MongoDBMultiCluster{Spec: spec, ObjectMeta: metav1.ObjectMeta{Name: "pod-aff", Namespace: mock.TestNamespace}}
}

func TestMultiClusterAgentSettingsSourceMatchesOptions(t *testing.T) {
	specLevel := &v1.StatefulSetConfiguration{SpecWrapper: v1.StatefulSetSpecWrapper{
		Spec: appsv1.StatefulSetSpec{Replicas: new(int32(2))},
	}}
	clusterOverride := &appsv1.StatefulSetSpec{Replicas: new(int32(4))}

	tests := map[string]struct {
		config          *v1.StatefulSetConfiguration
		clusterOverride *appsv1.StatefulSetSpec
	}{
		"no override":           {},
		"cluster override only": {clusterOverride: clusterOverride},
		"spec-level only":       {config: specLevel},
		"spec-level and cluster override": {
			config:          specLevel,
			clusterOverride: clusterOverride,
		},
	}

	for name, testCase := range tests {
		t.Run(name, func(t *testing.T) {
			mdbm := getMultiClusterMongoDB()
			mdbm.Spec.StatefulSetConfiguration = testCase.config

			optsFunc := MultiClusterReplicaSetOptions(construct.GetPodEnvOptions())
			if testCase.clusterOverride != nil {
				optsFunc = MultiClusterReplicaSetOptions(construct.GetPodEnvOptions(), WithStsOverride(testCase.clusterOverride))
			}

			source := MultiClusterAgentSettingsSource(mdbm, testCase.clusterOverride)
			assert.Equal(t, &mdbm.Spec.Agent, source.Config)
			assert.Equal(t, optsFunc(mdbm).StatefulSetSpecOverride, source.Override)
		})
	}
}

func TestMultiClusterStatefulSet(t *testing.T) {
	t.Run("No override provided", func(t *testing.T) {
		mdbm := getMultiClusterMongoDB()
		opts := MultiClusterReplicaSetOptions(
			WithClusterNum(0),
			WithMemberCount(3),
			construct.GetPodEnvOptions(),
		)
		sts := MultiClusterStatefulSet(mdbm, opts, zap.NewNop().Sugar())

		expectedReplicas := mdbm.Spec.ClusterSpecList[0].Members
		assert.Equal(t, expectedReplicas, int(*sts.Spec.Replicas))
	})
	t.Run("agent settings are applied after the override merge", func(t *testing.T) {
		mdbm := getMultiClusterMongoDB()
		sts := MultiClusterStatefulSet(mdbm, MultiClusterReplicaSetOptions(WithClusterNum(0), WithMemberCount(3), construct.GetPodEnvOptions()), zap.NewNop().Sugar())
		agent := construct.AgentContainer(sts)
		require.NotNil(t, agent)
		assert.Contains(t, agent.VolumeMounts, corev1.VolumeMount{Name: util.AgentSettingsVolume, MountPath: util.AgentSettingsPath, ReadOnly: true})
		assert.Len(t, sts.Spec.Template.Annotations[util.AgentSettingsHash], 64)
	})

	t.Run("Override provided at clusterSpecList level only", func(t *testing.T) {
		singleClusterOverride := &v1.StatefulSetConfiguration{SpecWrapper: v1.StatefulSetSpecWrapper{
			Spec: appsv1.StatefulSetSpec{
				Replicas: new(int32(4)),
				Selector: &metav1.LabelSelector{
					MatchLabels: map[string]string{"foo": "bar"},
				},
			},
		}}

		mdbm := getMultiClusterMongoDB()
		mdbm.Spec.ClusterSpecList[0].StatefulSetConfiguration = singleClusterOverride

		opts := MultiClusterReplicaSetOptions(
			WithClusterNum(0),
			WithMemberCount(3),
			construct.GetPodEnvOptions(),
			WithStsOverride(&singleClusterOverride.SpecWrapper.Spec),
		)

		sts := MultiClusterStatefulSet(mdbm, opts, zap.NewNop().Sugar())

		expectedMatchLabels := singleClusterOverride.SpecWrapper.Spec.Selector.MatchLabels
		expectedMatchLabels["app"] = ""
		expectedMatchLabels["pod-anti-affinity"] = mdbm.Name
		expectedMatchLabels[util.OperatorLabelName] = util.OperatorLabelValue

		assert.Equal(t, singleClusterOverride.SpecWrapper.Spec.Replicas, sts.Spec.Replicas)
		assert.Equal(t, expectedMatchLabels, sts.Spec.Selector.MatchLabels)
	})

	t.Run("AppDB role selects on the per-cluster StatefulSet name", func(t *testing.T) {
		mdbm := getMultiClusterMongoDB()
		mdbm.Spec.Role = mdb.RoleAppDB
		opts := MultiClusterReplicaSetOptions(
			WithClusterNum(0),
			WithMemberCount(3),
			construct.GetPodEnvOptions(),
		)

		sts := MultiClusterStatefulSet(mdbm, opts, zap.NewNop().Sugar())

		assert.Equal(t, mdbm.Name+"-0", sts.Spec.Selector.MatchLabels["pod-anti-affinity"])
		assert.Equal(t, mdbm.Name+"-0", sts.Spec.Template.Labels["pod-anti-affinity"])
	})

	t.Run("Override provided only at Spec level", func(t *testing.T) {
		stsOverride := &v1.StatefulSetConfiguration{
			SpecWrapper: v1.StatefulSetSpecWrapper{
				Spec: appsv1.StatefulSetSpec{
					Selector: &metav1.LabelSelector{
						MatchLabels: map[string]string{"foo": "bar"},
					},
					ServiceName: "overrideservice",
				},
			},
		}

		mdbm := getMultiClusterMongoDB()
		mdbm.Spec.StatefulSetConfiguration = stsOverride
		opts := MultiClusterReplicaSetOptions(
			WithClusterNum(0),
			WithMemberCount(3),
			construct.GetPodEnvOptions(),
		)

		sts := MultiClusterStatefulSet(mdbm, opts, zap.NewNop().Sugar())

		expectedReplicas := mdbm.Spec.ClusterSpecList[0].Members
		assert.Equal(t, expectedReplicas, int(*sts.Spec.Replicas))

		assert.Equal(t, stsOverride.SpecWrapper.Spec.ServiceName, sts.Spec.ServiceName)
	})

	t.Run("Override provided at both Spec and clusterSpecList level", func(t *testing.T) {
		stsOverride := &v1.StatefulSetConfiguration{
			SpecWrapper: v1.StatefulSetSpecWrapper{
				Spec: appsv1.StatefulSetSpec{
					Selector: &metav1.LabelSelector{
						MatchLabels: map[string]string{"foo": "bar"},
					},
					ServiceName: "overrideservice",
				},
			},
		}

		singleClusterOverride := &v1.StatefulSetConfiguration{
			SpecWrapper: v1.StatefulSetSpecWrapper{
				Spec: appsv1.StatefulSetSpec{
					ServiceName: "clusteroverrideservice",
					Replicas:    new(int32(4)),
				},
			},
		}

		mdbm := getMultiClusterMongoDB()
		mdbm.Spec.StatefulSetConfiguration = stsOverride

		opts := MultiClusterReplicaSetOptions(
			WithClusterNum(0),
			WithMemberCount(3),
			construct.GetPodEnvOptions(),
			WithStsOverride(&singleClusterOverride.SpecWrapper.Spec),
		)

		sts := MultiClusterStatefulSet(mdbm, opts, zap.NewNop().Sugar())

		assert.Equal(t, singleClusterOverride.SpecWrapper.Spec.ServiceName, sts.Spec.ServiceName)
		assert.Equal(t, singleClusterOverride.SpecWrapper.Spec.Replicas, sts.Spec.Replicas)
	})
}

func TestMultiClusterStatefulSet_Labels(t *testing.T) {
	const userLabelKey = "user-label"

	mdbm := getMultiClusterMongoDB()
	mdbm.Labels = map[string]string{userLabelKey: "user-value"}
	ownerLabels := mdbm.GetOwnerLabels()

	opts := MultiClusterReplicaSetOptions(
		WithClusterNum(0),
		WithMemberCount(3),
		construct.GetPodEnvOptions(),
	)
	sts := MultiClusterStatefulSet(mdbm, opts, zap.NewNop().Sugar())

	assert.Equal(t, "user-value", sts.Labels[userLabelKey])
	require.NotEmpty(t, sts.Spec.VolumeClaimTemplates)
	for _, claim := range sts.Spec.VolumeClaimTemplates {
		assert.Equal(t, "user-value", claim.Labels[userLabelKey], "user labels must reach the PVC %s", claim.Name)
	}

	// Owner labels stay on the StatefulSet only: they flip during the AppDB handover and
	// spec.volumeClaimTemplates is immutable (CLOUDP-208587).
	for _, key := range []string{util.MongoDBMultiClusterResourceOwnerLabel, util.MongoDBOpsManagerResourceOwnerLabel, util.MongoDBResourceOwnerLabel} {
		assert.Equal(t, ownerLabels[key], sts.Labels[key], "owner label %s must be on the StatefulSet", key)
		for _, claim := range sts.Spec.VolumeClaimTemplates {
			assert.NotContains(t, claim.Labels, key, "owner label %s must not reach the PVC %s", key, claim.Name)
		}
	}
}

func TestMultiClusterStatefulSet_StripsOwnerLabels(t *testing.T) {
	mdbm := getMultiClusterMongoDB()
	mdbm.Labels = map[string]string{"app": "demo", util.MongoDBOpsManagerResourceOwnerLabel: "spoofed-om"}

	opts := MultiClusterReplicaSetOptions(
		WithClusterNum(0),
		WithMemberCount(3),
		construct.GetPodEnvOptions(),
	)
	sts := MultiClusterStatefulSet(mdbm, opts, zap.NewNop().Sugar())

	assert.Equal(t, "demo", sts.Labels["app"], "non-reserved user label must survive")
	assert.NotContains(t, sts.Labels, util.MongoDBOpsManagerResourceOwnerLabel, "spoofed participant key must be stripped")

	ownerLabels := mdbm.GetOwnerLabels()
	require.NotEmpty(t, ownerLabels)
	for k, v := range ownerLabels {
		assert.Equal(t, v, sts.Labels[k], "owner label %s applied via StsLabels must be present", k)
	}
}

func TestPVCOverride(t *testing.T) {
	tests := []struct {
		inp appsv1.StatefulSetSpec
		out struct {
			Storage    int64
			AccessMode []corev1.PersistentVolumeAccessMode
		}
	}{
		{
			inp: appsv1.StatefulSetSpec{
				VolumeClaimTemplates: []corev1.PersistentVolumeClaim{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "data",
						},
						Spec: corev1.PersistentVolumeClaimSpec{
							Resources: corev1.VolumeResourceRequirements{
								Requests: corev1.ResourceList{
									corev1.ResourceStorage: construct.ParseQuantityOrZero("20"),
								},
							},
							AccessModes: []corev1.PersistentVolumeAccessMode{},
						},
					},
				},
			},
			out: struct {
				Storage    int64
				AccessMode []corev1.PersistentVolumeAccessMode
			}{
				Storage:    20,
				AccessMode: []corev1.PersistentVolumeAccessMode{"ReadWriteOnce"},
			},
		},
		{
			inp: appsv1.StatefulSetSpec{
				VolumeClaimTemplates: []corev1.PersistentVolumeClaim{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "data",
						},
						Spec: corev1.PersistentVolumeClaimSpec{
							AccessModes: []corev1.PersistentVolumeAccessMode{"ReadWriteMany"},
						},
					},
				},
			},
			out: struct {
				Storage    int64
				AccessMode []corev1.PersistentVolumeAccessMode
			}{
				Storage:    16000000000,
				AccessMode: []corev1.PersistentVolumeAccessMode{"ReadWriteOnce", "ReadWriteMany"},
			},
		},
	}

	t.Setenv(util.NonStaticDatabaseEnterpriseImage, "some-registry")
	t.Setenv(util.InitDatabaseImageUrlEnv, "some-registry")

	for _, tt := range tests {
		mdbm := getMultiClusterMongoDB()

		stsOverrideConfiguration := &v1.StatefulSetConfiguration{SpecWrapper: v1.StatefulSetSpecWrapper{Spec: tt.inp}}
		opts := MultiClusterReplicaSetOptions(
			WithClusterNum(0),
			WithMemberCount(3),
			construct.GetPodEnvOptions(),
			WithStsOverride(&stsOverrideConfiguration.SpecWrapper.Spec),
		)
		sts := MultiClusterStatefulSet(mdbm, opts, zap.NewNop().Sugar())
		assert.Equal(t, tt.out.AccessMode, sts.Spec.VolumeClaimTemplates[0].Spec.AccessModes)
		storage, _ := sts.Spec.VolumeClaimTemplates[0].Spec.Resources.Requests.Storage().AsInt64()
		assert.Equal(t, tt.out.Storage, storage)
	}
}

func TestMultiClusterStatefulSet_StaticContainersEnvVars(t *testing.T) {
	tests := []struct {
		name                 string
		defaultArchitecture  string
		annotations          map[string]string
		expectedEnvVar       corev1.EnvVar
		expectAgentContainer bool
	}{
		{
			name:                 "Default architecture - static, no annotations",
			defaultArchitecture:  string(architectures.Static),
			annotations:          nil,
			expectedEnvVar:       corev1.EnvVar{Name: "MDB_STATIC_CONTAINERS_ARCHITECTURE", Value: "true"},
			expectAgentContainer: true,
		},
		{
			name:                 "Default architecture - non-static, annotations - static",
			defaultArchitecture:  string(architectures.NonStatic),
			annotations:          map[string]string{architectures.ArchitectureAnnotation: string(architectures.Static)},
			expectedEnvVar:       corev1.EnvVar{Name: "MDB_STATIC_CONTAINERS_ARCHITECTURE", Value: "true"},
			expectAgentContainer: true,
		},
		{
			name:                 "Default architecture - non-static, no annotations",
			defaultArchitecture:  string(architectures.NonStatic),
			annotations:          nil,
			expectedEnvVar:       corev1.EnvVar{},
			expectAgentContainer: false,
		},
		{
			name:                 "Default architecture - static, annotations - non-static",
			defaultArchitecture:  string(architectures.Static),
			annotations:          map[string]string{architectures.ArchitectureAnnotation: string(architectures.NonStatic)},
			expectedEnvVar:       corev1.EnvVar{},
			expectAgentContainer: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mdbm := getMultiClusterMongoDB()
			mdbm.Annotations = tt.annotations
			opts := MultiClusterReplicaSetOptions(
				WithClusterNum(0),
				WithMemberCount(3),
				construct.GetPodEnvOptions(),
				construct.WithDefaultArchitecture(architectures.DefaultArchitecture(tt.defaultArchitecture)),
			)

			sts := MultiClusterStatefulSet(mdbm, opts, zap.NewNop().Sugar())

			agentContainerIdx := slices.IndexFunc(sts.Spec.Template.Spec.Containers, func(container corev1.Container) bool {
				return container.Name == util.AgentContainerName
			})
			if tt.expectAgentContainer {
				require.NotEqual(t, -1, agentContainerIdx)
				assert.Contains(t, sts.Spec.Template.Spec.Containers[agentContainerIdx].Env, tt.expectedEnvVar)
			} else {
				// In non-static architecture there is no agent container
				// so the index should be -1.
				require.Equal(t, -1, agentContainerIdx)
			}
		})
	}
}

func TestMultiClusterStatefulSet_ServiceAccount(t *testing.T) {
	t.Run("WithServiceAccount sets the pod template service account", func(t *testing.T) {
		mdbm := getMultiClusterMongoDB()
		opts := MultiClusterReplicaSetOptions(
			WithClusterNum(0),
			WithMemberCount(3),
			construct.GetPodEnvOptions(),
			WithServiceAccount("mck-member-database-pods"),
		)
		sts := MultiClusterStatefulSet(mdbm, opts, zap.NewNop().Sugar())
		assert.Equal(t, "mck-member-database-pods", sts.Spec.Template.Spec.ServiceAccountName)
	})

	t.Run("without WithServiceAccount the options builder default is used", func(t *testing.T) {
		mdbm := getMultiClusterMongoDB()
		opts := MultiClusterReplicaSetOptions(
			WithClusterNum(0),
			WithMemberCount(3),
			construct.GetPodEnvOptions(),
		)
		sts := MultiClusterStatefulSet(mdbm, opts, zap.NewNop().Sugar())
		assert.Equal(t, util.MongoDBServiceAccount, sts.Spec.Template.Spec.ServiceAccountName)
	})

	t.Run("per-cluster pod template override wins over WithServiceAccount", func(t *testing.T) {
		override := &v1.StatefulSetConfiguration{SpecWrapper: v1.StatefulSetSpecWrapper{
			Spec: appsv1.StatefulSetSpec{
				Template: corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{ServiceAccountName: "user-sa"},
				},
			},
		}}
		mdbm := getMultiClusterMongoDB()
		opts := MultiClusterReplicaSetOptions(
			WithClusterNum(0),
			WithMemberCount(3),
			construct.GetPodEnvOptions(),
			WithServiceAccount("mck-member-database-pods"),
			WithStsOverride(&override.SpecWrapper.Spec),
		)
		sts := MultiClusterStatefulSet(mdbm, opts, zap.NewNop().Sugar())
		assert.Equal(t, "user-sa", sts.Spec.Template.Spec.ServiceAccountName)
	})
}
