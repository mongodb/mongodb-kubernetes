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
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1"
	mdbv1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/mdb"
	searchv1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/search"
	"github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/status"
	userv1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/user"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/mock"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/secrets"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/watch"
	"github.com/mongodb/mongodb-kubernetes/controllers/searchcontroller"
	mdbcv1 "github.com/mongodb/mongodb-kubernetes/mongodb-community-operator/api/v1" //nolint:depguard
	khandler "github.com/mongodb/mongodb-kubernetes/pkg/handler"
	kubernetesClient "github.com/mongodb/mongodb-kubernetes/pkg/kube/client"
	"github.com/mongodb/mongodb-kubernetes/pkg/util"
	"github.com/mongodb/mongodb-kubernetes/pkg/util/merge"
	"github.com/mongodb/mongodb-kubernetes/pkg/util/versionutil"
)

const (
	testNamespace     = "test-ns"
	testSearchName    = "my-search"
	testMDBName       = "my-mongodb"
	testProjectCMName = "my-project-cm"
	testGroupID       = "test-group-id-123"
	testDefaultImage  = "quay.io/mongodb/metrics-forwarder:latest"
	testOMBaseURL     = "http://ops-manager.example.com:8080"
)

// newTestMongoDB creates a MongoDB resource with opsManager connection spec and a status with a project ID.
func newTestMongoDB(name, namespace, projectCMName, groupID string) *mdbv1.MongoDB {
	mdb := &mdbv1.MongoDB{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: mdbv1.MongoDbSpec{
			DbCommonSpec: mdbv1.DbCommonSpec{
				ResourceType: mdbv1.ReplicaSet,
				Version:      "8.2.0",
				ConnectionSpec: mdbv1.ConnectionSpec{
					SharedConnectionSpec: mdbv1.SharedConnectionSpec{
						OpsManagerConfig: &mdbv1.PrivateCloudConfig{
							ConfigMapRef: mdbv1.ConfigMapRef{Name: projectCMName},
						},
					},
					Credentials: "my-credentials",
				},
			},
			Members: 3,
		},
		Status: mdbv1.MongoDbStatus{
			ProjectId: groupID,
		},
	}
	return mdb
}

// newTestMongoDBSearch creates a MongoDBSearch resource pointing to a MongoDB enterprise source.
func newTestMongoDBSearch(name, namespace, mdbName string) *searchv1.MongoDBSearch {
	return &searchv1.MongoDBSearch{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: searchv1.MongoDBSearchSpec{
			Source: &searchv1.MongoDBSource{
				MongoDBResourceRef: &userv1.MongoDBResourceRef{Name: mdbName},
			},
			Clusters: []searchv1.ClusterSpec{{Name: ""}},
		},
		Status: searchv1.MongoDBSearchStatus{
			Version: "1.0.0",
		},
	}
}

// newTestProjectConfigMap creates a project configmap as expected by project.ReadProjectConfig.
func newTestProjectConfigMap(name, namespace, baseURL string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Data: map[string]string{
			util.OmBaseUrl:     baseURL,
			util.OmProjectName: "test-project",
			util.OmOrgId:       "test-org-id",
		},
	}
}

// newMetricsForwarderReconciler creates the reconciler with a fake client populated with the given objects.
func newMetricsForwarderReconciler(defaultImage string, objects ...client.Object) (*MongoDBSearchMetricsForwarderReconciler, client.Client) {
	builder := mock.NewEmptyFakeClientBuilder()
	if len(objects) > 0 {
		builder.WithObjects(objects...)
	}
	fakeClient := builder.Build()
	kc := kubernetesClient.NewClient(fakeClient)

	r := &MongoDBSearchMetricsForwarderReconciler{
		kubeClient:         kc,
		secretClient:       secrets.SecretClient{KubeClient: kc},
		watch:              watch.NewResourceWatcher(),
		defaultImage:       defaultImage,
		omRequester:        newStubOMAgentRequester(testGroupID),
		otelConfigTemplate: searchcontroller.NewMetricsForwarderOTelConfigTemplate(),
		prepareSearch:      newPrepareSearch(""),
	}
	return r, fakeClient
}

// stubOMAgentRequester is a test double for omAgentRequester that answers Ops Manager agent-auth
// requests from canned responses instead of hitting the network.
type stubOMAgentRequester struct {
	fn             func(projectConfig mdbv1.ProjectConfig, method, path, authHeader string, body any) ([]byte, error)
	getOMVersionFn func(projectConfig mdbv1.ProjectConfig) (versionutil.OpsManagerVersion, error)
}

func (s stubOMAgentRequester) RequestWithAgentAuth(_ context.Context, projectConfig mdbv1.ProjectConfig, method, path, authHeader string, body any) ([]byte, error) {
	return s.fn(projectConfig, method, path, authHeader, body)
}

func (s stubOMAgentRequester) GetOMVersion(_ context.Context, projectConfig mdbv1.ProjectConfig) (versionutil.OpsManagerVersion, error) {
	if s.getOMVersionFn != nil {
		return s.getOMVersionFn(projectConfig)
	}
	// Default: return the minimum supported version so existing tests are unaffected.
	return versionutil.OpsManagerVersion{VersionString: versionutil.MinOTLPMetricsOpsManagerVersion}, nil
}

// newStubOMAgentRequester returns a requester that resolves the group API to the given groupID and
// treats every host deletion as a no-op success. The OM version defaults to the minimum supported
// version (8.0.25) so existing tests are unaffected.
func newStubOMAgentRequester(groupID string) stubOMAgentRequester {
	return stubOMAgentRequester{
		fn: func(_ mdbv1.ProjectConfig, method, path, _ string, _ any) ([]byte, error) {
			switch {
			case method == "GET" && path == "/agents/api/group/v1":
				return fmt.Appendf(nil, `{"groupId":%q}`, groupID), nil
			case method == "POST" && strings.HasSuffix(path, "/v1/delete"):
				return []byte(`{"results":[]}`), nil
			default:
				return nil, fmt.Errorf("unexpected OM agent request: %s %s", method, path)
			}
		},
	}
}

// newStubOMAgentRequesterWithVersion returns a stub that reports the given OM version and
// handles the standard group/delete endpoints for groupID.
func newStubOMAgentRequesterWithVersion(groupID string, omVersion versionutil.OpsManagerVersion) stubOMAgentRequester {
	stub := newStubOMAgentRequester(groupID)
	stub.getOMVersionFn = func(_ mdbv1.ProjectConfig) (versionutil.OpsManagerVersion, error) {
		return omVersion, nil
	}
	return stub
}

// newTestAgentKeySecret creates a Secret holding an Ops Manager agent API key.
func newTestAgentKeySecret(name, namespace string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Data:       map[string][]byte{util.OmAgentApiKey: []byte("test-agent-api-key")},
	}
}

// newTestTopologyStateConfigMap builds the metrics-forwarder topology state ConfigMap for a single
// cluster (clusterName==""), so pre-deletion cleanup can compute which mongot hosts to remove.
func newTestTopologyStateConfigMap(t *testing.T, search *searchv1.MongoDBSearch, clusterState clusterTopologyState) *corev1.ConfigMap {
	t.Helper()
	state := searchTopologyState{Clusters: map[string]clusterTopologyState{"": clusterState}}
	stateJSON, err := json.Marshal(state)
	require.NoError(t, err)
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      fmt.Sprintf("%s-metrics-forwarder-state", search.Name),
			Namespace: search.Namespace,
		},
		Data: map[string]string{stateKey: string(stateJSON)},
	}
}

// recordingDeleteHostsRequester returns an Ops Manager agent requester that appends every deregistered
// host id to dst and reports deletion as success.
func recordingDeleteHostsRequester(dst *[]string) stubOMAgentRequester {
	return stubOMAgentRequester{
		fn: func(_ mdbv1.ProjectConfig, method, path, _ string, body any) ([]byte, error) {
			if method == "POST" && strings.HasSuffix(path, "/v1/delete") {
				*dst = append(*dst, body.(deleteHostsRequest).HostIds...)
				return []byte(`{"results":[]}`), nil
			}
			return nil, fmt.Errorf("unexpected OM agent request: %s %s", method, path)
		},
	}
}

// getFullTopologyState reads and decodes the metrics-forwarder topology state ConfigMap.
func getFullTopologyState(t *testing.T, c client.Client, search *searchv1.MongoDBSearch) searchTopologyState {
	t.Helper()
	cm := &corev1.ConfigMap{}
	require.NoError(t, c.Get(context.Background(), types.NamespacedName{
		Namespace: search.Namespace,
		Name:      fmt.Sprintf("%s-metrics-forwarder-state", search.Name),
	}, cm))
	var state searchTopologyState
	require.NoError(t, json.Unmarshal([]byte(cm.Data[stateKey]), &state))
	return state
}

func TestReconcileCore_LegacyTopologyStateEntryCleanedAfterMoveToNamedClusters(t *testing.T) {
	newFixture := func(t *testing.T, clusters []searchv1.ClusterSpec, legacyState clusterTopologyState) (*MongoDBSearchMetricsForwarderReconciler, client.Client, *searchv1.MongoDBSearch, *appsv1.Deployment) {
		t.Helper()
		mdb := newTestMongoDB(testMDBName, testNamespace, testProjectCMName, testGroupID)
		search := newTestMongoDBSearch(testSearchName, testNamespace, testMDBName)
		search.UID = "search-uid"
		search.Spec.Clusters = clusters
		projectCM := newTestProjectConfigMap(testProjectCMName, testNamespace, testOMBaseURL)
		agentKeySecret := newTestAgentKeySecret(testGroupID+"-group-secret", testNamespace)
		stateCM := newTestTopologyStateConfigMap(t, search, legacyState)
		legacyDeployment := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
			Name:      search.MetricsForwarderDeploymentNameForCluster(0),
			Namespace: search.Namespace,
			Labels:    metricsForwarderLabelsForCluster(search, 0),
		}}
		r, fakeClient := newMetricsForwarderReconciler(testDefaultImage, mdb, search, projectCM, agentKeySecret, stateCM, legacyDeployment)
		// Hub mode with every named cluster registered; the member clients alias
		// the central fake so all assertions read one client.
		r.memberClients = map[string]kubernetesClient.Client{"cluster-a": r.kubeClient, "cluster-b": r.kubeClient}
		return r, fakeClient, search, legacyDeployment
	}

	cases := []struct {
		name         string
		clusters     []searchv1.ClusterSpec
		initialState clusterTopologyState
		// fullState, when set, replaces the whole persisted state before reconciling.
		fullState *searchTopologyState
		verify    func(t *testing.T, fakeClient client.Client, search *searchv1.MongoDBSearch, legacyDeployment *appsv1.Deployment, deletedHostIDs []string)
	}{
		{
			name: "legacy index left unused: entry deleted",
			clusters: []searchv1.ClusterSpec{
				{Name: "cluster-a", Index: new(int32(1))},
				{Name: "cluster-b", Index: new(int32(2))},
			},
			initialState: clusterTopologyState{ClusterIndex: new(0)},
			verify: func(t *testing.T, fakeClient client.Client, search *searchv1.MongoDBSearch, legacyDeployment *appsv1.Deployment, deletedHostIDs []string) {
				assert.True(t, apierrors.IsNotFound(fakeClient.Get(t.Context(), client.ObjectKeyFromObject(legacyDeployment), &appsv1.Deployment{})),
					"legacy central Deployment must be deleted after the move to named clusters")
				topologyState := getFullTopologyState(t, fakeClient, search)
				assert.NotContains(t, topologyState.Clusters, "")
				// Each named cluster persists its own pinned index, written once.
				for clusterName, wantIndex := range map[string]int{"cluster-a": 1, "cluster-b": 2} {
					require.Contains(t, topologyState.Clusters, clusterName)
					require.NotNil(t, topologyState.Clusters[clusterName].ClusterIndex)
					assert.Equal(t, wantIndex, *topologyState.Clusters[clusterName].ClusterIndex)
					require.NoError(t, fakeClient.Get(t.Context(), types.NamespacedName{
						Name: search.MetricsForwarderDeploymentNameForCluster(wantIndex), Namespace: search.Namespace,
					}, &appsv1.Deployment{}))
				}
			},
		},
		{
			name: "legacy index 0 renamed to a named cluster: state re-keys, no cleanup",
			clusters: []searchv1.ClusterSpec{
				{Name: "cluster-a", Index: new(int32(0))},
				{Name: "cluster-b", Index: new(int32(2))},
			},
			initialState: clusterTopologyState{ClusterIndex: new(0), Replicas: 2},
			verify: func(t *testing.T, fakeClient client.Client, search *searchv1.MongoDBSearch, legacyDeployment *appsv1.Deployment, deletedHostIDs []string) {
				assert.Empty(t, deletedHostIDs, "index 0 is live under cluster-a: its hosts must not be deregistered")
				topologyState := getFullTopologyState(t, fakeClient, search)
				assert.NotContains(t, topologyState.Clusters, "")
				require.Contains(t, topologyState.Clusters, "cluster-a")
				// The shared-index Deployment survives the rename in place.
				require.NoError(t, fakeClient.Get(t.Context(), client.ObjectKeyFromObject(legacyDeployment), &appsv1.Deployment{}))
				// The re-keyed entry keeps its bookkeeping: the extra ordinal is reaped as
				// an ordinary scale-down — its host deletion is deferred, never a
				// live-host deregistration.
				removedPod := fmt.Sprintf("%s-1", search.StatefulSetNamespacedNameForCluster(0).Name)
				assert.Contains(t, topologyState.Clusters["cluster-a"].HostDeletionReadyAfter, removedPod)
			},
		},
		{
			name: "same name at a new index: old index cleaned, new index added",
			clusters: []searchv1.ClusterSpec{
				{Name: "cluster-a", Index: new(int32(7))},
				{Name: "cluster-b", Index: new(int32(1))},
			},
			fullState: &searchTopologyState{Clusters: map[string]clusterTopologyState{
				"cluster-a": {ClusterIndex: new(0), Replicas: 2},
				"cluster-b": {ClusterIndex: new(1), Replicas: 1},
			}},
			verify: func(t *testing.T, fakeClient client.Client, search *searchv1.MongoDBSearch, oldDeployment *appsv1.Deployment, deletedHostIDs []string) {
				assert.True(t, apierrors.IsNotFound(fakeClient.Get(t.Context(), client.ObjectKeyFromObject(oldDeployment), &appsv1.Deployment{})),
					"old-index Deployment must be deleted after the index change")
				require.NoError(t, fakeClient.Get(t.Context(), types.NamespacedName{
					Name: search.MetricsForwarderDeploymentNameForCluster(7), Namespace: search.Namespace,
				}, &appsv1.Deployment{}), "new-index Deployment must be created")
				oldStsName := search.StatefulSetNamespacedNameForCluster(0).Name
				assert.ElementsMatch(t, []string{
					mongotHostID(testGroupID, testNamespace, oldStsName+"-0"),
					mongotHostID(testGroupID, testNamespace, oldStsName+"-1"),
				}, deletedHostIDs, "the removed index's hosts must be deregistered")
				topologyState := getFullTopologyState(t, fakeClient, search)
				require.Contains(t, topologyState.Clusters, "cluster-a")
				require.NotNil(t, topologyState.Clusters["cluster-a"].ClusterIndex)
				assert.Equal(t, 7, *topologyState.Clusters["cluster-a"].ClusterIndex)
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r, fakeClient, search, legacyDeployment := newFixture(t, tc.clusters, tc.initialState)
			if tc.fullState != nil {
				stateJSON, err := json.Marshal(tc.fullState)
				require.NoError(t, err)
				stateCM := &corev1.ConfigMap{}
				require.NoError(t, fakeClient.Get(t.Context(), types.NamespacedName{Name: testSearchName + "-metrics-forwarder-state", Namespace: testNamespace}, stateCM))
				stateCM.Data[stateKey] = string(stateJSON)
				require.NoError(t, fakeClient.Update(t.Context(), stateCM))
			}
			var deletedHostIDs []string
			r.omRequester = recordingDeleteHostsRequester(&deletedHostIDs)
			currentSearch := getMongoDBSearch(t, fakeClient, search.Namespace, search.Name)

			// Two passes: the first deletes the stale Deployment, the second settles
			// the persisted state (and any deferred OM host deregistration).
			r.reconcileCore(t.Context(), currentSearch, zap.S())
			st := r.reconcileCore(t.Context(), currentSearch, zap.S())

			require.True(t, st.IsOK(), searchcontroller.MessageFromStatus(st))
			tc.verify(t, fakeClient, search, legacyDeployment, deletedHostIDs)
		})
	}
}

func TestReconcileCoreRegistersMetricsCredentialAndCAWatches(t *testing.T) {
	mdb := newTestMongoDB(testMDBName, testNamespace, testProjectCMName, testGroupID)
	search := newTestMongoDBSearch(testSearchName, testNamespace, testMDBName)
	projectCM := newTestProjectConfigMap(testProjectCMName, testNamespace, testOMBaseURL)
	projectCM.Data[util.SSLMMSCAConfigMap] = "ops-manager-ca"
	caConfigMap := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "ops-manager-ca", Namespace: testNamespace},
		Data:       map[string]string{"mms-ca.crt": "certificate"},
	}
	agentKeySecret := newTestAgentKeySecret(testGroupID+"-group-secret", testNamespace)
	r, fakeClient := newMetricsForwarderReconciler(testDefaultImage, mdb, search, projectCM, caConfigMap, agentKeySecret)
	currentSearch := getMongoDBSearch(t, fakeClient, search.Namespace, search.Name)

	st := r.reconcileCore(t.Context(), currentSearch, zap.S())

	require.True(t, st.IsOK(), searchcontroller.MessageFromStatus(st))
	watched := r.watch.GetWatchedResources()
	for _, resource := range []watch.Object{
		{ResourceType: watch.ConfigMap, Resource: client.ObjectKeyFromObject(projectCM)},
		{ResourceType: watch.ConfigMap, Resource: client.ObjectKeyFromObject(caConfigMap)},
		{ResourceType: watch.Secret, Resource: client.ObjectKeyFromObject(agentKeySecret)},
	} {
		assert.Contains(t, watched[resource], search.NamespacedName(), "missing dependency watch for %s", resource)
	}
}

func TestMongoDBSearchMetricsDependencyWatchesRouteRotations(t *testing.T) {
	searchKey := types.NamespacedName{Name: testSearchName, Namespace: testNamespace}
	r, _ := newMetricsForwarderReconciler(testDefaultImage)
	oldSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "agent-key", Namespace: searchKey.Namespace},
		Data:       map[string][]byte{"value": []byte("old")},
	}
	newSecret := oldSecret.DeepCopy()
	newSecret.Data = map[string][]byte{"value": []byte("new")}
	r.watch.AddWatchedResourceIfNotAdded(oldSecret.GetName(), oldSecret.GetNamespace(), watch.Secret, searchKey)

	var configMapWatch, secretWatch *mongoDBSearchResourceWatch
	watches := centralMongoDBSearchMetricsForwarderResourceWatches(r)
	for i := range watches {
		switch watches[i].obj.(type) {
		case *corev1.ConfigMap:
			configMapWatch = &watches[i]
		case *corev1.Secret:
			secretWatch = &watches[i]
		}
	}
	require.NotNil(t, configMapWatch, "central table must register a ConfigMap dependency watch")
	require.NotNil(t, secretWatch, "central table must register a Secret dependency watch")
	assert.Empty(t, secretWatch.predicates)

	q := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[reconcile.Request]())
	defer q.ShutDown()
	secretWatch.handler.Update(t.Context(), event.TypedUpdateEvent[client.Object]{ObjectOld: oldSecret, ObjectNew: newSecret}, q)
	require.Equal(t, 1, q.Len())
	request, shutdown := q.Get()
	require.False(t, shutdown)
	assert.Equal(t, searchKey, request.NamespacedName)
	q.Done(request)

	for _, w := range memberMongoDBSearchMetricsForwarderResourceWatches(r) {
		_, isSecret := w.obj.(*corev1.Secret)
		assert.False(t, isSecret, "member-cluster Secret watch must not be registered")
	}
}

// The removed set is keyed by cluster INDEX: entries whose index no spec entry
// occupies are cleaned, live indexes are left alone, and a named legacy entry
// with no resolvable index is skipped rather than guessed.
func TestWorkForRemovedClusters_IndexKeyed(t *testing.T) {
	search := newTestMongoDBSearch(testSearchName, testNamespace, testMDBName)
	search.Spec.Clusters = []searchv1.ClusterSpec{{Name: "cluster-c", Index: new(int32(5))}}
	r, _ := newMetricsForwarderReconciler(testDefaultImage, search)

	topologyState := &searchTopologyState{Clusters: map[string]clusterTopologyState{
		"":          {ClusterIndex: new(0), Replicas: 1}, // index 0 unoccupied: cleaned
		"cluster-a": {Replicas: 1},                       // no persisted index, not in spec: invalid state, skipped
		"cluster-b": {ClusterIndex: new(2), Replicas: 1}, // index 2 unoccupied: cleaned
		"cluster-c": {Replicas: 1},                       // legacy entry resolves to the spec's index 5: live
	}}
	normalizeTopologyState(search, topologyState, zap.S())

	work := r.workForRemovedClusters(search, topologyState, zap.S())

	require.Len(t, work, 2)
	assert.Equal(t, "", work[0].ClusterName)
	assert.Equal(t, 0, work[0].ClusterIndex)
	assert.Equal(t, "cluster-b", work[1].ClusterName)
	assert.Equal(t, 2, work[1].ClusterIndex)
	require.NotNil(t, topologyState.Clusters["cluster-c"].ClusterIndex)
	assert.Equal(t, 5, *topologyState.Clusters["cluster-c"].ClusterIndex)
}

func reconcileMetricsForwarder(t *testing.T, r *MongoDBSearchMetricsForwarderReconciler, namespace, name string) reconcile.Result {
	t.Helper()
	result, err := r.Reconcile(context.Background(), reconcile.Request{
		NamespacedName: types.NamespacedName{Namespace: namespace, Name: name},
	})
	require.NoError(t, err)
	return result
}

func getMongoDBSearch(t *testing.T, c client.Client, namespace, name string) *searchv1.MongoDBSearch {
	t.Helper()
	search := &searchv1.MongoDBSearch{}
	err := c.Get(context.Background(), types.NamespacedName{Namespace: namespace, Name: name}, search)
	require.NoError(t, err)
	return search
}

// TestMetricsForwarderResources_WorkListAndOwnerLocality merges the work-list
// and resource-locality matrices: each topology row builds its work item via
// buildClusterWorkList and asserts the forwarder resources land on the right
// cluster at the pinned index, with owner refs only where the CR is local.
func TestMetricsForwarderResources_WorkListAndOwnerLocality(t *testing.T) {
	sourceSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "agent-key", Namespace: testNamespace},
		Data:       map[string][]byte{"key": []byte("value")},
	}
	sourceCA := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "om-ca", Namespace: testNamespace},
		Data:       map[string]string{"ca-pem": "certificate"},
	}
	tests := []struct {
		name                string
		clusters            []searchv1.ClusterSpec
		operatorClusterName string
		crossCluster        bool
		wantIdx             int
	}{
		{name: "local legacy single cluster"},
		{name: "hub member cluster", clusters: []searchv1.ClusterSpec{{Name: "member-a", Index: new(int32(0))}}, crossCluster: true},
		{name: "operator-per-cluster entry keeps pinned index and stays local", clusters: []searchv1.ClusterSpec{{Name: "cluster-b", Index: new(int32(7))}}, operatorClusterName: "cluster-b", wantIdx: 7},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			search := newTestMongoDBSearch(testSearchName, testNamespace, testMDBName)
			search.Spec.Clusters = tc.clusters
			central := mock.NewEmptyFakeClientBuilder().WithObjects(sourceSecret.DeepCopy(), sourceCA.DeepCopy()).Build()
			target := central
			var members map[string]client.Client
			if tc.crossCluster {
				memberTarget := mock.NewEmptyFakeClientBuilder().Build()
				target = memberTarget
				members = map[string]client.Client{tc.clusters[0].Name: memberTarget}
			}
			r := newMongoDBSearchMetricsForwarderReconciler(central, testDefaultImage, corev1.PullAlways, members, tc.operatorClusterName)

			wl := r.buildClusterWorkList(search)
			require.Len(t, wl, 1)
			work := wl[0]
			assert.Equal(t, tc.wantIdx, work.ClusterIndex)

			require.NoError(t, r.ensureMetricsForwarderConfigMap(t.Context(), search, []byte("receivers: {}"), work, zap.S()))
			require.NoError(t, r.ensureMetricsForwarderDeployment(t.Context(), search, []byte("receivers: {}"), testGroupID, "agent-key-secret", "", work, zap.S()))
			require.NoError(t, r.replicateForwarderDependencies(t.Context(), search, sourceSecret.Name, sourceCA.Name, work, zap.S()))

			for name, obj := range map[types.NamespacedName]client.Object{
				{Name: search.MetricsForwarderConfigMapNameForCluster(tc.wantIdx), Namespace: search.Namespace}:       &corev1.ConfigMap{},
				{Name: search.MetricsForwarderDeploymentNameForCluster(tc.wantIdx), Namespace: search.Namespace}:      &appsv1.Deployment{},
				{Name: search.MetricsForwarderAgentKeySecretNameForCluster(tc.wantIdx), Namespace: search.Namespace}:  &corev1.Secret{},
				{Name: search.MetricsForwarderCACertConfigMapNameForCluster(tc.wantIdx), Namespace: search.Namespace}: &corev1.ConfigMap{},
			} {
				require.NoError(t, target.Get(t.Context(), name, obj))
				if tc.crossCluster {
					assert.Empty(t, obj.GetOwnerReferences(), "%s: no owner ref across cluster boundaries", name.Name)
				} else {
					require.Len(t, obj.GetOwnerReferences(), 1, "%s: local resources carry the CR owner ref", name.Name)
					assert.Equal(t, search.UID, obj.GetOwnerReferences()[0].UID, name.Name)
				}
			}
		})
	}
}

func TestEnsureMetricsForwarderDeployment_ReportsReplicaFailure(t *testing.T) {
	search := newTestMongoDBSearch(testSearchName, testNamespace, testMDBName)
	const failureMsg = `pods "forwarder-" is forbidden: error looking up service account ns/mongodb-kubernetes-metrics-forwarder: serviceaccount "mongodb-kubernetes-metrics-forwarder" not found`
	existing := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: search.MetricsForwarderDeploymentNameForCluster(0), Namespace: testNamespace},
		Status: appsv1.DeploymentStatus{Conditions: []appsv1.DeploymentCondition{
			{Type: appsv1.DeploymentReplicaFailure, Status: corev1.ConditionTrue, Reason: "FailedCreate", Message: failureMsg},
		}},
	}
	c := mock.NewEmptyFakeClientBuilder().WithObjects(existing).Build()
	r := newMongoDBSearchMetricsForwarderReconciler(c, testDefaultImage, corev1.PullAlways, nil, "")
	work := r.buildClusterWorkList(search)[0]

	err := r.ensureMetricsForwarderDeployment(t.Context(), search, []byte("receivers: {}"), testGroupID, "agent-key-secret", "", work, zap.S())

	require.Error(t, err)
	assert.Contains(t, err.Error(), failureMsg)
}

func TestDeploymentReplicaFailure(t *testing.T) {
	cond := func(ct appsv1.DeploymentConditionType, s corev1.ConditionStatus, msg string) appsv1.DeploymentCondition {
		return appsv1.DeploymentCondition{Type: ct, Status: s, Message: msg}
	}
	dep := func(conds ...appsv1.DeploymentCondition) *appsv1.Deployment {
		return &appsv1.Deployment{Status: appsv1.DeploymentStatus{Conditions: conds}}
	}
	assert.Empty(t, deploymentReplicaFailure(dep()))
	assert.Empty(t, deploymentReplicaFailure(dep(cond(appsv1.DeploymentAvailable, corev1.ConditionFalse, "unavailable"))))
	assert.Empty(t, deploymentReplicaFailure(dep(cond(appsv1.DeploymentReplicaFailure, corev1.ConditionFalse, "stale"))))
	assert.Equal(t, "boom", deploymentReplicaFailure(dep(
		cond(appsv1.DeploymentAvailable, corev1.ConditionFalse, "unavailable"),
		cond(appsv1.DeploymentReplicaFailure, corev1.ConditionTrue, "boom"),
	)))
}

// envMap indexes a container's environment variables by name for easy assertion.
func envMap(env []corev1.EnvVar) map[string]corev1.EnvVar {
	m := make(map[string]corev1.EnvVar, len(env))
	for _, e := range env {
		m[e.Name] = e
	}
	return m
}

func TestBuildMetricsForwarderPodSpec_CustomResources(t *testing.T) {
	search := &searchv1.MongoDBSearch{
		ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "ns"},
		Spec: searchv1.MongoDBSearchSpec{
			Observability: searchv1.ObservabilityConfig{
				MetricsForwarder: searchv1.MetricsForwarderConfig{
					ResourceRequirements: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("200m"),
							corev1.ResourceMemory: resource.MustParse("256Mi"),
						},
						Limits: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("500m"),
							corev1.ResourceMemory: resource.MustParse("512Mi"),
						},
					},
				},
			},
		},
	}
	resources := metricsForwarderResourceRequirements(search)
	podSpec := buildMetricsForwarderPodSpec(search, "agent-key-secret", "", 0, testDefaultImage, corev1.PullAlways, resources, false)

	assert.Equal(t, resource.MustParse("200m"), podSpec.Containers[0].Resources.Requests[corev1.ResourceCPU])
	assert.Equal(t, resource.MustParse("256Mi"), podSpec.Containers[0].Resources.Requests[corev1.ResourceMemory])
	assert.Equal(t, resource.MustParse("500m"), podSpec.Containers[0].Resources.Limits[corev1.ResourceCPU])
	assert.Equal(t, resource.MustParse("512Mi"), podSpec.Containers[0].Resources.Limits[corev1.ResourceMemory])
}

func TestBuildMetricsForwarderPodSpec_Volumes(t *testing.T) {
	search := &searchv1.MongoDBSearch{
		ObjectMeta: metav1.ObjectMeta{Name: "test-search", Namespace: "ns"},
	}
	resources := metricsForwarderResourceRequirements(search)

	t.Run("without CA cert", func(t *testing.T) {
		podSpec := buildMetricsForwarderPodSpec(search, "agent-key-secret", "", 0, testDefaultImage, corev1.PullAlways, resources, false)

		assert.Len(t, podSpec.Volumes, 2)
		assert.Equal(t, "metrics-forwarder-config", podSpec.Volumes[0].Name)
		assert.Equal(t, search.MetricsForwarderConfigMapNameForCluster(0), podSpec.Volumes[0].ConfigMap.Name)
		assert.Equal(t, "agent-api-key", podSpec.Volumes[1].Name)
		assert.Equal(t, "agent-key-secret", podSpec.Volumes[1].Secret.SecretName)

		assert.Len(t, podSpec.Containers[0].VolumeMounts, 2)
		assert.Equal(t, "metrics-forwarder-config", podSpec.Containers[0].VolumeMounts[0].Name)
		assert.Equal(t, metricsForwarderConfigPath, podSpec.Containers[0].VolumeMounts[0].MountPath)
		assert.Equal(t, "agent-api-key", podSpec.Containers[0].VolumeMounts[1].Name)
	})

	t.Run("with CA cert", func(t *testing.T) {
		podSpec := buildMetricsForwarderPodSpec(search, "agent-key-secret", "my-ca-cm", 0, testDefaultImage, corev1.PullAlways, resources, false)

		assert.Len(t, podSpec.Volumes, 3)
		assert.Equal(t, metricsForwarderCACertVolumeName, podSpec.Volumes[2].Name)
		assert.Equal(t, "my-ca-cm", podSpec.Volumes[2].ConfigMap.Name)

		assert.Len(t, podSpec.Containers[0].VolumeMounts, 3)
		assert.Equal(t, metricsForwarderCACertVolumeName, podSpec.Containers[0].VolumeMounts[2].Name)
		assert.Equal(t, metricsForwarderCACertMountPath, podSpec.Containers[0].VolumeMounts[2].MountPath)
	})
}

func TestBuildMetricsForwarderPodSpec_EnvVars(t *testing.T) {
	search := &searchv1.MongoDBSearch{
		ObjectMeta: metav1.ObjectMeta{Name: "test-search", Namespace: "ns"},
		Status: searchv1.MongoDBSearchStatus{
			Version: "1.0.0",
		},
	}
	resources := metricsForwarderResourceRequirements(search)
	podSpec := buildMetricsForwarderPodSpec(search, "agent-key-secret", "", 0, testDefaultImage, corev1.PullAlways, resources, false)

	env := envMap(podSpec.Containers[0].Env)

	assert.Equal(t, "metadata.namespace", env["MONGOT_NAMESPACE"].ValueFrom.FieldRef.FieldPath)
	assert.Equal(t, "20", env["MEMORY_LIMITER_SPIKE_PERCENTAGE"].Value)
	assert.Equal(t, "8192", env["BATCH_SIZE"].Value)
	assert.Equal(t, "30s", env["BATCH_TIMEOUT"].Value)
	assert.Equal(t, "1000", env["SENDING_QUEUE_SIZE"].Value)
}

func TestBuildMetricsForwarderPodSpec_SecurityContext(t *testing.T) {
	search := &searchv1.MongoDBSearch{
		ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "ns"},
	}
	resources := metricsForwarderResourceRequirements(search)

	t.Run("managed security context disabled", func(t *testing.T) {
		podSpec := buildMetricsForwarderPodSpec(search, "agent-key-secret", "", 0, testDefaultImage, corev1.PullAlways, resources, false)
		assert.NotNil(t, podSpec.SecurityContext)
		assert.NotNil(t, podSpec.Containers[0].SecurityContext)
	})

	t.Run("managed security context enabled", func(t *testing.T) {
		podSpec := buildMetricsForwarderPodSpec(search, "agent-key-secret", "", 0, testDefaultImage, corev1.PullAlways, resources, true)
		assert.Nil(t, podSpec.SecurityContext)
		assert.Nil(t, podSpec.Containers[0].SecurityContext)
	})
}

func TestBuildMetricsForwarderPodSpec_ContainerArgs(t *testing.T) {
	search := &searchv1.MongoDBSearch{
		ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "ns"},
	}
	resources := metricsForwarderResourceRequirements(search)
	podSpec := buildMetricsForwarderPodSpec(search, "agent-key-secret", "", 0, testDefaultImage, corev1.PullAlways, resources, false)

	assert.Equal(t, []string{"--config", "/etc/otelcol/config.yaml"}, podSpec.Containers[0].Args)
}

func TestBuildMetricsForwarderPodSpec_ServiceAccount(t *testing.T) {
	search := newTestMongoDBSearch("test-search", "test-ns", "test-mdb")
	podSpec := buildMetricsForwarderPodSpec(search, "agent-key-secret", "", 0, testDefaultImage, corev1.PullAlways, metricsForwarderResourceRequirements(search), false)
	assert.Equal(t, util.MetricsForwarderServiceAccount, podSpec.ServiceAccountName)
}

func TestMetricsForwarderLabels(t *testing.T) {
	search := &searchv1.MongoDBSearch{
		ObjectMeta: metav1.ObjectMeta{Name: "my-search", Namespace: "ns"},
	}

	labels := metricsForwarderLabels(search)
	assert.Equal(t, "my-search-search-metrics-forwarder-0", labels["app"])
	assert.Equal(t, metricsForwarderLabelName, labels[khandler.MongoDBSearchComponentLabel])

	memberLabels := metricsForwarderLabelsForCluster(search, 3)
	assert.Equal(t, search.MetricsForwarderDeploymentNameForCluster(3), memberLabels["app"])

	podLabels := metricsForwarderPodLabelsForCluster(search, 0)
	assert.Equal(t, "my-search-search-metrics-forwarder-0", podLabels["app"])
	assert.NotContains(t, podLabels, khandler.MongoDBSearchComponentLabel)
}

func TestMetricsForwarderResourceRequirements_Defaults(t *testing.T) {
	search := &searchv1.MongoDBSearch{
		ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "ns"},
	}
	resources := metricsForwarderResourceRequirements(search)

	assert.Equal(t, resource.MustParse("100m"), resources.Requests[corev1.ResourceCPU])
	assert.Equal(t, resource.MustParse("128Mi"), resources.Requests[corev1.ResourceMemory])
	assert.Equal(t, resource.MustParse("250m"), resources.Limits[corev1.ResourceCPU])
	assert.Equal(t, resource.MustParse("256Mi"), resources.Limits[corev1.ResourceMemory])
}

func TestMetricsForwarderResourceRequirements_Override(t *testing.T) {
	search := &searchv1.MongoDBSearch{
		ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "ns"},
		Spec: searchv1.MongoDBSearchSpec{
			Observability: searchv1.ObservabilityConfig{
				MetricsForwarder: searchv1.MetricsForwarderConfig{
					ResourceRequirements: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("300m"),
						},
					},
				},
			},
		},
	}
	resources := metricsForwarderResourceRequirements(search)

	// Overridden
	assert.Equal(t, resource.MustParse("300m"), resources.Requests[corev1.ResourceCPU])
}

func TestDeploymentConfigurationOverride_MetricsForwarder(t *testing.T) {
	search := &searchv1.MongoDBSearch{
		ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "ns"},
		Spec: searchv1.MongoDBSearchSpec{
			Observability: searchv1.ObservabilityConfig{
				MetricsForwarder: searchv1.MetricsForwarderConfig{
					Deployment: &v1.DeploymentConfiguration{
						SpecWrapper: v1.DeploymentSpecWrapper{
							Spec: appsv1.DeploymentSpec{
								Template: corev1.PodTemplateSpec{
									Spec: corev1.PodSpec{
										Tolerations: []corev1.Toleration{
											{Key: "dedicated", Value: "metrics", Effect: corev1.TaintEffectNoSchedule},
										},
										NodeSelector: map[string]string{"node-type": "metrics"},
										Containers:   []corev1.Container{{Name: "metrics-forwarder", ImagePullPolicy: corev1.PullNever}},
									},
								},
							},
						},
						MetadataWrapper: v1.DeploymentMetadataWrapper{
							Labels:      map[string]string{"custom-label": "value"},
							Annotations: map[string]string{"custom-annotation": "value"},
						},
					},
				},
			},
		},
	}

	resources := metricsForwarderResourceRequirements(search)
	podSpec := buildMetricsForwarderPodSpec(search, "agent-key-secret", "", 0, testDefaultImage, corev1.PullAlways, resources, false)

	// Base spec: no tolerations
	assert.Empty(t, podSpec.Tolerations)

	// Simulate what ensureMetricsForwarderDeployment does
	dep := appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:   search.MetricsForwarderDeploymentNameForCluster(0),
			Labels: metricsForwarderLabels(search),
		},
		Spec: appsv1.DeploymentSpec{
			Template: corev1.PodTemplateSpec{Spec: podSpec},
		},
	}

	depCfg := search.Spec.Observability.MetricsForwarder.Deployment
	dep.Spec = merge.DeploymentSpecs(dep.Spec, depCfg.SpecWrapper.Spec)
	dep.Labels = merge.StringToStringMap(dep.Labels, depCfg.MetadataWrapper.Labels)
	dep.Annotations = merge.StringToStringMap(dep.Annotations, depCfg.MetadataWrapper.Annotations)

	// Tolerations and node selector applied
	assert.Len(t, dep.Spec.Template.Spec.Tolerations, 1)
	assert.Equal(t, "dedicated", dep.Spec.Template.Spec.Tolerations[0].Key)
	assert.Equal(t, map[string]string{"node-type": "metrics"}, dep.Spec.Template.Spec.NodeSelector)

	// Labels and annotations merged
	assert.Equal(t, "value", dep.Labels["custom-label"])
	assert.Equal(t, "test-search-metrics-forwarder-0", dep.Labels["app"])
	assert.Equal(t, "value", dep.Annotations["custom-annotation"])

	// Container preserved
	assert.Len(t, dep.Spec.Template.Spec.Containers, 1)
	assert.Equal(t, testDefaultImage, dep.Spec.Template.Spec.Containers[0].Image)
	assert.Equal(t, corev1.PullNever, dep.Spec.Template.Spec.Containers[0].ImagePullPolicy)
}

func TestDeploymentConfigurationOverride_MetricsForwarder_EnvVars(t *testing.T) {
	search := &searchv1.MongoDBSearch{
		ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "ns"},
		Spec: searchv1.MongoDBSearchSpec{
			Observability: searchv1.ObservabilityConfig{
				MetricsForwarder: searchv1.MetricsForwarderConfig{
					Deployment: &v1.DeploymentConfiguration{
						SpecWrapper: v1.DeploymentSpecWrapper{
							Spec: appsv1.DeploymentSpec{
								Template: corev1.PodTemplateSpec{
									Spec: corev1.PodSpec{
										// The container name must match the operator-created container
										// so the override merges into it rather than adding a new one.
										Containers: []corev1.Container{
											{
												Name: "metrics-forwarder",
												Env: []corev1.EnvVar{
													// Override an existing tuning env var.
													{Name: "BATCH_SIZE", Value: "4096"},
													// Add a brand new env var.
													{Name: "CUSTOM_ENV", Value: "custom-value"},
												},
											},
										},
									},
								},
							},
						},
					},
				},
			},
		},
	}

	resources := metricsForwarderResourceRequirements(search)
	podSpec := buildMetricsForwarderPodSpec(search, "agent-key-secret", "", 0, testDefaultImage, corev1.PullAlways, resources, false)

	// Base spec uses the default BATCH_SIZE and has no custom env.
	baseEnv := envMap(podSpec.Containers[0].Env)
	assert.Equal(t, "8192", baseEnv["BATCH_SIZE"].Value)
	assert.NotContains(t, baseEnv, "CUSTOM_ENV")

	// Simulate what ensureMetricsForwarderDeployment does.
	dep := appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: search.MetricsForwarderDeploymentNameForCluster(0)},
		Spec: appsv1.DeploymentSpec{
			Template: corev1.PodTemplateSpec{Spec: podSpec},
		},
	}
	depCfg := search.Spec.Observability.MetricsForwarder.Deployment
	dep.Spec = merge.DeploymentSpecs(dep.Spec, depCfg.SpecWrapper.Spec)

	// The override container merged into the single existing container.
	require.Len(t, dep.Spec.Template.Spec.Containers, 1)
	mergedEnv := envMap(dep.Spec.Template.Spec.Containers[0].Env)

	// Overridden value wins.
	assert.Equal(t, "4096", mergedEnv["BATCH_SIZE"].Value)
	// New value is appended.
	assert.Equal(t, "custom-value", mergedEnv["CUSTOM_ENV"].Value)
	// Untouched defaults are preserved.
	assert.Equal(t, "30s", mergedEnv["BATCH_TIMEOUT"].Value)
}

func TestReconcile_EnterpriseSource_CreatesDeploymentAndConfigMap(t *testing.T) {
	tests := []struct {
		name                string
		clusters            []searchv1.ClusterSpec
		operatorClusterName string
		crossCluster        bool
		wantIdx             int
		wantStateKey        string
	}{
		{name: "legacy single cluster"},
		{name: "hub member cluster", clusters: []searchv1.ClusterSpec{{Name: "member-a", Index: new(int32(0))}}, crossCluster: true, wantStateKey: "member-a"},
		{name: "operator-per-cluster", clusters: []searchv1.ClusterSpec{{Name: "cluster-b", Index: new(int32(7))}}, operatorClusterName: "cluster-b", wantIdx: 7, wantStateKey: "cluster-b"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mdb := newTestMongoDB(testMDBName, testNamespace, testProjectCMName, testGroupID)
			search := newTestMongoDBSearch(testSearchName, testNamespace, testMDBName)
			if tc.clusters != nil {
				search.Spec.Clusters = tc.clusters
			}
			projectCM := newTestProjectConfigMap(testProjectCMName, testNamespace, testOMBaseURL)
			central := mock.NewEmptyFakeClientBuilder().
				WithObjects(mdb, search, projectCM, newTestAgentKeySecret(testGroupID+"-group-secret", testNamespace)).
				Build()
			target := central
			var members map[string]client.Client
			if tc.crossCluster {
				memberTarget := mock.NewEmptyFakeClientBuilder().Build()
				target = memberTarget
				members = map[string]client.Client{tc.clusters[0].Name: memberTarget}
			}
			r := newMongoDBSearchMetricsForwarderReconciler(central, testDefaultImage, corev1.PullAlways, members, tc.operatorClusterName)
			r.omRequester = newStubOMAgentRequester(testGroupID)
			reconcileMetricsForwarder(t, r, testNamespace, testSearchName)

			dep := &appsv1.Deployment{}
			require.NoError(t, target.Get(t.Context(), types.NamespacedName{
				Namespace: testNamespace,
				Name:      search.MetricsForwarderDeploymentNameForCluster(tc.wantIdx),
			}, dep))
			assert.Equal(t, testDefaultImage, dep.Spec.Template.Spec.Containers[0].Image)
			assert.Equal(t, corev1.PullAlways, dep.Spec.Template.Spec.Containers[0].ImagePullPolicy)
			assert.Equal(t, "metrics-forwarder", dep.Spec.Template.Spec.Containers[0].Name)
			if tc.crossCluster {
				assert.Empty(t, dep.GetOwnerReferences(), "no owner ref across cluster boundaries")
				err := central.Get(t.Context(), types.NamespacedName{
					Namespace: testNamespace,
					Name:      search.MetricsForwarderDeploymentNameForCluster(tc.wantIdx),
				}, &appsv1.Deployment{})
				assert.True(t, apierrors.IsNotFound(err), "member cluster's Deployment must never fall back to the central cluster, got err=%v", err)
			} else {
				assert.NotEmpty(t, dep.GetOwnerReferences(), "local resources carry the CR owner ref")
			}

			cm := &corev1.ConfigMap{}
			require.NoError(t, target.Get(t.Context(), types.NamespacedName{
				Namespace: testNamespace,
				Name:      search.MetricsForwarderConfigMapNameForCluster(tc.wantIdx),
			}, cm))
			assert.Contains(t, cm.Data["config.yaml"], "cumulative_to_delta/latency")
			assert.NotContains(t, cm.Data["config.yaml"], "cumulativetodelta")

			updatedSearch := getMongoDBSearch(t, central, testNamespace, testSearchName)
			require.NotNil(t, updatedSearch.Status.MetricsForwarder)
			assert.Equal(t, status.PhaseRunning, updatedSearch.Status.MetricsForwarder.Phase)
			assert.Contains(t, getFullTopologyState(t, central, search).Clusters, tc.wantStateKey,
				"a successful reconcile must persist the cluster's topology state entry")
		})
	}
}

func TestReconcile_DeploymentReplicaFailureSurfacesInStatus(t *testing.T) {
	const failureMsg = `error looking up service account ns/mongodb-kubernetes-metrics-forwarder: serviceaccount "mongodb-kubernetes-metrics-forwarder" not found`
	mdb := newTestMongoDB(testMDBName, testNamespace, testProjectCMName, testGroupID)
	search := newTestMongoDBSearch(testSearchName, testNamespace, testMDBName)
	projectCM := newTestProjectConfigMap(testProjectCMName, testNamespace, testOMBaseURL)
	failing := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: search.MetricsForwarderDeploymentNameForCluster(0), Namespace: testNamespace},
		Status: appsv1.DeploymentStatus{Conditions: []appsv1.DeploymentCondition{
			{Type: appsv1.DeploymentReplicaFailure, Status: corev1.ConditionTrue, Reason: "FailedCreate", Message: failureMsg},
		}},
	}
	central := mock.NewEmptyFakeClientBuilder().
		WithObjects(mdb, search, projectCM, newTestAgentKeySecret(testGroupID+"-group-secret", testNamespace), failing).
		Build()
	r := newMongoDBSearchMetricsForwarderReconciler(central, testDefaultImage, corev1.PullAlways, nil, "")
	r.omRequester = newStubOMAgentRequester(testGroupID)

	reconcileMetricsForwarder(t, r, testNamespace, testSearchName)

	updatedSearch := getMongoDBSearch(t, central, testNamespace, testSearchName)
	require.NotNil(t, updatedSearch.Status.MetricsForwarder)
	assert.Equal(t, status.PhaseFailed, updatedSearch.Status.MetricsForwarder.Phase)
	assert.Contains(t, updatedSearch.Status.MetricsForwarder.Message, failureMsg)
}

func TestReconcile_DisabledMode_DeletesResources(t *testing.T) {
	mdb := newTestMongoDB(testMDBName, testNamespace, testProjectCMName, testGroupID)
	search := newTestMongoDBSearch(testSearchName, testNamespace, testMDBName)
	search.Spec.Observability = searchv1.ObservabilityConfig{
		MetricsForwarder: searchv1.MetricsForwarderConfig{
			Mode: searchv1.MetricsForwarderModeDisabled,
		},
	}
	search.Spec.Clusters = []searchv1.ClusterSpec{{Name: "cluster-a", Index: new(int32(0))}}
	projectCM := newTestProjectConfigMap(testProjectCMName, testNamespace, testOMBaseURL)
	stateCM := newTestTopologyStateConfigMap(t, search, clusterTopologyState{})
	stateJSON, err := json.Marshal(searchTopologyState{Clusters: map[string]clusterTopologyState{
		"cluster-a": {ClusterIndex: new(0)},
		"cluster-b": {ClusterIndex: new(1)},
	}})
	require.NoError(t, err)
	stateCM.Data[stateKey] = string(stateJSON)
	existingDep := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
		Name:      search.MetricsForwarderDeploymentNameForCluster(1),
		Namespace: testNamespace,
		UID:       "metrics-deployment-uid",
		Labels:    metricsForwarderLabelsForCluster(search, 1),
	}}
	// A forwarder-named Deployment without the managed labels is foreign — the
	// label-gated delete must leave it alone.
	foreignDep := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
		Name:      search.MetricsForwarderDeploymentNameForCluster(0),
		Namespace: testNamespace,
		Labels:    map[string]string{"app": "foreign"},
	}}

	r, fakeClient := newMetricsForwarderReconciler(testDefaultImage, mdb, search, projectCM, newTestAgentKeySecret(testGroupID+"-group-secret", testNamespace), stateCM, existingDep, foreignDep)
	fakeClientWithWatch, ok := fakeClient.(client.WithWatch)
	require.True(t, ok)
	var propagationPolicy *metav1.DeletionPropagation
	var failDeletes bool
	interceptedClient := kubernetesClient.NewClient(interceptor.NewClient(fakeClientWithWatch, interceptor.Funcs{
		Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if _, ok := obj.(*appsv1.Deployment); ok {
				if failDeletes {
					return fmt.Errorf("injected deployment delete failure")
				}
				deleteOptions := &client.DeleteOptions{}
				for _, opt := range opts {
					opt.ApplyToDelete(deleteOptions)
				}
				propagationPolicy = deleteOptions.PropagationPolicy
			}
			return cl.Delete(ctx, obj, opts...)
		},
	}))
	r.kubeClient = interceptedClient
	// Hub mode: the in-spec cluster and the state-only removed cluster both
	// route through the intercepted client so the sweep and its delete options
	// stay observable.
	r.memberClients = map[string]kubernetesClient.Client{"cluster-a": interceptedClient, "cluster-b": interceptedClient}
	reconcileMetricsForwarder(t, r, testNamespace, testSearchName)

	dep := &appsv1.Deployment{}
	err = fakeClient.Get(context.Background(), types.NamespacedName{
		Namespace: testNamespace,
		Name:      search.MetricsForwarderDeploymentNameForCluster(1),
	}, dep)
	assert.True(t, client.IgnoreNotFound(err) == nil && err != nil, "expected deployment to not exist")
	require.NotNil(t, propagationPolicy)
	assert.Equal(t, metav1.DeletePropagationForeground, *propagationPolicy)
	require.NoError(t, fakeClient.Get(context.Background(), client.ObjectKeyFromObject(foreignDep), &appsv1.Deployment{}),
		"foreign replacement Deployment must be preserved")

	// Verify status shows disabled
	updatedSearch := getMongoDBSearch(t, fakeClient, testNamespace, testSearchName)
	require.NotNil(t, updatedSearch.Status.MetricsForwarder)
	assert.Equal(t, status.PhaseDisabled, updatedSearch.Status.MetricsForwarder.Phase)

	// Unreadable persisted state degrades to a spec-only sweep and never fails
	// the CR: the in-spec cluster is still swept, the state-only cluster's
	// recreated Deployment survives until the state is readable again.
	ctx := context.Background()
	require.NoError(t, fakeClient.Delete(ctx, foreignDep))
	specDep := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
		Name:      search.MetricsForwarderDeploymentNameForCluster(0),
		Namespace: testNamespace,
		Labels:    metricsForwarderLabelsForCluster(search, 0),
	}}
	stateOnlyDep := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
		Name:      search.MetricsForwarderDeploymentNameForCluster(1),
		Namespace: testNamespace,
		Labels:    metricsForwarderLabelsForCluster(search, 1),
	}}
	require.NoError(t, fakeClient.Create(ctx, specDep))
	require.NoError(t, fakeClient.Create(ctx, stateOnlyDep))
	stateCMObj := &corev1.ConfigMap{}
	require.NoError(t, fakeClient.Get(ctx, client.ObjectKeyFromObject(stateCM), stateCMObj))
	stateCMObj.Data[stateKey] = "{invalid-json"
	require.NoError(t, fakeClient.Update(ctx, stateCMObj))
	logs := observeControllerLogs(t)
	reconcileMetricsForwarder(t, r, testNamespace, testSearchName)
	assert.True(t, apierrors.IsNotFound(fakeClient.Get(ctx, client.ObjectKeyFromObject(specDep), &appsv1.Deployment{})),
		"the in-spec cluster must still be swept when the persisted state is unreadable")
	require.NoError(t, fakeClient.Get(ctx, client.ObjectKeyFromObject(stateOnlyDep), &appsv1.Deployment{}),
		"state-only clusters cannot be derived from unreadable state")
	assert.Positive(t, logs.FilterMessageSnippet("persisted metrics forwarder state is unreadable").Len())
	updatedSearch = getMongoDBSearch(t, fakeClient, testNamespace, testSearchName)
	assert.Equal(t, status.PhaseDisabled, updatedSearch.Status.MetricsForwarder.Phase,
		"unreadable state must not mark the CR Failed on the disabled path")

	// A Kubernetes delete failure warns and keeps the CR Disabled; the retained
	// state entry and Ops Manager hosts drive the retry on the next reconcile.
	require.NoError(t, fakeClient.Get(ctx, client.ObjectKeyFromObject(stateCM), stateCMObj))
	stateCMObj.Data[stateKey] = string(stateJSON)
	require.NoError(t, fakeClient.Update(ctx, stateCMObj))
	failDeletes = true
	logs = observeControllerLogs(t)
	reconcileMetricsForwarder(t, r, testNamespace, testSearchName)
	require.NoError(t, fakeClient.Get(ctx, client.ObjectKeyFromObject(stateOnlyDep), &appsv1.Deployment{}))
	assert.Positive(t, logs.FilterMessageSnippet("Failed to delete metrics forwarder resources").Len())
	assert.Contains(t, getFullTopologyState(t, fakeClient, search).Clusters, "cluster-b",
		"a failed delete must retain the topology state entry as the retry driver")
	updatedSearch = getMongoDBSearch(t, fakeClient, testNamespace, testSearchName)
	assert.Equal(t, status.PhaseDisabled, updatedSearch.Status.MetricsForwarder.Phase,
		"Kubernetes cleanup failures must not mark the CR Failed on the disabled path")
}

// newTestMongoDBCommunity creates a minimal MongoDBCommunity source resource.
func newTestMongoDBCommunity(name, namespace string) *mdbcv1.MongoDBCommunity {
	return &mdbcv1.MongoDBCommunity{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec:       mdbcv1.MongoDBCommunitySpec{Version: "8.2.0", Members: 3},
	}
}

func TestReconcile_CommunitySource_FinalizerLifecycle(t *testing.T) {
	// A MongoDBCommunity source does not run the forwarder: a live CR never gets
	// the finalizer, and a deleting CR never keeps it — an unsupported source has
	// no project to deregister hosts with, so retaining it would block deletion forever.
	tests := []struct {
		name           string
		deleteSearch   bool
		persistedHosts bool
	}{
		{name: "live CR gets no finalizer"},
		{name: "deletion removes an existing finalizer", deleteSearch: true},
		{name: "deletion with persisted hosts still removes the finalizer", deleteSearch: true, persistedHosts: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mdbc := newTestMongoDBCommunity(testMDBName, testNamespace)
			search := newTestMongoDBSearch(testSearchName, testNamespace, testMDBName)
			objects := []client.Object{mdbc, search}
			if tc.deleteSearch {
				search.Finalizers = []string{util.SearchMetricsForwarderFinalizer}
			}
			if tc.persistedHosts {
				objects = append(objects, newTestTopologyStateConfigMap(t, search, clusterTopologyState{ClusterIndex: new(0), Replicas: 1}))
			}
			r, fakeClient := newMetricsForwarderReconciler(testDefaultImage, objects...)
			if tc.deleteSearch {
				require.NoError(t, fakeClient.Delete(context.Background(), search))
			}

			reconcileMetricsForwarder(t, r, testNamespace, testSearchName)

			if tc.deleteSearch {
				err := fakeClient.Get(context.Background(), client.ObjectKeyFromObject(search), &searchv1.MongoDBSearch{})
				assert.True(t, apierrors.IsNotFound(err), "unsupported sources must not retain the metrics finalizer during deletion")
			} else {
				updated := getMongoDBSearch(t, fakeClient, testNamespace, testSearchName)
				assert.NotContains(t, updated.Finalizers, util.SearchMetricsForwarderFinalizer)
				err := fakeClient.Get(context.Background(), types.NamespacedName{Namespace: testNamespace, Name: search.MetricsForwarderDeploymentNameForCluster(0)}, &appsv1.Deployment{})
				assert.True(t, apierrors.IsNotFound(err), "no deployment should be created for a community source")
			}
		})
	}
}

func TestReconcile_PrometheusDisabled_MetricsForwarderEnabled_Invalid(t *testing.T) {
	// When prometheus is explicitly disabled but the metrics forwarder is enabled (mode=enabled or
	// auto with internal source), the reconciler must report Invalid status because the forwarder
	// cannot scrape metrics without the prometheus endpoint.
	mdb := newTestMongoDB(testMDBName, testNamespace, testProjectCMName, testGroupID)
	search := newTestMongoDBSearch(testSearchName, testNamespace, testMDBName)
	search.Spec.Observability = searchv1.ObservabilityConfig{
		Prometheus: searchv1.Prometheus{
			Mode: searchv1.PrometheusModeDisabled,
		},
		MetricsForwarder: searchv1.MetricsForwarderConfig{
			Mode: searchv1.MetricsForwarderModeEnabled,
		},
	}

	r, fakeClient := newMetricsForwarderReconciler(testDefaultImage, mdb, search)
	reconcileMetricsForwarder(t, r, testNamespace, testSearchName)

	updatedSearch := getMongoDBSearch(t, fakeClient, testNamespace, testSearchName)
	require.NotNil(t, updatedSearch.Status.MetricsForwarder)
	assert.Equal(t, status.PhaseFailed, updatedSearch.Status.MetricsForwarder.Phase)
	assert.Contains(t, updatedSearch.Status.MetricsForwarder.Message, "Prometheus")
}

func TestReconcile_DeletionFinalizerLifecycle(t *testing.T) {
	// Deletion handling sits above the normal reconcile gates: hosts are
	// deregistered from Ops Manager before the finalizer is released, a live
	// forwarder Deployment is drained first (a running collector would push
	// metrics for the deregistered hosts and Ops Manager would re-add them),
	// and validation/image gates never block cleanup.
	tests := []struct {
		name          string
		image         string
		disabledMode  bool
		invalidSpec   bool
		existingDep   bool
		omError       bool
		stateReplicas int
		wantRetained  bool
	}{
		{name: "no Deployment deregisters hosts and removes the finalizer", image: testDefaultImage, disabledMode: true, stateReplicas: 2},
		{name: "running Deployment drains before hosts are deregistered", image: testDefaultImage, existingDep: true, stateReplicas: 1},
		{name: "Ops Manager failure retains the finalizer for retry", image: testDefaultImage, omError: true, stateReplicas: 1, wantRetained: true},
		{name: "invalid spec and missing image never block deletion cleanup", invalidSpec: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mdb := newTestMongoDB(testMDBName, testNamespace, testProjectCMName, testGroupID)
			search := newTestMongoDBSearch(testSearchName, testNamespace, testMDBName)
			search.Finalizers = []string{util.SearchMetricsForwarderFinalizer}
			if tc.disabledMode {
				search.Spec.Observability = searchv1.ObservabilityConfig{
					MetricsForwarder: searchv1.MetricsForwarderConfig{Mode: searchv1.MetricsForwarderModeDisabled},
				}
			}
			if tc.invalidSpec {
				search.Spec.Clusters = []searchv1.ClusterSpec{{Name: "cluster-a"}, {Name: "cluster-b"}}
				search.Status.Version = ""
			}
			objects := []client.Object{
				mdb, search,
				newTestProjectConfigMap(testProjectCMName, testNamespace, testOMBaseURL),
				// Internal enterprise sources resolve the agent key secret from the project id; see mdbv1.AgentAPIKeySecretName.
				newTestAgentKeySecret(testGroupID+"-group-secret", testNamespace),
			}
			if tc.stateReplicas > 0 {
				objects = append(objects, newTestTopologyStateConfigMap(t, search, clusterTopologyState{Replicas: tc.stateReplicas}))
			}
			existingDep := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
				Name:      search.MetricsForwarderDeploymentNameForCluster(0),
				Namespace: testNamespace,
				Labels:    metricsForwarderLabelsForCluster(search, 0),
			}}
			if tc.existingDep {
				objects = append(objects, existingDep)
			}
			r, fakeClient := newMetricsForwarderReconciler(tc.image, objects...)
			if tc.invalidSpec {
				// The case proves deletion ignores the invalid spec, not that
				// unregistered clusters may be skipped: give each cluster a client.
				r.memberClients = map[string]kubernetesClient.Client{"cluster-a": r.kubeClient, "cluster-b": r.kubeClient}
			}
			var deletedHostIDs []string
			if tc.omError {
				r.omRequester = stubOMAgentRequester{fn: func(mdbv1.ProjectConfig, string, string, string, any) ([]byte, error) {
					return nil, fmt.Errorf("injected Ops Manager API failure")
				}}
			} else {
				r.omRequester = recordingDeleteHostsRequester(&deletedHostIDs)
			}
			var propagationPolicy *metav1.DeletionPropagation
			fakeClientWithWatch, ok := fakeClient.(client.WithWatch)
			require.True(t, ok)
			interceptedClient := kubernetesClient.NewClient(interceptor.NewClient(fakeClientWithWatch, interceptor.Funcs{
				Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					if _, ok := obj.(*appsv1.Deployment); ok {
						deleteOptions := &client.DeleteOptions{}
						for _, opt := range opts {
							opt.ApplyToDelete(deleteOptions)
						}
						propagationPolicy = deleteOptions.PropagationPolicy
					}
					return cl.Delete(ctx, obj, opts...)
				},
			}))
			r.kubeClient = interceptedClient

			// Trigger deletion: with the finalizer present the fake client sets a
			// DeletionTimestamp instead of removing the object outright.
			require.NoError(t, fakeClient.Delete(context.Background(), search))

			result := reconcileMetricsForwarder(t, r, testNamespace, testSearchName)

			if tc.existingDep {
				// Phase 1: the Deployment is deleted (Foreground) and nothing is
				// deregistered while the collector may still be running.
				assert.True(t, result.RequeueAfter > 0, "expected requeue on first deletion reconcile")
				assert.Empty(t, deletedHostIDs, "expected no host deregistration while Deployment still exists")
				require.NotNil(t, propagationPolicy)
				assert.Equal(t, metav1.DeletePropagationForeground, *propagationPolicy)
				assert.True(t, apierrors.IsNotFound(fakeClient.Get(context.Background(), client.ObjectKeyFromObject(existingDep), &appsv1.Deployment{})))
				midDeleteSearch := getMongoDBSearch(t, fakeClient, testNamespace, testSearchName)
				require.NotNil(t, midDeleteSearch.DeletionTimestamp)
				assert.Contains(t, midDeleteSearch.Finalizers, util.SearchMetricsForwarderFinalizer, "finalizer must remain until host cleanup finishes")

				// Phase 2: the Deployment is gone → hosts deregistered, finalizer removed.
				result = reconcileMetricsForwarder(t, r, testNamespace, testSearchName)
			}

			stsName := search.StatefulSetNamespacedNameForCluster(0).Name
			var wantHosts []string
			if !tc.omError {
				for i := range tc.stateReplicas {
					wantHosts = append(wantHosts, mongotHostID(testGroupID, testNamespace, fmt.Sprintf("%s-%d", stsName, i)))
				}
			}
			assert.ElementsMatch(t, wantHosts, deletedHostIDs)

			err := fakeClient.Get(context.Background(), types.NamespacedName{Namespace: testNamespace, Name: testSearchName}, &searchv1.MongoDBSearch{})
			if tc.wantRetained {
				assert.True(t, result.RequeueAfter > 0)
				require.NoError(t, err)
				assert.Contains(t, getMongoDBSearch(t, fakeClient, testNamespace, testSearchName).Finalizers, util.SearchMetricsForwarderFinalizer,
					"finalizer must stay until host cleanup succeeds")
			} else {
				assert.True(t, apierrors.IsNotFound(err), "expected MongoDBSearch to be deleted after finalizer removal, got err=%v", err)
			}
		})
	}
}

func TestReconcile_MetricsFinalizerMetadataPreservesUnlocalizedSpecAndOtherFinalizers(t *testing.T) {
	search := newTestMongoDBSearch(testSearchName, testNamespace, testMDBName)
	search.Spec.Source = &searchv1.MongoDBSource{
		ExternalMongoDBSource: &searchv1.ExternalMongoDBSource{HostAndPorts: []string{"mongo-0.example.com:27017"}},
	}
	search.Spec.Observability = searchv1.ObservabilityConfig{
		MetricsForwarder: searchv1.MetricsForwarderConfig{
			Mode: searchv1.MetricsForwarderModeEnabled,
			OpsManager: &searchv1.MetricsForwarderOpsManagerConfig{
				AgentCredentials:    corev1.LocalObjectReference{Name: testGroupID + "-group-secret"},
				ProjectConfigMapRef: corev1.LocalObjectReference{Name: testProjectCMName},
			},
		},
	}
	search.Spec.Clusters = []searchv1.ClusterSpec{
		{Name: "cluster-a", Index: new(int32(0)), LoadBalancer: &searchv1.LoadBalancerConfig{Managed: &searchv1.ManagedLBConfig{ExternalHostname: "mongot-cluster-a.example.com"}}},
		{Name: "cluster-b", Index: new(int32(1)), LoadBalancer: &searchv1.LoadBalancerConfig{Managed: &searchv1.ManagedLBConfig{ExternalHostname: "mongot-cluster-b.example.com"}}},
	}
	search.Finalizers = []string{"example.com/unrelated", util.SearchFinalizer}
	projectCM := newTestProjectConfigMap(testProjectCMName, testNamespace, testOMBaseURL)
	agentKey := newTestAgentKeySecret(testGroupID+"-group-secret", testNamespace)
	central := mock.NewEmptyFakeClientBuilder().WithObjects(search, projectCM, agentKey).Build()
	r := newMongoDBSearchMetricsForwarderReconciler(central, testDefaultImage, corev1.PullAlways, nil, "cluster-b")
	r.omRequester = newStubOMAgentRequester(testGroupID)

	reconcileMetricsForwarder(t, r, testNamespace, testSearchName)

	updated := getMongoDBSearch(t, central, testNamespace, testSearchName)
	assert.Equal(t, []searchv1.ClusterSpec{
		{Name: "cluster-a", Index: new(int32(0)), LoadBalancer: &searchv1.LoadBalancerConfig{Managed: &searchv1.ManagedLBConfig{ExternalHostname: "mongot-cluster-a.example.com"}}},
		{Name: "cluster-b", Index: new(int32(1)), LoadBalancer: &searchv1.LoadBalancerConfig{Managed: &searchv1.ManagedLBConfig{ExternalHostname: "mongot-cluster-b.example.com"}}},
	}, updated.Spec.Clusters, "finalizer metadata writes must not persist the localized spec")
	assert.Contains(t, updated.Finalizers, "example.com/unrelated")
	assert.Contains(t, updated.Finalizers, util.SearchFinalizer)
	assert.Contains(t, updated.Finalizers, util.SearchMetricsForwarderFinalizer)
}

func TestReconcile_MetricsDeletionRetainsFinalizerWhenCleanupCannotFinish(t *testing.T) {
	ctx := context.Background()

	t.Run("missing member client keeps the finalizer and recovers when registered", func(t *testing.T) {
		search := newTestMongoDBSearch(testSearchName, testNamespace, testMDBName)
		search.Spec.Clusters = []searchv1.ClusterSpec{{Name: "cluster-a", Index: new(int32(0))}, {Name: "cluster-b", Index: new(int32(1))}}
		search.Finalizers = []string{util.SearchMetricsForwarderFinalizer}
		stateCM := newTestTopologyStateConfigMap(t, search, clusterTopologyState{})
		stateJSON, err := json.Marshal(searchTopologyState{Clusters: map[string]clusterTopologyState{
			"cluster-a": {ClusterIndex: new(0), Replicas: 1},
			"cluster-b": {ClusterIndex: new(1), Replicas: 1},
		}})
		require.NoError(t, err)
		stateCM.Data[stateKey] = string(stateJSON)
		memberA := mock.NewEmptyFakeClientBuilder().Build()
		collectorA := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
			Name: search.MetricsForwarderDeploymentNameForCluster(0), Namespace: testNamespace,
			Labels: metricsForwarderLabelsForCluster(search, 0),
		}}
		require.NoError(t, memberA.Create(ctx, collectorA))
		r, fakeClient := newMetricsForwarderReconciler(testDefaultImage,
			newTestMongoDB(testMDBName, testNamespace, testProjectCMName, testGroupID), search, stateCM,
			newTestProjectConfigMap(testProjectCMName, testNamespace, testOMBaseURL),
			newTestAgentKeySecret(testGroupID+"-group-secret", testNamespace))
		r.memberClients = map[string]kubernetesClient.Client{"cluster-a": kubernetesClient.NewClient(memberA)}
		var deletedHosts []string
		r.omRequester = recordingDeleteHostsRequester(&deletedHosts)
		require.NoError(t, fakeClient.Delete(ctx, search))

		_ = reconcileMetricsForwarder(t, r, testNamespace, testSearchName) // drains reachable collector
		result := reconcileMetricsForwarder(t, r, testNamespace, testSearchName)
		assert.True(t, result.RequeueAfter > 0)
		assert.Contains(t, getMongoDBSearch(t, fakeClient, testNamespace, testSearchName).Finalizers, util.SearchMetricsForwarderFinalizer,
			"a missing cluster client must not release the finalizer")
		assert.True(t, apierrors.IsNotFound(memberA.Get(ctx, client.ObjectKeyFromObject(collectorA), &appsv1.Deployment{})))
		stsNameA := search.StatefulSetNamespacedNameForCluster(0).Name
		assert.ElementsMatch(t, []string{mongotHostID(testGroupID, testNamespace, stsNameA+"-0")}, deletedHosts,
			"reachable clusters are still cleaned while the unreachable one retains the finalizer")

		// Register the missing client; cleanup then completes.
		memberB := mock.NewEmptyFakeClientBuilder().Build()
		r.memberClients["cluster-b"] = kubernetesClient.NewClient(memberB)
		reconcileMetricsForwarder(t, r, testNamespace, testSearchName)
		assert.True(t, apierrors.IsNotFound(fakeClient.Get(ctx, client.ObjectKeyFromObject(search), &searchv1.MongoDBSearch{})),
			"cleanup must finish once every required client is registered")
	})

	t.Run("unsupported source waits for collector termination before deleting config and credentials", func(t *testing.T) {
		mdbc := newTestMongoDBCommunity(testMDBName, testNamespace)
		search := newTestMongoDBSearch(testSearchName, testNamespace, testMDBName)
		search.Finalizers = []string{util.SearchMetricsForwarderFinalizer}
		collector := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
			Name: search.MetricsForwarderDeploymentNameForCluster(0), Namespace: testNamespace,
			Labels: metricsForwarderLabelsForCluster(search, 0),
		}}
		forwarderCM := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
			Name: search.MetricsForwarderConfigMapNameForCluster(0), Namespace: testNamespace,
			Labels: metricsForwarderLabelsForCluster(search, 0),
		}}
		agentKeyCopy := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
			Name: search.MetricsForwarderAgentKeySecretNameForCluster(0), Namespace: testNamespace,
			Labels: metricsForwarderLabelsForCluster(search, 0),
		}}
		r, fakeClient := newMetricsForwarderReconciler(testDefaultImage, mdbc, search, collector, forwarderCM, agentKeyCopy)
		fakeWithWatch, ok := fakeClient.(client.WithWatch)
		require.True(t, ok)
		holdCollector := true
		r.kubeClient = kubernetesClient.NewClient(interceptor.NewClient(fakeWithWatch, interceptor.Funcs{
			Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				if _, ok := obj.(*appsv1.Deployment); ok && holdCollector {
					return nil // foreground deletion in flight: object still present
				}
				return c.Delete(ctx, obj, opts...)
			},
		}))
		require.NoError(t, fakeClient.Delete(ctx, search))

		result := reconcileMetricsForwarder(t, r, testNamespace, testSearchName)
		assert.True(t, result.RequeueAfter > 0, "a terminating collector is still pending")
		require.NoError(t, fakeClient.Get(ctx, client.ObjectKeyFromObject(forwarderCM), &corev1.ConfigMap{}),
			"collector configuration must survive while the collector is terminating")
		require.NoError(t, fakeClient.Get(ctx, client.ObjectKeyFromObject(agentKeyCopy), &corev1.Secret{}),
			"collector credentials must survive while the collector is terminating")
		assert.Contains(t, getMongoDBSearch(t, fakeClient, testNamespace, testSearchName).Finalizers, util.SearchMetricsForwarderFinalizer)

		holdCollector = false
		require.NoError(t, fakeClient.Delete(ctx, collector))
		result = reconcileMetricsForwarder(t, r, testNamespace, testSearchName)
		assert.Equal(t, reconcile.Result{}, result)
		assert.True(t, apierrors.IsNotFound(fakeClient.Get(ctx, client.ObjectKeyFromObject(forwarderCM), &corev1.ConfigMap{})))
		assert.True(t, apierrors.IsNotFound(fakeClient.Get(ctx, client.ObjectKeyFromObject(agentKeyCopy), &corev1.Secret{})))
		assert.True(t, apierrors.IsNotFound(fakeClient.Get(ctx, client.ObjectKeyFromObject(search), &searchv1.MongoDBSearch{})),
			"finalizer is released only after collector termination and resource cleanup")
	})

	t.Run("unsupported source treats a finalizer-held owned resource as pending", func(t *testing.T) {
		mdbc := newTestMongoDBCommunity(testMDBName, testNamespace)
		search := newTestMongoDBSearch(testSearchName, testNamespace, testMDBName)
		search.Finalizers = []string{util.SearchMetricsForwarderFinalizer}
		forwarderCM := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
			Name: search.MetricsForwarderConfigMapNameForCluster(0), Namespace: testNamespace,
			Labels: metricsForwarderLabelsForCluster(search, 0),
		}}
		r, fakeClient := newMetricsForwarderReconciler(testDefaultImage, mdbc, search, forwarderCM)
		fakeWithWatch, ok := fakeClient.(client.WithWatch)
		require.True(t, ok)
		holdCM := true
		r.kubeClient = kubernetesClient.NewClient(interceptor.NewClient(fakeWithWatch, interceptor.Funcs{
			Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				if _, ok := obj.(*corev1.ConfigMap); ok && holdCM {
					return nil // finalizer-held resource: delete request accepted, object remains
				}
				return c.Delete(ctx, obj, opts...)
			},
		}))
		require.NoError(t, fakeClient.Delete(ctx, search))

		result := reconcileMetricsForwarder(t, r, testNamespace, testSearchName)
		assert.True(t, result.RequeueAfter > 0, "a remaining owned resource is pending")
		require.NoError(t, fakeClient.Get(ctx, client.ObjectKeyFromObject(forwarderCM), &corev1.ConfigMap{}))
		assert.Contains(t, getMongoDBSearch(t, fakeClient, testNamespace, testSearchName).Finalizers, util.SearchMetricsForwarderFinalizer,
			"a successful delete request is not completed cleanup while the object remains")

		holdCM = false
		require.NoError(t, fakeClient.Delete(ctx, forwarderCM))
		reconcileMetricsForwarder(t, r, testNamespace, testSearchName)
		assert.True(t, apierrors.IsNotFound(fakeClient.Get(ctx, client.ObjectKeyFromObject(search), &searchv1.MongoDBSearch{})))
	})
}

func TestReconcile_MetricsUnsupportedSourceDeletionContinuesHealthyClusters(t *testing.T) {
	ctx := context.Background()
	mdbc := newTestMongoDBCommunity(testMDBName, testNamespace)
	search := newTestMongoDBSearch(testSearchName, testNamespace, testMDBName)
	search.Finalizers = []string{util.SearchMetricsForwarderFinalizer}
	search.Spec.Clusters = []searchv1.ClusterSpec{{Name: "cluster-a", Index: new(int32(0))}, {Name: "cluster-b", Index: new(int32(1))}}
	cmA := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
		Name: search.MetricsForwarderConfigMapNameForCluster(0), Namespace: testNamespace, Labels: metricsForwarderLabelsForCluster(search, 0),
	}}
	cmB := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
		Name: search.MetricsForwarderConfigMapNameForCluster(1), Namespace: testNamespace, Labels: metricsForwarderLabelsForCluster(search, 1),
	}}
	memberA := mock.NewEmptyFakeClientBuilder().WithObjects(cmA).Build()
	memberB := mock.NewEmptyFakeClientBuilder().WithObjects(cmB).Build()
	r, fakeClient := newMetricsForwarderReconciler(testDefaultImage, mdbc, search)
	r.memberClients = map[string]kubernetesClient.Client{
		"cluster-a": kubernetesClient.NewClient(interceptor.NewClient(memberA, interceptor.Funcs{
			Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				if _, ok := obj.(*corev1.ConfigMap); ok {
					return fmt.Errorf("injected cluster-a delete failure")
				}
				return c.Delete(ctx, obj, opts...)
			},
		})),
		"cluster-b": kubernetesClient.NewClient(memberB),
	}
	require.NoError(t, fakeClient.Delete(ctx, search))

	result := reconcileMetricsForwarder(t, r, testNamespace, testSearchName)
	assert.True(t, result.RequeueAfter > 0)
	require.NoError(t, memberA.Get(ctx, client.ObjectKeyFromObject(cmA), &corev1.ConfigMap{}),
		"the failing cluster's resource survives for retry")
	assert.True(t, apierrors.IsNotFound(memberB.Get(ctx, client.ObjectKeyFromObject(cmB), &corev1.ConfigMap{})),
		"the healthy cluster is cleaned despite the other cluster's failure")
	assert.Contains(t, getMongoDBSearch(t, fakeClient, testNamespace, testSearchName).Finalizers, util.SearchMetricsForwarderFinalizer)
}

func TestReconcile_MetricsDeletionContinuesHealthyClusters(t *testing.T) {
	type errorMode string
	const (
		deployError errorMode = "deployment delete error"
		hostError   errorMode = "host deregistration error"
	)
	for _, mode := range []errorMode{deployError, hostError} {
		t.Run(string(mode), func(t *testing.T) {
			ctx := context.Background()
			search := newTestMongoDBSearch(testSearchName, testNamespace, testMDBName)
			search.Finalizers = []string{util.SearchMetricsForwarderFinalizer}
			search.Spec.Clusters = []searchv1.ClusterSpec{{Name: "cluster-a", Index: new(int32(0))}, {Name: "cluster-b", Index: new(int32(1))}}
			stateCM := newTestTopologyStateConfigMap(t, search, clusterTopologyState{})
			stateJSON, err := json.Marshal(searchTopologyState{Clusters: map[string]clusterTopologyState{
				"cluster-a": {ClusterIndex: new(0), Replicas: 1},
				"cluster-b": {ClusterIndex: new(1), Replicas: 1},
			}})
			require.NoError(t, err)
			stateCM.Data[stateKey] = string(stateJSON)

			memberA := mock.NewEmptyFakeClientBuilder().Build()
			memberB := mock.NewEmptyFakeClientBuilder().Build()
			collectorA := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
				Name: search.MetricsForwarderDeploymentNameForCluster(0), Namespace: testNamespace, Labels: metricsForwarderLabelsForCluster(search, 0),
			}}
			collectorB := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
				Name: search.MetricsForwarderDeploymentNameForCluster(1), Namespace: testNamespace, Labels: metricsForwarderLabelsForCluster(search, 1),
			}}
			cmA := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
				Name: search.MetricsForwarderConfigMapNameForCluster(0), Namespace: testNamespace, Labels: metricsForwarderLabelsForCluster(search, 0),
			}}
			cmB := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
				Name: search.MetricsForwarderConfigMapNameForCluster(1), Namespace: testNamespace, Labels: metricsForwarderLabelsForCluster(search, 1),
			}}
			require.NoError(t, memberA.Create(ctx, collectorA))
			require.NoError(t, memberA.Create(ctx, cmA))
			require.NoError(t, memberB.Create(ctx, collectorB))
			require.NoError(t, memberB.Create(ctx, cmB))

			r, fakeClient := newMetricsForwarderReconciler(testDefaultImage,
				newTestMongoDB(testMDBName, testNamespace, testProjectCMName, testGroupID), search, stateCM,
				newTestProjectConfigMap(testProjectCMName, testNamespace, testOMBaseURL),
				newTestAgentKeySecret(testGroupID+"-group-secret", testNamespace))
			memberAClient := kubernetesClient.NewClient(memberA)
			if mode == deployError {
				memberAClient = kubernetesClient.NewClient(interceptor.NewClient(memberA, interceptor.Funcs{
					Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
						if _, ok := obj.(*appsv1.Deployment); ok {
							return fmt.Errorf("injected cluster-a collector delete failure")
						}
						return c.Delete(ctx, obj, opts...)
					},
				}))
			}
			r.memberClients = map[string]kubernetesClient.Client{"cluster-a": memberAClient, "cluster-b": kubernetesClient.NewClient(memberB)}
			hostA := mongotHostID(testGroupID, testNamespace, search.StatefulSetNamespacedNameForCluster(0).Name+"-0")
			hostB := mongotHostID(testGroupID, testNamespace, search.StatefulSetNamespacedNameForCluster(1).Name+"-0")
			var deletedHosts []string
			recording := recordingDeleteHostsRequester(&deletedHosts)
			if mode == hostError {
				r.omRequester = stubOMAgentRequester{fn: func(_ mdbv1.ProjectConfig, method, path, _ string, body any) ([]byte, error) {
					if method == "POST" && strings.HasSuffix(path, "/v1/delete") {
						if slices.Contains(body.(deleteHostsRequest).HostIds, hostA) {
							return nil, fmt.Errorf("injected cluster-a host delete failure")
						}
						deletedHosts = append(deletedHosts, body.(deleteHostsRequest).HostIds...)
						return []byte(`{"results":[]}`), nil
					}
					return recording.fn(mdbv1.ProjectConfig{}, method, path, "", body)
				}}
			} else {
				r.omRequester = recording
			}
			require.NoError(t, fakeClient.Delete(ctx, search))

			result := reconcileMetricsForwarder(t, r, testNamespace, testSearchName)
			assert.True(t, result.RequeueAfter > 0)
			// First pass terminates the collectors; the second makes independent
			// host/resource progress for the healthy cluster while the other's
			// failure keeps the finalizer.
			result = reconcileMetricsForwarder(t, r, testNamespace, testSearchName)
			assert.True(t, result.RequeueAfter > 0)
			assert.Contains(t, getMongoDBSearch(t, fakeClient, testNamespace, testSearchName).Finalizers, util.SearchMetricsForwarderFinalizer)
			assert.ElementsMatch(t, []string{hostB}, deletedHosts,
				"only the healthy cluster's hosts may be deregistered in this pass")

			require.NoError(t, memberA.Get(ctx, client.ObjectKeyFromObject(cmA), &corev1.ConfigMap{}),
				"config/credentials stay while cluster-a's collector may still run or its hosts are not deregistered")
			assert.True(t, apierrors.IsNotFound(memberB.Get(ctx, client.ObjectKeyFromObject(collectorB), &appsv1.Deployment{})))
			assert.True(t, apierrors.IsNotFound(memberB.Get(ctx, client.ObjectKeyFromObject(cmB), &corev1.ConfigMap{})),
				"the healthy cluster completes collector→host→resource cleanup")
			if mode == deployError {
				require.NoError(t, memberA.Get(ctx, client.ObjectKeyFromObject(collectorA), &appsv1.Deployment{}))
			} else {
				assert.True(t, apierrors.IsNotFound(memberA.Get(ctx, client.ObjectKeyFromObject(collectorA), &appsv1.Deployment{})),
					"cluster-a's collector was already gone; only its host deregistration failed")
			}
		})
	}
}

func TestReconcile_MetricsDeletionPreservesCentralStateUntilHostDeregistration(t *testing.T) {
	ctx := context.Background()
	search := newTestMongoDBSearch(testSearchName, testNamespace, testMDBName)
	search.UID = "search-uid"
	search.Spec.Clusters = []searchv1.ClusterSpec{{Name: "hub", Index: new(int32(0))}}
	search.Finalizers = []string{util.SearchMetricsForwarderFinalizer}
	stateCM := newTestTopologyStateConfigMap(t, search, clusterTopologyState{})
	stateJSON, err := json.Marshal(searchTopologyState{Clusters: map[string]clusterTopologyState{
		"hub": {ClusterIndex: new(0), Replicas: 1},
	}})
	require.NoError(t, err)
	stateCM.Data[stateKey] = string(stateJSON)
	collector := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
		Name: search.MetricsForwarderDeploymentNameForCluster(0), Namespace: testNamespace,
		Labels: metricsForwarderLabelsForCluster(search, 0),
	}}
	mdb := newTestMongoDB(testMDBName, testNamespace, testProjectCMName, testGroupID)
	central := mock.NewEmptyFakeClientBuilder().WithObjects(
		mdb, search, stateCM, collector,
		newTestProjectConfigMap(testProjectCMName, testNamespace, testOMBaseURL),
		newTestAgentKeySecret(testGroupID+"-group-secret", testNamespace),
	).Build()
	r := newMongoDBSearchMetricsForwarderReconciler(central, testDefaultImage, corev1.PullAlways, map[string]client.Client{"hub": central}, "")
	var deletedHosts []string
	r.omRequester = recordingDeleteHostsRequester(&deletedHosts)
	require.NoError(t, central.Delete(ctx, search))

	// First pass foreground-deletes the collector; the central state ConfigMap
	// survives because host deregistration has not run yet.
	reconcileMetricsForwarder(t, r, testNamespace, testSearchName)
	assert.Empty(t, deletedHosts)
	stateBefore := &corev1.ConfigMap{}
	require.NoError(t, central.Get(ctx, client.ObjectKeyFromObject(stateCM), stateBefore))
	assert.Equal(t, stateCM.Data, stateBefore.Data)

	// Second pass deregisters the host and releases the finalizer; the state
	// ConfigMap is still present for the CR's owner-reference GC.
	reconcileMetricsForwarder(t, r, testNamespace, testSearchName)
	stsName := search.StatefulSetNamespacedNameForCluster(0).Name
	assert.Equal(t, []string{mongotHostID(testGroupID, testNamespace, stsName+"-0")}, deletedHosts)
	stateAfter := &corev1.ConfigMap{}
	require.NoError(t, central.Get(ctx, client.ObjectKeyFromObject(stateCM), stateAfter))
	assert.Equal(t, stateCM.Data, stateAfter.Data)
	assert.True(t, apierrors.IsNotFound(central.Get(ctx, search.NamespacedName(), &searchv1.MongoDBSearch{})),
		"finalizer is released only after host deregistration")
}

func TestSearchDeletion_MetricsAndMainFinalizerInterleavings(t *testing.T) {
	newFixture := func(t *testing.T) (*searchv1.MongoDBSearch, client.Client, client.Client, *MongoDBSearchMetricsForwarderReconciler, *MongoDBSearchReconciler, *appsv1.Deployment, *appsv1.StatefulSet) {
		t.Helper()
		search := newTestMongoDBSearch(testSearchName, testNamespace, testMDBName)
		search.UID = "search-uid"
		search.Spec.Clusters = []searchv1.ClusterSpec{{Name: "member-a", Index: new(int32(0))}}
		search.Finalizers = []string{util.SearchFinalizer, util.SearchMetricsForwarderFinalizer}
		stateCM := newTestTopologyStateConfigMap(t, search, clusterTopologyState{})
		stateJSON, err := json.Marshal(searchTopologyState{Clusters: map[string]clusterTopologyState{
			"member-a": {ClusterIndex: new(0), Replicas: 1},
		}})
		require.NoError(t, err)
		stateCM.Data[stateKey] = string(stateJSON)
		mdb := newTestMongoDB(testMDBName, testNamespace, testProjectCMName, testGroupID)
		projectCM := newTestProjectConfigMap(testProjectCMName, testNamespace, testOMBaseURL)
		agentKey := newTestAgentKeySecret(testGroupID+"-group-secret", testNamespace)
		member := mock.NewEmptyFakeClientBuilder().Build()
		collector := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
			Name: search.MetricsForwarderDeploymentNameForCluster(0), Namespace: testNamespace,
			Labels: metricsForwarderLabelsForCluster(search, 0),
		}}
		searchOwned := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{
			Name: "member-search-sts", Namespace: testNamespace, Labels: khandler.SearchOwnershipLabels(search, "", ""),
		}}
		require.NoError(t, member.Create(t.Context(), collector))
		require.NoError(t, member.Create(t.Context(), searchOwned))
		central := mock.NewEmptyFakeClientBuilder().WithStatusSubresource(&searchv1.MongoDBSearch{}).
			WithObjects(search, mdb, projectCM, agentKey, stateCM).Build()
		members := map[string]client.Client{"member-a": member}
		metricsReconciler := newMongoDBSearchMetricsForwarderReconciler(central, testDefaultImage, corev1.PullAlways, members, "")
		var deletedHosts []string
		metricsReconciler.omRequester = recordingDeleteHostsRequester(&deletedHosts)
		mainReconciler := newMongoDBSearchReconciler(central, searchcontroller.OperatorSearchConfig{}, members, "")
		require.NoError(t, central.Delete(t.Context(), search))
		return search, central, member, metricsReconciler, mainReconciler, collector, searchOwned
	}

	for _, order := range []string{"main first waits then metrics releases", "metrics releases before main"} {
		t.Run(order, func(t *testing.T) {
			ctx := t.Context()
			search, central, member, metricsReconciler, mainReconciler, collector, searchOwned := newFixture(t)
			request := reconcile.Request{NamespacedName: search.NamespacedName()}

			if order == "main first waits then metrics releases" {
				res, err := mainReconciler.Reconcile(ctx, request)
				require.NoError(t, err)
				assert.Equal(t, 10*time.Second, res.RequeueAfter)
				require.NoError(t, member.Get(ctx, client.ObjectKeyFromObject(searchOwned), &appsv1.StatefulSet{}),
					"main must not sweep while metrics still holds its finalizer")
			}

			for range 2 {
				reconcileMetricsForwarder(t, metricsReconciler, testNamespace, testSearchName)
			}
			assert.Contains(t, getMongoDBSearch(t, central, testNamespace, testSearchName).Finalizers, util.SearchFinalizer,
				"metrics must never remove the main finalizer")
			assert.True(t, apierrors.IsNotFound(member.Get(ctx, client.ObjectKeyFromObject(collector), &appsv1.Deployment{})),
				"metrics must foreground-delete its collector before releasing its finalizer")
			// A further pass is a no-op once metrics has released its finalizer.
			reconcileMetricsForwarder(t, metricsReconciler, testNamespace, testSearchName)
			assert.NotContains(t, getMongoDBSearch(t, central, testNamespace, testSearchName).Finalizers, util.SearchMetricsForwarderFinalizer)

			_, err := mainReconciler.Reconcile(ctx, request)
			require.NoError(t, err)
			assert.True(t, apierrors.IsNotFound(central.Get(ctx, search.NamespacedName(), &searchv1.MongoDBSearch{})),
				"main finalization completes after metrics cleanup")
			assert.True(t, apierrors.IsNotFound(member.Get(ctx, client.ObjectKeyFromObject(searchOwned), &appsv1.StatefulSet{})))
			assert.True(t, apierrors.IsNotFound(member.Get(ctx, client.ObjectKeyFromObject(collector), &appsv1.Deployment{})))
		})
	}
}

func TestReconcile_MissingClusterClientSurfacesPending(t *testing.T) {
	newFixture := func(t *testing.T, members map[string]kubernetesClient.Client) (*MongoDBSearchMetricsForwarderReconciler, client.Client, *searchv1.MongoDBSearch) {
		t.Helper()
		mdb := newTestMongoDB(testMDBName, testNamespace, testProjectCMName, testGroupID)
		search := newTestMongoDBSearch(testSearchName, testNamespace, testMDBName)
		search.Spec.Clusters = []searchv1.ClusterSpec{
			{Name: "cluster-a", Index: new(int32(0))},
			{Name: "cluster-b", Index: new(int32(1))},
		}
		projectCM := newTestProjectConfigMap(testProjectCMName, testNamespace, testOMBaseURL)
		agentKeySecret := newTestAgentKeySecret(testGroupID+"-group-secret", testNamespace)
		r, fakeClient := newMetricsForwarderReconciler(testDefaultImage, mdb, search, projectCM, agentKeySecret)
		r.memberClients = members
		return r, fakeClient, search
	}

	t.Run("no registered cluster at all surfaces Pending", func(t *testing.T) {
		r, fakeClient, _ := newFixture(t, map[string]kubernetesClient.Client{"unrelated-cluster": nil})

		st := r.reconcileCore(context.Background(), getMongoDBSearch(t, fakeClient, testNamespace, testSearchName), zap.S())

		require.Equal(t, status.PhasePending, st.Phase())
		msg := searchcontroller.MessageFromStatus(st)
		assert.Contains(t, msg, "cluster-a")
		assert.Contains(t, msg, "cluster-b")
	})

	t.Run("missing cluster is skipped while the registered cluster reconciles", func(t *testing.T) {
		memberA := kubernetesClient.NewClient(mock.NewEmptyFakeClientBuilder().Build())
		r, fakeClient, search := newFixture(t, map[string]kubernetesClient.Client{"cluster-a": memberA})

		st := r.reconcileCore(context.Background(), getMongoDBSearch(t, fakeClient, testNamespace, testSearchName), zap.S())

		require.True(t, st.IsOK(), "status: %s", searchcontroller.MessageFromStatus(st))
		// The registered cluster got its Deployment on its member cluster...
		require.NoError(t, memberA.Get(context.Background(), types.NamespacedName{Namespace: testNamespace, Name: search.MetricsForwarderDeploymentNameForCluster(0)}, &appsv1.Deployment{}))
		// ...and the missing cluster never fell back to the central client.
		for _, idx := range []int{0, 1} {
			err := fakeClient.Get(context.Background(), types.NamespacedName{Namespace: testNamespace, Name: search.MetricsForwarderDeploymentNameForCluster(idx)}, &appsv1.Deployment{})
			assert.True(t, apierrors.IsNotFound(err), "no Deployment expected on the central cluster at index %d, got err=%v", idx, err)
		}
	})

	t.Run("removed-cluster cleanup still runs when every in-spec cluster is unregistered", func(t *testing.T) {
		memberRemoved := kubernetesClient.NewClient(mock.NewEmptyFakeClientBuilder().Build())
		r, fakeClient, search := newFixture(t, map[string]kubernetesClient.Client{"cluster-removed": memberRemoved})
		removedDep := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
			Name:      search.MetricsForwarderDeploymentNameForCluster(2),
			Namespace: testNamespace,
			Labels:    metricsForwarderLabelsForCluster(search, 2),
		}}
		require.NoError(t, memberRemoved.Create(context.Background(), removedDep))
		stateCM := newTestTopologyStateConfigMap(t, search, clusterTopologyState{})
		stateJSON, err := json.Marshal(searchTopologyState{Clusters: map[string]clusterTopologyState{
			"cluster-removed": {ClusterIndex: new(2)},
		}})
		require.NoError(t, err)
		stateCM.Data[stateKey] = string(stateJSON)
		require.NoError(t, fakeClient.Create(context.Background(), stateCM))

		st := r.reconcileCore(context.Background(), getMongoDBSearch(t, fakeClient, testNamespace, testSearchName), zap.S())

		require.Equal(t, status.PhasePending, st.Phase())
		msg := searchcontroller.MessageFromStatus(st)
		assert.Contains(t, msg, "cluster-a")
		assert.Contains(t, msg, "cluster-b")
		// The removed cluster still has a registered client and is swept even
		// though every in-spec cluster is unregistered: removed-cluster cleanup
		// runs before the total-miss guard.
		err = memberRemoved.Get(context.Background(), client.ObjectKeyFromObject(removedDep), &appsv1.Deployment{})
		assert.True(t, apierrors.IsNotFound(err), "removed cluster's Deployment must be swept, got err=%v", err)
	})

	t.Run("removed member with no registered client is warn-skipped and retained", func(t *testing.T) {
		memberA := kubernetesClient.NewClient(mock.NewEmptyFakeClientBuilder().Build())
		memberB := kubernetesClient.NewClient(mock.NewEmptyFakeClientBuilder().Build())
		r, fakeClient, search := newFixture(t, map[string]kubernetesClient.Client{"cluster-a": memberA, "cluster-b": memberB})
		stateCM := newTestTopologyStateConfigMap(t, search, clusterTopologyState{})
		stateJSON, err := json.Marshal(searchTopologyState{Clusters: map[string]clusterTopologyState{
			"cluster-gone": {ClusterIndex: new(2), Replicas: 1},
		}})
		require.NoError(t, err)
		stateCM.Data[stateKey] = string(stateJSON)
		require.NoError(t, fakeClient.Create(context.Background(), stateCM))
		logs := observeControllerLogs(t)

		st := r.reconcileCore(context.Background(), getMongoDBSearch(t, fakeClient, testNamespace, testSearchName), zap.S())

		require.True(t, st.IsOK(), "status: %s", searchcontroller.MessageFromStatus(st))
		assert.Positive(t, logs.FilterMessageSnippet("no Kubernetes client registered").Len())
		assert.Contains(t, getFullTopologyState(t, fakeClient, search).Clusters, "cluster-gone",
			"the retained state entry drives the retry once the client is registered")
		assert.Contains(t, getMongoDBSearch(t, fakeClient, testNamespace, testSearchName).Finalizers, util.SearchMetricsForwarderFinalizer)
	})
}

func TestReconcile_RemovedPerClusterOperatorCleansPersistedTopology(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		deleteSearch         bool
		omError              bool
		failFinalizerRemoval bool
		failDepDelete        bool
		wantSearchGone       bool
		invalidSpecFirst     bool
	}{
		{name: "during Search deletion", deleteSearch: true, wantSearchGone: true},
		{name: "after cluster removal", invalidSpecFirst: true},
		{name: "OM host cleanup error retries", omError: true},
		{name: "failed finalizer removal retries", failFinalizerRemoval: true},
		{name: "Kubernetes delete failure warns and retries via persisted state", failDepDelete: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mdb := newTestMongoDB(testMDBName, testNamespace, testProjectCMName, testGroupID)
			search := newTestMongoDBSearch(testSearchName, testNamespace, testMDBName)
			search.Spec.Clusters = []searchv1.ClusterSpec{{Name: "cluster-a", Index: new(int32(0))}}
			stateClusters := map[string]clusterTopologyState{
				"cluster-a": {ClusterIndex: new(0)},
				"cluster-b": {ClusterIndex: new(1), Replicas: 1},
			}
			search.Finalizers = []string{util.SearchMetricsForwarderFinalizer}
			projectCM := newTestProjectConfigMap(testProjectCMName, testNamespace, testOMBaseURL)
			agentKeySecret := newTestAgentKeySecret(testGroupID+"-group-secret", testNamespace)
			stateCM := newTestTopologyStateConfigMap(t, search, clusterTopologyState{})
			stateJSON, err := json.Marshal(searchTopologyState{Clusters: stateClusters})
			require.NoError(t, err)
			stateCM.Data[stateKey] = string(stateJSON)
			removedClusterDep := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
				Name:      search.MetricsForwarderDeploymentNameForCluster(1),
				Namespace: testNamespace,
				Labels:    metricsForwarderLabelsForCluster(search, 1),
			}}
			r, fakeClient := newMetricsForwarderReconciler(
				testDefaultImage, mdb, search, projectCM, agentKeySecret, stateCM, removedClusterDep,
			)
			r.operatorClusterName = "cluster-b"
			r.prepareSearch = newPrepareSearch("cluster-b")
			var deletedHostIDs []string
			if tc.omError {
				r.omRequester = stubOMAgentRequester{fn: func(mdbv1.ProjectConfig, string, string, string, any) ([]byte, error) {
					return nil, fmt.Errorf("injected Ops Manager API failure")
				}}
			} else {
				r.omRequester = recordingDeleteHostsRequester(&deletedHostIDs)
			}
			if tc.failFinalizerRemoval {
				fakeClientWithWatch, ok := fakeClient.(client.WithWatch)
				require.True(t, ok)
				failUpdate := true
				r.kubeClient = kubernetesClient.NewClient(interceptor.NewClient(fakeClientWithWatch, interceptor.Funcs{
					Update: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
						if _, ok := obj.(*searchv1.MongoDBSearch); ok && failUpdate {
							failUpdate = false
							return fmt.Errorf("injected finalizer update failure")
						}
						return cl.Update(ctx, obj, opts...)
					},
				}))
			}
			injectedDepDeleteErr := fmt.Errorf("injected Deployment delete failure")
			if tc.failDepDelete {
				fakeClientWithWatch, ok := fakeClient.(client.WithWatch)
				require.True(t, ok)
				wrapped := kubernetesClient.NewClient(interceptor.NewClient(fakeClientWithWatch, interceptor.Funcs{
					Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
						if _, ok := obj.(*appsv1.Deployment); ok {
							return injectedDepDeleteErr
						}
						return cl.Delete(ctx, obj, opts...)
					},
				}))
				r.kubeClient = wrapped
			}
			if tc.deleteSearch {
				require.NoError(t, fakeClient.Delete(t.Context(), search))
			}
			logs := observeControllerLogs(t)

			if tc.invalidSpecFirst {
				// An invalid spec (here the renamed-to-empty [{}] shape) must never
				// drive deletions: validation runs before the removed-cluster cleanup.
				invalid := getMongoDBSearch(t, fakeClient, testNamespace, testSearchName)
				invalid.Spec.Clusters = []searchv1.ClusterSpec{{}}
				require.NoError(t, fakeClient.Update(t.Context(), invalid))
				reconcileMetricsForwarder(t, r, testNamespace, testSearchName)
				require.NoError(t, fakeClient.Get(t.Context(), client.ObjectKeyFromObject(removedClusterDep), &appsv1.Deployment{}),
					"an invalid spec must not drive removed-cluster deletions")
				assert.Contains(t, getFullTopologyState(t, fakeClient, search).Clusters, "cluster-b")
				invalidStatus := getMongoDBSearch(t, fakeClient, testNamespace, testSearchName).Status.MetricsForwarder
				require.NotNil(t, invalidStatus, "the CR must report the validation failure")
				assert.Equal(t, status.PhaseFailed, invalidStatus.Phase)
				restored := getMongoDBSearch(t, fakeClient, testNamespace, testSearchName)
				restored.Spec.Clusters = search.Spec.Clusters
				require.NoError(t, fakeClient.Update(t.Context(), restored))
			}

			result := reconcileMetricsForwarder(t, r, testNamespace, testSearchName)
			assert.Empty(t, deletedHostIDs)
			if tc.failDepDelete {
				// Kubernetes-side cleanup failures are warnings: the persisted state
				// entry and finalizer survive so the next reconcile retries.
				assert.Positive(t, logs.FilterMessageSnippet(injectedDepDeleteErr.Error()).Len(), "expected a warning containing %q", injectedDepDeleteErr.Error())
				require.NoError(t, fakeClient.Get(t.Context(), client.ObjectKeyFromObject(removedClusterDep), &appsv1.Deployment{}),
					"removed cluster's Deployment must survive a warned cleanup failure")
				assert.Contains(t, getFullTopologyState(t, fakeClient, search).Clusters, "cluster-b")
				assert.Contains(t, getMongoDBSearch(t, fakeClient, testNamespace, testSearchName).Finalizers, util.SearchMetricsForwarderFinalizer)
				return
			}
			assert.True(t, result.RequeueAfter > 0)
			result = reconcileMetricsForwarder(t, r, testNamespace, testSearchName)

			assert.True(t, apierrors.IsNotFound(fakeClient.Get(t.Context(), client.ObjectKeyFromObject(removedClusterDep), &appsv1.Deployment{})))
			if tc.failFinalizerRemoval {
				assert.True(t, result.RequeueAfter > 0)
				assert.Contains(t, getMongoDBSearch(t, fakeClient, testNamespace, testSearchName).Finalizers, util.SearchMetricsForwarderFinalizer,
					"finalizer must survive a failed removal update and be retried")
				reconcileMetricsForwarder(t, r, testNamespace, testSearchName)
				assert.NotContains(t, getFullTopologyState(t, fakeClient, search).Clusters, "cluster-b")
				assert.NotContains(t, getMongoDBSearch(t, fakeClient, testNamespace, testSearchName).Finalizers, util.SearchMetricsForwarderFinalizer)
				return
			}
			if tc.omError {
				// A live CR with a real Ops Manager failure must fail and retry:
				// finalizer and persisted state entry survive for the next attempt.
				assert.True(t, result.RequeueAfter > 0)
				assert.Contains(t, getMongoDBSearch(t, fakeClient, testNamespace, testSearchName).Finalizers, util.SearchMetricsForwarderFinalizer)
				assert.Contains(t, getFullTopologyState(t, fakeClient, search).Clusters, "cluster-b")
				return
			}
			stsName := search.StatefulSetNamespacedNameForCluster(1).Name
			assert.ElementsMatch(t, []string{mongotHostID(testGroupID, testNamespace, fmt.Sprintf("%s-0", stsName))}, deletedHostIDs)
			err = fakeClient.Get(t.Context(), client.ObjectKeyFromObject(search), &searchv1.MongoDBSearch{})
			if tc.wantSearchGone {
				assert.True(t, apierrors.IsNotFound(err), "expected persisted cleanup before finalizer removal")
				return
			}
			require.NoError(t, err)
			assert.NotContains(t, getMongoDBSearch(t, fakeClient, testNamespace, testSearchName).Finalizers, util.SearchMetricsForwarderFinalizer)

			result = reconcileMetricsForwarder(t, r, testNamespace, testSearchName)
			assert.Equal(t, util.TWENTY_FOUR_HOURS, result.RequeueAfter)
		})
	}
}

func TestReconcile_ScaleDown_DefersHostDeletionUntilPodTerminated(t *testing.T) {
	// A mongot host must not be deregistered while its pod is actively terminating: the OTel forwarder
	// keeps scraping until the process exits and OM would re-register the host. When a scaled-down pod
	// has a DeletionTimestamp (Kubernetes is terminating it), host deletion is deferred.
	mdb := newTestMongoDB(testMDBName, testNamespace, testProjectCMName, testGroupID)
	search := newTestMongoDBSearch(testSearchName, testNamespace, testMDBName) // defaults to 1 replica
	projectCM := newTestProjectConfigMap(testProjectCMName, testNamespace, testOMBaseURL)
	agentKeySecret := newTestAgentKeySecret(testGroupID+"-group-secret", testNamespace)
	// Previous topology had 2 replicas, so my-search-search-1 was removed by scaling down to 1.
	stateCM := newTestTopologyStateConfigMap(t, search, clusterTopologyState{Replicas: 2})
	removedPodName := fmt.Sprintf("%s-1", search.StatefulSetNamespacedNameForCluster(0).Name)
	// The removed pod is actively terminating (DeletionTimestamp set).
	now := metav1.Now()
	terminatingPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:              removedPodName,
			Namespace:         testNamespace,
			DeletionTimestamp: &now,
			Finalizers:        []string{"kubernetes"}, // required for fake client to set DeletionTimestamp
		},
	}

	r, fakeClient := newMetricsForwarderReconciler(testDefaultImage, mdb, search, projectCM, agentKeySecret, stateCM, terminatingPod)

	var deletedHostIDs []string
	r.omRequester = recordingDeleteHostsRequester(&deletedHostIDs)

	result := reconcileMetricsForwarder(t, r, testNamespace, testSearchName)

	// No host is deregistered while the pod has a DeletionTimestamp, and the pod is recorded as pending.
	assert.Empty(t, deletedHostIDs, "no host should be deregistered while the mongot pod is terminating")
	state := getFullTopologyState(t, fakeClient, search).Clusters[""]
	assert.Equal(t, []string{removedPodName}, state.PendingHostDeletions)
	// The reconcile is requeued to retry once the pod terminates.
	assert.Equal(t, 15*time.Second, result.RequeueAfter)
}

func TestReconcile_NoDefaultImage_FailsInvalid(t *testing.T) {
	mdb := newTestMongoDB(testMDBName, testNamespace, testProjectCMName, testGroupID)
	search := newTestMongoDBSearch(testSearchName, testNamespace, testMDBName)
	projectCM := newTestProjectConfigMap(testProjectCMName, testNamespace, testOMBaseURL)

	r, fakeClient := newMetricsForwarderReconciler("", mdb, search, projectCM) // empty image
	reconcileMetricsForwarder(t, r, testNamespace, testSearchName)

	updatedSearch := getMongoDBSearch(t, fakeClient, testNamespace, testSearchName)
	require.NotNil(t, updatedSearch.Status.MetricsForwarder)
	assert.Equal(t, status.PhaseFailed, updatedSearch.Status.MetricsForwarder.Phase)
	assert.Contains(t, updatedSearch.Status.MetricsForwarder.Message, util.MetricsForwarderImageEnv)
}

func TestReconcile_EnterpriseSource_NoProjectID_Pending(t *testing.T) {
	mdb := newTestMongoDB(testMDBName, testNamespace, testProjectCMName, "")
	search := newTestMongoDBSearch(testSearchName, testNamespace, testMDBName)
	projectCM := newTestProjectConfigMap(testProjectCMName, testNamespace, testOMBaseURL)

	r, fakeClient := newMetricsForwarderReconciler(testDefaultImage, mdb, search, projectCM, newTestAgentKeySecret(testGroupID+"-group-secret", testNamespace))
	reconcileMetricsForwarder(t, r, testNamespace, testSearchName)

	updatedSearch := getMongoDBSearch(t, fakeClient, testNamespace, testSearchName)
	require.NotNil(t, updatedSearch.Status.MetricsForwarder)
	assert.Equal(t, status.PhasePending, updatedSearch.Status.MetricsForwarder.Phase)
	assert.Contains(t, updatedSearch.Status.MetricsForwarder.Message, "project")
}

func TestReconcile_NoStatusVersion_Pending(t *testing.T) {
	mdb := newTestMongoDB(testMDBName, testNamespace, testProjectCMName, testGroupID)
	search := newTestMongoDBSearch(testSearchName, testNamespace, testMDBName)
	// The main Search controller has not reported a version yet, so the forwarder must wait.
	search.Status.Version = ""
	projectCM := newTestProjectConfigMap(testProjectCMName, testNamespace, testOMBaseURL)

	r, fakeClient := newMetricsForwarderReconciler(testDefaultImage, mdb, search, projectCM, newTestAgentKeySecret(testGroupID+"-group-secret", testNamespace))
	reconcileMetricsForwarder(t, r, testNamespace, testSearchName)

	updatedSearch := getMongoDBSearch(t, fakeClient, testNamespace, testSearchName)
	require.NotNil(t, updatedSearch.Status.MetricsForwarder)
	assert.Equal(t, status.PhasePending, updatedSearch.Status.MetricsForwarder.Phase)
	assert.Contains(t, updatedSearch.Status.MetricsForwarder.Message, "version")

	// No Deployment should be created while the version is unknown.
	dep := &appsv1.Deployment{}
	err := fakeClient.Get(context.Background(), types.NamespacedName{
		Namespace: testNamespace,
		Name:      search.MetricsForwarderDeploymentNameForCluster(0),
	}, dep)
	assert.True(t, apierrors.IsNotFound(err), "expected no metrics forwarder Deployment, got err=%v", err)
}

func TestReconcile_ExplicitProjectConfig(t *testing.T) {
	search := &searchv1.MongoDBSearch{
		ObjectMeta: metav1.ObjectMeta{Name: testSearchName, Namespace: testNamespace},
		Spec: searchv1.MongoDBSearchSpec{
			Source: &searchv1.MongoDBSource{
				ExternalMongoDBSource: &searchv1.ExternalMongoDBSource{
					HostAndPorts: []string{"mongo.example.com:27017"},
				},
			},
			Observability: searchv1.ObservabilityConfig{
				MetricsForwarder: searchv1.MetricsForwarderConfig{
					Mode: searchv1.MetricsForwarderModeEnabled,
					OpsManager: &searchv1.MetricsForwarderOpsManagerConfig{
						AgentCredentials:    corev1.LocalObjectReference{Name: "my-agent-secret"},
						ProjectConfigMapRef: corev1.LocalObjectReference{Name: testProjectCMName},
					},
				},
			},
			Clusters: []searchv1.ClusterSpec{{Name: ""}},
		},
		Status: searchv1.MongoDBSearchStatus{
			Version: "1.0.0",
		},
	}
	projectCM := newTestProjectConfigMap(testProjectCMName, testNamespace, testOMBaseURL)
	agentSecret := newTestAgentKeySecret("my-agent-secret", testNamespace)

	r, fakeClient := newMetricsForwarderReconciler(testDefaultImage, search, projectCM, agentSecret)
	reconcileMetricsForwarder(t, r, testNamespace, testSearchName)

	// Verify Deployment was created with the explicit agent secret
	dep := &appsv1.Deployment{}
	err := fakeClient.Get(context.Background(), types.NamespacedName{
		Namespace: testNamespace,
		Name:      search.MetricsForwarderDeploymentNameForCluster(0),
	}, dep)
	require.NoError(t, err)

	// Check that the agent-api-key volume uses the forwarder-owned replicated copy.
	found := false
	for _, vol := range dep.Spec.Template.Spec.Volumes {
		if vol.Name == "agent-api-key" && vol.Secret != nil {
			assert.Equal(t, search.MetricsForwarderAgentKeySecretNameForCluster(0), vol.Secret.SecretName)
			found = true
		}
	}
	assert.True(t, found, "expected agent-api-key volume with replicated copy secret")

	// The group id resolved from the agent key via the OM agent API (served here by the stub requester)
	// must be baked into the metrics forwarder ConfigMap, proving the external/explicit group-resolution path ran.
	cm := &corev1.ConfigMap{}
	err = fakeClient.Get(context.Background(), types.NamespacedName{
		Namespace: testNamespace,
		Name:      search.MetricsForwarderConfigMapNameForCluster(0),
	}, cm)
	require.NoError(t, err)
	assert.Contains(t, cm.Data["config.yaml"], testGroupID)

	// Status should be OK
	updatedSearch := getMongoDBSearch(t, fakeClient, testNamespace, testSearchName)
	require.NotNil(t, updatedSearch.Status.MetricsForwarder)
	assert.Equal(t, status.PhaseRunning, updatedSearch.Status.MetricsForwarder.Phase)
}

// TestReconcile_ShardedSource_ConfigMapUsesClusterIndex verifies that for a sharded source on a
// non-zero-index cluster, the rendered OTel config's shard-name extraction regex uses that cluster's
// index. A hardcoded index would match nothing on member clusters with index != 0, silently failing
// to attribute per-shard metrics in Ops Manager.
func TestReconcile_ShardedSource_ConfigMapUsesClusterIndex(t *testing.T) {
	const clusterIndex = 2
	search := &searchv1.MongoDBSearch{
		ObjectMeta: metav1.ObjectMeta{Name: testSearchName, Namespace: testNamespace},
		Spec: searchv1.MongoDBSearchSpec{
			Source: &searchv1.MongoDBSource{
				ExternalMongoDBSource: &searchv1.ExternalMongoDBSource{
					ShardedCluster: &searchv1.ExternalShardedClusterConfig{
						Router: searchv1.ExternalRouterConfig{Hosts: []string{"mongos.example.com:27017"}},
						Shards: []searchv1.ExternalShardConfig{
							{ShardName: "shard0", Hosts: []string{"shard0.example.com:27017"}},
						},
					},
				},
			},
			Observability: searchv1.ObservabilityConfig{
				MetricsForwarder: searchv1.MetricsForwarderConfig{
					Mode: searchv1.MetricsForwarderModeEnabled,
					OpsManager: &searchv1.MetricsForwarderOpsManagerConfig{
						AgentCredentials:    corev1.LocalObjectReference{Name: "my-agent-secret"},
						ProjectConfigMapRef: corev1.LocalObjectReference{Name: testProjectCMName},
					},
				},
			},
			Clusters: []searchv1.ClusterSpec{{Name: "", Index: new(int32(clusterIndex))}},
		},
		Status: searchv1.MongoDBSearchStatus{Version: "1.0.0"},
	}
	projectCM := newTestProjectConfigMap(testProjectCMName, testNamespace, testOMBaseURL)
	agentSecret := newTestAgentKeySecret("my-agent-secret", testNamespace)

	r, fakeClient := newMetricsForwarderReconciler(testDefaultImage, search, projectCM, agentSecret)
	reconcileMetricsForwarder(t, r, testNamespace, testSearchName)

	cm := &corev1.ConfigMap{}
	err := fakeClient.Get(context.Background(), types.NamespacedName{
		Namespace: testNamespace,
		Name:      search.MetricsForwarderConfigMapNameForCluster(clusterIndex),
	}, cm)
	require.NoError(t, err)

	assert.Contains(t, cm.Data["config.yaml"], fmt.Sprintf("%s-search-%d-(.+)-svc", testSearchName, clusterIndex),
		"shard.name regex must extract using the cluster index")
	assert.NotContains(t, cm.Data["config.yaml"], fmt.Sprintf("%s-search-0-(.+)-svc", testSearchName),
		"shard.name regex must not hardcode index 0 for a non-zero-index cluster")
}

func TestReconcile_ExternalSource_NoOpsManagerConfig_Invalid(t *testing.T) {
	search := &searchv1.MongoDBSearch{
		ObjectMeta: metav1.ObjectMeta{Name: testSearchName, Namespace: testNamespace},
		Spec: searchv1.MongoDBSearchSpec{
			Source: &searchv1.MongoDBSource{
				ExternalMongoDBSource: &searchv1.ExternalMongoDBSource{
					HostAndPorts: []string{"mongo.example.com:27017"},
				},
			},
			Observability: searchv1.ObservabilityConfig{
				MetricsForwarder: searchv1.MetricsForwarderConfig{
					Mode: searchv1.MetricsForwarderModeEnabled,
				},
			},
			Clusters: []searchv1.ClusterSpec{{Name: ""}},
		},
		Status: searchv1.MongoDBSearchStatus{
			Version: "1.0.0",
		},
	}

	r, fakeClient := newMetricsForwarderReconciler(testDefaultImage, search)
	reconcileMetricsForwarder(t, r, testNamespace, testSearchName)

	updatedSearch := getMongoDBSearch(t, fakeClient, testNamespace, testSearchName)
	require.NotNil(t, updatedSearch.Status.MetricsForwarder)
	assert.Equal(t, status.PhaseFailed, updatedSearch.Status.MetricsForwarder.Phase)
	assert.Contains(t, updatedSearch.Status.MetricsForwarder.Message, "opsManager")
}

func TestReconcile_AutoMode_InternalEnterprise_EnabledByDefault(t *testing.T) {
	mdb := newTestMongoDB(testMDBName, testNamespace, testProjectCMName, testGroupID)
	search := newTestMongoDBSearch(testSearchName, testNamespace, testMDBName)
	// No explicit metrics forwarder config - auto mode by default
	projectCM := newTestProjectConfigMap(testProjectCMName, testNamespace, testOMBaseURL)

	r, fakeClient := newMetricsForwarderReconciler(testDefaultImage, mdb, search, projectCM, newTestAgentKeySecret(testGroupID+"-group-secret", testNamespace))
	reconcileMetricsForwarder(t, r, testNamespace, testSearchName)

	// Should create the Deployment since auto mode with enterprise source enables it
	dep := &appsv1.Deployment{}
	err := fakeClient.Get(context.Background(), types.NamespacedName{
		Namespace: testNamespace,
		Name:      search.MetricsForwarderDeploymentNameForCluster(0),
	}, dep)
	require.NoError(t, err)

	updatedSearch := getMongoDBSearch(t, fakeClient, testNamespace, testSearchName)
	require.NotNil(t, updatedSearch.Status.MetricsForwarder)
	assert.Equal(t, status.PhaseRunning, updatedSearch.Status.MetricsForwarder.Phase)
}

func TestReconcile_ConfigMapHash_TriggersRollout(t *testing.T) {
	mdb := newTestMongoDB(testMDBName, testNamespace, testProjectCMName, testGroupID)
	search := newTestMongoDBSearch(testSearchName, testNamespace, testMDBName)
	projectCM := newTestProjectConfigMap(testProjectCMName, testNamespace, testOMBaseURL)

	r, fakeClient := newMetricsForwarderReconciler(testDefaultImage, mdb, search, projectCM, newTestAgentKeySecret(testGroupID+"-group-secret", testNamespace))
	reconcileMetricsForwarder(t, r, testNamespace, testSearchName)

	// Get the config hash annotation
	dep := &appsv1.Deployment{}
	err := fakeClient.Get(context.Background(), types.NamespacedName{
		Namespace: testNamespace,
		Name:      search.MetricsForwarderDeploymentNameForCluster(0),
	}, dep)
	require.NoError(t, err)

	hash1 := dep.Spec.Template.Annotations[metricsForwarderConfigHashAnnotation]
	assert.NotEmpty(t, hash1)

	// Reconcile again with same config - hash should remain the same
	reconcileMetricsForwarder(t, r, testNamespace, testSearchName)

	err = fakeClient.Get(context.Background(), types.NamespacedName{
		Namespace: testNamespace,
		Name:      search.MetricsForwarderDeploymentNameForCluster(0),
	}, dep)
	require.NoError(t, err)

	hash2 := dep.Spec.Template.Annotations[metricsForwarderConfigHashAnnotation]
	assert.Equal(t, hash1, hash2)
}

func TestReconcile_SourceNotFound_Pending(t *testing.T) {
	// MongoDBSearch references a MongoDB that doesn't exist
	search := newTestMongoDBSearch(testSearchName, testNamespace, "nonexistent-mdb")

	r, fakeClient := newMetricsForwarderReconciler(testDefaultImage, search)
	reconcileMetricsForwarder(t, r, testNamespace, testSearchName)

	updatedSearch := getMongoDBSearch(t, fakeClient, testNamespace, testSearchName)
	require.NotNil(t, updatedSearch.Status.MetricsForwarder)
	assert.Equal(t, status.PhasePending, updatedSearch.Status.MetricsForwarder.Phase)
}

func TestReconcile_WithCACert(t *testing.T) {
	mdb := newTestMongoDB(testMDBName, testNamespace, testProjectCMName, testGroupID)
	search := newTestMongoDBSearch(testSearchName, testNamespace, testMDBName)

	// Project ConfigMap with CA cert reference
	projectCM := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: testProjectCMName, Namespace: testNamespace},
		Data: map[string]string{
			util.OmBaseUrl:         testOMBaseURL,
			util.OmProjectName:     "test-project",
			util.OmOrgId:           "test-org-id",
			util.SSLMMSCAConfigMap: "my-ca-configmap",
			util.SSLRequireValidMMSServerCertificates: "true",
		},
	}
	caCM := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "my-ca-configmap", Namespace: testNamespace},
		Data:       map[string]string{util.CaCertMMS: "-----BEGIN CERTIFICATE-----\nfake\n-----END CERTIFICATE-----"},
	}

	r, fakeClient := newMetricsForwarderReconciler(testDefaultImage, mdb, search, projectCM, caCM, newTestAgentKeySecret(testGroupID+"-group-secret", testNamespace))
	reconcileMetricsForwarder(t, r, testNamespace, testSearchName)

	// Verify Deployment has the CA volume
	dep := &appsv1.Deployment{}
	err := fakeClient.Get(context.Background(), types.NamespacedName{
		Namespace: testNamespace,
		Name:      search.MetricsForwarderDeploymentNameForCluster(0),
	}, dep)
	require.NoError(t, err)

	foundCAVolume := false
	for _, vol := range dep.Spec.Template.Spec.Volumes {
		if vol.Name == metricsForwarderCACertVolumeName {
			assert.Equal(t, search.MetricsForwarderCACertConfigMapNameForCluster(0), vol.ConfigMap.Name)
			foundCAVolume = true
		}
	}
	assert.True(t, foundCAVolume, "expected mms-ca-cert volume to be present")

	var caCertMountPath string
	for _, vm := range dep.Spec.Template.Spec.Containers[0].VolumeMounts {
		if vm.Name == metricsForwarderCACertVolumeName {
			caCertMountPath = vm.MountPath
			break
		}
	}
	require.NotEmpty(t, caCertMountPath, "expected mms-ca-cert volume mount to be present")

	// Verify the collector ConfigMap has ca_file pointing to the mounted volume path.
	cm := &corev1.ConfigMap{}
	err = fakeClient.Get(context.Background(), types.NamespacedName{
		Namespace: testNamespace,
		Name:      search.MetricsForwarderConfigMapNameForCluster(0),
	}, cm)
	require.NoError(t, err)
	assert.Contains(t, cm.Data["config.yaml"], "ca_file: "+caCertMountPath+"/"+util.CaCertMMS,
		"expected exporters.otlp_http.tls.ca_file to point to the mounted CA cert volume")
}

func TestResolveFromEnterpriseSource(t *testing.T) {
	r := &MongoDBSearchMetricsForwarderReconciler{}

	t.Run("with project ID", func(t *testing.T) {
		mdb := newTestMongoDB(testMDBName, testNamespace, testProjectCMName, testGroupID)
		ctx, groupId, st := r.resolveFromEnterpriseSource(mdb)
		assert.True(t, st.IsOK())
		assert.Equal(t, testGroupID, groupId)
		assert.Equal(t, testProjectCMName, ctx.projectConfigMapRef.Name)
		assert.Equal(t, testGroupID+"-group-secret", ctx.agentApiKeySecret.Name)
	})

	t.Run("without project ID", func(t *testing.T) {
		mdb := newTestMongoDB(testMDBName, testNamespace, testProjectCMName, "")
		_, _, st := r.resolveFromEnterpriseSource(mdb)
		assert.False(t, st.IsOK())
	})
}

func TestResolveFromExplicitProjectConfig(t *testing.T) {
	r := &MongoDBSearchMetricsForwarderReconciler{}

	t.Run("with valid config", func(t *testing.T) {
		search := &searchv1.MongoDBSearch{
			Spec: searchv1.MongoDBSearchSpec{
				Observability: searchv1.ObservabilityConfig{
					MetricsForwarder: searchv1.MetricsForwarderConfig{
						OpsManager: &searchv1.MetricsForwarderOpsManagerConfig{
							AgentCredentials:    corev1.LocalObjectReference{Name: "my-secret"},
							ProjectConfigMapRef: corev1.LocalObjectReference{Name: "my-cm"},
						},
					},
				},
			},
		}
		ctx, st := r.resolveFromExplicitProjectConfig(search)
		assert.True(t, st.IsOK())
		assert.Equal(t, "my-cm", ctx.projectConfigMapRef.Name)
		assert.Equal(t, "my-secret", ctx.agentApiKeySecret.Name)
	})

	t.Run("nil metricsForwarder", func(t *testing.T) {
		search := &searchv1.MongoDBSearch{}
		_, st := r.resolveFromExplicitProjectConfig(search)
		assert.False(t, st.IsOK())
	})

	t.Run("nil opsManager", func(t *testing.T) {
		search := &searchv1.MongoDBSearch{
			Spec: searchv1.MongoDBSearchSpec{
				Observability: searchv1.ObservabilityConfig{
					MetricsForwarder: searchv1.MetricsForwarderConfig{},
				},
			},
		}
		_, st := r.resolveFromExplicitProjectConfig(search)
		assert.False(t, st.IsOK())
	})
}

func TestComputeDeletedMongotPods(t *testing.T) {
	search := newTestMongoDBSearch(testSearchName, testNamespace, testMDBName)

	tests := []struct {
		name     string
		previous clusterTopologyState
		current  clusterTopologyState
		expected []string
	}{
		{
			name:     "unchanged non-sharded topology is a no-op",
			previous: clusterTopologyState{Replicas: 3},
			current:  clusterTopologyState{Replicas: 3},
			expected: nil,
		},
		{
			name:     "non-sharded scale-down deletes trailing pods",
			previous: clusterTopologyState{Replicas: 3},
			current:  clusterTopologyState{Replicas: 1},
			expected: []string{"my-search-search-0-1", "my-search-search-0-2"},
		},
		{
			name:     "non-sharded scale-up deletes nothing",
			previous: clusterTopologyState{Replicas: 1},
			current:  clusterTopologyState{Replicas: 3},
			expected: nil,
		},
		{
			name:     "removed shard deletes all of its pods",
			previous: clusterTopologyState{ShardReplicas: map[string]int{"shard0": 2, "shard1": 2}},
			current:  clusterTopologyState{ShardReplicas: map[string]int{"shard0": 2}},
			expected: []string{"my-search-search-0-shard1-0", "my-search-search-0-shard1-1"},
		},
		{
			name:     "per-shard scale-down deletes trailing pods of surviving shard",
			previous: clusterTopologyState{ShardReplicas: map[string]int{"shard0": 3, "shard1": 3}},
			current:  clusterTopologyState{ShardReplicas: map[string]int{"shard0": 3, "shard1": 1}},
			expected: []string{"my-search-search-0-shard1-1", "my-search-search-0-shard1-2"},
		},
		{
			name:     "removed shard and per-shard scale-down combined",
			previous: clusterTopologyState{ShardReplicas: map[string]int{"shard0": 2, "shard1": 2}},
			current:  clusterTopologyState{ShardReplicas: map[string]int{"shard0": 1}},
			expected: []string{"my-search-search-0-shard0-1", "my-search-search-0-shard1-0", "my-search-search-0-shard1-1"},
		},
		{
			name:     "unchanged sharded topology is a no-op",
			previous: clusterTopologyState{ShardReplicas: map[string]int{"shard0": 2, "shard1": 2}},
			current:  clusterTopologyState{ShardReplicas: map[string]int{"shard0": 2, "shard1": 2}},
			expected: nil,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := computeDeletedMongotPods(search, 0, tc.previous, tc.current)
			assert.ElementsMatch(t, tc.expected, got)
		})
	}
}

// recordingOMAgentRequester captures the last agent-auth request and returns a canned response.
type recordingOMAgentRequester struct {
	resp      []byte
	err       error
	called    int
	gotMethod string
	gotPath   string
	gotAuth   string
	gotBody   any
}

func (r *recordingOMAgentRequester) RequestWithAgentAuth(_ context.Context, _ mdbv1.ProjectConfig, method, path, authHeader string, body any) ([]byte, error) {
	r.called++
	r.gotMethod, r.gotPath, r.gotAuth, r.gotBody = method, path, authHeader, body
	return r.resp, r.err
}

func (r *recordingOMAgentRequester) GetOMVersion(_ context.Context, _ mdbv1.ProjectConfig) (versionutil.OpsManagerVersion, error) {
	// recordingOMAgentRequester is used only for host-deletion tests; return a supported version.
	return versionutil.OpsManagerVersion{VersionString: versionutil.MinOTLPMetricsOpsManagerVersion}, nil
}

func TestCleanupRemovedMongotPods(t *testing.T) {
	const groupID = "grp-123"
	const agentSecretName = "agent-key-secret"
	podNames := []string{"my-search-search-0", "my-search-search-1"}

	wantHostIDs := []string{
		mongotHostID(groupID, testNamespace, podNames[0]),
		mongotHostID(groupID, testNamespace, podNames[1]),
	}

	// marshalResults builds a delete-hosts response body pairing each host id with the given status.
	marshalResults := func(statuses ...string) []byte {
		results := make([]deleteHostResult, len(statuses))
		for i, s := range statuses {
			results[i] = deleteHostResult{HostId: wantHostIDs[i], Status: s}
		}
		b, err := json.Marshal(deleteHostsResponse{Results: results})
		require.NoError(t, err)
		return b
	}

	tests := []struct {
		name        string
		resp        []byte
		respErr     error
		wantErr     string // substring; empty means no error expected
		wantHostIDs []string
	}{
		{
			name:        "all hosts deleted",
			resp:        marshalResults("DELETED", "DELETED"),
			wantHostIDs: wantHostIDs,
		},
		{
			name: "not found is treated as success",
			resp: marshalResults("NOT_FOUND", "DELETED"),
		},
		{
			name: "automation-managed host is skipped without error",
			resp: marshalResults("SKIPPED_MANAGED", "DELETED"),
		},
		{
			name:    "error status fails with the host id",
			resp:    marshalResults("ERROR", "DELETED"),
			wantErr: wantHostIDs[0],
		},
		{
			name:    "unexpected status fails",
			resp:    marshalResults("WAT", "DELETED"),
			wantErr: wantHostIDs[0],
		},
		{
			name:    "requester error is wrapped",
			respErr: fmt.Errorf("boom"),
			wantErr: "failed to call delete hosts API",
		},
		{
			name:    "malformed response body fails to parse",
			resp:    []byte("{not json"),
			wantErr: "failed to parse delete hosts API response",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			search := newTestMongoDBSearch(testSearchName, testNamespace, testMDBName)
			agentSecret := newTestAgentKeySecret(agentSecretName, testNamespace)
			r, _ := newMetricsForwarderReconciler(testDefaultImage, search, agentSecret)
			rec := &recordingOMAgentRequester{resp: tc.resp, err: tc.respErr}
			r.omRequester = rec

			err := r.cleanupRemovedMongotPods(context.Background(), search, podNames, groupID,
				mdbv1.ProjectConfig{BaseURL: testOMBaseURL}, agentSecretName, zap.NewNop().Sugar())

			if tc.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErr)
			} else {
				require.NoError(t, err)
			}

			// The request is always a POST to the group-scoped delete endpoint carrying the computed host ids.
			require.Equal(t, 1, rec.called)
			assert.Equal(t, "POST", rec.gotMethod)
			assert.Equal(t, fmt.Sprintf("/agents/api/hosts/%s/v1/delete", groupID), rec.gotPath)
			require.IsType(t, deleteHostsRequest{}, rec.gotBody)
			assert.ElementsMatch(t, wantHostIDs, rec.gotBody.(deleteHostsRequest).HostIds)
		})
	}
}

func TestCleanupRemovedMongotPods_NoPodsSkipsRequest(t *testing.T) {
	search := newTestMongoDBSearch(testSearchName, testNamespace, testMDBName)
	agentSecret := newTestAgentKeySecret("agent-key-secret", testNamespace)
	r, _ := newMetricsForwarderReconciler(testDefaultImage, search, agentSecret)
	rec := &recordingOMAgentRequester{}
	r.omRequester = rec

	err := r.cleanupRemovedMongotPods(context.Background(), search, nil, "grp-123",
		mdbv1.ProjectConfig{BaseURL: testOMBaseURL}, "agent-key-secret", zap.NewNop().Sugar())

	require.NoError(t, err)
	assert.Equal(t, 0, rec.called, "no hosts to delete should not call Ops Manager")
}

// newTestMongoDBSearchWithExplicitOpsManager builds a MongoDBSearch that explicitly sets
// .spec.observability.metricsForwarder.opsManager (pointing to the given project CM and credentials).
// Mode is set to Auto so the Reconcile switch does not fall through to the default/invalid branch.
func newTestMongoDBSearchWithExplicitOpsManager(name, namespace, mdbName, projectCMName, agentCredsName string) *searchv1.MongoDBSearch {
	s := newTestMongoDBSearch(name, namespace, mdbName)
	s.Spec.Observability = searchv1.ObservabilityConfig{
		MetricsForwarder: searchv1.MetricsForwarderConfig{
			Mode: searchv1.MetricsForwarderModeAuto,
			OpsManager: &searchv1.MetricsForwarderOpsManagerConfig{
				ProjectConfigMapRef: corev1.LocalObjectReference{Name: projectCMName},
				AgentCredentials:    corev1.LocalObjectReference{Name: agentCredsName},
			},
		},
	}
	return s
}

// newTestMongoDBSearchExternal builds a MongoDBSearch with an external (non-MCK-managed) MongoDB source
// and an explicit .spec.observability.metricsForwarder.opsManager.
// Mode is set to Auto so the Reconcile switch does not fall through to the default/invalid branch.
func newTestMongoDBSearchExternal(name, namespace, projectCMName, agentCredsName string) *searchv1.MongoDBSearch {
	s := &searchv1.MongoDBSearch{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: searchv1.MongoDBSearchSpec{
			Source: &searchv1.MongoDBSource{
				ExternalMongoDBSource: &searchv1.ExternalMongoDBSource{
					HostAndPorts: []string{"mongodb.example.com:27017"},
				},
			},
			Observability: searchv1.ObservabilityConfig{
				MetricsForwarder: searchv1.MetricsForwarderConfig{
					Mode: searchv1.MetricsForwarderModeAuto,
					OpsManager: &searchv1.MetricsForwarderOpsManagerConfig{
						ProjectConfigMapRef: corev1.LocalObjectReference{Name: projectCMName},
						AgentCredentials:    corev1.LocalObjectReference{Name: agentCredsName},
					},
				},
			},
			Clusters: []searchv1.ClusterSpec{{Name: ""}},
		},
		Status: searchv1.MongoDBSearchStatus{Version: "1.0.0"},
	}
	return s
}

// TestMetricsForwarder_OMVersionTooOld_ImplicitConnection: the connection is inferred from the
// underlying MongoDB resource (no explicit .opsManager override). When OM is too old the forwarder
// must report Unsupported and not deploy any resources.
func TestMetricsForwarder_OMVersionTooOld_ImplicitConnection(t *testing.T) {
	mdb := newTestMongoDB(testMDBName, testNamespace, testProjectCMName, testGroupID)
	search := newTestMongoDBSearch(testSearchName, testNamespace, testMDBName)
	projectCM := newTestProjectConfigMap(testProjectCMName, testNamespace, testOMBaseURL)

	r, fakeClient := newMetricsForwarderReconciler(testDefaultImage, mdb, search, projectCM, newTestAgentKeySecret(testGroupID+"-group-secret", testNamespace))
	r.omRequester = newStubOMAgentRequesterWithVersion(testGroupID, versionutil.OpsManagerVersion{VersionString: "8.0.0"})

	reconcileMetricsForwarder(t, r, testNamespace, testSearchName)

	updatedSearch := getMongoDBSearch(t, fakeClient, testNamespace, testSearchName)
	require.NotNil(t, updatedSearch.Status.MetricsForwarder)
	assert.Equal(t, status.PhaseUnsupported, updatedSearch.Status.MetricsForwarder.Phase)
	assert.Contains(t, updatedSearch.Status.MetricsForwarder.Message, versionutil.MinOTLPMetricsOpsManagerVersion)

	// No Deployment must exist.
	dep := &appsv1.Deployment{}
	err := fakeClient.Get(context.Background(), types.NamespacedName{Namespace: testNamespace, Name: search.MetricsForwarderDeploymentNameForCluster(0)}, dep)
	assert.True(t, apierrors.IsNotFound(err), "deployment should not be created for unsupported OM version")
}

// TestMetricsForwarder_OMVersionTooOld_ExplicitConnection: the user explicitly set .opsManager.
// When OM is too old the forwarder must report Failed (stronger signal) and not deploy resources.
func TestMetricsForwarder_OMVersionTooOld_ExplicitConnection(t *testing.T) {
	const agentCredsName = "my-agent-creds"
	mdb := newTestMongoDB(testMDBName, testNamespace, testProjectCMName, testGroupID)
	search := newTestMongoDBSearchWithExplicitOpsManager(testSearchName, testNamespace, testMDBName, testProjectCMName, agentCredsName)
	projectCM := newTestProjectConfigMap(testProjectCMName, testNamespace, testOMBaseURL)
	agentSecret := newTestAgentKeySecret(agentCredsName, testNamespace)

	r, fakeClient := newMetricsForwarderReconciler(testDefaultImage, mdb, search, projectCM, agentSecret)
	r.omRequester = newStubOMAgentRequesterWithVersion(testGroupID, versionutil.OpsManagerVersion{VersionString: "8.0.0"})

	reconcileMetricsForwarder(t, r, testNamespace, testSearchName)

	updatedSearch := getMongoDBSearch(t, fakeClient, testNamespace, testSearchName)
	require.NotNil(t, updatedSearch.Status.MetricsForwarder)
	assert.Equal(t, status.PhaseFailed, updatedSearch.Status.MetricsForwarder.Phase)
	assert.Contains(t, updatedSearch.Status.MetricsForwarder.Message, versionutil.MinOTLPMetricsOpsManagerVersion)

	dep := &appsv1.Deployment{}
	err := fakeClient.Get(context.Background(), types.NamespacedName{Namespace: testNamespace, Name: search.MetricsForwarderDeploymentNameForCluster(0)}, dep)
	assert.True(t, apierrors.IsNotFound(err), "deployment should not be created for unsupported OM version")
}

// TestMetricsForwarder_ExternalSource_OMVersionTooOld: external sources always use the explicit path.
// When OM is too old the forwarder must report Failed.
func TestMetricsForwarder_ExternalSource_OMVersionTooOld(t *testing.T) {
	const agentCredsName = "my-agent-creds"
	search := newTestMongoDBSearchExternal(testSearchName, testNamespace, testProjectCMName, agentCredsName)
	projectCM := newTestProjectConfigMap(testProjectCMName, testNamespace, testOMBaseURL)
	agentSecret := newTestAgentKeySecret(agentCredsName, testNamespace)

	r, fakeClient := newMetricsForwarderReconciler(testDefaultImage, search, projectCM, agentSecret)
	r.omRequester = newStubOMAgentRequesterWithVersion(testGroupID, versionutil.OpsManagerVersion{VersionString: "8.0.0"})

	reconcileMetricsForwarder(t, r, testNamespace, testSearchName)

	updatedSearch := getMongoDBSearch(t, fakeClient, testNamespace, testSearchName)
	require.NotNil(t, updatedSearch.Status.MetricsForwarder)
	assert.Equal(t, status.PhaseFailed, updatedSearch.Status.MetricsForwarder.Phase)
	assert.Contains(t, updatedSearch.Status.MetricsForwarder.Message, versionutil.MinOTLPMetricsOpsManagerVersion)
}

// TestMetricsForwarder_CloudManager_ImplicitConnection: implicit connection pointing at Cloud Manager.
// The metrics forwarding endpoint is only available on self-hosted OM; the check reports Unsupported.
func TestMetricsForwarder_CloudManager_ImplicitConnection(t *testing.T) {
	mdb := newTestMongoDB(testMDBName, testNamespace, testProjectCMName, testGroupID)
	search := newTestMongoDBSearch(testSearchName, testNamespace, testMDBName)
	projectCM := newTestProjectConfigMap(testProjectCMName, testNamespace, testOMBaseURL)

	r, fakeClient := newMetricsForwarderReconciler(testDefaultImage, mdb, search, projectCM, newTestAgentKeySecret(testGroupID+"-group-secret", testNamespace))
	r.omRequester = newStubOMAgentRequesterWithVersion(testGroupID, versionutil.OpsManagerVersion{VersionString: "v20240101"})

	reconcileMetricsForwarder(t, r, testNamespace, testSearchName)

	updatedSearch := getMongoDBSearch(t, fakeClient, testNamespace, testSearchName)
	require.NotNil(t, updatedSearch.Status.MetricsForwarder)
	assert.Equal(t, status.PhaseUnsupported, updatedSearch.Status.MetricsForwarder.Phase)
	assert.Contains(t, updatedSearch.Status.MetricsForwarder.Message, "Cloud Manager")

	dep := &appsv1.Deployment{}
	err := fakeClient.Get(context.Background(), types.NamespacedName{Namespace: testNamespace, Name: search.MetricsForwarderDeploymentNameForCluster(0)}, dep)
	assert.True(t, apierrors.IsNotFound(err), "deployment should not be created when OM is Cloud Manager")
}

// TestMetricsForwarder_CloudManager_ExplicitConnection: user explicitly configured an OM connection
// that resolves to Cloud Manager. The metrics forwarding endpoint is unavailable on Cloud Manager,
// so the forwarder reports Failed (strong signal — user explicitly configured it).
func TestMetricsForwarder_CloudManager_ExplicitConnection(t *testing.T) {
	const agentCredsName = "my-agent-creds"
	mdb := newTestMongoDB(testMDBName, testNamespace, testProjectCMName, testGroupID)
	search := newTestMongoDBSearchWithExplicitOpsManager(testSearchName, testNamespace, testMDBName, testProjectCMName, agentCredsName)
	projectCM := newTestProjectConfigMap(testProjectCMName, testNamespace, testOMBaseURL)
	agentSecret := newTestAgentKeySecret(agentCredsName, testNamespace)

	r, fakeClient := newMetricsForwarderReconciler(testDefaultImage, mdb, search, projectCM, agentSecret)
	r.omRequester = newStubOMAgentRequesterWithVersion(testGroupID, versionutil.OpsManagerVersion{VersionString: "v20240101"})

	reconcileMetricsForwarder(t, r, testNamespace, testSearchName)

	updatedSearch := getMongoDBSearch(t, fakeClient, testNamespace, testSearchName)
	require.NotNil(t, updatedSearch.Status.MetricsForwarder)
	assert.Equal(t, status.PhaseFailed, updatedSearch.Status.MetricsForwarder.Phase)
	assert.Contains(t, updatedSearch.Status.MetricsForwarder.Message, "Cloud Manager")

	dep := &appsv1.Deployment{}
	err := fakeClient.Get(context.Background(), types.NamespacedName{Namespace: testNamespace, Name: search.MetricsForwarderDeploymentNameForCluster(0)}, dep)
	assert.True(t, apierrors.IsNotFound(err), "deployment should not be created for Cloud Manager explicit connection")
}

// TestMetricsForwarder_OMVersionSupported: OM at exactly the minimum version proceeds normally.
func TestMetricsForwarder_OMVersionSupported(t *testing.T) {
	mdb := newTestMongoDB(testMDBName, testNamespace, testProjectCMName, testGroupID)
	search := newTestMongoDBSearch(testSearchName, testNamespace, testMDBName)
	projectCM := newTestProjectConfigMap(testProjectCMName, testNamespace, testOMBaseURL)
	agentKeySecret := newTestAgentKeySecret(testGroupID+"-group-secret", testNamespace)

	r, fakeClient := newMetricsForwarderReconciler(testDefaultImage, mdb, search, projectCM, agentKeySecret)
	// Default stub already returns 8.0.25; being explicit here for clarity.
	r.omRequester = newStubOMAgentRequesterWithVersion(testGroupID, versionutil.OpsManagerVersion{VersionString: versionutil.MinOTLPMetricsOpsManagerVersion})

	reconcileMetricsForwarder(t, r, testNamespace, testSearchName)

	dep := &appsv1.Deployment{}
	require.NoError(t, fakeClient.Get(context.Background(), types.NamespacedName{Namespace: testNamespace, Name: search.MetricsForwarderDeploymentNameForCluster(0)}, dep))

	updatedSearch := getMongoDBSearch(t, fakeClient, testNamespace, testSearchName)
	require.NotNil(t, updatedSearch.Status.MetricsForwarder)
	assert.Equal(t, status.PhaseRunning, updatedSearch.Status.MetricsForwarder.Phase)
}

// TestMetricsForwarder_OMVersionFetchError_Pending: when OM is unreachable the reconciler must
// report Pending and not deploy any resources, so it retries once OM is available.
func TestMetricsForwarder_OMVersionFetchError_Pending(t *testing.T) {
	mdb := newTestMongoDB(testMDBName, testNamespace, testProjectCMName, testGroupID)
	search := newTestMongoDBSearch(testSearchName, testNamespace, testMDBName)
	projectCM := newTestProjectConfigMap(testProjectCMName, testNamespace, testOMBaseURL)

	r, fakeClient := newMetricsForwarderReconciler(testDefaultImage, mdb, search, projectCM, newTestAgentKeySecret(testGroupID+"-group-secret", testNamespace))
	stub := newStubOMAgentRequester(testGroupID)
	stub.getOMVersionFn = func(_ mdbv1.ProjectConfig) (versionutil.OpsManagerVersion, error) {
		return versionutil.OpsManagerVersion{}, fmt.Errorf("connection refused")
	}
	r.omRequester = stub

	reconcileMetricsForwarder(t, r, testNamespace, testSearchName)

	updatedSearch := getMongoDBSearch(t, fakeClient, testNamespace, testSearchName)
	require.NotNil(t, updatedSearch.Status.MetricsForwarder)
	assert.Equal(t, status.PhasePending, updatedSearch.Status.MetricsForwarder.Phase)
	assert.Contains(t, updatedSearch.Status.MetricsForwarder.Message, "Checking Ops Manager version compatibility")

	dep := &appsv1.Deployment{}
	err := fakeClient.Get(context.Background(), types.NamespacedName{Namespace: testNamespace, Name: search.MetricsForwarderDeploymentNameForCluster(0)}, dep)
	assert.True(t, apierrors.IsNotFound(err), "deployment should not be created while OM version check is pending")
}

// TestMetricsForwarder_OMVersionUnknown_Unsupported: an empty/unknown version string reports
// Unsupported because we cannot confirm the endpoint is available.
func TestMetricsForwarder_OMVersionUnknown_Unsupported(t *testing.T) {
	mdb := newTestMongoDB(testMDBName, testNamespace, testProjectCMName, testGroupID)
	search := newTestMongoDBSearch(testSearchName, testNamespace, testMDBName)
	projectCM := newTestProjectConfigMap(testProjectCMName, testNamespace, testOMBaseURL)

	r, fakeClient := newMetricsForwarderReconciler(testDefaultImage, mdb, search, projectCM, newTestAgentKeySecret(testGroupID+"-group-secret", testNamespace))
	r.omRequester = newStubOMAgentRequesterWithVersion(testGroupID, versionutil.OpsManagerVersion{VersionString: ""})

	reconcileMetricsForwarder(t, r, testNamespace, testSearchName)

	updatedSearch := getMongoDBSearch(t, fakeClient, testNamespace, testSearchName)
	require.NotNil(t, updatedSearch.Status.MetricsForwarder)
	assert.Equal(t, status.PhaseUnsupported, updatedSearch.Status.MetricsForwarder.Phase)
	assert.Contains(t, updatedSearch.Status.MetricsForwarder.Message, "Could not determine Ops Manager version")

	dep := &appsv1.Deployment{}
	err := fakeClient.Get(context.Background(), types.NamespacedName{Namespace: testNamespace, Name: search.MetricsForwarderDeploymentNameForCluster(0)}, dep)
	assert.True(t, apierrors.IsNotFound(err), "deployment should not be created when OM version is unknown")
}

// TestMetricsForwarder_OMVersionSemverParseError_Unsupported: unparseable version + implicit connection
// reports Unsupported.
func TestMetricsForwarder_OMVersionSemverParseError_Unsupported(t *testing.T) {
	mdb := newTestMongoDB(testMDBName, testNamespace, testProjectCMName, testGroupID)
	search := newTestMongoDBSearch(testSearchName, testNamespace, testMDBName)
	projectCM := newTestProjectConfigMap(testProjectCMName, testNamespace, testOMBaseURL)

	r, fakeClient := newMetricsForwarderReconciler(testDefaultImage, mdb, search, projectCM, newTestAgentKeySecret(testGroupID+"-group-secret", testNamespace))
	// "a.b.c" has three dot-segments so OpsManagerVersion.Semver() attempts semver.Make("a.b.c"),
	// which fails because the components are non-numeric.
	r.omRequester = newStubOMAgentRequesterWithVersion(testGroupID, versionutil.OpsManagerVersion{VersionString: "a.b.c"})

	reconcileMetricsForwarder(t, r, testNamespace, testSearchName)

	updatedSearch := getMongoDBSearch(t, fakeClient, testNamespace, testSearchName)
	require.NotNil(t, updatedSearch.Status.MetricsForwarder)
	assert.Equal(t, status.PhaseUnsupported, updatedSearch.Status.MetricsForwarder.Phase)
	assert.Contains(t, updatedSearch.Status.MetricsForwarder.Message, "Could not determine Ops Manager version")

	dep := &appsv1.Deployment{}
	err := fakeClient.Get(context.Background(), types.NamespacedName{Namespace: testNamespace, Name: search.MetricsForwarderDeploymentNameForCluster(0)}, dep)
	assert.True(t, apierrors.IsNotFound(err), "deployment should not be created when OM version cannot be parsed")
}

// TestMetricsForwarder_OMVersionUnknown_ExplicitConnection_Failed: unknown version + explicit connection
// reports Failed (user explicitly configured .opsManager, so a stronger signal is warranted).
func TestMetricsForwarder_OMVersionUnknown_ExplicitConnection_Failed(t *testing.T) {
	const agentCredsName = "my-agent-creds"
	mdb := newTestMongoDB(testMDBName, testNamespace, testProjectCMName, testGroupID)
	search := newTestMongoDBSearchWithExplicitOpsManager(testSearchName, testNamespace, testMDBName, testProjectCMName, agentCredsName)
	projectCM := newTestProjectConfigMap(testProjectCMName, testNamespace, testOMBaseURL)
	agentSecret := newTestAgentKeySecret(agentCredsName, testNamespace)

	r, fakeClient := newMetricsForwarderReconciler(testDefaultImage, mdb, search, projectCM, agentSecret)
	r.omRequester = newStubOMAgentRequesterWithVersion(testGroupID, versionutil.OpsManagerVersion{VersionString: ""})

	reconcileMetricsForwarder(t, r, testNamespace, testSearchName)

	updatedSearch := getMongoDBSearch(t, fakeClient, testNamespace, testSearchName)
	require.NotNil(t, updatedSearch.Status.MetricsForwarder)
	assert.Equal(t, status.PhaseFailed, updatedSearch.Status.MetricsForwarder.Phase)
	assert.Contains(t, updatedSearch.Status.MetricsForwarder.Message, "Could not determine Ops Manager version")

	dep := &appsv1.Deployment{}
	err := fakeClient.Get(context.Background(), types.NamespacedName{Namespace: testNamespace, Name: search.MetricsForwarderDeploymentNameForCluster(0)}, dep)
	assert.True(t, apierrors.IsNotFound(err), "deployment should not be created when OM version is unknown")
}

// TestMetricsForwarder_OMVersionSemverParseError_ExplicitConnection_Failed: unparseable version +
// explicit connection reports Failed.
func TestMetricsForwarder_OMVersionSemverParseError_ExplicitConnection_Failed(t *testing.T) {
	const agentCredsName = "my-agent-creds"
	mdb := newTestMongoDB(testMDBName, testNamespace, testProjectCMName, testGroupID)
	search := newTestMongoDBSearchWithExplicitOpsManager(testSearchName, testNamespace, testMDBName, testProjectCMName, agentCredsName)
	projectCM := newTestProjectConfigMap(testProjectCMName, testNamespace, testOMBaseURL)
	agentSecret := newTestAgentKeySecret(agentCredsName, testNamespace)

	r, fakeClient := newMetricsForwarderReconciler(testDefaultImage, mdb, search, projectCM, agentSecret)
	r.omRequester = newStubOMAgentRequesterWithVersion(testGroupID, versionutil.OpsManagerVersion{VersionString: "a.b.c"})

	reconcileMetricsForwarder(t, r, testNamespace, testSearchName)

	updatedSearch := getMongoDBSearch(t, fakeClient, testNamespace, testSearchName)
	require.NotNil(t, updatedSearch.Status.MetricsForwarder)
	assert.Equal(t, status.PhaseFailed, updatedSearch.Status.MetricsForwarder.Phase)
	assert.Contains(t, updatedSearch.Status.MetricsForwarder.Message, "Could not determine Ops Manager version")

	dep := &appsv1.Deployment{}
	err := fakeClient.Get(context.Background(), types.NamespacedName{Namespace: testNamespace, Name: search.MetricsForwarderDeploymentNameForCluster(0)}, dep)
	assert.True(t, apierrors.IsNotFound(err), "deployment should not be created when OM version cannot be parsed")
}

func TestReconcileCore_StateWriteFailurePreventsDeploymentCreation(t *testing.T) {
	mdb := newTestMongoDB(testMDBName, testNamespace, testProjectCMName, testGroupID)
	search := newTestMongoDBSearch(testSearchName, testNamespace, testMDBName)
	projectCM := newTestProjectConfigMap(testProjectCMName, testNamespace, testOMBaseURL)
	agentKeySecret := newTestAgentKeySecret(testGroupID+"-group-secret", testNamespace)
	r, fakeClient := newMetricsForwarderReconciler(testDefaultImage, mdb, search, projectCM, agentKeySecret)

	fakeClientWithWatch, ok := fakeClient.(client.WithWatch)
	require.True(t, ok)
	stateCMName := fmt.Sprintf("%s-metrics-forwarder-state", search.Name)
	injectedErr := fmt.Errorf("injected topology state write failure")
	interceptedClient := kubernetesClient.NewClient(interceptor.NewClient(fakeClientWithWatch, interceptor.Funcs{
		Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if cm, ok := obj.(*corev1.ConfigMap); ok && cm.Name == stateCMName {
				return injectedErr
			}
			return cl.Create(ctx, obj, opts...)
		},
	}))
	r.kubeClient = interceptedClient
	currentSearch := getMongoDBSearch(t, fakeClient, testNamespace, testSearchName)

	st := r.reconcileCore(context.Background(), currentSearch, zap.NewNop().Sugar())

	require.False(t, st.IsOK())
	assert.Contains(t, searchcontroller.MessageFromStatus(st), injectedErr.Error())
	dep := &appsv1.Deployment{}
	err := fakeClient.Get(context.Background(), types.NamespacedName{
		Namespace: testNamespace,
		Name:      search.MetricsForwarderDeploymentNameForCluster(0),
	}, dep)
	assert.True(t, apierrors.IsNotFound(err), "forwarder Deployment must not start before topology state is durable")
}

// callReconcileTopologyState invokes reconcileTopologyState directly against the
// single-cluster (clusterName=="", clusterIndex=0) work item, bypassing the full
// Reconcile path so each test targets one state-machine transition.
func callReconcileTopologyState(t *testing.T, r *MongoDBSearchMetricsForwarderReconciler, search *searchv1.MongoDBSearch, shardNames []string, agentSecretName string) (bool, error) {
	t.Helper()
	projectConfig := mdbv1.ProjectConfig{BaseURL: testOMBaseURL}
	w := clusterWorkItem{ClusterName: "", ClusterIndex: 0, Client: r.kubeClient}
	return r.reconcileTopologyState(context.Background(), search, shardNames, testGroupID, projectConfig, agentSecretName, w, zap.NewNop().Sugar())
}

// newTestMongoDBSearchWithReplicas creates a MongoDBSearch with an explicit replica count on the
// single (clusterName=="") cluster.
func newTestMongoDBSearchWithReplicas(name, namespace, mdbName string, replicas int32) *searchv1.MongoDBSearch {
	s := newTestMongoDBSearch(name, namespace, mdbName)
	s.Spec.Clusters = []searchv1.ClusterSpec{{Name: "", Replicas: &replicas}}
	return s
}

// TestReconcileTopologyState_FirstReconcile_RecordsCurrentReplicas verifies that the first call
// records the current replica count in the state ConfigMap and returns pending=false. The
// pre-existing ConfigMap carries nil Data (as after a hand-edit): it must read as fresh state
// and must not panic the state write.
func TestReconcileTopologyState_FirstReconcile_RecordsCurrentReplicas(t *testing.T) {
	search := newTestMongoDBSearchWithReplicas(testSearchName, testNamespace, testMDBName, 2)
	agentSecret := newTestAgentKeySecret("agent-key-secret", testNamespace)
	emptyStateCM := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
		Name:      fmt.Sprintf("%s-metrics-forwarder-state", search.Name),
		Namespace: testNamespace,
	}}
	r, fakeClient := newMetricsForwarderReconciler(testDefaultImage, search, agentSecret, emptyStateCM)

	var deletedHostIDs []string
	r.omRequester = recordingDeleteHostsRequester(&deletedHostIDs)

	pending, err := callReconcileTopologyState(t, r, search, nil, "agent-key-secret")
	require.NoError(t, err)
	assert.False(t, pending, "no pending deletions on first reconcile")
	assert.Empty(t, deletedHostIDs, "no hosts to deregister on first reconcile")

	state := getFullTopologyState(t, fakeClient, search).Clusters[""]
	assert.Equal(t, 2, state.Replicas)
	assert.Empty(t, state.PendingHostDeletions)
	assert.Empty(t, state.HostDeletionReadyAfter)
}

// TestReconcileTopologyState_StableTopology_NoAction verifies that a reconcile with no topology
// change records the same replica count and neither deregisters any host nor returns pending.
func TestReconcileTopologyState_StableTopology_NoAction(t *testing.T) {
	search := newTestMongoDBSearchWithReplicas(testSearchName, testNamespace, testMDBName, 3)
	stateCM := newTestTopologyStateConfigMap(t, search, clusterTopologyState{Replicas: 3})
	agentSecret := newTestAgentKeySecret("agent-key-secret", testNamespace)
	r, fakeClient := newMetricsForwarderReconciler(testDefaultImage, search, agentSecret, stateCM)

	var deletedHostIDs []string
	r.omRequester = recordingDeleteHostsRequester(&deletedHostIDs)

	pending, err := callReconcileTopologyState(t, r, search, nil, "agent-key-secret")
	require.NoError(t, err)
	assert.False(t, pending)
	assert.Empty(t, deletedHostIDs)

	state := getFullTopologyState(t, fakeClient, search).Clusters[""]
	assert.Equal(t, 3, state.Replicas)
	assert.Empty(t, state.PendingHostDeletions)
	assert.Empty(t, state.HostDeletionReadyAfter)
}

// TestReconcileTopologyState_ScaleDown_PodGone_EntersDeferralWindow verifies that a newly
// detected removed pod that is already gone (NotFound, no DeletionTimestamp) enters the
// HostDeletionReadyAfter map rather than being cleaned up immediately. The deferral window
// prevents the OTel forwarder from pushing metrics after the OM host is deregistered.
func TestReconcileTopologyState_ScaleDown_PodGone_EntersDeferralWindow(t *testing.T) {
	// Current: 1 replica. Previous: 2 replicas → pod stsName-1 is a new candidate.
	search := newTestMongoDBSearchWithReplicas(testSearchName, testNamespace, testMDBName, 1)
	stateCM := newTestTopologyStateConfigMap(t, search, clusterTopologyState{Replicas: 2})
	agentSecret := newTestAgentKeySecret("agent-key-secret", testNamespace)
	r, fakeClient := newMetricsForwarderReconciler(testDefaultImage, search, agentSecret, stateCM)

	var deletedHostIDs []string
	r.omRequester = recordingDeleteHostsRequester(&deletedHostIDs)

	pending, err := callReconcileTopologyState(t, r, search, nil, "agent-key-secret")
	require.NoError(t, err)
	assert.True(t, pending, "pending because deferral window has not elapsed")
	assert.Empty(t, deletedHostIDs, "no OM call before deferral window elapses")

	stsName := search.StatefulSetNamespacedNameForCluster(0).Name
	removedPodName := fmt.Sprintf("%s-1", stsName)
	state := getFullTopologyState(t, fakeClient, search).Clusters[""]
	assert.Empty(t, state.PendingHostDeletions)
	require.Contains(t, state.HostDeletionReadyAfter, removedPodName)
	assert.Greater(t, state.HostDeletionReadyAfter[removedPodName], time.Now().UnixNano(),
		"readyAt timestamp must be in the future")
}

// TestReconcileTopologyState_ScaleDown_PodTerminating_StaysPending verifies that a removed pod
// whose K8s pod still has a DeletionTimestamp moves into PendingHostDeletions. OM deregistration
// must wait until the pod is fully gone to avoid a race with the in-flight scrape cycle.
func TestReconcileTopologyState_ScaleDown_PodTerminating_StaysPending(t *testing.T) {
	search := newTestMongoDBSearchWithReplicas(testSearchName, testNamespace, testMDBName, 1)
	stateCM := newTestTopologyStateConfigMap(t, search, clusterTopologyState{Replicas: 2})
	stsName := search.StatefulSetNamespacedNameForCluster(0).Name
	removedPodName := fmt.Sprintf("%s-1", stsName)
	now := metav1.Now()
	terminatingPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:              removedPodName,
			Namespace:         testNamespace,
			DeletionTimestamp: &now,
			Finalizers:        []string{"kubernetes"}, // required for the fake client to honour DeletionTimestamp
		},
	}
	agentSecret := newTestAgentKeySecret("agent-key-secret", testNamespace)
	r, fakeClient := newMetricsForwarderReconciler(testDefaultImage, search, agentSecret, stateCM, terminatingPod)

	var deletedHostIDs []string
	r.omRequester = recordingDeleteHostsRequester(&deletedHostIDs)

	pending, err := callReconcileTopologyState(t, r, search, nil, "agent-key-secret")
	require.NoError(t, err)
	assert.True(t, pending)
	assert.Empty(t, deletedHostIDs)

	state := getFullTopologyState(t, fakeClient, search).Clusters[""]
	assert.Equal(t, []string{removedPodName}, state.PendingHostDeletions)
	assert.Empty(t, state.HostDeletionReadyAfter)
}

// TestReconcileTopologyState_PendingPod_NowGone_MovesToDeferral verifies that a pod that was
// previously terminating and has since disappeared moves from PendingHostDeletions into
// HostDeletionReadyAfter (deferral window starts from when the pod disappears).
func TestReconcileTopologyState_PendingPod_NowGone_MovesToDeferral(t *testing.T) {
	search := newTestMongoDBSearchWithReplicas(testSearchName, testNamespace, testMDBName, 1)
	stsName := search.StatefulSetNamespacedNameForCluster(0).Name
	removedPodName := fmt.Sprintf("%s-1", stsName)
	// Previous state: pod was terminating. Current replica count matches (already scaled), so
	// computeDeletedMongotPods produces nothing new — the candidate comes from PendingHostDeletions.
	stateCM := newTestTopologyStateConfigMap(t, search, clusterTopologyState{
		Replicas:             1,
		PendingHostDeletions: []string{removedPodName},
	})
	agentSecret := newTestAgentKeySecret("agent-key-secret", testNamespace)
	r, fakeClient := newMetricsForwarderReconciler(testDefaultImage, search, agentSecret, stateCM)

	var deletedHostIDs []string
	r.omRequester = recordingDeleteHostsRequester(&deletedHostIDs)

	pending, err := callReconcileTopologyState(t, r, search, nil, "agent-key-secret")
	require.NoError(t, err)
	assert.True(t, pending, "deferral window has not elapsed yet")
	assert.Empty(t, deletedHostIDs)

	state := getFullTopologyState(t, fakeClient, search).Clusters[""]
	assert.Empty(t, state.PendingHostDeletions, "pod must have left PendingHostDeletions")
	require.Contains(t, state.HostDeletionReadyAfter, removedPodName)
	assert.Greater(t, state.HostDeletionReadyAfter[removedPodName], time.Now().UnixNano(),
		"readyAt timestamp must be in the future")
}

// TestReconcileTopologyState_DeferralWindowElapsed_DeregistersOMHost verifies that once the
// readyAt timestamp has passed the pod's OM host is deregistered and the entry is removed from state.
func TestReconcileTopologyState_DeferralWindowElapsed_DeregistersOMHost(t *testing.T) {
	search := newTestMongoDBSearchWithReplicas(testSearchName, testNamespace, testMDBName, 1)
	stsName := search.StatefulSetNamespacedNameForCluster(0).Name
	removedPodName := fmt.Sprintf("%s-1", stsName)
	// Timestamp in the past: deferral window has already elapsed.
	pastTimestamp := time.Now().Add(-1 * time.Second).UnixNano()
	stateCM := newTestTopologyStateConfigMap(t, search, clusterTopologyState{
		Replicas:               1,
		HostDeletionReadyAfter: map[string]int64{removedPodName: pastTimestamp},
	})
	agentSecret := newTestAgentKeySecret("agent-key-secret", testNamespace)
	r, fakeClient := newMetricsForwarderReconciler(testDefaultImage, search, agentSecret, stateCM)

	var deletedHostIDs []string
	r.omRequester = recordingDeleteHostsRequester(&deletedHostIDs)

	pending, err := callReconcileTopologyState(t, r, search, nil, "agent-key-secret")
	require.NoError(t, err)
	assert.False(t, pending, "all hosts cleaned up — nothing more to wait for")
	require.Len(t, deletedHostIDs, 1)
	assert.Equal(t, mongotHostID(testGroupID, testNamespace, removedPodName), deletedHostIDs[0])

	state := getFullTopologyState(t, fakeClient, search).Clusters[""]
	assert.Empty(t, state.PendingHostDeletions)
	assert.Empty(t, state.HostDeletionReadyAfter, "entry removed after successful deregistration")
}

// TestReconcileTopologyState_DeferralWindowNotElapsed_TimestampPreserved verifies that when the
// readyAt timestamp is still in the future the existing value is kept unchanged across reconciles.
// Without preservation the deferral clock would reset on every reconcile and cleanup would never happen.
func TestReconcileTopologyState_DeferralWindowNotElapsed_TimestampPreserved(t *testing.T) {
	search := newTestMongoDBSearchWithReplicas(testSearchName, testNamespace, testMDBName, 1)
	stsName := search.StatefulSetNamespacedNameForCluster(0).Name
	removedPodName := fmt.Sprintf("%s-1", stsName)
	futureTimestamp := time.Now().Add(hostDeletionDeferralWindow).UnixNano()
	stateCM := newTestTopologyStateConfigMap(t, search, clusterTopologyState{
		Replicas:               1,
		HostDeletionReadyAfter: map[string]int64{removedPodName: futureTimestamp},
	})
	agentSecret := newTestAgentKeySecret("agent-key-secret", testNamespace)
	r, fakeClient := newMetricsForwarderReconciler(testDefaultImage, search, agentSecret, stateCM)

	var deletedHostIDs []string
	r.omRequester = recordingDeleteHostsRequester(&deletedHostIDs)

	pending, err := callReconcileTopologyState(t, r, search, nil, "agent-key-secret")
	require.NoError(t, err)
	assert.True(t, pending)
	assert.Empty(t, deletedHostIDs)

	state := getFullTopologyState(t, fakeClient, search).Clusters[""]
	assert.Equal(t, futureTimestamp, state.HostDeletionReadyAfter[removedPodName],
		"existing readyAt timestamp must be preserved, not reset to now+window")
}

// TestReconcileTopologyState_Sharded_RemovedShardAndScaleDown verifies that pods from a removed
// shard and pods from a shard that scaled down both become candidates simultaneously.
func TestReconcileTopologyState_Sharded_RemovedShardAndScaleDown(t *testing.T) {
	// 1 replica per shard in the current spec.
	search := newTestMongoDBSearchWithReplicas(testSearchName, testNamespace, testMDBName, 1)
	// Previous state: shard0 had 2 replicas, shard1 had 2 replicas.
	stateCM := newTestTopologyStateConfigMap(t, search, clusterTopologyState{
		ShardReplicas: map[string]int{"shard0": 2, "shard1": 2},
	})
	agentSecret := newTestAgentKeySecret("agent-key-secret", testNamespace)
	r, fakeClient := newMetricsForwarderReconciler(testDefaultImage, search, agentSecret, stateCM)

	var deletedHostIDs []string
	r.omRequester = recordingDeleteHostsRequester(&deletedHostIDs)

	// Current shards: only shard0 with 1 replica. shard1 is gone entirely.
	pending, err := callReconcileTopologyState(t, r, search, []string{"shard0"}, "agent-key-secret")
	require.NoError(t, err)
	assert.True(t, pending, "deferral window has not elapsed")
	assert.Empty(t, deletedHostIDs, "no OM call before deferral window elapses")

	shard0StsName := search.MongotStatefulSetForClusterShard(0, "shard0").Name
	shard1StsName := search.MongotStatefulSetForClusterShard(0, "shard1").Name
	state := getFullTopologyState(t, fakeClient, search).Clusters[""]
	// shard0 scaled 2→1: pod shard0-1 is a candidate.
	// shard1 fully removed (0 current replicas): pods shard1-0 and shard1-1 are candidates.
	expectedDeferred := []string{
		fmt.Sprintf("%s-1", shard0StsName),
		fmt.Sprintf("%s-0", shard1StsName),
		fmt.Sprintf("%s-1", shard1StsName),
	}
	for _, podName := range expectedDeferred {
		assert.Contains(t, state.HostDeletionReadyAfter, podName,
			"pod %s expected in HostDeletionReadyAfter", podName)
	}
}
