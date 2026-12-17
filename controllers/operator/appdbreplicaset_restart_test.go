package operator

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"

	"github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/status"
	"github.com/mongodb/mongodb-kubernetes/controllers/om"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/construct"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/mock"
	"github.com/mongodb/mongodb-kubernetes/pkg/automationconfig"
	"github.com/mongodb/mongodb-kubernetes/pkg/images"
	"github.com/mongodb/mongodb-kubernetes/pkg/kube"
	"github.com/mongodb/mongodb-kubernetes/pkg/util"
	"github.com/mongodb/mongodb-kubernetes/pkg/util/architectures"
)

func TestSetDesiredInfraRevisions(t *testing.T) {
	ac := automationconfig.AutomationConfig{Processes: []automationconfig.Process{{Name: "om-db-0"}, {Name: "om-db-1", DesiredInfraRevision: "stale"}}}

	setDesiredInfraRevisions(map[string]string{"om-db-0": "om-db-new"})(&ac)

	assert.Equal(t, "om-db-new", ac.Processes[0].DesiredInfraRevision)
	assert.Empty(t, ac.Processes[1].DesiredInfraRevision)
}

func TestAppDBUpdateStrategy(t *testing.T) {
	headless := func(strategy appsv1.StatefulSetUpdateStrategyType, rolledOut bool) *appsv1.StatefulSet {
		sts := restartTestClusterStatefulSet("om-db", 3)
		sts.Spec.UpdateStrategy.Type = strategy
		sts.Spec.Template.Spec.Containers = []corev1.Container{{Name: util.AgentContainerName, Env: []corev1.EnvVar{{
			Name: util.InfraRevisionEnv, ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.labels['controller-revision-hash']"}},
		}}}, {Name: util.ReporterContainerName}}
		sts.Status = appsv1.StatefulSetStatus{UpdateRevision: "om-db-new", CurrentRevision: "om-db-old", UpdatedReplicas: 1}
		if rolledOut {
			sts.Status.CurrentRevision, sts.Status.UpdatedReplicas = "om-db-new", 3
		}
		return &sts
	}
	withoutReporter := headless(appsv1.RollingUpdateStatefulSetStrategyType, true)
	withoutReporter.Spec.Template.Spec.Containers = nil
	withoutReporterOnDelete := headless(appsv1.OnDeleteStatefulSetStrategyType, false)
	withoutReporterOnDelete.Spec.Template.Spec.Containers = withoutReporterOnDelete.Spec.Template.Spec.Containers[:1]

	tests := []struct {
		name     string
		existing *appsv1.StatefulSet
		want     appsv1.StatefulSetUpdateStrategyType
	}{
		{name: "new StatefulSet", existing: nil, want: appsv1.OnDeleteStatefulSetStrategyType},
		{name: "already OnDelete", existing: headless(appsv1.OnDeleteStatefulSetStrategyType, false), want: appsv1.OnDeleteStatefulSetStrategyType},
		{name: "OnDelete without the reporter", existing: withoutReporterOnDelete, want: appsv1.RollingUpdateStatefulSetStrategyType},
		{name: "pods created before the reporter", existing: withoutReporter, want: appsv1.RollingUpdateStatefulSetStrategyType},
		{name: "first rollout with the reporter in progress", existing: headless(appsv1.RollingUpdateStatefulSetStrategyType, false), want: appsv1.RollingUpdateStatefulSetStrategyType},
		{name: "first rollout with the reporter done", existing: headless(appsv1.RollingUpdateStatefulSetStrategyType, true), want: appsv1.OnDeleteStatefulSetStrategyType},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, appDBUpdateStrategy(tt.existing))
		})
	}
}

func appDBRestartTestExecution(t *testing.T, step string, version int, reportedAt time.Time) string {
	t.Helper()
	value, err := json.Marshal(om.ProcessExecution{AutomationConfigVersion: version, Step: step, ReportedAt: reportedAt})
	require.NoError(t, err)
	return string(value)
}

func TestPodAnnotationRestartState(t *testing.T) {
	sts := restartTestClusterStatefulSet("om-db", 3)
	reported := restartTestMemberPod(&sts, 0, restartTestOldRevision, true)
	reported.Annotations = map[string]string{agentExecutionAnnotation: appDBRestartTestExecution(t, om.ExecutionStepWaitNodeReplacement, 7, time.Now())}
	corrupt := restartTestMemberPod(&sts, 1, restartTestOldRevision, true)
	corrupt.Annotations = map[string]string{agentExecutionAnnotation: "{not json"}
	missing := restartTestMemberPod(&sts, 2, restartTestOldRevision, true)

	state, err := podAnnotationRestartState(7)(context.Background(), []restartMember{{Pod: reported}, {Pod: corrupt}, {Pod: missing}})

	require.NoError(t, err)
	assert.Equal(t, 7, state.GoalVersion)
	require.Len(t, state.ProcessStateMap, 1)
	assert.Equal(t, om.ExecutionStepWaitNodeReplacement, state.ProcessStateMap["om-db-0"].Execution.Step)
}

// TestCoordinateRestartsFromPodAnnotations checks that the headless state source replaces a pod only on a current,
// fresh report for the goal version.
func TestCoordinateRestartsFromPodAnnotations(t *testing.T) {
	const goalVersion = 7
	tests := []struct {
		name        string
		execution   func(t *testing.T) string
		wantDeleted bool
	}{
		{name: "waiting for node replacement", execution: func(t *testing.T) string {
			return appDBRestartTestExecution(t, om.ExecutionStepWaitNodeReplacement, goalVersion, time.Now())
		}, wantDeleted: true},
		{name: "report for an older version", execution: func(t *testing.T) string {
			return appDBRestartTestExecution(t, om.ExecutionStepWaitNodeReplacement, goalVersion-1, time.Now())
		}},
		{name: "stale report", execution: func(t *testing.T) string {
			return appDBRestartTestExecution(t, om.ExecutionStepWaitNodeReplacement, goalVersion, time.Now().Add(-om.StaleProcessDuration-time.Minute))
		}},
		{name: "waiting for its turn", execution: func(t *testing.T) string {
			return appDBRestartTestExecution(t, om.ExecutionStepWaitCanUpdate, goalVersion, time.Now())
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			sts := restartTestClusterStatefulSet("om-db", 1)
			pod := restartTestMemberPod(&sts, 0, restartTestOldRevision, true)
			pod.Annotations = map[string]string{agentExecutionAnnotation: tt.execution(t)}
			c, _ := mock.NewDefaultFakeClient(&sts, &pod)
			targets := []restartTarget{{client: c, key: kube.ObjectKey(mock.TestNamespace, sts.Name)}}

			_, st := coordinateRestarts(ctx, podAnnotationRestartState(goalVersion), "om-db", targets, zap.S())

			assert.Equal(t, status.PhaseRunning, st.Phase())
			deleted := ""
			if tt.wantDeleted {
				deleted = "om-db-0"
			}
			restartTestAssertPodPresence(ctx, t, c, "om-db-0", deleted)
		})
	}
}

func TestPodExecutionIgnoresPodsWithoutReport(t *testing.T) {
	assert.Nil(t, podExecution(corev1.Pod{}))
}

func TestReconcileAppDB_StaticGAHeadlessRestarts(t *testing.T) {
	tests := []struct {
		name          string
		reporterImage string
		wantHeadless  bool
	}{
		{name: "reporter image set", reporterImage: "mongodb-reporter:1.0.0", wantHeadless: true},
		{name: "no reporter image", reporterImage: "", wantHeadless: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			opsManager := DefaultOpsManagerBuilder().SetAppDbMembers(3).Build()
			fakeClient, omConnectionFactory := mock.NewDefaultFakeClient()
			require.NoError(t, createOpsManagerUserPasswordSecret(ctx, fakeClient, opsManager, "pass"))
			imageUrls := images.ImageUrls{util.MongodbReporterImageEnv: tt.reporterImage}
			reconciler, err := NewAppDBReplicaSetReconciler(ctx, imageUrls, "", opsManager, NewReconcileCommonController(ctx, fakeClient, nil),
				omConnectionFactory.GetConnectionFunc, nil, architectures.StaticGA, "", "mongodb-proxy:1.0.0", corev1.PullIfNotPresent, zap.S())
			require.NoError(t, err)
			require.NoError(t, fakeClient.Create(ctx, opsManager))

			_, err = reconciler.ReconcileAppDB(ctx, opsManager)
			require.NoError(t, err)

			sts, err := fakeClient.GetStatefulSet(ctx, opsManager.AppDBStatefulSetObjectKey(0))
			require.NoError(t, err)
			wantStrategy := appsv1.RollingUpdateStatefulSetStrategyType
			if tt.wantHeadless {
				wantStrategy = appsv1.OnDeleteStatefulSetStrategyType
			}
			assert.Equal(t, wantStrategy, sts.Spec.UpdateStrategy.Type)
			assert.Equal(t, tt.wantHeadless, construct.HasAgentInfraRevisionEnv(sts))
			assert.Equal(t, tt.wantHeadless, slices.ContainsFunc(sts.Spec.Template.Spec.Containers, func(c corev1.Container) bool { return c.Name == util.ReporterContainerName }))

			ac, err := automationconfig.ReadFromSecret(ctx, fakeClient, kube.ObjectKey(opsManager.Namespace, opsManager.Spec.AppDB.AutomationConfigSecretName()))
			require.NoError(t, err)
			require.Len(t, ac.Processes, 3)
			wantRevision := ""
			if tt.wantHeadless {
				wantRevision = sts.Status.UpdateRevision
				require.NotEmpty(t, wantRevision)
			}
			for _, p := range ac.Processes {
				assert.Equal(t, wantRevision, p.DesiredInfraRevision, p.Name)
			}
		})
	}
}
