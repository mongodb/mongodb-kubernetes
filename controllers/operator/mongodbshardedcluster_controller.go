package operator

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"go.uber.org/zap"
	"golang.org/x/xerrors"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/cluster"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	stdErrors "errors"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1"
	mdbv1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/mdb"
	omv1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/om"
	rolev1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/role"
	searchv1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/search"
	mdbstatus "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/status"
	"github.com/mongodb/mongodb-kubernetes/controllers/om"
	"github.com/mongodb/mongodb-kubernetes/controllers/om/backup"
	"github.com/mongodb/mongodb-kubernetes/controllers/om/deployment"
	"github.com/mongodb/mongodb-kubernetes/controllers/om/host"
	"github.com/mongodb/mongodb-kubernetes/controllers/om/process"
	"github.com/mongodb/mongodb-kubernetes/controllers/om/replicaset"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/agents"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/certs"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/connection"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/connectionstringsecret"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/construct"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/construct/scalers"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/construct/scalers/interfaces"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/controlledfeature"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/create"
	opMigration "github.com/mongodb/mongodb-kubernetes/controllers/operator/migration"
	enterprisepem "github.com/mongodb/mongodb-kubernetes/controllers/operator/pem"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/project"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/recovery"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/watch"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/workflow"
	"github.com/mongodb/mongodb-kubernetes/controllers/searchcontroller"
	"github.com/mongodb/mongodb-kubernetes/pkg/agentVersionManagement"
	"github.com/mongodb/mongodb-kubernetes/pkg/automationconfig"
	"github.com/mongodb/mongodb-kubernetes/pkg/dns"
	khandler "github.com/mongodb/mongodb-kubernetes/pkg/handler"
	"github.com/mongodb/mongodb-kubernetes/pkg/images"
	"github.com/mongodb/mongodb-kubernetes/pkg/kube"
	"github.com/mongodb/mongodb-kubernetes/pkg/kube/annotations"
	kubernetesClient "github.com/mongodb/mongodb-kubernetes/pkg/kube/client"
	"github.com/mongodb/mongodb-kubernetes/pkg/kube/configmap"
	"github.com/mongodb/mongodb-kubernetes/pkg/kube/service"
	pkgMigration "github.com/mongodb/mongodb-kubernetes/pkg/migration"
	"github.com/mongodb/mongodb-kubernetes/pkg/multicluster"
	"github.com/mongodb/mongodb-kubernetes/pkg/statefulset"
	"github.com/mongodb/mongodb-kubernetes/pkg/util"
	"github.com/mongodb/mongodb-kubernetes/pkg/util/architectures"
	"github.com/mongodb/mongodb-kubernetes/pkg/util/env"
	"github.com/mongodb/mongodb-kubernetes/pkg/util/merge"
	"github.com/mongodb/mongodb-kubernetes/pkg/util/scale"
	"github.com/mongodb/mongodb-kubernetes/pkg/util/versionutil"
	"github.com/mongodb/mongodb-kubernetes/pkg/vault"
	"github.com/mongodb/mongodb-kubernetes/pkg/vault/vaultwatcher"
)

// ReconcileMongoDbShardedCluster is the reconciler for the sharded cluster
type ReconcileMongoDbShardedCluster struct {
	*ReconcileCommonController
	omConnectionFactory       om.ConnectionFactory
	memberClustersMap         map[string]client.Client
	imageUrls                 images.ImageUrls
	forceEnterprise           bool
	enableClusterMongoDBRoles bool

	initDatabaseNonStaticImageVersion string
	databaseNonStaticImageVersion     string

	agentDebug          bool
	agentDebugImage     string
	mongodbProxyImage   string
	imagePullPolicy     corev1.PullPolicy
	backupEnableDelay   time.Duration
	defaultArchitecture architectures.DefaultArchitecture
	defaultImageType    architectures.ImageType

	// certManagerReadiness is used to make sure the managed-certificate path fails with
	// a clear message when certmanager is not ready, instead of trying and getting a permission error.
	certManagerReadiness certs.CertManagerReadiness
}

func newShardedClusterReconciler(ctx context.Context, kubeClient client.Client, imageUrls images.ImageUrls, initDatabaseNonStaticImageVersion, databaseNonStaticImageVersion string, forceEnterprise, enableClusterMongoDBRoles, agentDebug bool, agentDebugImage string, mongodbProxyImage string, imagePullPolicy corev1.PullPolicy, defaultArchitecture architectures.DefaultArchitecture, defaultImageType architectures.ImageType, memberClusterMap map[string]client.Client, omFunc om.ConnectionFactory, backupEnableDelay time.Duration, omMetrics OMMetricsMultiplexer, certManagerReadiness certs.CertManagerReadiness) *ReconcileMongoDbShardedCluster {
	return &ReconcileMongoDbShardedCluster{
		ReconcileCommonController: NewReconcileCommonController(ctx, kubeClient, omMetrics),
		omConnectionFactory:       omFunc,
		memberClustersMap:         memberClusterMap,
		forceEnterprise:           forceEnterprise,
		imageUrls:                 imageUrls,
		enableClusterMongoDBRoles: enableClusterMongoDBRoles,

		initDatabaseNonStaticImageVersion: initDatabaseNonStaticImageVersion,
		databaseNonStaticImageVersion:     databaseNonStaticImageVersion,

		agentDebug:          agentDebug,
		agentDebugImage:     agentDebugImage,
		mongodbProxyImage:   mongodbProxyImage,
		imagePullPolicy:     imagePullPolicy,
		backupEnableDelay:   backupEnableDelay,
		defaultArchitecture: defaultArchitecture,
		defaultImageType:    defaultImageType,

		certManagerReadiness: certManagerReadiness,
	}
}

type ShardedClusterDeploymentState struct {
	CommonDeploymentState `json:",inline"`
	LastAchievedSpec      *mdbv1.MongoDbSpec   `json:"lastAchievedSpec"`
	LastConfiguredRoles   []string             `json:"lastConfiguredRoles"`
	Status                *mdbv1.MongoDbStatus `json:"status"`
	// ShardsInRemoval are the replica sets of shards whose removal is in progress; empty once it completes.
	ShardsInRemoval []string `json:"shardsInRemoval,omitempty"`
}

// updateStatusFromResourceStatus updates the status in the deployment state with values from the resource status with additional ensurance that no data is accidentally lost.
// In a rare situation when we're performing an upgrade of the operator from non-deployment state version (<=1.27) the migrateToNewDeploymentState
// function correctly migrates the sizes of the cluster, but then, in case of an early return (in case of any error or waiting too long for the sts/agents)
// the updateStatus might clear the migrated data.
// This function ensures we're copying the status, but at the same time we're not losing those sizes from the deployment state.
// The logic of updateStatus in the reconciler works on options. If the option is not passed, the value is not updated, but it's also not cleared if the option is not passed.
// Early returns with updateStatus don't pass any options, so the calculated status shouldn't clear the sizes we've just calculated into the deployment state.
func (s *ShardedClusterDeploymentState) updateStatusFromResourceStatus(statusFromResource mdbv1.MongoDbStatus) {
	resultStatus := statusFromResource.DeepCopy()
	if resultStatus.SizeStatusInClusters == nil && s.Status.SizeStatusInClusters != nil {
		resultStatus.SizeStatusInClusters = s.Status.SizeStatusInClusters.DeepCopy()
	}
	s.Status = resultStatus
}

func NewShardedClusterDeploymentState() *ShardedClusterDeploymentState {
	return &ShardedClusterDeploymentState{
		CommonDeploymentState: CommonDeploymentState{ClusterMapping: map[string]int{}},
		LastAchievedSpec:      &mdbv1.MongoDbSpec{},
		LastConfiguredRoles:   []string{},
		Status:                &mdbv1.MongoDbStatus{},
	}
}

func (r *ShardedClusterReconcileHelper) initializeMemberClusters(globalMemberClustersMap map[string]client.Client, log *zap.SugaredLogger) error {
	mongoDB := r.sc
	shardsMap := r.desiredShardsConfiguration
	configSrvSpecList := r.desiredConfigServerConfiguration.ClusterSpecList
	mongosClusterSpecList := r.desiredMongosConfiguration.ClusterSpecList
	if mongoDB.Spec.IsMultiCluster() {
		if !multicluster.IsMemberClusterMapInitializedForMultiCluster(globalMemberClustersMap) {
			return xerrors.Errorf("member clusters have to be initialized for MultiCluster Sharded Cluster topology")
		}

		allReferencedClusterNamesMap := map[string]struct{}{}
		for _, clusterSpecItem := range configSrvSpecList {
			allReferencedClusterNamesMap[clusterSpecItem.ClusterName] = struct{}{}
		}
		for _, clusterSpecItem := range mongosClusterSpecList {
			allReferencedClusterNamesMap[clusterSpecItem.ClusterName] = struct{}{}
		}
		for _, shardComponentSpec := range shardsMap {
			for _, clusterSpecItem := range shardComponentSpec.ClusterSpecList {
				allReferencedClusterNamesMap[clusterSpecItem.ClusterName] = struct{}{}
			}
		}
		var allReferencedClusterNames []string
		for clusterName := range allReferencedClusterNamesMap {
			allReferencedClusterNames = append(allReferencedClusterNames, clusterName)
		}
		slices.Sort(allReferencedClusterNames)

		r.deploymentState.ClusterMapping = multicluster.AssignIndexesForMemberClusterNames(r.deploymentState.ClusterMapping, allReferencedClusterNames)

		configSrvGetLastAppliedMembersFunc := func(memberClusterName string) int {
			if count, ok := r.deploymentState.Status.SizeStatusInClusters.ConfigServerMongodsInClusters[memberClusterName]; ok {
				return count
			} else {
				return 0
			}
		}
		r.configSrvMemberClusters = createMemberClusterListFromClusterSpecList(configSrvSpecList, globalMemberClustersMap, log, r.deploymentState.ClusterMapping, configSrvGetLastAppliedMembersFunc, false)

		mongosGetLastAppliedMembersFunc := func(memberClusterName string) int {
			if count, ok := r.deploymentState.Status.SizeStatusInClusters.MongosCountInClusters[memberClusterName]; ok {
				return count
			} else {
				return 0
			}
		}
		r.mongosMemberClusters = createMemberClusterListFromClusterSpecList(mongosClusterSpecList, globalMemberClustersMap, log, r.deploymentState.ClusterMapping, mongosGetLastAppliedMembersFunc, false)
		r.shardsMemberClustersMap, r.allShardsMemberClusters = r.createShardsMemberClusterLists(shardsMap, globalMemberClustersMap, log, r.deploymentState, false)
	} else {
		r.shardsMemberClustersMap, r.allShardsMemberClusters = r.createShardsMemberClusterLists(shardsMap, globalMemberClustersMap, log, r.deploymentState, true)

		// SizeStatusInClusters is the primary struct for storing state, designed with multi-cluster support in mind.
		// For a single-cluster setup, we first attempt to read from the fields in SizeStatusInClusters,
		// falling back to the legacy structure (MongodbShardedClusterSizeConfig) if they are unavailable. The fallback
		// is to be defensive but with the migration performed at the beginning of the reconcile (if necessary), there
		// should be no case of having only the legacy fields populated in the state.
		configSrvCount, configSrvCountExists := r.deploymentState.Status.SizeStatusInClusters.ConfigServerMongodsInClusters[multicluster.LegacyCentralClusterName]
		if !configSrvCountExists {
			configSrvCount = r.deploymentState.Status.ConfigServerCount
		}
		r.configSrvMemberClusters = []multicluster.MemberCluster{multicluster.GetLegacyCentralMemberCluster(configSrvCount, 0, r.commonController.client, r.commonController.SecretClient)}

		mongosCount, mongosCountExists := r.deploymentState.Status.SizeStatusInClusters.MongosCountInClusters[multicluster.LegacyCentralClusterName]
		if !mongosCountExists {
			mongosCount = r.deploymentState.Status.MongosCount
		}
		r.mongosMemberClusters = []multicluster.MemberCluster{multicluster.GetLegacyCentralMemberCluster(mongosCount, 0, r.commonController.client, r.commonController.SecretClient)}
	}

	r.allMemberClusters = r.createAllMemberClustersList()

	log.Debugf("Initialized shards member cluster list: %+v", util.Transform(r.allShardsMemberClusters, func(m multicluster.MemberCluster) string {
		// TODO Replicas is not relevant when iterating over allShardsMemberClusters; construct full list by iterating over shardsMemberClustersMap
		return fmt.Sprintf("{Name: %s, Index: %d, Replicas: %d, Active: %t, Healthy: %t}", m.Name, m.Index, m.Replicas, m.Active, m.Healthy)
	}))
	log.Debugf("Initialized mongos member cluster list: %+v", util.Transform(r.mongosMemberClusters, func(m multicluster.MemberCluster) string {
		return fmt.Sprintf("{Name: %s, Index: %d, Replicas: %d, Active: %t, Healthy: %t}", m.Name, m.Index, m.Replicas, m.Active, m.Healthy)
	}))
	log.Debugf("Initialized config servers member cluster list: %+v", util.Transform(r.configSrvMemberClusters, func(m multicluster.MemberCluster) string {
		return fmt.Sprintf("{Name: %s, Index: %d, Replicas: %d, Active: %t, Healthy: %t}", m.Name, m.Index, m.Replicas, m.Active, m.Healthy)
	}))
	return nil
}

// createAllMemberClustersList is returning a list of all unique member clusters used across all clusterSpecLists.
func (r *ShardedClusterReconcileHelper) createAllMemberClustersList() []multicluster.MemberCluster {
	var allClusters []multicluster.MemberCluster
	allClusters = append(allClusters, r.allShardsMemberClusters...)
	allClusters = append(allClusters, r.mongosMemberClusters...)
	allClusters = append(allClusters, r.configSrvMemberClusters...)
	allClustersMap := map[string]multicluster.MemberCluster{}
	for _, memberCluster := range allClusters {
		// we deliberately reset replicas to not use it accidentally
		// allClustersMap contains unique cluster names across all clusterSpecLists, but replicas part will be invalid
		memberCluster.Replicas = 0
		allClustersMap[memberCluster.Name] = memberCluster
	}

	allClusters = nil
	for _, memberCluster := range allClustersMap {
		allClusters = append(allClusters, memberCluster)
	}
	return allClusters
}

// createShardsMemberClusterLists creates a list of member clusters from the current desired shards configuration.
// legacyMemberCluster parameter is used to indicate the member cluster should be marked as Legacy for reusing this function also in single-cluster mode.
func (r *ShardedClusterReconcileHelper) createShardsMemberClusterLists(shardsMap map[int]*mdbv1.ShardedClusterComponentSpec, globalMemberClustersMap map[string]client.Client, log *zap.SugaredLogger, deploymentState *ShardedClusterDeploymentState, legacyMemberCluster bool) (map[int][]multicluster.MemberCluster, []multicluster.MemberCluster) {
	shardMemberClustersMap := map[int][]multicluster.MemberCluster{}
	var allShardsMemberClusters []multicluster.MemberCluster
	alreadyAdded := map[string]struct{}{}
	// Shards can have different member clusters specified in spec.ShardSpec.ClusterSpecList and in shard overrides.
	// Here we construct a unique list of member clusters on which shards are deployed
	for shardIdx, shardSpec := range shardsMap {
		shardGetLastAppliedMembersFunc := func(memberClusterName string) int {
			shardOverridesInClusters := deploymentState.Status.SizeStatusInClusters.ShardOverridesInClusters
			if _, ok := shardOverridesInClusters[r.sc.ShardName(shardIdx)]; ok {
				if count, ok := shardOverridesInClusters[r.sc.ShardName(shardIdx)][memberClusterName]; ok {
					// If we stored an override for this shard in the status, get the member count from it
					return count
				}
			}
			// Because we store one common distribution for all shards in ShardMongodsInClusters, we need to make sure
			// we assign a size of 0 to newly created shards, as they haven't scaled yet.
			if shardIdx >= deploymentState.Status.ShardCount {
				return 0
			}
			if count, ok := deploymentState.Status.SizeStatusInClusters.ShardMongodsInClusters[memberClusterName]; ok {
				// Otherwise get the default one ShardMongodsInClusters
				// ShardMongodsInClusters is not correct in the edge case where all shards are overridden
				// but we won't enter this branch as we check for override in the branch above
				// This edge case is tested in e2e_multi_cluster_sharded_scaling_all_shard_overrides
				return count
			}

			return 0
		}
		// we use here shardSpec.ClusterSpecList directly as it's already a "processed" one from shardMap
		shardMemberClustersMap[shardIdx] = createMemberClusterListFromClusterSpecList(shardSpec.ClusterSpecList, globalMemberClustersMap, log, deploymentState.ClusterMapping, shardGetLastAppliedMembersFunc, legacyMemberCluster)

		for _, shardMemberCluster := range shardMemberClustersMap[shardIdx] {
			if _, ok := alreadyAdded[shardMemberCluster.Name]; !ok {
				// We don't care from which shard we use memberCluster for this list;
				// we deliberately reset Replicas to not accidentally use it
				shardMemberCluster.Replicas = 0
				allShardsMemberClusters = append(allShardsMemberClusters, shardMemberCluster)
				alreadyAdded[shardMemberCluster.Name] = struct{}{}
			}
		}
	}

	return shardMemberClustersMap, allShardsMemberClusters
}

func (r *ShardedClusterReconcileHelper) maxShardCount() int {
	return max(r.sc.Spec.ShardCount, r.deploymentState.Status.ShardCount)
}

// shardK8sNameToIndex returns a map from K8s shard StatefulSet name to shard index.
func (r *ShardedClusterReconcileHelper) shardK8sNameToIndex() map[string]int {
	mapping := map[string]int{}
	for shardIdx := 0; shardIdx < r.maxShardCount(); shardIdx++ {
		mapping[r.sc.ShardName(shardIdx)] = shardIdx
	}
	return mapping
}

// prepareDesiredShardsConfiguration calculates full expected configuration of sharded cluster spec resource.
// It returns map of each shard (by index) with its configuration over all clusters and applying all pods spec overrides.
// In other words, this function is rendering final configuration of each shard over all member clusters applying all override logic.
// The reconciler implementation should refer to this structure only without taking into consideration complexities of MongoDbSpec wrt sharded clusters.
func (r *ShardedClusterReconcileHelper) prepareDesiredShardsConfiguration() map[int]*mdbv1.ShardedClusterComponentSpec {
	spec := r.sc.Spec.DeepCopy()
	spec.ShardSpec.ClusterSpecList = spec.GetShardClusterSpecList()

	// We don't need to do the same for shardOverrides for single-cluster as shardOverrides[].ClusterSpecList can be set only for Multi-Cluster mode.
	// And we don't need that artificial legacy cluster as for single-cluster all necessary configuration is defined top-level.

	// We create here a collapsed structure of each shard configuration with all overrides applied to make the final configuration.
	// For single cluster deployment it will be a single-element ClusterSpecList for each shard.
	// For multiple clusters, each shard will have configuration specified for each member cluster.
	shardComponentSpecs := map[int]*mdbv1.ShardedClusterComponentSpec{}

	for shardIdx := 0; shardIdx < r.maxShardCount(); shardIdx++ {
		topLevelPersistenceOverride, topLevelPodSpecOverride := getShardTopLevelOverrides(spec, shardIdx)

		shardComponentSpec := *spec.ShardSpec.DeepCopy()
		shardComponentSpec.ClusterSpecList = processClusterSpecList(shardComponentSpec.ClusterSpecList, topLevelPodSpecOverride, topLevelPersistenceOverride)
		shardComponentSpecs[shardIdx] = &shardComponentSpec
	}

	for _, shardOverride := range expandShardOverrides(spec.ShardOverrides) {
		// guaranteed to have one shard name in expandedShardOverrides
		shardName := shardOverride.ShardNames[0]
		shardIndex := r.shardK8sNameToIndex()[shardName]
		// here we copy the whole element and overwrite at the end of every iteration
		defaultShardConfiguration := shardComponentSpecs[shardIndex].DeepCopy()
		topLevelPersistenceOverride, topLevelPodSpecOverride := getShardTopLevelOverrides(spec, shardIndex)
		shardComponentSpecs[shardIndex] = processShardOverride(spec, shardOverride, defaultShardConfiguration, topLevelPodSpecOverride, topLevelPersistenceOverride)
	}
	return shardComponentSpecs
}

func getShardTopLevelOverrides(spec *mdbv1.MongoDbSpec, shardIdx int) (*v1.Persistence, *corev1.PodTemplateSpec) {
	topLevelPodSpecOverride, topLevelPersistenceOverride := extractOverridesFromPodSpec(spec.ShardPodSpec)

	// specific shard level sts and persistence override
	// TODO: as of 1.30 we deprecated ShardSpecificPodSpec, we should completely get rid of it in a few releases
	if shardIdx < len(spec.ShardSpecificPodSpec) {
		shardSpecificPodSpec := spec.ShardSpecificPodSpec[shardIdx]
		if shardSpecificPodSpec.PodTemplateWrapper.PodTemplate != nil {
			// We replace the override instead of merging it, because in single-cluster the override wasn't merging
			// those specs; we keep the same behavior for backwards compatibility
			topLevelPodSpecOverride = shardSpecificPodSpec.PodTemplateWrapper.PodTemplate.DeepCopy()
		}
		// ShardSpecificPodSpec applies to both template and persistence
		if shardSpecificPodSpec.Persistence != nil {
			topLevelPersistenceOverride = shardSpecificPodSpec.Persistence.DeepCopy()
		}
	}
	return topLevelPersistenceOverride, topLevelPodSpecOverride
}

func mergeOverrideClusterSpecList(shardOverride mdbv1.ShardOverride, defaultShardConfiguration *mdbv1.ShardedClusterComponentSpec, topLevelPodSpecOverride *corev1.PodTemplateSpec, topLevelPersistenceOverride *v1.Persistence) *mdbv1.ShardedClusterComponentSpec {
	finalShardConfiguration := defaultShardConfiguration.DeepCopy()
	// We override here all elements of ClusterSpecList, but statefulset overrides if provided here
	// will be merged on top of previous sts overrides.
	for shardOverrideClusterSpecIdx := range shardOverride.ClusterSpecList {
		shardOverrideClusterSpecItem := &shardOverride.ClusterSpecList[shardOverrideClusterSpecIdx]
		foundIdx := slices.IndexFunc(defaultShardConfiguration.ClusterSpecList, func(item mdbv1.ClusterSpecItem) bool {
			return item.ClusterName == shardOverrideClusterSpecItem.ClusterName
		})
		// If the cluster is not found, it means this ShardOverride adds a new cluster that was not in ClusterSpecList
		// We need to propagate top level specs, from e.g ShardPodSpec or ShardSpecificPodSpec, and apply a merge
		if foundIdx == -1 {
			if shardOverrideClusterSpecItem.StatefulSetConfiguration == nil {
				shardOverrideClusterSpecItem.StatefulSetConfiguration = &v1.StatefulSetConfiguration{}
			}
			// We only need to perform a merge if there is a top level override, otherwise we keep an empty sts configuration
			if topLevelPodSpecOverride != nil {
				shardOverrideClusterSpecItem.StatefulSetConfiguration.SpecWrapper.Spec.Template = merge.PodTemplateSpecs(*topLevelPodSpecOverride, shardOverrideClusterSpecItem.StatefulSetConfiguration.SpecWrapper.Spec.Template)
			}
			if (shardOverrideClusterSpecItem.PodSpec == nil || shardOverrideClusterSpecItem.PodSpec.Persistence == nil) &&
				topLevelPersistenceOverride != nil {
				shardOverrideClusterSpecItem.PodSpec = &mdbv1.MongoDbPodSpec{
					Persistence: topLevelPersistenceOverride.DeepCopy(),
				}
			}
			continue
		}
		finalShardConfigurationClusterSpecItem := finalShardConfiguration.ClusterSpecList[foundIdx]
		if finalShardConfigurationClusterSpecItem.StatefulSetConfiguration != nil {
			if shardOverrideClusterSpecItem.StatefulSetConfiguration == nil {
				shardOverrideClusterSpecItem.StatefulSetConfiguration = finalShardConfigurationClusterSpecItem.StatefulSetConfiguration
			} else {
				shardOverrideClusterSpecItem.StatefulSetConfiguration.SpecWrapper.Spec = merge.StatefulSetSpecs(finalShardConfigurationClusterSpecItem.StatefulSetConfiguration.SpecWrapper.Spec, shardOverrideClusterSpecItem.StatefulSetConfiguration.SpecWrapper.Spec)
			}
		}

		if shardOverrideClusterSpecItem.Members == nil {
			shardOverrideClusterSpecItem.Members = new(finalShardConfigurationClusterSpecItem.Members)
		}

		if shardOverrideClusterSpecItem.MemberConfig == nil {
			shardOverrideClusterSpecItem.MemberConfig = finalShardConfigurationClusterSpecItem.MemberConfig
		}

		// The two if blocks below make sure that PodSpec (for persistence) defined at the override level applies to all
		// clusters by default, except if it is set at shardOverride.ClusterSpecList.PodSpec level
		if shardOverride.PodSpec != nil {
			finalShardConfigurationClusterSpecItem.PodSpec = shardOverride.PodSpec
		}
		if shardOverrideClusterSpecItem.PodSpec == nil {
			shardOverrideClusterSpecItem.PodSpec = finalShardConfigurationClusterSpecItem.PodSpec
		}
	}

	// we reconstruct clusterSpecList from shardOverride list
	finalShardConfiguration.ClusterSpecList = nil
	for i := range shardOverride.ClusterSpecList {
		so := shardOverride.ClusterSpecList[i].DeepCopy()
		// guaranteed to be non-nil here
		members := *shardOverride.ClusterSpecList[i].Members

		// We need to retrieve the original ExternalAccessConfiguration because shardOverride struct doesn't contain
		// the field
		var externalAccessConfiguration *mdbv1.ExternalAccessConfiguration
		foundIdx := slices.IndexFunc(defaultShardConfiguration.ClusterSpecList, func(item mdbv1.ClusterSpecItem) bool {
			return item.ClusterName == so.ClusterName
		})
		if foundIdx != -1 {
			externalAccessConfiguration = defaultShardConfiguration.ClusterSpecList[foundIdx].ExternalAccessConfiguration
		}

		finalShardConfiguration.ClusterSpecList = append(finalShardConfiguration.ClusterSpecList, mdbv1.ClusterSpecItem{
			ClusterName:                 so.ClusterName,
			ExternalAccessConfiguration: externalAccessConfiguration,
			Members:                     members,
			MemberConfig:                so.MemberConfig,
			StatefulSetConfiguration:    so.StatefulSetConfiguration,
			PodSpec:                     so.PodSpec,
		})
	}

	return finalShardConfiguration
}

// ShardOverrides can apply to multiple shard (e.g shardNames: ["sh-0", "sh-2"])
// we expand overrides to get a list with each entry applying to a single shard
func expandShardOverrides(initialOverrides []mdbv1.ShardOverride) []mdbv1.ShardOverride {
	var expandedShardOverrides []mdbv1.ShardOverride
	for _, shardOverride := range initialOverrides {
		for _, shardName := range shardOverride.ShardNames {
			shardOverrideCopy := shardOverride.DeepCopy()
			shardOverrideCopy.ShardNames = []string{shardName}
			expandedShardOverrides = append(expandedShardOverrides, *shardOverrideCopy)
		}
	}
	return expandedShardOverrides
}

func processShardOverride(spec *mdbv1.MongoDbSpec, shardOverride mdbv1.ShardOverride, defaultShardConfiguration *mdbv1.ShardedClusterComponentSpec, topLevelPodSpecOverride *corev1.PodTemplateSpec, topLevelPersistenceOverride *v1.Persistence) *mdbv1.ShardedClusterComponentSpec {
	if shardOverride.Agent != nil {
		defaultShardConfiguration.Agent = *shardOverride.Agent
	}
	if shardOverride.AdditionalMongodConfig != nil {
		defaultShardConfiguration.AdditionalMongodConfig = shardOverride.AdditionalMongodConfig.DeepCopy()
	}
	// in single cluster, we put members override in a legacy cluster
	if shardOverride.Members != nil && !spec.IsMultiCluster() {
		// it's guaranteed it will have 1 element
		defaultShardConfiguration.ClusterSpecList[0].Members = *shardOverride.Members
	}

	if shardOverride.MemberConfig != nil && !spec.IsMultiCluster() {
		defaultShardConfiguration.ClusterSpecList[0].MemberConfig = shardOverride.MemberConfig
	}

	// in single-cluster we need to override podspec of the first dummy member cluster, as we won't go into shardOverride.ClusterSpecList iteration below
	if shardOverride.PodSpec != nil && !spec.IsMultiCluster() {
		defaultShardConfiguration.ClusterSpecList[0].PodSpec = shardOverride.PodSpec
	}

	// The below loop makes the field ShardOverrides.StatefulSetConfiguration the default configuration for
	// stateful sets in all clusters for that shard. The merge priority order is the following (lowest to highest):
	// ShardSpec.ClusterSpecList.StatefulSetConfiguration -> ShardOverrides.StatefulSetConfiguration -> ShardOverrides.ClusterSpecList.StatefulSetConfiguration
	if shardOverride.StatefulSetConfiguration != nil {
		for idx := range defaultShardConfiguration.ClusterSpecList {
			// Handle case where defaultShardConfiguration.ClusterSpecList[idx].StatefulSetConfiguration is nil
			if defaultShardConfiguration.ClusterSpecList[idx].StatefulSetConfiguration == nil {
				defaultShardConfiguration.ClusterSpecList[idx].StatefulSetConfiguration = &v1.StatefulSetConfiguration{}
			}
			defaultShardConfiguration.ClusterSpecList[idx].StatefulSetConfiguration.SpecWrapper.Spec = merge.StatefulSetSpecs(defaultShardConfiguration.ClusterSpecList[idx].StatefulSetConfiguration.SpecWrapper.Spec, shardOverride.StatefulSetConfiguration.SpecWrapper.Spec)
		}
	}

	// Merge existing clusterSpecList with clusterSpecList from a specific shard override.
	// In single-cluster shardOverride cannot have any ClusterSpecList elements.
	if shardOverride.ClusterSpecList != nil {
		return mergeOverrideClusterSpecList(shardOverride, defaultShardConfiguration, topLevelPodSpecOverride, topLevelPersistenceOverride)
	} else {
		return defaultShardConfiguration
	}
}

func extractOverridesFromPodSpec(podSpec *mdbv1.MongoDbPodSpec) (*corev1.PodTemplateSpec, *v1.Persistence) {
	var podTemplateOverride *corev1.PodTemplateSpec
	var persistenceOverride *v1.Persistence
	if podSpec != nil {
		if podSpec.PodTemplateWrapper.PodTemplate != nil {
			podTemplateOverride = podSpec.PodTemplateWrapper.PodTemplate
		}
		if podSpec.Persistence != nil {
			persistenceOverride = podSpec.Persistence
		}
	}
	return podTemplateOverride, persistenceOverride
}

// prepareDesiredMongosConfiguration calculates full expected configuration of mongos resource.
// It returns a configuration for all clusters and applying all pods spec overrides.
// In other words, this function is rendering final configuration for the mongos over all member clusters applying all override logic.
// The reconciler implementation should refer to this structure only without taking into consideration complexities of MongoDbSpec wrt mongos.
// We share the same logic and data structures used for Config Server, although some fields are not relevant for mongos
// e.g MemberConfig. They will simply be ignored when the database is constructed
func (r *ShardedClusterReconcileHelper) prepareDesiredMongosConfiguration() *mdbv1.ShardedClusterComponentSpec {
	spec := r.sc.Spec.DeepCopy()
	spec.MongosSpec.ClusterSpecList = spec.GetMongosClusterSpecList()

	topLevelPodSpecOverride, topLevelPersistenceOverride := extractOverridesFromPodSpec(spec.MongosPodSpec)
	mongosComponentSpec := spec.MongosSpec.DeepCopy()
	mongosComponentSpec.ClusterSpecList = processClusterSpecList(mongosComponentSpec.ClusterSpecList, topLevelPodSpecOverride, topLevelPersistenceOverride)

	return mongosComponentSpec
}

// prepareDesiredConfigServerConfiguration works the same way as prepareDesiredMongosConfiguration, but for config server
func (r *ShardedClusterReconcileHelper) prepareDesiredConfigServerConfiguration() *mdbv1.ShardedClusterComponentSpec {
	spec := r.sc.Spec.DeepCopy()
	spec.ConfigSrvSpec.ClusterSpecList = spec.GetConfigSrvClusterSpecList()

	topLevelPodSpecOverride, topLevelPersistenceOverride := extractOverridesFromPodSpec(spec.ConfigSrvPodSpec)
	configSrvComponentSpec := spec.ConfigSrvSpec.DeepCopy()
	configSrvComponentSpec.ClusterSpecList = processClusterSpecList(configSrvComponentSpec.ClusterSpecList, topLevelPodSpecOverride, topLevelPersistenceOverride)

	return configSrvComponentSpec
}

// processClusterSpecList is a function shared by prepare desired configuration functions for shards, mongos and config servers
// it iterates through currently defined clusterSpecLists and set the correct STS configurations and persistence values,
// depending on top level overrides
func processClusterSpecList(
	clusterSpecList []mdbv1.ClusterSpecItem,
	topLevelPodSpecOverride *corev1.PodTemplateSpec,
	topLevelPersistenceOverride *v1.Persistence,
) []mdbv1.ClusterSpecItem {
	for i := range clusterSpecList {
		// we will store final sts overrides for each cluster in clusterSpecItem.StatefulSetOverride
		// therefore we initialize it here and merge into it in case there is anything to override in the first place
		// in case higher level overrides are empty, we just use whatever is specified in clusterSpecItem (maybe nothing as well)
		if topLevelPodSpecOverride != nil {
			if clusterSpecList[i].StatefulSetConfiguration == nil {
				clusterSpecList[i].StatefulSetConfiguration = &v1.StatefulSetConfiguration{}
			}
			clusterSpecList[i].StatefulSetConfiguration.SpecWrapper.Spec.Template = merge.PodTemplateSpecs(*topLevelPodSpecOverride.DeepCopy(), clusterSpecList[i].StatefulSetConfiguration.SpecWrapper.Spec.Template)
		}
		if clusterSpecList[i].PodSpec == nil {
			clusterSpecList[i].PodSpec = &mdbv1.MongoDbPodSpec{}
		}
		if topLevelPersistenceOverride != nil {
			if clusterSpecList[i].PodSpec.Persistence == nil {
				clusterSpecList[i].PodSpec.Persistence = topLevelPersistenceOverride.DeepCopy()
			}
		}
		// If the MemberConfigs count is smaller than the number of numbers, append default values
		for j := range clusterSpecList[i].Members {
			if j >= len(clusterSpecList[i].MemberConfig) {
				clusterSpecList[i].MemberConfig = append(clusterSpecList[i].MemberConfig, automationconfig.MemberOptions{
					Votes:    new(1),
					Priority: new("1"),
					Tags:     nil,
				})
			}
		}
		// Explicitly set PodTemplate field to nil, as the pod template configuration is stored in StatefulSetConfiguration
		// in the processed ShardedClusterComponentSpec structures.
		// PodSpec should only be used for Persistence
		clusterSpecList[i].PodSpec.PodTemplateWrapper.PodTemplate = nil
	}
	return clusterSpecList
}

type ShardedClusterReconcileHelper struct {
	commonController          *ReconcileCommonController
	omConnectionFactory       om.ConnectionFactory
	imageUrls                 images.ImageUrls
	forceEnterprise           bool
	enableClusterMongoDBRoles bool
	automationAgentVersion    string

	initDatabaseNonStaticImageVersion string
	databaseNonStaticImageVersion     string

	agentDebug          bool
	agentDebugImage     string
	mongodbProxyImage   string
	imagePullPolicy     corev1.PullPolicy
	backupEnableDelay   time.Duration
	defaultArchitecture architectures.DefaultArchitecture
	defaultImageType    architectures.ImageType

	// sc is the resource being reconciled
	sc *mdbv1.MongoDB

	// desired Configurations structs contain the target state - they reflect applying all the override rules to render the final, desired configuration
	desiredShardsConfiguration       map[int]*mdbv1.ShardedClusterComponentSpec
	desiredConfigServerConfiguration *mdbv1.ShardedClusterComponentSpec
	desiredMongosConfiguration       *mdbv1.ShardedClusterComponentSpec

	// all member clusters here contain the number of members set to the current state read from deployment state
	shardsMemberClustersMap map[int][]multicluster.MemberCluster
	allShardsMemberClusters []multicluster.MemberCluster
	configSrvMemberClusters []multicluster.MemberCluster
	mongosMemberClusters    []multicluster.MemberCluster
	allMemberClusters       []multicluster.MemberCluster

	// deploymentState is a helper structure containing the current deployment state
	// It's initialized at the beginning of the reconcile and stored whenever we need to save changes to the deployment state.
	// Also, deploymentState is always persisted in updateStatus method.
	deploymentState *ShardedClusterDeploymentState

	stateStore *StateStore[ShardedClusterDeploymentState]

	// This parameter helps us decide whether write operations should be conducted in the constructor.
	readOnly bool

	// certManagerReadiness is decided once at startup, see ReconcileMongoDbShardedCluster. The
	// managed-certificate path fails with a clear message when it is not ready.
	certManagerReadiness certs.CertManagerReadiness
}

func NewReadOnlyClusterReconcilerHelper(
	ctx context.Context,
	reconciler *ReconcileCommonController,
	sc *mdbv1.MongoDB,
	globalMemberClustersMap map[string]client.Client,
	log *zap.SugaredLogger,
	backupEnableDelay time.Duration,
) (*ShardedClusterReconcileHelper, error) {
	// This helper only reads the deployment state, it never issues certificates, so the readiness
	// stays not ready. It never renders a StatefulSet either, so it carries no proxy image and no
	// pull policy.
	return newShardedClusterReconcilerHelper(ctx, reconciler, nil, "", "", false, false, false, "", "", "",
		architectures.NonStatic, "", sc, globalMemberClustersMap, nil, log, true, backupEnableDelay, certs.CertManagerReadiness{})
}

func NewShardedClusterReconcilerHelper(
	ctx context.Context,
	reconciler *ReconcileCommonController,
	imageUrls images.ImageUrls,
	initDatabaseNonStaticImageVersion,
	databaseNonStaticImageVersion string,
	forceEnterprise bool,
	enableClusterMongoDBRoles bool,
	agentDebug bool,
	agentDebugImage string,
	mongodbProxyImage string,
	imagePullPolicy corev1.PullPolicy,
	defaultArchitecture architectures.DefaultArchitecture,
	defaultImageType architectures.ImageType,
	sc *mdbv1.MongoDB,
	globalMemberClustersMap map[string]client.Client,
	omConnectionFactory om.ConnectionFactory,
	log *zap.SugaredLogger,
	backupEnableDelay time.Duration,
	certManagerReadiness certs.CertManagerReadiness,
) (*ShardedClusterReconcileHelper, error) {
	return newShardedClusterReconcilerHelper(ctx, reconciler, imageUrls, initDatabaseNonStaticImageVersion,
		databaseNonStaticImageVersion, forceEnterprise, enableClusterMongoDBRoles, agentDebug, agentDebugImage, mongodbProxyImage, imagePullPolicy, defaultArchitecture, defaultImageType, sc, globalMemberClustersMap, omConnectionFactory, log, false, backupEnableDelay, certManagerReadiness)
}

func newShardedClusterReconcilerHelper(
	ctx context.Context,
	reconciler *ReconcileCommonController,
	imageUrls images.ImageUrls,
	initDatabaseNonStaticImageVersion,
	databaseNonStaticImageVersion string,
	forceEnterprise bool,
	enableClusterMongoDBRoles bool,
	agentDebug bool,
	agentDebugImage string,
	mongodbProxyImage string,
	imagePullPolicy corev1.PullPolicy,
	defaultArchitecture architectures.DefaultArchitecture,
	defaultImageType architectures.ImageType,
	sc *mdbv1.MongoDB,
	globalMemberClustersMap map[string]client.Client,
	omConnectionFactory om.ConnectionFactory,
	log *zap.SugaredLogger,
	readOnly bool,
	backupEnableDelay time.Duration,
	certManagerReadiness certs.CertManagerReadiness,
) (*ShardedClusterReconcileHelper, error) {
	// It's a workaround for single cluster topology to add there __default cluster.
	// With the multi-cluster sharded refactor, we went so far with the multi-cluster first approach so we have very few places with conditional single/multi logic.
	// Therefore, some parts of the reconciler logic uses that globalMemberClusterMap even in single-cluster mode (look for usages of createShardsMemberClusterLists) and expect
	// to have __default member cluster defined in the globalMemberClustersMap as the __default member cluster is artificially added in initializeMemberClusters to clusterSpecList
	// in single-cluster mode to simulate it's a special case of multi-cluster run.
	globalMemberClustersMap = multicluster.InitializeGlobalMemberClusterMapForSingleCluster(globalMemberClustersMap, reconciler.client)

	helper := &ShardedClusterReconcileHelper{
		commonController:          reconciler,
		omConnectionFactory:       omConnectionFactory,
		imageUrls:                 imageUrls,
		forceEnterprise:           forceEnterprise,
		enableClusterMongoDBRoles: enableClusterMongoDBRoles,

		initDatabaseNonStaticImageVersion: initDatabaseNonStaticImageVersion,
		databaseNonStaticImageVersion:     databaseNonStaticImageVersion,

		agentDebug:          agentDebug,
		agentDebugImage:     agentDebugImage,
		mongodbProxyImage:   mongodbProxyImage,
		imagePullPolicy:     imagePullPolicy,
		backupEnableDelay:   backupEnableDelay,
		defaultArchitecture: defaultArchitecture,
		defaultImageType:    defaultImageType,

		readOnly:             readOnly,
		certManagerReadiness: certManagerReadiness,
	}

	helper.sc = sc
	helper.deploymentState = NewShardedClusterDeploymentState()
	if err := helper.initializeStateStore(ctx, reconciler, sc, log); err != nil {
		return nil, xerrors.Errorf("failed to initialize sharded cluster state store: %w", err)
	}

	helper.desiredShardsConfiguration = helper.prepareDesiredShardsConfiguration()
	helper.desiredConfigServerConfiguration = helper.prepareDesiredConfigServerConfiguration()
	helper.desiredMongosConfiguration = helper.prepareDesiredMongosConfiguration()

	if err := helper.initializeMemberClusters(globalMemberClustersMap, log); err != nil {
		return nil, xerrors.Errorf("failed to initialize sharded cluster controller: %w", err)
	}
	if !readOnly {
		if err := helper.stateStore.WriteState(ctx, helper.deploymentState, log); err != nil {
			return nil, err
		}
	}

	if helper.deploymentState.Status != nil && !readOnly {
		// If we have the status in the deployment state, we make sure that status in the CR is the same.
		// Status in the deployment state takes precedence. E.g. in case of restoring CR from yaml/git, the user-facing Status field will be restored
		// from the deployment state.
		// Most of the operations should mutate only deployment state, but some parts of Sharded Cluster implementation still updates the status directly in the CR.
		// Having Status in CR synced with the deployment state allows to copy CR's Status into deployment state in updateStatus method.
		sc.Status = *helper.deploymentState.Status
	}

	return helper, nil
}

func blockScalingBothWays(desiredReplicasScalers []interfaces.MultiClusterReplicaSetScaler) error {
	scalingUp := false
	scalingDown := false
	var scalingUpLogs []string
	var scalingDownLogs []string

	// We have one scaler instance per component per cluster. That means we block scaling both ways across components,
	// but also within a single component
	// For example, if a component (e.g the config server) tries to scale up on member cluster 1 and scale down on
	// member cluster 2, reconciliation will be blocked, even if the total number of replicas for this component stays
	// the same.
	for _, mcScaler := range desiredReplicasScalers {
		desired := mcScaler.TargetReplicas()
		current := mcScaler.CurrentReplicas()
		logMessage := fmt.Sprintf("Component=%s, Cluster=%s, Current=%d, Desired=%d;",
			mcScaler.ScalerDescription(), mcScaler.MemberClusterName(), current, desired)
		if desired > current {
			scalingUp = true
			scalingUpLogs = append(scalingUpLogs, logMessage)
		}
		if desired < current {
			scalingDown = true
			scalingDownLogs = append(scalingDownLogs, logMessage)
		}
	}

	if scalingUp && scalingDown {
		return xerrors.Errorf(
			"Cannot perform scale up and scale down operations at the same time. Scaling Up: %v, Scaling Down: %v",
			scalingUpLogs, scalingDownLogs,
		)
	}

	return nil
}

func (r *ShardedClusterReconcileHelper) initializeStateStore(ctx context.Context, reconciler *ReconcileCommonController, sc *mdbv1.MongoDB, log *zap.SugaredLogger) error {
	r.deploymentState = NewShardedClusterDeploymentState()

	r.stateStore = NewStateStore[ShardedClusterDeploymentState](sc, kube.BaseOwnerReference(sc), reconciler.client)
	if state, err := r.stateStore.ReadState(ctx); err != nil {
		if errors.IsNotFound(err) {
			// If the deployment state config map is missing, then it might be either:
			//  - fresh deployment
			//  - existing deployment, but it's a first reconcile on the operator version with the new deployment state
			//  - existing deployment, but for some reason the deployment state config map has been deleted
			// In all cases, the deployment config map will be recreated from the state we're keeping and maintaining in
			// the old place (in annotations, spec.status, config maps) in order to allow for the downgrade of the operator.
			log.Infof("Migrating deployment state from annotations and status to the configmap based deployment state")
			if err := r.migrateToNewDeploymentState(sc); err != nil {
				return err
			}
			// This will migrate the deployment state to the new structure and this branch of code won't be executed again.
			// A read-only helper skips the write. Deletion uses it, and a create
			// in a terminating namespace fails, which would keep the finalizer.
			if !r.readOnly {
				if err := r.stateStore.WriteState(ctx, r.deploymentState, log); err != nil {
					return err
				}
			}
		} else {
			return err
		}
	} else {
		r.deploymentState = state
		if r.deploymentState.Status == nil {
			r.deploymentState.Status = &mdbv1.MongoDbStatus{}
		}
		if r.deploymentState.Status.SizeStatusInClusters == nil {
			r.deploymentState.Status.SizeStatusInClusters = &mdbstatus.MongodbShardedSizeStatusInClusters{}
		}
		if r.deploymentState.Status.SizeStatusInClusters.MongosCountInClusters == nil {
			r.deploymentState.Status.SizeStatusInClusters.MongosCountInClusters = map[string]int{}
		}
		if r.deploymentState.Status.SizeStatusInClusters.ConfigServerMongodsInClusters == nil {
			r.deploymentState.Status.SizeStatusInClusters.ConfigServerMongodsInClusters = map[string]int{}
		}
		if r.deploymentState.Status.SizeStatusInClusters.ShardMongodsInClusters == nil {
			r.deploymentState.Status.SizeStatusInClusters.ShardMongodsInClusters = map[string]int{}
		}
		if r.deploymentState.Status.SizeStatusInClusters.ShardOverridesInClusters == nil {
			r.deploymentState.Status.SizeStatusInClusters.ShardOverridesInClusters = map[string]map[string]int{}
		}
	}

	return nil
}

func (r *ReconcileMongoDbShardedCluster) Reconcile(ctx context.Context, request reconcile.Request) (res reconcile.Result, e error) {
	log := zap.S().With("ShardedCluster", request.NamespacedName)
	sc := &mdbv1.MongoDB{}
	reconcileResult, err := r.prepareResourceForReconciliation(ctx, request, sc, log)
	if err != nil {
		if errors.IsNotFound(err) {
			return workflow.Invalid("Object for reconciliation not found").ReconcileResult()
		}
		return reconcileResult, err
	}

	if !sc.DeletionTimestamp.IsZero() {
		return r.finalize(ctx, sc, util.MongoDBFinalizer, r, log)
	}

	if sc.IsReconciliationDisabled() {
		log.Infof("MongoDB %s/%s reconciliation disabled by %s annotation; skipping",
			sc.Namespace, sc.Name, util.DisableReconciliationAnnotation)
		return reconcile.Result{}, nil
	}

	// warn if managedCertificate.client is set but not really required/used by the operator
	sc.SetWarnings(certs.UnusedClientConfigured(sc))

	reconcilerHelper, err := NewShardedClusterReconcilerHelper(ctx, r.ReconcileCommonController, r.imageUrls, r.initDatabaseNonStaticImageVersion, r.databaseNonStaticImageVersion, r.forceEnterprise, r.enableClusterMongoDBRoles, r.agentDebug, r.agentDebugImage, r.mongodbProxyImage, r.imagePullPolicy, r.defaultArchitecture, r.defaultImageType, sc, r.memberClustersMap, r.omConnectionFactory, log, r.backupEnableDelay, r.certManagerReadiness)
	if err != nil {
		return r.updateStatus(ctx, sc, workflow.Failed(xerrors.Errorf("Failed to initialize sharded cluster reconciler: %w", err)), log)
	}
	return reconcilerHelper.Reconcile(ctx, log)
}

// OnDelete tries to complete a Deletion reconciliation event
func (r *ReconcileMongoDbShardedCluster) OnDelete(ctx context.Context, obj runtime.Object, log *zap.SugaredLogger) error {
	sc := obj.(*mdbv1.MongoDB)
	r.ReleaseOtelExporter(sc.Status.Link, log)
	if sc.IsReconciliationDisabled() {
		log.Infof("MongoDB %s/%s OnDelete skipped due to %s annotation",
			sc.Namespace, sc.Name, util.DisableReconciliationAnnotation)
		return nil
	}
	// The deletion path reads the deployment state without writing it. A write
	// would recreate the <name>-state ConfigMap. Kubernetes rejects that create
	// in a terminating namespace and the finalizer would never complete.
	reconcilerHelper, err := newShardedClusterReconcilerHelper(ctx, r.ReconcileCommonController, r.imageUrls, r.initDatabaseNonStaticImageVersion, r.databaseNonStaticImageVersion, r.forceEnterprise, r.enableClusterMongoDBRoles, r.agentDebug, r.agentDebugImage, r.mongodbProxyImage, r.imagePullPolicy, r.defaultArchitecture, r.defaultImageType, sc, r.memberClustersMap, r.omConnectionFactory, log, true, r.backupEnableDelay, r.certManagerReadiness)
	if err != nil {
		return err
	}
	return reconcilerHelper.OnDelete(ctx, sc, log)
}

func (r *ShardedClusterReconcileHelper) Reconcile(ctx context.Context, log *zap.SugaredLogger) (res reconcile.Result, e error) {
	sc := r.sc
	if err := sc.ProcessValidationsOnReconcile(nil); err != nil {
		return r.commonController.updateStatus(ctx, sc, workflow.Invalid("%s", err.Error()), log)
	}
	if err := architectures.ValidateDatabaseImageType(sc.GetAnnotations(), r.defaultArchitecture, r.defaultImageType); err != nil {
		return r.commonController.updateStatus(ctx, sc, workflow.Invalid("%s", err.Error()), log)
	}
	if warning := databaseContainerImageTypeAnnotationWarning(sc.GetAnnotations(), r.defaultArchitecture); warning != "" {
		log.Warn(warning)
		sc.AddWarningIfNotExists(mdbstatus.Warning(warning))
	}

	log.Info("-> ShardedCluster.Reconcile")
	log.Infow("ShardedCluster.Spec", "spec", sc.Spec)
	log.Infow("ShardedCluster.Status", "status", r.deploymentState.Status)
	log.Infow("ShardedCluster.deploymentState", "sizeStatus", r.deploymentState.Status.MongodbShardedClusterSizeConfig, "sizeStatusInClusters", r.deploymentState.Status.SizeStatusInClusters)

	r.logAllScalers(log)

	// Apply search parameters for shards if a MongoDBSearch resource is configured
	// This implements the sharded internal + unmanaged L7 LB (BYO per-shard LB)
	if err := r.applySearchParametersForShards(ctx, log); err != nil {
		return r.updateStatus(ctx, sc, workflow.Failed(err), log)
	}

	// After processing normal validations, we check for conflicting scale-up and scale-down operations within the same
	// reconciliation cycle. If both scaling directions are detected, we block the reconciliation.
	// This is not currently possible to do it safely with the operator. We check direction of scaling to decide for
	// global operations like publishing AC first.
	// Therefore, we can obtain inconsistent behaviour in case scaling goes in both directions.
	if err := blockScalingBothWays(r.getAllScalers()); err != nil {
		return r.updateStatus(ctx, sc, workflow.Failed(err), log)
	}

	// We cannot allow removing cluster specification if the cluster is not scaled down to zero.
	// For example: we have 3 members in a cluster, and we try to remove the entire cluster spec. The operator is scaling members down one by one.
	// We could remove one member successfully, but recreate other members with default configuration, rather the one that was used before.
	// Removing cluster spec would remove all non-default cluster configuration i.e. priority, persistence, etc. and that can lead to unexpected issues.
	if err := r.blockNonEmptyClusterSpecItemRemoval(); err != nil {
		return r.updateStatus(ctx, sc, workflow.Failed(err), log)
	}

	projectConfig, credsConfig, err := project.ReadConfigAndCredentials(ctx, r.commonController.client, r.commonController.SecretClient, sc, log)
	if err != nil {
		return r.updateStatus(ctx, sc, workflow.Failed(err), log)
	}
	if err := r.commonController.ensureFinalizer(ctx, sc, util.MongoDBFinalizer, log); err != nil {
		return r.updateStatus(ctx, sc, workflow.Failed(err), log)
	}

	conn, agentAPIKey, err := connection.PrepareOpsManagerConnection(ctx, r.commonController.SecretClient, projectConfig, credsConfig, r.omConnectionFactory, sc.Namespace, true, log)
	if err != nil {
		return r.updateStatus(ctx, sc, workflow.Failed(err), log)
	}

	if !architectures.IsRunningStaticArchitecture(sc.Annotations, r.defaultArchitecture) {
		agents.UpgradeIfNeeded(ctx, sc, conn)
	}

	if err := r.replicateAgentKeySecret(ctx, conn, agentAPIKey, log); err != nil {
		return r.updateStatus(ctx, sc, workflow.Failed(err), log)
	}
	if err := r.reconcileHostnameOverrideConfigMap(ctx, log); err != nil {
		return r.updateStatus(ctx, sc, workflow.Failed(err), log)
	}
	if err := r.replicateSSLMMSCAConfigMap(ctx, projectConfig, log); err != nil {
		return r.updateStatus(ctx, sc, workflow.Failed(err), log)
	}

	var automationAgentVersion string
	if architectures.IsRunningStaticArchitecture(sc.Annotations, r.defaultArchitecture) {
		// In case the Agent *is* overridden, its version will be merged into the StatefulSet. The merging process
		// happens after creating the StatefulSet definition.
		if !sc.IsAgentImageOverridden() {
			automationAgentVersion, err = r.commonController.getAgentVersion(ctx, conn, conn.OpsManagerVersion().VersionString, false, log)
			if err != nil {
				log.Errorf("Impossible to get agent version, please override the agent image by providing a pod template")
				return r.updateStatus(ctx, sc, workflow.Failed(xerrors.Errorf("Failed to get agent version: %w", err)), log)
			}
		}
	}

	r.automationAgentVersion = automationAgentVersion

	// Connectivity dry-run: handle before any reconciliation that modifies state.
	if sc.IsMigrationDryRun() {
		if result := controlledfeature.ClearFeatureControls(ctx, conn, conn.OpsManagerVersion(), log); !result.IsOK() {
			result.Log(log)
			log.Warnf("Failed to clear feature control from group: %s", conn.GroupID())
		}
		operatorImage, imgStatus := opMigration.ResolveOperatorImage(r.imageUrls)
		if !imgStatus.IsOK() {
			return r.updateStatus(ctx, sc, imgStatus, log)
		}
		currentAgentAuthMode, err := conn.GetAgentAuthMode(ctx)
		if err != nil {
			return r.updateStatus(ctx, sc, workflow.Failed(err), log)
		}
		var databaseSecretPath string
		if r.commonController.VaultClient != nil {
			databaseSecretPath = r.commonController.VaultClient.DatabaseSecretPath()
		}
		agentCertSecretName := sc.GetSecurity().AgentClientCertificateSecretName(sc.Name)
		agentCertHash, defaultAgentCertPath := r.commonController.agentCertHashAndPath(ctx, log, sc.Namespace, agentCertSecretName, databaseSecretPath)
		agentCertPath := EffectiveAgentCertPEMPath(defaultAgentCertPath, sc.Spec.GetSecurity())
		opts := deploymentOptions{
			podEnvVars:           newPodVars(conn, projectConfig, sc.Spec.LogLevel),
			currentAgentAuthMode: currentAgentAuthMode,
			caFilePath:           util.CAFilePathInContainer,
			agentCertPath:        agentCertPath,
			agentCertHash:        agentCertHash,
		}
		return r.updateStatus(ctx, sc, r.runConnectivityValidationDryRun(ctx, sc, opts, operatorImage, log), log)
	}

	if err := connection.EnsureTargetAutomationConfigSeeded(ctx, conn, sc.Status.ProjectId, projectConfig, credsConfig, r.omConnectionFactory, log); err != nil {
		return r.updateStatus(ctx, sc, workflow.Failed(err), log)
	}
	r.commonController.EnsureOtelExporterForDeployment(conn, agentAPIKey, sc.Status.Link, sc, log)

	workflowStatus := r.doShardedClusterProcessing(ctx, sc, conn, projectConfig, log)
	if !workflowStatus.IsOK() || workflowStatus.Phase() == mdbstatus.PhaseUnsupported || workflowStatus.Phase() == mdbstatus.PhaseConnectivityValidation {
		return r.updateStatus(ctx, sc, workflowStatus, log)
	}

	// note: we don't calculate shardCount in calculateSizeStatus
	// shardCount is only updated at the last updateStatus in the reconcile
	sizeStatusInClusters, sizeStatus := r.calculateSizeStatus(r.sc)

	// We will continue scaling here if any of the components (i.e. statefulsets in any cluster of any component - mongos, cs, shards)
	// are not yet on the target (defined in the spec) levels.
	// It's important to understand the flow here:
	//  - we reach to this point only if we have all the statefulsets reporting ready state (statefulsets ready and agents are in goal state)
	//  - reaching here means, the all the statefulsets must be on the sizes reported by ReplicasThisReconciliation
	//  - ReplicasThisReconciliation is always taking into account what's written into the sizes in the deployment state and returns +1 if not at the target level
	//  - so reaching here means, we're done scaling by the increment (+1 for existing RS, or to the final size if this is a new replicaset scaled from zero)
	// Returning true, means we've done the scaling, "one by one" step and it's time to save the current (incremented) size to the deployment state.
	// Saving the inremented sizes into the deployment state and requeuing will make ReplicasThisReconciliation to report again +1 and will perform another scaling one by one.
	// Returning false here means, we've finished scaling. In this case the sizes will be updated as the last step of the reconcile when reporting Running state.
	if r.shouldContinueScalingOneByOne() {
		return r.updateStatus(ctx, sc, workflow.Pending("Continuing scaling operation for ShardedCluster %s mongodsPerShardCount ... %+v, mongosCount %+v, configServerCount %+v",
			sc.ObjectKey(),
			sizeStatus.MongodsPerShardCount,
			sizeStatus.MongosCount,
			sizeStatus.ConfigServerCount,
		), log, mdbstatus.ShardedClusterSizeConfigOption{SizeConfig: sizeStatus}, mdbstatus.ShardedClusterSizeStatusInClustersOption{SizeConfigInClusters: sizeStatusInClusters})
	}

	// Only remove any stateful sets if we are scaling down.
	// This is executed only after the replicaset which are going to be removed are properly drained and
	// all the processes in the cluster reports ready state. At this point the statefulsets are
	// no longer part of the replicaset and are safe to remove - all the data from them is migrated (drained) to other shards.
	if sc.Spec.ShardCount < r.deploymentState.Status.ShardCount {
		r.removeUnusedStatefulsets(ctx, sc, log)
	}

	annotationsToAdd, err := getAnnotationsForResource(sc)
	if err != nil {
		return r.updateStatus(ctx, sc, workflow.Failed(err), log)
	}

	if vault.IsVaultSecretBackend() {
		secrets := sc.GetSecretsMountedIntoDBPod(conn.GroupID())
		vaultMap := make(map[string]string)
		for _, s := range secrets {
			path := fmt.Sprintf("%s/%s/%s", r.commonController.VaultClient.DatabaseSecretMetadataPath(), sc.Namespace, s)
			vaultMap = merge.StringToStringMap(vaultMap, r.commonController.VaultClient.GetSecretAnnotation(path))
		}
		path := fmt.Sprintf("%s/%s/%s", r.commonController.VaultClient.OperatorScretMetadataPath(), sc.Namespace, sc.Spec.Credentials)
		vaultMap = merge.StringToStringMap(vaultMap, r.commonController.VaultClient.GetSecretAnnotation(path))
		maps.Copy(annotationsToAdd, vaultMap)
	}

	// Set annotation and state for previously configured roles
	_, roleStrings, err := r.commonController.getRoleAnnotation(ctx, r.sc.Spec.DbCommonSpec, r.enableClusterMongoDBRoles, kube.ObjectKeyFromApiObject(r.sc))
	if err != nil {
		return r.updateStatus(ctx, sc, workflow.Failed(err), log)
	}
	r.deploymentState.LastConfiguredRoles = roleStrings

	// Set annotations that should be saved at the end of the reconciliation, e.g lastAchievedSpec
	if err := annotations.SetAnnotations(ctx, sc, annotationsToAdd, r.commonController.client); err != nil {
		return r.updateStatus(ctx, sc, workflow.Failed(err), log)
	}

	// Deep copy: updateStatus refreshes sc from the API, so a concurrent spec patch would corrupt the pointer.
	specCopy := sc.Spec.DeepCopy()
	r.deploymentState.LastAchievedSpec = specCopy

	// Generate connection string secret
	connStringHostnames := r.GetAllMongosHostnamesAndPorts()
	extHostnames := sc.GetExternalMembersHostnames()
	connStringHostnames = append(connStringHostnames, extHostnames...)
	if err := connectionstringsecret.PublishForMongoDB(ctx, r.commonController.client, sc, connStringHostnames); err != nil {
		return r.updateStatus(ctx, sc, workflow.Failed(xerrors.Errorf("failed to publish connection string secret: %w", err)), log)
	}

	// The members are now running with the widened trust bundle (doShardedClusterProcessing
	// published it and waited for the agents), so a leaf can safely move to a rotated self-signed
	// CA. The gate covers OnDelete StatefulSets and every still-declared member cluster, including
	// one the operator cannot reach right now.
	if sc.GetSecurity().IsManagedCertificateEnabled() {
		managedCABundleRolled, err := r.managedCABundleRolloutComplete(ctx, sc, log)
		if err != nil {
			log.Warnf("Deferring the managed certificate re-issue: %s", err)
		}
		if err != nil || !managedCABundleRolled {
			return r.updateStatus(ctx, sc, workflow.Pending("Waiting for every declared member cluster to roll onto the managed CA bundle before re-issuing certificates"), log)
		}
		if err := certs.ReissueLeavesOnRotatedSelfSignedCA(ctx, r.commonController.client, sc, r.managedCertOptions(), log); err != nil {
			log.Warnf("Failed to re-issue certificates after a self-signed CA rotation: %s", err)
		}
	}

	log.Infof("Finished reconciliation for Sharded Cluster! %s", completionMessage(conn.BaseURL(), conn.GroupID()))
	// It's the second place in the reconcile logic we're updating sizes of all the components
	// We're also updating the shardCount here - it's the only place we're doing that.
	return r.updateStatus(ctx, sc, workflowStatus, log,
		mdbstatus.NewBaseUrlOption(deployment.Link(conn.BaseURL(), conn.GroupID())),
		mdbstatus.NewProjectIdOption(conn.GroupID()),
		mdbstatus.ShardedClusterSizeConfigOption{SizeConfig: sizeStatus},
		mdbstatus.ShardedClusterSizeStatusInClustersOption{SizeConfigInClusters: sizeStatusInClusters},
		mdbstatus.ShardedClusterMongodsPerShardCountOption{Members: r.sc.Spec.ShardCount},
		mdbstatus.NewPVCsStatusOptionEmptyStatus(),
	)
}

func (r *ShardedClusterReconcileHelper) logAllScalers(log *zap.SugaredLogger) {
	for _, s := range r.getAllScalers() {
		log.Debugf("%+v", s)
	}
}

// applySearchParametersForShards applies search parameters for each shard and mongos in the sharded cluster.
// This configures:
// 1. Per-shard mongod search parameters (when unmanaged or managed LB is configured)
// 2. Mongos search parameters (always, when a MongoDBSearch resource exists)
//
// For sharded clusters with unmanaged LB (spec.clusters[].loadBalancer.unmanaged):
//   - the unmanaged endpoint contains a template with {shardName} placeholder
//   - Each shard resolves its endpoint by substituting {shardName} with the actual shard name
//
// For sharded clusters with managed LB (spec.clusters[].loadBalancer.managed):
//   - Each shard's mongod points to the operator-managed envoy proxy service
//
// For mongos (always configured when MongoDBSearch exists):
// - mongotHost: host:port of the first shard's mongot server
// - searchIndexManagementHostAndPort: same as mongotHost
// - useGrpcForSearch: true (required for mongot)
// - searchTLSMode: TLS mode for mongot connections
func (r *ShardedClusterReconcileHelper) applySearchParametersForShards(ctx context.Context, log *zap.SugaredLogger) error {
	sc := r.sc

	search, err := r.lookupCorrespondingSearchResource(ctx)
	if err != nil {
		return err
	}

	if search == nil {
		log.Debugf("No MongoDBSearch resource found for sharded cluster, skipping search overrides")
		return nil
	}

	log.Infof("Applying search parameters from MongoDBSearch %s", search.NamespacedName())

	shardNames := sc.ShardNames()

	searchClusterIndex := searchcontroller.ResolveSingleClusterIndex(search)

	// The auth-mode check applies to every internal sharded routing mode; the endpoint
	// validation below stays unmanaged-LB-only.
	shardedSource := searchcontroller.NewShardedInternalSearchSource(sc, search)
	if err := searchcontroller.ValidateSearchSourceAuth(search, shardedSource); err != nil {
		log.Warnf("MongoDBSearch auth validation failed for sharded cluster %s/%s: %v", search.Namespace, search.Name, err)
		return nil
	}

	// Validate unmanaged LB endpoint configuration (only when unmanaged LB)
	if search.IsShardedUnmanagedLB() {
		if err := shardedSource.Validate(); err != nil {
			log.Warnf("MongoDBSearch validation failed for sharded cluster: %v", err)
			return nil
		}
	}

	// Apply search configuration to each shard (all modes: no-LB, unmanaged LB, managed LB)
	for shardIdx := 0; shardIdx < sc.Spec.ShardCount; shardIdx++ {
		shardName := shardNames[shardIdx]
		shardConfig := r.desiredShardsConfiguration[shardIdx]

		if shardConfig.AdditionalMongodConfig == nil {
			shardConfig.AdditionalMongodConfig = mdbv1.NewEmptyAdditionalMongodConfig()
		}

		searchMongodConfig := searchcontroller.GetMongodConfigParametersForShard(search, shardName, sc.Spec.GetClusterDomain(), searchClusterIndex)
		shardConfig.AdditionalMongodConfig.AddOption("setParameter", searchMongodConfig["setParameter"])

		log.Debugf("Applied search config for shard %s: mongotHost=%v", shardName, searchMongodConfig["setParameter"])
	}

	// Always apply search configuration to mongos when a MongoDBSearch resource exists
	// Mongos needs search parameters to route search queries to mongot
	if r.desiredMongosConfiguration.AdditionalMongodConfig == nil {
		r.desiredMongosConfiguration.AdditionalMongodConfig = mdbv1.NewEmptyAdditionalMongodConfig()
	}

	// clusterName="": operator-managed sharded source is single-cluster only at MVP.
	// Q1-MC sharded would need per-cluster mongos config (gated on ShardOverrides API redesign).
	searchMongosConfig := searchcontroller.GetMongosConfigParametersForSharded(search, searchClusterIndex, "", shardNames, sc.Spec.GetClusterDomain())
	r.desiredMongosConfiguration.AdditionalMongodConfig.AddOption("setParameter", searchMongosConfig["setParameter"])

	log.Infof("Applied search config for mongos: mongotHost=%v", searchMongosConfig["setParameter"])
	return nil
}

// lookupCorrespondingSearchResource finds the MongoDBSearch resource that references this sharded cluster.
func (r *ShardedClusterReconcileHelper) lookupCorrespondingSearchResource(ctx context.Context) (*searchv1.MongoDBSearch, error) {
	sc := r.sc

	searchList := &searchv1.MongoDBSearchList{}
	if err := r.commonController.client.List(ctx, searchList, &client.ListOptions{
		FieldSelector: fields.OneTermEqualSelector(searchv1.MongoDBSearchIndexFieldName, sc.GetNamespace()+"/"+sc.GetName()),
	}); err != nil {
		return nil, xerrors.Errorf("Failed to list MongoDBSearch resources: %v", err)
	}

	// this MDB resource is not referred in any of the search resoruces
	if len(searchList.Items) == 0 {
		return nil, nil
	}

	// Validate that there is exactly one MongoDBSearch pointing to this resource
	if len(searchList.Items) > 1 {
		return nil, xerrors.Errorf("Found multiple MongoDBSearch resources referred in sharded cluster %s/%s", sc.Namespace, sc.Name)
	}

	search := &searchList.Items[0]

	// Validate the search spec
	if err := search.ValidateSpec(); err != nil {
		zap.S().Warnf("MongoDBSearch %s validation failed: %v", search.NamespacedName(), err)
		return nil, nil
	}

	return search, nil
}

func (r *ShardedClusterReconcileHelper) doShardedClusterProcessing(ctx context.Context, obj any, conn om.Connection, projectConfig mdbv1.ProjectConfig, log *zap.SugaredLogger) workflow.Status {
	log.Info("ShardedCluster.doShardedClusterProcessing")
	sc := obj.(*mdbv1.MongoDB)

	var databaseSecretPath string
	if r.commonController.VaultClient != nil {
		databaseSecretPath = r.commonController.VaultClient.DatabaseSecretPath()
	}

	r.commonController.SetupCommonWatchers(sc, getTLSSecretNames(sc), getInternalAuthSecretNames(sc), sc.Name)
	r.commonController.resourceWatcher.AddWatchedResourceIfNotAdded(mdbv1.AgentAPIKeySecretName(conn.GroupID()), sc.Namespace, watch.Secret, sc.ObjectKey())
	r.commonController.watchUserClientCertificateSecrets(ctx, sc, log)

	reconcileResult := checkIfHasExcessProcessesWithShardsInRemoval(ctx, conn, sc.GetShardedClusterName(), sc.Spec.GetExternalMemberProcessNames(), r.deploymentState.ShardsInRemoval, log)
	if !reconcileResult.IsOK() {
		return reconcileResult
	}

	if status := checkExternalMembersDrift(ctx, conn, sc.Spec.GetExternalMembers()); !status.IsOK() {
		return status
	}

	if status := validateACForMigration(ctx, conn, sc); !status.IsOK() {
		return status
	}

	security := sc.Spec.Security
	if security.Authentication.IsX509Enabled() && !security.IsTLSEnabled() {
		return workflow.Invalid("cannot have a non-tls deployment when x509 authentication is enabled")
	}

	currentAgentAuthMode, err := conn.GetAgentAuthMode(ctx)
	if err != nil {
		return workflow.Failed(err)
	}

	podEnvVars := newPodVars(conn, projectConfig, sc.Spec.LogLevel)

	// When managedCertificate is enabled, issue and wait for the cert-manager Certificates for
	// every sharded component (mongos, config server, each shard). EnsureCertificatesAndCA loops
	// over all component Options and populates the single per-resource CA trust bundle.
	if sc.GetSecurity().IsManagedCertificateEnabled() {
		if !r.certManagerReadiness.Ready {
			return workflow.Failed(xerrors.New(r.certManagerReadiness.UnavailableMessage()))
		}
		// make sure the operator is configured to allow the issuers the resource points at.
		if err := r.certManagerReadiness.ValidateManagedCertificateIssuers(sc.GetSecurity(), ""); err != nil {
			return workflow.Failed(err)
		}

		status, certsCondition, pruneApplied := certs.EnsureCertificatesAndCA(ctx, r.commonController.client, sc, r.managedCertOptions(), log)
		sc.SetStatusCondition(certsCondition)
		if !status.IsOK() {
			return status
		}

		// The pods run in the member clusters, but the operator creates the CA bundles only in its own
		// cluster, so they have to be copied over for the pods to trust the deployment's CAs.
		if sc.Spec.IsMultiCluster() {
			replicateStatus := certs.ReplicateManagedCABundlesToMemberClusters(
				ctx, r.commonController.client, sc.Namespace, r.managedCABundleNames(), r.managedCABundleTargets(), certs.ManagedCertificateOwnerLabels(sc), log)
			if !replicateStatus.IsOK() {
				return replicateStatus
			}
		}

		if status := r.commonController.removeFulfilledPruneAnnotation(ctx, sc, pruneApplied); !status.IsOK() {
			return status
		}
	}

	workflowStatus := r.ensureSSLCertificates(ctx, sc, log)
	if !workflowStatus.IsOK() {
		return workflowStatus
	}

	prometheusCertHash, err := certs.EnsureTLSCertsForPrometheus(ctx, r.commonController.SecretClient, sc.GetNamespace(), sc.GetPrometheus(), certs.Database, log)
	if err != nil {
		return workflow.Failed(xerrors.Errorf("Could not generate certificates for Prometheus: %w", err))
	}

	opts := deploymentOptions{
		podEnvVars:           podEnvVars,
		currentAgentAuthMode: currentAgentAuthMode,
	}

	if workflowStatus := validateMongoDBResource(ctx, sc, conn); !workflowStatus.IsOK() {
		return workflowStatus
	}

	managedServerCABundleHash, managedClientCABundleHash, err := managedDatabaseCABundleHashes(ctx, r.commonController.client, sc.Spec.GetSecurity(), sc.Name, sc.Namespace)
	if err != nil {
		return workflow.Failed(err)
	}
	caFilePath, clusterCAFilePath := databaseCAPathsForHashes(sc.Spec.GetSecurity(), managedServerCABundleHash, managedClientCABundleHash)

	if workflowStatus := controlledfeature.EnsureFeatureControls(ctx, *sc, conn, conn.OpsManagerVersion(), log); !workflowStatus.IsOK() {
		return workflowStatus
	}

	for _, memberCluster := range getHealthyMemberClusters(r.allMemberClusters) {
		certConfigurator := r.prepareX509CertConfigurator(memberCluster)
		if workflowStatus := r.commonController.ensureX509SecretAndCheckTLSType(ctx, certConfigurator, currentAgentAuthMode, log); !workflowStatus.IsOK() {
			return workflowStatus
		}
	}

	if workflowStatus := r.commonController.ensureRoles(ctx, sc.Spec.DbCommonSpec, r.enableClusterMongoDBRoles, conn, kube.ObjectKeyFromApiObject(sc), r.deploymentState.LastConfiguredRoles, log); !workflowStatus.IsOK() {
		return workflowStatus
	}

	agentCertSecretName := sc.GetSecurity().AgentClientCertificateSecretName(sc.Name)
	agentCertHash, defaultAgentCertPath := r.commonController.agentCertHashAndPath(ctx, log, sc.Namespace, agentCertSecretName, databaseSecretPath)
	agentCertPath := EffectiveAgentCertPEMPath(defaultAgentCertPath, sc.Spec.GetSecurity())

	opts = deploymentOptions{
		podEnvVars:                podEnvVars,
		currentAgentAuthMode:      currentAgentAuthMode,
		caFilePath:                caFilePath,
		clusterCAFilePath:         clusterCAFilePath,
		agentCertPath:             agentCertPath,
		agentCertHash:             agentCertHash,
		prometheusCertHash:        prometheusCertHash,
		managedServerCABundleHash: managedServerCABundleHash,
		managedClientCABundleHash: managedClientCABundleHash,
	}
	allConfigs := r.getAllConfigs(ctx, *sc, opts, log)
	order, err := anyStatefulSetNeedsToPublishStateToOM(ctx, *sc, r.deploymentState.LastAchievedSpec, allConfigs, r.defaultArchitecture, log)
	if err != nil {
		return workflow.Failed(err)
	}
	rollingBackMigration, status := r.unfinishedMigrationRollback(ctx, sc, allConfigs, log)
	if !status.IsOK() {
		return status
	}

	// A removal waits for a static-ga rollout; recovery below would otherwise apply it too.
	if held, status := r.removalHeldForRollout(ctx, conn, log); held {
		return status
	}

	// Recovery prevents some deadlocks that can occur during reconciliation, e.g. the setting of an incorrect automation
	// configuration and a subsequent attempt to overwrite it later, the operator would be stuck in Pending phase.
	// See CLOUDP-189433 and CLOUDP-229222 for more details.
	if !isLegacyTLSAdoption(r.deploymentState.LastAchievedSpec, sc.GetSecurity()) && !order.managedCABundleChange && recovery.ShouldTriggerRecovery(r.deploymentState.Status.Phase != mdbstatus.PhaseRunning, r.deploymentState.Status.LastTransition) {
		log.Warnf("Triggering Automatic Recovery. The MongoDB resource %s/%s is in %s state since %s", sc.Namespace, sc.Name, r.deploymentState.Status.Phase, r.deploymentState.Status.LastTransition)
		automationConfigStatus := r.updateOmDeploymentShardedCluster(ctx, conn, sc, opts, true, true, log).OnErrorPrepend("Failed to create/update (Ops Manager reconciliation phase):")
		deploymentStatus := r.createKubernetesResources(ctx, sc, opts, nil, log)
		if !deploymentStatus.IsOK() {
			log.Errorf("Recovery failed because of deployment errors, %v", deploymentStatus)
		}
		if !automationConfigStatus.IsOK() {
			log.Errorf("Recovery failed because of Automation Config update errors, %v", automationConfigStatus)
		}
	}

	updateAutomationConfig := func(waitForReadyState bool) workflow.Status {
		// Going back from an unfinished migration, the first update doesn't fail when the agents don't reach
		// goal state: they may be stuck on the managed files, and only this update, which names the legacy
		// files again, gets them going. Like recovery, it waits the usual time and then writes anyway.
		updateOpts := opts
		updateOpts.skipAgentWaits = rollingBackMigration && !waitForReadyState
		return r.updateOmDeploymentShardedCluster(ctx, conn, sc, updateOpts, false, waitForReadyState, log).OnErrorPrepend("Failed to create/update (Ops Manager reconciliation phase):")
	}
	reconcileStatefulSets := func() workflow.Status {
		st := r.createKubernetesResources(ctx, sc, opts, conn, log).OnErrorPrepend("Failed to create/update (Kubernetes reconciliation phase):")
		if !st.IsOK() {
			r.commonController.logAgentErrors(ctx, sc, conn, log)
		}
		return st
	}

	// Going back from an unfinished migration takes the same steps as a managed CA change: update the
	// automation config without waiting, roll the pods, then update it again and wait.
	workflowStatus = reconcileDatabaseRollout(order.publishFirst, order.managedCABundleChange || rollingBackMigration, updateAutomationConfig, reconcileStatefulSets)

	if !workflowStatus.IsOK() {
		return workflowStatus
	}
	return reconcileResult
}

// prepareX509CertConfigurator returns x509 configurator for the specified memberCluster.
func (r *ShardedClusterReconcileHelper) prepareX509CertConfigurator(memberCluster multicluster.MemberCluster) certs.ShardedSetX509CertConfigurator {
	var opts []certs.Options

	// we don't have inverted mapping of memberCluster -> shard/configSrv/mongos configuration, so we need to find the specified member cluster first
	for shardIdx := range r.desiredShardsConfiguration {
		for _, shardMemberCluster := range r.shardsMemberClustersMap[shardIdx] {
			if shardMemberCluster.Name == memberCluster.Name {
				opts = append(opts, certs.ShardConfig(*r.sc, shardIdx, r.sc.Spec.EffectiveExternalDomain(r.sc.Spec.ShardSpec, mdbv1.TierShard, shardMemberCluster.Name), r.GetShardScaler(shardIdx, shardMemberCluster), r.desiredShardsConfiguration[shardIdx].GetAdditionalMongodConfig()))
			}
		}
	}

	for _, configSrvMemberCluster := range getHealthyMemberClusters(r.configSrvMemberClusters) {
		if memberCluster.Name == configSrvMemberCluster.Name {
			opts = append(opts, certs.ConfigSrvConfig(*r.sc, r.sc.Spec.EffectiveExternalDomain(r.sc.Spec.ConfigSrvSpec, mdbv1.TierConfigSrv, configSrvMemberCluster.Name), r.GetConfigSrvScaler(configSrvMemberCluster), r.desiredConfigServerConfiguration.GetAdditionalMongodConfig()))
		}
	}

	for _, mongosMemberCluster := range getHealthyMemberClusters(r.mongosMemberClusters) {
		if memberCluster.Name == mongosMemberCluster.Name {
			opts = append(opts, certs.MongosConfig(*r.sc, r.sc.Spec.EffectiveExternalDomain(r.sc.Spec.MongosSpec, mdbv1.TierMongos, mongosMemberCluster.Name), r.GetMongosScaler(mongosMemberCluster), r.desiredMongosConfiguration.GetAdditionalMongodConfig()))
		}
	}

	certConfigurator := certs.ShardedSetX509CertConfigurator{
		MongoDB:          r.sc,
		SecretReadClient: r.commonController.SecretClient,
		MemberCluster:    memberCluster,
		CertOptions:      opts,
	}

	return certConfigurator
}

func getTLSSecretNames(sc *mdbv1.MongoDB) func() []string {
	return func() []string {
		var secretNames []string
		secretNames = append(secretNames,
			sc.GetSecurity().MemberCertificateSecretName(sc.MongosRsName()),
			sc.GetSecurity().MemberCertificateSecretName(sc.ConfigRsName()),
		)
		for i := 0; i < sc.Spec.ShardCount; i++ {
			secretNames = append(secretNames, sc.GetSecurity().MemberCertificateSecretName(sc.ShardName(i)))
		}
		if sc.GetSecurity().ShouldUseX509("") {
			secretNames = append(secretNames, sc.GetSecurity().AgentClientCertificateSecretName(sc.Name))
		}
		return secretNames
	}
}

func getInternalAuthSecretNames(sc *mdbv1.MongoDB) func() []string {
	return func() []string {
		var secretNames []string
		secretNames = append(secretNames,
			sc.GetSecurity().InternalClusterAuthSecretName(sc.MongosRsName()),
			sc.GetSecurity().InternalClusterAuthSecretName(sc.ConfigRsName()),
		)
		for i := 0; i < sc.Spec.ShardCount; i++ {
			secretNames = append(secretNames, sc.GetSecurity().InternalClusterAuthSecretName(sc.ShardName(i)))
		}
		return secretNames
	}
}

// shardedStatefulSetConfig pairs the options for one component StatefulSet with the client of the
// member cluster it lives in. The trust bundle is shared by the whole resource, but each
// StatefulSet and its pods are in a member cluster, so ordering and rollout checks must read there.
type shardedStatefulSetConfig struct {
	client  kubernetesClient.Client
	options func(mdb mdbv1.MongoDB) construct.DatabaseStatefulSetOptions
}

type automationConfigOrder struct {
	publishFirst          bool
	managedCABundleChange bool
}

// anyStatefulSetNeedsToPublishStateToOM checks whether any StatefulSet of the sharded cluster needs
// the automation config published before Kubernetes resources are updated. It also reports whether
// that need comes from a managed CA bundle change, which requires a publish-without-waiting pass
// before the pods are replaced.
func anyStatefulSetNeedsToPublishStateToOM(ctx context.Context, sc mdbv1.MongoDB, lastSpec *mdbv1.MongoDbSpec, configs []shardedStatefulSetConfig, defaultArchitecture architectures.DefaultArchitecture, log *zap.SugaredLogger) (automationConfigOrder, error) {
	var order automationConfigOrder
	if isLegacyTLSAdoption(lastSpec, sc.GetSecurity()) {
		return order, nil
	}
	for _, cfg := range configs {
		opts := cfg.options(sc)
		changed, err := managedCABundleHashChangeRequiresAutomationConfigFirst(ctx, cfg.client, sc, opts)
		if err != nil {
			return order, err
		}
		if changed {
			return automationConfigOrder{publishFirst: true, managedCABundleChange: true}, nil
		}
		if !order.publishFirst && publishAutomationConfigFirst(ctx, cfg.client, sc, lastSpec, opts, defaultArchitecture, log) {
			order.publishFirst = true
		}
	}
	return order, nil
}

// managedCABundleRolloutComplete reports whether every pod of every component in every declared
// member cluster already carries the desired managed CA bundle hashes. It deliberately checks the
// components in clusters the operator cannot currently reach as well: their members are still part
// of the deployment, and a leaf must not move before they have rolled.
func (r *ShardedClusterReconcileHelper) managedCABundleRolloutComplete(ctx context.Context, sc *mdbv1.MongoDB, log *zap.SugaredLogger) (bool, error) {
	serverHash, clientHash, err := managedDatabaseCABundleHashes(ctx, r.commonController.client, sc.Spec.GetSecurity(), sc.Name, sc.Namespace)
	if err != nil {
		return false, err
	}
	if serverHash == "" && clientHash == "" {
		return true, nil
	}

	check := func(memberCluster multicluster.MemberCluster, stsName string) (bool, error) {
		if memberCluster.Replicas == 0 {
			return true, nil
		}
		if !memberCluster.Healthy || memberCluster.Client == nil {
			log.Debugf("Deferring certificate re-issue: no client for member cluster %s", memberCluster.Name)
			return false, nil
		}
		rolled, err := managedCABundlePodsRolled(ctx, memberCluster.Client, sc.Namespace, stsName, serverHash, clientHash)
		if err != nil {
			return false, xerrors.Errorf("member cluster %s: %w", memberCluster.Name, err)
		}
		if !rolled {
			log.Debugf("Deferring certificate re-issue: %s in member cluster %s has not rolled onto the managed CA bundle", stsName, memberCluster.Name)
		}
		return rolled, nil
	}

	for shardIdx := range r.desiredShardsConfiguration {
		for _, memberCluster := range r.shardsMemberClustersMap[shardIdx] {
			rolled, err := check(memberCluster, r.GetShardStsName(shardIdx, memberCluster))
			if err != nil || !rolled {
				return rolled, err
			}
		}
	}
	for _, memberCluster := range r.configSrvMemberClusters {
		rolled, err := check(memberCluster, r.GetConfigSrvStsName(memberCluster))
		if err != nil || !rolled {
			return rolled, err
		}
	}
	for _, memberCluster := range r.mongosMemberClusters {
		rolled, err := check(memberCluster, r.GetMongosStsName(memberCluster))
		if err != nil || !rolled {
			return rolled, err
		}
	}
	return true, nil
}

// getAllConfigs returns a list of all the configuration functions associated with the Sharded Cluster.
// This includes the Mongos, the Config Server and all Shards, paired with the member cluster client.
func (r *ShardedClusterReconcileHelper) getAllConfigs(ctx context.Context, sc mdbv1.MongoDB, opts deploymentOptions, log *zap.SugaredLogger) []shardedStatefulSetConfig {
	allConfigs := make([]shardedStatefulSetConfig, 0)
	for shardIdx := range r.desiredShardsConfiguration {
		for _, memberCluster := range getHealthyMemberClusters(r.shardsMemberClustersMap[shardIdx]) {
			allConfigs = append(allConfigs, shardedStatefulSetConfig{
				client:  memberCluster.Client,
				options: r.getShardOptions(ctx, sc, shardIdx, opts, log, memberCluster),
			})
		}
	}
	for _, memberCluster := range getHealthyMemberClusters(r.configSrvMemberClusters) {
		allConfigs = append(allConfigs, shardedStatefulSetConfig{
			client:  memberCluster.Client,
			options: r.getConfigServerOptions(ctx, sc, opts, log, memberCluster),
		})
	}
	for _, memberCluster := range getHealthyMemberClusters(r.mongosMemberClusters) {
		allConfigs = append(allConfigs, shardedStatefulSetConfig{
			client:  memberCluster.Client,
			options: r.getMongosOptions(ctx, sc, opts, log, memberCluster),
		})
	}
	return allConfigs
}

func getHealthyMemberClusters(memberClusters []multicluster.MemberCluster) []multicluster.MemberCluster {
	var result []multicluster.MemberCluster
	for i := range memberClusters {
		if memberClusters[i].Healthy {
			result = append(result, memberClusters[i])
		}
	}

	return result
}

func (r *ShardedClusterReconcileHelper) removeUnusedStatefulsets(ctx context.Context, sc *mdbv1.MongoDB, log *zap.SugaredLogger) {
	statefulsetsToRemove := r.deploymentState.Status.ShardCount - sc.Spec.ShardCount
	shardsCount := r.deploymentState.Status.ShardCount

	// we iterate over last 'statefulsetsToRemove' shards if any
	for i := shardsCount - statefulsetsToRemove; i < shardsCount; i++ {
		for _, memberCluster := range r.shardsMemberClustersMap[i] {
			key := kube.ObjectKey(sc.Namespace, r.GetShardStsName(i, memberCluster))
			err := memberCluster.Client.DeleteStatefulSet(ctx, key)
			if err != nil {
				// Most of all the error won't be recoverable, also our sharded cluster is in good shape - we can just warn
				// the error and leave the cleanup work for the admins
				log.Warnf("Failed to delete the statefulset %s in cluster %s: %s", key, memberCluster.Name, err)
			}
			log.Infof("Removed statefulset %s in cluster %s as it's was removed from sharded cluster", key, memberCluster.Name)
		}
	}
}

// unfinishedMigrationRollback reports whether the customer removed managedCertificate before the
// migration from legacy TLS reached Running, which is the case when any component's StatefulSet still
// mounts operator-managed certificates. If so, it makes sure it is safe to go back in every component
// and member cluster.
func (r *ShardedClusterReconcileHelper) unfinishedMigrationRollback(ctx context.Context, sc *mdbv1.MongoDB, configs []shardedStatefulSetConfig, log *zap.SugaredLogger) (bool, workflow.Status) {
	lastSpec := r.deploymentState.LastAchievedSpec
	if lastSpec == nil {
		return false, workflow.OK()
	}
	rollingBack := false
	for _, cfg := range configs {
		sts, err := cfg.client.GetStatefulSet(ctx, kube.ObjectKey(sc.Namespace, cfg.options(*sc).GetStatefulSetName()))
		if errors.IsNotFound(err) {
			continue
		} else if err != nil {
			return false, workflow.Failed(err)
		}
		if isUnfinishedMigrationRollback(lastSpec.GetSecurity(), sc.GetSecurity(), sts) {
			rollingBack = true
			break
		}
	}
	if !rollingBack {
		return false, workflow.OK()
	}

	log.Info("managedCertificate was removed before the migration finished: going back to the legacy certificates, updating the automation config before the pods")
	verify := func(memberClusters []multicluster.MemberCluster, stsName string) error {
		for _, memberCluster := range getHealthyMemberClusters(memberClusters) {
			if err := certs.VerifyManagedPEMSecretsKeepLegacy(ctx, memberCluster.SecretClient, sc.Namespace, stsName, sc.Name, sc.GetSecurity()); err != nil {
				return xerrors.Errorf("member cluster %s: %w", memberCluster.Name, err)
			}
		}
		return nil
	}
	if err := verify(r.mongosMemberClusters, sc.MongosRsName()); err != nil {
		return true, workflow.Failed(err)
	}
	if err := verify(r.configSrvMemberClusters, sc.ConfigRsName()); err != nil {
		return true, workflow.Failed(err)
	}
	for i := 0; i < sc.Spec.ShardCount; i++ {
		if err := verify(r.shardsMemberClustersMap[i], sc.ShardName(i)); err != nil {
			return true, workflow.Failed(err)
		}
	}
	return true, workflow.OK()
}

// seedManagedPEMSecretsFromLegacy keeps the legacy certificate files of every component in its new
// -pem secrets, before they are created, so the restarted pods still have the files the automation
// config names until it is updated. It runs in every member cluster that holds the component, because
// that is where the -pem secrets are.
func (r *ShardedClusterReconcileHelper) seedManagedPEMSecretsFromLegacy(ctx context.Context, s *mdbv1.MongoDB, lastAchieved *mdbv1.Security, log *zap.SugaredLogger) error {
	seed := func(memberClusters []multicluster.MemberCluster, stsName string) error {
		for _, memberCluster := range getHealthyMemberClusters(memberClusters) {
			if err := certs.SeedManagedPEMSecretsFromLegacy(ctx, memberCluster.SecretClient, s.Namespace, stsName, s.Name, lastAchieved, s.GetSecurity(), log); err != nil {
				return err
			}
		}
		return nil
	}
	if err := seed(r.mongosMemberClusters, s.MongosRsName()); err != nil {
		return err
	}
	if err := seed(r.configSrvMemberClusters, s.ConfigRsName()); err != nil {
		return err
	}
	for i := 0; i < s.Spec.ShardCount; i++ {
		if err := seed(r.shardsMemberClustersMap[i], s.ShardName(i)); err != nil {
			return err
		}
	}
	return nil
}

func (r *ShardedClusterReconcileHelper) ensureSSLCertificates(ctx context.Context, s *mdbv1.MongoDB, log *zap.SugaredLogger) workflow.Status {
	tlsConfig := s.Spec.GetTLSConfig()

	if tlsConfig == nil || !s.Spec.GetSecurity().IsTLSEnabled() {
		return workflow.OK()
	}

	if err := r.replicateTLSCAConfigMap(ctx, log); err != nil {
		return workflow.Failed(err)
	}

	// When migrating to managed certificates from legacy TLS management, keep the legacy certificate files in the new -pem secrets,
	// so the restarted pods still have the files the automation config (old) names until it is updated.
	if lastSpec := r.deploymentState.LastAchievedSpec; lastSpec != nil && mdbv1.IsMigratingToManagedCertificate(lastSpec.GetSecurity(), s.GetSecurity()) {
		// Refuse a migration that would change the subjects MongoDB uses to identify the deployment. All
		// components carry the same membership subject, so checking one of them is enough.
		if status := certs.VerifyMigrationSubjects(ctx, r.commonController.client, s, lastSpec.GetSecurity(), s.ConfigRsName(), log); !status.IsOK() {
			return status
		}
		// Refuse a migration that would leave the CA the deployment trusts today out of the trust
		// bundle, which would make its members reject each other while they restart.
		// Each component has its own certificates, so all of them are checked.
		components := []string{s.MongosRsName(), s.ConfigRsName()}
		for i := 0; i < s.Spec.ShardCount; i++ {
			components = append(components, s.ShardName(i))
		}
		if status := certs.VerifyMigrationTrustsLegacyCA(ctx, r.commonController.client, s, lastSpec.GetSecurity(), components, log); !status.IsOK() {
			return status
		}
		if err := r.seedManagedPEMSecretsFromLegacy(ctx, s, lastSpec.GetSecurity(), log); err != nil {
			return workflow.Failed(err)
		}
	}

	var workflowStatus workflow.Status = workflow.OK()
	for _, memberCluster := range getHealthyMemberClusters(r.mongosMemberClusters) {
		mongosCert := certs.MongosConfig(*s, r.sc.Spec.EffectiveExternalDomain(r.sc.Spec.MongosSpec, mdbv1.TierMongos, memberCluster.Name), r.GetMongosScaler(memberCluster), r.desiredMongosConfiguration.GetAdditionalMongodConfig())
		tStatus := certs.EnsureSSLCertsForStatefulSet(ctx, r.commonController.SecretClient, memberCluster.SecretClient, *s.Spec.Security, mongosCert, log)
		workflowStatus = workflowStatus.Merge(tStatus)
	}

	for _, memberCluster := range getHealthyMemberClusters(r.configSrvMemberClusters) {
		configSrvCert := certs.ConfigSrvConfig(*s, r.sc.Spec.EffectiveExternalDomain(r.sc.Spec.ConfigSrvSpec, mdbv1.TierConfigSrv, memberCluster.Name), r.GetConfigSrvScaler(memberCluster), r.desiredConfigServerConfiguration.GetAdditionalMongodConfig())
		tStatus := certs.EnsureSSLCertsForStatefulSet(ctx, r.commonController.SecretClient, memberCluster.SecretClient, *s.Spec.Security, configSrvCert, log)
		workflowStatus = workflowStatus.Merge(tStatus)
	}

	for i := 0; i < s.Spec.ShardCount; i++ {
		for _, memberCluster := range getHealthyMemberClusters(r.shardsMemberClustersMap[i]) {
			shardCert := certs.ShardConfig(*s, i, r.sc.Spec.EffectiveExternalDomain(r.sc.Spec.ShardSpec, mdbv1.TierShard, memberCluster.Name), r.GetShardScaler(i, memberCluster), r.desiredShardsConfiguration[i].GetAdditionalMongodConfig())
			tStatus := certs.EnsureSSLCertsForStatefulSet(ctx, r.commonController.SecretClient, memberCluster.SecretClient, *s.Spec.Security, shardCert, log)
			workflowStatus = workflowStatus.Merge(tStatus)
		}
	}

	return workflowStatus
}

// createKubernetesResources creates all Kubernetes objects that are specified in 'state' parameter.
// This function returns errorStatus if any errors occurred or pendingStatus if the statefulsets are not
// ready yet
// Note, that it doesn't remove any existing shards - this will be done later
func (r *ShardedClusterReconcileHelper) createKubernetesResources(ctx context.Context, s *mdbv1.MongoDB, opts deploymentOptions, conn om.Connection, log *zap.SugaredLogger) workflow.Status {
	if r.sc.Spec.IsMultiCluster() {
		// Deliberate topology split: reconcileServices owns multi-cluster, where per-pod services must
		// exist before the StatefulSets so members can reach each other while the STS wait loop runs,
		// and where service names carry a cluster index (<sts>-<clusterIdx>-<pod>). Single-cluster
		// external services are created inside create.DatabaseInKubernetes instead, which keeps the
		// established <sts>-<pod>-svc-external names and avoids a meaningless cluster index. Both paths
		// resolve external access through MongoDbSpec.EffectiveExternalAccessConfiguration - the
		// multi-cluster one in reconcile{ConfigServer,Shard,Mongos}Services directly, the single-cluster
		// one via DatabaseStatefulSetOptions.ExternalAccessConfiguration - so the services that get
		// created always match the hostnames published to the automation config.
		if err := r.reconcileServices(ctx, log); err != nil {
			return workflow.Failed(xerrors.Errorf("Failed to create Config Server Stateful Set: %w", err))
		}
	}

	// A tier that is still rolling out holds the later tiers, which keep their current templates.
	for _, tier := range r.tierOrder(s) {
		var status workflow.Status
		switch tier {
		case tierConfigServers:
			status = r.createOrUpdateConfigServers(ctx, s, opts, conn, log)
		case tierShards:
			status = r.createOrUpdateShards(ctx, s, opts, conn, log)
		case tierMongos:
			status = r.createOrUpdateMongos(ctx, s, opts, conn, log)
		}
		if !status.IsOK() {
			return status
		}
	}

	return workflow.OK()
}

// shardedTier is one group of StatefulSets of a sharded cluster, rolled out as a unit.
type shardedTier int

const (
	tierConfigServers shardedTier = iota
	tierShards
	tierMongos
)

// tierOrder returns the order the tiers are rolled out in: config servers, shards, mongos. In static containers the
// order of a downgrade is reversed. See more here: https://www.mongodb.com/docs/manual/release-notes/6.0-downgrade-sharded-cluster/
func (r *ShardedClusterReconcileHelper) tierOrder(s *mdbv1.MongoDB) []shardedTier {
	tiers := []shardedTier{tierConfigServers, tierShards, tierMongos}
	lastSpec := r.deploymentState.LastAchievedSpec
	if lastSpec != nil && architectures.IsRunningStaticArchitecture(s.Annotations, r.defaultArchitecture) && versionutil.IsDowngrade(lastSpec.Version, s.Spec.Version) {
		slices.Reverse(tiers)
	}
	return tiers
}

// removalHeldForRollout holds a static-ga scale-down or shard removal while a pod of the sharded cluster is outdated or
// missing. The first tier with an outdated group keeps rolling out, and the removal waits until every pod is replaced.
func (r *ShardedClusterReconcileHelper) removalHeldForRollout(ctx context.Context, conn om.Connection, log *zap.SugaredLogger) (bool, workflow.Status) {
	if !construct.UsesInfraRevisionHandshake(r.sc, r.defaultArchitecture) {
		return false, workflow.OK()
	}
	shardRemoval := r.sc.Spec.ShardCount < r.deploymentState.Status.ShardCount
	scalingDown := slices.ContainsFunc(r.getAllScalers(), func(s interfaces.MultiClusterReplicaSetScaler) bool { return scale.IsScalingDown(s) })
	if !shardRemoval && !scalingDown {
		return false, workflow.OK()
	}

	for _, tier := range r.tierOrder(r.sc) {
		var outdated []tierGroup
		updated, expected := 0, 0
		for _, group := range r.tierStatefulSets(ctx, log, tier) {
			var groups []restartGroup
			for _, target := range group.targets {
				rg, err := readRestartGroup(ctx, target.client, target.key, nil)
				if err != nil {
					return true, workflow.Failed(err)
				}
				groups = append(groups, rg)
			}
			if !slices.ContainsFunc(groups, restartGroup.outdated) {
				continue
			}
			outdated = append(outdated, group)
			for _, rg := range groups {
				expected += int(rg.replicas)
				for _, pod := range rg.pods {
					if pod.Labels[controllerRevisionHashLabel] == rg.revision {
						updated++
					}
				}
			}
		}
		if len(outdated) == 0 {
			continue
		}

		for _, group := range outdated {
			// A StatefulSet not created yet (a member cluster added in this edit) must not hold the rollout: the hold returns
			// before it would be created.
			var targets []restartTarget
			for _, target := range group.targets {
				sts, err := target.client.GetStatefulSet(ctx, target.key)
				if errors.IsNotFound(err) {
					continue
				}
				if err != nil {
					return true, workflow.Failed(err)
				}
				target.expectedGeneration = sts.Generation
				targets = append(targets, target)
			}
			if status := r.coordinateGroupRestarts(ctx, conn, group.name, targets, group.desiredRevisions, log); status.Phase() == mdbstatus.PhaseFailed {
				return true, status
			}
		}

		change := "scale-down"
		if shardRemoval {
			change = "shard removal"
		}
		return true, workflow.Pending("Holding the %s of sharded cluster %s until every pod is replaced (%d/%d updated)", change, r.sc.Name, updated, expected).WithRetry(10)
	}
	return false, workflow.OK()
}

func (r *ShardedClusterReconcileHelper) createOrUpdateMongos(ctx context.Context, s *mdbv1.MongoDB, opts deploymentOptions, conn om.Connection, log *zap.SugaredLogger) workflow.Status {
	// it doesn't matter for which cluster we get scaler here as we need it only
	// for ScalingFirstTime, which is iterating over all member clusters internally anyway
	mongosScalingFirstTime := r.GetMongosScaler(r.mongosMemberClusters[0]).ScalingFirstTime()

	var workflowStatus workflow.Status = workflow.OK()
	var restartTargets []restartTarget
	for _, memberCluster := range getHealthyMemberClusters(r.mongosMemberClusters) {
		secretClient := memberCluster.SecretClient.WithVaultClient(r.commonController.VaultClient)
		credentialHash, err := create.AgentCredentialHash(ctx, secretClient, s.Namespace, construct.ShardedAgentSettingsSource(r.desiredMongosConfiguration, memberCluster.Name), opts.podEnvVars.BaseURL, opts.podEnvVars.ProjectID)
		if err != nil {
			return create.AgentCredentialStatus(err, "Failed to prepare Mongos Stateful Set")
		}
		opts.agentCredentialHash = credentialHash
		mongosOpts := r.getMongosOptions(ctx, *s, opts, log, memberCluster)(*s)
		mongosSts := construct.DatabaseStatefulSetFromOptions(*s, mongosOpts, log)
		if construct.UsesInfraRevisionHandshake(s, r.defaultArchitecture) {
			if err := validateStaticGAStatefulSet(mongosSts); err != nil {
				return workflow.Failed(err)
			}
		}

		mutatedSts, err := create.DatabaseInKubernetes(ctx, memberCluster.Client, secretClient, *s, mongosSts, mongosOpts, log)
		if err != nil {
			return workflow.Failed(xerrors.Errorf("Failed to create Mongos Stateful Set: %w", err))
		}

		expectedGeneration := mutatedSts.GetGeneration()
		restartTargets = append(restartTargets, restartTarget{client: memberCluster.Client, key: kube.ObjectKey(s.Namespace, mongosSts.Name), expectedGeneration: expectedGeneration})
		statefulSetStatus := statefulset.GetStatefulSetStatus(ctx, s.Namespace, mongosSts.Name, expectedGeneration, memberCluster.Client)

		if !mongosScalingFirstTime {
			log.Debugw("Mongos StatefulSet status", "stsName", mongosSts.Name, "statusOk", statefulSetStatus.IsOK())
			if !statefulSetStatus.IsOK() {
				return statefulSetStatus
			}
		}

		workflowStatus = workflowStatus.Merge(statefulSetStatus)
	}

	// wait for all statefulsets to become ready
	if !workflowStatus.IsOK() {
		return workflowStatus
	}

	// A first deployment creates the StatefulSets before the automation config is published, so pods are not ready yet.
	if !mongosScalingFirstTime {
		desiredRevisions := func(d om.Deployment) map[string]string { return r.mongosDesiredInfraRevisions(ctx, d, log) }
		if status := r.coordinateGroupRestarts(ctx, conn, s.MongosRsName(), restartTargets, desiredRevisions, log); !status.IsOK() {
			return status
		}
	}

	log.Infow("Created/updated StatefulSet for mongos servers", "name", s.MongosRsName())
	return workflow.OK()
}

func (r *ShardedClusterReconcileHelper) createOrUpdateShards(ctx context.Context, s *mdbv1.MongoDB, opts deploymentOptions, conn om.Connection, log *zap.SugaredLogger) workflow.Status {
	shardsNames := make([]string, s.Spec.ShardCount)
	// Shards roll out in parallel: every shard is coordinated in this pass, then the rollouts that are still running are reported together.
	var rollout workflow.Status = workflow.OK()
	for shardIdx := 0; shardIdx < s.Spec.ShardCount; shardIdx++ {
		// it doesn't matter for which cluster we get scaler as we need it only for ScalingFirstTime which is iterating over all member clusters internally anyway
		scalingFirstTime := r.GetShardScaler(shardIdx, r.shardsMemberClustersMap[shardIdx][0]).ScalingFirstTime()

		var workflowStatus workflow.Status = workflow.OK()
		var restartTargets []restartTarget
		for _, memberCluster := range getHealthyMemberClusters(r.shardsMemberClustersMap[shardIdx]) {
			// shardsNames contains shard name, not statefulset name
			// in single cluster sts name == shard name
			// in multi cluster sts name contains cluster index, but shard name does not (it's a replicaset name)
			shardsNames[shardIdx] = s.ShardName(shardIdx)
			secretClient := memberCluster.SecretClient.WithVaultClient(r.commonController.VaultClient)
			credentialHash, err := create.AgentCredentialHash(ctx, secretClient, s.Namespace, construct.ShardedAgentSettingsSource(r.desiredShardsConfiguration[shardIdx], memberCluster.Name), opts.podEnvVars.BaseURL, opts.podEnvVars.ProjectID)
			if err != nil {
				return create.AgentCredentialStatus(err, fmt.Sprintf("Failed to prepare StatefulSet for shard %d", shardIdx))
			}
			opts.agentCredentialHash = credentialHash
			shardOpts := r.getShardOptions(ctx, *s, shardIdx, opts, log, memberCluster)(*s)
			shardSts := construct.DatabaseStatefulSetFromOptions(*s, shardOpts, log)
			if construct.UsesInfraRevisionHandshake(s, r.defaultArchitecture) {
				if err := validateStaticGAStatefulSet(shardSts); err != nil {
					return workflow.Failed(err)
				}
			}

			if pvcStatus := r.handlePVCResize(ctx, memberCluster, &shardSts, log); !pvcStatus.IsOK() {
				return pvcStatus
			}

			mutatedSts, err := create.DatabaseInKubernetes(ctx, memberCluster.Client, secretClient, *s, shardSts, shardOpts, log)
			if err != nil {
				return workflow.Failed(xerrors.Errorf("Failed to create StatefulSet for shard %s: %w", shardSts.Name, err))
			}

			expectedGeneration := mutatedSts.GetGeneration()
			restartTargets = append(restartTargets, restartTarget{client: memberCluster.Client, key: kube.ObjectKey(s.Namespace, shardSts.Name), expectedGeneration: expectedGeneration})
			statefulSetStatus := statefulset.GetStatefulSetStatus(ctx, s.Namespace, shardSts.Name, expectedGeneration, memberCluster.Client)

			// If we scale for the first time, we deploy all statefulsets across all clusters for the given shard.
			// We can do that because when doing the initial deployment there is no automation config, so we can deploy
			// everything in parallel and our pods will be spinning up agents only. After everything is ready
			// (we have the case in readiness for empty AC to return true) we then publish AC with fully constructed processes
			// and all agents are starting to wire things up and configure the replicaset.
			// If we don't scale for the first time we need to wait for each individual sts as we need to scale members of the whole replica set one at a time
			if !scalingFirstTime {
				log.Debugw("Shard StatefulSet status", "stsName", shardSts.Name, "statusOk", statefulSetStatus.IsOK())
				if !statefulSetStatus.IsOK() {
					return statefulSetStatus
				}
			}

			workflowStatus = workflowStatus.Merge(statefulSetStatus)
		}

		// wait for all statefulsets to become ready
		if !workflowStatus.IsOK() {
			return workflowStatus
		}

		if !scalingFirstTime {
			desiredRevisions := func(d om.Deployment) map[string]string { return r.shardDesiredInfraRevisions(ctx, shardIdx, d, log) }
			rollout = rollout.Merge(r.coordinateGroupRestarts(ctx, conn, s.ShardName(shardIdx), restartTargets, desiredRevisions, log))
		}
	}
	if !rollout.IsOK() {
		return rollout
	}

	log.Infow("Created/updated Stateful Sets for shards in Kubernetes", "shards", shardsNames)
	return workflow.OK()
}

func (r *ShardedClusterReconcileHelper) createOrUpdateConfigServers(ctx context.Context, s *mdbv1.MongoDB, opts deploymentOptions, conn om.Connection, log *zap.SugaredLogger) workflow.Status {
	// it doesn't matter for which cluster we get scaler here as we need it only
	// for ScalingFirstTime, which is iterating over all member clusters internally anyway
	configSrvScalingFirstTime := r.GetConfigSrvScaler(r.configSrvMemberClusters[0]).ScalingFirstTime()

	var workflowStatus workflow.Status = workflow.OK()
	var restartTargets []restartTarget
	for _, memberCluster := range getHealthyMemberClusters(r.configSrvMemberClusters) {
		secretClient := memberCluster.SecretClient.WithVaultClient(r.commonController.VaultClient)
		credentialHash, err := create.AgentCredentialHash(ctx, secretClient, s.Namespace, construct.ShardedAgentSettingsSource(r.desiredConfigServerConfiguration, memberCluster.Name), opts.podEnvVars.BaseURL, opts.podEnvVars.ProjectID)
		if err != nil {
			return create.AgentCredentialStatus(err, "Failed to prepare Config Server Stateful Set")
		}
		opts.agentCredentialHash = credentialHash
		configSrvOpts := r.getConfigServerOptions(ctx, *s, opts, log, memberCluster)(*s)
		configSrvSts := construct.DatabaseStatefulSetFromOptions(*s, configSrvOpts, log)
		if construct.UsesInfraRevisionHandshake(s, r.defaultArchitecture) {
			if err := validateStaticGAStatefulSet(configSrvSts); err != nil {
				return workflow.Failed(err)
			}
		}

		if pvcStatus := r.handlePVCResize(ctx, memberCluster, &configSrvSts, log); !pvcStatus.IsOK() {
			return pvcStatus
		}

		mutatedSts, err := create.DatabaseInKubernetes(ctx, memberCluster.Client, secretClient, *s, configSrvSts, configSrvOpts, log)
		if err != nil {
			return workflow.Failed(xerrors.Errorf("Failed to create Config Server Stateful Set: %w", err))
		}

		expectedGeneration := mutatedSts.GetGeneration()
		restartTargets = append(restartTargets, restartTarget{client: memberCluster.Client, key: kube.ObjectKey(s.Namespace, configSrvSts.Name), expectedGeneration: expectedGeneration})
		statefulsetStatus := statefulset.GetStatefulSetStatus(ctx, s.Namespace, configSrvSts.Name, expectedGeneration, memberCluster.Client)

		if !configSrvScalingFirstTime {
			log.Debugw("Config-srv StatefulSet status", "name", configSrvSts.Name, "statusOk", statefulsetStatus.IsOK())
			if !statefulsetStatus.IsOK() {
				return statefulsetStatus
			}
		}

		workflowStatus = workflowStatus.Merge(statefulsetStatus)
	}

	// wait for all statefulsets to become ready
	if !workflowStatus.IsOK() {
		return workflowStatus
	}

	if !configSrvScalingFirstTime {
		desiredRevisions := func(d om.Deployment) map[string]string { return r.configSrvDesiredInfraRevisions(ctx, d, log) }
		if status := r.coordinateGroupRestarts(ctx, conn, s.ConfigRsName(), restartTargets, desiredRevisions, log); !status.IsOK() {
			return status
		}
	}

	log.Infow("Created/updated StatefulSet for config servers", "name", s.ConfigRsName(), "servers count", 0)
	return workflow.OK()
}

// coordinateGroupRestarts writes the desired revisions of one StatefulSet group, then replaces its outdated pods. It
// returns the rollout that is still in progress, which holds the later tiers. Groups are coordinated independently.
func (r *ShardedClusterReconcileHelper) coordinateGroupRestarts(ctx context.Context, conn om.Connection, groupName string, targets []restartTarget, desiredRevisions func(d om.Deployment) map[string]string, log *zap.SugaredLogger) workflow.Status {
	if conn == nil || !construct.UsesInfraRevisionHandshake(r.sc, r.defaultArchitecture) {
		return workflow.OK()
	}
	// The agents of the group park on the new revision before its pods are replaced.
	if err := conn.ReadUpdateDeployment(ctx, func(d om.Deployment) error {
		d.SetDesiredInfraRevisions(desiredRevisions(d))
		return nil
	}, log); err != nil {
		return workflow.Failed(err)
	}
	rollout, status := coordinateRestarts(ctx, omRestartState(conn), groupName, targets, log)
	if !status.IsOK() {
		return status
	}
	if rollout != nil {
		return rollout
	}
	return workflow.OK()
}

func (r *ShardedClusterReconcileHelper) handlePVCResize(ctx context.Context, memberCluster multicluster.MemberCluster, sts *appsv1.StatefulSet, log *zap.SugaredLogger) workflow.Status {
	workflowStatus := create.HandlePVCResize(ctx, memberCluster.Client, sts, log)
	if !workflowStatus.IsOK() {
		return workflowStatus
	}

	if workflow.ContainsPVCOption(workflowStatus.StatusOptions()) {
		if _, err := r.updateStatus(ctx, r.sc, workflow.Pending(""), log, workflowStatus.StatusOptions()...); err != nil {
			return workflow.Failed(xerrors.Errorf("error updating status: %w", err))
		}
	}
	return workflow.OK()
}

func isShardOverridden(shardName string, shardOverrides []mdbv1.ShardOverride) bool {
	expandedOverrides := expandShardOverrides(shardOverrides)
	foundIdx := slices.IndexFunc(expandedOverrides, func(override mdbv1.ShardOverride) bool {
		return len(override.ShardNames) > 0 && override.ShardNames[0] == shardName
	})
	return foundIdx != -1
}

// calculateSizeStatus computes the current sizes of the sharded cluster deployment and return the structures that are going to be saved to the resource's status and the deployment state.
// It computes the sizes according to the deployment state (previous sizes), the desired state and the sizes returned by the scalers.
// What is important to note it the scalers used here and usage of scale.ReplicasThisReconciliation makes the sizes returned consistent throughout a single reconcile execution and
// with the guarantee that only one node can be added at a time to any replicaset.
// That means we use the scale.ReplicasThisReconciliation function with scalers in other parts of the reconciler logic (e.g. for creating sts and processes for AC, here for status).
func (r *ShardedClusterReconcileHelper) calculateSizeStatus(s *mdbv1.MongoDB) (*mdbstatus.MongodbShardedSizeStatusInClusters, *mdbstatus.MongodbShardedClusterSizeConfig) {
	sizeStatusInClusters := r.deploymentState.Status.SizeStatusInClusters.DeepCopy()
	sizeStatus := r.deploymentState.Status.MongodbShardedClusterSizeConfig.DeepCopy()

	// We calculate the current member counts for updating the status at the end of the function, after everything is ready according to the current reconcile loop's scalers
	// Before making the reconcile loop multi-cluster-first, the counts were saved only when workflow result was OK, so we're keeping the same logic here

	// We iterate over all clusters (not only healthy as it would remove the counts from those) and store counts to deployment state
	shardMongodsCountInClusters := map[string]int{}
	shardOverridesInClusters := map[string]map[string]int{}
	// In all shards, we iterate over all clusters (not only healthy as it would remove the counts from those) and store
	// counts to deployment state
	for shardIdx := 0; shardIdx < s.Spec.ShardCount; shardIdx++ {
		shardName := r.sc.ShardName(shardIdx)
		isOverridden := isShardOverridden(shardName, r.sc.Spec.ShardOverrides)

		// if all shards are overridden, we have nothing in shardMongodsCountInClusters, followup ticket: https://jira.mongodb.org/browse/CLOUDP-287426
		if isOverridden {
			// Initialize the map for this override if needed
			if shardOverridesInClusters[shardName] == nil {
				shardOverridesInClusters[shardName] = map[string]int{}
			}
			for _, memberCluster := range r.shardsMemberClustersMap[shardIdx] {
				currentReplicas := scale.ReplicasThisReconciliation(r.GetShardScaler(shardIdx, memberCluster))
				shardOverridesInClusters[shardName][memberCluster.Name] = currentReplicas
			}
		} else if len(shardMongodsCountInClusters) == 0 {
			// Without override, shardMongodsCountInClusters will be the same for any shard, we need to populate it
			// only once, if it's empty
			for _, memberCluster := range r.shardsMemberClustersMap[shardIdx] {
				currentReplicas := scale.ReplicasThisReconciliation(r.GetShardScaler(shardIdx, memberCluster))
				shardMongodsCountInClusters[memberCluster.Name] = currentReplicas
			}
		}
		// If shardMongodsCountInClusters is already populated, no action is needed for non-overridden shards
	}

	sizeStatusInClusters.ShardMongodsInClusters = shardMongodsCountInClusters // While we do not address the above to do, this field can be nil in the case where all shards are overridden
	sizeStatusInClusters.ShardOverridesInClusters = shardOverridesInClusters
	// TODO when we allow changes of the number of nodes in particular shards in shard overrides, then this field might become invalid or will become "MongodsPerShardCount" (for the most shards out there)
	sizeStatus.MongodsPerShardCount = sizeStatusInClusters.TotalShardMongodsInClusters()

	// We iterate over all clusters (not only healthy as it would remove the counts from those) and store counts to deployment state
	configSrvMongodsTotalCount := map[string]int{}
	for _, memberCluster := range r.configSrvMemberClusters {
		configSrvMongodsTotalCount[memberCluster.Name] = scale.ReplicasThisReconciliation(r.GetConfigSrvScaler(memberCluster))
		sizeStatusInClusters.ConfigServerMongodsInClusters[memberCluster.Name] = configSrvMongodsTotalCount[memberCluster.Name]
	}
	sizeStatus.ConfigServerCount = sizeStatusInClusters.TotalConfigServerMongodsInClusters()

	mongosCountInClusters := map[string]int{}
	for _, memberCluster := range r.mongosMemberClusters {
		mongosCountInClusters[memberCluster.Name] = scale.ReplicasThisReconciliation(r.GetMongosScaler(memberCluster))
		sizeStatusInClusters.MongosCountInClusters[memberCluster.Name] = mongosCountInClusters[memberCluster.Name]
	}

	sizeStatus.MongosCount = sizeStatusInClusters.TotalMongosCountInClusters()

	return sizeStatusInClusters, sizeStatus
}

func (r *ShardedClusterReconcileHelper) OnDelete(ctx context.Context, obj runtime.Object, log *zap.SugaredLogger) error {
	sc := obj.(*mdbv1.MongoDB)

	var errs error

	if err := r.cleanOpsManagerState(ctx, sc, log); err != nil {
		errs = stdErrors.Join(errs, err)
	}

	if err := r.commonController.deleteManagedCertificateObjects(ctx, sc, log); err != nil {
		errs = stdErrors.Join(errs, err)
	}

	// Delete resources explicitly only in multi-cluster mode where we can't set owner references cross cluster.
	// In single-cluster deployments, OwnerReferences handle cleanup automatically via Kubernetes garbage collection.
	if sc.Spec.IsMultiCluster() {
		for _, item := range getHealthyMemberClusters(r.allMemberClusters) {
			clusterClient := item.Client
			clusterName := item.Name
			if err := r.commonController.deleteClusterResources(ctx, clusterClient, clusterName, sc, log); err != nil {
				errs = stdErrors.Join(errs, xerrors.Errorf("failed deleting dependant resources in cluster %s: %w", clusterName, err))
			}
			// After the StatefulSets are gone, because it removes the secrets their pods mount: the -pem
			// secrets and the copies of the CA bundles, which carry no owner reference in a member cluster.
			if err := deleteManagedCertificateObjectsInCluster(ctx, clusterClient, clusterName, sc, log); err != nil {
				errs = stdErrors.Join(errs, err)
			}
		}
	}

	r.commonController.resourceWatcher.RemoveDependentWatchedResources(sc.ObjectKey())

	return errs
}

func (r *ShardedClusterReconcileHelper) cleanOpsManagerState(ctx context.Context, sc *mdbv1.MongoDB, log *zap.SugaredLogger) error {
	conn, err := connection.PrepareCleanupConnection(ctx, r.commonController.client, r.commonController.SecretClient, sc, r.omConnectionFactory, log)
	if err != nil {
		return err
	}
	if conn == nil {
		log.Debugf("Skipping Ops Manager cleanup for %s: no connection", sc.Name)
		return nil
	}

	// A resource that still declares externalMembers is mid-migration from VMs: the sharded cluster in
	// Ops Manager is partly made of processes the operator does not own. Removing it from the
	// automation config, or deregistering its hosts, would tear down the still-running VM deployment.
	// Deleting the CR is therefore a rollback of the migration: leave OM state alone and only clear
	// the project's feature controls, since the project is no longer operator-managed.
	if len(sc.Spec.GetExternalMembers()) > 0 {
		log.Infow("Resource has external members, skipping Ops Manager cleanup on deletion",
			"externalMembers", len(sc.Spec.GetExternalMembers()))
		log.Infow("Clear feature control for group", "groupID", conn.GroupID())
		if result := controlledfeature.ClearFeatureControls(ctx, conn, conn.OpsManagerVersion(), log); !result.IsOK() {
			result.Log(log)
			log.Warnf("Failed to clear feature control from group: %s", conn.GroupID())
		}
		return nil
	}

	keepBackup := sc.Spec.Backup != nil && !sc.Spec.Backup.AutoTerminateOnDeletion

	// Read before removing for legacy naming detection. Deletion is a single attempt with no retry,
	// so a failed read only skips the wait for ready state instead of aborting the cleanup.
	preCleanupDeployment, preCleanupReadErr := conn.ReadDeployment(ctx)

	processNames := make([]string, 0)
	err = conn.ReadUpdateDeployment(ctx,
		func(d om.Deployment) error {
			processNames = d.GetProcessNames(om.ShardedCluster{}, sc.GetShardedClusterName())
			if e := d.RemoveShardedClusterByName(sc.GetShardedClusterName(), log); e != nil {
				log.Warnf("Failed to remove sharded cluster from automation config: %s", e)
			}
			return nil
		},
		log)
	if err != nil {
		return err
	}

	// Collect errors during cleanup but continue with all cleanup steps.
	// This ensures we attempt all cleanup operations even if some fail.
	var errs error

	if preCleanupReadErr != nil {
		errs = stdErrors.Join(errs, xerrors.Errorf("failed to read deployment before cleanup. Skipping the wait for ready state and continuing with cleanup: %w", preCleanupReadErr))
	} else {
		healthyProcessNames := r.getHealthyProcessNamesToWaitForReadyState(ctx, preCleanupDeployment, conn, log)
		logDiffOfProcessNames(processNames, healthyProcessNames, log.With("ctx", "cleanOpsManagerState"))
		if err := om.WaitForReadyState(ctx, conn, healthyProcessNames, false, log); err != nil {
			errs = stdErrors.Join(errs, xerrors.Errorf("failed to wait for ready state. Continuing with cleanup: %w", err))
		}
	}

	if sc.Spec.Backup != nil && sc.Spec.Backup.AutoTerminateOnDeletion {
		if err := backup.StopBackupIfEnabled(ctx, conn, conn, sc.GetShardedClusterName(), backup.ShardedClusterType, log); err != nil {
			errs = stdErrors.Join(errs, xerrors.Errorf("failed to stop backup. Continuing with cleanup: %w", err))
		}
	}

	hostsToRemove := r.getAllHosts(false)
	log.Infow("Stop monitoring removed hosts in Ops Manager", "hostsToBeRemoved", hostsToRemove)

	maxRemainingHosts := 0
	if keepBackup {
		// Ops Manager keeps the last host of every replica set: the config
		// servers and every shard.
		maxRemainingHosts = 1 + r.maxShardCount()
	}
	if err := host.StopMonitoring(ctx, conn, hostsToRemove, maxRemainingHosts, log); err != nil {
		// StopMonitoring may fail with 401 if hosts are already removed or auth is misconfigured.
		errs = stdErrors.Join(errs, xerrors.Errorf("failed to stop monitoring for hosts %v. Continuing with cleanup: %w", hostsToRemove, err))
	}

	if err := r.commonController.clearProjectAuthenticationSettings(ctx, conn, sc, processNames, log); err != nil {
		errs = stdErrors.Join(errs, xerrors.Errorf("failed to clear project authentication settings. Continuing with cleanup: %w", err))
	}

	log.Infow("Clear feature control for group: %s", "groupID", conn.GroupID())
	if result := controlledfeature.ClearFeatureControls(ctx, conn, conn.OpsManagerVersion(), log); !result.IsOK() {
		result.Log(log)
		log.Warnf("Failed to clear feature control from group: %s", conn.GroupID())
	}

	if errs != nil {
		log.Warnf("Sharded cluster cleanup from Ops Manager completed with errors")
	} else {
		log.Infof("Removed deployment %s from Ops Manager at %s", sc.Name, conn.BaseURL())
	}
	return errs
}

func logDiffOfProcessNames(acProcesses []string, healthyProcesses []string, log *zap.SugaredLogger) {
	if len(acProcesses) != len(healthyProcesses) {
		log.Debugw("process count mismatch between AC and healthy processes", "acCount", len(acProcesses), "healthyCount", len(healthyProcesses))
	}
}

func AddShardedClusterController(
	ctx context.Context,
	mgr manager.Manager,
	imageUrls images.ImageUrls,
	initDatabaseNonStaticImageVersion,
	databaseNonStaticImageVersion string,
	forceEnterprise,
	enableClusterMongoDBRoles,
	agentDebug bool,
	agentDebugImage string,
	mongodbProxyImage string,
	imagePullPolicy corev1.PullPolicy,
	defaultArchitecture architectures.DefaultArchitecture,
	defaultImageType architectures.ImageType,
	memberClustersMap map[string]cluster.Cluster,
	backupEnableDelay time.Duration,
	omMetrics OMMetricsMultiplexer,
	allowedIssuers certs.AllowedIssuers,
) error {
	// Create a new controller
	// Make sure cert-manager is installed and the operator has the RBAC the managed-certificate
	// feature needs. It is checked once here, at startup, and the reconcile path fails with a clear
	// message when it is false.
	certManagerReadiness := certs.CertManagerReady(ctx, kubernetesClient.NewClient(mgr.GetClient()), mgr.GetRESTMapper(), GetWatchedNamespace(), allowedIssuers)
	reconciler := newShardedClusterReconciler(ctx, mgr.GetClient(), imageUrls, initDatabaseNonStaticImageVersion, databaseNonStaticImageVersion, forceEnterprise, enableClusterMongoDBRoles, agentDebug, agentDebugImage, mongodbProxyImage, imagePullPolicy, defaultArchitecture, defaultImageType, multicluster.ClustersMapToClientMap(memberClustersMap), om.NewOpsManagerConnection, backupEnableDelay, omMetrics, certManagerReadiness)
	options := controller.Options{Reconciler: reconciler, MaxConcurrentReconciles: env.ReadIntOrDefault(util.MaxConcurrentReconcilesEnv, 1)} // nolint:forbidigo
	c, err := controller.New(util.MongoDbShardedClusterController, mgr, options)
	if err != nil {
		return err
	}

	// watch for changes to sharded cluster MongoDB resources
	err = c.Watch(source.Kind[client.Object](mgr.GetCache(), &mdbv1.MongoDB{}, &handler.EnqueueRequestForObject{}, watch.PredicatesForMongoDB(mdbv1.ShardedCluster)))
	if err != nil {
		return err
	}

	err = c.Watch(source.Channel(OmUpdateChannel, &handler.EnqueueRequestForObject{}, source.WithPredicates[client.Object, reconcile.Request](watch.PredicatesForMongoDB(mdbv1.ShardedCluster))))
	if err != nil {
		return xerrors.Errorf("not able to setup OmUpdateChannel to listent to update events from OM: %s", err)
	}

	err = c.Watch(source.Kind[client.Object](mgr.GetCache(), &corev1.ConfigMap{},
		&watch.ResourcesHandler{ResourceType: watch.ConfigMap, ResourceWatcher: reconciler.resourceWatcher}))
	if err != nil {
		return err
	}

	err = c.Watch(source.Kind[client.Object](mgr.GetCache(), &corev1.Secret{},
		&watch.ResourcesHandler{ResourceType: watch.Secret, ResourceWatcher: reconciler.resourceWatcher}))
	if err != nil {
		return err
	}

	// Watch operator-owned cert-manager Certificates so a Ready-status transition of certificate resources re-triggers
	// reconcile of the owning MongoDB. This is mainly helpful when the renewal of the certificate fails becausae in that
	//  case only certificate's status is changed.
	if certManagerReadiness.Ready {
		if err := watch.MongoDBCertificates(mgr, c, mdbv1.ShardedCluster); err != nil {
			return err
		}
	}

	// if vault secret backend is enabled watch for Vault secret change and  reconcile
	if vault.IsVaultSecretBackend() {
		eventChannel := make(chan event.GenericEvent)
		go vaultwatcher.WatchSecretChangeForMDB(ctx, zap.S(), eventChannel, reconciler.client, reconciler.VaultClient, mdbv1.ShardedCluster)

		err = c.Watch(source.Channel[client.Object](eventChannel, &handler.EnqueueRequestForObject{}))
		if err != nil {
			zap.S().Errorf("Failed to watch for vault secret changes: %w", err)
		}
	}

	if enableClusterMongoDBRoles {
		err = c.Watch(source.Kind[client.Object](mgr.GetCache(), &rolev1.ClusterMongoDBRole{},
			&watch.ResourcesHandler{ResourceType: watch.ClusterMongoDBRole, ResourceWatcher: reconciler.resourceWatcher}))
		if err != nil {
			return err
		}
	}

	// Watch for MongoDBSearch resources that reference ShardedCluster MongoDB resources
	// Only enqueue reconciliation requests for ShardedCluster resources, not ReplicaSet or Standalone
	shardedKubeClient := mgr.GetClient()
	err = c.Watch(source.Kind(mgr.GetCache(), &searchv1.MongoDBSearch{},
		handler.TypedEnqueueRequestsFromMapFunc(func(ctx context.Context, search *searchv1.MongoDBSearch) []reconcile.Request {
			sourceRef := search.GetMongoDBResourceRef()
			if sourceRef == nil {
				return []reconcile.Request{}
			}
			// Fetch the MongoDB resource to check its ResourceType
			mdb := &mdbv1.MongoDB{}
			if err := shardedKubeClient.Get(ctx, types.NamespacedName{Namespace: sourceRef.Namespace, Name: sourceRef.Name}, mdb); err != nil {
				// If we can't fetch the resource, don't enqueue (it might not exist or be a different type)
				return []reconcile.Request{}
			}
			// Only enqueue if this is a ShardedCluster resource
			if mdb.Spec.ResourceType != mdbv1.ShardedCluster {
				return []reconcile.Request{}
			}
			return []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: sourceRef.Namespace, Name: sourceRef.Name}}}
		})))
	if err != nil {
		return err
	}

	for clusterName, memberCluster := range memberClustersMap {
		err = c.Watch(source.Kind[client.Object](memberCluster.GetCache(), &appsv1.StatefulSet{}, &khandler.EnqueueRequestForOwnerMultiCluster{}, watch.PredicatesForMultiStatefulSet()))
		if err != nil {
			return xerrors.Errorf("failed to set StatefulSet watch on member cluster %s: %w", clusterName, err)
		}
		err = c.Watch(source.Kind[client.Object](memberCluster.GetCache(), &corev1.Secret{}, &watch.ResourcesHandler{ResourceType: watch.Secret, ResourceWatcher: reconciler.resourceWatcher}))
		if err != nil {
			return xerrors.Errorf("failed to set Secret watch on member cluster %s: %w", clusterName, err)
		}
	}

	err = c.Watch(
		source.Kind[client.Object](mgr.GetCache(), &appsv1.StatefulSet{},
			handler.EnqueueRequestForOwner(mgr.GetScheme(), mgr.GetRESTMapper(), &mdbv1.MongoDB{}, handler.OnlyControllerOwner()),
			watch.PredicatesForShardedStatefulSet()))
	if err != nil {
		return err
	}

	zap.S().Infof("Registered controller %s", util.MongoDbShardedClusterController)

	return nil
}

// managedCertOptions returns the certificate Options for every sharded component: mongos, the
// config server, and each shard.
//
// In a single cluster sharded cluster every component lives in the one cluster, so each component
// gets its own Options. In a multi-cluster sharded cluster one component runs in several member
// clusters and all of them share that component's certificate, so the component gets a single
// Options carrying every member cluster it runs in. That makes the certificate's names the union
// across those clusters, instead of one cluster's certificate overwriting another's.
func (r *ShardedClusterReconcileHelper) managedCertOptions() []certs.Options {
	if !r.sc.Spec.IsMultiCluster() {
		// One member cluster, the operator's own. Each component gets its own certificate for it.
		var opts []certs.Options
		for _, memberCluster := range getHealthyMemberClusters(r.mongosMemberClusters) {
			opts = append(opts, certs.MongosConfig(*r.sc, r.sc.Spec.EffectiveExternalDomain(r.sc.Spec.MongosSpec, mdbv1.TierMongos, memberCluster.Name), r.GetMongosScaler(memberCluster), r.desiredMongosConfiguration.GetAdditionalMongodConfig()))
		}
		for _, memberCluster := range getHealthyMemberClusters(r.configSrvMemberClusters) {
			opts = append(opts, certs.ConfigSrvConfig(*r.sc, r.sc.Spec.EffectiveExternalDomain(r.sc.Spec.ConfigSrvSpec, mdbv1.TierConfigSrv, memberCluster.Name), r.GetConfigSrvScaler(memberCluster), r.desiredConfigServerConfiguration.GetAdditionalMongodConfig()))
		}
		for shardIdx := 0; shardIdx < r.sc.Spec.ShardCount; shardIdx++ {
			for _, memberCluster := range getHealthyMemberClusters(r.shardsMemberClustersMap[shardIdx]) {
				opts = append(opts, certs.ShardConfig(*r.sc, shardIdx, r.sc.Spec.EffectiveExternalDomain(r.sc.Spec.ShardSpec, mdbv1.TierShard, memberCluster.Name), r.GetShardScaler(shardIdx, memberCluster), r.desiredShardsConfiguration[shardIdx].GetAdditionalMongodConfig()))
			}
		}
		return opts
	}

	opts := []certs.Options{
		certs.MultiShardedComponentManagedCertConfig(
			*r.sc,
			r.sc.MongosRsName(),
			r.managedMemberClusters(r.sc.Spec.MongosSpec, mdbv1.TierMongos, r.mongosMemberClusters, r.GetMongosScaler),
			r.desiredMongosConfiguration.GetAdditionalMongodConfig(),
		),
		certs.MultiShardedComponentManagedCertConfig(
			*r.sc,
			r.sc.ConfigRsName(),
			r.managedMemberClusters(r.sc.Spec.ConfigSrvSpec, mdbv1.TierConfigSrv, r.configSrvMemberClusters, r.GetConfigSrvScaler),
			r.desiredConfigServerConfiguration.GetAdditionalMongodConfig(),
		),
	}
	for shardIdx := 0; shardIdx < r.sc.Spec.ShardCount; shardIdx++ {
		opts = append(opts, certs.MultiShardedComponentManagedCertConfig(
			*r.sc,
			r.sc.ShardName(shardIdx),
			r.managedMemberClusters(r.sc.Spec.ShardSpec, mdbv1.TierShard, r.shardsMemberClustersMap[shardIdx], func(memberCluster multicluster.MemberCluster) interfaces.MultiClusterReplicaSetScaler {
				return r.GetShardScaler(shardIdx, memberCluster)
			}),
			r.desiredShardsConfiguration[shardIdx].GetAdditionalMongodConfig()),
		)
	}
	return opts
}

// managedCABundleNames returns the CA bundle ConfigMaps the operator creates for a sharded cluster.
// The server bundle is always created, the client bundle only when the deployment uses x509 client
// certificates.
func (r *ShardedClusterReconcileHelper) managedCABundleNames() []string {
	names := []string{certs.ManagedServerCABundleConfigMapName(r.sc.Name)}
	if r.sc.Spec.GetSecurity().RequiresX509ClientCerts() {
		names = append(names, certs.ManagedClientCABundleConfigMapName(r.sc.Name))
	}
	return names
}

// managedCABundleTargets returns the member clusters the CA bundles are copied to, the clusters that
// are up, because a cluster the operator cannot reach cannot be written to.
func (r *ShardedClusterReconcileHelper) managedCABundleTargets() []certs.MemberClusterTarget {
	healthy := getHealthyMemberClusters(r.allMemberClusters)
	targets := make([]certs.MemberClusterTarget, 0, len(healthy))
	for _, memberCluster := range healthy {
		targets = append(targets, certs.MemberClusterTarget{Name: memberCluster.Name, Client: memberCluster.Client})
	}
	return targets
}

// managedMemberClusters turns the member clusters that run one component into the list the
// certificate builder needs.
//
// It uses every member cluster, not only the healthy ones. The certificate's never-shrink
// annotation only remembers the clusters that are in the list, so leaving an unreachable cluster
// out would drop its names from the certificate and issue it twice, once when the cluster goes away
// and once when it comes back.
//
// For each cluster it covers the larger of the members that are there now and the members the spec
// asks for, so a scale up covers the target in one go and the certificate is issued once rather
// than once per member.
func (r *ShardedClusterReconcileHelper) managedMemberClusters(
	component *mdbv1.ShardedClusterComponentSpec,
	tier mdbv1.ShardedClusterTier,
	memberClusters []multicluster.MemberCluster,
	scaler func(multicluster.MemberCluster) interfaces.MultiClusterReplicaSetScaler,
) []certs.MemberCluster {
	out := make([]certs.MemberCluster, 0, len(memberClusters))
	for _, memberCluster := range memberClusters {
		s := scaler(memberCluster)
		out = append(out, certs.MemberCluster{
			ClusterNum:     memberCluster.Index,
			ClusterName:    memberCluster.Name,
			Members:        max(s.CurrentReplicas(), s.TargetReplicas()),
			ExternalDomain: r.sc.Spec.EffectiveExternalDomain(component, tier, memberCluster.Name),
		})
	}
	return out
}

func (r *ShardedClusterReconcileHelper) getConfigSrvHostnames(memberCluster multicluster.MemberCluster, replicas int) ([]string, []string) {
	externalDomain := r.sc.Spec.EffectiveExternalDomain(r.sc.Spec.ConfigSrvSpec, mdbv1.TierConfigSrv, memberCluster.Name)
	if !memberCluster.Legacy {
		return dns.GetMultiClusterProcessHostnamesAndPodNames(r.sc.ConfigRsName(), r.sc.Namespace, memberCluster.Index, replicas, r.sc.Spec.GetClusterDomain(), externalDomain)
	} else {
		return dns.GetDNSNames(r.GetConfigSrvStsName(memberCluster), r.sc.ConfigSrvServiceName(), r.sc.Namespace, r.sc.Spec.GetClusterDomain(), replicas, externalDomain)
	}
}

// getShardHostnames uses r.sc.Spec.ShardSpec rather than a per-shard override, matching pre-existing
// behaviour: shardOverrides cannot carry external access, so all shards share one domain.
func (r *ShardedClusterReconcileHelper) getShardHostnames(shardIdx int, memberCluster multicluster.MemberCluster, replicas int) ([]string, []string) {
	externalDomain := r.sc.Spec.EffectiveExternalDomain(r.sc.Spec.ShardSpec, mdbv1.TierShard, memberCluster.Name)
	if !memberCluster.Legacy {
		return dns.GetMultiClusterProcessHostnamesAndPodNames(r.sc.ShardName(shardIdx), r.sc.Namespace, memberCluster.Index, replicas, r.sc.Spec.GetClusterDomain(), externalDomain)
	} else {
		return dns.GetDNSNames(r.GetShardStsName(shardIdx, memberCluster), r.sc.ShardServiceName(), r.sc.Namespace, r.sc.Spec.GetClusterDomain(), replicas, externalDomain)
	}
}

func (r *ShardedClusterReconcileHelper) getMongosHostnames(memberCluster multicluster.MemberCluster, replicas int) ([]string, []string) {
	// Resolution order is the per-cluster clusterSpecList entry, then spec.mongos.externalAccess,
	// then the top-level spec.externalAccess.
	externalDomain := r.sc.Spec.EffectiveExternalDomain(r.sc.Spec.MongosSpec, mdbv1.TierMongos, memberCluster.Name)
	if !memberCluster.Legacy {
		return dns.GetMultiClusterProcessHostnamesAndPodNames(r.sc.MongosRsName(), r.sc.Namespace, memberCluster.Index, replicas, r.sc.Spec.GetClusterDomain(), externalDomain)
	} else {
		return dns.GetDNSNames(r.GetMongosStsName(memberCluster), r.sc.ServiceName(), r.sc.Namespace, r.sc.Spec.GetClusterDomain(), replicas, externalDomain)
	}
}

// deploymentOptions contains fields required for creating the OM deployment for the Sharded Cluster.
type deploymentOptions struct {
	podEnvVars           *env.PodEnvVars
	currentAgentAuthMode string
	caFilePath           string
	clusterCAFilePath    string
	agentCertPath        string
	agentCertHash        string
	agentCredentialHash  string
	// managedServerCABundleHash and managedClientCABundleHash are the hashes of the managed CA
	// bundles the members mount, empty when managed certificates are off.
	managedServerCABundleHash string
	managedClientCABundleHash string

	finalizing         bool
	processNames       []string
	prometheusCertHash string
	// skipAgentWaits makes the authentication update go on when the agents don't reach goal state,
	// without ignoring errors the way isRecovering does. Only the first automation config update of a
	// rollback from an unfinished migration sets it.
	skipAgentWaits bool
	// externalAgentVersion is set from OM when spec.externalMembers is non-empty (see updateOmDeploymentShardedCluster).
	externalAgentVersion string
}

// updateOmDeploymentShardedCluster performs OM registration operation for the sharded cluster. So the changes will be finally propagated
// to automation agents in containers
// Note that the process may have two phases (if shards number is decreased):
// phase 1: "drain" the shards: remove them from sharded cluster, put replica set names to "draining" array, not remove
// replica sets and processes, wait for agents to reach the goal
// phase 2: remove the "junk" replica sets and their processes, wait for agents to reach the goal.
// The logic is designed to be idempotent: if the reconciliation is retried the controller will never skip the phase 1
// until the agents have performed draining
func (r *ShardedClusterReconcileHelper) updateOmDeploymentShardedCluster(ctx context.Context, conn om.Connection, sc *mdbv1.MongoDB, opts deploymentOptions, isRecovering bool, waitForReadyState bool, log *zap.SugaredLogger) workflow.Status {
	if waitForReadyState {
		if err := r.waitForAgentsToRegister(ctx, sc, conn, log); err != nil {
			if !isRecovering {
				return workflow.Failed(err)
			}
			logWarnIgnoredDueToRecovery(log, err)
		}
	}

	dep, err := conn.ReadDeployment(ctx)
	if err != nil {
		if !isRecovering {
			return workflow.Failed(err)
		}
		logWarnIgnoredDueToRecovery(log, err)
	} else if len(sc.Spec.GetExternalMembers()) > 0 {
		opts.externalAgentVersion, err = agentVersionManagement.GetAgentVersionFromOpsManager(ctx, conn)
		if err != nil {
			return workflow.Failed(xerrors.Errorf("Failed to retrieve agent version from Ops Manager: %w", err))
		}
	}

	opts.finalizing = false
	opts.processNames = dep.GetProcessNames(om.ShardedCluster{}, sc.GetShardedClusterName())

	processNames, shardsRemoving, workflowStatus := r.publishDeployment(ctx, conn, sc, opts, isRecovering, waitForReadyState, log)

	if !workflowStatus.IsOK() {
		if !isRecovering {
			return workflowStatus
		}
		logWarnIgnoredDueToRecovery(log, workflowStatus)
	}

	healthyProcessesToWaitForReadyState := r.getHealthyProcessNamesToWaitForReadyState(ctx, dep, conn, log)
	logDiffOfProcessNames(processNames, healthyProcessesToWaitForReadyState, log.With("ctx", "updateOmDeploymentShardedCluster"))
	if shardsRemoving {
		// Publishing was enough for the pre-rollout pass, but a shard removal must converge before
		// StatefulSets are touched, so keep the regular waiting/finalization path for this pass.
		waitForReadyState = true
	}
	if waitForReadyState {
		if err = om.WaitForReadyState(ctx, conn, healthyProcessesToWaitForReadyState, isRecovering, log); err != nil {
			if !isRecovering {
				if shardsRemoving {
					return workflow.Pending("automation agents haven't reached READY state: shards removal in progress: %v", err)
				}
				return workflow.Failed(err)
			}
			logWarnIgnoredDueToRecovery(log, err)
		}
	}

	if shardsRemoving {
		opts.finalizing = true

		log.Infof("Some shards were removed from the sharded cluster, we need to remove them from the deployment completely")
		processNames, _, workflowStatus := r.publishDeployment(ctx, conn, sc, opts, isRecovering, waitForReadyState, log)
		if !workflowStatus.IsOK() {
			if !isRecovering {
				return workflowStatus
			}
			logWarnIgnoredDueToRecovery(log, workflowStatus)
		}

		healthyProcessesToWaitForReadyState := r.getHealthyProcessNamesToWaitForReadyState(ctx, dep, conn, log)
		logDiffOfProcessNames(processNames, healthyProcessesToWaitForReadyState, log.With("ctx", "shardsRemoving"))
		if waitForReadyState {
			if err = om.WaitForReadyState(ctx, conn, healthyProcessesToWaitForReadyState, isRecovering, log); err != nil {
				if !isRecovering {
					return workflow.Failed(xerrors.Errorf("automation agents haven't reached READY state while cleaning replica set and processes: %w", err))
				}
				logWarnIgnoredDueToRecovery(log, err)
			}
		}
	}

	hostsBefore := r.getAllHosts(false)
	hostsAfter := r.getAllHosts(true)

	if err = host.CalculateDiffAndStopMonitoring(ctx, conn, hostsBefore, hostsAfter, log); err != nil {
		if !isRecovering {
			return workflow.Failed(err)
		}
		logWarnIgnoredDueToRecovery(log, err)
	}

	if workflowStatus := r.commonController.ensureBackupConfigurationAndUpdateStatus(ctx, conn, sc, r.commonController.SecretClient, log, r.backupEnableDelay); !workflowStatus.IsOK() {
		if !isRecovering {
			return workflowStatus
		}
		logWarnIgnoredDueToRecovery(log, err)
	}

	log.Info("Updated Ops Manager for sharded cluster")
	return workflow.OK()
}

func (r *ShardedClusterReconcileHelper) publishDeployment(ctx context.Context, conn om.Connection, sc *mdbv1.MongoDB, opts deploymentOptions, isRecovering bool, waitForReadyState bool, log *zap.SugaredLogger) ([]string, bool, workflow.Status) {
	// Mongos
	var mongosProcesses []om.Process
	// We take here the first cluster arbitrarily because the options are used for irrelevant stuff below, same for
	// config servers and shards below
	mongosMemberCluster := r.mongosMemberClusters[0]
	mongosOptionsFunc := r.getMongosOptions(ctx, *sc, opts, log, mongosMemberCluster)
	mongosOptions := mongosOptionsFunc(*r.sc)
	mongosInternalClusterPath := fmt.Sprintf("%s/%s", util.InternalClusterAuthMountPath, mongosOptions.InternalClusterHash)
	mongosMemberCertPath := fmt.Sprintf("%s/%s", util.TLSCertMountPath, mongosOptions.CertificateHash)
	if mongosOptions.CertificateHash == "" {
		mongosMemberCertPath = util.PEMKeyFilePathInContainer
	}

	// Config server
	configSrvMemberCluster := r.configSrvMemberClusters[0]
	configSrvOptionsFunc := r.getConfigServerOptions(ctx, *sc, opts, log, configSrvMemberCluster)
	configSrvOptions := configSrvOptionsFunc(*r.sc)

	configSrvInternalClusterPath := fmt.Sprintf("%s/%s", util.InternalClusterAuthMountPath, configSrvOptions.InternalClusterHash)
	configSrvMemberCertPath := fmt.Sprintf("%s/%s", util.TLSCertMountPath, configSrvOptions.CertificateHash)
	if configSrvOptions.CertificateHash == "" {
		configSrvMemberCertPath = util.PEMKeyFilePathInContainer
	}

	existingDeployment, err := conn.ReadDeployment(ctx)
	if err != nil {
		return nil, false, workflow.Failed(err)
	}

	mongosProcesses = append(mongosProcesses, r.createDesiredMongosProcesses(mongosMemberCertPath, existingDeployment)...)

	configSrvProcesses, configSrvMemberOptions := r.createDesiredConfigSrvProcessesAndMemberOptions(configSrvMemberCertPath, existingDeployment)
	configRs, _ := buildReplicaSetFromProcesses(sc.ConfigACRsName(), configSrvProcesses, sc, configSrvMemberOptions, existingDeployment)

	// Shards
	shards := make([]om.ReplicaSetWithProcesses, sc.Spec.ShardCount)
	var shardInternalClusterPaths []string
	for shardIdx := 0; shardIdx < r.sc.Spec.ShardCount; shardIdx++ {
		shardOptionsFunc := r.getShardOptions(ctx, *sc, shardIdx, opts, log, r.shardsMemberClustersMap[shardIdx][0])
		shardOptions := shardOptionsFunc(*r.sc)
		shardInternalClusterPaths = append(shardInternalClusterPaths, fmt.Sprintf("%s/%s", util.InternalClusterAuthMountPath, shardOptions.InternalClusterHash))
		shardMemberCertPath := fmt.Sprintf("%s/%s", util.TLSCertMountPath, shardOptions.CertificateHash)
		desiredShardProcesses, desiredShardMemberOptions := r.createDesiredShardProcessesAndMemberOptions(shardIdx, shardMemberCertPath, existingDeployment)
		shards[shardIdx], _ = buildReplicaSetFromProcesses(r.sc.ShardACRsName(shardIdx), desiredShardProcesses, sc, desiredShardMemberOptions, existingDeployment)
	}

	// updateOmAuthentication normally takes care of the certfile rotation code, but since sharded-cluster is special pertaining multiple clusterfiles, we code this part here for now.
	// We can look into unifying this into updateOmAuthentication at a later stage.
	if err := conn.ReadUpdateDeployment(ctx, func(d om.Deployment) error {
		setInternalAuthClusterFileIfItHasChanged(d, sc.GetSecurity().GetInternalClusterAuthenticationMode(), sc.GetShardedClusterName(), configSrvInternalClusterPath, mongosInternalClusterPath, sc.ShardACRsNames(), shardInternalClusterPaths, isRecovering)
		return nil
	}, log); err != nil {
		return nil, false, workflow.Failed(err)
	}

	var desiredInfraRevisions map[string]string
	if construct.UsesInfraRevisionHandshake(sc, r.defaultArchitecture) {
		desiredInfraRevisions = r.desiredInfraRevisions(ctx, existingDeployment, log)
	}

	healthyProcessesToWaitForReadyState := r.getHealthyProcessNamesToWaitForReadyState(ctx, existingDeployment, conn, log)

	logDiffOfProcessNames(opts.processNames, healthyProcessesToWaitForReadyState, log.With("ctx", "updateOmAuthentication"))

	workflowStatus, additionalReconciliationRequired := r.commonController.updateOmAuthentication(ctx, conn, healthyProcessesToWaitForReadyState, sc, opts.agentCertPath, opts.caFilePath, "", sc.Spec.GetDownloadBase(), isRecovering || opts.skipAgentWaits, log)
	if !workflowStatus.IsOK() {
		if !isRecovering {
			return nil, false, workflowStatus
		}
		logWarnIgnoredDueToRecovery(log, workflowStatus)
	}

	var finalProcesses []string
	var drainingShards []string
	shardsRemoving := false
	err = conn.ReadUpdateDeployment(ctx,
		func(d om.Deployment) error {
			allProcesses := getAllProcesses(shards, configRs, mongosProcesses)

			if sc.Spec.Security.GetInternalClusterAuthenticationMode() == "" && d.ExistingProcessesHaveInternalClusterAuthentication(allProcesses) {
				return xerrors.Errorf("cannot disable x509 internal cluster authentication")
			}
			numberOfOtherMembers := d.GetNumberOfExcessProcessesWithShardsInRemoval(sc.GetShardedClusterName(), sc.Spec.GetExternalMemberProcessNames(), r.deploymentState.ShardsInRemoval)
			if numberOfOtherMembers > 0 {
				return xerrors.Errorf("cannot have more than 1 MongoDB Cluster per project (see https://docs.mongodb.com/kubernetes-operator/stable/tutorial/migrate-to-single-resource/)")
			}

			lastConfigServerConf, err := mdbv1.GetLastAdditionalMongodConfigByType(r.deploymentState.LastAchievedSpec, mdbv1.ConfigServerConfig)
			if err != nil {
				return err
			}

			lastShardServerConf, err := mdbv1.GetLastAdditionalMongodConfigByType(r.deploymentState.LastAchievedSpec, mdbv1.ShardConfig)
			if err != nil {
				return err
			}

			lastMongosServerConf, err := mdbv1.GetLastAdditionalMongodConfigByType(r.deploymentState.LastAchievedSpec, mdbv1.MongosConfig)
			if err != nil {
				return err
			}

			mergeOpts := om.DeploymentShardedClusterMergeOptions{
				Name:                                 sc.GetShardedClusterName(),
				MongosProcesses:                      mongosProcesses,
				ConfigServerRs:                       configRs,
				Shards:                               shards,
				Finalizing:                           opts.finalizing,
				ConfigServerAdditionalOptionsPrev:    lastConfigServerConf.ToMap(),
				ConfigServerAdditionalOptionsDesired: sc.Spec.ConfigSrvSpec.AdditionalMongodConfig.ToMap(),
				ShardAdditionalOptionsPrev:           lastShardServerConf.ToMap(),
				ShardAdditionalOptionsDesired:        sc.Spec.ShardSpec.AdditionalMongodConfig.ToMap(),
				MongosAdditionalOptionsPrev:          lastMongosServerConf.ToMap(),
				MongosAdditionalOptionsDesired:       sc.Spec.MongosSpec.AdditionalMongodConfig.ToMap(),

				ExternalCluster: buildExternalShardedCluster(sc),
				ShardsInRemoval: r.deploymentState.ShardsInRemoval,
			}

			if shardsRemoving, err = d.MergeShardedCluster(mergeOpts); err != nil {
				return err
			}
			d.SetDesiredInfraRevisions(desiredInfraRevisions)

			d.ConfigureMonitoringAndBackup(log, sc.Spec.GetSecurity().IsTLSEnabled(), opts.caFilePath)
			d.ConfigureTLS(sc.Spec.GetSecurity(), opts.caFilePath, opts.clusterCAFilePath)

			d.SetDownloadBase(sc.Spec.GetDownloadBase())

			setupInternalClusterAuth(d, sc.GetShardedClusterName(), sc.GetSecurity().GetInternalClusterAuthenticationMode(),
				configSrvInternalClusterPath, mongosInternalClusterPath, sc.ShardACRsNames(), shardInternalClusterPaths)

			_ = UpdatePrometheus(ctx, &d, conn, sc.GetPrometheus(), r.commonController.SecretClient, sc.GetNamespace(), opts.prometheusCertHash, log)

			drainingShards = d.GetDrainingShards(sc.GetShardedClusterName())
			finalProcesses = d.GetProcessNames(om.ShardedCluster{}, sc.GetShardedClusterName())

			return nil
		},
		log)
	if err != nil {
		return nil, shardsRemoving, workflow.Failed(err)
	}

	if err := r.trackShardsInRemoval(ctx, opts.finalizing, drainingShards, log); err != nil {
		return nil, shardsRemoving, workflow.Failed(err)
	}

	// Here we only support sc.Spec.Agent on purpose because logRotation for the agents and all processes
	// are configured the same way, its unrelated what type of process it is.
	if reconcileResult, _ := ReconcileLogRotateSetting(ctx, conn, sc.Spec.Agent, log); !reconcileResult.IsOK() {
		return nil, shardsRemoving, reconcileResult
	}

	healthyProcessesToWaitForReadyState = r.getHealthyProcessNamesToWaitForReadyState(ctx, existingDeployment, conn, log)
	logDiffOfProcessNames(opts.processNames, healthyProcessesToWaitForReadyState, log.With("ctx", "publishDeployment"))
	if waitForReadyState {
		if err := om.WaitForReadyState(ctx, conn, healthyProcessesToWaitForReadyState, isRecovering, log); err != nil {
			return nil, shardsRemoving, workflow.Failed(err)
		}
	}

	if additionalReconciliationRequired {
		return nil, shardsRemoving, workflow.Pending("Performing multi stage reconciliation")
	}

	return finalProcesses, shardsRemoving, workflow.OK()
}

// trackShardsInRemoval persists the shards in removal until the finalizing pass deletes them.
func (r *ShardedClusterReconcileHelper) trackShardsInRemoval(ctx context.Context, finalizing bool, drainingShards []string, log *zap.SugaredLogger) error {
	var updated []string
	if !finalizing {
		updated = slices.Compact(slices.Sorted(slices.Values(append(slices.Clone(r.deploymentState.ShardsInRemoval), drainingShards...))))
	}
	if slices.Equal(updated, r.deploymentState.ShardsInRemoval) {
		return nil
	}
	r.deploymentState.ShardsInRemoval = updated
	if err := r.stateStore.WriteState(ctx, r.deploymentState, log); err != nil {
		return xerrors.Errorf("failed to write the removed shards to the deployment state: %w", err)
	}
	return nil
}

func logWarnIgnoredDueToRecovery(log *zap.SugaredLogger, err any) {
	log.Warnf("ignoring error due to automatic recovery process: %v", err)
}

// setInternalAuthClusterFileIfItHasChanged applies the per shard internal cluster cert paths.
// shardACRsNames is parallel to shardsInternalClusterPath. Shards are looked up by replica set name
// since the AC shards array is sorted by _id.
func setInternalAuthClusterFileIfItHasChanged(d om.Deployment, internalAuthMode string, name string, configInternalClusterPath string, mongosInternalClusterPath string, shardACRsNames []string, shardsInternalClusterPath []string, isRecovering bool) {
	d.SetInternalClusterFilePathOnlyIfItThePathHasChanged(d.GetShardedClusterConfigProcessNames(name), configInternalClusterPath, internalAuthMode, isRecovering)
	d.SetInternalClusterFilePathOnlyIfItThePathHasChanged(d.GetShardedClusterMongosProcessNames(name), mongosInternalClusterPath, internalAuthMode, isRecovering)
	for i, path := range shardsInternalClusterPath {
		d.SetInternalClusterFilePathOnlyIfItThePathHasChanged(d.GetShardedClusterShardProcessNamesByRs(name, shardACRsNames[i]), path, internalAuthMode, isRecovering)
	}
}

// setupInternalClusterAuth configures internal cluster authentication paths per component.
// shardACRsNames is parallel to shardsInternalClusterPath, see setInternalAuthClusterFileIfItHasChanged.
func setupInternalClusterAuth(d om.Deployment, name string, internalClusterAuthMode string, configInternalClusterPath string, mongosInternalClusterPath string, shardACRsNames []string, shardsInternalClusterPath []string) {
	d.ConfigureInternalClusterAuthentication(d.GetShardedClusterConfigProcessNames(name), internalClusterAuthMode, configInternalClusterPath)
	d.ConfigureInternalClusterAuthentication(d.GetShardedClusterMongosProcessNames(name), internalClusterAuthMode, mongosInternalClusterPath)

	for i, path := range shardsInternalClusterPath {
		d.ConfigureInternalClusterAuthentication(d.GetShardedClusterShardProcessNamesByRs(name, shardACRsNames[i]), internalClusterAuthMode, path)
	}
}

func getAllProcesses(shards []om.ReplicaSetWithProcesses, configRs om.ReplicaSetWithProcesses, mongosProcesses []om.Process) []om.Process {
	allProcesses := make([]om.Process, 0)
	for _, shard := range shards {
		allProcesses = append(allProcesses, shard.Processes...)
	}
	allProcesses = append(allProcesses, configRs.Processes...)
	allProcesses = append(allProcesses, mongosProcesses...)
	return allProcesses
}

func (r *ShardedClusterReconcileHelper) waitForAgentsToRegister(ctx context.Context, sc *mdbv1.MongoDB, conn om.Connection, log *zap.SugaredLogger) error {
	started := r.startedTiers(ctx, log)
	if slices.Contains(started, tierMongos) {
		var mongosHostnames []string
		for _, memberCluster := range getHealthyMemberClusters(r.mongosMemberClusters) {
			hostnames, _ := r.getMongosHostnames(memberCluster, scale.ReplicasThisReconciliation(r.GetMongosScaler(memberCluster)))
			mongosHostnames = append(mongosHostnames, hostnames...)
		}

		if err := agents.WaitForRsAgentsToRegisterSpecifiedHostnames(ctx, conn, mongosHostnames, log.With("hostnamesOf", "mongos")); err != nil {
			return xerrors.Errorf("Mongos agents didn't register with Ops Manager: %w", err)
		}
	}

	if slices.Contains(started, tierConfigServers) {
		var configSrvHostnames []string
		for _, memberCluster := range getHealthyMemberClusters(r.configSrvMemberClusters) {
			hostnames, _ := r.getConfigSrvHostnames(memberCluster, scale.ReplicasThisReconciliation(r.GetConfigSrvScaler(memberCluster)))
			configSrvHostnames = append(configSrvHostnames, hostnames...)
		}
		if err := agents.WaitForRsAgentsToRegisterSpecifiedHostnames(ctx, conn, configSrvHostnames, log.With("hostnamesOf", "configServer")); err != nil {
			return xerrors.Errorf("Config server agents didn't register with Ops Manager: %w", err)
		}
	}

	if slices.Contains(started, tierShards) {
		for shardIdx := 0; shardIdx < sc.Spec.ShardCount; shardIdx++ {
			var shardHostnames []string
			for _, memberCluster := range getHealthyMemberClusters(r.shardsMemberClustersMap[shardIdx]) {
				hostnames, _ := r.getShardHostnames(shardIdx, memberCluster, scale.ReplicasThisReconciliation(r.GetShardScaler(shardIdx, memberCluster)))
				shardHostnames = append(shardHostnames, hostnames...)
			}
			if err := agents.WaitForRsAgentsToRegisterSpecifiedHostnames(ctx, conn, shardHostnames, log.With("hostnamesOf", "shard", "shardIdx", shardIdx)); err != nil {
				return xerrors.Errorf("Shards agents didn't register with Ops Manager: %w", err)
			}
		}
	}

	return nil
}

func (r *ShardedClusterReconcileHelper) getAllHosts(desiredReplicas bool) []string {
	configSrvHostnames, _ := r.getAllConfigSrvHostnamesAndPodNames(desiredReplicas)
	mongosHostnames, _ := r.getAllMongosHostnamesAndPodNames(desiredReplicas)
	shardHostnames, _ := r.getShardsHostnamesAndPodNames(desiredReplicas)

	var hostnames []string
	hostnames = append(hostnames, configSrvHostnames...)
	hostnames = append(hostnames, mongosHostnames...)
	hostnames = append(hostnames, shardHostnames...)

	return hostnames
}

func (r *ShardedClusterReconcileHelper) getAllConfigSrvHostnamesAndPodNames(desiredReplicas bool) ([]string, []string) {
	var configSrvHostnames []string
	var configSrvPodNames []string
	for _, memberCluster := range r.configSrvMemberClusters {
		replicas := memberCluster.Replicas
		if desiredReplicas {
			replicas = scale.ReplicasThisReconciliation(r.GetConfigSrvScaler(memberCluster))
		}
		hostnames, podNames := r.getConfigSrvHostnames(memberCluster, replicas)
		configSrvHostnames = append(configSrvHostnames, hostnames...)
		configSrvPodNames = append(configSrvPodNames, podNames...)
	}
	return configSrvHostnames, configSrvPodNames
}

func (r *ShardedClusterReconcileHelper) getShardsHostnamesAndPodNames(desiredReplicas bool) ([]string, []string) {
	shardCount := r.sc.Spec.ShardCount
	if !desiredReplicas {
		shardCount = r.maxShardCount()
	}

	var shardHostnames []string
	var shardPodNames []string
	for shardIdx := range shardCount {
		for _, memberCluster := range r.shardsMemberClustersMap[shardIdx] {
			replicas := memberCluster.Replicas
			if desiredReplicas {
				replicas = scale.ReplicasThisReconciliation(r.GetShardScaler(shardIdx, memberCluster))
			}
			hostnames, podNames := r.getShardHostnames(shardIdx, memberCluster, replicas)
			shardHostnames = append(shardHostnames, hostnames...)
			shardPodNames = append(shardPodNames, podNames...)
		}
	}

	return shardHostnames, shardPodNames
}

func (r *ShardedClusterReconcileHelper) getAllMongosHostnamesAndPodNames(desiredReplicas bool) ([]string, []string) {
	var mongosHostnames []string
	var mongosPodNames []string
	for _, memberCluster := range r.mongosMemberClusters {
		replicas := memberCluster.Replicas
		if desiredReplicas {
			replicas = scale.ReplicasThisReconciliation(r.GetMongosScaler(memberCluster))
		}
		hostnames, podNames := r.getMongosHostnames(memberCluster, replicas)
		mongosHostnames = append(mongosHostnames, hostnames...)
		mongosPodNames = append(mongosPodNames, podNames...)
	}
	return mongosHostnames, mongosPodNames
}

func (r *ShardedClusterReconcileHelper) GetAllMongosHostnames() []string {
	hostnames, _ := r.getAllMongosHostnamesAndPodNames(true)

	return hostnames
}

func (r *ShardedClusterReconcileHelper) GetAllMongosHostnamesAndPorts() []string {
	hostnames := r.GetAllMongosHostnames()
	portOrDefault := r.desiredMongosConfiguration.AdditionalMongodConfig.GetPortOrDefault()

	hostnamesAndPorts := make([]string, len(hostnames))
	for idx, hostname := range hostnames {
		hostnamesAndPorts[idx] = fmt.Sprintf("%s:%d", hostname, portOrDefault)
	}

	return hostnamesAndPorts
}

// existingMongosProcessIds returns a process id map for legacy naming detection, only the key set matters.
func (r *ShardedClusterReconcileHelper) existingMongosProcessIds(existingDeployment om.Deployment) map[string]int {
	existingMongosNames := existingDeployment.GetShardedClusterMongosProcessNames(r.sc.GetShardedClusterName())
	existingMongosIds := make(map[string]int, len(existingMongosNames))
	for _, name := range existingMongosNames {
		existingMongosIds[name] = 0
	}
	return existingMongosIds
}

// useLegacyMongosNames reports whether the mongos processes of the existing deployment use the legacy bare pod name scheme.
func (r *ShardedClusterReconcileHelper) useLegacyMongosNames(existingDeployment om.Deployment) bool {
	return replicaset.IsLegacyDeployment(r.existingMongosProcessIds(existingDeployment), r.sc.Spec.GetExternalMemberProcessNamesForMongos())
}

// mongosProcessNames converts mongos pod names to AC process names following the naming scheme of the existing deployment.
func (r *ShardedClusterReconcileHelper) mongosProcessNames(existingDeployment om.Deployment, podNames []string) []string {
	return replicaset.ConvertPodNamesToProcessNames(r.existingMongosProcessIds(existingDeployment), r.sc.Spec.GetExternalMemberProcessNamesForMongos(), podNames, r.sc.Namespace)
}

// configSrvProcessNames converts config server pod names to AC process names following the naming scheme of the existing deployment.
func (r *ShardedClusterReconcileHelper) configSrvProcessNames(existingDeployment om.Deployment, podNames []string) []string {
	existingIds := getReplicaSetProcessIdsFromReplicaSets(r.sc.ConfigACRsName(), existingDeployment)
	return replicaset.ConvertPodNamesToProcessNames(existingIds, r.sc.GetExternalMemberProcessNamesForConfigRS(), podNames, r.sc.Namespace)
}

// shardProcessNames converts shard pod names to AC process names following the naming scheme of the existing deployment.
func (r *ShardedClusterReconcileHelper) shardProcessNames(shardIdx int, existingDeployment om.Deployment, podNames []string) []string {
	rsName := r.sc.ShardACRsName(shardIdx)
	existingIds := getReplicaSetProcessIdsFromReplicaSets(rsName, existingDeployment)
	return replicaset.ConvertPodNamesToProcessNames(existingIds, r.sc.Spec.GetExternalMemberProcessNamesForRS(rsName), podNames, r.sc.Namespace)
}

// desiredInfraRevisions maps every config server, shard and mongos process to the update revision of the StatefulSet
// its pod belongs to in its member cluster.
func (r *ShardedClusterReconcileHelper) desiredInfraRevisions(ctx context.Context, existingDeployment om.Deployment, log *zap.SugaredLogger) map[string]string {
	revisions := r.mongosDesiredInfraRevisions(ctx, existingDeployment, log)
	maps.Copy(revisions, r.configSrvDesiredInfraRevisions(ctx, existingDeployment, log))
	for shardIdx := range r.sc.Spec.ShardCount {
		maps.Copy(revisions, r.shardDesiredInfraRevisions(ctx, shardIdx, existingDeployment, log))
	}
	return revisions
}

func (r *ShardedClusterReconcileHelper) mongosDesiredInfraRevisions(ctx context.Context, existingDeployment om.Deployment, log *zap.SugaredLogger) map[string]string {
	revisions := map[string]string{}
	for _, memberCluster := range r.mongosMemberClusters {
		_, podNames := r.getMongosHostnames(memberCluster, scale.ReplicasThisReconciliation(r.GetMongosScaler(memberCluster)))
		maps.Copy(revisions, r.infraRevisionsOfStatefulSet(ctx, memberCluster, r.GetMongosStsName(memberCluster), r.mongosProcessNames(existingDeployment, podNames), log))
	}
	return revisions
}

func (r *ShardedClusterReconcileHelper) configSrvDesiredInfraRevisions(ctx context.Context, existingDeployment om.Deployment, log *zap.SugaredLogger) map[string]string {
	revisions := map[string]string{}
	for _, memberCluster := range r.configSrvMemberClusters {
		_, podNames := r.getConfigSrvHostnames(memberCluster, scale.ReplicasThisReconciliation(r.GetConfigSrvScaler(memberCluster)))
		maps.Copy(revisions, r.infraRevisionsOfStatefulSet(ctx, memberCluster, r.GetConfigSrvStsName(memberCluster), r.configSrvProcessNames(existingDeployment, podNames), log))
	}
	return revisions
}

func (r *ShardedClusterReconcileHelper) shardDesiredInfraRevisions(ctx context.Context, shardIdx int, existingDeployment om.Deployment, log *zap.SugaredLogger) map[string]string {
	revisions := map[string]string{}
	for _, memberCluster := range r.shardsMemberClustersMap[shardIdx] {
		_, podNames := r.getShardHostnames(shardIdx, memberCluster, scale.ReplicasThisReconciliation(r.GetShardScaler(shardIdx, memberCluster)))
		maps.Copy(revisions, r.infraRevisionsOfStatefulSet(ctx, memberCluster, r.GetShardStsName(shardIdx, memberCluster), r.shardProcessNames(shardIdx, existingDeployment, podNames), log))
	}
	return revisions
}

// infraRevisionsOfStatefulSet maps the processes of a StatefulSet to its update revision. A StatefulSet whose revision
// cannot be read leaves its processes out.
func (r *ShardedClusterReconcileHelper) infraRevisionsOfStatefulSet(ctx context.Context, memberCluster multicluster.MemberCluster, stsName string, processNames []string, log *zap.SugaredLogger) map[string]string {
	revision, err := statefulset.GetUpdateRevision(ctx, r.sc.Namespace, stsName, nil, memberCluster.Client)
	if err != nil {
		// Best effort: a failed read only omits the field and must not block the AC push.
		log.Warnf("Failed to read StatefulSet %s/%s update revision: %s", r.sc.Namespace, stsName, err)
	}
	return infraRevisionsFor(processNames, revision)
}

func (r *ShardedClusterReconcileHelper) createDesiredMongosProcesses(certificateFilePath string, existingDeployment om.Deployment) []om.Process {
	var processes []om.Process
	for _, memberCluster := range r.mongosMemberClusters {
		hostnames, podNames := r.getMongosHostnames(memberCluster, scale.ReplicasThisReconciliation(r.GetMongosScaler(memberCluster)))
		processNames := r.mongosProcessNames(existingDeployment, podNames)
		for i := range hostnames {
			// Use desiredMongosConfiguration which includes search parameters applied in applySearchParametersForShards
			p := om.NewMongosProcess(
				processNames[i],
				hostnames[i],
				r.imageUrls[util.MongodbImageEnv],
				r.forceEnterprise,
				r.desiredMongosConfiguration.GetAdditionalMongodConfig(),
				r.sc.GetSpec(),
				certificateFilePath,
				r.sc.Annotations,
				r.sc.CalculateFeatureCompatibilityVersion(),
				r.defaultArchitecture,
			)
			processes = append(processes, p)
		}
	}

	return processes
}

func (r *ShardedClusterReconcileHelper) createDesiredConfigSrvProcessesAndMemberOptions(certificateFilePath string, existingDeployment om.Deployment) ([]om.Process, []automationconfig.MemberOptions) {
	var processes []om.Process
	var memberOptions []automationconfig.MemberOptions
	for _, memberCluster := range r.configSrvMemberClusters {
		hostnames, podNames := r.getConfigSrvHostnames(memberCluster, scale.ReplicasThisReconciliation(r.GetConfigSrvScaler(memberCluster)))
		processNames := r.configSrvProcessNames(existingDeployment, podNames)
		for i := range hostnames {
			p := om.NewMongodProcess(processNames[i], hostnames[i], r.imageUrls[util.MongodbImageEnv], r.forceEnterprise, r.sc.Spec.ConfigSrvSpec.GetAdditionalMongodConfig(), r.sc.GetSpec(), certificateFilePath, r.sc.Annotations, r.sc.CalculateFeatureCompatibilityVersion(), r.defaultArchitecture)
			processes = append(processes, p)
		}

		specMemberConfig := r.desiredConfigServerConfiguration.GetClusterSpecItem(memberCluster.Name).MemberConfig
		memberOptions = append(memberOptions, specMemberConfig...)
	}

	return processes, memberOptions
}

func (r *ShardedClusterReconcileHelper) createDesiredShardProcessesAndMemberOptions(shardIdx int, certificateFilePath string, existingDeployment om.Deployment) ([]om.Process, []automationconfig.MemberOptions) {
	var processes []om.Process
	var memberOptions []automationconfig.MemberOptions
	for _, memberCluster := range r.shardsMemberClustersMap[shardIdx] {
		hostnames, podNames := r.getShardHostnames(shardIdx, memberCluster, scale.ReplicasThisReconciliation(r.GetShardScaler(shardIdx, memberCluster)))
		processNames := r.shardProcessNames(shardIdx, existingDeployment, podNames)
		for i := range hostnames {
			p := om.NewMongodProcess(processNames[i], hostnames[i], r.imageUrls[util.MongodbImageEnv], r.forceEnterprise, r.desiredShardsConfiguration[shardIdx].GetAdditionalMongodConfig(), r.sc.GetSpec(), certificateFilePath, r.sc.Annotations, r.sc.CalculateFeatureCompatibilityVersion(), r.defaultArchitecture)
			processes = append(processes, p)
		}
		specMemberOptions := r.desiredShardsConfiguration[shardIdx].GetClusterSpecItem(memberCluster.Name).MemberConfig
		memberOptions = append(memberOptions, specMemberOptions...)
	}

	return processes, memberOptions
}

func createConfigSrvProcesses(mongoDBImage string, forceEnterprise bool, set appsv1.StatefulSet, mdb *mdbv1.MongoDB, certificateFilePath string, defaultArchitecture architectures.DefaultArchitecture) []om.Process {
	return createMongodProcessForShardedCluster(mongoDBImage, forceEnterprise, set, mdb.Spec.ConfigSrvSpec.GetAdditionalMongodConfig(), mdb, certificateFilePath, defaultArchitecture)
}

func createShardProcesses(mongoDBImage string, forceEnterprise bool, set appsv1.StatefulSet, mdb *mdbv1.MongoDB, certificateFilePath string, defaultArchitecture architectures.DefaultArchitecture) []om.Process {
	return createMongodProcessForShardedCluster(mongoDBImage, forceEnterprise, set, mdb.Spec.ShardSpec.GetAdditionalMongodConfig(), mdb, certificateFilePath, defaultArchitecture)
}

func createMongodProcessForShardedCluster(mongoDBImage string, forceEnterprise bool, set appsv1.StatefulSet, additionalMongodConfig *mdbv1.AdditionalMongodConfig, mdb *mdbv1.MongoDB, certificateFilePath string, defaultArchitecture architectures.DefaultArchitecture) []om.Process {
	hostnames, names := dns.GetDnsForStatefulSet(set, mdb.Spec.GetClusterDomain(), nil)
	processes := make([]om.Process, len(hostnames))

	for idx, hostname := range hostnames {
		processes[idx] = om.NewMongodProcess(process.PodNameToProcessName(names[idx], mdb.Namespace), hostname, mongoDBImage, forceEnterprise, additionalMongodConfig, &mdb.Spec, certificateFilePath, mdb.Annotations, mdb.CalculateFeatureCompatibilityVersion(), defaultArchitecture)
	}

	return processes
}

// buildReplicaSetFromProcesses creates the 'ReplicaSetWithProcesses' with specified processes. This is of use only
// for sharded cluster (config server, shards)
func buildReplicaSetFromProcesses(name string, members []om.Process, mdb *mdbv1.MongoDB, memberOptions []automationconfig.MemberOptions, deployment om.Deployment) (om.ReplicaSetWithProcesses, error) {
	replicaSet := om.NewReplicaSet(name, mdb.Spec.GetMongoDBVersion())

	existingProcessIds := getReplicaSetProcessIdsFromReplicaSets(replicaSet.Name(), deployment)
	var rsWithProcesses om.ReplicaSetWithProcesses
	if mdb.Spec.IsMultiCluster() {
		// we're passing nil as connectivity argument as in sharded clusters horizons don't make much sense as we don't expose externally individual shards
		// we don't support exposing externally individual shards in single cluster as well
		// in case of multi-cluster without a service mesh we'll use externalDomains for all shards, so the hostnames will be valid from inside and outside, therefore
		// horizons are not needed
		rsWithProcesses = om.NewMultiClusterReplicaSetWithProcesses(replicaSet, members, memberOptions, existingProcessIds, nil)
	} else {
		rsWithProcesses = om.NewReplicaSetWithProcesses(replicaSet, members, memberOptions, existingProcessIds)
		rsWithProcesses.SetHorizons(mdb.Spec.Connectivity.ReplicaSetHorizons)
	}
	return rsWithProcesses, nil
}

func buildExternalShardedCluster(sc *mdbv1.MongoDB) om.ExternalShardedCluster {
	shardIds := make([]string, sc.Spec.ShardCount)
	shardMembers := make([][]string, sc.Spec.ShardCount)
	for i := 0; i < sc.Spec.ShardCount; i++ {
		shardIds[i] = sc.ShardACShardId(i)
		shardMembers[i] = sc.Spec.GetExternalMemberProcessNamesForRS(sc.ShardACRsName(i))
	}
	return om.ExternalShardedCluster{
		ConfigServerMembers: sc.GetExternalMemberProcessNamesForConfigRS(),
		ShardIds:            shardIds,
		ShardMembers:        shardMembers,
		MongosMembers:       sc.Spec.GetExternalMemberProcessNamesForMongos(),
	}
}

// getConfigServerOptions returns the Options needed to build the StatefulSet for the config server.
func (r *ShardedClusterReconcileHelper) getConfigServerOptions(ctx context.Context, sc mdbv1.MongoDB, opts deploymentOptions, log *zap.SugaredLogger, memberCluster multicluster.MemberCluster) func(mdb mdbv1.MongoDB) construct.DatabaseStatefulSetOptions {
	certSecretName := sc.GetSecurity().MemberCertificateSecretName(sc.ConfigRsName())
	internalClusterSecretName := sc.GetSecurity().InternalClusterAuthSecretName(sc.ConfigRsName())

	var vaultConfig vault.VaultConfiguration
	var databaseSecretPath string
	vaultInjectsAgentAPIKey := false
	if r.commonController.VaultClient != nil {
		vaultConfig = r.commonController.VaultClient.VaultConfig
		databaseSecretPath = r.commonController.VaultClient.DatabaseSecretPath()
		vaultInjectsAgentAPIKey = true
	}

	opts2 := []func(*construct.DatabaseStatefulSetOptions){
		Replicas(scale.ReplicasThisReconciliation(r.GetConfigSrvScaler(memberCluster))),
		StatefulSetNameOverride(r.GetConfigSrvStsName(memberCluster)),
		ServiceName(r.GetConfigSrvServiceName(memberCluster)),
		PodEnvVars(opts.podEnvVars),
		WithVaultInjectedAgentAPIKey(vaultInjectsAgentAPIKey),
		CurrentAgentAuthMechanism(opts.currentAgentAuthMode),
		CertificateHash(enterprisepem.ReadHashFromSecret(ctx, r.commonController.SecretClient, sc.Namespace, certSecretName, databaseSecretPath, log)),
		AgentCertHash(opts.agentCertHash),
		WithAgentCredentialHash(opts.agentCredentialHash),
		InternalClusterHash(enterprisepem.ReadHashFromSecret(ctx, r.commonController.SecretClient, sc.Namespace, internalClusterSecretName, databaseSecretPath, log)),
		PrometheusTLSCertHash(opts.prometheusCertHash),
		ManagedServerCABundleHash(opts.managedServerCABundleHash),
		ManagedClientCABundleHash(opts.managedClientCABundleHash),
		WithVaultConfig(vaultConfig),
		WithAdditionalMongodConfig(r.desiredConfigServerConfiguration.GetAdditionalMongodConfig()),
		WithDefaultConfigSrvStorageSize(),
		WithStsLabels(r.statefulsetLabels()),
		WithInitDatabaseNonStaticImage(images.ContainerImage(r.imageUrls, util.InitDatabaseImageUrlEnv, r.initDatabaseNonStaticImageVersion)),
		WithDatabaseNonStaticImage(images.ContainerImage(r.imageUrls, util.NonStaticDatabaseEnterpriseImage, r.databaseNonStaticImageVersion)),
		WithAgentImage(images.ContainerImage(r.imageUrls, util.AgentImageUrlEnv, r.automationAgentVersion)),
		WithCustomAgentURL(r.commonController.customAgentURL),

		WithMongodbImage(images.GetOfficialImage(r.imageUrls, sc.Spec.Version, sc.GetAnnotations(), r.defaultArchitecture, r.defaultImageType)),
		WithAgentDebug(r.agentDebug),
		WithAgentDebugImage(r.agentDebugImage),
		WithMongodbProxyImage(r.mongodbProxyImage),
		WithImagePullPolicy(r.imagePullPolicy),
		WithDefaultArchitecture(r.defaultArchitecture),
		WithExternalAgentVersion(opts.externalAgentVersion),
		WithAgentCertPath(opts.agentCertPath),
	}
	if sc.Spec.IsMultiCluster() {
		opts2 = append(opts2, WithStsAnnotations(khandler.MultiClusterStatefulSetAnnotations(sc.Name)))
	}
	return construct.ConfigServerOptions(r.desiredConfigServerConfiguration, memberCluster.Name, opts2...)
}

// getMongosOptions returns the Options needed to build the StatefulSet for the mongos.
func (r *ShardedClusterReconcileHelper) getMongosOptions(ctx context.Context, sc mdbv1.MongoDB, opts deploymentOptions, log *zap.SugaredLogger, memberCluster multicluster.MemberCluster) func(mdb mdbv1.MongoDB) construct.DatabaseStatefulSetOptions {
	certSecretName := sc.GetSecurity().MemberCertificateSecretName(sc.MongosRsName())
	internalClusterSecretName := sc.GetSecurity().InternalClusterAuthSecretName(sc.MongosRsName())

	var vaultConfig vault.VaultConfiguration
	vaultInjectsAgentAPIKey := false
	if r.commonController.VaultClient != nil {
		vaultConfig = r.commonController.VaultClient.VaultConfig
		vaultInjectsAgentAPIKey = true
	}

	opts2 := []func(*construct.DatabaseStatefulSetOptions){
		Replicas(scale.ReplicasThisReconciliation(r.GetMongosScaler(memberCluster))),
		StatefulSetNameOverride(r.GetMongosStsName(memberCluster)),
		PodEnvVars(opts.podEnvVars),
		WithVaultInjectedAgentAPIKey(vaultInjectsAgentAPIKey),
		CurrentAgentAuthMechanism(opts.currentAgentAuthMode),
		CertificateHash(enterprisepem.ReadHashFromSecret(ctx, r.commonController.SecretClient, sc.Namespace, certSecretName, vaultConfig.DatabaseSecretPath, log)),
		AgentCertHash(opts.agentCertHash),
		WithAgentCredentialHash(opts.agentCredentialHash),
		InternalClusterHash(enterprisepem.ReadHashFromSecret(ctx, r.commonController.SecretClient, sc.Namespace, internalClusterSecretName, vaultConfig.DatabaseSecretPath, log)),
		PrometheusTLSCertHash(opts.prometheusCertHash),
		ManagedServerCABundleHash(opts.managedServerCABundleHash),
		ManagedClientCABundleHash(opts.managedClientCABundleHash),
		WithVaultConfig(vaultConfig),
		WithAdditionalMongodConfig(r.desiredMongosConfiguration.GetAdditionalMongodConfig()),
		WithStsLabels(r.statefulsetLabels()),
		WithInitDatabaseNonStaticImage(images.ContainerImage(r.imageUrls, util.InitDatabaseImageUrlEnv, r.initDatabaseNonStaticImageVersion)),
		WithDatabaseNonStaticImage(images.ContainerImage(r.imageUrls, util.NonStaticDatabaseEnterpriseImage, r.databaseNonStaticImageVersion)),
		WithAgentImage(images.ContainerImage(r.imageUrls, util.AgentImageUrlEnv, r.automationAgentVersion)),
		WithCustomAgentURL(r.commonController.customAgentURL),

		WithMongodbImage(images.GetOfficialImage(r.imageUrls, sc.Spec.Version, sc.GetAnnotations(), r.defaultArchitecture, r.defaultImageType)),
		WithAgentDebug(r.agentDebug),
		WithAgentDebugImage(r.agentDebugImage),
		WithMongodbProxyImage(r.mongodbProxyImage),
		WithImagePullPolicy(r.imagePullPolicy),
		WithDefaultArchitecture(r.defaultArchitecture),
		WithExternalAgentVersion(opts.externalAgentVersion),
		WithAgentCertPath(opts.agentCertPath),
	}
	if sc.Spec.IsMultiCluster() {
		opts2 = append(opts2, WithStsAnnotations(khandler.MultiClusterStatefulSetAnnotations(sc.Name)))
	}
	return construct.MongosOptions(r.desiredMongosConfiguration, memberCluster.Name, opts2...)
}

// getShardOptions returns the Options needed to build the StatefulSet for a given shard.
func (r *ShardedClusterReconcileHelper) getShardOptions(ctx context.Context, sc mdbv1.MongoDB, shardNum int, opts deploymentOptions, log *zap.SugaredLogger, memberCluster multicluster.MemberCluster) func(mdb mdbv1.MongoDB) construct.DatabaseStatefulSetOptions {
	certSecretName := sc.GetSecurity().MemberCertificateSecretName(sc.ShardName(shardNum))
	internalClusterSecretName := sc.GetSecurity().InternalClusterAuthSecretName(sc.ShardName(shardNum))

	var vaultConfig vault.VaultConfiguration
	var databaseSecretPath string
	vaultInjectsAgentAPIKey := false
	if r.commonController.VaultClient != nil {
		vaultConfig = r.commonController.VaultClient.VaultConfig
		databaseSecretPath = r.commonController.VaultClient.DatabaseSecretPath()
		vaultInjectsAgentAPIKey = true
	}

	opts2 := []func(*construct.DatabaseStatefulSetOptions){
		Replicas(scale.ReplicasThisReconciliation(r.GetShardScaler(shardNum, memberCluster))),
		StatefulSetNameOverride(r.GetShardStsName(shardNum, memberCluster)),
		PodEnvVars(opts.podEnvVars),
		WithVaultInjectedAgentAPIKey(vaultInjectsAgentAPIKey),
		CurrentAgentAuthMechanism(opts.currentAgentAuthMode),
		CertificateHash(enterprisepem.ReadHashFromSecret(ctx, r.commonController.SecretClient, sc.Namespace, certSecretName, databaseSecretPath, log)),
		AgentCertHash(opts.agentCertHash),
		WithAgentCredentialHash(opts.agentCredentialHash),
		InternalClusterHash(enterprisepem.ReadHashFromSecret(ctx, r.commonController.SecretClient, sc.Namespace, internalClusterSecretName, databaseSecretPath, log)),
		PrometheusTLSCertHash(opts.prometheusCertHash),
		ManagedServerCABundleHash(opts.managedServerCABundleHash),
		ManagedClientCABundleHash(opts.managedClientCABundleHash),
		WithVaultConfig(vaultConfig),
		WithAdditionalMongodConfig(r.desiredShardsConfiguration[shardNum].GetAdditionalMongodConfig()),
		WithStsLabels(r.statefulsetLabels()),
		WithInitDatabaseNonStaticImage(images.ContainerImage(r.imageUrls, util.InitDatabaseImageUrlEnv, r.initDatabaseNonStaticImageVersion)),
		WithDatabaseNonStaticImage(images.ContainerImage(r.imageUrls, util.NonStaticDatabaseEnterpriseImage, r.databaseNonStaticImageVersion)),
		WithAgentImage(images.ContainerImage(r.imageUrls, util.AgentImageUrlEnv, r.automationAgentVersion)),
		WithCustomAgentURL(r.commonController.customAgentURL),

		WithMongodbImage(images.GetOfficialImage(r.imageUrls, sc.Spec.Version, sc.GetAnnotations(), r.defaultArchitecture, r.defaultImageType)),
		WithAgentDebug(r.agentDebug),
		WithAgentDebugImage(r.agentDebugImage),
		WithMongodbProxyImage(r.mongodbProxyImage),
		WithImagePullPolicy(r.imagePullPolicy),
		WithDefaultArchitecture(r.defaultArchitecture),
		WithExternalAgentVersion(opts.externalAgentVersion),
		WithAgentCertPath(opts.agentCertPath),
	}
	if sc.Spec.IsMultiCluster() {
		opts2 = append(opts2, WithStsAnnotations(khandler.MultiClusterStatefulSetAnnotations(sc.Name)))
	}
	return construct.ShardOptions(shardNum, r.desiredShardsConfiguration[shardNum], memberCluster.Name, opts2...)
}

func (r *ShardedClusterReconcileHelper) migrateToNewDeploymentState(sc *mdbv1.MongoDB) error {
	// Try to get the last achieved spec from annotations and store it in state
	if lastAchievedSpec, err := sc.GetLastSpec(); err != nil {
		return err
	} else {
		r.deploymentState.LastAchievedSpec = lastAchievedSpec
	}
	r.deploymentState.Status = sc.Status.DeepCopy()
	if !sc.Spec.IsMultiCluster() {
		r.deploymentState.Status.SizeStatusInClusters = &mdbstatus.MongodbShardedSizeStatusInClusters{
			ShardMongodsInClusters: map[string]int{
				multicluster.LegacyCentralClusterName: r.deploymentState.Status.MongodsPerShardCount,
			},
			ShardOverridesInClusters: map[string]map[string]int{},
			MongosCountInClusters: map[string]int{
				multicluster.LegacyCentralClusterName: r.deploymentState.Status.MongosCount,
			},
			ConfigServerMongodsInClusters: map[string]int{
				multicluster.LegacyCentralClusterName: r.deploymentState.Status.ConfigServerCount,
			},
		}
	} else {
		r.deploymentState.Status.SizeStatusInClusters = &mdbstatus.MongodbShardedSizeStatusInClusters{
			ShardMongodsInClusters:        map[string]int{},
			ShardOverridesInClusters:      map[string]map[string]int{},
			MongosCountInClusters:         map[string]int{},
			ConfigServerMongodsInClusters: map[string]int{},
		}
	}

	return nil
}

// runConnectivityValidationDryRun launches (or polls) a connectivity-validator Kubernetes Job
// that checks whether all external MongoDB members in the current Ops Manager deployment are
// reachable from within the cluster. No StatefulSets or Ops Manager config are modified.
// The Job is built from the mongos StatefulSet spec so it uses the same credentials volumes and
// mounts as the mongos STS. Sharded cluster clients connect through mongos, so the connection
// string targets external mongos members and the validator pings each external member directly.
//
// The MongoDB resource phase stays PhaseConnectivityValidation for both in-progress and passed
// outcomes; the migration condition carries ConnectivityCheckRunning or ConnectivityCheckPassed.
func (r *ShardedClusterReconcileHelper) runConnectivityValidationDryRun(ctx context.Context, sc *mdbv1.MongoDB, opts deploymentOptions, operatorImage string, log *zap.SugaredLogger) workflow.Status {
	healthyClusters := getHealthyMemberClusters(r.mongosMemberClusters)
	if len(healthyClusters) == 0 {
		return workflow.Failed(fmt.Errorf("connectivity dry-run: no healthy mongos member cluster available")).
			WithAdditionalOptions(mdbstatus.NewMigrationStatusOptionWithCondition(mdbstatus.MigrationCondition(
				mdbstatus.MigrationPhaseConnectivityCheckFailed, "NoHealthyMemberCluster",
				"No healthy mongos member cluster is available to build the validation Job.",
			)))
	}

	mongosHostnames := make([]string, 0)
	for _, m := range sc.Spec.GetExternalMembers() {
		if m.Type == mdbv1.ExternalMemberTypeMongos {
			mongosHostnames = append(mongosHostnames, m.Hostname)
		}
	}
	if len(mongosHostnames) == 0 {
		return workflow.Failed(fmt.Errorf("connectivity dry-run: no external mongos members configured")).
			WithAdditionalOptions(mdbstatus.NewMigrationStatusOptionWithCondition(mdbstatus.MigrationCondition(
				mdbstatus.MigrationPhaseConnectivityCheckFailed, "NoExternalMongos",
				"No external mongos members are configured. Add mongos external members to spec.externalMembers before running the connectivity dry-run.",
			)))
	}

	mongosOptsFunc := r.getMongosOptions(ctx, *sc, opts, log, healthyClusters[0])
	sts := construct.DatabaseStatefulSet(*sc, mongosOptsFunc, log)
	connectionString := fmt.Sprintf("mongodb://%s/", strings.Join(mongosHostnames, ","))

	allHostnames := make([]string, 0, len(sc.Spec.GetExternalMembers()))
	for _, m := range sc.Spec.GetExternalMembers() {
		allHostnames = append(allHostnames, m.Hostname)
	}

	subjectDN, dnStatus := r.commonController.ensureAgentSubjectDN(ctx, sc, opts.currentAgentAuthMode, log)
	if !dnStatus.IsOK() {
		return dnStatus
	}

	job := pkgMigration.BuildJobFromStatefulSet(sc, &sts, operatorImage, connectionString, allHostnames, opts.currentAgentAuthMode, opts.agentCertHash, subjectDN)

	return r.commonController.runConnectivityJob(ctx, job, log)
}

func (r *ShardedClusterReconcileHelper) updateStatus(ctx context.Context, resource *mdbv1.MongoDB, status workflow.Status, log *zap.SugaredLogger, statusOptions ...mdbstatus.Option) (reconcile.Result, error) {
	if result, err := r.commonController.updateStatus(ctx, resource, status, log, statusOptions...); err != nil {
		return result, err
	} else {
		// UpdateStatus in the sharded cluster controller should be executed only once per reconcile (always with a return)
		// We are saving the status and writing back to the state configmap at this time
		r.deploymentState.updateStatusFromResourceStatus(resource.Status)
		if err := r.stateStore.WriteState(ctx, r.deploymentState, log); err != nil {
			return r.commonController.updateStatus(ctx, resource, workflow.Failed(xerrors.Errorf("Failed to write deployment state after updating status: %w", err)), log, nil)
		}
		return result, nil
	}
}

func (r *ShardedClusterReconcileHelper) GetShardStsName(shardIdx int, memberCluster multicluster.MemberCluster) string {
	if memberCluster.Legacy {
		return r.sc.ShardName(shardIdx)
	} else {
		return r.sc.MultiShardRsName(memberCluster.Index, shardIdx)
	}
}

func (r *ShardedClusterReconcileHelper) GetConfigSrvStsName(memberCluster multicluster.MemberCluster) string {
	if memberCluster.Legacy {
		return r.sc.ConfigRsName()
	} else {
		return r.sc.MultiConfigRsName(memberCluster.Index)
	}
}

func (r *ShardedClusterReconcileHelper) GetMongosStsName(memberCluster multicluster.MemberCluster) string {
	if memberCluster.Legacy {
		return r.sc.MongosRsName()
	} else {
		return r.sc.MultiMongosRsName(memberCluster.Index)
	}
}

// hasExternalMembers reports whether the sharded cluster is being migrated from VMs. It is
// deliberately global across components — config server, shards and mongos alike: a migration
// always covers the whole deployment (there is no config-server-only migration), and one-by-one
// scaling during migration matches the normal scale-up behavior, so a per-component flag would
// add complexity without changing behavior.
func (r *ShardedClusterReconcileHelper) hasExternalMembers() bool {
	return len(r.sc.Spec.GetExternalMembers()) > 0
}

func (r *ShardedClusterReconcileHelper) GetConfigSrvScaler(memberCluster multicluster.MemberCluster) interfaces.MultiClusterReplicaSetScaler {
	return scalers.NewMultiClusterReplicaSetScaler("configSrv", r.desiredConfigServerConfiguration.ClusterSpecList, memberCluster.Name, memberCluster.Index, r.configSrvMemberClusters, r.hasExternalMembers())
}

func (r *ShardedClusterReconcileHelper) GetMongosScaler(memberCluster multicluster.MemberCluster) interfaces.MultiClusterReplicaSetScaler {
	return scalers.NewMultiClusterReplicaSetScaler("mongos", r.desiredMongosConfiguration.ClusterSpecList, memberCluster.Name, memberCluster.Index, r.mongosMemberClusters, r.hasExternalMembers())
}

func (r *ShardedClusterReconcileHelper) GetShardScaler(shardIdx int, memberCluster multicluster.MemberCluster) interfaces.MultiClusterReplicaSetScaler {
	return scalers.NewMultiClusterReplicaSetScaler(fmt.Sprintf("shard idx %d", shardIdx), r.desiredShardsConfiguration[shardIdx].ClusterSpecList, memberCluster.Name, memberCluster.Index, r.shardsMemberClustersMap[shardIdx], r.hasExternalMembers())
}

func (r *ShardedClusterReconcileHelper) getAllScalers() []interfaces.MultiClusterReplicaSetScaler {
	var result []interfaces.MultiClusterReplicaSetScaler
	for shardIdx := 0; shardIdx < r.sc.Spec.ShardCount; shardIdx++ {
		for _, memberCluster := range r.shardsMemberClustersMap[shardIdx] {
			scaler := r.GetShardScaler(shardIdx, memberCluster)
			result = append(result, scaler)
		}
	}

	for _, memberCluster := range r.configSrvMemberClusters {
		result = append(result, r.GetConfigSrvScaler(memberCluster))
	}

	for _, memberCluster := range r.mongosMemberClusters {
		result = append(result, r.GetMongosScaler(memberCluster))
	}

	return result
}

func (r *ShardedClusterReconcileHelper) GetConfigSrvServiceName(memberCluster multicluster.MemberCluster) string {
	if memberCluster.Legacy {
		return r.sc.ConfigSrvServiceName()
	} else {
		return fmt.Sprintf("%s-%d-cs", r.sc.Name, memberCluster.Index)
	}
}

func (r *ShardedClusterReconcileHelper) replicateAgentKeySecret(ctx context.Context, conn om.Connection, agentKey string, log *zap.SugaredLogger) error {
	for _, memberCluster := range getHealthyMemberClusters(r.allMemberClusters) {
		var databaseSecretPath string
		if memberCluster.SecretClient.VaultClient != nil {
			databaseSecretPath = memberCluster.SecretClient.VaultClient.DatabaseSecretPath()
		}
		if _, err := agents.EnsureAgentKeySecretExists(ctx, memberCluster.SecretClient, conn, r.sc.Namespace, agentKey, conn.GroupID(), databaseSecretPath, log); err != nil {
			return xerrors.Errorf("failed to ensure agent key secret in member cluster %s: %w", memberCluster.Name, err)
		}
	}
	return nil
}

func (r *ShardedClusterReconcileHelper) createHostnameOverrideConfigMap() corev1.ConfigMap {
	data := r.createHostnameOverrideConfigMapData()

	cm := corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      fmt.Sprintf("%s-hostname-override", r.sc.Name),
			Namespace: r.sc.Namespace,
			Labels:    r.sc.GetOwnerLabels(),
		},
		Data: data,
	}
	return cm
}

func (r *ShardedClusterReconcileHelper) createHostnameOverrideConfigMapData() map[string]string {
	data := make(map[string]string)

	for _, memberCluster := range r.mongosMemberClusters {
		mongosScaler := r.GetMongosScaler(memberCluster)
		mongosHostnames, mongosPodNames := r.getMongosHostnames(memberCluster, max(mongosScaler.CurrentReplicas(), mongosScaler.DesiredReplicas()))
		for i := range mongosPodNames {
			data[mongosPodNames[i]] = mongosHostnames[i]
		}
	}

	for _, memberCluster := range r.configSrvMemberClusters {
		configSrvScaler := r.GetConfigSrvScaler(memberCluster)
		configSrvHostnames, configSrvPodNames := r.getConfigSrvHostnames(memberCluster, max(configSrvScaler.CurrentReplicas(), configSrvScaler.DesiredReplicas()))
		for i := range configSrvPodNames {
			data[configSrvPodNames[i]] = configSrvHostnames[i]
		}
	}

	for shardIdx := 0; shardIdx < r.maxShardCount(); shardIdx++ {
		for _, memberCluster := range r.shardsMemberClustersMap[shardIdx] {
			shardScaler := r.GetShardScaler(shardIdx, memberCluster)
			shardHostnames, shardPodNames := r.getShardHostnames(shardIdx, memberCluster, max(shardScaler.CurrentReplicas(), shardScaler.DesiredReplicas()))
			for i := range shardPodNames {
				data[shardPodNames[i]] = shardHostnames[i]
			}
		}
	}
	return data
}

// anyTierHasExternalDomain reports whether any tier of a single-cluster deployment resolves to an
// external domain. The StatefulSets mount the hostname-override ConfigMap per tier (see
// construct.baseOptions), so gating its creation on the top-level spec.externalAccess alone would
// leave pods stuck on a missing ConfigMap when only spec.<tier>.externalAccess is set.
func (r *ShardedClusterReconcileHelper) anyTierHasExternalDomain() bool {
	for _, memberCluster := range r.allMemberClusters {
		tiers := []struct {
			component *mdbv1.ShardedClusterComponentSpec
			tier      mdbv1.ShardedClusterTier
		}{
			{r.sc.Spec.MongosSpec, mdbv1.TierMongos},
			{r.sc.Spec.ConfigSrvSpec, mdbv1.TierConfigSrv},
			{r.sc.Spec.ShardSpec, mdbv1.TierShard},
		}
		for _, t := range tiers {
			if r.sc.Spec.EffectiveExternalDomain(t.component, t.tier, memberCluster.Name) != nil {
				return true
			}
		}
	}

	return false
}

func (r *ShardedClusterReconcileHelper) reconcileHostnameOverrideConfigMap(ctx context.Context, log *zap.SugaredLogger) error {
	if !r.sc.Spec.IsMultiCluster() {
		if !r.anyTierHasExternalDomain() {
			log.Debugf("Skipping creating hostname override config map in SingleCluster topology (with external domain unspecified)")
			return nil
		}
	}

	cm := r.createHostnameOverrideConfigMap()
	for _, memberCluster := range getHealthyMemberClusters(r.allMemberClusters) {
		err := configmap.CreateOrUpdate(ctx, memberCluster.Client, cm)
		if err != nil && !errors.IsAlreadyExists(err) {
			return xerrors.Errorf("failed to create configmap: %s/%s in cluster: %s, err: %w", r.sc.Namespace, cm.Name, memberCluster.Name, err)
		}
		log.Debugf("Successfully ensured configmap: %s/%s in cluster: %s", r.sc.Namespace, cm.Name, memberCluster.Name)
	}

	return nil
}

// reconcileServices creates both internal and external Services.
//
// This method assumes that all overrides have been expanded and are present in the ClusterSpecList. Other fields
// are not taken into consideration. Please ensure you expended and processed them earlier.
func (r *ShardedClusterReconcileHelper) reconcileServices(ctx context.Context, log *zap.SugaredLogger) error {
	var allServices []*corev1.Service
	for _, memberCluster := range getHealthyMemberClusters(r.mongosMemberClusters) {
		if err := r.reconcileMongosServices(ctx, log, memberCluster, allServices); err != nil {
			return err
		}
	}

	for _, memberCluster := range getHealthyMemberClusters(r.configSrvMemberClusters) {
		if err := r.reconcileConfigServerServices(ctx, log, memberCluster, allServices); err != nil {
			return err
		}
	}

	for shardIdx := 0; shardIdx < r.sc.Spec.ShardCount; shardIdx++ {
		for _, memberCluster := range getHealthyMemberClusters(r.shardsMemberClustersMap[shardIdx]) {
			if err := r.reconcileShardServices(ctx, log, shardIdx, memberCluster, allServices); err != nil {
				return err
			}
		}
	}

	if r.sc.Spec.DuplicateServiceObjects != nil && *r.sc.Spec.DuplicateServiceObjects {
		for _, memberCluster := range getHealthyMemberClusters(r.allMemberClusters) {
			// the pod services created in their respective clusters will be updated twice here, but this way the code is cleaner
			for _, svc := range allServices {
				log.Debugf("creating duplicated services for %s in cluster: %s", svc.Name, memberCluster.Name)
				err := service.CreateOrUpdateService(ctx, memberCluster.Client, *svc)
				if err != nil {
					return xerrors.Errorf("failed to create (duplicate) pod service %s in cluster: %s, err: %w", svc.Name, memberCluster.Name, err)
				}
			}
		}
	}

	return nil
}

func (r *ShardedClusterReconcileHelper) reconcileConfigServerServices(ctx context.Context, log *zap.SugaredLogger, memberCluster multicluster.MemberCluster, allServices []*corev1.Service) error {
	portOrDefault := r.desiredConfigServerConfiguration.AdditionalMongodConfig.GetPortOrDefault()
	scaler := r.GetConfigSrvScaler(memberCluster)

	for podNum := 0; podNum < scaler.DesiredReplicas(); podNum++ {
		// Same resolution as getConfigSrvHostnames, so the services created here and the hostnames
		// published to the automation config can never disagree.
		configServerExternalAccess := r.sc.Spec.EffectiveExternalAccessConfiguration(r.desiredConfigServerConfiguration, mdbv1.TierConfigSrv, memberCluster.Name)
		// Config servers need external services only if an externalDomain is configured
		if configServerExternalAccess != nil && configServerExternalAccess.ExternalDomain != nil {
			log.Debugf("creating external services for %s in cluster: %s", r.sc.ConfigRsName(), memberCluster.Name)
			svc, err := r.getPodExternalService(memberCluster,
				r.sc.ConfigRsName(),
				configServerExternalAccess,
				podNum,
				portOrDefault)
			if err != nil {
				return xerrors.Errorf("failed to build an external service %s in cluster: %s, err: %w", dns.GetMultiExternalServiceName(r.sc.ConfigSrvServiceName(), memberCluster.Index, podNum), memberCluster.Name, err)
			}
			if err = service.CreateOrUpdateService(ctx, memberCluster.Client, svc); err != nil && !errors.IsAlreadyExists(err) {
				return xerrors.Errorf("failed to create external service %s in cluster: %s, err: %w", svc.Name, memberCluster.Name, err)
			}
		}
		// We don't need internal per-pod services in case we have externalAccess configured AND an external domain
		if configServerExternalAccess == nil || configServerExternalAccess.ExternalDomain == nil {
			log.Debugf("creating internal services for %s in cluster: %s", r.sc.ConfigRsName(), memberCluster.Name)
			svc := r.getPodService(r.sc.ConfigRsName(), memberCluster, podNum, portOrDefault)
			if err := service.CreateOrUpdateService(ctx, memberCluster.Client, svc); err != nil && !errors.IsAlreadyExists(err) {
				return xerrors.Errorf("failed to create pod service %s in cluster: %s, err: %w", svc.Name, memberCluster.Name, err)
			}
			_ = append(allServices, &svc)
		}
	}
	if err := r.createHeadlessServiceForStatefulSet(ctx, r.sc.ConfigRsName(), portOrDefault, memberCluster); err != nil {
		return err
	}
	return nil
}

func (r *ShardedClusterReconcileHelper) reconcileShardServices(ctx context.Context, log *zap.SugaredLogger, shardIdx int, memberCluster multicluster.MemberCluster, allServices []*corev1.Service) error {
	// Same resolution as getShardHostnames, so the services created here and the hostnames published to
	// the automation config can never disagree.
	shardsExternalAccess := r.sc.Spec.EffectiveExternalAccessConfiguration(r.desiredShardsConfiguration[shardIdx], mdbv1.TierShard, memberCluster.Name)
	portOrDefault := r.desiredShardsConfiguration[shardIdx].AdditionalMongodConfig.GetPortOrDefault()
	scaler := r.GetShardScaler(shardIdx, memberCluster)

	for podNum := 0; podNum < scaler.DesiredReplicas(); podNum++ {
		// Shards need external services only if an externalDomain is configured
		if shardsExternalAccess != nil && shardsExternalAccess.ExternalDomain != nil {
			log.Debugf("creating external services for %s in cluster: %s", r.sc.ShardName(shardIdx), memberCluster.Name)
			svc, err := r.getPodExternalService(
				memberCluster,
				r.sc.ShardName(shardIdx),
				shardsExternalAccess,
				podNum,
				portOrDefault)
			if err != nil {
				return xerrors.Errorf("failed to build an external service %s in cluster: %s, err: %w", dns.GetMultiExternalServiceName(r.sc.ShardName(shardIdx), memberCluster.Index, podNum), memberCluster.Name, err)
			}
			if err = service.CreateOrUpdateService(ctx, memberCluster.Client, svc); err != nil && !errors.IsAlreadyExists(err) {
				return xerrors.Errorf("failed to create external service %s in cluster: %s, err: %w", svc.Name, memberCluster.Name, err)
			}
		}
		// We don't need internal per-pod services in case we have externalAccess configured AND an external domain
		if shardsExternalAccess == nil || shardsExternalAccess.ExternalDomain == nil {
			log.Debugf("creating internal services for %s in cluster: %s", r.sc.ShardName(shardIdx), memberCluster.Name)
			svc := r.getPodService(r.sc.ShardName(shardIdx), memberCluster, podNum, portOrDefault)
			if err := service.CreateOrUpdateService(ctx, memberCluster.Client, svc); err != nil {
				return xerrors.Errorf("failed to create pod service %s in cluster: %s, err: %w", svc.Name, memberCluster.Name, err)
			}

			_ = append(allServices, &svc)
		}
	}

	if err := r.createHeadlessServiceForStatefulSet(ctx, r.sc.ShardName(shardIdx), portOrDefault, memberCluster); err != nil {
		return err
	}
	return nil
}

func (r *ShardedClusterReconcileHelper) reconcileMongosServices(ctx context.Context, log *zap.SugaredLogger, memberCluster multicluster.MemberCluster, allServices []*corev1.Service) error {
	scaler := r.GetMongosScaler(memberCluster)
	portOrDefault := r.desiredMongosConfiguration.AdditionalMongodConfig.GetPortOrDefault()
	for podNum := 0; podNum < scaler.DesiredReplicas(); podNum++ {
		mongosExternalAccess := r.sc.Spec.EffectiveExternalAccessConfiguration(r.desiredMongosConfiguration, mdbv1.TierMongos, memberCluster.Name)
		// Mongos always need external services if externalAccess is configured
		if mongosExternalAccess != nil {
			log.Debugf("creating external services for %s in cluster: %s", r.sc.MongosRsName(), memberCluster.Name)
			svc, err := r.getPodExternalService(memberCluster,
				r.sc.MongosRsName(),
				mongosExternalAccess,
				podNum,
				portOrDefault)
			if err != nil {
				return xerrors.Errorf("failed to build an external service %s in cluster: %s, err: %w", dns.GetMultiExternalServiceName(r.sc.MongosRsName(), memberCluster.Index, podNum), memberCluster.Name, err)
			}
			if err = service.CreateOrUpdateService(ctx, memberCluster.Client, svc); err != nil && !errors.IsAlreadyExists(err) {
				return xerrors.Errorf("failed to create external service %s in cluster: %s, err: %w", svc.Name, memberCluster.Name, err)
			}
		}
		// We don't need internal per-pod services in case we have externalAccess configured AND an external domain
		if mongosExternalAccess == nil || mongosExternalAccess.ExternalDomain == nil {
			log.Debugf("creating internal services for %s in cluster: %s", r.sc.MongosRsName(), memberCluster.Name)
			svc := r.getPodService(r.sc.MongosRsName(), memberCluster, podNum, portOrDefault)
			if err := service.CreateOrUpdateService(ctx, memberCluster.Client, svc); err != nil && !errors.IsAlreadyExists(err) {
				return xerrors.Errorf("failed to create pod service %s in cluster: %s, err: %w", svc.Name, memberCluster.Name, err)
			}

			_ = append(allServices, &svc)
		}

		if err := r.createHeadlessServiceForStatefulSet(ctx, r.sc.MongosRsName(), portOrDefault, memberCluster); err != nil {
			return err
		}
	}
	return nil
}

func (r *ShardedClusterReconcileHelper) createHeadlessServiceForStatefulSet(ctx context.Context, stsName string, port int32, memberCluster multicluster.MemberCluster) error {
	// If the cluster is legacy (single cluster), we don't create headless services
	if memberCluster.Legacy {
		return nil
	}

	headlessServiceName := dns.GetMultiHeadlessServiceName(stsName, memberCluster.Index)
	nameSpacedName := kube.ObjectKey(r.sc.Namespace, headlessServiceName)
	headlessService := create.BuildService(nameSpacedName, r.sc, new(headlessServiceName), nil, port, omv1.MongoDBOpsManagerServiceDefinition{Type: corev1.ServiceTypeClusterIP})
	headlessService.OwnerReferences = r.sc.OwnerReferenceForMemberCluster()

	if err := service.CreateOrUpdateService(ctx, memberCluster.Client, headlessService); err != nil && !errors.IsAlreadyExists(err) {
		return xerrors.Errorf("failed to create pod service %s in cluster: %s, err: %w", headlessService.Name, memberCluster.Name, err)
	}
	return nil
}

func (r *ShardedClusterReconcileHelper) getPodExternalService(memberCluster multicluster.MemberCluster, statefulSetName string, externalAccessConfiguration *mdbv1.ExternalAccessConfiguration, podNum int, port int32) (corev1.Service, error) {
	svc := r.getPodService(statefulSetName, memberCluster, podNum, port)
	svc.Name = dns.GetMultiExternalServiceName(statefulSetName, memberCluster.Index, podNum)
	svc.Spec.Type = corev1.ServiceTypeLoadBalancer

	if externalAccessConfiguration.ExternalService.SpecWrapper != nil {
		svc.Spec = merge.ServiceSpec(svc.Spec, externalAccessConfiguration.ExternalService.SpecWrapper.Spec)
	}

	if externalAccessConfiguration.ExternalService.Annotations != nil {
		svc.Annotations = merge.StringToStringMap(svc.Annotations, externalAccessConfiguration.ExternalService.Annotations)
	}

	placeholderReplacer := create.GetMultiClusterMongoDBPlaceholderReplacer(r.sc.Name, statefulSetName, r.sc.Namespace, memberCluster.Name, memberCluster.Index, externalAccessConfiguration.ExternalDomain, r.sc.Spec.ClusterDomain, podNum)
	if processedAnnotations, replacedFlag, err := placeholderReplacer.ProcessMap(svc.Annotations); err != nil {
		return corev1.Service{}, xerrors.Errorf("failed to process annotations in external service %s in cluster %s: %w", svc.Name, memberCluster.Name, err)
	} else if replacedFlag {
		svc.Annotations = processedAnnotations
	}
	return svc, nil
}

func (r *ShardedClusterReconcileHelper) replicateTLSCAConfigMap(ctx context.Context, log *zap.SugaredLogger) error {
	if !r.sc.Spec.IsMultiCluster() {
		return nil
	}
	caConfigMapName := r.sc.GetSecurity().TLSConfig.CA
	if caConfigMapName == "" || !r.sc.Spec.IsMultiCluster() {
		return nil
	}

	operatorCAConfigMap, err := r.commonController.client.GetConfigMap(ctx, kube.ObjectKey(r.sc.Namespace, caConfigMapName))
	if err != nil {
		return xerrors.Errorf("expected CA ConfigMap not found on the operator cluster: %s", caConfigMapName)
	}
	for _, memberCluster := range getHealthyMemberClusters(r.allMemberClusters) {
		memberCAConfigMap := configmap.Builder().
			SetName(caConfigMapName).
			SetNamespace(r.sc.Namespace).
			SetData(operatorCAConfigMap.Data).
			Build()
		err = configmap.CreateOrUpdate(ctx, memberCluster.Client, memberCAConfigMap)
		if err != nil && !errors.IsAlreadyExists(err) {
			return xerrors.Errorf("failed to replicate CA ConfigMap from the operator cluster to cluster %s, err: %w", memberCluster.Name, err)
		}
		log.Debugf("Successfully ensured configmap: %s/%s in cluster: %s", r.sc.Namespace, caConfigMapName, memberCluster.Name)
	}

	return nil
}

func (r *ShardedClusterReconcileHelper) replicateSSLMMSCAConfigMap(ctx context.Context, projectConfig mdbv1.ProjectConfig, log *zap.SugaredLogger) error {
	if !r.sc.Spec.IsMultiCluster() || projectConfig.SSLMMSCAConfigMap == "" {
		return nil
	}

	cm, err := r.commonController.client.GetConfigMap(ctx, kube.ObjectKey(r.sc.Namespace, projectConfig.SSLMMSCAConfigMap))
	if err != nil {
		return xerrors.Errorf("expected SSLMMSCAConfigMap not found on operator cluster: %s", projectConfig.SSLMMSCAConfigMap)
	}

	for _, memberCluster := range getHealthyMemberClusters(r.allMemberClusters) {
		memberCm := configmap.Builder().
			SetName(projectConfig.SSLMMSCAConfigMap).
			SetNamespace(r.sc.Namespace).
			SetData(cm.Data).
			Build()
		err = configmap.CreateOrUpdate(ctx, memberCluster.Client, memberCm)

		if err != nil && !errors.IsAlreadyExists(err) {
			return xerrors.Errorf("failed to sync SSLMMSCAConfigMap to cluster: %s, err: %w", memberCluster.Name, err)
		}
		log.Debugf("Successfully ensured configmap: %s/%s in cluster: %s", r.sc.Namespace, projectConfig.SSLMMSCAConfigMap, memberCluster.Name)
	}

	return nil
}

// isStillScaling checks whether we're in the process of scaling.
// It checks whether any of the components/statefulsets still require scaling by checking
// the actual state from the deployment state vs what's in the spec.
//
// When we're in the last step of the sizing, and the statefulsets were sized to the desired numbers and everything is ready, this function will still
// report that we're in the process of scaling. This is because it gets the previous state from the deployment state, which is updated only after we finished scaling *step* (by one).
//
// This function cannot be used to determine if we're done with the scaling *step* in this reconciliation, so that we can increment
// current sizes in the deployment state. For that case use shouldContinueScalingOneByOne.
func (r *ShardedClusterReconcileHelper) isStillScaling() bool {
	for _, s := range r.getAllScalers() {
		if s.CurrentReplicas() != s.(*scalers.MultiClusterReplicaSetScaler).TargetReplicas() {
			return true
		}
	}

	return false
}

// shouldContinueScalingOneByOne iterates over all scalers for each statefulset in the sharded cluster
// and checks whether scale.ReplicasThisReconciliation are equal with the target replicas according to the spec.
//
// If this function returns true, it means that the current sizes reported by ReplicasThisReconciliation are not equal with the desired (spec) sizes.
// So we need to save the current sizes to the deployment state, in order to allow the next reconciliation to calculate next (+1) sizes.
//
// If this function return false, it means we've completely finished scaling process, but it could be that we've just finished the scaling in the current reconciliation.
// The difference vs isStillScaling is subtle. isStillScaling tells us if we're generally in the process of scaling (current sizes != spec).
func (r *ShardedClusterReconcileHelper) shouldContinueScalingOneByOne() bool {
	for _, s := range r.getAllScalers() {
		if scale.ReplicasThisReconciliation(s) != s.TargetReplicas() {
			return true
		}
	}

	return false
}

func (r *ShardedClusterReconcileHelper) getPodService(stsName string, memberCluster multicluster.MemberCluster, podNum int, port int32) corev1.Service {
	svcLabels := map[string]string{
		appsv1.StatefulSetPodNameLabel: dns.GetMultiPodName(stsName, memberCluster.Index, podNum),
	}
	svcLabels = merge.StringToStringMap(svcLabels, r.sc.GetOwnerLabels())

	labelSelectors := map[string]string{
		appsv1.StatefulSetPodNameLabel: dns.GetMultiPodName(stsName, memberCluster.Index, podNum),
		util.OperatorLabelName:         util.OperatorLabelValue,
	}

	svc := service.Builder().
		SetName(dns.GetMultiServiceName(stsName, memberCluster.Index, podNum)).
		SetNamespace(r.sc.Namespace).
		SetSelector(labelSelectors).
		SetLabels(svcLabels).
		SetPublishNotReadyAddresses(true).
		AddPort(&corev1.ServicePort{Port: port, Name: "mongodb"}).
		// Note: in the agent-launcher.sh We explicitly pass an offset of 1. When port N is exposed
		// the agent would use port N+1 for the spinning up of the ephemeral mongod process, which is used for backup
		AddPort(&corev1.ServicePort{Port: create.GetNonEphemeralBackupPort(port), Name: "backup", TargetPort: intstr.IntOrString{IntVal: create.GetNonEphemeralBackupPort(port)}}).
		Build()

	return svc
}

func (r *ShardedClusterReconcileHelper) statefulsetLabels() map[string]string {
	return merge.StringToStringMap(r.sc.Labels, r.sc.GetOwnerLabels())
}

func (r *ShardedClusterReconcileHelper) getHealthyProcessNames(existingDeployment om.Deployment, tiers []shardedTier) []string {
	var processNames []string
	if slices.Contains(tiers, tierMongos) {
		_, mongosProcessNames := r.getHealthyMongosProcesses(existingDeployment)
		processNames = append(processNames, mongosProcessNames...)
	}
	if slices.Contains(tiers, tierConfigServers) {
		_, configSrvProcessNames := r.getHealthyConfigSrvProcesses(existingDeployment)
		processNames = append(processNames, configSrvProcessNames...)
	}
	if slices.Contains(tiers, tierShards) {
		_, shardsProcessNames := r.getHealthyShardsProcesses(existingDeployment)
		processNames = append(processNames, shardsProcessNames...)
	}
	return processNames
}

// startedTiers returns the tiers the agent wait covers, in rollout order: the tiers up to and including the first one
// that has not rolled out yet. All tiers when every tier has rolled out, and when a pod can't be read.
func (r *ShardedClusterReconcileHelper) startedTiers(ctx context.Context, log *zap.SugaredLogger) []shardedTier {
	tiers := r.tierOrder(r.sc)
	if !construct.UsesInfraRevisionHandshake(r.sc, r.defaultArchitecture) {
		return tiers
	}
	for i, tier := range tiers {
		for _, tg := range r.tierStatefulSets(ctx, log, tier) {
			for _, target := range tg.targets {
				group, err := readRestartGroup(ctx, target.client, target.key, nil)
				if err != nil {
					log.Warnf("Waiting for all tiers: failed to read the pods of StatefulSet %s: %s", target.key.Name, err)
					return tiers
				}
				if !group.rolledOut() {
					return tiers[:i+1]
				}
			}
		}
	}
	return tiers
}

// tierGroup is the StatefulSets of one shard, or of the config servers or mongos, one per healthy member cluster.
// They are rolled out as a unit, with the desired revisions of the group.
type tierGroup struct {
	name             string
	targets          []restartTarget
	desiredRevisions func(d om.Deployment) map[string]string
}

// tierStatefulSets lists the groups of a tier in the healthy member clusters. Like the rollout gate, it leaves out the
// groups deployed for the first time.
func (r *ShardedClusterReconcileHelper) tierStatefulSets(ctx context.Context, log *zap.SugaredLogger, tier shardedTier) []tierGroup {
	targetsOf := func(memberClusters []multicluster.MemberCluster, stsName func(multicluster.MemberCluster) string) []restartTarget {
		var targets []restartTarget
		for _, memberCluster := range getHealthyMemberClusters(memberClusters) {
			targets = append(targets, restartTarget{client: memberCluster.Client, key: kube.ObjectKey(r.sc.Namespace, stsName(memberCluster))})
		}
		return targets
	}
	var groups []tierGroup
	switch tier {
	case tierConfigServers:
		if r.GetConfigSrvScaler(r.configSrvMemberClusters[0]).ScalingFirstTime() {
			break
		}
		groups = append(groups, tierGroup{
			name:             r.sc.ConfigRsName(),
			targets:          targetsOf(r.configSrvMemberClusters, r.GetConfigSrvStsName),
			desiredRevisions: func(d om.Deployment) map[string]string { return r.configSrvDesiredInfraRevisions(ctx, d, log) },
		})
	case tierShards:
		for shardIdx := range r.sc.Spec.ShardCount {
			if r.GetShardScaler(shardIdx, r.shardsMemberClustersMap[shardIdx][0]).ScalingFirstTime() {
				continue
			}
			groups = append(groups, tierGroup{
				name: r.sc.ShardName(shardIdx),
				targets: targetsOf(r.shardsMemberClustersMap[shardIdx], func(memberCluster multicluster.MemberCluster) string {
					return r.GetShardStsName(shardIdx, memberCluster)
				}),
				desiredRevisions: func(d om.Deployment) map[string]string { return r.shardDesiredInfraRevisions(ctx, shardIdx, d, log) },
			})
		}
	case tierMongos:
		if r.GetMongosScaler(r.mongosMemberClusters[0]).ScalingFirstTime() {
			break
		}
		groups = append(groups, tierGroup{
			name:             r.sc.MongosRsName(),
			targets:          targetsOf(r.mongosMemberClusters, r.GetMongosStsName),
			desiredRevisions: func(d om.Deployment) map[string]string { return r.mongosDesiredInfraRevisions(ctx, d, log) },
		})
	}
	return groups
}

func (r *ShardedClusterReconcileHelper) getHealthyProcessNamesToWaitForReadyState(ctx context.Context, existingDeployment om.Deployment, conn om.Connection, log *zap.SugaredLogger) []string {
	processList := r.getHealthyProcessNames(existingDeployment, r.startedTiers(ctx, log))

	clusterState, err := agents.GetMongoDBClusterState(ctx, conn)
	if err != nil {
		log.Warnf("Skipping check for mongos deadlock for all the nodes being healthy (deadlock) due to error: %v", err)
		return processList
	}

	// For new-naming deployments, mongos process names carry a k8s/<namespace>/ prefix so the prefix
	// used to identify mongos processes in the agent state must match that scheme.
	mongosPrefix := r.sc.MongosRsName()
	if !r.useLegacyMongosNames(existingDeployment) {
		mongosPrefix = process.PodNameToProcessName(r.sc.MongosRsName(), r.sc.Namespace)
	}

	if mongosDeadlock, deadlockedMongos := checkForMongosDeadlock(clusterState, mongosPrefix, r.isStillScaling(), log); mongosDeadlock {
		deadlockedProcessNames := util.Transform(deadlockedMongos, func(obj agents.ProcessState) string {
			return obj.ProcessName
		})
		log.Warnf("The following processes are skipped from waiting for the goal state: %+v", deadlockedProcessNames)
		processList = slices.DeleteFunc(processList, func(processName string) bool {
			for _, processState := range deadlockedMongos {
				if processName == processState.ProcessName {
					return true
				}
			}
			return false
		})
	}

	return processList
}

func (r *ShardedClusterReconcileHelper) getHealthyMongosProcesses(existingDeployment om.Deployment) ([]string, []string) {
	var processNames []string
	var hostnames []string
	for _, memberCluster := range getHealthyMemberClusters(r.mongosMemberClusters) {
		clusterHostnames, clusterPodNames := r.getMongosHostnames(memberCluster, scale.ReplicasThisReconciliation(r.GetMongosScaler(memberCluster)))
		hostnames = append(hostnames, clusterHostnames...)
		processNames = append(processNames, r.mongosProcessNames(existingDeployment, clusterPodNames)...)
	}
	return hostnames, processNames
}

func (r *ShardedClusterReconcileHelper) getHealthyConfigSrvProcesses(existingDeployment om.Deployment) ([]string, []string) {
	var processNames []string
	var hostnames []string
	for _, memberCluster := range getHealthyMemberClusters(r.configSrvMemberClusters) {
		clusterHostnames, clusterPodNames := r.getConfigSrvHostnames(memberCluster, scale.ReplicasThisReconciliation(r.GetConfigSrvScaler(memberCluster)))
		hostnames = append(hostnames, clusterHostnames...)
		processNames = append(processNames, r.configSrvProcessNames(existingDeployment, clusterPodNames)...)
	}
	return hostnames, processNames
}

func (r *ShardedClusterReconcileHelper) getHealthyShardsProcesses(existingDeployment om.Deployment) ([]string, []string) {
	var processNames []string
	var hostnames []string
	for shardIdx := 0; shardIdx < r.sc.Spec.ShardCount; shardIdx++ {
		for _, memberCluster := range getHealthyMemberClusters(r.shardsMemberClustersMap[shardIdx]) {
			clusterHostnames, clusterPodNames := r.getShardHostnames(shardIdx, memberCluster, scale.ReplicasThisReconciliation(r.GetShardScaler(shardIdx, memberCluster)))
			hostnames = append(hostnames, clusterHostnames...)
			processNames = append(processNames, r.shardProcessNames(shardIdx, existingDeployment, clusterPodNames)...)
		}
	}
	return hostnames, processNames
}

func (r *ShardedClusterReconcileHelper) blockNonEmptyClusterSpecItemRemoval() error {
	for shardIdx, shardClusters := range r.shardsMemberClustersMap {
		for _, shardCluster := range shardClusters {
			if !r.desiredShardsConfiguration[shardIdx].ClusterSpecItemExists(shardCluster.Name) && shardCluster.Replicas > 0 {
				return xerrors.Errorf("Cannot remove shard member cluster %s with non-zero members count in shard %d. Please scale down members to zero first", shardCluster.Name, shardIdx)
			}
		}
	}

	for _, configSrvCluster := range r.configSrvMemberClusters {
		if !r.desiredConfigServerConfiguration.ClusterSpecItemExists(configSrvCluster.Name) && configSrvCluster.Replicas > 0 {
			return xerrors.Errorf("Cannot remove configSrv member cluster %s with non-zero members count. Please scale down members to zero first", configSrvCluster.Name)
		}
	}

	for _, mongosCluster := range r.mongosMemberClusters {
		if !r.desiredMongosConfiguration.ClusterSpecItemExists(mongosCluster.Name) && mongosCluster.Replicas > 0 {
			return xerrors.Errorf("Cannot remove mongos member cluster %s with non-zero members count. Please scale down members to zero first", mongosCluster.Name)
		}
	}

	return nil
}

// checkForMongosDeadlock reports whether the cluster is in a deadlocked state due to mongos waiting on unhealthy
// processes (https://jira.mongodb.org/browse/CLOUDP-288588)
// We are in a deadlock if:
//   - We are in the process of scaling.
//   - There are healthy mongos process not in goal state (their automation config version is lesser than the goal version).
//   - The agent plan of those mongos processes contains 'RollingChangeArgs'.
//   - All other healthy processes other than mongos are in goal state.
func checkForMongosDeadlock(clusterState agents.MongoDBClusterStateInOM, mongosReplicaSetName string, isScaling bool, log *zap.SugaredLogger) (isDeadlocked bool, deadlockedMongos []agents.ProcessState) {
	if !isScaling {
		log.Debugf("Skipping mongos deadlock check as there is no scaling in progress")
		return false, nil
	}

	staleProcesses := slices.DeleteFunc(clusterState.GetProcesses(), func(processState agents.ProcessState) bool {
		return !processState.IsStale()
	})

	if len(staleProcesses) == 0 {
		log.Debugf("Mongos deadlock check reported negative. There are no stale processes in the cluster")
		return false, nil
	}

	allHealthyProcessesNotInGoalState := slices.DeleteFunc(clusterState.GetProcessesNotInGoalState(), func(processState agents.ProcessState) bool {
		return processState.IsStale()
	})

	allHealthyMongosNotInGoalState := slices.DeleteFunc(slices.Clone(allHealthyProcessesNotInGoalState), func(processState agents.ProcessState) bool {
		return !strings.HasPrefix(processState.ProcessName, mongosReplicaSetName)
	})

	if len(allHealthyMongosNotInGoalState) == 0 {
		log.Debugf("Mongos deadlock check reported negative. All healthy mongos processes are in goal state in the cluster")
		return false, nil
	}

	if len(allHealthyProcessesNotInGoalState) > len(allHealthyMongosNotInGoalState) {
		log.Debugf("Mongos deadlock check reported negative. There are other healthy processes not in goal state that are not mongos; allHealthyProcessesNotInGoalState=%+v", allHealthyProcessesNotInGoalState)
		return false, nil
	}

	allDeadlockedMongos := slices.DeleteFunc(slices.Clone(allHealthyMongosNotInGoalState), func(processState agents.ProcessState) bool {
		return !slices.Contains(processState.Plan, agents.RollingChangeArgs)
	})

	if len(allDeadlockedMongos) > 0 {
		staleHostnames := util.Transform(staleProcesses, func(obj agents.ProcessState) string {
			return obj.Hostname
		})
		log.Warnf("Detected mongos %+v performing RollingChangeArgs operation while there are processes in the cluster that are considered down. "+
			"Skipping waiting for those mongos processes in order to allow the operator to perform scaling. "+
			"Please verify the list of stale (down/unhealthy) processes and change MongoDB resource to remove them from the cluster. "+
			"The operator will not perform removal of those procesess automatically. Hostnames of stale processes: %+v", allDeadlockedMongos, staleHostnames)

		return true, allDeadlockedMongos
	}

	return false, nil
}
