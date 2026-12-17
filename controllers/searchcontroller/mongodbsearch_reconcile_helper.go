package searchcontroller

import (
	"context"
	"crypto/sha256"
	"encoding/base32"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/Masterminds/semver/v3"
	"github.com/ghodss/yaml"
	"go.uber.org/zap"
	"golang.org/x/xerrors"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1"
	mdbv1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/mdb"
	searchv1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/search"
	"github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/status"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/construct"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/workflow"
	"github.com/mongodb/mongodb-kubernetes/pkg/automationconfig"
	khandler "github.com/mongodb/mongodb-kubernetes/pkg/handler"
	"github.com/mongodb/mongodb-kubernetes/pkg/kube"
	kubernetesClient "github.com/mongodb/mongodb-kubernetes/pkg/kube/client"
	"github.com/mongodb/mongodb-kubernetes/pkg/kube/commoncontroller"
	"github.com/mongodb/mongodb-kubernetes/pkg/kube/configmap"
	"github.com/mongodb/mongodb-kubernetes/pkg/kube/container"
	"github.com/mongodb/mongodb-kubernetes/pkg/kube/podtemplatespec"
	"github.com/mongodb/mongodb-kubernetes/pkg/kube/secret"
	"github.com/mongodb/mongodb-kubernetes/pkg/kube/service"
	"github.com/mongodb/mongodb-kubernetes/pkg/mongot"
	"github.com/mongodb/mongodb-kubernetes/pkg/statefulset"
	"github.com/mongodb/mongodb-kubernetes/pkg/tls"
	"github.com/mongodb/mongodb-kubernetes/pkg/util"
	"github.com/mongodb/mongodb-kubernetes/pkg/util/maputil"
	"github.com/mongodb/mongodb-kubernetes/pkg/util/merge"
)

const (
	// minSupportedSearchVersion is the minimum MongoDBSearch (mongot) version supported by this
	// operator. MCK GA only supports the search GA (1.70.1) release and later, which guarantees a single
	// mongot config format and feature set (e.g. auto embeddings) to reason about.
	minSupportedSearchVersion = "1.70.1"
	// minOIDCMongotVersion is the first mongot release that understands the oidc sync-source block.
	minOIDCMongotVersion             = "1.78.0"
	unsupportedSearchVersionErrorFmt = "MongoDBSearch version '%s' is not supported. " +
		"This operator requires MongoDBSearch version '%s' or newer. " +
		"The operator will ignore this resource: it will not reconcile or reconfigure the workload. " +
		"Existing deployments will continue to run, but cannot be managed by the operator. " +
		"To regain operator management, set a supported version and recreate the MongoDBSearch resource."

	// embeddingKeyFilePath is the path that is used in mongot config to specify the api keys
	// this where query and index keys would be available.
	embeddingKeyFilePath   = "/etc/mongot/secrets"
	embeddingKeyVolumeName = "auto-embedding-api-keys"

	indexingKeyName = "indexing-key"
	queryKeyName    = "query-key"

	apiKeysTempVolumeName = "api-keys-config" //nolint:gosec // volume name, not a credential
	// To overcome the strict requirement of api keys having 0400 permission we mount the api keys
	// to a temp location apiKeysTempVolumeMount and then copy it to correct location embeddingKeyFilePath,
	// changing the permission to 0400.
	apiKeysTempVolumeMount = "/tmp/auto-embedding-api-keys" //nolint:gosec // mount path, not a credential

	// autoEmbeddingDetailsAnnKey has the annotation key that would be added to search pod with emebdding API Key secret hash
	autoEmbeddingDetailsAnnKey = "autoEmbeddingDetailsHash"
)

type OperatorSearchConfig struct {
	SearchRepo      string
	SearchName      string
	SearchVersion   string
	ImagePullPolicy corev1.PullPolicy
}

type MongoDBSearchReconcileHelper struct {
	client               kubernetesClient.Client
	mdbSearch            *searchv1.MongoDBSearch
	db                   SearchSourceDBResource
	operatorSearchConfig OperatorSearchConfig

	// memberClients holds a client per named member cluster in spec.clusters.
	// Local clusters — the legacy unnamed entry, and the operator's own cluster
	// in per-cluster operator mode — use client instead; a named cluster missing
	// from this map gets no client and is skipped or surfaced as Pending.
	memberClients       map[string]kubernetesClient.Client
	operatorClusterName string

	// state is the per-CR persisted state from the search state ConfigMap: the
	// routing-ready switch. Refreshed after every successful switch write.
	state *SearchDeploymentState
}

// NewMongoDBSearchReconcileHelper constructs a reconcile helper. Nil state is
// treated as fresh.
func NewMongoDBSearchReconcileHelper(
	client kubernetesClient.Client,
	mdbSearch *searchv1.MongoDBSearch,
	db SearchSourceDBResource,
	operatorSearchConfig OperatorSearchConfig,
	memberClients map[string]kubernetesClient.Client,
	operatorClusterName string,
	state *SearchDeploymentState,
) *MongoDBSearchReconcileHelper {
	if state == nil {
		state = NewSearchDeploymentState()
	}
	return &MongoDBSearchReconcileHelper{
		client:               client,
		operatorSearchConfig: operatorSearchConfig,
		mdbSearch:            mdbSearch,
		db:                   db,
		memberClients:        memberClients,
		operatorClusterName:  operatorClusterName,
		state:                state,
	}
}

// searchOwnerLabels returns the cross-cluster enqueue labels that every
// member-cluster resource owned by this MongoDBSearch must carry. Owner refs
// don't cross cluster boundaries; labels are the only path back from a member
// resource to its central CR (for watch routing and label-based GC).
func searchOwnerLabels(search *searchv1.MongoDBSearch) map[string]string {
	return khandler.SearchOwnershipLabels(search, "", "")
}

// withSearchOwnerLabels adds the managed identity labels to the StatefulSet
// labels. It runs last in the modification chain so user labels merged earlier
// cannot win over them. It does not touch the selector/pod-template (immutable
// on an existing STS); the pod-routing labels stay in the unit's podLabels.
func withSearchOwnerLabels(search *searchv1.MongoDBSearch) statefulset.Modification {
	return func(set *appsv1.StatefulSet) {
		set.Labels = merge.StringToStringMap(set.Labels, khandler.SearchOwnershipLabels(search, "", mongotComponent))
	}
}

// missingClusterNames returns the sorted spec cluster names in units with no
// registered client, plus the total number of distinct clusters in units.
func missingClusterNames(units []reconcileUnit) ([]string, int) {
	var missing []string
	seen := map[string]bool{}
	for _, u := range units {
		if seen[u.clusterName] {
			continue
		}
		seen[u.clusterName] = true
		if u.client == nil {
			missing = append(missing, u.clusterName)
		}
	}
	slices.Sort(missing)
	return missing, len(seen)
}

// reconcileUnit captures all per-unit (per-shard or single-RS) resource names,
// labels, and config. Topology-free: every per-shard vs. per-RS difference is
// encoded by the factory, so downstream code never branches on "am I sharded?".
type reconcileUnit struct {
	stsName             types.NamespacedName
	headlessSvc         types.NamespacedName
	proxySvc            types.NamespacedName
	configMapName       types.NamespacedName
	podLabels           map[string]string
	additionalSvcLabels map[string]string
	publishNotReady     bool
	extraHeadlessPorts  []corev1.ServicePort
	logFields           []any // k/v fields attached to the per-unit logger; nil for single-unit topologies
	tlsResource         tls.TLSConfigurableResource
	mongotConfigFn      mongot.Modification
	clusterName         string
	client              kubernetesClient.Client // nil: named cluster with no registered member client
	clusterIndex        int
	ownerReferences     []metav1.OwnerReference
	shardName           string               // shard name for sharded topologies; "" for RS
	sizing              searchv1.ClusterSpec // resolved per-(cluster, shard) sizing, see ResolveSizingForClusterShard
}

// SearchSourceReplicaSet is the subset of SearchSourceDBResource the RS plan
// needs; tests can stub it.
type SearchSourceReplicaSet interface {
	HostSeeds(shardName string) ([]string, error)
}

// clusterLevelResource describes the shard-agnostic proxy Service that mongos
// connects to. One entry per cluster in sharded deployments when the operator
// manages proxy Services.
// fallbackPodLabel is the first shard's mongot STS label; used when no managed
// LB is configured (pre-MC behaviour: mongos hits the first shard directly).
type clusterLevelResource struct {
	clusterName      string
	client           kubernetesClient.Client // nil: named cluster with no registered member client
	clusterIndex     int
	svcName          types.NamespacedName
	fallbackPodLabel string
	ownerReferences  []metav1.OwnerReference
	serviceConfig    *v1.ServiceConfiguration
}

// reconcilePlan is the full per-reconcile work description: a list of units plus the
// topology-wide knobs and hooks that surround the loop. Everything sharded-specific lives
// here in hook closures so the reconcile body stays a straight, unbranched sequence.
type reconcilePlan struct {
	units                 []reconcileUnit
	clusterLevelResources []clusterLevelResource
	manageProxySvc        bool                                                      // topology-wide: true when the operator owns the proxy Service lifecycle (i.e. the LB is not user-managed)
	preflight             func(context.Context, *zap.SugaredLogger) workflow.Status // runs before the loop; must return workflow.OK() to proceed
	cleanup               func(context.Context, *zap.SugaredLogger) error           // runs after the loop; best-effort — errors are logged, never fail the reconcile; nil = no cleanup
}

// buildReconcilePlan returns the full reconcile plan for the current topology.
// All sharded-vs-RS differences are resolved here so the reconcile body is topology-agnostic.
func (r *MongoDBSearchReconcileHelper) buildReconcilePlan(log *zap.SugaredLogger) (reconcilePlan, error) {
	if shardedSource, ok := r.db.(SearchSourceShardedDeployment); ok {
		log.Infof("Reconciling MongoDBSearch for sharded source deployment with %d shards", shardedSource.GetShardCount())
		return r.buildShardedPlan(shardedSource)
	}
	return r.buildReplicaSetPlan(r.db)
}

// buildReplicaSetPlan returns one reconcileUnit per cluster. Single-cluster is a
// 1-element work list at index 0; MC indexes via the spec.clusters[i] pin.
func (r *MongoDBSearchReconcileHelper) buildReplicaSetPlan(rsSource SearchSourceReplicaSet) (reconcilePlan, error) {
	hostSeeds, err := rsSource.HostSeeds("")
	if err != nil {
		return reconcilePlan{}, err
	}

	var extraPorts []corev1.ServicePort
	if r.mdbSearch.IsWireprotoEnabled() {
		extraPorts = []corev1.ServicePort{{
			Name:       "mongot-wireproto",
			Protocol:   corev1.ProtocolTCP,
			Port:       r.mdbSearch.GetMongotWireprotoPort(),
			TargetPort: intstr.FromInt32(r.mdbSearch.GetMongotWireprotoPort()),
		}}
	}

	work := r.buildClusterWorkList()
	units := make([]reconcileUnit, 0, len(work))
	for _, w := range work {
		sizing, err := r.mdbSearch.ResolveSizingForClusterShard(w.ClusterName, "")
		if err != nil {
			return reconcilePlan{}, err
		}
		stsName, headlessSvc, proxySvc, configMapName := r.rsResourceNames(w)
		mongotConfigFn := mongot.Apply(
			baseMongotConfig(r.mdbSearch, hostSeeds),
			wireprotoMongotMod(r.mdbSearch),
			featureFlagsMongotMod(r.mdbSearch),
			replicationReaderTagSetsMod(w.SyncSourceSelector))
		units = append(units, reconcileUnit{
			stsName:            stsName,
			headlessSvc:        headlessSvc,
			proxySvc:           proxySvc,
			configMapName:      configMapName,
			podLabels:          mongotPodLabels(r.mdbSearch, w.ClusterIndex, ""),
			extraHeadlessPorts: extraPorts,
			tlsResource:        r.mdbSearch,
			mongotConfigFn:     mongotConfigFn,
			clusterName:        w.ClusterName,
			client:             w.Client,
			clusterIndex:       w.ClusterIndex,
			ownerReferences:    w.ownerReferences(r.mdbSearch),
			sizing:             sizing,
		})
	}

	return reconcilePlan{
		units:          units,
		manageProxySvc: !r.mdbSearch.IsReplicaSetUnmanagedLB(),
		preflight:      func(context.Context, *zap.SugaredLogger) workflow.Status { return workflow.OK() },
	}, nil
}

// clusterWork is one spec.clusters[i] entry resolved into an explicit
// per-cluster work item: identity (name + CRD index pin), the cluster's
// syncSourceSelector, and the client/locality routing decided once here.
// Local clusters — the legacy unnamed entry, and the operator's own cluster in
// per-cluster operator mode — use the operator's own client; named clusters
// route to their registered member client. A missing member client leaves
// Client nil: consumers skip or surface Pending, and never fall back to the
// central client (central-side writes would carry misleading owner refs and
// leak on the real member cluster).
type clusterWork struct {
	ClusterName        string
	ClusterIndex       int
	SyncSourceSelector *searchv1.SyncSourceSelector
	Service            *v1.ServiceConfiguration
	Client             kubernetesClient.Client
	Local              bool
}

func (w clusterWork) ownerReferences(search *searchv1.MongoDBSearch) []metav1.OwnerReference {
	if w.Local {
		return search.GetOwnerReferences()
	}
	return nil
}

// buildClusterWorkList returns one item per spec.clusters[i] with clusterIndex
// from the CRD pin (nil → 0).
func (r *MongoDBSearchReconcileHelper) buildClusterWorkList() []clusterWork {
	clusters := r.mdbSearch.Spec.Clusters
	work := make([]clusterWork, 0, len(clusters))
	for _, c := range clusters {
		w := clusterWork{
			ClusterName:        c.Name,
			ClusterIndex:       c.ResolveIndex(),
			SyncSourceSelector: c.SyncSourceSelector,
			Service:            c.Service,
			Local:              c.Name == "" || c.Name == r.operatorClusterName,
		}
		if w.Local {
			w.Client = r.client
		} else {
			w.Client = r.memberClients[c.Name]
		}
		work = append(work, w)
	}
	return work
}

// shardedWorkItem is one (cluster, shard) combination the sharded plan iterates over.
type shardedWorkItem struct {
	clusterWork
	ShardName  string
	ShardIndex int
}

// buildShardedWorkList returns one item per (cluster, shard) combination.
// A single-cluster spec produces one cluster entry with ClusterName "" and ClusterIndex 0.
func (r *MongoDBSearchReconcileHelper) buildShardedWorkList(shardNames []string) []shardedWorkItem {
	clusterItems := r.buildClusterWorkList()

	work := make([]shardedWorkItem, 0, len(clusterItems)*len(shardNames))
	for _, cl := range clusterItems {
		for shardIdx, shardName := range shardNames {
			work = append(work, shardedWorkItem{
				clusterWork: cl,
				ShardName:   shardName,
				ShardIndex:  shardIdx,
			})
		}
	}
	return work
}

// rsResourceNames returns (sts, headlessSvc, proxySvc, configMap) names for one
// RS work item. Always indexed; single-cluster is index 0.
func (r *MongoDBSearchReconcileHelper) rsResourceNames(w clusterWork) (types.NamespacedName, types.NamespacedName, types.NamespacedName, types.NamespacedName) {
	return r.mdbSearch.StatefulSetNamespacedNameForCluster(w.ClusterIndex),
		r.mdbSearch.SearchServiceNamespacedNameForCluster(w.ClusterIndex),
		r.mdbSearch.ProxyServiceNamespacedNameForCluster(w.ClusterIndex),
		r.mdbSearch.MongotConfigConfigMapNameForCluster(w.ClusterIndex)
}

func (r *MongoDBSearchReconcileHelper) buildShardedPlan(shardedSource SearchSourceShardedDeployment) (reconcilePlan, error) {
	shardNames := shardedSource.GetShardNames()
	work := r.buildShardedWorkList(shardNames)

	// HostSeeds is invariant in cluster — resolve once per shard, then reuse
	// across every (cluster, shard) unit. The pre-hoist form called it
	// clusters×shards times.
	hostSeedsByShard := make(map[string][]string, len(shardNames))
	for _, shardName := range shardNames {
		seeds, err := shardedSource.HostSeeds(shardName)
		if err != nil {
			return reconcilePlan{}, err
		}
		hostSeedsByShard[shardName] = seeds
	}

	units := make([]reconcileUnit, 0, len(work))
	// Track one cluster-level resource per unique cluster index.
	seenClusters := map[int]bool{}
	var clusterLevelResources []clusterLevelResource

	for _, w := range work {
		hostSeeds := hostSeedsByShard[w.ShardName]

		sizing, err := r.mdbSearch.ResolveSizingForClusterShard(w.ClusterName, w.ShardName)
		if err != nil {
			return reconcilePlan{}, err
		}

		stsName := r.mdbSearch.MongotStatefulSetForClusterShard(w.ClusterIndex, w.ShardName)

		var logFields []any
		if w.ClusterName != "" {
			logFields = []any{"cluster", w.ClusterName, "shard", w.ShardName, "shardIdx", w.ShardIndex}
		} else {
			logFields = []any{"shard", w.ShardName, "shardIdx", w.ShardIndex}
		}

		mongotConfigFn := mongot.Apply(baseMongotConfig(
			r.mdbSearch, hostSeeds),
			routerMongotMod(r.mdbSearch, shardedSource),
			featureFlagsMongotMod(r.mdbSearch),
			replicationReaderTagSetsMod(w.SyncSourceSelector))
		units = append(units, reconcileUnit{
			stsName:             stsName,
			headlessSvc:         r.mdbSearch.MongotServiceForClusterShard(w.ClusterIndex, w.ShardName),
			proxySvc:            r.mdbSearch.ProxyServiceNameForClusterShard(w.ClusterIndex, w.ShardName),
			configMapName:       r.mdbSearch.MongotConfigMapForClusterShard(w.ClusterIndex, w.ShardName),
			podLabels:           mongotPodLabels(r.mdbSearch, w.ClusterIndex, w.ShardName),
			additionalSvcLabels: map[string]string{shardLabelKey: w.ShardName},
			publishNotReady:     true,
			logFields:           logFields,
			tlsResource:         &perShardTLSResource{MongoDBSearch: r.mdbSearch, clusterIndex: w.ClusterIndex, shardName: w.ShardName},
			mongotConfigFn:      mongotConfigFn,
			clusterName:         w.ClusterName,
			client:              w.Client,
			clusterIndex:        w.ClusterIndex,
			ownerReferences:     w.ownerReferences(r.mdbSearch),
			shardName:           w.ShardName,
			sizing:              sizing,
		})

		if !seenClusters[w.ClusterIndex] {
			seenClusters[w.ClusterIndex] = true
			clusterLevelResources = append(clusterLevelResources, clusterLevelResource{
				clusterName:      w.ClusterName,
				client:           w.Client,
				clusterIndex:     w.ClusterIndex,
				svcName:          r.mdbSearch.ProxyServiceNamespacedNameForCluster(w.ClusterIndex),
				fallbackPodLabel: r.mdbSearch.MongotStatefulSetForClusterShard(w.ClusterIndex, shardNames[0]).Name,
				ownerReferences:  w.ownerReferences(r.mdbSearch),
				serviceConfig:    w.Service,
			})
		}
	}

	manageProxySvc := !r.mdbSearch.IsShardedUnmanagedLB()
	plan := reconcilePlan{
		units:          units,
		manageProxySvc: manageProxySvc,
		preflight: func(ctx context.Context, log *zap.SugaredLogger) workflow.Status {
			return r.validatePerShardTLSSecrets(ctx, log, shardNames)
		},
		cleanup: func(ctx context.Context, log *zap.SugaredLogger) error {
			var cleanupErr error
			if err := r.cleanupStaleShardResources(ctx, log, r.buildClusterWorkList(), units); err != nil {
				cleanupErr = errors.Join(cleanupErr, fmt.Errorf("failed to cleanup stale shard resources: %w", err))
			}
			if r.mdbSearch.IsLBModeManaged() {
				if err := r.pruneRoutingReady(ctx, shardNames); err != nil {
					cleanupErr = errors.Join(cleanupErr, fmt.Errorf("failed to prune routing-ready switch entries: %w", err))
				}
			}
			return cleanupErr
		},
	}
	if manageProxySvc {
		plan.clusterLevelResources = clusterLevelResources
	}
	return plan, nil
}

func (r *MongoDBSearchReconcileHelper) Reconcile(ctx context.Context, log *zap.SugaredLogger) workflow.Status {
	workflowStatus := r.reconcile(ctx, log)

	if _, err := commoncontroller.UpdateStatus(ctx, r.client, r.mdbSearch, workflowStatus, log); err != nil {
		return workflow.Failed(err)
	}
	return workflowStatus
}

// MessageFromStatus extracts the user-visible message from a workflow.Status.
// workflow.Status does not expose Message() directly; the message is carried
// in StatusOptions() as a MessageOption.
func MessageFromStatus(st workflow.Status) string {
	if st == nil {
		return ""
	}
	if opt, ok := status.GetOption(st.StatusOptions(), status.MessageOption{}); ok {
		return opt.(status.MessageOption).Message
	}
	return ""
}

func (r *MongoDBSearchReconcileHelper) reconcile(ctx context.Context, log *zap.SugaredLogger) workflow.Status {
	log = log.With("MongoDBSearch", r.mdbSearch.NamespacedName())
	log.Infof("Reconciling MongoDBSearch")

	if err := r.mdbSearch.ValidateSpec(); err != nil {
		return workflow.Invalid("%s", err.Error())
	}

	if err := r.db.Validate(); err != nil {
		return workflow.Failed(err)
	}

	if err := ValidateSearchSourceAuth(r.mdbSearch, r.db); err != nil {
		return workflow.Failed(err)
	}

	version := r.getMongotVersion()

	if err := r.ValidateSearchImageVersion(version); err != nil {
		return workflow.Failed(err)
	}

	if err := r.validateOIDCMongotVersion(version); err != nil {
		return workflow.Failed(err)
	}

	if err := r.ValidateSingleMongoDBSearchForSearchSource(ctx); err != nil {
		return workflow.Failed(err)
	}

	// This validation lives at reconcile level (not spec validations level) because for internal MongoDB sources, the
	// sharded topology is only known after fetching the referenced MongoDB resource.
	// It's not part of the MongoDBSearch spec itself.
	if err := r.ValidateManagedLBShardedTLS(); err != nil {
		return workflow.Failed(err)
	}

	if err := r.ValidateMultipleReplicasUnmanagedLBTopology(); err != nil {
		return workflow.Failed(err)
	}

	plan, err := r.buildReconcilePlan(log)
	if err != nil {
		return workflow.Failed(err)
	}

	// Clusters named in spec.clusters with no registered client are skipped
	// coherently below (TLS preflight, unit fan-out, cluster-level Services):
	// one unregistered cluster must not stall the others. The reconcile still
	// ends Pending — the data plane is incomplete until the cluster is
	// registered or removed from the spec.
	missingClusters, specClusterCount := missingClusterNames(plan.units)
	for _, clusterName := range missingClusters {
		log.Warnf("Member cluster %q not registered with the operator; skipping it", clusterName)
	}
	if specClusterCount > 0 && len(missingClusters) == specClusterCount {
		return workflow.Pending("None of the clusters in spec.clusters is registered with the operator: %s", strings.Join(missingClusters, ", "))
	}

	// Stale-resource cleanup runs only on the post-prerequisite success path
	// (see plan.cleanup below): a failing preflight means the desired topology
	// is unknown, and deleting resources based on it would be destructive.
	if preflightStatus := plan.preflight(ctx, log); !preflightStatus.IsOK() {
		return preflightStatus
	}

	keyfileStsModification, st, ok := r.ensureKeyfileModification(ctx, log)
	if !ok {
		return st
	}

	// Topology-agnostic modifications (computed once, applied to every unit).
	// Ordering note: egress TLS must be applied after ingress TLS because it toggles mTLS
	// based on the mode set by ingress. x509 and OIDC must run after baseMongotConfig
	// (which sets username/password) so they can clear it. The loop below preserves this order when
	// passing modifications to ensureMongotConfig and createOrUpdateStatefulSet.
	var passwordAuthStsModification statefulset.Modification
	if r.mdbSearch.IsX509Auth() || r.mdbSearch.IsOIDCAuth() {
		// The StatefulSet modifications below merge volumes/mounts, so an existing deployment
		// switched from SCRAM to x509/OIDC auth would keep the password volume + mount forever;
		// removing it keeps the StatefulSet consistent with the now-unused password Secret.
		passwordAuthStsModification = removeMongotVolumesAndMounts(SourceUserPasswordVolumeName)
	} else {
		passwordAuthStsModification = PasswordAuthModification(r.mdbSearch)
	}

	embeddingConfigMongotModification, embeddingConfigStsModification, err := r.ensureEmbeddingConfig(ctx, log)
	if err != nil {
		return workflow.Failed(err)
	}

	usePerPodConfig := r.mdbSearch.HasAutoEmbedding()
	image, imageVersion := r.searchImageAndVersion()
	searchImage := fmt.Sprintf("%s:%s", image, imageVersion)

	mods := reconcileUnitMods{
		passwordAuthSts:       passwordAuthStsModification,
		embeddingConfigMongot: embeddingConfigMongotModification,
		embeddingConfigSts:    embeddingConfigStsModification,
		keyfileSts:            keyfileStsModification,
		searchImage:           searchImage,
		usePerPodConfig:       usePerPodConfig,
	}

	// Apply all units before any readiness check — see TestReconcileShardedMC_AllUnitsAppliedBeforeReadinessCheck.
	// reconcileErrs aggregates intermittent per-unit failures (e.g. an unreachable
	// cluster) so one failing cluster does not block the others, returned once after
	// all units ran.
	// TODO(KUBE-167): this only engages for replica-set topology: for sharded MC the
	// per-shard TLS preflight above still fails fast on an unreachable cluster.
	// TODO(KUBE-159): surface per-cluster failures in status.
	var reconcileErrs error
	applied := make([]unitApplyResult, 0, len(plan.units))
	for _, unit := range plan.units {
		if slices.Contains(missingClusters, unit.clusterName) {
			continue // warned above; skipped coherently with the preflight
		}
		unitLog := log.With(unit.logFields...)

		mutatedSts, unitClient, err := r.applyReconcileUnit(ctx, unitLog, plan, unit, mods)
		if err != nil {
			// e.g. unreachable cluster: aggregate and continue with the other units.
			unitLog.Warnf("Failed to reconcile unit on cluster %q: %s", unit.clusterName, err)
			reconcileErrs = errors.Join(reconcileErrs, err)
			continue
		}
		applied = append(applied, unitApplyResult{
			unit:               unit,
			unitClient:         unitClient,
			expectedGeneration: mutatedSts.GetGeneration(),
		})
	}

	for _, res := range plan.clusterLevelResources {
		if slices.Contains(missingClusters, res.clusterName) {
			continue
		}
		// Wait for the managed LB: with the fallback selector this Service would
		// route mongos directly at mongot, bypassing Envoy SNI fan-out.
		if r.mdbSearch.IsLBModeManaged() && !r.mdbSearch.IsLoadBalancerReady() {
			continue
		}
		if res.client == nil {
			reconcileErrs = errors.Join(reconcileErrs, xerrors.Errorf("no Kubernetes client registered for cluster %q", res.clusterName))
			continue
		}
		if err := r.ensureSearchService(ctx, log, res.client, res.svcName, buildClusterLevelProxyService(r.mdbSearch, res)); err != nil {
			log.Warnf("Failed to ensure cluster-level proxy service on cluster %q: %s", res.clusterName, err)
			reconcileErrs = errors.Join(reconcileErrs, err)
			continue
		}
	}

	if plan.cleanup != nil {
		if err := plan.cleanup(ctx, log); err != nil {
			log.Warnf("Best-effort stale-resource cleanup failed (retried on the next reconcile): %v", err)
		}
	}

	// Mark routing-ready shards across ALL units before the worst-of readiness
	// return, so one not-ready unit does not block the routing switch for the others.
	for _, res := range applied {
		if err := r.markRoutingReadyIfThresholdMet(ctx, log, res.unit, res.unitClient); err != nil {
			reconcileErrs = errors.Join(reconcileErrs, err)
		}
	}
	if reconcileErrs != nil {
		return workflow.Failed(reconcileErrs)
	}
	if len(missingClusters) > 0 {
		return workflow.Pending("Member clusters not registered with the operator: %s", strings.Join(missingClusters, ", "))
	}

	// Collect every unit's readiness (not first-loss-wins): the top-level phase is the
	// worst across clusters and status.clusters lists them all.
	readiness := r.aggregateReadiness(ctx, applied)

	clusterStatusesOption := searchv1.NewMongoDBSearchClusterStatusesOption(readiness.clusterStatuses)
	versionOption := searchv1.NewMongoDBSearchVersionOption(imageVersion)

	switch readiness.phase {
	case status.PhaseFailed:
		return workflow.Failed(xerrors.New(readiness.message)).
			WithAdditionalOptions(versionOption, clusterStatusesOption)
	case status.PhasePending:
		return workflow.Pending("%s", readiness.message).
			WithResourcesNotReady(readiness.resourcesNotReady).
			WithAdditionalOptions(versionOption, clusterStatusesOption)
	}

	if !r.mdbSearch.IsLoadBalancerReady() {
		return workflow.Pending("Waiting for managed load balancer to be ready").
			WithAdditionalOptions(versionOption, clusterStatusesOption)
	}
	return workflow.OK().WithAdditionalOptions(versionOption, clusterStatusesOption)
}

// reconcileUnitMods bundles the topology-agnostic modifications applied to
// every unit. Nil fields are replaced with NOOPs in withDefaults.
type reconcileUnitMods struct {
	passwordAuthSts       statefulset.Modification
	embeddingConfigMongot mongot.Modification
	embeddingConfigSts    statefulset.Modification
	keyfileSts            statefulset.Modification
	searchImage           string
	usePerPodConfig       bool
}

// withDefaults returns a copy with nil modifications replaced by NOOPs.
func (m reconcileUnitMods) withDefaults() reconcileUnitMods {
	if m.passwordAuthSts == nil {
		m.passwordAuthSts = statefulset.NOOP()
	}
	if m.embeddingConfigMongot == nil {
		m.embeddingConfigMongot = mongot.NOOP()
	}
	if m.embeddingConfigSts == nil {
		m.embeddingConfigSts = statefulset.NOOP()
	}
	if m.keyfileSts == nil {
		m.keyfileSts = statefulset.NOOP()
	}
	return m
}

// applyReconcileUnit reconciles all per-unit resources against the unit's
// cluster client. Returns the mutated StatefulSet and that client for the
// readiness check.
func (r *MongoDBSearchReconcileHelper) applyReconcileUnit(
	ctx context.Context,
	log *zap.SugaredLogger,
	plan reconcilePlan,
	unit reconcileUnit,
	mods reconcileUnitMods,
) (*appsv1.StatefulSet, kubernetesClient.Client, error) {
	mods = mods.withDefaults()

	unitClient := unit.client
	if unitClient == nil {
		return nil, nil, xerrors.Errorf("no Kubernetes client registered for cluster %q", unit.clusterName)
	}

	if err := r.ensureSearchService(ctx, log, unitClient, unit.headlessSvc, buildHeadlessService(r.mdbSearch, unit)); err != nil {
		return nil, nil, err
	}

	if plan.manageProxySvc {
		if err := r.ensureSearchService(ctx, log, unitClient, unit.proxySvc, buildProxyService(r.mdbSearch, unit)); err != nil {
			return nil, nil, err
		}
	}

	tlsSecretLabels := searchOwnerLabels(r.mdbSearch)
	tlsSecretLabels[componentLabelKey] = mongotComponent

	// Per-unit ingress TLS: each shard may have its own secret, so this cannot
	// be hoisted out of the loop.
	ingressTlsMongotModification, ingressTlsStsModification, err := r.ensureIngressTlsConfig(ctx, unitClient, unit.tlsResource, tlsSecretLabels, unit.ownerReferences)
	if err != nil {
		return nil, nil, err
	}

	// Per-unit egress TLS (SCRAM CA + optional client cert): uses unitClient so the
	// operator-managed secret is created on the cluster where mongot pods run.
	egressTlsMongotModification, egressTlsStsModification, err := r.ensureEgressTlsConfig(ctx, unitClient, tlsSecretLabels, unit.ownerReferences)
	if err != nil {
		return nil, nil, err
	}

	// Per-unit x509 client cert: uses unitClient for the same reason as egress TLS.
	x509MongotModification, x509StsModification, err := r.ensureX509ClientCertConfig(ctx, unitClient, tlsSecretLabels, unit.ownerReferences)
	if err != nil {
		return nil, nil, err
	}

	// Per-unit OIDC client config: uses unitClient for the same reason as egress TLS.
	oidcMongotModification, oidcStsModification, err := r.ensureOIDCClientConfig(ctx, unitClient, tlsSecretLabels, unit.ownerReferences)
	if err != nil {
		return nil, nil, err
	}

	configHash, err := r.ensureMongotConfig(ctx,
		log,
		unitClient,
		unit.configMapName,
		unit.stsName.Name,
		unit.clusterName,
		unit.ownerReferences,
		unit.sizing.ReplicasOrDefault(),
		unit.mongotConfigFn,
		ingressTlsMongotModification,
		egressTlsMongotModification,
		x509MongotModification,
		oidcMongotModification,
		mods.embeddingConfigMongot,
	)
	if err != nil {
		return nil, nil, err
	}

	// Fold the dedicated keyFilePassword secrets' content into the config hash so that changing a
	// password secret (without a cert/key change) still rolls the mongot pods to re-read it. The
	// password is mounted directly (not part of the mongot config content), so it would not otherwise
	// affect mongotConfigHash.
	keyPasswordHash, err := r.keyFilePasswordContentHash(ctx, unitClient)
	if err != nil {
		return nil, nil, err
	}
	if keyPasswordHash != "" {
		configHash = hashBytes([]byte(configHash + keyPasswordHash))
	}

	// Include the SCRAM sync-source password so changing it restarts mongot.
	sourcePasswordHash, err := r.scramSourcePasswordContentHash(ctx, unitClient)
	if err != nil {
		return nil, nil, err
	}
	if sourcePasswordHash != "" {
		configHash = hashBytes([]byte(configHash + sourcePasswordHash))
	}

	// Include the OIDC client secret in the config hash as well: it is mounted directly
	// (not part of the mongot config content), so rotating it must roll the mongot pods to re-read it.
	oidcClientSecretHash, err := r.oidcClientSecretContentHash(ctx, unitClient)
	if err != nil {
		return nil, nil, err
	}
	if oidcClientSecretHash != "" {
		configHash = hashBytes([]byte(configHash + oidcClientSecretHash))
	}

	// Include the OIDC IdP CA ConfigMap in the config hash as well: the OIDC callback reads
	// idpCaFile into its trust store once at startup, so a CA rotation must roll the mongot pods.
	oidcIdpCaHash, err := r.oidcIdpCaContentHash(ctx, unitClient)
	if err != nil {
		return nil, nil, err
	}
	if oidcIdpCaHash != "" {
		configHash = hashBytes([]byte(configHash + oidcIdpCaHash))
	}

	// Include the CRL file in the config hash: mongot reads crlFile into its trust store only at
	// startup, so rotating the CRL must roll the mongot pods to re-read it.
	crlHash, err := r.crlContentHash(ctx, unitClient)
	if err != nil {
		return nil, nil, err
	}
	if crlHash != "" {
		configHash = hashBytes([]byte(configHash + crlHash))
	}

	configHashModification := statefulset.WithPodSpecTemplate(podtemplatespec.WithAnnotations(
		map[string]string{
			"mongotConfigHash": configHash,
		},
	))

	stsFunc := CreateSearchStatefulSetFunc(r.mdbSearch, unit.sizing, unit.stsName.Name, r.mdbSearch.Namespace, unit.headlessSvc.Name, unit.configMapName.Name, unit.podLabels, mods.searchImage, r.operatorSearchConfig.ImagePullPolicy, mods.usePerPodConfig)
	stsOverride := StatefulSetOverrideModification(unit.sizing.StatefulSetConfiguration)
	mutatedSts, err := r.createOrUpdateStatefulSet(ctx,
		log,
		unitClient,
		unit.stsName,
		unit.ownerReferences,
		stsFunc,
		mods.passwordAuthSts,
		configHashModification,
		mods.keyfileSts,
		ingressTlsStsModification,
		egressTlsStsModification,
		x509StsModification,
		oidcStsModification,
		mods.embeddingConfigSts,
		stsOverride,
		statefulset.WithPodSpecTemplate(construct.WithOperatorImagePullSecrets()),
		withSearchOwnerLabels(r.mdbSearch),
	)
	if err != nil {
		return nil, nil, err
	}

	return mutatedSts, unitClient, nil
}

// unitApplyResult pairs an applied reconcile unit with the cluster client used to
// apply it and the StatefulSet generation expected after the apply.
type unitApplyResult struct {
	unit               reconcileUnit
	unitClient         kubernetesClient.Client
	expectedGeneration int64
}

// readinessResult is the outcome of aggregateReadiness: the worst-of top-level
// phase + message + resourcesNotReady for the CR's common status, plus the full
// per-cluster status list.
type readinessResult struct {
	phase             status.Phase
	message           string
	resourcesNotReady []status.ResourceNotReady
	clusterStatuses   []searchv1.ClusterStatus
}

// aggregateReadiness reads each applied unit's readiness (mongot STS, and the managed
// Envoy + metrics-forwarder Deployments when configured) and folds it into one worst-of
// top-level phase and one ClusterStatus per cluster (shards rolled up via WorstOfPhase).
// It is built from the applied units, so operator per cluster model yields a single-entry list.
func (r *MongoDBSearchReconcileHelper) aggregateReadiness(ctx context.Context, applied []unitApplyResult) readinessResult {
	managedLB := r.mdbSearch.IsLBModeManaged()
	metricsForwarderEnabled := r.mdbSearch.IsMetricsForwarderEnabled()

	// Per-cluster accumulators, keyed and ordered by clusterIndex.
	type clusterReadiness struct {
		name                     string
		index                    int
		searchPhase              status.Phase
		searchMsgs               []string
		loadBalancerPhase        status.Phase
		loadBalancerMsg          string
		loadBalancerComputed     bool
		metricsForwarderPhase    status.Phase
		metricsForwarderMsg      string
		metricsForwarderComputed bool
	}
	// accs maps cluster index -> clusterAcc; in sharded deployments all shards on a
	// cluster roll up under one cluster index. Because reconcileUnit is per shard but the cluster
	// index would be same for shards of same cluster.
	accs := make(map[int]*clusterReadiness)
	accFor := func(unit reconcileUnit) *clusterReadiness {
		if a, ok := accs[unit.clusterIndex]; ok {
			return a
		}
		a := &clusterReadiness{name: unit.clusterName, index: unit.clusterIndex}
		accs[unit.clusterIndex] = a
		return a
	}

	// Top-level worst-of, accumulated across every unit's search + LB status.
	var topStatus workflow.Status = workflow.OK()

	for _, res := range applied {
		acc := accFor(res.unit)

		// Per shard mongot StatefulSet readiness — this is what gates the top-level phase (via topStatus).
		stsStatus := statefulset.GetStatefulSetStatus(ctx, r.mdbSearch.Namespace, res.unit.stsName.Name, res.expectedGeneration, res.unitClient)
		acc.searchPhase = searchv1.WorstOfPhase(acc.searchPhase, stsStatus.Phase())
		if !stsStatus.IsOK() {
			if msg := MessageFromStatus(stsStatus); msg != "" {
				acc.searchMsgs = append(acc.searchMsgs, msg)
			}
		}
		topStatus = topStatus.Merge(stsStatus)

		// Per-cluster managed Envoy readiness, computed once per cluster. Informational
		// for status.clusters only — top-level phase gating stays on IsLoadBalancerReady().
		if managedLB && !acc.loadBalancerComputed {
			acc.loadBalancerComputed = true
			lbStatus := r.envoyDeploymentStatus(ctx, res.unit.clusterIndex, res.unitClient)
			acc.loadBalancerPhase = lbStatus.Phase()
			if !lbStatus.IsOK() {
				acc.loadBalancerMsg = MessageFromStatus(lbStatus)
			}
		}

		// Per-cluster metrics-forwarder readiness, computed once per cluster. Informational
		// for status.clusters only — never gates the top-level phase.
		if metricsForwarderEnabled && !acc.metricsForwarderComputed {
			acc.metricsForwarderComputed = true
			mfStatus := r.metricsForwarderDeploymentStatus(ctx, res.unit.clusterIndex, res.unitClient)
			acc.metricsForwarderPhase = mfStatus.Phase()
			if !mfStatus.IsOK() {
				acc.metricsForwarderMsg = MessageFromStatus(mfStatus)
			}
		}
	}

	// Range over clusters sorted by index so status.clusters is stable across reconciles
	// (map iteration order is randomized).
	clusterStatuses := make([]searchv1.ClusterStatus, 0, len(accs))
	for _, idx := range slices.Sorted(maps.Keys(accs)) {
		a := accs[idx]
		cs := searchv1.ClusterStatus{
			Name:          a.name,
			Index:         a.index,
			Search:        a.searchPhase,
			SearchMessage: strings.Join(a.searchMsgs, "; "),
		}
		if managedLB {
			cs.LoadBalancer = a.loadBalancerPhase
			cs.LoadBalancerMessage = a.loadBalancerMsg
		}
		if metricsForwarderEnabled {
			cs.MetricsForwarder = a.metricsForwarderPhase
			cs.MetricsForwarderMessage = a.metricsForwarderMsg
		}
		clusterStatuses = append(clusterStatuses, cs)
	}

	result := readinessResult{
		phase:           topStatus.Phase(),
		message:         MessageFromStatus(topStatus),
		clusterStatuses: clusterStatuses,
	}
	if opt, ok := status.GetOption(topStatus.StatusOptions(), status.ResourcesNotReadyOption{}); ok {
		result.resourcesNotReady = opt.(status.ResourcesNotReadyOption).ResourcesNotReady
	}
	return result
}

// envoyDeploymentStatus reports the readiness of one cluster's managed Envoy
// Deployment by reading the Deployment object. Absent/unreadable → Pending, since the
// envoy controller may not have created it yet.
func (r *MongoDBSearchReconcileHelper) envoyDeploymentStatus(ctx context.Context, clusterIndex int, unitClient kubernetesClient.Client) workflow.Status {
	name := r.mdbSearch.LoadBalancerDeploymentNameForCluster(clusterIndex)
	return r.deploymentReadiness(ctx, unitClient, name, "Load balancer")
}

// metricsForwarderDeploymentStatus reports the readiness of one cluster's Ops Manager
// metrics-forwarder Deployment.
func (r *MongoDBSearchReconcileHelper) metricsForwarderDeploymentStatus(ctx context.Context, clusterIndex int, unitClient kubernetesClient.Client) workflow.Status {
	name := r.mdbSearch.MetricsForwarderDeploymentNameForCluster(clusterIndex)
	return r.deploymentReadiness(ctx, unitClient, name, "Metrics forwarder")
}

// deploymentReadiness reports whether a Deployment has fully rolled out its current spec.
// A plain ReadyReplicas check is insufficient because during a rolling update ReadyReplicas can equal
// the desired count while the ready pods still belong to the OLD ReplicaSet.
func (r *MongoDBSearchReconcileHelper) deploymentReadiness(ctx context.Context, unitClient kubernetesClient.Client, name, kind string) workflow.Status {
	dep := &appsv1.Deployment{}
	if err := unitClient.Get(ctx, kube.ObjectKey(r.mdbSearch.Namespace, name), dep); err != nil {
		if apierrors.IsNotFound(err) {
			return workflow.Pending("%s deployment %s not yet created", kind, name)
		}
		return workflow.Failed(xerrors.Errorf("reading %s deployment %s: %w", strings.ToLower(kind), name, err))
	}
	desired := ptr.Deref(dep.Spec.Replicas, 1)
	if dep.Status.ObservedGeneration < dep.Generation {
		return workflow.Pending("%s deployment %s rollout in progress: waiting for generation %d to be observed (observed %d)", kind, name, dep.Generation, dep.Status.ObservedGeneration)
	}
	if dep.Status.UpdatedReplicas < desired {
		return workflow.Pending("%s deployment %s rollout in progress: %d/%d updated replicas", kind, name, dep.Status.UpdatedReplicas, desired)
	}
	if dep.Status.ReadyReplicas < desired {
		return workflow.Pending("%s deployment %s not ready: %d/%d replicas ready", kind, name, dep.Status.ReadyReplicas, desired)
	}
	// UpdatedReplicas and ReadyReplicas both reach desired even during a stuck rollout (new-spec pod created but unschedulable
	// while the old pod stays Ready); only UnavailableReplicas reflects the pending surge pod.
	if dep.Status.UnavailableReplicas > 0 {
		return workflow.Pending("%s deployment %s rollout in progress: %d unavailable replica(s)", kind, name, dep.Status.UnavailableReplicas)
	}
	return workflow.OK()
}

// markRoutingReadyIfThresholdMet flips a shard's routing-ready switch once its
// mongot STS first meets the routing-readiness threshold. The switch is one-way:
// a later STS delete/recreate does not put the shard back into fallback routing.
func (r *MongoDBSearchReconcileHelper) markRoutingReadyIfThresholdMet(ctx context.Context, log *zap.SugaredLogger, unit reconcileUnit, unitClient kubernetesClient.Client) error {
	if unit.shardName == "" || !r.mdbSearch.IsLBModeManaged() || slices.Contains(r.state.RoutingReadyMongotGroups, unit.shardName) {
		return nil
	}

	sts, err := unitClient.GetStatefulSet(ctx, unit.stsName)
	if err != nil {
		// Just-created STS not yet in the informer cache: not ready to flip the
		// switch this pass, but not a failure — re-evaluated every reconcile.
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}

	minReady := r.mdbSearch.GetMinMongotReadyReplicasForRouting()
	if sts.Status.ReadyReplicas < minReady {
		return nil
	}
	if err := r.markRoutingReady(ctx, unit.shardName); err != nil {
		return err
	}
	log.Infof("Marked shard %q routing-ready: %d of %d replicas ready, min required %d",
		unit.shardName, sts.Status.ReadyReplicas, ptr.Deref(sts.Spec.Replicas, 1), minReady)
	return nil
}

// markRoutingReady appends the shard to the routing-ready switch in the state
// ConfigMap, refreshing only the switch slice from the write's result.
func (r *MongoDBSearchReconcileHelper) markRoutingReady(ctx context.Context, shardName string) error {
	state, err := MutateSearchState(ctx, r.client, r.mdbSearch, func(s *SearchDeploymentState) bool {
		if slices.Contains(s.RoutingReadyMongotGroups, shardName) {
			return false
		}
		s.RoutingReadyMongotGroups = append(s.RoutingReadyMongotGroups, shardName)
		return true
	})
	if err != nil {
		return err
	}
	r.state.RoutingReadyMongotGroups = state.RoutingReadyMongotGroups
	return nil
}

// pruneRoutingReady drops switch entries for shards that no longer exist; live
// shards are never removed (the switch is one-way).
func (r *MongoDBSearchReconcileHelper) pruneRoutingReady(ctx context.Context, liveShardNames []string) error {
	state, err := MutateSearchState(ctx, r.client, r.mdbSearch, func(s *SearchDeploymentState) bool {
		pruned := slices.DeleteFunc(slices.Clone(s.RoutingReadyMongotGroups), func(name string) bool {
			return !slices.Contains(liveShardNames, name)
		})
		if len(pruned) == len(s.RoutingReadyMongotGroups) {
			return false
		}
		s.RoutingReadyMongotGroups = pruned
		return true
	})
	if err != nil {
		return err
	}
	r.state.RoutingReadyMongotGroups = state.RoutingReadyMongotGroups
	return nil
}

// cleanupStaleShardResources reaps the per-shard mongot resources of shards that no
// longer exist (shard scale-down): proxy Service, headless Service, ConfigMap, and the
// mongot StatefulSet — whose whenDeleted=Delete policy then cascades its PVC. For every
// live shard it rebuilds the expected resource names; anything we own carrying the
// matching scope label but not in those sets belongs to a removed shard and is deleted.
//
// It fans out over the central client and every member client; per-kind/per-cluster
// failures are best-effort — aggregated and retried next reconcile.
func (r *MongoDBSearchReconcileHelper) cleanupStaleShardResources(ctx context.Context, log *zap.SugaredLogger, clusters []clusterWork, units []reconcileUnit) error {
	// Per-kind expected-name sets. They are kept separate (rather than merged) because
	// shard names can be customer-provided: a stale shard named e.g. "x-svc" would yield
	// a StatefulSet name that collides with a live shard "x"'s headless Service name, and
	// a shared set would then wrongly preserve the stale StatefulSet.
	manageProxyServices := !r.mdbSearch.IsShardedUnmanagedLB()
	type resourceExpectations struct {
		proxy    map[string]bool
		headless map[string]bool
		sts      map[string]bool
		config   map[string]bool
		secrets  map[string]bool
	}
	// Operator-generated auth Secrets are never deleted by this stale-shard sweep
	// while the CR lives: they stay expected even after their auth mode is disabled,
	// and go away only when their shard, cluster, or the MongoDBSearch is removed.
	newExpectations := func() resourceExpectations {
		return resourceExpectations{
			proxy:    map[string]bool{},
			headless: map[string]bool{},
			sts:      map[string]bool{},
			config:   map[string]bool{},
			secrets: map[string]bool{
				r.mdbSearch.X509OperatorManagedSecret().Name:            true,
				r.mdbSearch.ScramClientCertOperatorManagedSecret().Name: true,
			},
		}
	}
	expectedByCluster := map[int]resourceExpectations{}
	workByIndex := map[int]clusterWork{}
	for _, cluster := range clusters {
		workByIndex[cluster.ClusterIndex] = cluster
		expectedByCluster[cluster.ClusterIndex] = newExpectations()
	}
	for _, unit := range units {
		expected := expectedByCluster[unit.clusterIndex]
		if manageProxyServices {
			expected.proxy[unit.proxySvc.Name] = true
			expected.proxy[r.mdbSearch.ProxyServiceNamespacedNameForCluster(unit.clusterIndex).Name] = true
		}
		expected.headless[unit.headlessSvc.Name] = true
		expected.sts[unit.stsName.Name] = true
		expected.config[unit.configMapName.Name] = true
		// Live units' ingress Secret names are always expected, even with TLS disabled:
		// disabling TLS never reaps generated Secrets while the CR lives (CR delete does).
		expected.secrets[unit.tlsResource.TLSOperatorSecretNamespacedName().Name] = true
		expectedByCluster[unit.clusterIndex] = expected
	}
	// Every sweep is scoped to this exact Search identity via the owner labels;
	// component labels further distinguish proxy and headless Services. Cluster
	// scoping comes from the expectations, which are keyed by cluster index.
	notExpected := func(expected map[string]bool) func(client.Object) bool {
		return func(obj client.Object) bool { return !expected[obj.GetName()] }
	}
	var errs error
	for index, expected := range expectedByCluster {
		work := workByIndex[index]
		if work.Client == nil {
			errs = errors.Join(errs, fmt.Errorf("no Kubernetes client registered for cleanup on cluster %q", work.ClusterName))
			continue
		}
		c, clusterName := work.Client, work.ClusterName
		errs = errors.Join(errs,
			deleteOwned(ctx, c, r.mdbSearch, clusterName, "StatefulSet", "", &appsv1.StatefulSetList{}, notExpected(expected.sts), log),
			deleteOwned(ctx, c, r.mdbSearch, clusterName, "headless Service", mongotComponent, &corev1.ServiceList{}, notExpected(expected.headless), log),
			deleteOwned(ctx, c, r.mdbSearch, clusterName, "ConfigMap", mongotComponent, &corev1.ConfigMapList{}, notExpected(expected.config), log),
			// Secrets: sweep only operator-generated name shapes (per-shard ingress
			// TLS and operator-managed auth Secrets). Customer-provided Secrets —
			// even ones carrying copied owner labels — never match.
			deleteOwned(ctx, c, r.mdbSearch, clusterName, "Secret", mongotComponent, &corev1.SecretList{}, func(obj client.Object) bool {
				return !expected.secrets[obj.GetName()] &&
					(isOperatorGeneratedServerTLSSecretName(r.mdbSearch, obj.GetName()) || isOperatorGeneratedClientAuthSecretName(r.mdbSearch, obj.GetName()))
			}, log),
		)
		if manageProxyServices {
			errs = errors.Join(errs,
				deleteOwned(ctx, c, r.mdbSearch, clusterName, "proxy Service", proxyServiceComponent, &corev1.ServiceList{}, notExpected(expected.proxy), log))
		}
	}
	return errs
}

func isOperatorGeneratedServerTLSSecretName(search *searchv1.MongoDBSearch, name string) bool {
	if name == search.TLSOperatorSecretNamespacedName().Name {
		return true
	}
	prefix := search.Name + "-search-"
	if !strings.HasPrefix(name, prefix) || !strings.HasSuffix(name, certificateKeySuffix) {
		return false
	}
	clusterIndex, shardName, found := strings.Cut(strings.TrimSuffix(strings.TrimPrefix(name, prefix), certificateKeySuffix), "-")
	index, err := strconv.Atoi(clusterIndex)
	return found && err == nil && index >= 0 && shardName != "" &&
		name == search.TLSOperatorSecretForClusterShard(index, shardName).Name
}

func isOperatorGeneratedClientAuthSecretName(search *searchv1.MongoDBSearch, name string) bool {
	return name == search.X509OperatorManagedSecret().Name ||
		name == search.ScramClientCertOperatorManagedSecret().Name
}

// ensureKeyfileModification returns the keyfile StatefulSet modification if wireproto is enabled.
// Returns (NOOP, nil, true) if wireproto is disabled.
// Returns (nil, status, false) if the keyfile is not ready and reconciliation should stop.
func (r *MongoDBSearchReconcileHelper) ensureKeyfileModification(ctx context.Context, log *zap.SugaredLogger) (statefulset.Modification, workflow.Status, bool) {
	if !r.mdbSearch.IsWireprotoEnabled() {
		return statefulset.NOOP(), nil, true
	}
	mod, err := r.ensureSourceKeyfile(ctx, log)
	if apierrors.IsNotFound(err) {
		return nil, workflow.Pending("Waiting for keyfile secret to be created"), false
	} else if err != nil {
		return nil, workflow.Failed(err), false
	}
	return mod, nil, true
}

// ensureSourceKeyfile is called only if the wireproto server is enabled, to set up the keyfile necessary for authentication.
func (r *MongoDBSearchReconcileHelper) ensureSourceKeyfile(ctx context.Context, log *zap.SugaredLogger) (statefulset.Modification, error) {
	keyfileSecretName := kube.ObjectKey(r.mdbSearch.GetNamespace(), r.db.KeyfileSecretName())
	keyfileSecret := &corev1.Secret{}
	if err := r.client.Get(ctx, keyfileSecretName, keyfileSecret); err != nil {
		return nil, err
	}

	return statefulset.Apply(
		// make sure mongot pods get restarted if the keyfile changes
		statefulset.WithPodSpecTemplate(podtemplatespec.WithAnnotations(
			map[string]string{
				"keyfileHash": hashBytes(keyfileSecret.Data[MongotKeyfileFilename]),
			},
		)),
		CreateKeyfileModificationFunc(r.db.KeyfileSecretName()),
	), nil
}

// validatePerShardTLSSecrets validates that all per-(cluster, shard) TLS source secrets exist.
// Returns workflow.OK() if TLS is not configured, in shared mode, or all secrets exist.
// Returns workflow.Pending if any secret is missing (expected to be created).
// Returns workflow.Failed on other errors.
// Clusters with no registered client are skipped: the reconcile skips them everywhere.
func (r *MongoDBSearchReconcileHelper) validatePerShardTLSSecrets(ctx context.Context, log *zap.SugaredLogger, shardNames []string) workflow.Status {
	if r.mdbSearch.Spec.Security.TLS == nil {
		return workflow.OK()
	}

	if r.mdbSearch.CertificateKeySecretName() {
		return workflow.Failed(xerrors.New("spec.security.tls.certificateKeySecretRef is not supported for sharded clusters, use spec.security.tls.certsSecretPrefix instead"))
	}

	var validationErrs error
	var worstPhase status.Phase
	warnedMissing := map[string]bool{}
	for _, w := range r.buildShardedWorkList(shardNames) {
		if w.Client == nil {
			// Unregistered cluster: skipped by the whole reconcile, not validated.
			if !warnedMissing[w.ClusterName] {
				warnedMissing[w.ClusterName] = true
				log.Warnf("Member cluster %q not registered with the operator; skipping it", w.ClusterName)
			}
			continue
		}
		var validationStatus workflow.Status
		secretNsName := r.mdbSearch.TLSSecretForClusterShard(w.ClusterIndex, w.ShardName)
		tlsSecret := &corev1.Secret{}
		err := w.Client.Get(ctx, secretNsName, tlsSecret)
		if apierrors.IsNotFound(err) {
			log.Infof("Waiting for per-shard TLS secret %s to be created", secretNsName)
			validationStatus = workflow.Pending("Waiting for TLS secret %s for shard %s to be created", secretNsName.Name, w.ShardName)
		} else if err != nil {
			validationStatus = workflow.Failed(xerrors.Errorf("failed to get TLS secret %s for shard %s: %w", secretNsName.Name, w.ShardName, err))
		} else {
			validationStatus = workflow.OK()
		}
		worstPhase = searchv1.WorstOfPhase(worstPhase, validationStatus.Phase())
		if !validationStatus.IsOK() {
			validationErrs = errors.Join(validationErrs, fmt.Errorf(
				"cluster %q shard %q: %s",
				w.ClusterName,
				w.ShardName,
				MessageFromStatus(validationStatus),
			))
		}
	}

	if validationErrs != nil {
		if worstPhase == status.PhaseFailed {
			return workflow.Failed(validationErrs)
		}
		return workflow.Pending("%s", validationErrs)
	}
	return workflow.OK()
}

func (r *MongoDBSearchReconcileHelper) searchImageAndVersion() (string, string) {
	imageVersion := r.mdbSearch.Spec.Version
	if imageVersion == "" {
		imageVersion = r.operatorSearchConfig.SearchVersion
	}
	return fmt.Sprintf("%s/%s", r.operatorSearchConfig.SearchRepo, r.operatorSearchConfig.SearchName), imageVersion
}

func (r *MongoDBSearchReconcileHelper) createOrUpdateStatefulSet(ctx context.Context, log *zap.SugaredLogger, kubeClient kubernetesClient.Client, stsName types.NamespacedName, ownerReferences []metav1.OwnerReference, modifications ...statefulset.Modification) (*appsv1.StatefulSet, error) {
	sts := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: stsName.Name, Namespace: stsName.Namespace}}
	op, err := controllerutil.CreateOrUpdate(ctx, kubeClient, sts, func() error {
		statefulset.Apply(modifications...)(sts)
		sts.OwnerReferences = ownerReferences
		return nil
	})
	if err != nil {
		return nil, xerrors.Errorf("error creating/updating search statefulset %v: %w", stsName, err)
	}

	log.Debugf("Search statefulset %s CreateOrUpdate result: %s", stsName, op)

	return sts, nil
}

func (r *MongoDBSearchReconcileHelper) ensureSearchService(ctx context.Context, log *zap.SugaredLogger, kubeClient kubernetesClient.Client, svcName types.NamespacedName, desired corev1.Service) error {
	svc := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: svcName.Name, Namespace: svcName.Namespace}}
	op, err := controllerutil.CreateOrUpdate(ctx, kubeClient, svc, func() error {
		resourceVersion := svc.ResourceVersion
		existingClusterIP := svc.Spec.ClusterIP
		*svc = desired
		svc.ResourceVersion = resourceVersion
		// Preserve the assigned ClusterIP for non-headless Services.
		// Kubernetes assigns a ClusterIP on creation and it is immutable.
		// For headless Services (desired.Spec.ClusterIP == "None"), this is a no-op.
		if desired.Spec.ClusterIP == "" && existingClusterIP != "" {
			svc.Spec.ClusterIP = existingClusterIP
		}
		return nil
	})
	if err != nil {
		return xerrors.Errorf("error creating/updating search service %v: %w", svcName, err)
	}

	log.Debugf("Updated search service %v: %s", svcName, op)

	return nil
}

// ensureMongotConfig creates or updates the mongot ConfigMap. When
// auto-embedding is configured, generates leader/follower config files plus
// pod-name role keys.
func (r *MongoDBSearchReconcileHelper) ensureMongotConfig(ctx context.Context, log *zap.SugaredLogger, kubeClient kubernetesClient.Client, cmName types.NamespacedName, stsName, clusterName string, ownerReferences []metav1.OwnerReference, replicas int, modifications ...mongot.Modification) (string, error) {
	usePerPodConfig := r.mdbSearch.HasAutoEmbedding()

	mongotConfig := mongot.Config{}
	mongot.Apply(modifications...)(&mongotConfig)

	perCluster, err := r.mdbSearch.EffectiveClusterFor(clusterName)
	if err != nil {
		return "", err
	}
	configEntries, keysToRemove, err := buildMongotConfigMapEntries(mongotConfig, perCluster.AdvancedMongotConfigs.ToMap(), usePerPodConfig, stsName, replicas)
	if err != nil {
		return "", err
	}

	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: cmName.Name, Namespace: cmName.Namespace}, Data: map[string]string{}}
	op, err := controllerutil.CreateOrUpdate(ctx, kubeClient, cm, func() error {
		resourceVersion := cm.ResourceVersion
		for key, data := range configEntries {
			cm.Data[key] = string(data)
		}
		// Remove stale keys left over from config mode transitions (single↔per-pod).
		// When switching from per-pod to single config, the leader/follower files and
		// pod-name role keys are no longer needed (and vice versa for config.yml).
		for _, key := range keysToRemove {
			delete(cm.Data, key)
		}
		if cm.Labels == nil {
			cm.Labels = map[string]string{}
		}
		cm.Labels[componentLabelKey] = mongotComponent
		maps.Copy(cm.Labels, searchOwnerLabels(r.mdbSearch))
		cm.ResourceVersion = resourceVersion
		cm.OwnerReferences = ownerReferences
		return nil
	})
	if err != nil {
		return "", err
	}

	configHash := computeConfigHash(configEntries)
	log.Debugf("Updated mongot config ConfigMap %v (%s) with keys: %v", cmName, op, configEntryKeys(configEntries))

	return configHash, nil
}

// buildMongotConfigMapEntries builds the ConfigMap data entries for mongot.
//
// Single-config mode (no auto-embedding):
//
//	config.yml: <mongot config>
//
// Per-pod config mode (auto-embedding enabled):
//
//	config-leader.yml:   <mongot config with IsAutoEmbeddingViewWriter: true>
//	config-follower.yml: <mongot config with IsAutoEmbeddingViewWriter: false>
//	{stsName}-0:         "leader"
//	{stsName}-1:         "follower"
//	{stsName}-N:         "follower"
func buildMongotConfigMapEntries(config mongot.Config, advancedConfigs map[string]any, usePerPodConfig bool, stsName string, replicas int) (map[string][]byte, []string, error) {
	if usePerPodConfig {
		return buildPerPodConfigEntries(config, advancedConfigs, stsName, replicas)
	}
	return buildSingleConfigEntry(config, advancedConfigs, stsName, replicas)
}

// buildPerPodConfigEntries creates leader (pod-0) and follower configs with pod-name role keys.
func buildPerPodConfigEntries(config mongot.Config, advancedConfigs map[string]any, stsName string, replicas int) (map[string][]byte, []string, error) {
	leaderData, err := marshalMongotConfig(config, advancedConfigs)
	if err != nil {
		return nil, nil, err
	}

	followerConfig := config
	if config.Embedding != nil {
		embeddingCopy := *config.Embedding
		embeddingCopy.IsAutoEmbeddingViewWriter = new(false)
		followerConfig.Embedding = &embeddingCopy
	}
	followerData, err := marshalMongotConfig(followerConfig, advancedConfigs)
	if err != nil {
		return nil, nil, err
	}

	entries := map[string][]byte{
		MongotConfigLeaderFilename:   leaderData,
		MongotConfigFollowerFilename: followerData,
	}

	for i := range replicas {
		podName := fmt.Sprintf("%s-%d", stsName, i)
		if i == 0 {
			entries[podName] = []byte("leader")
		} else {
			entries[podName] = []byte("follower")
		}
	}

	keysToRemove := []string{MongotConfigFilename}
	return entries, keysToRemove, nil
}

// marshalMongotConfig renders the mongot config YAML. The cluster's
// advancedMongotConfigs is an opaque block placed verbatim under the
// "advancedConfigs" key; operator-generated sections are never touched.
func marshalMongotConfig(config mongot.Config, advancedConfigs map[string]any) ([]byte, error) {
	if len(advancedConfigs) == 0 {
		return yaml.Marshal(config)
	}

	merged, err := maputil.StructToMap(config)
	if err != nil {
		return nil, err
	}
	merged["advancedConfigs"] = advancedConfigs
	return yaml.Marshal(merged)
}

func buildSingleConfigEntry(config mongot.Config, advancedConfigs map[string]any, stsName string, replicas int) (map[string][]byte, []string, error) {
	data, err := marshalMongotConfig(config, advancedConfigs)
	if err != nil {
		return nil, nil, err
	}

	entries := map[string][]byte{MongotConfigFilename: data}
	keysToRemove := []string{MongotConfigLeaderFilename, MongotConfigFollowerFilename}
	for i := range replicas {
		keysToRemove = append(keysToRemove, fmt.Sprintf("%s-%d", stsName, i))
	}
	return entries, keysToRemove, nil
}

// computeConfigHash hashes config file contents only; pod-name keys are excluded
// since scaling changes don't require existing pods to restart.
func computeConfigHash(entries map[string][]byte) string {
	var allData []byte
	for _, key := range []string{MongotConfigFilename, MongotConfigLeaderFilename, MongotConfigFollowerFilename} {
		if data, ok := entries[key]; ok {
			allData = append(allData, data...)
		}
	}
	return hashBytes(allData)
}

func configEntryKeys(entries map[string][]byte) []string {
	keys := make([]string, 0, len(entries))
	for k := range entries {
		keys = append(keys, k)
	}
	return keys
}

// mongotServicePorts returns the common service ports (grpc, prometheus, healthcheck) for any mongot deployment.
func mongotServicePorts(search *searchv1.MongoDBSearch) []corev1.ServicePort {
	ports := []corev1.ServicePort{
		{
			Name:       "mongot-grpc",
			Protocol:   corev1.ProtocolTCP,
			Port:       search.GetMongotGrpcPort(),
			TargetPort: intstr.FromInt32(search.GetMongotGrpcPort()),
		},
	}

	if prometheus := search.Spec.Observability.Prometheus; prometheus.IsEnabled() {
		ports = append(ports, corev1.ServicePort{
			Name:       "prometheus",
			Protocol:   corev1.ProtocolTCP,
			Port:       prometheus.GetPort(),
			TargetPort: intstr.FromInt32(prometheus.GetPort()),
		})
	}

	ports = append(ports, corev1.ServicePort{
		Name:       "healthcheck",
		Protocol:   corev1.ProtocolTCP,
		Port:       search.GetMongotHealthCheckPort(),
		TargetPort: intstr.FromInt32(search.GetMongotHealthCheckPort()),
	})

	return ports
}

const (
	appLabelKey           = "app"
	shardLabelKey         = "shard"
	componentLabelKey     = khandler.MongoDBSearchComponentLabel
	proxyServiceComponent = "search-proxy"
	// mongotComponent is the component-label value on the per-shard mongot headless
	// Service and ConfigMap (the StatefulSet is swept by owner label instead).
	mongotComponent = "mongot"

	// certificateKeySuffix is the trailing segment of operator-generated
	// per-shard ingress TLS Secret names.
	certificateKeySuffix = "-certificate-key"

	nameLabelKey       = "app.kubernetes.io/name"
	managedByLabelKey  = "app.kubernetes.io/managed-by"
	voyageAILabelValue = "voyageai"
	operatorLabelValue = "mongodb-kubernetes-operator"
)

// mongotPodLabels returns the labels of mongot pods; an empty shardName means a non-sharded source.
func mongotPodLabels(search *searchv1.MongoDBSearch, clusterIndex int, shardName string) map[string]string {
	if shardName == "" {
		return map[string]string{appLabelKey: search.SearchServiceNamespacedNameForCluster(clusterIndex).Name}
	}
	return map[string]string{
		appLabelKey:   search.MongotStatefulSetForClusterShard(clusterIndex, shardName).Name,
		shardLabelKey: shardName,
	}
}

// MongotPodSelector returns a label selector matching all mongot pods of a MongoDBSearch in one member cluster.
func MongotPodSelector(search *searchv1.MongoDBSearch, clusterIndex int, shardNames []string) (string, error) {
	if len(shardNames) == 0 {
		return labels.SelectorFromSet(mongotPodLabels(search, clusterIndex, "")).String(), nil
	}
	apps := make([]string, len(shardNames))
	for i, shardName := range shardNames {
		apps[i] = mongotPodLabels(search, clusterIndex, shardName)[appLabelKey]
	}
	req, err := labels.NewRequirement(appLabelKey, selection.In, apps)
	if err != nil {
		return "", fmt.Errorf("failed to build mongot pod selector: %w", err)
	}
	return labels.NewSelector().Add(*req).String(), nil
}

// serviceMetadata returns a Service's labels and annotations: the user metadata from cfg
// with operatorLabels applied last, so user labels can never override the operator's
// identity labels (which the resource sweep selects on).
func serviceMetadata(cfg *v1.ServiceConfiguration, operatorLabels map[string]string) (map[string]string, map[string]string) {
	if cfg == nil {
		return operatorLabels, nil
	}
	return merge.StringToStringMap(cfg.MetadataWrapper.Labels, operatorLabels), merge.StringToStringMap(nil, cfg.MetadataWrapper.Annotations)
}

// buildHeadlessService builds a headless Service for a reconcile unit. All topology-specific
// behavior comes from the unit's explicit fields — no branching on "is this a shard?".
func buildHeadlessService(search *searchv1.MongoDBSearch, unit reconcileUnit) corev1.Service {
	svcLabels := map[string]string{
		appLabelKey:       unit.headlessSvc.Name,
		componentLabelKey: mongotComponent,
	}
	maps.Copy(svcLabels, unit.additionalSvcLabels)
	maps.Copy(svcLabels, searchOwnerLabels(search))
	svcLabels, annotations := serviceMetadata(unit.sizing.Service, svcLabels)

	serviceBuilder := service.Builder().
		SetName(unit.headlessSvc.Name).
		SetNamespace(unit.headlessSvc.Namespace).
		SetLabels(svcLabels).
		SetAnnotations(annotations).
		SetSelector(map[string]string{appLabelKey: unit.podLabels[appLabelKey]}).
		SetClusterIP("None").
		SetServiceType(corev1.ServiceTypeClusterIP).
		SetOwnerReferences(unit.ownerReferences)

	for i := range unit.extraHeadlessPorts {
		serviceBuilder.AddPort(&unit.extraHeadlessPorts[i])
	}

	for _, port := range mongotServicePorts(search) {
		serviceBuilder.AddPort(&port)
	}

	return serviceBuilder.Build()
}

// buildProxyService builds the stable proxy Service for a reconcile unit (RS or per-shard).
// The selector flips to Envoy only after the LB substatus reports Ready, so
// traffic keeps flowing to mongot directly while Envoy is deploying. Selector
// uses LoadBalancerDeploymentNameForCluster(unit.clusterIndex) to match
// per-cluster Envoy pod labels.
func buildProxyService(search *searchv1.MongoDBSearch, unit reconcileUnit) corev1.Service {
	var selector map[string]string
	if search.IsLBModeManaged() && search.IsLoadBalancerReady() {
		selector = map[string]string{appLabelKey: search.LoadBalancerDeploymentNameForCluster(unit.clusterIndex)}
	} else {
		selector = map[string]string{appLabelKey: unit.podLabels[appLabelKey]}
	}

	labels := map[string]string{
		appLabelKey:       unit.proxySvc.Name,
		componentLabelKey: proxyServiceComponent,
	}
	maps.Copy(labels, unit.additionalSvcLabels)
	maps.Copy(labels, searchOwnerLabels(search))
	labels, annotations := serviceMetadata(unit.sizing.Service, labels)

	targetPort := search.GetEffectiveMongotPort()

	serviceBuilder := service.Builder().
		SetName(unit.proxySvc.Name).
		SetNamespace(unit.proxySvc.Namespace).
		SetLabels(labels).
		SetAnnotations(annotations).
		SetSelector(selector).
		SetServiceType(corev1.ServiceTypeClusterIP).
		SetOwnerReferences(unit.ownerReferences)

	serviceBuilder.AddPort(&corev1.ServicePort{
		// Named "mongot-grpc" (not "grpc") so Istio classifies the port as opaque
		// TCP rather than HTTP/2: mongod speaks application-level (m)TLS gRPC to
		// Envoy here, and a "grpc"-prefixed name makes the sidecar route it through
		// its HTTP/2 path, breaking the TLS handshake. Matches mongotServicePorts.
		Name:       "mongot-grpc",
		Protocol:   corev1.ProtocolTCP,
		Port:       search.GetEffectiveMongotPort(),
		TargetPort: intstr.FromInt32(targetPort),
	})

	return serviceBuilder.Build()
}

// buildClusterLevelProxyService builds the shard-agnostic proxy Service used by mongos.
// Selector: Envoy pool when managed LB is ready, else the first shard's mongot pool.
// Callers must skip when managed LB is configured but not yet ready.
func buildClusterLevelProxyService(search *searchv1.MongoDBSearch, res clusterLevelResource) corev1.Service {
	var selector map[string]string
	if search.IsLBModeManaged() && search.IsLoadBalancerReady() {
		selector = map[string]string{appLabelKey: search.LoadBalancerDeploymentNameForCluster(res.clusterIndex)}
	} else {
		selector = map[string]string{appLabelKey: res.fallbackPodLabel}
	}

	labels := map[string]string{
		appLabelKey:       res.svcName.Name,
		componentLabelKey: proxyServiceComponent,
	}
	maps.Copy(labels, searchOwnerLabels(search))
	labels, annotations := serviceMetadata(res.serviceConfig, labels)

	targetPort := search.GetEffectiveMongotPort()

	svcBuilder := service.Builder().
		SetName(res.svcName.Name).
		SetNamespace(res.svcName.Namespace).
		SetLabels(labels).
		SetAnnotations(annotations).
		SetSelector(selector).
		SetServiceType(corev1.ServiceTypeClusterIP).
		SetOwnerReferences(res.ownerReferences)

	svcBuilder.AddPort(&corev1.ServicePort{
		// "mongot-grpc" keeps Istio from L7-classifying this port (see buildProxyService).
		Name:       "mongot-grpc",
		Protocol:   corev1.ProtocolTCP,
		Port:       search.GetEffectiveMongotPort(),
		TargetPort: intstr.FromInt32(targetPort),
	})

	return svcBuilder.Build()
}

// EnsureEmbeddingAPIKeySecret makes sure that the scret that is provided in MDBSearch resource
// for embedding model's keys is present and has expected keys.
func ensureEmbeddingAPIKeySecret(ctx context.Context, client secret.Getter, secretObj client.ObjectKey) (string, error) {
	data, err := secret.ReadByteData(ctx, client, secretObj)
	if err != nil {
		return "", err
	}

	if _, ok := data[indexingKeyName]; !ok {
		return "", fmt.Errorf(`required key "%s" is not present in the Secret %s/%s`, indexingKeyName, secretObj.Namespace, secretObj.Name)
	}
	if _, ok := data[queryKeyName]; !ok {
		return "", fmt.Errorf(`required key "%s" is not present in the Secret %s/%s`, queryKeyName, secretObj.Namespace, secretObj.Name)
	}

	d, err := json.Marshal(data)
	if err != nil {
		return "", err
	}

	return hashBytes(d), nil
}

// ensureEmbeddingConfig returns the mongot config and stateful set modification function based on the values provided in the search CR, it
// also returns the hash of the secret that has the embedding API keys so that if the keys are changed the search pod is automatically restarted.
func (r *MongoDBSearchReconcileHelper) ensureEmbeddingConfig(ctx context.Context, log *zap.SugaredLogger) (mongot.Modification, statefulset.Modification, error) {
	ae := r.mdbSearch.Spec.AutoEmbedding
	if ae == nil {
		return mongot.NOOP(), statefulset.NOOP(), nil
	}

	// The API key secret is optional only when the provider endpoint refers to an
	// in-cluster VoyageAI service (ai.mongodb.com), which authenticates at the
	// network layer rather than via API keys. For any external provider it is required.
	// The endpoint detection (a Service lookup) only matters when no secret is given,
	// so it is skipped when one is — keeping the secret path free of Service lookups.
	hasAPIKeySecret := ae.EmbeddingModelAPIKeySecret.Name != ""

	apiKeySecretHash := ""
	if hasAPIKeySecret {
		var err error
		apiKeySecretHash, err = ensureEmbeddingAPIKeySecret(ctx, r.client, client.ObjectKey{
			Name:      ae.EmbeddingModelAPIKeySecret.Name,
			Namespace: r.mdbSearch.Namespace,
		})
		if err != nil {
			return nil, nil, err
		}
	} else {
		internal, err := r.isInternalVoyageAIEndpoint(ctx, ae.ProviderEndpoint)
		if err != nil {
			return nil, nil, err
		}
		if !internal {
			return nil, nil, xerrors.Errorf("spec.autoEmbedding.embeddingModelAPIKeySecret is required unless spec.autoEmbedding.providerEndpoint refers to an in-cluster VoyageAI service")
		}
	}

	autoEmbeddingViewWriterTrue := true
	mongotModification := func(config *mongot.Config) {
		config.Embedding = &mongot.EmbeddingConfig{
			// mongot mandates the key files at bootstrap even when the provider ignores
			// them, so the paths are always set. For the internal VoyageAI case the
			// operator writes placeholder files (see below).
			IndexingKeyFile: fmt.Sprintf("%s/%s", embeddingKeyFilePath, indexingKeyName),
			QueryKeyFile:    fmt.Sprintf("%s/%s", embeddingKeyFilePath, queryKeyName),
		}

		// Since MCK right now installs search with one replica only it's safe to alway set IsAutoEmbeddingViewWriter to true.
		// Once we start supporting multiple mongot instances, we need to figure this out and then set here.
		config.Embedding.IsAutoEmbeddingViewWriter = &autoEmbeddingViewWriterTrue

		if ae.ProviderEndpoint != "" {
			config.Embedding.ProviderEndpoint = ae.ProviderEndpoint
		}
	}

	emptyDirVolume := statefulset.CreateVolumeFromEmptyDir(apiKeysTempVolumeName)
	emptyDirVolumeMount := statefulset.CreateVolumeMount(apiKeysTempVolumeName, embeddingKeyFilePath)

	if !hasAPIKeySecret {
		// Internal VoyageAI endpoint: no user secret. The in-cluster VoyageAI server
		// authenticates at the network layer and ignores API keys, but mongot still
		// requires the key files to exist. Write placeholder files into the emptyDir.
		stsModification := statefulset.WithPodSpecTemplate(podtemplatespec.Apply(
			podtemplatespec.WithVolume(emptyDirVolume),
			podtemplatespec.WithVolumeMounts(MongotContainerName, emptyDirVolumeMount),
			podtemplatespec.WithContainer(MongotContainerName, setupMongotContainerArgsForFakeAPIKeys()),
		))
		return mongotModification, stsModification, nil
	}

	readOnlyByOwnerPermission := int32(400)
	apiKeyVolume := statefulset.CreateVolumeFromSecret(embeddingKeyVolumeName, ae.EmbeddingModelAPIKeySecret.Name, statefulset.WithSecretDefaultMode(&readOnlyByOwnerPermission))
	apiKeyVolumeMount := statefulset.CreateVolumeMount(embeddingKeyVolumeName, apiKeysTempVolumeMount, statefulset.WithReadOnly(true))

	stsModification := statefulset.WithPodSpecTemplate(podtemplatespec.Apply(
		podtemplatespec.WithVolume(apiKeyVolume),
		podtemplatespec.WithVolumeMounts(MongotContainerName, apiKeyVolumeMount),
		podtemplatespec.WithVolume(emptyDirVolume),
		podtemplatespec.WithVolumeMounts(MongotContainerName, emptyDirVolumeMount),
		podtemplatespec.WithContainer(MongotContainerName, setupMongotContainerArgsForAPIKeys()),
		podtemplatespec.WithAnnotations(map[string]string{
			autoEmbeddingDetailsAnnKey: apiKeySecretHash,
		}),
	))
	return mongotModification, stsModification, nil
}

// isInternalVoyageAIEndpoint reports whether the given provider endpoint URL points
// at an in-cluster VoyageAI Service (ai.mongodb.com) managed by this operator. The
// host is parsed into a Service name/namespace (<svc>[.<ns>[.svc...]]) and the
// backing Service is checked for the VoyageAI operator labels. A non-cluster host,
// a missing Service, or a Service without those labels is treated as external.
func (r *MongoDBSearchReconcileHelper) isInternalVoyageAIEndpoint(ctx context.Context, endpoint string) (bool, error) {
	if endpoint == "" {
		return false, nil
	}
	u, err := url.Parse(endpoint)
	if err != nil || u.Hostname() == "" {
		return false, nil
	}
	host := u.Hostname()
	if net.ParseIP(host) != nil {
		return false, nil
	}

	// The host is assumed to be cluster-internal Service DNS of the form
	// <svc>[.<ns>[.svc[.cluster.local]]]. A bare name resolves to this resource's
	// namespace. External hostnames (e.g. api.voyageai.com) fall through to the
	// Service lookup below and are rejected as not-found / not VoyageAI-labelled.
	parts := strings.Split(host, ".")
	svcName := parts[0]
	svcNamespace := r.mdbSearch.Namespace
	if len(parts) >= 2 {
		svcNamespace = parts[1]
	}

	svc := &corev1.Service{}
	if err := r.client.Get(ctx, client.ObjectKey{Name: svcName, Namespace: svcNamespace}, svc); err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, xerrors.Errorf("failed to resolve embedding provider Service %s/%s: %w", svcNamespace, svcName, err)
	}

	return svc.Labels[nameLabelKey] == voyageAILabelValue &&
		svc.Labels[managedByLabelKey] == operatorLabelValue, nil
}

// setupMongotContainerArgsForFakeAPIKeys writes placeholder embedding key files
// for the internal-VoyageAI case. The in-cluster VoyageAI server ignores API keys
// (it authenticates at the network layer), but mongot fails to bootstrap unless the
// key files exist, so the operator fabricates them with 0400 permissions.
func setupMongotContainerArgsForFakeAPIKeys() container.Modification {
	return prependCommand(fakeAPIKeysCommand(embeddingKeyFilePath))
}

func fakeAPIKeysCommand(destFilePath string) string {
	return fmt.Sprintf(`
printf 'internal' > %[1]s/%[2]s
printf 'internal' > %[1]s/%[3]s
chmod 0400 %[1]s/%[2]s %[1]s/%[3]s
`, destFilePath, queryKeyName, indexingKeyName)
}

func setupMongotContainerArgsForAPIKeys() container.Modification {
	// Since API keys are expected to have 0400 permission, add the arg into the search container to make
	// sure we copy the api keys from temp location (apiKeysTempVolumeMount) to correct location (embeddingKeyFilePath)
	// with correct permissions.
	// Directly setting the permission in the volume doesn't work because volumes are mounted as symlinks and they would have diff permissions,
	// using subpath kind of resolves the probelm but because of fsGroup that we set K8s makes sure that the file is group readable,
	// and that's why the file permissions still don't become 0400 (it's -r--r-----). That's why copying is necessary.
	return prependCommand(sensitiveFilePermissionsForAPIKeys(apiKeysTempVolumeMount, embeddingKeyFilePath, "0400"))
}

// ensureIngressTlsConfig processes TLS configuration for any mongot deployment.
// For non-sharded deployments, pass r.mdbSearch as the tlsResource.
// For sharded deployments, pass a perShardTLSResource adapter.
func (r *MongoDBSearchReconcileHelper) ensureIngressTlsConfig(ctx context.Context, kubeClient kubernetesClient.Client, tlsResource tls.TLSConfigurableResource, labels map[string]string, ownerReferences []metav1.OwnerReference) (mongot.Modification, statefulset.Modification, error) {
	if r.mdbSearch.Spec.Security.TLS == nil {
		return mongot.NOOP(), removeMongotVolumesAndMounts("tls", "grpc-key-password"), nil
	}

	certFileName, err := tls.EnsureTLSSecret(ctx, kubeClient, tlsResource, labels, ownerReferences)
	if err != nil {
		return nil, nil, err
	}

	// The gRPC server key may be password-encrypted; the password lives in a dedicated secret
	// (spec.security.tls.keyFilePasswordSecretRef), key "keyFilePassword".
	keyPasswordSecret := r.mdbSearch.GrpcKeyFilePasswordSecret()
	hasKeyPassword := false
	if keyPasswordSecret.Name != "" {
		if _, err := secret.ReadKey(ctx, kubeClient, KeyFilePasswordSecretKey, keyPasswordSecret); err != nil {
			return nil, nil, xerrors.Errorf("reading gRPC keyFilePassword secret %s: %w", keyPasswordSecret.Name, err)
		}
		hasKeyPassword = true
	}

	mongotModification := func(config *mongot.Config) {
		certPath := tls.OperatorSecretMountPath + certFileName //nolint:staticcheck // SA4006 false positive on go1.26 new(expr)
		config.Server.Grpc.TLS.Mode = mongot.ConfigTLSModeTLS
		config.Server.Grpc.TLS.CertificateKeyFile = new(certPath)
		if hasKeyPassword {
			config.Server.Grpc.TLS.CertificateKeyFilePasswordFile = new(TempGrpcKeyPasswordPath)
		}
		if config.Server.Wireproto != nil {
			config.Server.Wireproto.TLS.Mode = mongot.ConfigTLSModeTLS
			config.Server.Wireproto.TLS.CertificateKeyFile = new(certPath)
		}
	}

	tlsSecret := tlsResource.TLSOperatorSecretNamespacedName()
	tlsVolume := statefulset.CreateVolumeFromSecret("tls", tlsSecret.Name)
	tlsVolumeMount := statefulset.CreateVolumeMount("tls", tls.OperatorSecretMountPath, statefulset.WithReadOnly(true))

	volumeMounts := []corev1.VolumeMount{tlsVolumeMount}
	volumes := []podtemplatespec.Modification{podtemplatespec.WithVolume(tlsVolume)}
	var containerMods []container.Modification

	if hasKeyPassword {
		keyPasswordVolume := statefulset.CreateVolumeFromSecret("grpc-key-password", keyPasswordSecret.Name)
		keyPasswordVolumeMount := statefulset.CreateVolumeMount("grpc-key-password", GrpcKeyPasswordMountPath,
			statefulset.WithReadOnly(true), statefulset.WithSubPath(KeyFilePasswordSecretKey))

		volumeMounts = append(volumeMounts, keyPasswordVolumeMount)
		volumes = append(volumes, podtemplatespec.WithVolume(keyPasswordVolume))
		containerMods = append(containerMods, prependCommand(sensitiveFilePermissionsWorkaround(GrpcKeyPasswordMountPath, TempGrpcKeyPasswordPath, "0600")))
	}

	containerMods = append(containerMods, container.WithVolumeMounts(volumeMounts))

	statefulsetModification := statefulset.WithPodSpecTemplate(podtemplatespec.Apply(
		append(volumes, podtemplatespec.WithContainer(MongotContainerName, container.Apply(
			containerMods...,
		)))...,
	))

	return mongotModification, statefulsetModification, nil
}

// x509AuthResource adapts MongoDBSearch to provide x509 client cert secret names.
// It implements the tls.TLSConfigurableResource interface for use with tls.EnsureTLSSecret.
type x509AuthResource struct {
	*searchv1.MongoDBSearch
}

func (x *x509AuthResource) TLSSecretNamespacedName() types.NamespacedName {
	return x.X509ClientCertSecret()
}

func (x *x509AuthResource) TLSOperatorSecretNamespacedName() types.NamespacedName {
	return x.X509OperatorManagedSecret()
}

// ensureX509ClientCertConfig processes x509 client certificate configuration for the sync source in case of mongot to mongod communication.
// When x509 is configured, it replaces username/password auth with x509 certificate auth.
func (r *MongoDBSearchReconcileHelper) ensureX509ClientCertConfig(ctx context.Context, kubeClient kubernetesClient.Client, labels map[string]string, ownerReferences []metav1.OwnerReference) (mongot.Modification, statefulset.Modification, error) {
	removeX509Volumes := removeMongotVolumesAndMounts("x509-client-cert", "x509-key-password")
	if !r.mdbSearch.IsX509Auth() {
		return mongot.NOOP(), removeX509Volumes, nil
	}

	sourceTLSConfig := r.db.TLSConfig()
	// in this https://docs.google.com/document/d/11xdolqdUR2Ht107AbxO5VKW658ytl6rPoJlYYc36ufE/edit?tab=t.0#heading=h.xpj7eo2nhgir document
	// it's mentioned that tls=true is required for x509 auth.
	if sourceTLSConfig == nil {
		return nil, nil, xerrors.New("tls must be enabled for syncSource to enable x509 auth for search resource")
	}

	x509Resource := &x509AuthResource{MongoDBSearch: r.mdbSearch}
	certFileName, err := tls.EnsureTLSSecret(ctx, kubeClient, x509Resource, labels, ownerReferences)
	if err != nil {
		return nil, nil, err
	}

	certPath := X509ClientCertOperatorMountPath + certFileName //nolint:staticcheck // SA4006 false positive on go1.26 new(expr)

	// The x509 client key may be password-encrypted; the password lives in a dedicated secret
	// (spec.source.x509.keyFilePasswordSecretRef), key "keyFilePassword".
	keyPasswordSecret := r.mdbSearch.X509KeyFilePasswordSecret()
	hasKeyPassword := false
	if keyPasswordSecret.Name != "" {
		if _, err := secret.ReadKey(ctx, kubeClient, KeyFilePasswordSecretKey, keyPasswordSecret); err != nil {
			return nil, nil, xerrors.Errorf("reading x509 keyFilePassword secret %s: %w", keyPasswordSecret.Name, err)
		}
		hasKeyPassword = true
	}

	crlFile := r.crlFilePath()

	mongotModification := func(config *mongot.Config) {
		config.SyncSource.ReplicaSet.ScramAuth = nil
		config.SyncSource.ReplicaSet.X509 = &mongot.ConfigX509{
			TLSCertificateKeyFile:    new(certPath),
			CertificateAuthorityFile: new(tls.CAMountPath + sourceTLSConfig.CAFileName),
			CRLFile:                  crlFile,
		}
		if hasKeyPassword {
			config.SyncSource.ReplicaSet.X509.TLSCertificateKeyFilePasswordFile = new(TempX509KeyPasswordPath)
		}

		if config.SyncSource.Router != nil {
			config.SyncSource.Router.ScramAuth = nil
			config.SyncSource.Router.X509 = &mongot.ConfigX509{
				TLSCertificateKeyFile:    new(certPath),
				CertificateAuthorityFile: new(tls.CAMountPath + sourceTLSConfig.CAFileName),
				CRLFile:                  crlFile,
			}
			if hasKeyPassword {
				config.SyncSource.Router.X509.TLSCertificateKeyFilePasswordFile = new(TempX509KeyPasswordPath)
			}
		}
	}

	// Build volume/mount modifications for the x509 client cert
	operatorSecret := x509Resource.TLSOperatorSecretNamespacedName()
	x509Volume := statefulset.CreateVolumeFromSecret("x509-client-cert", operatorSecret.Name)
	x509VolumeMount := statefulset.CreateVolumeMount("x509-client-cert", X509ClientCertOperatorMountPath, statefulset.WithReadOnly(true))

	volumeMounts := []corev1.VolumeMount{x509VolumeMount}
	volumes := []podtemplatespec.Modification{podtemplatespec.WithVolume(x509Volume)}
	var prependCommands []string

	// Mount the dedicated keyFilePassword secret as a separate volume (x509-key-password) with
	// subPath keyFilePassword, so only that one key is exposed at /mongot/x509-key-password. After the
	// file-permissions workaround we copy it to /tmp/x509-key-password.
	if hasKeyPassword {
		keyPasswordVolume := statefulset.CreateVolumeFromSecret("x509-key-password", keyPasswordSecret.Name)
		keyPasswordVolumeMount := statefulset.CreateVolumeMount("x509-key-password", X509KeyPasswordMountPath,
			statefulset.WithReadOnly(true), statefulset.WithSubPath(KeyFilePasswordSecretKey))

		volumeMounts = append(volumeMounts, keyPasswordVolumeMount)
		volumes = append(volumes, podtemplatespec.WithVolume(keyPasswordVolume))
		prependCommands = append(prependCommands, sensitiveFilePermissionsWorkaround(X509KeyPasswordMountPath, TempX509KeyPasswordPath, "0600"))
	}

	containerModifications := []container.Modification{
		container.WithVolumeMounts(volumeMounts),
	}
	for _, cmd := range prependCommands {
		containerModifications = append(containerModifications, prependCommand(cmd))
	}

	stsModification := statefulset.WithPodSpecTemplate(podtemplatespec.Apply(
		append(volumes, podtemplatespec.WithContainer(MongotContainerName, container.Apply(
			containerModifications...,
		)))...,
	))

	return mongotModification, statefulset.Apply(removeX509Volumes, stsModification), nil
}

// ensureOIDCClientConfig processes OIDC client-credentials authentication for the sync source in case of mongot to mongod communication.
// When OIDC is configured, it replaces username/password auth with OIDC client-credentials auth.
func (r *MongoDBSearchReconcileHelper) ensureOIDCClientConfig(ctx context.Context, kubeClient kubernetesClient.Client, labels map[string]string, ownerReferences []metav1.OwnerReference) (mongot.Modification, statefulset.Modification, error) {
	if !r.mdbSearch.IsOIDCAuth() {
		return mongot.NOOP(), removeMongotVolumesAndMounts(OIDCClientSecretVolumeName, OIDCIdPCaVolumeName), nil
	}
	removeOIDCMounts := removeMongotVolumeMounts(OIDCClientSecretVolumeName, OIDCIdPCaVolumeName)

	// mongot requires oidc.tls.caFile to trust the source's TLS certificate (no JVM-trust
	// fallback), so TLS must be enabled on the source for OIDC auth.
	sourceTLSConfig := r.db.TLSConfig()
	if sourceTLSConfig == nil {
		return nil, nil, xerrors.New("tls must be enabled for syncSource to enable OIDC auth for search resource")
	}

	oidc := r.mdbSearch.Spec.Source.OIDC

	// Read + verify the client secret now to fail fast with a clear error instead of a
	// mongot startup failure.
	clientSecretRef := types.NamespacedName{Namespace: r.mdbSearch.Namespace, Name: oidc.ClientSecretRef.Name}
	if _, err := secret.ReadKey(ctx, kubeClient, oidc.ClientSecretRef.Key, clientSecretRef); err != nil {
		return nil, nil, xerrors.Errorf("reading OIDC client secret %s: %w", oidc.ClientSecretRef.Name, err)
	}

	// Read + verify the IdP CA ConfigMap and require its fixed "ca.crt" key.
	idpCaConfigMapRef := types.NamespacedName{Namespace: r.mdbSearch.Namespace, Name: oidc.IdPCAConfigMapRef.Name}
	idpCaConfigMap, err := kubeClient.GetConfigMap(ctx, idpCaConfigMapRef)
	if err != nil {
		return nil, nil, xerrors.Errorf("reading OIDC IdP CA configMap %s: %w", oidc.IdPCAConfigMapRef.Name, err)
	}
	if _, ok := idpCaConfigMap.Data[OIDCIdPCAConfigMapKey]; !ok {
		return nil, nil, xerrors.Errorf(`key "%s" not present in the ConfigMap %s/%s`, OIDCIdPCAConfigMapKey, idpCaConfigMapRef.Namespace, idpCaConfigMapRef.Name)
	}

	// Optional mTLS client certificate for the mongod connection, reusing spec.source.tls:
	// ensureEgressTlsConfig mounts the volume; the same secret is (re-)ensured here to derive
	// the content-hash-named file the mount exposes.
	var certPath string
	if r.mdbSearch.HasScramClientCert() {
		scramCertResource := &scramClientCertResource{MongoDBSearch: r.mdbSearch}
		certFileName, err := tls.EnsureTLSSecret(ctx, kubeClient, scramCertResource, labels, ownerReferences)
		if err != nil {
			return nil, nil, err
		}
		certPath = ScramClientCertOperatorMountPath + certFileName
	}

	newOIDC := func() *mongot.ConfigOIDC {
		scope := (*string)(nil)
		if oidc.Scope != nil {
			scope = new(*oidc.Scope)
		}
		audience := (*string)(nil)
		if oidc.Audience != nil {
			audience = new(*oidc.Audience)
		}
		resource := (*string)(nil)
		if oidc.Resource != nil {
			resource = new(*oidc.Resource)
		}
		oidcConfig := &mongot.ConfigOIDC{
			Environment:      mongot.ConfigOIDCEnvironmentCustom,
			TokenEndpoint:    oidc.TokenEndpoint,
			ClientID:         oidc.ClientID,
			ClientSecretFile: TempOIDCClientSecretPath,
			IDPCaFile:        OIDCIdPCaMountPath + "/" + OIDCIdPCAConfigMapKey,
			Scope:            scope,
			Audience:         audience,
			Resource:         resource,
			TLS: &mongot.ConfigOIDCTLS{
				CertificateAuthorityFile: new(tls.CAMountPath + sourceTLSConfig.CAFileName),
			},
		}
		if certPath != "" {
			oidcConfig.TLS.TLSCertificateKeyFile = new(certPath)
			// The mTLS client key may be password-encrypted: ensureEgressTlsConfig already mounts
			// the password secret and applies the /tmp workaround (regardless of auth mode), so
			// without this reference mongot cannot decrypt the client key.
			if r.mdbSearch.ScramKeyFilePasswordSecret().Name != "" {
				oidcConfig.TLS.TLSCertificateKeyFilePasswordFile = new(TempScramKeyPasswordPath)
			}
		}
		return oidcConfig
	}

	mongotModification := func(config *mongot.Config) {
		config.SyncSource.ReplicaSet.ScramAuth = nil
		config.SyncSource.ReplicaSet.OIDC = newOIDC()

		if config.SyncSource.Router != nil {
			config.SyncSource.Router.ScramAuth = nil
			config.SyncSource.Router.OIDC = newOIDC()
		}
	}

	// Build volume/mount modifications for the OIDC client secret and the IdP CA ConfigMap.
	// The client secret is mounted with subPath = the secret key so only that one key is
	// exposed at /mongot/oidcClientSecret; the IdP CA ConfigMap is mounted as a directory.
	clientSecretVolume := statefulset.CreateVolumeFromSecret(OIDCClientSecretVolumeName, oidc.ClientSecretRef.Name)
	clientSecretVolumeMount := statefulset.CreateVolumeMount(OIDCClientSecretVolumeName, OIDCClientSecretMountPath,
		statefulset.WithReadOnly(true), statefulset.WithSubPath(oidc.ClientSecretRef.Key))

	idpCaVolume := statefulset.CreateVolumeFromConfigMap(OIDCIdPCaVolumeName, oidc.IdPCAConfigMapRef.Name)
	idpCaVolumeMount := statefulset.CreateVolumeMount(OIDCIdPCaVolumeName, OIDCIdPCaMountPath, statefulset.WithReadOnly(true))

	volumeMounts := []corev1.VolumeMount{clientSecretVolumeMount, idpCaVolumeMount}
	volumes := []podtemplatespec.Modification{
		podtemplatespec.WithVolume(clientSecretVolume),
		podtemplatespec.WithVolume(idpCaVolume),
	}

	// The client secret is copied to /tmp with 0600 permissions (mongot requires it); the IdP
	// CA is public material and gets no workaround, like the egress CA.
	containerModifications := []container.Modification{
		container.WithVolumeMounts(volumeMounts),
		prependCommand(sensitiveFilePermissionsWorkaround(OIDCClientSecretMountPath, TempOIDCClientSecretPath, "0600")),
	}

	stsModification := statefulset.WithPodSpecTemplate(podtemplatespec.Apply(
		append(volumes, podtemplatespec.WithContainer(MongotContainerName, container.Apply(
			containerModifications...,
		)))...,
	))

	return mongotModification, statefulset.Apply(removeOIDCMounts, stsModification), nil
}

// perShardTLSResource wraps MongoDBSearch to provide per-(cluster, shard) TLS secret names.
// It implements the tls.TLSConfigurableResource interface for use with tls.EnsureTLSSecret.
type perShardTLSResource struct {
	*searchv1.MongoDBSearch
	clusterIndex int
	shardName    string
}

// TLSSecretNamespacedName returns the per-(cluster, shard) source secret name.
func (p *perShardTLSResource) TLSSecretNamespacedName() types.NamespacedName {
	return p.TLSSecretForClusterShard(p.clusterIndex, p.shardName)
}

// TLSOperatorSecretNamespacedName returns the per-(cluster, shard) operator-managed secret name.
func (p *perShardTLSResource) TLSOperatorSecretNamespacedName() types.NamespacedName {
	return p.TLSOperatorSecretForClusterShard(p.clusterIndex, p.shardName)
}

// crlFilePath returns the mounted CRL path for the sync source CA, or nil when
// no CRL is configured. The CRL is a key in the CA ConfigMap/Secret that MCK
// already mounts at tls.CAMountPath.
func (r *MongoDBSearchReconcileHelper) crlFilePath() *string {
	crlFile := r.mdbSearch.SourceCRLFile()
	if crlFile == "" {
		return nil
	}
	return new(tls.CAMountPath + crlFile)
}

// crlFileContent returns the configured CRL file's content from the object that provides the
// source CA, or "" when no CRL is configured.
func (r *MongoDBSearchReconcileHelper) crlFileContent(ctx context.Context, kubeClient kubernetesClient.Client, tlsSourceConfig *TLSSourceConfig) (string, error) {
	crlFile := r.mdbSearch.SourceCRLFile()
	if crlFile == "" {
		return "", nil
	}

	objectKey := types.NamespacedName{Namespace: r.mdbSearch.Namespace}
	caVolume := tlsSourceConfig.CAVolume
	switch {
	case caVolume.ConfigMap != nil:
		objectKey.Name = caVolume.ConfigMap.Name
		content, err := configmap.ReadKey(ctx, kubeClient, crlFile, objectKey)
		if err != nil {
			return "", xerrors.Errorf("reading the CRL file from the source CA ConfigMap: %w", err)
		}
		return content, nil
	case caVolume.Secret != nil:
		objectKey.Name = caVolume.Secret.SecretName
		content, err := secret.ReadKey(ctx, kubeClient, crlFile, objectKey)
		if err != nil {
			return "", xerrors.Errorf("reading the CRL file from the source CA Secret: %w", err)
		}
		return content, nil
	}
	return "", nil
}

func (r *MongoDBSearchReconcileHelper) ensureEgressTlsConfig(ctx context.Context, kubeClient kubernetesClient.Client, labels map[string]string, ownerReferences []metav1.OwnerReference) (mongot.Modification, statefulset.Modification, error) {
	removeScramClientVolumes := removeMongotVolumesAndMounts("scram-client-cert", "scram-key-password")
	crlFile := r.crlFilePath()
	sourceTLSConfig := r.db.TLSConfig()
	if sourceTLSConfig == nil {
		if crlFile != nil {
			return nil, nil, xerrors.New("spec.source.crlFile requires TLS with a CA on the source MongoDB")
		}
		return mongot.NOOP(), removeScramClientVolumes, nil
	}

	if _, err := r.crlFileContent(ctx, kubeClient, sourceTLSConfig); err != nil {
		return nil, nil, err
	}

	// Process optional SCRAM client certificate for mTLS
	var scramCertPath string
	hasScramKeyPassword := false
	scramKeyPasswordSecret := r.mdbSearch.ScramKeyFilePasswordSecret()
	if r.mdbSearch.HasScramClientCert() {
		scramCertResource := &scramClientCertResource{MongoDBSearch: r.mdbSearch}
		certFileName, err := tls.EnsureTLSSecret(ctx, kubeClient, scramCertResource, labels, ownerReferences)
		if err != nil {
			return nil, nil, err
		}
		scramCertPath = ScramClientCertOperatorMountPath + certFileName

		// The scram client key may be password-encrypted; the password lives in a dedicated secret
		// (spec.source.tls.keyFilePasswordSecretRef), key "keyFilePassword".
		if scramKeyPasswordSecret.Name != "" {
			if _, err := secret.ReadKey(ctx, kubeClient, KeyFilePasswordSecretKey, scramKeyPasswordSecret); err != nil {
				return nil, nil, xerrors.Errorf("reading scram keyFilePassword secret %s: %w", scramKeyPasswordSecret.Name, err)
			}
			hasScramKeyPassword = true
		}
	}

	mongotModification := func(config *mongot.Config) {
		scramTLS := &mongot.ScramAuthTLS{
			Enabled:                  true,
			CertificateAuthorityFile: new(tls.CAMountPath + sourceTLSConfig.CAFileName),
			CRLFile:                  crlFile,
		}
		if scramCertPath != "" {
			scramTLS.TLSCertificateKeyFile = new(scramCertPath)
			if hasScramKeyPassword {
				scramTLS.TLSCertificateKeyFilePasswordFile = new(TempScramKeyPasswordPath)
			}
		}

		config.SyncSource.ReplicaSet.ScramAuth.TLS = scramTLS

		// For sharded clusters, also enable TLS for the Router (mongos) connection
		if config.SyncSource.Router != nil && config.SyncSource.Router.ScramAuth != nil {
			routerScramTLS := &mongot.ScramAuthTLS{
				Enabled:                  true,
				CertificateAuthorityFile: new(tls.CAMountPath + sourceTLSConfig.CAFileName),
				CRLFile:                  crlFile,
			}
			if scramCertPath != "" {
				routerScramTLS.TLSCertificateKeyFile = new(scramCertPath)
				if hasScramKeyPassword {
					routerScramTLS.TLSCertificateKeyFilePasswordFile = new(TempScramKeyPasswordPath)
				}
			}
			config.SyncSource.Router.ScramAuth.TLS = routerScramTLS
		}

		// if the gRPC server is configured to accept TLS connections then toggle mTLS as well
		if config.Server.Grpc.TLS.Mode == mongot.ConfigTLSModeTLS {
			config.Server.Grpc.TLS.Mode = mongot.ConfigTLSModeMTLS
			config.Server.Grpc.TLS.CertificateAuthorityFile = new(tls.CAMountPath + sourceTLSConfig.CAFileName)
			config.Server.Grpc.TLS.CRLFile = crlFile
		}
	}

	caVolume := sourceTLSConfig.CAVolume
	volumeMounts := []corev1.VolumeMount{
		statefulset.CreateVolumeMount(caVolume.Name, tls.CAMountPath, statefulset.WithReadOnly(true)),
	}
	volumes := []podtemplatespec.Modification{podtemplatespec.WithVolume(caVolume)}
	var containerMods []container.Modification

	if scramCertPath != "" {
		operatorSecret := r.mdbSearch.ScramClientCertOperatorManagedSecret()
		scramCertVolume := statefulset.CreateVolumeFromSecret("scram-client-cert", operatorSecret.Name)
		scramCertVolumeMount := statefulset.CreateVolumeMount("scram-client-cert", ScramClientCertOperatorMountPath, statefulset.WithReadOnly(true))

		volumeMounts = append(volumeMounts, scramCertVolumeMount)
		volumes = append(volumes, podtemplatespec.WithVolume(scramCertVolume))

		if hasScramKeyPassword {
			keyPasswordVolume := statefulset.CreateVolumeFromSecret("scram-key-password", scramKeyPasswordSecret.Name)
			keyPasswordVolumeMount := statefulset.CreateVolumeMount("scram-key-password", ScramKeyPasswordMountPath,
				statefulset.WithReadOnly(true), statefulset.WithSubPath(KeyFilePasswordSecretKey))

			volumeMounts = append(volumeMounts, keyPasswordVolumeMount)
			volumes = append(volumes, podtemplatespec.WithVolume(keyPasswordVolume))
			containerMods = append(containerMods, prependCommand(sensitiveFilePermissionsWorkaround(ScramKeyPasswordMountPath, TempScramKeyPasswordPath, "0600")))
		}
	}

	containerMods = append(containerMods, container.WithVolumeMounts(volumeMounts))

	statefulsetModification := statefulset.WithPodSpecTemplate(podtemplatespec.Apply(
		append(volumes, podtemplatespec.WithContainer(MongotContainerName, container.Apply(
			containerMods...,
		)))...,
	))

	// The cert volume and mount merge in place by name and never change while configured.
	// Remove both client-auth pairs when the certificate goes; only the key-password pair
	// when just the password goes.
	if !r.mdbSearch.HasScramClientCert() {
		statefulsetModification = statefulset.Apply(removeScramClientVolumes, statefulsetModification)
	} else if !hasScramKeyPassword {
		statefulsetModification = statefulset.Apply(removeMongotVolumesAndMounts("scram-key-password"), statefulsetModification)
	}

	return mongotModification, statefulsetModification, nil
}

func removeMongotVolumesAndMounts(names ...string) statefulset.Modification {
	modifications := make([]podtemplatespec.Modification, 0, len(names)*2)
	for _, name := range names {
		modifications = append(
			modifications,
			podtemplatespec.RemoveVolume(name),
			podtemplatespec.RemoveVolumeMount(MongotContainerName, name),
		)
	}
	return statefulset.WithPodSpecTemplate(podtemplatespec.Apply(modifications...))
}

// removeMongotVolumeMounts removes only the named container mounts. Volumes merge in place by
// name (position preserved), so removing them first would move them to the end of the volume
// list and churn the pod template; mounts must still be removed because the mount merge keys on
// subPath and a changed secret key would otherwise leave the stale mount behind.
func removeMongotVolumeMounts(names ...string) statefulset.Modification {
	modifications := make([]podtemplatespec.Modification, 0, len(names))
	for _, name := range names {
		modifications = append(modifications, podtemplatespec.RemoveVolumeMount(MongotContainerName, name))
	}
	return statefulset.WithPodSpecTemplate(podtemplatespec.Apply(modifications...))
}

// scramClientCertResource adapts MongoDBSearch to provide SCRAM client cert secret names.
// It implements the tls.TLSConfigurableResource interface for use with tls.EnsureTLSSecret.
type scramClientCertResource struct {
	*searchv1.MongoDBSearch
}

func (s *scramClientCertResource) TLSSecretNamespacedName() types.NamespacedName {
	return s.ScramClientCertSecret()
}

func (s *scramClientCertResource) TLSOperatorSecretNamespacedName() types.NamespacedName {
	return s.ScramClientCertOperatorManagedSecret()
}

func hashBytes(bytes []byte) string {
	hashBytes := sha256.Sum256(bytes)
	return base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(hashBytes[:])
}

const (
	x509AuthRequiredMsg  = "x509 search authentication requires an X509 auth mode enabled on the source MongoDB (mongod disables the MONGODB-X509 mechanism otherwise)"
	scramAuthRequiredMsg = "MongoDBSearch requires SCRAM authentication to be enabled on the source MongoDB when using SCRAM sync-source authentication"
)

// sourceAuthModes returns the source's configured authentication modes, whether
// authentication is enabled on it, and whether the operator can inspect either. Community
// sources have no enabled flag, so a non-empty mode list is their only signal. External
// sources and unknown implementations are not checkable.
func sourceAuthModes(db SearchSourceDBResource) (modes []string, enabled, checkable bool) {
	switch src := db.(type) {
	case EnterpriseResourceSearchSource:
		auth := src.Spec.GetSecurity().Authentication
		return src.Spec.GetSecurityAuthenticationModes(), auth != nil && auth.Enabled, true
	case *ShardedInternalSearchSource:
		auth := src.Spec.GetSecurity().Authentication
		return src.Spec.GetSecurityAuthenticationModes(), auth != nil && auth.Enabled, true
	case *CommunitySearchSource:
		communityModes := make([]string, 0, len(src.Spec.Security.Authentication.Modes))
		for _, mode := range src.Spec.Security.Authentication.Modes {
			communityModes = append(communityModes, string(mode))
		}
		return communityModes, true, true
	default:
		return nil, false, false
	}
}

// validateX509AuthSource enforces the x509 source requirement at reconcile time: a search
// authenticating with x509 needs an X509 auth mode on the source MongoDB, because mongod
// disables the MONGODB-X509 SASL mechanism otherwise and the deployment would only fail at
// runtime.
func validateX509AuthSource(search *searchv1.MongoDBSearch, db SearchSourceDBResource) error {
	if !search.IsX509Auth() {
		return nil
	}

	modes, enabled, checkable := sourceAuthModes(db)
	if !checkable {
		return nil
	}
	if enabled && slices.Contains(modes, util.X509) {
		return nil
	}
	return xerrors.New(x509AuthRequiredMsg)
}

// keyFilePasswordContentHash returns a hash of every configured keyFilePassword secret's content
func (r *MongoDBSearchReconcileHelper) keyFilePasswordContentHash(ctx context.Context, kubeClient kubernetesClient.Client) (string, error) {
	var combined []byte
	for _, nn := range []types.NamespacedName{
		r.mdbSearch.GrpcKeyFilePasswordSecret(),
		r.mdbSearch.X509KeyFilePasswordSecret(),
		r.mdbSearch.ScramKeyFilePasswordSecret(),
	} {
		if nn.Name == "" {
			continue
		}
		pw, err := secret.ReadKey(ctx, kubeClient, KeyFilePasswordSecretKey, nn)
		if err != nil {
			return "", xerrors.Errorf("reading keyFilePassword secret %s: %w", nn.Name, err)
		}
		combined = append(combined, []byte(nn.Name+":"+pw+";")...)
	}
	if len(combined) == 0 {
		return "", nil
	}
	return hashBytes(combined), nil
}

// scramSourcePasswordContentHash folds the sync-source user password secret's content into
// the config hash: the password is subPath-mounted, so only a pod roll applies a rotation.
func (r *MongoDBSearchReconcileHelper) scramSourcePasswordContentHash(ctx context.Context, kubeClient kubernetesClient.Client) (string, error) {
	if !r.mdbSearch.IsSCRAMAuth() {
		return "", nil
	}
	ref := r.mdbSearch.SourceUserPasswordSecretRef()
	pw, err := secret.ReadKey(ctx, kubeClient, ref.Key, types.NamespacedName{Name: ref.Name, Namespace: r.mdbSearch.Namespace})
	if err != nil {
		// A missing default-named secret is tolerated so an operator upgrade does not flip
		// existing searches to Failed; CheckSecretsPresence already reports the gap and
		// requeues. An explicit passwordSecretRef must exist.
		explicitRef := r.mdbSearch.Spec.Source != nil && r.mdbSearch.Spec.Source.PasswordSecretRef != nil
		if !explicitRef && apierrors.IsNotFound(err) {
			return "", nil
		}
		return "", xerrors.Errorf("reading sync-source password secret %s: %w", ref.Name, err)
	}
	return hashBytes([]byte(ref.Name + ":" + pw)), nil
}

// oidcClientSecretContentHash returns a hash of the OIDC client secret's content, or ""
// when the search resource does not authenticate with OIDC.
func (r *MongoDBSearchReconcileHelper) oidcClientSecretContentHash(ctx context.Context, kubeClient kubernetesClient.Client) (string, error) {
	if !r.mdbSearch.IsOIDCAuth() {
		return "", nil
	}
	ref := r.mdbSearch.Spec.Source.OIDC.ClientSecretRef
	nn := types.NamespacedName{Namespace: r.mdbSearch.Namespace, Name: ref.Name}
	clientSecret, err := secret.ReadKey(ctx, kubeClient, ref.Key, nn)
	if err != nil {
		return "", xerrors.Errorf("reading OIDC client secret %s: %w", ref.Name, err)
	}
	return hashBytes([]byte(nn.Name + ":" + clientSecret)), nil
}

// oidcIdpCaContentHash returns a hash of the OIDC IdP CA ConfigMap's content, or ""
// when the search resource does not authenticate with OIDC.
func (r *MongoDBSearchReconcileHelper) oidcIdpCaContentHash(ctx context.Context, kubeClient kubernetesClient.Client) (string, error) {
	if !r.mdbSearch.IsOIDCAuth() {
		return "", nil
	}
	nn := types.NamespacedName{Namespace: r.mdbSearch.Namespace, Name: r.mdbSearch.Spec.Source.OIDC.IdPCAConfigMapRef.Name}
	configMap, err := kubeClient.GetConfigMap(ctx, nn)
	if err != nil {
		return "", xerrors.Errorf("reading OIDC IdP CA configMap %s: %w", nn.Name, err)
	}
	return hashBytes([]byte(nn.Name + ":" + configMap.Data[OIDCIdPCAConfigMapKey])), nil
}

// crlContentHash returns a hash of the configured CRL file's content, or "" when no CRL is
// configured. mongot reads crlFile into its trust store only at startup, so a rotated CRL has
// to roll the mongot pods to take effect.
func (r *MongoDBSearchReconcileHelper) crlContentHash(ctx context.Context, kubeClient kubernetesClient.Client) (string, error) {
	sourceTLSConfig := r.db.TLSConfig()
	if sourceTLSConfig == nil {
		return "", nil
	}
	content, err := r.crlFileContent(ctx, kubeClient, sourceTLSConfig)
	if err != nil {
		return "", err
	}
	if content == "" {
		return "", nil
	}
	return hashBytes([]byte(r.mdbSearch.SourceCRLFile() + ":" + content)), nil
}

// baseMongotConfig sets up the common mongot configuration fields shared by all deployment types:
// SyncSource.ReplicaSet, Storage, Server.Grpc, Prometheus metrics, HealthCheck, and Logging.
func baseMongotConfig(search *searchv1.MongoDBSearch, hostAndPorts []string) mongot.Modification {
	return func(config *mongot.Config) {
		config.SyncSource = mongot.ConfigSyncSource{
			ReplicaSet: mongot.ConfigReplicaSet{
				HostAndPort: hostAndPorts,
				ScramAuth: &mongot.ConfigScramAuth{
					Username:     search.SourceUsername(),
					PasswordFile: TempSourceUserPasswordPath,
					TLS: &mongot.ScramAuthTLS{
						Enabled: false,
					},
					AuthSource: new("admin"),
				},
			},
			ReplicationReader: &mongot.ConfigReplicationReader{
				ReadPreference: new("secondaryPreferred"),
			},
		}
		config.Storage = mongot.ConfigStorage{
			DataPath: MongotDataPath,
		}
		config.Server = mongot.ConfigServer{
			Name: ServerNamePlaceholder,
			Grpc: &mongot.ConfigGrpc{
				Address: fmt.Sprintf("0.0.0.0:%d", search.GetMongotGrpcPort()),
				TLS: &mongot.ConfigGrpcTLS{
					Mode: mongot.ConfigTLSModeDisabled,
				},
			},
		}

		if prometheus := search.Spec.Observability.Prometheus; prometheus.IsEnabled() {
			config.Metrics = mongot.ConfigMetrics{
				Enabled: true,
				Address: fmt.Sprintf("0.0.0.0:%d", prometheus.GetPort()),
			}
		}

		config.HealthCheck = mongot.ConfigHealthCheck{
			Address: fmt.Sprintf("0.0.0.0:%d", search.GetMongotHealthCheckPort()),
		}
		config.Logging = mongot.ConfigLogging{
			Verbosity: string(search.GetLogLevel()),
			LogPath:   nil,
		}
	}
}

// wireprotoMongotMod appends a Wireproto server config when enabled, otherwise a no-op.
// Used only by ReplicaSet units.
func wireprotoMongotMod(search *searchv1.MongoDBSearch) mongot.Modification {
	if !search.IsWireprotoEnabled() {
		return func(*mongot.Config) {}
	}
	return func(config *mongot.Config) {
		config.Server.Wireproto = &mongot.ConfigWireproto{
			Address: fmt.Sprintf("0.0.0.0:%d", search.GetMongotWireprotoPort()),
			Authentication: &mongot.ConfigAuthentication{
				Mode:    "keyfile",
				KeyFile: TempKeyfilePath,
			},
			TLS: &mongot.ConfigWireprotoTLS{
				Mode: mongot.ConfigTLSModeDisabled,
			},
		}
	}
}

// routerMongotMod appends the mongos Router config. Used only by sharded units.
func routerMongotMod(search *searchv1.MongoDBSearch, shardedSource SearchSourceShardedDeployment) mongot.Modification {
	return func(config *mongot.Config) {
		config.SyncSource.Router = &mongot.ConfigRouter{
			HostAndPort: shardedSource.MongosHostsAndPorts(),
			ScramAuth: &mongot.ConfigScramAuth{
				Username:     search.SourceUsername(),
				PasswordFile: TempSourceUserPasswordPath,
				TLS: &mongot.ScramAuthTLS{
					Enabled: false,
				},
			},
		}
	}
}

// featureFlagsMongotMod sets mongot feature flags in the config.
// EnableOverloadRetrySignal defaults to true (load shedding enabled) unless
// the user explicitly sets it to false in the CR.
func featureFlagsMongotMod(search *searchv1.MongoDBSearch) mongot.Modification {
	return func(config *mongot.Config) {
		if ptr.Deref(retrySigFromFeatureFlags(search.Spec.FeatureFlags), true) {
			config.FeatureFlags = &mongot.ConfigFeatureFlags{
				OverloadRetrySignal: new(true),
			}
		}
	}
}

func retrySigFromFeatureFlags(ff *searchv1.FeatureFlags) *bool {
	if ff == nil {
		return nil
	}
	return ff.EnableOverloadRetrySignal
}

// replicationReaderTagSetsMod maps a cluster's syncSourceSelector.matchTagSets to
// syncSource.replicationReader.tagSets so mongot reads from tag-matched sync-source
// members. Each map becomes one tag set (AND across keys), key-sorted for a stable
// config hash. Without matchTagSets it leaves the base config's match-any default
// (no tagSets) untouched. secondaryPreferred is required: mongot rejects tagSets
// when readPreference is primary.
func replicationReaderTagSetsMod(selector *searchv1.SyncSourceSelector) mongot.Modification {
	return func(config *mongot.Config) {
		if selector == nil || len(selector.MatchTagSets) == 0 {
			return
		}
		tagSets := make([][]mongot.ConfigTag, 0, len(selector.MatchTagSets))
		for _, tags := range selector.MatchTagSets {
			tagSet := make([]mongot.ConfigTag, 0, len(tags))
			for _, name := range slices.Sorted(maps.Keys(tags)) {
				tagSet = append(tagSet, mongot.ConfigTag{Name: name, Value: tags[name]})
			}
			tagSets = append(tagSets, tagSet)
		}
		// baseMongotConfig always sets ReplicationReader (secondaryPreferred) first in the
		// Apply chain; this mod only populates its tagSets.
		config.SyncSource.ReplicationReader.TagSets = tagSets
	}
}

// ResolveSingleClusterIndex resolves the resource index for the one-entry spec.clusters
// shape the internal-source AC wiring supports: the pinned ClusterIndex, else 0 — so
// readers reconstruct the names the per-cluster writers created. Multi-entry specs
// return 0: their mongotHost is customer-set in the AC, not computed here.
func ResolveSingleClusterIndex(search *searchv1.MongoDBSearch) int {
	cs := search.Spec.Clusters
	if len(cs) == 1 {
		return cs[0].ResolveIndex()
	}
	return 0
}

// GetMongodConfigParameters returns the mongod search parameters for a ReplicaSet source.
// clusterIndex must come from ResolveSingleClusterIndex so the endpoint names match the
// per-cluster resources the search reconciler created.
func GetMongodConfigParameters(search *searchv1.MongoDBSearch, clusterDomain string, clusterIndex int) map[string]any {
	return buildSearchSetParameters(mongotHostAndPort(search, clusterDomain, clusterIndex), searchTLSMode(search), !search.IsWireprotoEnabled())
}

// mongotEndpointForShard resolves the per-shard mongot endpoint that the source
// MongoDB's shard mongods point at via mongotHost. Single-cluster source only;
// clusterIndex is that cluster's resolved index. For an MC sharded source,
// callers must set per-cluster mongotHost via spec.shardOverrides on the source
// MongoDB.
func mongotEndpointForShard(search *searchv1.MongoDBSearch, shardName string, clusterDomain string, clusterIndex int) string {
	if search.IsShardedUnmanagedLB() {
		return search.GetEndpointForShard(shardName)
	}
	if search.IsLBModeManaged() {
		return proxyServiceHostAndPortForShard(search, clusterIndex, shardName, clusterDomain)
	}
	stsName := search.MongotStatefulSetForClusterShard(clusterIndex, shardName)
	svcName := search.MongotServiceForClusterShard(clusterIndex, shardName)
	port := search.GetEffectiveMongotPort()
	return fmt.Sprintf("%s-0.%s.%s.svc.%s:%d", stsName.Name, svcName.Name, svcName.Namespace, clusterDomain, port)
}

// GetMongodConfigParametersForShard returns the mongod configuration parameters for a specific shard
// in a sharded cluster. clusterIndex must come from ResolveSingleClusterIndex.
func GetMongodConfigParametersForShard(search *searchv1.MongoDBSearch, shardName string, clusterDomain string, clusterIndex int) map[string]any {
	return buildSearchSetParameters(mongotEndpointForShard(search, shardName, clusterDomain, clusterIndex), searchTLSMode(search), !search.IsWireprotoEnabled())
}

// GetMongosConfigParametersForSharded picks the mongos→mongot endpoint by topology. No-LB targets the
// first shard's per-shard proxy svc FQDN (the only sharded mongot hostname per-shard cert SANs cover);
// the cluster-level Service would route to the same pod but isn't in SANs.
// clusterIndex (the spec.clusters[i] pin) is for resource naming only;
// clusterName resolves the cluster's LB config (empty = first cluster).
func GetMongosConfigParametersForSharded(search *searchv1.MongoDBSearch, clusterIndex int, clusterName string, shardNames []string, clusterDomain string) map[string]any {
	var endpoint string
	// Three branches: explicit unmanaged LB, no loadBalancer (pre-MVP
	// single-cluster shape), and managed LB. The TD lists no-LB as RS-only at
	// GA, so case B should die when admission tightens; kept for now to avoid
	// regressing pre-MVP.
	switch {
	case search.IsShardedUnmanagedLB() && len(shardNames) > 0:
		endpoint = mongotEndpointForShard(search, shardNames[0], clusterDomain, clusterIndex)
	case !search.IsLBModeManaged() && len(shardNames) > 0:
		endpoint = proxyServiceHostAndPortForShard(search, clusterIndex, shardNames[0], clusterDomain)
	default:
		endpoint = mongotEndpointForClusterLevel(search, clusterIndex, clusterName, clusterDomain)
	}
	return buildSearchSetParameters(endpoint, searchTLSMode(search), true) // useGrpc must be true for mongos-to-mongot communication
}

// mongotEndpointForClusterLevel resolves the shard-agnostic mongot endpoint for a cluster's mongos.
// For managed LB with a routerHostname (required for external sharded sources), returns that value
// verbatim. Otherwise (managed LB without routerHostname — e.g. operator-managed MongoDB — or no LB)
// returns the cluster-level proxy Service in-cluster FQDN.
func mongotEndpointForClusterLevel(search *searchv1.MongoDBSearch, clusterIndex int, clusterName string, clusterDomain string) string {
	if search.IsLBModeManaged() {
		if endpoint := search.GetRouterHostnameForCluster(clusterName); endpoint != "" {
			return endpoint
		}
	}
	svcName := search.ProxyServiceNamespacedNameForCluster(clusterIndex)
	port := search.GetEffectiveMongotPort()
	return fmt.Sprintf("%s.%s.svc.%s:%d", svcName.Name, svcName.Namespace, clusterDomain, port)
}

func searchTLSMode(search *searchv1.MongoDBSearch) automationconfig.TLSMode {
	if search.Spec.Security.TLS != nil {
		return automationconfig.TLSModeRequired
	}
	return automationconfig.TLSModeDisabled
}

func buildSearchSetParameters(mongotEndpoint string, tlsMode automationconfig.TLSMode, useGrpc bool) map[string]any {
	return map[string]any{
		"setParameter": map[string]any{
			"mongotHost":                                      mongotEndpoint,
			"searchIndexManagementHostAndPort":                mongotEndpoint,
			"skipAuthenticationToSearchIndexManagementServer": false,
			"skipAuthenticationToMongot":                      false,
			"searchTLSMode":                                   string(tlsMode),
			"useGrpcForSearch":                                useGrpc,
		},
	}
}

// mongotHostAndPort returns the mongotHost endpoint for ReplicaSet topologies.
// For unmanaged LB, the user-provided endpoint is returned.
// For managed LB, the stable proxy service FQDN is returned (selector flips between mongot/envoy).
// For no LB (single mongot), the first pod's headless FQDN is returned (pod-0.svc).
func mongotHostAndPort(search *searchv1.MongoDBSearch, clusterDomain string, clusterIndex int) string {
	if search.IsReplicaSetUnmanagedLB() {
		return search.GetUnmanagedLBEndpoint()
	}
	port := search.GetEffectiveMongotPort()
	if search.IsLBModeManaged() {
		proxyName := search.ProxyServiceNamespacedNameForCluster(clusterIndex)
		return fmt.Sprintf("%s.%s.svc.%s:%d", proxyName.Name, proxyName.Namespace, clusterDomain, port)
	}
	stsName := search.StatefulSetNamespacedNameForCluster(clusterIndex)
	svcName := search.SearchServiceNamespacedNameForCluster(clusterIndex)
	return fmt.Sprintf("%s-0.%s.%s.svc.%s:%d", stsName.Name, svcName.Name, svcName.Namespace, clusterDomain, port)
}

func proxyServiceHostAndPortForShard(search *searchv1.MongoDBSearch, clusterIndex int, shardName string, clusterDomain string) string {
	proxyName := search.ProxyServiceNameForClusterShard(clusterIndex, shardName)
	port := search.GetEffectiveMongotPort()
	return fmt.Sprintf("%s.%s.svc.%s:%d", proxyName.Name, proxyName.Namespace, clusterDomain, port)
}

func (r *MongoDBSearchReconcileHelper) ValidateSingleMongoDBSearchForSearchSource(ctx context.Context) error {
	if r.mdbSearch.Spec.Source != nil && r.mdbSearch.Spec.Source.ExternalMongoDBSource != nil {
		return nil
	}

	ref := r.mdbSearch.GetMongoDBResourceRef()
	searchList := &searchv1.MongoDBSearchList{}
	if err := r.client.List(ctx, searchList, &client.ListOptions{
		FieldSelector: fields.OneTermEqualSelector(searchv1.MongoDBSearchIndexFieldName, ref.Namespace+"/"+ref.Name),
	}); err != nil {
		return xerrors.Errorf("Error listing MongoDBSearch resources for search source '%s': %w", ref.Name, err)
	}

	if len(searchList.Items) > 1 {
		resourceNames := make([]string, len(searchList.Items))
		for i, search := range searchList.Items {
			resourceNames[i] = search.Name
		}
		return xerrors.Errorf(
			"Found multiple MongoDBSearch resources for search source '%s': %s", ref.Name,
			strings.Join(resourceNames, ", "),
		)
	}

	return nil
}

// validateOIDCMongotVersion rejects OIDC on a mongot that cannot parse the oidc sync-source
// block: the default search version would accept the CR and then fail at mongot startup.
// Non-semver versions (dev image tags) are let through, matching ValidateSearchImageVersion.
func (r *MongoDBSearchReconcileHelper) validateOIDCMongotVersion(version string) error {
	if !r.mdbSearch.IsOIDCAuth() {
		return nil
	}
	searchVersion, err := semver.NewVersion(version)
	if err != nil {
		return nil
	}
	minVersion, _ := semver.NewVersion(minOIDCMongotVersion)
	if searchVersion.LessThan(minVersion) {
		return xerrors.Errorf("OIDC sync-source authentication requires mongot %s or later, got %s", minOIDCMongotVersion, version)
	}
	return nil
}

func (r *MongoDBSearchReconcileHelper) ValidateSearchImageVersion(version string) error {
	if strings.TrimSpace(version) == "" {
		// An empty version means we could not resolve a search version at all (neither from
		// spec.version nor the operator default); that is a misconfiguration, not a dev image.
		return xerrors.Errorf(unsupportedSearchVersionErrorFmt, version, minSupportedSearchVersion)
	}

	searchVersion, err := semver.NewVersion(version)
	if err != nil {
		// Non-semver versions are development/CI image tags (e.g. a git sha); we cannot
		// reason about them, so we let them through rather than blocking the reconcile.
		return nil
	}

	minAllowedVersion, _ := semver.NewVersion(minSupportedSearchVersion)
	if searchVersion.LessThan(minAllowedVersion) {
		return xerrors.Errorf(unsupportedSearchVersionErrorFmt, version, minSupportedSearchVersion)
	}

	return nil
}

// ValidateMultipleReplicasUnmanagedLBTopology validates that an operator-managed
// (internal) MongoDB source running multiple mongot replicas behind an unmanaged
// load balancer uses an endpoint template that matches the resolved source topology:
// a sharded source needs the per-shard {shardName} template, a replica set source
// must not carry it. It lives at reconcile level because internal sources only
// reveal their sharded-ness after the referenced MongoDB resource is fetched;
// external sources are fully covered at spec-validation time by
// validateUnmanagedEndpointTemplate, and the no-load-balancer case is covered by
// validateMultipleReplicasRequireLB. Without this check a mismatched endpoint is
// silently ignored (see GetEndpointForShard / mongotHostAndPort) and all mongot
// traffic pins to pod 0, defeating the load balancer the user configured.
func (r *MongoDBSearchReconcileHelper) ValidateMultipleReplicasUnmanagedLBTopology() error {
	if !r.mdbSearch.HasMultipleReplicas() || !r.mdbSearch.IsLBModeUnmanaged() {
		return nil
	}

	// External sources are validated at spec time, where their topology is known.
	if r.mdbSearch.IsExternalMongoDBSource() {
		return nil
	}

	if _, ok := r.db.(SearchSourceShardedDeployment); ok {
		if !r.mdbSearch.IsShardedUnmanagedLB() {
			return xerrors.Errorf(
				"spec.clusters[].loadBalancer.unmanaged.endpoint must contain a %s placeholder for a sharded source with multiple mongot replicas; "+
					"without it the endpoint cannot differentiate shards and traffic pins to a single mongot",
				searchv1.ShardNamePlaceholder,
			)
		}
		return nil
	}

	if !r.mdbSearch.IsReplicaSetUnmanagedLB() {
		return xerrors.Errorf(
			"spec.clusters[].loadBalancer.unmanaged.endpoint must not contain a %s placeholder for a replica set source with multiple mongot replicas",
			searchv1.ShardNamePlaceholder,
		)
	}

	return nil
}

// ValidateManagedLBShardedTLS validates that TLS is configured when using managed LB
// with a sharded cluster (internal or external). Envoy's SNI-based filter-chain routing
// requires a TLS ClientHello; without it, traffic cannot be routed to the correct shard.
func (r *MongoDBSearchReconcileHelper) ValidateManagedLBShardedTLS() error {
	if !r.mdbSearch.IsLBModeManaged() {
		return nil
	}

	if _, ok := r.db.(SearchSourceShardedDeployment); !ok {
		return nil
	}

	if !r.mdbSearch.IsTLSConfigured() {
		return xerrors.Errorf(
			"TLS (spec.security.tls) is required when using managed load balancer with a sharded cluster; " +
				"Envoy uses SNI-based routing which depends on the TLS ClientHello to route traffic to the correct shard",
		)
	}

	return nil
}

// ValidateSearchSourceAuth checks that the source MongoDB supports the search resource's
// sync-source authentication, shared by the search reconciler and the database controllers'
// search-endpoint gates. External sources are unverifiable from the operator and pass.
func ValidateSearchSourceAuth(search *searchv1.MongoDBSearch, db SearchSourceDBResource) error {
	if err := validateSCRAMAuthSource(search, db); err != nil {
		return err
	}
	if err := validateX509AuthSource(search, db); err != nil {
		return err
	}
	return validateOIDCSource(search, db)
}

// validateOIDCSource enforces the OIDC source requirements at reconcile time —
// cross-resource, so neither the CRD CEL rules nor the spec validators can see them.
// No-op unless the search resource authenticates to its source with OIDC. External
// sources are unverifiable from the operator and get no check here; the source
// MongoDB server rejects tokens its OIDC provider configuration does not accept.
// No mongod version check either: the adapters' 8.2.0 floor already exceeds the
// 7.0 requirement for MONGODB-OIDC.
func validateOIDCSource(search *searchv1.MongoDBSearch, db SearchSourceDBResource) error {
	if !search.IsOIDCAuth() {
		return nil
	}
	var mdb *mdbv1.MongoDB
	switch src := db.(type) {
	case *CommunitySearchSource:
		return xerrors.New("OIDC authentication requires an enterprise MongoDB source: community MongoDB does not support MONGODB-OIDC")
	case EnterpriseResourceSearchSource:
		mdb = src.MongoDB
	case *ShardedInternalSearchSource:
		mdb = src.MongoDB
	}
	if mdb == nil {
		return nil
	}
	// The sync leg needs TLS to the source; without it the search only fails at render.
	if db.TLSConfig() == nil {
		return xerrors.New("OIDC sync-source authentication requires TLS to be enabled on the source MongoDB")
	}
	// IsOIDCEnabled() only checks the enabled flag + modes: a source with modes
	// [SCRAM, OIDC] but no oidcProviderConfigs entry accepts no token at all.
	if !mdb.IsOIDCEnabled() || len(mdb.Spec.Security.Authentication.OIDCProviderConfigs) == 0 {
		return xerrors.New("OIDC authentication requires OIDC to be enabled on the source MongoDB (spec.security.authentication.modes=OIDC with a non-empty oidcProviderConfigs entry)")
	}
	return nil
}

// validateSCRAMAuthSource requires a SCRAM mode on the source for a SCRAM search. The
// adapters cannot see the search resource, so the pairing lives here where both are visible;
// x509 and OIDC searches are exempt, and external sources are unverifiable and unchecked.
func validateSCRAMAuthSource(search *searchv1.MongoDBSearch, db SearchSourceDBResource) error {
	if search.IsX509Auth() || search.IsOIDCAuth() {
		return nil
	}

	modes, enabled, checkable := sourceAuthModes(db)
	if !checkable {
		return nil
	}
	if !enabled {
		return xerrors.New(scramAuthRequiredMsg)
	}
	// An enabled source with no configured modes is not this validator's concern: the
	// adapters' former len(modes) > 0 guard, kept here for the same reason.
	if len(modes) == 0 {
		return nil
	}
	if slices.ContainsFunc(modes, func(mode string) bool {
		return strings.HasPrefix(strings.ToUpper(mode), util.SCRAM)
	}) {
		return nil
	}
	return xerrors.New(scramAuthRequiredMsg)
}

func (r *MongoDBSearchReconcileHelper) getMongotVersion() string {
	version := strings.TrimSpace(r.mdbSearch.Spec.Version)
	if version != "" {
		return version
	}

	version = strings.TrimSpace(r.operatorSearchConfig.SearchVersion)
	if version != "" {
		return version
	}

	effective := r.mdbSearch.EffectiveClusters()
	if len(effective) == 0 || effective[0].StatefulSetConfiguration == nil {
		return ""
	}

	for _, container := range effective[0].StatefulSetConfiguration.SpecWrapper.Spec.Template.Spec.Containers {
		if container.Name == MongotContainerName {
			return extractImageTag(container.Image)
		}
	}

	return ""
}

func extractImageTag(image string) string {
	image = strings.TrimSpace(image)
	if image == "" {
		return ""
	}

	if at := strings.Index(image, "@"); at != -1 {
		image = image[:at]
	}

	lastSlash := strings.LastIndex(image, "/")
	lastColon := strings.LastIndex(image, ":")
	if lastColon > lastSlash {
		return image[lastColon+1:]
	}

	return ""
}
