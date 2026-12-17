package reporter

import (
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"k8s.io/client-go/kubernetes/fake"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8stesting "k8s.io/client-go/testing"

	"github.com/mongodb/mongodb-kubernetes/mongodb-community-operator/pkg/readiness/health"
)

var reportedAt = time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)

func readFixture(t *testing.T, name string) *health.Status {
	t.Helper()
	data, err := os.ReadFile("testdata/" + name)
	require.NoError(t, err)
	status := &health.Status{}
	require.NoError(t, json.Unmarshal(data, status))
	return status
}

func TestDeriveExecutionWaitingForNodeReplacement(t *testing.T) {
	state, ok := DeriveExecution(readFixture(t, "health-status-waiting-for-node-replacement.json"), "rs-0-pod-0", reportedAt)
	require.True(t, ok)
	require.Equal(t, ExecutionState{AutomationConfigVersion: 5, Move: "WaitAllRsMembersUp", Step: "WaitNodeReplacement", ReportedAt: reportedAt}, state)
}

func TestDeriveExecutionIdleProcess(t *testing.T) {
	// The newest plan is completed, so the process reports the version it achieved and no step.
	state, ok := DeriveExecution(readFixture(t, "health-status-idle.json"), "rs-0-pod-0", reportedAt)
	require.True(t, ok)
	require.Equal(t, ExecutionState{AutomationConfigVersion: 5, ReportedAt: reportedAt}, state)
}

func TestDeriveExecutionPlanWithoutVersion(t *testing.T) {
	// An agent that does not report the plan version must not pass off its last achieved version as the
	// version of the running plan.
	started := reportedAt.Add(-time.Minute)
	status := &health.Status{MmsStatus: map[string]health.MmsDirectorStatus{
		"rs-0-pod-0": {
			LastGoalStateClusterConfigVersion: 4,
			Plans: []*health.PlanStatus{{
				Started: &started,
				Moves:   []*health.MoveStatus{{Move: "WaitAllRsMembersUp", Steps: []*health.StepStatus{{Step: "WaitNodeReplacement", Started: &started}}}},
			}},
		},
	}}

	state, ok := DeriveExecution(status, "rs-0-pod-0", reportedAt)
	require.True(t, ok)
	require.Equal(t, ExecutionState{AutomationConfigVersion: 0, Move: "WaitAllRsMembersUp", Step: "WaitNodeReplacement", ReportedAt: reportedAt}, state)
}

func TestDeriveExecutionTakesTheLastOpenStep(t *testing.T) {
	// An earlier wait step keeps no completion time after the agent moved on, like in the readiness probe's
	// health-status-no-deadlock.json fixture. The later step is the current one.
	started := reportedAt.Add(-time.Minute)
	status := &health.Status{MmsStatus: map[string]health.MmsDirectorStatus{
		"rs-0-pod-0": {
			LastGoalStateClusterConfigVersion: 4,
			Plans: []*health.PlanStatus{{
				AutomationConfigVersion: 5,
				Started:                 &started,
				Moves: []*health.MoveStatus{
					{Move: "WaitRsInit", Steps: []*health.StepStatus{{Step: "WaitRsInit", Started: &started}}},
					nil,
					{Move: "WaitAllRsMembersUp", Steps: []*health.StepStatus{nil, {Step: "WaitNodeReplacement", Started: &started}}},
				},
			}},
		},
	}}

	state, ok := DeriveExecution(status, "rs-0-pod-0", reportedAt)
	require.True(t, ok)
	require.Equal(t, ExecutionState{AutomationConfigVersion: 5, Move: "WaitAllRsMembersUp", Step: "WaitNodeReplacement", ReportedAt: reportedAt}, state)
}

func TestDeriveExecutionRunningPlanBetweenSteps(t *testing.T) {
	// Between two steps the plan is still running, so the state must not look converged on the plan version.
	started := reportedAt.Add(-time.Minute)
	completed := reportedAt.Add(-30 * time.Second)
	status := &health.Status{MmsStatus: map[string]health.MmsDirectorStatus{
		"rs-0-pod-0": {
			LastGoalStateClusterConfigVersion: 4,
			Plans: []*health.PlanStatus{{
				AutomationConfigVersion: 5,
				Started:                 &started,
				Moves:                   []*health.MoveStatus{{Move: "ExternalNodeRestart", Steps: []*health.StepStatus{{Step: "PreStop", Started: &started, Completed: &completed}}}},
			}},
		},
	}}

	state, ok := DeriveExecution(status, "rs-0-pod-0", reportedAt)
	require.True(t, ok)
	require.Equal(t, ExecutionState{AutomationConfigVersion: 4, ReportedAt: reportedAt}, state)
}

func TestDeriveExecutionUnknownProcess(t *testing.T) {
	_, ok := DeriveExecution(readFixture(t, "health-status-idle.json"), "some-other-pod-0", reportedAt)
	require.False(t, ok)
}

func TestShouldPatch(t *testing.T) {
	last := ExecutionState{AutomationConfigVersion: 5, Move: "WaitAllRsMembersUp", Step: "WaitNodeReplacement", ReportedAt: reportedAt}
	heartbeat := 30 * time.Second

	rewritten := func(after time.Duration) ExecutionState {
		state := last
		state.ReportedAt = last.ReportedAt.Add(after)
		return state
	}
	changed := last
	changed.AutomationConfigVersion = 6

	require.True(t, shouldPatch(last, nil, heartbeat), "first state")
	require.True(t, shouldPatch(changed, &last, heartbeat), "changed state")
	require.False(t, shouldPatch(last, &last, heartbeat), "file not rewritten")
	require.False(t, shouldPatch(rewritten(29*time.Second), &last, heartbeat), "rewritten before the heartbeat")
	require.True(t, shouldPatch(rewritten(30*time.Second), &last, heartbeat), "rewritten at the heartbeat")
	require.True(t, shouldPatch(rewritten(31*time.Second), &last, heartbeat), "rewritten after the heartbeat")
}

func TestDeriveExecutionLastStartedStepCompleted(t *testing.T) {
	// An old wait step stays open, but a later step started and completed since, so the agent is between
	// steps and the old wait must not be reported as current.
	started := reportedAt.Add(-time.Minute)
	completed := reportedAt.Add(-30 * time.Second)
	status := &health.Status{MmsStatus: map[string]health.MmsDirectorStatus{
		"rs-0-pod-0": {
			LastGoalStateClusterConfigVersion: 4,
			Plans: []*health.PlanStatus{{
				AutomationConfigVersion: 5,
				Started:                 &started,
				Moves: []*health.MoveStatus{
					{Move: "WaitAllRsMembersUp", Steps: []*health.StepStatus{{Step: "WaitNodeReplacement", Started: &started}}},
					{Move: "Start", Steps: []*health.StepStatus{{Step: "StartFresh", Started: &started, Completed: &completed}}},
				},
			}},
		},
	}}

	state, ok := DeriveExecution(status, "rs-0-pod-0", reportedAt)
	require.True(t, ok)
	require.Equal(t, ExecutionState{AutomationConfigVersion: 4, ReportedAt: reportedAt}, state)
}

var testPodConfig = Config{PodName: "rs-0-pod-0", PodNamespace: "mongodb", PodUID: "pod-uid-1"}

func TestPatchExecutionAnnotationKeepsOtherAnnotations(t *testing.T) {
	client := fake.NewSimpleClientset(&corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "rs-0-pod-0", Namespace: "mongodb", UID: "pod-uid-1", Annotations: map[string]string{
			"agent.mongodb.com/version": "4",
		}},
	})

	state := ExecutionState{AutomationConfigVersion: 5, Move: "WaitAllRsMembersUp", Step: "WaitNodeReplacement", ReportedAt: reportedAt}
	require.NoError(t, patchExecutionAnnotation(t.Context(), client, testPodConfig, state))

	pod, err := client.CoreV1().Pods("mongodb").Get(t.Context(), "rs-0-pod-0", metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, "4", pod.Annotations["agent.mongodb.com/version"])
	require.JSONEq(t, `{"automationConfigVersion":5,"move":"WaitAllRsMembersUp","step":"WaitNodeReplacement","reportedAt":"2026-12-15T10:00:00Z"}`, pod.Annotations[ExecutionAnnotation])
}

func TestPatchExecutionAnnotationCarriesThePodUID(t *testing.T) {
	// The fake clientset does not enforce the UID precondition, so check the patch sends it.
	client := fake.NewSimpleClientset(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "rs-0-pod-0", Namespace: "mongodb", UID: "pod-uid-1"}})
	require.NoError(t, patchExecutionAnnotation(t.Context(), client, testPodConfig, ExecutionState{ReportedAt: reportedAt}))

	patch, ok := client.Actions()[0].(k8stesting.PatchAction)
	require.True(t, ok)
	var body struct {
		Metadata struct {
			UID string `json:"uid"`
		} `json:"metadata"`
	}
	require.NoError(t, json.Unmarshal(patch.GetPatch(), &body))
	require.Equal(t, "pod-uid-1", body.Metadata.UID)
}
