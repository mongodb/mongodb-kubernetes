package operator

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"k8s.io/apimachinery/pkg/api/equality"
	"sigs.k8s.io/controller-runtime/pkg/client"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiErrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	mdbv1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/mdb"
	"github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/status"
	"github.com/mongodb/mongodb-kubernetes/controllers/om"
	"github.com/mongodb/mongodb-kubernetes/controllers/om/process"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/construct"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/mock"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/recovery"
	"github.com/mongodb/mongodb-kubernetes/pkg/dns"
	"github.com/mongodb/mongodb-kubernetes/pkg/kube"
	kubernetesClient "github.com/mongodb/mongodb-kubernetes/pkg/kube/client"
	"github.com/mongodb/mongodb-kubernetes/pkg/multicluster"
	"github.com/mongodb/mongodb-kubernetes/pkg/test"
	"github.com/mongodb/mongodb-kubernetes/pkg/util/architectures"
)

var shardedStaticGAAnnotations = map[string]string{architectures.ArchitectureAnnotation: string(architectures.StaticGA)}

// shardedStaticGAReconcileUntilRunning reconciles until the resource is Running. After each pass it creates the
// member pods the StatefulSets are waiting for, as Kubernetes would.
func shardedStaticGAReconcileUntilRunning(ctx context.Context, t *testing.T, reconciler *ReconcileMongoDbShardedCluster, kubeClient client.Client, sc *mdbv1.MongoDB, memberClients []client.Client) {
	t.Helper()
	for range 30 {
		_, err := reconciler.Reconcile(ctx, requestFromObject(sc))
		require.NoError(t, err)
		require.NoError(t, kubeClient.Get(ctx, sc.ObjectKey(), sc))
		if sc.Status.Phase == status.PhaseRunning {
			return
		}
		for _, c := range memberClients {
			shardedStaticGACreatePods(ctx, t, c)
		}
	}
	require.FailNow(t, "sharded cluster did not reach Running", "phase %s: %s", sc.Status.Phase, sc.Status.Message)
}

// shardedStaticGACreatePods creates the pods of every StatefulSet that has none yet, on its update revision.
func shardedStaticGACreatePods(ctx context.Context, t *testing.T, c client.Client) {
	t.Helper()
	stsList := &appsv1.StatefulSetList{}
	require.NoError(t, c.List(ctx, stsList, client.InNamespace(mock.TestNamespace)))
	for i := range stsList.Items {
		var sts appsv1.StatefulSet
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(&stsList.Items[i]), &sts))
		pods := &corev1.PodList{}
		require.NoError(t, c.List(ctx, pods, client.InNamespace(sts.Namespace), client.MatchingLabels(sts.Spec.Selector.MatchLabels)))
		if len(pods.Items) > 0 {
			continue
		}
		for index := range int(*sts.Spec.Replicas) {
			pod := restartTestMemberPod(&sts, index, sts.Status.UpdateRevision, true)
			require.NoError(t, c.Create(ctx, &pod))
		}
	}
}

// shardedStaticGAReportMembers makes the mocked connection report every pod as a member at goal, except the pods
// named in prepared, which wait for their replacement, and the pods named in notAtGoal, which have not reached the
// goal version. The report is read on every call so it follows the pods and the maps.
func shardedStaticGAReportMembers(t *testing.T, conn *om.MockedOmConnection, hosts []string, agentHostname func(pod string) string, memberClients []client.Client, prepared, notAtGoal map[string]bool) {
	t.Helper()
	conn.AddHosts(hosts)
	listPods := func() []corev1.Pod {
		var pods []corev1.Pod
		for _, c := range memberClients {
			list := &corev1.PodList{}
			require.NoError(t, c.List(context.Background(), list, client.InNamespace(mock.TestNamespace)))
			pods = append(pods, list.Items...)
		}
		return pods
	}
	conn.ReadAutomationStatusFunc = func() (*om.AutomationStatus, error) {
		var processes []om.ProcessStatus
		for _, pod := range listPods() {
			if prepared[pod.Name] {
				processes = append(processes, restartTestPreparedProcess(pod.Name))
			} else if notAtGoal[pod.Name] {
				// The wait matches processes by their AC name, which carries the k8s/<namespace> prefix.
				processes = append(processes, om.ProcessStatus{Name: process.PodNameToProcessName(pod.Name, pod.Namespace), Hostname: pod.Name, LastGoalVersionAchieved: restartTestGoalVersion - 1})
			} else {
				processes = append(processes, restartTestAtGoalProcess(pod.Name))
			}
		}
		return &om.AutomationStatus{GoalVersion: restartTestGoalVersion, Processes: processes}, nil
	}
	// Ops Manager keeps an agent registered after its pod is deleted, until the replacement pod reports in.
	agentHostnames := map[string]string{}
	conn.ReadAutomationAgentsFunc = func(int) (om.Paginated, error) {
		for _, pod := range listPods() {
			agentHostnames[pod.Name] = agentHostname(pod.Name)
		}
		var agents []om.AgentStatus
		for _, hostname := range agentHostnames {
			agents = append(agents, om.AgentStatus{Hostname: hostname, LastConf: time.Now().Format(time.RFC3339), TypeName: "AUTOMATION"})
		}
		return om.AutomationAgentStatusResponse{AutomationAgents: agents}, nil
	}
}

// shardedStaticGAExpectedHosts are the FQDNs of every config server, shard and mongos pod of a single-cluster resource.
func shardedStaticGAExpectedHosts(sc *mdbv1.MongoDB) []string {
	var hosts []string
	add := func(stsName, service string, replicas int) {
		h, _ := dns.GetDNSNames(stsName, service, sc.Namespace, sc.Spec.GetClusterDomain(), replicas, nil)
		hosts = append(hosts, h...)
	}
	add(sc.MongosRsName(), sc.ServiceName(), sc.Spec.MongosCount)
	add(sc.ConfigRsName(), sc.ConfigSrvServiceName(), sc.Spec.ConfigServerCount)
	for i := range sc.Spec.ShardCount {
		add(sc.ShardName(i), sc.ShardServiceName(), sc.Spec.MongodsPerShardCount)
	}
	return hosts
}

// shardedStaticGAHostnameOf maps a single-cluster pod to its expected FQDN.
func shardedStaticGAHostnameOf(hosts []string) func(pod string) string {
	return func(pod string) string {
		return hosts[slices.IndexFunc(hosts, func(h string) bool { return strings.HasPrefix(h, pod+".") })]
	}
}

// shardedStaticGAStatefulSetName is the StatefulSet of a process: its pod name without the ordinal.
func shardedStaticGAStatefulSetName(hostname string) string {
	pod := strings.TrimSuffix(strings.Split(hostname, ".")[0], "-svc")
	return pod[:strings.LastIndex(pod, "-")]
}

func TestShardedClusterStaticGAPublishesDesiredRevisions(t *testing.T) {
	ctx := context.Background()
	sc := test.DefaultClusterBuilder().SetAnnotations(shardedStaticGAAnnotations).Build()
	reconciler, _, kubeClient, omConnectionFactory, err := defaultShardedClusterReconciler(ctx, nil, "", "", sc, nil, testBackupEnableDelay, architectures.NonStatic)
	require.NoError(t, err)
	omConnectionFactory.SetPostCreateHook(func(conn om.Connection) {
		shardedStaticGAReportMembers(t, conn.(*om.MockedOmConnection), shardedStaticGAExpectedHosts(sc), shardedStaticGAHostnameOf(shardedStaticGAExpectedHosts(sc)), []client.Client{kubeClient}, map[string]bool{}, map[string]bool{})
	})

	shardedStaticGAReconcileUntilRunning(ctx, t, reconciler, kubeClient, sc, []client.Client{kubeClient})

	processes := omConnectionFactory.GetConnection().(*om.MockedOmConnection).GetProcesses()
	require.NotEmpty(t, processes)
	for _, p := range processes {
		var sts appsv1.StatefulSet
		require.NoError(t, kubeClient.Get(ctx, kube.ObjectKey(sc.Namespace, shardedStaticGAStatefulSetName(p.HostName())), &sts))
		assert.Equal(t, sts.Status.UpdateRevision, p[om.DesiredInfraRevisionField], p.Name())
	}
}

func TestShardedClusterNonStaticHasNoHandshake(t *testing.T) {
	ctx := context.Background()
	sc := test.DefaultClusterBuilder().Build()
	reconciler, _, kubeClient, omConnectionFactory, err := defaultShardedClusterReconciler(ctx, nil, "", "", sc, nil, testBackupEnableDelay, architectures.NonStatic)
	require.NoError(t, err)
	omConnectionFactory.SetPostCreateHook(func(conn om.Connection) {
		shardedStaticGAReportMembers(t, conn.(*om.MockedOmConnection), shardedStaticGAExpectedHosts(sc), shardedStaticGAHostnameOf(shardedStaticGAExpectedHosts(sc)), []client.Client{kubeClient}, map[string]bool{}, map[string]bool{})
	})

	shardedStaticGAReconcileUntilRunning(ctx, t, reconciler, kubeClient, sc, []client.Client{kubeClient})

	stsList := &appsv1.StatefulSetList{}
	require.NoError(t, kubeClient.List(ctx, stsList, client.InNamespace(sc.Namespace)))
	require.NotEmpty(t, stsList.Items)
	for _, sts := range stsList.Items {
		assert.NotEqual(t, appsv1.OnDeleteStatefulSetStrategyType, sts.Spec.UpdateStrategy.Type, sts.Name)
		assert.False(t, construct.HasAgentInfraRevisionEnv(sts), sts.Name)
	}
	for _, p := range omConnectionFactory.GetConnection().(*om.MockedOmConnection).GetProcesses() {
		assert.NotContains(t, p, om.DesiredInfraRevisionField, p.Name())
	}
}

// TestShardedClusterStaticGARolloutCoordination checks that each group of a static-ga sharded cluster restarts its own
// prepared pod within one reconcile, and that the reconcile stays Pending with the rollout message until they are replaced.
func TestShardedClusterStaticGARolloutCoordination(t *testing.T) {
	ctx := context.Background()
	newSC := func() *mdbv1.MongoDB {
		return test.DefaultClusterBuilder().SetAnnotations(shardedStaticGAAnnotations).Build()
	}
	sc := newSC()
	configPod := func(i int) string { return fmt.Sprintf("%s-%d", sc.ConfigRsName(), i) }
	shardPod := sc.ShardName(0) + "-0"

	tests := []struct {
		name            string
		prepared        []string
		expectedDeleted []string
		expectedKept    []string
	}{
		{
			name:            "the config server pod is replaced and shard 0 waits for the config server tier",
			prepared:        []string{configPod(0), shardPod},
			expectedDeleted: []string{configPod(0)},
			expectedKept:    []string{configPod(1), shardPod},
		},
		{
			name:            "two prepared pods of one group are replaced one per pass, lowest ordinal first",
			prepared:        []string{configPod(0), configPod(1)},
			expectedDeleted: []string{configPod(0)},
			expectedKept:    []string{configPod(1)},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sc := newSC()
			reconciler, _, kubeClient, omConnectionFactory, err := defaultShardedClusterReconciler(ctx, nil, "", "", sc, nil, testBackupEnableDelay, architectures.NonStatic)
			require.NoError(t, err)
			memberClients := []client.Client{kubeClient}
			prepared := map[string]bool{}
			omConnectionFactory.SetPostCreateHook(func(conn om.Connection) {
				shardedStaticGAReportMembers(t, conn.(*om.MockedOmConnection), shardedStaticGAExpectedHosts(sc), shardedStaticGAHostnameOf(shardedStaticGAExpectedHosts(sc)), memberClients, prepared, map[string]bool{})
			})
			shardedStaticGAReconcileUntilRunning(ctx, t, reconciler, kubeClient, sc, memberClients)

			// A template change produces a new revision: the prepared pods stay on the previous one.
			for _, name := range tt.prepared {
				var pod corev1.Pod
				require.NoError(t, kubeClient.Get(ctx, kube.ObjectKey(sc.Namespace, name), &pod))
				pod.Labels[controllerRevisionHashLabel] = restartTestOldRevision
				require.NoError(t, kubeClient.Update(ctx, &pod))
				prepared[name] = true
			}

			_, err = reconciler.Reconcile(ctx, requestFromObject(sc))
			require.NoError(t, err)
			require.NoError(t, kubeClient.Get(ctx, sc.ObjectKey(), sc))
			assert.Equal(t, status.PhasePending, sc.Status.Phase)
			assert.Contains(t, sc.Status.Message, "is rolling out revision")

			for _, name := range tt.expectedDeleted {
				assert.True(t, apiErrors.IsNotFound(kubeClient.Get(ctx, kube.ObjectKey(sc.Namespace, name), &corev1.Pod{})), name)
			}
			for _, name := range tt.expectedKept {
				assert.NoError(t, kubeClient.Get(ctx, kube.ObjectKey(sc.Namespace, name), &corev1.Pod{}), name)
			}
		})
	}
}

// TestShardedClusterStaticGAMultiClusterDesiredRevisions checks that every process gets the update revision of the
// StatefulSet its pod belongs to, in its own member cluster.
func TestShardedClusterStaticGAMultiClusterDesiredRevisions(t *testing.T) {
	ctx := context.Background()
	memberClusters := test.NewMemberClusters(
		test.MemberClusterDetails{ClusterName: "member-cluster-1", ShardMap: []int{2, 3}, NumberOfConfigServers: 2, NumberOfMongoses: 2},
		test.MemberClusterDetails{ClusterName: "member-cluster-2", ShardMap: []int{2, 3}, NumberOfConfigServers: 1, NumberOfMongoses: 1},
	)
	sc := test.DefaultClusterBuilder().WithMultiClusterSetup(memberClusters).SetAnnotations(shardedStaticGAAnnotations).Build()

	omConnectionFactory := om.NewDefaultCachedOMConnectionFactory()
	fakeClient := mock.NewEmptyFakeClientBuilder().WithObjects(sc).WithObjects(mock.GetDefaultResources()...).Build()
	kubeClient := kubernetesClient.NewClient(fakeClient)
	memberClusterMap := getFakeMultiClusterMapWithConfiguredInterceptor(memberClusters.ClusterNames, omConnectionFactory, true, true)
	reconciler, _, err := newShardedClusterReconcilerForMultiCluster(ctx, false, architectures.StaticGA, sc, memberClusterMap, kubeClient, omConnectionFactory)
	require.NoError(t, err)
	// Multi-cluster pods are reachable through their own service; the operator expects these names.
	agentHostname := func(pod string) string { return pod + "-svc." + sc.Namespace + ".svc.cluster.local" }

	var memberClients []client.Client
	for _, name := range memberClusters.ClusterNames {
		memberClients = append(memberClients, memberClusterMap[name])
	}
	omConnectionFactory.SetPostCreateHook(func(conn om.Connection) {
		shardedStaticGAReportMembers(t, conn.(*om.MockedOmConnection), nil, agentHostname, memberClients, map[string]bool{}, map[string]bool{})
	})

	shardedStaticGAReconcileUntilRunning(ctx, t, reconciler, kubeClient, sc, memberClients)

	processes := omConnectionFactory.GetConnection().(*om.MockedOmConnection).GetProcesses()
	require.NotEmpty(t, processes)
	for _, p := range processes {
		stsName := shardedStaticGAStatefulSetName(p.HostName())
		var expected string
		for _, c := range memberClients {
			var sts appsv1.StatefulSet
			if err := c.Get(ctx, kube.ObjectKey(sc.Namespace, stsName), &sts); err == nil {
				expected = sts.Status.UpdateRevision
			}
		}
		require.NotEmpty(t, expected, stsName)
		assert.Equal(t, expected, p[om.DesiredInfraRevisionField], p.Name())
	}
}

// TestShardedClusterStaticGAFirstDeploymentCreatesAllTiers checks that the first reconcile of a new static-ga sharded
// cluster creates the StatefulSets of every tier without waiting for pods, and that the automation config is published
// once the pods exist.
func TestShardedClusterStaticGAFirstDeploymentCreatesAllTiers(t *testing.T) {
	ctx := context.Background()
	sc := test.DefaultClusterBuilder().SetAnnotations(shardedStaticGAAnnotations).Build()
	// The builder seeds the status with the desired sizes; a new cluster has none until its first reconcile.
	sc.Status.MongodbShardedClusterSizeConfig = status.MongodbShardedClusterSizeConfig{}
	reconciler, _, kubeClient, omConnectionFactory, err := defaultShardedClusterReconciler(ctx, nil, "", "", sc, nil, testBackupEnableDelay, architectures.NonStatic)
	require.NoError(t, err)
	omConnectionFactory.SetPostCreateHook(func(conn om.Connection) {
		shardedStaticGAReportMembers(t, conn.(*om.MockedOmConnection), shardedStaticGAExpectedHosts(sc), shardedStaticGAHostnameOf(shardedStaticGAExpectedHosts(sc)), []client.Client{kubeClient}, map[string]bool{}, map[string]bool{})
	})

	_, err = reconciler.Reconcile(ctx, requestFromObject(sc))
	require.NoError(t, err)
	require.NoError(t, kubeClient.Get(ctx, sc.ObjectKey(), sc))
	assert.NotContains(t, sc.Status.Message, "not all pods are ready")
	assert.NotContains(t, sc.Status.Message, "rolling out")

	stsList := &appsv1.StatefulSetList{}
	require.NoError(t, kubeClient.List(ctx, stsList, client.InNamespace(sc.Namespace)))
	names := make([]string, 0, len(stsList.Items))
	for _, sts := range stsList.Items {
		names = append(names, sts.Name)
	}
	expected := []string{sc.ConfigRsName(), sc.MongosRsName()}
	for i := range sc.Spec.ShardCount {
		expected = append(expected, sc.ShardName(i))
	}
	assert.ElementsMatch(t, expected, names)

	shardedStaticGAReconcileUntilRunning(ctx, t, reconciler, kubeClient, sc, []client.Client{kubeClient})
	assert.NotEmpty(t, omConnectionFactory.GetConnection().(*om.MockedOmConnection).GetProcesses())
}

// shardedStaticGATiers lists the StatefulSets of each tier of a single-cluster sharded cluster.
func shardedStaticGATiers(sc *mdbv1.MongoDB) map[shardedTier][]string {
	tiers := map[shardedTier][]string{tierConfigServers: {sc.ConfigRsName()}, tierMongos: {sc.MongosRsName()}}
	for i := range sc.Spec.ShardCount {
		tiers[tierShards] = append(tiers[tierShards], sc.ShardName(i))
	}
	return tiers
}

// shardedStaticGAStatefulSet returns the StatefulSet of a single-cluster sharded cluster as the test reads it.
func shardedStaticGAStatefulSet(ctx context.Context, t *testing.T, c client.Client, name string) appsv1.StatefulSet {
	t.Helper()
	var sts appsv1.StatefulSet
	require.NoError(t, c.Get(ctx, kube.ObjectKey(mock.TestNamespace, name), &sts))
	return sts
}

// shardedStaticGASetPods labels every pod of a StatefulSet with a revision and sets its Ready condition.
func shardedStaticGASetPods(ctx context.Context, t *testing.T, c client.Client, stsName, revision string, ready bool) {
	t.Helper()
	sts := shardedStaticGAStatefulSet(ctx, t, c, stsName)
	pods := &corev1.PodList{}
	require.NoError(t, c.List(ctx, pods, client.InNamespace(sts.Namespace), client.MatchingLabels(sts.Spec.Selector.MatchLabels)))
	readyStatus := corev1.ConditionFalse
	if ready {
		readyStatus = corev1.ConditionTrue
	}
	for i := range pods.Items {
		pods.Items[i].Labels[controllerRevisionHashLabel] = revision
		require.NoError(t, c.Update(ctx, &pods.Items[i]))
		pods.Items[i].Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: readyStatus}}
		require.NoError(t, c.Status().Update(ctx, &pods.Items[i]))
	}
}

// shardedStaticGAPodsOutdated labels the pods of every StatefulSet of the tiers on the previous revision.
func shardedStaticGAPodsOutdated(ctx context.Context, t *testing.T, c client.Client, names []string) {
	t.Helper()
	for _, name := range names {
		shardedStaticGASetPods(ctx, t, c, name, restartTestOldRevision, true)
	}
}

// shardedStaticGAPodsUpdated puts the pods of every StatefulSet of the tier on their update revision.
func shardedStaticGAPodsUpdated(ctx context.Context, t *testing.T, c client.Client, names []string, ready bool) {
	t.Helper()
	for _, name := range names {
		sts := shardedStaticGAStatefulSet(ctx, t, c, name)
		shardedStaticGASetPods(ctx, t, c, name, sts.Status.UpdateRevision, ready)
	}
}

// shardedStaticGATemplateChanged reports whether the pod template of the StatefulSet differs from before.
func shardedStaticGATemplateChanged(ctx context.Context, t *testing.T, c client.Client, name string, before corev1.PodTemplateSpec) bool {
	t.Helper()
	sts := shardedStaticGAStatefulSet(ctx, t, c, name)
	return !equality.Semantic.DeepEqual(before, sts.Spec.Template)
}

// shardedStaticGAUpgrade changes the version of the resource, which changes the pod template of every tier.
func shardedStaticGAUpgrade(ctx context.Context, t *testing.T, kubeClient client.Client, sc *mdbv1.MongoDB, version string) {
	t.Helper()
	require.NoError(t, kubeClient.Get(ctx, sc.ObjectKey(), sc))
	sc.Spec.Version = version
	require.NoError(t, kubeClient.Update(ctx, sc))
}

// TestShardedClusterStaticGATiersRollOutInOrder checks that a template change reaches one tier at a time: a tier gets the
// new template only once the tier before it has every pod updated and ready.
func TestShardedClusterStaticGATiersRollOutInOrder(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name          string
		baseVersion   string
		targetVersion string
		expectedOrder []shardedTier
	}{
		{
			name:          "an upgrade rolls out config servers, then shards, then mongos",
			baseVersion:   "3.6.4",
			targetVersion: "3.6.5",
			expectedOrder: []shardedTier{tierConfigServers, tierShards, tierMongos},
		},
		{
			name:          "a downgrade rolls out mongos, then shards, then config servers",
			baseVersion:   "3.6.5",
			targetVersion: "3.6.4",
			expectedOrder: []shardedTier{tierMongos, tierShards, tierConfigServers},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sc := test.DefaultClusterBuilder().SetVersion(tt.baseVersion).SetAnnotations(shardedStaticGAAnnotations).Build()
			reconciler, _, kubeClient, omConnectionFactory, err := defaultShardedClusterReconciler(ctx, nil, "", "", sc, nil, testBackupEnableDelay, architectures.NonStatic)
			require.NoError(t, err)
			omConnectionFactory.SetPostCreateHook(func(conn om.Connection) {
				shardedStaticGAReportMembers(t, conn.(*om.MockedOmConnection), shardedStaticGAExpectedHosts(sc), shardedStaticGAHostnameOf(shardedStaticGAExpectedHosts(sc)), []client.Client{kubeClient}, map[string]bool{}, map[string]bool{})
			})
			shardedStaticGAReconcileUntilRunning(ctx, t, reconciler, kubeClient, sc, []client.Client{kubeClient})

			tiers := shardedStaticGATiers(sc)
			before := map[string]corev1.PodTemplateSpec{}
			for _, names := range tiers {
				for _, name := range names {
					before[name] = shardedStaticGAStatefulSet(ctx, t, kubeClient, name).Spec.Template
				}
			}
			shardedStaticGAUpgrade(ctx, t, kubeClient, sc, tt.targetVersion)
			shardedStaticGAPodsOutdated(ctx, t, kubeClient, slices.Concat(tiers[tierConfigServers], tiers[tierShards], tiers[tierMongos]))

			for i, tier := range tt.expectedOrder {
				_, err := reconciler.Reconcile(ctx, requestFromObject(sc))
				require.NoError(t, err)
				for changedTier, names := range tiers {
					for _, name := range names {
						expectChanged := slices.Contains(tt.expectedOrder[:i+1], changedTier)
						assert.Equal(t, expectChanged, shardedStaticGATemplateChanged(ctx, t, kubeClient, name, before[name]), "step %d: %s", i, name)
					}
				}
				shardedStaticGAPodsUpdated(ctx, t, kubeClient, tiers[tier], true)
			}
		})
	}
}

// TestShardedClusterStaticGATierWaitsForReadyPods checks that a config server pod that is updated but not Ready holds
// the shards back until it is Ready.
func TestShardedClusterStaticGATierWaitsForReadyPods(t *testing.T) {
	ctx := context.Background()
	sc := test.DefaultClusterBuilder().SetVersion("3.6.4").SetAnnotations(shardedStaticGAAnnotations).Build()
	reconciler, _, kubeClient, omConnectionFactory, err := defaultShardedClusterReconciler(ctx, nil, "", "", sc, nil, testBackupEnableDelay, architectures.NonStatic)
	require.NoError(t, err)
	omConnectionFactory.SetPostCreateHook(func(conn om.Connection) {
		shardedStaticGAReportMembers(t, conn.(*om.MockedOmConnection), shardedStaticGAExpectedHosts(sc), shardedStaticGAHostnameOf(shardedStaticGAExpectedHosts(sc)), []client.Client{kubeClient}, map[string]bool{}, map[string]bool{})
	})
	shardedStaticGAReconcileUntilRunning(ctx, t, reconciler, kubeClient, sc, []client.Client{kubeClient})

	tiers := shardedStaticGATiers(sc)
	shardTemplate := shardedStaticGAStatefulSet(ctx, t, kubeClient, tiers[tierShards][0]).Spec.Template
	shardedStaticGAUpgrade(ctx, t, kubeClient, sc, "3.6.5")
	shardedStaticGAPodsOutdated(ctx, t, kubeClient, slices.Concat(tiers[tierConfigServers], tiers[tierShards], tiers[tierMongos]))

	shardedStaticGAPodsUpdated(ctx, t, kubeClient, tiers[tierConfigServers], false)
	_, err = reconciler.Reconcile(ctx, requestFromObject(sc))
	require.NoError(t, err)
	assert.False(t, shardedStaticGATemplateChanged(ctx, t, kubeClient, tiers[tierShards][0], shardTemplate), "shards must wait for the config servers to be Ready")

	shardedStaticGAPodsUpdated(ctx, t, kubeClient, tiers[tierConfigServers], true)
	_, err = reconciler.Reconcile(ctx, requestFromObject(sc))
	require.NoError(t, err)
	assert.True(t, shardedStaticGATemplateChanged(ctx, t, kubeClient, tiers[tierShards][0], shardTemplate))
}

// TestShardedClusterStaticGARevisionWriteIsPerGroup checks that a group's desired revisions reach the automation config
// before its pods are replaced, and that the write touches nothing else in the deployment.
func TestShardedClusterStaticGARevisionWriteIsPerGroup(t *testing.T) {
	ctx := context.Background()
	sc := test.DefaultClusterBuilder().SetAnnotations(shardedStaticGAAnnotations).Build()
	reconciler, _, kubeClient, omConnectionFactory, err := defaultShardedClusterReconciler(ctx, nil, "", "", sc, nil, testBackupEnableDelay, architectures.NonStatic)
	require.NoError(t, err)
	omConnectionFactory.SetPostCreateHook(func(conn om.Connection) {
		shardedStaticGAReportMembers(t, conn.(*om.MockedOmConnection), shardedStaticGAExpectedHosts(sc), shardedStaticGAHostnameOf(shardedStaticGAExpectedHosts(sc)), []client.Client{kubeClient}, map[string]bool{}, map[string]bool{})
	})
	shardedStaticGAReconcileUntilRunning(ctx, t, reconciler, kubeClient, sc, []client.Client{kubeClient})

	conn := omConnectionFactory.GetConnection().(*om.MockedOmConnection)
	require.NoError(t, conn.ReadUpdateDeployment(ctx, func(d om.Deployment) error {
		for _, p := range d.ProcessMap() {
			p[om.DesiredInfraRevisionField] = restartTestOldRevision
		}
		return nil
	}, nil))
	// The config server pods are on the previous revision and nothing is prepared, so the config server tier holds.
	tiers := shardedStaticGATiers(sc)
	shardedStaticGAPodsOutdated(ctx, t, kubeClient, tiers[tierConfigServers])
	processesBefore := shardedStaticGAProcessesWithoutRevision(t, conn.GetProcesses())

	_, err = reconciler.Reconcile(ctx, requestFromObject(sc))
	require.NoError(t, err)

	configRevision := shardedStaticGAStatefulSet(ctx, t, kubeClient, sc.ConfigRsName()).Status.UpdateRevision
	for _, p := range conn.GetProcesses() {
		stsName := shardedStaticGAStatefulSetName(p.HostName())
		expected := restartTestOldRevision
		if stsName == sc.ConfigRsName() {
			expected = configRevision
		}
		assert.Equal(t, expected, p[om.DesiredInfraRevisionField], p.Name())
	}
	assert.Equal(t, processesBefore, shardedStaticGAProcessesWithoutRevision(t, conn.GetProcesses()))
}

// shardedStaticGAProcessesWithoutRevision returns a deep copy of the processes without their desired revision. The
// copy is taken through JSON, so later changes to the processes don't change it.
func shardedStaticGAProcessesWithoutRevision(t *testing.T, processes []om.Process) []map[string]any {
	t.Helper()
	var result []map[string]any
	for _, p := range processes {
		raw, err := json.Marshal(p)
		require.NoError(t, err)
		var c map[string]any
		require.NoError(t, json.Unmarshal(raw, &c))
		delete(c, om.DesiredInfraRevisionField)
		result = append(result, c)
	}
	return result
}

// shardedStaticGAWaitHelper is the reconciler helper of a single-cluster sharded cluster whose StatefulSets and pods
// are in kubeClient. The pods of a tier in outdated are on the previous revision, and the last pod of a tier in
// missingPod was deleted and not recreated.
func shardedStaticGAWaitHelper(t *testing.T, sc *mdbv1.MongoDB, firstDeployment, downgrade bool, outdated, missingPod []shardedTier) *ShardedClusterReconcileHelper {
	t.Helper()
	sc.Spec.Version = "3.6.4"
	var lastSpec *mdbv1.MongoDbSpec
	if downgrade {
		lastSpec = &mdbv1.MongoDbSpec{DbCommonSpec: mdbv1.DbCommonSpec{Version: "3.6.5"}}
	}
	tiers := shardedStaticGATiers(sc)
	var objects []client.Object
	var pods []corev1.Pod
	for tier, names := range tiers {
		for _, name := range names {
			replicas := int32(sc.Spec.MongodsPerShardCount)
			switch tier {
			case tierConfigServers:
				replicas = int32(sc.Spec.ConfigServerCount)
			case tierMongos:
				replicas = int32(sc.Spec.MongosCount)
			}
			sts := appsv1.StatefulSet{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: sc.Namespace},
				Spec:       appsv1.StatefulSetSpec{Replicas: &replicas, Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": name}}},
				Status:     appsv1.StatefulSetStatus{UpdateRevision: name + "-update"},
			}
			objects = append(objects, &sts)
			revision := sts.Status.UpdateRevision
			if slices.Contains(outdated, tier) {
				revision = restartTestOldRevision
			}
			for i := range replicas {
				if i == replicas-1 && slices.Contains(missingPod, tier) {
					continue
				}
				pods = append(pods, restartTestMemberPod(&sts, int(i), revision, true))
			}
		}
	}
	for i := range pods {
		objects = append(objects, &pods[i])
	}
	kubeClient := kubernetesClient.NewClient(mock.NewEmptyFakeClientBuilder().WithObjects(objects...).Build())
	// The scalers read the members of the last reconcile from Replicas: 0 everywhere is a first deployment.
	prevReplicas := 1
	if firstDeployment {
		prevReplicas = 0
	}
	memberCluster := multicluster.MemberCluster{Name: multicluster.LegacyCentralClusterName, Legacy: true, Healthy: true, Client: kubeClient, Replicas: prevReplicas}
	shardsMemberClustersMap := map[int][]multicluster.MemberCluster{}
	desiredShardsConfiguration := map[int]*mdbv1.ShardedClusterComponentSpec{}
	for i := range sc.Spec.ShardCount {
		shardsMemberClustersMap[i] = []multicluster.MemberCluster{memberCluster}
		desiredShardsConfiguration[i] = &mdbv1.ShardedClusterComponentSpec{}
	}
	return &ShardedClusterReconcileHelper{
		sc:                               sc,
		defaultArchitecture:              architectures.StaticGA,
		deploymentState:                  &ShardedClusterDeploymentState{LastAchievedSpec: lastSpec, Status: &mdbv1.MongoDbStatus{}},
		configSrvMemberClusters:          []multicluster.MemberCluster{memberCluster},
		mongosMemberClusters:             []multicluster.MemberCluster{memberCluster},
		shardsMemberClustersMap:          shardsMemberClustersMap,
		desiredConfigServerConfiguration: &mdbv1.ShardedClusterComponentSpec{},
		desiredMongosConfiguration:       &mdbv1.ShardedClusterComponentSpec{},
		desiredShardsConfiguration:       desiredShardsConfiguration,
	}
}

// TestShardedClusterStaticGAWaitScope checks which tiers the agent wait covers: the tiers that have started rolling out.
func TestShardedClusterStaticGAWaitScope(t *testing.T) {
	ctx := context.Background()
	allTiers := []shardedTier{tierConfigServers, tierShards, tierMongos}
	tests := []struct {
		name            string
		firstDeployment bool
		downgrade       bool
		outdated        []shardedTier
		missingPod      []shardedTier
		expectedStarted []shardedTier
	}{
		{
			name:            "nothing outdated covers all tiers",
			expectedStarted: allTiers,
		},
		{
			name:            "a first deployment whose pods are not all created yet covers all tiers",
			firstDeployment: true,
			missingPod:      allTiers,
			expectedStarted: allTiers,
		},
		{
			name:            "outdated config servers cover only the config servers",
			outdated:        []shardedTier{tierConfigServers},
			expectedStarted: []shardedTier{tierConfigServers},
		},
		{
			name:            "config servers done and outdated shards cover config servers and shards",
			outdated:        []shardedTier{tierShards},
			expectedStarted: []shardedTier{tierConfigServers, tierShards},
		},
		{
			name:            "a shard with a pod deleted and not recreated covers config servers and shards",
			missingPod:      []shardedTier{tierShards},
			expectedStarted: []shardedTier{tierConfigServers, tierShards},
		},
		{
			name:            "a downgrade starts with mongos, so outdated shards cover mongos and shards",
			downgrade:       true,
			outdated:        []shardedTier{tierShards},
			expectedStarted: []shardedTier{tierMongos, tierShards},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sc := test.DefaultClusterBuilder().SetVersion("3.6.4").SetAnnotations(shardedStaticGAAnnotations).Build()
			helper := shardedStaticGAWaitHelper(t, sc, tt.firstDeployment, tt.downgrade, tt.outdated, tt.missingPod)
			assert.Equal(t, tt.expectedStarted, helper.startedTiers(ctx, zap.S()))
		})
	}
}

// TestShardedClusterStaticGAPublishFirstWaitsOnlyForStartedTiers checks that a version change publishes the new version
// before any pod template changes, and that a shard process that is not at goal does not block that publish while the
// config servers roll.
func TestShardedClusterStaticGAPublishFirstWaitsOnlyForStartedTiers(t *testing.T) {
	ctx := context.Background()
	sc := test.DefaultClusterBuilder().SetVersion("3.6.4").SetAnnotations(shardedStaticGAAnnotations).Build()
	reconciler, _, kubeClient, omConnectionFactory, err := defaultShardedClusterReconciler(ctx, nil, "", "", sc, nil, testBackupEnableDelay, architectures.NonStatic)
	require.NoError(t, err)
	notAtGoal := map[string]bool{}
	omConnectionFactory.SetPostCreateHook(func(conn om.Connection) {
		shardedStaticGAReportMembers(t, conn.(*om.MockedOmConnection), shardedStaticGAExpectedHosts(sc), shardedStaticGAHostnameOf(shardedStaticGAExpectedHosts(sc)), []client.Client{kubeClient}, map[string]bool{}, notAtGoal)
	})
	shardedStaticGAReconcileUntilRunning(ctx, t, reconciler, kubeClient, sc, []client.Client{kubeClient})

	tiers := shardedStaticGATiers(sc)
	shardTemplate := shardedStaticGAStatefulSet(ctx, t, kubeClient, sc.ShardName(0)).Spec.Template
	for i := range sc.Spec.MongodsPerShardCount {
		notAtGoal[fmt.Sprintf("%s-%d", sc.ShardName(0), i)] = true
	}
	shardedStaticGAUpgrade(ctx, t, kubeClient, sc, "3.6.5")
	shardedStaticGAPodsOutdated(ctx, t, kubeClient, tiers[tierConfigServers])

	_, err = reconciler.Reconcile(ctx, requestFromObject(sc))
	require.NoError(t, err)
	require.NoError(t, kubeClient.Get(ctx, sc.ObjectKey(), sc))
	assert.Equal(t, status.PhasePending, sc.Status.Phase)
	assert.Contains(t, sc.Status.Message, "is rolling out revision")
	assert.NotContains(t, sc.Status.Message, "READY")
	for _, p := range omConnectionFactory.GetConnection().(*om.MockedOmConnection).GetProcesses() {
		assert.Equal(t, "3.6.5", p.Version(), p.Name())
	}
	assert.False(t, shardedStaticGATemplateChanged(ctx, t, kubeClient, sc.ShardName(0), shardTemplate))
}

// TestShardedClusterStaticGARevisionOnlyChangePublishesLast checks that a change that does not touch the version or the
// certificates writes only the desired revisions of each tier, tier by tier, and publishes the automation config once
// every tier has rolled out.
func TestShardedClusterStaticGARevisionOnlyChangePublishesLast(t *testing.T) {
	ctx := context.Background()
	sc := test.DefaultClusterBuilder().SetAnnotations(shardedStaticGAAnnotations).Build()
	reconciler, _, kubeClient, omConnectionFactory, err := defaultShardedClusterReconciler(ctx, nil, "", "", sc, nil, testBackupEnableDelay, architectures.NonStatic)
	require.NoError(t, err)
	omConnectionFactory.SetPostCreateHook(func(conn om.Connection) {
		shardedStaticGAReportMembers(t, conn.(*om.MockedOmConnection), shardedStaticGAExpectedHosts(sc), shardedStaticGAHostnameOf(shardedStaticGAExpectedHosts(sc)), []client.Client{kubeClient}, map[string]bool{}, map[string]bool{})
	})
	shardedStaticGAReconcileUntilRunning(ctx, t, reconciler, kubeClient, sc, []client.Client{kubeClient})

	conn := omConnectionFactory.GetConnection().(*om.MockedOmConnection)
	require.NoError(t, conn.ReadUpdateDeployment(ctx, func(d om.Deployment) error {
		for _, p := range d.ProcessMap() {
			p[om.DesiredInfraRevisionField] = restartTestOldRevision
		}
		return nil
	}, nil))
	tiers := shardedStaticGATiers(sc)
	tierOf := func(stsName string) shardedTier {
		for tier, names := range tiers {
			if slices.Contains(names, stsName) {
				return tier
			}
		}
		require.FailNow(t, "no tier", stsName)
		return 0
	}
	processesBefore := shardedStaticGAProcessesWithoutRevision(t, conn.GetProcesses())
	allStatefulSets := slices.Concat(tiers[tierConfigServers], tiers[tierShards], tiers[tierMongos])

	// Only the config servers' AC settings change, and no pod template: the change is published with the revisions.
	require.NoError(t, kubeClient.Get(ctx, sc.ObjectKey(), sc))
	sc.Spec.ConfigSrvSpec.AdditionalMongodConfig = mdbv1.NewAdditionalMongodConfig("operationProfiling.slowOpThresholdMs", 150)
	require.NoError(t, kubeClient.Update(ctx, sc))
	shardedStaticGAPodsOutdated(ctx, t, kubeClient, allStatefulSets)

	upgradeOrder := []shardedTier{tierConfigServers, tierShards, tierMongos}
	for i, tier := range upgradeOrder {
		_, err := reconciler.Reconcile(ctx, requestFromObject(sc))
		require.NoError(t, err)
		require.NoError(t, kubeClient.Get(ctx, sc.ObjectKey(), sc))
		assert.Equal(t, status.PhasePending, sc.Status.Phase, "step %d", i)
		assert.Equal(t, processesBefore, shardedStaticGAProcessesWithoutRevision(t, conn.GetProcesses()), "step %d: nothing but the revisions is published", i)
		for _, p := range conn.GetProcesses() {
			expected := restartTestOldRevision
			if slices.Contains(upgradeOrder[:i+1], tierOf(shardedStaticGAStatefulSetName(p.HostName()))) {
				expected = shardedStaticGAStatefulSet(ctx, t, kubeClient, shardedStaticGAStatefulSetName(p.HostName())).Status.UpdateRevision
			}
			assert.Equal(t, expected, p[om.DesiredInfraRevisionField], "step %d: %s", i, p.Name())
		}
		shardedStaticGAPodsUpdated(ctx, t, kubeClient, tiers[tier], true)
	}

	_, err = reconciler.Reconcile(ctx, requestFromObject(sc))
	require.NoError(t, err)
	require.NoError(t, kubeClient.Get(ctx, sc.ObjectKey(), sc))
	assert.Equal(t, status.PhaseRunning, sc.Status.Phase)
	assert.NotEqual(t, processesBefore, shardedStaticGAProcessesWithoutRevision(t, conn.GetProcesses()), "the automation config is published once every tier has rolled out")
}

// shardedStaticGAStateConfigMap reads the state configmap of a sharded cluster and the deployment state in it.
func shardedStaticGAStateConfigMap(ctx context.Context, t *testing.T, c client.Client, sc *mdbv1.MongoDB) (*corev1.ConfigMap, ShardedClusterDeploymentState) {
	t.Helper()
	var stateCM corev1.ConfigMap
	require.NoError(t, c.Get(ctx, kube.ObjectKey(sc.Namespace, sc.Name+"-state"), &stateCM))
	var deploymentState ShardedClusterDeploymentState
	require.NoError(t, json.Unmarshal([]byte(stateCM.Data[stateKey]), &deploymentState))
	return &stateCM, deploymentState
}

// shardedStaticGABackdateRecovery makes the sharded cluster Pending for longer than the automatic recovery backoff.
func shardedStaticGABackdateRecovery(ctx context.Context, t *testing.T, c client.Client, sc *mdbv1.MongoDB) {
	t.Helper()
	stateCM, deploymentState := shardedStaticGAStateConfigMap(ctx, t, c, sc)
	deploymentState.Status.Phase = status.PhasePending
	deploymentState.Status.LastTransition = time.Now().Add(-2 * recovery.DefaultAutomaticRecoveryBackoffTimeSeconds * time.Second).Format(time.RFC3339)
	stateData, err := json.Marshal(deploymentState)
	require.NoError(t, err)
	stateCM.Data[stateKey] = string(stateData)
	require.NoError(t, c.Update(ctx, stateCM))
}

// TestShardedClusterStaticGAHoldsRemovalDuringRollout checks that a scale-down or a shard removal waits while a pod is
// outdated or missing. The rollout goes on under the hold, and nothing is removed until every pod is replaced.
func TestShardedClusterStaticGAHoldsRemovalDuringRollout(t *testing.T) {
	ctx := context.Background()
	newSC := func(annotations map[string]string) *mdbv1.MongoDB {
		return test.DefaultClusterBuilder().SetAnnotations(annotations).Build()
	}
	sc := newSC(shardedStaticGAAnnotations)
	configPod := fmt.Sprintf("%s-0", sc.ConfigRsName())
	shardPod := fmt.Sprintf("%s-0", sc.ShardName(0))

	tests := []struct {
		name                 string
		annotations          map[string]string
		scale                func(sc *mdbv1.MongoDB)
		outdated             []string
		prepared             []string
		missing              []string
		pending              bool
		expectedMessage      string
		expectedDeleted      []string
		expectedStatefulSets map[string]int32
		expectedRemoved      int
	}{
		{
			name:                 "a shard scale-down holds while a config server pod is outdated and prepared, and replaces that pod",
			annotations:          shardedStaticGAAnnotations,
			scale:                func(sc *mdbv1.MongoDB) { sc.Spec.MongodsPerShardCount = 2 },
			outdated:             []string{sc.ConfigRsName()},
			prepared:             []string{configPod},
			expectedMessage:      fmt.Sprintf("Holding the scale-down of sharded cluster %s until every pod is replaced (0/3 updated)", sc.Name),
			expectedDeleted:      []string{configPod},
			expectedStatefulSets: map[string]int32{sc.ShardName(0): 3},
		},
		{
			name:                 "a mongos scale-down with nothing outdated runs",
			annotations:          shardedStaticGAAnnotations,
			scale:                func(sc *mdbv1.MongoDB) { sc.Spec.MongosCount = 3 },
			expectedStatefulSets: map[string]int32{sc.MongosRsName(): 3},
			expectedRemoved:      1,
		},
		{
			name:                 "a shard removal holds while a shard pod is outdated and prepared, and no shard starts draining",
			annotations:          shardedStaticGAAnnotations,
			scale:                func(sc *mdbv1.MongoDB) { sc.Spec.ShardCount = 1 },
			outdated:             []string{sc.ShardName(0)},
			prepared:             []string{shardPod},
			expectedMessage:      fmt.Sprintf("Holding the shard removal of sharded cluster %s until every pod is replaced (0/3 updated)", sc.Name),
			expectedDeleted:      []string{shardPod},
			expectedStatefulSets: map[string]int32{sc.ShardName(1): 3},
		},
		{
			name:                 "a scale-down holds while a shard has a missing pod and the rest are updated",
			annotations:          shardedStaticGAAnnotations,
			scale:                func(sc *mdbv1.MongoDB) { sc.Spec.MongodsPerShardCount = 2 },
			missing:              []string{fmt.Sprintf("%s-2", sc.ShardName(0))},
			expectedMessage:      fmt.Sprintf("Holding the scale-down of sharded cluster %s until every pod is replaced (2/3 updated)", sc.Name),
			expectedStatefulSets: map[string]int32{sc.ShardName(0): 3},
		},
		{
			name:                 "a scale-down with outdated pods runs under legacy static",
			annotations:          map[string]string{architectures.ArchitectureAnnotation: string(architectures.Static)},
			scale:                func(sc *mdbv1.MongoDB) { sc.Spec.MongosCount = 3 },
			outdated:             []string{sc.MongosRsName()},
			expectedStatefulSets: map[string]int32{sc.MongosRsName(): 3},
			expectedRemoved:      1,
		},
		{
			name:                 "a scale-down holds past the recovery threshold, and recovery does not apply it",
			annotations:          shardedStaticGAAnnotations,
			scale:                func(sc *mdbv1.MongoDB) { sc.Spec.MongodsPerShardCount = 2 },
			outdated:             []string{sc.ConfigRsName()},
			prepared:             []string{configPod},
			pending:              true,
			expectedMessage:      fmt.Sprintf("Holding the scale-down of sharded cluster %s until every pod is replaced (0/3 updated)", sc.Name),
			expectedDeleted:      []string{configPod},
			expectedStatefulSets: map[string]int32{sc.ShardName(0): 3},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sc := newSC(tt.annotations)
			reconciler, _, kubeClient, omConnectionFactory, err := defaultShardedClusterReconciler(ctx, nil, "", "", sc, nil, testBackupEnableDelay, architectures.NonStatic)
			require.NoError(t, err)
			memberClients := []client.Client{kubeClient}
			prepared := map[string]bool{}
			omConnectionFactory.SetPostCreateHook(func(conn om.Connection) {
				shardedStaticGAReportMembers(t, conn.(*om.MockedOmConnection), shardedStaticGAExpectedHosts(sc), shardedStaticGAHostnameOf(shardedStaticGAExpectedHosts(sc)), memberClients, prepared, map[string]bool{})
			})
			shardedStaticGAReconcileUntilRunning(ctx, t, reconciler, kubeClient, sc, memberClients)

			// A template change produces a new revision: the outdated pods stay on the previous one.
			shardedStaticGAPodsOutdated(ctx, t, kubeClient, tt.outdated)
			for _, name := range tt.prepared {
				prepared[name] = true
			}
			for _, name := range tt.missing {
				require.NoError(t, kubeClient.Delete(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: sc.Namespace}}))
			}
			if tt.pending {
				shardedStaticGABackdateRecovery(ctx, t, kubeClient, sc)
			}

			require.NoError(t, kubeClient.Get(ctx, sc.ObjectKey(), sc))
			tt.scale(sc)
			require.NoError(t, kubeClient.Update(ctx, sc))
			conn := omConnectionFactory.GetConnection().(*om.MockedOmConnection)
			processesBefore := len(conn.GetProcesses())

			_, err = reconciler.Reconcile(ctx, requestFromObject(sc))
			require.NoError(t, err)
			require.NoError(t, kubeClient.Get(ctx, sc.ObjectKey(), sc))
			if tt.expectedMessage == "" {
				assert.NotContains(t, sc.Status.Message, "Holding")
			} else {
				assert.Equal(t, status.PhasePending, sc.Status.Phase)
				assert.Equal(t, tt.expectedMessage, sc.Status.Message)
			}
			for _, name := range tt.expectedDeleted {
				assert.True(t, apiErrors.IsNotFound(kubeClient.Get(ctx, kube.ObjectKey(sc.Namespace, name), &corev1.Pod{})), name)
			}
			for name, replicas := range tt.expectedStatefulSets {
				assert.Equal(t, replicas, *shardedStaticGAStatefulSet(ctx, t, kubeClient, name).Spec.Replicas, name)
			}
			assert.Len(t, conn.GetProcesses(), processesBefore-tt.expectedRemoved)
			_, deploymentState := shardedStaticGAStateConfigMap(ctx, t, kubeClient, sc)
			assert.Empty(t, deploymentState.ShardsInRemoval)
		})
	}
}

// TestShardedClusterStaticGAHoldNotFoundStatefulSetIsSkipped checks that a member cluster whose config server StatefulSet
// does not exist yet does not fail the hold: the group is held on the cluster that has it.
func TestShardedClusterStaticGAHoldNotFoundStatefulSetIsSkipped(t *testing.T) {
	ctx := context.Background()
	sc := test.DefaultClusterBuilder().SetVersion("3.6.4").SetAnnotations(shardedStaticGAAnnotations).Build()
	helper := shardedStaticGAWaitHelper(t, sc, false, false, []shardedTier{tierConfigServers}, nil)
	// A member cluster added in the same spec edit: its config server StatefulSet is not created yet.
	helper.configSrvMemberClusters = append(helper.configSrvMemberClusters, multicluster.MemberCluster{
		Name:    "member-cluster-added",
		Index:   1,
		Healthy: true,
		Client:  kubernetesClient.NewClient(mock.NewEmptyFakeClientBuilder().Build()),
	})

	held, st := helper.removalHeldForRollout(ctx, nil, zap.S())

	assert.True(t, held)
	assert.Equal(t, status.PhasePending, st.Phase(), statusMessage(st))
	assert.Equal(t, fmt.Sprintf("Holding the scale-down of sharded cluster %s until every pod is replaced (0/3 updated)", sc.Name), statusMessage(st))
}
