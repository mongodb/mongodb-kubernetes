package operator

import (
	"cmp"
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

// restartStateGetter returns the agent state of the member pods the restart decision is based on. Headless
// deployments, which have no Ops Manager, can read it from the pods instead.
type restartStateGetter func(ctx context.Context, members []restartMember) (agents.MongoDBClusterStateInOM, error)

// omRestartState reads the agent state from Ops Manager.
func omRestartState(conn om.Connection) restartStateGetter {
	return func(ctx context.Context, _ []restartMember) (agents.MongoDBClusterStateInOM, error) {
		return agents.GetMongoDBClusterState(ctx, conn)
	}
}

// restartTarget is one StatefulSet of the resource, with the client of the cluster it lives in.
type restartTarget struct {
	client             kubernetesClient.Client
	key                client.ObjectKey
	expectedGeneration int64
}

// decideNextRestart picks the first member pod, in members order, whose agent waits for node replacement and that is
// not on its update revision yet. The agent stops mongod before it reports the wait and admits one member at a time,
// so the report alone is enough to delete the pod.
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
	var podToDelete, onDesiredRevision *corev1.Pod
	for i := range members {
		pod := &members[i].Pod
		updated := pod.Labels[controllerRevisionHashLabel] == members[i].UpdateRevision
		if updated {
			decision.UpdatedPods++
		} else {
			decision.Rolling = true
		}
		if podIsReady(pod) {
			decision.ReadyPods++
		}
		state, ok := stateForPod(pod)
		if !ok || !state.Execution.IsWaitingForNodeReplacement(cluster.GoalVersion, now) {
			continue
		}
		switch {
		case updated:
			onDesiredRevision = pod
		case podToDelete == nil:
			podToDelete = pod
		}
	}

	if podToDelete != nil {
		if podToDelete.DeletionTimestamp != nil {
			decision.Reason = fmt.Sprintf("pod %s is terminating", podToDelete.Name)
			return decision
		}
		decision.PodToDelete = podToDelete
		decision.Reason = fmt.Sprintf("agent on pod %s is waiting for node replacement", podToDelete.Name)
		return decision
	}
	if onDesiredRevision != nil {
		decision.Reason = fmt.Sprintf("pod %s is already on the desired revision", onDesiredRevision.Name)
		return decision
	}
	decision.Reason = restartNoWaitingReason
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
	rollout, status := coordinateRestarts(ctx, omRestartState(conn), r.resource.Name, []restartTarget{target}, r.log)
	r.rolloutStatus = rollout
	return status
}

// restartGroup is the pods of one StatefulSet, sorted by ordinal, and the revision the StatefulSet rolls out.
type restartGroup struct {
	revision string
	pods     []corev1.Pod
	replicas int32
}

// readRestartGroup reads a StatefulSet and its pods. An empty revision means the StatefulSet has not observed
// expectedGeneration (nil skips that check) and no pods are read.
func readRestartGroup(ctx context.Context, kubeClient kubernetesClient.Client, key client.ObjectKey, expectedGeneration *int64) (restartGroup, error) {
	revision, err := statefulset.GetUpdateRevision(ctx, key.Namespace, key.Name, expectedGeneration, kubeClient)
	if err != nil {
		return restartGroup{}, err
	}
	if revision == "" {
		return restartGroup{}, nil
	}

	sts, err := kubeClient.GetStatefulSet(ctx, key)
	if err != nil {
		return restartGroup{}, err
	}
	pods := &corev1.PodList{}
	if err := kubeClient.List(ctx, pods, client.InNamespace(key.Namespace), client.MatchingLabels(sts.Spec.Selector.MatchLabels)); err != nil {
		return restartGroup{}, err
	}
	// Same StatefulSet, so the names share a prefix; the shorter name has the lower ordinal.
	slices.SortFunc(pods.Items, func(a, b corev1.Pod) int {
		return cmp.Or(cmp.Compare(len(a.Name), len(b.Name)), strings.Compare(a.Name, b.Name))
	})
	return restartGroup{revision: revision, pods: pods.Items, replicas: *sts.Spec.Replicas}, nil
}

// rolledOut reports whether every replica has a pod on the revision of its StatefulSet and that pod is ready.
func (g restartGroup) rolledOut() bool {
	if len(g.pods) != int(g.replicas) {
		return false
	}
	for i := range g.pods {
		if g.pods[i].Labels[controllerRevisionHashLabel] != g.revision || !podIsReady(&g.pods[i]) {
			return false
		}
	}
	return true
}

// outdated reports whether a replica is missing or has a pod that is not on the revision of its StatefulSet. Readiness
// is not checked, so a crashed member does not hold back the removal that takes it out.
func (g restartGroup) outdated() bool {
	if len(g.pods) < int(g.replicas) {
		return true
	}
	for i := range g.pods {
		if g.pods[i].Labels[controllerRevisionHashLabel] != g.revision {
			return true
		}
	}
	return false
}

// coordinateRestarts runs one restart pass over the StatefulSets of a resource, which may live in different clusters.
// rollout is the non-blocking progress status (nil when no StatefulSet is rolling out); status is what the reconcile
// must return now.
func coordinateRestarts(ctx context.Context, getState restartStateGetter, resourceName string, targets []restartTarget, log *zap.SugaredLogger) (rollout workflow.Status, status workflow.Status) {
	var members []restartMember
	var memberClients []kubernetesClient.Client
	var revisions []string
	expectedPods := 0
	for _, target := range targets {
		group, err := readRestartGroup(ctx, target.client, target.key, &target.expectedGeneration)
		if err != nil {
			return nil, workflow.Failed(err)
		}
		if group.revision == "" {
			return nil, workflow.Pending("StatefulSet %s revision is not available yet", target.key.Name).WithRetry(3)
		}

		for _, pod := range group.pods {
			members = append(members, restartMember{Pod: pod, UpdateRevision: group.revision})
			memberClients = append(memberClients, target.client)
		}
		revisions = append(revisions, group.revision)
		expectedPods += int(group.replicas)
	}

	cluster, err := getState(ctx, members)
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
			log.Infof("Not restarting a member of %s: %s", resourceName, decision.Reason)
		}
		return rollout, workflow.OK()
	}

	pod := decision.PodToDelete
	i := slices.IndexFunc(members, func(m restartMember) bool { return m.Pod.Name == pod.Name })
	log.Infof("Restarting pod %s of %s on revision %s: %s", pod.Name, resourceName, members[i].UpdateRevision, decision.Reason)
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
