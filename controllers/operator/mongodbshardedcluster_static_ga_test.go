package operator

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/client"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiErrors "k8s.io/apimachinery/pkg/api/errors"

	mdbv1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/mdb"
	"github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/status"
	"github.com/mongodb/mongodb-kubernetes/controllers/om"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/construct"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/mock"
	"github.com/mongodb/mongodb-kubernetes/pkg/dns"
	"github.com/mongodb/mongodb-kubernetes/pkg/kube"
	kubernetesClient "github.com/mongodb/mongodb-kubernetes/pkg/kube/client"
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
// named in prepared, which wait for their replacement. The report is read on every call so it follows the pods.
func shardedStaticGAReportMembers(t *testing.T, conn *om.MockedOmConnection, hosts []string, agentHostname func(pod string) string, memberClients []client.Client, prepared map[string]bool) {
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
		shardedStaticGAReportMembers(t, conn.(*om.MockedOmConnection), shardedStaticGAExpectedHosts(sc), shardedStaticGAHostnameOf(shardedStaticGAExpectedHosts(sc)), []client.Client{kubeClient}, map[string]bool{})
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
		shardedStaticGAReportMembers(t, conn.(*om.MockedOmConnection), shardedStaticGAExpectedHosts(sc), shardedStaticGAHostnameOf(shardedStaticGAExpectedHosts(sc)), []client.Client{kubeClient}, map[string]bool{})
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
			name:            "a prepared pod in the config server and in shard 0 are both replaced in one reconcile",
			prepared:        []string{configPod(0), shardPod},
			expectedDeleted: []string{configPod(0), shardPod},
			expectedKept:    []string{configPod(1)},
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
				shardedStaticGAReportMembers(t, conn.(*om.MockedOmConnection), shardedStaticGAExpectedHosts(sc), shardedStaticGAHostnameOf(shardedStaticGAExpectedHosts(sc)), memberClients, prepared)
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
		shardedStaticGAReportMembers(t, conn.(*om.MockedOmConnection), nil, agentHostname, memberClients, map[string]bool{})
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
		shardedStaticGAReportMembers(t, conn.(*om.MockedOmConnection), shardedStaticGAExpectedHosts(sc), shardedStaticGAHostnameOf(shardedStaticGAExpectedHosts(sc)), []client.Client{kubeClient}, map[string]bool{})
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
