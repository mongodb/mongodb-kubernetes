package operator

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"path"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/stretchr/objx"
	"go.uber.org/zap"
	"golang.org/x/xerrors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiErrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1"
	mdbv1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/mdb"
	mdbmultiv1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/mdbmulti"
	omv1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/om"
	"github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/status"
	"github.com/mongodb/mongodb-kubernetes/controllers/om"
	"github.com/mongodb/mongodb-kubernetes/controllers/om/apierror"
	"github.com/mongodb/mongodb-kubernetes/controllers/om/host"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/agents"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/authentication"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/certs"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/connectionstring"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/construct"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/construct/scalers"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/construct/scalers/interfaces"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/create"
	enterprisepem "github.com/mongodb/mongodb-kubernetes/controllers/operator/pem"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/project"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/secrets"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/watch"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/workflow"
	"github.com/mongodb/mongodb-kubernetes/pkg/agent"
	"github.com/mongodb/mongodb-kubernetes/pkg/authentication/scram"
	"github.com/mongodb/mongodb-kubernetes/pkg/automationconfig"
	"github.com/mongodb/mongodb-kubernetes/pkg/dns"
	"github.com/mongodb/mongodb-kubernetes/pkg/images"
	"github.com/mongodb/mongodb-kubernetes/pkg/kube"
	"github.com/mongodb/mongodb-kubernetes/pkg/kube/annotations"
	kubernetesClient "github.com/mongodb/mongodb-kubernetes/pkg/kube/client"
	"github.com/mongodb/mongodb-kubernetes/pkg/kube/configmap"
	"github.com/mongodb/mongodb-kubernetes/pkg/kube/secret"
	"github.com/mongodb/mongodb-kubernetes/pkg/kube/service"
	"github.com/mongodb/mongodb-kubernetes/pkg/multicluster"
	"github.com/mongodb/mongodb-kubernetes/pkg/placeholders"
	"github.com/mongodb/mongodb-kubernetes/pkg/statefulset"
	"github.com/mongodb/mongodb-kubernetes/pkg/tls"
	"github.com/mongodb/mongodb-kubernetes/pkg/util"
	"github.com/mongodb/mongodb-kubernetes/pkg/util/architectures"
	"github.com/mongodb/mongodb-kubernetes/pkg/util/constants"
	"github.com/mongodb/mongodb-kubernetes/pkg/util/env"
	"github.com/mongodb/mongodb-kubernetes/pkg/util/generate"
	"github.com/mongodb/mongodb-kubernetes/pkg/util/merge"
	"github.com/mongodb/mongodb-kubernetes/pkg/util/scale"
	"github.com/mongodb/mongodb-kubernetes/pkg/util/timeutil"
	"github.com/mongodb/mongodb-kubernetes/pkg/vault"
)

const (
	appdbCAFilePath              = "/var/lib/mongodb-automation/secrets/ca/ca-pem"
	appDBACConfigMapVersionField = "version"

	// OM canonical defaults; monitoring module's own default is 0 (no rotation).
	defaultMonitoringLogRotateSizeMB  = 1000
	defaultMonitoringLogRotateTimeHrs = 24

	monitoringAgentLogFile = "/var/log/mongodb-mms-automation/monitoring-agent.log"

	// Used to note that for this particular case it is not necessary to pass
	// the hash of the Prometheus certificate. This is to avoid having to
	// calculate and pass the Prometheus Cert Hash when it is not needed.
	UnusedPrometheusConfiguration string = ""

	// Used to convey to the operator to force reconfigure agent. At the moment
	// it is used for DR in case of Multi-Cluster AppDB when after a cluster outage
	// there is no primary in the AppDB deployment.
	ForceReconfigureAnnotation                  = "mongodb.com/v1.forceReconfigure"
	trueString                                  = "true"
	ForcedReconfigureAlreadyPerformedAnnotation = "mongodb.com/v1.forceReconfigurePerformed"
)

type CommonDeploymentState struct {
	ClusterMapping map[string]int `json:"clusterMapping"`
}

type AppDBDeploymentState struct {
	CommonDeploymentState     `json:",inline"`
	LastAppliedMemberSpec     map[string]int `json:"lastAppliedMemberSpec"`
	LastAppliedMongoDBVersion string         `json:"lastAppliedMongoDBVersion"`
}

func NewAppDBDeploymentState() *AppDBDeploymentState {
	return &AppDBDeploymentState{
		CommonDeploymentState: CommonDeploymentState{ClusterMapping: map[string]int{}},
		LastAppliedMemberSpec: map[string]int{},
	}
}

// ReconcileAppDbReplicaSet reconciles a MongoDB with a type of ReplicaSet
type ReconcileAppDbReplicaSet struct {
	*ReconcileCommonController
	omConnectionFactory om.ConnectionFactory
	helper              *AppDBReconcilerHelper

	imageUrls           images.ImageUrls
	initDatabaseVersion string

	defaultArchitecture architectures.DefaultArchitecture
	defaultImageType    architectures.ImageType
	mongodbProxyImage   string
	imagePullPolicy     corev1.PullPolicy
}

func NewAppDBReplicaSetReconciler(ctx context.Context, imageUrls images.ImageUrls, initDatabaseVersion string, opsManager *omv1.MongoDBOpsManager, commonController *ReconcileCommonController, omConnectionFactory om.ConnectionFactory, globalMemberClustersMap map[string]client.Client, defaultArchitecture architectures.DefaultArchitecture, defaultImageType architectures.ImageType, mongodbProxyImage string, imagePullPolicy corev1.PullPolicy, log *zap.SugaredLogger) (*ReconcileAppDbReplicaSet, error) {
	helper, err := NewAppDBReconcilerHelper(ctx, opsManager, commonController, globalMemberClustersMap, log)
	if err != nil {
		return nil, err
	}

	return &ReconcileAppDbReplicaSet{
		ReconcileCommonController: commonController,
		omConnectionFactory:       omConnectionFactory,
		helper:                    helper,
		imageUrls:                 imageUrls,
		initDatabaseVersion:       initDatabaseVersion,
		defaultArchitecture:       defaultArchitecture,
		defaultImageType:          defaultImageType,
		mongodbProxyImage:         mongodbProxyImage,
		imagePullPolicy:           imagePullPolicy,
	}, nil
}

// AppDBReconcilerHelper owns the AppDB deployment state and member cluster topology for a single reconcile.
type AppDBReconcilerHelper struct {
	centralClient kubernetesClient.Client
	secretClient  secrets.SecretClient
	// ordered list of member clusters; order in this list is preserved across runs using memberClusterIndex
	memberClusters  []multicluster.MemberCluster
	stateStore      *StateStore[AppDBDeploymentState]
	deploymentState *AppDBDeploymentState
	ownerReferences []metav1.OwnerReference
	// readOnly skips all state writes during construction (migration write, cluster-mapping save,
	// legacy ConfigMap writes) - used for deletion cleanup.
	readOnly bool
}

func NewAppDBReconcilerHelper(ctx context.Context, opsManager *omv1.MongoDBOpsManager, commonController *ReconcileCommonController, globalMemberClustersMap map[string]client.Client, log *zap.SugaredLogger) (*AppDBReconcilerHelper, error) {
	return newAppDBReconcilerHelper(ctx, opsManager, commonController, globalMemberClustersMap, false, log)
}

// NewReadOnlyAppDBReconcilerHelper builds the helper without writing any state back to the cluster,
// for callers that only need the member cluster topology (e.g. OnDelete cleanup).
func NewReadOnlyAppDBReconcilerHelper(ctx context.Context, opsManager *omv1.MongoDBOpsManager, commonController *ReconcileCommonController, globalMemberClustersMap map[string]client.Client, log *zap.SugaredLogger) (*AppDBReconcilerHelper, error) {
	return newAppDBReconcilerHelper(ctx, opsManager, commonController, globalMemberClustersMap, true, log)
}

func newAppDBReconcilerHelper(ctx context.Context, opsManager *omv1.MongoDBOpsManager, commonController *ReconcileCommonController, globalMemberClustersMap map[string]client.Client, readOnly bool, log *zap.SugaredLogger) (*AppDBReconcilerHelper, error) {
	helper := &AppDBReconcilerHelper{
		centralClient:   commonController.client,
		secretClient:    commonController.SecretClient,
		ownerReferences: kube.BaseOwnerReference(opsManager),
		readOnly:        readOnly,
	}

	appDBSpec := *opsManager.Spec.AppDB

	if err := helper.initializeStateStore(ctx, appDBSpec, opsManager.Annotations, log); err != nil {
		return nil, xerrors.Errorf("failed to initialize appdb state store: %w", err)
	}

	if err := helper.initializeMemberClusters(ctx, appDBSpec, globalMemberClustersMap, log); err != nil {
		return nil, xerrors.Errorf("failed to initialize appdb replicaset controller: %w", err)
	}

	return helper, nil
}

// ensureResourcesForArchitectureChange ensures that the new resources expected to be present.
func (r *ReconcileAppDbReplicaSet) ensureResourcesForArchitectureChange(ctx context.Context, opsManager *omv1.MongoDBOpsManager) error {
	acSecretClient := r.helper.getMemberCluster(r.helper.getNameOfFirstMemberCluster()).Client
	acSecret, err := acSecretClient.GetSecret(ctx, kube.ObjectKey(opsManager.Namespace, opsManager.Spec.AppDB.AutomationConfigSecretName()))
	// if the automation config does not exist, we are not upgrading from an existing deployment. We can create everything from scratch.
	if err != nil {
		if !secret.SecretNotExist(err) {
			return xerrors.Errorf("error getting existing automation config secret: %w", err)
		}
		return nil
	}

	ac, err := automationconfig.FromBytes(acSecret.Data[automationconfig.ConfigKey])
	if err != nil {
		return xerrors.Errorf("error unmarshalling existing automation: %w", err)
	}

	// the Ops Manager user should always exist within the automation config.
	var omUser automationconfig.MongoDBUser
	for _, authUser := range ac.Auth.Users {
		if authUser.Username == util.OpsManagerMongoDBUserName {
			omUser = authUser
			break
		}
	}

	if omUser.Username == "" {
		return xerrors.Errorf("ops manager user not present in the automation config")
	}

	err = createOrUpdateSecretIfNotFound(ctx, r.SecretClient, secret.Builder().
		SetName(opsManager.Spec.AppDB.OpsManagerUserScramCredentialsName()).
		SetNamespace(opsManager.Namespace).
		SetField("sha1-salt", omUser.ScramSha1Creds.Salt).
		SetField("sha-1-server-key", omUser.ScramSha1Creds.ServerKey).
		SetField("sha-1-stored-key", omUser.ScramSha1Creds.StoredKey).
		SetField("sha256-salt", omUser.ScramSha256Creds.Salt).
		SetField("sha-256-server-key", omUser.ScramSha256Creds.ServerKey).
		SetField("sha-256-stored-key", omUser.ScramSha256Creds.StoredKey).
		Build())
	if err != nil {
		return xerrors.Errorf("failed to create/update scram credentials secret for Ops Manager user: %w", err)
	}

	// ensure that the agent password stays consistent with what it was previously
	err = createOrUpdateSecretIfNotFound(ctx, r.SecretClient, secret.Builder().
		SetName(opsManager.Spec.AppDB.GetAgentPasswordSecretNamespacedName().Name).
		SetNamespace(opsManager.Spec.AppDB.GetAgentPasswordSecretNamespacedName().Namespace).
		SetField(constants.AgentPasswordKey, ac.Auth.AutoPwd).
		Build())
	if err != nil {
		return xerrors.Errorf("failed to create/update password secret for agent user: %w", err)
	}

	// ensure that the keyfile stays consistent with what it was previously
	err = createOrUpdateSecretIfNotFound(ctx, r.SecretClient, secret.Builder().
		SetName(opsManager.Spec.AppDB.GetAgentKeyfileSecretNamespacedName().Name).
		SetNamespace(opsManager.Spec.AppDB.GetAgentKeyfileSecretNamespacedName().Namespace).
		SetField(constants.AgentKeyfileKey, ac.Auth.Key).
		Build())
	if err != nil {
		return xerrors.Errorf("failed to create/update keyfile secret for agent user: %w", err)
	}

	// there was a rename for a specific secret, `om-resource-db-password -> om-resource-db-om-password`
	// this was done as now there are multiple secrets associated with the AppDB, and the contents of this old one correspond to the Ops Manager user.
	oldOpsManagerUserPasswordSecret, err := r.GetSecret(ctx, kube.ObjectKey(opsManager.Namespace, opsManager.Spec.AppDB.Name()+"-password"))
	if err != nil {
		// if it's not there, we don't want to create it. We only want to create the new secret if it is present.
		if secret.SecretNotExist(err) {
			return nil
		}
		return err
	}

	return secret.CreateOrUpdate(ctx, r.SecretClient, secret.Builder().
		SetNamespace(opsManager.Namespace).
		SetName(opsManager.Spec.AppDB.GetOpsManagerUserPasswordSecretName()).
		SetByteData(oldOpsManagerUserPasswordSecret.Data).
		Build(),
	)
}

// initializeStateStore initializes the deploymentState field by reading it from a state config map.
// In case there is no state config map, the new state map is created and saved after performing migration of the existing state data (see migrateToNewDeploymentState).
func (r *AppDBReconcilerHelper) initializeStateStore(ctx context.Context, appDBSpec omv1.AppDBSpec, omAnnotations map[string]string, log *zap.SugaredLogger) error {
	r.deploymentState = NewAppDBDeploymentState()

	r.stateStore = NewStateStore[AppDBDeploymentState](&appDBSpec, r.ownerReferences, r.centralClient)
	if state, err := r.stateStore.ReadState(ctx); err != nil {
		if apiErrors.IsNotFound(err) {
			// If the deployment state config map is missing, then it might be either:
			//  - fresh deployment
			//  - existing deployment, but it's a first reconcile on the operator version with the new deployment state
			//  - existing deployment, but for some reason the deployment state config map has been deleted
			// In all cases, the deployment config map will be recreated from the state we're keeping and maintaining in
			// the old place (in annotations, spec.status, config maps) in order to allow for the downgrade of the operator.
			if err := r.migrateToNewDeploymentState(ctx, appDBSpec, omAnnotations); err != nil {
				return err
			}
			if !r.readOnly {
				// This will migrate the deployment state to the new structure and this branch of code won't be executed again.
				// Here we don't use saveAppDBState wrapper, as we don't need to write the legacy state
				if err := r.stateStore.WriteState(ctx, r.deploymentState, log); err != nil {
					return err
				}
			}
		} else {
			return err
		}
	} else {
		r.deploymentState = state
	}

	return nil
}

// initializeMemberClusters main goal is to initialise memberClusterList field with the ordered list of member clusters to iterate over.
//
// When in single-cluster topology it initializes memberClusterList with a dummy "central" cluster
// containing the number of members from appDBSpec.Members field. T
// Thanks to that all code in reconcile loop is always looping over member cluster.

// For multi-cluster topology, this function maintains (updates or creates if doesn't exist yet) -cluster-mapping config map, to preserve
// mapping between clusterName from clusterSpecList and the assigned cluster index.
// For example, when user declares in CR:
//
//		clusterSpecList:
//		  - clusterName: cluster-1
//	     members: 1
//		  - clusterName: cluster-2
//	     members: 2
//		  - clusterName: cluster-3
//	     members: 3
//
// The function will assign the following indexes when first deploying resources:
//   - cluster-1, idx=0, members=1 (no index in map, get first next available index)
//   - cluster-2: idx=1, members=2 (same as above)
//   - cluster-3: idx=2, members=3 (same as above)
//
// Those indexes are crucial to maintain resources in member cluster and have to be preserved for the given cluster name. Cluster indexes are contained in
// statefulset names, process names, etc.
//
// If in the subsequent reconciliations the clusterSpecList is changed, this function guarantees that no matter what, assigned first cluster index will
// allways be preserved.
// For example, the user reorders clusterSpecList, removes cluster-1 and cluster-3 and adds two other cluster in random places:
//
//		clusterSpecList:
//		  - clusterName: cluster-10
//	     members: 10
//		  - clusterName: cluster-2
//	     members: 2
//		  - clusterName: cluster-5
//	     members: 5
//
// initializeMemberClusters will then read existing cluster mapping from config map and create list of member clusters in the following order:
//   - cluster-2, idx=1 as it was saved to map before
//   - cluster-10, idx=3, assigns a new index that is the next available index (0,1,2 are taken)
//   - cluster-5, idx=4, assigns a new index that is the next available index (0,1,2,3 are taken)
//
// On top of that, for all removed member clusters, if they previously contained more than one member (haven't been scaled to zero),
// the function will add them back with preserved indexes and saved previously member counts:
// In the end the function will contain the following list of member clusters to iterate on:
//   - cluster-1, idx=0, members=1 (removed cluster, idx and previous members from map)
//   - cluster-2, idx=1, members=2 (idx from map, members from clusterSpecList)
//   - cluster-3, idx=2, members=3 (removed cluster, idx and previous members from map)
//   - cluster-10, idx=3, members=10 (assigns a new index that is the next available index (0,1,2 are taken))
//   - cluster-5, idx=4, members=5 (assigns a new index that is the next available index (0,1,2,3 are taken))
func (r *AppDBReconcilerHelper) initializeMemberClusters(ctx context.Context, appDBSpec omv1.AppDBSpec, globalMemberClustersMap map[string]client.Client, log *zap.SugaredLogger) error {
	if appDBSpec.IsMultiCluster() {
		if len(globalMemberClustersMap) == 0 {
			return xerrors.Errorf("member clusters have to be initialized for MultiCluster AppDB topology")
		}
		// here we access ClusterSpecList directly, as we have to check what's been defined in yaml
		if len(appDBSpec.ClusterSpecList) == 0 {
			return xerrors.Errorf("for appDBSpec.Topology = MultiCluster, clusterSpecList have to be non empty")
		}

		r.updateMemberClusterMapping(appDBSpec)

		getLastAppliedMemberCountFunc := func(memberClusterName string) int {
			return r.deploymentState.LastAppliedMemberSpec[memberClusterName]
		}

		r.memberClusters = createMemberClusterListFromClusterSpecList(appDBSpec.GetClusterSpecList(), globalMemberClustersMap, log, r.deploymentState.ClusterMapping, getLastAppliedMemberCountFunc, false)

		if !r.readOnly {
			if err := r.saveAppDBState(ctx, appDBSpec, log); err != nil {
				return err
			}
		}
	} else {
		// for SingleCluster member cluster list will contain one member  which will be the central (default) cluster
		r.memberClusters = []multicluster.MemberCluster{multicluster.GetLegacyCentralMemberCluster(appDBSpec.Members, 0, r.centralClient, r.secretClient)}
	}

	log.Debugf("Initialized member cluster list: %+v", util.Transform(r.memberClusters, func(m multicluster.MemberCluster) string {
		return fmt.Sprintf("{Name: %s, Index: %d, Replicas: %d, Active: %t, Healthy: %t}", m.Name, m.Index, m.Replicas, m.Active, m.Healthy)
	}))

	return nil
}

// saveAppDBState is a wrapper method around WriteState, to ensure we keep updating the legacy Config Maps for downgrade
// compatibility
// This will write the legacy state to the cluster even for NEW deployments, created after upgrade of the operator.
// It is not incorrect and doesn't interfere with the logic, but it *could* be confusing for a user
// (this is also the case for OM controller)
func (r *AppDBReconcilerHelper) saveAppDBState(ctx context.Context, spec omv1.AppDBSpec, log *zap.SugaredLogger) error {
	if err := r.stateStore.WriteState(ctx, r.deploymentState, log); err != nil {
		return err
	}
	if err := r.writeLegacyStateConfigMaps(ctx, spec, log); err != nil {
		return err
	}
	return nil
}

// writeLegacyStateConfigMaps converts the DeploymentState to legacy Config Maps and write them to the cluster
// LastAppliedMongoDBVersion is also part of the state, it is handled separately in the controller as it was an annotation
func (r *AppDBReconcilerHelper) writeLegacyStateConfigMaps(ctx context.Context, spec omv1.AppDBSpec, log *zap.SugaredLogger) error {
	// ClusterMapping ConfigMap
	mappingConfigMapData := map[string]string{}
	for k, v := range r.deploymentState.ClusterMapping {
		mappingConfigMapData[k] = fmt.Sprintf("%d", v)
	}
	mappingConfigMap := configmap.Builder().
		SetName(spec.ClusterMappingConfigMapName()).
		SetLabels(spec.GetOwnerLabels()).
		SetOwnerReferences(r.ownerReferences).
		SetNamespace(spec.Namespace).
		SetData(mappingConfigMapData).
		Build()
	if err := configmap.CreateOrUpdate(ctx, r.centralClient, mappingConfigMap); err != nil {
		return xerrors.Errorf("failed to update cluster mapping configmap %s: %w", spec.ClusterMappingConfigMapName(), err)
	}
	log.Debugf("Saving cluster mapping configmap %s: %v", spec.ClusterMappingConfigMapName(), mappingConfigMapData)

	// LastAppliedMemberSpec ConfigMap
	specConfigMapData := map[string]string{}
	for k, v := range r.deploymentState.LastAppliedMemberSpec {
		specConfigMapData[k] = fmt.Sprintf("%d", v)
	}
	specConfigMap := configmap.Builder().
		SetName(spec.LastAppliedMemberSpecConfigMapName()).
		SetLabels(spec.GetOwnerLabels()).
		SetOwnerReferences(r.ownerReferences).
		SetNamespace(spec.Namespace).
		SetData(specConfigMapData).
		Build()
	if err := configmap.CreateOrUpdate(ctx, r.centralClient, specConfigMap); err != nil {
		return xerrors.Errorf("failed to update last applied member spec configmap %s: %w", spec.LastAppliedMemberSpecConfigMapName(), err)
	}
	log.Debugf("Saving last applied member spec configmap %s: %v", spec.LastAppliedMemberSpecConfigMapName(), specConfigMapData)

	return nil
}

func createMemberClusterListFromClusterSpecList(clusterSpecList mdbv1.ClusterSpecList, globalMemberClustersMap map[string]client.Client, log *zap.SugaredLogger, memberClusterMapping map[string]int, getLastAppliedMemberCountFunc func(memberClusterName string) int, legacyMemberCluster bool) []multicluster.MemberCluster {
	var memberClusters []multicluster.MemberCluster
	specClusterMap := map[string]struct{}{}
	for _, clusterSpecItem := range clusterSpecList {
		specClusterMap[clusterSpecItem.ClusterName] = struct{}{}

		var memberClusterKubeClient kubernetesClient.Client
		var memberClusterSecretClient secrets.SecretClient
		memberClusterClient, ok := globalMemberClustersMap[clusterSpecItem.ClusterName]
		if !ok {
			var clusterList []string
			for m := range globalMemberClustersMap {
				clusterList = append(clusterList, m)
			}
			log.Warnf("Member cluster %s specified in clusterSpecList is not found in the list of operator's member clusters: %+v. "+
				"Assuming the cluster is down. It will be ignored from reconciliation but its MongoDB processes will still be maintained in replicaset configuration.", clusterSpecItem.ClusterName, clusterList)
		} else {
			memberClusterKubeClient = kubernetesClient.NewClient(memberClusterClient)
			memberClusterSecretClient = secrets.SecretClient{
				VaultClient: nil, // Vault is not supported yet on multi cluster
				KubeClient:  memberClusterKubeClient,
			}
		}

		memberClusters = append(memberClusters, multicluster.MemberCluster{
			Name:         clusterSpecItem.ClusterName,
			Index:        memberClusterMapping[clusterSpecItem.ClusterName],
			Client:       memberClusterKubeClient,
			SecretClient: memberClusterSecretClient,
			Replicas:     getLastAppliedMemberCountFunc(clusterSpecItem.ClusterName),
			Active:       true,
			Healthy:      memberClusterKubeClient != nil,
			Legacy:       legacyMemberCluster,
		})
	}

	// add previous member clusters with last applied members. This is required for being able to scale down the appdb members one by one.
	for previousMember := range memberClusterMapping {
		// If the previous member is already present in the spec, skip it safely
		if _, ok := specClusterMap[previousMember]; ok {
			continue
		}

		previousMemberReplicas := getLastAppliedMemberCountFunc(previousMember)
		// If the previous member was already scaled down to 0 members, skip it safely
		if previousMemberReplicas == 0 {
			continue
		}

		var memberClusterKubeClient kubernetesClient.Client
		var memberClusterSecretClient secrets.SecretClient
		memberClusterClient, ok := globalMemberClustersMap[previousMember]
		if !ok {
			var clusterList []string
			for m := range globalMemberClustersMap {
				clusterList = append(clusterList, m)
			}
			log.Warnf("Member cluster %s that has to be scaled to 0 replicas is not found in the list of operator's member clusters: %+v. "+
				"Assuming the cluster is down. It will be ignored from reconciliation but it's MongoDB processes will be scaled down to 0 in replicaset configuration.", previousMember, clusterList)
		} else {
			memberClusterKubeClient = kubernetesClient.NewClient(memberClusterClient)
			memberClusterSecretClient = secrets.SecretClient{
				VaultClient: nil, // Vault is not supported yet on multi cluster
				KubeClient:  memberClusterKubeClient,
			}
		}

		memberClusters = append(memberClusters, multicluster.MemberCluster{
			Name:         previousMember,
			Index:        memberClusterMapping[previousMember],
			Client:       memberClusterKubeClient,
			SecretClient: memberClusterSecretClient,
			Replicas:     previousMemberReplicas,
			Active:       false,
			Healthy:      memberClusterKubeClient != nil,
		})
	}
	sort.Slice(memberClusters, func(i, j int) bool {
		return memberClusters[i].Index < memberClusters[j].Index
	})

	return memberClusters
}

func (r *AppDBReconcilerHelper) getLegacyLastAppliedMemberSpec(ctx context.Context, spec omv1.AppDBSpec) (map[string]int, error) {
	// read existing spec
	existingSpec := map[string]int{}
	existingConfigMap := corev1.ConfigMap{}
	err := r.centralClient.Get(ctx, kube.ObjectKey(spec.Namespace, spec.LastAppliedMemberSpecConfigMapName()), &existingConfigMap)
	if err != nil {
		return nil, xerrors.Errorf("failed to read last applied member spec config map %s: %w", spec.LastAppliedMemberSpecConfigMapName(), err)
	} else {
		for clusterName, replicasStr := range existingConfigMap.Data {
			replicas, err := strconv.Atoi(replicasStr)
			if err != nil {
				return nil, xerrors.Errorf("failed to read last applied member spec from config map %s (%+v): %w", spec.LastAppliedMemberSpecConfigMapName(), existingConfigMap.Data, err)
			}
			existingSpec[clusterName] = replicas
		}
	}

	return existingSpec, nil
}

// getLegacyMemberClusterMapping is reading the cluster mapping from the old config map where it has been stored before introducing the deployment state config map.
func getLegacyMemberClusterMapping(ctx context.Context, namespace string, configMapName string, centralClient kubernetesClient.Client) (map[string]int, error) {
	// read existing config map
	existingMapping := map[string]int{}
	existingConfigMap, err := centralClient.GetConfigMap(ctx, types.NamespacedName{Name: configMapName, Namespace: namespace})
	if err != nil {
		return nil, xerrors.Errorf("failed to read cluster mapping config map %s: %w", configMapName, err)
	} else {
		for clusterName, indexStr := range existingConfigMap.Data {
			index, err := strconv.Atoi(indexStr)
			if err != nil {
				return nil, xerrors.Errorf("failed to read cluster mapping indexes from config map %s (%+v): %w", configMapName, existingConfigMap.Data, err)
			}
			existingMapping[clusterName] = index
		}
	}

	return existingMapping, nil
}

// updateMemberClusterMapping returns a map of member cluster name -> cluster index.
// Mapping is preserved in spec.ClusterMappingConfigMapName() config map. Config map is created if not exists.
// Subsequent executions will merge, update and store mappings from config map and from clusterSpecList and save back to config map.
func (r *AppDBReconcilerHelper) updateMemberClusterMapping(spec omv1.AppDBSpec) {
	if !spec.IsMultiCluster() {
		return
	}

	r.deploymentState.ClusterMapping = multicluster.AssignIndexesForMemberClusterNames(r.deploymentState.ClusterMapping, util.Transform(spec.GetClusterSpecList(), func(clusterSpecItem mdbv1.ClusterSpecItem) string {
		return clusterSpecItem.ClusterName
	}))
}

// shouldReconcileAppDB returns a boolean indicating whether or not the reconciliation for this set of processes should occur.
func (r *ReconcileAppDbReplicaSet) shouldReconcileAppDB(ctx context.Context, opsManager *omv1.MongoDBOpsManager, log *zap.SugaredLogger) (bool, error) {
	memberCluster := r.helper.getMemberCluster(r.helper.getNameOfFirstMemberCluster())
	currentAc, err := automationconfig.ReadFromSecret(ctx, memberCluster.Client, types.NamespacedName{
		Namespace: opsManager.GetNamespace(),
		Name:      opsManager.Spec.AppDB.AutomationConfigSecretName(),
	})
	if err != nil {
		return false, xerrors.Errorf("error reading AppDB Automation Config: %w", err)
	}

	// there is no automation config yet,0 we can safely reconcile.
	if currentAc.Processes == nil {
		return true, nil
	}

	desiredAc, err := r.buildAppDbAutomationConfig(ctx, opsManager, nil, UnusedPrometheusConfiguration, memberCluster.Name, nil, log)
	if err != nil {
		return false, xerrors.Errorf("error building AppDB Automation Config: %w", err)
	}

	currentProcessesAreDisabled := false
	for _, p := range currentAc.Processes {
		if p.Disabled {
			currentProcessesAreDisabled = true
			break
		}
	}

	desiredProcessesAreDisabled := false
	for _, p := range desiredAc.Processes {
		if p.Disabled {
			desiredProcessesAreDisabled = true
			break
		}
	}

	// skip the reconciliation as there are disabled processes, and we are not attempting to re-enable them.
	if currentProcessesAreDisabled && desiredProcessesAreDisabled {
		return false, nil
	}

	return true, nil
}

// ensureAppDBStatefulSetOwnership arbitrates ownership of every member-cluster AppDB StatefulSet at the start of reconcile:
//   - absent: nothing to arbitrate in that cluster
//   - this OM's owner label: proceed
//   - a MongoDB/MongoDBMultiCluster owner label: if the owning CR still exists, request reverse migration via
//     util.AppDBReverseMigrationReadyAnnotation and wait for the release; if it is gone, the StatefulSet is
//     orphaned and reclaimed immediately
//   - a foreign Ops Manager owner label: impossible by name derivation (the StatefulSet name embeds this
//     Ops Manager's name), so it is stale metadata overwritten at reclaim
//   - ownerless: reclaim - merge this OM's owner labels, write its ownerReference, reclaim the AppDB secrets
func (r *ReconcileAppDbReplicaSet) ensureAppDBStatefulSetOwnership(ctx context.Context, opsManager *omv1.MongoDBOpsManager, log *zap.SugaredLogger) workflow.Status {
	existingStatefulsets, err := r.getExistingAppDBStatefulsets(ctx, opsManager)
	if err != nil {
		return workflow.Failed(err)
	}

	// If this is fresh start, there is no existing StatefulSet in any of the member clusters, we can skip the ownership check and proceed with reconciliation.
	if len(existingStatefulsets) == 0 {
		return workflow.OK()
	}

	pendingStatefulsets, err := r.tryReclaimAppDBStatefulsets(ctx, opsManager, log, existingStatefulsets)
	if err != nil {
		return workflow.Failed(err)
	}

	for _, memberCluster := range r.helper.GetHealthyMemberClusters() {
		if sts, ok := pendingStatefulsets[memberCluster.Name]; ok {
			return workflow.Pending("waiting for MongoDB controller to release AppDB StatefulSet %s in member cluster %s", sts.GetName(), memberCluster.Name)
		}
	}

	if err := r.reclaimAppDBSecrets(ctx, opsManager, log); err != nil {
		return workflow.Failed(err)
	}

	return workflow.OK()
}

func (r *ReconcileAppDbReplicaSet) getExistingAppDBStatefulsets(ctx context.Context, opsManager *omv1.MongoDBOpsManager) (map[string]*appsv1.StatefulSet, error) {
	existingStatefulsets := make(map[string]*appsv1.StatefulSet)
	for _, memberCluster := range r.helper.GetHealthyMemberClusters() {
		if memberCluster.Client == nil {
			return nil, xerrors.Errorf("member cluster %s client is not available", memberCluster.Name)
		}

		stsName := opsManager.Spec.AppDB.NameForCluster(memberCluster.Index)
		sts := appsv1.StatefulSet{}
		if err := memberCluster.Client.Get(ctx, kube.ObjectKey(opsManager.Namespace, stsName), &sts); err != nil {
			if apiErrors.IsNotFound(err) {
				continue
			}

			return nil, xerrors.Errorf("failed to fetch StatefulSet %s in member cluster %s during ownership check: %w", stsName, memberCluster.Name, err)
		}

		existingStatefulsets[memberCluster.Name] = &sts
	}

	return existingStatefulsets, nil
}

func (r *ReconcileAppDbReplicaSet) tryReclaimAppDBStatefulsets(ctx context.Context, opsManager *omv1.MongoDBOpsManager, log *zap.SugaredLogger, existingStatefulsets map[string]*appsv1.StatefulSet) (map[string]*appsv1.StatefulSet, error) {
	pendingStatefulsets := make(map[string]*appsv1.StatefulSet)
	for _, memberCluster := range r.helper.GetHealthyMemberClusters() {
		sts, exists := existingStatefulsets[memberCluster.Name]
		if !exists {
			log.Debugf("No existing StatefulSet found in member cluster %s, skipping ownership check", memberCluster.Name)
			continue
		}

		ownershipLabels := util.GetOwnershipLabels(sts.Labels)
		// backfills label for legacy StatefulSets that used the OwnerReference for handover
		if len(ownershipLabels) == 0 && statefulset.IsOwnedBy(sts, opsManager) {
			ownershipLabels[util.MongoDBOpsManagerResourceOwnerLabel] = opsManager.GetName()
		}

		// if the StatefulSet is already owned by this Ops Manager, we can skip it and proceed with reconciliation.
		if ownershipLabels[util.MongoDBOpsManagerResourceOwnerLabel] == opsManager.GetName() {
			log.Debugf("StatefulSet %s in member cluster %s is already owned by this Ops Manager, skipping ownership check", sts.GetName(), memberCluster.Name)
			continue
		}

		ownerExists, err := r.appDBStatefulSetOwnerExists(ctx, opsManager, ownershipLabels)
		if err != nil {
			return nil, xerrors.Errorf("failed to check StatefulSet %s ownership in member cluster %s: %w", sts.GetName(), memberCluster.Name, err)
		}

		if ownerExists {
			// if the other owner still exists, we have to request a reverse migration and wait for it to be released.
			if err := r.requestAppDBReverseMigration(ctx, memberCluster.Client, sts); err != nil {
				return nil, xerrors.Errorf("failed to request reverse migration for StatefulSet %s in member cluster %s: %w", sts.GetName(), memberCluster.Name, err)
			}

			log.Infof("StatefulSet %s in member cluster %s is owned by another AppDB controller, waiting for it to be released", sts.GetName(), memberCluster.Name)
			pendingStatefulsets[memberCluster.Name] = sts
		} else {
			// if the other owner does not exist, we can reclaim the StatefulSet and proceed with reconciliation.
			if err := r.reclaimAppDBStatefulset(ctx, memberCluster.Client, opsManager, sts); err != nil {
				return nil, xerrors.Errorf("failed to reclaim StatefulSet %s in member cluster %s: %w", sts.GetName(), memberCluster.Name, err)
			}
			log.Infof("StatefulSet %s in member cluster %s has been reclaimed by this Ops Manager", sts.GetName(), memberCluster.Name)
		}
	}

	return pendingStatefulsets, nil
}

func (r *ReconcileAppDbReplicaSet) appDBStatefulSetOwnerExists(ctx context.Context, opsManager *omv1.MongoDBOpsManager, ownershipLabels map[string]string) (bool, error) {
	// The object key is the same for both MongoDB and MongoDBMultiCluster, as the name is the same as the OpsManager's AppDBName.
	externalAppDBObjectKey := kube.ObjectKey(opsManager.Namespace, opsManager.AppDBName())

	if _, ok := ownershipLabels[util.MongoDBResourceOwnerLabel]; ok {
		if err := r.client.Get(ctx, externalAppDBObjectKey, &mdbv1.MongoDB{}); err != nil {
			if apiErrors.IsNotFound(err) {
				return false, nil
			}
			return false, err
		}

		return true, nil
	}

	if _, ok := ownershipLabels[util.MongoDBMultiClusterResourceOwnerLabel]; ok {
		if err := r.client.Get(ctx, externalAppDBObjectKey, &mdbmultiv1.MongoDBMultiCluster{}); err != nil {
			if apiErrors.IsNotFound(err) {
				return false, nil
			}
			return false, err
		}

		return true, nil
	}

	return false, nil
}

func (r *ReconcileAppDbReplicaSet) requestAppDBReverseMigration(ctx context.Context, memberClient client.Client, sts *appsv1.StatefulSet) error {
	if sts.Annotations[util.AppDBReverseMigrationReadyAnnotation] == trueString && sts.Annotations[util.AppDBMigrationReadyAnnotation] != trueString {
		return nil
	}

	if sts.Annotations == nil {
		sts.Annotations = map[string]string{}
	}
	sts.Annotations[util.AppDBReverseMigrationReadyAnnotation] = trueString
	delete(sts.Annotations, util.AppDBMigrationReadyAnnotation)
	if err := memberClient.Update(ctx, sts); err != nil {
		return xerrors.Errorf("failed to request StatefulSet release: %w", err)
	}

	return nil
}

func (r *ReconcileAppDbReplicaSet) reclaimAppDBStatefulset(ctx context.Context, memberClient client.Client, opsManager *omv1.MongoDBOpsManager, sts *appsv1.StatefulSet) error {
	sts.Labels = merge.StringToStringMap(sts.Labels, opsManager.GetOwnerLabels())
	sts.OwnerReferences = opsManager.AppDBOwnerReferenceForMemberCluster()
	delete(sts.Annotations, util.AppDBMigrationReadyAnnotation)
	delete(sts.Annotations, util.AppDBReverseMigrationReadyAnnotation)
	delete(sts.Labels, util.MongoDBResourceOwnerLabel)
	delete(sts.Labels, util.MongoDBMultiClusterResourceOwnerLabel)
	if err := memberClient.Update(ctx, sts); err != nil {
		return xerrors.Errorf("failed to reclaim StatefulSet %s: %w", sts.GetName(), err)
	}

	return nil
}

// reclaimAppDBSecrets transfers the shared handover secrets (password, keyfile) to this OM's
// ownership at adoption, so the eventual post-handover deletion of the MongoDB CR doesn't
// garbage-collect secrets the running internal AppDB depends on
func (r *ReconcileAppDbReplicaSet) reclaimAppDBSecrets(ctx context.Context, opsManager *omv1.MongoDBOpsManager, log *zap.SugaredLogger) error {
	secretNamesToReclaim := []string{
		omv1.OpsManagerUserPasswordSecretName(opsManager.Spec.AppDB.Name()),
		opsManager.Spec.AppDB.GetAgentKeyfileSecretNamespacedName().Name,
	}

	for _, secretName := range secretNamesToReclaim {
		if err := r.reclaimAppDBSecret(ctx, opsManager, log, secretName); err != nil {
			return xerrors.Errorf("failed to reclaim secret %s: %w", secretName, err)
		}
	}

	return nil
}

func (r *ReconcileAppDbReplicaSet) reclaimAppDBSecret(ctx context.Context, opsManager *omv1.MongoDBOpsManager, log *zap.SugaredLogger, name string) error {
	secretToReclaim := corev1.Secret{}
	if err := r.client.Get(ctx, kube.ObjectKey(opsManager.Namespace, name), &secretToReclaim); err != nil {
		if apiErrors.IsNotFound(err) {
			return nil
		}

		return xerrors.Errorf("failed to fetch secret %s while reclaiming its ownership: %w", name, err)
	}

	ownerReference := kube.BaseOwnerReference(opsManager)
	if len(secretToReclaim.OwnerReferences) == 1 && secretToReclaim.OwnerReferences[0].UID == ownerReference[0].UID {
		return nil
	}

	secretToReclaim.OwnerReferences = ownerReference
	if err := r.client.Update(ctx, &secretToReclaim); err != nil {
		return xerrors.Errorf("failed to update secret %s: %w", name, err)
	}
	log.Infof("Secret %s ownership reclaimed by Ops Manager %s", name, opsManager.GetName())

	return nil
}

// ReconcileAppDB deploys the "headless" agent, and wait until it reaches the goal state
//
// Warning: this reconciler does not guarantee that AutomationConfig is pushed before
// other actions (e.g. the StatefulSet spec) take effect. Do not assume publish ordering
// here unless you've explicitly verified it (see e.g. publishAutomationConfigFirst).
//
// If a change you're adding here relies on AutomationConfig being pushed first to be
// safe, it must also be rejected during AppDB forward migration: during that window
// the AppDB pods run headless agents that never poll Ops Manager, so this operator
// cannot ensure AutomationConfig is actually pushed first. Add the corresponding guard
// to validateAppDBForwardMigration (mongodbreplicaset_controller.go) so the migration
// window rejects the change too - otherwise it can silently create an unsafe mixed
// population of pods mid-rollout.
func (r *ReconcileAppDbReplicaSet) ReconcileAppDB(ctx context.Context, opsManager *omv1.MongoDBOpsManager) (res reconcile.Result, e error) {
	rs := opsManager.Spec.AppDB
	log := zap.S().With("ReplicaSet (AppDB)", kube.ObjectKey(opsManager.Namespace, rs.Name()))

	appDbStatusOption := status.NewOMPartOption(status.AppDb)
	omStatusOption := status.NewOMPartOption(status.OpsManager)

	log.Info("AppDB ReplicaSet.Reconcile")
	log.Infow("ReplicaSet.Spec", "spec", rs)
	log.Infow("ReplicaSet.Status", "status", opsManager.Status.AppDbStatus)

	if warning := architectures.ContainerImageTypeAnnotationWarning(opsManager.GetAnnotations()); warning != "" {
		log.Warn(warning)
		opsManager.AddAppDBWarningIfNotExists(status.Warning(warning))
	}

	// Ops Manager must own the AppDB StatefulSet before touching anything: a StatefulSet
	// still owned by a MongoDB CR (reverse migration) is asked to be released and waited for.
	appDBStatefulsetOwnershipStatus := r.ensureAppDBStatefulSetOwnership(ctx, opsManager, log)
	if !appDBStatefulsetOwnershipStatus.IsOK() {
		return r.updateStatus(ctx, opsManager, appDBStatefulsetOwnershipStatus, log, appDbStatusOption)
	}

	if err := r.ensureResourcesForArchitectureChange(ctx, opsManager); err != nil {
		return r.updateStatus(ctx, opsManager, workflow.Failed(xerrors.Errorf("Error ensuring resources for upgrade from 1 to 3 container AppDB: %w", err)), log, appDbStatusOption)
	}

	opsManagerUserPassword, err := r.ensureAppDbPassword(ctx, opsManager, log)
	if err != nil {
		return r.updateStatus(ctx, opsManager, workflow.Failed(xerrors.Errorf("Error ensuring Ops Manager user password: %w", err)), log, appDbStatusOption)
	}

	// We cannot allow removing cluster specification if the cluster is not scaled down to zero.
	// For example: we have 3 members in a cluster, and we try to remove the entire cluster spec. The operator is scaling members down one by one.
	// We could remove one member successfully, but recreate other members with default configuration, rather the one that was used before.
	// Removing cluster spec would remove all non-default cluster configuration i.e. priority, persistence, etc. and that can lead to unexpected issues.
	if err := r.blockNonEmptyClusterSpecItemRemoval(*rs); err != nil {
		return r.updateStatus(ctx, opsManager, workflow.Failed(err), log)
	}

	// if any of the processes have been marked as disabled, we don't reconcile the AppDB.
	// This could be the case if we want to disable a process to perform a manual backup of the AppDB.
	shouldReconcile, err := r.shouldReconcileAppDB(ctx, opsManager, log)
	if err != nil {
		return r.updateStatus(ctx, opsManager, workflow.Failed(xerrors.Errorf("Error determining AppDB reconciliation state: %w", err)), log, appDbStatusOption)
	}
	if !shouldReconcile {
		log.Info("Skipping reconciliation for AppDB because at least one of the processes has been disabled. To reconcile the AppDB all process need to be enabled in automation config")
		return r.updateStatus(ctx, opsManager, workflow.OK(), log, appDbStatusOption)
	}

	var appdbSecretPath string
	if r.VaultClient != nil {
		appdbSecretPath = r.VaultClient.AppDBSecretPath()
	}

	agentCertSecretName := opsManager.Spec.AppDB.GetSecurity().AgentClientCertificateSecretName(opsManager.Spec.AppDB.GetName())
	_, agentCertPath := r.agentCertHashAndPath(ctx, log, opsManager.Namespace, agentCertSecretName, appdbSecretPath)

	podVars, err := r.tryConfigureMonitoringInOpsManager(ctx, opsManager, opsManagerUserPassword, agentCertPath, log)
	// it's possible that Ops Manager will not be available when we attempt to configure AppDB monitoring
	// in Ops Manager. This is not a blocker to continue with the rest of the reconciliation.
	if err != nil {
		log.Errorf("Unable to configure monitoring of AppDB: %s, configuration will be attempted next reconciliation.", err)

		if podVars.ProjectID != "" {
			// when there is an error, but projectID is configured, then that means OM has been configured before but might be down
			// in that case, we need to ensure that all member clusters have all the secrets to be mounted properly
			// newly added member clusters will not contain them otherwise until OM is recreated and running
			if err := r.ensureProjectIDConfigMap(ctx, opsManager, podVars.ProjectID); err != nil {
				// we ignore the error here and let reconciler continue
				log.Warnf("ignoring ensureProjectIDConfigMap error: %v", err)
			}
			// OM connection is passed as nil as it's used only for generating agent api key. Here we have it already
			if _, err := r.ensureAppDbAgentApiKey(ctx, opsManager, nil, podVars.ProjectID, log); err != nil {
				// we ignore the error here and let reconciler continue
				log.Warnf("ignoring ensureAppDbAgentApiKey error: %v", err)
			}
		}

		// A 401 is reflected in the "OPSMANAGER" status, but must not stop the AppDB reconciliation: after an AppDB password
		// change Ops Manager returns 401 until it is rolled with the new password, and that rollout only happens if
		// the AppDB first receives the new password.
		if strings.Contains(err.Error(), "401 (Unauthorized)") {
			failed := workflow.Failed(xerrors.Errorf("The admin-key secret might be corrupted: %w", err))
			if _, statusErr := r.updateStatus(ctx, opsManager, failed, log, omStatusOption); statusErr != nil {
				log.Warnf("ignoring error updating Ops Manager status: %v", statusErr)
			}
		}
	}

	appdbOpts := construct.AppDBStatefulSetOptions{
		InitAppDBImage:       images.ContainerImage(r.imageUrls, util.InitDatabaseImageUrlEnv, r.initDatabaseVersion),
		MongodbImage:         images.GetOfficialImage(r.imageUrls, opsManager.Spec.AppDB.Version, opsManager.GetAnnotations(), r.defaultArchitecture, r.defaultImageType),
		CustomAgentURL:       r.customAgentURL,
		MongodbProxyImage:    r.mongodbProxyImage,
		MongodbReporterImage: r.imageUrls[util.MongodbReporterImageEnv],
		ImagePullPolicy:      r.imagePullPolicy,
	}
	if architectures.IsRunningStaticArchitecture(opsManager.Annotations, r.defaultArchitecture) {
		if !rs.PodSpec.IsAgentImageOverridden() {
			// Because OM is not available when starting AppDB, we read the version from the mapping
			// We plan to change this in the future, but for the sake of simplicity we leave it that way for the moment
			// It avoids unnecessary reconciles, race conditions...
			agentVersion, err := r.getAgentVersion(ctx, nil, opsManager.Spec.Version, true, log)
			if err != nil {
				log.Errorf("Impossible to get agent version, please override the agent image by providing a pod template")
				return r.updateStatus(ctx, opsManager, workflow.Failed(xerrors.Errorf("Failed to get agent version: %w. Please use spec.statefulSet to supply proper Agent version", err)), log)
			}
			appdbOpts.AgentImage = images.ContainerImage(r.imageUrls, util.AgentImageUrlEnv, agentVersion)
		}
	} else {
		// AgentImageEnv contains the full container image uri e.g. quay.io/mongodb/mongodb-agent:107.0.0.8502-1
		// In non-static containers we don't ask OM for the correct version, therefore we just rely on the provided
		// environment variable.
		appdbOpts.AgentImage = r.imageUrls[util.AgentImageEnv]
	}

	workflowStatus := r.ensureTLSSecretAndCreatePEMIfNeeded(ctx, opsManager, log)
	if !workflowStatus.IsOK() {
		return r.updateStatus(ctx, opsManager, workflowStatus, log, appDbStatusOption)
	}

	if workflowStatus := r.replicateTLSCAConfigMap(ctx, opsManager, log); !workflowStatus.IsOK() {
		return r.updateStatus(ctx, opsManager, workflowStatus, log, appDbStatusOption)
	}

	if workflowStatus := r.replicateSSLMMSCAConfigMap(ctx, opsManager, &podVars, log); !workflowStatus.IsOK() {
		return r.updateStatus(ctx, opsManager, workflowStatus, log, appDbStatusOption)
	}

	tlsSecretName := opsManager.Spec.AppDB.GetSecurity().MemberCertificateSecretName(opsManager.Spec.AppDB.Name())
	certHash := enterprisepem.ReadHashFromSecret(ctx, r.SecretClient, opsManager.Namespace, tlsSecretName, appdbSecretPath, log)

	appdbOpts.CertHash = certHash

	var vaultConfig vault.VaultConfiguration
	if r.VaultClient != nil {
		vaultConfig = r.VaultClient.VaultConfig
	}
	appdbOpts.VaultConfig = vaultConfig

	prometheusCertHash, err := certs.EnsureTLSCertsForPrometheus(ctx, r.SecretClient, opsManager.GetNamespace(), opsManager.Spec.AppDB.Prometheus, certs.AppDB, log)
	if err != nil {
		// Do not fail on errors generating certs for Prometheus
		log.Errorf("can't create a PEM-Format Secret for Prometheus certificates: %s", err)
	}
	appdbOpts.PrometheusTLSCertHash = prometheusCertHash

	opsManagerCABundleHash, err := r.managedOpsManagerCABundleHash(ctx, opsManager, &podVars)
	if err != nil {
		return r.updateStatus(ctx, opsManager, workflow.Failed(err), log, appDbStatusOption)
	}
	appdbOpts.OpsManagerCABundleHash = opsManagerCABundleHash

	appDBCABundleHash, err := r.managedAppDBCABundleHash(ctx, opsManager)
	if err != nil {
		return r.updateStatus(ctx, opsManager, workflow.Failed(err), log, appDbStatusOption)
	}
	if !opsManager.Spec.AppDB.IsMultiCluster() {
		appdbOpts.ManagedServerCABundleHash = appDBCABundleHash
	}

	allStatefulSetsExistAndValid, err := r.allStatefulSetsExistsInValidState(ctx, opsManager, log)
	if err != nil {
		return r.updateStatus(ctx, opsManager, workflow.Failed(xerrors.Errorf("failed to check the state of all stateful sets: %w", err)), log, appDbStatusOption)
	}

	publishAutomationConfigFirst, managedCABundleChange, err := r.publishAutomationConfigFirst(ctx, opsManager, allStatefulSetsExistAndValid, appdbOpts, log)
	if err != nil {
		return r.updateStatus(ctx, opsManager, workflow.Failed(err), log, appDbStatusOption)
	}

	updateAutomationConfig := func(waitForGoalState bool) workflow.Status {
		return r.deployAutomationConfigAndWaitForAgentsReachGoalState(ctx, log, opsManager, &podVars, allStatefulSetsExistAndValid, waitForGoalState, appdbOpts)
	}
	reconcileStatefulSets := func() workflow.Status {
		return r.deployStatefulSet(ctx, opsManager, log, podVars, appdbOpts)
	}

	workflowStatus = reconcileDatabaseRollout(publishAutomationConfigFirst, managedCABundleChange, updateAutomationConfig, reconcileStatefulSets)
	if workflowStatus.IsOK() && r.usesHeadlessRestarts(opsManager) {
		workflowStatus = r.reconcileAppDBRestarts(ctx, opsManager, &podVars, appdbOpts, log)
	}

	if !workflowStatus.IsOK() {
		return r.updateStatus(ctx, opsManager, workflowStatus, log, appDbStatusOption)
	}

	// We keep updating annotations for backward compatibility (e.g operator downgrade), so we write the
	// lastAppliedMongoDBVersion both in the state and in annotations below
	// here it doesn't matter for which cluster we'll generate the name - only AppDB's MongoDB version is used there, which is the same in all clusters
	versionedImplForMemberCluster := opsManager.GetVersionedImplForMemberCluster(r.helper.getMemberClusterIndex(r.helper.getNameOfFirstMemberCluster()))
	log.Debugf("Storing LastAppliedMongoDBVersion %s in annotations and deployment state", versionedImplForMemberCluster.GetMongoDBVersionForAnnotation())
	r.helper.deploymentState.LastAppliedMongoDBVersion = versionedImplForMemberCluster.GetMongoDBVersionForAnnotation()
	if err := annotations.UpdateLastAppliedMongoDBVersion(ctx, versionedImplForMemberCluster, r.helper.centralClient); err != nil {
		return r.updateStatus(ctx, opsManager, workflow.Failed(xerrors.Errorf("Could not save current state as an annotation: %w", err)), log, omStatusOption)
	}

	appDBScalers := []interfaces.MultiClusterReplicaSetScaler{}
	achievedDesiredScaling := true
	for _, member := range r.helper.getAllMemberClusters() {
		scaler := scalers.GetAppDBScaler(opsManager, member.Name, r.helper.getMemberClusterIndex(member.Name), r.helper.memberClusters)
		appDBScalers = append(appDBScalers, scaler)
		replicasThisReconcile := scale.ReplicasThisReconciliation(scaler)
		specReplicas := opsManager.Spec.AppDB.GetMemberClusterSpecByName(member.Name).Members
		if opsManager.Spec.AppDB.IsMultiCluster() && replicasThisReconcile != specReplicas {
			achievedDesiredScaling = false
		}
		log.Debugf("Scaling status for memberCluster: %s, replicasThisReconcile=%d, specReplicas=%d, achievedDesiredScaling=%t", member.Name, replicasThisReconcile, specReplicas, achievedDesiredScaling)
	}

	if err := r.helper.saveAppDBState(ctx, *opsManager.Spec.AppDB, log); err != nil {
		return r.updateStatus(ctx, opsManager, workflow.Failed(xerrors.Errorf("Could not save deployment state: %w", err)), log, omStatusOption)
	}

	if podVars.ProjectID == "" {
		// this doesn't requeue the reconciliation immediately, the calling OM controller
		// requeues after Ops Manager has been fully configured.
		log.Infof("Requeuing reconciliation to configure Monitoring in Ops Manager.")

		return r.updateStatus(ctx, opsManager, workflow.Pending("Enabling monitoring").Requeue(), log, appDbStatusOption, status.AppDBMemberOptions(appDBScalers...))
	}

	// We need to check for status compared to the spec because the scaler will report desired replicas to be different than what's present in the spec when the
	// reconciler is not handling that specific cluster.
	rsScalers := []scale.ReplicaSetScaler{}
	for _, scaler := range appDBScalers {
		rsScaler := scaler.(scale.ReplicaSetScaler)
		rsScalers = append(rsScalers, rsScaler)
	}

	if !achievedDesiredScaling || scale.AnyAreStillScaling(rsScalers...) {
		return r.updateStatus(ctx, opsManager, workflow.Pending("Continuing scaling operation on AppDB %d", 1), log, appDbStatusOption, status.AppDBMemberOptions(appDBScalers...))
	}

	// set the annotation to AppDB that forced reconfigure is performed to indicate to customers
	if opsManager.Annotations == nil {
		opsManager.Annotations = map[string]string{}
	}

	if val, ok := opsManager.Annotations[ForceReconfigureAnnotation]; ok && val == trueString {
		annotationsToAdd := map[string]string{ForcedReconfigureAlreadyPerformedAnnotation: timeutil.Now()}

		err := annotations.SetAnnotations(ctx, opsManager, annotationsToAdd, r.client)
		if err != nil {
			return r.updateStatus(ctx, opsManager, workflow.Failed(xerrors.Errorf("Failed to save force reconfigure annotation err: %s", err)), log, omStatusOption)
		}
	}

	log.Infof("Finished reconciliation for AppDB ReplicaSet!")

	return r.updateStatus(ctx, opsManager, workflow.OK(), log, appDbStatusOption, status.AppDBMemberOptions(appDBScalers...), status.NewPVCsStatusOptionEmptyStatus())
}

// GetAppDBConfig returns the connection string to the AppDB and the TLS configuration.
// It assumes ReconcileAppDB has already been called and the password secret exists.
func (r *ReconcileAppDbReplicaSet) GetAppDBConfig(ctx context.Context, opsManager *omv1.MongoDBOpsManager, log *zap.SugaredLogger) (*AppDBConfig, error) {
	password, err := r.readAppDbPassword(ctx, opsManager, log)
	if err != nil {
		return nil, xerrors.Errorf("Error getting AppDB password: %w", err)
	}
	connectionString := buildMongoConnectionUrl(opsManager, password, r.getCurrentStatefulsetHostnames(opsManager))

	caBundleHash, err := r.managedAppDBCABundleHash(ctx, opsManager)
	if err != nil {
		return nil, err
	}

	return &AppDBConfig{
		IsTLSEnabled:     opsManager.Spec.AppDB.GetSecurity().IsTLSEnabled(),
		CAConfigMapName:  opsManager.Spec.AppDB.GetCAConfigMapName(),
		ConnectionString: connectionString,
		CABundleHash:     caBundleHash,
	}, nil
}

// buildMongoConnectionUrl returns a connection URL to the appdb.
//
// Note, that it overrides the default authMechanism (which internally depends
// on the mongodb version).
func buildMongoConnectionUrl(opsManager *omv1.MongoDBOpsManager, password string, multiClusterHostnames []string) string {
	return opsManager.Spec.AppDB.BuildConnectionURL(
		util.OpsManagerMongoDBUserName,
		password,
		connectionstring.SchemeMongoDB,
		map[string]string{"authMechanism": "SCRAM-SHA-256"},
		multiClusterHostnames)
}

func (r *ReconcileAppDbReplicaSet) blockNonEmptyClusterSpecItemRemoval(appDBSpec omv1.AppDBSpec) error {
	for _, memberCluster := range r.helper.memberClusters {
		searchFunc := func(item mdbv1.ClusterSpecItem) bool {
			return item.ClusterName == memberCluster.Name
		}

		if !slices.ContainsFunc(appDBSpec.GetClusterSpecList(), searchFunc) && memberCluster.Replicas > 0 {
			return xerrors.Errorf("Cannot remove member cluster %s with non-zero members count. Please scale down members to zero first", memberCluster.Name)
		}
	}

	return nil
}

func (r *AppDBReconcilerHelper) getNameOfFirstMemberCluster() string {
	firstMemberClusterName := ""
	for _, memberCluster := range r.GetHealthyMemberClusters() {
		if memberCluster.Active {
			firstMemberClusterName = memberCluster.Name
			break
		}
	}
	return firstMemberClusterName
}

func (r *ReconcileAppDbReplicaSet) deployAutomationConfigAndWaitForAgentsReachGoalState(ctx context.Context, log *zap.SugaredLogger, opsManager *omv1.MongoDBOpsManager, podVars *env.PodEnvVars, allStatefulSetsExist bool, waitForGoalState bool, appdbOpts construct.AppDBStatefulSetOptions) workflow.Status {
	configVersion, workflowStatus := r.deployAutomationConfigOnHealthyClusters(ctx, log, opsManager, podVars, appdbOpts)
	if !workflowStatus.IsOK() {
		return workflowStatus
	}
	if !waitForGoalState || !allStatefulSetsExist {
		log.Infof("Skipping waiting for all agents to reach the goal state because not all stateful sets are created yet or the rollout is pending.")
		return workflow.OK()
	}
	if r.usesHeadlessRestarts(opsManager) {
		parked, err := r.anyAppDBAgentParked(ctx, opsManager, configVersion)
		if err != nil {
			return workflow.Failed(err)
		}
		if parked {
			log.Info("Skipping waiting for the goal state: an agent waits for its pod to be replaced")
			return workflow.OK()
		}
	}
	// We have to separate automation config deployment from agent goal checks.
	// Waiting for agents' goal state without updating config in other clusters could end up with a deadlock situation.
	return r.allAgentsReachedGoalState(ctx, opsManager, configVersion, log)
}

func (r *ReconcileAppDbReplicaSet) deployAutomationConfigOnHealthyClusters(ctx context.Context, log *zap.SugaredLogger, opsManager *omv1.MongoDBOpsManager, podVars *env.PodEnvVars, appdbOpts construct.AppDBStatefulSetOptions) (int, workflow.Status) {
	var desiredInfraRevisions map[string]string
	if r.usesHeadlessRestarts(opsManager) {
		revisions, err := r.appDBDesiredInfraRevisions(ctx, opsManager)
		if err != nil {
			return 0, workflow.Failed(err)
		}
		desiredInfraRevisions = revisions
	}
	configVersions := map[int]struct{}{}
	for _, memberCluster := range r.helper.GetHealthyMemberClusters() {
		if configVersion, workflowStatus := r.deployAutomationConfig(ctx, opsManager, podVars, appdbOpts.PrometheusTLSCertHash, memberCluster, desiredInfraRevisions, log); !workflowStatus.IsOK() {
			return 0, workflowStatus
		} else {
			log.Infof("Deployed Automation Config version: %d in cluster: %s", configVersion, memberCluster.Name)
			configVersions[configVersion] = struct{}{}
		}
	}

	if len(configVersions) > 1 {
		// automation config versions have diverged on different clusters, we need to align them.
		// they potentially can diverge, because the version is determined at the time when the secret is published.
		// We create ac with our builder and increment version, but then the config is compared with the one read from secret
		// if they are equal (ignoring version), then the version from the secret is chosen.
		// TODO CLOUDP-179139
		return 0, workflow.Failed(xerrors.Errorf("Automation config versions have diverged: %+v", configVersions))
	}

	// at this point there is exactly one "configVersion", so we just return it
	for configVersion := range configVersions {
		return configVersion, workflow.OK()
	}

	// shouldn't happen because we should always have at least one member cluster
	return 0, workflow.Failed(xerrors.Errorf("Failed to deploy automation configs"))
}

func getAppDBPodService(appdb omv1.AppDBSpec, clusterNum int, podNum int) corev1.Service {
	svcLabels := map[string]string{
		appsv1.StatefulSetPodNameLabel: appdb.GetPodName(clusterNum, podNum),
		util.OperatorLabelName:         util.OperatorLabelValue,
	}
	svcLabels = merge.StringToStringMap(svcLabels, appdb.GetOwnerLabels())

	labelSelectors := map[string]string{
		appsv1.StatefulSetPodNameLabel: appdb.GetPodName(clusterNum, podNum),
		util.OperatorLabelName:         util.OperatorLabelValue,
	}
	additionalConfig := appdb.GetAdditionalMongodConfig()
	port := additionalConfig.GetPortOrDefault()
	svc := service.Builder().
		SetNamespace(appdb.Namespace).
		SetSelector(labelSelectors).
		SetLabels(svcLabels).
		SetPublishNotReadyAddresses(true).
		AddPort(&corev1.ServicePort{Port: port, Name: "mongodb"}).
		Build()
	return svc
}

func getAppDBExternalService(appdb omv1.AppDBSpec, clusterIdx int, clusterName string, podIdx int) corev1.Service {
	svc := getAppDBPodService(appdb, clusterIdx, podIdx)
	svc.Name = appdb.GetExternalServiceName(clusterIdx, podIdx)
	svc.Spec.Type = corev1.ServiceTypeLoadBalancer

	externalAccessConfig := appdb.GetExternalAccessConfigurationForMemberCluster(clusterName)
	if externalAccessConfig != nil {
		// first we override with the Service spec from the root and then from a specific cluster.
		if appdb.GetExternalAccessConfiguration() != nil {
			globalOverrideSpecWrapper := appdb.ExternalAccessConfiguration.ExternalService.SpecWrapper
			if globalOverrideSpecWrapper != nil {
				svc.Spec = merge.ServiceSpec(svc.Spec, globalOverrideSpecWrapper.Spec)
			}
			svc.Annotations = merge.StringToStringMap(svc.Annotations, appdb.GetExternalAccessConfiguration().ExternalService.Annotations)
		}
		clusterLevelOverrideSpec := externalAccessConfig.ExternalService.SpecWrapper
		additionalAnnotations := externalAccessConfig.ExternalService.Annotations
		if clusterLevelOverrideSpec != nil {
			svc.Spec = merge.ServiceSpec(svc.Spec, clusterLevelOverrideSpec.Spec)
		}
		svc.Annotations = merge.StringToStringMap(svc.Annotations, additionalAnnotations)
	}

	return svc
}

func getPlaceholderReplacer(appdb omv1.AppDBSpec, memberCluster multicluster.MemberCluster, podNum int) *placeholders.Replacer {
	if appdb.IsMultiCluster() {
		return create.GetMultiClusterMongoDBPlaceholderReplacer(
			appdb.Name(),
			appdb.Name(),
			appdb.Namespace,
			memberCluster.Name,
			memberCluster.Index,
			appdb.GetExternalDomainForMemberCluster(memberCluster.Name),
			appdb.GetClusterDomain(),
			podNum)
	}
	return create.GetSingleClusterMongoDBPlaceholderReplacer(
		appdb.Name(),
		appdb.Name(),
		appdb.Namespace,
		dns.GetServiceName(appdb.Name()),
		appdb.GetExternalDomain(),
		appdb.GetClusterDomain(),
		podNum,
		mdbv1.ReplicaSet)
}

func (r *ReconcileAppDbReplicaSet) publishAutomationConfigFirst(ctx context.Context, opsManager *omv1.MongoDBOpsManager, allStatefulSetsExistAndValid bool, appdbOpts construct.AppDBStatefulSetOptions, log *zap.SugaredLogger) (bool, bool, error) {
	// Publish the automation config first when the existing pods must stop depending on state that
	// is about to be removed, or when a managed CA bundle change must reach the agents before the
	// pods are replaced.
	automationConfigFirst := !allStatefulSetsExistAndValid || !opsManager.Spec.AppDB.GetSecurity().IsTLSEnabled()
	managedCABundleChange := false

	if appdbOpts.ManagedServerCABundleHash != "" {
		appDBStatefulSet, err := r.client.GetStatefulSet(ctx, kube.ObjectKey(opsManager.Namespace, opsManager.Spec.AppDB.Name()))
		if err != nil && !apiErrors.IsNotFound(err) {
			return false, false, err
		}
		if err == nil && managedCABundleChangeOnManagedStatefulSet(appDBStatefulSet, appdbOpts.ManagedServerCABundleHash, "") {
			log.Debug("Managed AppDB CA bundle changed. automationConfig needs to be updated before the StatefulSet")
			automationConfigFirst = true
			managedCABundleChange = true
		}
	}

	if r.isChangingVersion(opsManager) {
		log.Info("Version change in progress, the StatefulSet must be updated first")
		automationConfigFirst = false
		if managedCABundleChange {
			// The version change uses OnDelete, so updating the StatefulSet does not replace pods
			// on its own. Publishing the new CA paths first is still safe and required before the
			// pods are recreated by the user or the rollout.
			automationConfigFirst = true
		}
	}

	// if we are performing a force reconfigure we should change the automation config first
	if shouldPerformForcedReconfigure(opsManager.Annotations) {
		automationConfigFirst = true
	}

	return automationConfigFirst, managedCABundleChange, nil
}

func (r *ReconcileAppDbReplicaSet) isChangingVersion(opsManager *omv1.MongoDBOpsManager) bool {
	prevVersion := r.helper.deploymentState.LastAppliedMongoDBVersion
	return prevVersion != "" && prevVersion != opsManager.Spec.AppDB.Version
}

func getDomain(service, namespace, clusterName string) string {
	if clusterName == "" {
		clusterName = "cluster.local"
	}
	return fmt.Sprintf("%s.%s.svc.%s", service, namespace, clusterName)
}

// ensureTLSSecretAndCreatePEMIfNeeded checks that the needed TLS secrets are present, and creates the concatenated PEM if needed.
// This means that the secret referenced can either already contain a concatenation of certificate and private key
// or it can be of type kubernetes.io/tls. In this case the operator will read the tls.crt and tls.key entries, and it will
// generate a new secret containing their concatenation
func (r *ReconcileAppDbReplicaSet) ensureTLSSecretAndCreatePEMIfNeeded(ctx context.Context, om *omv1.MongoDBOpsManager, log *zap.SugaredLogger) workflow.Status {
	rs := om.Spec.AppDB
	if !rs.IsSecurityTLSConfigEnabled() {
		return workflow.OK()
	}
	if status := r.seedManagedPEMSecretsFromLegacy(ctx, om, log); !status.IsOK() {
		return status
	}
	secretName := rs.Security.MemberCertificateSecretName(rs.Name())

	needToCreatePEM := false
	var err error
	var secretData map[string][]byte
	var s corev1.Secret

	if vault.IsVaultSecretBackend() {
		needToCreatePEM = true
		path := fmt.Sprintf("%s/%s/%s", r.VaultClient.AppDBSecretPath(), om.Namespace, secretName)
		secretData, err = r.VaultClient.ReadSecretBytes(path)
		if err != nil {
			return workflow.Failed(xerrors.Errorf("can't read current certificate secret from vault: %w", err))
		}
	} else {
		s, err = r.KubeClient.GetSecret(ctx, kube.ObjectKey(om.Namespace, secretName))
		if err != nil {
			return workflow.Failed(xerrors.Errorf("can't read current certificate secret %s: %w", secretName, err))
		}

		// SecretTypeTLS is kubernetes.io/tls
		// This is the standard way in K8S to have secrets that hold TLS certs
		// And it is the one generated by cert manager
		// These type of secrets contain tls.crt and tls.key entries
		if s.Type == corev1.SecretTypeTLS {
			needToCreatePEM = true
			secretData = s.Data
		}
	}

	if needToCreatePEM {
		var data string
		for _, memberCluster := range r.helper.GetHealthyMemberClusters() {
			if om.Spec.AppDB.IsMultiCluster() {
				data, err = certs.VerifyTLSSecretForStatefulSet(secretData, certs.AppDBMultiClusterReplicaSetConfig(om, scalers.GetAppDBScaler(om, memberCluster.Name, r.helper.getMemberClusterIndex(memberCluster.Name), r.helper.memberClusters)))
			} else {
				data, err = certs.VerifyTLSSecretForStatefulSet(secretData, certs.AppDBReplicaSetConfig(om))
			}
			if err != nil {
				return workflow.Failed(xerrors.Errorf("certificate for appdb is not valid: %w", err))
			}
		}

		var appdbSecretPath string
		if r.VaultClient != nil {
			appdbSecretPath = r.VaultClient.AppDBSecretPath()
		}

		secretHash := enterprisepem.ReadHashFromSecret(ctx, r.SecretClient, om.Namespace, secretName, appdbSecretPath, log)

		// The sweep finds this secret by the UID label. A user-supplied TLS secret stays unlabeled,
		// as it did. The owner reference is only set in the cluster that holds the Ops Manager:
		// a reference to an owner Kubernetes cannot find makes it delete the secret immediately.
		var ownerLabels map[string]string
		if rs.GetSecurity().IsManagedCertificateEnabled() {
			ownerLabels = certs.ManagedCertificateOwnerLabels(certs.AppDBManagedCertificateOwner(om))
		}

		var errs error
		for _, memberCluster := range r.helper.GetHealthyMemberClusters() {
			// A user-supplied TLS secret keeps the owner reference it always had. A managed
			// certificate only gets one in the cluster that holds the Ops Manager.
			ownerReferences := r.helper.ownerReferences
			if rs.GetSecurity().IsManagedCertificateEnabled() && !memberCluster.Legacy {
				ownerReferences = nil
			}
			err = certs.CreateOrUpdatePEMSecretWithPreviousCert(ctx, memberCluster.SecretClient, kube.ObjectKey(om.Namespace, secretName), secretHash, data, ownerReferences, ownerLabels, certs.AppDB)
			if err != nil {
				errs = errors.Join(errs, xerrors.Errorf("can't create concatenated PEM certificate in cluster %s: %w", memberCluster.Name, err))
				continue
			}
		}
		if errs != nil {
			return workflow.Failed(errs)
		}
	}

	return workflow.OK()
}

// seedManagedPEMSecretsFromLegacy keeps the legacy AppDB certificate in the managed -pem Secret
// during a migration. The StatefulSet is rolled onto the managed Secret before the automation
// config is updated, so the file the old config names has to still be there. It uses the same
// seeding entry point as the MongoDB resources; a SCRAM AppDB only has the member certificate, so
// the clusterfile and agent seeds are no-ops. There is no subject validation like
// certs.VerifyMigrationSubjects: an OM HTTPS certificate and a SCRAM AppDB carry no peer identity.
func (r *ReconcileAppDbReplicaSet) seedManagedPEMSecretsFromLegacy(ctx context.Context, opsManager *omv1.MongoDBOpsManager, log *zap.SugaredLogger) workflow.Status {
	appDB := opsManager.Spec.AppDB
	if appDB == nil || opsManager.Spec.ExternalAppDBRef != nil {
		return workflow.OK()
	}
	currentSecurity := appDB.GetSecurity()
	if !currentSecurity.IsManagedCertificateEnabled() {
		return workflow.OK()
	}

	lastSpec, err := opsManager.GetLastSpec()
	if err != nil {
		return workflow.Failed(xerrors.Errorf("failed to decode the %s annotation: %w", util.LastAchievedSpec, err))
	}
	if lastSpec == nil || lastSpec.AppDB == nil {
		return workflow.OK()
	}

	lastSecurity := lastSpec.AppDB.GetSecurity()
	if !mdbv1.IsMigratingToManagedCertificate(lastSecurity, currentSecurity) {
		return workflow.OK()
	}

	legacyMemberSecretName := lastSecurity.MemberCertificateSecretName(lastSpec.AppDB.Name())
	managedMemberSecretName := currentSecurity.MemberCertificateSecretName(appDB.Name())
	validate := r.appDBMigrationSeedValidator(ctx, opsManager)
	var errs error
	for _, memberCluster := range r.helper.GetHealthyMemberClusters() {
		if err := certs.SeedManagedPEMSecretFromLegacy(ctx, memberCluster.SecretClient, opsManager.Namespace, legacyMemberSecretName, managedMemberSecretName, nil, certs.AppDB, validate, log); err != nil {
			errs = errors.Join(errs, xerrors.Errorf("failed to seed the managed AppDB -pem secret from %s in cluster %s: %w", legacyMemberSecretName, memberCluster.Name, err))
		}
	}
	if errs != nil {
		return workflow.Failed(errs)
	}
	return workflow.OK()
}

func (r *ReconcileAppDbReplicaSet) appDBMigrationSeedValidator(ctx context.Context, opsManager *omv1.MongoDBOpsManager) certs.SeedPEMValidator {
	return func(pemSecretName, certificate string) error {
		status := certs.VerifyManagedCertificateMigrationTrust(ctx, r.client, opsManager.Namespace, certs.MigrationTrustCheck{
			Component:                   "AppDB",
			LegacyCertificateSecretName: pemSecretName,
			LegacyPEM:                   certificate,
			ManagedCABundleName:         opsManager.Spec.AppDB.GetCAConfigMapName(),
		})
		if !status.IsOK() {
			return xerrors.Errorf("the AppDB migration cannot carry the certificate from %s: %s", pemSecretName, status.Message())
		}
		return nil
	}
}

func (r *ReconcileAppDbReplicaSet) replicateTLSCAConfigMap(ctx context.Context, om *omv1.MongoDBOpsManager, log *zap.SugaredLogger) workflow.Status {
	appDBSpec := om.Spec.AppDB
	if !appDBSpec.IsMultiCluster() || !appDBSpec.IsSecurityTLSConfigEnabled() {
		return workflow.OK()
	}

	caConfigMapName := construct.CAConfigMapName(*om.Spec.AppDB, log)
	if appDBSpec.GetSecurity().IsManagedCertificateEnabled() {
		var targets []certs.MemberClusterTarget
		for _, memberCluster := range r.helper.GetHealthyMemberClusters() {
			targets = append(targets, certs.MemberClusterTarget{Name: memberCluster.Name, Client: memberCluster.Client})
		}
		return certs.ReplicateManagedCABundlesToMemberClusters(ctx, r.client, appDBSpec.Namespace,
			[]string{caConfigMapName}, targets, certs.ManagedCertificateOwnerLabels(om), log)
	}

	cm, err := r.client.GetConfigMap(ctx, kube.ObjectKey(appDBSpec.Namespace, caConfigMapName))
	if err != nil {
		return workflow.Failed(xerrors.Errorf("Expected CA ConfigMap not found on central cluster: %s", caConfigMapName))
	}

	for _, memberCluster := range r.helper.GetHealthyMemberClusters() {
		memberCm := configmap.Builder().SetName(caConfigMapName).SetNamespace(appDBSpec.Namespace).SetData(cm.Data).Build()
		err = configmap.CreateOrUpdate(ctx, memberCluster.Client, memberCm)

		if err != nil && !apiErrors.IsAlreadyExists(err) {
			return workflow.Failed(xerrors.Errorf("Failed to sync CA ConfigMap in cluster: %s, err: %w", memberCluster.Name, err))
		}
	}

	return workflow.OK()
}

func (r *ReconcileAppDbReplicaSet) replicateSSLMMSCAConfigMap(ctx context.Context, om *omv1.MongoDBOpsManager, podVars *env.PodEnvVars, log *zap.SugaredLogger) workflow.Status {
	appDBSpec := om.Spec.AppDB
	if !appDBSpec.IsMultiCluster() || !construct.ShouldMountSSLMMSCAConfigMap(podVars) {
		log.Debug("Skipping replication of SSLMMSCAConfigMap.")
		return workflow.OK()
	}

	caConfigMapName := podVars.SSLMMSCAConfigMap
	if om.IsManagedCertificateEnabled() {
		var targets []certs.MemberClusterTarget
		for _, memberCluster := range r.helper.GetHealthyMemberClusters() {
			targets = append(targets, certs.MemberClusterTarget{Name: memberCluster.Name, Client: memberCluster.Client})
		}
		return certs.ReplicateManagedCABundlesToMemberClusters(ctx, r.client, appDBSpec.Namespace,
			[]string{caConfigMapName}, targets, certs.ManagedCertificateOwnerLabels(om), log)
	}

	cm, err := r.client.GetConfigMap(ctx, kube.ObjectKey(appDBSpec.Namespace, caConfigMapName))
	if err != nil {
		return workflow.Failed(xerrors.Errorf("Expected SSLMMSCAConfigMap not found on central cluster: %s", caConfigMapName))
	}

	for _, memberCluster := range r.helper.GetHealthyMemberClusters() {
		memberCm := configmap.Builder().SetName(caConfigMapName).SetNamespace(appDBSpec.Namespace).SetData(cm.Data).Build()
		err = configmap.CreateOrUpdate(ctx, memberCluster.Client, memberCm)

		if err != nil && !apiErrors.IsAlreadyExists(err) {
			return workflow.Failed(xerrors.Errorf("Failed to sync SSLMMSCAConfigMap in cluster: %s, err: %w", memberCluster.Name, err))
		}
	}

	return workflow.OK()
}

// publishAutomationConfig publishes the automation config to the Secret if necessary. Note that it's done only
// if the automation config has changed - the version is incremented in this case.
// Method returns the version of the automation config.
// No optimistic concurrency control is done - there cannot be a concurrent reconciliation for the same Ops Manager
// object and the probability that the user will edit the config map manually in the same time is extremely low
// returns the version of AutomationConfig just published
func (r *ReconcileAppDbReplicaSet) publishAutomationConfig(ctx context.Context, opsManager *omv1.MongoDBOpsManager, automationConfig automationconfig.AutomationConfig, secretName string, secretsClient secrets.SecretClient) (int, error) {
	ac, err := automationconfig.EnsureSecret(ctx, secretsClient, kube.ObjectKey(opsManager.Namespace, secretName), nil, automationConfig)
	if err != nil {
		return -1, err
	}
	return ac.Version, err
}

// getExistingAutomationConfig retrieves the existing automation config from the member clusters.
// This method retrieves the most recent automation config version to handle the case when adding a new cluster from scratch.
// This is required to avoid a situation where adding a new cluster assumes the automation is created from scratch.
func (r *ReconcileAppDbReplicaSet) getExistingAutomationConfig(ctx context.Context, opsManager *omv1.MongoDBOpsManager, secretName string) (automationconfig.AutomationConfig, error) {
	latestVersion := -1
	latestAc := automationconfig.AutomationConfig{}
	for _, memberCluster := range r.helper.GetHealthyMemberClusters() {
		ac, err := automationconfig.ReadFromSecret(ctx, memberCluster.Client, types.NamespacedName{Name: secretName, Namespace: opsManager.Namespace})
		if err != nil {
			return automationconfig.AutomationConfig{}, err
		}
		if ac.Version > latestVersion {
			latestVersion = ac.Version
			latestAc = ac
		}
	}
	return latestAc, nil
}

// appDBCAFilePath returns the CA file path configured for AppDB mongod and its monitoring agent.
// With operator-managed certificates the trust bundle is published under its content hash: mongod
// builds its TLS context from CAFile and the agent restarts it when the automation config changes,
// so pointing at the hash-keyed file makes a widened or rotated bundle take effect. Non-managed
// AppDBs keep the fixed ca-pem path.
func (r *ReconcileAppDbReplicaSet) appDBCAFilePath(ctx context.Context, opsManager *omv1.MongoDBOpsManager) (string, error) {
	caHash, err := r.managedAppDBCABundleHash(ctx, opsManager)
	if err != nil || caHash == "" {
		return appdbCAFilePath, err
	}

	return path.Join(util.ConfigMapVolumeCAMountPath, caHash), nil
}

// managedAppDBCABundleHash returns the hash of the published operator-managed AppDB CA bundle, or
// "" when the AppDB does not use operator-managed certificates.
func (r *ReconcileAppDbReplicaSet) managedAppDBCABundleHash(ctx context.Context, opsManager *omv1.MongoDBOpsManager) (string, error) {
	if !opsManager.Spec.AppDB.GetSecurity().IsManagedCertificateEnabled() {
		return "", nil
	}

	caHash, _, err := certs.ReadManagedCABundleHashes(ctx, r.client, opsManager.Spec.AppDB.Name(), opsManager.Namespace, false)
	if err != nil {
		return "", xerrors.Errorf("failed to read the operator-managed AppDB CA bundle hash: %w", err)
	}
	return caHash, nil
}

// managedOpsManagerCABundleHash returns the hash of the published operator-managed Ops Manager CA
// bundle the AppDB agent trusts through -httpsCAFile, or "" when Ops Manager does not use
// operator-managed certificates or the agent does not mount the Ops Manager CA.
func (r *ReconcileAppDbReplicaSet) managedOpsManagerCABundleHash(ctx context.Context, opsManager *omv1.MongoDBOpsManager, podVars *env.PodEnvVars) (string, error) {
	if !opsManager.IsManagedCertificateEnabled() || !construct.ShouldMountSSLMMSCAConfigMap(podVars) {
		return "", nil
	}

	caHash, err := configmap.ReadKey(ctx, r.client, util.LatestHashSecretKey, kube.ObjectKey(opsManager.Namespace, podVars.SSLMMSCAConfigMap))
	if err != nil {
		return "", xerrors.Errorf("failed to read the operator-managed Ops Manager CA bundle hash: %w", err)
	}
	return caHash, nil
}

func (r *ReconcileAppDbReplicaSet) buildAppDbAutomationConfig(ctx context.Context, opsManager *omv1.MongoDBOpsManager, podVars *env.PodEnvVars, prometheusCertHash string, memberClusterName string, desiredInfraRevisions map[string]string, log *zap.SugaredLogger) (automationconfig.AutomationConfig, error) {
	rs := opsManager.Spec.AppDB
	domain := getDomain(rs.ServiceName(), opsManager.Namespace, opsManager.Spec.GetClusterDomain())

	auth := automationconfig.Auth{}
	appDBConfigurable := omv1.AppDBConfigurable{AppDBSpec: *rs, OpsManager: *opsManager}

	if err := scram.Enable(ctx, &auth, r.SecretClient, &appDBConfigurable); err != nil {
		return automationconfig.AutomationConfig{}, err
	}

	// the existing automation config is required as we compare it against what we build to determine
	// if we need to increment the version.
	secretName := rs.AutomationConfigSecretName()

	existingAutomationConfig, err := r.getExistingAutomationConfig(ctx, opsManager, secretName)
	if err != nil {
		return automationconfig.AutomationConfig{}, err
	}

	fcVersion := opsManager.CalculateFeatureCompatibilityVersion()

	tlsSecretName := opsManager.Spec.AppDB.GetSecurity().MemberCertificateSecretName(opsManager.Spec.AppDB.Name())
	var appdbSecretPath string
	if r.VaultClient != nil {
		appdbSecretPath = r.VaultClient.AppDBSecretPath()
	}
	certHash := enterprisepem.ReadHashFromSecret(ctx, r.SecretClient, opsManager.Namespace, tlsSecretName, appdbSecretPath, log)

	caFilePath, err := r.appDBCAFilePath(ctx, opsManager)
	if err != nil {
		return automationconfig.AutomationConfig{}, err
	}

	prometheusModification, err := buildPrometheusModification(ctx, r.SecretClient, opsManager, prometheusCertHash)
	if err != nil {
		log.Errorf("Could not enable Prometheus: %s", err)
	}

	processList := r.generateProcessList(opsManager)
	existingAutomationMembers, nextId := getExistingAutomationReplicaSetMembers(existingAutomationConfig)
	memberOptions := r.generateMemberOptions(opsManager, existingAutomationMembers)
	replicasThisReconciliation := 0
	// we want to use all member clusters to maintain the same process list despite having some clusters down
	for _, memberCluster := range r.helper.getAllMemberClusters() {
		replicasThisReconciliation += scale.ReplicasThisReconciliation(scalers.GetAppDBScaler(opsManager, memberCluster.Name, memberCluster.Index, r.helper.memberClusters))
	}

	builder := automationconfig.NewBuilder().
		SetTopology(automationconfig.ReplicaSetTopology).
		SetMemberOptions(memberOptions).
		SetMembers(replicasThisReconciliation).
		SetName(rs.Name()).
		SetDomain(domain).
		SetAuth(auth).
		SetFCV(fcVersion).
		AddVersions(existingAutomationConfig.Versions).
		IsEnterprise(construct.IsEnterprise()).
		SetMongoDBVersion(rs.GetMongoDBVersion()).
		SetOptions(automationconfig.Options{DownloadBase: util.AgentDownloadsDir}).
		SetPreviousAutomationConfig(existingAutomationConfig).
		SetTLSConfig(
			automationconfig.TLS{
				CAFilePath:            caFilePath,
				ClientCertificateMode: automationconfig.ClientCertificateModeOptional,
			}).
		AddProcessModification(func(i int, p *automationconfig.Process) {
			p.Name = processList[i].Name
			p.HostName = processList[i].HostName

			p.AuthSchemaVersion = om.CalculateAuthSchemaVersion()
			p.Args26 = objx.New(rs.AdditionalMongodConfig.ToMap())
			p.SetPort(int(rs.AdditionalMongodConfig.GetPortOrDefault()))
			p.SetReplicaSetName(rs.Name())
			p.SetStoragePath(automationconfig.DefaultMongoDBDataDir)
			if rs.Security.IsTLSEnabled() {

				certFileName := certHash
				if certFileName == "" {
					certFileName = fmt.Sprintf("%s-pem", p.Name)
				}
				certFile := fmt.Sprintf("%s/certs/%s", util.SecretVolumeMountPath, certFileName)

				p.Args26.Set("net.tls.mode", string(tls.Require))

				p.Args26.Set("net.tls.certificateKeyFile", certFile)

			}
			systemLog := &automationconfig.SystemLog{
				Destination: automationconfig.File,
				Path:        path.Join(util.PvcMountPathLogs, "mongodb.log"),
			}

			if opsManager.Spec.AppDB.AutomationAgent.SystemLog != nil {
				systemLog = opsManager.Spec.AppDB.AutomationAgent.SystemLog
			}

			// This setting takes precedence, above has been deprecated, and we should favor the one after mongod
			if opsManager.Spec.AppDB.AutomationAgent.Mongod.SystemLog != nil {
				systemLog = opsManager.Spec.AppDB.AutomationAgent.Mongod.SystemLog
			}

			if opsManager.Spec.AppDB.AutomationAgent.Mongod.HasLoggingConfigured() {
				automationconfig.ConfigureAgentConfiguration(systemLog, opsManager.Spec.AppDB.AutomationAgent.Mongod.LogRotate, opsManager.Spec.AppDB.AutomationAgent.Mongod.AuditLogRotate, p)
			} else {
				automationconfig.ConfigureAgentConfiguration(systemLog, opsManager.Spec.AppDB.AutomationAgent.LogRotate, opsManager.Spec.AppDB.AutomationAgent.Mongod.AuditLogRotate, p)
			}
		}).
		AddModifications(func(automationConfig *automationconfig.AutomationConfig) {
			if construct.ShouldEnableMonitoring(podVars) {
				configureMonitoring(
					automationConfig, log,
					rs.GetSecurity().IsTLSEnabled(),
					podVars.ProjectID,
					podVars.AgentAPIKey,
					opsManager.Spec.AppDB.AutomationAgent.MonitoringAgent.LogRotate,
					caFilePath,
				)
			} else {
				automationConfig.MonitoringVersions = []automationconfig.MonitoringVersion{}
			}
			setBaseUrlForAgents(automationConfig, opsManager.CentralURL())
		}).
		AddModifications(func(automationConfig *automationconfig.AutomationConfig) {
			if len(automationConfig.ReplicaSets) == 1 {
				for idx, member := range automationConfig.ReplicaSets[0].Members {
					if existingMember, ok := existingAutomationMembers[member.Host]; ok {
						automationConfig.ReplicaSets[0].Members[idx].Id = existingMember.Id
					} else {
						automationConfig.ReplicaSets[0].Members[idx].Id = nextId
						nextId = nextId + 1
					}
				}
			}
		}).
		AddModifications(prometheusModification)

	if desiredInfraRevisions != nil {
		builder.AddModifications(setDesiredInfraRevisions(desiredInfraRevisions))
	}

	if opsManager.Spec.AppDB.IsMultiCluster() {
		builder.SetDomain(fmt.Sprintf("%s.svc.%s", opsManager.Namespace, opsManager.Spec.GetClusterDomain()))
	}
	ac, err := builder.Build()
	if err != nil {
		return automationconfig.AutomationConfig{}, err
	}

	if opsManager.Spec.AppDB.AutomationConfigOverride != nil {
		acToMerge := overrideToAutomationConfig(*opsManager.Spec.AppDB.AutomationConfigOverride)
		ac = merge.AutomationConfigs(ac, acToMerge)
	}

	processHostnames := util.Transform(ac.Processes, func(obj automationconfig.Process) string {
		return obj.HostName
	})

	var replicaSetMembers []string
	if len(ac.ReplicaSets) > 0 {
		replicaSetMembers = util.Transform(ac.ReplicaSets[0].Members, func(member automationconfig.ReplicaSetMember) string {
			return fmt.Sprintf("{Id=%d, Host=%s}", member.Id, member.Host)
		})
	}
	log.Debugf("Created automation config object (in-memory) for cluster=%s, total process count=%d, process hostnames=%+v, replicaset config=%+v", memberClusterName, replicasThisReconciliation, processHostnames, replicaSetMembers)

	// this is for force reconfigure. This sets "currentVersion: -1" in automation config
	// when forceReconfig is triggered.
	if shouldPerformForcedReconfigure(opsManager.Annotations) {
		log.Debug("Performing forced reconfigure of AppDB")
		builder.SetForceReconfigureToVersion(-1)

		ac, err = builder.Build()
		if err != nil {
			log.Errorf("failed to build AC: %v", err)
			return ac, err
		}
	}

	return ac, nil
}

// shouldPerformForcedReconfigure checks whether forced reconfigure of the automation config needs to be performed or not
// it checks this with the user provided annotation and if the operator has actually performed a force reconfigure already
func shouldPerformForcedReconfigure(annotations map[string]string) bool {
	if val, ok := annotations[ForceReconfigureAnnotation]; ok {
		if val == trueString {
			if _, ok := annotations[ForcedReconfigureAlreadyPerformedAnnotation]; !ok {
				return true
			}
		}
	}
	return false
}

func getExistingAutomationReplicaSetMembers(automationConfig automationconfig.AutomationConfig) (map[string]automationconfig.ReplicaSetMember, int) {
	nextId := 0
	existingMembers := map[string]automationconfig.ReplicaSetMember{}
	if len(automationConfig.ReplicaSets) != 1 {
		return existingMembers, nextId
	}
	for _, member := range automationConfig.ReplicaSets[0].Members {
		existingMembers[member.Host] = member
		if member.Id >= nextId {
			nextId = member.Id + 1
		}
	}
	return existingMembers, nextId
}

func (r *ReconcileAppDbReplicaSet) generateProcessHostnames(opsManager *omv1.MongoDBOpsManager) []string {
	var hostnames []string
	// We want all clusters to generate stable process list in case of some clusters being down. Process list cannot change regardless of the cluster health.
	for _, memberCluster := range r.helper.getAllMemberClusters() {
		hostnames = append(hostnames, r.generateProcessHostnamesForCluster(opsManager, memberCluster)...)
	}

	return hostnames
}

func (r *ReconcileAppDbReplicaSet) generateProcessHostnamesForCluster(opsManager *omv1.MongoDBOpsManager, memberCluster multicluster.MemberCluster) []string {
	members := scale.ReplicasThisReconciliation(scalers.GetAppDBScaler(opsManager, memberCluster.Name, r.helper.getMemberClusterIndex(memberCluster.Name), r.helper.memberClusters))

	if opsManager.Spec.AppDB.IsMultiCluster() {
		return dns.GetMultiClusterProcessHostnames(opsManager.Spec.AppDB.GetName(), opsManager.GetNamespace(), memberCluster.Index, members, opsManager.Spec.AppDB.GetClusterDomain(), opsManager.Spec.AppDB.GetExternalDomainForMemberCluster(memberCluster.Name))
	}

	hostnames, _ := dns.GetDNSNames(opsManager.Spec.AppDB.GetName(), opsManager.Spec.AppDB.ServiceName(), opsManager.GetNamespace(), opsManager.Spec.AppDB.GetClusterDomain(), members, opsManager.Spec.AppDB.GetExternalDomain())
	return hostnames
}

func (r *ReconcileAppDbReplicaSet) generateProcessList(opsManager *omv1.MongoDBOpsManager) []automationconfig.Process {
	var processList []automationconfig.Process
	// We want all clusters to generate stable process list in case of some clusters being down. Process list cannot change regardless of the cluster health.
	for _, memberCluster := range r.helper.getAllMemberClusters() {
		hostnames := r.generateProcessHostnamesForCluster(opsManager, memberCluster)
		for idx, hostname := range hostnames {
			process := automationconfig.Process{
				Name:     fmt.Sprintf("%s-%d", opsManager.Spec.AppDB.NameForCluster(memberCluster.Index), idx),
				HostName: hostname,
			}
			processList = append(processList, process)
		}
	}
	return processList
}

func (r *ReconcileAppDbReplicaSet) generateMemberOptions(opsManager *omv1.MongoDBOpsManager, previousMembers map[string]automationconfig.ReplicaSetMember) []automationconfig.MemberOptions {
	var memberOptionsList []automationconfig.MemberOptions
	for _, memberCluster := range r.helper.getAllMemberClusters() {
		hostnames := r.generateProcessHostnamesForCluster(opsManager, memberCluster)
		memberConfig := make([]automationconfig.MemberOptions, 0)
		if memberCluster.Active {
			memberConfigForCluster := opsManager.Spec.AppDB.GetMemberClusterSpecByName(memberCluster.Name).MemberConfig
			if memberConfigForCluster != nil {
				memberConfig = append(memberConfig, memberConfigForCluster...)
			}
		}
		for idx, hostname := range hostnames {
			memberOptions := automationconfig.MemberOptions{}
			if idx < len(memberConfig) { // There are member options configured in the spec
				memberOptions.Votes = memberConfig[idx].Votes
				memberOptions.Priority = memberConfig[idx].Priority
				memberOptions.Tags = memberConfig[idx].Tags
			} else {
				// There are three cases we might not have memberOptions in spec:
				//   1. user never specified member config in the spec
				//   2. user scaled down members e.g. from 5 to 2 removing memberConfig elements at the same time
				//   3. user removed whole clusterSpecItem from the list (removing cluster entirely)
				// For 2. and 3. we should have those members in existing AC
				if replicaSetMember, ok := previousMembers[hostname]; ok {
					memberOptions.Votes = replicaSetMember.Votes
					if replicaSetMember.Priority != nil {
						memberOptions.Priority = new(fmt.Sprintf("%f", *replicaSetMember.Priority))
					}
					memberOptions.Tags = replicaSetMember.Tags

				} else {
					// If the member does not exist in the previous automation config, we populate the member options with defaults
					memberOptions.Votes = new(1)
					memberOptions.Priority = new("1.0")
				}
			}
			memberOptionsList = append(memberOptionsList, memberOptions)
		}

	}
	return memberOptionsList
}

// buildPrometheusModification returns a `Modification` function that will add a
// `prometheus` entry to the Automation Config if Prometheus has been enabled on
// the Application Database (`spec.applicationDatabase.Prometheus`).
func buildPrometheusModification(ctx context.Context, sClient secrets.SecretClient, om *omv1.MongoDBOpsManager, prometheusCertHash string) (automationconfig.Modification, error) {
	if om.Spec.AppDB.Prometheus == nil {
		return automationconfig.NOOP(), nil
	}

	prom := om.Spec.AppDB.Prometheus

	var err error
	var password string
	prometheus := om.Spec.AppDB.Prometheus

	secretName := prometheus.PasswordSecretRef.Name
	if vault.IsVaultSecretBackend() {
		passwordString := fmt.Sprintf("%s/%s/%s", sClient.VaultClient.OperatorSecretPathOrEmpty(), om.GetNamespace(), secretName)
		keyedPassword, err := sClient.VaultClient.ReadSecretString(passwordString)
		if err != nil {
			return automationconfig.NOOP(), err
		}

		var ok bool
		password, ok = keyedPassword[prometheus.GetPasswordKey()]
		if !ok {
			errMsg := fmt.Sprintf("Prometheus password %s not in Secret %s", prometheus.GetPasswordKey(), passwordString)
			return automationconfig.NOOP(), xerrors.Errorf(errMsg)
		}
	} else {
		secretNamespacedName := types.NamespacedName{Name: secretName, Namespace: om.Namespace}
		password, err = secret.ReadKey(ctx, sClient, prometheus.GetPasswordKey(), secretNamespacedName)
		if err != nil {
			return automationconfig.NOOP(), err
		}
	}

	return func(config *automationconfig.AutomationConfig) {
		promConfig := automationconfig.NewDefaultPrometheus(prom.Username)

		if prometheusCertHash != "" {
			promConfig.TLSPemPath = util.SecretVolumeMountPathPrometheus + "/" + prometheusCertHash
			promConfig.Scheme = "https"
		} else {
			promConfig.Scheme = "http"
		}

		promConfig.Password = password

		if prom.Port > 0 {
			promConfig.ListenAddress = fmt.Sprintf("%s:%d", listenAddress, prom.Port)
		}

		if prom.MetricsPath != "" {
			promConfig.MetricsPath = prom.MetricsPath
		}

		config.Prometheus = &promConfig
	}, nil
}

// setBaseUrlForAgents will update the baseUrl for all backup and monitoring versions to the provided url.
func setBaseUrlForAgents(ac *automationconfig.AutomationConfig, url string) {
	for i := range ac.MonitoringVersions {
		ac.MonitoringVersions[i].BaseUrl = url
	}
	for i := range ac.BackupVersions {
		ac.BackupVersions[i].BaseUrl = url
	}
}

func toMonitoringLogRotate(lr *mdbv1.LogRotateForBackupAndMonitoring) *automationconfig.MonitoringLogRotate {
	if lr != nil {
		return &automationconfig.MonitoringLogRotate{
			SizeThresholdMB:  lr.SizeThresholdMB,
			TimeThresholdHrs: lr.TimeThresholdHrs,
		}
	}
	return &automationconfig.MonitoringLogRotate{
		SizeThresholdMB:  defaultMonitoringLogRotateSizeMB,
		TimeThresholdHrs: defaultMonitoringLogRotateTimeHrs,
	}
}

func configureMonitoring(ac *automationconfig.AutomationConfig, log *zap.SugaredLogger, tls bool, projectID string, agentAPIKey string, logRotate *mdbv1.LogRotateForBackupAndMonitoring, caFilePath string) {
	if projectID == "" || agentAPIKey == "" {
		ac.MonitoringVersions = []automationconfig.MonitoringVersion{}
		return
	}
	if len(ac.Processes) == 0 {
		return
	}

	lr := toMonitoringLogRotate(logRotate)
	monitoringVersions := ac.MonitoringVersions
	for _, p := range ac.Processes {
		hostname := p.HostName

		params := map[string]string{}
		if tls {
			// AppDB uses SCRAM with optional TLS client certificates, so no client PEM is needed.
			// Do not reuse mongod's server PEM as sslClientCertificate: serverAuth-only certificates
			// are invalid for TLS client authentication, regardless of the database auth mechanism.
			maps.Copy(params, om.NewTLSParams(caFilePath, ""))
		} else {
			om.ClearTLSParams(params)
		}

		foundIdx := slices.IndexFunc(monitoringVersions, func(m automationconfig.MonitoringVersion) bool {
			return m.Hostname == hostname
		})
		if foundIdx == -1 {
			mv := automationconfig.MonitoringVersion{
				Hostname:         hostname,
				Name:             om.MonitoringAgentDefaultVersion,
				AdditionalParams: params,
				LogRotate:        lr,
				LogPath:          monitoringAgentLogFile,
			}
			log.Debugw("Added monitoring agent configuration", "host", hostname, "tls", tls)
			monitoringVersions = append(monitoringVersions, mv)
		} else {
			monitoringVersions[foundIdx].AdditionalParams = params
			monitoringVersions[foundIdx].LogRotate = lr
			monitoringVersions[foundIdx].LogPath = monitoringAgentLogFile
		}
	}
	ac.MonitoringVersions = monitoringVersions
}

// registerAppDBHostsWithProject uses the Hosts API to add each process in the AppDB to the project
func (r *ReconcileAppDbReplicaSet) registerAppDBHostsWithProject(
	ctx context.Context,
	appDbSecurity *mdbv1.Security,
	hostnames []string,
	conn om.Connection,
	opsManagerPassword string,
	log *zap.SugaredLogger,
) error {
	getHostsResult, err := conn.GetHosts(ctx)
	if err != nil {
		return xerrors.Errorf("error fetching existing hosts: %w", err)
	}

	hostMap := make(map[string]host.Host)
	for _, host := range getHostsResult.Results {
		hostMap[host.Hostname] = host
	}

	for _, hostname := range hostnames {
		appDbHost := host.Host{
			Port:              util.MongoDbDefaultPort,
			Username:          util.OpsManagerMongoDBUserName,
			Password:          opsManagerPassword,
			Hostname:          hostname,
			AuthMechanismName: "MONGODB_CR",
			SSLEnabled:        appDbSecurity.IsTLSEnabled(),
		}

		if currentHost, ok := hostMap[hostname]; ok {
			// Host is already on the list, we need to update it.
			log.Debugf("Host %s is already registered with group %s", hostname, conn.GroupID())
			// Need to se the Id first
			appDbHost.Id = currentHost.Id

			if err := conn.UpdateHost(ctx, appDbHost); err != nil {
				return xerrors.Errorf("error updating appdb host %w", err)
			}
		} else {
			// This is a new host.
			log.Debugf("Registering AppDB host %s with project %s", hostname, conn.GroupID())
			if err := conn.AddHost(ctx, appDbHost); err != nil {
				return xerrors.Errorf("*** error adding appdb host %w", err)
			}
		}
	}

	// Remove hosts that are no longer in the desired list (scale-down scenario)
	desiredHostnames := make(map[string]struct{})
	for _, h := range hostnames {
		desiredHostnames[h] = struct{}{}
	}

	for _, existingHost := range getHostsResult.Results {
		if _, wanted := desiredHostnames[existingHost.Hostname]; !wanted {
			log.Debugf("Removing AppDB host %s from monitoring as it's no longer needed", existingHost.Hostname)
			if err := conn.RemoveHost(ctx, existingHost.Id); err != nil {
				return xerrors.Errorf("error removing appdb host %s: %w", existingHost.Hostname, err)
			}
		}
	}

	return nil
}

// addPreferredHostnames will add the hostnames as preferred in Ops Manager
// Ops Manager does not check for duplicates, so we need to treat it here.
func (r *ReconcileAppDbReplicaSet) addPreferredHostnames(ctx context.Context, conn om.Connection, opsManager *omv1.MongoDBOpsManager, agentApiKey string, hostnames []string) error {
	existingPreferredHostnames, err := conn.GetPreferredHostnames(ctx, agentApiKey)
	if err != nil {
		return err
	}

	existingPreferredHostnamesMap := make(map[string]om.PreferredHostname)
	for _, hostname := range existingPreferredHostnames {
		existingPreferredHostnamesMap[hostname.Value] = hostname
	}

	for _, hostname := range hostnames {
		if _, ok := existingPreferredHostnamesMap[hostname]; !ok {
			err := conn.AddPreferredHostname(ctx, agentApiKey, hostname, false)
			if err != nil {
				return err
			}
		}
	}
	return nil
}

func (r *ReconcileAppDbReplicaSet) generatePasswordAndCreateSecret(ctx context.Context, opsManager *omv1.MongoDBOpsManager, log *zap.SugaredLogger) (string, error) {
	// create the password
	password, err := generate.RandomFixedLengthStringOfSize(12)
	if err != nil {
		return "", err
	}

	passwordData := map[string]string{
		util.OpsManagerPasswordKey: password,
	}

	secretObjectKey := kube.ObjectKey(opsManager.Namespace, opsManager.Spec.AppDB.GetOpsManagerUserPasswordSecretName())

	log.Infof("Creating mongodb-ops-manager password in secret/%s in namespace %s", secretObjectKey.Name, secretObjectKey.Namespace)

	appDbPasswordSecret := secret.Builder().
		SetName(secretObjectKey.Name).
		SetNamespace(secretObjectKey.Namespace).
		SetStringMapToData(passwordData).
		SetOwnerReferences(kube.BaseOwnerReference(opsManager)).
		Build()

	if err := r.CreateSecret(ctx, appDbPasswordSecret); err != nil {
		return "", err
	}

	return password, nil
}

// ensureAppDbPassword will return the password that was specified by the user, or the auto generated password stored in
// the secret (generate it and store in secret otherwise)
func (r *ReconcileAppDbReplicaSet) ensureAppDbPassword(ctx context.Context, opsManager *omv1.MongoDBOpsManager, log *zap.SugaredLogger) (string, error) {
	passwordRef := opsManager.Spec.AppDB.PasswordSecretKeyRef

	password, err := r.readAppDbPassword(ctx, opsManager, log)
	if err != nil {
		if secret.SecretNotExist(err) {
			if passwordRef != nil && passwordRef.Name != "" {
				secretObjectKey := kube.ObjectKey(opsManager.Namespace, passwordRef.Name)
				return "", xerrors.Errorf("password secret %s referenced by spec.applicationDatabase.passwordSecretKeyRef does not exist", secretObjectKey)
			}
			log.Debugf("Generated AppDB password and storing in secret/%s", opsManager.Spec.AppDB.GetOpsManagerUserPasswordSecretName())
			return r.generatePasswordAndCreateSecret(ctx, opsManager, log)
		}
		return "", err
	}

	// User-provided password ref path: watch the secret and clean up the auto-generated one.
	if passwordRef != nil && passwordRef.Name != "" {

		r.resourceWatcher.AddWatchedResourceIfNotAdded(
			passwordRef.Name,
			opsManager.Namespace,
			watch.Secret,
			kube.ObjectKeyFromApiObject(opsManager),
		)

		log.Debugf("Deleting Operator managed password secret/%s from namespace %s", opsManager.Spec.AppDB.GetOpsManagerUserPasswordSecretName(), opsManager.Namespace)
		if err := r.DeleteSecret(ctx, kube.ObjectKey(opsManager.Namespace, opsManager.Spec.AppDB.GetOpsManagerUserPasswordSecretName())); err != nil && !secret.SecretNotExist(err) {
			return "", err
		}
	}

	return password, nil
}

func (r *ReconcileAppDbReplicaSet) readAppDbPassword(ctx context.Context, opsManager *omv1.MongoDBOpsManager, log *zap.SugaredLogger) (string, error) {
	passwordRef := opsManager.Spec.AppDB.PasswordSecretKeyRef
	if passwordRef != nil && passwordRef.Name != "" {
		passwordKey := "password"
		if passwordRef.Key != "" {
			passwordKey = passwordRef.Key
		}

		secretObjectKey := kube.ObjectKey(opsManager.Namespace, passwordRef.Name)
		log.Debugf("Reading AppDB password from secret %s", secretObjectKey)
		return secret.ReadKey(ctx, r.SecretClient, passwordKey, secretObjectKey)
	}

	secretObjectKey := kube.ObjectKey(opsManager.Namespace, opsManager.Spec.AppDB.GetOpsManagerUserPasswordSecretName())
	log.Debugf("Using auto generated AppDB password stored in secret %s", secretObjectKey)
	return secret.ReadKey(ctx, r.SecretClient, util.OpsManagerPasswordKey, secretObjectKey)
}

// ensureAppDbAgentApiKey makes sure there is an agent API key for the AppDB automation agent
func (r *ReconcileAppDbReplicaSet) ensureAppDbAgentApiKey(ctx context.Context, opsManager *omv1.MongoDBOpsManager, conn om.Connection, projectID string, log *zap.SugaredLogger) (string, error) {
	var appdbSecretPath string
	if r.VaultClient != nil {
		appdbSecretPath = r.VaultClient.AppDBSecretPath()
	}

	agentKey := ""
	for _, memberCluster := range r.helper.GetHealthyMemberClusters() {
		if agentKeyFromSecret, err := agents.EnsureAgentKeySecretExists(ctx, memberCluster.SecretClient, conn, opsManager.Namespace, agentKey, projectID, appdbSecretPath, log); err != nil {
			return "", xerrors.Errorf("error ensuring agent key secret exists in cluster %s: %w", memberCluster.Name, err)
		} else if agentKey == "" {
			agentKey = agentKeyFromSecret
		}
	}

	return agentKey, nil
}

// tryConfigureMonitoringInOpsManager attempts to configure monitoring in Ops Manager. This might not be possible if Ops Manager
// has not been created yet, if that is the case, an empty PodVars will be returned.
func (r *ReconcileAppDbReplicaSet) tryConfigureMonitoringInOpsManager(ctx context.Context, opsManager *omv1.MongoDBOpsManager, opsManagerUserPassword string, agentCertPath string, log *zap.SugaredLogger) (env.PodEnvVars, error) {
	APIKeySecretName, err := opsManager.APIKeySecretName(ctx, r.SecretClient, r.VaultClient.OperatorSecretPathOrEmpty())
	if err != nil {
		return env.PodEnvVars{}, xerrors.Errorf("error getting opsManager secret name: %w", err)
	}

	cred, err := project.ReadCredentials(ctx, r.SecretClient, kube.ObjectKey(operatorNamespace(), APIKeySecretName), log)
	if err != nil {
		if secret.SecretNotExist(err) {
			log.Debugf("Ops Manager has not yet been created, not configuring monitoring: %s", err)
			return env.PodEnvVars{}, nil
		}

		return env.PodEnvVars{}, xerrors.Errorf("error reading opsManager credentials: %w", err)
	}
	log.Debugf("Ensuring monitoring of AppDB is configured in Ops Manager")

	existingPodVars, err := r.readExistingPodVars(ctx, opsManager, log)
	if client.IgnoreNotFound(err) != nil {
		return env.PodEnvVars{}, xerrors.Errorf("error reading existing podVars: %w", err)
	}

	projectConfig, err := opsManager.GetAppDBProjectConfig(ctx, r.client)
	if err != nil {
		return existingPodVars, xerrors.Errorf("error getting existing project config: %w", err)
	}

	_, conn, err := project.ReadOrCreateProject(ctx, projectConfig, cred, r.omConnectionFactory, log)
	if err != nil {
		return existingPodVars, xerrors.Errorf("error reading/creating project: %w", err)
	}

	// Configure Authentication Options.
	appDBCAFilePath := util.CAFilePathInContainer

	opts := authentication.Options{
		AgentMechanism:     util.SCRAM,
		Mechanisms:         []string{util.SCRAM},
		ClientCertificates: util.OptionalClientCertficates,
		AutoUser:           util.AutomationAgentUserName,
		AutoPEMKeyFilePath: agentCertPath,
		CAFilePath:         appDBCAFilePath,
		MongoDBResource:    types.NamespacedName{Namespace: opsManager.Namespace, Name: opsManager.Name},
	}
	if err := authentication.Configure(ctx, r.client, conn, opts, false, log); err != nil {
		log.Errorf("Could not set Automation Authentication options in Ops/Cloud Manager for the Application Database. "+
			"Application Database is always configured with authentication enabled, but this will not be "+
			"visible from Ops/Cloud Manager UI. %s", err)
	}

	appDbSecurity := opsManager.Spec.AppDB.GetSecurity()

	if err := conn.ReadUpdateDeployment(ctx, func(d om.Deployment) error {
		d.ConfigureTLS(appDbSecurity, appDBCAFilePath, "")
		return nil
	}, log); err != nil {
		log.Errorf("Could not set TLS configuration in Ops/Cloud Manager for the Application Database. "+
			"Application Database has been configured with TLS enabled, but this will not be "+
			"visible from Ops/Cloud Manager UI. %s", err)
	}

	hostnames := r.generateProcessHostnames(opsManager)

	if err := r.registerAppDBHostsWithProject(ctx, appDbSecurity, hostnames, conn, opsManagerUserPassword, log); err != nil {
		return existingPodVars, xerrors.Errorf("error registering hosts with project: %w", err)
	}

	agentApiKey, err := r.ensureAppDbAgentApiKey(ctx, opsManager, conn, conn.GroupID(), log)
	if err != nil {
		return existingPodVars, xerrors.Errorf("error ensuring AppDB agent api key: %w", err)
	}

	if err := markAppDBAsBackingProject(ctx, conn, log); err != nil {
		return existingPodVars, xerrors.Errorf("error marking project has backing db: %w", err)
	}

	if err := r.ensureProjectIDConfigMap(ctx, opsManager, conn.GroupID()); err != nil {
		return existingPodVars, xerrors.Errorf("error creating ConfigMap: %w", err)
	}

	if err := r.addPreferredHostnames(ctx, conn, opsManager, agentApiKey, hostnames); err != nil {
		return existingPodVars, xerrors.Errorf("error adding preferred hostnames: %w", err)
	}

	return env.PodEnvVars{
		User:        conn.PublicKey(),
		ProjectID:   conn.GroupID(),
		AgentAPIKey: agentApiKey,
		SSLProjectConfig: env.SSLProjectConfig{
			SSLMMSCAConfigMap: opsManager.GetOpsManagerCA(),
		},
	}, nil
}

func (r *ReconcileAppDbReplicaSet) ensureProjectIDConfigMap(ctx context.Context, opsManager *omv1.MongoDBOpsManager, projectID string) error {
	var errs error
	for _, memberCluster := range r.helper.GetHealthyMemberClusters() {
		if err := r.ensureProjectIDConfigMapForCluster(ctx, opsManager, projectID, memberCluster.Client); err != nil {
			errs = errors.Join(errs, xerrors.Errorf("error creating ConfigMap in cluster %s: %w", memberCluster.Name, err))
			continue
		}
	}

	return errs
}

func (r *ReconcileAppDbReplicaSet) ensureProjectIDConfigMapForCluster(ctx context.Context, opsManager *omv1.MongoDBOpsManager, projectID string, k8sClient kubernetesClient.Client) error {
	cm := configmap.Builder().
		SetName(opsManager.Spec.AppDB.ProjectIDConfigMapName()).
		SetLabels(opsManager.GetOwnerLabels()).
		SetOwnerReferences(opsManager.AppDBOwnerReferenceForMemberCluster()).
		SetNamespace(opsManager.Namespace).
		SetDataField(util.AppDbProjectIdKey, projectID).
		Build()

	// Saving the "backup" ConfigMap which contains the project id
	if err := configmap.CreateOrUpdate(ctx, k8sClient, cm); err != nil {
		return xerrors.Errorf("error creating ConfigMap: %w", err)
	}
	return nil
}

// readExistingPodVars is a backup function which provides the required podVars for the AppDB
// in the case of Ops Manager not being reachable. An example of when this is used is:
// 1. The AppDB starts as normal
// 2. Ops Manager starts as normal
// 3. The AppDB password was configured mid-reconciliation
// 4. AppDB reconciles and attempts to configure monitoring, but this is not possible
// as OM cannot currently connect to the AppDB as it has not yet been provided the updated password.
// In such a case, we cannot read the groupId from OM, so we fall back to the ConfigMap we created
// before hand. This is required as with empty PodVars this would trigger an unintentional
// rolling restart of the AppDB.
func (r *ReconcileAppDbReplicaSet) readExistingPodVars(ctx context.Context, om *omv1.MongoDBOpsManager, log *zap.SugaredLogger) (env.PodEnvVars, error) {
	memberClient := r.helper.getMemberCluster(r.helper.getNameOfFirstMemberCluster()).Client
	cm, err := memberClient.GetConfigMap(ctx, kube.ObjectKey(om.Namespace, om.Spec.AppDB.ProjectIDConfigMapName()))
	if err != nil {
		return env.PodEnvVars{}, err
	}
	var projectId string
	if projectId = cm.Data[util.AppDbProjectIdKey]; projectId == "" {
		return env.PodEnvVars{}, xerrors.Errorf("ConfigMap %s did not have the key %s", om.Spec.AppDB.ProjectIDConfigMapName(), util.AppDbProjectIdKey)
	}

	APISecretName, err := om.APIKeySecretName(ctx, r.SecretClient, r.VaultClient.OperatorSecretPathOrEmpty())
	if err != nil {
		return env.PodEnvVars{}, xerrors.Errorf("error getting ops-manager API secret name: %w", err)
	}

	cred, err := project.ReadCredentials(ctx, r.SecretClient, kube.ObjectKey(operatorNamespace(), APISecretName), log)
	if err != nil {
		return env.PodEnvVars{}, xerrors.Errorf("error reading credentials: %w", err)
	}

	podVars := env.PodEnvVars{
		User:      cred.PublicAPIKey,
		ProjectID: projectId,
		SSLProjectConfig: env.SSLProjectConfig{
			SSLMMSCAConfigMap: om.GetOpsManagerCA(),
		},
	}

	var appdbSecretPath string
	if r.VaultClient != nil {
		appdbSecretPath = r.VaultClient.AppDBSecretPath()
	}

	agentAPIKey, err := r.helper.getMemberCluster(r.helper.getNameOfFirstMemberCluster()).SecretClient.ReadSecretKey(
		ctx, kube.ObjectKey(om.Namespace, mdbv1.AgentAPIKeySecretName(projectId)), appdbSecretPath, util.OmAgentApiKey)
	if err != nil {
		log.Warnf("Agent API key for project %s not readable yet (%v); AppDB monitoring will be configured once it is available", projectId, err)
		return podVars, nil
	}
	podVars.AgentAPIKey = agentAPIKey
	return podVars, nil
}

func (r *ReconcileAppDbReplicaSet) publishACVersionAsConfigMap(ctx context.Context, cmName string, opsManager *omv1.MongoDBOpsManager, version int, memberCluster multicluster.MemberCluster) workflow.Status {
	acVersionConfigMap := configmap.Builder().
		SetLabels(opsManager.GetOwnerLabels()).
		SetOwnerReferences(opsManager.AppDBOwnerReferenceForMemberCluster()).
		SetNamespace(opsManager.Namespace).
		SetName(cmName).
		SetDataField(appDBACConfigMapVersionField, fmt.Sprintf("%d", version)).
		Build()
	if err := configmap.CreateOrUpdate(ctx, memberCluster.Client, acVersionConfigMap); err != nil {
		return workflow.Failed(xerrors.Errorf("error creating automation config map in cluster %s: %w", memberCluster.Name, err))
	}

	return workflow.OK()
}

// deployAutomationConfig updates the Automation Config secret if necessary and waits for the pods to fall to "not ready"
// In this case the next StatefulSet update will be safe as the rolling upgrade will wait for the pods to get ready
func (r *ReconcileAppDbReplicaSet) deployAutomationConfig(ctx context.Context, opsManager *omv1.MongoDBOpsManager, podVars *env.PodEnvVars, prometheusCertHash string, memberCluster multicluster.MemberCluster, desiredInfraRevisions map[string]string, log *zap.SugaredLogger) (int, workflow.Status) {
	rs := opsManager.Spec.AppDB

	config, err := r.buildAppDbAutomationConfig(ctx, opsManager, podVars, prometheusCertHash, memberCluster.Name, desiredInfraRevisions, log)
	if err != nil {
		return 0, workflow.Failed(err)
	}
	var configVersion int
	if configVersion, err = r.publishAutomationConfig(ctx, opsManager, config, rs.AutomationConfigSecretName(), memberCluster.SecretClient); err != nil {
		return 0, workflow.Failed(err)
	}

	if workflowStatus := r.publishACVersionAsConfigMap(ctx, opsManager.Spec.AppDB.AutomationConfigConfigMapName(), opsManager, configVersion, memberCluster); !workflowStatus.IsOK() {
		return 0, workflowStatus
	}

	return configVersion, workflow.OK()
}

// GetAppDBUpdateStrategyType returns the update strategy type the AppDB Statefulset needs to be configured with.
// This depends on whether a version change is in progress.
func (r *ReconcileAppDbReplicaSet) GetAppDBUpdateStrategyType(om *omv1.MongoDBOpsManager) appsv1.StatefulSetUpdateStrategyType {
	if !r.isChangingVersion(om) {
		return appsv1.RollingUpdateStatefulSetStrategyType
	}
	return appsv1.OnDeleteStatefulSetStrategyType
}

func (r *ReconcileAppDbReplicaSet) deployStatefulSet(ctx context.Context, opsManager *omv1.MongoDBOpsManager, log *zap.SugaredLogger, podVars env.PodEnvVars, appdbOpts construct.AppDBStatefulSetOptions) workflow.Status {
	if err := r.createServices(ctx, opsManager, log); err != nil {
		return workflow.Failed(err)
	}
	currentClusterSpecs := map[string]int{}
	scalingFirstTime := false

	// iterate over all clusters to scale even unhealthy ones
	// currentClusterSpecs map is maintained for scaling therefore we need to update it here
	var workflowStatus workflow.Status = workflow.OK()
	for _, memberCluster := range r.helper.getAllMemberClusters() {
		scaler := scalers.GetAppDBScaler(opsManager, memberCluster.Name, r.helper.getMemberClusterIndex(memberCluster.Name), r.helper.memberClusters)
		if scaler.ScalingFirstTime() {
			scalingFirstTime = true
		}

		replicasThisReconciliation := scale.ReplicasThisReconciliation(scaler)
		currentClusterSpecs[memberCluster.Name] = replicasThisReconciliation

		if !memberCluster.Healthy {
			// do not proceed if this is unhealthy cluster
			continue
		}

		updateStrategy := r.GetAppDBUpdateStrategyType(opsManager)
		headlessRestarts := r.usesHeadlessRestarts(opsManager)
		if headlessRestarts {
			existing, err := memberCluster.Client.GetStatefulSet(ctx, opsManager.AppDBStatefulSetObjectKey(memberCluster.Index))
			if err != nil && !apiErrors.IsNotFound(err) {
				return workflow.Failed(err)
			}
			var existingSts *appsv1.StatefulSet
			if err == nil {
				existingSts = &existing
			}
			updateStrategy = appDBUpdateStrategy(existingSts)
		}

		appDbSts, err := construct.AppDbStatefulSet(*opsManager, &podVars, appdbOpts, scaler, updateStrategy, r.defaultArchitecture, log)
		if err != nil {
			return workflow.Failed(xerrors.Errorf("can't construct AppDB Statefulset: %w", err))
		}
		if headlessRestarts {
			if !runsReporter(appDbSts) {
				return workflow.Invalid("static-ga AppDB requires the %s container and the agent env %s", util.ReporterContainerName, util.InfraRevisionEnv)
			}
			if appDbSts.Spec.UpdateStrategy.Type != updateStrategy {
				return workflow.Invalid("static-ga AppDB manages the StatefulSet update strategy, remove the updateStrategy override")
			}
			if updateStrategy == appsv1.OnDeleteStatefulSetStrategyType {
				if err := validateStaticGAStatefulSet(appDbSts); err != nil {
					return workflow.Invalid("%s", err.Error())
				}
			}
		}

		mutatedSts, deployStatus := r.deployStatefulSetInMemberCluster(ctx, opsManager, appDbSts, memberCluster.Name, log)
		if !deployStatus.IsOK() {
			return deployStatus
		}

		expectedGeneration := mutatedSts.GetGeneration()
		if headlessRestarts && updateStrategy == appsv1.OnDeleteStatefulSetStrategyType {
			// The revisions published next must come from this spec, not from a cache that hasn't seen it yet.
			revision, err := statefulset.GetUpdateRevision(ctx, opsManager.Namespace, opsManager.Spec.AppDB.NameForCluster(memberCluster.Index), &expectedGeneration, memberCluster.Client)
			if err != nil {
				return workflow.Failed(err)
			}
			if revision == "" {
				return workflow.Pending("StatefulSet %s revision is not available yet", opsManager.Spec.AppDB.NameForCluster(memberCluster.Index)).WithRetry(3)
			}
		}
		statefulsetStatus := statefulset.GetStatefulSetStatus(ctx, opsManager.Namespace, opsManager.Spec.AppDB.NameForCluster(memberCluster.Index), expectedGeneration, memberCluster.Client)

		if statefulsetStatus.IsOK() && !headlessRestarts {
			if err := statefulset.ResetUpdateStrategy(ctx, opsManager.GetVersionedImplForMemberCluster(r.helper.getMemberClusterIndex(memberCluster.Name)), memberCluster.Client); err != nil {
				return workflow.Failed(xerrors.Errorf("can't reset AppDB StatefulSet UpdateStrategyType: %w", err))
			}
		}

		// if not scaling for the first time we want to deploy statefulsets one by one
		if !scalingFirstTime {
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

	maps.Copy(r.helper.deploymentState.LastAppliedMemberSpec, currentClusterSpecs)

	return workflow.OK()
}

// This method creates the following services:
// - external services for Single Cluster deployments
// - external services for Multi Cluster deployments
// - pod services for Multi Cluster deployments
// Note that this does not create any non-external services for Single Cluster deployments
// Those services are created by the method create.AppDBInKubernetes
func (r *ReconcileAppDbReplicaSet) createServices(ctx context.Context, opsManager *omv1.MongoDBOpsManager, log *zap.SugaredLogger) error {
	for _, memberCluster := range r.helper.GetHealthyMemberClusters() {
		clusterSpecItem := opsManager.Spec.AppDB.GetMemberClusterSpecByName(memberCluster.Name)

		for podIdx := 0; podIdx < clusterSpecItem.Members; podIdx++ {

			// Configures external service for both single and multi cluster deployments
			// This will also delete external services if the externalAccess configuration is removed
			if opsManager.Spec.AppDB.GetExternalAccessConfigurationForMemberCluster(memberCluster.Name) != nil {
				svc := getAppDBExternalService(*opsManager.Spec.AppDB, memberCluster.Index, memberCluster.Name, podIdx)
				placeholderReplacer := getPlaceholderReplacer(*opsManager.Spec.AppDB, memberCluster, podIdx)

				if processedAnnotations, replacedFlag, err := placeholderReplacer.ProcessMap(svc.Annotations); err != nil {
					return xerrors.Errorf("failed to process annotations in external service %s in cluster %s: %w", svc.Name, memberCluster.Name, err)
				} else if replacedFlag {
					log.Debugf("Replaced placeholders in annotations in external service %s in cluster: %s. Annotations before: %+v, annotations after: %+v", svc.Name, memberCluster.Name, svc.Annotations, processedAnnotations)
					svc.Annotations = processedAnnotations
				}

				if err := service.CreateOrUpdateService(ctx, memberCluster.Client, svc); err != nil && !apiErrors.IsAlreadyExists(err) {
					return xerrors.Errorf("failed to create external service %s in cluster: %s, err: %w", svc.Name, memberCluster.Name, err)
				}
			} else {
				svcName := opsManager.Spec.AppDB.GetExternalServiceName(memberCluster.Index, podIdx)
				namespacedName := kube.ObjectKey(opsManager.Spec.AppDB.Namespace, svcName)
				if err := service.DeleteServiceIfItExists(ctx, memberCluster.Client, namespacedName); err != nil {
					return xerrors.Errorf("failed to remove external service %s in cluster: %s, err: %w", svcName, memberCluster.Name, err)
				}
			}

			// Configures pod services for multi cluster deployments
			if opsManager.Spec.AppDB.IsMultiCluster() && opsManager.Spec.AppDB.GetExternalDomainForMemberCluster(memberCluster.Name) == nil {
				svc := getAppDBPodService(*opsManager.Spec.AppDB, memberCluster.Index, podIdx)
				svc.Name = dns.GetMultiServiceName(opsManager.Spec.AppDB.Name(), memberCluster.Index, podIdx)
				err := service.CreateOrUpdateService(ctx, memberCluster.Client, svc)
				if err != nil && !apiErrors.IsAlreadyExists(err) {
					return xerrors.Errorf("failed to create service: %s in cluster: %s, err: %w", svc.Name, memberCluster.Name, err)
				}
			}
		}
	}

	return nil
}

// deployStatefulSetInMemberCluster updates the StatefulSet spec and returns its status (if it's ready or not)
func (r *ReconcileAppDbReplicaSet) deployStatefulSetInMemberCluster(ctx context.Context, opsManager *omv1.MongoDBOpsManager, appDbSts appsv1.StatefulSet, memberClusterName string, log *zap.SugaredLogger) (*appsv1.StatefulSet, workflow.Status) {
	workflowStatus := create.HandlePVCResize(ctx, r.helper.getMemberCluster(memberClusterName).Client, &appDbSts, log)
	if !workflowStatus.IsOK() {
		return nil, workflowStatus
	}

	if workflow.ContainsPVCOption(workflowStatus.StatusOptions()) {
		if _, err := r.updateStatus(ctx, opsManager, workflow.Pending(""), log, workflowStatus.StatusOptions()...); err != nil {
			return nil, workflow.Failed(xerrors.Errorf("error updating status: %w", err))
		}
	}

	serviceSelectorLabel := opsManager.Spec.AppDB.HeadlessServiceSelectorAppLabel(r.helper.getMemberCluster(memberClusterName).Index)
	mutatedSts, err := create.AppDBInKubernetes(ctx, r.helper.getMemberCluster(memberClusterName).Client, opsManager, appDbSts, serviceSelectorLabel, log)
	if err != nil {
		return nil, workflow.Failed(xerrors.Errorf("failed to create AppDB StatefulSet in cluster %s: %w", memberClusterName, err))
	}

	return mutatedSts, workflow.OK()
}

func (r *ReconcileAppDbReplicaSet) allAgentsReachedGoalState(ctx context.Context, manager *omv1.MongoDBOpsManager, targetConfigVersion int, log *zap.SugaredLogger) workflow.Status {
	for _, memberCluster := range r.helper.GetHealthyMemberClusters() {
		var workflowStatus workflow.Status
		if manager.Spec.AppDB.IsMultiCluster() {
			workflowStatus = r.allAgentsReachedGoalStateMultiCluster(ctx, manager, targetConfigVersion, memberCluster.Name, log)
		} else {
			workflowStatus = r.allAgentsReachedGoalStateSingleCluster(ctx, manager, targetConfigVersion, memberCluster.Name, log)
		}

		if !workflowStatus.IsOK() {
			return workflowStatus
		}
	}

	return workflow.OK()
}

func (r *ReconcileAppDbReplicaSet) allAgentsReachedGoalStateMultiCluster(ctx context.Context, manager *omv1.MongoDBOpsManager, targetConfigVersion int, memberClusterName string, log *zap.SugaredLogger) workflow.Status {
	memberClusterClient := r.helper.getMemberCluster(memberClusterName).Client
	set, err := memberClusterClient.GetStatefulSet(ctx, manager.AppDBStatefulSetObjectKey(r.helper.getMemberClusterIndex(memberClusterName)))
	if err != nil {
		if apiErrors.IsNotFound(err) {
			return workflow.OK()
		}
		return workflow.Failed(err)
	}

	appDBSize := int(set.Status.Replicas)
	goalState, err := agent.AllReachedGoalState(ctx, set, memberClusterClient, appDBSize, targetConfigVersion, log)
	if err != nil {
		return workflow.Failed(err)
	}
	if goalState {
		return workflow.OK()
	}
	return workflow.Pending("Application Database Agents haven't reached Running state yet")
}

// allAgentsReachedGoalState checks if all the AppDB Agents have reached the goal state.
func (r *ReconcileAppDbReplicaSet) allAgentsReachedGoalStateSingleCluster(ctx context.Context, manager *omv1.MongoDBOpsManager, targetConfigVersion int, memberClusterName string, log *zap.SugaredLogger) workflow.Status {
	// We need to read the current StatefulSet to find the real number of pods - we cannot rely on OpsManager resource
	set, err := r.client.GetStatefulSet(ctx, manager.AppDBStatefulSetObjectKey(r.helper.getMemberClusterIndex(memberClusterName)))
	if err != nil {
		if apiErrors.IsNotFound(err) {
			// If the StatefulSet could not be found, do not check agents during this reconcile.
			// It means - we didn't deploy statefulset yet, and we should proceed.
			return workflow.OK()
		}
		return workflow.Failed(err)
	}

	appdbSize := int(set.Status.Replicas)
	goalState, err := agent.AllReachedGoalState(ctx, set, r.client, appdbSize, targetConfigVersion, log)
	if err != nil {
		return workflow.Failed(err)
	}
	if goalState {
		return workflow.OK()
	}
	return workflow.Pending("Application Database Agents haven't reached Running state yet")
}

func (r *AppDBReconcilerHelper) getAllMemberClusters() []multicluster.MemberCluster {
	return r.memberClusters
}

func (r *AppDBReconcilerHelper) managedCertificateOptions(om *omv1.MongoDBOpsManager) certs.Options {
	opts := certs.AppDBManagedCertConfig(om)
	for _, memberCluster := range r.getAllMemberClusters() {
		if memberCluster.Legacy {
			continue
		}
		scaler := scalers.GetAppDBScaler(om, memberCluster.Name, memberCluster.Index, r.memberClusters)
		opts.MultiClusterMembers = append(opts.MultiClusterMembers, certs.MemberCluster{
			ClusterNum:     memberCluster.Index,
			ClusterName:    memberCluster.Name,
			Members:        max(scaler.CurrentReplicas(), scaler.TargetReplicas()),
			ExternalDomain: om.Spec.AppDB.GetExternalDomainForMemberCluster(memberCluster.Name),
		})
	}
	opts.Topology = om.Spec.AppDB.Topology
	return opts
}

func (r *AppDBReconcilerHelper) GetHealthyMemberClusters() []multicluster.MemberCluster {
	var healthyMemberClusters []multicluster.MemberCluster
	for i := 0; i < len(r.memberClusters); i++ {
		if r.memberClusters[i].Healthy {
			healthyMemberClusters = append(healthyMemberClusters, r.memberClusters[i])
		}
	}

	return healthyMemberClusters
}

func (r *AppDBReconcilerHelper) getMemberCluster(name string) multicluster.MemberCluster {
	for i := 0; i < len(r.memberClusters); i++ {
		if r.memberClusters[i].Name == name {
			return r.memberClusters[i]
		}
	}

	panic(xerrors.Errorf("member cluster %s not found", name))
}

func (r *AppDBReconcilerHelper) getMemberClusterIndex(clusterName string) int {
	return r.getMemberCluster(clusterName).Index
}

func (r *ReconcileAppDbReplicaSet) getCurrentStatefulsetHostnames(opsManager *omv1.MongoDBOpsManager) []string {
	return util.Transform(r.generateProcessList(opsManager), func(process automationconfig.Process) string {
		return process.HostName
	})
}

func (r *ReconcileAppDbReplicaSet) allStatefulSetsExistsInValidState(ctx context.Context, opsManager *omv1.MongoDBOpsManager, log *zap.SugaredLogger) (bool, error) {
	for _, memberCluster := range r.helper.GetHealthyMemberClusters() {
		stsName := opsManager.Spec.AppDB.NameForCluster(r.helper.getMemberClusterIndex(memberCluster.Name))
		sts, err := memberCluster.Client.GetStatefulSet(ctx, kube.ObjectKey(opsManager.Namespace, stsName))
		if err != nil {
			if apiErrors.IsNotFound(err) {
				// we do not return immediately here to check all clusters and also leave the information on other sts in the debug logs
				log.Debugf("Statefulset %s/%s does not exist.", memberCluster.Name, stsName)
				return false, nil
			}

			return false, err
		}

		if sts.Annotations[util.AppDBReverseMigrationReadyAnnotation] == trueString {
			log.Debugf("Statefulset %s/%s has the reverse migration ready annotation set to true.", memberCluster.Name, stsName)
			return false, nil
		}

		// A StatefulSet reclaimed from an external AppDB exists without an Ops Manager automation config,
		// so treat a missing config as invalid to force the config to be published before the StatefulSet is rolled.
		secretKey := kube.ObjectKey(opsManager.Namespace, opsManager.Spec.AppDB.AutomationConfigSecretName())
		if err := memberCluster.Client.Get(ctx, secretKey, &corev1.Secret{}); err != nil {
			if apiErrors.IsNotFound(err) {
				log.Debugf("Automation config Secret %s does not exist in cluster %s.", secretKey.Name, memberCluster.Name)
				return false, nil
			}

			return false, err
		}

		configMapKey := kube.ObjectKey(opsManager.Namespace, opsManager.Spec.AppDB.AutomationConfigConfigMapName())
		if err := memberCluster.Client.Get(ctx, configMapKey, &corev1.ConfigMap{}); err != nil {
			if apiErrors.IsNotFound(err) {
				log.Debugf("Automation config version ConfigMap %s does not exist in cluster %s.", configMapKey.Name, memberCluster.Name)
				return false, nil
			}

			return false, err
		}
	}

	return true, nil
}

// migrateToNewDeploymentState reads old config maps with the deployment state and writes them to the new deploymentState structure.
// This function is intended to be called only in the absence of the new deployment state config map.
// In this case, if the legacy config maps are also missing, then it means is a completely fresh deployments and this function does nothing.
func (r *AppDBReconcilerHelper) migrateToNewDeploymentState(ctx context.Context, spec omv1.AppDBSpec, omAnnotations map[string]string) error {
	if legacyMemberClusterMapping, err := getLegacyMemberClusterMapping(ctx, spec.Namespace, spec.ClusterMappingConfigMapName(), r.centralClient); err != nil {
		if !apiErrors.IsNotFound(err) && spec.IsMultiCluster() {
			return err
		}
	} else {
		r.deploymentState.ClusterMapping = legacyMemberClusterMapping
	}

	if legacyLastAppliedMemberSpec, err := r.getLegacyLastAppliedMemberSpec(ctx, spec); err != nil {
		if !apiErrors.IsNotFound(err) {
			return err
		}
	} else {
		r.deploymentState.LastAppliedMemberSpec = legacyLastAppliedMemberSpec
	}

	if lastAppliedMongoDBVersion, found := omAnnotations[annotations.LastAppliedMongoDBVersion]; found {
		r.deploymentState.LastAppliedMongoDBVersion = lastAppliedMongoDBVersion
	}

	return nil
}

// markAppDBAsBackingProject will configure the AppDB project to be read only. Errors are ignored
// if the OpsManager version does not support this feature.
func markAppDBAsBackingProject(ctx context.Context, conn om.Connection, log *zap.SugaredLogger) error {
	log.Debugf("Configuring the project as a backing database project.")
	err := conn.MarkProjectAsBackingDatabase(ctx, om.AppDBDatabaseType)
	if err != nil {
		if apiErr, ok := err.(*apierror.Error); ok {
			opsManagerDoesNotSupportApi := apiErr.Status != nil && *apiErr.Status == 404 && apiErr.ErrorCode == "RESOURCE_NOT_FOUND"
			if opsManagerDoesNotSupportApi {
				msg := "This version of Ops Manager does not support the markAsBackingDatabase API."
				if !conn.OpsManagerVersion().IsUnknown() {
					msg += fmt.Sprintf(" Version=%s", conn.OpsManagerVersion())
				}
				log.Debug(msg)
				return nil
			}
		}
		return err
	}
	return nil
}

const listenAddress = "0.0.0.0"

func overrideToAutomationConfig(override v1.AutomationConfigOverride) automationconfig.AutomationConfig {
	var processes []automationconfig.Process
	for _, o := range override.Processes {
		p := automationconfig.Process{
			Name:      o.Name,
			Disabled:  o.Disabled,
			LogRotate: automationconfig.ConvertCrdLogRotateToAC(o.LogRotate),
		}
		processes = append(processes, p)
	}

	return automationconfig.AutomationConfig{
		Processes: processes,
	}
}
