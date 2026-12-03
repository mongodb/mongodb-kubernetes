package operator

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"go.uber.org/zap"
	"golang.org/x/xerrors"
	"k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1 "k8s.io/api/core/v1"

	"github.com/mongodb/mongodb-kubernetes/controllers/om"
	"github.com/mongodb/mongodb-kubernetes/controllers/om/process"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/agents"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/workflow"
	kubernetesClient "github.com/mongodb/mongodb-kubernetes/pkg/kube/client"
	"github.com/mongodb/mongodb-kubernetes/pkg/statefulset"
)

// controllerRevisionHashLabel is set by Kubernetes on every pod of a StatefulSet to the revision it was created from.
const controllerRevisionHashLabel = "controller-revision-hash"

// restartNoWaitingReason is reported when no member has prepared its process for a pod replacement.
const restartNoWaitingReason = "no pod is waiting for node replacement"

// restartDecision is the outcome of one restart coordination pass: at most one member pod is replaced per pass.
type restartDecision struct {
	PodToDelete  *corev1.Pod
	Rolling      bool
	UpdatedPods  int
	ReadyPods    int
	ExpectedPods int
	Reason       string
}

// restartMember is a member pod with the revision its StatefulSet is rolling out.
type restartMember struct {
	Pod            corev1.Pod
	UpdateRevision string
}

// restartTarget is one StatefulSet of the resource, with the client of the cluster it lives in.
type restartTarget struct {
	client             kubernetesClient.Client
	key                client.ObjectKey
	expectedGeneration int64
}

// decideNextRestart picks the single member pod that may be deleted now. static-ga member pods are only ever
// replaced by the operator, so a pod is deleted only once its agent has parked the process and every other member
// is healthy and already converged, which keeps the replica set at most one member down.
func decideNextRestart(expectedPods int, members []restartMember, cluster agents.MongoDBClusterStateInOM, now time.Time) restartDecision {
	// A pod's process is named either after the pod or with the k8s/<namespace> prefix, depending on the agent.
	stateByProcessName := make(map[string]agents.ProcessState, len(cluster.ProcessStateMap))
	for _, state := range cluster.ProcessStateMap {
		if state.ProcessName != "" {
			stateByProcessName[state.ProcessName] = state
		}
	}
	stateForPod := func(pod *corev1.Pod) (agents.ProcessState, bool) {
		if state, ok := stateByProcessName[pod.Name]; ok {
			return state, true
		}
		state, ok := stateByProcessName[process.PodNameToProcessName(pod.Name, pod.Namespace)]
		return state, ok
	}

	decision := restartDecision{ExpectedPods: expectedPods}
	preparedPodIndex := -1
	var preparedPods []string
	for i := range members {
		pod := &members[i].Pod
		if pod.Labels[controllerRevisionHashLabel] == members[i].UpdateRevision {
			decision.UpdatedPods++
		} else {
			decision.Rolling = true
		}
		if podIsReady(pod) {
			decision.ReadyPods++
		}
		if state, ok := stateForPod(pod); ok && state.Execution.IsWaitingForNodeReplacement(cluster.GoalVersion, now) {
			preparedPodIndex = i
			preparedPods = append(preparedPods, pod.Name)
		}
	}

	if preparedPodIndex < 0 {
		decision.Reason = restartNoWaitingReason
		return decision
	}
	if len(preparedPods) > 1 {
		// The agents park one process at a time; more than one means we cannot tell which replacement is safe.
		decision.Reason = fmt.Sprintf("%d pods are waiting for node replacement (%s), expected exactly one", len(preparedPods), strings.Join(preparedPods, ", "))
		return decision
	}

	prepared := &members[preparedPodIndex].Pod
	if prepared.Labels[controllerRevisionHashLabel] == members[preparedPodIndex].UpdateRevision {
		decision.Reason = fmt.Sprintf("pod %s is already on the desired revision", prepared.Name)
		return decision
	}
	if len(members) != expectedPods {
		decision.Reason = fmt.Sprintf("expected %d pods, found %d", expectedPods, len(members))
		return decision
	}
	if decision.ReadyPods != len(members) {
		decision.Reason = fmt.Sprintf("only %d of %d pods are ready", decision.ReadyPods, len(members))
		return decision
	}

	for i := range members {
		if i == preparedPodIndex {
			continue
		}
		pod := &members[i].Pod
		state, ok := stateForPod(pod)
		if pod.Labels[controllerRevisionHashLabel] == members[i].UpdateRevision {
			if !ok || state.GoalVersionAchieved < cluster.GoalVersion || len(state.Plan) != 0 || state.IsStale() {
				decision.Reason = fmt.Sprintf("pod %s has not reached the goal state in Ops Manager yet", pod.Name)
				return decision
			}
			continue
		}
		// A member on the old revision must be idle or waiting for its turn; any other step means it is changing.
		idle := state.Execution == nil && state.GoalVersionAchieved >= cluster.GoalVersion && len(state.Plan) == 0
		settled := ok && !state.IsStale() && (idle || state.Execution.IsParked(cluster.GoalVersion, now))
		if !settled {
			decision.Reason = fmt.Sprintf("pod %s is not settled in Ops Manager yet", pod.Name)
			return decision
		}
	}

	decision.PodToDelete = prepared
	decision.Reason = fmt.Sprintf("agent on pod %s is waiting for node replacement", prepared.Name)
	return decision
}

func podIsReady(pod *corev1.Pod) bool {
	if pod.DeletionTimestamp != nil {
		return false
	}
	for _, condition := range pod.Status.Conditions {
		if condition.Type == corev1.PodReady {
			return condition.Status == corev1.ConditionTrue
		}
	}
	return false
}

// coordinateRestarts deletes at most one member pod per reconcile, and only once its agent has prepared the process
// for the replacement. Until every member runs the update revision the reconcile reports progress and requeues.
func (r *ReplicaSetReconcilerHelper) coordinateRestarts(ctx context.Context, conn om.Connection, expectedGeneration int64) workflow.Status {
	target := restartTarget{client: r.reconciler.client, key: r.resource.ObjectKey(), expectedGeneration: expectedGeneration}
	rollout, status := coordinateRestarts(ctx, conn, r.resource.Name, []restartTarget{target}, r.log)
	r.rolloutStatus = rollout
	return status
}

// coordinateRestarts runs one restart pass over the StatefulSets of a resource, which may live in different clusters.
// rollout is the non-blocking progress status (nil when no StatefulSet is rolling out); status is what the reconcile
// must return now.
func coordinateRestarts(ctx context.Context, conn om.Connection, resourceName string, targets []restartTarget, log *zap.SugaredLogger) (rollout workflow.Status, status workflow.Status) {
	var members []restartMember
	var memberClients []kubernetesClient.Client
	var revisions []string
	expectedPods := 0
	for _, target := range targets {
		revision, err := statefulset.GetUpdateRevision(ctx, target.key.Namespace, target.key.Name, &target.expectedGeneration, target.client)
		if err != nil {
			return nil, workflow.Failed(err)
		}
		if revision == "" {
			return nil, workflow.Pending("StatefulSet %s revision is not available yet", target.key.Name).WithRetry(3)
		}

		sts, err := target.client.GetStatefulSet(ctx, target.key)
		if err != nil {
			return nil, workflow.Failed(err)
		}
		pods := &corev1.PodList{}
		if err := target.client.List(ctx, pods, client.InNamespace(target.key.Namespace), client.MatchingLabels(sts.Spec.Selector.MatchLabels)); err != nil {
			return nil, workflow.Failed(err)
		}
		for _, pod := range pods.Items {
			members = append(members, restartMember{Pod: pod, UpdateRevision: revision})
			memberClients = append(memberClients, target.client)
		}
		revisions = append(revisions, revision)
		expectedPods += int(*sts.Spec.Replicas)
	}

	cluster, err := agents.GetMongoDBClusterState(ctx, conn)
	if err != nil {
		return nil, workflow.Failed(err)
	}

	decision := decideNextRestart(expectedPods, members, cluster, time.Now())
	switch {
	case decision.Rolling:
		slices.Sort(revisions)
		revisions = slices.Compact(revisions)
		rollout = workflow.Pending("StatefulSet %s is rolling out revision %s: %d/%d pods updated", resourceName, strings.Join(revisions, ", "), decision.UpdatedPods, decision.ExpectedPods).WithRetry(10)
	case decision.ReadyPods != decision.ExpectedPods:
		return nil, workflow.Pending("StatefulSet %s: not all pods are ready (wanted: %d, ready: %d)", resourceName, decision.ExpectedPods, decision.ReadyPods).WithRetry(3)
	}

	if decision.PodToDelete == nil {
		// Only a rollout in progress is worth an Info line; at steady state this runs on every reconcile.
		if decision.Rolling {
			log.Infof("Not restarting a member of replica set %s: %s", resourceName, decision.Reason)
		}
		return rollout, workflow.OK()
	}

	pod := decision.PodToDelete
	i := slices.IndexFunc(members, func(m restartMember) bool { return m.Pod.Name == pod.Name })
	log.Infof("Restarting pod %s of replica set %s on revision %s: %s", pod.Name, resourceName, members[i].UpdateRevision, decision.Reason)
	// The UID precondition keeps a pod that was recreated in the meantime from being deleted.
	if err := memberClients[i].Delete(ctx, pod, client.Preconditions{UID: &pod.UID}); err != nil {
		if errors.IsNotFound(err) {
			log.Infof("Pod %s was already deleted: %s", pod.Name, err)
			return rollout, workflow.OK()
		}
		if errors.IsConflict(err) {
			log.Infof("Pod %s was replaced while it was being restarted: %s", pod.Name, err)
			return rollout, workflow.Pending("Pod %s was replaced while it was being restarted", pod.Name).WithRetry(3)
		}
		return rollout, workflow.Failed(xerrors.Errorf("failed to delete pod %s: %w", pod.Name, err))
	}

	return rollout, workflow.OK()
}
