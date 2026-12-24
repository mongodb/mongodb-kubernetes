package construct

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"go.uber.org/zap"
	"k8s.io/apimachinery/pkg/api/resource"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	mdbv1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/mdb"
	omv1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/om"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/construct/scalers"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/mock"
	"github.com/mongodb/mongodb-kubernetes/pkg/multicluster"
	"github.com/mongodb/mongodb-kubernetes/pkg/util"
	"github.com/mongodb/mongodb-kubernetes/pkg/util/architectures"
	"github.com/mongodb/mongodb-kubernetes/pkg/util/env"
)

func TestBuildStatefulSet_PersistentFlagStatic(t *testing.T) {
	mdb := mdbv1.NewReplicaSetBuilder().SetPersistent(nil).Build()
	set := DatabaseStatefulSet(*mdb, ReplicaSetOptions(GetPodEnvOptions(), WithDefaultArchitecture(architectures.Static)), zap.S())
	assert.Len(t, set.Spec.VolumeClaimTemplates, 1)
	assert.Len(t, set.Spec.Template.Spec.Containers[0].VolumeMounts, 10)
	assert.Len(t, set.Spec.Template.Spec.Containers[1].VolumeMounts, 7)

	mdb = mdbv1.NewReplicaSetBuilder().SetPersistent(new(true)).Build()
	set = DatabaseStatefulSet(*mdb, ReplicaSetOptions(GetPodEnvOptions(), WithDefaultArchitecture(architectures.Static)), zap.S())
	assert.Len(t, set.Spec.VolumeClaimTemplates, 1)
	assert.Len(t, set.Spec.Template.Spec.Containers[0].VolumeMounts, 10)
	assert.Len(t, set.Spec.Template.Spec.Containers[1].VolumeMounts, 7)

	// If no persistence is set then we still mount init scripts
	mdb = mdbv1.NewReplicaSetBuilder().SetPersistent(new(false)).Build()
	set = DatabaseStatefulSet(*mdb, ReplicaSetOptions(GetPodEnvOptions(), WithDefaultArchitecture(architectures.Static)), zap.S())
	assert.Len(t, set.Spec.VolumeClaimTemplates, 0)
	assert.Len(t, set.Spec.Template.Spec.Containers[0].VolumeMounts, 10)
	assert.Len(t, set.Spec.Template.Spec.Containers[1].VolumeMounts, 7)
}

// legacyStaticAgentLauncherCommand is the command the operator renders into the agent container of
// a legacy static pod. It is spelled out here instead of taken from staticAgentLauncherCommand, so
// the test pins the command a customer pod runs. A change to the production helper that drops the
// legacy library link, or changes the volume check, fails this test.
const legacyStaticAgentLauncherCommand = `[ -f /mnt/init-database/scripts/agent-launcher.sh ] || { echo "ERROR: /mnt/init-database is empty. The static architecture needs a Kubernetes cluster with image volume support." >&2; exit 1; }; ln -sf /mnt/init-database/scripts/agent-launcher-lib.sh /opt/scripts/agent-launcher-lib.sh && exec /mnt/init-database/scripts/agent-launcher.sh`

func TestBuildStatefulSet_StaticMountsInitDatabaseImage(t *testing.T) {
	mdb := mdbv1.NewReplicaSetBuilder().Build()
	set := DatabaseStatefulSet(*mdb, ReplicaSetOptions(GetPodEnvOptions(), WithDefaultArchitecture(architectures.Static), func(o *DatabaseStatefulSetOptions) { o.InitDatabaseImage = "init-database:1.0" }), zap.S())
	spec := set.Spec.Template.Spec

	assert.Len(t, spec.Containers, 2)
	for _, c := range spec.Containers {
		assert.NotEqual(t, util.AgentContainerUtilitiesName, c.Name)
	}
	// The agent still reads the mongod binaries through /proc/<pid>/root of the mongod container.
	assert.Equal(t, new(true), spec.ShareProcessNamespace)

	volume := findVolumeByName(spec.Volumes, initDatabaseVolumeName)
	if assert.NotNil(t, volume) && assert.NotNil(t, volume.Image) {
		assert.Equal(t, "init-database:1.0", volume.Image.Reference)
	}

	agent := spec.Containers[0]
	assert.Equal(t, util.AgentContainerName, agent.Name)
	assert.Contains(t, agent.VolumeMounts, initDatabaseImageVolumeMount())
	assert.Equal(t, []string{"/bin/bash", "-c", legacyStaticAgentLauncherCommand}, agent.Command)
	assert.Equal(t, []string{staticDatabaseLivenessProbeCmd}, agent.LivenessProbe.Exec.Command)
	assert.Equal(t, []string{staticDatabaseReadinessProbeCmd}, agent.ReadinessProbe.Exec.Command)
	assert.Equal(t, []string{staticDatabaseLivenessProbeCmd}, agent.StartupProbe.Exec.Command)

	assert.NotContains(t, spec.Containers[1].VolumeMounts, initDatabaseImageVolumeMount())
}

func TestBuildStatefulSet_StaticIgnoresHolderContainerInPodTemplate(t *testing.T) {
	podSpec := mdbv1.NewPodSpecWrapperBuilder().Build()
	podSpec.PodTemplateWrapper.PodTemplate.Spec.Containers = []corev1.Container{
		{Name: util.AgentContainerUtilitiesName, Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m")}}},
		{Name: "my-sidecar", Image: "sidecar:1.0"},
	}
	mdb := mdbv1.NewReplicaSetBuilder().SetPodSpec(&podSpec.MongoDbPodSpec).Build()

	set := DatabaseStatefulSet(*mdb, ReplicaSetOptions(GetPodEnvOptions(), WithDefaultArchitecture(architectures.Static)), zap.S())

	var names []string
	for _, c := range set.Spec.Template.Spec.Containers {
		names = append(names, c.Name)
	}
	assert.ElementsMatch(t, []string{util.AgentContainerName, util.DatabaseContainerName, "my-sidecar"}, names)
	assert.Len(t, mdb.Spec.PodSpec.PodTemplateWrapper.PodTemplate.Spec.Containers, 2, "the resource's pod template must not be modified")
}

func TestWithoutHolderContainer(t *testing.T) {
	spec := appsv1.StatefulSetSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{
		{Name: util.AgentContainerUtilitiesName},
		{Name: "my-sidecar"},
	}}}}

	filtered := WithoutHolderContainer(spec, zap.S())

	assert.Equal(t, []corev1.Container{{Name: "my-sidecar"}}, filtered.Template.Spec.Containers)
	assert.Len(t, spec.Template.Spec.Containers, 2, "the input must not be modified")
	assert.Empty(t, WithoutHolderContainer(appsv1.StatefulSetSpec{}, nil).Template.Spec.Containers)
}

func TestBuildStatefulSet_PersistentFlag(t *testing.T) {
	mdb := mdbv1.NewReplicaSetBuilder().SetPersistent(nil).Build()
	set := DatabaseStatefulSet(*mdb, ReplicaSetOptions(GetPodEnvOptions(), WithDefaultArchitecture(architectures.NonStatic)), zap.S())
	assert.Len(t, set.Spec.VolumeClaimTemplates, 1)
	assert.Len(t, set.Spec.Template.Spec.Containers[0].VolumeMounts, 9)

	mdb = mdbv1.NewReplicaSetBuilder().SetPersistent(new(true)).Build()
	set = DatabaseStatefulSet(*mdb, ReplicaSetOptions(GetPodEnvOptions(), WithDefaultArchitecture(architectures.NonStatic)), zap.S())
	assert.Len(t, set.Spec.VolumeClaimTemplates, 1)
	assert.Len(t, set.Spec.Template.Spec.Containers[0].VolumeMounts, 9)

	// If no persistence is set then we still mount init scripts
	mdb = mdbv1.NewReplicaSetBuilder().SetPersistent(new(false)).Build()
	set = DatabaseStatefulSet(*mdb, ReplicaSetOptions(GetPodEnvOptions(), WithDefaultArchitecture(architectures.NonStatic)), zap.S())
	assert.Len(t, set.Spec.VolumeClaimTemplates, 0)
	assert.Len(t, set.Spec.Template.Spec.Containers[0].VolumeMounts, 9)
}

// TestBuildStatefulSet_PersistentVolumeClaimSingle checks that one persistent volume claim is created that is mounted by
// 3 points
func TestBuildStatefulSet_PersistentVolumeClaimSingle(t *testing.T) {
	labels := map[string]string{"app": "foo"}
	persistence := mdbv1.NewPersistenceBuilder("40G").SetStorageClass("fast").SetLabelSelector(labels)
	podSpec := mdbv1.NewPodSpecWrapperBuilder().SetSinglePersistence(persistence).Build().MongoDbPodSpec
	rs := mdbv1.NewReplicaSetBuilder().SetPersistent(nil).SetPodSpec(&podSpec).Build()
	set := DatabaseStatefulSet(*rs, ReplicaSetOptions(GetPodEnvOptions(), WithDefaultArchitecture(architectures.NonStatic)), zap.S())

	checkPvClaims(t, set, []corev1.PersistentVolumeClaim{pvClaim(util.PvcNameData, "40G", new("fast"), labels)})

	checkMounts(t, set, []corev1.VolumeMount{
		{Name: util.PvMms, MountPath: util.PvcMmsHomeMountPath, SubPath: util.PvcMmsHome},
		{Name: util.PvMms, MountPath: util.PvcMountPathTmp, SubPath: util.PvcNameTmp},
		{Name: util.PvMms, MountPath: util.DefaultPvcMmsMountPath, SubPath: util.PvcMms},
		{Name: AgentAPIKeyVolumeName, MountPath: AgentAPIKeySecretPath},
		{Name: util.AgentSettingsVolume, MountPath: util.AgentSettingsPath, ReadOnly: true},
		{Name: util.PvcNameData, MountPath: util.PvcMountPathData, SubPath: util.PvcNameData},
		{Name: util.PvcNameData, MountPath: util.PvcMountPathJournal, SubPath: util.PvcNameJournal},
		{Name: util.PvcNameData, MountPath: util.PvcMountPathLogs, SubPath: util.PvcNameLogs},
		{Name: PvcNameDatabaseScripts, MountPath: PvcMountPathScripts, ReadOnly: true},
	})
}

// TestBuildStatefulSet_PersistentVolumeClaimSingle checks that one persistent volume claim is created that is mounted by
// 3 points
func TestBuildStatefulSet_PersistentVolumeClaimSingleStatic(t *testing.T) {
	labels := map[string]string{"app": "foo"}
	persistence := mdbv1.NewPersistenceBuilder("40G").SetStorageClass("fast").SetLabelSelector(labels)
	podSpec := mdbv1.NewPodSpecWrapperBuilder().SetSinglePersistence(persistence).Build().MongoDbPodSpec
	rs := mdbv1.NewReplicaSetBuilder().SetPersistent(nil).SetPodSpec(&podSpec).Build()
	set := DatabaseStatefulSet(*rs, ReplicaSetOptions(GetPodEnvOptions(), WithDefaultArchitecture(architectures.Static)), zap.S())

	checkPvClaims(t, set, []corev1.PersistentVolumeClaim{pvClaim(util.PvcNameData, "40G", new("fast"), labels)})

	checkMounts(t, set, []corev1.VolumeMount{
		{Name: util.PvMms, MountPath: util.PvcMmsHomeMountPath, SubPath: util.PvcMmsHome},
		{Name: util.PvMms, MountPath: util.PvcMountPathTmp, SubPath: util.PvcNameTmp},
		{Name: util.PvMms, MountPath: util.DefaultPvcMmsMountPath, SubPath: util.PvcMms},
		{Name: AgentAPIKeyVolumeName, MountPath: AgentAPIKeySecretPath},
		{Name: util.AgentSettingsVolume, MountPath: util.AgentSettingsPath, ReadOnly: true},
		{Name: util.PvcNameData, MountPath: util.PvcMountPathData, SubPath: util.PvcNameData},
		{Name: util.PvcNameData, MountPath: util.PvcMountPathJournal, SubPath: util.PvcNameJournal},
		{Name: util.PvcNameData, MountPath: util.PvcMountPathLogs, SubPath: util.PvcNameLogs},
		{Name: PvcNameDatabaseScripts, MountPath: PvcMountPathScripts, ReadOnly: false},
		{Name: initDatabaseVolumeName, MountPath: initDatabaseMountPath, ReadOnly: true},
	})
}

// TestBuildStatefulSet_PersistentVolumeClaimMultiple checks multiple volumes for multiple mounts. Note, that subpaths
// for mount points are not created (unlike in single mode)
func TestBuildStatefulSet_PersistentVolumeClaimMultiple(t *testing.T) {
	labels1 := map[string]string{"app": "bar"}
	labels2 := map[string]string{"app": "foo"}
	podSpec := mdbv1.NewPodSpecWrapperBuilder().SetMultiplePersistence(
		mdbv1.NewPersistenceBuilder("40G").SetStorageClass("fast"),
		mdbv1.NewPersistenceBuilder("3G").SetStorageClass("slow").SetLabelSelector(labels1),
		mdbv1.NewPersistenceBuilder("500M").SetStorageClass("fast").SetLabelSelector(labels2),
	).Build()

	mdb := mdbv1.NewReplicaSetBuilder().SetPersistent(nil).SetPodSpec(&podSpec.MongoDbPodSpec).Build()
	set := DatabaseStatefulSet(*mdb, ReplicaSetOptions(GetPodEnvOptions()), zap.S())

	checkPvClaims(t, set, []corev1.PersistentVolumeClaim{
		pvClaim(util.PvcNameData, "40G", new("fast"), nil),
		pvClaim(util.PvcNameJournal, "3G", new("slow"), labels1),
		pvClaim(util.PvcNameLogs, "500M", new("fast"), labels2),
	})

	checkMounts(t, set, []corev1.VolumeMount{
		{Name: util.PvMms, MountPath: util.PvcMmsHomeMountPath, SubPath: util.PvcMmsHome},
		{Name: util.PvMms, MountPath: util.PvcMountPathTmp, SubPath: util.PvcNameTmp},
		{Name: util.PvMms, MountPath: util.DefaultPvcMmsMountPath, SubPath: util.PvcMms},
		{Name: AgentAPIKeyVolumeName, MountPath: AgentAPIKeySecretPath},
		{Name: util.AgentSettingsVolume, MountPath: util.AgentSettingsPath, ReadOnly: true},
		{Name: util.PvcNameData, MountPath: util.PvcMountPathData},
		{Name: PvcNameDatabaseScripts, MountPath: PvcMountPathScripts, ReadOnly: true},
		{Name: util.PvcNameJournal, MountPath: util.PvcMountPathJournal},
		{Name: util.PvcNameLogs, MountPath: util.PvcMountPathLogs},
	})
}

// TestBuildStatefulSet_PersistentVolumeClaimMultipleDefaults checks the scenario when storage is provided only for one
// mount point. Default values are expected to be used for two others
func TestBuildStatefulSet_PersistentVolumeClaimMultipleDefaults(t *testing.T) {
	podSpec := mdbv1.NewPodSpecWrapperBuilder().SetMultiplePersistence(
		mdbv1.NewPersistenceBuilder("40G").SetStorageClass("fast"),
		nil,
		nil).
		Build()
	mdb := mdbv1.NewReplicaSetBuilder().SetPersistent(nil).SetPodSpec(&podSpec.MongoDbPodSpec).Build()
	set := DatabaseStatefulSet(*mdb, ReplicaSetOptions(GetPodEnvOptions()), zap.S())

	checkPvClaims(t, set, []corev1.PersistentVolumeClaim{
		pvClaim(util.PvcNameData, "40G", new("fast"), nil),
		pvClaim(util.PvcNameJournal, util.DefaultJournalStorageSize, nil, nil),
		pvClaim(util.PvcNameLogs, util.DefaultLogsStorageSize, nil, nil),
	})

	checkMounts(t, set, []corev1.VolumeMount{
		{Name: util.PvMms, MountPath: util.PvcMmsHomeMountPath, SubPath: util.PvcMmsHome},
		{Name: util.PvMms, MountPath: util.PvcMountPathTmp, SubPath: util.PvcNameTmp},
		{Name: util.PvMms, MountPath: util.DefaultPvcMmsMountPath, SubPath: util.PvcMms},
		{Name: AgentAPIKeyVolumeName, MountPath: AgentAPIKeySecretPath},
		{Name: util.AgentSettingsVolume, MountPath: util.AgentSettingsPath, ReadOnly: true},
		{Name: util.PvcNameData, MountPath: util.PvcMountPathData},
		{Name: PvcNameDatabaseScripts, MountPath: PvcMountPathScripts, ReadOnly: true},
		{Name: util.PvcNameJournal, MountPath: util.PvcMountPathJournal},
		{Name: util.PvcNameLogs, MountPath: util.PvcMountPathLogs},
	})
}

func TestBuildAppDbStatefulSetDefault(t *testing.T) {
	t.Setenv(util.OpsManagerMonitorAppDB, "false")
	om := omv1.NewOpsManagerBuilderDefault().Build()
	scaler := scalers.GetAppDBScaler(om, multicluster.LegacyCentralClusterName, 0, nil)
	appDbSts, err := AppDbStatefulSet(*om, &env.PodEnvVars{ProjectID: "abcd"}, AppDBStatefulSetOptions{}, scaler, appsv1.OnDeleteStatefulSetStrategyType, architectures.NonStatic, nil)
	assert.NoError(t, err)
	podSpecTemplate := appDbSts.Spec.Template.Spec
	assert.Len(t, podSpecTemplate.InitContainers, 1)
	assert.Len(t, podSpecTemplate.Containers, 2, "Should contain mongodb and agent")
	assert.Equal(t, "mongodb-agent", podSpecTemplate.Containers[0].Name)
	assert.Equal(t, "mongod", podSpecTemplate.Containers[1].Name)
}

func TestBasePodSpec_Affinity(t *testing.T) {
	nodeAffinity := defaultNodeAffinity()
	podAffinity := defaultPodAffinity()

	podSpec := mdbv1.NewPodSpecWrapperBuilder().
		SetNodeAffinity(nodeAffinity).
		SetPodAffinity(podAffinity).
		SetPodAntiAffinityTopologyKey("nodeId").
		Build()
	mdb := mdbv1.NewReplicaSetBuilder().
		SetName("s").
		SetPodSpec(&podSpec.MongoDbPodSpec).
		Build()
	sts := DatabaseStatefulSet(*mdb, ReplicaSetOptions(GetPodEnvOptions()), zap.S())

	spec := sts.Spec.Template.Spec
	assert.Equal(t, nodeAffinity, *spec.Affinity.NodeAffinity)
	assert.Equal(t, podAffinity, *spec.Affinity.PodAffinity)
	assert.Len(t, spec.Affinity.PodAntiAffinity.PreferredDuringSchedulingIgnoredDuringExecution, 1)
	assert.Len(t, spec.Affinity.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution, 0)
	term := spec.Affinity.PodAntiAffinity.PreferredDuringSchedulingIgnoredDuringExecution[0]
	assert.Equal(t, int32(100), term.Weight)
	assert.Equal(t, map[string]string{PodAntiAffinityLabelKey: "s"}, term.PodAffinityTerm.LabelSelector.MatchLabels)
	assert.Equal(t, "nodeId", term.PodAffinityTerm.TopologyKey)
}

// TestBasePodSpec_AntiAffinityDefaultTopology checks that the default topology key is created if the topology key is
// not specified
func TestBasePodSpec_AntiAffinityDefaultTopology(t *testing.T) {
	sts := DatabaseStatefulSet(*mdbv1.NewStandaloneBuilder().SetName("my-standalone").Build(), StandaloneOptions(GetPodEnvOptions()), zap.S())

	spec := sts.Spec.Template.Spec
	term := spec.Affinity.PodAntiAffinity.PreferredDuringSchedulingIgnoredDuringExecution[0]
	assert.Equal(t, int32(100), term.Weight)
	assert.Equal(t, map[string]string{PodAntiAffinityLabelKey: "my-standalone"}, term.PodAffinityTerm.LabelSelector.MatchLabels)
	assert.Equal(t, util.DefaultAntiAffinityTopologyKey, term.PodAffinityTerm.TopologyKey)
}

// TestBasePodSpec_ImagePullSecrets verifies that 'spec.ImagePullSecrets' is created only if env variable
// IMAGE_PULL_SECRETS is non-empty
func TestBasePodSpec_ImagePullSecrets(t *testing.T) {
	// Cleaning the state (there is no tear down in go test :( )
	defer mock.InitDefaultEnvVariables()

	sts := DatabaseStatefulSet(*mdbv1.NewStandaloneBuilder().Build(), StandaloneOptions(GetPodEnvOptions()), zap.S())

	template := sts.Spec.Template
	assert.Nil(t, template.Spec.ImagePullSecrets)

	t.Setenv(util.ImagePullSecrets, "")
	sts = DatabaseStatefulSet(*mdbv1.NewStandaloneBuilder().Build(), StandaloneOptions(GetPodEnvOptions()), zap.S())
	assert.Nil(t, sts.Spec.Template.Spec.ImagePullSecrets)

	t.Setenv(util.ImagePullSecrets, "foo")

	sts = DatabaseStatefulSet(*mdbv1.NewStandaloneBuilder().Build(), StandaloneOptions(GetPodEnvOptions()), zap.S())

	template = sts.Spec.Template
	assert.Equal(t, []corev1.LocalObjectReference{{Name: "foo"}}, template.Spec.ImagePullSecrets)
}

func TestMemberPodSpec_ImagePullSecrets(t *testing.T) {
	t.Setenv(util.ImagePullSecrets, "operator-pull-secret")
	for _, tt := range []struct {
		name                string
		overridePullSecrets bool
		wantPullSecrets     []corev1.LocalObjectReference
	}{
		{name: "operator env is used without a pod override", wantPullSecrets: []corev1.LocalObjectReference{{Name: "operator-pull-secret"}}},
		{name: "pod override takes precedence", overridePullSecrets: true, wantPullSecrets: []corev1.LocalObjectReference{{Name: "user-pull-secret"}}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			mdb := mdbv1.NewReplicaSetBuilder().Build()
			options := []func(*DatabaseStatefulSetOptions){
				GetPodEnvOptions(),
				func(options *DatabaseStatefulSetOptions) {
					options.ServiceAccountName = "mck-member-database-pods"
				},
			}
			if tt.overridePullSecrets {
				options = append(options, func(options *DatabaseStatefulSetOptions) {
					options.StatefulSetSpecOverride = &appsv1.StatefulSetSpec{
						Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
							ImagePullSecrets: []corev1.LocalObjectReference{{Name: "user-pull-secret"}},
						}},
					}
				})
			}

			sts := DatabaseStatefulSet(*mdb, ReplicaSetOptions(options...), zap.S())

			assert.Equal(t, "mck-member-database-pods", sts.Spec.Template.Spec.ServiceAccountName)
			assert.Equal(t, tt.wantPullSecrets, sts.Spec.Template.Spec.ImagePullSecrets)
		})
	}
}

// TestBasePodSpec_TerminationGracePeriodSeconds verifies that the TerminationGracePeriodSeconds is set to 600 seconds
func TestBasePodSpec_TerminationGracePeriodSeconds(t *testing.T) {
	sts := DatabaseStatefulSet(*mdbv1.NewReplicaSetBuilder().Build(), ReplicaSetOptions(GetPodEnvOptions()), zap.S())
	assert.Equal(t, new(int64(600)), sts.Spec.Template.Spec.TerminationGracePeriodSeconds)
}

func checkPvClaims(t *testing.T, set appsv1.StatefulSet, expectedClaims []corev1.PersistentVolumeClaim) {
	assert.Len(t, set.Spec.VolumeClaimTemplates, len(expectedClaims))

	for i, c := range expectedClaims {
		assert.Equal(t, c, set.Spec.VolumeClaimTemplates[i])
	}
}

func checkMounts(t *testing.T, set appsv1.StatefulSet, expectedMounts []corev1.VolumeMount) {
	assert.Len(t, set.Spec.Template.Spec.Containers[0].VolumeMounts, len(expectedMounts))

	for i, c := range expectedMounts {
		assert.Equal(t, c, set.Spec.Template.Spec.Containers[0].VolumeMounts[i])
	}
}

func pvClaim(pvName, size string, storageClass *string, labels map[string]string) corev1.PersistentVolumeClaim {
	quantity, _ := resource.ParseQuantity(size)
	expectedClaim := corev1.PersistentVolumeClaim{
		Name: pvName,
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceStorage: quantity},
			},
			StorageClassName: storageClass,
		},
	}
	if len(labels) > 0 {
		expectedClaim.Spec.Selector = &metav1.LabelSelector{MatchLabels: labels}
	}
	return expectedClaim
}

func TestDefaultPodSpec_SecurityContext(t *testing.T) {
	defer mock.InitDefaultEnvVariables()

	sts := DatabaseStatefulSet(*mdbv1.NewStandaloneBuilder().Build(), StandaloneOptions(GetPodEnvOptions()), zap.S())

	spec := sts.Spec.Template.Spec
	assert.Len(t, spec.InitContainers, 1)
	assert.NotNil(t, spec.SecurityContext)
	assert.NotNil(t, spec.InitContainers[0].SecurityContext)
	assert.Equal(t, new(int64(util.FsGroup)), spec.SecurityContext.FSGroup)
	assert.Equal(t, new(int64(util.RunAsUser)), spec.SecurityContext.RunAsUser)
	assert.Equal(t, new(true), spec.SecurityContext.RunAsNonRoot)
	assert.Equal(t, new(true), spec.InitContainers[0].SecurityContext.ReadOnlyRootFilesystem)
	assert.Equal(t, new(false), spec.InitContainers[0].SecurityContext.AllowPrivilegeEscalation)

	t.Setenv(util.ManagedSecurityContextEnv, "true")

	sts = DatabaseStatefulSet(*mdbv1.NewStandaloneBuilder().Build(), StandaloneOptions(GetPodEnvOptions()), zap.S())
	assert.Nil(t, sts.Spec.Template.Spec.SecurityContext)
}

func TestPodSpec_Requirements(t *testing.T) {
	podSpec := mdbv1.NewPodSpecWrapperBuilder().
		SetCpuRequests("0.1").
		SetMemoryRequest("512M").
		SetCpuLimit("0.3").
		SetMemoryLimit("1012M").
		Build()

	sts := DatabaseStatefulSet(*mdbv1.NewReplicaSetBuilder().SetPodSpec(&podSpec.MongoDbPodSpec).Build(), ReplicaSetOptions(GetPodEnvOptions()), zap.S())

	podSpecTemplate := sts.Spec.Template
	container := podSpecTemplate.Spec.Containers[0]

	expectedLimits := corev1.ResourceList{corev1.ResourceCPU: ParseQuantityOrZero("0.3"), corev1.ResourceMemory: ParseQuantityOrZero("1012M")}
	expectedRequests := corev1.ResourceList{corev1.ResourceCPU: ParseQuantityOrZero("0.1"), corev1.ResourceMemory: ParseQuantityOrZero("512M")}
	assert.Equal(t, expectedLimits, container.Resources.Limits)
	assert.Equal(t, expectedRequests, container.Resources.Requests)
}

func defaultPodVars() *env.PodEnvVars {
	return &env.PodEnvVars{BaseURL: "http://localhost:8080", ProjectID: "myProject", User: "user@some.com"}
}

// assertAgentDownloadMount asserts that exactly one volume mount uses the agent
// empty-dir volume with the download-base subpath, mounted at expectedPath.
func assertAgentDownloadMount(t *testing.T, set appsv1.StatefulSet, expectedPath string) {
	found := false
	for _, c := range set.Spec.Template.Spec.Containers {
		for _, m := range c.VolumeMounts {
			if m.Name == util.PvMms && m.SubPath == util.PvcMms {
				assert.Equal(t, expectedPath, m.MountPath, "agent download volume mount path")
				found = true
			}
		}
	}
	assert.True(t, found, "expected an agent download volume mount (%s/%s)", util.PvMms, util.PvcMms)
}

func TestBuildStatefulSet_CustomDownloadBase(t *testing.T) {
	rs := mdbv1.NewReplicaSetBuilder().Build()
	rs.Spec.DownloadBase = "/custom/download/base"

	set := DatabaseStatefulSet(*rs, ReplicaSetOptions(GetPodEnvOptions(), WithDefaultArchitecture(architectures.NonStatic)), zap.S())

	assertAgentDownloadMount(t, set, "/custom/download/base")
}

func TestBuildStatefulSet_DefaultDownloadBase(t *testing.T) {
	rs := mdbv1.NewReplicaSetBuilder().Build()

	set := DatabaseStatefulSet(*rs, ReplicaSetOptions(GetPodEnvOptions(), WithDefaultArchitecture(architectures.NonStatic)), zap.S())

	assertAgentDownloadMount(t, set, util.DefaultPvcMmsMountPath)
}

func TestPodAntiAffinityOverride(t *testing.T) {
	podAntiAffinity := defaultPodAntiAffinity()

	podSpec := mdbv1.NewPodSpecWrapperBuilder().Build()

	// override pod Anti Affinity
	podSpec.PodTemplateWrapper.PodTemplate.Spec.Affinity.PodAntiAffinity = &podAntiAffinity

	mdb := mdbv1.NewReplicaSetBuilder().
		SetName("s").
		SetPodSpec(&podSpec.MongoDbPodSpec).
		Build()
	sts := DatabaseStatefulSet(*mdb, ReplicaSetOptions(GetPodEnvOptions()), zap.S())
	spec := sts.Spec.Template.Spec
	assert.Equal(t, podAntiAffinity, *spec.Affinity.PodAntiAffinity)
}
