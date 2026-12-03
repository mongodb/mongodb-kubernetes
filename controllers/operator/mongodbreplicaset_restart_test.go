package operator

import (
	"context"
	"fmt"
	"maps"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiErrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	mdbv1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/mdb"
	"github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/status"
	"github.com/mongodb/mongodb-kubernetes/controllers/om"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/agents"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/mock"
	"github.com/mongodb/mongodb-kubernetes/pkg/dns"
	"github.com/mongodb/mongodb-kubernetes/pkg/kube"
	kubernetesClient "github.com/mongodb/mongodb-kubernetes/pkg/kube/client"
)

const (
	// restartTestUpdateRevision is the revision every member pod is expected to converge to. It is also what the mock
	// fake client reports for a StatefulSet named restartTestReplicaSetName (mock.markStatefulSetsReady appends
	// mock.stsUpdateRevisionSuffix to the StatefulSet name).
	restartTestUpdateRevision = "temple-5d9f8b7c6d"
	// restartTestOldRevision is the revision of a member that is still to be replaced.
	restartTestOldRevision = "temple-6f8e9c5d7a"
	// restartTestGoalVersion is the automation config version Ops Manager is converging to.
	restartTestGoalVersion = 42
	// restartTestReplicaSetName is the replica set the tests build; member pods and processes are named after it.
	restartTestReplicaSetName = "temple"
	// restartTestClusterAUpdateRevision and restartTestClusterBUpdateRevision are the update revisions of two
	// StatefulSets of the same resource, one per member cluster.
	restartTestClusterAUpdateRevision = "temple-a-5d9f8b7c6d"
	restartTestClusterBUpdateRevision = "temple-b-5d9f8b7c6d"
)

func restartTestPod(name, revision string, ready bool) corev1.Pod {
	readyStatus := corev1.ConditionFalse
	if ready {
		readyStatus = corev1.ConditionTrue
	}

	return corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: mock.TestNamespace,
			Labels:    map[string]string{controllerRevisionHashLabel: revision},
		},
		Status: corev1.PodStatus{
			Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: readyStatus}},
		},
	}
}

func restartTestTerminatingPod(pod corev1.Pod) corev1.Pod {
	pod.DeletionTimestamp = &metav1.Time{Time: time.Now()}
	return pod
}

// restartTestProcessState builds the OM view of a member. The hostnames in a ProcessStateMap are irrelevant to the
// decision: members are matched by process name.
func restartTestProcessState(processName string, goalVersionAchieved int, pingedAt time.Time) agents.ProcessState {
	state := agents.NewProcessState(processName)
	state.ProcessName = processName
	state.GoalVersionAchieved = goalVersionAchieved
	state.LastAgentPing = pingedAt

	return state
}

func restartTestReplacementExecution(automationConfigVersion int, reportedAt time.Time) *om.ProcessExecution {
	return &om.ProcessExecution{
		AutomationConfigVersion: automationConfigVersion,
		Step:                    om.ExecutionStepWaitNodeReplacement,
		ReportedAt:              reportedAt,
	}
}

func restartTestWaitingExecution(automationConfigVersion int, reportedAt time.Time) *om.ProcessExecution {
	return &om.ProcessExecution{
		AutomationConfigVersion: automationConfigVersion,
		Move:                    om.ExecutionMoveExternalNodeRestart,
		Step:                    om.ExecutionStepWaitCanUpdate,
		ReportedAt:              reportedAt,
	}
}

// restartTestMembersOn makes each pod a member of a StatefulSet rolling out updateRevision.
func restartTestMembersOn(updateRevision string, pods ...corev1.Pod) []restartMember {
	members := make([]restartMember, 0, len(pods))
	for _, pod := range pods {
		members = append(members, restartMember{Pod: pod, UpdateRevision: updateRevision})
	}

	return members
}

// restartTestCluster builds the OM state of the three members, replacing the states for the overridden pod names.
func restartTestCluster(overrides map[string]agents.ProcessState, without ...string) agents.MongoDBClusterStateInOM {
	return restartTestClusterOf([]string{"temple-0", "temple-1", "temple-2"}, overrides, without...)
}

// restartTestClusterOf builds the OM state of the named members at goal, replacing the overridden ones.
func restartTestClusterOf(names []string, overrides map[string]agents.ProcessState, without ...string) agents.MongoDBClusterStateInOM {
	processStates := map[string]agents.ProcessState{}
	for _, name := range names {
		processStates[name] = restartTestProcessState(name, restartTestGoalVersion, time.Now())
	}
	maps.Copy(processStates, overrides)
	for _, name := range without {
		delete(processStates, name)
	}

	return agents.MongoDBClusterStateInOM{GoalVersion: restartTestGoalVersion, ProcessStateMap: processStates}
}

func TestDecideNextRestart(t *testing.T) {
	now := time.Now()
	freshPing := now.Add(-time.Second)
	stalePing := now.Add(-agents.StaleProcessDuration - time.Minute)

	// rolloutInProgress is a replica set where temple-1 still runs the old revision.
	rolloutInProgress := func() []restartMember {
		return restartTestMembersOn(restartTestUpdateRevision,
			restartTestPod("temple-0", restartTestUpdateRevision, true),
			restartTestPod("temple-1", restartTestOldRevision, true),
			restartTestPod("temple-2", restartTestUpdateRevision, true),
		)
	}

	// rolloutStart is a replica set where no member runs the update revision yet.
	rolloutStart := func() []restartMember {
		return restartTestMembersOn(restartTestUpdateRevision,
			restartTestPod("temple-0", restartTestOldRevision, true),
			restartTestPod("temple-1", restartTestOldRevision, true),
			restartTestPod("temple-2", restartTestOldRevision, true),
		)
	}

	allOnDesiredRevision := func() []restartMember {
		return restartTestMembersOn(restartTestUpdateRevision,
			restartTestPod("temple-0", restartTestUpdateRevision, true),
			restartTestPod("temple-1", restartTestUpdateRevision, true),
			restartTestPod("temple-2", restartTestUpdateRevision, true),
		)
	}

	// preparedMember is how an agent reports a member right before its pod is replaced.
	preparedMember := func(processName string, execution *om.ProcessExecution) agents.ProcessState {
		state := restartTestProcessState(processName, restartTestGoalVersion-1, freshPing)
		state.Execution = execution
		return state
	}
	prepared := preparedMember("temple-1", restartTestReplacementExecution(restartTestGoalVersion, now))
	preparedLast := preparedMember("temple-2", restartTestReplacementExecution(restartTestGoalVersion, now))
	// waitingPeer is a member behind the goal that is parked waiting for its turn.
	waitingPeer := func(processName string) agents.ProcessState {
		state := restartTestProcessState(processName, restartTestGoalVersion-1, freshPing)
		state.Execution = restartTestWaitingExecution(restartTestGoalVersion, now)
		return state
	}
	// atGoalWith is a member at goal that reports the given execution.
	atGoalWith := func(processName string, execution *om.ProcessExecution) agents.ProcessState {
		state := restartTestProcessState(processName, restartTestGoalVersion, freshPing)
		state.Execution = execution
		return state
	}

	pendingPlan := restartTestProcessState("temple-0", restartTestGoalVersion, freshPing)
	pendingPlan.Plan = []string{"StartServer"}

	// twoClusters is the members of cluster a and cluster b, each on its own StatefulSet's update revision.
	twoClusters := func(clusterA, clusterB []corev1.Pod) []restartMember {
		return append(restartTestMembersOn(restartTestClusterAUpdateRevision, clusterA...), restartTestMembersOn(restartTestClusterBUpdateRevision, clusterB...)...)
	}
	multiCluster := func(overrides map[string]agents.ProcessState) agents.MongoDBClusterStateInOM {
		return restartTestClusterOf([]string{"temple-a-0", "temple-a-1", "temple-b-0", "temple-b-1"}, overrides)
	}
	clusterAOnOwnRevision := []corev1.Pod{
		restartTestPod("temple-a-0", restartTestClusterAUpdateRevision, true),
		restartTestPod("temple-a-1", restartTestClusterAUpdateRevision, true),
	}
	clusterBOnOwnRevision := []corev1.Pod{
		restartTestPod("temple-b-0", restartTestClusterBUpdateRevision, true),
		restartTestPod("temple-b-1", restartTestClusterBUpdateRevision, true),
	}
	clusterAWithOldPod := []corev1.Pod{
		restartTestPod("temple-a-0", restartTestClusterAUpdateRevision, true),
		restartTestPod("temple-a-1", restartTestOldRevision, true),
	}

	tests := []struct {
		name            string
		members         []restartMember
		expectedPods    int
		cluster         agents.MongoDBClusterStateInOM
		expectedDelete  string
		expectedRolling bool
		expectedUpdated int
		expectedReady   int
		expectedReason  string
	}{
		{
			name:            "no pod is waiting for its replacement",
			members:         rolloutInProgress(),
			expectedPods:    3,
			cluster:         restartTestCluster(nil),
			expectedRolling: true,
			expectedUpdated: 2,
			expectedReady:   3,
			expectedReason:  restartNoWaitingReason,
		},
		{
			name:            "one prepared pod on the old revision is deleted",
			members:         rolloutInProgress(),
			expectedPods:    3,
			cluster:         restartTestCluster(map[string]agents.ProcessState{"temple-1": prepared}),
			expectedDelete:  "temple-1",
			expectedRolling: true,
			expectedUpdated: 2,
			expectedReady:   3,
			expectedReason:  "agent on pod temple-1 is waiting for node replacement",
		},
		{
			name:         "two prepared pods are never replaced together",
			members:      rolloutInProgress(),
			expectedPods: 3,
			cluster: restartTestCluster(map[string]agents.ProcessState{
				"temple-1": prepared,
				"temple-2": preparedMember("temple-2", restartTestReplacementExecution(restartTestGoalVersion, now)),
			}),
			expectedRolling: true,
			expectedUpdated: 2,
			expectedReady:   3,
			expectedReason:  "2 pods are waiting for node replacement (temple-1, temple-2), expected exactly one",
		},
		{
			name:            "a stale report does not count as waiting",
			members:         rolloutInProgress(),
			expectedPods:    3,
			cluster:         restartTestCluster(map[string]agents.ProcessState{"temple-1": preparedMember("temple-1", restartTestReplacementExecution(restartTestGoalVersion, now.Add(-om.StaleProcessDuration-time.Minute)))}),
			expectedRolling: true,
			expectedUpdated: 2,
			expectedReady:   3,
			expectedReason:  restartNoWaitingReason,
		},
		{
			name:            "a report for another automation config version does not count as waiting",
			members:         rolloutInProgress(),
			expectedPods:    3,
			cluster:         restartTestCluster(map[string]agents.ProcessState{"temple-1": preparedMember("temple-1", restartTestReplacementExecution(restartTestGoalVersion-1, now))}),
			expectedRolling: true,
			expectedUpdated: 2,
			expectedReady:   3,
			expectedReason:  restartNoWaitingReason,
		},
		{
			name:            "a prepared pod without a process state does not count as waiting",
			members:         rolloutInProgress(),
			expectedPods:    3,
			cluster:         restartTestCluster(nil, "temple-1"),
			expectedRolling: true,
			expectedUpdated: 2,
			expectedReady:   3,
			expectedReason:  restartNoWaitingReason,
		},
		{
			name:            "a prepared pod already on the desired revision is not deleted",
			members:         allOnDesiredRevision(),
			expectedPods:    3,
			cluster:         restartTestCluster(map[string]agents.ProcessState{"temple-1": prepared}),
			expectedRolling: false,
			expectedUpdated: 3,
			expectedReady:   3,
			expectedReason:  "pod temple-1 is already on the desired revision",
		},
		{
			name: "a pod that is not ready blocks the replacement",
			members: restartTestMembersOn(restartTestUpdateRevision,
				restartTestPod("temple-0", restartTestUpdateRevision, true),
				restartTestPod("temple-1", restartTestOldRevision, true),
				restartTestPod("temple-2", restartTestUpdateRevision, false),
			),
			expectedPods:    3,
			cluster:         restartTestCluster(map[string]agents.ProcessState{"temple-1": prepared}),
			expectedRolling: true,
			expectedUpdated: 2,
			expectedReady:   2,
			expectedReason:  "only 2 of 3 pods are ready",
		},
		{
			name: "a terminating pod blocks the replacement",
			members: restartTestMembersOn(restartTestUpdateRevision,
				restartTestPod("temple-0", restartTestUpdateRevision, true),
				restartTestPod("temple-1", restartTestOldRevision, true),
				restartTestTerminatingPod(restartTestPod("temple-2", restartTestUpdateRevision, true)),
			),
			expectedPods:    3,
			cluster:         restartTestCluster(map[string]agents.ProcessState{"temple-1": prepared}),
			expectedRolling: true,
			expectedUpdated: 2,
			expectedReady:   2,
			expectedReason:  "only 2 of 3 pods are ready",
		},
		{
			name: "a missing pod blocks the replacement",
			members: restartTestMembersOn(restartTestUpdateRevision,
				restartTestPod("temple-0", restartTestUpdateRevision, true),
				restartTestPod("temple-1", restartTestOldRevision, true),
			),
			expectedPods:    3,
			cluster:         restartTestCluster(map[string]agents.ProcessState{"temple-1": prepared}),
			expectedRolling: true,
			expectedUpdated: 1,
			expectedReady:   2,
			expectedReason:  "expected 3 pods, found 2",
		},
		{
			name:            "a replaced pod with a pending plan blocks the replacement",
			members:         rolloutInProgress(),
			expectedPods:    3,
			cluster:         restartTestCluster(map[string]agents.ProcessState{"temple-0": pendingPlan, "temple-1": prepared}),
			expectedRolling: true,
			expectedUpdated: 2,
			expectedReady:   3,
			expectedReason:  "pod temple-0 has not reached the goal state in Ops Manager yet",
		},
		{
			name:            "a replaced pod behind the goal version blocks the replacement",
			members:         rolloutInProgress(),
			expectedPods:    3,
			cluster:         restartTestCluster(map[string]agents.ProcessState{"temple-0": restartTestProcessState("temple-0", restartTestGoalVersion-1, freshPing), "temple-1": prepared}),
			expectedRolling: true,
			expectedUpdated: 2,
			expectedReady:   3,
			expectedReason:  "pod temple-0 has not reached the goal state in Ops Manager yet",
		},
		{
			name:            "a replaced pod with a stale agent ping blocks the replacement",
			members:         rolloutInProgress(),
			expectedPods:    3,
			cluster:         restartTestCluster(map[string]agents.ProcessState{"temple-0": restartTestProcessState("temple-0", restartTestGoalVersion, stalePing), "temple-1": prepared}),
			expectedRolling: true,
			expectedUpdated: 2,
			expectedReady:   3,
			expectedReason:  "pod temple-0 has not reached the goal state in Ops Manager yet",
		},
		{
			name:            "a replaced pod without a process state blocks the replacement",
			members:         rolloutInProgress(),
			expectedPods:    3,
			cluster:         restartTestCluster(map[string]agents.ProcessState{"temple-1": prepared}, "temple-0"),
			expectedRolling: true,
			expectedUpdated: 2,
			expectedReady:   3,
			expectedReason:  "pod temple-0 has not reached the goal state in Ops Manager yet",
		},
		{
			name:            "process names with the k8s/<namespace>/ prefix are matched",
			members:         rolloutInProgress(),
			expectedPods:    3,
			cluster:         restartTestCluster(map[string]agents.ProcessState{"temple-1": preparedMember("k8s/"+mock.TestNamespace+"/temple-1", restartTestReplacementExecution(restartTestGoalVersion, now))}),
			expectedDelete:  "temple-1",
			expectedRolling: true,
			expectedUpdated: 2,
			expectedReady:   3,
			expectedReason:  "agent on pod temple-1 is waiting for node replacement",
		},
		{
			name:            "peers at goal do not block the replacement",
			members:         rolloutStart(),
			expectedPods:    3,
			cluster:         restartTestCluster(map[string]agents.ProcessState{"temple-2": preparedLast}),
			expectedDelete:  "temple-2",
			expectedRolling: true,
			expectedUpdated: 0,
			expectedReady:   3,
			expectedReason:  "agent on pod temple-2 is waiting for node replacement",
		},
		{
			name:            "peers waiting for their turn do not block the replacement",
			members:         rolloutStart(),
			expectedPods:    3,
			cluster:         restartTestCluster(map[string]agents.ProcessState{"temple-0": waitingPeer("temple-0"), "temple-1": waitingPeer("temple-1"), "temple-2": preparedLast}),
			expectedDelete:  "temple-2",
			expectedRolling: true,
			expectedUpdated: 0,
			expectedReady:   3,
			expectedReason:  "agent on pod temple-2 is waiting for node replacement",
		},
		{
			name:            "a peer executing another step blocks the replacement",
			members:         rolloutStart(),
			expectedPods:    3,
			cluster:         restartTestCluster(map[string]agents.ProcessState{"temple-0": atGoalWith("temple-0", &om.ProcessExecution{AutomationConfigVersion: restartTestGoalVersion, Step: "StartFresh", ReportedAt: now}), "temple-2": preparedLast}),
			expectedRolling: true,
			expectedUpdated: 0,
			expectedReady:   3,
			expectedReason:  "pod temple-0 is not settled in Ops Manager yet",
		},
		{
			name:            "a peer behind the goal without a step report blocks the replacement",
			members:         rolloutStart(),
			expectedPods:    3,
			cluster:         restartTestCluster(map[string]agents.ProcessState{"temple-0": restartTestProcessState("temple-0", restartTestGoalVersion-1, freshPing), "temple-2": preparedLast}),
			expectedRolling: true,
			expectedUpdated: 0,
			expectedReady:   3,
			expectedReason:  "pod temple-0 is not settled in Ops Manager yet",
		},
		{
			name:            "a peer with a pending plan and no step report blocks the replacement",
			members:         rolloutStart(),
			expectedPods:    3,
			cluster:         restartTestCluster(map[string]agents.ProcessState{"temple-0": pendingPlan, "temple-2": preparedLast}),
			expectedRolling: true,
			expectedUpdated: 0,
			expectedReady:   3,
			expectedReason:  "pod temple-0 is not settled in Ops Manager yet",
		},
		{
			name:            "a peer with a stale step report blocks the replacement",
			members:         rolloutStart(),
			expectedPods:    3,
			cluster:         restartTestCluster(map[string]agents.ProcessState{"temple-0": atGoalWith("temple-0", restartTestWaitingExecution(restartTestGoalVersion, now.Add(-om.StaleProcessDuration-time.Minute))), "temple-2": preparedLast}),
			expectedRolling: true,
			expectedUpdated: 0,
			expectedReady:   3,
			expectedReason:  "pod temple-0 is not settled in Ops Manager yet",
		},
		{
			name:            "a peer with a step report for another config version blocks the replacement",
			members:         rolloutStart(),
			expectedPods:    3,
			cluster:         restartTestCluster(map[string]agents.ProcessState{"temple-0": atGoalWith("temple-0", restartTestWaitingExecution(restartTestGoalVersion-1, now)), "temple-2": preparedLast}),
			expectedRolling: true,
			expectedUpdated: 0,
			expectedReady:   3,
			expectedReason:  "pod temple-0 is not settled in Ops Manager yet",
		},
		{
			name:            "a peer with a stale agent ping blocks the replacement",
			members:         rolloutStart(),
			expectedPods:    3,
			cluster:         restartTestCluster(map[string]agents.ProcessState{"temple-0": restartTestProcessState("temple-0", restartTestGoalVersion, stalePing), "temple-2": preparedLast}),
			expectedRolling: true,
			expectedUpdated: 0,
			expectedReady:   3,
			expectedReason:  "pod temple-0 is not settled in Ops Manager yet",
		},
		{
			name:            "a peer without a process state blocks the replacement",
			members:         rolloutStart(),
			expectedPods:    3,
			cluster:         restartTestCluster(map[string]agents.ProcessState{"temple-2": preparedLast}, "temple-0"),
			expectedRolling: true,
			expectedUpdated: 0,
			expectedReady:   3,
			expectedReason:  "pod temple-0 is not settled in Ops Manager yet",
		},
		{
			name:            "pods on their own StatefulSet's revision are updated",
			members:         twoClusters(clusterAOnOwnRevision, clusterBOnOwnRevision),
			expectedPods:    4,
			cluster:         multiCluster(nil),
			expectedRolling: false,
			expectedUpdated: 4,
			expectedReady:   4,
			expectedReason:  restartNoWaitingReason,
		},
		{
			name:            "a parked pod in cluster a is deleted while cluster b is at goal",
			members:         twoClusters(clusterAWithOldPod, clusterBOnOwnRevision),
			expectedPods:    4,
			cluster:         multiCluster(map[string]agents.ProcessState{"temple-a-1": preparedMember("temple-a-1", restartTestReplacementExecution(restartTestGoalVersion, now))}),
			expectedDelete:  "temple-a-1",
			expectedRolling: true,
			expectedUpdated: 3,
			expectedReady:   4,
			expectedReason:  "agent on pod temple-a-1 is waiting for node replacement",
		},
		{
			name:         "parked pods in different clusters are never replaced together",
			members:      twoClusters(clusterAWithOldPod, []corev1.Pod{restartTestPod("temple-b-0", restartTestOldRevision, true), restartTestPod("temple-b-1", restartTestClusterBUpdateRevision, true)}),
			expectedPods: 4,
			cluster: multiCluster(map[string]agents.ProcessState{
				"temple-a-1": preparedMember("temple-a-1", restartTestReplacementExecution(restartTestGoalVersion, now)),
				"temple-b-0": preparedMember("temple-b-0", restartTestReplacementExecution(restartTestGoalVersion, now)),
			}),
			expectedRolling: true,
			expectedUpdated: 2,
			expectedReady:   4,
			expectedReason:  "2 pods are waiting for node replacement (temple-a-1, temple-b-0), expected exactly one",
		},
		{
			name:            "a not ready pod in another cluster blocks the replacement",
			members:         twoClusters(clusterAWithOldPod, []corev1.Pod{restartTestPod("temple-b-0", restartTestClusterBUpdateRevision, true), restartTestPod("temple-b-1", restartTestClusterBUpdateRevision, false)}),
			expectedPods:    4,
			cluster:         multiCluster(map[string]agents.ProcessState{"temple-a-1": preparedMember("temple-a-1", restartTestReplacementExecution(restartTestGoalVersion, now))}),
			expectedRolling: true,
			expectedUpdated: 3,
			expectedReady:   3,
			expectedReason:  "only 3 of 4 pods are ready",
		},
		{
			name:            "a member of another cluster that is not settled blocks the replacement",
			members:         twoClusters(clusterAWithOldPod, []corev1.Pod{restartTestPod("temple-b-0", restartTestOldRevision, true), restartTestPod("temple-b-1", restartTestClusterBUpdateRevision, true)}),
			expectedPods:    4,
			cluster:         multiCluster(map[string]agents.ProcessState{"temple-a-1": preparedMember("temple-a-1", restartTestReplacementExecution(restartTestGoalVersion, now)), "temple-b-0": atGoalWith("temple-b-0", &om.ProcessExecution{AutomationConfigVersion: restartTestGoalVersion, Step: "StartFresh", ReportedAt: now})}),
			expectedRolling: true,
			expectedUpdated: 2,
			expectedReady:   4,
			expectedReason:  "pod temple-b-0 is not settled in Ops Manager yet",
		},
		{
			name:            "expected pods are counted across clusters",
			members:         twoClusters(clusterAWithOldPod, []corev1.Pod{restartTestPod("temple-b-0", restartTestClusterBUpdateRevision, true)}),
			expectedPods:    4,
			cluster:         multiCluster(map[string]agents.ProcessState{"temple-a-1": preparedMember("temple-a-1", restartTestReplacementExecution(restartTestGoalVersion, now))}),
			expectedRolling: true,
			expectedUpdated: 2,
			expectedReady:   3,
			expectedReason:  "expected 4 pods, found 3",
		},
		{
			name:            "every pod is on the desired revision",
			members:         allOnDesiredRevision(),
			expectedPods:    3,
			cluster:         restartTestCluster(nil),
			expectedRolling: false,
			expectedUpdated: 3,
			expectedReady:   3,
			expectedReason:  restartNoWaitingReason,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			decision := decideNextRestart(tt.expectedPods, tt.members, tt.cluster, now)

			if tt.expectedDelete == "" {
				assert.Nil(t, decision.PodToDelete)
			} else {
				require.NotNil(t, decision.PodToDelete)
				assert.Equal(t, tt.expectedDelete, decision.PodToDelete.Name)
			}
			assert.Equal(t, tt.expectedRolling, decision.Rolling)
			assert.Equal(t, tt.expectedUpdated, decision.UpdatedPods)
			assert.Equal(t, tt.expectedReady, decision.ReadyPods)
			assert.Equal(t, tt.expectedPods, decision.ExpectedPods)
			assert.Equal(t, tt.expectedReason, decision.Reason)
		})
	}
}

func restartTestStatefulSet(rs *mdbv1.MongoDB) appsv1.StatefulSet {
	return appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: rs.Name, Namespace: rs.Namespace},
		Spec: appsv1.StatefulSetSpec{
			Replicas: new(int32(rs.Spec.Members)),
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": rs.ServiceName()}},
		},
	}
}

// restartTestMemberPod returns the pod of member <index>, labelled so that it matches the StatefulSet selector.
func restartTestMemberPod(sts *appsv1.StatefulSet, index int, revision string, ready bool) corev1.Pod {
	pod := restartTestPod(fmt.Sprintf("%s-%d", sts.Name, index), revision, ready)
	maps.Copy(pod.Labels, sts.Spec.Selector.MatchLabels)

	return pod
}

// restartTestRolloutPods is a replica set whose second member still runs the old revision.
func restartTestRolloutPods(sts *appsv1.StatefulSet) []corev1.Pod {
	return []corev1.Pod{
		restartTestMemberPod(sts, 0, restartTestUpdateRevision, true),
		restartTestMemberPod(sts, 1, restartTestOldRevision, true),
		restartTestMemberPod(sts, 2, restartTestUpdateRevision, true),
	}
}

// restartTestConvergedPods is a replica set whose members all run the desired revision.
func restartTestConvergedPods(sts *appsv1.StatefulSet) []corev1.Pod {
	return []corev1.Pod{
		restartTestMemberPod(sts, 0, restartTestUpdateRevision, true),
		restartTestMemberPod(sts, 1, restartTestUpdateRevision, true),
		restartTestMemberPod(sts, 2, restartTestUpdateRevision, true),
	}
}

// restartTestMemberProcesses returns the OM state of every member at goal, except member <preparedIndex> which is
// prepared for its pod to be replaced (-1 when no member is prepared).
func restartTestMemberProcesses(rs *mdbv1.MongoDB, preparedIndex int) []om.ProcessStatus {
	processes := make([]om.ProcessStatus, 0, rs.Spec.Members)
	for i := range rs.Spec.Members {
		name := fmt.Sprintf("%s-%d", rs.Name, i)
		if i == preparedIndex {
			processes = append(processes, restartTestPreparedProcess(name))
			continue
		}
		processes = append(processes, restartTestAtGoalProcess(name))
	}

	return processes
}

func restartTestAtGoalProcess(name string) om.ProcessStatus {
	return om.ProcessStatus{Name: name, Hostname: name, LastGoalVersionAchieved: restartTestGoalVersion}
}

func restartTestPreparedProcess(name string) om.ProcessStatus {
	return om.ProcessStatus{
		Name:                    name,
		Hostname:                name,
		LastGoalVersionAchieved: restartTestGoalVersion - 1,
		Execution:               restartTestReplacementExecution(restartTestGoalVersion, time.Now()),
	}
}

// restartTestReportProcesses makes the mocked connection report the given processes with fresh agent pings.
func restartTestReportProcesses(conn *om.MockedOmConnection, agentHostnames []string, processes []om.ProcessStatus) {
	conn.ReadAutomationStatusFunc = func() (*om.AutomationStatus, error) {
		return &om.AutomationStatus{GoalVersion: restartTestGoalVersion, Processes: processes}, nil
	}
	conn.ReadAutomationAgentsFunc = func(int) (om.Paginated, error) {
		agents := make([]om.AgentStatus, 0, len(agentHostnames))
		for _, hostname := range agentHostnames {
			agents = append(agents, om.AgentStatus{Hostname: hostname, LastConf: time.Now().Format(time.RFC3339), TypeName: "AUTOMATION"})
		}

		return om.AutomationAgentStatusResponse{AutomationAgents: agents}, nil
	}
}

// restartTestReportConverged makes the mocked connection report every member registered and at goal. Needed because
// the mock's agent statuses carry no agent type, which the OM cluster state reader rejects.
func restartTestReportConverged(conn *om.MockedOmConnection, rs *mdbv1.MongoDB) {
	hostnames, _ := dns.GetDNSNames(rs.Name, rs.ServiceName(), rs.Namespace, rs.Spec.GetClusterDomain(), rs.Spec.Members, rs.Spec.GetExternalDomain())
	restartTestReportProcesses(conn, hostnames, restartTestMemberProcesses(rs, -1))
}

// restartTestOMConnection returns a mocked Ops Manager connection reporting the given processes with fresh agent pings.
func restartTestOMConnection(processes ...om.ProcessStatus) *om.MockedOmConnection {
	hostnames := make([]string, 0, len(processes))
	for _, process := range processes {
		hostnames = append(hostnames, process.Hostname)
	}
	conn := om.NewMockedOmConnection(nil)
	restartTestReportProcesses(conn, hostnames, processes)

	return conn
}

// restartTestClusterStatefulSet is the StatefulSet of one member cluster of the resource.
func restartTestClusterStatefulSet(name string, replicas int32) appsv1.StatefulSet {
	return appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: mock.TestNamespace},
		Spec: appsv1.StatefulSetSpec{
			Replicas: new(replicas),
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": name}},
		},
	}
}

// TestCoordinateRestartsAcrossStatefulSets checks that one restart pass deletes through the client of the cluster
// that owns the chosen pod and leaves the other cluster's pods alone.
func TestCoordinateRestartsAcrossStatefulSets(t *testing.T) {
	ctx := context.Background()
	const replicas = 2
	stsA := restartTestClusterStatefulSet("temple-a", replicas)
	stsB := restartTestClusterStatefulSet("temple-b", replicas)

	tests := []struct {
		name                      string
		clusterASecondPodRevision string
		clusterBSecondPodRevision string
		expectedGenerationA       int64
		processes                 []om.ProcessStatus
		expectedDeletedPod        string
		expectedPhase             status.Phase
		expectedMessage           string
		expectedRolloutStatus     string
	}{
		{
			name:                      "a prepared pod is deleted through its own cluster",
			clusterASecondPodRevision: restartTestOldRevision,
			clusterBSecondPodRevision: restartTestClusterBUpdateRevision,
			processes:                 []om.ProcessStatus{restartTestAtGoalProcess("temple-a-0"), restartTestPreparedProcess("temple-a-1"), restartTestAtGoalProcess("temple-b-0"), restartTestAtGoalProcess("temple-b-1")},
			expectedDeletedPod:        "temple-a-1",
			expectedPhase:             status.PhaseRunning,
			expectedRolloutStatus:     "StatefulSet temple is rolling out revision %s, %s: 3/4 pods updated",
		},
		{
			name:                      "a prepared pod of the second cluster is deleted through that cluster",
			clusterASecondPodRevision: restartTestClusterAUpdateRevision,
			clusterBSecondPodRevision: restartTestOldRevision,
			processes:                 []om.ProcessStatus{restartTestAtGoalProcess("temple-a-0"), restartTestAtGoalProcess("temple-a-1"), restartTestAtGoalProcess("temple-b-0"), restartTestPreparedProcess("temple-b-1")},
			expectedDeletedPod:        "temple-b-1",
			expectedPhase:             status.PhaseRunning,
			expectedRolloutStatus:     "StatefulSet temple is rolling out revision %s, %s: 3/4 pods updated",
		},
		{
			name:                      "a revision that is not available in the first cluster blocks the restart",
			clusterASecondPodRevision: restartTestOldRevision,
			clusterBSecondPodRevision: restartTestClusterBUpdateRevision,
			expectedGenerationA:       1,
			processes:                 []om.ProcessStatus{restartTestAtGoalProcess("temple-a-0"), restartTestPreparedProcess("temple-a-1"), restartTestAtGoalProcess("temple-b-0"), restartTestAtGoalProcess("temple-b-1")},
			expectedPhase:             status.PhasePending,
			expectedMessage:           "StatefulSet temple-a revision is not available yet",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clientA, _ := mock.NewDefaultFakeClient(restartTestClusterObjects(&stsA, restartTestClusterAUpdateRevision, tt.clusterASecondPodRevision)...)
			clientB, _ := mock.NewDefaultFakeClient(restartTestClusterObjects(&stsB, restartTestClusterBUpdateRevision, tt.clusterBSecondPodRevision)...)
			targets := []restartTarget{
				{client: clientA, key: kube.ObjectKey(mock.TestNamespace, stsA.Name), expectedGeneration: tt.expectedGenerationA},
				{client: clientB, key: kube.ObjectKey(mock.TestNamespace, stsB.Name), expectedGeneration: 0},
			}

			rollout, st := coordinateRestarts(ctx, restartTestOMConnection(tt.processes...), "temple", targets, zap.S())

			assert.Equal(t, tt.expectedPhase, st.Phase())
			if tt.expectedMessage != "" {
				assert.Equal(t, tt.expectedMessage, statusMessage(st))
			}
			for _, pod := range []string{"temple-a-0", "temple-a-1"} {
				restartTestAssertPodPresence(ctx, t, clientA, pod, tt.expectedDeletedPod)
			}
			for _, pod := range []string{"temple-b-0", "temple-b-1"} {
				restartTestAssertPodPresence(ctx, t, clientB, pod, tt.expectedDeletedPod)
			}
			if tt.expectedRolloutStatus == "" {
				assert.Nil(t, rollout)
			} else {
				require.NotNil(t, rollout)
				assert.Equal(t, status.PhasePending, rollout.Phase())
				revA, err := clientA.GetStatefulSet(ctx, kube.ObjectKey(mock.TestNamespace, stsA.Name))
				require.NoError(t, err)
				revB, err := clientB.GetStatefulSet(ctx, kube.ObjectKey(mock.TestNamespace, stsB.Name))
				require.NoError(t, err)
				assert.Equal(t, fmt.Sprintf(tt.expectedRolloutStatus, revA.Status.UpdateRevision, revB.Status.UpdateRevision), statusMessage(rollout))
			}
		})
	}
}

// restartTestClusterObjects returns a StatefulSet with one member pod on the update revision and one on the old revision.
func restartTestClusterObjects(sts *appsv1.StatefulSet, updateRevision, secondPodRevision string) []client.Object {
	pods := []corev1.Pod{
		restartTestMemberPod(sts, 0, updateRevision, true),
		restartTestMemberPod(sts, 1, secondPodRevision, true),
	}
	objects := []client.Object{sts}
	for i := range pods {
		objects = append(objects, &pods[i])
	}

	return objects
}

// restartTestAssertPodPresence checks that the pod is still there, or gone when it is the deleted pod.
func restartTestAssertPodPresence(ctx context.Context, t *testing.T, c kubernetesClient.Client, name, deletedPod string) {
	t.Helper()
	err := c.Get(ctx, kube.ObjectKey(mock.TestNamespace, name), &corev1.Pod{})
	if name == deletedPod {
		assert.True(t, apiErrors.IsNotFound(err), "expected pod %s to be deleted, got %v", name, err)
		return
	}
	assert.NoError(t, err, name)
}
