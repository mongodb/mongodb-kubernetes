package operator

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/mdb"
	"github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/mdbmulti"
	"github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/status"
	"github.com/mongodb/mongodb-kubernetes/pkg/kube"
	"github.com/mongodb/mongodb-kubernetes/pkg/multicluster/failedcluster"
	"github.com/mongodb/mongodb-kubernetes/pkg/util"
	"github.com/mongodb/mongodb-kubernetes/pkg/util/architectures"
)

func scalingOrderSummary(list mdb.ClusterSpecList) []string {
	var summary []string
	for _, item := range list {
		summary = append(summary, fmt.Sprintf("%s:%d", item.ClusterName, item.Members))
	}
	return summary
}

// scalingOrderResource returns a resource with the desired cluster spec list, and annotations that record the last
// achieved cluster spec list and the cluster index mapping.
func scalingOrderResource(t *testing.T, mapping map[string]int, lastAchieved, desired mdb.ClusterSpecList) *mdbmulti.MongoDBMultiCluster {
	mrs := mdbmulti.DefaultMultiReplicaSetBuilder().Build()
	mrs.Spec.ClusterSpecList = desired
	mrs.Spec.Mapping = mapping

	lastAchievedSpec := mrs.Spec.DeepCopy()
	lastAchievedSpec.ClusterSpecList = lastAchieved
	lastAchievedBytes, err := json.Marshal(lastAchievedSpec)
	require.NoError(t, err)
	mappingBytes, err := json.Marshal(mapping)
	require.NoError(t, err)
	mrs.Annotations = map[string]string{
		util.LastAchievedSpec:          string(lastAchievedBytes),
		mdbmulti.LastClusterNumMapping: string(mappingBytes),
	}
	return mrs
}

// TestMultiReplicaSetScalingDoesNotDependOnClusterSpecListOrder scales a single cluster up by one member and
// checks that the effective cluster spec list and isScalingDown do not depend on the order of the cluster spec list.
func TestMultiReplicaSetScalingDoesNotDependOnClusterSpecListOrder(t *testing.T) {
	tests := []struct {
		name         string
		mapping      map[string]int
		lastAchieved mdb.ClusterSpecList
		desired      mdb.ClusterSpecList
		// expected effective members per cluster for this reconciliation
		expected map[string]int
	}{
		{
			name:         "unaligned: desired order differs from last achieved order",
			mapping:      map[string]int{"c3": 0, "c2": 1, "c1": 2},
			lastAchieved: mdb.ClusterSpecList{{ClusterName: "c3", Members: 2}, {ClusterName: "c2", Members: 1}, {ClusterName: "c1", Members: 1}},
			desired:      mdb.ClusterSpecList{{ClusterName: "c3", Members: 2}, {ClusterName: "c1", Members: 2}, {ClusterName: "c2", Members: 1}},
			expected:     map[string]int{"c3": 2, "c2": 1, "c1": 2},
		},
		{
			name:         "control aligned: desired order equals last achieved order",
			mapping:      map[string]int{"c3": 0, "c2": 1, "c1": 2},
			lastAchieved: mdb.ClusterSpecList{{ClusterName: "c3", Members: 2}, {ClusterName: "c2", Members: 1}, {ClusterName: "c1", Members: 1}},
			desired:      mdb.ClusterSpecList{{ClusterName: "c3", Members: 2}, {ClusterName: "c2", Members: 1}, {ClusterName: "c1", Members: 2}},
			expected:     map[string]int{"c3": 2, "c2": 1, "c1": 2},
		},
		{
			name:         "control: mapping equals list position",
			mapping:      map[string]int{"c1": 0, "c2": 1, "c3": 2},
			lastAchieved: mdb.ClusterSpecList{{ClusterName: "c1", Members: 1}, {ClusterName: "c2", Members: 1}, {ClusterName: "c3", Members: 2}},
			desired:      mdb.ClusterSpecList{{ClusterName: "c1", Members: 2}, {ClusterName: "c2", Members: 1}, {ClusterName: "c3", Members: 2}},
			expected:     map[string]int{"c1": 2, "c2": 1, "c3": 2},
		},
		{
			name:         "e2e multi_cluster_replica_set_scale_up: second scaling step with the last two clusters swapped",
			mapping:      map[string]int{"c1": 0, "c2": 1, "c3": 2},
			lastAchieved: mdb.ClusterSpecList{{ClusterName: "c1", Members: 2}, {ClusterName: "c2", Members: 1}, {ClusterName: "c3", Members: 1}},
			desired:      mdb.ClusterSpecList{{ClusterName: "c1", Members: 2}, {ClusterName: "c3", Members: 2}, {ClusterName: "c2", Members: 1}},
			expected:     map[string]int{"c1": 2, "c2": 1, "c3": 2},
		},
		{
			name:         "extra: cluster re-added at the end, last achieved order differs from mapping",
			mapping:      map[string]int{"c1": 0, "c2": 1, "c3": 2},
			lastAchieved: mdb.ClusterSpecList{{ClusterName: "c1", Members: 1}, {ClusterName: "c3", Members: 1}, {ClusterName: "c2", Members: 1}},
			desired:      mdb.ClusterSpecList{{ClusterName: "c1", Members: 1}, {ClusterName: "c3", Members: 2}, {ClusterName: "c2", Members: 1}},
			expected:     map[string]int{"c1": 1, "c3": 2, "c2": 1},
		},
		{
			name:         "extra: middle cluster removed, mapping index beyond list length",
			mapping:      map[string]int{"c1": 0, "c2": 1, "c3": 2},
			lastAchieved: mdb.ClusterSpecList{{ClusterName: "c1", Members: 1}, {ClusterName: "c3", Members: 1}},
			desired:      mdb.ClusterSpecList{{ClusterName: "c1", Members: 1}, {ClusterName: "c3", Members: 2}},
			expected:     map[string]int{"c1": 1, "c3": 2},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mrs := scalingOrderResource(t, tc.mapping, tc.lastAchieved, tc.desired)

			effective, err := mrs.GetClusterSpecItems()
			require.NoError(t, err)
			t.Logf("last achieved: %v", scalingOrderSummary(tc.lastAchieved))
			t.Logf("desired:       %v", scalingOrderSummary(tc.desired))
			t.Logf("effective:     %v", scalingOrderSummary(effective))

			effectiveMembers := map[string]int{}
			for _, item := range effective {
				effectiveMembers[item.ClusterName] = item.Members
			}
			assert.Equal(t, tc.expected, effectiveMembers, "GetClusterSpecItems must increment the cluster that is scaled up")

			scalingDown, err := isScalingDown(mrs)
			require.NoError(t, err)
			assert.False(t, scalingDown, "isScalingDown must be false for a scale up")
		})
	}
}

func TestIsScalingDownMatchesClustersByName(t *testing.T) {
	mapping := map[string]int{"c1": 0, "c2": 1, "c3": 2}
	tests := []struct {
		name                string
		lastAchieved        mdb.ClusterSpecList
		desired             mdb.ClusterSpecList
		clusterSpecOverride mdb.ClusterSpecList
		expected            bool
	}{
		{
			name:         "scale up after a cluster was removed",
			lastAchieved: mdb.ClusterSpecList{{ClusterName: "c1", Members: 1}, {ClusterName: "c2", Members: 0}, {ClusterName: "c3", Members: 1}},
			desired:      mdb.ClusterSpecList{{ClusterName: "c1", Members: 1}, {ClusterName: "c3", Members: 2}},
			expected:     false,
		},
		{
			name:         "removed cluster still has members",
			lastAchieved: mdb.ClusterSpecList{{ClusterName: "c1", Members: 1}, {ClusterName: "c2", Members: 1}, {ClusterName: "c3", Members: 1}},
			desired:      mdb.ClusterSpecList{{ClusterName: "c1", Members: 1}, {ClusterName: "c3", Members: 1}},
			expected:     true,
		},
		{
			name:         "scale down with the last two clusters swapped",
			lastAchieved: mdb.ClusterSpecList{{ClusterName: "c1", Members: 2}, {ClusterName: "c2", Members: 2}, {ClusterName: "c3", Members: 2}},
			desired:      mdb.ClusterSpecList{{ClusterName: "c1", Members: 2}, {ClusterName: "c3", Members: 1}, {ClusterName: "c2", Members: 2}},
			expected:     true,
		},
		{
			name:                "failover moves members out of a cluster",
			lastAchieved:        mdb.ClusterSpecList{{ClusterName: "c1", Members: 3}, {ClusterName: "c2", Members: 2}},
			desired:             mdb.ClusterSpecList{{ClusterName: "c1", Members: 2}, {ClusterName: "c2", Members: 2}},
			clusterSpecOverride: mdb.ClusterSpecList{{ClusterName: "c1", Members: 3}},
			expected:            false,
		},
		{
			name:                "removed cluster still has members during failover",
			lastAchieved:        mdb.ClusterSpecList{{ClusterName: "c1", Members: 3}, {ClusterName: "c2", Members: 2}},
			desired:             mdb.ClusterSpecList{{ClusterName: "c1", Members: 2}},
			clusterSpecOverride: mdb.ClusterSpecList{{ClusterName: "c1", Members: 3}},
			expected:            true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mrs := scalingOrderResource(t, mapping, tc.lastAchieved, tc.desired)
			if tc.clusterSpecOverride != nil {
				overrideBytes, err := json.Marshal(tc.clusterSpecOverride)
				require.NoError(t, err)
				mrs.Annotations[failedcluster.ClusterSpecOverrideAnnotation] = string(overrideBytes)
			}

			scalingDown, err := isScalingDown(mrs)
			require.NoError(t, err)
			assert.Equal(t, tc.expected, scalingDown)
		})
	}
}

// reconcileMultiUntilSettled applies the cluster spec list and reconciles until the resource stops requeueing.
// It stops at the first reconcile that does not leave the resource in the Reconciling/Running phases and returns
// the number of members of every StatefulSet by cluster name.
func reconcileMultiUntilSettled(ctx context.Context, t *testing.T, reconciler reconcile.Reconciler, c client.Client, memberClusters map[string]client.Client, mrs *mdbmulti.MongoDBMultiCluster, desired mdb.ClusterSpecList) map[string]int {
	mrs.Spec.ClusterSpecList = desired
	require.NoError(t, c.Update(ctx, mrs))
	t.Logf("applied clusterSpecList: %v", scalingOrderSummary(desired))

	replicas := map[string]int{}
	for i := 1; i <= 10; i++ {
		result, err := reconciler.Reconcile(ctx, requestFromObject(mrs))
		require.NoError(t, err)
		require.NoError(t, c.Get(ctx, kube.ObjectKey(mrs.Namespace, mrs.Name), mrs))

		replicas = map[string]int{}
		for clusterName, sts := range readStatefulSets(ctx, mrs, memberClusters) {
			replicas[clusterName] = int(*sts.Spec.Replicas)
		}
		t.Logf("  reconcile %d: phase=%s statefulSets=%v message=%q", i, mrs.Status.Phase, replicas, mrs.Status.Message)

		if mrs.Status.Phase == status.PhaseFailed || result == (reconcile.Result{RequeueAfter: util.TWENTY_FOUR_HOURS}) {
			break
		}
	}
	return replicas
}

// TestMultiReplicaSetReconcileScalingDoesNotDependOnClusterSpecListOrder runs the full reconcile loop over sequences
// of cluster spec list changes and checks that the resource reaches Running with the desired members in every cluster.
func TestMultiReplicaSetReconcileScalingDoesNotDependOnClusterSpecListOrder(t *testing.T) {
	c1, c2, c3 := clusters[0], clusters[1], clusters[2]

	tests := []struct {
		name string
		// every step is a cluster spec list that is applied and reconciled until the resource settles
		steps    []mdb.ClusterSpecList
		expected map[string]int
	}{
		{
			name: "control: scale up without reordering",
			steps: []mdb.ClusterSpecList{
				mdb.ClusterSpecList{{ClusterName: c1, Members: 1}, {ClusterName: c2, Members: 1}, {ClusterName: c3, Members: 1}},
				mdb.ClusterSpecList{{ClusterName: c1, Members: 2}, {ClusterName: c2, Members: 1}, {ClusterName: c3, Members: 2}},
			},
			expected: map[string]int{c1: 2, c2: 1, c3: 2},
		},
		{
			name: "scale up with the last two clusters swapped",
			steps: []mdb.ClusterSpecList{
				mdb.ClusterSpecList{{ClusterName: c1, Members: 1}, {ClusterName: c2, Members: 1}, {ClusterName: c3, Members: 1}},
				mdb.ClusterSpecList{{ClusterName: c1, Members: 2}, {ClusterName: c3, Members: 2}, {ClusterName: c2, Members: 1}},
			},
			expected: map[string]int{c1: 2, c2: 1, c3: 2},
		},
		{
			name: "reorder only, then scale up",
			steps: []mdb.ClusterSpecList{
				mdb.ClusterSpecList{{ClusterName: c1, Members: 1}, {ClusterName: c2, Members: 1}, {ClusterName: c3, Members: 1}},
				mdb.ClusterSpecList{{ClusterName: c1, Members: 1}, {ClusterName: c3, Members: 1}, {ClusterName: c2, Members: 1}},
				mdb.ClusterSpecList{{ClusterName: c1, Members: 1}, {ClusterName: c3, Members: 2}, {ClusterName: c2, Members: 1}},
			},
			expected: map[string]int{c1: 1, c2: 1, c3: 2},
		},
		{
			name: "scale down with the last two clusters swapped",
			steps: []mdb.ClusterSpecList{
				mdb.ClusterSpecList{{ClusterName: c1, Members: 2}, {ClusterName: c2, Members: 2}, {ClusterName: c3, Members: 2}},
				mdb.ClusterSpecList{{ClusterName: c1, Members: 2}, {ClusterName: c3, Members: 1}, {ClusterName: c2, Members: 2}},
			},
			expected: map[string]int{c1: 2, c2: 2, c3: 1},
		},
		{
			name: "remove the middle cluster, then scale up the last cluster",
			steps: []mdb.ClusterSpecList{
				mdb.ClusterSpecList{{ClusterName: c1, Members: 1}, {ClusterName: c2, Members: 1}, {ClusterName: c3, Members: 1}},
				mdb.ClusterSpecList{{ClusterName: c1, Members: 1}, {ClusterName: c3, Members: 1}},
				mdb.ClusterSpecList{{ClusterName: c1, Members: 1}, {ClusterName: c3, Members: 2}},
			},
			expected: map[string]int{c1: 1, c3: 2},
		},
		{
			name: "remove the middle cluster, add it back at the end, then scale up",
			steps: []mdb.ClusterSpecList{
				mdb.ClusterSpecList{{ClusterName: c1, Members: 1}, {ClusterName: c2, Members: 1}, {ClusterName: c3, Members: 1}},
				mdb.ClusterSpecList{{ClusterName: c1, Members: 1}, {ClusterName: c3, Members: 1}},
				mdb.ClusterSpecList{{ClusterName: c1, Members: 1}, {ClusterName: c3, Members: 1}, {ClusterName: c2, Members: 1}},
				mdb.ClusterSpecList{{ClusterName: c1, Members: 1}, {ClusterName: c3, Members: 2}, {ClusterName: c2, Members: 2}},
			},
			expected: map[string]int{c1: 1, c2: 2, c3: 2},
		},
		{
			name: "add a cluster, remove the middle cluster, add it back at the end, then scale up the added cluster",
			steps: []mdb.ClusterSpecList{
				mdb.ClusterSpecList{{ClusterName: c3, Members: 2}, {ClusterName: c2, Members: 1}},
				mdb.ClusterSpecList{{ClusterName: c3, Members: 2}, {ClusterName: c2, Members: 1}, {ClusterName: c1, Members: 1}},
				mdb.ClusterSpecList{{ClusterName: c3, Members: 2}, {ClusterName: c1, Members: 1}},
				mdb.ClusterSpecList{{ClusterName: c3, Members: 2}, {ClusterName: c1, Members: 1}, {ClusterName: c2, Members: 1}},
				mdb.ClusterSpecList{{ClusterName: c3, Members: 2}, {ClusterName: c1, Members: 2}, {ClusterName: c2, Members: 1}},
			},
			expected: map[string]int{c1: 2, c2: 1, c3: 2},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			mrs := mdbmulti.DefaultMultiReplicaSetBuilder().Build()
			mrs.Spec.ClusterSpecList = tc.steps[0]
			reconciler, c, memberClusters, _ := defaultMultiReplicaSetReconciler(ctx, nil, "", "", mrs, architectures.NonStatic)

			var replicas map[string]int
			for _, step := range tc.steps {
				replicas = reconcileMultiUntilSettled(ctx, t, reconciler, c, memberClusters, mrs, step)
				if mrs.Status.Phase != status.PhaseRunning {
					break
				}
			}

			assert.Equal(t, status.PhaseRunning, mrs.Status.Phase, mrs.Status.Message)
			assert.Equal(t, tc.expected, replicas, "members of every StatefulSet by cluster name")
		})
	}
}
