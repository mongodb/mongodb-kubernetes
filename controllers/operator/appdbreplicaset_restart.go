package operator

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"go.uber.org/zap"
	"sigs.k8s.io/controller-runtime/pkg/client"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiErrors "k8s.io/apimachinery/pkg/api/errors"

	omv1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/om"
	"github.com/mongodb/mongodb-kubernetes/controllers/om"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/agents"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/construct"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/workflow"
	"github.com/mongodb/mongodb-kubernetes/pkg/automationconfig"
	"github.com/mongodb/mongodb-kubernetes/pkg/multicluster"
	"github.com/mongodb/mongodb-kubernetes/pkg/util"
	"github.com/mongodb/mongodb-kubernetes/pkg/util/architectures"
	"github.com/mongodb/mongodb-kubernetes/pkg/util/env"
)

// agentExecutionAnnotation is written by the mongodb-reporter sidecar. It must match the reporter's annotation key.
const agentExecutionAnnotation = "agent.mongodb.com/execution"

// usesHeadlessRestarts reports whether the AppDB pods are replaced one at a time by the operator.
func (r *ReconcileAppDbReplicaSet) usesHeadlessRestarts(opsManager *omv1.MongoDBOpsManager) bool {
	return construct.UsesAppDBHeadlessRestarts(architectures.GetArchitecture(opsManager.Annotations, r.defaultArchitecture), r.imageUrls[util.MongodbReporterImageEnv])
}

// appDBMemberStatefulSet is the AppDB StatefulSet of one healthy member cluster.
type appDBMemberStatefulSet struct {
	memberCluster multicluster.MemberCluster
	sts           appsv1.StatefulSet
}

// appDBStatefulSets returns the existing AppDB StatefulSets of the healthy member clusters.
func (r *ReconcileAppDbReplicaSet) appDBStatefulSets(ctx context.Context, opsManager *omv1.MongoDBOpsManager) ([]appDBMemberStatefulSet, error) {
	var result []appDBMemberStatefulSet
	for _, memberCluster := range r.helper.GetHealthyMemberClusters() {
		sts, err := memberCluster.Client.GetStatefulSet(ctx, opsManager.AppDBStatefulSetObjectKey(memberCluster.Index))
		if err != nil {
			if apiErrors.IsNotFound(err) {
				continue
			}
			return nil, err
		}
		result = append(result, appDBMemberStatefulSet{memberCluster: memberCluster, sts: sts})
	}
	return result, nil
}

// runsReporter reports whether the StatefulSet's pod template has the reporter sidecar and the agent revision env.
func runsReporter(sts appsv1.StatefulSet) bool {
	return construct.HasAgentInfraRevisionEnv(sts) && slices.ContainsFunc(sts.Spec.Template.Spec.Containers, func(c corev1.Container) bool {
		return c.Name == util.ReporterContainerName
	})
}

// appDBUpdateStrategy keeps an AppDB StatefulSet on RollingUpdate until its pods all run the reporter. Pods created
// without it can't report their state, so only a regular rollout can replace them.
func appDBUpdateStrategy(existing *appsv1.StatefulSet) appsv1.StatefulSetUpdateStrategyType {
	if existing == nil {
		return appsv1.OnDeleteStatefulSetStrategyType
	}
	if !runsReporter(*existing) {
		return appsv1.RollingUpdateStatefulSetStrategyType
	}
	if existing.Spec.UpdateStrategy.Type == appsv1.OnDeleteStatefulSetStrategyType {
		return appsv1.OnDeleteStatefulSetStrategyType
	}
	status := existing.Status
	rolledOut := status.ObservedGeneration == existing.Generation && status.UpdateRevision == status.CurrentRevision &&
		existing.Spec.Replicas != nil && status.UpdatedReplicas == *existing.Spec.Replicas
	if rolledOut {
		return appsv1.OnDeleteStatefulSetStrategyType
	}
	return appsv1.RollingUpdateStatefulSetStrategyType
}

// podExecution returns the agent state the reporter published on the pod, or nil if there is none yet.
func podExecution(pod corev1.Pod) *om.ProcessExecution {
	value, ok := pod.Annotations[agentExecutionAnnotation]
	if !ok {
		return nil
	}
	execution := &om.ProcessExecution{}
	if err := json.Unmarshal([]byte(value), execution); err != nil {
		return nil
	}
	return execution
}

// podAnnotationRestartState builds the restart coordinator's agent state from the reporter annotations. AppDB
// processes are named after their pods.
func podAnnotationRestartState(goalVersion int) restartStateGetter {
	return func(_ context.Context, members []restartMember) (agents.MongoDBClusterStateInOM, error) {
		state := agents.MongoDBClusterStateInOM{GoalVersion: goalVersion, ProcessStateMap: map[string]agents.ProcessState{}}
		for _, member := range members {
			if execution := podExecution(member.Pod); execution != nil {
				state.ProcessStateMap[member.Pod.Name] = agents.ProcessState{ProcessName: member.Pod.Name, Execution: execution}
			}
		}
		return state, nil
	}
}

// appDBDesiredInfraRevisions returns the desired revision of every AppDB process: the update revision of its
// StatefulSet, or the revision it already has when that StatefulSet can't be read or hasn't observed its spec. It is
// read once per publish, so every member cluster gets the same automation config.
func (r *ReconcileAppDbReplicaSet) appDBDesiredInfraRevisions(ctx context.Context, opsManager *omv1.MongoDBOpsManager) (map[string]string, error) {
	existing, err := r.getExistingAutomationConfig(ctx, opsManager, opsManager.Spec.AppDB.AutomationConfigSecretName())
	if err != nil {
		return nil, err
	}
	members, err := r.appDBStatefulSets(ctx, opsManager)
	if err != nil {
		return nil, err
	}
	stsRevisions := map[string]string{}
	for _, m := range members {
		switch {
		case m.sts.Spec.UpdateStrategy.Type != appsv1.OnDeleteStatefulSetStrategyType || !runsReporter(m.sts):
			// During its first rollout a new pod would park on an old revision and never become ready.
			stsRevisions[m.sts.Name] = ""
		case m.sts.Status.ObservedGeneration == m.sts.Generation && m.sts.Status.UpdateRevision != "":
			stsRevisions[m.sts.Name] = m.sts.Status.UpdateRevision
		}
	}
	revisions := map[string]string{}
	for _, p := range existing.Processes {
		revisions[p.Name] = p.DesiredInfraRevision
	}
	for _, p := range r.generateProcessList(opsManager) {
		if revision, ok := stsRevisions[p.Name[:max(strings.LastIndex(p.Name, "-"), 0)]]; ok {
			revisions[p.Name] = revision
		}
	}
	return revisions, nil
}

// setDesiredInfraRevisions is a process modification. It runs before the builder compares with the previous
// automation config, so a revision change alone bumps the version.
func setDesiredInfraRevisions(revisions map[string]string) automationconfig.Modification {
	return func(ac *automationconfig.AutomationConfig) {
		for i := range ac.Processes {
			ac.Processes[i].DesiredInfraRevision = revisions[ac.Processes[i].Name]
		}
	}
}

// anyAppDBAgentParked reports whether an agent waits for the operator before it can reach the goal version. Such
// an agent never reaches the goal state on its own, so waiting for it would block its own replacement.
func (r *ReconcileAppDbReplicaSet) anyAppDBAgentParked(ctx context.Context, opsManager *omv1.MongoDBOpsManager, goalVersion int) (bool, error) {
	members, err := r.appDBStatefulSets(ctx, opsManager)
	if err != nil {
		return false, err
	}
	now := time.Now()
	for _, m := range members {
		pods := &corev1.PodList{}
		if err := m.memberCluster.Client.List(ctx, pods, client.InNamespace(m.sts.Namespace), client.MatchingLabels(m.sts.Spec.Selector.MatchLabels)); err != nil {
			return false, err
		}
		for _, pod := range pods.Items {
			if execution := podExecution(pod); execution != nil && execution.IsParked(goalVersion, now) {
				return true, nil
			}
		}
	}
	return false, nil
}

// reconcileAppDBRestarts publishes the StatefulSet revisions to the agents and replaces at most one AppDB pod whose
// agent waits for node replacement. Once no pod is left to replace, it waits for the agents to reach the goal state.
func (r *ReconcileAppDbReplicaSet) reconcileAppDBRestarts(ctx context.Context, opsManager *omv1.MongoDBOpsManager, podVars *env.PodEnvVars, appdbOpts construct.AppDBStatefulSetOptions, log *zap.SugaredLogger) workflow.Status {
	goalVersion, status := r.deployAutomationConfigOnHealthyClusters(ctx, log, opsManager, podVars, appdbOpts)
	if !status.IsOK() {
		return status
	}

	members, err := r.appDBStatefulSets(ctx, opsManager)
	if err != nil {
		return workflow.Failed(err)
	}
	var targets []restartTarget
	for _, m := range members {
		if m.sts.Spec.UpdateStrategy.Type != appsv1.OnDeleteStatefulSetStrategyType {
			// The first rollout with the reporter is a RollingUpdate. The next reconcile switches it to OnDelete.
			return workflow.Pending("StatefulSet %s is rolling out the mongodb-reporter", m.sts.Name).WithRetry(3)
		}
		targets = append(targets, restartTarget{client: m.memberCluster.Client, key: client.ObjectKeyFromObject(&m.sts), expectedGeneration: m.sts.Generation})
	}

	rollout, status := coordinateRestarts(ctx, podAnnotationRestartState(goalVersion), opsManager.Spec.AppDB.Name(), targets, log)
	if !status.IsOK() {
		return status
	}
	if rollout != nil {
		return rollout
	}
	return r.allAgentsReachedGoalState(ctx, opsManager, goalVersion, log)
}
